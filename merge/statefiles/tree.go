package statefiles

import (
	"context"
	"io"
	"time"
)

// EntryKind classifies a directory entry observed in a [StateTree].
type EntryKind uint8

const (
	// EntryRegular denotes a regular file.
	EntryRegular EntryKind = 1
	// EntryDir denotes a directory.
	EntryDir EntryKind = 2
	// EntrySymlink denotes a symbolic link.
	EntrySymlink EntryKind = 3
	// EntryOther denotes a special file (FIFO, socket, or device node).
	EntryOther EntryKind = 4
)

// Valid reports whether k is one of the defined [EntryKind] values.
func (k EntryKind) Valid() bool {
	return k >= EntryRegular && k <= EntryOther
}

// String returns the human-readable name of k.
func (k EntryKind) String() string {
	switch k {
	case EntryRegular:
		return "regular"
	case EntryDir:
		return "dir"
	case EntrySymlink:
		return "symlink"
	case EntryOther:
		return "other"
	default:
		return "unknown"
	}
}

// EntryInfo describes metadata for a single entry inside a [StateTree].
type EntryInfo struct {
	Name string
	Kind EntryKind
	Size int64
}

// StateTree provides read-only relative-path access to a worktree's repository
// directory without coupling Tier 1 codecs to host filesystem packages.
//
// Implementations must return an error matching [ErrNoEntry] via [errors.Is]
// when path does not exist, and [ErrOutsideRoot] when path escapes the tree's
// confining root.
type StateTree interface {
	Lstat(ctx context.Context, path string) (EntryInfo, error)
	ReadFile(ctx context.Context, path string) ([]byte, error)
	ReadDir(ctx context.Context, path string) ([]EntryInfo, error)
}

// StateLock represents an exclusively held `<targetPath>.lock` staged writer
// inside a [WritableStateTree].
type StateLock interface {
	Write(p []byte) (int, error)
	Commit(ctx context.Context) error
	Rollback() error
}

// WritableStateTree extends [StateTree] with atomic file publication, exclusive
// `.lock` acquisition, directory creation, removal, and directory sync over a
// worktree's repository directory without coupling Tier 1 codecs to OS
// packages.
type WritableStateTree interface {
	StateTree
	WriteFileAtomic(ctx context.Context, path string, data []byte) error
	AcquireLock(ctx context.Context, targetPath string, waitBound time.Duration) (StateLock, error)
	MkdirAll(ctx context.Context, path string) error
	RemoveFile(ctx context.Context, path string) error
	RemoveDirAll(ctx context.Context, path string) error
	SyncDir(ctx context.Context, path string) error
}

// WritableStateTreeOpener is the narrow capability interface implemented by
// [github.com/greatliontech/git-go/worktree.StateSource] providers that support
// atomic native state-file updates and `.lock` exclusion over the worktree's
// repository directory.
//
// Callers must invoke Close on the returned [io.Closer] when non-nil once the
// state-file operation finishes.
type WritableStateTreeOpener interface {
	OpenWritableStateTree(ctx context.Context) (WritableStateTree, io.Closer, error)
}
