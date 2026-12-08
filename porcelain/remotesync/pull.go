package remotesync

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

// SubmodulePullUpdater updates populated submodules after pull integration.
type SubmodulePullUpdater interface {
	UpdateSubmodulesAfterPull(ctx context.Context, rebaseMode bool) (updatedPaths []string, err error)
}

// SubmodulePullUpdaterFunc adapts a function to [SubmodulePullUpdater].
type SubmodulePullUpdaterFunc func(ctx context.Context, rebaseMode bool) ([]string, error)

// UpdateSubmodulesAfterPull invokes f when non-nil.
func (f SubmodulePullUpdaterFunc) UpdateSubmodulesAfterPull(ctx context.Context, rebaseMode bool) ([]string, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in SubmodulePullUpdaterFunc.UpdateSubmodulesAfterPull is misuse")
	}
	if f == nil {
		return nil, nil
	}
	return f(ctx, rebaseMode)
}

func hasSubmodulePullUpdater(u SubmodulePullUpdater) bool {
	if u == nil {
		return false
	}
	if fn, ok := u.(SubmodulePullUpdaterFunc); ok && fn == nil {
		return false
	}
	return true
}

// PullRebasePolicy selects an optional per-operation rebase policy override for
// [Pull] (`0` = defer to configuration; 1-based constants = explicit modes).
type PullRebasePolicy uint8

const (
	// PullRebaseDefer defers rebase policy selection to configuration.
	PullRebaseDefer PullRebasePolicy = iota
	// PullRebaseFalse integrates fetched commits via merge rather than rebase.
	PullRebaseFalse
	// PullRebaseTrue rebases local commits onto the fetched upstream commit.
	PullRebaseTrue
	// PullRebaseMerges rebases local commits while preserving local merge topology.
	PullRebaseMerges
	// PullRebaseInteractive selects interactive rebase integration.
	PullRebaseInteractive
)

// Valid reports whether p is a defined [PullRebasePolicy].
func (p PullRebasePolicy) Valid() bool {
	return p <= PullRebaseInteractive
}

// String returns `"default"`, `"false"`, `"true"`, `"merges"`, or
// `"interactive"`.
func (p PullRebasePolicy) String() string {
	switch p {
	case PullRebaseDefer:
		return "default"
	case PullRebaseFalse:
		return "false"
	case PullRebaseTrue:
		return "true"
	case PullRebaseMerges:
		return "merges"
	case PullRebaseInteractive:
		return "interactive"
	default:
		return fmt.Sprintf("pull-rebase-policy(%d)", uint8(p))
	}
}

// Mode returns the explicit [settings.PullRebaseMode] and true when p is
// non-zero, or `settings.PullRebaseFalse, false` when p is [PullRebaseDefer].
func (p PullRebasePolicy) Mode() (settings.PullRebaseMode, bool) {
	switch p {
	case PullRebaseFalse:
		return settings.PullRebaseFalse, true
	case PullRebaseTrue:
		return settings.PullRebaseTrue, true
	case PullRebaseMerges:
		return settings.PullRebaseMerges, true
	case PullRebaseInteractive:
		return settings.PullRebaseInteractive, true
	default:
		return settings.PullRebaseFalse, false
	}
}

// PullRebasePolicyFromMode converts a [settings.PullRebaseMode] to its explicit
// [PullRebasePolicy] counterpart.
func PullRebasePolicyFromMode(m settings.PullRebaseMode) PullRebasePolicy {
	switch m {
	case settings.PullRebaseFalse:
		return PullRebaseFalse
	case settings.PullRebaseTrue:
		return PullRebaseTrue
	case settings.PullRebaseMerges:
		return PullRebaseMerges
	case settings.PullRebaseInteractive:
		return PullRebaseInteractive
	default:
		return PullRebasePolicy(uint8(m) + uint8(PullRebaseInteractive) + 1)
	}
}

// PullFastForwardPolicy selects an optional per-operation fast-forward policy
// override for [Pull] (`0` = defer to configuration; 1-based constants =
// explicit modes).
type PullFastForwardPolicy uint8

const (
	// PullFFDefer defers fast-forward policy selection to configuration.
	PullFFDefer PullFastForwardPolicy = iota
	// PullFFAllow fast-forwards when possible and otherwise creates a merge commit.
	PullFFAllow
	// PullFFOnly requires integration to succeed as a fast-forward.
	PullFFOnly
	// PullFFNo creates a merge commit even when a fast-forward is possible.
	PullFFNo
)

// Valid reports whether p is a defined [PullFastForwardPolicy].
func (p PullFastForwardPolicy) Valid() bool {
	return p <= PullFFNo
}

// String returns `"default"`, `"allow"`, `"only"`, or `"no"`.
func (p PullFastForwardPolicy) String() string {
	switch p {
	case PullFFDefer:
		return "default"
	case PullFFAllow:
		return "allow"
	case PullFFOnly:
		return "only"
	case PullFFNo:
		return "no"
	default:
		return fmt.Sprintf("pull-ff-policy(%d)", uint8(p))
	}
}

// Mode returns the explicit [worktree.FastForwardMode] and true when p is
// non-zero, or `worktree.FFAllow, false` when p is [PullFFDefer].
func (p PullFastForwardPolicy) Mode() (worktree.FastForwardMode, bool) {
	switch p {
	case PullFFAllow:
		return worktree.FFAllow, true
	case PullFFOnly:
		return worktree.FFOnly, true
	case PullFFNo:
		return worktree.FFNo, true
	default:
		return worktree.FFAllow, false
	}
}

func toWorktreeFastForwardMode(m settings.FastForwardMode) worktree.FastForwardMode {
	switch m {
	case settings.FFNo:
		return worktree.FFNo
	case settings.FFOnly:
		return worktree.FFOnly
	default:
		return worktree.FFAllow
	}
}

// PullFastForwardPolicyFromMode converts a [worktree.FastForwardMode] to its
// explicit [PullFastForwardPolicy] counterpart.
func PullFastForwardPolicyFromMode(m worktree.FastForwardMode) PullFastForwardPolicy {
	switch m {
	case worktree.FFAllow:
		return PullFFAllow
	case worktree.FFOnly:
		return PullFFOnly
	case worktree.FFNo:
		return PullFFNo
	default:
		return PullFastForwardPolicy(uint8(m) + uint8(PullFFNo) + 1)
	}
}

