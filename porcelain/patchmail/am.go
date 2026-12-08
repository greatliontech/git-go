package patchmail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/worktree"
)

type amTargetMode uint8

const (
	amTargetInvalid amTargetMode = iota
	amTargetWorktree
	amTargetRepository
	amTargetStores
	amTargetComputational
)

// EventKind classifies an observable `am` lifecycle event.
type EventKind string

const (
	// EventStepApplied reports a patch mail committed during `am`.
	EventStepApplied EventKind = "step_applied"
	// EventStepSkipped reports an empty, already-applied, or explicitly skipped mail.
	EventStepSkipped EventKind = "step_skipped"
	// EventStopped reports that `am` stopped on a conflict, empty patch, or failed patch.
	EventStopped EventKind = "stopped"
	// EventAborted reports that an `am` session was aborted.
	EventAborted EventKind = "aborted"
	// EventQuit reports that `.git/rebase-apply/` state was withdrawn via Quit.
	EventQuit EventKind = "quit"
)

// Event describes one observable `am` lifecycle event.
type Event struct {
	Kind           EventKind
	MessageOrdinal int
	CommitID       object.ID
	Message        string
}

// EventSink receives optional `am` lifecycle events.
type EventSink interface {
	OnPatchMailEvent(event Event)
}

// EventSinkFunc adapts an ordinary function to [EventSink].
type EventSinkFunc func(event Event)

// OnPatchMailEvent invokes f(event) when f is non-nil.
func (f EventSinkFunc) OnPatchMailEvent(event Event) {
	if f == nil {
		return
	}
	f(event)
}

func emitPatchMailEvent(sink EventSink, kind EventKind, ordinal int, id object.ID, msg string) {
	if sink == nil {
		return
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return
	}
	sink.OnPatchMailEvent(Event{
		Kind:           kind,
		MessageOrdinal: ordinal,
		CommitID:       id,
		Message:        msg,
	})
}

// Target holds the capability-typed destination for [Run], [Continue], [Skip],
// [Abort], [Quit], and [ShowPending] with a single source of truth.
type Target struct {
	mode    amTargetMode
	wt      *worktree.Worktree
	objs    object.Reader
	refs    reference.Reader
	headRef reference.Name
	resume  *AMResume
	format  object.Format
}

// Valid reports whether t is an initialized [Target].
func (t Target) Valid() bool {
	return t.mode != amTargetInvalid && t.objs != nil && t.format.Valid()
}

// Format returns the hash format of t.
func (t Target) Format() object.Format {
	return t.format
}

// Objects returns the [object.Reader] of t.
func (t Target) Objects() object.Reader {
	return t.objs
}

// References returns the optional [reference.Reader] of t.
func (t Target) References() reference.Reader {
	return t.refs
}

// Worktree returns the bound [*worktree.Worktree], if any.
func (t Target) Worktree() *worktree.Worktree {
	return t.wt
}

func effectiveWorktreeHead(wt *worktree.Worktree) reference.Name {
	if wt != nil && !wt.HeadRef().IsZero() {
		return wt.HeadRef()
	}
	return reference.MustNewName("HEAD")
}

// WithHeadRef returns a copy of t recording name as its symbolic HEAD slot
// (an empty name resets to `"HEAD"`).
func (t Target) WithHeadRef(name reference.Name) Target {
	if name.IsZero() {
		name = reference.MustNewName("HEAD")
	}
	t.headRef = name
	return t
}

// HeadRef returns the symbolic HEAD slot name of t, defaulting when unset to
// `"HEAD"`.
func (t Target) HeadRef() reference.Name {
	if t.headRef.IsZero() {
		return reference.MustNewName("HEAD")
	}
	return t.headRef
}

func (t Target) validateTarget(op string) error {
	if t.mode == amTargetInvalid || t.objs == nil {
		return &InvalidMailOptionsError{Operation: op, Option: "Target", Reason: "uninitialized Target"}
	}
	if !t.headRef.IsZero() {
		if _, err := reference.NewName(t.headRef.String()); err != nil {
			return &InvalidMailOptionsError{
				Operation: op,
				Option:    "Target.HeadRef",
				Reason:    err.Error(),
				Cause:     err,
			}
		}
	}
	if t.mode == amTargetWorktree && t.wt != nil && t.HeadRef() != effectiveWorktreeHead(t.wt) {
		return &InvalidMailOptionsError{
			Operation: op,
			Option:    "Target.HeadRef",
			Reason:    "cannot override HeadRef on a worktree-backed Target",
		}
	}
	return nil
}

func inferAMStoreFormat(objs object.Reader, refs reference.Reader) (object.Format, error) {
	var fmtUse object.Format
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			fmtUse = f.Format()
		}
	}
	if refs != nil {
		if f, ok := reference.UnwrapAs[object.Formatter](refs); ok && f.Format().Valid() {
			if !fmtUse.Valid() {
				fmtUse = f.Format()
			} else if fmtUse != f.Format() {
				return 0, &object.FormatMismatchError{Expected: fmtUse, Actual: f.Format()}
			}
		}
	}
	return fmtUse, nil
}

func (t Target) requirePersistStores(op string, needRefBinding bool) (object.Persister, reference.Store, error) {
	if t.mode == amTargetComputational {
		return nil, nil, &object.CapabilityUnavailableError{
			Capability: "object.Persister",
			Subject:    "patchmail." + op,
		}
	}
	persister, ok := object.UnwrapAs[object.Persister](t.objs)
	if !ok {
		return nil, nil, &object.CapabilityUnavailableError{
			Capability: "object.Persister",
			Subject:    "patchmail." + op,
		}
	}
	var refStore reference.Store
	if t.refs != nil || needRefBinding {
		if t.refs == nil {
			return nil, nil, &object.CapabilityUnavailableError{
				Capability: "reference.Store",
				Subject:    "patchmail." + op,
			}
		}
		var rOK bool
		refStore, rOK = reference.UnwrapAs[reference.Store](t.refs)
		if !rOK {
			return nil, nil, &object.CapabilityUnavailableError{
				Capability: "reference.Store",
				Subject:    "patchmail." + op,
			}
		}
	}
	return persister, refStore, nil
}

// ForWorktree constructs a worktree-backed [Target] executing `am` over
// `.git/rebase-apply/`.
func ForWorktree(wt *worktree.Worktree) (Target, error) {
	if wt == nil {
		return Target{}, &InvalidMailOptionsError{
			Operation: "ForWorktree",
			Option:    "Worktree",
			Reason:    "nil *worktree.Worktree",
		}
	}
	objs := wt.Objects()
	refs := wt.References()
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Store",
			Subject:    "patchmail.ForWorktree",
		}
	}
	if refs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "patchmail.ForWorktree",
		}
	}
	fmtUse, err := inferAMStoreFormat(objs, refs)
	if err != nil {
		return Target{}, err
	}
	if wt.Format().Valid() {
		if fmtUse.Valid() && wt.Format() != fmtUse {
			return Target{}, &object.FormatMismatchError{Expected: wt.Format(), Actual: fmtUse}
		}
		fmtUse = wt.Format()
	}
	if !fmtUse.Valid() {
		fmtUse = object.SHA1
	}
	return Target{
		mode:    amTargetWorktree,
		wt:      wt,
		objs:    objs,
		refs:    refs,
		headRef: effectiveWorktreeHead(wt),
		format:  fmtUse,
	}, nil
}

// ForRepository constructs a worktree-less [Target] backed by repo for staged
// (`ModePersisting`) or in-memory (`ModeComputational`) sequence execution.
func ForRepository(repo *repository.Repository) (Target, error) {
	if repo == nil {
		return Target{}, &InvalidMailOptionsError{
			Operation: "ForRepository",
			Option:    "Repository",
			Reason:    "nil *repository.Repository",
		}
	}
	objs := repo.Objects()
	refs := repo.References()
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Store",
			Subject:    "patchmail.ForRepository",
		}
	}
	if refs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "patchmail.ForRepository",
		}
	}
	fmtUse, err := inferAMStoreFormat(objs, refs)
	if err != nil {
		return Target{}, err
	}
	if !fmtUse.Valid() {
		if repo.Format().Valid() {
			fmtUse = repo.Format()
		} else {
			fmtUse = object.SHA1
		}
	}
	return Target{
		mode:    amTargetRepository,
		objs:    objs,
		refs:    refs,
		headRef: repo.ImplicitHead(),
		format:  fmtUse,
	}, nil
}

// ForStores constructs a worktree-less [Target] from narrow [object.Reader] and
// optional [reference.Reader] capabilities. Mutating sequence execution (`Mode:
// merge.ModePersisting`) unwraps [object.Persister] and [reference.Store] on
// demand.
func ForStores(objs object.Reader, refs reference.Reader, format object.Format) (Target, error) {
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "patchmail.ForStores",
		}
	}
	if format != object.FormatUnset && !format.Valid() {
		return Target{}, &InvalidMailOptionsError{
			Operation: "ForStores",
			Option:    "Format",
			Reason:    fmt.Sprintf("invalid object.Format %v", format),
		}
	}
	fmtUse, err := inferAMStoreFormat(objs, refs)
	if err != nil {
		return Target{}, err
	}
	if format.Valid() {
		if fmtUse.Valid() && fmtUse != format {
			return Target{}, &object.FormatMismatchError{Expected: fmtUse, Actual: format}
		}
		fmtUse = format
	}
	if !fmtUse.Valid() {
		fmtUse = object.SHA1
	}
	return Target{
		mode:   amTargetStores,
		objs:   objs,
		refs:   refs,
		format: fmtUse,
	}, nil
}

// ForComputational constructs a pure in-memory computational [Target] over a
// read-only [object.Reader].
func ForComputational(objs object.Reader) (Target, error) {
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "patchmail.ForComputational",
		}
	}
	fmtUse, err := inferAMStoreFormat(objs, nil)
	if err != nil {
		return Target{}, err
	}
	if !fmtUse.Valid() {
		fmtUse = object.SHA1
	}
	return Target{
		mode:   amTargetComputational,
		objs:   objs,
		format: fmtUse,
	}, nil
}

// WithResume attaches an immutable worktree-less [*AMResume] snapshot to a
// non-worktree [Target] for [ShowPending], [Continue], [Skip], or [Abort].
// Calling WithResume on a [ForWorktree] target is rejected so worktree and
// in-memory continuation states cannot conflict.
func (t Target) WithResume(resume *AMResume) (Target, error) {
	if t.mode == amTargetInvalid || t.objs == nil {
		return Target{}, &InvalidMailOptionsError{
			Operation: "WithResume",
			Option:    "Target",
			Reason:    "uninitialized Target",
		}
	}
	if t.mode == amTargetWorktree {
		return Target{}, &InvalidMailOptionsError{
			Operation: "WithResume",
			Option:    "Resume",
			Reason:    "cannot attach an in-memory AMResume to a worktree-backed Target",
		}
	}
	if resume == nil || resume.seq == nil {
		return Target{}, &InvalidMailOptionsError{
			Operation: "WithResume",
			Option:    "Resume",
			Reason:    "non-nil AMResume is required",
		}
	}
	if resume.seq.Format().Valid() && t.format.Valid() && resume.seq.Format() != t.format {
		return Target{}, &object.FormatMismatchError{Expected: t.format, Actual: resume.seq.Format()}
	}
	t.resume = resume
	return t, nil
}

func wrapAMOpErr(op, phase string, ordinal int, err error) error {
	if err == nil {
		return nil
	}
	var existing *AMOperationError
	if errors.As(err, &existing) && existing != nil {
		return err
	}
	if ordinal <= 0 {
		var malErr *MalformedPatchMailError
		if errors.As(err, &malErr) && malErr != nil && malErr.MessageOrdinal > 0 {
			ordinal = malErr.MessageOrdinal
		}
	}
	if ordinal <= 0 {
		var encErr *EncodingFailureError
		if errors.As(err, &encErr) && encErr != nil && encErr.MessageOrdinal > 0 {
			ordinal = encErr.MessageOrdinal
		}
	}
	if ordinal <= 0 {
		var hookErr *merge.HookRefusedError
		if errors.As(err, &hookErr) && hookErr != nil && hookErr.MessageOrdinal > 0 {
			ordinal = hookErr.MessageOrdinal
		}
	}
	if ordinal <= 0 {
		var seqErr *merge.SequenceOperationError
		if errors.As(err, &seqErr) && seqErr != nil && seqErr.Position >= 0 {
			ordinal = seqErr.Position + 1
		}
	}
	return &AMOperationError{
		Operation:      op,
		Phase:          phase,
		MessageOrdinal: ordinal,
		Cause:          err,
	}
}

// ShowFormat selects whether [ShowPending] returns raw mail bytes or extracted
// patch diff bytes.
type ShowFormat uint8

const (
	// ShowRaw (`--show-current-patch=raw`) returns raw pending mail bytes (the plain zero value and explicit default).
	ShowRaw ShowFormat = 0
	// ShowDiff (`--show-current-patch=diff`) returns extracted patch diff bytes.
	ShowDiff ShowFormat = 1
)

