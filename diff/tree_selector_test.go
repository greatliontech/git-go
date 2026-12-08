package diff_test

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
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type dualRecordingSelector struct {
	pathCalls int
	onStruct  diff.StructuralSelector
}

func (d *dualRecordingSelector) Select(context.Context, diff.SelectInput) (diff.Selection, error) {
	d.pathCalls++
	return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
}

func (d *dualRecordingSelector) SelectComponents(ctx context.Context, in diff.StructuralSelectInput) (diff.Selection, error) {
	return d.onStruct.SelectComponents(ctx, in)
}

type cyclicSelector struct {
	next diff.Selector
}

func (c *cyclicSelector) UnwrapSelector() diff.Selector { return c.next }
func (c *cyclicSelector) Select(context.Context, diff.SelectInput) (diff.Selection, error) {
	return diff.Selection{}, nil
}

func TestSelectorCapabilitiesAndUnwrap(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-selector",
		"REQ-pathspec-structural-selector",
		"REQ-pathspec-selector-answers",
		"REQ-pathspec-selector-interest",
		"REQ-pathspec-selector-failure",
		"REQ-pathspec-selector-lifecycle",
		"REQ-pathspec-selector-answer-semantics",
		"REQ-pathspec-path-first",
		"REQ-pathspec-cancel-first",
	)
	ctx := context.Background()

	if diff.SubjectRegular.String() != "regular" ||
		diff.SubjectDirectory.String() != "directory" ||
		diff.SubjectSubmodule.String() != "submodule" ||
		diff.SubjectKind(99).String() != "SubjectKind(99)" {
		t.Fatalf("unexpected SubjectKind.String() values")
	}

	if !diff.DescendantsUnknown.PermitsTraversal() ||
		!diff.DescendantsInclude.PermitsTraversal() ||
		diff.DescendantsExclude.PermitsTraversal() {
		t.Fatal("unexpected DescendantInterest.PermitsTraversal answers")
	}

	if diff.ShouldDescend(diff.Selection{Descendants: diff.DescendantsInclude}, diff.SubjectRegular, diff.ShapeFilesOnly) {
		t.Fatal("regular file must never descend")
	}
	if diff.ShouldDescend(diff.Selection{Descendants: diff.DescendantsInclude}, diff.SubjectDirectory, diff.ShapeTopLevel) {
		t.Fatal("ShapeTopLevel must never descend")
	}
	if !diff.ShouldDescend(diff.Selection{Descendants: diff.DescendantsUnknown}, diff.SubjectDirectory, diff.ShapeFilesOnly) {
		t.Fatal("DescendantsUnknown directory in ShapeFilesOnly must descend")
	}

	// Path validation precedes cancellation (REQ-pathspec-path-first).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := diff.ApplySelector(canceledCtx, nil, diff.SelectInput{
		Path:  "../escape",
		Kind:  diff.SubjectRegular,
		Shape: diff.ShapeFilesOnly,
	}); !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("ApplySelector invalid path = %v, want ErrOutsideRoot ahead of Canceled", err)
	}

	// Cancellation precedes selector callback (REQ-pathspec-cancel-first).
	called := false
	selFn := diff.SelectorFunc(func(context.Context, diff.SelectInput) (diff.Selection, error) {
		called = true
		return diff.Selection{Select: true}, nil
	})
	if _, err := diff.ApplySelector(canceledCtx, selFn, diff.SelectInput{
		Path:  "valid/file.txt",
		Kind:  diff.SubjectRegular,
		Shape: diff.ShapeFilesOnly,
	}); !errors.Is(err, context.Canceled) || called {
		t.Fatalf("ApplySelector canceled = %v, called=%v", err, called)
	}

	// StopSiblingScan is stripped for arbitrary selectors and honored only when
	// SiblingStopper returns true (including through SelectorUnwrapper).
	arbitraryStop := diff.SelectorFunc(func(context.Context, diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{StopSiblingScan: true}, nil
	})
	gotArb, err := diff.ApplySelector(ctx, arbitraryStop, diff.SelectInput{
		Path:  "a.txt",
		Kind:  diff.SubjectRegular,
		Shape: diff.ShapeFilesOnly,
	})
	if err != nil || gotArb.StopSiblingScan {
		t.Fatalf("expected StopSiblingScan=false for non-SiblingStopper, got (%+v, %v)", gotArb, err)
	}

	stopper := &anchorSelector{allowStop: true, stopOnName: "z.txt"}
	wrapped := wrappingSelector{inner: stopper}
	if _, ok := diff.UnwrapSelectorAs[diff.SiblingStopper](wrapped); !ok {
		t.Fatal("expected UnwrapSelectorAs[SiblingStopper] to succeed through wrappingSelector")
	}
	gotStop, err := diff.ApplySelector(ctx, wrapped, diff.SelectInput{
		Path:  "z.txt",
		Kind:  diff.SubjectRegular,
		Shape: diff.ShapeFilesOnly,
	})
	if err != nil || !gotStop.StopSiblingScan {
		t.Fatalf("expected StopSiblingScan=true via wrapped SiblingStopper, got (%+v, %v)", gotStop, err)
	}

	// Cyclic SelectorUnwrapper terminates safely without infinite recursion.
	cyc := &cyclicSelector{}
	cyc.next = cyc
	if _, ok := diff.UnwrapSelectorAs[diff.SiblingStopper](cyc); ok {
		t.Fatal("expected false on cyclic SelectorUnwrapper")
	}

	// ApplyStructuralSelector clones Components, preserves '/' in stored names,
	// and rejects empty/NUL components ahead of cancellation.
	if _, err := diff.ApplyStructuralSelector(canceledCtx, nil, diff.StructuralSelectInput{
		Components: nil,
		Kind:       diff.SubjectRegular,
		Shape:      diff.ShapeFilesOnly,
	}); !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("empty components = %v, want ErrOutsideRoot", err)
	}
	if _, err := diff.ApplyStructuralSelector(canceledCtx, nil, diff.StructuralSelectInput{
		Components: []string{"dir", "a\x00b"},
		Kind:       diff.SubjectRegular,
		Shape:      diff.ShapeFilesOnly,
	}); !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("NUL component = %v, want ErrOutsideRoot", err)
	}

	callerComps := []string{"dir", "slash/name"}
	var observed []string
	structFn := diff.StructuralSelectorFunc(func(_ context.Context, in diff.StructuralSelectInput) (diff.Selection, error) {
		observed = append(observed, in.Components...)
		in.Components[0] = "mutated"
		return diff.Selection{Select: true, Descendants: diff.DescendantsInclude, StopSiblingScan: true}, nil
	})
	gotStruct, err := diff.ApplyStructuralSelector(ctx, structFn, diff.StructuralSelectInput{
		Components: callerComps,
		Kind:       diff.SubjectRegular,
		Shape:      diff.ShapeFilesOnly,
	})
	if err != nil || !gotStruct.Select || gotStruct.StopSiblingScan || gotStruct.Descendants != diff.DescendantsExclude {
		t.Fatalf("unexpected ApplyStructuralSelector result: (%+v, %v)", gotStruct, err)
	}
	if callerComps[0] != "dir" {
		t.Fatalf("ApplyStructuralSelector failed to clone Components: %v", callerComps)
	}
	if len(observed) != 2 || observed[1] != "slash/name" {
		t.Fatalf("slash-containing component was flattened or lost: %v", observed)
	}

	// Failure preservation (REQ-pathspec-selector-failure).
	boom := errors.New("selector failure")
	errSel := diff.SelectorFunc(func(context.Context, diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{}, boom
	})
	if _, err := diff.ApplySelector(ctx, errSel, diff.SelectInput{
		Path:  "a.txt",
		Kind:  diff.SubjectRegular,
		Shape: diff.ShapeFilesOnly,
	}); !errors.Is(err, boom) {
		t.Fatalf("ApplySelector error = %v, want boom", err)
	}

	// StructuralOnlySelector returns nil on nil / nil StructuralSelectorFunc, exposes StructuralSelector
	// via UnwrapSelectorAs without fabricating DepthAnchorProvider or SiblingStopper,
	// forwards DepthAnchorProvider and SiblingStopper when implemented, checks ctx.Err() in Select,
	// and preserves literal slash-containing ancestor directory names during tree walks!
	if diff.StructuralOnlySelector(nil) != nil {
		t.Fatal("expected StructuralOnlySelector(nil) == nil")
	}
	var nilSSFunc diff.StructuralSelectorFunc
	if diff.StructuralOnlySelector(nilSSFunc) != nil {
		t.Fatal("expected StructuralOnlySelector(nilSSFunc) == nil")
	}

	var seenComps []string
	onlySS := diff.StructuralOnlySelector(diff.StructuralSelectorFunc(func(_ context.Context, in diff.StructuralSelectInput) (diff.Selection, error) {
		seenComps = append(seenComps[:0], in.Components...)
		return diff.Selection{Select: true, Descendants: diff.DescendantsInclude, StopSiblingScan: true}, nil
	}))
	if _, ok := diff.UnwrapSelectorAs[diff.StructuralSelector](onlySS); !ok {
		t.Fatal("expected UnwrapSelectorAs[StructuralSelector](onlySS) == true")
	}
	if _, ok := diff.UnwrapSelectorAs[diff.DepthAnchorProvider](onlySS); ok {
		t.Fatal("expected UnwrapSelectorAs[DepthAnchorProvider](onlySS) == false on plain StructuralSelectorFunc")
	}
	if _, ok := diff.UnwrapSelectorAs[diff.SiblingStopper](onlySS); ok {
		t.Fatal("expected UnwrapSelectorAs[SiblingStopper](onlySS) == false on plain StructuralSelectorFunc")
	}
	gotViaPath, err := diff.ApplySelector(ctx, onlySS, diff.SelectInput{
		Path:  "pkg/sub/file.go",
		Kind:  diff.SubjectRegular,
		Shape: diff.ShapeFilesOnly,
	})
	if err != nil || !gotViaPath.Select || gotViaPath.StopSiblingScan || len(seenComps) != 3 || seenComps[2] != "file.go" {
		t.Fatalf("ApplySelector(StructuralOnlySelector) = (%+v, %v, comps=%v)", gotViaPath, err, seenComps)
	}

	// Direct Select on StructuralOnlySelector checks ctx.Err() after path validation without calling SelectComponents.
	seenComps = nil
	if _, err := onlySS.Select(canceledCtx, diff.SelectInput{
		Path:  "pkg/sub/file.go",
		Kind:  diff.SubjectRegular,
		Shape: diff.ShapeFilesOnly,
	}); !errors.Is(err, context.Canceled) || len(seenComps) != 0 {
		t.Fatalf("onlySS.Select(canceledCtx) = (%v, seenComps=%v), want (context.Canceled, [])", err, seenComps)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected nil-context panic from StructuralOnlySelector.Select")
			}
		}()
		_, _ = onlySS.Select(nil, diff.SelectInput{Path: "a.go", Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly}) //nolint:staticcheck // intentional nil-context test
	}()

	// Stored directory entry literally named "a/b" containing child "c" preserves ["a/b", "c"]
	// (never flattened to ["a", "b", "c"]) under both StructuralOnlySelector and dual Selector+StructuralSelector.
	childBlob := newTestBlob(object.SHA1, []byte("leaf\n"))
	subTree := newTestTree(object.SHA1, &testEntry{
		format:    object.SHA1,
		name:      "c",
		mode:      object.ModeRegular,
		targetID:  childBlob.ID(),
		targetObj: childBlob,
	})
	slashDirRoot := newTestTree(object.SHA1, &testEntry{
		format:    object.SHA1,
		name:      "a/b",
		mode:      object.ModeDir,
		targetID:  subTree.ID(),
		targetObj: subTree,
	})

	var walkCalls [][]string
	recSS := diff.StructuralSelectorFunc(func(_ context.Context, in diff.StructuralSelectInput) (diff.Selection, error) {
		walkCalls = append(walkCalls, slices.Clone(in.Components))
		return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
	})
	if _, err := diff.Trees(ctx, nil, slashDirRoot, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: diff.StructuralOnlySelector(recSS),
	}); !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("Trees(slashDirRoot, StructuralOnlySelector) = %v, want ErrOutsideRoot when emitting unusable stored component", err)
	}
	if len(walkCalls) != 2 || !slices.Equal(walkCalls[0], []string{"a/b"}) || !slices.Equal(walkCalls[1], []string{"a/b", "c"}) {
		t.Fatalf("StructuralOnlySelector walkCalls = %v, want [[\"a/b\"] [\"a/b\" \"c\"]]", walkCalls)
	}

	walkCalls = nil
	excludeLeafSS := diff.StructuralSelectorFunc(func(_ context.Context, in diff.StructuralSelectInput) (diff.Selection, error) {
		walkCalls = append(walkCalls, slices.Clone(in.Components))
		if in.Kind == diff.SubjectDirectory {
			return diff.Selection{Select: false, Descendants: diff.DescendantsInclude}, nil
		}
		return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, nil
	})
	dualSel := &dualRecordingSelector{onStruct: excludeLeafSS}
	gotEmpty, err := diff.Trees(ctx, nil, slashDirRoot, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: dualSel,
	})
	if err != nil || len(gotEmpty) != 0 {
		t.Fatalf("Trees(slashDirRoot, dualSelector excluding leaf) = (%+v, %v), want ([], nil)", gotEmpty, err)
	}
	if dualSel.pathCalls != 0 || len(walkCalls) != 2 || !slices.Equal(walkCalls[1], []string{"a/b", "c"}) {
		t.Fatalf("dualSelector pathCalls=%d walkCalls=%v, want pathCalls=0 and [[\"a/b\"] [\"a/b\" \"c\"]]", dualSel.pathCalls, walkCalls)
	}

	richAnchor := &anchorSelector{prefixes: []string{"dir"}, hasWildcard: true, allowStop: true}
	wrappedRich := diff.StructuralOnlySelector(richAnchor)
	if dp, ok := diff.UnwrapSelectorAs[diff.DepthAnchorProvider](wrappedRich); !ok {
		t.Fatal("expected DepthAnchorProvider forwarded by StructuralOnlySelector")
	} else if hw, pos := dp.MaxDepthAnchors(); !hw || len(pos) != 1 || pos[0] != "dir" {
		t.Fatalf("unexpected MaxDepthAnchors = (%v, %v)", hw, pos)
	}
	if st, ok := diff.UnwrapSelectorAs[diff.SiblingStopper](wrappedRich); !ok || !st.AllowsStopSiblingScan() {
		t.Fatal("expected SiblingStopper forwarded by StructuralOnlySelector")
	}
	if err := diff.ValidateTreeWalkOptions(diff.TreeWalkOptions{Shape: diff.ShapeFilesOnly, Selector: wrappedRich, MaxDepth: opt.Of(0)}); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("ValidateOptions(MaxDepth=0 + StructuralOnlySelector wildcard) = %v, want ErrInvalidComparisonOptions", err)
	}
}

func TestSelectorNormalizationProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-selector-interest",
		"REQ-pathspec-selector-answer-semantics",
		"REQ-pathspec-tree-shape",
	)
	ctx := context.Background()
	kinds := []diff.SubjectKind{diff.SubjectRegular, diff.SubjectDirectory, diff.SubjectSubmodule}
	shapes := []diff.Shape{diff.ShapeFilesOnly, diff.ShapeTopLevel, diff.ShapeDirectories}
	descs := []diff.DescendantInterest{diff.DescendantsUnknown, diff.DescendantsInclude, diff.DescendantsExclude}

	rapid.Check(t, func(rt *rapid.T) {
		kind := rapid.SampledFrom(kinds).Draw(rt, "kind")
		shape := rapid.SampledFrom(shapes).Draw(rt, "shape")
		rawSel := diff.Selection{
			Select:          rapid.Bool().Draw(rt, "select"),
			Descendants:     rapid.SampledFrom(descs).Draw(rt, "desc"),
			StopSiblingScan: rapid.Bool().Draw(rt, "stop"),
		}
		fn := diff.SelectorFunc(func(context.Context, diff.SelectInput) (diff.Selection, error) {
			return rawSel, nil
		})
		norm, err := diff.ApplySelector(ctx, fn, diff.SelectInput{
			Path:  "dir/item",
			Kind:  kind,
			Shape: shape,
		})
		if err != nil {
			rt.Fatalf("ApplySelector failed: %v", err)
		}
		if norm.StopSiblingScan {
			rt.Fatalf("arbitrary SelectorFunc must not retain StopSiblingScan: %+v", norm)
		}
		if kind != diff.SubjectDirectory && norm.Descendants != diff.DescendantsExclude {
			rt.Fatalf("non-directory kind %s must exclude descendants: %+v", kind, norm)
		}
		if kind == diff.SubjectDirectory && shape == diff.ShapeFilesOnly && norm.Select {
			rt.Fatalf("ShapeFilesOnly must not select directory row: %+v", norm)
		}
		if shape == diff.ShapeTopLevel && diff.ShouldDescend(norm, kind, shape) {
			rt.Fatalf("ShapeTopLevel must never descend: %+v", norm)
		}
	})
}

