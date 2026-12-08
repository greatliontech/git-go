package remote

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

const bundleRefHistoryMessage = "fetched bundle"

// BundleConfigUpdate carries the typed bundle configuration state proposed by
// [transport.BootstrapBundles].
type BundleConfigUpdate struct {
	CreationToken    uint64
	HasCreationToken bool
	BundleURI        string
}

// Empty reports whether u carries neither a creation token nor a bundle URI.
func (u BundleConfigUpdate) Empty() bool {
	return !u.HasCreationToken && u.BundleURI == ""
}

// BundleConfigEditor applies proposed bundle configuration updates atomically
// during [ExecuteBundleBootstrap], [ExecuteFetch], [ExecuteFetchMultiple], and
// [Prefetch].
type BundleConfigEditor interface {
	ApplyBundleConfigUpdate(ctx context.Context, update BundleConfigUpdate) error
}

// BundleConfigEditorFunc adapts a plain function to [BundleConfigEditor].
type BundleConfigEditorFunc func(ctx context.Context, update BundleConfigUpdate) error

// ApplyBundleConfigUpdate invokes f(ctx, update), failing with
// [*refspec.InvalidRemotePlanError] when f is nil.
func (f BundleConfigEditorFunc) ApplyBundleConfigUpdate(ctx context.Context, update BundleConfigUpdate) error {
	if ctx == nil {
		panic("remote: nil context.Context in BundleConfigEditorFunc.ApplyBundleConfigUpdate is misuse")
	}
	if f == nil {
		return newInvalidPlanError(refspec.ModeFetch, "", "", "", "nil BundleConfigEditorFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, update)
}

func hasBundleConfigEditor(ed BundleConfigEditor) bool {
	if ed == nil {
		return false
	}
	if fn, ok := ed.(BundleConfigEditorFunc); ok && fn == nil {
		return false
	}
	return true
}

// BundleFetchStepState classifies the execution state of an ordered phase in
// bundle-bootstrapped fetch composition (`applied`, `failed`, or
// `unattempted`).
type BundleFetchStepState uint8

const (
	// BundleStepApplied indicates the bundle fetch phase completed and applied changes.
	BundleStepApplied BundleFetchStepState = 1
	// BundleStepFailed indicates the bundle fetch phase failed.
	BundleStepFailed BundleFetchStepState = 2
	// BundleStepUnattempted indicates the bundle fetch phase was not attempted.
	BundleStepUnattempted BundleFetchStepState = 3
)

// Valid reports whether s is a defined [BundleFetchStepState] constant.
func (s BundleFetchStepState) Valid() bool {
	return s >= BundleStepApplied && s <= BundleStepUnattempted
}

// String returns "applied", "failed", or "unattempted".
func (s BundleFetchStepState) String() string {
	switch s {
	case BundleStepApplied:
		return "applied"
	case BundleStepFailed:
		return "failed"
	case BundleStepUnattempted:
		return "unattempted"
	default:
		return fmt.Sprintf("BundleFetchStepState(%d)", s)
	}
}

// BundleFetchStep records the outcome of one ordered phase (`bundle-packs`,
// `bundle-refs`, `bundle-config`, or `remote-fetch`) during bundle-bootstrapped
// fetch composition.
type BundleFetchStep struct {
	Phase  string
	State  BundleFetchStepState
	Reason string
	Cause  error
}

// BundleBootstrapConfig holds pure typed bundle-bootstrap parameters for
// [ExecuteBundleBootstrap], [FetchOptions], [FetchMultipleOptions], and
// [PrefetchOptions] without duplicating repository object or reference
// capabilities, paired with [DefaultBundleBootstrapConfig].
type BundleBootstrapConfig struct {
	URI                 string
	Opener              transport.BundleURIOpener
	SavedCreationToken  opt.Val[uint64]
	KeepPack            bool
	UnpackLimit         int
	URLPolicy           urlpolicy.Policy
	SchemePolicy        transport.SchemePolicy
	MaxNestingDepth     int
	MaxBundles          int
	MaxAggregateBytes   int64
	HeaderBounds        bundle.HeaderBounds
	MaxPackBytes        uint64
	MaxWholeObjectBytes uint64
	MaxDeltaResultBytes uint64
	MaxDeltaChainDepth  uint64
	MaxWorkspaceBytes   uint64
	Bounds              transport.CarrierBounds
	ConfigEditor        BundleConfigEditor
}

// DefaultBundleBootstrapConfig returns standard [BundleBootstrapConfig] matching
// [transport.DefaultBundleBootstrapOptions].
func DefaultBundleBootstrapConfig() BundleBootstrapConfig {
	base := transport.DefaultBundleBootstrapOptions()
	return BundleBootstrapConfig{
		SchemePolicy:        base.SchemePolicy,
		MaxNestingDepth:     base.MaxNestingDepth,
		MaxBundles:          base.MaxBundles,
		MaxAggregateBytes:   base.MaxAggregateBytes,
		HeaderBounds:        base.HeaderBounds,
		MaxPackBytes:        base.MaxPackBytes,
		MaxWholeObjectBytes: base.MaxWholeObjectBytes,
		MaxDeltaResultBytes: base.MaxDeltaResultBytes,
		MaxDeltaChainDepth:  base.MaxDeltaChainDepth,
		MaxWorkspaceBytes:   base.MaxWorkspaceBytes,
		Bounds:              base.Bounds,
	}
}

// BundleBootstrapExecutionOptions configures standalone
// [ExecuteBundleBootstrap] over narrow object, reference, and
// configuration-editing capabilities paired with
// [DefaultBundleBootstrapExecutionOptions].
type BundleBootstrapExecutionOptions struct {
	Format            object.Format
	Bootstrap         BundleBootstrapConfig
	Objects           object.Reader
	Persister         object.Persister
	Publisher         pack.IndexedPackPublisher
	Shallow           shallow.Source
	Promisor          promisor.Persister
	LocalReferences   transport.ReferenceSource
	Updater           reference.Updater
	Validator         reference.Validator
	EnableObjectCheck bool
	ObjectCheck       transport.ArrivedObjectCheckOptions
	Committer         object.Identity
	Events            transport.EventSink
}

// DefaultBundleBootstrapExecutionOptions returns standard
// [BundleBootstrapExecutionOptions].
func DefaultBundleBootstrapExecutionOptions() BundleBootstrapExecutionOptions {
	return BundleBootstrapExecutionOptions{
		Bootstrap: DefaultBundleBootstrapConfig(),
	}
}

// BundleBootstrapCompositionResult records the ordered phase outcomes,
// published bundle receipts, installed `refs/bundles/*` tips, reference batch
// outcomes, and applied configuration edits of [ExecuteBundleBootstrap] and
// fetch composition.
type BundleBootstrapCompositionResult struct {
	Bootstrap        transport.BundleBootstrapResult
	InstalledTips    []transport.NamedTip
	RefOutcomes      []CandidateOutcome
	AppliedConfig    BundleConfigUpdate
	HasAppliedConfig bool
	Steps            []BundleFetchStep
}

// ExecuteBundleBootstrap acquires and publishes bundle packs via
// [transport.BootstrapBundles], writes applied `refs/*` bundle tips into
// `refs/bundles/*` via a repository reference batch with history message
// `"fetched bundle"`, and applies proposed `fetch.bundleCreationToken` /
// `fetch.bundleURI` configuration edits through `ConfigEditor` without rolling
// back earlier completed phases on later failure.
func ExecuteBundleBootstrap(
	ctx context.Context,
	opts BundleBootstrapExecutionOptions,
) (BundleBootstrapCompositionResult, error) {
	if ctx == nil {
		panic("remote: nil context.Context in ExecuteBundleBootstrap is misuse")
	}
	return executeBundleBootstrapPhases(ctx, opts, false)
}

func executeBundleBootstrapPhases(
	ctx context.Context,
	opts BundleBootstrapExecutionOptions,
	includeRemoteStep bool,
) (BundleBootstrapCompositionResult, error) {
	steps := []BundleFetchStep{
		{Phase: "bundle-packs", State: BundleStepUnattempted},
		{Phase: "bundle-refs", State: BundleStepUnattempted},
		{Phase: "bundle-config", State: BundleStepUnattempted},
	}
	if includeRemoteStep {
		steps = append(steps, BundleFetchStep{Phase: "remote-fetch", State: BundleStepUnattempted})
	}
	res := BundleBootstrapCompositionResult{
		Steps: steps,
	}

	bOpts := transport.BundleBootstrapOptions{
		URI:                 opts.Bootstrap.URI,
		Opener:              opts.Bootstrap.Opener,
		Format:              opts.Format,
		Objects:             opts.Objects,
		Persister:           opts.Persister,
		Publisher:           opts.Publisher,
		Shallow:             opts.Shallow,
		Promisor:            opts.Promisor,
		EnableObjectCheck:   opts.EnableObjectCheck,
		ObjectCheck:         opts.ObjectCheck,
		SavedCreationToken:  opts.Bootstrap.SavedCreationToken,
		KeepPack:            opts.Bootstrap.KeepPack,
		UnpackLimit:         opts.Bootstrap.UnpackLimit,
		URLPolicy:           opts.Bootstrap.URLPolicy,
		SchemePolicy:        opts.Bootstrap.SchemePolicy,
		MaxNestingDepth:     opts.Bootstrap.MaxNestingDepth,
		MaxBundles:          opts.Bootstrap.MaxBundles,
		MaxAggregateBytes:   opts.Bootstrap.MaxAggregateBytes,
		HeaderBounds:        opts.Bootstrap.HeaderBounds,
		MaxPackBytes:        opts.Bootstrap.MaxPackBytes,
		MaxWholeObjectBytes: opts.Bootstrap.MaxWholeObjectBytes,
		MaxDeltaResultBytes: opts.Bootstrap.MaxDeltaResultBytes,
		MaxDeltaChainDepth:  opts.Bootstrap.MaxDeltaChainDepth,
		MaxWorkspaceBytes:   opts.Bootstrap.MaxWorkspaceBytes,
		Bounds:              opts.Bootstrap.Bounds,
		Events:              opts.Events,
	}

	// Phase 1: Bundle pack acquisition & atomic publication (`bundle-packs`).
	bootRes, bErr := transport.BootstrapBundles(ctx, bOpts)
	res.Bootstrap = bootRes
	if bErr != nil {
		res.Steps[0] = BundleFetchStep{
			Phase:  "bundle-packs",
			State:  BundleStepFailed,
			Reason: urlpolicy.RedactInlineURLs(bErr.Error()),
			Cause:  bErr,
		}
		return res, bErr
	}
	res.Steps[0] = BundleFetchStep{
		Phase: "bundle-packs",
		State: BundleStepApplied,
	}

	// Phase 2: Repository batch into `refs/bundles/*` with message "fetched bundle" (`bundle-refs`).
	type mappedBundleTip struct {
		srcName string
		dstName reference.Name
		id      object.ID
	}
	var mapped []mappedBundleTip
	indexByDest := make(map[reference.Name]int)
	noFetchCtx := promisor.WithoutFetch(ctx)

	for _, h := range bootRes.AppliedHeads {
		rawSrc := h.Name.String()
		suffix, ok := strings.CutPrefix(rawSrc, "refs/")
		if !ok || suffix == "" || !h.ID.IsSet() || h.ID.IsNull() {
			continue
		}
		dstRaw := "refs/bundles/" + suffix
		dstName, vErr := refspec.ValidateMappedRefName(noFetchCtx, dstRaw, opts.Validator)
		if vErr != nil {
			res.Steps[1] = BundleFetchStep{
				Phase:  "bundle-refs",
				State:  BundleStepFailed,
				Reason: urlpolicy.RedactInlineURLs(vErr.Error()),
				Cause:  vErr,
			}
			return res, vErr
		}
		if prevIdx, exists := indexByDest[dstName]; exists {
			mapped[prevIdx].srcName = rawSrc
			mapped[prevIdx].id = h.ID
			continue
		}
		indexByDest[dstName] = len(mapped)
		mapped = append(mapped, mappedBundleTip{
			srcName: rawSrc,
			dstName: dstName,
			id:      h.ID,
		})
	}

	if len(mapped) > 0 {
		if opts.Updater == nil {
			uErr := &object.CapabilityUnavailableError{
				Capability: "reference.Updater",
				Subject:    "ExecuteBundleBootstrap",
			}
			res.Steps[1] = BundleFetchStep{
				Phase:  "bundle-refs",
				State:  BundleStepFailed,
				Reason: uErr.Error(),
				Cause:  uErr,
			}
			return res, uErr
		}
		if err := ctx.Err(); err != nil {
			res.Steps[1] = BundleFetchStep{
				Phase:  "bundle-refs",
				State:  BundleStepFailed,
				Reason: err.Error(),
				Cause:  err,
			}
			return res, err
		}

		var refReader reference.Reader
		if opts.LocalReferences != nil {
			if rr, ok := reference.UnwrapAs[reference.Reader](opts.LocalReferences); ok {
				refReader = rr
			}
		}
		if refReader == nil {
			if rr, ok := reference.UnwrapAs[reference.Reader](opts.Updater); ok {
				refReader = rr
			}
		}
		if refReader != nil {
			if st, ok := reference.UnwrapAs[reference.Store](refReader); ok {
				if rawR := reference.RawView(st); rawR != nil {
					refReader = rawR
				}
			}
		}

		localSnap, _, _, sErr := snapshotLocalRefs(noFetchCtx, opts.LocalReferences)
		if sErr != nil {
			res.Steps[1] = BundleFetchStep{
				Phase:  "bundle-refs",
				State:  BundleStepFailed,
				Reason: sErr.Error(),
				Cause:  sErr,
			}
			return res, sErr
		}

		hp, hasHP := reflog.HistoryPolicyOf(opts.Updater)
		batchUpds := make([]reflog.BatchUpdate, 0, len(mapped))
		kinds := make([]ChangeKind, 0, len(mapped))
		willLog := make([]bool, 0, len(mapped))
		for _, m := range mapped {
			oldExp := reference.ExpectNoRef()
			oldPresent := false
			kind := ChangeNew
			if refReader != nil {
				curVal, lErr := refReader.Lookup(noFetchCtx, m.dstName)
				if lErr == nil && !curVal.IsZero() {
					oldPresent = true
					if curVal.IsSymbolic() {
						oldExp = reference.ExpectTarget(curVal.Target())
						kind = ChangeForced
					} else {
						oldExp = reference.ExpectID(curVal.TargetID())
						if curVal.TargetID() == m.id {
							kind = ChangeUnchanged
						} else {
							kind = ChangeForced
						}
					}
				} else if lErr != nil && !errors.Is(lErr, reference.ErrNotExist) {
					res.Steps[1] = BundleFetchStep{
						Phase:  "bundle-refs",
						State:  BundleStepFailed,
						Reason: lErr.Error(),
						Cause:  lErr,
					}
					return res, lErr
				}
			} else if loc, ok := localSnap[m.dstName.String()]; ok && loc.present {
				oldPresent = true
				if loc.symbolic {
					oldExp = reference.ExpectTarget(loc.symTarget)
					kind = ChangeForced
				} else if loc.id.IsSet() {
					oldExp = reference.ExpectID(loc.id)
					if loc.id == m.id {
						kind = ChangeUnchanged
					} else {
						kind = ChangeForced
					}
				}
			}

			var logIn opt.Val[reflog.Input]
			logged := false
			if hasCommitterIdentity(opts.Committer) {
				should := true
				if hasHP {
					if okLog, lErr := hp.ShouldLog(noFetchCtx, m.dstName, oldPresent); lErr == nil {
						should = okLog
					}
				}
				if should {
					logged = true
					logIn = opt.Of(reflog.Input{
						Committer: opts.Committer,
						Message:   bundleRefHistoryMessage,
					})
				}
			}

			batchUpds = append(batchUpds, reflog.BatchUpdate{
				Name:    m.dstName,
				Old:     oldExp,
				New:     reference.SetDirect(m.id),
				NoDeref: true,
				Log:     logIn,
			})
			kinds = append(kinds, kind)
			willLog = append(willLog, logged)
		}

		_, uErr := reflog.Update(noFetchCtx, opts.Updater, reflog.Batch{
			Updates: batchUpds,
		})
		res.RefOutcomes = make([]CandidateOutcome, len(mapped))
		if uErr != nil {
			st := CandidateFailed
			if errors.Is(uErr, reference.ErrOutcomeUnknown) {
				st = CandidateNotApplied
			}
			for i, m := range mapped {
				res.RefOutcomes[i] = CandidateOutcome{
					Source:      m.srcName,
					Destination: m.dstName,
					Kind:        kinds[i],
					State:       st,
					Reason:      uErr.Error(),
					Cause:       uErr,
				}
			}
			res.Steps[1] = BundleFetchStep{
				Phase:  "bundle-refs",
				State:  BundleStepFailed,
				Reason: uErr.Error(),
				Cause:  uErr,
			}
			return res, uErr
		}
		for i, m := range mapped {
			res.RefOutcomes[i] = CandidateOutcome{
				Source:          m.srcName,
				Destination:     m.dstName,
				Kind:            kinds[i],
				State:           CandidateApplied,
				HistoryRecorded: willLog[i],
			}
			res.InstalledTips = append(res.InstalledTips, transport.NamedTip{
				Name: m.dstName,
				ID:   m.id,
			})
		}
	}
	res.Steps[1] = BundleFetchStep{
		Phase: "bundle-refs",
		State: BundleStepApplied,
	}

	// Phase 3: Atomic configuration edits (`bundle-config`).
	cfgUpdate := BundleConfigUpdate{
		CreationToken:    bootRes.ProposedCreationToken,
		HasCreationToken: bootRes.HasProposedCreationToken,
		BundleURI:        bootRes.ProposedBundleURI,
	}
	if !cfgUpdate.Empty() {
		if !hasBundleConfigEditor(opts.Bootstrap.ConfigEditor) {
			cErr := &object.CapabilityUnavailableError{
				Capability: "remote.BundleConfigEditor",
				Subject:    "ExecuteBundleBootstrap",
			}
			res.Steps[2] = BundleFetchStep{
				Phase:  "bundle-config",
				State:  BundleStepFailed,
				Reason: cErr.Error(),
				Cause:  cErr,
			}
			return res, cErr
		}
		if cErr := opts.Bootstrap.ConfigEditor.ApplyBundleConfigUpdate(ctx, cfgUpdate); cErr != nil {
			res.Steps[2] = BundleFetchStep{
				Phase:  "bundle-config",
				State:  BundleStepFailed,
				Reason: urlpolicy.RedactInlineURLs(cErr.Error()),
				Cause:  cErr,
			}
			return res, cErr
		}
		res.AppliedConfig = cfgUpdate
		res.HasAppliedConfig = true
		res.Steps[2] = BundleFetchStep{
			Phase: "bundle-config",
			State: BundleStepApplied,
		}
	} else {
		res.Steps[2] = BundleFetchStep{
			Phase: "bundle-config",
			State: BundleStepApplied,
		}
	}

	return res, nil
}

// FetchMultipleOptions configures multi-remote fetch composition
// ([ExecuteFetchMultiple]), executing any configured [BundleBootstrapConfig] at
// most once across the entire multi-remote operation before visiting each
// remote in supplied order.
type FetchMultipleOptions struct {
	MappingPolicy       MappingPolicy
	Format              object.Format
	Remotes             []Remote
	Peers               map[string]transport.Peer
	Dial                transport.DialOptions
	Transfer            FetchTransferOptions
	BundleBootstrap     opt.Val[BundleBootstrapConfig]
	HonorSkipFetchAll   bool
	Objects             object.Reader
	Persister           object.Persister
	Publisher           pack.IndexedPackPublisher
	LocalReferences     transport.ReferenceSource
	Updater             reference.Updater
	Validator           reference.Validator
	Shallow             shallow.Store
	Promisor            promisor.Persister
	Registry            repository.WorktreeRegistry
	GraphAccelerator    revision.GraphAccelerator
	BlobResolver        revision.BlobExpressionResolver
	SparsePatternParser pattern.PathPatternParser
	GlobCompiler        pattern.GlobCompiler
	Tracking            revision.TrackingSource
	HeadRef             reference.Name
	CurrentBranch       opt.Val[reference.Name]
	TagMode             TagOverrideMode
	Force               bool
	Prune               bool
	PruneTags           bool
	Atomic              bool
	DryRun              bool
	UpdateHeadOK        bool
	ReflogActionPrefix  string
	SymbolicHeadMsg     string
	PruneHistoryMsg     string
	Committer           object.Identity
	ShowForcedUpdates   bool
	Events              transport.EventSink
}

// DefaultFetchMultipleOptions returns standard [FetchMultipleOptions] matching
// [DefaultFetchOptions].
func DefaultFetchMultipleOptions() FetchMultipleOptions {
	base := DefaultFetchOptions()
	return FetchMultipleOptions{
		MappingPolicy:     base.MappingPolicy,
		Dial:              base.Dial,
		Transfer:          base.Transfer,
		ShowForcedUpdates: base.ShowForcedUpdates,
	}
}

// FetchMultipleResult summarizes a multi-remote fetch operation, including its
// single upfront [BundleBootstrapCompositionResult] (when configured) and
// completed, skipped, failed, and unattempted remotes.
type FetchMultipleResult struct {
	BundleBootstrap    *BundleBootstrapCompositionResult
	CompletedRemotes   []string
	SkippedRemotes     []string
	FailedRemote       string
	UnattemptedRemotes []string
	RemoteResults      map[string]FetchResult
}

// ExecuteFetchMultiple executes a multi-remote fetch in supplied remote order,
// bootstrapping from `opts.BundleBootstrap` at most once for the whole
// operation (never repeating bundle bootstrap per remote), feeding installed
// `refs/bundles/*` tips into each remote's negotiation, and retaining completed
// bundle packs, reference updates, configuration edits, notices, and earlier
// remote completions when a later remote fails.
func ExecuteFetchMultiple(
	ctx context.Context,
	opts FetchMultipleOptions,
) (FetchMultipleResult, error) {
	if ctx == nil {
		panic("remote: nil context.Context in ExecuteFetchMultiple is misuse")
	}
	res := FetchMultipleResult{
		RemoteResults: make(map[string]FetchResult, len(opts.Remotes)),
	}

	// 1. Validate local options, format agreement, and refspecs across all
	// non-skipped remotes BEFORE side effects!
	var resolvedFmt object.Format
	if opts.Objects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Objects); ok && f.Format().Valid() {
			resolvedFmt = f.Format()
		}
	}
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			for _, r := range opts.Remotes {
				res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
			}
			return res, newInvalidPlanError(refspec.ModeFetch, "ExecuteFetchMultiple", "", "", "unknown object format", nil)
		}
		if resolvedFmt.Valid() && opts.Format != resolvedFmt {
			for _, r := range opts.Remotes {
				res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
			}
			return res, &object.FormatMismatchError{Expected: resolvedFmt, Actual: opts.Format}
		}
		resolvedFmt = opts.Format
	}
	if opts.Persister != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Persister); ok && f.Format().Valid() {
			if resolvedFmt.Valid() && f.Format() != resolvedFmt {
				for _, r := range opts.Remotes {
					res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
				}
				return res, &object.FormatMismatchError{Expected: resolvedFmt, Actual: f.Format()}
			}
			resolvedFmt = f.Format()
		}
	}
	if opts.Publisher != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Publisher); ok && f.Format().Valid() {
			if resolvedFmt.Valid() && f.Format() != resolvedFmt {
				for _, r := range opts.Remotes {
					res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
				}
				return res, &object.FormatMismatchError{Expected: resolvedFmt, Actual: f.Format()}
			}
		}
	}
	if !opts.MappingPolicy.Valid() {
		return res, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("unknown MappingPolicy %v", opts.MappingPolicy), nil)
	}
	if !opts.TagMode.Valid() {
		return res, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("unknown TagOverrideMode %v", opts.TagMode), nil)
	}
	if len(opts.Remotes) > 1 && (!opts.Transfer.Filter.IsZero() || opts.Transfer.FilterSpec != "") {
		return res, newInvalidPlanError(refspec.ModeFetch, "ExecuteFetchMultiple", "", "", "object filter cannot be combined with multiple remotes", nil)
	}
	for _, rem := range opts.Remotes {
		if opts.HonorSkipFetchAll && rem.SkipFetchAll {
			continue
		}
		if opts.TagMode == TagOverrideDefault && !rem.TagMode.Valid() {
			return res, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("unknown TagFollowMode %v", rem.TagMode), nil)
		}
		if _, _, fErr := resolveEffectiveFilterSpec(opts.Transfer.Filter, opts.Transfer.FilterSpec, rem.Filter, rem.PartialCloneFilter); fErr != nil {
			return res, fErr
		}
		if !rem.FollowRemoteHEAD.Valid() {
			return res, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("unknown FollowRemoteHeadMode %v", rem.FollowRemoteHEAD), nil)
		}
		for _, s := range rem.FetchSpecs {
			if s.Mode() != refspec.ModeFetch {
				return res, &refspec.InvalidRefspecError{
					Raw:    s.Provenance(),
					Mode:   s.Mode(),
					Field:  "Mode",
					Reason: "Remote.FetchSpecs requires ModeFetch refspecs",
				}
			}
		}
		var peer transport.Peer
		if opts.Peers != nil {
			peer = opts.Peers[rem.Name]
		}
		if peer == nil && len(rem.FetchURLs) == 0 {
			return res, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("remote %q requires either a Peer or a non-empty fetch URL", rem.Name), nil)
		}
	}

	if err := ctx.Err(); err != nil {
		for _, r := range opts.Remotes {
			res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
		}
		return res, err
	}

	var installedTips []transport.NamedTip
	var bootNotices []string
	if bootCfg, ok := opts.BundleBootstrap.Get(); ok && bootCfg.URI != "" && !opts.DryRun {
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
		res.BundleBootstrap = &compRes
		if bErr != nil {
			for _, r := range opts.Remotes {
				res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
			}
			return res, bErr
		}
		installedTips = slices.Clone(compRes.InstalledTips)
		bootNotices = slices.Clone(compRes.Bootstrap.Notices)
	}

	for idx, rem := range opts.Remotes {
		if err := ctx.Err(); err != nil {
			for _, rest := range opts.Remotes[idx:] {
				res.UnattemptedRemotes = append(res.UnattemptedRemotes, rest.Name)
			}
			if res.BundleBootstrap != nil && len(res.BundleBootstrap.Steps) >= 4 {
				res.BundleBootstrap.Steps[3] = BundleFetchStep{
					Phase:  "remote-fetch",
					State:  BundleStepFailed,
					Reason: err.Error(),
					Cause:  err,
				}
			}
			return res, err
		}
		if opts.HonorSkipFetchAll && rem.SkipFetchAll {
			res.SkippedRemotes = append(res.SkippedRemotes, rem.Name)
			continue
		}
		var peer transport.Peer
		if opts.Peers != nil {
			peer = opts.Peers[rem.Name]
		}
		rfOpts := FetchOptions{
			MappingPolicy:       opts.MappingPolicy,
			Format:              opts.Format,
			Remote:              rem,
			Peer:                peer,
			Dial:                opts.Dial,
			Transfer:            opts.Transfer,
			Objects:             opts.Objects,
			Persister:           opts.Persister,
			Publisher:           opts.Publisher,
			LocalReferences:     opts.LocalReferences,
			Updater:             opts.Updater,
			Validator:           opts.Validator,
			Shallow:             opts.Shallow,
			Promisor:            opts.Promisor,
			Registry:            opts.Registry,
			GraphAccelerator:    opts.GraphAccelerator,
			BlobResolver:        opts.BlobResolver,
			SparsePatternParser: opts.SparsePatternParser,
			GlobCompiler:        opts.GlobCompiler,
			Tracking:            opts.Tracking,
			HeadRef:             opts.HeadRef,
			CurrentBranch:       opts.CurrentBranch,
			TagMode:             opts.TagMode,
			Force:               opts.Force,
			Prune:               opts.Prune,
			PruneTags:           opts.PruneTags,
			Atomic:              opts.Atomic,
			DryRun:              opts.DryRun,
			UpdateHeadOK:        opts.UpdateHeadOK,
			ReflogActionPrefix:  opts.ReflogActionPrefix,
			SymbolicHeadMsg:     opts.SymbolicHeadMsg,
			PruneHistoryMsg:     opts.PruneHistoryMsg,
			Committer:           opts.Committer,
			ShowForcedUpdates:   opts.ShowForcedUpdates,
			Events:              opts.Events,
		}
		rfRes, rfErr := executeFetchWithExtraTips(ctx, rfOpts, slices.Clone(installedTips))
		if idx == 0 && len(bootNotices) > 0 {
			rfRes.Plan.Notices = append(slices.Clone(bootNotices), rfRes.Plan.Notices...)
		}
		res.RemoteResults[rem.Name] = rfRes
		if rfErr != nil {
			res.FailedRemote = rem.Name
			for _, rest := range opts.Remotes[idx+1:] {
				res.UnattemptedRemotes = append(res.UnattemptedRemotes, rest.Name)
			}
			if res.BundleBootstrap != nil && len(res.BundleBootstrap.Steps) >= 4 {
				res.BundleBootstrap.Steps[3] = BundleFetchStep{
					Phase:  "remote-fetch",
					State:  BundleStepFailed,
					Reason: urlpolicy.RedactInlineURLs(rfErr.Error()),
					Cause:  rfErr,
				}
			}
			return res, rfErr
		}
		res.CompletedRemotes = append(res.CompletedRemotes, rem.Name)
	}

	if res.BundleBootstrap != nil && len(res.BundleBootstrap.Steps) >= 4 {
		res.BundleBootstrap.Steps[3] = BundleFetchStep{
			Phase: "remote-fetch",
			State: BundleStepApplied,
		}
	}
	return res, nil
}

func mergeNegotiationTips(primary, extra []transport.NamedTip) []transport.NamedTip {
	if len(extra) == 0 {
		return primary
	}
	seen := make(map[object.ID]bool, len(primary)+len(extra))
	out := make([]transport.NamedTip, 0, len(primary)+len(extra))
	for _, t := range primary {
		if t.ID.IsSet() && !t.ID.IsNull() {
			seen[t.ID] = true
		}
		out = append(out, t)
	}
	for _, t := range extra {
		if !t.ID.IsSet() || t.ID.IsNull() || seen[t.ID] {
			continue
		}
		seen[t.ID] = true
		out = append(out, t)
	}
	return out
}

func resolveEffectiveBundleFormat(explicit object.Format, objs object.Reader) object.Format {
	if explicit.Valid() {
		return explicit
	}
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			return f.Format()
		}
	}
	return cmp.Or(explicit, object.FormatUnset)
}
