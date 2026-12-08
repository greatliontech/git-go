package gitdir_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func assertPanics(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("expected panic for %s", label)
		}
	}()
	fn()
}

func TestWritableStateTreeValidationConfinementAndLocking(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-location",
		"REQ-merge-state-operation-lock",
		"REQ-merge-state-native-publish",
	)

	ctx := context.Background()
	defWriteOpts := gitdir.DefaultWritableStateTreeOptions()
	if defWriteOpts.CreateRoot || defWriteOpts.NoSyncDir || defWriteOpts.CompanionPID != 0 {
		t.Fatalf("DefaultWritableStateTreeOptions() = %+v, want zero-value defaults", defWriteOpts)
	}

	assertPanics(t, "NewStateTree(nil)", func() {
		_ = gitdir.NewStateTree(nil)
	})
	assertPanics(t, "NewWritableStateTree(nil)", func() {
		_ = gitdir.NewWritableStateTree(nil, defWriteOpts)
	})
	assertPanics(t, "NewWritableStateSource(nil)", func() {
		_ = gitdir.NewWritableStateSource(nil, nil, gitdir.DefaultOperationStateOptions(), defWriteOpts)
	})
	assertPanics(t, "OpenStateDir(nil, ...)", func() {
		_, _ = gitdir.OpenStateDir(nil, t.TempDir(), defWriteOpts) //nolint:staticcheck // intentional nil-context check
	})

	// Empty or NUL WorktreeGitDir rejected BEFORE context cancellation (REQ-merge-state-precedence).
	canceledCtx, cancelOpen := context.WithCancel(ctx)
	cancelOpen()
	if _, err := gitdir.OpenStateDir(canceledCtx, "", defWriteOpts); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("OpenStateDir(canceledCtx, \"\") = %v, want ErrInvalidOptions", err)
	}
	if _, err := gitdir.OpenStateDir(canceledCtx, "bad\x00path", defWriteOpts); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("OpenStateDir(canceledCtx, NUL) = %v, want ErrInvalidOptions", err)
	}
	if _, err := gitdir.OpenStateDir(canceledCtx, t.TempDir(), defWriteOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenStateDir(canceledCtx, validDir) = %v, want context.Canceled", err)
	}

	// NoSyncDir option forwarded cleanly on WriteFileAtomic.
	noSyncDir, err := gitdir.OpenStateDir(ctx, t.TempDir(), gitdir.WritableStateTreeOptions{NoSyncDir: true})
	if err != nil {
		t.Fatalf("OpenStateDir(NoSyncDir=true): %v", err)
	}
	if err := noSyncDir.WriteFileAtomic(ctx, "MERGE_MSG", []byte("nosync\n")); err != nil {
		t.Fatalf("WriteFileAtomic(NoSyncDir=true): %v", err)
	}
	if got, err := noSyncDir.ReadFile(ctx, "MERGE_MSG"); err != nil || string(got) != "nosync\n" {
		t.Fatalf("ReadFile(NoSyncDir=true) = (%q, %v)", got, err)
	}
	_ = noSyncDir.Close()

	// Missing root without CreateRoot returns ErrNoEntry; CreateRoot creates it.
	missingDir := filepath.Join(t.TempDir(), "nonexistent-wt")
	if _, err := gitdir.OpenStateDir(ctx, missingDir, defWriteOpts); !errors.Is(err, statefiles.ErrNoEntry) {
		t.Fatalf("OpenStateDir(missing, CreateRoot=false) = %v, want ErrNoEntry", err)
	}
	createdDir, err := gitdir.OpenStateDir(ctx, missingDir, gitdir.WritableStateTreeOptions{CreateRoot: true})
	if err != nil {
		t.Fatalf("OpenStateDir(missing, CreateRoot=true): %v", err)
	}
	if err := createdDir.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Idempotent Close and closed-handle errors.
	if err := createdDir.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := createdDir.WriteFileAtomic(ctx, "MERGE_MSG", []byte("x\n")); !errors.Is(err, statefiles.ErrStorageFailure) {
		t.Fatalf("WriteFileAtomic on closed StateDir = %v, want ErrStorageFailure", err)
	}

	// Exercise identical suite across both OS-backed StateDir and MemTree-backed WritableStateTree.
	type backendCase struct {
		name string
		open func(t *testing.T) (statefiles.WritableStateTree, string, func())
	}
	backends := []backendCase{
		{
			name: "os-statedir",
			open: func(t *testing.T) (statefiles.WritableStateTree, string, func()) {
				root := t.TempDir()
				sd, oErr := gitdir.OpenStateDir(ctx, root, defWriteOpts)
				if oErr != nil {
					t.Fatal(oErr)
				}
				return sd, root, func() { _ = sd.Close() }
			},
		},
		{
			name: "memtree",
			open: func(t *testing.T) (statefiles.WritableStateTree, string, func()) {
				mem := filetree.NewMem(filetree.MemOptions{})
				return gitdir.NewWritableStateTree(mem, defWriteOpts), "", func() { _ = mem.Close() }
			},
		},
	}

	for _, bc := range backends {
		t.Run(bc.name, func(t *testing.T) {
			wt, osRoot, cleanup := bc.open(t)
			defer cleanup()

			// Confinement checks: root/escape paths rejected with ErrOutsideRoot.
			for _, bad := range []string{"", ".", "..", "../escape", "/abs", "rebase-merge/../../escape"} {
				if err := wt.WriteFileAtomic(ctx, bad, []byte("x")); !errors.Is(err, statefiles.ErrOutsideRoot) {
					t.Fatalf("WriteFileAtomic(%q) = %v, want ErrOutsideRoot", bad, err)
				}
				if _, err := wt.AcquireLock(ctx, bad, 0); !errors.Is(err, statefiles.ErrOutsideRoot) {
					t.Fatalf("AcquireLock(%q) = %v, want ErrOutsideRoot", bad, err)
				}
				if err := wt.RemoveFile(ctx, bad); !errors.Is(err, statefiles.ErrOutsideRoot) {
					t.Fatalf("RemoveFile(%q) = %v, want ErrOutsideRoot", bad, err)
				}
				if err := wt.RemoveDirAll(ctx, bad); !errors.Is(err, statefiles.ErrOutsideRoot) {
					t.Fatalf("RemoveDirAll(%q) = %v, want ErrOutsideRoot", bad, err)
				}
			}
			if _, err := wt.AcquireLock(ctx, "rebase-merge/git-rebase-todo", -time.Millisecond); !errors.Is(err, statefiles.ErrInvalidOptions) {
				t.Fatalf("AcquireLock(negative wait) = %v, want ErrInvalidOptions", err)
			}

			// Lock contention, bounded wait retry, Rollback, and Commit.
			lk1, err := wt.AcquireLock(ctx, "rebase-merge/git-rebase-todo", 0)
			if err != nil {
				t.Fatalf("AcquireLock #1: %v", err)
			}
			if _, err := wt.AcquireLock(ctx, "rebase-merge/git-rebase-todo", 0); !errors.Is(err, statefiles.ErrLockHeld) {
				t.Fatalf("AcquireLock while held = %v, want ErrLockHeld", err)
			}

			// Release lk1 asynchronously so a bounded waiter succeeds.
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(10 * time.Millisecond)
				_ = lk1.Rollback()
			}()
			lk2, err := wt.AcquireLock(ctx, "rebase-merge/git-rebase-todo", 250*time.Millisecond)
			wg.Wait()
			if err != nil {
				t.Fatalf("AcquireLock with waitBound after peer Rollback: %v", err)
			}
			payload := []byte("pick 0123456789abcdef0123456789abcdef01234567 subject\n")
			if n, err := lk2.Write(payload); err != nil || n != len(payload) {
				t.Fatalf("lk2.Write = (%d, %v)", n, err)
			}
			if err := lk2.Commit(ctx); err != nil {
				t.Fatalf("lk2.Commit: %v", err)
			}
			gotBytes, err := wt.ReadFile(ctx, "rebase-merge/git-rebase-todo")
			if err != nil || !bytes.Equal(gotBytes, payload) {
				t.Fatalf("ReadFile after Commit = (%q, %v), want %q", gotBytes, err, payload)
			}
			if _, err := wt.Lstat(ctx, "rebase-merge/git-rebase-todo.lock"); !errors.Is(err, statefiles.ErrNoEntry) {
				t.Fatalf("expected .lock removed after Commit, got %v", err)
			}

			// SyncDir on root and directory succeeds; SyncDir on regular file fails.
			if err := wt.SyncDir(ctx, ""); err != nil {
				t.Fatalf("SyncDir(\"\"): %v", err)
			}
			if err := wt.SyncDir(ctx, "rebase-merge"); err != nil {
				t.Fatalf("SyncDir(\"rebase-merge\"): %v", err)
			}
			if err := wt.SyncDir(ctx, "rebase-merge/git-rebase-todo"); !errors.Is(err, statefiles.ErrStorageFailure) {
				t.Fatalf("SyncDir(regular file) = %v, want ErrStorageFailure", err)
			}

			// RemoveFile rejects directories; RemoveDirAll recursively cleans directory.
			if err := wt.RemoveFile(ctx, "rebase-merge"); !errors.Is(err, statefiles.ErrStorageFailure) {
				t.Fatalf("RemoveFile(dir) = %v, want ErrStorageFailure", err)
			}
			if err := wt.WriteFileAtomic(ctx, "rebase-merge/nested/item", []byte("nested\n")); err != nil {
				t.Fatalf("WriteFileAtomic nested: %v", err)
			}
			if err := wt.RemoveDirAll(ctx, "rebase-merge"); err != nil {
				t.Fatalf("RemoveDirAll: %v", err)
			}
			if _, err := wt.Lstat(ctx, "rebase-merge"); !errors.Is(err, statefiles.ErrNoEntry) {
				t.Fatalf("expected rebase-merge removed, got %v", err)
			}

			// Symlink parent escape on OS tree is rejected with ErrOutsideRoot.
			if osRoot != "" {
				outside := t.TempDir()
				if sErr := os.Symlink(outside, filepath.Join(osRoot, "escape-link")); sErr == nil {
					if err := wt.WriteFileAtomic(ctx, "escape-link/MERGE_MSG", []byte("bad")); !errors.Is(err, statefiles.ErrOutsideRoot) {
						t.Fatalf("WriteFileAtomic through symlink parent = %v, want ErrOutsideRoot", err)
					}
					if _, err := wt.AcquireLock(ctx, "escape-link/todo", 0); !errors.Is(err, statefiles.ErrOutsideRoot) {
						t.Fatalf("AcquireLock through symlink parent = %v, want ErrOutsideRoot", err)
					}
					if err := wt.SyncDir(ctx, "escape-link"); !errors.Is(err, statefiles.ErrOutsideRoot) {
						t.Fatalf("SyncDir on symlink = %v, want ErrOutsideRoot", err)
					}
				}
			}
		})
	}
}

