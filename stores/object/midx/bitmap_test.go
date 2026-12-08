package objmidx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type builtTestPack struct {
	idxName string
	entries []pack.IndexEntry
}

func buildMIDXTestHistory(
	t testing.TB,
	ctx context.Context,
	format object.Format,
	commitsPerPack []int,
) (*objmem.Store, []object.Commit, []builtTestPack, []object.ID) {
	t.Helper()
	ms, storeErr := objmem.New(format, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	var commits []object.Commit
	var allIDs []object.ID
	var packs []builtTestPack
	seenGlobal := make(map[object.ID]bool)

	entriesByName := make(map[string]object.Entry)
	var parents []object.Commit
	commitSeq := 0

	for pIdx, count := range commitsPerPack {
		var packIDs []object.ID
		recordForPack := func(o object.Object) {
			if !seenGlobal[o.ID()] {
				seenGlobal[o.ID()] = true
				allIDs = append(allIDs, o.ID())
				packIDs = append(packIDs, o.ID())
			}
		}
		for range count {
			blob, err := object.NewBlob(ctx, format, object.NewStringContent(fmt.Sprintf("midx-blob-%d-%d", pIdx, commitSeq)))
			if err != nil {
				t.Fatal(err)
			}
			if err := ms.Persist(ctx, blob); err != nil {
				t.Fatal(err)
			}
			recordForPack(blob)
			ent, err := object.NewEntry(fmt.Sprintf("f-%d.txt", commitSeq%5), object.ModeRegular, blob)
			if err != nil {
				t.Fatal(err)
			}
			entriesByName[ent.Name()] = ent

			treeEntries := make([]object.Entry, 0, len(entriesByName))
			for _, te := range entriesByName {
				treeEntries = append(treeEntries, te)
			}
			tr, err := object.NewTree(ctx, format, treeEntries)
			if err != nil {
				t.Fatal(err)
			}
			if err := ms.Persist(ctx, tr); err != nil {
				t.Fatal(err)
			}
			recordForPack(tr)

			ident := object.Identity{
				Name:  "Tester",
				Email: "tester@example.test",
				When:  object.RecordedTime{Seconds: int64(1_700_000_000 + commitSeq*60), OffsetMinutes: 0},
			}
			cm, err := object.NewCommit(ctx, format, object.CommitSpec{
				Tree:      tr,
				Parents:   parents,
				Author:    ident,
				Committer: ident,
				Message:   object.NewStringContent(fmt.Sprintf("midx commit %d\n", commitSeq)),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := ms.Persist(ctx, cm); err != nil {
				t.Fatal(err)
			}
			recordForPack(cm)
			bound := object.BindReader(cm, ms).(object.Commit)
			commits = append(commits, bound)
			parents = []object.Commit{bound}
			commitSeq++
		}

		wRes, err := pack.Write(ctx, ms, packIDs, pack.DefaultWriteOptions())
		if err != nil {
			t.Fatalf("pack.Write: %v", err)
		}
		idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
		for i, e := range wRes.Entries {
			idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
		}
		packs = append(packs, builtTestPack{
			idxName: "pack-" + wRes.PackChecksum.String() + ".idx",
			entries: idxEntries,
		})
	}

	return ms, commits, packs, allIDs
}

func buildEncodedMIDXLayer(
	t testing.TB,
	format object.Format,
	packs []builtTestPack,
	preceding uint32,
	embedRIDX bool,
	embedBTMP bool,
	writeRev bool,
) (midxBytes []byte, checksum object.ID, revBytes []byte) {
	t.Helper()
	sortedPacks := slices.Clone(packs)
	slices.SortFunc(sortedPacks, func(a, b builtTestPack) int {
		return strings.Compare(a.idxName, b.idxName)
	})
	packNames := make([]string, len(sortedPacks))
	var entries []midx.Entry
	for pIdx, p := range sortedPacks {
		packNames[pIdx] = p.idxName
		for _, ie := range p.entries {
			entries = append(entries, midx.Entry{
				ID:        ie.ID,
				PackIndex: uint32(pIdx),
				Offset:    ie.Offset,
			})
		}
	}
	slices.SortFunc(entries, func(a, b midx.Entry) int {
		return strings.Compare(a.ID.String(), b.ID.String())
	})

	version := byte(1)
	if preceding > 0 {
		version = 2
	}
	baseBytes, baseSum, err := midx.Encode(format, version, packNames, entries)
	if err != nil {
		t.Fatalf("EncodeMIDX: %v", err)
	}
	revOrder := midx.ComputeReverseOrder(entries, 0)

	var extra []midx.ExtraChunk
	if embedRIDX {
		ridxPayload, rErr := midx.EncodeEmbeddedReverseOrder(revOrder, preceding)
		if rErr != nil {
			t.Fatal(rErr)
		}
		extra = append(extra, midx.ExtraChunk{ID: "RIDX", Data: ridxPayload})
	}
	if embedBTMP {
		spans, bErr := midx.ComputeBitmappedPacks(len(packNames), entries, revOrder, preceding)
		if bErr != nil {
			t.Fatal(bErr)
		}
		extra = append(extra, midx.ExtraChunk{ID: "BTMP", Data: midx.EncodeBitmappedPacks(spans)})
	}
	if len(extra) > 0 {
		midxBytes, checksum, err = midx.AppendChunks(format, baseBytes, extra...)
		if err != nil {
			t.Fatalf("AppendMIDXChunks: %v", err)
		}
	} else {
		midxBytes, checksum = baseBytes, baseSum
	}

	if writeRev {
		revBytes, err = midx.EncodeReverseIndex(format, entries, 0, preceding, checksum)
		if err != nil {
			t.Fatalf("EncodeMIDXReverseIndex: %v", err)
		}
	}
	return midxBytes, checksum, revBytes
}

func TestMIDXBitmapPreflightPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-inputs",
		"REQ-bitmap-preflight",
		"REQ-bitmap-outcomes",
		"REQ-bitmap-truthful",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	msSHA1, commitsSHA1, _, _ := buildMIDXTestHistory(t, ctx, object.SHA1, []int{1})
	_, commitsSHA256, _, _ := buildMIDXTestHistory(t, ctx, object.SHA256, []int{1})
	sha256ID := commitsSHA256[0].ID()

	memTr := filetree.NewMem(filetree.MemOptions{})
	storeDir := t.TempDir()
	ms, err := Open(context.Background(), storeDir, object.SHA1, nil, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	allBadOpts := DefaultBitmapWriteOptions()
	allBadOpts.Build.Selection = bitmap.SelectionMode(99)
	allBadOpts.Build.SelectedCommits = []object.ID{sha256ID, {}}

	// 1. Invalid tree path beats nil capability, invalid options, wrong-format ID, unset ID, and canceled ctx.
	for _, badDir := range []string{".", "..", "../evil", "/abs", "pack//sub", "pack\x00bad"} {
		if _, err := OpenMIDXBitmapTree(canceledCtx, nil, badDir, object.FormatUnset, BitmapOpenOptions{Damage: bitmap.DamagePolicy(99)}); !errors.Is(err, filetree.ErrOutsideRoot) {
			t.Fatalf("OpenMIDXBitmapTree(%q) = %v, want ErrOutsideRoot", badDir, err)
		}
		if _, err := WriteMIDXBitmapTree(canceledCtx, nil, nil, badDir, object.FormatUnset, allBadOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
			t.Fatalf("WriteMIDXBitmapTree(%q) = %v, want ErrOutsideRoot", badDir, err)
		}
		if _, err := VerifyMIDXBitmapTree(canceledCtx, nil, badDir, object.FormatUnset, nil, DefaultBitmapVerifyOptions()); !errors.Is(err, filetree.ErrOutsideRoot) {
			t.Fatalf("VerifyMIDXBitmapTree(%q) = %v, want ErrOutsideRoot", badDir, err)
		}
	}

	// 2. Missing required capability beats invalid options, wrong-format ID, unset ID, and canceled ctx.
	if _, err := OpenMIDXBitmapTree(canceledCtx, nil, "pack", object.FormatUnset, BitmapOpenOptions{Damage: bitmap.DamagePolicy(99)}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("OpenMIDXBitmapTree nil tree = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := WriteMIDXBitmapTree(canceledCtx, msSHA1, nil, "pack", object.SHA1, allBadOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("WriteMIDXBitmapTree nil tree = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := WriteMIDXBitmapTree(canceledCtx, nil, memTr, "pack", object.SHA1, allBadOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("WriteMIDXBitmapTree nil source = %v, want ErrCapabilityUnavailable", err)
	}
	pmMissingComp := DefaultBitmapWriteOptions()
	pmMissingComp.Build.PseudoMergeGroups = []bitmap.PseudoMergeGroup{bitmap.DefaultPseudoMergeGroup("g", "refs/heads/", time.Unix(1_700_000_000, 0))}
	pmMissingComp.Build.RegexCompiler = regex.CompilerFunc(nil)
	pmMissingComp.Build.Selection = bitmap.SelectionMode(99)
	if _, err := WriteMIDXBitmapTree(canceledCtx, msSHA1, memTr, "pack", object.SHA1, pmMissingComp); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("WriteMIDXBitmapTree typed-nil RegexCompiler = %v, want ErrCapabilityUnavailable", err)
	}
	var nilStore *Store
	if _, err := nilStore.OpenActiveBitmap(canceledCtx, BitmapOpenOptions{Damage: bitmap.DamagePolicy(99)}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil Store.OpenActiveBitmap = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := nilStore.WriteActiveBitmap(canceledCtx, nil, allBadOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil Store.WriteActiveBitmap = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := VerifyMIDXBitmapTree(canceledCtx, memTr, "pack", object.SHA1, nil, DefaultBitmapVerifyOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("VerifyMIDXBitmapTree nil source = %v, want ErrCapabilityUnavailable", err)
	}

	// 3. Invalid bitmap options beats wrong-format ID, unset ID, and canceled ctx.
	if _, err := WriteMIDXBitmapTree(canceledCtx, msSHA1, memTr, "pack", object.SHA1, allBadOpts); !errors.Is(err, bitmap.ErrInvalidOptions) {
		t.Fatalf("WriteMIDXBitmapTree invalid Selection = %v, want ErrInvalidOptions", err)
	}
	if _, err := ms.OpenActiveBitmap(canceledCtx, BitmapOpenOptions{Damage: bitmap.DamagePolicy(99)}); !errors.Is(err, bitmap.ErrInvalidOptions) {
		t.Fatalf("Store.OpenActiveBitmap invalid Damage = %v, want ErrInvalidOptions", err)
	}

	// 4. Supplied wrong-format ID beats unset ID and canceled ctx.
	wrongFmtOpts := DefaultBitmapWriteOptions()
	wrongFmtOpts.Build.Selection = bitmap.SelectExplicit
	wrongFmtOpts.Build.SelectedCommits = []object.ID{{}, sha256ID}
	if _, err := WriteMIDXBitmapTree(canceledCtx, msSHA1, memTr, "pack", object.SHA1, wrongFmtOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("WriteMIDXBitmapTree wrong-format ID = %v, want ErrFormatMismatch", err)
	}

	// 5. Supplied unset/null ID beats canceled ctx.
	nullSHA1, err := object.ParseID(object.SHA1, strings.Repeat("0", object.SHA1.HexSize()))
	if err != nil {
		t.Fatal(err)
	}
	for _, badID := range []object.ID{{}, nullSHA1} {
		unsetOpts := DefaultBitmapWriteOptions()
		unsetOpts.Build.Selection = bitmap.SelectExplicit
		unsetOpts.Build.SelectedCommits = []object.ID{badID}
		if _, err := WriteMIDXBitmapTree(canceledCtx, msSHA1, memTr, "pack", object.SHA1, unsetOpts); !errors.Is(err, object.ErrInvalidLookupArgument) {
			t.Fatalf("WriteMIDXBitmapTree absent/null ID (%v) = %v, want ErrInvalidLookupArgument", badID, err)
		}
	}

	// 6. Already-raised cancellation fails before touching storage.
	validOpts := DefaultBitmapWriteOptions()
	validOpts.Build.Selection = bitmap.SelectExplicit
	validOpts.Build.SelectedCommits = []object.ID{commitsSHA1[0].ID()}
	if _, err := WriteMIDXBitmapTree(canceledCtx, msSHA1, memTr, "pack", object.SHA1, validOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteMIDXBitmapTree canceled ctx = %v, want context.Canceled", err)
	}
}

func TestMIDXBitmapSingleAndIncrementalOpenWriteVerifyAndBytesPreservation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-name",
		"REQ-bitmap-midx-order",
		"REQ-bitmap-midx-layer-order",
		"REQ-bitmap-btmp",
		"REQ-bitmap-checks",
		"REQ-bitmap-damage",
		"REQ-bitmap-readonly",
		"REQ-bitmap-write-guarantee",
		"REQ-bitmap-publish",
		"REQ-bitmap-write-record",
		"REQ-bitmap-retire-midx",
		"REQ-bitmap-publish-association",
		"REQ-bitmap-publish-midx",
		"REQ-bitmap-verify",
		"REQ-bitmap-verify-sets",
		"REQ-bitmap-open-success",
		"REQ-bitmap-write-success",
		"REQ-bitmap-verify-success",
		"REQ-bitmap-live",
		"REQ-bitmap-finite",
	)

	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			objStore, commits, packs, allIDs := buildMIDXTestHistory(t, ctx, format, []int{2, 2})

			// 1. Absent MIDX refuses Write with ErrWritingRefused and returns Absent=true on Open/Verify.
			packDir := t.TempDir()
			midxStore, err := Open(context.Background(), packDir, format, nil, DefaultOptions())
			if err != nil {
				t.Fatal(err)
			}
			if res, err := midxStore.OpenActiveBitmap(ctx, DefaultBitmapOpenOptions()); err != nil || !res.Absent {
				t.Fatalf("OpenActiveBitmap(empty) = (%+v, %v), want Absent=true", res, err)
			}
			if rep, err := midxStore.VerifyActiveBitmap(ctx, objStore, DefaultBitmapVerifyOptions()); err != nil || !rep.Absent {
				t.Fatalf("VerifyActiveBitmap(empty) = (%+v, %v), want Absent=true", rep, err)
			}
			var refErr *bitmap.WritingRefusedError
			if _, err := midxStore.WriteActiveBitmap(ctx, objStore, DefaultBitmapWriteOptions()); !errors.Is(err, bitmap.ErrWritingRefused) || !errors.As(err, &refErr) || refErr.Target != filepath.Join(packDir, "multi-pack-index") {
				t.Fatalf("WriteActiveBitmap(no MIDX) = (%+v, %v), want WritingRefusedError{Target: multi-pack-index}", refErr, err)
			}

			// 2. MIDX WITHOUT RIDX and WITHOUT .rev refuses WriteActiveBitmap without modifying MIDX bytes!
			noRevMIDXBytes, _, _ := buildEncodedMIDXLayer(t, format, packs, 0, false, false, false)
			if err := os.WriteFile(filepath.Join(packDir, "multi-pack-index"), noRevMIDXBytes, 0o444); err != nil {
				t.Fatal(err)
			}
			refErr = nil
			if _, err := midxStore.WriteActiveBitmap(ctx, objStore, DefaultBitmapWriteOptions()); !errors.Is(err, bitmap.ErrWritingRefused) || !errors.As(err, &refErr) || refErr.Target != filepath.Join(packDir, "multi-pack-index") {
				t.Fatalf("WriteActiveBitmap(no RIDX/rev) = (%+v, %v), want WritingRefusedError{Target: multi-pack-index}", refErr, err)
			}
			gotNoRevMIDX, err := os.ReadFile(filepath.Join(packDir, "multi-pack-index"))
			if err != nil || !bytes.Equal(noRevMIDXBytes, gotNoRevMIDX) {
				t.Fatal("failed WriteActiveBitmap modified multi-pack-index bytes")
			}

			// 3. Single MIDX with embedded RIDX + BTMP (no .rev file) + stale superseded .bitmap left for retirement.
			if err := os.Remove(filepath.Join(packDir, "multi-pack-index")); err != nil {
				t.Fatal(err)
			}
			singleBytes, singleSum, _ := buildEncodedMIDXLayer(t, format, packs, 0, true, true, false)
			if err := os.WriteFile(filepath.Join(packDir, "multi-pack-index"), singleBytes, 0o444); err != nil {
				t.Fatal(err)
			}
			oldSumHex := strings.Repeat("a", format.HexSize())
			oldBMPath := filepath.Join(packDir, "multi-pack-index-"+oldSumHex+".bitmap")
			if err := os.WriteFile(oldBMPath, []byte("stale-bitmap"), 0o644); err != nil {
				t.Fatal(err)
			}

			wOpts := DefaultBitmapWriteOptions()
			wOpts.Build.WriteLookupTable = true
			wRes1, err := midxStore.WriteActiveBitmap(ctx, objStore, wOpts)
			if err != nil {
				t.Fatalf("WriteActiveBitmap(single RIDX+BTMP): %v", err)
			}
			wantBMPath := filepath.Join(packDir, MIDXBitmapFilename(singleSum))
			if wRes1.Path != wantBMPath || wRes1.TargetChecksum != singleSum {
				t.Fatalf("unexpected WriteActiveBitmap path/checksum: %+v", wRes1)
			}
			if !slices.Equal(wRes1.Summary.Written, []string{wantBMPath}) ||
				!slices.Equal(wRes1.Summary.Superseded, []string{oldBMPath}) ||
				len(wRes1.Summary.Removed) != 0 {
				t.Fatalf("unexpected Summary: %+v", wRes1.Summary)
			}
			// MIDX bytes MUST remain 100% identical (REQ-bitmap-publish-midx), and oldBMPath MUST remain until retirement!
			afterSingleBytes, err := os.ReadFile(filepath.Join(packDir, "multi-pack-index"))
			if err != nil || !bytes.Equal(singleBytes, afterSingleBytes) {
				t.Fatal("WriteActiveBitmap mutated multi-pack-index bytes")
			}
			if _, err := os.Stat(oldBMPath); err != nil {
				t.Fatalf("superseded MIDX bitmap was unlinked during WriteActiveBitmap instead of separate retirement: %v", err)
			}
			if _, err := os.Stat(wantBMPath + ".lock"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected .bitmap.lock file: %v", err)
			}

			// Second write reports Rewritten.
			wRes2, err := midxStore.WriteActiveBitmap(ctx, objStore, wOpts)
			if err != nil || !slices.Equal(wRes2.Summary.Rewritten, []string{wantBMPath}) {
				t.Fatalf("WriteActiveBitmap(rewrite) = (%+v, %v)", wRes2, err)
			}

			// CleanupInactiveChecksums retires oldBMPath while retaining active wantBMPath (REQ-bitmap-retire-midx).
			removed, retained, err := midxStore.CleanupInactiveChecksums(ctx, map[object.ID]bool{singleSum: true}, false)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(removed, oldBMPath) || !slices.Contains(retained, wantBMPath) {
				t.Fatalf("CleanupInactiveChecksums removed=%v retained=%v", removed, retained)
			}

			// OpenActiveBitmap, BitmapFamily, VerifyActiveBitmap, and WrapReader walk!
			openSingle, err := midxStore.OpenActiveBitmap(ctx, DefaultBitmapOpenOptions())
			if err != nil || openSingle.Family == nil || openSingle.Incremental {
				t.Fatalf("OpenActiveBitmap(single) = (%+v, %v)", openSingle, err)
			}
			verSingle, err := midxStore.VerifyActiveBitmap(ctx, objStore, DefaultBitmapVerifyOptions())
			if err != nil || !verSingle.Clean() {
				t.Fatalf("VerifyActiveBitmap(single) = (%+v, %v)", verSingle, err)
			}
			wrappedSingle, err := bitmap.WrapReader(objStore, midxStore, bitmap.DefaultReaderOptions())
			if err != nil {
				t.Fatal(err)
			}
			tipObj, _ := wrappedSingle.Object(ctx, commits[len(commits)-1].ID())
			gotWalk, _, err := revision.CollectObjects(ctx, wrappedSingle, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{Starts: []object.Commit{tipObj.(object.Commit)}},
			})
			if err != nil || len(gotWalk) != len(allIDs) {
				t.Fatalf("accelerated MIDX walk count = %d (err=%v), want %d", len(gotWalk), err, len(allIDs))
			}

			// 4. Two-layer incremental MIDX chain in filetree.MemTree:
			// Layer 0 (packs[0], embedded RIDX + BTMP) + Layer 1 (packs[1], .rev sidecar).
			tr := filetree.NewMem(filetree.MemOptions{})
			l0Bytes, l0Sum, _ := buildEncodedMIDXLayer(t, format, packs[:1], 0, true, true, false)
			l0Count := uint32(len(packs[0].entries))
			l1Bytes, l1Sum, l1Rev := buildEncodedMIDXLayer(t, format, packs[1:], l0Count, false, false, true)

			l0MIDXRel := "pack/multi-pack-index.d/multi-pack-index-" + l0Sum.String() + ".midx"
			l1MIDXRel := "pack/multi-pack-index.d/multi-pack-index-" + l1Sum.String() + ".midx"
			l1RevRel := "pack/multi-pack-index.d/multi-pack-index-" + l1Sum.String() + ".rev"
			chainRel := "pack/multi-pack-index.d/multi-pack-index-chain"

			// Install 1-layer chain first to publish Layer 0's base bitmap.
			_ = tr.PublishFile(ctx, l0MIDXRel, l0Bytes, filetree.WriteOptions{ReadOnly: true, CreateParents: true})
			_ = tr.PublishFile(ctx, chainRel, midx.FormatChain([]object.ID{l0Sum}), filetree.WriteOptions{ReadOnly: true, CreateParents: true})

			baseRes, err := WriteMIDXBitmapTree(ctx, objStore, tr, "pack", format, DefaultBitmapWriteOptions())
			if err != nil || !baseRes.Incremental || baseRes.Path != MIDXBitmapTreePath("pack", true, l0Sum) {
				t.Fatalf("WriteMIDXBitmapTree(layer 0) = (%+v, %v)", baseRes, err)
			}

			// Advance chain to [l0Sum, l1Sum]. Before writing tip bitmap, Open & Verify report Absent=true!
			_ = tr.PublishFile(ctx, l1MIDXRel, l1Bytes, filetree.WriteOptions{ReadOnly: true, CreateParents: true})
			_ = tr.PublishFile(ctx, l1RevRel, l1Rev, filetree.WriteOptions{ReadOnly: true, CreateParents: true})
			_ = tr.PublishFile(ctx, chainRel, midx.FormatChain([]object.ID{l0Sum, l1Sum}), filetree.WriteOptions{ReadOnly: true, CreateParents: true})

			if preTipOpen, err := OpenMIDXBitmapTree(ctx, tr, "pack", format, DefaultBitmapOpenOptions()); err != nil || !preTipOpen.Absent {
				t.Fatalf("OpenMIDXBitmapTree(before tip write) = (%+v, %v), want Absent=true", preTipOpen, err)
			}
			if preTipVer, err := VerifyMIDXBitmapTree(ctx, tr, "pack", format, objStore, DefaultBitmapVerifyOptions()); err != nil || !preTipVer.Absent {
				t.Fatalf("VerifyMIDXBitmapTree(before tip write) = (%+v, %v), want Absent=true", preTipVer, err)
			}

			// Publish Layer 1 tip bitmap; BaseFamily is resolved automatically from Layer 0!
			tipRes, err := WriteMIDXBitmapTree(ctx, objStore, tr, "pack", format, wOpts)
			if err != nil {
				t.Fatalf("WriteMIDXBitmapTree(layer 1 tip): %v", err)
			}
			wantTipBMRel := MIDXBitmapTreePath("pack", true, l1Sum)
			if tipRes.Path != wantTipBMRel || len(tipRes.Family.Layers()) != 2 {
				t.Fatalf("unexpected incremental tip write result: %+v", tipRes)
			}

			// Verify L0/L1 .midx and .rev bytes are completely untouched!
			gotL0, _ := tr.ReadFile(ctx, l0MIDXRel)
			gotL1, _ := tr.ReadFile(ctx, l1MIDXRel)
			gotL1Rev, _ := tr.ReadFile(ctx, l1RevRel)
			if !bytes.Equal(gotL0, l0Bytes) || !bytes.Equal(gotL1, l1Bytes) || !bytes.Equal(gotL1Rev, l1Rev) {
				t.Fatal("incremental WriteMIDXBitmapTree modified MIDX or .rev bytes")
			}

			openInc, err := OpenMIDXBitmapTree(ctx, tr, "pack", format, DefaultBitmapOpenOptions())
			if err != nil || !openInc.Incremental || openInc.Family == nil || len(openInc.Family.Layers()) != 2 {
				t.Fatalf("OpenMIDXBitmapTree(2-layer) = (%+v, %v)", openInc, err)
			}
			verInc, err := VerifyMIDXBitmapTree(ctx, tr, "pack", format, objStore, DefaultBitmapVerifyOptions())
			if err != nil || !verInc.Clean() || len(verInc.ExaminedFiles) != 2 {
				t.Fatalf("VerifyMIDXBitmapTree(2-layer) = (%+v, %v)", verInc, err)
			}

			// Removing Layer 0's base .bitmap while Layer 1's tip .bitmap remains triggers DamageFallback/DamageError & Verify finding!
			_ = tr.Remove(ctx, MIDXBitmapTreePath("pack", true, l0Sum))
			if fbInc, err := OpenMIDXBitmapTree(ctx, tr, "pack", format, DefaultBitmapOpenOptions()); err != nil || !fbInc.Ignored {
				t.Fatalf("OpenMIDXBitmapTree(missing base bm, fallback) = (%+v, %v), want Ignored=true", fbInc, err)
			}
			if _, err := OpenMIDXBitmapTree(ctx, tr, "pack", format, BitmapOpenOptions{Damage: bitmap.DamageError}); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("OpenMIDXBitmapTree(missing base bm, error) = %v, want ErrCorrupt", err)
			}
			if verBrokenInc, err := VerifyMIDXBitmapTree(ctx, tr, "pack", format, objStore, DefaultBitmapVerifyOptions()); err != nil || verBrokenInc.Clean() {
				t.Fatalf("VerifyMIDXBitmapTree(missing base bm) = (%+v, %v), want finding", verBrokenInc, err)
			}
		})
	}
}

