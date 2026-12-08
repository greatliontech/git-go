package gitdir_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/stores/object/loose"
	"github.com/greatliontech/git-go/stores/object/pack"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFSStorePackInventoryAndSidecars(t *testing.T) {
	ctx := context.Background()
	objectsDir := filepath.Join(t.TempDir(), "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alpha\n"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("beta\n"))
	e1, _ := object.NewEntry("a.txt", object.ModeRegular, b1)
	e2, _ := object.NewEntry("b.txt", object.ModeRegular, b2)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1, e2})

	// Multi-object Persist writes a single self-contained pack (REQ-object-directory-publish-unit).
	if err := store.Persist(ctx, tree, b1, b2); err != nil {
		t.Fatalf("Persist multi-object: %v", err)
	}
	packs := store.Packs()
	if len(packs) != 1 {
		t.Fatalf("len(Packs) = %d, want 1", len(packs))
	}

	// Unlisted files in pack/ and loose shards must not contribute to inventory (REQ-object-directory-unlisted).
	if err := os.WriteFile(filepath.Join(objectsDir, "pack", "tmp_pack_abc"), []byte("junk"), 0o644); err != nil {
		t.Fatalf("write tmp_pack: %v", err)
	}
	if err := os.WriteFile(filepath.Join(objectsDir, "pack", "pack-unlisted.pack"), []byte("unlisted"), 0o644); err != nil {
		t.Fatalf("write unlisted pack: %v", err)
	}
	var listed []object.ID
	if err := store.Each(ctx, func(id object.ID) error {
		listed = append(listed, id)
		return nil
	}); err != nil {
		t.Fatalf("Each: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("len(listed) = %d, want 3", len(listed))
	}

	// StoredEntry reuse from v2 .idx checks CRC-32 (REQ-object-directory-entry-check).
	se, avail, err := store.ReadStoredEntry(ctx, b1.ID())
	if err != nil || !avail {
		t.Fatalf("ReadStoredEntry = (%v, %v), want available", avail, err)
	}
	entryBytes, err := io.ReadAll(se.Stream)
	_ = se.Close()
	if err != nil || len(entryBytes) == 0 {
		t.Fatalf("ReadAll StoredEntry.Stream = (%d, %v)", len(entryBytes), err)
	}

	// Publish a pack with Keep, Promisor, WriteReverseIndex, and CruftMtimes.
	b3, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("gamma\n"))
	memSrc := newTestMemStore(object.SHA1)
	_ = memSrc.Persist(ctx, b3)
	wRes, err := corepack.Write(ctx, memSrc, []object.ID{b3.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("corepack.Write: %v", err)
	}
	cruftTime := time.Unix(1700000000, 500_000_000).UTC()
	pf, err := store.PublishPackBytes(ctx, wRes.PackBytes, objpack.PackPublishOptions{
		Keep:              true,
		KeepReason:        "anchor",
		Promisor:          true,
		PromisorRefs:      []promisor.Ref{{ID: b3.ID(), RefName: "refs/heads/main"}},
		WriteReverseIndex: true,
		CruftMtimes:       map[object.ID]uint32{b3.ID(): corepack.ClampMtimeSeconds(cruftTime)},
	})
	if err != nil {
		t.Fatalf("PublishPackBytes: %v", err)
	}
	if !pf.Keep() || !pf.Promisor() || !pf.Cruft() || !pf.ReverseIndexLoaded() {
		t.Fatalf("PackRecord flags: keep=%v promisor=%v cruft=%v rev=%v", pf.Keep(), pf.Promisor(), pf.Cruft(), pf.ReverseIndexLoaded())
	}

	// ClampMtimeSeconds rounded 1700000000.5 upward to 1700000001 (REQ-object-directory-mtimes-rounding).
	gotAge, err := store.Age(ctx, b3.ID())
	if err != nil || gotAge.Unix() != 1700000001 {
		t.Fatalf("Age(b3) = (%v, %v), want 1700000001", gotAge, err)
	}

	// Reopen with ReadReverseIndex = false (REQ-object-directory-reverse-read-choice).
	storeNoRev, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
		ReadReverseIndex: false,
	})
	if err != nil {
		t.Fatalf("Open with ReadReverseIndex=false: %v", err)
	}
	for _, p := range storeNoRev.Packs() {
		if p.ReverseIndexLoaded() {
			t.Fatalf("expected ReverseIndexLoaded=false when ReadReverseIndex=false")
		}
	}

	// Corrupting .mtimes must fail Open / rescan with ErrCorrupt (REQ-object-directory-mtimes-use).
	mtimesPath := filepath.Join(objectsDir, "pack", pf.Name()+".mtimes")
	origMtimes, _ := os.ReadFile(mtimesPath)
	_ = os.Chmod(mtimesPath, 0o644)
	_ = os.WriteFile(mtimesPath, []byte("corrupt-mtimes"), 0o444)
	if _, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("Open with corrupt .mtimes = %v, want ErrCorrupt", err)
	}
	_ = os.Chmod(mtimesPath, 0o644)
	_ = os.WriteFile(mtimesPath, origMtimes, 0o444)

	// Missing listed .pack while .idx remains must fail fresh Open, Rescan, and subsequent Object with ErrStorageFailure (REQ-object-directory-pack-loss).
	packPath := filepath.Join(objectsDir, "pack", pf.Name()+".pack")
	origPack, _ := os.ReadFile(packPath)
	if err := os.Remove(packPath); err != nil {
		t.Fatalf("Remove pack: %v", err)
	}
	if _, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("OpenObjects with missing listed .pack = %v, want ErrStorageFailure", err)
	}
	if err := store.PackStore().Rescan(ctx); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Rescan with missing listed .pack = %v, want ErrStorageFailure", err)
	}
	if _, err := store.Object(ctx, b3.ID()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Object with missing listed .pack = %v, want ErrStorageFailure", err)
	}
	if err := os.WriteFile(packPath, origPack, 0o444); err != nil {
		t.Fatalf("restore pack: %v", err)
	}
}

