package repo

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/syntax/gitdate"
)

const (
	defaultPseudoMergeDecay      float64 = 1.0
	defaultPseudoMergeSampleRate float64 = 1.0
	defaultPseudoMergeMaxMerges  int     = 64
	defaultPseudoMergeStableSize int     = 512
)

// BitmapReadConfig holds the resolved reachability-bitmap reader settings
// translated from `pack.useBitmaps`, `feature.experimental`, and
// `pack.useBitmapBoundaryTraversal`.
//
// Zero-value fields hold literal Go zero values; call [DefaultBitmapReadConfig]
// or [TranslateBitmapReadConfig] for standard configuration defaults.
type BitmapReadConfig struct {
	UseBitmaps        bool
	BoundaryTraversal bool
}

// DefaultBitmapReadConfig returns [BitmapReadConfig] initialized with standard
// defaults (`UseBitmaps: true`, `BoundaryTraversal: false`).
func DefaultBitmapReadConfig() BitmapReadConfig {
	return BitmapReadConfig{
		UseBitmaps:        true,
		BoundaryTraversal: false,
	}
}

// ApplyToReaderOptions returns opts with c's boundary-traversal reader setting applied.
func (c BitmapReadConfig) ApplyToReaderOptions(opts bitmap.ReaderOptions) bitmap.ReaderOptions {
	opts.BoundaryTraversal = c.BoundaryTraversal
	return opts
}

// TranslateBitmapReadConfig translates `pack.useBitmaps` (default true),
// `feature.experimental` (default false), and `pack.useBitmapBoundaryTraversal`
// (defaulting to `feature.experimental`) from view without requiring an
// evaluation timestamp or regular-expression compiler.
func TranslateBitmapReadConfig(view *config.View) (BitmapReadConfig, error) {
	out := DefaultBitmapReadConfig()
	if view == nil {
		return out, nil
	}
	if useBM, ok, err := lookupBoolKey(view, "pack", "useBitmaps"); err != nil {
		return BitmapReadConfig{}, err
	} else if ok {
		out.UseBitmaps = useBM
	}
	if exp, ok, err := lookupBoolKey(view, "feature", "experimental"); err != nil {
		return BitmapReadConfig{}, err
	} else if ok && exp {
		out.BoundaryTraversal = true
	}
	if bt, ok, err := lookupBoolKey(view, "pack", "useBitmapBoundaryTraversal"); err != nil {
		return BitmapReadConfig{}, err
	} else if ok {
		out.BoundaryTraversal = bt
	}
	return out, nil
}

// BitmapConfigNotice records a non-fatal warning notice emitted when an
// out-of-range `bitmapPseudoMerge.<name>` numeric parameter (`decay`,
// `sampleRate`, `maxMerges`, or `stableSize`) is reset to its default.
type BitmapConfigNotice struct {
	Key    config.Key
	Origin config.Origin
	Group  string
	Field  string
	Value  string
	Detail string
}

// BitmapConfig holds the resolved reachability-bitmap reader, writer, candidate
// preference, and pseudo-merge group settings translated from configuration.
type BitmapConfig struct {
	UseBitmaps         bool
	BoundaryTraversal  bool
	WriteHashCache     bool
	WriteLookupTable   bool
	WriteBitmaps       bool
	HasWriteBitmaps    bool
	WriteBitmapsOrigin *config.Origin
	PreferBitmapTips   []string
	PseudoMergeGroups  []bitmap.PseudoMergeGroup
}

// DefaultBitmapConfig returns [BitmapConfig] initialized with standard
// defaults (`UseBitmaps: true`, `BoundaryTraversal: false`,
// `WriteHashCache: true`, `WriteLookupTable: false`).
func DefaultBitmapConfig() BitmapConfig {
	return BitmapConfig{
		UseBitmaps:        true,
		BoundaryTraversal: false,
		WriteHashCache:    true,
		WriteLookupTable:  false,
	}
}

// ApplyToReaderOptions returns opts with c's boundary-traversal reader setting applied.
func (c BitmapConfig) ApplyToReaderOptions(opts bitmap.ReaderOptions) bitmap.ReaderOptions {
	opts.BoundaryTraversal = c.BoundaryTraversal
	return opts
}

// ApplyToWriteOptions returns opts with c's optional table flags and
// pseudo-merge groups applied.
func (c BitmapConfig) ApplyToWriteOptions(opts bitmap.WriteOptions) bitmap.WriteOptions {
	opts.WriteHashCache = c.WriteHashCache
	opts.WriteLookupTable = c.WriteLookupTable
	if len(c.PseudoMergeGroups) > 0 {
		opts.PseudoMergeGroups = slices.Clone(c.PseudoMergeGroups)
	} else {
		opts.PseudoMergeGroups = nil
	}
	return opts
}

