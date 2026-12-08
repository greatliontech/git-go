package objcommitgraph

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestStoreDiscoveryPrecedenceAlternatesAndCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-precedence",
		"REQ-commit-graph-alternate-layers",
		"REQ-commit-graph-open-success",
		"REQ-commit-graph-endings",
		"REQ-commit-graph-absent",
		"REQ-commit-graph-membership",
	)

	ctx := context.Background()
	objs := newTestMemObjectStore(object.SHA1)
	c1 := persistTestCommit(t, objs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"a.txt": "1"}})
	c2 := persistTestCommit(t, objs, 2000, []object.Commit{c1}, testFixtureCommitOpts{files: map[string]string{"b.txt": "2"}})
	c3 := persistTestCommit(t, objs, 3000, []object.Commit{c2}, testFixtureCommitOpts{files: map[string]string{"c.txt": "3"}})
	c4 := persistTestCommit(t, objs, 4000, []object.Commit{c3}, testFixtureCommitOpts{files: map[string]string{"d.txt": "4"}})

	localTree := newMemTree()
	alt0Tree := newMemTree()
	alt1Tree := newMemTree()

	// Absent graph opens cleanly with CommitGraph(ctx) == nil and delegates reads to base.
	st, err := OpenTree(ctx, localTree, []filetree.Reader{alt0Tree, alt1Tree}, object.SHA1, objs, nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(absent): %v", err)
	}
	if _, ok := object.UnwrapAs[object.Checker](st); !ok {
		t.Fatal("expected UnwrapAs[object.Checker](st) == true")
	}
	if _, ok := object.UnwrapAs[object.Scanner](st); !ok {
		t.Fatal("expected UnwrapAs[object.Scanner](st) == true")
	}
	if g, err := st.CommitGraph(ctx); err != nil || g != nil {
		t.Fatalf("CommitGraph(absent) = (%v, %v), want (nil, nil)", g, err)
	}
	if gotObj, err := st.Object(ctx, c1.ID()); err != nil || gotObj.ID() != c1.ID() {
		t.Fatalf("Object(absent) = (%v, %v)", gotObj, err)
	}

	// Build single graphs for alt1 ({c1}) and alt0 ({c1, c2}); alt0 must win over alt1.
	w1 := commitgraph.DefaultWriteOptions()
	w1.Selection = commitgraph.SelectCommits
	w1.Commits = []object.ID{c1.ID()}
	bAlt1, err := commitgraph.Build(ctx, objs, nil, w1)
	if err != nil {
		t.Fatalf("Build(alt1): %v", err)
	}
	w2 := commitgraph.DefaultWriteOptions()
	w2.Selection = commitgraph.SelectCommits
	w2.Commits = []object.ID{c2.ID()}
	bAlt0, err := commitgraph.Build(ctx, objs, nil, w2)
	if err != nil {
		t.Fatalf("Build(alt0): %v", err)
	}
	_ = alt1Tree.PublishFile(ctx, SingleGraphPath, bAlt1.Bytes, filetree.WriteOptions{CreateParents: true})
	_ = alt0Tree.PublishFile(ctx, SingleGraphPath, bAlt0.Bytes, filetree.WriteOptions{CreateParents: true})
	if err := st.Refresh(ctx); err != nil {
		t.Fatalf("Refresh(alt0): %v", err)
	}

	gAlt, err := st.CommitGraph(ctx)
	if err != nil || gAlt == nil || gAlt.NumCommits() != 2 {
		t.Fatalf("expected alt0 2-commit graph, got (%v, %v)", gAlt, err)
	}
	// Commit c4 is absent from gAlt -> answered transparently from base.
	if gotC4, err := st.Object(ctx, c4.ID()); err != nil || gotC4.ID() != c4.ID() {
		t.Fatalf("Object(c4 absent from graph) = (%v, %v)", gotC4, err)
	}

	// Build a 3-layer split chain whose layer 0 lives only in alt1, layer 1 in alt0, and layer 2 + chain file in localTree!
	s0Opts := commitgraph.DefaultWriteOptions()
	s0Opts.Selection = commitgraph.SelectCommits
	s0Opts.Commits = []object.ID{c1.ID()}
	s0Opts.Split = commitgraph.SplitNoMerge
	s0, err := commitgraph.BuildSplit(ctx, objs, nil, s0Opts)
	if err != nil {
		t.Fatalf("BuildSplit(s0): %v", err)
	}
	s1Opts := commitgraph.DefaultWriteOptions()
	s1Opts.Selection = commitgraph.SelectCommits
	s1Opts.Commits = []object.ID{c2.ID()}
	s1Opts.Split = commitgraph.SplitNoMerge
	s1, err := commitgraph.BuildSplit(ctx, objs, []commitgraph.LayerInput{
		{File: s0.NewLayer, Local: false},
	}, s1Opts)
	if err != nil {
		t.Fatalf("BuildSplit(s1): %v", err)
	}
	s2Opts := commitgraph.DefaultWriteOptions()
	s2Opts.Selection = commitgraph.SelectCommits
	s2Opts.Commits = []object.ID{c3.ID()}
	s2Opts.Split = commitgraph.SplitNoMerge
	s2, err := commitgraph.BuildSplit(ctx, objs, []commitgraph.LayerInput{
		{File: s0.NewLayer, Local: false},
		{File: s1.NewLayer, Local: false},
	}, s2Opts)
	if err != nil {
		t.Fatalf("BuildSplit(s2): %v", err)
	}

	_ = alt1Tree.PublishFile(ctx, LayerFilePath(s0.NewLayer.Checksum()), s0.NewLayerBytes, filetree.WriteOptions{CreateParents: true})
	_ = alt0Tree.PublishFile(ctx, LayerFilePath(s1.NewLayer.Checksum()), s1.NewLayerBytes, filetree.WriteOptions{CreateParents: true})
	_ = localTree.PublishFile(ctx, LayerFilePath(s2.NewLayer.Checksum()), s2.NewLayerBytes, filetree.WriteOptions{CreateParents: true})
	_ = localTree.PublishFile(ctx, ChainFilePath, s2.ChainBytes, filetree.WriteOptions{CreateParents: true})
	st.InvalidateCache()

	gChain, err := st.CommitGraph(ctx)
	if err != nil || gChain == nil || gChain.NumCommits() != 3 {
		t.Fatalf("expected 3-commit cross-alternate chain, got (%v, %v)", gChain, err)
	}
	if sec, ok, err := st.CommitterTime(ctx, c3.ID()); err != nil || !ok || sec != 3000 {
		t.Fatalf("CommitterTime(c3) = (%d, %v, %v), want (3000, true, nil)", sec, ok, err)
	}

	// Publishing local info/commit-graph ({c1..c4}) takes precedence over local commit-graph-chain!
	bLocal4, err := commitgraph.Build(ctx, objs, nil, commitgraph.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Build(local4): %v", err)
	}
	_ = localTree.PublishFile(ctx, SingleGraphPath, bLocal4.Bytes, filetree.WriteOptions{CreateParents: true})
	st.InvalidateCache()
	gSingle, err := st.CommitGraph(ctx)
	if err != nil || gSingle == nil || gSingle.NumCommits() != 4 {
		t.Fatalf("expected local single 4-commit graph to win over chain, got (%v, %v)", gSingle, err)
	}

	// Close marks store closed; subsequent operations fail cleanly with ErrStorageFailure.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := st.Object(ctx, c1.ID()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Object after Close = %v, want ErrStorageFailure", err)
	}

	// Nil and zero-value Store.Format() return FormatUnset rather than fabricating SHA1.
	var nilStore *Store
	if got := nilStore.Format(); got != object.FormatUnset {
		t.Fatalf("(*Store)(nil).Format() = %v, want FormatUnset", got)
	}
	var zeroStore Store
	if got := zeroStore.Format(); got != object.FormatUnset {
		t.Fatalf("(&Store{}).Format() = %v, want FormatUnset", got)
	}
}