func TestMIDXBitmapPublishCancellationAndOutcomeUnknown(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-publish",
		"REQ-bitmap-publish-cancel",
		"REQ-bitmap-write-guarantee",
	)

	ctx := context.Background()
	objStore, commits, packs, _ := buildMIDXTestHistory(t, ctx, object.SHA1, []int{3})

	packDir := t.TempDir()
	singleBytes, singleSum, revBytes := buildEncodedMIDXLayer(t, object.SHA1, packs, 0, false, false, true)
	if err := os.WriteFile(filepath.Join(packDir, "multi-pack-index"), singleBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "multi-pack-index-"+singleSum.String()+".rev"), revBytes, 0o444); err != nil {
		t.Fatal(err)
	}

	midxStore, err := Open(context.Background(), packDir, object.SHA1, nil, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	seedOpts := DefaultBitmapWriteOptions()
	seedOpts.Build.Selection = bitmap.SelectExplicit
	seedOpts.Build.SelectedCommits = []object.ID{commits[0].ID()}
	seedRes, err := midxStore.WriteActiveBitmap(ctx, objStore, seedOpts)
	if err != nil {
		t.Fatal(err)
	}
	seedBM, err := os.ReadFile(seedRes.Path)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Pre-rename cancellation leaves existing .bitmap untouched and cleans up temp sibling files.
	preCtx, preCancel := context.WithCancel(ctx)
	cancelReader := midxReaderFunc(func(rCtx context.Context, id object.ID) (object.Object, error) {
		preCancel()
		return objStore.Object(rCtx, id)
	})
	if _, err := midxStore.WriteActiveBitmap(preCtx, cancelReader, DefaultBitmapWriteOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-rename cancel = %v, want context.Canceled", err)
	}
	afterPreBM, err := os.ReadFile(seedRes.Path)
	if err != nil || !bytes.Equal(seedBM, afterPreBM) {
		t.Fatal("preexisting MIDX .bitmap changed on pre-rename cancel")
	}
	dirEntries, _ := os.ReadDir(packDir)
	for _, e := range dirEntries {
		if strings.HasPrefix(e.Name(), "tmp_") || strings.HasSuffix(e.Name(), ".lock") {
			t.Fatalf("unexpected temporary or lock file in packDir: %s", e.Name())
		}
	}

	// 2. Post-rename cancellation with successful syncDir returns success!
	postCtx, postCancel := context.WithCancel(ctx)
	postOpts := DefaultBitmapWriteOptions()
	postOpts.afterRename = func() {
		postCancel()
	}
	postRes, err := midxStore.WriteActiveBitmap(postCtx, objStore, postOpts)
	if err != nil || !slices.Equal(postRes.Summary.Rewritten, []string{seedRes.Path}) {
		t.Fatalf("post-rename cancel with successful sync = (%+v, %v)", postRes, err)
	}

	// 3. Post-rename syncDir failure returns *object.OutcomeUnknownError{Subject: path, RenameCompleted: true}.
	failOpts := DefaultBitmapWriteOptions()
	failOpts.syncDir = func(string) error {
		return errors.New("injected MIDX dir sync error")
	}
	_, syncErr := midxStore.WriteActiveBitmap(ctx, objStore, failOpts)
	var ouErr *object.OutcomeUnknownError
	if !errors.Is(syncErr, object.ErrOutcomeUnknown) || !errors.As(syncErr, &ouErr) || ouErr.Subject != seedRes.Path || !ouErr.RenameCompleted {
		t.Fatalf("WriteActiveBitmap syncDir error = %+v (%v), want OutcomeUnknownError{Subject: %q, RenameCompleted: true}", ouErr, syncErr, seedRes.Path)
	}
}

