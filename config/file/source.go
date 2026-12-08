// Package file reads and atomically edits Git configuration files on disk or
// within confined directory trees, and assembles multi-scope repository
// configuration views. Callers choose explicitly between an [IsolatedProfile]
// (hermetic, reading no ambient system or user files) and a [LikeGitProfile]
// (loading system, global, and repository layers using an explicit host
// environment snapshot from package host). For in-memory parsing, views, and
// typed value decoding without filesystem access, use package config.
//
// # Start Here
//
//   - [Profile], [IsolatedProfile], and [LikeGitProfile]: choose between
//     hermetic and Git-compatible configuration, include-authorization, trust,
//     and program policies.
//   - [LoadRepositoryView], [LoadProtectedView], and [LoadRepositorySources]:
//     load and expand repository, worktree, global, and system configuration
//     layers into an effective configuration view.
//   - [Load], [LoadTreeFile], [LoadBlobSource], and [NewScopedFileStore]: load
//     individual configuration files, confined tree files, or Git blobs, or
//     expose scoped file loading and editing through [ScopedFileStore].
//   - [EditFile], [EditTreeFile], and [SelectTarget]: apply layout-preserving
//     edits atomically under lockfiles (with optional PID companion locks via
//     [EditOptions]) to the appropriate scope target.
//   - [NewIncludeLoader] and [IncludeAuthorizer]: confine relative and
//     absolute config includes using [AllowRepoDirs], [AllowRoots],
//     [DenyAllIncludes], or [AllowAnyPath].
package file

import (
	"context"
	"errors"
	"io"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
)

// Load reads and parses a configuration file at path from a single opened file
// descriptor so concurrent atomic replacement cannot interleave old and new
// bytes.
//
// When optional is true and path does not exist, Load returns an empty Source
// with found == false and a nil error without creating the file.
func Load(ctx context.Context, path string, scope config.Scope, optional bool) (config.Source, bool, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in Load is misuse")
	}
	if err := ctx.Err(); err != nil {
		return config.Source{}, false, err
	}

	origin := config.Origin{
		Scope: scope,
		Kind:  config.OriginKindFile,
		Name:  path,
	}

	_, data, err := fsio.ReadNonDir(path)
	if err != nil {
		if optional && fsio.IsMissingOrNotDir(err) {
			return config.Source{Origin: origin}, false, nil
		}
		return config.Source{}, false, &config.StorageFailureError{
			Path:   path,
			Origin: origin,
			Op:     "read",
			Err:    err,
		}
	}

	src, err := config.Parse(data, origin)
	if err != nil {
		return config.Source{}, true, err
	}
	return src, true, nil
}

// LoadTreeFile reads and parses a configuration file at relPath within tree
// from a single opened file stream.
//
// If originName is empty, relPath is used as the Source's Origin.Name.
func LoadTreeFile(
	ctx context.Context,
	tree filetree.Opener,
	relPath string,
	originName string,
	scope config.Scope,
	optional bool,
) (config.Source, bool, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in LoadTreeFile is misuse")
	}
	if tree == nil {
		panic("config/file: nil filetree.Opener in LoadTreeFile is misuse")
	}
	if err := ctx.Err(); err != nil {
		return config.Source{}, false, err
	}

	if originName == "" {
		originName = relPath
	}
	origin := config.Origin{
		Scope: scope,
		Kind:  config.OriginKindFile,
		Name:  originName,
	}

	rc, err := tree.Open(ctx, relPath)
	if err != nil {
		if !errors.Is(err, filetree.ErrStorageFailure) && !errors.Is(err, filetree.ErrOutcomeUnknown) &&
			(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return config.Source{}, false, err
		}
		if optional && errors.Is(err, filetree.ErrNoEntry) {
			return config.Source{Origin: origin}, false, nil
		}
		return config.Source{}, false, &config.StorageFailureError{
			Path:   originName,
			Origin: origin,
			Op:     "open",
			Err:    err,
		}
	}
	defer func() { _ = rc.Close() }()

	data, err := io.ReadAll(rc)
	if err != nil {
		if !errors.Is(err, filetree.ErrStorageFailure) && !errors.Is(err, filetree.ErrOutcomeUnknown) &&
			(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return config.Source{}, false, err
		}
		return config.Source{}, false, &config.StorageFailureError{
			Path:   originName,
			Origin: origin,
			Op:     "read",
			Err:    err,
		}
	}

	src, err := config.Parse(data, origin)
	if err != nil {
		return config.Source{}, true, err
	}
	return src, true, nil
}
