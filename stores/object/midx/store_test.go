package objmidx_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/stores/object/midx"
	"pgregory.net/rapid"
)

func TestMIDXStoreAccessorsLoadSingleLayerAndUncoveredDir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	// Open validation: invalid format -> ErrInvalidID, option validation (MinPrefixHexLen) precedes empty packDir -> ErrStorageFailure,
	// and nil packSource fails Write/WriteLocked with ErrCapabilityUnavailable without unlinking an active MIDX.
	if _, err := objmidx.Open(context.Background(), dir, object.FormatUnset, nil, objmidx.DefaultOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("Open(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := objmidx.Open(context.Background(), "", object.SHA1, nil, objmidx.Options{MinPrefixHexLen: -1}); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("Open(empty, MinPrefixHexLen=-1) = %v, want ErrInvalidPrefix ahead of ErrStorageFailure", err)
	}
	if _, err := objmidx.Open(context.Background(), "   ", object.SHA1, nil, objmidx.DefaultOptions()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Open(empty packDir) = %v, want ErrStorageFailure", err)
	}
	if _, err := objmidx.Open(context.Background(), dir, object.SHA1, nil, objmidx.Options{MinPrefixHexLen: -1}); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("Open(MinPrefixHexLen=-1) = %v, want ErrInvalidPrefix", err)
	}

	ps := newTestPackSource(dir, object.SHA1)
	ms, err := objmidx.Open(context.Background(), dir, object.SHA1, ps, objmidx.Options{
		SharedPerm: fsio.SharedPerm{},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if ms.PackDir() != dir || ms.Format() != object.SHA1 {
		t.Fatalf("PackDir/Format = (%q, %v)", ms.PackDir(), ms.Format())
	}

	if dec, path, ok, err := ms.LoadSingleLayer("no chain"); err != nil || ok || dec != nil || path != "" {
		t.Fatalf("LoadSingleLayer(empty) = (%v, %q, %v, %v)", dec, path, ok, err)
	}

	b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("uncovered\n"))
	if err != nil {
		t.Fatal(err)
	}
	ps.persistPack(t, ctx, b)

	meas, err := ms.MeasureUncoveredDir(ctx)
	if err != nil || meas.Count != 1 || len(meas.UncoveredPackNames) != 1 {
		t.Fatalf("MeasureUncoveredDir(uncovered) = (%+v, %v)", meas, err)
	}
	measSrc, err := ms.MeasureUncovered(ctx)
	if err != nil || measSrc.Count != 1 || len(measSrc.UncoveredPackNames) != 1 {
		t.Fatalf("MeasureUncovered(uncovered) = (%+v, %v)", measSrc, err)
	}

	cands := candidatesFromPacks(t, dir, ps.handles())
	if _, err := ms.WriteCandidates(ctx, cands, midx.CandidateWriteOptions{}, 2, 8); err != nil {
		t.Fatal(err)
	}
	dec, _, ok, err := ms.LoadSingleLayer("no chain")
	if err != nil || !ok || dec == nil {
		t.Fatalf("LoadSingleLayer(single) = (%v, %v, %v)", dec, ok, err)
	}
	if has, err := ms.Has(ctx, b.ID()); err != nil || !has {
		t.Fatalf("ms.Has(b) = (%v, %v), want (true, nil)", has, err)
	}

	// Nil packSource refuses Write and WriteLocked with ErrCapabilityUnavailable without retiring active multi-pack-index!
	msNilPS, err := objmidx.Open(context.Background(), dir, object.SHA1, nil, objmidx.DefaultOptions())
	if err != nil {
		t.Fatalf("Open(nil packSource): %v", err)
	}
	if _, err := msNilPS.Write(ctx, midx.DefaultCandidateWriteOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Write(nil packSource) = %v, want ErrCapabilityUnavailable", err)
	}
	lfNil, err := msNilPS.AcquireLock(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, wlNilErr := msNilPS.WriteLocked(ctx, repack.MIDXWriteSpec{})
	_ = lfNil.Close()
	if !errors.Is(wlNilErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("WriteLocked(nil packSource) = %v, want ErrCapabilityUnavailable", wlNilErr)
	}
	if _, _, stillOK, err := ms.LoadSingleLayer("no chain"); err != nil || !stillOK {
		t.Fatalf("active multi-pack-index unlinked by nil-packSource Write/WriteLocked: ok=%v err=%v", stillOK, err)
	}

	b2, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("second\n"))
	if err != nil {
		t.Fatal(err)
	}
	ps.persistPack(t, ctx, b2)
	cands2 := candidatesFromPacks(t, dir, ps.handles())
	if _, err := ms.WriteCandidates(ctx, cands2, midx.CandidateWriteOptions{}, 2, 8); err != nil {
		t.Fatal(err)
	}

	// Canceling ctx inside ms.Each must NOT eagerly invoke fn on subsequent entries.
	eachCtx, cancelEach := context.WithCancel(ctx)
	defer cancelEach()
	calls := 0
	err = ms.Each(eachCtx, func(object.ID) error {
		calls++
		cancelEach()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ms.Each cancel err = %v, want context.Canceled", err)
	}
	if calls != 1 {
		t.Fatalf("ms.Each invoked callback %d times after context cancellation, want 1", calls)
	}
}

func TestMIDXStoreReadStoredEntryAndPackLossFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	ps := newTestPackSource(dir, object.SHA1)
	ms, err := objmidx.Open(context.Background(), dir, object.SHA1, ps, objmidx.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	basePayload := bytes.Repeat([]byte("midx-stored-entry-base\n"), 32)
	deltaPayload := append(bytes.Clone(basePayload), []byte("midx-delta-tail\n")...)
	bBase, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(basePayload))
	if err != nil {
		t.Fatal(err)
	}
	bDelta, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(deltaPayload))
	if err != nil {
		t.Fatal(err)
	}
	pf1 := ps.persistPack(t, ctx, bBase, bDelta)

	bOther, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("other-pack-blob\n"))
	if err != nil {
		t.Fatal(err)
	}
	pf2 := ps.persistPack(t, ctx, bOther)

	cands := candidatesFromPacks(t, dir, ps.handles())
	if _, err := ms.WriteCandidates(ctx, cands, midx.CandidateWriteOptions{}, 2, 8); err != nil {
		t.Fatalf("WriteCandidates: %v", err)
	}

	// 1. Without StoredEntryPackHandle: ReadStoredEntry validates header and answers (unavailable, nil).
	se, avail, err := ms.ReadStoredEntry(ctx, bDelta.ID())
	if err != nil || avail || se.Stream != nil {
		t.Fatalf("ReadStoredEntry(without StoredEntryPackHandle) = (avail=%v, err=%v), want (false, nil)", avail, err)
	}
	if _, avail, err := pack.ReadStoredEntry(ctx, ms, bDelta.ID()); err != nil || avail {
		t.Fatalf("pack.ReadStoredEntry(without StoredEntryPackHandle) = (avail=%v, err=%v), want (false, nil)", avail, err)
	}

	// 2. With StoredEntryPackHandle: ReadStoredEntry returns raw entry stream and pack.ReadStoredEntry integrates cleanly.
	ps.setStoredEntriesEnabled(true)
	se, avail, err = pack.ReadStoredEntry(ctx, ms, bDelta.ID())
	if err != nil || !avail {
		t.Fatalf("pack.ReadStoredEntry(with StoredEntryPackHandle) = (avail=%v, err=%v), want (true, nil)", avail, err)
	}
	if se.SourcePackID != pf1.Name() {
		t.Fatalf("se.SourcePackID = %q, want %q", se.SourcePackID, pf1.Name())
	}
	compBytes, err := io.ReadAll(se.Stream)
	if err != nil || uint64(len(compBytes)) != se.CompressedSize {
		t.Fatalf("ReadAll(se.Stream): len=%d (want %d), err=%v", len(compBytes), se.CompressedSize, err)
	}
	if err := se.Close(); err != nil {
		t.Fatalf("se.Close: %v", err)
	}

	// Rewriting a pack directly from ms reuses stored entries accurately.
	rewritten, err := pack.Write(ctx, ms, []object.ID{bBase.ID(), bDelta.ID(), bOther.ID()}, pack.DefaultWriteOptions())
	if err != nil || len(rewritten.Entries) != 3 {
		t.Fatalf("pack.Write from MIDX Store = (%d entries, %v)", len(rewritten.Entries), err)
	}

	// Missing and wrong-format IDs fail with standard lookup errors.
	missingBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("missing-from-midx\n"))
	if _, _, err := ms.ReadStoredEntry(ctx, missingBlob.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("ReadStoredEntry(missing) = %v, want ErrNotFound", err)
	}
	sha256Blob, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("wrong-format\n"))
	if _, _, err := ms.ReadStoredEntry(ctx, sha256Blob.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ReadStoredEntry(wrong format) = %v, want ErrFormatMismatch", err)
	}

	// 3. Pure PackHandle works without exposing an on-disk .pack path.
	ps.setStoredEntriesEnabled(false)
	ps.setOmitPackPath(true)
	gotObj, err := ms.Object(ctx, bOther.ID())
	if err != nil {
		t.Fatalf("Object(no PackPathProvider): %v", err)
	}
	gotBytes, err := object.ReadAll(ctx, gotObj)
	if err != nil || string(gotBytes) != "other-pack-blob\n" {
		t.Fatalf("ReadAll(no PackPathProvider) = (%q, %v)", gotBytes, err)
	}
	ps.setOmitPackPath(false)

	// 4. Pack-loss fallback: removing pf2's .pack and rescanning the pack source drops pf2 from active packs,
	// causing the stale MIDX entry to be treated as missing so fallback lookup takes over.
	ps.setStoredEntriesEnabled(true)
	if err := os.Remove(pf2.PackPath()); err != nil {
		t.Fatal(err)
	}
	if err := ps.Rescan(ctx); err != nil {
		t.Fatalf("ps.Rescan: %v", err)
	}
	if _, _, err := ms.ReadStoredEntry(ctx, bOther.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("ReadStoredEntry after pack loss + Rescan = %v, want ErrNotFound", err)
	}
	if ok, err := ms.Has(ctx, bOther.ID()); err != nil || ok {
		t.Fatalf("Has after pack loss + Rescan = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestRapidMIDXStoreReadStoredEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	baseDir := t.TempDir()
	seq := 0

	rapid.Check(t, func(rt *rapid.T) {
		seq++
		dir := filepath.Join(baseDir, fmt.Sprintf("rapid-se-%d", seq))
		ps := newTestPackSource(dir, object.SHA1)
		enableSE := rapid.Bool().Draw(rt, "enableStoredEntries")
		ps.setStoredEntriesEnabled(enableSE)
		ms, err := objmidx.Open(context.Background(), dir, object.SHA1, ps, objmidx.DefaultOptions())
		if err != nil {
			rt.Fatal(err)
		}

		packCount := rapid.IntRange(1, 3).Draw(rt, "packCount")
		wantPayloads := make(map[object.ID][]byte)
		var allIDs []object.ID

		for pIdx := range packCount {
			nObjs := rapid.IntRange(1, 3).Draw(rt, fmt.Sprintf("nObjs_%d", pIdx))
			var packObjs []object.Object
			for oIdx := range nObjs {
				payload := rapid.SliceOfN(rapid.Byte(), 0, 96).Draw(rt, fmt.Sprintf("payload_%d_%d", pIdx, oIdx))
				b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
				if err != nil {
					rt.Fatal(err)
				}
				packObjs = append(packObjs, b)
				wantPayloads[b.ID()] = payload
				if !slicesContainsID(allIDs, b.ID()) {
					allIDs = append(allIDs, b.ID())
				}
			}
			ps.persistPack(rt, ctx, packObjs...)
			incremental := pIdx > 0 && rapid.Bool().Draw(rt, fmt.Sprintf("inc_%d", pIdx))
			cands := candidatesFromPacks(rt, dir, ps.handles())
			if _, err := ms.WriteCandidates(ctx, cands, midx.CandidateWriteOptions{
				Incremental: incremental,
			}, 2, 8); err != nil {
				rt.Fatalf("WriteCandidates: %v", err)
			}
		}

		for _, id := range allIDs {
			se, avail, err := pack.ReadStoredEntry(ctx, ms, id)
			if err != nil {
				rt.Fatalf("pack.ReadStoredEntry(%s): %v", id, err)
			}
			if avail != enableSE {
				rt.Fatalf("pack.ReadStoredEntry(%s) avail = %v, want %v", id, avail, enableSE)
			}
			if avail {
				if se.SourcePackID == "" {
					rt.Fatalf("expected non-empty SourcePackID for %s", id)
				}
				data, rErr := io.ReadAll(se.Stream)
				if rErr != nil || uint64(len(data)) != se.CompressedSize {
					rt.Fatalf("ReadAll(se.Stream) len=%d (want %d), err=%v", len(data), se.CompressedSize, rErr)
				}
				if cErr := se.Close(); cErr != nil {
					rt.Fatalf("se.Close: %v", cErr)
				}
			}
		}

		// Verify pack.Write over ms reconstructs identical payloads regardless of StoredEntry reuse mode.
		wRes, err := pack.Write(ctx, ms, allIDs, pack.DefaultWriteOptions())
		if err != nil {
			rt.Fatalf("pack.Write(ms): %v", err)
		}
		ingRes, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(wRes.PackBytes), pack.DefaultIngestOptions())
		if err != nil || len(ingRes.Entries) != len(allIDs) {
			rt.Fatalf("pack.Ingest(wRes) = (%v, %v), want %d entries", ingRes, err, len(allIDs))
		}
		for _, rec := range ingRes.Entries {
			if want, ok := wantPayloads[rec.ID]; !ok || rec.Size != uint64(len(want)) {
				rt.Fatalf("ingested entry %s size = %d, want %d", rec.ID, rec.Size, len(want))
			}
		}
	})
}

