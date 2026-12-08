package fsck

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
)

type sourceTaggedError struct {
	src objectSource
	err error
}

func (e sourceTaggedError) Error() string { return e.err.Error() }
func (e sourceTaggedError) Unwrap() error { return e.err }

type emptyLocalReader struct {
	format object.Format
}

func (r emptyLocalReader) Format() object.Format { return r.format }
func (r emptyLocalReader) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return false, err
	}
	return false, nil
}
func (r emptyLocalReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return nil, err
	}
	return nil, &object.MissingObjectError{ID: id}
}
func (r emptyLocalReader) Each(ctx context.Context, _ func(object.ID) error) error {
	return checkContext(ctx)
}

type sequentialReader struct {
	format  object.Format
	sources []objectSource
}

func (r sequentialReader) Format() object.Format { return r.format }

func (r sequentialReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, _, err := r.objectWithSource(ctx, id)
	return obj, err
}

func (r sequentialReader) objectWithSource(ctx context.Context, id object.ID) (object.Object, objectSource, error) {
	if err := checkContext(ctx); err != nil {
		return nil, objectSource{}, err
	}
	var (
		firstDamage    error
		firstDamageSrc objectSource
	)
	for _, sub := range r.sources {
		obj, err := sub.reader.Object(ctx, id)
		if err == nil {
			return obj, sub, nil
		}
		if errors.Is(err, object.ErrNotFound) {
			continue
		}
		tagged := sourceTaggedError{src: sub, err: err}
		if isObjectDataDamage(err) || isSourcePackScanDamage(err) {
			if firstDamage == nil {
				firstDamage = tagged
				firstDamageSrc = sub
			}
			continue
		}
		return nil, sub, tagged
	}
	if firstDamage != nil {
		return nil, firstDamageSrc, firstDamage
	}
	return nil, objectSource{}, &object.MissingObjectError{ID: id}
}

type hashMismatchKey struct {
	id     object.ID
	path   string
	offset uint64
}

type brokenLinkKey struct {
	src object.ID
	dst object.ID
}

type promisedKey struct {
	id      object.ID
	src     object.ID
	ref     string
	idxPath string
	view    string
}

type rootSeed struct {
	id   object.ID
	root string
}

type unionPromisorSource struct {
	sources []promisor.Source
}

func (u unionPromisorSource) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	var all []object.ID
	for _, s := range u.sources {
		ids, err := s.PromisorObjects(ctx)
		if err != nil {
			return nil, err
		}
		all = append(all, ids...)
	}
	if len(all) == 0 {
		return nil, nil
	}
	return object.NormalizeIDSet(all), nil
}

func (u unionPromisorSource) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	var all []object.ID
	for _, s := range u.sources {
		ids, err := s.PromisedIDs(ctx)
		if err != nil {
			return nil, err
		}
		all = append(all, ids...)
	}
	if len(all) == 0 {
		return nil, nil
	}
	return object.NormalizeIDSet(all), nil
}

type checkState struct {
	activeCtx      context.Context
	format         object.Format
	parts          Parts
	opts           Options
	pol            resolvedPolicies
	sources        []objectSource
	selectedReader object.Reader
	scopedTargets  bool
	shallowSource  shallow.Source
	shallowSet     map[object.ID]bool
	promisorActive bool
	promisorSource promisor.Source
	promisorObjs   map[object.ID]bool
	promisedIDs    map[object.ID]bool
	promisorLoaded bool

	objects                    map[object.ID]*objectRecord
	checkedSet                 map[object.ID]bool
	skippedUsed                map[object.ID]bool
	reportedReadDamage         map[object.ID]bool
	reportedPhysicalCopyDamage map[object.ID]bool
	reportedHashMismatch       map[hashMismatchKey]bool
	reportedBrokenLinks        map[brokenLinkKey]bool
	reportedMissingObjs        map[object.ID]bool
	seenPromised               map[promisedKey]bool
	seenUnborn                 map[UnbornReference]bool
	seenTags                   map[object.ID]bool
	seenRootCommits            map[object.ID]bool
	metadataByKey              map[metadataKey]int
	cachedMetaBlobs            map[object.ID][]byte
	cachedMetaBytes            int
	pendingEnumDamage          []error
	recordedScanDamage         map[scanDamageKey]bool
	enumerationDamaged         bool
	identityPhaseBlocked       bool
	contentPhaseBlocked        bool
	metadataPhaseBlocked       bool
	refPhaseBlocked            bool
	mainRefScanDamaged         bool
	historyPhaseBlocked        bool
	indexPhaseBlocked          bool
	linksIndeterminate         bool
	rootsDamaged               bool

	defaultRefsCount int
	rootSeeds        []rootSeed
	rootSeedByID     map[object.ID]string
	report           Report
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("fsck: nil context.Context is misuse")
	}
	return ctx.Err()
}

// CheckRepository inspects repo's authoritative raw objects (bypassing object
// replacements and on-demand promisor fetching), references, and registered
// worktrees (including unavailable worktrees' administrative stores) under
// opts.
func CheckRepository(ctx context.Context, repo *repository.Repository, opts Options) (Report, error) {
	if ctx == nil {
		panic("fsck: nil context.Context in CheckRepository is misuse")
	}
	if repo == nil {
		return Report{}, &InvalidOptionsError{
			Field:  "Repository",
			Reason: "nil *repository.Repository",
		}
	}
	if _, err := resolveOptions(repo.Format(), opts); err != nil {
		return Report{}, err
	}
	if err := ctx.Err(); err != nil {
		return wrapInterrupted(Report{Format: repo.Format()}, plannedPhases(opts), err)
	}

	rawObjs := repo.RawObjects()
	localReader := object.Reader(rawObjs)
	var altReaders []object.Reader
	if spp, ok := object.UnwrapAs[object.SourcePartitionProvider](rawObjs); ok {
		altReaders = spp.AlternateObjectSources()
		if loc := spp.LocalObjectSource(); loc != nil {
			localReader = loc
		} else if len(altReaders) > 0 {
			localReader = emptyLocalReader{format: repo.Format()}
		}
	}

	promActive := detectRepoPromisorConfigured(ctx, repo)

	var wtTargets []WorktreeTarget
	mainWT, err := repo.Worktree(ctx)
	if err != nil {
		return wrapInterrupted(Report{Format: repo.Format()}, plannedPhases(opts), err)
	}
	var mainRefs reference.Store
	if mainWT != nil {
		mainRefs = reference.RawView(mainWT.References())
		wtTargets = append(wtTargets, WorktreeTarget{
			ID:         mainWT.ID(),
			IsMain:     true,
			HeadRef:    mainWT.HeadRef(),
			References: mainRefs,
			Index:      mainWT.IndexStore(),
		})
	}
	linkedWTs, err := repo.Worktrees(ctx)
	if err != nil {
		return wrapInterrupted(Report{Format: repo.Format()}, plannedPhases(opts), err)
	}
	for _, wt := range linkedWTs {
		if wt == nil {
			continue
		}
		wtTargets = append(wtTargets, WorktreeTarget{
			ID:         wt.ID(),
			IsMain:     false,
			HeadRef:    wt.HeadRef(),
			References: reference.RawView(wt.References()),
			Index:      wt.IndexStore(),
		})
	}

	var topRefs reference.Source
	if raw := repo.RawReferences(); raw != nil {
		topRefs = raw
	}
	if mainRefs != nil {
		topRefs = mainRefs
	} else if _, shared, isPart := extractPartitionStores(topRefs); isPart {
		// Bare repository opened from a linked worktree: use the shared partition as
		// mainReferences while ensuring the linked worktree view is also retained.
		alreadyListed := false
		for _, wt := range wtTargets {
			if sameRefStoreView(wt.References, topRefs) {
				alreadyListed = true
				break
			}
		}
		if !alreadyListed {
			wtTargets = append(wtTargets, WorktreeTarget{
				ID:         "worktree",
				IsMain:     false,
				HeadRef:    reference.MustNewName("HEAD"),
				References: topRefs,
			})
		}
		topRefs = reference.RawSource(shared)
	}

	return Check(ctx, Parts{
		Format:           repo.Format(),
		LocalObjects:     localReader,
		AlternateObjects: altReaders,
		References:       topRefs,
		Worktrees:        wtTargets,
		PromisorActive:   promActive,
	}, opts)
}

func detectRepoPromisorConfigured(ctx context.Context, repo *repository.Repository) bool {
	rawObjs := repo.RawObjects()
	if pcr, ok := object.UnwrapAs[promisor.ConfiguredReporter](rawObjs); ok {
		return pcr.PromisorConfigured()
	}
	active, err := promisor.HasActivePromisor(promisor.WithoutFetch(ctx), repo.Objects())
	return err == nil && active
}

func allPhaseOrder() []PhaseKind {
	return []PhaseKind{
		PhaseObjectEnumeration,
		PhasePhysicalCopies,
		PhaseObjectIdentity,
		PhaseObjectContent,
		PhaseMetadataContext,
		PhaseReferences,
		PhaseHistory,
		PhaseIndexes,
		PhaseConnectivity,
		PhaseMultiPackIndex,
		PhaseCommitGraph,
		PhaseBitmaps,
	}
}