func TestStoreFormatMismatchDamageReadOnlyAndRetiredRead(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-format",
		"REQ-commit-graph-damage",
		"REQ-commit-graph-readonly",
		"REQ-commit-graph-retired-read",
	)

	ctx := context.Background()
	sha1Objs := newTestMemObjectStore(object.SHA1)
	c1 := persistTestCommit(t, sha1Objs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"f.txt": "1"}})
	c2 := persistTestCommit(t, sha1Objs, 2000, []object.Commit{c1}, testFixtureCommitOpts{files: map[string]string{"f.txt": "2"}})

	sha256Objs := newTestMemObjectStore(object.SHA256)
	_ = persistTestCommit(t, sha256Objs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"f.txt": "1"}})
	b256, err := commitgraph.Build(ctx, sha256Objs, nil, commitgraph.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Build(SHA256): %v", err)
	}

	// 1. REQ-commit-graph-format & REQ-commit-graph-readonly:
	// Wrong-format file on directory discovery is treated as damage (fallback or *object.CorruptError),
	// NEVER *object.FormatMismatchError, and never mutates any file or stale .lock!
	rawTree := newMemTree()
	_ = rawTree.PublishFile(ctx, SingleGraphPath, b256.Bytes, filetree.WriteOptions{CreateParents: true})
	_ = rawTree.PublishFile(ctx, SingleGraphLockPath, []byte("stale"), filetree.WriteOptions{CreateParents: true})
	_ = rawTree.PublishFile(ctx, ChainFileLockPath, []byte("stale"), filetree.WriteOptions{CreateParents: true})

	spyTree := newFaultTree(rawTree)
	spyTree.forbidMutate = true

	stFallback, err := OpenTree(ctx, spyTree, nil, object.SHA1, sha1Objs, nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(DamageFallback on wrong-format file) failed: %v", err)
	}
	gotObj, err := stFallback.Object(ctx, c2.ID())
	if err != nil || gotObj.ID() != c2.ID() {
		t.Fatalf("Object fallback on wrong-format file = (%v, %v)", gotObj, err)
	}
	if _, _, ok, err := stFallback.CommitGeneration(ctx, c2.ID()); err != nil || ok {
		t.Fatalf("CommitGeneration fallback = (%v, %v), want (false, nil)", ok, err)
	}
	if may, err := stFallback.MayContainChangedPath(ctx, c2.ID(), "f.txt"); err != nil || !may {
		t.Fatalf("MayContainChangedPath fallback = (%v, %v), want (true, nil)", may, err)
	}
	repFmt, err := stFallback.Verify(ctx, commitgraph.DefaultVerifyOptions())
	if err != nil || repFmt.Clean() || !slices.ContainsFunc(repFmt.Findings, func(f commitgraph.Finding) bool {
		return f.Kind == commitgraph.FindingFormatMismatch
	}) {
		t.Fatalf("Verify(wrong-format file) = (%+v, %v), want FindingFormatMismatch", repFmt, err)
	}
	if spyTree.mutationCount() != 0 {
		t.Fatalf("read/verify mutated tree %d times, want 0", spyTree.mutationCount())
	}

	strictOpts := DefaultOptions()
	strictOpts.Damage = commitgraph.DamageError
	_, strictErr := OpenTree(ctx, spyTree, nil, object.SHA1, sha1Objs, nil, strictOpts)
	if errors.Is(strictErr, object.ErrFormatMismatch) {
		t.Fatalf("directory discovery returned ErrFormatMismatch (%v), forbidden by REQ-commit-graph-format", strictErr)
	}
	var ce *object.CorruptError
	if !errors.As(strictErr, &ce) || ce.Location != SingleGraphPath {
		t.Fatalf("OpenTree(DamageError on wrong-format file) = %v, want *object.CorruptError at %q", strictErr, SingleGraphPath)
	}

	// 2. REQ-commit-graph-retired-read:
	// Reader caches a 2-layer split chain; when a layer disappears (simulating expiry),
	// Store must NOT serve an incomplete 1-layer chain — it falls back to base or rediscovers!
	retireTree := newMemTree()
	retireStore, err := OpenTree(ctx, retireTree, nil, object.SHA1, sha1Objs, nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(retireStore): %v", err)
	}
	wBase := DefaultWriteOptions()
	wBase.Selection = commitgraph.SelectCommits
	wBase.Commits = []object.ID{c1.ID()}
	wBase.Split = commitgraph.SplitNoMerge
	res0, err := retireStore.Write(ctx, wBase)
	if err != nil {
		t.Fatalf("Write(layer0): %v", err)
	}
	wTip := DefaultWriteOptions()
	wTip.Split = commitgraph.SplitNoMerge
	res1, err := retireStore.Write(ctx, wTip)
	if err != nil || res1.Chain.NumLayers() != 2 {
		t.Fatalf("Write(layer1): (%+v, %v)", res1, err)
	}

	// Prime snapshot cache.
	if lvl, _, ok, err := retireStore.CommitGeneration(ctx, c2.ID()); err != nil || !ok || lvl != 2 {
		t.Fatalf("CommitGeneration(c2) before retire = (%d, %v, %v), want (2, true, nil)", lvl, ok, err)
	}

	// Remove base layer file while leaving commit-graph-chain pointing to both layers!
	// Already-loaded complete snapshot remains usable until refreshed; on Refresh/InvalidateCache
	// (or fresh discovery) Store MUST NOT serve an incomplete 1-layer chain and falls back to base.
	baseLayerPath := LayerFilePath(res0.Chain.Layers()[0].Checksum())
	if err := retireTree.Remove(ctx, baseLayerPath); err != nil {
		t.Fatalf("Remove(%s): %v", baseLayerPath, err)
	}
	if gBeforeRefresh, err := retireStore.CommitGraph(ctx); err != nil || gBeforeRefresh == nil || gBeforeRefresh.NumCommits() != 2 {
		t.Fatalf("CommitGraph before refresh = (%v, %v), want cached complete 2-commit chain", gBeforeRefresh, err)
	}
	if err := retireStore.Refresh(ctx); err != nil {
		t.Fatalf("Refresh after losing required base layer: %v", err)
	}
	if gAfterLoss, err := retireStore.CommitGraph(ctx); err != nil || gAfterLoss != nil {
		t.Fatalf("CommitGraph after losing required base layer + Refresh = (%v, %v), want (nil, nil)", gAfterLoss, err)
	}
	// Commit reads still succeed cleanly from authoritative base!
	gotC2, err := retireStore.Object(ctx, c2.ID())
	if err != nil || gotC2.ID() != c2.ID() {
		t.Fatalf("Object(c2) after layer loss = (%v, %v)", gotC2, err)
	}
}

