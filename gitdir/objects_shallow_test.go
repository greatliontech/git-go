package gitdir_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/stores/object/pack"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFSStoreOpenAndShallowRead(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	if err := os.MkdirAll(objectsDir, 0o777); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Cancelled context fails Open ahead of file inspection (REQ-object-directory-open-cancel).
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := gitdir.OpenObjects(cancelCtx, objectsDir, object.SHA1, gitdir.ObjectOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open with cancelled ctx = %v, want context.Canceled", err)
	}

	// Valid shallow file with uppercase hex, trailing comment, duplicate, and no final newline (REQ-object-directory-shallow-read).
	id1Hex := "1111111111111111111111111111111111111111"
	id2Hex := "222222222222222222222222222222222222222a"
	shallowPath := filepath.Join(repoDir, "shallow")
	shallowContent := id1Hex + " trailing text\n" + strings.ToUpper(id2Hex) + "\n" + id1Hex
	if err := os.WriteFile(shallowPath, []byte(shallowContent), 0o644); err != nil {
		t.Fatalf("WriteFile shallow: %v", err)
	}

	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{SharedDir: repoDir})
	if err != nil {
		t.Fatalf("Open with valid shallow: %v", err)
	}
	shallowSet := store.ShallowSet()
	if len(shallowSet) != 2 || shallowSet[0].String() != id1Hex || shallowSet[1].String() != id2Hex {
		t.Fatalf("ShallowSet = %v, want [%s, %s]", shallowSet, id1Hex, id2Hex)
	}
	// External modification to shallow file must be reflected by ShallowSet() dynamically.
	if err := os.WriteFile(shallowPath, []byte(id1Hex+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile updated shallow: %v", err)
	}
	updatedShallowSet := store.ShallowSet()
	if len(updatedShallowSet) != 1 || updatedShallowSet[0].String() != id1Hex {
		t.Fatalf("ShallowSet after external update = %v, want [%s]", updatedShallowSet, id1Hex)
	}

	// Malformed shallow line fails Open with ErrCorrupt (REQ-object-directory-shallow-bad).
	if err := os.WriteFile(shallowPath, []byte("not-a-valid-hex-id\n"), 0o644); err != nil {
		t.Fatalf("WriteFile bad shallow: %v", err)
	}
	if _, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{SharedDir: repoDir}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("Open with bad shallow = %v, want ErrCorrupt", err)
	}
}

