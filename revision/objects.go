package revision

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// ExclusionMode selects the exclusion strength and boundary-tree marking mode
// of an object walk.
type ExclusionMode uint8

const (
	// ExclusionPlain (the zero value) uses native unaccelerated nearest
	// excluded-commit full tree marking.
	ExclusionPlain ExclusionMode = iota
	// ExclusionSparse groups boundary trees by path and descends only while a path
	// holds both excluded and non-excluded trees.
	ExclusionSparse
	// ExclusionExact returns the full positive reachable object set minus the full
	// excluded reachable object set before filtering, bounded by promised cuts.
	ExclusionExact
)

// Valid reports whether m is a recognized [ExclusionMode].
func (m ExclusionMode) Valid() bool {
	return m <= ExclusionExact
}

// String returns the human-readable name of m.
func (m ExclusionMode) String() string {
	switch m {
	case ExclusionPlain:
		return "plain"
	case ExclusionSparse:
		return "sparse"
	case ExclusionExact:
		return "exact"
	default:
		return fmt.Sprintf("ExclusionMode(%d)", uint8(m))
	}
}

// MissingPolicy selects how [WalkObjects] handles an absent non-promised object
// required by traversal.
//
// Every policy other than [MissingFail] suppresses promisor fetch-on-miss.
type MissingPolicy uint8

const (
	// MissingFail (the zero value) fails the walk on any absent non-promised
	// required object.
	MissingFail MissingPolicy = iota
	// MissingOmit omits absent non-promised trees, blobs, and tags as leaves and
	// cuts absent non-promised commits without failing the walk.
	MissingOmit
	// MissingReport behaves like MissingOmit and additionally records each
	// absent non-promised object once in ObjectWalkReport.MissingObjects.
	MissingReport
)

// Valid reports whether p is a recognized [MissingPolicy].
func (p MissingPolicy) Valid() bool {
	return p <= MissingReport
}

// String returns the human-readable name of p.
func (p MissingPolicy) String() string {
	switch p {
	case MissingFail:
		return "fail"
	case MissingOmit:
		return "omit"
	case MissingReport:
		return "report"
	default:
		return fmt.Sprintf("MissingPolicy(%d)", uint8(p))
	}
}

// ObjectPathMode controls first-accepted path emission and accelerator path
// requirements during [WalkObjects].
type ObjectPathMode uint8

const (
	// ObjectPathsOptional (the zero value) emits first-accepted paths on
	// path-bearing walks while permitting an [ObjectReachabilityAccelerator]
	// lacking paths to execute and set ObjectWalkReport.PathsUnavailable.
	ObjectPathsOptional ObjectPathMode = iota
	// ObjectPathsRequired requires first-accepted paths, bypassing any accelerator
	// that cannot supply them.
	ObjectPathsRequired
	// ObjectPathsNone omits paths from yielded ObjectWalkEntry values.
	ObjectPathsNone
)

// Valid reports whether m is a recognized [ObjectPathMode].
func (m ObjectPathMode) Valid() bool {
	return m <= ObjectPathsNone
}

// String returns the human-readable name of m.
func (m ObjectPathMode) String() string {
	switch m {
	case ObjectPathsOptional:
		return "optional"
	case ObjectPathsRequired:
		return "required"
	case ObjectPathsNone:
		return "none"
	default:
		return fmt.Sprintf("ObjectPathMode(%d)", uint8(m))
	}
}

// ExplicitRoot names one explicit object root (positive or excluded) supplied
// directly to [WalkObjects] alongside the commit walk.
type ExplicitRoot struct {
	id              object.ID
	obj             object.Object
	expectedKind    object.Kind
	hasExpectedKind bool
	path            string
	hasPath         bool
	excluded        bool
	_               [0]func()
}

// ExplicitIDRoot constructs a positive [ExplicitRoot] for id without an
// expected object kind or path.
func ExplicitIDRoot(id object.ID) ExplicitRoot {
	return ExplicitRoot{id: id}
}

// ExplicitObjectRoot constructs a positive [ExplicitRoot] from an already-bound
// or in-memory [object.Object]. Trees receive the empty root path ""; commits
// and blobs carry no path; tags use their internal tag name unless constructed
// via [ExplicitNamedTagRoot].
func ExplicitObjectRoot(obj object.Object) ExplicitRoot {
	if obj == nil {
		return ExplicitRoot{}
	}
	r := ExplicitRoot{
		id:              obj.ID(),
		obj:             obj,
		expectedKind:    obj.Kind(),
		hasExpectedKind: true,
	}
	if obj.Kind() == object.KindTree {
		r.hasPath = true
		r.path = ""
	}
	return r
}

// ExplicitTreePathRoot constructs a positive tree [ExplicitRoot] carrying path
// ("" for a root tree such as HEAD^{tree}, or "d" for HEAD:d).
func ExplicitTreePathRoot(id object.ID, path string) ExplicitRoot {
	return ExplicitRoot{
		id:              id,
		expectedKind:    object.KindTree,
		hasExpectedKind: true,
		path:            path,
		hasPath:         true,
	}
}

// ExplicitPathRoot constructs a positive [ExplicitRoot] for id with an expected
// object kind and path (for example HEAD:file or an entry from
// [github.com/greatliontech/git-go/index.CollectObjectRoots]).
func ExplicitPathRoot(id object.ID, expectedKind object.Kind, path string) ExplicitRoot {
	return ExplicitRoot{
		id:              id,
		expectedKind:    expectedKind,
		hasExpectedKind: true,
		path:            path,
		hasPath:         true,
	}
}

// ExplicitNamedTagRoot constructs a positive tag [ExplicitRoot] carrying the
// supplied tag root name.
func ExplicitNamedTagRoot(id object.ID, name string) ExplicitRoot {
	return ExplicitRoot{
		id:              id,
		expectedKind:    object.KindTag,
		hasExpectedKind: true,
		path:            name,
		hasPath:         true,
	}
}

// WithExcluded returns a copy of r with its excluded flag set to excluded.
func (r ExplicitRoot) WithExcluded(excluded bool) ExplicitRoot {
	r.excluded = excluded
	return r
}

// ID returns the root's object ID.
func (r ExplicitRoot) ID() object.ID {
	if r.obj != nil {
		return r.obj.ID()
	}
	return r.id
}

// Object returns the directly supplied [object.Object], if any.
func (r ExplicitRoot) Object() (object.Object, bool) {
	if r.obj == nil {
		return nil, false
	}
	return r.obj, true
}

// ExpectedKind returns the expected [object.Kind] of the root when known.
func (r ExplicitRoot) ExpectedKind() (object.Kind, bool) {
	if !r.hasExpectedKind {
		return 0, false
	}
	return r.expectedKind, true
}

// Path returns the explicit path or tag name associated with r when present.
func (r ExplicitRoot) Path() (string, bool) {
	if !r.hasPath {
		return "", false
	}
	return r.path, true
}

// Excluded reports whether r is an excluded (negative) object root.
func (r ExplicitRoot) Excluded() bool {
	return r.excluded
}

// HistorySource combines the narrow reference-history listing and reading
// capabilities consumed by [CollectHistoryRoots].
type HistorySource interface {
	reflog.Reader
	reflog.Lister
}

// OmittedHistoryRoot records a pruned or absent object ID encountered in a
// [HistorySource] and skipped by [CollectHistoryRoots].
type OmittedHistoryRoot struct {
	SourceIndex int
	Reference   reference.Name
	ID          object.ID
}

