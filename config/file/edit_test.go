package file

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func writeInternalTempConfigFile(t testing.TB, dir, relPath, content string) string {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", full, err)
	}
	return full
}

func TestEditFileLockLifecycleAbsentNoopAndPIDLock(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-edit-includes",
		"REQ-config-edit-lock",
		"REQ-config-edit-absent-file",
		"REQ-config-edit-wait",
		"REQ-config-edit-publish",
		"REQ-config-edit-noop",
		"REQ-config-edit-guarantee",
		"REQ-config-edit-abandon",
		"REQ-config-edit-unknown",
		"REQ-config-edit-late-cancel",
		"REQ-config-lock-pid",
		"REQ-config-edit-outcomes",
		"REQ-config-edit-live",
		"REQ-config-precedence",
	)

	dir := t.TempDir()
	targetPath := filepath.Join(dir, "config")
	key := config.MustNewKey("core", "", "bare")

	// 1. Unset on absent target fails with ErrConflict and leaves target absent
	//    and lock removed (REQ-config-edit-absent-file, REQ-config-edit-abandon).
	changed, err := EditFile(context.Background(), targetPath, DefaultEditOptions(), config.EditOp{
		Kind: config.EditUnset,
		Key:  key,
	})
	if !errors.Is(err, config.ErrConflict) || changed {
		t.Fatalf("unset absent = (%v, %v), want (false, ErrConflict)", changed, err)
	}
	if _, statErr := os.Stat(targetPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed unset created target file")
	}
	if _, statErr := os.Stat(lockfile.LockPath(targetPath)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed unset left lockfile behind")
	}

	// 2. Set on absent target creates it and accompanies <target>.lock with
	//    <target>~pid.lock holding "pid <decimal>\n" while held (REQ-config-lock-pid).
	var observedPIDPayload string
	var observedLockExists bool
	changed, err = editFileWithHooks(context.Background(), targetPath, EditOptions{
		LockfilePID: true,
		PID:         4242,
	}, editTestHooks{
		afterLockAcquire: func() {
			if _, sErr := os.Stat(lockfile.LockPath(targetPath)); sErr == nil {
				observedLockExists = true
			}
			raw, rErr := os.ReadFile(PIDCompanionLockPath(targetPath))
			if rErr == nil {
				observedPIDPayload = string(raw)
			}
		},
	}, config.EditOp{
		Kind:  config.EditSet,
		Key:   key,
		Value: "false",
	})
	if err != nil || !changed {
		t.Fatalf("EditFile create = (%v, %v), want (true, nil)", changed, err)
	}
	if !observedLockExists {
		t.Fatalf("expected <target>.lock to exist during afterLockAcquire")
	}
	if observedPIDPayload != "pid 4242\n" {
		t.Fatalf("companion ~pid.lock payload = %q, want %q", observedPIDPayload, "pid 4242\n")
	}
	if _, statErr := os.Stat(PIDCompanionLockPath(targetPath)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("companion ~pid.lock was not removed after commit")
	}

	// 3. No-op edit (setting identical value) leaves target untouched and removes lock (REQ-config-edit-noop).
	infoBefore, err := os.Stat(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	changed, err = EditFile(context.Background(), targetPath, EditOptions{}, config.EditOp{
		Kind:  config.EditSet,
		Key:   key,
		Value: "false",
	})
	if err != nil || changed {
		t.Fatalf("EditFile noop = (%v, %v), want (false, nil)", changed, err)
	}
	infoAfter, err := os.Stat(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if !infoBefore.ModTime().Equal(infoAfter.ModTime()) {
		t.Fatalf("noop edit changed ModTime from %v to %v", infoBefore.ModTime(), infoAfter.ModTime())
	}

	// 4. Editing a file changes only that file, never an included file (REQ-config-edit-includes).
	incPath := writeInternalTempConfigFile(t, dir, "inc.cfg", "[user]\n\tname = IncludedAlice\n")
	_, err = EditFile(context.Background(), targetPath, EditOptions{}, config.EditOp{
		Kind:  config.EditAdd,
		Key:   config.MustNewKey("include", "", "path"),
		Value: filepath.ToSlash(incPath),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = EditFile(context.Background(), targetPath, EditOptions{}, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustNewKey("user", "", "name"),
		Value: "DirectBob",
	})
	if err != nil {
		t.Fatal(err)
	}
	incBytes, err := os.ReadFile(incPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(incBytes) != "[user]\n\tname = IncludedAlice\n" {
		t.Fatalf("included file was modified: %q", string(incBytes))
	}

	// 5. Lock contention fails with ErrLockHeld carrying the .lock path (REQ-config-edit-wait).
	heldLock, err := lockfile.Acquire(context.Background(), targetPath, lockfile.AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = heldLock.Rollback() }()

	_, err = EditFile(context.Background(), targetPath, EditOptions{
		WaitBound: 15 * time.Millisecond,
	}, config.EditOp{
		Kind:  config.EditSet,
		Key:   key,
		Value: "true",
	})
	if !errors.Is(err, ErrLockHeld) {
		t.Fatalf("contended EditFile err = %v, want ErrLockHeld", err)
	}
	var lockErr *LockHeldError
	if !errors.As(err, &lockErr) || lockErr.Path != lockfile.LockPath(targetPath) {
		t.Fatalf("LockHeldError = %+v, want Path=%q", lockErr, lockfile.LockPath(targetPath))
	}

	// 6. Precedence: invalid key rejected before lock contention or cancellation (REQ-config-precedence).
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = EditFile(cancelCtx, targetPath, EditOptions{}, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.Key{},
		Value: "true",
	})
	if !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("precedence invalid key over cancel: got %v, want ErrInvalidKey", err)
	}
	_, err = EditFile(cancelCtx, targetPath, EditOptions{
		LockfilePID: true,
		PID:         0,
	}, config.EditOp{
		Kind:  config.EditSet,
		Key:   key,
		Value: "true",
	})
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("precedence LockfilePID with PID=0 over cancel: got %v, want ErrInvalidConfig", err)
	}
	_, err = EditFile(cancelCtx, targetPath, EditOptions{}, config.EditOp{
		Kind:  config.EditSet,
		Key:   key,
		Value: "true",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("precedence cancel over lock held: got %v, want context.Canceled", err)
	}

	// Release heldLock and verify mid-edit cancellation.
	_ = heldLock.Rollback()
	noopCtx, noopCancel := context.WithCancel(context.Background())
	cancellingNoopSel := config.SelectRegexMatcher(regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) {
		noopCancel()
		return true, nil
	}), false)
	_, err = EditFile(noopCtx, targetPath, EditOptions{}, config.EditOp{
		Kind:     config.EditSet,
		Key:      key,
		Value:    "false",
		Selector: cancellingNoopSel,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-edit cancellation on no-op EditFile = %v, want context.Canceled", err)
	}

	zeroOpCtx, zeroOpCancel := context.WithCancel(context.Background())
	_, err = editFileWithHooks(zeroOpCtx, targetPath, EditOptions{}, editTestHooks{
		afterLockAcquire: func() {
			zeroOpCancel()
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("post-lock cancellation on zero-op EditFile = %v, want context.Canceled", err)
	}
}

func TestEditTreeFileAndScopedFileStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	memTree := filetree.NewMem(filetree.MemOptions{})
	key := config.MustNewKey("core", "", "bare")

	changed, err := EditTreeFile(ctx, memTree, "sub/config", ".git/config", EditOptions{
		CreateParents: true,
		LockfilePID:   true,
		PID:           7777,
	}, config.EditOp{
		Kind:  config.EditSet,
		Key:   key,
		Value: "true",
	})
	if err != nil || !changed {
		t.Fatalf("EditTreeFile create = (%v, %v), want (true, nil)", changed, err)
	}
	if _, err := memTree.Lstat(ctx, "sub/config~pid.lock"); !errors.Is(err, filetree.ErrNoEntry) {
		t.Fatalf("expected companion ~pid.lock cleaned up in MemTree, got %v", err)
	}
	noopChanged, err := EditTreeFile(ctx, memTree, "sub/config", ".git/config", EditOptions{}, config.EditOp{
		Kind:  config.EditSet,
		Key:   key,
		Value: "true",
	})
	if err != nil || noopChanged {
		t.Fatalf("EditTreeFile noop = (%v, %v), want (false, nil)", noopChanged, err)
	}
	src, found, err := LoadTreeFile(ctx, memTree, "sub/config", ".git/config", config.ScopeLocal, false)
	if err != nil || !found || len(src.Entries) != 1 || src.Entries[0].Value != "true" {
		t.Fatalf("LoadTreeFile after EditTreeFile = (%+v, %v, %v)", src, found, err)
	}

	dir := t.TempDir()
	sfStore := NewScopedFileStore(ScopedFileStoreOptions{
		LocalPath:  filepath.Join(dir, "local.cfg"),
		GlobalPath: filepath.Join(dir, "global.cfg"),
	})
	if _, ok, lErr := sfStore.LoadSource(ctx, config.ScopeSystem); lErr != nil || ok {
		t.Fatalf("ScopedFileStore.LoadSource(unconfigured system) = (%v, %v)", ok, lErr)
	}
	if _, eErr := sfStore.Edit(ctx, config.ScopeSystem, config.EditOp{Kind: config.EditSet, Key: key, Value: "true"}); !errors.Is(eErr, config.ErrStorageFailure) {
		t.Fatalf("ScopedFileStore.Edit(unconfigured system) = %v, want ErrStorageFailure", eErr)
	}
	if ch, eErr := sfStore.Edit(ctx, config.ScopeLocal, config.EditOp{Kind: config.EditSet, Key: key, Value: "false"}); eErr != nil || !ch {
		t.Fatalf("ScopedFileStore.Edit(local) = (%v, %v)", ch, eErr)
	}
	locSrc, ok, err := sfStore.LoadSource(ctx, config.ScopeLocal)
	if err != nil || !ok || len(locSrc.Entries) != 1 || locSrc.Entries[0].Value != "false" {
		t.Fatalf("ScopedFileStore.LoadSource(local) = (%+v, %v, %v)", locSrc, ok, err)
	}
}

func TestEditFileRapidRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-file-read",
		"REQ-config-edit-includes",
		"REQ-config-edit-guarantee",
		"REQ-config-edit-abandon",
		"REQ-config-edit-publish",
		"REQ-config-edit-live",
	)

	dir := t.TempDir()
	rapid.Check(t, func(rt *rapid.T) {
		cfgPath := filepath.Join(dir, rapid.StringMatching(`cfg-[a-z0-9]{6}`).Draw(rt, "file"))
		defer func() { _ = os.Remove(cfgPath) }()

		sec := rapid.StringMatching(`[a-z][a-z0-9]{0,5}`).Draw(rt, "sec")
		name := rapid.StringMatching(`[a-z][a-z0-9]{0,5}`).Draw(rt, "name")
		val := rapid.StringMatching(`[a-zA-Z0-9 _.-]{0,20}`).Draw(rt, "val")
		k := config.MustNewKey(sec, "", name)

		changed, err := EditFile(context.Background(), cfgPath, EditOptions{}, config.EditOp{
			Kind:  config.EditSet,
			Key:   k,
			Value: val,
		})
		if err != nil || !changed {
			rt.Fatalf("EditFile Set(%v=%q): changed=%v err=%v", k, val, changed, err)
		}

		src, found, err := Load(context.Background(), cfgPath, config.ScopeLocal, false)
		if err != nil || !found || len(src.Entries) != 1 || src.Entries[0].Value != val {
			rt.Fatalf("LoadFile after EditFile: found=%v entries=%+v err=%v", found, src.Entries, err)
		}
	})
}

