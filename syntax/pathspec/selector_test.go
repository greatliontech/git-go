package pathspec_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type customSubtreeMatcher struct {
	allowPrefix string
	suffix      string
}

func (m customSubtreeMatcher) Match(input string) bool {
	return strings.HasPrefix(input, m.allowPrefix) && strings.HasSuffix(input, m.suffix)
}

func (m customSubtreeMatcher) CanMatchInSubtree(childPrefix string) bool {
	return strings.HasPrefix(childPrefix, m.allowPrefix) || strings.HasPrefix(m.allowPrefix, childPrefix)
}

func TestSelectorAndStructuralSelectorContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-selector",
		"REQ-pathspec-structural-selector",
		"REQ-pathspec-selector-answers",
		"REQ-pathspec-selector-interest",
		"REQ-pathspec-selector-failure",
		"REQ-pathspec-selector-lifecycle",
		"REQ-pathspec-selector-answer-semantics",
		"REQ-pathspec-match-live",
	)

	ctx := context.Background()

	// Nil *Selector capability methods behave safely without panicking.
	var nilSel *pathspec.Selector
	if hw, anchors := nilSel.MaxDepthAnchors(); hw || anchors != nil {
		t.Fatalf("nil *Selector MaxDepthAnchors = (%v, %v), want (false, nil)", hw, anchors)
	}
	if nilSel.Pathspec().Prefix() != "" {
		t.Fatal("nil *Selector Pathspec() should be zero-value Pathspec")
	}
	nilWithAttrs := nilSel.WithAttrs(attr.EmptyReader())
	if _, ok := diff.UnwrapSelectorAs[diff.SiblingStopper](nilWithAttrs); ok {
		t.Fatal("pathspec.Selector must not implement diff.SiblingStopper")
	}
	if res, err := nilSel.Select(ctx, diff.SelectInput{
		Path:  "pkg",
		Kind:  diff.SubjectDirectory,
		Shape: diff.ShapeTopLevel,
	}); err != nil || !res.Select || diff.ShouldDescend(res, diff.SubjectDirectory, diff.ShapeTopLevel) {
		t.Fatalf("nilSel.Select ShapeTopLevel = (%+v, %v)", res, err)
	}
	if res, err := nilSel.SelectComponents(ctx, diff.StructuralSelectInput{
		Components: []string{"pkg"},
		Kind:       diff.SubjectDirectory,
		Shape:      diff.ShapeDirectories,
	}); err != nil || !res.Select || !diff.ShouldDescend(res, diff.SubjectDirectory, diff.ShapeDirectories) {
		t.Fatalf("nilSel.SelectComponents ShapeDirectories = (%+v, %v)", res, err)
	}

	// Verify MaxDepthAnchors collects explicit non-Exclude Match values and HasWildcard.
	anchorPS := mustNew(t, pathspec.Spec{
		Prefix: "sub",
		Items: []pathspec.ItemSpec{
			{Path: "a/b"},
			{Path: "skip", Exclude: true},
			{Path: "root/c", FromTop: true},
		},
	})
	hw, posMatches := anchorPS.Selector().MaxDepthAnchors()
	if hw || !slices.Equal(posMatches, []string{"sub/a/b", "root/c"}) {
		t.Fatalf("MaxDepthAnchors() = (%v, %v), want (false, [sub/a/b root/c])", hw, posMatches)
	}

	// Wrapped Selector preserves DepthAnchorProvider and StructuralSelector
	// through diff.UnwrapSelectorAs, without opting into SiblingStopper.
	wrapped := wrappingSelector{inner: anchorPS.Selector()}
	if _, ok := diff.UnwrapSelectorAs[diff.SiblingStopper](wrapped); ok {
		t.Fatalf("UnwrapSelectorAs[SiblingStopper] must be false on wrapped pathspec.Selector")
	}
	if dap, ok := diff.UnwrapSelectorAs[diff.DepthAnchorProvider](wrapped); !ok {
		t.Fatalf("UnwrapSelectorAs[DepthAnchorProvider] failed on wrapped Selector")
	} else if gotHW, gotPos := dap.MaxDepthAnchors(); gotHW || !slices.Equal(gotPos, []string{"sub/a/b", "root/c"}) {
		t.Fatalf("wrapped MaxDepthAnchors = (%v, %v)", gotHW, gotPos)
	}
	if _, ok := diff.UnwrapSelectorAs[diff.StructuralSelector](wrapped); !ok {
		t.Fatalf("UnwrapSelectorAs[StructuralSelector] failed on wrapped Selector")
	}

	// Custom Selector omitting Descendants leaves DescendantsUnknown, which
	// permits descent in expanded shapes while clearing StopSiblingScan
	// (REQ-pathspec-selector, REQ-pathspec-selector-interest, REQ-pathspec-selector-answer-semantics).
	customSel := diff.SelectorFunc(func(ctx context.Context, in diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{
			Select:          strings.HasSuffix(in.Path, ".go"),
			StopSiblingScan: true, // must be cleared for non-Git selectors
		}, nil
	})
	dirSel, err := diff.ApplySelector(ctx, customSel, diff.SelectInput{
		Path:  "pkg",
		Kind:  diff.SubjectDirectory,
		Shape: diff.ShapeFilesOnly,
	})
	if err != nil {
		t.Fatalf("ApplySelector unexpected error: %v", err)
	}
	if dirSel.Select || !diff.ShouldDescend(dirSel, diff.SubjectDirectory, diff.ShapeFilesOnly) || dirSel.StopSiblingScan {
		t.Fatalf("dirSel = %+v, want Select=false, ShouldDescend=true, StopSiblingScan=false", dirSel)
	}

	// StructuralSelector on Selector keeps stored slash-containing entry
	// names intact rather than splitting them into nested components across
	// literal, prefix, wildcard, and directory queries
	// (REQ-pathspec-structural-selector, REQ-pathspec-selector-lifecycle).
	psSlashDir := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "dir/stored"}},
	})
	callerComps := []string{"dir", "stored/slash.txt"}
	sRes, err := diff.ApplyStructuralSelector(ctx, psSlashDir.Selector(), diff.StructuralSelectInput{
		Components: callerComps,
		Kind:       diff.SubjectRegular,
		Shape:      diff.ShapeFilesOnly,
	})
	if err != nil || sRes.Select {
		t.Fatalf("stored slash component 'stored/slash.txt' must not match directory prefix 'dir/stored': (%+v, %v)", sRes, err)
	}
	if !slices.Equal(callerComps, []string{"dir", "stored/slash.txt"}) {
		t.Fatalf("callerComps mutated: %v", callerComps)
	}

	slashRejectCases := []struct {
		name  string
		spec  pathspec.Spec
		comps []string
		kind  diff.SubjectKind
		shape diff.Shape
	}{
		{
			name:  "exact 3-comp pattern vs 2-comp with slash in leaf",
			spec:  pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "dir/stored/slash.txt"}}},
			comps: []string{"dir", "stored/slash.txt"},
			kind:  diff.SubjectRegular,
			shape: diff.ShapeFilesOnly,
		},
		{
			name:  "glob 3-comp pattern vs 2-comp with slash in leaf",
			spec:  pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "dir/stored/*.txt", Mode: pathspec.PatternGlob}}},
			comps: []string{"dir", "stored/slash.txt"},
			kind:  diff.SubjectRegular,
			shape: diff.ShapeFilesOnly,
		},
		{
			name:  "glob double-star suffix vs 2-comp with slash in leaf",
			spec:  pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "**/*.txt", Mode: pathspec.PatternGlob}}},
			comps: []string{"dir", "stored/slash.txt"},
			kind:  diff.SubjectRegular,
			shape: diff.ShapeFilesOnly,
		},
		{
			name:  "ancestor slash component must not satisfy literal multi-comp prefix",
			spec:  pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "dir/stored"}}},
			comps: []string{"dir/stored", "slash.txt"},
			kind:  diff.SubjectRegular,
			shape: diff.ShapeFilesOnly,
		},
		{
			name:  "ancestor slash component must not satisfy command prefix",
			spec:  pathspec.Spec{Prefix: "dir/stored", Items: []pathspec.ItemSpec{{Path: "slash.txt"}}},
			comps: []string{"dir/stored", "slash.txt"},
			kind:  diff.SubjectRegular,
			shape: diff.ShapeFilesOnly,
		},
		{
			name:  "directory component with slash must not match nested literal item",
			spec:  pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "dir/stored/slash/x"}}},
			comps: []string{"dir", "stored/slash"},
			kind:  diff.SubjectDirectory,
			shape: diff.ShapeDirectories,
		},
	}
	for _, sc := range slashRejectCases {
		t.Run(sc.name, func(t *testing.T) {
			ps := mustNew(t, sc.spec)
			res, sErr := diff.ApplyStructuralSelector(ctx, ps.Selector(), diff.StructuralSelectInput{
				Components: sc.comps,
				Kind:       sc.kind,
				Shape:      sc.shape,
			})
			if sErr != nil || res.Select || (sc.kind == diff.SubjectDirectory && res.Descendants == diff.DescendantsInclude) {
				t.Fatalf("%s: got (%+v, %v), want Select=false and no descent", sc.name, res, sErr)
			}
		})
	}
	// Positive control: ancestor literal "dir" and ":(glob)dir/**" DO select entries inside "dir" whose leaf contains '/'.
	for _, posSpec := range []pathspec.Spec{
		{Items: []pathspec.ItemSpec{{Path: "dir"}}},
		{Items: []pathspec.ItemSpec{{Path: "dir/**", Mode: pathspec.PatternGlob}}},
	} {
		ps := mustNew(t, posSpec)
		res, sErr := diff.ApplyStructuralSelector(ctx, ps.Selector(), diff.StructuralSelectInput{
			Components: []string{"dir", "stored/slash.txt"},
			Kind:       diff.SubjectRegular,
			Shape:      diff.ShapeFilesOnly,
		})
		if sErr != nil || !res.Select {
			t.Fatalf("positive slash-leaf under %+v = (%+v, %v), want Select=true", posSpec, res, sErr)
		}
	}

	// Escaped slashes ('**\/*.txt') and bracket-enclosed slashes ('[a/b]/**')
	// work intact through SelectComponents when stored components contain '/'.
	psEscGlob := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: `**\/*.txt`, Mode: pathspec.PatternGlob}},
	})
	if res, sErr := diff.ApplyStructuralSelector(ctx, psEscGlob.Selector(), diff.StructuralSelectInput{
		Components: []string{"a/b"}, Kind: diff.SubjectDirectory, Shape: diff.ShapeFilesOnly,
	}); sErr != nil || res.Descendants != diff.DescendantsInclude {
		t.Fatalf("SelectComponents(**\\/*.txt, dir [a/b]) = (%+v, %v), want DescendantsInclude", res, sErr)
	}
	if res, sErr := diff.ApplyStructuralSelector(ctx, psEscGlob.Selector(), diff.StructuralSelectInput{
		Components: []string{"a/b", "c.txt"}, Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly,
	}); sErr != nil || !res.Select {
		t.Fatalf("SelectComponents(**\\/*.txt, [a/b, c.txt]) = (%+v, %v), want Select=true", res, sErr)
	}

	psBracketSlash := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: `[a/b]/**`, Mode: pathspec.PatternGlob}},
	})
	if res, sErr := diff.ApplyStructuralSelector(ctx, psBracketSlash.Selector(), diff.StructuralSelectInput{
		Components: []string{"a", "x/y"}, Kind: diff.SubjectDirectory, Shape: diff.ShapeFilesOnly,
	}); sErr != nil || res.Descendants != diff.DescendantsInclude {
		t.Fatalf("SelectComponents([a/b]/**, dir [a, x/y]) = (%+v, %v), want DescendantsInclude", res, sErr)
	}
	if res, sErr := diff.ApplyStructuralSelector(ctx, psBracketSlash.Selector(), diff.StructuralSelectInput{
		Components: []string{"a", "x/y"}, Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly,
	}); sErr != nil || !res.Select {
		t.Fatalf("SelectComponents([a/b]/**, [a, x/y]) = (%+v, %v), want Select=true", res, sErr)
	}

	// Shadowed wildcard items are pruned consistently in SelectComponents when
	// components contain '/' (ShapeFilesOnly).
	psShadowSlash := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{
			{Path: "*.txt"},
			{Path: "*.txt", Exclude: true},
		},
	})
	if res, sErr := diff.ApplyStructuralSelector(ctx, psShadowSlash.Selector(), diff.StructuralSelectInput{
		Components: []string{"dir/x"}, Kind: diff.SubjectDirectory, Shape: diff.ShapeFilesOnly,
	}); sErr != nil || res.Descendants != diff.DescendantsExclude {
		t.Fatalf("SelectComponents(shadowed *.txt, dir [dir/x]) = (%+v, %v), want DescendantsExclude", res, sErr)
	}

	// Consumer failure preservation and input validation precedence on
	// Selector.Select, SelectComponents, and SelectTreeEntry
	// (REQ-pathspec-selector-failure, REQ-pathspec-path-first, REQ-pathspec-cancel-first).
	attrPS := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{
			Path:  "*.go",
			Attrs: []pathspec.AttrPredicate{{Name: "text", Mode: attr.Set}},
		}},
	})
	if _, err := diff.ApplySelector(ctx, attrPS.Selector(), diff.SelectInput{
		Path: "a.go", Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly,
	}); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("ApplySelector missing attrs = %v, want attr.ErrUnavailable", err)
	}
	withAttrs := attrPS.Selector().WithAttrs(attr.MapReader(map[string]map[string]attr.State{
		"a.go": {"text": attr.SetState()},
	}))
	if got, err := diff.ApplySelector(ctx, withAttrs, diff.SelectInput{
		Path: "a.go", Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly,
	}); err != nil || !got.Select {
		t.Fatalf("ApplySelector WithAttrs = (%+v, %v), want Select=true", got, err)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := attrPS.Selector().Select(cancelCtx, diff.SelectInput{
		Path: "../escape", Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly,
	}); !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("Select invalid path with cancelled ctx = %v, want diff.ErrOutsideRoot", err)
	}
	if _, err := attrPS.Selector().Select(cancelCtx, diff.SelectInput{
		Path: "valid.go", Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Select valid path with cancelled ctx = %v, want context.Canceled", err)
	}
	if _, err := attrPS.Selector().SelectComponents(cancelCtx, diff.StructuralSelectInput{
		Components: nil, Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly,
	}); !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("SelectComponents empty = %v, want diff.ErrOutsideRoot", err)
	}
	if _, err := attrPS.Selector().SelectComponents(cancelCtx, diff.StructuralSelectInput{
		Components: []string{"a\x00b"}, Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly,
	}); !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("SelectComponents NUL = %v, want diff.ErrOutsideRoot", err)
	}
	if _, err := attrPS.Selector().SelectComponents(cancelCtx, diff.StructuralSelectInput{
		Components: []string{"valid"}, Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("SelectComponents cancelled ctx = %v, want context.Canceled", err)
	}
	if _, err := attrPS.SelectTreeEntry(cancelCtx, "no_trailing_slash", "a.go", diff.SubjectRegular, diff.ShapeFilesOnly, nil); !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("SelectTreeEntry bad base = %v, want diff.ErrOutsideRoot", err)
	}
	if _, err := attrPS.SelectTreeEntry(cancelCtx, "", "sub/slash", diff.SubjectRegular, diff.ShapeFilesOnly, nil); !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("SelectTreeEntry slash entryName = %v, want diff.ErrOutsideRoot", err)
	}
	if _, err := attrPS.SelectTreeEntry(cancelCtx, "", "a.go", diff.SubjectRegular, diff.ShapeFilesOnly, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("SelectTreeEntry cancelled ctx = %v, want context.Canceled", err)
	}
}

