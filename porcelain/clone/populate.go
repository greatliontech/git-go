package clone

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
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

// PopulateTarget binds an assembled [repository.Repository] and optional
// [worktree.Worktree] for `.git`-free [Populate] execution.
type PopulateTarget struct {
	repo    *repository.Repository
	wt      *worktree.Worktree
	headRef reference.Name
}

func effectiveWorktreeHead(wt *worktree.Worktree) reference.Name {
	if wt != nil && !wt.HeadRef().IsZero() {
		return wt.HeadRef()
	}
	return reference.MustNewName("HEAD")
}

// ForRepository constructs a [PopulateTarget] over repo, automatically
// attaching repo's primary [worktree.Worktree] when available so non-bare
// repositories support checkout population out of the box alongside bare or
// no-checkout population.
func ForRepository(repo *repository.Repository) (PopulateTarget, error) {
	if repo == nil {
		return PopulateTarget{}, &InvalidOptionsError{
			Operation: "ForRepository",
			Option:    "Repository",
			Reason:    "repository must not be nil",
		}
	}
	if wt, err := repo.Worktree(context.Background()); err == nil && wt != nil {
		return PopulateTarget{repo: repo, wt: wt, headRef: wt.HeadRef()}, nil
	}
	return PopulateTarget{repo: repo, headRef: repo.ImplicitHead()}, nil
}

// ForWorktree constructs a [PopulateTarget] over repo and wt for non-bare
// population with optional checkout.
func ForWorktree(repo *repository.Repository, wt *worktree.Worktree) (PopulateTarget, error) {
	if repo == nil {
		return PopulateTarget{}, &InvalidOptionsError{
			Operation: "ForWorktree",
			Option:    "Repository",
			Reason:    "repository must not be nil",
		}
	}
	if wt == nil {
		return PopulateTarget{}, &InvalidOptionsError{
			Operation: "ForWorktree",
			Option:    "Worktree",
			Reason:    "worktree must not be nil",
		}
	}
	return PopulateTarget{repo: repo, wt: wt, headRef: wt.HeadRef()}, nil
}

// WithHeadRef returns a copy of t whose local head reference name is headRef
// (defaulting to `"HEAD"` when zero), detaching any attached
// [*worktree.Worktree] whose HeadRef differs.
func (t PopulateTarget) WithHeadRef(headRef reference.Name) PopulateTarget {
	if !t.Valid() {
		return PopulateTarget{}
	}
	if headRef.IsZero() {
		headRef = reference.MustNewName("HEAD")
	}
	t.headRef = headRef
	if t.wt != nil && headRef != effectiveWorktreeHead(t.wt) {
		t.wt = nil
	}
	return t
}

// Valid reports whether t carries a non-nil repository.
func (t PopulateTarget) Valid() bool {
	return t.repo != nil
}

// Repository returns t's [repository.Repository].
func (t PopulateTarget) Repository() *repository.Repository {
	return t.repo
}

// Worktree returns t's optional [worktree.Worktree].
func (t PopulateTarget) Worktree() *worktree.Worktree {
	return t.wt
}

// HeadRef returns the effective local head reference name for t, defaulting to
// `"HEAD"` when unset.
func (t PopulateTarget) HeadRef() reference.Name {
	if !t.headRef.IsZero() {
		return t.headRef
	}
	if t.wt != nil {
		return effectiveWorktreeHead(t.wt)
	}
	if t.repo != nil && !t.repo.ImplicitHead().IsZero() {
		return t.repo.ImplicitHead()
	}
	return reference.MustNewName("HEAD")
}

// BranchScope selects whether [Populate] and [Clone] fetch and map only the
// selected primary branch/tag or all branches.
type BranchScope uint8

const (
	// BranchScopeDefault selects single-branch when shallow depth/since/exclude
	// is active, and all-branches otherwise.
	BranchScopeDefault BranchScope = iota
	// BranchScopeSingle fetches and maps only the selected primary branch or tag.
	BranchScopeSingle
	// BranchScopeAll fetches and maps all branches even when shallow depth is active.
	BranchScopeAll
)

// Valid reports whether s is a defined [BranchScope].
func (s BranchScope) Valid() bool {
	return s <= BranchScopeAll
}

// String returns `"default"`, `"single"`, or `"all"`.
func (s BranchScope) String() string {
	switch s {
	case BranchScopeDefault:
		return "default"
	case BranchScopeSingle:
		return "single"
	case BranchScopeAll:
		return "all"
	default:
		return fmt.Sprintf("branch-scope(%d)", uint8(s))
	}
}

type cloneSourceKind uint8

const (
	cloneSourceInvalid cloneSourceKind = iota
	cloneSourceURL
	cloneSourceDir
	cloneSourcePeer
	cloneSourceLocal
)

// Source identifies the upstream source for store-agnostic [Populate] and root
// `git.CloneInto`.
type Source struct {
	kind       cloneSourceKind
	rawAddress string
	peer       transport.Peer
	localOpts  transport.LocalPeerOptions
	headRef    reference.Name
}

// FromURL constructs a [Source] that dials rawURL via `opts.Dial`.
// An empty rawURL yields an invalid [Source].
func FromURL(rawURL string) Source {
	if rawURL == "" {
		return Source{}
	}
	return Source{
		kind:       cloneSourceURL,
		rawAddress: rawURL,
	}
}

// FromDir constructs a [Source] that dials a local repository directory
// path via `opts.Dial` (using the registered `"file"` carrier). An empty path
// yields an invalid [Source].
func FromDir(path string) Source {
	if path == "" {
		return Source{}
	}
	return Source{
		kind:       cloneSourceDir,
		rawAddress: path,
	}
}

// FromPeer constructs a [Source] over an already-connected [transport.Peer].
// A nil peer yields an invalid [Source].
func FromPeer(peer transport.Peer) Source {
	if peer == nil {
		return Source{}
	}
	return Source{
		kind: cloneSourcePeer,
		peer: peer,
	}
}

// FromRepository constructs an in-process [Source] over repo's object,
// reference, shallow, promisor, and accelerator capabilities without wire
// serialization (`transport.Local`). A nil repo yields an invalid [Source].
func FromRepository(repo *repository.Repository) Source {
	if repo == nil || repo.Objects() == nil || repo.References() == nil {
		return Source{}
	}
	rawRefs := repo.RawReferences()
	if rawRefs == nil {
		rawRefs = repo.References()
	}
	lpOpts := transport.DefaultLocalPeerOptions()
	lpOpts.Format = repo.Format()
	lpOpts.Objects = repo.Objects()
	lpOpts.References = rawRefs
	lpOpts.AllReferences = rawRefs
	lpOpts.Worktrees = repo
	if sh, ok := object.UnwrapAs[shallow.Store](repo.Objects()); ok {
		lpOpts.Shallow = sh
	}
	if pm, ok := object.UnwrapAs[promisor.Source](repo.Objects()); ok {
		lpOpts.Promisor = pm
	}
	if ga, ok := object.UnwrapAs[revision.GraphAccelerator](repo.Objects()); ok {
		lpOpts.GraphAccelerator = ga
	}
	if ra, ok := object.UnwrapAs[revision.ObjectReachabilityAccelerator](repo.Objects()); ok {
		lpOpts.ReachabilityAccelerator = ra
	}
	return Source{
		kind:      cloneSourceLocal,
		localOpts: lpOpts,
		headRef:   repo.ImplicitHead(),
	}
}