func TestEditFileCancelWithCleanupFailureReportsStorageFailure(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX directory 0555 permission check is not enforced on Windows or when running as root")
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config")
	ctx, cancel := context.WithCancel(context.Background())

	_, err := editFileWithHooks(ctx, cfgPath, EditOptions{}, editTestHooks{
		beforeCommit: func() {
			cancel()
			_ = os.Chmod(dir, 0o555)
		},
	}, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustNewKey("core", "", "bare"),
		Value: "true",
	})
	_ = os.Chmod(dir, 0o755)
	if !errors.Is(err, config.ErrStorageFailure) || !errors.Is(err, context.Canceled) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("EditFile(cancel+cleanup failure) = %v, want config.ErrStorageFailure wrapping context.Canceled and os.ErrPermission", err)
	}
	if errors.Is(err, lockfile.ErrStorageFailure) || errors.Is(err, lockfile.ErrLockHeld) {
		t.Fatalf("EditFile leaked lockfile sentinel: %v", err)
	}
}

func TestEditFileStaleCompanionPIDPreserved(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-lock-pid", "REQ-config-edit-lock", "REQ-config-edit-noop")

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config")
	pidPath := PIDCompanionLockPath(cfgPath)
	key := config.MustNewKey("core", "", "filemode")

	if err := os.WriteFile(pidPath, []byte("pid 88888\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	changed, err := EditFile(context.Background(), cfgPath, EditOptions{
		LockfilePID: true,
		PID:         4242,
	}, config.EditOp{
		Kind:  config.EditSet,
		Key:   key,
		Value: "true",
	})
	if err != nil || !changed {
		t.Fatalf("EditFile with stale ~pid.lock = (%v, %v), want (true, nil)", changed, err)
	}
	gotStale, err := os.ReadFile(pidPath)
	if err != nil || string(gotStale) != "pid 88888\n" {
		t.Fatalf("foreign ~pid.lock after commit = %q (%v), want %q", gotStale, err, "pid 88888\n")
	}

	changed, err = EditFile(context.Background(), cfgPath, EditOptions{
		LockfilePID: true,
		PID:         4243,
	}, config.EditOp{
		Kind:  config.EditSet,
		Key:   key,
		Value: "true",
	})
	if err != nil || changed {
		t.Fatalf("noop EditFile with stale ~pid.lock = (%v, %v), want (false, nil)", changed, err)
	}
	gotStale, err = os.ReadFile(pidPath)
	if err != nil || string(gotStale) != "pid 88888\n" {
		t.Fatalf("foreign ~pid.lock after noop = %q (%v), want %q", gotStale, err, "pid 88888\n")
	}
}

