package remotesync

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

// Target binds narrow object, reference, and configuration capabilities (or an
// assembled [repository.Repository] and optional [worktree.Worktree] session)
// for [remotesync] operations.
type Target struct {
	format  object.Format
	objs    object.Reader
	refs    reference.Reader
	cfg     ConfigReader
	repo    *repository.Repository
	wt      *worktree.Worktree
	headRef reference.Name
}

// ForRepository constructs a [Target] over repo without an attached worktree.
// A nil repo is rejected with [*InvalidOptionsError].
func ForRepository(repo *repository.Repository) (Target, error) {
	if repo == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForRepository",
			Option:    "Repository",
			Reason:    "repository must not be nil",
		}
	}
	return Target{
		format:  repo.Format(),
		objs:    repo.Objects(),
		refs:    repo.References(),
		repo:    repo,
		headRef: repo.ImplicitHead(),
	}, nil
}

// ForWorktree constructs a [Target] over wt's object and reference stores. A
// nil wt is rejected with [*InvalidOptionsError].
func ForWorktree(wt *worktree.Worktree) (Target, error) {
	if wt == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForWorktree",
			Option:    "Worktree",
			Reason:    "worktree must not be nil",
		}
	}
	return Target{
		format:  wt.Format(),
		objs:    wt.Objects(),
		refs:    wt.References(),
		wt:      wt,
		headRef: wt.HeadRef(),
	}, nil
}

// ForStores constructs a [Target] over narrow object and reference readers.
// When format is [object.FormatUnset], it is inferred from objs or refs via
// [object.Formatter]. Missing reference reader, unresolved format, or
// mismatched formats are rejected before mutation.
func ForStores(objs object.Reader, refs reference.Reader, format object.Format) (Target, error) {
	if refs == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForStores",
			Option:    "Stores",
			Reason:    "reference.Reader must not be nil",
		}
	}
	var objFmt object.Format
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			objFmt = f.Format()
		}
	}
	var refFmt object.Format
	if f, ok := reference.UnwrapAs[object.Formatter](refs); ok && f.Format().Valid() {
		refFmt = f.Format()
	}
	if objFmt.Valid() && refFmt.Valid() && objFmt != refFmt {
		return Target{}, &object.FormatMismatchError{
			Expected: objFmt,
			Actual:   refFmt,
		}
	}
	effFmt := format
	if !effFmt.Valid() {
		if objFmt.Valid() {
			effFmt = objFmt
		} else if refFmt.Valid() {
			effFmt = refFmt
		}
	}
	if !effFmt.Valid() {
		return Target{}, &InvalidOptionsError{
			Operation: "ForStores",
			Option:    "Format",
			Reason:    "valid object.Format is required when stores do not implement object.Formatter",
		}
	}
	if objFmt.Valid() && effFmt != objFmt {
		return Target{}, &object.FormatMismatchError{
			Expected: objFmt,
			Actual:   effFmt,
		}
	}
	if refFmt.Valid() && effFmt != refFmt {
		return Target{}, &object.FormatMismatchError{
			Expected: refFmt,
			Actual:   effFmt,
		}
	}
	return Target{
		format: effFmt,
		objs:   objs,
		refs:   refs,
	}, nil
}

// ForConfig constructs a configuration-only [Target] over cfg and format for
// remote configuration inspection and editing (`List`, `GetURL`, `SetBranches`,
// `SetURL`) without object or reference stores.
func ForConfig(cfg ConfigReader, format object.Format) (Target, error) {
	if cfg == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForConfig",
			Option:    "Config",
			Reason:    "ConfigReader must not be nil",
		}
	}
	if !format.Valid() {
		return Target{}, &InvalidOptionsError{
			Operation: "ForConfig",
			Option:    "Format",
			Value:     format.String(),
			Reason:    "valid object.Format is required",
		}
	}
	return Target{
		format: format,
		cfg:    cfg,
	}, nil
}

// WithRepository returns a copy of t retaining repo's worktree-registry
// authority when repo is non-nil.
func (t Target) WithRepository(repo *repository.Repository) Target {
	t.repo = repo
	return t
}

