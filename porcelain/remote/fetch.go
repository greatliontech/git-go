package remote

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// PlannedFetchCandidate describes one classified local reference update, prune,
// symbolic `HEAD`, or diagnostic moved-tag candidate in [FetchPlan].
type PlannedFetchCandidate struct {
	SourceName      string
	SourceID        object.ID
	Destination     reference.Name
	ResolvedDest    reference.Name
	HasDestination  bool
	OldPresent      bool
	OldSymbolic     bool
	OldID           object.ID
	OldSymrefTarget reference.Name
	NewSymbolic     bool
	NewSymrefTarget reference.Name
	Force           bool
	Effective       bool
	Kind            ChangeKind
	Reason          string
	Cause           error
	HistoryMessage  string
	Provenance      []string
}

// FetchOptions configures [PlanFetch], [ApplyFetchPlan], and [ExecuteFetch]
// using plain scalar toggles and single-source-of-truth capability fields
// paired with [DefaultFetchOptions].
type FetchOptions struct {
	MappingPolicy         MappingPolicy
	Format                object.Format
	Remote                Remote
	RemoteURL             string
	Peer                  transport.Peer
	Dial                  transport.DialOptions
	Transfer              FetchTransferOptions
	BundleBootstrap       opt.Val[BundleBootstrapConfig]
	ExplicitSpecs         []refspec.Spec
	OpportunisticMap      []refspec.Spec
	ClearOpportunisticMap bool
	DirectIntents         []DirectFetchIntent
	Objects               object.Reader
	Persister             object.Persister
	Publisher             pack.IndexedPackPublisher
	LocalReferences       transport.ReferenceSource
	Updater               reference.Updater
	Validator             reference.Validator
	Shallow               shallow.Store
	Promisor              promisor.Persister
	Registry              repository.WorktreeRegistry
	GraphAccelerator      revision.GraphAccelerator
	BlobResolver          revision.BlobExpressionResolver
	SparsePatternParser   pattern.PathPatternParser
	GlobCompiler          pattern.GlobCompiler
	Tracking              revision.TrackingSource
	HeadRef               reference.Name
	CurrentBranch         opt.Val[reference.Name]
	TagMode               TagOverrideMode
	Force                 bool
	Prune                 bool
	PruneTags             bool
	Atomic                bool
	DryRun                bool
	UpdateHeadOK          bool
	BareMirror            bool
	ReflogActionPrefix    string
	SymbolicHeadMsg       string
	PruneHistoryMsg       string
	Committer             object.Identity
	ShowForcedUpdates     bool
	Events                transport.EventSink
}

// DefaultFetchOptions returns standard [FetchOptions] using [MappingPolicyGit],
// [transport.DefaultDialOptions], [DefaultFetchTransferOptions], and
// `ShowForcedUpdates: true`.
func DefaultFetchOptions() FetchOptions {
	return FetchOptions{
		MappingPolicy:     MappingPolicyGit,
		Dial:              transport.DefaultDialOptions(),
		Transfer:          DefaultFetchTransferOptions(),
		ShowForcedUpdates: true,
	}
}

// FetchPlan holds the immutable two-stage fetch plan, classified candidates,
// `FETCH_HEAD` records, notices, proposed promisor edits, and optional
// unpromoted [transport.FetchQuarantine] produced by [PlanFetch].
type FetchPlan struct {
	Remote                string
	RemoteURL             string
	Format                object.Format
	MappingPolicy         MappingPolicy
	Applicable            bool
	DryRun                bool
	Refetch               bool
	Atomic                bool
	UpdateHeadOK          bool
	Listing               transport.ListResult
	Transfer              transport.FetchResult
	Backfill              *transport.FetchResult
	Candidates            []PlannedFetchCandidate
	FetchHead             []transport.FetchHeadRecord
	Notices               []string
	ProposedPromisorEdits []transport.ProposedPromisorEdit
	Quarantine            *transport.FetchQuarantine
	checkedOutAllow       []reference.Name
}

// FetchResult summarizes the completed object publication, shallow update, and
// per-candidate reference/history outcomes of [ApplyFetchPlan] or
// [ExecuteFetch].
type FetchResult struct {
	Plan               FetchPlan
	BundleBootstrap    *BundleBootstrapCompositionResult
	ObjectsPublished   bool
	PublishedViaPack   bool
	PublishedPackNames []string
	ShallowPublished   bool
	Outcomes           []CandidateOutcome
}

type mappedFetchRow struct {
	sourceName      string
	sourceID        object.ID
	destination     reference.Name
	hasDestination  bool
	force           bool
	forMerge        bool
	ignoreFetchHead bool
	historyMessage  string
	provenance      []string
}

func collectCheckedOutTargets(ctx context.Context, reg repository.WorktreeRegistry) (map[reference.SlotIdentity]bool, map[string]bool, error) {
	targets, err := reference.CollectCheckedOutTargets(ctx, repository.CheckedOutSource(reg))
	if err != nil {
		return nil, nil, err
	}
	slots := make(map[reference.SlotIdentity]bool, len(targets))
	names := make(map[string]bool, len(targets))
	for _, t := range targets {
		if t.Slot.Store.IsSet() {
			slots[t.Slot] = true
		}
		names[t.Slot.FullName] = true
	}
	return slots, names, nil
}

func emitNoticeEvent(sink transport.EventSink, phase, msg string) {
	if fn, ok := sink.(transport.EventSinkFunc); ok && fn == nil {
		return
	}
	if sink == nil {
		return
	}
	sink.OnEvent(transport.Event{
		Kind:    transport.EventNotice,
		Service: transport.ServiceUploadPack,
		Phase:   phase,
		Message: []byte(urlpolicy.RedactInlineURLs(msg)),
	})
}

func validateFetchOptionsPreflight(opts FetchOptions, effURL string) (settings.TagFollowMode, error) {
	if !opts.MappingPolicy.Valid() {
		return settings.TagsAuto, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("unknown MappingPolicy %v", opts.MappingPolicy), nil)
	}
	if !opts.TagMode.Valid() {
		return settings.TagsAuto, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("unknown TagOverrideMode %v", opts.TagMode), nil)
	}
	effTagMode := opts.Remote.TagMode
	if override, ok := opts.TagMode.FollowMode(); ok {
		effTagMode = override
	}
	if !effTagMode.Valid() {
		return settings.TagsAuto, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("unknown TagFollowMode %v", effTagMode), nil)
	}
	if !opts.Remote.FollowRemoteHEAD.Valid() {
		return settings.TagsAuto, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("unknown FollowRemoteHeadMode %v", opts.Remote.FollowRemoteHEAD), nil)
	}
	if _, _, fErr := resolveEffectiveFilterSpec(opts.Transfer.Filter, opts.Transfer.FilterSpec, opts.Remote.Filter, opts.Remote.PartialCloneFilter); fErr != nil {
		return settings.TagsAuto, fErr
	}
	if fn, ok := opts.SparsePatternParser.(pattern.PathPatternParserFunc); ok && fn == nil {
		return settings.TagsAuto, newInvalidPlanError(refspec.ModeFetch, "", "", "", "typed-nil pattern.PathPatternParserFunc", nil)
	}
	if opts.ClearOpportunisticMap && len(opts.OpportunisticMap) > 0 {
		return settings.TagsAuto, newInvalidPlanError(refspec.ModeFetch, "", "", "", "ClearOpportunisticMap and non-empty OpportunisticMap are mutually exclusive", nil)
	}
	if opts.MappingPolicy == MappingPolicyDirect && (len(opts.ExplicitSpecs) > 0 || opts.ClearOpportunisticMap || len(opts.OpportunisticMap) > 0) {
		return settings.TagsAuto, newInvalidPlanError(refspec.ModeFetch, "", "", "", "MappingPolicyDirect cannot be combined with ExplicitSpecs or OpportunisticMap", nil)
	}
	if (opts.ClearOpportunisticMap || len(opts.OpportunisticMap) > 0) && len(opts.ExplicitSpecs) == 0 {
		return settings.TagsAuto, newInvalidPlanError(refspec.ModeFetch, "", "", "", "OpportunisticMap requires non-empty ExplicitSpecs", nil)
	}
	for _, s := range opts.ExplicitSpecs {
		if s.Mode() != refspec.ModeFetch {
			return settings.TagsAuto, &refspec.InvalidRefspecError{
				Raw:    s.Provenance(),
				Mode:   s.Mode(),
				Field:  "Mode",
				Reason: "PlanFetch requires ModeFetch refspecs",
			}
		}
	}
	for _, s := range opts.Remote.FetchSpecs {
		if s.Mode() != refspec.ModeFetch {
			return settings.TagsAuto, &refspec.InvalidRefspecError{
				Raw:    s.Provenance(),
				Mode:   s.Mode(),
				Field:  "Mode",
				Reason: "Remote.FetchSpecs requires ModeFetch refspecs",
			}
		}
	}
	for _, s := range opts.OpportunisticMap {
		if s.Mode() != refspec.ModeFetch {
			return settings.TagsAuto, &refspec.InvalidRefspecError{
				Raw:    s.Provenance(),
				Mode:   s.Mode(),
				Field:  "Mode",
				Reason: "OpportunisticMap requires ModeFetch refspecs",
			}
		}
	}
	for i, di := range opts.DirectIntents {
		if !di.SourceID.IsSet() || di.SourceID.IsNull() || !di.SourceID.Format().Valid() {
			return settings.TagsAuto, newInvalidPlanError(refspec.ModeFetch, "", di.SourceName, di.Destination.String(), fmt.Sprintf("DirectIntents[%d].SourceID must be a valid non-null object ID", i), nil)
		}
	}
	if opts.Peer == nil && effURL == "" {
		return settings.TagsAuto, newInvalidPlanError(refspec.ModeFetch, "", "", "", "either Peer or a non-empty fetch URL is required", nil)
	}
	return effTagMode, nil
}

