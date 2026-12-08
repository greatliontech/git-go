package remotesync

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
)

// SubmoduleFetchMode selects submodule fetch recursion (`0` = defer to
// configuration, or explicit `no`, `on-demand`, or `yes`).
type SubmoduleFetchMode uint8

const (
	// SubmoduleFetchDefault defers submodule fetch recursion to configuration
	// (defaulting to `no` when unconfigured).
	SubmoduleFetchDefault SubmoduleFetchMode = iota
	// SubmoduleFetchNo explicitly disables submodule fetch recursion.
	SubmoduleFetchNo
	// SubmoduleFetchOnDemand fetches submodules whose recorded gitlinks changed.
	SubmoduleFetchOnDemand
	// SubmoduleFetchYes unconditionally fetches populated submodules.
	SubmoduleFetchYes
)

// Valid reports whether m is a defined [SubmoduleFetchMode].
func (m SubmoduleFetchMode) Valid() bool {
	return m <= SubmoduleFetchYes
}

// String returns `"default"`, `"no"`, `"on-demand"`, or `"yes"`.
func (m SubmoduleFetchMode) String() string {
	switch m {
	case SubmoduleFetchDefault:
		return "default"
	case SubmoduleFetchNo:
		return "no"
	case SubmoduleFetchOnDemand:
		return "on-demand"
	case SubmoduleFetchYes:
		return "yes"
	default:
		return fmt.Sprintf("submodule-fetch-mode(%d)", uint8(m))
	}
}

// SubmoduleFetchInput carries resolved submodule fetch recursion options to a
// [SubmoduleFetcher].
type SubmoduleFetchInput struct {
	Mode        SubmoduleFetchMode
	Parallelism int
	DryRun      bool
}

// SubmoduleFetcher performs optional submodule fetch recursion after parent
// fetch completion.
type SubmoduleFetcher interface {
	FetchSubmodules(ctx context.Context, input SubmoduleFetchInput) (fetchedPaths []string, err error)
}

// SubmoduleFetcherFunc adapts a function to [SubmoduleFetcher]. A nil
// SubmoduleFetcherFunc is a no-op.
type SubmoduleFetcherFunc func(ctx context.Context, input SubmoduleFetchInput) ([]string, error)

// FetchSubmodules invokes f when non-nil.
func (f SubmoduleFetcherFunc) FetchSubmodules(ctx context.Context, input SubmoduleFetchInput) ([]string, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in SubmoduleFetcherFunc.FetchSubmodules is misuse")
	}
	if f == nil {
		return nil, nil
	}
	return f(ctx, input)
}

func hasSubmoduleFetcher(f SubmoduleFetcher) bool {
	if f == nil {
		return false
	}
	if fn, ok := f.(SubmoduleFetcherFunc); ok && fn == nil {
		return false
	}
	return true
}

type fetchTargetKind uint8

const (
	fetchTargetDefault fetchTargetKind = iota
	fetchTargetOperand
	fetchTargetTargets
	fetchTargetAll
	fetchTargetRemote
	fetchTargetRemotes
	fetchTargetInvalid
)

// FetchTarget selects the remote target(s) for [Fetch] or [Pull] as a single
// mutually exclusive plain value.
//
// The zero value ([FetchDefaultTarget]) defers to the configured default or
// upstream remote (or `fetch.all` when enabled without explicit refspecs,
// falling back to `"origin"` when unconfigured).
type FetchTarget struct {
	kind    fetchTargetKind
	operand string
	targets []string
	rem     remote.Remote
	rems    []remote.Remote
}

// FetchDefaultTarget returns the zero-value [FetchTarget], deferring target
// selection to configuration or `"origin"`.
func FetchDefaultTarget() FetchTarget {
	return FetchTarget{}
}

// FetchOperand selects a single configured remote name, remote-group name, or
// direct URL/path operand. An empty operand yields an invalid [FetchTarget].
func FetchOperand(operand string) FetchTarget {
	if operand == "" {
		return FetchTarget{kind: fetchTargetInvalid}
	}
	return FetchTarget{kind: fetchTargetOperand, operand: operand}
}

// FetchTargets selects one or more configured remote or remote-group names.
// An empty list or empty name yields an invalid [FetchTarget].
func FetchTargets(names ...string) FetchTarget {
	if len(names) == 0 || slices.Contains(names, "") {
		return FetchTarget{kind: fetchTargetInvalid}
	}
	return FetchTarget{kind: fetchTargetTargets, targets: slices.Clone(names)}
}

// FetchAll selects all configured remotes whose `skipFetchAll` flag is false.
func FetchAll() FetchTarget {
	return FetchTarget{kind: fetchTargetAll}
}

// FetchRemote selects a single pre-resolved [remote.Remote] value directly.
func FetchRemote(rem remote.Remote) FetchTarget {
	return FetchTarget{kind: fetchTargetRemote, rem: rem}
}

// FetchRemotes selects one or more pre-resolved [remote.Remote] values directly.
// An empty slice yields an invalid [FetchTarget].
func FetchRemotes(rems ...remote.Remote) FetchTarget {
	if len(rems) == 0 {
		return FetchTarget{kind: fetchTargetInvalid}
	}
	return FetchTarget{kind: fetchTargetRemotes, rems: slices.Clone(rems)}
}

// IsZero reports whether t is the default zero-value [FetchTarget].
func (t FetchTarget) IsZero() bool {
	return t.kind == fetchTargetDefault
}

// Valid reports whether t is a valid [FetchTarget].
func (t FetchTarget) Valid() bool {
	return t.kind <= fetchTargetRemotes
}