type pendingPseudoMergeGroup struct {
	group      bitmap.PseudoMergeGroup
	hasPattern bool
}

// TranslateBitmapConfig translates reachability-bitmap reader, writer,
// preferred-tip, and `bitmapPseudoMerge.<name>.*` configuration keys from view.
//
// When view defines any `bitmapPseudoMerge.<name>.pattern` entry, reCompiler
// must be non-nil to validate the anchored POSIX ERE pattern; when no
// `bitmapPseudoMerge.<name>.pattern` entry is present, reCompiler may be nil.
func TranslateBitmapConfig(
	view *config.View,
	now time.Time,
	reCompiler regex.Compiler,
) (BitmapConfig, []BitmapConfigNotice, error) {
	if fn, ok := reCompiler.(regex.CompilerFunc); ok && fn == nil {
		reCompiler = nil
	}

	out := DefaultBitmapConfig()
	if view == nil {
		return out, nil, nil
	}

	readCfg, err := TranslateBitmapReadConfig(view)
	if err != nil {
		return BitmapConfig{}, nil, err
	}
	out.UseBitmaps = readCfg.UseBitmaps
	out.BoundaryTraversal = readCfg.BoundaryTraversal

	if hc, ok, err := lookupBoolKey(view, "pack", "writeBitmapHashCache"); err != nil {
		return BitmapConfig{}, nil, err
	} else if ok {
		out.WriteHashCache = hc
	}

	if lt, ok, err := lookupBoolKey(view, "pack", "writeBitmapLookupTable"); err != nil {
		return BitmapConfig{}, nil, err
	} else if ok {
		out.WriteLookupTable = lt
	}

	prefEntries, _, err := config.LookupAllEffective(
		*view,
		config.MustNewKey("pack", "", "preferBitmapTips"),
		config.SelectAllValues(),
	)
	if err != nil {
		return BitmapConfig{}, nil, err
	}
	if len(prefEntries) > 0 {
		out.PreferBitmapTips = make([]string, 0, len(prefEntries))
		for _, entry := range prefEntries {
			val, sErr := entry.StringValue()
			if sErr != nil {
				return BitmapConfig{}, nil, sErr
			}
			out.PreferBitmapTips = append(out.PreferBitmapTips, val)
		}
	}

	var (
		notices  []BitmapConfigNotice
		groupMap map[string]*pendingPseudoMergeGroup
	)
	entries, _ := view.Entries()
	for _, entry := range entries {
		if !entry.Key.HasSubsection() {
			if (entry.Key.Section() == "repack" || entry.Key.Section() == "pack") &&
				entry.Key.Name() == "writebitmaps" {
				wb, bErr := entry.Bool()
				if bErr != nil {
					return BitmapConfig{}, nil, bErr
				}
				orig := entry.Origin
				out.WriteBitmaps = wb
				out.HasWriteBitmaps = true
				out.WriteBitmapsOrigin = &orig
			}
			continue
		}

		if entry.Key.Section() != "bitmappseudomerge" {
			continue
		}
		name := entry.Key.Subsection()
		if name == "" {
			continue
		}
		if groupMap == nil {
			groupMap = make(map[string]*pendingPseudoMergeGroup)
		}
		pg, exists := groupMap[name]
		if !exists {
			defUnstable, uErr := gitdate.ParseExpiryDate("1.week.ago", now)
			if uErr != nil {
				return BitmapConfig{}, nil, &config.ConversionError{
					Key:    config.MustNewKey("bitmapPseudoMerge", name, "threshold"),
					Type:   "expiry-date",
					Value:  "1.week.ago",
					Origin: entry.Origin,
					Detail: uErr.Error(),
					Err:    uErr,
				}
			}
			defStable, sErr := gitdate.ParseExpiryDate("1.month.ago", now)
			if sErr != nil {
				return BitmapConfig{}, nil, &config.ConversionError{
					Key:    config.MustNewKey("bitmapPseudoMerge", name, "stableThreshold"),
					Type:   "expiry-date",
					Value:  "1.month.ago",
					Origin: entry.Origin,
					Detail: sErr.Error(),
					Err:    sErr,
				}
			}
			base := bitmap.DefaultPseudoMergeGroup(name, "", now)
			base.UnstableCutoff = defUnstable.WorktreePruneUnix()
			base.StableCutoff = defStable.WorktreePruneUnix()
			pg = &pendingPseudoMergeGroup{group: base}
			groupMap[name] = pg
		}

		switch entry.Key.Name() {
		case "pattern":
			val, sErr := entry.StringValue()
			if sErr != nil {
				return BitmapConfig{}, nil, sErr
			}
			anchored := val
			if !strings.HasPrefix(anchored, "^") {
				anchored = "^" + anchored
			}
			if _, compErr := bitmap.CompilePseudoMergePattern(
				context.Background(),
				"config/repo.TranslateBitmapConfig",
				name,
				"bitmapPseudoMerge."+name+".pattern",
				entry.Key.String(),
				anchored,
				reCompiler,
			); compErr != nil {
				return BitmapConfig{}, nil, compErr
			}
			pg.group.Pattern = anchored
			pg.hasPattern = true

		case "decay":
			val, fErr := parseEntryFloat64(entry)
			if fErr != nil {
				return BitmapConfig{}, nil, fErr
			}
			if val < 0 {
				notices = append(notices, BitmapConfigNotice{
					Key:    entry.Key,
					Origin: entry.Origin,
					Group:  name,
					Field:  "decay",
					Value:  entry.Value,
					Detail: fmt.Sprintf("%s must be non-negative; using default 1", entry.Key),
				})
				pg.group.Decay = defaultPseudoMergeDecay
			} else {
				if val == 0 {
					val = 0
				}
				pg.group.Decay = val
			}

		case "samplerate":
			val, fErr := parseEntryFloat64(entry)
			if fErr != nil {
				return BitmapConfig{}, nil, fErr
			}
			if !(0 < val && val <= 1) {
				notices = append(notices, BitmapConfigNotice{
					Key:    entry.Key,
					Origin: entry.Origin,
					Group:  name,
					Field:  "sampleRate",
					Value:  entry.Value,
					Detail: fmt.Sprintf("%s must be between 0 (exclusive) and 1; using default 1", entry.Key),
				})
				pg.group.SampleRate = defaultPseudoMergeSampleRate
			} else {
				pg.group.SampleRate = val
			}

		case "threshold":
			cutoff, cErr := ParseEntryExpiryDate(entry, now)
			if cErr != nil {
				return BitmapConfig{}, nil, cErr
			}
			pg.group.UnstableCutoff = cutoff.WorktreePruneUnix()

		case "stablethreshold":
			cutoff, cErr := ParseEntryExpiryDate(entry, now)
			if cErr != nil {
				return BitmapConfig{}, nil, cErr
			}
			pg.group.StableCutoff = cutoff.WorktreePruneUnix()

		case "maxmerges":
			v, iErr := entry.Int32()
			if iErr != nil {
				return BitmapConfig{}, nil, iErr
			}
			if v < 0 {
				notices = append(notices, BitmapConfigNotice{
					Key:    entry.Key,
					Origin: entry.Origin,
					Group:  name,
					Field:  "maxMerges",
					Value:  entry.Value,
					Detail: fmt.Sprintf("%s must be non-negative; using default 64", entry.Key),
				})
				pg.group.MaxMerges = defaultPseudoMergeMaxMerges
			} else {
				pg.group.MaxMerges = int(v)
			}

		case "stablesize":
			v, iErr := entry.Int32()
			if iErr != nil {
				return BitmapConfig{}, nil, iErr
			}
			if v <= 0 {
				notices = append(notices, BitmapConfigNotice{
					Key:    entry.Key,
					Origin: entry.Origin,
					Group:  name,
					Field:  "stableSize",
					Value:  entry.Value,
					Detail: fmt.Sprintf("%s must be positive; using default 512", entry.Key),
				})
				pg.group.StableSize = defaultPseudoMergeStableSize
			} else {
				pg.group.StableSize = int(v)
			}
		}
	}

	if len(groupMap) > 0 {
		names := make([]string, 0, len(groupMap))
		for name := range groupMap {
			names = append(names, name)
		}
		slices.Sort(names)
		out.PseudoMergeGroups = make([]bitmap.PseudoMergeGroup, 0, len(names))
		for _, name := range names {
			pg := groupMap[name]
			if !pg.hasPattern {
				return BitmapConfig{}, nil, &bitmap.InvalidOptionsError{
					Option: "Pattern",
					Group:  name,
					Reason: "pseudo-merge group missing required pattern",
				}
			}
			if pg.group.UnstableCutoff < pg.group.StableCutoff {
				return BitmapConfig{}, nil, &bitmap.InvalidOptionsError{
					Option: "UnstableCutoff",
					Group:  name,
					Value:  fmt.Sprintf("%d < %d", pg.group.UnstableCutoff, pg.group.StableCutoff),
					Reason: "pseudo-merge group unstable threshold is earlier than stable threshold",
				}
			}
			out.PseudoMergeGroups = append(out.PseudoMergeGroups, pg.group)
		}
	}

	return out, notices, nil
}