func TestStoreShallowReadGraftsReplaceAndVerify(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-shallow-read",
		"REQ-commit-graph-grafts",
		"REQ-commit-graph-verify",
		"REQ-commit-graph-verify-shallow",
		"REQ-commit-graph-verify-success",
		"REQ-commit-graph-truthful",
	)

	ctx := context.Background()
	objs := newTestMemObjectStore(object.SHA1)
	c1 := persistTestCommit(t, objs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"a.txt": "1"}})
	c2 := persistTestCommit(t, objs, 2000, []object.Commit{c1}, testFixtureCommitOpts{files: map[string]string{"a.txt": "2"}})
	c3 := persistTestCommit(t, objs, 3000, []object.Commit{c2}, testFixtureCommitOpts{files: map[string]string{"a.txt": "3"}})
	cAlt := persistTestCommit(t, objs, 1500, nil, testFixtureCommitOpts{files: map[string]string{"alt.txt": "alt"}})

	tree := newMemTree()
	// Write a valid graph first while unshallow.
	writerStore, err := OpenTree(ctx, tree, nil, object.SHA1, objs, nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}
	wOpts := DefaultWriteOptions()
	wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	if _, err := writerStore.Write(ctx, wOpts); err != nil {
		t.Fatalf("Write: %v", err)
	}

	if _, ok := object.UnwrapAs[shallow.Source](writerStore); ok {
		t.Fatal("non-shallow Store must not advertise shallow.Source")
	}

	// 1. REQ-commit-graph-shallow-read: open with nonempty shallow boundary at c2!
	shallowSrc := shallow.StaticSource(c2.ID())
	shallowStore, err := OpenTree(ctx, tree, nil, object.SHA1, objs, shallowSrc, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(shallow): %v", err)
	}
	// Graph remains active for reads under shallow boundary!
	if g, err := shallowStore.CommitGraph(ctx); err != nil || g == nil {
		t.Fatalf("expected graph active under shallow read, got (%v, %v)", g, err)
	}
	// Store conditionally exposes passive shallow.Source via CapabilityInterceptor:
	// revision.Collect discovers the shallow boundary without needing WithSource,
	// while Object(c2).Parents(ctx) still serves stored [c1]!
	if ss, ok := object.UnwrapAs[shallow.Source](shallowStore); !ok {
		t.Fatal("shallowStore with shallowSrc must advertise shallow.Source")
	} else if sb, err := ss.ShallowBoundary(ctx); err != nil || !slices.Equal(sb, []object.ID{c2.ID()}) {
		t.Fatalf("shallowStore ShallowBoundary = (%v, %v), want [%s]", sb, err, c2.ID())
	}
	c2PassiveObj, err := shallowStore.Object(ctx, c2.ID())
	if err != nil {
		t.Fatalf("shallowStore.Object(c2): %v", err)
	}
	if passiveParents, err := c2PassiveObj.(object.Commit).Parents(ctx); err != nil || len(passiveParents) != 1 || passiveParents[0].ID() != c1.ID() {
		t.Fatalf("passive shallowStore.Object(c2).Parents = (%v, %v), want [%s]", passiveParents, err, c1.ID())
	}
	directStartC3, err := revision.LazyCommit(c3.ID(), shallowStore)
	if err != nil {
		t.Fatalf("LazyCommit(shallowStore): %v", err)
	}
	directEntries, directReport, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{directStartC3},
	})
	if err != nil || !directReport.Shallow || len(directEntries) != 2 || directEntries[0].Commit.ID() != c3.ID() || directEntries[1].Commit.ID() != c2.ID() {
		t.Fatalf("direct Collect(shallowStore) = (%v, %+v, %v), want [c3, c2] Shallow=true", directEntries, directReport, err)
	}

	// Unheld boundary parent (c1 absent from shallow object store) must remain usable even under DamageError!
	partialObjs := newTestMemObjectStore(object.SHA1)
	copyObjectClosureWithoutID(t, ctx, objs, partialObjs, c3.ID(), c1.ID())
	strictShallowOpts := DefaultOptions()
	strictShallowOpts.Damage = commitgraph.DamageError
	strictShallowStore, err := OpenTree(ctx, tree, nil, object.SHA1, partialObjs, shallowSrc, strictShallowOpts)
	if err != nil {
		t.Fatalf("OpenTree(strictShallowStore): %v", err)
	}
	if _, err := strictShallowStore.Object(ctx, c2.ID()); err != nil {
		t.Fatalf("strictShallowStore.Object(c2) with unheld boundary parent failed: %v", err)
	}
	if _, _, ok, err := strictShallowStore.CommitGeneration(ctx, c3.ID()); err != nil || ok {
		t.Fatalf("strictShallowStore.CommitGeneration(c3) = (%v, %v), want (false, nil)", ok, err)
	}
	if may, err := strictShallowStore.MayContainChangedPath(ctx, c2.ID(), "nonexistent.txt"); err != nil || !may {
		t.Fatalf("strictShallowStore.MayContainChangedPath(boundary c2) = (%v, %v), want (true, nil)", may, err)
	}
	if may, err := strictShallowStore.MayContainChangedPath(ctx, c3.ID(), "nonexistent.txt"); err != nil || may {
		t.Fatalf("strictShallowStore.MayContainChangedPath(non-boundary c3) = (%v, %v), want (false, nil)", may, err)
	}

	// 2. REQ-commit-graph-grafts: grafts and replace overlays apply above Store,
	// while Store.Write records commits' own parents rather than grafted parents!
	graftedReader := shallow.WithParentOverrides(shallowStore, map[object.ID][]object.ID{
		c3.ID(): {cAlt.ID()},
	})
	gStart, _ := revision.LazyCommit(c3.ID(), graftedReader)
	gEntries, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{gStart},
	})
	if err != nil {
		t.Fatalf("Collect(grafts): %v", err)
	}
	if len(gEntries) != 2 || gEntries[0].Commit.ID() != c3.ID() || gEntries[1].Commit.ID() != cAlt.ID() {
		t.Fatalf("grafted walk = %v, want [c3, cAlt]", gEntries)
	}

	// Replace c2 -> cAlt above unshallow writerStore: c2 keeps its identity (c2.ID()),
	// serves cAlt's root tree and empty parents, and never traverses c1!
	repMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: c2.ID(),
		TargetID:   cAlt.ID(),
	})
	if err != nil {
		t.Fatalf("replace.NewMap: %v", err)
	}
	repReader := replace.MustNewReader(writerStore, repMap)
	rStart, _ := revision.LazyCommit(c3.ID(), repReader)
	rEntries, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{rStart},
	})
	if err != nil {
		t.Fatalf("Collect(replace): %v", err)
	}
	if len(rEntries) != 2 || rEntries[0].Commit.ID() != c3.ID() || rEntries[1].Commit.ID() != c2.ID() {
		t.Fatalf("replaced walk = %v, want [c3, c2(replaced->cAlt)] without c1", rEntries)
	}
	repTree, err := rEntries[1].Commit.Tree(ctx)
	altTree, _ := cAlt.Tree(ctx)
	if err != nil || repTree.ID() != altTree.ID() {
		t.Fatalf("replaced c2 tree = (%v, %v), want %s", repTree, err, altTree.ID())
	}

	// Writing when base is decorated with grafts records commits' own parents (c3 -> c2 -> c1)!
	graftedTree := newMemTree()
	graftedStore, err := OpenTree(ctx, graftedTree, nil, object.SHA1, shallow.WithParentOverrides(objs, map[object.ID][]object.ID{
		c3.ID(): {cAlt.ID()},
	}), nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(graftedStore): %v", err)
	}
	wOwn := DefaultWriteOptions()
	wOwn.Selection = commitgraph.SelectCommits
	wOwn.Commits = []object.ID{c3.ID()}
	wRes, err := graftedStore.Write(ctx, wOwn)
	if err != nil {
		t.Fatalf("Write(graftedStore): %v", err)
	}
	pos3, ok := wRes.File.Lookup(c3.ID())
	if !ok {
		t.Fatal("c3 missing from written graph")
	}
	d3, err := wRes.File.CommitDataAt(pos3)
	if err != nil || !slices.Equal(d3.ParentIDs, []object.ID{c2.ID()}) {
		t.Fatalf("written c3 ParentIDs = %v (err=%v), want own parent [%s]", d3.ParentIDs, err, c2.ID())
	}

	// 3. Store.Verify on absent, clean, shallow chain, and corrupt chain.
	emptyStore, _ := OpenTree(ctx, newMemTree(), nil, object.SHA1, objs, nil, DefaultOptions())
	vAbsent, err := emptyStore.Verify(ctx, commitgraph.DefaultVerifyOptions())
	if err != nil || !vAbsent.Absent || !vAbsent.Clean() {
		t.Fatalf("Verify(absent) = (%+v, %v)", vAbsent, err)
	}
	vClean, err := writerStore.Verify(ctx, commitgraph.DefaultVerifyOptions())
	if err != nil || vClean.Absent || !vClean.Clean() {
		t.Fatalf("Verify(clean) = (%+v, %v)", vClean, err)
	}

	// Corrupt single file payload -> Verify returns truthful checksum finding without error.
	rawBytes, _ := tree.ReadFile(ctx, SingleGraphPath)
	corruptBytes := bytes.Clone(rawBytes)
	corruptBytes[len(corruptBytes)-1] ^= 0xff
	_ = tree.PublishFile(ctx, SingleGraphPath, corruptBytes, filetree.WriteOptions{CreateParents: true})
	vCorrupt, err := writerStore.Verify(ctx, commitgraph.DefaultVerifyOptions())
	if err != nil || vCorrupt.Clean() {
		t.Fatalf("Verify(corrupt) = (%+v, %v), want findings", vCorrupt, err)
	}

	// VerifyAgainstObjects(ctx, st, st, ...) MUST unwrap st to its underlying authoritative
	// reader rather than verifying st against itself or poisoning provenance!
	selfVerifyTree := newMemTree()
	// Build a trailer-valid graph on an alternate object store where c1 has a DIFFERENT tree,
	// then open st with TrustNativeChecksum over objs!
	otherObjs := newTestMemObjectStore(object.SHA1)
	_ = persistTestCommit(t, otherObjs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"a.txt": "different"}})
	mismatchGraph, err := commitgraph.Build(ctx, otherObjs, nil, commitgraph.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Build(otherObjs): %v", err)
	}
	// Rewrite OIDL[0] to c1.ID() with recomputed trailer so st(TrustNativeChecksum) would serve mismatchGraph's tree if asked!
	forgedSelfBytes := bytes.Clone(mismatchGraph.Bytes)
	for _, sp := range mismatchGraph.File.Chunks() {
		if sp.ID == commitgraph.ChunkOIDLookup {
			copy(forgedSelfBytes[sp.Offset:sp.Offset+20], c1.ID().RawBytes())
		}
		if sp.ID == commitgraph.ChunkOIDFanout {
			first := int(c1.ID().RawBytes()[0])
			for b := range 256 {
				var v byte
				if b >= first {
					v = 1
				}
				forgedSelfBytes[int(sp.Offset)+b*4] = 0
				forgedSelfBytes[int(sp.Offset)+b*4+1] = 0
				forgedSelfBytes[int(sp.Offset)+b*4+2] = 0
				forgedSelfBytes[int(sp.Offset)+b*4+3] = v
			}
		}
	}
	h, _ := object.NewRawHasher(object.SHA1)
	_, _ = h.Write(forgedSelfBytes[:len(forgedSelfBytes)-20])
	sum, _ := h.SumID()
	copy(forgedSelfBytes[len(forgedSelfBytes)-20:], sum.RawBytes())
	_ = selfVerifyTree.PublishFile(ctx, SingleGraphPath, forgedSelfBytes, filetree.WriteOptions{CreateParents: true})

	trustNative := DefaultOptions()
	trustNative.Trust = commitgraph.TrustNativeChecksum
	selfSt, err := OpenTree(ctx, selfVerifyTree, nil, object.SHA1, objs, nil, trustNative)
	if err != nil {
		t.Fatalf("OpenTree(selfSt): %v", err)
	}
	selfRep, err := commitgraph.VerifyAgainstObjects(ctx, selfSt, selfSt, commitgraph.DefaultVerifyOptions())
	if err != nil || selfRep.Clean() || !slices.ContainsFunc(selfRep.Findings, func(f commitgraph.Finding) bool {
		return f.Kind == commitgraph.FindingTreeMismatch
	}) {
		t.Fatalf("VerifyAgainstObjects(selfSt, selfSt) = (%+v, %v), want FindingTreeMismatch", selfRep, err)
	}

	// Store opened with shallowSrc == nil and shallow-decorated base uses unified activeShallowBoundary
	// across CommitGeneration, MayContainChangedPath, and Write!
	baseShTree := newMemTree()
	_ = baseShTree.PublishFile(ctx, SingleGraphPath, rawBytes, filetree.WriteOptions{CreateParents: true})
	baseShStore, err := OpenTree(ctx, baseShTree, nil, object.SHA1, shallow.WithBoundaries(objs, []object.ID{c2.ID()}), nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(baseShStore): %v", err)
	}
	if _, _, ok, err := baseShStore.CommitGeneration(ctx, c3.ID()); err != nil || ok {
		t.Fatalf("baseShStore.CommitGeneration = (%v, %v), want (false, nil)", ok, err)
	}
	if may, err := baseShStore.MayContainChangedPath(ctx, c2.ID(), "nonexistent.txt"); err != nil || !may {
		t.Fatalf("baseShStore.MayContainChangedPath(boundary c2) = (%v, %v), want (true, nil)", may, err)
	}
	if shWRes, err := baseShStore.Write(ctx, DefaultWriteOptions()); err != nil || !shWRes.NoOp || !shWRes.ShallowNoOp {
		t.Fatalf("baseShStore.Write = (%+v, %v), want ShallowNoOp", shWRes, err)
	}

	// Store over active WithBoundaries, WithParentOverrides, and replace.Reader on base
	// works under BOTH TrustVerified+DamageError and TrustNativeChecksum!
	for _, stOpts := range []Options{
		{Trust: commitgraph.TrustVerified, Damage: commitgraph.DamageError},
		{Trust: commitgraph.TrustNativeChecksum, Damage: commitgraph.DamageError},
	} {
		shBaseSt, err := OpenTree(ctx, baseShTree, nil, object.SHA1, shallow.WithBoundaries(objs, []object.ID{c2.ID()}), nil, stOpts)
		if err != nil {
			t.Fatalf("OpenTree(shBaseSt, %+v): %v", stOpts, err)
		}
		c2Sh, err := shBaseSt.Object(ctx, c2.ID())
		if err != nil {
			t.Fatalf("shBaseSt.Object(c2, %+v): %v", stOpts, err)
		}
		if ps, err := c2Sh.(object.Commit).Parents(ctx); err != nil || len(ps) != 0 {
			t.Fatalf("shBaseSt(c2).Parents(%+v) = (%v, %v), want empty", stOpts, ps, err)
		}

		ovBaseSt, err := OpenTree(ctx, baseShTree, nil, object.SHA1, shallow.WithParentOverrides(objs, map[object.ID][]object.ID{c2.ID(): {cAlt.ID()}}), nil, stOpts)
		if err != nil {
			t.Fatalf("OpenTree(ovBaseSt, %+v): %v", stOpts, err)
		}
		c2Ov, err := ovBaseSt.Object(ctx, c2.ID())
		if err != nil {
			t.Fatalf("ovBaseSt.Object(c2, %+v): %v", stOpts, err)
		}
		if ps, err := c2Ov.(object.Commit).Parents(ctx); err != nil || len(ps) != 1 || ps[0].ID() != cAlt.ID() {
			t.Fatalf("ovBaseSt(c2).Parents(%+v) = (%v, %v), want [%s]", stOpts, ps, err, cAlt.ID())
		}

		// Stacked WithParentOverrides(WithBoundaries) on Store.base preserves decorator depth for IsAncestor & Collect!
		stackedSt, err := OpenTree(
			ctx,
			baseShTree,
			nil,
			object.SHA1,
			shallow.WithParentOverrides(
				shallow.WithBoundaries(objs, []object.ID{c2.ID()}),
				map[object.ID][]object.ID{c2.ID(): {cAlt.ID()}},
			),
			nil,
			stOpts,
		)
		if err != nil {
			t.Fatalf("OpenTree(stackedSt, %+v): %v", stOpts, err)
		}
		c2Stacked, _ := stackedSt.Object(ctx, c2.ID())
		cAltStacked, _ := stackedSt.Object(ctx, cAlt.ID())
		if ancSt, err := revision.IsAncestor(ctx, cAltStacked.(object.Commit), c2Stacked.(object.Commit)); err != nil || !ancSt.IsAncestor {
			t.Fatalf("IsAncestor(cAlt, c2) on stackedSt(%+v) = (%+v, %v), want true", stOpts, ancSt, err)
		}
		if stWalk, _, err := revision.Collect(ctx, revision.WalkDefinition{Starts: []object.Commit{c2Stacked.(object.Commit)}}); err != nil || len(stWalk) != 2 || stWalk[0].Commit.ID() != c2.ID() || stWalk[1].Commit.ID() != cAlt.ID() {
			t.Fatalf("Collect(c2) on stackedSt(%+v) = (%v, %v), want [c2, cAlt]", stOpts, stWalk, err)
		}

		repBaseSt, err := OpenTree(ctx, baseShTree, nil, object.SHA1, replace.MustNewReader(objs, repMap), nil, stOpts)
		if err != nil {
			t.Fatalf("OpenTree(repBaseSt, %+v): %v", stOpts, err)
		}
		c2Rep, err := repBaseSt.Object(ctx, c2.ID())
		if err != nil {
			t.Fatalf("repBaseSt.Object(c2, %+v): %v", stOpts, err)
		}
		gotRepTree, err := c2Rep.(object.Commit).Tree(ctx)
		if err != nil || gotRepTree.ID() != altTree.ID() {
			t.Fatalf("repBaseSt(c2).Tree(%+v) = (%v, %v), want %s", stOpts, gotRepTree, err, altTree.ID())
		}
		if _, ok, err := repBaseSt.CommitterTime(ctx, c2.ID()); err != nil || ok {
			t.Fatalf("repBaseSt.CommitterTime(%+v) = (%v, %v), want (false, nil)", stOpts, ok, err)
		}
	}
}

func TestStoreDiscoveryRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-precedence",
		"REQ-commit-graph-alternate-layers",
		"REQ-commit-graph-retired-read",
		"REQ-commit-graph-damage",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objs := newTestMemObjectStore(object.SHA1)
		numCommits := rapid.IntRange(2, 5).Draw(rt, "numCommits")
		commits := make([]object.Commit, numCommits)
		for i := range numCommits {
			var parents []object.Commit
			if i > 0 {
				parents = []object.Commit{commits[i-1]}
			}
			commits[i] = persistTestCommit(t, objs, int64(1000*(i+1)), parents, testFixtureCommitOpts{
				files: map[string]string{"p.txt": string(rune('a' + i))},
			})
		}

		localTree := newMemTree()
		altTree := newMemTree()

		// Build a 2-layer split chain where layer 0 is placed in altTree or localTree.
		s0Opts := commitgraph.DefaultWriteOptions()
		s0Opts.Selection = commitgraph.SelectCommits
		s0Opts.Commits = []object.ID{commits[0].ID()}
		s0Opts.Split = commitgraph.SplitNoMerge
		s0, err := commitgraph.BuildSplit(ctx, objs, nil, s0Opts)
		if err != nil {
			rt.Fatalf("BuildSplit(s0): %v", err)
		}
		s1Opts := commitgraph.DefaultWriteOptions()
		s1Opts.Selection = commitgraph.SelectCommits
		s1Opts.Commits = []object.ID{commits[len(commits)-1].ID()}
		s1Opts.Split = commitgraph.SplitNoMerge
		s1, err := commitgraph.BuildSplit(ctx, objs, []commitgraph.LayerInput{
			{File: s0.NewLayer, Local: false},
		}, s1Opts)
		if err != nil {
			rt.Fatalf("BuildSplit(s1): %v", err)
		}

		baseInAlt := rapid.Bool().Draw(rt, "baseInAlt")
		corruptLocalSingle := rapid.Bool().Draw(rt, "corruptLocalSingle")
		retireTipAfterOpen := rapid.Bool().Draw(rt, "retireTipAfterOpen")

		if baseInAlt {
			_ = altTree.PublishFile(ctx, LayerFilePath(s0.NewLayer.Checksum()), s0.NewLayerBytes, filetree.WriteOptions{CreateParents: true})
		} else {
			_ = localTree.PublishFile(ctx, LayerFilePath(s0.NewLayer.Checksum()), s0.NewLayerBytes, filetree.WriteOptions{CreateParents: true})
		}
		_ = localTree.PublishFile(ctx, LayerFilePath(s1.NewLayer.Checksum()), s1.NewLayerBytes, filetree.WriteOptions{CreateParents: true})
		_ = localTree.PublishFile(ctx, ChainFilePath, s1.ChainBytes, filetree.WriteOptions{CreateParents: true})

		if corruptLocalSingle {
			_ = localTree.PublishFile(ctx, SingleGraphPath, []byte("not-a-valid-cgph"), filetree.WriteOptions{CreateParents: true})
		}

		st, err := OpenTree(ctx, localTree, []filetree.Reader{altTree}, object.SHA1, objs, nil, DefaultOptions())
		if err != nil {
			rt.Fatalf("OpenTree: %v", err)
		}

		// Prime reads across all commits.
		for _, c := range commits {
			got, err := st.Object(ctx, c.ID())
			if err != nil || got.ID() != c.ID() {
				rt.Fatalf("Object(%s): (%v, %v)", c.ID(), got, err)
			}
		}

		if retireTipAfterOpen {
			_ = localTree.Remove(ctx, LayerFilePath(s1.NewLayer.Checksum()))
		}

		// Walk from tip commit via st MUST match walk via raw objs regardless of retirement or corrupt single file!
		tipGraph, _ := revision.LazyCommit(commits[len(commits)-1].ID(), st)
		tipAuth, _ := revision.LazyCommit(commits[len(commits)-1].ID(), objs)
		gotWalk, _, err := revision.Collect(ctx, revision.WalkDefinition{Starts: []object.Commit{tipGraph}})
		if err != nil {
			rt.Fatalf("Collect(st): %v", err)
		}
		wantWalk, _, err := revision.Collect(ctx, revision.WalkDefinition{Starts: []object.Commit{tipAuth}})
		if err != nil {
			rt.Fatalf("Collect(objs): %v", err)
		}
		if len(gotWalk) != len(wantWalk) {
			rt.Fatalf("walk len = %d, want %d", len(gotWalk), len(wantWalk))
		}
		for i := range wantWalk {
			if gotWalk[i].Commit.ID() != wantWalk[i].Commit.ID() {
				rt.Fatalf("walk[%d] = %s, want %s", i, gotWalk[i].Commit.ID(), wantWalk[i].Commit.ID())
			}
		}
	})
}