// FromStores constructs an in-process [Source] over narrow object-reading
// and reference-listing capabilities without wire serialization
// (`transport.Local`). A nil objs or refs yields an invalid [Source].
func FromStores(objs object.Reader, refs transport.ReferenceSource) Source {
	if objs == nil || refs == nil {
		return Source{}
	}
	rawRefs := refs
	if st, ok := refs.(reference.Store); ok {
		if rv := reference.RawView(st); rv != nil {
			rawRefs = rv
		}
	}
	lpOpts := transport.DefaultLocalPeerOptions()
	lpOpts.Objects = objs
	lpOpts.References = rawRefs
	lpOpts.AllReferences = rawRefs
	if sh, ok := object.UnwrapAs[shallow.Store](objs); ok {
		lpOpts.Shallow = sh
	}
	if pm, ok := object.UnwrapAs[promisor.Source](objs); ok {
		lpOpts.Promisor = pm
	}
	if ga, ok := object.UnwrapAs[revision.GraphAccelerator](objs); ok {
		lpOpts.GraphAccelerator = ga
	}
	if ra, ok := object.UnwrapAs[revision.ObjectReachabilityAccelerator](objs); ok {
		lpOpts.ReachabilityAccelerator = ra
	}
	return Source{
		kind:      cloneSourceLocal,
		localOpts: lpOpts,
	}
}

// FromWorktree constructs an in-process [Source] over wt's object store,
// reference store, and per-worktree head reference without wire serialization
// (`transport.Local`). A nil wt yields an invalid [Source].
func FromWorktree(wt *worktree.Worktree) Source {
	if wt == nil || wt.Objects() == nil || wt.References() == nil {
		return Source{}
	}
	s := FromStores(wt.Objects(), wt.References())
	s.localOpts.Format = wt.Format()
	s.headRef = wt.HeadRef()
	return s
}

// WithHeadRef returns a copy of s whose advertised `"HEAD"` reference is read
// from headRef when s is an in-process store or repository [Source].
func (s Source) WithHeadRef(headRef reference.Name) Source {
	if !s.Valid() {
		return Source{}
	}
	s.headRef = headRef
	return s
}

// HeadRef returns s's effective source head reference name, defaulting to
// `"HEAD"` when unset.
func (s Source) HeadRef() reference.Name {
	if !s.headRef.IsZero() {
		return s.headRef
	}
	return reference.MustNewName("HEAD")
}

// Valid reports whether s names a configured upstream source.
func (s Source) Valid() bool {
	return s.kind != cloneSourceInvalid
}

func hasCommitterIdentity(id object.Identity) bool {
	return id != (object.Identity{})
}

// EventKind classifies events emitted during [Populate] and [Clone].
type EventKind uint8

const (
	// EventPhaseStart reports the start of a population or clone phase.
	EventPhaseStart EventKind = iota + 1
	// EventPhaseComplete reports completion of a population or clone phase.
	EventPhaseComplete
	// EventNotice reports an actionable non-fatal notice.
	EventNotice
	// EventTransport forwards a low-level transport event.
	EventTransport
)

// Valid reports whether k is a defined non-zero [EventKind].
func (k EventKind) Valid() bool {
	return k >= EventPhaseStart && k <= EventTransport
}

// String returns the canonical hyphenated name of k.
func (k EventKind) String() string {
	switch k {
	case 0:
		return "unset"
	case EventPhaseStart:
		return "phase-start"
	case EventPhaseComplete:
		return "phase-complete"
	case EventNotice:
		return "notice"
	case EventTransport:
		return "transport"
	default:
		return fmt.Sprintf("event-kind(%d)", uint8(k))
	}
}

// Event carries phase, notice, or underlying transport event data to an
// [EventSink].
type Event struct {
	Kind      EventKind
	Operation string
	Phase     string
	Message   string
	Transport *transport.Event
}

// EventSink observes ordered execution and dependency events during [Populate]
// and [Clone].
type EventSink interface {
	OnEvent(ctx context.Context, event Event)
}

// EventSinkFunc adapts a function to [EventSink]. A nil EventSinkFunc is a
// no-op.
type EventSinkFunc func(ctx context.Context, event Event)

// OnEvent invokes f when non-nil.
func (f EventSinkFunc) OnEvent(ctx context.Context, event Event) {
	if ctx == nil {
		panic("clone: nil context.Context in EventSinkFunc.OnEvent is misuse")
	}
	if f == nil {
		return
	}
	f(ctx, event)
}

func emitCloneEvent(ctx context.Context, sink EventSink, ev Event) {
	if sink == nil {
		return
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return
	}
	sink.OnEvent(ctx, ev)
}

func emitCloneEventSync(ctx context.Context, sink EventSink, mu *sync.Mutex, ev Event) {
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	emitCloneEvent(ctx, sink, ev)
}

func adaptCloneTransportEvents(ctx context.Context, op, phase string, sink EventSink, notices *[]string) transport.EventSink {
	var mu sync.Mutex
	return adaptCloneTransportEventsSync(ctx, op, phase, sink, &mu, notices)
}

func adaptCloneTransportEventsSync(ctx context.Context, op, phase string, sink EventSink, mu *sync.Mutex, notices *[]string) transport.EventSink {
	return transport.EventSinkFunc(func(tev transport.Event) {
		ev := Event{
			Kind:      EventTransport,
			Operation: op,
			Phase:     cmp.Or(tev.Phase, phase),
			Message:   string(tev.Message),
			Transport: &tev,
		}
		if mu != nil {
			mu.Lock()
			if tev.Kind == transport.EventNotice && len(tev.Message) > 0 && notices != nil {
				*notices = append(*notices, string(tev.Message))
			}
			emitCloneEvent(ctx, sink, ev)
			mu.Unlock()
			return
		}
		if tev.Kind == transport.EventNotice && len(tev.Message) > 0 && notices != nil {
			*notices = append(*notices, string(tev.Message))
		}
		emitCloneEvent(ctx, sink, ev)
	})
}

// ProposedConfig holds the structured remote, promisor, bundle-URI, branch
// tracking, and submodule configuration settings computed by [Populate] without
// requiring an on-disk `.gitconfig` file.
type ProposedConfig struct {
	RemoteName             string
	RemoteURL              string
	FetchSpecs             []string
	Mirror                 bool
	TagMode                settings.TagFollowMode
	Promisor               bool
	PartialCloneFilter     string
	PromisorEdits          []transport.ProposedPromisorEdit
	BundleURI              string
	BundleCreationToken    uint64
	HasBundleCreationToken bool
	BranchShortName        string
	BranchRemote           string
	BranchMerge            string
	SubmoduleActive        []string
	SubmoduleRecurse       bool
}

// PopulateOptions configures store-agnostic [Populate] using plain scalar
// fields paired with [DefaultPopulateOptions].
type PopulateOptions struct {
	DisplaySourceURL      string
	Dial                  transport.DialOptions
	Transfer              remote.FetchTransferOptions
	RemoteName            string
	InitialBranch         reference.Name
	Branch                string
	BranchRef             reference.Name
	Revision              string
	RevisionID            object.ID
	Bare                  bool
	Mirror                bool
	NoCheckout            bool
	BranchScope           BranchScope
	TagMode               settings.TagFollowMode
	Sparse                bool
	ObjectsAlreadyAdopted bool
	RecurseSubmodules     bool
	RecursePathspecs      []string
	StickyRecursiveClone  bool
	SubmoduleResolver     submodule.Resolver
	SubmoduleConfig       submodule.ConfigStore
	SubmoduleCloner       submodule.Cloner
	SubmoduleJobs         int
	RemoteSubmodules      bool
	ShallowSubmodules     bool
	FilterSubmodules      bool
	BeforeCheckout        func(ctx context.Context, proposed ProposedConfig) error
	Validator             reference.Validator
	GlobCompiler          pattern.GlobCompiler
	SparsePatternParser   pattern.PathPatternParser
	Committer             object.Identity
	HistoryMessage        string
	CheckoutLockWaitBound time.Duration
	Events                EventSink
}

