package blame_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestParseParentOverridesAndBlameOverrideApplication(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-revision-list",
		"REQ-blame-options",
	)

	idA := mustHexID(t, object.SHA1, 0x11)
	idB := mustHexID(t, object.SHA1, 0x22)
	idC := mustHexID(t, object.SHA1, 0x33)

	raw := strings.Join([]string{
		"# comment header",
		"",
		"   \t\r",
		idC.String() + "\r",
		strings.ToUpper(idB.String()) + " " + idA.String() + "\t" + idC.String() + "  ",
	}, "\n") + "\n"

	overrides, err := blame.ParseParentOverrides([]byte(raw), object.SHA1)
	if err != nil {
		t.Fatalf("ParseParentOverrides failed: %v", err)
	}
	if len(overrides) != 2 {
		t.Fatalf("got %d overrides, want 2", len(overrides))
	}
	if cParents, ok := overrides[idC]; !ok || len(cParents) != 0 {
		t.Fatalf("overrides[idC] = (%v, %v)", cParents, ok)
	}
	if bParents, ok := overrides[idB]; !ok || len(bParents) != 2 || bParents[0] != idA || bParents[1] != idC {
		t.Fatalf("overrides[idB] = (%v, %v)", bParents, ok)
	}

	if _, err := blame.ParseParentOverrides(nil, object.Format(99)); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected invalid format error, got %v", err)
	}

	badInputs := []string{
		"shorthex\n",
		strings.Repeat("0", 40) + "\n",
		idB.String() + "  " + idA.String() + "\n", // double space rejected
		idB.String() + " " + strings.Repeat("0", 40) + "\n",
		idB.String() + " nothex\n",
	}
	for _, bad := range badInputs {
		if _, err := blame.ParseParentOverrides([]byte(bad), object.SHA1); !errors.Is(err, blame.ErrInvalidOptions) {
			t.Fatalf("ParseParentOverrides(%q): got %v, want ErrInvalidOptions", bad, err)
		}
	}

	// End-to-end: c1 -> c2 -> c3; override c3's parent to c1 (later override
	// wins over an earlier override making c3 parentless).
	store := newMemObjectStore(object.SHA1)
	t1 := mustBuildTree(t, store, map[string]fileSpec{
		"a.txt": regularFile("line1\nline2\n"),
	}, nil)
	c1 := mustCommit(t, store, t1, nil, 1000, "c1\n")

	t2 := mustBuildTree(t, store, map[string]fileSpec{
		"a.txt": regularFile("line1\nchanged-in-c2\n"),
	}, nil)
	c2 := mustCommit(t, store, t2, []object.Commit{c1}, 2000, "c2\n")

	t3 := mustBuildTree(t, store, map[string]fileSpec{
		"a.txt": regularFile("line1\nchanged-in-c2\n"),
	}, nil)
	c3 := mustCommit(t, store, t3, []object.Commit{c2}, 3000, "c3\n")

	revsList := strings.Join([]string{
		c3.ID().String(),
		c3.ID().String() + " " + c1.ID().String(),
	}, "\n") + "\n"
	parsedC3Overrides, err := blame.ParseParentOverrides([]byte(revsList), object.SHA1)
	if err != nil {
		t.Fatalf("ParseParentOverrides(revsList): %v", err)
	}
	res, err := blame.Blame(context.Background(), shallow.WithParentOverrides(store, parsedC3Overrides), blame.Request{
		Start:   c3,
		Path:    "a.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame with WithParentOverrides failed: %v", err)
	}
	// With c3's parent overridden to c1 directly, line 1 comes from c1 (root)
	// and line 2 ("changed-in-c2") appears introduced at c3!
	if len(res.Ranges) != 2 {
		t.Fatalf("got %d ranges (%+v), want 2", len(res.Ranges), res.Ranges)
	}
	if res.Ranges[0].CommitID != c1.ID() || !res.Ranges[0].Root || res.Ranges[0].LineCount != 1 {
		t.Fatalf("range[0] = %+v", res.Ranges[0])
	}
	if res.Ranges[1].CommitID != c3.ID() || res.Ranges[1].Root || res.Ranges[1].LineCount != 1 {
		t.Fatalf("range[1] = %+v", res.Ranges[1])
	}

	// Overriding non-root c2 to have nil parents makes c2 Root=true;
	// overriding parentless root c1 to have parent c0 makes c1 Root=false!
	t0 := mustBuildTree(t, store, map[string]fileSpec{
		"a.txt": regularFile("from-c0\nline2\n"),
	}, nil)
	c0 := mustCommit(t, store, t0, nil, 500, "c0\n")

	resMakeRoot, err := blame.Blame(context.Background(), shallow.WithParentOverrides(store, map[object.ID][]object.ID{
		c2.ID(): nil,
	}), blame.Request{
		Start:   c3,
		Path:    "a.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(override non-root to nil parents) failed: %v", err)
	}
	if len(resMakeRoot.Ranges) != 1 || resMakeRoot.Ranges[0].CommitID != c2.ID() || !resMakeRoot.Ranges[0].Root || resMakeRoot.Ranges[0].LineCount != 2 {
		t.Fatalf("expected c2 overridden to nil parents to have Root=true, got %+v", resMakeRoot.Ranges)
	}

	resUnroot, err := blame.Blame(context.Background(), shallow.WithParentOverrides(store, map[object.ID][]object.ID{
		c1.ID(): {c0.ID()},
	}), blame.Request{
		Start:   c1,
		Path:    "a.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(override root c1 to have parent c0) failed: %v", err)
	}
	if len(resUnroot.Ranges) != 2 ||
		resUnroot.Ranges[0].CommitID != c1.ID() || resUnroot.Ranges[0].Root ||
		resUnroot.Ranges[1].CommitID != c0.ID() || !resUnroot.Ranges[1].Root {
		t.Fatalf("expected c1 Root=false and c0 Root=true, got %+v", resUnroot.Ranges)
	}
}

