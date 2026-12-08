package repo

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object/pack/island"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/syntax/gitdate"
)

// Default maintenance and pack-writer configuration constants.
const (
	DefaultConfigGCAuto                = 6700
	DefaultConfigGCAutoPackLimit       = 50
	DefaultConfigLooseObjectsAuto      = 100
	DefaultConfigIncrementalRepackAuto = 10
	DefaultConfigGeometricRepackAuto   = 6700
	DefaultConfigGeometricSplitFactor  = 2
	DefaultConfigCommitGraphAuto       = 100
	DefaultConfigReflogExpireAuto      = 100
	DefaultConfigWorktreePruneAuto     = 1
	DefaultConfigRerereGCAuto          = 512
	DefaultConfigLooseBatchSize        = 50000
	DefaultConfigAggressiveWindow      = 250
	DefaultConfigAggressiveDepth       = 50
	DefaultConfigPackWindow            = 10
	DefaultConfigPackDepth             = 50
	DefaultConfigPackIndexVersion      = 2
	DefaultConfigDeltaCacheSize        = 256 << 20
	DefaultConfigDeltaCacheLimit       = 1000
	DefaultConfigMIDXSplitFactor       = 2
	DefaultConfigMIDXNewLayerThreshold = 8
)

// GCPackRefsChoice represents the resolved `gc.packRefs` setting (`true`,
// `false`, or `"notbare"`).
type GCPackRefsChoice uint8

const (
	// GCPackRefsFalse disables reference packing during garbage collection.
	GCPackRefsFalse GCPackRefsChoice = iota
	// GCPackRefsTrue enables reference packing during garbage collection.
	GCPackRefsTrue
	// GCPackRefsNotBare enables reference packing only in non-bare repositories.
	GCPackRefsNotBare
)

// PackReuseMode represents the accepted `pack.allowPackReuse` setting (`false`,
// `true`/`"single"`, or `"multi"`).
type PackReuseMode string

const (
	// PackReuseFalse disables verbatim pack slice reuse during pack generation.
	PackReuseFalse PackReuseMode = "false"
	// PackReuseSingle permits pack slice reuse from a single preferred pack.
	PackReuseSingle PackReuseMode = "single"
	// PackReuseMulti permits pack slice reuse across multiple packs indexed by a multi-pack index.
	PackReuseMulti PackReuseMode = "multi"
)

// HookCommand pairs a configured shell command (such as `gc.recentObjectsHook`)
// with its provenance [config.Origin].
type HookCommand struct {
	Command string
	Origin  config.Origin
}

// RegisteredRepo pairs a configured `maintenance.repo` value with its
// provenance [config.Origin].
type RegisteredRepo struct {
	Path   string
	Origin config.Origin
}

// MaintenanceConfig holds the resolved maintenance, GC, repack, pack-writer,
// MIDX-layer, commit-graph, bitmap, and expiry settings translated from a
// [config.View].
type MaintenanceConfig struct {
	// Thresholds & schedules
	GCAuto                int
	GCAutoPackLimit       int
	LooseObjectsAuto      int
	IncrementalRepackAuto int
	GeometricRepackAuto   int
	GeometricSplitFactor  int
	CommitGraphAuto       int
	ReflogExpireAuto      int
	WorktreePruneAuto     int
	RerereGCAuto          int
	LooseBatchSize        int

	MaintenanceAuto bool
	ReceiveAutoGC   bool
	Strategy        string
	HasStrategy     bool
	StrategyOrigin  *config.Origin
	TaskEnabled     map[string]bool
	TaskSchedule    map[string]string
	RegisteredRepos []RegisteredRepo

	// Expiries
	PruneExpire         gitdate.ExpiryCutoff
	PruneGrace          time.Duration
	PruneNeverExpire    bool
	WorktreePruneExpire gitdate.ExpiryCutoff
	ReflogExpiry        ReflogExpirySchedule
	RerereResolved      gitdate.ExpiryCutoff
	RerereUnresolved    gitdate.ExpiryCutoff
	LogExpiry           gitdate.ExpiryCutoff

	// Policy-only detachment/logging flags
	GCAutoDetach          bool
	MaintenanceAutoDetach bool

	// GC & repack composition switches
	PackRefs              GCPackRefsChoice
	CruftPacks            bool
	MaxCruftSize          uint64
	BigPackThreshold      uint64
	AggressiveWindow      int
	AggressiveDepth       int
	RepackFilter          string
	RepackFilterTo        string
	PackKeptObjects       bool
	HasPackKeptObjects    bool
	UpdateServerInfo      bool
	MultiPackIndex        bool
	MIDXMustContainCruft  bool
	MIDXSplitFactor       int
	MIDXNewLayerThreshold int

	// Pack writer & cruft writer settings
	PackWindow         int
	PackDepth          int
	PackThreads        int
	PackWindowMemory   int64
	PackSizeLimit      uint64
	PackCompression    int
	HasPackCompression bool
	PackIndexVersion   int
	AllowOFSDelta      bool
	UsePathWalk        bool
	UseDeltaIslands    bool
	Islands            PackIslandConfig
	ReadReverseIndex   bool
	WriteReverseIndex  bool
	AllowPackReuse     PackReuseMode
	AllowPackReuseOrig *config.Origin
	DeltaCacheSize     uint64
	DeltaCacheLimit    uint64

	CruftWindow       int
	CruftDepth        int
	CruftThreads      int
	CruftWindowMemory int64

	// Delegated sub-configs & hooks
	CommitGraph          CommitGraphConfig
	ObjectWalk           ObjectWalkConfig
	Bitmap               BitmapConfig
	ExplicitWriteBitmaps bool
	RecentObjectsHooks   []HookCommand
}

