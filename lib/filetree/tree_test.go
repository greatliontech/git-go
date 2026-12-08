package filetree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
)

func TestPutSymlinkReplaceAtomicAndCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, fac := range bothTreeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			t.Parallel()
			tr := fac.open(t)

			if err := tr.PutSymlink(ctx, "link1", "target-a", false); err != nil {
				t.Fatalf("PutSymlink initial: %v", err)
			}
			if err := tr.PutSymlink(ctx, "link1", "target-b", false); !errors.Is(err, ErrEntryExists) {
				t.Fatalf("PutSymlink(replace=false) on existing = %v, want ErrEntryExists", err)
			}
			if err := tr.PutSymlink(ctx, "link1", "target-b", true); err != nil {
				t.Fatalf("PutSymlink(replace=true) on symlink: %v", err)
			}
			if got, err := tr.Readlink(ctx, "link1"); err != nil || got != "target-b" {
				t.Fatalf("Readlink after replace = (%q, %v), want target-b", got, err)
			}

			if err := tr.AddFile(ctx, "ro_file", []byte("x"), WriteOptions{ReadOnly: true}); err != nil {
				t.Fatalf("AddFile ro_file: %v", err)
			}
			if err := tr.PutSymlink(ctx, "ro_file", "target-c", true); err != nil {
				t.Fatalf("PutSymlink(replace=true) over read-only file: %v", err)
			}
			if got, err := tr.Readlink(ctx, "ro_file"); err != nil || got != "target-c" {
				t.Fatalf("Readlink ro_file after replace = (%q, %v), want target-c", got, err)
			}

			if err := tr.MkdirAll(ctx, "occupied_dir"); err != nil {
				t.Fatalf("MkdirAll occupied_dir: %v", err)
			}
			if err := tr.PutSymlink(ctx, "occupied_dir", "target-d", true); !errors.Is(err, ErrEntryExists) {
				t.Fatalf("PutSymlink(replace=true) over directory = %v, want ErrEntryExists", err)
			}

			cctx, cancel := context.WithCancel(ctx)
			cancel()
			if err := tr.PutSymlink(cctx, "link1", "target-cancelled", true); !errors.Is(err, context.Canceled) {
				t.Fatalf("PutSymlink(replace=true) cancelled = %v, want context.Canceled", err)
			}
			if got, err := tr.Readlink(ctx, "link1"); err != nil || got != "target-b" {
				t.Fatalf("Readlink after cancelled replace = (%q, %v), want target-b", got, err)
			}

			// Symlink Lstat and ReadDir Size must match target byte length identically across MemTree and OSTree.
			symCases := map[string]string{
				"link1":       "target-b",
				"link_up":     "../outside",
				"link_abs":    "/abs/target",
				"link_nested": "a/f1",
			}
			for name, target := range symCases {
				if name == "link1" {
					continue
				}
				if err := tr.PutSymlink(ctx, name, target, false); err != nil {
					t.Fatalf("PutSymlink(%q -> %q): %v", name, target, err)
				}
			}
			for name, target := range symCases {
				info, lErr := tr.Lstat(ctx, name)
				if lErr != nil {
					t.Fatalf("Lstat(%q): %v", name, lErr)
				}
				if info.Kind != KindSymlink || info.Size != uint64(len(target)) {
					t.Fatalf("Lstat(%q) = (Kind=%v Size=%d), want (KindSymlink, %d)", name, info.Kind, info.Size, len(target))
				}
			}

			entries, err := tr.ReadDir(ctx, "")
			if err != nil {
				t.Fatalf("ReadDir root: %v", err)
			}
			seenSyms := make(map[string]uint64, len(symCases))
			for _, e := range entries {
				if bytes.HasPrefix([]byte(e.Name), []byte(".tmp_")) {
					t.Fatalf("leaked temporary staging entry %q", e.Name)
				}
				if _, ok := symCases[e.Name]; ok {
					seenSyms[e.Name] = e.Size
				}
			}
			for name, target := range symCases {
				if got, ok := seenSyms[name]; !ok || got != uint64(len(target)) {
					t.Fatalf("ReadDir symlink %q = (present=%v Size=%d), want (true, %d)", name, ok, got, len(target))
				}
			}
		})
	}
}

