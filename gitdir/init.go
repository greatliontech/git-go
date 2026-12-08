package gitdir

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/repository"
	refreftable "github.com/greatliontech/git-go/stores/reference/reftable"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

const (
	reftableStubRefsHeads  = "this repository uses the reftable format\n"
	alternateStubRefsHeads = "repository uses alternate refs storage\n"
)

// FilesystemCapabilities records caller-resolved target filesystem properties
// translated into initial `[core]` configuration settings during [Init].
type FilesystemCapabilities struct {
	ExecutableReliable bool
	SymlinksSupported  bool
	CaseInsensitive    bool
	PrecomposeUnicode  opt.Toggle
}

// ExtraFile describes an optional caller-supplied non-part file (such as
// `hooks/*`, `info/exclude`, or `description`) written inside the Git directory
// during [Init].
type ExtraFile struct {
	Path string
	Data []byte
	Mode os.FileMode
}

// ChildDestination declares a nested child repository destination (such as
// `modules/<name>` inside the parent Git directory and an optional child
// worktree directory) owned and published atomically with a populated [Init].
type ChildDestination struct {
	GitDirRel   string
	WorktreeDir string
}

// StagedChildDestination reports the staged and final directory locations for a
// declared [ChildDestination] passed to [PopulateFunc] during [Init].
type StagedChildDestination struct {
	GitDirRel         string
	StagedGitDir      string
	FinalGitDir       string
	StagedWorktreeDir string
	FinalWorktreeDir  string
}

// StagedRepository provides the private staged repository view and staged/final
// directory locations to [PopulateFunc] during [Init].
type StagedRepository struct {
	Repository        *repository.Repository
	Layout            Layout
	StagedGitDir      string
	StagedWorktreeDir string
	FinalGitDir       string
	FinalWorktreeDir  string
	ChildDestinations []StagedChildDestination
}

// OpenGitTree opens a confined [filetree.Tree] rooted at s.StagedGitDir without
// creating missing root directories. The caller owns the returned
// [filetree.Tree] and must call `Close` before [PopulateFunc] returns.
func (s StagedRepository) OpenGitTree(perm fsio.SharedPerm) (filetree.Tree, error) {
	if s.StagedGitDir == "" || strings.IndexByte(s.StagedGitDir, 0) >= 0 {
		return nil, &InvalidRepositoryInputError{
			Path:   s.StagedGitDir,
			Field:  "StagedGitDir",
			Value:  s.StagedGitDir,
			Reason: "staged Git directory is unset",
		}
	}
	return filetree.OpenOS(s.StagedGitDir, filetree.OSOptions{
		Perm:       perm,
		CreateRoot: false,
	})
}

// OpenWorktreeTree opens a confined [filetree.Tree] rooted at
// s.StagedWorktreeDir without creating missing root directories. It fails with
// [*InvalidRepositoryInputError] when s represents a bare repository without a
// staged worktree directory. The caller owns the returned [filetree.Tree] and
// must call `Close` before [PopulateFunc] returns.
func (s StagedRepository) OpenWorktreeTree(perm fsio.SharedPerm) (filetree.Tree, error) {
	if s.StagedWorktreeDir == "" || strings.IndexByte(s.StagedWorktreeDir, 0) >= 0 {
		return nil, &InvalidRepositoryInputError{
			Path:   s.StagedWorktreeDir,
			Field:  "StagedWorktreeDir",
			Value:  s.StagedWorktreeDir,
			Reason: "staged worktree directory is unset",
		}
	}
	return filetree.OpenOS(s.StagedWorktreeDir, filetree.OSOptions{
		Perm:       perm,
		CreateRoot: false,
	})
}

// PopulateFunc populates a staged repository before its recognition signature
// and final atomic publication.
type PopulateFunc func(ctx context.Context, staged StagedRepository) error

// InitOptions configures creating a `.git` directory repository on disk via
// [Init].
//
// Zero-value scalar fields carry literal false/zero semantics (with zero Format
// defaulting to [object.SHA1] and zero InitialBranch defaulting to
// `"refs/heads/master"`); [DefaultInitOptions] supplies standard `.git`
// initialization defaults.
type InitOptions struct {
	Bare                bool
	SeparateGitDir      string
	Format              object.Format
	RefBackend          RefBackend
	RefStoragePayload   opt.Val[string]
	RefStorageOrigin    urlpolicy.Origin
	SubmodulePathConfig bool
	InitialBranch       reference.Name
	InitialConfig       []config.Entry
	Capabilities        FilesystemCapabilities
	InitialRefs         []reference.Update
	ExtraFiles          []ExtraFile
	Alternates          []string
	Adoption            AdoptionOptions
	ChildDestinations   []ChildDestination
	Populate            PopulateFunc
	Open                OpenOptions
}

type initHooks struct {
	checkAtomicRename func(stagingParent, finalDst string) error
	beforeFinalMove   func()
	afterFinalMove    func()
	syncDir           func(string) error
	cleanupSyncDir    func(string) error
	adopt             adoptHooks
}

// DefaultInitOptions returns standard [InitOptions] (`Format: object.SHA1`,
// `RefBackend: RefBackendFiles`, `InitialBranch: "refs/heads/master"`,
// `Capabilities: {ExecutableReliable: true, SymlinksSupported: true}`, and
// `Open: DefaultOpenOptions()`).
func DefaultInitOptions() InitOptions {
	return InitOptions{
		Format:        object.SHA1,
		RefBackend:    RefBackendFiles,
		InitialBranch: reference.MustNewName("refs/heads/master"),
		Capabilities: FilesystemCapabilities{
			ExecutableReliable: true,
			SymlinksSupported:  true,
		},
		Open: DefaultOpenOptions(),
	}
}

func canonicalizeParentKeepLeaf(absPath string) string {
	clean := filepath.Clean(absPath)
	parent := filepath.Dir(clean)
	if parent == clean {
		return clean
	}
	canonParent := fsio.CanonicalizeBestEffort(parent)
	return filepath.Join(canonParent, filepath.Base(clean))
}

func cleanSafeRelSlashPath(rawPath, fieldName, repoPath string) (string, error) {
	if rawPath == "" {
		return "", &InvalidRepositoryInputError{
			Path:   repoPath,
			Field:  fieldName,
			Value:  rawPath,
			Reason: "relative path must not be empty",
		}
	}
	if strings.IndexByte(rawPath, 0) >= 0 || strings.IndexByte(rawPath, '\\') >= 0 {
		return "", &InvalidRepositoryInputError{
			Path:   repoPath,
			Field:  fieldName,
			Value:  rawPath,
			Reason: "path contains NUL or backslash",
		}
	}
	if filepath.IsAbs(rawPath) || strings.HasPrefix(rawPath, "/") || strings.HasSuffix(rawPath, "/") {
		return "", &InvalidRepositoryInputError{
			Path:   repoPath,
			Field:  fieldName,
			Value:  rawPath,
			Reason: "path must be relative without leading or trailing slash",
		}
	}
	for seg := range strings.SplitSeq(rawPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", &InvalidRepositoryInputError{
				Path:   repoPath,
				Field:  fieldName,
				Value:  rawPath,
				Reason: "path contains empty, dot, or parent-traversal segment",
			}
		}
	}
	return path.Clean(rawPath), nil
}

func isPartOwnedGitDirRelPath(cleanSlash string, allowInfoNonAds bool) bool {
	top := cleanSlash
	if slash := strings.IndexByte(cleanSlash, '/'); slash >= 0 {
		top = cleanSlash[:slash]
	}
	if strings.HasPrefix(top, "sharedindex.") {
		return true
	}
	switch top {
	case "objects", "refs", "reftable", "logs", "worktrees",
		"HEAD", "commondir", "gitdir", "config", "config.worktree",
		"index", "packed-refs", "shallow", "locked", "gc.pid", "gc.log":
		return true
	case "info":
		if !allowInfoNonAds {
			return true
		}
		if cleanSlash == "info" || cleanSlash == "info/refs" || cleanSlash == "info/packs" || cleanSlash == "info/grafts" {
			return true
		}
		return false
	default:
		if IsRootRefSyntax(cleanSlash) {
			return true
		}
		return false
	}
}

func validateExtraFiles(repoPath string, extras []ExtraFile, childGitRels []string) ([]string, error) {
	cleaned := make([]string, len(extras))
	for i, ef := range extras {
		rel, err := cleanSafeRelSlashPath(ef.Path, "ExtraFiles.Path", repoPath)
		if err != nil {
			return nil, err
		}
		if isPartOwnedGitDirRelPath(rel, true) {
			return nil, &InvalidRepositoryInputError{
				Path:   repoPath,
				Field:  "ExtraFiles.Path",
				Value:  ef.Path,
				Reason: "extra file path collides with repository-owned part",
			}
		}
		for _, childRel := range childGitRels {
			if rel == childRel || fsio.IsStrictSlashDescendant(rel, childRel) || fsio.IsStrictSlashDescendant(childRel, rel) {
				return nil, &InvalidRepositoryInputError{
					Path:   repoPath,
					Field:  "ExtraFiles.Path",
					Value:  ef.Path,
					Reason: "extra file path overlaps declared ChildDestination",
				}
			}
		}
		for j := range i {
			prev := cleaned[j]
			if rel == prev || fsio.IsStrictSlashDescendant(rel, prev) || fsio.IsStrictSlashDescendant(prev, rel) {
				return nil, &InvalidRepositoryInputError{
					Path:   repoPath,
					Field:  "ExtraFiles.Path",
					Value:  ef.Path,
					Reason: "duplicate or prefix-colliding ExtraFiles path",
				}
			}
		}
		cleaned[i] = rel
	}
	return cleaned, nil
}

func validateInitialBranch(ctx context.Context, branch reference.Name, backend RefBackend, openOpts OpenOptions) (reference.Name, error) {
	if branch.IsZero() {
		return reference.MustNewName("refs/heads/master"), nil
	}
	raw := branch.String()
	parsed, err := reference.NewName(raw)
	if err != nil {
		return reference.Name{}, err
	}
	if !strings.HasPrefix(raw, "refs/heads/") || len(raw) == len("refs/heads/") {
		return reference.Name{}, &reference.InvalidNameError{
			Name:   raw,
			Reason: `initial branch must begin with "refs/heads/"`,
		}
	}
	if IsMetadataPath(raw) || !files.IsSafeRelativeRefPath(raw) {
		return reference.Name{}, &reference.InvalidNameError{
			Name:   raw,
			Reason: "initial branch violates physical .git layout safety",
		}
	}

	preCtx := context.WithoutCancel(ctx)
	validators := []reference.Validator{
		reference.NormalizeValidator(openOpts.Repository.ReferenceValidator),
	}
	if backend == RefBackendFiles {
		validators = append(validators, reference.NormalizeValidator(openOpts.References.Files.Validator))
	} else {
		validators = append(validators, reference.NormalizeValidator(openOpts.References.Reftable.Validator))
	}
	headName := reference.MustNewName("HEAD")
	for _, v := range validators {
		if v == nil {
			continue
		}
		if vErr := v.Validate(preCtx, reference.ValidationRequest{
			Op:           reference.ValidateOpLookup,
			OriginalName: parsed,
		}); vErr != nil {
			if errors.Is(vErr, reference.ErrInvalidName) {
				return reference.Name{}, vErr
			}
			return reference.Name{}, &reference.InvalidNameError{
				Name:   raw,
				Reason: vErr.Error(),
			}
		}
		if vErr := v.Validate(preCtx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateOperand,
			OriginalName: headName,
			Old:          reference.ExpectNoRef(),
			New:          reference.SetSymbolic(parsed),
			NoDeref:      true,
		}); vErr != nil {
			if errors.Is(vErr, reference.ErrInvalidName) {
				return reference.Name{}, vErr
			}
			return reference.Name{}, &reference.InvalidNameError{
				Name:   raw,
				Reason: vErr.Error(),
			}
		}
	}
	return parsed, nil
}

