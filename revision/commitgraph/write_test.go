package commitgraph_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPlanSplitRulesAndAlternateBoundary(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-write-split",
		"REQ-commit-graph-alternate-readonly",
	)

	if _, err := commitgraph.PlanSplit(nil, 5, commitgraph.SplitNone, 2, 0); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("PlanSplit(SplitNone) = %v, want ErrInvalidOptions", err)
	}
	if _, err := commitgraph.PlanSplit(nil, 5, commitgraph.SplitMerge, -1, 0); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("PlanSplit(SizeMultiple=-1) = %v, want ErrInvalidOptions", err)
	}
	if _, err := commitgraph.PlanSplit(nil, 5, commitgraph.SplitMerge, 2, -1); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("PlanSplit(MaxCommits=-1) = %v, want ErrInvalidOptions", err)
	}

	// Exact <= boundary with default X=2 (when sizeMultiple=0):
	// Layer 0 has 21 commits, layer 1 has 10 commits, pending = 5.
	// Step 1: top=10 <= 2*5 (10 <= 10 is TRUE) -> merge layer 1; pending becomes 15.
	// Step 2: top=21 <= 2*15 (21 <= 30 is TRUE) -> merge layer 0; pending becomes 36.
	planCascade, err := commitgraph.PlanSplit([]commitgraph.SplitLayerInfo{
		{NumCommits: 21, Local: true},
		{NumCommits: 10, Local: true},
	}, 5, commitgraph.SplitMerge, 0, 0)
	if err != nil {
		t.Fatalf("PlanSplit(cascade): %v", err)
	}
	if planCascade.RetainedCount != 0 || !slices.Equal(planCascade.MergedIndices, []int{0, 1}) {
		t.Fatalf("planCascade = %+v, want RetainedCount=0 Merged=[0 1]", planCascade)
	}

	// Boundary just above <=: top=11 > 2*5 -> retained!
	planRetain, err := commitgraph.PlanSplit([]commitgraph.SplitLayerInfo{
		{NumCommits: 11, Local: true},
	}, 5, commitgraph.SplitMerge, 2, 0)
	if err != nil || planRetain.RetainedCount != 1 || len(planRetain.MergedIndices) != 0 {
		t.Fatalf("planRetain = %+v (err=%v), want RetainedCount=1", planRetain, err)
	}

	// MaxCommits > 0: pending > MaxCommits triggers merge even when top > X*pending;
	// pending == MaxCommits does NOT trigger MaxCommits merge alone.
	planMaxEq, err := commitgraph.PlanSplit([]commitgraph.SplitLayerInfo{
		{NumCommits: 100, Local: true},
	}, 10, commitgraph.SplitMerge, 2, 10)
	if err != nil || planMaxEq.RetainedCount != 1 {
		t.Fatalf("planMaxEq (pending==MaxCommits) = %+v (err=%v), want RetainedCount=1", planMaxEq, err)
	}
	planMaxGt, err := commitgraph.PlanSplit([]commitgraph.SplitLayerInfo{
		{NumCommits: 100, Local: true},
	}, 11, commitgraph.SplitMerge, 2, 10)
	if err != nil || planMaxGt.RetainedCount != 0 {
		t.Fatalf("planMaxGt (pending>MaxCommits) = %+v (err=%v), want RetainedCount=0", planMaxGt, err)
	}

	// Alternate read-only stop: both SplitMerge and SplitReplace MUST stop at !Local!
	layersWithAlt := []commitgraph.SplitLayerInfo{
		{NumCommits: 2, Local: false}, // alternate base
		{NumCommits: 4, Local: true},
		{NumCommits: 3, Local: true},
	}
	planAltMerge, err := commitgraph.PlanSplit(layersWithAlt, 10, commitgraph.SplitMerge, 2, 0)
	if err != nil || planAltMerge.RetainedCount != 1 || !slices.Equal(planAltMerge.MergedIndices, []int{1, 2}) {
		t.Fatalf("planAltMerge = %+v (err=%v), want RetainedCount=1 Merged=[1 2]", planAltMerge, err)
	}
	planAltReplace, err := commitgraph.PlanSplit(layersWithAlt, 0, commitgraph.SplitReplace, 2, 0)
	if err != nil || planAltReplace.RetainedCount != 1 || !slices.Equal(planAltReplace.MergedIndices, []int{1, 2}) {
		t.Fatalf("planAltReplace = %+v (err=%v), want RetainedCount=1 Merged=[1 2]", planAltReplace, err)
	}
	planNoMerge, err := commitgraph.PlanSplit(layersWithAlt, 10, commitgraph.SplitNoMerge, 2, 0)
	if err != nil || planNoMerge.RetainedCount != 3 || len(planNoMerge.MergedIndices) != 0 {
		t.Fatalf("planNoMerge = %+v (err=%v), want RetainedCount=3", planNoMerge, err)
	}
}

