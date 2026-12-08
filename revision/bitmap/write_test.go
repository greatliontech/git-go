package bitmap_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestBuildPreflightClosureXORAndIncrementalChain(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-preflight",
		"REQ-bitmap-write-explicit",
		"REQ-bitmap-write-closure",
		"REQ-bitmap-write-entry-order",
		"REQ-bitmap-write-xor",
		"REQ-bitmap-write-options",
		"REQ-bitmap-pseudo-write",
		"REQ-bitmap-full-dag",
		"REQ-bitmap-midx-layer-order",
	)

	storeSHA1 := newMemStore(object.SHA1)
	cRoot := makeCommit(t, storeSHA1, 100, nil, map[string]string{"f.txt": "v1"}, "root\n")
	_, spaceSHA1 := buildPackIndexAndSpace(t, object.SHA1, storeSHA1.allIDs(), 0x11)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	sha256ID := makeSyntheticID(t, object.SHA256, 0x99, 1)

	// 1. REQ-bitmap-preflight exact precedence:
	// (a) Missing capability beats invalid options, wrong-format ID, unset ID, and canceled ctx.
	badOpts := bitmap.DefaultWriteOptions()
	badOpts.Selection = bitmap.SelectionMode(99)
	badOpts.SelectedCommits = []object.ID{sha256ID, {}}
	if _, err := bitmap.Build(canceledCtx, nil, spaceSHA1, badOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil source = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := bitmap.Build(canceledCtx, storeSHA1, nil, badOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil space = %v, want ErrCapabilityUnavailable", err)
	}

	// (b) Invalid bitmap options beats wrong-format ID, unset ID, and canceled ctx.
	if _, err := bitmap.Build(canceledCtx, storeSHA1, spaceSHA1, badOpts); !errors.Is(err, bitmap.ErrInvalidOptions) {
		t.Fatalf("invalid Selection = %v, want ErrInvalidOptions", err)
	}

	// (c) Wrong-format ID beats unset ID and canceled ctx.
	fmtOpts := bitmap.DefaultWriteOptions()
	fmtOpts.Selection = bitmap.SelectExplicit
	fmtOpts.SelectedCommits = []object.ID{{}, sha256ID}
	if _, err := bitmap.Build(canceledCtx, storeSHA1, spaceSHA1, fmtOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("wrong-format ID = %v, want ErrFormatMismatch", err)
	}

	// (d) Unset/null ID beats canceled ctx.
	unsetOpts := bitmap.DefaultWriteOptions()
	unsetOpts.Selection = bitmap.SelectExplicit
	unsetOpts.SelectedCommits = []object.ID{{}}
	if _, err := bitmap.Build(canceledCtx, storeSHA1, spaceSHA1, unsetOpts); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("unset ID = %v, want ErrInvalidLookupArgument", err)
	}

	// (e) Canceled ctx returns context.Canceled.
	okOpts := bitmap.DefaultWriteOptions()
	okOpts.Selection = bitmap.SelectExplicit
	okOpts.SelectedCommits = []object.ID{cRoot.ID()}
	if _, err := bitmap.Build(canceledCtx, storeSHA1, spaceSHA1, okOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx = %v, want context.Canceled", err)
	}

	// 2. Closure refusal: commit cChild whose parent cRoot (or blob) is omitted from target space.
	cChild := makeCommit(t, storeSHA1, 200, []object.Commit{cRoot}, map[string]string{"f.txt": "v2"}, "child\n")
	// Build incomplete space containing only cChild and its own tree/blob, omitting cRoot!
	var onlyChildIDs []object.ID
	for _, id := range storeSHA1.allIDs() {
		if id != cRoot.ID() {
			onlyChildIDs = append(onlyChildIDs, id)
		}
	}
	_, incompleteSpace := buildPackIndexAndSpace(t, object.SHA1, onlyChildIDs, 0x12)
	refuseOpts := bitmap.DefaultWriteOptions()
	refuseOpts.Selection = bitmap.SelectExplicit
	refuseOpts.SelectedCommits = []object.ID{cChild.ID()}
	_, err := bitmap.Build(context.Background(), storeSHA1, incompleteSpace, refuseOpts)
	if !errors.Is(err, bitmap.ErrWritingRefused) {
		t.Fatalf("missing parent in target = %v, want ErrWritingRefused", err)
	}

	// 3. Ascending committer-time entry order + configurable XOR compression + NameHash cache.
	// Populate >= 70 shared blobs so full reachability bitmaps span multiple 64-bit literal words
	// and XOR against a nearby ancestor strictly reduces compressed WordCount.
	ctx := context.Background()
	chainStore := newMemStore(object.SHA1)
	var commits []object.Commit
	files := map[string]string{
		"dir/shared1.txt": "shared-content-1",
	}
	for k := range 70 {
		// Add an independent blob alongside each shared blob so each 64-bit word is a dirty literal word
		// (neither all-zero nor all-one) in fullEWAH, allowing XOR to collapse shared words into zero runs.
		otherBlob, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent("other-branch-"+string(rune('A'+k%26))+string(rune('0'+k/26))))
		if bErr != nil {
			t.Fatal(bErr)
		}
		chainStore.putWire(t, otherBlob)
		files[string(rune('a'+k%26))+"_"+string(rune('0'+k/26))+".txt"] = "shared-" + string(rune('A'+k%26)) + string(rune('0'+k/26))
	}
	var prev []object.Commit
	for i := range 14 {
		files["step.txt"] = string(rune('a' + i))
		c := makeCommit(t, chainStore, int64(1000+i*10), prev, files, "")
		commits = append(commits, c)
		prev = []object.Commit{c}
	}
	_, fullSpace := buildPackIndexAndSpace(t, object.SHA1, chainStore.allIDs(), 0x33)

	// Supply commits in reverse order to verify Build sorts entries by ascending committer time.
	revIDs := make([]object.ID, len(commits))
	for i, c := range commits {
		revIDs[len(commits)-1-i] = c.ID()
	}
	wOpts := bitmap.DefaultWriteOptions()
	wOpts.Selection = bitmap.SelectExplicit
	wOpts.SelectedCommits = revIDs
	wOpts.WriteHashCache = true
	wOpts.WriteLookupTable = true

	built, err := bitmap.Build(ctx, chainStore, fullSpace, wOpts)
	if err != nil {
		t.Fatalf("Build(14 commits): %v", err)
	}
	if (built.File.Flags() & bitmap.FlagPseudoMerges) != 0 {
		t.Fatal("FlagPseudoMerges must not be set when 0 pseudo-merges were formed")
	}

	wantAsc := make([]object.ID, len(commits))
	for i, c := range commits {
		wantAsc[i] = c.ID()
	}
	if !slices.Equal(built.SelectedCommits, wantAsc) {
		t.Fatal("ordinary entries were not written in ascending committer-time order")
	}

	sawXOR := false
	for i := uint32(0); i < built.File.EntryCount(); i++ {
		ent, err := built.File.Entry(i)
		if err != nil {
			t.Fatal(err)
		}
		if int(ent.XOROffset) > bitmap.DefaultXORSearchWindow {
			t.Fatalf("entry %d XOROffset = %d, default search limit is %d", i, ent.XOROffset, bitmap.DefaultXORSearchWindow)
		}
		if ent.XOROffset > 0 {
			sawXOR = true
		}
	}
	if !sawXOR {
		t.Fatal("expected XOR compression to select a base on shared-tree commit chain")
	}

	// XORSearchWindow == 0 disables XOR compression; out-of-range values fail ValidateWriteOptions.
	noXOROpts := wOpts
	noXOROpts.XORSearchWindow = 0
	noXORBuilt, err := bitmap.Build(ctx, chainStore, fullSpace, noXOROpts)
	if err != nil {
		t.Fatalf("Build(XORSearchWindow=0): %v", err)
	}
	for i := uint32(0); i < noXORBuilt.File.EntryCount(); i++ {
		ent, eErr := noXORBuilt.File.Entry(i)
		if eErr != nil {
			t.Fatal(eErr)
		}
		if ent.XOROffset != 0 {
			t.Fatalf("XORSearchWindow=0 entry %d XOROffset = %d, want 0", i, ent.XOROffset)
		}
	}
	for _, badWin := range []int{-1, bitmap.MaxXOROffset + 1} {
		badOpts := bitmap.DefaultWriteOptions()
		badOpts.XORSearchWindow = badWin
		if err := bitmap.ValidateWriteOptions(badOpts); !errors.Is(err, bitmap.ErrInvalidOptions) {
			t.Fatalf("ValidateWriteOptions(XORSearchWindow=%d) = %v, want ErrInvalidOptions", badWin, err)
		}
	}

	// Custom CommitSelector overrides default selection (deduplicating repeated IDs),
	// while typed-nil CommitSelectorFunc falls back to default SelectCommits.
	cands, err := bitmap.CollectTargetCandidates(ctx, chainStore, fullSpace, nil)
	if err != nil {
		t.Fatalf("CollectTargetCandidates: %v", err)
	}
	customOpts := bitmap.DefaultWriteOptions()
	customOpts.Candidates = cands
	customOpts.Selector = bitmap.CommitSelectorFunc(func(in []bitmap.CommitCandidate) []bitmap.CommitCandidate {
		ordered := bitmap.OrderCandidates(in)
		return []bitmap.CommitCandidate{ordered[0], ordered[0], ordered[len(ordered)-1]}
	})
	customBuilt, err := bitmap.Build(ctx, chainStore, fullSpace, customOpts)
	if err != nil {
		t.Fatalf("Build(custom CommitSelector): %v", err)
	}
	if len(customBuilt.SelectedCommits) != 2 {
		t.Fatalf("custom CommitSelector selected %d commits, want 2 deduplicated", len(customBuilt.SelectedCommits))
	}

	var nilSelFn bitmap.CommitSelectorFunc
	nilSelOpts := bitmap.DefaultWriteOptions()
	nilSelOpts.Candidates = cands
	nilSelOpts.Selector = nilSelFn
	nilSelBuilt, err := bitmap.Build(ctx, chainStore, fullSpace, nilSelOpts)
	if err != nil {
		t.Fatalf("Build(typed-nil CommitSelectorFunc): %v", err)
	}
	if len(nilSelBuilt.SelectedCommits) != len(commits) {
		t.Fatalf("typed-nil CommitSelectorFunc selected %d commits, want %d", len(nilSelBuilt.SelectedCommits), len(commits))
	}

	// Custom CommitSelector returning wrong-format or unset ID surfaces typed errors cleanly.
	badFmtOpts := bitmap.DefaultWriteOptions()
	badFmtOpts.Candidates = cands
	badFmtOpts.Selector = bitmap.CommitSelectorFunc(func([]bitmap.CommitCandidate) []bitmap.CommitCandidate {
		return []bitmap.CommitCandidate{{}, {ID: makeSyntheticID(t, object.SHA256, 0xaa, 1)}}
	})
	if _, err := bitmap.Build(ctx, chainStore, fullSpace, badFmtOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("custom selector wrong-format ID = %v, want ErrFormatMismatch", err)
	}
	unsetSelOpts := bitmap.DefaultWriteOptions()
	unsetSelOpts.Candidates = cands
	unsetSelOpts.Selector = bitmap.CommitSelectorFunc(func([]bitmap.CommitCandidate) []bitmap.CommitCandidate {
		return []bitmap.CommitCandidate{{}}
	})
	if _, err := bitmap.Build(ctx, chainStore, fullSpace, unsetSelOpts); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("custom selector unset ID = %v, want ErrInvalidLookupArgument", err)
	}

	// XORSearchWindow distance cutoff & nearest-first tie-breaking (REQ-bitmap-write-xor):
	// Build 5 commits in ascending time order:
	//   entry 0 (t=1000): root with 70 shared blobs A
	//   entry 1 (t=1010): child of 0 with identical tree (same reachable set + 1 commit bit)
	//   entry 2 (t=1020): unrelated root with 70 disjoint blobs B
	//   entry 3 (t=1030): unrelated root with 70 disjoint blobs C
	//   entry 4 (t=1040): child of 1 adding 1 blob (distance 3 to entry 1, distance 4 to entry 0)
	// Entry 4 cannot reach entry 1 with XORSearchWindow=2, and selects XOROffset=3 with XORSearchWindow=3.
	// Also test nearest-first tie-breaking: two identical-tree sibling commits at entries 0 and 1
	// followed by entry 2 -> tie breaks to nearest entry (XOROffset=1).
	xorStore := newMemStore(object.SHA1)
	makeClusterFiles := func(prefix string) map[string]string {
		m := make(map[string]string, 70)
		for k := range 70 {
			other, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("%s-sep-%03d", prefix, k)))
			if bErr != nil {
				t.Fatal(bErr)
			}
			xorStore.putWire(t, other)
			m[fmt.Sprintf("%s_%03d.txt", prefix, k)] = fmt.Sprintf("%s-val-%03d", prefix, k)
		}
		return m
	}
	filesA := makeClusterFiles("alpha")
	filesB := makeClusterFiles("beta")
	filesC := makeClusterFiles("gamma")
	xc0 := makeCommit(t, xorStore, 1000, nil, filesA, "xc0\n")
	xc1 := makeCommit(t, xorStore, 1010, []object.Commit{xc0}, filesA, "xc1\n")
	xc2 := makeCommit(t, xorStore, 1020, nil, filesB, "xc2\n")
	xc3 := makeCommit(t, xorStore, 1030, nil, filesC, "xc3\n")
	filesA4 := make(map[string]string, len(filesA)+1)
	for k, v := range filesA {
		filesA4[k] = v
	}
	filesA4["extra.txt"] = "extra-4"
	xc4 := makeCommit(t, xorStore, 1040, []object.Commit{xc1}, filesA4, "xc4\n")
	_, xorSpace := buildPackIndexAndSpace(t, object.SHA1, xorStore.allIDs(), 0x44)

	cutoffOpts := bitmap.DefaultWriteOptions()
	cutoffOpts.Selection = bitmap.SelectExplicit
	cutoffOpts.SelectedCommits = []object.ID{xc0.ID(), xc1.ID(), xc2.ID(), xc3.ID(), xc4.ID()}
	cutoffOpts.XORSearchWindow = 2
	cut2, err := bitmap.Build(ctx, xorStore, xorSpace, cutoffOpts)
	if err != nil {
		t.Fatalf("Build(XORSearchWindow=2): %v", err)
	}
	ent4Win2, err := cut2.File.Entry(4)
	if err != nil {
		t.Fatal(err)
	}
	if ent4Win2.XOROffset != 0 {
		t.Fatalf("XORSearchWindow=2: entry 4 XOROffset = %d, want 0 (entries 0/1 beyond window 2)", ent4Win2.XOROffset)
	}
	cutoffOpts.XORSearchWindow = 3
	cut3, err := bitmap.Build(ctx, xorStore, xorSpace, cutoffOpts)
	if err != nil {
		t.Fatalf("Build(XORSearchWindow=3): %v", err)
	}
	ent4Win3, err := cut3.File.Entry(4)
	if err != nil {
		t.Fatal(err)
	}
	if ent4Win3.XOROffset != 3 {
		t.Fatalf("XORSearchWindow=3: entry 4 XOROffset = %d, want 3 (entry 1 at distance 3)", ent4Win3.XOROffset)
	}

	// Nearest-first tie-breaking: xc0 (t=1000) and xc1 (t=1010) share the same
	// tree, and tieXC2 (t=1020) is a child of xc0/xc1? Build two independent roots
	// with identical 70-blob trees so their XOR word counts against a 3rd sibling
	// with the same tree are strictly identical -> entry 2 must choose XOROffset=1!
	tieStore := newMemStore(object.SHA1)
	tieFiles := make(map[string]string, 70)
	for k := range 70 {
		sep, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("tie-sep-%03d", k)))
		if bErr != nil {
			t.Fatal(bErr)
		}
		tieStore.putWire(t, sep)
		tieFiles[fmt.Sprintf("tie_%03d.txt", k)] = fmt.Sprintf("tie-val-%03d", k)
	}
	tc0 := makeCommit(t, tieStore, 2000, nil, tieFiles, "tc0\n")
	tc1 := makeCommit(t, tieStore, 2010, nil, tieFiles, "tc1\n")
	tc2 := makeCommit(t, tieStore, 2020, nil, tieFiles, "tc2\n")
	_, tieSpace := buildPackIndexAndSpace(t, object.SHA1, tieStore.allIDs(), 0x45)
	tieOpts := bitmap.DefaultWriteOptions()
	tieOpts.Selection = bitmap.SelectExplicit
	tieOpts.SelectedCommits = []object.ID{tc0.ID(), tc1.ID(), tc2.ID()}
	tieBuilt, err := bitmap.Build(ctx, tieStore, tieSpace, tieOpts)
	if err != nil {
		t.Fatalf("Build(XOR tie-break): %v", err)
	}
	tieEnt2, err := tieBuilt.File.Entry(2)
	if err != nil {
		t.Fatal(err)
	}
	if tieEnt2.XOROffset != 1 {
		t.Fatalf("XOR nearest-first tie-break: entry 2 XOROffset = %d, want 1", tieEnt2.XOROffset)
	}

	// Duplicate opts.Candidates rows preserve Preferred=true from later rows.
	dupPrefOpts := bitmap.DefaultWriteOptions()
	dupPrefOpts.Candidates = []bitmap.CommitCandidate{
		{ID: xc0.ID(), CommitterTime: 1000, Preferred: false},
		{ID: xc0.ID(), CommitterTime: 1000, Preferred: true},
	}
	var sawPrefInSel bool
	dupPrefOpts.Selector = bitmap.CommitSelectorFunc(func(in []bitmap.CommitCandidate) []bitmap.CommitCandidate {
		if len(in) == 1 && in[0].Preferred {
			sawPrefInSel = true
		}
		return in
	})
	if _, err := bitmap.Build(ctx, xorStore, xorSpace, dupPrefOpts); err != nil {
		t.Fatalf("Build(duplicate candidate Preferred OR): %v", err)
	}
	if !sawPrefInSel {
		t.Fatal("duplicate candidate row dropped Preferred=true")
	}

	// Verify HASH_CACHE stored NameHash("dir/shared1.txt") on that blob.
	bShared, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("shared-content-1"))
	gotHash, ok := built.Family.NameHash(bShared.ID())
	if !ok || gotHash != bitmap.NameHash("dir/shared1.txt") {
		t.Fatalf("NameHash(dir/shared1.txt) = (0x%08x, %v), want 0x%08x", gotHash, ok, bitmap.NameHash("dir/shared1.txt"))
	}

	// 4. Incremental 2-layer MIDX chain bitmap Build.
	incStore := newMemStore(object.SHA1)
	baseCommit := makeCommit(t, incStore, 500, nil, map[string]string{"base.txt": "base"}, "base\n")
	baseIDs := incStore.allIDs()

	tipCommit := makeCommit(t, incStore, 600, []object.Commit{baseCommit}, map[string]string{"base.txt": "base", "tip.txt": "tip"}, "tip\n")
	allIncIDs := incStore.allIDs()
	tipOnlyIDs := allIncIDs[len(baseIDs):]

	var l0Entries []midx.Entry
	for i, id := range baseIDs {
		l0Entries = append(l0Entries, midx.Entry{ID: id, PackIndex: 0, Offset: uint64(64 + i*64)})
	}
	l0MIDX, l0Rev := buildMIDXLayerWithChunks(t, object.SHA1, []string{"pack-base.idx"}, l0Entries, 0, 0, true, true, true)
	l0Space, err := bitmap.NewMIDXPositionSpace(l0MIDX, l0Rev)
	if err != nil {
		t.Fatal(err)
	}
	l0Cands, err := bitmap.CollectTargetCandidates(ctx, incStore, l0Space, nil)
	if err != nil {
		t.Fatal(err)
	}
	l0Opts := bitmap.DefaultWriteOptions()
	l0Opts.Candidates = l0Cands
	l0Built, err := bitmap.Build(ctx, incStore, l0Space, l0Opts)
	if err != nil {
		t.Fatalf("Build layer 0: %v", err)
	}

	var l1Entries []midx.Entry
	for i, id := range tipOnlyIDs {
		l1Entries = append(l1Entries, midx.Entry{ID: id, PackIndex: 0, Offset: uint64(64 + i*64)})
	}
	l1MIDX, l1Rev := buildMIDXLayerWithChunks(t, object.SHA1, []string{"pack-tip.idx"}, l1Entries, 0, uint32(len(baseIDs)), true, true, true)
	chainSpace, err := bitmap.NewMIDXChainPositionSpace([]bitmap.MIDXLayerInput{
		{MIDX: l0MIDX, RevBytes: l0Rev, Location: "l0.midx"},
		{MIDX: l1MIDX, RevBytes: l1Rev, Location: "l1.midx"},
	})
	if err != nil {
		t.Fatal(err)
	}
	l1Cands, err := bitmap.CollectTargetCandidates(ctx, incStore, chainSpace, []object.ID{tipCommit.ID()})
	if err != nil {
		t.Fatal(err)
	}
	l1Opts := bitmap.DefaultWriteOptions()
	l1Opts.Candidates = l1Cands
	l1Opts.BaseFamily = l0Built.Family
	l1Built, err := bitmap.Build(ctx, incStore, chainSpace, l1Opts)
	if err != nil {
		t.Fatalf("Build layer 1: %v", err)
	}
	if l1Built.Family == nil || len(l1Built.Family.Layers()) != 2 {
		t.Fatalf("expected 2-layer Family on incremental Build, got %v", l1Built.Family)
	}
	// Tip commit's bitmap must include base objects (< BaseObjects) AND tip objects!
	tipBM, ok := l1Built.Family.CommitBitmap(tipCommit.ID())
	if !ok {
		t.Fatal("missing tipCommit bitmap in incremental Family")
	}
	baseBit, _ := chainSpace.BitPosition(baseCommit.ID())
	tipBit, _ := chainSpace.BitPosition(tipCommit.ID())
	if !tipBM.Get(uint64(baseBit)) || !tipBM.Get(uint64(tipBit)) {
		t.Fatalf("incremental tip bitmap missing baseBit=%d or tipBit=%d", baseBit, tipBit)
	}
}