func buildInitialConfigBytes(
	ctx context.Context,
	finalCommonDir string,
	finalGitDir string,
	finalWorktreeDir string,
	format object.Format,
	backend RefBackend,
	hasPayload bool,
	payload string,
	submodulePathConfig bool,
	bare bool,
	caps FilesystemCapabilities,
	initialEntries []config.Entry,
	hasMappingTable bool,
) ([]byte, RepositoryFormat, error) {
	finalConfigPath := filepath.Join(finalCommonDir, "config")
	origin := config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  finalConfigPath,
	}

	var (
		data                        []byte
		hasExplicitVersion          bool
		explicitVersion             int
		hasInitialSubmodulePathCfg  bool
		initialSubmodulePathCfgBool bool
		hasInitialPrecompose        bool
		hasV1ExtensionInInitial     bool
	)

	for _, entry := range initialEntries {
		op := config.EditOp{
			Kind:      config.EditAdd,
			Key:       entry.Key,
			Value:     entry.Value,
			Valueless: entry.Valueless,
		}
		if err := config.ValidateEditOp(op); err != nil {
			return nil, RepositoryFormat{}, err
		}

		validKey, _ := entry.Key.Validate()
		switch {
		case validKey.Section() == "core" && !validKey.HasSubsection():
			switch validKey.Name() {
			case "repositoryformatversion":
				v, sErr := entry.Signed(32)
				if sErr != nil {
					return nil, RepositoryFormat{}, sErr
				}
				if v != 0 && v != 1 {
					return nil, RepositoryFormat{}, &repository.UnsupportedFormatError{
						Location:    finalConfigPath,
						Declaration: "core.repositoryformatversion",
						Value:       formatEntryValueLabel(entry),
						Version:     int(v),
						HasVersion:  true,
						Reason:      fmt.Sprintf("expected repositoryformatversion 0 or 1, got %d", v),
					}
				}
				hasExplicitVersion = true
				explicitVersion = int(v)

			case "bare":
				b, bErr := entry.Bool()
				if bErr != nil {
					return nil, RepositoryFormat{}, bErr
				}
				if b != bare {
					return nil, RepositoryFormat{}, &InvalidRepositoryInputError{
						Path:   finalConfigPath,
						Field:  "InitialConfig",
						Value:  "core.bare=" + formatEntryValueLabel(entry),
						Reason: "initial core.bare contradicts InitOptions.Bare",
					}
				}

			case "worktree":
				wtVal, sErr := entry.StringValue()
				if sErr != nil {
					return nil, RepositoryFormat{}, sErr
				}
				if bare {
					return nil, RepositoryFormat{}, &InvalidRepositoryInputError{
						Path:   finalConfigPath,
						Field:  "InitialConfig",
						Value:  "core.worktree=" + wtVal,
						Reason: "core.worktree is not permitted when Bare is true",
					}
				}
				var resolvedWT string
				if filepath.IsAbs(wtVal) {
					resolvedWT = canonicalizeParentKeepLeaf(wtVal)
				} else {
					resolvedWT = canonicalizeParentKeepLeaf(filepath.Join(finalGitDir, wtVal))
				}
				if resolvedWT != finalWorktreeDir {
					return nil, RepositoryFormat{}, &InvalidRepositoryInputError{
						Path:   finalConfigPath,
						Field:  "InitialConfig",
						Value:  "core.worktree=" + wtVal,
						Reason: fmt.Sprintf("initial core.worktree %q contradicts target worktree %q", resolvedWT, finalWorktreeDir),
					}
				}

			case "precomposeunicode":
				hasInitialPrecompose = true
			}

		case validKey.Section() == "extensions":
			ext := validKey.Name()
			if validKey.HasSubsection() {
				ext = validKey.Subsection() + "." + validKey.Name()
			}
			switch ext {
			case "noop", "preciousobjects", "partialclone", "worktreeconfig":
				// v0-compatible extensions; syntax/type checked below.
			case "objectformat":
				hasV1ExtensionInInitial = true
				if entry.Valueless {
					return nil, RepositoryFormat{}, &repository.UnsupportedFormatError{
						Location:    finalConfigPath,
						Declaration: "extensions.objectFormat",
						Value:       "<valueless>",
						Reason:      "extensions.objectFormat requires a hash format name",
					}
				}
				f, fErr := object.ParseFormat(entry.Value)
				if fErr != nil || !f.Valid() {
					return nil, RepositoryFormat{}, &repository.UnsupportedFormatError{
						Location:    finalConfigPath,
						Declaration: "extensions.objectFormat",
						Value:       entry.Value,
						Reason:      fmt.Sprintf("unknown object format %q", entry.Value),
					}
				}
				if f != format {
					return nil, RepositoryFormat{}, &InvalidRepositoryInputError{
						Path:   finalConfigPath,
						Field:  "InitialConfig",
						Value:  "extensions.objectFormat=" + entry.Value,
						Reason: fmt.Sprintf("initial extensions.objectFormat %q contradicts target Format %q", f, format),
					}
				}
			case "refstorage":
				hasV1ExtensionInInitial = true
				if entry.Valueless {
					return nil, RepositoryFormat{}, &repository.UnsupportedFormatError{
						Location:    finalConfigPath,
						Declaration: "extensions.refStorage",
						Value:       "<valueless>",
						Reason:      "extensions.refStorage requires a value",
					}
				}
				rb, pl, hasPL, pErr := ParseRefStorageURI(entry.Value)
				if pErr != nil {
					return nil, RepositoryFormat{}, pErr
				}
				if rb != backend || hasPL != hasPayload || (hasPayload && pl != payload) {
					return nil, RepositoryFormat{}, &InvalidRepositoryInputError{
						Path:   finalConfigPath,
						Field:  "InitialConfig",
						Value:  "extensions.refStorage=" + entry.Value,
						Reason: "initial extensions.refStorage contradicts target reference backend settings",
					}
				}
			case "submodulepathconfig":
				hasV1ExtensionInInitial = true
				b, ok := config.ParseBool(entry.Value, entry.Valueless)
				if !ok {
					return nil, RepositoryFormat{}, &repository.UnsupportedFormatError{
						Location:    finalConfigPath,
						Declaration: "extensions.submodulePathConfig",
						Value:       formatEntryValueLabel(entry),
						Reason:      "invalid boolean value for extensions.submodulePathConfig",
					}
				}
				hasInitialSubmodulePathCfg = true
				initialSubmodulePathCfgBool = b
			default:
				hasV1ExtensionInInitial = true
			}
		}

		var eErr error
		data, eErr = config.EditBytesContext(ctx, data, origin, op)
		if eErr != nil {
			return nil, RepositoryFormat{}, eErr
		}
	}

	effSubmodulePathCfg := submodulePathConfig
	if hasInitialSubmodulePathCfg {
		effSubmodulePathCfg = initialSubmodulePathCfgBool
	}

	needsV1 := format != object.SHA1 ||
		backend != RefBackendFiles ||
		hasPayload ||
		effSubmodulePathCfg ||
		hasV1ExtensionInInitial

	if hasExplicitVersion && explicitVersion == 0 && needsV1 {
		return nil, RepositoryFormat{}, &InvalidRepositoryInputError{
			Path:   finalConfigPath,
			Field:  "InitialConfig",
			Value:  "core.repositoryformatversion=0",
			Reason: "core.repositoryformatversion=0 contradicts version-1 format extensions",
		}
	}

	targetVersion := 0
	if needsV1 || (hasExplicitVersion && explicitVersion == 1) {
		targetVersion = 1
	}

	setSingle := func(sec, name, val string) error {
		var err error
		data, err = config.EditBytesContext(ctx, data, origin, config.EditOp{
			Kind:  config.EditReplaceAll,
			Key:   config.MustNewKey(sec, "", name),
			Value: val,
		})
		return err
	}

	if err := setSingle("core", "repositoryformatversion", strconv.Itoa(targetVersion)); err != nil {
		return nil, RepositoryFormat{}, err
	}
	if err := setSingle("core", "filemode", strconv.FormatBool(caps.ExecutableReliable)); err != nil {
		return nil, RepositoryFormat{}, err
	}
	if bare {
		if err := setSingle("core", "bare", "true"); err != nil {
			return nil, RepositoryFormat{}, err
		}
	} else {
		if err := setSingle("core", "bare", "false"); err != nil {
			return nil, RepositoryFormat{}, err
		}
		if finalGitDir != filepath.Join(finalWorktreeDir, ".git") {
			if err := setSingle("core", "worktree", finalWorktreeDir); err != nil {
				return nil, RepositoryFormat{}, err
			}
		}
	}
	if !caps.SymlinksSupported {
		if err := setSingle("core", "symlinks", "false"); err != nil {
			return nil, RepositoryFormat{}, err
		}
	}
	if caps.CaseInsensitive {
		if err := setSingle("core", "ignorecase", "true"); err != nil {
			return nil, RepositoryFormat{}, err
		}
	}
	if !hasInitialPrecompose {
		if precomp, ok := caps.PrecomposeUnicode.Get(); ok {
			if err := setSingle("core", "precomposeunicode", strconv.FormatBool(precomp)); err != nil {
				return nil, RepositoryFormat{}, err
			}
		}
	}

	if format == object.SHA256 {
		if err := setSingle("extensions", "objectformat", "sha256"); err != nil {
			return nil, RepositoryFormat{}, err
		}
	}
	if hasPayload {
		if err := setSingle("extensions", "refstorage", backend.String()+"://"+payload); err != nil {
			return nil, RepositoryFormat{}, err
		}
	} else if backend == RefBackendReftable {
		if err := setSingle("extensions", "refstorage", "reftable"); err != nil {
			return nil, RepositoryFormat{}, err
		}
	}
	if submodulePathConfig && !hasInitialSubmodulePathCfg {
		if err := setSingle("extensions", "submodulepathconfig", "true"); err != nil {
			return nil, RepositoryFormat{}, err
		}
	}

	parsedFmt, _, err := parseRepositoryFormatAndWorktreeSettings(data, finalConfigPath)
	if err != nil {
		return nil, RepositoryFormat{}, err
	}
	if parsedFmt.CompatObjectFormat.Valid() && !hasMappingTable {
		return nil, RepositoryFormat{}, &repository.UnsupportedFormatError{
			Location:    finalConfigPath,
			Declaration: "extensions.compatObjectFormat",
			Value:       parsedFmt.CompatObjectFormat.String(),
			Version:     parsedFmt.Version,
			HasVersion:  parsedFmt.HasVersion,
			Reason:      "extensions.compatObjectFormat requires hash translation support (Open.Repository.MappingTable)",
		}
	}
	return data, parsedFmt, nil
}

