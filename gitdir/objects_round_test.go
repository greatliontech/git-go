package gitdir_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/stores/object/loose"
	"github.com/greatliontech/git-go/stores/object/pack"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFSStoreRemovalRoundPrecedenceRewritesAndCollection(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	if err := os.MkdirAll(filepath.Join(objectsDir, "pack"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(objectsDir, "info"), 0o777); err != nil {
		t.Fatal(err)
	}

	clk := newFSManualClock(time.Unix(1700000000, 0).UTC())
	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
		SharedDir: repoDir,
		Clock:     clk,
	})
	if err != nil {
		t.Fatalf("gitdir.OpenObjects: %v", err)
	}

	// 1. Opening precedence: precious -> invalid rewrite -> invalid pack options -> cancelled (REQ-object-directory-round-precedence, REQ-object-removal-pack-options-invalid).
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	badWindow := -1
	store.SetPrecious(true)
	if _, err := store.RunRemovalRound(cancelCtx, repack.RemovalRoundOptions{
		Rewrite: repack.RewriteGeometric, // missing factor
		Pack:    corepack.WriteOptions{Window: badWindow},
	}); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("expected ErrRemovalRefused first, got %v", err)
	}
	store.SetPrecious(false)
	if _, err := store.RunRemovalRound(cancelCtx, repack.RemovalRoundOptions{
		Rewrite: repack.RewriteGeometric, // GeometricFactor=0 invalid
		Pack:    corepack.WriteOptions{Window: badWindow},
	}); !errors.Is(err, repack.ErrInvalidRewriteSelection) {
		t.Fatalf("expected ErrInvalidRewriteSelection ahead of pack options and cancel, got %v", err)
	}
	if _, err := store.RunRemovalRound(cancelCtx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteAllIntoOne,
		Pack:      corepack.WriteOptions{Window: badWindow},
	}); !errors.Is(err, corepack.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions ahead of cancel, got %v", err)
	}
	if _, err := store.RunRemovalRound(cancelCtx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteAllIntoOne,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// 2. Persist reachable loose subgraph (blob -> tree -> commit) + unreachable loose blobs (young + old).
	reachBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("reachable-content\n"))
	if err != nil {
		t.Fatal(err)
	}
	entry, err := object.NewEntry("file.txt", object.ModeRegular, reachBlob)
	if err != nil {
		t.Fatal(err)
	}
	reachTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	if err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{
		Name:  "Maintainer",
		Email: "maint@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	reachCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      reachTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("root commit\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Persist individually so each lands as a loose file!
	for _, o := range []object.Object{reachBlob, reachTree, reachCommit} {
		if err := store.Persist(ctx, o); err != nil {
			t.Fatalf("Persist(%s): %v", o.ID(), err)
		}
	}
	roots := []gc.RootSource{gc.StaticRoots(reachCommit.ID())}

	oldExpiredBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("old-expired-unreachable\n"))
	if err := store.Persist(ctx, oldExpiredBlob); err != nil {
		t.Fatal(err)
	}

	clk.Advance(10 * time.Minute)
	youngUnreachBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("young-kept-unreachable\n"))
	if err := store.Persist(ctx, youngUnreachBlob); err != nil {
		t.Fatal(err)
	}
	extraLooseBatchBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("loose-batch-blob\n"))
	if err := store.Persist(ctx, extraLooseBatchBlob); err != nil {
		t.Fatal(err)
	}

	// 3. RewriteLooseIntoOne with KeepRedundant=true writes pack while keeping loose files,
	// then RewriteRetireCovered retires the covered loose files (REQ-object-removal-rewrite-loose, REQ-object-removal-rewrite-retirement, REQ-object-removal-retire-covered).
	resLooseNoRetire, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		RootSources:   roots,
		Retention:     gc.RetentionRetainAll,
		Rewrite:       repack.RewriteLooseIntoOne,
		KeepRedundant: true,
	})
	if err != nil {
		t.Fatalf("RewriteLooseIntoOne(KeepRedundant): %v", err)
	}
	if len(resLooseNoRetire.WrittenPacks) != 1 {
		t.Fatalf("expected 1 written pack, got %v", resLooseNoRetire.WrittenPacks)
	}
	reachCommitLoosePath, _ := objloose.ObjectPath(objectsDir, reachCommit.ID())
	if _, err := os.Stat(reachCommitLoosePath); err != nil {
		t.Fatalf("expected loose file retained when KeepRedundant=true: %v", err)
	}

	resPrunePacked, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		RootSources: roots,
		Retention:   gc.RetentionRetainAll,
		Rewrite:     repack.RewriteRetireCovered,
	})
	if err != nil {
		t.Fatalf("RewriteRetireCovered: %v", err)
	}
	if !resPrunePacked.Switched {
		t.Fatalf("expected Switched=true when retiring covered loose files")
	}
	if _, err := os.Stat(reachCommitLoosePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected covered loose file unlinked, got %v", err)
	}

	// 4. RewriteLooseBatch with BatchBound=1 packs at most 1 remaining loose object (REQ-object-removal-rewrite-loose-batch).
	resBatch, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		RootSources: roots,
		Retention:   gc.RetentionRetainAll,
		Rewrite:     repack.RewriteLooseBatch,
		BatchBound:  1,
	})
	if err != nil {
		t.Fatalf("RewriteLooseBatch: %v", err)
	}
	if len(resBatch.WrittenPacks) != 1 {
		t.Fatalf("expected 1 batch pack written, got %v", resBatch.WrittenPacks)
	}

	// 5. Stage expired tmp_pack_*, tmp_obj_*, incoming-*, and an orphaned pack-deadbeef.rev file,
	// and write an active MIDX so the collection round must lock and retire the MIDX too
	// (REQ-object-removal-staged, REQ-object-directory-round-orphans, REQ-object-directory-midx-retire, REQ-object-directory-round-midx-lock).
	expiredTime := clk.Now().Add(-2 * time.Hour)
	tmpObjFile := filepath.Join(objectsDir, "tmp_obj_stale123")
	tmpPackFile := filepath.Join(objectsDir, "pack", "tmp_pack_stale456")
	incomingDir := filepath.Join(objectsDir, "incoming-abc")
	orphanSidecar := filepath.Join(objectsDir, "pack", "pack-0123456789abcdef0123456789abcdef01234567.rev")
	for _, p := range []string{tmpObjFile, tmpPackFile, orphanSidecar} {
		if err := os.WriteFile(p, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, expiredTime, expiredTime)
	}
	if err := os.MkdirAll(incomingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(incomingDir, expiredTime, expiredTime)

	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{WriteReverseIndex: true}); err != nil {
		t.Fatalf("WriteMIDX before GC: %v", err)
	}

	// 6. Run ordinary collection round with SeparateCruft=true, ExpireToPrefix, and Observer (REQ-object-directory-round-gather, REQ-object-directory-round-cruft, REQ-object-directory-round-expire-to, REQ-object-removal-observer).
	expireDir := filepath.Join(t.TempDir(), "expired-backup")
	if err := os.MkdirAll(expireDir, 0o777); err != nil {
		t.Fatal(err)
	}
	expirePrefix := filepath.Join(expireDir, "pack")
	var observed []object.ID
	clk.Advance(time.Minute) // now = t0 + 11m; GracePeriod = 5m -> oldExpiredBlob (t0) is expired, youngUnreachBlob & extraLooseBatchBlob (t0+10m) are kept as cruft!

	gcRes, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		RootSources:           roots,
		Retention:             gc.RetentionRemoveRemovable,
		Rewrite:               repack.RewriteAllIntoOne,
		SeparateCruft:         true,
		GracePeriod:           5 * time.Minute,
		ExpireToPrefix:        expirePrefix,
		PackWriteReverseIndex: true,
		Observer: func(id object.ID) error {
			observed = append(observed, id)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("GC RunRemovalRound: %v", err)
	}
	if !slices.Contains(gcRes.Removed, oldExpiredBlob.ID()) {
		t.Fatalf("expected oldExpiredBlob removed, got Removed=%v", gcRes.Removed)
	}
	if !slices.Contains(gcRes.Retained, youngUnreachBlob.ID()) || !slices.Contains(gcRes.Retained, reachCommit.ID()) {
		t.Fatalf("expected youngUnreachBlob and reachCommit retained, got Retained=%v", gcRes.Retained)
	}
	if !slices.Equal(observed, gcRes.Retained) {
		t.Fatalf("Observer received %v, want %v", observed, gcRes.Retained)
	}
	if len(gcRes.ExportedPacks) != 1 {
		t.Fatalf("expected 1 exported backup pack for ExpireToPrefix, got %v", gcRes.ExportedPacks)
	}
	if has, err := store.Has(ctx, oldExpiredBlob.ID()); err != nil || has {
		t.Fatalf("Has(oldExpiredBlob) after GC = (%v, %v), want false", has, err)
	}

	// Verify temporaries, orphan sidecar, and invalidated MIDX were reclaimed!
	for _, p := range []string{tmpObjFile, tmpPackFile, incomingDir, orphanSidecar, filepath.Join(objectsDir, "pack", "multi-pack-index")} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s reclaimed/retired during GC round, got err=%v", p, err)
		}
	}

	// Verify youngUnreachBlob is in a cruft pack with preserved .mtimes age (t0 + 10m) (REQ-object-directory-round-cruft, REQ-object-directory-retire-age).
	gotYoungAge, err := store.Age(ctx, youngUnreachBlob.ID())
	if err != nil || gotYoungAge.Unix() != 1700000600 {
		t.Fatalf("Age(youngUnreachBlob) = (%v, %v), want 1700000600", gotYoungAge, err)
	}

	// 7. RewriteLoosenUnreachable loosens youngUnreachBlob & extraLooseBatchBlob back to loose files with preserved mtime (REQ-object-removal-rewrite-loosen, REQ-object-directory-round-loosen).
	loosenRes, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		RootSources: roots,
		Retention:   gc.RetentionRetainAll,
		Rewrite:     repack.RewriteLoosenUnreachable,
	})
	if err != nil {
		t.Fatalf("RewriteLoosenUnreachable: %v", err)
	}
	if !slices.Contains(loosenRes.LoosenedIDs, youngUnreachBlob.ID()) {
		t.Fatalf("expected youngUnreachBlob in LoosenedIDs, got %v", loosenRes.LoosenedIDs)
	}
	youngLoosePath, _ := objloose.ObjectPath(objectsDir, youngUnreachBlob.ID())
	if fi, err := os.Stat(youngLoosePath); err != nil || fi.ModTime().Unix() != 1700000600 {
		t.Fatalf("loosened file stat = (%v, %v), want mtime 1700000600", fi, err)
	}

	// 8. RewritePackLooseUnreachable packs unreachable loose objects into a new pack without rewriting
	// existing packs or retiring reachable loose files, then RewriteKeepUnreachable compacts all into one
	// (REQ-object-removal-rewrite-pack-loose, REQ-object-removal-rewrite-keep-unreachable).
	reachLooseBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("reachable-loose-kept-loose\n"))
	if err := store.Persist(ctx, reachLooseBlob); err != nil {
		t.Fatalf("Persist(reachLooseBlob): %v", err)
	}
	reachLoosePath, _ := objloose.ObjectPath(objectsDir, reachLooseBlob.ID())
	packsBeforePackLoose := store.Packs()
	if len(packsBeforePackLoose) == 0 {
		t.Fatal("expected existing pack before RewritePackLooseUnreachable")
	}
	packLooseRoots := append(slices.Clone(roots), gc.StaticRoots(reachLooseBlob.ID()))
	plRes, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		RootSources: packLooseRoots,
		Retention:   gc.RetentionRetainAll,
		Rewrite:     repack.RewritePackLooseUnreachable,
	})
	if err != nil {
		t.Fatalf("RewritePackLooseUnreachable: %v", err)
	}
	if len(plRes.RetiredPacks) != 0 || len(plRes.WrittenPacks) != 1 {
		t.Fatalf("RewritePackLooseUnreachable = %+v, want 0 retired packs and 1 written pack", plRes)
	}
	for _, pf := range packsBeforePackLoose {
		if _, stErr := os.Stat(pf.PackPath()); stErr != nil {
			t.Fatalf("existing pack %s was rewritten/removed by RewritePackLooseUnreachable: %v", pf.PackPath(), stErr)
		}
	}
	if _, stErr := os.Stat(youngLoosePath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected unreachable loose file %s retired after RewritePackLooseUnreachable, got %v", youngLoosePath, stErr)
	}
	if _, stErr := os.Stat(reachLoosePath); stErr != nil {
		t.Fatalf("expected reachable loose file %s preserved by RewritePackLooseUnreachable: %v", reachLoosePath, stErr)
	}

	keepUnreachRes, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		RootSources: packLooseRoots,
		Retention:   gc.RetentionRetainAll,
		Rewrite:     repack.RewriteKeepUnreachable,
	})
	if err != nil {
		t.Fatalf("RewriteKeepUnreachable: %v", err)
	}
	if len(keepUnreachRes.WrittenPacks) != 1 {
		t.Fatalf("RewriteKeepUnreachable WrittenPacks = %v, want 1 combined pack", keepUnreachRes.WrittenPacks)
	}
}

