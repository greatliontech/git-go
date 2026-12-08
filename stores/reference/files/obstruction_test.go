package reffiles_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
)

func TestStepwiseUpdateObstructionsDeferredLocksAndLogRestore(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repoRoot := t.TempDir()
	shortWait := 30 * time.Millisecond
	opts := reffiles.DefaultOptions()
	opts.LooseLockTimeout = shortWait
	s, err := reffiles.Open(ctx, repoRoot, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}

	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	c3 := oid(t, object.SHA1, '3')

	foo := reference.MustNewName("refs/heads/foo")
	fooBar := reference.MustNewName("refs/heads/foo/bar")

	// Failed batch on clean root must leave zero newly created empty directories (REQ-reference-batch-after).
	if err := reference.Apply(ctx, s, reference.Update{
		Name: fooBar,
		Old:  reference.ExpectID(c1),
		New:  reference.SetDirect(c2),
	}); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("Update missing ref = %v, want ErrNotExist", err)
	}
	if entries, _ := os.ReadDir(repoRoot); len(entries) != 0 {
		t.Fatalf("failed Update left directories in clean root: %v", entries)
	}

	// Seed foo as a loose file with a reflog.
	if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
		Name: foo,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(c1),
		Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "init foo"}),
	}); err != nil {
		t.Fatalf("seed foo: %v", err)
	}

	// 1. One-batch D/F swap foo -> foo/bar: foo/bar's lock MUST be reported DeferredLock in PhasePrepared,
	// deletion runs before creation, and foo's old log file at logs/refs/heads/foo is cleaned!
	var sawDeferred bool
	_, err = s.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: fooBar, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: testIdent(20), Message: "create foo/bar"})},
			{Name: foo, Old: reference.ExpectID(c1), New: reference.Delete()},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				sawDeferred = ev.Updates[0].DeferredLock
			}
			return nil
		}),
	})
	if err != nil || !sawDeferred {
		t.Fatalf("swap foo -> foo/bar = %v, sawDeferred=%v", err, sawDeferred)
	}

	// 2. Reverse swap foo/bar -> foo with leftover descendant log in logs/refs/heads/foo/ghost:
	// REQ-reference-files-transition-log-path acquires ghost.lock, confirms ghost is absent, unlinks ghost log, and installs foo!
	ghostLog := filepath.Join(repoRoot, "logs", "refs", "heads", "foo", "ghost")
	if err := os.WriteFile(ghostLog, []byte("leftover\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := reflog.Apply(ctx, s,
		reflog.BatchUpdate{Name: foo, Old: reference.ExpectNoRef(), New: reference.SetDirect(c3), Log: opt.Of(reflog.Input{Committer: testIdent(30), Message: "recreate foo"})},
		reflog.BatchUpdate{Name: fooBar, Old: reference.ExpectID(c2), New: reference.Delete()},
	); err != nil {
		t.Fatalf("reverse swap foo/bar -> foo with leftover ghost log: %v", err)
	}

	// 3. REQ-reference-files-transition-obstruction priority:
	// Delete foo first, then test creating foo when:
	// (a) non-member .DS_Store sits inside refs/heads/foo/ -> fails immediately with BatchStorageFailureError carrying .DS_Store path!
	// (b) descendant lock refs/heads/foo/sub.lock sits inside refs/heads/foo/ -> waits up to looseTimeout and fails with LockHeldError carrying sub.lock path (and NOT matching object.ErrLockHeld, REQ-reference-kinds)!
	if err := reference.Apply(ctx, s, reference.Update{Name: foo, New: reference.Delete()}); err != nil {
		t.Fatal(err)
	}
	fooDir := filepath.Join(repoRoot, "refs", "heads", "foo")
	if err := os.MkdirAll(fooDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dsStore := filepath.Join(fooDir, ".DS_Store")
	if err := os.WriteFile(dsStore, []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	var bsf *reference.BatchStorageFailureError
	err = reference.Apply(ctx, s, reference.Update{Name: foo, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)})
	if !errors.Is(err, reference.ErrStorageFailure) || !errors.As(err, &bsf) || bsf.Path != dsStore {
		t.Fatalf("non-member .DS_Store obstruction = (%T: %v), want BatchStorageFailureError at %q", err, err, dsStore)
	}
	_ = os.Remove(dsStore)

	descLockPath := filepath.Join(fooDir, "sub.lock")
	if err := os.WriteFile(descLockPath, []byte("external lock"), 0o644); err != nil {
		t.Fatal(err)
	}
	var lhErr *reference.LockHeldError
	err = reference.Apply(ctx, s, reference.Update{Name: foo, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)})
	if !errors.Is(err, reference.ErrLockHeld) || errors.Is(err, object.ErrLockHeld) || !errors.As(err, &lhErr) || lhErr.Path != descLockPath {
		t.Fatalf("descendant lock obstruction = (%T: %v), want reference.LockHeldError at %q (and != object.ErrLockHeld)", err, err, descLockPath)
	}
	_ = os.Remove(descLockPath)

	// 4. REQ-reference-files-log-restore: seed foo = c1 + log, then obstruct post-install history writing by placing
	// a non-member file inside a directory at logs/refs/heads/foo AFTER preparation? Even simpler:
	// create foo = c1 without a log, then place a directory logs/refs/heads/foo/.DS_Store and update foo -> c2 with a Log!
	// Because curExists == true, prepareLooseAndLogPathsBeforeInstall still scans logs/refs/heads/foo — wait:
	// to hit post-loose-install restoration specifically, make logs/refs/heads read-only (0o555) while refs/heads is writable!
	if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
		Name: foo,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(c1),
		Log:  opt.Of(reflog.Input{Committer: testIdent(40), Message: "base log"}),
	}); err != nil {
		t.Fatalf("seed foo for restore test: %v", err)
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		logsHeadsDir := filepath.Join(repoRoot, "logs", "refs", "heads")
		if err := os.Chmod(logsHeadsDir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(logsHeadsDir, 0o755) }()

		err = reflog.Apply(ctx, s, reflog.BatchUpdate{
			Name: foo,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: testIdent(50), Message: "must fail and restore"}),
		})
		_ = os.Chmod(logsHeadsDir, 0o755)
		if !errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("readonly logs/refs/heads update = %v, want ErrStorageFailure after restoration", err)
		}
		// Verify foo was restored to c1 and its reflog still has only "base log"!
		gotVal, lErr := s.Lookup(ctx, foo)
		if lErr != nil || gotVal.TargetID() != c1 {
			t.Fatalf("foo after log-write failure = (%v, %v), want restored %s", gotVal, lErr, c1)
		}
		gotHist, hErr := s.History(ctx, foo)
		if hErr != nil || len(gotHist) != 1 || gotHist[0].Message != "base log" {
			t.Fatalf("foo history after log-write failure = (%+v, %v), want [base log]", gotHist, hErr)
		}
	}
}

