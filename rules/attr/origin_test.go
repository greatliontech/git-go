package attr_test

import (
	"testing"

	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestOriginAndDiagnosticEnums(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-sources",
		"REQ-worktree-rules-attr-default",
		"REQ-worktree-rules-attr-origin",
		"REQ-worktree-rules-diagnostics",
	)

	kindCases := []struct {
		kind  attr.SourceKind
		want  string
		valid bool
	}{
		{attr.SourceKind(0), "unset", false},
		{attr.SourceBuiltin, "builtin", true},
		{attr.SourceSystem, "system", true},
		{attr.SourceUser, "user", true},
		{attr.SourceTree, "tree", true},
		{attr.SourceLocal, "local", true},
		{attr.SourceInline, "inline", true},
		{attr.SourceKind(7), "SourceKind(7)", false},
	}
	for _, tc := range kindCases {
		if tc.kind.String() != tc.want || tc.kind.Valid() != tc.valid {
			t.Fatalf("SourceKind(%d) = (%q, %v), want (%q, %v)", tc.kind, tc.kind.String(), tc.kind.Valid(), tc.want, tc.valid)
		}
	}

	diagCases := []struct {
		kind  attr.DiagnosticKind
		want  string
		valid bool
	}{
		{attr.DiagnosticKind(0), "unset", false},
		{attr.DiagOversizedSource, "oversized-source", true},
		{attr.DiagOversizedLine, "oversized-line", true},
		{attr.DiagInvalidName, "invalid-name", true},
		{attr.DiagMacroDisallowed, "macro-disallowed", true},
		{attr.DiagNegativePattern, "negative-pattern", true},
		{attr.DiagnosticKind(6), "DiagnosticKind(6)", false},
	}
	for _, tc := range diagCases {
		if tc.kind.String() != tc.want || tc.kind.Valid() != tc.valid {
			t.Fatalf("DiagnosticKind(%d) = (%q, %v), want (%q, %v)", tc.kind, tc.kind.String(), tc.kind.Valid(), tc.want, tc.valid)
		}
	}

	var zeroSimple attr.SimpleOrigin
	if !zeroSimple.IsZero() {
		t.Fatal("zero SimpleOrigin.IsZero() = false")
	}
	nonZeroSimple := attr.SimpleOrigin{Kind: attr.SourceTree, Source: ".gitattributes", Line: 1, Pattern: "*.go"}
	if nonZeroSimple.IsZero() {
		t.Fatal("non-zero SimpleOrigin.IsZero() = true")
	}

	step := attr.MacroStep{
		Name:       "binary",
		Invocation: nonZeroSimple,
		Definition: attr.SimpleOrigin{Kind: attr.SourceBuiltin, Source: "[builtin]", Line: 1, Pattern: "[attr]binary"},
	}
	if step != (attr.MacroStep{
		Name:       "binary",
		Invocation: nonZeroSimple,
		Definition: attr.SimpleOrigin{Kind: attr.SourceBuiltin, Source: "[builtin]", Line: 1, Pattern: "[attr]binary"},
	}) {
		t.Fatal("MacroStep must be value-comparable")
	}

	var zeroOrigin attr.Origin
	if !zeroOrigin.IsZero() {
		t.Fatal("zero Origin.IsZero() = false")
	}
	emptySliceOrigin := attr.Origin{MacroChain: []attr.MacroStep{}}
	if !emptySliceOrigin.IsZero() {
		t.Fatal("Origin with empty MacroChain and zero scalar fields must report IsZero() = true")
	}
	chainOrigin := attr.Origin{MacroChain: []attr.MacroStep{step}}
	if chainOrigin.IsZero() {
		t.Fatal("Origin with non-empty MacroChain must report IsZero() = false")
	}

	d1 := attr.Diagnostic{Kind: attr.DiagNegativePattern, SourceKind: attr.SourceTree, Source: ".gitattributes", Line: 3, Detail: "neg"}
	d2 := d1
	if d1 != d2 {
		t.Fatal("Diagnostic values must be comparable")
	}
}

func TestRapidOriginIsZeroProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-worktree-rules-attr-default", "REQ-worktree-rules-attr-origin")

	rapid.Check(t, func(rt *rapid.T) {
		kind := attr.SourceKind(rapid.Uint8Range(0, 6).Draw(rt, "kind"))
		src := rapid.String().Draw(rt, "src")
		line := rapid.IntRange(0, 20).Draw(rt, "line")
		pat := rapid.String().Draw(rt, "pat")
		chainLen := rapid.IntRange(0, 2).Draw(rt, "chainLen")

		so := attr.SimpleOrigin{Kind: kind, Source: src, Line: line, Pattern: pat}
		wantSimpleZero := kind == 0 && src == "" && line == 0 && pat == ""
		if so.IsZero() != wantSimpleZero {
			rt.Fatalf("SimpleOrigin.IsZero() = %v, want %v for %+v", so.IsZero(), wantSimpleZero, so)
		}

		var chain []attr.MacroStep
		if chainLen > 0 {
			chain = make([]attr.MacroStep, chainLen)
		}
		orig := attr.Origin{Kind: kind, Source: src, Line: line, Pattern: pat, MacroChain: chain}
		wantZero := wantSimpleZero && chainLen == 0
		if orig.IsZero() != wantZero {
			rt.Fatalf("Origin.IsZero() = %v, want %v for %+v", orig.IsZero(), wantZero, orig)
		}
	})
}
