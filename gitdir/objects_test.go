package gitdir_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/object/shallow"
	objloose "github.com/greatliontech/git-go/stores/object/loose"
	"github.com/greatliontech/git-go/stores/object/pack"
)

func TestNewStoreEmptyPathDoesNotCreateSubdirsInCWD(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)

	for _, raw := range []string{"", "   "} {
		if _, err := openTestObjects(t, context.Background(), raw, object.SHA1); !errors.Is(err, object.ErrStorageFailure) {
			t.Fatalf("NewStore(%q) = %v, want ErrStorageFailure", raw, err)
		}
	}
	entries, err := os.ReadDir(cwd)
	if err != nil {
		t.Fatalf("ReadDir(cwd): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("NewStore(empty) created unexpected entries in CWD: %v", entries)
	}
}

func TestNewStoreOpenAccessorsAndUnion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")

	if _, err := openTestObjects(t, context.Background(), "", object.SHA1); err == nil {
		t.Fatalf("NewStore(empty) succeeded")
	}
	if _, err := openTestObjects(t, context.Background(), objectsDir, object.Format(0)); err == nil {
		t.Fatalf("NewStore(invalid format) succeeded")
	}
	if err := os.MkdirAll(objectsDir, 0o777); err != nil {
		t.Fatal(err)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	for _, badMin := range []int{-1, object.SHA1.HexSize() + 1} {
		if _, err := gitdir.OpenObjects(cancelledCtx, filepath.Join(repoDir, "nonexistent"), object.SHA1, gitdir.ObjectOptions{
			MinPrefixHexLen: badMin,
		}); !errors.Is(err, object.ErrInvalidPrefix) {
			t.Fatalf("Open(cancelled, nonexistent, MinPrefixHexLen=%d) = %v, want ErrInvalidPrefix", badMin, err)
		}
		if _, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
			SharedDir:       repoDir,
			MinPrefixHexLen: badMin,
		}); !errors.Is(err, object.ErrInvalidPrefix) {
			t.Fatalf("Open(MinPrefixHexLen=%d) = %v, want ErrInvalidPrefix", badMin, err)
		}
	}

	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
		SharedDir:          repoDir,
		Precious:           true,
		PromisorConfigured: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	if store.Format() != object.SHA1 || store.ObjectsDir() != objectsDir || store.SharedDir() != repoDir {
		t.Fatalf("unexpected store paths/format: %v %q %q", store.Format(), store.ObjectsDir(), store.SharedDir())
	}
	if store.LooseStore() == nil || store.PackStore() == nil || store.MIDXStore() == nil || store.ShallowStore() == nil {
		t.Fatalf("unexpected sub-store bricks")
	}
	if !store.DecodedSizeIndependentMemory() || store.FixedMemoryOverheadBytes() != 1024*1024 {
		t.Fatalf("unexpected memory capability metadata")
	}
	if !store.Precious() || !store.PromisorConfigured() {
		t.Fatalf("expected Precious and PromisorConfigured to be true")
	}
	store.SetPrecious(false)
	if store.Precious() {
		t.Fatalf("SetPrecious(false) did not clear precious flag")
	}
	store.InvalidateMaintenanceFence()
	if len(store.MemberReaders()) < 2 {
		t.Fatalf("MemberReaders len = %d, want >= 2", len(store.MemberReaders()))
	}
	u, err := store.Union()
	if err != nil || u == nil {
		t.Fatalf("Union() = (%v, %v)", u, err)
	}

	defOpts := gitdir.DefaultObjectOptions()
	if !defOpts.ReadReverseIndex {
		t.Fatalf("DefaultOptions().ReadReverseIndex = false, want true")
	}
	if (gitdir.ObjectOptions{}).ReadReverseIndex {
		t.Fatalf("zero-value Options{}.ReadReverseIndex = true, want false")
	}

	if got := (*gitdir.ObjectStore)(nil).StoreID(); got.IsSet() || got != (object.StoreID{}) {
		t.Fatalf("(*ObjectStore)(nil).StoreID() = %v, want zero StoreID", got)
	}
	if !store.StoreID().IsSet() {
		t.Fatal("expected non-nil ObjectStore.StoreID() to be set")
	}

	// Verify MIDX-backed ReadStoredEntry serves from the MIDX's preferred pack (not packStore's first pack)
	// and falls back through Union to a non-deferred pack when the MIDX-selected pack is deferred.
	midxDir := filepath.Join(t.TempDir(), "objects")
	midxStore, err := openTestObjects(t, context.Background(), midxDir, object.SHA1)
	if err != nil {
		t.Fatalf("NewStore(midxDir): %v", err)
	}
	defer func() { _ = midxStore.Close() }()
	if !midxStore.StoreID().IsSet() || midxStore.StoreID() == store.StoreID() {
		t.Fatalf("expected distinct non-zero StoreIDs across opened ObjectStores, got %v and %v", store.StoreID(), midxStore.StoreID())
	}
	_, objsA := publishBlobPack(t, ctx, midxStore, []string{"midx-stored-entry-reuse-payload\n", "only-in-a\n"}, objpack.PackPublishOptions{
		WriteReverseIndex: true,
	})
	_, _ = publishBlobPack(t, ctx, midxStore, []string{"midx-stored-entry-reuse-payload\n", "only-in-b\n"}, objpack.PackPublishOptions{
		WriteReverseIndex: true,
	})
	listed := midxStore.Packs()
	if len(listed) != 2 {
		t.Fatalf("Packs() len = %d, want 2", len(listed))
	}
	firstPF, secondPF := listed[0], listed[1]
	if _, err := midxStore.WriteMIDX(ctx, midx.CandidateWriteOptions{
		PreferredPack: secondPF.Name() + ".pack",
	}); err != nil {
		t.Fatalf("WriteMIDX: %v", err)
	}
	se, avail, err := midxStore.ReadStoredEntry(ctx, objsA[0].ID())
	if err != nil || !avail || se.SourcePackID != secondPF.Name() {
		t.Fatalf("ReadStoredEntry via MIDX = (avail=%v, src=%q, err=%v), want (true, %q, nil)", avail, se.SourcePackID, err, secondPF.Name())
	}
	// Defer secondPF while se holds an active pin on it by persisting one extra loose blob and repacking
	// (so the combined pack has a distinct checksum and secondPF is genuinely retired/deferred); then rebuild
	// MIDX while secondPF remains on disk so MIDX still points at deferred secondPF while the new pack stays non-deferred.
	extraBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("force-distinct-combined-pack\n"))
	if err := midxStore.Persist(ctx, extraBlob); err != nil {
		_ = se.Close()
		t.Fatalf("Persist(extraBlob): %v", err)
	}
	if _, err := midxStore.Repack(ctx, repack.Options{
		ExcludedPacks: []string{firstPF.Name()},
	}); err != nil {
		_ = se.Close()
		t.Fatalf("Repack deferring secondPF: %v", err)
	}
	if _, err := midxStore.WriteMIDX(ctx, midx.CandidateWriteOptions{
		PreferredPack: secondPF.Name() + ".pack",
	}); err != nil {
		_ = se.Close()
		t.Fatalf("WriteMIDX with deferred secondPF: %v", err)
	}
	seFallback, availFallback, err := midxStore.ReadStoredEntry(ctx, objsA[0].ID())
	if err != nil || !availFallback || seFallback.SourcePackID == secondPF.Name() {
		_ = se.Close()
		t.Fatalf("ReadStoredEntry with deferred MIDX pack = (avail=%v, src=%q, err=%v), want available from non-deferred pack (!= %q)", availFallback, seFallback.SourcePackID, err, secondPF.Name())
	}
	_ = seFallback.Close()
	_ = se.Close()
	_ = firstPF
}

