package commitgraph_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestVerifyBytesStructuralAndObjectCorrespondence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-verify",
		"REQ-commit-graph-verify-objects",
		"REQ-commit-graph-verify-generations",
		"REQ-commit-graph-verify-bloom",
		"REQ-commit-graph-verify-success",
		"REQ-commit-graph-truthful",
		"REQ-commit-graph-live",
		"REQ-commit-graph-finite",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 1000, nil, commitSpecOpts{files: map[string]string{"dir/a.txt": "v1"}})
	c2 := makeCommit(t, store, 2000, []object.Commit{c1}, commitSpecOpts{files: map[string]string{"dir/a.txt": "v2"}})
	c3 := makeCommit(t, store, 3000, []object.Commit{c2}, commitSpecOpts{files: map[string]string{"dir/b.txt": "v3"}})

	wOpts := commitgraph.DefaultWriteOptions()
	wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	built, err := commitgraph.Build(ctx, store, nil, wOpts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// 1. Clean graph passes VerifyBytes and VerifyAgainstObjects with zero findings!
	findings, vf, err := commitgraph.VerifyBytes(object.SHA1, built.Bytes, "clean-graph")
	if err != nil || len(findings) != 0 || vf == nil {
		t.Fatalf("VerifyBytes(clean) = (%v, %v, %v)", findings, vf, err)
	}
	repClean, err := commitgraph.VerifyAgainstObjects(ctx, vf, store, commitgraph.DefaultVerifyOptions())
	if err != nil || !repClean.Clean() || repClean.Absent || len(repClean.ExaminedLayers) != 1 {
		t.Fatalf("VerifyAgainstObjects(clean) = (%+v, %v)", repClean, err)
	}

	// Absent graph reports Absent=true and Clean=true.
	repAbsent, err := commitgraph.VerifyAgainstObjects(ctx, nil, store, commitgraph.DefaultVerifyOptions())
	if err != nil || !repAbsent.Absent || !repAbsent.Clean() {
		t.Fatalf("VerifyAgainstObjects(absent) = (%+v, %v)", repAbsent, err)
	}

	hasFinding := func(list []commitgraph.Finding, kind commitgraph.FindingKind) bool {
		return slices.ContainsFunc(list, func(f commitgraph.Finding) bool { return f.Kind == kind })
	}

	// 2. Corrupted trailer checksum -> FindingChecksumMismatch (truthful finding, not clean!).
	badSum := bytes.Clone(built.Bytes)
	badSum[len(badSum)-1] ^= 0xff
	sumFindings, sumFile, err := commitgraph.VerifyBytes(object.SHA1, badSum, "bad-sum")
	if err != nil || sumFile != nil || !hasFinding(sumFindings, commitgraph.FindingChecksumMismatch) {
		t.Fatalf("VerifyBytes(badSum) = (%v, %v, %v)", sumFindings, sumFile, err)
	}
	repBadSum, err := commitgraph.VerifyBytesAgainstObjects(ctx, object.SHA1, badSum, "bad-sum", store, commitgraph.DefaultVerifyOptions())
	if err != nil || !hasFinding(repBadSum.Findings, commitgraph.FindingChecksumMismatch) {
		t.Fatalf("VerifyBytesAgainstObjects(badSum) = (%+v, %v)", repBadSum, err)
	}

	// 3. Forged tree ID, parent ID, committer time, topological level, corrected date, and Bloom false negative!
	cdatOff, _, _ := findChunkPayloadRange(built.File, commitgraph.ChunkCommitData)
	gda2Off, _, _ := findChunkPayloadRange(built.File, commitgraph.ChunkGenerationData)
	bdatOff, bdatLen, _ := findChunkPayloadRange(built.File, commitgraph.ChunkBloomData)

	// 3a. Tree mismatch on c3.
	posC3, _ := built.File.Lookup(c3.ID())
	forgedTree := bytes.Clone(built.Bytes)
	forgedTree[int(cdatOff)+int(posC3)*36] ^= 0xff
	forgedTree = recomputeTrailer(t, object.SHA1, forgedTree)
	repTree, err := commitgraph.VerifyBytesAgainstObjects(ctx, object.SHA1, forgedTree, "tree-graph", store, commitgraph.DefaultVerifyOptions())
	if err != nil || !hasFinding(repTree.Findings, commitgraph.FindingTreeMismatch) {
		t.Fatalf("expected FindingTreeMismatch, got (%+v, %v)", repTree, err)
	}

	// 3b. Parent mismatch and parent count mismatch on c3.
	posC1, _ := built.File.Lookup(c1.ID())
	forgedParent := bytes.Clone(built.Bytes)
	binary.BigEndian.PutUint32(forgedParent[int(cdatOff)+int(posC3)*36+20:int(cdatOff)+int(posC3)*36+24], posC1)
	forgedParent = recomputeTrailer(t, object.SHA1, forgedParent)
	repParent, err := commitgraph.VerifyBytesAgainstObjects(ctx, object.SHA1, forgedParent, "parent-graph", store, commitgraph.DefaultVerifyOptions())
	if err != nil || !hasFinding(repParent.Findings, commitgraph.FindingParentMismatch) {
		t.Fatalf("expected FindingParentMismatch, got (%+v, %v)", repParent, err)
	}

	forgedParentCount := bytes.Clone(built.Bytes)
	binary.BigEndian.PutUint32(forgedParentCount[int(cdatOff)+int(posC3)*36+20:int(cdatOff)+int(posC3)*36+24], commitgraph.ParentNone)
	forgedParentCount = recomputeTrailer(t, object.SHA1, forgedParentCount)
	repParentCount, err := commitgraph.VerifyBytesAgainstObjects(ctx, object.SHA1, forgedParentCount, "pcount-graph", store, commitgraph.DefaultVerifyOptions())
	if err != nil || !hasFinding(repParentCount.Findings, commitgraph.FindingParentCountMismatch) {
		t.Fatalf("expected FindingParentCountMismatch, got (%+v, %v)", repParentCount, err)
	}

	// 3c. Committer time mismatch on c3.
	forgedTime := bytes.Clone(built.Bytes)
	binary.BigEndian.PutUint32(forgedTime[int(cdatOff)+int(posC3)*36+32:int(cdatOff)+int(posC3)*36+36], 9999)
	forgedTime = recomputeTrailer(t, object.SHA1, forgedTime)
	repTime, err := commitgraph.VerifyBytesAgainstObjects(ctx, object.SHA1, forgedTime, "time-graph", store, commitgraph.DefaultVerifyOptions())
	if err != nil || !hasFinding(repTime.Findings, commitgraph.FindingCommitterTimeMismatch) {
		t.Fatalf("expected FindingCommitterTimeMismatch, got (%+v, %v)", repTime, err)
	}

	// 3d. Topological level mismatch, mixed zero/nonzero legacy generation, AND accepted all-zero legacy generation!
	forgedLevel := bytes.Clone(built.Bytes)
	wordAOff := int(cdatOff) + int(posC3)*36 + 28
	wordA := binary.BigEndian.Uint32(forgedLevel[wordAOff : wordAOff+4])
	binary.BigEndian.PutUint32(forgedLevel[wordAOff:wordAOff+4], (99<<2)|(wordA&0x3))
	forgedLevel = recomputeTrailer(t, object.SHA1, forgedLevel)
	repLevel, err := commitgraph.VerifyBytesAgainstObjects(ctx, object.SHA1, forgedLevel, "lvl-graph", store, commitgraph.DefaultVerifyOptions())
	if err != nil || !hasFinding(repLevel.Findings, commitgraph.FindingTopologicalLevelMismatch) {
		t.Fatalf("expected FindingTopologicalLevelMismatch, got (%+v, %v)", repLevel, err)
	}

	// Build without GDA2 to test mixed-zero vs all-zero legacy levels cleanly.
	noGDA2Opts := commitgraph.DefaultWriteOptions()
	noGDA2Opts.DisableGenerationData = true
	noGDA2Res, _ := commitgraph.Build(ctx, store, nil, noGDA2Opts)
	noGDA2CDAT, _, _ := findChunkPayloadRange(noGDA2Res.File, commitgraph.ChunkCommitData)

	mixedZero := bytes.Clone(noGDA2Res.Bytes)
	w0Off := int(noGDA2CDAT) + 28
	binary.BigEndian.PutUint32(mixedZero[w0Off:w0Off+4], binary.BigEndian.Uint32(mixedZero[w0Off:w0Off+4])&0x3)
	mixedZero = recomputeTrailer(t, object.SHA1, mixedZero)
	repMixedZero, err := commitgraph.VerifyBytesAgainstObjects(ctx, object.SHA1, mixedZero, "mixed-zero", store, commitgraph.DefaultVerifyOptions())
	if err != nil || !hasFinding(repMixedZero.Findings, commitgraph.FindingMixedZeroGeneration) {
		t.Fatalf("expected FindingMixedZeroGeneration, got (%+v, %v)", repMixedZero, err)
	}

	allZero := bytes.Clone(noGDA2Res.Bytes)
	for i := uint32(0); i < noGDA2Res.File.NumCommits(); i++ {
		off := int(noGDA2CDAT) + int(i)*36 + 28
		binary.BigEndian.PutUint32(allZero[off:off+4], binary.BigEndian.Uint32(allZero[off:off+4])&0x3)
	}
	allZero = recomputeTrailer(t, object.SHA1, allZero)
	repAllZero, err := commitgraph.VerifyBytesAgainstObjects(ctx, object.SHA1, allZero, "all-zero", store, commitgraph.DefaultVerifyOptions())
	if err != nil || !repAllZero.Clean() {
		t.Fatalf("legacy all-zero topological levels without GDA2 MUST verify cleanly, got (%+v, %v)", repAllZero, err)
	}

	// 3e. Corrected date mismatch in GDA2.
	forgedGDA2 := bytes.Clone(built.Bytes)
	binary.BigEndian.PutUint32(forgedGDA2[int(gda2Off)+int(posC3)*4:int(gda2Off)+int(posC3)*4+4], 555)
	forgedGDA2 = recomputeTrailer(t, object.SHA1, forgedGDA2)
	repGDA2, err := commitgraph.VerifyBytesAgainstObjects(ctx, object.SHA1, forgedGDA2, "gda2-graph", store, commitgraph.DefaultVerifyOptions())
	if err != nil || !hasFinding(repGDA2.Findings, commitgraph.FindingCorrectedDateMismatch) {
		t.Fatalf("expected FindingCorrectedDateMismatch, got (%+v, %v)", repGDA2, err)
	}

	// 3f. Bloom false negative -> FindingBloomFalseNegative naming path!
	forgedBloom := bytes.Clone(built.Bytes)
	for i := bdatOff + 12; i < bdatOff+bdatLen; i++ {
		forgedBloom[i] = 0x00 // empty-change sentinel -> false negative on c1, c2, c3!
	}
	forgedBloom = recomputeTrailer(t, object.SHA1, forgedBloom)
	repBloom, err := commitgraph.VerifyBytesAgainstObjects(ctx, object.SHA1, forgedBloom, "bloom-graph", store, commitgraph.DefaultVerifyOptions())
	if err != nil || !hasFinding(repBloom.Findings, commitgraph.FindingBloomFalseNegative) {
		t.Fatalf("expected FindingBloomFalseNegative, got (%+v, %v)", repBloom, err)
	}

	// 4. Missing commit in store -> FindingCommitMissing; underlying storage I/O error -> returned error (not silent pass!).
	missingStore := newMemStore(object.SHA1)
	cA := makeCommit(t, missingStore, 100, nil, commitSpecOpts{files: map[string]string{"k": "1"}})
	missBuild, _ := commitgraph.Build(ctx, missingStore, nil, commitgraph.DefaultWriteOptions())
	missingStore.deleteObject(cA.ID())
	repMiss, err := commitgraph.VerifyAgainstObjects(ctx, missBuild.File, missingStore, commitgraph.DefaultVerifyOptions())
	if err != nil || !hasFinding(repMiss.Findings, commitgraph.FindingCommitMissing) {
		t.Fatalf("expected FindingCommitMissing, got (%+v, %v)", repMiss, err)
	}

	// Corrupt raw commit wire in store -> FindingCommitUnreadable!
	missingStore.putRawBytes(t, cA.ID(), object.KindCommit, []byte("not a valid commit header\n\nbroken\n"))
	repUnreadable, err := commitgraph.VerifyAgainstObjects(ctx, missBuild.File, missingStore, commitgraph.DefaultVerifyOptions())
	if err != nil || !hasFinding(repUnreadable.Findings, commitgraph.FindingCommitUnreadable) {
		t.Fatalf("expected FindingCommitUnreadable, got (%+v, %v)", repUnreadable, err)
	}

	ioErr := errors.New("simulated storage read failure")
	missingStore.injectFailure(cA.ID(), ioErr)
	if _, err := commitgraph.VerifyAgainstObjects(ctx, missBuild.File, missingStore, commitgraph.DefaultVerifyOptions()); !errors.Is(err, ioErr) {
		t.Fatalf("storage I/O failure MUST return error rather than reporting clean, got %v", err)
	}
}