// MaintenanceOverrides supplies explicit caller option overrides that take
// precedence ahead of `.gitconfig` entries.
type MaintenanceOverrides struct {
	Strategy              opt.Val[string]
	PruneExpire           opt.Val[string]
	StandalonePrune       bool
	WorktreePruneExpire   opt.Val[string]
	PackWindow            opt.Val[int]
	PackDepth             opt.Val[int]
	PackThreads           opt.Val[int]
	PackWindowMemory      opt.Val[int64]
	PackSizeLimit         opt.Val[uint64]
	PackCompression       opt.Val[int]
	AllowOFSDelta         opt.Toggle
	UsePathWalk           opt.Toggle
	UseDeltaIslands       opt.Toggle
	PackKeptObjects       opt.Toggle
	WriteBitmaps          opt.Toggle
	MultiPackIndex        opt.Toggle
	MIDXSplitFactor       opt.Val[int]
	MIDXNewLayerThreshold opt.Val[int]
	CommitGraph           CommitGraphOverrides
}

// DefaultMaintenanceOverrides returns baseline zero-value [MaintenanceOverrides].
func DefaultMaintenanceOverrides() MaintenanceOverrides {
	return MaintenanceOverrides{}
}

// RepackMIDXChoice selects MIDX writing behavior for a repack invocation.
type RepackMIDXChoice uint8

const (
	// RepackMIDXNone disables multi-pack index generation during repack.
	RepackMIDXNone RepackMIDXChoice = iota
	// RepackMIDXSingle writes a single consolidated multi-pack index during repack.
	RepackMIDXSingle
	// RepackMIDXIncremental appends or updates an incremental multi-pack index chain during repack.
	RepackMIDXIncremental
)

// RepackSwitchOverrides carries explicit caller switch overrides for
// [ResolveRepackSwitches].
type RepackSwitchOverrides struct {
	WriteBitmaps    opt.Toggle
	WriteMIDX       opt.Val[RepackMIDXChoice]
	CopyKeptObjects opt.Toggle
	Geometric       bool
	DropFiltered    bool
}

// DefaultRepackSwitchOverrides returns baseline zero-value [RepackSwitchOverrides].
func DefaultRepackSwitchOverrides() RepackSwitchOverrides {
	return RepackSwitchOverrides{}
}

// RepackSwitchChoices holds the effective `(WriteBitmaps, WriteMIDX,
// CopyKeptObjects)` switches resolved by [ResolveRepackSwitches].
type RepackSwitchChoices struct {
	WriteBitmaps    bool
	WriteMIDX       RepackMIDXChoice
	CopyKeptObjects bool
}

// ResolveRepackSwitches resolves effective bitmap-writing, MIDX-writing, and
// copy-kept-objects choices from cfg and explicit caller overrides.
func ResolveRepackSwitches(cfg MaintenanceConfig, ov RepackSwitchOverrides) RepackSwitchChoices {
	var writeMIDX RepackMIDXChoice
	if midx, ok := ov.WriteMIDX.Get(); ok {
		writeMIDX = midx
	} else if ov.Geometric && cfg.MultiPackIndex {
		writeMIDX = RepackMIDXSingle
	}

	ovBM, hasOvBM := ov.WriteBitmaps.Get()
	explicitCfgBM := !hasOvBM && cfg.ExplicitWriteBitmaps && cfg.Bitmap.HasWriteBitmaps

	var writeBitmaps bool
	if hasOvBM {
		writeBitmaps = ovBM
	} else if explicitCfgBM {
		writeBitmaps = cfg.Bitmap.WriteBitmaps
	} else if !ov.DropFiltered && cfg.Bitmap.HasWriteBitmaps {
		writeBitmaps = cfg.Bitmap.WriteBitmaps
	}

	var copyKept bool
	if ck, ok := ov.CopyKeptObjects.Get(); ok {
		copyKept = ck
	} else if cfg.HasPackKeptObjects {
		copyKept = cfg.PackKeptObjects
	} else {
		hasExplicitBM := (hasOvBM && ovBM) || (explicitCfgBM && cfg.Bitmap.WriteBitmaps)
		copyKept = hasExplicitBM && writeMIDX == RepackMIDXNone
	}

	return RepackSwitchChoices{
		WriteBitmaps:    writeBitmaps,
		WriteMIDX:       writeMIDX,
		CopyKeptObjects: copyKept,
	}
}

