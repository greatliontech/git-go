package refspec_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRefspecParseConstructAndWildcards(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-construct",
		"REQ-remote-operand-kinds",
		"REQ-remote-parser-model",
		"REQ-remote-mapping-construction",
		"REQ-remote-parse",
		"REQ-remote-parse-invalid",
		"REQ-remote-grammar",
		"REQ-remote-wildcard",
		"REQ-remote-fetch-forms",
		"REQ-remote-push-forms",
		"REQ-remote-precedence",
		"REQ-remote-success",
		"REQ-remote-live",
	)

	sha1Hex := strings.Repeat("a", 40)
	sha256Hex := strings.Repeat("b", 64)

	validCases := []struct {
		raw      string
		mode     refspec.Mode
		format   object.Format
		wantSrcK refspec.SourceKind
		wantSrc  string
		wantDstK refspec.DestinationKind
		wantDst  string
		force    bool
		negative bool
	}{
		{"+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1, refspec.SourcePattern, "refs/heads/*", refspec.DestPattern, "refs/remotes/origin/*", true, false},
		{"refs/heads/foo*bar:refs/remotes/origin/foo*bar", refspec.ModeFetch, object.SHA1, refspec.SourcePattern, "refs/heads/foo*bar", refspec.DestPattern, "refs/remotes/origin/foo*bar", false, false},
		{"^refs/heads/wip/*", refspec.ModeFetch, object.SHA1, refspec.SourcePattern, "refs/heads/wip/*", refspec.DestOmitted, "", false, true},
		{"", refspec.ModeFetch, object.SHA1, refspec.SourceName, "HEAD", refspec.DestOmitted, "", false, false},
		{":refs/heads/local", refspec.ModeFetch, object.SHA1, refspec.SourceName, "HEAD", refspec.DestName, "refs/heads/local", false, false},
		{"@:refs/heads/head-copy", refspec.ModeFetch, object.SHA1, refspec.SourceName, "HEAD", refspec.DestName, "refs/heads/head-copy", false, false},
		{"refs/heads/main:", refspec.ModeFetch, object.SHA1, refspec.SourceName, "refs/heads/main", refspec.DestEmpty, "", false, false},
		{sha1Hex + ":refs/heads/pinned", refspec.ModeFetch, object.SHA1, refspec.SourceObjectID, sha1Hex, refspec.DestName, "refs/heads/pinned", false, false},
		{sha256Hex, refspec.ModeFetch, object.SHA256, refspec.SourceObjectID, sha256Hex, refspec.DestOmitted, "", false, false},
		{":", refspec.ModePush, object.SHA1, refspec.SourceMatching, "", refspec.DestEmpty, "", false, false},
		{"+:", refspec.ModePush, object.SHA1, refspec.SourceMatching, "", refspec.DestEmpty, "", true, false},
		{":refs/heads/gone", refspec.ModePush, object.SHA1, refspec.SourceDelete, "", refspec.DestName, "refs/heads/gone", false, false},
		{"HEAD~2:refs/heads/main", refspec.ModePush, object.SHA1, refspec.SourceExpression, "HEAD~2", refspec.DestName, "refs/heads/main", false, false},
		{"HEAD:sub:refs/heads/main", refspec.ModePush, object.SHA1, refspec.SourceExpression, "HEAD:sub", refspec.DestName, "refs/heads/main", false, false},
		{":/fix bug:refs/heads/main", refspec.ModePush, object.SHA1, refspec.SourceExpression, ":/fix bug", refspec.DestName, "refs/heads/main", false, false},
		{"refs/heads/*", refspec.ModePush, object.SHA1, refspec.SourcePattern, "refs/heads/*", refspec.DestOmitted, "", false, false},
	}

	for _, tc := range validCases {
		s, err := refspec.Parse(tc.raw, tc.mode, tc.format)
		if err != nil {
			t.Fatalf("Parse(%q, %s, %s) failed: %v", tc.raw, tc.mode, tc.format, err)
		}
		if s.SourceKind() != tc.wantSrcK || s.Source() != tc.wantSrc || s.DestinationKind() != tc.wantDstK || s.Destination() != tc.wantDst || s.Force() != tc.force || s.Negative() != tc.negative {
			t.Fatalf("Parse(%q) = (src=%s:%q dst=%s:%q force=%v neg=%v)", tc.raw, s.SourceKind(), s.Source(), s.DestinationKind(), s.Destination(), s.Force(), s.Negative())
		}
		if tc.raw != "" && s.Provenance() != tc.raw {
			t.Fatalf("Provenance = %q, want %q", s.Provenance(), tc.raw)
		}
	}

	invalidCases := []struct {
		raw    string
		mode   refspec.Mode
		format object.Format
	}{
		{"refs/heads/main", refspec.ModeFetch, 0},
		{"refs/heads/main", refspec.ModeFetch, object.Format(99)},
		{"refs/heads/main", refspec.Mode(0), object.SHA1},
		{"+^refs/heads/main", refspec.ModeFetch, object.SHA1},
		{"^+refs/heads/main", refspec.ModeFetch, object.SHA1},
		{"^", refspec.ModeFetch, object.SHA1},
		{"^refs/heads/a:refs/heads/b", refspec.ModeFetch, object.SHA1},
		{"^" + sha1Hex, refspec.ModeFetch, object.SHA1},
		{"refs/heads/*", refspec.ModeFetch, object.SHA1}, // positive fetch wildcard requires RHS!
		{"refs/heads/*:refs/heads/main", refspec.ModeFetch, object.SHA1},
		{"refs/heads/main:refs/heads/*", refspec.ModeFetch, object.SHA1},
		{"refs/heads/*/*:refs/remotes/origin/*/*", refspec.ModeFetch, object.SHA1}, // >1 `*` forbidden!
		{"refs/heads/..bad:refs/heads/ok", refspec.ModeFetch, object.SHA1},
		{"refs/heads/ok.lock:refs/heads/ok", refspec.ModeFetch, object.SHA1},
		{"", refspec.ModePush, object.SHA1},
		{"refs/heads/main:", refspec.ModePush, object.SHA1}, // explicit empty dst invalid on push except `:`/`+:`!
		{"HEAD~1", refspec.ModePush, object.SHA1},           // expression without dst invalid on push!
		{":refs/heads/*", refspec.ModePush, object.SHA1},    // wildcard delete invalid!
	}

	for _, tc := range invalidCases {
		if s, err := refspec.Parse(tc.raw, tc.mode, tc.format); !errors.Is(err, refspec.ErrInvalidRefspec) {
			t.Fatalf("Parse(%q, %s, %v) = (%v, %v), expected ErrInvalidRefspec", tc.raw, tc.mode, tc.format, s, err)
		}
	}
	if _, err := refspec.ParseAll([]string{"refs/heads/main"}, refspec.ModeFetch, 0); !errors.Is(err, refspec.ErrInvalidRefspec) {
		t.Fatalf("ParseAll with zero format = %v, want ErrInvalidRefspec", err)
	}

	// Verify Construct produces the exact same semantic model as Parse (`REQ-remote-construct`, `REQ-remote-mapping-construction`),
	// including colon-bearing revision expressions and rejecting contradictory / misclassified fields.
	exprSpec, err := refspec.Construct(refspec.DirectSpec{
		Mode:            refspec.ModePush,
		SourceKind:      refspec.SourceExpression,
		Source:          "HEAD:subdir",
		DestinationKind: refspec.DestName,
		Destination:     "refs/heads/main",
	}, object.SHA1)
	if err != nil {
		t.Fatalf("Construct(HEAD:subdir): %v", err)
	}
	reparsedExpr, err := refspec.Parse(exprSpec.CanonicalString(), refspec.ModePush, object.SHA1)
	if err != nil || reparsedExpr.SourceKind() != refspec.SourceExpression || reparsedExpr.Source() != "HEAD:subdir" {
		t.Fatalf("round-trip Construct(HEAD:subdir) = (%v, %v)", reparsedExpr, err)
	}

	badConstructs := []struct {
		spec   refspec.DirectSpec
		format object.Format
	}{
		// Invalid format:
		{refspec.DirectSpec{Mode: refspec.ModeFetch, SourceKind: refspec.SourceName, Source: "main"}, 0},
		// Plain refspec name misclassified as SourceExpression:
		{refspec.DirectSpec{Mode: refspec.ModePush, SourceKind: refspec.SourceExpression, Source: "main", DestinationKind: refspec.DestName, Destination: "refs/heads/main"}, object.SHA1},
		// Leading '^' or unforced '+' in SourceExpression:
		{refspec.DirectSpec{Mode: refspec.ModePush, SourceKind: refspec.SourceExpression, Source: "^HEAD~1", DestinationKind: refspec.DestName, Destination: "refs/heads/main"}, object.SHA1},
		{refspec.DirectSpec{Mode: refspec.ModePush, SourceKind: refspec.SourceExpression, Source: "+HEAD~1", DestinationKind: refspec.DestName, Destination: "refs/heads/main"}, object.SHA1},
		// Contradictory fields on SourceMatching:
		{refspec.DirectSpec{Mode: refspec.ModePush, SourceKind: refspec.SourceMatching, DestinationKind: refspec.DestName, Destination: "refs/heads/main"}, object.SHA1},
		{refspec.DirectSpec{Mode: refspec.ModePush, SourceKind: refspec.SourceMatching, Source: "extra"}, object.SHA1},
		// Exact full hex OID passed as SourceName on fetch:
		{refspec.DirectSpec{Mode: refspec.ModeFetch, SourceKind: refspec.SourceName, Source: sha1Hex}, object.SHA1},
	}
	for i, bc := range badConstructs {
		if _, err := refspec.Construct(bc.spec, bc.format); !errors.Is(err, refspec.ErrInvalidRefspec) {
			t.Fatalf("badConstructs[%d] = %v, want ErrInvalidRefspec", i, err)
		}
	}

	direct, err := refspec.Construct(refspec.DirectSpec{
		Mode:            refspec.ModeFetch,
		Force:           true,
		SourceKind:      refspec.SourcePattern,
		SourcePattern:   refspec.WildcardPattern{Prefix: "refs/heads/", Suffix: ""},
		DestinationKind: refspec.DestPattern,
		DestPattern:     refspec.WildcardPattern{Prefix: "refs/remotes/origin/", Suffix: ""},
	}, object.SHA1)
	if err != nil {
		t.Fatalf("Construct: %v", err)
	}
	parsed, _ := refspec.Parse("+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1)
	if direct.CanonicalString() != parsed.CanonicalString() || direct.SourceKind() != parsed.SourceKind() || direct.DestinationKind() != parsed.DestinationKind() {
		t.Fatalf("Construct (%s) != Parse (%s)", direct, parsed)
	}
	mappedDst, ok := direct.MapSourceToDestination("refs/heads/feature/x")
	if !ok || mappedDst != "refs/remotes/origin/feature/x" {
		t.Fatalf("MapSourceToDestination = (%q, %v)", mappedDst, ok)
	}
	revSrc, ok := direct.MapDestinationToSource(mappedDst)
	if !ok || revSrc != "refs/heads/feature/x" {
		t.Fatalf("MapDestinationToSource = (%q, %v)", revSrc, ok)
	}

	// Property test: CanonicalString of every valid constructed wildcard spec round-trips identically through Parse!
	rapid.Check(t, func(rt *rapid.T) {
		mode := rapid.SampledFrom([]refspec.Mode{refspec.ModeFetch, refspec.ModePush}).Draw(rt, "mode")
		force := rapid.Bool().Draw(rt, "force")
		seg := rapid.StringMatching(`[a-z][a-z0-9_-]{0,6}`).Draw(rt, "seg")
		d, err := refspec.Construct(refspec.DirectSpec{
			Mode:            mode,
			Force:           force,
			SourceKind:      refspec.SourcePattern,
			SourcePattern:   refspec.WildcardPattern{Prefix: "refs/heads/" + seg + "/", Suffix: ""},
			DestinationKind: refspec.DestPattern,
			DestPattern:     refspec.WildcardPattern{Prefix: "refs/remotes/" + seg + "/", Suffix: ""},
		}, object.SHA1)
		if err != nil {
			rt.Fatal(err)
		}
		reparsed, err := refspec.Parse(d.CanonicalString(), mode, object.SHA1)
		if err != nil {
			rt.Fatalf("Parse(%q) failed: %v", d.CanonicalString(), err)
		}
		if reparsed.CanonicalString() != d.CanonicalString() || reparsed.Force() != d.Force() {
			rt.Fatalf("round-trip mismatch: %s vs %s", reparsed, d)
		}
	})
}