func validateStagedConfigBeforePublish(
	stagedGitDir string,
	finalCommonDir string,
	finalGitDir string,
	finalWorktreeDir string,
	effFormat object.Format,
	opts InitOptions,
) (RepositoryFormat, error) {
	stagedConfigPath := filepath.Join(stagedGitDir, "config")
	finalConfigPath := filepath.Join(finalCommonDir, "config")
	fi, lErr := os.Lstat(stagedConfigPath)
	if lErr != nil {
		if fsio.IsMissingOrNotDir(lErr) {
			return RepositoryFormat{}, &InvalidRepositoryInputError{
				Path:   finalConfigPath,
				Field:  "config",
				Reason: "staged repository config is missing after population",
			}
		}
		return RepositoryFormat{}, &StorageFailureError{Path: stagedConfigPath, Op: "lstat", Cause: lErr}
	}
	if !fi.Mode().IsRegular() {
		return RepositoryFormat{}, &InvalidRepositoryInputError{
			Path:   finalConfigPath,
			Field:  "config",
			Reason: "staged repository config is not a regular file",
		}
	}
	_, raw, rErr := fsio.ReadNonDir(stagedConfigPath)
	if rErr != nil {
		return RepositoryFormat{}, &StorageFailureError{Path: stagedConfigPath, Op: "read", Cause: rErr}
	}

	parsedFmt, wtCfg, pErr := parseRepositoryFormatAndWorktreeSettings(raw, finalConfigPath)
	if pErr != nil {
		return RepositoryFormat{}, pErr
	}
	if !parsedFmt.HasVersion {
		return RepositoryFormat{}, &InvalidRepositoryInputError{
			Path:   finalConfigPath,
			Field:  "core.repositoryformatversion",
			Reason: "staged config missing core.repositoryformatversion",
		}
	}
	if parsedFmt.WorktreeConfig {
		ov, oErr := overlayWorktreeConfigFile(filepath.Join(stagedGitDir, "config.worktree"), wtCfg)
		if oErr != nil {
			return RepositoryFormat{}, oErr
		}
		wtCfg = ov
	}
	if !wtCfg.hasBare || wtCfg.bare != opts.Bare {
		return RepositoryFormat{}, &InvalidRepositoryInputError{
			Path:   finalConfigPath,
			Field:  "core.bare",
			Reason: "staged core.bare contradicts InitOptions.Bare",
		}
	}
	if opts.Bare {
		if wtCfg.hasWorktree {
			return RepositoryFormat{}, &InvalidRepositoryInputError{
				Path:   finalConfigPath,
				Field:  "core.worktree",
				Value:  wtCfg.worktreePath,
				Reason: "core.worktree is not permitted when Bare is true",
			}
		}
	} else {
		needExplicitWT := finalGitDir != filepath.Join(finalWorktreeDir, ".git")
		if needExplicitWT && !wtCfg.hasWorktree {
			return RepositoryFormat{}, &InvalidRepositoryInputError{
				Path:   finalConfigPath,
				Field:  "core.worktree",
				Reason: "staged config missing core.worktree for separate Git directory",
			}
		}
		if wtCfg.hasWorktree {
			var resolvedWT string
			if filepath.IsAbs(wtCfg.worktreePath) {
				resolvedWT = canonicalizeParentKeepLeaf(wtCfg.worktreePath)
			} else {
				resolvedWT = canonicalizeParentKeepLeaf(filepath.Join(finalGitDir, wtCfg.worktreePath))
			}
			if resolvedWT != finalWorktreeDir {
				return RepositoryFormat{}, &InvalidRepositoryInputError{
					Path:   finalConfigPath,
					Field:  "core.worktree",
					Value:  wtCfg.worktreePath,
					Reason: fmt.Sprintf("staged core.worktree %q contradicts target worktree %q", resolvedWT, finalWorktreeDir),
				}
			}
		}
	}
	if parsedFmt.ObjectFormat != effFormat {
		return RepositoryFormat{}, &InvalidRepositoryInputError{
			Path:   finalConfigPath,
			Field:  "extensions.objectFormat",
			Value:  parsedFmt.ObjectFormat.String(),
			Reason: fmt.Sprintf("staged extensions.objectFormat %q contradicts initialized object format %q", parsedFmt.ObjectFormat, effFormat),
		}
	}
	if parsedFmt.RefBackend != opts.RefBackend ||
		parsedFmt.HasRefStoragePayload != opts.RefStoragePayload.IsSet() ||
		(opts.RefStoragePayload.IsSet() && parsedFmt.RefStoragePayload != opts.RefStoragePayload.ValueOrZero()) {
		return RepositoryFormat{}, &InvalidRepositoryInputError{
			Path:   finalConfigPath,
			Field:  "extensions.refStorage",
			Reason: "staged extensions.refStorage contradicts initialized reference backend settings",
		}
	}
	if parsedFmt.CompatObjectFormat.Valid() {
		if opts.Open.Repository.MappingTable == nil {
			return RepositoryFormat{}, &repository.UnsupportedFormatError{
				Location:    finalConfigPath,
				Declaration: "extensions.compatObjectFormat",
				Value:       parsedFmt.CompatObjectFormat.String(),
				Version:     parsedFmt.Version,
				HasVersion:  parsedFmt.HasVersion,
				Reason:      "extensions.compatObjectFormat requires hash translation support (Open.Repository.MappingTable)",
			}
		}
		if opts.Open.Repository.MappingTable.CompatFormat() != parsedFmt.CompatObjectFormat {
			return RepositoryFormat{}, &repository.InconsistentPartsError{
				Part:           "MappingTable",
				ExpectedFormat: parsedFmt.CompatObjectFormat,
				ActualFormat:   opts.Open.Repository.MappingTable.CompatFormat(),
				Reason:         "Open.Repository.MappingTable compatibility format disagrees with staged extensions.compatObjectFormat",
			}
		}
	}
	return parsedFmt, nil
}

type destinationState struct {
	existedEmpty bool
	existingMode os.FileMode
}

func classifyOccupiedDestination(destPath string) error {
	ok, err := isRecognizableRepositoryAt(destPath)
	if err != nil {
		return err
	}
	if ok {
		return &repository.ExistsError{Location: destPath}
	}
	// Check if an obstructing ancestor is a recognizable repository or file.
	cur := filepath.Clean(destPath)
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		fi, lErr := os.Lstat(parent)
		if lErr == nil && !fi.IsDir() {
			if ancOK, aErr := isRecognizableRepositoryAt(parent); aErr == nil && ancOK {
				return &repository.ExistsError{Location: parent}
			}
			return &LocationOccupiedError{
				Path:   destPath,
				Reason: fmt.Sprintf("ancestor %q is not a directory", parent),
			}
		}
		cur = parent
	}
	return &LocationOccupiedError{
		Path:   destPath,
		Reason: "destination already exists and is not an empty directory",
	}
}

func inspectOwnedDestination(destPath string) (destinationState, error) {
	clean := filepath.Clean(destPath)
	if isRootOrDotPath(clean) {
		return destinationState{}, &StorageFailureError{
			Path:  destPath,
			Op:    "atomic-rename",
			Cause: errors.New("missing capability: cannot atomically install root directory"),
		}
	}
	fi, err := os.Lstat(clean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Verify no existing ancestor is a non-directory file.
			cur := filepath.Dir(clean)
			for {
				pFI, pErr := os.Stat(cur)
				if pErr == nil {
					if !pFI.IsDir() {
						return destinationState{}, classifyOccupiedDestination(clean)
					}
					break
				}
				if fsio.IsNotDir(pErr) {
					return destinationState{}, classifyOccupiedDestination(clean)
				}
				if !errors.Is(pErr, os.ErrNotExist) {
					return destinationState{}, &StorageFailureError{Path: cur, Op: "stat", Cause: pErr}
				}
				next := filepath.Dir(cur)
				if next == cur {
					break
				}
				cur = next
			}
			return destinationState{}, nil
		}
		if fsio.IsNotDir(err) {
			return destinationState{}, classifyOccupiedDestination(clean)
		}
		return destinationState{}, &StorageFailureError{Path: clean, Op: "lstat", Cause: err}
	}

	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return destinationState{}, classifyOccupiedDestination(clean)
	}

	ok, rErr := isRecognizableRepositoryAt(clean)
	if rErr != nil {
		return destinationState{}, rErr
	}
	if ok {
		return destinationState{}, &repository.ExistsError{Location: clean}
	}

	entries, dErr := fsio.ReadDir(clean)
	if dErr != nil {
		return destinationState{}, &StorageFailureError{Path: clean, Op: "readdir", Cause: dErr}
	}
	if len(entries) > 0 {
		return destinationState{}, &LocationOccupiedError{
			Path:   clean,
			Reason: "destination directory is not empty",
		}
	}
	return destinationState{
		existedEmpty: true,
		existingMode: fi.Mode(),
	}, nil
}

func verifySymlinkFreeAncestorsForCreate(ctx context.Context, targetPath, subject string) error {
	_, _, err := inspectSymlinkFreeTarget(ctx, targetPath, subject)
	return err
}

func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

type payloadPlacement uint8

const (
	payloadPlacementNone payloadPlacement = iota
	payloadPlacementInternalCommon
	payloadPlacementInternalSubdir
	payloadPlacementInsideWorktree
	payloadPlacementExternal
)

func admitPayloadForInit(
	ctx context.Context,
	finalCommonDir string,
	finalGitDir string,
	finalWorktreeDir string,
	allChildWorktrees []string,
	extraRelPaths []string,
	childGitRels []string,
	opts InitOptions,
) (finalRefRoot string, placement payloadPlacement, payloadWTSubRel string, destState destinationState, err error) {
	rawPayload, ok := opts.RefStoragePayload.Get()
	if !ok {
		return finalCommonDir, payloadPlacementNone, "", destinationState{}, nil
	}
	if rawPayload != "" && !filepath.IsAbs(rawPayload) {
		if sErr := checkNoRelativeSymlinkTraversal(ctx, finalCommonDir, rawPayload); sErr != nil {
			return "", payloadPlacementNone, "", destinationState{}, sErr
		}
	}

	if rawPayload == "" {
		finalRefRoot = filepath.Clean(finalCommonDir)
	} else if filepath.IsAbs(rawPayload) {
		finalRefRoot = filepath.Clean(rawPayload)
	} else {
		finalRefRoot = filepath.Clean(filepath.Join(finalCommonDir, rawPayload))
	}

	if rawPayload != "" && fsio.IsPathWithinRoot(finalRefRoot, finalCommonDir) {
		if rel, relErr := filepath.Rel(finalCommonDir, finalRefRoot); relErr == nil && rel != "." {
			if sErr := checkNoRelativeSymlinkTraversal(ctx, finalCommonDir, rel); sErr != nil {
				return "", payloadPlacementNone, "", destinationState{}, sErr
			}
		}
	}

	var allWorktreeRoots []string
	if finalWorktreeDir != "" {
		allWorktreeRoots = append(allWorktreeRoots, finalWorktreeDir)
	}
	allWorktreeRoots = append(allWorktreeRoots, allChildWorktrees...)

	// Only treat the payload as internal when its lexical path (without resolving
	// symlinks) equals or lies strictly inside finalCommonDir/finalGitDir outside
	// worktree roots.
	if finalRefRoot == finalCommonDir {
		if sErr := verifySymlinkFreeAncestorsForCreate(ctx, finalRefRoot, "reference storage payload root"); sErr != nil {
			return "", payloadPlacementNone, "", destinationState{}, sErr
		}
		if opts.RefBackend == RefBackendFiles {
			return "", payloadPlacementNone, "", destinationState{}, &InvalidRepositoryInputError{
				Path:   finalRefRoot,
				Field:  "RefStoragePayload",
				Value:  rawPayload,
				Reason: "files reference storage payload collides with common directory recognition stubs",
			}
		}
		if bErr := checkPayloadWithinAccessBoundary(finalRefRoot, "", opts.Open.References.Files.AccessBoundary); bErr != nil {
			return "", payloadPlacementNone, "", destinationState{}, bErr
		}
		return finalCommonDir, payloadPlacementInternalCommon, "", destinationState{}, nil
	}

	inAdmin := isInternalAdminStorageRoot(finalRefRoot, finalGitDir, finalCommonDir, allWorktreeRoots)
	if inAdmin {
		if sErr := verifySymlinkFreeAncestorsForCreate(ctx, finalRefRoot, "reference storage payload root"); sErr != nil {
			return "", payloadPlacementNone, "", destinationState{}, sErr
		}
		rel, relErr := filepath.Rel(finalCommonDir, finalRefRoot)
		if relErr != nil {
			return "", payloadPlacementNone, "", destinationState{}, &InvalidRepositoryInputError{
				Path:   finalRefRoot,
				Field:  "RefStoragePayload",
				Value:  rawPayload,
				Reason: relErr.Error(),
			}
		}
		relSlash := filepath.ToSlash(rel)
		if isPartOwnedGitDirRelPath(relSlash, false) {
			return "", payloadPlacementNone, "", destinationState{}, &InvalidRepositoryInputError{
				Path:   finalRefRoot,
				Field:  "RefStoragePayload",
				Value:  rawPayload,
				Reason: "reference storage payload collides with repository-owned part or recognition stubs",
			}
		}
		for _, ef := range extraRelPaths {
			if relSlash == ef || fsio.IsStrictSlashDescendant(relSlash, ef) || fsio.IsStrictSlashDescendant(ef, relSlash) {
				return "", payloadPlacementNone, "", destinationState{}, &InvalidRepositoryInputError{
					Path:   finalRefRoot,
					Field:  "RefStoragePayload",
					Value:  rawPayload,
					Reason: "reference storage payload collides with ExtraFiles",
				}
			}
		}
		for _, cr := range childGitRels {
			if relSlash == cr || fsio.IsStrictSlashDescendant(relSlash, cr) || fsio.IsStrictSlashDescendant(cr, relSlash) {
				return "", payloadPlacementNone, "", destinationState{}, &InvalidRepositoryInputError{
					Path:   finalRefRoot,
					Field:  "RefStoragePayload",
					Value:  rawPayload,
					Reason: "reference storage payload overlaps ChildDestination",
				}
			}
		}
		if bErr := checkPayloadWithinAccessBoundary(finalRefRoot, "", opts.Open.References.Files.AccessBoundary); bErr != nil {
			return "", payloadPlacementNone, "", destinationState{}, bErr
		}
		return finalRefRoot, payloadPlacementInternalSubdir, "", destinationState{}, nil
	}

	// External local-path admission.
	origin := opts.RefStorageOrigin
	if origin == (urlpolicy.Origin{}) {
		origin = urlpolicy.Origin{
			Kind:   urlpolicy.OriginRemoteConfig,
			Source: filepath.Join(finalCommonDir, "config"),
			Key:    "extensions.refStorage",
			Base:   finalCommonDir,
		}
	} else if origin.Base == "" {
		origin.Base = finalCommonDir
	}
	if uErr := urlpolicy.Check(ctx, opts.Open.URLPolicy, urlpolicy.URLCheckRequest{
		Target: finalRefRoot,
		Origin: origin,
	}); uErr != nil {
		return "", payloadPlacementNone, "", destinationState{}, uErr
	}
	if opts.Open.TreeSupplier == nil {
		return "", payloadPlacementNone, "", destinationState{}, &filetree.OutsideRootError{
			Path:   finalRefRoot,
			Reason: "external reference storage payload requires Open.TreeSupplier",
		}
	}

	suppliedTree, tErr := opts.Open.TreeSupplier.OpenTree(ctx, finalRefRoot)
	if tErr != nil {
		if !errors.Is(tErr, filetree.ErrNoEntry) && !errors.Is(tErr, os.ErrNotExist) {
			return "", payloadPlacementNone, "", destinationState{}, tErr
		}
	} else if suppliedTree == nil {
		return "", payloadPlacementNone, "", destinationState{}, &filetree.OutsideRootError{
			Path:   finalRefRoot,
			Reason: "TreeSupplier returned nil Tree",
		}
	} else {
		_ = suppliedTree.Close()
	}

	if sErr := verifySymlinkFreeAncestorsForCreate(ctx, finalRefRoot, "reference storage payload root"); sErr != nil {
		return "", payloadPlacementNone, "", destinationState{}, sErr
	}
	if bErr := checkPayloadWithinAccessBoundary(finalRefRoot, "", opts.Open.References.Files.AccessBoundary); bErr != nil {
		return "", payloadPlacementNone, "", destinationState{}, bErr
	}

	// Canonical alias and owned-part collision checks.
	canonRefCompare := canonicalizeParentKeepLeaf(finalRefRoot)
	for _, adminRoot := range []string{finalCommonDir, finalGitDir} {
		if adminRoot == "" {
			continue
		}
		if fsio.IsPathWithinRoot(canonRefCompare, adminRoot) || fsio.IsPathWithinRoot(adminRoot, canonRefCompare) {
			return "", payloadPlacementNone, "", destinationState{}, &InvalidRepositoryInputError{
				Path:   finalRefRoot,
				Field:  "RefStoragePayload",
				Value:  rawPayload,
				Reason: "external reference storage payload aliases or overlaps repository Git directory",
			}
		}
	}
	for _, cwt := range allChildWorktrees {
		if cwt == "" {
			continue
		}
		if fsio.IsPathWithinRoot(canonRefCompare, cwt) || fsio.IsPathWithinRoot(cwt, canonRefCompare) {
			return "", payloadPlacementNone, "", destinationState{}, &InvalidRepositoryInputError{
				Path:   finalRefRoot,
				Field:  "RefStoragePayload",
				Value:  rawPayload,
				Reason: "external reference storage payload overlaps ChildDestination worktree",
			}
		}
	}

	if finalWorktreeDir != "" {
		if fsio.IsPathWithinRoot(finalWorktreeDir, canonRefCompare) {
			return "", payloadPlacementNone, "", destinationState{}, &InvalidRepositoryInputError{
				Path:   finalRefRoot,
				Field:  "RefStoragePayload",
				Value:  rawPayload,
				Reason: "external reference storage payload equals or contains worktree root",
			}
		}
		dotGitInWT := filepath.Join(finalWorktreeDir, ".git")
		if fsio.IsPathWithinRoot(canonRefCompare, dotGitInWT) || fsio.IsPathWithinRoot(dotGitInWT, canonRefCompare) {
			return "", payloadPlacementNone, "", destinationState{}, &InvalidRepositoryInputError{
				Path:   finalRefRoot,
				Field:  "RefStoragePayload",
				Value:  rawPayload,
				Reason: "external reference storage payload overlaps worktree .git entry",
			}
		}
		if fsio.IsStrictDescendant(canonRefCompare, finalWorktreeDir) {
			relToWT, _ := filepath.Rel(finalWorktreeDir, canonRefCompare)
			return canonRefCompare, payloadPlacementInsideWorktree, relToWT, destinationState{}, nil
		}
	}

	ds, oErr := inspectOwnedDestination(finalRefRoot)
	if oErr != nil {
		return "", payloadPlacementNone, "", destinationState{}, oErr
	}
	return finalRefRoot, payloadPlacementExternal, "", ds, nil
}