// Valid reports whether f is a defined [ShowFormat].
func (f ShowFormat) Valid() bool {
	return f <= ShowDiff
}

// ShowPendingOptions configures [ShowPending].
type ShowPendingOptions struct {
	Format ShowFormat
}

// DefaultShowPendingOptions returns [ShowPendingOptions] selecting [ShowRaw].
func DefaultShowPendingOptions() ShowPendingOptions {
	return ShowPendingOptions{Format: ShowRaw}
}

func mailInfoOptionsFromAMState(am *statefiles.AMState, converter EncodingConverter, scissorsMatcher pattern.Matcher) MailInfoOptions {
	miOpts := DefaultMailInfoOptions()
	if am == nil {
		miOpts.Converter = converter
		miOpts.ScissorsMatcher = scissorsMatcher
		return miOpts
	}
	switch am.Keep {
	case "t":
		miOpts.SubjectCleanup = SubjectCleanupKeep
	case "b":
		miOpts.SubjectCleanup = SubjectCleanupKeepNonPatch
	default:
		miOpts.SubjectCleanup = SubjectCleanupDefault
	}
	switch am.Scissors {
	case "t":
		miOpts.Scissors = true
	case "f":
		miOpts.Scissors = false
	}
	if act, ok := ParseQuotedCRAction(am.QuotedCR); ok {
		miOpts.QuotedCR = act
	}
	if am.HasUTF8 && !am.UTF8 {
		miOpts.OutputEncoding = ""
	}
	miOpts.IncludeMessageID = am.MessageID
	miOpts.Converter = converter
	miOpts.ScissorsMatcher = scissorsMatcher
	return miOpts
}

// ShowPending returns the raw mail bytes or extracted patch diff of the
// currently pending `am` step without mutating state, failing with
// [*worktree.OperationPreconditionError] when no mail is pending.
func ShowPending(ctx context.Context, target Target, opts ShowPendingOptions) ([]byte, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in ShowPending is misuse")
	}
	if err := target.validateTarget("ShowPending"); err != nil {
		return nil, err
	}
	if !opts.Format.Valid() {
		return nil, &InvalidMailOptionsError{
			Operation: "ShowPending",
			Option:    "Format",
			Reason:    "invalid ShowFormat",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, wrapAMOpErr("ShowPending", "validate", 0, err)
	}

	if target.resume != nil {
		pend := target.resume.PendingMail()
		if pend == nil {
			return nil, wrapAMOpErr("ShowPending", "state", 0, &worktree.OperationPreconditionError{
				Operation:    worktree.OpAM,
				Precondition: "pending-mail",
				Reason:       "no am mail is currently pending",
			})
		}
		if opts.Format == ShowDiff {
			return bytes.Clone(pend.Patch), nil
		}
		return bytes.Clone(pend.RawMail), nil
	}

	if target.mode != amTargetWorktree || target.wt == nil {
		return nil, wrapAMOpErr("ShowPending", "state", 0, &worktree.OperationPreconditionError{
			Operation:    worktree.OpAM,
			Precondition: "pending-mail",
			Reason:       "no active am session",
		})
	}

	stTree, closer, err := target.wt.OpenWritableStateTree(ctx)
	if err != nil {
		return nil, wrapAMOpErr("ShowPending", "state", 0, err)
	}
	defer func() { _ = closer.Close() }()

	natSt, err := statefiles.ReadNative(ctx, stTree, target.wt.References(), statefiles.ReadOptions{Format: target.format})
	if err != nil {
		return nil, wrapAMOpErr("ShowPending", "state", 0, err)
	}
	if natSt.AM == nil || natSt.AM.Next <= 0 {
		return nil, wrapAMOpErr("ShowPending", "state", 0, &worktree.OperationPreconditionError{
			Operation:    worktree.OpAM,
			Precondition: "pending-mail",
			Reason:       "no am session is in progress",
		})
	}

	if opts.Format == ShowDiff {
		if natSt.AM.HasPatch {
			return bytes.Clone(natSt.AM.Patch), nil
		}
		raw, ok := natSt.AM.Mails[natSt.AM.Next]
		if !ok {
			return nil, wrapAMOpErr("ShowPending", "state", natSt.AM.Next, &worktree.OperationPreconditionError{
				Operation:    worktree.OpAM,
				Precondition: "pending-mail",
				Reason:       "pending am patch is absent",
			})
		}
		pm, pErr := ParseMailInfo(ctx, natSt.AM.Next, raw, mailInfoOptionsFromAMState(natSt.AM, nil, nil))
		if pErr != nil {
			return nil, wrapAMOpErr("ShowPending", "mailinfo", natSt.AM.Next, pErr)
		}
		return bytes.Clone(pm.Patch), nil
	}

	raw, ok := natSt.AM.Mails[natSt.AM.Next]
	if !ok {
		return nil, wrapAMOpErr("ShowPending", "state", natSt.AM.Next, &worktree.OperationPreconditionError{
			Operation:    worktree.OpAM,
			Precondition: "pending-mail",
			Reason:       fmt.Sprintf("queued mail %04d is absent", natSt.AM.Next),
		})
	}
	return bytes.Clone(raw), nil
}

// RerereAutoUpdateMode controls whether resolved conflict paths are staged
// into the index automatically when a [worktree.ConflictRecorder] replays a
// recorded resolution during `am`.
type RerereAutoUpdateMode uint8

const (
	// RerereAutoUpdateDefault leaves rerere auto-update unspecified on [Run]
	// and inherits the session's persisted setting on [Continue] and [Skip].
	RerereAutoUpdateDefault RerereAutoUpdateMode = 0
	// RerereAutoUpdateDisabled explicitly disables rerere auto-update (`--no-rerere-autoupdate`).
	RerereAutoUpdateDisabled RerereAutoUpdateMode = 1
	// RerereAutoUpdateEnabled explicitly enables rerere auto-update (`--rerere-autoupdate`).
	RerereAutoUpdateEnabled RerereAutoUpdateMode = 2
)

// Valid reports whether m is a defined [RerereAutoUpdateMode].
func (m RerereAutoUpdateMode) Valid() bool {
	return m <= RerereAutoUpdateEnabled
}

// String returns the canonical name of m.
func (m RerereAutoUpdateMode) String() string {
	switch m {
	case RerereAutoUpdateDefault:
		return "default"
	case RerereAutoUpdateDisabled:
		return "disabled"
	case RerereAutoUpdateEnabled:
		return "enabled"
	default:
		return fmt.Sprintf("RerereAutoUpdateMode(%d)", uint8(m))
	}
}

// AMOptions configures `am` execution across worktree and worktree-less targets.
type AMOptions struct {
	Mode                      merge.ExecutionMode
	EmptyPolicy               worktree.AMEmptyPolicy
	IgnoreDate                bool
	CommitterDateIsAuthorDate bool
	SignOff                   bool
	IncludeMessageID          bool
	NoVerify                  bool
	AuthorOverride            *merge.Actor
	Committer                 *merge.Actor
	IdentityResolver          merge.IdentityResolver
	Clock                     object.Clock
	Signer                    signature.Signer
	SignatureFormats          []signature.Format
	Hooks                     merge.AMHooks
	ProgramPermission         merge.ProgramPermissionChecker
	Converter                 EncodingConverter
	ScissorsMatcher           pattern.Matcher
	Events                    EventSink
	PatchParse                patch.ParseOptions
	PatchApply                patch.ApplyOptions
	Merge                     merge.TreeOptions
	ReflogAction              string
	ExplicitHistoryMessage    string
	HistoryMode               reflog.HistoryMode
	BranchBinding             *merge.SequenceRefBinding
	OrigHeadBinding           *merge.SequenceRefBinding
	Filter                    worktree.Filter
	Ignore                    worktree.Ignore
	ReadOnly                  worktree.ReadOnlyRule
	PathValidator             index.EntryValidator
	ConflictRecorder          worktree.ConflictRecorder
	RerereAutoUpdate          RerereAutoUpdateMode
	LockWaitBound             time.Duration
}

// DefaultAMOptions returns standard `am` options (`Mode: ModePersisting`,
// `EmptyPolicy: AMEmptyStop`, `PatchParse: DefaultParseOptions`,
// `PatchApply: DefaultApplyOptions`, `Merge: DefaultAMTreeOptions`).
func DefaultAMOptions() AMOptions {
	return AMOptions{
		Mode:        merge.ModePersisting,
		EmptyPolicy: worktree.AMEmptyStop,
		PatchParse:  patch.DefaultParseOptions(),
		PatchApply:  patch.DefaultApplyOptions(),
		Merge:       merge.DefaultAMTreeOptions(),
	}
}

// AMRunRequest configures [Run]. Callers supply either pre-decoded `Mails` or
// raw `Mailbox` sources, never both.
type AMRunRequest struct {
	Mails      []PatchMail
	Mailbox    opt.Val[ReadMailsRequest]
	CurrentTip object.Commit
	Options    AMOptions
}

// AMResume is an immutable continuation snapshot for a stopped worktree-less
// `am` sequence.
type AMResume struct {
	seq   *merge.SequenceResume
	mails []PatchMail
	opts  AMOptions
}

// SequenceResume returns the underlying immutable [*merge.SequenceResume].
func (r *AMResume) SequenceResume() *merge.SequenceResume {
	if r == nil {
		return nil
	}
	return r.seq
}

// PendingMail returns a defensive copy of the stopped pending [PatchMail], or
// nil when none is pending.
func (r *AMResume) PendingMail() *PatchMail {
	if r == nil || r.seq == nil {
		return nil
	}
	inst := r.seq.PendingInstruction()
	if inst == nil || inst.MailStepIndex < 0 || inst.MailStepIndex >= len(r.mails) {
		return nil
	}
	cp := clonePatchMail(r.mails[inst.MailStepIndex])
	return &cp
}

func clonePatchMail(m PatchMail) PatchMail {
	cp := m
	cp.RawMail = bytes.Clone(m.RawMail)
	cp.ConvertedMail = bytes.Clone(m.ConvertedMail)
	cp.Body = bytes.Clone(m.Body)
	cp.Patch = bytes.Clone(m.Patch)
	cp.Info = bytes.Clone(m.Info)
	cp.Warnings = slices.Clone(m.Warnings)
	return cp
}

// AMResult holds the completed or stopped outcome of [Run], [Continue], or
// [Skip].
type AMResult struct {
	Stopped          bool
	StopReason       merge.SequenceStopReason
	StoppedOrdinal   int
	PendingMail      *PatchMail
	PendingMessage   []byte
	PendingReport    *patch.ApplicationReport
	Conflicts        []merge.Conflict
	Resume           *AMResume
	TipCommitID      object.ID
	CreatedCommits   []object.Commit
	CompletedCommits []object.ID
	GeneratedObjects []object.Object
	PersistedIDs     []object.ID
	RefIntents       []merge.SequenceRefIntent
	PostHookReports  []merge.HookReport
	StepOutcomes     []worktree.AMStepOutcome
	SequenceOutcomes []merge.SequenceStepOutcome
}

// AMContinueOptions configures [Continue].
type AMContinueOptions struct {
	ResolvedTree              object.Tree
	Message                   []byte
	AllowEmpty                bool
	EmptyPolicy               worktree.AMEmptyPolicy
	IgnoreDate                bool
	CommitterDateIsAuthorDate bool
	NoVerify                  bool
	AuthorOverride            *merge.Actor
	Committer                 *merge.Actor
	IdentityResolver          merge.IdentityResolver
	Clock                     object.Clock
	Signer                    signature.Signer
	SignatureFormats          []signature.Format
	Hooks                     merge.AMHooks
	ProgramPermission         merge.ProgramPermissionChecker
	Converter                 EncodingConverter
	ScissorsMatcher           pattern.Matcher
	GlobCompiler              pattern.GlobCompiler
	Events                    EventSink
	ReflogAction              string
	ExplicitHistoryMessage    string
	HistoryMode               reflog.HistoryMode
	Merge                     opt.Val[merge.TreeOptions]
	Filter                    worktree.Filter
	Ignore                    worktree.Ignore
	ReadOnly                  worktree.ReadOnlyRule
	PathValidator             index.EntryValidator
	ConflictRecorder          worktree.ConflictRecorder
	RerereAutoUpdate          RerereAutoUpdateMode
	LockWaitBound             time.Duration
}

// DefaultAMContinueOptions returns standard [AMContinueOptions].
func DefaultAMContinueOptions() AMContinueOptions {
	return AMContinueOptions{}
}