func TestWritableEntryAddConformance(t *testing.T) {
	t.Parallel()

	for _, fac := range bothTreeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			tr := fac.open(t)

			err := tr.AddFile(ctx, "missing/obj", []byte("x"), WriteOptions{})
			if !errors.Is(err, ErrNoEntry) {
				t.Fatalf("missing parent: err=%v", err)
			}
			if err := tr.AddFile(ctx, "plainfile", []byte("base"), WriteOptions{}); err != nil {
				t.Fatalf("AddFile plainfile: %v", err)
			}
			err = tr.AddFile(ctx, "plainfile/child", []byte("x"), WriteOptions{})
			if !errors.Is(err, ErrNoEntry) {
				t.Fatalf("regular-file parent: err=%v", err)
			}
			if err := tr.MkdirAll(ctx, "dircoll"); err != nil {
				t.Fatalf("MkdirAll dircoll: %v", err)
			}
			err = tr.AddFile(ctx, "dircoll", []byte("x"), WriteOptions{})
			if !errors.Is(err, ErrEntryExists) {
				t.Fatalf("directory collision: err=%v", err)
			}

			if err := tr.MkdirAll(ctx, "00"); err != nil {
				t.Fatalf("MkdirAll 00: %v", err)
			}
			wantMod := time.Date(2025, 11, 15, 8, 30, 0, 0, time.UTC)
			const racers = 16
			startGate := make(chan struct{})
			var wg sync.WaitGroup
			var wins atomic.Int32
			var existsCount atomic.Int32
			winPayload := make(chan []byte, racers)

			stopReader := make(chan struct{})
			readerDone := make(chan error, 1)
			go func() {
				defer close(readerDone)
				for {
					select {
					case <-stopReader:
						return
					default:
					}
					info, stErr := tr.Lstat(ctx, "00/raced")
					if stErr != nil {
						if errors.Is(stErr, ErrNoEntry) {
							continue
						}
						readerDone <- fmt.Errorf("unexpected Lstat err: %w", stErr)
						return
					}
					wantExec := fac.name == "mem" || runtime.GOOS != "windows"
					if (wantExec && !info.Executable) || !info.ReadOnly || !info.ModTime.Equal(wantMod) {
						readerDone <- fmt.Errorf("incomplete initial properties visible: %+v", info)
						return
					}
					b, rErr := tr.ReadFile(ctx, "00/raced")
					if rErr != nil {
						readerDone <- fmt.Errorf("unexpected ReadFile err: %w", rErr)
						return
					}
					if len(b) != 4096 {
						readerDone <- fmt.Errorf("partial file content length %d, want 4096", len(b))
						return
					}
				}
			}()

			for i := range racers {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					payload := bytes.Repeat([]byte{byte('A' + id)}, 4096)
					<-startGate
					aErr := tr.AddFile(ctx, "00/raced", payload, WriteOptions{
						Executable: true,
						ReadOnly:   true,
						ModTime:    wantMod,
					})
					if aErr == nil {
						wins.Add(1)
						winPayload <- payload
						return
					}
					if errors.Is(aErr, ErrEntryExists) {
						existsCount.Add(1)
						return
					}
					t.Errorf("unexpected racer error: %v", aErr)
				}(i)
			}
			close(startGate)
			wg.Wait()
			close(stopReader)
			if rErr := <-readerDone; rErr != nil {
				t.Fatal(rErr)
			}
			if wins.Load() != 1 || existsCount.Load() != racers-1 {
				t.Fatalf("wins=%d exists=%d, want 1 and %d", wins.Load(), existsCount.Load(), racers-1)
			}
			expectedWinner := <-winPayload
			gotFinal, err := tr.ReadFile(ctx, "00/raced")
			if err != nil || !bytes.Equal(gotFinal, expectedWinner) {
				t.Fatalf("final content mismatch (err=%v)", err)
			}
		})
	}
}

