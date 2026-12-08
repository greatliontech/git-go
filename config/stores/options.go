// Package stores translates Git configuration keys and host-environment
// snapshots into typed options for repository store bricks, .git layout
// discovery, opening, and initialization, external reference-transaction and
// maintenance hooks, and repository configuration store adapters.
package stores

import (
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfgrepo "github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	objloose "github.com/greatliontech/git-go/stores/object/loose"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
	reffiles "github.com/greatliontech/git-go/stores/reference/files"
	refreftable "github.com/greatliontech/git-go/stores/reference/reftable"
)

// DefaultConfigLockTimeout is the default configuration lock wait bound
// (1000ms).
const DefaultConfigLockTimeout = 1000 * time.Millisecond

// TranslateConfigLockTimeout translates `core.configLockTimeout` (in
// milliseconds, default 1000, zero meaning one attempt, and negative values
// including -1 refused with [config.ErrInvalidConfig]) from view.
func TranslateConfigLockTimeout(view *config.View) (time.Duration, *config.Origin, error) {
	return cfgrepo.TranslateLockTimeoutMillis(view, "core", "configLockTimeout", DefaultConfigLockTimeout)
}

// TranslateLockfilePID translates `core.lockfilePid` (default false) from view.
func TranslateLockfilePID(view *config.View) (bool, *config.Origin, error) {
	if view == nil {
		return false, nil, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "lockfilePid"), config.SelectAllValues())
	if err != nil || !ok {
		return false, nil, err
	}
	origin := entry.Origin
	b, bErr := entry.Bool()
	if bErr != nil {
		return false, &origin, bErr
	}
	return b, &origin, nil
}

// TranslateConfigEditOptions translates `core.configLockTimeout`,
// `core.lockfilePid`, and `core.sharedRepository` from view into
// [cfgfile.EditOptions].
func TranslateConfigEditOptions(view *config.View, pid int) (cfgfile.EditOptions, error) {
	waitBound, _, err := TranslateConfigLockTimeout(view)
	if err != nil {
		return cfgfile.EditOptions{}, err
	}
	lockPID, _, err := TranslateLockfilePID(view)
	if err != nil {
		return cfgfile.EditOptions{}, err
	}
	perm, _, err := cfgrepo.TranslateSharedRepository(view)
	if err != nil {
		return cfgfile.EditOptions{}, err
	}
	return cfgfile.EditOptions{
		WaitBound:   waitBound,
		Perm:        perm,
		LockfilePID: lockPID,
		PID:         pid,
	}, nil
}

// ObjectStoreBundle groups the translated option structs for
// `stores/object/loose`, `stores/object/pack`, and `gitdir`.
type ObjectStoreBundle struct {
	Loose          objloose.Options
	Pack           objpack.Options
	GitDir         gitdir.ObjectOptions
	Durability     cfgrepo.DurabilitySettings
	CreationMode   cfgrepo.ObjectCreationMode
	Memory         cfgrepo.PackMemoryLimits
	IndexChoice    cfgrepo.PackIndexVersionChoice
	Islands        cfgrepo.PackIslandConfig
	CommitGraph    cfgrepo.CommitGraphConfig
	BitmapRead     cfgrepo.BitmapReadConfig
	MultiPackIndex bool
}