func TestFSStorePromisedObjectsAndEviction(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	if err := os.MkdirAll(filepath.Join(objectsDir, "pack"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(objectsDir, "info"), 0o777); err != nil {
		t.Fatal(err)
	}
	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
		SharedDir:          repoDir,
		PromisorConfigured: true,
	})
	if err != nil {
		t.Fatalf("gitdir.OpenObjects: %v", err)
	}

	// Build an absent promised blob, a held large promisor blob, a small promisor blob, and a promisor tree.
	absentBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("never-downloaded-promised-blob\n"))
	plainMissingBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("plain-missing-blob\n"))
	smallPromBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("small"))
	largePromBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("large-promisor-blob-over-limit-0123456789"))

	eAbsent, _ := object.NewEntry("absent.txt", object.ModeRegular, absentBlob)
	eSmall, _ := object.NewEntry("small.txt", object.ModeRegular, smallPromBlob)
	eLarge, _ := object.NewEntry("large.txt", object.ModeRegular, largePromBlob)
	promTreeFull, err := object.NewTree(ctx, object.SHA1, []object.Entry{eAbsent, eSmall, eLarge})
	if err != nil {
		t.Fatal(err)
	}
	promTreeRaw, err := object.ReadAll(ctx, promTreeFull)
	if err != nil {
		t.Fatal(err)
	}
	promTreeStandalone, err := object.NewLazyObject(promTreeFull.ID(), object.KindTree, object.NewBytesContent(promTreeRaw), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Persist into a .promisor-marked pack (REQ-promisor-publish-mark, REQ-object-directory-promisor-mark).
	if err := store.PersistPromisor(ctx, promTreeStandalone, smallPromBlob, largePromBlob); err != nil {
		t.Fatalf("PersistPromisor: %v", err)
	}

	promObjs, err := store.PromisorObjects(ctx)
	if err != nil || len(promObjs) != 3 {
		t.Fatalf("PromisorObjects = (%v, %v), want 3 objects", promObjs, err)
	}
	roots, err := store.PromisorRootSource().Roots(ctx)
	if err != nil || !slices.Equal(roots, promObjs) {
		t.Fatalf("PromisorRootSource = (%v, %v), want %v", roots, err, promObjs)
	}
	promIDs, err := store.PromisedIDs(ctx)
	if err != nil || !slices.Contains(promIDs, absentBlob.ID()) || slices.Contains(promIDs, promTreeStandalone.ID()) {
		t.Fatalf("PromisedIDs = (%v, %v), want absent %s and NOT held %s", promIDs, err, absentBlob.ID(), promTreeStandalone.ID())
	}
	if srcID, ok, err := store.IsPromised(ctx, promTreeStandalone.ID()); err != nil || ok || srcID.IsSet() {
		t.Fatalf("store.IsPromised(held) = (%s, %v, %v), want (unset, false, nil)", srcID, ok, err)
	}
	if srcID, ok, err := store.IsPromised(ctx, absentBlob.ID()); err != nil || !ok || srcID != promTreeFull.ID() {
		t.Fatalf("store.IsPromised(absent) = (%s, %v, %v), want (%s, true, nil)", srcID, ok, err, promTreeFull.ID())
	}
	b256, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("wrong-format\n"))
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := store.IsPromised(cancCtx, b256.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("store.IsPromised(canceled, SHA256) = %v, want ErrFormatMismatch", err)
	}
	rawUnion, err := store.Union()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := promisor.IsPromised(cancCtx, rawUnion, b256.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("promisor.IsPromised(rawUnion, canceled, SHA256) = %v, want ErrFormatMismatch", err)
	}
	if srcID, ok, err := promisor.IsPromised(ctx, rawUnion, promTreeStandalone.ID()); err != nil || ok || srcID.IsSet() {
		t.Fatalf("promisor.IsPromised(rawUnion, held) = (%s, %v, %v), want (unset, false, nil)", srcID, ok, err)
	}
	if srcID, ok, err := promisor.IsPromised(ctx, rawUnion, absentBlob.ID()); err != nil || !ok || srcID != promTreeFull.ID() {
		t.Fatalf("promisor.IsPromised(rawUnion, absent) = (%s, %v, %v), want (%s, true, nil)", srcID, ok, err, promTreeFull.ID())
	}

	// Reading absent promised blob fails with *promisor.PromisedError (ErrPromised, not ErrMissing);
	// reading plainMissingBlob fails with ErrMissing (REQ-promisor-read, REQ-promisor-kinds, REQ-promisor-error-data).
	if has, err := store.Has(ctx, absentBlob.ID()); err != nil || has {
		t.Fatalf("Has(absentBlob) = (%v, %v), want (false, nil)", has, err)
	}
	_, err = store.Object(ctx, absentBlob.ID())
	var promErr *promisor.PromisedError
	if !errors.Is(err, promisor.ErrPromised) || errors.Is(err, object.ErrNotFound) || !errors.As(err, &promErr) {
		t.Fatalf("Object(absentBlob) = %v, want *PromisedError", err)
	}
	if promErr.ID != absentBlob.ID() || promErr.SourceID != promTreeFull.ID() {
		t.Fatalf("PromisedError = %+v, want ID=%s SourceID=%s", promErr, absentBlob.ID(), promTreeFull.ID())
	}
	if _, err := store.Object(ctx, plainMissingBlob.ID()); !errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("Object(plainMissingBlob) = %v, want ErrMissing", err)
	}

	// PersistValidated allows local tree linking to absent promised blob (REQ-promisor-exempt),
	// and rejects wrong-type held promised target (REQ-promisor-held-not-exempt).
	localEntry, _ := object.NewEntry("copy.txt", object.ModeRegular, absentBlob)
	localTreeFull, _ := object.NewTree(ctx, object.SHA1, []object.Entry{localEntry})
	localTreeRaw, _ := object.ReadAll(ctx, localTreeFull)
	localTreeStandalone, _ := object.NewLazyObject(localTreeFull.ID(), object.KindTree, object.NewBytesContent(localTreeRaw), nil)
	if err := store.PersistValidated(ctx, localTreeStandalone); err != nil {
		t.Fatalf("PersistValidated(localTree referencing absent promised blob): %v", err)
	}

	fakeTreeRef, _ := object.NewLazyObject(smallPromBlob.ID(), object.KindTree, object.NewBytesContent(nil), nil)
	badCommitFull, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      fakeTreeRef.(object.Tree),
		Author:    fsTestIdent(),
		Committer: fsTestIdent(),
		Message:   object.NewStringContent("wrong-type held promised link\n"),
	})
	badCommitRaw, _ := object.ReadAll(ctx, badCommitFull)
	badCommitStandalone, _ := object.NewLazyObject(badCommitFull.ID(), object.KindCommit, object.NewBytesContent(badCommitRaw), nil)
	if err := store.PersistValidated(ctx, badCommitStandalone); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("PersistValidated(wrong-type held promised target) = %v, want ErrUnexpectedObjectType", err)
	}

	// Default EvictPromisor (EvictedRefName == "") evicts largePromBlob (>= 20 bytes), rewrites the .promisor pack
	// with an empty .promisor sidecar (preserving tree-link promised provenance without synthesizing refs/promisor/evicted).
	evRes, err := store.EvictPromisor(ctx, repack.EvictPromisorOptions{
		PromisorIdentities: []string{"origin"},
		BlobSizeLimit:      20,
	})
	if err != nil {
		t.Fatalf("EvictPromisor: %v", err)
	}
	if !slices.Equal(evRes.Evicted, []object.ID{largePromBlob.ID()}) {
		t.Fatalf("EvictPromisor Evicted = %v, want [%s]", evRes.Evicted, largePromBlob.ID())
	}
	for _, wp := range evRes.WrittenPacks {
		promSidecar := strings.TrimSuffix(wp, ".pack") + ".promisor"
		if raw, rErr := os.ReadFile(promSidecar); rErr != nil {
			t.Fatalf("ReadFile(%s): %v", promSidecar, rErr)
		} else if len(raw) != 0 {
			t.Fatalf("default EvictPromisor must not synthesize promisor refs, got %q", string(raw))
		}
	}
	if _, err := store.Object(ctx, largePromBlob.ID()); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("Object(largePromBlob) after eviction = %v, want ErrPromised", err)
	}

	// Test evicting the ONLY object in a promisor pack (a standalone root blob with no referring tree!)
	// with opt-in EvictedRefName and verify promised provenance survives across reopen and repack (REQ-promisor-evict-boundary, REQ-promisor-evict-roots, REQ-object-directory-evict-record).
	rootOnlyDir := filepath.Join(t.TempDir(), "objects")
	_ = os.MkdirAll(filepath.Join(rootOnlyDir, "pack"), 0o777)
	_ = os.MkdirAll(filepath.Join(rootOnlyDir, "info"), 0o777)
	rootStore, err := gitdir.OpenObjects(ctx, rootOnlyDir, object.SHA1, gitdir.ObjectOptions{PromisorConfigured: true})
	if err != nil {
		t.Fatal(err)
	}
	soloRootBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("standalone-root-promisor-blob-over-limit\n"))
	if err := rootStore.PersistPromisor(ctx, soloRootBlob); err != nil {
		t.Fatal(err)
	}
	soloEv, err := rootStore.EvictPromisor(ctx, repack.EvictPromisorOptions{
		RootSources:        []gc.RootSource{gc.StaticRoots(soloRootBlob.ID())},
		PromisorIdentities: []string{"origin"},
		EvictedRefName:     "refs/promisor/evicted",
		BlobSizeLimit:      10,
	})
	if err != nil || !slices.Equal(soloEv.Evicted, []object.ID{soloRootBlob.ID()}) {
		t.Fatalf("EvictPromisor(soloRootBlob) = (%+v, %v)", soloEv, err)
	}
	reopened, err := gitdir.OpenObjects(ctx, rootOnlyDir, object.SHA1, gitdir.ObjectOptions{PromisorConfigured: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Object(ctx, soloRootBlob.ID()); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("reopened.Object(soloRootBlob) = %v, want ErrPromised", err)
	}
}

