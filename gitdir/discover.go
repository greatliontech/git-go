package gitdir

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/repository"
)

// Candidate describes a repository directory candidate recognized during
// [Discover] or revalidated during [Layout.Open] before reading its local
// configuration.
type Candidate struct {
	Path             string
	GitDir           string
	CommonDir        string
	WorktreeRoot     string
	GitFile          string
	StartingDir      string
	IsBare           bool
	InPlaceDiscovery bool
}

// TrustFunc decides whether a discovered [Candidate] may be opened and have its
// local configuration honoured.
type TrustFunc func(ctx context.Context, cand Candidate) error

// DiscoverOptions configures upward repository discovery via [Discover].
//
// Zero-value fields leave overrides unset and carry literal false/empty
// semantics; [DefaultDiscoverOptions] returns standard discovery defaults.
// Use [opt.Of] (including `opt.Of("")` for explicit empty environment overrides
// such as `GIT_DIR=""` or `GIT_WORK_TREE=""`) to set path overrides.
type DiscoverOptions struct {
	// GitDir selects exact opening semantics when set (including when explicitly
	// empty), bypassing upward walking, ceiling checks, and discovery trust.
	GitDir opt.Val[string]
	// WorktreeDir overrides worktree-root selection when set.
	WorktreeDir opt.Val[string]
	// CommonDir overrides `commondir` for shared paths when set.
	CommonDir opt.Val[string]
	// ObjectsDir overrides `<commonDir>/objects` when set.
	ObjectsDir opt.Val[string]
	// CeilingDirs lists ceiling paths canonicalized through symlinks, ignoring
	// relative or unresolvable entries.
	CeilingDirs []string
	// LiteralCeilingDirs lists absolute ceiling paths compared literally without
	// symlink resolution or `..`/`.` collapsing.
	LiteralCeilingDirs []string
	// AcrossFilesystem permits walking across filesystem device boundaries when
	// true.
	AcrossFilesystem bool
	// NoImplicitWorktree suppresses the starting-directory fallback when GitDir is
	// explicitly set.
	NoImplicitWorktree bool
	// Trust is consulted after recognizing a candidate and before reading its
	// `<commonDir>/config`.
	Trust TrustFunc
}

// DefaultDiscoverOptions returns standard [DiscoverOptions].
func DefaultDiscoverOptions() DiscoverOptions {
	return DiscoverOptions{}
}

func nearestStrictAncestorCeiling(startDir string, canonInputs, literalInputs []string) (string, bool) {
	var best string
	found := false

	consider := func(ceil string) {
		if ceil == "" {
			return
		}
		clean := filepath.Clean(ceil)
		if !fsio.IsStrictDescendant(startDir, clean) {
			return
		}
		if !found || len(clean) > len(best) {
			best = clean
			found = true
		}
	}

	for _, raw := range canonInputs {
		if raw == "" || strings.IndexByte(raw, 0) >= 0 || !filepath.IsAbs(raw) {
			continue
		}
		eval, err := filepath.EvalSymlinks(raw)
		if err != nil || eval == "" {
			continue
		}
		consider(eval)
	}
	for _, raw := range literalInputs {
		if raw == "" || strings.IndexByte(raw, 0) >= 0 || !filepath.IsAbs(raw) {
			continue
		}
		vol := filepath.VolumeName(raw)
		minLen := len(vol) + 1
		trimmed := raw
		for len(trimmed) > minLen && os.IsPathSeparator(trimmed[len(trimmed)-1]) {
			trimmed = trimmed[:len(trimmed)-1]
		}
		if filepath.Clean(trimmed) != trimmed {
			continue
		}
		consider(trimmed)
	}
	return best, found
}

// Discover searches startDir and its ancestor directories for a `.git` file, a
// recognized `.git` directory, or an in-place bare repository, stopping before
// any strict-ancestor ceiling or cross-device parent and consulting
// `opts.Trust` after recognition and before reading `<commonDir>/config`.
//
// When `opts.GitDir.IsSet` is true, Discover delegates directly to [Resolve]
// without walking upward, checking ceilings, or invoking `opts.Trust`.
func Discover(ctx context.Context, startDir string, opts DiscoverOptions) (Layout, error) {
	return discover(ctx, startDir, opts, nil)
}