func TestReadOnlyTimestampsHardlinksAndReadDirParity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, fac := range bothTreeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			t.Parallel()
			tr := fac.open(t)

			initMod := time.Date(2024, 3, 4, 5, 6, 7, 100_000_000, time.UTC)
			if err := tr.AddFile(ctx, "ro.pack", []byte("PACK"), WriteOptions{ReadOnly: true, ModTime: initMod}); err != nil {
				t.Fatalf("AddFile ro.pack: %v", err)
			}
			info, err := tr.Lstat(ctx, "ro.pack")
			if err != nil || !info.ReadOnly || info.Executable || !info.HasModTime || !info.ModTime.Equal(initMod) {
				t.Fatalf("Lstat ro.pack = (%+v, %v), want ModTime %v", info, err, initMod)
			}
			wantMod := time.Date(2025, 7, 8, 9, 10, 11, 123_000_000, time.UTC)
			gotMod, err := tr.SetModTime(ctx, "ro.pack", wantMod)
			if err != nil || !gotMod.Equal(wantMod) {
				t.Fatalf("SetModTime on 0444 file = (%v, %v), want %v", gotMod, err, wantMod)
			}

			// Far-future timestamp beyond int64 UnixNano range (year 2300) must not overflow.
			farFuture := time.Date(2300, 1, 2, 3, 4, 5, 0, time.UTC)
			gotFar, err := tr.SetModTime(ctx, "ro.pack", farFuture)
			if err != nil || !gotFar.Truncate(time.Second).Equal(farFuture) {
				t.Fatalf("SetModTime(year 2300) = (%v, %v), want %v", gotFar, err, farFuture)
			}

			if err := tr.PublishFile(ctx, "ro.pack", []byte("PACK2"), WriteOptions{ReadOnly: false}); err != nil {
				t.Fatalf("PublishFile over read-only entry: %v", err)
			}
			if err := tr.AddFile(ctx, "second.idx", []byte("IDX"), WriteOptions{}); err != nil {
				t.Fatal(err)
			}

			firstRoot, err := tr.ReadDir(ctx, "")
			if err != nil || len(firstRoot) != 2 {
				t.Fatalf("first ReadDir(\"\") = %+v (%v), want 2 entries", firstRoot, err)
			}
			secondRoot, err := tr.ReadDir(ctx, "")
			if err != nil || len(secondRoot) != 2 {
				t.Fatalf("second ReadDir(\"\") = %+v (%v), want 2 entries", secondRoot, err)
			}

			if err := tr.MkdirAll(ctx, "dir/nested"); err != nil {
				t.Fatal(err)
			}
			if err := tr.Remove(ctx, "dir"); !errors.Is(err, ErrEntryExists) {
				t.Fatalf("Remove non-empty dir = %v, want ErrEntryExists", err)
			}
			if err := tr.Remove(ctx, "dir/nested"); err != nil {
				t.Fatalf("Remove empty dir: %v", err)
			}
			if err := tr.Remove(ctx, "dir"); err != nil {
				t.Fatalf("Remove parent dir: %v", err)
			}
		})
	}

	rootDir := t.TempDir()
	osTr, err := OpenOS(rootDir, OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer osTr.Close()

	if err := osTr.AddFile(ctx, "f1.txt", []byte("v1"), WriteOptions{ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(rootDir, "f1.txt"), filepath.Join(rootDir, "f1_hard.txt")); err != nil {
		t.Fatal(err)
	}
	i1, err := osTr.Lstat(ctx, "f1.txt")
	if err != nil {
		t.Fatal(err)
	}
	i2, err := osTr.Lstat(ctx, "f1_hard.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !i1.IsHardlinked() || !SameFile(i1, i2) || !i1.HasChangeTime || (runtime.GOOS != "windows" && !i1.HasOwner) || i1.ChangeTime.IsZero() {
		t.Fatalf("expected hardlink identity and ctime/owner metadata: i1=%+v i2=%+v", i1, i2)
	}
}

func TestWriteStreamAndPublishStreamSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Deterministic zero-Now MemTree default (Unix epoch).
	epochMem := NewMem(MemOptions{})
	if err := epochMem.AddFile(ctx, "epoch.txt", []byte("e"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	epInfo, err := epochMem.Lstat(ctx, "epoch.txt")
	if err != nil || !epInfo.ModTime.Equal(time.Unix(0, 0).UTC()) {
		t.Fatalf("default MemOptions ModTime = %v (%v), want 1970-01-01T00:00:00Z", epInfo.ModTime, err)
	}

	for _, fac := range bothTreeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			t.Parallel()
			tr := fac.open(t)

			payload := bytes.Repeat([]byte("stream-chunk-0123456789"), 200)
			if err := tr.WriteStream(ctx, "nested/streamed.bin", iotest.OneByteReader(bytes.NewReader(payload)), WriteOptions{
				CreateParents: true,
				ReadOnly:      true,
			}); err != nil {
				t.Fatalf("WriteStream: %v", err)
			}
			got, err := tr.ReadFile(ctx, "nested/streamed.bin")
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("ReadFile after WriteStream len=%d err=%v, want len=%d", len(got), err, len(payload))
			}

			// Re-entrant read of tr from inside PublishStream's io.Reader must not deadlock on MemTree or OSTree.
			if err := tr.PublishStream(ctx, "nested/copied.bin", &reentrantTreeReader{
				tr:   tr,
				path: "nested/streamed.bin",
			}, WriteOptions{}); err != nil {
				t.Fatalf("re-entrant PublishStream: %v", err)
			}
			gotCopy, err := tr.ReadFile(ctx, "nested/copied.bin")
			if err != nil || !bytes.Equal(gotCopy, payload) {
				t.Fatalf("copied content mismatch (err=%v)", err)
			}

			// Mid-stream reader failure leaves existing target untouched and leaves no .tmp_ files.
			customErr := errors.New("synthetic stream failure")
			wErr := tr.WriteStream(ctx, "nested/never.bin", &failingAfterReader{
				prefix: []byte("partial"),
				err:    customErr,
			}, WriteOptions{})
			if !errors.Is(wErr, ErrStorageFailure) || !errors.Is(wErr, customErr) {
				t.Fatalf("failing WriteStream = %v, want ErrStorageFailure wrapping customErr", wErr)
			}
			if _, err := tr.Lstat(ctx, "nested/never.bin"); !errors.Is(err, ErrNoEntry) {
				t.Fatalf("partial file created on failing WriteStream: %v", err)
			}

			pErr := tr.PublishStream(ctx, "nested/copied.bin", &failingAfterReader{
				prefix: []byte("corrupt-prefix"),
				err:    customErr,
			}, WriteOptions{})
			if !errors.Is(pErr, ErrStorageFailure) || !errors.Is(pErr, customErr) {
				t.Fatalf("failing PublishStream = %v, want ErrStorageFailure wrapping customErr", pErr)
			}
			stillIntact, err := tr.ReadFile(ctx, "nested/copied.bin")
			if err != nil || !bytes.Equal(stillIntact, payload) {
				t.Fatalf("PublishStream failure altered existing target (err=%v)", err)
			}

			// Mid-stream cancellation before commit cleans up staging file and leaves target untouched.
			cctx, cancel := context.WithCancel(ctx)
			cErr := tr.PublishStream(cctx, "nested/copied.bin", &cancellingOnEOFReader{
				data:   []byte("aborted-replacement"),
				cancel: cancel,
			}, WriteOptions{})
			if !errors.Is(cErr, context.Canceled) {
				t.Fatalf("cancelled PublishStream = %v, want context.Canceled", cErr)
			}
			afterCancel, err := tr.ReadFile(ctx, "nested/copied.bin")
			if err != nil || !bytes.Equal(afterCancel, payload) {
				t.Fatalf("cancelled PublishStream altered target (err=%v)", err)
			}

			entries, err := tr.ReadDir(ctx, "nested")
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name, ".tmp_") {
					t.Fatalf("leaked staging file %q in nested/", e.Name)
				}
			}
		})
	}
}