type countingCGTree struct {
	filetree.Tree
	lstats     atomic.Int64
	reads      atomic.Int64
	onReadFile func(path string)
}

func (c *countingCGTree) Lstat(ctx context.Context, path string) (filetree.EntryInfo, error) {
	c.lstats.Add(1)
	return c.Tree.Lstat(ctx, path)
}

func (c *countingCGTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	c.reads.Add(1)
	if c.onReadFile != nil {
		c.onReadFile(path)
	}
	return c.Tree.ReadFile(ctx, path)
}

func TestStoreWaitFreeCacheZeroLstatAndConcurrentRefresh(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newTestMemObjectStore(object.SHA1)
	c1 := persistTestCommit(t, objs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"a.txt": "1"}})
	c2 := persistTestCommit(t, objs, 2000, []object.Commit{c1}, testFixtureCommitOpts{files: map[string]string{"b.txt": "2"}})

	rawTree := newMemTree()
	spy := &countingCGTree{Tree: rawTree}
	st, err := OpenTree(ctx, spy, nil, object.SHA1, objs, nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}

	// 1. Cached absent graph: repeated queries issue 0 Lstat and 0 ReadFile calls.
	spy.lstats.Store(0)
	spy.reads.Store(0)
	for range 20 {
		if g, err := st.CommitGraph(ctx); err != nil || g != nil {
			t.Fatalf("CommitGraph(absent) = (%v, %v)", g, err)
		}
		if _, _, ok, err := st.CommitGeneration(ctx, c2.ID()); err != nil || ok {
			t.Fatalf("CommitGeneration(absent) = (%v, %v)", ok, err)
		}
	}
	if spy.lstats.Load() != 0 || spy.reads.Load() != 0 {
		t.Fatalf("cached absent reads issued lstats=%d reads=%d, want 0/0", spy.lstats.Load(), spy.reads.Load())
	}

	// 2. Write invalidates automatically; subsequent reads prime once and then execute 0 Lstat/ReadFile calls.
	wOpts := DefaultWriteOptions()
	wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	if _, err := st.Write(ctx, wOpts); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if g, err := st.CommitGraph(ctx); err != nil || g == nil || g.NumCommits() != 2 {
		t.Fatalf("CommitGraph(after Write) = (%v, %v), want 2 commits", g, err)
	}
	spy.lstats.Store(0)
	spy.reads.Store(0)
	for range 20 {
		if g, err := st.CommitGraph(ctx); err != nil || g == nil {
			t.Fatalf("cached CommitGraph = (%v, %v)", g, err)
		}
		if lvl, _, ok, err := st.CommitGeneration(ctx, c2.ID()); err != nil || !ok || lvl != 2 {
			t.Fatalf("cached CommitGeneration = (%d, %v, %v)", lvl, ok, err)
		}
		if sec, ok, err := st.CommitterTime(ctx, c2.ID()); err != nil || !ok || sec != 2000 {
			t.Fatalf("cached CommitterTime = (%d, %v, %v)", sec, ok, err)
		}
		if may, err := st.MayContainChangedPath(ctx, c2.ID(), "untouched.txt"); err != nil || may {
			t.Fatalf("cached MayContainChangedPath = (%v, %v)", may, err)
		}
	}
	if spy.lstats.Load() != 0 || spy.reads.Load() != 0 {
		t.Fatalf("cached populated reads issued lstats=%d reads=%d, want 0/0", spy.lstats.Load(), spy.reads.Load())
	}

	// 3. Refresh surfaces DamageError on corrupt graph without caching the error, and recovers once repaired.
	strictOpts := DefaultOptions()
	strictOpts.Damage = commitgraph.DamageError
	strictSt, err := OpenTree(ctx, rawTree, nil, object.SHA1, objs, nil, strictOpts)
	if err != nil {
		t.Fatalf("OpenTree(strict): %v", err)
	}
	validBytes, err := rawTree.ReadFile(ctx, SingleGraphPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = rawTree.PublishFile(ctx, SingleGraphPath, []byte("corrupt-cg"), filetree.WriteOptions{CreateParents: true})
	if err := strictSt.Refresh(ctx); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("Refresh(corrupt, DamageError) = %v, want ErrCorrupt", err)
	}
	_ = rawTree.PublishFile(ctx, SingleGraphPath, validBytes, filetree.WriteOptions{CreateParents: true})
	if g, err := strictSt.CommitGraph(ctx); err != nil || g == nil || g.NumCommits() != 2 {
		t.Fatalf("CommitGraph after repairing corrupt file = (%v, %v), want 2 commits", g, err)
	}

	// 4. Nil, canceled, and closed Refresh guards.
	var nilSt *Store
	nilSt.InvalidateCache()
	if err := nilSt.Refresh(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("(*Store)(nil).Refresh = %v, want ErrCapabilityUnavailable", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := st.Refresh(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Refresh(canceled) = %v, want context.Canceled", err)
	}

	// 5. Concurrent reads + Refresh + InvalidateCache under -race.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 30 {
				_, _ = st.CommitGraph(ctx)
				_, _, _, _ = st.CommitGeneration(ctx, c2.ID())
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 15 {
			st.InvalidateCache()
			_ = st.Refresh(ctx)
		}
	}()
	wg.Wait()

	// 6. Deterministic invalidation-during-load guard: if InvalidateCache fires while
	// CommitGraph is discovering from storage, the in-flight load must NOT store its stale snapshot.
	st.InvalidateCache()
	var triggered atomic.Bool
	spy.onReadFile = func(path string) {
		if path == SingleGraphPath && triggered.CompareAndSwap(false, true) {
			st.InvalidateCache()
		}
	}
	if g, err := st.CommitGraph(ctx); err != nil || g == nil {
		t.Fatalf("CommitGraph during concurrent invalidation = (%v, %v), want non-nil graph", g, err)
	}
	spy.onReadFile = nil
	spy.reads.Store(0)
	if g, err := st.CommitGraph(ctx); err != nil || g == nil {
		t.Fatalf("CommitGraph after concurrent invalidation = (%v, %v), want non-nil graph", g, err)
	}
	if spy.reads.Load() == 0 {
		t.Fatal("in-flight CommitGraph load erroneously cached a snapshot across concurrent InvalidateCache")
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := st.Refresh(ctx); !errors.Is(err, object.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("Refresh(closed) = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
}

func TestCommitGraphConfinementClosedErrReadOnlyUnlinkAndTeardown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newTestMemObjectStore(object.SHA1)
	c1 := persistTestCommit(t, objs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"a.txt": "1"}})
	c2 := persistTestCommit(t, objs, 2000, []object.Commit{c1}, testFixtureCommitOpts{files: map[string]string{"a.txt": "2"}})

	// 1. OpenTree(osTree) honors osTree.Close() on Write and Expire (no host-path bypass).
	confDir := filepath.Join(t.TempDir(), "conf-objects")
	osTree, err := filetree.OpenOS(confDir, filetree.OSOptions{CreateRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	confSt, err := OpenTree(ctx, osTree, nil, object.SHA1, objs, nil, DefaultOptions())
	if err != nil {
		_ = osTree.Close()
		t.Fatal(err)
	}
	if err := osTree.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := confSt.Write(ctx, DefaultWriteOptions()); !errors.Is(err, object.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("Write after osTree.Close() = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if _, err := confSt.Expire(ctx, DefaultExpireOptions()); !errors.Is(err, object.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("Expire after osTree.Close() = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}

	// 2. Host Open with Alternates + CompanionPID + 0o444 single-to-split conversion + Expire -> Close() -> os.RemoveAll.
	rootDir := filepath.Join(t.TempDir(), "cg-teardown")
	localDir := filepath.Join(rootDir, "local-objects")
	altDir := filepath.Join(rootDir, "alt-objects")
	for _, d := range []string{localDir, altDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	opts := DefaultOptions()
	opts.CompanionPID = 7788
	st, err := Open(ctx, localDir, []string{altDir}, object.SHA1, objs, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	wSingle := DefaultWriteOptions()
	wSingle.Selection = commitgraph.SelectCommits
	wSingle.Commits = []object.ID{c1.ID()}
	if _, err := st.Write(ctx, wSingle); err != nil {
		t.Fatalf("Write(single): %v", err)
	}
	wSplit := DefaultWriteOptions()
	wSplit.Selection = commitgraph.SelectCommits
	wSplit.Commits = []object.ID{c2.ID()}
	wSplit.Split = commitgraph.SplitNoMerge
	if _, err := st.Write(ctx, wSplit); err != nil {
		t.Fatalf("Write(single-to-split over 0o444 single graph): %v", err)
	}
	expOpts := DefaultExpireOptions()
	expOpts.ExpireBefore = time.Now().Add(time.Hour)
	if _, err := st.Expire(ctx, expOpts); err != nil {
		t.Fatalf("Expire: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close(): %v", err)
	}
	if _, err := st.CommitGraph(ctx); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed CommitGraph = %v, want fs.ErrClosed", err)
	}
	if err := os.RemoveAll(rootDir); err != nil {
		t.Fatalf("os.RemoveAll(rootDir) after Close(): %v", err)
	}
}

func TestStoreObjectBoundTo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilSt *Store
	if _, err := nilSt.ObjectBoundTo(ctx, object.SHA1.EmptyBlobID(), nil); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("(*Store)(nil).ObjectBoundTo = %v, want ErrCapabilityUnavailable", err)
	}

	objs := newTestMemObjectStore(object.SHA1)
	c1 := persistTestCommit(t, objs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"a.txt": "bound-payload"}})
	tr, err := c1.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}

	st, err := OpenTree(ctx, newMemTree(), nil, object.SHA1, objs, nil, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	wOpts := DefaultWriteOptions()
	wOpts.Selection = commitgraph.SelectCommits
	wOpts.Commits = []object.ID{c1.ID()}
	if _, err := st.Write(ctx, wOpts); err != nil {
		t.Fatal(err)
	}

	if defObj, err := st.ObjectBoundTo(ctx, c1.ID(), nil); err != nil || !object.SameReader(object.BoundReader(defObj), st) {
		t.Fatalf("ObjectBoundTo(c1, nil) = (%v, %v), want bound to st", defObj, err)
	}

	customBound := newTestMemObjectStore(object.SHA1)
	if cObj, err := st.ObjectBoundTo(ctx, c1.ID(), customBound); err != nil || !object.SameReader(object.BoundReader(cObj), customBound) {
		t.Fatalf("ObjectBoundTo(c1, customBound) = (%v, %v), want bound to customBound", cObj, err)
	}
	if tObj, err := st.ObjectBoundTo(ctx, tr.ID(), customBound); err != nil || !object.SameReader(object.BoundReader(tObj), customBound) {
		t.Fatalf("ObjectBoundTo(tr, customBound) = (%v, %v), want bound to customBound", tObj, err)
	}
}
