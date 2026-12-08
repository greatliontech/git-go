package fsck

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/rules/attr"
)

// DefaultMaxGitmodulesBytes is the default byte-size ceiling (512 MiB) above
// which a `.gitmodules` blob emits [CheckGitmodulesLarge] without INI parsing.
const DefaultMaxGitmodulesBytes int64 = 512 * 1024 * 1024

// WorktreeTarget supplies the administrative reference and index capabilities
// for one main or linked worktree inspected by [Check].
type WorktreeTarget struct {
	ID         string
	IsMain     bool
	HeadRef    reference.Name
	References reference.Source
	Index      index.Reader
}

// Parts supplies explicit read-only domain capabilities to [Check] without
// coupling integrity checking to `.git` filesystem paths or repository assembly.
type Parts struct {
	Format           object.Format
	LocalObjects     object.Reader
	AlternateObjects []object.Reader
	References       reference.Source
	Worktrees        []WorktreeTarget
	Index            index.Reader
	Shallow          shallow.Source
	Promisor         promisor.Source
	PromisorActive   bool
}

// Options configures a read-only integrity check.
//
// All boolean and integer fields use plain scalar zero-means-false/zero
// semantics; use [DefaultOptions] for the standard full integrity check or
// [ConnectivityOnlyOptions] for connectivity-only traversal.
type Options struct {
	IncludeAlternates   bool
	ConnectivityOnly    bool
	CheckObjectIdentity bool
	CheckObjectContent  bool
	CheckPhysical       bool
	RequirePhysical     bool
	CheckConnectivity   bool

	CheckReferences bool
	ReferenceRoots  bool
	CheckHistory    bool
	HistoryRoots    bool
	CheckIndexes    bool
	IndexRoots      bool
	CacheRoots      bool

	CheckMultiPackIndex   bool
	RequireMultiPackIndex bool
	CheckCommitGraph      bool
	RequireCommitGraph    bool
	CheckBitmaps          bool
	RequireBitmaps        bool

	Strict                bool
	Overrides             map[check.ID]check.Severity
	CustomObjectRules     *objpolicy.Registry
	LargePathnameLimit    int64
	MaxGitmodulesBytes    int64
	MaxGitattributesBytes int64
	SkipIDs               []object.ID
	ExplicitRoots         []object.ID
	LikeGitEmptyRoots     bool

	EvaluateDangling  bool
	ReportDangling    bool
	ReportUnreachable bool
	NameObjects       bool
	ReportTags        bool
	ReportRoots       bool
}

// DefaultOptions returns the standard full integrity-check options selecting
// every check category, local and alternate object sources,
// reference/history/index reachability roots, and dangling-object reporting.
func DefaultOptions() Options {
	return Options{
		IncludeAlternates:     true,
		CheckObjectIdentity:   true,
		CheckObjectContent:    true,
		CheckPhysical:         true,
		CheckConnectivity:     true,
		CheckReferences:       true,
		ReferenceRoots:        true,
		CheckHistory:          true,
		HistoryRoots:          true,
		CheckIndexes:          true,
		IndexRoots:            true,
		CheckMultiPackIndex:   true,
		CheckCommitGraph:      true,
		CheckBitmaps:          true,
		LargePathnameLimit:    objpolicy.DefaultLargePathnameLimit,
		MaxGitmodulesBytes:    DefaultMaxGitmodulesBytes,
		MaxGitattributesBytes: attr.MaxAttrSourceSize,
		LikeGitEmptyRoots:     true,
		EvaluateDangling:      true,
		ReportDangling:        true,
	}
}

// ConnectivityOnlyOptions returns options for connectivity-only checking,
// omitting object identity, raw/contextual content, physical pack/loose, MIDX,
// and bitmap checks while retaining reachable link verification,
// reference/history/index checks, commit-graph verification, and dangling
// classification.
func ConnectivityOnlyOptions() Options {
	return Options{
		IncludeAlternates:     true,
		ConnectivityOnly:      true,
		CheckConnectivity:     true,
		CheckReferences:       true,
		ReferenceRoots:        true,
		CheckHistory:          true,
		HistoryRoots:          true,
		CheckIndexes:          true,
		IndexRoots:            true,
		CheckCommitGraph:      true,
		LargePathnameLimit:    objpolicy.DefaultLargePathnameLimit,
		MaxGitmodulesBytes:    DefaultMaxGitmodulesBytes,
		MaxGitattributesBytes: attr.MaxAttrSourceSize,
		LikeGitEmptyRoots:     true,
		EvaluateDangling:      true,
		ReportDangling:        true,
	}
}

// DefaultCheckObjectsOptions returns baseline [Options] for scoped object-set
// checking via [CheckObjects]: local and alternate object readers, object
// identity, raw and contextual `.gitmodules`/`.gitattributes` content checks,
// and outgoing link connectivity checks against the supplied reader.
func DefaultCheckObjectsOptions() Options {
	return Options{
		IncludeAlternates:     true,
		CheckObjectIdentity:   true,
		CheckObjectContent:    true,
		CheckConnectivity:     true,
		LargePathnameLimit:    objpolicy.DefaultLargePathnameLimit,
		MaxGitmodulesBytes:    DefaultMaxGitmodulesBytes,
		MaxGitattributesBytes: attr.MaxAttrSourceSize,
	}
}