// AMSkipOptions configures [Skip].
type AMSkipOptions struct {
	EmptyPolicy               worktree.AMEmptyPolicy
	IgnoreDate                bool
	CommitterDateIsAuthorDate bool
	NoVerify                  bool
	AuthorOverride            *merge.Actor
	Committer                 *merge.Actor
	IdentityResolver          merge.IdentityResolver
	Clock                     object.Clock
	Signer                    signature.Signer
	SignatureFormats          []signature.Format
	Hooks                     merge.AMHooks
	ProgramPermission         merge.ProgramPermissionChecker
	Converter                 EncodingConverter
	ScissorsMatcher           pattern.Matcher
	GlobCompiler              pattern.GlobCompiler
	Events                    EventSink
	ReflogAction              string
	ExplicitHistoryMessage    string
	HistoryMode               reflog.HistoryMode
	Merge                     opt.Val[merge.TreeOptions]
	Filter                    worktree.Filter
	Ignore                    worktree.Ignore
	ReadOnly                  worktree.ReadOnlyRule
	PathValidator             index.EntryValidator
	ConflictRecorder          worktree.ConflictRecorder
	RerereAutoUpdate          RerereAutoUpdateMode
	LockWaitBound             time.Duration
}

// DefaultAMSkipOptions returns standard [AMSkipOptions].
func DefaultAMSkipOptions() AMSkipOptions {
	return AMSkipOptions{}
}

// AMAbortOptions configures [Abort].
type AMAbortOptions struct {
	NativeStyle      bool
	Events           EventSink
	Filter           worktree.Filter
	Ignore           worktree.Ignore
	ReadOnly         worktree.ReadOnlyRule
	PathValidator    index.EntryValidator
	ConflictRecorder worktree.ConflictRecorder
	LockWaitBound    time.Duration
}

// DefaultAMAbortOptions returns standard [AMAbortOptions].
func DefaultAMAbortOptions() AMAbortOptions {
	return AMAbortOptions{}
}

// AMQuitOptions configures [Quit].
type AMQuitOptions struct {
	Committer        *merge.Actor
	Events           EventSink
	ConflictRecorder worktree.ConflictRecorder
	LockWaitBound    time.Duration
}

// DefaultAMQuitOptions returns standard [AMQuitOptions].
func DefaultAMQuitOptions() AMQuitOptions {
	return AMQuitOptions{}
}

func validateAMOptionsUpfront(op string, target Target, opts AMOptions) error {
	if err := target.validateTarget(op); err != nil {
		return err
	}
	if target.resume != nil {
		return &InvalidMailOptionsError{
			Operation: op,
			Option:    "Target",
			Reason:    "cannot call Run on a resumed Target; use Continue, Skip, or Abort",
		}
	}
	if !opts.Mode.Valid() {
		return &InvalidMailOptionsError{Operation: op, Option: "Mode", Reason: "invalid ExecutionMode"}
	}
	if !opts.EmptyPolicy.Valid() {
		return &InvalidMailOptionsError{Operation: op, Option: "EmptyPolicy", Reason: "invalid AMEmptyPolicy"}
	}
	if !opts.HistoryMode.Valid() {
		return &InvalidMailOptionsError{Operation: op, Option: "HistoryMode", Reason: "invalid reflog.HistoryMode"}
	}
	if !opts.RerereAutoUpdate.Valid() {
		return &InvalidMailOptionsError{Operation: op, Option: "RerereAutoUpdate", Reason: "invalid RerereAutoUpdateMode"}
	}
	if err := merge.ValidateAMHooks(opts.Hooks); err != nil {
		return &InvalidMailOptionsError{Operation: op, Option: "Hooks", Reason: err.Error(), Cause: err}
	}
	if fn, ok := opts.ProgramPermission.(merge.ProgramPermissionCheckerFunc); ok && fn == nil {
		return &InvalidMailOptionsError{Operation: op, Option: "ProgramPermission", Reason: "nil ProgramPermissionCheckerFunc"}
	}
	if fn, ok := opts.IdentityResolver.(merge.IdentityResolverFunc); ok && fn == nil {
		return &InvalidMailOptionsError{Operation: op, Option: "IdentityResolver", Reason: "nil IdentityResolverFunc"}
	}
	if fn, ok := opts.Converter.(EncodingConverterFunc); ok && fn == nil {
		return &InvalidMailOptionsError{Operation: op, Option: "Converter", Reason: "nil EncodingConverterFunc"}
	}
	if fn, ok := opts.ScissorsMatcher.(pattern.Func); ok && fn == nil {
		return &InvalidMailOptionsError{Operation: op, Option: "ScissorsMatcher", Reason: "nil pattern.Func"}
	}
	if fn, ok := opts.Signer.(signature.SignerFunc); ok && fn == nil {
		return &InvalidMailOptionsError{Operation: op, Option: "Signer", Reason: "nil SignerFunc"}
	}
	if target.mode != amTargetWorktree && opts.Mode == merge.ModePersisting {
		if _, _, err := target.requirePersistStores(op, opts.BranchBinding != nil || opts.OrigHeadBinding != nil); err != nil {
			return err
		}
	}
	return nil
}

// Run decodes (when `req.Mailbox` is supplied) and applies a series of patch
// mails onto `target`.
func Run(ctx context.Context, target Target, req AMRunRequest) (AMResult, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in Run is misuse")
	}
	if err := validateAMOptionsUpfront("Run", target, req.Options); err != nil {
		return AMResult{}, err
	}
	if len(req.Mails) > 0 && req.Mailbox.IsSet() {
		return AMResult{}, &InvalidMailOptionsError{
			Operation: "Run",
			Option:    "Mails/Mailbox",
			Reason:    "cannot specify both Mails and Mailbox",
		}
	}
	if len(req.Mails) == 0 && !req.Mailbox.IsSet() {
		return AMResult{}, &InvalidMailOptionsError{
			Operation: "Run",
			Option:    "Mails",
			Reason:    "Mails or Mailbox is required",
		}
	}

	opts := req.Options
	var miPersist MailInfoOptions
	hasMIPersist := false
	var mails []PatchMail
	if mbReq, ok := req.Mailbox.Get(); ok {
		if opts.IncludeMessageID {
			mbReq.MailInfo.IncludeMessageID = true
		}
		if mbReq.MailInfo.Converter == nil && opts.Converter != nil {
			mbReq.MailInfo.Converter = opts.Converter
		}
		if opts.Converter == nil && mbReq.MailInfo.Converter != nil {
			opts.Converter = mbReq.MailInfo.Converter
		}
		if mbReq.MailInfo.ScissorsMatcher == nil && opts.ScissorsMatcher != nil {
			mbReq.MailInfo.ScissorsMatcher = opts.ScissorsMatcher
		}
		if opts.ScissorsMatcher == nil && mbReq.MailInfo.ScissorsMatcher != nil {
			opts.ScissorsMatcher = mbReq.MailInfo.ScissorsMatcher
		}
		miPersist = mbReq.MailInfo
		hasMIPersist = true
		var rErr error
		mails, rErr = ReadMails(ctx, mbReq)
		if rErr != nil {
			var inv *InvalidMailOptionsError
			if errors.As(rErr, &inv) {
				return AMResult{}, rErr
			}
			return AMResult{}, wrapAMOpErr("Run", "read-mails", 0, rErr)
		}
	} else {
		if err := ctx.Err(); err != nil {
			return AMResult{}, wrapAMOpErr("Run", "validate", 0, err)
		}
		mails = make([]PatchMail, len(req.Mails))
		for i, m := range req.Mails {
			mails[i] = clonePatchMail(m)
			if mails[i].Ordinal <= 0 {
				mails[i].Ordinal = i + 1
			}
			if opts.IncludeMessageID && mails[i].MessageID != "" &&
				!bytes.Contains(mails[i].Body, []byte("Message-ID: "+mails[i].MessageID)) {
				mails[i].Body = append(mails[i].Body, []byte("Message-ID: "+mails[i].MessageID+"\n")...)
			}
		}
	}

	if len(mails) == 0 {
		return AMResult{}, nil
	}

	if target.mode == amTargetWorktree {
		return runWorktreeAM(ctx, target.wt, mails, opts, miPersist, hasMIPersist)
	}
	return runCoreSequenceAM(ctx, target, mails, req.CurrentTip, opts)
}

func makeWorktreeMailDecoder(
	converter EncodingConverter,
	scissorsMatcher pattern.Matcher,
	authorOverride *merge.Actor,
	signoff bool,
	committer *merge.Actor,
	resolver merge.IdentityResolver,
	clock object.Clock,
) worktree.AMMailDecoder {
	return worktree.AMMailDecoderFunc(func(ctx context.Context, req worktree.AMMailDecodeRequest) (worktree.AMMailItem, error) {
		miOpts := DefaultMailInfoOptions()
		switch req.Keep {
		case worktree.AMKeepSubject:
			miOpts.SubjectCleanup = SubjectCleanupKeep
		case worktree.AMKeepNonPatchBrackets:
			miOpts.SubjectCleanup = SubjectCleanupKeepNonPatch
		default:
			miOpts.SubjectCleanup = SubjectCleanupDefault
		}
		switch req.Scissors {
		case worktree.AMScissorsEnabled:
			miOpts.Scissors = true
		case worktree.AMScissorsDisabled:
			miOpts.Scissors = false
		}
		switch req.QuotedCR {
		case worktree.AMQuotedCRNowarn:
			miOpts.QuotedCR = QuotedCRNowarn
		case worktree.AMQuotedCRWarn:
			miOpts.QuotedCR = QuotedCRWarn
		case worktree.AMQuotedCRStrip:
			miOpts.QuotedCR = QuotedCRStrip
		}
		if req.UTF8.IsFalse() {
			miOpts.OutputEncoding = ""
		}
		miOpts.IncludeMessageID = req.MessageID
		miOpts.Converter = converter
		miOpts.ScissorsMatcher = scissorsMatcher

		pm, err := ParseMailInfo(ctx, req.Ordinal, req.RawMail, miOpts)
		if err != nil {
			return worktree.AMMailItem{}, err
		}
		if authorOverride == nil && strings.TrimSpace(pm.AuthorEmail) == "" && strings.TrimSpace(pm.Author.Email) == "" {
			return worktree.AMMailItem{}, &MalformedPatchMailError{
				MessageOrdinal: req.Ordinal,
				Reason:         "patch mail is missing author email",
			}
		}
		return worktree.AMMailItem{
			RawMail:        bytes.Clone(req.RawMail),
			Patch:          bytes.Clone(pm.Patch),
			Message:        assembleAMCommitMessage(pm, signoff, committer, resolver, clock, ctx),
			Subject:        pm.Subject,
			MessageID:      pm.MessageID,
			Author:         pm.Author,
			OriginalCommit: pm.OriginalCommit,
			Info:           bytes.Clone(pm.Info),
		}, nil
	})
}

func normalizeWorktreeAuthorError(ordinal int, err error) error {
	var noID *merge.NoIdentityError
	if errors.As(err, &noID) && noID != nil && noID.Role == merge.IdentityAuthor &&
		strings.Contains(noID.Reason, "missing author email") {
		if ordinal <= 0 {
			ordinal = 1
		}
		return &MalformedPatchMailError{
			MessageOrdinal: ordinal,
			Reason:         noID.Reason,
			Cause:          err,
		}
	}
	return err
}

func ensurePatchMailHasAuthor(m *PatchMail) {
	if m.AuthorEmail == "" && m.Author.Email != "" {
		m.AuthorEmail = m.Author.Email
	}
	if m.AuthorName == "" && m.Author.Name != "" {
		m.AuthorName = m.Author.Name
	}
	if m.AuthorName == "" && m.AuthorEmail != "" {
		m.AuthorName = m.AuthorEmail
	}
	if m.Author.Email == "" && m.AuthorEmail != "" {
		m.Author.Email = m.AuthorEmail
	}
	if m.Author.Name == "" && m.AuthorName != "" {
		m.Author.Name = m.AuthorName
	}
}

