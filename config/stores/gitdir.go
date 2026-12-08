package stores

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	cfgrepo "github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// AdaptTrustChecker adapts a [host.TrustChecker] to [gitdir.TrustFunc],
// returning nil when checker is nil.
func AdaptTrustChecker(checker host.TrustChecker) gitdir.TrustFunc {
	if checker == nil {
		return nil
	}
	return func(ctx context.Context, cand gitdir.Candidate) error {
		return checker.CheckTrust(ctx, host.CandidateRepo{
			Path:             cand.Path,
			GitDir:           cand.GitDir,
			WorktreeRoot:     cand.WorktreeRoot,
			GitFile:          cand.GitFile,
			StartingDir:      cand.StartingDir,
			IsBare:           cand.IsBare,
			InPlaceDiscovery: cand.InPlaceDiscovery,
		})
	}
}

// DiscoverOptionsFromEnv translates an explicit [host.DiscoveryEnv] snapshot
// and optional [gitdir.TrustFunc] into pure typed [gitdir.DiscoverOptions]
// without reading ambient OS environment variables.
func DiscoverOptionsFromEnv(de host.DiscoveryEnv, trust gitdir.TrustFunc) gitdir.DiscoverOptions {
	return gitdir.DiscoverOptions{
		GitDir:             opt.FromCond(de.GitDir, de.HasGitDir),
		WorktreeDir:        opt.FromCond(de.WorktreeDir, de.HasWorktreeDir),
		CommonDir:          opt.FromCond(de.CommonDir, de.HasCommonDir),
		ObjectsDir:         opt.FromCond(de.ObjectsDir, de.HasObjectsDir),
		CeilingDirs:        slices.Clone(de.CeilingDirs),
		LiteralCeilingDirs: slices.Clone(de.LiteralCeilingDirs),
		AcrossFilesystem:   de.AcrossFilesystem,
		NoImplicitWorktree: de.NoImplicitWorktree,
		Trust:              trust,
	}
}

// TranslateDiscoverOptions translates discovery environment variables
// (`GIT_DIR`, `GIT_WORK_TREE`, `GIT_COMMON_DIR`, `GIT_OBJECT_DIRECTORY`,
// `GIT_CEILING_DIRECTORIES`, `GIT_DISCOVERY_ACROSS_FILESYSTEM`, and
// `GIT_IMPLICIT_WORK_TREE`) and protected `safe.directory` /
// `safe.bareRepository` ownership trust from e and protectedView into pure
// typed [gitdir.DiscoverOptions].
func TranslateDiscoverOptions(
	ctx context.Context,
	e host.Environment,
	protectedView *config.View,
) (gitdir.DiscoverOptions, error) {
	if ctx == nil {
		panic("config/stores: nil context.Context in TranslateDiscoverOptions is misuse")
	}
	de, err := host.ResolveDiscoveryEnv(ctx, e)
	if err != nil {
		return gitdir.DiscoverOptions{}, err
	}
	trust := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   e,
		ProtectedView: protectedView,
	})
	return DiscoverOptionsFromEnv(de, AdaptTrustChecker(trust)), nil
}

