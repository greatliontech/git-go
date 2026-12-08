// Package gitdir resolves, initializes, opens, and maintains physical on-disk
// .git directory layouts over individual object, reference, index, and worktree
// store packages. Use gitdir when you need direct control over .git layout
// inspection, individual store assembly, staged repository initialization,
// worktree registries, or reference-format migration; for one-call repository
// acquisition, use the root git package. Operations take explicit options and
// trust callbacks rather than reading ambient configuration or environment
// variables.
//
// # Start Here
//
//   - [Resolve], [Discover], and [Layout]: inspect a .git directory, .git
//     pointer file, commondir layout, and repository format header without
//     mutating storage.
//   - [Open], [Layout.Open], and [Close]: validate repository trust and format
//     extensions, assemble an on-disk repository, and synchronously release
//     open stores and pack handles.
//   - [Init] and [PopulateInit]: stage and atomically publish new on-disk .git
//     layouts, with abandoned-staging cleanup via [CleanupResidue].
//   - [OpenObjects], [OpenReferences], and [OpenIndex]: wire individual
//     .git/objects, files or reftable reference stores, and index stores
//     directly.
//   - [Registry], [NewRegistry], and [RegistryOf]: manage linked worktree
//     registrations under a repository's common directory.
//   - [MigrateRefFormat], [ReadOperationState], and
//     [UpdateRepositoryServerInfo]: migrate between files and reftable
//     reference storage, inspect active operation state, and refresh static
//     server metadata.
package gitdir

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/repository"
)

// DiscoveryProvenance records whether a [Layout] was resolved from an explicit
// caller-chosen path ([ProvenanceExact]) or discovered by walking upward from a
// starting directory ([ProvenanceWalk]).
type DiscoveryProvenance uint8

const (
	// ProvenanceExact indicates an explicit caller or GIT_DIR location.
	ProvenanceExact DiscoveryProvenance = iota
	// ProvenanceWalk indicates upward directory discovery.
	ProvenanceWalk
)

// String returns "exact", "walk", or "unknown".
func (p DiscoveryProvenance) String() string {
	switch p {
	case ProvenanceExact:
		return "exact"
	case ProvenanceWalk:
		return "walk"
	default:
		return "unknown"
	}
}

type layoutResolutionMode uint8

const (
	modeExact layoutResolutionMode = iota
	modeDiscoveredDotGit
	modeInPlaceBare
)

// Layout describes a resolved or discovered `.git` directory repository layout.
//
// `GitDir`, `CommonDir`, `ObjectsDir`, `WorktreeRoot`, `Bare`, `WorktreeID`,
// and `Format` report the resolved layout outputs; `WorktreeOverride`,
// `GitFile`, `StartingDir`, `DiscoveredDir`, `InPlaceDiscovery`,
// `NoImplicitWorktree`, and `Provenance` record the resolution provenance and
// explicit caller overrides used when [Layout.Open] revalidates the layout.
type Layout struct {
	// GitDir is the resolved private or main repository directory.
	GitDir string
	// CommonDir is the resolved shared repository directory.
	CommonDir string
	// ObjectsDir is the resolved shared object directory.
	ObjectsDir string
	// WorktreeRoot is the resolved worktree root directory, or empty when bare
	// or when no worktree root was selected.
	WorktreeRoot string
	// WorktreeOverride records an explicit caller WorktreeDir override, if any.
	WorktreeOverride string
	// GitFile records the `.git` location file path when resolved via a gitfile.
	GitFile string
	// StartingDir records the canonicalized starting directory, if supplied.
	StartingDir string
	// DiscoveredDir records the containing directory of a discovered `.git`
	// directory during [Discover], or empty for exact, gitfile, or in-place
	// discovery.
	DiscoveredDir string
	// Bare reports whether no worktree root was selected and effective core.bare
	// is true.
	Bare bool
	// InPlaceDiscovery reports whether [Discover] matched an in-place bare
	// repository directory rather than a `.git` entry.
	InPlaceDiscovery bool
	// NoImplicitWorktree records whether implicit starting-directory worktree
	// fallback was suppressed on explicit resolution.
	NoImplicitWorktree bool
	// WorktreeID is the linked worktree identifier when GitDir != CommonDir.
	WorktreeID string
	// Format holds the parsed `[core]`/`[extensions]` repository format header.
	Format RepositoryFormat
	// Provenance records whether the layout came from [Resolve] or [Discover].
	Provenance DiscoveryProvenance
}

