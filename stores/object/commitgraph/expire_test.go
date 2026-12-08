package objcommitgraph

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestExpireCutoffActiveRetentionOrderAndCancel(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-expire-inputs",
		"REQ-commit-graph-expire-layers",
		"REQ-commit-graph-expire-layout",
		"REQ-commit-graph-expire-order",
		"REQ-commit-graph-expire-guarantee",
		"REQ-commit-graph-expire-cancel",
		"REQ-commit-graph-expire-record",
		"REQ-commit-graph-alternate-readonly",
	)

	ctx := context.Background()
	objs := newTestMemObjectStore(object.SHA1)
	c1 := persistTestCommit(t, objs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"a.txt": "1"}})
	c2 := persistTestCommit(t, objs, 2000, []object.Commit{c1}, testFixtureCommitOpts{files: map[string]string{"b.txt": "2"}})

	tBase := time.Unix(1_700_000_000, 0).UTC()
	clk := newFixedClock(tBase)

	altRaw := newMemTree()
	_ = altRaw.PublishFile(ctx, SplitGraphsDir+"/graph-alt.graph", []byte("alt"), filetree.WriteOptions{
		CreateParents: true,
		ModTime:       tBase.Add(-24 * time.Hour),
	})
	altSpy := newFaultTree(altRaw)
	altSpy.forbidMutate = true

	localTree := newMemTree()
	sOpts := DefaultOptions()
	sOpts.Clock = clk
	st, err := OpenTree(ctx, localTree, []filetree.Reader{altSpy}, object.SHA1, objs, nil, sOpts)
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}

	// Empty directory -> empty ExpireSummary.
	emptySum, err := st.Expire(ctx, DefaultExpireOptions())
	if err != nil || len(emptySum.Removed) != 0 || emptySum.Uncertain != "" || len(emptySum.Unapplied) != 0 {
		t.Fatalf("Expire(empty) = (%+v, %v)", emptySum, err)
	}

	// Write a 2-layer split chain.
	w0 := DefaultWriteOptions()
	w0.Selection = commitgraph.SelectCommits
	w0.Commits = []object.ID{c1.ID()}
	w0.Split = commitgraph.SplitNoMerge
	res0, err := st.Write(ctx, w0)
	if err != nil {
		t.Fatalf("Write(0): %v", err)
	}
	w1 := DefaultWriteOptions()
	w1.Selection = commitgraph.SelectCommits
	w1.Commits = []object.ID{c2.ID()}
	w1.Split = commitgraph.SplitNoMerge
	res1, err := st.Write(ctx, w1)
	if err != nil {
		t.Fatalf("Write(1): %v", err)
	}
	active0 := LayerFilePath(res0.Chain.Layers()[0].Checksum())
	active1 := LayerFilePath(res1.Chain.Layers()[1].Checksum())

	// Age both active layers into the past; add an old stale .graph, a boundary-exact .graph, a newer .graph, and a non-.graph file.
	_, _ = localTree.SetModTime(ctx, active0, tBase.Add(-2*time.Hour))
	_, _ = localTree.SetModTime(ctx, active1, tBase.Add(-2*time.Hour))

	staleOld := SplitGraphsDir + "/graph-0000old.graph"
	staleExact := SplitGraphsDir + "/graph-0001exact.graph"
	staleNew := SplitGraphsDir + "/graph-0002new.graph"
	nonGraph := SplitGraphsDir + "/notes.txt"

	_ = localTree.PublishFile(ctx, staleOld, []byte("old"), filetree.WriteOptions{
		CreateParents: true,
		ModTime:       tBase.Add(-1 * time.Hour),
	})
	_ = localTree.PublishFile(ctx, staleExact, []byte("exact"), filetree.WriteOptions{
		CreateParents: true,
		ModTime:       tBase,
	})
	_ = localTree.PublishFile(ctx, staleNew, []byte("new"), filetree.WriteOptions{
		CreateParents: true,
		ModTime:       tBase.Add(1 * time.Second),
	})
	_ = localTree.PublishFile(ctx, nonGraph, []byte("keep"), filetree.WriteOptions{
		CreateParents: true,
		ModTime:       tBase.Add(-5 * time.Hour),
	})

	// 1. Default ExpireBefore uses Clock.Now() (tBase): removes staleOld and staleExact,
	// retains active0, active1, staleNew, nonGraph, and alternate!
	exp1, err := st.Expire(ctx, DefaultExpireOptions())
	if err != nil {
		t.Fatalf("Expire(default cutoff): %v", err)
	}
	if !slices.Equal(exp1.Removed, []string{staleOld, staleExact}) {
		t.Fatalf("Expire.Removed = %v, want [%s, %s]", exp1.Removed, staleOld, staleExact)
	}
	for _, kept := range []string{active0, active1, staleNew, nonGraph, ChainFilePath} {
		if _, err := localTree.Lstat(ctx, kept); err != nil {
			t.Fatalf("expected %s retained, got %v", kept, err)
		}
	}
	if altSpy.mutationCount() != 0 {
		t.Fatalf("Expire mutated alternate %d times, want 0", altSpy.mutationCount())
	}

	// 2. Publish standalone info/commit-graph (making commit-graph-chain inactive even if its mtime is in the future!),
	// and verify Expire unlinks commit-graph-chain FIRST before any .graph layer!
	_, _ = localTree.SetModTime(ctx, ChainFilePath, tBase.Add(24*time.Hour))
	if _, err := st.Write(ctx, DefaultWriteOptions()); err != nil {
		t.Fatalf("Write(standalone): %v", err)
	}

	var unlinkSequence []string
	orderOpts := DefaultOptions()
	orderOpts.Clock = clk
	orderOpts.afterExpireUnlink = func(p string) {
		unlinkSequence = append(unlinkSequence, p)
	}
	orderStore, _ := OpenTree(ctx, localTree, nil, object.SHA1, objs, nil, orderOpts)
	exp2, err := orderStore.Expire(ctx, ExpireOptions{ExpireBefore: tBase})
	if err != nil {
		t.Fatalf("Expire(inactive chain): %v", err)
	}
	if len(unlinkSequence) < 3 || unlinkSequence[0] != ChainFilePath {
		t.Fatalf("unlinkSequence = %v, want %s unlinked FIRST", unlinkSequence, ChainFilePath)
	}
	if !slices.Contains(exp2.Removed, ChainFilePath) || !slices.Contains(exp2.Removed, active0) || !slices.Contains(exp2.Removed, active1) {
		t.Fatalf("exp2.Removed = %v", exp2.Removed)
	}
	// staleNew (mtime > tBase) is still retained!
	if _, err := localTree.Lstat(ctx, staleNew); err != nil {
		t.Fatalf("expected newer file %s retained, got %v", staleNew, err)
	}

	// 3. REQ-commit-graph-expire-cancel: cancellation right after unlinking the first qualifying file
	// finishes that step, stops before the rest, and reports Removed + Unapplied!
	cancelTree := newMemTree()
	fA := SplitGraphsDir + "/graph-aaa.graph"
	fB := SplitGraphsDir + "/graph-bbb.graph"
	fC := SplitGraphsDir + "/graph-ccc.graph"
	for _, p := range []string{fA, fB, fC} {
		_ = cancelTree.PublishFile(ctx, p, []byte("x"), filetree.WriteOptions{
			CreateParents: true,
			ModTime:       tBase.Add(-time.Minute),
		})
	}
	expCtx, expCancel := context.WithCancel(ctx)
	cOpts := DefaultOptions()
	cOpts.Clock = clk
	cOpts.afterExpireUnlink = func(p string) {
		if p == fA {
			expCancel()
		}
	}
	cStore, _ := OpenTree(ctx, cancelTree, nil, object.SHA1, objs, nil, cOpts)
	cSum, cErr := cStore.Expire(expCtx, DefaultExpireOptions())
	if !errors.Is(cErr, context.Canceled) {
		t.Fatalf("mid-expire cancel err = %v, want context.Canceled", cErr)
	}
	if !slices.Equal(cSum.Removed, []string{fA}) {
		t.Fatalf("cSum.Removed = %v, want [%s]", cSum.Removed, fA)
	}
	if cSum.Uncertain != "" {
		t.Fatalf("cSum.Uncertain = %q, want empty", cSum.Uncertain)
	}
	if !slices.Equal(cSum.Unapplied, []string{fB, fC}) {
		t.Fatalf("cSum.Unapplied = %v, want [%s, %s]", cSum.Unapplied, fB, fC)
	}

	// 4. syncDir failure after unlinking fB -> OutcomeUnknownError reporting Removed, Uncertain=fB, Unapplied=[fC]!
	uOpts := DefaultOptions()
	uOpts.Clock = clk
	uOpts.syncDir = func(string) error {
		return errors.New("sync dir failed after unlink")
	}
	uStore, _ := OpenTree(ctx, cancelTree, nil, object.SHA1, objs, nil, uOpts)
	uSum, uErr := uStore.Expire(ctx, DefaultExpireOptions())
	if !errors.Is(uErr, object.ErrOutcomeUnknown) {
		t.Fatalf("Expire syncDir err = %v, want object.ErrOutcomeUnknown", uErr)
	}
	if uSum.Uncertain != fB || !slices.Equal(uSum.Unapplied, []string{fC}) {
		t.Fatalf("uSum = %+v, want Uncertain=%q Unapplied=[%s]", uSum, fB, fC)
	}

	// 5. Damaged local commit-graph-chain under DamageFallback falls back to active
	// alternate split chain: Expire MUST still retain local .graph layers referenced
	// by that active alternate chain!
	altChainTree := newMemTree()
	altChainWriter, _ := OpenTree(ctx, altChainTree, nil, object.SHA1, objs, nil, DefaultOptions())
	wAltChain := DefaultWriteOptions()
	wAltChain.Split = commitgraph.SplitNoMerge
	altChainRes, err := altChainWriter.Write(ctx, wAltChain)
	if err != nil {
		t.Fatalf("altChainWriter.Write: %v", err)
	}
	altActiveLayer := LayerFilePath(altChainRes.Chain.Layers()[0].Checksum())

	damagedLocalTree := newMemTree()
	// Plant damaged local commit-graph-chain + local copy of altActiveLayer (mtime <= tBase) + unreferenced stale layer!
	_ = damagedLocalTree.PublishFile(ctx, ChainFilePath, []byte("corrupt-non-hex-chain\n"), filetree.WriteOptions{CreateParents: true})
	_ = damagedLocalTree.PublishFile(ctx, altActiveLayer, altChainRes.Chain.Layers()[0].Bytes(), filetree.WriteOptions{
		CreateParents: true,
		ModTime:       tBase.Add(-time.Hour),
	})
	staleUnref := SplitGraphsDir + "/graph-deadbeef.graph"
	_ = damagedLocalTree.PublishFile(ctx, staleUnref, []byte("stale"), filetree.WriteOptions{
		CreateParents: true,
		ModTime:       tBase.Add(-time.Hour),
	})

	fbOpts := DefaultOptions()
	fbOpts.Clock = clk
	fbStore, err := OpenTree(ctx, damagedLocalTree, []filetree.Reader{altChainTree}, object.SHA1, objs, nil, fbOpts)
	if err != nil {
		t.Fatalf("OpenTree(fbStore): %v", err)
	}
	fbExp, err := fbStore.Expire(ctx, DefaultExpireOptions())
	if err != nil {
		t.Fatalf("fbStore.Expire: %v", err)
	}
	if !slices.Equal(fbExp.Removed, []string{staleUnref}) {
		t.Fatalf("fbExp.Removed = %v, want [%s] (retaining %s)", fbExp.Removed, staleUnref, altActiveLayer)
	}
	if _, err := damagedLocalTree.Lstat(ctx, altActiveLayer); err != nil {
		t.Fatalf("expected active fallback alternate layer %s retained locally, got %v", altActiveLayer, err)
	}
}

func TestExpireInvariantsRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-expire-layers",
		"REQ-commit-graph-expire-layout",
		"REQ-commit-graph-expire-order",
		"REQ-commit-graph-expire-record",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objs := newTestMemObjectStore(object.SHA1)
		c1 := persistTestCommit(t, objs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"a.txt": "1"}})

		tCutoff := time.Unix(1_700_000_000, 0).UTC()
		clk := newFixedClock(tCutoff)
		tree := newMemTree()
		sOpts := DefaultOptions()
		sOpts.Clock = clk
		st, err := OpenTree(ctx, tree, nil, object.SHA1, objs, nil, sOpts)
		if err != nil {
			rt.Fatalf("OpenTree: %v", err)
		}

		// Write an initial split chain.
		wSplit := DefaultWriteOptions()
		wSplit.Split = commitgraph.SplitNoMerge
		wRes, err := st.Write(ctx, wSplit)
		if err != nil {
			rt.Fatalf("Write(split): %v", err)
		}
		activeLayer := LayerFilePath(wRes.Chain.Layers()[0].Checksum())
		_, _ = tree.SetModTime(ctx, activeLayer, tCutoff.Add(-10*time.Minute))

		singleOverrides := rapid.Bool().Draw(rt, "singleOverrides")
		if singleOverrides {
			if _, err := st.Write(ctx, DefaultWriteOptions()); err != nil {
				rt.Fatalf("Write(single): %v", err)
			}
		}

		numExtra := rapid.IntRange(0, 4).Draw(rt, "numExtra")
		var wantRemovedExtras, wantKeptExtras []string
		for i := range numExtra {
			name := SplitGraphsDir + "/graph-extra" + string(rune('a'+i)) + ".graph"
			deltaSec := rapid.IntRange(-60, 60).Draw(rt, "deltaSec")
			mt := tCutoff.Add(time.Duration(deltaSec) * time.Second)
			_ = tree.PublishFile(ctx, name, []byte("extra"), filetree.WriteOptions{
				CreateParents: true,
				ModTime:       mt,
			})
			if deltaSec <= 0 {
				wantRemovedExtras = append(wantRemovedExtras, name)
			} else {
				wantKeptExtras = append(wantKeptExtras, name)
			}
		}

		sum, err := st.Expire(ctx, ExpireOptions{ExpireBefore: tCutoff})
		if err != nil {
			rt.Fatalf("Expire: %v", err)
		}

		if singleOverrides {
			if len(sum.Removed) == 0 || sum.Removed[0] != ChainFilePath {
				rt.Fatalf("singleOverrides=true: Removed = %v, want %s first", sum.Removed, ChainFilePath)
			}
		} else {
			if slices.Contains(sum.Removed, activeLayer) || slices.Contains(sum.Removed, ChainFilePath) {
				rt.Fatalf("singleOverrides=false: active chain/layer removed: %v", sum.Removed)
			}
		}
		for _, r := range wantRemovedExtras {
			if !slices.Contains(sum.Removed, r) {
				rt.Fatalf("expected %s removed, got %v", r, sum.Removed)
			}
		}
		for _, k := range wantKeptExtras {
			if slices.Contains(sum.Removed, k) {
				rt.Fatalf("newer layer %s was removed: %v", k, sum.Removed)
			}
		}
		// Repository commit lookup remains intact after Expire!
		if got, err := st.Object(ctx, c1.ID()); err != nil || got.ID() != c1.ID() {
			rt.Fatalf("Object(c1) after Expire = (%v, %v)", got, err)
		}
	})
}
