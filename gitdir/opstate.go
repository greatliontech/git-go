package gitdir

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
)

// OperationStateOptions configures [NewStateSource] and [ReadOperationState].
//
// When Format is FormatUnset and refs implements [object.Formatter], the hash
// format is inferred from refs.
type OperationStateOptions struct {
	Format object.Format
}

// DefaultOperationStateOptions returns [OperationStateOptions] configured for
// SHA-1 repositories.
func DefaultOperationStateOptions() OperationStateOptions {
	return OperationStateOptions{
		Format: object.SHA1,
	}
}

// NewStateSource returns a [worktree.StateSource] reading native operation
// state from tree (rooted at the worktree's repository directory) and refs. It
// panics if tree is nil.
func NewStateSource(tree filetree.Reader, refs reference.Reader, opts OperationStateOptions) worktree.StateSource {
	if tree == nil {
		panic("gitdir: nil filetree.Reader in NewStateSource is misuse")
	}
	return worktree.StateSourceFunc(func(ctx context.Context) (worktree.OperationSummary, error) {
		return ReadOperationState(ctx, tree, refs, opts)
	})
}

// ReadOperationState reads and decodes native per-worktree operation state from
// tree (rooted at the worktree's repository directory) and refs via
// [worktree.ReadNativeSummary], projecting the result into a
// [worktree.OperationSummary] whose Native field holds `*statefiles.State`.
func ReadOperationState(ctx context.Context, tree filetree.Reader, refs reference.Reader, opts OperationStateOptions) (worktree.OperationSummary, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in ReadOperationState is misuse")
	}
	if tree == nil {
		return worktree.OperationSummary{}, &statefiles.InvalidOptionsError{
			Field:  "Tree",
			Reason: "nil filetree.Reader",
		}
	}
	return worktree.ReadNativeSummary(ctx, filetreeStateAdapter{tree: tree}, refs, opts.Format)
}

type filetreeStateAdapter struct {
	tree filetree.Reader
}

var _ statefiles.StateTree = filetreeStateAdapter{}

func mapFiletreeEntryKind(k filetree.EntryKind) statefiles.EntryKind {
	switch k {
	case filetree.KindRegular:
		return statefiles.EntryRegular
	case filetree.KindDirectory:
		return statefiles.EntryDir
	case filetree.KindSymlink:
		return statefiles.EntrySymlink
	default:
		return statefiles.EntryOther
	}
}

func mapFiletreeEntryInfo(fi filetree.EntryInfo) statefiles.EntryInfo {
	var sz int64
	if fi.Size <= math.MaxInt64 {
		sz = int64(fi.Size)
	} else {
		sz = math.MaxInt64
	}
	return statefiles.EntryInfo{
		Name: fi.Name,
		Kind: mapFiletreeEntryKind(fi.Kind),
		Size: sz,
	}
}

func mapFiletreeReadErr(path, op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, filetree.ErrNoEntry) {
		return fmt.Errorf("%w: %w", statefiles.ErrNoEntry, err)
	}
	if errors.Is(err, filetree.ErrOutsideRoot) {
		return &statefiles.OutsideRootError{
			Path:  path,
			Op:    op,
			Cause: err,
		}
	}
	return &statefiles.StorageFailureError{
		Path:  path,
		Op:    op,
		Cause: err,
	}
}

func (a filetreeStateAdapter) Lstat(ctx context.Context, path string) (statefiles.EntryInfo, error) {
	fi, err := a.tree.Lstat(ctx, path)
	if err != nil {
		return statefiles.EntryInfo{}, mapFiletreeReadErr(path, "lstat", err)
	}
	return mapFiletreeEntryInfo(fi), nil
}

func (a filetreeStateAdapter) ReadFile(ctx context.Context, path string) ([]byte, error) {
	data, err := a.tree.ReadFile(ctx, path)
	if err != nil {
		return nil, mapFiletreeReadErr(path, "read", err)
	}
	return data, nil
}

func (a filetreeStateAdapter) ReadDir(ctx context.Context, path string) ([]statefiles.EntryInfo, error) {
	entries, err := a.tree.ReadDir(ctx, path)
	if err != nil {
		return nil, mapFiletreeReadErr(path, "readdir", err)
	}
	out := make([]statefiles.EntryInfo, len(entries))
	for i, ent := range entries {
		out[i] = mapFiletreeEntryInfo(ent)
	}
	return out, nil
}
