package remote

import (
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
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// MappingPolicy selects whether remote planning uses direct caller intents only
// ([MappingPolicyDirect]) or applies Git shorthand matching, replacement
// classification, automatic tag/remote-HEAD selection, pruning, and
// history-message templates ([MappingPolicyGit]).
type MappingPolicy uint8

const (
	// MappingPolicyDirect uses direct caller intents without shorthand expansion or implicit tag selection.
	MappingPolicyDirect MappingPolicy = 0
	// MappingPolicyGit applies Git shorthand matching, replacement classification, tag selection, and pruning rules.
	MappingPolicyGit MappingPolicy = 1
)

// Valid reports whether p is a defined [MappingPolicy] constant.
func (p MappingPolicy) Valid() bool {
	return p <= MappingPolicyGit
}

// String returns "direct" or "git".
func (p MappingPolicy) String() string {
	switch p {
	case MappingPolicyDirect:
		return "direct"
	case MappingPolicyGit:
		return "git"
	default:
		return fmt.Sprintf("MappingPolicy(%d)", p)
	}
}

// TagOverrideMode selects an optional per-operation override of a remote's
// configured [settings.TagFollowMode] during fetch planning.
type TagOverrideMode uint8

const (
	// TagOverrideDefault defers to `Remote.TagMode`.
	TagOverrideDefault TagOverrideMode = iota
	// TagOverrideAuto overrides `Remote.TagMode` with [settings.TagsAuto].
	TagOverrideAuto
	// TagOverrideNone overrides `Remote.TagMode` with [settings.TagsNone].
	TagOverrideNone
	// TagOverrideAll overrides `Remote.TagMode` with [settings.TagsAll].
	TagOverrideAll
)

// Valid reports whether m is a defined [TagOverrideMode] constant.
func (m TagOverrideMode) Valid() bool {
	return m <= TagOverrideAll
}

// String returns "default", "auto", "none", or "all".
func (m TagOverrideMode) String() string {
	switch m {
	case TagOverrideDefault:
		return "default"
	case TagOverrideAuto:
		return "auto"
	case TagOverrideNone:
		return "none"
	case TagOverrideAll:
		return "all"
	default:
		return fmt.Sprintf("TagOverrideMode(%d)", m)
	}
}

// FollowMode returns the overridden [settings.TagFollowMode] and true when m is
// an explicit override, or `settings.TagsAuto, false` when m is
// [TagOverrideDefault].
func (m TagOverrideMode) FollowMode() (settings.TagFollowMode, bool) {
	switch m {
	case TagOverrideAuto:
		return settings.TagsAuto, true
	case TagOverrideNone:
		return settings.TagsNone, true
	case TagOverrideAll:
		return settings.TagsAll, true
	default:
		return settings.TagsAuto, false
	}
}

// TagOverrideFromFollowMode converts a [settings.TagFollowMode] to its explicit
// [TagOverrideMode] counterpart.
func TagOverrideFromFollowMode(m settings.TagFollowMode) TagOverrideMode {
	switch m {
	case settings.TagsAuto:
		return TagOverrideAuto
	case settings.TagsNone:
		return TagOverrideNone
	case settings.TagsAll:
		return TagOverrideAll
	default:
		return TagOverrideMode(uint8(m) + uint8(TagOverrideAll) + 1)
	}
}

// Remote holds pure typed remote definition values without `.gitconfig` parsing
// or ambient environment reads, paired with [Default].
type Remote struct {
	Name                string
	FetchURLs           []string
	PushURLs            []string
	FetchSpecs          []refspec.Spec
	PushSpecs           []refspec.Spec
	TagMode             settings.TagFollowMode
	Prune               bool
	PruneTags           bool
	Promisor            bool
	PartialCloneFilter  string
	Filter              revision.ObjectFilter
	Mirror              bool
	ServerOptions       []string
	NegotiationRestrict []string
	NegotiationInclude  []string
	SkipFetchAll        bool
	FollowRemoteHEAD    settings.FollowRemoteHeadMode
	WarnIfNotBranch     string
	Origin              urlpolicy.Origin
}

// Default returns an empty [Remote] with [settings.TagsAuto] and
// [settings.FollowRemoteHeadCreate].
func Default() Remote {
	return Remote{
		TagMode:          settings.TagsAuto,
		FollowRemoteHEAD: settings.FollowRemoteHeadCreate,
	}
}

// EffectivePushURLs returns a copy of `r.PushURLs` when non-empty, otherwise a
// copy of `r.FetchURLs`.
func EffectivePushURLs(r Remote) []string {
	if len(r.PushURLs) > 0 {
		return slices.Clone(r.PushURLs)
	}
	return slices.Clone(r.FetchURLs)
}

// ProposedUpstreamTracking describes a proposed branch upstream tracking edit
// returned by [PlanPush].
type ProposedUpstreamTracking struct {
	Branch reference.Name
	Remote string
	Merge  reference.Name
}

// ChangeKind classifies a planned local or remote reference mutation (`new`,
// `fast-forward`, `forced`, `refused`, `unchanged`, `pruned`, or `symbolic`).
type ChangeKind uint8

const (
	// ChangeNew creates a previously absent reference.
	ChangeNew ChangeKind = 1
	// ChangeFastForward advances an existing reference to a descendant commit.
	ChangeFastForward ChangeKind = 2
	// ChangeForced replaces an existing reference via a non-fast-forward update.
	ChangeForced ChangeKind = 3
	// ChangeRefused marks a planned reference update as refused by policy or fast-forward checks.
	ChangeRefused ChangeKind = 4
	// ChangeUnchanged indicates the reference already points to the target value.
	ChangeUnchanged ChangeKind = 5
	// ChangePruned deletes a stale remote-tracking reference.
	ChangePruned ChangeKind = 6
	// ChangeSymbolic updates a symbolic reference target.
	ChangeSymbolic ChangeKind = 7
)

// Valid reports whether k is a defined [ChangeKind] constant.
func (k ChangeKind) Valid() bool {
	return k >= ChangeNew && k <= ChangeSymbolic
}

// String returns the canonical name of k.
func (k ChangeKind) String() string {
	switch k {
	case ChangeNew:
		return "new"
	case ChangeFastForward:
		return "fast-forward"
	case ChangeForced:
		return "forced"
	case ChangeRefused:
		return "refused"
	case ChangeUnchanged:
		return "unchanged"
	case ChangePruned:
		return "pruned"
	case ChangeSymbolic:
		return "symbolic"
	default:
		return fmt.Sprintf("ChangeKind(%d)", k)
	}
}

// CandidateOutcomeState classifies the execution outcome of one planned remote
// fetch or push candidate (`applied`, `failed`, or `not-applied`).
type CandidateOutcomeState uint8

const (
	// CandidateApplied indicates the planned candidate update was applied.
	CandidateApplied CandidateOutcomeState = 1
	// CandidateFailed indicates the planned candidate update failed.
	CandidateFailed CandidateOutcomeState = 2
	// CandidateNotApplied indicates the planned candidate update was not applied.
	CandidateNotApplied CandidateOutcomeState = 3
)

// Valid reports whether s is a defined [CandidateOutcomeState] constant.
func (s CandidateOutcomeState) Valid() bool {
	return s >= CandidateApplied && s <= CandidateNotApplied
}

// String returns "applied", "failed", or "not-applied".
func (s CandidateOutcomeState) String() string {
	switch s {
	case CandidateApplied:
		return "applied"
	case CandidateFailed:
		return "failed"
	case CandidateNotApplied:
		return "not-applied"
	default:
		return fmt.Sprintf("CandidateOutcomeState(%d)", s)
	}
}

// CandidateOutcome records the application outcome of one planned fetch or push
// candidate.
type CandidateOutcome struct {
	Source          string
	Destination     reference.Name
	Kind            ChangeKind
	State           CandidateOutcomeState
	HistoryRecorded bool
	Reason          string
	Cause           error
}

// DirectFetchIntent specifies one explicit caller-computed fetch transfer
// candidate under [MappingPolicyDirect] without refspec shorthand inference.
type DirectFetchIntent struct {
	SourceID       object.ID
	SourceName     string
	Destination    reference.Name
	Force          bool
	ForMerge       bool
	HistoryMessage string
}

// DirectPushIntent specifies one explicit caller-computed push transfer
// candidate under [MappingPolicyDirect] without refspec shorthand inference.
type DirectPushIntent struct {
	SourceID       object.ID
	Delete         bool
	Destination    reference.Name
	Force          bool
	ExpectKind     transport.PushExpectationKind
	ExpectedID     object.ID
	HistoryMessage string
}

// ExpressionResolver resolves non-refname push source expressions (such as
// `HEAD~1`) before pure mapping.
type ExpressionResolver interface {
	ResolveExpression(ctx context.Context, expr string) (object.ID, error)
}

// ExpressionResolverFunc adapts a plain function to [ExpressionResolver].
type ExpressionResolverFunc func(ctx context.Context, expr string) (object.ID, error)

// ResolveExpression invokes f(ctx, expr), failing with
// [*refspec.InvalidRemotePlanError] when f is nil.
func (f ExpressionResolverFunc) ResolveExpression(ctx context.Context, expr string) (object.ID, error) {
	if ctx == nil {
		panic("remote: nil context.Context in ExpressionResolverFunc.ResolveExpression is misuse")
	}
	if f == nil {
		return object.ID{}, newInvalidPlanError(refspec.ModePush, "", expr, "", "nil ExpressionResolverFunc", nil)
	}
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	return f(ctx, expr)
}

// FetchTransferOptions holds wire and pack-ingestion tuning options for
// [FetchOptions], [PrefetchOptions], and [PromisorFetcherOptions] without
// duplicating repository capabilities, paired with [DefaultFetchTransferOptions].
type FetchTransferOptions struct {
	QuarantineOpener         transport.QuarantineOpener
	LocalTips                []transport.NamedTip
	UnconditionalTips        []object.ID
	Depth                    transport.DepthSpec
	Unshallow                bool
	UpdateShallow            bool
	CloneMode                bool
	RejectShallowRemote      bool
	Refetch                  bool
	Filter                   revision.ObjectFilter
	FilterSpec               string
	PromisorAcceptance       opt.Val[transport.PromisorAcceptOptions]
	ConfiguredPromisors      []transport.ConfiguredPromisorRemote
	EnableBundleURI          bool
	BundleURI                string
	BundleOpener             transport.BundleURIOpener
	SavedBundleCreationToken opt.Val[uint64]
	BundleURLPolicy          urlpolicy.Policy
	BundleSchemePolicy       transport.SchemePolicy
	BundleMaxNestingDepth    int
	BundleMaxBundles         int
	BundleMaxAggregateBytes  int64
	BundleHeaderBounds       bundle.HeaderBounds
	BundleCarrierBounds      transport.CarrierBounds
	NoIncludeTag             bool
	Negotiator               transport.NegotiatorFactory
	MaxUnproductiveHaves     int
	ServerOptions            []string
	NoProgress               bool
	ThinPack                 bool
	OFSDelta                 bool
	KeepPack                 bool
	UnpackLimit              int
	NoDependents             bool
	EnableObjectCheck        bool
	ObjectCheck              transport.ArrivedObjectCheckOptions
	MaxPackBytes             uint64
	MaxWholeObjectBytes      uint64
	MaxDeltaResultBytes      uint64
	MaxDeltaChainDepth       uint64
	MaxWorkspaceBytes        uint64
	Wire                     transport.WireLimits
}

// DefaultFetchTransferOptions returns standard [FetchTransferOptions] matching
// [transport.DefaultFetchOptions].
func DefaultFetchTransferOptions() FetchTransferOptions {
	base := transport.DefaultFetchOptions()
	return FetchTransferOptions{
		BundleSchemePolicy:      base.BundleSchemePolicy,
		BundleMaxNestingDepth:   base.BundleMaxNestingDepth,
		BundleMaxBundles:        base.BundleMaxBundles,
		BundleMaxAggregateBytes: base.BundleMaxAggregateBytes,
		BundleHeaderBounds:      base.BundleHeaderBounds,
		BundleCarrierBounds:     base.BundleCarrierBounds,
		Negotiator:              base.Negotiator,
		MaxUnproductiveHaves:    base.MaxUnproductiveHaves,
		ThinPack:                base.ThinPack,
		OFSDelta:                base.OFSDelta,
		UnpackLimit:             base.UnpackLimit,
		ObjectCheck:             base.ObjectCheck,
		MaxPackBytes:            base.MaxPackBytes,
		MaxWholeObjectBytes:     base.MaxWholeObjectBytes,
		MaxDeltaResultBytes:     base.MaxDeltaResultBytes,
		MaxDeltaChainDepth:      base.MaxDeltaChainDepth,
		MaxWorkspaceBytes:       base.MaxWorkspaceBytes,
		Wire:                    base.Wire,
	}
}

// PushTransferOptions holds wire and pack-writing tuning options for
// [PushOptions] without duplicating repository capabilities, paired with
// [DefaultPushTransferOptions].
type PushTransferOptions struct {
	PushOptions          []string
	Quiet                bool
	ThinPack             bool
	OFSDelta             bool
	DisableBitmaps       bool
	WriteOptions         pack.WriteOptions
	Negotiate            bool
	Negotiator           transport.NegotiatorFactory
	MaxUnproductiveHaves int
	NegotiationTips      []transport.NamedTip
	UnconditionalTips    []object.ID
	Cert                 transport.PushCertSignOptions
	WebDAV               transport.StaticWebDAVPushOptions
	Wire                 transport.WireLimits
}

// DefaultPushTransferOptions returns standard [PushTransferOptions] matching
// [transport.DefaultPushOptions].
func DefaultPushTransferOptions() PushTransferOptions {
	base := transport.DefaultPushOptions()
	return PushTransferOptions{
		ThinPack:             base.ThinPack,
		OFSDelta:             base.OFSDelta,
		WriteOptions:         base.WriteOptions,
		Negotiator:           base.Negotiator,
		MaxUnproductiveHaves: base.MaxUnproductiveHaves,
		Cert:                 base.Cert,
		WebDAV:               base.WebDAV,
		Wire:                 base.Wire,
	}
}

// --- Shared internal helpers ---

type localRefEntry struct {
	name         reference.Name
	resolvedName reference.Name
	present      bool
	symbolic     bool
	symTarget    reference.Name
	id           object.ID
	peeledID     object.ID
}

func snapshotLocalRefs(ctx context.Context, refs transport.ReferenceSource, headRefs ...reference.Name) (map[string]localRefEntry, []localRefEntry, []refspec.ListedRef, error) {
	byName := make(map[string]localRefEntry)
	var ordered []localRefEntry
	if refs == nil {
		return byName, nil, nil, nil
	}
	var customHead reference.Name
	if len(headRefs) > 0 && !headRefs[0].IsZero() && headRefs[0].String() != "HEAD" {
		customHead = headRefs[0]
	}
	recordEntry := func(vName reference.Name, val reference.Value) {
		if vName.IsZero() || val.IsZero() {
			return
		}
		ent := localRefEntry{
			name:         vName,
			resolvedName: vName,
			present:      true,
		}
		if val.IsSymbolic() {
			ent.symbolic = true
			ent.symTarget = val.Target()
		} else if val.IsDirect() {
			ent.id = val.TargetID()
			if pid, ok := val.PeeledID(); ok {
				ent.peeledID = pid
			}
		}
		byName[vName.String()] = ent
		ordered = append(ordered, ent)
	}
	err := refs.Each(ctx, "", func(r reference.Ref) error {
		vName := r.ValidName
		if vName.IsZero() && r.Name != "" {
			var nErr error
			vName, nErr = reference.NewName(r.Name)
			if nErr != nil {
				return nil
			}
		}
		recordEntry(vName, r.Value)
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	if !customHead.IsZero() {
		if _, exists := byName[customHead.String()]; !exists {
			if val, lErr := refs.Lookup(ctx, customHead); lErr == nil {
				recordEntry(customHead, val)
			} else if !errors.Is(lErr, reference.ErrNotExist) {
				return nil, nil, nil, lErr
			}
		}
	}
	for i := range ordered {
		if !ordered[i].symbolic {
			continue
		}
		cur := ordered[i]
		for range 16 {
			if !cur.symbolic {
				ordered[i].id = cur.id
				ordered[i].peeledID = cur.peeledID
				ordered[i].resolvedName = cur.name
				byName[ordered[i].name.String()] = ordered[i]
				break
			}
			next, ok := byName[cur.symTarget.String()]
			if !ok {
				ordered[i].resolvedName = cur.symTarget
				byName[ordered[i].name.String()] = ordered[i]
				break
			}
			cur = next
		}
	}
	listed := make([]refspec.ListedRef, 0, len(ordered)+1)
	if !customHead.IsZero() {
		if hEnt, ok := byName[customHead.String()]; ok && hEnt.present {
			aliased := hEnt
			aliased.name = reference.MustNewName("HEAD")
			byName["HEAD"] = aliased
			symStr := ""
			if hEnt.symbolic {
				symStr = hEnt.symTarget.String()
			}
			listed = append(listed, refspec.ListedRef{
				Name:         "HEAD",
				ID:           hEnt.id,
				PeeledID:     hEnt.peeledID,
				SymrefTarget: symStr,
			})
		} else {
			delete(byName, "HEAD")
		}
	}
	for _, lr := range ordered {
		if !customHead.IsZero() && lr.name.String() == "HEAD" {
			continue
		}
		symStr := ""
		if lr.symbolic {
			symStr = lr.symTarget.String()
		}
		listed = append(listed, refspec.ListedRef{
			Name:         lr.name.String(),
			ID:           lr.id,
			PeeledID:     lr.peeledID,
			SymrefTarget: symStr,
		})
	}
	return byName, ordered, listed, nil
}

func servedRefsToListedRefs(served []transport.ServedRef, skipHEAD bool) []refspec.ListedRef {
	out := make([]refspec.ListedRef, 0, len(served))
	for _, sr := range served {
		if skipHEAD && sr.Name.String() == "HEAD" {
			continue
		}
		if sr.Unborn || (!sr.UnknownID && (!sr.ID.IsSet() || sr.ID.IsNull())) {
			continue
		}
		symStr := ""
		if sr.HasSymref {
			symStr = sr.SymrefTarget.String()
		}
		var peeled object.ID
		if sr.HasPeeled {
			peeled = sr.PeeledID
		}
		out = append(out, refspec.ListedRef{
			Name:         sr.Name.String(),
			ID:           sr.ID,
			PeeledID:     peeled,
			SymrefTarget: symStr,
		})
	}
	return out
}

func mapRemoteRefToLocalTracking(fetchSpecs []refspec.Spec, remoteRef string) (string, bool) {
	if refspec.IsExcludedByNegative(fetchSpecs, remoteRef) {
		return "", false
	}
	for _, fs := range fetchSpecs {
		if fs.Negative() || fs.Mode() != refspec.ModeFetch {
			continue
		}
		if dst, ok := fs.MapSourceToDestination(remoteRef); ok && dst != "" {
			return refspec.QualifyFetchDestinationString(dst), true
		}
	}
	return "", false
}

func mapLocalTrackingToRemoteRef(fetchSpecs []refspec.Spec, localTrackingRef string) (string, bool) {
	for _, fs := range fetchSpecs {
		if fs.Negative() || fs.Mode() != refspec.ModeFetch {
			continue
		}
		src, ok := fs.MapQualifiedFetchDestinationToSource(localTrackingRef)
		if !ok || src == "" {
			continue
		}
		if refspec.IsExcludedByNegative(fetchSpecs, src) {
			continue
		}
		return src, true
	}
	return "", false
}

func resolveNegotiationPatternTips(
	patterns []string,
	localOrdered []localRefEntry,
	localByName map[string]localRefEntry,
	glob pattern.GlobCompiler,
) ([]transport.NamedTip, error) {
	var out []transport.NamedTip
	seen := make(map[object.ID]bool)
	for _, pat := range patterns {
		if pat == "" {
			out = nil
			seen = make(map[object.ID]bool)
			continue
		}
		hasGlob := strings.ContainsAny(pat, "*?[")
		if hasGlob {
			if glob == nil {
				return nil, newInvalidPlanError(refspec.ModeFetch, pat, pat, "", "GlobCompiler is required to evaluate wildcard negotiation pattern", nil)
			}
			globPat := pat
			if !strings.HasPrefix(globPat, "refs/") && globPat != "HEAD" {
				globPat = "refs/" + strings.TrimPrefix(globPat, "/")
			}
			m, cErr := glob.CompileGlob(globPat, pattern.GlobOptions{})
			if cErr != nil {
				return nil, newInvalidPlanError(refspec.ModeFetch, pat, pat, "", cErr.Error(), cErr)
			}
			if m == nil {
				return nil, newInvalidPlanError(refspec.ModeFetch, pat, pat, "", "GlobCompiler returned nil Matcher", nil)
			}
			for _, lr := range localOrdered {
				if !lr.id.IsSet() || lr.id.IsNull() || seen[lr.id] {
					continue
				}
				if m.Match(lr.name.String()) {
					seen[lr.id] = true
					out = append(out, transport.NamedTip{Name: lr.name, ID: lr.id})
				}
			}
			continue
		}

		// Non-glob entry: match DWIM shorthand, exact OID, or directory prefix (`refs/heads` -> `refs/heads/...`)!
		matchedAny := false
		for _, cand := range refspec.DWIMCandidates(pat) {
			if lr, ok := localByName[cand]; ok && lr.present && lr.id.IsSet() && !lr.id.IsNull() {
				if !seen[lr.id] {
					seen[lr.id] = true
					out = append(out, transport.NamedTip{Name: lr.name, ID: lr.id})
				}
				matchedAny = true
				break
			}
		}
		if matchedAny {
			continue
		}
		prefix := strings.TrimSuffix(pat, "/")
		if !strings.HasPrefix(prefix, "refs/") && prefix != "HEAD" {
			prefix = "refs/" + prefix
		}
		prefix += "/"
		for _, lr := range localOrdered {
			if !lr.id.IsSet() || lr.id.IsNull() || seen[lr.id] {
				continue
			}
			if strings.HasPrefix(lr.name.String(), prefix) || lr.id.String() == pat {
				seen[lr.id] = true
				out = append(out, transport.NamedTip{Name: lr.name, ID: lr.id})
			}
		}
	}
	return out, nil
}

type graphAccelReader struct {
	base  object.Reader
	accel revision.GraphAccelerator
}

func (r *graphAccelReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj, r), nil
}

func (r *graphAccelReader) UnwrapDecorator() any { return r.base }

func (r *graphAccelReader) CommitterTime(ctx context.Context, id object.ID) (int64, bool, error) {
	return r.accel.CommitterTime(ctx, id)
}

func (r *graphAccelReader) CommitGeneration(ctx context.Context, id object.ID) (uint32, uint64, bool, error) {
	return r.accel.CommitGeneration(ctx, id)
}

func (r *graphAccelReader) MayContainChangedPath(ctx context.Context, id object.ID, path string) (bool, error) {
	return r.accel.MayContainChangedPath(ctx, id, path)
}

func wrapWithGraphAccel(base object.Reader, accel revision.GraphAccelerator) object.Reader {
	if base == nil || accel == nil {
		return base
	}
	return &graphAccelReader{base: base, accel: accel}
}

func peelObjectToCommit(ctx context.Context, obj object.Object, reader object.Reader) (object.Commit, error) {
	cur := obj
	for range 32 {
		if cur == nil {
			return nil, nil
		}
		switch cur.Kind() {
		case object.KindCommit:
			if reader != nil {
				cur = object.BindReader(cur, reader)
			}
			cm, ok := cur.(object.Commit)
			if !ok {
				return nil, nil
			}
			return cm, nil
		case object.KindTag:
			tg, ok := cur.(object.Tag)
			if !ok || reader == nil {
				return nil, nil
			}
			tgtLink, tErr := tg.Target(ctx)
			if tErr != nil {
				return nil, tErr
			}
			nxt, nErr := reader.Object(ctx, tgtLink.ID())
			if nErr != nil {
				return nil, nErr
			}
			cur = nxt
		default:
			return nil, nil
		}
	}
	return nil, nil
}

func hasInReader(ctx context.Context, objs object.Reader, id object.ID) (bool, error) {
	if objs == nil || !id.IsSet() || id.IsNull() {
		return false, nil
	}
	if chk, ok := object.UnwrapAs[object.Checker](objs); ok {
		return chk.Has(ctx, id)
	}
	_, err := objs.Object(ctx, id)
	if err == nil {
		return true, nil
	}
	if isNotFoundOrPromised(err) {
		return false, nil
	}
	return false, err
}

func isNotFoundOrPromised(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised)
}

func effectiveHeadRef(headRef reference.Name) reference.Name {
	if !headRef.IsZero() {
		return headRef
	}
	return reference.MustNewName("HEAD")
}

func hasCommitterIdentity(id object.Identity) bool {
	return id != (object.Identity{})
}

func resolveEffectiveFilterSpec(
	trFilter revision.ObjectFilter,
	trSpec string,
	remFilter revision.ObjectFilter,
	remSpec string,
) (spec string, fromRemote bool, err error) {
	if !trFilter.IsZero() && trSpec != "" {
		return "", false, newInvalidPlanError(refspec.ModeFetch, "", "", "", "FetchTransferOptions.Filter and FilterSpec are mutually exclusive", nil)
	}
	if !remFilter.IsZero() && remSpec != "" {
		return "", false, newInvalidPlanError(refspec.ModeFetch, "", "", "", "Remote.Filter and PartialCloneFilter are mutually exclusive", nil)
	}
	if !trFilter.IsZero() {
		encoded, fErr := revision.FormatFilterSpec(trFilter)
		if fErr != nil {
			if errors.Is(fErr, object.ErrCapabilityUnavailable) {
				return "", false, fErr
			}
			return "", false, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("invalid FetchTransferOptions.Filter: %v", fErr), fErr)
		}
		return encoded, false, nil
	}
	if trSpec != "" {
		return trSpec, false, nil
	}
	if !remFilter.IsZero() {
		encoded, fErr := revision.FormatFilterSpec(remFilter)
		if fErr != nil {
			if errors.Is(fErr, object.ErrCapabilityUnavailable) {
				return "", false, fErr
			}
			return "", false, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("invalid Remote.Filter: %v", fErr), fErr)
		}
		return encoded, true, nil
	}
	if remSpec != "" {
		return remSpec, true, nil
	}
	return "", false, nil
}

func resolveCurrentBranch(cur opt.Val[reference.Name], headRef reference.Name, localByName map[string]localRefEntry) (reference.Name, bool) {
	if v, ok := cur.Get(); ok {
		return v, !v.IsZero()
	}
	effHead := effectiveHeadRef(headRef)
	if headEnt, ok := localByName[effHead.String()]; ok && headEnt.symbolic && !headEnt.symTarget.IsZero() {
		return headEnt.symTarget, true
	}
	return reference.Name{}, false
}