func TestEditFileNonCommitRollbackFailureReportsStorageFailure(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX directory 0555 permission check is not enforced on Windows or when running as root")
	}

	dir1 := t.TempDir()
	cfgPath1 := writeInternalTempConfigFile(t, dir1, "config", "[core]\n\tbare = false\n")
	changed, err := editFileWithHooks(context.Background(), cfgPath1, EditOptions{
		LockfilePID: true,
		PID:         5151,
	}, editTestHooks{
		afterLockAcquire: func() {
			_ = os.Chmod(dir1, 0o555)
		},
	}, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustNewKey("core", "", "bare"),
		Value: "false",
	})
	_ = os.Chmod(dir1, 0o755)
	if changed {
		t.Fatal("expected changed == false on no-op rollback failure")
	}
	if !errors.Is(err, config.ErrStorageFailure) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("noop rollback failure = %v, want config.ErrStorageFailure wrapping os.ErrPermission", err)
	}
	if errors.Is(err, lockfile.ErrStorageFailure) {
		t.Fatalf("EditFile leaked lockfile.ErrStorageFailure: %v", err)
	}

	dir2 := t.TempDir()
	cfgPath2 := filepath.Join(dir2, "config")
	_, err = editFileWithHooks(context.Background(), cfgPath2, EditOptions{}, editTestHooks{
		afterLockAcquire: func() {
			_ = os.Chmod(dir2, 0o555)
		},
	}, config.EditOp{
		Kind: config.EditUnset,
		Key:  config.MustNewKey("core", "", "missing"),
	})
	_ = os.Chmod(dir2, 0o755)
	if !errors.Is(err, config.ErrConflict) || !errors.Is(err, config.ErrStorageFailure) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("conflict+rollback failure = %v, want ErrConflict + config.ErrStorageFailure + os.ErrPermission", err)
	}
	if errors.Is(err, lockfile.ErrStorageFailure) {
		t.Fatalf("EditFile leaked lockfile.ErrStorageFailure: %v", err)
	}
}

