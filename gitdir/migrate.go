package gitdir

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/repository"
	reffiles "github.com/greatliontech/git-go/stores/reference/files"
	refreftable "github.com/greatliontech/git-go/stores/reference/reftable"
)

const migrationRandomAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// ParseRefBackend parses a bare reference storage format name (`"files"` or
// `"reftable"`), rejecting URIs, uppercase spellings, and unknown names.
func ParseRefBackend(raw string) (RefBackend, bool) {
	switch raw {
	case "files":
		return RefBackendFiles, true
	case "reftable":
		return RefBackendReftable, true
	default:
		return RefBackend(255), false
	}
}

// MigrateRefFormatOptions configures [MigrateRefFormat].
//
// Zero-value scalar fields carry literal false/zero semantics (`DropHistory:
// false` migrates reflog history; `DryRun: false` performs the live format
// switch; `LockTimeout: 0` makes a single immediate lock attempt). Use
// [DefaultMigrateRefFormatOptions] for standard lock wait bounds.
type MigrateRefFormatOptions struct {
	DropHistory     bool
	DryRun          bool
	LockTimeout     time.Duration
	HasMappingTable bool
}

// DefaultMigrateRefFormatOptions returns standard [MigrateRefFormatOptions]
// (`LockTimeout: time.Second`).
func DefaultMigrateRefFormatOptions() MigrateRefFormatOptions {
	return MigrateRefFormatOptions{
		LockTimeout: time.Second,
	}
}

// MigrateRefFormatResult reports the outcome of [MigrateRefFormat].
type MigrateRefFormatResult struct {
	// StagingDir names the `ref_migration.XXXXXX` directory when DryRun is true
	// or when a post-copy switch phase fails while the staged copy remains intact.
	StagingDir      string
	Migrated        bool
	CompletedPhases []string
}

type migrateHooks struct {
	afterCopy       func(stagingDir string) error
	afterConfigLock func(stagingDir string) error
	afterRemoveOld  func(stagingDir string) error
	afterMoveNew    func(stagingDir string) error
	syncDir         func(dir string) error
}

// MigrateRefFormat migrates a directory-backed [repository.Repository]'s
// reference storage format between [RefBackendFiles] and [RefBackendReftable].
func MigrateRefFormat(
	ctx context.Context,
	repo *repository.Repository,
	target RefBackend,
	opts MigrateRefFormatOptions,
) (MigrateRefFormatResult, error) {
	return migrateRefFormat(ctx, repo, target, opts, migrateHooks{})
}

// MigrateLayoutRefFormat migrates a `.git` [Layout]'s reference storage format
// between [RefBackendFiles] and [RefBackendReftable] without requiring an
// assembled [*repository.Repository] or [*Registry].
func MigrateLayoutRefFormat(
	ctx context.Context,
	layout Layout,
	target RefBackend,
	opts MigrateRefFormatOptions,
) (MigrateRefFormatResult, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in MigrateLayoutRefFormat is misuse")
	}
	if !target.Valid() {
		return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
			Reason: fmt.Sprintf("unknown reference storage format %q", target),
		}
	}
	if opts.LockTimeout < 0 {
		return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
			Reason: "negative lock timeout",
		}
	}
	if strings.TrimSpace(layout.CommonDir) == "" {
		return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
			Reason: "empty layout CommonDir",
		}
	}
	if layout.GitDir == "" {
		layout.GitDir = layout.CommonDir
	}
	objFormat := layout.Format.ObjectFormat
	if !objFormat.Valid() {
		objFormat = object.SHA1
	}
	return migrateLayoutRefFormat(ctx, layout, nil, nil, objFormat, opts.HasMappingTable, target, opts, migrateHooks{})
}

func migrateRefFormat(
	ctx context.Context,
	repo *repository.Repository,
	target RefBackend,
	opts MigrateRefFormatOptions,
	hooks migrateHooks,
) (MigrateRefFormatResult, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in MigrateRefFormat is misuse")
	}
	if !target.Valid() {
		return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
			Reason: fmt.Sprintf("unknown reference storage format %q", target),
		}
	}
	if opts.LockTimeout < 0 {
		return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
			Reason: "negative lock timeout",
		}
	}
	if repo == nil {
		return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
			Reason: "nil repository",
		}
	}
	if err := checkContext(ctx); err != nil {
		return MigrateRefFormatResult{}, err
	}

	refStore, hasRefStore := reference.UnwrapAs[*ReferenceStore](repo.RawReferences())
	if !hasRefStore || refStore == nil {
		refStore, hasRefStore = reference.UnwrapAs[*ReferenceStore](repo.References())
	}
	if !hasRefStore || refStore == nil {
		return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
			Reason: "repository is not backed by a gitdir ReferenceStore",
		}
	}

	reg, _ := RegistryOf(repo)
	var layout Layout
	if reg != nil {
		layout = reg.Layout()
	} else {
		snap := refStore.openConfigSnapshot()
		commonDir := snap.commonDir
		gitDir := snap.opts.WorktreeDir
		if gitDir == "" {
			gitDir = commonDir
		}
		if commonDir != "" {
			fmtHeader, _, fErr := readRepositoryFormatAndWorktreeSettings(filepath.Join(commonDir, "config"))
			if fErr == nil {
				layout = Layout{
					GitDir:     gitDir,
					CommonDir:  commonDir,
					WorktreeID: snap.opts.WorktreeID,
					Format:     fmtHeader,
					Provenance: ProvenanceExact,
				}
			} else {
				layout = Layout{
					GitDir:     gitDir,
					CommonDir:  commonDir,
					WorktreeID: snap.opts.WorktreeID,
					Format: RepositoryFormat{
						ObjectFormat: repo.Format(),
						RefBackend:   refStore.Backend(),
					},
					Provenance: ProvenanceExact,
				}
			}
		}
	}
	return migrateLayoutRefFormat(ctx, layout, reg, refStore, repo.Format(), repo.MappingTable() != nil || opts.HasMappingTable, target, opts, hooks)
}

