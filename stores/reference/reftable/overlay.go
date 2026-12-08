package refreftable

import (
	"context"

	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
)

// ApplyOverlayBatch executes batch across a linked-worktree private reftable
// stack and a repository-wide shared reftable stack, holding both stack locks in
// deterministic path order while publishing each stack's table atomically and
// sequencing cross-stack updates to avoid intermediate prefix conflicts.
func ApplyOverlayBatch(
	ctx context.Context,
	priv, shared *Store,
	isPrivate func(string) bool,
	validator reference.Validator,
	batch reference.Batch,
) (reference.BatchResult, error) {
	if ctx == nil {
		panic("refreftable: nil context.Context in ApplyOverlayBatch is misuse")
	}
	if shared == nil {
		panic("refreftable: nil shared Store in ApplyOverlayBatch is misuse")
	}
	var privStack *reftable.StackStore
	if priv != nil {
		privStack = priv.stack
	}
	return reftable.ApplyOverlayBatch(ctx, privStack, shared.stack, isPrivate, validator, batch)
}

// ApplyOverlayBatchWithLog executes a reflog-aware batch across a
// linked-worktree private reftable stack and a repository-wide shared reftable
// stack, holding both stack locks in deterministic path order while publishing
// each stack's table atomically and sequencing cross-stack updates to avoid
// intermediate prefix conflicts.
func ApplyOverlayBatchWithLog(
	ctx context.Context,
	priv, shared *Store,
	isPrivate func(string) bool,
	validator reference.Validator,
	batch reflog.Batch,
) (reflog.BatchResult, error) {
	if ctx == nil {
		panic("refreftable: nil context.Context in ApplyOverlayBatchWithLog is misuse")
	}
	if shared == nil {
		panic("refreftable: nil shared Store in ApplyOverlayBatchWithLog is misuse")
	}
	var privStack *reftable.StackStore
	if priv != nil {
		privStack = priv.stack
	}
	return reftable.ApplyOverlayBatchWithLog(ctx, privStack, shared.stack, isPrivate, validator, batch)
}