func TestParseIgnoreRevsSkipListAndPeeling(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-ignore",
		"REQ-blame-ignore-files",
		"REQ-blame-endings",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	blobObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	store.put(blobObj)

	tr := mustBuildTree(t, store, map[string]fileSpec{
		"f.txt": regularFile("hello\n"),
	}, nil)
	c1 := mustCommit(t, store, tr, nil, 1000, "c1\n")
	c2 := mustCommit(t, store, tr, []object.Commit{c1}, 2000, "c2\n")
	tagInner := mustAnnotatedTag(t, store, "v1-inner", c2, 2100)
	tagOuter := mustAnnotatedTag(t, store, "v1-outer", tagInner, 2200)
	tagToTree := mustAnnotatedTag(t, store, "v1-tree", tr, 2300)

	missingID := mustHexID(t, object.SHA1, 0x99)
	promisedID := mustHexID(t, object.SHA1, 0x88)
	store.markPromised(promisedID, "origin")
	nullHex := strings.Repeat("0", object.SHA1HexSize)

	skipList := strings.Join([]string{
		"# leading comment",
		"   # indented comment",
		"",
		nullHex,                 // valid full-length null hex -> skipped
		missingID.String(),      // absent object -> skipped
		promisedID.String(),     // promised object -> skipped without fetch
		tr.ID().String(),        // tree object -> skipped
		blobObj.ID().String(),   // blob object -> skipped
		tagToTree.ID().String(), // tag peeling to tree -> skipped
		"  " + strings.ToUpper(c1.ID().String()) + "   # inline comment",
		tagOuter.ID().String(),
		c2.ID().String(), // duplicate after peeling tagOuter -> c2
	}, "\n") + "\n"

	ids, err := blame.ParseIgnoreRevs(ctx, store, object.SHA1, []byte(skipList))
	if err != nil {
		t.Fatalf("ParseIgnoreRevs failed: %v", err)
	}
	if len(ids) != 2 || ids[0] != c1.ID() || ids[1] != c2.ID() {
		t.Fatalf("ParseIgnoreRevs = %v, want [%s, %s]", ids, c1.ID(), c2.ID())
	}

	// Skip-list containing only non-commit / missing / null valid hex IDs yields empty result cleanly.
	onlySkipped := strings.Join([]string{
		nullHex,
		tr.ID().String(),
		blobObj.ID().String(),
		missingID.String(),
		promisedID.String(),
	}, "\n") + "\n"
	emptyIDs, err := blame.ParseIgnoreRevs(ctx, store, object.SHA1, []byte(onlySkipped))
	if err != nil || len(emptyIDs) != 0 {
		t.Fatalf("ParseIgnoreRevs(onlySkipped) = (%v, %v), want (nil, nil)", emptyIDs, err)
	}

	// Nil reader mode validates syntax, skips null hex, and deduplicates without store lookup.
	rawIDs, err := blame.ParseIgnoreRevs(ctx, nil, object.SHA1, []byte(nullHex+"\n"+c1.ID().String()+"\n"+c1.ID().String()+"\n"))
	if err != nil || len(rawIDs) != 1 || rawIDs[0] != c1.ID() {
		t.Fatalf("ParseIgnoreRevs(nil reader) = (%v, %v)", rawIDs, err)
	}

	// Malformed hex tokens fail with ErrInvalidOptions even after skipped valid hex lines.
	for _, bad := range []string{
		"NOREV\n",
		"1234\n",
		strings.Repeat("z", object.SHA1HexSize) + "\n",
		c1.ID().String() + " extra\n",
		tr.ID().String() + "\nNOREV\n",
	} {
		if _, err := blame.ParseIgnoreRevs(ctx, store, object.SHA1, []byte(bad)); !errors.Is(err, blame.ErrInvalidOptions) {
			t.Fatalf("ParseIgnoreRevs(%q): expected ErrInvalidOptions, got %v", bad, err)
		}
	}

	// Format mismatch and invalid format fail with ErrInvalidOptions.
	if _, err := blame.ParseIgnoreRevs(ctx, store, object.SHA256, nil); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected format mismatch error, got %v", err)
	}
	if _, err := blame.ParseIgnoreRevs(ctx, nil, object.Format(99), nil); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected invalid format error, got %v", err)
	}

	// Genuine storage/corruption errors and context cancellation propagate.
	corruptID := mustHexID(t, object.SHA1, 0x77)
	store.injectFailure(corruptID, &object.CorruptError{ID: corruptID, Detail: "corrupt loose object"})
	if _, err := blame.ParseIgnoreRevs(ctx, store, object.SHA1, []byte(corruptID.String()+"\n")); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("expected object.ErrCorrupt propagation, got %v", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := blame.ParseIgnoreRevs(canceledCtx, store, object.SHA1, []byte(c1.ID().String()+"\n")); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestIgnoreRevsFuzzyFingerprintsUnblamableAndMerges(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-ignore",
		"REQ-blame-pass",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Commit A introduces line 1 and line 3; Commit B introduces line 2.
	tA := mustBuildTree(t, store, map[string]fileSpec{
		"calc.go": regularFile(strings.Join([]string{
			"func calculateAlphaTotal(count int) int {",
			"    return count * 2",
			"}",
		}, "\n") + "\n"),
	}, nil)
	cA := mustCommit(t, store, tA, nil, 1000, "A\n")

	tB := mustBuildTree(t, store, map[string]fileSpec{
		"calc.go": regularFile(strings.Join([]string{
			"func calculateAlphaTotal(count int) int {",
			"    scaledValue := count * 42",
			"    return scaledValue",
			"}",
		}, "\n") + "\n"),
	}, nil)
	cB := mustCommit(t, store, tB, []object.Commit{cA}, 2000, "B\n")

	// Commit X reformats/renames case on lines 1-2, leaves "}" unchanged, and
	// appends a completely unrelated short line "z9()" that cannot match any
	// parent line -> unblamable at X!
	tX := mustBuildTree(t, store, map[string]fileSpec{
		"calc.go": regularFile(strings.Join([]string{
			"func CalculateAlphaTotal( count int ) int {",
			"    ScaledValue := count * 42",
			"    return ScaledValue",
			"z9()",
			"}",
		}, "\n") + "\n"),
	}, nil)
	cX := mustCommit(t, store, tX, []object.Commit{cB}, 3000, "X reformat\n")

	opts := blame.DefaultOptions()
	opts.IgnoreRevs = []object.ID{cX.ID()}

	res, err := blame.Blame(ctx, store, blame.Request{
		Start:   cX,
		Path:    "calc.go",
		Options: opts,
	})
	if err != nil {
		t.Fatalf("Blame with IgnoreRevs failed: %v", err)
	}

	// Expected line attributions:
	// Final line 0 -> cA, Ignored=true, Unblamable=false
	// Final lines 1..2 -> cB, Ignored=true, Unblamable=false
	// Final line 3 ("z9()") -> cX, Ignored=false, Unblamable=true
	// Final line 4 ("}") -> cA, Ignored=false, Unblamable=false (unchanged line passed before ignore heuristic!)
	if len(res.Ranges) != 4 {
		t.Fatalf("got %d ranges (%+v), want 4", len(res.Ranges), res.Ranges)
	}
	r0, r1, r2, r3 := res.Ranges[0], res.Ranges[1], res.Ranges[2], res.Ranges[3]
	if r0.CommitID != cA.ID() || r0.FinalStart != 0 || r0.LineCount != 1 || !r0.Ignored || r0.Unblamable {
		t.Fatalf("range[0] = %+v", r0)
	}
	if r1.CommitID != cB.ID() || r1.FinalStart != 1 || r1.LineCount != 2 || !r1.Ignored || r1.Unblamable {
		t.Fatalf("range[1] = %+v", r1)
	}
	if r2.CommitID != cX.ID() || r2.FinalStart != 3 || r2.LineCount != 1 || r2.Ignored || !r2.Unblamable {
		t.Fatalf("range[2] = %+v", r2)
	}
	if r3.CommitID != cA.ID() || r3.FinalStart != 4 || r3.LineCount != 1 || r3.Ignored || r3.Unblamable {
		t.Fatalf("range[3] = %+v", r3)
	}

	// Ignored merge commit: unchanged lines from each parent pass cleanly
	// without setting Ignored=true.
	tBase := mustBuildTree(t, store, map[string]fileSpec{
		"m.txt": regularFile("L1\nL2\nL3\n"),
	}, nil)
	cBase := mustCommit(t, store, tBase, nil, 4000, "base\n")

	tLeft := mustBuildTree(t, store, map[string]fileSpec{
		"m.txt": regularFile("LEFT\nL2\nL3\n"),
	}, nil)
	cLeft := mustCommit(t, store, tLeft, []object.Commit{cBase}, 4100, "left\n")

	tRight := mustBuildTree(t, store, map[string]fileSpec{
		"m.txt": regularFile("L1\nL2\nRIGHT\n"),
	}, nil)
	cRight := mustCommit(t, store, tRight, []object.Commit{cBase}, 4200, "right\n")

	tMerge := mustBuildTree(t, store, map[string]fileSpec{
		"m.txt": regularFile("LEFT\nL2\nRIGHT\n"),
	}, nil)
	cMerge := mustCommit(t, store, tMerge, []object.Commit{cLeft, cRight}, 4300, "merge\n")

	mergeOpts := blame.DefaultOptions()
	mergeOpts.IgnoreRevs = []object.ID{cMerge.ID()}
	mergeRes, err := blame.Blame(ctx, store, blame.Request{
		Start:   cMerge,
		Path:    "m.txt",
		Options: mergeOpts,
	})
	if err != nil {
		t.Fatalf("Blame(ignored merge) failed: %v", err)
	}
	if len(mergeRes.Ranges) != 3 ||
		mergeRes.Ranges[0].CommitID != cLeft.ID() || mergeRes.Ranges[0].Ignored ||
		mergeRes.Ranges[1].CommitID != cBase.ID() || mergeRes.Ranges[1].Ignored ||
		mergeRes.Ranges[2].CommitID != cRight.ID() || mergeRes.Ranges[2].Ignored {
		t.Fatalf("unexpected ignored merge ranges: %+v", mergeRes.Ranges)
	}

	// Custom IgnoredLineMatcher seam: caller override controls mapping, out-of-bounds
	// and negative indices degrade cleanly to unblamable, and typed-nil
	// IgnoredLineMatcherFunc is rejected by ValidateOptions.
	var nilMatcher blame.IgnoredLineMatcherFunc
	if got := nilMatcher.MatchIgnoredLines(blame.IgnoredLineRequest{TargetCount: 1}); got != nil {
		t.Fatalf("nil IgnoredLineMatcherFunc = %v, want nil", got)
	}
	badMatcherOpts := blame.DefaultOptions()
	badMatcherOpts.IgnoredLineMatcher = nilMatcher
	if err := blame.ValidateOptions(badMatcherOpts); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("ValidateOptions(typed-nil IgnoredLineMatcherFunc) = %v, want ErrInvalidOptions", err)
	}

	customOpts := blame.DefaultOptions()
	customOpts.IgnoreRevs = []object.ID{cX.ID()}
	customOpts.IgnoredLineMatcher = blame.IgnoredLineMatcherFunc(func(req blame.IgnoredLineRequest) []int {
		// Map line 0 to parent line 0, leave line 1 out-of-bounds (999 -> unblamable),
		// return short slice so remaining lines also become unblamable.
		return []int{0, 999}
	})
	customRes, err := blame.Blame(ctx, store, blame.Request{
		Start:   cX,
		Path:    "calc.go",
		Options: customOpts,
	})
	if err != nil {
		t.Fatalf("Blame(custom IgnoredLineMatcher): %v", err)
	}
	if len(customRes.Ranges) != 3 ||
		customRes.Ranges[0].CommitID != cA.ID() || !customRes.Ranges[0].Ignored ||
		customRes.Ranges[1].CommitID != cX.ID() || !customRes.Ranges[1].Unblamable || customRes.Ranges[1].LineCount != 3 ||
		customRes.Ranges[2].CommitID != cA.ID() || customRes.Ranges[2].Ignored || customRes.Ranges[2].Unblamable {
		t.Fatalf("unexpected custom matcher ranges: %+v", customRes.Ranges)
	}

	// Banded DP path (> 65536 cells, asymmetric aspect ratio): aligns lines cleanly
	// without disconnecting or quadratic blowup.
	const bigP, bigT = 600, 120 // 72,000 > 65,536
	bigParent := make([][]byte, bigP)
	for i := range bigParent {
		bigParent[i] = []byte(fmt.Sprintf("func parentItemNumber_%04d(value int) int {\n", i))
	}
	bigTarget := make([][]byte, bigT)
	for j := range bigT {
		pIdx := j * 5
		bigTarget[j] = []byte(fmt.Sprintf("func ParentItemNumber_%04d( value int ) int {\n", pIdx))
	}
	gotBig := blame.DefaultIgnoredLineMatcher().MatchIgnoredLines(blame.IgnoredLineRequest{
		ParentLines: bigParent,
		TargetLines: bigTarget,
		ParentStart: 0,
		ParentCount: bigP,
		TargetStart: 0,
		TargetCount: bigT,
	})
	if len(gotBig) != bigT {
		t.Fatalf("banded DP returned len=%d, want %d", len(gotBig), bigT)
	}
	for j := range bigT {
		if gotBig[j] != j*5 {
			t.Fatalf("banded DP target[%d] = %d, want %d", j, gotBig[j], j*5)
		}
	}

	// Many-to-one wrapped/split line alignment and high-confidence fallback scan.
	splitMapped := blame.DefaultIgnoredLineMatcher().MatchIgnoredLines(blame.IgnoredLineRequest{
		ParentLines: [][]byte{
			[]byte("alpha_moved_helper_signature(firstArg, secondArg)\n"),
			[]byte("computeCombinedMetric(leftWeight, rightWeight)\n"),
		},
		TargetLines: [][]byte{
			[]byte("computeCombinedMetric(leftWeight,\n"),
			[]byte("                      rightWeight)\n"),
			[]byte("Alpha_Moved_Helper_Signature(firstArg, secondArg)\n"),
		},
		ParentStart: 1,
		ParentCount: 1,
		TargetStart: 0,
		TargetCount: 3,
	})
	if len(splitMapped) != 3 || splitMapped[0] != 1 || splitMapped[1] != 1 || splitMapped[2] != 0 {
		t.Fatalf("split + fallback mapping = %v, want [1 1 0]", splitMapped)
	}

	// Degenerate / out-of-bounds IgnoredLineRequest inputs never panic, and
	// over-large TargetCount clamps allocation to available target lines.
	defMatcher := blame.DefaultIgnoredLineMatcher()
	for _, badReq := range []blame.IgnoredLineRequest{
		{},
		{TargetCount: -1},
		{ParentLines: [][]byte{[]byte("abc\n")}, TargetLines: [][]byte{[]byte("abc\n")}, TargetStart: -1, TargetCount: 1},
		{ParentLines: [][]byte{[]byte("abc\n")}, TargetLines: [][]byte{[]byte("abc\n")}, TargetStart: 5, TargetCount: 1},
	} {
		if got := defMatcher.MatchIgnoredLines(badReq); got != nil {
			t.Fatalf("DefaultIgnoredLineMatcher(%+v) = %v, want nil", badReq, got)
		}
	}
	clampedOut := defMatcher.MatchIgnoredLines(blame.IgnoredLineRequest{
		ParentLines: [][]byte{[]byte("alpha_clamped_line\n")},
		TargetLines: [][]byte{[]byte("alpha_clamped_line\n")},
		ParentStart: 0,
		ParentCount: 1,
		TargetStart: 0,
		TargetCount: 1_000_000_000,
	})
	if len(clampedOut) != 1 || clampedOut[0] != 0 {
		t.Fatalf("clamped huge TargetCount = %v, want [0]", clampedOut)
	}

	// Extreme aspect-ratio banded DP (P*T > 65,536 -> !full) with off-center
	// matches in both P >> T (step > ignoredMinDPBand) and T >> P (band < P)
	// orientations.
	const wideP, narrowT = 2000, 50 // 100,000 > 65,536; step = 40 > 32
	wideParent := make([][]byte, wideP)
	for i := range wideParent {
		wideParent[i] = []byte(fmt.Sprintf("func wideParentSymbol_%04d(arg int) int {\n", i))
	}
	narrowTarget := make([][]byte, narrowT)
	for j := range narrowT {
		pIdx := j*40 + 15
		narrowTarget[j] = []byte(fmt.Sprintf("func WideParentSymbol_%04d( arg int ) int {\n", pIdx))
	}
	gotWide := defMatcher.MatchIgnoredLines(blame.IgnoredLineRequest{
		ParentLines: wideParent,
		TargetLines: narrowTarget,
		ParentStart: 0,
		ParentCount: wideP,
		TargetStart: 0,
		TargetCount: narrowT,
	})
	if len(gotWide) != narrowT {
		t.Fatalf("wide banded DP len=%d, want %d", len(gotWide), narrowT)
	}
	for j := range narrowT {
		if gotWide[j] != j*40+15 {
			t.Fatalf("wide banded DP target[%d] = %d, want %d", j, gotWide[j], j*40+15)
		}
	}

	const tallP, tallT = 80, 1000 // 80,000 > 65,536; band = 32 < 80
	tallParent := make([][]byte, tallP)
	for k := range tallP {
		tallParent[k] = []byte(fmt.Sprintf("func tallParentSymbol_%04d(arg int) int {\n", k))
	}
	tallTarget := make([][]byte, tallT)
	for j := range tallT {
		tallTarget[j] = []byte(fmt.Sprintf("filler_tall_target_line_%04d\n", j))
	}
	for k := range tallP {
		tIdx := k*12 + 5
		tallTarget[tIdx] = []byte(fmt.Sprintf("func TallParentSymbol_%04d( arg int ) int {\n", k))
	}
	gotTall := defMatcher.MatchIgnoredLines(blame.IgnoredLineRequest{
		ParentLines: tallParent,
		TargetLines: tallTarget,
		ParentStart: 0,
		ParentCount: tallP,
		TargetStart: 0,
		TargetCount: tallT,
	})
	if len(gotTall) != tallT {
		t.Fatalf("tall banded DP len=%d, want %d", len(gotTall), tallT)
	}
	for k := range tallP {
		if gotTall[k*12+5] != k {
			t.Fatalf("tall banded DP target[%d] = %d, want %d", k*12+5, gotTall[k*12+5], k)
		}
	}

	// Large-file (> 2*ignoredFallbackScanRadius) fallback scan uses parent
	// coordinates for both windowing and nearest-line tie-breaking.
	const largeParentN = 2500
	largeInsParent := make([][]byte, largeParentN)
	for i := range largeInsParent {
		largeInsParent[i] = []byte(fmt.Sprintf("func parentStableEntry_%04d(x int) int {\n", i))
	}
	largeInsTarget := make([][]byte, 3605)
	for i := range largeInsTarget {
		largeInsTarget[i] = []byte(fmt.Sprintf("filler_inserted_prefix_%04d\n", i))
	}
	largeInsTarget[3600] = []byte("func ParentStableEntry_2095( x int ) int {\n")
	gotLargeIns := defMatcher.MatchIgnoredLines(blame.IgnoredLineRequest{
		ParentLines: largeInsParent,
		TargetLines: largeInsTarget,
		ParentStart: 2100,
		ParentCount: 0,
		TargetStart: 3600,
		TargetCount: 1,
	})
	if len(gotLargeIns) != 1 || gotLargeIns[0] != 2095 {
		t.Fatalf("large-file offset insertion fallback = %v, want [2095]", gotLargeIns)
	}

	const largeDelParentN = 4000
	largeDelParent := make([][]byte, largeDelParentN)
	for i := range largeDelParent {
		largeDelParent[i] = []byte(fmt.Sprintf("unique_parent_line_%04d\n", i))
	}
	dupLine := []byte("func sharedDuplicateSignature(leftVal, rightVal int) int {\n")
	largeDelParent[50] = dupLine
	largeDelParent[1610] = dupLine
	largeDelTarget := make([][]byte, 200)
	for i := range largeDelTarget {
		largeDelTarget[i] = []byte(fmt.Sprintf("other_target_line_%04d\n", i))
	}
	largeDelTarget[100] = []byte("func SharedDuplicateSignature( leftVal, rightVal int ) int {\n")
	gotLargeDel := defMatcher.MatchIgnoredLines(blame.IgnoredLineRequest{
		ParentLines: largeDelParent,
		TargetLines: largeDelTarget,
		ParentStart: 1600,
		ParentCount: 0,
		TargetStart: 100,
		TargetCount: 1,
	})
	if len(gotLargeDel) != 1 || gotLargeDel[0] != 1610 {
		t.Fatalf("large-file offset deletion nearest-parent fallback = %v, want [1610]", gotLargeDel)
	}

	// Ignored merge commit where P1 fails to match (marking suspect unblamable)
	// and P2 matches must clear Unblamable on the P2-attributed range.
	tMP1 := mustBuildTree(t, store, map[string]fileSpec{
		"mg.go": regularFile("completely_unrelated_alpha_111\n"),
	}, nil)
	cMP1 := mustCommit(t, store, tMP1, nil, 5000, "mp1\n")
	tMP2 := mustBuildTree(t, store, map[string]fileSpec{
		"mg.go": regularFile("func computeWidgetValue(input int) int {\n"),
	}, nil)
	cMP2 := mustCommit(t, store, tMP2, nil, 5100, "mp2\n")
	tMM := mustBuildTree(t, store, map[string]fileSpec{
		"mg.go": regularFile("func ComputeWidgetValue( input int ) int {\n"),
	}, nil)
	cMM := mustCommit(t, store, tMM, []object.Commit{cMP1, cMP2}, 5200, "mm ignored\n")

	ignMergeOpts := blame.DefaultOptions()
	ignMergeOpts.IgnoreRevs = []object.ID{cMM.ID()}
	ignMergeRes, err := blame.Blame(ctx, store, blame.Request{
		Start:   cMM,
		Path:    "mg.go",
		Options: ignMergeOpts,
	})
	if err != nil {
		t.Fatalf("Blame(ignored merge P1-miss P2-hit): %v", err)
	}
	if len(ignMergeRes.Ranges) != 1 ||
		ignMergeRes.Ranges[0].CommitID != cMP2.ID() ||
		!ignMergeRes.Ranges[0].Ignored ||
		ignMergeRes.Ranges[0].Unblamable {
		t.Fatalf("ignored merge P1-miss P2-hit = %+v, want cMP2 Ignored=true Unblamable=false", ignMergeRes.Ranges)
	}

	// Ignored commit + CopyModified: line left unblamable by IgnoredLineMatcher
	// then reassigned by copy detection to parent donor file must clear Unblamable.
	copiedDonorLine := "CopiedBlockFromDonorMoreThanFortyAlnumChars12345\n"
	tCP1 := mustBuildTree(t, store, map[string]fileSpec{
		"a.txt":     regularFile("unrelated_base_content\n"),
		"donor.txt": regularFile(copiedDonorLine),
	}, nil)
	cCP1 := mustCommit(t, store, tCP1, nil, 5300, "cp1\n")
	tCP2 := mustBuildTree(t, store, map[string]fileSpec{
		"a.txt":     regularFile("unrelated_base_content\n" + copiedDonorLine),
		"donor.txt": regularFile("donor_replaced\n"),
	}, nil)
	cCP2 := mustCommit(t, store, tCP2, []object.Commit{cCP1}, 5400, "cp2 ignored\n")

	ignCopyOpts := blame.DefaultOptions()
	ignCopyOpts.IgnoreRevs = []object.ID{cCP2.ID()}
	ignCopyOpts.CopyScope = blame.CopyModified
	ignCopyOpts.IgnoredLineMatcher = blame.IgnoredLineMatcherFunc(func(req blame.IgnoredLineRequest) []int {
		return nil // force unblamable during ignore pass so copy pass reassigns it
	})
	ignCopyRes, err := blame.Blame(ctx, store, blame.Request{
		Start:   cCP2,
		Path:    "a.txt",
		Options: ignCopyOpts,
	})
	if err != nil {
		t.Fatalf("Blame(ignored + CopyModified): %v", err)
	}
	if len(ignCopyRes.Ranges) != 2 ||
		ignCopyRes.Ranges[1].CommitID != cCP1.ID() ||
		ignCopyRes.Ranges[1].OrigPath != "donor.txt" ||
		ignCopyRes.Ranges[1].Unblamable {
		t.Fatalf("ignored + CopyModified = %+v, want cCP1 donor.txt Unblamable=false", ignCopyRes.Ranges)
	}

	// Custom matcher calling append on ParentLines/TargetLines elements cannot
	// clobber adjacent lines (3-index capacity clipping).
	appendOpts := blame.DefaultOptions()
	appendOpts.IgnoreRevs = []object.ID{cX.ID()}
	appendOpts.IgnoredLineMatcher = blame.IgnoredLineMatcherFunc(func(req blame.IgnoredLineRequest) []int {
		if len(req.ParentLines) > 0 {
			_ = append(req.ParentLines[0], 'X', 'X', 'X')
		}
		if len(req.TargetLines) > 0 {
			_ = append(req.TargetLines[0], 'Y', 'Y', 'Y')
		}
		return []int{0}
	})
	appendRes, err := blame.Blame(ctx, store, blame.Request{
		Start:   cX,
		Path:    "calc.go",
		Options: appendOpts,
	})
	if err != nil {
		t.Fatalf("Blame(append in IgnoredLineMatcher): %v", err)
	}
	wantContent := strings.Join([]string{
		"func CalculateAlphaTotal( count int ) int {",
		"    ScaledValue := count * 42",
		"    return ScaledValue",
		"z9()",
		"}",
	}, "\n") + "\n"
	if string(appendRes.Report.Content) != wantContent {
		t.Fatalf("Report.Content mutated by custom matcher append: got %q, want %q", string(appendRes.Report.Content), wantContent)
	}

	// Overlapping suspects from child ignored repeat-mapping passed into a second
	// ignored parent keep retained suspects sorted by sLno without panicking or
	// yielding out-of-order OrigStart.
	tOV0 := mustBuildTree(t, store, map[string]fileSpec{
		"ov.txt": regularFile("anchor_top\nmatched_middle_line_12345\nanchor_bot\n"),
	}, nil)
	cOV0 := mustCommit(t, store, tOV0, nil, 5500, "ov0\n")
	tOV1 := mustBuildTree(t, store, map[string]fileSpec{
		"ov.txt": regularFile("anchor_top\nunmatched_1\nmatched_middle_line_12345_v1\nunmatched_3\nanchor_bot\n"),
	}, nil)
	cOV1 := mustCommit(t, store, tOV1, []object.Commit{cOV0}, 5600, "ov1 ignored\n")
	tOV2 := mustBuildTree(t, store, map[string]fileSpec{
		"ov.txt": regularFile("anchor_top\nchild_wrap_a\nchild_wrap_b\nchild_wrap_c\nchild_wrap_d\nanchor_bot\n"),
	}, nil)
	cOV2 := mustCommit(t, store, tOV2, []object.Commit{cOV1}, 5700, "ov2 ignored\n")

	ovOpts := blame.DefaultOptions()
	ovOpts.IgnoreRevs = []object.ID{cOV1.ID(), cOV2.ID()}
	ovOpts.IgnoredLineMatcher = blame.IgnoredLineMatcherFunc(func(req blame.IgnoredLineRequest) []int {
		if req.TargetCount == 4 {
			// Create overlapping suspects on cOV1: e1=[1..3] and e2=[1..1].
			return []int{1, 2, 3, 1}
		}
		// On cOV1 -> cOV0, match target line 2 (index 1 in hunk) to parent line 1,
		// leaving e1's sLno=1 & sLno=3 plus e2's sLno=1 in retained as [1, 3, 1]
		// before sortSuspectsBySourceLine restores [1, 1, 3].
		return []int{-1, 1, -1}
	})
	ovStream, err := blame.Open(ctx, store, blame.Request{
		Start:   cOV2,
		Path:    "ov.txt",
		Options: ovOpts,
	})
	if err != nil {
		t.Fatalf("Open(overlapping ignored suspects): %v", err)
	}
	defer func() { _ = ovStream.Close() }()
	prevOrigByCommit := make(map[object.ID]int)
	coveredOV := make([]bool, 6)
	for {
		r, ok, err := ovStream.Next(ctx)
		if err != nil {
			t.Fatalf("Next(overlapping ignored suspects): %v", err)
		}
		if !ok {
			break
		}
		if prev, seen := prevOrigByCommit[r.CommitID]; seen && r.OrigStart < prev {
			t.Fatalf("out-of-order OrigStart for commit %s: got %d after %d", r.CommitID, r.OrigStart, prev)
		}
		prevOrigByCommit[r.CommitID] = r.OrigStart
		for k := r.FinalStart; k < r.FinalStart+r.LineCount; k++ {
			if coveredOV[k] {
				t.Fatalf("duplicate coverage of final line %d", k)
			}
			coveredOV[k] = true
		}
	}
	for k, ok := range coveredOV {
		if !ok {
			t.Fatalf("missing coverage of final line %d", k)
		}
	}
}

func TestIgnoreRevsPartitionCoverageProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-blame-ignore", "REQ-blame-coordinates")

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		store := newMemObjectStore(object.SHA1)
		numCommits := rapid.IntRange(2, 6).Draw(rt, "numCommits")
		var commits []object.Commit
		validCommitIDs := make(map[object.ID]bool, numCommits)

		for cIdx := range numCommits {
			numLines := rapid.IntRange(1, 8).Draw(rt, fmt.Sprintf("lines_%d", cIdx))
			var sb strings.Builder
			for lIdx := range numLines {
				tok := rapid.SampledFrom([]string{
					"alpha_identifier_one_1234567890",
					"ALPHA_IDENTIFIER_ONE_1234567890 ",
					"beta_computation_value(x_param_12345)",
					"beta_computation_value( x_param_12345 )",
					"short",
					"completely_distinct_token_xyz_987654",
				}).Draw(rt, fmt.Sprintf("tok_%d_%d", cIdx, lIdx))
				sb.WriteString(tok)
				sb.WriteByte('\n')
			}
			donorLines := rapid.SampledFrom([]string{
				"alpha_identifier_one_1234567890\n",
				"beta_computation_value(x_param_12345)\n",
				"donor_unique_content_line\n",
			}).Draw(rt, fmt.Sprintf("donor_%d", cIdx))
			tr := mustBuildTree(t, store, map[string]fileSpec{
				"p.txt":     regularFile(sb.String()),
				"donor.txt": regularFile(donorLines),
			}, nil)
			var parents []object.Commit
			if len(commits) == 1 {
				parents = []object.Commit{commits[0]}
			} else if len(commits) >= 2 {
				p1Idx := rapid.IntRange(0, len(commits)-1).Draw(rt, fmt.Sprintf("p1_%d", cIdx))
				parents = []object.Commit{commits[p1Idx]}
				if rapid.Bool().Draw(rt, fmt.Sprintf("merge_%d", cIdx)) {
					p2Idx := rapid.IntRange(0, len(commits)-1).Draw(rt, fmt.Sprintf("p2_%d", cIdx))
					if p2Idx != p1Idx {
						parents = append(parents, commits[p2Idx])
					}
				}
			}
			c := mustCommit(t, store, tr, parents, int64(1000+cIdx*100), fmt.Sprintf("c%d\n", cIdx))
			commits = append(commits, c)
			validCommitIDs[c.ID()] = true
		}

		opts := blame.DefaultOptions()
		opts.DetectMoves = rapid.Bool().Draw(rt, "detectMoves")
		if rapid.Bool().Draw(rt, "copyModified") {
			opts.CopyScope = blame.CopyModified
			opts.CopyScore = 15
		}
		ignoreSet := make(map[object.ID]bool, len(commits))
		for _, c := range commits {
			if rapid.Bool().Draw(rt, "ignore_"+c.ID().String()[:6]) {
				opts.IgnoreRevs = append(opts.IgnoreRevs, c.ID())
				ignoreSet[c.ID()] = true
			}
		}

		tip := commits[len(commits)-1]
		res, err := blame.Blame(ctx, store, blame.Request{
			Start:   tip,
			Path:    "p.txt",
			Options: opts,
		})
		if err != nil {
			rt.Fatalf("Blame failed: %v", err)
		}

		cursor := 0
		for i, r := range res.Ranges {
			if !validCommitIDs[r.CommitID] {
				rt.Fatalf("range %d attributed to unknown commit %s", i, r.CommitID)
			}
			if r.Unblamable && !ignoreSet[r.CommitID] {
				rt.Fatalf("range %d marked Unblamable on non-ignored commit %s: %+v", i, r.CommitID, r)
			}
			if r.FinalStart != cursor || r.LineCount <= 0 || r.OrigStart < 0 {
				rt.Fatalf("range %d invalid coordinates: %+v (expected FinalStart=%d)", i, r, cursor)
			}
			cursor += r.LineCount
		}
		if cursor != res.Report.TotalLines {
			rt.Fatalf("covered %d lines, want TotalLines=%d", cursor, res.Report.TotalLines)
		}
	})
}