func writeNewStagedFileDurable(path string, data []byte, baseMode os.FileMode, perm fsio.SharedPerm, exactMode bool) error {
	if err := fsio.EnsureDir(filepath.Dir(path), perm); err != nil {
		return &StorageFailureError{Path: filepath.Dir(path), Op: "mkdir", Cause: err}
	}
	f, err := fsio.OpenExclNoFollow(path, 0o600)
	if err != nil {
		return &StorageFailureError{Path: path, Op: "create", Cause: err}
	}
	fileID, _, _ := fsio.IdentityAndModeOfFile(f)
	cleanup := func() {
		_ = fsio.UnlinkOwnedOpenFile(path, f, fileID)
	}
	if len(data) > 0 {
		if _, wErr := f.Write(data); wErr != nil {
			cleanup()
			return &StorageFailureError{Path: path, Op: "write", Cause: wErr}
		}
	}
	targetMode := baseMode & 0o777
	if targetMode == 0 {
		targetMode = 0o644
	}
	if !exactMode || !perm.IsUmask() {
		targetMode = fsio.CalcSharedPerm(perm, targetMode, false)
	}
	if chErr := f.Chmod(targetMode & 0o777); chErr != nil {
		cleanup()
		return &StorageFailureError{Path: path, Op: "chmod", Cause: chErr}
	}
	if sErr := fsio.SyncFile(f); sErr != nil {
		cleanup()
		return &StorageFailureError{Path: path, Op: "fsync", Cause: sErr}
	}
	if cErr := f.Close(); cErr != nil {
		_ = fsio.UnlinkOwnedOpenFile(path, nil, fileID)
		return &StorageFailureError{Path: path, Op: "close", Cause: cErr}
	}
	return nil
}

func syncRegularFileDurable(path string) error {
	err := fsio.SyncRegularNoFollow(path)
	if err == nil || fsio.IsMissingOrNotDir(err) {
		return nil
	}
	op := "fsync"
	var pe *os.PathError
	if errors.As(err, &pe) && pe.Op == "open" {
		op = "open"
	}
	return &StorageFailureError{Path: path, Op: op, Cause: err}
}

func syncTreeDurable(root string, syncDirFn func(string) error) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return nil
		}
		return &StorageFailureError{Path: root, Op: "readdir", Cause: err}
	}
	for _, ent := range entries {
		child := filepath.Join(root, ent.Name())
		fi, lErr := os.Lstat(child)
		if lErr != nil {
			if fsio.IsMissingOrNotDir(lErr) {
				continue
			}
			return &StorageFailureError{Path: child, Op: "lstat", Cause: lErr}
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if fi.IsDir() {
			if dErr := syncTreeDurable(child, syncDirFn); dErr != nil {
				return dErr
			}
			continue
		}
		if fi.Mode().IsRegular() {
			if fErr := syncRegularFileDurable(child); fErr != nil {
				return fErr
			}
		}
	}
	if sErr := syncDirFn(root); sErr != nil {
		return &StorageFailureError{Path: root, Op: "sync-dir", Cause: sErr}
	}
	return nil
}

