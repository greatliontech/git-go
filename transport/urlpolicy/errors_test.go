package urlpolicy_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRedactURLAndRefusedErrorSanitization(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-carrier-url-error-data", "REQ-carrier-policy", "REQ-submodule-kinds")

	var nilErr *urlpolicy.URLRefusedError
	if nilErr.Error() != urlpolicy.ErrURLRefused.Error() {
		t.Fatalf("nil URLRefusedError.Error() = %q, want %q", nilErr.Error(), urlpolicy.ErrURLRefused.Error())
	}
	if nilErr.Kind() != "" || errors.Is(nilErr, urlpolicy.ErrURLRefused) {
		t.Fatal("typed-nil *URLRefusedError matched ErrURLRefused")
	}
	if nilErr.Unwrap() != nil {
		t.Fatalf("typed-nil *URLRefusedError.Unwrap() = %v, want nil", nilErr.Unwrap())
	}
	if nilErr.Sanitized() != nil {
		t.Fatalf("typed-nil *URLRefusedError.Sanitized() = %v, want nil", nilErr.Sanitized())
	}
	if nilErr.IsURLPolicyRefusal() {
		t.Fatal("typed-nil *URLRefusedError.IsURLPolicyRefusal() = true, want false")
	}

	var nilNormErr *urlpolicy.URLNormalizeError
	if nilNormErr.Error() != urlpolicy.ErrInvalidURL.Error() {
		t.Fatalf("nil URLNormalizeError.Error() = %q", nilNormErr.Error())
	}
	if nilNormErr.Kind() != "" || errors.Is(nilNormErr, urlpolicy.ErrInvalidURL) || nilNormErr.Unwrap() != nil {
		t.Fatal("typed-nil *URLNormalizeError violated nil-safety")
	}
	if (&urlpolicy.URLNormalizeError{Detail: "bad"}).Kind() != urlpolicy.ErrInvalidURL {
		t.Fatal("expected ErrInvalidURL from URLNormalizeError.Kind()")
	}

	inlineRaw := "Counting: 10%\rremote: see url=https://alice:s3cr3t@example.com/r.git?tok=abc#frag and //bob:pw2@host.example/x.git.\n\tindented  line"
	inlineGot := urlpolicy.RedactInlineURLs(inlineRaw)
	inlineWant := "Counting: 10%\rremote: see url=https://example.com/r.git?tok=REDACTED and //host.example/x.git.\n\tindented  line"
	if inlineGot != inlineWant {
		t.Fatalf("RedactInlineURLs:\n got: %q\nwant: %q", inlineGot, inlineWant)
	}

	cases := []struct {
		name      string
		raw       string
		want      string
		forbidden []string
	}{
		{
			name: "empty",
			raw:  "",
			want: "",
		},
		{
			name:      "https userinfo query and fragment",
			raw:       "https://alice:s3cr3tPass@example.com:8443/org/repo.git?access_token=tok_999&sig=hmac123#fragSecret",
			want:      "https://example.com:8443/org/repo.git?access_token=REDACTED&sig=REDACTED",
			forbidden: []string{"alice", "s3cr3tPass", "tok_999", "hmac123", "fragSecret"},
		},
		{
			name:      "rfc3986 network-path reference with userinfo query and fragment",
			raw:       "//user:secretPass@evil.example/repo.git?access_token=tok123#frag456",
			want:      "//evil.example/repo.git?access_token=REDACTED",
			forbidden: []string{"user", "secretPass", "tok123", "frag456"},
		},
		{
			name: "plain unc share path without secrets",
			raw:  "//fileserver/git-share/repo.git",
			want: "//fileserver/git-share/repo.git",
		},
		{
			name:      "bearer token in username without colon",
			raw:       "https://ghp_SuperSecretToken@github.com/org/repo.git",
			want:      "https://github.com/org/repo.git",
			forbidden: []string{"ghp_SuperSecretToken"},
		},
		{
			name:      "empty username with password",
			raw:       "https://:onlyPass@host.example/repo.git",
			want:      "https://host.example/repo.git",
			forbidden: []string{"onlyPass"},
		},
		{
			name:      "malformed multiple at signs in authority",
			raw:       "https://user:p@ssw0rd@evil.example/repo.git?rawsecret#frag",
			want:      "https://evil.example/repo.git?REDACTED",
			forbidden: []string{"user", "p@ssw0rd", "ssw0rd", "rawsecret", "frag"},
		},
		{
			name:      "authority without path",
			raw:       "https://bob:hunter2@evil.example?k=val123#hashtok",
			want:      "https://evil.example?k=REDACTED",
			forbidden: []string{"bob", "hunter2", "val123", "hashtok"},
		},
		{
			name:      "ipv6 authority with userinfo",
			raw:       "ssh://deploy:keypass@[2001:db8::1]:2222/srv/git/repo.git",
			want:      "ssh://[2001:db8::1]:2222/srv/git/repo.git",
			forbidden: []string{"deploy", "keypass"},
		},
		{
			name:      "scp syntax",
			raw:       "git:sshsecret@github.com:greatliontech/git-go.git",
			want:      "github.com:greatliontech/git-go.git",
			forbidden: []string{"git:", "sshsecret"},
		},
		{
			name:      "bracketed scp syntax with port",
			raw:       "[gituser:pw123@git.example.com:2222]:org/repo.git",
			want:      "[git.example.com:2222]:org/repo.git",
			forbidden: []string{"gituser", "pw123"},
		},
		{
			name:      "helper prefixed url",
			raw:       "http::https://helperuser:helperpass@mirror.example/repo.git?tok=xyz#f",
			want:      "http::https://mirror.example/repo.git?tok=REDACTED",
			forbidden: []string{"helperuser", "helperpass", "xyz", "#f"},
		},
		{
			name: "local relative path with colon after slash preserved",
			raw:  "./dir/user@file:name",
			want: "./dir/user@file:name",
		},
		{
			name: "windows drive path preserved",
			raw:  `C:\Users\alice@corp\repo.git`,
			want: `C:\Users\alice@corp\repo.git`,
		},
	}

	for _, tc := range cases {
		got := urlpolicy.RedactURL(tc.raw)
		if got != tc.want {
			t.Fatalf("%s: RedactURL(%q) = %q, want %q", tc.name, tc.raw, got, tc.want)
		}
		for _, secret := range tc.forbidden {
			if strings.Contains(got, secret) {
				t.Fatalf("%s: RedactURL(%q) leaked %q in %q", tc.name, tc.raw, secret, got)
			}
		}
	}

	cause := errors.New("blocked network")
	req := urlpolicy.URLCheckRequest{
		Target: "https://admin:topSecret1@internal.example/repo.git?token=tokSecret2#fragSecret3",
		Origin: urlpolicy.Origin{
			Kind:   urlpolicy.OriginRedirect,
			Source: "http-redirect",
			Key:    "Location",
			Base:   "https://user:baseSecret4@public.example/repo.git?k=baseTok5#baseFrag6",
		},
	}
	refErr := urlpolicy.NewRefusedError(req, "redirect target "+req.Target+" from "+req.Origin.Base+" refused", cause)
	if refErr.Kind() != urlpolicy.ErrURLRefused || !errors.Is(refErr, urlpolicy.ErrURLRefused) {
		t.Fatalf("expected errors.Is(refErr, ErrURLRefused), got %v", refErr)
	}
	if !errors.Is(refErr, cause) {
		t.Fatalf("expected errors.Is(refErr, cause), got %v", refErr)
	}
	if !refErr.IsURLPolicyRefusal() {
		t.Fatal("expected IsURLPolicyRefusal() == true")
	}

	for _, secret := range []string{"admin", "topSecret1", "tokSecret2", "fragSecret3", "user", "baseSecret4", "baseTok5", "baseFrag6"} {
		if strings.Contains(refErr.Target, secret) ||
			strings.Contains(refErr.Origin.Base, secret) ||
			strings.Contains(refErr.Reason, secret) ||
			strings.Contains(refErr.Error(), secret) {
			t.Fatalf("secret %q leaked in URLRefusedError: target=%q base=%q reason=%q err=%q",
				secret, refErr.Target, refErr.Origin.Base, refErr.Reason, refErr.Error())
		}
	}

	// Direct struct literal with unredacted fields still redacts in Error() and Sanitized().
	rawStruct := &urlpolicy.URLRefusedError{
		Target: "https://u:rawPass99@host.example/r.git#rawFrag88",
		Origin: urlpolicy.Origin{Kind: urlpolicy.OriginSubmodule, Base: "https://b:basePass77@host.example/p.git"},
		Reason: "policy rejected",
	}
	for _, secret := range []string{"rawPass99", "rawFrag88", "basePass77"} {
		if strings.Contains(rawStruct.Error(), secret) {
			t.Fatalf("rawStruct.Error() leaked %q: %q", secret, rawStruct.Error())
		}
		san := rawStruct.Sanitized()
		if strings.Contains(san.Target, secret) || strings.Contains(san.Origin.Base, secret) || strings.Contains(san.Error(), secret) {
			t.Fatalf("rawStruct.Sanitized() leaked %q: %+v", secret, san)
		}
	}
}

