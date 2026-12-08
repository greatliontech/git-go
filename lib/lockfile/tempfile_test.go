package lockfile

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestPublishIfAbsentConcurrentRacers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "loose-obj")

	const racers = 12
	var wg sync.WaitGroup
	var createdCount atomic.Int32
	var existedCount atomic.Int32

	for i := range racers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tmp, err := CreateTemp(ctx, dir, "obj", TempOptions{ReadOnlyFinal: true})
			if err != nil {
				t.Errorf("CreateTemp(%d): %v", idx, err)
				return
			}
			defer func() { _ = tmp.Close() }()
			if _, err := tmp.Write([]byte("canonical-loose-bytes")); err != nil {
				t.Errorf("Write(%d): %v", idx, err)
				return
			}
			existed, err := tmp.PublishIfAbsent(ctx, target)
			if err != nil {
				t.Errorf("PublishIfAbsent(%d): %v", idx, err)
				return
			}
			if existed {
				existedCount.Add(1)
			} else {
				createdCount.Add(1)
			}
		}(i)
	}
	wg.Wait()

	if createdCount.Load() != 1 || existedCount.Load() != racers-1 {
		t.Fatalf("created=%d existed=%d, want 1 and %d", createdCount.Load(), existedCount.Load(), racers-1)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "loose-obj" {
		t.Fatalf("unexpected directory entries after race: %v", entries)
	}
	data, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(data, []byte("canonical-loose-bytes")) {
		t.Fatalf("published loose bytes = %q (%v)", data, err)
	}
}

func TestTempFileReadAtWriteAtTruncateWriteAtomicAndPrivateModTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	if _, err := CreateTemp(ctx, dir, "bad/prefix", TempOptions{}); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("CreateTemp with slash prefix = %v, want ErrStorageFailure", err)
	}

	tmp, err := CreateTemp(ctx, filepath.Join(dir, "nested"), "tmp_pack", TempOptions{CreateParents: true})
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	if _, err := tmp.Write([]byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.WriteAt([]byte("ABCD"), 2); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Truncate(8); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 8)
	n, err := tmp.ReadAt(buf, 0)
	if (err != nil && !errors.Is(err, io.EOF)) || n != 8 || string(buf) != "01ABCD67" {
		t.Fatalf("ReadAt = (%d, %q, %v), want 01ABCD67", n, buf, err)
	}
	wantMod := time.Date(2025, 10, 11, 12, 13, 14, 0, time.UTC)
	tmp.SetInitialModTime(wantMod)
	published := filepath.Join(dir, "nested", "final.pack")
	if err := tmp.Publish(ctx, published); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if _, err := tmp.Write([]byte("x")); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("Write after Publish = %v, want ErrStorageFailure", err)
	}

	atomicPath := filepath.Join(dir, "atomic.obj")
	if err := WriteAtomic(ctx, atomicPath, []byte("immutable"), TempOptions{
		ReadOnlyFinal: true,
		ModTime:       wantMod,
	}); err != nil {
		t.Fatalf("WriteAtomic: %v", err)
	}

	// Hardlink atomicPath to peerPath; UpdateFileModTimePrivate must replace atomicPath
	// via copy-on-write without altering peerPath's mtime!
	peerPath := filepath.Join(dir, "peer.obj")
	if err := os.Link(atomicPath, peerPath); err != nil {
		t.Fatal(err)
	}
	newMod := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := UpdateFileModTimePrivate(ctx, atomicPath, newMod, fsio.SharedPerm{}); err != nil {
		t.Fatalf("UpdateFileModTimePrivate(hardlinked): %v", err)
	}
	stAtomic, err := os.Stat(atomicPath)
	if err != nil || !stAtomic.ModTime().Truncate(time.Second).Equal(newMod) || stAtomic.Mode().Perm()&0o200 != 0 {
		t.Fatalf("atomicPath after UpdateFileModTimePrivate = (mode=%04o, mtime=%v, err=%v)", stAtomic.Mode().Perm(), stAtomic.ModTime(), err)
	}
	stPeer, err := os.Stat(peerPath)
	if err != nil || !stPeer.ModTime().Truncate(time.Second).Equal(wantMod) {
		t.Fatalf("hardlinked peerPath mtime altered: got %v (%v), want %v", stPeer.ModTime(), err, wantMod)
	}
	if os.SameFile(stAtomic, stPeer) {
		t.Fatal("expected UpdateFileModTimePrivate to break hardlink")
	}
}