func ensureParentDirsOwned(
	destPath string,
	perm fsio.SharedPerm,
	syncDirFn func(string) error,
	owned *[]OwnedEntry,
) error {
	parent := filepath.Dir(filepath.Clean(destPath))
	var missing []string
	cur := parent
	for {
		if cur == "" || cur == "." || filepath.Dir(cur) == cur {
			break
		}
		fi, err := os.Lstat(cur)
		if err == nil {
			if !fi.IsDir() {
				return classifyOccupiedDestination(destPath)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			if fsio.IsNotDir(err) {
				return classifyOccupiedDestination(destPath)
			}
			return &StorageFailureError{Path: cur, Op: "lstat", Cause: err}
		}
		missing = append(missing, cur)
		cur = filepath.Dir(cur)
	}
	slices.Reverse(missing)
	for _, dir := range missing {
		if err := os.Mkdir(dir, 0o777); err != nil {
			if errors.Is(err, os.ErrExist) {
				if fi, stErr := os.Lstat(dir); stErr == nil && fi.IsDir() {
					continue
				}
				return classifyOccupiedDestination(destPath)
			}
			return &StorageFailureError{Path: dir, Op: "mkdir", Cause: err}
		}
		if !perm.IsUmask() {
			if err := fsio.ChmodCreatedDir(dir, perm); err != nil {
				return &StorageFailureError{Path: dir, Op: "chmod", Cause: err}
			}
		}
		id, iErr := fsio.IdentityOfPathLstat(dir)
		if iErr != nil {
			return &StorageFailureError{Path: dir, Op: "lstat", Cause: iErr}
		}
		*owned = append(*owned, OwnedEntry{
			Path:     dir,
			Identity: id,
			IsDir:    true,
		})
		if sErr := syncDirFn(filepath.Dir(dir)); sErr != nil {
			return &StorageFailureError{Path: filepath.Dir(dir), Op: "sync-dir", Cause: sErr}
		}
	}
	return nil
}

func probeAtomicDirRenameCapability(
	stagingDir string,
	finalDst string,
	customHook func(stagingParent, finalDst string) error,
) error {
	stagingParent := filepath.Dir(stagingDir)
	if customHook != nil {
		if err := customHook(stagingParent, finalDst); err != nil {
			return &StorageFailureError{
				Path:  finalDst,
				Op:    "atomic-rename",
				Cause: fmt.Errorf("missing capability: atomic directory rename unavailable between %q and %q: %w", stagingParent, finalDst, err),
			}
		}
	}
	finalParent := filepath.Dir(finalDst)
	stDev, hasStDev, stErr := fsio.PathDeviceID(stagingDir)
	if stErr != nil {
		return &StorageFailureError{Path: stagingDir, Op: "stat", Cause: stErr}
	}
	dstDev, hasDstDev, dstErr := fsio.PathDeviceID(finalParent)
	if dstErr != nil {
		return &StorageFailureError{Path: finalParent, Op: "stat", Cause: dstErr}
	}
	if hasStDev && hasDstDev && stDev != dstDev {
		return &StorageFailureError{
			Path:  finalDst,
			Op:    "atomic-rename",
			Cause: fmt.Errorf("missing capability: cross-device staging between %q (in %q) and %q", stagingDir, stagingParent, finalDst),
		}
	}

	probeA := filepath.Join(stagingDir, ".rename-probe-a")
	probeB := filepath.Join(stagingDir, ".rename-probe-b")
	if err := os.Mkdir(probeA, 0o700); err != nil {
		return &StorageFailureError{Path: probeA, Op: "mkdir", Cause: err}
	}
	if err := fsio.RenameDirReplaceEmpty(probeA, probeB); err != nil {
		_ = os.Remove(probeA)
		return &StorageFailureError{
			Path:  finalDst,
			Op:    "atomic-rename",
			Cause: fmt.Errorf("missing capability: atomic directory rename failed between %q and %q: %w", stagingParent, finalDst, err),
		}
	}
	if err := fsio.RemoveEmptyDir(probeB); err != nil {
		return &StorageFailureError{Path: probeB, Op: "rmdir", Cause: err}
	}
	return nil
}

func recordPublishedTreeOwned(root string, includeRoot bool, owned *[]OwnedEntry) error {
	var walk func(cur string, isTop bool) error
	walk = func(cur string, isTop bool) error {
		fi, id, err := fsio.LstatWithIdentity(cur)
		if err != nil {
			if fsio.IsMissingOrNotDir(err) {
				return nil
			}
			return &StorageFailureError{Path: cur, Op: "lstat", Cause: err}
		}
		isDir := fi.Mode()&os.ModeSymlink == 0 && fi.IsDir()
		if !isTop || includeRoot {
			entry := OwnedEntry{
				Path:     cur,
				Identity: id,
				IsDir:    isDir,
			}
			if !isDir {
				entry.Size = fi.Size()
				entry.ModTime = fi.ModTime()
			}
			*owned = append(*owned, entry)
		}
		if !isDir {
			return nil
		}
		entries, rErr := os.ReadDir(cur)
		if rErr != nil {
			return &StorageFailureError{Path: cur, Op: "readdir", Cause: rErr}
		}
		for _, ent := range entries {
			if wErr := walk(filepath.Join(cur, ent.Name()), false); wErr != nil {
				return wErr
			}
		}
		return nil
	}
	return walk(root, true)
}

func applyTargetDirMode(stagedDir string, ds destinationState, perm fsio.SharedPerm) {
	if ds.existedEmpty {
		_ = fsio.ChmodDir(stagedDir, ds.existingMode&(0o777|os.ModeSetgid))
		return
	}
	if !perm.IsUmask() {
		_ = fsio.ChmodCreatedDir(stagedDir, perm)
	}
}

// Init creates a new `.git` directory repository at targetDir according to
// opts, staging all directories, configuration, object adoption, initial
// references, and optional [PopulateFunc] writes privately before atomically
// publishing the recognition-bearing directory.
func Init(ctx context.Context, targetDir string, opts InitOptions) (*repository.Repository, error) {
	return initWithHooks(ctx, targetDir, opts, initHooks{})
}

func initWithHooks(ctx context.Context, targetDir string, opts InitOptions, hooks initHooks) (*repository.Repository, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context is misuse")
	}

	// 1. Validate local options before checking cancellation or inspecting storage.
	if targetDir == "" || strings.IndexByte(targetDir, 0) >= 0 {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "targetDir",
			Value:  targetDir,
			Reason: "targetDir must be non-empty without NUL bytes",
		}
	}
	if opts.Bare && opts.SeparateGitDir != "" {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "SeparateGitDir",
			Value:  opts.SeparateGitDir,
			Reason: "Bare and SeparateGitDir are mutually exclusive",
		}
	}
	if strings.IndexByte(opts.SeparateGitDir, 0) >= 0 {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "SeparateGitDir",
			Value:  opts.SeparateGitDir,
			Reason: "SeparateGitDir contains NUL byte",
		}
	}

	effFormat := opts.Format
	if effFormat == object.FormatUnset {
		effFormat = object.SHA1
	}
	if !effFormat.Valid() {
		return nil, &repository.UnsupportedFormatError{
			Declaration: "Format",
			Value:       opts.Format.String(),
			Reason:      fmt.Sprintf("unsupported object format %q (expected sha1 or sha256)", opts.Format),
		}
	}
	if opts.RefBackend == RefBackendUnset {
		opts.RefBackend = RefBackendFiles
	}
	if !opts.RefBackend.Valid() {
		return nil, &repository.UnsupportedFormatError{
			Declaration: "RefBackend",
			Value:       opts.RefBackend.String(),
			Reason:      fmt.Sprintf("unsupported reference backend %q (expected files or reftable)", opts.RefBackend),
		}
	}
	hasPayload := opts.RefStoragePayload.IsSet()
	rawPayload := opts.RefStoragePayload.ValueOrZero()
	if !hasPayload && opts.RefStorageOrigin != (urlpolicy.Origin{}) {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "RefStorageOrigin",
			Reason: "RefStorageOrigin requires RefStoragePayload to be set",
		}
	}
	if hasPayload && strings.IndexByte(rawPayload, 0) >= 0 {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "RefStoragePayload",
			Value:  rawPayload,
			Reason: "RefStoragePayload contains NUL byte",
		}
	}
	if hasPayload && opts.RefBackend == RefBackendFiles &&
		(rawPayload == "" || filepath.Clean(rawPayload) == ".") {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "RefStoragePayload",
			Value:  rawPayload,
			Reason: "files reference storage payload collides with common directory recognition stubs",
		}
	}
	if !opts.Capabilities.PrecomposeUnicode.Valid() {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "Capabilities.PrecomposeUnicode",
			Value:  opts.Capabilities.PrecomposeUnicode.String(),
			Reason: "invalid Capabilities.PrecomposeUnicode toggle value",
		}
	}
	if !opts.Adoption.HardLinkMode.Valid() {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "Adoption.HardLinkMode",
			Value:  opts.Adoption.HardLinkMode.String(),
			Reason: "invalid Adoption.HardLinkMode",
		}
	}
	if strings.IndexByte(opts.Adoption.SourceDir, 0) >= 0 {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "Adoption.SourceDir",
			Value:  opts.Adoption.SourceDir,
			Reason: "Adoption.SourceDir contains NUL byte",
		}
	}

	if opts.Open.Resolve != (ResolveOptions{}) {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "Open.Resolve",
			Reason: "Open.Resolve must not be set on InitOptions; paths are determined by Init",
		}
	}
	if opts.Open.RefBackend != RefBackendUnset || opts.Open.RefStoragePayload.IsSet() {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "Open.RefBackend",
			Value:  opts.Open.RefBackend.String(),
			Reason: "Open.RefBackend must not be set on InitOptions; use InitOptions.RefBackend and InitOptions.RefStoragePayload",
		}
	}
	if opts.Open.RefStorageOrigin != (urlpolicy.Origin{}) {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "Open.RefStorageOrigin",
			Reason: "Open.RefStorageOrigin must not be set on InitOptions; use InitOptions.RefStorageOrigin",
		}
	}
	if opts.Open.Index.IndexDir != "" {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "Open.Index.IndexDir",
			Value:  opts.Open.Index.IndexDir,
			Reason: "Open.Index.IndexDir must not be set on InitOptions; staged index path is confined to staging",
		}
	}
	if opts.Open.Index.IndexTree != nil {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "Open.Index.IndexTree",
			Reason: "Open.Index.IndexTree must not be set on InitOptions; staged index tree is confined to staging",
		}
	}
	if err := validateOpenOptions(targetDir, opts.Open); err != nil {
		return nil, err
	}
	if opts.Open.Objects.MinPrefixHexLen < 0 || opts.Open.Objects.MinPrefixHexLen > effFormat.HexSize() {
		return nil, &object.InvalidPrefixError{
			Format: effFormat,
			Prefix: "min=" + strconv.Itoa(opts.Open.Objects.MinPrefixHexLen),
		}
	}
	if opts.RefBackend == RefBackendReftable {
		if err := refreftable.ValidateOptions(opts.Open.References.Reftable); err != nil {
			return nil, err
		}
	}

	effInitialBranch, err := validateInitialBranch(ctx, opts.InitialBranch, opts.RefBackend, opts.Open)
	if err != nil {
		return nil, err
	}

	for _, alt := range opts.Alternates {
		if alt == "" || strings.IndexByte(alt, 0) >= 0 {
			return nil, &InvalidRepositoryInputError{
				Path:   targetDir,
				Field:  "Alternates",
				Value:  alt,
				Reason: "alternate object directory entry must be non-empty without NUL bytes",
			}
		}
	}

	if len(opts.ChildDestinations) > 0 && opts.Populate == nil {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "ChildDestinations",
			Reason: "ChildDestinations requires a non-nil Populate callback",
		}
	}
	childGitRels := make([]string, len(opts.ChildDestinations))
	for i, cd := range opts.ChildDestinations {
		rel, cErr := cleanSafeRelSlashPath(cd.GitDirRel, "ChildDestinations.GitDirRel", targetDir)
		if cErr != nil {
			return nil, cErr
		}
		if isPartOwnedGitDirRelPath(rel, false) {
			return nil, &InvalidRepositoryInputError{
				Path:   targetDir,
				Field:  "ChildDestinations.GitDirRel",
				Value:  cd.GitDirRel,
				Reason: "child GitDirRel collides with parent repository-owned part",
			}
		}
		if strings.IndexByte(cd.WorktreeDir, 0) >= 0 {
			return nil, &InvalidRepositoryInputError{
				Path:   targetDir,
				Field:  "ChildDestinations.WorktreeDir",
				Value:  cd.WorktreeDir,
				Reason: "ChildDestinations.WorktreeDir contains NUL byte",
			}
		}
		for j := range i {
			prev := childGitRels[j]
			if rel == prev || fsio.IsStrictSlashDescendant(rel, prev) || fsio.IsStrictSlashDescendant(prev, rel) {
				return nil, &InvalidRepositoryInputError{
					Path:   targetDir,
					Field:  "ChildDestinations.GitDirRel",
					Value:  cd.GitDirRel,
					Reason: "overlapping ChildDestinations.GitDirRel paths",
				}
			}
		}
		childGitRels[i] = rel
	}

	extraRelPaths, err := validateExtraFiles(targetDir, opts.ExtraFiles, childGitRels)
	if err != nil {
		return nil, err
	}

	resolveNoIOOnCancel := func(raw string) (string, error) {
		if ctx.Err() != nil {
			if raw == "" {
				return "", nil
			}
			return filepath.Clean(raw), nil
		}
		return resolveInputAgainstBase(raw, "")
	}
	canonLeaf := canonicalizeParentKeepLeaf
	if ctx.Err() != nil {
		canonLeaf = filepath.Clean
	}

	// Resolve target layout paths.
	absTarget, err := resolveNoIOOnCancel(targetDir)
	if err != nil {
		return nil, err
	}
	var (
		finalGitDir      string
		finalCommonDir   string
		finalObjectsDir  string
		finalWorktreeDir string
		finalGitFile     string
		inPlaceWorktree  bool
		separateGitMode  bool
	)
	switch {
	case opts.Bare:
		finalGitDir = canonLeaf(absTarget)
		finalCommonDir = finalGitDir
		finalObjectsDir = filepath.Join(finalCommonDir, "objects")

	case opts.SeparateGitDir != "":
		absSep, sErr := resolveNoIOOnCancel(opts.SeparateGitDir)
		if sErr != nil {
			return nil, sErr
		}
		finalWorktreeDir = canonLeaf(absTarget)
		finalGitDir = canonLeaf(absSep)
		if fsio.IsPathWithinRoot(finalGitDir, finalWorktreeDir) || fsio.IsPathWithinRoot(finalWorktreeDir, finalGitDir) {
			return nil, &InvalidRepositoryInputError{
				Path:   finalWorktreeDir,
				Field:  "SeparateGitDir",
				Value:  opts.SeparateGitDir,
				Reason: "SeparateGitDir and target worktree directory overlap",
			}
		}
		finalCommonDir = finalGitDir
		finalObjectsDir = filepath.Join(finalCommonDir, "objects")
		finalGitFile = filepath.Join(finalWorktreeDir, ".git")
		separateGitMode = true

	default:
		finalWorktreeDir = canonLeaf(absTarget)
		if isRootOrDotPath(finalWorktreeDir) {
			return nil, &StorageFailureError{
				Path:  finalWorktreeDir,
				Op:    "atomic-rename",
				Cause: errors.New("missing capability: cannot atomically install root directory"),
			}
		}
		finalGitDir = filepath.Join(finalWorktreeDir, ".git")
		finalCommonDir = finalGitDir
		finalObjectsDir = filepath.Join(finalCommonDir, "objects")
		inPlaceWorktree = true
	}

	// Resolve and validate ChildDestinations worktree paths.
	type resolvedChildDest struct {
		gitDirRel        string
		finalWorktreeDir string
		insideParentWT   bool
		parentWTSubRel   string
		extState         destinationState
	}
	resolvedChildren := make([]resolvedChildDest, len(opts.ChildDestinations))
	var allChildWTs []string
	for i, cd := range opts.ChildDestinations {
		rc := resolvedChildDest{gitDirRel: childGitRels[i]}
		if cd.WorktreeDir != "" {
			absCWT, wErr := resolveNoIOOnCancel(cd.WorktreeDir)
			if wErr != nil {
				return nil, wErr
			}
			canonCWT := canonLeaf(absCWT)
			if fsio.IsPathWithinRoot(canonCWT, finalGitDir) || fsio.IsPathWithinRoot(finalGitDir, canonCWT) {
				return nil, &InvalidRepositoryInputError{
					Path:   canonCWT,
					Field:  "ChildDestinations.WorktreeDir",
					Value:  cd.WorktreeDir,
					Reason: "child WorktreeDir overlaps parent Git directory",
				}
			}
			if finalWorktreeDir != "" && canonCWT == finalWorktreeDir {
				return nil, &InvalidRepositoryInputError{
					Path:   canonCWT,
					Field:  "ChildDestinations.WorktreeDir",
					Value:  cd.WorktreeDir,
					Reason: "child WorktreeDir equals parent worktree root",
				}
			}
			for j := range i {
				prevWT := resolvedChildren[j].finalWorktreeDir
				if prevWT != "" && (fsio.IsPathWithinRoot(canonCWT, prevWT) || fsio.IsPathWithinRoot(prevWT, canonCWT)) {
					return nil, &InvalidRepositoryInputError{
						Path:   canonCWT,
						Field:  "ChildDestinations.WorktreeDir",
						Value:  cd.WorktreeDir,
						Reason: "overlapping ChildDestinations.WorktreeDir paths",
					}
				}
			}
			rc.finalWorktreeDir = canonCWT
			allChildWTs = append(allChildWTs, canonCWT)
			if finalWorktreeDir != "" && fsio.IsStrictDescendant(canonCWT, finalWorktreeDir) {
				relWT, _ := filepath.Rel(finalWorktreeDir, canonCWT)
				if relWT == ".git" || strings.HasPrefix(filepath.ToSlash(relWT), ".git/") {
					return nil, &InvalidRepositoryInputError{
						Path:   canonCWT,
						Field:  "ChildDestinations.WorktreeDir",
						Value:  cd.WorktreeDir,
						Reason: "child WorktreeDir collides with parent .git location",
					}
				}
				rc.insideParentWT = true
				rc.parentWTSubRel = relWT
			}
		}
		resolvedChildren[i] = rc
	}

	// Build and validate initial config bytes before checking cancellation or mutating storage.
	configBytes, repoFmt, err := buildInitialConfigBytes(
		context.WithoutCancel(ctx),
		finalCommonDir,
		finalGitDir,
		finalWorktreeDir,
		effFormat,
		opts.RefBackend,
		opts.RefStoragePayload.IsSet(),
		opts.RefStoragePayload.ValueOrZero(),
		opts.SubmodulePathConfig,
		opts.Bare,
		opts.Capabilities,
		opts.InitialConfig,
		opts.Open.Repository.MappingTable != nil,
	)
	if err != nil {
		return nil, err
	}

	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	// 2. Destination occupancy and reference-payload admission before staging.
	var (
		gitDestState      destinationState
		worktreeDestState destinationState
	)
	switch {
	case opts.Bare:
		gitDestState, err = inspectOwnedDestination(finalGitDir)
		if err != nil {
			return nil, err
		}
	case separateGitMode:
		worktreeDestState, err = inspectOwnedDestination(finalWorktreeDir)
		if err != nil {
			return nil, err
		}
		gitDestState, err = inspectOwnedDestination(finalGitDir)
		if err != nil {
			return nil, err
		}
	case inPlaceWorktree:
		worktreeDestState, err = inspectOwnedDestination(finalWorktreeDir)
		if err != nil {
			return nil, err
		}
	}

	for i := range resolvedChildren {
		if resolvedChildren[i].finalWorktreeDir != "" && !resolvedChildren[i].insideParentWT {
			ds, cErr := inspectOwnedDestination(resolvedChildren[i].finalWorktreeDir)
			if cErr != nil {
				return nil, cErr
			}
			resolvedChildren[i].extState = ds
		}
	}

	finalRefRoot, payloadPlace, payloadWTSubRel, payloadDestState, err := admitPayloadForInit(
		ctx,
		finalCommonDir,
		finalGitDir,
		finalWorktreeDir,
		allChildWTs,
		extraRelPaths,
		childGitRels,
		opts,
	)
	if err != nil {
		return nil, err
	}

	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	// 3. Create owned parent directories, private staging container, and verify
	// atomic directory rename capability before population.
	syncDirFn := hooks.syncDir
	if syncDirFn == nil {
		syncDirFn = fsio.SyncDir
	}
	perm := opts.Open.Objects.SharedPerm

	finalMoveDst := finalGitDir
	if inPlaceWorktree {
		finalMoveDst = finalWorktreeDir
	}

	var (
		ownedEntries    []OwnedEntry
		extraTempDirs   []string
		stagingDir      string
		stagingIdentity fsio.FileIdentity
		finalGitDirs    = []string{finalGitDir}
	)
	if finalWorktreeDir != "" {
		finalGitDirs = append(finalGitDirs, finalWorktreeDir)
	}
	for _, rc := range resolvedChildren {
		finalGitDirs = append(finalGitDirs, filepath.Join(finalCommonDir, filepath.FromSlash(rc.gitDirRel)))
		if rc.finalWorktreeDir != "" {
			finalGitDirs = append(finalGitDirs, rc.finalWorktreeDir)
		}
	}

	var closeStagedRefs func() error

	rollbackOnFailure := func(abandonErr error) (*repository.Repository, error) {
		if closeStagedRefs != nil {
			_ = closeStagedRefs()
		}
		for _, td := range extraTempDirs {
			if err := recordPublishedTreeOwned(td, true, &ownedEntries); err != nil {
				if id, iErr := fsio.IdentityOfPathLstat(td); iErr == nil {
					ownedEntries = append(ownedEntries, OwnedEntry{Path: td, Identity: id, IsDir: true})
				}
			}
		}
		spec := ResidueSpec{
			StagingDir:      stagingDir,
			StagingIdentity: stagingIdentity,
			FinalGitDirs:    finalGitDirs,
			OwnedEntries:    ownedEntries,
		}
		if spec.StagingDir == "" && len(spec.OwnedEntries) == 0 {
			return nil, abandonErr
		}
		rep, cErr := cleanupResidueWithSync(context.Background(), spec, hooks.cleanupSyncDir, true)
		if cErr == nil && len(rep.Failed) == 0 {
			return nil, abandonErr
		}
		retained := slices.Clone(rep.Failed)
		if len(retained) == 0 && stagingDir != "" {
			retained = []string{stagingDir}
		}
		return nil, &StorageFailureError{
			Path:          finalMoveDst,
			Op:            "cleanup",
			RetainedPaths: retained,
			Cause: &residueCarrierError{
				spec:   cloneResidueSpec(spec),
				causes: []error{abandonErr, cErr},
			},
		}
	}

	if err := ensureParentDirsOwned(finalMoveDst, perm, syncDirFn, &ownedEntries); err != nil {
		return rollbackOnFailure(err)
	}
	if separateGitMode {
		if err := ensureParentDirsOwned(finalWorktreeDir, perm, syncDirFn, &ownedEntries); err != nil {
			return rollbackOnFailure(err)
		}
	}
	if payloadPlace == payloadPlacementExternal {
		if err := ensureParentDirsOwned(finalRefRoot, perm, syncDirFn, &ownedEntries); err != nil {
			return rollbackOnFailure(err)
		}
	}
	for _, rc := range resolvedChildren {
		if rc.finalWorktreeDir != "" && !rc.insideParentWT {
			if err := ensureParentDirsOwned(rc.finalWorktreeDir, perm, syncDirFn, &ownedEntries); err != nil {
				return rollbackOnFailure(err)
			}
		}
	}

	createdStaging, mkErr := os.MkdirTemp(filepath.Dir(finalMoveDst), ".gitdir-init-*")
	if mkErr != nil {
		return rollbackOnFailure(&StorageFailureError{
			Path:  filepath.Dir(finalMoveDst),
			Op:    "mkdirtemp",
			Cause: mkErr,
		})
	}
	stID, idErr := fsio.IdentityOfPathLstat(createdStaging)
	if idErr != nil {
		_ = os.RemoveAll(createdStaging)
		return rollbackOnFailure(&StorageFailureError{
			Path:  createdStaging,
			Op:    "lstat",
			Cause: idErr,
		})
	}
	stagingDir = createdStaging
	stagingIdentity = stID

	if err := probeAtomicDirRenameCapability(stagingDir, finalMoveDst, hooks.checkAtomicRename); err != nil {
		return rollbackOnFailure(err)
	}

	// Helper to allocate a staging directory on the same filesystem device as targetDest.
	allocSiblingStageDir := func(subName, targetDest string) (string, error) {
		targetParent := filepath.Dir(targetDest)
		stDev, hasSt, sErr := fsio.PathDeviceID(stagingDir)
		if sErr != nil {
			return "", &StorageFailureError{Path: stagingDir, Op: "stat", Cause: sErr}
		}
		tDev, hasT, tErr := fsio.PathDeviceID(targetParent)
		if tErr != nil {
			return "", &StorageFailureError{Path: targetParent, Op: "stat", Cause: tErr}
		}
		if hasSt && hasT && stDev == tDev {
			sub := filepath.Join(stagingDir, subName)
			if err := fsio.EnsureDir(sub, perm); err != nil {
				return "", &StorageFailureError{Path: sub, Op: "mkdir", Cause: err}
			}
			return sub, nil
		}
		td, mErr := os.MkdirTemp(targetParent, ".gitdir-init-*")
		if mErr != nil {
			return "", &StorageFailureError{Path: targetParent, Op: "mkdirtemp", Cause: mErr}
		}
		extraTempDirs = append(extraTempDirs, td)
		if err := probeAtomicDirRenameCapability(td, targetDest, hooks.checkAtomicRename); err != nil {
			return "", err
		}
		sub := filepath.Join(td, subName)
		if err := fsio.EnsureDir(sub, perm); err != nil {
			return "", &StorageFailureError{Path: sub, Op: "mkdir", Cause: err}
		}
		return sub, nil
	}

	var (
		stagedGitDir      string
		stagedWorktreeDir string
		finalMoveSrc      string
	)
	switch {
	case opts.Bare:
		stagedGitDir = filepath.Join(stagingDir, "git")
		if err := fsio.EnsureDir(stagedGitDir, perm); err != nil {
			return rollbackOnFailure(&StorageFailureError{Path: stagedGitDir, Op: "mkdir", Cause: err})
		}
		applyTargetDirMode(stagedGitDir, gitDestState, perm)
		finalMoveSrc = stagedGitDir

	case inPlaceWorktree:
		stagedWorktreeDir = filepath.Join(stagingDir, "worktree")
		if err := fsio.EnsureDir(stagedWorktreeDir, perm); err != nil {
			return rollbackOnFailure(&StorageFailureError{Path: stagedWorktreeDir, Op: "mkdir", Cause: err})
		}
		applyTargetDirMode(stagedWorktreeDir, worktreeDestState, perm)
		stagedGitDir = filepath.Join(stagedWorktreeDir, ".git")
		if err := fsio.EnsureDir(stagedGitDir, perm); err != nil {
			return rollbackOnFailure(&StorageFailureError{Path: stagedGitDir, Op: "mkdir", Cause: err})
		}
		finalMoveSrc = stagedWorktreeDir

	case separateGitMode:
		stagedGitDir = filepath.Join(stagingDir, "git")
		if err := fsio.EnsureDir(stagedGitDir, perm); err != nil {
			return rollbackOnFailure(&StorageFailureError{Path: stagedGitDir, Op: "mkdir", Cause: err})
		}
		applyTargetDirMode(stagedGitDir, gitDestState, perm)
		var aErr error
		stagedWorktreeDir, aErr = allocSiblingStageDir("worktree", finalWorktreeDir)
		if aErr != nil {
			return rollbackOnFailure(aErr)
		}
		applyTargetDirMode(stagedWorktreeDir, worktreeDestState, perm)
		// Write .git pointer file inside stagedWorktreeDir using finalGitDir!
		if wErr := writeNewStagedFileDurable(
			filepath.Join(stagedWorktreeDir, ".git"),
			[]byte("gitdir: "+finalGitDir+"\n"),
			0o644,
			perm,
			false,
		); wErr != nil {
			return rollbackOnFailure(wErr)
		}
		finalMoveSrc = stagedGitDir
	}

	// Determine staged reference storage root while keeping stagedGitDir
	// unrecognizable throughout InitialRefs and Populate!
	var (
		stagedPayloadDir    string
		refsPrivateStageDir string
		activeStagedRefRoot string
	)
	switch {
	case payloadPlace == payloadPlacementExternal:
		var aErr error
		stagedPayloadDir, aErr = allocSiblingStageDir("payload", finalRefRoot)
		if aErr != nil {
			return rollbackOnFailure(aErr)
		}
		applyTargetDirMode(stagedPayloadDir, payloadDestState, perm)
		activeStagedRefRoot = stagedPayloadDir

	case payloadPlace == payloadPlacementInsideWorktree:
		activeStagedRefRoot = filepath.Join(stagedWorktreeDir, payloadWTSubRel)
		if err := fsio.EnsureDir(activeStagedRefRoot, perm); err != nil {
			return rollbackOnFailure(&StorageFailureError{Path: activeStagedRefRoot, Op: "mkdir", Cause: err})
		}

	case payloadPlace == payloadPlacementInternalSubdir:
		rel, _ := filepath.Rel(finalCommonDir, finalRefRoot)
		activeStagedRefRoot = filepath.Join(stagedGitDir, rel)
		if err := fsio.EnsureDir(activeStagedRefRoot, perm); err != nil {
			return rollbackOnFailure(&StorageFailureError{Path: activeStagedRefRoot, Op: "mkdir", Cause: err})
		}

	case opts.RefBackend == RefBackendFiles && payloadPlace == payloadPlacementNone:
		// Stage files-backend references in a sibling directory inside stagingDir until
		// after Populate so stagedGitDir lacks HEAD and refs/ during Populate.
		refsPrivateStageDir = filepath.Join(stagingDir, "refs-stage")
		if err := fsio.EnsureDir(refsPrivateStageDir, perm); err != nil {
			return rollbackOnFailure(&StorageFailureError{Path: refsPrivateStageDir, Op: "mkdir", Cause: err})
		}
		activeStagedRefRoot = refsPrivateStageDir

	default:
		// Reftable without payload or reftable://. resolving to CommonDir:
		// tables live in <stagedGitDir>/reftable/ without making stagedGitDir
		// recognizable until dummy HEAD is installed after Populate.
		activeStagedRefRoot = stagedGitDir
	}

	// Stage ChildDestinations directories.
	stagedChildWTs := make([]string, len(resolvedChildren))
	stagedChildDests := make([]StagedChildDestination, len(resolvedChildren))
	for i, rc := range resolvedChildren {
		childStagedGit := filepath.Join(stagedGitDir, filepath.FromSlash(rc.gitDirRel))
		if err := fsio.EnsureDir(filepath.Dir(childStagedGit), perm); err != nil {
			return rollbackOnFailure(&StorageFailureError{Path: filepath.Dir(childStagedGit), Op: "mkdir", Cause: err})
		}
		if rc.finalWorktreeDir != "" {
			if rc.insideParentWT {
				cwt := filepath.Join(stagedWorktreeDir, rc.parentWTSubRel)
				if err := fsio.EnsureDir(filepath.Dir(cwt), perm); err != nil {
					return rollbackOnFailure(&StorageFailureError{Path: filepath.Dir(cwt), Op: "mkdir", Cause: err})
				}
				stagedChildWTs[i] = cwt
			} else {
				cwt, aErr := allocSiblingStageDir(fmt.Sprintf("child-wt-%d", i), rc.finalWorktreeDir)
				if aErr != nil {
					return rollbackOnFailure(aErr)
				}
				applyTargetDirMode(cwt, rc.extState, perm)
				stagedChildWTs[i] = cwt
			}
		}
		stagedChildDests[i] = StagedChildDestination{
			GitDirRel:         rc.gitDirRel,
			StagedGitDir:      childStagedGit,
			FinalGitDir:       filepath.Join(finalCommonDir, filepath.FromSlash(rc.gitDirRel)),
			StagedWorktreeDir: stagedChildWTs[i],
			FinalWorktreeDir:  rc.finalWorktreeDir,
		}
	}

	// Populate required subdirectories.
	stagedObjectsDir := filepath.Join(stagedGitDir, "objects")
	for _, sub := range []string{"objects/info", "objects/pack"} {
		p := filepath.Join(stagedGitDir, filepath.FromSlash(sub))
		if err := fsio.EnsureDir(p, perm); err != nil {
			return rollbackOnFailure(&StorageFailureError{Path: p, Op: "mkdir", Cause: err})
		}
	}
	if opts.RefBackend == RefBackendFiles {
		for _, sub := range []string{"refs/heads", "refs/tags"} {
			p := filepath.Join(activeStagedRefRoot, filepath.FromSlash(sub))
			if err := fsio.EnsureDir(p, perm); err != nil {
				return rollbackOnFailure(&StorageFailureError{Path: p, Op: "mkdir", Cause: err})
			}
		}
	} else {
		p := filepath.Join(activeStagedRefRoot, "reftable")
		if err := fsio.EnsureDir(p, perm); err != nil {
			return rollbackOnFailure(&StorageFailureError{Path: p, Op: "mkdir", Cause: err})
		}
		recRefs := filepath.Join(stagedGitDir, "refs")
		if err := fsio.EnsureDir(recRefs, perm); err != nil {
			return rollbackOnFailure(&StorageFailureError{Path: recRefs, Op: "mkdir", Cause: err})
		}
	}

	// Object adoption.
	inheritedAlternates, adoptErr := adoptObjectsIntoStaging(
		ctx,
		stagedObjectsDir,
		effFormat,
		opts.Adoption,
		hooks.adopt,
		opts.Open,
	)
	if adoptErr != nil {
		return rollbackOnFailure(adoptErr)
	}

	// Staged objects/info/alternates.
	if len(opts.Alternates) > 0 || len(inheritedAlternates) > 0 {
		combined := make([]string, 0, len(opts.Alternates)+len(inheritedAlternates))
		for _, raw := range opts.Alternates {
			combined = append(combined, resolveAlternatePath(finalObjectsDir, raw))
		}
		combined = append(combined, inheritedAlternates...)
		deduped := multi.DedupeAlternates(combined, canonicalizePath)
		if len(deduped) > 0 {
			altBytes := multi.FormatAlternates(deduped)
			altPath := filepath.Join(stagedObjectsDir, "info", "alternates")
			if wErr := writeNewStagedFileDurable(altPath, altBytes, 0o644, perm, false); wErr != nil {
				return rollbackOnFailure(wErr)
			}
		}
	}

	// Write <stagedGitDir>/config.
	if wErr := writeNewStagedFileDurable(filepath.Join(stagedGitDir, "config"), configBytes, 0o644, perm, false); wErr != nil {
		return rollbackOnFailure(wErr)
	}

	// Place ExtraFiles.
	for i, ef := range opts.ExtraFiles {
		dstPath := filepath.Join(stagedGitDir, filepath.FromSlash(extraRelPaths[i]))
		mode := ef.Mode & 0o777
		if mode == 0 {
			mode = 0o644
		}
		if wErr := writeNewStagedFileDurable(dstPath, ef.Data, mode, perm, ef.Mode != 0); wErr != nil {
			return rollbackOnFailure(wErr)
		}
	}

	// Initialize initial HEAD.
	if opts.RefBackend == RefBackendFiles {
		headBytes := []byte("ref: " + effInitialBranch.String() + "\n")
		if wErr := writeNewStagedFileDurable(filepath.Join(activeStagedRefRoot, "HEAD"), headBytes, 0o644, perm, false); wErr != nil {
			return rollbackOnFailure(wErr)
		}
	} else {
		rtInitOpts := opts.Open.References.Reftable
		rtInitOpts.Validator = nil
		rtInitOpts.ExcludeNames = nil
		rtStore, rErr := refreftable.Open(ctx, filepath.Join(activeStagedRefRoot, "reftable"), effFormat, rtInitOpts)
		if rErr != nil {
			return rollbackOnFailure(rErr)
		}
		_, uErr := rtStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{
					Name: reference.MustNewName("HEAD"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetSymbolic(effInitialBranch),
				},
			},
		})
		_ = rtStore.Close()
		if uErr != nil {
			return rollbackOnFailure(uErr)
		}
	}

	// Assemble staged Repository via OpenObjects and OpenReferences to run
	// InitialRefs and optional Populate while stagedGitDir remains unrecognizable!
	stagedObjOpts := opts.Open.Objects
	stagedObjOpts.SharedDir = stagedGitDir
	if repoFmt.PreciousObjects {
		stagedObjOpts.Precious = true
	}
	if repoFmt.HasPartialClone {
		stagedObjOpts.PromisorConfigured = true
	}
	stagedObjs, objErr := OpenObjects(ctx, stagedObjectsDir, effFormat, stagedObjOpts)
	if objErr != nil {
		return rollbackOnFailure(classifyObjectOpenError(ctx, stagedObjectsDir, effFormat, stagedObjOpts, objErr))
	}

	stagedRefOpts := opts.Open.References
	stagedRefOpts.StorageRoot = activeStagedRefRoot
	stagedRefOpts.WorktreeDir = ""
	stagedRefOpts.WorktreeID = ""
	stagedRefOpts.Backend = opts.RefBackend
	if opts.RefStoragePayload.IsSet() || refsPrivateStageDir != "" {
		stagedRefOpts.Files.AccessBoundary = activeStagedRefRoot
	}
	stagedRefs, refErr := OpenReferences(ctx, stagedGitDir, effFormat, stagedRefOpts)
	if refErr != nil {
		_ = stagedObjs.Close()
		return rollbackOnFailure(classifyRefOpenError(ctx, stagedGitDir, effFormat, stagedRefOpts, refErr))
	}
	closeStagedRefs = func() error {
		if stagedRefs == nil {
			return nil
		}
		err := stagedRefs.Close()
		stagedRefs = nil
		return err
	}
	defer func() { _ = closeStagedRefs() }()

	stagedLayout := Layout{
		GitDir:       stagedGitDir,
		CommonDir:    stagedGitDir,
		ObjectsDir:   stagedObjectsDir,
		WorktreeRoot: stagedWorktreeDir,
		Bare:         opts.Bare,
		Format:       repoFmt,
		Provenance:   ProvenanceExact,
	}
	stagedReg, regErr := NewRegistry(stagedLayout, stagedObjs, stagedRefs, RegistryOptions{
		Index:        opts.Open.Index,
		Workspace:    opts.Open.Workspace,
		Ignore:       opts.Open.Ignore,
		Filter:       opts.Open.Filter,
		URLPolicy:    opts.Open.URLPolicy,
		TreeSupplier: opts.Open.TreeSupplier,
		Trust:        opts.Open.Trust,
	})
	if regErr != nil {
		_ = closeStagedRefs()
		_ = stagedObjs.Close()
		return rollbackOnFailure(regErr)
	}
	stagedReg.attachCloser(stagedObjs)

	stagedRepoOpts := opts.Open.Repository
	if stagedRepoOpts.ImplicitHead.IsZero() {
		stagedRepoOpts.ImplicitHead = reference.MustNewName("HEAD")
	}
	stagedRepoOpts.Registry = stagedReg
	stagedRepo, repoErr := repository.NewContext(ctx, stagedObjs, stagedRefs, stagedRepoOpts)
	if repoErr != nil {
		_ = stagedReg.Close()
		return rollbackOnFailure(repoErr)
	}
	if bErr := stagedReg.BindRepository(stagedRepo); bErr != nil {
		_ = stagedReg.Close()
		return rollbackOnFailure(bErr)
	}

	if len(opts.InitialRefs) > 0 {
		if _, uErr := stagedRepo.References().Update(
			reference.WithAllowCheckedOut(ctx),
			reference.Batch{Updates: opts.InitialRefs},
		); uErr != nil {
			_ = stagedReg.Close()
			return rollbackOnFailure(uErr)
		}
	}

	if opts.Populate != nil {
		pErr := opts.Populate(ctx, StagedRepository{
			Repository:        stagedRepo,
			Layout:            stagedLayout,
			StagedGitDir:      stagedGitDir,
			StagedWorktreeDir: stagedWorktreeDir,
			FinalGitDir:       finalGitDir,
			FinalWorktreeDir:  finalWorktreeDir,
			ChildDestinations: slices.Clone(stagedChildDests),
		})
		if pErr != nil {
			_ = stagedReg.Close()
			return rollbackOnFailure(pErr)
		}
	}

	if opts.Open.EnableReplacements {
		if _, replErr := replace.LoadFromRefs(ctx, effFormat, reference.RawView(stagedRefs)); replErr != nil {
			_ = stagedReg.Close()
			return rollbackOnFailure(replErr)
		}
	}

	if cErr := stagedReg.Close(); cErr != nil {
		return rollbackOnFailure(&StorageFailureError{Path: stagedGitDir, Op: "close", Cause: cErr})
	}

	if err := checkContext(ctx); err != nil {
		return rollbackOnFailure(err)
	}

	// Re-validate staged config and real HEAD signature after InitialRefs and
	// Populate before installing recognition HEAD or publishing any destination.
	if _, cfgErr := validateStagedConfigBeforePublish(
		stagedGitDir,
		finalCommonDir,
		finalGitDir,
		finalWorktreeDir,
		effFormat,
		opts,
	); cfgErr != nil {
		return rollbackOnFailure(cfgErr)
	}

	switch opts.RefBackend {
	case RefBackendFiles:
		headOK, hErr := CheckHeadSignature(filepath.Join(activeStagedRefRoot, "HEAD"))
		if hErr != nil {
			return rollbackOnFailure(hErr)
		}
		if !headOK {
			return rollbackOnFailure(&InvalidRepositoryInputError{
				Path:   filepath.Join(finalRefRoot, "HEAD"),
				Field:  "HEAD",
				Reason: "staged HEAD is absent or fails repository HEAD signature after population",
			})
		}
	case RefBackendReftable:
		if hErr := verifyReftableHeadSignature(ctx, stagedRefs, opts.Open.References.PrivateNames, finalGitDir); hErr != nil {
			_ = closeStagedRefs()
			if errors.Is(hErr, repository.ErrNoRepository) {
				return rollbackOnFailure(&InvalidRepositoryInputError{
					Path:   finalRefRoot,
					Field:  "HEAD",
					Reason: "staged reftable HEAD is absent or fails repository HEAD signature after population",
				})
			}
			return rollbackOnFailure(hErr)
		}
	}
	if cErr := closeStagedRefs(); cErr != nil {
		return rollbackOnFailure(&StorageFailureError{Path: stagedGitDir, Op: "close", Cause: cErr})
	}

	// Sync all staged contents BEFORE installing the recognition HEAD signature.
	if refsPrivateStageDir != "" {
		// Move all non-HEAD entries from refsPrivateStageDir into stagedGitDir first.
		entries, rErr := os.ReadDir(refsPrivateStageDir)
		if rErr != nil {
			return rollbackOnFailure(&StorageFailureError{Path: refsPrivateStageDir, Op: "readdir", Cause: rErr})
		}
		for _, ent := range entries {
			if ent.Name() == "HEAD" {
				continue
			}
			srcEnt := filepath.Join(refsPrivateStageDir, ent.Name())
			dstEnt := filepath.Join(stagedGitDir, ent.Name())
			if mErr := fsio.RenameExclusive(srcEnt, dstEnt); mErr != nil {
				return rollbackOnFailure(&StorageFailureError{Path: dstEnt, Op: "rename", Cause: mErr})
			}
		}
	} else {
		// Reftable or payload mode requires recognition refs/heads stub in stagedGitDir.
		stubText := reftableStubRefsHeads
		if opts.RefStoragePayload.IsSet() {
			stubText = alternateStubRefsHeads
		}
		if wErr := writeNewStagedFileDurable(filepath.Join(stagedGitDir, "refs", "heads"), []byte(stubText), 0o644, perm, false); wErr != nil {
			return rollbackOnFailure(wErr)
		}
	}

	if sErr := syncTreeDurable(finalMoveSrc, syncDirFn); sErr != nil {
		return rollbackOnFailure(sErr)
	}
	if separateGitMode {
		if sErr := syncTreeDurable(stagedWorktreeDir, syncDirFn); sErr != nil {
			return rollbackOnFailure(sErr)
		}
	}
	if payloadPlace == payloadPlacementExternal {
		if sErr := syncTreeDurable(stagedPayloadDir, syncDirFn); sErr != nil {
			return rollbackOnFailure(sErr)
		}
	}
	for i, rc := range resolvedChildren {
		if rc.finalWorktreeDir != "" && !rc.insideParentWT {
			if sErr := syncTreeDurable(stagedChildWTs[i], syncDirFn); sErr != nil {
				return rollbackOnFailure(sErr)
			}
		}
	}

	// Install recognition HEAD signature in stagedGitDir and make it durable before
	// the final recognition move.
	if refsPrivateStageDir != "" {
		stagedHeadSrc := filepath.Join(refsPrivateStageDir, "HEAD")
		stagedHeadDst := filepath.Join(stagedGitDir, "HEAD")
		if sErr := syncRegularFileDurable(stagedHeadSrc); sErr != nil {
			return rollbackOnFailure(sErr)
		}
		if mErr := fsio.RenameReplace(stagedHeadSrc, stagedHeadDst); mErr != nil {
			return rollbackOnFailure(&StorageFailureError{Path: stagedHeadDst, Op: "rename", Cause: mErr})
		}
		_ = fsio.RemoveEmptyDir(refsPrivateStageDir)
	} else {
		if wErr := writeNewStagedFileDurable(filepath.Join(stagedGitDir, "HEAD"), []byte(DummyRecognitionHead), 0o644, perm, false); wErr != nil {
			return rollbackOnFailure(wErr)
		}
	}
	if sErr := syncDirFn(stagedGitDir); sErr != nil {
		return rollbackOnFailure(&StorageFailureError{Path: stagedGitDir, Op: "sync-dir", Cause: sErr})
	}
	if inPlaceWorktree {
		if sErr := syncDirFn(stagedWorktreeDir); sErr != nil {
			return rollbackOnFailure(&StorageFailureError{Path: stagedWorktreeDir, Op: "sync-dir", Cause: sErr})
		}
	}

	// 4. Ordered publication of non-repository destinations, final cancellation
	// check, and single atomic recognition move.
	publishNonRepoDir := func(srcDir, dstDir string, ds destinationState) error {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if mErr := fsio.RenameDirReplaceEmpty(srcDir, dstDir); mErr != nil {
			if fsio.IsDirNotEmpty(mErr) || errors.Is(mErr, os.ErrExist) || fsio.IsNotDir(mErr) {
				return classifyOccupiedDestination(dstDir)
			}
			return &StorageFailureError{Path: dstDir, Op: "rename", Cause: mErr}
		}
		if rErr := recordPublishedTreeOwned(dstDir, !ds.existedEmpty, &ownedEntries); rErr != nil {
			return rErr
		}
		if sErr := syncDirFn(filepath.Dir(dstDir)); sErr != nil {
			return &StorageFailureError{Path: dstDir, Op: "sync-dir", Cause: sErr}
		}
		return nil
	}

	if payloadPlace == payloadPlacementExternal {
		if pErr := publishNonRepoDir(stagedPayloadDir, finalRefRoot, payloadDestState); pErr != nil {
			return rollbackOnFailure(pErr)
		}
	}
	for i, rc := range resolvedChildren {
		if rc.finalWorktreeDir != "" && !rc.insideParentWT {
			if pErr := publishNonRepoDir(stagedChildWTs[i], rc.finalWorktreeDir, rc.extState); pErr != nil {
				return rollbackOnFailure(pErr)
			}
		}
	}
	if separateGitMode {
		if pErr := publishNonRepoDir(stagedWorktreeDir, finalWorktreeDir, worktreeDestState); pErr != nil {
			return rollbackOnFailure(pErr)
		}
	}

	if hooks.beforeFinalMove != nil {
		hooks.beforeFinalMove()
	}
	if err := checkContext(ctx); err != nil {
		return rollbackOnFailure(err)
	}

	if mErr := fsio.RenameDirReplaceEmpty(finalMoveSrc, finalMoveDst); mErr != nil {
		if fsio.IsDirNotEmpty(mErr) || errors.Is(mErr, os.ErrExist) || fsio.IsNotDir(mErr) {
			return rollbackOnFailure(classifyOccupiedDestination(finalMoveDst))
		}
		return rollbackOnFailure(&StorageFailureError{Path: finalMoveDst, Op: "rename", Cause: mErr})
	}

	// Final recognition move succeeded: complete parent-directory durability even
	// if ctx was cancelled afterward.
	if hooks.afterFinalMove != nil {
		hooks.afterFinalMove()
	}
	finalSyncErr := syncDirFn(filepath.Dir(finalMoveDst))

	// Best-effort removal of now-empty private staging containers.
	for _, td := range extraTempDirs {
		_ = os.RemoveAll(td)
	}
	_ = os.RemoveAll(stagingDir)
	_ = syncDirFn(filepath.Dir(stagingDir))

	if finalSyncErr != nil {
		return nil, &OutcomeUnknownError{
			Path:      finalMoveDst,
			Op:        "sync-dir",
			Completed: []string{"rename"},
			Uncertain: []string{"sync-dir"},
			Cause:     finalSyncErr,
		}
	}

	uncanceledCtx := context.WithoutCancel(ctx)
	canonFinalGitDir := fsio.CanonicalizeBestEffort(finalGitDir)
	canonFinalCommonDir := fsio.CanonicalizeBestEffort(finalCommonDir)
	canonFinalObjectsDir := fsio.CanonicalizeBestEffort(finalObjectsDir)
	var canonFinalWorktreeDir string
	if finalWorktreeDir != "" {
		canonFinalWorktreeDir = fsio.CanonicalizeBestEffort(finalWorktreeDir)
	}
	var normGitFile string
	if finalGitFile != "" {
		normGitFile = canonicalizeParentKeepLeaf(finalGitFile)
	}
	diskFmt, fErr := ReadRepositoryFormat(filepath.Join(canonFinalCommonDir, "config"))
	if fErr != nil {
		return nil, fErr
	}
	publishedLayout := Layout{
		GitDir:       canonFinalGitDir,
		CommonDir:    canonFinalCommonDir,
		ObjectsDir:   canonFinalObjectsDir,
		WorktreeRoot: canonFinalWorktreeDir,
		GitFile:      normGitFile,
		Bare:         opts.Bare,
		Format:       diskFmt,
		Provenance:   ProvenanceExact,
	}
	return openResolvedLayout(uncanceledCtx, publishedLayout, opts.Open)
}