// TranslateObjectStoreOptions translates object-store configuration keys from
// view into an [ObjectStoreBundle], wiring pidLock explicitly without reading
// live host process identity or probing host PIDs.
func TranslateObjectStoreOptions(
	view *config.View,
	clock object.Clock,
	pidLock lockfile.PIDLockOptions,
) (ObjectStoreBundle, error) {
	perm, _, err := cfgrepo.TranslateSharedRepository(view)
	if err != nil {
		return ObjectStoreBundle{}, err
	}
	dur, err := cfgrepo.TranslateDurability(view)
	if err != nil {
		return ObjectStoreBundle{}, err
	}
	createMode, _, err := cfgrepo.TranslateObjectCreationMode(view)
	if err != nil {
		return ObjectStoreBundle{}, err
	}
	memLimits, err := cfgrepo.TranslatePackMemoryLimits(view)
	if err != nil {
		return ObjectStoreBundle{}, err
	}
	idxChoice, err := cfgrepo.TranslatePackIndexVersion(view)
	if err != nil {
		return ObjectStoreBundle{}, err
	}
	readRev, _, err := cfgrepo.TranslateReadReverseIndex(view)
	if err != nil {
		return ObjectStoreBundle{}, err
	}
	islands, err := cfgrepo.TranslatePackIslands(view)
	if err != nil {
		return ObjectStoreBundle{}, err
	}
	cgCfg, err := cfgrepo.TranslateCommitGraphConfig(view)
	if err != nil {
		return ObjectStoreBundle{}, err
	}
	bmRead, err := cfgrepo.TranslateBitmapReadConfig(view)
	if err != nil {
		return ObjectStoreBundle{}, err
	}
	useMIDX, _, err := cfgrepo.TranslateMultiPackIndex(view)
	if err != nil {
		return ObjectStoreBundle{}, err
	}
	lockPID, _, err := TranslateLockfilePID(view)
	if err != nil {
		return ObjectStoreBundle{}, err
	}
	companionPID := 0
	if lockPID && pidLock.PID > 0 {
		companionPID = pidLock.PID
		pidLock.CompanionPID = companionPID
	}
	if clock != nil && pidLock.PID > 0 && pidLock.Now == nil {
		pidLock.Now = clock.Now
	}

	return ObjectStoreBundle{
		Loose: objloose.Options{
			Clock:      clock,
			SharedPerm: perm,
		},
		Pack: objpack.Options{
			Clock:            clock,
			SharedPerm:       perm,
			ReadReverseIndex: readRev,
			IndexVersion:     int(idxChoice.Version),
		},
		GitDir: gitdir.ObjectOptions{
			Clock:                 clock,
			SharedPerm:            perm,
			PIDLock:               pidLock,
			CompanionPID:          companionPID,
			ReadReverseIndex:      readRev,
			ReadCommitGraph:       cgCfg.Enabled,
			ReadBitmaps:           bmRead.UseBitmaps,
			DisableMultiPackIndex: !useMIDX,
			CommitGraph: gitdir.CommitGraphOptions{
				Trust:                commitgraph.TrustNativeChecksum,
				Damage:               commitgraph.DamageFallback,
				BloomVersion:         cgCfg.ReadBloomVersion,
				DisableBloom:         cgCfg.DisableReadBloom,
				DisableCorrectedDate: cgCfg.DisableCorrectedDate(),
			},
			Bitmap: gitdir.BitmapOptions{
				Trust:             bitmap.TrustNativeChecksum,
				Damage:            bitmap.DamageFallback,
				BoundaryTraversal: bmRead.BoundaryTraversal,
			},
		},
		Durability:     dur,
		CreationMode:   createMode,
		Memory:         memLimits,
		IndexChoice:    idxChoice,
		Islands:        islands,
		CommitGraph:    cgCfg,
		BitmapRead:     bmRead,
		MultiPackIndex: useMIDX,
	}, nil
}

// TranslateReferenceStoreOptions translates reference-store configuration keys
// from view into typed [reffiles.Options] and [refreftable.Options], wiring pid
// as CompanionPID when `core.lockfilePid` is enabled and pid > 0.
func TranslateReferenceStoreOptions(
	view *config.View,
	clock host.Clock,
	pid int,
) (reffiles.Options, refreftable.Options, error) {
	perm, _, err := cfgrepo.TranslateSharedRepository(view)
	if err != nil {
		return reffiles.Options{}, refreftable.Options{}, err
	}
	lockPID, _, err := TranslateLockfilePID(view)
	if err != nil {
		return reffiles.Options{}, refreftable.Options{}, err
	}
	if _, _, err := cfgrepo.TranslatePreferSymlinkRefs(view); err != nil {
		return reffiles.Options{}, refreftable.Options{}, err
	}
	filesTimeouts, err := cfgrepo.TranslateFilesRefTimeouts(view)
	if err != nil {
		return reffiles.Options{}, refreftable.Options{}, err
	}
	reftableOpts, err := cfgrepo.TranslateReftableOptions(view)
	if err != nil {
		return reffiles.Options{}, refreftable.Options{}, err
	}
	companionPID := 0
	if lockPID && pid > 0 {
		companionPID = pid
	}

	filesOut := reffiles.DefaultOptions()
	filesOut.Perm = perm
	filesOut.CompanionPID = companionPID
	filesOut.LooseLockTimeout = filesTimeouts.LooseLockTimeout
	filesOut.PackedLockTimeout = filesTimeouts.PackedLockTimeout
	filesOut.MemberFilter = refpolicy.IsGitDirMember
	filesOut.SymlinkTargetMatcher = refpolicy.IsSymlinkRefTarget
	filesOut.VerifyRefName = func(raw string, packed bool) bool {
		if packed {
			return refpolicy.IsValidNativeRefSyntax(raw, false)
		}
		return refpolicy.IsRootName(raw) || refpolicy.IsValidNativeRefSyntax(raw, false)
	}
	filesOut.RetainEmptyDir = func(relPath string) bool {
		return relPath == "refs" || (strings.HasPrefix(relPath, "refs/") && !strings.Contains(relPath[len("refs/"):], "/"))
	}
	filesOut.Now = clock

	reftableOut := refreftable.DefaultOptions()
	reftableOut.Writer = reftableOpts.Writer
	reftableOut.CompactionFactor = reftableOpts.CompactionFactor
	reftableOut.LockTimeout = reftableOpts.LockTimeout
	reftableOut.Perm = perm
	reftableOut.CompanionPID = companionPID
	return filesOut, reftableOut, nil
}