type syncCancelLockedFile struct {
	filetree.FileLock
	cancel context.CancelFunc
}

func (l *syncCancelLockedFile) Sync() error {
	if err := l.FileLock.Sync(); err != nil {
		return err
	}
	l.cancel()
	return nil
}

type syncCancelTree struct {
	*filetree.MemTree
	cancel context.CancelFunc
}

func (t *syncCancelTree) LockFile(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
	lk, err := t.MemTree.LockFile(ctx, path, opts)
	if err != nil {
		return nil, err
	}
	return &syncCancelLockedFile{FileLock: lk, cancel: t.cancel}, nil
}

func TestEditTreeFilePreCommitCancellationAndScopedFileStoreCreateParents(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	memTree := filetree.NewMem(filetree.MemOptions{})
	cancelTree := &syncCancelTree{MemTree: memTree, cancel: cancel}

	changed, err := EditTreeFile(ctx, cancelTree, "config", "config", EditOptions{}, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustNewKey("core", "", "bare"),
		Value: "true",
	})
	if changed || !errors.Is(err, context.Canceled) {
		t.Fatalf("EditTreeFile pre-commit cancel = (%v, %v), want (false, context.Canceled)", changed, err)
	}
	if _, rErr := memTree.ReadFile(context.Background(), "config"); !errors.Is(rErr, filetree.ErrNoEntry) {
		t.Fatalf("canceled EditTreeFile published config: err=%v", rErr)
	}

	// ScopedFileStore honors explicit Edit.CreateParents == false while DefaultScopedFileStoreOptions() sets CreateParents == true.
	baseDir := t.TempDir()
	noParentOpts := ScopedFileStoreOptions{
		LocalPath: filepath.Join(baseDir, "missing-sub", "config"),
		Edit:      EditOptions{CreateParents: false},
	}
	noParentStore := NewScopedFileStore(noParentOpts)
	if _, sErr := noParentStore.Edit(context.Background(), config.ScopeLocal, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustNewKey("core", "", "bare"),
		Value: "true",
	}); !errors.Is(sErr, config.ErrStorageFailure) {
		t.Fatalf("ScopedFileStore(CreateParents=false) err = %v, want config.ErrStorageFailure", sErr)
	}

	defOpts := DefaultScopedFileStoreOptions()
	defOpts.LocalPath = filepath.Join(baseDir, "created-sub", "config")
	defStore := NewScopedFileStore(defOpts)
	if ch, sErr := defStore.Edit(context.Background(), config.ScopeLocal, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustNewKey("core", "", "bare"),
		Value: "true",
	}); sErr != nil || !ch {
		t.Fatalf("ScopedFileStore(DefaultScopedFileStoreOptions) = (%v, %v), want (true, nil)", ch, sErr)
	}
}