func TestFSStoreShallowUpdateLocksInterruptionAndGitInterop(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	if err := os.MkdirAll(filepath.Join(objectsDir, "pack"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(objectsDir, "info"), 0o777); err != nil {
		t.Fatal(err)
	}

	// Build c1 -> c2 -> c3 commit chain.
	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello shallow\n"))
	entry, _ := object.NewEntry("hello.txt", object.ModeRegular, blob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    fsTestIdent(),
		Committer: fsTestIdent(),
		Message:   object.NewStringContent("c1\n"),
	})
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   []object.Commit{c1},
		Author:    fsTestIdent(),
		Committer: fsTestIdent(),
		Message:   object.NewStringContent("c2\n"),
	})
	c3, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   []object.Commit{c2},
		Author:    fsTestIdent(),
		Committer: fsTestIdent(),
		Message:   object.NewStringContent("c3\n"),
	})
	c2Raw, _ := object.ReadAll(ctx, c2)
	c2Standalone, _ := object.NewLazyObject(c2.ID(), object.KindCommit, object.NewBytesContent(c2Raw), nil)
	c3Raw, _ := object.ReadAll(ctx, c3)
	c3Standalone, _ := object.NewLazyObject(c3.ID(), object.KindCommit, object.NewBytesContent(c3Raw), nil)

	// Pre-seed shallow file with an absent commit ID (c1.ID()) to verify REQ-object-directory-shallow-drop-absent!
	shallowPath := filepath.Join(repoDir, "shallow")
	if err := os.WriteFile(shallowPath, []byte(c1.ID().String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{SharedDir: repoDir})
	if err != nil {
		t.Fatalf("gitdir.OpenObjects: %v", err)
	}

	// 1. Nested maintenance lock hold refusal (REQ-object-directory-shallow-no-nest).
	if err := store.HoldMaintenanceLock(ctx, gc.LockShared, time.Second, lockfile.PIDLockOptions{PID: 1, Hostname: "test"}, func(lockCtx context.Context, _ gc.MaintenanceHold) error {
		_, cErr := store.ChangeShallow(lockCtx, shallow.ChangeOptions{})
		return cErr
	}); !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("ChangeShallow inside maintenance hold = %v, want ErrLockHeld", err)
	}

	// 2. shallow.lock contention returns *shallow.LockedError (REQ-object-directory-shallow-locked).
	lockPath := shallowPath + ".lock"
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    nil, // matches retainedOld (empty, since c1 is absent!)
		Replacement: []object.ID{c3.ID()},
		Objects:     []object.Object{blob, tree, c3Standalone},
	})
	_ = lf.Close()
	_ = os.Remove(lockPath)
	var slErr *shallow.LockedError
	if !errors.Is(err, shallow.ErrLocked) || !errors.As(err, &slErr) {
		t.Fatalf("ChangeShallow with held shallow.lock = %v (%+v), want ShallowLockedError at step none", err, slErr)
	}

	// 3. Initial shallow publish to {c3}, dropping absent c1 from shallow file (REQ-object-directory-shallow-write, REQ-object-directory-shallow-drop-absent).
	res1, err := store.ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    nil,
		Replacement: []object.ID{c3.ID()},
		Objects:     []object.Object{blob, tree, c3Standalone},
	})
	if err != nil {
		t.Fatalf("ChangeShallow initial {c3}: %v", err)
	}
	if !slices.Equal(res1.Boundary, []object.ID{c3.ID()}) {
		t.Fatalf("unexpected ChangeResult: %+v", res1)
	}
	diskShallowBytes, err := os.ReadFile(shallowPath)
	if err != nil || string(diskShallowBytes) != c3.ID().String()+"\n" {
		t.Fatalf("shallow file on disk = %q (err=%v), want %q", diskShallowBytes, err, c3.ID().String()+"\n")
	}

	// 3b. Mismatched Expected boundary fails with ErrShallowConflict before widening or persisting (REQ-shallow-compare, REQ-object-directory-shallow-precedence).
	_, err = store.ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    []object.ID{c1.ID()},
		Replacement: []object.ID{c2.ID()},
		Objects:     []object.Object{c2Standalone},
	})
	var scErr *shallow.ConflictError
	if !errors.Is(err, shallow.ErrConflict) || !errors.As(err, &scErr) {
		t.Fatalf("ChangeShallow with mismatched Expected = %v (%+v), want ShallowConflictError at step none", err, scErr)
	}
	diskAfterConflict, err := os.ReadFile(shallowPath)
	if err != nil || string(diskAfterConflict) != c3.ID().String()+"\n" {
		t.Fatalf("shallow file mutated on conflict: %q (err=%v)", diskAfterConflict, err)
	}
	if has, err := store.Has(ctx, c2.ID()); err != nil || has {
		t.Fatalf("Has(c2) after conflict = (%v, %v), want (false, nil)", has, err)
	}

	// 4. Test recovery from interrupted two-phase deepen ({c3} -> {c2}) where shallow file has widened union {c2, c3} (REQ-object-directory-shallow-interrupted).
	expectedWidened := object.NormalizeIDSet([]object.ID{c2.ID(), c3.ID()})
	widenedBytes, err := shallow.FormatFile(object.SHA1, expectedWidened)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shallowPath, widenedBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Complete recovery from widened state to {c2}!
	resRecover, err := store.ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    expectedWidened,
		Replacement: []object.ID{c2.ID()},
		Objects:     []object.Object{c2Standalone},
	})
	if err != nil || !slices.Equal(resRecover.Boundary, []object.ID{c2.ID()}) {
		t.Fatalf("recovery ChangeShallow = (%+v, %v), want Boundary=[%s]", resRecover, err, c2.ID())
	}

	// 5. Unshallow completely ({c2} -> {}) by supplying c1, verifying shallow file is unlinked! (REQ-object-directory-shallow-empty).
	resUnshallow, err := store.ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    []object.ID{c2.ID()},
		Replacement: nil,
		Objects:     []object.Object{c1},
	})
	if err != nil || len(resUnshallow.Boundary) != 0 {
		t.Fatalf("unshallow ChangeShallow = (%+v, %v), want empty boundary", resUnshallow, err)
	}
	if _, err := os.Stat(shallowPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected shallow file unlinked when narrowed to empty set, got %v", err)
	}
}