// ResolvePruneGrace converts an [gitdate.ExpiryCutoff] evaluated at roundStart
// into `(grace, retainAll)`: `ExpiryNever` selects `retainAll == true`,
// `ExpiryAll` selects zero grace (`retainAll == false`), and a finite instant
// selects `max(0, roundStart - cutoff)`.
func ResolvePruneGrace(cutoff gitdate.ExpiryCutoff, roundStart time.Time) (grace time.Duration, retainAll bool) {
	switch cutoff.Kind {
	case gitdate.ExpiryNever, gitdate.ExpiryUnset:
		return 0, true
	case gitdate.ExpiryAll:
		return 0, false
	default:
		cutTime := time.Unix(cutoff.Unix, 0).UTC()
		if roundStart.After(cutTime) {
			return roundStart.Sub(cutTime), false
		}
		return 0, false
	}
}

// DefaultMaintenanceConfig returns standard Git-compatible [MaintenanceConfig]
// defaults evaluated at now.
func DefaultMaintenanceConfig(now time.Time) MaintenanceConfig {
	if now.IsZero() {
		now = time.Unix(0, 0).UTC()
	}
	pruneCut, _ := gitdate.ParseExpiryDate("2.weeks.ago", now)
	wtCut, _ := gitdate.ParseExpiryDate("3.months.ago", now)
	logCut, _ := gitdate.ParseExpiryDate("1.day.ago", now)
	refSched, _ := TranslateReflogExpiry(nil, now)
	pGrace, pNever := ResolvePruneGrace(pruneCut, now)

	return MaintenanceConfig{
		GCAuto:                DefaultConfigGCAuto,
		GCAutoPackLimit:       DefaultConfigGCAutoPackLimit,
		LooseObjectsAuto:      DefaultConfigLooseObjectsAuto,
		IncrementalRepackAuto: DefaultConfigIncrementalRepackAuto,
		GeometricRepackAuto:   DefaultConfigGeometricRepackAuto,
		GeometricSplitFactor:  DefaultConfigGeometricSplitFactor,
		CommitGraphAuto:       DefaultConfigCommitGraphAuto,
		ReflogExpireAuto:      DefaultConfigReflogExpireAuto,
		WorktreePruneAuto:     DefaultConfigWorktreePruneAuto,
		RerereGCAuto:          DefaultConfigRerereGCAuto,
		LooseBatchSize:        DefaultConfigLooseBatchSize,

		MaintenanceAuto:       true,
		ReceiveAutoGC:         true,
		TaskEnabled:           make(map[string]bool),
		TaskSchedule:          make(map[string]string),
		PruneExpire:           pruneCut,
		PruneGrace:            pGrace,
		PruneNeverExpire:      pNever,
		WorktreePruneExpire:   wtCut,
		ReflogExpiry:          refSched,
		RerereResolved:        gitdate.DaysAgoCutoff(now, DefaultRerereResolvedDays),
		RerereUnresolved:      gitdate.DaysAgoCutoff(now, DefaultRerereUnresolvedDays),
		LogExpiry:             logCut,
		GCAutoDetach:          true,
		MaintenanceAutoDetach: true,

		PackRefs:              GCPackRefsTrue,
		CruftPacks:            true,
		AggressiveWindow:      DefaultConfigAggressiveWindow,
		AggressiveDepth:       DefaultConfigAggressiveDepth,
		UpdateServerInfo:      true,
		MultiPackIndex:        true,
		MIDXMustContainCruft:  true,
		MIDXSplitFactor:       DefaultConfigMIDXSplitFactor,
		MIDXNewLayerThreshold: DefaultConfigMIDXNewLayerThreshold,

		PackWindow:        DefaultConfigPackWindow,
		PackDepth:         DefaultConfigPackDepth,
		PackThreads:       1,
		PackCompression:   -1,
		PackIndexVersion:  DefaultConfigPackIndexVersion,
		AllowOFSDelta:     true,
		ReadReverseIndex:  true,
		WriteReverseIndex: true,
		AllowPackReuse:    PackReuseSingle,
		DeltaCacheSize:    DefaultConfigDeltaCacheSize,
		DeltaCacheLimit:   DefaultConfigDeltaCacheLimit,

		CommitGraph: DefaultCommitGraphConfig(),
		ObjectWalk:  DefaultObjectWalkConfig(),
		Bitmap:      DefaultBitmapConfig(),
	}
}

