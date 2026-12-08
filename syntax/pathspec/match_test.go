package pathspec_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestMatchKindsAndSubjectKinds(t *testing.T) {
	t.Parallel()

	kindCases := []struct {
		kind    pathspec.MatchKind
		wantStr string
		matched bool
	}{
		{pathspec.MatchNone, "none", false},
		{pathspec.MatchRecursive, "recursive", true},
		{pathspec.MatchWildcard, "wildcard", true},
		{pathspec.MatchExact, "exact", true},
		{pathspec.MatchKind(99), "MatchKind(99)", true},
	}
	for _, tc := range kindCases {
		if got := tc.kind.String(); got != tc.wantStr {
			t.Fatalf("MatchKind(%d).String() = %q, want %q", tc.kind, got, tc.wantStr)
		}
		if got := tc.kind.Matched(); got != tc.matched {
			t.Fatalf("MatchKind(%d).Matched() = %v, want %v", tc.kind, got, tc.matched)
		}
	}

	subjCases := []struct {
		kind    diff.SubjectKind
		wantStr string
	}{
		{diff.SubjectRegular, "regular"},
		{diff.SubjectDirectory, "directory"},
		{diff.SubjectSubmodule, "submodule"},
		{diff.SubjectKind(99), "SubjectKind(99)"},
	}
	for _, tc := range subjCases {
		if got := tc.kind.String(); got != tc.wantStr {
			t.Fatalf("tree.SubjectKind(%d).String() = %q, want %q", tc.kind, got, tc.wantStr)
		}
	}
}

func TestLiteralFirstDirectoryPrefixAndTrailingSlash(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-whole-path",
		"REQ-pathspec-literal-first",
		"REQ-pathspec-directory-prefix",
		"REQ-pathspec-literal",
		"REQ-pathspec-directory-subject",
		"REQ-pathspec-match-success",
		"REQ-pathspec-match-live",
	)

	// Literal comparison precedes wildcard interpretation (REQ-pathspec-literal-first,
	// REQ-pathspec-directory-prefix).
	psBracket := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{
			{Path: "["},
			{Path: "[", Mode: pathspec.PatternGlob},
		},
	})
	if how, err := psBracket.Match(context.Background(), "[", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchExact {
		t.Fatalf("Match(\"[\") = (%v, %v), want (MatchExact, nil)", how, err)
	}
	if how, err := psBracket.Match(context.Background(), "[/child.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchRecursive {
		t.Fatalf("Match(\"[/child.txt\") = (%v, %v), want (MatchRecursive, nil)", how, err)
	}

	psDir := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "a/b"}},
	})
	if how, err := psDir.Match(context.Background(), "a/b", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchExact {
		t.Fatalf("Match(\"a/b\") = (%v, %v), want (MatchExact, nil)", how, err)
	}
	if how, err := psDir.Match(context.Background(), "a/b/c.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchRecursive {
		t.Fatalf("Match(\"a/b/c.txt\") = (%v, %v), want (MatchRecursive, nil)", how, err)
	}
	if how, err := psDir.Match(context.Background(), "a/bc", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("Match(\"a/bc\") = (%v, %v), want (MatchNone, nil)", how, err)
	}
	if how, err := psDir.Match(context.Background(), "a", diff.SubjectDirectory, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("Match(\"a\", tree.SubjectDirectory) = (%v, %v), want (MatchNone, nil)", how, err)
	}

	// Literal mode disables wildcard and backslash interpretation (REQ-pathspec-literal).
	psLit := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: `a\*[b]`, Mode: pathspec.PatternLiteral}},
	})
	if how, err := psLit.Match(context.Background(), `a\*[b]`, diff.SubjectRegular, nil); err != nil || how != pathspec.MatchExact {
		t.Fatalf("psLit.Match exact = (%v, %v), want (MatchExact, nil)", how, err)
	}
	if how, err := psLit.Match(context.Background(), `a\*[b]/sub.txt`, diff.SubjectRegular, nil); err != nil || how != pathspec.MatchRecursive {
		t.Fatalf("psLit.Match recursive = (%v, %v), want (MatchRecursive, nil)", how, err)
	}
	if how, err := psLit.Match(context.Background(), `a\xyzb`, diff.SubjectRegular, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("psLit.Match wildcard expansion = (%v, %v), want (MatchNone, nil)", how, err)
	}

	// Pattern ending in '/' matches directory or submodule subject without '/' as
	// MatchExact, and does not match regular file subject (REQ-pathspec-directory-subject).
	psSlash := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "a/b/"}},
	})
	if how, err := psSlash.Match(context.Background(), "a/b", diff.SubjectDirectory, nil); err != nil || how != pathspec.MatchExact {
		t.Fatalf("psSlash.Match(tree.SubjectDirectory) = (%v, %v), want (MatchExact, nil)", how, err)
	}
	if how, err := psSlash.Match(context.Background(), "a/b", diff.SubjectSubmodule, nil); err != nil || how != pathspec.MatchExact {
		t.Fatalf("psSlash.Match(tree.SubjectSubmodule) = (%v, %v), want (MatchExact, nil)", how, err)
	}
	if how, err := psSlash.Match(context.Background(), "a/b", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("psSlash.Match(tree.SubjectRegular) = (%v, %v), want (MatchNone, nil)", how, err)
	}
	if how, err := psSlash.Match(context.Background(), "a/b/c.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchRecursive {
		t.Fatalf("psSlash.Match(\"a/b/c.txt\") = (%v, %v), want (MatchRecursive, nil)", how, err)
	}
}

