package credential_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDestinationBindingRedirectAndCleartext(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-origin",
		"REQ-credential-send-scope",
		"REQ-credential-cleartext",
		"REQ-credential-embedded",
		"REQ-credential-redirect",
		"REQ-credential-redirect-path",
		"REQ-credential-helper-path",
	)

	// Default port normalization: https://Example.COM and https://example.com:443 share exact origin!
	d1, err := credential.NewDestination("HTTPS", "Example.COM", "/org/repo.git/")
	if err != nil {
		t.Fatal(err)
	}
	d2, err := credential.NewDestination("https", "example.com:443", "org/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	if !d1.SameOrigin(d2) || d1.EffectivePort() != 443 || d2.HasExplicitPort() {
		t.Fatalf("expected default port 443 equivalence: d1=%+v d2=%+v", d1, d2)
	}
	if d2.HelperHost() != "example.com" {
		t.Fatalf("HelperHost on default port = %q, want example.com", d2.HelperHost())
	}

	// IPv6 canonicalization: `[0:0:0:0:0:0:0:1]:443` and `[::1]` share exact origin!
	v6a, err := credential.NewDestination("https", "[0:0:0:0:0:0:0:1]:443", "repo.git")
	if err != nil {
		t.Fatal(err)
	}
	v6b, err := credential.NewDestination("https", "[::1]", "repo.git")
	if err != nil {
		t.Fatal(err)
	}
	if !v6a.SameOrigin(v6b) || v6a.Hostname() != "::1" || v6b.HelperHost() != "[::1]" {
		t.Fatalf("IPv6 canonicalization mismatch: v6a=%s v6b=%s", v6a, v6b)
	}

	// Host validation rejects userinfo, path/query delimiters, whitespace, non-IPv6 brackets,
	// and never interpolates untrusted raw input into error messages!
	for _, badHost := range []string{
		"alice:secret99@example.com",
		"example.com/evil",
		"example.com?token=secret99",
		"example.com#secret99",
		"example.com\\evil",
		"example .com",
		"[not-ipv6]",
		"::1",
	} {
		_, hErr := credential.NewDestination("https", badHost, "r")
		if !errors.Is(hErr, credential.ErrInvalidCredential) {
			t.Fatalf("NewDestination(%q) = %v, want ErrInvalidCredential", badHost, hErr)
		}
		if strings.Contains(hErr.Error(), "secret99") {
			t.Fatalf("NewDestination error leaked untrusted input: %q", hErr.Error())
		}
	}

	// ParseURL rejects opaque URLs (`https:opaque`) without echoing secrets.
	if _, _, _, _, _, oErr := credential.ParseURL("https:alice:secret99@example.com/repo.git"); !errors.Is(oErr, credential.ErrInvalidCredential) {
		t.Fatalf("ParseURL opaque URL = %v, want ErrInvalidCredential", oErr)
	}

	// Non-default port changes origin and appears in HelperHost (`REQ-credential-origin`, `REQ-credential-helper-path`).
	d8443, err := credential.NewDestination("https", "example.com:8443", "org/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	if d1.SameOrigin(d8443) || !d8443.HasExplicitPort() {
		t.Fatalf("port 443 and 8443 must NOT share origin")
	}
	if d8443.HelperHost() != "example.com:8443" {
		t.Fatalf("HelperHost = %q, want example.com:8443", d8443.HelperHost())
	}

	// Subdomain must NEVER match parent domain (`REQ-credential-origin`).
	dSub, err := credential.NewDestination("https", "sub.example.com", "org/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	if d1.SameOrigin(dSub) {
		t.Fatalf("subdomain must never match parent host")
	}

	// HTTPS -> HTTP downgrade redirect discards origin and requires cleartext consent (`REQ-credential-cleartext`, `REQ-credential-redirect`).
	dHTTP, err := credential.NewDestination("http", "example.com", "org/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	sameOrig, pathChanged := credential.ClassifyRedirect(d1, dHTTP)
	if sameOrig || !pathChanged {
		t.Fatalf("HTTPS -> HTTP redirect must report sameOrigin=false, got (%v, %v)", sameOrig, pathChanged)
	}
	if err := dHTTP.CheckCleartext(false); !errors.Is(err, credential.ErrCleartextRefused) {
		t.Fatalf("expected ErrCleartextRefused on unencrypted HTTP without consent, got %v", err)
	}
	if err := dHTTP.CheckCleartext(true); err != nil {
		t.Fatalf("expected explicit cleartext consent to succeed, got %v", err)
	}

	// Path-only redirect retains origin while signaling pathChanged (`REQ-credential-redirect-path`).
	dOtherPath, err := d1.WithPath("/org/other.git")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d1.WithPath("org/repo\ninjected"); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("WithPath with newline = %v, want ErrInvalidCredential", err)
	}
	if _, err := (credential.Destination{}).WithPath("org/repo"); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("WithPath on zero Destination = %v, want ErrInvalidCredential", err)
	}
	sameOrig, pathChanged = credential.ClassifyRedirect(d1, dOtherPath)
	if !sameOrig || !pathChanged {
		t.Fatalf("same-origin path redirect = (%v, %v), want (true, true)", sameOrig, pathChanged)
	}
	if credential.PathCovers("org/repo.git", "org/other.git") {
		t.Fatalf("PathCovers(org/repo.git, org/other.git) must be false")
	}
	if !credential.PathCovers("org", "org/other.git") {
		t.Fatalf("PathCovers(org, org/other.git) must be true")
	}

	// ParseURL extracts embedded userinfo and strips it from cleanURL (`REQ-credential-embedded`).
	parsedDest, user, pass, hasPass, cleanURL, err := credential.ParseURL("https://alice:pw%401@example.com:8443/a/b.git")
	if err != nil {
		t.Fatal(err)
	}
	if user != "alice" || !hasPass || pass != "pw@1" {
		t.Fatalf("userinfo = (%q, %q, %v)", user, pass, hasPass)
	}
	if strings.Contains(cleanURL, "alice") || strings.Contains(cleanURL, "pw") || cleanURL != "https://example.com:8443/a/b.git" {
		t.Fatalf("cleanURL = %q, want https://example.com:8443/a/b.git", cleanURL)
	}
	if parsedDest.WithoutHTTPPath(false).Path() != "" || parsedDest.WithoutHTTPPath(true).Path() != "a/b.git" {
		t.Fatalf("WithoutHTTPPath mismatch on %+v", parsedDest)
	}

	// Scheme `cert` permits empty host ONLY when certificate path is non-empty (`REQ-credential-tls-passphrase`).
	certDest, err := credential.NewDestination("cert", "", "/etc/ssl/client.pem")
	if err != nil || !certDest.IsEncrypted() || certDest.Path() != "etc/ssl/client.pem" {
		t.Fatalf("cert destination = (%+v, %v)", certDest, err)
	}
	for _, emptyHostAndPath := range [][2]string{{"cert", ""}, {"cert", "/"}, {"file", "/"}} {
		if _, err := credential.NewDestination(emptyHostAndPath[0], "", emptyHostAndPath[1]); !errors.Is(err, credential.ErrInvalidCredential) {
			t.Fatalf("NewDestination(%q, \"\", %q) = %v, want ErrInvalidCredential", emptyHostAndPath[0], emptyHostAndPath[1], err)
		}
	}
	if _, err := certDest.WithPath(""); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("certDest.WithPath(\"\") = %v, want ErrInvalidCredential", err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		scheme := rapid.SampledFrom([]string{"https", "http", "ssh", "git"}).Draw(rt, "scheme")
		h1 := rapid.StringMatching(`[a-z][a-z0-9]{1,8}\.test`).Draw(rt, "h1")
		h2 := rapid.StringMatching(`[a-z][a-z0-9]{1,8}\.test`).Draw(rt, "h2")
		p1 := rapid.IntRange(1, 65535).Draw(rt, "p1")
		p2 := rapid.IntRange(1, 65535).Draw(rt, "p2")

		a, err := credential.NewDestination(scheme, h1+":"+itoa(p1), "r")
		if err != nil {
			rt.Fatal(err)
		}
		b, err := credential.NewDestination(strings.ToUpper(scheme), strings.ToUpper(h2)+":"+itoa(p2), "other")
		if err != nil {
			rt.Fatal(err)
		}
		wantSame := h1 == h2 && p1 == p2
		if a.SameOrigin(b) != wantSame {
			rt.Fatalf("SameOrigin(%s, %s) = %v, want %v", a, b, a.SameOrigin(b), wantSame)
		}
	})
}

func itoa(v int) string {
	const digits = "0123456789"
	if v == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = digits[v%10]
		v /= 10
	}
	return string(buf[i:])
}