func defaultPopulateDialOptions() transport.DialOptions {
	dial := transport.DefaultDialOptions()
	dial.UserInitiated = true
	dial.Carriers = remote.NewPureGoNetworkCarriers()
	return dial
}

// DefaultPopulateOptions returns standard hermetic [PopulateOptions] with
// `RemoteName: "origin"`, `InitialBranch: "refs/heads/master"`, pure-Go network
// transport carriers (`http`, `https`, `ftp`, `ftps`, `git`), and
// [remote.DefaultFetchTransferOptions].
func DefaultPopulateOptions() PopulateOptions {
	return PopulateOptions{
		RemoteName:          "origin",
		InitialBranch:       reference.MustNewName("refs/heads/master"),
		Dial:                defaultPopulateDialOptions(),
		Transfer:            remote.DefaultFetchTransferOptions(),
		SparsePatternParser: wildmatch.PathPatternParser(wildmatch.DefaultPathPatternOptions()),
	}
}

// PopulateResult summarizes the completed phases, `HEAD` attachment, fetch/ref
// outcomes, checkout result, and [ProposedConfig] of [Populate].
type PopulateResult struct {
	RemoteName            string
	HeadRef               reference.Value
	HeadDetached          bool
	HeadUnborn            bool
	EmptyRemote           bool
	RemoteHeadUnavailable bool
	BundleBootstrap       *remote.BundleBootstrapCompositionResult
	Fetch                 *remote.FetchResult
	Outcomes              []remote.CandidateOutcome
	ShallowBoundary       []object.ID
	Checkout              *worktree.CheckoutResult
	SubmoduleInit         *submodule.InitResult
	SubmoduleUpdate       *submodule.UpdateResult
	ProposedConfig        ProposedConfig
	Notices               []string
}

func isNilSubmoduleResolver(r submodule.Resolver) bool {
	if r == nil {
		return true
	}
	if fn, ok := r.(submodule.ResolverFunc); ok && fn == nil {
		return true
	}
	return false
}

func resolveCloneEffectiveFilterSpec(op string, tr remote.FetchTransferOptions) (string, error) {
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

func validateTargetSelectionOptions(op string, branch string, branchRef reference.Name, rev string, revID object.ID, mirror bool) error {
	count := 0
	if branch != "" {
		count++
	}
	if !branchRef.IsZero() {
		count++
	}
	if rev != "" {
		count++
	}
	if revID.IsSet() {
		count++
	}
	if count > 1 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Branch/Revision",
			Reason:    "at most one of Branch, BranchRef, Revision, or RevisionID may be specified",
		}
	}
	if !branchRef.IsZero() {
		raw := branchRef.String()
		if !strings.HasPrefix(raw, "refs/heads/") && !strings.HasPrefix(raw, "refs/tags/") {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "BranchRef",
				Value:     raw,
				Reason:    "BranchRef must be under refs/heads/ or refs/tags/",
			}
		}
	}
	if revID.IsSet() {
		if revID.IsNull() || !revID.Format().Valid() {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "RevisionID",
				Value:     revID.String(),
				Reason:    "RevisionID must be a valid non-null object ID",
			}
		}
		if mirror {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "RevisionID",
				Reason:    "target RevisionID cannot be combined with Mirror mode",
			}
		}
	}
	if rev != "" && mirror {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Revision",
			Reason:    "target Revision cannot be combined with Mirror mode",
		}
	}
	return nil
}

func validatePopulateOptions(op string, src Source, opts PopulateOptions) (string, error) {
	if !src.Valid() {
		return "", &InvalidOptionsError{Operation: op, Option: "Source", Reason: "Source is invalid"}
	}
	if !opts.BranchScope.Valid() {
		return "", &InvalidOptionsError{Operation: op, Option: "BranchScope", Value: opts.BranchScope.String(), Reason: "unknown BranchScope"}
	}
	if !opts.TagMode.Valid() {
		return "", &InvalidOptionsError{Operation: op, Option: "TagMode", Reason: "unknown TagFollowMode"}
	}
	if opts.Transfer.Depth.Deepen < 0 {
		return "", &InvalidOptionsError{Operation: op, Option: "Transfer.Depth.Deepen", Value: fmt.Sprintf("%d", opts.Transfer.Depth.Deepen), Reason: "Deepen must be non-negative"}
	}
	if opts.CheckoutLockWaitBound < 0 {
		return "", &InvalidOptionsError{Operation: op, Option: "CheckoutLockWaitBound", Reason: "CheckoutLockWaitBound must be non-negative"}
	}
	if fn, ok := opts.SparsePatternParser.(pattern.PathPatternParserFunc); ok && fn == nil {
		return "", &InvalidOptionsError{Operation: op, Option: "SparsePatternParser", Reason: "typed-nil PathPatternParserFunc"}
	}
	effFilter, fErr := resolveCloneEffectiveFilterSpec(op, opts.Transfer)
	if fErr != nil {
		return "", fErr
	}
	if err := validateTargetSelectionOptions(op, opts.Branch, opts.BranchRef, opts.Revision, opts.RevisionID, opts.Mirror); err != nil {
		return "", err
	}
	hasTransferDepth := opts.Transfer.Depth.Deepen > 0 || opts.Transfer.Depth.DeepenSince.IsSet() || len(opts.Transfer.Depth.DeepenNot) > 0
	if opts.Transfer.BundleURI != "" && hasTransferDepth {
		return "", &InvalidOptionsError{
			Operation: op,
			Option:    "Transfer.BundleURI",
			Reason:    "explicit BundleURI cannot be combined with shallow depth options",
		}
	}
	rName := cmp.Or(opts.RemoteName, "origin")
	if rName == "" || strings.HasPrefix(rName, "-") || strings.ContainsAny(rName, ": \t\r\n\x00\\") {
		return "", &InvalidOptionsError{Operation: op, Option: "RemoteName", Value: rName, Reason: "invalid RemoteName"}
	}
	if _, err := refspec.Parse("+refs/heads/*:refs/remotes/"+rName+"/*", refspec.ModeFetch, object.SHA1); err != nil {
		return "", &InvalidOptionsError{Operation: op, Option: "RemoteName", Value: rName, Cause: err}
	}
	if opts.SubmoduleJobs < 0 {
		return "", &InvalidOptionsError{
			Operation: op,
			Option:    "SubmoduleJobs",
			Value:     fmt.Sprintf("%d", opts.SubmoduleJobs),
			Reason:    "SubmoduleJobs must be non-negative",
		}
	}
	if opts.FilterSubmodules {
		if !opts.RecurseSubmodules {
			return "", &InvalidOptionsError{
				Operation: op,
				Option:    "FilterSubmodules",
				Reason:    "FilterSubmodules requires RecurseSubmodules",
			}
		}
		if effFilter == "" {
			return "", &InvalidOptionsError{
				Operation: op,
				Option:    "FilterSubmodules",
				Reason:    "FilterSubmodules requires an object filter",
			}
		}
	}
	effBare := opts.Bare || opts.Mirror
	if opts.RecurseSubmodules && !effBare && !opts.NoCheckout {
		if isNilSubmoduleResolver(opts.SubmoduleResolver) {
			return "", &InvalidOptionsError{
				Operation: op,
				Option:    "SubmoduleResolver",
				Reason:    "SubmoduleResolver is required when RecurseSubmodules is true",
			}
		}
		if opts.SubmoduleConfig == nil {
			return "", &InvalidOptionsError{
				Operation: op,
				Option:    "SubmoduleConfig",
				Reason:    "SubmoduleConfig is required when RecurseSubmodules is true",
			}
		}
	}
	return effFilter, nil
}

