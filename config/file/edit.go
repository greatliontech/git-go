package file

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
)

// PIDCompanionLockPath returns the companion PID lockfile path
// (<targetPath>~pid.lock) used when core.lockfilePid is enabled.
func PIDCompanionLockPath(targetPath string) string {
	if p, ok := lockfile.CompanionLockPath(lockfile.LockPath(targetPath)); ok {
		return p
	}
	return targetPath + "~pid.lock"
}

// EditOptions configures atomic lockfile editing of a configuration file.
type EditOptions struct {
	// Scope is the configuration scope stamped on the file's Origin during edit
	// diagnostics. When ScopeUnknown, ScopeLocal is used.
	Scope config.Scope
	// WaitBound is the finite nonnegative lock acquisition timeout. Zero means a
	// single immediate attempt; negative values are rejected with
	// config.ErrInvalidConfig.
	WaitBound time.Duration
	// LockfilePID, when true, accompanies <target>.lock with a best-effort
	// exclusive <target>~pid.lock file holding "pid <decimal>\n" and removes it
	// (when owned) when the lock is released.
	LockfilePID bool
	// PID is the positive process ID written to <target>~pid.lock when
	// LockfilePID is true. Callers enabling LockfilePID must supply a positive
	// PID (non-positive values are rejected with config.ErrInvalidConfig).
	PID int
	// Perm controls shared repository permissions on the lock and published file.
	Perm fsio.SharedPerm
	// BaseMode is the base file permission mode before Perm calculation (defaults
	// to 0o666 when 0).
	BaseMode os.FileMode
	// CreateParents creates missing parent directories before acquiring the lock.
	CreateParents bool
}

// DefaultEditOptions returns zero-initialized [EditOptions].
func DefaultEditOptions() EditOptions {
	return EditOptions{}
}

type editTestHooks struct {
	afterLockAcquire func()
	beforeCommit     func()
}

// EditFile atomically applies [config.EditOp] mutations (including optional
// inline comments and raw section/variable casing) to the configuration file at
// targetPath under <targetPath>.lock.
//
// It returns changed == true when targetPath was created or modified on disk,
// or changed == false when the edit was a no-op and left targetPath untouched.
func EditFile(ctx context.Context, targetPath string, opts EditOptions, ops ...config.EditOp) (changed bool, retErr error) {
	if ctx == nil {
		panic("config/file: nil context.Context in EditFile is misuse")
	}
	return editFileWithHooks(ctx, targetPath, opts, editTestHooks{}, ops...)
}