func TestLinkedWorktreeWritableStateIsolation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-location",
		"REQ-merge-state-native-publish",
	)

	ctx := context.Background()
	root := t.TempDir()
	mainWTPath := filepath.Join(root, "main-wt")
	commonDir := filepath.Join(mainWTPath, ".git")
	repo, err := gitdir.Init(ctx, mainWTPath, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatalf("gitdir.Init: %v", err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	b1, err := object.NewBlob(ctx, repo.Format(), object.NewStringContent("v1\n"))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, repo.Format(), object.NewStringContent("v2\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, b1, b2); err != nil {
		t.Fatal(err)
	}
	c1, c2 := b1.ID(), b2.ID()

	// Register a linked worktree at <commonDir>/worktrees/linked.
	linkedRoot := filepath.Join(root, "linked-wt")
	linkedRegDir := filepath.Join(commonDir, "worktrees", "linked")
	if err := os.MkdirAll(linkedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(linkedRegDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkedDotGit := filepath.Join(linkedRoot, ".git")
	if err := os.WriteFile(linkedDotGit, []byte("gitdir: "+linkedRegDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linkedRegDir, "gitdir"), []byte(linkedDotGit+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linkedRegDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkedBranch := reference.MustNewName("refs/heads/feature")
	if err := reference.Apply(ctx, repo.References(),
		reference.Update{Name: linkedBranch, New: reference.SetDirect(c1)},
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linkedRegDir, "HEAD"), []byte("ref: refs/heads/feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, ok := gitdir.RegistryOf(repo)
	if !ok {
		t.Fatal("expected gitdir.Registry on initialized repo")
	}
	linkedList, err := reg.LinkedWorktrees(ctx)
	if err != nil || len(linkedList) != 1 {
		t.Fatalf("LinkedWorktrees = (%v, %v), want 1 linked worktree", linkedList, err)
	}
	linkedWT := linkedList[0]
	mainWT, err := reg.MainWorktree(ctx)
	if err != nil || mainWT == nil {
		t.Fatalf("MainWorktree = (%v, %v)", mainWT, err)
	}

	// Linked worktree StateSource exposes statefiles.WritableStateTreeOpener confined to <commonDir>/worktrees/linked.
	prov, ok := linkedWT.StateSource().(statefiles.WritableStateTreeOpener)
	if !ok {
		t.Fatalf("linkedWT.StateSource() %T does not implement statefiles.WritableStateTreeOpener", linkedWT.StateSource())
	}
	wtTree, closer, err := prov.OpenWritableStateTree(ctx)
	if err != nil {
		t.Fatalf("OpenWritableStateTree: %v", err)
	}
	defer func() { _ = closer.Close() }()

	if err := statefiles.WriteMergeState(ctx, wtTree, linkedWT.References(), statefiles.MergeState{
		Heads:    []object.ID{c2},
		OrigHead: c1,
		Message:  []byte("Merge commit into linked worktree\n"),
	}, statefiles.WriteOptions{Format: repo.Format()}); err != nil {
		t.Fatalf("WriteMergeState in linked worktree: %v", err)
	}

	// Linked worktree sees KindMerge; main worktree stays completely idle!
	linkedSummary, err := linkedWT.OperationState(ctx)
	if err != nil {
		t.Fatalf("linkedWT.OperationState: %v", err)
	}
	if !linkedSummary.InProgress() || !slices.Contains(linkedSummary.Kinds, "merge") {
		t.Fatalf("linkedWT.OperationState = %+v, want active merge", linkedSummary)
	}
	mainSummary, err := mainWT.OperationState(ctx)
	if err != nil {
		t.Fatalf("mainWT.OperationState: %v", err)
	}
	if mainSummary.InProgress() {
		t.Fatalf("mainWT.OperationState = %+v, want idle main worktree", mainSummary)
	}

	if err := statefiles.ClearMergeState(ctx, wtTree, linkedWT.References(), true); err != nil {
		t.Fatalf("ClearMergeState: %v", err)
	}
	linkedAfter, err := linkedWT.OperationState(ctx)
	if err != nil {
		t.Fatalf("linkedWT.OperationState after clear: %v", err)
	}
	if linkedAfter.InProgress() {
		t.Fatalf("linkedWT.OperationState after clear = %+v, want idle", linkedAfter)
	}
}

func TestRapidWritableStateTreeOSAndMemEquivalence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-native-publish",
		"REQ-merge-state-operation-lock",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		osDir := t.TempDir()
		sd, err := gitdir.OpenStateDir(ctx, osDir, gitdir.DefaultWritableStateTreeOptions())
		if err != nil {
			rt.Fatal(err)
		}
		defer func() { _ = sd.Close() }()

		mem := filetree.NewMem(filetree.MemOptions{})
		defer func() { _ = mem.Close() }()
		mw := gitdir.NewWritableStateTree(mem, gitdir.DefaultWritableStateTreeOptions())
		refs, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
		if storeErr != nil {
			rt.Fatalf("refmem.New: %v", storeErr)
		}
		ws := gitdir.NewWritableStateSource(mem, refs, gitdir.DefaultOperationStateOptions(), gitdir.DefaultWritableStateTreeOptions())
		if _, err := ws.ReadState(ctx); err != nil {
			rt.Fatal(err)
		}

		paths := []string{
			"MERGE_MSG",
			"rebase-merge/head-name",
			"rebase-merge/git-rebase-todo",
			"sequencer/todo",
			"sequencer/opts",
		}
		steps := rapid.IntRange(4, 16).Draw(rt, "steps")
		for range steps {
			p := rapid.SampledFrom(paths).Draw(rt, "path")
			op := rapid.IntRange(0, 3).Draw(rt, "op")
			switch op {
			case 0:
				data := rapid.SliceOfN(rapid.Byte(), 0, 32).Draw(rt, "data")
				errOS := sd.WriteFileAtomic(ctx, p, data)
				errMem := mw.WriteFileAtomic(ctx, p, data)
				if (errOS == nil) != (errMem == nil) {
					rt.Fatalf("WriteFileAtomic(%q) err mismatch: os=%v mem=%v", p, errOS, errMem)
				}
			case 1:
				data := rapid.SliceOfN(rapid.Byte(), 1, 24).Draw(rt, "lockData")
				commit := rapid.Bool().Draw(rt, "commit")
				lkOS, errOS := sd.AcquireLock(ctx, p, 0)
				lkMem, errMem := mw.AcquireLock(ctx, p, 0)
				if (errOS == nil) != (errMem == nil) {
					rt.Fatalf("AcquireLock(%q) err mismatch: os=%v mem=%v", p, errOS, errMem)
				}
				if errOS == nil {
					_, _ = lkOS.Write(data)
					_, _ = lkMem.Write(data)
					if commit {
						if cOS, cMem := lkOS.Commit(ctx), lkMem.Commit(ctx); (cOS == nil) != (cMem == nil) {
							rt.Fatalf("Commit(%q) mismatch: os=%v mem=%v", p, cOS, cMem)
						}
					} else {
						_ = lkOS.Rollback()
						_ = lkMem.Rollback()
					}
				}
			case 2:
				errOS := sd.RemoveFile(ctx, p)
				errMem := mw.RemoveFile(ctx, p)
				if errors.Is(errOS, statefiles.ErrNoEntry) != errors.Is(errMem, statefiles.ErrNoEntry) || (errOS == nil) != (errMem == nil) {
					rt.Fatalf("RemoveFile(%q) mismatch: os=%v mem=%v", p, errOS, errMem)
				}
			case 3:
				dir := rapid.SampledFrom([]string{"rebase-merge", "sequencer"}).Draw(rt, "dir")
				errOS := sd.RemoveDirAll(ctx, dir)
				errMem := mw.RemoveDirAll(ctx, dir)
				if errors.Is(errOS, statefiles.ErrNoEntry) != errors.Is(errMem, statefiles.ErrNoEntry) || (errOS == nil) != (errMem == nil) {
					rt.Fatalf("RemoveDirAll(%q) mismatch: os=%v mem=%v", dir, errOS, errMem)
				}
			}
		}

		for _, p := range paths {
			bOS, errOS := sd.ReadFile(ctx, p)
			bMem, errMem := mw.ReadFile(ctx, p)
			if errors.Is(errOS, statefiles.ErrNoEntry) != errors.Is(errMem, statefiles.ErrNoEntry) {
				rt.Fatalf("ReadFile(%q) NoEntry mismatch: os=%v mem=%v", p, errOS, errMem)
			}
			if errOS == nil && !bytes.Equal(bOS, bMem) {
				rt.Fatalf("ReadFile(%q) bytes mismatch: os=%q mem=%q", p, bOS, bMem)
			}
		}
	})
}

func TestMemTreeWritableStateLockSymlinkAndFence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	memTree := filetree.NewMem(filetree.MemOptions{})
	mw := gitdir.NewWritableStateTree(memTree, gitdir.DefaultWritableStateTreeOptions())

	// 1. Symlink at <target>.lock fails with statefiles.ErrOutsideRoot, not LockHeldError.
	if err := memTree.PutSymlink(ctx, "MERGE_HEAD.lock", "MERGE_MSG", false); err != nil {
		t.Fatal(err)
	}
	if _, err := mw.AcquireLock(ctx, "MERGE_HEAD", 10*time.Millisecond); !errors.Is(err, statefiles.ErrOutsideRoot) {
		t.Fatalf("AcquireLock with symlink .lock = %v, want statefiles.ErrOutsideRoot", err)
	}
	if err := memTree.Remove(ctx, "MERGE_HEAD.lock"); err != nil {
		t.Fatal(err)
	}

	// 2. Identity fencing: stale lock Rollback/Commit must not delete a new holder's .lock!
	lk1, err := mw.AcquireLock(ctx, "MERGE_HEAD", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := memTree.Remove(ctx, "MERGE_HEAD.lock"); err != nil {
		t.Fatal(err)
	}
	lk2, err := mw.AcquireLock(ctx, "MERGE_HEAD", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := lk1.Rollback(); err != nil {
		t.Fatalf("stale lk1.Rollback: %v", err)
	}
	if _, err := memTree.Lstat(ctx, "MERGE_HEAD.lock"); err != nil {
		t.Fatalf("stale lk1.Rollback deleted lk2's active .lock: %v", err)
	}
	_, _ = lk2.Write([]byte("ok\n"))
	if err := lk2.Commit(ctx); err != nil {
		t.Fatalf("lk2.Commit: %v", err)
	}

	// 3. Closed StateDir unwraps fs.ErrClosed across read/write/lock operations.
	closedSDDir := t.TempDir()
	closedSD, err := gitdir.OpenStateDir(ctx, closedSDDir, gitdir.DefaultWritableStateTreeOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := closedSD.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := closedSD.ReadFile(ctx, "MERGE_MSG"); !errors.Is(err, statefiles.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed StateDir.ReadFile = %v, want statefiles.ErrStorageFailure + fs.ErrClosed", err)
	}
	if err := closedSD.WriteFileAtomic(ctx, "MERGE_MSG", []byte("x\n")); !errors.Is(err, statefiles.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed StateDir.WriteFileAtomic = %v, want statefiles.ErrStorageFailure + fs.ErrClosed", err)
	}
}