func TestFSStoreGeometricFilterPinsKeepRawCopyAndSplit(t *testing.T) {
	ctx := context.Background()
	objectsDir := filepath.Join(t.TempDir(), "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Publish 3 packs violating geometric factor 2: sizes 4, 2, 2 -> smallest two (2+2=4) violate with 4 (4 < 2*4), so all 3 merge!
	// Also publish 1 .keep pack that must remain untouched and supply roots (REQ-object-directory-kept-roots, REQ-object-directory-keep-retain, REQ-object-removal-rewrite-geometric, REQ-object-removal-rewrite-extend).
	pfKeep, keepObjs := publishBlobPack(t, ctx, store, []string{"keep-root-blob\n"}, objpack.PackPublishOptions{Keep: true, KeepReason: "anchor"})
	_, _ = publishBlobPack(t, ctx, store, []string{"g1\n", "g2\n", "g3\n", "g4\n"}, objpack.PackPublishOptions{})
	_, _ = publishBlobPack(t, ctx, store, []string{"g5\n", "g6\n"}, objpack.PackPublishOptions{})
	_, pinObjs := publishBlobPack(t, ctx, store, []string{"g7\n", "g8\n"}, objpack.PackPublishOptions{})

	// Hold an active EntryPin on pinObjs[0] during geometric repack: replacement pack is written,
	// while the pinned pack's delisting is deferred until the pin is released and a subsequent round runs! (REQ-object-directory-pin-check, REQ-object-directory-pin-skip).
	se, avail, err := store.ReadStoredEntry(ctx, pinObjs[0].ID())
	if err != nil || !avail {
		t.Fatalf("ReadStoredEntry = (%v, %v), want available", avail, err)
	}

	geomRes, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:       gc.RetentionRetainAll,
		Rewrite:         repack.RewriteGeometric,
		GeometricFactor: 2,
	})
	if err != nil {
		_ = se.Close()
		t.Fatalf("RewriteGeometric with active pin: %v", err)
	}
	if len(geomRes.DeferredPacks) != 1 {
		_ = se.Close()
		t.Fatalf("expected 1 deferred pinned pack, got %v", geomRes.DeferredPacks)
	}
	// Release pin and run a RetainAll+RewriteNone round to complete deferred pack retirement!
	_ = se.Close()
	drainRes, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteNone,
	})
	if err != nil {
		t.Fatalf("drain deferred pack round: %v", err)
	}
	if len(drainRes.RetiredPacks) != 1 {
		t.Fatalf("expected 1 retired pack after releasing pin, got %v", drainRes.RetiredPacks)
	}
	// .keep pack must still exist untouched!
	if _, err := os.Stat(filepath.Join(objectsDir, "pack", pfKeep.Name()+".keep")); err != nil {
		t.Fatalf("expected .keep pack preserved: %v", err)
	}
	if has, err := store.Has(ctx, keepObjs[0].ID()); err != nil || !has {
		t.Fatalf("expected .keep object retained: (%v, %v)", has, err)
	}

	// 2. Test RewriteFilterOut with FilterToPrefix and PackMaxSize pack splitting (REQ-object-removal-rewrite-filter, REQ-object-removal-rewrite-splitting).
	rng := rand.New(rand.NewPCG(99, 101))
	for i := range 3 {
		buf := make([]byte, 2048)
		for j := range buf {
			buf[j] = byte(rng.Uint32())
		}
		buf[0] = byte(i)
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(buf))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Persist(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	filterDir := filepath.Join(t.TempDir(), "filtered-out")
	if err := os.MkdirAll(filterDir, 0o777); err != nil {
		t.Fatal(err)
	}
	splitPackOpts := corepack.DefaultWriteOptions()
	splitPackOpts.MaxPackSize = 3000
	filterRes, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:         gc.RetentionRetainAll,
		Rewrite:           repack.RewriteFilterOut,
		UnderlyingRewrite: repack.RewriteAllIntoOne,
		FilterToPrefix:    filepath.Join(filterDir, "pack"),
		Pack:              splitPackOpts,
		Filter: func(_ object.ID, kind object.Kind, size uint64) bool {
			return kind != object.KindBlob || size < 1000
		},
	})
	if err != nil {
		t.Fatalf("RewriteFilterOut: %v", err)
	}
	if len(filterRes.ExportedPacks) < 2 {
		t.Fatalf("expected split exported packs for >6KB filtered blobs at MaxSize=3000, got %v", filterRes.ExportedPacks)
	}

	// 3. Test REQ-object-removal-raw-copy: retain-all rewrite copies malformed commit bytes intact without failing on link parsing!
	malformedCommitPayload := []byte("not-a-valid-commit-header\n")
	malformedCommitID, err := object.HashObject(ctx, object.SHA1, object.KindCommit, int64(len(malformedCommitPayload)), bytes.NewReader(malformedCommitPayload))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeTestLooseFile(ctx, objectsDir, malformedCommitID, object.KindCommit, malformedCommitPayload, time.Now()); err != nil {
		t.Fatalf("writeTestLooseFile malformed commit: %v", err)
	}
	if _, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteAllIntoOne,
	}); err != nil {
		t.Fatalf("retain-all raw-copy round failed on malformed commit: %v", err)
	}
	gotMalformed, err := store.Object(ctx, malformedCommitID)
	if err != nil {
		t.Fatalf("Object(malformedCommitID) after repack: %v", err)
	}
	gotMalformedBytes, err := object.ReadAll(ctx, gotMalformed)
	if err != nil || !bytes.Equal(gotMalformedBytes, malformedCommitPayload) {
		t.Fatalf("raw-copied malformed commit bytes = (%q, %v), want %q", gotMalformedBytes, err, malformedCommitPayload)
	}

	// 4. Test REQ-object-directory-kept-roots and REQ-object-directory-keep-retain under RetentionRemoveRemovable:
	// an old loose blob referenced ONLY by a tree in a .keep pack must be retained as reachable!
	keepRootsDir := filepath.Join(t.TempDir(), "objects")
	_ = os.MkdirAll(filepath.Join(keepRootsDir, "pack"), 0o777)
	_ = os.MkdirAll(filepath.Join(keepRootsDir, "info"), 0o777)
	krClk := &fsManualClock{now: time.Unix(1700000000, 0), step: time.Second}
	krStore, err := gitdir.OpenObjects(ctx, keepRootsDir, object.SHA1, gitdir.ObjectOptions{Clock: krClk})
	if err != nil {
		t.Fatal(err)
	}
	oldTargetBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("only-reachable-via-keep-pack\n"))
	oldUnreachBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("completely-unreferenced-old-blob\n"))
	if _, err := writeTestLooseFile(ctx, keepRootsDir, oldTargetBlob.ID(), object.KindBlob, []byte("only-reachable-via-keep-pack\n"), krClk.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := writeTestLooseFile(ctx, keepRootsDir, oldUnreachBlob.ID(), object.KindBlob, []byte("completely-unreferenced-old-blob\n"), krClk.Now()); err != nil {
		t.Fatal(err)
	}
	keepTreeEntry, _ := object.NewEntry("kept.txt", object.ModeRegular, oldTargetBlob)
	keepTreeFull, _ := object.NewTree(ctx, object.SHA1, []object.Entry{keepTreeEntry})
	keepTreeRaw, _ := object.ReadAll(ctx, keepTreeFull)
	keepTreeStandalone, _ := object.NewLazyObject(keepTreeFull.ID(), object.KindTree, object.NewBytesContent(keepTreeRaw), nil)
	memSrc := newTestMemStore(object.SHA1)
	if err := memSrc.Persist(ctx, keepTreeStandalone); err != nil {
		t.Fatal(err)
	}
	wRes, err := corepack.Write(ctx, memSrc, []object.ID{keepTreeFull.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := krStore.PublishPackBytes(ctx, wRes.PackBytes, objpack.PackPublishOptions{Keep: true, KeepReason: "roots"}); err != nil {
		t.Fatal(err)
	}
	krClk.Advance(2 * time.Hour)
	krRes, err := krStore.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:   gc.RetentionRemoveRemovable,
		GracePeriod: time.Minute,
	})
	if err != nil {
		t.Fatalf("keep-roots collection round: %v", err)
	}
	if !slices.Contains(krRes.Retained, oldTargetBlob.ID()) || slices.Contains(krRes.Removed, oldTargetBlob.ID()) {
		t.Fatalf("expected oldTargetBlob reachable from .keep pack to be retained, got Retained=%v Removed=%v", krRes.Retained, krRes.Removed)
	}
	if !slices.Contains(krRes.Removed, oldUnreachBlob.ID()) {
		t.Fatalf("expected oldUnreachBlob removed, got Removed=%v", krRes.Removed)
	}
}