// PlanFetch lists remote references, resolves direct or Git refspec mappings,
// checks checked-out branch protection, fetches into an unpromoted quarantine
// store, runs optional tag backfill into that same quarantine, and classifies
// every candidate.
func PlanFetch(ctx context.Context, opts FetchOptions) (FetchPlan, error) {
	if ctx == nil {
		panic("remote: nil context.Context in PlanFetch is misuse")
	}
	return planFetchInternal(ctx, opts, nil)
}

func planFetchInternal(ctx context.Context, opts FetchOptions, extraNegotiationTips []transport.NamedTip) (FetchPlan, error) {
	effURL := opts.RemoteURL
	if effURL == "" && len(opts.Remote.FetchURLs) > 0 {
		effURL = opts.Remote.FetchURLs[0]
	}
	redactedURL := urlpolicy.RedactURL(effURL)
	remoteLabel := cmp.Or(opts.Remote.Name, redactedURL)

	// 1. Validate local options and refspec modes BEFORE cancellation or I/O!
	effTagMode, err := validateFetchOptionsPreflight(opts, effURL)
	if err != nil {
		return FetchPlan{}, err
	}
	if err := ctx.Err(); err != nil {
		return FetchPlan{}, err
	}

	peer := opts.Peer
	ownedPeer := false
	if peer == nil {
		dOpts := opts.Dial
		if dOpts.Origin.Kind == "" && opts.Remote.Origin.Kind != "" {
			dOpts.Origin = opts.Remote.Origin
		}
		if dOpts.Events == nil {
			dOpts.Events = opts.Events
		}
		var dErr error
		peer, dErr = transport.Dial(ctx, effURL, dOpts)
		if dErr != nil {
			return FetchPlan{}, dErr
		}
		ownedPeer = true
		defer func() {
			if ownedPeer {
				_ = peer.Close()
			}
		}()
	}

	noFetchCtx := promisor.WithoutFetch(ctx)
	localByName, localOrdered, localListed, err := snapshotLocalRefs(noFetchCtx, opts.LocalReferences, opts.HeadRef)
	if err != nil {
		return FetchPlan{}, err
	}

	// 2. List remote references!
	listOpts := transport.DefaultListRefsOptions()
	listOpts.Wire = opts.Transfer.Wire
	if len(opts.Transfer.ServerOptions) > 0 {
		listOpts.ServerOptions = slices.Clone(opts.Transfer.ServerOptions)
	} else if len(opts.Remote.ServerOptions) > 0 {
		listOpts.ServerOptions = slices.Clone(opts.Remote.ServerOptions)
	}
	listOpts.Events = opts.Events
	listing, err := peer.ListRefs(ctx, listOpts)
	if err != nil {
		return FetchPlan{}, err
	}
	format := listing.Format
	if !format.Valid() {
		format = opts.Format
	}
	if !format.Valid() && opts.Objects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Objects); ok {
			format = f.Format()
		}
	}
	if !format.Valid() {
		format = object.SHA1
	}

	plan := FetchPlan{
		Remote:        opts.Remote.Name,
		RemoteURL:     redactedURL,
		Format:        format,
		MappingPolicy: opts.MappingPolicy,
		Applicable:    !opts.DryRun,
		DryRun:        opts.DryRun,
		Refetch:       opts.Transfer.Refetch,
		Atomic:        opts.Atomic,
		UpdateHeadOK:  opts.UpdateHeadOK,
		Listing:       listing,
	}

	// 3. Map selected candidates, opportunistic refmap, and prunes!
	var selectedRows []mappedFetchRow
	var pruneCands []PlannedFetchCandidate
	var activeSpecs []refspec.Spec
	effPrune := opts.Prune || opts.Remote.Prune
	effPruneTags := opts.PruneTags || opts.Remote.PruneTags
	hasAnyDest := false

	if opts.MappingPolicy == MappingPolicyDirect {
		effHead := effectiveHeadRef(opts.HeadRef)
		byDest := make(map[reference.Name]int)
		for _, di := range opts.DirectIntents {
			hasDst := !di.Destination.IsZero()
			if hasDst {
				hasAnyDest = true
				canonDest := di.Destination
				if canonDest.String() == "HEAD" {
					canonDest = effHead
				}
				if _, vErr := refspec.ValidateMappedRefName(noFetchCtx, canonDest.String(), opts.Validator); vErr != nil {
					return plan, vErr
				}
				if prevIdx, dup := byDest[canonDest]; dup {
					if selectedRows[prevIdx].sourceID != di.SourceID {
						return plan, newInvalidPlanError(refspec.ModeFetch, "", di.SourceName, di.Destination.String(), "conflicting direct fetch intents for destination", nil)
					}
					selectedRows[prevIdx].force = selectedRows[prevIdx].force || di.Force
					selectedRows[prevIdx].forMerge = selectedRows[prevIdx].forMerge || di.ForMerge
					if selectedRows[prevIdx].historyMessage == "" {
						selectedRows[prevIdx].historyMessage = di.HistoryMessage
					}
					continue
				}
				byDest[canonDest] = len(selectedRows)
			}
			selectedRows = append(selectedRows, mappedFetchRow{
				sourceName:     cmp.Or(di.SourceName, di.SourceID.String()),
				sourceID:       di.SourceID,
				destination:    di.Destination,
				hasDestination: hasDst,
				force:          di.Force || opts.Force,
				forMerge:       di.ForMerge,
				historyMessage: di.HistoryMessage,
			})
		}
	} else {
		hasExplicit := len(opts.ExplicitSpecs) > 0
		activeSpecs = slices.Clone(opts.Remote.FetchSpecs)
		if hasExplicit {
			activeSpecs = slices.Clone(opts.ExplicitSpecs)
		}
		pruneSpecs := slices.Clone(activeSpecs)

		var tagSpec refspec.Spec
		if effTagMode == settings.TagsAll || effPruneTags {
			var tErr error
			tagSpec, tErr = refspec.Construct(refspec.DirectSpec{
				Mode:            refspec.ModeFetch,
				SourceKind:      refspec.SourcePattern,
				SourcePattern:   refspec.WildcardPattern{Prefix: "refs/tags/"},
				DestinationKind: refspec.DestPattern,
				DestPattern:     refspec.WildcardPattern{Prefix: "refs/tags/"},
			}, format)
			if tErr != nil {
				return plan, tErr
			}
		}
		if effPruneTags {
			pruneSpecs = append(pruneSpecs, tagSpec)
		}
		for _, s := range activeSpecs {
			if !s.Negative() && (s.DestinationKind() == refspec.DestName || s.DestinationKind() == refspec.DestPattern) {
				hasAnyDest = true
				break
			}
		}
		if effTagMode == settings.TagsAll || effPruneTags {
			hasAnyDest = true
		}

		remoteListed := servedRefsToListedRefs(listing.Refs, false)
		if !hasExplicit && len(activeSpecs) == 0 {
			// Anonymous / unconfigured Git fetch selects remote HEAD (`forMerge: true`, no local destination)!
			var headFound *transport.ServedRef
			for i := range listing.Refs {
				r := &listing.Refs[i]
				if r.Name.String() == "HEAD" && !r.Unborn && (r.UnknownID || (r.ID.IsSet() && !r.ID.IsNull())) {
					headFound = r
					break
				}
			}
			if headFound == nil {
				return plan, newInvalidPlanError(refspec.ModeFetch, "HEAD", "HEAD", "", "remote HEAD is absent or unborn", nil)
			}
			selectedRows = append(selectedRows, mappedFetchRow{
				sourceName: "HEAD",
				sourceID:   headFound.ID,
				forMerge:   true,
				provenance: []string{"HEAD"},
			})
		} else {
			mapped, mErr := refspec.MapFetch(noFetchCtx, refspec.FetchMapRequest{
				Format:           format,
				Specs:            activeSpecs,
				ExplicitOperands: hasExplicit,
				RemoteRefs:       remoteListed,
				LocalRefs:        localListed,
				Validator:        opts.Validator,
			})
			if mErr != nil {
				return plan, mErr
			}
			var currentUpstream reference.Name
			if curBr, okCur := resolveCurrentBranch(opts.CurrentBranch, opts.HeadRef, localByName); okCur && opts.Tracking != nil {
				shortBr := strings.TrimPrefix(curBr.String(), "refs/heads/")
				if bt, ok := opts.Tracking.LookupBranchTracking(shortBr); ok && !bt.Upstream.IsZero() {
					currentUpstream = bt.Upstream
				}
			}
			firstExactForMerge := !hasExplicit && currentUpstream.IsZero() && len(activeSpecs) > 0 && !activeSpecs[0].Negative() && activeSpecs[0].SourceKind() == refspec.SourceName
			for i, mc := range mapped {
				hasDst := !mc.Destination.IsZero()
				if hasDst {
					hasAnyDest = true
				}
				fm := mc.ExplicitOperand
				if i == 0 && firstExactForMerge {
					fm = true
				}
				selectedRows = append(selectedRows, mappedFetchRow{
					sourceName:     mc.SourceName,
					sourceID:       mc.SourceID,
					destination:    mc.Destination,
					hasDestination: hasDst,
					force:          mc.Force || opts.Force,
					forMerge:       fm,
					provenance:     slices.Clone(mc.Provenance),
				})
			}

			// When `!hasExplicit` and `Tracking` configures a same-remote upstream ref not yet selected by `activeSpecs`, select it `forMerge: true`!
			if !hasExplicit && !currentUpstream.IsZero() {
				wantRemoteSrc := ""
				if mappedSrc, mOK := mapLocalTrackingToRemoteRef(opts.Remote.FetchSpecs, currentUpstream.String()); mOK {
					wantRemoteSrc = mappedSrc
				} else if opts.Remote.Name == "." && strings.HasPrefix(currentUpstream.String(), "refs/heads/") {
					wantRemoteSrc = currentUpstream.String()
				}
				if wantRemoteSrc != "" {
					alreadySelected := false
					for _, sr := range selectedRows {
						if sr.sourceName == wantRemoteSrc {
							alreadySelected = true
							break
						}
					}
					if !alreadySelected && !refspec.IsExcludedByNegative(activeSpecs, wantRemoteSrc) {
						for _, rr := range listing.Refs {
							if rr.Name.String() == wantRemoteSrc && !rr.Unborn && rr.ID.IsSet() && !rr.ID.IsNull() {
								selectedRows = append(selectedRows, mappedFetchRow{
									sourceName: rr.Name.String(),
									sourceID:   rr.ID,
									forMerge:   true,
									provenance: []string{wantRemoteSrc},
								})
								break
							}
						}
					}
				}
			}
		}

		explicitRows := slices.Clone(selectedRows)

		// Expand `TagsAll` / `PruneTags` next (`ExplicitOperands: false` -> `forMerge:
		// false` and excluded from `pruneSpecs` unless `PruneTags` is enabled) before
		// opportunistic tracking mappings!
		if effTagMode == settings.TagsAll || effPruneTags {
			var negAndTagSpecs []refspec.Spec
			for _, s := range activeSpecs {
				if s.Negative() {
					negAndTagSpecs = append(negAndTagSpecs, s)
				}
			}
			negAndTagSpecs = append(negAndTagSpecs, tagSpec)
			tagMapped, tMapErr := refspec.MapFetch(noFetchCtx, refspec.FetchMapRequest{
				Format:           format,
				Specs:            negAndTagSpecs,
				ExplicitOperands: false,
				RemoteRefs:       remoteListed,
				LocalRefs:        localListed,
				Validator:        opts.Validator,
			})
			if tMapErr != nil {
				return plan, tMapErr
			}
			nonOppDestIdx := make(map[reference.Name]int, len(selectedRows))
			for idx, r := range selectedRows {
				if r.hasDestination {
					nonOppDestIdx[r.destination] = idx
				}
			}
			for _, tmc := range tagMapped {
				if !tmc.Destination.IsZero() {
					if prevIdx, exists := nonOppDestIdx[tmc.Destination]; exists {
						prev := &selectedRows[prevIdx]
						if prev.sourceID != tmc.SourceID {
							return plan, newInvalidPlanError(refspec.ModeFetch, tagSpec.Provenance(), tmc.SourceName, tmc.Destination.String(), fmt.Sprintf("conflicting fetch updates to %s (%s vs %s)", tmc.Destination, prev.sourceID, tmc.SourceID), nil)
						}
						prev.force = prev.force || tmc.Force || opts.Force
						for _, p := range tmc.Provenance {
							if !slices.Contains(prev.provenance, p) {
								prev.provenance = append(prev.provenance, p)
							}
						}
						continue
					}
					nonOppDestIdx[tmc.Destination] = len(selectedRows)
				}
				selectedRows = append(selectedRows, mappedFetchRow{
					sourceName:     tmc.SourceName,
					sourceID:       tmc.SourceID,
					destination:    tmc.Destination,
					hasDestination: !tmc.Destination.IsZero(),
					force:          tmc.Force || opts.Force,
					forMerge:       false,
					provenance:     slices.Clone(tmc.Provenance),
				})
			}
			activeSpecs = append(activeSpecs, tagSpec)
		}

		// Opportunistic tracking updates via `OpportunisticMap` or `Remote.FetchSpecs`
		// run over `explicitRows` after `TagsAll` / `PruneTags` so non-opportunistic
		// destinations take precedence!
		if hasExplicit {
			refmap := opts.Remote.FetchSpecs
			if opts.ClearOpportunisticMap {
				refmap = nil
			} else if len(opts.OpportunisticMap) > 0 {
				refmap = opts.OpportunisticMap
			}
			if len(refmap) > 0 {
				nonOppDest := make(map[reference.Name]bool, len(selectedRows))
				for _, r := range selectedRows {
					if r.hasDestination {
						nonOppDest[r.destination] = true
					}
				}
				oppDestIdx := make(map[reference.Name]int)
				for _, r := range explicitRows {
					if refspec.IsExcludedByNegative(refmap, r.sourceName) {
						continue
					}
					for _, rm := range refmap {
						if rm.Negative() || rm.Mode() != refspec.ModeFetch {
							continue
						}
						dstRaw, ok := rm.MapSourceToDestination(r.sourceName)
						if !ok || dstRaw == "" {
							continue
						}
						dn, dErr := refspec.QualifyFetchDestination(noFetchCtx, dstRaw, opts.Validator)
						if dErr != nil {
							return plan, dErr
						}
						if nonOppDest[dn] {
							continue
						}
						if prevIdx, exists := oppDestIdx[dn]; exists {
							prev := &selectedRows[prevIdx]
							if prev.sourceID != r.sourceID {
								return plan, newInvalidPlanError(refspec.ModeFetch, rm.Provenance(), r.sourceName, dn.String(), fmt.Sprintf("conflicting opportunistic fetch updates to %s (%s vs %s)", dn, prev.sourceID, r.sourceID), nil)
							}
							prev.force = prev.force || rm.Force() || opts.Force
							if !slices.Contains(prev.provenance, rm.Provenance()) {
								prev.provenance = append(prev.provenance, rm.Provenance())
							}
							continue
						}
						if loc, exists := localByName[dn.String()]; exists && loc.symbolic {
							continue
						}
						oppDestIdx[dn] = len(selectedRows)
						selectedRows = append(selectedRows, mappedFetchRow{
							sourceName:      r.sourceName,
							sourceID:        r.sourceID,
							destination:     dn,
							hasDestination:  true,
							force:           rm.Force() || opts.Force,
							ignoreFetchHead: true,
							provenance:      []string{rm.Provenance()},
						})
					}
				}
			}
		}

		if effPrune {
			for _, pc := range refspec.PlanFetchPrune(pruneSpecs, remoteListed, localListed) {
				pruneCands = append(pruneCands, PlannedFetchCandidate{
					SourceName:     pc.RemoteSource,
					Destination:    pc.LocalRef,
					ResolvedDest:   pc.LocalRef,
					HasDestination: true,
					OldPresent:     true,
					OldID:          pc.LocalID,
					Effective:      true,
					Kind:           ChangePruned,
					Provenance:     []string{pc.Provenance},
				})
			}
		}
	}

	// 4. Checked-out branch protection BEFORE transfer!
	if opts.Registry != nil && opts.LocalReferences != nil {
		checkedSlots, checkedNames, cErr := collectCheckedOutTargets(noFetchCtx, opts.Registry)
		if cErr != nil {
			return plan, cErr
		}
		effHead := effectiveHeadRef(opts.HeadRef)
		checkDestProtected := func(dst reference.Name) (reference.Name, bool) {
			resolved := dst
			if dst.String() == "HEAD" {
				resolved = effHead
			}
			if loc, exists := localByName[resolved.String()]; exists && !loc.resolvedName.IsZero() {
				resolved = loc.resolvedName
			}
			slot := reference.ResolveSlotIdentity(opts.LocalReferences, resolved.String())
			isCO := false
			if slot.Store.IsSet() {
				isCO = checkedSlots[slot]
			} else {
				isCO = checkedNames[slot.FullName]
			}
			return resolved, isCO
		}
		for _, r := range selectedRows {
			if !r.hasDestination {
				continue
			}
			resolved, isCO := checkDestProtected(r.destination)
			if isCO {
				if !opts.UpdateHeadOK {
					return plan, newInvalidPlanError(refspec.ModeFetch, "", r.sourceName, resolved.String(), fmt.Sprintf("refusing to fetch into checked-out branch %s", resolved), nil)
				}
				if !slices.Contains(plan.checkedOutAllow, resolved) {
					plan.checkedOutAllow = append(plan.checkedOutAllow, resolved)
				}
			}
		}
		for _, pc := range pruneCands {
			resolved, isCO := checkDestProtected(pc.Destination)
			if isCO {
				return plan, newInvalidPlanError(
					refspec.ModeFetch,
					"",
					"",
					resolved.String(),
					fmt.Sprintf("refusing to prune checked-out branch %s", resolved),
					&repository.CheckedOutBranchError{
						Update: reference.Update{Name: resolved, New: reference.Delete()},
						Reason: "cannot prune checked-out branch",
					},
				)
			}
		}
		if opts.BareMirror && opts.MappingPolicy == MappingPolicyGit && len(opts.ExplicitSpecs) == 0 && opts.Remote.FollowRemoteHEAD != settings.FollowRemoteHeadNever {
			headRef := effectiveHeadRef(opts.HeadRef)
			resolved, isCO := checkDestProtected(headRef)
			if isCO {
				if !opts.UpdateHeadOK {
					return plan, newInvalidPlanError(refspec.ModeFetch, "", "HEAD", resolved.String(), "refusing to update checked-out HEAD", nil)
				}
				for _, allow := range []reference.Name{headRef, resolved} {
					if !slices.Contains(plan.checkedOutAllow, allow) {
						plan.checkedOutAllow = append(plan.checkedOutAllow, allow)
					}
				}
			}
		}
	}

	// 5. Execute client Fetch into an unpromoted private quarantine!
	var wantIDs []object.ID
	var helperWantRefs []reference.Name
	seenWant := make(map[object.ID]bool)
	seenWantRef := make(map[reference.Name]bool)
	unchangedRemote := make(map[string]bool)
	if listing.Mode == transport.TransferModeHelper {
		for _, rr := range listing.Refs {
			if rr.Unchanged {
				unchangedRemote[rr.Name.String()] = true
			}
		}
	}
	queuedDestNames := make(map[string]bool)
	for i := range selectedRows {
		r := &selectedRows[i]
		if r.hasDestination {
			queuedDestNames[r.destination.String()] = true
		}
		if unchangedRemote[r.sourceName] {
			if !r.sourceID.IsSet() && r.hasDestination {
				if loc, ok := localByName[r.destination.String()]; ok && loc.id.IsSet() {
					r.sourceID = loc.id
				}
			}
			if !r.sourceID.IsSet() && listing.Mode == transport.TransferModeHelper {
				if rName, rErr := reference.NewName(r.sourceName); rErr == nil && !seenWantRef[rName] {
					seenWantRef[rName] = true
					helperWantRefs = append(helperWantRefs, rName)
				}
			}
			continue
		}
		if r.sourceID.IsSet() && !r.sourceID.IsNull() && !seenWant[r.sourceID] {
			seenWant[r.sourceID] = true
			wantIDs = append(wantIDs, r.sourceID)
		}
		if listing.Mode == transport.TransferModeHelper || !r.sourceID.IsSet() {
			if rName, rErr := reference.NewName(r.sourceName); rErr == nil && !seenWantRef[rName] {
				seenWantRef[rName] = true
				helperWantRefs = append(helperWantRefs, rName)
			}
		}
	}

	fOpts := buildClientFetchOptions(format, opts, &listing, wantIDs)
	if len(helperWantRefs) > 0 {
		fOpts.WantRefs = helperWantRefs
	}
	if len(fOpts.LocalTips) == 0 {
		if len(opts.Remote.NegotiationRestrict) > 0 {
			tips, tErr := resolveNegotiationPatternTips(opts.Remote.NegotiationRestrict, localOrdered, localByName, opts.GlobCompiler)
			if tErr != nil {
				return plan, tErr
			}
			fOpts.LocalTips = tips
		} else {
			for _, lr := range localOrdered {
				if lr.id.IsSet() && !lr.id.IsNull() {
					fOpts.LocalTips = append(fOpts.LocalTips, transport.NamedTip{Name: lr.name, ID: lr.id})
				}
			}
		}
	}
	fOpts.LocalTips = mergeNegotiationTips(fOpts.LocalTips, extraNegotiationTips)
	if len(fOpts.UnconditionalTips) == 0 && len(opts.Remote.NegotiationInclude) > 0 {
		tips, tErr := resolveNegotiationPatternTips(opts.Remote.NegotiationInclude, localOrdered, localByName, opts.GlobCompiler)
		if tErr != nil {
			return plan, tErr
		}
		for _, t := range tips {
			fOpts.UnconditionalTips = append(fOpts.UnconditionalTips, t.ID)
		}
	}
	if opts.MappingPolicy == MappingPolicyGit && effTagMode == settings.TagsAuto && hasAnyDest && !opts.Transfer.NoIncludeTag {
		fOpts.TagFollowing = transport.FetchTagsIncludeTag
	} else {
		fOpts.TagFollowing = transport.FetchTagsNone
	}

	var quar *transport.FetchQuarantine
	if len(wantIDs) > 0 || len(fOpts.WantRefs) > 0 {
		fRes, fErr := peer.Fetch(ctx, fOpts)
		if fErr != nil {
			return plan, fErr
		}
		plan.Transfer = fRes
		plan.ProposedPromisorEdits = append(plan.ProposedPromisorEdits, fRes.PromisorAcceptance.ProposedEdits...)
		quar = fRes.Quarantine
		if len(fRes.WantedRefs) > 0 {
			for i := range selectedRows {
				if !selectedRows[i].sourceID.IsSet() {
					if rName, rErr := reference.NewName(selectedRows[i].sourceName); rErr == nil {
						if resolvedID, ok := fRes.WantedRefs[rName]; ok && resolvedID.IsSet() {
							selectedRows[i].sourceID = resolvedID
						}
					}
				}
			}
		}
	}
	if quar == nil {
		var qErr error
		quar, qErr = transport.OpenFetchQuarantine(noFetchCtx, transport.OpenQuarantineOptions{
			Format:    format,
			Objects:   opts.Objects,
			Persister: opts.Persister,
			Shallow:   opts.Shallow,
			Opener:    opts.Transfer.QuarantineOpener,
		})
		if qErr != nil {
			return plan, qErr
		}
	}
	cleanupOnErr := func() {
		if quar != nil {
			_ = quar.Discard()
		}
	}

	// 6. Automatic tag following & backfill into the SAME unpromoted quarantine!
	var autoFollowedRows []mappedFetchRow
	var movedTagDiagnostics []PlannedFetchCandidate
	if opts.MappingPolicy == MappingPolicyGit && effTagMode == settings.TagsAuto && hasAnyDest {
		seenRemoteTag := make(map[string]bool)
		var backfillTagIDs []object.ID
		var pendingAutoTags []transport.ServedRef

		for _, rr := range listing.Refs {
			rName := rr.Name.String()
			if !strings.HasPrefix(rName, "refs/tags/") || rr.Unborn || !rr.ID.IsSet() || rr.ID.IsNull() || seenRemoteTag[rName] || queuedDestNames[rName] {
				continue
			}
			if refspec.IsExcludedByNegative(activeSpecs, rName) {
				continue
			}
			seenRemoteTag[rName] = true

			if loc, exists := localByName[rName]; exists && loc.present {
				if loc.id != rr.ID {
					movedTagDiagnostics = append(movedTagDiagnostics, PlannedFetchCandidate{
						SourceName:     rName,
						SourceID:       rr.ID,
						Destination:    rr.Name,
						ResolvedDest:   loc.resolvedName,
						HasDestination: true,
						OldPresent:     true,
						OldID:          loc.id,
						Effective:      false,
						Kind:           ChangeRefused,
						Reason:         "would clobber existing tag",
						Cause: &ChangeRefusedError{
							Remote:      remoteLabel,
							Source:      rName,
							Destination: loc.resolvedName,
							OldID:       loc.id,
							NewID:       rr.ID,
							Reason:      "would clobber existing tag",
						},
					})
				}
				continue
			}

			checkTarget := rr.ID
			if rr.HasPeeled && rr.PeeledID.IsSet() && !rr.PeeledID.IsNull() {
				checkTarget = rr.PeeledID
			}
			targetHeld, hErr := hasInReader(noFetchCtx, quar.UnionView(), checkTarget)
			if hErr != nil {
				cleanupOnErr()
				return plan, hErr
			}
			if !targetHeld {
				continue
			}
			pendingAutoTags = append(pendingAutoTags, rr)
			tagObjHeld, tErr := hasInReader(noFetchCtx, quar.UnionView(), rr.ID)
			if tErr != nil {
				cleanupOnErr()
				return plan, tErr
			}
			if !tagObjHeld && !slices.Contains(backfillTagIDs, rr.ID) {
				backfillTagIDs = append(backfillTagIDs, rr.ID)
			}
		}

		if len(backfillTagIDs) > 0 {
			bfOpts := fOpts
			bfOpts.Quarantine = quar
			bfOpts.WantIDs = backfillTagIDs
			bfOpts.WantRefs = nil
			bfOpts.TagFollowing = transport.FetchTagsNone
			bfOpts.Depth = transport.DepthSpec{}
			bfOpts.Unshallow = false
			bfOpts.UpdateShallow = false
			bfOpts.UnpromotedDelivery = true
			bfOpts.EnableBundleURI = false
			bfOpts.BundleURI = ""
			bfRes, bfErr := peer.Fetch(ctx, bfOpts)
			if bfErr != nil {
				cleanupOnErr()
				return plan, bfErr
			}
			plan.Backfill = &bfRes
		}

		for _, rr := range pendingAutoTags {
			autoFollowedRows = append(autoFollowedRows, mappedFetchRow{
				sourceName:     rr.Name.String(),
				sourceID:       rr.ID,
				destination:    rr.Name,
				hasDestination: true,
				force:          false,
				forMerge:       false,
				provenance:     []string{"auto-tag"},
			})
		}
	}

	// 7. Classify candidates through `quar.UnionView`!
	shallowRefusedByWant := make(map[object.ID]transport.ShallowUpdateRefusedError)
	for _, sr := range plan.Transfer.ShallowRefusals {
		shallowRefusedByWant[sr.WantedID] = sr
	}

	classReader := wrapWithGraphAccel(quar.UnionView(), opts.GraphAccelerator)
	if repBounds := quar.ReplacementBoundary(); len(repBounds) > 0 {
		classReader = shallow.WithBoundaries(classReader, repBounds)
	}

	effActionPrefix := cmp.Or(opts.ReflogActionPrefix, "fetch")
	effHead := effectiveHeadRef(opts.HeadRef)
	classifyRow := func(r mappedFetchRow, effective bool) (PlannedFetchCandidate, error) {
		resolvedDest := r.destination
		if r.hasDestination && r.destination.String() == "HEAD" {
			resolvedDest = effHead
		}
		cand := PlannedFetchCandidate{
			SourceName:     r.sourceName,
			SourceID:       r.sourceID,
			Destination:    r.destination,
			ResolvedDest:   resolvedDest,
			HasDestination: r.hasDestination,
			Force:          r.force,
			Effective:      effective,
			Provenance:     slices.Clone(r.provenance),
		}
		if r.hasDestination {
			if loc, exists := localByName[resolvedDest.String()]; exists && loc.present {
				cand.ResolvedDest = loc.resolvedName
				if !loc.id.IsSet() && loc.symbolic {
					cand.OldPresent = false
				} else if loc.id.IsSet() {
					cand.OldPresent = true
					cand.OldID = loc.id
				}
			}
		}

		if srErr, isShRefused := shallowRefusedByWant[r.sourceID]; isShRefused {
			cpErr := srErr
			cpErr.SourceName = r.sourceName
			cand.Kind = ChangeRefused
			cand.Reason = "shallow update refused"
			cand.Cause = &cpErr
			return cand, nil
		}

		if !r.hasDestination {
			cand.Kind = ChangeUnchanged
			return cand, nil
		}

		if cand.OldPresent && cand.OldID == r.sourceID {
			cand.Kind = ChangeUnchanged
			return cand, nil
		}

		newObj, nErr := classReader.Object(noFetchCtx, r.sourceID)
		if nErr != nil {
			return cand, nErr
		}
		isBranchDest := strings.HasPrefix(cand.ResolvedDest.String(), "refs/heads/")
		if isBranchDest && newObj.Kind() != object.KindCommit {
			reason := "cannot update branch to non-commit object"
			cand.Kind = ChangeRefused
			cand.Reason = reason
			cand.Cause = &ChangeRefusedError{
				Remote:      remoteLabel,
				Source:      r.sourceName,
				Destination: cand.ResolvedDest,
				OldID:       cand.OldID,
				NewID:       r.sourceID,
				Reason:      reason,
			}
			return cand, nil
		}

		if !cand.OldPresent {
			cand.Kind = ChangeNew
			cand.HistoryMessage = cmp.Or(r.historyMessage, formatFetchStoringMessage(opts.MappingPolicy, effActionPrefix, r.sourceName))
			return cand, nil
		}

		if strings.HasPrefix(cand.ResolvedDest.String(), "refs/tags/") {
			if r.force {
				cand.Kind = ChangeForced
				cand.HistoryMessage = cmp.Or(r.historyMessage, formatFetchActionMessage(opts.MappingPolicy, effActionPrefix, "updating tag"))
				return cand, nil
			}
			reason := "would clobber existing tag"
			cand.Kind = ChangeRefused
			cand.Reason = reason
			cand.Cause = &ChangeRefusedError{
				Remote:      remoteLabel,
				Source:      r.sourceName,
				Destination: cand.ResolvedDest,
				OldID:       cand.OldID,
				NewID:       r.sourceID,
				Reason:      reason,
			}
			return cand, nil
		}

		var oldCm, newCm object.Commit
		if oldObj, oErr := classReader.Object(noFetchCtx, cand.OldID); oErr == nil {
			oldCm, _ = peelObjectToCommit(noFetchCtx, oldObj, classReader)
		}
		newCm, _ = peelObjectToCommit(noFetchCtx, newObj, classReader)

		if oldCm == nil || newCm == nil {
			cand.Kind = ChangeForced
			cand.HistoryMessage = cmp.Or(r.historyMessage, formatFetchStoringMessage(opts.MappingPolicy, effActionPrefix, r.sourceName))
			return cand, nil
		}

		ancRes, aErr := revision.IsAncestor(noFetchCtx, oldCm, newCm)
		if aErr != nil {
			return cand, aErr
		}
		if ancRes.IsAncestor {
			cand.Kind = ChangeFastForward
			cand.HistoryMessage = cmp.Or(r.historyMessage, formatFetchActionMessage(opts.MappingPolicy, effActionPrefix, "fast-forward"))
			return cand, nil
		}
		if r.force {
			cand.Kind = ChangeForced
			cand.HistoryMessage = cmp.Or(r.historyMessage, formatFetchActionMessage(opts.MappingPolicy, effActionPrefix, "forced-update"))
			if opts.ShowForcedUpdates {
				emitNoticeEvent(opts.Events, "forced-update", fmt.Sprintf("forced update: %s -> %s", r.sourceName, cand.ResolvedDest))
			}
			return cand, nil
		}
		reason := "non-fast-forward"
		cand.Kind = ChangeRefused
		cand.Reason = reason
		cand.Cause = &ChangeRefusedError{
			Remote:      remoteLabel,
			Source:      r.sourceName,
			Destination: cand.ResolvedDest,
			OldID:       cand.OldID,
			NewID:       r.sourceID,
			Reason:      reason,
		}
		return cand, nil
	}

	for _, r := range selectedRows {
		c, cErr := classifyRow(r, true)
		if cErr != nil {
			cleanupOnErr()
			return plan, cErr
		}
		if c.HasDestination {
			plan.Candidates = append(plan.Candidates, c)
		}
	}
	for _, ar := range autoFollowedRows {
		c, cErr := classifyRow(ar, false)
		if cErr != nil {
			cleanupOnErr()
			return plan, cErr
		}
		plan.Candidates = append(plan.Candidates, c)
	}
	plan.Candidates = append(plan.Candidates, movedTagDiagnostics...)
	for i := range pruneCands {
		pruneCands[i].HistoryMessage = cmp.Or(opts.PruneHistoryMsg, formatPruneMessage(opts.MappingPolicy))
		plan.Candidates = append(plan.Candidates, pruneCands[i])
	}

	// 8. Plan `followRemoteHEAD` symbolic change!
	if opts.MappingPolicy == MappingPolicyGit && len(opts.ExplicitSpecs) == 0 {
		symCand, notice := planFollowRemoteHead(opts, listing, localByName, plan.Candidates)
		if notice != "" {
			plan.Notices = append(plan.Notices, notice)
			emitNoticeEvent(opts.Events, "follow-remote-head", notice)
		}
		if symCand != nil {
			plan.Candidates = append(plan.Candidates, *symCand)
		}
	}

	// 9. Build `FETCH_HEAD` records, including `autoFollowedRows`!
	var mergeSourceSet map[string]bool
	if opts.MappingPolicy == MappingPolicyGit && len(opts.ExplicitSpecs) == 0 && opts.Tracking != nil {
		if curBr, okCur := resolveCurrentBranch(opts.CurrentBranch, opts.HeadRef, localByName); okCur {
			shortBranch := strings.TrimPrefix(curBr.String(), "refs/heads/")
			if bt, ok := opts.Tracking.LookupBranchTracking(shortBranch); ok && !bt.Upstream.IsZero() {
				mergeSourceSet = make(map[string]bool, 2)
				if remoteSrc, mappedOK := mapLocalTrackingToRemoteRef(opts.Remote.FetchSpecs, bt.Upstream.String()); mappedOK {
					mergeSourceSet[remoteSrc] = true
				} else if opts.Remote.Name == "." && strings.HasPrefix(bt.Upstream.String(), "refs/heads/") {
					mergeSourceSet[bt.Upstream.String()] = true
				}
			}
		}
	}

	seenFH := make(map[string]bool)
	appendFetchHeadRow := func(r mappedFetchRow) {
		if r.ignoreFetchHead {
			return
		}
		if _, isShRefused := shallowRefusedByWant[r.sourceID]; isShRefused {
			return
		}
		fhKey := fmt.Sprintf("%s\x00%s", r.sourceName, r.sourceID)
		if seenFH[fhKey] {
			return
		}
		seenFH[fhKey] = true
		forMerge := r.forMerge
		if !forMerge && mergeSourceSet != nil && mergeSourceSet[r.sourceName] {
			forMerge = true
		}
		if forMerge {
			if o, oErr := classReader.Object(noFetchCtx, r.sourceID); oErr != nil {
				forMerge = false
			} else if cm, cErr := peelObjectToCommit(noFetchCtx, o, classReader); cErr != nil || cm == nil {
				forMerge = false
			}
		}
		plan.FetchHead = append(plan.FetchHead, transport.FetchHeadRecord{
			ID:         r.sourceID,
			ForMerge:   forMerge,
			SourceName: r.sourceName,
			RemoteURL:  redactedURL,
		})
	}
	for _, r := range selectedRows {
		appendFetchHeadRow(r)
	}
	for _, ar := range autoFollowedRows {
		appendFetchHeadRow(ar)
	}

	// 10. Dry-run discards private quarantine!
	if opts.DryRun {
		_ = quar.Discard()
		plan.Quarantine = nil
		plan.Applicable = false
		return plan, nil
	}

	plan.Quarantine = quar
	return plan, nil
}