func TestBuildPreflightPrecedenceShallowEmptyAndUnrepresentable(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-inputs",
		"REQ-commit-graph-preflight",
		"REQ-commit-graph-write-shallow",
		"REQ-commit-graph-write-empty",
		"REQ-commit-graph-write-time",
		"REQ-commit-graph-write-range",
		"REQ-commit-graph-count-limit",
	)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	store := newMemStore(object.SHA1)
	sha256ID := makeSeedID(t, object.SHA256, 0x42)

	// 1. Nil reader -> CapabilityUnavailableError; SelectAllHeld without Scanner -> CapabilityUnavailableError.
	if _, err := commitgraph.Build(canceledCtx, nil, nil, commitgraph.DefaultWriteOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Build(nil reader) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := commitgraph.Build(canceledCtx, readerWithoutChecker{base: store}, nil, commitgraph.DefaultWriteOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Build(no Scanner) = %v, want ErrCapabilityUnavailable", err)
	}

	// 2. Invalid options MUST fail before wrong-format IDs, null IDs, or canceled ctx!
	badOpts := commitgraph.DefaultWriteOptions()
	badOpts.Selection = commitgraph.SelectCommits
	badOpts.SizeMultiple = -5
	badOpts.Commits = []object.ID{sha256ID, {}}
	if _, err := commitgraph.Build(canceledCtx, store, nil, badOpts); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("preflight invalid option precedence = %v, want ErrInvalidOptions", err)
	}

	// Build rejects Split != SplitNone; BuildSplit rejects Split == SplitNone;
	// both reject SelectAllHeld with non-empty Commits!
	badBuildSplitMode := commitgraph.DefaultWriteOptions()
	badBuildSplitMode.Split = commitgraph.SplitMerge
	if _, err := commitgraph.Build(canceledCtx, store, nil, badBuildSplitMode); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("Build(SplitMerge) = %v, want ErrInvalidOptions", err)
	}
	if _, err := commitgraph.BuildSplit(canceledCtx, store, nil, commitgraph.DefaultWriteOptions()); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("BuildSplit(SplitNone) = %v, want ErrInvalidOptions", err)
	}
	badAllHeldCommits := commitgraph.DefaultWriteOptions()
	badAllHeldCommits.Commits = []object.ID{sha256ID}
	if _, err := commitgraph.Build(canceledCtx, readerWithoutChecker{base: store}, nil, badAllHeldCommits); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("Build(SelectAllHeld + Commits) = %v, want ErrInvalidOptions", err)
	}
	badSplitAllHeld := badAllHeldCommits
	badSplitAllHeld.Split = commitgraph.SplitMerge
	if _, err := commitgraph.BuildSplit(canceledCtx, readerWithoutChecker{base: store}, nil, badSplitAllHeld); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("BuildSplit(SelectAllHeld + Commits) = %v, want ErrInvalidOptions", err)
	}

	// 3. Wrong-format IDs MUST fail before unset/null IDs and canceled ctx!
	fmtOpts := commitgraph.DefaultWriteOptions()
	fmtOpts.Selection = commitgraph.SelectCommits
	fmtOpts.Commits = []object.ID{{}, sha256ID}
	if _, err := commitgraph.Build(canceledCtx, store, nil, fmtOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("preflight format mismatch precedence = %v, want ErrFormatMismatch", err)
	}

	// 4. Unset/null IDs MUST fail before canceled ctx!
	nullOpts := commitgraph.DefaultWriteOptions()
	nullOpts.Selection = commitgraph.SelectCommits
	nullOpts.Commits = []object.ID{{}}
	if _, err := commitgraph.Build(canceledCtx, store, nil, nullOpts); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("preflight null ID precedence = %v, want ErrInvalidLookupArgument", err)
	}

	// 5. Valid preflight checks ctx cancellation next!
	if _, err := commitgraph.Build(canceledCtx, store, nil, commitgraph.DefaultWriteOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("preflight canceled ctx = %v, want context.Canceled", err)
	}

	ctx := context.Background()
	// Empty selection -> EmptyNoOp.
	emptyRes, err := commitgraph.Build(ctx, store, nil, commitgraph.DefaultWriteOptions())
	if err != nil || !emptyRes.NoOp || !emptyRes.EmptyNoOp {
		t.Fatalf("Build(empty) = (%+v, %v), want EmptyNoOp", emptyRes, err)
	}

	c1 := makeCommit(t, store, 1000, nil, commitSpecOpts{files: map[string]string{"a": "1"}})
	// Shallow repository -> ShallowNoOp (via opts.Shallow and via shallow.WithBoundaries);
	// typed-nil ShallowSourceFunc(nil) is ignored cleanly, and invalid shallow IDs fail wrong-format before null.
	shOpts := commitgraph.DefaultWriteOptions()
	shOpts.Shallow = shallow.StaticSource(c1.ID())
	shRes, err := commitgraph.Build(ctx, store, nil, shOpts)
	if err != nil || !shRes.NoOp || !shRes.ShallowNoOp {
		t.Fatalf("Build(opts.Shallow) = (%+v, %v), want ShallowNoOp", shRes, err)
	}
	nilFnOpts := commitgraph.DefaultWriteOptions()
	nilFnOpts.Shallow = shallow.SourceFunc(nil)
	if nonNoOp, err := commitgraph.Build(ctx, store, nil, nilFnOpts); err != nil || nonNoOp.NoOp {
		t.Fatalf("Build(ShallowSourceFunc(nil)) = (%+v, %v), want non-NoOp", nonNoOp, err)
	}
	badShallowFmtOpts := commitgraph.DefaultWriteOptions()
	badShallowFmtOpts.Shallow = shallow.SourceFunc(func(context.Context) ([]object.ID, error) {
		return []object.ID{{}, sha256ID}, nil
	})
	if _, err := commitgraph.Build(ctx, store, nil, badShallowFmtOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Build(Shallow wrong-format before null) = %v, want ErrFormatMismatch", err)
	}
	badShallowNullOpts := commitgraph.DefaultWriteOptions()
	badShallowNullOpts.Shallow = shallow.SourceFunc(func(context.Context) ([]object.ID, error) {
		return []object.ID{{}}, nil
	})
	if _, err := commitgraph.Build(ctx, store, nil, badShallowNullOpts); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("Build(Shallow null ID) = %v, want ErrInvalidLookupArgument", err)
	}
	shStore := shallow.WithBoundaries(store, []object.ID{c1.ID()})
	shRes2, err := commitgraph.Build(ctx, shStore, nil, commitgraph.DefaultWriteOptions())
	if err != nil || !shRes2.NoOp || !shRes2.ShallowNoOp {
		t.Fatalf("Build(shallow reader) = (%+v, %v), want ShallowNoOp", shRes2, err)
	}

	// Overflowing BloomBitsPerEntry in Build (9 keys * MaxUint32 bits > MaxUint32 bytes)
	// fails cleanly as *UnrepresentableGraphError(Limit="bloom_data_size")!
	bloomOvStore := newMemStore(object.SHA1)
	_ = makeCommit(t, bloomOvStore, 1000, nil, commitSpecOpts{files: map[string]string{
		"k1": "1", "k2": "2", "k3": "3", "k4": "4", "k5": "5",
		"k6": "6", "k7": "7", "k8": "8", "k9": "9",
	}})
	hugeBloomOpts := commitgraph.DefaultWriteOptions()
	hugeBloomOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	hugeBloomOpts.BloomBitsPerEntry = math.MaxUint32
	var bloomUnrep *commitgraph.UnrepresentableGraphError
	if _, err := commitgraph.Build(ctx, bloomOvStore, nil, hugeBloomOpts); !errors.As(err, &bloomUnrep) || bloomUnrep.Limit != "bloom_data_size" {
		t.Fatalf("Build(BloomBitsPerEntry=MaxUint32) = %v, want UnrepresentableGraphError(bloom_data_size)", err)
	}

	// Max representable 34-bit timestamp ((1 << 34) - 1) succeeds!
	emptyTree := buildTree(t, store, nil)
	maxStore := newMemStore(object.SHA1)
	maxTree := buildTree(t, maxStore, nil)
	cMax := makeRawCommit(t, maxStore, maxTree.ID(), nil, 100, (1<<34)-1, "max 34-bit time\n")
	maxRes, err := commitgraph.Build(ctx, maxStore, nil, commitgraph.DefaultWriteOptions())
	if err != nil || maxRes.NoOp {
		t.Fatalf("Build(MaxCommitterTime) = (%+v, %v)", maxRes, err)
	}
	posMax, _ := maxRes.File.Lookup(cMax.ID())
	recMax, _ := maxRes.File.Record(posMax)
	if recMax.RawCommitterTime != commitgraph.MaxCommitterTime {
		t.Fatalf("RawCommitterTime = %d, want %d", recMax.RawCommitterTime, commitgraph.MaxCommitterTime)
	}

	// Timestamp == (1 << 34) -> *UnrepresentableGraphError carrying CommitID and CommitterTime!
	overStore := newMemStore(object.SHA1)
	overTree := buildTree(t, overStore, nil)
	cOver := makeRawCommit(t, overStore, overTree.ID(), nil, 100, 1<<34, "overflow 34-bit time\n")
	_, err = commitgraph.Build(ctx, overStore, nil, commitgraph.DefaultWriteOptions())
	var unrepErr *commitgraph.UnrepresentableGraphError
	if !errors.As(err, &unrepErr) || unrepErr.ID != cOver.ID() || !unrepErr.HasCommitterTime || unrepErr.CommitterTime != (1<<34) {
		t.Fatalf("Build(1<<34) err = %#v, want UnrepresentableGraphError with ID=%s time=%d", err, cOver.ID(), int64(1)<<34)
	}

	// Negative committer timestamp (-1) -> *UnrepresentableGraphError carrying ID and CommitterTime=-1!
	negStore := newMemStore(object.SHA1)
	negTree := buildTree(t, negStore, nil)
	cNeg := makeRawCommit(t, negStore, negTree.ID(), nil, 100, -1, "negative time\n")
	_, err = commitgraph.Build(ctx, negStore, nil, commitgraph.DefaultWriteOptions())
	unrepErr = nil
	if !errors.As(err, &unrepErr) || unrepErr.ID != cNeg.ID() || !unrepErr.HasCommitterTime || unrepErr.CommitterTime != -1 {
		t.Fatalf("Build(-1) err = %#v, want UnrepresentableGraphError with ID=%s time=-1", err, cNeg.ID())
	}

	// Synthetic parent cycle in object store -> *UnrepresentableGraphError(Limit: "cycle")!
	cycStore := newMemStore(object.SHA1)
	idA := makeSeedID(t, object.SHA1, 0x51)
	idB := makeSeedID(t, object.SHA1, 0x52)
	cycStore.putRawBytes(t, idA, object.KindCommit, []byte(
		"tree "+emptyTree.ID().String()+"\nparent "+idB.String()+"\nauthor A <a@t> 10 +0000\ncommitter A <a@t> 10 +0000\n\na\n",
	))
	cycStore.putRawBytes(t, idB, object.KindCommit, []byte(
		"tree "+emptyTree.ID().String()+"\nparent "+idA.String()+"\nauthor A <a@t> 20 +0000\ncommitter A <a@t> 20 +0000\n\nb\n",
	))
	cycStore.putWire(t, emptyTree)
	_, err = commitgraph.Build(ctx, cycStore, nil, commitgraph.DefaultWriteOptions())
	unrepErr = nil
	if !errors.As(err, &unrepErr) || unrepErr.Limit != "cycle" {
		t.Fatalf("Build(cycle) err = %#v, want UnrepresentableGraphError(Limit=cycle)", err)
	}
}