// CollectHistoryRoots collects every non-null, locally held old and new
// [object.ID] across all supplied reference-history sources (such as a
// repository's main reference store and zero or more linked-worktree reference
// stores), reading each object from objs and returning structured notices for
// pruned or absent IDs without failing.
func CollectHistoryRoots(
	ctx context.Context,
	objs object.Reader,
	sources ...HistorySource,
) ([]ExplicitRoot, []OmittedHistoryRoot, error) {
	assertContext(ctx)
	if objs == nil {
		return nil, nil, &object.InvalidLookupArgumentError{}
	}
	var expectedFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format() != object.FormatUnset {
		expectedFmt = f.Format()
		if !expectedFmt.Valid() {
			return nil, nil, &object.InvalidIDError{Format: expectedFmt}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	localCtx := promisor.WithoutFetch(ctx)
	resolvedByID := make(map[object.ID]object.Object)
	absentByID := make(map[object.ID]bool)
	seenRoot := make(map[object.ID]struct{})

	var (
		roots   []ExplicitRoot
		notices []OmittedHistoryRoot
	)

	visitID := func(srcIdx int, refName reference.Name, id object.ID) error {
		if !id.IsSet() || id.IsNull() {
			return nil
		}
		if expectedFmt.Valid() && id.Format() != expectedFmt {
			return &object.FormatMismatchError{Expected: expectedFmt, Actual: id.Format(), ID: id}
		}
		if absentByID[id] {
			notices = append(notices, OmittedHistoryRoot{
				SourceIndex: srcIdx,
				Reference:   refName,
				ID:          id,
			})
			return nil
		}
		obj, ok := resolvedByID[id]
		if !ok {
			if err := localCtx.Err(); err != nil {
				return err
			}
			var err error
			obj, err = objs.Object(localCtx, id)
			if err != nil {
				if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
					absentByID[id] = true
					notices = append(notices, OmittedHistoryRoot{
						SourceIndex: srcIdx,
						Reference:   refName,
						ID:          id,
					})
					return nil
				}
				return object.AttachSourceErrorID(id, err)
			}
			resolvedByID[id] = obj
		}
		if _, dup := seenRoot[id]; !dup {
			seenRoot[id] = struct{}{}
			roots = append(roots, ExplicitObjectRoot(obj))
		}
		return nil
	}

	for srcIdx, src := range sources {
		if src == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		names, err := src.HistoryNames(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			entries, err := src.History(ctx, name)
			if err != nil {
				return nil, nil, err
			}
			// Process history entries oldest-to-newest.
			for i := len(entries) - 1; i >= 0; i-- {
				e := entries[i]
				if err := visitID(srcIdx, name, e.OldID); err != nil {
					return nil, nil, err
				}
				if err := visitID(srcIdx, name, e.NewID); err != nil {
					return nil, nil, err
				}
			}
		}
	}

	return roots, notices, nil
}

// ObjectAccelerationRequest supplies validated commit-walk and root inputs to
// an optional [ObjectReachabilityAccelerator].
type ObjectAccelerationRequest struct {
	Objects           object.Reader
	Format            object.Format
	SelectedCommits   []object.Commit
	Commits           WalkDefinition
	ExplicitRoots     []ExplicitRoot
	Options           ObjectWalkOptions
	Shallow           bool
	PromisedCuts      []PromisedCut
	MissingCommitCuts []PromisedCut
}

// ObjectAccelerationReport carries post-run diagnostics produced by an
// [ObjectAccelerationPlan].
type ObjectAccelerationReport struct {
	PromisedLeaves []PromisedLeaf
	Omitted        []object.ID
	MissingObjects []MissingObjectRecord
}

// ObjectAccelerationPlan executes a validated reachability shortcut once
// [WalkObjects] confirms path compatibility.
type ObjectAccelerationPlan struct {
	PathsAvailable bool
	// UniqueIDs reports that Run is guaranteed to emit each distinct object ID at
	// most once, allowing [WalkObjects] to skip maintaining a duplicate-ID set
	// when omitted-object reporting is inactive.
	UniqueIDs bool
	Run       func(ctx context.Context, emit func(ObjectWalkEntry) error) (ObjectAccelerationReport, error)
}

// ObjectReachabilityAccelerator is an optional single-method capability for
// accelerating object reachability (such as pack/MIDX bitmap indices) without
// making bitmap metadata a requirement of [object.Reader].
//
// Returning ok == false and err == nil causes [WalkObjects] to fall back to
// ordinary path-bearing traversal.
type ObjectReachabilityAccelerator interface {
	AccelerateObjectWalk(ctx context.Context, req ObjectAccelerationRequest) (plan ObjectAccelerationPlan, ok bool, err error)
}

// PreWalkObjectAccelerator is an optional single-method capability implemented
// by [ObjectReachabilityAccelerator] values that can evaluate commit Starts and
// Excludes directly before [WalkObjects] traverses the commit graph. Returning
// ok == false and err == nil defers to ordinary commit-walk evaluation followed
// by [ObjectReachabilityAccelerator.AccelerateObjectWalk].
type PreWalkObjectAccelerator interface {
	AccelerateObjectWalkPreWalk(ctx context.Context, req ObjectAccelerationRequest) (plan ObjectAccelerationPlan, ok bool, err error)
}

// ObjectReachabilityAcceleratorFunc adapts an ordinary function to
// [ObjectReachabilityAccelerator].
type ObjectReachabilityAcceleratorFunc func(ctx context.Context, req ObjectAccelerationRequest) (ObjectAccelerationPlan, bool, error)

// AccelerateObjectWalk implements [ObjectReachabilityAccelerator].
func (f ObjectReachabilityAcceleratorFunc) AccelerateObjectWalk(ctx context.Context, req ObjectAccelerationRequest) (ObjectAccelerationPlan, bool, error) {
	if f == nil {
		return ObjectAccelerationPlan{}, false, nil
	}
	return f(ctx, req)
}

// ObjectWalkOptions configures [WalkObjects] using plain scalar and narrow
// capability fields whose zero values select default unfiltered,
// fail-on-missing, plain-exclusion, path-bearing behavior.
type ObjectWalkOptions struct {
	Filter                ObjectFilter
	FilterProvidedObjects bool
	Exclusion             ExclusionMode
	MissingPolicy         MissingPolicy
	MaxTreeDepth          opt.Val[int]
	PathMode              ObjectPathMode
	ReportOmitted         bool
	Accelerator           ObjectReachabilityAccelerator
	SparsePatternParser   pattern.PathPatternParser
}

// DefaultObjectWalkOptions returns [ObjectWalkOptions] with default settings.
func DefaultObjectWalkOptions() ObjectWalkOptions {
	return ObjectWalkOptions{}
}

// ObjectWalkDefinition bundles the commit-walk definition, optional explicit
// object roots, and [ObjectWalkOptions] for [WalkObjects].
type ObjectWalkDefinition struct {
	Commits WalkDefinition
	Roots   []ExplicitRoot
	Options ObjectWalkOptions
}

// ObjectWalkEntry represents one distinct object yielded by [WalkObjects].
type ObjectWalkEntry struct {
	ID      object.ID
	Kind    object.Kind
	Path    string
	HasPath bool
}

// PromisedLeaf records an absent promised non-commit object (tree, blob, or
// tag) encountered during [WalkObjects].
type PromisedLeaf struct {
	ID              object.ID
	ExpectedKind    object.Kind
	HasExpectedKind bool
	Path            string
	HasPath         bool
	// Unclassified is true when available type, path, depth, or size evidence
	// could not decide the active filter for this promised object.
	Unclassified bool
}

// MissingObjectRecord describes one absent non-promised object encountered and
// recorded under [MissingReport].
type MissingObjectRecord struct {
	ID              object.ID
	ExpectedKind    object.Kind
	HasExpectedKind bool
	Path            string
	HasPath         bool
}

// ObjectWalkReport summarizes shallow/promised/missing commit cuts, absent
// promised leaves, filter-omitted IDs, policy-reported missing objects, and
// accelerator path availability for a completed [WalkObjects] call.
type ObjectWalkReport struct {
	Shallow           bool
	PathsUnavailable  bool
	PromisedCuts      []PromisedCut
	MissingCommitCuts []PromisedCut
	PromisedLeaves    []PromisedLeaf
	Omitted           []object.ID
	MissingObjects    []MissingObjectRecord
}

// ValidateObjectWalkOptions validates standalone option invariants on opts
// ahead of object/commit checks and cancellation.
func ValidateObjectWalkOptions(opts ObjectWalkOptions) error {
	if err := validateObjectFilterValue(opts.Filter); err != nil {
		return err
	}
	if !opts.Exclusion.Valid() {
		return &InvalidWalkOptionsError{Option: "Exclusion", Reason: "unknown object exclusion mode"}
	}
	if !opts.MissingPolicy.Valid() {
		return &InvalidWalkOptionsError{Option: "MissingPolicy", Reason: "unknown missing object policy"}
	}
	if !opts.PathMode.Valid() {
		return &InvalidWalkOptionsError{Option: "PathMode", Reason: "unknown object path mode"}
	}
	if depth, ok := opts.MaxTreeDepth.Get(); ok && depth < 0 {
		return &InvalidWalkOptionsError{Option: "MaxTreeDepth", Reason: "negative maximum tree depth"}
	}
	return nil
}

// ValidateObjectWalkDefinition validates def ahead of object/ID format checks,
// cancellation, and repository reads.
func ValidateObjectWalkDefinition(def ObjectWalkDefinition) error {
	if err := ValidateObjectWalkOptions(def.Options); err != nil {
		return err
	}
	return ValidateWalkDefinition(def.Commits)
}

func validateExplicitRootArg(r ExplicitRoot, expectedFmt *object.Format) error {
	if r.obj != nil {
		oFmt := r.obj.Format()
		id := r.obj.ID()
		if !oFmt.Valid() {
			return &object.InvalidIDError{Format: oFmt}
		}
		if id.IsSet() && id.Format() != oFmt {
			return &object.FormatMismatchError{Expected: oFmt, Actual: id.Format(), ID: id}
		}
		if expectedFmt != nil {
			if !expectedFmt.Valid() {
				*expectedFmt = oFmt
			} else if oFmt != *expectedFmt {
				return &object.FormatMismatchError{Expected: *expectedFmt, Actual: oFmt, ID: id}
			}
		}
		if !id.IsSet() || id.IsNull() {
			return &object.InvalidLookupArgumentError{ID: id}
		}
		if err := object.ValidateKind(r.obj.Kind()); err != nil {
			return err
		}
		return nil
	}

	idFmt := r.id.Format()
	if !r.id.IsSet() {
		return &object.InvalidLookupArgumentError{ID: r.id}
	}
	if !idFmt.Valid() {
		return &object.InvalidIDError{Format: idFmt}
	}
	if expectedFmt != nil {
		if !expectedFmt.Valid() {
			*expectedFmt = idFmt
		} else if idFmt != *expectedFmt {
			return &object.FormatMismatchError{Expected: *expectedFmt, Actual: idFmt, ID: r.id}
		}
	}
	if r.id.IsNull() {
		return &object.InvalidLookupArgumentError{ID: r.id}
	}
	if r.hasExpectedKind {
		if err := object.ValidateKind(r.expectedKind); err != nil {
			return err
		}
	}
	return nil
}

// CollectObjects executes [WalkObjects] and collects all yielded entries.
func CollectObjects(ctx context.Context, objs object.Reader, def ObjectWalkDefinition) ([]ObjectWalkEntry, ObjectWalkReport, error) {
	var entries []ObjectWalkEntry
	rep, err := WalkObjects(ctx, objs, def, func(entry ObjectWalkEntry) error {
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		return nil, ObjectWalkReport{}, err
	}
	return entries, rep, nil
}

// WalkObjectsSeq adapts [WalkObjects] into an [iter.Seq2] iterator paired with
// a report accessor returning the completed [ObjectWalkReport] (or zero if
// iteration stopped early or failed).
func WalkObjectsSeq(ctx context.Context, objs object.Reader, def ObjectWalkDefinition) (iter.Seq2[ObjectWalkEntry, error], func() ObjectWalkReport) {
	assertContext(ctx)
	var finalRep ObjectWalkReport
	seq := func(yield func(ObjectWalkEntry, error) bool) {
		finalRep = ObjectWalkReport{}
		var errStopEarly = errorKindStopIter{}
		rep, err := WalkObjects(ctx, objs, def, func(entry ObjectWalkEntry) error {
			if !yield(entry, nil) {
				return errStopEarly
			}
			return nil
		})
		if err != nil {
			if _, stopped := err.(errorKindStopIter); stopped {
				return
			}
			yield(ObjectWalkEntry{}, err)
			return
		}
		finalRep = rep
	}
	return seq, func() ObjectWalkReport { return finalRep }
}

type pendingObjectItem struct {
	id        object.ID
	kind      object.Kind
	path      string
	hasPath   bool
	userGiven bool
}

// WalkObjects executes the object walk described by def over objs, invoking fn
// at most once per accepted object ID in traversal order and returning an
// [ObjectWalkReport] on completion.
func WalkObjects(
	ctx context.Context,
	objs object.Reader,
	def ObjectWalkDefinition,
	fn func(ObjectWalkEntry) error,
) (ObjectWalkReport, error) {
	assertContext(ctx)
	if fn == nil {
		panic("revision: nil callback in WalkObjects is misuse")
	}
	ctx = shallow.WithQueryCache(ctx)

	// 1. Validate options and filter syntax/values ahead of object/ID checks and
	// cancellation.
	if err := ValidateObjectWalkDefinition(def); err != nil {
		return ObjectWalkReport{}, err
	}
	if objs == nil {
		return ObjectWalkReport{}, &object.InvalidLookupArgumentError{}
	}

	// 2. Validate object source format, commit arguments, filter blob ID format,
	// and explicit roots ahead of cancellation.
	var expectedFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format() != object.FormatUnset {
		expectedFmt = f.Format()
		if !expectedFmt.Valid() {
			return ObjectWalkReport{}, &object.InvalidIDError{Format: expectedFmt}
		}
	}
	commitFmt, err := validateWalkCommits(def.Commits)
	if err != nil {
		return ObjectWalkReport{}, err
	}
	if commitFmt.Valid() {
		if !expectedFmt.Valid() {
			expectedFmt = commitFmt
		} else if commitFmt != expectedFmt {
			return ObjectWalkReport{}, &object.FormatMismatchError{Expected: expectedFmt, Actual: commitFmt}
		}
	}
	if err := checkFilterFormat(def.Options.Filter, &expectedFmt); err != nil {
		return ObjectWalkReport{}, err
	}
	for _, r := range def.Roots {
		if err := validateExplicitRootArg(r, &expectedFmt); err != nil {
			return ObjectWalkReport{}, err
		}
	}
	if filterRequiresSparseParser(def.Options.Filter) && isNilSparsePatternParser(def.Options.SparsePatternParser) {
		return ObjectWalkReport{}, &object.CapabilityUnavailableError{
			Capability:         "sparse-pattern-parser",
			Subject:            "ObjectWalkOptions.SparsePatternParser",
			RequestedSemantics: "non-cone sparse-checkout pattern parsing for FilterKindSparseBlob",
		}
	}

	// 3. Check cancellation before any repository reads or callbacks.
	if err := ctx.Err(); err != nil {
		return ObjectWalkReport{}, err
	}

	opts := def.Options
	if opts.MissingPolicy != MissingFail {
		ctx = promisor.WithoutFetch(ctx)
	}

	// Discover any locally absent promised IDs advertised by promisor sources so
	// filters that avoid blob/tree content reads (such as blob:none or tree:0)
	// still report encountered promised leaves without fetching or reading payloads.
	knownPromised, err := promisor.PromisedIDMap(ctx, objs)
	if err != nil {
		return ObjectWalkReport{}, err
	}
	hasPromisorChecker, err := detectPromisorCheckerCap(ctx, objs, 0)
	if err != nil {
		return ObjectWalkReport{}, err
	}

	tracker := newGraphTracker()
	tracker.allowMissingCommitCuts = opts.MissingPolicy != MissingFail

	objsChainInfo, err := inspectReaderChain(ctx, objs)
	if err != nil {
		return ObjectWalkReport{}, err
	}
	if objsChainInfo.shallow {
		tracker.shallow = true
	}

	promisedLeavesMap := make(map[object.ID]PromisedLeaf)
	var promisedLeavesOrder []object.ID
	recordPromisedLeaf := func(id object.ID, expected object.Kind, hasExpected bool, path string, hasPath bool, unclassified bool) {
		if existing, ok := promisedLeavesMap[id]; ok {
			updated := false
			if !unclassified && existing.Unclassified {
				existing.Unclassified = false
				updated = true
			}
			if !existing.HasPath && hasPath {
				existing.Path = path
				existing.HasPath = true
				updated = true
			}
			if !existing.HasExpectedKind && hasExpected {
				existing.ExpectedKind = expected
				existing.HasExpectedKind = true
				updated = true
			}
			if updated {
				promisedLeavesMap[id] = existing
			}
			return
		}
		promisedLeavesOrder = append(promisedLeavesOrder, id)
		promisedLeavesMap[id] = PromisedLeaf{
			ID:              id,
			ExpectedKind:    expected,
			HasExpectedKind: hasExpected,
			Path:            path,
			HasPath:         hasPath,
			Unclassified:    unclassified,
		}
	}

	missingObjectsMap := make(map[object.ID]MissingObjectRecord)
	var missingObjectsOrder []object.ID
	recordMissingObject := func(id object.ID, expected object.Kind, hasExpected bool, path string, hasPath bool) {
		if opts.MissingPolicy != MissingReport {
			return
		}
		if _, exists := missingObjectsMap[id]; exists {
			return
		}
		missingObjectsOrder = append(missingObjectsOrder, id)
		missingObjectsMap[id] = MissingObjectRecord{
			ID:              id,
			ExpectedKind:    expected,
			HasExpectedKind: hasExpected,
			Path:            path,
			HasPath:         hasPath,
		}
	}

	// Build per-walk filter runtime (validating sparse:oid blob type & size on
	// objs before traversal).
	filterRT, err := newFilterRuntime(ctx, objs, opts.Filter, opts.ReportOmitted, opts.SparsePatternParser)
	if err != nil {
		return ObjectWalkReport{}, err
	}

	// Resolve explicit roots, peeling tags (with cycle detection) and routing
	// commit roots into the commit walk while preserving explicit pending order for
	// tags, trees, and blobs.
	walkDef := def.Commits
	walkDef.Starts = slices.Clone(def.Commits.Starts)
	walkDef.Excludes = slices.Clone(def.Commits.Excludes)

	userGivenCommits := make(map[object.ID]bool, len(walkDef.Starts)+len(def.Roots)+2)
	if !opts.FilterProvidedObjects {
		for _, c := range walkDef.Starts {
			userGivenCommits[c.ID()] = true
		}
		if walkDef.Symmetric != nil {
			userGivenCommits[walkDef.Symmetric.Left.ID()] = true
			userGivenCommits[walkDef.Symmetric.Right.ID()] = true
		}
	}

	var (
		explicitPending          []pendingObjectItem
		excludedExplicitTreeIDs  []object.ID
		uninterestingNonCommits  = make(map[object.ID]struct{})
		excludedExplicitBlobRoot = make(map[object.ID]struct{})
	)

	for _, r := range def.Roots {
		if err := ctx.Err(); err != nil {
			return ObjectWalkReport{}, err
		}
		if r.obj == nil && !r.excluded && r.hasExpectedKind && (r.expectedKind == object.KindTree || r.expectedKind == object.KindBlob) {
			if r.expectedKind == object.KindTree {
				tPath := ""
				if r.hasPath {
					tPath = r.path
				}
				explicitPending = append(explicitPending, pendingObjectItem{
					id:        r.id,
					kind:      object.KindTree,
					path:      tPath,
					hasPath:   true,
					userGiven: !opts.FilterProvidedObjects,
				})
			} else {
				explicitPending = append(explicitPending, pendingObjectItem{
					id:        r.id,
					kind:      object.KindBlob,
					path:      r.path,
					hasPath:   r.hasPath && r.path != "",
					userGiven: !opts.FilterProvidedObjects,
				})
			}
			continue
		}

		var obj object.Object
		if r.obj != nil {
			obj = object.BindReader(r.obj, objs)
		} else {
			loaded, lErr := objs.Object(ctx, r.id)
			if lErr != nil {
				if errors.Is(lErr, context.Canceled) || errors.Is(lErr, context.DeadlineExceeded) {
					return ObjectWalkReport{}, lErr
				}
				if pid, ok := isPromisedErr(lErr, r.id); ok && pid == r.id {
					if r.hasExpectedKind && r.expectedKind == object.KindCommit {
						tracker.recordPromised(r.id, !r.excluded, r.excluded)
					} else {
						unclass := isAbsentRootUnclassified(opts, r)
						recordPromisedLeaf(r.id, r.expectedKind, r.hasExpectedKind, r.path, r.hasPath && !r.excluded, unclass)
					}
					continue
				}
				if opts.MissingPolicy != MissingFail && errors.Is(lErr, object.ErrNotFound) {
					if r.hasExpectedKind && r.expectedKind == object.KindCommit {
						tracker.recordMissingCommitCut(r.id, !r.excluded, r.excluded)
					}
					recordMissingObject(r.id, r.expectedKind, r.hasExpectedKind, r.path, r.hasPath && !r.excluded)
					continue
				}
				return ObjectWalkReport{}, object.AttachSourceErrorID(r.id, lErr)
			}
			if r.hasExpectedKind && loaded.Kind() != r.expectedKind {
				return ObjectWalkReport{}, &object.UnexpectedObjectTypeError{
					ID:       r.id,
					Expected: r.expectedKind,
					Actual:   loaded.Kind(),
				}
			}
			obj = loaded
		}

		if !expectedFmt.Valid() {
			expectedFmt = obj.Format()
		}

		// Peel tag chains with cycle detection.
		outermostTag := true
		rootHasPath := r.hasPath
		rootPath := r.path
		var peelChain []object.ID
		var peelIndex map[object.ID]int
		peeledStopped := false

		for obj.Kind() == object.KindTag {
			if err := ctx.Err(); err != nil {
				return ObjectWalkReport{}, err
			}
			tid := obj.ID()
			if peelIndex == nil {
				peelIndex = make(map[object.ID]int, 4)
			}
			if prevIdx, seen := peelIndex[tid]; seen {
				return ObjectWalkReport{}, &GraphCycleError{Cycle: canonicalSimpleCycle(peelChain[prevIdx:])}
			}
			peelIndex[tid] = len(peelChain)
			peelChain = append(peelChain, tid)

			tagObj := obj.(object.Tag)
			var (
				tagName    string
				targetLink object.Object
				tagReadErr error
			)
			if outermostTag && rootHasPath {
				tagName = rootPath
			} else {
				tagName, tagReadErr = tagObj.Name(ctx)
			}
			if tagReadErr == nil {
				targetLink, tagReadErr = tagObj.Target(ctx)
			}
			if tagReadErr != nil {
				if errors.Is(tagReadErr, context.Canceled) || errors.Is(tagReadErr, context.DeadlineExceeded) {
					return ObjectWalkReport{}, tagReadErr
				}
				hasTagPath := outermostTag && rootHasPath && !r.excluded
				repTagPath := ""
				if hasTagPath {
					repTagPath = rootPath
				}
				if pid, ok := isPromisedErr(tagReadErr, tid); ok && pid == tid {
					unclass := isAbsentKindUnclassified(opts, object.KindTag, r.excluded || !opts.FilterProvidedObjects)
					recordPromisedLeaf(tid, object.KindTag, true, repTagPath, hasTagPath, unclass)
					peeledStopped = true
					break
				}
				if opts.MissingPolicy != MissingFail && errors.Is(tagReadErr, object.ErrNotFound) {
					recordMissingObject(tid, object.KindTag, true, repTagPath, hasTagPath)
					peeledStopped = true
					break
				}
				return ObjectWalkReport{}, object.AttachSourceErrorID(tid, tagReadErr)
			}

			if r.excluded {
				uninterestingNonCommits[tid] = struct{}{}
			} else {
				explicitPending = append(explicitPending, pendingObjectItem{
					id:        tid,
					kind:      object.KindTag,
					path:      tagName,
					hasPath:   true,
					userGiven: !opts.FilterProvidedObjects,
				})
			}

			targetID := targetLink.ID()
			targetKind := targetLink.Kind()

			if !r.excluded && (targetKind == object.KindTree || targetKind == object.KindBlob) {
				explicitPending = append(explicitPending, pendingObjectItem{
					id:        targetID,
					kind:      targetKind,
					path:      "",
					hasPath:   targetKind == object.KindTree,
					userGiven: !opts.FilterProvidedObjects,
				})
				peeledStopped = true
				break
			}

			nextObj, nErr := objs.Object(ctx, targetID)
			if nErr != nil {
				if errors.Is(nErr, context.Canceled) || errors.Is(nErr, context.DeadlineExceeded) {
					return ObjectWalkReport{}, nErr
				}
				if pid, ok := isPromisedErr(nErr, targetID); ok && pid == targetID {
					if targetKind == object.KindCommit {
						tracker.recordPromised(targetID, !r.excluded, r.excluded)
					} else {
						unclass := isAbsentKindUnclassified(opts, targetKind, r.excluded || !opts.FilterProvidedObjects)
						recordPromisedLeaf(targetID, targetKind, true, "", false, unclass)
					}
					peeledStopped = true
					break
				}
				if opts.MissingPolicy != MissingFail && errors.Is(nErr, object.ErrNotFound) {
					if targetKind == object.KindCommit {
						tracker.recordMissingCommitCut(targetID, !r.excluded, r.excluded)
					}
					recordMissingObject(targetID, targetKind, true, "", false)
					peeledStopped = true
					break
				}
				return ObjectWalkReport{}, object.AttachSourceErrorID(targetID, nErr)
			}
			if nextObj.Kind() != targetKind {
				return ObjectWalkReport{}, &object.UnexpectedObjectTypeError{
					ID:       targetID,
					Expected: targetKind,
					Actual:   nextObj.Kind(),
				}
			}

			obj = nextObj
			outermostTag = false
			// Do not propagate tag's name as a filesystem path onto peeled target.
			rootHasPath = false
			rootPath = ""
		}

		if peeledStopped {
			continue
		}

		switch obj.Kind() {
		case object.KindCommit:
			c := object.BindReader(obj, objs).(object.Commit)
			if r.excluded {
				walkDef.Excludes = append(walkDef.Excludes, c)
			} else {
				walkDef.Starts = append(walkDef.Starts, c)
				if !opts.FilterProvidedObjects {
					userGivenCommits[c.ID()] = true
				}
			}
		case object.KindTree:
			if r.excluded {
				uninterestingNonCommits[obj.ID()] = struct{}{}
				excludedExplicitTreeIDs = append(excludedExplicitTreeIDs, obj.ID())
			} else {
				tPath := ""
				if rootHasPath {
					tPath = rootPath
				}
				explicitPending = append(explicitPending, pendingObjectItem{
					id:        obj.ID(),
					kind:      object.KindTree,
					path:      tPath,
					hasPath:   true,
					userGiven: !opts.FilterProvidedObjects,
				})
			}
		case object.KindBlob:
			if r.excluded {
				uninterestingNonCommits[obj.ID()] = struct{}{}
				excludedExplicitBlobRoot[obj.ID()] = struct{}{}
			} else {
				explicitPending = append(explicitPending, pendingObjectItem{
					id:        obj.ID(),
					kind:      object.KindBlob,
					path:      rootPath,
					hasPath:   rootHasPath && rootPath != "",
					userGiven: !opts.FilterProvidedObjects,
				})
			}
		}
	}

	effectiveAccel := opts.Accelerator
	if af, ok := effectiveAccel.(ObjectReachabilityAcceleratorFunc); ok && af == nil {
		effectiveAccel = nil
	}
	if effectiveAccel == nil && objsChainInfo != nil {
		effectiveAccel = objsChainInfo.objAccel
	}

	// Pre-walk bitmap shortcut: when an eligible PreWalkObjectAccelerator can
	// evaluate walkDef.Starts and walkDef.Excludes directly under OrderDefault
	// without reversing or requiring object paths, skip traversing the commit DAG.
	if preAccel, ok := effectiveAccel.(PreWalkObjectAccelerator); ok &&
		opts.PathMode != ObjectPathsRequired &&
		walkDef.Options.Order == OrderDefault &&
		!walkDef.Options.Reverse &&
		walkDef.Symmetric == nil &&
		walkDef.Reflog == nil &&
		canAttemptObjectAccelerator(objsChainInfo, tracker) {
		preReq := ObjectAccelerationRequest{
			Objects:           objs,
			Format:            expectedFmt,
			Commits:           cloneWalkDefinition(walkDef),
			ExplicitRoots:     slices.Clone(def.Roots),
			Options:           opts,
			Shallow:           tracker.shallow,
			PromisedCuts:      tracker.promisedCuts(),
			MissingCommitCuts: tracker.missingCommitCuts(),
		}
		plan, preOK, pErr := preAccel.AccelerateObjectWalkPreWalk(ctx, preReq)
		if pErr != nil {
			return ObjectWalkReport{}, pErr
		}
		if preOK && (opts.PathMode != ObjectPathsRequired || plan.PathsAvailable) && plan.Run != nil {
			pathsUnavailable := !plan.PathsAvailable && opts.PathMode != ObjectPathsNone
			var emittedIDs map[object.ID]struct{}
			trackEmitted := !plan.UniqueIDs || opts.ReportOmitted
			if trackEmitted {
				emittedIDs = make(map[object.ID]struct{})
			}
			var callbackStopped bool
			accelRep, runErr := plan.Run(ctx, func(entry ObjectWalkEntry) error {
				if callbackStopped {
					return nil
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if trackEmitted {
					if _, dup := emittedIDs[entry.ID]; dup {
						return nil
					}
					emittedIDs[entry.ID] = struct{}{}
				}
				if opts.PathMode == ObjectPathsNone || pathsUnavailable {
					entry.Path = ""
					entry.HasPath = false
				}
				if err := fn(entry); err != nil {
					callbackStopped = true
					return err
				}
				return nil
			})
			if runErr != nil {
				return ObjectWalkReport{}, runErr
			}
			for _, pl := range accelRep.PromisedLeaves {
				recordPromisedLeaf(pl.ID, pl.ExpectedKind, pl.HasExpectedKind, pl.Path, pl.HasPath && !pathsUnavailable, pl.Unclassified)
			}
			for _, mo := range accelRep.MissingObjects {
				recordMissingObject(mo.ID, mo.ExpectedKind, mo.HasExpectedKind, mo.Path, mo.HasPath && !pathsUnavailable)
			}
			finalOmitted := mergeAcceleratorOmitted(opts.ReportOmitted, filterRT, accelRep.Omitted, emittedIDs)
			return buildFinalObjectWalkReport(
				tracker,
				WalkReport{},
				pathsUnavailable,
				promisedLeavesOrder,
				promisedLeavesMap,
				emittedIDs,
				nil,
				finalOmitted,
				missingObjectsOrder,
				missingObjectsMap,
			), nil
		}
	}

	// Execute commit walk using graph data only. Boundary decorations never turn
	// excluded commits into positive object roots.
	var (
		selectedCommits []object.Commit
		preLimitCommits []object.Commit
		excludedCommits map[object.ID]struct{}
		parentsOfCommit func(object.ID) []object.Commit
	)

	needCollectedGraph := len(walkDef.Excludes) > 0 || walkDef.Symmetric != nil

	var onGraph func([]object.Commit, map[object.ID]struct{}, func(object.ID) []object.Commit)
	if needCollectedGraph {
		onGraph = func(preLimit []object.Commit, excSet map[object.ID]struct{}, parentsOf func(object.ID) []object.Commit) {
			preLimitCommits = preLimit
			excludedCommits = excSet
			parentsOfCommit = parentsOf
		}
	}

	hasCommitInputs := len(walkDef.Starts) > 0 ||
		len(walkDef.Excludes) > 0 ||
		walkDef.Symmetric != nil ||
		walkDef.Reflog != nil

	var commitRep WalkReport
	if hasCommitInputs {
		commitRep, err = walkWithTracker(ctx, walkDef, tracker, onGraph, func(entry WalkEntry) error {
			if entry.Boundary {
				return nil
			}
			if walkDef.Reflog != nil && !opts.FilterProvidedObjects {
				userGivenCommits[entry.Commit.ID()] = true
			}
			selectedCommits = append(selectedCommits, entry.Commit)
			return nil
		})
		if err != nil {
			return ObjectWalkReport{}, err
		}
	}

	// Record any missing commits admitted by MissingReport in MissingObjects.
	if opts.MissingPolicy == MissingReport {
		for _, mid := range tracker.missingCommitList {
			// If mid was not already recorded as an untyped root, record as commit.
			recordMissingObject(mid, object.KindCommit, true, "", false)
		}
	}

	var emittedIDs map[object.ID]struct{}
	var callbackStopped bool
	emitEntry := func(entry ObjectWalkEntry, pathsUnavailable bool, skipDedup bool) error {
		if callbackStopped {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !skipDedup {
			if emittedIDs == nil {
				emittedIDs = make(map[object.ID]struct{}, len(selectedCommits)*2+len(explicitPending))
			}
			if _, dup := emittedIDs[entry.ID]; dup {
				return nil
			}
			emittedIDs[entry.ID] = struct{}{}
		}
		if opts.PathMode == ObjectPathsNone || pathsUnavailable {
			entry.Path = ""
			entry.HasPath = false
		}
		if err := fn(entry); err != nil {
			callbackStopped = true
			return err
		}
		return nil
	}

	// Attempt optional ObjectReachabilityAccelerator when correspondence permits.
	if effectiveAccel != nil && canAttemptObjectAccelerator(objsChainInfo, tracker) {
		accelReq := ObjectAccelerationRequest{
			Objects:           objs,
			Format:            expectedFmt,
			SelectedCommits:   slices.Clone(selectedCommits),
			Commits:           cloneWalkDefinition(walkDef),
			ExplicitRoots:     slices.Clone(def.Roots),
			Options:           opts,
			Shallow:           tracker.shallow,
			PromisedCuts:      tracker.promisedCuts(),
			MissingCommitCuts: tracker.missingCommitCuts(),
		}
		plan, ok, aErr := effectiveAccel.AccelerateObjectWalk(ctx, accelReq)
		if aErr != nil {
			return ObjectWalkReport{}, aErr
		}
		if ok && (opts.PathMode != ObjectPathsRequired || plan.PathsAvailable) && plan.Run != nil {
			pathsUnavailable := !plan.PathsAvailable && opts.PathMode != ObjectPathsNone
			skipDedup := plan.UniqueIDs && !opts.ReportOmitted
			accelRep, runErr := plan.Run(ctx, func(entry ObjectWalkEntry) error {
				return emitEntry(entry, pathsUnavailable, skipDedup)
			})
			if runErr != nil {
				return ObjectWalkReport{}, runErr
			}
			for _, pl := range accelRep.PromisedLeaves {
				recordPromisedLeaf(pl.ID, pl.ExpectedKind, pl.HasExpectedKind, pl.Path, pl.HasPath && !pathsUnavailable, pl.Unclassified)
			}
			for _, mo := range accelRep.MissingObjects {
				recordMissingObject(mo.ID, mo.ExpectedKind, mo.HasExpectedKind, mo.Path, mo.HasPath && !pathsUnavailable)
			}
			finalOmitted := mergeAcceleratorOmitted(opts.ReportOmitted, filterRT, accelRep.Omitted, emittedIDs)
			return buildFinalObjectWalkReport(
				tracker,
				commitRep,
				pathsUnavailable,
				promisedLeavesOrder,
				promisedLeavesMap,
				emittedIDs,
				nil,
				finalOmitted,
				missingObjectsOrder,
				missingObjectsMap,
			), nil
		}
	}

	emittedIDs = make(map[object.ID]struct{}, len(selectedCommits)*2+len(explicitPending))

	// --- Ordinary path-bearing object traversal ---
	skipsAllCommitTrees := filterSkipsAllCommitTrees(opts.Filter)

	checkTreeDepth := func(treeID object.ID, depth int) error {
		if maxDepth, ok := opts.MaxTreeDepth.Get(); ok && depth > maxDepth {
			return &TreeTooDeepError{
				ID:    treeID,
				Depth: depth,
				Limit: maxDepth,
			}
		}
		return nil
	}

	loadTreeEntriesForExclusion := func(treeID object.ID, depth int, path string) ([]object.Entry, bool, error) {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if err := checkTreeDepth(treeID, depth); err != nil {
			return nil, false, err
		}
		tObj, tErr := objs.Object(ctx, treeID)
		if tErr == nil {
			if tObj.Kind() != object.KindTree {
				return nil, false, &object.UnexpectedObjectTypeError{
					ID:       treeID,
					Expected: object.KindTree,
					Actual:   tObj.Kind(),
				}
			}
			entries, eErr := tObj.(object.Tree).Entries(ctx)
			if eErr == nil {
				return entries, true, nil
			}
			tErr = eErr
		}
		if errors.Is(tErr, context.Canceled) || errors.Is(tErr, context.DeadlineExceeded) {
			return nil, false, tErr
		}
		if pid, ok := isPromisedErr(tErr, treeID); ok && pid == treeID {
			recordPromisedLeaf(treeID, object.KindTree, true, path, true, false)
			return nil, false, nil
		}
		if opts.MissingPolicy != MissingFail && errors.Is(tErr, object.ErrNotFound) {
			recordMissingObject(treeID, object.KindTree, true, path, true)
			return nil, false, nil
		}
		return nil, false, object.AttachSourceErrorID(treeID, tErr)
	}

	var markTreeFullUninteresting func(treeID object.ID, depth int, path string) error
	markTreeFullUninteresting = func(treeID object.ID, depth int, path string) error {
		if _, already := uninterestingNonCommits[treeID]; already {
			return nil
		}
		// Check depth before marking or reading tree.
		if err := checkTreeDepth(treeID, depth); err != nil {
			return err
		}
		uninterestingNonCommits[treeID] = struct{}{}
		entries, ok, err := loadTreeEntriesForExclusion(treeID, depth, path)
		if err != nil || !ok {
			return err
		}
		for _, entry := range entries {
			mode := entry.Mode()
			if mode == object.ModeGitlink {
				continue
			}
			childID := entry.TargetID()
			if mode == object.ModeDir {
				if _, already := uninterestingNonCommits[childID]; already {
					continue
				}
				if err := markTreeFullUninteresting(childID, depth+1, joinTreePath(path, entry.Name())); err != nil {
					return err
				}
			} else {
				uninterestingNonCommits[childID] = struct{}{}
			}
		}
		return nil
	}

	// Mark explicit excluded tree roots recursively uninteresting.
	for _, exTreeID := range excludedExplicitTreeIDs {
		// Clear initial marker so markTreeFullUninteresting traverses children.
		delete(uninterestingNonCommits, exTreeID)
		if err := markTreeFullUninteresting(exTreeID, 0, ""); err != nil {
			return ObjectWalkReport{}, err
		}
	}

	hasNonCommitExplicitPending := false
	for _, item := range explicitPending {
		if item.kind == object.KindTree || item.kind == object.KindBlob {
			hasNonCommitExplicitPending = true
			break
		}
	}

	// Apply commit-based tree exclusion according to opts.Exclusion.
	if (!skipsAllCommitTrees || hasNonCommitExplicitPending) && len(excludedCommits) > 0 {
		switch opts.Exclusion {
		case ExclusionExact:
			// Exact exclusion marks the full tree closure of every visible excluded commit,
			// bounded by promised cuts.
			excludedIDs := make([]object.ID, 0, len(excludedCommits))
			for cid := range excludedCommits {
				excludedIDs = append(excludedIDs, cid)
			}
			object.SortIDs(excludedIDs)
			for _, cid := range excludedIDs {
				c, ok := tracker.commitsByID[cid]
				if !ok {
					continue
				}
				treeID, tErr := resolveCommitTreeID(ctx, c)
				if tErr != nil {
					return ObjectWalkReport{}, tErr
				}
				if err := markTreeFullUninteresting(treeID, 0, ""); err != nil {
					return ObjectWalkReport{}, err
				}
			}

		case ExclusionPlain:
			// Nearest excluded-commit full tree marking.
			for _, c := range preLimitCommits {
				ps := parentsOfCommit(c.ID())
				for _, p := range ps {
					if _, isExc := excludedCommits[p.ID()]; !isExc {
						continue
					}
					if _, isCut := tracker.absentSet[p.ID()]; isCut {
						continue
					}
					treeID, tErr := resolveCommitTreeID(ctx, p)
					if tErr != nil {
						return ObjectWalkReport{}, tErr
					}
					if err := markTreeFullUninteresting(treeID, 0, ""); err != nil {
						return ObjectWalkReport{}, err
					}
				}
			}
			// If ALL starting commits were excluded (preLimitCommits empty), we
			// have nothing positive from commits, though positive explicit roots
			// could still exist; mark excluded tip trees uninteresting so explicit
			// roots respect excluded commit tips.
			if len(preLimitCommits) == 0 && len(explicitPending) > 0 {
				for _, ex := range walkDef.Excludes {
					if _, isCut := tracker.absentSet[ex.ID()]; isCut {
						continue
					}
					if _, vis := excludedCommits[ex.ID()]; !vis {
						continue
					}
					treeID, tErr := resolveCommitTreeID(ctx, ex)
					if tErr != nil {
						return ObjectWalkReport{}, tErr
					}
					if err := markTreeFullUninteresting(treeID, 0, ""); err != nil {
						return ObjectWalkReport{}, err
					}
				}
			}

		case ExclusionSparse:
			// Path-grouped sparse boundary tree marking.
			rootSet := make(map[object.ID]struct{})
			for _, c := range preLimitCommits {
				cTreeID, tErr := resolveCommitTreeID(ctx, c)
				if tErr != nil {
					return ObjectWalkReport{}, tErr
				}
				rootSet[cTreeID] = struct{}{}
				ps := parentsOfCommit(c.ID())
				for _, p := range ps {
					if _, isCut := tracker.absentSet[p.ID()]; isCut {
						continue
					}
					pTreeID, pErr := resolveCommitTreeID(ctx, p)
					if pErr != nil {
						return ObjectWalkReport{}, pErr
					}
					rootSet[pTreeID] = struct{}{}
					if _, isExc := excludedCommits[p.ID()]; isExc {
						uninterestingNonCommits[pTreeID] = struct{}{}
					}
				}
			}
			if len(preLimitCommits) == 0 && len(explicitPending) > 0 {
				for _, ex := range walkDef.Excludes {
					if _, isCut := tracker.absentSet[ex.ID()]; isCut {
						continue
					}
					if _, vis := excludedCommits[ex.ID()]; !vis {
						continue
					}
					treeID, tErr := resolveCommitTreeID(ctx, ex)
					if tErr != nil {
						return ObjectWalkReport{}, tErr
					}
					uninterestingNonCommits[treeID] = struct{}{}
					rootSet[treeID] = struct{}{}
				}
				for _, item := range explicitPending {
					if item.kind == object.KindTree {
						rootSet[item.id] = struct{}{}
					}
				}
			}

			var markSparse func(trees map[object.ID]struct{}, depth int, basePath string) error
			markSparse = func(trees map[object.ID]struct{}, depth int, basePath string) error {
				hasInteresting := false
				hasUninteresting := false
				sortedTrees := make([]object.ID, 0, len(trees))
				for tid := range trees {
					sortedTrees = append(sortedTrees, tid)
				}
				object.SortIDs(sortedTrees)

				for _, tid := range sortedTrees {
					if _, unint := uninterestingNonCommits[tid]; unint {
						hasUninteresting = true
					} else {
						hasInteresting = true
					}
					if hasInteresting && hasUninteresting {
						break
					}
				}
				if !hasInteresting || !hasUninteresting {
					return nil
				}

				byName := make(map[string]map[object.ID]struct{})
				for _, tid := range sortedTrees {
					_, parentUnint := uninterestingNonCommits[tid]
					entries, ok, err := loadTreeEntriesForExclusion(tid, depth, basePath)
					if err != nil {
						return err
					}
					if !ok {
						continue
					}
					for _, entry := range entries {
						mode := entry.Mode()
						if mode == object.ModeGitlink {
							continue
						}
						name := entry.Name()
						childID := entry.TargetID()
						if mode == object.ModeDir {
							sub := byName[name]
							if sub == nil {
								sub = make(map[object.ID]struct{}, 2)
								byName[name] = sub
							}
							sub[childID] = struct{}{}
							if parentUnint {
								uninterestingNonCommits[childID] = struct{}{}
							}
						} else if parentUnint {
							uninterestingNonCommits[childID] = struct{}{}
						}
					}
				}

				names := make([]string, 0, len(byName))
				for name := range byName {
					names = append(names, name)
				}
				slices.Sort(names)
				for _, name := range names {
					childPath := joinTreePath(basePath, name)
					if err := markSparse(byName[name], depth+1, childPath); err != nil {
						return err
					}
				}
				return nil
			}

			if err := markSparse(rootSet, 0, ""); err != nil {
				return ObjectWalkReport{}, err
			}
		}
	}

	// --- Traverse commits first, then pending non-commits ---
	seenIDs := make(map[object.ID]struct{}, len(selectedCommits)*2)
	pending := slices.Clone(explicitPending)
	var unclassifiedOmitIDs map[object.ID]struct{}

	probeHooks := &filterBlobProbeHooks{
		missingPolicy: opts.MissingPolicy,
		isPromisedLeaf: func(ctx context.Context, id object.ID) (bool, error) {
			return isAbsentPromisedLeaf(ctx, objs, knownPromised, hasPromisorChecker, id)
		},
		onPromised: func(id object.ID, expected object.Kind, path string, hasPath bool, unclassified bool) {
			recordPromisedLeaf(id, expected, true, path, hasPath, unclassified)
		},
		onUnclassifiedOmit: func(id object.ID) {
			if unclassifiedOmitIDs == nil {
				unclassifiedOmitIDs = make(map[object.ID]struct{})
			}
			unclassifiedOmitIDs[id] = struct{}{}
		},
		onMissing: func(id object.ID, expected object.Kind, path string, hasPath bool) {
			recordMissingObject(id, expected, true, path, hasPath)
		},
	}

	for _, c := range selectedCommits {
		if err := ctx.Err(); err != nil {
			return ObjectWalkReport{}, err
		}
		cid := c.ID()
		userBypass := userGivenCommits[cid] && !opts.FilterProvidedObjects
		out, fErr := filterRT.eval(ctx, userBypass, FilterEvent{
			Situation: FilterSituationCommit,
			ID:        cid,
			Kind:      object.KindCommit,
			HasPath:   false,
			Objects:   objs,
		}, probeHooks)
		if fErr != nil {
			return ObjectWalkReport{}, fErr
		}

		if !skipsAllCommitTrees {
			treeID, tErr := resolveCommitTreeID(ctx, c)
			if tErr != nil {
				return ObjectWalkReport{}, tErr
			}
			pending = append(pending, pendingObjectItem{
				id:        treeID,
				kind:      object.KindTree,
				path:      "",
				hasPath:   true,
				userGiven: false,
			})
		}

		if out.bits&actionMarkSeen != 0 {
			seenIDs[cid] = struct{}{}
		}
		if out.bits&actionShow != 0 && !out.suppressEmit {
			if err := emitEntry(ObjectWalkEntry{
				ID:      cid,
				Kind:    object.KindCommit,
				HasPath: false,
			}, false, false); err != nil {
				return ObjectWalkReport{}, err
			}
		}
	}

	pathSel := normDiffSelector(walkDef.Options.PathSelector)
	var (
		structuralSel     diff.StructuralSelector
		hasStructuralSel  bool
		allowsStopSibling bool
	)
	if pathSel != nil {
		structuralSel, hasStructuralSel = diff.UnwrapSelectorAs[diff.StructuralSelector](pathSel)
		if stopper, ok := diff.UnwrapSelectorAs[diff.SiblingStopper](pathSel); ok {
			allowsStopSibling = stopper.AllowsStopSiblingScan()
		}
	}

	processBlob := func(blobID object.ID, blobPath string, hasPath bool, depth int, userGiven bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, unint := uninterestingNonCommits[blobID]; unint {
			return nil
		}
		if _, seen := seenIDs[blobID]; seen {
			return nil
		}

		out, fErr := filterRT.eval(ctx, userGiven, FilterEvent{
			Situation: FilterSituationBlob,
			ID:        blobID,
			Kind:      object.KindBlob,
			Path:      blobPath,
			HasPath:   hasPath,
			Depth:     depth,
			Objects:   objs,
		}, probeHooks)
		if fErr != nil {
			return fErr
		}
		if out.bits&actionMarkSeen != 0 {
			seenIDs[blobID] = struct{}{}
		}

		if out.bits&actionShow == 0 {
			// Filter omitted blob without requiring content (e.g. blob:none,
			// tree:<d>, object:type=, sparse). Record known promised leaf from
			// promisor metadata without reading or fetching blob content.
			isProm, pErr := isAbsentPromisedLeaf(ctx, objs, knownPromised, hasPromisorChecker, blobID)
			if pErr != nil {
				return pErr
			}
			if isProm {
				recordPromisedLeaf(blobID, object.KindBlob, true, blobPath, hasPath, out.unclassified)
			}
			return nil
		}
		if out.suppressEmit {
			return nil
		}

		// Verify blob presence and kind before emission.
		bObj, bErr := objs.Object(ctx, blobID)
		if bErr != nil {
			if errors.Is(bErr, context.Canceled) || errors.Is(bErr, context.DeadlineExceeded) {
				return bErr
			}
			if pid, ok := isPromisedErr(bErr, blobID); ok && pid == blobID {
				recordPromisedLeaf(blobID, object.KindBlob, true, blobPath, hasPath, false)
				return nil
			}
			if opts.MissingPolicy != MissingFail && errors.Is(bErr, object.ErrNotFound) {
				recordMissingObject(blobID, object.KindBlob, true, blobPath, hasPath)
				return nil
			}
			return object.AttachSourceErrorID(blobID, bErr)
		}
		if bObj.Kind() != object.KindBlob {
			return &object.UnexpectedObjectTypeError{
				ID:       blobID,
				Expected: object.KindBlob,
				Actual:   bObj.Kind(),
			}
		}

		return emitEntry(ObjectWalkEntry{
			ID:      blobID,
			Kind:    object.KindBlob,
			Path:    blobPath,
			HasPath: hasPath,
		}, false, false)
	}

	var processTree func(treeID object.ID, treePath string, components []string, depth int, userGiven bool) error
	processTree = func(treeID object.ID, treePath string, components []string, depth int, userGiven bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, unint := uninterestingNonCommits[treeID]; unint {
			return nil
		}
		if _, seen := seenIDs[treeID]; seen {
			return nil
		}
		if err := checkTreeDepth(treeID, depth); err != nil {
			return err
		}

		beginOut, fErr := filterRT.eval(ctx, userGiven, FilterEvent{
			Situation: FilterSituationBeginTree,
			ID:        treeID,
			Kind:      object.KindTree,
			Path:      treePath,
			HasPath:   true,
			Depth:     depth,
			Objects:   objs,
		}, probeHooks)
		if fErr != nil {
			return fErr
		}
		if beginOut.bits&actionMarkSeen != 0 {
			seenIDs[treeID] = struct{}{}
		}

		needShow := beginOut.bits&actionShow != 0 && !beginOut.suppressEmit
		needDescend := beginOut.bits&actionSkipTree == 0

		// If the filter skips both emitting this tree and descending into its
		// subtree (for example, once tree:<d> prunes a subtree), avoid reading or
		// fetching the tree object while still recording known promised leaves.
		if !needShow && !needDescend {
			isProm, pErr := isAbsentPromisedLeaf(ctx, objs, knownPromised, hasPromisorChecker, treeID)
			if pErr != nil {
				return pErr
			}
			if isProm {
				recordPromisedLeaf(treeID, object.KindTree, true, treePath, true, beginOut.unclassified)
			}
			endOut, endErr := filterRT.eval(ctx, userGiven, FilterEvent{
				Situation: FilterSituationEndTree,
				ID:        treeID,
				Kind:      object.KindTree,
				Path:      treePath,
				HasPath:   true,
				Depth:     depth,
				Objects:   objs,
			}, probeHooks)
			if endErr != nil {
				return endErr
			}
			if endOut.bits&actionMarkSeen != 0 {
				seenIDs[treeID] = struct{}{}
			}
			return nil
		}

		// Read the tree object (and decode its entries upfront when descending so a
		// malformed tree fails before emitting any rows derived from it).
		var entries []object.Entry
		tObj, tErr := objs.Object(ctx, treeID)
		if tErr == nil {
			if tObj.Kind() != object.KindTree {
				return &object.UnexpectedObjectTypeError{
					ID:       treeID,
					Expected: object.KindTree,
					Actual:   tObj.Kind(),
				}
			}
			if needDescend {
				entries, tErr = tObj.(object.Tree).Entries(ctx)
			} else {
				// Even when not descending (e.g. tree:1 at depth 0), verify lazy
				// classified-reader presence via Size(ctx) so promised/missing
				// root trees are detected rather than claimed as present.
				_, tErr = tObj.Size(ctx)
			}
		}

		if tErr != nil {
			if errors.Is(tErr, context.Canceled) || errors.Is(tErr, context.DeadlineExceeded) {
				return tErr
			}
			if pid, ok := isPromisedErr(tErr, treeID); ok && pid == treeID {
				recordPromisedLeaf(treeID, object.KindTree, true, treePath, true, beginOut.unclassified)
				_, endErr := filterRT.eval(ctx, userGiven, FilterEvent{
					Situation: FilterSituationEndTree,
					ID:        treeID,
					Kind:      object.KindTree,
					Path:      treePath,
					HasPath:   true,
					Depth:     depth,
					Objects:   objs,
				}, probeHooks)
				return endErr
			}
			if opts.MissingPolicy != MissingFail && errors.Is(tErr, object.ErrNotFound) {
				recordMissingObject(treeID, object.KindTree, true, treePath, true)
				_, endErr := filterRT.eval(ctx, userGiven, FilterEvent{
					Situation: FilterSituationEndTree,
					ID:        treeID,
					Kind:      object.KindTree,
					Path:      treePath,
					HasPath:   true,
					Depth:     depth,
					Objects:   objs,
				}, probeHooks)
				return endErr
			}
			return object.AttachSourceErrorID(treeID, tErr)
		}

		if needShow {
			if err := emitEntry(ObjectWalkEntry{
				ID:      treeID,
				Kind:    object.KindTree,
				Path:    treePath,
				HasPath: true,
			}, false, false); err != nil {
				return err
			}
		}

		if needDescend {
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				mode := entry.Mode()
				if mode == object.ModeGitlink {
					continue
				}
				childID := entry.TargetID()
				if pathSel == nil {
					if _, unint := uninterestingNonCommits[childID]; unint {
						continue
					}
					if _, seen := seenIDs[childID]; seen {
						continue
					}
				}
				name := entry.Name()
				childPath := joinTreePath(treePath, name)
				var childComps []string
				if hasStructuralSel {
					childComps = append(components[:len(components):len(components)], name)
				}

				if pathSel != nil {
					subjKind := diff.SubjectRegular
					if mode == object.ModeDir {
						subjKind = diff.SubjectDirectory
					}
					var sel diff.Selection
					if hasStructuralSel {
						sel, err = structuralSel.SelectComponents(ctx, diff.StructuralSelectInput{
							Components: childComps,
							Kind:       subjKind,
							Shape:      diff.ShapeDirectories,
						})
					} else {
						sel, err = pathSel.Select(ctx, diff.SelectInput{
							Path:  childPath,
							Kind:  subjKind,
							Shape: diff.ShapeDirectories,
						})
					}
					if err != nil {
						return err
					}
					if sel.StopSiblingScan && allowsStopSibling {
						break
					}
					if mode == object.ModeDir {
						if !sel.Select && !sel.Descendants.PermitsTraversal() {
							continue
						}
					} else if !sel.Select {
						continue
					}
				}

				if mode == object.ModeDir {
					if err := processTree(entry.TargetID(), childPath, childComps, depth+1, false); err != nil {
						return err
					}
				} else {
					if err := processBlob(entry.TargetID(), childPath, true, depth+1, false); err != nil {
						return err
					}
				}
			}
		}

		endOut, endErr := filterRT.eval(ctx, userGiven, FilterEvent{
			Situation: FilterSituationEndTree,
			ID:        treeID,
			Kind:      object.KindTree,
			Path:      treePath,
			HasPath:   true,
			Depth:     depth,
			Objects:   objs,
		}, probeHooks)
		if endErr != nil {
			return endErr
		}
		if endOut.bits&actionMarkSeen != 0 {
			seenIDs[treeID] = struct{}{}
		}
		if endOut.bits&actionShow != 0 && !endOut.suppressEmit {
			if err := emitEntry(ObjectWalkEntry{
				ID:      treeID,
				Kind:    object.KindTree,
				Path:    treePath,
				HasPath: true,
			}, false, false); err != nil {
				return err
			}
		}
		return nil
	}

	processTag := func(tagID object.ID, tagName string, userGiven bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, unint := uninterestingNonCommits[tagID]; unint {
			return nil
		}
		if _, seen := seenIDs[tagID]; seen {
			return nil
		}
		out, fErr := filterRT.eval(ctx, userGiven, FilterEvent{
			Situation: FilterSituationTag,
			ID:        tagID,
			Kind:      object.KindTag,
			Path:      tagName,
			HasPath:   true,
			Objects:   objs,
		}, probeHooks)
		if fErr != nil {
			return fErr
		}
		if out.bits&actionMarkSeen != 0 {
			seenIDs[tagID] = struct{}{}
		}
		if out.bits&actionShow != 0 && !out.suppressEmit {
			return emitEntry(ObjectWalkEntry{
				ID:      tagID,
				Kind:    object.KindTag,
				Path:    tagName,
				HasPath: true,
			}, false, false)
		}
		return nil
	}

	for _, item := range pending {
		if err := ctx.Err(); err != nil {
			return ObjectWalkReport{}, err
		}
		switch item.kind {
		case object.KindTag:
			if err := processTag(item.id, item.path, item.userGiven); err != nil {
				return ObjectWalkReport{}, err
			}
		case object.KindTree:
			var comps []string
			if hasStructuralSel && item.path != "" {
				comps = strings.Split(item.path, "/")
			}
			if err := processTree(item.id, item.path, comps, 0, item.userGiven); err != nil {
				return ObjectWalkReport{}, err
			}
		case object.KindBlob:
			if err := processBlob(item.id, item.path, item.hasPath, 0, item.userGiven); err != nil {
				return ObjectWalkReport{}, err
			}
		}
	}

	return buildFinalObjectWalkReport(
		tracker,
		commitRep,
		false,
		promisedLeavesOrder,
		promisedLeavesMap,
		emittedIDs,
		unclassifiedOmitIDs,
		filterRT.omittedIDs(),
		missingObjectsOrder,
		missingObjectsMap,
	), nil
}

func cloneWalkDefinition(in WalkDefinition) WalkDefinition {
	out := in
	out.Starts = slices.Clone(in.Starts)
	out.Excludes = slices.Clone(in.Excludes)
	if in.Symmetric != nil {
		sym := *in.Symmetric
		out.Symmetric = &sym
	}
	if in.Reflog != nil {
		rw := *in.Reflog
		rw.Starts = slices.Clone(in.Reflog.Starts)
		out.Reflog = &rw
	}
	out.Options.DecorationIDs = slices.Clone(in.Options.DecorationIDs)
	out.Options.AncestryAnchors = slices.Clone(in.Options.AncestryAnchors)
	if in.Options.MessageFilter != nil {
		mf := *in.Options.MessageFilter
		mf.Patterns = slices.Clone(in.Options.MessageFilter.Patterns)
		mf.AuthorPatterns = slices.Clone(in.Options.MessageFilter.AuthorPatterns)
		mf.CommitterPatterns = slices.Clone(in.Options.MessageFilter.CommitterPatterns)
		mf.ReflogPatterns = slices.Clone(in.Options.MessageFilter.ReflogPatterns)
		out.Options.MessageFilter = &mf
	}
	if in.Options.Follow != nil {
		fo := *in.Options.Follow
		if in.Options.Follow.BreakOptions != nil {
			bo := *in.Options.Follow.BreakOptions
			fo.BreakOptions = &bo
		}
		out.Options.Follow = &fo
	}
	return out
}

func mergeAcceleratorOmitted(
	reportOmitted bool,
	rt *filterRuntime,
	accelOmitted []object.ID,
	emitted map[object.ID]struct{},
) []object.ID {
	if !reportOmitted {
		return nil
	}
	rtOmitted := rt.omittedIDs()
	merged := make([]object.ID, 0, len(rtOmitted)+len(accelOmitted))
	for _, id := range rtOmitted {
		if _, wasEmitted := emitted[id]; !wasEmitted {
			merged = append(merged, id)
		}
	}
	for _, id := range accelOmitted {
		if _, wasEmitted := emitted[id]; !wasEmitted {
			merged = append(merged, id)
		}
	}
	if len(merged) == 0 {
		return nil
	}
	object.SortIDs(merged)
	return slices.Compact(merged)
}

func detectPromisorCheckerCap(ctx context.Context, cur any, depth int) (bool, error) {
	if cur == nil || depth > maxReaderChainDepth {
		return false, nil
	}
	if _, ok := object.UnwrapAs[promisor.Checker](cur); ok {
		return true, nil
	}
	if cmp, ok := cur.(object.ContextMemberReaderProvider); ok {
		members, err := cmp.MemberReadersContext(promisor.WithoutFetch(ctx))
		if err != nil {
			return false, err
		}
		for _, m := range members {
			found, mErr := detectPromisorCheckerCap(ctx, m, depth+1)
			if mErr != nil || found {
				return found, mErr
			}
		}
	}
	if mp, ok := cur.(object.MemberReaderProvider); ok {
		for _, m := range mp.MemberReaders() {
			found, mErr := detectPromisorCheckerCap(ctx, m, depth+1)
			if mErr != nil || found {
				return found, mErr
			}
		}
	}
	return false, nil
}

func isAbsentPromisedLeaf(
	ctx context.Context,
	objs object.Reader,
	knownPromised map[object.ID]object.ID,
	hasChecker bool,
	id object.ID,
) (bool, error) {
	if _, isProm := knownPromised[id]; isProm {
		return true, nil
	}
	if !hasChecker {
		return false, nil
	}
	localCtx := promisor.WithoutFetch(ctx)
	_, isProm, err := promisor.IsPromised(localCtx, objs, id)
	if err != nil {
		return false, object.AttachSourceErrorID(id, err)
	}
	if !isProm {
		return false, nil
	}
	if checker, ok := object.UnwrapAs[object.Checker](objs); ok {
		held, hErr := checker.Has(localCtx, id)
		if hErr != nil {
			return false, object.AttachSourceErrorID(id, hErr)
		}
		return !held, nil
	}
	obj, oErr := objs.Object(localCtx, id)
	if oErr == nil {
		_, szErr := obj.Size(localCtx)
		if szErr == nil {
			return false, nil
		}
		oErr = szErr
	}
	if errors.Is(oErr, promisor.ErrPromised) || errors.Is(oErr, object.ErrNotFound) {
		return true, nil
	}
	return false, object.AttachSourceErrorID(id, oErr)
}

func resolveCommitTreeID(ctx context.Context, c object.Commit) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	tr, err := c.Tree(ctx)
	if err != nil {
		if errors.Is(err, object.ErrCapabilityUnavailable) {
			return object.ID{}, err
		}
		return object.ID{}, object.AttachSourceErrorID(c.ID(), err)
	}
	if tr == nil || !tr.ID().IsSet() || tr.ID().IsNull() {
		return object.ID{}, &object.CapabilityUnavailableError{
			Capability:         "Commit.Tree",
			Subject:            c.ID().String(),
			RequestedSemantics: "object walk requires root tree association for traversed commits",
		}
	}
	return tr.ID(), nil
}

func filterSkipsAllCommitTrees(f ObjectFilter) bool {
	return f.kind == FilterKindObjectType && (f.objKind == object.KindCommit || f.objKind == object.KindTag)
}

func joinTreePath(base, name string) string {
	if base == "" {
		return name
	}
	return base + "/" + name
}

func normDiffSelector(sel diff.Selector) diff.Selector {
	if sel == nil {
		return nil
	}
	if fn, ok := sel.(diff.SelectorFunc); ok && fn == nil {
		return nil
	}
	return sel
}

func canAttemptObjectAccelerator(objsInfo *readerChainInfo, tracker *graphTracker) bool {
	if objsInfo != nil && (objsInfo.hasActiveReplace || objsInfo.hasParentOverrides || objsInfo.shallow) {
		return false
	}
	if tracker != nil {
		if tracker.hasActiveReplace || tracker.hasParentOverrides || tracker.shallow {
			return false
		}
		for _, info := range tracker.readerCache {
			if info != nil && (info.hasActiveReplace || info.hasParentOverrides || info.shallow) {
				return false
			}
		}
	}
	return true
}

func isAbsentRootUnclassified(opts ObjectWalkOptions, r ExplicitRoot) bool {
	if r.excluded || !opts.FilterProvidedObjects {
		return false
	}
	if !r.hasExpectedKind {
		return !opts.Filter.IsZero()
	}
	return isAbsentKindUnclassified(opts, r.expectedKind, false)
}

func isAbsentKindUnclassified(opts ObjectWalkOptions, kind object.Kind, userBypass bool) bool {
	if userBypass || opts.Filter.IsZero() {
		return false
	}
	return filterNeedsAbsentObjectState(opts.Filter, kind)
}

func filterNeedsAbsentObjectState(f ObjectFilter, kind object.Kind) bool {
	switch f.kind {
	case FilterKindNone, FilterKindBlobNone, FilterKindTreeDepth, FilterKindObjectType:
		return false
	case FilterKindBlobLimit:
		return kind == object.KindBlob && f.blobLimit > 0
	case FilterKindSparseBlob, FilterKindSparseSelection:
		return false
	case FilterKindCustom:
		return true
	case FilterKindCombine:
		for _, sub := range f.subfilters {
			if filterNeedsAbsentObjectState(sub, kind) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func buildFinalObjectWalkReport(
	tracker *graphTracker,
	commitRep WalkReport,
	pathsUnavailable bool,
	promisedOrder []object.ID,
	promisedMap map[object.ID]PromisedLeaf,
	emitted map[object.ID]struct{},
	unclassifiedOmit map[object.ID]struct{},
	omitted []object.ID,
	missingOrder []object.ID,
	missingMap map[object.ID]MissingObjectRecord,
) ObjectWalkReport {
	var leaves []PromisedLeaf
	if len(promisedOrder) > 0 {
		var omittedSet map[object.ID]struct{}
		if len(unclassifiedOmit) > 0 && len(omitted) > 0 {
			omittedSet = make(map[object.ID]struct{}, len(omitted))
			for _, oid := range omitted {
				omittedSet[oid] = struct{}{}
			}
		}
		leaves = make([]PromisedLeaf, 0, len(promisedOrder))
		for _, id := range promisedOrder {
			if _, wasEmitted := emitted[id]; wasEmitted {
				continue
			}
			leaf := promisedMap[id]
			if !leaf.Unclassified {
				if _, uncOmit := unclassifiedOmit[id]; uncOmit {
					if _, inOmitted := omittedSet[id]; !inOmitted {
						leaf.Unclassified = true
					}
				}
			}
			leaves = append(leaves, leaf)
		}
		if len(leaves) == 0 {
			leaves = nil
		}
	}
	var missing []MissingObjectRecord
	if len(missingOrder) > 0 {
		missing = make([]MissingObjectRecord, len(missingOrder))
		for i, id := range missingOrder {
			missing[i] = missingMap[id]
		}
	}
	cuts := commitRep.PromisedCuts
	if len(cuts) == 0 {
		cuts = tracker.promisedCuts()
	}
	return ObjectWalkReport{
		Shallow:           commitRep.Shallow || tracker.shallow,
		PathsUnavailable:  pathsUnavailable,
		PromisedCuts:      cuts,
		MissingCommitCuts: tracker.missingCommitCuts(),
		PromisedLeaves:    leaves,
		Omitted:           omitted,
		MissingObjects:    missing,
	}
}