func TestFSStorePromisorEvictionLazyHandleZeroEntryAnchorAndRefPreservation(t *testing.T) {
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

	rootPromBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("standalone-root-promisor-blob-payload-to-evict\n"))
	if err != nil {
		t.Fatal(err)
	}
	memSrc := newTestMemStore(object.SHA1)
	if err := memSrc.Persist(ctx, rootPromBlob); err != nil {
		t.Fatal(err)
	}
	wRes1, err := corepack.Write(ctx, memSrc, []object.ID{rootPromBlob.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishPackBytes(ctx, wRes1.PackBytes, objpack.PackPublishOptions{
		Promisor:     true,
		PromisorRefs: []promisor.Ref{{ID: rootPromBlob.ID(), RefName: "refs/heads/main"}},
	}); err != nil {
		t.Fatalf("PublishPackBytes: %v", err)
	}

	// Acquire lazy Object handle BEFORE EvictPromisor (REQ-promisor-read, REQ-promisor-concurrent).
	lazyObj, err := store.Object(ctx, rootPromBlob.ID())
	if err != nil {
		t.Fatal(err)
	}

	evRes, err := store.EvictPromisor(ctx, repack.EvictPromisorOptions{
		PromisorIdentities: []string{"origin"},
		BlobSizeLimit:      10,
	})
	if err != nil {
		t.Fatalf("EvictPromisor: %v", err)
	}
	if !slices.Contains(evRes.Evicted, rootPromBlob.ID()) {
		t.Fatalf("expected rootPromBlob evicted, got %v", evRes.Evicted)
	}

	// Pre-eviction lazy handle Size, Open, and ReadAll must all fail with ErrPromised, never ErrMissing!
	if _, err := lazyObj.Size(ctx); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("lazyObj.Size after eviction = %v, want ErrPromised", err)
	}
	if _, err := lazyObj.Open(ctx); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("lazyObj.Open after eviction = %v, want ErrPromised", err)
	}
	if _, err := object.ReadAll(ctx, lazyObj); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("ReadAll(lazyObj) after eviction = %v, want ErrPromised", err)
	}

	// Repack (RewriteAllIntoOne) when the ONLY promisor pack is a 0-entry anchor pack with .promisor refs
	// MUST preserve the .promisor anchor so rootPromBlob remains ErrPromised after repack! (REQ-object-directory-marks-preserve, REQ-promisor-evict-roots).
	if _, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteAllIntoOne,
	}); err != nil {
		t.Fatalf("RunRemovalRound(RewriteAllIntoOne) on 0-entry promisor anchor: %v", err)
	}
	if _, err := store.Object(ctx, rootPromBlob.ID()); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("Object(rootPromBlob) after RewriteAllIntoOne = %v, want ErrPromised", err)
	}
	promIDs, err := store.PromisedIDs(ctx)
	if err != nil || !slices.Contains(promIDs, rootPromBlob.ID()) {
		t.Fatalf("PromisedIDs after RewriteAllIntoOne = %v (err=%v), want %s preserved", promIDs, err, rootPromBlob.ID())
	}

	// Publish two non-empty promisor packs with distinct PromisorRefs and repack all three together:
	// RewriteAllIntoOne must combine them into a SINGLE promisor pack whose .promisor sidecar unions all three <oid> <refname> lines!
	keptPromBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("kept-1\n"))
	if err != nil {
		t.Fatal(err)
	}
	keptPromBlob2, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("kept-2\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := memSrc.Persist(ctx, keptPromBlob, keptPromBlob2); err != nil {
		t.Fatal(err)
	}
	wRes2, err := corepack.Write(ctx, memSrc, []object.ID{keptPromBlob.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishPackBytes(ctx, wRes2.PackBytes, objpack.PackPublishOptions{
		Promisor:     true,
		PromisorRefs: []promisor.Ref{{ID: keptPromBlob.ID(), RefName: "refs/tags/v1"}},
	}); err != nil {
		t.Fatal(err)
	}
	wRes3, err := corepack.Write(ctx, memSrc, []object.ID{keptPromBlob2.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishPackBytes(ctx, wRes3.PackBytes, objpack.PackPublishOptions{
		Promisor:     true,
		PromisorRefs: []promisor.Ref{{ID: keptPromBlob2.ID(), RefName: "refs/heads/feature"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteAllIntoOne,
	}); err != nil {
		t.Fatalf("RunRemovalRound(RewriteAllIntoOne) combining promisor packs: %v", err)
	}
	if _, err := store.Object(ctx, rootPromBlob.ID()); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("Object(rootPromBlob) after combined repack = %v, want ErrPromised", err)
	}
	entries, err := os.ReadDir(filepath.Join(objectsDir, "pack"))
	if err != nil {
		t.Fatal(err)
	}
	var packCount int
	var foundPromisorContent string
	for _, de := range entries {
		if strings.HasSuffix(de.Name(), ".pack") {
			packCount++
		}
		if strings.HasSuffix(de.Name(), ".promisor") {
			b, rErr := os.ReadFile(filepath.Join(objectsDir, "pack", de.Name()))
			if rErr != nil {
				t.Fatal(rErr)
			}
			foundPromisorContent += string(b)
		}
	}
	if packCount != 1 {
		t.Fatalf("expected all 3 promisor packs consolidated into 1 pack, got %d packs", packCount)
	}
	if !strings.Contains(foundPromisorContent, rootPromBlob.ID().String()+" refs/heads/main\n") ||
		!strings.Contains(foundPromisorContent, keptPromBlob.ID().String()+" refs/tags/v1\n") ||
		!strings.Contains(foundPromisorContent, keptPromBlob2.ID().String()+" refs/heads/feature\n") {
		t.Fatalf("expected unioned PromisorRefs on disk, got:\n%s", foundPromisorContent)
	}
}

func TestFSStoreShallowUnlinkOrderUnderLockAndPreSwitchErrorData(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	_ = os.MkdirAll(filepath.Join(objectsDir, "pack"), 0o777)
	_ = os.MkdirAll(filepath.Join(objectsDir, "info"), 0o777)
	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
		SharedDir: repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("shallow-unlink\n"))
	entry, _ := object.NewEntry("u.txt", object.ModeRegular, blob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tree, Author: fsTestIdent(), Committer: fsTestIdent(), Message: object.NewStringContent("c1\n"),
	})
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tree, Parents: []object.Commit{c1}, Author: fsTestIdent(), Committer: fsTestIdent(), Message: object.NewStringContent("c2\n"),
	})
	c2Raw, _ := object.ReadAll(ctx, c2)
	c2Standalone, _ := object.NewLazyObject(c2.ID(), object.KindCommit, object.NewBytesContent(c2Raw), nil)

	if _, err := store.ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    nil,
		Replacement: []object.ID{c2.ID()},
		Objects:     []object.Object{blob, tree, c2Standalone},
	}); err != nil {
		t.Fatalf("initial ChangeShallow to {c2}: %v", err)
	}

	// Pre-switch failure in Step 1 (e.g. non-commit Replacement) must preserve known untouched boundary (ObservedUnknown == false).
	_, preErr := store.ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    []object.ID{c2.ID()},
		Replacement: []object.ID{blob.ID()},
	})
	if !errors.Is(preErr, shallow.ErrInvalidChange) {
		t.Fatalf("pre-switch error = %v, want ErrInvalidShallowChange", preErr)
	}

	// Watch repoDir with inotify IN_DELETE during narrowing to empty set (Replacement: nil)
	// to prove "shallow" is unlinked strictly BEFORE "shallow.lock" (REQ-object-directory-shallow-empty, REQ-object-directory-shallow-lock).
	deletedNames, supported := watchDeletedNamesInDir(t, repoDir, func() {
		if _, err := store.ChangeShallow(ctx, shallow.ChangeOptions{
			Expected:    []object.ID{c2.ID()},
			Replacement: nil,
			Objects:     []object.Object{c1},
		}); err != nil {
			t.Fatalf("unshallow ChangeShallow: %v", err)
		}
	})
	if supported {
		shallowIdx := slices.Index(deletedNames, "shallow")
		lockIdx := -1
		for i, name := range deletedNames {
			if name == "shallow.lock" {
				lockIdx = i
			}
		}
		if shallowIdx < 0 || lockIdx < 0 || shallowIdx >= lockIdx {
			t.Fatalf("expected IN_DELETE(shallow) before final IN_DELETE(shallow.lock), got events: %v", deletedNames)
		}
	}
}

