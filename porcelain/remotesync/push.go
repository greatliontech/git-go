package remotesync

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
)

// SubmodulePushInput carries the planned parent push candidates and resolved
// recursion mode to a [SubmodulePusher].
type SubmodulePushInput struct {
	Mode       settings.SubmodulePushMode
	DryRun     bool
	Updates    []PrePushLine
	RemoteName string
}

// SubmodulePusher checks or pushes submodule commits required by planned parent
// reference updates.
type SubmodulePusher interface {
	PushSubmodules(ctx context.Context, input SubmodulePushInput) (pushedPaths []string, err error)
}

// SubmodulePusherFunc adapts a function to [SubmodulePusher]. A nil
// SubmodulePusherFunc is a no-op.
type SubmodulePusherFunc func(ctx context.Context, input SubmodulePushInput) ([]string, error)

// PushSubmodules invokes f when non-nil.
func (f SubmodulePusherFunc) PushSubmodules(ctx context.Context, input SubmodulePushInput) ([]string, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in SubmodulePusherFunc.PushSubmodules is misuse")
	}
	if f == nil {
		return nil, nil
	}
	return f(ctx, input)
}

func hasSubmodulePusher(p SubmodulePusher) bool {
	if p == nil {
		return false
	}
	if fn, ok := p.(SubmodulePusherFunc); ok && fn == nil {
		return false
	}
	return true
}

// PushDefaultPolicy selects an optional per-operation `push.default` override
// (`0` = defer to configuration; 1-based constants = explicit modes).
type PushDefaultPolicy uint8

const (
	// PushDefaultDefer defers push target selection to configuration.
	PushDefaultDefer PushDefaultPolicy = iota
	// PushDefaultNothing refuses to push unless an explicit refspec is provided.
	PushDefaultNothing
	// PushDefaultCurrent pushes the current branch to a remote branch of the same name.
	PushDefaultCurrent
	// PushDefaultUpstream pushes the current branch to its configured upstream branch.
	PushDefaultUpstream
	// PushDefaultSimple pushes the current branch to its upstream branch only when their names match.
	PushDefaultSimple
	// PushDefaultMatching pushes all local branches that match existing remote branches by name.
	PushDefaultMatching
)

// Valid reports whether p is a defined [PushDefaultPolicy].
func (p PushDefaultPolicy) Valid() bool {
	return p <= PushDefaultMatching
}

// String returns `"default"`, `"nothing"`, `"current"`, `"upstream"`,
// `"simple"`, or `"matching"`.
func (p PushDefaultPolicy) String() string {
	switch p {
	case PushDefaultDefer:
		return "default"
	case PushDefaultNothing:
		return "nothing"
	case PushDefaultCurrent:
		return "current"
	case PushDefaultUpstream:
		return "upstream"
	case PushDefaultSimple:
		return "simple"
	case PushDefaultMatching:
		return "matching"
	default:
		return fmt.Sprintf("push-default-policy(%d)", uint8(p))
	}
}

// Mode returns the explicit [settings.PushDefaultMode] and true when p is
// non-zero, or `settings.PushDefaultSimple, false` when p is [PushDefaultDefer].
func (p PushDefaultPolicy) Mode() (settings.PushDefaultMode, bool) {
	switch p {
	case PushDefaultNothing:
		return settings.PushDefaultNothing, true
	case PushDefaultCurrent:
		return settings.PushDefaultCurrent, true
	case PushDefaultUpstream:
		return settings.PushDefaultUpstream, true
	case PushDefaultSimple:
		return settings.PushDefaultSimple, true
	case PushDefaultMatching:
		return settings.PushDefaultMatching, true
	default:
		return settings.PushDefaultSimple, false
	}
}

// PushDefaultPolicyFromMode converts a [settings.PushDefaultMode] to its explicit
// [PushDefaultPolicy] counterpart.
func PushDefaultPolicyFromMode(m settings.PushDefaultMode) PushDefaultPolicy {
	switch m {
	case settings.PushDefaultNothing:
		return PushDefaultNothing
	case settings.PushDefaultCurrent:
		return PushDefaultCurrent
	case settings.PushDefaultUpstream:
		return PushDefaultUpstream
	case settings.PushDefaultSimple:
		return PushDefaultSimple
	case settings.PushDefaultMatching:
		return PushDefaultMatching
	default:
		return PushDefaultPolicy(uint8(m) + uint8(PushDefaultMatching) + 1)
	}
}