// PopulateInit creates a directory-backed repository at targetDir via [Init],
// running populate against the private staged repository before recognition and
// final atomic publication.
//
// Callers supply the population callback through populate rather than
// opts.Populate; passing a nil populate callback or setting both populate and
// opts.Populate is rejected with [*InvalidRepositoryInputError].
func PopulateInit[T any](
	ctx context.Context,
	targetDir string,
	opts InitOptions,
	populate func(ctx context.Context, staged StagedRepository) (T, error),
) (*repository.Repository, T, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in PopulateInit is misuse")
	}
	var zero T
	if populate == nil {
		return nil, zero, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "populate",
			Reason: "populate callback must not be nil",
		}
	}
	if opts.Populate != nil {
		return nil, zero, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "Populate",
			Reason: "InitOptions.Populate must be nil when calling PopulateInit",
		}
	}
	var captured T
	opts.Populate = func(ctx context.Context, staged StagedRepository) error {
		val, err := populate(ctx, staged)
		if err != nil {
			return err
		}
		captured = val
		return nil
	}
	repo, err := Init(ctx, targetDir, opts)
	if err != nil {
		return nil, zero, err
	}
	return repo, captured, nil
}

// LoadTemplateDir walks templateDir (following symlinked root or subdirectories
// with cycle detection, skipping dot-prefixed names, non-regular special files,
// and repository-owned `.git` parts) and returns its non-part [ExtraFile]
// entries alongside any raw `config` file bytes. If templateDir does not exist
// or is not a directory, LoadTemplateDir returns `(nil, nil, nil)`.
func LoadTemplateDir(ctx context.Context, templateDir string) (extraFiles []ExtraFile, configBytes []byte, err error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in LoadTemplateDir is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if templateDir == "" {
		return nil, nil, nil
	}
	rootInfo, sErr := os.Stat(templateDir)
	if sErr != nil || !rootInfo.IsDir() {
		return nil, nil, nil
	}
	canonRoot, eErr := filepath.EvalSymlinks(templateDir)
	if eErr != nil {
		canonRoot = filepath.Clean(templateDir)
	}

	visitedDirs := map[string]bool{canonRoot: true}
	var walk func(hostDir, relPrefix string) error
	walk = func(hostDir, relPrefix string) error {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		entries, rErr := os.ReadDir(hostDir)
		if rErr != nil {
			return &StorageFailureError{Path: hostDir, Op: "readdir", Cause: rErr}
		}
		for _, de := range entries {
			name := de.Name()
			if name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			relSlash := name
			if relPrefix != "" {
				relSlash = relPrefix + "/" + name
			}
			childPath := filepath.Join(hostDir, name)
			st, stErr := os.Stat(childPath)
			if stErr != nil {
				if errors.Is(stErr, os.ErrNotExist) {
					continue
				}
				return &StorageFailureError{Path: childPath, Op: "stat", Cause: stErr}
			}
			if st.IsDir() {
				if isPartOwnedGitDirRelPath(relSlash, true) {
					continue
				}
				canonChild, ceErr := filepath.EvalSymlinks(childPath)
				if ceErr != nil {
					continue
				}
				if visitedDirs[canonChild] {
					continue
				}
				visitedDirs[canonChild] = true
				if wErr := walk(canonChild, relSlash); wErr != nil {
					return wErr
				}
				delete(visitedDirs, canonChild)
				continue
			}
			if !st.Mode().IsRegular() {
				continue
			}
			if relSlash == "config" {
				_, rawCfg, cErr := fsio.ReadRegular(childPath)
				if cErr != nil {
					return &StorageFailureError{Path: childPath, Op: "read", Cause: cErr}
				}
				configBytes = rawCfg
				continue
			}
			if isPartOwnedGitDirRelPath(relSlash, true) {
				continue
			}
			_, data, rdErr := fsio.ReadRegular(childPath)
			if rdErr != nil {
				return &StorageFailureError{Path: childPath, Op: "read", Cause: rdErr}
			}
			extraFiles = append(extraFiles, ExtraFile{
				Path: relSlash,
				Data: data,
				Mode: st.Mode().Perm(),
			})
		}
		return nil
	}
	if err := walk(canonRoot, ""); err != nil {
		return nil, nil, err
	}
	return extraFiles, configBytes, nil
}
