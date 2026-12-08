package gitdir

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// StorageRootResolver resolves an override auxiliary payload storage directory
// root and its [urlpolicy.Origin] provenance for a local Git repository's
// common directory without coupling `gitdir` to configuration-key grammars.
//
// When nil or returning an empty path, the default `<layout.CommonDir>/<subdir>`
// directory root is used.
type StorageRootResolver interface {
	ResolveStorageRoot(ctx context.Context, commonTree filetree.Reader, commonDir string) (string, urlpolicy.Origin, error)
}

// StorageRootResolverFunc adapts a function to [StorageRootResolver]. A nil
// function returns `("", urlpolicy.Origin{}, ctx.Err())`.
type StorageRootResolverFunc func(ctx context.Context, commonTree filetree.Reader, commonDir string) (string, urlpolicy.Origin, error)

// ResolveStorageRoot invokes f(ctx, commonTree, commonDir), returning
// `("", urlpolicy.Origin{}, ctx.Err())` when f is nil.
func (f StorageRootResolverFunc) ResolveStorageRoot(ctx context.Context, commonTree filetree.Reader, commonDir string) (string, urlpolicy.Origin, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in StorageRootResolverFunc.ResolveStorageRoot is misuse")
	}
	if f == nil {
		return "", urlpolicy.Origin{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", urlpolicy.Origin{}, err
	}
	return f(ctx, commonTree, commonDir)
}

func validateRelativeSubdir(subdir string) (string, error) {
	trimmed := strings.TrimSpace(subdir)
	if trimmed == "" || strings.IndexByte(trimmed, 0) >= 0 || filepath.IsAbs(trimmed) {
		return "", &InvalidRepositoryInputError{
			Field:  "Subdir",
			Value:  subdir,
			Reason: "Subdir must be a non-empty relative path within CommonDir",
		}
	}
	cleanSlash := filepath.ToSlash(filepath.Clean(filepath.FromSlash(trimmed)))
	if cleanSlash == "." || cleanSlash == ".." || strings.HasPrefix(cleanSlash, "../") {
		return "", &InvalidRepositoryInputError{
			Field:  "Subdir",
			Value:  subdir,
			Reason: "Subdir must remain within CommonDir",
		}
	}
	return cleanSlash, nil
}

// ResolveStorageDir resolves the auxiliary storage directory path `<subdir>`
// beneath `layout.CommonDir` (or the override path returned by `resolver` when
// non-nil), enforcing symlink-free confinement for default `<CommonDir>/<subdir>`
// roots and canonicalizing resolved paths.
func ResolveStorageDir(ctx context.Context, layout Layout, subdir string, resolver StorageRootResolver) (string, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in ResolveStorageDir is misuse")
	}
	if layout.CommonDir == "" {
		return "", &InvalidRepositoryInputError{
			Field:  "Layout.CommonDir",
			Reason: "Layout.CommonDir is required",
		}
	}
	cleanSubdir, err := validateRelativeSubdir(subdir)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	dir, _, _, err := resolveLayoutSubdirCanonical(ctx, layout, cleanSubdir, resolver)
	return dir, err
}

func resolveCanonicalHostPath(ctx context.Context, rawPath string) (string, error) {
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return "", &StorageFailureError{Path: rawPath, Op: "realpath", Cause: err}
	}
	cleanAbs := filepath.Clean(absPath)
	resolved, ok, sErr := fsio.ResolveAncestorSymlinks(ctx, cleanAbs, fsio.MissingAnySuffix, fsio.OSSymlinkResolver())
	if sErr != nil {
		if isContextErr(sErr) {
			return "", sErr
		}
		if fsio.IsSymlinkLoop(sErr) {
			return "", &filetree.OutsideRootError{
				Path:   rawPath,
				Reason: "symlink loop in storage directory path",
			}
		}
		if !fsio.IsMissingOrNotDir(sErr) {
			return "", &StorageFailureError{Path: rawPath, Op: "realpath", Cause: sErr}
		}
		return cleanAbs, nil
	}
	if !ok {
		return "", &filetree.OutsideRootError{
			Path:   rawPath,
			Reason: "symlink loop in storage directory path",
		}
	}
	return filepath.Clean(resolved), nil
}

func resolveLayoutSubdirCanonical(
	ctx context.Context,
	layout Layout,
	cleanSlashSubdir string,
	resolver StorageRootResolver,
) (canonStorage string, orig urlpolicy.Origin, escapedCommon bool, err error) {
	canonCommon, err := resolveCanonicalHostPath(ctx, layout.CommonDir)
	if err != nil {
		return "", urlpolicy.Origin{}, false, err
	}
	var resolvedOverride string
	if resolver != nil {
		if fn, isFn := resolver.(StorageRootResolverFunc); !isFn || fn != nil {
			commonTree, cErr := filetree.OpenOS(canonCommon, filetree.OSOptions{})
			if cErr != nil {
				return "", urlpolicy.Origin{}, false, cErr
			}
			var rOrig urlpolicy.Origin
			var rErr error
			resolvedOverride, rOrig, rErr = resolver.ResolveStorageRoot(ctx, commonTree, canonCommon)
			_ = commonTree.Close()
			if rErr != nil {
				return "", urlpolicy.Origin{}, false, rErr
			}
			if resolvedOverride != "" {
				orig = rOrig
			}
		}
	}

	defJoined := filepath.Join(canonCommon, filepath.FromSlash(cleanSlashSubdir))
	if resolvedOverride == "" || filepath.Clean(resolvedOverride) == filepath.Clean(defJoined) {
		if err := verifyRelativeNoSymlinkTraversal(ctx, canonCommon, cleanSlashSubdir, defJoined, "storage directory"); err != nil {
			return "", urlpolicy.Origin{}, false, err
		}
		return defJoined, urlpolicy.Origin{}, false, nil
	}

	canonTarget, err := resolveCanonicalHostPath(ctx, resolvedOverride)
	if err != nil {
		return "", urlpolicy.Origin{}, false, err
	}
	within := isHostPathWithinDir(canonCommon, canonTarget)
	if within {
		rel, rErr := filepath.Rel(canonCommon, canonTarget)
		if rErr != nil {
			within = false
		} else if sErr := verifyRelativeNoSymlinkTraversal(ctx, canonCommon, filepath.ToSlash(rel), resolvedOverride, "storage directory"); sErr != nil {
			if isContextErr(sErr) {
				return "", urlpolicy.Origin{}, false, sErr
			}
			within = false
		}
	}
	return canonTarget, orig, !within, nil
}