func TestFSStorePublicationBarriersAndRefresh(t *testing.T) {
	ctx := context.Background()
	objectsDir := filepath.Join(t.TempDir(), "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("refresh!\n"))
	if err := store.Persist(ctx, blob); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	// Colliding ID with different payload bytes must fail with ErrIDCollision (REQ-object-store-persist-compare).
	colliding := &fakeCollidingObject{
		id:      blob.ID(),
		format:  object.SHA1,
		kind:    object.KindBlob,
		Content: object.NewStringContent("different-payload!\n"),
	}
	if err := store.Persist(ctx, colliding); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("Persist(colliding) = %v, want ErrIDCollision", err)
	}

	// Test REQ-object-directory-refresh-shared: hard-linking the loose file and refreshing it
	// must replace the store's loose file with a private copy without mutating
	// the external hard link's mtime.
	loosePath, _ := objloose.ObjectPath(objectsDir, blob.ID())
	oldTime := time.Unix(1600000000, 0).UTC()
	_ = os.Chtimes(loosePath, oldTime, oldTime)
	externalLink := filepath.Join(t.TempDir(), "shared-loose")
	if err := os.Link(loosePath, externalLink); err != nil {
		t.Fatalf("os.Link: %v", err)
	}
	if err := store.Refresh(ctx, blob.ID()); err != nil {
		t.Fatalf("Refresh shared loose: %v", err)
	}
	extFi, err := os.Stat(externalLink)
	if err != nil {
		t.Fatalf("Stat externalLink: %v", err)
	}
	if !extFi.ModTime().Equal(oldTime) {
		t.Fatalf("external hard link mtime changed from %v to %v", oldTime, extFi.ModTime())
	}
	newAge, err := store.Age(ctx, blob.ID())
	if err != nil || !newAge.After(oldTime) {
		t.Fatalf("Age after Refresh = (%v, %v), want > %v", newAge, err, oldTime)
	}

	// Test REQ-object-directory-refresh-cruft: refreshing an object held ONLY in a cruft pack
	// writes a fresh loose copy without altering other cruft entries' ages.
	c1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("cruft1\n"))
	c2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("cruft2\n"))
	memSrc := newTestMemStore(object.SHA1)
	_ = memSrc.Persist(ctx, c1, c2)
	wRes, _ := corepack.Write(ctx, memSrc, []object.ID{c1.ID(), c2.ID()}, corepack.DefaultWriteOptions())
	_, err = store.PublishPackBytes(ctx, wRes.PackBytes, objpack.PackPublishOptions{
		CruftMtimes: map[object.ID]uint32{
			c1.ID(): 1500000000,
			c2.ID(): 1500000100,
		},
	})
	if err != nil {
		t.Fatalf("PublishPackBytes cruft: %v", err)
	}
	if err := store.Refresh(ctx, c1.ID()); err != nil {
		t.Fatalf("Refresh cruft object c1: %v", err)
	}
	c1LoosePath, _ := objloose.ObjectPath(objectsDir, c1.ID())
	if _, err := os.Stat(c1LoosePath); err != nil {
		t.Fatalf("expected fresh loose copy of refreshed cruft object at %s: %v", c1LoosePath, err)
	}
	c2Age, err := store.Age(ctx, c2.ID())
	if err != nil || c2Age.Unix() != 1500000100 {
		t.Fatalf("c2 cruft age = (%v, %v), want 1500000100 unchanged", c2Age, err)
	}

	// Test REQ-object-directory-pack-install-listed vs REQ-object-directory-pack-install-delete.
	locksBefore := store.PackLocksTaken()
	// Re-publishing an already-listed pack must take ZERO pack locks (REQ-object-directory-pack-install-listed).
	if _, err := store.PublishPackBytes(ctx, wRes.PackBytes, objpack.PackPublishOptions{}); err != nil {
		t.Fatalf("re-publish listed pack: %v", err)
	}
	if store.PackLocksTaken() != locksBefore {
		t.Fatalf("PackLocksTaken increased on already-listed pack: %d -> %d", locksBefore, store.PackLocksTaken())
	}

	// Overflow check (REQ-object-directory-publish-overflow).
	if _, err := store.PublishPackBytes(ctx, wRes.PackBytes, objpack.PackPublishOptions{MaxObjects: 1}); !errors.Is(err, corepack.ErrWritingOverflow) {
		t.Fatalf("PublishPackBytes with MaxObjects=1 = %v, want ErrPackWritingOverflow", err)
	}

	bNew, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("new\n"))
	if err := store.Persist(ctx, bNew); err != nil {
		t.Fatalf("Persist bNew: %v", err)
	}

	// UpdateInfoPacks (REQ-object-directory-info-packs through REQ-object-directory-info-packs-endings).
	infoRes1, err := store.UpdateInfoPacks(ctx, false)
	if err != nil || !infoRes1.Written {
		t.Fatalf("UpdateInfoPacks(false) = (%+v, %v)", infoRes1, err)
	}
	// Second unforced call with unchanged packs leaves file untouched (REQ-object-directory-info-packs-force).
	infoRes2, err := store.UpdateInfoPacks(ctx, false)
	if err != nil || infoRes2.Written {
		t.Fatalf("second UpdateInfoPacks(false) = (%+v, %v), want Written=false", infoRes2, err)
	}
	// Forced call writes even when equal.
	infoRes3, err := store.UpdateInfoPacks(ctx, true)
	if err != nil || !infoRes3.Written {
		t.Fatalf("UpdateInfoPacks(true) = (%+v, %v), want Written=true", infoRes3, err)
	}
}