// WithConfig returns a copy of t with cfg bound as its fallback [ConfigReader]
// when per-call options leave `Config` unset.
func (t Target) WithConfig(cfg ConfigReader) Target {
	t.cfg = cfg
	return t
}

// PolicyMode selects an optional per-operation boolean policy override (`0` =
// defer to configuration or operation default; `PolicyDisabled` = false;
// `PolicyEnabled` = true).
type PolicyMode uint8

const (
	// PolicyDefault defers to configuration or the operation's standard default.
	PolicyDefault PolicyMode = iota
	// PolicyDisabled explicitly forces the boolean option off (`false`).
	PolicyDisabled
	// PolicyEnabled explicitly forces the boolean option on (`true`).
	PolicyEnabled
)

// Valid reports whether m is a defined [PolicyMode].
func (m PolicyMode) Valid() bool {
	return m <= PolicyEnabled
}

// String returns `"default"`, `"disabled"`, or `"enabled"`.
func (m PolicyMode) String() string {
	switch m {
	case PolicyDefault:
		return "default"
	case PolicyDisabled:
		return "disabled"
	case PolicyEnabled:
		return "enabled"
	default:
		return fmt.Sprintf("policy-mode(%d)", uint8(m))
	}
}

// Resolve returns `false` for [PolicyDisabled], `true` for [PolicyEnabled], and
// def for [PolicyDefault] (or any unrecognized value).
func (m PolicyMode) Resolve(def bool) bool {
	switch m {
	case PolicyDisabled:
		return false
	case PolicyEnabled:
		return true
	default:
		return def
	}
}

func effectiveWorktreeHead(wt *worktree.Worktree) reference.Name {
	if wt != nil && !wt.HeadRef().IsZero() {
		return wt.HeadRef()
	}
	return reference.MustNewName("HEAD")
}

// WithHeadRef returns a copy of t whose local head reference name is headRef
// (defaulting to `"HEAD"` when zero), detaching any attached
// [*worktree.Worktree] whose HeadRef differs.
func (t Target) WithHeadRef(headRef reference.Name) Target {
	if !t.Valid() {
		return t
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

// HeadRef returns t's local head reference name, defaulting to `"HEAD"` when
// unset.
func (t Target) HeadRef() reference.Name {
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

func hasCommitterIdentity(id object.Identity) bool {
	return id != (object.Identity{})
}

// Valid reports whether t carries a valid hash format and at least one bound
// reference or configuration capability.
func (t Target) Valid() bool {
	return t.format.Valid() && (t.refs != nil || t.cfg != nil)
}

// Format returns t's hash format, or [object.FormatUnset] if t is zero.
func (t Target) Format() object.Format {
	return t.format
}

// Objects returns t's [object.Reader], or nil if none is bound.
func (t Target) Objects() object.Reader {
	return t.objs
}

// References returns t's [reference.Reader], or nil if none is bound.
func (t Target) References() reference.Reader {
	return t.refs
}

// Config returns t's bound [ConfigReader], or nil if none is bound.
func (t Target) Config() ConfigReader {
	return t.cfg
}

// Repository returns t's optional [repository.Repository].
func (t Target) Repository() *repository.Repository {
	return t.repo
}

// Worktree returns t's optional [worktree.Worktree].
func (t Target) Worktree() *worktree.Worktree {
	return t.wt
}

func (t Target) effectiveRegistry(op string) repository.WorktreeRegistry {
	if t.repo != nil {
		reg, _ := t.repo.RequireRegistry(op)
		return reg
	}
	return nil
}

func (t Target) requireFormat(op string) error {
	if !t.format.Valid() {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Target",
			Reason:    "Target requires a valid object.Format",
		}
	}
	return nil
}

func (t Target) requireReadStores(op string) error {
	if err := t.requireFormat(op); err != nil {
		return err
	}
	if t.objs == nil || t.refs == nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Target",
			Reason:    "Target requires valid object and reference readers",
		}
	}
	return nil
}

