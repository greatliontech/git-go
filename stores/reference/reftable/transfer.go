package refreftable

import (
	"context"

	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
)

// TransferOptions configures optional worktree-composition hooks for
// [Store.Transfer].
type TransferOptions struct {
	// DestStore is the stack receiving req.Destination when transferring across
	// linked-worktree and common stacks. Nil defaults to s.
	DestStore *Store
	// SymrefStore is the stack holding the view's RetargetSymref when routed to
	// a separate linked-worktree stack. Nil defaults to s.
	SymrefStore *Store
	// OtherViewStore supplies the sibling stack in a linked-worktree view when
	// Source and Destination live in the same stack so prefix conflicts against
	// the sibling stack are checked under coordinated stack locks.
	OtherViewStore *Store
}

// DefaultTransferOptions returns standard [TransferOptions].
func DefaultTransferOptions() TransferOptions {
	return TransferOptions{}
}

// TransferHistory renames or copies a direct reference together with its history
// in s (implementing [reflog.Store]).
func (s *Store) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	return s.stack.TransferHistory(ctx, req)
}

// Transfer renames or copies a direct reference together with its surviving log
// records, publishing native two-index rename or one-index copy tables and
// ordered RetargetSymref retargeting when configured.
func (s *Store) Transfer(ctx context.Context, req reflog.TransferRequest, opts TransferOptions) (reflog.Result, error) {
	var stackOpts reftable.StackTransferOptions
	if opts.DestStore != nil {
		stackOpts.DestStore = opts.DestStore.stack
	}
	if opts.SymrefStore != nil {
		stackOpts.SymrefStore = opts.SymrefStore.stack
	}
	if opts.OtherViewStore != nil {
		stackOpts.OtherViewStore = opts.OtherViewStore.stack
	}
	return s.stack.Transfer(ctx, req, stackOpts)
}