func TestFSStoreMultiHandleGcPidFencingLockWaitAlternatesAndFutureAge(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	_ = os.MkdirAll(filepath.Join(objectsDir, "pack"), 0o777)
	_ = os.MkdirAll(filepath.Join(objectsDir, "info"), 0o777)
	t0 := time.Unix(1700050000, 0).UTC()
	clk := newFSManualClock(t0)

	s1, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
		SharedDir:          repoDir,
		Clock:              clk,
		PromisorConfigured: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
		SharedDir:          repoDir,
		Clock:              clk,
		PromisorConfigured: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Multi-handle exclusive maintenance lock creates <repoDir>/gc.pid, blocks s2's bounded lock/round attempts,
	// and RunRemovalRound(HoldBound=0) waits unboundedly until released (REQ-object-directory-round-generation, REQ-object-removal-bounded).
	gcPidPath := filepath.Join(repoDir, "gc.pid")
	lockHeldCh := make(chan struct{})
	releaseLockCh := make(chan struct{})
	var releaseOnce sync.Once
	releaseLock := func() {
		releaseOnce.Do(func() { close(releaseLockCh) })
	}
	lockDoneCh := make(chan error, 1)
	var lockJoined bool
	go func() {
		lockDoneCh <- s1.HoldMaintenanceLock(ctx, gc.LockExclusive, time.Second, lockfile.PIDLockOptions{PID: 1, Hostname: "s1"}, func(_ context.Context, _ gc.MaintenanceHold) error {
			close(lockHeldCh)
			<-releaseLockCh
			return nil
		})
	}()
	defer func() {
		releaseLock()
		if !lockJoined {
			<-lockDoneCh
		}
	}()
	<-lockHeldCh
	if _, stErr := os.Stat(gcPidPath); stErr != nil {
		t.Fatalf("expected gc.pid present while s1 holds exclusive lock: %v", stErr)
	}
	if lErr := s2.HoldMaintenanceLock(ctx, gc.LockShared, 10*time.Millisecond, lockfile.PIDLockOptions{PID: 2, Hostname: "s2"}, func(_ context.Context, _ gc.MaintenanceHold) error {
		return nil
	}); !errors.Is(lErr, object.ErrLockHeld) {
		t.Fatalf("s2.HoldMaintenanceLock while s1 exclusive = %v, want ErrLockHeld", lErr)
	}
	if _, rErr := s2.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		HoldBound: 10 * time.Millisecond,
	}); !errors.Is(rErr, repack.ErrRoundAbandoned) {
		t.Fatalf("s2.RunRemovalRound(HoldBound=10ms) while s1 exclusive = %v, want ErrRoundAbandoned", rErr)
	}

	// Release s1 after 25ms while s2 waits with HoldBound == 0 (unbounded wait).
	cancelTimerCh := make(chan struct{})
	timerDoneCh := make(chan struct{})
	var timerJoined bool
	go func() {
		defer close(timerDoneCh)
		timer := time.NewTimer(25 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-cancelTimerCh:
		}
		releaseLock()
	}()
	defer func() {
		if !timerJoined {
			close(cancelTimerCh)
			<-timerDoneCh
		}
	}()
	if _, rErr := s2.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		HoldBound: 0,
	}); rErr != nil {
		t.Fatalf("s2.RunRemovalRound(HoldBound=0) waiting for s1 = %v, want nil", rErr)
	}
	<-timerDoneCh
	timerJoined = true
	hErr := <-lockDoneCh
	lockJoined = true
	if hErr != nil {
		t.Fatalf("s1.HoldMaintenanceLock: %v", hErr)
	}
	if _, stErr := os.Stat(gcPidPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected gc.pid cleaned up after lock release, got %v", stErr)
	}

	// 2. Cross-handle serialization: s2 paused after start snapshot while s1 switches must fail with ErrRoundAbandoned (REQ-object-removal-serial).
	bSeed, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("cross-handle-seed\n"))
	if err := s1.Persist(ctx, bSeed); err != nil {
		t.Fatal(err)
	}
	var overlapOnce2 bool
	if _, err := s2.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRemoveRemovable,
		Rewrite:   repack.RewriteAllIntoOne,
		RootSources: []gc.RootSource{gc.RootSourceFunc(func(hCtx context.Context) ([]object.ID, error) {
			if !overlapOnce2 {
				overlapOnce2 = true
				_, innerErr := s1.RunRemovalRound(hCtx, repack.RemovalRoundOptions{
					Retention: gc.RetentionRetainAll,
					Rewrite:   repack.RewriteAllIntoOne,
				})
				return nil, innerErr
			}
			return []object.ID{bSeed.ID()}, nil
		})},
	}); !errors.Is(err, repack.ErrRoundAbandoned) {
		t.Fatalf("cross-handle overlapping round got %v, want ErrRoundAbandoned", err)
	}

	// 3. Broken gc.pid fence under lock aborts with ErrLockHeld before pack delisting (REQ-object-removal-fenced).
	bExtra, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("fence-test-extra\n"))
	if err := s1.Persist(ctx, bExtra); err != nil {
		t.Fatal(err)
	}
	var fenceCalls int
	if _, err := s1.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRemoveRemovable,
		Rewrite:   repack.RewriteAllIntoOne,
		RootSources: []gc.RootSource{gc.RootSourceFunc(func(_ context.Context) ([]object.ID, error) {
			fenceCalls++
			if fenceCalls == 2 {
				if wErr := os.WriteFile(gcPidPath, []byte("999999 foreign-host"), 0o644); wErr != nil {
					return nil, wErr
				}
			}
			return []object.ID{bSeed.ID(), bExtra.ID()}, nil
		})},
	}); !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("RunRemovalRound with broken gc.pid fence = %v, want ErrLockHeld", err)
	}
	_ = os.Remove(gcPidPath)

	// 4. opts.Alternates supplies link targets during reachability walk, and future-aged unreferenced object (age > startTime)
	// is protected as young even when GracePeriod == 0 (REQ-object-removal-young, REQ-object-removal-closed).
	altMem := newTestMemStore(object.SHA1)
	altChildBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("held-only-in-opts-alternates\n"))
	if err := altMem.Persist(ctx, altChildBlob); err != nil {
		t.Fatal(err)
	}
	treeEntry, _ := object.NewEntry("alt.txt", object.ModeRegular, altChildBlob)
	treeFull, _ := object.NewTree(ctx, object.SHA1, []object.Entry{treeEntry})
	treeRaw, _ := object.ReadAll(ctx, treeFull)
	if _, err := writeTestLooseFile(ctx, objectsDir, treeFull.ID(), object.KindTree, treeRaw, time.Time{}); err != nil {
		t.Fatal(err)
	}

	// Persist a future-aged unreferenced loose object (mtime = t0 + 10m while store clock is t0).
	futureBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("future-aged-unreferenced\n"))
	if err := s1.Persist(ctx, futureBlob); err != nil {
		t.Fatal(err)
	}
	futureHex := futureBlob.ID().String()
	futureLoosePath := filepath.Join(objectsDir, futureHex[:2], futureHex[2:])
	futureTime := t0.Add(10 * time.Minute)
	if err := os.Chtimes(futureLoosePath, futureTime, futureTime); err != nil {
		t.Fatal(err)
	}

	altRoundRes, err := s1.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(bSeed.ID(), bExtra.ID(), treeFull.ID())},
		Retention:   gc.RetentionRemoveRemovable,
		GracePeriod: 0,
		Alternates:  []object.Reader{altMem},
	})
	if err != nil {
		t.Fatalf("RunRemovalRound with opts.Alternates + future-aged object: %v", err)
	}
	if len(altRoundRes.AbsentEdges) != 0 {
		t.Fatalf("expected 0 AbsentEdges with opts.Alternates, got %v", altRoundRes.AbsentEdges)
	}
	if !slices.Contains(altRoundRes.Retained, futureBlob.ID()) || slices.Contains(altRoundRes.Removed, futureBlob.ID()) {
		t.Fatalf("expected future-aged object %s retained under REQ-object-removal-young even at GracePeriod=0, got Retained=%v Removed=%v", futureBlob.ID(), altRoundRes.Retained, altRoundRes.Removed)
	}

	// 5. EvictPromisor preserves non-evicted object ages via .mtimes instead of resetting them to now (REQ-object-removal-age-kept, REQ-object-directory-retire-age).
	oldPackTime := t0.Add(-2 * time.Hour)
	evictLarge, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("large-promisor-blob-to-evict-during-age-preservation-check\n"))
	keepSmall, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("keep\n"))
	memPackSrc := newTestMemStore(object.SHA1)
	_ = memPackSrc.Persist(ctx, evictLarge, keepSmall)
	wRes, err := corepack.Write(ctx, memPackSrc, []object.ID{evictLarge.ID(), keepSmall.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.PublishPackBytes(ctx, wRes.PackBytes, objpack.PackPublishOptions{
		Promisor: true,
		ModTime:  oldPackTime,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := s1.EvictPromisor(ctx, repack.EvictPromisorOptions{
		PromisorIdentities: []string{"origin"},
		BlobSizeLimit:      20,
	}); err != nil {
		t.Fatalf("EvictPromisor: %v", err)
	}
	// Remove .promisor marks so keepSmall is no longer a promisor root, then run a removal round with GracePeriod = 1h at clock t0:
	// because keepSmall's 2h-old age was preserved across EvictPromisor, it MUST now expire and be removed!
	packEntries, err := os.ReadDir(filepath.Join(objectsDir, "pack"))
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range packEntries {
		if filepath.Ext(de.Name()) == ".promisor" {
			_ = os.Remove(filepath.Join(objectsDir, "pack", de.Name()))
		}
	}
	expireRes, err := s1.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:   gc.RetentionRemoveRemovable,
		GracePeriod: time.Hour,
		Alternates:  []object.Reader{altMem},
	})
	if err != nil {
		t.Fatalf("RunRemovalRound after EvictPromisor age check: %v", err)
	}
	if !slices.Contains(expireRes.Removed, keepSmall.ID()) {
		t.Fatalf("expected 2h-old keepSmall to expire under 1h GracePeriod (proving EvictPromisor preserved its age), got Removed=%v Retained=%v", expireRes.Removed, expireRes.Retained)
	}
}

func TestFSStoreDeferredPinSameStemEvictionAndUncoveredPackNonDeferral(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	_ = os.MkdirAll(filepath.Join(objectsDir, "pack"), 0o777)
	_ = os.MkdirAll(filepath.Join(objectsDir, "info"), 0o777)
	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
		SharedDir:          repoDir,
		PromisorConfigured: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Pinned promisor pack during EvictPromisor switch defers retirement while keeping the blob held;
	// releasing the pin and running RetainAll+RewriteNone must NOT unlink a same-stem replacement pack,
	// and a subsequent unpinned EvictPromisor must evict the blob to ErrPromised.
	pfProm, promObjs := publishBlobPack(t, ctx, store, []string{"pinned-during-evict-promisor-blob-payload\n"}, objpack.PackPublishOptions{
		Promisor: true,
	})
	promBlobID := promObjs[0].ID()

	var heldEntry corepack.StoredEntry
	var heldOpen bool
	defer func() {
		if heldOpen {
			_ = heldEntry.Close()
		}
	}()
	var availPin bool
	heldEntry, availPin, err = store.ReadStoredEntry(ctx, promBlobID)
	if err != nil || !availPin {
		t.Fatalf("ReadStoredEntry(promBlobID): avail=%v err=%v", availPin, err)
	}
	heldOpen = true
	evRound1, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:          gc.RetentionEvictPromisor,
		Rewrite:            repack.RewritePromisorEviction,
		PromisorIdentities: []string{"origin"},
		EvictedRefName:     "refs/promisor/evicted",
		BlobSizeLimit:      10,
	})
	if err != nil {
		t.Fatalf("RetentionEvictPromisor with pin in BeforeSwitch: %v", err)
	}
	if len(evRound1.DeferredPacks) != 1 || !slices.Contains(evRound1.Protected, promBlobID) || slices.Contains(evRound1.Evicted, promBlobID) {
		t.Fatalf("unexpected pinned eviction result: Deferred=%v Protected=%v Evicted=%v", evRound1.DeferredPacks, evRound1.Protected, evRound1.Evicted)
	}
	_ = heldEntry.Close()
	heldOpen = false

	retainRes, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteNone,
	})
	if err != nil {
		t.Fatalf("RetainAll+RewriteNone after releasing eviction pin: %v", err)
	}
	if len(retainRes.Removed) != 0 {
		t.Fatalf("expected 0 removed objects during RetainAll, got %v", retainRes.Removed)
	}
	if has, hErr := store.Has(ctx, promBlobID); hErr != nil || !has {
		t.Fatalf("Has(promBlob) after deferred same-stem retirement = (%v, %v), want (true, nil)", has, hErr)
	}
	if _, oErr := store.Object(ctx, promBlobID); oErr != nil {
		t.Fatalf("Object(promBlob) after deferred same-stem retirement: %v", oErr)
	}
	// Verify deferred flag on pfProm was cleared so ReadStoredEntry works again before final eviction.
	if seCheck, avail, rErr := store.ReadStoredEntry(ctx, promBlobID); rErr != nil || !avail {
		t.Fatalf("expected pfProm(%s) deferred status cleared, got avail=%v err=%v", pfProm.Name(), avail, rErr)
	} else {
		_ = seCheck.Close()
	}

	// Now evict unpinned: promBlob transitions cleanly to ErrPromised leaving a 0-entry .promisor anchor pack.
	evRes2, err := store.EvictPromisor(ctx, repack.EvictPromisorOptions{
		PromisorIdentities: []string{"origin"},
		EvictedRefName:     "refs/promisor/evicted",
		BlobSizeLimit:      10,
	})
	if err != nil {
		t.Fatalf("unpinned EvictPromisor: %v", err)
	}
	if !slices.Contains(evRes2.Evicted, promBlobID) {
		t.Fatalf("expected promBlob evicted on unpinned retry, got %v", evRes2.Evicted)
	}
	if _, oErr := store.Object(ctx, promBlobID); !errors.Is(oErr, promisor.ErrPromised) {
		t.Fatalf("Object(promBlob) after unpinned eviction = %v, want ErrPromised", oErr)
	}

	// Verify EvictPromisor respects Filter alone and combined BlobSizeLimit + Filter.
	_, filtObjs := publishBlobPack(t, ctx, store, []string{"filter-evict-a\n", "filter-keep-b\n"}, objpack.PackPublishOptions{
		Promisor: true,
	})
	evictByFilterID, keepByFilterID := filtObjs[0].ID(), filtObjs[1].ID()
	evFiltRes, err := store.EvictPromisor(ctx, repack.EvictPromisorOptions{
		PromisorIdentities: []string{"origin"},
		Filter: func(id object.ID, _ object.Kind, _ uint64) bool {
			return id != evictByFilterID
		},
	})
	if err != nil {
		t.Fatalf("EvictPromisor with Filter: %v", err)
	}
	if !slices.Contains(evFiltRes.Evicted, evictByFilterID) || slices.Contains(evFiltRes.Evicted, keepByFilterID) {
		t.Fatalf("EvictPromisor with Filter Evicted=%v, want [%s] without %s", evFiltRes.Evicted, evictByFilterID, keepByFilterID)
	}
	if err := store.Delete(ctx, keepByFilterID); err != nil {
		t.Fatalf("Delete(keepByFilterID): %v", err)
	}

	// 2. Uncovered pinned pack + 0-entry .promisor anchor pack during RewriteRetireCovered and RewriteAllIntoOne:
	// neither pack may be stripped from MIDX or spuriously marked deferred for deletion on a subsequent round.
	pfUncov, uncovObjs := publishBlobPack(t, ctx, store, []string{"uncovered-pinned-pack-payload\n"}, objpack.PackPublishOptions{})
	uncovID := uncovObjs[0].ID()
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{WriteReverseIndex: true}); err != nil {
		t.Fatalf("WriteMIDX: %v", err)
	}
	seUncov, avail, err := store.ReadStoredEntry(ctx, uncovID)
	if err != nil || !avail {
		t.Fatalf("ReadStoredEntry(uncov): avail=%v err=%v", avail, err)
	}
	retCovRes, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:            gc.RetentionRetainAll,
		Rewrite:              repack.RewriteRetireCovered,
		RetirementCandidates: []string{pfUncov.Name()},
	})
	_ = seUncov.Close()
	if err != nil {
		t.Fatalf("RewriteRetireCovered on uncovered pinned pack: %v", err)
	}
	if len(retCovRes.DeferredPacks) != 0 || len(retCovRes.RetiredPacks) != 0 {
		t.Fatalf("uncovered pinned pack must not be deferred or retired: Deferred=%v Retired=%v", retCovRes.DeferredPacks, retCovRes.RetiredPacks)
	}
	if vRep, vErr := store.VerifyMIDX(ctx); vErr != nil || len(vRep.Findings) != 0 {
		t.Fatalf("MIDX broken after RewriteRetireCovered on uncovered pinned pack: rep=%+v err=%v", vRep, vErr)
	}

	// Subsequent RetainAll+RewriteAllIntoOne and RetainAll+RewriteNone must keep both uncovID (held) and promBlobID (ErrPromised).
	if _, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteAllIntoOne,
	}); err != nil {
		t.Fatalf("RewriteAllIntoOne with 0-entry promisor anchor: %v", err)
	}
	if _, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteNone,
	}); err != nil {
		t.Fatalf("follow-up RetainAll+RewriteNone: %v", err)
	}
	if has, hErr := store.Has(ctx, uncovID); hErr != nil || !has {
		t.Fatalf("Has(uncovID) = (%v, %v), want (true, nil)", has, hErr)
	}
	if _, oErr := store.Object(ctx, promBlobID); !errors.Is(oErr, promisor.ErrPromised) {
		t.Fatalf("Object(promBlobID) = %v, want ErrPromised", oErr)
	}
}

