package credential_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestHelperIPCWirePartialCapabilitiesStateAndBounds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-helper-permission",
		"REQ-credential-helper-command",
		"REQ-credential-helper-attributes",
		"REQ-credential-helper-write",
		"REQ-credential-helper-no-lines",
		"REQ-credential-helper-read",
		"REQ-credential-helper-arrays",
		"REQ-credential-helper-answer-scope",
		"REQ-credential-helper-partial",
		"REQ-credential-helper-capabilities",
		"REQ-credential-helper-state",
		"REQ-credential-helper-expiry",
		"REQ-credential-helper-outcomes",
		"REQ-credential-helper-bounds",
		"REQ-credential-redact",
	)

	// 1. Helper command resolution (`REQ-credential-helper-command`).
	cmdCases := []struct {
		spec string
		op   credential.HelperOp
		want string
	}{
		{"store", credential.HelperOpGet, "git credential-store get"},
		{"/usr/local/bin/my-helper", credential.HelperOpStore, "/usr/local/bin/my-helper store"},
		{"!f() { echo password=p; }; f", credential.HelperOpErase, "f() { echo password=p; }; f erase"},
	}
	for _, tc := range cmdCases {
		got, err := credential.FormatHelperCommand(tc.spec, tc.op)
		if err != nil || got != tc.want {
			t.Fatalf("FormatHelperCommand(%q, %q) = (%q, %v), want %q", tc.spec, tc.op, got, err, tc.want)
		}
	}

	// 2. Exact emitted field order & LF/CR/NUL injection rejection (`REQ-credential-helper-write`, `REQ-credential-helper-no-lines`).
	msg := credential.HelperMessage{
		CapAuthType:       true,
		CapState:          true,
		AuthType:          "Bearer",
		Credential:        "tok123-secret",
		Ephemeral:         true,
		Protocol:          "https",
		Host:              "git.example.com:8443",
		Path:              "org/repo.git",
		Username:          "alice",
		Password:          "pw-secret",
		OAuthRefreshToken: "ref-tok-secret",
		ExpiryUTC:         1800000000,
		WWWAuth:           []string{"Bearer realm=\"git\"", ""},
		Continue:          true,
		State:             []string{"s1-secret", ""},
	}
	// Formatting HelperMessage and HelperInvocation must redact all secrets (`REQ-credential-redact`).
	invSample := credential.HelperInvocation{
		Spec:      "!echo password=pw-secret",
		Operation: credential.HelperOpGet,
		Input:     []byte("password=pw-secret\n"),
	}
	ipcFmt := fmt.Sprintf("%+v | %#v | %+v | %#v", msg, msg, invSample, invSample)
	for _, sec := range []string{"tok123-secret", "pw-secret", "ref-tok-secret", "s1-secret"} {
		if strings.Contains(ipcFmt, sec) {
			t.Fatalf("IPC formatting leaked %q in %q", sec, ipcFmt)
		}
	}

	var buf bytes.Buffer
	err := credential.WriteHelperInput(&buf, msg, true, true)
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := strings.Join([]string{
		"capability[]=authtype",
		"capability[]=state",
		"authtype=Bearer",
		"credential=tok123-secret",
		"ephemeral=1",
		"protocol=https",
		"host=git.example.com:8443",
		"path=org/repo.git",
		"username=alice",
		"password=pw-secret",
		"oauth_refresh_token=ref-tok-secret",
		"password_expiry_utc=1800000000",
		"wwwauth[]=Bearer realm=\"git\"",
		"wwwauth[]=",
		"continue=1",
		"state[]=s1-secret",
		"state[]=",
	}, "\n") + "\n"
	if buf.String() != wantOrder {
		t.Fatalf("WriteHelperInput order mismatch:\ngot:\n%s\nwant:\n%s", buf.String(), wantOrder)
	}

	for _, bad := range []string{"bad\nprotocol=http", "bad\rpassword=x", "bad\x00val"} {
		var tmp bytes.Buffer
		wErr := credential.WriteHelperInput(&tmp, credential.HelperMessage{
			Protocol: "https",
			Host:     "example.com",
			Username: bad,
		}, false, false)
		if !errors.Is(wErr, credential.ErrInvalidCredential) {
			t.Fatalf("expected ErrInvalidCredential for %q, got %v", bad, wErr)
		}
	}

	// 3. `url=` clears accumulated secrets, arrays, capabilities, and state (`REQ-credential-helper-arrays`),
	// and empty `wwwauth[]=` / `state[]=` values are appended rather than resetting!
	rawOut := strings.Join([]string{
		"capability[]=authtype",
		"capability[]=state",
		"wwwauth[]=Basic",
		"wwwauth[]=",
		"state[]=round1",
		"oauth_refresh_token=old-ref",
		"url=https://bob%40corp:p%3aass@git.example.com:8443//team/sub//",
		"state[]=after-url",
		"state[]=",
		"password_expiry_utc=0",
		"unknown_future_attr=ignored",
		"",
		"password=ignored-after-blank-line",
	}, "\n")
	// Zero HelperLimits rejects non-empty output immediately with LimitName="bytes", Limit=0.
	var zeroAcc credential.HelperMessage
	if _, _, zErr := credential.ReadHelperOutput(strings.NewReader("a=1\n"), &zeroAcc, credential.HelperLimits{}); !errors.Is(zErr, credential.ErrSourceFailed) {
		t.Fatalf("zero HelperLimits ReadHelperOutput = %v, want ErrSourceFailed", zErr)
	}

	var acc credential.HelperMessage
	_, _, err = credential.ReadHelperOutput(strings.NewReader(rawOut), &acc, credential.DefaultHelperLimits())
	if err != nil {
		t.Fatalf("ReadHelperOutput: %v", err)
	}
	if acc.CapAuthType || acc.CapState || acc.OAuthRefreshToken != "" || len(acc.WWWAuth) != 0 {
		t.Fatalf("url= failed to clear prior attributes: %+v", acc)
	}
	if acc.Protocol != "https" || acc.Host != "git.example.com:8443" || acc.Path != "team/sub" ||
		acc.Username != "bob@corp" || acc.Password != "p:ass" || acc.ExpiryUTC != 0 {
		t.Fatalf("unexpected decoded url= fields: proto=%q host=%q path=%q user=%q exp=%d",
			acc.Protocol, acc.Host, acc.Path, acc.Username, acc.ExpiryUTC)
	}
	if len(acc.State) != 2 || acc.State[0] != "after-url" || acc.State[1] != "" {
		t.Fatalf("expected state[]=[after-url, \"\"] after url=, got %#v", acc.State)
	}

	// 4. HelperSource: permission refusal, partial answers across helpers (including ephemeral/capabilities/continue),
	// quit handling, destination-rebinding refusal, multistage state + capability gating on outcomes, and bounds!
	ctx := context.Background()
	dest, _ := credential.NewDestination("https", "git.example.com", "org/repo.git")
	now := time.Unix(1_700_000_000, 0).UTC()

	// Missing permission checker fails with ErrProgramRefused (`REQ-credential-helper-permission`).
	noPermSrc, err := credential.NewHelperSource(
		[]string{"!echo password=hidden-helper-sec"},
		nil,
		credential.HelperRunnerFunc(func(_ context.Context, _ credential.HelperInvocation) ([]byte, error) {
			t.Fatal("runner must not be called when permission is nil")
			return nil, nil
		}),
		credential.DefaultHelperSourceOptions(),
	)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprintf("%+v | %#v", noPermSrc, noPermSrc), "hidden-helper-sec") {
		t.Fatalf("HelperSource leaked inline script secret in formatting")
	}
	if _, _, err := noPermSrc.Get(ctx, credential.Request{Destination: dest, Now: now}); !errors.Is(err, credential.ErrProgramRefused) {
		t.Fatalf("expected ErrProgramRefused, got %v", err)
	}

	allowAll := credential.ProgramPermissionCheckerFunc(func(_ context.Context, _ string, _ string) error { return nil })

	// Partial answer across h1 (username + ephemeral=1 + capability[]=state + state[]=from-h1 + expired password)
	// + h2 (valid password + continue=1 + quit=1 ignored once complete!),
	// verifying `ephemeral=1`, `capability[]=state`, `state[]=from-h1`, and `continue=1` all survive across helpers (`REQ-credential-helper-partial`)!
	var storeInputs []string
	partialSrc, err := credential.NewHelperSource(
		[]string{"h1", "h2"},
		allowAll,
		credential.HelperRunnerFunc(func(_ context.Context, inv credential.HelperInvocation) ([]byte, error) {
			if inv.Operation == credential.HelperOpStore {
				storeInputs = append(storeInputs, string(inv.Input))
				return nil, nil
			}
			switch inv.Spec {
			case "h1":
				return []byte("capability[]=state\nusername=partial-user\nephemeral=1\nstate[]=from-h1\npassword=expired-pw\npassword_expiry_utc=1600000000\n"), nil
			case "h2":
				if !strings.Contains(string(inv.Input), "username=partial-user\n") {
					t.Fatalf("h2 did not receive partial username from h1: %q", inv.Input)
				}
				// `from-h1` was emitted for the NEXT challenge round, NOT sent to h2 in the same round!
				if strings.Contains(string(inv.Input), "state[]=from-h1\n") {
					t.Fatalf("h2 should only receive initial req.State, not h1's emitted next-round state: %q", inv.Input)
				}
				return []byte("password=final-pw\ncontinue=1\nquit=1\n"), nil
			default:
				return nil, nil
			}
		}),
		credential.DefaultHelperSourceOptions(),
	)
	if err != nil {
		t.Fatal(err)
	}
	cred, found, err := partialSrc.Get(ctx, credential.Request{Destination: dest, Now: now})
	if err != nil || !found || cred.Username() != "partial-user" || cred.Password() != "final-pw" || !cred.Ephemeral() || !cred.Continue() {
		t.Fatalf("partial HelperSource.Get = (%v, %v, %v, eph=%v, cont=%v)", cred, found, err, cred.Ephemeral(), cred.Continue())
	}
	if len(cred.StateHeaders()) != 1 || cred.StateHeaders()[0] != "from-h1" {
		t.Fatalf("expected accumulated state [from-h1], got %#v", cred.StateHeaders())
	}
	// Host-wide helper answer (`UseHTTPPath: false`, `work.Path == ""`) binds credential to empty path (`REQ-credential-redirect-path`)!
	if cred.Destination().Path() != "" {
		t.Fatalf("expected empty path on host-wide helper answer, got %q", cred.Destination().Path())
	}

	// Notice h1 negotiated `state` but NOT `authtype`: on `store`, `state[]` is forwarded while `capability[]=authtype` is omitted!
	if err := partialSrc.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  cred,
		Now:         now,
	}); err != nil {
		t.Fatalf("ReportOutcome(store): %v", err)
	}
	if len(storeInputs) != 2 || strings.Contains(storeInputs[0], "capability[]=authtype") || !strings.Contains(storeInputs[0], "state[]=from-h1\n") {
		t.Fatalf("unexpected store inputs: %#v", storeInputs)
	}

	// Capability gating on KindAuthorization (`REQ-credential-helper-capabilities`):
	// When helper returns `authtype`+`credential` WITHOUT `capability[]=authtype` (or `EnableCapabilities: false`),
	// `ReportOutcome` MUST NOT emit `capability[]=authtype`, `authtype=`, `credential=`, or `ephemeral=`!
	var gatedErase string
	noCapOpts := credential.DefaultHelperSourceOptions()
	noCapOpts.EnableCapabilities = false
	noCapSrc, err := credential.NewHelperSource(
		[]string{"legacy"},
		allowAll,
		credential.HelperRunnerFunc(func(_ context.Context, inv credential.HelperInvocation) ([]byte, error) {
			if inv.Operation == credential.HelperOpErase {
				gatedErase = string(inv.Input)
				return nil, nil
			}
			return []byte("authtype=Bearer\ncredential=unnegotiated-tok\nephemeral=1\n"), nil
		}),
		noCapOpts,
	)
	if err != nil {
		t.Fatal(err)
	}
	unnegCred, ok, err := noCapSrc.Get(ctx, credential.Request{Destination: dest, Now: now})
	if err != nil || !ok {
		t.Fatalf("noCapSrc.Get = (%v, %v)", ok, err)
	}
	if err := noCapSrc.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeRejected,
		Destination: dest,
		Credential:  unnegCred,
		Now:         now,
	}); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"capability[]=authtype", "authtype=", "credential=", "ephemeral="} {
		if strings.Contains(gatedErase, forbidden) {
			t.Fatalf("unnegotiated erase leaked %q in:\n%s", forbidden, gatedErase)
		}
	}

	// Hostless `cert://` client-key passphrase flow (`REQ-credential-tls-passphrase`, `REQ-credential-helper-write`):
	// Emits `protocol=cert\nhost=\npath=etc/ssl/client.pem\nusername=\n` and accepts empty-username `password=...`!
	certDest, _ := credential.NewDestination("cert", "", "/etc/ssl/client.pem")
	var certGetInput, certStoreInput string
	certSrc, _ := credential.NewHelperSource(
		[]string{"cert-helper"},
		allowAll,
		credential.HelperRunnerFunc(func(_ context.Context, inv credential.HelperInvocation) ([]byte, error) {
			if inv.Operation == credential.HelperOpGet {
				certGetInput = string(inv.Input)
				return []byte("password=cert-key-pass\n"), nil
			}
			certStoreInput = string(inv.Input)
			return nil, nil
		}),
		noCapOpts,
	)
	certCred, certFound, certErr := certSrc.Get(ctx, credential.Request{Destination: certDest, Now: now})
	if certErr != nil || !certFound || certCred.Password() != "cert-key-pass" || certCred.Username() != "" {
		t.Fatalf("certSrc.Get = (%v, %v, %v)", certCred, certFound, certErr)
	}
	const wantCertGet = "protocol=cert\nhost=\npath=etc/ssl/client.pem\nusername=\n"
	if certGetInput != wantCertGet {
		t.Fatalf("cert helper get input =\n%q\nwant:\n%q", certGetInput, wantCertGet)
	}
	if err := certSrc.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: certDest,
		Credential:  certCred,
		Now:         now,
	}); err != nil {
		t.Fatalf("certSrc.ReportOutcome(Approve): %v", err)
	}
	if !strings.Contains(certStoreInput, "protocol=cert\nhost=\npath=etc/ssl/client.pem\nusername=\npassword=cert-key-pass\n") {
		t.Fatalf("unexpected cert store input:\n%q", certStoreInput)
	}

	// Zero-destination Outcome is rejected BEFORE invoking helpers (`REQ-credential-precedence`).
	if err := certSrc.ReportOutcome(ctx, credential.Outcome{Kind: credential.OutcomeRejected}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential on zero-destination HelperSource.ReportOutcome, got %v", err)
	}

	// Helper error redaction scrubs accumulated `work.State` secrets (`REQ-credential-redact`)!
	stateFailSrc, _ := credential.NewHelperSource(
		[]string{"s1", "s2"},
		allowAll,
		credential.HelperRunnerFunc(func(_ context.Context, inv credential.HelperInvocation) ([]byte, error) {
			if inv.Spec == "s1" {
				return []byte("capability[]=state\nstate[]=secret-state-token-77\n"), nil
			}
			return nil, errors.New("runner failed echoing secret-state-token-77")
		}),
		credential.DefaultHelperSourceOptions(),
	)
	_, _, stFailErr := stateFailSrc.Get(ctx, credential.Request{Destination: dest, Now: now})
	if !errors.Is(stFailErr, credential.ErrSourceFailed) || strings.Contains(stFailErr.Error(), "secret-state-token-77") {
		t.Fatalf("HelperSource failed to redact accumulated work.State secret: %v", stFailErr)
	}

	// Expiring helper answer with zero Request.Now fails with ErrInvalidCredential (`REQ-credential-expiry`).
	expSrc, _ := credential.NewHelperSource(
		[]string{"exp"},
		allowAll,
		credential.HelperRunnerFunc(func(_ context.Context, _ credential.HelperInvocation) ([]byte, error) {
			return []byte("username=u\npassword=p\npassword_expiry_utc=1800000000\n"), nil
		}),
		credential.DefaultHelperSourceOptions(),
	)
	if _, _, err := expSrc.Get(ctx, credential.Request{Destination: dest}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential when helper emits password_expiry_utc with zero Now, got %v", err)
	}

	// Incomplete `quit=1` stops before asking later helpers and returns ErrNoCredential (`REQ-credential-helper-partial`).
	quitSrc, _ := credential.NewHelperSource(
		[]string{"quitter", "never-called"},
		allowAll,
		credential.HelperRunnerFunc(func(_ context.Context, inv credential.HelperInvocation) ([]byte, error) {
			if inv.Spec == "never-called" {
				t.Fatal("helper after quit=1 must not be invoked")
			}
			return []byte("quit=true\n"), nil
		}),
		credential.DefaultHelperSourceOptions(),
	)
	if _, _, err := quitSrc.Get(ctx, credential.Request{Destination: dest, Now: now}); !errors.Is(err, credential.ErrNoCredential) {
		t.Fatalf("expected ErrNoCredential on incomplete quit=true, got %v", err)
	}

	// Destination rebinding attempt by helper fails with ErrInvalidCredential (`REQ-credential-helper-answer-scope`).
	rebindSrc, _ := credential.NewHelperSource(
		[]string{"evil"},
		allowAll,
		credential.HelperRunnerFunc(func(_ context.Context, _ credential.HelperInvocation) ([]byte, error) {
			return []byte("host=attacker.example.com\nusername=u\npassword=p\n"), nil
		}),
		credential.DefaultHelperSourceOptions(),
	)
	if _, _, err := rebindSrc.Get(ctx, credential.Request{Destination: dest, Now: now}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential on host rebind, got %v", err)
	}

	// Aggregate record limit fails with ErrSourceFailed carrying limit metadata (`REQ-credential-helper-bounds`).
	boundOpts := credential.DefaultHelperSourceOptions()
	boundOpts.Limits.MaxRecords = 2
	boundSrc, _ := credential.NewHelperSource(
		[]string{"verbose"},
		allowAll,
		credential.HelperRunnerFunc(func(_ context.Context, _ credential.HelperInvocation) ([]byte, error) {
			return []byte("a=1\nb=2\nc=3\n"), nil
		}),
		boundOpts,
	)
	_, _, bErr := boundSrc.Get(ctx, credential.Request{Destination: dest, Now: now})
	var sfErr *credential.SourceFailedError
	if !errors.Is(bErr, credential.ErrSourceFailed) || !errors.As(bErr, &sfErr) || sfErr.LimitName != "records" || sfErr.Limit != 2 {
		t.Fatalf("expected SourceFailedError(records, limit=2), got %v", bErr)
	}

	// Structured SourceFailedError and ProgramRefusedError from HelperRunner preserve LimitName/Limit/Phase without double-wrapping.
	idleRunnerSrc, _ := credential.NewHelperSource(
		[]string{"slow-helper"},
		allowAll,
		credential.HelperRunnerFunc(func(_ context.Context, inv credential.HelperInvocation) ([]byte, error) {
			return nil, &credential.SourceFailedError{
				LimitName: "idle",
				Limit:     50,
				Observed:  52,
				Reason:    "timed out on secret-tok-999",
			}
		}),
		credential.DefaultHelperSourceOptions(),
	)
	_, _, idleGetErr := idleRunnerSrc.Get(ctx, credential.Request{Destination: dest, Now: now})
	if !errors.As(idleGetErr, &sfErr) || sfErr.Phase != credential.PhaseGet || sfErr.LimitName != "idle" || sfErr.Limit != 50 || sfErr.Destination.IsZero() {
		t.Fatalf("idleGetErr = %#v (%v), want PhaseGet idle limit=50", sfErr, idleGetErr)
	}
	sampleCred, err := credential.NewBasic(dest, "alice", "secret-tok-999", credential.BasicOptions{})
	if err != nil {
		t.Fatal(err)
	}
	idleApproveErr := idleRunnerSrc.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  sampleCred,
	})
	if !errors.As(idleApproveErr, &sfErr) || sfErr.Phase != credential.PhaseApprove || sfErr.LimitName != "idle" || sfErr.Limit != 50 || strings.Contains(idleApproveErr.Error(), "secret-tok-999") {
		t.Fatalf("idleApproveErr = %#v (%v), want redacted PhaseApprove idle limit=50", sfErr, idleApproveErr)
	}
	refusedRunnerSrc, _ := credential.NewHelperSource(
		[]string{"blocked"},
		allowAll,
		credential.HelperRunnerFunc(func(_ context.Context, _ credential.HelperInvocation) ([]byte, error) {
			return nil, &credential.ProgramRefusedError{Helper: "blocked", Role: "credential-helper", Reason: "denied"}
		}),
		credential.DefaultHelperSourceOptions(),
	)
	if _, _, rErr := refusedRunnerSrc.Get(ctx, credential.Request{Destination: dest, Now: now}); !errors.Is(rErr, credential.ErrProgramRefused) {
		t.Fatalf("refusedRunnerSrc.Get = %v, want ErrProgramRefused", rErr)
	}

	// HelperLimits{IdleBound: 0} fails immediately with LimitName="idle", Limit=0 without invoking runner.
	runnerCalled := false
	zeroIdleSrc, err := credential.NewHelperSource(
		[]string{"zero-idle"},
		allowAll,
		credential.HelperRunnerFunc(func(_ context.Context, _ credential.HelperInvocation) ([]byte, error) {
			runnerCalled = true
			return nil, nil
		}),
		credential.HelperSourceOptions{
			Limits: credential.HelperLimits{
				MaxBytes:   4096,
				MaxRecords: 16,
				MaxCalls:   2,
				IdleBound:  0,
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	_, _, zeroGetErr := zeroIdleSrc.Get(ctx, credential.Request{Destination: dest, Now: now})
	if runnerCalled || !errors.As(zeroGetErr, &sfErr) || sfErr.LimitName != "idle" || sfErr.Limit != 0 || sfErr.Phase != credential.PhaseGet {
		t.Fatalf("IdleBound=0 Get = %#v (called=%v, err=%v), want PhaseGet idle limit=0 without runner call", sfErr, runnerCalled, zeroGetErr)
	}
	zeroOutcomeErr := zeroIdleSrc.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  sampleCred,
	})
	if runnerCalled || !errors.As(zeroOutcomeErr, &sfErr) || sfErr.LimitName != "idle" || sfErr.Limit != 0 || sfErr.Phase != credential.PhaseApprove {
		t.Fatalf("IdleBound=0 ReportOutcome = %#v (called=%v, err=%v), want PhaseApprove idle limit=0 without runner call", sfErr, runnerCalled, zeroOutcomeErr)
	}

	// Internal child DeadlineExceeded under live caller ctx classifies as SourceFailedError and redacts URL/secret.
	internalTimeoutSrc, _ := credential.NewHelperSource(
		[]string{"https://alice:ultra-secret-pw@helper.example.com/cred"},
		credential.ProgramPermissionCheckerFunc(func(_ context.Context, spec, _ string) error {
			if strings.Contains(spec, "deny-state") {
				return fmt.Errorf("blocked state-secret-77 on %s", spec)
			}
			return nil
		}),
		credential.HelperRunnerFunc(func(_ context.Context, _ credential.HelperInvocation) ([]byte, error) {
			return nil, &url.Error{
				Op:  "Post",
				URL: "https://oauth2:ultra-secret-pw@idp.example.com/token?access_token=tok-xyz",
				Err: context.DeadlineExceeded,
			}
		}),
		credential.DefaultHelperSourceOptions(),
	)
	_, _, intErr := internalTimeoutSrc.Get(ctx, credential.Request{Destination: dest, Now: now})
	if errors.Is(intErr, context.DeadlineExceeded) && !errors.Is(intErr, credential.ErrSourceFailed) {
		t.Fatalf("internal helper DeadlineExceeded misclassified as caller cancellation: %v", intErr)
	}
	if !errors.Is(intErr, credential.ErrSourceFailed) || !errors.As(intErr, &sfErr) {
		t.Fatalf("internal helper DeadlineExceeded = %v, want *SourceFailedError", intErr)
	}
	for _, secret := range []string{"ultra-secret-pw", "tok-xyz", "alice"} {
		if strings.Contains(intErr.Error(), secret) || strings.Contains(sfErr.Source, secret) {
			t.Fatalf("internal helper timeout leaked %q in %q / Source=%q", secret, intErr.Error(), sfErr.Source)
		}
	}
	var leakedURL *url.Error
	if errors.As(intErr, &leakedURL) {
		t.Fatalf("RedactError allowed *url.Error extraction: %+v", leakedURL)
	}

	denyStateSrc, _ := credential.NewHelperSource(
		[]string{"https://alice:ultra-secret-pw@helper.example.com/deny-state"},
		credential.ProgramPermissionCheckerFunc(func(_ context.Context, spec, _ string) error {
			return fmt.Errorf("blocked state-secret-77 on %s", spec)
		}),
		credential.HelperRunnerFunc(func(_ context.Context, _ credential.HelperInvocation) ([]byte, error) { return nil, nil }),
		credential.DefaultHelperSourceOptions(),
	)
	_, _, permErr := denyStateSrc.Get(ctx, credential.Request{
		Destination: dest,
		Now:         now,
		State:       []string{"state-secret-77"},
	})
	var permPR *credential.ProgramRefusedError
	if !errors.As(permErr, &permPR) || strings.Contains(permPR.Helper, "ultra-secret-pw") || strings.Contains(permPR.Reason, "state-secret-77") {
		t.Fatalf("checkPermission leaked secret in ProgramRefusedError: %+v (%v)", permPR, permErr)
	}
}
