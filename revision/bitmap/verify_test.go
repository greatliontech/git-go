package bitmap_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestVerifyBytesAndVerifySets(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-verify",
		"REQ-bitmap-verify-sets",
		"REQ-bitmap-verify-success",
		"REQ-bitmap-truthful",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 100, nil, map[string]string{"a.txt": "alpha"}, "c1\n")
	c2 := makeCommit(t, store, 200, []object.Commit{c1}, map[string]string{"a.txt": "alpha", "b.txt": "beta"}, "c2\n")
	unreferencedBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("unreferenced"))
	store.putWire(t, unreferencedBlob)

	_, space := buildPackIndexAndSpace(t, object.SHA1, store.allIDs(), 0x81)

	compiler := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	wOpts := bitmap.DefaultWriteOptions()
	wOpts.Selection = bitmap.SelectExplicit
	wOpts.SelectedCommits = []object.ID{c2.ID()}
	wOpts.WriteHashCache = false
	wOpts.RegexCompiler = compiler
	wOpts.References = []bitmap.ReferenceTip{{Name: "refs/heads/main", TargetID: c1.ID()}}
	wOpts.PseudoMergeGroups = []bitmap.PseudoMergeGroup{
		{
			Name:           "heads",
			Pattern:        "refs/heads/",
			Decay:          1,
			SampleRate:     1,
			StableCutoff:   500,
			UnstableCutoff: 500,
			MaxMerges:      8,
			StableSize:     8,
		},
	}

	built, err := bitmap.Build(ctx, store, space, wOpts)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Clean structural and set verification.
	cleanRep, err := bitmap.VerifySets(ctx, built.Family, store)
	if err != nil {
		t.Fatalf("VerifySets(clean): %v", err)
	}
	if cleanRep.Absent || !cleanRep.Clean() {
		t.Fatalf("expected clean report, got %+v", cleanRep)
	}

	// 2. Absent bitmap source returns Absent=true, Clean=true.
	absentRep, err := bitmap.VerifySets(ctx, bitmap.SourceFunc(func(context.Context) (*bitmap.Family, error) {
		return nil, nil
	}), store)
	if err != nil {
		t.Fatal(err)
	}
	if !absentRep.Absent || !absentRep.Clean() {
		t.Fatalf("expected Absent=true Clean=true, got %+v", absentRep)
	}

	// 3. VerifyBytes collects multiple structural findings in one pass (bad trailer + bad association).
	damaged := bytes.Clone(built.Bytes)
	damaged[12] ^= 0xff // corrupt association checksum without updating trailer -> BOTH findings!
	structRep, err := bitmap.VerifyBytes(space, damaged, "pack.bitmap")
	if err != nil {
		t.Fatal(err)
	}
	if structRep.Clean() || len(structRep.Findings) < 2 {
		t.Fatalf("expected >= 2 structural findings, got %+v", structRep.Findings)
	}

	// 4. VerifyBytesAgainstObjects detects missing reachable ID and spurious ID on ordinary entry!
	origEnt, _ := built.File.Entry(0)
	ws := bitmap.FromEWAH(origEnt.Payload)
	c1Bit, _ := space.BitPosition(c1.ID())
	spuriousBit, _ := space.BitPosition(unreferencedBlob.ID())
	ws.Unset(c1Bit)     // missing reachable ancestor c1
	ws.Set(spuriousBit) // spurious unreferencedBlob
	badBM, err := ws.ToEWAH()
	if err != nil {
		t.Fatal(err)
	}

	// Build a standalone non-pseudo-merge bitmap so we can replace entry 0 cleanly.
	plainOpts := bitmap.DefaultWriteOptions()
	plainOpts.Selection = bitmap.SelectExplicit
	plainOpts.SelectedCommits = []object.ID{c2.ID()}
	plainOpts.WriteHashCache = false
	plainBuilt, err := bitmap.Build(ctx, store, space, plainOpts)
	if err != nil {
		t.Fatal(err)
	}
	pEnt, _ := plainBuilt.File.Entry(0)
	var badSetBuf bytes.Buffer
	badSetBuf.Write(plainBuilt.Bytes[:pEnt.Offset+6])
	badSetBuf.Write(badBM.Encode())
	badSetBuf.Write(make([]byte, object.SHA1.RawSize()))
	badSetBytes := recomputeBitmapTrailer(t, object.SHA1, badSetBuf.Bytes())

	objRep, err := bitmap.VerifyBytesAgainstObjects(ctx, space, badSetBytes, "badset.bitmap", store)
	if err != nil {
		t.Fatalf("VerifyBytesAgainstObjects: %v", err)
	}
	if objRep.Clean() {
		t.Fatal("expected reachability mismatch finding")
	}
	foundMismatch := false
	for _, fd := range objRep.Findings {
		if fd.Kind == bitmap.FindingReachabilityMismatch &&
			fd.CommitID == c2.ID() &&
			slices.Contains(fd.MissingIDs, c1.ID()) &&
			slices.Contains(fd.SpuriousIDs, unreferencedBlob.ID()) {
			foundMismatch = true
		}
	}
	if !foundMismatch {
		t.Fatalf("expected FindingReachabilityMismatch naming c2 with missing=%s and spurious=%s, got %+v", c1.ID(), unreferencedBlob.ID(), objRep.Findings)
	}
}