type descLockInterceptTree struct {
	filetree.Tree
	target string
	onLock func(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error)
}

func (d *descLockInterceptTree) LockFile(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
	if path == d.target && d.onLock != nil {
		return d.onLock(ctx, path, opts)
	}
	return d.Tree.LockFile(ctx, path, opts)
}

func TestLeftoverLogDescendantLockFailureCleansLooseDirs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')

	const descTarget = "refs/heads/obs/sub/bar"

	seedMemTree := func(t *testing.T) filetree.Tree {
		t.Helper()
		mem := filetree.NewMem(filetree.MemOptions{})
		if err := mem.MkdirAll(ctx, "logs/refs/heads/obs/sub"); err != nil {
			t.Fatal(err)
		}
		if err := mem.PublishFile(ctx, "logs/refs/heads/obs/sub/bar", nil, filetree.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		return mem
	}

	t.Run("lock_held", func(t *testing.T) {
		t.Parallel()
		mem := seedMemTree(t)
		intercepted := false
		tr := &descLockInterceptTree{
			Tree:   mem,
			target: descTarget,
			onLock: func(ctx context.Context, path string, _ filetree.LockOptions) (filetree.FileLock, error) {
				if _, err := mem.Lstat(ctx, "refs/heads/obs/sub"); err != nil {
					t.Errorf("expected refs/heads/obs/sub created before descendant LockFile, err = %v", err)
				}
				intercepted = true
				return nil, &filetree.LockHeldError{Path: path + ".lock"}
			},
		}
		s, err := reffiles.OpenTree(ctx, tr, object.SHA1, reffiles.Options{EnablePackedRefs: true})
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: reference.MustNewName("refs/heads/obs"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
			},
		})
		if !intercepted {
			t.Fatalf("descendant LockFile interceptor was never reached; err = %v", err)
		}
		if !errors.Is(err, reference.ErrLockHeld) {
			t.Fatalf("Update(leftover log descendant lock held) = %v, want ErrLockHeld", err)
		}
		if _, stErr := mem.Lstat(ctx, "refs/heads/obs"); !errors.Is(stErr, filetree.ErrNoEntry) {
			t.Fatalf("expected loose refs/heads/obs cleaned up after lock failure, lstat err = %v", stErr)
		}
	})

	t.Run("descendant_exists", func(t *testing.T) {
		t.Parallel()
		mem := seedMemTree(t)
		intercepted := false
		tr := &descLockInterceptTree{
			Tree:   mem,
			target: descTarget,
			onLock: func(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
				if _, err := mem.Lstat(ctx, "refs/heads/obs/sub"); err != nil {
					t.Errorf("expected refs/heads/obs/sub created before descendant LockFile, err = %v", err)
				}
				if err := mem.PublishFile(ctx, "packed-refs", []byte(c2.String()+" "+descTarget+"\n"), filetree.WriteOptions{}); err != nil {
					return nil, err
				}
				intercepted = true
				return mem.LockFile(ctx, path, opts)
			},
		}
		s, err := reffiles.OpenTree(ctx, tr, object.SHA1, reffiles.Options{EnablePackedRefs: true})
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: reference.MustNewName("refs/heads/obs"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
			},
		})
		if !intercepted {
			t.Fatalf("descendant LockFile interceptor was never reached; err = %v", err)
		}
		if !errors.Is(err, reference.ErrNameConflict) {
			t.Fatalf("Update(leftover log racing packed descendant) = %v, want ErrNameConflict", err)
		}
		if _, stErr := mem.Lstat(ctx, "refs/heads/obs"); !errors.Is(stErr, filetree.ErrNoEntry) {
			t.Fatalf("expected loose refs/heads/obs cleaned up after descendant name conflict, lstat err = %v", stErr)
		}
	})
}