func TestDefaultWildcardsOneStarGlobAndIcase(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-prefix-exact",
		"REQ-pathspec-default-wildcards",
		"REQ-pathspec-wildcard-prefix",
		"REQ-pathspec-one-star",
		"REQ-pathspec-glob",
		"REQ-pathspec-icase",
	)

	// Default wildcards cross '/' and use single-star suffix matching for leading '*' +
	// literal suffix (REQ-pathspec-default-wildcards, REQ-pathspec-wildcard-prefix, REQ-pathspec-one-star).
	psDefault := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{
			{Path: "dir/*.txt"},
			{Path: "dir/a?b.c"},
		},
	})
	if how, err := psDefault.Match(context.Background(), "dir/sub/deep/file.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchWildcard {
		t.Fatalf("psDefault OneStar across '/' = (%v, %v), want (MatchWildcard, nil)", how, err)
	}
	if how, err := psDefault.Match(context.Background(), "dir/a/b.c", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchWildcard {
		t.Fatalf("psDefault '?' matching '/' = (%v, %v), want (MatchWildcard, nil)", how, err)
	}

	// Glob mode uses pathname-mode wildmatch on the full item pattern after the
	// command prefix (REQ-pathspec-glob, REQ-pathspec-double-star, REQ-pathspec-other-stars).
	psGlob := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{
			{Path: "dir/*.txt", Mode: pathspec.PatternGlob},
			{Path: "di**/b.txt", Mode: pathspec.PatternGlob},
			{Path: "d*r**/b.txt", Mode: pathspec.PatternGlob},
		},
	})
	if how, err := psGlob.Match(context.Background(), "dir/file.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchWildcard {
		t.Fatalf("psGlob same-dir = (%v, %v), want (MatchWildcard, nil)", how, err)
	}
	if how, err := psGlob.Match(context.Background(), "dir/sub/file.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("psGlob across '/' with single '*' = (%v, %v), want (MatchNone, nil)", how, err)
	}
	// Component boundaries evaluate on the full pattern: di**/b.txt matches single
	// component dir/b.txt, NOT nested dir/sub/b.txt (consistent with rules/gitignore).
	if how, err := psGlob.Match(context.Background(), "dir/b.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchWildcard {
		t.Fatalf("psGlob di**/b.txt on dir/b.txt = (%v, %v), want (MatchWildcard, nil)", how, err)
	}
	if how, err := psGlob.Match(context.Background(), "dir/sub/b.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("psGlob di**/b.txt on dir/sub/b.txt = (%v, %v), want (MatchNone, nil)", how, err)
	}
	// Similarly, d*r**/b.txt does not treat '**' as component-bounded.
	psNonLeadingDoubleStar := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "d*r**/b.txt", Mode: pathspec.PatternGlob}},
	})
	if how, err := psNonLeadingDoubleStar.Match(context.Background(), "dir/sub/b.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("psGlob d*r**/b.txt on dir/sub/b.txt = (%v, %v), want (MatchNone, nil)", how, err)
	}

	// CaseFold folds outside the command prefix while keeping the command
	// prefix case-sensitive (REQ-pathspec-icase, REQ-pathspec-prefix-exact).
	psIcase := mustNew(t, pathspec.Spec{
		Prefix: "SubDir",
		Items:  []pathspec.ItemSpec{{Path: "Foo/*.TXT", CaseFold: true}},
	})
	if how, err := psIcase.Match(context.Background(), "SubDir/foo/bar.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchWildcard {
		t.Fatalf("psIcase matching prefix case = (%v, %v), want (MatchWildcard, nil)", how, err)
	}
	if how, err := psIcase.Match(context.Background(), "subdir/foo/bar.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("psIcase mismatched prefix case = (%v, %v), want (MatchNone, nil)", how, err)
	}
	if how, err := psIcase.Match(context.Background(), "SubDir", diff.SubjectDirectory, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("psIcase on command prefix directory itself = (%v, %v), want (MatchNone, nil)", how, err)
	}

	// Under CaseFold, wildmatch folds subject bytes and unescaped pattern letters,
	// but not escaped letters or individual bracket members (REQ-pathspec-icase).
	psEscUpper := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: `\A*`, CaseFold: true}},
	})
	if how, err := psEscUpper.Match(context.Background(), "a.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("psEscUpper.Match(\"a.txt\") = (%v, %v), want (MatchNone, nil)", how, err)
	}
	psEscLower := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: `\a*`, CaseFold: true}},
	})
	if how, err := psEscLower.Match(context.Background(), "A.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchWildcard {
		t.Fatalf("psEscLower.Match(\"A.txt\") = (%v, %v), want (MatchWildcard, nil)", how, err)
	}
}