// FetchOptions configures single-target, multi-target, group, and `--all`
// [Fetch] compositions using plain scalar fields paired with
// [DefaultFetchOptions].
type FetchOptions struct {
	Config              ConfigReader
	Target              FetchTarget
	ExplicitSpecs       []refspec.Spec
	Refmap              []refspec.Spec
	ClearRefmap         bool
	AppendFetchHead     bool
	WriteFetchHead      bool
	FetchHeadSink       FetchHeadSink
	SetUpstream         bool
	Atomic              bool
	DryRun              bool
	Force               bool
	Prune               PolicyMode
	PruneTags           PolicyMode
	UpdateHeadOK        bool
	TagMode             remote.TagOverrideMode
	Parallelism         int
	ParallelismHostCPUs bool
	HostCPUs            int
	SubmoduleMode       SubmoduleFetchMode
	SubmoduleFetcher    SubmoduleFetcher
	WriteCommitGraph    PolicyMode
	PostMaintenance     maintenance.PostCommandOptions
	Dial                transport.DialOptions
	Peer                transport.Peer
	PeersByRemote       map[string]transport.Peer
	Transfer            remote.FetchTransferOptions
	Validator           reference.Validator
	GlobCompiler        pattern.GlobCompiler
	SparsePatternParser pattern.PathPatternParser
	Committer           object.Identity
	HistoryPrefix       string
	LockWaitBound       time.Duration
	Events              EventSink
}

// DefaultFetchOptions returns standard [FetchOptions] with
// `WriteFetchHead: true`, `HostCPUs: 1`, [transport.DefaultDialOptions], and
// [remote.DefaultFetchTransferOptions].
func DefaultFetchOptions() FetchOptions {
	return FetchOptions{
		WriteFetchHead:      true,
		HostCPUs:            1,
		Dial:                transport.DefaultDialOptions(),
		Transfer:            remote.DefaultFetchTransferOptions(),
		SparsePatternParser: wildmatch.PathPatternParser(wildmatch.DefaultPathPatternOptions()),
	}
}

// RemoteFetchReport pairs a fetched remote's name with its structured
// [remote.FetchResult].
type RemoteFetchReport struct {
	Remote string
	Result remote.FetchResult
	Err    error
}

// FetchResult summarizes the completed phases, `FETCH_HEAD` records, config
// edits, submodule outcomes, commit-graph task, and post-maintenance report of
// [Fetch].
type FetchResult struct {
	Remotes                []RemoteFetchReport
	FetchHeadRecords       []transport.FetchHeadRecord
	BundleBootstrap        *remote.BundleBootstrapCompositionResult
	EditedConfigKeys       []string
	UpstreamBranch         string
	UpstreamRemote         string
	UpstreamMerge          string
	ProposedTracking       *settings.ProposedBranchTracking
	ProposedPromisorEdits  []transport.ProposedPromisorEdit
	ProposedBundleURI      string
	ProposedBundleToken    uint64
	HasProposedBundleToken bool
	ConfigApplied          bool
	SubmodulePaths         []string
	CommitGraph            *maintenance.TaskRecord
	PostMaintenance        *maintenance.PostCommandResult
	Notices                []string
	Steps                  []StepRecord
}

func currentAttachedBranch(ctx context.Context, refs reference.Reader, headRef reference.Name) (reference.Name, string, bool) {
	raw := rawRefReader(refs)
	if raw == nil {
		return reference.Name{}, "", false
	}
	if headRef.IsZero() {
		headRef = reference.MustNewName("HEAD")
	}
	val, err := raw.Lookup(ctx, headRef)
	if err != nil || !val.IsSymbolic() {
		return reference.Name{}, "", false
	}
	tgt := val.Target()
	if !strings.HasPrefix(tgt.String(), "refs/heads/") {
		return reference.Name{}, "", false
	}
	return tgt, strings.TrimPrefix(tgt.String(), "refs/heads/"), true
}