func slicesContainsID(ids []object.ID, target object.ID) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}

func TestMIDXStoreOpenTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dir := t.TempDir()
	ps := newTestPackSource(dir, object.SHA1)
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx-tree-1\n"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx-tree-2\n"))
	ps.persistPack(t, ctx, b1)
	ps.persistPack(t, ctx, b2)
	ps.setOmitPackPath(true)

	memTree := filetree.NewMem(filetree.MemOptions{})
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(dir, ent.Name()))
		if rErr != nil {
			t.Fatal(rErr)
		}
		if err := memTree.PublishFile(ctx, ent.Name(), raw, filetree.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	ms, err := objmidx.OpenTree(ctx, memTree, object.SHA1, ps, objmidx.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}
	wRes, err := ms.Write(ctx, midx.CandidateWriteOptions{WriteReverseIndex: true})
	if err != nil {
		t.Fatalf("Write(OpenTree): %v", err)
	}
	if wRes.ObjectCount != 2 {
		t.Fatalf("ObjectCount = %d, want 2", wRes.ObjectCount)
	}
	for _, want := range []object.Object{b1, b2} {
		got, oErr := ms.Object(ctx, want.ID())
		if oErr != nil {
			t.Fatalf("Object(%s): %v", want.ID(), oErr)
		}
		raw, _ := object.ReadAll(ctx, got)
		wantRaw, _ := object.ReadAll(ctx, want)
		if !bytes.Equal(raw, wantRaw) {
			t.Fatalf("payload mismatch for %s", want.ID())
		}
	}
	rep, err := ms.VerifyPhysical(ctx)
	if err != nil || len(rep.Findings) != 0 {
		t.Fatalf("VerifyPhysical(OpenTree) = (%+v, %v)", rep, err)
	}
	// Incremental layer conversion over MemTree.
	b3, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx-tree-3\n"))
	h3 := ps.persistPack(t, ctx, b3)
	stem3 := h3.Name()
	for _, ext := range []string{".pack", ".idx"} {
		raw, rErr := os.ReadFile(filepath.Join(dir, stem3+ext))
		if rErr != nil {
			t.Fatal(rErr)
		}
		if err := memTree.PublishFile(ctx, stem3+ext, raw, filetree.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ms.Write(ctx, midx.CandidateWriteOptions{Incremental: true, WriteReverseIndex: true}); err != nil {
		t.Fatalf("Write(Incremental OpenTree): %v", err)
	}
	if ok, err := ms.Has(ctx, b3.ID()); err != nil || !ok {
		t.Fatalf("Has(b3) after incremental Write = (%v, %v)", ok, err)
	}
	rep2, err := ms.VerifyPhysical(ctx)
	if err != nil || len(rep2.Findings) != 0 {
		t.Fatalf("VerifyPhysical(Incremental OpenTree) = (%+v, %v)", rep2, err)
	}
	// VerifyActiveBitmap and OpenActiveBitmap work over MemTree without host packDir.
	if bmRes, err := ms.OpenActiveBitmap(ctx, objmidx.DefaultBitmapOpenOptions()); err != nil || !bmRes.Absent {
		t.Fatalf("OpenActiveBitmap(OpenTree) = (%+v, %v), want Absent=true", bmRes, err)
	}
	if vRep, err := ms.VerifyActiveBitmap(ctx, ms, objmidx.DefaultBitmapVerifyOptions()); err != nil || !vRep.Absent {
		t.Fatalf("VerifyActiveBitmap(OpenTree) = (%+v, %v), want Absent=true", vRep, err)
	}
	// VerifyPackHandle does not re-stat open pack handles on either MemTree or host filesystem,
	// while still honoring context cancellation; pack loss is reflected after Rescan.
	relH3 := &testPackHandle{name: h3.name, packPath: stem3 + ".pack", idx: h3.idx, indexed: h3.indexed}
	if okHandle, err := ms.VerifyPackHandle(ctx, b3.ID(), relH3, 1); err != nil || !okHandle {
		t.Fatalf("VerifyPackHandle(present in MemTree) = (%v, %v), want (true, nil)", okHandle, err)
	}
	if err := memTree.Remove(ctx, stem3+".pack"); err != nil {
		t.Fatal(err)
	}
	if okHandle, err := ms.VerifyPackHandle(ctx, b3.ID(), relH3, 1); err != nil || !okHandle {
		t.Fatalf("VerifyPackHandle(open handle without stat) = (%v, %v), want (true, nil)", okHandle, err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ms.VerifyPackHandle(cctx, b3.ID(), relH3, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyPackHandle(canceled) = %v, want context.Canceled", err)
	}
}

type countingMIDXTree struct {
	filetree.Tree
	reads      atomic.Int64
	lstats     atomic.Int64
	onReadFile func(ctx context.Context, path string) error
}

func (c *countingMIDXTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	c.reads.Add(1)
	if c.onReadFile != nil {
		if err := c.onReadFile(ctx, path); err != nil {
			return nil, err
		}
	}
	return c.Tree.ReadFile(ctx, path)
}

func (c *countingMIDXTree) Lstat(ctx context.Context, path string) (filetree.EntryInfo, error) {
	c.lstats.Add(1)
	return c.Tree.Lstat(ctx, path)
}

func TestMIDXStoreWaitFreeCacheRefreshCancellationAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dir := t.TempDir()
	ps := newTestPackSource(dir, object.SHA1)
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx-cache-1\n"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx-cache-2\n"))
	h1 := ps.persistPack(t, ctx, b1)

	memTree := filetree.NewMem(filetree.MemOptions{})
	for _, ext := range []string{".pack", ".idx"} {
		raw, err := os.ReadFile(filepath.Join(dir, h1.Name()+ext))
		if err != nil {
			t.Fatal(err)
		}
		if err := memTree.PublishFile(ctx, h1.Name()+ext, raw, filetree.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	spy := &countingMIDXTree{Tree: memTree}
	ms, err := objmidx.OpenTree(ctx, spy, object.SHA1, ps, objmidx.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}

	// 1. Absent MIDX snapshot is cached: repeated lookups execute 0 storage ReadFile/Lstat calls.
	if ok, err := ms.Has(ctx, b1.ID()); err != nil || ok {
		t.Fatalf("Has(absent MIDX) = (%v, %v), want (false, nil)", ok, err)
	}
	spy.reads.Store(0)
	spy.lstats.Store(0)
	for range 10 {
		if ok, err := ms.Has(ctx, b1.ID()); err != nil || ok {
			t.Fatalf("cached absent Has = (%v, %v), want (false, nil)", ok, err)
		}
	}
	if spy.reads.Load() != 0 || spy.lstats.Load() != 0 {
		t.Fatalf("cached absent lookups performed reads=%d lstats=%d, want 0/0", spy.reads.Load(), spy.lstats.Load())
	}

	// 2. Writing via Store invalidates automatically; subsequent reads hit the wait-free snapshot with 0 storage calls.
	if _, err := ms.Write(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if ok, err := ms.Has(ctx, b1.ID()); err != nil || !ok {
		t.Fatalf("Has(present MIDX) = (%v, %v), want (true, nil)", ok, err)
	}
	spy.reads.Store(0)
	spy.lstats.Store(0)
	for range 10 {
		if ok, err := ms.Has(ctx, b1.ID()); err != nil || !ok {
			t.Fatalf("cached present Has = (%v, %v), want (true, nil)", ok, err)
		}
	}
	if spy.reads.Load() != 0 || spy.lstats.Load() != 0 {
		t.Fatalf("cached present lookups performed reads=%d lstats=%d, want 0/0", spy.reads.Load(), spy.lstats.Load())
	}

	// 3. External mutation requires Refresh/InvalidateCache, and canceled ctx is honored before cache hit and during reload.
	if err := memTree.Remove(ctx, "multi-pack-index"); err != nil {
		t.Fatal(err)
	}
	if ok, err := ms.Has(ctx, b1.ID()); err != nil || !ok {
		t.Fatalf("Has before Refresh = (%v, %v), want cached (true, nil)", ok, err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := ms.Refresh(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Refresh(canceled) = %v, want context.Canceled", err)
	}
	if _, err := ms.ActiveMIDXLayers(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("ActiveMIDXLayers(canceled) = %v, want context.Canceled", err)
	}
	if _, err := ms.MeasureUncoveredDir(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("MeasureUncoveredDir(canceled) = %v, want context.Canceled", err)
	}
	if err := ms.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if ok, err := ms.Has(ctx, b1.ID()); err != nil || ok {
		t.Fatalf("Has after remove + Refresh = (%v, %v), want (false, nil)", ok, err)
	}

	// 4. Nil receiver guards (ErrCapabilityUnavailable takes precedence over canceled ctx, matching objcommitgraph).
	var nilStore *objmidx.Store
	nilStore.InvalidateCache()
	if err := nilStore.Refresh(cctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("(*Store)(nil).Refresh(canceled) = %v, want ErrCapabilityUnavailable", err)
	}
	if err := nilStore.Refresh(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("(*Store)(nil).Refresh = %v, want ErrCapabilityUnavailable", err)
	}

	// 5. Concurrent readers + Write + Refresh under -race.
	h2 := ps.persistPack(t, ctx, b2)
	for _, ext := range []string{".pack", ".idx"} {
		raw, err := os.ReadFile(filepath.Join(dir, h2.Name()+ext))
		if err != nil {
			t.Fatal(err)
		}
		if err := memTree.PublishFile(ctx, h2.Name()+ext, raw, filetree.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ms.Write(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatalf("Write(2): %v", err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 30 {
				_, _ = ms.Has(ctx, b1.ID())
				_, _ = ms.ActiveMIDXLayers(ctx)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 15 {
			ms.InvalidateCache()
			_ = ms.Refresh(ctx)
		}
	}()
	wg.Wait()
	if ok, err := ms.Has(ctx, b2.ID()); err != nil || !ok {
		t.Fatalf("Has(b2) after concurrent refreshes = (%v, %v), want (true, nil)", ok, err)
	}

	// 6. Deterministic invalidation-during-load guard: if InvalidateCache fires while
	// activeMIDXSnapshot is reading from storage, the in-flight load must NOT store its stale snapshot.
	ms.InvalidateCache()
	var triggered atomic.Bool
	spy.onReadFile = func(_ context.Context, path string) error {
		if path == "multi-pack-index" && triggered.CompareAndSwap(false, true) {
			ms.InvalidateCache()
		}
		return nil
	}
	if layers, err := ms.ActiveMIDXLayers(ctx); err != nil || len(layers) != 1 {
		t.Fatalf("ActiveMIDXLayers during concurrent invalidation = (%d, %v), want (1, nil)", len(layers), err)
	}
	spy.onReadFile = nil
	spy.reads.Store(0)
	if layers, err := ms.ActiveMIDXLayers(ctx); err != nil || len(layers) != 1 {
		t.Fatalf("ActiveMIDXLayers after concurrent invalidation = (%d, %v), want (1, nil)", len(layers), err)
	}
	if spy.reads.Load() == 0 {
		t.Fatal("in-flight activeMIDXSnapshot load erroneously cached a snapshot across concurrent InvalidateCache")
	}

	// 7. Exported slice isolation: mutating slices returned by ActiveMIDX, ActiveLayers, or
	// ActiveMIDXLayers must NOT poison the cached snapshot.
	if err := memTree.Remove(ctx, "multi-pack-index"); err != nil {
		t.Fatal(err)
	}
	ms.InvalidateCache()
	inc1, err := ms.Write(ctx, midx.CandidateWriteOptions{Incremental: true, PackSubset: []string{h1.Name() + ".idx"}})
	if err != nil || len(inc1.ChainChecksums) != 1 {
		t.Fatalf("Write incremental layer 0 = (%+v, %v)", inc1, err)
	}
	inc2, err := ms.Write(ctx, midx.CandidateWriteOptions{Incremental: true})
	if err != nil || len(inc2.ChainChecksums) != 2 {
		t.Fatalf("Write incremental layer 1 = (%+v, %v)", inc2, err)
	}
	_, gotChain := ms.ActiveMIDX()
	if len(gotChain) != 2 {
		t.Fatalf("ActiveMIDX chain len = %d, want 2", len(gotChain))
	}
	gotChain[0], gotChain[1] = nil, nil
	gotLayers := ms.ActiveLayers()
	if len(gotLayers) != 2 || gotLayers[0] == nil || gotLayers[1] == nil {
		t.Fatalf("ActiveLayers poisoned by ActiveMIDX slice mutation: %v", gotLayers)
	}
	gotLayers[0] = nil
	gotCtxLayers, err := ms.ActiveMIDXLayers(ctx)
	if err != nil || len(gotCtxLayers) != 2 || gotCtxLayers[0] == nil || gotCtxLayers[1] == nil {
		t.Fatalf("ActiveMIDXLayers poisoned by ActiveLayers slice mutation: (%v, %v)", gotCtxLayers, err)
	}
	gotCtxLayers[1] = nil
	if ok, err := ms.Has(ctx, b2.ID()); err != nil || !ok {
		t.Fatalf("Has(b2) poisoned by ActiveMIDXLayers slice mutation = (%v, %v)", ok, err)
	}

	// 8. Transient non-os.ErrNotExist I/O errors on chain layer 0 or layer 1 must NOT be cached.
	layer0Rel := fmt.Sprintf("multi-pack-index.d/multi-pack-index-%s.midx", inc2.ChainChecksums[0])
	layer1Rel := fmt.Sprintf("multi-pack-index.d/multi-pack-index-%s.midx", inc2.ChainChecksums[1])
	for _, targetLayer := range []string{layer0Rel, layer1Rel} {
		ms.InvalidateCache()
		var failOnce atomic.Bool
		spy.onReadFile = func(_ context.Context, path string) error {
			if path == targetLayer && failOnce.CompareAndSwap(false, true) {
				return errors.New("transient EIO")
			}
			return nil
		}
		_, err := ms.ActiveMIDXLayers(ctx)
		if err != nil {
			t.Fatalf("ActiveMIDXLayers during transient error on %s: %v", targetLayer, err)
		}
		spy.onReadFile = nil
		// Next lookup must recover full 2-layer chain automatically without Refresh/InvalidateCache!
		recovered, err := ms.ActiveMIDXLayers(ctx)
		if err != nil || len(recovered) != 2 {
			t.Fatalf("ActiveMIDXLayers after transient error on %s = (%d layers, %v), want 2 layers", targetLayer, len(recovered), err)
		}
	}

	// 9. Mid-operation ctx cancellation inside LockChainIfNeeded and VerifyPhysical returns context.Canceled (not ErrStorageFailure).
	midCtx, midCancel := context.WithCancel(ctx)
	spy.onReadFile = func(_ context.Context, _ string) error {
		midCancel()
		return context.Canceled
	}
	if _, err := ms.LockChainIfNeeded(midCtx, false, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("LockChainIfNeeded mid-read cancel = %v, want context.Canceled", err)
	}
	midCtx2, midCancel2 := context.WithCancel(ctx)
	spy.onReadFile = func(_ context.Context, _ string) error {
		midCancel2()
		return context.Canceled
	}
	if _, err := ms.VerifyPhysical(midCtx2); !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyPhysical mid-read cancel = %v, want context.Canceled", err)
	}
	spy.onReadFile = nil

	// 10. Standalone objmidx.Store automatically reloads a replaced multi-pack-index
	// when packStore membership changes, without requiring manual InvalidateCache().
	extDir := t.TempDir()
	extPS := newTestPackSource(extDir, object.SHA1)
	bOld, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ext-repack-old\n"))
	bNew, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ext-repack-new\n"))
	hOld := extPS.persistPack(t, ctx, bOld)
	extMS1, err := objmidx.Open(ctx, extDir, object.SHA1, extPS, objmidx.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := extMS1.Write(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	// Reader instance caches MIDX_1.
	extReader, err := objmidx.Open(ctx, extDir, object.SHA1, extPS, objmidx.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := extReader.Has(ctx, bOld.ID()); err != nil || !ok {
		t.Fatalf("initial extReader.Has(bOld) = (%v, %v)", ok, err)
	}
	// Adding an uncovered pack triggers RefreshIfMIDXChanged on extReader.Has; when
	// multi-pack-index on disk is unchanged, curStamp.equal(snap.stamp) preserves the cached *midx.Decoded.
	decBefore, _ := extReader.ActiveMIDX()
	bUncovered, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ext-uncovered-pack\n"))
	hUncovered := extPS.persistPack(t, ctx, bUncovered)
	if ok, err := extReader.Has(ctx, bUncovered.ID()); err != nil || ok {
		t.Fatalf("extReader.Has(bUncovered) = (%v, %v), want (false, nil)", ok, err)
	}
	if decAfter, _ := extReader.ActiveMIDX(); decBefore == nil || decAfter != decBefore {
		t.Fatalf("unchanged multi-pack-index invalidated cached MIDX snapshot (%p -> %p)", decBefore, decAfter)
	}
	_ = os.Remove(hUncovered.PackPath())
	_ = os.Remove(filepath.Join(extDir, hUncovered.Name()+".idx"))
	if err := extPS.Rescan(ctx); err != nil {
		t.Fatal(err)
	}
	// Simulate external repack: remove hOld, write hNew + MIDX_2 via extMS1 without notifying extReader.
	if err := os.Remove(hOld.PackPath()); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(extDir, hOld.Name()+".idx"))
	if err := extPS.Rescan(ctx); err != nil {
		t.Fatal(err)
	}
	extPS.persistPack(t, ctx, bOld, bNew)
	if _, err := extMS1.Write(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if ok, err := extReader.Has(ctx, bNew.ID()); err != nil || !ok {
		t.Fatalf("extReader.Has(bNew) after external repack = (%v, %v), want (true, nil)", ok, err)
	}

	// 11. Standalone objmidx.Store also reloads a rewritten multi-pack-index when a new pack
	// is added without removing existing packs (pack-set growth with unchanged old packs).
	bAppended, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ext-pack-appended\n"))
	extPS.persistPack(t, ctx, bAppended)
	if _, err := extMS1.Write(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if ok, err := extReader.Has(ctx, bAppended.ID()); err != nil || !ok {
		t.Fatalf("extReader.Has(bAppended) after external pack addition + MIDX rewrite = (%v, %v), want (true, nil)", ok, err)
	}

	// 12. Same-size, same-mtime atomic inode replacement of multi-pack-index on an OS
	// directory (while previously indexed packs remain present) is detected via
	// FileIdentity in RefreshIfMIDXChanged.
	bSameLenA, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx-same-len-A\n"))
	bSameLenB, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx-same-len-B\n"))

	idDirA := t.TempDir()
	psA := newTestPackSource(idDirA, object.SHA1)
	psA.persistPack(t, ctx, bSameLenA)
	msAWriter, err := objmidx.Open(ctx, idDirA, object.SHA1, psA, objmidx.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := msAWriter.Write(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	idMIDXPath := filepath.Join(idDirA, "multi-pack-index")
	origMIDXFI, err := os.Stat(idMIDXPath)
	if err != nil {
		t.Fatal(err)
	}
	origMIDXBytes, err := os.ReadFile(idMIDXPath)
	if err != nil {
		t.Fatal(err)
	}

	msAReader, err := objmidx.Open(ctx, idDirA, object.SHA1, psA, objmidx.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := msAReader.Has(ctx, bSameLenA.ID()); err != nil || !ok {
		t.Fatalf("msAReader.Has(bSameLenA) = (%v, %v), want (true, nil)", ok, err)
	}

	// Build a 1-pack MIDX for bSameLenB in a scratch dir so it has identical byte length
	// to MIDX_1 while keeping bSameLenA's pack present in psA (forcing the RefreshIfMIDXChanged branch).
	scratchBDir := t.TempDir()
	psBOnly := newTestPackSource(scratchBDir, object.SHA1)
	psBOnly.persistPack(t, ctx, bSameLenB)
	msBWriter, err := objmidx.Open(ctx, scratchBDir, object.SHA1, psBOnly, objmidx.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	wResB, err := msBWriter.Write(ctx, midx.CandidateWriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	newMIDXBytes, err := os.ReadFile(filepath.Join(scratchBDir, "multi-pack-index"))
	if err != nil {
		t.Fatal(err)
	}
	if len(newMIDXBytes) != len(origMIDXBytes) {
		t.Fatalf("multi-pack-index size mismatch (%d vs %d)", len(newMIDXBytes), len(origMIDXBytes))
	}

	psA.persistPack(t, ctx, bSameLenB)
	tmpMIDX := idMIDXPath + ".repl"
	if err := os.WriteFile(tmpMIDX, newMIDXBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmpMIDX, origMIDXFI.ModTime(), origMIDXFI.ModTime()); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(idMIDXPath, 0o644)
	if err := os.Rename(tmpMIDX, idMIDXPath); err != nil {
		t.Fatal(err)
	}
	if ok, err := msAReader.Has(ctx, bSameLenB.ID()); err != nil || !ok {
		t.Fatalf("msAReader.Has(bSameLenB) after same-size/same-mtime MIDX inode replacement = (%v, %v), want (true, nil)", ok, err)
	}
	if decAfterB, _ := msAReader.ActiveMIDX(); decAfterB == nil || decAfterB.Checksum != wResB.Checksum {
		t.Fatalf("msAReader.ActiveMIDX() after same-size/same-mtime MIDX inode replacement did not reload new MIDX checksum %s", wResB.Checksum)
	}
}

func TestMIDXStoreReadHeaderAndOpenObjectSizedDirect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	ps := newTestPackSource(dir, object.SHA1)
	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("objmidx-direct-open-sized\n"))
	if err != nil {
		t.Fatal(err)
	}
	missing, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("objmidx-missing\n"))
	wrongFmt, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("objmidx-sha256\n"))
	ps.persistPack(t, ctx, b1)

	ms, err := objmidx.Open(ctx, dir, object.SHA1, ps, objmidx.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ms.Write(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatal(err)
	}

	kind, sz, err := ms.ReadHeader(ctx, b1.ID())
	if err != nil || kind != object.KindBlob || sz != uint64(len("objmidx-direct-open-sized\n")) {
		t.Fatalf("ReadHeader = (%v, %d, %v)", kind, sz, err)
	}
	oKind, oSz, rc, err := ms.OpenObjectSized(ctx, b1.ID())
	if err != nil || oKind != object.KindBlob || oSz != sz {
		t.Fatalf("OpenObjectSized = (%v, %d, %v)", oKind, oSz, err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(got) != "objmidx-direct-open-sized\n" {
		t.Fatalf("OpenObjectSized ReadAll = (%q, %v)", got, err)
	}
	if _, _, err := ms.ReadHeader(ctx, missing.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("ReadHeader(missing) = %v, want ErrNotFound", err)
	}
	if _, _, _, err := ms.OpenObjectSized(ctx, wrongFmt.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("OpenObjectSized(wrongFmt) = %v, want ErrFormatMismatch", err)
	}
}