func TestOpenerFuncAndNarrowReaderInterfaces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	opener := OpenerFunc(func(_ context.Context, path string) (io.ReadCloser, error) {
		if path == "hello.txt" {
			return io.NopCloser(strings.NewReader("world")), nil
		}
		return nil, &NoEntryError{Path: path, Reason: "missing"}
	})

	rc, err := opener.Open(ctx, "hello.txt")
	if err != nil {
		t.Fatalf("OpenerFunc.Open: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil || string(got) != "world" {
		t.Fatalf("OpenerFunc read = (%q, %v), want world", got, err)
	}
	if _, err := opener.Open(ctx, "missing.txt"); !errors.Is(err, ErrNoEntry) {
		t.Fatalf("OpenerFunc missing = %v, want ErrNoEntry", err)
	}
	if got := EntryKind(99).String(); got != "unknown" {
		t.Fatalf("EntryKind(99).String() = %q, want unknown", got)
	}
}

func TestRenamerAcrossOSAndMemTrees(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, impl := range []struct {
		name string
		open func(t *testing.T) Tree
	}{
		{"mem", func(_ *testing.T) Tree { return NewMem(MemOptions{}) }},
		{"os", func(t *testing.T) Tree {
			tr, err := OpenOS(t.TempDir(), OSOptions{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tr.Close() })
			return tr
		}},
	} {
		t.Run(impl.name, func(t *testing.T) {
			t.Parallel()
			tr := impl.open(t)
			ren := tr.(Renamer)

			if err := tr.AddFile(ctx, "a/one.txt", []byte("one"), WriteOptions{CreateParents: true}); err != nil {
				t.Fatal(err)
			}
			if err := tr.AddFile(ctx, "b/two.txt", []byte("two"), WriteOptions{CreateParents: true}); err != nil {
				t.Fatal(err)
			}

			// Refuse overwrite without replace; allow with replace.
			if err := ren.Rename(ctx, "a/one.txt", "b/two.txt", false); !errors.Is(err, ErrEntryExists) {
				t.Fatalf("Rename without replace = %v, want ErrEntryExists", err)
			}
			if err := ren.Rename(ctx, "a/one.txt", "b/two.txt", true); err != nil {
				t.Fatalf("Rename with replace: %v", err)
			}
			got, err := tr.ReadFile(ctx, "b/two.txt")
			if err != nil || string(got) != "one" {
				t.Fatalf("ReadFile(b/two.txt) = (%q, %v)", got, err)
			}

			// Directory rename + refusal of moving directory into itself.
			if err := ren.Rename(ctx, "b", "b/sub", true); !errors.Is(err, ErrEntryExists) {
				t.Fatalf("Rename dir into self = %v, want ErrEntryExists", err)
			}
			if err := ren.Rename(ctx, "b", "moved", false); err != nil {
				t.Fatalf("Rename dir: %v", err)
			}
			got2, err := tr.ReadFile(ctx, "moved/two.txt")
			if err != nil || string(got2) != "one" {
				t.Fatalf("ReadFile(moved/two.txt) = (%q, %v)", got2, err)
			}
		})
	}
}