// PullOptions configures fetch-and-integrate [Pull] using plain scalar fields
// paired with [DefaultPullOptions].
type PullOptions struct {
	Config              ConfigReader
	Target              FetchTarget
	BranchRemote        string
	BranchMerge         reference.Name
	ExplicitSpecs       []refspec.Spec
	AppendFetchHead     bool
	WriteFetchHead      bool
	FetchHeadSink       FetchHeadSink
	Parallelism         int
	ParallelismHostCPUs bool
	HostCPUs            int
	Force               bool
	Refmap              []refspec.Spec
	ClearRefmap         bool
	SetUpstream         bool
	Transfer            remote.FetchTransferOptions
	Dial                transport.DialOptions
	Peer                transport.Peer
	PeersByRemote       map[string]transport.Peer
	GlobCompiler        pattern.GlobCompiler
	SparsePatternParser pattern.PathPatternParser
	SubmoduleMode       SubmoduleFetchMode
	SubmoduleFetcher    SubmoduleFetcher
	SubmoduleUpdater    SubmodulePullUpdater
	RebaseMode          PullRebasePolicy
	FastForward         PullFastForwardPolicy
	Autostash           PolicyMode
	Squash              bool
	Commit              PolicyMode
	AllowUnrelated      bool
	Strategies          []merge.Strategy
	StrategyOptions     []string
	LogCount            int
	DisableLog          bool
	VerifySignatures    PolicyMode
	SignatureVerifier   signature.Verifier
	Message             []byte
	PostMergeHook       worktree.PostMergeHook
	PreRebaseHook       merge.PreRebaseHook
	MergeBaseOptions    merge.CommitMergeOptions
	PrepareCommit       merge.PrepareCommitRequest
	Committer           object.Identity
	LockWaitBound       time.Duration
	Events              EventSink
}

// DefaultPullOptions returns standard [PullOptions] with `WriteFetchHead: true`,
// `HostCPUs: 1`, [transport.DefaultDialOptions],
// [remote.DefaultFetchTransferOptions], [merge.DefaultCommitMergeOptions], and
// [merge.DefaultPrepareCommitRequest].
func DefaultPullOptions() PullOptions {
	return PullOptions{
		WriteFetchHead:      true,
		HostCPUs:            1,
		Dial:                transport.DefaultDialOptions(),
		Transfer:            remote.DefaultFetchTransferOptions(),
		SparsePatternParser: wildmatch.PathPatternParser(wildmatch.DefaultPathPatternOptions()),
		MergeBaseOptions:    merge.DefaultCommitMergeOptions(),
		PrepareCommit:       merge.DefaultPrepareCommitRequest(),
	}
}

// PullIntegrationKind identifies how [Pull] integrated fetched candidates.
type PullIntegrationKind string

const (
	// PullIntegratedUpToDate indicates no integration was needed because HEAD already contains the fetched tips.
	PullIntegratedUpToDate PullIntegrationKind = "up-to-date"
	// PullIntegratedUnborn indicates an unborn HEAD was populated from the fetched candidate.
	PullIntegratedUnborn PullIntegrationKind = "unborn"
	// PullIntegratedMerge indicates fetched candidates were integrated via fast-forward or merge.
	PullIntegratedMerge PullIntegrationKind = "merge"
	// PullIntegratedSquash indicates fetched candidates were staged via squash merge.
	PullIntegratedSquash PullIntegrationKind = "squash"
	// PullIntegratedRebase indicates local commits were rebased onto the fetched upstream commit.
	PullIntegratedRebase PullIntegrationKind = "rebase"
)

// PullResult reports the retained [FetchResult], selected integration mode,
// candidate heads, and structured merge, squash, rebase, or unborn switch
// result of [Pull].
type PullResult struct {
	Fetch            *FetchResult
	ForMergeHeads    []transport.FetchHeadRecord
	IntegrationKind  PullIntegrationKind
	UpToDate         bool
	Stopped          bool
	Merge            *worktree.MergeResult
	Squash           *worktree.SquashMergeResult
	Rebase           *worktree.RebaseResult
	UnbornSwitch     *worktree.SwitchResult
	UpdatedSubmodule []string
	Notices          []string
	Steps            []StepRecord
}

// ResolveMergeStrategy resolves a built-in Git merge strategy name ("ort",
// "recursive", "resolve", "octopus", "ours", "subtree") into its typed
// [merge.Strategy] implementation, returning [*InvalidOptionsError] for unknown
// names.
func ResolveMergeStrategy(name string) (merge.Strategy, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "ort":
		return merge.OrtStrategy(), nil
	case "recursive":
		return merge.OrtStrategy("recursive"), nil
	case "resolve":
		return merge.ResolveStrategy(), nil
	case "octopus":
		return merge.OctopusStrategy(), nil
	case "ours":
		return merge.OursStrategy(), nil
	case "subtree":
		return merge.SubtreeStrategy(), nil
	default:
		return nil, &InvalidOptionsError{
			Operation: "ResolveMergeStrategy",
			Option:    "Strategy",
			Value:     name,
			Reason:    fmt.Sprintf("unknown merge strategy %q", name),
		}
	}
}