func hasLinkedWorktreeEntriesOnDisk(commonDir string) (bool, error) {
	wtRoot := filepath.Join(commonDir, "worktrees")
	entries, err := fsio.ReadDir(wtRoot)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return false, nil
		}
		return false, &StorageFailureError{Path: wtRoot, Op: "readdir", Cause: err}
	}
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		if _, stErr := os.Stat(filepath.Join(wtRoot, ent.Name(), "gitdir")); stErr == nil {
			return true, nil
		}
	}
	return false, nil
}

func migrateLayoutRefFormat(
	ctx context.Context,
	layout Layout,
	reg *Registry,
	refStore *ReferenceStore,
	objFormat object.Format,
	hasMappingTable bool,
	target RefBackend,
	opts MigrateRefFormatOptions,
	hooks migrateHooks,
) (MigrateRefFormatResult, error) {
	if err := checkContext(ctx); err != nil {
		return MigrateRefFormatResult{}, err
	}
	if layout.CommonDir == "" || layout.GitDir == "" {
		return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
			Reason: "repository is not backed by a gitdir Layout",
		}
	}
	if layout.IsLinkedWorktree() || (refStore != nil && refStore.IsLinkedWorktree()) {
		return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
			Reason: "migrating repositories with linked worktrees is not supported",
		}
	}

	syncDirFn := fsio.SyncDir
	if hooks.syncDir != nil {
		syncDirFn = hooks.syncDir
	}

	// Acquire worktree-registry coordination and shared reference coordination
	// exclusion in strict hold order.
	coord := getCommonDirCoord(layout.CommonDir)
	migCtx, releaseWTCoord, err := coord.wtCoord.acquireExclusive(ctx, opts.LockTimeout, filepath.Join(layout.CommonDir, "worktrees"))
	if err != nil {
		return MigrateRefFormatResult{}, err
	}
	defer releaseWTCoord()

	releaseCoord, err := coord.acquireExclusive(migCtx, opts.LockTimeout, "reference-migration", layout.CommonDir)
	if err != nil {
		return MigrateRefFormatResult{}, err
	}
	defer releaseCoord()

	migCtx = withMigrationCoordBypass(migCtx, coord)
	if reg != nil {
		layout = reg.Layout()
	}

	if refStore == nil {
		freshFmt, fErr := ReadRepositoryFormat(filepath.Join(layout.CommonDir, "config"))
		if fErr != nil {
			return MigrateRefFormatResult{}, fErr
		}
		layout.Format = freshFmt
		if freshFmt.ObjectFormat.Valid() {
			objFormat = freshFmt.ObjectFormat
		}
		effBackend := layout.Format.RefBackend
		if effBackend == RefBackendUnset {
			effBackend = RefBackendFiles
		}
		refOpts := DefaultReferenceOptions()
		refOpts.StorageRoot = layout.ReferenceStorageRoot()
		refOpts.Backend = effBackend
		openedRefs, oErr := OpenReferences(migCtx, layout.CommonDir, objFormat, refOpts)
		if oErr != nil {
			return MigrateRefFormatResult{}, oErr
		}
		defer func() { _ = openedRefs.Close() }()
		refStore = openedRefs
	}

	currentBackend := refStore.Backend()
	if currentBackend == target {
		return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
			Reason: fmt.Sprintf("current and target reference storage format are both %q", target),
		}
	}

	if reg != nil {
		regs, rErr := reg.ListRegistrations(migCtx)
		if rErr != nil {
			return MigrateRefFormatResult{}, rErr
		}
		for _, r := range regs {
			if !r.IsMain {
				return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
					Reason: "migrating repositories with linked worktrees is not supported",
				}
			}
		}
	} else {
		hasDiskWT, dErr := hasLinkedWorktreeEntriesOnDisk(layout.CommonDir)
		if dErr != nil {
			return MigrateRefFormatResult{}, dErr
		}
		if hasDiskWT {
			return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
				Reason: "migrating repositories with linked worktrees is not supported",
			}
		}
	}
	hasWT, err := refStore.HasDeclaredWorktrees()
	if err != nil {
		return MigrateRefFormatResult{}, err
	}
	if hasWT {
		return MigrateRefFormatResult{}, &reference.MigrationRefusedError{
			Reason: "migrating repositories with linked worktrees is not supported",
		}
	}

	storageRoot := refStore.StorageRoot()
	if storageRoot == "" {
		storageRoot = layout.ReferenceStorageRoot()
	}

	configPath := filepath.Join(layout.CommonDir, "config")
	rawConfig, err := readOptionalCommonConfig(configPath)
	if err != nil {
		return MigrateRefFormatResult{}, err
	}
	if _, _, err := buildAndValidateMigratedConfig(migCtx, rawConfig, configPath, objFormat, hasMappingTable, layout.Format, layout.CommonDir, layout.GitDir, storageRoot, target); err != nil {
		return MigrateRefFormatResult{}, err
	}

	baseRefCfg := refStore.openConfigSnapshot()
	baseRefOpts := baseRefCfg.opts
	perm := baseRefOpts.Files.Perm
	if currentBackend == RefBackendReftable && perm.IsUmask() {
		perm = baseRefOpts.Reftable.Perm
	}
	var companionPID int
	if currentBackend == RefBackendFiles {
		companionPID = baseRefOpts.Files.CompanionPID
		if companionPID <= 0 {
			companionPID = baseRefOpts.Reftable.CompanionPID
		}
	} else {
		companionPID = baseRefOpts.Reftable.CompanionPID
		if companionPID <= 0 {
			companionPID = baseRefOpts.Files.CompanionPID
		}
	}

	if err := checkContext(ctx); err != nil {
		return MigrateRefFormatResult{}, err
	}

	// Phase 1 ("copy"): create <gitDir>/ref_migration.<6-alnum> and populate via reflog.Migrate.
	stagingDir, err := createMigrationStagingDir(layout.GitDir, perm)
	if err != nil {
		return MigrateRefFormatResult{}, err
	}

	cleanupStaging := func() {
		_ = os.RemoveAll(stagingDir)
	}

	if err := initStagedMigrationDirs(stagingDir, target, perm); err != nil {
		cleanupStaging()
		return MigrateRefFormatResult{}, err
	}

	dstOpts := DefaultReferenceOptions()
	if currentBackend == RefBackendFiles {
		dstOpts.Files = baseRefOpts.Files
	} else if currentBackend == RefBackendReftable {
		dstOpts.Reftable = baseRefOpts.Reftable
	}
	dstOpts.StorageRoot = stagingDir
	dstOpts.WorktreeDir = ""
	dstOpts.WorktreeID = ""
	dstOpts.Backend = target
	dstOpts.Files.Validator = nil
	dstOpts.Files.TrackedSymref = reference.Name{}
	dstOpts.Files.RetargetSymref = reference.Name{}
	dstOpts.Files.RepoDir = stagingDir
	dstOpts.Files.Perm = perm
	dstOpts.Files.CompanionPID = companionPID
	dstOpts.Reftable.Validator = nil
	dstOpts.Reftable.TrackedSymref = reference.Name{}
	dstOpts.Reftable.RetargetSymref = reference.Name{}
	dstOpts.Reftable.Perm = perm
	dstOpts.Reftable.CompanionPID = companionPID

	dstStore, err := OpenReferences(migCtx, stagingDir, objFormat, dstOpts)
	if err != nil {
		cleanupStaging()
		return MigrateRefFormatResult{}, err
	}
	closeDst := func() {
		if dstStore != nil {
			_ = dstStore.Close()
			dstStore = nil
		}
	}
	defer closeDst()

	srcView := refStore.migrationSourceView()
	var migratedRefNames []string
	if err := srcView.Each(migCtx, "", func(r reference.Ref) error {
		migratedRefNames = append(migratedRefNames, r.Name)
		return nil
	}); err != nil {
		closeDst()
		cleanupStaging()
		return MigrateRefFormatResult{}, err
	}

	if err := reflog.Migrate(
		migCtx,
		srcView,
		reference.RawView(dstStore),
		reflog.MigrateOptions{DropHistory: opts.DropHistory},
	); err != nil {
		closeDst()
		cleanupStaging()
		return MigrateRefFormatResult{}, err
	}
	closeDst()

	if target == RefBackendReftable && !layout.Format.HasRefStoragePayload {
		if err := writeNewStagedFileDurable(filepath.Join(stagingDir, "HEAD"), []byte(DummyRecognitionHead), 0o644, perm, false); err != nil {
			cleanupStaging()
			return MigrateRefFormatResult{}, err
		}
		if err := writeNewStagedFileDurable(filepath.Join(stagingDir, "refs", "heads"), []byte(reftableStubRefsHeads), 0o644, perm, false); err != nil {
			cleanupStaging()
			return MigrateRefFormatResult{}, err
		}
	}

	if err := syncTreeDurable(stagingDir, syncDirFn); err != nil {
		cleanupStaging()
		return MigrateRefFormatResult{}, err
	}
	if err := syncDirFn(layout.GitDir); err != nil {
		cleanupStaging()
		return MigrateRefFormatResult{}, &StorageFailureError{
			Path:  layout.GitDir,
			Op:    "sync-dir",
			Cause: err,
		}
	}

	result := MigrateRefFormatResult{
		StagingDir:      stagingDir,
		Migrated:        false,
		CompletedPhases: []string{"copy"},
	}

	if opts.DryRun {
		return result, nil
	}

	// From here on, any error preserves stagingDir and returns result with
	// result.StagingDir and result.CompletedPhases intact.
	if hooks.afterCopy != nil {
		if err := hooks.afterCopy(stagingDir); err != nil {
			return result, err
		}
	}
	if err := checkContext(ctx); err != nil {
		return result, err
	}

	// Acquire <commonDir>/config.lock and stage edited config bytes before
	// removing the old reference store on disk.
	configLock, acqErr := lockfile.Acquire(ctx, configPath, lockfile.AcquireOptions{
		WaitBound:    opts.LockTimeout,
		Perm:         perm,
		BaseMode:     0o666,
		CompanionPID: companionPID,
	})
	if acqErr != nil {
		return result, mapMigrateConfigLockErr(configPath, "acquire-config-lock", result.CompletedPhases, acqErr)
	}
	defer func() {
		if configLock != nil {
			_ = configLock.Rollback()
		}
	}()

	if hooks.afterConfigLock != nil {
		if err := hooks.afterConfigLock(stagingDir); err != nil {
			return result, err
		}
	}
	if err := checkContext(ctx); err != nil {
		return result, err
	}

	lockedConfigBytes, err := readOptionalCommonConfig(configPath)
	if err != nil {
		return result, err
	}
	noCancelMigCtx := context.WithoutCancel(migCtx)
	finalConfigBytes, proposedFmt, err := buildAndValidateMigratedConfig(noCancelMigCtx, lockedConfigBytes, configPath, objFormat, hasMappingTable, layout.Format, layout.CommonDir, layout.GitDir, storageRoot, target)
	if err != nil {
		return result, err
	}
	if _, wErr := configLock.Write(finalConfigBytes); wErr != nil {
		return result, mapMigrateConfigLockErr(configPath, "write-config-lock", result.CompletedPhases, wErr)
	}
	if sErr := configLock.Sync(); sErr != nil {
		return result, mapMigrateConfigLockErr(configPath, "sync-config-lock", result.CompletedPhases, sErr)
	}

	canonStorageRoot := fsio.CanonicalizeBestEffort(filepath.Clean(storageRoot))

	// Guard physical switch against concurrent standalone readers.
	coord.switchMu.Lock()
	defer coord.switchMu.Unlock()

	// Evict cached open reftable handles on live cores backed by storageRoot
	// before Phase 2 removes the old directory tree so open .ref FDs never
	// obstruct on-disk cleanup or linger after removal.
	if currentBackend == RefBackendReftable {
		if refStore.core != nil {
			refStore.core.evictReftableCaches()
		}
		for _, c := range coord.liveCores() {
			if c == nil || c == refStore.core || c.isClosed() {
				continue
			}
			cCfg := c.openConfigSnapshot()
			effRoot := cCfg.opts.StorageRoot
			if effRoot == "" {
				effRoot = cCfg.commonDir
			}
			if effRoot == "" || fsio.CanonicalizeBestEffort(filepath.Clean(effRoot)) != canonStorageRoot {
				continue
			}
			c.evictReftableCaches()
		}
	}

	// Phase 2 ("remove-old-store"): remove current store's reference and reflog files.
	if err := removeOldRefStoreOnDisk(
		currentBackend,
		storageRoot,
		layout.GitDir,
		layout.Format.HasRefStoragePayload,
		migratedRefNames,
		baseRefOpts.Files.MemberFilter,
	); err != nil {
		return result, err
	}
	result.CompletedPhases = append(result.CompletedPhases, "remove-old-store")

	if hooks.afterRemoveOld != nil {
		if err := hooks.afterRemoveOld(stagingDir); err != nil {
			return result, err
		}
	}

	// Phase 3 ("move-new-store"): move staged store entries into storageRoot and make durable.
	movedNames, err := moveStagedRefEntries(stagingDir, storageRoot, perm)
	if err != nil {
		return result, err
	}
	// All staged entries have now been moved out of stagingDir into storageRoot;
	// clear StagingDir so subsequent Phase 3 sync or Phase 4 errors never report
	// an emptied or removed staging directory.
	result.StagingDir = ""
	for _, name := range movedNames {
		dstPath := filepath.Join(storageRoot, name)
		fi, lErr := os.Lstat(dstPath)
		if lErr != nil {
			return result, &StorageFailureError{Path: dstPath, Op: "lstat", Cause: lErr}
		}
		if fi.IsDir() {
			if sErr := syncTreeDurable(dstPath, syncDirFn); sErr != nil {
				return result, sErr
			}
		} else if fi.Mode().IsRegular() {
			if sErr := syncRegularFileDurable(dstPath); sErr != nil {
				return result, sErr
			}
		}
	}
	if sErr := syncDirFn(storageRoot); sErr != nil {
		return result, &OutcomeUnknownError{
			Path:      storageRoot,
			Op:        "sync-storage-root",
			Completed: slices.Clone(result.CompletedPhases),
			Uncertain: []string{"move-new-store"},
			Cause:     sErr,
		}
	}
	if filepath.Clean(storageRoot) != filepath.Clean(layout.GitDir) {
		if sErr := syncDirFn(layout.GitDir); sErr != nil {
			return result, &OutcomeUnknownError{
				Path:      layout.GitDir,
				Op:        "sync-gitdir",
				Completed: slices.Clone(result.CompletedPhases),
				Uncertain: []string{"move-new-store"},
				Cause:     sErr,
			}
		}
	}
	result.CompletedPhases = append(result.CompletedPhases, "move-new-store")

	if hooks.afterMoveNew != nil {
		if err := hooks.afterMoveNew(stagingDir); err != nil {
			return result, err
		}
	}

	// Phase 4 ("update-config"): commit <commonDir>/config, remove emptied stagingDir,
	// sync parent directories, and swap all live ReferenceStore & Registry handles.
	committedLock := configLock
	configLock = nil
	if cErr := committedLock.Commit(noCancelMigCtx); cErr != nil {
		return result, mapMigrateConfigLockErr(configPath, "commit-config", result.CompletedPhases, cErr)
	}
	if hooks.syncDir != nil {
		if sErr := hooks.syncDir(layout.CommonDir); sErr != nil {
			return result, &OutcomeUnknownError{
				Path:      configPath,
				Op:        "sync-common-dir",
				Completed: slices.Clone(result.CompletedPhases),
				Uncertain: []string{"update-config"},
				Cause:     sErr,
			}
		}
	}

	if rmErr := fsio.RemoveEmptyDir(stagingDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return result, &OutcomeUnknownError{
			Path:      stagingDir,
			Op:        "rmdir-staging",
			Completed: slices.Clone(result.CompletedPhases),
			Uncertain: []string{"update-config"},
			Cause:     rmErr,
		}
	}
	if sErr := syncDirFn(layout.GitDir); sErr != nil {
		return result, &OutcomeUnknownError{
			Path:      layout.GitDir,
			Op:        "sync-gitdir",
			Completed: slices.Clone(result.CompletedPhases),
			Uncertain: []string{"update-config"},
			Cause:     sErr,
		}
	}

	reopenCoreForTarget := func(c *refStoreCore) (refOpenConfig, *partition.Store, error) {
		cCfg := c.openConfigSnapshot()
		srcBackend := cCfg.opts.Backend
		cCfg.opts.Backend = target
		if srcBackend == RefBackendFiles && target == RefBackendReftable {
			unconfigured := isUnconfiguredReftableOptions(cCfg.opts.Reftable)
			if unconfigured {
				cCfg.opts.Reftable = refreftable.DefaultOptions()
			}
			if cCfg.opts.Reftable.Validator == nil {
				cCfg.opts.Reftable.Validator = cCfg.opts.Files.Validator
			}
			if cCfg.opts.Reftable.Perm.IsUmask() {
				cCfg.opts.Reftable.Perm = cCfg.opts.Files.Perm
			}
			if cCfg.opts.Reftable.CompanionPID <= 0 {
				cCfg.opts.Reftable.CompanionPID = cCfg.opts.Files.CompanionPID
			}
			if (unconfigured || cCfg.opts.Reftable.CoordinationLockTimeout == 0) && cCfg.opts.Files.CoordinationLockTimeout > 0 {
				cCfg.opts.Reftable.CoordinationLockTimeout = cCfg.opts.Files.CoordinationLockTimeout
			}
			if cCfg.opts.Reftable.ExcludeNames == nil {
				cCfg.opts.Reftable.ExcludeNames = cCfg.opts.Files.ExcludeNames
			}
			if cCfg.opts.Reftable.TrackedSymref.IsZero() {
				cCfg.opts.Reftable.TrackedSymref = cCfg.opts.Files.TrackedSymref
			}
			if cCfg.opts.Reftable.RetargetSymref.IsZero() {
				cCfg.opts.Reftable.RetargetSymref = cCfg.opts.Files.RetargetSymref
			}
			if !cCfg.opts.Reftable.CoordinationOwner.IsSet() {
				cCfg.opts.Reftable.CoordinationOwner = cCfg.opts.Files.CoordinationOwner
			}
		} else if srcBackend == RefBackendReftable && target == RefBackendFiles {
			unconfigured := isUnconfiguredFilesOptions(cCfg.opts.Files)
			if unconfigured {
				accessBoundary := cCfg.opts.Files.AccessBoundary
				repoDir := cCfg.opts.Files.RepoDir
				cCfg.opts.Files = reffiles.DefaultOptions()
				cCfg.opts.Files.AccessBoundary = accessBoundary
				cCfg.opts.Files.RepoDir = repoDir
			}
			if cCfg.opts.Files.Validator == nil {
				cCfg.opts.Files.Validator = cCfg.opts.Reftable.Validator
			}
			if cCfg.opts.Files.Perm.IsUmask() {
				cCfg.opts.Files.Perm = cCfg.opts.Reftable.Perm
			}
			if cCfg.opts.Files.CompanionPID <= 0 {
				cCfg.opts.Files.CompanionPID = cCfg.opts.Reftable.CompanionPID
			}
			if (unconfigured || cCfg.opts.Files.CoordinationLockTimeout == 0) && cCfg.opts.Reftable.CoordinationLockTimeout > 0 {
				cCfg.opts.Files.CoordinationLockTimeout = cCfg.opts.Reftable.CoordinationLockTimeout
			}
			if cCfg.opts.Files.ExcludeNames == nil {
				cCfg.opts.Files.ExcludeNames = cCfg.opts.Reftable.ExcludeNames
			}
			if cCfg.opts.Files.TrackedSymref.IsZero() {
				cCfg.opts.Files.TrackedSymref = cCfg.opts.Reftable.TrackedSymref
			}
			if cCfg.opts.Files.RetargetSymref.IsZero() {
				cCfg.opts.Files.RetargetSymref = cCfg.opts.Reftable.RetargetSymref
			}
			if !cCfg.opts.Files.CoordinationOwner.IsSet() {
				cCfg.opts.Files.CoordinationOwner = cCfg.opts.Reftable.CoordinationOwner
			}
		}
		if cCfg.opts.Files.Perm.IsUmask() {
			cCfg.opts.Files.Perm = perm
		}
		if cCfg.opts.Reftable.Perm.IsUmask() {
			cCfg.opts.Reftable.Perm = perm
		}
		p, err := openPartitionFromNormalizedConfig(noCancelMigCtx, cCfg, nil)
		return cCfg, p, err
	}

	// Reopen and swap the migrating repository's own ReferenceStore and Registry first.
	if refStore.core != nil && !refStore.core.isClosed() {
		mainCfg, mainPart, oErr := reopenCoreForTarget(refStore.core)
		if oErr != nil {
			return result, &OutcomeUnknownError{
				Path:      storageRoot,
				Op:        "reopen-references",
				Completed: slices.Clone(result.CompletedPhases),
				Uncertain: []string{"update-config"},
				Cause:     oErr,
			}
		}
		refStore.core.swapMigratedBackend(target, mainCfg, mainPart)
	}
	if reg != nil {
		reg.setMigratedFormat(proposedFmt)
	}

	// Reopen and swap any other live main-worktree ReferenceStore cores on coord
	// whose effective shared StorageRoot matches canonStorageRoot, leaving closed
	// cores, linked worktree cores, and distinct-StorageRoot standalone stores
	// untouched.
	var extraCores []*refStoreCore
	for _, c := range coord.liveCores() {
		if c == nil || c == refStore.core || c.isClosed() || slices.Contains(extraCores, c) {
			continue
		}
		cCfg := c.openConfigSnapshot()
		if cCfg.opts.WorktreeDir != "" {
			continue
		}
		effRoot := cCfg.opts.StorageRoot
		if effRoot == "" {
			effRoot = cCfg.commonDir
		}
		if effRoot == "" || fsio.CanonicalizeBestEffort(filepath.Clean(effRoot)) != canonStorageRoot {
			continue
		}
		extraCores = append(extraCores, c)
	}
	extraCfgs := make([]refOpenConfig, len(extraCores))
	extraParts := make([]*partition.Store, len(extraCores))
	for i, c := range extraCores {
		cfg, p, oErr := reopenCoreForTarget(c)
		if oErr != nil {
			for j := range i {
				_ = closeOwnedPartition(extraParts[j], true)
			}
			return result, &OutcomeUnknownError{
				Path:      storageRoot,
				Op:        "reopen-references",
				Completed: slices.Clone(result.CompletedPhases),
				Uncertain: []string{"update-config"},
				Cause:     oErr,
			}
		}
		extraCfgs[i] = cfg
		extraParts[i] = p
	}
	for i, c := range extraCores {
		c.swapMigratedBackend(target, extraCfgs[i], extraParts[i])
	}

	for _, liveReg := range coord.liveRegistries() {
		if liveReg == nil || liveReg == reg {
			continue
		}
		liveLayout := liveReg.Layout()
		if liveLayout.IsLinkedWorktree() {
			continue
		}
		liveRefRoot := liveLayout.ReferenceStorageRoot()
		if liveRefRoot == "" || fsio.CanonicalizeBestEffort(filepath.Clean(liveRefRoot)) != canonStorageRoot {
			continue
		}
		liveReg.setMigratedFormat(proposedFmt)
	}

	result.CompletedPhases = append(result.CompletedPhases, "update-config")
	result.Migrated = true
	return result, nil
}