func runWorktreeAM(
	ctx context.Context,
	wt *worktree.Worktree,
	mails []PatchMail,
	opts AMOptions,
	miPersist MailInfoOptions,
	hasMIPersist bool,
) (AMResult, error) {
	// Refuse missing author on the first applicable mail before recording
	// `.git/rebase-apply/` or updating `ORIG_HEAD`.
	if opts.AuthorOverride == nil && len(mails) > 0 {
		first := mails[0]
		ensurePatchMailHasAuthor(&first)
		hasPatch0 := len(bytes.TrimSpace(first.Patch)) > 0
		if strings.TrimSpace(first.AuthorEmail) == "" && (hasPatch0 || opts.EmptyPolicy != worktree.AMEmptyDrop) {
			ord := first.Ordinal
			if ord <= 0 {
				ord = 1
			}
			return AMResult{}, wrapAMOpErr("Run", "mailinfo", ord, &MalformedPatchMailError{
				MessageOrdinal: ord,
				Reason:         "patch mail is missing author email",
			})
		}
	}

	items := make([]worktree.AMMailItem, len(mails))
	for i := range mails {
		m := mails[i]
		ensurePatchMailHasAuthor(&m)
		raw := m.ConvertedMail
		if len(raw) == 0 {
			raw = m.RawMail
		}
		if len(raw) == 0 {
			raw = synthesizeRawFromDecoded(m)
		}
		items[i] = worktree.AMMailItem{
			RawMail:        bytes.Clone(raw),
			Patch:          bytes.Clone(m.Patch),
			Message:        assembleAMCommitMessage(m, opts.SignOff, opts.Committer, opts.IdentityResolver, opts.Clock, ctx),
			Subject:        m.Subject,
			MessageID:      m.MessageID,
			Author:         m.Author,
			OriginalCommit: m.OriginalCommit,
			Info:           bytes.Clone(m.Info),
		}
	}

	startOpts := worktree.DefaultAMStartOptions()
	startOpts.Mails = items
	startOpts.MessageID = opts.IncludeMessageID
	if hasMIPersist {
		switch miPersist.SubjectCleanup {
		case SubjectCleanupKeep:
			startOpts.Keep = worktree.AMKeepSubject
		case SubjectCleanupKeepNonPatch:
			startOpts.Keep = worktree.AMKeepNonPatchBrackets
		default:
			startOpts.Keep = worktree.AMKeepStrip
		}
		if miPersist.Scissors {
			startOpts.Scissors = worktree.AMScissorsEnabled
		} else {
			startOpts.Scissors = worktree.AMScissorsDisabled
		}
		switch miPersist.QuotedCR {
		case QuotedCRNowarn:
			startOpts.QuotedCR = worktree.AMQuotedCRNowarn
		case QuotedCRWarn:
			startOpts.QuotedCR = worktree.AMQuotedCRWarn
		case QuotedCRStrip:
			startOpts.QuotedCR = worktree.AMQuotedCRStrip
		}
		startOpts.UTF8 = miPersist.OutputEncoding != ""
	}
	startOpts.EmptyPolicy = opts.EmptyPolicy
	startOpts.IgnoreDate = opts.IgnoreDate
	startOpts.CommitterDateIsAuthorDate = opts.CommitterDateIsAuthorDate
	startOpts.NoVerify = opts.NoVerify
	startOpts.AMHooks = opts.Hooks
	startOpts.MailDecoder = makeWorktreeMailDecoder(opts.Converter, opts.ScissorsMatcher, opts.AuthorOverride, opts.SignOff, opts.Committer, opts.IdentityResolver, opts.Clock)
	startOpts.ReflogAction = opts.ReflogAction
	startOpts.ExplicitHistoryMessage = opts.ExplicitHistoryMessage
	startOpts.Prepare.Author = opts.AuthorOverride
	startOpts.Prepare.Committer = opts.Committer
	startOpts.Prepare.IdentityResolver = opts.IdentityResolver
	startOpts.Prepare.Clock = opts.Clock
	startOpts.Prepare.Signer = opts.Signer
	startOpts.Prepare.SignatureFormats = slices.Clone(opts.SignatureFormats)
	startOpts.Prepare.Signoff = opts.SignOff
	startOpts.Prepare.ProgramPermission = opts.ProgramPermission
	startOpts.PatchParse = opts.PatchParse
	startOpts.PatchApply = opts.PatchApply
	startOpts.Merge = opts.Merge
	startOpts.Filter = opts.Filter
	startOpts.Ignore = opts.Ignore
	startOpts.ReadOnly = opts.ReadOnly
	startOpts.PathValidator = opts.PathValidator
	startOpts.ConflictRecorder = opts.ConflictRecorder
	if opts.RerereAutoUpdate != RerereAutoUpdateDefault {
		startOpts.AutoUpdateRerere = opt.ToggleOf(opts.RerereAutoUpdate == RerereAutoUpdateEnabled)
	}
	startOpts.LockWaitBound = opts.LockWaitBound

	wtCtx := ctx
	if opts.HistoryMode == reflog.HistoryAlways {
		wtCtx = reflog.WithRecordHistory(wtCtx)
	}
	wtRes, err := wt.StartAM(wtCtx, startOpts)
	if err != nil {
		failedOrd := len(wtRes.StepOutcomes) + 1
		err = normalizeWorktreeAuthorError(failedOrd, err)
		return AMResult{}, wrapAMOpErr("Run", "worktree", failedOrd, err)
	}
	for _, oc := range wtRes.StepOutcomes {
		if oc.CommitID.IsSet() {
			emitPatchMailEvent(opts.Events, EventStepApplied, oc.Ordinal, oc.CommitID, oc.HistoryMessage)
		} else {
			emitPatchMailEvent(opts.Events, EventStepSkipped, oc.Ordinal, object.ID{}, "skipped or dropped mail")
		}
	}
	var pend *PatchMail
	if wtRes.Stopped && wtRes.StoppedPatch >= 1 && wtRes.StoppedPatch <= len(mails) {
		cp := clonePatchMail(mails[wtRes.StoppedPatch-1])
		pend = &cp
	}
	if wtRes.Stopped {
		emitPatchMailEvent(opts.Events, EventStopped, wtRes.StoppedPatch, wtRes.TipCommitID, string(wtRes.StopReason))
	}
	return AMResult{
		Stopped:          wtRes.Stopped,
		StopReason:       wtRes.StopReason,
		StoppedOrdinal:   wtRes.StoppedPatch,
		PendingMail:      pend,
		PendingMessage:   wtRes.PendingMessage,
		Conflicts:        wtRes.Conflicts,
		TipCommitID:      wtRes.TipCommitID,
		CompletedCommits: wtRes.CompletedCommits,
		PersistedIDs:     wtRes.PersistedIDs,
		PostHookReports:  wtRes.PostHookReports,
		StepOutcomes:     wtRes.StepOutcomes,
	}, nil
}

func synthesizeRawFromDecoded(m PatchMail) []byte {
	var b bytes.Buffer
	if m.AuthorEmail != "" {
		_, _ = fmt.Fprintf(&b, "From: %s <%s>\n", m.AuthorName, m.AuthorEmail)
	}
	if m.AuthorDateRaw != "" {
		_, _ = fmt.Fprintf(&b, "Date: %s\n", m.AuthorDateRaw)
	}
	if m.Subject != "" {
		_, _ = fmt.Fprintf(&b, "Subject: %s\n", m.Subject)
	}
	b.WriteByte('\n')
	if len(m.Body) > 0 {
		b.Write(m.Body)
		if m.Body[len(m.Body)-1] != '\n' {
			b.WriteByte('\n')
		}
	}
	if len(m.Patch) > 0 {
		b.WriteString("---\n")
		b.Write(m.Patch)
	}
	return b.Bytes()
}

// assembleAMCommitMessage builds `<Subject>\n\n<Body>` with native
// trailing-space cleanup and optional signoff.
func assembleAMCommitMessage(
	m PatchMail,
	signoff bool,
	committer *merge.Actor,
	resolver merge.IdentityResolver,
	clock object.Clock,
	ctx context.Context,
) []byte {
	var sb strings.Builder
	subj := strings.TrimSpace(m.Subject)
	body := string(m.Body)
	if subj != "" {
		sb.WriteString(subj)
		sb.WriteByte('\n')
		trimmedBody := skipLeadingBlankLines(body)
		if trimmedBody != "" {
			sb.WriteByte('\n')
			sb.WriteString(trimmedBody)
		}
	} else {
		sb.WriteString(skipLeadingBlankLines(body))
	}
	cleaned, _ := merge.CleanMessageBytes([]byte(sb.String()), merge.CleanupWhitespace, "")
	if signoff {
		name, email := resolveCommitterNameEmail(ctx, committer, resolver, clock)
		if name != "" && email != "" {
			cleaned = merge.AppendSignoff(cleaned, object.Identity{Name: name, Email: email}, "#")
		}
	}
	return cleaned
}

func resolveCommitterNameEmail(
	ctx context.Context,
	explicit *merge.Actor,
	resolver merge.IdentityResolver,
	_ object.Clock,
) (string, string) {
	if explicit != nil && explicit.Name != "" && explicit.Email != "" {
		return explicit.Name, explicit.Email
	}
	if resolver != nil {
		if act, err := resolver.ResolveIdentity(ctx, merge.IdentityCommitter); err == nil {
			return act.Name, act.Email
		}
	}
	return "", ""
}

type coreAMRunner struct {
	format     object.Format
	mails      []PatchMail
	opts       AMOptions
	lastReport *patch.ApplicationReport
}