type resolvedPolicies struct {
	unified    check.ResolvedPolicy
	objOptions objpolicy.Options
	objPolicy  objpolicy.ResolvedPolicy
	refPolicy  check.ResolvedPolicy
	metaPolicy check.ResolvedPolicy
	skipSet    map[object.ID]bool
	skipSorted []object.ID
	roots      []object.ID
}

// ValidateOptions validates opts for contradictory scope selections, negative
// limits, and invalid check overrides before any storage read.
func ValidateOptions(opts Options) error {
	_, err := resolveOptions(object.FormatUnset, opts)
	return err
}

func resolveOptions(expectedFormat object.Format, opts Options) (resolvedPolicies, error) {
	if opts.LargePathnameLimit < 0 {
		return resolvedPolicies{}, &InvalidOptionsError{
			Field:  "LargePathnameLimit",
			Check:  objpolicy.CheckLargePathname,
			Reason: fmt.Sprintf("must be non-negative (%d)", opts.LargePathnameLimit),
		}
	}
	if opts.MaxGitmodulesBytes < 0 {
		return resolvedPolicies{}, &InvalidOptionsError{
			Field:  "MaxGitmodulesBytes",
			Check:  CheckGitmodulesLarge,
			Reason: fmt.Sprintf("must be non-negative (%d)", opts.MaxGitmodulesBytes),
		}
	}
	if opts.MaxGitattributesBytes < 0 {
		return resolvedPolicies{}, &InvalidOptionsError{
			Field:  "MaxGitattributesBytes",
			Check:  CheckGitattributesLarge,
			Reason: fmt.Sprintf("must be non-negative (%d)", opts.MaxGitattributesBytes),
		}
	}

	if opts.ConnectivityOnly {
		if !opts.CheckConnectivity {
			return resolvedPolicies{}, &InvalidOptionsError{
				Field:  "ConnectivityOnly",
				Reason: "ConnectivityOnly requires CheckConnectivity",
			}
		}
		if opts.CheckObjectIdentity || opts.CheckObjectContent || opts.CheckPhysical || opts.RequirePhysical ||
			opts.CheckMultiPackIndex || opts.RequireMultiPackIndex || opts.CheckBitmaps || opts.RequireBitmaps {
			return resolvedPolicies{}, &InvalidOptionsError{
				Field:  "ConnectivityOnly",
				Reason: "ConnectivityOnly cannot be combined with object identity, content, physical, multi-pack-index, or bitmap checks",
			}
		}
	}

	if opts.RequirePhysical && !opts.CheckPhysical {
		return resolvedPolicies{}, &InvalidOptionsError{
			Field:  "RequirePhysical",
			Reason: "RequirePhysical requires CheckPhysical",
		}
	}
	if opts.RequireMultiPackIndex && !opts.CheckMultiPackIndex {
		return resolvedPolicies{}, &InvalidOptionsError{
			Field:  "RequireMultiPackIndex",
			Reason: "RequireMultiPackIndex requires CheckMultiPackIndex",
		}
	}
	if opts.RequireCommitGraph && !opts.CheckCommitGraph {
		return resolvedPolicies{}, &InvalidOptionsError{
			Field:  "RequireCommitGraph",
			Reason: "RequireCommitGraph requires CheckCommitGraph",
		}
	}
	if opts.RequireBitmaps && !opts.CheckBitmaps {
		return resolvedPolicies{}, &InvalidOptionsError{
			Field:  "RequireBitmaps",
			Reason: "RequireBitmaps requires CheckBitmaps",
		}
	}

	if !opts.CheckConnectivity {
		if opts.EvaluateDangling || opts.ReportDangling || opts.ReportUnreachable || opts.NameObjects ||
			len(opts.ExplicitRoots) > 0 || opts.CacheRoots {
			return resolvedPolicies{}, &InvalidOptionsError{
				Field:  "CheckConnectivity",
				Reason: "dangling, unreachable, object-naming, explicit-root, and cache-root options require CheckConnectivity",
			}
		}
	}
	if (opts.ReportTags || opts.ReportRoots) && !opts.CheckObjectContent && !opts.CheckConnectivity {
		return resolvedPolicies{}, &InvalidOptionsError{
			Field:  "ReportTags/ReportRoots",
			Reason: "tag and root-commit reporting require CheckObjectContent or CheckConnectivity",
		}
	}

	anyPhase := opts.CheckObjectIdentity || opts.CheckObjectContent || opts.CheckPhysical ||
		opts.CheckConnectivity || opts.CheckReferences || opts.CheckHistory || opts.CheckIndexes ||
		opts.CheckMultiPackIndex || opts.CheckCommitGraph || opts.CheckBitmaps
	if !anyPhase {
		return resolvedPolicies{}, &InvalidOptionsError{
			Field:  "Scope",
			Reason: "at least one check phase must be selected",
		}
	}

	var extraLookup func(check.ID) (check.Severity, bool)
	if opts.CustomObjectRules != nil {
		extraLookup = func(id check.ID) (check.Severity, bool) {
			if r, ok := opts.CustomObjectRules.LookupCustomRule(id); ok {
				return r.DefaultSeverity(), true
			}
			return "", false
		}
	}

	unified, err := check.Resolve(unifiedCatalog, check.Policy{
		Strict:    opts.Strict,
		Overrides: opts.Overrides,
	}, extraLookup)
	if err != nil {
		var inv *check.InvalidOptionsError
		if errors.As(err, &inv) && inv != nil {
			return resolvedPolicies{}, &InvalidOptionsError{
				Field:    "Overrides",
				Check:    inv.Check,
				Severity: inv.Severity,
				Reason:   inv.Detail,
				Cause:    err,
			}
		}
		return resolvedPolicies{}, &InvalidOptionsError{Field: "Overrides", Cause: err}
	}

	objOverrides := make(map[check.ID]check.Severity)
	refOverrides := make(map[check.ID]check.Severity)
	metaOverrides := make(map[check.ID]check.Severity)
	for id, sev := range opts.Overrides {
		if _, ok := objpolicy.Catalog().DefaultSeverity(id); ok {
			objOverrides[id] = sev
		} else if opts.CustomObjectRules != nil {
			if _, ok := opts.CustomObjectRules.LookupCustomRule(id); ok {
				objOverrides[id] = sev
			}
		}
		if _, ok := RefCatalog().DefaultSeverity(id); ok {
			refOverrides[id] = sev
		}
		if _, ok := metadataCatalog.DefaultSeverity(id); ok {
			metaOverrides[id] = sev
		}
	}

	objOpts := objpolicy.Options{
		Strict:             opts.Strict,
		Overrides:          objOverrides,
		LargePathnameLimit: opts.LargePathnameLimit,
		Registry:           opts.CustomObjectRules,
	}
	objPol, err := objpolicy.ResolveSeverityPolicy(objOpts)
	if err != nil {
		return resolvedPolicies{}, &InvalidOptionsError{Field: "Overrides", Cause: err}
	}
	refPol, err := ResolveRefPolicy(check.Policy{
		Strict:    opts.Strict,
		Overrides: refOverrides,
	})
	if err != nil {
		return resolvedPolicies{}, &InvalidOptionsError{Field: "Overrides", Cause: err}
	}
	metaPol, err := check.Resolve(metadataCatalog, check.Policy{
		Strict:    opts.Strict,
		Overrides: metaOverrides,
	}, nil)
	if err != nil {
		return resolvedPolicies{}, &InvalidOptionsError{Field: "Overrides", Cause: err}
	}

	inferredFmt := expectedFormat
	validateIDList := func(field string, ids []object.ID, allowNull bool) ([]object.ID, error) {
		if len(ids) == 0 {
			return nil, nil
		}
		for _, id := range ids {
			if !id.IsSet() || (!allowNull && id.IsNull()) || !id.Format().Valid() {
				reason := "object ID must be set and non-null"
				if allowNull {
					reason = "object ID must be set with a valid format"
				}
				return nil, &InvalidOptionsError{
					Field:  field,
					Reason: reason,
				}
			}
			if !inferredFmt.Valid() {
				inferredFmt = id.Format()
			} else if id.Format() != inferredFmt {
				return nil, &InvalidOptionsError{
					Field:  field,
					Reason: fmt.Sprintf("object ID format %s disagrees with %s", id.Format(), inferredFmt),
				}
			}
		}
		return object.NormalizeIDSet(ids), nil
	}

	skipSorted, err := validateIDList("SkipIDs", opts.SkipIDs, true)
	if err != nil {
		return resolvedPolicies{}, err
	}
	roots, err := validateIDList("ExplicitRoots", opts.ExplicitRoots, false)
	if err != nil {
		return resolvedPolicies{}, err
	}
	var skipSet map[object.ID]bool
	if len(skipSorted) > 0 {
		skipSet = make(map[object.ID]bool, len(skipSorted))
		for _, id := range skipSorted {
			skipSet[id] = true
		}
	}

	return resolvedPolicies{
		unified:    unified,
		objOptions: objOpts,
		objPolicy:  objPol,
		refPolicy:  refPol,
		metaPolicy: metaPol,
		skipSet:    skipSet,
		skipSorted: slices.Clone(skipSorted),
		roots:      roots,
	}, nil
}

// Clone returns an independent copy of o with cloned slices and maps.
func (o Options) Clone() Options {
	cp := o
	cp.Overrides = maps.Clone(o.Overrides)
	cp.SkipIDs = slices.Clone(o.SkipIDs)
	cp.ExplicitRoots = slices.Clone(o.ExplicitRoots)
	return cp
}