func TestGitdirPackStoreSyncCausalMissingAndTrailingPackBytes(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	if err := os.MkdirAll(objectsDir, 0o777); err != nil {
		t.Fatal(err)
	}
	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{SharedDir: repoDir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("causal base blob\n")))
	if err != nil {
		t.Fatal(err)
	}
	missingID, err := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Refresh(ctx, missingID); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Refresh on missing object: got %v, want ErrNotFound", err)
	}

	if err := store.Persist(ctx, b1); err != nil {
		t.Fatalf("Persist(b1): %v", err)
	}
	if err := store.Refresh(ctx, b1.ID()); err != nil {
		t.Fatalf("Refresh(b1): %v", err)
	}

	memStore := newTestMemStore(object.SHA1)
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("packed blob payload\n")))
	if err != nil {
		t.Fatal(err)
	}
	if err := memStore.Persist(ctx, b2); err != nil {
		t.Fatal(err)
	}
	wr, err := corepack.Write(ctx, memStore, []object.ID{b2.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}
	if _, err := store.PublishPackBytes(ctx, wr.PackBytes, objpack.PackPublishOptions{}); err != nil {
		t.Fatalf("PublishPackBytes: %v", err)
	}
	if got := len(store.PackStore().Packfiles()); got != 1 {
		t.Fatalf("store.PackStore().Packfiles() len = %d, want 1", got)
	}

	reopened, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{SharedDir: repoDir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if got := len(reopened.PackStore().Packfiles()); got != 1 {
		t.Fatalf("reopened.PackStore().Packfiles() len = %d, want 1", got)
	}

	// Verify that corepack.WithDeltaDepth propagates cumulative depth across IndexedPack reads.
	deepCtx := corepack.WithDeltaDepth(ctx, 500)
	bBase, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(bytes.Repeat([]byte("delta base line\n"), 32)))
	bChild, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(bytes.Repeat([]byte("delta base line\n"), 32), []byte("child\n")...)))
	_ = memStore.Persist(ctx, bBase, bChild)
	thinOpts := corepack.DefaultWriteOptions()
	thinOpts.ReuseObjects = false
	thinOpts.AllowThin = true
	thinOpts.ReceiverHasIDs = []object.ID{bBase.ID()}
	wrDelta, err := corepack.Write(ctx, memStore, []object.ID{bChild.ID()}, thinOpts)
	if err != nil {
		t.Fatal(err)
	}
	idxEntries := make([]corepack.IndexEntry, len(wrDelta.Entries))
	for i, e := range wrDelta.Entries {
		idxEntries[i] = corepack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
	}
	idxBytes, err := corepack.EncodeIndexV2(object.SHA1, idxEntries, wrDelta.PackChecksum)
	if err != nil {
		t.Fatal(err)
	}
	decIdx, err := corepack.DecodeIndex(object.SHA1, idxBytes)
	if err != nil {
		t.Fatal(err)
	}
	ipOpts := corepack.DefaultIndexedPackOptions()
	ipOpts.ExternalBaseReader = memStore
	ip, err := corepack.OpenIndexedPack(bytes.NewReader(wrDelta.PackBytes), int64(len(wrDelta.PackBytes)), decIdx, ipOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ip.Object(deepCtx, bChild.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt when cumulative delta depth reaches 501, got %v", err)
	}
}