func (r *coreAMRunner) RunAMStep(ctx context.Context, req merge.AMStepRequest) (merge.AMStepResult, error) {
	if req.MailStepIndex < 0 || req.MailStepIndex >= len(r.mails) {
		return merge.AMStepResult{}, &InvalidMailOptionsError{
			Operation: "RunAMStep",
			Option:    "MailStepIndex",
			Reason:    fmt.Sprintf("mail step index %d out of range [0, %d)", req.MailStepIndex, len(r.mails)),
		}
	}
	m := r.mails[req.MailStepIndex]
	ordinal := m.Ordinal
	if ordinal <= 0 {
		ordinal = req.MailStepIndex + 1
	}

	hasPatch := len(bytes.TrimSpace(m.Patch)) > 0
	if !hasPatch && r.opts.EmptyPolicy == worktree.AMEmptyDrop {
		return merge.AMStepResult{
			Disposition: merge.DispositionEmptyDropped,
		}, nil
	}

	// Resolve author & committer identities.
	authIdent, commIdent, err := resolveCoreAMIdentities(ctx, ordinal, m, r.opts)
	if err != nil {
		return merge.AMStepResult{}, err
	}

	msgBytes := assembleAMCommitMessage(m, r.opts.SignOff, &merge.Actor{Name: commIdent.Name, Email: commIdent.Email}, nil, nil, ctx)

	if !hasPatch {
		switch r.opts.EmptyPolicy {
		case worktree.AMEmptyKeep:
			// Prepare empty commit below!
		default:
			return merge.AMStepResult{
				Stopped:          true,
				StopDiagnostic:   "Patch is empty.",
				AssembledMessage: msgBytes,
				Author:           authIdent,
			}, nil
		}
	}

	var curTree object.Tree
	var parents []object.Commit
	if req.CurrentTip != nil {
		t, tErr := req.CurrentTip.Tree(ctx)
		if tErr != nil {
			return merge.AMStepResult{}, tErr
		}
		curTree = object.BindReader(t, req.Objects).(object.Tree)
		parents = []object.Commit{req.CurrentTip}
	}

	hctx := merge.AMHookContext{
		Ordinal:      ordinal,
		StepPosition: req.Position,
		Author:       authIdent,
		Subject:      m.Subject,
		MessageID:    m.MessageID,
	}
	if req.CurrentTip != nil {
		hctx.ParentID = req.CurrentTip.ID()
	}
	if r.opts.BranchBinding != nil {
		hctx.Ref = r.opts.BranchBinding.Ref
	}

	var stepHooks []merge.HookReport

	// 1. `applypatch-msg` before patch application.
	if r.opts.Hooks.ApplypatchMsg != nil {
		if r.opts.NoVerify || r.opts.Hooks.SkipApplypatchMsg {
			stepHooks = append(stepHooks, merge.HookReport{Role: merge.HookApplypatchMsg, Skipped: true})
		} else {
			if ext, ok := r.opts.Hooks.ApplypatchMsg.(merge.ExternalProgramHook); ok {
				if pErr := merge.CheckExternalProgramPermission(ctx, r.opts.ProgramPermission, ext, merge.HookApplypatchMsg); pErr != nil {
					return merge.AMStepResult{}, pErr
				}
			}
			rep, hOut, hErr := r.opts.Hooks.ApplypatchMsg.RunApplypatchMsg(ctx, hctx, bytes.Clone(msgBytes))
			if hErr != nil {
				if errors.Is(hErr, context.Canceled) || errors.Is(hErr, context.DeadlineExceeded) || errors.Is(hErr, merge.ErrProgramRefused) || errors.Is(hErr, merge.ErrStorageFailure) {
					return merge.AMStepResult{}, hErr
				}
				return merge.AMStepResult{}, &merge.HookRefusedError{
					Role:           merge.HookApplypatchMsg,
					MessageOrdinal: ordinal,
					Output:         bytes.Clone(hOut),
					Cause:          hErr,
				}
			}
			if rep != nil {
				msgBytes = bytes.Clone(rep)
			}
			stepHooks = append(stepHooks, merge.HookReport{Role: merge.HookApplypatchMsg, Ran: true, Output: bytes.Clone(hOut)})
		}
	} else if r.opts.Hooks.SkipApplypatchMsg {
		stepHooks = append(stepHooks, merge.HookReport{Role: merge.HookApplypatchMsg, Skipped: true})
	}

	resultTree := curTree
	objReader := req.Objects
	if hasPatch {
		parseOpts := r.opts.PatchParse
		if r.opts.PatchApply.StripComponents != patch.DefaultStripComponents && parseOpts.StripComponents == patch.DefaultStripComponents {
			parseOpts.StripComponents = r.opts.PatchApply.StripComponents
		}
		parsedSet, pErr := patch.Parse(ctx, m.Patch, parseOpts)
		if pErr != nil || len(parsedSet.Files) == 0 {
			if errors.Is(pErr, context.Canceled) || errors.Is(pErr, context.DeadlineExceeded) {
				return merge.AMStepResult{}, pErr
			}
			return merge.AMStepResult{
				Stopped:          true,
				StopDiagnostic:   "Patch is empty or malformed.",
				AssembledMessage: msgBytes,
				Author:           authIdent,
				HookReports:      stepHooks,
			}, nil
		}

		tRes, tErr := merge.ApplyAMPatchToTree(
			ctx,
			req.Objects,
			r.format,
			curTree,
			parsedSet,
			r.opts.PatchApply,
			r.opts.Merge,
			firstSubjectLine(msgBytes),
		)
		if tErr != nil {
			if errors.Is(tErr, context.Canceled) || errors.Is(tErr, context.DeadlineExceeded) {
				return merge.AMStepResult{}, tErr
			}
			return merge.AMStepResult{
				Stopped:          true,
				StopDiagnostic:   tErr.Error(),
				AssembledMessage: msgBytes,
				Author:           authIdent,
				HookReports:      stepHooks,
			}, nil
		}
		r.lastReport = tRes.Report
		if tRes.AlreadyApplied {
			return merge.AMStepResult{
				Disposition: merge.DispositionEmptyDropped,
				HookReports: stepHooks,
			}, nil
		}
		if !tRes.Clean {
			return merge.AMStepResult{
				Stopped:        true,
				StopDiagnostic: "patch failed to apply cleanly",
				Tree:           tRes.Tree,
				Conflicts: func() []merge.Conflict {
					if tRes.MergeResult != nil {
						return tRes.MergeResult.Conflicts
					}
					return nil
				}(),
				AssembledMessage: msgBytes,
				Author:           authIdent,
				HookReports:      stepHooks,
			}, nil
		}
		resultTree = tRes.Tree
		if tRes.Reader != nil {
			objReader = tRes.Reader
		}
	} else if resultTree == nil {
		emptyT, eErr := object.NewTree(ctx, r.format, nil)
		if eErr != nil {
			return merge.AMStepResult{}, eErr
		}
		resultTree = emptyT
	}

	hctx.Tree = resultTree.ID()

	// 2. `pre-applypatch` after clean application and before commit creation.
	if r.opts.Hooks.PreApplypatch != nil {
		if r.opts.NoVerify || r.opts.Hooks.SkipPreApplypatch {
			stepHooks = append(stepHooks, merge.HookReport{Role: merge.HookPreApplypatch, Skipped: true})
		} else {
			if ext, ok := r.opts.Hooks.PreApplypatch.(merge.ExternalProgramHook); ok {
				if pErr := merge.CheckExternalProgramPermission(ctx, r.opts.ProgramPermission, ext, merge.HookPreApplypatch); pErr != nil {
					return merge.AMStepResult{}, pErr
				}
			}
			preOut, hErr := r.opts.Hooks.PreApplypatch.RunPreApplypatch(ctx, hctx)
			if hErr != nil {
				if errors.Is(hErr, context.Canceled) || errors.Is(hErr, context.DeadlineExceeded) || errors.Is(hErr, merge.ErrProgramRefused) || errors.Is(hErr, merge.ErrStorageFailure) {
					return merge.AMStepResult{}, hErr
				}
				return merge.AMStepResult{}, &merge.HookRefusedError{
					Role:           merge.HookPreApplypatch,
					MessageOrdinal: ordinal,
					Output:         bytes.Clone(preOut),
					Cause:          hErr,
				}
			}
			stepHooks = append(stepHooks, merge.HookReport{Role: merge.HookPreApplypatch, Ran: true, Output: bytes.Clone(preOut)})
		}
	} else if r.opts.Hooks.SkipPreApplypatch {
		stepHooks = append(stepHooks, merge.HookReport{Role: merge.HookPreApplypatch, Skipped: true})
	}

	// Build commit.
	authWhen := authIdent.When
	commWhen := commIdent.When
	prepReq := merge.DefaultPrepareCommitRequest()
	prepReq.Format = r.format
	prepReq.Tree = resultTree
	prepReq.Parents = parents
	prepReq.Author = &merge.Actor{Name: authIdent.Name, Email: authIdent.Email, When: &authWhen}
	prepReq.Committer = &merge.Actor{Name: commIdent.Name, Email: commIdent.Email, When: &commWhen}
	prepReq.Signer = r.opts.Signer
	prepReq.SignatureFormats = slices.Clone(r.opts.SignatureFormats)
	prepReq.ProgramPermission = r.opts.ProgramPermission
	prepReq.Message = msgBytes
	prepReq.Provenance = merge.ProvenanceMessage
	prepReq.CleanupMode = merge.CleanupVerbatim
	prepReq.AllowEmpty = true
	prepReq.Context = merge.CommitContextOrdinary

	prepared, err := merge.PrepareCommit(ctx, objReader, prepReq)
	if err != nil {
		return merge.AMStepResult{}, err
	}

	histMsg := buildCoreAMHistoryMessage(msgBytes, r.opts.ReflogAction, r.opts.ExplicitHistoryMessage)
	return merge.AMStepResult{
		Disposition:      merge.DispositionRewritten,
		Tree:             resultTree,
		Commit:           prepared.Commit,
		AssembledMessage: msgBytes,
		Author:           authIdent,
		HistoryMessage:   histMsg,
		HookReports:      stepHooks,
	}, nil
}

func resolveCoreAMIdentities(ctx context.Context, ordinal int, m PatchMail, opts AMOptions) (object.Identity, object.Identity, error) {
	ensurePatchMailHasAuthor(&m)
	var comm object.Identity
	if opts.Committer != nil && opts.Committer.Name != "" && opts.Committer.Email != "" {
		comm.Name = opts.Committer.Name
		comm.Email = opts.Committer.Email
		if opts.Committer.When != nil {
			comm.When = *opts.Committer.When
		} else if opts.Clock != nil {
			now := opts.Clock.Now()
			_, zSec := now.Zone()
			comm.When = object.RecordedTime{Seconds: now.Unix(), OffsetMinutes: int16(zSec / 60)}
		}
	} else if opts.IdentityResolver != nil {
		act, err := opts.IdentityResolver.ResolveIdentity(ctx, merge.IdentityCommitter)
		if err != nil {
			return object.Identity{}, object.Identity{}, err
		}
		comm.Name = act.Name
		comm.Email = act.Email
		if act.When != nil {
			comm.When = *act.When
		} else if opts.Clock != nil {
			now := opts.Clock.Now()
			_, zSec := now.Zone()
			comm.When = object.RecordedTime{Seconds: now.Unix(), OffsetMinutes: int16(zSec / 60)}
		}
	} else {
		return object.Identity{}, object.Identity{}, &merge.NoIdentityError{
			Role:   merge.IdentityCommitter,
			Reason: "explicit Committer or IdentityResolver is required",
		}
	}

	var auth object.Identity
	if opts.AuthorOverride != nil {
		if strings.TrimSpace(opts.AuthorOverride.Email) == "" {
			return object.Identity{}, object.Identity{}, &merge.NoIdentityError{
				Role:   merge.IdentityAuthor,
				Reason: "AuthorOverride requires a non-empty Email",
			}
		}
		auth.Email = opts.AuthorOverride.Email
		auth.Name = opts.AuthorOverride.Name
		if strings.TrimSpace(auth.Name) == "" {
			auth.Name = auth.Email
		}
		if opts.AuthorOverride.When != nil {
			auth.When = *opts.AuthorOverride.When
		} else {
			auth.When = comm.When
		}
	} else {
		if strings.TrimSpace(m.AuthorEmail) == "" {
			return object.Identity{}, object.Identity{}, &MalformedPatchMailError{
				MessageOrdinal: ordinal,
				Reason:         "patch mail is missing author email",
			}
		}
		auth = m.Author
		if strings.TrimSpace(auth.Name) == "" {
			auth.Name = auth.Email
		}
		if !m.HasAuthorTime {
			auth.When = comm.When
		}
	}

	if opts.IgnoreDate {
		if opts.Clock == nil {
			return object.Identity{}, object.Identity{}, &merge.NoIdentityError{
				Role:   merge.IdentityAuthor,
				Reason: "IgnoreDate requires a non-nil Clock",
			}
		}
		now := opts.Clock.Now()
		_, zSec := now.Zone()
		auth.When = object.RecordedTime{Seconds: now.Unix(), OffsetMinutes: int16(zSec / 60)}
	}
	if opts.CommitterDateIsAuthorDate {
		comm.When = auth.When
	}
	return auth, comm, nil
}

func firstSubjectLine(msg []byte) string {
	trimmed := skipLeadingBlankLines(string(msg))
	if nl := strings.IndexByte(trimmed, '\n'); nl >= 0 {
		return strings.TrimSpace(trimmed[:nl])
	}
	return strings.TrimSpace(trimmed)
}

func buildCoreAMHistoryMessage(finalMsg []byte, actionOverride, explicitMsg string) string {
	if explicitMsg != "" {
		return merge.NormalizeHistoryMessage(explicitMsg)
	}
	act := "am"
	if strings.TrimSpace(actionOverride) != "" {
		act = strings.TrimSpace(actionOverride)
	}
	subj := firstSubjectLine(finalMsg)
	if subj == "" {
		return merge.NormalizeHistoryMessage(act)
	}
	return merge.NormalizeHistoryMessage(fmt.Sprintf("%s: %s", act, subj))
}

func runCoreSequenceAM(
	ctx context.Context,
	target Target,
	mails []PatchMail,
	explicitTip object.Commit,
	opts AMOptions,
) (AMResult, error) {
	// Preflight `post-applypatch` external program permission BEFORE persisting
	// finalization; in computational mode no external post-program is allowed to
	// run.
	if opts.Mode == merge.ModePersisting && opts.Hooks.PostApplypatch != nil && !opts.Hooks.SkipPostApplypatch {
		if ext, ok := opts.Hooks.PostApplypatch.(merge.ExternalProgramHook); ok {
			if pErr := merge.CheckExternalProgramPermission(ctx, opts.ProgramPermission, ext, merge.HookPostApplypatch); pErr != nil {
				return AMResult{}, wrapAMOpErr("Run", "permission", 0, pErr)
			}
		}
	}

	curTip := explicitTip
	if curTip == nil && target.refs != nil && opts.BranchBinding != nil && !opts.BranchBinding.Ref.IsZero() {
		res, rErr := reference.Resolve(ctx, target.refs, opts.BranchBinding.Ref)
		if rErr != nil && !errors.Is(rErr, reference.ErrNotExist) {
			return AMResult{}, wrapAMOpErr("Run", "resolve-tip", 0, rErr)
		}
		if rErr == nil && !res.Unborn && res.ID.IsSet() {
			cObj, oErr := target.objs.Object(ctx, res.ID)
			if oErr != nil {
				return AMResult{}, wrapAMOpErr("Run", "resolve-tip", 0, oErr)
			}
			peeled, pErr := revision.PeelToKind(ctx, object.BindReader(cObj, target.objs), object.KindCommit)
			if pErr != nil {
				return AMResult{}, wrapAMOpErr("Run", "resolve-tip", 0, pErr)
			}
			curTip = object.BindReader(peeled, target.objs).(object.Commit)
		}
	}

	insts := make([]merge.Instruction, len(mails))
	for i, m := range mails {
		insts[i] = merge.Instruction{
			Kind:          merge.InstMail,
			Subject:       m.Subject,
			MailStepIndex: i,
		}
	}

	runner := &coreAMRunner{
		format: target.format,
		mails:  mails,
		opts:   opts,
	}

	seqOpts := merge.DefaultCherryPickSequenceOptions()
	seqOpts.HistoryMode = opts.HistoryMode
	seqOpts.Prepare.Author = opts.AuthorOverride
	seqOpts.Prepare.Committer = opts.Committer
	seqOpts.Prepare.IdentityResolver = opts.IdentityResolver
	seqOpts.Prepare.Clock = opts.Clock
	seqOpts.Prepare.Signer = opts.Signer
	seqOpts.Prepare.SignatureFormats = slices.Clone(opts.SignatureFormats)
	seqOpts.Prepare.Signoff = opts.SignOff
	seqOpts.Prepare.IgnoreDate = opts.IgnoreDate
	seqOpts.Prepare.CommitterDateIsAuthorDate = opts.CommitterDateIsAuthorDate
	seqOpts.Prepare.ActionOverride = opts.ReflogAction
	seqOpts.Prepare.HistoryMessage = opts.ExplicitHistoryMessage
	seqOpts.Prepare.ProgramPermission = opts.ProgramPermission

	var persister object.Persister
	var refStore reference.Store
	if opts.Mode == merge.ModePersisting {
		var pErr error
		persister, refStore, pErr = target.requirePersistStores("Run", opts.BranchBinding != nil || opts.OrigHeadBinding != nil)
		if pErr != nil {
			return AMResult{}, pErr
		}
	}

	seqRes, err := merge.RunSequence(ctx, target.objs, persister, refStore, merge.RunSequenceRequest{
		Kind:            merge.SequenceAM,
		Mode:            opts.Mode,
		Instructions:    insts,
		CurrentTip:      curTip,
		BranchBinding:   opts.BranchBinding,
		OrigHeadBinding: opts.OrigHeadBinding,
		Options:         seqOpts,
		AMRunner:        runner,
	})
	if err != nil {
		return AMResult{}, wrapAMOpErr("Run", "sequence", 0, err)
	}
	return finishCoreSequenceAMResult(ctx, "Run", target, seqRes, mails, opts, runner.lastReport, nil)
}