// ResolvePreferredBitmapCommits returns the deduplicated peeled commit IDs of
// every reference in refs whose Name begins with at least one prefix in
// prefixes.
//
// Tag chains are peeled over the authoritative reader unwrapped from objs
// without triggering on-demand promisor fetching. Unset/null target IDs,
// non-commit targets, and missing, promised, or cyclic tag targets are skipped;
// context cancellation, hash-format mismatches, object corruption, and storage
// failures are propagated.
func ResolvePreferredBitmapCommits(
	ctx context.Context,
	objs object.Reader,
	refs []bitmap.ReferenceTip,
	prefixes []string,
) ([]object.ID, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context is misuse")
	}
	if objs == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "config/repo.ResolvePreferredBitmapCommits",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(refs) == 0 || len(prefixes) == 0 {
		return nil, nil
	}
	authObjs := commitgraph.UnwrapAuthoritativeReader(objs)
	localCtx := promisor.WithoutFetch(ctx)

	var out []object.ID
	seen := make(map[object.ID]struct{})
	for _, ref := range refs {
		if err := localCtx.Err(); err != nil {
			return nil, err
		}
		if !ref.TargetID.IsSet() || ref.TargetID.IsNull() {
			continue
		}
		if !hasAnyStringPrefix(ref.Name, prefixes) {
			continue
		}
		obj, oErr := authObjs.Object(localCtx, ref.TargetID)
		if oErr != nil {
			if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
				continue
			}
			return nil, oErr
		}
		peeled, pErr := revision.PeelNonTag(localCtx, object.BindReader(obj, authObjs))
		if pErr != nil {
			if errors.Is(pErr, object.ErrNotFound) ||
				errors.Is(pErr, promisor.ErrPromised) ||
				errors.Is(pErr, revision.ErrGraphCycle) {
				continue
			}
			return nil, pErr
		}
		if peeled.Kind() != object.KindCommit {
			continue
		}
		cid := peeled.ID()
		if _, ok := seen[cid]; ok {
			continue
		}
		seen[cid] = struct{}{}
		out = append(out, cid)
	}
	return out, nil
}