func TestFSStoreConfigAndSharedPermissions(t *testing.T) {
	permGroup := fsio.SharedPerm{Kind: fsio.SharedPermGroup}
	if got := fsio.CalcSharedPerm(permGroup, 0o444, false); got != 0o444 {
		t.Fatalf("CalcSharedPerm(group, 0444, file) = %o, want 0444", got)
	}
	if got := fsio.CalcSharedPerm(permGroup, 0o644, false); got != 0o664 {
		t.Fatalf("CalcSharedPerm(group, 0644, file) = %o, want 0664", got)
	}
	if got := fsio.CalcSharedPerm(permGroup, 0o755, true); got != (0o775 | os.ModeSetgid) {
		t.Fatalf("CalcSharedPerm(group, 0755, dir) = %v, want 0775|setgid", got)
	}
	permExact := fsio.SharedPerm{Kind: fsio.SharedPermExact, Mode: 0o640}
	if got := fsio.CalcSharedPerm(permExact, 0o444, false); got != 0o440 {
		t.Fatalf("CalcSharedPerm(0640, 0444, file) = %o, want 0440", got)
	}

	// ClampMtimeSeconds (REQ-object-directory-mtimes-rounding, REQ-object-directory-mtimes-range).
	if got := corepack.ClampMtimeSeconds(time.Unix(-100, 0)); got != 0 {
		t.Fatalf("ClampMtimeSeconds(-100) = %d, want 0", got)
	}
	if got := corepack.ClampMtimeSeconds(time.Unix(1<<33, 0)); got != math.MaxUint32 {
		t.Fatalf("ClampMtimeSeconds(1<<33) = %d, want MaxUint32", got)
	}
}

