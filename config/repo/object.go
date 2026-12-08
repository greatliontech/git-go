package repo

import (
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/pack/island"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/gitdate"
)

// Default pack memory limits on 64-bit platforms and object-walk tree depth.
const (
	DefaultPackedGitWindowSize uint64 = 1 << 30  // 1 GiB
	DefaultPackedGitLimit      uint64 = 32 << 40 // 32 TiB
	DefaultDeltaBaseCacheLimit uint64 = 96 << 20 // 96 MiB
	DefaultMaxTreeDepth        int    = 2048
)

// TranslateSharedRepository translates `core.sharedRepository` from view into a
// typed [fsio.SharedPerm] and its provenance [config.Origin] (nil when unset).
func TranslateSharedRepository(view *config.View) (fsio.SharedPerm, *config.Origin, error) {
	if view == nil {
		return fsio.SharedPerm{Kind: fsio.SharedPermUmask}, nil, nil
	}
	key := config.MustNewKey("core", "", "sharedRepository")
	entry, ok, _, err := config.LookupEffective(*view, key, config.SelectAllValues())
	if err != nil || !ok {
		return fsio.SharedPerm{Kind: fsio.SharedPermUmask}, nil, err
	}
	origin := entry.Origin
	if entry.Valueless {
		return fsio.SharedPerm{Kind: fsio.SharedPermGroup}, &origin, nil
	}
	switch entry.Value {
	case "umask":
		return fsio.SharedPerm{Kind: fsio.SharedPermUmask}, &origin, nil
	case "group":
		return fsio.SharedPerm{Kind: fsio.SharedPermGroup}, &origin, nil
	case "all", "world", "everybody":
		return fsio.SharedPerm{Kind: fsio.SharedPermEverybody}, &origin, nil
	}
	if entry.Value != "" {
		if octVal, octErr := strconv.ParseInt(entry.Value, 8, 32); octErr == nil {
			switch octVal {
			case 0:
				return fsio.SharedPerm{Kind: fsio.SharedPermUmask}, &origin, nil
			case 1:
				return fsio.SharedPerm{Kind: fsio.SharedPermGroup}, &origin, nil
			case 2:
				return fsio.SharedPerm{Kind: fsio.SharedPermEverybody}, &origin, nil
			}
			if octVal < 0 || octVal > 0o777 || (octVal&0o600) != 0o600 {
				return fsio.SharedPerm{}, &origin, &config.ConversionError{
					Key:    entry.Key,
					Type:   "sharedRepository",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("core.sharedRepository mode %q must include owner read and write permissions (0600)", entry.Value),
				}
			}
			return fsio.SharedPerm{
				Kind: fsio.SharedPermExact,
				Mode: fs.FileMode(octVal) & 0o666,
			}, &origin, nil
		}
	}
	b, bErr := entry.Bool()
	if bErr != nil {
		return fsio.SharedPerm{}, &origin, bErr
	}
	if b {
		return fsio.SharedPerm{Kind: fsio.SharedPermGroup}, &origin, nil
	}
	return fsio.SharedPerm{Kind: fsio.SharedPermUmask}, &origin, nil
}

// FsyncComponent is a bitmask of repository components selected by `core.fsync`.
type FsyncComponent uint32

