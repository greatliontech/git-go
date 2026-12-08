package lfsfs_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/stores/lfs/fs"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestFSStoreLayoutConfinementIncompleteBorrowAndRetention(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-store-seam",
		"REQ-lfs-store-forms",
		"REQ-lfs-layout",
		"REQ-lfs-temporary-layout",
		"REQ-lfs-directory-confinement",
		"REQ-lfs-storage-scope",
		"REQ-lfs-put",
		"REQ-lfs-put-atomic",
		"REQ-lfs-get",
		"REQ-lfs-has",
		"REQ-lfs-association",
		"REQ-lfs-uploader",
		"REQ-lfs-single-repository",
		"REQ-lfs-store-owner",
		"REQ-lfs-delete",
		"REQ-lfs-retention-fenced",
		"REQ-lfs-upload-root",
		"REQ-lfs-expiry",
		"REQ-lfs-transfer-basic-resume",
		"REQ-lfs-transfer-basic-resume-guarantee",
		"REQ-lfs-transfer-agent-upload-path",
	)

	ctx := context.Background()
	rootDir := filepath.Join(t.TempDir(), "lfs")
	store, err := lfsfs.Open(context.Background(), rootDir, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	repo1 := lfs.NewRepositoryID("repo-1")
	repo2 := lfs.NewRepositoryID("repo-2")
	alice := lfs.NewPrincipalID("uid:alice")
	t0 := time.Unix(1700000000, 0).UTC()

	content := []byte("directory-stored LFS payload bytes\n")
	pair, err := lfs.HashBytes(content)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Upload & verify exact on-disk path `objects/<aa>/<bb>/<oid>` with raw bytes and zero header (`REQ-lfs-layout`).
	upRes, err := store.UploadAvailablePayload(ctx, repo1, alice, bytes.NewReader(content), pair, lfs.DefaultIOBounds(), t0)
	if err != nil || upRes.PendingRootID == "" {
		t.Fatalf("UploadAvailablePayload = (%+v, %v)", upRes, err)
	}
	hexOID := pair.OID.Hex()
	diskObjPath := filepath.Join(rootDir, "objects", hexOID[0:2], hexOID[2:4], hexOID)
	diskBytes, err := os.ReadFile(diskObjPath)
	if err != nil || !bytes.Equal(diskBytes, content) {
		t.Fatalf("expected raw payload at %s, got (%q, %v)", diskObjPath, diskBytes, err)
	}

	// Availability persists across reopening the directory store!
	reopened, err := lfsfs.Open(context.Background(), rootDir, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if avail, err := reopened.HasAvailability(ctx, repo1, pair); err != nil || !avail {
		t.Fatalf("expected persisted availability for repo1 after reopen, got (%v, %v)", avail, err)
	}
	if avail2, err := reopened.HasAvailability(ctx, repo2, pair); err != nil || avail2 {
		t.Fatalf("expected repo2 unavailable after reopen, got (%v, %v)", avail2, err)
	}

	// OpenPayloadRange seeks directly and returns exact subrange (`REQ-lfs-transfer-server-download`).
	rangeRC, err := reopened.OpenPayloadRange(ctx, pair, 10, 12, lfs.DefaultIOBounds())
	if err != nil {
		t.Fatalf("OpenPayloadRange: %v", err)
	}
	rangeBytes, err := io.ReadAll(rangeRC)
	_ = rangeRC.Close()
	if err != nil || !bytes.Equal(rangeBytes, content[10:22]) {
		t.Fatalf("OpenPayloadRange = (%q, %v), want %q", rangeBytes, err, content[10:22])
	}

	// Verify per-OID sharded metadata file exists at `meta/objects/<aa>/<bb>/<oid>.json`!
	oidMetaDiskPath := filepath.Join(rootDir, "meta", "objects", hexOID[0:2], hexOID[2:4], hexOID+".json")
	if _, stErr := os.Stat(oidMetaDiskPath); stErr != nil {
		t.Fatalf("expected sharded per-OID availability metadata at %s: %v", oidMetaDiskPath, stErr)
	}

	// 2. BorrowPayloadFile protects the file against concurrent DeletePayload until release() runs (`REQ-lfs-transfer-agent-upload-path`)!
	// Withdraw pending root first so ONLY the borrow lease protects `pair`.
	if err := store.WithdrawPendingRoot(ctx, upRes.PendingRootID); err != nil {
		t.Fatal(err)
	}
	borrowedPath, releaseBorrow, borrowedOK, err := store.BorrowPayloadFile(ctx, pair)
	if err != nil || !borrowedOK || borrowedPath != diskObjPath {
		t.Fatalf("BorrowPayloadFile = (%q, %v, %v)", borrowedPath, borrowedOK, err)
	}
	delWhileBorrowed, err := store.DeletePayload(ctx, pair, lfs.DefaultDeletePayloadOptions())
	if err != nil || delWhileBorrowed.Outcome != lfs.DeleteRetainedProtected {
		t.Fatalf("DeletePayload while borrowed = (%+v, %v), want DeleteRetainedProtected", delWhileBorrowed, err)
	}
	if err := releaseBorrow(); err != nil {
		t.Fatalf("releaseBorrow: %v", err)
	}

	// 3. `incomplete/<oid>.part` layout, StoredPayloads exclusion of `tmp/` and `incomplete/`, and resume (`REQ-lfs-temporary-layout`, `REQ-lfs-transfer-basic-resume`)!
	partContent := []byte("resumable-fs-payload-0123456789")
	partPair, _ := lfs.HashBytes(partContent)
	lease, claimed, err := store.ClaimIncomplete(ctx, partPair.OID)
	if err != nil || !claimed {
		t.Fatalf("ClaimIncomplete = (%v, %v)", claimed, err)
	}
	// Cross-handle second store on same directory sees `.part.lock` held and returns claimed=false!
	if _, claimedOther, err := reopened.ClaimIncomplete(ctx, partPair.OID); err != nil || claimedOther {
		t.Fatalf("cross-store ClaimIncomplete while locked expected claimed=false, got (%v, %v)", claimedOther, err)
	}
	_, _ = lease.Write(partContent[:12])
	if err := lease.CloseRetain(); err != nil {
		t.Fatalf("CloseRetain: %v", err)
	}
	partDiskPath := filepath.Join(rootDir, "incomplete", partPair.OID.Hex()+".part")
	partOnDisk, err := os.ReadFile(partDiskPath)
	if err != nil || !bytes.Equal(partOnDisk, partContent[:12]) {
		t.Fatalf("expected raw prefix at %s, got (%q, %v)", partDiskPath, partOnDisk, err)
	}
	// `incomplete/` and `tmp/` files must NEVER appear in StoredPayloads (`REQ-lfs-temporary-layout`)!
	if err := os.MkdirAll(filepath.Join(rootDir, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "tmp", "stray"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	storedNow, err := store.StoredPayloads(ctx)
	if err != nil || len(storedNow) != 1 || storedNow[0] != pair {
		t.Fatalf("StoredPayloads must exclude tmp/ and incomplete/: got (%+v, %v)", storedNow, err)
	}

	// Resume and publish -> `.part` file is removed and object is published!
	lease2, claimed, err := store.ClaimIncomplete(ctx, partPair.OID)
	if err != nil || !claimed || lease2.Size() != 12 {
		t.Fatalf("ClaimIncomplete(resume) = (size=%d, claimed=%v, err=%v)", lease2.Size(), claimed, err)
	}
	_, _ = lease2.Write(partContent[12:])
	if _, err := lease2.PublishVerified(ctx, partPair, lfs.DefaultIOBounds()); err != nil {
		t.Fatalf("PublishVerified: %v", err)
	}
	if _, err := os.Stat(partDiskPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected incomplete .part removed after PublishVerified, got %v", err)
	}

	// 4. Symlink escape inside `objects/` is refused by `filetree.Tree` confinement (`REQ-lfs-directory-confinement`)!
	outsideFile := filepath.Join(t.TempDir(), "outside-secret")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	escapePair, _ := lfs.HashBytes([]byte("secret"))
	escHex := escapePair.OID.Hex()
	escDir := filepath.Join(rootDir, "objects", escHex[0:2], escHex[2:4])
	if err := os.MkdirAll(escDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(escDir, escHex)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenPayload(ctx, escapePair, lfs.DefaultIOBounds()); !errors.Is(err, filetree.ErrOutsideRoot) && !errors.Is(err, lfs.ErrPayloadCorrupt) {
		t.Fatalf("symlinked object outside root must be refused, got %v", err)
	}

	// 5. OpenTree over *filetree.OSTree enables BorrowPayloadFile identically to OpenDir (`REQ-lfs-store-forms`, `REQ-lfs-transfer-agent-upload-path`)!
	osTreeDir := filepath.Join(t.TempDir(), "ostree-lfs")
	osTree, err := filetree.OpenOS(osTreeDir, filetree.OSOptions{CreateRoot: true})
	if err != nil {
		t.Fatalf("filetree.OpenOS: %v", err)
	}
	defer func() { _ = osTree.Close() }()
	treeStore, err := lfsfs.OpenTree(context.Background(), osTree, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(osTree): %v", err)
	}
	if _, err := treeStore.PutPayload(ctx, bytes.NewReader(content), lfs.DefaultPutPayloadOptions()); err != nil {
		t.Fatalf("treeStore.PutPayload: %v", err)
	}
	osBorrowedPath, osRelBorrow, osBorrowOK, err := treeStore.BorrowPayloadFile(ctx, pair)
	if err != nil || !osBorrowOK || osBorrowedPath == "" {
		t.Fatalf("OpenTree(osTree).BorrowPayloadFile = (%q, %v, %v), want ok=true", osBorrowedPath, osBorrowOK, err)
	}
	linkedDir := filepath.Join(t.TempDir(), "linked-lfs")
	linkedTree, err := filetree.OpenOS(linkedDir, filetree.OSOptions{CreateRoot: true})
	if err != nil {
		t.Fatalf("filetree.OpenOS(linked): %v", err)
	}
	defer func() { _ = linkedTree.Close() }()
	linkedStore, err := lfsfs.OpenTree(context.Background(), linkedTree, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(linked): %v", err)
	}
	linkOpts := lfs.DefaultPutPayloadOptions()
	linkOpts.Expected = pair
	linkRes, didLink, err := linkedStore.LinkVerifiedPayload(ctx, osBorrowedPath, linkOpts)
	if err != nil || !didLink || linkRes.Pair != pair {
		t.Fatalf("LinkVerifiedPayload = (%+v, %v, %v)", linkRes, didLink, err)
	}
	objRel, _ := lfsfs.ObjectRelPath(pair.OID)
	linkInfo, err := linkedTree.Lstat(ctx, objRel)
	if err != nil || !linkInfo.IsHardlinked() {
		t.Fatalf("linkedTree.Lstat(%s) = (%+v, %v), want IsHardlinked=true", objRel, linkInfo, err)
	}
	_ = osRelBorrow()

	// 6. Single-repository server mode (`OwningRepository`) rejects local cache writes without availability and mismatched owner repos (`REQ-lfs-single-repository`, `REQ-lfs-store-owner`)!
	singleDir := filepath.Join(t.TempDir(), "single-repo-lfs")
	singleOpts := lfsfs.DefaultOptions()
	singleOpts.OwningRepository = repo1
	singleStore, err := lfsfs.Open(context.Background(), singleDir, singleOpts)
	if err != nil {
		t.Fatalf("OpenDir(single): %v", err)
	}
	defer func() { _ = singleStore.Close() }()
	if gotOwner, ok := singleStore.OwningRepository(); !ok || gotOwner != repo1 {
		t.Fatalf("OwningRepository = (%q, %v), want (%q, true)", gotOwner, ok, repo1)
	}
	if _, err := singleStore.PutPayload(ctx, bytes.NewReader(content), lfs.DefaultPutPayloadOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("local cache write into single-repo fs.Store = %v, want ErrInvalidOptions", err)
	}
	if _, err := singleStore.HasAvailability(ctx, repo2, pair); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("mismatched owner repo on single-repo fs.Store = %v, want ErrInvalidOptions", err)
	}
	if _, err := singleStore.UploadAvailablePayload(ctx, repo1, alice, bytes.NewReader(content), pair, lfs.DefaultIOBounds(), t0); err != nil {
		t.Fatalf("singleStore.UploadAvailablePayload(repo1): %v", err)
	}

	// 7. Reentrant RunUnderCollectionLock allows DeletePayload & ExpirePendingRoots on callback context without self-deadlocking (`REQ-lfs-retention-fenced`)!
	if err := store.RunUnderCollectionLock(ctx, func(lctx context.Context) error {
		return store.RunUnderCollectionLock(lctx, func(innerCtx context.Context) error {
			if _, expErr := store.ExpirePendingRoots(innerCtx, t0.Add(time.Hour)); expErr != nil {
				return expErr
			}
			delRes, delErr := store.DeletePayload(innerCtx, pair, lfs.DefaultDeletePayloadOptions())
			if delErr != nil || delRes.Outcome != lfs.DeleteRemoved {
				t.Fatalf("DeletePayload inside RunUnderCollectionLock = (%+v, %v), want DeleteRemoved", delRes, delErr)
			}
			return nil
		})
	}); err != nil {
		t.Fatalf("reentrant RunUnderCollectionLock: %v", err)
	}

	// 8. Symlinked `meta/` or `incomplete/` directory is refused by confined lock acquisition without writing outside root (`REQ-lfs-directory-confinement`)!
	symRoot := filepath.Join(t.TempDir(), "sym-lfs")
	outsideDir := filepath.Join(t.TempDir(), "outside-dir")
	if err := os.MkdirAll(symRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(symRoot, "meta")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(symRoot, "incomplete")); err != nil {
		t.Fatal(err)
	}
	symStore, err := lfsfs.Open(context.Background(), symRoot, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = symStore.Close() }()
	if _, err := symStore.RegisterPendingRoot(ctx, repo1, pair, t0); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("RegisterPendingRoot through symlinked meta/ = %v, want filetree.ErrOutsideRoot", err)
	}
	if _, _, err := symStore.ClaimIncomplete(ctx, pair.OID); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("ClaimIncomplete through symlinked incomplete/ = %v, want filetree.ErrOutsideRoot", err)
	}
	outsideEntries, _ := os.ReadDir(outsideDir)
	if len(outsideEntries) != 0 {
		t.Fatalf("expected zero files written into outsideDir via symlink, found %d", len(outsideEntries))
	}

	// 9. Corrupt pending-root record in `meta/state.json` fails `PendingRoots` (and aborts `Prune`) with `ErrPayloadCorrupt` rather than silently skipping!
	corruptMetaTree := filetree.NewMem(filetree.MemOptions{})
	if err := corruptMetaTree.PublishFile(ctx, "meta/state.json", []byte(`{"next_seq":1,"pending_roots":[{"id":"r1","oid":"bad-oid","size":10,"created_at":"2026-01-01T00:00:00Z"}]}`), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	corruptStore, err := lfsfs.OpenTree(context.Background(), corruptMetaTree, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := corruptStore.PendingRoots(ctx); !errors.Is(err, lfs.ErrPayloadCorrupt) {
		t.Fatalf("corrupt pending-root OID in meta/state.json = %v, want ErrPayloadCorrupt", err)
	}
}

func TestFSStoreRapidLayoutRoundTripAndResume(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-layout",
		"REQ-lfs-put",
		"REQ-lfs-get",
		"REQ-lfs-has",
		"REQ-lfs-transfer-basic-resume-guarantee",
	)

	ctx := context.Background()
	baseTmp := t.TempDir()
	iterNum := 0
	rapid.Check(t, func(rt *rapid.T) {
		iterNum++
		rootDir := filepath.Join(baseTmp, fmt.Sprintf("iter-%d", iterNum))
		store, err := lfsfs.Open(context.Background(), rootDir, lfsfs.DefaultOptions())
		if err != nil {
			rt.Fatal(err)
		}
		defer func() { _ = store.Close() }()

		payload := rapid.SliceOfN(rapid.Byte(), 0, 128).Draw(rt, "payload")
		pair, err := lfs.HashBytes(payload)
		if err != nil {
			rt.Fatal(err)
		}
		useResume := len(payload) >= 2 && rapid.Bool().Draw(rt, "useResume")
		if useResume {
			split := rapid.IntRange(1, len(payload)-1).Draw(rt, "split")
			l1, claimed, err := store.ClaimIncomplete(ctx, pair.OID)
			if err != nil || !claimed {
				rt.Fatalf("ClaimIncomplete(1) = (%v, %v)", claimed, err)
			}
			if _, err := l1.Write(payload[:split]); err != nil {
				rt.Fatal(err)
			}
			if err := l1.CloseRetain(); err != nil {
				rt.Fatal(err)
			}
			l2, claimed, err := store.ClaimIncomplete(ctx, pair.OID)
			if err != nil || !claimed || l2.Size() != int64(split) {
				rt.Fatalf("ClaimIncomplete(2) = (%d, %v, %v)", l2.Size(), claimed, err)
			}
			if _, err := l2.Write(payload[split:]); err != nil {
				rt.Fatal(err)
			}
			if _, err := l2.PublishVerified(ctx, pair, lfs.DefaultIOBounds()); err != nil {
				rt.Fatalf("PublishVerified: %v", err)
			}
		} else {
			res, err := store.PutPayload(ctx, bytes.NewReader(payload), lfs.DefaultPutPayloadOptions())
			if err != nil || res.Pair != pair {
				rt.Fatalf("PutPayload = (%+v, %v)", res, err)
			}
		}

		rc, err := store.OpenPayload(ctx, pair, lfs.DefaultIOBounds())
		if err != nil {
			rt.Fatalf("OpenPayload: %v", err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(got, payload) {
			rt.Fatalf("round-trip payload mismatch")
		}
	})
}

func TestFSStoreLinkVerifiedPayloadConfinementAndLookupAvailableByOID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	storeDir := t.TempDir()
	store, err := lfsfs.Open(context.Background(), storeDir, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	extDir := t.TempDir()
	srcPath := filepath.Join(extDir, "src.bin")
	payload := []byte("confined link-verified payload\n")
	pair, _ := lfs.HashBytes(payload)
	if err := os.WriteFile(srcPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	repoA := lfs.NewRepositoryID("repo-a")
	repoB := lfs.NewRepositoryID("repo-b")
	putOpts := lfs.DefaultPutPayloadOptions()
	putOpts.Expected = pair
	putOpts.Repo = repoA
	putOpts.Uploader = lfs.NewPrincipalID("alice")
	putOpts.RecordAvailability = true

	res, linked, err := store.LinkVerifiedPayload(ctx, srcPath, putOpts)
	if err != nil || !linked || res.Pair != pair || !res.AvailabilityRecorded {
		t.Fatalf("LinkVerifiedPayload = (%+v, %v, %v)", res, linked, err)
	}
	if gotPair, ok, lErr := store.LookupAvailableByOID(ctx, repoA, pair.OID); lErr != nil || !ok || gotPair != pair {
		t.Fatalf("LookupAvailableByOID(repoA) = (%+v, %v, %v)", gotPair, ok, lErr)
	}
	if _, ok, lErr := store.LookupAvailableByOID(ctx, repoB, pair.OID); lErr != nil || ok {
		t.Fatalf("LookupAvailableByOID(repoB) = (%v, %v), want (false, nil)", ok, lErr)
	}

	// Replace `tmp` inside storeDir with a symlink escaping the root: LinkVerifiedPayload MUST fail with ErrOutsideRoot (never swallow!).
	_ = os.RemoveAll(filepath.Join(storeDir, "tmp"))
	escapeDir := t.TempDir()
	if err := os.Symlink(escapeDir, filepath.Join(storeDir, "tmp")); err != nil {
		t.Fatal(err)
	}
	payload2 := []byte("second payload attempting escape\n")
	pair2, _ := lfs.HashBytes(payload2)
	srcPath2 := filepath.Join(extDir, "src2.bin")
	if err := os.WriteFile(srcPath2, payload2, 0o644); err != nil {
		t.Fatal(err)
	}
	putOpts2 := putOpts
	putOpts2.Expected = pair2
	if _, linked2, escapeErr := store.LinkVerifiedPayload(ctx, srcPath2, putOpts2); !errors.Is(escapeErr, filetree.ErrOutsideRoot) || linked2 {
		t.Fatalf("LinkVerifiedPayload(symlinked tmp) = (%v, %v), want (false, ErrOutsideRoot)", linked2, escapeErr)
	}

	// Decorated *filetree.OSTree preserves BorrowPayloadFile and LinkVerifiedPayload via filetree.UnwrapAs
	// AND routes publication through outer MkdirAll + Renamer rather than bypassing decorators via concrete *OSTree!
	wrappedRoot := t.TempDir()
	rawOSTree, err := filetree.OpenOS(wrappedRoot, filetree.OSOptions{CreateRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawOSTree.Close() })
	decTree := &decoratedOSTree{Tree: rawOSTree}
	wrappedStore, err := lfsfs.OpenTree(context.Background(), decTree, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wrappedStore.Close() })
	putWrapped := lfs.DefaultPutPayloadOptions()
	putWrapped.Expected = pair
	if _, okLink, wErr := wrappedStore.LinkVerifiedPayload(ctx, srcPath, putWrapped); wErr != nil || !okLink {
		t.Fatalf("LinkVerifiedPayload(decorated OSTree) = (%v, %v), want (true, nil)", okLink, wErr)
	}
	if !decTree.renameCalled {
		t.Fatalf("LinkVerifiedPayload bypassed outer Renamer decorator!")
	}
	bPath, bRel, bOK, bErr := wrappedStore.BorrowPayloadFile(ctx, pair)
	if bErr != nil || !bOK || bPath == "" {
		t.Fatalf("BorrowPayloadFile(decorated OSTree) = (%q, %v, %v)", bPath, bOK, bErr)
	}
	_ = bRel()

	// A path-remapping decorator exposing UnwrapTree() without intercepting HostRooter MUST NOT borrow an unremapped decoy file!
	remapRoot := t.TempDir()
	rawRemapOS, err := filetree.OpenOS(remapRoot, filetree.OSOptions{CreateRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawRemapOS.Close() })
	remapStore, err := lfsfs.OpenTree(context.Background(), &prefixedTestTree{Tree: rawRemapOS, prefix: "tenant-a/"}, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remapStore.Close() })
	if _, pErr := remapStore.PutPayload(ctx, bytes.NewReader(payload), putWrapped); pErr != nil {
		t.Fatal(pErr)
	}
	// Plant an unremapped decoy file of the exact same byte size at `<remapRoot>/objects/<xx>/<yy>/<oid>`!
	objRel, _ := lfsfs.ObjectRelPath(pair.OID)
	decoyAbs := filepath.Join(remapRoot, filepath.FromSlash(objRel))
	if err := os.MkdirAll(filepath.Dir(decoyAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(decoyAbs, bytes.Repeat([]byte("X"), len(payload)), 0o644); err != nil {
		t.Fatal(err)
	}
	if gotBorrow, gotRel, gotOK, gotErr := remapStore.BorrowPayloadFile(ctx, pair); gotErr != nil || gotOK || gotBorrow != "" || gotRel != nil {
		t.Fatalf("BorrowPayloadFile(path-remapped tree with decoy) = (%q, %v, %v), want (\"\", false, nil)", gotBorrow, gotOK, gotErr)
	}
	if _, remLinked, remLinkErr := remapStore.LinkVerifiedPayload(ctx, srcPath2, putOpts2); remLinkErr != nil || remLinked {
		t.Fatalf("LinkVerifiedPayload(path-remapped tree) = (%v, %v), want (false, nil)", remLinked, remLinkErr)
	}
	if _, stErr := os.Stat(filepath.Join(remapRoot, "tmp")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("LinkVerifiedPayload(path-remapped tree) wrote unremapped <remapRoot>/tmp: %v", stErr)
	}
}

type decoratedOSTree struct {
	filetree.Tree
	renameCalled bool
}

func (d *decoratedOSTree) UnwrapTree() any { return d.Tree }
func (d *decoratedOSTree) InterceptedTreeCapabilities() []any {
	return []any{filetree.Renamer(d)}
}
func (d *decoratedOSTree) Rename(ctx context.Context, src, dst string, replace bool) error {
	d.renameCalled = true
	ren, _ := filetree.UnwrapAs[filetree.Renamer](d.Tree)
	return ren.Rename(ctx, src, dst, replace)
}

type prefixedTestTree struct {
	filetree.Tree
	prefix string
}

func (p *prefixedTestTree) UnwrapTree() any { return p.Tree }
func (p *prefixedTestTree) pfx(rel string) string {
	if rel == "" {
		if len(p.prefix) > 0 && p.prefix[len(p.prefix)-1] == '/' {
			return p.prefix[:len(p.prefix)-1]
		}
		return p.prefix
	}
	return p.prefix + rel
}
func (p *prefixedTestTree) Open(ctx context.Context, rel string) (io.ReadCloser, error) {
	return p.Tree.Open(ctx, p.pfx(rel))
}
func (p *prefixedTestTree) Lstat(ctx context.Context, rel string) (filetree.EntryInfo, error) {
	return p.Tree.Lstat(ctx, p.pfx(rel))
}
func (p *prefixedTestTree) ReadFile(ctx context.Context, rel string) ([]byte, error) {
	return p.Tree.ReadFile(ctx, p.pfx(rel))
}
func (p *prefixedTestTree) Readlink(ctx context.Context, rel string) (string, error) {
	return p.Tree.Readlink(ctx, p.pfx(rel))
}
func (p *prefixedTestTree) ReadDir(ctx context.Context, rel string) ([]filetree.EntryInfo, error) {
	return p.Tree.ReadDir(ctx, p.pfx(rel))
}
func (p *prefixedTestTree) AddFile(ctx context.Context, rel string, data []byte, opts filetree.WriteOptions) error {
	opts.CreateParents = true
	return p.Tree.AddFile(ctx, p.pfx(rel), data, opts)
}
func (p *prefixedTestTree) WriteStream(ctx context.Context, rel string, r io.Reader, opts filetree.WriteOptions) error {
	opts.CreateParents = true
	return p.Tree.WriteStream(ctx, p.pfx(rel), r, opts)
}
func (p *prefixedTestTree) PublishFile(ctx context.Context, rel string, data []byte, opts filetree.WriteOptions) error {
	opts.CreateParents = true
	return p.Tree.PublishFile(ctx, p.pfx(rel), data, opts)
}
func (p *prefixedTestTree) PublishStream(ctx context.Context, rel string, r io.Reader, opts filetree.WriteOptions) error {
	opts.CreateParents = true
	return p.Tree.PublishStream(ctx, p.pfx(rel), r, opts)
}
func (p *prefixedTestTree) LockFile(ctx context.Context, rel string, opts filetree.LockOptions) (filetree.FileLock, error) {
	opts.CreateParents = true
	return p.Tree.LockFile(ctx, p.pfx(rel), opts)
}
func (p *prefixedTestTree) MkdirAll(ctx context.Context, rel string) error {
	return p.Tree.MkdirAll(ctx, p.pfx(rel))
}
func (p *prefixedTestTree) Remove(ctx context.Context, rel string) error {
	return p.Tree.Remove(ctx, p.pfx(rel))
}

func TestFSRunUnderCollectionLockNestedSpanSerialization(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "lfs")
	st, err := lfsfs.Open(ctx, dir, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	repoA := lfs.NewRepositoryID("org/reentrant")
	alice := lfs.NewPrincipalID("uid:alice")
	payload := []byte("nested-collection-lock-payload")
	pair, _ := lfs.HashBytes(payload)
	t0 := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)

	var nestedDone atomic.Bool
	var escapedCtx context.Context
	childEntered := make(chan struct{})
	outerFnReturned := make(chan struct{})
	allowChildExit := make(chan struct{})
	childDone := make(chan error, 1)

	outerDone := make(chan error, 1)
	go func() {
		outerDone <- st.RunUnderCollectionLock(ctx, func(lctx context.Context) error {
			escapedCtx = lctx
			defer close(outerFnReturned)
			// Nested RunUnderCollectionLock on same goroutine can mutate store without deadlocking.
			if err := st.RunUnderCollectionLock(lctx, func(innerCtx context.Context) error {
				_, pErr := st.UploadAvailablePayload(innerCtx, repoA, alice, bytes.NewReader(payload), pair, lfs.DefaultIOBounds(), t0)
				return pErr
			}); err != nil {
				return err
			}
			go func() {
				childDone <- st.RunUnderCollectionLock(lctx, func(innerCtx context.Context) error {
					close(childEntered)
					<-allowChildExit
					root, rErr := st.RegisterPendingRoot(innerCtx, repoA, pair, t0)
					if rErr != nil {
						return rErr
					}
					if err := st.RunUnderCollectionLock(innerCtx, func(grandCtx context.Context) error {
						return st.WithdrawPendingRoot(grandCtx, root.ID)
					}); err != nil {
						return err
					}
					nestedDone.Store(true)
					return nil
				})
			}()
			<-childEntered
			return nil
		})
	}()
	<-childEntered
	<-outerFnReturned
	// Outer RunUnderCollectionLock must wait until the in-flight nested span exits before releasing the lock.
	select {
	case err := <-outerDone:
		t.Fatalf("outer RunUnderCollectionLock returned (%v) while nested child span was still active", err)
	default:
	}
	close(allowChildExit)
	if err := <-childDone; err != nil {
		t.Fatalf("child RunUnderCollectionLock: %v", err)
	}
	if err := <-outerDone; err != nil {
		t.Fatalf("outer RunUnderCollectionLock: %v", err)
	}
	if !nestedDone.Load() {
		t.Fatal("nestedDone = false after outer RunUnderCollectionLock returned")
	}
	if root, err := st.RegisterPendingRoot(escapedCtx, repoA, pair, t0); err != nil {
		t.Fatalf("post-drain RegisterPendingRoot(escapedCtx): %v", err)
	} else if err := st.WithdrawPendingRoot(ctx, root.ID); err != nil {
		t.Fatalf("post-drain WithdrawPendingRoot: %v", err)
	}
}