func TestPhysicalCapabilitiesAndRootSourceFunc(t *testing.T) {
	ctx := context.Background()
	id, err := object.ParseID(object.SHA1, "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391")
	if err != nil {
		t.Fatal(err)
	}

	fn := gc.RootSourceFunc(func(context.Context) ([]object.ID, error) {
		return []object.ID{id}, nil
	})
	roots, err := fn.Roots(ctx)
	if err != nil || !slices.Equal(roots, []object.ID{id}) {
		t.Fatalf("RootSourceFunc.Roots got (%v, %v)", roots, err)
	}

	// Verify gitdir.Init + Open exposes ChunkSource through Repository.Objects() when refs/replace/* is empty!
	repoDir := filepath.Join(t.TempDir(), "repo")
	repo, err := gitdir.Init(ctx, repoDir, gitdir.InitOptions{Bare: true, Format: object.SHA1})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = repo.Close() }()
	if cs, ok, err := corepack.ResolveChunkSource(ctx, repo.Objects()); err != nil || !ok || cs == nil {
		t.Fatalf("ResolveChunkSource(repo.Objects()) with empty replace refs = (%v, %v, %v), want ok=true", cs, ok, err)
	}
	if _, ok := object.UnwrapAs[corepack.PackStreamPublisher](repo.Objects()); !ok {
		t.Fatal("expected repo.Objects() to unwrap PackStreamPublisher")
	}
}