func TestLockFileAcrossOSAndMemTrees(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, impl := range []struct {
		name string
		open func(t *testing.T) Tree
	}{
		{"mem", func(_ *testing.T) Tree { return NewMem(MemOptions{}) }},
		{"os", func(t *testing.T) Tree {
			tr, err := OpenOS(t.TempDir(), OSOptions{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tr.Close() })
			return tr
		}},
	} {
		t.Run(impl.name, func(t *testing.T) {
			t.Parallel()
			tr := impl.open(t)

			// 1. Upfront precedence: invalid path and negative WaitBound fail ahead of canceled ctx.
			canceledCtx, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := tr.LockFile(canceledCtx, "../escape", LockOptions{}); !errors.Is(err, ErrOutsideRoot) {
				t.Fatalf("LockFile(../escape) on canceledCtx = %v, want ErrOutsideRoot", err)
			}
			if _, err := tr.LockFile(canceledCtx, "refs/heads/main", LockOptions{WaitBound: -time.Millisecond}); !errors.Is(err, ErrStorageFailure) {
				t.Fatalf("LockFile(WaitBound < 0) on canceledCtx = %v, want ErrStorageFailure", err)
			}
			if _, err := tr.LockFile(canceledCtx, "refs/heads/main", LockOptions{}); !errors.Is(err, context.Canceled) {
				t.Fatalf("LockFile(valid) on canceledCtx = %v, want context.Canceled", err)
			}

			// 2. Exclusive contention, write, Rollback, and Commit atomicity.
			lk1, err := tr.LockFile(ctx, "refs/heads/main", LockOptions{
				WriteOptions: WriteOptions{CreateParents: true},
			})
			if err != nil || lk1.LockPath() != "refs/heads/main.lock" {
				t.Fatalf("LockFile(lk1) = (%v, %v)", lk1, err)
			}
			if _, err := tr.LockFile(ctx, "refs/heads/main", LockOptions{}); !errors.Is(err, ErrLockHeld) {
				t.Fatalf("contended LockFile(WaitBound=0) = %v, want ErrLockHeld", err)
			}
			if _, err := lk1.Write([]byte("aborted\n")); err != nil {
				t.Fatalf("lk1.Write: %v", err)
			}
			if err := lk1.Rollback(); err != nil {
				t.Fatalf("lk1.Rollback: %v", err)
			}
			// Idempotent Rollback must NOT remove a subsequent lock holder's .lock!
			lk2, err := tr.LockFile(ctx, "refs/heads/main", LockOptions{})
			if err != nil {
				t.Fatalf("LockFile(lk2 after Rollback): %v", err)
			}
			if err := lk1.Rollback(); err != nil {
				t.Fatalf("idempotent lk1.Rollback: %v", err)
			}
			if _, err := tr.Lstat(ctx, "refs/heads/main.lock"); err != nil {
				t.Fatalf("lk1.Rollback removed lk2's active .lock: %v", err)
			}
			if _, err := lk2.Write([]byte("committed-ref\n")); err != nil {
				t.Fatal(err)
			}
			if err := lk2.Sync(); err != nil {
				t.Fatal(err)
			}
			if err := lk2.Commit(); err != nil {
				t.Fatalf("lk2.Commit: %v", err)
			}
			if err := lk2.Rollback(); err != nil {
				t.Fatalf("post-Commit Rollback: %v", err)
			}
			got, err := tr.ReadFile(ctx, "refs/heads/main")
			if err != nil || string(got) != "committed-ref\n" {
				t.Fatalf("ReadFile(refs/heads/main) = (%q, %v)", got, err)
			}
			if _, err := tr.Lstat(ctx, "refs/heads/main.lock"); !errors.Is(err, ErrNoEntry) {
				t.Fatalf("expected .lock removed after Commit, got %v", err)
			}

			// 3. Bounded wait succeeds when current holder releases within WaitBound.
			lkHold, err := tr.LockFile(ctx, "packed-refs", LockOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(10 * time.Millisecond)
				_ = lkHold.Rollback()
			}()
			lkWait, err := tr.LockFile(ctx, "packed-refs", LockOptions{WaitBound: 500 * time.Millisecond})
			wg.Wait()
			if err != nil {
				t.Fatalf("LockFile(WaitBound=500ms) = %v, want acquired after holder rollback", err)
			}
			_ = lkWait.Rollback()

			// 4. Symlink at <path>.lock is refused with ErrOutsideRoot!
			if err := tr.PutSymlink(ctx, "symtarget.lock", "refs/heads/main", false); err != nil {
				t.Fatal(err)
			}
			if _, err := tr.LockFile(ctx, "symtarget", LockOptions{}); !errors.Is(err, ErrOutsideRoot) {
				t.Fatalf("LockFile with symlink .lock = %v, want ErrOutsideRoot", err)
			}

			// 5. Broken fence on Commit reports ErrStorageFailure without leaking fsio.ErrBrokenFence.
			lkFence, err := tr.LockFile(ctx, "fenced", LockOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := tr.Remove(ctx, "fenced.lock"); err != nil {
				t.Fatal(err)
			}
			cErr := lkFence.Commit()
			if !errors.Is(cErr, ErrStorageFailure) || errors.Is(cErr, fsio.ErrBrokenFence) {
				t.Fatalf("broken-fence Commit = %v, want ErrStorageFailure without fsio.ErrBrokenFence", cErr)
			}

			// 6. CreateParents retry re-creates an unlinked parent directory during WaitBound.
			lkPruned, err := tr.LockFile(ctx, "refs/heads/topic/sub", LockOptions{
				WriteOptions: WriteOptions{CreateParents: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			var wgPrune sync.WaitGroup
			wgPrune.Add(1)
			go func() {
				defer wgPrune.Done()
				time.Sleep(10 * time.Millisecond)
				_ = lkPruned.Rollback()
				_ = tr.Remove(ctx, "refs/heads/topic")
			}()
			lkRecovered, err := tr.LockFile(ctx, "refs/heads/topic/sub", LockOptions{
				WriteOptions: WriteOptions{CreateParents: true},
				WaitBound:    500 * time.Millisecond,
			})
			wgPrune.Wait()
			if err != nil {
				t.Fatalf("LockFile after parent directory prune = %v, want acquired", err)
			}
			_ = lkRecovered.Rollback()
		})
	}
}

type testWrappedTree struct {
	Tree
	intercepted []any
}

func (w *testWrappedTree) UnwrapTree() any { return w.Tree }
func (w *testWrappedTree) InterceptedTreeCapabilities() []any {
	return w.intercepted
}

type testSelfCycleUnwrapper struct {
	payload []byte
}

func (s testSelfCycleUnwrapper) UnwrapTree() any { return s }

func TestTreeUnwrapAsDecoratorsInterceptorsAndCycleGuard(t *testing.T) {
	t.Parallel()
	osRoot := t.TempDir()
	osTr, err := OpenOS(osRoot, OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = osTr.Close() })

	customRoot := &customHostRooter{root: "/virtual/root"}
	outer := &testWrappedTree{
		Tree: &testWrappedTree{Tree: osTr},
	}
	if r, ok := UnwrapAs[HostRooter](outer); !ok || r.RootPath() != osTr.RootPath() {
		t.Fatalf("UnwrapAs[HostRooter](outer) = (%v, %v), want %q", r, ok, osTr.RootPath())
	}
	linker, ok := UnwrapAs[ExternalFileLinker](outer)
	if !ok || linker == nil {
		t.Fatalf("UnwrapAs[ExternalFileLinker](outer) = (%v, %v), want true", linker, ok)
	}

	// Exercise ExternalFileLinker parameter order (createParents=true, replace=false):
	// missing parent directories are created, and a second call with replace=false fails with ErrEntryExists without overwriting!
	ctx := context.Background()
	extDir := t.TempDir()
	src1 := filepath.Join(extDir, "src1.bin")
	src2 := filepath.Join(extDir, "src2.bin")
	if err := os.WriteFile(src1, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src2, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	linked1, lErr := linker.LinkExternalRegularFile(ctx, src1, "nested/sub/linked.bin", true /*createParents*/, false /*replace*/, nil)
	if lErr != nil || !linked1 {
		t.Fatalf("ExternalFileLinker(createParents=true, replace=false) = (%v, %v), want (true, nil)", linked1, lErr)
	}
	if _, dupErr := linker.LinkExternalRegularFile(ctx, src2, "nested/sub/linked.bin", true /*createParents*/, false /*replace*/, nil); !errors.Is(dupErr, ErrEntryExists) {
		t.Fatalf("ExternalFileLinker(existing target with replace=false) = %v, want ErrEntryExists", dupErr)
	}
	gotLinked, rErr := outer.ReadFile(ctx, "nested/sub/linked.bin")
	if rErr != nil || !bytes.Equal(gotLinked, []byte("first")) {
		t.Fatalf("existing file overwritten despite replace=false: %q (%v)", gotLinked, rErr)
	}

	// ResolveHostRegularFile succeeds on non-remapping outer decorator, and returns false on path-remapping decorator!
	resolvedHost, hostOK, hErr := ResolveHostRegularFile(ctx, outer, "nested/sub/linked.bin")
	if hErr != nil || !hostOK || resolvedHost != filepath.Join(osRoot, "nested", "sub", "linked.bin") {
		t.Fatalf("ResolveHostRegularFile(outer) = (%q, %v, %v)", resolvedHost, hostOK, hErr)
	}
	remapped := &testPathPrefixTree{Tree: osTr, prefix: "nested/sub/"}
	if err := os.WriteFile(filepath.Join(osRoot, "linked.bin"), []byte("DECOY"), 0o600); err != nil {
		t.Fatal(err)
	}
	if decoyPath, decoyOK, dErr := ResolveHostRegularFile(ctx, remapped, "linked.bin"); dErr != nil || decoyOK || decoyPath != "" {
		t.Fatalf("ResolveHostRegularFile(path-remapping decorator) = (%q, %v, %v), want (\"\", false, nil)", decoyPath, decoyOK, dErr)
	}
	if rootOut, rootOK, rErr := ResolveHostRoot(ctx, outer); rErr != nil || !rootOK || rootOut != osRoot {
		t.Fatalf("ResolveHostRoot(outer) = (%q, %v, %v), want (%q, true, nil)", rootOut, rootOK, rErr, osRoot)
	}
	if rootRemap, rootRemapOK, rErr := ResolveHostRoot(ctx, remapped); rErr != nil || rootRemapOK || rootRemap != "" {
		t.Fatalf("ResolveHostRoot(path-remapping decorator) = (%q, %v, %v), want (\"\", false, nil)", rootRemap, rootRemapOK, rErr)
	}
	relRootTree := &testWrappedTree{Tree: osTr, intercepted: []any{&customHostRooter{root: "relative/root"}}}
	if rPath, rOK, rErr := ResolveHostRoot(ctx, relRootTree); rErr != nil || rOK || rPath != "" {
		t.Fatalf("ResolveHostRoot(relative HostRooter) = (%q, %v, %v), want (\"\", false, nil)", rPath, rOK, rErr)
	}
	if _, _, escErr := ResolveHostRegularFile(ctx, outer, "../escape.bin"); !errors.Is(escErr, ErrOutsideRoot) {
		t.Fatalf("ResolveHostRegularFile(../escape.bin) = %v, want ErrOutsideRoot", escErr)
	}

	intercepted := &testWrappedTree{
		Tree:        osTr,
		intercepted: []any{nil, customRoot},
	}
	if r, ok := UnwrapAs[HostRooter](intercepted); !ok || r.RootPath() != "/virtual/root" {
		t.Fatalf("UnwrapAs[HostRooter](intercepted) = (%v, %v), want /virtual/root", r, ok)
	}

	if _, ok := UnwrapAs[HostRooter](nil); ok {
		t.Fatalf("UnwrapAs(nil) = true, want false")
	}
	if _, ok := UnwrapAs[HostRooter](NewMem(MemOptions{})); ok {
		t.Fatalf("UnwrapAs[HostRooter](MemTree) = true, want false")
	}
	// Uncomparable dynamic value in self-referential TreeUnwrapper must terminate safely without panicking!
	if _, ok := UnwrapAs[HostRooter](testSelfCycleUnwrapper{payload: []byte{1}}); ok {
		t.Fatalf("UnwrapAs(uncomparable cycle) = true, want false")
	}
}

type customHostRooter struct {
	root string
}

func (c *customHostRooter) RootPath() string { return c.root }

type testPathPrefixTree struct {
	Tree
	prefix string
}

func (p *testPathPrefixTree) UnwrapTree() any { return p.Tree }
func (p *testPathPrefixTree) Lstat(ctx context.Context, path string) (EntryInfo, error) {
	if path == "" {
		return p.Tree.Lstat(ctx, strings.TrimSuffix(p.prefix, "/"))
	}
	return p.Tree.Lstat(ctx, p.prefix+path)
}

type zeroSizeTreeA struct{ Tree }
type zeroSizeTreeB struct{ Tree }
type emptyPtrTreeA struct{}
type emptyPtrTreeB struct{}

func (*emptyPtrTreeA) Open(context.Context, string) (io.ReadCloser, error)  { return nil, nil }
func (*emptyPtrTreeA) Lstat(context.Context, string) (EntryInfo, error)     { return EntryInfo{}, nil }
func (*emptyPtrTreeA) ReadFile(context.Context, string) ([]byte, error)     { return nil, nil }
func (*emptyPtrTreeA) Readlink(context.Context, string) (string, error)     { return "", nil }
func (*emptyPtrTreeA) ReadDir(context.Context, string) ([]EntryInfo, error) { return nil, nil }
func (*emptyPtrTreeA) Close() error                                         { return nil }
func (*emptyPtrTreeA) SetModTime(context.Context, string, time.Time) (time.Time, error) {
	return time.Time{}, nil
}
func (*emptyPtrTreeA) AddFile(context.Context, string, []byte, WriteOptions) error        { return nil }
func (*emptyPtrTreeA) WriteStream(context.Context, string, io.Reader, WriteOptions) error { return nil }
func (*emptyPtrTreeA) PublishFile(context.Context, string, []byte, WriteOptions) error    { return nil }
func (*emptyPtrTreeA) PublishStream(context.Context, string, io.Reader, WriteOptions) error {
	return nil
}
func (*emptyPtrTreeA) LockFile(context.Context, string, LockOptions) (FileLock, error) {
	return nil, nil
}
func (*emptyPtrTreeA) PutSymlink(context.Context, string, string, bool) error { return nil }
func (*emptyPtrTreeA) MkdirAll(context.Context, string) error                 { return nil }
func (*emptyPtrTreeA) Remove(context.Context, string) error                   { return nil }

func (*emptyPtrTreeB) Open(context.Context, string) (io.ReadCloser, error)  { return nil, nil }
func (*emptyPtrTreeB) Lstat(context.Context, string) (EntryInfo, error)     { return EntryInfo{}, nil }
func (*emptyPtrTreeB) ReadFile(context.Context, string) ([]byte, error)     { return nil, nil }
func (*emptyPtrTreeB) Readlink(context.Context, string) (string, error)     { return "", nil }
func (*emptyPtrTreeB) ReadDir(context.Context, string) ([]EntryInfo, error) { return nil, nil }
func (*emptyPtrTreeB) Close() error                                         { return nil }
func (*emptyPtrTreeB) SetModTime(context.Context, string, time.Time) (time.Time, error) {
	return time.Time{}, nil
}
func (*emptyPtrTreeB) AddFile(context.Context, string, []byte, WriteOptions) error        { return nil }
func (*emptyPtrTreeB) WriteStream(context.Context, string, io.Reader, WriteOptions) error { return nil }
func (*emptyPtrTreeB) PublishFile(context.Context, string, []byte, WriteOptions) error    { return nil }
func (*emptyPtrTreeB) PublishStream(context.Context, string, io.Reader, WriteOptions) error {
	return nil
}
func (*emptyPtrTreeB) LockFile(context.Context, string, LockOptions) (FileLock, error) {
	return nil, nil
}
func (*emptyPtrTreeB) PutSymlink(context.Context, string, string, bool) error { return nil }
func (*emptyPtrTreeB) MkdirAll(context.Context, string) error                 { return nil }
func (*emptyPtrTreeB) Remove(context.Context, string) error                   { return nil }

func TestLockOptionsCompanionPIDAndCanonicalOrderKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, fac := range bothTreeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			t.Parallel()
			tr := fac.open(t)

			// 1. CompanionPID creates <path>~pid.lock while held and unlinks it on Commit and Rollback.
			lk, err := tr.LockFile(ctx, "objects/info/commit-graph", LockOptions{
				WriteOptions: WriteOptions{CreateParents: true},
				CompanionPID: 4242,
			})
			if err != nil {
				t.Fatalf("LockFile(CompanionPID=4242): %v", err)
			}
			pidBytes, err := tr.ReadFile(ctx, "objects/info/commit-graph~pid.lock")
			if err != nil || string(pidBytes) != "pid 4242\n" {
				t.Fatalf("companion ~pid.lock = (%q, %v), want \"pid 4242\\n\"", pidBytes, err)
			}
			if err := lk.Rollback(); err != nil {
				t.Fatalf("Rollback: %v", err)
			}
			if _, err := tr.Lstat(ctx, "objects/info/commit-graph~pid.lock"); !errors.Is(err, ErrNoEntry) {
				t.Fatalf("~pid.lock survived Rollback: %v", err)
			}

			lk2, err := tr.LockFile(ctx, "objects/info/commit-graph", LockOptions{CompanionPID: 5151})
			if err != nil {
				t.Fatal(err)
			}
			_, _ = lk2.Write([]byte("CGPH"))
			if err := lk2.Commit(); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			if _, err := tr.Lstat(ctx, "objects/info/commit-graph~pid.lock"); !errors.Is(err, ErrNoEntry) {
				t.Fatalf("~pid.lock survived Commit: %v", err)
			}

			// 2. Pre-existing foreign ~pid.lock does NOT block LockFile and is NOT deleted on Rollback or Commit.
			if err := tr.PublishFile(ctx, "index~pid.lock", []byte("pid 99999\n"), WriteOptions{}); err != nil {
				t.Fatal(err)
			}
			lk3, err := tr.LockFile(ctx, "index", LockOptions{CompanionPID: 1111})
			if err != nil {
				t.Fatalf("LockFile with stale foreign ~pid.lock: %v", err)
			}
			_, _ = lk3.Write([]byte("DIRC"))
			if err := lk3.Commit(); err != nil {
				t.Fatal(err)
			}
			kept, err := tr.ReadFile(ctx, "index~pid.lock")
			if err != nil || string(kept) != "pid 99999\n" {
				t.Fatalf("foreign ~pid.lock altered: (%q, %v)", kept, err)
			}
		})
	}

	// CanonicalOrderKey stability across pointers, value wrappers, and zero-sized pointer types, and misuse guards on nil / zero-sized owners.
	type ownerBox struct{ id int }
	o1 := &ownerBox{id: 1}
	o2 := &ownerBox{id: 2}
	mem := NewMem(MemOptions{})
	if CanonicalOrderKey(mem, o1) != CanonicalOrderKey(mem, o2) {
		t.Fatal("pointer-backed Tree produced different CanonicalOrderKeys")
	}
	vA1 := zeroSizeTreeA{Tree: mem}
	vA2 := zeroSizeTreeA{Tree: mem}
	vB := zeroSizeTreeB{Tree: mem}
	if CanonicalOrderKey(vA1, o1) != CanonicalOrderKey(vA2, o2) {
		t.Fatal("identical comparable value Tree wrappers produced different keys")
	}
	if CanonicalOrderKey(vA1, o1) == CanonicalOrderKey(vB, o1) {
		t.Fatal("distinct comparable value Tree wrapper types collided")
	}
	if CanonicalOrderKey(&emptyPtrTreeA{}, o1) == CanonicalOrderKey(&emptyPtrTreeB{}, o2) {
		t.Fatal("zero-sized pointer Tree types collided on runtime zerobase")
	}
	for _, badCall := range []func(){
		func() { CanonicalOrderKey(mem, (*ownerBox)(nil)) },
		func() { CanonicalOrderKey(mem, &struct{}{}) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected CanonicalOrderKey to panic on nil or zero-sized owner")
				}
			}()
			badCall()
		}()
	}
}