// LocalConfigPath returns the repository's local configuration file path
// (`<CommonDir>/config`).
func (l Layout) LocalConfigPath() string {
	common := l.CommonDir
	if common == "" {
		common = l.GitDir
	}
	if common == "" {
		return ""
	}
	return filepath.Join(common, "config")
}

// WorktreeConfigPath returns `("<GitDir>/config.worktree", true)` when
// `Format.WorktreeConfig` is enabled, or `("", false)` otherwise.
func (l Layout) WorktreeConfigPath() (string, bool) {
	if !l.Format.WorktreeConfig || l.GitDir == "" {
		return "", false
	}
	return filepath.Join(l.GitDir, "config.worktree"), true
}

// ReferenceStorageRoot returns the shared reference storage root selected by
// `Format.RefStoragePayload` when `Format.HasRefStoragePayload` is true
// (resolving relative payloads against `CommonDir`, including an empty payload
// selecting `CommonDir`), or `CommonDir` when no payload is configured.
func (l Layout) ReferenceStorageRoot() string {
	base := l.CommonDir
	if base == "" {
		base = l.GitDir
	}
	if base == "" {
		return ""
	}
	if !l.Format.HasRefStoragePayload {
		return filepath.Clean(base)
	}
	payload := l.Format.RefStoragePayload
	if payload == "" {
		return filepath.Clean(base)
	}
	if filepath.IsAbs(payload) {
		return filepath.Clean(payload)
	}
	return filepath.Clean(filepath.Join(base, payload))
}

// IsLinkedWorktree reports whether l selects a linked worktree view whose
// private repository directory (`GitDir`) is distinct from `CommonDir`.
func (l Layout) IsLinkedWorktree() bool {
	if l.WorktreeID != "" {
		return true
	}
	return l.GitDir != "" && l.CommonDir != "" && filepath.Clean(l.GitDir) != filepath.Clean(l.CommonDir)
}

// ResolveOptions configures exact repository location resolution via [Resolve].
//
// Zero-value fields leave overrides unset and carry literal false/empty
// semantics; [DefaultResolveOptions] returns standard exact resolution defaults.
type ResolveOptions struct {
	WorktreeDir        opt.Val[string]
	CommonDir          opt.Val[string]
	ObjectsDir         opt.Val[string]
	StartingDir        string
	NoImplicitWorktree bool
}

// DefaultResolveOptions returns standard [ResolveOptions].
func DefaultResolveOptions() ResolveOptions {
	return ResolveOptions{}
}

func resolveInputAgainstBase(rawPath, baseDir string) (string, error) {
	if rawPath == "" {
		return "", nil
	}
	if strings.IndexByte(rawPath, 0) >= 0 {
		return "", &InvalidRepositoryInputError{
			Value:  rawPath,
			Reason: "path contains NUL byte",
		}
	}
	if filepath.IsAbs(rawPath) {
		return filepath.Clean(rawPath), nil
	}
	if baseDir != "" {
		return filepath.Clean(filepath.Join(baseDir, rawPath)), nil
	}
	abs, err := filepath.Abs(rawPath)
	if err != nil {
		return "", &StorageFailureError{
			Path:  rawPath,
			Op:    "abs",
			Cause: err,
		}
	}
	return filepath.Clean(abs), nil
}