func buildClientFetchOptions(format object.Format, opts FetchOptions, listing *transport.ListResult, wantIDs []object.ID) transport.FetchOptions {
	tr := opts.Transfer
	fOpts := transport.FetchOptions{
		Format:              format,
		Objects:             opts.Objects,
		Persister:           opts.Persister,
		Publisher:           opts.Publisher,
		QuarantineOpener:    tr.QuarantineOpener,
		Shallow:             opts.Shallow,
		Promisor:            opts.Promisor,
		GraphAccelerator:    opts.GraphAccelerator,
		BlobResolver:        opts.BlobResolver,
		SparsePatternParser: opts.SparsePatternParser,
		Listing:             listing,
		WantIDs:             wantIDs,
		LocalTips:           slices.Clone(tr.LocalTips),
		UnconditionalTips:   slices.Clone(tr.UnconditionalTips),
		Depth:               tr.Depth,
		Unshallow:           tr.Unshallow,
		UpdateShallow:       tr.UpdateShallow,
		CloneMode:           tr.CloneMode,
		RejectShallowRemote: tr.RejectShallowRemote,
		Refetch:             tr.Refetch,
		FilterSpec:          tr.FilterSpec,
		PromisorAcceptance: func() *transport.PromisorAcceptOptions {
			if pa, ok := tr.PromisorAcceptance.Get(); ok {
				return &pa
			}
			return nil
		}(),
		ConfiguredPromisors: slices.Clone(tr.ConfiguredPromisors),
		EnableBundleURI:     !opts.DryRun && tr.EnableBundleURI,
		BundleURI: func() string {
			if opts.DryRun {
				return ""
			}
			return tr.BundleURI
		}(),
		BundleOpener:             tr.BundleOpener,
		SavedBundleCreationToken: tr.SavedBundleCreationToken,
		BundleURLPolicy:          tr.BundleURLPolicy,
		BundleSchemePolicy:       tr.BundleSchemePolicy,
		BundleMaxNestingDepth:    tr.BundleMaxNestingDepth,
		BundleMaxBundles:         tr.BundleMaxBundles,
		BundleMaxAggregateBytes:  tr.BundleMaxAggregateBytes,
		BundleHeaderBounds:       tr.BundleHeaderBounds,
		BundleCarrierBounds:      tr.BundleCarrierBounds,
		Negotiator:               tr.Negotiator,
		MaxUnproductiveHaves:     tr.MaxUnproductiveHaves,
		ServerOptions:            slices.Clone(tr.ServerOptions),
		NoProgress:               tr.NoProgress,
		ThinPack:                 tr.ThinPack,
		OFSDelta:                 tr.OFSDelta,
		KeepPack:                 tr.KeepPack,
		UnpackLimit:              tr.UnpackLimit,
		DryRun:                   opts.DryRun,
		NoDependents:             tr.NoDependents,
		UnpromotedDelivery:       true,
		EnableObjectCheck:        tr.EnableObjectCheck,
		ObjectCheck:              tr.ObjectCheck,
		MaxPackBytes:             tr.MaxPackBytes,
		MaxWholeObjectBytes:      tr.MaxWholeObjectBytes,
		MaxDeltaResultBytes:      tr.MaxDeltaResultBytes,
		MaxDeltaChainDepth:       tr.MaxDeltaChainDepth,
		MaxWorkspaceBytes:        tr.MaxWorkspaceBytes,
		Wire:                     tr.Wire,
		Events:                   opts.Events,
	}
	effFilterSpec, fromRemote, _ := resolveEffectiveFilterSpec(tr.Filter, tr.FilterSpec, opts.Remote.Filter, opts.Remote.PartialCloneFilter)
	fOpts.FilterSpec = effFilterSpec
	if opts.Remote.Promisor || fromRemote || fOpts.FilterSpec != "" {
		fOpts.PromisorRemoteName = opts.Remote.Name
	}
	if opts.Remote.Promisor {
		fOpts.FromPromisor = true
	}
	if len(fOpts.ServerOptions) == 0 && len(opts.Remote.ServerOptions) > 0 {
		fOpts.ServerOptions = slices.Clone(opts.Remote.ServerOptions)
	}
	return fOpts
}