const (
	// FsyncComponentNone selects no repository components for explicit fsync.
	FsyncComponentNone FsyncComponent = 0
	// FsyncComponentLooseObject selects loose object writes for fsync.
	FsyncComponentLooseObject FsyncComponent = 1 << 0
	// FsyncComponentPack selects packfile writes for fsync.
	FsyncComponentPack FsyncComponent = 1 << 1
	// FsyncComponentPackMetadata selects pack index, reverse index, bitmap, and multi-pack index writes for fsync.
	FsyncComponentPackMetadata FsyncComponent = 1 << 2
	// FsyncComponentCommitGraph selects commit-graph writes for fsync.
	FsyncComponentCommitGraph FsyncComponent = 1 << 3
	// FsyncComponentIndex selects staging index writes for fsync.
	FsyncComponentIndex FsyncComponent = 1 << 4
	// FsyncComponentReference selects reference and reflog writes for fsync.
	FsyncComponentReference FsyncComponent = 1 << 5

	// FsyncComponentsObjects combines loose object and packfile fsync components.
	FsyncComponentsObjects = FsyncComponentLooseObject | FsyncComponentPack
	// FsyncComponentsDerivedMetadata combines pack metadata and commit-graph fsync components.
	FsyncComponentsDerivedMetadata = FsyncComponentPackMetadata | FsyncComponentCommitGraph
	// FsyncComponentsPlatformDefault is the default fsync component mask (packs and derived metadata).
	FsyncComponentsPlatformDefault = FsyncComponentPack | FsyncComponentsDerivedMetadata
	// FsyncComponentsCommitted combines object and reference fsync components.
	FsyncComponentsCommitted = FsyncComponentsObjects | FsyncComponentReference
	// FsyncComponentsAdded combines committed data and staging index fsync components.
	FsyncComponentsAdded = FsyncComponentsCommitted | FsyncComponentIndex
	// FsyncComponentsAll enables explicit fsync across all repository components.
	FsyncComponentsAll = FsyncComponentsAdded | FsyncComponentsDerivedMetadata
)

// FsyncMethod identifies the synchronization method selected by `core.fsyncMethod`.
type FsyncMethod string

const (
	// FsyncMethodFsync flushes each selected component via full file and directory fsync.
	FsyncMethodFsync FsyncMethod = "fsync"
	// FsyncMethodWriteoutOnly requests kernel writeout without waiting for hardware cache flush where supported.
	FsyncMethodWriteoutOnly FsyncMethod = "writeout-only"
	// FsyncMethodBatch batches loose-object writeout before a single directory synchronization barrier.
	FsyncMethodBatch FsyncMethod = "batch"
)

// DurabilitySettings holds the resolved settings translated from `core.fsync`,
// `core.fsyncMethod`, and `core.fsyncObjectFiles`.
type DurabilitySettings struct {
	Components FsyncComponent
	Method     FsyncMethod
}

// Has reports whether c is enabled in d.Components.
func (d DurabilitySettings) Has(c FsyncComponent) bool {
	return (d.Components & c) == c
}

// TranslateDurability translates `core.fsync`, `core.fsyncMethod`, and
// `core.fsyncObjectFiles` from view into [DurabilitySettings].
func TranslateDurability(view *config.View) (DurabilitySettings, error) {
	out := DurabilitySettings{
		Components: FsyncComponentsPlatformDefault,
		Method:     FsyncMethodFsync,
	}
	if view == nil {
		return out, nil
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "fsync"), config.SelectAllValues()); err != nil {
		return DurabilitySettings{}, err
	} else if ok {
		s, sErr := entry.StringValue()
		if sErr != nil {
			return DurabilitySettings{}, sErr
		}
		out.Components = parseFsyncComponents(s)
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "fsyncMethod"), config.SelectAllValues()); err != nil {
		return DurabilitySettings{}, err
	} else if ok {
		s, sErr := entry.StringValue()
		if sErr != nil {
			return DurabilitySettings{}, sErr
		}
		switch s {
		case string(FsyncMethodFsync):
			out.Method = FsyncMethodFsync
		case string(FsyncMethodWriteoutOnly):
			out.Method = FsyncMethodWriteoutOnly
		case string(FsyncMethodBatch):
			out.Method = FsyncMethodBatch
		}
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "fsyncObjectFiles"), config.SelectAllValues()); err != nil {
		return DurabilitySettings{}, err
	} else if ok {
		b, bErr := entry.Bool()
		if bErr != nil {
			return DurabilitySettings{}, bErr
		}
		if b {
			out.Components |= FsyncComponentLooseObject
		} else {
			out.Components &^= FsyncComponentLooseObject
		}
	}
	return out, nil
}