func TestMIDXBitmapVerifyRunsSetChecksDespiteNonFramingStructuralFindings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	objStore, commits, packs, _ := buildMIDXTestHistory(t, ctx, object.SHA1, []int{2, 2})

	packDir := t.TempDir()
	singleBytes, _, _ := buildEncodedMIDXLayer(t, object.SHA1, packs, 0, true, true, false)
	if err := os.WriteFile(filepath.Join(packDir, "multi-pack-index"), singleBytes, 0o444); err != nil {
		t.Fatal(err)
	}

	midxStore, err := Open(context.Background(), packDir, object.SHA1, nil, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	wOpts := DefaultBitmapWriteOptions()
	wOpts.Build.Selection = bitmap.SelectExplicit
	wOpts.Build.SelectedCommits = []object.ID{commits[len(commits)-1].ID()}
	wOpts.Build.WriteHashCache = false
	wOpts.Build.WriteLookupTable = false
	wRes, err := midxStore.WriteActiveBitmap(ctx, objStore, wOpts)
	if err != nil {
		t.Fatal(err)
	}

	openBefore, err := midxStore.OpenActiveBitmap(ctx, DefaultBitmapOpenOptions())
	if err != nil || openBefore.Family == nil {
		t.Fatalf("OpenActiveBitmap: %+v, %v", openBefore, err)
	}
	tipFile := openBefore.Family.Layers()[0]
	ent0, err := tipFile.Entry(0)
	if err != nil {
		t.Fatal(err)
	}
	baseBit, ok := openBefore.Space.BitPosition(commits[0].ID())
	if !ok {
		t.Fatal("missing base commit bit")
	}
	ws := bitmap.FromEWAH(ent0.Payload)
	ws.Unset(baseBit)
	badBM, err := ws.ToEWAH()
	if err != nil {
		t.Fatal(err)
	}

	origBMBytes, err := os.ReadFile(wRes.Path)
	if err != nil {
		t.Fatal(err)
	}
	var tampered bytes.Buffer
	tampered.Write(origBMBytes[:ent0.Offset+6])
	tampered.Write(badBM.Encode())
	// Write all-zero trailer digest so the file has BOTH a trailer checksum mismatch
	// AND a reachability set mismatch!
	tampered.Write(make([]byte, object.SHA1.RawSize()))

	if err := os.Remove(wRes.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wRes.Path, tampered.Bytes(), 0o444); err != nil {
		t.Fatal(err)
	}

	rep, err := midxStore.VerifyActiveBitmap(ctx, objStore, DefaultBitmapVerifyOptions())
	if err != nil {
		t.Fatalf("VerifyActiveBitmap: %v", err)
	}
	var sawChecksum, sawReach bool
	for _, fd := range rep.Findings {
		if fd.Kind == bitmap.FindingChecksumMismatch {
			sawChecksum = true
		}
		if fd.Kind == bitmap.FindingReachabilityMismatch &&
			fd.CommitID == commits[len(commits)-1].ID() &&
			slices.Contains(fd.MissingIDs, commits[0].ID()) {
			sawReach = true
		}
	}
	if !sawChecksum || !sawReach {
		t.Fatalf("VerifyActiveBitmap must report BOTH FindingChecksumMismatch and FindingReachabilityMismatch; got %+v", rep.Findings)
	}
}