func (t Target) requireRefReader(op string) error {
	if err := t.requireFormat(op); err != nil {
		return err
	}
	if t.refs == nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Target.References",
			Reason:    op + " requires a Target with a non-nil reference.Reader",
		}
	}
	return nil
}

func rawRefReader(refs reference.Reader) reference.Reader {
	if refs == nil {
		return nil
	}
	if s, ok := reference.UnwrapAs[reference.Store](refs); ok {
		if raw := reference.RawView(s); raw != nil {
			return raw
		}
		return s
	}
	if src, ok := reference.UnwrapAs[reference.Source](refs); ok {
		if raw := reference.RawSource(src); raw != nil {
			return raw
		}
		return src
	}
	return refs
}

func (t Target) requireRefScanner(op string) (reference.Reader, reference.Scanner, error) {
	if err := t.requireRefReader(op); err != nil {
		return nil, nil, err
	}
	if s, ok := reference.UnwrapAs[reference.Store](t.refs); ok {
		if raw := reference.RawView(s); raw != nil {
			return raw, raw, nil
		}
		return s, s, nil
	}
	if src, ok := reference.UnwrapAs[reference.Source](t.refs); ok {
		if raw := reference.RawSource(src); raw != nil {
			return raw, raw, nil
		}
		return src, src, nil
	}
	if sc, ok := reference.UnwrapAs[reference.Scanner](t.refs); ok {
		return t.refs, sc, nil
	}
	return nil, nil, &reference.CapabilityUnavailableError{
		Capability: "reference.Scanner",
		Subject:    "porcelain/remotesync." + op,
	}
}

func (t Target) requireRefStore(op string) (reference.Store, error) {
	if err := t.requireRefReader(op); err != nil {
		return nil, err
	}
	s, ok := reference.UnwrapAs[reference.Store](t.refs)
	if !ok {
		return nil, &reference.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "porcelain/remotesync." + op,
		}
	}
	return s, nil
}

func (t Target) requireObjPersister(op string) (object.Persister, error) {
	if t.objs == nil {
		return nil, &InvalidOptionsError{
			Operation: op,
			Option:    "Target.Objects",
			Reason:    op + " requires a Target with a non-nil object.Reader",
		}
	}
	p, ok := object.UnwrapAs[object.Persister](t.objs)
	if !ok {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Persister",
			Subject:    "porcelain/remotesync." + op,
		}
	}
	return p, nil
}

func (t Target) resolveConfigReader(op string, optCfg ConfigReader) (ConfigReader, error) {
	if optCfg != nil {
		return optCfg, nil
	}
	if t.cfg != nil {
		return t.cfg, nil
	}
	return nil, &InvalidOptionsError{
		Operation: op,
		Option:    "Config",
		Reason:    "ConfigReader is required",
	}
}

func (t Target) resolveConfigStore(op string, optCfg ConfigStore) (ConfigStore, error) {
	if optCfg != nil {
		return optCfg, nil
	}
	if t.cfg != nil {
		if cs, ok := t.cfg.(ConfigStore); ok {
			return cs, nil
		}
		return nil, &object.CapabilityUnavailableError{
			Capability: "config-store",
			Subject:    "remotesync." + op,
		}
	}
	return nil, &InvalidOptionsError{
		Operation: op,
		Option:    "Config",
		Reason:    "ConfigStore is required",
	}
}

type refReaderSourceAdapter struct {
	reader  reference.Reader
	scanner reference.Scanner
	op      string
}

func (a refReaderSourceAdapter) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return a.reader.Lookup(ctx, name)
}

func (a refReaderSourceAdapter) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if a.scanner == nil {
		return &reference.CapabilityUnavailableError{
			Capability: "reference.Scanner",
			Subject:    "porcelain/remotesync." + a.op,
		}
	}
	return a.scanner.Each(ctx, prefix, fn)
}

func localRefSource(op string, refs reference.Reader) transport.ReferenceSource {
	if refs == nil {
		return nil
	}
	if rs, ok := refs.(transport.ReferenceSource); ok {
		return rs
	}
	sc, _ := reference.UnwrapAs[reference.Scanner](refs)
	return refReaderSourceAdapter{reader: refs, scanner: sc, op: op}
}

