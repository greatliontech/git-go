package merge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
)

// ExecutionMode selects whether [RunSequence], [ContinueSequence], and
// [SkipSequence] execute purely in memory or persist generated objects to an
// [object.Persister].
type ExecutionMode uint8

const (
	// ModeComputational keeps all generated blobs, trees, and commits in memory
	// without invoking object persistence, reference batches, or post-publication
	// hooks (the plain zero value).
	ModeComputational ExecutionMode = 0
	// ModePersisting persists generated objects to the supplied object.Persister
	// and applies any explicitly bound final reference batch at completion.
	ModePersisting ExecutionMode = 1
)

// Valid reports whether m is [ModeComputational] or [ModePersisting].
func (m ExecutionMode) Valid() bool {
	return m <= ModePersisting
}

// String returns the canonical name of m.
func (m ExecutionMode) String() string {
	switch m {
	case ModeComputational:
		return "computational"
	case ModePersisting:
		return "persisting"
	default:
		return fmt.Sprintf("ExecutionMode(%d)", uint8(m))
	}
}

// SequenceStopReason identifies why a sequence paused and returned a
// [SequenceResume] value.
type SequenceStopReason string

const (
	// StopNone indicates that the sequence completed without pausing.
	StopNone SequenceStopReason = ""
	// StopConflict indicates that a commit, merge, or patch step stopped on merge conflicts.
	StopConflict SequenceStopReason = "conflict"
	// StopEdit indicates that an edit instruction paused after applying its commit.
	StopEdit SequenceStopReason = "edit"
	// StopBreak indicates that a break instruction paused the sequence.
	StopBreak SequenceStopReason = "break"
	// StopEmpty indicates that an instruction stopped because its application produced an empty change.
	StopEmpty SequenceStopReason = "empty_application"
	// StopExecFailed indicates that an exec command failed and paused the sequence.
	StopExecFailed SequenceStopReason = "exec_failed"
	// StopAM indicates that a mailbox patch step stopped on an unapplicable patch or hook refusal.
	StopAM SequenceStopReason = "am_stopped"
)

// ReplacementKind classifies how an original commit was represented in the
// completed sequence result.
type ReplacementKind string

const (
	// ReplacementRewritten indicates that the original commit was rewritten as a new commit.
	ReplacementRewritten ReplacementKind = "rewritten"
	// ReplacementReused indicates that the original commit was fast-forwarded without rewriting.
	ReplacementReused ReplacementKind = "reused"
	// ReplacementCombined indicates that the original commit was folded into a squash or fixup commit.
	ReplacementCombined ReplacementKind = "combined"
	// ReplacementDroppedExplicit indicates that the original commit was dropped by an explicit drop instruction or edited plan removal.
	ReplacementDroppedExplicit ReplacementKind = "explicit_drop"
	// ReplacementInitiallyEmpty indicates that an initially empty commit was dropped by policy.
	ReplacementInitiallyEmpty ReplacementKind = "initially_empty"
	// ReplacementNewlyEmpty indicates that a commit whose changes became empty on application was dropped by policy.
	ReplacementNewlyEmpty ReplacementKind = "newly_empty"
	// ReplacementSkipped indicates that a stopped step was skipped during continuation.
	ReplacementSkipped ReplacementKind = "skipped"
	// ReplacementAlreadyUpstream indicates that a patch-equivalent upstream commit caused the commit to be omitted during planning.
	ReplacementAlreadyUpstream ReplacementKind = "already_upstream"
)

// ReplacementRecord describes the fate and provenance of one original commit
// across planning and execution.
type ReplacementRecord struct {
	OriginalID    object.ID
	Kind          ReplacementKind
	ReplacementID object.ID
	SurvivingTip  object.ID
	MatchingID    object.ID
}

// SequenceStepOutcome records the completed outcome of one executed sequence
// instruction.
type SequenceStepOutcome struct {
	Position       int
	Kind           InstructionKind
	SourceID       object.ID
	Disposition    StepDisposition
	ResultCommitID object.ID
	ResultTreeID   object.ID
	Label          string
	Ref            reference.Name
	HistoryMessage string
	Settlements    []PathSettlement
	Notices        []Notice
	HookReports    []HookReport
}

// SequenceRefBinding binds an optional target reference (such as the rebased
// branch or `ORIG_HEAD`) for final atomic/batch publication at persisting
// sequence completion.
type SequenceRefBinding struct {
	Ref         reference.Name
	Expectation *reference.Expectation
}

// SequenceRefIntent records a resolved final reference update collected during
// sequence execution.
type SequenceRefIntent struct {
	Ref              reference.Name
	Old              reference.Expectation
	NewID            object.ID
	Executed         bool
	Message          string
	SymrefMessage    string
	HasSymrefMessage bool
}

// PreRebaseHook runs once before rebase execution persists any objects.
type PreRebaseHook interface {
	RunPreRebase(ctx context.Context, upstreamArg string, branchArg string, hasBranchArg bool) ([]byte, error)
}

// PreRebaseHookFunc adapts an ordinary function to [PreRebaseHook].
type PreRebaseHookFunc func(ctx context.Context, upstreamArg string, branchArg string, hasBranchArg bool) ([]byte, error)

// RunPreRebase invokes f or fails with [ErrInvalidSequence] when f is nil.
func (f PreRebaseHookFunc) RunPreRebase(ctx context.Context, upstreamArg string, branchArg string, hasBranchArg bool) ([]byte, error) {
	if ctx == nil {
		panic("merge: nil context.Context in PreRebaseHookFunc.RunPreRebase is misuse")
	}
	if f == nil {
		return nil, &InvalidSequenceError{Position: -1, Input: "PreRebase", Reason: "nil PreRebaseHookFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, upstreamArg, branchArg, hasBranchArg)
}

// ExecRequest supplies the command bytes, current tip, and read-only object
// view (including unpersisted generated sequence objects) to an [ExecRunner].
type ExecRequest struct {
	Position   int
	Command    []byte
	CurrentTip object.Commit
	Objects    object.Reader
}

// ExecResult carries the outcome of an [ExecRunner] invocation, optionally
// advancing CurrentTip to NewTip (with any newly created unpersisted dependency
// objects in Objects).
type ExecResult struct {
	NewTip  object.Commit
	Objects []object.Object
	Output  []byte
}

// ExecRunner executes rebase `exec` instructions.
type ExecRunner interface {
	RunExec(ctx context.Context, req ExecRequest) (ExecResult, error)
}

// ExecRunnerFunc adapts an ordinary function to [ExecRunner].
type ExecRunnerFunc func(ctx context.Context, req ExecRequest) (ExecResult, error)

// RunExec invokes f(ctx, req) or fails with [ErrInvalidSequence] when f is nil.
func (f ExecRunnerFunc) RunExec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in ExecRunnerFunc.RunExec is misuse")
	}
	if f == nil {
		return ExecResult{}, &InvalidSequenceError{Position: req.Position, Input: "ExecRunner", Reason: "nil ExecRunnerFunc"}
	}
	if err := ctx.Err(); err != nil {
		return ExecResult{}, err
	}
	return f(ctx, req)
}

// AMStepRequest supplies the current tip, mail step index, and read-only object
// view to an [AMStepRunner].
type AMStepRequest struct {
	Position      int
	MailStepIndex int
	CurrentTip    object.Commit
	Objects       object.Reader
}

// AMStepResult holds the completed or stopped result of a single `am` step.
type AMStepResult struct {
	Stopped          bool
	StopDiagnostic   string
	Disposition      StepDisposition
	Tree             object.Tree
	Commit           object.Commit
	Conflicts        []Conflict
	AssembledMessage []byte
	Author           object.Identity
	HistoryMessage   string
	HookReports      []HookReport
}

// AMStepRunner executes individual mail application steps for [SequenceAM]
// sequences.
type AMStepRunner interface {
	RunAMStep(ctx context.Context, req AMStepRequest) (AMStepResult, error)
}

// AMStepRunnerFunc adapts an ordinary function to [AMStepRunner].
type AMStepRunnerFunc func(ctx context.Context, req AMStepRequest) (AMStepResult, error)

// RunAMStep invokes f(ctx, req) or fails with [ErrInvalidSequence] when f is nil.
func (f AMStepRunnerFunc) RunAMStep(ctx context.Context, req AMStepRequest) (AMStepResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in AMStepRunnerFunc.RunAMStep is misuse")
	}
	if f == nil {
		return AMStepResult{}, &InvalidSequenceError{Position: req.Position, Input: "AMStepRunner", Reason: "nil AMStepRunnerFunc"}
	}
	if err := ctx.Err(); err != nil {
		return AMStepResult{}, err
	}
	return f(ctx, req)
}

type combinedChainState struct {
	baseParents   []object.Commit
	firstAuthor   object.Identity
	originalIDs   []object.ID
	entries       []SquashTemplateEntry
	activeMessage []byte
	lastCommit    object.Commit
	createdIdx    int
}

func (c *combinedChainState) clone() *combinedChainState {
	if c == nil {
		return nil
	}
	ents := make([]SquashTemplateEntry, len(c.entries))
	for i, e := range c.entries {
		ents[i] = e
		ents[i].Message = bytes.Clone(e.Message)
	}
	return &combinedChainState{
		baseParents:   slices.Clone(c.baseParents),
		firstAuthor:   c.firstAuthor,
		originalIDs:   slices.Clone(c.originalIDs),
		entries:       ents,
		activeMessage: bytes.Clone(c.activeMessage),
		lastCommit:    c.lastCommit,
		createdIdx:    c.createdIdx,
	}
}

// SequenceOptions holds resolved plain-value execution options retained across
// stops and continuations.
type SequenceOptions struct {
	Mainline             int
	AllowReuse           bool
	ForceRebase          bool
	KeepInitialEmpty     bool
	AllowEmpty           bool
	KeepRedundantCommits bool
	EmptyResult          EmptyPolicy
	RescheduleFailedExec bool
	MissingPolicy        MissingCommitsPolicy
	Strategy             Strategy
	Merge                CommitMergeOptions
	Prepare              ReplayCommitOptions
	HistoryMode          reflog.HistoryMode
	HistoryActor         *Actor
}

// DefaultSequenceOptions returns baseline [SequenceOptions] (`EmptyStop`,
// `OrtStrategy`, [DefaultCommitMergeOptions], and [DefaultReplayCommitOptions]).
// Callers running an unmodified rebase typically use
// [DefaultRebaseSequenceOptions] (`AllowReuse: true`, `KeepInitialEmpty: true`,
// `EmptyDrop`).
func DefaultSequenceOptions() SequenceOptions {
	return SequenceOptions{
		EmptyResult: EmptyStop,
		Strategy:    OrtStrategy(StrategyNameOrt),
		Merge:       DefaultCommitMergeOptions(),
		Prepare:     DefaultReplayCommitOptions(),
	}
}

// DefaultRebaseSequenceOptions returns standard [SequenceOptions] for an
// unmodified rebase plan (`AllowReuse: true`, `KeepInitialEmpty: true`,
// `EmptyDrop`, `OrtStrategy`, and [DefaultReplayCommitOptions]).
func DefaultRebaseSequenceOptions() SequenceOptions {
	return SequenceOptions{
		AllowReuse:       true,
		KeepInitialEmpty: true,
		EmptyResult:      EmptyDrop,
		Strategy:         OrtStrategy(StrategyNameOrt),
		Merge:            DefaultCommitMergeOptions(),
		Prepare:          DefaultReplayCommitOptions(),
	}
}

// DefaultModifiedRebaseSequenceOptions returns [DefaultRebaseSequenceOptions]
// for a caller-edited or caller-constructed rebase plan (`EmptyStop`).
func DefaultModifiedRebaseSequenceOptions() SequenceOptions {
	opts := DefaultRebaseSequenceOptions()
	opts.EmptyResult = EmptyStop
	return opts
}

// DefaultCherryPickSequenceOptions returns standard [SequenceOptions] for a
// cherry-pick sequence (`EmptyStop`, `AllowReuse: false`, `OrtStrategy`).
func DefaultCherryPickSequenceOptions() SequenceOptions {
	return DefaultSequenceOptions()
}

// DefaultRevertSequenceOptions returns standard [SequenceOptions] for a revert
// sequence (`EmptyStop`, `OrtStrategy`).
func DefaultRevertSequenceOptions() SequenceOptions {
	return DefaultSequenceOptions()
}

// SequenceResume is an immutable snapshot returned when a sequence stops on a
// conflict, `edit`, `break`, empty application, failed `exec`, or stopped `am`
// step, carrying no live object-store or reference-store writer handles.
type SequenceResume struct {
	format               object.Format
	kind                 SequenceKind
	instructions         []Instruction
	cursor               int
	currentTip           object.Commit
	preStepTip           object.Commit
	onto                 object.Commit
	syntheticOntoCommit  object.Commit
	syntheticOntoTree    object.Tree
	originalTipID        object.ID
	stopReason           SequenceStopReason
	pendingStep          *Instruction
	pendingMessage       []byte
	pendingAuthor        object.Identity
	pendingTree          object.Tree
	pendingConflicts     []Conflict
	pendingCreatedCommit bool
	labels               map[string]object.Commit
	combined             *combinedChainState
	completedSteps       []SequenceStepOutcome
	createdCommits       []object.Commit
	replacements         []ReplacementRecord
	updateRefs           map[reference.Name]SequenceRefIntent
	updateRefOrder       []reference.Name
	branchBinding        *SequenceRefBinding
	branchResolvedExp    reference.Expectation
	origHeadBinding      *SequenceRefBinding
	origHeadResolvedExp  reference.Expectation
	options              SequenceOptions
	generatedObjects     map[object.ID]object.Object
	borrowedIDs          []object.ID
	persistedObjects     []PersistedObject
	persistedThisCall    map[object.ID]bool
	lastHistoryMessage   string
}

// Format returns the resolved [object.Format] of r.
func (r *SequenceResume) Format() object.Format {
	if r == nil {
		return 0
	}
	return r.format
}

// Kind returns the [SequenceKind] of r.
func (r *SequenceResume) Kind() SequenceKind {
	if r == nil {
		return ""
	}
	return r.kind
}

// Instructions returns a deep copy of the sequence plan retained by r.
func (r *SequenceResume) Instructions() []Instruction {
	if r == nil || len(r.instructions) == 0 {
		return nil
	}
	out := make([]Instruction, len(r.instructions))
	for i, ins := range r.instructions {
		out[i] = CloneInstruction(ins)
	}
	return out
}

// Cursor returns the zero-based instruction cursor of r.
func (r *SequenceResume) Cursor() int {
	if r == nil {
		return 0
	}
	return r.cursor
}

// StopReason returns the [SequenceStopReason] at which r paused.
func (r *SequenceResume) StopReason() SequenceStopReason {
	if r == nil {
		return StopNone
	}
	return r.stopReason
}

// CurrentTip returns the current in-memory application commit tip at the stop
// (or nil if unborn).
func (r *SequenceResume) CurrentTip() object.Commit {
	if r == nil {
		return nil
	}
	return r.effectiveAppTip()
}

// PreStepTip returns the application commit tip immediately before the stopped
// step (or nil if unborn or at a non-application stop).
func (r *SequenceResume) PreStepTip() object.Commit {
	if r == nil || r.preStepTip == nil {
		return nil
	}
	if r.syntheticOntoCommit != nil && r.preStepTip.ID() == r.syntheticOntoCommit.ID() {
		return nil
	}
	return r.preStepTip
}

// Onto returns the resolved onto commit of r (or nil if none).
func (r *SequenceResume) Onto() object.Commit {
	if r == nil {
		return nil
	}
	return r.onto
}

// SyntheticOntoCommit returns the synthetic `squash-onto` root commit of r, if any.
func (r *SequenceResume) SyntheticOntoCommit() object.Commit {
	if r == nil {
		return nil
	}
	return r.syntheticOntoCommit
}

// SyntheticOntoTree returns the empty tree backing [SequenceResume.SyntheticOntoCommit], if any.
func (r *SequenceResume) SyntheticOntoTree() object.Tree {
	if r == nil {
		return nil
	}
	return r.syntheticOntoTree
}

// OriginalTipID returns the pre-sequence original tip ID (`orig-head`) recorded on r.
func (r *SequenceResume) OriginalTipID() object.ID {
	if r == nil {
		return object.ID{}
	}
	return r.originalTipID
}

// PendingInstruction returns a copy of the pending stopped instruction, if any.
func (r *SequenceResume) PendingInstruction() *Instruction {
	if r == nil || r.pendingStep == nil {
		return nil
	}
	cp := CloneInstruction(*r.pendingStep)
	return &cp
}

// PendingMessage returns a copy of the pending assembled commit message at the stop.
func (r *SequenceResume) PendingMessage() []byte {
	if r == nil {
		return nil
	}
	return bytes.Clone(r.pendingMessage)
}

// PendingAuthor returns the pending step author identity recorded at the stop.
func (r *SequenceResume) PendingAuthor() object.Identity {
	if r == nil {
		return object.Identity{}
	}
	return r.pendingAuthor
}

// PendingTree returns the tentative or partial tree recorded at the stop, if any.
func (r *SequenceResume) PendingTree() object.Tree {
	if r == nil {
		return nil
	}
	return r.pendingTree
}

// PendingConflicts returns a deep copy of the unresolved conflicts recorded at the stop.
func (r *SequenceResume) PendingConflicts() []Conflict {
	if r == nil {
		return nil
	}
	return cloneConflicts(r.pendingConflicts)
}

// Labels returns a copy of the in-memory label table (`label -> commit`).
func (r *SequenceResume) Labels() map[string]object.Commit {
	if r == nil {
		return nil
	}
	return maps.Clone(r.labels)
}

// CombinedEntries returns a deep copy of the active squash/fixup chain entries
// when stopped inside or immediately after a combined chain, or nil otherwise.
func (r *SequenceResume) CombinedEntries() []SquashTemplateEntry {
	if r == nil || r.combined == nil || len(r.combined.entries) == 0 {
		return nil
	}
	out := make([]SquashTemplateEntry, len(r.combined.entries))
	for i, e := range r.combined.entries {
		out[i] = e
		out[i].Message = bytes.Clone(e.Message)
	}
	return out
}

// CombinedOriginalIDs returns a copy of the original commit IDs accumulated in
// the active squash/fixup chain (`rewritten-pending`), or nil if none.
func (r *SequenceResume) CombinedOriginalIDs() []object.ID {
	if r == nil || r.combined == nil {
		return nil
	}
	return slices.Clone(r.combined.originalIDs)
}

// CompletedSteps returns a deep copy of completed per-instruction outcomes up to the stop.
func (r *SequenceResume) CompletedSteps() []SequenceStepOutcome {
	if r == nil || len(r.completedSteps) == 0 {
		return nil
	}
	return cloneStepOutcomes(r.completedSteps)
}

// CreatedCommits returns a copy of commits newly created up to the stop.
func (r *SequenceResume) CreatedCommits() []object.Commit {
	if r == nil {
		return nil
	}
	return slices.Clone(r.createdCommits)
}

// Replacements returns a copy of replacement provenance records accumulated up to the stop.
func (r *SequenceResume) Replacements() []ReplacementRecord {
	if r == nil {
		return nil
	}
	return slices.Clone(r.replacements)
}