func parseFsyncComponents(raw string) FsyncComponent {
	current := FsyncComponentsPlatformDefault
	var positive, negative FsyncComponent

	for _, part := range strings.Split(raw, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			continue
		}
		if tok == "none" {
			current = FsyncComponentNone
			positive = 0
			negative = 0
			continue
		}
		neg := false
		if strings.HasPrefix(tok, "-") {
			neg = true
			tok = strings.TrimPrefix(tok, "-")
			if tok == "" {
				continue
			}
		}
		bits, ok := lookupFsyncComponentBits(tok)
		if !ok {
			continue
		}
		if neg {
			negative |= bits
			positive &^= bits
		} else {
			positive |= bits
			negative &^= bits
		}
	}
	return (current &^ negative) | positive
}

func lookupFsyncComponentBits(name string) (FsyncComponent, bool) {
	switch name {
	case "loose-object":
		return FsyncComponentLooseObject, true
	case "pack":
		return FsyncComponentPack, true
	case "pack-metadata":
		return FsyncComponentPackMetadata, true
	case "commit-graph":
		return FsyncComponentCommitGraph, true
	case "index":
		return FsyncComponentIndex, true
	case "objects":
		return FsyncComponentsObjects, true
	case "reference":
		return FsyncComponentReference, true
	case "derived-metadata":
		return FsyncComponentsDerivedMetadata, true
	case "committed":
		return FsyncComponentsCommitted, true
	case "added":
		return FsyncComponentsAdded, true
	case "all":
		return FsyncComponentsAll, true
	default:
		return 0, false
	}
}

// ObjectCreationMode identifies the loose-object creation mode configured by `core.createObject`.
type ObjectCreationMode string

const (
	// ObjectCreateLink publishes loose objects via hard-link and unlink without overwriting existing files.
	ObjectCreateLink ObjectCreationMode = "link"
	// ObjectCreateRename publishes loose objects via atomic rename into place.
	ObjectCreateRename ObjectCreationMode = "rename"
)

// TranslateObjectCreationMode translates `core.createObject` (`link` or
// `rename`) from view.
func TranslateObjectCreationMode(view *config.View) (ObjectCreationMode, *config.Origin, error) {
	if view == nil {
		return ObjectCreateLink, nil, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "createObject"), config.SelectAllValues())
	if err != nil || !ok {
		return ObjectCreateLink, nil, err
	}
	origin := entry.Origin
	s, sErr := entry.StringValue()
	if sErr != nil {
		return "", &origin, sErr
	}
	switch s {
	case string(ObjectCreateLink):
		return ObjectCreateLink, &origin, nil
	case string(ObjectCreateRename):
		return ObjectCreateRename, &origin, nil
	default:
		return "", &origin, &config.ConversionError{
			Key:    entry.Key,
			Type:   "createObject",
			Value:  entry.Value,
			Origin: entry.Origin,
			Detail: fmt.Sprintf("invalid mode for object creation: %q (want 'link' or 'rename')", s),
		}
	}
}

// PackMemoryLimits holds the resolved pack memory limits translated from
// `core.packedGitWindowSize`, `core.packedGitLimit`, and `core.deltaBaseCacheLimit`.
type PackMemoryLimits struct {
	PackedGitWindowSize uint64
	PackedGitLimit      uint64
	DeltaBaseCacheLimit uint64
}

// TranslatePackMemoryLimits translates `core.packedGitWindowSize` (default 1
// GiB), `core.packedGitLimit` (default 32 TiB), and `core.deltaBaseCacheLimit`
// (default 96 MiB) from view.
func TranslatePackMemoryLimits(view *config.View) (PackMemoryLimits, error) {
	limits := PackMemoryLimits{
		PackedGitWindowSize: DefaultPackedGitWindowSize,
		PackedGitLimit:      DefaultPackedGitLimit,
		DeltaBaseCacheLimit: DefaultDeltaBaseCacheLimit,
	}
	if view == nil {
		return limits, nil
	}
	if v, ok, err := lookupNonNegativeSize(view, "core", "packedGitWindowSize"); err != nil {
		return PackMemoryLimits{}, err
	} else if ok {
		limits.PackedGitWindowSize = v
	}
	if v, ok, err := lookupNonNegativeSize(view, "core", "packedGitLimit"); err != nil {
		return PackMemoryLimits{}, err
	} else if ok {
		limits.PackedGitLimit = v
	}
	if v, ok, err := lookupNonNegativeSize(view, "core", "deltaBaseCacheLimit"); err != nil {
		return PackMemoryLimits{}, err
	} else if ok {
		limits.DeltaBaseCacheLimit = v
	}
	return limits, nil
}