func formatFetchActionMessage(policy MappingPolicy, prefix, action string) string {
	if policy == MappingPolicyDirect {
		return ""
	}
	return prefix + ": " + action
}

func formatFetchStoringMessage(policy MappingPolicy, prefix, sourceName string) string {
	if policy == MappingPolicyDirect {
		return ""
	}
	switch {
	case strings.HasPrefix(sourceName, "refs/tags/"):
		return prefix + ": storing tag"
	case strings.HasPrefix(sourceName, "refs/heads/"):
		return prefix + ": storing head"
	default:
		return prefix + ": storing ref"
	}
}

func formatPruneMessage(policy MappingPolicy) string {
	if policy == MappingPolicyDirect {
		return ""
	}
	return "fetch: prune"
}

func planFollowRemoteHead(
	opts FetchOptions,
	listing transport.ListResult,
	localByName map[string]localRefEntry,
	candidates []PlannedFetchCandidate,
) (*PlannedFetchCandidate, string) {
	mode := opts.Remote.FollowRemoteHEAD
	if mode == settings.FollowRemoteHeadNever {
		return nil, ""
	}

	var headSymTarget reference.Name
	var headID object.ID
	hasHead := false
	for _, r := range listing.Refs {
		if r.Name.String() == "HEAD" {
			hasHead = true
			headID = r.ID
			if r.HasSymref {
				headSymTarget = r.SymrefTarget
			}
			break
		}
	}
	if !hasHead {
		return nil, ""
	}
	if headSymTarget.IsZero() && headID.IsSet() && !headID.IsNull() {
		var matchingBranches []reference.Name
		for _, r := range listing.Refs {
			if strings.HasPrefix(r.Name.String(), "refs/heads/") && r.ID == headID {
				matchingBranches = append(matchingBranches, r.Name)
			}
		}
		if len(matchingBranches) == 1 {
			headSymTarget = matchingBranches[0]
		}
	}
	if !strings.HasPrefix(headSymTarget.String(), "refs/heads/") {
		return nil, ""
	}
	branchShort := strings.TrimPrefix(headSymTarget.String(), "refs/heads/")

	// Bare mirror case ONLY: never retarget `HEAD` in a non-bare worktree merely
	// because `Remote.Mirror` is true!
	if opts.BareMirror {
		headRef := effectiveHeadRef(opts.HeadRef)
		existing, exists := localByName[headRef.String()]
		if exists && existing.symbolic && existing.symTarget == headSymTarget {
			return nil, ""
		}
		return &PlannedFetchCandidate{
			SourceName:      "HEAD",
			Destination:     headRef,
			ResolvedDest:    headRef,
			HasDestination:  true,
			OldPresent:      exists && existing.present,
			OldSymbolic:     existing.symbolic,
			OldID:           existing.id,
			OldSymrefTarget: existing.symTarget,
			NewSymbolic:     true,
			NewSymrefTarget: headSymTarget,
			Effective:       true,
			Kind:            ChangeSymbolic,
			HistoryMessage:  cmp.Or(opts.SymbolicHeadMsg, "fetch"),
		}, ""
	}

	if opts.Remote.Name == "" {
		return nil, ""
	}
	dstHeadStr := "refs/remotes/" + opts.Remote.Name + "/HEAD"
	targetTrackStr := "refs/remotes/" + opts.Remote.Name + "/" + branchShort
	dstHead, err1 := reference.NewName(dstHeadStr)
	targetTrack, err2 := reference.NewName(targetTrackStr)
	if err1 != nil || err2 != nil {
		return nil, ""
	}

	trackingAvailable := false
	if locTgt, exists := localByName[targetTrackStr]; exists && locTgt.present && locTgt.id.IsSet() {
		trackingAvailable = true
	}
	for _, c := range candidates {
		if c.ResolvedDest == targetTrack {
			if c.Kind == ChangeNew || c.Kind == ChangeFastForward || c.Kind == ChangeForced || c.Kind == ChangeUnchanged {
				trackingAvailable = true
			} else if c.Kind == ChangePruned {
				trackingAvailable = false
			}
		}
	}
	if !trackingAvailable {
		return nil, ""
	}

	existing, exists := localByName[dstHeadStr]
	if exists && existing.present {
		if mode == settings.FollowRemoteHeadWarn {
			exempted := opts.Remote.WarnIfNotBranch != "" && opts.Remote.WarnIfNotBranch == branchShort
			if !exempted {
				prefix := "refs/remotes/" + opts.Remote.Name + "/"
				mismatch := false
				existingDesc := ""
				if !existing.symbolic && existing.id.IsSet() && !existing.id.IsNull() {
					mismatch = true
					existingDesc = existing.id.String()
				} else if existing.symbolic && strings.HasPrefix(existing.symTarget.String(), prefix) {
					curBranch := strings.TrimPrefix(existing.symTarget.String(), prefix)
					if curBranch != branchShort {
						mismatch = true
						existingDesc = curBranch
					}
				}
				if mismatch {
					return nil, fmt.Sprintf("remote HEAD refers to '%s', but local %s points to '%s'", branchShort, dstHeadStr, existingDesc)
				}
			}
			return nil, ""
		}
		if mode == settings.FollowRemoteHeadCreate {
			return nil, ""
		}
		if existing.symbolic && existing.symTarget == targetTrack {
			return nil, ""
		}
	}

	return &PlannedFetchCandidate{
		SourceName:      "HEAD",
		Destination:     dstHead,
		ResolvedDest:    dstHead,
		HasDestination:  true,
		OldPresent:      exists && existing.present,
		OldSymbolic:     existing.symbolic,
		OldID:           existing.id,
		OldSymrefTarget: existing.symTarget,
		NewSymbolic:     true,
		NewSymrefTarget: targetTrack,
		Effective:       true,
		Kind:            ChangeSymbolic,
		HistoryMessage:  cmp.Or(opts.SymbolicHeadMsg, "fetch"),
	}, ""
}