func TestGitdirIngestAndPublishPackSyncObjectsDir(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX 0o111 directory read permission check is not enforced on Windows or when running as root")
	}
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	if err := os.MkdirAll(filepath.Join(objectsDir, "pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{SharedDir: repoDir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(objectsDir, 0o755)
		_ = store.Close()
	})

	memStore := newTestMemStore(object.SHA1)
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("sync-dir-pack-1\n")))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("sync-dir-pack-2\n")))
	b3, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("sync-dir-pack-3\n")))
	_ = memStore.Persist(ctx, b1, b2, b3)

	wr1, err := corepack.Write(ctx, memStore, []object.ID{b1.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	wr2, err := corepack.Write(ctx, memStore, []object.ID{b2.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	wr3, err := corepack.Write(ctx, memStore, []object.ID{b3.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	idx3 := make([]corepack.IndexEntry, len(wr3.Entries))
	for i, e := range wr3.Entries {
		idx3[i] = corepack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
	}

	// Make objectsDir execute/traverse-only (0o111): child objectsDir/pack remains writable (0o755),
	// so pack publish completes, while fsio.SyncDir(objectsDir) fails to open objectsDir for O_RDONLY!
	if err := os.Chmod(objectsDir, 0o111); err != nil {
		t.Fatal(err)
	}

	if _, err := store.PublishPackBytes(ctx, wr1.PackBytes, objpack.PackPublishOptions{}); !errors.Is(err, object.ErrOutcomeUnknown) {
		t.Fatalf("PublishPackBytes with unreadable objectsDir = %v, want ErrOutcomeUnknown", err)
	}
	if _, err := store.IngestPack(ctx, bytes.NewReader(wr2.PackBytes), objpack.PackPublishOptions{}); !errors.Is(err, object.ErrOutcomeUnknown) {
		t.Fatalf("IngestPack with unreadable objectsDir = %v, want ErrOutcomeUnknown", err)
	}
	if _, err := store.PublishPack(ctx, wr3.PackBytes, idx3, wr3.PackChecksum, corepack.PublishOptions{}); !errors.Is(err, object.ErrOutcomeUnknown) {
		t.Fatalf("PublishPack with unreadable objectsDir = %v, want ErrOutcomeUnknown", err)
	}
}

func TestPersistValidatedAllHeldSyncsCausalDependencies(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX 0o111 directory read permission check is not enforced on Windows or when running as root")
	}
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	if err := os.MkdirAll(objectsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{SharedDir: repoDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(objectsDir, 0o755)
		_ = store.Close()
	})

	bHeld, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("already-held-causal-sync\n")))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, bHeld); err != nil {
		t.Fatal(err)
	}

	// Make objectsDir execute-only (0o111) so shard traversal succeeds while syncCausalDependencies's
	// fsio.SyncDir(objectsDir) fails with EACCES -> ErrStorageFailure!
	if err := os.Chmod(objectsDir, 0o111); err != nil {
		t.Fatal(err)
	}
	if err := store.PersistValidated(ctx, bHeld); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("PersistValidated(already-held local) with unreadable objectsDir = %v, want ErrStorageFailure from syncCausalDependencies", err)
	}
}