func TestFSStoreFilterOutLooseIntoOneDeferredRetirementAndRetireCoveredCruftAge(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1700030000, 0).UTC()
	clk := newFSManualClock(t0)
	objectsDir := filepath.Join(t.TempDir(), "objects")
	_ = os.MkdirAll(filepath.Join(objectsDir, "pack"), 0o777)
	_ = os.MkdirAll(filepath.Join(objectsDir, "info"), 0o777)
	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}

	// 1. RewriteFilterOut + UnderlyingRewrite: RewriteLooseIntoOne partitions reachable loose-only objects
	// without re-packing already-packed loose objects or unreachable loose objects, exports filtered-out
	// objects to FilterToPrefix, and retains local copies in a separate pack.
	pfExisting, packedObjs := publishBlobPack(t, ctx, store, []string{"already-in-pack\n"}, objpack.PackPublishOptions{ModTime: t0})
	packedID := packedObjs[0].ID()
	if _, err := writeTestLooseFile(ctx, objectsDir, packedID, object.KindBlob, []byte("already-in-pack\n"), t0); err != nil {
		t.Fatal(err)
	}
	smallLoose, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("tiny\n")))
	largeLoose, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("large-loose-filtered-out-payload-exceeding-limit\n")))
	unreachLoose, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("unreachable-loose\n")))
	for _, lo := range []object.Object{smallLoose, largeLoose, unreachLoose} {
		if err := store.Persist(ctx, lo); err != nil {
			t.Fatal(err)
		}
	}
	extPrefix := filepath.Join(t.TempDir(), "ext", "pack")
	filterRes, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		RootSources:       []gc.RootSource{gc.StaticRoots(packedID, smallLoose.ID(), largeLoose.ID())},
		Retention:         gc.RetentionRetainAll,
		Rewrite:           repack.RewriteFilterOut,
		UnderlyingRewrite: repack.RewriteLooseIntoOne,
		Filter: func(_ object.ID, kind object.Kind, size uint64) bool {
			return kind != object.KindBlob || size < 20
		},
		FilterToPrefix: extPrefix,
	})
	if err != nil {
		t.Fatalf("RewriteFilterOut(RewriteLooseIntoOne): %v", err)
	}
	if len(filterRes.ExportedPacks) != 1 {
		t.Fatalf("ExportedPacks = %v, want 1 exported pack", filterRes.ExportedPacks)
	}
	if len(filterRes.WrittenPacks) != 2 {
		t.Fatalf("WrittenPacks = %v, want 2 separate local packs (kept vs filtered-out)", filterRes.WrittenPacks)
	}
	if len(filterRes.RetiredPacks) != 0 {
		t.Fatalf("RetiredPacks = %v, want existing pack %s left unretired", filterRes.RetiredPacks, pfExisting.Name())
	}
	for _, id := range []object.ID{packedID, smallLoose.ID(), largeLoose.ID(), unreachLoose.ID()} {
		if has, hErr := store.Has(ctx, id); hErr != nil || !has {
			t.Fatalf("Has(%s) = (%v, %v), want (true, nil)", id, has, hErr)
		}
	}
	unreachPath, _ := objloose.ObjectPath(objectsDir, unreachLoose.ID())
	if _, stErr := os.Stat(unreachPath); stErr != nil {
		t.Fatalf("expected unreachable loose file to remain untouched on disk, stat err=%v", stErr)
	}
	for _, retiredLooseID := range []object.ID{packedID, smallLoose.ID(), largeLoose.ID()} {
		lp, _ := objloose.ObjectPath(objectsDir, retiredLooseID)
		if _, stErr := os.Stat(lp); !errors.Is(stErr, os.ErrNotExist) {
			t.Fatalf("expected covered loose file %s to be retired, stat err=%v", retiredLooseID, stErr)
		}
	}

	// 2. RewriteLooseIntoOne retires packs deferred in an earlier round once their pins drain.
	store2Dir := filepath.Join(t.TempDir(), "objects2")
	_ = os.MkdirAll(filepath.Join(store2Dir, "pack"), 0o777)
	_ = os.MkdirAll(filepath.Join(store2Dir, "info"), 0o777)
	store2, err := gitdir.OpenObjects(ctx, store2Dir, object.SHA1, gitdir.ObjectOptions{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	pfPinned, pinObjs := publishBlobPack(t, ctx, store2, []string{"pinned-before-cover\n"}, objpack.PackPublishOptions{ModTime: t0})
	sePin, avail, err := store2.ReadStoredEntry(ctx, pinObjs[0].ID())
	if err != nil || !avail {
		t.Fatalf("ReadStoredEntry(pinObjs[0]): avail=%v err=%v", avail, err)
	}
	_, _ = publishBlobPack(t, ctx, store2, []string{"pinned-before-cover\n", "second-distinct-entry\n"}, objpack.PackPublishOptions{ModTime: t0})
	defRound, err := store2.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:            gc.RetentionRetainAll,
		Rewrite:              repack.RewriteRetireCovered,
		RetirementCandidates: []string{pfPinned.Name()},
	})
	if err != nil || len(defRound.DeferredPacks) != 1 {
		_ = sePin.Close()
		t.Fatalf("expected pfPinned deferred in RewriteRetireCovered, got Deferred=%v err=%v", defRound.DeferredPacks, err)
	}
	_ = sePin.Close()

	looseFollowRes, err := store2.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteLooseIntoOne,
	})
	if err != nil {
		t.Fatalf("RewriteLooseIntoOne after releasing deferred pin: %v", err)
	}
	if len(looseFollowRes.RetiredPacks) != 1 {
		t.Fatalf("expected RewriteLooseIntoOne to retire previously deferred pack, got RetiredPacks=%v", looseFollowRes.RetiredPacks)
	}

	// 3. RewriteRetireCovered rejects older .mtimes cruft coverage so young object age is never lost,
	// and does not touch covering-pack mtimes when a candidate fails coverage on a later entry.
	store3Dir := filepath.Join(t.TempDir(), "objects3")
	_ = os.MkdirAll(filepath.Join(store3Dir, "pack"), 0o777)
	_ = os.MkdirAll(filepath.Join(store3Dir, "info"), 0o777)
	store3, err := gitdir.OpenObjects(ctx, store3Dir, object.SHA1, gitdir.ObjectOptions{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	youngTime := t0.Add(10 * time.Minute)
	pfYoung, youngObjs := publishBlobPack(t, ctx, store3, []string{"young-covered-only-by-old-cruft\n"}, objpack.PackPublishOptions{
		ModTime: youngTime,
	})
	youngID := youngObjs[0].ID()
	_, _ = publishBlobPack(t, ctx, store3, []string{"young-covered-only-by-old-cruft\n", "cruft-companion\n"}, objpack.PackPublishOptions{
		ModTime: youngTime,
		CruftMtimes: map[object.ID]uint32{
			youngID: uint32(t0.Unix()),
		},
	})
	cruftCovRes, err := store3.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:            gc.RetentionRetainAll,
		Rewrite:              repack.RewriteRetireCovered,
		RetirementCandidates: []string{pfYoung.Name()},
	})
	if err != nil {
		t.Fatalf("RewriteRetireCovered against older cruft cover: %v", err)
	}
	if len(cruftCovRes.RetiredPacks) != 0 {
		t.Fatalf("pfYoung must not be retired when covered only by older .mtimes cruft entry: Retired=%v", cruftCovRes.RetiredPacks)
	}
	gotYoungAge, err := store3.Age(ctx, youngID)
	if err != nil || !gotYoungAge.Equal(youngTime) {
		t.Fatalf("Age(youngID) = (%v, %v), want %v", gotYoungAge, err, youngTime)
	}

	// Partial candidate [sharedObj, uncovObj] at youngTime with older ordinary pack [sharedObj] at t0:
	// candidate fails coverage on uncovObj, so older ordinary pack's mtime must remain t0 on disk!
	pfOldOrd, _ := publishBlobPack(t, ctx, store3, []string{"shared-partial-cand\n"}, objpack.PackPublishOptions{ModTime: t0})
	pfPartialCand, _ := publishBlobPack(t, ctx, store3, []string{"shared-partial-cand\n", "uncovered-second-entry\n"}, objpack.PackPublishOptions{ModTime: youngTime})
	partRes, err := store3.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:            gc.RetentionRetainAll,
		Rewrite:              repack.RewriteRetireCovered,
		RetirementCandidates: []string{pfPartialCand.Name()},
	})
	if err != nil || len(partRes.RetiredPacks) != 0 {
		t.Fatalf("partial candidate RewriteRetireCovered = (%+v, %v), want 0 retired", partRes, err)
	}
	fiOldOrd, err := os.Stat(filepath.Join(store3Dir, "pack", pfOldOrd.Name()+".pack"))
	if err != nil {
		t.Fatal(err)
	}
	if !fiOldOrd.ModTime().UTC().Truncate(time.Second).Equal(t0) {
		t.Fatalf("older covering pack mtime mutated to %v despite candidate failing coverage, want %v", fiOldOrd.ModTime().UTC(), t0)
	}
}