func lookupNonNegativeSize(view *config.View, section, name string) (uint64, bool, error) {
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey(section, "", name), config.SelectAllValues())
	if err != nil || !ok {
		return 0, false, err
	}
	v, convErr := entry.Uint64()
	if convErr != nil {
		return 0, false, convErr
	}
	return v, true, nil
}

// PackIndexVersionChoice holds the resolved pack index version choice translated
// from `pack.indexVersion`.
type PackIndexVersionChoice struct {
	Version uint32
}

// TranslatePackIndexVersion translates `pack.indexVersion` from view. It
// refuses a version other than 1 or 2 with [*pack.InvalidOptionsError] and
// selects version 2.
func TranslatePackIndexVersion(view *config.View) (PackIndexVersionChoice, error) {
	if view == nil {
		return PackIndexVersionChoice{Version: 2}, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("pack", "", "indexVersion"), config.SelectAllValues())
	if err != nil || !ok {
		return PackIndexVersionChoice{Version: 2}, err
	}
	v, convErr := entry.Int32()
	if convErr != nil {
		return PackIndexVersionChoice{}, &pack.InvalidOptionsError{
			Field:  "pack.indexVersion",
			Value:  entry.Value,
			Reason: convErr.Error(),
			Cause:  convErr,
		}
	}
	if v != 1 && v != 2 {
		return PackIndexVersionChoice{}, &pack.InvalidOptionsError{
			Field:  "pack.indexVersion",
			Value:  strconv.FormatInt(int64(v), 10),
			Reason: fmt.Sprintf("pack.indexVersion must be 1 or 2 (got %d)", v),
		}
	}
	return PackIndexVersionChoice{Version: 2}, nil
}

// ParseFsckSeverity parses a Git `fsck.<msg-id>` configuration severity string
// (`"error"`, `"warn"`, or `"ignore"`).
func ParseFsckSeverity(raw string) (check.Severity, bool) {
	switch raw {
	case "error":
		return check.SeverityError, true
	case "warn":
		return check.SeverityWarning, true
	case "ignore":
		return check.SeverityIgnore, true
	default:
		return "", false
	}
}

// TranslateReadReverseIndex translates `pack.readReverseIndex` (default true)
// from view.
func TranslateReadReverseIndex(view *config.View) (bool, *config.Origin, error) {
	if view == nil {
		return true, nil, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("pack", "", "readReverseIndex"), config.SelectAllValues())
	if err != nil || !ok {
		return true, nil, err
	}
	origin := entry.Origin
	b, bErr := entry.Bool()
	if bErr != nil {
		return false, &origin, bErr
	}
	return b, &origin, nil
}

