package credential_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestNetrcParseMacrosQuotesAndDefaultConsent(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-netrc",
		"REQ-credential-netrc-read",
		"REQ-credential-redact",
		"REQ-credential-redirect-path",
		"REQ-credential-precedence",
	)

	// Verify `password macdef` (value position) and `"macdef"` (quoted token) are NOT treated as macro definitions (`REQ-credential-netrc`),
	// and `machine [::1]` matches IPv6 destinations even on non-default ports!
	const sampleNetrc = `# Leading comment
machine git.example.com
  login "alice smith"
  password "s3cr\"3t#pw"
  account "team-acct"

macdef init
  machine fake.inside.macro
  login should_be_skipped
  password macro_pw

machine other.example.com login bob password macdef
"macdef"
machine [::1] login v6user password v6pw-secret

default login anon password default-pw
`

	entries, err := credential.ParseNetrc([]byte(sampleNetrc))
	if err != nil {
		t.Fatalf("ParseNetrc: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries (macdef block skipped, 'password macdef' preserved), got %d: %v", len(entries), entries)
	}
	if entries[1].Password != "macdef" {
		t.Fatalf("entries[1].Password = %q, want \"macdef\"", entries[1].Password)
	}
	if strings.Contains(fmt.Sprintf("%v | %+v | %#v", entries[0], entries[0], entries[0]), "s3cr") {
		t.Fatalf("NetrcEntry leaked password in String/GoString/Format")
	}
	// `macdef # comment` without macro name must fail!
	if _, err := credential.ParseNetrc([]byte("macdef # comment\n\n")); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential on 'macdef # comment', got %v", err)
	}

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	srcNoDef, err := credential.NewNetrcSource([]byte(sampleNetrc), credential.NetrcOptions{AllowDefault: false})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprintf("%+v | %#v", srcNoDef, srcNoDef), "v6pw-secret") {
		t.Fatalf("NetrcSource leaked secret in formatting")
	}

	// Validation precedes context cancellation (`REQ-credential-precedence`).
	if _, _, err := srcNoDef.Get(canceledCtx, credential.Request{}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("NetrcSource.Get zero destination = %v, want ErrInvalidCredential", err)
	}
	if err := srcNoDef.ReportOutcome(canceledCtx, credential.Outcome{}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("NetrcSource.ReportOutcome zero Kind = %v, want ErrInvalidCredential", err)
	}

	destGit, _ := credential.NewDestination("https", "GIT.EXAMPLE.COM", "org/repo.git")
	cred, found, err := srcNoDef.Get(ctx, credential.Request{Destination: destGit})
	if err != nil || !found || cred.Username() != "alice smith" || cred.Password() != `s3cr"3t#pw` {
		t.Fatalf("NetrcSource.Get(git.example.com) = (%v, %v, %v)", cred, found, err)
	}
	// Netrc entries are host-wide (`Path() == ""`), so same-origin path redirects remain covered (`REQ-credential-redirect-path`)!
	if cred.Destination().Path() != "" {
		t.Fatalf("NetrcSource credential Path = %q, want empty", cred.Destination().Path())
	}
	redirGit, _ := destGit.WithPath("other/repo.git")
	if err := cred.CheckSendScope(redirGit, false); err != nil {
		t.Fatalf("NetrcSource credential rejected on same-origin path redirect: %v", err)
	}

	// `machine [::1]` matches IPv6 destination on non-default port (`https://[::1]:8443/repo.git`) (`REQ-credential-netrc`)!
	destV6, _ := credential.NewDestination("https", "[0:0:0:0:0:0:0:1]:8443", "repo.git")
	v6Cred, found, err := srcNoDef.Get(ctx, credential.Request{Destination: destV6})
	if err != nil || !found || v6Cred.Username() != "v6user" || v6Cred.Password() != "v6pw-secret" {
		t.Fatalf("NetrcSource.Get([::1]:8443) = (%v, %v, %v)", v6Cred, found, err)
	}

	// Username mismatch declines!
	if _, found, err := srcNoDef.Get(ctx, credential.Request{Destination: destGit, Username: "bob"}); err != nil || found {
		t.Fatalf("expected username mismatch to decline")
	}

	// Unlisted host declines when AllowDefault is false, and matches default when AllowDefault is true!
	destUnlisted, _ := credential.NewDestination("https", "unlisted.example.com", "repo.git")
	if _, found, err := srcNoDef.Get(ctx, credential.Request{Destination: destUnlisted}); err != nil || found {
		t.Fatalf("default entry must NOT be used when AllowDefault is false")
	}
	srcWithDef, err := credential.NewNetrcSource([]byte(sampleNetrc), credential.NetrcOptions{AllowDefault: true})
	if err != nil {
		t.Fatal(err)
	}
	defCred, found, err := srcWithDef.Get(ctx, credential.Request{Destination: destUnlisted})
	if err != nil || !found || defCred.Username() != "anon" || defCred.Password() != "default-pw" {
		t.Fatalf("NetrcSource with AllowDefault=true failed: (%v, %v, %v)", defCred, found, err)
	}

	// Hostless `cert://` destinations decline even when `AllowDefault` is true (`REQ-credential-tls-passphrase`, `REQ-credential-netrc`).
	certDest, _ := credential.NewDestination("cert", "", "/etc/ssl/client.pem")
	if _, certFound, certErr := srcWithDef.Get(ctx, credential.Request{Destination: certDest}); certErr != nil || certFound {
		t.Fatalf("NetrcSource with AllowDefault=true must decline hostless cert:// destination, got (%v, %v)", certFound, certErr)
	}

	// Malformed unterminated quote fails with ErrInvalidCredential.
	if _, err := credential.ParseNetrc([]byte(`machine a.com login "unclosed`)); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential on unclosed quote, got %v", err)
	}
}