func TestVerifyIncrementalMIDXLayerAndChainAgainstObjects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	incStore := newMemStore(object.SHA1)
	baseCommit := makeCommit(t, incStore, 100, nil, map[string]string{"base.txt": "base"}, "base\n")
	baseIDs := incStore.allIDs()

	tipCommit := makeCommit(t, incStore, 200, []object.Commit{baseCommit}, map[string]string{"base.txt": "base", "tip.txt": "tip"}, "tip\n")
	tipOnlyIDs := incStore.allIDs()[len(baseIDs):]

	var l0Entries []midx.Entry
	for i, id := range baseIDs {
		l0Entries = append(l0Entries, midx.Entry{ID: id, PackIndex: 0, Offset: uint64(64 + i*64)})
	}
	l0MIDX, l0Rev := buildMIDXLayerWithChunks(t, object.SHA1, []string{"pack-base.idx"}, l0Entries, 0, 0, true, true, true)
	l0Space, err := bitmap.NewMIDXPositionSpace(l0MIDX, l0Rev)
	if err != nil {
		t.Fatal(err)
	}
	l0Opts := bitmap.DefaultWriteOptions()
	l0Opts.Selection = bitmap.SelectExplicit
	l0Opts.SelectedCommits = []object.ID{baseCommit.ID()}
	l0Opts.WriteHashCache = false
	l0Built, err := bitmap.Build(ctx, incStore, l0Space, l0Opts)
	if err != nil {
		t.Fatal(err)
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
	l1Opts := bitmap.DefaultWriteOptions()
	l1Opts.Selection = bitmap.SelectExplicit
	l1Opts.SelectedCommits = []object.ID{tipCommit.ID()}
	l1Opts.BaseFamily = l0Built.Family
	l1Opts.WriteHashCache = false
	l1Built, err := bitmap.Build(ctx, incStore, chainSpace, l1Opts)
	if err != nil {
		t.Fatal(err)
	}

	// Direct VerifyChainBytes preflight, clean 2-layer verification, and cross-layer non-commit base-bit detection.
	if _, err := bitmap.VerifyChainBytes(nil, [][]byte{l0Built.Bytes}, nil); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("VerifyChainBytes(nil space) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := bitmap.VerifyChainBytes(chainSpace, [][]byte{l0Built.Bytes}, []string{"l0.bitmap"}); !errors.Is(err, bitmap.ErrInvalidOptions) {
		t.Fatalf("VerifyChainBytes(wrong layer count) = %v, want ErrInvalidOptions", err)
	}
	cleanStructChainRep, err := bitmap.VerifyChainBytes(
		chainSpace,
		[][]byte{l0Built.Bytes, l1Built.Bytes},
		[]string{"l0.bitmap", "l1.bitmap"},
	)
	if err != nil || !cleanStructChainRep.Clean() || !slices.Equal(cleanStructChainRep.ExaminedFiles, []string{"l0.bitmap", "l1.bitmap"}) {
		t.Fatalf("VerifyChainBytes(clean) = (%+v, %v)", cleanStructChainRep, err)
	}

	// Corrupt tip entry 0's commitIdxPos to point to a non-commit base-layer object (< BaseObjects)
	// and verify VerifyChainBytes reports FindingInvalidEntry via cross-layer commit-bit validation!
	var nonCommitBaseIdxPos uint32
	foundNonCommitBase := false
	for idxPos := uint32(0); idxPos < uint32(len(baseIDs)); idxPos++ {
		id, ok := chainSpace.IDAtIndex(idxPos)
		if ok && id != baseCommit.ID() {
			nonCommitBaseIdxPos = idxPos
			foundNonCommitBase = true
			break
		}
	}
	if !foundNonCommitBase {
		t.Fatal("expected non-commit object in base MIDX layer")
	}
	tipEnt0, err := l1Built.File.Entry(0)
	if err != nil {
		t.Fatal(err)
	}
	badCrossLayerTip := bytes.Clone(l1Built.Bytes)
	binary.BigEndian.PutUint32(badCrossLayerTip[tipEnt0.Offset:tipEnt0.Offset+4], nonCommitBaseIdxPos)
	badCrossLayerTip = recomputeBitmapTrailer(t, object.SHA1, badCrossLayerTip)
	crossRep, err := bitmap.VerifyChainBytes(
		chainSpace,
		[][]byte{l0Built.Bytes, badCrossLayerTip},
		[]string{"l0.bitmap", "l1.bitmap"},
	)
	if err != nil || crossRep.Clean() {
		t.Fatalf("VerifyChainBytes(cross-layer non-commit base bit) = (%+v, %v), want finding", crossRep, err)
	}
	sawCrossInvalidEntry := false
	for _, fd := range crossRep.Findings {
		if fd.Kind == bitmap.FindingInvalidEntry && fd.Location == "l1.bitmap" {
			sawCrossInvalidEntry = true
		}
	}
	if !sawCrossInvalidEntry {
		t.Fatalf("expected FindingInvalidEntry on l1.bitmap from VerifyChainBytes, got %+v", crossRep.Findings)
	}

	// Clean 2-layer VerifyBytesAgainstObjects and VerifyChainBytesAgainstObjects must pass.
	cleanTipRep, err := bitmap.VerifyBytesAgainstObjects(ctx, chainSpace, l1Built.Bytes, "l1.bitmap", incStore)
	if err != nil || !cleanTipRep.Clean() {
		t.Fatalf("VerifyBytesAgainstObjects(clean 2-layer tip) = (%+v, %v)", cleanTipRep, err)
	}
	cleanChainRep, err := bitmap.VerifyChainBytesAgainstObjects(
		ctx,
		chainSpace,
		[][]byte{l0Built.Bytes, l1Built.Bytes},
		[]string{"l0.bitmap", "l1.bitmap"},
		incStore,
	)
	if err != nil || !cleanChainRep.Clean() {
		t.Fatalf("VerifyChainBytesAgainstObjects(clean) = (%+v, %v)", cleanChainRep, err)
	}

	// Tamper with tip entry 0 by dropping baseCommit's bit (< BaseObjects) and recomputing trailer!
	tipEnt, err := l1Built.File.Entry(0)
	if err != nil {
		t.Fatal(err)
	}
	baseBit, _ := chainSpace.BitPosition(baseCommit.ID())
	ws := bitmap.FromEWAH(tipEnt.Payload)
	ws.Unset(baseBit)
	tamperedTipBM, err := ws.ToEWAH()
	if err != nil {
		t.Fatal(err)
	}
	var tamperedTipBuf bytes.Buffer
	tamperedTipBuf.Write(l1Built.Bytes[:tipEnt.Offset+6])
	tamperedTipBuf.Write(tamperedTipBM.Encode())
	tamperedTipBuf.Write(make([]byte, object.SHA1.RawSize()))
	tamperedTipBytes := recomputeBitmapTrailer(t, object.SHA1, tamperedTipBuf.Bytes())

	// VerifyBytesAgainstObjects MUST NOT skip object verification when space.NumLayers() > 1!
	tipRep, err := bitmap.VerifyBytesAgainstObjects(ctx, chainSpace, tamperedTipBytes, "l1.bitmap", incStore)
	if err != nil {
		t.Fatalf("VerifyBytesAgainstObjects(tampered 2-layer tip): %v", err)
	}
	sawReach := false
	for _, fd := range tipRep.Findings {
		if fd.Kind == bitmap.FindingReachabilityMismatch &&
			fd.CommitID == tipCommit.ID() &&
			slices.Contains(fd.MissingIDs, baseCommit.ID()) {
			sawReach = true
		}
	}
	if !sawReach {
		t.Fatalf("expected FindingReachabilityMismatch on 2-layer tip bitmap, got %+v", tipRep.Findings)
	}

	// Also flip a trailer byte on tamperedTipBytes and confirm VerifyChainBytesAgainstObjects reports BOTH!
	badSumAndSet := bytes.Clone(tamperedTipBytes)
	badSumAndSet[len(badSumAndSet)-1] ^= 0x01
	chainRep, err := bitmap.VerifyChainBytesAgainstObjects(
		ctx,
		chainSpace,
		[][]byte{l0Built.Bytes, badSumAndSet},
		[]string{"l0.bitmap", "l1.bitmap"},
		incStore,
	)
	if err != nil {
		t.Fatalf("VerifyChainBytesAgainstObjects(bad sum + bad set): %v", err)
	}
	var sawSum, sawChainReach bool
	for _, fd := range chainRep.Findings {
		if fd.Kind == bitmap.FindingChecksumMismatch {
			sawSum = true
		}
		if fd.Kind == bitmap.FindingReachabilityMismatch && fd.CommitID == tipCommit.ID() {
			sawChainReach = true
		}
	}
	if !sawSum || !sawChainReach {
		t.Fatalf("expected both FindingChecksumMismatch and FindingReachabilityMismatch, got %+v", chainRep.Findings)
	}
}