// ResolveMergeStrategies resolves an ordered list of built-in Git merge
// strategy names into typed [merge.Strategy] values.
func ResolveMergeStrategies(names ...string) ([]merge.Strategy, error) {
	if len(names) == 0 {
		return nil, nil
	}
	out := make([]merge.Strategy, 0, len(names))
	for _, name := range names {
		st, err := ResolveMergeStrategy(name)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// Pull validates pre-fetch worktree admission, runs [Fetch] and publishes
// `FETCH_HEAD`, selects `for-merge` candidates, and integrates via unborn
// switch, fast-forward/merge, squash merge, or rebase.
func Pull(ctx context.Context, target Target, opts PullOptions) (PullResult, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in Pull is misuse")
	}
	if err := target.requireReadStores("Pull"); err != nil {
		return PullResult{}, err
	}
	if target.wt == nil {
		return PullResult{}, &InvalidOptionsError{
			Operation: "Pull",
			Option:    "Target.Worktree",
			Reason:    "Pull requires a Target with an attached Worktree",
		}
	}
	if !opts.RebaseMode.Valid() {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "RebaseMode", Value: opts.RebaseMode.String(), Reason: "unknown PullRebasePolicy"}
	}
	if opts.RebaseMode == PullRebaseInteractive {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "RebaseMode", Value: opts.RebaseMode.String(), Reason: "interactive rebase is not supported in programmatic Pull"}
	}
	if !opts.FastForward.Valid() {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "FastForward", Value: opts.FastForward.String(), Reason: "unknown PullFastForwardPolicy"}
	}
	if !opts.Autostash.Valid() {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "Autostash", Value: opts.Autostash.String(), Reason: "unknown PolicyMode"}
	}
	if !opts.Commit.Valid() {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "Commit", Value: opts.Commit.String(), Reason: "unknown PolicyMode"}
	}
	if opts.LogCount < 0 {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "LogCount", Value: fmt.Sprintf("%d", opts.LogCount), Reason: "LogCount must be non-negative"}
	}
	if opts.DisableLog && opts.LogCount > 0 {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "DisableLog", Reason: "DisableLog and positive LogCount are mutually exclusive"}
	}
	if !opts.VerifySignatures.Valid() {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "VerifySignatures", Value: opts.VerifySignatures.String(), Reason: "unknown PolicyMode"}
	}
	if opts.VerifySignatures == PolicyEnabled && opts.SignatureVerifier == nil {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "SignatureVerifier", Reason: "VerifySignatures requires a non-nil SignatureVerifier"}
	}
	if !opts.PrepareCommit.CleanupMode.Valid() {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "PrepareCommit.CleanupMode", Value: opts.PrepareCommit.CleanupMode.String(), Reason: "unknown CleanupMode"}
	}
	if !opts.SubmoduleMode.Valid() {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "SubmoduleMode", Value: opts.SubmoduleMode.String(), Reason: "unknown SubmoduleFetchMode"}
	}
	if opts.Parallelism < 0 {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "Parallelism", Value: fmt.Sprintf("%d", opts.Parallelism), Reason: "Parallelism must be non-negative"}
	}
	if opts.ParallelismHostCPUs && opts.Parallelism != 0 {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "ParallelismHostCPUs", Reason: "ParallelismHostCPUs and non-zero Parallelism are mutually exclusive"}
	}
	if opts.ClearRefmap && len(opts.Refmap) > 0 {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "ClearRefmap", Reason: "ClearRefmap and non-empty Refmap are mutually exclusive"}
	}
	for i, sp := range opts.ExplicitSpecs {
		if sp.Mode() != refspec.ModeFetch {
			return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: fmt.Sprintf("ExplicitSpecs[%d]", i), Reason: "ExplicitSpecs must have ModeFetch"}
		}
	}
	for i, sp := range opts.Refmap {
		if sp.Mode() != refspec.ModeFetch {
			return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: fmt.Sprintf("Refmap[%d]", i), Reason: "Refmap must have ModeFetch"}
		}
	}
	if opts.Peer != nil && len(opts.PeersByRemote) > 0 {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "Peer", Reason: "Peer and PeersByRemote are mutually exclusive"}
	}
	if !opts.Target.Valid() {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "Target", Reason: "invalid FetchTarget"}
	}
	if opts.Target.kind == fetchTargetTargets || opts.Target.kind == fetchTargetRemotes {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "Target", Reason: "Pull supports single-remote targets or FetchAll, not multi-remote target lists"}
	}
	if opts.Target.kind == fetchTargetAll && len(opts.ExplicitSpecs) > 0 {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "Target", Reason: "FetchAll cannot be combined with ExplicitSpecs"}
	}
	if opts.LockWaitBound < 0 {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	if fn, ok := opts.SparsePatternParser.(pattern.PathPatternParserFunc); ok && fn == nil {
		return PullResult{}, &InvalidOptionsError{Operation: "Pull", Option: "SparsePatternParser", Reason: "typed-nil PathPatternParserFunc"}
	}
	effCfg := opts.Config
	if effCfg == nil {
		effCfg = target.cfg
	}
	var cfgStore ConfigStore
	if effCfg != nil {
		cfgStore, _ = effCfg.(ConfigStore)
	}
	if opts.SetUpstream && effCfg != nil && cfgStore == nil {
		return PullResult{}, &object.CapabilityUnavailableError{
			Capability: "config-store",
			Subject:    "remotesync.Pull",
		}
	}
	if opts.SubmoduleMode == SubmoduleFetchYes || opts.SubmoduleMode == SubmoduleFetchOnDemand {
		if !hasSubmoduleFetcher(opts.SubmoduleFetcher) {
			return PullResult{}, &object.CapabilityUnavailableError{
				Capability: "remotesync.SubmoduleFetcher",
				Subject:    "remotesync.Pull",
			}
		}
		if !hasSubmodulePullUpdater(opts.SubmoduleUpdater) {
			return PullResult{}, &object.CapabilityUnavailableError{
				Capability: "remotesync.SubmodulePullUpdater",
				Subject:    "remotesync.Pull",
			}
		}
	}
	if _, err := target.requireObjPersister("Pull"); err != nil {
		return PullResult{}, err
	}
	refs, err := target.requireRefStore("Pull")
	if err != nil {
		return PullResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return PullResult{}, err
	}

	wt := target.Worktree()
	objs := target.Objects()
	rawRefs := reference.RawView(refs)
	if rawRefs == nil {
		rawRefs = refs
	}

	// Pre-fetch admission:
	idx, err := wt.Index(ctx)
	if err != nil {
		return PullResult{}, err
	}
	if idx.HasConflicts() {
		return PullResult{}, &PreconditionFailedError{
			Operation: "Pull",
			Check:     "unmerged-index",
			Reason:    "pull is not possible because you have unmerged files",
		}
	}
	opState, err := wt.OperationState(ctx)
	if err != nil {
		return PullResult{}, err
	}
	if slices.Contains(opState.Kinds, worktree.OpMerge) {
		return PullResult{}, &PreconditionFailedError{
			Operation: "Pull",
			Check:     "merge-head-present",
			Reason:    "you have not concluded your merge (MERGE_HEAD exists)",
		}
	}
	if _, mErr := rawRefs.Lookup(ctx, reference.MustNewName("MERGE_HEAD")); mErr == nil {
		return PullResult{}, &PreconditionFailedError{
			Operation: "Pull",
			Check:     "merge-head-present",
			Subject:   "MERGE_HEAD",
			Reason:    "you have not concluded your merge (MERGE_HEAD exists)",
		}
	}

	targetHeadRef := target.HeadRef()
	attachedRef, attachedShort, hasAttached := currentAttachedBranch(ctx, refs, targetHeadRef)
	headResolved, hResErr := reference.Resolve(ctx, rawRefs, targetHeadRef)
	if hResErr != nil && !errors.Is(hResErr, reference.ErrNotExist) {
		return PullResult{}, hResErr
	}
	headUnborn := hResErr != nil || headResolved.Unborn || headResolved.ID.IsAbsent()

	// Resolve configuration.
	var (
		pullCfg settings.PullConfigSnapshot
		trSnap  settings.BranchTrackingMapSnapshot
	)
	if effCfg != nil {
		var cErr error
		pullCfg, cErr = effCfg.ResolvePullConfig(ctx, attachedShort)
		if cErr != nil {
			return PullResult{}, cErr
		}
		trSnap, cErr = effCfg.ResolveBranchTracking(ctx)
		if cErr != nil {
			return PullResult{}, cErr
		}
	}
	wantSubmoduleUpdate := opts.SubmoduleMode == SubmoduleFetchYes ||
		opts.SubmoduleMode == SubmoduleFetchOnDemand ||
		(opts.SubmoduleMode == SubmoduleFetchDefault && pullCfg.RecurseSubmodules)
	if wantSubmoduleUpdate {
		if !hasSubmoduleFetcher(opts.SubmoduleFetcher) {
			return PullResult{}, &object.CapabilityUnavailableError{
				Capability: "remotesync.SubmoduleFetcher",
				Subject:    "remotesync.Pull",
			}
		}
		if !hasSubmodulePullUpdater(opts.SubmoduleUpdater) {
			return PullResult{}, &object.CapabilityUnavailableError{
				Capability: "remotesync.SubmodulePullUpdater",
				Subject:    "remotesync.Pull",
			}
		}
	}

	hasExplicitRebase := opts.RebaseMode != PullRebaseDefer
	effRebase := settings.PullRebaseFalse
	hasResolvedRebase := hasExplicitRebase || pullCfg.HasRebaseMode
	if m, ok := opts.RebaseMode.Mode(); ok {
		effRebase = m
	} else if pullCfg.HasRebaseMode {
		if pullCfg.RebaseMode == settings.PullRebaseInteractive {
			return PullResult{}, &InvalidOptionsError{
				Operation: "Pull",
				Option:    "pull.rebase",
				Value:     pullCfg.RebaseMode.String(),
				Reason:    "interactive rebase is not supported in programmatic Pull",
			}
		}
		effRebase = pullCfg.RebaseMode
	}

	hasExplicitFF := opts.FastForward != PullFFDefer
	hasResolvedPullFF := hasExplicitFF || pullCfg.HasPullFastForward
	pullLevelFF := worktree.FFAllow
	hasPullLevelFF := false
	if m, ok := opts.FastForward.Mode(); ok {
		pullLevelFF = m
		hasPullLevelFF = true
	} else if pullCfg.HasPullFastForward {
		pullLevelFF = toWorktreeFastForwardMode(pullCfg.PullFastForward)
		hasPullLevelFF = true
	}

	effSquash := opts.Squash
	if !effSquash && pullCfg.HasSquash {
		effSquash = pullCfg.Squash
	}
	effHasCommit := opts.Commit != PolicyDefault
	effCommit := opts.Commit.Resolve(true)
	if !effHasCommit && pullCfg.HasCommit {
		effHasCommit = true
		effCommit = pullCfg.Commit
	}
	effAllowUnrelated := opts.AllowUnrelated || pullCfg.AllowUnrelated
	effSignoff := opts.PrepareCommit.Signoff || (pullCfg.HasSignoff && pullCfg.Signoff)
	effNoVerify := opts.PrepareCommit.NoVerify || (pullCfg.HasNoVerify && pullCfg.NoVerify)
	effStrategyOpts := slices.Clone(opts.StrategyOptions)
	if len(effStrategyOpts) == 0 && len(pullCfg.BranchStrategyOptions) > 0 {
		effStrategyOpts = slices.Clone(pullCfg.BranchStrategyOptions)
	}

	// - Explicit `--ff-only` takes precedence over rebase.
	// - Explicit rebase choice (including explicit `PullRebaseFalse`) overrides a configured `pull.ff=only`.
	// - Configured `pull.ff=only` overrides configured rebase when no explicit rebase choice was given.
	useRebase := effRebase != settings.PullRebaseFalse
	if opts.FastForward == PullFFOnly {
		useRebase = false
	} else if hasExplicitRebase && !hasExplicitFF && hasPullLevelFF && pullLevelFF == worktree.FFOnly {
		pullLevelFF = worktree.FFAllow
	} else if !hasExplicitRebase && hasPullLevelFF && pullLevelFF == worktree.FFOnly {
		useRebase = false
	}

	effMergeFF := worktree.FFAllow
	if hasPullLevelFF {
		effMergeFF = pullLevelFF
	} else if pullCfg.HasMergeFastForward {
		effMergeFF = toWorktreeFastForwardMode(pullCfg.MergeFastForward)
	}

	defAutostash := pullCfg.MergeAutostash
	if useRebase {
		defAutostash = pullCfg.RebaseAutostash
	}
	if pullCfg.HasAutostash {
		defAutostash = pullCfg.Autostash
	}
	effAutostash := opts.Autostash.Resolve(defAutostash)

	if headUnborn {
		if len(idx.Entries()) > 0 {
			return PullResult{}, &PreconditionFailedError{
				Operation: "Pull",
				Check:     "unborn-staged-content",
				Reason:    "cannot pull into unborn HEAD with staged index entries",
			}
		}
	} else if useRebase && !effAutostash {
		stOpts := worktree.DefaultStatusOptions()
		stOpts.Untracked = worktree.UntrackedNo
		stRep, stErr := wt.Status(ctx, stOpts)
		if stErr != nil {
			return PullResult{}, stErr
		}
		if len(stRep.Staged) > 0 || len(stRep.Unstaged) > 0 {
			return PullResult{}, &PreconditionFailedError{
				Operation: "Pull",
				Check:     "rebase-dirty-worktree",
				Reason:    "cannot pull with rebase: unstaged or uncommitted changes exist without autostash",
			}
		}
	}

	// Capture upstream tracking reflog history before fetch for rebase fork-point.
	var preFetchUpstreamHistory []reflog.Entry
	currentBranchRemote := opts.BranchRemote
	var currentBranchMerges []string
	if !opts.BranchMerge.IsZero() {
		currentBranchMerges = []string{opts.BranchMerge.String()}
	}
	if hasAttached {
		if currentBranchRemote == "" && trSnap.BranchRemote != nil {
			currentBranchRemote = trSnap.BranchRemote[attachedShort]
		}
		if len(currentBranchMerges) == 0 && trSnap.BranchMerge != nil {
			for _, mr := range trSnap.BranchMerge[attachedShort] {
				currentBranchMerges = append(currentBranchMerges, mr.String())
			}
		}
	}
	if useRebase && currentBranchRemote != "" && len(currentBranchMerges) == 1 {
		if histR, ok := reference.UnwrapAs[reflog.Reader](refs); ok {
			shortMerge := strings.TrimPrefix(currentBranchMerges[0], "refs/heads/")
			if trRef, rErr := reference.NewName("refs/remotes/" + currentBranchRemote + "/" + shortMerge); rErr == nil {
				if entries, hErr := histR.History(ctx, trRef); hErr == nil {
					preFetchUpstreamHistory = entries
				}
			}
		}
	}

	// Build and run Fetch.
	fOpts := DefaultFetchOptions()
	fOpts.Config = effCfg
	fOpts.Target = opts.Target
	fOpts.ExplicitSpecs = slices.Clone(opts.ExplicitSpecs)
	if opts.Target.kind == fetchTargetOperand && len(fOpts.ExplicitSpecs) == 0 {
		// Check if operand is an anonymous URL (or unconfigured remote): if so, fetch HEAD as for-merge!
		isConfigured := false
		if effCfg != nil {
			isConfigured, _, _ = effCfg.HasConfiguredRemote(ctx, opts.Target.operand, target.Format())
		}
		if !isConfigured {
			sp, pErr := refspec.Parse("HEAD", refspec.ModeFetch, target.Format())
			if pErr == nil {
				fOpts.ExplicitSpecs = []refspec.Spec{sp}
			}
		}
	}
	fOpts.AppendFetchHead = opts.AppendFetchHead
	fOpts.WriteFetchHead = opts.WriteFetchHead
	fOpts.FetchHeadSink = opts.FetchHeadSink
	fOpts.Parallelism = opts.Parallelism
	fOpts.ParallelismHostCPUs = opts.ParallelismHostCPUs
	fOpts.HostCPUs = opts.HostCPUs
	fOpts.Force = opts.Force
	fOpts.Refmap = slices.Clone(opts.Refmap)
	fOpts.ClearRefmap = opts.ClearRefmap
	fOpts.SetUpstream = opts.SetUpstream
	fOpts.Transfer = opts.Transfer
	fOpts.Dial = opts.Dial
	fOpts.Peer = opts.Peer
	fOpts.PeersByRemote = opts.PeersByRemote
	fOpts.GlobCompiler = opts.GlobCompiler
	fOpts.SparsePatternParser = opts.SparsePatternParser
	fOpts.SubmoduleMode = opts.SubmoduleMode
	fOpts.SubmoduleFetcher = opts.SubmoduleFetcher
	fOpts.Committer = opts.Committer
	fOpts.HistoryPrefix = "pull"
	fOpts.LockWaitBound = opts.LockWaitBound
	fOpts.Events = opts.Events

	fRes, fErr := Fetch(ctx, target, fOpts)
	res := PullResult{
		Fetch:   &fRes,
		Notices: slices.Clone(fRes.Notices),
		Steps:   slices.Clone(fRes.Steps),
	}
	if fErr != nil {
		return res, fErr
	}

	// Select `for-merge` records.
	var forMerge []transport.FetchHeadRecord
	if opts.Target.kind == fetchTargetAll {
		// Under `--all`, supply `for-merge` records from the current branch's remote alone!
		wantRem := cmp.Or(currentBranchRemote, "origin")
		for _, rep := range fRes.Remotes {
			if rep.Remote != wantRem {
				continue
			}
			for _, rec := range rep.Result.Plan.FetchHead {
				if rec.ForMerge {
					forMerge = append(forMerge, rec)
				}
			}
		}
	} else {
		for _, rec := range fRes.FetchHeadRecords {
			if rec.ForMerge {
				forMerge = append(forMerge, rec)
			}
		}
	}
	// If configured fetch specs mapped `refs/heads/*:refs/remotes/R/*` without ExplicitSpecs,
	// `ForMerge` is marked by PlanFetch for `branch.<B>.merge` or remote HEAD when configured,
	// or we match `currentBranchMerges` if `forMerge` is empty and `currentBranchMerges` is set.
	if len(forMerge) == 0 && len(opts.ExplicitSpecs) == 0 && len(currentBranchMerges) > 0 {
		var explicitRemName string
		switch opts.Target.kind {
		case fetchTargetOperand:
			explicitRemName = opts.Target.operand
		case fetchTargetRemote:
			explicitRemName = opts.Target.rem.Name
		}
		wantRem := cmp.Or(explicitRemName, currentBranchRemote, "origin")
		if wantRem == currentBranchRemote || explicitRemName == "" {
			for _, wantMerge := range currentBranchMerges {
				shortWant := strings.TrimPrefix(wantMerge, "refs/heads/")
				for _, rec := range fRes.FetchHeadRecords {
					if rec.SourceName == wantMerge || rec.SourceName == "branch '"+shortWant+"'" || rec.SourceName == shortWant {
						cp := rec
						cp.ForMerge = true
						forMerge = append(forMerge, cp)
						break
					}
				}
			}
		}
	}
	res.ForMergeHeads = slices.Clone(forMerge)

	// Candidate count checks:
	if len(forMerge) == 0 {
		return res, &PreconditionFailedError{
			Operation: "Pull",
			Check:     "merge-candidates",
			Reason:    "no merge candidate found in fetched references",
		}
	}
	if headUnborn && len(forMerge) > 1 {
		return res, &PreconditionFailedError{
			Operation: "Pull",
			Check:     "unborn-multiple-heads",
			Observed:  fmt.Sprintf("%d candidates", len(forMerge)),
			Reason:    "cannot merge multiple branches into unborn HEAD",
		}
	}
	if (useRebase || (hasPullLevelFF && pullLevelFF == worktree.FFOnly)) && len(forMerge) > 1 {
		return res, &PreconditionFailedError{
			Operation: "Pull",
			Check:     "single-head-required",
			Observed:  fmt.Sprintf("%d candidates", len(forMerge)),
			Reason:    "cannot rebase or fast-forward-only onto multiple branches",
		}
	}

	effVerifySig := opts.VerifySignatures.Resolve(pullCfg.VerifySignatures)

	candidateCommits := make([]object.Commit, 0, len(forMerge))
	candidateIDs := make([]object.ID, 0, len(forMerge))
	candidateLabels := make([]string, 0, len(forMerge))
	for _, rec := range forMerge {
		cm, pErr := remote.PeelCommitInStore(ctx, objs, rec.ID)
		if pErr != nil {
			return res, pErr
		}
		if effVerifySig {
			if opts.SignatureVerifier == nil {
				return res, &InvalidOptionsError{
					Operation: "Pull",
					Option:    "SignatureVerifier",
					Reason:    "VerifySignatures requires a non-nil SignatureVerifier",
				}
			}
			verdict, vErr := signature.Verify(ctx, cm, opts.SignatureVerifier)
			if vErr != nil {
				return res, vErr
			}
			if !verdict.Signed || !verdict.Valid {
				return res, &PreconditionFailedError{
					Operation: "Pull",
					Check:     "verify-signatures",
					Subject:   cm.ID().String(),
					Reason:    fmt.Sprintf("commit %s does not have a valid trusted signature", cm.ID()),
				}
			}
		}
		candidateCommits = append(candidateCommits, cm)
		candidateIDs = append(candidateIDs, cm.ID())
		lbl := cmp.Or(rec.SourceName, cm.ID().String())
		candidateLabels = append(candidateLabels, lbl)
	}

	// Unborn `HEAD` integration:
	if headUnborn {
		swOpts := worktree.DefaultSwitchOptions()
		if hasAttached {
			swOpts.TargetBranch = attachedRef
			swOpts.TargetCommit = candidateIDs[0]
			swOpts.CreateBranch = true
			swOpts.DestinationSpelling = attachedShort
		} else {
			swOpts.Detach = true
			swOpts.TargetCommit = candidateIDs[0]
			swOpts.DestinationSpelling = candidateIDs[0].String()
		}
		swOpts.Committer = opt.FromCond(opts.Committer, hasCommitterIdentity(opts.Committer))
		swOpts.HistoryMessage = "initial pull"
		swOpts.Checkout.LockWaitBound = opts.LockWaitBound

		swRes, swErr := wt.Switch(ctx, swOpts)
		res.UnbornSwitch = &swRes
		res.IntegrationKind = PullIntegratedUnborn
		if swErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "integrate-unborn", Status: StepFailed, Detail: swErr.Error()})
			return res, swErr
		}
		res.Steps = append(res.Steps, StepRecord{Phase: "integrate-unborn", Status: StepCompleted})
		if wantSubmoduleUpdate {
			uPaths, uErr := opts.SubmoduleUpdater.UpdateSubmodulesAfterPull(ctx, false)
			res.UpdatedSubmodule = uPaths
			if uErr != nil {
				return res, uErr
			}
		}
		return res, nil
	}

	headCommit, err := remote.PeelCommitInStore(ctx, objs, headResolved.ID)
	if err != nil {
		return res, err
	}

	// Compute fast-forwardability and divergence.
	alreadyUpToDate := true
	for _, cc := range candidateCommits {
		anc, aErr := revision.IsAncestor(ctx, cc, headCommit)
		if aErr != nil {
			return res, aErr
		}
		if !anc.IsAncestor {
			alreadyUpToDate = false
			break
		}
	}
	canFF := false
	if len(candidateCommits) == 1 {
		anc, aErr := revision.IsAncestor(ctx, headCommit, candidateCommits[0])
		if aErr != nil {
			return res, aErr
		}
		canFF = anc.IsAncestor
	}
	divergent := !canFF && !alreadyUpToDate

	if hasPullLevelFF && pullLevelFF == worktree.FFOnly && divergent {
		return res, &PreconditionFailedError{
			Operation: "Pull",
			Check:     "fast-forward-only",
			Reason:    "not possible to fast-forward, aborting",
		}
	}
	if !hasResolvedPullFF && !hasResolvedRebase && !opts.Squash && divergent && effCfg != nil {
		return res, &PreconditionFailedError{
			Operation: "Pull",
			Check:     "divergent-branches",
			Reason:    "divergent branches require explicit rebase or fast-forward configuration",
		}
	}

	// Build strategy list:
	buildStrategies := func(numHeads int) ([]merge.Strategy, error) {
		if len(opts.Strategies) > 0 {
			return slices.Clone(opts.Strategies), nil
		}
		var names []string
		if len(pullCfg.BranchStrategies) > 0 {
			names = pullCfg.BranchStrategies
		}
		if len(names) == 0 {
			if numHeads > 1 {
				names = pullCfg.OctopusStrategies
				if len(names) == 0 {
					names = []string{"octopus"}
				}
			} else {
				names = pullCfg.TwoheadStrategies
				if len(names) == 0 {
					names = []string{"ort"}
				}
			}
		}
		return ResolveMergeStrategies(names...)
	}

	// Rebase integration:
	if useRebase && !canFF {
		if alreadyUpToDate {
			res.IntegrationKind = PullIntegratedUpToDate
			res.UpToDate = true
			res.Steps = append(res.Steps, StepRecord{Phase: "integrate", Status: StepCompleted, Detail: "up-to-date"})
			if wantSubmoduleUpdate {
				uPaths, uErr := opts.SubmoduleUpdater.UpdateSubmodulesAfterPull(ctx, true)
				res.UpdatedSubmodule = uPaths
				if uErr != nil {
					return res, uErr
				}
			}
			return res, nil
		}
		rbOpts := worktree.DefaultRebaseOptions()
		rbOpts.Upstream = candidateIDs[0]
		rbOpts.UpstreamLabel = candidateLabels[0]
		rbOpts.Onto = candidateIDs[0]
		rbOpts.OntoLabel = candidateLabels[0]
		if len(preFetchUpstreamHistory) > 0 {
			rbOpts.ForkPoint = true
			rbOpts.UpstreamHistory = preFetchUpstreamHistory
		}
		rbOpts.RebaseMerges = (effRebase == settings.PullRebaseMerges)
		rbOpts.Autostash = effAutostash
		if len(opts.Strategies) > 0 {
			rbOpts.Sequence.Strategy = opts.Strategies[0]
		} else if pullCfg.SequenceTwoheadStrategy != "" {
			st, sErr := ResolveMergeStrategy(pullCfg.SequenceTwoheadStrategy)
			if sErr != nil {
				return res, sErr
			}
			rbOpts.Sequence.Strategy = st
		}
		rbOpts.Sequence.Merge = opts.MergeBaseOptions
		if len(opts.StrategyOptions) > 0 {
			rbStratName := merge.StrategyNameOrt
			if rbOpts.Sequence.Strategy != nil {
				rbStratName = rbOpts.Sequence.Strategy.Name()
			}
			switch rbStratName {
			case "", merge.StrategyNameOrt, merge.StrategyNameRecursive, merge.StrategyNameSubtree, merge.StrategyNameResolve:
				ov, aErr := merge.ParseTreeStrategyOverrides(rbStratName, rbOpts.Sequence.Merge.StrategyOverrides, opts.StrategyOptions)
				if aErr != nil {
					return res, aErr
				}
				rbOpts.Sequence.Merge.StrategyOverrides = ov
			}
		}
		rbOpts.Sequence.Prepare = merge.ReplayCommitOptions{
			Author:            opts.PrepareCommit.Author,
			Committer:         opts.PrepareCommit.Committer,
			IdentityResolver:  opts.PrepareCommit.IdentityResolver,
			Clock:             opts.PrepareCommit.Clock,
			Cleanup:           opts.PrepareCommit.Cleanup,
			CleanupMode:       opts.PrepareCommit.CleanupMode,
			CommentPrefix:     opts.PrepareCommit.CommentPrefix,
			Signoff:           effSignoff,
			AllowEmptyMessage: opts.PrepareCommit.AllowEmptyMessage,
			Encoding:          opts.PrepareCommit.Encoding,
			RepairUTF8:        opts.PrepareCommit.RepairUTF8,
			ExtraHeaders:      slices.Clone(opts.PrepareCommit.ExtraHeaders),
			Signer:            opts.PrepareCommit.Signer,
			SignatureFormats:  slices.Clone(opts.PrepareCommit.SignatureFormats),
			Hooks:             opts.PrepareCommit.Hooks,
			ProgramPermission: opts.PrepareCommit.ProgramPermission,
			Events:            opts.PrepareCommit.Events,
		}
		if effSignoff || opts.PrepareCommit.Author != nil || opts.PrepareCommit.Signer != nil || len(opts.PrepareCommit.ExtraHeaders) > 0 {
			rbOpts.Sequence.AllowReuse = false
		}
		if effNoVerify {
			rbOpts.Sequence.Prepare.Hooks.SkipPreCommit = true
			rbOpts.Sequence.Prepare.Hooks.SkipCommitMsg = true
		}
		if hasCommitterIdentity(opts.Committer) {
			actor := merge.ActorFromIdentity(opts.Committer)
			if rbOpts.Sequence.Prepare.Committer == nil {
				rbOpts.Sequence.Prepare.Committer = actor
			}
			if rbOpts.Sequence.HistoryActor == nil {
				rbOpts.Sequence.HistoryActor = actor
			}
		}
		if !effNoVerify && opts.PreRebaseHook != nil {
			rbOpts.PreRebase = opts.PreRebaseHook
		}
		rbOpts.LockWaitBound = opts.LockWaitBound

		rbRes, rbErr := wt.Rebase(ctx, rbOpts)
		res.Rebase = &rbRes
		res.IntegrationKind = PullIntegratedRebase
		res.Stopped = rbRes.Stopped
		if rbErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "integrate-rebase", Status: StepFailed, Detail: rbErr.Error()})
			return res, rbErr
		}
		res.Steps = append(res.Steps, StepRecord{Phase: "integrate-rebase", Status: StepCompleted})
		if !rbRes.Stopped && wantSubmoduleUpdate {
			uPaths, uErr := opts.SubmoduleUpdater.UpdateSubmodulesAfterPull(ctx, true)
			res.UpdatedSubmodule = uPaths
			if uErr != nil {
				return res, uErr
			}
		}
		return res, nil
	}

	strategies, stErr := buildStrategies(len(candidateIDs))
	if stErr != nil {
		return res, stErr
	}

	applyMergeStrategyTokens := func(strats []merge.Strategy, dst *merge.CommitMergeOptions) error {
		if len(effStrategyOpts) == 0 {
			return nil
		}
		if len(strats) == 1 && strats[0] != nil && strats[0].Name() == merge.StrategyNameResolve {
			return &merge.InvalidMergeOptionsError{
				Option: "StrategyOptions",
				Value:  effStrategyOpts[0],
				Reason: "resolve strategy does not accept strategy-specific options",
			}
		}
		hasOrtLike := len(strats) == 0
		for _, s := range strats {
			if s == nil {
				continue
			}
			switch s.Name() {
			case "", merge.StrategyNameOrt, merge.StrategyNameRecursive, merge.StrategyNameSubtree, merge.StrategyNameResolve:
				hasOrtLike = true
			}
		}
		if hasOrtLike {
			ov, aErr := merge.ParseTreeStrategyOverrides(merge.StrategyNameOrt, dst.StrategyOverrides, effStrategyOpts)
			if aErr != nil {
				return aErr
			}
			dst.StrategyOverrides = ov
		}
		return nil
	}

	// Squash merge (including rebase fast-forward squash shortcut):
	if effSquash {
		sqOpts := worktree.DefaultSquashMergeOptions()
		sqOpts.Heads = candidateIDs
		sqOpts.HeadLabels = candidateLabels
		sqOpts.Strategies = strategies
		sqOpts.Merge = opts.MergeBaseOptions
		if aErr := applyMergeStrategyTokens(strategies, &sqOpts.Merge); aErr != nil {
			return res, aErr
		}
		sqOpts.AllowUnrelated = effAllowUnrelated
		sqOpts.Commit = !useRebase && effHasCommit && effCommit
		sqOpts.NoFF = !useRebase && effMergeFF == worktree.FFNo
		sqOpts.CleanupMode = opts.PrepareCommit.CleanupMode
		sqOpts.CommentPrefix = opts.PrepareCommit.CommentPrefix
		sqOpts.ProgramPermission = opts.PrepareCommit.ProgramPermission
		if !effNoVerify {
			sqOpts.PostMerge = opts.PostMergeHook
		}
		sqOpts.LockWaitBound = opts.LockWaitBound

		sqRes, sqErr := wt.SquashMerge(ctx, sqOpts)
		res.Squash = &sqRes
		res.IntegrationKind = PullIntegratedSquash
		res.UpToDate = sqRes.UpToDate
		res.Stopped = !sqRes.Clean
		if sqErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "integrate-squash", Status: StepFailed, Detail: sqErr.Error()})
			return res, sqErr
		}
		res.Steps = append(res.Steps, StepRecord{Phase: "integrate-squash", Status: StepCompleted})
		return res, nil
	}

	// Ordinary / fast-forward merge:
	mOpts := worktree.DefaultMergeOptions()
	mOpts.Heads = candidateIDs
	mOpts.HeadLabels = candidateLabels
	mOpts.PrimaryBranches = []reference.Name{
		reference.MustNewName("refs/heads/main"),
		reference.MustNewName("refs/heads/master"),
	}
	if useRebase && canFF {
		mOpts.FastForward = worktree.FFOnly
	} else {
		mOpts.FastForward = effMergeFF
		if effHasCommit && !effCommit {
			mOpts.NoCommit = true
		}
	}
	mOpts.Autostash = effAutostash
	mOpts.AllowUnrelated = effAllowUnrelated
	mOpts.Strategies = strategies
	mOpts.Merge = opts.MergeBaseOptions
	if aErr := applyMergeStrategyTokens(strategies, &mOpts.Merge); aErr != nil {
		return res, aErr
	}
	effLogCount := pullCfg.LogCount
	if opts.DisableLog {
		effLogCount = 0
	} else if opts.LogCount > 0 {
		effLogCount = opts.LogCount
	}
	mOpts.Prepare = opts.PrepareCommit
	mOpts.Prepare.ExtraHeaders = slices.Clone(opts.PrepareCommit.ExtraHeaders)
	mOpts.Prepare.SignatureFormats = slices.Clone(opts.PrepareCommit.SignatureFormats)
	if hasCommitterIdentity(opts.Committer) {
		actor := merge.ActorFromIdentity(opts.Committer)
		if mOpts.Prepare.Committer == nil {
			mOpts.Prepare.Committer = actor
		}
		if mOpts.Prepare.Author == nil {
			mOpts.Prepare.Author = actor
		}
	}
	if effSignoff {
		mOpts.Prepare.Signoff = true
	}
	if effNoVerify {
		mOpts.Prepare.NoVerify = true
	}
	if len(opts.Message) > 0 {
		mOpts.Prepare.Message = slices.Clone(opts.Message)
	} else if effLogCount > 0 && !canFF && !alreadyUpToDate {
		mOpts.Prepare.Message = buildMergeLogMessage(ctx, headCommit, candidateCommits, candidateLabels, effLogCount)
		if mOpts.Prepare.Provenance == "" {
			mOpts.Prepare.Provenance = merge.ProvenanceMerge
		}
	}
	mOpts.ReflogActionOverride = "pull"
	if !effNoVerify {
		mOpts.PostMerge = opts.PostMergeHook
	}
	mOpts.LockWaitBound = opts.LockWaitBound

	mRes, mErr := wt.Merge(ctx, mOpts)
	res.Merge = &mRes
	if mRes.UpToDate {
		res.IntegrationKind = PullIntegratedUpToDate
		res.UpToDate = true
	} else {
		res.IntegrationKind = PullIntegratedMerge
	}
	res.Stopped = mRes.Stopped
	if mErr != nil {
		res.Steps = append(res.Steps, StepRecord{Phase: "integrate-merge", Status: StepFailed, Detail: mErr.Error()})
		return res, mErr
	}
	res.Steps = append(res.Steps, StepRecord{Phase: "integrate-merge", Status: StepCompleted})
	if !mRes.Stopped && wantSubmoduleUpdate {
		uPaths, uErr := opts.SubmoduleUpdater.UpdateSubmodulesAfterPull(ctx, useRebase)
		res.UpdatedSubmodule = uPaths
		if uErr != nil {
			return res, uErr
		}
	}
	return res, nil
}

