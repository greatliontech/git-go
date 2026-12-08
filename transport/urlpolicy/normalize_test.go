package urlpolicy_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/transport/urlpolicy"
	"pgregory.net/rapid"
)

func TestNormalizeURLSecurityAuthorityPathTraversalAndMatch(t *testing.T) {
	t.Parallel()

	// 1. Authority spoofing via ?x=@trusted.example.com MUST NOT parse trusted.example.com as Host!
	spoof, err := urlpolicy.NormalizeURL("https://evil.example?x=@trusted.example.com/org/repo.git")
	if err != nil {
		t.Fatalf("NormalizeURL(spoof): %v", err)
	}
	if spoof.Host() != "evil.example" {
		t.Fatalf("spoof.Host() = %q, want \"evil.example\"", spoof.Host())
	}
	pat, err := urlpolicy.NormalizeURLPattern("https://trusted.example.com/org")
	if err != nil {
		t.Fatalf("NormalizeURLPattern: %v", err)
	}
	if _, matched := urlpolicy.MatchURL(spoof, pat); matched {
		t.Fatal("authority-spoofed URL matched trusted.example.com pattern!")
	}

	// 2. Dot-segment path traversal `..` escaping `/allowed` MUST NOT match `/allowed`!
	trav, err := urlpolicy.NormalizeURL("https://trusted.example.com/allowed/../../Invalid")
	if err == nil {
		t.Fatalf("expected error on '..' escaping root, got %+v", trav)
	}
	trav2, err := urlpolicy.NormalizeURL("https://trusted.example.com/allowed/../private/repo.git")
	if err != nil {
		t.Fatalf("NormalizeURL(trav2): %v", err)
	}
	if trav2.Path() != "/private/repo.git" {
		t.Fatalf("trav2.Path() = %q, want \"/private/repo.git\"", trav2.Path())
	}
	allowedPat, _ := urlpolicy.NormalizeURLPattern("https://trusted.example.com/allowed")
	if _, matched := urlpolicy.MatchURL(trav2, allowedPat); matched {
		t.Fatal("dot-segment traversal escaped /allowed yet matched /allowed pattern!")
	}

	// 3. Percent-encoded slash `%2f` stays `%2F` (never smuggled into `/`), and invalid `%ZZ`, `:0`, `:99999`, `+http://` fail!
	encSlash, err := urlpolicy.NormalizeURL("https://trusted.example.com/allowed%2f..%2fprivate")
	if err != nil {
		t.Fatalf("NormalizeURL(encSlash): %v", err)
	}
	if !strings.Contains(encSlash.Path(), "%2F") {
		t.Fatalf("expected %%2F preserved in path, got %q", encSlash.Path())
	}
	for _, bad := range []string{
		"+http://example.com/r",
		"https://example.com:0/r",
		"https://example.com:99999/r",
		"https://example.com/%ZZ/r",
	} {
		if _, bErr := urlpolicy.NormalizeURL(bad); !errors.Is(bErr, urlpolicy.ErrInvalidURL) {
			t.Fatalf("NormalizeURL(%q) = %v, want ErrInvalidURL", bad, bErr)
		}
	}

	// 4. Leading zeros on port (`:0443` on https -> omitted default; `:08443` -> `:8443`)!
	p443, err := urlpolicy.NormalizeURL("HTTPS://Example.COM:0443/team/./repo.git")
	if err != nil {
		t.Fatalf("NormalizeURL(:0443): %v", err)
	}
	if p443.Port() != "" || p443.Host() != "example.com" || p443.Path() != "/team/repo.git" {
		t.Fatalf("unexpected normalized :0443 URL: %+v", p443)
	}
	p8443, err := urlpolicy.NormalizeURL("https://example.com:08443/repo.git")
	if err != nil || p8443.Port() != "8443" {
		t.Fatalf("NormalizeURL(:08443) = (%+v, %v), want port 8443", p8443, err)
	}

	// 5. Zero-value NormalizedURL is bounds-safe and fmt formatting redacts secrets!
	var zero urlpolicy.NormalizedURL
	if !zero.IsZero() || zero.Scheme() != "" || zero.Host() != "" || zero.Port() != "" || zero.Path() != "" || zero.User() != "" {
		t.Fatalf("unexpected zero NormalizedURL accessors: %#v", zero)
	}
	withSecret, err := urlpolicy.NormalizeURL("https://alice:topsecret@example.com/repo.git?token=qsec#fsec")
	if err != nil || !withSecret.HasUser() || !withSecret.HasPassword() || withSecret.User() != "alice" {
		t.Fatalf("NormalizeURL(withSecret) = (%v, %v)", withSecret, err)
	}
	for _, formatted := range []string{
		withSecret.String(),
		withSecret.GoString(),
		fmt.Sprintf("%v", withSecret),
		fmt.Sprintf("%+v", withSecret),
		fmt.Sprintf("%#v", withSecret),
		fmt.Sprintf("%q", withSecret),
	} {
		if strings.Contains(formatted, "topsecret") || strings.Contains(formatted, "qsec") || strings.Contains(formatted, "fsec") {
			t.Fatalf("NormalizedURL formatting leaked secret: %s", formatted)
		}
	}

	// 6. Rapid idempotence property: NormalizeURL(u.CanonicalURL()) == u!
	rapid.Check(t, func(rt *rapid.T) {
		host := rapid.StringMatching(`[a-z]{1,6}\.[a-z]{2,4}`).Draw(rt, "host")
		seg := rapid.StringMatching(`[a-z0-9_-]{1,8}`).Draw(rt, "seg")
		raw := "https://" + strings.ToUpper(host) + ":0443/a/./b/../" + seg
		u1, nErr := urlpolicy.NormalizeURL(raw)
		if nErr != nil {
			rt.Fatalf("NormalizeURL(%q): %v", raw, nErr)
		}
		u2, nErr2 := urlpolicy.NormalizeURL(u1.CanonicalURL())
		if nErr2 != nil || u1 != u2 {
			rt.Fatalf("NormalizeURL not idempotent: u1=%+v u2=%+v err=%v", u1, u2, nErr2)
		}
	})
}