func trimNonRootTrailingSeps(rawPath string) string {
	if rawPath == "" {
		return ""
	}
	trimmed := strings.TrimRight(rawPath, `/\`)
	if trimmed == "" {
		return rawPath[:1]
	}
	if vol := filepath.VolumeName(rawPath); vol != "" && len(trimmed) <= len(vol) {
		if len(rawPath) > len(vol) {
			return rawPath[:len(vol)+1]
		}
		return vol
	}
	if len(trimmed) == 2 && isASCIIDriveLetter(trimmed[0]) && trimmed[1] == ':' && len(rawPath) > 2 {
		return rawPath[:3]
	}
	return trimmed
}

func isASCIIDriveLetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func recognizeCandidateWithOverrides(
	gitDirCandidate string,
	commonOverride string,
	hasCommonOverride bool,
	objectsOverride string,
	hasObjectsOverride bool,
) (commonDir, objectsDir string, ok bool, err error) {
	headOK, hErr := CheckHeadSignature(filepath.Join(gitDirCandidate, "HEAD"))
	if hErr != nil || !headOK {
		return "", "", false, hErr
	}
	if hasCommonOverride || commonOverride != "" {
		if commonOverride == "" {
			return "", "", false, nil
		}
		commonDir = commonOverride
	} else {
		commonDir, _, err = ResolveCommonDir(gitDirCandidate)
		if err != nil {
			return "", "", false, err
		}
	}
	if hasObjectsOverride || objectsOverride != "" {
		objectsDir = objectsOverride
	} else {
		objectsDir = filepath.Join(commonDir, "objects")
	}
	objOK, oErr := checkRealUserSearchAccess(objectsDir)
	if oErr != nil || !objOK {
		return "", "", false, oErr
	}
	refsOK, rErr := checkRealUserSearchAccess(filepath.Join(commonDir, "refs"))
	if rErr != nil || !refsOK {
		return "", "", false, rErr
	}
	return commonDir, objectsDir, true, nil
}

func finalizeRecognizedLayout(
	gitDirRaw string,
	commonDirRaw string,
	objectsDirRaw string,
	gitFile string,
	startingDir string,
	discoveredContainingDir string,
	worktreeOverride string,
	hasWorktreeOverride bool,
	noImplicitWorktree bool,
	mode layoutResolutionMode,
	provenance DiscoveryProvenance,
) (Layout, error) {
	canonGitDir := fsio.CanonicalizeBestEffort(gitDirRaw)
	canonCommonDir := fsio.CanonicalizeBestEffort(commonDirRaw)
	canonObjectsDir := fsio.CanonicalizeBestEffort(objectsDirRaw)

	fmtOut, wtCfg, err := readRepositoryFormatAndWorktreeSettings(filepath.Join(canonCommonDir, "config"))
	if err != nil {
		return Layout{}, err
	}
	if fmtOut.WorktreeConfig {
		wtCfg, err = overlayWorktreeConfigFile(filepath.Join(canonGitDir, "config.worktree"), wtCfg)
		if err != nil {
			return Layout{}, err
		}
	} else if canonCommonDir != canonGitDir {
		// With a distinct common directory and worktreeConfig disabled, ignore common
		// core.bare and core.worktree.
		wtCfg = worktreeLocationConfig{}
	}

	var worktreeRoot string
	switch {
	case hasWorktreeOverride || worktreeOverride != "":
		if worktreeOverride == "" {
			return Layout{}, &InvalidRepositoryInputError{
				Path:   canonGitDir,
				Field:  "WorktreeDir",
				Value:  "",
				Reason: "the empty string is not a valid worktree path",
			}
		}
		if strings.IndexByte(worktreeOverride, 0) >= 0 {
			return Layout{}, &InvalidRepositoryInputError{
				Path:   canonGitDir,
				Field:  "WorktreeOverride",
				Value:  worktreeOverride,
				Reason: "WorktreeOverride contains NUL byte",
			}
		}
		worktreeRoot = fsio.CanonicalizeBestEffort(worktreeOverride)
	case wtCfg.hasBare && wtCfg.bare:
		worktreeRoot = ""
	case wtCfg.hasWorktree:
		if strings.IndexByte(wtCfg.worktreePath, 0) >= 0 {
			return Layout{}, &InvalidRepositoryInputError{
				Path:   canonGitDir,
				Field:  "core.worktree",
				Value:  wtCfg.worktreePath,
				Reason: "core.worktree contains NUL byte",
			}
		}
		if filepath.IsAbs(wtCfg.worktreePath) {
			worktreeRoot = fsio.CanonicalizeBestEffort(filepath.Clean(wtCfg.worktreePath))
		} else {
			worktreeRoot = fsio.CanonicalizeBestEffort(filepath.Join(canonGitDir, wtCfg.worktreePath))
		}
	default:
		switch mode {
		case modeDiscoveredDotGit:
			worktreeRoot = fsio.CanonicalizeBestEffort(discoveredContainingDir)
		case modeInPlaceBare:
			worktreeRoot = ""
		case modeExact:
			if !noImplicitWorktree && startingDir != "" {
				worktreeRoot = startingDir
			}
		}
	}

	effectiveBare := wtCfg.bare
	if !wtCfg.hasBare {
		effectiveBare = mode == modeInPlaceBare || mode == modeExact
	}
	isBare := worktreeRoot == "" && effectiveBare

	var worktreeID string
	if canonGitDir != canonCommonDir {
		worktreeID = filepath.Base(canonGitDir)
	}

	var discoveredDir string
	if mode == modeDiscoveredDotGit && gitFile == "" && discoveredContainingDir != "" {
		discoveredDir = fsio.CanonicalizeBestEffort(discoveredContainingDir)
	}

	return Layout{
		GitDir:             canonGitDir,
		CommonDir:          canonCommonDir,
		ObjectsDir:         canonObjectsDir,
		WorktreeRoot:       worktreeRoot,
		WorktreeOverride:   worktreeOverride,
		GitFile:            gitFile,
		StartingDir:        startingDir,
		DiscoveredDir:      discoveredDir,
		Bare:               isBare,
		InPlaceDiscovery:   mode == modeInPlaceBare,
		NoImplicitWorktree: noImplicitWorktree,
		WorktreeID:         worktreeID,
		Format:             fmtOut,
		Provenance:         provenance,
	}, nil
}

// Resolve resolves path as an exact `.git` repository directory or `.git`
// location file without searching parent directories, applying ceiling checks,
// or consulting discovery trust.
func Resolve(ctx context.Context, path string, opts ResolveOptions) (Layout, error) {
	return resolveWithTrust(ctx, path, opts, nil)
}

func resolveWithTrust(ctx context.Context, path string, opts ResolveOptions, trust TrustFunc) (Layout, error) {
	if err := checkContext(ctx); err != nil {
		return Layout{}, err
	}
	if strings.IndexByte(opts.StartingDir, 0) >= 0 {
		return Layout{}, &InvalidRepositoryInputError{
			Field:  "StartingDir",
			Value:  opts.StartingDir,
			Reason: "StartingDir contains NUL byte",
		}
	}

	var startingDir string
	if opts.StartingDir != "" {
		absStart, sErr := resolveInputAgainstBase(opts.StartingDir, "")
		if sErr != nil {
			return Layout{}, sErr
		}
		startingDir = fsio.CanonicalizeBestEffort(absStart)
	}

	if path == "" || strings.IndexByte(path, 0) >= 0 {
		return Layout{}, &repository.NoRepositoryError{Location: path}
	}
	resolvedInput, err := resolveInputAgainstBase(path, startingDir)
	if err != nil {
		return Layout{}, err
	}
	hasCommonOverride := opts.CommonDir.IsSet()
	commonOverride, err := resolveInputAgainstBase(opts.CommonDir.ValueOrZero(), startingDir)
	if err != nil {
		return Layout{}, err
	}
	hasObjectsOverride := opts.ObjectsDir.IsSet()
	objectsOverride, err := resolveInputAgainstBase(opts.ObjectsDir.ValueOrZero(), startingDir)
	if err != nil {
		return Layout{}, err
	}
	hasWorktreeOverride := opts.WorktreeDir.IsSet()
	worktreeOverride, err := resolveInputAgainstBase(opts.WorktreeDir.ValueOrZero(), startingDir)
	if err != nil {
		return Layout{}, err
	}

	targetDir, isDir, gfErr := ReadGitFile(resolvedInput)
	if gfErr != nil {
		if errors.Is(gfErr, os.ErrNotExist) {
			return Layout{}, &repository.NoRepositoryError{Location: resolvedInput}
		}
		return Layout{}, gfErr
	}

	var gitFile, gitDirCandidate string
	if isDir {
		gitDirCandidate = resolvedInput
	} else {
		gitFile = canonicalizeParentKeepLeaf(resolvedInput)
		gitDirCandidate = targetDir
	}

	commonDir, objectsDir, ok, recErr := recognizeCandidateWithOverrides(gitDirCandidate, commonOverride, hasCommonOverride, objectsOverride, hasObjectsOverride)
	if recErr != nil {
		return Layout{}, recErr
	}
	if !ok {
		return Layout{}, &repository.NoRepositoryError{Location: resolvedInput}
	}

	if trust != nil {
		canonGitDir := fsio.CanonicalizeBestEffort(gitDirCandidate)
		canonCommonDir := fsio.CanonicalizeBestEffort(commonDir)
		var candWorktreeRoot string
		switch {
		case hasWorktreeOverride && worktreeOverride != "":
			candWorktreeRoot = fsio.CanonicalizeBestEffort(worktreeOverride)
		case gitFile != "" && filepath.Base(gitFile) == ".git":
			candWorktreeRoot = fsio.CanonicalizeBestEffort(filepath.Dir(gitFile))
		case gitFile == "" && filepath.Base(resolvedInput) == ".git":
			candWorktreeRoot = fsio.CanonicalizeBestEffort(filepath.Dir(resolvedInput))
		}
		cand := Candidate{
			Path:         cmp.Or(gitFile, canonGitDir),
			GitDir:       canonGitDir,
			CommonDir:    canonCommonDir,
			WorktreeRoot: candWorktreeRoot,
			GitFile:      gitFile,
			StartingDir:  startingDir,
			IsBare:       candWorktreeRoot == "",
		}
		if tErr := trust(ctx, cand); tErr != nil {
			return Layout{}, tErr
		}
	}

	return finalizeRecognizedLayout(
		gitDirCandidate,
		commonDir,
		objectsDir,
		gitFile,
		startingDir,
		"",
		worktreeOverride,
		hasWorktreeOverride,
		opts.NoImplicitWorktree,
		modeExact,
		ProvenanceExact,
	)
}

func resolveLocalRemoteLayout(ctx context.Context, rawPath string, resOpts ResolveOptions, trust TrustFunc) (Layout, bool, error) {
	trimmed := cmp.Or(trimNonRootTrailingSeps(rawPath), rawPath)
	var firstNoRepo error
	for _, cand := range []string{
		filepath.Join(trimmed, ".git"),
		trimmed,
		filepath.Join(trimmed+".git", ".git"),
		trimmed + ".git",
	} {
		layout, err := resolveWithTrust(ctx, cand, resOpts, trust)
		if err == nil {
			return layout, true, nil
		}
		if errors.Is(err, repository.ErrNoRepository) {
			firstNoRepo = cmp.Or(firstNoRepo, err)
			continue
		}
		return Layout{}, false, err
	}
	if firstNoRepo == nil {
		firstNoRepo = &repository.NoRepositoryError{Location: rawPath}
	}
	return Layout{}, false, firstNoRepo
}