func TestVerifySplitChainAndShallowMode(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-verify-shallow",
		"REQ-commit-graph-verify",
		"REQ-commit-graph-verify-objects",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 1000, nil, commitSpecOpts{files: map[string]string{"a.txt": "1"}})
	_ = makeCommit(t, store, 2000, []object.Commit{c1}, commitSpecOpts{files: map[string]string{"b.txt": "2"}})

	s0Opts := commitgraph.DefaultWriteOptions()
	s0Opts.Selection = commitgraph.SelectCommits
	s0Opts.Commits = []object.ID{c1.ID()}
	s0Opts.Split = commitgraph.SplitNoMerge
	s0, err := commitgraph.BuildSplit(ctx, store, nil, s0Opts)
	if err != nil {
		t.Fatalf("BuildSplit(s0): %v", err)
	}
	s1Opts := commitgraph.DefaultWriteOptions()
	s1Opts.Split = commitgraph.SplitNoMerge
	s1Opts.Location = "graph-tip.graph"
	s1, err := commitgraph.BuildSplit(ctx, store, []commitgraph.LayerInput{
		{File: s0.NewLayer, Location: "graph-base.graph", Local: true},
	}, s1Opts)
	if err != nil {
		t.Fatalf("BuildSplit(s1): %v", err)
	}

	layerMap := map[object.ID]commitgraph.RawLayerData{
		s0.NewLayer.Checksum(): {
			Location: "graph-base.graph",
			Data:     s0.NewLayerBytes,
		},
		s1.NewLayer.Checksum(): {
			Location: "graph-tip.graph",
			Data:     s1.NewLayerBytes,
		},
	}
	supplyLayer := commitgraph.LayerLoaderFunc(func(_ context.Context, csum object.ID) (commitgraph.RawLayerData, error) {
		if d, ok := layerMap[csum]; ok {
			return d, nil
		}
		return commitgraph.RawLayerData{Missing: true}, nil
	})

	// Nil LayerLoader and typed-nil LayerLoaderFunc(nil) fail preflight with
	// *object.CapabilityUnavailableError ahead of invalid format, canceled ctx, and ParseChainFile!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := commitgraph.VerifyChainBytes(canceledCtx, object.Format(99), []byte("garbage"), "chain", nil, commitgraph.DefaultVerifyOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("VerifyChainBytes(nil loader) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, _, err := commitgraph.VerifyChainBytes(canceledCtx, object.Format(99), []byte("garbage"), "chain", commitgraph.LayerLoaderFunc(nil), commitgraph.DefaultVerifyOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("VerifyChainBytes(LayerLoaderFunc(nil)) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := commitgraph.VerifyChainBytesAgainstObjects(canceledCtx, object.Format(99), []byte("garbage"), "chain", commitgraph.LayerLoaderFunc(nil), store, commitgraph.DefaultVerifyOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("VerifyChainBytesAgainstObjects(LayerLoaderFunc(nil)) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := commitgraph.LayerLoaderFunc(nil).LoadLayer(ctx, c1.ID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("LayerLoaderFunc(nil).LoadLayer = %v, want ErrCapabilityUnavailable", err)
	}

	// Structural chain byte verification in shallow mode examines ONLY the newest layer ("graph-tip.graph"),
	// reports "graph-base.graph" in UnexaminedLayers, and returns nil *Chain because base layers were not checksum-verified!
	repRawShallow, shallowChain, err := commitgraph.VerifyChainBytes(ctx, object.SHA1, s1.ChainBytes, "commit-graph-chain", supplyLayer, commitgraph.VerifyOptions{
		Shallow: true,
	})
	if err != nil || !repRawShallow.Clean() || shallowChain != nil {
		t.Fatalf("VerifyChainBytes(shallow) = (%+v, %v, %v), want Clean and nil *Chain", repRawShallow, shallowChain, err)
	}
	if !slices.Equal(repRawShallow.ExaminedLayers, []string{"graph-tip.graph"}) {
		t.Fatalf("ExaminedLayers = %v, want [graph-tip.graph]", repRawShallow.ExaminedLayers)
	}
	if !slices.Equal(repRawShallow.UnexaminedLayers, []string{"graph-base.graph"}) {
		t.Fatalf("UnexaminedLayers = %v, want [graph-base.graph]", repRawShallow.UnexaminedLayers)
	}

	repRawFull, verifiedChain, err := commitgraph.VerifyChainBytes(ctx, object.SHA1, s1.ChainBytes, "commit-graph-chain", supplyLayer, commitgraph.DefaultVerifyOptions())
	if err != nil || !repRawFull.Clean() || verifiedChain == nil {
		t.Fatalf("VerifyChainBytes(full) = (%+v, %v, %v), want Clean and non-nil *Chain", repRawFull, verifiedChain, err)
	}

	// Even when c1 (in base layer) is deleted from store, VerifyAgainstObjects with Shallow=true
	// examines only tip layer (c2), while Shallow=false catches FindingCommitMissing in the base layer!
	store.deleteObject(c1.ID())
	repShallowAfterDelete, err := commitgraph.VerifyAgainstObjects(ctx, verifiedChain, store, commitgraph.VerifyOptions{
		Shallow: true,
	})
	if err != nil || !repShallowAfterDelete.Clean() {
		t.Fatalf("Shallow=true should only inspect tip layer commits, got (%+v, %v)", repShallowAfterDelete, err)
	}
	repFullAfterDelete, err := commitgraph.VerifyAgainstObjects(ctx, verifiedChain, store, commitgraph.VerifyOptions{
		Shallow: false,
	})
	if err != nil || repFullAfterDelete.Clean() {
		t.Fatalf("Shallow=false MUST detect missing commit in base layer, got (%+v, %v)", repFullAfterDelete, err)
	}

	// Corrupting payload bytes inside the base layer leaves Shallow=true clean
	// (base contents unexamined), whereas corrupting the base trailer bytes
	// against commit-graph-chain fails even under Shallow=true.
	corruptBasePayload := bytes.Clone(s0.NewLayerBytes)
	cdatBaseOff, _, _ := findChunkPayloadRange(s0.NewLayer, commitgraph.ChunkCommitData)
	corruptBasePayload[cdatBaseOff] ^= 0xff
	layerMap[s0.NewLayer.Checksum()] = commitgraph.RawLayerData{
		Location: "graph-base.graph",
		Data:     corruptBasePayload,
	}
	repShallowPayload, err := commitgraph.VerifyChainBytesAgainstObjects(ctx, object.SHA1, s1.ChainBytes, "commit-graph-chain", supplyLayer, store, commitgraph.VerifyOptions{
		Shallow: true,
	})
	if err != nil || !repShallowPayload.Clean() {
		t.Fatalf("Shallow=true must leave base payload unexamined, got (%+v, %v)", repShallowPayload, err)
	}
	repFullPayload, err := commitgraph.VerifyChainBytesAgainstObjects(ctx, object.SHA1, s1.ChainBytes, "commit-graph-chain", supplyLayer, store, commitgraph.VerifyOptions{
		Shallow: false,
	})
	if err != nil || !slices.ContainsFunc(repFullPayload.Findings, func(f commitgraph.Finding) bool {
		return f.Kind == commitgraph.FindingChecksumMismatch && f.Location == "graph-base.graph"
	}) {
		t.Fatalf("Shallow=false must catch base payload checksum mismatch, got (%+v, %v)", repFullPayload, err)
	}

	corruptBaseTrailer := bytes.Clone(s0.NewLayerBytes)
	corruptBaseTrailer[len(corruptBaseTrailer)-1] ^= 0x01
	layerMap[s0.NewLayer.Checksum()] = commitgraph.RawLayerData{
		Location: "graph-base.graph",
		Data:     corruptBaseTrailer,
	}
	repShallowTrailer, err := commitgraph.VerifyChainBytesAgainstObjects(ctx, object.SHA1, s1.ChainBytes, "commit-graph-chain", supplyLayer, store, commitgraph.VerifyOptions{
		Shallow: true,
	})
	if err != nil || !slices.ContainsFunc(repShallowTrailer.Findings, func(f commitgraph.Finding) bool {
		return f.Kind == commitgraph.FindingChecksumMismatch
	}) {
		t.Fatalf("Shallow=true must catch base trailer mismatch against chain, got (%+v, %v)", repShallowTrailer, err)
	}

	// Missing raw layer file -> FindingMissingLayer.
	layerMap[s0.NewLayer.Checksum()] = commitgraph.RawLayerData{
		Location: "graph-base.graph",
		Missing:  true,
	}
	repMissingLayer, _, err := commitgraph.VerifyChainBytes(ctx, object.SHA1, s1.ChainBytes, "commit-graph-chain", supplyLayer, commitgraph.DefaultVerifyOptions())
	if err != nil || !slices.ContainsFunc(repMissingLayer.Findings, func(f commitgraph.Finding) bool {
		return f.Kind == commitgraph.FindingMissingLayer
	}) {
		t.Fatalf("expected FindingMissingLayer, got (%+v, %v)", repMissingLayer, err)
	}

	// Shallow=true on a base layer with corrupted OIDF[0] & GDA2 overflow & unhashed payload
	// MUST emit zero base-layer findings AND still run tip-layer object correspondence!
	storeWithTip := newMemStore(object.SHA1)
	bRoot1 := makeCommit(t, storeWithTip, 100, nil, commitSpecOpts{files: map[string]string{"x": "1"}})
	bRoot2 := makeCommit(t, storeWithTip, 150, nil, commitSpecOpts{files: map[string]string{"y": "2"}})
	bTip := makeCommit(t, storeWithTip, 300, []object.Commit{bRoot1}, commitSpecOpts{files: map[string]string{"z": "3"}})

	b0Opts := commitgraph.DefaultWriteOptions()
	b0Opts.Selection = commitgraph.SelectCommits
	b0Opts.Commits = []object.ID{bRoot1.ID(), bRoot2.ID()}
	b0Opts.Split = commitgraph.SplitNoMerge
	b0Opts.ChangedPaths = commitgraph.ChangedPathsEnabled
	b0, err := commitgraph.BuildSplit(ctx, storeWithTip, nil, b0Opts)
	if err != nil {
		t.Fatalf("BuildSplit(b0): %v", err)
	}
	b1Opts := commitgraph.DefaultWriteOptions()
	b1Opts.Selection = commitgraph.SelectCommits
	b1Opts.Commits = []object.ID{bTip.ID()}
	b1Opts.Split = commitgraph.SplitNoMerge
	b1Opts.ChangedPaths = commitgraph.ChangedPathsEnabled
	b1, err := commitgraph.BuildSplit(ctx, storeWithTip, []commitgraph.LayerInput{
		{File: b0.NewLayer, Location: "base.graph", Local: true},
	}, b1Opts)
	if err != nil {
		t.Fatalf("BuildSplit(b1): %v", err)
	}

	// Corrupt base layer's OIDF[0..254], GDA2 word (invalid overflow index), and BDAT header without updating trailer!
	damagedBase := bytes.Clone(b0.NewLayerBytes)
	oidfOff, _, _ := findChunkPayloadRange(b0.NewLayer, commitgraph.ChunkOIDFanout)
	binary.BigEndian.PutUint32(damagedBase[oidfOff:oidfOff+4], 9999) // violates OIDF monotonicity & bucket count!
	gda2Off, _, _ := findChunkPayloadRange(b0.NewLayer, commitgraph.ChunkGenerationData)
	binary.BigEndian.PutUint32(damagedBase[gda2Off:gda2Off+4], 0x80007fff) // invalid GDO2 overflow!
	bdatBaseOff, _, _ := findChunkPayloadRange(b0.NewLayer, commitgraph.ChunkBloomData)
	binary.BigEndian.PutUint32(damagedBase[bdatBaseOff:bdatBaseOff+4], 99) // invalid Bloom version!

	// Also corrupt tip layer's stored TreeID AND BASE checksum WITHOUT updating tip trailer ->
	// tip layer has FindingChecksumMismatch + FindingBaseMismatch + FindingTreeMismatch!
	damagedTip := bytes.Clone(b1.NewLayerBytes)
	tipCDATOff, _, _ := findChunkPayloadRange(b1.NewLayer, commitgraph.ChunkCommitData)
	damagedTip[tipCDATOff] ^= 0xff // TreeID mismatch + trailer checksum mismatch!
	tipBASEOff, _, _ := findChunkPayloadRange(b1.NewLayer, commitgraph.ChunkBaseGraphs)
	damagedTip[tipBASEOff] ^= 0xff // BASE[0] mismatch!

	shallowLoader := commitgraph.LayerLoaderFunc(func(_ context.Context, csum object.ID) (commitgraph.RawLayerData, error) {
		switch csum {
		case b0.NewLayer.Checksum():
			return commitgraph.RawLayerData{Location: "base.graph", Data: damagedBase}, nil
		case b1.NewLayer.Checksum():
			return commitgraph.RawLayerData{Location: "tip.graph", Data: b1.NewLayerBytes}, nil
		default:
			return commitgraph.RawLayerData{Missing: true}, nil
		}
	})
	repCleanShallow, _, err := commitgraph.VerifyChainBytes(ctx, object.SHA1, b1.ChainBytes, "chain", shallowLoader, commitgraph.VerifyOptions{Shallow: true})
	if err != nil || !repCleanShallow.Clean() {
		t.Fatalf("VerifyChainBytes(Shallow=true over interior-damaged base) = (%+v, %v), want Clean", repCleanShallow, err)
	}

	multiLoader := commitgraph.LayerLoaderFunc(func(_ context.Context, csum object.ID) (commitgraph.RawLayerData, error) {
		switch csum {
		case b0.NewLayer.Checksum():
			return commitgraph.RawLayerData{Location: "base.graph", Data: damagedBase}, nil
		case b1.NewLayer.Checksum():
			return commitgraph.RawLayerData{Location: "tip.graph", Data: damagedTip}, nil
		default:
			return commitgraph.RawLayerData{Missing: true}, nil
		}
	})
	repMulti, err := commitgraph.VerifyChainBytesAgainstObjects(ctx, object.SHA1, b1.ChainBytes, "chain", multiLoader, storeWithTip, commitgraph.VerifyOptions{Shallow: true})
	if err != nil {
		t.Fatalf("VerifyChainBytesAgainstObjects(multi): %v", err)
	}
	for _, f := range repMulti.Findings {
		if f.Location == "base.graph" {
			t.Fatalf("Shallow=true emitted unexpected finding on unexamined base.graph: %+v", f)
		}
	}
	for _, wantKind := range []commitgraph.FindingKind{
		commitgraph.FindingChecksumMismatch,
		commitgraph.FindingBaseMismatch,
		commitgraph.FindingTreeMismatch,
	} {
		if !slices.ContainsFunc(repMulti.Findings, func(f commitgraph.Finding) bool { return f.Kind == wantKind }) {
			t.Fatalf("VerifyChainBytesAgainstObjects findings = %+v, missing %s", repMulti.Findings, wantKind)
		}
	}

	// Clock-skewed split chain under Shallow=true: bRoot (committerSec=500) in unexamined L0 has
	// corrupted GDA2 (0x80007fff / 0xffffffff) while child bSkewTip (committerSec=300, correctedDate=501)
	// is in sound L1 -> VerifyChainBytesAgainstObjects(Shallow=true) must NOT emit a false FindingCorrectedDateMismatch!
	skewStore := newMemStore(object.SHA1)
	skewRoot := makeCommit(t, skewStore, 500, nil, commitSpecOpts{files: map[string]string{"r": "1"}})
	skewTip := makeCommit(t, skewStore, 300, []object.Commit{skewRoot}, commitSpecOpts{files: map[string]string{"t": "2"}})

	sk0Opts := commitgraph.DefaultWriteOptions()
	sk0Opts.Selection = commitgraph.SelectCommits
	sk0Opts.Commits = []object.ID{skewRoot.ID()}
	sk0Opts.Split = commitgraph.SplitNoMerge
	sk0, err := commitgraph.BuildSplit(ctx, skewStore, nil, sk0Opts)
	if err != nil {
		t.Fatalf("BuildSplit(sk0): %v", err)
	}
	sk1Opts := commitgraph.DefaultWriteOptions()
	sk1Opts.Selection = commitgraph.SelectCommits
	sk1Opts.Commits = []object.ID{skewTip.ID()}
	sk1Opts.Split = commitgraph.SplitNoMerge
	sk1, err := commitgraph.BuildSplit(ctx, skewStore, []commitgraph.LayerInput{
		{File: sk0.NewLayer, Location: "skew-base.graph", Local: true},
	}, sk1Opts)
	if err != nil {
		t.Fatalf("BuildSplit(sk1): %v", err)
	}

	for _, badWord := range []uint32{0x80007fff, 0xffffffff} {
		corruptSkewBase := bytes.Clone(sk0.NewLayerBytes)
		skGDA2Off, _, _ := findChunkPayloadRange(sk0.NewLayer, commitgraph.ChunkGenerationData)
		binary.BigEndian.PutUint32(corruptSkewBase[skGDA2Off:skGDA2Off+4], badWord)

		skewLoader := commitgraph.LayerLoaderFunc(func(_ context.Context, csum object.ID) (commitgraph.RawLayerData, error) {
			switch csum {
			case sk0.NewLayer.Checksum():
				return commitgraph.RawLayerData{Location: "skew-base.graph", Data: corruptSkewBase}, nil
			case sk1.NewLayer.Checksum():
				return commitgraph.RawLayerData{Location: "skew-tip.graph", Data: sk1.NewLayerBytes}, nil
			default:
				return commitgraph.RawLayerData{Missing: true}, nil
			}
		})
		repSkew, err := commitgraph.VerifyChainBytesAgainstObjects(ctx, object.SHA1, sk1.ChainBytes, "chain", skewLoader, skewStore, commitgraph.VerifyOptions{Shallow: true})
		if err != nil || !repSkew.Clean() {
			t.Fatalf("VerifyChainBytesAgainstObjects(skew Shallow=true, badWord=0x%x) = (%+v, %v), want Clean", badWord, repSkew, err)
		}
	}
}