// ConfigReader abstracts read-only remote, group, branch-tracking, fetch, pull,
// and push configuration queries without coupling [remotesync] to `.gitconfig`
// files.
//
// `*config/remote.RepositoryConfigStore` satisfies ConfigReader implicitly.
type ConfigReader interface {
	ListRemotes(ctx context.Context, format object.Format) ([]settings.RemoteSummary, error)
	HasConfiguredRemote(ctx context.Context, name string, format object.Format) (exists bool, isLegacyFile bool, err error)
	LookupRemoteGroup(ctx context.Context, group string) (members []string, exists bool, err error)
	SelectDefaultRemote(ctx context.Context, currentBranch string, forPush bool) (string, error)
	ResolveOperand(ctx context.Context, operand string, format object.Format) (settings.ResolvedRemoteOperand, error)
	ResolveFetchConfig(ctx context.Context, format object.Format, events transport.EventSink) (settings.FetchConfigSnapshot, error)
	ResolveFetchTransferConfig(ctx context.Context, format object.Format, events transport.EventSink) (settings.FetchTransferConfigSnapshot, error)
	ResolvePullConfig(ctx context.Context, currentBranchShort string) (settings.PullConfigSnapshot, error)
	ResolvePushConfig(ctx context.Context, remoteName string, format object.Format) (settings.PushConfigSnapshot, error)
	ResolveBranchTracking(ctx context.Context) (settings.BranchTrackingMapSnapshot, error)
	ReadRawRemoteURLs(ctx context.Context, remoteName string, pushMode bool) ([]string, error)
}

// ConfigStore extends [ConfigReader] with atomic configuration mutations for
// remote management, upstream tracking, promisor acceptance, and bundle-URI
// metadata.
//
// `*config/remote.RepositoryConfigStore` satisfies ConfigStore implicitly.
type ConfigStore interface {
	ConfigReader
	WriteRawRemoteURLs(ctx context.Context, req settings.WriteRemoteURLsRequest) error
	AddRemoteConfig(ctx context.Context, req settings.AddRemoteConfigRequest) error
	RenameRemoteConfig(ctx context.Context, req settings.RenameRemoteConfigRequest) error
	RemoveRemoteConfig(ctx context.Context, req settings.RemoveRemoteConfigRequest) error
	DowngradeFollowRemoteHEAD(ctx context.Context, remoteName string, waitBound time.Duration) (bool, error)
	SetRemoteBranchesConfig(ctx context.Context, req settings.SetRemoteBranchesRequest) error
	SetBranchUpstreamConfig(ctx context.Context, req settings.SetBranchUpstreamRequest) error
	ApplyPromisorAndBundleEdits(ctx context.Context, req settings.PromisorAndBundleEditRequest) ([]string, error)
}

// FetchHeadSink publishes `FETCH_HEAD` records in replace or append mode.
type FetchHeadSink interface {
	WriteFetchHead(ctx context.Context, records []transport.FetchHeadRecord, appendMode bool, waitBound time.Duration) error
}

// FetchHeadSinkFunc adapts a function to [FetchHeadSink]. A nil
// FetchHeadSinkFunc is treated as a no-op sink.
type FetchHeadSinkFunc func(ctx context.Context, records []transport.FetchHeadRecord, appendMode bool, waitBound time.Duration) error

// WriteFetchHead invokes f when non-nil.
func (f FetchHeadSinkFunc) WriteFetchHead(ctx context.Context, records []transport.FetchHeadRecord, appendMode bool, waitBound time.Duration) error {
	if ctx == nil {
		panic("remotesync: nil context.Context in FetchHeadSinkFunc.WriteFetchHead is misuse")
	}
	if f == nil {
		return nil
	}
	return f(ctx, records, appendMode, waitBound)
}

func hasFetchHeadSink(s FetchHeadSink) bool {
	if s == nil {
		return false
	}
	if fn, ok := s.(FetchHeadSinkFunc); ok && fn == nil {
		return false
	}
	return true
}