func TestObjectStorePostCloseErrClosedAndMidOpenCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	opts := gitdir.DefaultObjectOptions()
	opts.CreateDirs = true
	opts.SharedDir = repoDir

	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, opts)
	if err != nil {
		t.Fatalf("OpenObjects: %v", err)
	}

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("packed-1\n"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("packed-2\n"))
	bLoose, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("loose-seed\n"))
	if err := store.Persist(ctx, b1, b2); err != nil {
		t.Fatalf("Persist(pack): %v", err)
	}
	if err := store.Persist(ctx, bLoose); err != nil {
		t.Fatalf("Persist(loose): %v", err)
	}
	ipBefore, err := store.UpdateInfoPacks(ctx, true)
	if err != nil || len(ipBefore.PackNames) != 1 {
		t.Fatalf("UpdateInfoPacks(before close) = (%+v, %v)", ipBefore, err)
	}
	rawInfoPacksBefore, err := os.ReadFile(ipBefore.Path)
	if err != nil || len(rawInfoPacksBefore) == 0 {
		t.Fatalf("ReadFile(info/packs): %v", err)
	}

	// Idempotent Close().
	if err := store.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	assertClosed := func(label string, got error) {
		t.Helper()
		if !errors.Is(got, object.ErrStorageFailure) || !errors.Is(got, fs.ErrClosed) {
			t.Fatalf("%s on closed ObjectStore = %v, want object.ErrStorageFailure + fs.ErrClosed", label, got)
		}
	}

	bPost, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("post-close-must-not-write\n"))
	assertClosed("Has", func() error { _, e := store.Has(ctx, b1.ID()); return e }())
	assertClosed("Object", func() error { _, e := store.Object(ctx, b1.ID()); return e }())
	assertClosed("Persist(empty)", store.Persist(ctx))
	assertClosed("Persist(single)", store.Persist(ctx, bPost))
	assertClosed("Persist(batch)", store.Persist(ctx, bPost, b1))
	assertClosed("PersistPromisor(empty)", store.PersistPromisor(ctx))
	assertClosed("PersistPromisor", store.PersistPromisor(ctx, bPost))
	assertClosed("PersistValidated(empty)", store.PersistValidated(ctx))
	assertClosed("PersistValidated", store.PersistValidated(ctx, bPost))
	assertClosed("IngestPack", func() error {
		_, e := store.IngestPack(ctx, bytes.NewReader(nil), objpack.PackPublishOptions{})
		return e
	}())
	assertClosed("PublishPackBytes", func() error { _, e := store.PublishPackBytes(ctx, nil, objpack.PackPublishOptions{}); return e }())
	assertClosed("DeleteUnlistedPack", store.DeleteUnlistedPack(ctx, "pack-deadbeef"))
	assertClosed("PackNames", func() error { _, e := store.PackNames(ctx); return e }())
	assertClosed("UpdateInfoPacks", func() error { _, e := store.UpdateInfoPacks(ctx, true); return e }())
	assertClosed("Refresh", store.Refresh(ctx, bLoose.ID()))
	assertClosed("ExportPacks", func() error { _, e := store.ExportPacks(ctx, objpack.ExportOptions{}); return e }())
	assertClosed("CountLooseShard", func() error { _, e := store.CountLooseShard(ctx, "00"); return e }())
	assertClosed("MeasurePacks", func() error { _, e := store.MeasurePacks(ctx); return e }())
	assertClosed("WriteMIDX", func() error { _, e := store.WriteMIDX(ctx, midx.CandidateWriteOptions{}); return e }())
	assertClosed("MeasureUncovered", func() error { _, e := store.MeasureUncovered(ctx); return e }())
	assertClosed("ExpireMIDX", func() error { _, e := store.ExpireMIDX(ctx, repack.RemovalRoundOptions{}); return e }())
	assertClosed("RepackMIDXBatch", func() error { _, e := store.RepackMIDXBatch(ctx, 1024, repack.RemovalRoundOptions{}); return e }())
	assertClosed("HoldMaintenanceLock", store.HoldMaintenanceLock(ctx, gc.LockShared, 0, lockfile.PIDLockOptions{}, func(context.Context, gc.MaintenanceHold) error { return nil }))
	assertClosed("RunRemovalRound", func() error { _, e := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{}); return e }())
	assertClosed("Repack", func() error { _, e := store.Repack(ctx, repack.Options{}); return e }())
	assertClosed("PruneLoose", func() error { _, e := store.PruneLoose(ctx, repack.PruneLooseOptions{}); return e }())
	assertClosed("GC", func() error { _, e := store.GC(ctx, repack.GCOptions{}); return e }())
	assertClosed("ShallowBoundary", func() error { _, e := store.ShallowBoundary(ctx); return e }())
	assertClosed("ChangeShallow", func() error { _, e := store.ChangeShallow(ctx, shallow.ChangeOptions{}); return e }())
	assertClosed("PromisorObjects", func() error { _, e := store.PromisorObjects(ctx); return e }())
	assertClosed("PromisedIDMap", func() error { _, e := store.PromisedIDMap(ctx); return e }())
	assertClosed("EvictPromisor", func() error { _, e := store.EvictPromisor(ctx, repack.EvictPromisorOptions{}); return e }())
	assertClosed("Delete", store.Delete(ctx, bLoose.ID()))
	assertClosed("EditAlternates", func() error {
		_, e := store.EditAlternates(ctx, nil, []gitdir.AlternateEdit{{Op: gitdir.AlternateAdd, Path: objectsDir}}, 0, 0)
		return e
	}())
	assertClosed("Dissociate", func() error { _, e := store.Dissociate(ctx, gitdir.DissociateOptions{}); return e }())

	// Verify post-Close calls did NOT create loose object files or truncate info/packs!
	postLoosePath, err := objloose.ObjectPath(objectsDir, bPost.ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, stErr := os.Lstat(postLoosePath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("post-Close Persist created loose file on disk: %v", stErr)
	}
	rawInfoPacksAfter, err := os.ReadFile(ipBefore.Path)
	if err != nil || !bytes.Equal(rawInfoPacksAfter, rawInfoPacksBefore) {
		t.Fatalf("post-Close UpdateInfoPacks mutated info/packs: got %q, want %q (err=%v)", rawInfoPacksAfter, rawInfoPacksBefore, err)
	}

	// Mid-open failure after packBrick opens active packfile descriptors closes packBrick so os.RemoveAll succeeds immediately.
	midFailRepoDir := filepath.Join(t.TempDir(), "mid-open-fail")
	midFailObjDir := filepath.Join(midFailRepoDir, "objects")
	seedOpts := gitdir.DefaultObjectOptions()
	seedOpts.CreateDirs = true
	seedOpts.SharedDir = midFailRepoDir
	seedStore, err := gitdir.OpenObjects(ctx, midFailObjDir, object.SHA1, seedOpts)
	if err != nil {
		t.Fatal(err)
	}
	if err := seedStore.Persist(ctx, b1, b2); err != nil {
		t.Fatal(err)
	}
	if err := seedStore.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(midFailRepoDir, "shallow"), []byte("not-a-valid-hex-oid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.OpenObjects(ctx, midFailObjDir, object.SHA1, seedOpts); err == nil {
		t.Fatal("expected OpenObjects to fail on corrupt shallow file")
	}
	if err := os.RemoveAll(midFailRepoDir); err != nil {
		t.Fatalf("os.RemoveAll after mid-open OpenObjects failure: %v", err)
	}
}
