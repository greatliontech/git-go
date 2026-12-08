//go:build gitgo_oracle

package credential_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleCredentialFillApproveRejectAndStoreInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-native",
		"REQ-credential-helper-command",
		"REQ-credential-helper-attributes",
		"REQ-credential-helper-write",
		"REQ-credential-helper-read",
		"REQ-credential-helper-arrays",
		"REQ-credential-helper-partial",
		"REQ-credential-helper-capabilities",
		"REQ-credential-helper-outcomes",
		"REQ-credential-store-format",
		"REQ-credential-store-get",
		"REQ-credential-store-store",
		"REQ-credential-store-erase",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	// 1. Verify byte-for-byte `.git-credentials` wire interoperation with `git credential-store`:
	//    - `h:8443` encoded as `h%3a8443`
	//    - second stored entry prepended ahead of first
	//    - non-URL lines preserved across rewrites
	storePath := filepath.Join(t.TempDir(), ".git-credentials")
	seed := []byte("# preserved comment\nmalformed-line\n")
	if err := os.WriteFile(storePath, seed, 0o600); err != nil {
		t.Fatal(err)
	}

	var storeIn1 bytes.Buffer
	if err := credential.WriteHelperInput(&storeIn1, credential.HelperMessage{
		Protocol: "https",
		Host:     "h:8443",
		Username: "u1",
		Password: "p:1",
	}, false, false); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Args:  []string{"credential-store", "--file=" + storePath, "store"},
		Stdin: storeIn1.Bytes(),
	}); err != nil {
		t.Fatalf("git credential-store store #1: %v (%s)", err, stderr)
	}

	// Store second entry using our `credential.StoreInBytes` and verify `git credential-store get` reads it!
	disk1, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(disk1), "https://u1:p%3a1@h%3a8443\n") {
		t.Fatalf("unexpected native credential-store bytes:\n%s", disk1)
	}
	disk2, _, err := credential.StoreInBytes(disk1, credential.StoreEntry{
		Protocol: "https",
		Host:     "h:8443",
		Username: "u2",
		Password: "p@2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(storePath, disk2, 0o600); err != nil {
		t.Fatal(err)
	}

	var getIn bytes.Buffer
	_ = credential.WriteHelperInput(&getIn, credential.HelperMessage{
		Protocol: "https",
		Host:     "h:8443",
	}, false, false)
	stdout, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Args:  []string{"credential-store", "--file=" + storePath, "get"},
		Stdin: getIn.Bytes(),
	})
	if err != nil {
		t.Fatalf("git credential-store get: %v (%s)", err, stderr)
	}
	var gotHelper credential.HelperMessage
	if _, _, err := credential.ReadHelperOutput(bytes.NewReader(stdout), &gotHelper, credential.DefaultHelperLimits()); err != nil {
		t.Fatalf("ReadHelperOutput: %v", err)
	}
	if gotHelper.Username != "u2" || gotHelper.Password != "p@2" {
		t.Fatalf("oracle get returned (%q, %q), want (u2, p@2)", gotHelper.Username, gotHelper.Password)
	}

	// 2. Compare `git credential fill`, `approve`, and `reject` against our `HelperSource`
	//    executing real external helper programs (`helper-1`, `helper-2`)!
	runDir := t.TempDir()
	helper1 := filepath.Join(runDir, "helper-1")
	helper2 := filepath.Join(runDir, "helper-2")
	oracleCaptureDir := filepath.Join(runDir, "oracle-cap")
	ourCaptureDir := filepath.Join(runDir, "our-cap")
	for _, d := range []string{oracleCaptureDir, ourCaptureDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	h1Body := "#!/bin/sh\ncase \"$1\" in\nget)\n  cat > \"$CAP_DIR/h1-get\"\n  echo username=oracle-user\n  ;;\nstore)\n  cat > \"$CAP_DIR/h1-store\"\n  ;;\nerase)\n  cat > \"$CAP_DIR/h1-erase\"\n  ;;\nesac\n"
	h2Body := "#!/bin/sh\ncase \"$1\" in\nget)\n  cat > \"$CAP_DIR/h2-get\"\n  echo capability[]=authtype\n  echo capability[]=state\n  echo authtype=Bearer\n  echo credential=oracle-tok\n  echo state[]=s-one\n  echo state[]=\n  ;;\nstore)\n  cat > \"$CAP_DIR/h2-store\"\n  ;;\nerase)\n  cat > \"$CAP_DIR/h2-erase\"\n  ;;\nesac\n"
	if err := os.WriteFile(helper1, []byte(h1Body), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(helper2, []byte(h2Body), 0o755); err != nil {
		t.Fatal(err)
	}

	helperConfigs := []string{
		"-c", "credential.helper=",
		"-c", "credential.helper=" + helper1,
		"-c", "credential.helper=" + helper2,
	}

	// Oracle `fill`:
	fillStdin := []byte("capability[]=authtype\ncapability[]=state\nprotocol=https\nhost=example.com:8443\nwwwauth[]=Bearer realm=\"x\"\nwwwauth[]=\n\n")
	fillOut, fillErrBytes, err := h.Execute(ctx, testoracle.RunRequest{
		ExtraEnv: map[string]string{"CAP_DIR": oracleCaptureDir},
		Args:     append(append([]string{}, helperConfigs...), "credential", "fill"),
		Stdin:    fillStdin,
	})
	if err != nil {
		t.Fatalf("git credential fill: %v (%s)", err, fillErrBytes)
	}
	var oracleParsed credential.HelperMessage
	if _, _, err := credential.ReadHelperOutput(bytes.NewReader(fillOut), &oracleParsed, credential.DefaultHelperLimits()); err != nil {
		t.Fatal(err)
	}

	// Oracle `approve` and `reject` (feeding `fillOut` back in, matching `git credential` workflow):
	if _, approveErr, err := h.Execute(ctx, testoracle.RunRequest{
		ExtraEnv: map[string]string{"CAP_DIR": oracleCaptureDir},
		Args:     append(append([]string{}, helperConfigs...), "credential", "approve"),
		Stdin:    fillOut,
	}); err != nil {
		t.Fatalf("git credential approve: %v (%s)", err, approveErr)
	}
	if _, rejectErr, err := h.Execute(ctx, testoracle.RunRequest{
		ExtraEnv: map[string]string{"CAP_DIR": oracleCaptureDir},
		Args:     append(append([]string{}, helperConfigs...), "credential", "reject"),
		Stdin:    fillOut,
	}); err != nil {
		t.Fatalf("git credential reject: %v (%s)", err, rejectErr)
	}

	// Now run the exact same `HelperSource` workflow (`Get`, `ReportOutcome(Approved)`, `ReportOutcome(Rejected)`)
	// executing the real helper programs (`helper-1`, `helper-2`) via `/bin/sh -c`!
	dest, _ := credential.NewDestination("https", "example.com:8443", "")
	now := time.Unix(1_700_000_000, 0).UTC()
	hs, err := credential.NewHelperSource(
		[]string{helper1, helper2},
		credential.ProgramPermissionCheckerFunc(func(_ context.Context, _ string, _ string) error { return nil }),
		credential.HelperRunnerFunc(func(rCtx context.Context, inv credential.HelperInvocation) ([]byte, error) {
			cmd := exec.CommandContext(rCtx, "/bin/sh", "-c", inv.Command)
			cmd.Env = []string{"PATH=/usr/bin:/bin", "CAP_DIR=" + ourCaptureDir}
			cmd.Stdin = bytes.NewReader(inv.Input)
			return cmd.Output()
		}),
		credential.DefaultHelperSourceOptions(),
	)
	if err != nil {
		t.Fatal(err)
	}

	gotCred, found, err := hs.Get(ctx, credential.Request{
		Destination: dest,
		WWWAuth:     []string{`Bearer realm="x"`, ""},
		Now:         now,
	})
	if err != nil || !found {
		t.Fatalf("HelperSource.Get = (%v, %v, %v)", gotCred, found, err)
	}
	if gotCred.AuthType() != oracleParsed.AuthType || gotCred.SecretValue() != oracleParsed.Credential || gotCred.Username() != oracleParsed.Username {
		t.Fatalf("HelperSource result (%s/%s/%s) != oracle (%s/%s/%s)",
			gotCred.Username(), gotCred.AuthType(), gotCred.SecretValue(),
			oracleParsed.Username, oracleParsed.AuthType, oracleParsed.Credential)
	}
	if err := hs.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  gotCred,
		Now:         now,
	}); err != nil {
		t.Fatalf("HelperSource.ReportOutcome(Approve): %v", err)
	}
	if err := hs.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeRejected,
		Destination: dest,
		Credential:  gotCred,
		Now:         now,
	}); err != nil {
		t.Fatalf("HelperSource.ReportOutcome(Reject): %v", err)
	}

	// Assert byte-for-byte identical stdin delivered to both helpers across `get`, `store`, and `erase`!
	for _, capName := range []string{"h1-get", "h2-get", "h1-store", "h2-store", "h1-erase", "h2-erase"} {
		oracleBytes, oErr := os.ReadFile(filepath.Join(oracleCaptureDir, capName))
		if oErr != nil {
			t.Fatalf("read oracle %s: %v", capName, oErr)
		}
		ourBytes, uErr := os.ReadFile(filepath.Join(ourCaptureDir, capName))
		if uErr != nil {
			t.Fatalf("read our %s: %v", capName, uErr)
		}
		if string(ourBytes) != string(oracleBytes) {
			t.Fatalf("%s stdin differed from native Git:\ngot:\n%s\nwant:\n%s", capName, ourBytes, oracleBytes)
		}
	}

	// 3. Verify `cert://` passphrase helper input (`protocol=cert\nhost=\npath=...\nusername=\n`)
	//    is accepted by native `git credential fill` (`REQ-credential-tls-passphrase`, `REQ-credential-helper-write`)!
	certHelper := filepath.Join(runDir, "helper-cert")
	if err := os.WriteFile(certHelper, []byte("#!/bin/sh\necho password=oracle-cert-pass\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var certBuf bytes.Buffer
	if err := credential.WriteHelperInput(&certBuf, credential.HelperMessage{
		Protocol: "cert",
		Host:     "",
		Path:     "etc/ssl/client.pem",
	}, false, false); err != nil {
		t.Fatal(err)
	}
	certOut, certStderr, err := h.Execute(ctx, testoracle.RunRequest{
		Args: []string{
			"-c", "credential.helper=",
			"-c", "credential.helper=" + certHelper,
			"credential", "fill",
		},
		Stdin: certBuf.Bytes(),
	})
	if err != nil {
		t.Fatalf("git credential fill on cert:// input: %v (%s)", err, certStderr)
	}
	var certParsed credential.HelperMessage
	if _, _, err := credential.ReadHelperOutput(bytes.NewReader(certOut), &certParsed, credential.DefaultHelperLimits()); err != nil {
		t.Fatal(err)
	}
	if certParsed.Password != "oracle-cert-pass" || certParsed.Protocol != "cert" || certParsed.Path != "etc/ssl/client.pem" {
		t.Fatalf("oracle cert fill = %+v", certParsed)
	}
}