func TestTempOptionsSuffixNoSyncDirAndCreateTempPath(t *testing.T) {
	stipulate.Covers(t, "REQ-filesystem-publish-durable", "REQ-filesystem-publish-bytes")
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	if _, err := CreateTemp(ctx, dir, "stage", TempOptions{Suffix: "/bad"}); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("CreateTemp with slash suffix = %v, want ErrStorageFailure", err)
	}

	tmp, err := CreateTemp(ctx, dir, "stage", TempOptions{Suffix: ".lock", NoSyncDir: true})
	if err != nil {
		t.Fatalf("CreateTemp(Suffix=.lock): %v", err)
	}
	if !strings.HasSuffix(filepath.Base(tmp.Path()), ".lock") {
		t.Fatalf("CreateTemp path = %q, want .lock suffix", tmp.Path())
	}
	if _, err := tmp.Write([]byte("staged-ref\n")); err != nil {
		t.Fatal(err)
	}
	refTarget := filepath.Join(dir, "main")
	if err := tmp.Publish(ctx, refTarget); err != nil {
		t.Fatalf("Publish(NoSyncDir): %v", err)
	}
	got, err := os.ReadFile(refTarget)
	if err != nil || string(got) != "staged-ref\n" {
		t.Fatalf("published refTarget = %q (%v)", got, err)
	}

	explicitStage := filepath.Join(dir, "packed-refs.new")
	explicitTmp, err := CreateTempPath(ctx, explicitStage, TempOptions{NoSyncDir: true})
	if err != nil {
		t.Fatalf("CreateTempPath: %v", err)
	}
	// Contending CreateTempPath fails as ErrStorageFailure (not ErrLockHeld).
	if _, dupErr := CreateTempPath(ctx, explicitStage, TempOptions{}); !errors.Is(dupErr, ErrStorageFailure) || errors.Is(dupErr, ErrLockHeld) {
		t.Fatalf("duplicate CreateTempPath = %v, want ErrStorageFailure without ErrLockHeld", dupErr)
	}
	if _, err := explicitTmp.Write([]byte("# pack-refs with: peeled fully-peeled sorted \n")); err != nil {
		t.Fatal(err)
	}
	packedTarget := filepath.Join(dir, "packed-refs")
	if err := explicitTmp.Publish(ctx, packedTarget); err != nil {
		t.Fatalf("Publish explicitTmp: %v", err)
	}
	if _, stErr := os.Lstat(explicitStage); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("explicitStage still present after Publish: %v", stErr)
	}

	if os.Geteuid() > 0 {
		wxDir := filepath.Join(dir, "wx-only")
		if err := os.Mkdir(wxDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(wxDir, 0o300); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(wxDir, 0o700) }()

		tPubSkip, err := CreateTempPath(ctx, filepath.Join(dir, "pub-skip.new"), TempOptions{NoSyncDir: true})
		if err != nil {
			t.Fatalf("CreateTempPath(NoSyncDir=true): %v", err)
		}
		if err := tPubSkip.Publish(ctx, filepath.Join(wxDir, "pub-skip")); err != nil {
			t.Fatalf("Publish(0300, NoSyncDir=true) failed: %v", err)
		}

		tPubSync, err := CreateTempPath(ctx, filepath.Join(dir, "pub-sync.new"), TempOptions{NoSyncDir: false})
		if err != nil {
			t.Fatalf("CreateTempPath(NoSyncDir=false): %v", err)
		}
		if err := tPubSync.Publish(ctx, filepath.Join(wxDir, "pub-sync")); !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("Publish(0300, NoSyncDir=false) = %v, want ErrOutcomeUnknown", err)
		}

		tAbsSkip, err := CreateTempPath(ctx, filepath.Join(dir, "abs-skip.new"), TempOptions{NoSyncDir: true})
		if err != nil {
			t.Fatalf("CreateTempPath(NoSyncDir=true): %v", err)
		}
		if existed, err := tAbsSkip.PublishIfAbsent(ctx, filepath.Join(wxDir, "abs-skip")); err != nil || existed {
			t.Fatalf("PublishIfAbsent(0300, NoSyncDir=true) = (%v, %v), want (false, nil)", existed, err)
		}

		tAbsSync, err := CreateTempPath(ctx, filepath.Join(dir, "abs-sync.new"), TempOptions{NoSyncDir: false})
		if err != nil {
			t.Fatalf("CreateTempPath(NoSyncDir=false): %v", err)
		}
		if _, err := tAbsSync.PublishIfAbsent(ctx, filepath.Join(wxDir, "abs-sync")); !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("PublishIfAbsent(0300, NoSyncDir=false) = %v, want ErrOutcomeUnknown", err)
		}
	}
}