func TestUpdateInfoPacksOrderForceLockAndSyncDurability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")

	opts := gitdir.DefaultObjectOptions()
	opts.SharedDir = repoDir
	opts.CompanionPID = 4242
	store, err := openTestObjectsWithOptions(t, context.Background(), objectsDir, object.SHA1, opts)
	if err != nil {
		t.Fatalf("NewObjectStoreWithOptions: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(objectsDir, 0o755)
		_ = store.Close()
	})

	pf1, _ := publishBlobPack(t, ctx, store, []string{"info-packs-order-1\n"}, objpack.PackPublishOptions{})
	pf2, _ := publishBlobPack(t, ctx, store, []string{"info-packs-order-2\n"}, objpack.PackPublishOptions{})
	p1Name, p2Name := pf1.Name()+".pack", pf2.Name()+".pack"
	lexical := []string{p1Name, p2Name}
	slices.Sort(lexical)
	reversed := []string{lexical[1], lexical[0]}

	infoPacksPath := filepath.Join(objectsDir, "info", "packs")

	// 1. Pre-seed reversed valid order + obsolete pack -> UpdateInfoPacks preserves reversed order and drops obsolete pack.
	if err := os.WriteFile(infoPacksPath, []byte("P "+reversed[0]+"\nP pack-obsolete.pack\nP "+reversed[1]+"\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resPreserved, err := store.UpdateInfoPacks(ctx, false)
	if err != nil || !resPreserved.Written || !slices.Equal(resPreserved.PackNames, reversed) {
		t.Fatalf("UpdateInfoPacks(preserve reversed) = (%+v, %v), want Written=true PackNames=%v", resPreserved, err, reversed)
	}
	if _, statErr := os.Stat(infoPacksPath + ".lock"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("packs.lock leaked: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(objectsDir, "info", "packs~pid.lock")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("packs~pid.lock companion leaked: %v", statErr)
	}

	// 2. Legacy D or T line resets to lexical order.
	if err := os.WriteFile(infoPacksPath, []byte("D 0\nP "+reversed[0]+"\nP "+reversed[1]+"\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resLegacy, err := store.UpdateInfoPacks(ctx, false)
	if err != nil || !resLegacy.Written || !slices.Equal(resLegacy.PackNames, lexical) {
		t.Fatalf("UpdateInfoPacks(legacy D reset) = (%+v, %v), want Written=true PackNames=%v", resLegacy, err, lexical)
	}

	// 3. Pre-existing packs.lock and concurrent UpdateInfoPacks calls succeed via temporary-sibling rename without ErrLockHeld.
	if err := os.WriteFile(infoPacksPath+".lock", []byte("stale-lock"), 0o644); err != nil {
		t.Fatal(err)
	}
	resOverStaleLock, err := store.UpdateInfoPacks(ctx, true)
	if err != nil || !resOverStaleLock.Written || !slices.Equal(resOverStaleLock.PackNames, lexical) {
		_ = os.Remove(infoPacksPath + ".lock")
		t.Fatalf("UpdateInfoPacks(with pre-existing packs.lock) = (%+v, %v), want Written=true PackNames=%v", resOverStaleLock, err, lexical)
	}
	_ = os.Remove(infoPacksPath + ".lock")

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, cErr := store.UpdateInfoPacks(ctx, true); cErr != nil {
				errCh <- cErr
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for cErr := range errCh {
		t.Fatalf("concurrent UpdateInfoPacks(true) failed: %v", cErr)
	}
	infoEntries, err := os.ReadDir(filepath.Join(objectsDir, "info"))
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range infoEntries {
		if strings.HasPrefix(ent.Name(), "tmp_") || strings.HasSuffix(ent.Name(), ".lock") {
			t.Fatalf("unexpected temporary/lock artifact in objects/info: %q", ent.Name())
		}
	}

	// 4. Unreadable objectsDir (0o111 while pack/ and info/ remain 0o755) fails post-commit SyncDir(objectsDir) with ErrOutcomeUnknown.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.Chmod(objectsDir, 0o111); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateInfoPacks(ctx, true); !errors.Is(err, object.ErrOutcomeUnknown) {
			t.Fatalf("UpdateInfoPacks(true) with unreadable objectsDir = %v, want object.ErrOutcomeUnknown", err)
		}
		_ = os.Chmod(objectsDir, 0o755)
	}
}

func TestObjectStorePackNamesUnit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilStore *gitdir.ObjectStore
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil ctx in ObjectStore.PackNames")
			}
		}()
		//nolint:staticcheck // Deliberate nil context check.
		_, _ = nilStore.PackNames(nil)
	}()

	if _, err := nilStore.PackNames(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("(*ObjectStore)(nil).PackNames = %v, want object.ErrCapabilityUnavailable", err)
	}

	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	opts := gitdir.DefaultObjectOptions()
	opts.SharedDir = repoDir
	store, err := openTestObjectsWithOptions(t, context.Background(), objectsDir, object.SHA1, opts)
	if err != nil {
		t.Fatalf("NewObjectStoreWithOptions: %v", err)
	}
	defer func() { _ = store.Close() }()

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.PackNames(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("PackNames(canceledCtx) = %v, want context.Canceled", err)
	}

	emptyNames, err := store.PackNames(ctx)
	if err != nil || len(emptyNames) != 0 {
		t.Fatalf("PackNames(empty) = (%v, %v), want empty slice", emptyNames, err)
	}

	pf1, _ := publishBlobPack(t, ctx, store, []string{"pack-names-unit-1\n"}, objpack.PackPublishOptions{})
	pf2, _ := publishBlobPack(t, ctx, store, []string{"pack-names-unit-2\n"}, objpack.PackPublishOptions{})
	want := []string{pf1.Name() + ".pack", pf2.Name() + ".pack"}
	slices.Sort(want)

	got, err := store.PackNames(ctx)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("PackNames() = (%v, %v), want %v", got, err, want)
	}
}

