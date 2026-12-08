package config_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestNormalizeURLGitUnitVectors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-url-match")

	normalizableCases := []struct {
		url string
		ok  bool
	}{
		// Scheme vectors
		{"", false},
		{"_", false},
		{"scheme", false},
		{"scheme:", false},
		{"scheme:/", false},
		{"scheme://", false},
		{"file", false},
		{"file:", false},
		{"file:/", false},
		{"file://", true},
		{"://acme.co", false},
		{"x_test://acme.co", false},
		{"-test://acme.co", false},
		{"0test://acme.co", false},
		{"+test://acme.co", false},
		{".test://acme.co", false},
		{"schem%6e://", false},
		{"x-Test+v1.0://acme.co", true},

		// Authority vectors
		{"scheme://user:pass@", false},
		{"scheme://?", false},
		{"scheme://#", false},
		{"scheme:///", false},
		{"scheme://:", false},
		{"scheme://:555", false},
		{"file://user:pass@", true},
		{"file://?", true},
		{"file://#", true},
		{"file:///", true},
		{"file://:", true},
		{"file://:555", false},
		{"scheme://user:pass@host", true},
		{"scheme://@host", true},
		{"scheme://%00@host", true},
		{"scheme://%%@host", false},
		{"scheme://host_", true},
		{"scheme://user:pass@host/", true},
		{"scheme://@host/", true},
		{"scheme://host/", true},
		{"scheme://host?x", true},
		{"scheme://host#x", true},
		{"scheme://host/@", true},
		{"scheme://host?@x", true},
		{"scheme://host#@x", true},
		{"scheme://[::1]", true},
		{"scheme://[::1]/", true},
		{"scheme://hos%41/", false},
		{"scheme://[invalid....:/", true},
		{"scheme://invalid....:]/", true},
		{"scheme://invalid....:[/", false},
		{"scheme://invalid....:[", false},

		// Port vectors
		{"xyz://q@some.host:", true},
		{"xyz://q@some.host:456/", true},
		{"xyz://q@some.host:0", false},
		{"xyz://q@some.host:0000000", false},
		{"xyz://q@some.host:0000001?", true},
		{"xyz://q@some.host:065535#", true},
		{"xyz://q@some.host:65535", true},
		{"xyz://q@some.host:65536", false},
		{"xyz://q@some.host:99999", false},
		{"xyz://q@some.host:100000", false},
		{"xyz://q@some.host:100001", false},
		{"http://q@some.host:80", true},
		{"https://q@some.host:443", true},
		{"http://q@some.host:80/", true},
		{"https://q@some.host:443?", true},
		{"http://q@:8008", false},
		{"http://:8080", false},
		{"http://:", false},
		{"xyz://[::1]:456/", true},
		{"xyz://[::1]:/", true},
		{"xyz://[::1]:000/", false},
		{"xyz://[::1]:0%300/", false},
		{"xyz://[::1]:0x80/", false},
		{"xyz://[::1]:4294967297/", false},
		{"xyz://[::1]:030f/", false},

		// Escape & dot vectors
		{"http://x.y?%fg", false},
		{"http://x.y?%f", false},
		{"x://y/a/./b/.././../c/././.././..", false},
	}

	for _, tc := range normalizableCases {
		norm, err := config.NormalizeURL(tc.url)
		if tc.ok {
			if err != nil {
				t.Errorf("NormalizeURL(%q) error = %v, want nil", tc.url, err)
			} else if norm.CanonicalURL() == "" {
				t.Errorf("NormalizeURL(%q) returned empty URL", tc.url)
			}
		} else {
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Errorf("NormalizeURL(%q) error = %v, want ErrInvalidConfig", tc.url, err)
			}
		}
	}

	normalizedCases := []struct {
		url  string
		want string
	}{
		{"AbCdeF://x.Y", "abcdef://x.y/"},
		{"http://x:800", "http://x:800/"},
		{"http://x:0800", "http://x:800/"},
		{"http://x:00000800", "http://x:800/"},
		{"http://x:065535", "http://x:65535/"},
		{"http://x:1", "http://x:1/"},
		{"http://x:80", "http://x/"},
		{"http://x:080", "http://x/"},
		{"http://x:000000080", "http://x/"},
		{"https://x:443", "https://x/"},
		{"https://x:0443", "https://x/"},
		{"https://x:000000443", "https://x/"},
		{"X://W/%7e%41^%3a", "x://w/~A%5E%3A"},
		{"X://W/:/?#[]@", "x://w/:/?#[]@"},
		{"X://W/$&()*+,;=", "x://w/$&()*+,;="},
		{"X://W/'", "x://w/'"},
		{"X://W?!", "x://w/?!"},
		{"x://q/\x01\x02\x03\x04\x05\x06\x07\x08\x0e\x0f\x10\x11\x12", "x://q/%01%02%03%04%05%06%07%08%0E%0F%10%11%12"},
		{"x://q/\x13\x14\x15\x16\x17\x18\x19\x1b\x1c\x1d\x1e\x1f\x7f", "x://q/%13%14%15%16%17%18%19%1B%1C%1D%1E%1F%7F"},
		{"x://q/\x80\x81\x82\x83\x84\x85\x86\x87\x88\x89\x8a\x8b\x8c\x8d\x8e\x8f", "x://q/%80%81%82%83%84%85%86%87%88%89%8A%8B%8C%8D%8E%8F"},
		{"x://q/\xc2\x80\xdf\xbf\xe0\xa0\x80\xef\xbf\xbd\xf0\x90\x80\x80\xf0\xaf\xbf\xbd", "x://q/%C2%80%DF%BF%E0%A0%80%EF%BF%BD%F0%90%80%80%F0%AF%BF%BD"},
		{"x://%41%62(^):%70+d@foo", "x://Ab(%5E):p+d@foo/"},
		{"x://y/.", "x://y/"},
		{"x://y/./", "x://y/"},
		{"x://y/a/.", "x://y/a"},
		{"x://y/a/./", "x://y/a/"},
		{"x://y/.?", "x://y/?"},
		{"x://y/./?", "x://y/?"},
		{"x://y/a/.?", "x://y/a?"},
		{"x://y/a/./?", "x://y/a/?"},
		{"x://y/a/./b/.././../c", "x://y/c"},
		{"x://y/a/./b/../.././c/", "x://y/c/"},
		{"x://y/a/./b/.././../c/././.././.", "x://y/"},
		{"x://y/a/./?/././..", "x://y/a/?/././.."},
		{"x://y/%2e/", "x://y/"},
		{"x://y/%2E/", "x://y/"},
		{"x://y/a/%2e./", "x://y/"},
		{"x://y/b/.%2E/", "x://y/"},
		{"x://y/c/%2e%2E/", "x://y/"},
	}

	for _, tc := range normalizedCases {
		norm, err := config.NormalizeURL(tc.url)
		if err != nil {
			t.Fatalf("NormalizeURL(%q) error = %v", tc.url, err)
		}
		if norm.CanonicalURL() != tc.want {
			t.Errorf("NormalizeURL(%q) = %q, want %q", tc.url, norm.CanonicalURL(), tc.want)
		}
	}

	// Normalization equivalence checks
	equivalents := []struct {
		u1, u2 string
		equal  bool
	}{
		{"httP://x", "Http://X/", true},
		{"Http://%4d%65:%4d^%70@The.Host", "hTTP://Me:%4D^p@the.HOST:80/", true},
		{"https://@x.y/^", "httpS://x.y:443/^", false},
		{"https://@x.y/^", "httpS://@x.y:0443/^", true},
		{"https://@x.y/^/../abc", "httpS://@x.y:0443/abc", true},
		{"https://@x.y/^/..", "httpS://@x.y:0443/", true},
	}
	for _, tc := range equivalents {
		n1, err := config.NormalizeURL(tc.u1)
		if err != nil {
			t.Fatalf("NormalizeURL(%q): %v", tc.u1, err)
		}
		n2, err := config.NormalizeURL(tc.u2)
		if err != nil {
			t.Fatalf("NormalizeURL(%q): %v", tc.u2, err)
		}
		if (n1.CanonicalURL() == n2.CanonicalURL()) != tc.equal {
			t.Errorf("NormalizeURL(%q)=%q vs NormalizeURL(%q)=%q equal=%v, want %v",
				tc.u1, n1.CanonicalURL(), tc.u2, n2.CanonicalURL(), n1.CanonicalURL() == n2.CanonicalURL(), tc.equal)
		}
	}
}