// PrePushLine describes one planned reference update passed on standard input
// to a `pre-push` hook.
type PrePushLine struct {
	LocalRef  string
	LocalID   object.ID
	RemoteRef reference.Name
	RemoteID  object.ID
}

// FormatLine formats l as `<localRef> <localID> <remoteRef> <remoteID>\n`.
func (l PrePushLine) FormatLine(format object.Format) string {
	f := cmp.Or(format, l.LocalID.Format(), l.RemoteID.Format(), object.SHA1)
	nullID, _ := f.NullID()
	locID := l.LocalID
	if !locID.IsSet() {
		locID = nullID
	}
	remID := l.RemoteID
	if !remID.IsSet() {
		remID = nullID
	}
	locRef := cmp.Or(l.LocalRef, "(delete)")
	return fmt.Sprintf("%s %s %s %s\n", locRef, locID.String(), l.RemoteRef.String(), remID.String())
}

// PrePushInput carries the remote name (or URL), destination URL, and planned
// reference updates passed to a `pre-push` hook.
type PrePushInput struct {
	RemoteName string
	RemoteURL  string
	Format     object.Format
	Updates    []PrePushLine
}

// StdinBytes formats all u.Updates lines for a `pre-push` hook process's
// standard input.
func (in PrePushInput) StdinBytes() []byte {
	var out []byte
	for _, u := range in.Updates {
		out = append(out, u.FormatLine(in.Format)...)
	}
	return out
}

// PrePushHook runs the `pre-push` hook after planning and before client push
// transmission. Returning allowed=false with nil err refuses the push as
// [*PreconditionFailedError]; returning a non-nil err propagates that error
// (such as program-refused or cancellation).
type PrePushHook interface {
	RunPrePush(ctx context.Context, input PrePushInput) (allowed bool, message string, err error)
}

// PrePushHookFunc adapts a function to [PrePushHook]. A nil PrePushHookFunc
// allows the push without action.
type PrePushHookFunc func(ctx context.Context, input PrePushInput) (allowed bool, message string, err error)

// RunPrePush invokes f when non-nil.
func (f PrePushHookFunc) RunPrePush(ctx context.Context, input PrePushInput) (bool, string, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in PrePushHookFunc.RunPrePush is misuse")
	}
	if f == nil {
		return true, "", nil
	}
	return f(ctx, input)
}

func hasPrePushHook(h PrePushHook) bool {
	if h == nil {
		return false
	}
	if fn, ok := h.(PrePushHookFunc); ok && fn == nil {
		return false
	}
	return true
}

// EventKind classifies events emitted during [remotesync] compositions.
type EventKind uint8