func TestFSStoreDeferredPackAgePreservationAndLatePinClosure(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1700070000, 0).UTC()
	youngTime := t0.Add(10 * time.Minute)
	clk := newFSManualClock(t0)

	// 1. Deferred pack covered only by an older ordinary pack raises the covering pack's mtime before unlinking.
	dir1 := filepath.Join(t.TempDir(), "objects1")
	_ = os.MkdirAll(filepath.Join(dir1, "pack"), 0o777)
	_ = os.MkdirAll(filepath.Join(dir1, "info"), 0o777)
	s1, err := gitdir.OpenObjects(ctx, dir1, object.SHA1, gitdir.ObjectOptions{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	pfYoungOrd, youngOrdObjs := publishBlobPack(t, ctx, s1, []string{"deferred-young-covered-by-old-ord\n"}, objpack.PackPublishOptions{ModTime: youngTime})
	ordID := youngOrdObjs[0].ID()
	seOrd, avail, err := s1.ReadStoredEntry(ctx, ordID)
	if err != nil || !avail {
		t.Fatalf("ReadStoredEntry(ordID): avail=%v err=%v", avail, err)
	}
	_, _ = publishBlobPack(t, ctx, s1, []string{"deferred-young-covered-by-old-ord\n", "ord-companion\n"}, objpack.PackPublishOptions{ModTime: t0})
	defRes1, err := s1.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:            gc.RetentionRetainAll,
		Rewrite:              repack.RewriteRetireCovered,
		RetirementCandidates: []string{pfYoungOrd.Name()},
	})
	if err != nil || len(defRes1.DeferredPacks) != 1 {
		_ = seOrd.Close()
		t.Fatalf("expected pfYoungOrd deferred, got Deferred=%v err=%v", defRes1.DeferredPacks, err)
	}
	_ = seOrd.Close()
	retRes1, err := s1.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteNone,
	})
	if err != nil || len(retRes1.RetiredPacks) != 1 {
		t.Fatalf("expected pfYoungOrd retired after pin release, got Retired=%v err=%v", retRes1.RetiredPacks, err)
	}
	if gotAge, aErr := s1.Age(ctx, ordID); aErr != nil || !gotAge.Equal(youngTime) {
		t.Fatalf("Age(ordID) after deferred retirement = (%v, %v), want %v", gotAge, aErr, youngTime)
	}

	// 2. Deferred pack covered only by an older loose file raises the loose file's mtime, and when covered only by
	// an older .mtimes cruft pack preserves the young age rather than falling back to the older cruft mtime.
	dir2 := filepath.Join(t.TempDir(), "objects2")
	_ = os.MkdirAll(filepath.Join(dir2, "pack"), 0o777)
	_ = os.MkdirAll(filepath.Join(dir2, "info"), 0o777)
	s2, err := gitdir.OpenObjects(ctx, dir2, object.SHA1, gitdir.ObjectOptions{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	pfYoungLoose, youngLooseObjs := publishBlobPack(t, ctx, s2, []string{"deferred-young-covered-by-old-loose\n"}, objpack.PackPublishOptions{ModTime: youngTime})
	looseID := youngLooseObjs[0].ID()
	seLoose, avail, err := s2.ReadStoredEntry(ctx, looseID)
	if err != nil || !avail {
		t.Fatalf("ReadStoredEntry(looseID): avail=%v err=%v", avail, err)
	}
	loosenRes, err := s2.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteLoosenUnreachable,
	})
	if err != nil || len(loosenRes.DeferredPacks) != 1 {
		_ = seLoose.Close()
		t.Fatalf("expected pfYoungLoose deferred during loosen, got Deferred=%v err=%v", loosenRes.DeferredPacks, err)
	}
	loosePath, err := objloose.ObjectPath(dir2, looseID)
	if err != nil {
		_ = seLoose.Close()
		t.Fatal(err)
	}
	if err := os.Chtimes(loosePath, t0, t0); err != nil {
		_ = seLoose.Close()
		t.Fatal(err)
	}
	_ = seLoose.Close()
	retRes2, err := s2.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteNone,
	})
	if err != nil || len(retRes2.RetiredPacks) != 1 {
		t.Fatalf("expected pfYoungLoose retired after pin release, got Retired=%v err=%v", retRes2.RetiredPacks, err)
	}
	if _, stErr := os.Stat(filepath.Join(dir2, "pack", pfYoungLoose.Name()+".idx")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected %s.idx unlinked, stat err=%v", pfYoungLoose.Name(), stErr)
	}
	if gotAge, aErr := s2.Age(ctx, looseID); aErr != nil || !gotAge.Equal(youngTime) {
		t.Fatalf("Age(looseID) after deferred retirement = (%v, %v), want %v", gotAge, aErr, youngTime)
	}

	dir3 := filepath.Join(t.TempDir(), "objects3")
	_ = os.MkdirAll(filepath.Join(dir3, "pack"), 0o777)
	_ = os.MkdirAll(filepath.Join(dir3, "info"), 0o777)
	s3, err := gitdir.OpenObjects(ctx, dir3, object.SHA1, gitdir.ObjectOptions{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	// Use a 2-object candidate pack [cruftCovID, companionID] where companionID is covered at youngTime while
	// cruftCovID is covered only by an older .mtimes cruft pack, forcing a distinct 1-object replacement cruft pack.
	pfYoungCruftCand, youngCruftObjs := publishBlobPack(t, ctx, s3, []string{"deferred-young-only-old-cruft\n", "deferred-young-already-covered\n"}, objpack.PackPublishOptions{ModTime: youngTime})
	cruftCovID := youngCruftObjs[0].ID()
	alreadyCovID := youngCruftObjs[1].ID()
	seCruft, avail, err := s3.ReadStoredEntry(ctx, cruftCovID)
	if err != nil || !avail {
		t.Fatalf("ReadStoredEntry(cruftCovID): avail=%v err=%v", avail, err)
	}
	loosenCruftRes, err := s3.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteLoosenUnreachable,
	})
	if err != nil || len(loosenCruftRes.DeferredPacks) != 1 {
		_ = seCruft.Close()
		t.Fatalf("expected pfYoungCruftCand deferred, got Deferred=%v err=%v", loosenCruftRes.DeferredPacks, err)
	}
	cruftLoosePath, _ := objloose.ObjectPath(dir3, cruftCovID)
	_ = os.Remove(cruftLoosePath)
	_, _ = publishBlobPack(t, ctx, s3, []string{"deferred-young-only-old-cruft\n", "cruft-other-filler\n"}, objpack.PackPublishOptions{
		ModTime: youngTime,
		CruftMtimes: map[object.ID]uint32{
			cruftCovID: uint32(t0.Unix()),
		},
	})
	_ = seCruft.Close()
	retRes3, err := s3.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteNone,
	})
	if err != nil || len(retRes3.RetiredPacks) != 1 || len(retRes3.WrittenPacks) != 1 {
		t.Fatalf("expected pfYoungCruftCand retired via 1 replacement cruft pack, got Retired=%v Written=%v err=%v", retRes3.RetiredPacks, retRes3.WrittenPacks, err)
	}
	if _, stErr := os.Stat(filepath.Join(dir3, "pack", pfYoungCruftCand.Name()+".idx")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected %s.idx unlinked, stat err=%v", pfYoungCruftCand.Name(), stErr)
	}
	for _, checkID := range []object.ID{cruftCovID, alreadyCovID} {
		if gotAge, aErr := s3.Age(ctx, checkID); aErr != nil || !gotAge.Equal(youngTime) {
			t.Fatalf("Age(%s) after deferred cruft-covered retirement = (%v, %v), want %v", checkID, gotAge, aErr, youngTime)
		}
	}

	// 3. Late pin acquired during BeforeSwitch on an expired unreachable tree keeps its transitive child blob held.
	dir4 := filepath.Join(t.TempDir(), "objects4")
	_ = os.MkdirAll(filepath.Join(dir4, "pack"), 0o777)
	_ = os.MkdirAll(filepath.Join(dir4, "info"), 0o777)
	s4, err := gitdir.OpenObjects(ctx, dir4, object.SHA1, gitdir.ObjectOptions{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	expiredTime := t0.Add(-2 * time.Hour)

	var (
		chosenChild    object.Blob
		chosenTree     object.Tree
		treePackBytes  []byte
		childPackBytes []byte
	)
	for i := 0; ; i++ {
		cb, bErr := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(fmt.Sprintf("late-pin-closure-child-%d\n", i))))
		if bErr != nil {
			t.Fatal(bErr)
		}
		ent, eErr := object.NewEntry("child.txt", object.ModeRegular, cb)
		if eErr != nil {
			t.Fatal(eErr)
		}
		tr, tErr := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
		if tErr != nil {
			t.Fatal(tErr)
		}
		tmpSrc := newTestMemStore(object.SHA1)
		if pErr := tmpSrc.Persist(ctx, cb, tr); pErr != nil {
			t.Fatal(pErr)
		}
		wTree, wErr := corepack.Write(ctx, tmpSrc, []object.ID{tr.ID()}, corepack.DefaultWriteOptions())
		if wErr != nil {
			t.Fatal(wErr)
		}
		gatheredIDs := []object.ID{cb.ID(), tr.ID()}
		object.SortIDs(gatheredIDs)
		wGath, gErr := corepack.Write(ctx, tmpSrc, gatheredIDs, corepack.DefaultWriteOptions())
		if gErr != nil {
			t.Fatal(gErr)
		}
		if wTree.PackChecksum.String() < wGath.PackChecksum.String() {
			wChild, cErr := corepack.Write(ctx, tmpSrc, []object.ID{cb.ID()}, corepack.DefaultWriteOptions())
			if cErr != nil {
				t.Fatal(cErr)
			}
			chosenChild = cb
			chosenTree = tr
			treePackBytes = wTree.PackBytes
			childPackBytes = wChild.PackBytes
			break
		}
	}
	if _, err := s4.PublishPackBytes(ctx, treePackBytes, objpack.PackPublishOptions{ModTime: expiredTime}); err != nil {
		t.Fatal(err)
	}
	if _, err := s4.PublishPackBytes(ctx, childPackBytes, objpack.PackPublishOptions{ModTime: expiredTime}); err != nil {
		t.Fatal(err)
	}

	var lateTreePin corepack.StoredEntry
	latePinned := false
	defer func() {
		if latePinned {
			_ = lateTreePin.Close()
		}
	}()
	var okPin bool
	lateTreePin, okPin, err = s4.ReadStoredEntry(ctx, chosenTree.ID())
	if err != nil || !okPin {
		t.Fatalf("ReadStoredEntry(tree): ok=%v err=%v", okPin, err)
	}
	latePinned = true
	lateRes, err := s4.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:   gc.RetentionRemoveRemovable,
		Rewrite:     repack.RewriteNone,
		GracePeriod: time.Hour,
	})
	if err != nil {
		t.Fatalf("RunRemovalRound with late pin on unreachable tree: %v", err)
	}
	if len(lateRes.DeferredPacks) != 1 || !slices.Contains(lateRes.Protected, chosenTree.ID()) || len(lateRes.Removed) != 0 {
		t.Fatalf("unexpected late-pin removal result: Deferred=%v Protected=%v Removed=%v Retained=%v",
			lateRes.DeferredPacks, lateRes.Protected, lateRes.Removed, lateRes.Retained)
	}
	for _, keptID := range []object.ID{chosenTree.ID(), chosenChild.ID()} {
		if !slices.Contains(lateRes.Retained, keptID) {
			t.Fatalf("expected %s in Retained, got %v", keptID, lateRes.Retained)
		}
		if has, hErr := s4.Has(ctx, keptID); hErr != nil || !has {
			t.Fatalf("Has(%s) after late-pin round = (%v, %v), want (true, nil)", keptID, has, hErr)
		}
		if _, oErr := s4.Object(ctx, keptID); oErr != nil {
			t.Fatalf("Object(%s) after late-pin round: %v", keptID, oErr)
		}
	}

	_ = lateTreePin.Close()
	latePinned = false
	cleanRes, err := s4.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:   gc.RetentionRemoveRemovable,
		Rewrite:     repack.RewriteNone,
		GracePeriod: time.Hour,
	})
	if err != nil {
		t.Fatalf("follow-up removal round after releasing late pin: %v", err)
	}
	for _, expID := range []object.ID{chosenTree.ID(), chosenChild.ID()} {
		if !slices.Contains(cleanRes.Removed, expID) {
			t.Fatalf("expected %s removed in follow-up round, got Removed=%v", expID, cleanRes.Removed)
		}
		if has, hErr := s4.Has(ctx, expID); hErr != nil || has {
			t.Fatalf("Has(%s) after follow-up round = (%v, %v), want (false, nil)", expID, has, hErr)
		}
	}
}