// TranslateMaintenanceConfig translates all maintenance, GC, repack,
// pack-writer, MIDX-layer, commit-graph, bitmap, and expiry configuration keys
// from view against now, applying any explicit fields selected in overrides.
func TranslateMaintenanceConfig(
	ctx context.Context,
	view *config.View,
	now time.Time,
	reCompiler regex.Compiler,
	overrides MaintenanceOverrides,
) (MaintenanceConfig, []BitmapConfigNotice, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in TranslateMaintenanceConfig is misuse")
	}
	if err := ctx.Err(); err != nil {
		return MaintenanceConfig{}, nil, err
	}
	if now.IsZero() {
		now = time.Unix(0, 0).UTC()
	}
	if fn, ok := reCompiler.(regex.CompilerFunc); ok && fn == nil {
		reCompiler = nil
	}

	out := DefaultMaintenanceConfig(now)

	// 1. Sub-configs (`commitGraph.*`, `core.multiPackIndex`, `pack.useSparse`, `bitmapPseudoMerge.*`).
	cgCfg, err := TranslateCommitGraphConfigWithOverrides(view, overrides.CommitGraph)
	if err != nil {
		return MaintenanceConfig{}, nil, err
	}
	out.CommitGraph = cgCfg

	midxEnabled, _, err := TranslateMultiPackIndex(view)
	if err != nil {
		return MaintenanceConfig{}, nil, err
	}
	out.MultiPackIndex = midxEnabled
	if midxOv, ok := overrides.MultiPackIndex.Get(); ok {
		out.MultiPackIndex = midxOv
	}

	owCfg, err := TranslateObjectWalkConfig(view)
	if err != nil {
		return MaintenanceConfig{}, nil, err
	}
	out.ObjectWalk = owCfg

	bmCfg, bmNotices, err := TranslateBitmapConfig(view, now, reCompiler)
	if err != nil {
		return MaintenanceConfig{}, nil, err
	}
	out.Bitmap = bmCfg

	// 2. Expiries.
	if pruneRaw, ok := overrides.PruneExpire.Get(); ok {
		cut, pErr := gitdate.ParseExpiryDate(pruneRaw, now)
		if pErr != nil {
			return MaintenanceConfig{}, bmNotices, &config.ConversionError{
				Key:    config.MustNewKey("gc", "", "pruneExpire"),
				Type:   "expiry-date",
				Value:  pruneRaw,
				Detail: pErr.Error(),
				Err:    pErr,
			}
		}
		out.PruneExpire = cut
	} else if overrides.StandalonePrune {
		// Standalone prune without an explicit expiry cutoff selects positive infinity
		// (`ExpiryAll` -> zero grace) rather than `gc.pruneExpire`'s two-week default.
		out.PruneExpire = gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll}
	} else {
		cut, pErr := ResolveExpirySetting(view, "gc", "", "pruneExpire", "2.weeks.ago", now)
		if pErr != nil {
			return MaintenanceConfig{}, bmNotices, pErr
		}
		out.PruneExpire = cut
	}
	out.PruneGrace, out.PruneNeverExpire = ResolvePruneGrace(out.PruneExpire, now)

	if wtRaw, ok := overrides.WorktreePruneExpire.Get(); ok {
		cut, wErr := gitdate.ParseExpiryDate(wtRaw, now)
		if wErr != nil {
			return MaintenanceConfig{}, bmNotices, &config.ConversionError{
				Key:    config.MustNewKey("gc", "", "worktreePruneExpire"),
				Type:   "expiry-date",
				Value:  wtRaw,
				Detail: wErr.Error(),
				Err:    wErr,
			}
		}
		out.WorktreePruneExpire = cut
	} else {
		cut, wErr := ResolveExpirySetting(view, "gc", "", "worktreePruneExpire", "3.months.ago", now)
		if wErr != nil {
			return MaintenanceConfig{}, bmNotices, wErr
		}
		out.WorktreePruneExpire = cut
	}

	refSched, err := TranslateReflogExpiry(view, now)
	if err != nil {
		return MaintenanceConfig{}, bmNotices, err
	}
	out.ReflogExpiry = refSched

	logCut, err := ResolveExpirySetting(view, "gc", "", "logExpiry", "1.day.ago", now)
	if err != nil {
		return MaintenanceConfig{}, bmNotices, err
	}
	out.LogExpiry = logCut

	if view != nil {
		rerereCuts, rErr := TranslateRerereCutoffs(view, now, RerereCutoffOverrides{})
		if rErr != nil {
			return MaintenanceConfig{}, bmNotices, rErr
		}
		out.RerereResolved = rerereCuts.Resolved
		out.RerereUnresolved = rerereCuts.Unresolved
	}

	// 3. Thresholds, strategy, schedules, & detachment policy.
	if view != nil {
		if v, ok, err := lookupIntKey(view, "gc", "", "auto"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.GCAuto = v
		}
		if v, ok, err := lookupIntKey(view, "gc", "", "autoPackLimit"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.GCAutoPackLimit = v
		}
		if b, ok, err := lookupBoolKey(view, "maintenance", "auto"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.MaintenanceAuto = b
		}
		if b, ok, err := lookupBoolKey(view, "receive", "autogc"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.ReceiveAutoGC = b
		}

		// `gc.autoDetach` -> `maintenance.autoDetach` fallback.
		if b, ok, err := lookupBoolKey(view, "gc", "autoDetach"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.GCAutoDetach = b
			out.MaintenanceAutoDetach = b
		}
		if b, ok, err := lookupBoolKey(view, "maintenance", "autoDetach"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.MaintenanceAutoDetach = b
		}

		if v, ok, err := lookupIntKey(view, "maintenance", "loose-objects", "auto"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.LooseObjectsAuto = v
		}
		if v, ok, err := lookupIntKey(view, "maintenance", "incremental-repack", "auto"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.IncrementalRepackAuto = v
		}
		if v, ok, err := lookupIntKey(view, "maintenance", "geometric-repack", "auto"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.GeometricRepackAuto = v
		}
		if v, ok, err := lookupIntKey(view, "maintenance", "commit-graph", "auto"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.CommitGraphAuto = v
		}
		if v, ok, err := lookupIntKey(view, "maintenance", "reflog-expire", "auto"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.ReflogExpireAuto = v
		}
		if v, ok, err := lookupIntKey(view, "maintenance", "worktree-prune", "auto"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.WorktreePruneAuto = v
		}
		if v, ok, err := lookupIntKey(view, "maintenance", "rerere-gc", "auto"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.RerereGCAuto = v
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("maintenance", "loose-objects", "batchSize"), config.SelectAllValues()); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			u, uErr := entry.Uint64()
			if uErr != nil {
				return MaintenanceConfig{}, bmNotices, uErr
			}
			out.LooseBatchSize = int(min(u, uint64(math.MaxInt)))
		}
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("maintenance", "geometric-repack", "splitFactor"), config.SelectAllValues()); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			v, vErr := entry.Int()
			if vErr != nil {
				return MaintenanceConfig{}, bmNotices, vErr
			}
			if v < 2 {
				return MaintenanceConfig{}, bmNotices, &config.ConversionError{
					Key:    entry.Key,
					Type:   "splitFactor",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("maintenance.geometric-repack.splitFactor %d must be >= 2", v),
				}
			}
			out.GeometricSplitFactor = v
		}

		// Scan `maintenance.<task>.enabled`, `maintenance.<task>.schedule`, `maintenance.repo`.
		entries, _ := view.Entries()
		for _, ent := range entries {
			if ent.Key.Section() != "maintenance" {
				continue
			}
			if !ent.Key.HasSubsection() && ent.Key.Name() == "repo" {
				s, sErr := ent.StringValue()
				if sErr != nil {
					return MaintenanceConfig{}, bmNotices, sErr
				}
				out.RegisteredRepos = append(out.RegisteredRepos, RegisteredRepo{
					Path:   s,
					Origin: ent.Origin,
				})
				continue
			}
			if ent.Key.HasSubsection() {
				taskName := strings.ToLower(strings.TrimSpace(ent.Key.Subsection()))
				switch ent.Key.Name() {
				case "enabled":
					b, bErr := ent.Bool()
					if bErr != nil {
						return MaintenanceConfig{}, bmNotices, bErr
					}
					out.TaskEnabled[taskName] = b
				case "schedule":
					s, sErr := ent.StringValue()
					if sErr != nil {
						return MaintenanceConfig{}, bmNotices, sErr
					}
					switch strings.ToLower(strings.TrimSpace(s)) {
					case "hourly":
						out.TaskSchedule[taskName] = "hourly"
					case "daily":
						out.TaskSchedule[taskName] = "daily"
					case "weekly":
						out.TaskSchedule[taskName] = "weekly"
					default:
						// Unknown configured frequencies map to `"none"`.
						out.TaskSchedule[taskName] = "none"
					}
				}
			}
		}
	}

	if stratRaw, ok := overrides.Strategy.Get(); ok {
		canon, sErr := normalizeStrategyValue(stratRaw)
		if sErr != "" {
			return MaintenanceConfig{}, bmNotices, &config.ConversionError{
				Key:    config.MustNewKey("maintenance", "", "strategy"),
				Type:   "maintenance.strategy",
				Value:  stratRaw,
				Detail: sErr,
			}
		}
		out.Strategy = canon
		out.HasStrategy = true
	} else if view != nil {
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("maintenance", "", "strategy"), config.SelectAllValues()); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			s, sErr := entry.StringValue()
			if sErr != nil {
				return MaintenanceConfig{}, bmNotices, sErr
			}
			canon, reason := normalizeStrategyValue(s)
			if reason != "" {
				return MaintenanceConfig{}, bmNotices, &config.ConversionError{
					Key:    entry.Key,
					Type:   "maintenance.strategy",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: reason,
				}
			}
			orig := entry.Origin
			out.Strategy = canon
			out.HasStrategy = true
			out.StrategyOrigin = &orig
		}
	}

	// 4. GC, repack, pack-writer, & MIDX-layer keys.
	if view != nil {
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("gc", "", "packRefs"), config.SelectAllValues()); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			if !entry.Valueless && strings.EqualFold(entry.Value, "notbare") {
				out.PackRefs = GCPackRefsNotBare
			} else {
				b, bErr := entry.Bool()
				if bErr != nil {
					return MaintenanceConfig{}, bmNotices, &config.ConversionError{
						Key:       entry.Key,
						Type:      "gc.packRefs",
						Value:     entry.Value,
						Valueless: entry.Valueless,
						Origin:    entry.Origin,
						Detail:    "gc.packRefs must be boolean or 'notbare'",
						Err:       bErr,
					}
				}
				if b {
					out.PackRefs = GCPackRefsTrue
				} else {
					out.PackRefs = GCPackRefsFalse
				}
			}
		}

		if b, ok, err := lookupBoolKey(view, "gc", "cruftPacks"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.CruftPacks = b
		}
		if u, ok, err := lookupNonNegativeSize(view, "gc", "maxCruftSize"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.MaxCruftSize = u
		}
		if u, ok, err := lookupNonNegativeSize(view, "gc", "bigPackThreshold"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.BigPackThreshold = u
		}
		if v, ok, err := lookupNonNegIntKey(view, "gc", "aggressiveWindow"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.AggressiveWindow = v
		}
		if v, ok, err := lookupNonNegIntKey(view, "gc", "aggressiveDepth"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.AggressiveDepth = v
		}
		if s, ok, err := lookupStringKey(view, "gc", "repackFilter"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.RepackFilter = s
		}
		if s, ok, err := lookupStringKey(view, "gc", "repackFilterTo"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.RepackFilterTo = s
		}

		if b, ok, err := lookupBoolKey(view, "repack", "useDeltaBaseOffset"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.AllowOFSDelta = b
		}
		if b, ok, err := lookupBoolKey(view, "repack", "packKeptObjects"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.PackKeptObjects = b
			out.HasPackKeptObjects = true
		}
		if b, ok, err := lookupBoolKey(view, "repack", "updateServerInfo"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.UpdateServerInfo = b
		}
		if b, ok, err := lookupBoolKey(view, "repack", "midxMustContainCruft"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.MIDXMustContainCruft = b
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("repack", "", "midxSplitFactor"), config.SelectAllValues()); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			v, vErr := entry.Int()
			if vErr != nil {
				return MaintenanceConfig{}, bmNotices, vErr
			}
			if v < 2 {
				return MaintenanceConfig{}, bmNotices, &config.ConversionError{
					Key:    entry.Key,
					Type:   "repack.midxSplitFactor",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("repack.midxSplitFactor %d must be >= 2", v),
				}
			}
			out.MIDXSplitFactor = v
		}
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("repack", "", "midxNewLayerThreshold"), config.SelectAllValues()); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			v, vErr := entry.Int()
			if vErr != nil {
				return MaintenanceConfig{}, bmNotices, vErr
			}
			if v < 1 {
				return MaintenanceConfig{}, bmNotices, &config.ConversionError{
					Key:    entry.Key,
					Type:   "repack.midxNewLayerThreshold",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("repack.midxNewLayerThreshold %d must be >= 1", v),
				}
			}
			out.MIDXNewLayerThreshold = v
		}

		// Pack & cruft writer settings.
		if v, ok, err := lookupNonNegIntKey(view, "pack", "window"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.PackWindow = v
		}
		if v, ok, err := lookupNonNegIntKey(view, "pack", "depth"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.PackDepth = v
		}
		if v, ok, err := lookupNonNegIntKey(view, "pack", "threads"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.PackThreads = v
		}
		if u, ok, err := lookupNonNegativeSize(view, "pack", "windowMemory"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.PackWindowMemory = int64(min(u, uint64(math.MaxInt64)))
		}
		if u, ok, err := lookupNonNegativeSize(view, "pack", "packSizeLimit"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.PackSizeLimit = u
		}

		// Compression precedence: explicit override -> `pack.compression` -> `core.compression` -> default (-1).
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "compression"), config.SelectAllValues()); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			lvl, cErr := parseCompressionEntry(entry)
			if cErr != nil {
				return MaintenanceConfig{}, bmNotices, cErr
			}
			out.PackCompression = lvl
			out.HasPackCompression = true
		}
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("pack", "", "compression"), config.SelectAllValues()); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			lvl, cErr := parseCompressionEntry(entry)
			if cErr != nil {
				return MaintenanceConfig{}, bmNotices, cErr
			}
			out.PackCompression = lvl
			out.HasPackCompression = true
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("pack", "", "indexVersion"), config.SelectAllValues()); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			v, vErr := entry.Int()
			if vErr != nil {
				return MaintenanceConfig{}, bmNotices, vErr
			}
			if v != 1 && v != 2 {
				return MaintenanceConfig{}, bmNotices, &config.ConversionError{
					Key:    entry.Key,
					Type:   "pack.indexVersion",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("pack.indexVersion %d must be 1 or 2", v),
				}
			}
			out.PackIndexVersion = v
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("pack", "", "allowPackReuse"), config.SelectAllValues()); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			orig := entry.Origin
			out.AllowPackReuseOrig = &orig
			switch {
			case !entry.Valueless && strings.EqualFold(entry.Value, "single"):
				out.AllowPackReuse = PackReuseSingle
			case !entry.Valueless && strings.EqualFold(entry.Value, "multi"):
				out.AllowPackReuse = PackReuseMulti
			default:
				b, bErr := entry.Bool()
				if bErr != nil {
					return MaintenanceConfig{}, bmNotices, &config.ConversionError{
						Key:       entry.Key,
						Type:      "pack.allowPackReuse",
						Value:     entry.Value,
						Valueless: entry.Valueless,
						Origin:    entry.Origin,
						Detail:    "pack.allowPackReuse must be boolean, 'single', or 'multi'",
						Err:       bErr,
					}
				}
				if b {
					out.AllowPackReuse = PackReuseSingle
				} else {
					out.AllowPackReuse = PackReuseFalse
				}
			}
		}

		if u, ok, err := lookupNonNegativeSize(view, "pack", "deltaCacheSize"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.DeltaCacheSize = u
		}
		if u, ok, err := lookupNonNegativeSize(view, "pack", "deltaCacheLimit"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.DeltaCacheLimit = u
		}
		if readRev, _, err := TranslateReadReverseIndex(view); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else {
			out.ReadReverseIndex = readRev
		}
		if b, ok, err := lookupBoolKey(view, "pack", "writeReverseIndex"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.WriteReverseIndex = b
		}

		// `feature.experimental` -> `pack.usePathWalk`.
		if exp, ok, err := lookupBoolKey(view, "feature", "experimental"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok && exp {
			out.UsePathWalk = true
		}
		if pw, ok, err := lookupBoolKey(view, "pack", "usePathWalk"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.UsePathWalk = pw
		}

		entries, _ := view.Entries()
		for _, ent := range entries {
			if !ent.Key.HasSubsection() && ent.Key.Section() == "gc" && ent.Key.Name() == "recentobjectshook" {
				cmd, sErr := ent.StringValue()
				if sErr != nil {
					return MaintenanceConfig{}, bmNotices, sErr
				}
				if cmd != "" {
					out.RecentObjectsHooks = append(out.RecentObjectsHooks, HookCommand{
						Command: cmd,
						Origin:  ent.Origin,
					})
				}
			}
		}

		if b, ok, err := lookupBoolKey(view, "repack", "useDeltaIslands"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.UseDeltaIslands = b
		}
		islands, iErr := TranslatePackIslands(view)
		if iErr != nil {
			return MaintenanceConfig{}, bmNotices, iErr
		}
		out.Islands = islands

		if v, ok, err := lookupNonNegIntKey(view, "repack", "cruftWindow"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.CruftWindow = v
		}
		if v, ok, err := lookupNonNegIntKey(view, "repack", "cruftDepth"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.CruftDepth = v
		}
		if v, ok, err := lookupNonNegIntKey(view, "repack", "cruftThreads"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.CruftThreads = v
		}
		if u, ok, err := lookupNonNegativeSize(view, "repack", "cruftWindowMemory"); err != nil {
			return MaintenanceConfig{}, bmNotices, err
		} else if ok {
			out.CruftWindowMemory = int64(min(u, uint64(math.MaxInt64)))
		}
	}

	// 5. Apply explicit caller overrides.
	if pw, ok := overrides.PackWindow.Get(); ok {
		if pw < 0 {
			return MaintenanceConfig{}, bmNotices, &config.ConversionError{
				Key:    config.MustNewKey("pack", "", "window"),
				Type:   "int",
				Value:  fmt.Sprintf("%d", pw),
				Detail: "pack window must be non-negative",
			}
		}
		out.PackWindow = pw
	}
	if pd, ok := overrides.PackDepth.Get(); ok {
		if pd < 0 {
			return MaintenanceConfig{}, bmNotices, &config.ConversionError{
				Key:    config.MustNewKey("pack", "", "depth"),
				Type:   "int",
				Value:  fmt.Sprintf("%d", pd),
				Detail: "pack depth must be non-negative",
			}
		}
		out.PackDepth = pd
	}
	if pt, ok := overrides.PackThreads.Get(); ok {
		if pt < 0 {
			return MaintenanceConfig{}, bmNotices, &config.ConversionError{
				Key:    config.MustNewKey("pack", "", "threads"),
				Type:   "int",
				Value:  fmt.Sprintf("%d", pt),
				Detail: "pack threads must be non-negative",
			}
		}
		out.PackThreads = pt
	}
	if pwm, ok := overrides.PackWindowMemory.Get(); ok {
		if pwm < 0 {
			return MaintenanceConfig{}, bmNotices, &config.ConversionError{
				Key:    config.MustNewKey("pack", "", "windowMemory"),
				Type:   "int64",
				Value:  fmt.Sprintf("%d", pwm),
				Detail: "pack window memory must be non-negative",
			}
		}
		out.PackWindowMemory = pwm
	}
	if psl, ok := overrides.PackSizeLimit.Get(); ok {
		out.PackSizeLimit = psl
	}
	if pc, ok := overrides.PackCompression.Get(); ok {
		if pc < -1 || pc > 9 {
			return MaintenanceConfig{}, bmNotices, &config.ConversionError{
				Key:    config.MustNewKey("pack", "", "compression"),
				Type:   "compression",
				Value:  fmt.Sprintf("%d", pc),
				Detail: "compression level must be in [-1, 9]",
			}
		}
		out.PackCompression = pc
		out.HasPackCompression = true
	}
	if v, ok := overrides.AllowOFSDelta.Get(); ok {
		out.AllowOFSDelta = v
	}
	if v, ok := overrides.UsePathWalk.Get(); ok {
		out.UsePathWalk = v
	}
	if v, ok := overrides.UseDeltaIslands.Get(); ok {
		out.UseDeltaIslands = v
	}
	if v, ok := overrides.PackKeptObjects.Get(); ok {
		out.PackKeptObjects = v
		out.HasPackKeptObjects = true
	}
	if v, ok := overrides.WriteBitmaps.Get(); ok {
		out.Bitmap.WriteBitmaps = v
		out.Bitmap.HasWriteBitmaps = true
		out.Bitmap.WriteBitmapsOrigin = nil
		out.ExplicitWriteBitmaps = true
	}
	if sf, ok := overrides.MIDXSplitFactor.Get(); ok {
		if sf < 2 {
			return MaintenanceConfig{}, bmNotices, &config.ConversionError{
				Key:    config.MustNewKey("repack", "", "midxSplitFactor"),
				Type:   "repack.midxSplitFactor",
				Value:  fmt.Sprintf("%d", sf),
				Detail: "MIDX split factor must be >= 2",
			}
		}
		out.MIDXSplitFactor = sf
	}
	if nlt, ok := overrides.MIDXNewLayerThreshold.Get(); ok {
		if nlt < 1 {
			return MaintenanceConfig{}, bmNotices, &config.ConversionError{
				Key:    config.MustNewKey("repack", "", "midxNewLayerThreshold"),
				Type:   "repack.midxNewLayerThreshold",
				Value:  fmt.Sprintf("%d", nlt),
				Detail: "MIDX new-layer threshold must be >= 1",
			}
		}
		out.MIDXNewLayerThreshold = nlt
	}

	// Validate `pack.island` patterns upfront when delta islands are active.
	if out.UseDeltaIslands && len(out.Islands.Rules) > 0 {
		if reCompiler == nil {
			return MaintenanceConfig{}, bmNotices, &config.ConversionError{
				Key:    config.MustNewKey("pack", "", "island"),
				Type:   "pack.island",
				Value:  out.Islands.Rules[0].Pattern,
				Detail: "regex.Compiler is required to compile pack.island patterns",
			}
		}
		var islandEntries []config.Entry
		if view != nil {
			islandEntries, _, _ = config.LookupAllEffective(*view, config.MustNewKey("pack", "", "island"), config.SelectAllValues())
		}
		for i, r := range out.Islands.Rules {
			if _, cErr := island.Compile(ctx, reCompiler, []island.Rule{r}, island.DefaultOptions()); cErr != nil {
				var orig config.Origin
				if i < len(islandEntries) {
					orig = islandEntries[i].Origin
				}
				return MaintenanceConfig{}, bmNotices, &config.ConversionError{
					Key:    config.MustNewKey("pack", "", "island"),
					Type:   "pack.island",
					Value:  r.Pattern,
					Origin: orig,
					Detail: cErr.Error(),
					Err:    cErr,
				}
			}
		}
	}

	return out, slices.Clone(bmNotices), nil
}

