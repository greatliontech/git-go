// Package worktree implements working-tree sessions over narrow object,
// reference, index, and confined workspace capabilities without requiring a
// host filesystem. Use a [Worktree] obtained from package repository or opened
// directly via [Open] or [OpenTreeSession] to inspect status, stage changes,
// switch branches, commit, merge, rebase, cherry-pick, apply patches, bisect,
// and stash. On-disk workspaces live in stores/worktree/fs, while
// [TreeWorkspace] runs in memory; for index-free tree merges and commit
// synthesis, use package merge.
//
// # Start Here
//
//   - [Worktree], [Open], and [OpenWithOptions]: open a worktree session over
//     an object store, reference store, [Workspace], and index store.
//   - [TreeWorkspace] and [OpenTreeSession]: run full worktree workflows
//     entirely in memory without touching the OS filesystem.
//   - [Worktree.Status], [Worktree.Add], [Worktree.PartialStage], and
//     [Worktree.Commit]: inspect working-tree status, stage file or hunk
//     changes, and record commits.
//   - [Worktree.Checkout], [Worktree.Switch], [Worktree.Reset], and
//     [Worktree.Restore]: materialize target trees, switch branches, and reset
//     or restore paths.
//   - [Worktree.Merge], [Worktree.Rebase], [Worktree.CherryPick], and
//     [Worktree.Revert]: run stateful multi-step operations with
//     [Worktree.Continue], [Worktree.Skip], [Worktree.Abort], and
//     [Worktree.OperationState].
//   - [Ignore], [Filter], and [StateSource]: plug in ignore rules (such as
//     rules/gitignore), clean/smudge filters (such as rules/filter or lfs), and
//     operation-state storage.
package worktree

import (
	"context"
	"io"
	"reflect"
	"strings"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
)

const maxWorkspaceUnwrapDepth = 64

// EntryKind classifies an entry observed in a [Workspace].
type EntryKind uint8

const (
	// KindRegular is a regular file.
	KindRegular EntryKind = iota + 1
	// KindDirectory is a directory.
	KindDirectory
	// KindSymlink is a symbolic link.
	KindSymlink
	// KindOther is any other non-regular, non-directory, non-symlink entry.
	KindOther
)

// String returns the canonical name of k.
func (k EntryKind) String() string {
	switch k {
	case KindRegular:
		return "regular"
	case KindDirectory:
		return "directory"
	case KindSymlink:
		return "symlink"
	case KindOther:
		return "other"
	default:
		return "unknown"
	}
}

// WorkspaceProperties describes the capabilities and filesystem semantics of a
// [Workspace].
type WorkspaceProperties struct {
	SupportsSymlinks   bool
	SupportsExecutable bool
	CaseInsensitive    bool
	UnicodePrecomposed bool
	HasStatIdentity    bool
}

// WriteOptions configures file creation or replacement in [Workspace.WriteFile].
//
// When ModTime is non-zero (`!ModTime.IsZero()`), the workspace entry's
// modification time is set to ModTime.
type WriteOptions struct {
	CreateOnly    bool
	Executable    bool
	ReadOnly      bool
	CreateParents bool
	ModTime       time.Time
}

// DefaultWriteOptions returns zero-value [WriteOptions].
func DefaultWriteOptions() WriteOptions { return WriteOptions{} }

// WorkspaceEntry describes a single entry inspected or listed in a [Workspace].
type WorkspaceEntry struct {
	Name       string
	Path       string
	Kind       EntryKind
	Executable bool
	ReadOnly   bool
	Size       uint64
	ModTime    time.Time
	HasModTime bool
	Stat       index.ObservedStat
	ContentID  object.ID
}

// Workspace is the confined working-tree capability contract through which a
// [Worktree] inspects and mutates working files.
type Workspace interface {
	Properties() WorkspaceProperties
	Lstat(ctx context.Context, path string) (WorkspaceEntry, error)
	Open(ctx context.Context, path string) (io.ReadCloser, error)
	ReadFile(ctx context.Context, path string) ([]byte, error)
	Readlink(ctx context.Context, path string) (string, error)
	ReadDir(ctx context.Context, path string) ([]WorkspaceEntry, error)
	WriteFile(ctx context.Context, path string, r io.Reader, opts WriteOptions) error
	PutSymlink(ctx context.Context, path, target string, replace bool) error
	MkdirAll(ctx context.Context, path string) error
	Remove(ctx context.Context, path string) error
}