type pidOrderFileLock struct {
	filetree.FileLock
	afterPhase func(phase string)
}

func (l *pidOrderFileLock) Commit() error {
	err := l.FileLock.Commit()
	l.afterPhase("Commit")
	return err
}

func (l *pidOrderFileLock) Rollback() error {
	err := l.FileLock.Rollback()
	l.afterPhase("Rollback")
	return err
}

type pidOrderTree struct {
	*filetree.MemTree
	gotCompanionPID int
	commitErr       error
	afterPhase      func(phase string)
}

func (t *pidOrderTree) LockFile(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
	t.gotCompanionPID = opts.CompanionPID
	lk, err := t.MemTree.LockFile(ctx, path, opts)
	if err != nil {
		return nil, err
	}
	return &pidOrderFileLock{
		FileLock: errInjectingFileLock{FileLock: lk, commitErr: t.commitErr},
		afterPhase: func(phase string) {
			if t.afterPhase != nil {
				t.afterPhase(phase)
			}
		},
	}, nil
}

type errInjectingFileLock struct {
	filetree.FileLock
	commitErr error
}

func (l errInjectingFileLock) Commit() error {
	if l.commitErr != nil {
		_ = l.FileLock.Rollback()
		return l.commitErr
	}
	return l.FileLock.Commit()
}