func TestCustomGlobCompilerSubtreeMatcherAndPlainFunc(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-selector-interest",
		"REQ-pathspec-pruning",
		"REQ-pathspec-pruning-sound",
	)

	// 1. Custom GlobCompiler returning a pattern.SubtreeMatcher enables exact
	// subtree pruning when CanMatchInSubtree returns false.
	subtreeCompiler := pattern.GlobCompilerFunc(func(pat string, opts pattern.GlobOptions) (pattern.Matcher, error) {
		return customSubtreeMatcher{allowPrefix: "keep/", suffix: ".go"}, nil
	})
	psSubtree := mustNew(t, pathspec.Spec{
		Items:        []pathspec.ItemSpec{{Path: "?*", Mode: pathspec.PatternGlob}},
		GlobCompiler: subtreeCompiler,
	})

	keepDir, err := psSubtree.SelectTreeEntry(context.Background(), "", "keep", diff.SubjectDirectory, diff.ShapeFilesOnly, nil)
	if err != nil || keepDir.Descendants != diff.DescendantsInclude {
		t.Fatalf("SelectTreeEntry('keep') with SubtreeMatcher = (%+v, %v), want DescendantsInclude", keepDir, err)
	}
	skipDir, err := psSubtree.SelectTreeEntry(context.Background(), "", "skip", diff.SubjectDirectory, diff.ShapeFilesOnly, nil)
	if err != nil || skipDir.Descendants != diff.DescendantsExclude {
		t.Fatalf("SelectTreeEntry('skip') with SubtreeMatcher = (%+v, %v), want DescendantsExclude", skipDir, err)
	}
	keepLeaf, err := psSubtree.SelectTreeEntry(context.Background(), "keep/", "main.go", diff.SubjectRegular, diff.ShapeFilesOnly, nil)
	if err != nil || !keepLeaf.Select {
		t.Fatalf("SelectTreeEntry('keep/main.go') with SubtreeMatcher = (%+v, %v), want Select=true", keepLeaf, err)
	}

	// 2. Custom GlobCompiler returning a plain pattern.Func (not implementing
	// pattern.SubtreeMatcher) conservatively permits traversal rather than
	// unsoundly pruning unknown subtrees (REQ-pathspec-selector-interest).
	plainCompiler := pattern.GlobCompilerFunc(func(pat string, opts pattern.GlobOptions) (pattern.Matcher, error) {
		return pattern.Func(func(input string) bool {
			return strings.HasPrefix(input, "keep/") && strings.HasSuffix(input, ".go")
		}), nil
	})
	psPlain := mustNew(t, pathspec.Spec{
		Items:        []pathspec.ItemSpec{{Path: "?*", Mode: pathspec.PatternGlob}},
		GlobCompiler: plainCompiler,
	})

	unknownDir, err := psPlain.SelectTreeEntry(context.Background(), "", "skip", diff.SubjectDirectory, diff.ShapeFilesOnly, nil)
	if err != nil || !unknownDir.Descendants.PermitsTraversal() {
		t.Fatalf("SelectTreeEntry('skip') with plain pattern.Func = (%+v, %v), want traversal permitted", unknownDir, err)
	}
	plainLeaf, err := psPlain.SelectTreeEntry(context.Background(), "keep/", "main.go", diff.SubjectRegular, diff.ShapeFilesOnly, nil)
	if err != nil || !plainLeaf.Select {
		t.Fatalf("SelectTreeEntry('keep/main.go') with plain pattern.Func = (%+v, %v), want Select=true", plainLeaf, err)
	}

	// 3. Custom GlobCompiler whose pattern starts with literal bytes ("dir/?*")
	// must NOT be pruned by wildmatch's NoWildcardLen heuristic when the custom
	// matcher accepts paths outside "dir/" (REQ-pathspec-pruning-sound).
	suffixCustomCompiler := pattern.GlobCompilerFunc(func(pat string, opts pattern.GlobOptions) (pattern.Matcher, error) {
		return pattern.Func(func(s string) bool {
			return strings.HasSuffix(s, ".custom")
		}), nil
	})
	psCustomPrefix := mustParseWithCompiler(t, "", pathspec.ScopeWholeTree, suffixCustomCompiler, ":(glob,icase)dir/?*")
	otherDirSel, err := psCustomPrefix.SelectTreeEntry(context.Background(), "", "other", diff.SubjectDirectory, diff.ShapeFilesOnly, nil)
	if err != nil || !otherDirSel.Descendants.PermitsTraversal() {
		t.Fatalf("SelectTreeEntry('other') with custom GlobCompiler = (%+v, %v), want traversal permitted", otherDirSel, err)
	}
	otherFileSel, err := psCustomPrefix.SelectTreeEntry(context.Background(), "other/", "x.custom", diff.SubjectRegular, diff.ShapeFilesOnly, nil)
	if err != nil || !otherFileSel.Select {
		t.Fatalf("SelectTreeEntry('other/x.custom') with custom GlobCompiler = (%+v, %v), want Select=true", otherFileSel, err)
	}
	// Custom GlobCompiler is also honored in SelectComponents with slash-containing components.
	if compDirSel, cErr := psCustomPrefix.Selector().SelectComponents(context.Background(), diff.StructuralSelectInput{
		Components: []string{"other/x"}, Kind: diff.SubjectDirectory, Shape: diff.ShapeFilesOnly,
	}); cErr != nil || !compDirSel.Descendants.PermitsTraversal() {
		t.Fatalf("SelectComponents([other/x]) with custom GlobCompiler = (%+v, %v), want traversal permitted", compDirSel, cErr)
	}
	if compFileSel, cErr := psCustomPrefix.Selector().SelectComponents(context.Background(), diff.StructuralSelectInput{
		Components: []string{"other", "a/b.custom"}, Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly,
	}); cErr != nil || !compFileSel.Select {
		t.Fatalf("SelectComponents([other, a/b.custom]) with custom GlobCompiler = (%+v, %v), want Select=true", compFileSel, cErr)
	}
}