func TestFSStoreRoundMIDXRetirementWriteAndDissociateMalformedRoot(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1700070000, 0).UTC()

	initBareRepoAndStore := func(clk *fsManualClock) (string, string, *gitdir.ObjectStore) {
		repoDir := t.TempDir()
		objsDir := filepath.Join(repoDir, "objects")
		_ = os.MkdirAll(filepath.Join(objsDir, "pack"), 0o777)
		_ = os.MkdirAll(filepath.Join(objsDir, "info"), 0o777)
		st, err := gitdir.OpenObjects(ctx, objsDir, object.SHA1, gitdir.ObjectOptions{
			SharedDir: repoDir,
			Clock:     clk,
		})
		if err != nil {
			t.Fatalf("gitdir.OpenObjects: %v", err)
		}
		return repoDir, objsDir, st
	}

	mustBlob := func(payload string) object.Object {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(payload))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	publishObjectsPack := func(st *gitdir.ObjectStore, objs []object.Object, opts objpack.PackPublishOptions) *objpack.Packfile {
		memSrc := newTestMemStore(st.Format())
		var ids []object.ID
		for _, o := range objs {
			if err := memSrc.Persist(ctx, o); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, o.ID())
		}
		wRes, err := corepack.Write(ctx, memSrc, ids, corepack.DefaultWriteOptions())
		if err != nil {
			t.Fatal(err)
		}
		pf, err := st.PublishPackBytes(ctx, wRes.PackBytes, opts)
		if err != nil {
			t.Fatal(err)
		}
		return pf
	}

	// Case 1: Gathered-pack checksum collision with a single-pack expired object retires active MIDX,
	// and held multi-pack-index.lock fails before any switch even on loose-only removal.
	dir1, objs1, s1 := initBareRepoAndStore(newFSManualClock(t0))
	clk1 := newFSManualClock(t0)
	s1, err := gitdir.OpenObjects(ctx, objs1, object.SHA1, gitdir.ObjectOptions{SharedDir: dir1, Clock: clk1})
	if err != nil {
		t.Fatal(err)
	}

	looseRemBlob := mustBlob("loose-only-removable")
	if err := s1.Persist(ctx, looseRemBlob); err != nil {
		t.Fatal(err)
	}
	clk1.Advance(2 * time.Hour)

	midxLockPath1 := filepath.Join(objs1, "pack", "multi-pack-index.lock")
	if err := os.WriteFile(midxLockPath1, []byte("locked"), 0o600); err != nil {
		t.Fatal(err)
	}
	if lockRes, err := s1.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:   gc.RetentionRemoveRemovable,
		Rewrite:     repack.RewriteNone,
		GracePeriod: time.Hour,
	}); !errors.Is(err, object.ErrLockHeld) || lockRes.Switched {
		t.Fatalf("RunRemovalRound with held midx.lock = (%+v, %v), want (Switched=false, ErrLockHeld)", lockRes, err)
	}
	_ = os.Remove(midxLockPath1)
	if has, err := s1.Has(ctx, looseRemBlob.ID()); err != nil || !has {
		t.Fatalf("looseRemBlob should remain held after pre-switch lock failure: has=%v err=%v", has, err)
	}

	// Pack looseRemBlob into a single pack P and write an active MIDX + .rev referring to P.
	if _, err := s1.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:             gc.RetentionRetainAll,
		Rewrite:               repack.RewriteAllIntoOne,
		PackWriteReverseIndex: true,
		WriteMIDX:             true,
	}); err != nil {
		t.Fatalf("pack into P with WriteMIDX: %v", err)
	}
	packs1 := s1.Packs()
	if len(packs1) != 1 {
		t.Fatalf("expected 1 pack P before GC, got %d", len(packs1))
	}
	midxPath1 := filepath.Join(objs1, "pack", "multi-pack-index")
	if _, err := os.Stat(midxPath1); err != nil {
		t.Fatalf("expected pack/multi-pack-index after WriteMIDX round: %v", err)
	}
	if vPre, err := s1.VerifyMIDX(ctx); err != nil || len(vPre.Findings) != 0 {
		t.Fatalf("VerifyMIDX before GC = (%+v, %v), want 0 findings", vPre, err)
	}

	// Advance clock past grace period and remove looseRemBlob: gatheredPack has identical bytes to P!
	clk1.Advance(2 * time.Hour)
	gcRes1, err := s1.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:   gc.RetentionRemoveRemovable,
		Rewrite:     repack.RewriteNone,
		GracePeriod: time.Hour,
	})
	if err != nil {
		t.Fatalf("GC round on single-pack expired object: %v", err)
	}
	if !gcRes1.Switched || !slices.Equal(gcRes1.Removed, []object.ID{looseRemBlob.ID()}) {
		t.Fatalf("unexpected GC result: %+v", gcRes1)
	}
	if _, err := os.Stat(midxPath1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale pack/multi-pack-index to be unlinked when P was delisted, stat err=%v", err)
	}
	revMatches1, _ := filepath.Glob(filepath.Join(objs1, "pack", "multi-pack-index-*.rev"))
	if len(revMatches1) != 0 {
		t.Fatalf("expected 0 MIDX .rev files after P delisting, got %v", revMatches1)
	}

	// Case 2: Single round retiring both a current pack and a previously deferred pack, with WriteMIDX + WriteBitmap,
	// followed by an emptying round with WriteMIDX: true.
	clk2 := newFSManualClock(t0)
	_, objs2, s2 := initBareRepoAndStore(clk2)

	bRootA := mustBlob("root-commit-blob-a")
	bRootB := mustBlob("root-commit-blob-b")
	eA, _ := object.NewEntry("a.txt", object.ModeRegular, bRootA)
	eB, _ := object.NewEntry("b.txt", object.ModeRegular, bRootB)
	rootTree2, err := object.NewTree(ctx, object.SHA1, []object.Entry{eA, eB})
	if err != nil {
		t.Fatal(err)
	}
	ident2 := object.Identity{
		Name:  "Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: t0.Unix()},
	}
	rootCommit2, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      rootTree2,
		Author:    ident2,
		Committer: ident2,
		Message:   object.NewStringContent("root commit\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	pfDef2 := publishObjectsPack(s2, []object.Object{bRootA}, objpack.PackPublishOptions{ModTime: t0})
	_ = publishObjectsPack(s2, []object.Object{bRootB, rootTree2, rootCommit2}, objpack.PackPublishOptions{ModTime: t0})

	pin2, avail2, err := s2.ReadStoredEntry(ctx, bRootA.ID())
	if err != nil || !avail2 {
		t.Fatalf("ReadStoredEntry(bRootA): avail=%v err=%v", avail2, err)
	}
	r2First, err := s2.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(rootCommit2.ID())},
		Retention:   gc.RetentionRetainAll,
		Rewrite:     repack.RewriteAllIntoOne,
		WriteMIDX:   true,
	})
	if err != nil {
		_ = pin2.Close()
		t.Fatalf("first round deferring pfDef2: %v", err)
	}
	_ = pin2.Close()
	if len(r2First.DeferredPacks) != 1 {
		t.Fatalf("expected 1 deferred pack, got %+v", r2First)
	}

	// Add one more pack so Round 2 retires BOTH a current pack and the previously deferred pfDef2, and writes MIDX + bitmap!
	extraBlob2 := mustBlob("extra-blob-for-round-2")
	_ = publishObjectsPack(s2, []object.Object{extraBlob2}, objpack.PackPublishOptions{ModTime: t0})
	r2Roots := []gc.RootSource{gc.StaticRoots(rootCommit2.ID(), extraBlob2.ID())}
	if _, err := s2.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		RootSources:           r2Roots,
		Retention:             gc.RetentionRetainAll,
		Rewrite:               repack.RewriteAllIntoOne,
		PackWriteReverseIndex: true,
		WriteMIDX:             true,
		WriteBitmap:           true,
	}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("RunRemovalRound WriteMIDX+WriteBitmap without BitmapGenerator = %v, want ErrCapabilityUnavailable", err)
	}
	r2Second, err := s2.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		RootSources:           r2Roots,
		Retention:             gc.RetentionRetainAll,
		Rewrite:               repack.RewriteAllIntoOne,
		PackWriteReverseIndex: true,
		WriteMIDX:             true,
		WriteBitmap:           true,
		BitmapGenerator: func(_ context.Context, _ []uint32) ([]byte, error) {
			return []byte("BITM"), nil
		},
	})
	if err != nil {
		t.Fatalf("second round retiring current + deferred pack with WriteMIDX+WriteBitmap: %v", err)
	}
	if _, err := os.Stat(filepath.Join(objs2, "pack", pfDef2.Name()+".idx")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected deferred pack %s to be unlinked in second round, err=%v", pfDef2.Name(), err)
	}
	if !slices.ContainsFunc(r2Second.RetiredPacks, func(p string) bool { return strings.Contains(p, pfDef2.Name()) }) {
		t.Fatalf("expected pfDef2 in RetiredPacks, got %v", r2Second.RetiredPacks)
	}
	vRes2, err := s2.VerifyMIDX(ctx)
	if err != nil || len(vRes2.Findings) != 0 {
		t.Fatalf("VerifyMIDX after WriteMIDX+WriteBitmap round = (%+v, %v), want 0 findings", vRes2, err)
	}
	bitmapMatches, _ := filepath.Glob(filepath.Join(objs2, "pack", "multi-pack-index-*.bitmap"))
	if len(bitmapMatches) != 1 {
		t.Fatalf("expected 1 MIDX .bitmap file, got %v", bitmapMatches)
	}

	// Advance clock and empty store with WriteMIDX: true -> must unlink MIDX + .bitmap cleanly.
	clk2.Advance(2 * time.Hour)
	if _, err := s2.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:   gc.RetentionRemoveRemovable,
		Rewrite:     repack.RewriteNone,
		GracePeriod: time.Hour,
		WriteMIDX:   true,
	}); err != nil {
		t.Fatalf("emptying GC round with WriteMIDX=true: %v", err)
	}
	if _, err := os.Stat(filepath.Join(objs2, "pack", "multi-pack-index")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected pack/multi-pack-index unlinked after emptying round, err=%v", err)
	}
	bitmapAfterEmpty, _ := filepath.Glob(filepath.Join(objs2, "pack", "multi-pack-index-*.bitmap"))
	if len(bitmapAfterEmpty) != 0 {
		t.Fatalf("expected 0 MIDX .bitmap files after emptying round, got %v", bitmapAfterEmpty)
	}

	// Verify Store.Delete retires an active MIDX when rewriting a pack and preserves cruft .mtimes ages.
	delA, delB := mustBlob("delete-cruft-a"), mustBlob("delete-cruft-b")
	oldCruftEpoch := uint32(t0.Add(-2 * time.Hour).Unix())
	_ = publishObjectsPack(s2, []object.Object{delA, delB}, objpack.PackPublishOptions{
		CruftMtimes: map[object.ID]uint32{
			delA.ID(): oldCruftEpoch,
			delB.ID(): oldCruftEpoch,
		},
		ModTime: t0,
	})
	if _, err := s2.WriteMIDX(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatalf("WriteMIDX before Delete: %v", err)
	}
	if err := s2.Delete(ctx, delA.ID()); err != nil {
		t.Fatalf("Delete(delA): %v", err)
	}
	if _, err := os.Stat(filepath.Join(objs2, "pack", "multi-pack-index")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected active MIDX retired on pack-rewriting Delete, stat err=%v", err)
	}
	packsAfterDel := s2.Packs()
	if len(packsAfterDel) != 1 || !packsAfterDel[0].Cruft() || packsAfterDel[0].EntryAge(0).Unix() != int64(oldCruftEpoch) {
		t.Fatalf("expected surviving pack after Delete to preserve cruft .mtimes (%d), got packs=%+v", oldCruftEpoch, packsAfterDel)
	}
	if err := s2.Delete(ctx, delB.ID()); err != nil {
		t.Fatalf("Delete(delB): %v", err)
	}

	// Case 3: Pinning pack with incomplete tree records DeferredPacks, Protected, and AbsentEdges; releasing pin removes it.
	clk3 := newFSManualClock(t0)
	_, _, s3 := initBareRepoAndStore(clk3)

	missingBlob3 := mustBlob("absent-child-blob-3")
	eMiss3, err := object.NewEntry("missing.txt", object.ModeRegular, missingBlob3)
	if err != nil {
		t.Fatal(err)
	}
	incTree3, err := object.NewTree(ctx, object.SHA1, []object.Entry{eMiss3})
	if err != nil {
		t.Fatal(err)
	}
	_ = publishObjectsPack(s3, []object.Object{incTree3}, objpack.PackPublishOptions{ModTime: t0})
	clk3.Advance(2 * time.Hour)

	gatheredPin, availPin3, err := s3.ReadStoredEntry(ctx, incTree3.ID())
	if err != nil || !availPin3 {
		t.Fatalf("ReadStoredEntry(incTree3): avail=%v err=%v", availPin3, err)
	}
	haveGatheredPin := true
	defer func() {
		if haveGatheredPin {
			_ = gatheredPin.Close()
		}
	}()
	pinGatheredRes, err := s3.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:   gc.RetentionRemoveRemovable,
		Rewrite:     repack.RewriteNone,
		GracePeriod: time.Hour,
	})
	if err != nil {
		t.Fatalf("RunRemovalRound with pinned pack: %v", err)
	}
	if len(pinGatheredRes.DeferredPacks) != 1 {
		t.Fatalf("DeferredPacks=%v, want 1 deferred pack", pinGatheredRes.DeferredPacks)
	}
	if len(pinGatheredRes.Removed) != 0 || !slices.Contains(pinGatheredRes.Retained, incTree3.ID()) || !slices.Contains(pinGatheredRes.Protected, incTree3.ID()) {
		t.Fatalf("unexpected membership sets on pinned pack: %+v", pinGatheredRes)
	}
	wantEdge3 := gc.AbsentEdge{From: incTree3.ID(), Target: missingBlob3.ID()}
	if !slices.Equal(pinGatheredRes.AbsentEdges, []gc.AbsentEdge{wantEdge3}) {
		t.Fatalf("AbsentEdges = %+v, want [%+v]", pinGatheredRes.AbsentEdges, wantEdge3)
	}
	_ = gatheredPin.Close()
	haveGatheredPin = false
	if follow3, err := s3.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:   gc.RetentionRemoveRemovable,
		Rewrite:     repack.RewriteNone,
		GracePeriod: time.Hour,
	}); err != nil || !follow3.Switched || !slices.Equal(follow3.Removed, []object.ID{incTree3.ID()}) {
		t.Fatalf("follow-up round after releasing gatheredPin = (%+v, %v), want Switched=true Removed=[%s]", follow3, err, incTree3.ID())
	}

	// Case 4: Dissociate fails before editing info/alternates if a current root has malformed link syntax in Step 3.
	_, altObjs4, sAlt4 := initBareRepoAndStore(newFSManualClock(t0))
	borrowDir4, borrowObjs4, _ := initBareRepoAndStore(newFSManualClock(t0))

	altBlob4 := mustBlob("alternate-held-blob-4")
	if err := sAlt4.Persist(ctx, altBlob4); err != nil {
		t.Fatal(err)
	}
	altFile4 := filepath.Join(borrowObjs4, "info", "alternates")
	if err := os.WriteFile(altFile4, []byte(altObjs4+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sBorrow4, err := gitdir.OpenObjects(ctx, borrowObjs4, object.SHA1, gitdir.ObjectOptions{
		SharedDir: borrowDir4,
		Clock:     newFSManualClock(t0),
	})
	if err != nil {
		t.Fatal(err)
	}

	badCommitPayload := []byte("not-a-valid-commit-header\n\nbody\n")
	badCommitID, err := object.HashObject(ctx, object.SHA1, object.KindCommit, int64(len(badCommitPayload)), strings.NewReader(string(badCommitPayload)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeTestLooseFile(ctx, borrowObjs4, badCommitID, object.KindCommit, badCommitPayload, t0); err != nil {
		t.Fatal(err)
	}

	_, dissocErr := sBorrow4.Dissociate(ctx, gitdir.DissociateOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(badCommitID)},
	})
	if !errors.Is(dissocErr, object.ErrMalformedObject) {
		t.Fatalf("Dissociate with malformed registered root = %v, want ErrMalformedObject", dissocErr)
	}
	var malErr *object.MalformedObjectError
	if !errors.As(dissocErr, &malErr) || malErr.ID != badCommitID {
		t.Fatalf("expected MalformedObjectError with ID=%s, got %#v", badCommitID, dissocErr)
	}
	altBytesAfter, err := os.ReadFile(altFile4)
	if err != nil || strings.TrimSpace(string(altBytesAfter)) != altObjs4 {
		t.Fatalf("info/alternates should remain intact on Step 3 failure, got (%q, %v)", string(altBytesAfter), err)
	}
}

func FuzzFSRemovalRoundInvariants(f *testing.F) {
	f.Add([]byte{0x01, 0x05, 0x00, 0x03, 0x02, 0x04})
	f.Add([]byte{0x00, 0x02, 0x04, 0x01, 0x05, 0x03})
	f.Add([]byte("ZA0"))
	f.Fuzz(func(t *testing.T, ops []byte) {
		ctx := context.Background()
		repoDir := t.TempDir()
		objectsDir := filepath.Join(repoDir, "objects")
		_ = os.MkdirAll(filepath.Join(objectsDir, "pack"), 0o777)
		_ = os.MkdirAll(filepath.Join(objectsDir, "info"), 0o777)
		t0 := time.Unix(1700060000, 0).UTC()
		clk := newFSManualClock(t0)
		store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
			SharedDir: repoDir,
			Clock:     clk,
		})
		if err != nil {
			t.Fatal(err)
		}

		type trackedUnreach struct {
			id      object.ID
			bornAt  time.Time
			expired bool
		}
		var roots []object.ID
		var reachableIDs []object.ID
		reachableSet := make(map[object.ID]bool)
		var unreach []trackedUnreach
		grace := time.Minute
		advances := []time.Duration{0, 15 * time.Second, 90 * time.Second, 180 * time.Second}
		rewrites := []repack.RewriteSelection{
			repack.RewriteNone,
			repack.RewriteAllIntoOne,
			repack.RewriteLooseIntoOne,
		}

		for i, op := range ops {
			if i >= 8 {
				break
			}
			switch op % 3 {
			case 0:
				// Create either a standalone blob or a Tree -> Blob link graph.
				childBlob, bErr := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte{byte(i), op, 'c'}))
				if bErr != nil {
					t.Fatal(bErr)
				}
				born := clk.Now().Truncate(time.Second)
				if (op>>2)%2 == 0 {
					entry, eErr := object.NewEntry("child.txt", object.ModeRegular, childBlob)
					if eErr != nil {
						t.Fatal(eErr)
					}
					tr, tErr := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
					if tErr != nil {
						t.Fatal(tErr)
					}
					if pErr := store.Persist(ctx, childBlob, tr); pErr != nil {
						t.Fatal(pErr)
					}
					if (op>>3)%2 == 0 {
						roots = append(roots, tr.ID())
						reachableIDs = append(reachableIDs, tr.ID(), childBlob.ID())
						reachableSet[tr.ID()] = true
						reachableSet[childBlob.ID()] = true
					} else {
						unreach = append(unreach,
							trackedUnreach{id: tr.ID(), bornAt: born},
							trackedUnreach{id: childBlob.ID(), bornAt: born},
						)
					}
				} else {
					if pErr := store.Persist(ctx, childBlob); pErr != nil {
						t.Fatal(pErr)
					}
					if (op>>3)%2 == 0 {
						roots = append(roots, childBlob.ID())
						reachableIDs = append(reachableIDs, childBlob.ID())
						reachableSet[childBlob.ID()] = true
					} else {
						unreach = append(unreach, trackedUnreach{id: childBlob.ID(), bornAt: born})
					}
				}
				clk.Advance(advances[int(op>>4)%len(advances)])
			case 1:
				clk.Advance(advances[int(op>>2)%len(advances)])
			case 2:
				roundStart := clk.Now()
				cutoff := roundStart.Add(-grace)
				rw := rewrites[int(op>>2)%len(rewrites)]
				_, rErr := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
					RootSources:   []gc.RootSource{gc.StaticRoots(roots...)},
					Retention:     gc.RetentionRemoveRemovable,
					Rewrite:       rw,
					SeparateCruft: rw == repack.RewriteAllIntoOne,
					GracePeriod:   grace,
				})
				if rErr != nil {
					t.Fatal(rErr)
				}
				for _, rid := range reachableIDs {
					has, hErr := store.Has(ctx, rid)
					if hErr != nil || !has {
						t.Fatalf("reachable object %s missing after removal round: has=%v err=%v", rid, has, hErr)
					}
				}
				for idx := range unreach {
					u := &unreach[idx]
					if reachableSet[u.id] || u.expired {
						continue
					}
					has, hErr := store.Has(ctx, u.id)
					if hErr != nil {
						t.Fatal(hErr)
					}
					if u.bornAt.After(cutoff) {
						if !has {
							t.Fatalf("young unreachable object %s (born=%v > cutoff=%v) prematurely removed", u.id, u.bornAt, cutoff)
						}
						gotAge, aErr := store.Age(ctx, u.id)
						if aErr != nil {
							t.Fatalf("Age(%s): %v", u.id, aErr)
						}
						if gotAge.After(u.bornAt) {
							t.Fatalf("young unreachable object %s rejuvenated: got age %v > bornAt %v", u.id, gotAge, u.bornAt)
						}
					} else {
						if has {
							t.Fatalf("expired unreachable object %s (born=%v <= cutoff=%v) retained instead of removed", u.id, u.bornAt, cutoff)
						}
						u.expired = true
					}
				}
			}
		}
	})
}

