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
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// LeaseExpectationKind selects how a [LeaseSpec] determines the expected remote
// value of a leased destination reference.
type LeaseExpectationKind uint8

const (
	// LeaseFromTracking derives the expected remote reference value from local tracking state.
	LeaseFromTracking LeaseExpectationKind = 0
	// LeaseExpectAbsent expects the remote destination reference to be absent.
	LeaseExpectAbsent LeaseExpectationKind = 1
	// LeaseExpectID expects the remote destination reference to match an explicit object ID.
	LeaseExpectID LeaseExpectationKind = 2
)

// Valid reports whether k is a defined [LeaseExpectationKind] constant.
func (k LeaseExpectationKind) Valid() bool {
	return k <= LeaseExpectID
}

// String returns "tracking", "absent", or "id".
func (k LeaseExpectationKind) String() string {
	switch k {
	case LeaseFromTracking:
		return "tracking"
	case LeaseExpectAbsent:
		return "absent"
	case LeaseExpectID:
		return "id"
	default:
		return fmt.Sprintf("LeaseExpectationKind(%d)", k)
	}
}

// LeaseSpec configures `force-with-lease` for a specific destination reference
// (or all pushed destinations when `Ref.IsZero`).
type LeaseSpec struct {
	Ref        reference.Name
	Kind       LeaseExpectationKind
	ExpectedID object.ID
}

// PlannedPushCandidate describes one mapped and locally classified push
// candidate in [PushPlan].
type PlannedPushCandidate struct {
	SourceName      string
	SourceID        object.ID
	Delete          bool
	Destination     reference.Name
	OldPresent      bool
	OldID           object.ID
	ExpectKind      transport.PushExpectationKind
	ExpectedID      object.ID
	LeaseSatisfied  bool
	TrackingDerived bool
	Force           bool
	Kind            ChangeKind
	Reason          string
	Cause           error
	HistoryMessage  string
	Provenance      []string
}

// PushOptions configures [PlanPush] and [ExecutePush] using plain scalar
// toggles and single-source-of-truth capability fields paired with
// [DefaultPushOptions].
type PushOptions struct {
	MappingPolicy           MappingPolicy
	Format                  object.Format
	Remote                  Remote
	FetchRemoteName         string
	RemoteURL               string
	Peer                    transport.Peer
	Dial                    transport.DialOptions
	Transfer                PushTransferOptions
	ExplicitSpecs           []refspec.Spec
	DirectIntents           []DirectPushIntent
	Objects                 object.Reader
	LocalReferences         transport.ReferenceSource
	Updater                 reference.Updater
	Reflogs                 reflog.Reader
	Validator               reference.Validator
	Shallow                 shallow.Source
	GraphAccelerator        revision.GraphAccelerator
	ReachabilityAccelerator revision.ObjectReachabilityAccelerator
	ExpressionResolver      ExpressionResolver
	GlobCompiler            pattern.GlobCompiler
	Tracking                revision.TrackingSource
	HeadRef                 reference.Name
	CurrentBranch           opt.Val[reference.Name]
	PushDefault             settings.PushDefaultMode
	AutoSetupRemote         bool
	AllBranches             bool
	AllTags                 bool
	DeleteRefs              []reference.Name
	FollowTags              bool
	Prune                   bool
	Mirror                  bool
	Force                   bool
	Leases                  []LeaseSpec
	ForceIfIncludes         bool
	Atomic                  bool
	DryRun                  bool
	TrackingHistoryMsg      string
	Committer               object.Identity
	Events                  transport.EventSink
}

// DefaultPushOptions returns standard [PushOptions] using [MappingPolicyGit],
// [settings.PushDefaultSimple], [transport.DefaultDialOptions], and
// [DefaultPushTransferOptions].
func DefaultPushOptions() PushOptions {
	return PushOptions{
		MappingPolicy: MappingPolicyGit,
		PushDefault:   settings.PushDefaultSimple,
		Dial:          transport.DefaultDialOptions(),
		Transfer:      DefaultPushTransferOptions(),
	}
}

// PushPlan holds the immutable push candidates, compiled
// [transport.ClientPushCommand] slice, and proposed upstream tracking edits
// returned by [PlanPush].
type PushPlan struct {
	Remote           string
	RemoteURL        string
	Format           object.Format
	MappingPolicy    MappingPolicy
	Atomic           bool
	DryRun           bool
	Listing          transport.ListResult
	Candidates       []PlannedPushCandidate
	Commands         []transport.ClientPushCommand
	ProposedTracking []ProposedUpstreamTracking
}

// PushResult holds the push plan, wire [transport.PushResult], per-candidate
// outcomes, and post-push local tracking update outcomes of [ExecutePush].
type PushResult struct {
	Plan             PushPlan
	Transfer         transport.PushResult
	Outcomes         []CandidateOutcome
	TrackingOutcomes []CandidateOutcome
	TrackingErr      error
}

func validatePushPreflight(opts PushOptions, effURL string) error {
	if !opts.MappingPolicy.Valid() {
		return newInvalidPlanError(refspec.ModePush, "", "", "", "invalid MappingPolicy", nil)
	}
	if !opts.PushDefault.Valid() {
		return newInvalidPlanError(refspec.ModePush, "", "", "", "invalid PushDefaultMode", nil)
	}
	if opts.MappingPolicy == MappingPolicyDirect {
		if len(opts.ExplicitSpecs) > 0 || opts.Mirror || opts.AllBranches || opts.AllTags || len(opts.DeleteRefs) > 0 {
			return newInvalidPlanError(refspec.ModePush, "", "", "", "MappingPolicyDirect cannot be combined with Git refspec/selection flags", nil)
		}
		for i, di := range opts.DirectIntents {
			if di.Destination.IsZero() {
				return newInvalidPlanError(refspec.ModePush, "", "", "", fmt.Sprintf("DirectIntents[%d] has empty Destination", i), nil)
			}
			if !di.Delete && (!di.SourceID.IsSet() || di.SourceID.IsNull() || !di.SourceID.Format().Valid()) {
				return newInvalidPlanError(refspec.ModePush, "", "", di.Destination.String(), fmt.Sprintf("DirectIntents[%d] requires valid non-null SourceID unless Delete is true", i), nil)
			}
			if !di.ExpectKind.Valid() {
				return newInvalidPlanError(refspec.ModePush, "", "", di.Destination.String(), fmt.Sprintf("invalid DirectIntents[%d].ExpectKind", i), nil)
			}
			if di.ExpectKind == transport.PushExpectID && (!di.ExpectedID.IsSet() || di.ExpectedID.IsNull()) {
				return newInvalidPlanError(refspec.ModePush, "", "", di.Destination.String(), fmt.Sprintf("DirectIntents[%d] requires valid non-null ExpectedID for PushExpectID", i), nil)
			}
		}
	} else {
		if len(opts.DirectIntents) > 0 {
			return newInvalidPlanError(refspec.ModePush, "", "", "", "DirectIntents requires MappingPolicyDirect", nil)
		}
		if opts.Mirror && (len(opts.ExplicitSpecs) > 0 || opts.AllBranches || opts.AllTags || len(opts.DeleteRefs) > 0) {
			return newInvalidPlanError(refspec.ModePush, "", "", "", "Mirror push cannot be combined with ExplicitSpecs, AllBranches, AllTags, or DeleteRefs", nil)
		}
		if opts.AllBranches && (opts.AllTags || len(opts.DeleteRefs) > 0 || len(opts.ExplicitSpecs) > 0) {
			return newInvalidPlanError(refspec.ModePush, "", "", "", "AllBranches push cannot be combined with AllTags, DeleteRefs, or ExplicitSpecs", nil)
		}
		if opts.AllTags && len(opts.DeleteRefs) > 0 {
			return newInvalidPlanError(refspec.ModePush, "", "", "", "AllTags push cannot be combined with DeleteRefs", nil)
		}
		for _, s := range opts.ExplicitSpecs {
			if s.Mode() != refspec.ModePush {
				return &refspec.InvalidRefspecError{
					Raw:    s.Provenance(),
					Mode:   s.Mode(),
					Field:  "Mode",
					Reason: "PlanPush requires ModePush refspecs",
				}
			}
		}
		for _, s := range opts.Remote.PushSpecs {
			if s.Mode() != refspec.ModePush {
				return &refspec.InvalidRefspecError{
					Raw:    s.Provenance(),
					Mode:   s.Mode(),
					Field:  "Mode",
					Reason: "Remote.PushSpecs requires ModePush refspecs",
				}
			}
		}
		for i, dr := range opts.DeleteRefs {
			if dr.IsZero() {
				return newInvalidPlanError(refspec.ModePush, "", "", "", fmt.Sprintf("DeleteRefs[%d] must not be empty", i), nil)
			}
			if _, dErr := refspec.Construct(refspec.DirectSpec{
				Mode:            refspec.ModePush,
				SourceKind:      refspec.SourceDelete,
				DestinationKind: refspec.DestName,
				Destination:     dr.String(),
			}, object.SHA1); dErr != nil {
				return dErr
			}
		}
	}
	for i, ls := range opts.Leases {
		if !ls.Kind.Valid() {
			return newInvalidPlanError(refspec.ModePush, "", "", ls.Ref.String(), fmt.Sprintf("invalid Leases[%d].Kind", i), nil)
		}
		if ls.Kind == LeaseExpectID && (!ls.ExpectedID.IsSet() || ls.ExpectedID.IsNull()) {
			return newInvalidPlanError(refspec.ModePush, "", "", ls.Ref.String(), fmt.Sprintf("Leases[%d] requires valid non-null ExpectedID", i), nil)
		}
	}
	if opts.Peer == nil && effURL == "" {
		return newInvalidPlanError(refspec.ModePush, "", "", "", "either Peer or push URL is required", nil)
	}
	return nil
}