// ApplyFetchPlan promotes a non-dry-run [FetchPlan]'s quarantine store and
// applies its eligible reference, prune, and symbolic `HEAD` updates under
// atomic or non-atomic batch rules.
func ApplyFetchPlan(
	ctx context.Context,
	plan *FetchPlan,
	opts FetchOptions,
) (FetchResult, error) {
	if ctx == nil {
		panic("remote: nil context.Context in ApplyFetchPlan is misuse")
	}
	if plan == nil || plan.DryRun {
		return FetchResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", "cannot apply a nil or descriptive dry-run FetchPlan", nil)
	}
	// Check closed quarantine BEFORE cancellation!
	if plan.Quarantine == nil || plan.Quarantine.IsClosed() || !plan.Applicable {
		return FetchResult{Plan: *plan}, &object.CapabilityUnavailableError{
			Capability: "active-quarantine",
			Subject:    "FetchQuarantine",
		}
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{Plan: *plan}, err
	}

	noFetchCtx := promisor.WithoutFetch(ctx)
	res := FetchResult{
		Plan:     *plan,
		Outcomes: make([]CandidateOutcome, len(plan.Candidates)),
	}
	defer func() {
		if plan.Quarantine != nil {
			_ = plan.Quarantine.Discard()
			plan.Applicable = false
		}
	}()

	var refusedEffective []RefusalRecord
	hasEligibleMutation := false
	for i, c := range plan.Candidates {
		switch c.Kind {
		case ChangeRefused:
			res.Outcomes[i] = CandidateOutcome{
				Source:      c.SourceName,
				Destination: c.ResolvedDest,
				Kind:        c.Kind,
				State:       CandidateFailed,
				Reason:      c.Reason,
				Cause:       c.Cause,
			}
			if c.Effective {
				refusedEffective = append(refusedEffective, RefusalRecord{
					Source:      c.SourceName,
					Destination: c.ResolvedDest,
					OldID:       c.OldID,
					NewID:       c.SourceID,
					Reason:      c.Reason,
					Cause:       c.Cause,
				})
			}
		case ChangeUnchanged:
			res.Outcomes[i] = CandidateOutcome{
				Source:      c.SourceName,
				Destination: c.ResolvedDest,
				Kind:        c.Kind,
				State:       CandidateApplied,
			}
		default:
			hasEligibleMutation = true
		}
	}

	// Atomic whole-plan refusal check BEFORE object publication or reference
	// changes!
	if plan.Atomic && len(refusedEffective) > 0 {
		for i, c := range plan.Candidates {
			if c.Kind != ChangeRefused {
				res.Outcomes[i] = CandidateOutcome{
					Source:      c.SourceName,
					Destination: c.ResolvedDest,
					Kind:        c.Kind,
					State:       CandidateNotApplied,
					Reason:      "aborted by atomic fetch refusal",
				}
			}
		}
		return res, &ApplicationRefusedError{
			Phase:    "apply",
			Remote:   cmp.Or(plan.Remote, plan.RemoteURL),
			Atomic:   true,
			Refusals: refusedEffective,
			Reason:   "atomic fetch refused due to rejected candidate",
		}
	}

	if hasEligibleMutation && opts.Updater == nil {
		return res, newInvalidPlanError(refspec.ModeFetch, "", "", "", "reference.Updater is required to apply fetch reference updates", nil)
	}

	// Phase 1: Promote quarantine objects + shallow boundary + promisor marks!
	var pubStats transport.FetchResult
	promOpts := transport.PromoteQuarantineOptions{
		Persister:      opts.Persister,
		Publisher:      opts.Publisher,
		Shallow:        opts.Shallow,
		Promisor:       opts.Promisor,
		KeepPack:       opts.Transfer.KeepPack,
		UnpackLimit:    opts.Transfer.UnpackLimit,
		AllowWholePack: len(plan.Transfer.ShallowRefusals) == 0,
	}
	if pubErr := transport.PromoteFetchQuarantine(noFetchCtx, plan.Quarantine, promOpts, &pubStats); pubErr != nil {
		for i, c := range plan.Candidates {
			if c.Kind != ChangeRefused && c.Kind != ChangeUnchanged {
				res.Outcomes[i] = CandidateOutcome{
					Source:      c.SourceName,
					Destination: c.ResolvedDest,
					Kind:        c.Kind,
					State:       CandidateNotApplied,
					Reason:      "object publication failed",
					Cause:       pubErr,
				}
			}
		}
		return res, pubErr
	}
	res.ObjectsPublished = pubStats.ObjectsPublished
	res.PublishedViaPack = pubStats.PublishedViaPack
	res.PublishedPackNames = slices.Clone(pubStats.PublishedPackNames)
	res.ShallowPublished = pubStats.ShallowPublished

	if !hasEligibleMutation {
		return res, nil
	}

	// Phase 2: Apply reference updates!
	updCtx := noFetchCtx
	if plan.UpdateHeadOK && len(plan.checkedOutAllow) > 0 {
		var exempted []reference.Name
		for _, r := range plan.checkedOutAllow {
			exempted = append(exempted, r)
			if sc, ok := reference.UnwrapAs[reference.Scanner](opts.Updater); ok {
				if sl := reference.ResolveSlotIdentity(sc, r.String()); sl.FullName != "" && sl.FullName != r.String() {
					exempted = append(exempted, reference.RawName(sl.FullName))
				}
			}
		}
		updCtx = reference.WithAllowCheckedOutRefs(updCtx, exempted...)
	}

	hp, hasHP := reflog.HistoryPolicyOf(opts.Updater)
	buildBatchUpdate := func(c PlannedFetchCandidate) (reflog.BatchUpdate, bool) {
		oldExp := reference.ExpectNoRef()
		if c.OldPresent {
			if c.OldSymbolic {
				oldExp = reference.ExpectTarget(c.OldSymrefTarget)
			} else {
				oldExp = reference.ExpectID(c.OldID)
			}
		}
		var newSt reference.NewState
		switch c.Kind {
		case ChangePruned:
			newSt = reference.Delete()
		case ChangeSymbolic:
			newSt = reference.SetSymbolic(c.NewSymrefTarget)
		default:
			newSt = reference.SetDirect(c.SourceID)
		}

		var logIn opt.Val[reflog.Input]
		willLog := false
		if hasCommitterIdentity(opts.Committer) {
			should := true
			if hasHP {
				if okLog, lErr := hp.ShouldLog(updCtx, c.ResolvedDest, c.OldPresent); lErr == nil {
					should = okLog
				}
			}
			if should {
				willLog = true
				logIn = opt.Of(reflog.Input{
					Committer: opts.Committer,
					Message:   c.HistoryMessage,
				})
			}
		}
		return reflog.BatchUpdate{
			Name:    c.ResolvedDest,
			Old:     oldExp,
			New:     newSt,
			NoDeref: true,
			Log:     logIn,
		}, willLog
	}

	if plan.Atomic {
		var batchUpds []reflog.BatchUpdate
		var batchIndices []int
		var batchWillLog []bool
		for i, c := range plan.Candidates {
			if c.Kind == ChangeRefused || c.Kind == ChangeUnchanged {
				continue
			}
			bu, wl := buildBatchUpdate(c)
			batchUpds = append(batchUpds, bu)
			batchIndices = append(batchIndices, i)
			batchWillLog = append(batchWillLog, wl)
		}
		_, bErr := reflog.Update(updCtx, opts.Updater, reflog.Batch{
			Updates: batchUpds,
			Partial: false,
		})
		if bErr != nil {
			st := CandidateFailed
			if errors.Is(bErr, reference.ErrOutcomeUnknown) {
				st = CandidateNotApplied
			}
			for _, idx := range batchIndices {
				res.Outcomes[idx] = CandidateOutcome{
					Source:      plan.Candidates[idx].SourceName,
					Destination: plan.Candidates[idx].ResolvedDest,
					Kind:        plan.Candidates[idx].Kind,
					State:       st,
					Reason:      bErr.Error(),
					Cause:       bErr,
				}
			}
			return res, bErr
		}
		for pos, idx := range batchIndices {
			res.Outcomes[idx] = CandidateOutcome{
				Source:          plan.Candidates[idx].SourceName,
				Destination:     plan.Candidates[idx].ResolvedDest,
				Kind:            plan.Candidates[idx].Kind,
				State:           CandidateApplied,
				HistoryRecorded: batchWillLog[pos],
			}
		}
		return res, nil
	}

	var firstDepErr error
	appliedByTarget := make(map[reference.Name]bool)
	failedByTarget := make(map[reference.Name]bool)

	for pass := range 2 {
		wantSymbolic := pass == 1
		for i, c := range plan.Candidates {
			if c.Kind == ChangeRefused || c.Kind == ChangeUnchanged {
				if c.Kind == ChangeUnchanged {
					appliedByTarget[c.ResolvedDest] = true
				}
				continue
			}
			if (c.Kind == ChangeSymbolic) != wantSymbolic {
				continue
			}
			if wantSymbolic && failedByTarget[c.NewSymrefTarget] && !appliedByTarget[c.NewSymrefTarget] {
				res.Outcomes[i] = CandidateOutcome{
					Source:      c.SourceName,
					Destination: c.ResolvedDest,
					Kind:        c.Kind,
					State:       CandidateNotApplied,
					Reason:      fmt.Sprintf("symbolic target %s failed to update", c.NewSymrefTarget),
				}
				continue
			}
			bu, wl := buildBatchUpdate(c)
			_, uErr := reflog.Update(updCtx, opts.Updater, reflog.Batch{
				Updates: []reflog.BatchUpdate{bu},
			})
			if uErr != nil {
				failedByTarget[c.ResolvedDest] = true
				res.Outcomes[i] = CandidateOutcome{
					Source:      c.SourceName,
					Destination: c.ResolvedDest,
					Kind:        c.Kind,
					State:       CandidateFailed,
					Reason:      uErr.Error(),
					Cause:       uErr,
				}
				if firstDepErr == nil {
					firstDepErr = uErr
				}
				continue
			}
			appliedByTarget[c.ResolvedDest] = true
			res.Outcomes[i] = CandidateOutcome{
				Source:          c.SourceName,
				Destination:     c.ResolvedDest,
				Kind:            c.Kind,
				State:           CandidateApplied,
				HistoryRecorded: wl,
			}
		}
	}
	return res, firstDepErr
}