func discover(
	ctx context.Context,
	startDir string,
	opts DiscoverOptions,
	devFn func(path string) (uint64, bool, error),
) (Layout, error) {
	if err := checkContext(ctx); err != nil {
		return Layout{}, err
	}
	if gitDir, ok := opts.GitDir.Get(); ok {
		return Resolve(ctx, gitDir, ResolveOptions{
			WorktreeDir:        opts.WorktreeDir,
			CommonDir:          opts.CommonDir,
			ObjectsDir:         opts.ObjectsDir,
			StartingDir:        startDir,
			NoImplicitWorktree: opts.NoImplicitWorktree,
		})
	}

	if startDir == "" || strings.IndexByte(startDir, 0) >= 0 {
		return Layout{}, &StorageFailureError{
			Path:  startDir,
			Op:    "stat",
			Cause: os.ErrInvalid,
		}
	}
	absStart, err := resolveInputAgainstBase(startDir, "")
	if err != nil {
		return Layout{}, err
	}
	canonStart, evalErr := filepath.EvalSymlinks(absStart)
	if evalErr != nil {
		return Layout{}, &StorageFailureError{
			Path:  absStart,
			Op:    "realpath",
			Cause: evalErr,
		}
	}
	canonStart = filepath.Clean(canonStart)
	stInfo, stErr := os.Stat(canonStart)
	if stErr != nil {
		return Layout{}, &StorageFailureError{
			Path:  canonStart,
			Op:    "stat",
			Cause: stErr,
		}
	}
	if !stInfo.IsDir() {
		return Layout{}, &StorageFailureError{
			Path:  canonStart,
			Op:    "stat",
			Cause: fsio.NotDirError("stat", canonStart),
		}
	}

	hasCommonOverride := opts.CommonDir.IsSet()
	commonOverride, err := resolveInputAgainstBase(opts.CommonDir.ValueOrZero(), canonStart)
	if err != nil {
		return Layout{}, err
	}
	hasObjectsOverride := opts.ObjectsDir.IsSet()
	objectsOverride, err := resolveInputAgainstBase(opts.ObjectsDir.ValueOrZero(), canonStart)
	if err != nil {
		return Layout{}, err
	}
	hasWorktreeOverride := opts.WorktreeDir.IsSet()
	worktreeOverride, err := resolveInputAgainstBase(opts.WorktreeDir.ValueOrZero(), canonStart)
	if err != nil {
		return Layout{}, err
	}

	if devFn == nil {
		devFn = fsio.PathDeviceID
	}
	var (
		startDev    uint64
		hasStartDev bool
	)
	if !opts.AcrossFilesystem {
		var dErr error
		startDev, hasStartDev, dErr = devFn(canonStart)
		if dErr != nil {
			return Layout{}, &StorageFailureError{
				Path:  canonStart,
				Op:    "stat",
				Cause: dErr,
			}
		}
	}

	ceilStop, hasCeilStop := nearestStrictAncestorCeiling(canonStart, opts.CeilingDirs, opts.LiteralCeilingDirs)

	curDir := canonStart
	for {
		if err := checkContext(ctx); err != nil {
			return Layout{}, err
		}

		// 1. Try <curDir>/.git as a location file or recognized .git directory.
		dotGitPath := filepath.Join(curDir, ".git")
		targetDir, isDir, gfErr := ReadGitFile(dotGitPath)
		switch {
		case gfErr == nil && !isDir:
			// Location file: target must pass recognition, otherwise stop immediately with
			// no repository.
			commonDir, objectsDir, ok, recErr := recognizeCandidateWithOverrides(targetDir, commonOverride, hasCommonOverride, objectsOverride, hasObjectsOverride)
			if recErr != nil {
				return Layout{}, recErr
			}
			if !ok {
				return Layout{}, &repository.NoRepositoryError{Location: dotGitPath}
			}
			canonGitDir := fsio.CanonicalizeBestEffort(targetDir)
			canonCommonDir := fsio.CanonicalizeBestEffort(commonDir)
			if opts.Trust != nil {
				cand := Candidate{
					Path:             dotGitPath,
					GitDir:           canonGitDir,
					CommonDir:        canonCommonDir,
					WorktreeRoot:     curDir,
					GitFile:          dotGitPath,
					StartingDir:      canonStart,
					IsBare:           false,
					InPlaceDiscovery: false,
				}
				if tErr := opts.Trust(ctx, cand); tErr != nil {
					return Layout{}, tErr
				}
			}
			return finalizeRecognizedLayout(
				targetDir,
				commonDir,
				objectsDir,
				dotGitPath,
				canonStart,
				curDir,
				worktreeOverride,
				hasWorktreeOverride,
				opts.NoImplicitWorktree,
				modeDiscoveredDotGit,
				ProvenanceWalk,
			)

		case gfErr == nil && isDir:
			commonDir, objectsDir, ok, recErr := recognizeCandidateWithOverrides(dotGitPath, commonOverride, hasCommonOverride, objectsOverride, hasObjectsOverride)
			if recErr != nil {
				return Layout{}, recErr
			}
			if ok {
				canonGitDir := fsio.CanonicalizeBestEffort(dotGitPath)
				canonCommonDir := fsio.CanonicalizeBestEffort(commonDir)
				if opts.Trust != nil {
					cand := Candidate{
						Path:             canonGitDir,
						GitDir:           canonGitDir,
						CommonDir:        canonCommonDir,
						WorktreeRoot:     curDir,
						StartingDir:      canonStart,
						IsBare:           false,
						InPlaceDiscovery: false,
					}
					if tErr := opts.Trust(ctx, cand); tErr != nil {
						return Layout{}, tErr
					}
				}
				return finalizeRecognizedLayout(
					dotGitPath,
					commonDir,
					objectsDir,
					"",
					canonStart,
					curDir,
					worktreeOverride,
					hasWorktreeOverride,
					opts.NoImplicitWorktree,
					modeDiscoveredDotGit,
					ProvenanceWalk,
				)
			}

		case errors.Is(gfErr, os.ErrNotExist):
			// No .git entry at curDir; proceed to in-place bare check.

		default:
			return Layout{}, gfErr
		}

		// 2. Try curDir itself as an in-place bare repository.
		commonDir, objectsDir, ok, recErr := recognizeCandidateWithOverrides(curDir, commonOverride, hasCommonOverride, objectsOverride, hasObjectsOverride)
		if recErr != nil {
			return Layout{}, recErr
		}
		if ok {
			canonGitDir := fsio.CanonicalizeBestEffort(curDir)
			canonCommonDir := fsio.CanonicalizeBestEffort(commonDir)
			if opts.Trust != nil {
				cand := Candidate{
					Path:             canonGitDir,
					GitDir:           canonGitDir,
					CommonDir:        canonCommonDir,
					StartingDir:      canonStart,
					IsBare:           true,
					InPlaceDiscovery: true,
				}
				if tErr := opts.Trust(ctx, cand); tErr != nil {
					return Layout{}, tErr
				}
			}
			return finalizeRecognizedLayout(
				curDir,
				commonDir,
				objectsDir,
				"",
				canonStart,
				"",
				worktreeOverride,
				hasWorktreeOverride,
				opts.NoImplicitWorktree,
				modeInPlaceBare,
				ProvenanceWalk,
			)
		}

		// 3. Advance to parent directory unless at filesystem root, ceiling, or
		// cross-device mount boundary.
		parentDir := filepath.Dir(curDir)
		if parentDir == curDir {
			return Layout{}, &repository.NoRepositoryError{Location: canonStart}
		}
		if hasCeilStop && (parentDir == ceilStop || !fsio.IsStrictDescendant(parentDir, ceilStop)) {
			return Layout{}, &repository.NoRepositoryError{Location: canonStart}
		}
		if !opts.AcrossFilesystem && hasStartDev {
			pDev, hasPDev, dErr := devFn(parentDir)
			if dErr != nil {
				return Layout{}, &StorageFailureError{
					Path:  parentDir,
					Op:    "stat",
					Cause: dErr,
				}
			}
			if hasPDev && pDev != startDev {
				return Layout{}, &repository.NoRepositoryError{Location: canonStart}
			}
		}
		curDir = parentDir
	}
}