// PlanPush lists remote references, resolves direct or refspec/default push
// mappings, evaluates `force-with-lease`, `force-if-includes`, and Git's local
// rejection order, and compiles eligible updates down to typed
// [transport.ClientPushCommand] values without mutating any local or remote
// state.
func PlanPush(ctx context.Context, opts PushOptions) (PushPlan, error) {
	if ctx == nil {
		panic("remote: nil context.Context in PlanPush is misuse")
	}
	effURLs := EffectivePushURLs(opts.Remote)
	effURL := opts.RemoteURL
	if effURL == "" && len(effURLs) > 0 {
		effURL = effURLs[0]
	}
	redactedURL := urlpolicy.RedactURL(effURL)
	remoteLabel := cmp.Or(opts.Remote.Name, redactedURL)

	// 1. Validate local options BEFORE cancellation or I/O!
	if err := validatePushPreflight(opts, effURL); err != nil {
		return PushPlan{}, err
	}
	if err := ctx.Err(); err != nil {
		return PushPlan{}, err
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
			return PushPlan{}, dErr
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
		return PushPlan{}, err
	}

	lsOpts := transport.DefaultListRefsOptions()
	lsOpts.Service = transport.ServiceReceivePack
	lsOpts.Symrefs = true
	lsOpts.Peel = true
	lsOpts.Wire = opts.Transfer.Wire
	lsOpts.Events = opts.Events
	listing, err := peer.ListRefs(ctx, lsOpts)
	if err != nil {
		return PushPlan{}, err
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

	plan := PushPlan{
		Remote:        opts.Remote.Name,
		RemoteURL:     redactedURL,
		Format:        format,
		MappingPolicy: opts.MappingPolicy,
		Atomic:        opts.Atomic,
		DryRun:        opts.DryRun,
		Listing:       listing,
	}

	if listing.Mode == transport.TransferModeStatic && len(opts.Leases) > 0 {
		return plan, &transport.CapabilityMissingError{
			Service: transport.ServiceReceivePack,
			Phase:   "push",
			Feature: "force-with-lease",
			Reason:  "static WebDAV push does not support force-with-lease",
		}
	}

	remoteByName := make(map[string]transport.ServedRef, len(listing.Refs))
	for _, rr := range listing.Refs {
		if rr.Name.String() != "HEAD" && !rr.Unborn && (rr.UnknownID || (rr.ID.IsSet() && !rr.ID.IsNull())) {
			remoteByName[rr.Name.String()] = rr
		}
	}

	hasExplicitSelection := opts.AllBranches || opts.AllTags || len(opts.DeleteRefs) > 0 || len(opts.ExplicitSpecs) > 0
	effMirror := opts.Mirror || (opts.Remote.Mirror && !hasExplicitSelection)
	effPrune := opts.Prune || effMirror
	accelObjs := wrapWithGraphAccel(opts.Objects, opts.GraphAccelerator)

	type rawPushCand struct {
		srcName    string
		srcID      object.ID
		del        bool
		dst        reference.Name
		force      bool
		expectKind transport.PushExpectationKind
		expectID   object.ID
		histMsg    string
		prov       []string
	}
	var rawCands []rawPushCand

	if opts.MappingPolicy == MappingPolicyDirect {
		for _, di := range opts.DirectIntents {
			if di.Destination.IsZero() {
				return plan, newInvalidPlanError(refspec.ModePush, "", "", "", "empty DirectPushIntent.Destination", nil)
			}
			if _, vErr := refspec.ValidateMappedRefName(noFetchCtx, di.Destination.String(), opts.Validator); vErr != nil {
				return plan, vErr
			}
			rawCands = append(rawCands, rawPushCand{
				srcID:      di.SourceID,
				del:        di.Delete,
				dst:        di.Destination,
				force:      di.Force || opts.Force,
				expectKind: di.ExpectKind,
				expectID:   di.ExpectedID,
				histMsg:    di.HistoryMessage,
			})
		}
	} else {
		var specs []refspec.Spec
		switch {
		case effMirror:
			ms, mErr := refspec.Construct(refspec.DirectSpec{
				Mode:            refspec.ModePush,
				Force:           true,
				SourceKind:      refspec.SourcePattern,
				SourcePattern:   refspec.WildcardPattern{Prefix: "refs/"},
				DestinationKind: refspec.DestPattern,
				DestPattern:     refspec.WildcardPattern{Prefix: "refs/"},
			}, format)
			if mErr != nil {
				return plan, mErr
			}
			specs = append(specs, ms)
		case opts.AllBranches || opts.AllTags || len(opts.DeleteRefs) > 0 || len(opts.ExplicitSpecs) > 0:
			if opts.AllBranches {
				bs, bErr := refspec.Construct(refspec.DirectSpec{
					Mode:            refspec.ModePush,
					Force:           opts.Force,
					SourceKind:      refspec.SourcePattern,
					SourcePattern:   refspec.WildcardPattern{Prefix: "refs/heads/"},
					DestinationKind: refspec.DestPattern,
					DestPattern:     refspec.WildcardPattern{Prefix: "refs/heads/"},
				}, format)
				if bErr != nil {
					return plan, bErr
				}
				specs = append(specs, bs)
			}
			if opts.AllTags {
				ts, tErr := refspec.Construct(refspec.DirectSpec{
					Mode:            refspec.ModePush,
					Force:           opts.Force,
					SourceKind:      refspec.SourcePattern,
					SourcePattern:   refspec.WildcardPattern{Prefix: "refs/tags/"},
					DestinationKind: refspec.DestPattern,
					DestPattern:     refspec.WildcardPattern{Prefix: "refs/tags/"},
				}, format)
				if tErr != nil {
					return plan, tErr
				}
				specs = append(specs, ts)
			}
			for _, dr := range opts.DeleteRefs {
				ds, dErr := refspec.Construct(refspec.DirectSpec{
					Mode:            refspec.ModePush,
					SourceKind:      refspec.SourceDelete,
					DestinationKind: refspec.DestName,
					Destination:     dr.String(),
				}, format)
				if dErr != nil {
					return plan, dErr
				}
				specs = append(specs, ds)
			}
			specs = append(specs, opts.ExplicitSpecs...)
		case len(opts.Remote.PushSpecs) > 0:
			specs = slices.Clone(opts.Remote.PushSpecs)
		default:
			defSpecs, proposed, dErr := resolvePushDefaultSpecs(opts, format, localByName, remoteLabel)
			if dErr != nil {
				return plan, dErr
			}
			specs = defSpecs
			plan.ProposedTracking = append(plan.ProposedTracking, proposed...)
		}

		resolvedExprs, eErr := resolvePushSpecExpressions(noFetchCtx, format, accelObjs, specs, localByName, opts.ExpressionResolver)
		if eErr != nil {
			return plan, eErr
		}
		remoteListed := servedRefsToListedRefs(listing.Refs, true)
		mapped, mErr := refspec.MapPush(noFetchCtx, refspec.PushMapRequest{
			Format:              format,
			Specs:               specs,
			LocalRefs:           localListed,
			RemoteRefs:          remoteListed,
			ResolvedExpressions: resolvedExprs,
			Validator:           opts.Validator,
		})
		if mErr != nil {
			return plan, mErr
		}
		for _, mc := range mapped {
			srcName := mc.SourceName
			if loc, exists := localByName[srcName]; exists && !loc.resolvedName.IsZero() {
				srcName = loc.resolvedName.String()
			}
			rawCands = append(rawCands, rawPushCand{
				srcName: srcName,
				srcID:   mc.SourceID,
				del:     mc.Delete,
				dst:     mc.Destination,
				force:   mc.Force || opts.Force || effMirror,
				prov:    slices.Clone(mc.Provenance),
			})
		}

		// Prune / mirror deletions!
		if effPrune {
			queuedDst := make(map[reference.Name]bool, len(rawCands))
			for _, rc := range rawCands {
				queuedDst[rc.dst] = true
			}
			for _, rr := range listing.Refs {
				rName := rr.Name.String()
				if rName == "HEAD" || rr.Unborn || queuedDst[rr.Name] {
					continue
				}
				for _, s := range specs {
					if s.Negative() || s.Mode() != refspec.ModePush {
						continue
					}
					localSrc, ok := mapPushDestToLocalSource(s, rName)
					if !ok || refspec.IsExcludedByNegative(specs, localSrc) {
						continue
					}
					if loc, exists := localByName[localSrc]; !exists || !loc.present || !loc.id.IsSet() {
						queuedDst[rr.Name] = true
						rawCands = append(rawCands, rawPushCand{
							del:   true,
							dst:   rr.Name,
							force: true,
							prov:  []string{"prune"},
						})
						break
					}
				}
			}
		}

		// `--follow-tags`: ONLY missing annotated tags whose peeled commits are
		// reachable from pushed non-deleted tips!
		if opts.FollowTags && accelObjs != nil {
			var pushedCommits []object.Commit
			queuedDst := make(map[reference.Name]bool, len(rawCands))
			for _, rc := range rawCands {
				queuedDst[rc.dst] = true
				if !rc.del && rc.srcID.IsSet() {
					if o, oErr := accelObjs.Object(noFetchCtx, rc.srcID); oErr == nil {
						if cm, cErr := peelObjectToCommit(noFetchCtx, o, accelObjs); cErr == nil && cm != nil {
							pushedCommits = append(pushedCommits, cm)
						}
					}
				}
			}
			if len(pushedCommits) > 0 {
				reachableCommits := make(map[object.ID]bool)
				_, _ = revision.Walk(noFetchCtx, revision.WalkDefinition{Starts: pushedCommits}, func(we revision.WalkEntry) error {
					reachableCommits[we.Commit.ID()] = true
					return nil
				})
				for _, lr := range localOrdered {
					if !strings.HasPrefix(lr.name.String(), "refs/tags/") || lr.symbolic || queuedDst[lr.name] {
						continue
					}
					if _, existsRemote := remoteByName[lr.name.String()]; existsRemote {
						continue
					}
					tobj, oErr := accelObjs.Object(noFetchCtx, lr.id)
					if oErr != nil || tobj.Kind() != object.KindTag {
						continue
					}
					peeledCm, cErr := peelObjectToCommit(noFetchCtx, tobj, accelObjs)
					if cErr != nil || peeledCm == nil || !reachableCommits[peeledCm.ID()] {
						continue
					}
					queuedDst[lr.name] = true
					rawCands = append(rawCands, rawPushCand{
						srcName: lr.name.String(),
						srcID:   lr.id,
						dst:     lr.name,
						prov:    []string{"follow-tags"},
					})
				}
			}
		}
	}

	// Coalesce raw push candidates by destination!
	var coalesced []rawPushCand
	byDst := make(map[reference.Name]int)
	for _, rc := range rawCands {
		if prevIdx, dup := byDst[rc.dst]; dup {
			prev := &coalesced[prevIdx]
			if prev.del != rc.del || prev.srcID != rc.srcID {
				return plan, newInvalidPlanError(refspec.ModePush, "", rc.srcName, rc.dst.String(), fmt.Sprintf("conflicting push updates to %s", rc.dst), nil)
			}
			prev.force = prev.force || rc.force
			if prev.histMsg == "" {
				prev.histMsg = rc.histMsg
			}
			continue
		}
		byDst[rc.dst] = len(coalesced)
		coalesced = append(coalesced, rc)
	}

	matchLeaseSpec := func(dst reference.Name) *LeaseSpec {
		var wildcardLease *LeaseSpec
		dstStr := dst.String()
		for i := range opts.Leases {
			ls := &opts.Leases[i]
			if ls.Ref.IsZero() {
				if wildcardLease == nil {
					wildcardLease = ls
				}
				continue
			}
			if ls.Ref == dst {
				return ls
			}
			if !strings.HasPrefix(ls.Ref.String(), "refs/") && ls.Ref.String() != "HEAD" {
				for _, cand := range refspec.DWIMCandidates(ls.Ref.String()) {
					if cand == dstStr {
						return ls
					}
				}
			}
		}
		return wildcardLease
	}

	for _, rc := range coalesced {
		remRef, remPresent := remoteByName[rc.dst.String()]
		cand := PlannedPushCandidate{
			SourceName:     rc.srcName,
			SourceID:       rc.srcID,
			Delete:         rc.del,
			Destination:    rc.dst,
			OldPresent:     remPresent,
			OldID:          remRef.ID,
			ExpectKind:     rc.expectKind,
			ExpectedID:     rc.expectID,
			Force:          rc.force,
			HistoryMessage: rc.histMsg,
			Provenance:     rc.prov,
		}

		// 1. Check `force-with-lease` + `force-if-includes`!
		activeLease := matchLeaseSpec(rc.dst)
		if activeLease != nil {
			var expPresent bool
			var expID object.ID
			switch activeLease.Kind {
			case LeaseExpectAbsent:
				expPresent = false
				cand.ExpectKind = transport.PushExpectAbsent
			case LeaseExpectID:
				expPresent = true
				expID = activeLease.ExpectedID
				cand.ExpectKind = transport.PushExpectID
				cand.ExpectedID = expID
			case LeaseFromTracking:
				cand.TrackingDerived = true
				trackRef, hasTrack := mapRemoteRefToLocalTracking(opts.Remote.FetchSpecs, rc.dst.String())
				if hasTrack {
					if locTrack, exists := localByName[trackRef]; exists && locTrack.present && locTrack.id.IsSet() {
						expPresent = true
						expID = locTrack.id
					}
				}
				if expPresent {
					cand.ExpectKind = transport.PushExpectID
					cand.ExpectedID = expID
				} else {
					cand.ExpectKind = transport.PushExpectAbsent
				}
			}

			leaseMismatch := (remPresent && remRef.UnknownID) || (expPresent != remPresent) || (expPresent && expID != remRef.ID)
			if leaseMismatch {
				cand.Kind = ChangeRefused
				cand.Reason = "stale info"
				cand.Cause = &ChangeRefusedError{
					Remote:      remoteLabel,
					Source:      rc.srcName,
					Destination: rc.dst,
					OldID:       remRef.ID,
					NewID:       rc.srcID,
					Reason:      "stale info",
				}
				plan.Candidates = append(plan.Candidates, cand)
				continue
			}
			cand.LeaseSatisfied = true
		}

		if cand.ExpectKind == transport.PushExpectOmitted && listing.Mode != transport.TransferModeHelper {
			if remPresent && !remRef.UnknownID {
				cand.ExpectKind = transport.PushExpectID
				cand.ExpectedID = remRef.ID
			} else if !remPresent {
				cand.ExpectKind = transport.PushExpectAbsent
			}
		}

		if (rc.del && !remPresent) || (!rc.del && remPresent && !remRef.UnknownID && remRef.ID == rc.srcID) {
			cand.Kind = ChangeUnchanged
			plan.Candidates = append(plan.Candidates, cand)
			continue
		}

		if activeLease != nil && opts.ForceIfIncludes && cand.TrackingDerived && remPresent && !remRef.UnknownID && !rc.del {
			trackName, _ := mapRemoteRefToLocalTracking(opts.Remote.FetchSpecs, rc.dst.String())
			localReflogName := cmp.Or(rc.srcName, refspec.QualifyFetchDestinationString(rc.dst.String()))
			okInc, incErr := checkForceIfIncludes(noFetchCtx, opts, accelObjs, localReflogName, trackName, remRef.ID)
			if incErr != nil {
				return plan, incErr
			}
			if !okInc {
				cand.LeaseSatisfied = false
				cand.Kind = ChangeRefused
				cand.Reason = "remote ref updated since checkout"
				cand.Cause = &ChangeRefusedError{
					Remote:      remoteLabel,
					Source:      rc.srcName,
					Destination: rc.dst,
					OldID:       remRef.ID,
					NewID:       rc.srcID,
					Reason:      "remote ref updated since checkout",
				}
				plan.Candidates = append(plan.Candidates, cand)
				continue
			}
		}
		if rc.del {
			cand.Kind = ChangePruned
			plan.Candidates = append(plan.Candidates, cand)
			plan.Commands = append(plan.Commands, transport.ClientPushCommand{
				Ref:        rc.dst,
				ExpectKind: cand.ExpectKind,
				ExpectedID: cand.ExpectedID,
				Delete:     true,
			})
			continue
		}
		if !remPresent {
			cand.Kind = ChangeNew
			plan.Candidates = append(plan.Candidates, cand)
			plan.Commands = append(plan.Commands, transport.ClientPushCommand{
				Ref:        rc.dst,
				ExpectKind: cand.ExpectKind,
				ExpectedID: cand.ExpectedID,
				NewID:      rc.srcID,
			})
			continue
		}

		// Local replacement rejection order!
		canBypass := cand.Force || effMirror || cand.LeaseSatisfied
		if opts.MappingPolicy == MappingPolicyDirect || remRef.UnknownID {
			if canBypass {
				cand.Kind = ChangeForced
			} else {
				cand.Kind = ChangeFastForward
			}
			plan.Candidates = append(plan.Candidates, cand)
			plan.Commands = append(plan.Commands, transport.ClientPushCommand{
				Ref:        rc.dst,
				ExpectKind: cand.ExpectKind,
				ExpectedID: cand.ExpectedID,
				NewID:      rc.srcID,
			})
			continue
		}

		if strings.HasPrefix(rc.dst.String(), "refs/tags/") {
			if !canBypass {
				cand.Kind = ChangeRefused
				cand.Reason = "already exists"
				cand.Cause = &ChangeRefusedError{Remote: remoteLabel, Source: rc.srcName, Destination: rc.dst, OldID: remRef.ID, NewID: rc.srcID, Reason: "already exists"}
				plan.Candidates = append(plan.Candidates, cand)
				continue
			}
			cand.Kind = ChangeForced
			plan.Candidates = append(plan.Candidates, cand)
			plan.Commands = append(plan.Commands, transport.ClientPushCommand{Ref: rc.dst, ExpectKind: cand.ExpectKind, ExpectedID: cand.ExpectedID, NewID: rc.srcID})
			continue
		}

		if accelObjs == nil {
			if !canBypass {
				cand.Kind = ChangeRefused
				cand.Reason = "fetch first"
				cand.Cause = &ChangeRefusedError{Remote: remoteLabel, Source: rc.srcName, Destination: rc.dst, OldID: remRef.ID, NewID: rc.srcID, Reason: "fetch first"}
				plan.Candidates = append(plan.Candidates, cand)
				continue
			}
			cand.Kind = ChangeForced
			plan.Candidates = append(plan.Candidates, cand)
			plan.Commands = append(plan.Commands, transport.ClientPushCommand{Ref: rc.dst, ExpectKind: cand.ExpectKind, ExpectedID: cand.ExpectedID, NewID: rc.srcID})
			continue
		}

		oldObj, oErr := accelObjs.Object(noFetchCtx, remRef.ID)
		if oErr != nil {
			if !canBypass {
				cand.Kind = ChangeRefused
				cand.Reason = "fetch first"
				cand.Cause = &ChangeRefusedError{Remote: remoteLabel, Source: rc.srcName, Destination: rc.dst, OldID: remRef.ID, NewID: rc.srcID, Reason: "fetch first"}
				plan.Candidates = append(plan.Candidates, cand)
				continue
			}
			cand.Kind = ChangeForced
			plan.Candidates = append(plan.Candidates, cand)
			plan.Commands = append(plan.Commands, transport.ClientPushCommand{Ref: rc.dst, ExpectKind: cand.ExpectKind, ExpectedID: cand.ExpectedID, NewID: rc.srcID})
			continue
		}
		newObj, nErr := accelObjs.Object(noFetchCtx, rc.srcID)
		if nErr != nil {
			return plan, nErr
		}

		oldCm, cErr1 := peelObjectToCommit(noFetchCtx, oldObj, accelObjs)
		newCm, cErr2 := peelObjectToCommit(noFetchCtx, newObj, accelObjs)
		if cErr1 != nil || cErr2 != nil || oldCm == nil || newCm == nil {
			if !canBypass {
				cand.Kind = ChangeRefused
				cand.Reason = "non-fast-forward"
				cand.Cause = &ChangeRefusedError{Remote: remoteLabel, Source: rc.srcName, Destination: rc.dst, OldID: remRef.ID, NewID: rc.srcID, Reason: "non-fast-forward"}
				plan.Candidates = append(plan.Candidates, cand)
				continue
			}
			cand.Kind = ChangeForced
			plan.Candidates = append(plan.Candidates, cand)
			plan.Commands = append(plan.Commands, transport.ClientPushCommand{Ref: rc.dst, ExpectKind: cand.ExpectKind, ExpectedID: cand.ExpectedID, NewID: rc.srcID})
			continue
		}

		ancRes, aErr := revision.IsAncestor(noFetchCtx, oldCm, newCm)
		if aErr != nil {
			return plan, aErr
		}
		if ancRes.IsAncestor {
			cand.Kind = ChangeFastForward
			plan.Candidates = append(plan.Candidates, cand)
			plan.Commands = append(plan.Commands, transport.ClientPushCommand{Ref: rc.dst, ExpectKind: cand.ExpectKind, ExpectedID: cand.ExpectedID, NewID: rc.srcID})
			continue
		}
		if !canBypass {
			cand.Kind = ChangeRefused
			cand.Reason = "non-fast-forward"
			cand.Cause = &ChangeRefusedError{Remote: remoteLabel, Source: rc.srcName, Destination: rc.dst, OldID: remRef.ID, NewID: rc.srcID, Reason: "non-fast-forward"}
			plan.Candidates = append(plan.Candidates, cand)
			continue
		}
		cand.Kind = ChangeForced
		plan.Candidates = append(plan.Candidates, cand)
		plan.Commands = append(plan.Commands, transport.ClientPushCommand{Ref: rc.dst, ExpectKind: cand.ExpectKind, ExpectedID: cand.ExpectedID, NewID: rc.srcID})
	}

	return plan, nil
}

func resolvePushSpecExpressions(
	ctx context.Context,
	format object.Format,
	accelObjs object.Reader,
	specs []refspec.Spec,
	localByName map[string]localRefEntry,
	resolver ExpressionResolver,
) (map[string]object.ID, error) {
	var out map[string]object.ID
	for _, s := range specs {
		if s.Negative() {
			continue
		}
		switch s.SourceKind() {
		case refspec.SourceExpression:
			if resolver == nil {
				return nil, newInvalidPlanError(refspec.ModePush, s.Provenance(), s.Source(), s.Destination(), "ExpressionResolver is required for push expression source", nil)
			}
			id, err := resolver.ResolveExpression(ctx, s.Source())
			if err != nil {
				return nil, err
			}
			if out == nil {
				out = make(map[string]object.ID)
			}
			out[s.Source()] = id

		case refspec.SourceName:
			if s.DestinationKind() == refspec.DestName {
				matchedLocal := false
				for _, cand := range refspec.DWIMCandidates(s.Source()) {
					if ent, ok := localByName[cand]; ok && ent.present {
						matchedLocal = true
						break
					}
				}
				if !matchedLocal {
					if resolver != nil {
						if id, err := resolver.ResolveExpression(ctx, s.Source()); err == nil && id.IsSet() && !id.IsNull() {
							if out == nil {
								out = make(map[string]object.ID)
							}
							out[s.Source()] = id
							continue
						}
					}
					if format.Valid() && accelObjs != nil && len(s.Source()) == format.HexSize() {
						if id, err := object.ParseID(format, s.Source()); err == nil && !id.IsNull() {
							if _, oErr := accelObjs.Object(ctx, id); oErr == nil {
								if out == nil {
									out = make(map[string]object.ID)
								}
								out[s.Source()] = id
							} else if !errors.Is(oErr, object.ErrNotFound) && !errors.Is(oErr, promisor.ErrPromised) {
								return nil, oErr
							}
						}
					}
				}
			}
		}
	}
	return out, nil
}

func resolvePushDefaultSpecs(
	opts PushOptions,
	format object.Format,
	localByName map[string]localRefEntry,
	remoteLabel string,
) ([]refspec.Spec, []ProposedUpstreamTracking, error) {
	curBranch, hasCur := resolveCurrentBranch(opts.CurrentBranch, opts.HeadRef, localByName)

	makeSameSpec := func(src, dst string) ([]refspec.Spec, error) {
		sp, err := refspec.Construct(refspec.DirectSpec{
			Mode:            refspec.ModePush,
			Force:           opts.Force,
			SourceKind:      refspec.SourceName,
			Source:          src,
			DestinationKind: refspec.DestName,
			Destination:     dst,
		}, format)
		if err != nil {
			return nil, err
		}
		return []refspec.Spec{sp}, nil
	}

	switch opts.PushDefault {
	case settings.PushDefaultNothing:
		return nil, nil, newInvalidPlanError(refspec.ModePush, "", "", "", "push.default is 'nothing' and no explicit refspec was supplied", nil)

	case settings.PushDefaultMatching:
		sp, err := refspec.Construct(refspec.DirectSpec{
			Mode:            refspec.ModePush,
			Force:           opts.Force,
			SourceKind:      refspec.SourceMatching,
			DestinationKind: refspec.DestEmpty,
		}, format)
		if err != nil {
			return nil, nil, err
		}
		return []refspec.Spec{sp}, nil, nil

	case settings.PushDefaultCurrent:
		if !hasCur || !strings.HasPrefix(curBranch.String(), "refs/heads/") {
			return nil, nil, newInvalidPlanError(refspec.ModePush, "", "", "", "detached HEAD cannot satisfy push.default=current", nil)
		}
		cur := curBranch.String()
		var proposed []ProposedUpstreamTracking
		if opts.AutoSetupRemote && opts.Remote.Name != "" {
			short := strings.TrimPrefix(cur, "refs/heads/")
			hasUp := false
			if opts.Tracking != nil {
				if bt, ok := opts.Tracking.LookupBranchTracking(short); ok && !bt.Upstream.IsZero() {
					hasUp = true
				}
			}
			if !hasUp {
				proposed = append(proposed, ProposedUpstreamTracking{
					Branch: curBranch,
					Remote: opts.Remote.Name,
					Merge:  curBranch,
				})
			}
		}
		specs, err := makeSameSpec(cur, cur)
		return specs, proposed, err

	case settings.PushDefaultUpstream, settings.PushDefaultSimple:
		if !hasCur || !strings.HasPrefix(curBranch.String(), "refs/heads/") {
			return nil, nil, newInvalidPlanError(refspec.ModePush, "", "", "", fmt.Sprintf("detached HEAD cannot satisfy push.default=%s", opts.PushDefault), nil)
		}
		cur := curBranch.String()
		short := strings.TrimPrefix(cur, "refs/heads/")
		diffPushRemote := opts.FetchRemoteName != "" && opts.Remote.Name != "" && opts.FetchRemoteName != opts.Remote.Name
		if opts.PushDefault == settings.PushDefaultSimple && diffPushRemote {
			specs, err := makeSameSpec(cur, cur)
			return specs, nil, err
		}
		if opts.PushDefault == settings.PushDefaultUpstream && diffPushRemote {
			return nil, nil, newInvalidPlanError(refspec.ModePush, "", cur, "", "push.default=upstream cannot push to a remote other than the branch's fetch remote", nil)
		}
		var upstream reference.Name
		if opts.Tracking != nil {
			if bt, ok := opts.Tracking.LookupBranchTracking(short); ok {
				upstream = bt.Upstream
			}
		}
		if upstream.IsZero() {
			if opts.AutoSetupRemote && opts.Remote.Name != "" {
				proposed := []ProposedUpstreamTracking{{
					Branch: curBranch,
					Remote: opts.Remote.Name,
					Merge:  curBranch,
				}}
				specs, err := makeSameSpec(cur, cur)
				return specs, proposed, err
			}
			return nil, nil, newInvalidPlanError(refspec.ModePush, "", cur, "", fmt.Sprintf("branch %s has no upstream branch configured", short), nil)
		}

		// Map `upstream` in reverse through `opts.Remote.FetchSpecs`; if `upstream` is
		// a remote-tracking reference (`refs/remotes/...`) that does NOT belong to
		// `opts.Remote.FetchSpecs`, fail with `ErrInvalidRemotePlan`!
		remoteMerge := upstream.String()
		if mappedSrc, ok := mapLocalTrackingToRemoteRef(opts.Remote.FetchSpecs, upstream.String()); ok {
			remoteMerge = mappedSrc
		} else if strings.HasPrefix(upstream.String(), "refs/remotes/") {
			return nil, nil, newInvalidPlanError(refspec.ModePush, "", cur, upstream.String(), fmt.Sprintf("upstream %s does not belong to remote %s", upstream, remoteLabel), nil)
		}

		if opts.PushDefault == settings.PushDefaultSimple && remoteMerge != cur {
			return nil, nil, newInvalidPlanError(refspec.ModePush, "", cur, remoteMerge, fmt.Sprintf("upstream %s does not match current branch %s under push.default=simple", remoteMerge, cur), nil)
		}
		specs, err := makeSameSpec(cur, remoteMerge)
		return specs, nil, err
	}

	return nil, nil, newInvalidPlanError(refspec.ModePush, "", "", "", "unsupported PushDefaultMode", nil)
}

func mapPushDestToLocalSource(s refspec.Spec, remoteDst string) (string, bool) {
	if s.SourceKind() == refspec.SourceMatching {
		if strings.HasPrefix(remoteDst, "refs/heads/") {
			return remoteDst, true
		}
		return "", false
	}
	if s.SourceKind() == refspec.SourcePattern {
		srcPat, _ := s.SourcePattern()
		if s.DestinationKind() == refspec.DestPattern {
			dstPat, _ := s.DestinationPattern()
			capStr, ok := dstPat.Match(remoteDst)
			if !ok {
				return "", false
			}
			return srcPat.Expand(capStr), true
		}
		if _, ok := srcPat.Match(remoteDst); ok {
			return remoteDst, true
		}
	}
	return "", false
}

func checkForceIfIncludes(
	noFetchCtx context.Context,
	opts PushOptions,
	accelObjs object.Reader,
	localBranchStr string,
	trackingRefStr string,
	remoteTipID object.ID,
) (bool, error) {
	rlReader := opts.Reflogs
	if rlReader == nil && opts.LocalReferences != nil {
		if r, ok := reference.UnwrapAs[reflog.Reader](opts.LocalReferences); ok {
			rlReader = r
		}
	}
	if rlReader == nil {
		return false, nil
	}
	localBranch, err := reference.NewName(localBranchStr)
	if err != nil {
		return false, nil
	}
	branchEntries, err := rlReader.History(noFetchCtx, localBranch)
	if err != nil || len(branchEntries) == 0 {
		return false, err
	}

	var hasTrackingCutoff bool
	var latestTrackingTS int64
	if trackingRefStr != "" {
		if trName, tErr := reference.NewName(trackingRefStr); tErr == nil {
			if trEntries, hErr := rlReader.History(noFetchCtx, trName); hErr == nil && len(trEntries) > 0 {
				hasTrackingCutoff = true
				latestTrackingTS = trEntries[0].Committer.When.Seconds
			}
		}
	}

	var remoteTipCm object.Commit
	if accelObjs != nil {
		if o, oErr := accelObjs.Object(noFetchCtx, remoteTipID); oErr == nil {
			remoteTipCm, _ = peelObjectToCommit(noFetchCtx, o, accelObjs)
		}
	}

	for _, e := range branchEntries {
		if e.NewID == remoteTipID {
			return true, nil
		}
		if remoteTipCm != nil && accelObjs != nil && e.NewID.IsSet() && !e.NewID.IsNull() {
			if eo, oErr := accelObjs.Object(noFetchCtx, e.NewID); oErr == nil {
				if eCm, cErr := peelObjectToCommit(noFetchCtx, eo, accelObjs); cErr == nil && eCm != nil {
					if anc, aErr := revision.IsAncestor(noFetchCtx, remoteTipCm, eCm); aErr == nil && anc.IsAncestor {
						return true, nil
					}
				}
			}
		}
		if hasTrackingCutoff && e.Committer.When.Seconds < latestTrackingTS {
			break
		}
	}
	return false, nil
}

// ExecutePushAll plans and executes independent pushes across every effective
// push destination URL of `opts.Remote` (`EffectivePushURLs`), returning a
// separate [PushResult] per destination with no implied cross-remote
// transaction.
func ExecutePushAll(ctx context.Context, opts PushOptions) ([]PushResult, error) {
	if ctx == nil {
		panic("remote: nil context.Context in ExecutePushAll is misuse")
	}
	if opts.Peer != nil || opts.RemoteURL != "" {
		effURL := opts.RemoteURL
		if effURL == "" && len(EffectivePushURLs(opts.Remote)) > 0 {
			effURL = EffectivePushURLs(opts.Remote)[0]
		}
		if err := validatePushPreflight(opts, effURL); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r, err := ExecutePush(ctx, opts)
		return []PushResult{r}, err
	}
	urls := EffectivePushURLs(opts.Remote)
	if len(urls) == 0 {
		if err := validatePushPreflight(opts, ""); err != nil {
			return nil, err
		}
		return nil, newInvalidPlanError(refspec.ModePush, "", "", "", "either Peer or push URL is required", nil)
	}
	// Validate local options across EVERY effective destination URL BEFORE
	// contacting any destination!
	for i, u := range urls {
		if u == "" {
			return nil, newInvalidPlanError(refspec.ModePush, "", "", "", fmt.Sprintf("EffectivePushURLs[%d] must not be empty", i), nil)
		}
		if err := validatePushPreflight(opts, u); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var results []PushResult
	var firstErr error
	for _, u := range urls {
		if ctxErr := ctx.Err(); ctxErr != nil {
			firstErr = cmp.Or(firstErr, ctxErr)
			break
		}
		perOpts := opts
		perOpts.RemoteURL = u
		r, err := ExecutePush(ctx, perOpts)
		results = append(results, r)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return results, firstErr
}

// ExecutePush plans a remote push, sends eligible compare-and-swap commands
// (unless `DryRun` is true or `Atomic` stops on a local refusal), and updates
// local remote-tracking references for confirmed remote outcomes.
func ExecutePush(ctx context.Context, opts PushOptions) (PushResult, error) {
	if ctx == nil {
		panic("remote: nil context.Context in ExecutePush is misuse")
	}
	effURLs := EffectivePushURLs(opts.Remote)
	effURL := opts.RemoteURL
	if effURL == "" && len(effURLs) > 0 {
		effURL = effURLs[0]
	}

	// Validate local options and cancellation BEFORE dialing!
	if err := validatePushPreflight(opts, effURL); err != nil {
		return PushResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return PushResult{}, err
	}

	peer := opts.Peer
	ownedPeer := false
	if peer == nil && effURL != "" {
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
			return PushResult{}, dErr
		}
		ownedPeer = true
		defer func() {
			if ownedPeer {
				_ = peer.Close()
			}
		}()
		opts.Peer = peer
	}

	plan, err := PlanPush(ctx, opts)
	if err != nil {
		return PushResult{Plan: plan}, err
	}
	return ApplyPushPlan(ctx, plan, opts)
}

// ApplyPushPlan executes a previously computed [PushPlan], sending eligible
// compare-and-swap commands over `opts.Peer` (or dialing `opts.RemoteURL` when
// `opts.Peer` is nil and `plan.Commands` is non-empty) and updating local
// remote-tracking references for confirmed remote outcomes.
func ApplyPushPlan(ctx context.Context, plan PushPlan, opts PushOptions) (PushResult, error) {
	if ctx == nil {
		panic("remote: nil context.Context in ApplyPushPlan is misuse")
	}
	effURLs := EffectivePushURLs(opts.Remote)
	effURL := cmp.Or(opts.RemoteURL, plan.RemoteURL)
	if effURL == "" && len(effURLs) > 0 {
		effURL = effURLs[0]
	}
	redactedURL := urlpolicy.RedactURL(effURL)
	remoteLabel := cmp.Or(plan.Remote, opts.Remote.Name, redactedURL)

	res := PushResult{
		Plan:     plan,
		Outcomes: make([]CandidateOutcome, len(plan.Candidates)),
	}

	var localRefusals []RefusalRecord
	for i, c := range plan.Candidates {
		if c.Kind == ChangeRefused {
			res.Outcomes[i] = CandidateOutcome{
				Source:      c.SourceName,
				Destination: c.Destination,
				Kind:        c.Kind,
				State:       CandidateFailed,
				Reason:      c.Reason,
				Cause:       c.Cause,
			}
			localRefusals = append(localRefusals, RefusalRecord{
				Source:      c.SourceName,
				Destination: c.Destination,
				OldID:       c.OldID,
				NewID:       c.SourceID,
				Reason:      c.Reason,
				Cause:       c.Cause,
			})
		} else if c.Kind == ChangeUnchanged {
			res.Outcomes[i] = CandidateOutcome{
				Source:      c.SourceName,
				Destination: c.Destination,
				Kind:        c.Kind,
				State:       CandidateApplied,
			}
		}
	}

	if plan.Atomic && len(localRefusals) > 0 {
		for i, c := range plan.Candidates {
			if c.Kind != ChangeRefused {
				res.Outcomes[i] = CandidateOutcome{
					Source:      c.SourceName,
					Destination: c.Destination,
					Kind:        c.Kind,
					State:       CandidateNotApplied,
					Reason:      "aborted by atomic local push refusal",
				}
			}
		}
		return res, &ApplicationRefusedError{
			Phase:    "push",
			Remote:   remoteLabel,
			Atomic:   true,
			Refusals: localRefusals,
			Reason:   "atomic push refused due to local candidate refusal",
		}
	}

	if plan.DryRun && plan.Listing.Mode != transport.TransferModeHelper {
		if len(localRefusals) > 0 {
			return res, &ApplicationRefusedError{
				Phase:    "dry-run",
				Remote:   remoteLabel,
				Atomic:   plan.Atomic,
				Refusals: localRefusals,
				Reason:   "push plan contains refused candidates",
			}
		}
		return res, nil
	}
	if plan.DryRun && len(localRefusals) > 0 && len(plan.Commands) == 0 {
		return res, &ApplicationRefusedError{
			Phase:    "dry-run",
			Remote:   remoteLabel,
			Atomic:   plan.Atomic,
			Refusals: localRefusals,
			Reason:   "push plan contains refused candidates",
		}
	}

	if err := ctx.Err(); err != nil {
		return res, err
	}

	noFetchCtx := promisor.WithoutFetch(ctx)
	localTrackSnap, localOrdered, _, _ := snapshotLocalRefs(noFetchCtx, opts.LocalReferences, opts.HeadRef)

	var pushErr error
	if len(plan.Commands) > 0 {
		peer := opts.Peer
		if peer == nil {
			if effURL == "" {
				return res, newInvalidPlanError(refspec.ModePush, "", "", "", "ApplyPushPlan requires either Peer or RemoteURL when Commands are non-empty", nil)
			}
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
				return res, dErr
			}
			defer func() {
				_ = peer.Close()
			}()
		}

		tr := opts.Transfer
		dav := tr.WebDAV
		hasExplicitSel := opts.AllBranches || opts.AllTags || len(opts.DeleteRefs) > 0 || len(opts.ExplicitSpecs) > 0
		effForceAll := opts.Force || opts.Mirror || (opts.Remote.Mirror && !hasExplicitSel)
		var forcedRefs []reference.Name
		for _, c := range plan.Candidates {
			if !c.Delete && c.Kind != ChangeRefused && c.Kind != ChangeUnchanged && (c.Kind == ChangeForced || c.Force || c.LeaseSatisfied) {
				forcedRefs = append(forcedRefs, c.Destination)
			}
		}
		if opts.AllBranches {
			dav.CheckAllObjects = true
		}
		if len(opts.Leases) > 0 {
			dav.ForceWithLease = true
		}
		pOpts := transport.PushOptions{
			Format:                  plan.Format,
			Objects:                 opts.Objects,
			Shallow:                 opts.Shallow,
			GraphAccelerator:        opts.GraphAccelerator,
			ReachabilityAccelerator: opts.ReachabilityAccelerator,
			Commands:                slices.Clone(plan.Commands),
			Atomic:                  plan.Atomic,
			DryRun:                  plan.DryRun,
			PushOptions:             slices.Clone(tr.PushOptions),
			Quiet:                   tr.Quiet,
			ThinPack:                tr.ThinPack,
			OFSDelta:                tr.OFSDelta,
			DisableBitmaps:          tr.DisableBitmaps,
			WriteOptions:            tr.WriteOptions,
			Negotiate:               tr.Negotiate,
			Negotiator:              tr.Negotiator,
			MaxUnproductiveHaves:    tr.MaxUnproductiveHaves,
			NegotiationTips:         slices.Clone(tr.NegotiationTips),
			UnconditionalTips:       slices.Clone(tr.UnconditionalTips),
			Cert:                    tr.Cert,
			WebDAV:                  dav,
			Helper: transport.HelperPushOptions{
				RequireFastForward: true,
				Force:              effForceAll,
				ForcedRefs:         forcedRefs,
				ForceIfIncludes:    opts.ForceIfIncludes,
			},
			Wire:   tr.Wire,
			Events: opts.Events,
		}
		if pOpts.Negotiate {
			if len(pOpts.NegotiationTips) == 0 {
				if len(opts.Remote.NegotiationRestrict) > 0 {
					tips, tErr := resolveNegotiationPatternTips(opts.Remote.NegotiationRestrict, localOrdered, localTrackSnap, opts.GlobCompiler)
					if tErr != nil {
						return res, tErr
					}
					pOpts.NegotiationTips = tips
				} else {
					for _, cmd := range plan.Commands {
						if !cmd.Delete && cmd.NewID.IsSet() && !cmd.NewID.IsNull() {
							pOpts.NegotiationTips = append(pOpts.NegotiationTips, transport.NamedTip{Name: cmd.Ref, ID: cmd.NewID})
						}
					}
				}
			}
			if len(pOpts.UnconditionalTips) == 0 && len(opts.Remote.NegotiationInclude) > 0 {
				tips, tErr := resolveNegotiationPatternTips(opts.Remote.NegotiationInclude, localOrdered, localTrackSnap, opts.GlobCompiler)
				if tErr != nil {
					return res, tErr
				}
				for _, t := range tips {
					pOpts.UnconditionalTips = append(pOpts.UnconditionalTips, t.ID)
				}
			}
		}

		var tRes transport.PushResult
		tRes, pushErr = peer.Push(ctx, pOpts)
		res.Transfer = tRes

		cmdOutcomeByRef := make(map[reference.Name]transport.PushCommandResult, len(tRes.Commands))
		for _, cr := range tRes.Commands {
			cmdOutcomeByRef[cr.Command.Ref] = cr
		}
		for i, c := range plan.Candidates {
			if c.Kind == ChangeRefused || c.Kind == ChangeUnchanged {
				continue
			}
			cr, ok := cmdOutcomeByRef[c.Destination]
			if !ok {
				res.Outcomes[i] = CandidateOutcome{
					Source:      c.SourceName,
					Destination: c.Destination,
					Kind:        c.Kind,
					State:       CandidateNotApplied,
				}
				continue
			}
			switch cr.State {
			case transport.CommandStateAppliedOrdinary, transport.CommandStateAppliedTakeover:
				res.Outcomes[i] = CandidateOutcome{
					Source:      c.SourceName,
					Destination: c.Destination,
					Kind:        c.Kind,
					State:       CandidateApplied,
				}
			case transport.CommandStateOutcomeUnknown:
				res.Outcomes[i] = CandidateOutcome{
					Source:      c.SourceName,
					Destination: c.Destination,
					Kind:        c.Kind,
					State:       CandidateNotApplied,
					Reason:      "outcome unknown",
				}
			default:
				res.Outcomes[i] = CandidateOutcome{
					Source:      c.SourceName,
					Destination: c.Destination,
					Kind:        c.Kind,
					State:       CandidateFailed,
					Reason:      cr.Reason,
				}
			}
		}
	}

	if !plan.DryRun && opts.Updater != nil && len(opts.Remote.FetchSpecs) > 0 {
		applyPostPushTrackingUpdates(noFetchCtx, opts, plan, localTrackSnap, &res)
	}

	if pushErr != nil {
		return res, pushErr
	}
	if len(localRefusals) > 0 {
		return res, &ApplicationRefusedError{
			Phase:    "push",
			Remote:   remoteLabel,
			Atomic:   plan.Atomic,
			Refusals: localRefusals,
			Reason:   "push completed with local candidate refusals",
		}
	}
	return res, nil
}

func applyPostPushTrackingUpdates(
	noFetchCtx context.Context,
	opts PushOptions,
	plan PushPlan,
	localTrackSnap map[string]localRefEntry,
	res *PushResult,
) {
	type confirmedRemoteUpdate struct {
		remoteDst reference.Name
		newID     object.ID
		deleted   bool
	}
	var confirmed []confirmedRemoteUpdate

	cmdResByRef := make(map[reference.Name]transport.PushCommandResult, len(res.Transfer.Commands))
	for _, cr := range res.Transfer.Commands {
		cmdResByRef[cr.Command.Ref] = cr
	}
	for _, c := range plan.Candidates {
		if c.Kind == ChangeUnchanged && c.OldPresent {
			confirmed = append(confirmed, confirmedRemoteUpdate{
				remoteDst: c.Destination,
				newID:     c.OldID,
			})
			continue
		}
		cr, ok := cmdResByRef[c.Destination]
		if !ok || (cr.State != transport.CommandStateAppliedOrdinary && cr.State != transport.CommandStateAppliedTakeover) {
			continue
		}
		if len(cr.ActualDestinations) > 0 {
			for _, ad := range cr.ActualDestinations {
				targetVal := c.SourceID
				if ad.HasNewOID {
					targetVal = ad.NewOID
				}
				dstRef := c.Destination
				if ad.HasRef {
					dstRef = ad.Ref
				}
				confirmed = append(confirmed, confirmedRemoteUpdate{
					remoteDst: dstRef,
					newID:     targetVal,
					deleted:   c.Delete || targetVal.IsNull(),
				})
			}
		} else {
			confirmed = append(confirmed, confirmedRemoteUpdate{
				remoteDst: c.Destination,
				newID:     c.SourceID,
				deleted:   c.Delete,
			})
		}
	}

	hp, hasHP := reflog.HistoryPolicyOf(opts.Updater)
	for _, cu := range confirmed {
		trackRaw, ok := mapRemoteRefToLocalTracking(opts.Remote.FetchSpecs, cu.remoteDst.String())
		if !ok {
			continue
		}
		trackName, err := reference.NewName(trackRaw)
		if err != nil {
			continue
		}
		obs, obsPresent := localTrackSnap[trackRaw]
		oldExp := reference.ExpectNoRef()
		if obsPresent && obs.present {
			if obs.symbolic {
				continue
			}
			if !cu.deleted && obs.id == cu.newID {
				continue
			}
			oldExp = reference.ExpectID(obs.id)
		} else if cu.deleted {
			continue
		}

		newSt := reference.SetDirect(cu.newID)
		kind := ChangeForced
		msg := cmp.Or(opts.TrackingHistoryMsg, "update by push")
		if cu.deleted {
			newSt = reference.Delete()
			kind = ChangePruned
			msg = opts.TrackingHistoryMsg
		} else if !obsPresent || !obs.present {
			kind = ChangeNew
		}

		var logIn opt.Val[reflog.Input]
		willLog := false
		if hasCommitterIdentity(opts.Committer) {
			should := true
			if hasHP {
				if okLog, lErr := hp.ShouldLog(noFetchCtx, trackName, obsPresent && obs.present); lErr == nil {
					should = okLog
				}
			}
			if should {
				willLog = true
				logIn = opt.Of(reflog.Input{
					Committer: opts.Committer,
					Message:   msg,
				})
			}
		}

		_, uErr := reflog.Update(noFetchCtx, opts.Updater, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name:    trackName,
				Old:     oldExp,
				New:     newSt,
				NoDeref: true,
				Log:     logIn,
			}},
		})
		if uErr != nil {
			if res.TrackingErr == nil {
				res.TrackingErr = uErr
			}
			res.TrackingOutcomes = append(res.TrackingOutcomes, CandidateOutcome{
				Source:      cu.remoteDst.String(),
				Destination: trackName,
				Kind:        kind,
				State:       CandidateFailed,
				Reason:      uErr.Error(),
				Cause:       uErr,
			})
			continue
		}
		res.TrackingOutcomes = append(res.TrackingOutcomes, CandidateOutcome{
			Source:          cu.remoteDst.String(),
			Destination:     trackName,
			Kind:            kind,
			State:           CandidateApplied,
			HistoryRecorded: willLog,
		})
	}
}