func TestReadOnlyAtomicReplacementAndPrivateModTimeRefresh(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	roTarget := filepath.Join(dir, "multi-pack-index")
	roOpts := TempOptions{
		BaseMode:      0o444,
		ReadOnlyFinal: true,
	}
	if err := WriteAtomic(ctx, roTarget, []byte("midx-v1"), roOpts); err != nil {
		t.Fatalf("initial WriteAtomic(0444): %v", err)
	}
	// Second WriteAtomic replaces existing 0o444 target atomically.
	if err := WriteAtomic(ctx, roTarget, []byte("midx-v2"), roOpts); err != nil {
		t.Fatalf("replacement WriteAtomic(0444): %v", err)
	}
	if got, err := os.ReadFile(roTarget); err != nil || string(got) != "midx-v2" {
		t.Fatalf("ReadFile after WriteAtomic = (%q, %v), want midx-v2", got, err)
	}

	// FileLock.Commit also replaces an existing 0o444 target atomically.
	lk, err := Acquire(ctx, roTarget, AcquireOptions{
		BaseMode: 0o444,
	})
	if err != nil {
		t.Fatalf("Acquire(roTarget): %v", err)
	}
	if _, err := lk.Write([]byte("midx-v3")); err != nil {
		_ = lk.Rollback()
		t.Fatal(err)
	}
	if err := lk.Commit(ctx); err != nil {
		t.Fatalf("FileLock.Commit over 0o444 target: %v", err)
	}
	if got, err := os.ReadFile(roTarget); err != nil || string(got) != "midx-v3" {
		t.Fatalf("ReadFile after FileLock.Commit = (%q, %v), want midx-v3", got, err)
	}

	// UpdateFileModTimePrivate breaks hardlink and atomically replaces a 0o444 file.
	hardPeer := filepath.Join(dir, "multi-pack-index.peer")
	if err := os.Link(roTarget, hardPeer); err != nil {
		t.Fatal(err)
	}
	refreshedTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := UpdateFileModTimePrivate(ctx, roTarget, refreshedTime, fsio.SharedPerm{}); err != nil {
		t.Fatalf("UpdateFileModTimePrivate on hardlinked 0o444 file: %v", err)
	}
	st, err := os.Stat(roTarget)
	if err != nil || !st.ModTime().Truncate(time.Second).Equal(refreshedTime) || st.Mode()&0o200 != 0 {
		t.Fatalf("Stat(roTarget) after UpdateFileModTimePrivate = (%v, %v), want %v read-only", st, err, refreshedTime)
	}

	// Single-link 0o444 file refresh while a concurrent OpenSharedRead handle is open.
	reader, err := fsio.OpenSharedRead(roTarget)
	if err != nil {
		t.Fatalf("OpenSharedRead(roTarget): %v", err)
	}
	defer func() { _ = reader.Close() }()

	singleLinkTime := time.Date(2026, 7, 2, 14, 0, 0, 0, time.UTC)
	if err := UpdateFileModTimePrivate(ctx, roTarget, singleLinkTime, fsio.SharedPerm{}); err != nil {
		t.Fatalf("UpdateFileModTimePrivate on single-link 0o444 file with open reader: %v", err)
	}
	stSingle, _, err := fsio.StatWithIdentity(roTarget)
	if err != nil || !stSingle.ModTime().Truncate(time.Second).Equal(singleLinkTime) || stSingle.Mode()&0o200 != 0 {
		t.Fatalf("StatWithIdentity(roTarget) after single-link refresh = (%v, %v), want %v read-only", stSingle, err, singleLinkTime)
	}
	_ = reader.Close()

	// Symlink to a 0o444 regular file is replaced with a private regular file without mutating the link target's mtime.
	symTarget := filepath.Join(dir, "sym-loose-obj")
	if err := os.Symlink(roTarget, symTarget); err == nil {
		symRefreshed := time.Date(2026, 8, 3, 16, 0, 0, 0, time.UTC)
		if err := UpdateFileModTimePrivate(ctx, symTarget, symRefreshed, fsio.SharedPerm{}); err != nil {
			t.Fatalf("UpdateFileModTimePrivate on symlink: %v", err)
		}
		lSym, _, err := fsio.LstatWithIdentity(symTarget)
		if err != nil || !lSym.Mode().IsRegular() || !lSym.ModTime().Truncate(time.Second).Equal(symRefreshed) {
			t.Fatalf("LstatWithIdentity(symTarget) after UpdateFileModTimePrivate = (%v, %v), want private regular file at %v", lSym, err, symRefreshed)
		}
		stOrig, _, err := fsio.StatWithIdentity(roTarget)
		if err != nil || !stOrig.ModTime().Truncate(time.Second).Equal(singleLinkTime) {
			t.Fatalf("external symlink target mtime altered: (%v, %v), want %v", stOrig, err, singleLinkTime)
		}
	}

	// Non-regular and missing targets fail as ErrStorageFailure.
	if err := UpdateFileModTimePrivate(ctx, dir, singleLinkTime, fsio.SharedPerm{}); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("UpdateFileModTimePrivate(dir) = %v, want ErrStorageFailure", err)
	}
	if err := UpdateFileModTimePrivate(ctx, filepath.Join(dir, "missing"), singleLinkTime, fsio.SharedPerm{}); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("UpdateFileModTimePrivate(missing) = %v, want ErrStorageFailure", err)
	}

	// Private 0o600 and 0o400 files preserve restricted owner-only modes across copy-on-write replacement.
	for _, privMode := range []os.FileMode{0o600, 0o400} {
		privPath := filepath.Join(dir, "priv-"+privMode.String())
		privPeer := privPath + ".peer"
		if err := WriteAtomic(ctx, privPath, []byte("secret"), TempOptions{
			BaseMode:      privMode,
			ReadOnlyFinal: privMode&0o200 == 0,
		}); err != nil {
			t.Fatalf("WriteAtomic(%04o): %v", privMode, err)
		}
		if err := fsio.LinkNoFollow(privPath, privPeer); err != nil {
			t.Fatalf("LinkNoFollow(%04o): %v", privMode, err)
		}
		if err := UpdateFileModTimePrivate(ctx, privPath, singleLinkTime, fsio.SharedPerm{}); err != nil {
			t.Fatalf("UpdateFileModTimePrivate(%04o): %v", privMode, err)
		}
		stPriv, _, err := fsio.LstatWithIdentity(privPath)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && stPriv.Mode().Perm()&0o077 != 0 {
			t.Fatalf("UpdateFileModTimePrivate widened %04o permissions to %04o", privMode, stPriv.Mode().Perm())
		}
		if (stPriv.Mode().Perm()&0o200 != 0) != (privMode&0o200 != 0) {
			t.Fatalf("UpdateFileModTimePrivate changed owner-write bit for %04o: got %04o", privMode, stPriv.Mode().Perm())
		}
	}
}