func readOptionalCommonConfig(configPath string) ([]byte, error) {
	_, raw, err := fsio.ReadNonDir(configPath)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return nil, nil
		}
		return nil, &StorageFailureError{
			Path:  configPath,
			Op:    "read",
			Cause: err,
		}
	}
	return raw, nil
}

func payloadCollidesWithRepoDirs(payload, commonDir, gitDir, storageRoot string) bool {
	if payload == "" || filepath.Clean(payload) == "." {
		return true
	}
	cleanCommon := filepath.Clean(commonDir)
	cleanGit := filepath.Clean(gitDir)
	canonCommon := fsio.CanonicalizeBestEffort(cleanCommon)
	canonGit := fsio.CanonicalizeBestEffort(cleanGit)

	matchesRepoDir := func(p string) bool {
		if p == "" {
			return false
		}
		clean := filepath.Clean(p)
		if clean == cleanCommon || clean == cleanGit {
			return true
		}
		canon := fsio.CanonicalizeBestEffort(clean)
		return (canonCommon != "" && canon == canonCommon) || (canonGit != "" && canon == canonGit)
	}

	resolved := payload
	if !filepath.IsAbs(resolved) && commonDir != "" {
		resolved = filepath.Join(commonDir, resolved)
	}
	if matchesRepoDir(resolved) {
		return true
	}
	return matchesRepoDir(storageRoot)
}

