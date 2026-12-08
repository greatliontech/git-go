package gitdir

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
)

const (
	fetchHeadFileName = "FETCH_HEAD"
	fetchHeadLockName = "FETCH_HEAD.lock"
)

// FetchHeadWriteMode selects whether [WriteFetchHead] and [WriteFetchHeadTree]
// replace `FETCH_HEAD` whole or append rendered rows after existing bytes.
type FetchHeadWriteMode uint8

const (
	// FetchHeadReplace replaces `FETCH_HEAD` with the newly rendered rows.
	FetchHeadReplace FetchHeadWriteMode = 0
	// FetchHeadAppend appends the newly rendered rows after existing `FETCH_HEAD` bytes.
	FetchHeadAppend FetchHeadWriteMode = 1
)

// Valid reports whether m is a defined [FetchHeadWriteMode] constant.
func (m FetchHeadWriteMode) Valid() bool {
	return m <= FetchHeadAppend
}

// String returns "replace" or "append".
func (m FetchHeadWriteMode) String() string {
	switch m {
	case FetchHeadReplace:
		return "replace"
	case FetchHeadAppend:
		return "append"
	default:
		return fmt.Sprintf("FetchHeadWriteMode(%d)", m)
	}
}

// WriteFetchHeadOptions configures [WriteFetchHead] using plain scalar fields
// paired with [DefaultWriteFetchHeadOptions].
type WriteFetchHeadOptions struct {
	Mode        FetchHeadWriteMode
	Perm        fsio.SharedPerm
	LockTimeout time.Duration
	NoSyncDir   bool
}

// DefaultWriteFetchHeadOptions returns standard [WriteFetchHeadOptions]
// (`FetchHeadReplace`, process umask permissions, parent directory fsync enabled).
func DefaultWriteFetchHeadOptions() WriteFetchHeadOptions {
	return WriteFetchHeadOptions{}
}

// WriteFetchHeadTreeOptions configures [WriteFetchHeadTree] inside an already
// opened [filetree.Tree] (whose permission and directory-FD confinement
// policies are governed by the tree itself) using plain scalar fields paired
// with [DefaultWriteFetchHeadTreeOptions].
type WriteFetchHeadTreeOptions struct {
	Mode        FetchHeadWriteMode
	LockTimeout time.Duration
}

// DefaultWriteFetchHeadTreeOptions returns standard [WriteFetchHeadTreeOptions]
// (`FetchHeadReplace`, immediate lock acquisition).
func DefaultWriteFetchHeadTreeOptions() WriteFetchHeadTreeOptions {
	return WriteFetchHeadTreeOptions{}
}

func validateWriteFetchHeadTreeOptions(opts WriteFetchHeadTreeOptions) error {
	if !opts.Mode.Valid() {
		return &InvalidRepositoryInputError{
			Field:  "Mode",
			Value:  opts.Mode.String(),
			Reason: "unknown FetchHeadWriteMode",
		}
	}
	if opts.LockTimeout < 0 {
		return &InvalidRepositoryInputError{
			Field:  "LockTimeout",
			Value:  opts.LockTimeout.String(),
			Reason: "negative LockTimeout",
		}
	}
	return nil
}

func validateWriteFetchHeadOptions(path string, opts WriteFetchHeadOptions) error {
	if !opts.Mode.Valid() {
		return &InvalidRepositoryInputError{
			Path:   path,
			Field:  "Mode",
			Value:  opts.Mode.String(),
			Reason: "unknown FetchHeadWriteMode",
		}
	}
	if opts.LockTimeout < 0 {
		return &InvalidRepositoryInputError{
			Path:   path,
			Field:  "LockTimeout",
			Value:  opts.LockTimeout.String(),
			Reason: "negative LockTimeout",
		}
	}
	if opts.Perm.Kind > fsio.SharedPermExact || (opts.Perm.Kind == fsio.SharedPermExact && opts.Perm.Mode&^0o777 != 0) {
		return &InvalidRepositoryInputError{
			Path:   path,
			Field:  "Perm",
			Value:  fmt.Sprintf("%+v", opts.Perm),
			Reason: "invalid SharedPerm",
		}
	}
	return nil
}

