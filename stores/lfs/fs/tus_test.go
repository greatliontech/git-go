package lfsfs_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/stores/lfs/fs"
	"github.com/greatliontech/stipulator/stipulate"
)

type interruptedReader struct {
	prefix []byte
	err    error
	sent   bool
}

func (r *interruptedReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		n := copy(p, r.prefix)
		if n < len(r.prefix) {
			r.prefix = r.prefix[n:]
			r.sent = false
		}
		return n, nil
	}
	return 0, r.err
}

func TestTusStoreResumeConflictAbortPruneAndConfinement(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-tus-head",
		"REQ-lfs-transfer-tus-patch",
		"REQ-lfs-transfer-tus-resume",
		"REQ-lfs-transfer-tus-guarantee",
	)
	ctx := context.Background()

	rootDir := filepath.Join(t.TempDir(), "lfs-tus")
	payloadStore, err := lfsfs.Open(ctx, rootDir, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = payloadStore.Close() }()

	tusStore, err := lfsfs.OpenTusStore(ctx, rootDir, lfsfs.DefaultTusOptions())
	if err != nil {
		t.Fatalf("OpenTusStore: %v", err)
	}
	defer func() { _ = tusStore.Close() }()

	repoA := lfs.NewRepositoryID("org/repo-a")
	repoB := lfs.NewRepositoryID("org/repo-b")
	alice := lfs.NewPrincipalID("uid:alice")
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	data := bytes.Repeat([]byte("tus-disk-chunk-"), 4096) // 61,440 bytes
	pair, err := lfs.HashBytes(data)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Initial offset is 0.
	off0, err := tusStore.CurrentOffset(ctx, repoA, pair)
	if err != nil || off0 != 0 {
		t.Fatalf("CurrentOffset(initial) = (%d, %v), want (0, nil)", off0, err)
	}

	// 2. Interrupted PATCH retains partial bytes on disk without publishing (`REQ-lfs-transfer-tus-guarantee`).
	boom := errors.New("network drop")
	off1, pub1, conflict1, err1 := tusStore.AppendAndMaybePublish(
		ctx,
		repoA,
		alice,
		pair,
		0,
		&interruptedReader{prefix: data[:20000], err: boom},
		lfs.DefaultIOBounds(),
		payloadStore,
		t0,
	)
	if !errors.Is(err1, boom) || conflict1 || pub1 != nil || off1 != 20000 {
		t.Fatalf("interrupted AppendAndMaybePublish = (off=%d, pub=%+v, conflict=%v, err=%v)", off1, pub1, conflict1, err1)
	}
	if has, _ := payloadStore.HasPayload(ctx, pair); has {
		t.Fatalf("partial tus upload must not be visible as published payload")
	}

	// Cross-repo isolation: repoB sees offset 0 for the same pair!
	if offB, bErr := tusStore.CurrentOffset(ctx, repoB, pair); bErr != nil || offB != 0 {
		t.Fatalf("CurrentOffset(repoB) = (%d, %v), want (0, nil)", offB, bErr)
	}

	// Wrong expectedOffset returns conflict=true with authoritative current offset!
	curConflict, pubC, conflictC, errC := tusStore.AppendAndMaybePublish(
		ctx,
		repoA,
		alice,
		pair,
		0,
		bytes.NewReader(data),
		lfs.DefaultIOBounds(),
		payloadStore,
		t0,
	)
	if errC != nil || !conflictC || pubC != nil || curConflict != 20000 {
		t.Fatalf("conflict AppendAndMaybePublish = (off=%d, pub=%+v, conflict=%v, err=%v)", curConflict, pubC, conflictC, errC)
	}

	// 3. Second clean chunk (still partial) advances offset to 45000.
	off2, pub2, conflict2, err2 := tusStore.AppendAndMaybePublish(
		ctx,
		repoA,
		alice,
		pair,
		20000,
		bytes.NewReader(data[20000:45000]),
		lfs.DefaultIOBounds(),
		payloadStore,
		t0.Add(time.Minute),
	)
	if err2 != nil || conflict2 || pub2 != nil || off2 != 45000 {
		t.Fatalf("second AppendAndMaybePublish = (off=%d, pub=%+v, conflict=%v, err=%v)", off2, pub2, conflict2, err2)
	}

	// StoredPayloads on the shared rootDir ignores `tus/` partial files!
	if stored, sErr := payloadStore.StoredPayloads(ctx); sErr != nil || len(stored) != 0 {
		t.Fatalf("StoredPayloads must ignore tus/ directory, got (%+v, %v)", stored, sErr)
	}

	// 4. Final suffix completes, verifies SHA-256, publishes to payloadStore, and cleans up partial tus files!
	off3, pub3, conflict3, err3 := tusStore.AppendAndMaybePublish(
		ctx,
		repoA,
		alice,
		pair,
		45000,
		bytes.NewReader(data[45000:]),
		lfs.DefaultIOBounds(),
		payloadStore,
		t0.Add(2*time.Minute),
	)
	if err3 != nil || conflict3 || pub3 == nil || off3 != pair.Size || pub3.Pair != pair {
		t.Fatalf("final AppendAndMaybePublish = (off=%d, pub=%+v, conflict=%v, err=%v)", off3, pub3, conflict3, err3)
	}
	if avail, aErr := payloadStore.HasAvailability(ctx, repoA, pair); aErr != nil || !avail {
		t.Fatalf("HasAvailability(repoA) after tus publish = (%v, %v), want (true, nil)", avail, aErr)
	}
	if offAfter, aErr := tusStore.CurrentOffset(ctx, repoA, pair); aErr != nil || offAfter != 0 {
		t.Fatalf("CurrentOffset after publish cleanup = (%d, %v), want (0, nil)", offAfter, aErr)
	}

	// 5. Abort and PruneExpired clean up abandoned partial uploads.
	abandoned1, _ := lfs.HashBytes([]byte("abandoned-payload-one"))
	abandoned2, _ := lfs.HashBytes([]byte("abandoned-payload-two"))
	if _, _, _, err := tusStore.AppendAndMaybePublish(ctx, repoA, alice, abandoned1, 0, bytes.NewReader([]byte("aban")), lfs.DefaultIOBounds(), payloadStore, t0); err != nil {
		t.Fatalf("stage abandoned1: %v", err)
	}
	if _, _, _, err := tusStore.AppendAndMaybePublish(ctx, repoA, alice, abandoned2, 0, bytes.NewReader([]byte("aban")), lfs.DefaultIOBounds(), payloadStore, t0.Add(10*time.Minute)); err != nil {
		t.Fatalf("stage abandoned2: %v", err)
	}
	if err := tusStore.Abort(ctx, repoA, abandoned1); err != nil {
		t.Fatalf("Abort(abandoned1): %v", err)
	}
	if off, _ := tusStore.CurrentOffset(ctx, repoA, abandoned1); off != 0 {
		t.Fatalf("CurrentOffset after Abort = %d, want 0", off)
	}

	// Prune with cutoff at t0+5m leaves abandoned2 (updated at t0+10m) intact; cutoff at t0+15m prunes it!
	if n, pErr := tusStore.PruneExpired(ctx, t0.Add(5*time.Minute)); pErr != nil || n != 0 {
		t.Fatalf("PruneExpired(before update) = (%d, %v), want (0, nil)", n, pErr)
	}
	if n, pErr := tusStore.PruneExpired(ctx, t0.Add(15*time.Minute)); pErr != nil || n != 1 {
		t.Fatalf("PruneExpired(after update) = (%d, %v), want (1, nil)", n, pErr)
	}
	if off, _ := tusStore.CurrentOffset(ctx, repoA, abandoned2); off != 0 {
		t.Fatalf("CurrentOffset after PruneExpired = %d, want 0", off)
	}

	// 6. Oversized PATCH (> declared pair.Size) discards partial state and returns ErrPayloadCorrupt.
	overPair, _ := lfs.HashBytes([]byte("0123456789"))
	if _, _, _, overErr := tusStore.AppendAndMaybePublish(ctx, repoA, alice, overPair, 0, bytes.NewReader([]byte("0123456789EXTRA")), lfs.DefaultIOBounds(), payloadStore, t0); !errors.Is(overErr, lfs.ErrPayloadCorrupt) {
		t.Fatalf("oversized PATCH = %v, want ErrPayloadCorrupt", overErr)
	}

	// 7. Symlinked `tus/` directory is refused by confined tree lock acquisition!
	symRoot := filepath.Join(t.TempDir(), "sym-tus")
	outside := filepath.Join(t.TempDir(), "outside-tus")
	if err := os.MkdirAll(symRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(symRoot, "tus")); err != nil {
		t.Fatal(err)
	}
	symTus, err := lfsfs.OpenTusStore(ctx, symRoot, lfsfs.DefaultTusOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = symTus.Close() }()
	if _, err := symTus.CurrentOffset(ctx, repoA, pair); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("CurrentOffset through symlinked tus/ = %v, want filetree.ErrOutsideRoot", err)
	}

	// 8. OpenTusTree works identically over in-memory filetree.MemTree!
	memTree := filetree.NewMem(filetree.MemOptions{})
	memPayloads, err := lfsfs.OpenTree(ctx, memTree, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	memTus, err := lfsfs.OpenTusTree(ctx, memTree, lfsfs.DefaultTusOptions())
	if err != nil {
		t.Fatal(err)
	}
	small := []byte("memtree-tus-payload")
	smallPair, _ := lfs.HashBytes(small)
	if _, _, _, err := memTus.AppendAndMaybePublish(ctx, repoA, alice, smallPair, 0, io.LimitReader(bytes.NewReader(small), 7), lfs.DefaultIOBounds(), memPayloads, t0); err != nil {
		t.Fatalf("memTus chunk 1: %v", err)
	}
	if _, pub, _, err := memTus.AppendAndMaybePublish(ctx, repoA, alice, smallPair, 7, bytes.NewReader(small[7:]), lfs.DefaultIOBounds(), memPayloads, t0); err != nil || pub == nil {
		t.Fatalf("memTus chunk 2: (pub=%+v, err=%v)", pub, err)
	}

	// 9. Stalled PATCH enforces bounds.IdleTimeout while retaining pre-stall bytes and releasing lock!
	stallPair, _ := lfs.HashBytes([]byte("stalled-tus-disk-payload-bytes"))
	prStall, pwStall := io.Pipe()
	defer func() {
		_ = pwStall.Close()
		_ = prStall.Close()
	}()
	var wgStall sync.WaitGroup
	defer wgStall.Wait()
	wgStall.Add(1)
	go func() {
		defer wgStall.Done()
		_, _ = pwStall.Write([]byte("stalled-prefix"))
	}()
	shortIdle := lfs.DefaultIOBounds()
	shortIdle.IdleTimeout = 25 * time.Millisecond
	stallOff, stallPub, stallConflict, stallErr := tusStore.AppendAndMaybePublish(ctx, repoA, alice, stallPair, 0, prStall, shortIdle, payloadStore, t0)
	if !errors.Is(stallErr, lfs.ErrLimitExceeded) || stallConflict || stallPub != nil || stallOff != int64(len("stalled-prefix")) {
		t.Fatalf("stalled tus AppendAndMaybePublish = (off=%d, pub=%+v, conflict=%v, err=%v)", stallOff, stallPub, stallConflict, stallErr)
	}
	if gotOff, oErr := tusStore.CurrentOffset(ctx, repoA, stallPair); oErr != nil || gotOff != int64(len("stalled-prefix")) {
		t.Fatalf("CurrentOffset after stalled PATCH = (%d, %v), want (%d, nil)", gotOff, oErr, len("stalled-prefix"))
	}

	// 10. Orphaned `.part` without `.json` companion is pruned by PruneExpired based on ModTime.
	repoPair, _ := lfs.HashBytes([]byte(repoA.String()))
	repoHex := repoPair.OID.Hex()
	orphanStem := fmt.Sprintf("%s-%d", stallPair.OID.Hex(), stallPair.Size)
	orphanDir := filepath.Join(rootDir, "tus", repoHex[:2], repoHex[2:4], repoHex)
	if err := os.Remove(filepath.Join(orphanDir, orphanStem+".json")); err != nil {
		t.Fatalf("remove .json to simulate orphan .part: %v", err)
	}
	oldMod := t0.Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(orphanDir, orphanStem+".part"), oldMod, oldMod); err != nil {
		t.Fatalf("chtimes orphan .part: %v", err)
	}
	if nPruned, oPruneErr := tusStore.PruneExpired(ctx, t0); oPruneErr != nil || nPruned != 1 {
		t.Fatalf("PruneExpired(orphan .part) = (%d, %v), want (1, nil)", nPruned, oPruneErr)
	}
	if gotOff, oErr := tusStore.CurrentOffset(ctx, repoA, stallPair); oErr != nil || gotOff != 0 {
		t.Fatalf("CurrentOffset after orphan .part prune = (%d, %v), want (0, nil)", gotOff, oErr)
	}
}