func TestPositiveUnionExcludePrecedenceAndErrorOrder(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-match-class",
		"REQ-pathspec-positive-union",
		"REQ-pathspec-exclude",
		"REQ-pathspec-match-outcomes",
		"REQ-pathspec-path-first",
		"REQ-pathspec-cancel-first",
	)

	// Positive items combine by union returning the most specific match; exclude
	// removes any candidate regardless of positive specificity or ordering
	// (REQ-pathspec-match-class, REQ-pathspec-positive-union, REQ-pathspec-exclude).
	ps := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{
			{Path: "dir"},
			{Path: "dir/*.txt"},
			{Path: "dir/exact.txt"},
			{Path: "dir/excluded.txt", Exclude: true},
			{Path: "dir/excluded.txt"}, // later exact positive cannot override earlier exclusion
		},
	})
	if how, err := ps.Match(context.Background(), "dir/exact.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchExact {
		t.Fatalf("Match(\"dir/exact.txt\") = (%v, %v), want (MatchExact, nil)", how, err)
	}
	if how, err := ps.Match(context.Background(), "dir/other.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchWildcard {
		t.Fatalf("Match(\"dir/other.txt\") = (%v, %v), want (MatchWildcard, nil)", how, err)
	}
	if how, err := ps.Match(context.Background(), "dir/other.md", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchRecursive {
		t.Fatalf("Match(\"dir/other.md\") = (%v, %v), want (MatchRecursive, nil)", how, err)
	}
	if how, err := ps.Match(context.Background(), "dir/excluded.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("Match(\"dir/excluded.txt\") = (%v, %v), want (MatchNone, nil)", how, err)
	}

	// Error precedence in Match: outside-root precedes cancellation and attribute
	// access; cancellation precedes attribute access (REQ-pathspec-path-first,
	// REQ-pathspec-cancel-first, REQ-pathspec-match-outcomes).
	attrPS := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{
			Path:  "*.txt",
			Attrs: []pathspec.AttrPredicate{{Name: "text", Mode: attr.Set}},
		}},
	})
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()

	panicReader := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		t.Fatalf("attr.Reader must not be called when path is invalid or context is cancelled")
		return nil, nil
	})

	if _, err := attrPS.Match(cancelCtx, "../outside.txt", diff.SubjectRegular, panicReader); !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("Match invalid path with cancelled ctx = %v, want diff.ErrOutsideRoot", err)
	}
	if _, err := attrPS.Match(cancelCtx, "valid.txt", diff.SubjectRegular, panicReader); !errors.Is(err, context.Canceled) {
		t.Fatalf("Match valid path with cancelled ctx = %v, want context.Canceled", err)
	}

	var unavailErr *attr.UnavailableError
	_, nilReaderErr := attrPS.Match(context.Background(), "valid.txt", diff.SubjectRegular, nil)
	if !errors.Is(nilReaderErr, attr.ErrUnavailable) || !errors.As(nilReaderErr, &unavailErr) {
		t.Fatalf("Match with nil attr.Reader = %v, want *attr.UnavailableError", nilReaderErr)
	}

	rapid.Check(t, func(t *rapid.T) {
		subj := rapid.SampledFrom([]string{"a/b.txt", "a/b.bak", "c/d.txt"}).Draw(t, "subj")
		excl, err := pathspec.New(pathspec.Spec{
			Items: []pathspec.ItemSpec{
				{Path: "."},
				{Path: subj, Exclude: true},
				{Path: subj},
			},
		})
		if err != nil {
			t.Fatalf("New error: %v", err)
		}
		how, err := excl.Match(context.Background(), subj, diff.SubjectRegular, nil)
		if err != nil || how != pathspec.MatchNone {
			t.Fatalf("exclude must always win for %q: got (%v, %v)", subj, how, err)
		}
	})
}