func translateBaseOpenOptions(
	ctx context.Context,
	view *config.View,
	e host.Environment,
	pidLock lockfile.PIDLockOptions,
) (gitdir.OpenOptions, error) {
	if err := ctx.Err(); err != nil {
		return gitdir.OpenOptions{}, err
	}
	objBundle, err := TranslateObjectStoreOptions(view, e.ObjectClock(), pidLock)
	if err != nil {
		return gitdir.OpenOptions{}, err
	}
	filesOpts, reftableOpts, err := TranslateReferenceStoreOptions(view, e.Clock(), pidLock.PID)
	if err != nil {
		return gitdir.OpenOptions{}, err
	}
	idxOpts, err := TranslateIndexOptions(view, e, 0)
	if err != nil {
		return gitdir.OpenOptions{}, err
	}
	if _, _, err := cfgrepo.TranslateUseReplaceRefs(view); err != nil {
		return gitdir.OpenOptions{}, err
	}

	headName := reference.MustNewName("HEAD")
	filesOpts.TrackedSymref = headName
	filesOpts.RetargetSymref = headName
	reftableOpts.TrackedSymref = headName
	reftableOpts.RetargetSymref = headName

	var protView *config.View
	if view != nil {
		pv := view.ProtectedView()
		protView = &pv
	}

	openOpts := gitdir.DefaultOpenOptions()
	openOpts.Trust = AdaptTrustChecker(host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   e,
		ProtectedView: protView,
	}))
	openOpts.TreeSupplier = gitdir.OSTreeSupplier(objBundle.GitDir.SharedPerm)
	openOpts.Objects = objBundle.GitDir
	openOpts.References.Files = filesOpts
	openOpts.References.Reftable = reftableOpts
	idxOpts.CompanionPID = filesOpts.CompanionPID
	openOpts.Index.File = idxOpts
	return openOpts, nil
}

// TranslateOpenOptions translates object, reference, index, ownership-trust,
// confined-tree, and `GIT_REFERENCE_BACKEND` settings from view, e, and pidLock
// into pure typed [gitdir.OpenOptions].
func TranslateOpenOptions(
	ctx context.Context,
	view *config.View,
	e host.Environment,
	pidLock lockfile.PIDLockOptions,
) (gitdir.OpenOptions, error) {
	if ctx == nil {
		panic("config/stores: nil context.Context in TranslateOpenOptions is misuse")
	}
	openOpts, err := translateBaseOpenOptions(ctx, view, e, pidLock)
	if err != nil {
		return gitdir.OpenOptions{}, err
	}
	if rawBackend, ok := e.LookupEnv("GIT_REFERENCE_BACKEND"); ok {
		rb, payload, hasPayload, pErr := gitdir.ParseRefStorageURI(rawBackend)
		if pErr != nil {
			return gitdir.OpenOptions{}, &repository.UnsupportedFormatError{
				Declaration: "GIT_REFERENCE_BACKEND",
				Value:       rawBackend,
				Reason:      pErr.Error(),
			}
		}
		openOpts.RefBackend = rb
		openOpts.RefStoragePayload = opt.FromCond(payload, hasPayload)
		openOpts.RefStorageOrigin = urlpolicy.Origin{
			Kind: urlpolicy.OriginEnvironment,
			Key:  "GIT_REFERENCE_BACKEND",
		}
	}
	return openOpts, nil
}

// ResolveUseReplacements resolves whether replacement references should be
// enabled under compatibility rules: it validates `core.useReplaceRefs`
// (default true) in view, checks whether `GIT_NO_REPLACE_OBJECTS` is present in
// e (including when set to `""` or `"0"`), and returns false when
// disableReplacements, `GIT_NO_REPLACE_OBJECTS` presence, or
// `core.useReplaceRefs=false` disables replacements, without mutating any
// process-global switch or stored references.
func ResolveUseReplacements(
	view *config.View,
	e host.Environment,
	disableReplacements bool,
) (bool, error) {
	useReplace, _, err := cfgrepo.TranslateUseReplaceRefs(view)
	if err != nil {
		return false, err
	}
	_, envNoReplace := e.LookupEnv("GIT_NO_REPLACE_OBJECTS")
	if disableReplacements || envNoReplace || !useReplace {
		return false, nil
	}
	return true, nil
}

// ApplyReplacementConfig resolves replacement enablement via
// [ResolveUseReplacements] and sets `openOpts.EnableReplacements` accordingly.
func ApplyReplacementConfig(
	openOpts gitdir.OpenOptions,
	view *config.View,
	e host.Environment,
	disableReplacements bool,
) (gitdir.OpenOptions, error) {
	useReplacements, err := ResolveUseReplacements(view, e, disableReplacements)
	if err != nil {
		return gitdir.OpenOptions{}, err
	}
	openOpts.EnableReplacements = useReplacements
	return openOpts, nil
}

