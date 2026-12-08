package file

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
)

// IncludeAuthorizer decides whether an active configuration include target may
// be read after resolving symlinks.
type IncludeAuthorizer interface {
	AuthorizeInclude(ctx context.Context, from config.Origin, requestedPath, targetPath string) (permitted bool, resolvedPath string, err error)
}

// IncludeAuthorizerFunc adapts an ordinary function to IncludeAuthorizer.
type IncludeAuthorizerFunc func(ctx context.Context, from config.Origin, requestedPath, targetPath string) (permitted bool, resolvedPath string, err error)

// AuthorizeInclude implements IncludeAuthorizer.
func (f IncludeAuthorizerFunc) AuthorizeInclude(ctx context.Context, from config.Origin, requestedPath, targetPath string) (bool, string, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in AuthorizeInclude is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		return false, filepath.ToSlash(filepath.Clean(targetPath)), nil
	}
	return f(ctx, from, requestedPath, targetPath)
}

// AllowAnyPath returns an IncludeAuthorizer that permits following include
// directives to any readable file on the host.
func AllowAnyPath() IncludeAuthorizer {
	return IncludeAuthorizerFunc(func(ctx context.Context, _ config.Origin, _, targetPath string) (bool, string, error) {
		if ctx == nil {
			panic("config/file: nil context.Context in AuthorizeInclude is misuse")
		}
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		resolved := fsio.CanonicalizeBestEffort(targetPath)
		return true, resolved, nil
	})
}

// DenyAllIncludes returns an IncludeAuthorizer that refuses all include paths
// without probing the filesystem.
func DenyAllIncludes() IncludeAuthorizer {
	return IncludeAuthorizerFunc(func(ctx context.Context, _ config.Origin, _, targetPath string) (bool, string, error) {
		if ctx == nil {
			panic("config/file: nil context.Context in AuthorizeInclude is misuse")
		}
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		return false, filepath.ToSlash(filepath.Clean(targetPath)), nil
	})
}

// AllowRoots returns an IncludeAuthorizer that permits include targets only
// when their symlink-resolved canonical path lies within one of the supplied
// root directories.
//
// Disallowed paths outside the roots are rejected before probing the leaf
// target for existence.
func AllowRoots(roots ...string) IncludeAuthorizer {
	rawRoots := make([]string, 0, len(roots))
	canonRoots := make([]string, 0, len(roots))
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		rawRoots = append(rawRoots, filepath.Clean(r))
		canonRoots = append(canonRoots, fsio.CanonicalizeBestEffort(r))
	}
	return IncludeAuthorizerFunc(func(ctx context.Context, from config.Origin, _, targetPath string) (bool, string, error) {
		if ctx == nil {
			panic("config/file: nil context.Context in AuthorizeInclude is misuse")
		}
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		rawTarget := filepath.FromSlash(targetPath)
		if len(canonRoots) == 0 || !filepath.IsAbs(rawTarget) {
			return false, filepath.ToSlash(filepath.Clean(targetPath)), nil
		}

		resolved, permitted, err := fsio.ResolveWithinRoots(rawTarget, rawRoots, canonRoots)
		if err != nil {
			return false, "", &config.StorageFailureError{
				Path:   targetPath,
				Origin: from,
				Op:     "read include",
				Err:    err,
			}
		}
		return permitted, filepath.ToSlash(resolved), nil
	})
}

// AllowRepoDirs returns an [IncludeAuthorizer] that confines include reading to
// the repository's own GitDir and CommonDir.
func AllowRepoDirs(gitDir, commonDir string) IncludeAuthorizer {
	var roots []string
	if gitDir != "" {
		roots = append(roots, gitDir)
	}
	if commonDir != "" && commonDir != gitDir {
		roots = append(roots, commonDir)
	}
	return AllowRoots(roots...)
}

// IncludeLoader implements config.IncludeLoader over the host filesystem
// confined by an explicit IncludeAuthorizer.
type IncludeLoader struct {
	// Authorizer controls which resolved paths may be read. When nil, all
	// includes are refused with SkipNotPermitted.
	Authorizer IncludeAuthorizer
}

// NewIncludeLoader constructs an IncludeLoader with the given authorizer.
func NewIncludeLoader(auth IncludeAuthorizer) *IncludeLoader {
	if fn, ok := auth.(IncludeAuthorizerFunc); ok && fn == nil {
		auth = nil
	}
	return &IncludeLoader{Authorizer: auth}
}