func TestCustomPackSelectorAndFocusedMaintenanceMethods(t *testing.T) {
	ctx := context.Background()
	objectsDir := filepath.Join(t.TempDir(), "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("blob-1\n")))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("blob-2\n")))
	if err != nil {
		t.Fatal(err)
	}
	b3, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("blob-3-unreachable\n")))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, b1, b2, b3); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Repack(ctx, repack.Options{
		Selector: repack.GeometricSelector(1),
	}); !errors.Is(err, corepack.ErrInvalidOptions) {
		t.Fatalf("Repack with GeometricSelector(1) on empty pack set = %v, want ErrInvalidOptions", err)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.PruneLoose(cctx, repack.PruneLooseOptions{
		GracePeriod: -time.Second,
	}); !errors.Is(err, repack.ErrInvalidRewriteSelection) {
		t.Fatalf("PruneLoose with negative GracePeriod + canceled ctx = %v, want ErrInvalidRewriteSelection", err)
	}

	repackRes, err := store.Repack(ctx, repack.Options{
		IncludeLoose: true,
	})
	if err != nil {
		t.Fatalf("Repack: %v", err)
	}
	if !repackRes.Switched || len(repackRes.WrittenPacks) != 1 {
		t.Fatalf("Repack result = %+v", repackRes)
	}

	selectorCalled := false
	customSel := repack.PackSelectorFunc(func(candidates []repack.PackCandidate) ([]string, error) {
		selectorCalled = true
		if len(candidates) == 0 {
			return nil, nil
		}
		return []string{candidates[0].Stem}, nil
	})
	repackSelRes, err := store.Repack(ctx, repack.Options{
		Selector: customSel,
	})
	if err != nil {
		t.Fatalf("Repack with custom Selector: %v", err)
	}
	if !selectorCalled || !repackSelRes.Switched {
		t.Fatalf("expected custom PackSelector to run and switch: called=%v res=%+v", selectorCalled, repackSelRes)
	}

	b4, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("blob-4-loose-unreach\n")))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.LooseStore().Persist(ctx, b4); err != nil {
		t.Fatal(err)
	}
	pruneRes, err := store.PruneLoose(ctx, repack.PruneLooseOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(b1.ID(), b2.ID())},
	})
	if err != nil {
		t.Fatalf("PruneLoose: %v", err)
	}
	if !slices.Contains(pruneRes.Removed, b4.ID()) {
		t.Fatalf("expected PruneLoose to remove unreachable loose b4, got %+v", pruneRes)
	}

	gcRes, err := store.GC(ctx, repack.GCOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(b1.ID(), b2.ID())},
	})
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if !slices.Contains(gcRes.Removed, b3.ID()) {
		t.Fatalf("expected GC to remove unreachable packed b3, got %+v", gcRes)
	}
	for _, kept := range []object.ID{b1.ID(), b2.ID()} {
		if has, hErr := store.Has(ctx, kept); hErr != nil || !has {
			t.Fatalf("Has(%s) after GC = (%v, %v), want (true, nil)", kept, has, hErr)
		}
	}
}