// UpdateRefIntents returns a copy of the `update-ref` intents tracked by r in
// plan declaration order, preserving each target's captured expectation and any
// value recorded so far.
func (r *SequenceResume) UpdateRefIntents() []SequenceRefIntent {
	if r == nil || len(r.updateRefOrder) == 0 {
		return nil
	}
	out := make([]SequenceRefIntent, 0, len(r.updateRefOrder))
	for _, name := range r.updateRefOrder {
		intent, ok := r.updateRefs[name]
		if !ok {
			continue
		}
		out = append(out, intent)
	}
	return out
}

// BranchBinding returns a copy of the bound primary branch target and its
// captured expectation, or `(nil, reference.Expectation{})` when unbound.
func (r *SequenceResume) BranchBinding() (*SequenceRefBinding, reference.Expectation) {
	if r == nil || r.branchBinding == nil {
		return nil, reference.Expectation{}
	}
	cp := *r.branchBinding
	if cp.Expectation != nil {
		e := *cp.Expectation
		cp.Expectation = &e
	}
	return &cp, r.branchResolvedExp
}

// OrigHeadBinding returns a copy of the bound `ORIG_HEAD` target and its
// captured expectation, or `(nil, reference.Expectation{})` when unbound.
func (r *SequenceResume) OrigHeadBinding() (*SequenceRefBinding, reference.Expectation) {
	if r == nil || r.origHeadBinding == nil {
		return nil, reference.Expectation{}
	}
	cp := *r.origHeadBinding
	if cp.Expectation != nil {
		e := *cp.Expectation
		cp.Expectation = &e
	}
	return &cp, r.origHeadResolvedExp
}

// Options returns a defensive copy of the retained [SequenceOptions] on r.
func (r *SequenceResume) Options() SequenceOptions {
	if r == nil {
		return SequenceOptions{}
	}
	return cloneSequenceOptions(r.options)
}

// BorrowedDependencyIDs returns the sorted set of input commit/tree object IDs
// borrowed from the caller's object.Reader.
func (r *SequenceResume) BorrowedDependencyIDs() []object.ID {
	if r == nil {
		return nil
	}
	return slices.Clone(r.borrowedIDs)
}

// GeneratedObjects returns all unpersisted in-memory objects retained by r.
func (r *SequenceResume) GeneratedObjects() []object.Object {
	if r == nil || len(r.generatedObjects) == 0 {
		return nil
	}
	ids := make([]object.ID, 0, len(r.generatedObjects))
	for id := range r.generatedObjects {
		ids = append(ids, id)
	}
	ids = object.NormalizeIDSet(ids)
	out := make([]object.Object, 0, len(ids))
	for _, id := range ids {
		out = append(out, r.generatedObjects[id])
	}
	return out
}

// PersistedObjects returns a copy of objects persisted during prior persisting
// invocations leading up to r.
func (r *SequenceResume) PersistedObjects() []PersistedObject {
	if r == nil {
		return nil
	}
	return slices.Clone(r.persistedObjects)
}

func cloneActor(a *Actor) *Actor {
	if a == nil {
		return nil
	}
	cp := *a
	if a.When != nil {
		w := *a.When
		cp.When = &w
	}
	return &cp
}

func cloneRefBinding(b *SequenceRefBinding) *SequenceRefBinding {
	if b == nil {
		return nil
	}
	cp := *b
	if b.Expectation != nil {
		e := *b.Expectation
		cp.Expectation = &e
	}
	return &cp
}

func cloneConflicts(in []Conflict) []Conflict {
	if in == nil {
		return nil
	}
	out := make([]Conflict, len(in))
	for i, c := range in {
		out[i] = c.Clone()
	}
	return out
}

func cloneSettlements(in []PathSettlement) []PathSettlement {
	if in == nil {
		return nil
	}
	out := make([]PathSettlement, len(in))
	for i, s := range in {
		out[i] = PathSettlement{
			Resolver:    s.Resolver,
			Conflicts:   cloneConflicts(s.Conflicts),
			Assignments: slices.Clone(s.Assignments),
		}
	}
	return out
}

func cloneNotices(in []Notice) []Notice {
	if in == nil {
		return nil
	}
	out := make([]Notice, len(in))
	for i, n := range in {
		out[i] = Notice{
			Type:  n.Type,
			Paths: slices.Clone(n.Paths),
		}
	}
	return out
}

func cloneHookReports(in []HookReport) []HookReport {
	if in == nil {
		return nil
	}
	out := make([]HookReport, len(in))
	for i, hr := range in {
		hr.Output = bytes.Clone(hr.Output)
		out[i] = hr
	}
	return out
}

func cloneStepOutcomes(in []SequenceStepOutcome) []SequenceStepOutcome {
	if in == nil {
		return nil
	}
	out := make([]SequenceStepOutcome, len(in))
	for i, st := range in {
		st.Settlements = cloneSettlements(st.Settlements)
		st.Notices = cloneNotices(st.Notices)
		st.HookReports = cloneHookReports(st.HookReports)
		out[i] = st
	}
	return out
}

func cloneSequenceOptions(opts SequenceOptions) SequenceOptions {
	cp := opts
	cp.Merge.Bases = slices.Clone(opts.Merge.Bases)
	cp.Merge.BaseAbbrevByID = maps.Clone(opts.Merge.BaseAbbrevByID)
	cp.HistoryActor = cloneActor(opts.HistoryActor)
	cp.Prepare.Author = cloneActor(opts.Prepare.Author)
	cp.Prepare.Committer = cloneActor(opts.Prepare.Committer)
	cp.Prepare.ExtraHeaders = slices.Clone(opts.Prepare.ExtraHeaders)
	cp.Prepare.SignatureFormats = slices.Clone(opts.Prepare.SignatureFormats)
	if opts.Prepare.Message != nil {
		cp.Prepare.Message = bytes.Clone(opts.Prepare.Message)
	}
	return cp
}

func (r *SequenceResume) clone() *SequenceResume {
	if r == nil {
		return nil
	}
	insCopy := make([]Instruction, len(r.instructions))
	for i, ins := range r.instructions {
		insCopy[i] = CloneInstruction(ins)
	}
	var pendCopy *Instruction
	if r.pendingStep != nil {
		c := CloneInstruction(*r.pendingStep)
		pendCopy = &c
	}
	urefs := maps.Clone(r.updateRefs)
	bBind := cloneRefBinding(r.branchBinding)
	oBind := cloneRefBinding(r.origHeadBinding)
	optsCopy := cloneSequenceOptions(r.options)

	return &SequenceResume{
		format:               r.format,
		kind:                 r.kind,
		instructions:         insCopy,
		cursor:               r.cursor,
		currentTip:           r.currentTip,
		preStepTip:           r.preStepTip,
		onto:                 r.onto,
		syntheticOntoCommit:  r.syntheticOntoCommit,
		syntheticOntoTree:    r.syntheticOntoTree,
		originalTipID:        r.originalTipID,
		stopReason:           r.stopReason,
		pendingStep:          pendCopy,
		pendingMessage:       bytes.Clone(r.pendingMessage),
		pendingAuthor:        r.pendingAuthor,
		pendingTree:          r.pendingTree,
		pendingConflicts:     cloneConflicts(r.pendingConflicts),
		pendingCreatedCommit: r.pendingCreatedCommit,
		labels:               maps.Clone(r.labels),
		combined:             r.combined.clone(),
		completedSteps:       cloneStepOutcomes(r.completedSteps),
		createdCommits:       slices.Clone(r.createdCommits),
		replacements:         slices.Clone(r.replacements),
		updateRefs:           urefs,
		updateRefOrder:       slices.Clone(r.updateRefOrder),
		branchBinding:        bBind,
		branchResolvedExp:    r.branchResolvedExp,
		origHeadBinding:      oBind,
		origHeadResolvedExp:  r.origHeadResolvedExp,
		options:              optsCopy,
		generatedObjects:     maps.Clone(r.generatedObjects),
		borrowedIDs:          slices.Clone(r.borrowedIDs),
		persistedObjects:     slices.Clone(r.persistedObjects),
		lastHistoryMessage:   r.lastHistoryMessage,
	}
}

// RunSequenceRequest configures [RunSequence].
type RunSequenceRequest struct {
	Kind                SequenceKind
	Mode                ExecutionMode
	Instructions        []Instruction
	CurrentTip          object.Commit
	Onto                object.Commit
	SyntheticOntoCommit object.Commit
	SyntheticOntoTree   object.Tree
	OriginalTipID       object.ID
	OriginalIDs         []object.ID
	PlannedOmissions    []OmittedCommit
	UpdateRefExpects    map[reference.Name]reference.Expectation
	BranchBinding       *SequenceRefBinding
	OrigHeadBinding     *SequenceRefBinding
	Options             SequenceOptions
	PreRebase           PreRebaseHook
	SkipPreRebase       bool
	Root                bool
	UpstreamSpelling    string
	BranchSpelling      opt.Val[string]
	ExecRunner          ExecRunner
	AMRunner            AMStepRunner
	ScratchContext      StrategyScratchContext
}

// DefaultRunSequenceRequest returns baseline [RunSequenceRequest] for an
// unmodified computational rebase sequence.
func DefaultRunSequenceRequest() RunSequenceRequest {
	return RunSequenceRequest{
		Kind:    SequenceRebase,
		Mode:    ModeComputational,
		Options: DefaultRebaseSequenceOptions(),
	}
}

// ContinueSequenceRequest configures [ContinueSequence].
type ContinueSequenceRequest struct {
	Mode                      ExecutionMode
	ResolvedTree              object.Tree
	ReplacementCommit         object.Commit
	Message                   []byte
	AllowEmpty                bool
	IgnoreDate                bool
	CommitterDateIsAuthorDate bool
	ExecRunner                ExecRunner
	AMRunner                  AMStepRunner
	ScratchContext            StrategyScratchContext
	Author                    *Actor
	Committer                 *Actor
	IdentityResolver          IdentityResolver
	Clock                     object.Clock
	Signer                    signature.Signer
	SignatureFormats          []signature.Format
	Hooks                     opt.Val[CommitHooks]
	ProgramPermission         ProgramPermissionChecker
	ActionOverride            string
	HistoryMessage            string
	HistoryMode               reflog.HistoryMode
}

// DefaultContinueSequenceRequest returns baseline [ContinueSequenceRequest]
// (`Mode: ModeComputational`).
func DefaultContinueSequenceRequest() ContinueSequenceRequest {
	return ContinueSequenceRequest{
		Mode: ModeComputational,
	}
}

// SkipSequenceRequest configures [SkipSequence].
type SkipSequenceRequest struct {
	Mode                      ExecutionMode
	IgnoreDate                bool
	CommitterDateIsAuthorDate bool
	ExecRunner                ExecRunner
	AMRunner                  AMStepRunner
	ScratchContext            StrategyScratchContext
	Author                    *Actor
	Committer                 *Actor
	IdentityResolver          IdentityResolver
	Clock                     object.Clock
	Signer                    signature.Signer
	SignatureFormats          []signature.Format
	Hooks                     opt.Val[CommitHooks]
	ProgramPermission         ProgramPermissionChecker
	ActionOverride            string
	HistoryMessage            string
	HistoryMode               reflog.HistoryMode
}

// DefaultSkipSequenceRequest returns baseline [SkipSequenceRequest]
// (`Mode: ModeComputational`).
func DefaultSkipSequenceRequest() SkipSequenceRequest {
	return SkipSequenceRequest{
		Mode: ModeComputational,
	}
}

// SequenceResult holds the completed or stopped result of [RunSequence],
// [ContinueSequence], or [SkipSequence].
type SequenceResult struct {
	Stopped          bool
	StopReason       SequenceStopReason
	Position         int
	Resume           *SequenceResume
	CurrentTip       object.Commit
	PendingAuthor    object.Identity
	PendingTree      object.Tree
	Conflicts        []Conflict
	Settlements      []PathSettlement
	Notices          []Notice
	ExecFailure      *SequenceFuncFailedError
	WarnedMissing    []object.ID
	CompletedSteps   []SequenceStepOutcome
	Replacements     []ReplacementRecord
	RewrittenPairs   []RewritePair
	GeneratedObjects []object.Object
	PersistedObjects []PersistedObject
	RefIntents       []SequenceRefIntent
	BatchResult      *reflog.BatchResult
	FinalizedBatch   bool
	PostHookReports  []HookReport
}

// AbandonSequence releases any sequence-owned transient state on resume without
// modifying references or deleting persisted objects.
func AbandonSequence(ctx context.Context, resume *SequenceResume) error {
	if ctx == nil {
		panic("merge: nil context.Context in AbandonSequence is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_ = resume
	return nil
}

// RunSequence validates and executes a rebase, cherry-pick, revert, or `am`
// sequence in computational or persisting mode.
func RunSequence(
	ctx context.Context,
	objs object.Reader,
	persister object.Persister,
	refUpdater reference.Updater,
	req RunSequenceRequest,
) (SequenceResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in RunSequence is misuse")
	}
	pStatus := PersistenceNotSelected
	bStatus := BatchNotSelected
	if req.Mode == ModePersisting {
		pStatus = PersistenceNotReached
		if refUpdater != nil && (req.BranchBinding != nil || req.OrigHeadBinding != nil || hasUpdateRefInstruction(req.Instructions)) {
			bStatus = BatchNotReached
		}
	}

	// 1. Upfront structural, option, format, callback, plan, and reference
	// validation BEFORE cancellation or reads.
	if !req.Kind.Valid() {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, &InvalidSequenceError{
			Position: -1,
			Input:    string(req.Kind),
			Reason:   "invalid sequence kind",
		})
	}
	if !req.Mode.Valid() {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, &InvalidSequenceError{
			Position: -1,
			Input:    "Mode",
			Reason:   "execution mode must be computational or persisting",
		})
	}
	if objs == nil {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, &InvalidSequenceError{
			Position: -1,
			Input:    "Objects",
			Reason:   "object.Reader must not be nil",
		})
	}
	if req.Mode == ModePersisting && persister == nil {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, &InvalidSequenceError{
			Position: -1,
			Input:    "Persister",
			Reason:   "persisting mode requires a non-nil object.Persister",
		})
	}
	if !req.Options.HistoryMode.Valid() {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, &InvalidSequenceError{
			Position: -1,
			Input:    "HistoryMode",
			Reason:   "invalid HistoryMode",
		})
	}
	if fn, ok := req.PreRebase.(PreRebaseHookFunc); ok && fn == nil {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, &InvalidSequenceError{
			Position: -1,
			Input:    "PreRebase",
			Reason:   "nil PreRebaseHookFunc",
		})
	}
	if fn, ok := req.ExecRunner.(ExecRunnerFunc); ok && fn == nil {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, &InvalidSequenceError{
			Position: -1,
			Input:    "ExecRunner",
			Reason:   "nil ExecRunnerFunc",
		})
	}
	if fn, ok := req.AMRunner.(AMStepRunnerFunc); ok && fn == nil {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, &InvalidSequenceError{
			Position: -1,
			Input:    "AMRunner",
			Reason:   "nil AMStepRunnerFunc",
		})
	}

	var format object.Format
	if err := validateSequenceStoreFormats(objs, req.Mode, persister, refUpdater, &format); err != nil {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, err)
	}
	for _, cArg := range []struct {
		name string
		c    object.Commit
	}{
		{"CurrentTip", req.CurrentTip},
		{"Onto", req.Onto},
		{"SyntheticOntoCommit", req.SyntheticOntoCommit},
	} {
		if cArg.c != nil {
			if err := admitCommitArg(objs, cArg.c, &format, cArg.name); err != nil {
				return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, err)
			}
		}
	}
	for i, ins := range req.Instructions {
		if ins.Commit != nil {
			if err := admitCommitArg(objs, ins.Commit, &format, "Instruction.Commit"); err != nil {
				return SequenceResult{}, wrapSeqErr(i, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, err)
			}
		}
		for _, mt := range ins.MergeTargets {
			if mt.Commit != nil {
				if err := admitCommitArg(objs, mt.Commit, &format, "Target.Commit"); err != nil {
					return SequenceResult{}, wrapSeqErr(i, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, err)
				}
			}
		}
	}
	if !format.Valid() {
		format = object.SHA1
	}

	onto := req.Onto
	if onto == nil && req.Kind == SequenceRebase {
		onto = req.CurrentTip
	}
	warnedMissing, vErr := ValidateSequencePlan(ctx, req.Instructions, ValidatePlanOptions{
		Kind:          req.Kind,
		Onto:          onto,
		Mainline:      req.Options.Mainline,
		OriginalIDs:   req.OriginalIDs,
		MissingPolicy: req.Options.MissingPolicy,
		AllowExec:     req.ExecRunner != nil,
		AllowAM:       req.AMRunner != nil,
	})
	if vErr != nil {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, vErr)
	}
	if err := ctx.Err(); err != nil {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, err)
	}

	// Validate and capture reference bindings BEFORE executing any step.
	state, rErr := initSequenceResumeState(ctx, format, objs, refUpdater, req, onto)
	if rErr != nil {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, rErr)
	}

	// Pre-check external post-publication hook permissions in ModePersisting before
	// any persistence.
	if req.Mode == ModePersisting {
		if err := precheckSequencePostHookPermissions(ctx, req.Kind, state.options.Prepare); err != nil {
			return SequenceResult{}, wrapSeqErr(-1, SeqPhasePermission, nil, nil, pStatus, nil, bStatus, nil, err)
		}
	}

	// Run pre-rebase hook once at start BEFORE persisting any objects.
	if req.Kind == SequenceRebase && req.PreRebase != nil && !req.SkipPreRebase {
		if pErr := checkExternalHookPermission(ctx, state.options.Prepare.ProgramPermission, req.PreRebase, HookPreRebase); pErr != nil {
			return SequenceResult{}, wrapSeqErr(-1, SeqPhasePermission, nil, nil, pStatus, nil, bStatus, nil, pErr)
		}
		upArg := req.UpstreamSpelling
		if req.Root && upArg == "" {
			upArg = "--root"
		}
		branchArg, hasBranchArg := req.BranchSpelling.Get()
		out, hErr := req.PreRebase.RunPreRebase(ctx, upArg, branchArg, hasBranchArg)
		if hErr != nil {
			if !errors.Is(hErr, context.Canceled) && !errors.Is(hErr, context.DeadlineExceeded) && !errors.Is(hErr, ErrProgramRefused) {
				hErr = &HookRefusedError{Role: HookPreRebase, Output: out, Cause: hErr}
			}
			return SequenceResult{}, wrapSeqErr(-1, SeqPhasePreRebase, nil, nil, pStatus, nil, bStatus, nil, hErr)
		}
	}

	// Persist synthetic squash-onto objects before instructions only in
	// ModePersisting.
	if req.Mode == ModePersisting && state.syntheticOntoCommit != nil {
		if pErr := state.persistObject(ctx, objs, persister, state.syntheticOntoCommit); pErr != nil {
			return SequenceResult{}, wrapSeqErr(-1, SeqPhasePersist, nil, state.GeneratedObjects(), PersistenceFailed, state.persistedObjects, bStatus, nil, pErr)
		}
	}

	res, err := driveSequenceLoop(ctx, objs, persister, refUpdater, state, req.Mode, req.ExecRunner, req.AMRunner, req.ScratchContext)
	if err != nil {
		return SequenceResult{}, err
	}
	res.WarnedMissing = warnedMissing
	return res, nil
}