func resolveSyncFetchFilterSpec(op string, tr remote.FetchTransferOptions) (string, error) {
	encoded, err := tr.EffectiveFilterSpec()
	if err != nil {
		if errors.Is(err, object.ErrCapabilityUnavailable) {
			return "", err
		}
		if remote.IsMutuallyExclusiveFilterSpec(err) {
			return "", &InvalidOptionsError{
				Operation: op,
				Option:    "Transfer.Filter",
				Reason:    "Transfer.Filter and Transfer.FilterSpec are mutually exclusive",
			}
		}
		return "", &InvalidOptionsError{
			Operation: op,
			Option:    "Transfer.Filter",
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	return encoded, nil
}

// Fetch resolves single-target, group, multi-target, or all-remotes selections
// and executes bundle bootstrap, remote plan application, `FETCH_HEAD`
// publication, configuration edits, submodule recursion, commit-graph writing,
// and post-command maintenance in ordered phases.
func Fetch(ctx context.Context, target Target, opts FetchOptions) (FetchResult, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in Fetch is misuse")
	}
	if err := target.requireReadStores("Fetch"); err != nil {
		return FetchResult{}, err
	}
	if !opts.TagMode.Valid() {
		return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "TagMode", Value: opts.TagMode.String(), Reason: "unknown TagOverrideMode"}
	}
	if !opts.Prune.Valid() {
		return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "Prune", Value: opts.Prune.String(), Reason: "unknown PolicyMode"}
	}
	if !opts.PruneTags.Valid() {
		return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "PruneTags", Value: opts.PruneTags.String(), Reason: "unknown PolicyMode"}
	}
	if !opts.WriteCommitGraph.Valid() {
		return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "WriteCommitGraph", Value: opts.WriteCommitGraph.String(), Reason: "unknown PolicyMode"}
	}
	if opts.ClearRefmap && len(opts.Refmap) > 0 {
		return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "ClearRefmap", Reason: "ClearRefmap and non-empty Refmap are mutually exclusive"}
	}
	effTransferFilterSpec, fltErr := resolveSyncFetchFilterSpec("Fetch", opts.Transfer)
	if fltErr != nil {
		return FetchResult{}, fltErr
	}
	hasTransferDepth := opts.Transfer.Depth.Deepen > 0 || opts.Transfer.Depth.DeepenSince.IsSet() || len(opts.Transfer.Depth.DeepenNot) > 0 || opts.Transfer.Unshallow
	if opts.Transfer.BundleURI != "" && hasTransferDepth {
		return FetchResult{}, &InvalidOptionsError{
			Operation: "Fetch",
			Option:    "Transfer.BundleURI",
			Reason:    "BundleURI cannot be combined with shallow depth options",
		}
	}
	if !opts.SubmoduleMode.Valid() {
		return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "SubmoduleMode", Value: opts.SubmoduleMode.String(), Reason: "unknown SubmoduleFetchMode"}
	}
	if !opts.PostMaintenance.Mode.Valid() {
		return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "PostMaintenance.Mode", Reason: "unknown PostCommandMode"}
	}
	if opts.Parallelism < 0 {
		return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "Parallelism", Value: fmt.Sprintf("%d", opts.Parallelism), Reason: "Parallelism must be non-negative"}
	}
	if opts.ParallelismHostCPUs && opts.Parallelism != 0 {
		return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "ParallelismHostCPUs", Reason: "ParallelismHostCPUs and non-zero Parallelism are mutually exclusive"}
	}
	if opts.LockWaitBound < 0 {
		return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	if fn, ok := opts.SparsePatternParser.(pattern.PathPatternParserFunc); ok && fn == nil {
		return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "SparsePatternParser", Reason: "typed-nil PathPatternParserFunc"}
	}
	if opts.Peer != nil && len(opts.PeersByRemote) > 0 {
		return FetchResult{}, &InvalidOptionsError{
			Operation: "Fetch",
			Option:    "Peer",
			Reason:    "Peer and PeersByRemote are mutually exclusive",
		}
	}
	if !opts.Target.Valid() {
		return FetchResult{}, &InvalidOptionsError{
			Operation: "Fetch",
			Option:    "Target",
			Reason:    "invalid FetchTarget",
		}
	}
	if len(opts.ExplicitSpecs) > 0 {
		switch opts.Target.kind {
		case fetchTargetRemotes:
			return FetchResult{}, &InvalidOptionsError{
				Operation: "Fetch",
				Option:    "Target",
				Reason:    "FetchRemotes cannot be combined with ExplicitSpecs",
			}
		case fetchTargetAll:
			return FetchResult{}, &InvalidOptionsError{
				Operation: "Fetch",
				Option:    "Target",
				Reason:    "FetchAll cannot be combined with ExplicitSpecs",
			}
		case fetchTargetTargets:
			return FetchResult{}, &InvalidOptionsError{
				Operation: "Fetch",
				Option:    "Target",
				Reason:    "FetchTargets cannot be combined with ExplicitSpecs",
			}
		}
	}
	for i, sp := range opts.ExplicitSpecs {
		if sp.Mode() != refspec.ModeFetch {
			return FetchResult{}, &InvalidOptionsError{
				Operation: "Fetch",
				Option:    fmt.Sprintf("ExplicitSpecs[%d]", i),
				Reason:    "ExplicitSpecs must have ModeFetch",
			}
		}
	}
	for i, sp := range opts.Refmap {
		if sp.Mode() != refspec.ModeFetch {
			return FetchResult{}, &InvalidOptionsError{
				Operation: "Fetch",
				Option:    fmt.Sprintf("Refmap[%d]", i),
				Reason:    "Refmap must have ModeFetch",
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
	if opts.SetUpstream && !opts.DryRun && effCfg != nil && cfgStore == nil {
		return FetchResult{}, &object.CapabilityUnavailableError{
			Capability: "config-store",
			Subject:    "remotesync.Fetch",
		}
	}
	if (opts.SubmoduleMode == SubmoduleFetchYes || opts.SubmoduleMode == SubmoduleFetchOnDemand) && !hasSubmoduleFetcher(opts.SubmoduleFetcher) {
		return FetchResult{}, &object.CapabilityUnavailableError{
			Capability: "remotesync.SubmoduleFetcher",
			Subject:    "remotesync.Fetch",
		}
	}
	var persister object.Persister
	var refStore reference.Store
	if !opts.DryRun {
		var capErr error
		persister, capErr = target.requireObjPersister("Fetch")
		if capErr != nil {
			return FetchResult{}, capErr
		}
		refStore, capErr = target.requireRefStore("Fetch")
		if capErr != nil {
			return FetchResult{}, capErr
		}
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{}, err
	}

	format := target.Format()
	targetHeadRef := target.HeadRef()
	refs := target.References()
	refSrc := localRefSource("Fetch", refs)
	attachedBranchRef, attachedShort, hasAttached := currentAttachedBranch(ctx, refs, targetHeadRef)

	var (
		fetchCfg   settings.FetchConfigSnapshot
		xferCfg    settings.FetchTransferConfigSnapshot
		promAccept = transport.DefaultPromisorAcceptOptions()
		notices    []string
	)
	if effCfg != nil {
		evSink := adaptTransportEvents(ctx, "Fetch", "config", "", opts.Events, &notices)
		var cErr error
		fetchCfg, cErr = effCfg.ResolveFetchConfig(ctx, format, evSink)
		if cErr != nil {
			return FetchResult{}, cErr
		}
		promAccept = fetchCfg.PromisorAccept
		xferCfg, cErr = effCfg.ResolveFetchTransferConfig(ctx, format, evSink)
		if cErr != nil {
			return FetchResult{}, cErr
		}
	}

	effSubMode := SubmoduleFetchNo
	if opts.SubmoduleMode != SubmoduleFetchDefault {
		effSubMode = opts.SubmoduleMode
	} else if fetchCfg.HasRecurseSubmodules {
		switch fetchCfg.RecurseSubmodules {
		case settings.FetchRecurseOn:
			effSubMode = SubmoduleFetchYes
		case settings.FetchRecurseOnDemand:
			effSubMode = SubmoduleFetchOnDemand
		}
	}
	if effSubMode != SubmoduleFetchNo && !hasSubmoduleFetcher(opts.SubmoduleFetcher) {
		return FetchResult{}, &object.CapabilityUnavailableError{
			Capability: "remotesync.SubmoduleFetcher",
			Subject:    "remotesync.Fetch",
		}
	}

	verifyGroupMembers := func(group string, members []string) error {
		for _, m := range members {
			exists, _, hErr := effCfg.HasConfiguredRemote(ctx, m, format)
			if hErr != nil {
				return hErr
			}
			if !exists {
				return &PreconditionFailedError{
					Operation: "Fetch",
					Check:     "remote-configured",
					Subject:   m,
					Reason:    fmt.Sprintf("no such remote %q in group %q", m, group),
				}
			}
		}
		return nil
	}

	// Resolve target operands.
	type selectedFetchTarget struct {
		operand   string
		direct    remote.Remote
		hasDirect bool
	}
	var selectedTargets []selectedFetchTarget
	appendOperandNames := func(names ...string) {
		for _, n := range names {
			selectedTargets = append(selectedTargets, selectedFetchTarget{operand: n})
		}
	}
	switch opts.Target.kind {
	case fetchTargetRemote:
		r := opts.Target.rem
		r.Name = cmp.Or(r.Name, "origin")
		selectedTargets = []selectedFetchTarget{{operand: r.Name, direct: r, hasDirect: true}}

	case fetchTargetRemotes:
		selectedTargets = make([]selectedFetchTarget, 0, len(opts.Target.rems))
		for i, r := range opts.Target.rems {
			r.Name = cmp.Or(r.Name, fmt.Sprintf("remote-%d", i))
			selectedTargets = append(selectedTargets, selectedFetchTarget{operand: r.Name, direct: r, hasDirect: true})
		}

	case fetchTargetAll:
		if effCfg == nil {
			return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "Config", Reason: "ConfigReader is required for FetchAll"}
		}
		summaries, lErr := effCfg.ListRemotes(ctx, format)
		if lErr != nil {
			return FetchResult{}, lErr
		}
		for _, s := range summaries {
			if !s.SkipFetchAll {
				appendOperandNames(s.Name)
			}
		}

	case fetchTargetTargets:
		if effCfg == nil {
			return FetchResult{}, &InvalidOptionsError{Operation: "Fetch", Option: "Config", Reason: "ConfigReader is required for FetchTargets"}
		}
		for _, tName := range opts.Target.targets {
			members, isGrp, gErr := effCfg.LookupRemoteGroup(ctx, tName)
			if gErr != nil {
				return FetchResult{}, gErr
			}
			if isGrp {
				if vErr := verifyGroupMembers(tName, members); vErr != nil {
					return FetchResult{}, vErr
				}
				appendOperandNames(members...)
				continue
			}
			exists, _, hErr := effCfg.HasConfiguredRemote(ctx, tName, format)
			if hErr != nil {
				return FetchResult{}, hErr
			}
			if !exists {
				return FetchResult{}, &PreconditionFailedError{
					Operation: "Fetch",
					Check:     "remote-configured",
					Subject:   tName,
					Reason:    fmt.Sprintf("no such remote %q", tName),
				}
			}
			appendOperandNames(tName)
		}

	case fetchTargetOperand:
		operand := opts.Target.operand
		if effCfg != nil {
			members, isGrp, gErr := effCfg.LookupRemoteGroup(ctx, operand)
			if gErr != nil {
				return FetchResult{}, gErr
			}
			if isGrp {
				if len(opts.ExplicitSpecs) > 0 {
					return FetchResult{}, &InvalidOptionsError{
						Operation: "Fetch",
						Option:    "ExplicitSpecs",
						Reason:    fmt.Sprintf("remote group %q cannot be combined with explicit refspecs", operand),
					}
				}
				if vErr := verifyGroupMembers(operand, members); vErr != nil {
					return FetchResult{}, vErr
				}
				appendOperandNames(members...)
				break
			}
		}
		appendOperandNames(operand)

	default:
		if fetchCfg.FetchAll && len(opts.ExplicitSpecs) == 0 && effCfg != nil {
			summaries, lErr := effCfg.ListRemotes(ctx, format)
			if lErr != nil {
				return FetchResult{}, lErr
			}
			for _, s := range summaries {
				if !s.SkipFetchAll {
					appendOperandNames(s.Name)
				}
			}
		} else if effCfg != nil {
			defName, sErr := effCfg.SelectDefaultRemote(ctx, attachedShort, false)
			if sErr != nil {
				return FetchResult{}, sErr
			}
			appendOperandNames(defName)
		} else {
			appendOperandNames("origin")
		}
	}

	isMulti := len(selectedTargets) > 1
	if isMulti {
		if opts.Atomic {
			return FetchResult{}, &InvalidOptionsError{
				Operation: "Fetch",
				Option:    "Atomic",
				Reason:    "Atomic cannot be combined with fetching multiple remotes",
			}
		}
		if effTransferFilterSpec != "" {
			return FetchResult{}, &InvalidOptionsError{
				Operation: "Fetch",
				Option:    "Transfer.Filter",
				Reason:    "object filter cannot be combined with fetching multiple remotes",
			}
		}
	}

	effParallel := 1
	switch {
	case opts.ParallelismHostCPUs:
		effParallel = max(1, opts.HostCPUs)
	case opts.Parallelism > 0:
		effParallel = opts.Parallelism
	case fetchCfg.HasParallel:
		effParallel = fetchCfg.Parallel
		if effParallel == 0 {
			effParallel = max(1, opts.HostCPUs)
		}
	}

	res := FetchResult{
		Notices: notices,
	}

	if len(selectedTargets) == 0 {
		return res, nil
	}

	objs := target.Objects()
	reg := target.effectiveRegistry("Fetch")

	// Phase 1: Bundle-URI bootstrap.
	effBundleURI := cmp.Or(opts.Transfer.BundleURI, fetchCfg.ConfiguredBundleURI)
	var (
		proposedBundleURI      string
		proposedBundleToken    uint64
		hasProposedBundleToken bool
		bundleTips             []transport.NamedTip
	)
	if effBundleURI != "" && !opts.DryRun {
		bOpts := remote.DefaultBundleBootstrapExecutionOptions()
		bOpts.Format = format
		bOpts.Bootstrap.URI = effBundleURI
		bOpts.Bootstrap.Opener = opts.Transfer.BundleOpener
		bOpts.Bootstrap.URLPolicy = cmp.Or(opts.Transfer.BundleURLPolicy, opts.Dial.URLPolicy)
		bOpts.Bootstrap.SchemePolicy = cmp.Or(opts.Transfer.BundleSchemePolicy, opts.Dial.SchemePolicy)
		bOpts.Bootstrap.SavedCreationToken = opt.FromCond(fetchCfg.SavedBundleToken, fetchCfg.HasSavedBundleToken && opts.Transfer.BundleURI == "")
		bOpts.Bootstrap.KeepPack = opts.Transfer.KeepPack
		bOpts.Bootstrap.ConfigEditor = remote.BundleConfigEditorFunc(func(_ context.Context, update remote.BundleConfigUpdate) error {
			if update.BundleURI != "" {
				proposedBundleURI = update.BundleURI
			}
			if update.HasCreationToken {
				proposedBundleToken = update.CreationToken
				hasProposedBundleToken = true
			}
			return nil
		})
		bOpts.Objects = objs
		bOpts.Persister = persister
		if pub, ok := object.UnwrapAs[pack.IndexedPackPublisher](objs); ok {
			bOpts.Publisher = pub
		}
		if sh, ok := object.UnwrapAs[shallow.Source](objs); ok {
			bOpts.Shallow = sh
		}
		if pm, ok := object.UnwrapAs[promisor.Persister](objs); ok {
			bOpts.Promisor = pm
		}
		bOpts.LocalReferences = refSrc
		bOpts.Updater = refStore
		bOpts.Validator = opts.Validator
		bOpts.Committer = opts.Committer
		bOpts.Events = adaptTransportEvents(ctx, "Fetch", "bundle-bootstrap", "", opts.Events, &res.Notices)

		bRes, bErr := remote.ExecuteBundleBootstrap(ctx, bOpts)
		res.BundleBootstrap = &bRes
		if bErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "bundle-bootstrap", Target: effBundleURI, Status: StepFailed, Detail: bErr.Error()})
			return res, bErr
		}
		bundleTips = slices.Clone(bRes.InstalledTips)
		res.Steps = append(res.Steps, StepRecord{Phase: "bundle-bootstrap", Target: effBundleURI, Status: StepCompleted})
	}

	buildSingleFetchOpts := func(sel selectedFetchTarget) (remote.FetchOptions, remote.Remote, settings.OperandSourceKind, bool, error) {
		operand := sel.operand
		var rem remote.Remote
		var opMeta resolvedOperandMeta
		isDirectStruct := false
		if sel.hasDirect {
			rem = sel.direct
			isDirectStruct = true
		} else if effCfg != nil {
			var rErr error
			rem, opMeta, rErr = resolveOperandToRemote(ctx, effCfg, operand, format)
			if rErr != nil {
				return remote.FetchOptions{}, remote.Remote{}, 0, false, rErr
			}
		} else {
			rem = remote.Default()
			rem.Name = operand
			rem.FetchURLs = []string{operand}
			opMeta.srcKind = settings.OperandDirectURL
		}
		if effCfg != nil {
			if len(rem.NegotiationRestrict) == 0 && len(xferCfg.NegotiationRestrict) > 0 {
				rem.NegotiationRestrict = slices.Clone(xferCfg.NegotiationRestrict)
			}
			if len(rem.NegotiationInclude) == 0 && len(xferCfg.NegotiationInclude) > 0 {
				rem.NegotiationInclude = slices.Clone(xferCfg.NegotiationInclude)
			}
			if len(rem.ServerOptions) == 0 && len(xferCfg.ServerOptions) > 0 {
				rem.ServerOptions = slices.Clone(xferCfg.ServerOptions)
			}
		}

		fo := remote.DefaultFetchOptions()
		fo.Format = format
		fo.HeadRef = targetHeadRef
		fo.Remote = rem
		if len(rem.FetchURLs) > 0 {
			fo.RemoteURL = rem.FetchURLs[0]
		} else {
			fo.RemoteURL = operand
		}
		if p, ok := opts.PeersByRemote[operand]; ok && p != nil {
			fo.Peer = p
		} else if p, ok := opts.PeersByRemote[rem.Name]; ok && p != nil {
			fo.Peer = p
		} else if !isMulti && opts.Peer != nil {
			fo.Peer = opts.Peer
		}
		fo.Dial = opts.Dial
		fo.Transfer = opts.Transfer
		if len(bundleTips) > 0 {
			fo.Transfer.LocalTips = append(slices.Clone(fo.Transfer.LocalTips), bundleTips...)
		}
		if effCfg != nil {
			if fo.Transfer.Negotiator == nil && xferCfg.Negotiation != 0 {
				fo.Transfer.Negotiator = xferCfg.Negotiation
			}
			if !fo.Transfer.KeepPack && xferCfg.KeepPack {
				fo.Transfer.KeepPack = true
			}
			if fo.Transfer.UnpackLimit == 0 && xferCfg.UnpackLimit != 0 {
				fo.Transfer.UnpackLimit = xferCfg.UnpackLimit
			}
			fo.ShowForcedUpdates = xferCfg.ShowForcedUpdates
			if !fo.Transfer.EnableObjectCheck && xferCfg.EnableObjectCheck {
				fo.Transfer.EnableObjectCheck = true
				fo.Transfer.ObjectCheck = xferCfg.ObjectCheck
			}
			if !fo.Transfer.PromisorAcceptance.IsSet() {
				fo.Transfer.PromisorAcceptance = opt.Of(promAccept)
			}
			if len(fo.Transfer.ConfiguredPromisors) == 0 {
				fo.Transfer.ConfiguredPromisors = slices.Clone(fetchCfg.ConfiguredPromisors)
			}
		}
		if effBundleURI != "" {
			fo.Transfer.BundleURI = ""
			fo.Transfer.EnableBundleURI = false
		} else {
			fo.Transfer.EnableBundleURI = opts.Transfer.EnableBundleURI || fetchCfg.BundleURIEnabled
		}
		fo.Objects = objs
		fo.Persister = persister
		if pub, ok := object.UnwrapAs[pack.IndexedPackPublisher](objs); ok {
			fo.Publisher = pub
		}
		if sh, ok := object.UnwrapAs[shallow.Store](objs); ok {
			fo.Shallow = sh
		}
		if pm, ok := object.UnwrapAs[promisor.Persister](objs); ok {
			fo.Promisor = pm
		}
		if ga, ok := object.UnwrapAs[revision.GraphAccelerator](objs); ok {
			fo.GraphAccelerator = ga
		}
		fo.LocalReferences = refSrc
		fo.Updater = refStore
		fo.Validator = opts.Validator
		fo.Registry = reg
		fo.GlobCompiler = opts.GlobCompiler
		fo.SparsePatternParser = opts.SparsePatternParser
		fo.CurrentBranch = opt.FromCond(attachedBranchRef, hasAttached)
		if !isMulti {
			fo.ExplicitSpecs = slices.Clone(opts.ExplicitSpecs)
		}
		if opts.ClearRefmap {
			fo.ClearOpportunisticMap = true
		} else if len(opts.Refmap) > 0 {
			fo.OpportunisticMap = slices.Clone(opts.Refmap)
		}
		if opts.TagMode != remote.TagOverrideDefault {
			fo.TagMode = opts.TagMode
		} else if opMeta.hasTagMode {
			fo.TagMode = remote.TagOverrideFromFollowMode(rem.TagMode)
		}
		defPrune := false
		if isDirectStruct && rem.Prune {
			defPrune = true
		} else if opMeta.hasPrune {
			defPrune = rem.Prune
		} else if fetchCfg.HasPrune {
			defPrune = fetchCfg.Prune
		}
		effPrune := opts.Prune.Resolve(defPrune)
		fo.Prune = effPrune
		fo.Remote.Prune = effPrune

		defPruneTags := false
		if isDirectStruct && rem.PruneTags {
			defPruneTags = true
		} else if opMeta.hasPruneTags {
			defPruneTags = rem.PruneTags
		} else if fetchCfg.HasPruneTags {
			defPruneTags = fetchCfg.PruneTags
		}
		effPruneTags := opts.PruneTags.Resolve(defPruneTags)
		fo.PruneTags = effPruneTags
		fo.Remote.PruneTags = effPruneTags
		fo.Atomic = opts.Atomic
		fo.DryRun = opts.DryRun
		fo.Force = opts.Force
		fo.UpdateHeadOK = opts.UpdateHeadOK
		fo.Committer = opts.Committer
		fo.ReflogActionPrefix = cmp.Or(opts.HistoryPrefix, "fetch")
		return fo, rem, opMeta.srcKind, isDirectStruct, nil
	}

	var allPromisorEdits []transport.ProposedPromisorEdit
	var partialRegRemote, partialRegFilter string
	var fetchErr error

	if !isMulti {
		fo, rem, srcKind, isDirectStruct, bErr := buildSingleFetchOpts(selectedTargets[0])
		if bErr != nil {
			return res, bErr
		}
		fo.Events = adaptTransportEvents(ctx, "Fetch", "fetch", rem.Name, opts.Events, &res.Notices)
		fRes, fErr := remote.ExecuteFetch(ctx, fo)
		res.Remotes = []RemoteFetchReport{{Remote: rem.Name, Result: fRes, Err: fErr}}
		res.FetchHeadRecords = slices.Clone(fRes.Plan.FetchHead)
		if fErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "fetch", Target: rem.Name, Status: StepFailed, Detail: fErr.Error()})
			// In non-atomic mode, partial plan application may have succeeded for some
			// refs, whereas in atomic mode FETCH_HEAD must ONLY be published when the whole
			// batch applied.
			if !opts.Atomic && opts.WriteFetchHead && !opts.DryRun && hasFetchHeadSink(opts.FetchHeadSink) && len(fRes.Plan.FetchHead) > 0 {
				if wErr := opts.FetchHeadSink.WriteFetchHead(ctx, fRes.Plan.FetchHead, opts.AppendFetchHead, opts.LockWaitBound); wErr == nil {
					res.Steps = append(res.Steps, StepRecord{Phase: "fetch-head", Target: rem.Name, Status: StepCompleted})
				}
			}
			return res, fErr
		}
		res.Steps = append(res.Steps, StepRecord{Phase: "fetch", Target: rem.Name, Status: StepCompleted})
		allPromisorEdits = append(allPromisorEdits, fRes.Plan.ProposedPromisorEdits...)
		if !isDirectStruct && srcKind == settings.OperandConfiguredRemote && !rem.Promisor && effTransferFilterSpec != "" {
			partialRegRemote = rem.Name
			partialRegFilter = effTransferFilterSpec
		}

		// Phase 2b: Publish FETCH_HEAD.
		if opts.WriteFetchHead && !opts.DryRun && hasFetchHeadSink(opts.FetchHeadSink) {
			if wErr := opts.FetchHeadSink.WriteFetchHead(ctx, fRes.Plan.FetchHead, opts.AppendFetchHead, opts.LockWaitBound); wErr != nil {
				res.Steps = append(res.Steps, StepRecord{Phase: "fetch-head", Target: rem.Name, Status: StepFailed, Detail: wErr.Error()})
				return res, wErr
			}
			res.Steps = append(res.Steps, StepRecord{Phase: "fetch-head", Target: rem.Name, Status: StepCompleted})
		}

		// Phase 3b: `--set-upstream`.
		if opts.SetUpstream {
			if !hasAttached {
				note := "could not set upstream of HEAD when detached"
				res.Notices = append(res.Notices, note)
				emitSyncEvent(ctx, opts.Events, Event{Kind: EventNotice, Operation: "Fetch", Phase: "set-upstream", Remote: rem.Name, Message: note})
			} else {
				var destlessSources []string
				for _, sp := range opts.ExplicitSpecs {
					if !sp.Negative() && sp.Destination() == "" && sp.Source() != "" {
						destlessSources = append(destlessSources, sp.Source())
					}
				}
				switch {
				case len(destlessSources) == 0:
					note := "not setting upstream: missing destination-less fetch refspec source"
					res.Notices = append(res.Notices, note)
					emitSyncEvent(ctx, opts.Events, Event{Kind: EventNotice, Operation: "Fetch", Phase: "set-upstream", Remote: rem.Name, Message: note})
				case len(destlessSources) > 1:
					note := "not setting upstream: multiple destination-less fetch sources specified"
					res.Notices = append(res.Notices, note)
					emitSyncEvent(ctx, opts.Events, Event{Kind: EventNotice, Operation: "Fetch", Phase: "set-upstream", Remote: rem.Name, Message: note})
				default:
					rawSrc := destlessSources[0]
					// Resolve rawSrc against the remote's advertised refs.
					var resolvedRemoteRef string
					if rawSrc == "HEAD" {
						for _, sr := range fRes.Plan.Listing.Refs {
							if sr.Name.String() == "HEAD" && strings.HasPrefix(sr.SymrefTarget.String(), "refs/heads/") {
								resolvedRemoteRef = sr.SymrefTarget.String()
								break
							}
						}
					} else if strings.HasPrefix(rawSrc, "refs/heads/") {
						resolvedRemoteRef = rawSrc
					} else if strings.HasPrefix(rawSrc, "refs/tags/") || strings.HasPrefix(rawSrc, "refs/remotes/") {
						resolvedRemoteRef = ""
					} else {
						// Unqualified short name: check whether remote advertised `refs/heads/<rawSrc>` vs `refs/tags/<rawSrc>`.
						for _, sr := range fRes.Plan.Listing.Refs {
							if sr.Name.String() == "refs/heads/"+rawSrc {
								resolvedRemoteRef = sr.Name.String()
								break
							}
						}
					}
					if resolvedRemoteRef == "" {
						note := fmt.Sprintf("not setting upstream to non-branch source %q", rawSrc)
						res.Notices = append(res.Notices, note)
						emitSyncEvent(ctx, opts.Events, Event{Kind: EventNotice, Operation: "Fetch", Phase: "set-upstream", Remote: rem.Name, Message: note})
					} else {
						mergeRefName, nErr := reference.NewName(resolvedRemoteRef)
						if nErr != nil {
							return res, nErr
						}
						remoteValue := rem.Name
						if !isDirectStruct && srcKind == settings.OperandDirectURL && len(rem.FetchURLs) > 0 {
							remoteValue = rem.FetchURLs[0]
						}
						proposed := &settings.ProposedBranchTracking{
							Branch:    attachedShort,
							Remote:    remoteValue,
							MergeRefs: []reference.Name{mergeRefName},
							Applied:   false,
						}
						res.ProposedTracking = proposed
						if !opts.DryRun && effCfg != nil && cfgStore == nil {
							cErr := &object.CapabilityUnavailableError{
								Capability: "config-store",
								Subject:    "remotesync.Fetch",
							}
							res.Steps = append(res.Steps, StepRecord{Phase: "set-upstream", Target: attachedShort, Status: StepFailed, Detail: cErr.Error()})
							return res, cErr
						}
						if cfgStore != nil && !opts.DryRun {
							if uErr := cfgStore.SetBranchUpstreamConfig(ctx, settings.SetBranchUpstreamRequest{
								Branch:     attachedShort,
								RemoteName: remoteValue,
								MergeRef:   mergeRefName,
								WaitBound:  opts.LockWaitBound,
							}); uErr != nil {
								res.Steps = append(res.Steps, StepRecord{Phase: "set-upstream", Target: attachedShort, Status: StepFailed, Detail: uErr.Error()})
								return res, uErr
							}
							proposed.Applied = true
							res.ConfigApplied = true
							res.EditedConfigKeys = append(res.EditedConfigKeys, fmt.Sprintf("branch.%s.remote", attachedShort), fmt.Sprintf("branch.%s.merge", attachedShort))
							res.Steps = append(res.Steps, StepRecord{Phase: "set-upstream", Target: attachedShort, Status: StepCompleted})
						}
						res.UpstreamBranch = attachedShort
						res.UpstreamRemote = remoteValue
						res.UpstreamMerge = resolvedRemoteRef
					}
				}
			}
		}
	} else {
		// Multi-remote fetch: Replace FETCH_HEAD once upfront unless AppendFetchHead is
		// true, then append each remote's records!
		if opts.WriteFetchHead && !opts.DryRun && hasFetchHeadSink(opts.FetchHeadSink) && !opts.AppendFetchHead {
			if wErr := opts.FetchHeadSink.WriteFetchHead(ctx, nil, false, opts.LockWaitBound); wErr != nil {
				res.Steps = append(res.Steps, StepRecord{Phase: "fetch-head-init", Status: StepFailed, Detail: wErr.Error()})
				return res, wErr
			}
		}

		reports := make([]RemoteFetchReport, len(selectedTargets))
		perNotices := make([][]string, len(selectedTargets))

		sem := make(chan struct{}, effParallel)
		var applyMu sync.Mutex
		var eventsMu sync.Mutex
		var wg sync.WaitGroup
		for idx, sel := range selectedTargets {
			wg.Add(1)
			go func(i int, st selectedFetchTarget) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					reports[i] = RemoteFetchReport{Remote: st.operand, Err: ctx.Err()}
					return
				}
				defer func() { <-sem }()

				fo, rem, _, _, bErr := buildSingleFetchOpts(st)
				if bErr != nil {
					reports[i] = RemoteFetchReport{Remote: st.operand, Err: bErr}
					return
				}
				fo.Events = adaptTransportEventsSync(ctx, "Fetch", "fetch", rem.Name, opts.Events, &eventsMu, &perNotices[i])
				plan, pErr := remote.PlanFetch(ctx, fo)
				if plan.Quarantine != nil {
					defer func() { _ = plan.Quarantine.Discard() }()
				}
				if pErr != nil {
					reports[i] = RemoteFetchReport{Remote: rem.Name, Result: remote.FetchResult{Plan: plan}, Err: pErr}
					return
				}
				if opts.DryRun {
					reports[i] = RemoteFetchReport{Remote: rem.Name, Result: remote.FetchResult{Plan: plan}}
					return
				}
				applyMu.Lock()
				fRes, aErr := remote.ApplyFetchPlan(ctx, &plan, fo)
				applyMu.Unlock()
				reports[i] = RemoteFetchReport{Remote: rem.Name, Result: fRes, Err: aErr}
			}(idx, sel)
		}
		wg.Wait()

		var failures []RemoteFetchFailure
		for i, rep := range reports {
			res.Remotes = append(res.Remotes, rep)
			res.Notices = append(res.Notices, perNotices[i]...)
			if rep.Err != nil {
				failures = append(failures, RemoteFetchFailure{Remote: rep.Remote, Err: rep.Err})
				res.Steps = append(res.Steps, StepRecord{Phase: "fetch", Target: rep.Remote, Status: StepFailed, Detail: rep.Err.Error()})
			} else {
				res.Steps = append(res.Steps, StepRecord{Phase: "fetch", Target: rep.Remote, Status: StepCompleted})
				allPromisorEdits = append(allPromisorEdits, rep.Result.Plan.ProposedPromisorEdits...)
			}
			if len(rep.Result.Plan.FetchHead) > 0 {
				res.FetchHeadRecords = append(res.FetchHeadRecords, rep.Result.Plan.FetchHead...)
				if opts.WriteFetchHead && !opts.DryRun && hasFetchHeadSink(opts.FetchHeadSink) {
					if wErr := opts.FetchHeadSink.WriteFetchHead(ctx, rep.Result.Plan.FetchHead, true, opts.LockWaitBound); wErr != nil {
						res.Steps = append(res.Steps, StepRecord{Phase: "fetch-head", Target: rep.Remote, Status: StepFailed, Detail: wErr.Error()})
						return res, wErr
					}
					res.Steps = append(res.Steps, StepRecord{Phase: "fetch-head", Target: rep.Remote, Status: StepCompleted})
				}
			}
		}
		if len(failures) > 0 {
			fetchErr = &MultiFetchError{Failures: failures}
		}
	}

	// Phase 3a: Promisor & bundle-URI configuration edits.
	proposedPromisor := slices.Clone(allPromisorEdits)
	if partialRegRemote != "" && partialRegFilter != "" {
		proposedPromisor = append(
			proposedPromisor,
			transport.ProposedPromisorEdit{
				RemoteName: partialRegRemote,
				Field:      transport.PromisorConfigPromisor,
				Value:      "true",
			},
			transport.ProposedPromisorEdit{
				RemoteName: partialRegRemote,
				Field:      transport.PromisorConfigPartialCloneFilter,
				Value:      partialRegFilter,
			},
		)
	}
	res.ProposedPromisorEdits = proposedPromisor
	res.ProposedBundleURI = proposedBundleURI
	res.ProposedBundleToken = proposedBundleToken
	res.HasProposedBundleToken = hasProposedBundleToken

	if !opts.DryRun && (len(allPromisorEdits) > 0 || partialRegRemote != "" || proposedBundleURI != "" || hasProposedBundleToken) {
		if effCfg != nil && cfgStore == nil {
			cErr := &object.CapabilityUnavailableError{
				Capability: "config-store",
				Subject:    "remotesync.Fetch",
			}
			res.Steps = append(res.Steps, StepRecord{Phase: "config", Status: StepFailed, Detail: cErr.Error()})
			return res, errors.Join(fetchErr, cErr)
		}
		if cfgStore != nil {
			edited, eErr := cfgStore.ApplyPromisorAndBundleEdits(ctx, settings.PromisorAndBundleEditRequest{
				PromisorEdits:         allPromisorEdits,
				RegisterPartialRemote: partialRegRemote,
				PartialFilter:         partialRegFilter,
				BundleURI:             proposedBundleURI,
				BundleCreationToken:   opt.FromCond(proposedBundleToken, hasProposedBundleToken),
				WaitBound:             opts.LockWaitBound,
			})
			if eErr != nil {
				res.Steps = append(res.Steps, StepRecord{Phase: "config", Status: StepFailed, Detail: eErr.Error()})
				return res, errors.Join(fetchErr, eErr)
			}
			res.ConfigApplied = true
			res.EditedConfigKeys = append(res.EditedConfigKeys, edited...)
			res.Steps = append(res.Steps, StepRecord{Phase: "config", Status: StepCompleted})
		}
	}

	// Phase 4: Submodule fetch recursion.
	if effSubMode != SubmoduleFetchNo && hasSubmoduleFetcher(opts.SubmoduleFetcher) {
		subPaths, sErr := opts.SubmoduleFetcher.FetchSubmodules(ctx, SubmoduleFetchInput{
			Mode:        effSubMode,
			Parallelism: effParallel,
			DryRun:      opts.DryRun,
		})
		res.SubmodulePaths = subPaths
		if sErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "submodules", Status: StepFailed, Detail: sErr.Error()})
			return res, errors.Join(fetchErr, sErr)
		}
		res.Steps = append(res.Steps, StepRecord{Phase: "submodules", Status: StepCompleted})
	}

	// Phase 5: Commit-graph writing and post-command maintenance.
	wantWriteCG := opts.WriteCommitGraph.Resolve(fetchCfg.WriteCommitGraph)
	var maintTarget maintenance.Target
	var maintTargetErr error
	if target.repo != nil {
		maintTarget, maintTargetErr = maintenance.ForRepository(target.repo)
	} else {
		maintTarget, maintTargetErr = maintenance.ForStores(target.objs, target.refs, format)
	}
	if wantWriteCG && !opts.DryRun {
		if maintTargetErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "commit-graph", Status: StepFailed, Detail: maintTargetErr.Error()})
			return res, errors.Join(fetchErr, maintTargetErr)
		}
		cgRec, cgErr := maintenance.RunCommitGraph(ctx, maintTarget, maintenance.DefaultCommitGraphTaskOptions())
		res.CommitGraph = &cgRec
		if cgErr != nil && !errors.Is(cgErr, object.ErrCapabilityUnavailable) {
			res.Steps = append(res.Steps, StepRecord{Phase: "commit-graph", Status: StepFailed, Detail: cgErr.Error()})
			return res, errors.Join(fetchErr, cgErr)
		}
		res.Steps = append(res.Steps, StepRecord{Phase: "commit-graph", Status: StepCompleted})
	}

	if opts.PostMaintenance.Mode != maintenance.PostCommandNone && !opts.DryRun {
		if maintTargetErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "maintenance", Status: StepFailed, Detail: maintTargetErr.Error()})
			return res, errors.Join(fetchErr, maintTargetErr)
		}
		postOpts := opts.PostMaintenance
		if opts.Transfer.Refetch {
			if !fetchCfg.GCAutoPackLimitZero && postOpts.Run.Thresholds.GCAutoPackLimit != 0 {
				postOpts.Run.Thresholds.GCAutoPackLimit = 1
			}
			if !fetchCfg.MaintIncrRepackZero && postOpts.Run.Thresholds.IncrementalRepackAuto != 0 {
				postOpts.Run.Thresholds.IncrementalRepackAuto = -1
			}
		}
		pmRes, pmErr := maintenance.RunPostCommand(ctx, maintTarget, postOpts)
		res.PostMaintenance = &pmRes
		if pmErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "maintenance", Status: StepFailed, Detail: pmErr.Error()})
			return res, errors.Join(fetchErr, pmErr)
		}
		res.Steps = append(res.Steps, StepRecord{Phase: "maintenance", Status: StepCompleted})
	}

	return res, fetchErr
}