func finishCoreSequenceAMResult(
	ctx context.Context,
	op string,
	target Target,
	seqRes merge.SequenceResult,
	mails []PatchMail,
	opts AMOptions,
	lastReport *patch.ApplicationReport,
	extraStepHooks map[int][]merge.HookReport,
) (AMResult, error) {
	stepsCopy := make([]merge.SequenceStepOutcome, len(seqRes.CompletedSteps))
	for i, st := range seqRes.CompletedSteps {
		cp := st
		if extra, ok := extraStepHooks[st.Position]; ok && len(extra) > 0 {
			cp.HookReports = append(slices.Clone(extra), cp.HookReports...)
		}
		stepsCopy[i] = cp
	}
	out := AMResult{
		Stopped:          seqRes.Stopped,
		StopReason:       seqRes.StopReason,
		Conflicts:        seqRes.Conflicts,
		PendingReport:    lastReport,
		GeneratedObjects: seqRes.GeneratedObjects,
		RefIntents:       seqRes.RefIntents,
		SequenceOutcomes: stepsCopy,
	}
	for _, p := range seqRes.PersistedObjects {
		out.PersistedIDs = append(out.PersistedIDs, p.ID)
	}
	genByID := make(map[object.ID]object.Object, len(seqRes.GeneratedObjects))
	for _, g := range seqRes.GeneratedObjects {
		if g != nil {
			genByID[g.ID()] = g
		}
	}

	type committedStepInfo struct {
		step   merge.SequenceStepOutcome
		commit object.Commit
	}
	var committedSteps []committedStepInfo
	for _, st := range stepsCopy {
		ord := st.Position + 1
		if st.Position >= 0 && st.Position < len(mails) && mails[st.Position].Ordinal > 0 {
			ord = mails[st.Position].Ordinal
		}
		if st.ResultCommitID.IsSet() {
			out.CompletedCommits = append(out.CompletedCommits, st.ResultCommitID)
			emitPatchMailEvent(opts.Events, EventStepApplied, ord, st.ResultCommitID, st.HistoryMessage)
			var foundCommit object.Commit
			if g, ok := genByID[st.ResultCommitID]; ok {
				if cm, cOK := g.(object.Commit); cOK {
					foundCommit = cm
				}
			}
			if foundCommit == nil && target.objs != nil {
				if obj, oErr := target.objs.Object(ctx, st.ResultCommitID); oErr == nil {
					if cm, cOK := object.BindReader(obj, target.objs).(object.Commit); cOK {
						foundCommit = cm
					}
				}
			}
			if foundCommit != nil {
				out.CreatedCommits = append(out.CreatedCommits, foundCommit)
				committedSteps = append(committedSteps, committedStepInfo{step: st, commit: foundCommit})
			}
		} else {
			emitPatchMailEvent(opts.Events, EventStepSkipped, ord, object.ID{}, "skipped or dropped mail")
		}
	}
	if seqRes.CurrentTip != nil {
		out.TipCommitID = seqRes.CurrentTip.ID()
	}

	if seqRes.Stopped && seqRes.Resume != nil {
		out.PendingMessage = seqRes.Resume.PendingMessage()
		mailsCopy := make([]PatchMail, len(mails))
		for i, m := range mails {
			mailsCopy[i] = clonePatchMail(m)
		}
		out.Resume = &AMResume{
			seq:   seqRes.Resume,
			mails: mailsCopy,
			opts:  opts,
		}
		out.PendingMail = out.Resume.PendingMail()
		if out.PendingMail != nil {
			out.StoppedOrdinal = out.PendingMail.Ordinal
		} else {
			out.StoppedOrdinal = seqRes.Position + 1
		}
		emitPatchMailEvent(opts.Events, EventStopped, out.StoppedOrdinal, out.TipCommitID, string(seqRes.StopReason))
		return out, nil
	}

	// Finalization boundary: deliver `post-applypatch` notifications in
	// created-commit order correlated with the originating step & mail when
	// `ModePersisting`.
	if opts.Mode == merge.ModePersisting && opts.Hooks.PostApplypatch != nil {
		if opts.Hooks.SkipPostApplypatch {
			out.PostHookReports = append(out.PostHookReports, merge.HookReport{
				Role:    merge.HookPostApplypatch,
				Skipped: true,
			})
		} else {
			for _, cs := range committedSteps {
				cm := cs.commit
				st := cs.step
				ord := st.Position + 1
				var subj, msgID string
				if st.Position >= 0 && st.Position < len(mails) {
					pm := mails[st.Position]
					if pm.Ordinal > 0 {
						ord = pm.Ordinal
					}
					subj = pm.Subject
					msgID = pm.MessageID
				}
				if ext, ok := opts.Hooks.PostApplypatch.(merge.ExternalProgramHook); ok {
					if pErr := merge.CheckExternalProgramPermission(ctx, opts.ProgramPermission, ext, merge.HookPostApplypatch); pErr != nil {
						return out, wrapAMOpErr(op, "post-permission", ord, pErr)
					}
				}
				tr, _ := cm.Tree(ctx)
				var trID object.ID
				if tr != nil {
					trID = tr.ID()
				}
				var parentID object.ID
				if ps, pErr := cm.Parents(ctx); pErr == nil && len(ps) > 0 {
					parentID = ps[0].ID()
				}
				auth, _ := cm.Author(ctx)
				var targetRef reference.Name
				if opts.BranchBinding != nil {
					targetRef = opts.BranchBinding.Ref
				}
				hctx := merge.AMHookContext{
					Ordinal:        ord,
					StepPosition:   st.Position,
					Author:         auth,
					Subject:        subj,
					MessageID:      msgID,
					Tree:           trID,
					ParentID:       parentID,
					Ref:            targetRef,
					HistoryMessage: st.HistoryMessage,
				}
				pOut, pErr := opts.Hooks.PostApplypatch.RunPostApplypatch(ctx, hctx, cm.ID())
				out.PostHookReports = append(out.PostHookReports, merge.HookReport{
					Role:   merge.HookPostApplypatch,
					Ran:    true,
					Output: bytes.Clone(pOut),
					Err:    pErr,
				})
			}
		}
	}

	return out, nil
}

func mergeAMHooks(base, override merge.AMHooks) merge.AMHooks {
	out := base
	if override.ApplypatchMsg != nil {
		out.ApplypatchMsg = override.ApplypatchMsg
	}
	if override.PreApplypatch != nil {
		out.PreApplypatch = override.PreApplypatch
	}
	if override.PostApplypatch != nil {
		out.PostApplypatch = override.PostApplypatch
	}
	if override.SkipApplypatchMsg {
		out.SkipApplypatchMsg = true
	}
	if override.SkipPreApplypatch {
		out.SkipPreApplypatch = true
	}
	if override.SkipPostApplypatch {
		out.SkipPostApplypatch = true
	}
	return out
}