// SubmodulePushPolicy selects an optional per-operation submodule push
// recursion override (`0` = defer to configuration; 1-based constants =
// explicit modes).
type SubmodulePushPolicy uint8

const (
	// SubmodulePushDefer defers submodule push recursion policy to configuration.
	SubmodulePushDefer SubmodulePushPolicy = iota
	// SubmodulePushNo disables submodule recursion and checks during push.
	SubmodulePushNo
	// SubmodulePushCheck verifies that referenced submodule commits are already present on remotes before pushing.
	SubmodulePushCheck
	// SubmodulePushOnDemand pushes unpushed submodule commits required by the superproject before pushing.
	SubmodulePushOnDemand
	// SubmodulePushOnly pushes required submodule commits without pushing the superproject itself.
	SubmodulePushOnly
)

// Valid reports whether p is a defined [SubmodulePushPolicy].
func (p SubmodulePushPolicy) Valid() bool {
	return p <= SubmodulePushOnly
}

// String returns `"default"`, `"no"`, `"check"`, `"on-demand"`, or `"only"`.
func (p SubmodulePushPolicy) String() string {
	switch p {
	case SubmodulePushDefer:
		return "default"
	case SubmodulePushNo:
		return "no"
	case SubmodulePushCheck:
		return "check"
	case SubmodulePushOnDemand:
		return "on-demand"
	case SubmodulePushOnly:
		return "only"
	default:
		return fmt.Sprintf("submodule-push-policy(%d)", uint8(p))
	}
}

// Mode returns the explicit [settings.SubmodulePushMode] and true when p is
// non-zero, or `settings.SubmodulePushNo, false` when p is [SubmodulePushDefer].
func (p SubmodulePushPolicy) Mode() (settings.SubmodulePushMode, bool) {
	switch p {
	case SubmodulePushNo:
		return settings.SubmodulePushNo, true
	case SubmodulePushCheck:
		return settings.SubmodulePushCheck, true
	case SubmodulePushOnDemand:
		return settings.SubmodulePushOnDemand, true
	case SubmodulePushOnly:
		return settings.SubmodulePushOnly, true
	default:
		return settings.SubmodulePushNo, false
	}
}

// SubmodulePushPolicyFromMode converts a [settings.SubmodulePushMode] to its
// explicit [SubmodulePushPolicy] counterpart.
func SubmodulePushPolicyFromMode(m settings.SubmodulePushMode) SubmodulePushPolicy {
	switch m {
	case settings.SubmodulePushNo:
		return SubmodulePushNo
	case settings.SubmodulePushCheck:
		return SubmodulePushCheck
	case settings.SubmodulePushOnDemand:
		return SubmodulePushOnDemand
	case settings.SubmodulePushOnly:
		return SubmodulePushOnly
	default:
		return SubmodulePushPolicy(uint8(m) + uint8(SubmodulePushOnly) + 1)
	}
}

type pushTargetKind uint8

const (
	pushTargetDefault pushTargetKind = iota
	pushTargetOperand
	pushTargetRemote
	pushTargetInvalid
)

// PushTarget selects the destination remote or URL for [Push] as a single
// mutually exclusive plain value.
//
// The zero value ([PushDefaultTarget]) defers destination selection to
// configured `branch.<name>.pushRemote`, `remote.pushDefault`,
// `branch.<name>.remote`, or `"origin"`.
type PushTarget struct {
	kind    pushTargetKind
	operand string
	rem     remote.Remote
}

// PushDefaultTarget returns the zero-value [PushTarget], deferring destination
// selection to configuration or `"origin"`.
func PushDefaultTarget() PushTarget {
	return PushTarget{}
}

// PushOperand selects a configured remote name or direct push URL/path operand.
// An empty operand yields an invalid [PushTarget].
func PushOperand(operand string) PushTarget {
	if operand == "" {
		return PushTarget{kind: pushTargetInvalid}
	}
	return PushTarget{kind: pushTargetOperand, operand: operand}
}

// PushRemote selects a pre-resolved [remote.Remote] value directly.
func PushRemote(rem remote.Remote) PushTarget {
	return PushTarget{kind: pushTargetRemote, rem: rem}
}