func TestRapidRedactURLNeverLeaksSecretsAndIsIdempotent(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-carrier-url-error-data")

	rapid.Check(t, func(rt *rapid.T) {
		scheme := rapid.SampledFrom([]string{"http", "https", "ssh", "git", "ftp", "ftps"}).Draw(rt, "scheme")
		helper := rapid.SampledFrom([]string{"", "remotehttp::", "custom_helper::"}).Draw(rt, "helper")
		user := "usr_" + rapid.StringMatching(`[a-zA-Z0-9]{6,12}`).Draw(rt, "user")
		pass := "pwd_" + rapid.StringMatching(`[a-zA-Z0-9]{6,12}`).Draw(rt, "pass")
		host := rapid.StringMatching(`[a-z]{3,8}\.example\.com`).Draw(rt, "host")
		repoPath := "/" + rapid.StringMatching(`[a-z0-9_-]{2,8}/[a-z0-9_-]{2,8}\.git`).Draw(rt, "path")
		qKey := "k_" + rapid.StringMatching(`[a-z]{3,6}`).Draw(rt, "qkey")
		qVal := "qsec_" + rapid.StringMatching(`[a-zA-Z0-9]{6,12}`).Draw(rt, "qval")
		frag := "fsec_" + rapid.StringMatching(`[a-zA-Z0-9]{6,12}`).Draw(rt, "frag")

		rawURL := fmt.Sprintf("%s%s://%s:%s@%s%s?%s=%s#%s", helper, scheme, user, pass, host, repoPath, qKey, qVal, frag)
		redacted := urlpolicy.RedactURL(rawURL)

		for _, secret := range []string{user, pass, qVal, frag} {
			if strings.Contains(redacted, secret) {
				rt.Fatalf("RedactURL(%q) = %q still contains secret %q", rawURL, redacted, secret)
			}
		}
		if !strings.Contains(redacted, host) || !strings.Contains(redacted, repoPath) {
			rt.Fatalf("RedactURL(%q) = %q lost non-secret host/path", rawURL, redacted)
		}
		if twice := urlpolicy.RedactURL(redacted); twice != redacted {
			rt.Fatalf("RedactURL not idempotent: first=%q second=%q", redacted, twice)
		}

		// Also verify scp-like form idempotence and secret removal.
		scpRaw := fmt.Sprintf("%s%s:%s@%s:org/repo.git", helper, user, pass, host)
		scpRedacted := urlpolicy.RedactURL(scpRaw)
		if strings.Contains(scpRedacted, user) || strings.Contains(scpRedacted, pass) {
			rt.Fatalf("RedactURL(%q) = %q leaked scp userinfo", scpRaw, scpRedacted)
		}
		if twiceScp := urlpolicy.RedactURL(scpRedacted); twiceScp != scpRedacted {
			rt.Fatalf("scp RedactURL not idempotent: first=%q second=%q", scpRedacted, twiceScp)
		}
	})
}