func TestTreeEntrySelectionShapesLeadingWildcardAttributesAndExclusion(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-tree-shape",
		"REQ-pathspec-leading-directory",
		"REQ-pathspec-wildcard-directory",
		"REQ-pathspec-tree-attributes",
		"REQ-pathspec-tree-exclusion",
		"REQ-pathspec-pruning",
		"REQ-pathspec-pruning-sound",
	)

	// -- dir/a.txt yields 'dir' in ShapeTopLevel, 'dir/a.txt' in ShapeFilesOnly,
	// and both in ShapeDirectories (REQ-pathspec-tree-shape, REQ-pathspec-leading-directory).
	ps := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "dir/a.txt"}},
	})

	topDir, err := ps.SelectTreeEntry(context.Background(), "", "dir", diff.SubjectDirectory, diff.ShapeTopLevel, nil)
	if err != nil || !topDir.Select || diff.ShouldDescend(topDir, diff.SubjectDirectory, diff.ShapeTopLevel) {
		t.Fatalf("ShapeTopLevel 'dir' = (%+v, %v)", topDir, err)
	}
	filesDir, err := ps.SelectTreeEntry(context.Background(), "", "dir", diff.SubjectDirectory, diff.ShapeFilesOnly, nil)
	if err != nil || filesDir.Select || !diff.ShouldDescend(filesDir, diff.SubjectDirectory, diff.ShapeFilesOnly) {
		t.Fatalf("ShapeFilesOnly 'dir' = (%+v, %v)", filesDir, err)
	}
	dirsDir, err := ps.SelectTreeEntry(context.Background(), "", "dir", diff.SubjectDirectory, diff.ShapeDirectories, nil)
	if err != nil || !dirsDir.Select || !diff.ShouldDescend(dirsDir, diff.SubjectDirectory, diff.ShapeDirectories) {
		t.Fatalf("ShapeDirectories 'dir' = (%+v, %v)", dirsDir, err)
	}
	leafFile, err := ps.SelectTreeEntry(context.Background(), "dir/", "a.txt", diff.SubjectRegular, diff.ShapeFilesOnly, nil)
	if err != nil || !leafFile.Select {
		t.Fatalf("ShapeFilesOnly 'dir/a.txt' = (%+v, %v)", leafFile, err)
	}

	// Escaped literal directory name '\[dir\]/a*.txt' matches '[dir]/a1.txt'
	// consistently across both Match and SelectTreeEntry, while unescaped
	// '[dir]/a*.txt' treats '[dir]' as a bracket class.
	psBracketDir := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: `\[dir\]/a*.txt`}},
	})
	bracketLeaf, err := psBracketDir.SelectTreeEntry(context.Background(), "[dir]/", "a1.txt", diff.SubjectRegular, diff.ShapeFilesOnly, nil)
	if err != nil || !bracketLeaf.Select {
		t.Fatalf("ShapeFilesOnly '[dir]/a1.txt' = (%+v, %v), want Select=true", bracketLeaf, err)
	}
	if how, mErr := psBracketDir.Match(context.Background(), "[dir]/a1.txt", diff.SubjectRegular, nil); mErr != nil || how != pathspec.MatchWildcard {
		t.Fatalf("Match('[dir]/a1.txt') = (%v, %v), want MatchWildcard", how, mErr)
	}

	// Submodule entry interest: 'sub' has interest for 'sub' and 'sub/', but NOT
	// for 'sub/x', and never descends (REQ-pathspec-leading-directory).
	psSubSlash := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "sub/"}},
	})
	subSlashSel, err := psSubSlash.SelectTreeEntry(context.Background(), "", "sub", diff.SubjectSubmodule, diff.ShapeFilesOnly, nil)
	if err != nil || !subSlashSel.Select || diff.ShouldDescend(subSlashSel, diff.SubjectSubmodule, diff.ShapeFilesOnly) {
		t.Fatalf("submodule 'sub' for 'sub/' = (%+v, %v)", subSlashSel, err)
	}
	psSubChild := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "sub/x"}},
	})
	subChildSel, err := psSubChild.SelectTreeEntry(context.Background(), "", "sub", diff.SubjectSubmodule, diff.ShapeFilesOnly, nil)
	if err != nil || subChildSel.Select {
		t.Fatalf("submodule 'sub' for 'sub/x' = (%+v, %v), want Select=false", subChildSel, err)
	}

	// Wildcard directory interest & pruning: for :(glob)dir/*.txt at root, even
	// 'Dir' has entry interest in ShapeDirectories, while its subtree 'Dir/' is
	// pruned (DescendantsExclude) because 'Dir/' fails dirBaseCompatibleWithWildcard
	// (REQ-pathspec-wildcard-directory, REQ-pathspec-pruning).
	psGlob := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "dir/*.txt", Mode: pathspec.PatternGlob}},
	})
	upperDirTop, err := psGlob.SelectTreeEntry(context.Background(), "", "Dir", diff.SubjectDirectory, diff.ShapeTopLevel, nil)
	if err != nil || upperDirTop.Select {
		t.Fatalf("ShapeTopLevel 'Dir' for dir/*.txt = (%+v, %v), want Select=false", upperDirTop, err)
	}
	upperDirRec, err := psGlob.SelectTreeEntry(context.Background(), "", "Dir", diff.SubjectDirectory, diff.ShapeDirectories, nil)
	if err != nil || !upperDirRec.Select || upperDirRec.Descendants != diff.DescendantsExclude {
		t.Fatalf("ShapeDirectories 'Dir' for dir/*.txt = (%+v, %v), want Select=true, Descendants=DescendantsExclude", upperDirRec, err)
	}
	lowerDirFiles, err := psGlob.SelectTreeEntry(context.Background(), "", "dir", diff.SubjectDirectory, diff.ShapeFilesOnly, nil)
	if err != nil || lowerDirFiles.Select || lowerDirFiles.Descendants != diff.DescendantsInclude {
		t.Fatalf("ShapeFilesOnly 'dir' for dir/*.txt = (%+v, %v), want Select=false, Descendants=DescendantsInclude", lowerDirFiles, err)
	}
	subDirFiles, err := psGlob.SelectTreeEntry(context.Background(), "dir/", "sub", diff.SubjectDirectory, diff.ShapeFilesOnly, nil)
	if err != nil || subDirFiles.Select || subDirFiles.Descendants != diff.DescendantsExclude {
		t.Fatalf("ShapeFilesOnly 'dir/sub' for dir/*.txt = (%+v, %v), want Select=false, Descendants=DescendantsExclude", subDirFiles, err)
	}

	// Directory attribute exemption: attribute predicates MUST NOT remove a
	// directory's tree-entry interest or trigger attribute lookup for that
	// directory (REQ-pathspec-tree-attributes, REQ-pathspec-pruning-sound).
	psAttr := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{
			Path:  "dir/a.txt",
			Attrs: []pathspec.AttrPredicate{{Name: "special", Mode: attr.Set}},
		}},
	})
	forbidDirAttrReader := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		if path == "dir" {
			t.Fatalf("attr.Reader must not be queried for directory 'dir'")
		}
		return []attr.State{attr.SetState()}, nil
	})
	attrDirSel, err := psAttr.SelectTreeEntry(context.Background(), "", "dir", diff.SubjectDirectory, diff.ShapeDirectories, forbidDirAttrReader)
	if err != nil || !attrDirSel.Select || attrDirSel.Descendants != diff.DescendantsInclude {
		t.Fatalf("ShapeDirectories 'dir' with attr predicate = (%+v, %v)", attrDirSel, err)
	}

	// Directory exclusion: -r -t -- dir :!dir retains 'dir' as a directory row
	// (entry interest only at root) while pruning its descendants because ':!dir'
	// gives all-descendant interest inside 'dir/' (REQ-pathspec-tree-exclusion, REQ-pathspec-pruning).
	psDirExcl := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{
			{Path: "dir"},
			{Path: "dir", Exclude: true},
		},
	})
	dirExclRoot, err := psDirExcl.SelectTreeEntry(context.Background(), "", "dir", diff.SubjectDirectory, diff.ShapeDirectories, nil)
	if err != nil || !dirExclRoot.Select || dirExclRoot.Descendants != diff.DescendantsExclude {
		t.Fatalf("-r -t -- dir :!dir on 'dir' = (%+v, %v), want Select=true, Descendants=DescendantsExclude", dirExclRoot, err)
	}
	dirExclChild, err := psDirExcl.SelectTreeEntry(context.Background(), "dir/", "sub", diff.SubjectDirectory, diff.ShapeDirectories, nil)
	if err != nil || dirExclChild.Select {
		t.Fatalf("-r -t -- dir :!dir on 'dir/sub' = (%+v, %v), want Select=false", dirExclChild, err)
	}
}