func isHostPathWithinDir(parentDir, targetPath string) bool {
	absParent, err1 := filepath.Abs(parentDir)
	absTarget, err2 := filepath.Abs(targetPath)
	if err1 != nil || err2 != nil {
		return false
	}
	return fsio.IsPathWithinRoot(absTarget, absParent)
}

// StandaloneSubdirOptions configures [NewStandaloneSubdirResolver] using plain
// scalar and narrow capability fields paired with
// [DefaultStandaloneSubdirOptions].
type StandaloneSubdirOptions struct {
	Subdir              string
	Trust               TrustFunc
	StartingDir         string
	StorageRootResolver StorageRootResolver
}

// DefaultStandaloneSubdirOptions returns standard [StandaloneSubdirOptions]
// resolving `<CommonDir>/<subdir>`.
func DefaultStandaloneSubdirOptions(subdir string) StandaloneSubdirOptions {
	return StandaloneSubdirOptions{
		Subdir: subdir,
	}
}

// StandaloneSubdirResolver resolves a local-path or `file://` repository target
// to an authorized auxiliary `<CommonDir>/<subdir>` storage directory path
// while keeping `gitdir` free of concrete auxiliary store and protocol imports.
//
// `*StandaloneSubdirResolver` satisfies `stores/lfs/fs.StandaloneDirResolver`
// implicitly.
type StandaloneSubdirResolver struct {
	opts StandaloneSubdirOptions
}

// NewStandaloneSubdirResolver constructs a [*StandaloneSubdirResolver].
func NewStandaloneSubdirResolver(opts StandaloneSubdirOptions) *StandaloneSubdirResolver {
	return &StandaloneSubdirResolver{opts: opts}
}

// ResolveStandaloneDir resolves `localPath` (or `localPath + ".git"` /
// `<localPath>/.git`) via [Resolve], enforces `Trust` when configured, resolves
// and canonicalizes the repository's `<CommonDir>/<Subdir>` storage directory,
// rejects symlink traversal on default `<CommonDir>/<Subdir>` paths, and
// enforces `uPol` whenever an override storage directory escapes canonical
// `<layout.CommonDir>`.
//
// When `localPath` does not resolve to a recognizable Git repository,
// ResolveStandaloneDir returns `("", false, nil)`.
func (r *StandaloneSubdirResolver) ResolveStandaloneDir(
	ctx context.Context,
	target string,
	localPath string,
	isFileURL bool,
	uPol urlpolicy.Policy,
) (string, bool, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in StandaloneSubdirResolver.ResolveStandaloneDir is misuse")
	}
	var opts StandaloneSubdirOptions
	if r != nil {
		opts = r.opts
	}
	cleanSubdir, subErr := validateRelativeSubdir(opts.Subdir)
	if subErr != nil {
		return "", false, subErr
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	resolvedLocal := localPath
	if !isFileURL && opts.StartingDir != "" && resolvedLocal != "" {
		resolvedLocal = ResolveRelativeHostPath(opts.StartingDir, resolvedLocal)
	}
	if strings.TrimSpace(resolvedLocal) == "" {
		return "", false, nil
	}
	layout, found, err := resolveStandaloneGitLayout(ctx, resolvedLocal, opts.StartingDir, opts.Trust)
	if err != nil {
		return "", false, err
	}
	if !found {
		return "", false, nil
	}
	storageRoot, resolvedOrigin, escapedCommon, sErr := resolveLayoutSubdirCanonical(ctx, layout, cleanSubdir, opts.StorageRootResolver)
	if sErr != nil {
		return "", false, sErr
	}
	if escapedCommon {
		escOrigin := resolvedOrigin
		if escOrigin.Kind == "" {
			escOrigin.Kind = urlpolicy.OriginRemoteConfig
			escOrigin.Source = layout.CommonDir
		}
		if escOrigin.Base == "" {
			escOrigin.Base = target
		}
		if err := urlpolicy.Check(ctx, uPol, urlpolicy.URLCheckRequest{
			Target: storageRoot,
			Origin: escOrigin,
		}); err != nil {
			return "", false, err
		}
	}
	return storageRoot, true, nil
}

func resolveStandaloneGitLayout(ctx context.Context, rawPath, startingDir string, trust TrustFunc) (Layout, bool, error) {
	absLocal, err := resolveInputAgainstBase(rawPath, "")
	if err != nil {
		return Layout{}, false, err
	}
	resOpts := ResolveOptions{
		StartingDir:        startingDir,
		NoImplicitWorktree: true,
	}
	layout, ok, rErr := resolveLocalRemoteLayout(ctx, absLocal, resOpts, trust)
	if ok {
		return layout, true, nil
	}
	if errors.Is(rErr, repository.ErrNoRepository) {
		return Layout{}, false, nil
	}
	return Layout{}, false, rErr
}