// InitConfigWarning records a non-fatal warning datum emitted when
// `init.defaultObjectFormat` or `init.defaultRefFormat` names an unknown
// format.
type InitConfigWarning struct {
	Key    config.Key
	Origin config.Origin
	Value  string
}

// InitFormatOverrides supplies optional explicit caller overrides to
// [TranslateInitOptions].
type InitFormatOverrides struct {
	Format              object.Format
	RefBackend          gitdir.RefBackend
	RefStoragePayload   opt.Val[string]
	SubmodulePathConfig opt.Toggle
	InitialBranch       reference.Name
}

func filterNonRepositoryView(view *config.View) *config.View {
	if view == nil {
		return nil
	}
	entries, skips := view.Entries()
	filtered := make([]config.Entry, 0, len(entries))
	for _, entry := range entries {
		if entry.Origin.Scope == config.ScopeLocal || entry.Origin.Scope == config.ScopeWorktree {
			continue
		}
		filtered = append(filtered, entry)
	}
	protEntries, protSkips := view.ProtectedView().Entries()
	out := config.NewExpandedView(filtered, skips, protEntries, protSkips, true)
	return &out
}

// TranslateInitOptions translates non-repository configuration defaults
// (`init.defaultObjectFormat`, `init.defaultRefFormat`, `feature.experimental`,
// `init.defaultSubmodulePathConfig`, `init.defaultBranch`), host environment
// variables (`GIT_DEFAULT_HASH`, `GIT_DEFAULT_REF_FORMAT`,
// `GIT_REFERENCE_BACKEND`, `GIT_TEST_DEFAULT_INITIAL_BRANCH_NAME`), and caller
// overrides into pure typed [gitdir.InitOptions] and warning data.
func TranslateInitOptions(
	ctx context.Context,
	nonRepoView *config.View,
	e host.Environment,
	pidLock lockfile.PIDLockOptions,
	overrides InitFormatOverrides,
) (gitdir.InitOptions, []InitConfigWarning, error) {
	if ctx == nil {
		panic("config/stores: nil context.Context in TranslateInitOptions is misuse")
	}
	ovPayload, hasOvPayload := overrides.RefStoragePayload.Get()
	if overrides.RefBackend == gitdir.RefBackendUnset && hasOvPayload {
		return gitdir.InitOptions{}, nil, &gitdir.InvalidRepositoryInputError{
			Field:  "RefStoragePayload",
			Value:  ovPayload,
			Reason: "RefStoragePayload requires RefBackend to be set",
		}
	}
	if !overrides.SubmodulePathConfig.Valid() {
		return gitdir.InitOptions{}, nil, &gitdir.InvalidRepositoryInputError{
			Field:  "SubmodulePathConfig",
			Value:  overrides.SubmodulePathConfig.String(),
			Reason: "invalid SubmodulePathConfig toggle value",
		}
	}
	if err := ctx.Err(); err != nil {
		return gitdir.InitOptions{}, nil, err
	}

	filteredView := filterNonRepositoryView(nonRepoView)
	openOpts, err := translateBaseOpenOptions(ctx, filteredView, e, pidLock)
	if err != nil {
		return gitdir.InitOptions{}, nil, err
	}

	// 1. Traverse non-repository entries in source order for
	// init.defaultObjectFormat, init.defaultRefFormat, and feature.experimental.
	var (
		warnings  []InitConfigWarning
		cfgHash   object.Format
		cfgRef    gitdir.RefBackend
		hasCfgRef bool
	)
	if filteredView != nil {
		entries, _ := filteredView.Entries()
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return gitdir.InitOptions{}, nil, err
			}
			if entry.Key.HasSubsection() {
				continue
			}
			switch {
			case entry.Key.Section() == "init" && entry.Key.Name() == "defaultobjectformat":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return gitdir.InitOptions{}, nil, sErr
				}
				if parsed, fErr := object.ParseFormat(val); fErr == nil && parsed.Valid() {
					cfgHash = parsed
				} else {
					cfgHash = object.FormatUnset
					warnings = append(warnings, InitConfigWarning{
						Key:    entry.Key,
						Origin: entry.Origin,
						Value:  val,
					})
				}

			case entry.Key.Section() == "init" && entry.Key.Name() == "defaultrefformat":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return gitdir.InitOptions{}, nil, sErr
				}
				if rb, ok := gitdir.ParseRefBackend(val); ok {
					cfgRef = rb
					hasCfgRef = true
				} else {
					hasCfgRef = false
					warnings = append(warnings, InitConfigWarning{
						Key:    entry.Key,
						Origin: entry.Origin,
						Value:  val,
					})
				}

			case entry.Key.Section() == "feature" && entry.Key.Name() == "experimental":
				exp, bErr := entry.Bool()
				if bErr != nil {
					return gitdir.InitOptions{}, nil, bErr
				}
				if exp && !hasCfgRef {
					cfgRef = gitdir.RefBackendReftable
					hasCfgRef = true
				}
			}
		}
	}

	// 2. Hash format precedence: explicit override -> GIT_DEFAULT_HASH -> init.defaultObjectFormat -> SHA1.
	selectedFormat := object.SHA1
	switch {
	case overrides.Format != object.FormatUnset:
		if !overrides.Format.Valid() {
			return gitdir.InitOptions{}, warnings, &repository.UnsupportedFormatError{
				Declaration: "Format",
				Value:       overrides.Format.String(),
				Reason:      fmt.Sprintf("unsupported object format %q (expected sha1 or sha256)", overrides.Format),
			}
		}
		selectedFormat = overrides.Format

	default:
		if rawHash, ok := e.LookupEnv("GIT_DEFAULT_HASH"); ok {
			parsed, fErr := object.ParseFormat(rawHash)
			if fErr != nil || !parsed.Valid() {
				return gitdir.InitOptions{}, warnings, &repository.UnsupportedFormatError{
					Declaration: "GIT_DEFAULT_HASH",
					Value:       rawHash,
					Reason:      fmt.Sprintf("unknown hash algorithm %q", rawHash),
				}
			}
			selectedFormat = parsed
		} else if cfgHash.Valid() {
			selectedFormat = cfgHash
		}
	}

	// 3. Reference format precedence: explicit override -> GIT_REFERENCE_BACKEND
	// (after validating GIT_DEFAULT_REF_FORMAT first!) -> GIT_DEFAULT_REF_FORMAT ->
	// init.defaultRefFormat / feature.experimental -> files.
	var (
		selectedRefBackend gitdir.RefBackend
		selectedPayload    string
		hasSelectedPayload bool
		selectedOrigin     urlpolicy.Origin
	)
	if overrides.RefBackend != gitdir.RefBackendUnset {
		if !overrides.RefBackend.Valid() {
			return gitdir.InitOptions{}, warnings, &repository.UnsupportedFormatError{
				Declaration: "RefBackend",
				Value:       overrides.RefBackend.String(),
				Reason:      fmt.Sprintf("unsupported reference storage format %q", overrides.RefBackend),
			}
		}
		selectedRefBackend = overrides.RefBackend
		if hasOvPayload {
			selectedPayload = ovPayload
			hasSelectedPayload = true
		}
	} else {
		var (
			envDefRef    gitdir.RefBackend
			hasEnvDefRef bool
		)
		if rawDefRef, ok := e.LookupEnv("GIT_DEFAULT_REF_FORMAT"); ok {
			rb, valid := gitdir.ParseRefBackend(rawDefRef)
			if !valid {
				return gitdir.InitOptions{}, warnings, &repository.UnsupportedFormatError{
					Declaration: "GIT_DEFAULT_REF_FORMAT",
					Value:       rawDefRef,
					Reason:      fmt.Sprintf("unknown reference storage format %q", rawDefRef),
				}
			}
			envDefRef = rb
			hasEnvDefRef = true
		}

		if rawBackend, ok := e.LookupEnv("GIT_REFERENCE_BACKEND"); ok {
			rb, payload, hasPayload, pErr := gitdir.ParseRefStorageURI(rawBackend)
			if pErr != nil {
				return gitdir.InitOptions{}, warnings, &repository.UnsupportedFormatError{
					Declaration: "GIT_REFERENCE_BACKEND",
					Value:       rawBackend,
					Reason:      pErr.Error(),
				}
			}
			selectedRefBackend = rb
			selectedPayload = payload
			hasSelectedPayload = hasPayload
			if hasPayload {
				selectedOrigin = urlpolicy.Origin{
					Kind: urlpolicy.OriginEnvironment,
					Key:  "GIT_REFERENCE_BACKEND",
				}
			}
		} else if hasEnvDefRef {
			selectedRefBackend = envDefRef
		} else if hasCfgRef {
			selectedRefBackend = cfgRef
		} else {
			selectedRefBackend = gitdir.RefBackendFiles
		}
	}

	// 4. Submodule path config.
	submodulePathCfg := false
	if subCfg, ok := overrides.SubmodulePathConfig.Get(); ok {
		submodulePathCfg = subCfg
	} else if filteredView != nil {
		if entry, ok, _, lErr := config.LookupEffective(*filteredView, config.MustNewKey("init", "", "defaultSubmodulePathConfig"), config.SelectAllValues()); lErr != nil {
			return gitdir.InitOptions{}, warnings, lErr
		} else if ok {
			b, bErr := entry.Bool()
			if bErr != nil {
				return gitdir.InitOptions{}, warnings, bErr
			}
			submodulePathCfg = b
		}
	}

	// 5. Initial branch (`GIT_TEST_DEFAULT_INITIAL_BRANCH_NAME` -> `init.defaultBranch` -> `"master"`).
	var initialBranch reference.Name
	if !overrides.InitialBranch.IsZero() {
		full := overrides.InitialBranch.String()
		if !strings.HasPrefix(full, "refs/heads/") || !refpolicy.IsValidNativeRefSyntax(full, false) {
			return gitdir.InitOptions{}, warnings, &reference.InvalidNameError{
				Name:   full,
				Reason: "invalid initial branch name",
			}
		}
		initialBranch = overrides.InitialBranch
	} else {
		var shortBranch string
		hasBranch := false
		if envBr, ok := e.LookupEnv("GIT_TEST_DEFAULT_INITIAL_BRANCH_NAME"); ok && envBr != "" {
			shortBranch = envBr
			hasBranch = true
		} else if filteredView != nil {
			if entry, ok, _, lErr := config.LookupEffective(*filteredView, config.MustNewKey("init", "", "defaultBranch"), config.SelectAllValues()); lErr != nil {
				return gitdir.InitOptions{}, warnings, lErr
			} else if ok {
				val, sErr := entry.StringValue()
				if sErr != nil {
					return gitdir.InitOptions{}, warnings, sErr
				}
				shortBranch = val
				hasBranch = true
			}
		}
		if !hasBranch {
			shortBranch = "master"
		}
		fullRef := "refs/heads/" + shortBranch
		parsedName, nErr := reference.NewName(fullRef)
		if nErr != nil || !refpolicy.IsValidNativeRefSyntax(fullRef, false) {
			return gitdir.InitOptions{}, warnings, &reference.InvalidNameError{
				Name:   fullRef,
				Reason: fmt.Sprintf("invalid initial branch name %q", shortBranch),
			}
		}
		initialBranch = parsedName
	}

	out := gitdir.DefaultInitOptions()
	out.Format = selectedFormat
	out.RefBackend = selectedRefBackend
	out.RefStoragePayload = opt.FromCond(selectedPayload, hasSelectedPayload)
	out.RefStorageOrigin = selectedOrigin
	out.SubmodulePathConfig = submodulePathCfg
	out.InitialBranch = initialBranch
	out.Open = openOpts
	return out, warnings, nil
}