// IsZero reports whether t is the default zero-value [PushTarget].
func (t PushTarget) IsZero() bool {
	return t.kind == pushTargetDefault
}

// Valid reports whether t is a valid [PushTarget].
func (t PushTarget) Valid() bool {
	return t.kind <= pushTargetRemote
}

// PushOptions configures [Push] using plain scalar fields paired with
// [DefaultPushOptions].
type PushOptions struct {
	Config             ConfigReader
	Target             PushTarget
	ExplicitSpecs      []refspec.Spec
	DeleteRefs         []reference.Name
	PushDefault        PushDefaultPolicy
	AllBranches        bool
	AllTags            bool
	Mirror             bool
	FollowTags         PolicyMode
	Prune              bool
	Atomic             bool
	DryRun             bool
	Force              bool
	ForceIfIncludes    PolicyMode
	Leases             []remote.LeaseSpec
	SetUpstream        bool
	AutoSetupRemote    PolicyMode
	NoSignCert         bool
	NoVerifyHook       bool
	PrePush            PrePushHook
	SubmoduleMode      SubmodulePushPolicy
	SubmodulePusher    SubmodulePusher
	Dial               transport.DialOptions
	Peer               transport.Peer
	PeersByURL         map[string]transport.Peer
	Transfer           remote.PushTransferOptions
	ExpressionResolver remote.ExpressionResolver
	Tracking           revision.TrackingSource
	Validator          reference.Validator
	GlobCompiler       pattern.GlobCompiler
	Committer          object.Identity
	LockWaitBound      time.Duration
	Events             EventSink
}

// DefaultPushOptions returns standard [PushOptions] initialized with
// [transport.DefaultDialOptions] and [remote.DefaultPushTransferOptions].
func DefaultPushOptions() PushOptions {
	return PushOptions{
		Dial:     transport.DefaultDialOptions(),
		Transfer: remote.DefaultPushTransferOptions(),
	}
}

// URLPushReport pairs one push destination URL with its [remote.PushResult].
type URLPushReport struct {
	URL    string
	Result remote.PushResult
}

// PushResult summarizes the completed hook, remote push, tracking-config, and
// submodule phases of [Push].
type PushResult struct {
	Remote           string
	URLReports       []URLPushReport
	Outcomes         []remote.CandidateOutcome
	EditedConfigKeys []string
	ProposedTracking []settings.ProposedBranchTracking
	SubmodulePaths   []string
	Notices          []string
	Steps            []StepRecord
}

func normalizePushDefaultMode(m settings.PushDefaultMode) settings.PushDefaultMode {
	if !m.Valid() {
		return settings.PushDefaultSimple
	}
	return m
}