// WriteFetchHeadTree publishes `FETCH_HEAD` atomically by rename inside a
// confined [filetree.Tree] rooted at a worktree's repository directory, either
// replacing any existing `FETCH_HEAD` whole (`FetchHeadReplace`) or appending
// the formatted `records` after existing `FETCH_HEAD` bytes (`FetchHeadAppend`)
// while holding an exclusive `FETCH_HEAD.lock` guard.
func WriteFetchHeadTree(
	ctx context.Context,
	tree filetree.Tree,
	records []transport.FetchHeadRecord,
	opts WriteFetchHeadTreeOptions,
) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in WriteFetchHeadTree is misuse")
	}
	if err := validateWriteFetchHeadTreeOptions(opts); err != nil {
		return err
	}
	if tree == nil {
		return &object.CapabilityUnavailableError{
			Capability: "filetree.Tree",
			Subject:    "gitdir.WriteFetchHeadTree",
		}
	}

	rendered, err := transport.FormatFetchHead(records)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if fi, lErr := tree.Lstat(ctx, fetchHeadFileName); lErr == nil && fi.Kind == filetree.KindDirectory {
		return &StorageFailureError{
			Path:  fetchHeadFileName,
			Op:    "lstat",
			Cause: errors.New("FETCH_HEAD is a directory"),
		}
	} else if lErr != nil && !errors.Is(lErr, filetree.ErrNoEntry) {
		return mapFetchHeadTreeErr(fetchHeadFileName, "lstat", lErr)
	}

	lk, err := tree.LockFile(ctx, fetchHeadFileName, filetree.LockOptions{
		WaitBound: opts.LockTimeout,
	})
	if err != nil {
		return mapFetchHeadTreeErr(fetchHeadLockName, "lock", err)
	}
	defer func() { _ = lk.Rollback() }()

	payload := rendered
	if opts.Mode == FetchHeadAppend {
		existing, rErr := tree.ReadFile(ctx, fetchHeadFileName)
		if rErr != nil && !errors.Is(rErr, filetree.ErrNoEntry) {
			return mapFetchHeadTreeErr(fetchHeadFileName, "read", rErr)
		}
		if len(existing) > 0 {
			combined := make([]byte, 0, len(existing)+len(rendered))
			combined = append(combined, existing...)
			combined = append(combined, rendered...)
			payload = combined
		}
	}

	if len(payload) > 0 {
		if _, wErr := lk.Write(payload); wErr != nil {
			return mapFetchHeadTreeErr(fetchHeadFileName, "write", wErr)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if cErr := lk.Commit(); cErr != nil {
		return mapFetchHeadTreeErr(fetchHeadFileName, "commit", cErr)
	}
	return nil
}

// WriteFetchHead publishes `<worktreeGitDir>/FETCH_HEAD` atomically by lockfile
// rename inside `worktreeGitDir`, either replacing the previous file whole or
// appending `records` after existing `FETCH_HEAD` bytes while holding
// `FETCH_HEAD.lock`.
func WriteFetchHead(
	ctx context.Context,
	worktreeGitDir string,
	records []transport.FetchHeadRecord,
	opts WriteFetchHeadOptions,
) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in WriteFetchHead is misuse")
	}
	if worktreeGitDir == "" || strings.IndexByte(worktreeGitDir, 0) >= 0 {
		return &InvalidRepositoryInputError{
			Path:   worktreeGitDir,
			Field:  "WorktreeGitDir",
			Reason: "WorktreeGitDir must be a non-empty path without NUL bytes",
		}
	}
	if err := validateWriteFetchHeadOptions(worktreeGitDir, opts); err != nil {
		return err
	}
	rendered, err := transport.FormatFetchHead(records)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	osTree, err := filetree.OpenOS(worktreeGitDir, filetree.OSOptions{
		Perm: opts.Perm,
	})
	if err != nil {
		return &StorageFailureError{
			Path:  worktreeGitDir,
			Op:    "open-worktree-gitdir",
			Cause: err,
		}
	}
	defer func() { _ = osTree.Close() }()

	hostTarget := filepath.Join(osTree.RootPath(), fetchHeadFileName)
	lk, err := lockfile.Acquire(ctx, hostTarget, lockfile.AcquireOptions{
		WaitBound: opts.LockTimeout,
		Perm:      opts.Perm,
		NoSyncDir: opts.NoSyncDir,
	})
	if err != nil {
		return mapGitdirMetadataLockErr(metadataLockErrSpec{
			targetPath: fetchHeadFileName,
			op:         "lock",
			uncertain:  []string{fetchHeadFileName},
		}, err)
	}
	defer func() { _ = lk.Rollback() }()

	payload := rendered
	if opts.Mode == FetchHeadAppend {
		existing, rErr := osTree.ReadFile(ctx, fetchHeadFileName)
		if rErr != nil && !errors.Is(rErr, filetree.ErrNoEntry) {
			return mapFetchHeadTreeErr(fetchHeadFileName, "read", rErr)
		}
		if len(existing) > 0 {
			combined := make([]byte, 0, len(existing)+len(rendered))
			combined = append(combined, existing...)
			combined = append(combined, rendered...)
			payload = combined
		}
	}

	if len(payload) > 0 {
		if _, wErr := lk.Write(payload); wErr != nil {
			return mapGitdirMetadataLockErr(metadataLockErrSpec{
				targetPath: fetchHeadFileName,
				op:         "write",
				uncertain:  []string{fetchHeadFileName},
			}, wErr)
		}
	}
	if cErr := lk.Commit(ctx); cErr != nil {
		return mapGitdirMetadataLockErr(metadataLockErrSpec{
			targetPath: fetchHeadFileName,
			op:         "commit",
			uncertain:  []string{fetchHeadFileName},
		}, cErr)
	}
	return nil
}

func mapFetchHeadTreeErr(path, op string, err error) error {
	c := filetree.Classify(err)
	switch c.Kind {
	case filetree.KindNone:
		return nil
	case filetree.KindCanceled:
		return c.CombinedCause()
	case filetree.KindOutsideRoot:
		return err
	case filetree.KindLockHeld:
		cause := err
		if c.CleanupErr != nil {
			cause = errors.Join(err, c.CleanupErr)
		}
		return &StorageFailureError{
			Path:  path,
			Op:    op,
			Cause: cause,
		}
	case filetree.KindOutcomeUnknown:
		return &OutcomeUnknownError{
			Path:      path,
			Op:        op,
			Uncertain: []string{fetchHeadFileName},
			Cause:     c.CombinedCause(),
		}
	default:
		if errors.Is(err, ErrStorageFailure) {
			return err
		}
		return &StorageFailureError{
			Path:  path,
			Op:    op,
			Cause: c.CombinedCause(),
		}
	}
}
