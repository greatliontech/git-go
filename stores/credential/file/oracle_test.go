//go:build gitgo_oracle

package credfile_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/stores/credential/file"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleFileStoreInteroperatesWithGitCredentialStore(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-native",
		"REQ-credential-store-format",
		"REQ-credential-store-files",
		"REQ-credential-store-get",
		"REQ-credential-store-store",
		"REQ-credential-store-erase",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	credPath := filepath.Join(t.TempDir(), ".git-credentials")

	store, err := credfile.Open(context.Background(), credPath, credfile.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	dest, _ := credential.NewDestination("https", "example.com:8443", "org/repo.git")
	cred, _ := credential.NewBasic(dest, "alice@corp", "pw:secret/1", credential.BasicOptions{})

	// 1. Write with our `stores/credential/file.Store` (with UseHTTPPath=true) and read back with `git credential-store get`!
	if err := store.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  cred,
		UseHTTPPath: true,
	}); err != nil {
		t.Fatal(err)
	}

	var getBuf bytes.Buffer
	_ = credential.WriteHelperInput(&getBuf, credential.HelperMessage{
		Protocol: "https",
		Host:     "example.com:8443",
		Path:     "org/repo.git",
	}, false, false)
	out, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Args:  []string{"credential-store", "--file=" + credPath, "get"},
		Stdin: getBuf.Bytes(),
	})
	if err != nil {
		t.Fatalf("git credential-store get: %v (%s)", err, stderr)
	}
	var parsed credential.HelperMessage
	if _, _, err := credential.ReadHelperOutput(bytes.NewReader(out), &parsed, credential.DefaultHelperLimits()); err != nil {
		t.Fatal(err)
	}
	if parsed.Username != "alice@corp" || parsed.Password != "pw:secret/1" {
		t.Fatalf("oracle read back (%q, %q), want (alice@corp, pw:secret/1)", parsed.Username, parsed.Password)
	}

	// 2. Erase via `git credential-store erase` and verify our `Store.Get` declines!
	var eraseBuf bytes.Buffer
	_ = credential.WriteHelperInput(&eraseBuf, credential.HelperMessage{
		Protocol: "https",
		Host:     "example.com:8443",
		Path:     "org/repo.git",
		Username: "alice@corp",
		Password: "pw:secret/1",
	}, false, false)
	if _, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Args:  []string{"credential-store", "--file=" + credPath, "erase"},
		Stdin: eraseBuf.Bytes(),
	}); err != nil {
		t.Fatalf("git credential-store erase: %v (%s)", err, stderr)
	}
	if _, found, err := store.Get(ctx, credential.Request{Destination: dest, UseHTTPPath: true}); err != nil || found {
		t.Fatalf("expected entry erased by oracle, got (%v, %v)", found, err)
	}
}