func TestPublishIfAbsentHardLinkFallbackAndCrossDeviceRejection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "fallback-loose-obj")
	wantMod := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)

	const racers = 10
	var wg sync.WaitGroup
	var createdCount atomic.Int32
	var existedCount atomic.Int32

	for i := range racers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tmp, err := CreateTemp(ctx, dir, "fb", TempOptions{ReadOnlyFinal: true, ModTime: wantMod})
			if err != nil {
				t.Errorf("CreateTemp(%d): %v", idx, err)
				return
			}
			defer func() { _ = tmp.Close() }()
			if _, err := tmp.Write([]byte("fallback-canonical-bytes")); err != nil {
				t.Errorf("Write(%d): %v", idx, err)
				return
			}
			existed, err := tmp.publishIfAbsentWithLinkFn(ctx, target, func(_, _ string) error {
				return errors.ErrUnsupported
			})
			if err != nil {
				t.Errorf("publishIfAbsentWithLinkFn(%d): %v", idx, err)
				return
			}
			if existed {
				existedCount.Add(1)
			} else {
				createdCount.Add(1)
			}
		}(i)
	}
	wg.Wait()

	if createdCount.Load() != 1 || existedCount.Load() != racers-1 {
		t.Fatalf("fallback created=%d existed=%d, want 1 and %d", createdCount.Load(), existedCount.Load(), racers-1)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "fallback-loose-obj" {
		t.Fatalf("unexpected directory entries after fallback race: %v", entries)
	}
	st, _, err := fsio.StatWithIdentity(target)
	if err != nil || st.Mode()&0o200 != 0 || !st.ModTime().Truncate(time.Second).Equal(wantMod) {
		t.Fatalf("published fallback file stat = (%v, %v), want read-only %v", st, err, wantMod)
	}
	_, got, err := fsio.ReadRegular(target)
	if err != nil || !bytes.Equal(got, []byte("fallback-canonical-bytes")) {
		t.Fatalf("published fallback bytes = (%q, %v)", got, err)
	}

	// Cross-device hardlink error must NOT swallow EXDEV via same-dir rename; it must fail and clean up staging.
	xdevTmp, err := CreateTemp(ctx, dir, "xdev", TempOptions{})
	if err != nil {
		t.Fatal(err)
	}
	xdevStagePath := xdevTmp.Path()
	_, _ = xdevTmp.Write([]byte("x"))
	existed, xdevErr := xdevTmp.publishIfAbsentWithLinkFn(ctx, filepath.Join(dir, "other"), func(oldp, newp string) error {
		return fsio.CrossDeviceError("link", oldp, newp)
	})
	if existed || !errors.Is(xdevErr, ErrStorageFailure) || !fsio.IsCrossDevice(xdevErr) {
		t.Fatalf("cross-device publishIfAbsentWithLinkFn = (%v, %v), want (false, ErrStorageFailure wrapping EXDEV)", existed, xdevErr)
	}
	if _, lErr := os.Lstat(xdevStagePath); !errors.Is(lErr, os.ErrNotExist) {
		t.Fatalf("xdev staging file left behind: %v", lErr)
	}

	// Concurrent replacement of targetPath immediately after LinkNoFollow must preserve the concurrent writer's file.
	concTmp, err := CreateTemp(ctx, dir, "conc", TempOptions{ReadOnlyFinal: true})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = concTmp.Write([]byte("writer1"))
	concTarget := filepath.Join(dir, "concurrent-target")
	existed, concErr := concTmp.publishIfAbsentWithLinkFn(ctx, concTarget, func(oldp, newp string) error {
		if err := fsio.LinkNoFollow(oldp, newp); err != nil {
			return err
		}
		return WriteAtomic(ctx, newp, []byte("writer2-replacement"), TempOptions{ReadOnlyFinal: true})
	})
	if existed || concErr != nil {
		t.Fatalf("concurrent target replacement during PublishIfAbsent = (%v, %v), want (false, nil)", existed, concErr)
	}
	if _, gotConc, rErr := fsio.ReadRegular(concTarget); rErr != nil || string(gotConc) != "writer2-replacement" {
		t.Fatalf("concurrent writer's file clobbered or unlinked: (%q, %v)", gotConc, rErr)
	}

	// Out-of-band source staging replacement during linkFn fails with lockfile.ErrBrokenFence without touching targetPath.
	fenceTmp, err := CreateTemp(ctx, dir, "fence", TempOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fenceStagePath := fenceTmp.Path()
	_, _ = fenceTmp.Write([]byte("mine"))
	bystanderTarget := filepath.Join(dir, "bystander-target")
	if err := os.WriteFile(bystanderTarget, []byte("bystander"), 0o600); err != nil {
		t.Fatal(err)
	}
	existed, fenceErr := fenceTmp.publishIfAbsentWithLinkFn(ctx, bystanderTarget, func(oldp, _ string) error {
		// Replace via sibling rename while oldp still exists so ext4 cannot reuse
		// the freed inode number after publishIfAbsent closed t.file.
		repl := oldp + ".repl"
		if err := os.WriteFile(repl, []byte("intruder-stage"), 0o600); err != nil {
			return err
		}
		return fsio.RenameReplace(repl, oldp)
	})
	if existed || !errors.Is(fenceErr, ErrStorageFailure) || !errors.Is(fenceErr, ErrBrokenFence) || errors.Is(fenceErr, fsio.ErrBrokenFence) {
		t.Fatalf("source fence mismatch = (%v, %v), want ErrBrokenFence without fsio.ErrBrokenFence", existed, fenceErr)
	}
	if _, gotBystander, rErr := fsio.ReadRegular(bystanderTarget); rErr != nil || string(gotBystander) != "bystander" {
		t.Fatalf("bystander target altered on source fence break: (%q, %v)", gotBystander, rErr)
	}
	if _, gotStage, rErr := fsio.ReadRegular(fenceStagePath); rErr != nil || string(gotStage) != "intruder-stage" {
		t.Fatalf("intruder staging file not preserved: (%q, %v)", gotStage, rErr)
	}

	// Post-link staging disappearance after targetPath already received t.identity succeeds cleanly.
	vanishTmp, err := CreateTemp(ctx, dir, "vanish", TempOptions{ReadOnlyFinal: true})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = vanishTmp.Write([]byte("linked-payload"))
	vanishTarget := filepath.Join(dir, "vanish-target")
	existed, vanishErr := vanishTmp.publishIfAbsentWithLinkFn(ctx, vanishTarget, func(oldp, newp string) error {
		if err := fsio.LinkNoFollow(oldp, newp); err != nil {
			return err
		}
		_, id, _ := fsio.LstatWithIdentity(oldp)
		return fsio.UnlinkOwnedOpenFile(oldp, nil, id)
	})
	if existed || vanishErr != nil {
		t.Fatalf("post-link staging unlink = (%v, %v), want (false, nil)", existed, vanishErr)
	}
	if _, gotVanish, rErr := fsio.ReadRegular(vanishTarget); rErr != nil || string(gotVanish) != "linked-payload" {
		t.Fatalf("vanishTarget payload = (%q, %v)", gotVanish, rErr)
	}

	// Post-fallback SyncDir failure reports OutcomeUnknownError while preserving published file.
	if os.Geteuid() > 0 {
		wxDir := filepath.Join(dir, "wx-fallback")
		if err := os.Mkdir(wxDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(wxDir, 0o300); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(wxDir, 0o700) }()

		fbSyncTmp, err := CreateTempPath(ctx, filepath.Join(dir, "fb-sync.new"), TempOptions{NoSyncDir: false})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fbSyncTmp.Write([]byte("published-before-sync-err"))
		fbDst := filepath.Join(wxDir, "fb-published")
		_, fbSyncErr := fbSyncTmp.publishIfAbsentWithLinkFn(ctx, fbDst, func(_, _ string) error {
			return errors.ErrUnsupported
		})
		var outUnk *OutcomeUnknownError
		if !errors.Is(fbSyncErr, ErrOutcomeUnknown) || !errors.As(fbSyncErr, &outUnk) || !outUnk.RenameCompleted {
			t.Fatalf("fallback PublishIfAbsent SyncDir failure = %v, want *OutcomeUnknownError(RenameCompleted=true)", fbSyncErr)
		}
		if _, gotPub, rErr := fsio.ReadRegular(fbDst); rErr != nil || string(gotPub) != "published-before-sync-err" {
			t.Fatalf("published file missing after SyncDir failure: (%q, %v)", gotPub, rErr)
		}
	}
}

func TestPublishIfAbsentOrKeepRetainsTempFileUntilCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "existing-obj")
	if err := os.WriteFile(target, []byte("original-payload"), 0o444); err != nil {
		t.Fatal(err)
	}
	tmp, err := CreateTemp(ctx, dir, "obj", TempOptions{BaseMode: 0o444, ReadOnlyFinal: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tmp.Cleanup() }()
	if _, err := tmp.Write([]byte("colliding-payload")); err != nil {
		t.Fatal(err)
	}
	tmpPath := tmp.Path()
	existed, pubErr := tmp.PublishIfAbsentOrKeep(ctx, target)
	if pubErr != nil || !existed {
		t.Fatalf("PublishIfAbsentOrKeep = (%v, %v), want (true, nil)", existed, pubErr)
	}
	if _, gotTarget, rErr := fsio.ReadRegular(target); rErr != nil || string(gotTarget) != "original-payload" {
		t.Fatalf("target overwritten on PublishIfAbsentOrKeep: (%q, %v)", gotTarget, rErr)
	}
	if _, gotTmp, rErr := fsio.ReadRegular(tmpPath); rErr != nil || string(gotTmp) != "colliding-payload" {
		t.Fatalf("temp file not retained on PublishIfAbsentOrKeep: (%q, %v)", gotTmp, rErr)
	}
	if err := tmp.Cleanup(); err != nil {
		t.Fatalf("tmp.Cleanup(): %v", err)
	}
	if _, err := os.Lstat(tmpPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp file removed after Cleanup, Lstat = %v", err)
	}
}