func TestBuildSelectionAppendChunkOrderBloomLimitsAndSplitGenerations(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-selection",
		"REQ-commit-graph-selection-append",
		"REQ-commit-graph-level",
		"REQ-commit-graph-corrected-date",
		"REQ-commit-graph-write-generation",
		"REQ-commit-graph-write-split-generation",
		"REQ-commit-graph-write-chunks",
		"REQ-commit-graph-write-bloom",
		"REQ-commit-graph-bloom-limit",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 1000, nil, commitSpecOpts{files: map[string]string{"ascii.txt": "1"}})
	// Raw commit with duplicate ordered parent [c1, c1] to prove parent order/multiplicity preservation!
	tr2 := buildTree(t, store, map[string]string{"ascii.txt": "2", "héllo.txt": "utf8"})
	cDupParent := makeRawCommit(t, store, tr2.ID(), []object.ID{c1.ID(), c1.ID()}, 2000, 2000, "dup parent\n")

	// Annotated tag pointing to cDupParent, plus a non-commit blob ID for SelectReachable.
	tag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  cDupParent,
		Name:    "v1.0",
		Tagger:  opt.Of(testIdentity("Tagger", 2500)),
		Message: object.NewStringContent("release v1.0\n"),
	})
	if err != nil {
		t.Fatalf("NewTag: %v", err)
	}
	store.putWire(t, tag)
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("raw blob"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	store.putWire(t, blob)

	// SelectReachable peels tag -> cDupParent, closes parent c1, and ignores non-commit blob!
	reachOpts := commitgraph.DefaultWriteOptions()
	reachOpts.Selection = commitgraph.SelectReachable
	reachOpts.Commits = []object.ID{tag.ID(), blob.ID()}
	reachOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	reachOpts.BloomHashVersion = commitgraph.BloomVersion1
	resV1, err := commitgraph.Build(ctx, store, nil, reachOpts)
	if err != nil {
		t.Fatalf("Build(SelectReachable v1): %v", err)
	}
	if resV1.File.NumCommits() != 2 {
		t.Fatalf("NumCommits = %d, want 2", resV1.File.NumCommits())
	}
	dupPos, _ := resV1.File.Lookup(cDupParent.ID())
	dupRec, _ := resV1.File.Record(dupPos)
	if len(dupRec.ParentPositions) != 2 || dupRec.ParentPositions[0] != dupRec.ParentPositions[1] {
		t.Fatalf("duplicate ordered parents were not preserved: %v", dupRec.ParentPositions)
	}

	// Verify canonical chunk order: OIDF, OIDL, CDAT, GDA2, BIDX, BDAT.
	var gotChunkIDs []uint32
	for _, sp := range resV1.File.Chunks() {
		gotChunkIDs = append(gotChunkIDs, sp.ID)
	}
	wantChunkIDs := []uint32{
		commitgraph.ChunkOIDFanout,
		commitgraph.ChunkOIDLookup,
		commitgraph.ChunkCommitData,
		commitgraph.ChunkGenerationData,
		commitgraph.ChunkBloomIndexes,
		commitgraph.ChunkBloomData,
	}
	if !slices.Equal(gotChunkIDs, wantChunkIDs) {
		t.Fatalf("chunk order = %x, want %x", gotChunkIDs, wantChunkIDs)
	}

	// Upgrade v1 -> v2 passing resV1.File as existing Source:
	// c1 (ASCII-only tree) reuses its existing v1 filter without opening tree diffs,
	// whereas cDupParent (contains "héllo.txt" >= 0x80) recomputes a valid v2 filter!
	upOpts := commitgraph.DefaultWriteOptions()
	upOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	upOpts.BloomHashVersion = commitgraph.BloomVersion2
	resV2, err := commitgraph.Build(ctx, store, resV1.File, upOpts)
	if err != nil {
		t.Fatalf("Build(v1->v2 upgrade): %v", err)
	}
	posDupV2, _ := resV2.File.Lookup(cDupParent.ID())
	bfDupV2, ok := resV2.File.BloomFilterFor(posDupV2)
	if !ok || bfDupV2.QueryPath("héllo.txt") != commitgraph.BloomMaybe {
		t.Fatalf("upgraded v2 filter failed high-bit path query: ok=%v", ok)
	}

	// MaxNewFilters cap: with 3 commits under SelectReachable, MaxNewFilters=1 computes exactly 1 filter
	// (smallest generation = c1) and leaves remaining 2 commits as 0-byte uncomputed filters!
	c3 := makeCommit(t, store, 3000, []object.Commit{cDupParent}, commitSpecOpts{files: map[string]string{"new.txt": "3"}})
	capOpts := commitgraph.DefaultWriteOptions()
	capOpts.Selection = commitgraph.SelectReachable
	capOpts.Commits = []object.ID{c3.ID()}
	capOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	capOpts.MaxNewFilters = 1
	resCap, err := commitgraph.Build(ctx, store, nil, capOpts)
	if err != nil {
		t.Fatalf("Build(MaxNewFilters=1): %v", err)
	}
	posC1Cap, _ := resCap.File.Lookup(c1.ID())
	bfC1Cap, ok := resCap.File.BloomFilterFor(posC1Cap)
	if !ok || bfC1Cap.IsUncomputed() {
		t.Fatalf("lowest-generation commit c1 should have received the single allowed Bloom filter")
	}
	posC3Cap, _ := resCap.File.Lookup(c3.ID())
	bfC3Cap, _ := resCap.File.BloomFilterFor(posC3Cap)
	if !bfC3Cap.IsUncomputed() {
		t.Fatalf("capped commit c3 must be 0-byte uncomputed filter, got %x", bfC3Cap.Bytes())
	}

	// Split generation rule + Append newest-layer rule:
	// Base layer 0 built WITHOUT GDA2 (c1).
	s0Opts := commitgraph.DefaultWriteOptions()
	s0Opts.Selection = commitgraph.SelectCommits
	s0Opts.Commits = []object.ID{c1.ID()}
	s0Opts.Split = commitgraph.SplitNoMerge
	s0Opts.DisableGenerationData = true
	s0, err := commitgraph.BuildSplit(ctx, store, nil, s0Opts)
	if err != nil {
		t.Fatalf("BuildSplit(s0 no GDA2): %v", err)
	}
	if s0.NewLayer.HasGenerationData() {
		t.Fatalf("expected s0 without GDA2")
	}

	// SplitNoMerge onto s0 (retained tip lacks GDA2): s1 MUST omit GDA2 even with DisableGenerationData=false!
	s1Opts := commitgraph.DefaultWriteOptions()
	s1Opts.Selection = commitgraph.SelectCommits
	s1Opts.Commits = []object.ID{cDupParent.ID()}
	s1Opts.Split = commitgraph.SplitNoMerge
	s1, err := commitgraph.BuildSplit(ctx, store, []commitgraph.LayerInput{
		{File: s0.NewLayer, Location: "s0", Local: true},
	}, s1Opts)
	if err != nil {
		t.Fatalf("BuildSplit(s1 onto v1 tip): %v", err)
	}
	if s1.NewLayer.HasGenerationData() {
		t.Fatalf("split layer built onto v1 base tip MUST omit GDA2")
	}

	// SplitNoMerge with Append=true selecting only c3 onto [s0, s1]:
	// Append unions newest existing layer s1 (cDupParent), while retaining [s0, s1].
	// Wait: if we instead use SplitMerge with X=10 so s1 merges, Append ensures s1's commits stay selected
	// even if we pass an unrelated root commit cOther!
	cOther := makeCommit(t, store, 4000, nil, commitSpecOpts{files: map[string]string{"o.txt": "o"}})
	s2Opts := commitgraph.DefaultWriteOptions()
	s2Opts.Selection = commitgraph.SelectCommits
	s2Opts.Commits = []object.ID{cOther.ID()}
	s2Opts.Append = true
	s2Opts.Split = commitgraph.SplitReplace // merges all local layers -> RetainedCount=0 -> writes GDA2!
	s2, err := commitgraph.BuildSplit(ctx, store, []commitgraph.LayerInput{
		{File: s0.NewLayer, Location: "s0", Local: true},
		{File: s1.NewLayer, Location: "s1", Local: true},
	}, s2Opts)
	if err != nil {
		t.Fatalf("BuildSplit(s2 replace+append): %v", err)
	}
	if !s2.NewLayer.HasGenerationData() {
		t.Fatalf("SplitReplace merging all local layers (RetainedCount==0) MUST write GDA2")
	}
	for _, wantID := range []object.ID{c1.ID(), cDupParent.ID(), cOther.ID()} {
		if _, ok := s2.Chain.Lookup(wantID); !ok {
			t.Fatalf("SplitReplace+Append missing commit %s", wantID)
		}
	}

	// Unverified existingFile with forged 0x00 Bloom filter reused by Build (and unverified
	// retained base layer in BuildSplit) MUST NOT mark the output provenance-verified!
	forgeStore := newMemStore(object.SHA1)
	fRoot := makeCommit(t, forgeStore, 100, nil, commitSpecOpts{files: map[string]string{"secret.txt": "v1"}})
	fTip := makeCommit(t, forgeStore, 200, []object.Commit{fRoot}, commitSpecOpts{files: map[string]string{"secret.txt": "v2"}})

	fbOpts := commitgraph.DefaultWriteOptions()
	fbOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	cleanBuild, err := commitgraph.Build(ctx, forgeStore, nil, fbOpts)
	if err != nil {
		t.Fatalf("Build(clean): %v", err)
	}
	forgedExistingBytes := bytes.Clone(cleanBuild.Bytes)
	bdatOff, bdatLen, ok := findChunkPayloadRange(cleanBuild.File, commitgraph.ChunkBloomData)
	if !ok {
		t.Fatal("missing BDAT chunk")
	}
	for i := bdatOff + 12; i < bdatOff+bdatLen; i++ {
		forgedExistingBytes[i] = 0x00 // forge empty-change sentinel on fTip!
	}
	forgedExistingBytes = recomputeTrailer(t, object.SHA1, forgedExistingBytes)
	unverifiedExisting, err := commitgraph.OpenFileAt(object.SHA1, forgedExistingBytes, "unverified-existing")
	if err != nil {
		t.Fatalf("OpenFileAt(forgedExistingBytes): %v", err)
	}

	rebuiltFromForged, err := commitgraph.Build(ctx, forgeStore, unverifiedExisting, fbOpts)
	if err != nil {
		t.Fatalf("Build(reusing unverified existing): %v", err)
	}
	verReaderOpts := commitgraph.DefaultReaderOptions()
	verReaderOpts.Trust = commitgraph.TrustVerified
	rOverRebuilt, err := commitgraph.WrapReader(forgeStore, rebuiltFromForged.File, verReaderOpts)
	if err != nil {
		t.Fatalf("WrapReader(rebuiltFromForged): %v", err)
	}
	if may, err := rOverRebuilt.MayContainChangedPath(ctx, fTip.ID(), "secret.txt"); err != nil || !may {
		t.Fatalf("Build reusing unverified forged BDAT marked File verified: MayContainChangedPath = (%v, %v), want (true, nil)", may, err)
	}

	// BuildSplit retaining an unverified base layer (with forged parent or Bloom) also leaves provenance unverified!
	fChild := makeCommit(t, forgeStore, 300, []object.Commit{fTip}, commitSpecOpts{files: map[string]string{"child.txt": "v3"}})
	// Mutate fTip's stored committer time in unverifiedExisting so it is a 0-base layer we can retain:
	forgedBaseBytes := bytes.Clone(forgedExistingBytes)
	cdatOff, _, _ := findChunkPayloadRange(unverifiedExisting, commitgraph.ChunkCommitData)
	// Corrupt record 0's low committer time word +1 and recompute trailer.
	curWordT := binary.BigEndian.Uint32(forgedBaseBytes[cdatOff+32 : cdatOff+36])
	binary.BigEndian.PutUint32(forgedBaseBytes[cdatOff+32:cdatOff+36], curWordT+1)
	forgedBaseBytes = recomputeTrailer(t, object.SHA1, forgedBaseBytes)
	unverifiedBaseLayer, err := commitgraph.OpenFileAt(object.SHA1, forgedBaseBytes, "unverified-base")
	if err != nil {
		t.Fatalf("OpenFileAt(unverifiedBaseLayer): %v", err)
	}
	spChildOpts := commitgraph.DefaultWriteOptions()
	spChildOpts.Selection = commitgraph.SelectCommits
	spChildOpts.Commits = []object.ID{fChild.ID()}
	spChildOpts.Split = commitgraph.SplitNoMerge
	spChildOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	splitOverUnverified, err := commitgraph.BuildSplit(ctx, forgeStore, []commitgraph.LayerInput{
		{File: unverifiedBaseLayer, Location: "unverified-base", Local: false},
	}, spChildOpts)
	if err != nil {
		t.Fatalf("BuildSplit(over unverified base): %v", err)
	}
	rOverSplit, err := commitgraph.WrapReader(forgeStore, splitOverUnverified.Chain, verReaderOpts)
	if err != nil {
		t.Fatalf("WrapReader(splitOverUnverified): %v", err)
	}
	if may, err := rOverSplit.MayContainChangedPath(ctx, fTip.ID(), "secret.txt"); err != nil || !may {
		t.Fatalf("BuildSplit retaining unverified base marked Chain verified: MayContainChangedPath = (%v, %v), want (true, nil)", may, err)
	}
}

func TestBuildAndTraversalEquivalenceRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-level",
		"REQ-commit-graph-corrected-date",
		"REQ-commit-graph-write-generation",
		"REQ-commit-graph-write-split",
		"REQ-commit-graph-fields",
		"REQ-commit-graph-generation-use",
		"REQ-commit-graph-bloom-safe",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		format := object.SHA1
		if rapid.Bool().Draw(rt, "sha256") {
			format = object.SHA256
		}
		store := newMemStore(format)

		nCommits := rapid.IntRange(3, 14).Draw(rt, "nCommits")
		commits := make([]object.Commit, 0, nCommits)
		files := map[string]string{"a/one.txt": "0", "b/two.txt": "0"}
		pathsPool := []string{"a/one.txt", "b/two.txt", "c/three.txt", "root.txt"}

		for i := range nCommits {
			var parents []object.Commit
			if i > 0 {
				pCount := rapid.IntRange(0, min(3, i)).Draw(rt, "pCount")
				chosen := make(map[object.ID]bool)
				for range pCount {
					idx := rapid.IntRange(0, i-1).Draw(rt, "parentIdx")
					pid := commits[idx].ID()
					if !chosen[pid] {
						chosen[pid] = true
						parents = append(parents, commits[idx])
					}
				}
			}
			// Skewed timestamps (including clock regressions where child < parent) exercise corrected dates!
			sec := rapid.Int64Range(100, 10_000).Draw(rt, "committerSec")
			curFiles := make(map[string]string, len(files))
			for k, v := range files {
				curFiles[k] = v
			}
			touched := pathsPool[rapid.IntRange(0, len(pathsPool)-1).Draw(rt, "touchedPath")]
			if rapid.Bool().Draw(rt, "modifyFile") {
				curFiles[touched] = string(rune('A' + (i % 26)))
			}
			files = curFiles
			commits = append(commits, makeCommit(t, store, sec, parents, commitSpecOpts{
				message: "dag-node-" + string(rune('a'+i)) + "\n",
				files:   curFiles,
			}))
		}

		// Build either standalone or 2-step split chain with Bloom enabled.
		wOpts := commitgraph.DefaultWriteOptions()
		wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
		var src commitgraph.Source
		if rapid.Bool().Draw(rt, "splitMode") && nCommits >= 4 {
			mid := nCommits / 2
			s0Opts := wOpts
			s0Opts.Selection = commitgraph.SelectCommits
			for i := range mid {
				s0Opts.Commits = append(s0Opts.Commits, commits[i].ID())
			}
			s0Opts.Split = commitgraph.SplitNoMerge
			s0, err := commitgraph.BuildSplit(ctx, store, nil, s0Opts)
			if err != nil {
				rt.Fatalf("BuildSplit(s0): %v", err)
			}
			s1Opts := wOpts
			s1Opts.Split = rapid.SampledFrom([]commitgraph.SplitMode{
				commitgraph.SplitMerge,
				commitgraph.SplitNoMerge,
				commitgraph.SplitReplace,
			}).Draw(rt, "splitKind")
			s1, err := commitgraph.BuildSplit(ctx, store, []commitgraph.LayerInput{
				{File: s0.NewLayer, Location: "s0", Local: true},
			}, s1Opts)
			if err != nil {
				rt.Fatalf("BuildSplit(s1): %v", err)
			}
			src = s1.Chain
		} else {
			res, err := commitgraph.Build(ctx, store, nil, wOpts)
			if err != nil {
				rt.Fatalf("Build: %v", err)
			}
			src = res.File
		}

		accel, err := commitgraph.WrapReader(store, src, commitgraph.DefaultReaderOptions())
		if err != nil {
			rt.Fatalf("WrapReader: %v", err)
		}

		aIdx := rapid.IntRange(0, nCommits-1).Draw(rt, "aIdx")
		bIdx := rapid.IntRange(0, nCommits-1).Draw(rt, "bIdx")
		plainA := commits[aIdx]
		plainB := commits[bIdx]
		accelAObj, _ := accel.Object(ctx, plainA.ID())
		accelBObj, _ := accel.Object(ctx, plainB.ID())
		accelA := accelAObj.(object.Commit)
		accelB := accelBObj.(object.Commit)

		// 1. IsAncestor equivalence.
		ancPlain, err := revision.IsAncestor(ctx, plainA, plainB)
		if err != nil {
			rt.Fatalf("plain IsAncestor: %v", err)
		}
		ancAccel, err := revision.IsAncestor(ctx, accelA, accelB)
		if err != nil {
			rt.Fatalf("accel IsAncestor: %v", err)
		}
		if ancPlain.IsAncestor != ancAccel.IsAncestor || ancPlain.Shallow != ancAccel.Shallow || !slices.Equal(ancPlain.PromisedCuts, ancAccel.PromisedCuts) {
			rt.Fatalf("IsAncestor(%d, %d) mismatch: plain=%+v accel=%+v", aIdx, bIdx, ancPlain, ancAccel)
		}

		// 2. MergeBases equivalence.
		mbPlain, err := revision.MergeBases(ctx, plainA, plainB)
		if err != nil {
			rt.Fatalf("plain MergeBases: %v", err)
		}
		mbAccel, err := revision.MergeBases(ctx, accelA, accelB)
		if err != nil {
			rt.Fatalf("accel MergeBases: %v", err)
		}
		if len(mbPlain.Bases) != len(mbAccel.Bases) {
			rt.Fatalf("MergeBases count mismatch: plain=%d accel=%d", len(mbPlain.Bases), len(mbAccel.Bases))
		}
		for i := range mbPlain.Bases {
			if mbPlain.Bases[i].ID() != mbAccel.Bases[i].ID() {
				rt.Fatalf("MergeBases[%d] mismatch: %s != %s", i, mbPlain.Bases[i].ID(), mbAccel.Bases[i].ID())
			}
		}

		// 3. Revision walk equivalence (full topological/date walk).
		walkPlain, _, err := revision.Collect(ctx, revision.WalkDefinition{
			Starts: []object.Commit{plainB},
		})
		if err != nil {
			rt.Fatalf("plain Collect: %v", err)
		}
		walkAccel, _, err := revision.Collect(ctx, revision.WalkDefinition{
			Starts: []object.Commit{accelB},
		})
		if err != nil {
			rt.Fatalf("accel Collect: %v", err)
		}
		if len(walkPlain) != len(walkAccel) {
			rt.Fatalf("Collect len mismatch: plain=%d accel=%d", len(walkPlain), len(walkAccel))
		}
		for i := range walkPlain {
			if walkPlain[i].Commit.ID() != walkAccel[i].Commit.ID() {
				rt.Fatalf("Collect[%d] mismatch: %s != %s", i, walkPlain[i].Commit.ID(), walkAccel[i].Commit.ID())
			}
		}
	})
}