// Push resolves the target remote or URL, plans candidate updates, invokes the
// `pre-push` hook unless `NoVerifyHook` is true, transmits to each push URL,
// updates tracking references and optional upstream configuration, and returns
// structured outcomes.
func Push(ctx context.Context, target Target, opts PushOptions) (PushResult, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in Push is misuse")
	}
	if err := target.requireReadStores("Push"); err != nil {
		return PushResult{}, err
	}
	if !opts.PushDefault.Valid() {
		return PushResult{}, &InvalidOptionsError{Operation: "Push", Option: "PushDefault", Value: opts.PushDefault.String(), Reason: "unknown PushDefaultPolicy"}
	}
	if !opts.FollowTags.Valid() {
		return PushResult{}, &InvalidOptionsError{Operation: "Push", Option: "FollowTags", Value: opts.FollowTags.String(), Reason: "unknown PolicyMode"}
	}
	if !opts.ForceIfIncludes.Valid() {
		return PushResult{}, &InvalidOptionsError{Operation: "Push", Option: "ForceIfIncludes", Value: opts.ForceIfIncludes.String(), Reason: "unknown PolicyMode"}
	}
	if !opts.AutoSetupRemote.Valid() {
		return PushResult{}, &InvalidOptionsError{Operation: "Push", Option: "AutoSetupRemote", Value: opts.AutoSetupRemote.String(), Reason: "unknown PolicyMode"}
	}
	if !opts.Transfer.Cert.Mode.Valid() {
		return PushResult{}, &InvalidOptionsError{Operation: "Push", Option: "Transfer.Cert.Mode", Reason: "unknown PushCertSignMode"}
	}
	if opts.NoSignCert && opts.Transfer.Cert.Mode != transport.PushSignDisabled {
		return PushResult{}, &InvalidOptionsError{Operation: "Push", Option: "NoSignCert", Reason: "NoSignCert and Transfer.Cert.Mode are mutually exclusive"}
	}
	if !opts.SubmoduleMode.Valid() {
		return PushResult{}, &InvalidOptionsError{Operation: "Push", Option: "SubmoduleMode", Value: opts.SubmoduleMode.String(), Reason: "unknown SubmodulePushPolicy"}
	}
	if opts.Peer != nil && len(opts.PeersByURL) > 0 {
		return PushResult{}, &InvalidOptionsError{Operation: "Push", Option: "Peer", Reason: "Peer and PeersByURL are mutually exclusive"}
	}
	if !opts.Target.Valid() {
		return PushResult{}, &InvalidOptionsError{Operation: "Push", Option: "Target", Reason: "invalid PushTarget"}
	}
	if opts.LockWaitBound < 0 {
		return PushResult{}, &InvalidOptionsError{Operation: "Push", Option: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	for i, sp := range opts.ExplicitSpecs {
		if sp.Mode() != refspec.ModePush {
			return PushResult{}, &InvalidOptionsError{
				Operation: "Push",
				Option:    fmt.Sprintf("ExplicitSpecs[%d]", i),
				Reason:    "ExplicitSpecs must have ModePush",
			}
		}
	}
	effCfg := opts.Config
	if effCfg == nil {
		effCfg = target.cfg
	}
	var cfgStore ConfigStore
	if effCfg != nil {
		cfgStore, _ = effCfg.(ConfigStore)
	}
	if (opts.SetUpstream || opts.AutoSetupRemote == PolicyEnabled) && !opts.DryRun && effCfg != nil && cfgStore == nil {
		return PushResult{}, &object.CapabilityUnavailableError{
			Capability: "config-store",
			Subject:    "remotesync.Push",
		}
	}
	if m, ok := opts.SubmoduleMode.Mode(); ok && m != settings.SubmodulePushNo && !hasSubmodulePusher(opts.SubmodulePusher) {
		return PushResult{}, &object.CapabilityUnavailableError{
			Capability: "remotesync.SubmodulePusher",
			Subject:    "remotesync.Push",
		}
	}
	if err := ctx.Err(); err != nil {
		return PushResult{}, err
	}

	format := target.Format()
	targetHeadRef := target.HeadRef()
	objs := target.Objects()
	refs := target.References()
	refSrc := localRefSource("Push", refs)
	var refUpdater reference.Updater
	if up, ok := reference.UnwrapAs[reference.Updater](refs); ok {
		refUpdater = up
	}
	attachedBranchRef, attachedShort, hasAttached := currentAttachedBranch(ctx, refs, targetHeadRef)

	var destOperand string
	switch opts.Target.kind {
	case pushTargetRemote:
		destOperand = cmp.Or(opts.Target.rem.Name, "origin")
	case pushTargetOperand:
		destOperand = opts.Target.operand
	default:
		if effCfg != nil {
			var sErr error
			destOperand, sErr = effCfg.SelectDefaultRemote(ctx, attachedShort, true)
			if sErr != nil {
				return PushResult{}, sErr
			}
		} else {
			destOperand = "origin"
		}
	}

	var rem remote.Remote
	var srcKind settings.OperandSourceKind
	isDirectStruct := false
	if opts.Target.kind == pushTargetRemote {
		rem = opts.Target.rem
		rem.Name = cmp.Or(rem.Name, destOperand)
		isDirectStruct = true
	} else if effCfg != nil {
		var rErr error
		var opMeta resolvedOperandMeta
		rem, opMeta, rErr = resolveOperandToRemote(ctx, effCfg, destOperand, format)
		if rErr != nil {
			return PushResult{}, rErr
		}
		srcKind = opMeta.srcKind
	} else {
		rem = remote.Default()
		rem.Name = destOperand
		rem.PushURLs = []string{destOperand}
		srcKind = settings.OperandDirectURL
	}

	pushCfg := settings.PushConfigSnapshot{
		UseBitmaps: true,
	}
	if effCfg != nil {
		var pErr error
		pushCfg, pErr = effCfg.ResolvePushConfig(ctx, rem.Name, format)
		if pErr != nil {
			return PushResult{}, pErr
		}
	}

	if len(rem.NegotiationRestrict) == 0 && len(pushCfg.NegotiationRestrict) > 0 {
		rem.NegotiationRestrict = slices.Clone(pushCfg.NegotiationRestrict)
	}
	if len(rem.NegotiationInclude) == 0 && len(pushCfg.NegotiationInclude) > 0 {
		rem.NegotiationInclude = slices.Clone(pushCfg.NegotiationInclude)
	}
	effSubMode := pushCfg.RecurseSubmodules
	if m, ok := opts.SubmoduleMode.Mode(); ok {
		effSubMode = m
	}
	if effSubMode != settings.SubmodulePushNo && !hasSubmodulePusher(opts.SubmodulePusher) {
		return PushResult{}, &object.CapabilityUnavailableError{
			Capability: "remotesync.SubmodulePusher",
			Subject:    "remotesync.Push",
		}
	}

	pushURLs := remote.EffectivePushURLs(rem)
	if len(pushURLs) == 0 {
		pushURLs = []string{destOperand}
	}

	res := PushResult{
		Remote: rem.Name,
	}

	if effSubMode == settings.SubmodulePushOnly {
		if hasSubmodulePusher(opts.SubmodulePusher) {
			subPaths, sErr := opts.SubmodulePusher.PushSubmodules(ctx, SubmodulePushInput{
				Mode:       settings.SubmodulePushOnly,
				DryRun:     opts.DryRun,
				RemoteName: rem.Name,
			})
			res.SubmodulePaths = subPaths
			if sErr != nil {
				res.Steps = append(res.Steps, StepRecord{Phase: "submodules", Target: rem.Name, Status: StepFailed, Detail: sErr.Error()})
				return res, sErr
			}
			res.Steps = append(res.Steps, StepRecord{Phase: "submodules", Target: rem.Name, Status: StepCompleted})
		}
		return res, nil
	}

	buildPushOpts := func(targetURL string) remote.PushOptions {
		po := remote.DefaultPushOptions()
		po.Format = format
		po.HeadRef = targetHeadRef
		po.Remote = rem
		po.RemoteURL = targetURL
		if p, ok := opts.PeersByURL[targetURL]; ok && p != nil {
			po.Peer = p
		} else if len(pushURLs) == 1 && opts.Peer != nil {
			po.Peer = opts.Peer
		}
		po.Dial = opts.Dial
		po.Transfer = opts.Transfer
		if opts.Transfer.PushOptions == nil && len(pushCfg.PushOptions) > 0 {
			po.Transfer.PushOptions = slices.Clone(pushCfg.PushOptions)
		}
		if effCfg != nil && !pushCfg.UseBitmaps {
			po.Transfer.DisableBitmaps = true
		}
		po.Transfer.Negotiate = po.Transfer.Negotiate || pushCfg.Negotiate
		switch {
		case opts.NoSignCert:
			po.Transfer.Cert.Mode = transport.PushSignDisabled
		case opts.Transfer.Cert.Mode != transport.PushSignDisabled:
			po.Transfer.Cert.Mode = opts.Transfer.Cert.Mode
		case effCfg != nil:
			po.Transfer.Cert.Mode = pushCfg.SignMode
		}
		po.Objects = objs
		po.LocalReferences = refSrc
		po.Updater = refUpdater
		if rl, ok := reference.UnwrapAs[reflog.Reader](refs); ok {
			po.Reflogs = rl
		}
		po.Validator = opts.Validator
		if sh, ok := object.UnwrapAs[shallow.Source](objs); ok {
			po.Shallow = sh
		}
		if ga, ok := object.UnwrapAs[revision.GraphAccelerator](objs); ok {
			po.GraphAccelerator = ga
		}
		po.ExpressionResolver = opts.ExpressionResolver
		po.Tracking = opts.Tracking
		po.CurrentBranch = opt.FromCond(attachedBranchRef, hasAttached)
		po.GlobCompiler = opts.GlobCompiler
		if m, ok := opts.PushDefault.Mode(); ok {
			po.PushDefault = m
		} else {
			po.PushDefault = normalizePushDefaultMode(pushCfg.PushDefault)
		}
		po.AutoSetupRemote = opts.AutoSetupRemote.Resolve(pushCfg.AutoSetupRemote)
		po.ExplicitSpecs = slices.Clone(opts.ExplicitSpecs)
		po.DeleteRefs = slices.Clone(opts.DeleteRefs)
		po.AllBranches = opts.AllBranches
		po.AllTags = opts.AllTags
		po.Mirror = opts.Mirror
		po.FollowTags = opts.FollowTags.Resolve(pushCfg.FollowTags)
		po.Prune = opts.Prune
		po.Atomic = opts.Atomic
		po.DryRun = opts.DryRun
		po.Force = opts.Force
		po.ForceIfIncludes = opts.ForceIfIncludes.Resolve(pushCfg.ForceIfIncludes)
		po.Leases = slices.Clone(opts.Leases)
		po.Committer = opts.Committer
		return po
	}

	needPreSendPhase := (!opts.NoVerifyHook && hasPrePushHook(opts.PrePush)) ||
		(effSubMode != settings.SubmodulePushNo && hasSubmodulePusher(opts.SubmodulePusher))

	runSingleURL := func(u string) error {
		po := buildPushOpts(u)
		po.Events = adaptTransportEvents(ctx, "Push", "plan", rem.Name, opts.Events, &res.Notices)

		if po.Peer == nil && u != "" {
			dOpts := po.Dial
			if dOpts.Origin.Kind == "" && rem.Origin.Kind != "" {
				dOpts.Origin = rem.Origin
			}
			if dOpts.Events == nil {
				dOpts.Events = po.Events
			}
			opened, dErr := transport.Dial(ctx, u, dOpts)
			if dErr != nil {
				res.Steps = append(res.Steps, StepRecord{Phase: "push", Target: u, Status: StepFailed, Detail: dErr.Error()})
				return dErr
			}
			defer func() {
				_ = opened.Close()
			}()
			po.Peer = opened
		}

		plan, pErr := remote.PlanPush(ctx, po)
		if pErr != nil {
			res.URLReports = append(res.URLReports, URLPushReport{URL: u, Result: remote.PushResult{Plan: plan}})
			res.Steps = append(res.Steps, StepRecord{Phase: "plan", Target: u, Status: StepFailed, Detail: pErr.Error()})
			return pErr
		}

		if needPreSendPhase {
			var lines []PrePushLine
			for _, c := range plan.Candidates {
				if c.Kind == remote.ChangeUnchanged || c.Kind == remote.ChangeRefused {
					continue
				}
				locRef := c.SourceName
				if c.Delete {
					locRef = "(delete)"
				}
				lines = append(lines, PrePushLine{
					LocalRef:  locRef,
					LocalID:   c.SourceID,
					RemoteRef: c.Destination,
					RemoteID:  c.OldID,
				})
			}

			if effSubMode != settings.SubmodulePushNo && hasSubmodulePusher(opts.SubmodulePusher) && len(lines) > 0 {
				subPaths, sErr := opts.SubmodulePusher.PushSubmodules(ctx, SubmodulePushInput{
					Mode:       effSubMode,
					DryRun:     opts.DryRun,
					Updates:    lines,
					RemoteName: rem.Name,
				})
				res.SubmodulePaths = append(res.SubmodulePaths, subPaths...)
				if sErr != nil {
					res.Steps = append(res.Steps, StepRecord{Phase: "submodules", Target: u, Status: StepFailed, Detail: sErr.Error()})
					return sErr
				}
				res.Steps = append(res.Steps, StepRecord{Phase: "submodules", Target: u, Status: StepCompleted})
			}

			if !opts.NoVerifyHook && hasPrePushHook(opts.PrePush) {
				hookArgName := rem.Name
				if (!isDirectStruct && srcKind == settings.OperandDirectURL) || hookArgName == "" {
					hookArgName = u
				}
				allowed, msg, hErr := opts.PrePush.RunPrePush(ctx, PrePushInput{
					RemoteName: hookArgName,
					RemoteURL:  u,
					Format:     plan.Format,
					Updates:    lines,
				})
				if hErr != nil {
					res.Steps = append(res.Steps, StepRecord{Phase: "pre-push-hook", Target: u, Status: StepFailed, Detail: hErr.Error()})
					return hErr
				}
				if !allowed {
					refusal := &PreconditionFailedError{
						Operation: "Push",
						Check:     "pre-push-hook",
						Subject:   u,
						Observed:  msg,
						Reason:    cmp.Or(msg, "pre-push hook refused push"),
					}
					res.Steps = append(res.Steps, StepRecord{Phase: "pre-push-hook", Target: u, Status: StepFailed, Detail: refusal.Error()})
					return refusal
				}
				res.Steps = append(res.Steps, StepRecord{Phase: "pre-push-hook", Target: u, Status: StepCompleted})
			}
		}

		po.Events = adaptTransportEvents(ctx, "Push", "push", rem.Name, opts.Events, &res.Notices)
		pRes, aErr := remote.ApplyPushPlan(ctx, plan, po)
		res.URLReports = append(res.URLReports, URLPushReport{URL: u, Result: pRes})
		res.Outcomes = append(res.Outcomes, pRes.Outcomes...)
		if aErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "push", Target: u, Status: StepFailed, Detail: aErr.Error()})
			return aErr
		}
		res.Steps = append(res.Steps, StepRecord{Phase: "push", Target: u, Status: StepCompleted})

		// Compute and optionally persist proposed upstream tracking configuration
		// edits.
		proposed := slices.Clone(pRes.Plan.ProposedTracking)
		if opts.SetUpstream && len(proposed) == 0 {
			for _, oc := range pRes.Outcomes {
				eligible := oc.State == remote.CandidateApplied || (opts.DryRun && oc.State == remote.CandidateNotApplied && oc.Kind != remote.ChangeRefused)
				if eligible && strings.HasPrefix(oc.Source, "refs/heads/") && strings.HasPrefix(oc.Destination.String(), "refs/heads/") {
					locBr, bErr := reference.NewName(oc.Source)
					if bErr == nil {
						proposed = append(proposed, remote.ProposedUpstreamTracking{
							Branch: locBr,
							Remote: rem.Name,
							Merge:  oc.Destination,
						})
					}
				}
			}
		}
		if len(proposed) > 0 {
			startIdx := len(res.ProposedTracking)
			for _, pt := range proposed {
				shortBr := strings.TrimPrefix(pt.Branch.String(), "refs/heads/")
				remVal := pt.Remote
				if (!isDirectStruct && srcKind == settings.OperandDirectURL) || remVal == "" {
					remVal = u
				}
				res.ProposedTracking = append(res.ProposedTracking, settings.ProposedBranchTracking{
					Branch:    shortBr,
					Remote:    remVal,
					MergeRefs: []reference.Name{pt.Merge},
					Applied:   false,
				})
			}
			if !opts.DryRun && effCfg != nil && cfgStore == nil {
				cErr := &object.CapabilityUnavailableError{
					Capability: "config-store",
					Subject:    "remotesync.Push",
				}
				res.Steps = append(res.Steps, StepRecord{Phase: "tracking-config", Target: u, Status: StepFailed, Detail: cErr.Error()})
				return cErr
			}
			if !opts.DryRun && cfgStore != nil {
				for i, pt := range proposed {
					entry := &res.ProposedTracking[startIdx+i]
					if uErr := cfgStore.SetBranchUpstreamConfig(ctx, settings.SetBranchUpstreamRequest{
						Branch:     entry.Branch,
						RemoteName: entry.Remote,
						MergeRef:   pt.Merge,
						WaitBound:  opts.LockWaitBound,
					}); uErr != nil {
						res.Steps = append(res.Steps, StepRecord{Phase: "tracking-config", Target: entry.Branch, Status: StepFailed, Detail: uErr.Error()})
						return uErr
					}
					entry.Applied = true
					res.EditedConfigKeys = append(res.EditedConfigKeys, fmt.Sprintf("branch.%s.remote", entry.Branch), fmt.Sprintf("branch.%s.merge", entry.Branch))
				}
				res.Steps = append(res.Steps, StepRecord{Phase: "tracking-config", Target: u, Status: StepCompleted})
			}
		}
		return nil
	}

	var urlErrors []error
	for _, u := range pushURLs {
		if uErr := runSingleURL(u); uErr != nil {
			urlErrors = append(urlErrors, uErr)
			if ctx.Err() != nil {
				break
			}
		}
	}
	if len(urlErrors) > 0 {
		return res, errors.Join(urlErrors...)
	}

	return res, nil
}