// ValidateCompatObjectFormat validates an `extensions.compatObjectFormat`
// declaration against repositoryFormatVersion and nativeFormat. When entry is
// nil, compatibility format translation is disabled (`(FormatUnset, false,
// nil)`). Any violation fails with [*repository.UnsupportedFormatError]
// carrying Declaration `"extensions.compatObjectFormat"`.
func ValidateCompatObjectFormat(
	repositoryFormatVersion int,
	nativeFormat object.Format,
	entry *config.Entry,
) (object.Format, bool, error) {
	if entry == nil {
		return object.FormatUnset, false, nil
	}
	const decl = "extensions.compatObjectFormat"
	loc := entry.Origin.Name
	line := entry.Origin.Line
	rawValue := entry.Value
	if repositoryFormatVersion != 1 {
		return object.FormatUnset, false, &repository.UnsupportedFormatError{
			Location:    loc,
			Line:        line,
			Declaration: decl,
			Value:       rawValue,
			Version:     repositoryFormatVersion,
			HasVersion:  true,
			Reason:      fmt.Sprintf("extensions.compatObjectFormat requires repositoryformatversion 1 (got %d)", repositoryFormatVersion),
		}
	}
	if !nativeFormat.Valid() {
		return object.FormatUnset, false, &repository.UnsupportedFormatError{
			Location:    loc,
			Line:        line,
			Declaration: decl,
			Value:       rawValue,
			Version:     repositoryFormatVersion,
			HasVersion:  true,
			Reason:      fmt.Sprintf("invalid native storage format %q", nativeFormat),
		}
	}
	if entry.Valueless || strings.TrimSpace(rawValue) == "" {
		return object.FormatUnset, false, &repository.UnsupportedFormatError{
			Location:    loc,
			Line:        line,
			Declaration: decl,
			Value:       rawValue,
			Version:     repositoryFormatVersion,
			HasVersion:  true,
			Reason:      "extensions.compatObjectFormat requires a non-empty hash format name",
		}
	}
	compat, err := object.ParseFormat(rawValue)
	if err != nil || !compat.Valid() {
		return object.FormatUnset, false, &repository.UnsupportedFormatError{
			Location:    loc,
			Line:        line,
			Declaration: decl,
			Value:       rawValue,
			Version:     repositoryFormatVersion,
			HasVersion:  true,
			Reason:      fmt.Sprintf("unknown compatibility object format %q", rawValue),
		}
	}
	if pErr := repository.ValidateObjectFormatPair(nativeFormat, compat); pErr != nil {
		return object.FormatUnset, false, &repository.UnsupportedFormatError{
			Location:    loc,
			Line:        line,
			Declaration: decl,
			Value:       rawValue,
			Version:     repositoryFormatVersion,
			HasVersion:  true,
			Reason:      fmt.Sprintf("compatibility object format %q must be distinct from native storage format %q", compat, nativeFormat),
		}
	}
	return compat, true, nil
}

// GCExpirySettings holds the resolved maintenance expiry cutoffs translated from
// `gc.pruneExpire`, `gc.worktreePruneExpire`, and `gc.logExpiry`.
type GCExpirySettings struct {
	PruneExpire         gitdate.ExpiryCutoff
	WorktreePruneExpire gitdate.ExpiryCutoff
	// WorktreePruneTime maps ExpiryNever to epoch zero (1970-01-01T00:00:00Z) so
	// non-age eligibility checks remain active.
	WorktreePruneTime time.Time
	LogExpiry         gitdate.ExpiryCutoff
}

// TranslateGCExpiry translates `gc.pruneExpire` (default `"2.weeks.ago"`),
// `gc.worktreePruneExpire` (default `"3.months.ago"`), and `gc.logExpiry`
// (default `"1.day.ago"`) from view using [ResolveExpirySetting].
func TranslateGCExpiry(view *config.View, now time.Time) (GCExpirySettings, error) {
	pruneCutoff, err := ResolveExpirySetting(view, "gc", "", "pruneExpire", "2.weeks.ago", now)
	if err != nil {
		return GCExpirySettings{}, err
	}
	wtCutoff, err := ResolveExpirySetting(view, "gc", "", "worktreePruneExpire", "3.months.ago", now)
	if err != nil {
		return GCExpirySettings{}, err
	}
	logCutoff, err := ResolveExpirySetting(view, "gc", "", "logExpiry", "1.day.ago", now)
	if err != nil {
		return GCExpirySettings{}, err
	}
	wtTime := wtCutoff.WorktreePruneTime()
	return GCExpirySettings{
		PruneExpire:         pruneCutoff,
		WorktreePruneExpire: wtCutoff,
		WorktreePruneTime:   wtTime,
		LogExpiry:           logCutoff,
	}, nil
}

// PackIslandConfig holds the translated delta-island rules and optional core
// island name from `pack.island` and `pack.islandCore`.
//
// HasCoreIsland reports whether `pack.islandCore` was present in the view
// (supporting the empty island name `""` when HasCoreIsland is true).
type PackIslandConfig struct {
	Rules         []island.Rule
	CoreIsland    string
	HasCoreIsland bool
}