// LoadInclude implements config.IncludeLoader.
func (l *IncludeLoader) LoadInclude(
	ctx context.Context,
	from config.Origin,
	requestedPath string,
	targetPath string,
) (config.IncludeLoadResult, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in LoadInclude is misuse")
	}
	if err := ctx.Err(); err != nil {
		return config.IncludeLoadResult{}, err
	}

	auth := l.Authorizer
	if fn, ok := auth.(IncludeAuthorizerFunc); ok && fn == nil {
		auth = nil
	}
	if auth == nil {
		auth = DenyAllIncludes()
	}

	permitted, resolvedPath, err := auth.AuthorizeInclude(ctx, from, requestedPath, targetPath)
	if err != nil {
		return config.IncludeLoadResult{}, err
	}
	if resolvedPath == "" {
		resolvedPath = filepath.ToSlash(filepath.Clean(targetPath))
	}
	if !permitted {
		return config.IncludeLoadResult{
			ResolvedPath: resolvedPath,
			Permitted:    false,
			Found:        false,
		}, nil
	}

	_, raw, err := fsio.ReadNonDir(filepath.FromSlash(resolvedPath))
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return config.IncludeLoadResult{
				ResolvedPath: resolvedPath,
				Permitted:    true,
				Found:        false,
			}, nil
		}
		return config.IncludeLoadResult{}, &config.StorageFailureError{
			Path:   targetPath,
			Origin: from,
			Op:     "read include",
			Err:    err,
		}
	}

	return config.IncludeLoadResult{
		Raw:          raw,
		ResolvedPath: resolvedPath,
		Permitted:    true,
		Found:        true,
	}, nil
}

type hostFileReader struct {
	auth IncludeAuthorizer
}

func (r hostFileReader) authorize(ctx context.Context, path string) (string, error) {
	effAuth := r.auth
	if effAuth == nil {
		effAuth = DenyAllIncludes()
	}
	permitted, resolvedPath, err := effAuth.AuthorizeInclude(ctx, config.Origin{}, path, path)
	if err != nil {
		return "", err
	}
	if !permitted {
		return "", &filetree.OutsideRootError{
			Path:   path,
			Reason: "host file path outside permitted roots",
		}
	}
	if resolvedPath == "" {
		resolvedPath = filepath.ToSlash(filepath.Clean(path))
	}
	return resolvedPath, nil
}

func (r hostFileReader) ReadHostFile(ctx context.Context, path string) ([]byte, bool, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in ReadHostFile is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	resolvedPath, err := r.authorize(ctx, path)
	if err != nil {
		return nil, false, err
	}
	_, raw, err := fsio.ReadNonDir(filepath.FromSlash(resolvedPath))
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return raw, true, nil
}

func (r hostFileReader) ReadHostDir(ctx context.Context, path string) ([]string, bool, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in ReadHostDir is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	resolvedPath, err := r.authorize(ctx, path)
	if err != nil {
		return nil, false, err
	}
	entries, err := os.ReadDir(filepath.FromSlash(resolvedPath))
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	names := make([]string, 0, len(entries))
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		names = append(names, de.Name())
	}
	slices.Sort(names)
	return names, true, nil
}

// NewHostFileReader constructs a path-authorizing [config.HostFileReader] (also
// implementing [config.HostDirReader]) over the host filesystem governed by
// auth. When auth is nil, all paths are refused with [filetree.ErrOutsideRoot].
func NewHostFileReader(auth IncludeAuthorizer) config.HostFileReader {
	if fn, ok := auth.(IncludeAuthorizerFunc); ok && fn == nil {
		auth = nil
	}
	return hostFileReader{auth: auth}
}

type treeHostFileReader struct {
	tree filetree.Reader
}

func (r treeHostFileReader) ReadHostFile(ctx context.Context, path string) ([]byte, bool, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in ReadHostFile is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if r.tree == nil {
		return nil, false, nil
	}
	data, err := r.tree.ReadFile(ctx, filepath.ToSlash(path))
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return data, true, nil
}

func (r treeHostFileReader) ReadHostDir(ctx context.Context, path string) ([]string, bool, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in ReadHostDir is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if r.tree == nil {
		return nil, false, nil
	}
	entries, err := r.tree.ReadDir(ctx, filepath.ToSlash(path))
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return nil, false, nil
		}
		return nil, false, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Kind == filetree.KindDirectory {
			continue
		}
		names = append(names, e.Name)
	}
	slices.Sort(names)
	return names, true, nil
}

// NewTreeHostFileReader adapts a confined [filetree.Reader] to
// [config.HostFileReader] (and [config.HostDirReader]), mapping
// [filetree.ErrNoEntry] to `found == false, err == nil` and preserving
// [filetree.ErrOutsideRoot] on paths that escape the tree root.
func NewTreeHostFileReader(tree filetree.Reader) config.HostFileReader {
	return treeHostFileReader{tree: tree}
}