func TestPreflightWriteOptionsPrecedenceAndSortedPathHashes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	storeSHA1 := newMemStore(object.SHA1)

	defer func() {
		if r := recover(); r != "bitmap: nil context.Context is misuse" {
			t.Fatalf("PreflightWriteOptions(nil) panic = %v, want exact misuse message", r)
		}
	}()
	// Test non-panic preflight cases before triggering the final nil-context panic.
	if err := bitmap.PreflightWriteOptions(ctx, "test.Write", nil, object.SHA1, bitmap.DefaultWriteOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil source = %v, want ErrCapabilityUnavailable", err)
	}

	optsNoCaps := bitmap.DefaultWriteOptions()
	optsNoCaps.PseudoMergeGroups = []bitmap.PseudoMergeGroup{{
		Name: "g", Pattern: "refs/", Decay: 1, SampleRate: 1, MaxMerges: 4, StableSize: 4,
	}}
	optsNoCaps.RegexCompiler = regex.CompilerFunc(func(context.Context, string, regex.CompileOptions) (regex.Matcher, error) {
		return stubRegexMatcher{caps: regex.Capabilities{Ranges: false}}, nil
	})
	if err := bitmap.PreflightWriteOptions(ctx, "test.Write", storeSHA1, object.SHA1, optsNoCaps); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("matcher without Ranges = %v, want ErrCapabilityUnavailable", err)
	}

	if err := bitmap.PreflightWriteOptions(ctx, "test.Write", storeSHA1, object.Format(99), bitmap.DefaultWriteOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("invalid format = %v, want ErrInvalidID", err)
	}

	sha256Low := makeSyntheticID(t, object.SHA256, 0x01, 1)
	sha256High := makeSyntheticID(t, object.SHA256, 0xfe, 2)
	nullSHA1, _ := object.SHA1.NullID()

	// Across 64 map-iteration runs, PathHashes containing both wrong-format SHA-256 keys
	// and a null SHA-1 key must deterministically report FormatMismatchError with sha256Low!
	for range 64 {
		opts := bitmap.DefaultWriteOptions()
		opts.PathHashes = map[object.ID]uint32{
			nullSHA1:   1,
			sha256High: 2,
			sha256Low:  3,
		}
		err := bitmap.PreflightWriteOptions(ctx, "test.Write", storeSHA1, object.SHA1, opts)
		var fmtErr *object.FormatMismatchError
		if !errors.As(err, &fmtErr) || fmtErr.ID != sha256Low {
			t.Fatalf("PathHashes preflight = %#v, want FormatMismatchError{ID: %s}", err, sha256Low)
		}
	}

	//nolint:staticcheck // Intentionally testing nil context panic.
	_ = bitmap.PreflightWriteOptions(nil, "test.Write", storeSHA1, object.SHA1, bitmap.DefaultWriteOptions())
}