func buildAndValidateMigratedConfig(
	ctx context.Context,
	rawConfig []byte,
	configPath string,
	objFormat object.Format,
	hasMappingTable bool,
	curFormat RepositoryFormat,
	commonDir string,
	gitDir string,
	storageRoot string,
	target RefBackend,
) ([]byte, RepositoryFormat, error) {
	hasPayload := curFormat.HasRefStoragePayload
	payload := curFormat.RefStoragePayload
	if diskFmt, _, dErr := parseRepositoryFormatAndWorktreeSettings(rawConfig, configPath); dErr == nil && diskFmt.HasRefStoragePayload {
		hasPayload = true
		payload = diskFmt.RefStoragePayload
	}
	if hasPayload && target == RefBackendFiles && payloadCollidesWithRepoDirs(payload, commonDir, gitDir, storageRoot) {
		return nil, RepositoryFormat{}, &repository.UnsupportedFormatError{
			Location:    configPath,
			Declaration: "extensions.refStorage",
			Value:       "files://" + payload,
			Reason:      "files reference storage payload collides with common directory recognition stubs",
		}
	}

	origin := config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  configPath,
	}
	parsed, err := config.Parse(rawConfig, origin)
	if err != nil {
		return nil, RepositoryFormat{}, err
	}

	var (
		refStorageCount int
		hasOtherV1Ext   bool
	)
	for _, entry := range parsed.Entries {
		if entry.Key.Section() != "extensions" {
			continue
		}
		ext := entry.Key.Name()
		if entry.Key.HasSubsection() {
			ext = entry.Key.Subsection() + "." + entry.Key.Name()
		}
		switch ext {
		case "noop", "preciousobjects", "partialclone", "worktreeconfig":
			// Valid in v0 and v1.
		case "refstorage":
			refStorageCount++
		default:
			// Any other known v1 extension (objectFormat, compatObjectFormat,
			// relativeWorktrees, submodulePathConfig, noop-v1) keeps version=1;
			// unknown extensions stay ignored if targetVersion remains 0.
			switch ext {
			case "noop-v1", "objectformat", "compatobjectformat", "relativeworktrees", "submodulepathconfig":
				hasOtherV1Ext = true
			}
		}
	}

	targetVersion := 0
	if objFormat != object.SHA1 || target != RefBackendFiles || hasPayload || hasOtherV1Ext {
		targetVersion = 1
	}

	refStorageKey, _ := config.ParseKey("extensions.refstorage")
	repoFmtKey, _ := config.ParseKey("core.repositoryformatversion")

	edited := rawConfig
	if hasPayload {
		edited, err = config.EditBytesContext(ctx, edited, origin, config.EditOp{
			Kind:       config.EditSet,
			Key:        refStorageKey,
			Value:      target.String() + "://" + payload,
			RawSection: "extensions",
			RawName:    "refStorage",
		})
		if err != nil {
			return nil, RepositoryFormat{}, err
		}
	} else if target != RefBackendFiles {
		edited, err = config.EditBytesContext(ctx, edited, origin, config.EditOp{
			Kind:       config.EditSet,
			Key:        refStorageKey,
			Value:      target.String(),
			RawSection: "extensions",
			RawName:    "refStorage",
		})
		if err != nil {
			return nil, RepositoryFormat{}, err
		}
	} else if refStorageCount > 0 {
		edited, err = config.EditBytesContext(ctx, edited, origin, config.EditOp{
			Kind: config.EditUnset,
			Key:  refStorageKey,
		})
		if err != nil {
			return nil, RepositoryFormat{}, err
		}
	}

	edited, err = config.EditBytesContext(ctx, edited, origin, config.EditOp{
		Kind:       config.EditSet,
		Key:        repoFmtKey,
		Value:      strconv.Itoa(targetVersion),
		RawSection: "core",
		RawName:    "repositoryformatversion",
	})
	if err != nil {
		return nil, RepositoryFormat{}, err
	}

	proposedFmt, _, err := parseRepositoryFormatAndWorktreeSettings(edited, configPath)
	if err != nil {
		return nil, RepositoryFormat{}, mapUnknownExtensionToUnsupported(configPath, err)
	}

	if proposedFmt.ObjectFormat != objFormat {
		return nil, RepositoryFormat{}, &repository.UnsupportedFormatError{
			Location:    configPath,
			Declaration: "extensions.objectFormat",
			Value:       proposedFmt.ObjectFormat.String(),
			Version:     proposedFmt.Version,
			HasVersion:  proposedFmt.HasVersion,
			Reason:      fmt.Sprintf("configured objectFormat %q disagrees with open repository format %q", proposedFmt.ObjectFormat, objFormat),
		}
	}
	if proposedFmt.CompatObjectFormat.Valid() && !hasMappingTable {
		return nil, RepositoryFormat{}, &repository.UnsupportedFormatError{
			Location:    configPath,
			Declaration: "extensions.compatObjectFormat",
			Value:       proposedFmt.CompatObjectFormat.String(),
			Version:     proposedFmt.Version,
			HasVersion:  proposedFmt.HasVersion,
			Reason:      "extensions.compatObjectFormat requires an open cross-hash MappingTable",
		}
	}

	return edited, proposedFmt, nil
}