// ContinueSequence resumes a stopped sequence from an immutable
// [SequenceResume] snapshot without mutating resume.
func ContinueSequence(
	ctx context.Context,
	objs object.Reader,
	persister object.Persister,
	refUpdater reference.Updater,
	resume *SequenceResume,
	req ContinueSequenceRequest,
) (SequenceResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in ContinueSequence is misuse")
	}
	pStatus := PersistenceNotSelected
	bStatus := BatchNotSelected
	if req.Mode == ModePersisting {
		pStatus = PersistenceNotReached
	}
	if resume == nil || resume.stopReason == StopNone {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, &InvalidSequenceError{
			Position: -1,
			Input:    "Resume",
			Reason:   "non-nil stopped SequenceResume is required",
		})
	}
	if !req.Mode.Valid() {
		return SequenceResult{}, wrapSeqErr(resume.cursor, SeqPhaseValidate, resume.completedSteps, resume.GeneratedObjects(), pStatus, resume.persistedObjects, bStatus, nil, &InvalidSequenceError{
			Position: resume.cursor,
			Input:    "Mode",
			Reason:   "execution mode must be computational or persisting",
		})
	}
	if !req.HistoryMode.Valid() {
		return SequenceResult{}, wrapSeqErr(resume.cursor, SeqPhaseValidate, resume.completedSteps, resume.GeneratedObjects(), pStatus, resume.persistedObjects, bStatus, nil, &InvalidSequenceError{
			Position: resume.cursor,
			Input:    "HistoryMode",
			Reason:   "invalid reflog.HistoryMode",
		})
	}
	if objs == nil {
		return SequenceResult{}, wrapSeqErr(resume.cursor, SeqPhaseValidate, resume.completedSteps, resume.GeneratedObjects(), pStatus, resume.persistedObjects, bStatus, nil, &InvalidSequenceError{
			Position: resume.cursor,
			Input:    "Objects",
			Reason:   "object.Reader must not be nil",
		})
	}
	if req.Mode == ModePersisting && persister == nil {
		return SequenceResult{}, wrapSeqErr(resume.cursor, SeqPhaseValidate, resume.completedSteps, resume.GeneratedObjects(), pStatus, resume.persistedObjects, bStatus, nil, &InvalidSequenceError{
			Position: resume.cursor,
			Input:    "Persister",
			Reason:   "persisting mode requires a non-nil object.Persister",
		})
	}

	state := resume.clone()
	applyContinuationOverrides(
		state,
		req.Author,
		req.Committer,
		req.IdentityResolver,
		req.Clock,
		req.Signer,
		req.SignatureFormats,
		req.Hooks,
		req.ProgramPermission,
		req.IgnoreDate,
		req.CommitterDateIsAuthorDate,
		req.ActionOverride,
		req.HistoryMessage,
		req.HistoryMode,
	)
	if req.Mode == ModePersisting && refUpdater != nil && (state.branchBinding != nil || state.origHeadBinding != nil || len(state.updateRefs) > 0) {
		bStatus = BatchNotReached
	}
	if err := validateSequenceStoreFormats(objs, req.Mode, persister, refUpdater, &state.format); err != nil {
		return SequenceResult{}, wrapSeqErr(state.cursor, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
	}

	nextLoopPos := state.cursor
	if state.stopReason == StopConflict || state.stopReason == StopEmpty || state.stopReason == StopAM {
		nextLoopPos = state.cursor + 1
		if req.ReplacementCommit == nil && req.ResolvedTree == nil {
			return SequenceResult{}, wrapSeqErr(state.cursor, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, &InvalidSequenceError{
				Position: state.cursor,
				Input:    "ContinueSequenceRequest",
				Reason:   "continuing a stopped step requires either ResolvedTree or ReplacementCommit",
			})
		}
	}
	if err := validateContinuationRunners(state, nextLoopPos, req.ExecRunner, req.AMRunner); err != nil {
		pos := state.cursor
		var invErr *InvalidSequenceError
		if errors.As(err, &invErr) && invErr != nil && invErr.Position >= 0 {
			pos = invErr.Position
		}
		return SequenceResult{}, wrapSeqErr(pos, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
	}

	overlay := state.makeOverlayReader(objs)
	if req.ReplacementCommit != nil {
		if err := admitCommitArg(overlay, req.ReplacementCommit, &state.format, "ReplacementCommit"); err != nil {
			return SequenceResult{}, wrapSeqErr(state.cursor, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
		}
	}
	if req.ResolvedTree != nil {
		if req.ResolvedTree.ID().IsAbsent() {
			return SequenceResult{}, wrapSeqErr(state.cursor, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, &InvalidSequenceError{
				Position: state.cursor,
				Input:    "ResolvedTree",
				Reason:   "ResolvedTree must have a valid non-zero ID",
			})
		}
		if req.ResolvedTree.ID().Format() != state.format {
			return SequenceResult{}, wrapSeqErr(state.cursor, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil,
				&object.FormatMismatchError{Expected: state.format, Actual: req.ResolvedTree.ID().Format(), ID: req.ResolvedTree.ID()})
		}
	}
	if err := ctx.Err(); err != nil {
		return SequenceResult{}, wrapSeqErr(state.cursor, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
	}

	if req.Mode == ModePersisting {
		if err := precheckSequencePostHookPermissions(ctx, state.kind, state.options.Prepare); err != nil {
			return SequenceResult{}, wrapSeqErr(state.cursor, SeqPhasePermission, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
		}
	}

	switch state.stopReason {
	case StopBreak:
		// Break already advanced cursor before returning stop; simply resume!
		state.clearStopFields()

	case StopExecFailed:
		// When RescheduleFailedExec is true, cursor points at the failed exec; otherwise it already advanced.
		state.clearStopFields()

	case StopEdit:
		// Edit completed its commit before stopping; accept optional ReplacementCommit!
		if req.ReplacementCommit != nil {
			repCommit := bindRealCommitIfUnbound(req.ReplacementCommit, overlay)
			state.recordGenerated(ctx, objs, overlay, repCommit)
			if req.Mode == ModePersisting {
				if pErr := state.persistObject(ctx, objs, persister, repCommit); pErr != nil {
					return SequenceResult{}, wrapSeqErr(state.cursor-1, SeqPhasePersist, state.completedSteps, state.GeneratedObjects(), PersistenceFailed, state.persistedObjects, bStatus, nil, pErr)
				}
			}
			state.currentTip = repCommit
			if state.pendingStep != nil && state.pendingStep.Commit != nil {
				state.updateReplacementForEdit(state.pendingStep.Commit.ID(), repCommit.ID())
			}
			if state.pendingCreatedCommit && len(state.createdCommits) > 0 {
				state.createdCommits[len(state.createdCommits)-1] = repCommit
			} else {
				state.createdCommits = append(state.createdCommits, repCommit)
			}
			if len(state.completedSteps) > 0 && state.completedSteps[len(state.completedSteps)-1].Position == state.cursor-1 {
				lastIdx := len(state.completedSteps) - 1
				state.completedSteps[lastIdx].Disposition = DispositionRewritten
				state.completedSteps[lastIdx].ResultCommitID = repCommit.ID()
				if repTree, tErr := repCommit.Tree(ctx); tErr == nil && repTree != nil {
					state.completedSteps[lastIdx].ResultTreeID = repTree.ID()
				}
			}
		}
		if state.kind == SequenceRebase && state.currentTip != nil {
			editTip := bindRealCommitIfUnbound(state.currentTip, overlay)
			editParents, _ := editTip.Parents(ctx)
			editAuth, _ := editTip.Author(ctx)
			editMsg, _ := readCommitMessageBytes(ctx, editTip)
			var editOrigIDs []object.ID
			editProducedTip := req.ReplacementCommit != nil ||
				(len(state.completedSteps) > 0 &&
					state.completedSteps[len(state.completedSteps)-1].Position == state.cursor-1 &&
					state.completedSteps[len(state.completedSteps)-1].ResultCommitID == editTip.ID())
			if editProducedTip && state.pendingStep != nil && state.pendingStep.Commit != nil {
				editOrigIDs = []object.ID{state.pendingStep.Commit.ID()}
			} else {
				for _, r := range state.replacements {
					if (r.Kind == ReplacementRewritten || r.Kind == ReplacementReused || r.Kind == ReplacementCombined) &&
						r.ReplacementID == editTip.ID() && r.OriginalID.IsSet() {
						editOrigIDs = append(editOrigIDs, r.OriginalID)
					}
				}
			}
			createdIdx := -1
			if len(state.createdCommits) > 0 && state.createdCommits[len(state.createdCommits)-1].ID() == editTip.ID() {
				createdIdx = len(state.createdCommits) - 1
			}
			state.combined = &combinedChainState{
				baseParents:   editParents,
				firstAuthor:   editAuth,
				originalIDs:   editOrigIDs,
				entries:       []SquashTemplateEntry{{Message: bytes.Clone(editMsg)}},
				activeMessage: bytes.Clone(editMsg),
				lastCommit:    editTip,
				createdIdx:    createdIdx,
			}
		}
		state.clearStopFields()

	case StopConflict, StopEmpty, StopAM:
		if err := completePendingStoppedStep(ctx, objs, overlay, persister, state, req, bStatus); err != nil {
			return SequenceResult{}, err
		}
	}

	return driveSequenceLoop(ctx, objs, persister, refUpdater, state, req.Mode, req.ExecRunner, req.AMRunner, req.ScratchContext)
}

// SkipSequence skips the currently stopped pending step on an immutable
// [SequenceResume], restoring the pre-step tip and advancing past that
// instruction without mutating resume.
func SkipSequence(
	ctx context.Context,
	objs object.Reader,
	persister object.Persister,
	refUpdater reference.Updater,
	resume *SequenceResume,
	req SkipSequenceRequest,
) (SequenceResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in SkipSequence is misuse")
	}
	pStatus := PersistenceNotSelected
	bStatus := BatchNotSelected
	if req.Mode == ModePersisting {
		pStatus = PersistenceNotReached
	}
	if resume == nil || resume.stopReason == StopNone {
		return SequenceResult{}, wrapSeqErr(-1, SeqPhaseValidate, nil, nil, pStatus, nil, bStatus, nil, &InvalidSequenceError{
			Position: -1,
			Input:    "Resume",
			Reason:   "non-nil stopped SequenceResume is required",
		})
	}
	if !req.Mode.Valid() {
		return SequenceResult{}, wrapSeqErr(resume.cursor, SeqPhaseValidate, resume.completedSteps, resume.GeneratedObjects(), pStatus, resume.persistedObjects, bStatus, nil, &InvalidSequenceError{
			Position: resume.cursor,
			Input:    "Mode",
			Reason:   "execution mode must be computational or persisting",
		})
	}
	if !req.HistoryMode.Valid() {
		return SequenceResult{}, wrapSeqErr(resume.cursor, SeqPhaseValidate, resume.completedSteps, resume.GeneratedObjects(), pStatus, resume.persistedObjects, bStatus, nil, &InvalidSequenceError{
			Position: resume.cursor,
			Input:    "HistoryMode",
			Reason:   "invalid reflog.HistoryMode",
		})
	}
	if objs == nil {
		return SequenceResult{}, wrapSeqErr(resume.cursor, SeqPhaseValidate, resume.completedSteps, resume.GeneratedObjects(), pStatus, resume.persistedObjects, bStatus, nil, &InvalidSequenceError{
			Position: resume.cursor,
			Input:    "Objects",
			Reason:   "object.Reader must not be nil",
		})
	}
	if req.Mode == ModePersisting && persister == nil {
		return SequenceResult{}, wrapSeqErr(resume.cursor, SeqPhaseValidate, resume.completedSteps, resume.GeneratedObjects(), pStatus, resume.persistedObjects, bStatus, nil, &InvalidSequenceError{
			Position: resume.cursor,
			Input:    "Persister",
			Reason:   "persisting mode requires a non-nil object.Persister",
		})
	}

	state := resume.clone()
	applyContinuationOverrides(
		state,
		req.Author,
		req.Committer,
		req.IdentityResolver,
		req.Clock,
		req.Signer,
		req.SignatureFormats,
		req.Hooks,
		req.ProgramPermission,
		req.IgnoreDate,
		req.CommitterDateIsAuthorDate,
		req.ActionOverride,
		req.HistoryMessage,
		req.HistoryMode,
	)
	if req.Mode == ModePersisting && refUpdater != nil && (state.branchBinding != nil || state.origHeadBinding != nil || len(state.updateRefs) > 0) {
		bStatus = BatchNotReached
	}
	if err := validateSequenceStoreFormats(objs, req.Mode, persister, refUpdater, &state.format); err != nil {
		return SequenceResult{}, wrapSeqErr(state.cursor, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
	}

	nextLoopPos := state.cursor
	if state.stopReason == StopConflict || state.stopReason == StopEmpty || state.stopReason == StopAM ||
		(state.stopReason == StopExecFailed && state.options.RescheduleFailedExec) {
		nextLoopPos = state.cursor + 1
	}
	if err := validateContinuationRunners(state, nextLoopPos, req.ExecRunner, req.AMRunner); err != nil {
		pos := state.cursor
		var invErr *InvalidSequenceError
		if errors.As(err, &invErr) && invErr != nil && invErr.Position >= 0 {
			pos = invErr.Position
		}
		return SequenceResult{}, wrapSeqErr(pos, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
	}
	if err := ctx.Err(); err != nil {
		return SequenceResult{}, wrapSeqErr(state.cursor, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
	}
	if req.Mode == ModePersisting {
		if err := precheckSequencePostHookPermissions(ctx, state.kind, state.options.Prepare); err != nil {
			return SequenceResult{}, wrapSeqErr(state.cursor, SeqPhasePermission, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
		}
	}

	switch state.stopReason {
	case StopConflict, StopEmpty, StopAM:
		state.currentTip = state.preStepTip
		pos := state.cursor
		var srcID object.ID
		var insKind InstructionKind
		if state.pendingStep != nil {
			insKind = state.pendingStep.Kind
			if state.pendingStep.Commit != nil {
				srcID = state.pendingStep.Commit.ID()
			}
		}
		survID := state.effectiveTipID()
		if srcID.IsSet() {
			state.replacements = append(state.replacements, ReplacementRecord{
				OriginalID:   srcID,
				Kind:         ReplacementSkipped,
				SurvivingTip: survID,
			})
		}
		state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
			Position:    pos,
			Kind:        insKind,
			SourceID:    srcID,
			Disposition: DispositionEmptyDropped,
		})
		state.cursor++
		state.clearStopFields()

	case StopEdit:
		// Edit already applied and advanced cursor; skipping edit leaves preStepTip restored!
		state.currentTip = state.preStepTip
		if state.pendingCreatedCommit && len(state.createdCommits) > 0 {
			state.createdCommits = state.createdCommits[:len(state.createdCommits)-1]
		}
		if state.pendingStep != nil && state.pendingStep.Commit != nil {
			srcID := state.pendingStep.Commit.ID()
			state.replaceOutcomeSkipped(srcID, state.effectiveTipID())
		}
		if len(state.completedSteps) > 0 && state.completedSteps[len(state.completedSteps)-1].Position == state.cursor-1 {
			lastIdx := len(state.completedSteps) - 1
			state.completedSteps[lastIdx].Disposition = DispositionEmptyDropped
			state.completedSteps[lastIdx].ResultCommitID = object.ID{}
			state.completedSteps[lastIdx].ResultTreeID = object.ID{}
		}
		state.clearStopFields()

	case StopBreak, StopExecFailed:
		if state.stopReason == StopExecFailed && state.options.RescheduleFailedExec {
			state.cursor++
		}
		state.clearStopFields()
	}

	return driveSequenceLoop(ctx, objs, persister, refUpdater, state, req.Mode, req.ExecRunner, req.AMRunner, req.ScratchContext)
}

func validateContinuationRunners(
	state *SequenceResume,
	firstLoopPos int,
	execRunner ExecRunner,
	amRunner AMStepRunner,
) error {
	if fn, ok := execRunner.(ExecRunnerFunc); ok && fn == nil {
		return &InvalidSequenceError{
			Position: state.cursor,
			Input:    "ExecRunner",
			Reason:   "nil ExecRunnerFunc",
		}
	}
	if fn, ok := amRunner.(AMStepRunnerFunc); ok && fn == nil {
		return &InvalidSequenceError{
			Position: state.cursor,
			Input:    "AMRunner",
			Reason:   "nil AMStepRunnerFunc",
		}
	}
	if fn, ok := state.options.Prepare.IdentityResolver.(IdentityResolverFunc); ok && fn == nil {
		return &InvalidSequenceError{
			Position: state.cursor,
			Input:    "IdentityResolver",
			Reason:   "nil IdentityResolverFunc",
		}
	}
	if fn, ok := state.options.Prepare.Signer.(signature.SignerFunc); ok && fn == nil {
		return &InvalidSequenceError{
			Position: state.cursor,
			Input:    "Signer",
			Reason:   "nil SignerFunc",
		}
	}
	if fn, ok := state.options.Prepare.ProgramPermission.(ProgramPermissionCheckerFunc); ok && fn == nil {
		return &InvalidSequenceError{
			Position: state.cursor,
			Input:    "ProgramPermission",
			Reason:   "nil ProgramPermissionCheckerFunc",
		}
	}
	if firstLoopPos < 0 {
		firstLoopPos = 0
	}
	for i := firstLoopPos; i < len(state.instructions); i++ {
		switch state.instructions[i].Kind {
		case InstExec:
			if execRunner == nil {
				return &InvalidSequenceError{
					Position: i,
					Input:    "exec",
					Reason:   "exec instruction requires a non-nil ExecRunner",
				}
			}
		case InstMail:
			if amRunner == nil {
				return &InvalidSequenceError{
					Position: i,
					Input:    "AMStepRunner",
					Reason:   "am sequence requires a non-nil AMStepRunner",
				}
			}
		}
	}
	return nil
}

func validateSequenceStoreFormats(
	objs object.Reader,
	mode ExecutionMode,
	persister object.Persister,
	refUpdater reference.Updater,
	format *object.Format,
) error {
	checkFmt := func(actual object.Format) error {
		if !actual.Valid() {
			return nil
		}
		if !format.Valid() {
			*format = actual
			return nil
		}
		if actual != *format {
			return &object.FormatMismatchError{Expected: *format, Actual: actual}
		}
		return nil
	}
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok {
			if err := checkFmt(f.Format()); err != nil {
				return err
			}
		}
	}
	if mode == ModePersisting && persister != nil {
		if pf, ok := object.UnwrapAs[object.Formatter](persister); ok {
			if err := checkFmt(pf.Format()); err != nil {
				return err
			}
		}
	}
	if refUpdater != nil {
		if rf, ok := reference.UnwrapAs[object.Formatter](refUpdater); ok {
			if err := checkFmt(rf.Format()); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasUpdateRefInstruction(ins []Instruction) bool {
	for _, item := range ins {
		if item.Kind == InstUpdateRef {
			return true
		}
	}
	return false
}

func wrapSeqErr(
	pos int,
	phase SequencePhase,
	completed []SequenceStepOutcome,
	retained []object.Object,
	pStatus PersistenceStatus,
	persisted []PersistedObject,
	bStatus BatchStatus,
	bOutcomes []reference.UpdateOutcome,
	cause error,
) error {
	if cause == nil {
		return nil
	}
	var existing *SequenceOperationError
	if errors.As(cause, &existing) && existing != nil {
		return cause
	}
	return &SequenceOperationError{
		Position:        pos,
		Phase:           phase,
		CompletedSteps:  cloneStepOutcomes(completed),
		RetainedObjects: slices.Clone(retained),
		Persistence:     pStatus,
		Persisted:       slices.Clone(persisted),
		Batch:           bStatus,
		BatchOutcomes:   slices.Clone(bOutcomes),
		Cause:           cause,
	}
}

func precheckSequencePostHookPermissions(ctx context.Context, kind SequenceKind, prep ReplayCommitOptions) error {
	if prep.Hooks.PostCommit != nil && !prep.Hooks.SkipPostCommit {
		if err := checkExternalHookPermission(ctx, prep.ProgramPermission, prep.Hooks.PostCommit, HookPostCommit); err != nil {
			return err
		}
	}
	if kind == SequenceRebase && prep.Hooks.PostRewrite != nil && !prep.Hooks.SkipPostRewrite {
		if err := checkExternalHookPermission(ctx, prep.ProgramPermission, prep.Hooks.PostRewrite, HookPostRewrite); err != nil {
			return err
		}
	}
	return nil
}

func applyContinuationOverrides(
	state *SequenceResume,
	author *Actor,
	committer *Actor,
	resolver IdentityResolver,
	clock object.Clock,
	signer signature.Signer,
	sigFormats []signature.Format,
	hooks opt.Val[CommitHooks],
	perm ProgramPermissionChecker,
	ignoreDate bool,
	committerDateIsAuthorDate bool,
	actionOverride string,
	historyMessage string,
	historyMode reflog.HistoryMode,
) {
	if author != nil {
		state.options.Prepare.Author = cloneActor(author)
	}
	if committer != nil {
		state.options.Prepare.Committer = cloneActor(committer)
	}
	if resolver != nil {
		state.options.Prepare.IdentityResolver = resolver
	}
	if clock != nil {
		state.options.Prepare.Clock = clock
	}
	if signer != nil {
		state.options.Prepare.Signer = signer
	}
	if len(sigFormats) > 0 {
		state.options.Prepare.SignatureFormats = slices.Clone(sigFormats)
	}
	if h, ok := hooks.Get(); ok {
		state.options.Prepare.Hooks = h
	}
	if perm != nil {
		state.options.Prepare.ProgramPermission = perm
	}
	if ignoreDate {
		state.options.Prepare.IgnoreDate = true
	}
	if committerDateIsAuthorDate {
		state.options.Prepare.CommitterDateIsAuthorDate = true
	}
	if actionOverride != "" {
		state.options.Prepare.ActionOverride = actionOverride
	}
	if historyMessage != "" {
		state.options.Prepare.HistoryMessage = historyMessage
	}
	if historyMode != reflog.HistoryDisabled {
		state.options.HistoryMode = historyMode
	}
}

func (r *SequenceResume) clearStopFields() {
	r.stopReason = StopNone
	r.pendingStep = nil
	r.pendingMessage = nil
	r.pendingAuthor = object.Identity{}
	r.pendingTree = nil
	r.pendingConflicts = nil
	r.pendingCreatedCommit = false
}

func (r *SequenceResume) effectiveAppTip() object.Commit {
	if r.currentTip == nil {
		return nil
	}
	if r.syntheticOntoCommit != nil && r.currentTip.ID() == r.syntheticOntoCommit.ID() {
		return nil
	}
	return r.currentTip
}

func (r *SequenceResume) effectiveTipID() object.ID {
	tip := r.effectiveAppTip()
	if tip == nil {
		return object.ID{}
	}
	return tip.ID()
}

type seqReaderChecker struct {
	r object.Reader
}

func (c seqReaderChecker) Has(ctx context.Context, id object.ID) (bool, error) {
	if c.r == nil {
		return false, nil
	}
	if chk, ok := object.UnwrapAs[object.Checker](c.r); ok {
		return chk.Has(ctx, id)
	}
	_, err := c.r.Object(ctx, id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
		return false, nil
	}
	return false, err
}

func (r *SequenceResume) makeOverlayReader(base object.Reader) *memOverlayReader {
	ov := newMemOverlayReader(r.format, base)
	for _, obj := range r.generatedObjects {
		ov.put(obj)
	}
	if r.syntheticOntoTree != nil {
		ov.put(r.syntheticOntoTree)
	}
	if r.syntheticOntoCommit != nil {
		ov.put(r.syntheticOntoCommit)
	}
	return ov
}

func (r *SequenceResume) detachFromStores() {
	r.persistedThisCall = nil
	detached := newMemOverlayReader(r.format, nil)
	for id, obj := range r.generatedObjects {
		r.generatedObjects[id] = detached.put(obj)
	}
	if r.syntheticOntoTree != nil {
		r.syntheticOntoTree = detached.put(r.syntheticOntoTree).(object.Tree)
	}
	if r.syntheticOntoCommit != nil {
		r.syntheticOntoCommit = detached.put(r.syntheticOntoCommit).(object.Commit)
	}
	if r.currentTip != nil {
		if gen, ok := r.generatedObjects[r.currentTip.ID()]; ok {
			r.currentTip = gen.(object.Commit)
		}
	}
	if r.preStepTip != nil {
		if gen, ok := r.generatedObjects[r.preStepTip.ID()]; ok {
			r.preStepTip = gen.(object.Commit)
		}
	}
	if r.onto != nil {
		if gen, ok := r.generatedObjects[r.onto.ID()]; ok {
			r.onto = gen.(object.Commit)
		}
	}
	if r.pendingTree != nil {
		if gen, ok := r.generatedObjects[r.pendingTree.ID()]; ok {
			r.pendingTree = gen.(object.Tree)
		}
	}
	if r.combined != nil {
		for i, bp := range r.combined.baseParents {
			if bp != nil {
				if gen, ok := r.generatedObjects[bp.ID()]; ok {
					r.combined.baseParents[i] = gen.(object.Commit)
				}
			}
		}
		if r.combined.lastCommit != nil {
			if gen, ok := r.generatedObjects[r.combined.lastCommit.ID()]; ok {
				r.combined.lastCommit = gen.(object.Commit)
			}
		}
	}
	for i, cc := range r.createdCommits {
		if cc != nil {
			if gen, ok := r.generatedObjects[cc.ID()]; ok {
				r.createdCommits[i] = gen.(object.Commit)
			}
		}
	}
	for k, c := range r.labels {
		if c != nil {
			if gen, ok := r.generatedObjects[c.ID()]; ok {
				r.labels[k] = gen.(object.Commit)
			}
		}
	}
}

func (r *SequenceResume) recordGenerated(ctx context.Context, baseObjs object.Reader, overlay *memOverlayReader, roots ...object.Object) {
	if r.generatedObjects == nil {
		r.generatedObjects = make(map[object.ID]object.Object)
	}
	if overlay != nil {
		for id, o := range overlay.inMem {
			if o != nil && id.IsSet() {
				r.generatedObjects[id] = o
			}
		}
	}
	var nonNil []object.Object
	for _, root := range roots {
		if root != nil && root.ID().IsSet() {
			nonNil = append(nonNil, root)
		}
	}
	if len(nonNil) == 0 {
		return
	}
	_ = object.WalkUnpersisted(ctx, seqReaderChecker{r: baseObjs}, func(u object.Object) error {
		if object.HasInMemoryPayload(u) {
			r.generatedObjects[u.ID()] = u
		}
		return nil
	}, nonNil...)
}

func (r *SequenceResume) persistObject(ctx context.Context, baseObjs object.Reader, persister object.Persister, root object.Object) error {
	if root == nil {
		return nil
	}
	overlay := r.makeOverlayReader(baseObjs)
	boundRoot := object.BindReader(root, overlay)
	rep, _, err := persistObjectSubgraph(ctx, overlay, persister, boundRoot)
	if err != nil {
		return err
	}
	if r.persistedThisCall == nil {
		r.persistedThisCall = make(map[object.ID]bool, len(rep))
	}
	seen := make(map[object.ID]bool, len(r.persistedObjects))
	for _, p := range r.persistedObjects {
		seen[p.ID] = true
	}
	for _, p := range rep {
		r.persistedThisCall[p.ID] = true
		if !seen[p.ID] {
			seen[p.ID] = true
			r.persistedObjects = append(r.persistedObjects, p)
		}
	}
	return nil
}

func (r *SequenceResume) updateReplacementForEdit(origID, newID object.ID) {
	for i := len(r.replacements) - 1; i >= 0; i-- {
		if r.replacements[i].OriginalID == origID {
			r.replacements[i].Kind = ReplacementRewritten
			r.replacements[i].ReplacementID = newID
			r.replacements[i].SurvivingTip = newID
			return
		}
	}
	r.replacements = append(r.replacements, ReplacementRecord{
		OriginalID:    origID,
		Kind:          ReplacementRewritten,
		ReplacementID: newID,
		SurvivingTip:  newID,
	})
}

func (r *SequenceResume) replaceOutcomeSkipped(origID, survivingID object.ID) {
	for i := len(r.replacements) - 1; i >= 0; i-- {
		if r.replacements[i].OriginalID == origID {
			r.replacements[i].Kind = ReplacementSkipped
			r.replacements[i].ReplacementID = object.ID{}
			r.replacements[i].SurvivingTip = survivingID
			break
		}
	}
}

func initSequenceResumeState(
	ctx context.Context,
	format object.Format,
	objs object.Reader,
	refUpdater reference.Updater,
	req RunSequenceRequest,
	onto object.Commit,
) (*SequenceResume, error) {
	var refReader reference.Reader
	if refUpdater != nil {
		if r, ok := reference.UnwrapAs[reference.Reader](refUpdater); ok {
			refReader = r
		}
	}

	resolveDest := func(name reference.Name) (reference.Name, reference.Expectation, error) {
		if name.IsZero() {
			return reference.Name{}, reference.Expectation{}, &InvalidSequenceError{
				Position: -1,
				Input:    "",
				Reason:   "reference name must not be empty",
			}
		}
		if _, err := reference.NewName(name.String()); err != nil {
			return reference.Name{}, reference.Expectation{}, &InvalidSequenceError{
				Position: -1,
				Input:    name.String(),
				Reason:   err.Error(),
				Cause:    err,
			}
		}
		if refReader == nil {
			return name, reference.ExpectAny(), nil
		}
		res, err := reference.ResolveWithOptions(ctx, refReader, name, reference.ResolveOptions{MaxSymrefDepth: 64})
		if err != nil {
			if errors.Is(err, reference.ErrNotExist) {
				return name, reference.ExpectNoRef(), nil
			}
			return reference.Name{}, reference.Expectation{}, err
		}
		dest := res.Name
		if dest.IsZero() {
			dest = name
		}
		if res.Unborn {
			return dest, reference.ExpectNoRef(), nil
		}
		return dest, reference.ExpectID(res.ID), nil
	}

	origHeadName := reference.MustNewName("ORIG_HEAD")
	var branchDest reference.Name
	var branchExp reference.Expectation
	if req.BranchBinding != nil {
		d, captured, err := resolveDest(req.BranchBinding.Ref)
		if err != nil {
			return nil, err
		}
		branchDest = d
		if req.BranchBinding.Expectation != nil {
			branchExp = *req.BranchBinding.Expectation
		} else {
			branchExp = captured
		}
	}

	var origHeadExp reference.Expectation
	if req.OrigHeadBinding != nil {
		d, captured, err := resolveDest(req.OrigHeadBinding.Ref)
		if err != nil {
			return nil, err
		}
		if !branchDest.IsZero() && d == branchDest {
			return nil, &InvalidSequenceError{
				Position: -1,
				Input:    req.OrigHeadBinding.Ref.String(),
				Reason:   "ORIG_HEAD binding collides with primary branch destination",
			}
		}
		if req.OrigHeadBinding.Expectation != nil {
			origHeadExp = *req.OrigHeadBinding.Expectation
		} else {
			origHeadExp = captured
		}
	}

	// Validate & coalesce update-ref targets.
	updateRefs := make(map[reference.Name]SequenceRefIntent)
	var updateRefOrder []reference.Name
	destOwner := make(map[reference.Name]reference.Name) // resolvedDest -> operandRef
	for i, ins := range req.Instructions {
		if ins.Kind != InstUpdateRef {
			continue
		}
		if _, already := updateRefs[ins.Ref]; already {
			continue // Coalesce repeated instructions naming the exact same reference!
		}
		if ins.Ref == origHeadName || (!branchDest.IsZero() && ins.Ref == req.BranchBinding.Ref) {
			return nil, &InvalidSequenceError{
				Position: i,
				Input:    ins.Ref.String(),
				Reason:   "update-ref target collides with primary branch or ORIG_HEAD",
			}
		}
		dest, captured, err := resolveDest(ins.Ref)
		if err != nil {
			return nil, err
		}
		if dest == origHeadName || (!branchDest.IsZero() && dest == branchDest) {
			return nil, &InvalidSequenceError{
				Position: i,
				Input:    ins.Ref.String(),
				Reason:   fmt.Sprintf("update-ref %q resolves to protected destination %q", ins.Ref, dest),
			}
		}
		if prevOp, clash := destOwner[dest]; clash && prevOp != ins.Ref {
			return nil, &InvalidSequenceError{
				Position: i,
				Input:    ins.Ref.String(),
				Reason:   fmt.Sprintf("distinct update-ref operands %q and %q resolve to the same destination %q", prevOp, ins.Ref, dest),
			}
		}
		destOwner[dest] = ins.Ref
		if expOverride, hasExp := req.UpdateRefExpects[ins.Ref]; hasExp {
			captured = expOverride
		}
		updateRefs[ins.Ref] = SequenceRefIntent{
			Ref:     ins.Ref,
			Old:     captured,
			Message: FormatRebaseUpdateRefHistoryMessage(""),
		}
		updateRefOrder = append(updateRefOrder, ins.Ref)
	}

	borrowedSet := make(map[object.ID]struct{})
	recordBorrowed := func(c object.Commit) {
		if c != nil && c.ID().IsSet() {
			if req.SyntheticOntoCommit != nil && c.ID() == req.SyntheticOntoCommit.ID() {
				return
			}
			borrowedSet[c.ID()] = struct{}{}
		}
	}
	recordBorrowed(req.CurrentTip)
	recordBorrowed(onto)
	insCopy := make([]Instruction, len(req.Instructions))
	for i, ins := range req.Instructions {
		insCopy[i] = CloneInstruction(ins)
		recordBorrowed(ins.Commit)
		for _, mt := range ins.MergeTargets {
			recordBorrowed(mt.Commit)
		}
	}
	borrowedIDs := make([]object.ID, 0, len(borrowedSet))
	for id := range borrowedSet {
		borrowedIDs = append(borrowedIDs, id)
	}
	borrowedIDs = object.NormalizeIDSet(borrowedIDs)

	var replacements []ReplacementRecord
	for _, om := range req.PlannedOmissions {
		rk := ReplacementAlreadyUpstream
		if om.Reason == OmitInitiallyEmpty {
			rk = ReplacementInitiallyEmpty
		}
		replacements = append(replacements, ReplacementRecord{
			OriginalID: om.ID,
			Kind:       rk,
			MatchingID: om.MatchingID,
		})
	}

	labels := make(map[string]object.Commit)
	if onto != nil {
		labels["onto"] = onto
	}

	startTip := req.CurrentTip
	if req.Kind == SequenceRebase && onto != nil && req.CurrentTip == nil {
		startTip = onto
	}
	origTipID := req.OriginalTipID
	if !origTipID.IsSet() && req.CurrentTip != nil {
		origTipID = req.CurrentTip.ID()
	}

	opts := cloneSequenceOptions(req.Options)
	if opts.Strategy == nil {
		opts.Strategy = OrtStrategy(StrategyNameOrt)
	}

	st := &SequenceResume{
		format:              format,
		kind:                req.Kind,
		instructions:        insCopy,
		cursor:              0,
		currentTip:          startTip,
		onto:                onto,
		syntheticOntoCommit: req.SyntheticOntoCommit,
		syntheticOntoTree:   req.SyntheticOntoTree,
		originalTipID:       origTipID,
		labels:              labels,
		replacements:        replacements,
		updateRefs:          updateRefs,
		updateRefOrder:      updateRefOrder,
		branchBinding:       cloneRefBinding(req.BranchBinding),
		branchResolvedExp:   branchExp,
		origHeadBinding:     cloneRefBinding(req.OrigHeadBinding),
		origHeadResolvedExp: origHeadExp,
		options:             opts,
		generatedObjects:    make(map[object.ID]object.Object),
		borrowedIDs:         borrowedIDs,
	}
	if req.SyntheticOntoTree != nil {
		st.recordGenerated(ctx, objs, nil, req.SyntheticOntoTree)
	}
	if req.SyntheticOntoCommit != nil {
		st.recordGenerated(ctx, objs, nil, req.SyntheticOntoCommit)
	}
	return st, nil
}

func driveSequenceLoop(
	ctx context.Context,
	baseObjs object.Reader,
	persister object.Persister,
	refUpdater reference.Updater,
	state *SequenceResume,
	mode ExecutionMode,
	execRunner ExecRunner,
	amRunner AMStepRunner,
	scratchCtx StrategyScratchContext,
) (SequenceResult, error) {
	pStatus := PersistenceNotSelected
	bStatus := BatchNotSelected
	if mode == ModePersisting {
		pStatus = PersistenceNotReached
		if len(state.persistedObjects) > 0 {
			pStatus = PersistenceCompleted
		}
		if refUpdater != nil && (state.branchBinding != nil || state.origHeadBinding != nil || len(state.updateRefs) > 0) {
			bStatus = BatchNotReached
		}
	}

	for state.cursor < len(state.instructions) {
		if err := ctx.Err(); err != nil {
			return SequenceResult{}, wrapSeqErr(state.cursor, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
		}
		pos := state.cursor
		ins := state.instructions[pos]
		overlay := state.makeOverlayReader(baseObjs)

		// Close any completed combined chain before executing a non-squash/fixup instruction.
		if ins.Kind != InstSquash && ins.Kind != InstFixup {
			state.combined = nil
		}

		switch ins.Kind {
		case InstDrop:
			var srcID object.ID
			if ins.Commit != nil {
				srcID = ins.Commit.ID()
			}
			state.replacements = append(state.replacements, ReplacementRecord{
				OriginalID:   srcID,
				Kind:         ReplacementDroppedExplicit,
				SurvivingTip: state.effectiveTipID(),
			})
			state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
				Position:    pos,
				Kind:        InstDrop,
				SourceID:    srcID,
				Disposition: DispositionEmptyDropped,
			})
			state.cursor++

		case InstBreak:
			state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
				Position: pos,
				Kind:     InstBreak,
			})
			state.cursor++
			state.stopReason = StopBreak
			return buildStoppedResult(state, pos, nil, nil, nil, nil), nil

		case InstLabel:
			tip := state.effectiveAppTip()
			if tip == nil && state.currentTip != nil && state.syntheticOntoCommit != nil && ins.Label == "onto" {
				tip = state.syntheticOntoCommit
			}
			if tip == nil {
				return SequenceResult{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, &InvalidSequenceError{
					Position: pos,
					Input:    ins.Label,
					Reason:   "label requires a non-unborn current tip",
				})
			}
			state.labels[ins.Label] = tip
			hMsg := FormatRebaseLabelHistoryMessage(ins.Label, state.options.Prepare.ActionOverride, state.options.Prepare.HistoryMessage)
			state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
				Position:       pos,
				Kind:           InstLabel,
				ResultCommitID: tip.ID(),
				Label:          ins.Label,
				HistoryMessage: hMsg,
			})
			state.cursor++

		case InstReset:
			var newTip object.Commit
			resetArg := "[new root]"
			if ins.NewRoot {
				newTip = nil
			} else if ins.Label != "" {
				resetArg = ins.Label
				lblCommit, ok := state.labels[ins.Label]
				if !ok || lblCommit == nil {
					return SequenceResult{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, &InvalidSequenceError{
						Position: pos,
						Input:    ins.Label,
						Reason:   fmt.Sprintf("reset references undefined label %q", ins.Label),
					})
				}
				newTip = lblCommit
			} else if ins.Commit != nil {
				newTip = bindRealCommitIfUnbound(ins.Commit, overlay)
				resetArg = newTip.ID().String()
			} else {
				return SequenceResult{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, &InvalidSequenceError{
					Position: pos,
					Input:    "reset",
					Reason:   "reset requires NewRoot, Label, or Commit",
				})
			}
			state.currentTip = newTip
			hMsg := FormatRebaseResetHistoryMessage(resetArg, state.options.Prepare.ActionOverride, state.options.Prepare.HistoryMessage)
			state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
				Position:       pos,
				Kind:           InstReset,
				ResultCommitID: commitIDOrZero(newTip),
				Label:          ins.Label,
				HistoryMessage: hMsg,
			})
			state.cursor++

		case InstUpdateRef:
			tip := state.effectiveAppTip()
			if tip == nil {
				return SequenceResult{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, &InvalidSequenceError{
					Position: pos,
					Input:    ins.Ref.String(),
					Reason:   "update-ref requires a non-unborn current tip",
				})
			}
			intent, existed := state.updateRefs[ins.Ref]
			if !existed {
				state.updateRefOrder = append(state.updateRefOrder, ins.Ref)
			}
			intent.Ref = ins.Ref
			intent.NewID = tip.ID()
			intent.Executed = true
			if intent.Message == "" {
				intent.Message = FormatRebaseUpdateRefHistoryMessage("")
			}
			state.updateRefs[ins.Ref] = intent
			state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
				Position:       pos,
				Kind:           InstUpdateRef,
				ResultCommitID: tip.ID(),
				Ref:            ins.Ref,
				HistoryMessage: intent.Message,
			})
			state.cursor++

		case InstExec:
			if execRunner == nil {
				return SequenceResult{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, &InvalidSequenceError{
					Position: pos,
					Input:    "exec",
					Reason:   "exec instruction requires a non-nil ExecRunner",
				})
			}
			if pErr := checkExternalHookPermission(ctx, state.options.Prepare.ProgramPermission, execRunner, HookExec); pErr != nil {
				return SequenceResult{}, wrapSeqErr(pos, SeqPhasePermission, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, pErr)
			}
			exRes, exErr := execRunner.RunExec(ctx, ExecRequest{
				Position:   pos,
				Command:    bytes.Clone(ins.Command),
				CurrentTip: state.effectiveAppTip(),
				Objects:    overlay,
			})
			if exErr != nil {
				if errors.Is(exErr, context.Canceled) || errors.Is(exErr, context.DeadlineExceeded) || errors.Is(exErr, ErrProgramRefused) || errors.Is(exErr, ErrInvalidSequence) {
					return SequenceResult{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, exErr)
				}
				var sfErr *SequenceFuncFailedError
				if !errors.As(exErr, &sfErr) || sfErr == nil {
					sfErr = &SequenceFuncFailedError{
						Position: pos,
						Command:  bytes.Clone(ins.Command),
						Output:   bytes.Clone(exRes.Output),
						Cause:    exErr,
					}
				}
				if !state.options.RescheduleFailedExec {
					state.cursor++
				}
				state.stopReason = StopExecFailed
				insCopy := CloneInstruction(ins)
				state.pendingStep = &insCopy
				return buildStoppedResult(state, pos, nil, nil, nil, sfErr), nil
			}
			for _, o := range exRes.Objects {
				overlay.put(o)
				state.recordGenerated(ctx, baseObjs, overlay, o)
			}
			if exRes.NewTip != nil {
				if err := admitCommitArg(overlay, exRes.NewTip, &state.format, "ExecResult.NewTip"); err != nil {
					return SequenceResult{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
				}
				verifiedObj, vErr := overlay.Object(ctx, exRes.NewTip.ID())
				if vErr != nil {
					return SequenceResult{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, object.AttachSourceErrorID(exRes.NewTip.ID(), vErr))
				}
				if verifiedObj.Kind() != object.KindCommit {
					return SequenceResult{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, &object.UnexpectedObjectTypeError{
						ID:       exRes.NewTip.ID(),
						Expected: object.KindCommit,
						Actual:   verifiedObj.Kind(),
					})
				}
				newTip := bindRealCommitIfUnbound(exRes.NewTip, overlay)
				state.recordGenerated(ctx, baseObjs, overlay, newTip)
				if mode == ModePersisting {
					if pErr := state.persistObject(ctx, baseObjs, persister, newTip); pErr != nil {
						return SequenceResult{}, wrapSeqErr(pos, SeqPhasePersist, state.completedSteps, state.GeneratedObjects(), PersistenceFailed, state.persistedObjects, bStatus, nil, pErr)
					}
					pStatus = PersistenceCompleted
				}
				state.currentTip = newTip
			}
			state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
				Position:       pos,
				Kind:           InstExec,
				ResultCommitID: state.effectiveTipID(),
			})
			state.cursor++

		case InstMail:
			stoppedRes, err := executeAMInstruction(ctx, baseObjs, overlay, persister, state, pos, ins, mode, amRunner, &pStatus, bStatus)
			if err != nil {
				return SequenceResult{}, err
			}
			if stoppedRes != nil {
				return *stoppedRes, nil
			}

		case InstPick, InstReword, InstEdit, InstRevert:
			stoppedRes, err := executePickLikeInstruction(ctx, baseObjs, overlay, persister, state, pos, ins, mode, scratchCtx, &pStatus, bStatus)
			if err != nil {
				return SequenceResult{}, err
			}
			if stoppedRes != nil {
				return *stoppedRes, nil
			}

		case InstSquash, InstFixup:
			stoppedRes, err := executeCombineInstruction(ctx, baseObjs, overlay, persister, state, pos, ins, mode, scratchCtx, &pStatus, bStatus)
			if err != nil {
				return SequenceResult{}, err
			}
			if stoppedRes != nil {
				return *stoppedRes, nil
			}

		case InstMerge:
			stoppedRes, err := executeMergeInstruction(ctx, baseObjs, overlay, persister, state, pos, ins, mode, scratchCtx, &pStatus, bStatus)
			if err != nil {
				return SequenceResult{}, err
			}
			if stoppedRes != nil {
				return *stoppedRes, nil
			}
		}
	}

	return finalizeCompletedSequence(ctx, baseObjs, persister, refUpdater, state, mode)
}