func TestEditTreeFileCompanionPIDFencingAndOutcomeUnknownClassification(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	memTree := filetree.NewMem(filetree.MemOptions{})

	var commitChecked, rollbackChecked bool
	assertPIDGone := func(phase string) {
		if _, err := memTree.ReadFile(context.Background(), "config~pid.lock"); !errors.Is(err, filetree.ErrNoEntry) {
			t.Errorf("companion config~pid.lock survived %s (err=%v)", phase, err)
		}
		if phase == "Commit" {
			commitChecked = true
		} else if phase == "Rollback" {
			rollbackChecked = true
		}
	}
	wrapped := &pidOrderTree{MemTree: memTree, afterPhase: assertPIDGone}

	// 1. Commit path delegates CompanionPID to Tree.LockFile and unlinks ~pid.lock on Commit.
	changed, err := EditTreeFile(ctx, wrapped, "config", "config", EditOptions{
		LockfilePID: true,
		PID:         4242,
	}, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustNewKey("core", "", "bare"),
		Value: "false",
	})
	if err != nil || !changed || !commitChecked || wrapped.gotCompanionPID != 4242 {
		t.Fatalf("EditTreeFile(commit) = (%v, %v, commitChecked=%v, pid=%d)", changed, err, commitChecked, wrapped.gotCompanionPID)
	}

	// 2. Rollback (no-op edit) path unlinks ~pid.lock on Rollback.
	changedNoop, err := EditTreeFile(ctx, wrapped, "config", "config", EditOptions{
		LockfilePID: true,
		PID:         4242,
	}, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustNewKey("core", "", "bare"),
		Value: "false",
	})
	if err != nil || changedNoop || !rollbackChecked {
		t.Fatalf("EditTreeFile(rollback no-op) = (%v, %v, rollbackChecked=%v)", changedNoop, err, rollbackChecked)
	}

	// 3. Pre-existing foreign ~pid.lock is NOT overwritten or unlinked by EditTreeFile.
	if err := memTree.PublishFile(ctx, "foreign~pid.lock", []byte("pid 99999\n"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if ch, fErr := EditTreeFile(ctx, memTree, "foreign", "foreign", EditOptions{
		LockfilePID: true,
		PID:         4242,
	}, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustNewKey("core", "", "bare"),
		Value: "true",
	}); fErr != nil || !ch {
		t.Fatalf("EditTreeFile(with foreign ~pid.lock) = (%v, %v)", ch, fErr)
	}
	if kept, rErr := memTree.ReadFile(ctx, "foreign~pid.lock"); rErr != nil || string(kept) != "pid 99999\n" {
		t.Fatalf("foreign ~pid.lock altered: (%q, %v)", kept, rErr)
	}

	// 4. translateTreeLockError preserves OutcomeUnknownError.RenameCompleted == true via filetree.Classify.
	ouTree := &pidOrderTree{
		MemTree:   filetree.NewMem(filetree.MemOptions{}),
		commitErr: &filetree.OutcomeUnknownError{Path: "config", RenameCompleted: true, Err: errors.New("dir sync io")},
	}
	_, ouErr := EditTreeFile(ctx, ouTree, "config", "config", EditOptions{}, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustNewKey("core", "", "bare"),
		Value: "true",
	})
	var gotOU *OutcomeUnknownError
	if !errors.As(ouErr, &gotOU) || !gotOU.RenameCompleted {
		t.Fatalf("EditTreeFile(OutcomeUnknownError{RenameCompleted:true}) = %v (%+v), want RenameCompleted=true", ouErr, gotOU)
	}
}