type midxReaderFunc func(ctx context.Context, id object.ID) (object.Object, error)

func (f midxReaderFunc) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return f(ctx, id)
}

func TestMIDXBitmapRoundTripProperty(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		p1 := rapid.IntRange(1, 3).Draw(rt, "p1")
		p2 := rapid.IntRange(1, 3).Draw(rt, "p2")
		useEmbeddedRIDX := rapid.Bool().Draw(rt, "useEmbeddedRIDX")

		objStore, commits, packs, allIDs := buildMIDXTestHistory(t, ctx, object.SHA1, []int{p1, p2})
		tr := filetree.NewMem(filetree.MemOptions{})

		midxBytes, checksum, revBytes := buildEncodedMIDXLayer(t, object.SHA1, packs, 0, useEmbeddedRIDX, useEmbeddedRIDX, !useEmbeddedRIDX)
		_ = tr.PublishFile(ctx, "pack/multi-pack-index", midxBytes, filetree.WriteOptions{ReadOnly: true, CreateParents: true})
		if len(revBytes) > 0 {
			_ = tr.PublishFile(ctx, "pack/multi-pack-index-"+checksum.String()+".rev", revBytes, filetree.WriteOptions{ReadOnly: true, CreateParents: true})
		}

		wRes, err := WriteMIDXBitmapTree(ctx, objStore, tr, "pack", object.SHA1, DefaultBitmapWriteOptions())
		if err != nil {
			rt.Fatalf("WriteMIDXBitmapTree: %v", err)
		}
		openRes, err := OpenMIDXBitmapTree(ctx, tr, "pack", object.SHA1, DefaultBitmapOpenOptions())
		if err != nil || openRes.Family == nil {
			rt.Fatalf("OpenMIDXBitmapTree: %v", err)
		}
		verRep, err := VerifyMIDXBitmapTree(ctx, tr, "pack", object.SHA1, objStore, DefaultBitmapVerifyOptions())
		if err != nil || !verRep.Clean() {
			rt.Fatalf("VerifyMIDXBitmapTree: %+v (%v)", verRep, err)
		}
		if wRes.TargetChecksum != checksum {
			rt.Fatalf("TargetChecksum = %s, want %s", wRes.TargetChecksum, checksum)
		}

		wrapped, err := bitmap.WrapReader(objStore, openRes.Family, bitmap.DefaultReaderOptions())
		if err != nil {
			rt.Fatal(err)
		}
		tipObj, _ := wrapped.Object(ctx, commits[len(commits)-1].ID())
		got, _, err := revision.CollectObjects(ctx, wrapped, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{Starts: []object.Commit{tipObj.(object.Commit)}},
		})
		if err != nil || len(got) != len(allIDs) {
			rt.Fatalf("walk count = %d (err=%v), want %d", len(got), err, len(allIDs))
		}
	})
}