func buildStoppedResult(
	state *SequenceResume,
	pos int,
	settlements []PathSettlement,
	notices []Notice,
	conflicts []Conflict,
	execFail *SequenceFuncFailedError,
) SequenceResult {
	snap := state.clone()
	snap.detachFromStores()
	return SequenceResult{
		Stopped:          true,
		StopReason:       snap.stopReason,
		Position:         pos,
		Resume:           snap,
		CurrentTip:       snap.effectiveAppTip(),
		PendingAuthor:    snap.pendingAuthor,
		PendingTree:      snap.pendingTree,
		Conflicts:        cloneConflicts(conflicts),
		Settlements:      cloneSettlements(settlements),
		Notices:          cloneNotices(notices),
		ExecFailure:      execFail,
		CompletedSteps:   cloneStepOutcomes(snap.completedSteps),
		Replacements:     slices.Clone(snap.replacements),
		GeneratedObjects: snap.GeneratedObjects(),
		PersistedObjects: slices.Clone(snap.persistedObjects),
	}
}

func executeAMInstruction(
	ctx context.Context,
	baseObjs object.Reader,
	overlay *memOverlayReader,
	persister object.Persister,
	state *SequenceResume,
	pos int,
	ins Instruction,
	mode ExecutionMode,
	amRunner AMStepRunner,
	pStatus *PersistenceStatus,
	bStatus BatchStatus,
) (*SequenceResult, error) {
	if amRunner == nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, &InvalidSequenceError{
			Position: pos,
			Input:    "AMStepRunner",
			Reason:   "am sequence requires a non-nil AMStepRunner",
		})
	}
	preTip := state.effectiveAppTip()
	amRes, err := amRunner.RunAMStep(ctx, AMStepRequest{
		Position:      pos,
		MailStepIndex: ins.MailStepIndex,
		CurrentTip:    preTip,
		Objects:       overlay,
	})
	if err != nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, err)
	}
	if amRes.Tree != nil {
		state.recordGenerated(ctx, baseObjs, overlay, amRes.Tree)
	}
	if amRes.Stopped || len(amRes.Conflicts) > 0 {
		state.preStepTip = state.currentTip
		state.stopReason = StopAM
		if len(amRes.Conflicts) > 0 {
			state.stopReason = StopConflict
		}
		insCopy := CloneInstruction(ins)
		state.pendingStep = &insCopy
		state.pendingMessage = bytes.Clone(amRes.AssembledMessage)
		state.pendingAuthor = amRes.Author
		state.pendingTree = amRes.Tree
		state.pendingConflicts = slices.Clone(amRes.Conflicts)
		res := buildStoppedResult(state, pos, nil, nil, amRes.Conflicts, nil)
		return &res, nil
	}
	if amRes.Commit != nil {
		state.recordGenerated(ctx, baseObjs, overlay, amRes.Commit)
		if mode == ModePersisting {
			if pErr := state.persistObject(ctx, baseObjs, persister, amRes.Commit); pErr != nil {
				return nil, wrapSeqErr(pos, SeqPhasePersist, state.completedSteps, state.GeneratedObjects(), PersistenceFailed, state.persistedObjects, bStatus, nil, pErr)
			}
			*pStatus = PersistenceCompleted
		}
		state.currentTip = amRes.Commit
		state.createdCommits = append(state.createdCommits, amRes.Commit)
	}
	if amRes.HistoryMessage != "" {
		state.lastHistoryMessage = amRes.HistoryMessage
	}
	disp := amRes.Disposition
	if disp == DispositionNone {
		if amRes.Commit != nil {
			disp = DispositionRewritten
		} else {
			disp = DispositionEmptyDropped
		}
	}
	state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
		Position:       pos,
		Kind:           InstMail,
		Disposition:    disp,
		ResultCommitID: commitIDOrZero(amRes.Commit),
		HistoryMessage: amRes.HistoryMessage,
		HookReports:    slices.Clone(amRes.HookReports),
	})
	state.cursor++
	return nil, nil
}