func TestFSStoreExportPacksPartialPathsPreservedOnMidSplitFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	objectsDir := filepath.Join(t.TempDir(), "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}

	var blobIDs []object.ID
	for i := range 2 {
		buf := make([]byte, 2048)
		x := uint32((i+1)*8191 + 65537)
		for j := range buf {
			x = x*1664525 + 1013904223
			buf[j] = byte(x >> 24)
		}
		b, bErr := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(buf))
		if bErr != nil {
			t.Fatal(bErr)
		}
		if err := store.Persist(ctx, b); err != nil {
			t.Fatal(err)
		}
		blobIDs = append(blobIDs, b.ID())
	}

	probeDir := filepath.Join(t.TempDir(), "probe")
	probeWriteOpts := corepack.DefaultWriteOptions()
	probeWriteOpts.MaxPackSize = 3000
	probeRes, err := objpack.ExportPacks(ctx, store, objpack.ExportOptions{
		DestPrefix:   filepath.Join(probeDir, "pack"),
		IDs:          blobIDs,
		Format:       object.SHA1,
		WriteOptions: probeWriteOpts,
		WriteMtimes:  true,
	})
	if err != nil || len(probeRes.Packs) != 2 {
		t.Fatalf("probe ExportPacks = (%d packs, %v), want 2 split packs", len(probeRes.Packs), err)
	}

	exportDir := filepath.Join(t.TempDir(), "partial-export")
	secondPackBlocker := filepath.Join(exportDir, filepath.Base(probeRes.Packs[1].PackPath))
	if err := os.MkdirAll(secondPackBlocker, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secondPackBlocker, "pin"), []byte("block-rename"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention:         gc.RetentionRetainAll,
		Rewrite:           repack.RewriteFilterOut,
		UnderlyingRewrite: repack.RewriteAllIntoOne,
		FilterToPrefix:    filepath.Join(exportDir, "pack"),
		Pack:              probeWriteOpts,
		Filter: func(_ object.ID, kind object.Kind, size uint64) bool {
			return kind != object.KindBlob || size < 1000
		},
	})
	if !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("mid-split export failure err = %v, want ErrStorageFailure", err)
	}
	var expErr *objpack.ExportPacksError
	if !errors.As(err, &expErr) || len(expErr.Completed) != 1 {
		t.Fatalf("mid-split export error = %T (%v), want *objpack.ExportPacksError with 1 completed pack", err, err)
	}
	wantFirstPath := filepath.Join(exportDir, filepath.Base(probeRes.Packs[0].PackPath))
	if !slices.Equal(res.ExportedPacks, []string{wantFirstPath}) {
		t.Fatalf("partial ExportedPacks = %v, want [%s]", res.ExportedPacks, wantFirstPath)
	}
	if _, stErr := os.Stat(wantFirstPath); stErr != nil {
		t.Fatalf("expected completed first exported pack on disk at %s: %v", wantFirstPath, stErr)
	}
}

func TestConcurrentStreamingReadersDuringRepackGCAndReadOnlyCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	opts := gitdir.DefaultObjectOptions()
	opts.CreateDirs = true
	opts.SharedDir = repoDir
	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	var blobs []object.Blob
	var payloads [][]byte
	for i := range 8 {
		p := []byte(fmt.Sprintf("stream-repack-gc-blob-%d-%s\n", i, strings.Repeat("z", 64)))
		b, bErr := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(p))
		if bErr != nil {
			t.Fatal(bErr)
		}
		blobs = append(blobs, b)
		payloads = append(payloads, p)
	}
	if err := store.Persist(ctx, blobs[0], blobs[1]); err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, blobs[2], blobs[3]); err != nil {
		t.Fatal(err)
	}
	for _, lb := range blobs[4:] {
		if err := store.Persist(ctx, lb); err != nil {
			t.Fatal(err)
		}
	}
	var rootIDs []object.ID
	for _, b := range blobs {
		rootIDs = append(rootIDs, b.ID())
	}

	// Seed 0o444 read-only temporary and orphan artifacts before CleanPackGarbage & GC.
	roTmpObj := filepath.Join(objectsDir, "tmp_obj_readonly")
	roTmpPack := filepath.Join(objectsDir, "pack", "tmp_pack_readonly")
	roOrphanPack := filepath.Join(objectsDir, "pack", "pack-"+strings.Repeat("f", 40)+".pack")
	roOrphanBM := filepath.Join(objectsDir, "pack", "pack-"+strings.Repeat("f", 40)+".bitmap")
	for _, roPath := range []string{roTmpObj, roTmpPack, roOrphanPack, roOrphanBM} {
		if err := os.WriteFile(roPath, []byte("readonly-garbage"), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	temps, orphans, err := store.CleanPackGarbage(ctx, 5*time.Second)
	if err != nil {
		t.Fatalf("CleanPackGarbage(0o444): %v", err)
	}
	if !slices.Contains(temps, roTmpObj) || !slices.Contains(temps, roTmpPack) {
		t.Fatalf("CleanPackGarbage temps = %v, expected read-only tmp files reclaimed", temps)
	}
	if !slices.Contains(orphans, roOrphanPack) || !slices.Contains(orphans, roOrphanBM) {
		t.Fatalf("CleanPackGarbage orphans = %v, expected read-only orphan pack/bitmap reclaimed", orphans)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for worker := range 4 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			iter := 0
			for !stop.Load() {
				idx := (w + iter) % len(blobs)
				obj, oErr := store.Object(ctx, blobs[idx].ID())
				if oErr != nil {
					errCh <- oErr
					return
				}
				rc, cErr := obj.Open(ctx)
				if cErr != nil {
					errCh <- cErr
					return
				}
				var got bytes.Buffer
				_, rErr := got.ReadFrom(rc)
				clErr := rc.Close()
				if rErr != nil {
					errCh <- rErr
					return
				}
				if clErr != nil {
					errCh <- clErr
					return
				}
				if !bytes.Equal(got.Bytes(), payloads[idx]) {
					errCh <- errors.New("concurrent streaming payload mismatch during Repack/GC")
					return
				}
				iter++
			}
		}(worker)
	}

	for round := range 4 {
		extra, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("round-loose-%d\n", round)))
		if err := store.Persist(ctx, extra); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("Persist(extra): %v", err)
		}
		if _, err := store.Repack(ctx, repack.Options{
			IncludeLoose: true,
		}); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("Repack: %v", err)
		}
		if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{WriteReverseIndex: true}); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("WriteMIDX: %v", err)
		}
		if _, err := store.GC(ctx, repack.GCOptions{
			RootSources: []gc.RootSource{gc.StaticRoots(rootIDs...)},
			GracePeriod: 0,
		}); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("GC: %v", err)
		}
	}

	stop.Store(true)
	wg.Wait()
	close(errCh)
	for rErr := range errCh {
		if rErr != nil {
			t.Fatalf("concurrent streaming reader error during Repack/GC: %v", rErr)
		}
	}
}