type stubScannerOnly struct {
	refs []reference.Ref
	err  error
}

func (s stubScannerOnly) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.err != nil {
		return s.err
	}
	sorted := slices.Clone(s.refs)
	slices.SortFunc(sorted, func(a, b reference.Ref) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, r := range sorted {
		if prefix != "" && !strings.HasPrefix(r.Name, prefix) {
			continue
		}
		if err := fn(r); err != nil {
			return err
		}
	}
	return nil
}

type stubScannerAndReader struct {
	stubScannerOnly
}

func (s stubScannerAndReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	for _, r := range s.refs {
		if r.Name == name.String() {
			if r.Broken {
				return reference.Value{}, &reference.CorruptError{Location: r.Name, Detail: r.BrokenDetail}
			}
			return r.Value, nil
		}
	}
	return reference.Value{}, &reference.NotExistError{Name: name}
}

func TestCollectReachableTips(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-selection",
		"REQ-replace-graph-write",
	)
	ctx := context.Background()

	store := newMemStore(object.SHA1)
	tr1 := buildTree(t, store, map[string]string{"a.txt": "1\n"})
	c1Ident := testIdentity("Author", 1000)
	c1, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr1,
		Author:    c1Ident,
		Committer: c1Ident,
		Message:   object.NewStringContent("c1\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store.putWire(t, c1)

	c2Ident := testIdentity("Author", 2000)
	c2, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr1,
		Parents:   []object.Commit{c1},
		Author:    c2Ident,
		Committer: c2Ident,
		Message:   object.NewStringContent("c2\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store.putWire(t, c2)

	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("raw-blob\n"))
	store.putWire(t, blob)

	tagInner, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  c2,
		Name:    "inner",
		Tagger:  opt.Of(c2Ident),
		Message: object.NewStringContent("inner\n"),
	})
	store.putWire(t, tagInner)
	tagOuter, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  tagInner,
		Name:    "outer",
		Tagger:  opt.Of(c2Ident),
		Message: object.NewStringContent("outer\n"),
	})
	store.putWire(t, tagOuter)
	tagReplBlob, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  blob,
		Name:    "outer",
		Tagger:  opt.Of(c2Ident),
		Message: object.NewStringContent("replacement to blob\n"),
	})
	store.putWire(t, tagReplBlob)

	cycID, _ := object.ParseID(object.SHA1, strings.Repeat("b", 40))
	store.putRawBytes(t, cycID, object.KindTag, []byte(fmt.Sprintf("object %s\ntype tag\ntag self\n\nself\n", cycID)))

	promisedID, _ := object.ParseID(object.SHA1, strings.Repeat("c", 40))
	store.markPromised(promisedID, "origin")
	missingID, _ := object.ParseID(object.SHA1, strings.Repeat("d", 40))
	nullID, _ := object.SHA1.NullID()

	refs := []reference.Ref{
		{Name: "HEAD", ValidName: reference.MustNewName("HEAD"), Value: reference.MustSymbolic(reference.MustNewName("refs/heads/alias"))},
		{Name: "refs/blobs/b", ValidName: reference.MustNewName("refs/blobs/b"), Value: reference.MustDirect(blob.ID())},
		{Name: "refs/heads/alias", ValidName: reference.MustNewName("refs/heads/alias"), Value: reference.MustSymbolic(reference.MustNewName("refs/heads/main"))},
		{Name: "refs/heads/broken", Broken: true, BrokenDetail: "bad hex"},
		{Name: "refs/heads/cyc-a", ValidName: reference.MustNewName("refs/heads/cyc-a"), Value: reference.MustSymbolic(reference.MustNewName("refs/heads/cyc-b"))},
		{Name: "refs/heads/cyc-b", ValidName: reference.MustNewName("refs/heads/cyc-b"), Value: reference.MustSymbolic(reference.MustNewName("refs/heads/cyc-a"))},
		{Name: "refs/heads/dangling", ValidName: reference.MustNewName("refs/heads/dangling"), Value: reference.MustDirect(missingID)},
		{Name: "refs/heads/main", ValidName: reference.MustNewName("refs/heads/main"), Value: reference.MustDirect(c1.ID())},
		{Name: "refs/heads/null", ValidName: reference.MustNewName("refs/heads/null"), Value: reference.Value{}},
		{Name: "refs/heads/promised", ValidName: reference.MustNewName("refs/heads/promised"), Value: reference.MustDirect(promisedID)},
		{Name: "refs/heads/unborn-sym", ValidName: reference.MustNewName("refs/heads/unborn-sym"), Value: reference.MustSymbolic(reference.MustNewName("refs/heads/unborn"))},
		{Name: "refs/tags/cyc", ValidName: reference.MustNewName("refs/tags/cyc"), Value: reference.MustDirect(cycID)},
		{Name: "refs/tags/v1", ValidName: reference.MustNewName("refs/tags/v1"), Value: reference.MustDirect(tagOuter.ID())},
		{Name: "refs/trees/t", ValidName: reference.MustNewName("refs/trees/t"), Value: reference.MustDirect(tr1.ID())},
	}
	_ = nullID

	// Nil ctx panics; nil refs / nil objs return CapabilityUnavailableError; cancelled ctx returns context.Canceled.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil ctx in CollectReachableTips")
			}
		}()
		_, _ = commitgraph.CollectReachableTips(nil, stubScannerOnly{refs: refs}, store) //nolint:staticcheck // intentional nil-context panic check
	}()
	if _, err := commitgraph.CollectReachableTips(ctx, nil, store); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("CollectReachableTips(nil refs) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := commitgraph.CollectReachableTips(ctx, stubScannerOnly{refs: refs}, nil); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("CollectReachableTips(nil objs) = %v, want ErrCapabilityUnavailable", err)
	}
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := commitgraph.CollectReachableTips(cancelledCtx, stubScannerOnly{refs: refs}, store); !errors.Is(err, context.Canceled) {
		t.Fatalf("CollectReachableTips(cancelled) = %v, want context.Canceled", err)
	}

	// Decorate store with promisor Fetcher (must NOT be called) and replacement overlay (must be unwrapped).
	fetchCalled := false
	promStore := promisor.NewReader(store, promisor.FetcherFunc(func(_ context.Context, _ ...object.ID) error {
		fetchCalled = true
		return errors.New("unexpected fetch during CollectReachableTips")
	}))
	replMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: tagOuter.ID(),
		TargetID:   tagReplBlob.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	replReader, err := replace.NewReader(promStore, replMap)
	if err != nil {
		t.Fatal(err)
	}

	// Both Scanner+Reader and pure Scanner resolve symbolic refs and peel authoritative tags identically!
	for _, sc := range []reference.Scanner{
		stubScannerAndReader{stubScannerOnly{refs: refs}},
		stubScannerOnly{refs: refs},
	} {
		tips, err := commitgraph.CollectReachableTips(ctx, sc, replReader)
		if err != nil {
			t.Fatalf("CollectReachableTips(%T): %v", sc, err)
		}
		if fetchCalled {
			t.Fatal("CollectReachableTips invoked promisor Fetcher")
		}
		if !slices.Equal(tips, []object.ID{c1.ID(), c2.ID()}) {
			t.Fatalf("CollectReachableTips(%T) = %v, want [%s, %s]", sc, tips, c1.ID(), c2.ID())
		}
	}

	// Corrupt object and storage failure errors propagate rather than being skipped.
	corruptID, _ := object.ParseID(object.SHA1, strings.Repeat("f", 40))
	store.injectFailure(corruptID, &object.CorruptError{ID: corruptID, Detail: "corrupt tip"})
	if _, err := commitgraph.CollectReachableTips(ctx, stubScannerOnly{
		refs: []reference.Ref{{Name: "refs/heads/bad", ValidName: reference.MustNewName("refs/heads/bad"), Value: reference.MustDirect(corruptID)}},
	}, store); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("CollectReachableTips(corrupt object) = %v, want ErrCorrupt", err)
	}
	if _, err := commitgraph.CollectReachableTips(ctx, stubScannerOnly{
		err: &object.StorageFailureError{Cause: errors.New("io")},
	}, store); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("CollectReachableTips(scanner storage error) = %v, want ErrStorageFailure", err)
	}
}
