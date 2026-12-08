package credential_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorsAndRedaction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-redact",
		"REQ-credential-redact-url",
		"REQ-credential-redact-cause",
		"REQ-credential-outcomes",
		"REQ-credential-error-data",
	)

	dest, err := credential.NewDestination("https", "example.com:8443", "/org/repo.git")
	if err != nil {
		t.Fatal(err)
	}

	// Verify typed nil safety across all error structs.
	var nilRefused *credential.RefusedError
	var nilNone *credential.NoCredentialError
	var nilCleartext *credential.CleartextRefusedError
	var nilUnverified *credential.ServerUnverifiedError
	var nilInvalid *credential.InvalidCredentialError
	var nilSource *credential.SourceFailedError
	var nilProg *credential.ProgramRefusedError

	if nilRefused.Kind() != "" || nilRefused.Is(credential.ErrCredentialRefused) || nilRefused.Unwrap() != nil || nilRefused.Error() == "" {
		t.Fatal("nil RefusedError unsafe")
	}
	if nilNone.Kind() != "" || nilNone.Is(credential.ErrNoCredential) || nilNone.Error() == "" {
		t.Fatal("nil NoCredentialError unsafe")
	}
	if nilCleartext.Kind() != "" || nilCleartext.Is(credential.ErrCleartextRefused) || nilCleartext.Error() == "" {
		t.Fatal("nil CleartextRefusedError unsafe")
	}
	if nilUnverified.Kind() != "" || nilUnverified.Is(credential.ErrServerUnverified) || nilUnverified.Unwrap() != nil || nilUnverified.Error() == "" {
		t.Fatal("nil ServerUnverifiedError unsafe")
	}
	if nilInvalid.Kind() != "" || nilInvalid.Is(credential.ErrInvalidCredential) || nilInvalid.Unwrap() != nil || nilInvalid.Error() == "" {
		t.Fatal("nil InvalidCredentialError unsafe")
	}
	if nilSource.Kind() != "" || nilSource.Is(credential.ErrSourceFailed) || nilSource.Unwrap() != nil || nilSource.Error() == "" {
		t.Fatal("nil SourceFailedError unsafe")
	}
	if nilProg.Kind() != "" || nilProg.Is(credential.ErrProgramRefused) || nilProg.IsProgramRefusal() || nilProg.Error() == "" {
		t.Fatal("nil ProgramRefusedError unsafe")
	}
	if !credential.ErrProgramRefused.IsProgramRefusal() || credential.ErrNoCredential.IsProgramRefusal() {
		t.Fatal("credential.ErrorKind.IsProgramRefusal() mismatch")
	}
	nonNilProg := &credential.ProgramRefusedError{Helper: "osxkeychain", Reason: "policy"}
	var progIface interface{ IsProgramRefusal() bool }
	if !nonNilProg.IsProgramRefusal() || !errors.As(fmt.Errorf("wrap: %w", nonNilProg), &progIface) || !progIface.IsProgramRefusal() {
		t.Fatal("credential.ProgramRefusedError.IsProgramRefusal() mismatch")
	}

	// Verify distinctness of all 7 sentinels AND secret-free `%s | %v | %+v | %#v` formatting!
	errs := []struct {
		err      error
		sentinel credential.ErrorKind
	}{
		{
			err: &credential.RefusedError{
				Destination:     dest,
				Phase:           credential.PhaseSend,
				ChallengeScheme: "Bearer",
				StatusCode:      401,
				Reason:          "https://alice:s3cr3t@example.com/org/repo.git denied",
			},
			sentinel: credential.ErrCredentialRefused,
		},
		{
			err: &credential.NoCredentialError{
				Destination: dest,
				Phase:       credential.PhaseGet,
				Source:      "!echo password=s3cr3t",
				Quit:        true,
			},
			sentinel: credential.ErrNoCredential,
		},
		{
			err: &credential.CleartextRefusedError{
				Destination: dest,
				Phase:       credential.PhaseSend,
				Reason:      "Authorization: Bearer s3cr3t",
			},
			sentinel: credential.ErrCleartextRefused,
		},
		{
			err: &credential.ServerUnverifiedError{
				Destination: dest,
				Phase:       credential.PhaseVerify,
				Mechanism:   "tls",
				Reason:      "https://u:s3cr3t@example.com unknown CA",
			},
			sentinel: credential.ErrServerUnverified,
		},
		{
			err: &credential.InvalidCredentialError{
				Destination: dest,
				Phase:       credential.PhaseValidate,
				Field:       "password",
				Reason:      "password=s3cr3t contains newline",
			},
			sentinel: credential.ErrInvalidCredential,
		},
		{
			err: &credential.SourceFailedError{
				Destination: dest,
				Phase:       credential.PhaseGet,
				Source:      "helper",
				LimitName:   "bytes",
				Limit:       1024,
				Observed:    1025,
				Cause:       errors.New("credential=s3cr3t"),
			},
			sentinel: credential.ErrSourceFailed,
		},
		{
			err: &credential.ProgramRefusedError{
				Helper: "!echo password=s3cr3t",
				Reason: "permission denied",
			},
			sentinel: credential.ErrProgramRefused,
		},
	}

	for i, tc := range errs {
		if !errors.Is(tc.err, tc.sentinel) {
			t.Fatalf("case %d: expected errors.Is(%v, %v)", i, tc.err, tc.sentinel)
		}
		for j, other := range errs {
			if i != j && errors.Is(tc.err, other.sentinel) {
				t.Fatalf("case %d (%v) matched distinct sentinel %v", i, tc.sentinel, other.sentinel)
			}
		}
		rendered := fmt.Sprintf("%s | %v | %+v | %#v", tc.err, tc.err, tc.err, tc.err)
		if strings.Contains(rendered, "s3cr3t") {
			t.Fatalf("case %d leaked secret in formatted output: %q", i, rendered)
		}
	}

	// SanitizeURL across hierarchical, protocol-relative, SCP-like, multi-@, opaque, schemeless, and malformed-query URLs!
	urlCases := []string{
		"https://alice:sec99@example.com/repo.git?access_token=sec99#sec99",
		"//alice:sec99@example.com/repo.git?access_token=sec99#sec99",
		"git:sec99@example.com:org/repo.git?token=sec99#sec99",
		"alice@corp.com:sec99@example.com:repo.git",
		"u1:sec99@u2:sec99@example.com:repo.git?token=sec99#sec99",
		"mailto:sec99@example.com",
		"urn:sec99-opaque-token",
		"urn:sec99%zz",
		"alice:sec99@example.com/org/repo.git?sig=sec99#sec99",
		"https://example.com/repo.git?%zz&token=sec99",
	}
	for _, rawU := range urlCases {
		san := credential.SanitizeURL(rawU)
		if strings.Contains(san, "sec99") {
			t.Fatalf("SanitizeURL(%q) = %q leaked secret", rawU, san)
		}
	}

	// RedactText scrubs upper/lower RFC 3986 percent-encodings, PEM keys, Authorization headers,
	// standalone spaced/ampersand helper attributes, quoted inline helper attributes, and multi-@ / query SCP userinfo!
	pemSample := strings.Join([]string{
		"err: -----BEGIN OPENSSH PRIVATE KEY-----",
		"b3BlbnNzaC1rZXktdjE=",
		"-----END OPENSSH PRIVATE KEY-----",
		"Authorization: Bearer tok_abc",
		"password=correct horse battery",
		"credential=SharedAccessSignature sr=https&sig=SECRET_SIG",
		"state[]=st_xyz",
		"!echo password='quoted_single_pw' credential=\"quoted double pw\"",
		"redirect to //alice:netpathpw@example.com/repo.git?token=netpathtok",
		"fatal: alice@corp.com:scppw@host.example:org/repo.git?access_token=qtok99#frag99 denied",
	}, "\n")
	scrubbed := credential.RedactText(pemSample+"\nencoded=p%3Aw p%3aw", "p:w")
	for _, leak := range []string{
		"b3BlbnNzaC1rZXktdjE",
		"tok_abc",
		"correct horse battery",
		"horse",
		"SECRET_SIG",
		"st_xyz",
		"quoted_single_pw",
		"quoted double pw",
		"netpathpw",
		"netpathtok",
		"scppw",
		"qtok99",
		"frag99",
		"p:w",
		"p%3Aw",
		"p%3aw",
	} {
		if strings.Contains(scrubbed, leak) {
			t.Fatalf("RedactText leaked %q in %q", leak, scrubbed)
		}
	}

	// Verify RedactError strips raw *url.Error and secrets while preserving both credential and stdlib sentinels!
	for _, stdSentinel := range []error{
		context.Canceled,
		context.DeadlineExceeded,
		io.EOF,
		io.ErrUnexpectedEOF,
		net.ErrClosed,
		fs.ErrNotExist,
		fs.ErrPermission,
	} {
		wrapped := fmt.Errorf("failed with password=hiddenpw: %w", stdSentinel)
		red := credential.RedactError(wrapped)
		if !errors.Is(red, stdSentinel) {
			t.Fatalf("RedactError dropped stdlib sentinel %v", stdSentinel)
		}
		if strings.Contains(fmt.Sprintf("%v | %#v", red, red), "hiddenpw") {
			t.Fatalf("RedactError leaked secret on %v", stdSentinel)
		}
	}

	rawUErr := &url.Error{
		Op:  "Get",
		URL: "https://bob:top-secret-pw@example.com/repo.git?access_token=my-tok-99&ref=main",
		Err: fmt.Errorf("upstream echoed my-tok-99: %w", credential.ErrCredentialRefused),
	}
	redacted := credential.RedactError(rawUErr, "top-secret-pw", "my-tok-99")
	if !errors.Is(redacted, credential.ErrCredentialRefused) {
		t.Fatalf("expected RedactError to preserve ErrCredentialRefused, got %v", redacted)
	}
	var unwrappedURL *url.Error
	if errors.As(redacted, &unwrappedURL) {
		t.Fatalf("RedactError must not expose raw *url.Error via errors.As: %+v", unwrappedURL)
	}
	msg := redacted.Error()
	for _, secret := range []string{"top-secret-pw", "my-tok-99", "bob:"} {
		if strings.Contains(msg, secret) {
			t.Fatalf("RedactError leaked %q in %q", secret, msg)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		user := rapid.StringMatching(`[a-z]{1,8}`).Draw(rt, "user")
		secret := rapid.StringMatching(`sec_[a-zA-Z0-9]{6,16}`).Draw(rt, "secret")
		host := rapid.StringMatching(`[a-z]{2,8}\.example`).Draw(rt, "host")
		raw := fmt.Sprintf("https://%s:%s@%s/repo.git?token=%s", user, secret, host, secret)

		san := credential.SanitizeURL(raw)
		if strings.Contains(san, secret) {
			rt.Fatalf("SanitizeURL(%q) = %q still contains secret %q", raw, san, secret)
		}
		redTxt := credential.RedactText("failed fetching "+raw+" with "+secret, secret)
		if strings.Contains(redTxt, secret) {
			rt.Fatalf("RedactText leaked %q: %q", secret, redTxt)
		}
		if redTwice := credential.RedactText(redTxt, secret); redTwice != redTxt {
			rt.Fatalf("RedactText not idempotent: once=%q twice=%q", redTxt, redTwice)
		}
	})

	// Multi-error RedactError preserves Unwrap() []error and allowed standard/credential sentinels while scrubbing secrets and untrusted causes.
	untrustedSentinel := errors.New("untrusted third-party sentinel")
	joined := errors.Join(
		fmt.Errorf("branch A leaked secret-tok-77: %w", fs.ErrPermission),
		fmt.Errorf("branch B https://u:secret-tok-77@example.com/x: %w", errors.Join(credential.ErrProgramRefused, untrustedSentinel)),
	)
	redJoined := credential.RedactError(joined, "secret-tok-77")
	if !errors.Is(redJoined, fs.ErrPermission) || !errors.Is(redJoined, credential.ErrProgramRefused) {
		t.Fatalf("RedactError(errors.Join) lost allowed sibling sentinels: %v", redJoined)
	}
	if errors.Is(redJoined, untrustedSentinel) {
		t.Fatalf("RedactError(errors.Join) leaked untrusted sentinel: %v", redJoined)
	}
	if multiUnwrap, ok := redJoined.(interface{ Unwrap() []error }); !ok || len(multiUnwrap.Unwrap()) != 2 {
		t.Fatalf("RedactError(errors.Join) did not preserve 2-branch Unwrap() []error: %T %v", redJoined, redJoined)
	}
	if strings.Contains(redJoined.Error(), "secret-tok-77") {
		t.Fatalf("RedactError(errors.Join) leaked secret: %q", redJoined.Error())
	}
}