func TestOSTreeZeroValueNilCloseAndContendedLockClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilTree *OSTree
	if err := nilTree.Close(); err != nil {
		t.Fatalf("(*OSTree)(nil).Close() = %v, want nil", err)
	}
	var zeroTree OSTree
	if _, err := zeroTree.Lstat(ctx, "probe"); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("(&OSTree{}).Lstat = %v, want os.ErrClosed", err)
	}
	if err := zeroTree.Close(); err != nil {
		t.Fatalf("(&OSTree{}).Close() = %v, want nil", err)
	}
	if _, stErr := os.Stdin.Stat(); stErr != nil {
		t.Fatalf("os.Stdin.Stat() failed after (&OSTree{}).Close(): %v", stErr)
	}

	rootDir := t.TempDir()
	tr, err := OpenOS(rootDir, OSOptions{})
	if err != nil {
		if strings.Contains(err.Error(), "requires unix or windows") {
			return
		}
		t.Fatal(err)
	}
	lk1, err := tr.LockFile(ctx, "index", LockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var contendOnce sync.Once
	contended := make(chan struct{})
	tr.onLockContended = func() {
		contendOnce.Do(func() { close(contended) })
	}
	waiterDone := make(chan error, 1)
	go func() {
		fl, lErr := tr.LockFile(ctx, "index", LockOptions{WaitBound: 5 * time.Second})
		if fl != nil {
			_ = fl.Rollback()
		}
		waiterDone <- lErr
	}()
	<-contended
	if err := tr.Close(); err != nil {
		t.Fatalf("tr.Close(): %v", err)
	}
	if err := lk1.Rollback(); err != nil {
		t.Fatalf("lk1.Rollback(): %v", err)
	}
	if wErr := <-waiterDone; !errors.Is(wErr, os.ErrClosed) {
		t.Fatalf("contended LockFile across Close() = %v, want os.ErrClosed", wErr)
	}
	if _, stErr := os.Lstat(filepath.Join(rootDir, "index.lock")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("index.lock created after Close(): %v", stErr)
	}
}