const (
	// EventPhaseStart signals the start of an ordered execution phase.
	EventPhaseStart EventKind = iota + 1
	// EventPhaseComplete signals the completion of an ordered execution phase.
	EventPhaseComplete
	// EventNotice carries a non-fatal diagnostic or informational message.
	EventNotice
	// EventTransport forwards an underlying transport event.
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

// Event carries structured operation, phase, notice, or underlying transport
// event data to an [EventSink].
type Event struct {
	Kind      EventKind
	Operation string
	Phase     string
	Remote    string
	Message   string
	Transport *transport.Event
}

// EventSink observes ordered execution and dependency events during
// [remotesync] compositions.
type EventSink interface {
	OnEvent(ctx context.Context, event Event)
}

// EventSinkFunc adapts a function to [EventSink]. A nil EventSinkFunc is a
// no-op.
type EventSinkFunc func(ctx context.Context, event Event)

// OnEvent invokes f when non-nil.
func (f EventSinkFunc) OnEvent(ctx context.Context, event Event) {
	if ctx == nil {
		panic("remotesync: nil context.Context in EventSinkFunc.OnEvent is misuse")
	}
	if f == nil {
		return
	}
	f(ctx, event)
}

func emitSyncEvent(ctx context.Context, sink EventSink, ev Event) {
	if sink == nil {
		return
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return
	}
	sink.OnEvent(ctx, ev)
}

func adaptTransportEvents(ctx context.Context, op, phase, remoteName string, sink EventSink, notices *[]string) transport.EventSink {
	var mu sync.Mutex
	return adaptTransportEventsSync(ctx, op, phase, remoteName, sink, &mu, notices)
}

func adaptTransportEventsSync(ctx context.Context, op, phase, remoteName string, sink EventSink, mu *sync.Mutex, notices *[]string) transport.EventSink {
	return transport.EventSinkFunc(func(tev transport.Event) {
		ev := Event{
			Kind:      EventTransport,
			Operation: op,
			Phase:     cmp.Or(tev.Phase, phase),
			Remote:    remoteName,
			Message:   string(tev.Message),
			Transport: &tev,
		}
		if mu != nil {
			mu.Lock()
			if tev.Kind == transport.EventNotice && len(tev.Message) > 0 && notices != nil {
				*notices = append(*notices, string(tev.Message))
			}
			emitSyncEvent(ctx, sink, ev)
			mu.Unlock()
			return
		}
		if tev.Kind == transport.EventNotice && len(tev.Message) > 0 && notices != nil {
			*notices = append(*notices, string(tev.Message))
		}
		emitSyncEvent(ctx, sink, ev)
	})
}

// StepStatus records whether a phased step completed, was skipped, or failed.
type StepStatus uint8

const (
	// StepCompleted indicates the phase completed.
	StepCompleted StepStatus = iota + 1
	// StepSkipped indicates the phase was skipped.
	StepSkipped
	// StepFailed indicates the phase failed.
	StepFailed
)

// Valid reports whether s is a defined non-zero [StepStatus].
func (s StepStatus) Valid() bool {
	return s >= StepCompleted && s <= StepFailed
}

// String returns `"completed"`, `"skipped"`, or `"failed"`.
func (s StepStatus) String() string {
	switch s {
	case 0:
		return "unset"
	case StepCompleted:
		return "completed"
	case StepSkipped:
		return "skipped"
	case StepFailed:
		return "failed"
	default:
		return fmt.Sprintf("step-status(%d)", uint8(s))
	}
}

// StepRecord summarizes one completed, skipped, or failed phase of a
// [remotesync] operation.
type StepRecord struct {
	Phase  string
	Target string
	Status StepStatus
	Detail string
}

type resolvedOperandMeta struct {
	srcKind      settings.OperandSourceKind
	hasTagMode   bool
	hasPrune     bool
	hasPruneTags bool
}

func resolveOperandToRemote(ctx context.Context, cfg ConfigReader, operand string, format object.Format) (remote.Remote, resolvedOperandMeta, error) {
	resolved, err := cfg.ResolveOperand(ctx, operand, format)
	if err != nil {
		return remote.Remote{}, resolvedOperandMeta{}, err
	}
	r := remote.Default()
	r.Name = cmp.Or(resolved.Name, operand)
	r.FetchURLs = slices.Clone(resolved.EffectiveFetchURLs)
	r.PushURLs = slices.Clone(resolved.EffectivePushURLs)
	r.FetchSpecs = slices.Clone(resolved.FetchSpecs)
	r.PushSpecs = slices.Clone(resolved.PushSpecs)
	if resolved.HasTagMode {
		r.TagMode = resolved.TagMode
	}
	if resolved.HasPrune {
		r.Prune = resolved.Prune
	}
	if resolved.HasPruneTags {
		r.PruneTags = resolved.PruneTags
	}
	r.Mirror = resolved.Mirror
	r.Promisor = resolved.Promisor
	r.PartialCloneFilter = resolved.PartialFilter
	if resolved.HasFollowRemoteHead {
		r.FollowRemoteHEAD = resolved.FollowRemoteHead
		if resolved.FollowRemoteHead == settings.FollowRemoteHeadWarn {
			r.WarnIfNotBranch = resolved.FollowWarnBranch
		}
	}
	r.ServerOptions = slices.Clone(resolved.ServerOptions)
	r.Origin = resolved.URLOrigin
	return r, resolvedOperandMeta{
		srcKind:      resolved.SourceKind,
		hasTagMode:   resolved.HasTagMode,
		hasPrune:     resolved.HasPrune,
		hasPruneTags: resolved.HasPruneTags,
	}, nil
}