func executePickLikeInstruction(
	ctx context.Context,
	baseObjs object.Reader,
	overlay *memOverlayReader,
	persister object.Persister,
	state *SequenceResume,
	pos int,
	ins Instruction,
	mode ExecutionMode,
	scratchCtx StrategyScratchContext,
	pStatus *PersistenceStatus,
	bStatus BatchStatus,
) (*SequenceResult, error) {
	appTip := state.effectiveAppTip()
	prep := state.options.Prepare
	if ins.Message != nil {
		prep.Message = bytes.Clone(ins.Message)
		prep.Provenance = ProvenanceMessage
	}

	var stepRes StepResult
	var err error
	switch state.kind {
	case SequenceCherryPick:
		stepRes, err = CherryPick(ctx, overlay, CherryPickRequest{
			CurrentTip:           appTip,
			Source:               ins.Commit,
			Mainline:             state.options.Mainline,
			FastForward:          state.options.AllowReuse && !state.options.ForceRebase,
			AllowEmpty:           state.options.AllowEmpty,
			KeepRedundantCommits: state.options.KeepRedundantCommits,
			EmptyResult:          state.options.EmptyResult,
			Strategy:             state.options.Strategy,
			ScratchContext:       scratchCtx,
			Merge:                state.options.Merge,
			Prepare:              prep,
		})
	case SequenceRevert:
		stepRes, err = Revert(ctx, overlay, RevertRequest{
			CurrentTip:           appTip,
			Source:               ins.Commit,
			Mainline:             state.options.Mainline,
			AllowEmpty:           state.options.AllowEmpty,
			KeepRedundantCommits: state.options.KeepRedundantCommits,
			EmptyResult:          state.options.EmptyResult,
			Merge:                state.options.Merge,
			Prepare:              prep,
		})
	default:
		histAction := ReplayHistoryRebasePick
		allowReuse := state.options.AllowReuse && !state.options.ForceRebase
		switch ins.Kind {
		case InstReword:
			histAction = ReplayHistoryRebaseReword
			allowReuse = false
		case InstEdit:
			histAction = ReplayHistoryRebaseEdit
		}
		stepRes, err = RebaseStep(ctx, overlay, RebaseStepRequest{
			CurrentTip:           appTip,
			Source:               ins.Commit,
			Mainline:             state.options.Mainline,
			AllowReuse:           allowReuse,
			ForceRebase:          state.options.ForceRebase,
			KeepInitialEmpty:     state.options.KeepInitialEmpty,
			AllowEmpty:           state.options.AllowEmpty,
			KeepRedundantCommits: state.options.KeepRedundantCommits,
			EmptyResult:          state.options.EmptyResult,
			Action:               histAction,
			Strategy:             state.options.Strategy,
			ScratchContext:       scratchCtx,
			Merge:                state.options.Merge,
			Prepare:              prep,
		})
	}
	if err != nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, err)
	}

	if stepRes.Tree != nil {
		state.recordGenerated(ctx, baseObjs, overlay, stepRes.Tree)
	}

	if !stepRes.Clean() {
		state.preStepTip = state.currentTip
		if stepRes.StoppedEmpty {
			state.stopReason = StopEmpty
		} else {
			state.stopReason = StopConflict
		}
		insCopy := CloneInstruction(ins)
		state.pendingStep = &insCopy
		state.pendingMessage = bytes.Clone(stepRes.AssembledMessage)
		state.pendingAuthor = stepRes.Author
		state.pendingTree = stepRes.Tree
		state.pendingConflicts = slices.Clone(stepRes.Conflicts)
		res := buildStoppedResult(state, pos, stepRes.Settlements, stepRes.Notices, stepRes.Conflicts, nil)
		return &res, nil
	}

	preTipBeforeAdvance := state.currentTip
	srcID := ins.Commit.ID()

	switch stepRes.Disposition {
	case DispositionEmptyDropped:
		rk := ReplacementNewlyEmpty
		if stepRes.OriginallyEmpty {
			rk = ReplacementInitiallyEmpty
		}
		state.replacements = append(state.replacements, ReplacementRecord{
			OriginalID:   srcID,
			Kind:         rk,
			SurvivingTip: state.effectiveTipID(),
		})
	case DispositionReused:
		state.currentTip = stepRes.Commit
		state.replacements = append(state.replacements, ReplacementRecord{
			OriginalID:    srcID,
			Kind:          ReplacementReused,
			ReplacementID: stepRes.Commit.ID(),
			SurvivingTip:  stepRes.Commit.ID(),
		})
	case DispositionRewritten, DispositionEmptyKept:
		state.recordGenerated(ctx, baseObjs, overlay, stepRes.Commit)
		if mode == ModePersisting {
			if pErr := state.persistObject(ctx, baseObjs, persister, stepRes.Commit); pErr != nil {
				return nil, wrapSeqErr(pos, SeqPhasePersist, state.completedSteps, state.GeneratedObjects(), PersistenceFailed, state.persistedObjects, bStatus, nil, pErr)
			}
			*pStatus = PersistenceCompleted
		}
		state.currentTip = stepRes.Commit
		createdIdx := len(state.createdCommits)
		state.createdCommits = append(state.createdCommits, stepRes.Commit)
		state.replacements = append(state.replacements, ReplacementRecord{
			OriginalID:    srcID,
			Kind:          ReplacementRewritten,
			ReplacementID: stepRes.Commit.ID(),
			SurvivingTip:  stepRes.Commit.ID(),
		})
		if state.kind == SequenceRebase && ins.Kind != InstEdit {
			baseParents, _ := stepRes.Commit.Parents(ctx)
			state.combined = &combinedChainState{
				baseParents:   baseParents,
				firstAuthor:   stepRes.Author,
				originalIDs:   []object.ID{srcID},
				entries:       []SquashTemplateEntry{{Message: bytes.Clone(stepRes.AssembledMessage)}},
				activeMessage: bytes.Clone(stepRes.AssembledMessage),
				lastCommit:    stepRes.Commit,
				createdIdx:    createdIdx,
			}
		}
	}

	// If DispositionReused can also be followed by squash/fixup in rebase, initialize combined state!
	if state.kind == SequenceRebase && stepRes.Disposition == DispositionReused && ins.Kind != InstEdit {
		baseParents, _ := stepRes.Commit.Parents(ctx)
		state.combined = &combinedChainState{
			baseParents:   baseParents,
			firstAuthor:   stepRes.Author,
			originalIDs:   []object.ID{srcID},
			entries:       []SquashTemplateEntry{{Message: bytes.Clone(stepRes.AssembledMessage)}},
			activeMessage: bytes.Clone(stepRes.AssembledMessage),
			lastCommit:    stepRes.Commit,
			createdIdx:    -1,
		}
	}

	if stepRes.HistoryMessage != "" {
		state.lastHistoryMessage = stepRes.HistoryMessage
	}
	var hookReps []HookReport
	if stepRes.Prepared != nil {
		hookReps = stepRes.Prepared.HookReports
	}
	state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
		Position:       pos,
		Kind:           ins.Kind,
		SourceID:       srcID,
		Disposition:    stepRes.Disposition,
		ResultCommitID: commitIDOrZero(stepRes.Commit),
		ResultTreeID:   stepRes.Tree.ID(),
		HistoryMessage: stepRes.HistoryMessage,
		Settlements:    stepRes.Settlements,
		Notices:        stepRes.Notices,
		HookReports:    hookReps,
	})
	state.cursor++

	if ins.Kind == InstEdit {
		state.preStepTip = preTipBeforeAdvance
		state.stopReason = StopEdit
		insCopy := CloneInstruction(ins)
		state.pendingStep = &insCopy
		state.pendingMessage = bytes.Clone(stepRes.AssembledMessage)
		state.pendingAuthor = stepRes.Author
		state.pendingTree = stepRes.Tree
		state.pendingCreatedCommit = stepRes.Disposition == DispositionRewritten || stepRes.Disposition == DispositionEmptyKept
		res := buildStoppedResult(state, pos, stepRes.Settlements, stepRes.Notices, nil, nil)
		return &res, nil
	}
	return nil, nil
}