func createMigrationStagingDir(gitDir string, perm fsio.SharedPerm) (string, error) {
	var rnd [6]byte
	for range 256 {
		if _, err := rand.Read(rnd[:]); err != nil {
			return "", &StorageFailureError{Path: gitDir, Op: "rand", Cause: err}
		}
		var suffix [6]byte
		for i, b := range rnd {
			suffix[i] = migrationRandomAlphabet[int(b)%len(migrationRandomAlphabet)]
		}
		candidate := filepath.Join(gitDir, "ref_migration."+string(suffix[:]))
		err := os.Mkdir(candidate, 0o700)
		if err == nil {
			if !perm.IsUmask() {
				if chErr := fsio.ChmodCreatedDir(candidate, perm); chErr != nil {
					_ = os.RemoveAll(candidate)
					return "", &StorageFailureError{Path: candidate, Op: "chmod", Cause: chErr}
				}
			}
			return candidate, nil
		}
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return "", &StorageFailureError{Path: candidate, Op: "mkdir", Cause: err}
	}
	return "", &StorageFailureError{
		Path:  gitDir,
		Op:    "mkdir",
		Cause: errors.New("exhausted ref_migration.XXXXXX staging name attempts"),
	}
}

func initStagedMigrationDirs(stagingDir string, target RefBackend, perm fsio.SharedPerm) error {
	switch target {
	case RefBackendFiles:
		for _, sub := range []string{
			filepath.Join(stagingDir, "refs", "heads"),
			filepath.Join(stagingDir, "refs", "tags"),
		} {
			if err := fsio.EnsureDir(sub, perm); err != nil {
				return &StorageFailureError{Path: sub, Op: "mkdir", Cause: err}
			}
		}
		return nil

	case RefBackendReftable:
		rtDir := filepath.Join(stagingDir, "reftable")
		if err := fsio.EnsureDir(rtDir, perm); err != nil {
			return &StorageFailureError{Path: rtDir, Op: "mkdir", Cause: err}
		}
		return nil
	default:
		return os.ErrInvalid
	}
}