type panickingReader struct{}

func (panickingReader) SetReadDeadline(time.Time) error { return nil }

func (panickingReader) Read([]byte) (int, error) {
	panic("simulated caller reader panic")
}

func TestTusFinalChunkPublishRetentionPanicCleanupAndClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rootDir := filepath.Join(t.TempDir(), "lfs-root")
	repoA := lfs.NewRepositoryID("org/tus-retain")
	alice := lfs.NewPrincipalID("uid:alice")
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	pOpts := lfsfs.DefaultOptions()
	pOpts.LockTimeout = 0
	payloads, err := lfsfs.Open(ctx, rootDir, pOpts)
	if err != nil {
		t.Fatal(err)
	}
	tusStore, err := lfsfs.OpenTusStore(ctx, rootDir, lfsfs.DefaultTusOptions())
	if err != nil {
		_ = payloads.Close()
		t.Fatal(err)
	}

	// 1. Final-chunk publish failure under contended state.lock retains .part/.json at pair.Size and succeeds on 0-byte retry!
	data := []byte("resumable-final-chunk-payload-retained-across-lock-contention")
	pair, _ := lfs.HashBytes(data)
	off1, pub1, _, err := tusStore.AppendAndMaybePublish(ctx, repoA, alice, pair, 0, bytes.NewReader(data[:20]), lfs.DefaultIOBounds(), payloads, t0)
	if err != nil || pub1 != nil || off1 != 20 {
		t.Fatalf("chunk 1 = (%d, %+v, %v)", off1, pub1, err)
	}

	enteredLock := make(chan struct{})
	releaseLock := make(chan struct{})
	lockDone := make(chan error, 1)
	go func() {
		lockDone <- payloads.RunUnderCollectionLock(ctx, func(context.Context) error {
			close(enteredLock)
			<-releaseLock
			return nil
		})
	}()
	<-enteredLock

	_, pubContended, _, contendErr := tusStore.AppendAndMaybePublish(ctx, repoA, alice, pair, 20, bytes.NewReader(data[20:]), lfs.DefaultIOBounds(), payloads, t0)
	close(releaseLock)
	if lErr := <-lockDone; lErr != nil {
		t.Fatalf("RunUnderCollectionLock holder: %v", lErr)
	}
	if !errors.Is(contendErr, lockfile.ErrLockHeld) || !errors.Is(contendErr, filetree.ErrLockHeld) || pubContended != nil {
		t.Fatalf("contended final chunk = (%+v, %v), want lockfile.ErrLockHeld / filetree.ErrLockHeld", pubContended, contendErr)
	}
	if gotOff, oErr := tusStore.CurrentOffset(ctx, repoA, pair); oErr != nil || gotOff != pair.Size {
		t.Fatalf("CurrentOffset after contended final-chunk publish = (%d, %v), want (%d, nil)", gotOff, oErr, pair.Size)
	}
	offRetry, pubRetry, _, retryErr := tusStore.AppendAndMaybePublish(ctx, repoA, alice, pair, pair.Size, bytes.NewReader(nil), lfs.DefaultIOBounds(), payloads, t0)
	if retryErr != nil || pubRetry == nil || offRetry != pair.Size {
		t.Fatalf("0-byte retry publish = (%d, %+v, %v), want published at %d", offRetry, pubRetry, retryErr, pair.Size)
	}

	// 2. Panicking reader in AppendAndMaybePublish and PutPayload unwinds cleanly without deadlocking background pipe goroutines.
	panicData := []byte("panic-test-payload")
	panicPair, _ := lfs.HashBytes(panicData)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from panickingReader in AppendAndMaybePublish")
			}
		}()
		_, _, _, _ = tusStore.AppendAndMaybePublish(ctx, repoA, alice, panicPair, 0, panickingReader{}, lfs.DefaultIOBounds(), payloads, t0)
	}()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from panickingReader in PutPayload")
			}
		}()
		_, _ = payloads.UploadAvailablePayload(ctx, repoA, alice, panickingReader{}, panicPair, lfs.DefaultIOBounds(), t0)
	}()

	// 3. Close() returns fs.ErrClosed (not ErrInvalidOptions) and releases all directory handles for os.RemoveAll!
	if err := tusStore.Close(); err != nil {
		t.Fatalf("tusStore.Close(): %v", err)
	}
	if err := payloads.Close(); err != nil {
		t.Fatalf("payloads.Close(): %v", err)
	}
	if _, err := tusStore.CurrentOffset(ctx, repoA, pair); !errors.Is(err, os.ErrClosed) || errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("closed tusStore.CurrentOffset = %v, want os.ErrClosed and not ErrInvalidOptions", err)
	}
	if _, err := payloads.HasAvailability(ctx, repoA, pair); !errors.Is(err, os.ErrClosed) || errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("closed payloads.HasAvailability = %v, want os.ErrClosed and not ErrInvalidOptions", err)
	}
	if err := os.RemoveAll(rootDir); err != nil {
		t.Fatalf("os.RemoveAll(rootDir) after Close(): %v", err)
	}
}