func TestSentinelOnlyLockBesideExistingDirectory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, fac := range bothTreeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			t.Parallel()
			tr := fac.open(t)
			if err := tr.MkdirAll(ctx, "rr-cache/abcd"); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			// Ordinary LockFile rejects directory targets because Commit replaces path.
			if _, err := tr.LockFile(ctx, "rr-cache/abcd", LockOptions{}); !errors.Is(err, ErrEntryExists) {
				t.Fatalf("LockFile(SentinelOnly=false) on directory = %v, want ErrEntryExists", err)
			}
			// SentinelOnly LockFile acquires <dir>.lock alongside the directory, rejects Commit, and releases cleanly on Rollback.
			lk, err := tr.LockFile(ctx, "rr-cache/abcd", LockOptions{SentinelOnly: true})
			if err != nil {
				t.Fatalf("LockFile(SentinelOnly=true) on directory: %v", err)
			}
			if _, err := tr.LockFile(ctx, "rr-cache/abcd", LockOptions{SentinelOnly: true}); !errors.Is(err, ErrLockHeld) {
				t.Fatalf("contended SentinelOnly LockFile = %v, want ErrLockHeld", err)
			}
			if err := lk.Commit(); !errors.Is(err, os.ErrInvalid) {
				t.Fatalf("SentinelOnly Commit() = %v, want os.ErrInvalid", err)
			}
			if err := lk.Rollback(); err != nil {
				t.Fatalf("SentinelOnly Rollback(): %v", err)
			}
			// Directory remains intact and subsequent SentinelOnly lock succeeds.
			st, err := tr.Lstat(ctx, "rr-cache/abcd")
			if err != nil || st.Kind != KindDirectory {
				t.Fatalf("Lstat(rr-cache/abcd) after Rollback = (%+v, %v), want KindDirectory", st, err)
			}
			lk2, err := tr.LockFile(ctx, "rr-cache/abcd", LockOptions{SentinelOnly: true})
			if err != nil {
				t.Fatalf("second LockFile(SentinelOnly=true): %v", err)
			}
			if err := lk2.Rollback(); err != nil {
				t.Fatalf("second Rollback(): %v", err)
			}
		})
	}
}