func removeTreeNoFollow(target string) error {
	if err := fsio.RemoveTreeNoFollow(context.Background(), target, nil); err != nil {
		return &StorageFailureError{Path: target, Op: "remove", Cause: err}
	}
	return nil
}

func removeOldRefStoreOnDisk(
	oldBackend RefBackend,
	storageRoot, gitDir string,
	hasPayload bool,
	migratedRefNames []string,
	memberFilter func(relPath string, isDir bool) bool,
) error {
	switch oldBackend {
	case RefBackendFiles:
		for _, rel := range []string{"packed-refs", "packed-refs.new", "refs", "logs"} {
			if err := removeTreeNoFollow(filepath.Join(storageRoot, rel)); err != nil {
				return err
			}
		}
		for _, rawName := range migratedRefNames {
			if !files.IsSafeRelativeRefPath(rawName) || IsMetadataPath(rawName) || strings.HasPrefix(rawName, "ref_migration.") {
				continue
			}
			full := filepath.Join(storageRoot, filepath.FromSlash(rawName))
			fi, id, lErr := fsio.LstatWithIdentity(full)
			if lErr != nil {
				if errors.Is(lErr, os.ErrNotExist) {
					continue
				}
				return &StorageFailureError{Path: full, Op: "lstat", Cause: lErr}
			}
			if fi.IsDir() {
				continue
			}
			if rmErr := fsio.UnlinkOwnedOpenFile(full, nil, id); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return &StorageFailureError{Path: full, Op: "remove", Cause: rmErr}
			}
			fsio.PruneEmptyParentsUpTo(filepath.Dir(full), storageRoot)
		}
		entries, err := os.ReadDir(storageRoot)
		if err != nil {
			return &StorageFailureError{Path: storageRoot, Op: "readdir", Cause: err}
		}
		for _, ent := range entries {
			name := ent.Name()
			if IsMetadataPath(name) || strings.HasPrefix(name, "ref_migration.") || strings.HasPrefix(name, ".") {
				continue
			}
			if memberFilter != nil {
				if !memberFilter(name, false) {
					continue
				}
			} else if !IsRootRefSyntax(name) {
				continue
			}
			full := filepath.Join(storageRoot, name)
			fi, id, lErr := fsio.LstatWithIdentity(full)
			if lErr != nil {
				if errors.Is(lErr, os.ErrNotExist) {
					continue
				}
				return &StorageFailureError{Path: full, Op: "lstat", Cause: lErr}
			}
			if fi.IsDir() {
				continue
			}
			if rmErr := fsio.UnlinkOwnedOpenFile(full, nil, id); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return &StorageFailureError{Path: full, Op: "remove", Cause: rmErr}
			}
		}
		return nil

	case RefBackendReftable:
		if err := removeTreeNoFollow(filepath.Join(storageRoot, "reftable")); err != nil {
			return err
		}
		if !hasPayload {
			for _, stub := range []string{
				filepath.Join(gitDir, "HEAD"),
				filepath.Join(gitDir, "refs", "heads"),
			} {
				_, id, lErr := fsio.LstatWithIdentity(stub)
				if lErr != nil {
					if errors.Is(lErr, os.ErrNotExist) {
						continue
					}
					return &StorageFailureError{Path: stub, Op: "lstat", Cause: lErr}
				}
				if rmErr := fsio.UnlinkOwnedOpenFile(stub, nil, id); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					return &StorageFailureError{Path: stub, Op: "remove", Cause: rmErr}
				}
			}
			_ = fsio.RemoveEmptyDir(filepath.Join(gitDir, "refs"))
		}
		return nil

	default:
		return os.ErrInvalid
	}
}