func normalizeStrategyValue(raw string) (string, string) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "geometric":
		return "geometric", ""
	case "gc":
		return "gc", ""
	case "incremental":
		return "incremental", ""
	default:
		return "", fmt.Sprintf("unknown maintenance.strategy %q", raw)
	}
}

func parseCompressionEntry(entry config.Entry) (int, error) {
	v, err := entry.Int()
	if err != nil {
		return 0, err
	}
	if v < -1 || v > 9 {
		return 0, &config.ConversionError{
			Key:    entry.Key,
			Type:   "compression",
			Value:  entry.Value,
			Origin: entry.Origin,
			Detail: fmt.Sprintf("%s %d out of range [-1, 9]", entry.Key, v),
		}
	}
	return v, nil
}

func lookupIntKey(view *config.View, section, subsection, name string) (int, bool, error) {
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey(section, subsection, name), config.SelectAllValues())
	if err != nil || !ok {
		return 0, false, err
	}
	v, convErr := entry.Int()
	if convErr != nil {
		return 0, false, convErr
	}
	return v, true, nil
}

func lookupNonNegIntKey(view *config.View, section, name string) (int, bool, error) {
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey(section, "", name), config.SelectAllValues())
	if err != nil || !ok {
		return 0, false, err
	}
	v, convErr := entry.Int()
	if convErr != nil {
		return 0, false, convErr
	}
	if v < 0 {
		return 0, false, &config.ConversionError{
			Key:    entry.Key,
			Type:   "non-negative-int",
			Value:  entry.Value,
			Origin: entry.Origin,
			Detail: fmt.Sprintf("%s %d must be non-negative", entry.Key, v),
		}
	}
	return v, true, nil
}

func lookupStringKey(view *config.View, section, name string) (string, bool, error) {
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey(section, "", name), config.SelectAllValues())
	if err != nil || !ok {
		return "", false, err
	}
	s, convErr := entry.StringValue()
	if convErr != nil {
		return "", false, convErr
	}
	return s, true, nil
}