// ExecuteFetch composes optional [BundleBootstrapConfig] bootstrap,
// [PlanFetch], and (when `DryRun` is false) [ApplyFetchPlan].
func ExecuteFetch(ctx context.Context, opts FetchOptions) (FetchResult, error) {
	if ctx == nil {
		panic("remote: nil context.Context in ExecuteFetch is misuse")
	}
	return executeFetchWithExtraTips(ctx, opts, nil)
}

func executeFetchWithExtraTips(ctx context.Context, opts FetchOptions, extraNegotiationTips []transport.NamedTip) (FetchResult, error) {
	var bootComp *BundleBootstrapCompositionResult
	if bootCfg, ok := opts.BundleBootstrap.Get(); ok && bootCfg.URI != "" && !opts.DryRun {
		effURL := opts.RemoteURL
		if effURL == "" && len(opts.Remote.FetchURLs) > 0 {
			effURL = opts.Remote.FetchURLs[0]
		}
		if _, pErr := validateFetchOptionsPreflight(opts, effURL); pErr != nil {
			return FetchResult{}, pErr
		}
		compRes, bErr := executeBundleBootstrapPhases(ctx, BundleBootstrapExecutionOptions{
			Format:            opts.Format,
			Bootstrap:         bootCfg,
			Objects:           opts.Objects,
			Persister:         opts.Persister,
			Publisher:         opts.Publisher,
			Shallow:           opts.Shallow,
			Promisor:          opts.Promisor,
			LocalReferences:   opts.LocalReferences,
			Updater:           opts.Updater,
			Validator:         opts.Validator,
			EnableObjectCheck: opts.Transfer.EnableObjectCheck,
			ObjectCheck:       opts.Transfer.ObjectCheck,
			Committer:         opts.Committer,
			Events:            opts.Events,
		}, true)
		bootComp = &compRes
		if bErr != nil {
			return FetchResult{BundleBootstrap: bootComp}, bErr
		}
		extraNegotiationTips = mergeNegotiationTips(extraNegotiationTips, compRes.InstalledTips)
		opts.BundleBootstrap = opt.Val[BundleBootstrapConfig]{}
	}

	plan, err := planFetchInternal(ctx, opts, extraNegotiationTips)
	if bootComp != nil && len(bootComp.Bootstrap.Notices) > 0 {
		plan.Notices = append(slices.Clone(bootComp.Bootstrap.Notices), plan.Notices...)
	}
	if err != nil {
		if bootComp != nil && len(bootComp.Steps) >= 4 {
			bootComp.Steps[3] = BundleFetchStep{
				Phase:  "remote-fetch",
				State:  BundleStepFailed,
				Reason: urlpolicy.RedactInlineURLs(err.Error()),
				Cause:  err,
			}
		}
		return FetchResult{Plan: plan, BundleBootstrap: bootComp}, err
	}
	if opts.DryRun {
		return FetchResult{Plan: plan}, nil
	}
	res, err := ApplyFetchPlan(ctx, &plan, opts)
	res.BundleBootstrap = bootComp
	if bootComp != nil && len(bootComp.Steps) >= 4 {
		if err != nil {
			bootComp.Steps[3] = BundleFetchStep{
				Phase:  "remote-fetch",
				State:  BundleStepFailed,
				Reason: urlpolicy.RedactInlineURLs(err.Error()),
				Cause:  err,
			}
		} else {
			bootComp.Steps[3] = BundleFetchStep{
				Phase: "remote-fetch",
				State: BundleStepApplied,
			}
		}
	}
	return res, err
}