func moveStagedRefEntries(stagingDir, storageRoot string, perm fsio.SharedPerm) ([]string, error) {
	entries, err := os.ReadDir(stagingDir)
	if err != nil {
		return nil, &StorageFailureError{Path: stagingDir, Op: "readdir", Cause: err}
	}
	moved := make([]string, 0, len(entries))
	for _, ent := range entries {
		name := ent.Name()
		src := filepath.Join(stagingDir, name)
		dst := filepath.Join(storageRoot, name)
		if err := moveSingleStagedEntry(src, dst, perm); err != nil {
			return moved, err
		}
		moved = append(moved, name)
	}
	return moved, nil
}

func moveSingleStagedEntry(src, dst string, perm fsio.SharedPerm) error {
	srcInfo, err := os.Lstat(src)
	if err != nil {
		return &StorageFailureError{Path: src, Op: "lstat", Cause: err}
	}
	if srcInfo.IsDir() {
		if dstInfo, dErr := os.Lstat(dst); dErr == nil && dstInfo.IsDir() {
			entries, rErr := os.ReadDir(src)
			if rErr != nil {
				return &StorageFailureError{Path: src, Op: "readdir", Cause: rErr}
			}
			for _, ent := range entries {
				if mErr := moveSingleStagedEntry(filepath.Join(src, ent.Name()), filepath.Join(dst, ent.Name()), perm); mErr != nil {
					return mErr
				}
			}
			if rmErr := fsio.RemoveEmptyDir(src); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return &StorageFailureError{Path: src, Op: "rmdir", Cause: rmErr}
			}
			return nil
		}
	}
	var rnErr error
	if srcInfo.Mode()&os.ModeSymlink == 0 && srcInfo.IsDir() {
		rnErr = fsio.RenameDirReplaceEmpty(src, dst)
	} else {
		rnErr = fsio.RenameReplace(src, dst)
	}
	if rnErr != nil {
		if !fsio.IsCrossDevice(rnErr) {
			return &StorageFailureError{Path: dst, Op: "rename", Cause: rnErr}
		}
		if cpErr := copyAndRemoveCrossDevice(src, dst, perm); cpErr != nil {
			return cpErr
		}
	}
	return nil
}