func isPhaseActive(opts Options, pk PhaseKind) bool {
	useRefRoots := len(opts.ExplicitRoots) == 0 && opts.ReferenceRoots
	useHistoryRoots := len(opts.ExplicitRoots) == 0 && opts.HistoryRoots
	useIndexRoots := opts.CacheRoots || (len(opts.ExplicitRoots) == 0 && opts.IndexRoots)
	switch pk {
	case PhaseObjectEnumeration:
		return opts.CheckObjectIdentity || opts.CheckObjectContent ||
			(opts.CheckConnectivity && (!opts.ConnectivityOnly || opts.EvaluateDangling || opts.ReportDangling || opts.ReportUnreachable))
	case PhasePhysicalCopies:
		return opts.CheckPhysical
	case PhaseObjectIdentity:
		return opts.CheckObjectIdentity
	case PhaseObjectContent:
		return opts.CheckObjectContent
	case PhaseMetadataContext:
		return opts.CheckObjectContent
	case PhaseReferences:
		return opts.CheckReferences || (opts.CheckConnectivity && useRefRoots)
	case PhaseHistory:
		return opts.CheckHistory || (opts.CheckConnectivity && useHistoryRoots)
	case PhaseIndexes:
		return opts.CheckIndexes || (opts.CheckConnectivity && useIndexRoots)
	case PhaseConnectivity:
		return opts.CheckConnectivity
	case PhaseMultiPackIndex:
		return opts.CheckMultiPackIndex
	case PhaseCommitGraph:
		return opts.CheckCommitGraph
	case PhaseBitmaps:
		return opts.CheckBitmaps
	default:
		return false
	}
}

func plannedPhases(opts Options) []PhaseKind {
	var out []PhaseKind
	for _, pk := range allPhaseOrder() {
		if isPhaseActive(opts, pk) {
			out = append(out, pk)
		}
	}
	return out
}

func filterActivePhases(opts Options, phases []PhaseKind) []PhaseKind {
	var out []PhaseKind
	for _, pk := range phases {
		if isPhaseActive(opts, pk) {
			out = append(out, pk)
		}
	}
	return out
}

func wrapInterrupted(rep Report, remaining []PhaseKind, cause error) (Report, error) {
	return Report{}, &IncompleteCheckError{
		Report:    rep.Clone(),
		Remaining: slices.Clone(remaining),
		Cause:     cause,
	}
}

// Check runs a read-only integrity check over parts under opts, validating
// option combinations and hash-format coherence before reading storage.
func Check(ctx context.Context, parts Parts, opts Options) (Report, error) {
	if ctx == nil {
		panic("fsck: nil context.Context in Check is misuse")
	}

	format, err := validateAndInferPartsFormat(parts, opts)
	if err != nil {
		return Report{}, err
	}
	pol, err := resolveOptions(format, opts)
	if err != nil {
		return Report{}, err
	}

	// Never trigger lazy promisor fetches during any read.
	noFetchCtx := promisor.WithoutFetch(ctx)

	st, err := newCheckState(noFetchCtx, format, parts, opts, pol)
	if err != nil {
		return Report{}, err
	}

	allPhases := allPhaseOrder()
	phaseIdx := 0
	recordPhase := func(pk PhaseKind, status PhaseStatus, detail string) {
		st.report.Phases = append(st.report.Phases, CheckPhase{
			Phase:  pk,
			Status: status,
			Detail: detail,
		})
		phaseIdx++
	}
	failAt := func(pk PhaseKind, cause error) (Report, error) {
		st.report.Phases = append(st.report.Phases, CheckPhase{
			Phase:  pk,
			Status: PhaseInterrupted,
			Detail: cause.Error(),
		})
		st.finalizePartialCollections()
		return wrapInterrupted(st.report, filterActivePhases(opts, allPhases[phaseIdx:]), cause)
	}

	if cErr := checkContext(noFetchCtx); cErr != nil {
		return wrapInterrupted(st.report, plannedPhases(opts), cErr)
	}

	needObjects := opts.CheckObjectIdentity || opts.CheckObjectContent || opts.CheckPhysical ||
		opts.CheckConnectivity || opts.CheckMultiPackIndex || opts.CheckCommitGraph || opts.CheckBitmaps
	if needObjects && len(st.sources) == 0 {
		return Report{}, &InvalidOptionsError{
			Field:  "LocalObjects",
			Reason: "LocalObjects reader is required for selected object, connectivity, or accelerator checks",
		}
	}

	// Load shallow and promisor boundaries when object or reference/history/index checks need them.
	if len(st.sources) > 0 {
		if err := st.loadBoundaries(noFetchCtx); err != nil {
			firstActive := PhaseObjectEnumeration
			if active := plannedPhases(opts); len(active) > 0 {
				firstActive = active[0]
			}
			return failAt(firstActive, err)
		}
	}

	// 1. Object Enumeration
	needEnum := opts.CheckObjectIdentity || opts.CheckObjectContent ||
		(opts.CheckConnectivity && (!opts.ConnectivityOnly || opts.EvaluateDangling || opts.ReportDangling || opts.ReportUnreachable))
	if needEnum {
		if err := st.enumerateSources(noFetchCtx); err != nil {
			if errors.Is(err, object.ErrCapabilityUnavailable) {
				return Report{}, err
			}
			return failAt(PhaseObjectEnumeration, err)
		}
		if st.enumerationDamaged {
			recordPhase(PhaseObjectEnumeration, PhaseBlocked, "one or more object sources encountered pack or index damage during enumeration")
		} else {
			recordPhase(PhaseObjectEnumeration, PhaseCompleted, "")
		}
	} else {
		recordPhase(PhaseObjectEnumeration, PhaseOmitted, "")
	}

	// 2. Physical Copies
	if opts.CheckPhysical {
		status, pErr := st.verifyPhysicalSources(noFetchCtx)
		if pErr != nil {
			if errors.Is(pErr, object.ErrCapabilityUnavailable) {
				return Report{}, pErr
			}
			return failAt(PhasePhysicalCopies, pErr)
		}
		recordPhase(PhasePhysicalCopies, status, "")
	} else {
		recordPhase(PhasePhysicalCopies, PhaseOmitted, "")
	}

	// 3 & 4. Object Identity & Raw Object Content
	if opts.CheckObjectIdentity || opts.CheckObjectContent {
		if err := st.checkEnumeratedObjects(noFetchCtx); err != nil {
			if !opts.CheckObjectIdentity {
				recordPhase(PhaseObjectIdentity, PhaseOmitted, "")
				return failAt(PhaseObjectContent, err)
			}
			return failAt(PhaseObjectIdentity, err)
		}
		if opts.CheckObjectIdentity {
			if st.identityPhaseBlocked {
				recordPhase(PhaseObjectIdentity, PhaseBlocked, "object identity checks were partially blocked by pack or index damage")
			} else {
				recordPhase(PhaseObjectIdentity, PhaseCompleted, "")
			}
		} else {
			recordPhase(PhaseObjectIdentity, PhaseOmitted, "")
		}
		if opts.CheckObjectContent {
			if st.contentPhaseBlocked {
				recordPhase(PhaseObjectContent, PhaseBlocked, "object content checks were partially blocked by pack or index damage")
			} else {
				recordPhase(PhaseObjectContent, PhaseCompleted, "")
			}
		} else {
			recordPhase(PhaseObjectContent, PhaseOmitted, "")
		}
	} else {
		recordPhase(PhaseObjectIdentity, PhaseOmitted, "")
		recordPhase(PhaseObjectContent, PhaseOmitted, "")
	}

	// 5. Contextual Metadata (.gitmodules / .gitattributes)
	if opts.CheckObjectContent {
		if err := st.evaluateMetadataTargets(noFetchCtx); err != nil {
			return failAt(PhaseMetadataContext, err)
		}
		if st.metadataPhaseBlocked {
			recordPhase(PhaseMetadataContext, PhaseBlocked, "contextual metadata checks were partially blocked by pack or index damage")
		} else {
			recordPhase(PhaseMetadataContext, PhaseCompleted, "")
		}
	} else {
		recordPhase(PhaseMetadataContext, PhaseOmitted, "")
	}

	// 6. References
	if opts.CheckReferences || (opts.CheckConnectivity && st.useRefRoots()) {
		hasRefs := len(st.collectRefViews()) > 0
		if err := st.checkReferencesAndRoots(noFetchCtx); err != nil {
			return failAt(PhaseReferences, err)
		}
		if opts.CheckReferences {
			if !hasRefs {
				recordPhase(PhaseReferences, PhaseAbsent, "")
			} else if st.refPhaseBlocked {
				recordPhase(PhaseReferences, PhaseBlocked, "reference checks were partially blocked by reference or object source damage")
			} else {
				recordPhase(PhaseReferences, PhaseCompleted, "")
			}
		} else {
			recordPhase(PhaseReferences, PhaseOmitted, "")
		}
	} else {
		recordPhase(PhaseReferences, PhaseOmitted, "")
	}

	// 7. Reflog History
	if opts.CheckHistory || (opts.CheckConnectivity && st.useHistoryRoots()) {
		hasRefs := len(st.collectRefViews()) > 0
		if err := st.checkHistoryAndRoots(noFetchCtx); err != nil {
			return failAt(PhaseHistory, err)
		}
		if opts.CheckHistory {
			if !hasRefs {
				recordPhase(PhaseHistory, PhaseAbsent, "")
			} else if st.historyPhaseBlocked {
				recordPhase(PhaseHistory, PhaseBlocked, "reflog history checks were partially blocked by reference or object source damage")
			} else {
				recordPhase(PhaseHistory, PhaseCompleted, "")
			}
		} else {
			recordPhase(PhaseHistory, PhaseOmitted, "")
		}
	} else {
		recordPhase(PhaseHistory, PhaseOmitted, "")
	}

	// 8. Worktree & Standalone Indexes
	if opts.CheckIndexes || (opts.CheckConnectivity && st.useIndexRoots()) {
		hasIdx := len(st.collectIndexTargets()) > 0
		if err := st.checkIndexesAndRoots(noFetchCtx); err != nil {
			return failAt(PhaseIndexes, err)
		}
		if opts.CheckIndexes {
			if !hasIdx {
				recordPhase(PhaseIndexes, PhaseAbsent, "")
			} else if st.indexPhaseBlocked {
				recordPhase(PhaseIndexes, PhaseBlocked, "index target checks were partially blocked by object source damage")
			} else {
				recordPhase(PhaseIndexes, PhaseCompleted, "")
			}
		} else {
			recordPhase(PhaseIndexes, PhaseOmitted, "")
		}
	} else {
		recordPhase(PhaseIndexes, PhaseOmitted, "")
	}

	// 9. Connectivity, Reachability Roots, Unreachable, Dangling, & Provenance Naming
	if opts.CheckConnectivity {
		status, detail, cErr := st.runConnectivity(noFetchCtx)
		if cErr != nil {
			return failAt(PhaseConnectivity, cErr)
		}
		recordPhase(PhaseConnectivity, status, detail)
	} else {
		recordPhase(PhaseConnectivity, PhaseOmitted, "")
	}

	// 10. Multi-Pack-Index
	if opts.CheckMultiPackIndex {
		status, mErr := st.verifyMIDXSources(noFetchCtx)
		if mErr != nil {
			if errors.Is(mErr, object.ErrCapabilityUnavailable) {
				return Report{}, mErr
			}
			return failAt(PhaseMultiPackIndex, mErr)
		}
		recordPhase(PhaseMultiPackIndex, status, "")
	} else {
		for i := range st.report.Sources {
			st.report.Sources[i].MIDXStatus = PhaseOmitted
		}
		recordPhase(PhaseMultiPackIndex, PhaseOmitted, "")
	}

	// 11. Commit-Graph
	if opts.CheckCommitGraph {
		status, cgErr := st.verifyCommitGraphSources(noFetchCtx)
		if cgErr != nil {
			if errors.Is(cgErr, object.ErrCapabilityUnavailable) {
				return Report{}, cgErr
			}
			return failAt(PhaseCommitGraph, cgErr)
		}
		recordPhase(PhaseCommitGraph, status, "")
	} else {
		for i := range st.report.Sources {
			st.report.Sources[i].CommitGraphStatus = PhaseOmitted
		}
		recordPhase(PhaseCommitGraph, PhaseOmitted, "")
	}

	// 12. Reachability Bitmaps
	if opts.CheckBitmaps {
		status, bErr := st.verifyBitmapSources(noFetchCtx)
		if bErr != nil {
			if errors.Is(bErr, object.ErrCapabilityUnavailable) {
				return Report{}, bErr
			}
			return failAt(PhaseBitmaps, bErr)
		}
		recordPhase(PhaseBitmaps, status, "")
	} else {
		for i := range st.report.Sources {
			st.report.Sources[i].BitmapStatus = PhaseOmitted
		}
		recordPhase(PhaseBitmaps, PhaseOmitted, "")
	}

	st.finalizePartialCollections()
	return st.report.Clone(), nil
}