func executeCombineInstruction(
	ctx context.Context,
	baseObjs object.Reader,
	overlay *memOverlayReader,
	persister object.Persister,
	state *SequenceResume,
	pos int,
	ins Instruction,
	mode ExecutionMode,
	scratchCtx StrategyScratchContext,
	pStatus *PersistenceStatus,
	bStatus BatchStatus,
) (*SequenceResult, error) {
	tip := state.effectiveAppTip()
	if tip == nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, &InvalidSequenceError{
			Position: pos,
			Input:    ins.Kind.String(),
			Reason:   fmt.Sprintf("%s requires a non-unborn current tip", ins.Kind),
		})
	}
	if state.combined == nil {
		tipBound := bindRealCommitIfUnbound(tip, overlay)
		baseParents, pErr := tipBound.Parents(ctx)
		if pErr != nil {
			return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, object.AttachSourceErrorID(tip.ID(), pErr))
		}
		firstAuth, aErr := tipBound.Author(ctx)
		if aErr != nil {
			return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, object.AttachSourceErrorID(tip.ID(), aErr))
		}
		tipMsg, mErr := readCommitMessageBytes(ctx, tipBound)
		if mErr != nil {
			return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, mErr)
		}
		state.combined = &combinedChainState{
			baseParents:   baseParents,
			firstAuthor:   firstAuth,
			originalIDs:   nil,
			entries:       []SquashTemplateEntry{{Message: bytes.Clone(tipMsg)}},
			activeMessage: bytes.Clone(tipMsg),
			lastCommit:    tipBound,
			createdIdx:    -1,
		}
	}

	source := bindRealCommitIfUnbound(ins.Commit, overlay)
	parents, err := source.Parents(ctx)
	if err != nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, object.AttachSourceErrorID(source.ID(), err))
	}
	var parentTree object.Tree
	if len(parents) > 0 {
		parentTree, err = bindRealCommitIfUnbound(parents[0], overlay).Tree(ctx)
		if err != nil {
			return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, object.AttachSourceErrorID(parents[0].ID(), err))
		}
	}
	oursTree, err := bindRealCommitIfUnbound(tip, overlay).Tree(ctx)
	if err != nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, object.AttachSourceErrorID(tip.ID(), err))
	}
	theirsTree, err := source.Tree(ctx)
	if err != nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, object.AttachSourceErrorID(source.ID(), err))
	}

	srcMsg, err := readCommitMessageBytes(ctx, source)
	if err != nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, err)
	}
	subj := extractFirstLineSubject(srcMsg)
	shortSrc := formatShortCommitLabel(source.ID(), subj, state.options.Merge)
	tOpts := state.options.Merge.Tree
	if tOpts.BaseLabel == "" {
		if parentTree == nil {
			tOpts.BaseLabel = "empty tree"
		} else {
			tOpts.BaseLabel = "parent of " + shortSrc
		}
	}
	if tOpts.OursLabel == "" {
		tOpts.OursLabel = "HEAD"
	}
	if tOpts.TheirsLabel == "" {
		tOpts.TheirsLabel = shortSrc
	}

	tRes, err := executeStepTreeMerge(ctx, state.format, overlay, stepKindRebasePick, parentTree, oursTree, theirsTree, tOpts, state.options.Merge, state.options.Strategy, scratchCtx)
	if err != nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, err)
	}
	state.recordGenerated(ctx, baseObjs, overlay, tRes.Tree)

	// Compose combined message.
	finalMsg, rawAmendMsg, err := buildCombinedChainMessage(ins, srcMsg, state.combined.entries, state.combined.activeMessage, state.options.Prepare.CommentPrefix)
	if err != nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, err)
	}

	if !tRes.Clean() {
		state.preStepTip = state.currentTip
		state.stopReason = StopConflict
		insCopy := CloneInstruction(ins)
		state.pendingStep = &insCopy
		state.pendingMessage = bytes.Clone(finalMsg)
		state.pendingAuthor = state.combined.firstAuthor
		state.pendingTree = tRes.Tree
		state.pendingConflicts = slices.Clone(tRes.Conflicts)
		res := buildStoppedResult(state, pos, tRes.Settlements, tRes.Notices, tRes.Conflicts, nil)
		return &res, nil
	}

	combinedCommit, prepared, err := finishCombinedCommit(ctx, baseObjs, overlay, persister, state, pos, ins, tRes.Tree, finalMsg, rawAmendMsg, ins.Message != nil, mode, pStatus, bStatus)
	if err != nil {
		return nil, err
	}

	histKind := ReplayHistoryRebaseSquash
	if ins.Kind == InstFixup {
		histKind = ReplayHistoryRebaseFixup
	}
	hMsg := FormatReplayHistoryMessage(histKind, prepared.FinalMessage, false, state.options.Prepare.ActionOverride, state.options.Prepare.HistoryMessage)
	state.lastHistoryMessage = hMsg
	state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
		Position:       pos,
		Kind:           ins.Kind,
		SourceID:       source.ID(),
		Disposition:    DispositionRewritten,
		ResultCommitID: combinedCommit.ID(),
		ResultTreeID:   tRes.Tree.ID(),
		HistoryMessage: hMsg,
		Settlements:    tRes.Settlements,
		Notices:        tRes.Notices,
		HookReports:    prepared.HookReports,
	})
	state.cursor++
	return nil, nil
}

func skipBlankLinesBytes(msg []byte) []byte {
	pos := 0
	for pos < len(msg) {
		nl := bytes.IndexByte(msg[pos:], '\n')
		var line []byte
		var next int
		if nl >= 0 {
			line = msg[pos : pos+nl]
			next = pos + nl + 1
		} else {
			line = msg[pos:]
			next = len(msg)
		}
		if !isBlankLineBytes(line) {
			break
		}
		pos = next
	}
	return msg[pos:]
}

func combinedEntriesHaveSquash(entries []SquashTemplateEntry) bool {
	for i, e := range entries {
		if i > 0 && e.IsSquash {
			return true
		}
		if i == 0 && e.IsSquash {
			return true
		}
	}
	return false
}

func buildCombinedChainMessage(
	ins Instruction,
	srcMsg []byte,
	priorEntries []SquashTemplateEntry,
	activeMessage []byte,
	commentPrefix string,
) (finalMsg []byte, rawAmendMsg []byte, err error) {
	cp := commentPrefix
	if cp == "" {
		cp = "#"
	}
	if ins.Message != nil {
		return bytes.Clone(ins.Message), nil, nil
	}
	if ins.Kind == InstFixup && ins.FixupFlag == FixupPlain {
		return bytes.Clone(activeMessage), nil, nil
	}

	entryMsg := bytes.Clone(srcMsg)
	hasSquashInChain := ins.Kind == InstSquash || combinedEntriesHaveSquash(priorEntries)
	if hasSquashInChain {
		nextEntries := append(slices.Clone(priorEntries), SquashTemplateEntry{
			Message:    entryMsg,
			IsSquash:   ins.Kind == InstSquash,
			ReplaceAll: ins.Kind == InstFixup && ins.FixupFlag != FixupPlain,
		})
		tmpl := FormatSquashTemplateMessage(nextEntries, cp)
		cleaned, cErr := CleanMessageBytes(tmpl, CleanupStrip, cp)
		if cErr != nil {
			return nil, nil, cErr
		}
		return cleaned, nil, nil
	}

	// Pure fixup chain (no squash) with -C/-c: take the fixup commit's message,
	// discarding an `amend!...` subject paragraph and following blank lines.
	if bytes.HasPrefix(entryMsg, []byte("amend!")) {
		if bytes.HasPrefix(entryMsg, []byte("amend! ")) {
			rawAmendMsg = entryMsg
		}
		subjLen := commitSubjectLength(entryMsg)
		stripped := bytes.Clone(skipBlankLinesBytes(entryMsg[subjLen:]))
		return stripped, rawAmendMsg, nil
	}
	return entryMsg, nil, nil
}

func finishCombinedCommit(
	ctx context.Context,
	baseObjs object.Reader,
	overlay *memOverlayReader,
	persister object.Persister,
	state *SequenceResume,
	pos int,
	ins Instruction,
	mergedTree object.Tree,
	finalMsg []byte,
	rawAmendMsg []byte,
	hasMessageOverride bool,
	mode ExecutionMode,
	pStatus *PersistenceStatus,
	bStatus BatchStatus,
) (object.Commit, PreparedCommit, error) {
	if len(rawAmendMsg) > 0 && !state.options.Prepare.AllowEmptyMessage {
		if err := CheckAmendBody(rawAmendMsg, state.options.Prepare.CleanupMode, true, state.options.Prepare.AllowEmptyMessage); err != nil {
			return nil, PreparedCommit{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, err)
		}
	}

	author := state.combined.firstAuthor
	if state.options.Prepare.IgnoreDate {
		if state.options.Prepare.Clock == nil {
			return nil, PreparedCommit{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, &NoIdentityError{
				Role:   IdentityAuthor,
				Reason: "IgnoreDate requires a non-nil Clock",
			})
		}
		author.When = recordedTimeFromClock(state.options.Prepare.Clock)
	}

	committerActor := state.options.Prepare.Committer
	if state.options.Prepare.CommitterDateIsAuthorDate {
		commIdent, err := resolveActorIdentity(ctx, state.options.Prepare.Committer, IdentityCommitter, state.options.Prepare.IdentityResolver, state.options.Prepare.Clock)
		if err != nil {
			return nil, PreparedCommit{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, err)
		}
		commIdent.When = author.When
		committerActor = ActorFromIdentity(commIdent)
	}

	cp := state.options.Prepare.CommentPrefix
	if cp == "" {
		cp = "#"
	}
	prepReq := PrepareCommitRequest{
		Format:            state.format,
		Tree:              mergedTree,
		Parents:           slices.Clone(state.combined.baseParents),
		Author:            ActorFromIdentity(author),
		Committer:         committerActor,
		IdentityResolver:  state.options.Prepare.IdentityResolver,
		Clock:             state.options.Prepare.Clock,
		Message:           finalMsg,
		Provenance:        ProvenanceSquash,
		Cleanup:           state.options.Prepare.Cleanup,
		CleanupMode:       state.options.Prepare.CleanupMode,
		CommentPrefix:     cp,
		Signoff:           state.options.Prepare.Signoff,
		AllowEmpty:        true,
		AllowEmptyMessage: state.options.Prepare.AllowEmptyMessage,
		NoVerify:          true,
		Encoding:          state.options.Prepare.Encoding,
		RepairUTF8:        state.options.Prepare.RepairUTF8,
		ExtraHeaders:      slices.Clone(state.options.Prepare.ExtraHeaders),
		Signer:            state.options.Prepare.Signer,
		SignatureFormats:  slices.Clone(state.options.Prepare.SignatureFormats),
		Hooks:             state.options.Prepare.Hooks,
		ProgramPermission: state.options.Prepare.ProgramPermission,
		Events:            state.options.Prepare.Events,
	}
	prepared, err := PrepareCommit(ctx, overlay, prepReq)
	if err != nil {
		return nil, PreparedCommit{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, err)
	}

	state.recordGenerated(ctx, baseObjs, overlay, prepared.Commit)
	if mode == ModePersisting {
		if pErr := state.persistObject(ctx, baseObjs, persister, prepared.Commit); pErr != nil {
			return nil, PreparedCommit{}, wrapSeqErr(pos, SeqPhasePersist, state.completedSteps, state.GeneratedObjects(), PersistenceFailed, state.persistedObjects, bStatus, nil, pErr)
		}
		*pStatus = PersistenceCompleted
	}

	state.currentTip = prepared.Commit
	if state.combined.createdIdx >= 0 && state.combined.createdIdx < len(state.createdCommits) {
		state.createdCommits[state.combined.createdIdx] = prepared.Commit
	} else {
		state.combined.createdIdx = len(state.createdCommits)
		state.createdCommits = append(state.createdCommits, prepared.Commit)
	}

	hadPriorSquash := combinedEntriesHaveSquash(state.combined.entries)
	if hasMessageOverride {
		for i := range state.combined.entries {
			state.combined.entries[i].SkipPlain = true
			state.combined.entries[i].IsSquash = false
			state.combined.entries[i].ReplaceAll = false
		}
		state.combined.entries = append(state.combined.entries, SquashTemplateEntry{
			Message:    bytes.Clone(prepared.FinalMessage),
			IsSquash:   ins.Kind == InstSquash || hadPriorSquash,
			ReplaceAll: ins.Kind == InstFixup && ins.FixupFlag != FixupPlain,
		})
		if ins.Commit != nil {
			state.combined.originalIDs = append(state.combined.originalIDs, ins.Commit.ID())
		}
	} else if ins.Commit != nil {
		srcCommitBound := bindRealCommitIfUnbound(ins.Commit, overlay)
		srcMsg, mErr := readCommitMessageBytes(ctx, srcCommitBound)
		if mErr != nil {
			return nil, PreparedCommit{}, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, mErr)
		}
		state.combined.entries = append(state.combined.entries, SquashTemplateEntry{
			Message:    srcMsg,
			IsSquash:   ins.Kind == InstSquash,
			ReplaceAll: ins.Kind == InstFixup && ins.FixupFlag != FixupPlain,
			SkipPlain:  ins.Kind == InstFixup && ins.FixupFlag == FixupPlain,
		})
		state.combined.originalIDs = append(state.combined.originalIDs, ins.Commit.ID())
	}
	state.combined.activeMessage = bytes.Clone(prepared.FinalMessage)
	state.combined.lastCommit = prepared.Commit

	updateCombinedReplacements(state, prepared.ID())
	return prepared.Commit, prepared, nil
}

func updateCombinedReplacements(state *SequenceResume, combinedID object.ID) {
	combinedSet := make(map[object.ID]bool, len(state.combined.originalIDs))
	for _, oid := range state.combined.originalIDs {
		combinedSet[oid] = true
	}
	seenOrig := make(map[object.ID]bool)
	for i := range state.replacements {
		if combinedSet[state.replacements[i].OriginalID] {
			state.replacements[i].Kind = ReplacementCombined
			state.replacements[i].ReplacementID = combinedID
			state.replacements[i].SurvivingTip = combinedID
			seenOrig[state.replacements[i].OriginalID] = true
		}
	}
	for _, oid := range state.combined.originalIDs {
		if !seenOrig[oid] {
			state.replacements = append(state.replacements, ReplacementRecord{
				OriginalID:    oid,
				Kind:          ReplacementCombined,
				ReplacementID: combinedID,
				SurvivingTip:  combinedID,
			})
		}
	}
}