func TestTreeEarlyStopOutOfOrderEntries(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-tree-early-stop")

	// Stored tree sequence: "z", "a" (REQ-pathspec-tree-early-stop).
	entries := []string{"z", "a"}
	runSequence := func(ps pathspec.Pathspec) []string {
		var selected []string
		for _, name := range entries {
			sel, err := ps.SelectTreeEntry(context.Background(), "", name, diff.SubjectRegular, diff.ShapeFilesOnly, nil)
			if err != nil {
				t.Fatalf("SelectTreeEntry(%q) error: %v", name, err)
			}
			if sel.StopSiblingScan {
				break
			}
			if sel.Select {
				selected = append(selected, name)
			}
		}
		return selected
	}

	// No pathspec -> yields both ["z", "a"].
	if got := runSequence(mustNew(t, pathspec.Spec{})); !slices.Equal(got, []string{"z", "a"}) {
		t.Fatalf("empty pathspec on [z, a] = %v, want [z a]", got)
	}
	// -- a -> evaluates each stored entry independently without early-stopping on "z", yielding ["a"].
	if got := runSequence(mustNew(t, pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "a"}}})); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("-- a on [z, a] = %v, want [a]", got)
	}
	// -- a z -> yields both ["z", "a"].
	if got := runSequence(mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "a"}, {Path: "z"}},
	})); !slices.Equal(got, []string{"z", "a"}) {
		t.Fatalf("-- a z on [z, a] = %v, want [z a]", got)
	}
	// -- 'a*' -> yields ["a"].
	if got := runSequence(mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "a*"}},
	})); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("-- 'a*' on [z, a] = %v, want [a]", got)
	}
	// -- ':(icase)a' -> yields ["a"].
	if got := runSequence(mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "a", CaseFold: true}},
	})); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("-- ':(icase)a' on [z, a] = %v, want [a]", got)
	}
}