func copyAndRemoveCrossDevice(src, dst string, perm fsio.SharedPerm) error {
	fi, srcID, err := fsio.LstatWithIdentity(src)
	if err != nil {
		return &StorageFailureError{Path: src, Op: "lstat", Cause: err}
	}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		target, rErr := os.Readlink(src)
		if rErr != nil {
			return &StorageFailureError{Path: src, Op: "readlink", Cause: rErr}
		}
		if sErr := os.Symlink(target, dst); sErr != nil {
			return &StorageFailureError{Path: dst, Op: "symlink", Cause: sErr}
		}
		if rmErr := fsio.UnlinkOwnedOpenFile(src, nil, srcID); rmErr != nil {
			return &StorageFailureError{Path: src, Op: "remove", Cause: rmErr}
		}
		return nil

	case fi.IsDir():
		if mkErr := fsio.EnsureDir(dst, perm); mkErr != nil {
			return &StorageFailureError{Path: dst, Op: "mkdir", Cause: mkErr}
		}
		entries, rErr := os.ReadDir(src)
		if rErr != nil {
			return &StorageFailureError{Path: src, Op: "readdir", Cause: rErr}
		}
		for _, ent := range entries {
			if cErr := copyAndRemoveCrossDevice(filepath.Join(src, ent.Name()), filepath.Join(dst, ent.Name()), perm); cErr != nil {
				return cErr
			}
		}
		if rmErr := fsio.RemoveEmptyDir(src); rmErr != nil {
			return &StorageFailureError{Path: src, Op: "rmdir", Cause: rmErr}
		}
		return nil

	default:
		_, data, rErr := fsio.ReadRegularNoFollow(src)
		if rErr != nil {
			return &StorageFailureError{Path: src, Op: "read", Cause: rErr}
		}
		if wErr := writeNewStagedFileDurable(dst, data, fi.Mode().Perm(), perm, true); wErr != nil {
			return wErr
		}
		if rmErr := fsio.UnlinkOwnedOpenFile(src, nil, srcID); rmErr != nil {
			return &StorageFailureError{Path: src, Op: "remove", Cause: rmErr}
		}
		return nil
	}
}

func mapMigrateConfigLockErr(configPath, op string, completed []string, err error) error {
	return mapGitdirMetadataLockErr(metadataLockErrSpec{
		targetPath: configPath,
		op:         op,
		completed:  completed,
		uncertain:  []string{"update-config"},
		onLockHeld: func(lockPath string, _, rawErr error) error {
			return &reference.LockHeldError{
				Resource: "config",
				Path:     lockPath,
				Cause:    rawErr,
			}
		},
	}, err)
}

func isUnconfiguredFilesOptions(o reffiles.Options) bool {
	return o.Validator == nil &&
		o.Perm.IsUmask() &&
		o.CompanionPID == 0 &&
		o.LooseLockTimeout == 0 &&
		o.PackedLockTimeout == 0 &&
		o.CoordinationLockTimeout == 0 &&
		o.CaseSensitivity == 0 &&
		!o.EnablePackedRefs &&
		o.IgnorePath == nil &&
		o.MemberFilter == nil &&
		o.VerifyRefName == nil &&
		o.RetainEmptyDir == nil &&
		o.SymlinkTargetMatcher == nil &&
		o.ExcludeNames == nil &&
		o.ExcludePackedNames == nil &&
		o.TrackedSymref.IsZero() &&
		o.RetargetSymref.IsZero() &&
		!o.CoordinationOwner.IsSet() &&
		o.Now == nil &&
		o.TransferGracePeriod == 0
}

func isUnconfiguredReftableOptions(o refreftable.Options) bool {
	return o.Writer == (reftable.WriterOptions{}) &&
		o.CompactionFactor == 0 &&
		o.CompactionPolicy == nil &&
		o.LockTimeout == 0 &&
		o.CoordinationLockTimeout == 0 &&
		o.Perm.IsUmask() &&
		o.CompanionPID == 0 &&
		o.Validator == nil &&
		o.ExcludeNames == nil &&
		o.TrackedSymref.IsZero() &&
		o.RetargetSymref.IsZero() &&
		!o.CoordinationOwner.IsSet()
}