func editFileWithHooks(ctx context.Context, targetPath string, opts EditOptions, hooks editTestHooks, ops ...config.EditOp) (changed bool, retErr error) {
	// Step 1: Validate caller keys, section names, selectors, values, and options
	// before checking cancellation or touching storage.
	for _, op := range ops {
		if err := config.ValidateEditOp(op); err != nil {
			return false, err
		}
	}
	if opts.WaitBound < 0 {
		return false, &config.InvalidEditError{
			Reason: fmt.Sprintf("negative lock wait bound %v", opts.WaitBound),
		}
	}
	if opts.LockfilePID && opts.PID <= 0 {
		return false, &config.InvalidEditError{
			Reason: fmt.Sprintf("non-positive PID %d with LockfilePID enabled", opts.PID),
		}
	}
	if targetPath == "" {
		return false, &config.StorageFailureError{
			Path: targetPath,
			Op:   "validate-target",
			Err:  os.ErrInvalid,
		}
	}

	// Step 2: Check already-raised cancellation before lock/storage access.
	if err := ctx.Err(); err != nil {
		return false, err
	}

	scope := cmp.Or(opts.Scope, config.ScopeLocal)
	origin := config.Origin{
		Scope: scope,
		Kind:  config.OriginKindFile,
		Name:  targetPath,
	}

	var companionPID int
	if opts.LockfilePID {
		companionPID = opts.PID
	}

	// Step 3: Exclusively acquire <targetPath>.lock (and optional best-effort
	// <targetPath>~pid.lock companion) before reading the direct entries to change.
	lock, err := lockfile.Acquire(ctx, targetPath, lockfile.AcquireOptions{
		WaitBound:     opts.WaitBound,
		Perm:          opts.Perm,
		BaseMode:      opts.BaseMode,
		CreateParents: opts.CreateParents,
		CompanionPID:  companionPID,
	})
	if err != nil {
		return false, translateLockfileError(targetPath, origin, err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if rbErr := lock.Rollback(); rbErr != nil {
			mappedRbErr := translateLockfileError(targetPath, origin, rbErr)
			if retErr != nil {
				retErr = errors.Join(retErr, mappedRbErr)
			} else {
				changed = false
				retErr = mappedRbErr
			}
		}
	}()

	if hooks.afterLockAcquire != nil {
		hooks.afterLockAcquire()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	if len(ops) == 0 {
		return false, nil
	}

	// Step 4: Read current bytes of targetPath from a single opened file descriptor
	// (or treat as empty if absent).
	currentBytes, existed, err := readTargetBytesUnderLock(targetPath, origin)
	if err != nil {
		return false, err
	}

	// Step 5: Apply each EditOp in sequence to the raw bytes (direct entries only,
	// never following includes).
	updatedBytes := currentBytes
	for _, op := range ops {
		nextBytes, editErr := config.EditBytesContext(ctx, updatedBytes, origin, op)
		if editErr != nil {
			return false, editErr
		}
		updatedBytes = nextBytes
	}

	// Step 6: If the edit produced identical bytes on an existing file, leave the
	// target unchanged and remove only our lock.
	if existed && bytes.Equal(currentBytes, updatedBytes) {
		return false, nil
	}

	// Step 7: Write complete replacement bytes to <targetPath>.lock, sync,
	// atomically rename over targetPath, and sync containing directory.
	if _, err := lock.Write(updatedBytes); err != nil {
		return false, translateLockfileError(targetPath, origin, err)
	}
	if hooks.beforeCommit != nil {
		hooks.beforeCommit()
	}
	committed = true
	if err := lock.Commit(ctx); err != nil {
		return false, translateLockfileError(targetPath, origin, err)
	}
	return true, nil
}

// EditTreeFile atomically applies backend-agnostic [config.EditOp] mutations to
// relPath within a confined [filetree.Tree] under `<relPath>.lock`, symmetric
// with [LoadTreeFile].
func EditTreeFile(
	ctx context.Context,
	tree filetree.Tree,
	relPath string,
	originName string,
	opts EditOptions,
	ops ...config.EditOp,
) (changed bool, retErr error) {
	if ctx == nil {
		panic("config/file: nil context.Context in EditTreeFile is misuse")
	}
	if tree == nil {
		panic("config/file: nil filetree.Tree in EditTreeFile is misuse")
	}
	for _, op := range ops {
		if err := config.ValidateEditOp(op); err != nil {
			return false, err
		}
	}
	if opts.WaitBound < 0 {
		return false, &config.InvalidEditError{
			Reason: fmt.Sprintf("negative lock wait bound %v", opts.WaitBound),
		}
	}
	if opts.LockfilePID && opts.PID <= 0 {
		return false, &config.InvalidEditError{
			Reason: fmt.Sprintf("non-positive PID %d with LockfilePID enabled", opts.PID),
		}
	}
	if relPath == "" {
		return false, &config.StorageFailureError{
			Path: relPath,
			Op:   "validate-target",
			Err:  os.ErrInvalid,
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	effOriginName := cmp.Or(originName, relPath)
	scope := cmp.Or(opts.Scope, config.ScopeLocal)
	origin := config.Origin{
		Scope: scope,
		Kind:  config.OriginKindFile,
		Name:  effOriginName,
	}

	companionPID := 0
	if opts.LockfilePID {
		companionPID = opts.PID
	}
	lk, err := tree.LockFile(ctx, relPath, filetree.LockOptions{
		WriteOptions: filetree.WriteOptions{
			CreateParents: opts.CreateParents,
			OwnerOnly:     opts.BaseMode != 0 && opts.BaseMode&0o077 == 0,
		},
		WaitBound:    opts.WaitBound,
		CompanionPID: companionPID,
	})
	if err != nil {
		return false, translateTreeLockError(effOriginName, origin, "lock", err)
	}

	committed := false
	defer func() {
		if !committed {
			if rbErr := lk.Rollback(); rbErr != nil {
				mappedRbErr := translateTreeLockError(effOriginName, origin, "rollback", rbErr)
				if retErr != nil {
					retErr = errors.Join(retErr, mappedRbErr)
				} else {
					changed = false
					retErr = mappedRbErr
				}
			}
		}
	}()

	if err := ctx.Err(); err != nil {
		return false, err
	}
	if len(ops) == 0 {
		return false, nil
	}

	var currentBytes []byte
	existed := false
	rc, openErr := tree.Open(ctx, relPath)
	if openErr != nil {
		if errors.Is(openErr, context.Canceled) || errors.Is(openErr, context.DeadlineExceeded) {
			return false, openErr
		}
		if !errors.Is(openErr, filetree.ErrNoEntry) {
			return false, translateTreeLockError(effOriginName, origin, "open", openErr)
		}
	} else {
		existed = true
		data, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil {
			if errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) {
				return false, rErr
			}
			return false, translateTreeLockError(effOriginName, origin, "read", rErr)
		}
		currentBytes = data
	}

	updatedBytes := currentBytes
	for _, op := range ops {
		nextBytes, editErr := config.EditBytesContext(ctx, updatedBytes, origin, op)
		if editErr != nil {
			return false, editErr
		}
		updatedBytes = nextBytes
	}

	if existed && bytes.Equal(currentBytes, updatedBytes) {
		return false, nil
	}

	if _, err := lk.Write(updatedBytes); err != nil {
		return false, translateTreeLockError(effOriginName, origin, "write", err)
	}
	if err := lk.Sync(); err != nil {
		return false, translateTreeLockError(effOriginName, origin, "sync", err)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	committed = true
	if err := lk.Commit(); err != nil {
		return false, translateTreeLockError(effOriginName, origin, "commit", err)
	}
	return true, nil
}

// ScopedFileStoreOptions configures a [ScopedFileStore] mapping [config.Scope]
// values to configuration file paths on the host filesystem.
type ScopedFileStoreOptions struct {
	SystemPath   string
	GlobalPath   string
	LocalPath    string
	WorktreePath string
	Edit         EditOptions
}

// DefaultScopedFileStoreOptions returns default [ScopedFileStoreOptions] with
// parent-directory creation enabled for [ScopedFileStore.Edit].
func DefaultScopedFileStoreOptions() ScopedFileStoreOptions {
	return ScopedFileStoreOptions{
		Edit: EditOptions{
			CreateParents: true,
		},
	}
}

// ScopedFileStore implements [config.SourceLoader] and [config.Editor] over
// scope-mapped `.gitconfig` files using [Load] and [EditFile].
type ScopedFileStore struct {
	opts ScopedFileStoreOptions
}

var (
	_ config.SourceLoader = (*ScopedFileStore)(nil)
	_ config.Editor       = (*ScopedFileStore)(nil)
)

// NewScopedFileStore constructs a [*ScopedFileStore].
func NewScopedFileStore(opts ScopedFileStoreOptions) *ScopedFileStore {
	return &ScopedFileStore{opts: opts}
}

func (s *ScopedFileStore) pathForScope(scope config.Scope) string {
	if s == nil {
		return ""
	}
	switch scope {
	case config.ScopeSystem:
		return s.opts.SystemPath
	case config.ScopeGlobal:
		return s.opts.GlobalPath
	case config.ScopeWorktree:
		return s.opts.WorktreePath
	case config.ScopeLocal, config.ScopeUnknown:
		return s.opts.LocalPath
	default:
		return ""
	}
}

// LoadSource implements [config.SourceLoader].
func (s *ScopedFileStore) LoadSource(ctx context.Context, scope config.Scope) (config.Source, bool, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in ScopedFileStore.LoadSource is misuse")
	}
	effScope := cmp.Or(scope, config.ScopeLocal)
	p := s.pathForScope(effScope)
	if p == "" {
		if err := ctx.Err(); err != nil {
			return config.Source{}, false, err
		}
		return config.Source{Origin: config.Origin{Scope: effScope, Kind: config.OriginKindFile}}, false, nil
	}
	return Load(ctx, p, effScope, true)
}

// Edit implements [config.Editor].
func (s *ScopedFileStore) Edit(ctx context.Context, scope config.Scope, ops ...config.EditOp) (bool, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in ScopedFileStore.Edit is misuse")
	}
	for _, op := range ops {
		if err := config.ValidateEditOp(op); err != nil {
			return false, err
		}
	}
	effScope := cmp.Or(scope, config.ScopeLocal)
	p := s.pathForScope(effScope)
	if p == "" {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return false, &config.StorageFailureError{
			Op:  "validate-target",
			Err: fmt.Errorf("no file path configured for scope %s", effScope),
		}
	}
	editOpts := s.opts.Edit
	editOpts.Scope = effScope
	return EditFile(ctx, p, editOpts, ops...)
}

func readTargetBytesUnderLock(targetPath string, origin config.Origin) ([]byte, bool, error) {
	_, data, err := fsio.ReadRegular(targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, &config.StorageFailureError{
			Path:   targetPath,
			Origin: origin,
			Op:     "read",
			Err:    err,
		}
	}
	return data, true, nil
}

func translateLockfileError(targetPath string, origin config.Origin, err error) error {
	c := lockfile.Classify(err)
	switch c.Kind {
	case lockfile.KindNone:
		return nil
	case lockfile.KindCanceled:
		return c.Cause
	case lockfile.KindLockHeld:
		return &LockHeldError{
			Path: cmp.Or(c.Path, lockfile.LockPath(targetPath)),
			Err:  c.Cause,
		}
	case lockfile.KindOutcomeUnknown:
		return &OutcomeUnknownError{
			Path:            cmp.Or(c.Path, targetPath),
			RenameCompleted: c.RenameCompleted,
			Err:             c.CombinedCause(),
		}
	default:
		return &config.StorageFailureError{
			Path:   targetPath,
			Origin: origin,
			Op:     cmp.Or(c.Op, "lockfile"),
			Err:    c.CombinedCause(),
		}
	}
}

func translateTreeLockError(originName string, origin config.Origin, op string, err error) error {
	c := filetree.Classify(err)
	switch c.Kind {
	case filetree.KindNone:
		return nil
	case filetree.KindCanceled:
		return c.Cause
	case filetree.KindLockHeld:
		return &LockHeldError{
			Path: cmp.Or(c.Path, lockfile.LockPath(originName)),
			Err:  c.Cause,
		}
	case filetree.KindOutcomeUnknown:
		return &OutcomeUnknownError{
			Path:            originName,
			RenameCompleted: c.RenameCompleted,
			Err:             c.CombinedCause(),
		}
	default:
		return &config.StorageFailureError{
			Path:   originName,
			Origin: origin,
			Op:     cmp.Or(op, c.Op),
			Err:    cmp.Or(c.CombinedCause(), err),
		}
	}
}