func TestTreeWalkAndTreesWithPathspecSelector(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-selector",
		"REQ-pathspec-structural-selector",
		"REQ-pathspec-selector-answer-semantics",
		"REQ-pathspec-selector-failure",
		"REQ-pathspec-tree-early-stop",
		"REQ-pathspec-tree-attributes",
		"REQ-pathspec-attribute-missing",
	)

	ctx := context.Background()

	// Build an in-memory tree:
	//   dir/a.txt
	//   dir/b.bak
	//   dir/sub/c.txt
	//   other/x.txt
	//   root.txt
	subTree := newTestTree(
		object.SHA1,
		makeBlobEntry("c.txt", object.ModeRegular, []byte("c\n")),
	)
	dirTree := newTestTree(
		object.SHA1,
		makeBlobEntry("a.txt", object.ModeRegular, []byte("a\n")),
		makeBlobEntry("b.bak", object.ModeRegular, []byte("b\n")),
		makeDirEntry("sub", subTree),
	)
	otherTree := newTestTree(
		object.SHA1,
		makeBlobEntry("x.txt", object.ModeRegular, []byte("x\n")),
	)
	rootTree := newTestTree(
		object.SHA1,
		makeDirEntry("dir", dirTree),
		makeDirEntry("other", otherTree),
		makeBlobEntry("root.txt", object.ModeRegular, []byte("root\n")),
	)

	collectPaths := func(diffs []diff.TreeDifference) []string {
		out := make([]string, len(diffs))
		for i, d := range diffs {
			out[i] = d.Path
		}
		return out
	}

	// 1. Attribute pathspec integration via SelectorWithAttrs and WithAttrs, plus
	// missing-reader failure propagation through tree.Trees and tree.Walk.
	attrPS := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{
			{
				Path: "*.txt",
				Attrs: []pathspec.AttrPredicate{
					{Name: "text", Mode: attr.Set},
					{Name: "eol", Mode: attr.Value, Value: "lf"},
				},
			},
			{
				Path:    "other",
				Exclude: true,
			},
		},
	})
	rules := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		if path == "dir" || path == "dir/sub" || path == "other" {
			t.Fatalf("attr.Reader must not be queried for directory %q", path)
		}
		if path == "dir/a.txt" || path == "dir/sub/c.txt" || path == "other/x.txt" {
			return []attr.State{attr.SetState(), attr.ValueState("lf")}, nil
		}
		return []attr.State{attr.UnsetState(), attr.UnspecifiedState()}, nil
	})

	attrDiffs, err := diff.Trees(ctx, nil, rootTree, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: attrPS.SelectorWithAttrs(rules),
	})
	if err != nil {
		t.Fatalf("tree.Trees with SelectorWithAttrs failed: %v", err)
	}
	if got := collectPaths(attrDiffs); !slices.Equal(got, []string{"dir/a.txt", "dir/sub/c.txt"}) {
		t.Fatalf("SelectorWithAttrs paths = %v, want [dir/a.txt dir/sub/c.txt]", got)
	}

	var walkedPaths []string
	for d, wErr := range diff.WalkTrees(ctx, nil, rootTree, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: attrPS.Selector().WithAttrs(rules),
	}) {
		if wErr != nil {
			t.Fatalf("tree.Walk with WithAttrs failed: %v", wErr)
		}
		walkedPaths = append(walkedPaths, d.Path)
	}
	if !slices.Equal(walkedPaths, []string{"dir/a.txt", "dir/sub/c.txt"}) {
		t.Fatalf("Walk WithAttrs paths = %v, want [dir/a.txt dir/sub/c.txt]", walkedPaths)
	}

	// Missing attr.Reader surfaces attr.ErrUnavailable through tree.Trees.
	if _, err := diff.Trees(ctx, nil, rootTree, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: attrPS.Selector(),
	}); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("tree.Trees with missing attr.Reader = %v, want attr.ErrUnavailable", err)
	}

	// 2. --max-depth=0 and --max-depth=1 anchored at root or positive pathspec items.
	emptyPS := mustNew(t, pathspec.Spec{})
	rootDepth0, err := diff.Trees(ctx, nil, rootTree, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: emptyPS.Selector(),
		MaxDepth: opt.Of(0),
	})
	if err != nil {
		t.Fatalf("tree.Trees root MaxDepth=0 failed: %v", err)
	}
	if got := collectPaths(rootDepth0); !slices.Equal(got, []string{"dir", "other", "root.txt"}) {
		t.Fatalf("root MaxDepth=0 paths = %v, want [dir other root.txt]", got)
	}
	if rootDepth0[0].New.Mode != object.ModeDir || rootDepth0[1].New.Mode != object.ModeDir {
		t.Fatalf("root MaxDepth=0 directory modes = (%v, %v), want ModeDir", rootDepth0[0].New.Mode, rootDepth0[1].New.Mode)
	}

	dirAnchorPS := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "dir"}},
	})
	dirDepth0, err := diff.Trees(ctx, nil, rootTree, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: dirAnchorPS.Selector(),
		MaxDepth: opt.Of(0),
	})
	if err != nil {
		t.Fatalf("tree.Trees --max-depth=0 -- dir failed: %v", err)
	}
	if got := collectPaths(dirDepth0); !slices.Equal(got, []string{"dir"}) {
		t.Fatalf("--max-depth=0 -- dir paths = %v, want [dir]", got)
	}

	dirDepth1, err := diff.Trees(ctx, nil, rootTree, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: dirAnchorPS.Selector(),
		MaxDepth: opt.Of(1),
	})
	if err != nil {
		t.Fatalf("tree.Trees --max-depth=1 -- dir failed: %v", err)
	}
	if got := collectPaths(dirDepth1); !slices.Equal(got, []string{"dir/a.txt", "dir/b.bak", "dir/sub"}) {
		t.Fatalf("--max-depth=1 -- dir paths = %v, want [dir/a.txt dir/b.bak dir/sub]", got)
	}

	subAnchorPS := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "dir/sub"}},
	})
	subDepth0, err := diff.Trees(ctx, nil, rootTree, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: subAnchorPS.Selector(),
		MaxDepth: opt.Of(0),
	})
	if err != nil {
		t.Fatalf("tree.Trees --max-depth=0 -- dir/sub failed: %v", err)
	}
	if got := collectPaths(subDepth0); !slices.Equal(got, []string{"dir/sub"}) {
		t.Fatalf("--max-depth=0 -- dir/sub paths = %v, want [dir/sub]", got)
	}

	// 3. Wildcard --max-depth rejection via DepthAnchorProvider.
	for _, wildItems := range [][]pathspec.ItemSpec{
		{{Path: "*.txt"}},
		{{Path: "*.bak", Exclude: true}},
	} {
		wildPS := mustNew(t, pathspec.Spec{Items: wildItems})
		if _, err := diff.Trees(ctx, nil, rootTree, diff.TreeWalkOptions{
			Shape:    diff.ShapeFilesOnly,
			Selector: wildPS.Selector(),
			MaxDepth: opt.Of(0),
		}); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
			t.Fatalf("tree.Trees wildcard %+v with MaxDepth=0 = %v, want diff.ErrInvalidComparisonOptions", wildItems, err)
		}
	}

	// 4. Out-of-order sibling evaluation without early stop (REQ-pathspec-tree-early-stop) through diff.Trees.
	outOfOrderTree := newTestTree(
		object.SHA1,
		makeBlobEntry("z", object.ModeRegular, []byte("z\n")),
		makeBlobEntry("a", object.ModeRegular, []byte("a\n")),
	)
	walkOutOfOrder := func(sel diff.Selector) []string {
		diffs, tErr := diff.Trees(ctx, nil, outOfOrderTree, diff.TreeWalkOptions{
			Shape:    diff.ShapeFilesOnly,
			Selector: sel,
		})
		if tErr != nil {
			t.Fatalf("tree.Trees on out-of-order tree failed: %v", tErr)
		}
		return collectPaths(diffs)
	}

	if got := walkOutOfOrder(mustNew(t, pathspec.Spec{}).Selector()); !slices.Equal(got, []string{"z", "a"}) {
		t.Fatalf("empty pathspec on out-of-order tree = %v, want [z a]", got)
	}
	if got := walkOutOfOrder(mustNew(t, pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "a"}}}).Selector()); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("-- a on out-of-order tree = %v, want [a]", got)
	}
	if got := walkOutOfOrder(mustNew(t, pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "a"}, {Path: "z"}}}).Selector()); !slices.Equal(got, []string{"z", "a"}) {
		t.Fatalf("-- a z on out-of-order tree = %v, want [z a]", got)
	}
	if got := walkOutOfOrder(mustNew(t, pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "a*"}}}).Selector()); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("-- a* on out-of-order tree = %v, want [a]", got)
	}
	if got := walkOutOfOrder(mustNew(t, pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "a", CaseFold: true}}}).Selector()); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("-- :(icase)a on out-of-order tree = %v, want [a]", got)
	}

	// Non-SiblingStopper custom SelectorFunc setting StopSiblingScan=true must NOT
	// stop the tree walk from visiting later sibling "a".
	nonStopper := diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		if in.Path == "z" {
			return diff.Selection{Select: false, StopSiblingScan: true}, nil
		}
		return diff.Selection{Select: in.Path == "a"}, nil
	})
	if got := walkOutOfOrder(nonStopper); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("non-SiblingStopper on out-of-order tree = %v, want [a]", got)
	}
}