func executeMergeInstruction(
	ctx context.Context,
	baseObjs object.Reader,
	overlay *memOverlayReader,
	persister object.Persister,
	state *SequenceResume,
	pos int,
	ins Instruction,
	mode ExecutionMode,
	scratchCtx StrategyScratchContext,
	pStatus *PersistenceStatus,
	bStatus BatchStatus,
) (*SequenceResult, error) {
	targets := make([]object.Commit, 0, len(ins.MergeTargets))
	targetLabels := make([]string, 0, len(ins.MergeTargets))
	for _, mt := range ins.MergeTargets {
		if mt.Label != "" {
			c, ok := state.labels[mt.Label]
			if !ok || c == nil {
				return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, &InvalidSequenceError{
					Position: pos,
					Input:    mt.Label,
					Reason:   fmt.Sprintf("merge references undefined label %q", mt.Label),
				})
			}
			targets = append(targets, c)
			targetLabels = append(targetLabels, mt.Label)
		} else {
			c := bindRealCommitIfUnbound(mt.Commit, overlay)
			targets = append(targets, c)
			targetLabels = append(targetLabels, formatSoleBaseLabel(c.ID(), state.options.Merge))
		}
	}

	appTip := state.effectiveAppTip()
	wasUnborn := appTip == nil
	// adopt first resolved target when current tip is unborn!
	if appTip == nil {
		if len(targets) == 1 {
			state.currentTip = targets[0]
			if ins.Commit != nil {
				state.replacements = append(state.replacements, ReplacementRecord{
					OriginalID:    ins.Commit.ID(),
					Kind:          ReplacementReused,
					ReplacementID: targets[0].ID(),
					SurvivingTip:  targets[0].ID(),
				})
			}
			state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
				Position:       pos,
				Kind:           InstMerge,
				SourceID:       commitIDOrZero(ins.Commit),
				Disposition:    DispositionReused,
				ResultCommitID: targets[0].ID(),
			})
			state.cursor++
			return nil, nil
		}
		appTip = targets[0]
		targets = targets[1:]
		targetLabels = targetLabels[1:]
	}

	// Evaluate merge reuse eligibility.
	if state.options.AllowReuse && !state.options.ForceRebase &&
		ins.MergeFlag == FlagReuseCommit && ins.Commit != nil && ins.Message == nil &&
		canReuseMergeCommit(ctx, overlay, ins.Commit, appTip, targets, state.options.Prepare) {
		origMerge := bindRealCommitIfUnbound(ins.Commit, overlay)
		origMsg, mErr := readCommitMessageBytes(ctx, origMerge)
		if mErr != nil {
			return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, mErr)
		}
		state.currentTip = origMerge
		hMsg := FormatReplayHistoryMessage(ReplayHistoryRebaseMerge, origMsg, false, state.options.Prepare.ActionOverride, state.options.Prepare.HistoryMessage)
		state.lastHistoryMessage = hMsg
		state.replacements = append(state.replacements, ReplacementRecord{
			OriginalID:    origMerge.ID(),
			Kind:          ReplacementReused,
			ReplacementID: origMerge.ID(),
			SurvivingTip:  origMerge.ID(),
		})
		state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
			Position:       pos,
			Kind:           InstMerge,
			SourceID:       origMerge.ID(),
			Disposition:    DispositionReused,
			ResultCommitID: origMerge.ID(),
			HistoryMessage: hMsg,
		})
		state.cursor++
		return nil, nil
	}

	// Reduce redundant ancestor and duplicate merge heads.
	reducedTargets, reducedLabels, rErr := reduceMergeHeadsAgainstTip(ctx, overlay, appTip, targets, targetLabels)
	if rErr != nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, rErr)
	}
	if len(reducedTargets) == 0 {
		// All remaining merge heads are already ancestors of appTip!
		state.currentTip = appTip
		disp := DispositionEmptyDropped
		if wasUnborn {
			disp = DispositionReused
		}
		if ins.Commit != nil {
			if wasUnborn && ins.Commit.ID() == appTip.ID() {
				state.replacements = append(state.replacements, ReplacementRecord{
					OriginalID:    ins.Commit.ID(),
					Kind:          ReplacementReused,
					ReplacementID: appTip.ID(),
					SurvivingTip:  appTip.ID(),
				})
			} else {
				state.replacements = append(state.replacements, ReplacementRecord{
					OriginalID:   ins.Commit.ID(),
					Kind:         ReplacementNewlyEmpty,
					SurvivingTip: appTip.ID(),
				})
			}
		}
		appTreeID := object.ID{}
		if appTree, tErr := bindRealCommitIfUnbound(appTip, overlay).Tree(ctx); tErr == nil && appTree != nil {
			appTreeID = appTree.ID()
		}
		state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
			Position:       pos,
			Kind:           InstMerge,
			SourceID:       commitIDOrZero(ins.Commit),
			Disposition:    disp,
			ResultCommitID: appTip.ID(),
			ResultTreeID:   appTreeID,
		})
		state.cursor++
		return nil, nil
	}

	// Select merge strategy.
	strat := state.options.Strategy
	if strat == nil {
		strat = OrtStrategy(StrategyNameOrt)
	}
	if len(targets) > 1 && state.options.Merge.StrategyOverrides.IsZero() &&
		(strat.Name() == StrategyNameOrt || strat.Name() == StrategyNameRecursive) {
		strat = OctopusStrategy()
	}

	mOpts := state.options.Merge
	if mOpts.Tree.OursLabel == "" {
		mOpts.Tree.OursLabel = "HEAD"
	}
	if len(reducedLabels) > 0 && mOpts.Tree.TheirsLabel == "" {
		mOpts.Tree.TheirsLabel = reducedLabels[0]
	}

	sRes, _, err := RunStrategies(ctx, overlay, []Strategy{strat}, StrategyRequest{
		Ours:           appTip,
		Heads:          reducedTargets,
		HeadLabels:     reducedLabels,
		Options:        mOpts,
		ScratchContext: scratchCtx,
	})
	if err != nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, err)
	}
	state.recordGenerated(ctx, baseObjs, overlay, sRes.Tree)

	// Assemble merge commit message & author.
	var msgBytes []byte
	prov := ProvenanceMerge
	var srcCommitID object.ID
	var authorPtr *Actor

	if ins.Commit != nil {
		origC := bindRealCommitIfUnbound(ins.Commit, overlay)
		origAuth, aErr := origC.Author(ctx)
		if aErr != nil {
			return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, object.AttachSourceErrorID(origC.ID(), aErr))
		}
		if state.options.Prepare.IgnoreDate {
			if state.options.Prepare.Clock == nil {
				return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, &NoIdentityError{
					Role:   IdentityAuthor,
					Reason: "IgnoreDate requires a non-nil Clock",
				})
			}
			origAuth.When = recordedTimeFromClock(state.options.Prepare.Clock)
		}
		authorPtr = ActorFromIdentity(origAuth)
		if ins.Message == nil {
			origMsg, mErr := readCommitMessageBytes(ctx, origC)
			if mErr != nil {
				return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, mErr)
			}
			msgBytes = origMsg
			prov = ProvenanceCommit
			srcCommitID = origC.ID()
		}
	}
	if state.options.Prepare.Author != nil {
		authorPtr = state.options.Prepare.Author
	}
	if ins.Message != nil {
		msgBytes = bytes.Clone(ins.Message)
		prov = ProvenanceMessage
	} else if msgBytes == nil {
		if ins.Subject != "" {
			msgBytes = []byte(ins.Subject + "\n")
		} else if len(targetLabels) == 1 {
			msgBytes = []byte(fmt.Sprintf("Merge branch '%s'\n", targetLabels[0]))
		} else {
			msgBytes = []byte(fmt.Sprintf("Merge branches '%s'\n", strings.Join(targetLabels, " ")))
		}
	}

	if sRes.Status != StrategyClean || !sRes.Clean() {
		state.preStepTip = state.currentTip
		state.stopReason = StopConflict
		insCopy := CloneInstruction(ins)
		state.pendingStep = &insCopy
		state.pendingMessage = bytes.Clone(msgBytes)
		if aIdent, aErr := resolveActorIdentity(ctx, authorPtr, IdentityAuthor, state.options.Prepare.IdentityResolver, state.options.Prepare.Clock); aErr == nil {
			state.pendingAuthor = aIdent
		}
		state.pendingTree = sRes.Tree
		state.pendingConflicts = slices.Clone(sRes.Conflicts)
		res := buildStoppedResult(state, pos, sRes.Settlements, sRes.Notices, sRes.Conflicts, nil)
		return &res, nil
	}

	parents := make([]object.Commit, 0, 1+len(reducedTargets))
	parents = append(parents, appTip)
	parents = append(parents, reducedTargets...)

	// run pre-commit & commit-msg on `merge -c` or explicit replacement message!
	noVerify := ins.MergeFlag != FlagEditCommit && ins.Message == nil

	committerActor := state.options.Prepare.Committer
	if state.options.Prepare.CommitterDateIsAuthorDate {
		aIdent, aErr := resolveActorIdentity(ctx, authorPtr, IdentityAuthor, state.options.Prepare.IdentityResolver, state.options.Prepare.Clock)
		if aErr != nil {
			return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, aErr)
		}
		authorPtr = ActorFromIdentity(aIdent)
		commIdent, cErr := resolveActorIdentity(ctx, state.options.Prepare.Committer, IdentityCommitter, state.options.Prepare.IdentityResolver, state.options.Prepare.Clock)
		if cErr != nil {
			return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, cErr)
		}
		commIdent.When = aIdent.When
		committerActor = ActorFromIdentity(commIdent)
	}

	cp := state.options.Prepare.CommentPrefix
	if cp == "" {
		cp = "#"
	}
	prepared, err := PrepareCommit(ctx, overlay, PrepareCommitRequest{
		Format:            state.format,
		Tree:              sRes.Tree,
		Parents:           parents,
		Author:            authorPtr,
		Committer:         committerActor,
		IdentityResolver:  state.options.Prepare.IdentityResolver,
		Clock:             state.options.Prepare.Clock,
		Message:           msgBytes,
		Provenance:        prov,
		SourceCommitID:    srcCommitID,
		Cleanup:           state.options.Prepare.Cleanup,
		CleanupMode:       state.options.Prepare.CleanupMode,
		CommentPrefix:     cp,
		Signoff:           state.options.Prepare.Signoff,
		AllowEmpty:        true,
		AllowEmptyMessage: state.options.Prepare.AllowEmptyMessage,
		NoVerify:          noVerify,
		Encoding:          state.options.Prepare.Encoding,
		RepairUTF8:        state.options.Prepare.RepairUTF8,
		ExtraHeaders:      slices.Clone(state.options.Prepare.ExtraHeaders),
		Signer:            state.options.Prepare.Signer,
		SignatureFormats:  slices.Clone(state.options.Prepare.SignatureFormats),
		Hooks:             state.options.Prepare.Hooks,
		ProgramPermission: state.options.Prepare.ProgramPermission,
		Events:            state.options.Prepare.Events,
	})
	if err != nil {
		return nil, wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), *pStatus, state.persistedObjects, bStatus, nil, err)
	}

	state.recordGenerated(ctx, baseObjs, overlay, prepared.Commit)
	if mode == ModePersisting {
		if pErr := state.persistObject(ctx, baseObjs, persister, prepared.Commit); pErr != nil {
			return nil, wrapSeqErr(pos, SeqPhasePersist, state.completedSteps, state.GeneratedObjects(), PersistenceFailed, state.persistedObjects, bStatus, nil, pErr)
		}
		*pStatus = PersistenceCompleted
	}
	state.currentTip = prepared.Commit
	createdIdx := len(state.createdCommits)
	state.createdCommits = append(state.createdCommits, prepared.Commit)
	if ins.Commit != nil {
		state.replacements = append(state.replacements, ReplacementRecord{
			OriginalID:    ins.Commit.ID(),
			Kind:          ReplacementRewritten,
			ReplacementID: prepared.ID(),
			SurvivingTip:  prepared.ID(),
		})
	}
	state.combined = &combinedChainState{
		baseParents: parents,
		firstAuthor: prepared.Author,
		originalIDs: func() []object.ID {
			if ins.Commit != nil {
				return []object.ID{ins.Commit.ID()}
			}
			return nil
		}(),
		entries:       []SquashTemplateEntry{{Message: bytes.Clone(prepared.FinalMessage)}},
		activeMessage: bytes.Clone(prepared.FinalMessage),
		lastCommit:    prepared.Commit,
		createdIdx:    createdIdx,
	}

	hMsg := FormatReplayHistoryMessage(ReplayHistoryRebaseMerge, prepared.FinalMessage, false, state.options.Prepare.ActionOverride, state.options.Prepare.HistoryMessage)
	state.lastHistoryMessage = hMsg
	state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
		Position:       pos,
		Kind:           InstMerge,
		SourceID:       commitIDOrZero(ins.Commit),
		Disposition:    DispositionRewritten,
		ResultCommitID: prepared.ID(),
		ResultTreeID:   sRes.Tree.ID(),
		HistoryMessage: hMsg,
		Settlements:    sRes.Settlements,
		Notices:        sRes.Notices,
		HookReports:    prepared.HookReports,
	})
	state.cursor++
	return nil, nil
}

func isCommitAncestor(ctx context.Context, objs object.Reader, ancestor, descendant object.Commit) (bool, error) {
	if ancestor.ID() == descendant.ID() {
		return true, nil
	}
	mb, err := revision.MergeBases(ctx, bindRealCommitIfUnbound(ancestor, objs), bindRealCommitIfUnbound(descendant, objs))
	if err != nil {
		return false, err
	}
	for _, b := range mb.Bases {
		if b.ID() == ancestor.ID() {
			return true, nil
		}
	}
	return false, nil
}

func reduceMergeHeadsAgainstTip(
	ctx context.Context,
	objs object.Reader,
	appTip object.Commit,
	targets []object.Commit,
	labels []string,
) ([]object.Commit, []string, error) {
	seen := make(map[object.ID]bool, 1+len(targets))
	if appTip != nil {
		seen[appTip.ID()] = true
	}
	dedupTargets := make([]object.Commit, 0, len(targets))
	dedupLabels := make([]string, 0, len(labels))
	for i, tc := range targets {
		if tc == nil || seen[tc.ID()] {
			continue
		}
		seen[tc.ID()] = true
		dedupTargets = append(dedupTargets, tc)
		var lbl string
		if i < len(labels) {
			lbl = labels[i]
		}
		dedupLabels = append(dedupLabels, lbl)
	}

	reducedTargets := make([]object.Commit, 0, len(dedupTargets))
	reducedLabels := make([]string, 0, len(dedupLabels))
	for i, cand := range dedupTargets {
		if appTip != nil {
			anc, err := isCommitAncestor(ctx, objs, cand, appTip)
			if err != nil {
				return nil, nil, err
			}
			if anc {
				continue
			}
		}
		subsumed := false
		for j, other := range dedupTargets {
			if i == j {
				continue
			}
			anc, err := isCommitAncestor(ctx, objs, cand, other)
			if err != nil {
				return nil, nil, err
			}
			if anc {
				subsumed = true
				break
			}
		}
		if !subsumed {
			reducedTargets = append(reducedTargets, cand)
			reducedLabels = append(reducedLabels, dedupLabels[i])
		}
	}
	return reducedTargets, reducedLabels, nil
}

func canReuseMergeCommit(
	ctx context.Context,
	objs object.Reader,
	origMerge object.Commit,
	appTip object.Commit,
	targets []object.Commit,
	prep ReplayCommitOptions,
) bool {
	if prep.Signoff || prep.RecordOrigin || prep.IgnoreDate || prep.CommitterDateIsAuthorDate ||
		prep.Author != nil || prep.Signer != nil || len(prep.ExtraHeaders) > 0 {
		return false
	}
	parents, err := bindRealCommitIfUnbound(origMerge, objs).Parents(ctx)
	if err != nil || len(parents) != 1+len(targets) {
		return false
	}
	if parents[0].ID() != appTip.ID() {
		return false
	}
	for i, tc := range targets {
		if parents[i+1].ID() != tc.ID() {
			return false
		}
	}
	return true
}

func completePendingStoppedStep(
	ctx context.Context,
	baseObjs object.Reader,
	overlay *memOverlayReader,
	persister object.Persister,
	state *SequenceResume,
	req ContinueSequenceRequest,
	bStatus BatchStatus,
) error {
	pStatus := PersistenceNotSelected
	if req.Mode == ModePersisting {
		pStatus = PersistenceNotReached
		if len(state.persistedObjects) > 0 {
			pStatus = PersistenceCompleted
		}
	}
	pos := state.cursor
	if req.ReplacementCommit == nil && req.ResolvedTree == nil {
		return wrapSeqErr(pos, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, &InvalidSequenceError{
			Position: pos,
			Input:    "ContinueSequenceRequest",
			Reason:   "continuing a stopped step requires either ResolvedTree or ReplacementCommit",
		})
	}

	var srcID object.ID
	var ins Instruction
	if state.pendingStep != nil {
		ins = *state.pendingStep
		if ins.Commit != nil {
			srcID = ins.Commit.ID()
		}
	}

	if req.ReplacementCommit != nil {
		repCommit := bindRealCommitIfUnbound(req.ReplacementCommit, overlay)
		cMsg, mErr := readCommitMessageBytes(ctx, repCommit)
		if mErr != nil {
			return wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, mErr)
		}
		var repTreeID object.ID
		if repTree, tErr := repCommit.Tree(ctx); tErr == nil && repTree != nil {
			repTreeID = repTree.ID()
		}
		state.recordGenerated(ctx, baseObjs, overlay, repCommit)
		if req.Mode == ModePersisting {
			if pErr := state.persistObject(ctx, baseObjs, persister, repCommit); pErr != nil {
				return wrapSeqErr(pos, SeqPhasePersist, state.completedSteps, state.GeneratedObjects(), PersistenceFailed, state.persistedObjects, bStatus, nil, pErr)
			}
		}
		state.currentTip = repCommit
		if (ins.Kind == InstSquash || ins.Kind == InstFixup) && state.combined != nil {
			if state.combined.createdIdx >= 0 && state.combined.createdIdx < len(state.createdCommits) {
				state.createdCommits[state.combined.createdIdx] = repCommit
			} else {
				state.combined.createdIdx = len(state.createdCommits)
				state.createdCommits = append(state.createdCommits, repCommit)
			}
			hadPriorSquash := combinedEntriesHaveSquash(state.combined.entries)
			for i := range state.combined.entries {
				state.combined.entries[i].SkipPlain = true
				state.combined.entries[i].IsSquash = false
				state.combined.entries[i].ReplaceAll = false
			}
			state.combined.entries = append(state.combined.entries, SquashTemplateEntry{
				Message:    bytes.Clone(cMsg),
				IsSquash:   ins.Kind == InstSquash || hadPriorSquash,
				ReplaceAll: ins.Kind == InstFixup && ins.FixupFlag != FixupPlain,
			})
			if srcID.IsSet() {
				state.combined.originalIDs = append(state.combined.originalIDs, srcID)
			}
			state.combined.activeMessage = bytes.Clone(cMsg)
			state.combined.lastCommit = repCommit
			updateCombinedReplacements(state, repCommit.ID())
		} else {
			createdIdx := len(state.createdCommits)
			state.createdCommits = append(state.createdCommits, repCommit)
			if srcID.IsSet() {
				state.replacements = append(state.replacements, ReplacementRecord{
					OriginalID:    srcID,
					Kind:          ReplacementRewritten,
					ReplacementID: repCommit.ID(),
					SurvivingTip:  repCommit.ID(),
				})
			}
			if state.kind == SequenceRebase && ins.Kind != InstEdit {
				repParents, _ := repCommit.Parents(ctx)
				repAuth, _ := repCommit.Author(ctx)
				state.combined = &combinedChainState{
					baseParents: repParents,
					firstAuthor: repAuth,
					originalIDs: func() []object.ID {
						if srcID.IsSet() {
							return []object.ID{srcID}
						}
						return nil
					}(),
					entries:       []SquashTemplateEntry{{Message: bytes.Clone(cMsg)}},
					activeMessage: bytes.Clone(cMsg),
					lastCommit:    repCommit,
					createdIdx:    createdIdx,
				}
			}
		}
		hKind := ReplayHistoryRebaseContinue
		switch state.kind {
		case SequenceCherryPick:
			hKind = ReplayHistoryCherryPick
		case SequenceRevert:
			hKind = ReplayHistoryRevert
		case SequenceAM:
			hKind = ReplayHistoryAM
		}
		hMsg := FormatReplayHistoryMessage(hKind, cMsg, false, state.options.Prepare.ActionOverride, state.options.Prepare.HistoryMessage)
		state.lastHistoryMessage = hMsg
		state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
			Position:       pos,
			Kind:           ins.Kind,
			SourceID:       srcID,
			Disposition:    DispositionRewritten,
			ResultCommitID: repCommit.ID(),
			ResultTreeID:   repTreeID,
			HistoryMessage: hMsg,
		})
		state.cursor++
		state.clearStopFields()
		return nil
	}

	// Validate ResolvedTree through the in-memory overlay and ensure an
	// unchanged continuation tree is not silently accepted without explicit
	// empty-commit permission or skip.
	if object.BoundReader(req.ResolvedTree) != nil {
		if _, err := overlay.Object(ctx, req.ResolvedTree.ID()); err != nil {
			return wrapSeqErr(pos, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, object.AttachSourceErrorID(req.ResolvedTree.ID(), err))
		}
	}
	state.recordGenerated(ctx, baseObjs, overlay, req.ResolvedTree)

	emptyTree, err := object.NewTree(ctx, state.format, nil)
	if err != nil {
		return wrapSeqErr(pos, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
	}
	preAppTip := state.preStepTip
	if preAppTip != nil && state.syntheticOntoCommit != nil && preAppTip.ID() == state.syntheticOntoCommit.ID() {
		preAppTip = nil
	}
	preTreeID := emptyTree.ID()
	if preAppTip != nil {
		pt, ptErr := bindRealCommitIfUnbound(preAppTip, overlay).Tree(ctx)
		if ptErr != nil {
			return wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, object.AttachSourceErrorID(preAppTip.ID(), ptErr))
		}
		preTreeID = pt.ID()
	}

	if req.ResolvedTree.ID() == preTreeID && !req.AllowEmpty {
		return wrapSeqErr(pos, SeqPhaseValidate, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, &EmptyContinuationRefusedError{
			Position:  pos,
			SourceID:  srcID,
			PreStepID: preTreeID,
		})
	}

	msgBytes := state.pendingMessage
	if req.Message != nil {
		msgBytes = bytes.Clone(req.Message)
	}

	// If continuing a stopped squash/fixup step, finish via finishCombinedCommit!
	if (ins.Kind == InstSquash || ins.Kind == InstFixup) && state.combined != nil {
		var rawAmendMsg []byte
		if req.Message == nil && ins.Message == nil && ins.Kind == InstFixup && ins.FixupFlag != FixupPlain && ins.Commit != nil {
			if srcMsg, mErr := readCommitMessageBytes(ctx, bindRealCommitIfUnbound(ins.Commit, overlay)); mErr == nil && bytes.HasPrefix(srcMsg, []byte("amend! ")) {
				rawAmendMsg = srcMsg
			}
		}
		combinedCommit, prepared, fErr := finishCombinedCommit(ctx, baseObjs, overlay, persister, state, pos, ins, req.ResolvedTree, msgBytes, rawAmendMsg, req.Message != nil || ins.Message != nil, req.Mode, &pStatus, bStatus)
		if fErr != nil {
			return fErr
		}
		hMsg := FormatReplayHistoryMessage(ReplayHistoryRebaseContinue, prepared.FinalMessage, false, state.options.Prepare.ActionOverride, state.options.Prepare.HistoryMessage)
		state.lastHistoryMessage = hMsg
		state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
			Position:       pos,
			Kind:           ins.Kind,
			SourceID:       srcID,
			Disposition:    DispositionRewritten,
			ResultCommitID: combinedCommit.ID(),
			ResultTreeID:   req.ResolvedTree.ID(),
			HistoryMessage: hMsg,
			HookReports:    prepared.HookReports,
		})
		state.cursor++
		state.clearStopFields()
		return nil
	}

	var parents []object.Commit
	if ins.Kind == InstMerge {
		rawTargets := make([]object.Commit, 0, len(ins.MergeTargets))
		rawLabels := make([]string, 0, len(ins.MergeTargets))
		for _, mt := range ins.MergeTargets {
			var tc object.Commit
			var lbl string
			if mt.Label != "" {
				tc = state.labels[mt.Label]
				lbl = mt.Label
			} else if mt.Commit != nil {
				tc = bindRealCommitIfUnbound(mt.Commit, overlay)
				lbl = formatSoleBaseLabel(tc.ID(), state.options.Merge)
			}
			if tc != nil {
				rawTargets = append(rawTargets, tc)
				rawLabels = append(rawLabels, lbl)
			}
		}
		firstParent := preAppTip
		remTargets := rawTargets
		remLabels := rawLabels
		if firstParent == nil && len(rawTargets) > 0 {
			firstParent = rawTargets[0]
			remTargets = rawTargets[1:]
			remLabels = rawLabels[1:]
		}
		reducedTargets, _, rErr := reduceMergeHeadsAgainstTip(ctx, overlay, firstParent, remTargets, remLabels)
		if rErr != nil {
			return wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, rErr)
		}
		if firstParent != nil {
			parents = append(parents, firstParent)
		}
		parents = append(parents, reducedTargets...)
	} else if preAppTip != nil {
		parents = []object.Commit{preAppTip}
	}

	var authorPtr *Actor
	if req.Author != nil {
		authorPtr = cloneActor(req.Author)
		if state.kind == SequenceAM && strings.TrimSpace(authorPtr.Name) == "" && strings.TrimSpace(authorPtr.Email) != "" {
			authorPtr.Name = authorPtr.Email
		}
		if authorPtr.When == nil && state.options.Prepare.Clock == nil {
			if state.pendingAuthor.When != (object.RecordedTime{}) {
				w := state.pendingAuthor.When
				authorPtr.When = &w
			} else if state.options.Prepare.Committer != nil && state.options.Prepare.Committer.When != nil {
				w := *state.options.Prepare.Committer.When
				authorPtr.When = &w
			}
		}
	} else if state.pendingAuthor.Name != "" || state.pendingAuthor.Email != "" {
		authorPtr = ActorFromIdentity(state.pendingAuthor)
	} else if state.options.Prepare.Author != nil {
		authorPtr = cloneActor(state.options.Prepare.Author)
	}
	if state.options.Prepare.IgnoreDate {
		if state.options.Prepare.Clock == nil {
			return wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, &NoIdentityError{
				Role:   IdentityAuthor,
				Reason: "IgnoreDate requires a non-nil Clock",
			})
		}
		aIdent, aErr := resolveActorIdentity(ctx, authorPtr, IdentityAuthor, state.options.Prepare.IdentityResolver, state.options.Prepare.Clock)
		if aErr != nil {
			return wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, aErr)
		}
		now := state.options.Prepare.Clock.Now()
		_, zSec := now.Zone()
		aIdent.When = object.RecordedTime{Seconds: now.Unix(), OffsetMinutes: int16(zSec / 60)}
		authorPtr = ActorFromIdentity(aIdent)
	}
	committerActor := state.options.Prepare.Committer
	if state.options.Prepare.CommitterDateIsAuthorDate {
		aIdent, aErr := resolveActorIdentity(ctx, authorPtr, IdentityAuthor, state.options.Prepare.IdentityResolver, state.options.Prepare.Clock)
		if aErr != nil {
			return wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, aErr)
		}
		authorPtr = ActorFromIdentity(aIdent)
		commIdent, cErr := resolveActorIdentity(ctx, state.options.Prepare.Committer, IdentityCommitter, state.options.Prepare.IdentityResolver, state.options.Prepare.Clock)
		if cErr != nil {
			return wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, cErr)
		}
		commIdent.When = aIdent.When
		committerActor = ActorFromIdentity(commIdent)
	}

	noVerify := state.kind == SequenceAM || (req.Message == nil && ins.Kind != InstReword && !(ins.Kind == InstMerge && ins.MergeFlag == FlagEditCommit))
	cleanupMode := state.options.Prepare.CleanupMode
	if state.kind == SequenceAM && req.Message != nil && cleanupMode == CleanupVerbatim {
		cleanupMode = CleanupWhitespace
	}
	cp := state.options.Prepare.CommentPrefix
	if cp == "" {
		cp = "#"
	}
	prepared, err := PrepareCommit(ctx, overlay, PrepareCommitRequest{
		Format:            state.format,
		Tree:              req.ResolvedTree,
		Parents:           parents,
		Author:            authorPtr,
		Committer:         committerActor,
		IdentityResolver:  state.options.Prepare.IdentityResolver,
		Clock:             state.options.Prepare.Clock,
		Message:           msgBytes,
		Provenance:        ProvenanceCommit,
		SourceCommitID:    srcID,
		Cleanup:           state.options.Prepare.Cleanup,
		CleanupMode:       cleanupMode,
		CommentPrefix:     cp,
		Signoff:           state.options.Prepare.Signoff,
		AllowEmpty:        req.AllowEmpty || req.ResolvedTree.ID() == preTreeID,
		AllowEmptyMessage: state.options.Prepare.AllowEmptyMessage,
		NoVerify:          noVerify,
		Encoding:          state.options.Prepare.Encoding,
		RepairUTF8:        state.options.Prepare.RepairUTF8,
		ExtraHeaders:      slices.Clone(state.options.Prepare.ExtraHeaders),
		Signer:            state.options.Prepare.Signer,
		SignatureFormats:  slices.Clone(state.options.Prepare.SignatureFormats),
		Hooks:             state.options.Prepare.Hooks,
		ProgramPermission: state.options.Prepare.ProgramPermission,
		Events:            state.options.Prepare.Events,
	})
	if err != nil {
		return wrapSeqErr(pos, SeqPhaseStep, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, bStatus, nil, err)
	}
	state.recordGenerated(ctx, baseObjs, overlay, prepared.Commit)
	if req.Mode == ModePersisting {
		if pErr := state.persistObject(ctx, baseObjs, persister, prepared.Commit); pErr != nil {
			return wrapSeqErr(pos, SeqPhasePersist, state.completedSteps, state.GeneratedObjects(), PersistenceFailed, state.persistedObjects, bStatus, nil, pErr)
		}
	}
	state.currentTip = prepared.Commit
	createdIdx := len(state.createdCommits)
	state.createdCommits = append(state.createdCommits, prepared.Commit)
	disp := DispositionRewritten
	if req.ResolvedTree.ID() == preTreeID {
		disp = DispositionEmptyKept
	}
	if srcID.IsSet() {
		state.replacements = append(state.replacements, ReplacementRecord{
			OriginalID:    srcID,
			Kind:          ReplacementRewritten,
			ReplacementID: prepared.ID(),
			SurvivingTip:  prepared.ID(),
		})
	}
	if state.kind == SequenceRebase && ins.Kind != InstEdit {
		state.combined = &combinedChainState{
			baseParents: parents,
			firstAuthor: prepared.Author,
			originalIDs: func() []object.ID {
				if srcID.IsSet() {
					return []object.ID{srcID}
				}
				return nil
			}(),
			entries:       []SquashTemplateEntry{{Message: bytes.Clone(prepared.FinalMessage)}},
			activeMessage: bytes.Clone(prepared.FinalMessage),
			lastCommit:    prepared.Commit,
			createdIdx:    createdIdx,
		}
	}

	hKind := ReplayHistoryRebaseContinue
	switch state.kind {
	case SequenceCherryPick:
		hKind = ReplayHistoryCherryPick
	case SequenceRevert:
		hKind = ReplayHistoryRevert
	case SequenceAM:
		hKind = ReplayHistoryAM
	}
	hMsg := FormatReplayHistoryMessage(hKind, prepared.FinalMessage, false, state.options.Prepare.ActionOverride, state.options.Prepare.HistoryMessage)
	state.lastHistoryMessage = hMsg
	state.completedSteps = append(state.completedSteps, SequenceStepOutcome{
		Position:       pos,
		Kind:           ins.Kind,
		SourceID:       srcID,
		Disposition:    disp,
		ResultCommitID: prepared.ID(),
		ResultTreeID:   req.ResolvedTree.ID(),
		HistoryMessage: hMsg,
		HookReports:    prepared.HookReports,
	})
	state.cursor++
	state.clearStopFields()
	return nil
}