func TestObjectStorePersistAuthoritativeReaderAndActiveReplaceCollision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repoDir := t.TempDir()
	repo, err := gitdir.Init(ctx, repoDir, gitdir.InitOptions{Bare: true, Format: object.SHA1})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = repo.Close() }()

	origBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("orig-blob\n"))
	replBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("replacement-blob\n"))
	keepBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("untouched-sibling\n"))
	baseTree, err := object.PutPaths(ctx, object.SHA1, nil,
		object.MustNewPathEntry("sub/orig.txt", object.ModeRegular, origBlob),
		object.MustNewPathEntry("keep/s.txt", object.ModeRegular, keepBlob),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, replBlob, baseTree); err != nil {
		t.Fatalf("initial Persist: %v", err)
	}

	// 1. Lazy tree read through repo.Objects() is recognized as authoritative by repo.Objects().Persist!
	lazyRepoTree, err := repo.Objects().Object(ctx, baseTree.ID())
	if err != nil {
		t.Fatal(err)
	}
	if !object.HasAuthoritativeReader(lazyRepoTree, func(r object.Reader) bool {
		return object.SameReader(r, repo.Objects())
	}) {
		t.Fatal("expected lazyRepoTree to match repo.Objects() via HasAuthoritativeReader")
	}

	// 2. Active replace.Reader substitutes origBlob -> replBlob under origBlob.ID(); modifying a sibling and persisting MUST fail with ErrIDCollision!
	rmap, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: origBlob.ID(), TargetID: replBlob.ID()})
	if err != nil {
		t.Fatal(err)
	}
	repReader, err := replace.NewReader(repo.Objects(), rmap)
	if err != nil {
		t.Fatal(err)
	}
	replacedRoot, err := repReader.Object(ctx, baseTree.ID())
	if err != nil {
		t.Fatal(err)
	}
	addedBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("added\n"))
	editedReplaced, err := object.ModifyTree(ctx, object.SHA1, replacedRoot.(object.Tree),
		object.MustNewTreeEdit("sub/added.txt", object.ModeRegular, addedBlob),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, editedReplaced); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("Persist over active replace.Reader sibling = %v, want ErrIDCollision", err)
	}

	// 3. Persisting a commit referencing an already-packed 0o444 tree and a second
	// child commit referencing the 0o444 loose parent commit succeeds durably.
	ident := object.Identity{
		Name:  "Test Author",
		Email: "author@example.test",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	c1, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      baseTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("initial\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, c1); err != nil {
		t.Fatalf("Persist(c1 over packed tree): %v", err)
	}
	c2, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      baseTree,
		Parents:   []object.Commit{c1},
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("second\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, c2); err != nil {
		t.Fatalf("Persist(c2 over loose parent + packed tree): %v", err)
	}
}