func canonicalSubmoduleActiveSpecs(rawSpecs []string) []string {
	if len(rawSpecs) == 0 {
		return []string{"."}
	}
	cleaned := make([]string, 0, len(rawSpecs))
	seen := make(map[string]bool, len(rawSpecs))
	for _, s := range rawSpecs {
		v := cmp.Or(s, ".")
		if !seen[v] {
			seen[v] = true
			cleaned = append(cleaned, v)
		}
	}
	slices.Sort(cleaned)
	return cleaned
}

// Populate populates any assembled [repository.Repository] and optional
// [worktree.Worktree] from src without requiring an on-disk `.git` directory or
// `.gitconfig` file, returning structured [ProposedConfig] alongside fetch,
// reference, and checkout outcomes.
func Populate(ctx context.Context, src Source, target PopulateTarget, opts PopulateOptions) (PopulateResult, error) {
	if ctx == nil {
		panic("clone: nil context.Context in Populate is misuse")
	}
	if !target.Valid() {
		return PopulateResult{}, &InvalidOptionsError{Operation: "Populate", Option: "Target", Reason: "PopulateTarget requires a non-nil Repository"}
	}
	effFilter, err := validatePopulateOptions("Populate", src, opts)
	if err != nil {
		return PopulateResult{}, err
	}
	if !(opts.Bare || opts.Mirror) && !opts.NoCheckout && target.Worktree() == nil {
		return PopulateResult{}, &InvalidOptionsError{
			Operation: "Populate",
			Option:    "Target",
			Reason:    "non-bare checkout population requires clone.ForWorktree or Bare/NoCheckout",
		}
	}
	repo := target.Repository()
	wt := target.Worktree()
	format := repo.Format()
	if opts.RevisionID.IsSet() && opts.RevisionID.Format() != format {
		return PopulateResult{}, &object.FormatMismatchError{
			Expected: format,
			Actual:   opts.RevisionID.Format(),
		}
	}
	if err := ctx.Err(); err != nil {
		return PopulateResult{}, err
	}

	targetHeadRef := target.HeadRef()
	objs := repo.Objects()
	refs := repo.References()
	reg, _ := repo.RequireRegistry("Populate")

	remoteName := cmp.Or(opts.RemoteName, "origin")
	effBare := opts.Bare || opts.Mirror
	initBranch := opts.InitialBranch
	if initBranch.IsZero() {
		initBranch = reference.MustNewName("refs/heads/master")
	}
	rawSrcAddr := ""
	if src.kind == cloneSourceURL || src.kind == cloneSourceDir {
		rawSrcAddr = src.rawAddress
	}
	srcSpell := cmp.Or(opts.DisplaySourceURL, rawSrcAddr, "peer")
	histMsg := cmp.Or(opts.HistoryMessage, "clone: from "+srcSpell)

	res := PopulateResult{
		RemoteName: remoteName,
	}
	res.ProposedConfig.RemoteName = remoteName
	res.ProposedConfig.RemoteURL = cmp.Or(opts.DisplaySourceURL, rawSrcAddr)
	if opts.Mirror {
		res.ProposedConfig.Mirror = true
	}
	if opts.TagMode == settings.TagsNone || opts.TagMode == settings.TagsAll {
		res.ProposedConfig.TagMode = opts.TagMode
	}
	if opts.RecurseSubmodules {
		res.ProposedConfig.SubmoduleActive = canonicalSubmoduleActiveSpecs(opts.RecursePathspecs)
		if opts.StickyRecursiveClone {
			res.ProposedConfig.SubmoduleRecurse = true
		}
	}

	effRejectShallow := opts.Transfer.RejectShallowRemote
	effDepth := opts.Transfer.Depth
	hasExplicitDepth := effDepth.Deepen > 0 || effDepth.DeepenSince.IsSet() || len(effDepth.DeepenNot) > 0

	headUpdateCtx := ctx
	if wt != nil {
		headUpdateCtx = worktree.WithOwnUpdate(ctx, wt)
	} else {
		headUpdateCtx = reference.WithAllowCheckedOut(ctx)
	}

	var eventsMu sync.Mutex

	// Optional Bundle-URI bootstrap.
	var bundleTips []transport.NamedTip
	if opts.Transfer.BundleURI != "" && !opts.ObjectsAlreadyAdopted {
		bOpts := remote.DefaultBundleBootstrapExecutionOptions()
		bOpts.Format = format
		bOpts.Bootstrap.URI = opts.Transfer.BundleURI
		bOpts.Bootstrap.Opener = opts.Transfer.BundleOpener
		bOpts.Bootstrap.KeepPack = opts.Transfer.KeepPack
		bOpts.Bootstrap.SavedCreationToken = opts.Transfer.SavedBundleCreationToken
		bOpts.Bootstrap.URLPolicy = cmp.Or(opts.Transfer.BundleURLPolicy, opts.Dial.URLPolicy)
		bOpts.Bootstrap.SchemePolicy = cmp.Or(opts.Transfer.BundleSchemePolicy, opts.Dial.SchemePolicy)
		bOpts.Bootstrap.ConfigEditor = remote.BundleConfigEditorFunc(func(_ context.Context, update remote.BundleConfigUpdate) error {
			if update.BundleURI != "" {
				res.ProposedConfig.BundleURI = update.BundleURI
			}
			if update.HasCreationToken {
				res.ProposedConfig.BundleCreationToken = update.CreationToken
				res.ProposedConfig.HasBundleCreationToken = true
			}
			return nil
		})
		bOpts.Objects = objs
		bOpts.Persister = objs
		if pub, ok := object.UnwrapAs[pack.IndexedPackPublisher](objs); ok {
			bOpts.Publisher = pub
		}
		if sh, ok := object.UnwrapAs[shallow.Source](objs); ok {
			bOpts.Shallow = sh
		}
		if pm, ok := object.UnwrapAs[promisor.Persister](objs); ok {
			bOpts.Promisor = pm
		}
		bOpts.LocalReferences = refs
		bOpts.Updater = refs
		bOpts.Validator = opts.Validator
		bOpts.Committer = opts.Committer
		bOpts.Events = adaptCloneTransportEventsSync(ctx, "Populate", "bundle-bootstrap", opts.Events, &eventsMu, &res.Notices)

		bRes, bErr := remote.ExecuteBundleBootstrap(ctx, bOpts)
		res.BundleBootstrap = &bRes
		if bErr != nil {
			return res, bErr
		}
		bundleTips = slices.Clone(bRes.InstalledTips)
	}

	// Open transport peer once so ListRefs + Fetch share a single connection.
	var (
		peer      transport.Peer
		ownedPeer bool
	)
	switch src.kind {
	case cloneSourcePeer:
		peer = src.peer
	case cloneSourceLocal:
		lpOpts := src.localOpts
		if !lpOpts.Format.Valid() {
			lpOpts.Format = format
		}
		if !src.headRef.IsZero() && src.headRef.String() != "HEAD" && lpOpts.References != nil {
			lpOpts.References = remote.HeadAliasedReferenceSource(lpOpts.References, src.headRef)
		}
		lpOpts.Events = adaptCloneTransportEventsSync(ctx, "Populate", "local-peer", opts.Events, &eventsMu, &res.Notices)
		lp, lpErr := transport.Local(lpOpts)
		if lpErr != nil {
			return res, lpErr
		}
		peer = lp
		ownedPeer = true
		defer func() {
			if ownedPeer {
				_ = peer.Close()
			}
		}()
	default:
		dialTarget := src.rawAddress
		if src.kind == cloneSourceDir {
			dialTarget = remote.LocalDirDialTarget(dialTarget)
		}
		dOpts := opts.Dial
		dOpts.Events = adaptCloneTransportEventsSync(ctx, "Populate", "dial", opts.Events, &eventsMu, &res.Notices)
		opened, dErr := transport.Dial(ctx, dialTarget, dOpts)
		if dErr != nil {
			return res, dErr
		}
		peer = opened
		ownedPeer = true
		defer func() {
			if ownedPeer {
				_ = peer.Close()
			}
		}()
	}

	lsOpts := transport.DefaultListRefsOptions()
	lsOpts.Service = transport.ServiceUploadPack
	lsOpts.Symrefs = true
	lsOpts.Peel = true
	lsOpts.Wire = opts.Transfer.Wire
	lsOpts.Events = adaptCloneTransportEventsSync(ctx, "Populate", "list-refs", opts.Events, &eventsMu, &res.Notices)
	listing, lErr := peer.ListRefs(ctx, lsOpts)
	if lErr != nil {
		return res, lErr
	}
	if listing.Format.Valid() && listing.Format != format {
		return res, &object.FormatMismatchError{
			Expected: format,
			Actual:   listing.Format,
		}
	}
	if effRejectShallow && !hasExplicitDepth && len(listing.Shallow) > 0 {
		return res, &PreconditionFailedError{
			Operation: "Populate",
			Check:     "reject-shallow",
			Subject:   srcSpell,
			Reason:    "source repository is shallow and reject-shallow is enabled",
		}
	}

	// Index advertised references.
	var (
		hasAnyNonNullRef bool
		advHead          *transport.ServedRef
		byName           = make(map[string]transport.ServedRef, len(listing.Refs))
	)
	for i := range listing.Refs {
		sr := listing.Refs[i]
		if sr.Name.String() == "HEAD" {
			advHead = &listing.Refs[i]
			if !sr.ID.IsAbsent() {
				hasAnyNonNullRef = true
			}
			continue
		}
		if !sr.ID.IsAbsent() {
			hasAnyNonNullRef = true
			byName[sr.Name.String()] = sr
		}
	}

	var singleBranch bool
	switch opts.BranchScope {
	case BranchScopeSingle:
		singleBranch = true
	case BranchScopeAll:
		singleBranch = false
	default:
		singleBranch = hasExplicitDepth
	}

	var logInput opt.Val[reflog.Input]
	if hasCommitterIdentity(opts.Committer) {
		logInput = opt.Of(reflog.Input{
			Committer: opts.Committer,
			Message:   histMsg,
		})
	}

	buildFetchCommon := func() remote.FetchOptions {
		fo := remote.DefaultFetchOptions()
		fo.Format = format
		fo.Peer = peer
		fo.RemoteURL = cmp.Or(rawSrcAddr, opts.DisplaySourceURL, "peer")
		fo.HeadRef = targetHeadRef
		fo.Dial = opts.Dial
		fo.Transfer = opts.Transfer
		fo.Transfer.CloneMode = true
		fo.Transfer.Depth = effDepth
		fo.Transfer.RejectShallowRemote = effRejectShallow
		if opts.Transfer.BundleURI != "" {
			fo.Transfer.BundleURI = ""
			fo.Transfer.EnableBundleURI = false
		}
		if len(bundleTips) > 0 {
			fo.Transfer.LocalTips = append(slices.Clone(fo.Transfer.LocalTips), bundleTips...)
		}
		if effFilter != "" {
			fo.Transfer.Filter = revision.ObjectFilter{}
			fo.Transfer.FilterSpec = effFilter
		}
		fo.Remote = remote.Default()
		fo.Remote.Name = remoteName
		fo.Remote.FollowRemoteHEAD = settings.FollowRemoteHeadNever
		fo.Objects = objs
		fo.Persister = objs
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
		fo.LocalReferences = refs
		fo.Updater = refs
		fo.Validator = opts.Validator
		fo.Registry = reg
		fo.GlobCompiler = opts.GlobCompiler
		fo.SparsePatternParser = opts.SparsePatternParser
		fo.Force = true
		fo.UpdateHeadOK = true
		fo.Committer = opts.Committer
		fo.ReflogActionPrefix = "clone"
		fo.Events = adaptCloneTransportEventsSync(ctx, "Populate", "fetch", opts.Events, &eventsMu, &res.Notices)
		return fo
	}

	recordPartialConfig := func(fRes *remote.FetchResult) {
		if effFilter != "" {
			res.ProposedConfig.Promisor = true
			res.ProposedConfig.PartialCloneFilter = effFilter
		}
		if fRes != nil && len(fRes.Plan.ProposedPromisorEdits) > 0 {
			res.ProposedConfig.PromisorEdits = slices.Clone(fRes.Plan.ProposedPromisorEdits)
		}
	}

	// Case A: Target-revision clone.
	if opts.Revision != "" || opts.RevisionID.IsSet() {
		var revID object.ID
		if opts.RevisionID.IsSet() {
			revID = opts.RevisionID
		} else if sr, ok := byName[opts.Revision]; ok {
			revID = sr.ID
		} else if sr, ok := byName["refs/heads/"+opts.Revision]; ok {
			revID = sr.ID
		} else if sr, ok := byName["refs/tags/"+opts.Revision]; ok {
			revID = sr.ID
		} else if opts.Revision == "HEAD" && advHead != nil && !advHead.ID.IsAbsent() {
			revID = advHead.ID
		} else if parsedID, pErr := object.ParseID(format, opts.Revision); pErr == nil {
			revID = parsedID
		} else {
			return res, &PreconditionFailedError{
				Operation: "Populate",
				Check:     "revision-resolvable",
				Subject:   opts.Revision,
				Reason:    fmt.Sprintf("remote revision %q not found", opts.Revision),
			}
		}

		needFetch := !opts.ObjectsAlreadyAdopted
		if opts.ObjectsAlreadyAdopted {
			if has, hErr := objs.Has(ctx, revID); hErr != nil || !has {
				needFetch = true
			}
		}
		if needFetch {
			fo := buildFetchCommon()
			fo.TagMode = remote.TagOverrideNone
			sp, sErr := refspec.Parse(revID.String(), refspec.ModeFetch, format)
			if sErr != nil {
				return res, sErr
			}
			fo.ExplicitSpecs = []refspec.Spec{sp}
			fRes, fErr := remote.ExecuteFetch(ctx, fo)
			res.Fetch = &fRes
			res.Outcomes = slices.Clone(fRes.Outcomes)
			if fErr != nil {
				if effRejectShallow && errors.Is(fErr, transport.ErrShallowRemoteRefused) {
					return res, &PreconditionFailedError{
						Operation: "Populate",
						Check:     "reject-shallow",
						Subject:   srcSpell,
						Cause:     fErr,
					}
				}
				return res, fErr
			}
			recordPartialConfig(&fRes)
		}

		peeledCommit, pErr := remote.PeelCommitInStore(ctx, objs, revID)
		if pErr != nil {
			return res, pErr
		}
		if uErr := reflog.Apply(headUpdateCtx, refs, reflog.BatchUpdate{
			Name:    targetHeadRef,
			Old:     reference.ExpectAny(),
			New:     reference.SetDirect(peeledCommit.ID()),
			NoDeref: true,
			Log:     logInput,
		}); uErr != nil {
			return res, uErr
		}
		res.HeadRef = reference.MustDirect(peeledCommit.ID())
		res.HeadDetached = true
	} else if !hasAnyNonNullRef {
		// Case B: Empty remote.
		res.EmptyRemote = true
		res.HeadUnborn = true
		note := "warning: You appear to have cloned an empty repository."
		eventsMu.Lock()
		res.Notices = append(res.Notices, note)
		eventsMu.Unlock()
		emitCloneEventSync(ctx, opts.Events, &eventsMu, Event{Kind: EventNotice, Operation: "Populate", Phase: "list-refs", Message: note})

		unbornBranch := initBranch
		if !opts.BranchRef.IsZero() {
			if !strings.HasPrefix(opts.BranchRef.String(), "refs/heads/") {
				return res, &PreconditionFailedError{
					Operation: "Populate",
					Check:     "branch-or-tag-exists",
					Subject:   opts.BranchRef.String(),
					Reason:    fmt.Sprintf("remote tag %s not found in empty upstream %s", opts.BranchRef, remoteName),
				}
			}
			unbornBranch = opts.BranchRef
		} else if opts.Branch != "" {
			bRef, bErr := reference.NewName("refs/heads/" + strings.TrimPrefix(opts.Branch, "refs/heads/"))
			if bErr != nil {
				return res, &InvalidOptionsError{Operation: "Populate", Option: "Branch", Value: opts.Branch, Cause: bErr}
			}
			unbornBranch = bRef
		} else if advHead != nil && strings.HasPrefix(advHead.SymrefTarget.String(), "refs/heads/") {
			unbornBranch = advHead.SymrefTarget
		}

		if uErr := reflog.Apply(headUpdateCtx, refs, reflog.BatchUpdate{
			Name:    targetHeadRef,
			Old:     reference.ExpectAny(),
			New:     reference.SetSymbolic(unbornBranch),
			NoDeref: true,
		}); uErr != nil {
			return res, uErr
		}
		res.HeadRef = reference.MustSymbolic(unbornBranch)

		if opts.Mirror {
			res.ProposedConfig.FetchSpecs = []string{"+refs/*:refs/*"}
		} else if !effBare {
			shortBr := strings.TrimPrefix(unbornBranch.String(), "refs/heads/")
			if singleBranch {
				res.ProposedConfig.FetchSpecs = []string{"+refs/heads/" + shortBr + ":refs/remotes/" + remoteName + "/" + shortBr}
			} else {
				res.ProposedConfig.FetchSpecs = []string{"+refs/heads/*:refs/remotes/" + remoteName + "/*"}
			}
			res.ProposedConfig.BranchShortName = shortBr
			res.ProposedConfig.BranchRemote = remoteName
			res.ProposedConfig.BranchMerge = unbornBranch.String()
		}
		if !opts.ObjectsAlreadyAdopted {
			recordPartialConfig(nil)
		}
	} else {
		// Case C: Non-empty ordinary, bare, or mirror clone.
		var (
			selectedBranch reference.Name // `refs/heads/<B>` when attached
			selectedTag    reference.Name // `refs/tags/<T>` when requested Branch matched a tag
			unbornFallback reference.Name // unborn remote HEAD symref or initBranch when remote HEAD unavailable
			detachedCommit object.ID
			isDetached     bool
		)

		if !opts.BranchRef.IsZero() {
			rawWant := opts.BranchRef.String()
			if sr, ok := byName[rawWant]; ok {
				if strings.HasPrefix(rawWant, "refs/heads/") {
					selectedBranch = sr.Name
				} else {
					selectedTag = sr.Name
					isDetached = true
				}
			} else {
				return res, &PreconditionFailedError{
					Operation: "Populate",
					Check:     "branch-or-tag-exists",
					Subject:   rawWant,
					Reason:    fmt.Sprintf("remote reference %s not found in upstream %s", rawWant, remoteName),
				}
			}
		} else if opts.Branch != "" {
			shortWant := strings.TrimPrefix(strings.TrimPrefix(opts.Branch, "refs/heads/"), "refs/tags/")
			if sr, ok := byName["refs/heads/"+shortWant]; ok {
				selectedBranch = sr.Name
			} else if sr, ok := byName["refs/tags/"+shortWant]; ok {
				selectedTag = sr.Name
				isDetached = true
			} else {
				return res, &PreconditionFailedError{
					Operation: "Populate",
					Check:     "branch-or-tag-exists",
					Subject:   opts.Branch,
					Reason:    fmt.Sprintf("remote branch %s not found in upstream %s", opts.Branch, remoteName),
				}
			}
		} else {
			// Select HEAD from advertised symref or branch guess.
			if advHead != nil && strings.HasPrefix(advHead.SymrefTarget.String(), "refs/heads/") {
				if _, ok := byName[advHead.SymrefTarget.String()]; ok {
					selectedBranch = advHead.SymrefTarget
				}
			}
			if selectedBranch.IsZero() && advHead != nil && !advHead.ID.IsAbsent() {
				selectedBranch = remote.GuessRemoteDefaultBranch(listing.Refs, advHead.ID, initBranch)
				if selectedBranch.IsZero() {
					detachedCommit = advHead.ID
					isDetached = true
				}
			} else if selectedBranch.IsZero() && (advHead == nil || advHead.ID.IsAbsent()) {
				unbornFallback = initBranch
				if advHead != nil && strings.HasPrefix(advHead.SymrefTarget.String(), "refs/heads/") {
					unbornFallback = advHead.SymrefTarget
				}
				if sr, ok := byName[unbornFallback.String()]; ok {
					selectedBranch = sr.Name
				} else {
					res.RemoteHeadUnavailable = true
					note := "warning: remote HEAD refers to nonexistent ref, unable to checkout."
					eventsMu.Lock()
					res.Notices = append(res.Notices, note)
					eventsMu.Unlock()
					emitCloneEventSync(ctx, opts.Events, &eventsMu, Event{Kind: EventNotice, Operation: "Populate", Phase: "list-refs", Message: note})
				}
			}
		}

		// Construct fetch refspecs.
		var fetchSpecStrings []string
		var configSpecStrings []string
		switch {
		case opts.Mirror:
			fetchSpecStrings = []string{"+refs/*:refs/*"}
			configSpecStrings = []string{"+refs/*:refs/*"}
		case effBare:
			if singleBranch {
				if !selectedBranch.IsZero() {
					s := "+" + selectedBranch.String() + ":" + selectedBranch.String()
					fetchSpecStrings = []string{s}
				} else if !selectedTag.IsZero() {
					s := "+" + selectedTag.String() + ":" + selectedTag.String()
					fetchSpecStrings = []string{s}
				} else {
					fetchSpecStrings = []string{"+refs/heads/*:refs/heads/*"}
				}
			} else {
				fetchSpecStrings = []string{"+refs/heads/*:refs/heads/*"}
			}
			// Ordinary bare clone omits `remote.R.fetch`.
		default:
			if singleBranch {
				if !selectedBranch.IsZero() {
					shortBr := strings.TrimPrefix(selectedBranch.String(), "refs/heads/")
					s := "+refs/heads/" + shortBr + ":refs/remotes/" + remoteName + "/" + shortBr
					fetchSpecStrings = []string{s}
					configSpecStrings = []string{s}
				} else if !selectedTag.IsZero() {
					s := "+" + selectedTag.String() + ":" + selectedTag.String()
					fetchSpecStrings = []string{s}
					// Requested tag with single-branch still configures standard fetch spec for future fetches unless mirror/bare.
					configSpecStrings = []string{"+refs/heads/*:refs/remotes/" + remoteName + "/*"}
				} else {
					s := "+refs/heads/*:refs/remotes/" + remoteName + "/*"
					fetchSpecStrings = []string{s}
					configSpecStrings = []string{s}
				}
			} else {
				s := "+refs/heads/*:refs/remotes/" + remoteName + "/*"
				fetchSpecStrings = []string{s}
				configSpecStrings = []string{s}
			}
		}
		res.ProposedConfig.FetchSpecs = configSpecStrings

		parsedSpecs := make([]refspec.Spec, 0, len(fetchSpecStrings))
		for _, raw := range fetchSpecStrings {
			sp, pErr := refspec.Parse(raw, refspec.ModeFetch, format)
			if pErr != nil {
				return res, pErr
			}
			parsedSpecs = append(parsedSpecs, sp)
		}

		effTagMode := opts.TagMode
		if opts.Mirror {
			effTagMode = settings.TagsNone
		}

		if opts.ObjectsAlreadyAdopted {
			// Local clone reference-only mapping: Do NOT receive an object pack merely to
			// obtain refs!
			var remoteListed []refspec.ListedRef
			for _, sr := range listing.Refs {
				if sr.Name.String() != "HEAD" && !sr.ID.IsAbsent() {
					remoteListed = append(remoteListed, refspec.ListedRef{Name: sr.Name.String(), ID: sr.ID})
				}
			}
			mapped, mErr := refspec.MapFetch(ctx, refspec.FetchMapRequest{
				Format:     format,
				Specs:      parsedSpecs,
				RemoteRefs: remoteListed,
				Validator:  opts.Validator,
			})
			if mErr != nil {
				return res, mErr
			}
			queuedDst := make(map[reference.Name]bool, len(mapped))
			var updates []reflog.BatchUpdate
			for _, mc := range mapped {
				if mc.Destination.IsZero() || queuedDst[mc.Destination] {
					continue
				}
				queuedDst[mc.Destination] = true
				updates = append(updates, reflog.BatchUpdate{
					Name: mc.Destination,
					Old:  reference.ExpectAny(),
					New:  reference.SetDirect(mc.SourceID),
					Log:  logInput,
				})
				res.Outcomes = append(res.Outcomes, remote.CandidateOutcome{
					Source:      mc.SourceName,
					Destination: mc.Destination,
					Kind:        remote.ChangeNew,
					State:       remote.CandidateApplied,
				})
			}
			// Follow tags when enabled (`TagsAuto` or `TagsAll`).
			if effTagMode != settings.TagsNone {
				for _, sr := range listing.Refs {
					if !strings.HasPrefix(sr.Name.String(), "refs/tags/") || sr.ID.IsAbsent() || queuedDst[sr.Name] {
						continue
					}
					checkID := sr.ID
					if !sr.PeeledID.IsAbsent() && effTagMode == settings.TagsAuto {
						checkID = sr.PeeledID
					}
					if ok, hErr := objs.Has(ctx, checkID); hErr == nil && ok {
						if okTag, tErr := objs.Has(ctx, sr.ID); tErr == nil && okTag {
							queuedDst[sr.Name] = true
							updates = append(updates, reflog.BatchUpdate{
								Name: sr.Name,
								Old:  reference.ExpectAny(),
								New:  reference.SetDirect(sr.ID),
								Log:  logInput,
							})
							res.Outcomes = append(res.Outcomes, remote.CandidateOutcome{
								Source:      sr.Name.String(),
								Destination: sr.Name,
								Kind:        remote.ChangeNew,
								State:       remote.CandidateApplied,
							})
						}
					}
				}
			}
			if !selectedTag.IsZero() && !queuedDst[selectedTag] {
				if sr, ok := byName[selectedTag.String()]; ok {
					queuedDst[selectedTag] = true
					updates = append(updates, reflog.BatchUpdate{
						Name: selectedTag,
						Old:  reference.ExpectAny(),
						New:  reference.SetDirect(sr.ID),
						Log:  logInput,
					})
				}
			}
			if len(updates) > 0 {
				if _, bErr := reflog.Update(ctx, refs, reflog.Batch{Updates: updates}); bErr != nil {
					return res, bErr
				}
			}
		} else {
			fo := buildFetchCommon()
			fo.ExplicitSpecs = parsedSpecs
			if !selectedTag.IsZero() {
				tagSp, _ := refspec.Parse("+"+selectedTag.String()+":"+selectedTag.String(), refspec.ModeFetch, format)
				hasTagSpec := false
				for _, ps := range fo.ExplicitSpecs {
					if ps.CanonicalString() == tagSp.CanonicalString() {
						hasTagSpec = true
						break
					}
				}
				if !hasTagSpec {
					fo.ExplicitSpecs = append(fo.ExplicitSpecs, tagSp)
				}
			}
			if opts.Mirror || effBare {
				fo.BareMirror = true
			}
			fo.TagMode = remote.TagOverrideFromFollowMode(effTagMode)
			fRes, fErr := remote.ExecuteFetch(ctx, fo)
			res.Fetch = &fRes
			res.Outcomes = slices.Clone(fRes.Outcomes)
			if fErr != nil {
				if effRejectShallow && errors.Is(fErr, transport.ErrShallowRemoteRefused) {
					return res, &PreconditionFailedError{
						Operation: "Populate",
						Check:     "reject-shallow",
						Subject:   srcSpell,
						Cause:     fErr,
					}
				}
				return res, fErr
			}
			recordPartialConfig(&fRes)
		}

		// Install remote-tracking HEAD (`refs/remotes/<R>/HEAD`) on non-bare clone when remote HEAD resolves to a tracked branch!
		if !effBare && advHead != nil && strings.HasPrefix(advHead.SymrefTarget.String(), "refs/heads/") {
			advShort := strings.TrimPrefix(advHead.SymrefTarget.String(), "refs/heads/")
			remHeadRef, err1 := reference.NewName("refs/remotes/" + remoteName + "/HEAD")
			remTrackRef, err2 := reference.NewName("refs/remotes/" + remoteName + "/" + advShort)
			if err1 == nil && err2 == nil {
				rawRefs := reference.RawView(refs)
				if rawRefs == nil {
					rawRefs = refs
				}
				if _, lErr := rawRefs.Lookup(ctx, remTrackRef); lErr == nil {
					_ = reflog.Apply(headUpdateCtx, refs, reflog.BatchUpdate{
						Name:    remHeadRef,
						Old:     reference.ExpectAny(),
						New:     reference.SetSymbolic(remTrackRef),
						NoDeref: true,
						Log:     logInput,
					})
				}
			}
		}

		// Install local branch, target head reference, and branch tracking proposal.
		var headUpdates []reflog.BatchUpdate
		switch {
		case !selectedBranch.IsZero():
			brCommitID := byName[selectedBranch.String()].ID
			shortBr := strings.TrimPrefix(selectedBranch.String(), "refs/heads/")
			if !effBare {
				headUpdates = append(headUpdates,
					reflog.BatchUpdate{
						Name: selectedBranch,
						Old:  reference.ExpectAny(),
						New:  reference.SetDirect(brCommitID),
						Log:  logInput,
					},
					reflog.BatchUpdate{
						Name:    targetHeadRef,
						Old:     reference.ExpectAny(),
						New:     reference.SetSymbolic(selectedBranch),
						NoDeref: true,
						Log:     logInput,
					},
				)
				res.ProposedConfig.BranchShortName = shortBr
				res.ProposedConfig.BranchRemote = remoteName
				res.ProposedConfig.BranchMerge = selectedBranch.String()
			} else {
				headUpdates = append(headUpdates, reflog.BatchUpdate{
					Name:    targetHeadRef,
					Old:     reference.ExpectAny(),
					New:     reference.SetSymbolic(selectedBranch),
					NoDeref: true,
					Log:     logInput,
				})
			}
			res.HeadRef = reference.MustSymbolic(selectedBranch)

		case isDetached:
			rawTargetID := detachedCommit
			if !selectedTag.IsZero() {
				rawTargetID = byName[selectedTag.String()].ID
			}
			peeled, pErr := remote.PeelCommitInStore(ctx, objs, rawTargetID)
			if pErr != nil {
				return res, pErr
			}
			headUpdates = append(headUpdates, reflog.BatchUpdate{
				Name:    targetHeadRef,
				Old:     reference.ExpectAny(),
				New:     reference.SetDirect(peeled.ID()),
				NoDeref: true,
				Log:     logInput,
			})
			res.HeadRef = reference.MustDirect(peeled.ID())
			res.HeadDetached = true

		default:
			targetSym := unbornFallback
			if targetSym.IsZero() {
				targetSym = initBranch
			}
			headUpdates = append(headUpdates, reflog.BatchUpdate{
				Name:    targetHeadRef,
				Old:     reference.ExpectAny(),
				New:     reference.SetSymbolic(targetSym),
				NoDeref: true,
			})
			res.HeadRef = reference.MustSymbolic(targetSym)
			if !effBare && advHead != nil && strings.HasPrefix(advHead.SymrefTarget.String(), "refs/heads/") {
				shortBr := strings.TrimPrefix(targetSym.String(), "refs/heads/")
				res.ProposedConfig.BranchShortName = shortBr
				res.ProposedConfig.BranchRemote = remoteName
				res.ProposedConfig.BranchMerge = targetSym.String()
			}
			rawRefs := reference.RawView(refs)
			if rawRefs == nil {
				rawRefs = refs
			}
			if _, lErr := rawRefs.Lookup(ctx, targetSym); errors.Is(lErr, reference.ErrNotExist) {
				res.HeadUnborn = true
			}
		}

		if len(headUpdates) > 0 {
			if _, uErr := reflog.Update(headUpdateCtx, refs, reflog.Batch{Updates: headUpdates}); uErr != nil {
				return res, uErr
			}
		}
	}

	if sh, ok := object.UnwrapAs[shallow.Source](objs); ok {
		if bounds, bErr := sh.ShallowBoundary(ctx); bErr == nil {
			res.ShallowBoundary = bounds
		}
	}

	// Run optional pre-checkout hook (used by directory Clone for Dissociate, final `.gitconfig` edits, and cone sparse-checkout setup before checkout!).
	if opts.BeforeCheckout != nil {
		if bcErr := opts.BeforeCheckout(ctx, res.ProposedConfig); bcErr != nil {
			return res, bcErr
		}
	}

	// Perform initial checkout when non-bare, checkout enabled, HEAD resolved, and
	// Worktree attached.
	if !effBare && !opts.NoCheckout && !res.HeadUnborn && !res.RemoteHeadUnavailable && wt != nil {
		chkRes, cErr := performInitialCloneCheckout(ctx, objs, refs, wt, targetHeadRef, opts.Sparse, opts.CheckoutLockWaitBound)
		if cErr != nil {
			return res, cErr
		}
		res.Checkout = &chkRes

		if opts.RecurseSubmodules {
			initRes, updRes, subErr := runPopulateSubmodules(ctx, wt, opts)
			res.SubmoduleInit = initRes
			res.SubmoduleUpdate = updRes
			if subErr != nil {
				return res, subErr
			}
		}
	}

	return res, nil
}

