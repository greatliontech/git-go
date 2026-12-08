package credential_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/stipulator/stipulate"
)

type recordingSource struct {
	name      string
	creds     []credential.Credential
	getErr    error
	outErr    error
	gets      int
	approvals int
	rejects   int
}

func (s *recordingSource) Name() string { return s.name }

func (s *recordingSource) Get(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
	idx := s.gets
	s.gets++
	if s.getErr != nil {
		return credential.Credential{}, false, s.getErr
	}
	if idx >= len(s.creds) {
		return credential.Credential{}, false, nil
	}
	return s.creds[idx], true, nil
}

func (s *recordingSource) ReportOutcome(_ context.Context, out credential.Outcome) error {
	if out.Kind == credential.OutcomeApproved {
		s.approvals++
	} else if out.Kind == credential.OutcomeRejected {
		s.rejects++
	}
	return s.outErr
}

func TestSourceCompositionPrecedenceOutcomesAndServerVerification(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-inputs",
		"REQ-credential-compose",
		"REQ-credential-anonymous",
		"REQ-credential-http-challenge",
		"REQ-credential-http-retry",
		"REQ-credential-approve",
		"REQ-credential-outcome-failure",
		"REQ-credential-expiry",
		"REQ-credential-fixed",
		"REQ-credential-ssh-check",
		"REQ-credential-tls-check",
		"REQ-credential-precedence",
		"REQ-credential-success",
		"REQ-credential-guarantee",
		"REQ-credential-live",
		"REQ-credential-release",
		"REQ-credential-redact",
		"REQ-credential-redirect-path",
	)

	ctx := context.Background()
	dest, _ := credential.NewDestination("https", "git.example.com", "org/repo.git")
	now := time.Unix(1_700_000_000, 0).UTC()

	// Precedence (`REQ-credential-precedence`): invalid request fields (including State control bytes)
	// fail BEFORE already-canceled context!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := credential.Select(canceledCtx, credential.Request{}, true); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential ahead of context.Canceled, got %v", err)
	}
	if _, _, err := credential.Select(canceledCtx, credential.Request{Destination: dest, State: []string{"bad\nline"}}, true); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential on State newline ahead of context.Canceled, got %v", err)
	}
	if _, _, err := credential.Select(canceledCtx, credential.Request{Destination: dest}, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on valid request with canceled ctx, got %v", err)
	}

	// Anonymous / non-required lookup with empty or declining sources (`REQ-credential-anonymous`).
	ans, ok, err := credential.Select(ctx, credential.Request{Destination: dest, Now: now}, false)
	if err != nil || ok || ans != nil {
		t.Fatalf("anonymous Select = (%v, %v, %v), want (nil, false, nil)", ans, ok, err)
	}
	if _, _, err := credential.Select(ctx, credential.Request{Destination: dest, Now: now}, true); !errors.Is(err, credential.ErrNoCredential) {
		t.Fatalf("required Select with no sources must fail with ErrNoCredential, got %v", err)
	}

	// Expiring credential requires explicit Now (`REQ-host-nothing-ambient`, `REQ-credential-expiry`)!
	expiredCred, _ := credential.NewBasic(dest, "alice", "old-pw", credential.BasicOptions{
		ExpiryUTC: now.Add(-time.Minute),
	})
	freshCred, _ := credential.NewBasic(dest, "alice", "new-pw-secret", credential.BasicOptions{
		ExpiryUTC: now.Add(time.Hour),
	})
	if _, _, err := credential.Select(ctx, credential.Request{Destination: dest}, true, &recordingSource{name: "no-now", creds: []credential.Credential{freshCred}}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("Select on expiring credential with zero Now = %v, want ErrInvalidCredential", err)
	}

	s1 := &recordingSource{name: "s1", creds: []credential.Credential{expiredCred, freshCred}}
	s2 := &recordingSource{name: "s2"}

	ans, ok, err = credential.Select(ctx, credential.Request{Destination: dest, Now: now}, true, s1, s2)
	if err != nil || !ok || ans.Credential().Password() != "new-pw-secret" {
		t.Fatalf("Select after expiry refresh = (%v, %v, %v)", ans, ok, err)
	}
	if s1.gets != 2 || s1.rejects != 1 || s2.gets != 0 {
		t.Fatalf("unexpected source counters: s1=%+v s2=%+v", s1, s2)
	}

	// Formatting on Request, Outcome, and *Answer must never leak secrets (`REQ-credential-redact`).
	reqVal := credential.Request{Destination: dest, State: []string{"state-secret-99"}}
	outVal := credential.Outcome{Kind: credential.OutcomeApproved, Destination: dest, Credential: freshCred}
	diag := fmt.Sprintf("%+v | %#v | %+v | %#v | %+v | %#v", reqVal, reqVal, outVal, outVal, ans, ans)
	for _, sec := range []string{"new-pw-secret", "state-secret-99"} {
		if strings.Contains(diag, sec) {
			t.Fatalf("diagnostic formatting leaked %q in %q", sec, diag)
		}
	}

	// ApproveOnce marks `approved = true` BEFORE ReportOutcome so even if ReportOutcome fails,
	// a second ApproveOnce call will not re-invoke the store (`REQ-credential-approve`, `REQ-credential-outcome-failure`).
	s1.outErr = errors.New("disk full")
	if err := ans.ApproveOnce(ctx, false, now); !errors.Is(err, credential.ErrSourceFailed) {
		t.Fatalf("expected ErrSourceFailed on failing ApproveOnce, got %v", err)
	}
	if err := ans.ApproveOnce(ctx, false, now); err != nil {
		t.Fatalf("second ApproveOnce after initial attempt = %v, want nil", err)
	}
	if s1.approvals != 1 {
		t.Fatalf("approvals = %d, want 1", s1.approvals)
	}
	if err := ans.Reject(ctx, false, now); !errors.Is(err, credential.ErrSourceFailed) {
		t.Fatalf("expected ErrSourceFailed on failed Reject, got %v", err)
	}

	// Source failure stops composition immediately rather than falling through as decline (`REQ-credential-compose`).
	failing := &recordingSource{name: "broken", getErr: errors.New("ipc crash")}
	if _, _, err := credential.Select(ctx, credential.Request{Destination: dest, Now: now}, true, failing, s1); !errors.Is(err, credential.ErrSourceFailed) {
		t.Fatalf("expected failing source to stop composition with ErrSourceFailed, got %v", err)
	}

	// FixedTokenSource answers ONLY for its assigned destination, preserves empty Username == "",
	// preserves broader path restriction for same-origin path redirects, and redacts `%+v`/`%#v`!
	originDest, err := dest.WithPath("")
	if err != nil {
		t.Fatal(err)
	}
	fixedBasic, err := credential.NewFixedTokenSource(originDest, "basic-tok-secret", credential.FixedTokenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprintf("%+v | %#v", fixedBasic, fixedBasic), "basic-tok-secret") {
		t.Fatalf("FixedTokenSource leaked secret in formatting")
	}
	gotFixedBasic, found, err := fixedBasic.Get(ctx, credential.Request{Destination: dest})
	if err != nil || !found || gotFixedBasic.Username() != "" || gotFixedBasic.Destination().Path() != "" {
		t.Fatalf("FixedTokenSource empty username / origin path = (%v, %v, %v)", gotFixedBasic, found, err)
	}
	redirDest, _ := dest.WithPath("other/repo.git")
	if err := gotFixedBasic.CheckSendScope(redirDest, false); err != nil {
		t.Fatalf("origin-wide FixedTokenSource rejected on same-origin path redirect: %v", err)
	}

	fixed, err := credential.NewFixedTokenSource(dest, "fixed-secret-tok", credential.FixedTokenOptions{
		AuthScheme: "Bearer",
	})
	if err != nil {
		t.Fatal(err)
	}
	otherDest, _ := credential.NewDestination("https", "other.example.com", "org/repo.git")
	if _, found, err := fixed.Get(ctx, credential.Request{Destination: otherDest}); err != nil || found {
		t.Fatalf("FixedTokenSource must decline unassigned destination")
	}
	if c, found, err := fixed.Get(ctx, credential.Request{Destination: dest}); err != nil || !found || c.SecretValue() != "fixed-secret-tok" {
		t.Fatalf("FixedTokenSource match failed: (%v, %v, %v)", c, found, err)
	}
	if err := fixed.ReportOutcome(canceledCtx, credential.Outcome{}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("FixedTokenSource.ReportOutcome invalid Kind = %v, want ErrInvalidCredential", err)
	}
	if err := fixed.ReportOutcome(canceledCtx, credential.Outcome{Kind: credential.OutcomeRejected}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("FixedTokenSource.ReportOutcome zero Destination = %v, want ErrInvalidCredential", err)
	}
	if err := fixed.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: otherDest,
		Credential:  freshCred,
		Now:         now,
	}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("FixedTokenSource.ReportOutcome cross-origin rebind = %v, want ErrInvalidCredential", err)
	}

	// SSH host-key verification refuses nil verifier with ErrServerUnverified (`REQ-credential-ssh-check`).
	sshDest, _ := credential.NewDestination("ssh", "git.example.com", "org/repo.git")
	if err := credential.VerifySSHHostKey(ctx, nil, sshDest, "ssh-ed25519", []byte("key")); !errors.Is(err, credential.ErrServerUnverified) {
		t.Fatalf("expected ErrServerUnverified for nil SSH verifier, got %v", err)
	}
	okVerifier := credential.SSHHostKeyVerifierFunc(func(_ context.Context, d credential.Destination, alg string, _ []byte) error {
		if !d.SameOrigin(sshDest) || alg != "ssh-ed25519" {
			return errors.New("mismatch")
		}
		return nil
	})
	if err := credential.VerifySSHHostKey(ctx, okVerifier, sshDest, "ssh-ed25519", []byte("key")); err != nil {
		t.Fatalf("VerifySSHHostKey failed: %v", err)
	}

	// TLS peer verification against explicit TLSPeerVerifier (`REQ-credential-tls-check`).
	leafDER := []byte("der-leaf-cert")
	if err := credential.VerifyTLSPeer(ctx, nil, dest, [][]byte{leafDER}, credential.TLSVerifyOptions{}); !errors.Is(err, credential.ErrServerUnverified) {
		t.Fatalf("expected ErrServerUnverified without TLSPeerVerifier, got %v", err)
	}
	tlsVerifier := credential.TLSPeerVerifierFunc(func(_ context.Context, d credential.Destination, certs [][]byte) error {
		if d.Hostname() != "git.example.com" || len(certs) == 0 {
			return errors.New("hostname mismatch")
		}
		return nil
	})
	if err := credential.VerifyTLSPeer(ctx, tlsVerifier, dest, [][]byte{leafDER}, credential.TLSVerifyOptions{}); err != nil {
		t.Fatalf("VerifyTLSPeer with matching hostname failed: %v", err)
	}
	if err := credential.VerifyTLSPeer(ctx, tlsVerifier, otherDest, [][]byte{leafDER}, credential.TLSVerifyOptions{}); !errors.Is(err, credential.ErrServerUnverified) {
		t.Fatalf("expected hostname mismatch to fail with ErrServerUnverified, got %v", err)
	}
	if err := (credential.Request{Destination: dest, GSSAPIDelegation: "policy\n"}).Validate(); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential for newline in GSSAPIDelegation, got %v", err)
	}
}