// TranslatePackIslands translates multi-valued `pack.island` and
// last-value-wins `pack.islandCore` from view into a [PackIslandConfig],
// left-anchoring each `pack.island` pattern with `"^"` when not already
// anchored (`""` becomes `"^"`).
func TranslatePackIslands(view *config.View) (PackIslandConfig, error) {
	if view == nil {
		return PackIslandConfig{}, nil
	}

	islandKey := config.MustNewKey("pack", "", "island")
	islandEntries, _, err := config.LookupAllEffective(*view, islandKey, config.SelectAllValues())
	if err != nil {
		return PackIslandConfig{}, err
	}
	var rules []island.Rule
	if len(islandEntries) > 0 {
		rules = make([]island.Rule, 0, len(islandEntries))
		for _, entry := range islandEntries {
			val, err := entry.StringValue()
			if err != nil {
				return PackIslandConfig{}, err
			}
			if !strings.HasPrefix(val, "^") {
				val = "^" + val
			}
			rules = append(rules, island.Rule{Pattern: val, Origin: "pack.island"})
		}
	}

	coreKey := config.MustNewKey("pack", "", "islandCore")
	coreEntries, _, err := config.LookupAllEffective(*view, coreKey, config.SelectAllValues())
	if err != nil {
		return PackIslandConfig{}, err
	}
	var coreIsland string
	var hasCoreIsland bool
	for _, entry := range coreEntries {
		val, err := entry.StringValue()
		if err != nil {
			return PackIslandConfig{}, err
		}
		coreIsland = val
		hasCoreIsland = true
	}

	return PackIslandConfig{
		Rules:         rules,
		CoreIsland:    coreIsland,
		HasCoreIsland: hasCoreIsland,
	}, nil
}

// TranslateAbbrevConfig translates `core.abbrev` into an [object.IDAbbreviator]
// and effective length.
func TranslateAbbrevConfig(
	view *config.View,
	resolver object.PrefixResolver,
	approxObjectCount uint64,
	format object.Format,
) (object.IDAbbreviator, int, *config.Origin, error) {
	if !format.Valid() {
		format = object.SHA1
	}
	hexLen := format.HexSize()

	// Default when core.abbrev is omitted: auto minimum length.
	abbreviator := object.UniqueIDAbbreviator(resolver, -1, approxObjectCount, format)
	effectiveLen := -1
	var origin *config.Origin

	if view != nil {
		entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "abbrev"), config.SelectAllValues())
		if err != nil {
			return nil, 0, nil, err
		}
		if ok {
			orig := entry.Origin
			origin = &orig
			if entry.Valueless {
				return nil, 0, origin, &config.ConversionError{
					Key:       entry.Key,
					Type:      "core.abbrev",
					Valueless: true,
					Origin:    entry.Origin,
					Detail:    "core.abbrev missing value",
				}
			}
			if strings.EqualFold(entry.Value, "auto") {
				abbreviator = object.UniqueIDAbbreviator(resolver, -1, approxObjectCount, format)
				effectiveLen = -1
			} else if b, bOK := config.ParseBool(entry.Value, false); bOK && !b {
				abbreviator = object.FullIDAbbreviator(format)
				effectiveLen = hexLen
			} else {
				v, convErr := entry.Int64()
				if convErr != nil {
					return nil, 0, origin, convErr
				}
				if v < int64(object.MinAbbrevLen) || v > int64(hexLen) {
					return nil, 0, origin, &config.ConversionError{
						Key:    entry.Key,
						Type:   "core.abbrev",
						Value:  entry.Value,
						Origin: entry.Origin,
						Detail: fmt.Sprintf("core.abbrev %d out of range [%d, %d]", v, object.MinAbbrevLen, hexLen),
					}
				}
				effectiveLen = int(v)
				abbreviator = object.UniqueIDAbbreviator(resolver, effectiveLen, approxObjectCount, format)
			}
		}
	}

	return abbreviator, effectiveLen, origin, nil
}