func TestLookupURLAndSectionPrecedenceVectors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-url-lookup", "REQ-config-url-match")

	orig := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"}
	entries := []config.Entry{
		{Key: config.MustNewKey("http", "", "sslVerify"), Valueless: true, Origin: orig},
		{Key: config.MustNewKey("http", "https://weak.example.com", "sslVerify"), Value: "false", Origin: orig},
		{Key: config.MustNewKey("http", "https://weak.example.com", "cookieFile"), Value: "/tmp/cookie.txt", Origin: orig},
	}

	if _, ok, err := config.LookupURL(entries, config.MustNewKey("doesnt", "", "exist"), "https://good.example.com"); err != nil || ok {
		t.Fatalf("LookupURL(doesnt.exist) = ok=%v, err=%v, want false, nil", ok, err)
	}

	gotGood, ok, err := config.LookupURL(entries, config.MustNewKey("http", "", "SSLverify"), "https://good.example.com")
	if err != nil || !ok {
		t.Fatalf("LookupURL(good.example.com) = ok=%v, err=%v", ok, err)
	}
	bGood, err := gotGood.Bool()
	if err != nil || !bGood {
		t.Fatalf("gotGood.Bool() = %v, %v, want true, nil", bGood, err)
	}

	gotWeak, ok, err := config.LookupURL(entries, config.MustNewKey("http", "", "sslverify"), "https://weak.example.com")
	if err != nil || !ok {
		t.Fatalf("LookupURL(weak.example.com) = ok=%v, err=%v", ok, err)
	}
	bWeak, err := gotWeak.Bool()
	if err != nil || bWeak {
		t.Fatalf("gotWeak.Bool() = %v, %v, want false, nil", bWeak, err)
	}

	secEntries, err := config.LookupURLSection(entries, "HTTP", "https://weak.example.com")
	if err != nil {
		t.Fatalf("LookupURLSection: %v", err)
	}
	if len(secEntries) != 2 ||
		secEntries[0].Key.String() != "http.cookiefile" || secEntries[0].Value != "/tmp/cookie.txt" ||
		secEntries[1].Key.String() != "http.sslverify" || secEntries[1].Value != "false" {
		t.Fatalf("LookupURLSection = %+v", secEntries)
	}

	// Specificity precedence across host, path length, and userinfo matching
	specEntries := []config.Entry{
		{Key: config.MustNewKey("http", "https://example.com/", "cookieFile"), Value: "/tmp/root.txt", Origin: orig},
		{Key: config.MustNewKey("http", "https://example.com/subdirectory", "cookieFile"), Value: "/tmp/subdirectory.txt", Origin: orig},
		{Key: config.MustNewKey("http", "https://user@example.com/", "cookieFile"), Value: "/tmp/user.txt", Origin: orig},
		{Key: config.MustNewKey("http", "https://averylonguser@example.com/", "cookieFile"), Value: "/tmp/averylonguser.txt", Origin: orig},
		{Key: config.MustNewKey("http", "https://preceding.example.com", "cookieFile"), Value: "/tmp/preceding.txt", Origin: orig},
		{Key: config.MustNewKey("http", "https://*.example.com", "cookieFile"), Value: "/tmp/wildcard.txt", Origin: orig},
		{Key: config.MustNewKey("http", "https://*.example.com/wildcardwithsubdomain", "cookieFile"), Value: "/tmp/wildcardwithsubdomain.txt", Origin: orig},
		{Key: config.MustNewKey("http", "https://*.example.*", "cookieFile"), Value: "/tmp/multiwildcard.txt", Origin: orig},
		{Key: config.MustNewKey("http", "https://trailing.example.com", "cookieFile"), Value: "/tmp/trailing.txt", Origin: orig},
		{Key: config.MustNewKey("http", "https://user@*.example.com/", "cookieFile"), Value: "/tmp/wildcardwithuser.txt", Origin: orig},
		{Key: config.MustNewKey("http", "https://sub.example.com/", "cookieFile"), Value: "/tmp/sub.txt", Origin: orig},
	}

	specChecks := []struct {
		url  string
		want string
	}{
		{"https://example.com", "/tmp/root.txt"},
		{"https://example.com/subdirectory", "/tmp/subdirectory.txt"},
		{"https://example.com/subdirectory/nested", "/tmp/subdirectory.txt"},
		{"https://user@example.com/", "/tmp/user.txt"},
		{"https://averylonguser@example.com/subdirectory", "/tmp/subdirectory.txt"},
		{"https://preceding.example.com", "/tmp/preceding.txt"},
		{"https://wildcard.example.com", "/tmp/wildcard.txt"},
		{"https://sub.example.com/wildcardwithsubdomain", "/tmp/sub.txt"},
		{"https://trailing.example.com", "/tmp/trailing.txt"},
		{"https://user@sub.example.com", "/tmp/sub.txt"},
		{"https://wildcard.example.org", "/tmp/multiwildcard.txt"},
	}
	cookieKey := config.MustNewKey("http", "", "cookieFile")
	for _, tc := range specChecks {
		e, ok, err := config.LookupURL(specEntries, cookieKey, tc.url)
		if err != nil || !ok {
			t.Fatalf("LookupURL(%q) = ok=%v, err=%v", tc.url, ok, err)
		}
		if e.Value != tc.want {
			t.Errorf("LookupURL(%q) = %q, want %q", tc.url, e.Value, tc.want)
		}
	}

	// Unnormalizable URL subsections MUST match nothing without failing LookupURL or LookupURLSection (`REQ-config-url-match`)!
	withBadSub := append(slices.Clone(specEntries),
		config.Entry{Key: config.MustNewKey("http", "not-a-url", "cookieFile"), Value: "/tmp/bad1.txt", Origin: orig},
		config.Entry{Key: config.MustNewKey("http", "https://host:99999", "cookieFile"), Value: "/tmp/bad2.txt", Origin: orig},
	)
	gotAfterBad, ok, err := config.LookupURL(withBadSub, cookieKey, "https://example.com")
	if err != nil || !ok || gotAfterBad.Value != "/tmp/root.txt" {
		t.Fatalf("LookupURL with unnormalizable subsections = (%+v, %v, %v), want /tmp/root.txt", gotAfterBad, ok, err)
	}
	secAfterBad, err := config.LookupURLSection(withBadSub, "http", "https://example.com")
	if err != nil || len(secAfterBad) != 1 || secAfterBad[0].Value != "/tmp/root.txt" {
		t.Fatalf("LookupURLSection with unnormalizable subsections = (%+v, %v)", secAfterBad, err)
	}

	// Invalid section names report IsSection=true with caller's exact Input (no synthetic ".probe" leak)!
	for _, badSec := range []string{"", "http.sub"} {
		_, sErr := config.LookupURLSection(specEntries, badSec, "https://example.com")
		var ikErr *config.InvalidKeyError
		if !errors.As(sErr, &ikErr) || !ikErr.IsSection || ikErr.Input != badSec {
			t.Fatalf("LookupURLSection(%q) err = %#v, want InvalidKeyError{Input:%q, IsSection:true}", badSec, sErr, badSec)
		}
	}

	// Unnormalizable URLs carrying secrets redact ConversionError.Value and Error()!
	_, secErr := config.NormalizeURL("https://alice:topsecret@example.com:99999/repo.git?token=qsec#fsec")
	var convErr *config.ConversionError
	if !errors.As(secErr, &convErr) {
		t.Fatalf("expected *config.ConversionError, got %v", secErr)
	}
	for _, secret := range []string{"topsecret", "qsec", "fsec"} {
		if strings.Contains(convErr.Value, secret) || strings.Contains(secErr.Error(), secret) {
			t.Fatalf("ConversionError leaked secret %q: Value=%q Error=%q", secret, convErr.Value, secErr.Error())
		}
	}
}

func TestNormalizeURLIdempotentProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-url-match")

	rapid.Check(t, func(rt *rapid.T) {
		scheme := rapid.SampledFrom([]string{"http", "HTTP", "https", "HTTPS", "ssh", "git", "file"}).Draw(rt, "scheme")
		user := rapid.SampledFrom([]string{"", "alice@", "bob:secret@", "%41%42@"}).Draw(rt, "user")
		host := rapid.SampledFrom([]string{"example.com", "Sub.Example.COM", "[::1]"}).Draw(rt, "host")
		port := rapid.SampledFrom([]string{"", ":", ":80", ":080", ":443", ":0443", ":8080", ":008080"}).Draw(rt, "port")
		path := rapid.SampledFrom([]string{"", "/", "/a/b/c", "/a/./b/../c/", "/%7euser/repo"}).Draw(rt, "path")

		raw := scheme + "://" + user + host + port + path
		n1, err := config.NormalizeURL(raw)
		if err != nil {
			rt.Fatalf("NormalizeURL(%q) error = %v", raw, err)
		}
		n2, err := config.NormalizeURL(n1.CanonicalURL())
		if err != nil {
			rt.Fatalf("second NormalizeURL(%q) error = %v", n1.CanonicalURL(), err)
		}
		if n1 != n2 {
			rt.Fatalf("NormalizeURL not idempotent: %+v != %+v", n1, n2)
		}
	})
}