func TestSelectionPlacementPreVersusPost(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-selection-placement")

	// Demonstrate that a post-detection selector restricting final differences
	// does not restrict the earlier candidate universe needed to find rename/copy
	// sources (REQ-pathspec-selection-placement).
	type candidate struct {
		path string
		kind diff.SubjectKind
	}
	universe := []candidate{
		{path: "src/old.go", kind: diff.SubjectRegular},
		{path: "dst/new.go", kind: diff.SubjectRegular},
	}

	postSel := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "dst/"}},
	}).Selector()

	// Preselection (nil): full candidate universe remains available as rename sources.
	var preCandidates []string
	for _, c := range universe {
		sel, err := diff.ApplySelector(context.Background(), nil, diff.SelectInput{
			Path: c.path, Kind: c.kind, Shape: diff.ShapeFilesOnly,
		})
		if err != nil {
			t.Fatal(err)
		}
		if sel.Select {
			preCandidates = append(preCandidates, c.path)
		}
	}
	if !slices.Equal(preCandidates, []string{"src/old.go", "dst/new.go"}) {
		t.Fatalf("preCandidates = %v, want full universe", preCandidates)
	}

	// Postselection (postSel): restricts final emitted paths to dst/new.go.
	var postSelected []string
	for _, c := range universe {
		sel, err := diff.ApplySelector(context.Background(), postSel, diff.SelectInput{
			Path: c.path, Kind: c.kind, Shape: diff.ShapeFilesOnly,
		})
		if err != nil {
			t.Fatal(err)
		}
		if sel.Select {
			postSelected = append(postSelected, c.path)
		}
	}
	if !slices.Equal(postSelected, []string{"dst/new.go"}) {
		t.Fatalf("postSelected = %v, want [dst/new.go]", postSelected)
	}

	// Regression checks for escaped-slash double-star, shadowed positive items,
	// malformed wildcards, and glob component pruning in ShapeFilesOnly
	// (REQ-pathspec-pruning, REQ-pathspec-pruning-sound).
	escapedStarStar := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: `**\/*.txt`, Mode: pathspec.PatternGlob}},
	})
	selEsc, err := escapedStarStar.SelectTreeEntry(context.Background(), "a/", "b", diff.SubjectDirectory, diff.ShapeFilesOnly, nil)
	if err != nil || selEsc.Descendants != diff.DescendantsInclude {
		t.Fatalf("escapedStarStar SelectTreeEntry(a/, b) = (%+v, %v), want DescendantsInclude", selEsc, err)
	}
	selEscFile, err := escapedStarStar.SelectTreeEntry(context.Background(), "a/b/", "c.txt", diff.SubjectRegular, diff.ShapeFilesOnly, nil)
	if err != nil || !selEscFile.Select {
		t.Fatalf("escapedStarStar SelectTreeEntry(a/b/, c.txt) = (%+v, %v), want Select=true", selEscFile, err)
	}

	prunedCases := []struct {
		name      string
		items     []pathspec.ItemSpec
		base      string
		entryName string
	}{
		{
			name:      "shadowed literal descendant by directory exclude",
			items:     []pathspec.ItemSpec{{Path: "dir/sub/a.txt"}, {Path: "dir/sub", Exclude: true}},
			base:      "",
			entryName: "dir",
		},
		{
			name:      "shadowed literal descendant by exact exclude",
			items:     []pathspec.ItemSpec{{Path: "dir/a.txt"}, {Path: "dir/a.txt", Exclude: true}},
			base:      "",
			entryName: "dir",
		},
		{
			name:      "shadowed wildcard descendant by directory exclude",
			items:     []pathspec.ItemSpec{{Path: "dir/sub/*.txt"}, {Path: "dir/sub", Exclude: true}},
			base:      "",
			entryName: "dir",
		},
		{
			name:      "malformed unclosed bracket class",
			items:     []pathspec.ItemSpec{{Path: "[unclosed"}},
			base:      "",
			entryName: "dir",
		},
		{
			name:      "malformed POSIX bracket class",
			items:     []pathspec.ItemSpec{{Path: "[[:bogus:]]*"}},
			base:      "",
			entryName: "dir",
		},
		{
			name:      "trailing unescaped backslash",
			items:     []pathspec.ItemSpec{{Path: `*\`}},
			base:      "",
			entryName: "dir",
		},
		{
			name:      "glob component mismatch before slash",
			items:     []pathspec.ItemSpec{{Path: "a*b/*.txt", Mode: pathspec.PatternGlob}},
			base:      "",
			entryName: "axc",
		},
		{
			name:      "icase escaped uppercase letter in wildcard remainder",
			items:     []pathspec.ItemSpec{{Path: `\A/*.txt`, Mode: pathspec.PatternGlob, CaseFold: true}},
			base:      "",
			entryName: "a",
		},
	}
	for _, tc := range prunedCases {
		t.Run(tc.name, func(t *testing.T) {
			ps := mustNew(t, pathspec.Spec{Items: tc.items})
			sel, sErr := ps.SelectTreeEntry(context.Background(), tc.base, tc.entryName, diff.SubjectDirectory, diff.ShapeFilesOnly, nil)
			if sErr != nil || sel.Descendants != diff.DescendantsExclude {
				t.Fatalf("SelectTreeEntry(%q, %q) for %+v = (%+v, %v), want DescendantsExclude",
					tc.base, tc.entryName, tc.items, sel, sErr)
			}
		})
	}

	// Regression checks for sound pruning when a command prefix contains '[' or '\'
	// and a from-top exclude has the same Match string (different PrefixLen):
	// the exclude interprets '[' / '\' as wildmatch syntax while the positive item
	// treats its command prefix literally, so the subtree MUST NOT be pruned.
	for _, prefCase := range []struct {
		prefix   string
		dirName  string
		topExcl  string
		fileName string
	}{
		{prefix: "[", dirName: "[", topExcl: ":!/[/*.txt", fileName: "a.txt"},
		{prefix: `a\b`, dirName: `a\b`, topExcl: `:!/a\b/*.txt`, fileName: "x.txt"},
	} {
		ps := mustParse(t, prefCase.prefix, pathspec.ScopeWholeTree, "*.txt", prefCase.topExcl)
		dirSel, dErr := ps.SelectTreeEntry(context.Background(), "", prefCase.dirName, diff.SubjectDirectory, diff.ShapeFilesOnly, nil)
		if dErr != nil || dirSel.Descendants != diff.DescendantsInclude {
			t.Fatalf("prefix %q directory %q pruned unsoundly: (%+v, %v)", prefCase.prefix, prefCase.dirName, dirSel, dErr)
		}
		fileSel, fErr := ps.SelectTreeEntry(context.Background(), prefCase.dirName+"/", prefCase.fileName, diff.SubjectRegular, diff.ShapeFilesOnly, nil)
		if fErr != nil || !fileSel.Select {
			t.Fatalf("prefix %q file %q = (%+v, %v), want Select=true", prefCase.prefix, prefCase.fileName, fileSel, fErr)
		}
	}

	// Missing attr.Reader fails consistently on non-directory entries regardless of
	// path match or item ordering (REQ-pathspec-attribute-missing).
	for _, items := range [][]string{
		{":(attr:text)foo.txt"},
		{"foo.txt", ":(attr:text)foo.txt"},
		{":(attr:text)foo.txt", "foo.txt"},
	} {
		ps := mustParse(t, "", pathspec.ScopeWholeTree, items...)
		if _, err := ps.SelectTreeEntry(context.Background(), "", "bar.txt", diff.SubjectRegular, diff.ShapeFilesOnly, nil); !errors.Is(err, attr.ErrUnavailable) {
			t.Fatalf("SelectTreeEntry(bar.txt, nil attrs) for %v = %v, want attr.ErrUnavailable", items, err)
		}
	}

	// SelectTreeEntryMaxDepth agrees with MatchMaxDepth on ShapeDirectories at maxDepth == 0.
	emptyPS := mustNew(t, pathspec.Spec{})
	dirDepth0, err := emptyPS.SelectTreeEntryMaxDepth(context.Background(), "", "dir", diff.SubjectDirectory, diff.ShapeDirectories, 0, nil)
	if err != nil || !dirDepth0.Select || dirDepth0.Descendants != diff.DescendantsExclude {
		t.Fatalf("SelectTreeEntryMaxDepth(empty, dir, ShapeDirectories, 0) = (%+v, %v), want Select=true DescendantsExclude", dirDepth0, err)
	}
	subDepth0, err := emptyPS.SelectTreeEntryMaxDepth(context.Background(), "dir/", "sub", diff.SubjectDirectory, diff.ShapeDirectories, 0, nil)
	if err != nil || subDepth0.Select || subDepth0.Descendants != diff.DescendantsExclude {
		t.Fatalf("SelectTreeEntryMaxDepth(empty, dir/sub, ShapeDirectories, 0) = (%+v, %v), want Select=false DescendantsExclude", subDepth0, err)
	}
}

func TestSubtreePruningSoundnessRapidProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-selection-placement", "REQ-pathspec-pruning", "REQ-pathspec-pruning-sound")

	type treeNode struct {
		base     string
		name     string
		fullPath string
		kind     diff.SubjectKind
		children []treeNode
	}

	sampleTree := []treeNode{
		{
			base: "", name: "a.txt", fullPath: "a.txt", kind: diff.SubjectRegular,
		},
		{
			base: "", name: "dir", fullPath: "dir", kind: diff.SubjectDirectory,
			children: []treeNode{
				{base: "dir/", name: "a.txt", fullPath: "dir/a.txt", kind: diff.SubjectRegular},
				{base: "dir/", name: "b.bak", fullPath: "dir/b.bak", kind: diff.SubjectRegular},
				{
					base: "dir/", name: "sub", fullPath: "dir/sub", kind: diff.SubjectDirectory,
					children: []treeNode{
						{base: "dir/sub/", name: "c.txt", fullPath: "dir/sub/c.txt", kind: diff.SubjectRegular},
					},
				},
			},
		},
		{
			base: "", name: "Dir", fullPath: "Dir", kind: diff.SubjectDirectory,
			children: []treeNode{
				{base: "Dir/", name: "x.txt", fullPath: "Dir/x.txt", kind: diff.SubjectRegular},
			},
		},
		{
			base: "", name: "submod", fullPath: "submod", kind: diff.SubjectSubmodule,
		},
	}

	attrs := attr.MapReader(map[string]map[string]attr.State{
		"dir/a.txt":     {"text": attr.SetState()},
		"dir/sub/c.txt": {"text": attr.SetState()},
		"Dir/x.txt":     {"text": attr.UnsetState()},
	})

	candidateItems := []pathspec.ItemSpec{
		{Path: "."},
		{Path: "dir"},
		{Path: "dir/a.txt"},
		{Path: "dir/sub/c.txt"},
		{Path: "*.txt"},
		{Path: "dir/*.txt", Mode: pathspec.PatternGlob},
		{Path: "dir/**/*.txt", Mode: pathspec.PatternGlob},
		{Path: "dir/*.txt", CaseFold: true},
		{Path: "*.txt", Attrs: []pathspec.AttrPredicate{{Name: "text", Mode: attr.Set}}},
		{Path: "dir", Exclude: true},
		{Path: "dir/sub", Exclude: true},
		{Path: "*.bak", Exclude: true},
		{Path: "dir/a.txt", Exclude: true, Attrs: []pathspec.AttrPredicate{{Name: "text", Mode: attr.Set}}},
	}

	rapid.Check(t, func(t *rapid.T) {
		shape := rapid.SampledFrom([]diff.Shape{
			diff.ShapeTopLevel,
			diff.ShapeFilesOnly,
			diff.ShapeDirectories,
		}).Draw(t, "shape")
		items := rapid.SliceOfN(rapid.SampledFrom(candidateItems), 0, 3).Draw(t, "items")

		ps, err := pathspec.New(pathspec.Spec{Items: items})
		if err != nil {
			t.Fatalf("New(%+v) error: %v", items, err)
		}

		var walkUnpruned func(nodes []treeNode) []string
		walkUnpruned = func(nodes []treeNode) []string {
			var out []string
			for _, n := range nodes {
				sel, sErr := ps.SelectTreeEntry(context.Background(), n.base, n.name, n.kind, shape, attrs)
				if sErr != nil {
					t.Fatalf("SelectTreeEntry(%q) error: %v", n.fullPath, sErr)
				}
				if sel.Select {
					out = append(out, n.fullPath)
				}
				if shape != diff.ShapeTopLevel && n.kind == diff.SubjectDirectory {
					out = append(out, walkUnpruned(n.children)...)
				}
			}
			return out
		}

		var walkPruned func(nodes []treeNode) []string
		walkPruned = func(nodes []treeNode) []string {
			var out []string
			for _, n := range nodes {
				sel, sErr := ps.SelectTreeEntry(context.Background(), n.base, n.name, n.kind, shape, attrs)
				if sErr != nil {
					t.Fatalf("SelectTreeEntry(%q) error: %v", n.fullPath, sErr)
				}
				if sel.Select {
					out = append(out, n.fullPath)
				}
				if diff.ShouldDescend(sel, n.kind, shape) {
					out = append(out, walkPruned(n.children)...)
				}
			}
			return out
		}

		unpruned := walkUnpruned(sampleTree)
		pruned := walkPruned(sampleTree)
		if !slices.Equal(pruned, unpruned) {
			t.Fatalf("pruned walk %v != unpruned walk %v for shape=%v items=%+v",
				pruned, unpruned, shape, items)
		}
	})
}

func TestScopePrefixMaxDepthAnchorsWithTrees(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	nestedTree := newTestTree(object.SHA1, makeBlobEntry("deep.txt", object.ModeRegular, []byte("deep\n")))
	subTree := newTestTree(
		object.SHA1,
		makeBlobEntry("keep.txt", object.ModeRegular, []byte("keep\n")),
		makeDirEntry("nested", nestedTree),
		makeBlobEntry("skip.txt", object.ModeRegular, []byte("skip\n")),
	)
	rootTree := newTestTree(
		object.SHA1,
		makeBlobEntry("outside.txt", object.ModeRegular, []byte("out\n")),
		makeDirEntry("sub", subTree),
	)

	// 1. Empty items with Prefix: "sub" and EmptyScope: ScopePrefix must descend
	// into "sub/" at MaxDepth: 0 just like explicit Items: [{Path: "."}].
	psEmptyPrefix := mustNew(t, pathspec.Spec{
		Prefix:     "sub",
		EmptyScope: pathspec.ScopePrefix,
	})
	psDotPrefix := mustNew(t, pathspec.Spec{
		Prefix: "sub",
		Items:  []pathspec.ItemSpec{{Path: "."}},
	})

	optsEmpty := diff.DefaultTreeWalkOptions()
	optsEmpty.MaxDepth = opt.Of(0)
	optsEmpty.Selector = psEmptyPrefix.Selector()
	gotEmpty, err := diff.Trees(ctx, nil, rootTree, optsEmpty)
	if err != nil {
		t.Fatalf("Trees(ScopePrefix empty, MaxDepth=0): %v", err)
	}

	optsDot := diff.DefaultTreeWalkOptions()
	optsDot.MaxDepth = opt.Of(0)
	optsDot.Selector = psDotPrefix.Selector()
	gotDot, err := diff.Trees(ctx, nil, rootTree, optsDot)
	if err != nil {
		t.Fatalf("Trees(dot item, MaxDepth=0): %v", err)
	}

	if len(gotEmpty) != 3 || gotEmpty[0].Path != "sub/keep.txt" ||
		gotEmpty[1].Path != "sub/nested" || gotEmpty[1].New.Mode != object.ModeDir ||
		gotEmpty[2].Path != "sub/skip.txt" {
		t.Fatalf("unexpected ScopePrefix MaxDepth=0 result: %+v", gotEmpty)
	}
	if len(gotDot) != len(gotEmpty) {
		t.Fatalf("ScopePrefix empty (%d) != dot (%d)", len(gotEmpty), len(gotDot))
	}

	// 2. Exclude-only items with Prefix: "sub" and EmptyScope: ScopePrefix must
	// also descend into "sub/" at MaxDepth: 0 while excluding "sub/skip.txt".
	psExcPrefix := mustNew(t, pathspec.Spec{
		Prefix:     "sub",
		EmptyScope: pathspec.ScopePrefix,
		Items:      []pathspec.ItemSpec{{Path: "skip.txt", Exclude: true}},
	})
	optsExc := diff.DefaultTreeWalkOptions()
	optsExc.MaxDepth = opt.Of(0)
	optsExc.Selector = psExcPrefix.Selector()
	gotExc, err := diff.Trees(ctx, nil, rootTree, optsExc)
	if err != nil {
		t.Fatalf("Trees(ScopePrefix exclude-only, MaxDepth=0): %v", err)
	}
	if len(gotExc) != 2 || gotExc[0].Path != "sub/keep.txt" ||
		gotExc[1].Path != "sub/nested" || gotExc[1].New.Mode != object.ModeDir {
		t.Fatalf("unexpected ScopePrefix exclude-only MaxDepth=0 result: %+v", gotExc)
	}
}

func TestSelectTreeEntryMaxDepthPruningSoundnessRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-grep-depth", "REQ-grep-paths")
	ctx := context.Background()

	// Literal-first directory prefix with wildcard characters ("d*r"):
	// descendants deeper than maxDepth must NOT fall through to wildcard matching.
	psWildDir, err := pathspec.New(pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "d*r"}},
	})
	if err != nil {
		t.Fatalf("New(d*r): %v", err)
	}
	selWildDeep, err := psWildDir.SelectTreeEntryMaxDepth(ctx, "d*r/sub/", "bar", diff.SubjectRegular, diff.ShapeFilesOnly, 0, nil)
	if err != nil {
		t.Fatalf("SelectTreeEntryMaxDepth(d*r/sub/bar): %v", err)
	}
	if selWildDeep.Select {
		t.Fatalf("expected Select=false for d*r/sub/bar under maxDepth=0, got %+v", selWildDeep)
	}
	canWildSub, err := psWildDir.CanSubtreeMatchMaxDepth("d*r/sub", 0)
	if err != nil || canWildSub {
		t.Fatalf("CanSubtreeMatchMaxDepth(d*r/sub, 0) = (%v, %v), want (false, nil)", canWildSub, err)
	}

	allFiles := []string{
		"a.txt",
		"b.go",
		"d*r/sub/bar",
		"d*r/top.r",
		"dir/c.txt",
		"dir/d.go",
		"dir/sub/e.txt",
		"dir/sub/f.go",
		"other/g.txt",
	}
	type dirNode struct {
		name    string
		files   []string
		subdirs []*dirNode
	}
	treeModel := &dirNode{
		files: []string{"a.txt", "b.go"},
		subdirs: []*dirNode{
			{
				name:  "d*r",
				files: []string{"top.r"},
				subdirs: []*dirNode{
					{name: "sub", files: []string{"bar"}},
				},
			},
			{
				name:  "dir",
				files: []string{"c.txt", "d.go"},
				subdirs: []*dirNode{
					{name: "sub", files: []string{"e.txt", "f.go"}},
				},
			},
			{
				name:  "other",
				files: []string{"g.txt"},
			},
		},
	}

	type treeChild struct {
		name   string
		sortAs string
		sub    *dirNode
	}
	var walkPruned func(rt *rapid.T, ps pathspec.Pathspec, base string, n *dirNode, maxDepth int) []string
	walkPruned = func(rt *rapid.T, ps pathspec.Pathspec, base string, n *dirNode, maxDepth int) []string {
		children := make([]treeChild, 0, len(n.files)+len(n.subdirs))
		for _, f := range n.files {
			children = append(children, treeChild{name: f, sortAs: f})
		}
		for _, sub := range n.subdirs {
			children = append(children, treeChild{name: sub.name, sortAs: sub.name + "/", sub: sub})
		}
		slices.SortFunc(children, func(a, b treeChild) int {
			if a.sortAs < b.sortAs {
				return -1
			}
			if a.sortAs > b.sortAs {
				return 1
			}
			return 0
		})

		var out []string
		for _, ch := range children {
			if ch.sub == nil {
				sel, err := ps.SelectTreeEntryMaxDepth(ctx, base, ch.name, diff.SubjectRegular, diff.ShapeFilesOnly, maxDepth, nil)
				if err != nil {
					rt.Fatalf("SelectTreeEntryMaxDepth(%q, %q): %v", base, ch.name, err)
				}
				if sel.Select {
					out = append(out, base+ch.name)
				}
				if sel.StopSiblingScan {
					break
				}
				continue
			}
			sel, err := ps.SelectTreeEntryMaxDepth(ctx, base, ch.name, diff.SubjectDirectory, diff.ShapeFilesOnly, maxDepth, nil)
			if err != nil {
				rt.Fatalf("SelectTreeEntryMaxDepth(%q, %q): %v", base, ch.name, err)
			}
			if sel.Descendants == diff.DescendantsInclude {
				out = append(out, walkPruned(rt, ps, base+ch.name+"/", ch.sub, maxDepth)...)
			}
			if sel.StopSiblingScan {
				break
			}
		}
		slices.Sort(out)
		return out
	}

	itemPool := []pathspec.ItemSpec{
		{Path: "dir", FromTop: true},
		{Path: "dir/", FromTop: true},
		{Path: "d*r", FromTop: true},
		{Path: "d*r", Mode: pathspec.PatternLiteral, FromTop: true},
		{Path: "other", FromTop: true},
		{Path: "*.txt", FromTop: true},
		{Path: "dir/*.go", FromTop: true},
		{Path: "dir", Exclude: true, FromTop: true},
		{Path: "d*r", Exclude: true, FromTop: true},
		{Path: "*.go", Exclude: true, FromTop: true},
	}

	rapid.Check(t, func(rt *rapid.T) {
		items := rapid.SliceOfN(rapid.SampledFrom(itemPool), 0, 3).Draw(rt, "items")
		maxDepth := rapid.IntRange(-1, 2).Draw(rt, "maxDepth")
		prefix := rapid.SampledFrom([]string{"", "dir", "d*r"}).Draw(rt, "prefix")
		emptyScope := rapid.SampledFrom([]pathspec.Scope{pathspec.ScopeWholeTree, pathspec.ScopePrefix}).Draw(rt, "emptyScope")

		ps, err := pathspec.New(pathspec.Spec{
			Prefix:     prefix,
			EmptyScope: emptyScope,
			Items:      items,
		})
		if err != nil {
			rt.Fatalf("New: %v", err)
		}

		var want []string
		for _, p := range allFiles {
			how, err := ps.MatchMaxDepth(ctx, p, diff.SubjectRegular, maxDepth, nil)
			if err != nil {
				rt.Fatalf("MatchMaxDepth(%q): %v", p, err)
			}
			if how.Matched() {
				want = append(want, p)
			}
		}
		slices.Sort(want)

		got := walkPruned(rt, ps, "", treeModel, maxDepth)
		if !slices.Equal(got, want) {
			rt.Fatalf("items=%+v maxDepth=%d: walked=%v, want=%v", items, maxDepth, got, want)
		}
	})
}