func TestMatchMaxDepthLiteralVsWildcard(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-grep-depth")
	ctx := context.Background()

	// 1. Default root pathspec: maxDepth 0 selects immediate files only; maxDepth 1 allows one '/'.
	rootPS := mustNew(t, pathspec.Spec{})
	if how, err := rootPS.MatchMaxDepth(ctx, "top.txt", diff.SubjectRegular, 0, nil); err != nil || !how.Matched() {
		t.Fatalf("root maxDepth=0 'top.txt' = (%v, %v), want matched", how, err)
	}
	if how, err := rootPS.MatchMaxDepth(ctx, "dir/nested.txt", diff.SubjectRegular, 0, nil); err != nil || how.Matched() {
		t.Fatalf("root maxDepth=0 'dir/nested.txt' = (%v, %v), want MatchNone", how, err)
	}
	if how, err := rootPS.MatchMaxDepth(ctx, "dir/nested.txt", diff.SubjectRegular, 1, nil); err != nil || !how.Matched() {
		t.Fatalf("root maxDepth=1 'dir/nested.txt' = (%v, %v), want matched", how, err)
	}

	// 2. Literal prefix pathspec counts slashes strictly below the matched prefix.
	dirPS := mustNew(t, pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "dir"}}})
	if how, err := dirPS.MatchMaxDepth(ctx, "dir/immediate.txt", diff.SubjectRegular, 0, nil); err != nil || !how.Matched() {
		t.Fatalf("dir maxDepth=0 'dir/immediate.txt' = (%v, %v), want matched", how, err)
	}
	if how, err := dirPS.MatchMaxDepth(ctx, "dir/sub/deep.txt", diff.SubjectRegular, 0, nil); err != nil || how.Matched() {
		t.Fatalf("dir maxDepth=0 'dir/sub/deep.txt' = (%v, %v), want MatchNone", how, err)
	}

	// 3. Non-literal wildcard match ignores maxDepth, whereas PatternLiteral on wildcard-looking name enforces it.
	wildPS := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "*.txt"}},
	})
	if how, err := wildPS.MatchMaxDepth(ctx, "a/b/c/deep.txt", diff.SubjectRegular, 0, nil); err != nil || how != pathspec.MatchWildcard {
		t.Fatalf("wildcard '*.txt' maxDepth=0 on 'a/b/c/deep.txt' = (%v, %v), want MatchWildcard", how, err)
	}

	litWildPS := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "d*r", Mode: pathspec.PatternLiteral}},
	})
	if how, err := litWildPS.MatchMaxDepth(ctx, "d*r/immediate.txt", diff.SubjectRegular, 0, nil); err != nil || !how.Matched() {
		t.Fatalf("literal 'd*r' maxDepth=0 immediate = (%v, %v), want matched", how, err)
	}
	if how, err := litWildPS.MatchMaxDepth(ctx, "d*r/sub/deep.txt", diff.SubjectRegular, 0, nil); err != nil || how.Matched() {
		t.Fatalf("literal 'd*r' maxDepth=0 deep = (%v, %v), want MatchNone", how, err)
	}
}
