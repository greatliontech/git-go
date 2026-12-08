package wtfs_test

import (
	"context"
	"errors"
	"io"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/worktree"
)

type recordingTree struct {
	filetree.Tree
	writeStreamCalls   int
	publishStreamCalls int
	closeCalls         int
	injectErr          error
}

func (r *recordingTree) Close() error {
	r.closeCalls++
	return r.Tree.Close()
}

func (r *recordingTree) Lstat(ctx context.Context, path string) (filetree.EntryInfo, error) {
	if r.injectErr != nil {
		return filetree.EntryInfo{}, r.injectErr
	}
	return r.Tree.Lstat(ctx, path)
}

func (r *recordingTree) WriteStream(ctx context.Context, path string, src io.Reader, opts filetree.WriteOptions) error {
	r.writeStreamCalls++
	if r.injectErr != nil {
		return r.injectErr
	}
	return r.Tree.WriteStream(ctx, path, src, opts)
}

func (r *recordingTree) PublishStream(ctx context.Context, path string, src io.Reader, opts filetree.WriteOptions) error {
	r.publishStreamCalls++
	if r.injectErr != nil {
		return r.injectErr
	}
	return r.Tree.PublishStream(ctx, path, src, opts)
}

func classifyWorkspaceErr(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, worktree.ErrOutsideRoot):
		return "outside-root"
	case errors.Is(err, worktree.ErrNoEntry):
		return "no-entry"
	case errors.Is(err, worktree.ErrEntryExists):
		return "entry-exists"
	case errors.Is(err, worktree.ErrOutcomeUnknown):
		return "outcome-unknown"
	case errors.Is(err, worktree.ErrStorageFailure):
		return "storage-failure"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline-exceeded"
	default:
		return "other:" + err.Error()
	}
}