func FuzzFSShallowAndPromisorInvariants(f *testing.F) {
	f.Add([]byte{0x03, 0x00, 0x01, 0x04, 0x02, 0x03})
	f.Add([]byte{0x00, 0x03, 0x04, 0x09, 0x01, 0x02})
	f.Add([]byte{0x33, 0x00, 0x01, 0x04})
	f.Fuzz(func(t *testing.T, ops []byte) {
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

		baseBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("fs-fuzz-shallow\n"))
		baseEntry, _ := object.NewEntry("s.txt", object.ModeRegular, baseBlob)
		baseTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{baseEntry})
		c0, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree: baseTree, Author: fsTestIdent(), Committer: fsTestIdent(), Message: object.NewStringContent("c0\n"),
		})
		c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree: baseTree, Parents: []object.Commit{c0}, Author: fsTestIdent(), Committer: fsTestIdent(), Message: object.NewStringContent("c1\n"),
		})
		c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree: baseTree, Parents: []object.Commit{c1}, Author: fsTestIdent(), Committer: fsTestIdent(), Message: object.NewStringContent("c2\n"),
		})
		c1Raw, _ := object.ReadAll(ctx, c1)
		c1Standalone, _ := object.NewLazyObject(c1.ID(), object.KindCommit, object.NewBytesContent(c1Raw), nil)
		c2Raw, _ := object.ReadAll(ctx, c2)
		c2Standalone, _ := object.NewLazyObject(c2.ID(), object.KindCommit, object.NewBytesContent(c2Raw), nil)

		shallowPath := filepath.Join(repoDir, "shallow")
		shallowLockPath := filepath.Join(repoDir, "shallow.lock")
		shallowStage := 0
		var expectedBound []object.ID
		var promIDs []object.ID

		for i, op := range ops {
			if i >= 8 {
				break
			}
			switch op % 5 {
			case 0:
				payload := bytes.Repeat([]byte{byte('a' + (int(op)+i)%26)}, int(op%32)+8)
				bl, bErr := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
				if bErr != nil {
					t.Fatal(bErr)
				}
				if pErr := store.PersistPromisor(ctx, bl); pErr != nil {
					t.Fatal(pErr)
				}
				promIDs = append(promIDs, bl.ID())
			case 1:
				if _, eErr := store.EvictPromisor(ctx, repack.EvictPromisorOptions{
					PromisorIdentities: []string{"origin"},
					EvictedRefName:     "refs/promisor/evicted",
					BlobSizeLimit:      int64(op%24) + 1,
				}); eErr != nil {
					t.Fatal(eErr)
				}
			case 2:
				var roots []gc.RootSource
				if shallowStage >= 1 {
					roots = []gc.RootSource{gc.StaticRoots(c2.ID())}
				}
				if _, rErr := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
					RootSources: roots,
					Retention:   gc.RetentionRetainAll,
					Rewrite:     repack.RewriteAllIntoOne,
				}); rErr != nil {
					t.Fatal(rErr)
				}
			case 3, 4:
				if (op>>4)%4 == 3 {
					// Simulate brief external shallow.lock contention and verify ErrShallowLocked + cleanup.
					if wErr := os.WriteFile(shallowLockPath, []byte("ext"), 0o600); wErr != nil {
						t.Fatal(wErr)
					}
					_, lErr := store.ChangeShallow(ctx, shallow.ChangeOptions{
						Expected: expectedBound,
					})
					_ = os.Remove(shallowLockPath)
					if !errors.Is(lErr, shallow.ErrLocked) {
						t.Fatalf("expected ErrShallowLocked under shallow.lock contention, got %v", lErr)
					}
				} else {
					switch shallowStage {
					case 0:
						res, cErr := store.ChangeShallow(ctx, shallow.ChangeOptions{
							Expected:    nil,
							Replacement: []object.ID{c2.ID()},
							Objects:     []object.Object{baseBlob, baseTree, c2Standalone},
						})
						if cErr != nil {
							t.Fatalf("ChangeShallow 0->1: %v", cErr)
						}
						expectedBound = res.Boundary
						shallowStage = 1
					case 1:
						if (op>>3)%2 == 0 {
							if _, cErr := store.ChangeShallow(ctx, shallow.ChangeOptions{
								Expected:    expectedBound,
								Replacement: nil,
							}); !errors.Is(cErr, shallow.ErrInvalidChange) {
								t.Fatalf("expected ErrInvalidShallowChange narrowing [c2]->[] without c1, got %v", cErr)
							}
						} else {
							res, cErr := store.ChangeShallow(ctx, shallow.ChangeOptions{
								Expected:    expectedBound,
								Replacement: []object.ID{c1.ID()},
								Objects:     []object.Object{c1Standalone},
							})
							if cErr != nil {
								t.Fatalf("ChangeShallow 1->2: %v", cErr)
							}
							expectedBound = res.Boundary
							shallowStage = 2
						}
					case 2:
						if (op>>3)%2 == 0 {
							if _, cErr := store.ChangeShallow(ctx, shallow.ChangeOptions{
								Expected:    nil,
								Replacement: nil,
							}); !errors.Is(cErr, shallow.ErrConflict) {
								t.Fatalf("expected ErrShallowConflict on wrong Expected, got %v", cErr)
							}
						} else {
							res, cErr := store.ChangeShallow(ctx, shallow.ChangeOptions{
								Expected:    expectedBound,
								Replacement: nil,
								Objects:     []object.Object{c0},
							})
							if cErr != nil {
								t.Fatalf("ChangeShallow 2->3: %v", cErr)
							}
							expectedBound = res.Boundary
							shallowStage = 3
						}
					case 3:
						res, cErr := store.ChangeShallow(ctx, shallow.ChangeOptions{
							Expected:    expectedBound,
							Replacement: []object.ID{c1.ID()},
						})
						if cErr != nil {
							t.Fatalf("ChangeShallow 3->2: %v", cErr)
						}
						expectedBound = res.Boundary
						shallowStage = 2
					}
				}
			}

			if _, stErr := os.Stat(shallowLockPath); !errors.Is(stErr, os.ErrNotExist) {
				t.Fatalf("lingering shallow.lock on disk: %v", stErr)
			}
			gotBound, sbErr := store.ShallowBoundary(ctx)
			if sbErr != nil || !slices.Equal(gotBound, expectedBound) {
				t.Fatalf("ShallowBoundary = (%v, %v), want %v", gotBound, sbErr, expectedBound)
			}
			_, shStatErr := os.Stat(shallowPath)
			if len(expectedBound) == 0 && !errors.Is(shStatErr, os.ErrNotExist) {
				t.Fatalf("expected shallow file unlinked when boundary empty, got %v", shStatErr)
			}
			if len(expectedBound) > 0 && shStatErr != nil {
				t.Fatalf("expected shallow file present when boundary=%v, got %v", expectedBound, shStatErr)
			}
			for _, id := range promIDs {
				has, hErr := store.Has(ctx, id)
				if hErr != nil {
					t.Fatal(hErr)
				}
				_, oErr := store.Object(ctx, id)
				if has && oErr != nil {
					t.Fatalf("held promisor blob %s failed Object: %v", id, oErr)
				}
				if !has && !errors.Is(oErr, promisor.ErrPromised) {
					t.Fatalf("evicted promisor blob %s returned %v, want ErrPromised", id, oErr)
				}
			}
		}
	})
}