// WorkspaceRenamer is an optional single-method capability implemented by
// [Workspace] realizations ([*TreeWorkspace] and
// [github.com/greatliontech/git-go/stores/worktree/fs.Workspace]) that support
// confined atomic file, symbolic-link, and directory renames.
type WorkspaceRenamer interface {
	Rename(ctx context.Context, srcPath, dstPath string, replace bool) error
}

// WorkspaceRenameChecker is optionally implemented alongside [WorkspaceRenamer]
// by delegating workspaces whose rename support depends on an optional
// capability of an underlying tree.
type WorkspaceRenameChecker interface {
	CanRename() bool
}

// WorkspaceUnwrapper is implemented by [Workspace] decorators to expose the
// immediate underlying [Workspace] for capability discovery.
type WorkspaceUnwrapper interface {
	UnwrapWorkspace() Workspace
}

// UnwrapWorkspace returns the immediate underlying [Workspace] if ws implements
// [WorkspaceUnwrapper], or nil otherwise.
func UnwrapWorkspace(ws any) Workspace {
	if u, ok := ws.(WorkspaceUnwrapper); ok && u != nil {
		return u.UnwrapWorkspace()
	}
	return nil
}

var workspaceRenamerType = reflect.TypeFor[WorkspaceRenamer]()

// UnwrapWorkspaceAs walks the [WorkspaceUnwrapper] chain starting at ws and
// returns the first layer assignable to T (skipping any layer whose
// [WorkspaceRenameChecker] reports CanRename() == false when T is an interface
// implementing [WorkspaceRenamer]).
func UnwrapWorkspaceAs[T any](ws any) (T, bool) {
	var zero T
	if ws == nil {
		return zero, false
	}
	t := reflect.TypeFor[T]()
	wantRenamer := t.Kind() == reflect.Interface && t.Implements(workspaceRenamerType)
	cur := ws
	for depth := 0; cur != nil && depth <= maxWorkspaceUnwrapDepth; depth++ {
		if wantRenamer {
			if chk, hasChk := cur.(WorkspaceRenameChecker); hasChk && !chk.CanRename() {
				next := UnwrapWorkspace(cur)
				if next == nil {
					return zero, false
				}
				cur = next
				continue
			}
		}
		if matched, ok := cur.(T); ok {
			return matched, true
		}
		next := UnwrapWorkspace(cur)
		if next == nil {
			return zero, false
		}
		cur = next
	}
	return zero, false
}

// ResolveWorkspaceRenamer walks the [WorkspaceUnwrapper] chain starting at ws
// and returns the first [WorkspaceRenamer] whose optional
// [WorkspaceRenameChecker] (if implemented) reports CanRename() == true.
func ResolveWorkspaceRenamer(ws Workspace) (WorkspaceRenamer, bool) {
	return UnwrapWorkspaceAs[WorkspaceRenamer](ws)
}

// ValidatePath validates a slash-separated workspace-relative path, admitting
// "" only when allowRoot is true and rejecting leading or trailing '/', empty
// "//" components, "." or ".." components, and NUL bytes with [*WorkspaceError]
// of kind [ErrOutsideRoot].
func ValidatePath(path string, allowRoot bool) error {
	if path == "" {
		if allowRoot {
			return nil
		}
		return &WorkspaceError{Kind: ErrOutsideRoot, Path: path}
	}
	if strings.IndexByte(path, 0) >= 0 {
		return &WorkspaceError{Kind: ErrOutsideRoot, Path: path}
	}
	segStart := 0
	for i := 0; i <= len(path); i++ {
		if i == len(path) || path[i] == '/' {
			seg := path[segStart:i]
			if seg == "" || seg == "." || seg == ".." {
				return &WorkspaceError{Kind: ErrOutsideRoot, Path: path}
			}
			segStart = i + 1
		}
	}
	return nil
}

func splitValidatedPath(path string, allowRoot bool) ([]string, error) {
	if err := ValidatePath(path, allowRoot); err != nil {
		return nil, err
	}
	if path == "" {
		return nil, nil
	}
	return strings.Split(path, "/"), nil
}