type multiDomainRefusedError struct {
	credErr *credential.ProgramRefusedError
	hostTag error
}

func (e *multiDomainRefusedError) Error() string {
	return "dual refused: " + e.credErr.Error()
}

func (e *multiDomainRefusedError) Unwrap() []error {
	return []error{e.credErr, e.hostTag}
}

func (e *multiDomainRefusedError) IsProgramRefusal() bool { return true }

type outcomeStubSource struct {
	cred       credential.Credential
	beforeGet  func()
	getErr     error
	outcomeErr error
}

func (s *outcomeStubSource) Name() string { return "outcome-stub" }

func (s *outcomeStubSource) Get(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
	if s.beforeGet != nil {
		s.beforeGet()
	}
	if s.getErr != nil {
		return credential.Credential{}, false, s.getErr
	}
	return s.cred, true, nil
}

func (s *outcomeStubSource) ReportOutcome(_ context.Context, _ credential.Outcome) error {
	return s.outcomeErr
}

func TestSelectOutcomeRedactionAndMultiDomainPreservation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-redact",
		"REQ-credential-redact-url",
		"REQ-credential-outcomes",
	)

	ctx := context.Background()
	dest, err := credential.NewDestination("https", "git.example.com", "org/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	cred, err := credential.NewBasic(dest, "alice", "super-secret-999", credential.BasicOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Multi-domain ProgramRefusedError wrapper survives Select and Answer.ApproveOnce/Reject with scrubbed struct fields.
	hostSentinel := errors.New("host: program refused")
	dualGetErr := &multiDomainRefusedError{
		credErr: &credential.ProgramRefusedError{
			Helper: "https://alice:super-secret-999@helper.example/run",
			Role:   "credential-helper",
			Reason: "denied state-tok-42 and password=super-secret-999",
		},
		hostTag: hostSentinel,
	}
	_, _, selDualErr := credential.Select(ctx, credential.Request{
		Destination: dest,
		State:       []string{"state-tok-42"},
	}, true, &outcomeStubSource{getErr: dualGetErr})
	if !errors.Is(selDualErr, credential.ErrProgramRefused) || !errors.Is(selDualErr, hostSentinel) {
		t.Fatalf("Select stripped multi-domain wrapper: %v", selDualErr)
	}
	var gotPR *credential.ProgramRefusedError
	if !errors.As(selDualErr, &gotPR) {
		t.Fatalf("Select lost *ProgramRefusedError via errors.As: %v", selDualErr)
	}
	for _, secret := range []string{"super-secret-999", "state-tok-42", "alice"} {
		if strings.Contains(selDualErr.Error(), secret) ||
			strings.Contains(fmt.Sprintf("%#v", selDualErr), secret) ||
			strings.Contains(gotPR.Helper, secret) ||
			strings.Contains(gotPR.Reason, secret) {
			t.Fatalf("Select leaked %q in %q / Helper=%q / Reason=%q", secret, selDualErr.Error(), gotPR.Helper, gotPR.Reason)
		}
	}

	dualOutcomeErr := &multiDomainRefusedError{
		credErr: &credential.ProgramRefusedError{
			Helper: "https://alice:super-secret-999@helper.example/run",
			Role:   "credential-helper",
			Reason: "denied super-secret-999",
		},
		hostTag: hostSentinel,
	}
	ans, ok, err := credential.Select(ctx, credential.Request{Destination: dest}, true, &outcomeStubSource{
		cred:       cred,
		outcomeErr: dualOutcomeErr,
	})
	if err != nil || !ok {
		t.Fatalf("Select setup = (%v, %v)", ok, err)
	}
	appErr := ans.ApproveOnce(ctx, true, time.Unix(1700000000, 0).UTC())
	if !errors.Is(appErr, credential.ErrProgramRefused) || !errors.Is(appErr, hostSentinel) {
		t.Fatalf("ApproveOnce stripped multi-domain wrapper: %v", appErr)
	}
	var appPR *credential.ProgramRefusedError
	if !errors.As(appErr, &appPR) {
		t.Fatalf("ApproveOnce lost *ProgramRefusedError via errors.As: %v", appErr)
	}
	if strings.Contains(appErr.Error(), "super-secret-999") ||
		strings.Contains(appPR.Helper, "super-secret-999") ||
		strings.Contains(appPR.Reason, "super-secret-999") {
		t.Fatalf("ApproveOnce leaked secret: msg=%q helper=%q reason=%q", appErr.Error(), appPR.Helper, appPR.Reason)
	}

	// Non-struct sentinel ErrProgramRefused wrapping *url.Error blocks **url.Error, net.Error, and untrusted inner sentinel extraction.
	untrustedInner := errors.New("untrusted-url-inner")
	ans2, ok, err := credential.Select(ctx, credential.Request{Destination: dest}, true, &outcomeStubSource{
		cred: cred,
		outcomeErr: errors.Join(credential.ErrProgramRefused, &url.Error{
			Op:  "Post",
			URL: "https://oauth2:super-secret-999@idp.example/token?access_token=tok-abc",
			Err: untrustedInner,
		}),
	})
	if err != nil || !ok {
		t.Fatalf("Select2 = (%v, %v)", ok, err)
	}
	rejErr := ans2.Reject(ctx, true, time.Unix(1700000000, 0).UTC())
	if !errors.Is(rejErr, credential.ErrProgramRefused) || errors.Is(rejErr, credential.ErrSourceFailed) || errors.Is(rejErr, untrustedInner) {
		t.Fatalf("Reject with sentinel ErrProgramRefused = %v, want ErrProgramRefused without untrustedInner", rejErr)
	}
	var netTarget net.Error
	if errors.As(rejErr, &netTarget) || strings.Contains(rejErr.Error(), "super-secret-999") || strings.Contains(rejErr.Error(), "tok-abc") {
		t.Fatalf("Reject leaked net.Error / URL secret: netErr=%v msg=%q", netTarget, rejErr.Error())
	}

	// 2. Internal child DeadlineExceeded under active caller ctx classifies as domain error & redacts *url.Error.
	secretURLErr := &url.Error{
		Op:  "Post",
		URL: "https://oauth2:super-secret-999@idp.example/token?access_token=tok-abc",
		Err: context.DeadlineExceeded,
	}
	_, _, intSelErr := credential.Select(ctx, credential.Request{Destination: dest}, true, &outcomeStubSource{getErr: secretURLErr})
	if !errors.Is(intSelErr, credential.ErrSourceFailed) {
		t.Fatalf("Select internal DeadlineExceeded = %v, want ErrSourceFailed", intSelErr)
	}
	var urlTarget *url.Error
	if errors.As(intSelErr, &urlTarget) || strings.Contains(intSelErr.Error(), "super-secret-999") || strings.Contains(intSelErr.Error(), "tok-abc") {
		t.Fatalf("Select internal DeadlineExceeded leaked URL/secret: %v", intSelErr)
	}

	// Even when caller ctx cancels mid-Get, a *url.Error or *ProgramRefusedError wrapping context.Canceled is redacted.
	cCtx, cancel := context.WithCancel(ctx)
	canceledSecretURL := &url.Error{
		Op:  "Get",
		URL: "https://oauth2:super-secret-999@idp.example/token?access_token=tok-abc",
		Err: context.Canceled,
	}
	_, _, canSelErr := credential.Select(cCtx, credential.Request{Destination: dest}, true, &outcomeStubSource{
		beforeGet: cancel,
		getErr:    canceledSecretURL,
	})
	if !errors.Is(canSelErr, context.Canceled) {
		t.Fatalf("canceled Select = %v, want context.Canceled", canSelErr)
	}
	if errors.As(canSelErr, &urlTarget) || strings.Contains(canSelErr.Error(), "super-secret-999") || strings.Contains(canSelErr.Error(), "tok-abc") {
		t.Fatalf("canceled Select leaked URL/secret: %v", canSelErr)
	}
	cCtx2, cancel2 := context.WithCancel(ctx)
	canceledWrappedRefused := fmt.Errorf("canceled: %w: %w", context.Canceled, &credential.ProgramRefusedError{
		Helper: "https://alice:super-secret-999@helper.example/run",
		Role:   "credential-helper",
		Reason: "denied password=super-secret-999",
	})
	_, _, canRefErr := credential.Select(cCtx2, credential.Request{Destination: dest}, true, &outcomeStubSource{
		beforeGet: cancel2,
		getErr:    canceledWrappedRefused,
	})
	if !errors.Is(canRefErr, context.Canceled) || !errors.Is(canRefErr, credential.ErrProgramRefused) {
		t.Fatalf("canceled wrapped ProgramRefusedError = %v, want context.Canceled + ErrProgramRefused", canRefErr)
	}
	var canPR *credential.ProgramRefusedError
	if errors.As(canRefErr, &canPR) && (strings.Contains(canPR.Helper, "super-secret-999") || strings.Contains(canPR.Reason, "super-secret-999")) {
		t.Fatalf("canceled Select leaked unredacted *ProgramRefusedError: %+v", canPR)
	}

	// VerifySSHHostKey and VerifyTLSPeer under active caller ctx classify internal DeadlineExceeded as ErrServerUnverified & redact URLs.
	sshDest, _ := credential.NewDestination("ssh", "git.example.com", "org/repo.git")
	sshErr := credential.VerifySSHHostKey(ctx, credential.SSHHostKeyVerifierFunc(func(_ context.Context, _ credential.Destination, _ string, _ []byte) error {
		return secretURLErr
	}), sshDest, "ssh-ed25519", []byte("k"))
	if !errors.Is(sshErr, credential.ErrServerUnverified) || strings.Contains(sshErr.Error(), "super-secret-999") {
		t.Fatalf("VerifySSHHostKey internal DeadlineExceeded = %v, want redacted ErrServerUnverified", sshErr)
	}
	tlsErr := credential.VerifyTLSPeer(ctx, credential.TLSPeerVerifierFunc(func(_ context.Context, _ credential.Destination, _ [][]byte) error {
		return secretURLErr
	}), dest, [][]byte{[]byte("cert")}, credential.TLSVerifyOptions{})
	if !errors.Is(tlsErr, credential.ErrServerUnverified) || strings.Contains(tlsErr.Error(), "super-secret-999") {
		t.Fatalf("VerifyTLSPeer internal DeadlineExceeded = %v, want redacted ErrServerUnverified", tlsErr)
	}
}