// TranslateMultiPackIndex translates `core.multiPackIndex` (default true) from
// view along with its provenance [config.Origin] (nil when unset).
func TranslateMultiPackIndex(view *config.View) (bool, *config.Origin, error) {
	if view == nil {
		return true, nil, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "multiPackIndex"), config.SelectAllValues())
	if err != nil || !ok {
		return true, nil, err
	}
	origin := entry.Origin
	b, bErr := entry.Bool()
	if bErr != nil {
		return false, &origin, bErr
	}
	return b, &origin, nil
}

// ObjectWalkConfig holds the resolved object-walk settings translated from
// `core.maxTreeDepth` and `pack.useSparse`.
//
// Zero-value fields hold literal Go zero values; call [DefaultObjectWalkConfig]
// or [TranslateObjectWalkConfig] for standard configuration defaults.
type ObjectWalkConfig struct {
	MaxTreeDepth int
	UseSparse    bool
}

// DefaultObjectWalkConfig returns [ObjectWalkConfig] initialized with standard
// defaults (`MaxTreeDepth: 2048`, `UseSparse: true`).
func DefaultObjectWalkConfig() ObjectWalkConfig {
	return ObjectWalkConfig{
		MaxTreeDepth: DefaultMaxTreeDepth,
		UseSparse:    true,
	}
}

// ApplyTo returns opts with c's tree-depth limit applied when
// `!opts.MaxTreeDepth.IsSet()` and sparse exclusion marking selected when
// `c.UseSparse && opts.Exclusion == revision.ExclusionPlain`.
func (c ObjectWalkConfig) ApplyTo(opts revision.ObjectWalkOptions) revision.ObjectWalkOptions {
	if !opts.MaxTreeDepth.IsSet() {
		opts.MaxTreeDepth = opt.Of(c.MaxTreeDepth)
	}
	if c.UseSparse && opts.Exclusion == revision.ExclusionPlain {
		opts.Exclusion = revision.ExclusionSparse
	}
	return opts
}

// TranslateObjectWalkConfig translates `core.maxTreeDepth` (default 2048,
// refusing negative values) and `pack.useSparse` (default true) from view into
// [ObjectWalkConfig].
func TranslateObjectWalkConfig(view *config.View) (ObjectWalkConfig, error) {
	out := DefaultObjectWalkConfig()
	if view == nil {
		return out, nil
	}

	depthKey := config.MustNewKey("core", "", "maxTreeDepth")
	if entry, ok, _, err := config.LookupEffective(*view, depthKey, config.SelectAllValues()); err != nil {
		return ObjectWalkConfig{}, err
	} else if ok {
		v, convErr := entry.Int32()
		if convErr != nil {
			return ObjectWalkConfig{}, convErr
		}
		if v < 0 {
			return ObjectWalkConfig{}, &config.ConversionError{
				Key:    entry.Key,
				Type:   "core.maxTreeDepth",
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("core.maxTreeDepth %d must be non-negative", v),
				Err: &revision.InvalidWalkOptionsError{
					Option: "MaxTreeDepth",
					Reason: "must be non-negative",
				},
			}
		}
		out.MaxTreeDepth = int(v)
	}

	if useSparse, ok, err := lookupBoolKey(view, "pack", "useSparse"); err != nil {
		return ObjectWalkConfig{}, err
	} else if ok {
		out.UseSparse = useSparse
	}

	return out, nil
}

// TranslateUseReplaceRefs translates `core.useReplaceRefs` (default true) from
// view along with its provenance [config.Origin] (nil when unset).
func TranslateUseReplaceRefs(view *config.View) (bool, *config.Origin, error) {
	if view == nil {
		return true, nil, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "useReplaceRefs"), config.SelectAllValues())
	if err != nil || !ok {
		return true, nil, err
	}
	origin := entry.Origin
	b, bErr := entry.Bool()
	if bErr != nil {
		return false, &origin, bErr
	}
	return b, &origin, nil
}