func finalizeCompletedSequence(
	ctx context.Context,
	baseObjs object.Reader,
	persister object.Persister,
	refUpdater reference.Updater,
	state *SequenceResume,
	mode ExecutionMode,
) (SequenceResult, error) {
	finalTip := state.effectiveAppTip()
	if finalTip == nil && state.currentTip != nil && state.syntheticOntoCommit == nil {
		finalTip = state.currentTip
	}

	// Build collected reference intents.
	var intents []SequenceRefIntent
	if state.branchBinding != nil && finalTip != nil {
		var bMsg string
		var headMsg string
		hasHeadMsg := false
		if state.kind == SequenceRebase {
			var ontoID object.ID
			if state.onto != nil {
				ontoID = state.onto.ID()
			}
			b, h := FormatRebaseFinishHistoryMessages(
				state.branchBinding.Ref.String(),
				ontoID,
				state.options.Prepare.ActionOverride,
				state.options.Prepare.HistoryMessage,
			)
			bMsg = b
			headMsg = h
			hasHeadMsg = true
		} else {
			bMsg = state.lastHistoryMessage
			if bMsg == "" {
				fMsg, _ := readCommitMessageBytes(ctx, bindRealCommitIfUnbound(finalTip, state.makeOverlayReader(baseObjs)))
				rk := ReplayHistoryCherryPick
				switch state.kind {
				case SequenceRevert:
					rk = ReplayHistoryRevert
				case SequenceAM:
					rk = ReplayHistoryAM
				}
				bMsg = FormatReplayHistoryMessage(rk, fMsg, false, state.options.Prepare.ActionOverride, state.options.Prepare.HistoryMessage)
			}
		}
		intents = append(intents, SequenceRefIntent{
			Ref:              state.branchBinding.Ref,
			Old:              state.branchResolvedExp,
			NewID:            finalTip.ID(),
			Executed:         true,
			Message:          bMsg,
			SymrefMessage:    headMsg,
			HasSymrefMessage: hasHeadMsg,
		})
	}
	if (state.kind == SequenceRebase || state.kind == SequenceAM) && state.origHeadBinding != nil && state.originalTipID.IsSet() {
		intents = append(intents, SequenceRefIntent{
			Ref:      state.origHeadBinding.Ref,
			Old:      state.origHeadResolvedExp,
			NewID:    state.originalTipID,
			Executed: true,
		})
	}
	for _, uRef := range state.updateRefOrder {
		uIntent := state.updateRefs[uRef]
		if uIntent.Executed && uIntent.NewID.IsSet() {
			intents = append(intents, uIntent)
		}
	}

	var rewrittenPairs []RewritePair
	for _, rep := range state.replacements {
		if (rep.Kind == ReplacementRewritten || rep.Kind == ReplacementCombined) &&
			rep.OriginalID.IsSet() && rep.ReplacementID.IsSet() && rep.OriginalID != rep.ReplacementID {
			rewrittenPairs = append(rewrittenPairs, RewritePair{
				OldID: rep.OriginalID,
				NewID: rep.ReplacementID,
			})
		}
	}

	// Computational mode returns objects and intents without persistence, reference
	// batches, or post-hooks.
	if mode == ModeComputational {
		return SequenceResult{
			Stopped:          false,
			CurrentTip:       finalTip,
			CompletedSteps:   cloneStepOutcomes(state.completedSteps),
			Replacements:     slices.Clone(state.replacements),
			RewrittenPairs:   rewrittenPairs,
			GeneratedObjects: state.GeneratedObjects(),
			RefIntents:       intents,
		}, nil
	}

	// Persisting mode: ensure all generated objects have been persisted into this
	// invocation's persister. Only skip subgraphs already written to persister
	// during the current call; resumed runs may target a different writable store
	// or follow GC.
	pStatus := PersistenceCompleted
	if finalTip != nil && !state.persistedThisCall[finalTip.ID()] {
		if pErr := state.persistObject(ctx, baseObjs, persister, finalTip); pErr != nil {
			bSt := BatchNotSelected
			if refUpdater != nil && len(intents) > 0 {
				bSt = BatchNotReached
			}
			return SequenceResult{}, wrapSeqErr(-1, SeqPhasePersist, state.completedSteps, state.GeneratedObjects(), PersistenceFailed, state.persistedObjects, bSt, nil, pErr)
		}
	}
	for _, genObj := range state.GeneratedObjects() {
		if genObj == nil || state.persistedThisCall[genObj.ID()] {
			continue
		}
		if pErr := state.persistObject(ctx, baseObjs, persister, genObj); pErr != nil {
			bSt := BatchNotSelected
			if refUpdater != nil && len(intents) > 0 {
				bSt = BatchNotReached
			}
			return SequenceResult{}, wrapSeqErr(-1, SeqPhasePersist, state.completedSteps, state.GeneratedObjects(), PersistenceFailed, state.persistedObjects, bSt, nil, pErr)
		}
	}

	// Execute single final reference/reflog batch if bound and non-empty.
	var batchResPtr *reflog.BatchResult
	finalizedBatch := false
	if refUpdater != nil && len(intents) > 0 {
		needHistIdent := state.options.HistoryMode != reflog.HistoryDisabled || reflog.RecordHistoryFromContext(ctx)
		if _, hasPolicy := reflog.HistoryPolicyOf(refUpdater); hasPolicy {
			needHistIdent = true
		}
		var histIdent object.Identity
		if needHistIdent {
			var iErr error
			if state.options.HistoryActor != nil {
				histIdent, iErr = resolveActorIdentity(ctx, state.options.HistoryActor, IdentityReflog, state.options.Prepare.IdentityResolver, state.options.Prepare.Clock)
			} else if len(state.createdCommits) > 0 {
				lastCm := bindRealCommitIfUnbound(state.createdCommits[len(state.createdCommits)-1], state.makeOverlayReader(baseObjs))
				histIdent, iErr = lastCm.Committer(ctx)
			} else {
				histIdent, iErr = resolveActorIdentity(ctx, state.options.Prepare.Committer, IdentityReflog, state.options.Prepare.IdentityResolver, state.options.Prepare.Clock)
			}
			if iErr != nil {
				return SequenceResult{}, wrapSeqErr(-1, SeqPhaseReferenceBatch, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, BatchNotReached, nil, iErr)
			}
		}

		batchCtx := ctx
		var defaultBatchMsg string
		for _, intent := range intents {
			if intent.Message != "" {
				defaultBatchMsg = intent.Message
				break
			}
		}
		if needHistIdent {
			batchCtx = reflog.WithLogMetadata(batchCtx, histIdent, defaultBatchMsg)
		}

		updates := make([]reflog.BatchUpdate, 0, len(intents))
		for _, intent := range intents {
			var logIn opt.Val[reflog.Input]
			attachLog := state.options.HistoryMode == reflog.HistoryAlways || reflog.RecordHistoryFromContext(ctx)
			if state.options.HistoryMode == reflog.HistoryIfExists {
				if lc, ok := reference.UnwrapAs[reflog.Checker](refUpdater); ok {
					exists, hErr := lc.HasHistory(ctx, intent.Ref)
					if hErr != nil {
						return SequenceResult{}, wrapSeqErr(-1, SeqPhaseReferenceBatch, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, BatchNotReached, nil, hErr)
					}
					attachLog = exists
				}
			}
			if !attachLog {
				if hp, hasPolicy := reflog.HistoryPolicyOf(refUpdater); hasPolicy {
					exists := false
					if rReader, ok := reference.UnwrapAs[reference.Reader](refUpdater); ok {
						if _, rErr := rReader.Lookup(ctx, intent.Ref); rErr == nil {
							exists = true
						}
					}
					if should, sErr := hp.ShouldLog(ctx, intent.Ref, exists); sErr == nil && should {
						attachLog = true
					}
				}
			}
			if attachLog && intent.Message != "" {
				var symMsg opt.Val[string]
				if intent.HasSymrefMessage {
					symMsg = opt.Of(intent.SymrefMessage)
				}
				logIn = opt.Of(reflog.Input{
					Committer:     histIdent,
					Message:       intent.Message,
					SymrefMessage: symMsg,
				})
			}
			updates = append(updates, reflog.BatchUpdate{
				Name: intent.Ref,
				Old:  intent.Old,
				New:  reference.SetDirect(intent.NewID),
				Log:  logIn,
			})
		}

		bRes, bErr := reflog.Update(batchCtx, refUpdater, reflog.Batch{Updates: updates})
		if bErr != nil {
			return SequenceResult{}, wrapSeqErr(-1, SeqPhaseReferenceBatch, state.completedSteps, state.GeneratedObjects(), pStatus, state.persistedObjects, BatchFailed, bRes.Outcomes, bErr)
		}
		batchResPtr = &bRes
		finalizedBatch = true
	}

	// Deliver post-publication hooks after persistence and any bound reference
	// batch!
	var postReports []HookReport
	overlay := state.makeOverlayReader(baseObjs)
	hooks := state.options.Prepare.Hooks
	if hooks.PostCommit != nil {
		if hooks.SkipPostCommit {
			postReports = append(postReports, HookReport{Role: HookPostCommit, Skipped: true})
		} else {
			for _, cc := range state.createdCommits {
				ccBound := bindRealCommitIfUnbound(cc, overlay)
				var treeID object.ID
				if ccTree, tErr := ccBound.Tree(ctx); tErr == nil && ccTree != nil {
					treeID = ccTree.ID()
				}
				var parentIDs []object.ID
				if ccParents, pErr := ccBound.Parents(ctx); pErr == nil {
					for _, p := range ccParents {
						parentIDs = append(parentIDs, p.ID())
					}
				}
				ccAuth, _ := ccBound.Author(ctx)
				ccComm, _ := ccBound.Committer(ctx)
				hc := HookContext{
					Tree:      treeID,
					Parents:   parentIDs,
					Author:    ccAuth,
					Committer: ccComm,
				}
				out, pcErr := hooks.PostCommit.RunPostCommit(ctx, hc, ccBound.ID())
				postReports = append(postReports, HookReport{
					Role:   HookPostCommit,
					Ran:    true,
					Output: bytes.Clone(out),
					Err:    pcErr,
				})
			}
		}
	} else if hooks.SkipPostCommit {
		postReports = append(postReports, HookReport{Role: HookPostCommit, Skipped: true})
	}
	if state.kind == SequenceRebase && hooks.PostRewrite != nil && len(rewrittenPairs) > 0 {
		if hooks.SkipPostRewrite {
			postReports = append(postReports, HookReport{Role: HookPostRewrite, Skipped: true})
		} else {
			out, prErr := hooks.PostRewrite.RunPostRewrite(ctx, "rebase", rewrittenPairs)
			postReports = append(postReports, HookReport{
				Role:   HookPostRewrite,
				Ran:    true,
				Output: bytes.Clone(out),
				Err:    prErr,
			})
		}
	} else if state.kind == SequenceRebase && hooks.SkipPostRewrite && len(rewrittenPairs) > 0 {
		postReports = append(postReports, HookReport{Role: HookPostRewrite, Skipped: true})
	}

	return SequenceResult{
		Stopped:          false,
		CurrentTip:       finalTip,
		CompletedSteps:   cloneStepOutcomes(state.completedSteps),
		Replacements:     slices.Clone(state.replacements),
		RewrittenPairs:   rewrittenPairs,
		GeneratedObjects: state.GeneratedObjects(),
		PersistedObjects: slices.Clone(state.persistedObjects),
		RefIntents:       intents,
		BatchResult:      batchResPtr,
		FinalizedBatch:   finalizedBatch,
		PostHookReports:  postReports,
	}, nil
}