func TestTranslateURLRewritesAndRewriteURL(t *testing.T) {
	t.Parallel()
	orig := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"}

	// 1. Valueless url.<base>.insteadOf or pushInsteadOf fails with ErrInvalidConfig.
	for _, field := range []string{"insteadOf", "pushInsteadOf"} {
		badView := config.NewViewWithSkips([]config.Entry{
			{Key: config.MustNewKey("url", "https://mirror.example/", field), Valueless: true, Origin: orig},
		}, nil)
		if _, _, err := config.TranslateURLRewrites(badView); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("TranslateURLRewrites(valueless %s) = %v, want ErrInvalidConfig", field, err)
		}
	}

	// 2. Equal-length prefixes tie-break by first-seen target base bucket (even when a second rule
	//    is appended to the first base later), and RewriteURL preserves Origin.Base + Key.
	tieView := config.NewViewWithSkips([]config.Entry{
		{Key: config.MustNewKey("url", "https://first.example/", "insteadOf"), Value: "git://x/", Origin: orig},
		{Key: config.MustNewKey("url", "https://second.example/", "insteadOf"), Value: "git://a/", Origin: orig},
		{Key: config.MustNewKey("url", "https://first.example/", "insteadOf"), Value: "git://a/", Origin: orig},
		{Key: config.MustNewKey("url", "ssh://push.example/", "pushInsteadOf"), Value: "https://first.example/", Origin: orig},
	}, nil)

	fetchRules, pushRules, err := config.TranslateURLRewrites(tieView)
	if err != nil {
		t.Fatalf("TranslateURLRewrites: %v", err)
	}
	gotFetch, gotOrig, changed := config.RewriteURL("git://a/repo.git", fetchRules)
	if !changed || gotFetch != "https://first.example/repo.git" || gotOrig.Key != "url.*.insteadof" || gotOrig.Base != "git://a/repo.git" {
		t.Fatalf("RewriteURL(fetch tie) = (%q, %+v, %v)", gotFetch, gotOrig, changed)
	}

	gotPush, gotPushOrig, pChanged := config.RewriteURL("https://first.example/repo.git", pushRules)
	if !pChanged || gotPush != "ssh://push.example/repo.git" || gotPushOrig.Key != "url.*.pushinsteadof" {
		t.Fatalf("RewriteURL(push) = (%q, %+v, %v)", gotPush, gotPushOrig, pChanged)
	}
}
