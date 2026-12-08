package remotesync

import (
	"context"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/transport"
)

// DirectoryFetchHeadSinkOptions configures [NewDirectoryFetchHeadSink] using
// plain scalar fields paired with [DefaultDirectoryFetchHeadSinkOptions].
type DirectoryFetchHeadSinkOptions struct {
	WorktreeGitDir string
	Perm           fsio.SharedPerm
	NoSyncDir      bool
}

// DefaultDirectoryFetchHeadSinkOptions returns standard
// [DirectoryFetchHeadSinkOptions].
func DefaultDirectoryFetchHeadSinkOptions() DirectoryFetchHeadSinkOptions {
	return DirectoryFetchHeadSinkOptions{}
}

type directoryFetchHeadSink struct {
	opts DirectoryFetchHeadSinkOptions
}

// NewDirectoryFetchHeadSink returns a [FetchHeadSink] writing
// `<WorktreeGitDir>/FETCH_HEAD` atomically via [gitdir.WriteFetchHead].
func NewDirectoryFetchHeadSink(opts DirectoryFetchHeadSinkOptions) FetchHeadSink {
	return &directoryFetchHeadSink{opts: opts}
}

func (s *directoryFetchHeadSink) WriteFetchHead(
	ctx context.Context,
	records []transport.FetchHeadRecord,
	appendMode bool,
	waitBound time.Duration,
) error {
	wOpts := gitdir.DefaultWriteFetchHeadOptions()
	if appendMode {
		wOpts.Mode = gitdir.FetchHeadAppend
	} else {
		wOpts.Mode = gitdir.FetchHeadReplace
	}
	wOpts.Perm = s.opts.Perm
	wOpts.LockTimeout = waitBound
	wOpts.NoSyncDir = s.opts.NoSyncDir
	return gitdir.WriteFetchHead(ctx, s.opts.WorktreeGitDir, records, wOpts)
}