func runPopulateSubmodules(
	ctx context.Context,
	wt *worktree.Worktree,
	opts PopulateOptions,
) (*submodule.InitResult, *submodule.UpdateResult, error) {
	subTarget, err := submodule.ForWorktree(wt)
	if err != nil {
		return nil, nil, err
	}
	subTarget = subTarget.
		WithConfig(opts.SubmoduleConfig).
		WithResolver(opts.SubmoduleResolver).
		WithCloner(opts.SubmoduleCloner)
	if opts.Dial.URLPolicy != nil {
		subTarget = subTarget.WithURLPolicy(opts.Dial.URLPolicy)
	}
	if opts.Dial.SchemePolicy != nil {
		subTarget = subTarget.WithSchemePolicy(opts.Dial.SchemePolicy)
	}
	if opts.CheckoutLockWaitBound > 0 {
		subTarget = subTarget.WithLockWaitBound(opts.CheckoutLockWaitBound)
	}

	initSubOpts := submodule.DefaultInitOptions()
	initSubOpts.Paths = slices.Clone(opts.RecursePathspecs)
	initRes, iErr := submodule.Init(ctx, subTarget, initSubOpts)
	if iErr != nil {
		return &initRes, nil, iErr
	}

	subDial := opts.Dial
	if subDial.Events != nil {
		origEv := subDial.Events
		var subEvMu sync.Mutex
		subDial.Events = transport.EventSinkFunc(func(ev transport.Event) {
			subEvMu.Lock()
			origEv.OnEvent(ev)
			subEvMu.Unlock()
		})
	}

	updOpts := submodule.DefaultUpdateOptions()
	updOpts.Paths = slices.Clone(opts.RecursePathspecs)
	updOpts.Init = true
	updOpts.Recursive = true
	updOpts.Jobs = max(1, opts.SubmoduleJobs)
	updOpts.Dial = subDial
	updOpts.Remote = opts.RemoteSubmodules
	if opts.ShallowSubmodules {
		updOpts.Depth = 1
	}
	if opts.BranchScope != BranchScopeDefault {
		updOpts.SingleBranch = opts.BranchScope == BranchScopeSingle
	}
	if opts.FilterSubmodules {
		updOpts.Filter = opts.Transfer.Filter
		updOpts.FilterSpec = opts.Transfer.FilterSpec
	}
	updOpts.Committer = opts.Committer

	updRes, uErr := submodule.Update(ctx, subTarget, updOpts)
	if uErr != nil {
		return &initRes, &updRes, uErr
	}
	return &initRes, &updRes, nil
}

func performInitialCloneCheckout(
	ctx context.Context,
	objs object.Reader,
	refs reference.Reader,
	wt *worktree.Worktree,
	targetHeadRef reference.Name,
	sparseCone bool,
	lockWaitBound time.Duration,
) (worktree.CheckoutResult, error) {
	return remote.CheckoutInitialCloneWorktree(ctx, objs, refs, wt, remote.InitialCheckoutOptions{
		TargetHeadRef: targetHeadRef,
		SparseCone:    sparseCone,
		LockWaitBound: lockWaitBound,
	})
}
