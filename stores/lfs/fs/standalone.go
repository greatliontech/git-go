package lfsfs

import (
	"context"
	"io"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// DefaultGitSubdir is the standard LFS storage subdirectory name (`"lfs"`)
// beneath a Git repository's common directory.
const DefaultGitSubdir = "lfs"

// StandaloneDirResolver resolves a validated local-path or `file://` target to
// its authorized LFS payload storage directory path without coupling
// `stores/lfs/fs` to `.git` directory layout packages.
//
// `*gitdir.StandaloneSubdirResolver` satisfies StandaloneDirResolver
// implicitly.
type StandaloneDirResolver interface {
	ResolveStandaloneDir(
		ctx context.Context,
		target string,
		localPath string,
		isFileURL bool,
		uPol urlpolicy.Policy,
	) (storageDir string, found bool, err error)
}

// StandaloneDirResolverFunc adapts a function to [StandaloneDirResolver]. A nil
// function returns `("", false, ctx.Err())`.
type StandaloneDirResolverFunc func(
	ctx context.Context,
	target string,
	localPath string,
	isFileURL bool,
	uPol urlpolicy.Policy,
) (string, bool, error)

// ResolveStandaloneDir invokes f(ctx, target, localPath, isFileURL, uPol),
// returning `("", false, ctx.Err())` when f is nil.
func (f StandaloneDirResolverFunc) ResolveStandaloneDir(
	ctx context.Context,
	target string,
	localPath string,
	isFileURL bool,
	uPol urlpolicy.Policy,
) (string, bool, error) {
	if ctx == nil {
		panic("stores/lfs/fs: nil context.Context in StandaloneDirResolverFunc.ResolveStandaloneDir is misuse")
	}
	if f == nil {
		return "", false, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	return f(ctx, target, localPath, isFileURL, uPol)
}

func isNilStandaloneDirResolver(r StandaloneDirResolver) bool {
	if r == nil {
		return true
	}
	if fn, ok := r.(StandaloneDirResolverFunc); ok && fn == nil {
		return true
	}
	return false
}

type standaloneFactory struct {
	resolver StandaloneDirResolver
	opts     Options
}

// NewStandaloneFactory returns a [lfs.StandaloneFactory] that resolves local
// repository storage directories via `resolver` and opens confined [*Store]
// instances using `opts`.
func NewStandaloneFactory(resolver StandaloneDirResolver, opts Options) lfs.StandaloneFactory {
	return &standaloneFactory{
		resolver: resolver,
		opts:     opts,
	}
}

func (f *standaloneFactory) OpenStandaloneStore(ctx context.Context, req lfs.StandaloneOpenRequest) (lfs.PayloadReadWriter, io.Closer, error) {
	if ctx == nil {
		panic("stores/lfs/fs: nil context.Context in standaloneFactory.OpenStandaloneStore is misuse")
	}
	if !f.opts.UnboundedWait && f.opts.LockTimeout < 0 {
		return nil, nil, &lfs.InvalidOptionsError{
			Op:     "standalone-file",
			Option: "LockTimeout",
			Value:  f.opts.LockTimeout.String(),
			Reason: "LockTimeout must be non-negative unless UnboundedWait is true",
		}
	}
	if isNilStandaloneDirResolver(f.resolver) {
		return nil, nil, &lfs.InvalidOptionsError{
			Op:     "standalone-file",
			Option: "Resolver",
			Reason: "StandaloneDirResolver is required",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	storageDir, found, err := f.resolver.ResolveStandaloneDir(ctx, req.Target, req.LocalPath, req.IsFileURL, req.URLPolicy)
	if err != nil {
		return nil, nil, err
	}
	if !found || storageDir == "" {
		return nil, nil, &lfs.EndpointUnavailableError{
			Op:       "standalone-file",
			Endpoint: lfs.RedactEndpoint(req.Target),
			Reason:   "remote path does not resolve to a recognized Git repository",
		}
	}
	store, err := Open(ctx, storageDir, f.opts)
	if err != nil {
		return nil, nil, err
	}
	return store, store, nil
}