// Continue resumes a stopped worktree or worktree-less `am` session.
func Continue(ctx context.Context, target Target, opts AMContinueOptions) (AMResult, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in Continue is misuse")
	}
	if err := target.validateTarget("Continue"); err != nil {
		return AMResult{}, err
	}
	if !opts.EmptyPolicy.Valid() {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Continue", Option: "EmptyPolicy", Reason: "invalid AMEmptyPolicy"}
	}
	if !opts.HistoryMode.Valid() {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Continue", Option: "HistoryMode", Reason: "invalid reflog.HistoryMode"}
	}
	if !opts.RerereAutoUpdate.Valid() {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Continue", Option: "RerereAutoUpdate", Reason: "invalid RerereAutoUpdateMode"}
	}
	if err := merge.ValidateAMHooks(opts.Hooks); err != nil {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Continue", Option: "Hooks", Reason: err.Error(), Cause: err}
	}
	if fn, ok := opts.ProgramPermission.(merge.ProgramPermissionCheckerFunc); ok && fn == nil {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Continue", Option: "ProgramPermission", Reason: "nil ProgramPermissionCheckerFunc"}
	}
	if fn, ok := opts.IdentityResolver.(merge.IdentityResolverFunc); ok && fn == nil {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Continue", Option: "IdentityResolver", Reason: "nil IdentityResolverFunc"}
	}
	if fn, ok := opts.Converter.(EncodingConverterFunc); ok && fn == nil {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Continue", Option: "Converter", Reason: "nil EncodingConverterFunc"}
	}
	if fn, ok := opts.ScissorsMatcher.(pattern.Func); ok && fn == nil {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Continue", Option: "ScissorsMatcher", Reason: "nil pattern.Func"}
	}
	if fn, ok := opts.Signer.(signature.SignerFunc); ok && fn == nil {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Continue", Option: "Signer", Reason: "nil SignerFunc"}
	}
	if target.resume == nil && (target.mode != amTargetWorktree || target.wt == nil) {
		return AMResult{}, &InvalidMailOptionsError{
			Operation: "Continue",
			Option:    "Target",
			Reason:    "WithResume is required on a worktree-less Target",
		}
	}
	if err := ctx.Err(); err != nil {
		return AMResult{}, wrapAMOpErr("Continue", "validate", 0, err)
	}

	if target.resume != nil {
		resumed := target.resume
		rOpts := resumed.opts
		if opts.EmptyPolicy != worktree.AMEmptyStop {
			rOpts.EmptyPolicy = opts.EmptyPolicy
		}
		if opts.IgnoreDate {
			rOpts.IgnoreDate = true
		}
		if opts.CommitterDateIsAuthorDate {
			rOpts.CommitterDateIsAuthorDate = true
		}
		if opts.NoVerify {
			rOpts.NoVerify = true
		}
		if opts.AuthorOverride != nil {
			rOpts.AuthorOverride = opts.AuthorOverride
		}
		if opts.Committer != nil {
			rOpts.Committer = opts.Committer
		}
		if opts.IdentityResolver != nil {
			rOpts.IdentityResolver = opts.IdentityResolver
		}
		if opts.Clock != nil {
			rOpts.Clock = opts.Clock
		}
		if opts.Signer != nil {
			rOpts.Signer = opts.Signer
		}
		if len(opts.SignatureFormats) > 0 {
			rOpts.SignatureFormats = slices.Clone(opts.SignatureFormats)
		}
		rOpts.Hooks = mergeAMHooks(rOpts.Hooks, opts.Hooks)
		if opts.ProgramPermission != nil {
			rOpts.ProgramPermission = opts.ProgramPermission
		}
		if opts.Converter != nil {
			rOpts.Converter = opts.Converter
		}
		if opts.ScissorsMatcher != nil {
			rOpts.ScissorsMatcher = opts.ScissorsMatcher
		}
		if opts.GlobCompiler != nil {
			rOpts.PatchApply.GlobCompiler = opts.GlobCompiler
		}
		if opts.Events != nil {
			rOpts.Events = opts.Events
		}
		if opts.ReflogAction != "" {
			rOpts.ReflogAction = opts.ReflogAction
		}
		if opts.ExplicitHistoryMessage != "" {
			rOpts.ExplicitHistoryMessage = opts.ExplicitHistoryMessage
		}
		if opts.HistoryMode != reflog.HistoryDisabled {
			rOpts.HistoryMode = opts.HistoryMode
		}
		if m, ok := opts.Merge.Get(); ok {
			rOpts.Merge = m
		}
		if opts.RerereAutoUpdate != RerereAutoUpdateDefault {
			rOpts.RerereAutoUpdate = opts.RerereAutoUpdate
		}

		curPos := resumed.seq.Cursor()
		ord := curPos + 1
		var pend *PatchMail
		if p := resumed.PendingMail(); p != nil {
			pend = p
			if p.Ordinal > 0 {
				ord = p.Ordinal
			}
		}

		isStoppedEmptyMail := resumed.seq.StopReason() == merge.StopEmpty ||
			(resumed.seq.StopReason() == merge.StopAM && pend != nil && len(bytes.TrimSpace(pend.Patch)) == 0 && len(resumed.seq.PendingConflicts()) == 0)

		resolvedTree := opts.ResolvedTree
		var preStepTreeID object.ID
		var preStepParentID object.ID
		if curTip := resumed.seq.CurrentTip(); curTip != nil {
			preStepParentID = curTip.ID()
			t, tErr := curTip.Tree(ctx)
			if tErr != nil {
				t, tErr = object.BindReader(curTip, target.objs).(object.Commit).Tree(ctx)
			}
			if tErr == nil && t != nil {
				preStepTreeID = t.ID()
				if resolvedTree == nil && isStoppedEmptyMail {
					if _, uErr := t.Entries(ctx); uErr != nil {
						resolvedTree = object.BindReader(t, target.objs).(object.Tree)
					} else {
						resolvedTree = t
					}
				}
			}
		} else if resolvedTree == nil && isStoppedEmptyMail {
			if emptyT, eErr := object.NewTree(ctx, target.format, nil); eErr == nil {
				resolvedTree = emptyT
			}
		}

		// Determine whether continuation would be refused as empty BEFORE invoking `pre-applypatch`.
		wouldRefuseEmpty := false
		if resolvedTree != nil && !opts.AllowEmpty {
			if preStepTreeID.IsSet() {
				wouldRefuseEmpty = resolvedTree.ID() == preStepTreeID
			} else if emptyT, eErr := object.NewTree(ctx, target.format, nil); eErr == nil {
				wouldRefuseEmpty = resolvedTree.ID() == emptyT.ID()
			}
		}

		hookAuthor := resolveContinueAMHookAuthor(resumed.seq.PendingAuthor(), opts.AuthorOverride, rOpts)

		var extraHooks map[int][]merge.HookReport
		if resolvedTree != nil && !wouldRefuseEmpty && rOpts.Hooks.PreApplypatch != nil {
			if rOpts.NoVerify || rOpts.Hooks.SkipPreApplypatch {
				extraHooks = map[int][]merge.HookReport{
					curPos: {{Role: merge.HookPreApplypatch, Skipped: true}},
				}
			} else {
				if ext, ok := rOpts.Hooks.PreApplypatch.(merge.ExternalProgramHook); ok {
					if pErr := merge.CheckExternalProgramPermission(ctx, rOpts.ProgramPermission, ext, merge.HookPreApplypatch); pErr != nil {
						return AMResult{}, wrapAMOpErr("Continue", "permission", ord, pErr)
					}
				}
				var targetRef reference.Name
				if rOpts.BranchBinding != nil {
					targetRef = rOpts.BranchBinding.Ref
				}
				hctx := merge.AMHookContext{
					Ordinal:      ord,
					StepPosition: curPos,
					Author:       hookAuthor,
					Tree:         resolvedTree.ID(),
					ParentID:     preStepParentID,
					Ref:          targetRef,
				}
				if pend != nil {
					hctx.Subject = pend.Subject
					hctx.MessageID = pend.MessageID
				}
				preOut, hErr := rOpts.Hooks.PreApplypatch.RunPreApplypatch(ctx, hctx)
				if hErr != nil {
					if errors.Is(hErr, context.Canceled) || errors.Is(hErr, context.DeadlineExceeded) || errors.Is(hErr, merge.ErrProgramRefused) || errors.Is(hErr, merge.ErrStorageFailure) {
						return AMResult{}, wrapAMOpErr("Continue", "hook", ord, hErr)
					}
					return AMResult{}, wrapAMOpErr("Continue", "hook", ord, &merge.HookRefusedError{
						Role:           merge.HookPreApplypatch,
						MessageOrdinal: ord,
						Output:         bytes.Clone(preOut),
						Cause:          hErr,
					})
				}
				extraHooks = map[int][]merge.HookReport{
					curPos: {{Role: merge.HookPreApplypatch, Ran: true, Output: bytes.Clone(preOut)}},
				}
			}
		} else if resolvedTree != nil && !wouldRefuseEmpty && rOpts.Hooks.SkipPreApplypatch {
			extraHooks = map[int][]merge.HookReport{
				curPos: {{Role: merge.HookPreApplypatch, Skipped: true}},
			}
		}

		if rOpts.Mode == merge.ModePersisting && rOpts.Hooks.PostApplypatch != nil && !rOpts.Hooks.SkipPostApplypatch {
			if ext, ok := rOpts.Hooks.PostApplypatch.(merge.ExternalProgramHook); ok {
				if pErr := merge.CheckExternalProgramPermission(ctx, rOpts.ProgramPermission, ext, merge.HookPostApplypatch); pErr != nil {
					return AMResult{}, wrapAMOpErr("Continue", "permission", ord, pErr)
				}
			}
		}

		runner := &coreAMRunner{format: target.format, mails: resumed.mails, opts: rOpts}
		var persister object.Persister
		var refStore reference.Store
		if rOpts.Mode == merge.ModePersisting {
			var pErr error
			persister, refStore, pErr = target.requirePersistStores("Continue", rOpts.BranchBinding != nil || rOpts.OrigHeadBinding != nil)
			if pErr != nil {
				return AMResult{}, pErr
			}
		}
		seqRes, err := merge.ContinueSequence(ctx, target.objs, persister, refStore, resumed.seq, merge.ContinueSequenceRequest{
			Mode:                      rOpts.Mode,
			ResolvedTree:              resolvedTree,
			Message:                   opts.Message,
			AllowEmpty:                opts.AllowEmpty,
			IgnoreDate:                rOpts.IgnoreDate,
			CommitterDateIsAuthorDate: rOpts.CommitterDateIsAuthorDate,
			AMRunner:                  runner,
			Author:                    opts.AuthorOverride,
			Committer:                 rOpts.Committer,
			IdentityResolver:          rOpts.IdentityResolver,
			Clock:                     rOpts.Clock,
			Signer:                    rOpts.Signer,
			SignatureFormats:          slices.Clone(rOpts.SignatureFormats),
			ProgramPermission:         rOpts.ProgramPermission,
			ActionOverride:            rOpts.ReflogAction,
			HistoryMessage:            rOpts.ExplicitHistoryMessage,
			HistoryMode:               rOpts.HistoryMode,
		})
		if err != nil {
			return AMResult{}, wrapAMOpErr("Continue", "sequence", ord, err)
		}
		return finishCoreSequenceAMResult(ctx, "Continue", target, seqRes, resumed.mails, rOpts, runner.lastReport, extraHooks)
	}

	wtSignoff := readWorktreeAMSignoff(ctx, target.wt, target.format)
	var rerereToggle opt.Toggle
	if opts.RerereAutoUpdate != RerereAutoUpdateDefault {
		rerereToggle = opt.ToggleOf(opts.RerereAutoUpdate == RerereAutoUpdateEnabled)
	}
	wtCtx := ctx
	if opts.HistoryMode == reflog.HistoryAlways {
		wtCtx = reflog.WithRecordHistory(wtCtx)
	}
	wtRes, err := target.wt.Continue(wtCtx, worktree.ContinueOptions{
		Operation:                 worktree.OpAM,
		Message:                   opts.Message,
		AllowEmpty:                opts.AllowEmpty,
		EmptyPolicy:               opts.EmptyPolicy,
		IgnoreDate:                opts.IgnoreDate,
		CommitterDateIsAuthorDate: opts.CommitterDateIsAuthorDate,
		NoVerify:                  opts.NoVerify,
		Author:                    opts.AuthorOverride,
		Committer:                 opts.Committer,
		IdentityResolver:          opts.IdentityResolver,
		Clock:                     opts.Clock,
		Signer:                    opts.Signer,
		SignatureFormats:          slices.Clone(opts.SignatureFormats),
		AMHooks:                   opts.Hooks,
		MailDecoder:               makeWorktreeMailDecoder(opts.Converter, opts.ScissorsMatcher, opts.AuthorOverride, wtSignoff, opts.Committer, opts.IdentityResolver, opts.Clock),
		GlobCompiler:              opts.GlobCompiler,
		ProgramPermission:         opts.ProgramPermission,
		ReflogAction:              opts.ReflogAction,
		ExplicitHistoryMessage:    opts.ExplicitHistoryMessage,
		Merge:                     opts.Merge,
		Filter:                    opts.Filter,
		Ignore:                    opts.Ignore,
		ReadOnly:                  opts.ReadOnly,
		PathValidator:             opts.PathValidator,
		ConflictRecorder:          opts.ConflictRecorder,
		AutoUpdateRerere:          rerereToggle,
		LockWaitBound:             opts.LockWaitBound,
	})
	if err != nil {
		ord := currentWorktreeAMOrdinal(ctx, target.wt, target.format, wtRes)
		err = normalizeWorktreeAuthorError(ord, err)
		return AMResult{}, wrapAMOpErr("Continue", "worktree", ord, err)
	}
	return mapSequenceOpResultToAMResult(ctx, target.wt, target.format, opts.Converter, opts.ScissorsMatcher, opts.Events, wtRes), nil
}

