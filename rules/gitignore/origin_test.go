package gitignore_test

import (
	"strings"
	"testing"

	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSourceKindOriginAndDiagnosticTypes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-value-bytes",
		"REQ-worktree-rules-sources",
		"REQ-worktree-rules-ignore-origin",
		"REQ-worktree-rules-diagnostics",
	)

	// Zero value of SourceKind is unset (0) so Origin{} is unambiguously zero.
	var zeroKind gitignore.SourceKind
	if zeroKind.Valid() || zeroKind.String() != "unset" {
		t.Fatalf("zero SourceKind = (valid=%v, str=%q)", zeroKind.Valid(), zeroKind.String())
	}
	validKinds := []struct {
		kind gitignore.SourceKind
		name string
	}{
		{gitignore.SourceInline, "inline"},
		{gitignore.SourceTree, "tree"},
		{gitignore.SourceLocal, "local"},
		{gitignore.SourceUser, "user"},
		{gitignore.SourceExternal, "external"},
	}
	for _, tc := range validKinds {
		if !tc.kind.Valid() || tc.kind.String() != tc.name {
			t.Fatalf("SourceKind(%d) = (valid=%v, str=%q), want (true, %q)", tc.kind, tc.kind.Valid(), tc.kind.String(), tc.name)
		}
	}
	badKind := gitignore.SourceKind(42)
	if badKind.Valid() || !strings.Contains(badKind.String(), "42") {
		t.Fatalf("bad SourceKind = (valid=%v, str=%q)", badKind.Valid(), badKind.String())
	}

	// Origin comparability and IsZero.
	var zeroOrigin gitignore.Origin
	if !zeroOrigin.IsZero() {
		t.Fatal("Origin{} must be IsZero()")
	}
	orig := gitignore.Origin{
		Kind:     gitignore.SourceTree,
		Source:   "src/.gitignore",
		Line:     3,
		Pattern:  "!keep.go",
		Negative: true,
	}
	if orig.IsZero() || orig != (gitignore.Origin{
		Kind:     gitignore.SourceTree,
		Source:   "src/.gitignore",
		Line:     3,
		Pattern:  "!keep.go",
		Negative: true,
	}) {
		t.Fatalf("Origin equality/IsZero mismatch: %+v", orig)
	}

	// DiagnosticKind and Diagnostic comparability.
	var zeroDiagKind gitignore.DiagnosticKind
	if zeroDiagKind.Valid() || zeroDiagKind.String() != "unset" {
		t.Fatalf("zero DiagnosticKind = (valid=%v, str=%q)", zeroDiagKind.Valid(), zeroDiagKind.String())
	}
	if !gitignore.DiagOversizedSource.Valid() || gitignore.DiagOversizedSource.String() != "oversized-source" {
		t.Fatalf("DiagOversizedSource = (valid=%v, str=%q)", gitignore.DiagOversizedSource.Valid(), gitignore.DiagOversizedSource.String())
	}
	badDiagKind := gitignore.DiagnosticKind(77)
	if badDiagKind.Valid() || !strings.Contains(badDiagKind.String(), "77") {
		t.Fatalf("bad DiagnosticKind = (valid=%v, str=%q)", badDiagKind.Valid(), badDiagKind.String())
	}

	d1 := gitignore.Diagnostic{
		Kind:       gitignore.DiagOversizedSource,
		SourceKind: gitignore.SourceTree,
		Source:     ".gitignore",
		Size:       gitignore.MaxIgnoreSourceSize + 1,
		Limit:      gitignore.MaxIgnoreSourceSize,
	}
	d2 := d1
	if d1 != d2 {
		t.Fatal("Diagnostic values must be comparable")
	}
}

func TestRapidOriginAndEnumInvariants(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		rawKind := rapid.Uint8().Draw(t, "kind")
		sk := gitignore.SourceKind(rawKind)
		wantKindValid := rawKind >= 1 && rawKind <= 5
		if sk.Valid() != wantKindValid {
			t.Fatalf("SourceKind(%d).Valid() = %v, want %v", rawKind, sk.Valid(), wantKindValid)
		}
		if sk.String() == "" {
			t.Fatal("SourceKind.String() must be non-empty")
		}

		orig := gitignore.Origin{
			Kind:     sk,
			Source:   rapid.String().Draw(t, "src"),
			Line:     rapid.Int().Draw(t, "line"),
			Pattern:  rapid.String().Draw(t, "pattern"),
			Negative: rapid.Bool().Draw(t, "neg"),
		}
		wantZero := orig.Kind == 0 && orig.Source == "" && orig.Line == 0 && orig.Pattern == "" && !orig.Negative
		if orig.IsZero() != wantZero {
			t.Fatalf("Origin.IsZero() = %v, want %v for %+v", orig.IsZero(), wantZero, orig)
		}
	})
}