type prefixSubtreeMatcher struct {
	prefix string
	suffix string
}

func (m prefixSubtreeMatcher) Match(input string) bool {
	return strings.HasPrefix(input, m.prefix) && strings.HasSuffix(input, m.suffix)
}

func (m prefixSubtreeMatcher) CanMatchInSubtree(dirPrefix string) bool {
	return strings.HasPrefix(dirPrefix, m.prefix) || strings.HasPrefix(m.prefix, dirPrefix)
}

func TestMatcherAndMatchersSelector(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-selector",
		"REQ-pathspec-pruning",
		"REQ-pathspec-selector-interest",
	)

	ctx := context.Background()
	if diff.MatcherSelector(nil) != nil || diff.MatcherSelector(pattern.Func(nil)) != nil {
		t.Fatal("expected MatcherSelector(nil) == nil")
	}
	if diff.MatchersSelector(nil, nil) != nil {
		t.Fatal("expected MatchersSelector(nil, nil) == nil")
	}

	keepLeaf, _ := makeBlobEntry("main.go", object.ModeRegular, []byte("package keep\n"))
	keepTest, _ := makeBlobEntry("main_test.go", object.ModeRegular, []byte("package keep\n"))
	keepTree := newTestTree(object.SHA1, keepLeaf, keepTest)

	skipLeaf, _ := makeBlobEntry("skip.go", object.ModeRegular, []byte("package skip\n"))
	skipTree := newTestTree(object.SHA1, skipLeaf)
	skipTree.entriesErr = errors.New("pruned skip subtree must not be opened")
	root := newTestTree(object.SHA1, makeDirEntry("keep", keepTree), makeDirEntry("skip", skipTree))

	sel := diff.MatchersSelector(
		[]pattern.Matcher{prefixSubtreeMatcher{prefix: "keep/", suffix: ".go"}},
		[]pattern.Matcher{pattern.Func(func(p string) bool { return strings.HasSuffix(p, "_test.go") })},
	)
	got, err := diff.Trees(ctx, nil, root, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: sel,
	})
	if err != nil {
		t.Fatalf("Trees(MatchersSelector) failed: %v", err)
	}
	if len(got) != 1 || got[0].Path != "keep/main.go" {
		t.Fatalf("Trees(MatchersSelector) = %+v, want [keep/main.go]", got)
	}

	// Non-SubtreeMatcher returns DescendantsUnknown on directories so child subtrees are still visited.
	plainSel := diff.MatcherSelector(pattern.Func(func(p string) bool { return p == "keep/main.go" }))
	dirAns, err := plainSel.Select(ctx, diff.SelectInput{
		Path:  "other",
		Kind:  diff.SubjectDirectory,
		Shape: diff.ShapeFilesOnly,
	})
	if err != nil || dirAns.Select || dirAns.Descendants != diff.DescendantsUnknown {
		t.Fatalf("plain MatcherSelector(other dir) = (%+v, %v), want DescendantsUnknown", dirAns, err)
	}

	// ShapeTopLevel never descends and selects matching directory entries directly.
	topSel := diff.MatcherSelector(pattern.Func(func(p string) bool { return p == "keep" }))
	topAns, err := topSel.Select(ctx, diff.SelectInput{
		Path:  "keep",
		Kind:  diff.SubjectDirectory,
		Shape: diff.ShapeTopLevel,
	})
	if err != nil || !topAns.Select || topAns.Descendants != diff.DescendantsExclude {
		t.Fatalf("MatcherSelector(ShapeTopLevel) = (%+v, %v), want Select=true DescendantsExclude", topAns, err)
	}

	// Exclude-only MatchersSelector descends into directories while filtering excluded entries.
	excOnly := diff.MatchersSelector(nil, []pattern.Matcher{pattern.Func(func(p string) bool { return p == "keep/main_test.go" })})
	excAns, err := excOnly.Select(ctx, diff.SelectInput{
		Path:  "keep",
		Kind:  diff.SubjectDirectory,
		Shape: diff.ShapeDirectories,
	})
	if err != nil || !excAns.Select || excAns.Descendants != diff.DescendantsInclude {
		t.Fatalf("exclude-only MatchersSelector(dir) = (%+v, %v), want Select=true DescendantsInclude", excAns, err)
	}

	// Error precedence: nil context panics; unusable path beats canceled context.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context in MatchersSelector.Select")
			}
		}()
		_, _ = sel.Select(nil, diff.SelectInput{Path: "keep/main.go", Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly}) //nolint:staticcheck // intentional nil-context test
	}()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := sel.Select(canceledCtx, diff.SelectInput{Path: "../bad", Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly}); !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("MatchersSelector unusable path = %v, want ErrOutsideRoot", err)
	}
	if _, err := sel.Select(canceledCtx, diff.SelectInput{Path: "keep/main.go", Kind: diff.SubjectRegular, Shape: diff.ShapeFilesOnly}); !errors.Is(err, context.Canceled) {
		t.Fatalf("MatchersSelector canceled ctx = %v, want context.Canceled", err)
	}
}