// Skip skips the currently pending mail and advances the `am` sequence.
func Skip(ctx context.Context, target Target, opts AMSkipOptions) (AMResult, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in Skip is misuse")
	}
	if err := target.validateTarget("Skip"); err != nil {
		return AMResult{}, err
	}
	if !opts.EmptyPolicy.Valid() {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Skip", Option: "EmptyPolicy", Reason: "invalid AMEmptyPolicy"}
	}
	if !opts.HistoryMode.Valid() {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Skip", Option: "HistoryMode", Reason: "invalid reflog.HistoryMode"}
	}
	if !opts.RerereAutoUpdate.Valid() {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Skip", Option: "RerereAutoUpdate", Reason: "invalid RerereAutoUpdateMode"}
	}
	if err := merge.ValidateAMHooks(opts.Hooks); err != nil {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Skip", Option: "Hooks", Reason: err.Error(), Cause: err}
	}
	if fn, ok := opts.ProgramPermission.(merge.ProgramPermissionCheckerFunc); ok && fn == nil {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Skip", Option: "ProgramPermission", Reason: "nil ProgramPermissionCheckerFunc"}
	}
	if fn, ok := opts.IdentityResolver.(merge.IdentityResolverFunc); ok && fn == nil {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Skip", Option: "IdentityResolver", Reason: "nil IdentityResolverFunc"}
	}
	if fn, ok := opts.Converter.(EncodingConverterFunc); ok && fn == nil {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Skip", Option: "Converter", Reason: "nil EncodingConverterFunc"}
	}
	if fn, ok := opts.ScissorsMatcher.(pattern.Func); ok && fn == nil {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Skip", Option: "ScissorsMatcher", Reason: "nil pattern.Func"}
	}
	if fn, ok := opts.Signer.(signature.SignerFunc); ok && fn == nil {
		return AMResult{}, &InvalidMailOptionsError{Operation: "Skip", Option: "Signer", Reason: "nil SignerFunc"}
	}
	if target.resume == nil && (target.mode != amTargetWorktree || target.wt == nil) {
		return AMResult{}, &InvalidMailOptionsError{
			Operation: "Skip",
			Option:    "Target",
			Reason:    "WithResume is required on a worktree-less Target",
		}
	}
	if err := ctx.Err(); err != nil {
		return AMResult{}, wrapAMOpErr("Skip", "validate", 0, err)
	}

	if target.resume != nil {
		resumed := target.resume
		rOpts := resumed.opts
		if opts.EmptyPolicy != worktree.AMEmptyStop {
			rOpts.EmptyPolicy = opts.EmptyPolicy
		}
		if opts.IgnoreDate {
			rOpts.IgnoreDate = true
		}
		if opts.CommitterDateIsAuthorDate {
			rOpts.CommitterDateIsAuthorDate = true
		}
		if opts.NoVerify {
			rOpts.NoVerify = true
		}
		if opts.AuthorOverride != nil {
			rOpts.AuthorOverride = opts.AuthorOverride
		}
		if opts.Committer != nil {
			rOpts.Committer = opts.Committer
		}
		if opts.IdentityResolver != nil {
			rOpts.IdentityResolver = opts.IdentityResolver
		}
		if opts.Clock != nil {
			rOpts.Clock = opts.Clock
		}
		if opts.Signer != nil {
			rOpts.Signer = opts.Signer
		}
		if len(opts.SignatureFormats) > 0 {
			rOpts.SignatureFormats = slices.Clone(opts.SignatureFormats)
		}
		rOpts.Hooks = mergeAMHooks(rOpts.Hooks, opts.Hooks)
		if opts.ProgramPermission != nil {
			rOpts.ProgramPermission = opts.ProgramPermission
		}
		if opts.Converter != nil {
			rOpts.Converter = opts.Converter
		}
		if opts.ScissorsMatcher != nil {
			rOpts.ScissorsMatcher = opts.ScissorsMatcher
		}
		if opts.GlobCompiler != nil {
			rOpts.PatchApply.GlobCompiler = opts.GlobCompiler
		}
		if opts.Events != nil {
			rOpts.Events = opts.Events
		}
		if opts.ReflogAction != "" {
			rOpts.ReflogAction = opts.ReflogAction
		}
		if opts.ExplicitHistoryMessage != "" {
			rOpts.ExplicitHistoryMessage = opts.ExplicitHistoryMessage
		}
		if opts.HistoryMode != reflog.HistoryDisabled {
			rOpts.HistoryMode = opts.HistoryMode
		}
		if m, ok := opts.Merge.Get(); ok {
			rOpts.Merge = m
		}
		if opts.RerereAutoUpdate != RerereAutoUpdateDefault {
			rOpts.RerereAutoUpdate = opts.RerereAutoUpdate
		}

		curOrd := resumed.seq.Cursor() + 1
		if p := resumed.PendingMail(); p != nil && p.Ordinal > 0 {
			curOrd = p.Ordinal
		}
		if rOpts.Mode == merge.ModePersisting && rOpts.Hooks.PostApplypatch != nil && !rOpts.Hooks.SkipPostApplypatch {
			if ext, ok := rOpts.Hooks.PostApplypatch.(merge.ExternalProgramHook); ok {
				if pErr := merge.CheckExternalProgramPermission(ctx, rOpts.ProgramPermission, ext, merge.HookPostApplypatch); pErr != nil {
					return AMResult{}, wrapAMOpErr("Skip", "permission", curOrd, pErr)
				}
			}
		}

		runner := &coreAMRunner{format: target.format, mails: resumed.mails, opts: rOpts}
		var persister object.Persister
		var refStore reference.Store
		if rOpts.Mode == merge.ModePersisting {
			var pErr error
			persister, refStore, pErr = target.requirePersistStores("Skip", rOpts.BranchBinding != nil || rOpts.OrigHeadBinding != nil)
			if pErr != nil {
				return AMResult{}, pErr
			}
		}
		seqRes, err := merge.SkipSequence(ctx, target.objs, persister, refStore, resumed.seq, merge.SkipSequenceRequest{
			Mode:                      rOpts.Mode,
			IgnoreDate:                rOpts.IgnoreDate,
			CommitterDateIsAuthorDate: rOpts.CommitterDateIsAuthorDate,
			AMRunner:                  runner,
			Author:                    opts.AuthorOverride,
			Committer:                 rOpts.Committer,
			IdentityResolver:          rOpts.IdentityResolver,
			Clock:                     rOpts.Clock,
			Signer:                    rOpts.Signer,
			SignatureFormats:          slices.Clone(rOpts.SignatureFormats),
			ProgramPermission:         rOpts.ProgramPermission,
			ActionOverride:            rOpts.ReflogAction,
			HistoryMessage:            rOpts.ExplicitHistoryMessage,
			HistoryMode:               rOpts.HistoryMode,
		})
		if err != nil {
			return AMResult{}, wrapAMOpErr("Skip", "sequence", 0, err)
		}
		return finishCoreSequenceAMResult(ctx, "Skip", target, seqRes, resumed.mails, rOpts, runner.lastReport, nil)
	}

	wtSignoff := readWorktreeAMSignoff(ctx, target.wt, target.format)
	var rerereToggle opt.Toggle
	if opts.RerereAutoUpdate != RerereAutoUpdateDefault {
		rerereToggle = opt.ToggleOf(opts.RerereAutoUpdate == RerereAutoUpdateEnabled)
	}
	wtCtx := ctx
	if opts.HistoryMode == reflog.HistoryAlways {
		wtCtx = reflog.WithRecordHistory(wtCtx)
	}
	wtRes, err := target.wt.Skip(wtCtx, worktree.SkipOptions{
		Operation:                 worktree.OpAM,
		EmptyPolicy:               opts.EmptyPolicy,
		IgnoreDate:                opts.IgnoreDate,
		CommitterDateIsAuthorDate: opts.CommitterDateIsAuthorDate,
		NoVerify:                  opts.NoVerify,
		Author:                    opts.AuthorOverride,
		Committer:                 opts.Committer,
		IdentityResolver:          opts.IdentityResolver,
		Clock:                     opts.Clock,
		Signer:                    opts.Signer,
		SignatureFormats:          slices.Clone(opts.SignatureFormats),
		AMHooks:                   opts.Hooks,
		MailDecoder:               makeWorktreeMailDecoder(opts.Converter, opts.ScissorsMatcher, opts.AuthorOverride, wtSignoff, opts.Committer, opts.IdentityResolver, opts.Clock),
		GlobCompiler:              opts.GlobCompiler,
		ProgramPermission:         opts.ProgramPermission,
		ReflogAction:              opts.ReflogAction,
		ExplicitHistoryMessage:    opts.ExplicitHistoryMessage,
		Merge:                     opts.Merge,
		Filter:                    opts.Filter,
		Ignore:                    opts.Ignore,
		ReadOnly:                  opts.ReadOnly,
		PathValidator:             opts.PathValidator,
		ConflictRecorder:          opts.ConflictRecorder,
		AutoUpdateRerere:          rerereToggle,
		LockWaitBound:             opts.LockWaitBound,
	})
	if err != nil {
		ord := currentWorktreeAMOrdinal(ctx, target.wt, target.format, wtRes)
		err = normalizeWorktreeAuthorError(ord, err)
		return AMResult{}, wrapAMOpErr("Skip", "worktree", ord, err)
	}
	return mapSequenceOpResultToAMResult(ctx, target.wt, target.format, opts.Converter, opts.ScissorsMatcher, opts.Events, wtRes), nil
}

func resolveContinueAMHookAuthor(pending object.Identity, override *merge.Actor, opts AMOptions) object.Identity {
	auth := pending
	if override != nil {
		auth.Email = override.Email
		auth.Name = override.Name
		if strings.TrimSpace(auth.Name) == "" && strings.TrimSpace(auth.Email) != "" {
			auth.Name = auth.Email
		}
		if override.When != nil {
			auth.When = *override.When
		} else if opts.Clock != nil {
			now := opts.Clock.Now()
			_, zSec := now.Zone()
			auth.When = object.RecordedTime{Seconds: now.Unix(), OffsetMinutes: int16(zSec / 60)}
		} else if auth.When == (object.RecordedTime{}) && opts.Committer != nil && opts.Committer.When != nil {
			auth.When = *opts.Committer.When
		}
	}
	if opts.IgnoreDate && opts.Clock != nil {
		now := opts.Clock.Now()
		_, zSec := now.Zone()
		auth.When = object.RecordedTime{Seconds: now.Unix(), OffsetMinutes: int16(zSec / 60)}
	}
	return auth
}

// Abort abandons a stopped `am` session.
func Abort(ctx context.Context, target Target, opts AMAbortOptions) error {
	if ctx == nil {
		panic("patchmail: nil context.Context in Abort is misuse")
	}
	if err := target.validateTarget("Abort"); err != nil {
		return err
	}
	if target.resume == nil && (target.mode != amTargetWorktree || target.wt == nil) {
		return &InvalidMailOptionsError{
			Operation: "Abort",
			Option:    "Target",
			Reason:    "WithResume is required on a worktree-less Target",
		}
	}
	if target.resume != nil && target.resume.opts.Mode == merge.ModePersisting &&
		(target.refs != nil || target.resume.opts.BranchBinding != nil || target.resume.opts.OrigHeadBinding != nil) {
		if target.refs == nil {
			return &object.CapabilityUnavailableError{
				Capability: "reference.Store",
				Subject:    "patchmail.Abort",
			}
		}
		if _, ok := reference.UnwrapAs[reference.Store](target.refs); !ok {
			return &object.CapabilityUnavailableError{
				Capability: "reference.Store",
				Subject:    "patchmail.Abort",
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return wrapAMOpErr("Abort", "validate", 0, err)
	}
	if target.resume != nil {
		if err := merge.AbandonSequence(ctx, target.resume.seq); err != nil {
			return wrapAMOpErr("Abort", "sequence", 0, err)
		}
		emitPatchMailEvent(opts.Events, EventAborted, 0, object.ID{}, "aborted am sequence")
		return nil
	}
	if err := target.wt.Abort(ctx, worktree.AbortOptions{
		Operation:        worktree.OpAM,
		NativeStyle:      opts.NativeStyle,
		Filter:           opts.Filter,
		Ignore:           opts.Ignore,
		ReadOnly:         opts.ReadOnly,
		PathValidator:    opts.PathValidator,
		ConflictRecorder: opts.ConflictRecorder,
		LockWaitBound:    opts.LockWaitBound,
	}); err != nil {
		return wrapAMOpErr("Abort", "worktree", 0, err)
	}
	emitPatchMailEvent(opts.Events, EventAborted, 0, object.ID{}, "aborted worktree am")
	return nil
}

// Quit withdraws `.git/rebase-apply/` without resetting `HEAD`, the index, or
// working files.
func Quit(ctx context.Context, target Target, opts AMQuitOptions) error {
	if ctx == nil {
		panic("patchmail: nil context.Context in Quit is misuse")
	}
	if err := target.validateTarget("Quit"); err != nil {
		return err
	}
	if target.mode != amTargetWorktree || target.wt == nil {
		return &object.CapabilityUnavailableError{
			Capability: "worktree.Worktree",
			Subject:    "patchmail.Quit",
		}
	}
	if err := ctx.Err(); err != nil {
		return wrapAMOpErr("Quit", "validate", 0, err)
	}
	if err := target.wt.Quit(ctx, worktree.QuitOptions{
		Operation:        worktree.OpAM,
		Committer:        opts.Committer,
		ConflictRecorder: opts.ConflictRecorder,
		LockWaitBound:    opts.LockWaitBound,
	}); err != nil {
		return wrapAMOpErr("Quit", "worktree", 0, err)
	}
	emitPatchMailEvent(opts.Events, EventQuit, 0, object.ID{}, "quit worktree am")
	return nil
}

func readWorktreeAMSignoff(ctx context.Context, wt *worktree.Worktree, format object.Format) bool {
	if wt == nil {
		return false
	}
	stTree, closer, err := wt.OpenWritableStateTree(ctx)
	if err != nil {
		return false
	}
	defer func() { _ = closer.Close() }()
	natSt, err := statefiles.ReadNative(ctx, stTree, wt.References(), statefiles.ReadOptions{Format: format})
	if err != nil || natSt.AM == nil {
		return false
	}
	return natSt.AM.Sign
}

func currentWorktreeAMOrdinal(ctx context.Context, wt *worktree.Worktree, format object.Format, wtRes worktree.SequenceOpResult) int {
	if wtRes.StoppedPatch > 0 {
		return wtRes.StoppedPatch
	}
	if wt != nil {
		if stTree, closer, err := wt.OpenWritableStateTree(ctx); err == nil {
			natSt, rErr := statefiles.ReadNative(ctx, stTree, wt.References(), statefiles.ReadOptions{Format: format})
			_ = closer.Close()
			if rErr == nil && natSt.AM != nil && natSt.AM.Next > 0 {
				return natSt.AM.Next
			}
		}
	}
	if len(wtRes.AMStepOutcomes) > 0 {
		return wtRes.AMStepOutcomes[len(wtRes.AMStepOutcomes)-1].Ordinal + 1
	}
	return 0
}

func mapSequenceOpResultToAMResult(
	ctx context.Context,
	wt *worktree.Worktree,
	format object.Format,
	converter EncodingConverter,
	scissorsMatcher pattern.Matcher,
	events EventSink,
	wtRes worktree.SequenceOpResult,
) AMResult {
	for _, oc := range wtRes.AMStepOutcomes {
		if oc.CommitID.IsSet() {
			emitPatchMailEvent(events, EventStepApplied, oc.Ordinal, oc.CommitID, oc.HistoryMessage)
		} else {
			emitPatchMailEvent(events, EventStepSkipped, oc.Ordinal, object.ID{}, "skipped or dropped mail")
		}
	}
	var pend *PatchMail
	stoppedOrd := wtRes.StoppedPatch
	if wtRes.Stopped && wt != nil {
		if stTree, closer, err := wt.OpenWritableStateTree(ctx); err == nil {
			natSt, rErr := statefiles.ReadNative(ctx, stTree, wt.References(), statefiles.ReadOptions{Format: format})
			_ = closer.Close()
			if rErr == nil && natSt.AM != nil {
				if stoppedOrd <= 0 {
					stoppedOrd = natSt.AM.Next
				}
				if raw, ok := natSt.AM.Mails[stoppedOrd]; ok {
					if pm, pErr := ParseMailInfo(ctx, stoppedOrd, raw, mailInfoOptionsFromAMState(natSt.AM, converter, scissorsMatcher)); pErr == nil {
						pend = &pm
					}
				}
			}
		}
		emitPatchMailEvent(events, EventStopped, stoppedOrd, wtRes.TipCommitID, string(wtRes.StopReason))
	}
	return AMResult{
		Stopped:          wtRes.Stopped,
		StopReason:       wtRes.StopReason,
		StoppedOrdinal:   stoppedOrd,
		PendingMail:      pend,
		PendingMessage:   wtRes.MergeMessage,
		Conflicts:        wtRes.Conflicts,
		TipCommitID:      wtRes.TipCommitID,
		CompletedCommits: wtRes.CompletedSteps,
		PersistedIDs:     wtRes.PersistedIDs,
		PostHookReports:  wtRes.PostHookReports,
		StepOutcomes:     wtRes.AMStepOutcomes,
	}
}