// MarkPreferredBitmapCandidates returns a cloned slice of candidates with
// Preferred set to true on every candidate whose commit ID matches a peeled
// preferred commit resolved from refs under prefixes, preserving any Preferred
// flags already set on candidates.
func MarkPreferredBitmapCandidates(
	ctx context.Context,
	objs object.Reader,
	candidates []bitmap.CommitCandidate,
	refs []bitmap.ReferenceTip,
	prefixes []string,
) ([]bitmap.CommitCandidate, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context is misuse")
	}
	if objs == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "config/repo.MarkPreferredBitmapCandidates",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prefIDs, err := ResolvePreferredBitmapCommits(ctx, objs, refs, prefixes)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	out := slices.Clone(candidates)
	if len(prefIDs) == 0 {
		return out, nil
	}
	prefSet := make(map[object.ID]struct{}, len(prefIDs))
	for _, id := range prefIDs {
		prefSet[id] = struct{}{}
	}
	for i := range out {
		if _, ok := prefSet[out[i].ID]; ok {
			out[i].Preferred = true
		}
	}
	return out, nil
}

func hasAnyStringPrefix(s string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func parseEntryFloat64(e config.Entry) (float64, error) {
	if e.Valueless {
		return 0, &config.ConversionError{
			Key:       e.Key,
			Type:      "double",
			Valueless: true,
			Origin:    e.Origin,
			Detail:    "missing numeric value",
		}
	}
	raw := e.Value
	if raw == "" || strings.ContainsRune(raw, '_') || strings.TrimSpace(raw) != raw {
		return 0, &config.ConversionError{
			Key:    e.Key,
			Type:   "double",
			Value:  e.Value,
			Origin: e.Origin,
			Detail: fmt.Sprintf("invalid floating-point value %q", e.Value),
		}
	}

	factor := float64(1)
	numPart := raw
	switch raw[len(raw)-1] {
	case 'k', 'K':
		factor = 1024
		numPart = raw[:len(raw)-1]
	case 'm', 'M':
		factor = 1024 * 1024
		numPart = raw[:len(raw)-1]
	case 'g', 'G':
		factor = 1024 * 1024 * 1024
		numPart = raw[:len(raw)-1]
	}
	if numPart == "" {
		return 0, &config.ConversionError{
			Key:    e.Key,
			Type:   "double",
			Value:  e.Value,
			Origin: e.Origin,
			Detail: fmt.Sprintf("missing digits in floating-point value %q", e.Value),
		}
	}

	val, err := strconv.ParseFloat(numPart, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, &config.ConversionError{
			Key:    e.Key,
			Type:   "double",
			Value:  e.Value,
			Origin: e.Origin,
			Detail: fmt.Sprintf("invalid floating-point value %q", e.Value),
			Err:    err,
		}
	}
	scaled := val * factor
	if math.IsNaN(scaled) || math.IsInf(scaled, 0) {
		return 0, &config.ConversionError{
			Key:    e.Key,
			Type:   "double",
			Value:  e.Value,
			Origin: e.Origin,
			Detail: fmt.Sprintf("floating-point value %q out of range", e.Value),
		}
	}
	return scaled, nil
}