func buildMergeLogMessage(
	ctx context.Context,
	headCommit object.Commit,
	candidates []object.Commit,
	labels []string,
	limit int,
) []byte {
	var b strings.Builder
	if len(labels) == 1 {
		fmt.Fprintf(&b, "Merge %s\n", labels[0])
	} else {
		fmt.Fprintf(&b, "Merge %s\n", strings.Join(labels, "; "))
	}
	for i, cand := range candidates {
		entries, _, err := revision.Collect(ctx, revision.WalkDefinition{
			Starts:   []object.Commit{cand},
			Excludes: []object.Commit{headCommit},
		})
		if err != nil || len(entries) == 0 {
			continue
		}
		lbl := cand.ID().String()
		if i < len(labels) && labels[i] != "" {
			lbl = labels[i]
		}
		fmt.Fprintf(&b, "\n* %s:\n", lbl)
		shown := min(limit, len(entries))
		for j := range shown {
			msgCnt, mErr := entries[j].Commit.Message(ctx)
			if mErr != nil {
				continue
			}
			rc, oErr := msgCnt.Open(ctx)
			if oErr != nil {
				continue
			}
			var raw [512]byte
			n, rErr := io.ReadFull(rc, raw[:])
			cErr := rc.Close()
			if (rErr != nil && !errors.Is(rErr, io.EOF) && !errors.Is(rErr, io.ErrUnexpectedEOF)) || cErr != nil {
				continue
			}
			line := raw[:n]
			hasNewline := false
			if nl := strings.IndexByte(string(line), '\n'); nl >= 0 {
				line = line[:nl]
				hasNewline = true
			}
			if !hasNewline && n == len(raw) {
				for start := len(line) - 1; start >= 0 && len(line)-start < utf8.UTFMax; start-- {
					if utf8.RuneStart(line[start]) {
						if !utf8.FullRune(line[start:]) {
							line = line[:start]
						}
						break
					}
				}
			}
			subj := strings.TrimSpace(string(line))
			fmt.Fprintf(&b, "  %s\n", subj)
		}
		if len(entries) > shown {
			fmt.Fprintf(&b, "  ...\n")
		}
	}
	return []byte(b.String())
}