func isScopedPhaseActive(opts Options, pk PhaseKind) bool {
	switch pk {
	case PhaseObjectIdentity:
		return opts.CheckObjectIdentity
	case PhaseObjectContent, PhaseMetadataContext:
		return opts.CheckObjectContent
	case PhaseConnectivity:
		return opts.CheckConnectivity
	default:
		return false
	}
}

func filterScopedActivePhases(opts Options, phases []PhaseKind) []PhaseKind {
	var out []PhaseKind
	for _, pk := range phases {
		if isScopedPhaseActive(opts, pk) {
			out = append(out, pk)
		}
	}
	return out
}

func validateAndInferScopedObjectsFormat(objs object.Reader, ids []object.ID, opts Options) (object.Format, error) {
	fmtFound := object.FormatUnset
	checkFmt := func(field string, f object.Format) error {
		if f == object.FormatUnset {
			return nil
		}
		if !f.Valid() {
			return &InvalidOptionsError{
				Field:  field,
				Reason: fmt.Sprintf("invalid object format %v", f),
			}
		}
		if fmtFound == object.FormatUnset {
			fmtFound = f
			return nil
		}
		if f != fmtFound {
			return &InvalidOptionsError{
				Field:  field,
				Reason: fmt.Sprintf("hash format %s disagrees with %s", f, fmtFound),
			}
		}
		return nil
	}

	if f, ok := object.UnwrapAs[object.Formatter](objs); ok {
		if err := checkFmt("Objects", f.Format()); err != nil {
			return object.FormatUnset, err
		}
	}
	if opts.IncludeAlternates {
		if spp, ok := object.UnwrapAs[object.SourcePartitionProvider](objs); ok {
			for i, alt := range spp.AlternateObjectSources() {
				if alt == nil {
					continue
				}
				if f, ok := object.UnwrapAs[object.Formatter](alt); ok {
					if err := checkFmt(fmt.Sprintf("Objects.Alternates[%d]", i), f.Format()); err != nil {
						return object.FormatUnset, err
					}
				}
			}
		}
	}
	for _, id := range ids {
		if !id.IsSet() || id.IsNull() || !id.Format().Valid() {
			return object.FormatUnset, &InvalidOptionsError{
				Field:  "IDs",
				Reason: "object ID must be set and non-null",
			}
		}
		if err := checkFmt("IDs", id.Format()); err != nil {
			return object.FormatUnset, err
		}
	}
	for _, id := range opts.SkipIDs {
		if id.IsSet() && id.Format().Valid() {
			if err := checkFmt("Options.SkipIDs", id.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	for _, id := range opts.ExplicitRoots {
		if id.IsSet() && id.Format().Valid() {
			if err := checkFmt("Options.ExplicitRoots", id.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	if !fmtFound.Valid() {
		fmtFound = object.SHA1
	}
	return fmtFound, nil
}

// CheckObjects runs a scoped read-only integrity check strictly over ids using
// objs to read those objects and to resolve outgoing links and contextual
// `.gitmodules`/`.gitattributes` blobs without enumerating the full object
// store or scanning physical packs/sidecars.
func CheckObjects(ctx context.Context, objs object.Reader, ids []object.ID, opts Options) (Report, error) {
	if ctx == nil {
		panic("fsck: nil context.Context in CheckObjects is misuse")
	}
	if objs == nil {
		return Report{}, &InvalidOptionsError{
			Field:  "Objects",
			Reason: "non-nil object.Reader is required",
		}
	}

	format, err := validateAndInferScopedObjectsFormat(objs, ids, opts)
	if err != nil {
		return Report{}, err
	}
	pol, err := resolveOptions(format, opts)
	if err != nil {
		return Report{}, err
	}
	if opts.RequirePhysical {
		return Report{}, &InvalidOptionsError{
			Field:  "RequirePhysical",
			Reason: "CheckObjects omits full-store physical pack/loose verification",
		}
	}
	if opts.RequireMultiPackIndex {
		return Report{}, &InvalidOptionsError{
			Field:  "RequireMultiPackIndex",
			Reason: "CheckObjects omits full-store multi-pack-index verification",
		}
	}
	if opts.RequireCommitGraph {
		return Report{}, &InvalidOptionsError{
			Field:  "RequireCommitGraph",
			Reason: "CheckObjects omits full-store commit-graph verification",
		}
	}
	if opts.RequireBitmaps {
		return Report{}, &InvalidOptionsError{
			Field:  "RequireBitmaps",
			Reason: "CheckObjects omits full-store bitmap verification",
		}
	}
	if !opts.CheckObjectIdentity && !opts.CheckObjectContent && !opts.CheckConnectivity {
		return Report{}, &InvalidOptionsError{
			Field:  "Scope",
			Reason: "CheckObjects requires at least one of CheckObjectIdentity, CheckObjectContent, or CheckConnectivity",
		}
	}

	scopedOpts := opts
	scopedOpts.CheckPhysical = false
	scopedOpts.CheckReferences = false
	scopedOpts.ReferenceRoots = false
	scopedOpts.CheckHistory = false
	scopedOpts.HistoryRoots = false
	scopedOpts.CheckIndexes = false
	scopedOpts.IndexRoots = false
	scopedOpts.CacheRoots = false
	scopedOpts.CheckMultiPackIndex = false
	scopedOpts.CheckCommitGraph = false
	scopedOpts.CheckBitmaps = false
	scopedOpts.EvaluateDangling = false
	scopedOpts.ReportDangling = false
	scopedOpts.ReportUnreachable = false
	scopedOpts.LikeGitEmptyRoots = false

	noFetchCtx := promisor.WithoutFetch(ctx)
	parts := Parts{
		Format:       format,
		LocalObjects: objs,
	}
	st, err := newCheckState(noFetchCtx, format, parts, scopedOpts, pol)
	if err != nil {
		return Report{}, err
	}
	st.scopedTargets = true

	targetIDs := object.NormalizeIDSet(ids)
	defaultSrc := objectSource{scope: SourceLocal, altIndex: 0}
	if len(st.sources) > 0 {
		defaultSrc = st.sources[0]
	}
	for _, id := range targetIDs {
		st.seedProvisionalObjectRecord(id, defaultSrc)
	}
	for i := range st.report.Sources {
		st.report.Sources[i].MIDXStatus = PhaseOmitted
		st.report.Sources[i].CommitGraphStatus = PhaseOmitted
		st.report.Sources[i].BitmapStatus = PhaseOmitted
	}

	allPhases := allPhaseOrder()
	phaseIdx := 0
	recordPhase := func(pk PhaseKind, status PhaseStatus, detail string) {
		st.report.Phases = append(st.report.Phases, CheckPhase{
			Phase:  pk,
			Status: status,
			Detail: detail,
		})
		phaseIdx++
	}
	failAt := func(pk PhaseKind, cause error) (Report, error) {
		st.report.Phases = append(st.report.Phases, CheckPhase{
			Phase:  pk,
			Status: PhaseInterrupted,
			Detail: cause.Error(),
		})
		st.finalizePartialCollections()
		return wrapInterrupted(st.report, filterScopedActivePhases(scopedOpts, allPhases[phaseIdx:]), cause)
	}

	if cErr := checkContext(noFetchCtx); cErr != nil {
		return wrapInterrupted(st.report, filterScopedActivePhases(scopedOpts, allPhases), cErr)
	}

	if len(st.sources) > 0 {
		if err := st.loadBoundaries(noFetchCtx); err != nil {
			active := filterScopedActivePhases(scopedOpts, allPhases)
			return failAt(active[0], err)
		}
	}

	// 1 & 2. Full-store enumeration and physical-copy sweeps are intentionally omitted.
	recordPhase(PhaseObjectEnumeration, PhaseOmitted, "")
	recordPhase(PhasePhysicalCopies, PhaseOmitted, "")

	// 3 & 4. Object Identity & Raw Object Content over targetIDs.
	if scopedOpts.CheckObjectIdentity || scopedOpts.CheckObjectContent {
		if err := st.checkEnumeratedObjects(noFetchCtx); err != nil {
			if !scopedOpts.CheckObjectIdentity {
				recordPhase(PhaseObjectIdentity, PhaseOmitted, "")
				return failAt(PhaseObjectContent, err)
			}
			return failAt(PhaseObjectIdentity, err)
		}
		if scopedOpts.CheckObjectIdentity {
			if st.identityPhaseBlocked {
				recordPhase(PhaseObjectIdentity, PhaseBlocked, "object identity checks were partially blocked by pack or index damage")
			} else {
				recordPhase(PhaseObjectIdentity, PhaseCompleted, "")
			}
		} else {
			recordPhase(PhaseObjectIdentity, PhaseOmitted, "")
		}
		if scopedOpts.CheckObjectContent {
			if st.contentPhaseBlocked {
				recordPhase(PhaseObjectContent, PhaseBlocked, "object content checks were partially blocked by pack or index damage")
			} else {
				recordPhase(PhaseObjectContent, PhaseCompleted, "")
			}
		} else {
			recordPhase(PhaseObjectContent, PhaseOmitted, "")
		}
	} else {
		recordPhase(PhaseObjectIdentity, PhaseOmitted, "")
		recordPhase(PhaseObjectContent, PhaseOmitted, "")
	}

	// 5. Contextual Metadata (.gitmodules / .gitattributes) referenced by checked trees.
	if scopedOpts.CheckObjectContent {
		if err := st.evaluateMetadataTargets(noFetchCtx); err != nil {
			return failAt(PhaseMetadataContext, err)
		}
		if st.metadataPhaseBlocked {
			recordPhase(PhaseMetadataContext, PhaseBlocked, "contextual metadata checks were partially blocked by pack or index damage")
		} else {
			recordPhase(PhaseMetadataContext, PhaseCompleted, "")
		}
	} else {
		recordPhase(PhaseMetadataContext, PhaseOmitted, "")
	}

	// 6–8. References, History, and Indexes are omitted in CheckObjects.
	recordPhase(PhaseReferences, PhaseOmitted, "")
	recordPhase(PhaseHistory, PhaseOmitted, "")
	recordPhase(PhaseIndexes, PhaseOmitted, "")

	// 9. Scoped outgoing-link connectivity over targetIDs against objs.
	if scopedOpts.CheckConnectivity {
		status, detail, cErr := st.runScopedConnectivity(noFetchCtx, targetIDs)
		if cErr != nil {
			return failAt(PhaseConnectivity, cErr)
		}
		recordPhase(PhaseConnectivity, status, detail)
	} else {
		recordPhase(PhaseConnectivity, PhaseOmitted, "")
	}

	// 10–12. Store-wide accelerators are omitted in CheckObjects.
	recordPhase(PhaseMultiPackIndex, PhaseOmitted, "")
	recordPhase(PhaseCommitGraph, PhaseOmitted, "")
	recordPhase(PhaseBitmaps, PhaseOmitted, "")

	st.finalizePartialCollections()
	return st.report.Clone(), nil
}

func validateAndInferPartsFormat(parts Parts, opts Options) (object.Format, error) {
	fmtFound := parts.Format
	if fmtFound != object.FormatUnset && !fmtFound.Valid() {
		return object.FormatUnset, &InvalidOptionsError{
			Field:  "Parts.Format",
			Reason: fmt.Sprintf("invalid object format %v", fmtFound),
		}
	}
	checkFmt := func(field string, f object.Format) error {
		if f == object.FormatUnset {
			return nil
		}
		if !f.Valid() {
			return &InvalidOptionsError{
				Field:  field,
				Reason: fmt.Sprintf("invalid object format %v", f),
			}
		}
		if fmtFound == object.FormatUnset {
			fmtFound = f
			return nil
		}
		if f != fmtFound {
			return &InvalidOptionsError{
				Field:  field,
				Reason: fmt.Sprintf("hash format %s disagrees with %s", f, fmtFound),
			}
		}
		return nil
	}

	if parts.LocalObjects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](parts.LocalObjects); ok {
			if err := checkFmt("Parts.LocalObjects", f.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	for i, alt := range parts.AlternateObjects {
		if alt == nil {
			continue
		}
		if f, ok := object.UnwrapAs[object.Formatter](alt); ok {
			if err := checkFmt(fmt.Sprintf("Parts.AlternateObjects[%d]", i), f.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	if parts.References != nil {
		if err := checkFmt("Parts.References", parts.References.Format()); err != nil {
			return object.FormatUnset, err
		}
	}
	if parts.Index != nil {
		if err := checkFmt("Parts.Index", parts.Index.Format()); err != nil {
			return object.FormatUnset, err
		}
	}
	for i, wt := range parts.Worktrees {
		if wt.References != nil {
			if err := checkFmt(fmt.Sprintf("Parts.Worktrees[%d].References", i), wt.References.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
		if wt.Index != nil {
			if err := checkFmt(fmt.Sprintf("Parts.Worktrees[%d].Index", i), wt.Index.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	for _, id := range opts.SkipIDs {
		if id.IsSet() && id.Format().Valid() {
			if err := checkFmt("Options.SkipIDs", id.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	for _, id := range opts.ExplicitRoots {
		if id.IsSet() && id.Format().Valid() {
			if err := checkFmt("Options.ExplicitRoots", id.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	if !fmtFound.Valid() {
		fmtFound = object.SHA1
	}
	return fmtFound, nil
}

func newCheckState(
	ctx context.Context,
	format object.Format,
	parts Parts,
	opts Options,
	pol resolvedPolicies,
) (*checkState, error) {
	var sources []objectSource
	var readers []object.Reader

	local := parts.LocalObjects
	var discoveredAlts []object.Reader
	if local != nil {
		if spp, ok := object.UnwrapAs[object.SourcePartitionProvider](local); ok {
			discoveredAlts = spp.AlternateObjectSources()
			if loc := spp.LocalObjectSource(); loc != nil {
				local = loc
			} else if len(discoveredAlts) > 0 {
				local = emptyLocalReader{format: format}
			}
		}
		sources = append(sources, objectSource{scope: SourceLocal, altIndex: 0, reader: local})
		readers = append(readers, local)
	}
	if opts.IncludeAlternates {
		altIdx := 0
		var visited []object.Reader
		addUniqueAlt := func(r object.Reader) {
			if r == nil {
				return
			}
			for _, prev := range readers {
				if sameComparableInterface(prev, r) {
					return
				}
			}
			sources = append(sources, objectSource{scope: SourceAlternate, altIndex: altIdx, reader: r})
			readers = append(readers, r)
			altIdx++
		}
		var visitAlt func(r object.Reader, depth int)
		visitAlt = func(r object.Reader, depth int) {
			if r == nil || depth > 16 {
				return
			}
			for _, v := range visited {
				if sameComparableInterface(v, r) {
					return
				}
			}
			visited = append(visited, r)
			if spp, ok := object.UnwrapAs[object.SourcePartitionProvider](r); ok {
				loc := spp.LocalObjectSource()
				subAlts := spp.AlternateObjectSources()
				if loc != nil {
					if sameComparableInterface(loc, r) {
						addUniqueAlt(r)
					} else {
						visitAlt(loc, depth+1)
					}
				} else if len(subAlts) == 0 {
					addUniqueAlt(r)
				}
				for _, sa := range subAlts {
					visitAlt(sa, depth+1)
				}
				return
			}
			addUniqueAlt(r)
		}
		for _, alt := range slices.Concat(discoveredAlts, parts.AlternateObjects) {
			visitAlt(alt, 0)
		}
	}

	var selectedReader object.Reader
	if len(sources) > 0 {
		selectedReader = sequentialReader{format: format, sources: sources}
	}

	summaries := make([]SourceSummary, len(sources))
	for i, s := range sources {
		summaries[i] = SourceSummary{
			Scope:          s.scope,
			AlternateIndex: s.altIndex,
		}
	}

	st := &checkState{
		activeCtx:                  ctx,
		format:                     format,
		parts:                      parts,
		opts:                       opts,
		pol:                        pol,
		sources:                    sources,
		selectedReader:             selectedReader,
		objects:                    make(map[object.ID]*objectRecord),
		checkedSet:                 make(map[object.ID]bool),
		skippedUsed:                make(map[object.ID]bool),
		reportedReadDamage:         make(map[object.ID]bool),
		reportedPhysicalCopyDamage: make(map[object.ID]bool),
		reportedHashMismatch:       make(map[hashMismatchKey]bool),
		reportedBrokenLinks:        make(map[brokenLinkKey]bool),
		reportedMissingObjs:        make(map[object.ID]bool),
		seenPromised:               make(map[promisedKey]bool),
		seenUnborn:                 make(map[UnbornReference]bool),
		seenTags:                   make(map[object.ID]bool),
		seenRootCommits:            make(map[object.ID]bool),
		metadataByKey:              make(map[metadataKey]int),
		cachedMetaBlobs:            make(map[object.ID][]byte),
		pendingEnumDamage:          make([]error, len(sources)),
		recordedScanDamage:         make(map[scanDamageKey]bool),
		rootSeedByID:               make(map[object.ID]string),
		report: Report{
			Format:          format,
			Sources:         summaries,
			ExcludedSkipSet: slices.Clone(pol.skipSorted),
		},
	}
	return st, nil
}

func (st *checkState) loadBoundaries(ctx context.Context) error {
	var boundaryIDs []object.ID
	if st.parts.Shallow != nil {
		b, err := shallow.ResolveBoundary(ctx, st.format, st.parts.Shallow, nil)
		if err != nil {
			return err
		}
		boundaryIDs = append(boundaryIDs, b...)
	}
	for _, src := range st.sources {
		b, err := shallow.ResolveBoundary(ctx, st.format, nil, src.reader)
		if err != nil {
			return err
		}
		boundaryIDs = append(boundaryIDs, b...)
	}
	boundaryIDs = object.NormalizeIDSet(boundaryIDs)
	if len(boundaryIDs) > 0 {
		st.shallowSet = make(map[object.ID]bool, len(boundaryIDs))
		for _, id := range boundaryIDs {
			st.shallowSet[id] = true
		}
		st.shallowSource = shallow.StaticSource(boundaryIDs...)
	} else {
		st.shallowSource = st.parts.Shallow
	}

	var promSources []promisor.Source
	addPromSource := func(ps promisor.Source) {
		if ps == nil {
			return
		}
		for _, prev := range promSources {
			if sameComparableInterface(prev, ps) {
				return
			}
		}
		promSources = append(promSources, ps)
	}
	if st.parts.Promisor != nil {
		st.promisorActive = true
		addPromSource(st.parts.Promisor)
	}
	if st.parts.PromisorActive {
		st.promisorActive = true
	}
	for _, src := range st.sources {
		ps, hasPS := object.UnwrapAs[promisor.Source](src.reader)
		if !hasPS {
			continue
		}
		if pcr, hasPCR := object.UnwrapAs[promisor.ConfiguredReporter](src.reader); hasPCR {
			if pcr.PromisorConfigured() || st.parts.PromisorActive || st.parts.Promisor != nil {
				st.promisorActive = true
				addPromSource(ps)
			}
		} else {
			// Standalone PromisorSource without directory config gating (e.g., promisor.NewStore).
			st.promisorActive = true
			addPromSource(ps)
		}
	}
	if st.promisorActive && len(promSources) > 0 {
		if len(promSources) == 1 {
			st.promisorSource = promSources[0]
		} else {
			st.promisorSource = unionPromisorSource{sources: promSources}
		}
	}
	return nil
}

func (st *checkState) activePromisorSource() promisor.Source {
	if !st.promisorActive {
		return nil
	}
	return st.promisorSource
}

func (st *checkState) ensurePromisorSets(ctx context.Context) error {
	if !st.promisorActive || st.promisorLoaded || st.promisorSource == nil {
		return nil
	}
	st.promisorLoaded = true
	pObjs, err := st.promisorSource.PromisorObjects(ctx)
	if err != nil {
		return err
	}
	pIDs, err := st.promisorSource.PromisedIDs(ctx)
	if err != nil {
		return err
	}
	st.promisorObjs = make(map[object.ID]bool, len(pObjs))
	for _, id := range pObjs {
		st.promisorObjs[id] = true
	}
	st.promisedIDs = make(map[object.ID]bool, len(pIDs))
	for _, id := range pIDs {
		st.promisedIDs[id] = true
	}
	return nil
}

func (st *checkState) isPromisedObject(ctx context.Context, id object.ID) (bool, error) {
	if !st.promisorActive || st.promisorSource == nil || !id.IsSet() || id.IsNull() {
		return false, nil
	}
	if err := st.ensurePromisorSets(ctx); err != nil {
		return false, err
	}
	if st.promisorObjs[id] || st.promisedIDs[id] {
		return true, nil
	}
	return false, nil
}

func (st *checkState) isPromisorMarked(ctx context.Context, id object.ID) (bool, error) {
	if !st.promisorActive || st.promisorSource == nil || !id.IsSet() || id.IsNull() {
		return false, nil
	}
	if err := st.ensurePromisorSets(ctx); err != nil {
		return false, err
	}
	return st.promisorObjs[id], nil
}

func (st *checkState) seedProvisionalObjectRecord(id object.ID, fallback objectSource) {
	if _, ok := st.objects[id]; ok {
		return
	}
	scope := fallback.scope
	if scope == "" {
		scope = SourceLocal
	}
	st.objects[id] = &objectRecord{
		id:             id,
		source:         scope,
		altIndex:       fallback.altIndex,
		sourceResolved: false,
	}
}

func (st *checkState) ensureObjectRecord(id object.ID, src objectSource) *objectRecord {
	if rec, ok := st.objects[id]; ok {
		if !rec.sourceResolved && src.scope != "" {
			rec.source = src.scope
			rec.altIndex = src.altIndex
			rec.sourceResolved = true
		}
		return rec
	}
	scope := src.scope
	resolved := scope != ""
	if scope == "" {
		scope = SourceLocal
	}
	rec := &objectRecord{
		id:             id,
		source:         scope,
		altIndex:       src.altIndex,
		sourceResolved: resolved,
	}
	st.objects[id] = rec
	return rec
}

func (st *checkState) markCheckedObject(id object.ID) {
	if !id.IsSet() || id.IsNull() {
		return
	}
	if st.skippedUsed[id] || (st.opts.CheckObjectContent && st.pol.skipSet[id]) {
		return
	}
	st.checkedSet[id] = true
}

func (st *checkState) sortedHeldIDs() []object.ID {
	ids := slices.Collect(maps.Keys(st.objects))
	object.SortIDs(ids)
	return ids
}

func (st *checkState) recordPromised(obs PromisedObservation) {
	k := promisedKey{
		id:      obs.ObjectID,
		src:     obs.SourceID,
		ref:     obs.RefName,
		idxPath: obs.IndexPath,
		view:    obs.View,
	}
	if st.seenPromised[k] {
		return
	}
	st.seenPromised[k] = true
	st.report.Promised = append(st.report.Promised, obs)
}

func (st *checkState) recordUnborn(u UnbornReference) {
	if st.seenUnborn[u] {
		return
	}
	st.seenUnborn[u] = true
	st.report.UnbornRefs = append(st.report.UnbornRefs, u)
}

func (st *checkState) addRootSeed(id object.ID, provenance string) {
	if !id.IsSet() || id.IsNull() {
		return
	}
	if _, exists := st.rootSeedByID[id]; !exists {
		st.rootSeedByID[id] = provenance
		st.rootSeeds = append(st.rootSeeds, rootSeed{id: id, root: provenance})
	} else if st.rootSeedByID[id] == "" && provenance != "" {
		st.rootSeedByID[id] = provenance
		for i := range st.rootSeeds {
			if st.rootSeeds[i].id == id {
				st.rootSeeds[i].root = provenance
				break
			}
		}
	}
}

func (st *checkState) readSelectedObject(ctx context.Context, id object.ID) (object.Object, objectSource, error) {
	if sr, ok := st.selectedReader.(sequentialReader); ok {
		return sr.objectWithSource(ctx, id)
	}
	obj, err := st.selectedReader.Object(ctx, id)
	return obj, objectSource{scope: SourceLocal}, err
}

func (st *checkState) recordMissingTargetObject(id object.ID, scope SourceScope, altIdx int) {
	if !id.IsSet() || st.reportedMissingObjs[id] {
		return
	}
	st.reportedMissingObjs[id] = true
	st.report.Findings = append(st.report.Findings, Finding{
		Category:          CategoryMissing,
		DefaultSeverity:   check.SeverityError,
		EffectiveSeverity: check.SeverityError,
		Subject:           SubjectObject,
		Source:            scope,
		AlternateIndex:    altIdx,
		ObjectID:          id,
		Detail:            "target object is missing",
	})
}

func (st *checkState) lookupObjectKind(ctx context.Context, id object.ID) (bool, object.Kind, bool, error) {
	if st.selectedReader == nil || !id.IsSet() || id.IsNull() {
		return false, object.KindInvalid, false, nil
	}
	if rec, ok := st.objects[id]; ok && rec.hasKind {
		return true, rec.kind, false, nil
	}
	obj, servedSrc, err := st.readSelectedObject(ctx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return false, object.KindInvalid, false, nil
		}
		if st.isIndeterminateLookupDamage(id, err) {
			st.ensureScanDamageRecorded(id, err)
			return false, object.KindInvalid, true, nil
		}
		if isObjectDataDamage(err) {
			st.ensureObjectRecord(id, servedSrc)
			st.recordObjectReadDamage(id, err)
			return false, object.KindInvalid, false, nil
		}
		return false, object.KindInvalid, false, err
	}
	kind := obj.Kind()
	rec := st.ensureObjectRecord(id, servedSrc)
	rec.hasKind = true
	rec.kind = kind
	return true, kind, false, nil
}

func (st *checkState) loadLinksForConnectivity(ctx context.Context, id object.ID) (*objectRecord, bool, error) {
	if rec, ok := st.objects[id]; ok && (rec.linksParsed || rec.linksBroken) {
		return rec, true, nil
	}
	obj, servedSrc, err := st.readSelectedObject(ctx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return nil, false, nil
		}
		if st.isIndeterminateLookupDamage(id, err) {
			st.ensureScanDamageRecorded(id, err)
			st.linksIndeterminate = true
			return nil, false, nil
		}
		if isObjectDataDamage(err) {
			rec := st.ensureObjectRecord(id, servedSrc)
			st.recordObjectReadDamage(id, err)
			rec.linksBroken = true
			return rec, true, nil
		}
		return nil, false, err
	}
	kind := obj.Kind()
	rec := st.ensureObjectRecord(id, servedSrc)
	rec.hasKind = true
	rec.kind = kind
	if kind == object.KindBlob {
		rec.linksParsed = true
		return rec, true, nil
	}
	raw, err := object.ReadAll(ctx, obj)
	if err != nil {
		if isSourcePackScanDamage(err) {
			st.ensureScanDamageRecorded(id, err)
			st.linksIndeterminate = true
			return nil, false, nil
		}
		if isObjectDataDamage(err) {
			st.recordObjectReadDamage(id, err)
			rec.linksBroken = true
			return rec, true, nil
		}
		return nil, false, err
	}
	if err := st.inspectObjectSemantics(objectSource{scope: rec.source, altIndex: rec.altIndex}, id, kind, raw, false); err != nil {
		return nil, false, err
	}
	return rec, true, nil
}

func (st *checkState) emitBrokenAndMissingLink(srcID object.ID, srcKind object.Kind, link object.Link) {
	srcScope, altIdx := st.sourceOf(srcID)
	bk := brokenLinkKey{src: srcID, dst: link.ID}
	if !st.reportedBrokenLinks[bk] {
		st.reportedBrokenLinks[bk] = true
		st.report.Findings = append(st.report.Findings, Finding{
			Category:          CategoryBrokenLink,
			DefaultSeverity:   check.SeverityError,
			EffectiveSeverity: check.SeverityError,
			Subject:           SubjectObject,
			Source:            srcScope,
			AlternateIndex:    altIdx,
			ObjectID:          link.ID,
			SourceID:          srcID,
			SourceKind:        srcKind,
			ExpectedKind:      link.ExpectedKind,
			Detail:            "broken link to missing target object",
		})
	}
	if !st.reportedMissingObjs[link.ID] {
		st.reportedMissingObjs[link.ID] = true
		st.report.Findings = append(st.report.Findings, Finding{
			Category:          CategoryMissing,
			DefaultSeverity:   check.SeverityError,
			EffectiveSeverity: check.SeverityError,
			Subject:           SubjectObject,
			Source:            srcScope,
			AlternateIndex:    altIdx,
			ObjectID:          link.ID,
			SourceID:          srcID,
			SourceKind:        srcKind,
			ExpectedKind:      link.ExpectedKind,
			Detail:            "missing target object",
		})
	}
}

func (st *checkState) checkObjectLinks(ctx context.Context, srcID object.ID, rec *objectRecord) error {
	if rec == nil || !rec.linksParsed || len(rec.links) == 0 {
		return nil
	}
	isShallowCommit := rec.kind == object.KindCommit && st.shallowSet[srcID]
	srcPromisor, err := st.isPromisorMarked(ctx, srcID)
	if err != nil {
		return err
	}

	for _, link := range rec.links {
		if link.ID.IsNull() {
			st.emitBrokenAndMissingLink(srcID, rec.kind, link)
			continue
		}
		present, actualKind, indeterminate, lErr := st.lookupObjectKind(ctx, link.ID)
		if lErr != nil {
			return lErr
		}
		if indeterminate {
			st.linksIndeterminate = true
			continue
		}
		if present {
			// Check target object type even behind shallow or promisor boundaries.
			if actualKind != link.ExpectedKind {
				srcScope, altIdx := st.sourceOf(srcID)
				st.report.Findings = append(st.report.Findings, Finding{
					Category:          CategoryWrongTypeInLink,
					DefaultSeverity:   check.SeverityError,
					EffectiveSeverity: check.SeverityError,
					Subject:           SubjectObject,
					Source:            srcScope,
					AlternateIndex:    altIdx,
					ObjectID:          link.ID,
					SourceID:          srcID,
					SourceKind:        rec.kind,
					ExpectedKind:      link.ExpectedKind,
					ActualKind:        actualKind,
					Detail:            "wrong object type in link",
				})
			}
			continue
		}

		// Shallow commit missing parent exemption.
		if isShallowCommit && link.ExpectedKind == object.KindCommit {
			continue
		}

		targetPromised, prErr := st.isPromisedObject(ctx, link.ID)
		if prErr != nil {
			return prErr
		}
		if srcPromisor || targetPromised {
			st.recordPromised(PromisedObservation{
				ObjectID:     link.ID,
				ExpectedKind: link.ExpectedKind,
				SourceID:     srcID,
			})
			continue
		}

		st.emitBrokenAndMissingLink(srcID, rec.kind, link)
	}
	return nil
}

func advanceFirstParentName(expr string) string {
	if tildeIdx := strings.LastIndexByte(expr, '~'); tildeIdx >= 0 {
		if n, err := strconv.Atoi(expr[tildeIdx+1:]); err == nil && n >= 1 {
			return expr[:tildeIdx+1] + strconv.Itoa(n+1)
		}
	}
	return expr + "~1"
}

func (st *checkState) runConnectivity(ctx context.Context) (PhaseStatus, string, error) {
	// Seed explicit roots when supplied.
	if len(st.pol.roots) > 0 {
		for _, rID := range st.pol.roots {
			if err := checkContext(ctx); err != nil {
				return PhaseInterrupted, "", err
			}
			present, _, indeterminate, lErr := st.lookupObjectKind(ctx, rID)
			if lErr != nil {
				return PhaseInterrupted, "", lErr
			}
			if indeterminate {
				st.rootsDamaged = true
				continue
			}
			if !present {
				promised, prErr := st.isPromisedObject(ctx, rID)
				if prErr != nil {
					return PhaseInterrupted, "", prErr
				}
				if promised {
					st.defaultRefsCount++
					st.recordPromised(PromisedObservation{ObjectID: rID})
				} else {
					st.report.Findings = append(st.report.Findings, Finding{
						Category:          CategoryMissing,
						DefaultSeverity:   check.SeverityError,
						EffectiveSeverity: check.SeverityError,
						Subject:           SubjectObject,
						ObjectID:          rID,
						Detail:            "explicit root object is missing",
					})
				}
				continue
			}
			st.defaultRefsCount++
			st.addRootSeed(rID, rID.String())
		}
	}

	suppressUnreachable := false
	if st.opts.LikeGitEmptyRoots && len(st.pol.roots) == 0 && st.defaultRefsCount == 0 && !st.rootsDamaged {
		st.report.NoDefaultRefsNotice = true
		suppressUnreachable = true
	}

	if st.opts.NameObjects && st.report.ObjectNames == nil {
		st.report.ObjectNames = make(map[object.ID]ObjectProvenance)
	}

	reachable := make(map[object.ID]bool)
	usedIncoming := make(map[object.ID]bool)
	blockedByBrokenLinks := false

	type bfsNode struct {
		id   object.ID
		root string
		expr string
		tree bool // expr already denotes a commit:path prefix
	}
	var queue []bfsNode
	for _, seed := range st.rootSeeds {
		usedIncoming[seed.id] = true
		if st.opts.NameObjects && seed.root != "" {
			if _, exists := st.report.ObjectNames[seed.id]; !exists {
				st.report.ObjectNames[seed.id] = ObjectProvenance{
					ID:         seed.id,
					Root:       seed.root,
					Expression: seed.root,
				}
			}
		}
		if !reachable[seed.id] {
			reachable[seed.id] = true
			queue = append(queue, bfsNode{id: seed.id, root: seed.root, expr: seed.root})
		}
	}

	// BFS over reachable closure.
	for len(queue) > 0 {
		if err := checkContext(ctx); err != nil {
			return PhaseInterrupted, "", err
		}
		cur := queue[0]
		queue = queue[1:]

		rec, found, err := st.loadLinksForConnectivity(ctx, cur.id)
		if err != nil {
			return PhaseInterrupted, "", err
		}
		if !found {
			delete(reachable, cur.id)
			continue
		}
		if rec.linksBroken {
			blockedByBrokenLinks = true
			continue
		}

		if st.opts.ConnectivityOnly {
			if err := st.checkObjectLinks(ctx, cur.id, rec); err != nil {
				return PhaseInterrupted, "", err
			}
		}

		isShallow := rec.kind == object.KindCommit && st.shallowSet[cur.id]
		parentOrdinal := 0
		for linkIdx, link := range rec.links {
			usedIncoming[link.ID] = true

			var childExpr string
			var childTree bool
			if st.opts.NameObjects && cur.expr != "" {
				switch rec.kind {
				case object.KindCommit:
					if link.ExpectedKind == object.KindTree {
						childExpr = cur.expr + ":"
						childTree = true
					} else if link.ExpectedKind == object.KindCommit {
						if parentOrdinal == 0 {
							childExpr = advanceFirstParentName(cur.expr)
						} else {
							childExpr = fmt.Sprintf("%s^%d", cur.expr, parentOrdinal+1)
						}
						parentOrdinal++
					}
				case object.KindTree:
					comp := ""
					if linkIdx < len(rec.treeEntries) {
						comp = rec.treeEntries[linkIdx].name
					}
					if cur.tree {
						if strings.HasSuffix(cur.expr, ":") {
							childExpr = cur.expr + comp
						} else {
							childExpr = cur.expr + "/" + comp
						}
						childTree = true
					} else if comp != "" {
						childExpr = cur.expr + ":" + comp
						childTree = true
					}
				case object.KindTag:
					childExpr = cur.expr + "^{}"
				}
				if childExpr != "" && link.ID.IsSet() && !link.ID.IsNull() {
					if _, exists := st.report.ObjectNames[link.ID]; !exists {
						expDisplay := strings.TrimSuffix(childExpr, ":")
						if expDisplay == childExpr && strings.HasSuffix(cur.expr+":", childExpr) {
							expDisplay = cur.expr + "^{tree}"
						}
						if childExpr == cur.expr+":" {
							expDisplay = cur.expr + "^{tree}"
						}
						st.report.ObjectNames[link.ID] = ObjectProvenance{
							ID:         link.ID,
							Root:       cur.root,
							Expression: expDisplay,
						}
					}
				}
			} else if rec.kind == object.KindCommit && link.ExpectedKind == object.KindCommit {
				parentOrdinal++
			}

			if isShallow && link.ExpectedKind == object.KindCommit {
				continue
			}
			present, _, indeterminate, lErr := st.lookupObjectKind(ctx, link.ID)
			if lErr != nil {
				return PhaseInterrupted, "", lErr
			}
			if indeterminate {
				st.linksIndeterminate = true
				continue
			}
			if !present {
				continue
			}

			if !reachable[link.ID] {
				reachable[link.ID] = true
				queue = append(queue, bfsNode{
					id:   link.ID,
					root: cur.root,
					expr: childExpr,
					tree: childTree,
				})
			}
		}
	}

	// Full connectivity checks links of EVERY held object in scope, including
	// unreachable ones.
	heldIDs := st.sortedHeldIDs()
	if !st.opts.ConnectivityOnly {
		for _, id := range heldIDs {
			if err := checkContext(ctx); err != nil {
				return PhaseInterrupted, "", err
			}
			rec, found, lErr := st.loadLinksForConnectivity(ctx, id)
			if lErr != nil {
				return PhaseInterrupted, "", lErr
			}
			if !found || rec == nil {
				continue
			}
			if rec.linksBroken {
				blockedByBrokenLinks = true
				continue
			}
			for _, link := range rec.links {
				usedIncoming[link.ID] = true
			}
			if err := st.checkObjectLinks(ctx, id, rec); err != nil {
				return PhaseInterrupted, "", err
			}
		}
	} else if st.opts.EvaluateDangling || st.opts.ReportDangling {
		// In connectivity-only mode, read unreachable non-blob links only when needed
		// to classify dangling objects.
		for _, id := range heldIDs {
			if reachable[id] {
				continue
			}
			if err := checkContext(ctx); err != nil {
				return PhaseInterrupted, "", err
			}
			rec, found, lErr := st.loadLinksForConnectivity(ctx, id)
			if lErr != nil {
				return PhaseInterrupted, "", lErr
			}
			if !found || rec == nil {
				continue
			}
			if rec.linksBroken {
				blockedByBrokenLinks = true
				continue
			}
			for _, link := range rec.links {
				usedIncoming[link.ID] = true
			}
		}
	}

	coverageIncomplete := st.enumerationDamaged || st.rootsDamaged || blockedByBrokenLinks || st.linksIndeterminate
	needDangling := st.opts.EvaluateDangling || st.opts.ReportDangling
	needUnreachable := st.opts.ReportUnreachable && !suppressUnreachable
	if needDangling || needUnreachable {
		for _, id := range heldIDs {
			if reachable[id] {
				continue
			}
			rec := st.objects[id]
			if !rec.hasKind {
				if present, k, indeterminate, kErr := st.lookupObjectKind(ctx, id); kErr != nil {
					return PhaseInterrupted, "", kErr
				} else if indeterminate {
					coverageIncomplete = true
				} else if present {
					rec.hasKind = true
					rec.kind = k
				}
			}
			name := ""
			if st.opts.NameObjects {
				if prov, ok := st.report.ObjectNames[id]; ok {
					name = prov.Expression
				}
			}
			if needUnreachable {
				st.report.Unreachable = append(st.report.Unreachable, UnreachableObject{
					ID:   id,
					Kind: rec.kind,
					Name: name,
				})
			}
			if needDangling && !usedIncoming[id] {
				d := DanglingObject{
					ID:   id,
					Kind: rec.kind,
					Name: name,
				}
				if !st.opts.ConnectivityOnly && !coverageIncomplete {
					st.report.VerifiedDangling = append(st.report.VerifiedDangling, d)
				}
				// Unreachable presentation takes precedence over duplicate dangling
				// presentation.
				if st.opts.ReportDangling && !needUnreachable {
					st.report.Dangling = append(st.report.Dangling, d)
				}
			}
		}
	}

	if coverageIncomplete {
		switch {
		case st.enumerationDamaged || st.linksIndeterminate:
			return PhaseBlocked, "object enumeration or link resolution was incomplete due to pack or index damage", nil
		case st.rootsDamaged:
			return PhaseBlocked, "one or more reachability root sources encountered data damage", nil
		default:
			return PhaseBlocked, "one or more objects had undecodable outgoing links", nil
		}
	}
	return PhaseCompleted, "", nil
}

func (st *checkState) runScopedConnectivity(ctx context.Context, targetIDs []object.ID) (PhaseStatus, string, error) {
	targetSet := make(map[object.ID]bool, len(targetIDs))
	for _, id := range targetIDs {
		targetSet[id] = true
	}

	if len(st.pol.roots) > 0 {
		for _, rID := range st.pol.roots {
			if err := checkContext(ctx); err != nil {
				return PhaseInterrupted, "", err
			}
			present, _, indeterminate, lErr := st.lookupObjectKind(ctx, rID)
			if lErr != nil {
				return PhaseInterrupted, "", lErr
			}
			if indeterminate {
				st.rootsDamaged = true
				continue
			}
			if !present {
				promised, prErr := st.isPromisedObject(ctx, rID)
				if prErr != nil {
					return PhaseInterrupted, "", prErr
				}
				if promised {
					st.recordPromised(PromisedObservation{ObjectID: rID})
				} else if !st.reportedMissingObjs[rID] {
					st.reportedMissingObjs[rID] = true
					st.report.Findings = append(st.report.Findings, Finding{
						Category:          CategoryMissing,
						DefaultSeverity:   check.SeverityError,
						EffectiveSeverity: check.SeverityError,
						Subject:           SubjectObject,
						Source:            SourceLocal,
						ObjectID:          rID,
						Detail:            "explicit root object is missing",
					})
				}
				continue
			}
			st.addRootSeed(rID, rID.String())
		}
	} else if st.opts.NameObjects {
		for _, id := range targetIDs {
			st.addRootSeed(id, id.String())
		}
	}

	blockedByBrokenLinks := false

	if st.opts.NameObjects && len(st.rootSeeds) > 0 {
		if st.report.ObjectNames == nil {
			st.report.ObjectNames = make(map[object.ID]ObjectProvenance)
		}
		type bfsNode struct {
			id   object.ID
			root string
			expr string
			tree bool
		}
		visited := make(map[object.ID]bool, len(targetIDs))
		var queue []bfsNode
		for _, seed := range st.rootSeeds {
			if seed.root != "" {
				if _, exists := st.report.ObjectNames[seed.id]; !exists {
					st.report.ObjectNames[seed.id] = ObjectProvenance{
						ID:         seed.id,
						Root:       seed.root,
						Expression: seed.root,
					}
				}
			}
			if targetSet[seed.id] && !visited[seed.id] {
				visited[seed.id] = true
				queue = append(queue, bfsNode{id: seed.id, root: seed.root, expr: seed.root})
			}
		}
		for len(queue) > 0 {
			if err := checkContext(ctx); err != nil {
				return PhaseInterrupted, "", err
			}
			cur := queue[0]
			queue = queue[1:]
			rec, found, err := st.loadLinksForConnectivity(ctx, cur.id)
			if err != nil {
				return PhaseInterrupted, "", err
			}
			if !found {
				continue
			}
			if rec.linksBroken {
				blockedByBrokenLinks = true
				continue
			}
			isShallow := rec.kind == object.KindCommit && st.shallowSet[cur.id]
			parentOrdinal := 0
			for linkIdx, link := range rec.links {
				var childExpr string
				var childTree bool
				if cur.expr != "" {
					switch rec.kind {
					case object.KindCommit:
						if link.ExpectedKind == object.KindTree {
							childExpr = cur.expr + ":"
							childTree = true
						} else if link.ExpectedKind == object.KindCommit {
							if parentOrdinal == 0 {
								childExpr = advanceFirstParentName(cur.expr)
							} else {
								childExpr = fmt.Sprintf("%s^%d", cur.expr, parentOrdinal+1)
							}
							parentOrdinal++
						}
					case object.KindTree:
						comp := ""
						if linkIdx < len(rec.treeEntries) {
							comp = rec.treeEntries[linkIdx].name
						}
						if cur.tree {
							if strings.HasSuffix(cur.expr, ":") {
								childExpr = cur.expr + comp
							} else {
								childExpr = cur.expr + "/" + comp
							}
							childTree = true
						} else if comp != "" {
							childExpr = cur.expr + ":" + comp
							childTree = true
						}
					case object.KindTag:
						childExpr = cur.expr + "^{}"
					}
					if childExpr != "" && link.ID.IsSet() && !link.ID.IsNull() {
						if _, exists := st.report.ObjectNames[link.ID]; !exists {
							expDisplay := strings.TrimSuffix(childExpr, ":")
							if expDisplay == childExpr && strings.HasSuffix(cur.expr+":", childExpr) {
								expDisplay = cur.expr + "^{tree}"
							}
							if childExpr == cur.expr+":" {
								expDisplay = cur.expr + "^{tree}"
							}
							st.report.ObjectNames[link.ID] = ObjectProvenance{
								ID:         link.ID,
								Root:       cur.root,
								Expression: expDisplay,
							}
						}
					}
				}
				if isShallow && link.ExpectedKind == object.KindCommit {
					continue
				}
				if targetSet[link.ID] && !visited[link.ID] {
					visited[link.ID] = true
					queue = append(queue, bfsNode{
						id:   link.ID,
						root: cur.root,
						expr: childExpr,
						tree: childTree,
					})
				}
			}
		}
	}

	for _, id := range targetIDs {
		if err := checkContext(ctx); err != nil {
			return PhaseInterrupted, "", err
		}
		if st.reportedMissingObjs[id] || st.reportedReadDamage[id] {
			continue
		}
		rec, found, lErr := st.loadLinksForConnectivity(ctx, id)
		if lErr != nil {
			return PhaseInterrupted, "", lErr
		}
		if !found || rec == nil {
			if !st.linksIndeterminate {
				promised, prErr := st.isPromisedObject(ctx, id)
				if prErr != nil {
					return PhaseInterrupted, "", prErr
				}
				if promised {
					st.recordPromised(PromisedObservation{ObjectID: id})
				} else {
					st.recordMissingTargetObject(id, SourceLocal, 0)
				}
			}
			continue
		}
		if rec.linksBroken {
			blockedByBrokenLinks = true
			continue
		}
		if err := st.checkObjectLinks(ctx, id, rec); err != nil {
			return PhaseInterrupted, "", err
		}
	}

	if st.linksIndeterminate || st.rootsDamaged || blockedByBrokenLinks {
		switch {
		case st.linksIndeterminate:
			return PhaseBlocked, "link resolution was incomplete due to pack or index damage", nil
		case st.rootsDamaged:
			return PhaseBlocked, "one or more reachability root sources encountered data damage", nil
		default:
			return PhaseBlocked, "one or more objects had undecodable outgoing links", nil
		}
	}
	return PhaseCompleted, "", nil
}

func (st *checkState) finalizePartialCollections() {
	if len(st.checkedSet) > 0 {
		ids := slices.Collect(maps.Keys(st.checkedSet))
		object.SortIDs(ids)
		st.report.CheckedObjects = ids
	}
	if len(st.skippedUsed) > 0 {
		ids := slices.Collect(maps.Keys(st.skippedUsed))
		object.SortIDs(ids)
		st.report.SkippedObjects = ids
	}
	if st.opts.NameObjects && len(st.report.ObjectNames) > 0 {
		for i := range st.report.Findings {
			oid := st.report.Findings[i].ObjectID
			if oid.IsSet() {
				if prov, ok := st.report.ObjectNames[oid]; ok {
					st.report.Findings[i].ObjectName = prov.Expression
				}
			}
		}
		for i := range st.report.Tags {
			if prov, ok := st.report.ObjectNames[st.report.Tags[i].TagID]; ok {
				st.report.Tags[i].ObjectName = prov.Expression
			}
		}
		for i := range st.report.RootCommits {
			if prov, ok := st.report.ObjectNames[st.report.RootCommits[i].CommitID]; ok {
				st.report.RootCommits[i].ObjectName = prov.Expression
			}
		}
	}
	slices.SortFunc(st.report.Tags, func(a, b TagRecord) int {
		return object.CompareID(a.TagID, b.TagID)
	})
	slices.SortFunc(st.report.RootCommits, func(a, b RootCommitRecord) int {
		return object.CompareID(a.CommitID, b.CommitID)
	})
	slices.SortFunc(st.report.Promised, func(a, b PromisedObservation) int {
		if c := object.CompareID(a.ObjectID, b.ObjectID); c != 0 {
			return c
		}
		if c := object.CompareID(a.SourceID, b.SourceID); c != 0 {
			return c
		}
		return cmp.Or(cmp.Compare(a.RefName, b.RefName), cmp.Compare(a.IndexPath, b.IndexPath), cmp.Compare(a.View, b.View))
	})
}
