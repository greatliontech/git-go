package bisect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	revbisect "github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

// ResetWhenFoundMode configures automatic reset after a `ChoiceFirstBad`
// bisection completion.
type ResetWhenFoundMode uint8

const (
	// ResetWhenFoundNone leaves the session active on the tested commit when
	// the first bad commit is found (the default).
	ResetWhenFoundNone ResetWhenFoundMode = 0
	// ResetWhenFoundOriginal resets back to the recorded starting branch or
	// detached commit when the first bad commit is found (`original`).
	ResetWhenFoundOriginal ResetWhenFoundMode = 1
	// ResetWhenFoundFound resets to the found first-bad commit and clears
	// bisection state when the first bad commit is found (`found`).
	ResetWhenFoundFound ResetWhenFoundMode = 2
)

// Valid reports whether m is a defined [ResetWhenFoundMode].
func (m ResetWhenFoundMode) Valid() bool {
	return m <= ResetWhenFoundFound
}

// WireName returns `"original"` or `"found"` for `BISECT_RESET_WHEN_FOUND`, or
// `""` for [ResetWhenFoundNone].
func (m ResetWhenFoundMode) WireName() string {
	switch m {
	case ResetWhenFoundOriginal:
		return "original"
	case ResetWhenFoundFound:
		return "found"
	default:
		return ""
	}
}

func (m ResetWhenFoundMode) toWorktreeMode() worktree.BisectResetMode {
	switch m {
	case ResetWhenFoundOriginal:
		return worktree.BisectResetOriginal
	case ResetWhenFoundFound:
		return worktree.BisectResetFound
	default:
		return worktree.BisectResetNone
	}
}

// ParseResetWhenFound parses `"original"` or `"found"` into a
// [ResetWhenFoundMode].
func ParseResetWhenFound(val string) (ResetWhenFoundMode, error) {
	switch val {
	case "original":
		return ResetWhenFoundOriginal, nil
	case "found":
		return ResetWhenFoundFound, nil
	default:
		return 0, &InvalidOptionsError{
			Option: "ResetWhenFound",
			Value:  val,
			Reason: fmt.Sprintf("invalid value %q for reset-when-found (want \"original\" or \"found\")", val),
		}
	}
}

// Target supplies the narrow capabilities for porcelain bisection in either
// worktree mode or workspace-less repository/stores mode.
type Target struct {
	format  object.Format
	objs    object.Reader
	refs    reference.Reader
	state   statefiles.StateTree
	repo    *repository.Repository
	wt      *worktree.Worktree
	headRef reference.Name
}

// Valid reports whether t was constructed with a valid worktree or store/state
// capability set.
func (t Target) Valid() bool {
	if !t.format.Valid() {
		return false
	}
	if t.wt != nil {
		return true
	}
	return t.objs != nil && t.refs != nil && t.state != nil
}

// Format returns the hash format of t.
func (t Target) Format() object.Format {
	return t.format
}

// Objects returns the [object.Reader] of t.
func (t Target) Objects() object.Reader {
	return t.objs
}

// References returns the [reference.Reader] of t.
func (t Target) References() reference.Reader {
	return t.refs
}

// State returns the [statefiles.StateTree] of t, or nil for worktree-backed
// targets whose state is managed through [Target.Worktree].
func (t Target) State() statefiles.StateTree {
	return t.state
}

// Repository returns the bound [*repository.Repository] when constructed via
// [ForRepository], or nil otherwise.
func (t Target) Repository() *repository.Repository {
	return t.repo
}

// Worktree returns the bound [*worktree.Worktree] when constructed via
// [ForWorktree], or nil otherwise.
func (t Target) Worktree() *worktree.Worktree {
	return t.wt
}

// HeadRef returns the implicit head reference name used when starting bisection
// or classifying zero operands without `BISECT_HEAD` (defaulting to `"HEAD"`).
func (t Target) HeadRef() reference.Name {
	if t.headRef.IsZero() {
		return reference.MustNewName("HEAD")
	}
	return t.headRef
}

// WithHeadRef returns a copy of t resolving implicit head lookups via headRef
// (defaulting to `"HEAD"` when zero), detaching any bound
// [*repository.Repository] when headRef differs from t's prior HeadRef.
func (t Target) WithHeadRef(headRef reference.Name) Target {
	if headRef.IsZero() {
		headRef = reference.MustNewName("HEAD")
	}
	if t.repo != nil && headRef != t.HeadRef() {
		t.repo = nil
	}
	t.headRef = headRef
	return t
}

// WithState returns a copy of t reading and mutating bisection state files via
// state, detaching any bound [*worktree.Worktree] or [*repository.Repository]
// so t operates over state without dual-state ambiguity.
func (t Target) WithState(state statefiles.StateTree) Target {
	t.wt = nil
	t.repo = nil
	t.state = state
	return t
}

func inferPartsFormat(objs object.Reader, refs reference.Reader) (object.Format, error) {
	var fmtOut object.Format
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok {
			of := f.Format()
			if !of.Valid() {
				return 0, &object.InvalidIDError{Format: of}
			}
			fmtOut = of
		}
	}
	if refs != nil {
		if f, ok := reference.UnwrapAs[object.Formatter](refs); ok {
			rf := f.Format()
			if !rf.Valid() {
				return 0, &object.InvalidIDError{Format: rf}
			}
			if fmtOut.Valid() && fmtOut != rf {
				return 0, &object.FormatMismatchError{Expected: fmtOut, Actual: rf}
			}
			fmtOut = rf
		}
	}
	if !fmtOut.Valid() {
		fmtOut = object.SHA1
	}
	return fmtOut, nil
}

func effectiveWorktreeHead(wt *worktree.Worktree) reference.Name {
	if wt != nil && !wt.HeadRef().IsZero() {
		return wt.HeadRef()
	}
	return reference.MustNewName("HEAD")
}

// ForWorktree constructs a single-source-of-truth worktree [Target] deriving
// objects, per-worktree references, and state exclusively from wt.
func ForWorktree(wt *worktree.Worktree) (Target, error) {
	if wt == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForWorktree",
			Option:    "Worktree",
			Reason:    "nil *worktree.Worktree",
		}
	}
	objs := wt.Objects()
	refs := wt.References()
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "bisect.ForWorktree",
		}
	}
	if refs == nil {
		return Target{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "bisect.ForWorktree",
		}
	}
	fmtOut, err := inferPartsFormat(objs, refs)
	if err != nil {
		return Target{}, err
	}
	if wt.Format().Valid() {
		if fmtOut.Valid() && wt.Format() != fmtOut {
			return Target{}, &object.FormatMismatchError{Expected: wt.Format(), Actual: fmtOut}
		}
		fmtOut = wt.Format()
	}
	return Target{
		format:  fmtOut,
		objs:    objs,
		refs:    refs,
		wt:      wt,
		headRef: effectiveWorktreeHead(wt),
	}, nil
}

// ForStores constructs a workspace-less [Target] operating over narrow
// [object.Reader], [reference.Reader], and optional [object.Format]
// capabilities. Attach bisection state storage via [Target.WithState] before
// invoking session operations.
func ForStores(objs object.Reader, refs reference.Reader, format object.Format) (Target, error) {
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "bisect.ForStores",
		}
	}
	if refs == nil {
		return Target{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "bisect.ForStores",
		}
	}
	if format != object.FormatUnset && !format.Valid() {
		return Target{}, &InvalidOptionsError{
			Operation: "ForStores",
			Option:    "Format",
			Value:     format.String(),
			Reason:    "invalid object.Format",
			Cause:     &object.InvalidIDError{Format: format},
		}
	}
	var fmtOut object.Format
	if objsFmt, ok := object.UnwrapAs[object.Formatter](objs); ok {
		of := objsFmt.Format()
		if !of.Valid() {
			return Target{}, &object.InvalidIDError{Format: of}
		}
		fmtOut = of
	}
	if refsFmt, ok := reference.UnwrapAs[object.Formatter](refs); ok {
		rf := refsFmt.Format()
		if !rf.Valid() {
			return Target{}, &object.InvalidIDError{Format: rf}
		}
		if fmtOut.Valid() && fmtOut != rf {
			return Target{}, &object.FormatMismatchError{Expected: fmtOut, Actual: rf}
		}
		fmtOut = rf
	}
	if format.Valid() {
		if fmtOut.Valid() && fmtOut != format {
			return Target{}, &object.FormatMismatchError{Expected: fmtOut, Actual: format}
		}
		fmtOut = format
	}
	if !fmtOut.Valid() {
		fmtOut = object.SHA1
	}
	return Target{
		format:  fmtOut,
		objs:    objs,
		refs:    refs,
		headRef: reference.MustNewName("HEAD"),
	}, nil
}

// ForRepository constructs a bare-repository [Target] from repo in
// `--no-checkout` mode. Attach bisection state storage via [Target.WithState]
// (or use [ForWorktree] when a [*worktree.Worktree] is active).
func ForRepository(repo *repository.Repository) (Target, error) {
	if repo == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForRepository",
			Option:    "Repository",
			Reason:    "nil *repository.Repository",
		}
	}
	t, err := ForStores(repo.Objects(), repo.References(), repo.Format())
	if err != nil {
		return Target{}, err
	}
	head := repo.ImplicitHead()
	if head.IsZero() {
		head = reference.MustNewName("HEAD")
	}
	t.repo = repo
	t.headRef = head
	return t, nil
}

func inferTargetFormat(target Target) (object.Format, error) {
	if !target.format.Valid() {
		return 0, &object.InvalidIDError{Format: target.format}
	}
	return target.format, nil
}

func validateReadTarget(op string, target Target) (object.Format, error) {
	if target.wt != nil {
		if target.HeadRef() != effectiveWorktreeHead(target.wt) {
			return 0, &InvalidOptionsError{
				Operation: op,
				Option:    "Target.HeadRef",
				Reason:    "cannot override HeadRef on a worktree-backed Target",
			}
		}
		return inferTargetFormat(target)
	}
	if target.refs == nil {
		return 0, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "bisect." + op,
		}
	}
	if target.state == nil {
		return 0, &InvalidOptionsError{
			Operation: op,
			Option:    "State",
			Reason:    "statefiles.StateTree or *worktree.Worktree is required",
		}
	}
	return inferTargetFormat(target)
}

func readTargetSnapshot(ctx context.Context, target Target) (statefiles.State, error) {
	if target.wt != nil {
		opSum, err := target.wt.OperationState(ctx)
		if err != nil {
			return statefiles.State{}, err
		}
		if opSum.Native == nil {
			return statefiles.State{}, nil
		}
		return *opSum.Native, nil
	}
	return statefiles.ReadNative(ctx, target.state, target.refs, statefiles.ReadOptions{Format: target.format})
}

func validateTargetCapabilities(op string, target Target, needObjects bool) (object.Format, error) {
	if target.wt != nil {
		return inferTargetFormat(target)
	}
	if needObjects && target.objs == nil {
		return 0, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "bisect." + op,
		}
	}
	if target.refs == nil {
		return 0, &reference.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "bisect." + op,
		}
	}
	if _, ok := reference.UnwrapAs[reference.Store](target.refs); !ok {
		return 0, &reference.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "bisect." + op,
		}
	}
	if target.state == nil {
		return 0, &InvalidOptionsError{
			Operation: op,
			Option:    "State",
			Reason:    "WritableStateTree or *worktree.Worktree is required",
		}
	}
	if _, ok := target.state.(statefiles.WritableStateTree); !ok {
		return 0, &InvalidOptionsError{
			Operation: op,
			Option:    "State",
			Reason:    "mutating bisect operation requires statefiles.WritableStateTree",
		}
	}
	return inferTargetFormat(target)
}

func effectiveObjects(target Target) object.Reader {
	if target.wt != nil {
		return target.wt.Objects()
	}
	return target.objs
}

func effectiveReferences(target Target) reference.Store {
	if target.wt != nil {
		return target.wt.References()
	}
	refStore, _ := reference.UnwrapAs[reference.Store](target.refs)
	return refStore
}

func openTargetState(ctx context.Context, op string, target Target) (statefiles.WritableStateTree, reference.Store, io.Closer, error) {
	refs := effectiveReferences(target)
	if refs == nil {
		return nil, nil, nil, &reference.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "bisect." + op,
		}
	}
	if target.wt != nil {
		tree, closer, err := target.wt.OpenWritableStateTree(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		return tree, refs, closer, nil
	}
	if wState, ok := target.state.(statefiles.WritableStateTree); ok && wState != nil {
		return wState, refs, nil, nil
	}
	return nil, nil, nil, &InvalidOptionsError{
		Operation: op,
		Option:    "State",
		Reason:    "mutating bisect operation requires statefiles.WritableStateTree",
	}
}

func readBisectSnapshot(ctx context.Context, stTree statefiles.StateTree, refs reference.Reader, target Target) (statefiles.State, error) {
	format, err := inferTargetFormat(target)
	if err != nil {
		return statefiles.State{}, err
	}
	return statefiles.ReadNative(ctx, stTree, refs, statefiles.ReadOptions{Format: format})
}

func checkTargetReady(ctx context.Context, op string, target Target, waitBound time.Duration) error {
	if waitBound < 0 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "LockWaitBound",
			Reason:    "negative LockWaitBound",
		}
	}
	if target.wt != nil && target.HeadRef() != effectiveWorktreeHead(target.wt) {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Target.HeadRef",
			Reason:    "cannot override HeadRef on a worktree-backed Target",
		}
	}
	if target.wt != nil {
		if err := target.wt.CheckReady(ctx); err != nil {
			return err
		}
	}
	return nil
}

func aliasHeadForRevParse(
	head reference.Name,
	refs reference.Reader,
	revOpts revparse.ResolveOptions,
) (reference.Reader, revparse.ResolveOptions) {
	if revOpts.History == nil && refs != nil {
		revOpts.History = revparse.HistoryFromReferences(refs)
	}
	refs = revparse.AliasHead(refs, head)
	revOpts.History = revparse.AliasHeadHistory(revOpts.History, head)
	return refs, revOpts
}

func resolveCommitOperand(
	ctx context.Context,
	headRef reference.Name,
	objs object.Reader,
	refs reference.Reader,
	format object.Format,
	spec string,
	revOpts revparse.ResolveOptions,
) (object.Commit, error) {
	refs, revOpts = aliasHeadForRevParse(headRef, refs, revOpts)
	res, err := revparse.Resolve(ctx, objs, refs, format, spec, revOpts)
	if err != nil {
		return nil, err
	}
	if res.IsRange {
		return nil, &InvalidOptionsError{
			Option: "Revision",
			Value:  spec,
			Reason: "range expression is not permitted where a single commit is required",
		}
	}
	obj, err := objs.Object(ctx, res.Object.ID)
	if err != nil {
		return nil, err
	}
	peeled, err := revision.PeelToCommit(ctx, object.BindReader(obj, objs))
	if err != nil {
		return nil, err
	}
	return object.BindReader(peeled, objs).(object.Commit), nil
}

func hasNonNilSelector(sel diff.Selector) bool {
	if sel == nil {
		return false
	}
	if fn, ok := sel.(diff.SelectorFunc); ok && fn == nil {
		return false
	}
	return true
}

func compilePathSelector(ctx context.Context, names []string, explicit diff.Selector) (diff.Selector, error) {
	if fn, ok := explicit.(diff.SelectorFunc); ok && fn == nil {
		explicit = nil
	}
	if explicit != nil {
		return explicit, nil
	}
	if len(names) == 0 {
		return nil, nil
	}
	ps, err := pathspec.Parse(ctx, "", pathspec.ScopeWholeTree, names...)
	if err != nil {
		return nil, err
	}
	return ps.Selector(), nil
}

// TransitionOutcome reports the unified structured result of a porcelain
// bisection transition (`Start`, `Classify`, `Good`, `Bad`, `Skip`, `Next`,
// `Replay`, `Run`).
type TransitionOutcome struct {
	Choice                 revbisect.Choice
	Terms                  revbisect.Terms
	NoCheckout             bool
	CheckedOutID           object.ID
	WrittenPaths           []string
	RemovedPaths           []string
	AppliedClassifications []AppliedClassification
	AutoReset              *ResetResult
	Log                    []byte
}

// -----------------------------------------------------------------------------
// Start
// -----------------------------------------------------------------------------

// StartOptions configures [Start] using plain scalar fields.
type StartOptions struct {
	Bad            string
	Good           []string
	BadID          object.ID
	GoodIDs        []object.ID
	Terms          revbisect.Terms
	NoCheckout     bool
	FirstParent    bool
	ResetWhenFound ResetWhenFoundMode
	Pathspecs      []string
	PathSelector   diff.Selector
	StartLogArgs   []string
	AllowEmptyGood bool
	RevParse       revparse.ResolveOptions
	Actor          opt.Val[object.Identity]
	Filter         worktree.Filter
	ReadOnly       worktree.ReadOnlyRule
	PathValidator  index.EntryValidator
	LockWaitBound  time.Duration
}

// DefaultStartOptions returns baseline [StartOptions].
func DefaultStartOptions() StartOptions {
	return StartOptions{
		RevParse: revparse.DefaultResolveOptions(),
	}
}

// Start resolves all endpoints and pathspecs before mutating state, resets any
// active bisection, records `BISECT_*` and `refs/bisect/*`, forces
// `--no-checkout` in bare repositories, and advances to the initial choice.
func Start(ctx context.Context, target Target, opts StartOptions) (TransitionOutcome, error) {
	if ctx == nil {
		panic("bisect: nil context.Context in Start is misuse")
	}
	if len(opts.Pathspecs) > 0 && hasNonNilSelector(opts.PathSelector) {
		return TransitionOutcome{}, &InvalidOptionsError{
			Operation: "Start",
			Option:    "PathSelector",
			Reason:    "Pathspecs and PathSelector are mutually exclusive",
		}
	}
	return startInternal(ctx, target, opts, false)
}

func startInternal(ctx context.Context, target Target, opts StartOptions, suppressAutoReset bool) (TransitionOutcome, error) {
	if !opts.ResetWhenFound.Valid() {
		return TransitionOutcome{}, &InvalidOptionsError{
			Operation: "Start",
			Option:    "ResetWhenFound",
			Reason:    fmt.Sprintf("unknown ResetWhenFoundMode %d", opts.ResetWhenFound),
		}
	}
	noCheckout := opts.NoCheckout || target.wt == nil
	if opts.ResetWhenFound != ResetWhenFoundNone && noCheckout {
		return TransitionOutcome{}, &InvalidOptionsError{
			Operation: "Start",
			Option:    "ResetWhenFound",
			Reason:    "reset-when-found cannot be combined with no-checkout",
		}
	}
	terms, err := ValidateTerms(opts.Terms)
	if err != nil {
		return TransitionOutcome{}, err
	}
	if opts.Bad != "" && opts.BadID.IsSet() {
		return TransitionOutcome{}, &InvalidOptionsError{
			Operation: "Start",
			Option:    "Bad",
			Reason:    "specify either Bad revision string or BadID, not both",
		}
	}
	if err := checkTargetReady(ctx, "Start", target, opts.LockWaitBound); err != nil {
		return TransitionOutcome{}, err
	}
	format, err := validateTargetCapabilities("Start", target, true)
	if err != nil {
		return TransitionOutcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return TransitionOutcome{}, err
	}

	objs := effectiveObjects(target)
	refs := effectiveReferences(target)
	selector, err := compilePathSelector(ctx, opts.Pathspecs, opts.PathSelector)
	if err != nil {
		return TransitionOutcome{}, err
	}

	var badCommit object.Commit
	if opts.BadID.IsSet() {
		if err := object.ValidateLookupID(format, opts.BadID); err != nil {
			return TransitionOutcome{}, err
		}
		bo, oErr := objs.Object(ctx, opts.BadID)
		if oErr != nil {
			return TransitionOutcome{}, oErr
		}
		pc, pErr := revision.PeelToCommit(ctx, object.BindReader(bo, objs))
		if pErr != nil {
			return TransitionOutcome{}, pErr
		}
		badCommit = object.BindReader(pc, objs).(object.Commit)
	} else if opts.Bad != "" {
		badCommit, err = resolveCommitOperand(ctx, target.HeadRef(), objs, refs, format, opts.Bad, opts.RevParse)
		if err != nil {
			return TransitionOutcome{}, err
		}
	}

	var goodCommits []object.Commit
	for _, gid := range opts.GoodIDs {
		if err := object.ValidateLookupID(format, gid); err != nil {
			return TransitionOutcome{}, err
		}
		goObj, oErr := objs.Object(ctx, gid)
		if oErr != nil {
			return TransitionOutcome{}, oErr
		}
		pc, pErr := revision.PeelToCommit(ctx, object.BindReader(goObj, objs))
		if pErr != nil {
			return TransitionOutcome{}, pErr
		}
		goodCommits = append(goodCommits, object.BindReader(pc, objs).(object.Commit))
	}
	for _, gSpec := range opts.Good {
		gc, rErr := resolveCommitOperand(ctx, target.HeadRef(), objs, refs, format, gSpec, opts.RevParse)
		if rErr != nil {
			return TransitionOutcome{}, rErr
		}
		goodCommits = append(goodCommits, gc)
	}

	var applied []AppliedClassification
	if badCommit != nil {
		subj, _ := revbisect.ReadCommitSubject(ctx, badCommit)
		op := opts.Bad
		if op == "" {
			op = badCommit.ID().String()
		}
		applied = append(applied, AppliedClassification{
			Verdict:  revbisect.VerdictBad,
			Term:     terms.Bad,
			RefName:  "refs/bisect/" + terms.Bad,
			CommitID: badCommit.ID(),
			Operand:  op,
			Subject:  subj,
		})
	}
	for i, gc := range goodCommits {
		subj, _ := revbisect.ReadCommitSubject(ctx, gc)
		op := gc.ID().String()
		if i >= len(opts.GoodIDs) {
			op = opts.Good[i-len(opts.GoodIDs)]
		}
		applied = append(applied, AppliedClassification{
			Verdict:  revbisect.VerdictGood,
			Term:     terms.Good,
			RefName:  "refs/bisect/" + terms.Good + "-" + strings.ToLower(gc.ID().String()),
			CommitID: gc.ID(),
			Operand:  op,
			Subject:  subj,
		})
	}

	// Build canonical StartLogArgs when not overridden by Replay.
	hasExplicitTerms := opts.Terms.Bad != "" || opts.Terms.Good != ""
	startArgs := opts.StartLogArgs
	hasStartArgs := opts.StartLogArgs != nil
	if !hasStartArgs {
		if hasExplicitTerms {
			startArgs = append(startArgs, "--term-bad="+terms.Bad, "--term-good="+terms.Good)
		}
		if opts.NoCheckout {
			startArgs = append(startArgs, "--no-checkout")
		}
		if opts.FirstParent {
			startArgs = append(startArgs, "--first-parent")
		}
		if opts.ResetWhenFound != ResetWhenFoundNone {
			startArgs = append(startArgs, "--reset-when-found="+opts.ResetWhenFound.WireName())
		}
		if badCommit != nil {
			op := opts.Bad
			if op == "" {
				op = badCommit.ID().String()
			}
			startArgs = append(startArgs, op)
		}
		for i, gc := range goodCommits {
			op := gc.ID().String()
			if i >= len(opts.GoodIDs) {
				op = opts.Good[i-len(opts.GoodIDs)]
			}
			startArgs = append(startArgs, op)
		}
		if len(opts.Pathspecs) > 0 {
			startArgs = append(startArgs, "--")
			startArgs = append(startArgs, opts.Pathspecs...)
		}
		hasStartArgs = true
	}

	if target.wt != nil {
		var badID object.ID
		if badCommit != nil {
			badID = badCommit.ID()
		}
		goodIDs := make([]object.ID, len(goodCommits))
		for i, gc := range goodCommits {
			goodIDs[i] = gc.ID()
		}
		var explicitTerms revbisect.Terms
		if hasExplicitTerms || badCommit != nil || len(goodCommits) > 0 {
			explicitTerms = terms
		}
		if hasStartArgs && startArgs == nil {
			startArgs = []string{}
		}
		// Authorize shared-branch reattachment if restarting over an active bisection.
		startCtx := authorizeRecordedStartBranch(ctx, target)
		stepRes, sErr := target.wt.BisectStart(startCtx, worktree.BisectStartOptions{
			Bad:            badID,
			Good:           goodIDs,
			Terms:          explicitTerms,
			NoCheckout:     noCheckout,
			FirstParent:    opts.FirstParent,
			ResetWhenFound: opts.ResetWhenFound.toWorktreeMode(),
			StartLogArgs:   startArgs,
			PathNames:      opts.Pathspecs,
			PathSelector:   selector,
			AllowEmptyGood: opts.AllowEmptyGood,
			Actor:          opts.Actor,
			Filter:         opts.Filter,
			ReadOnly:       opts.ReadOnly,
			PathValidator:  opts.PathValidator,
			LockWaitBound:  opts.LockWaitBound,
		})
		out := TransitionOutcome{
			Choice:                 stepRes.Choice,
			Terms:                  terms,
			NoCheckout:             noCheckout,
			CheckedOutID:           stepRes.CheckedOutID,
			WrittenPaths:           stepRes.WrittenPaths,
			RemovedPaths:           stepRes.RemovedPaths,
			AppliedClassifications: applied,
		}
		if logRes, lErr := Log(context.WithoutCancel(ctx), target); lErr == nil {
			out.Log = logRes.Raw
		}
		if sErr != nil {
			return out, wrapIfCanceled(ctx, "Start", out, sErr)
		}
		if suppressAutoReset {
			return out, nil
		}
		return maybeAutoResetWhenFound(ctx, target, out, opts.Actor, opts.Filter, opts.ReadOnly, opts.PathValidator, opts.LockWaitBound)
	}

	// Bare / workspace-less state-tree execution.
	return startBareState(ctx, target, format, terms, opts, selector, badCommit, goodCommits, applied, startArgs)
}

func startBareState(
	ctx context.Context,
	target Target,
	format object.Format,
	terms revbisect.Terms,
	opts StartOptions,
	selector diff.Selector,
	badCommit object.Commit,
	goodCommits []object.Commit,
	applied []AppliedClassification,
	startArgs []string,
) (TransitionOutcome, error) {
	stTree, refs, closer, err := openTargetState(ctx, "Start", target)
	if err != nil {
		return TransitionOutcome{}, err
	}
	defer func() {
		if closer != nil {
			_ = closer.Close()
		}
	}()

	rawRefs := reference.RawView(refs)
	if rawRefs == nil {
		rawRefs = refs
	}
	headRef := target.HeadRef()
	headRaw, err := rawRefs.Lookup(ctx, headRef)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return TransitionOutcome{}, &PreconditionError{
				Operation: "Start",
				Rule:      "born-head",
				Reason:    "cannot start bisection without HEAD",
			}
		}
		return TransitionOutcome{}, err
	}
	resHead, err := reference.Resolve(ctx, refs, headRef)
	if err != nil {
		return TransitionOutcome{}, err
	}
	if resHead.Unborn || !resHead.ID.IsSet() {
		return TransitionOutcome{}, &PreconditionError{
			Operation: "Start",
			Rule:      "born-head",
			Reason:    "cannot start bisection on unborn HEAD",
		}
	}
	if err := statefiles.ClearBisectState(ctx, stTree, refs); err != nil {
		return TransitionOutcome{}, err
	}
	var startBranch reference.Name
	startStr := strings.ToLower(resHead.ID.String())
	if headRaw.IsSymbolic() && strings.HasPrefix(headRaw.Target().String(), "refs/heads/") {
		startBranch = headRaw.Target()
		startStr = strings.TrimPrefix(startBranch.String(), "refs/heads/")
	}

	var logRecords []revbisect.LogRecord
	for _, ap := range applied {
		logRecords = append(logRecords, revbisect.LogRecord{
			Kind:     revbisect.LogKindInitialCommit,
			Term:     ap.Term,
			CommitID: ap.CommitID,
			Subject:  ap.Subject,
		})
	}
	logRecords = append(logRecords, revbisect.LogRecord{
		Kind: revbisect.LogKindStart,
		Args: startArgs,
	})

	if len(applied) > 0 {
		if err := applyBareBisectRefBatch(ctx, stTree, refs, format, applied, opts.LockWaitBound); err != nil {
			return TransitionOutcome{}, err
		}
	}

	bs := statefiles.BisectState{
		Start:       startStr,
		StartBranch: startBranch,
		StartCommit: resHead.ID,
		Names:       slices.Clone(opts.Pathspecs),
		HasNames:    true,
		BadTerm:     terms.Bad,
		GoodTerm:    terms.Good,
		HasTerms:    len(applied) > 0 || opts.Terms.Bad != "" || opts.Terms.Good != "",
		FirstParent: opts.FirstParent,
		BisectHead:  resHead.ID,
		Log:         revbisect.FormatLog(logRecords),
	}
	if err := statefiles.WriteBisectState(ctx, stTree, refs, bs, statefiles.WriteOptions{
		Format:        format,
		LockWaitBound: opts.LockWaitBound,
	}); err != nil {
		return TransitionOutcome{}, err
	}

	out, err := advanceBareState(ctx, target, stTree, refs, format, selector, opts.AllowEmptyGood, true, opts.LockWaitBound)
	out.AppliedClassifications = applied
	return out, err
}

func applyBareBisectRefBatch(
	ctx context.Context,
	stTree statefiles.WritableStateTree,
	refs reference.Store,
	format object.Format,
	applied []AppliedClassification,
	waitBound time.Duration,
) error {
	rawRefs := reference.RawView(refs)
	if rawRefs != nil {
		if upd, ok := reference.UnwrapAs[reference.Updater](rawRefs); ok {
			var dedup []reference.Update
			idxByName := make(map[reference.Name]int, len(applied))
			for _, ap := range applied {
				rn := reference.RawName(ap.RefName)
				u := reference.Update{
					Name:    rn,
					Old:     reference.ExpectAny(),
					New:     reference.SetDirect(ap.CommitID),
					NoDeref: true,
				}
				if pos, exists := idxByName[rn]; exists {
					dedup[pos] = u
				} else {
					idxByName[rn] = len(dedup)
					dedup = append(dedup, u)
				}
			}
			b := reference.Batch{
				SkipObjectCheck: true,
				Updates:         dedup,
			}
			if waitBound > 0 {
				b.LockTimeout = opt.Of(waitBound)
			}
			_, err := upd.Update(ctx, b)
			return err
		}
	}
	for _, ap := range applied {
		if err := statefiles.SetRootRef(ctx, refs, ap.RefName, ap.CommitID, statefiles.WriteOptions{
			Format:        format,
			LockWaitBound: waitBound,
		}); err != nil {
			return err
		}
	}
	return nil
}

func advanceBareState(
	ctx context.Context,
	target Target,
	stTree statefiles.WritableStateTree,
	refs reference.Store,
	format object.Format,
	explicitSelector diff.Selector,
	allowEmptyGood bool,
	appendWaiting bool,
	waitBound time.Duration,
) (TransitionOutcome, error) {
	natSt, err := readBisectSnapshot(ctx, stTree, refs, target)
	if err != nil {
		return TransitionOutcome{}, err
	}
	if natSt.Bisect == nil {
		return TransitionOutcome{}, &PreconditionError{
			Operation: "Next",
			Rule:      "active-bisect",
			Reason:    "no bisection is in progress",
		}
	}
	bs := natSt.Bisect
	terms := (revbisect.Terms{Bad: bs.BadTerm, Good: bs.GoodTerm}).Effective()
	selector, err := compilePathSelector(ctx, bs.Names, explicitSelector)
	if err != nil {
		return TransitionOutcome{}, err
	}

	var badID object.ID
	var goodIDs []object.ID
	var skipIDs []object.ID
	rawRefs := reference.RawView(refs)
	if rawRefs == nil {
		rawRefs = refs
	}
	if sc, ok := reference.UnwrapAs[reference.Scanner](rawRefs); ok {
		if err := sc.Each(ctx, "refs/bisect/", func(r reference.Ref) error {
			if !r.Value.IsDirect() {
				return nil
			}
			short := strings.TrimPrefix(r.Name, "refs/bisect/")
			switch {
			case short == terms.Bad:
				badID = r.Value.TargetID()
			case strings.HasPrefix(short, terms.Good+"-"):
				goodIDs = append(goodIDs, r.Value.TargetID())
			case strings.HasPrefix(short, "skip-"):
				skipIDs = append(skipIDs, r.Value.TargetID())
			}
			return nil
		}); err != nil {
			return TransitionOutcome{}, err
		}
	}

	objs := effectiveObjects(target)
	bState := revbisect.State{
		Bad:                badID,
		Good:               goodIDs,
		Skipped:            skipIDs,
		ExpectedTest:       bs.ExpectedRev,
		AncestorsValidated: bs.AncestorsOK,
		FirstParent:        bs.FirstParent,
		Terms:              terms,
	}
	choice, err := revbisect.Choose(ctx, objs, bState, revbisect.Options{
		PathSelector:   selector,
		AllowEmptyGood: allowEmptyGood,
	})
	if err != nil {
		return TransitionOutcome{}, err
	}
	out := TransitionOutcome{
		Choice:     choice,
		Terms:      terms,
		NoCheckout: true,
		Log:        slices.Clone(bs.Log),
	}

	if (choice.Kind == revbisect.ChoiceNext || choice.Kind == revbisect.ChoiceMergeBaseTest) && choice.Candidate != nil {
		candID := choice.Candidate.ID()
		if choice.AncestorsValidated && !bs.AncestorsOK {
			_ = stTree.WriteFileAtomic(ctx, "BISECT_ANCESTORS_OK", nil)
		}
		if err := statefiles.SetRootRef(ctx, refs, "BISECT_EXPECTED_REV", candID, statefiles.WriteOptions{Format: format, LockWaitBound: waitBound}); err != nil {
			return out, err
		}
		if err := statefiles.SetRootRef(ctx, refs, "BISECT_HEAD", candID, statefiles.WriteOptions{Format: format, LockWaitBound: waitBound}); err != nil {
			return out, err
		}
		out.CheckedOutID = candID
		return out, nil
	}

	if choice.AncestorsValidated && !bs.AncestorsOK {
		_ = stTree.WriteFileAtomic(ctx, "BISECT_ANCESTORS_OK", nil)
	}
	if choice.Kind == revbisect.ChoiceFirstBad || choice.Kind == revbisect.ChoiceAmbiguousSkipped ||
		(choice.Kind == revbisect.ChoiceWaiting && appendWaiting) {
		postLogs, lErr := revbisect.ChoiceLogRecords(ctx, objs, bState, choice, revbisect.Options{
			PathSelector:   selector,
			AllowEmptyGood: allowEmptyGood,
		})
		if lErr != nil {
			return out, lErr
		}
		if len(postLogs) > 0 {
			var logBuf bytes.Buffer
			logBuf.Write(bs.Log)
			logBuf.Write(revbisect.FormatLog(postLogs))
			if wErr := stTree.WriteFileAtomic(ctx, "BISECT_LOG", logBuf.Bytes()); wErr != nil {
				return out, wErr
			}
			out.Log = logBuf.Bytes()
		}
	}
	return out, nil
}

// -----------------------------------------------------------------------------
// Classify / Good / Bad / Skip
// -----------------------------------------------------------------------------

// ClassifyOptions configures [Classify], [Good], [Bad], and [Skip] using plain
// scalar fields.
type ClassifyOptions struct {
	// Term names the classification command token (`"good"`, `"bad"`, `"new"`,
	// `"old"`, `"skip"`, or custom term). When empty, Verdict selects the
	// active term.
	Term           string
	Verdict        revbisect.Verdict
	Revisions      []string
	CommitIDs      []object.ID
	PathSelector   diff.Selector
	AllowEmptyGood bool
	RevParse       revparse.ResolveOptions
	Actor          opt.Val[object.Identity]
	Filter         worktree.Filter
	ReadOnly       worktree.ReadOnlyRule
	PathValidator  index.EntryValidator
	LockWaitBound  time.Duration
}

// DefaultClassifyOptions returns baseline [ClassifyOptions].
func DefaultClassifyOptions() ClassifyOptions {
	return ClassifyOptions{
		RevParse: revparse.DefaultResolveOptions(),
	}
}

// Bad classifies zero or one revision (defaulting to `BISECT_HEAD` or
// [Target.HeadRef]) with the session's bad/new term and advances.
func Bad(ctx context.Context, target Target, opts ClassifyOptions) (TransitionOutcome, error) {
	if ctx == nil {
		panic("bisect: nil context.Context in Bad is misuse")
	}
	if opts.Verdict != "" && opts.Verdict != revbisect.VerdictBad {
		return TransitionOutcome{}, &InvalidOptionsError{
			Operation: "Bad",
			Option:    "Verdict",
			Value:     string(opts.Verdict),
			Reason:    "Verdict conflicts with Bad",
		}
	}
	opts.Verdict = revbisect.VerdictBad
	return Classify(ctx, target, opts)
}

// Good classifies zero or more revisions (defaulting to `BISECT_HEAD` or
// [Target.HeadRef]) with the session's good/old term and advances.
func Good(ctx context.Context, target Target, opts ClassifyOptions) (TransitionOutcome, error) {
	if ctx == nil {
		panic("bisect: nil context.Context in Good is misuse")
	}
	if opts.Verdict != "" && opts.Verdict != revbisect.VerdictGood {
		return TransitionOutcome{}, &InvalidOptionsError{
			Operation: "Good",
			Option:    "Verdict",
			Value:     string(opts.Verdict),
			Reason:    "Verdict conflicts with Good",
		}
	}
	opts.Verdict = revbisect.VerdictGood
	return Classify(ctx, target, opts)
}

// Skip classifies zero or more revisions or revision ranges (`A..B`, `A...B`)
// as skipped and advances.
func Skip(ctx context.Context, target Target, opts ClassifyOptions) (TransitionOutcome, error) {
	if ctx == nil {
		panic("bisect: nil context.Context in Skip is misuse")
	}
	if opts.Term != "" && opts.Term != "skip" {
		return TransitionOutcome{}, &InvalidOptionsError{
			Operation: "Skip",
			Option:    "Term",
			Value:     opts.Term,
			Reason:    "Term conflicts with Skip",
		}
	}
	if opts.Verdict != "" && opts.Verdict != revbisect.VerdictSkip {
		return TransitionOutcome{}, &InvalidOptionsError{
			Operation: "Skip",
			Option:    "Verdict",
			Value:     string(opts.Verdict),
			Reason:    "Verdict conflicts with Skip",
		}
	}
	opts.Term = "skip"
	opts.Verdict = revbisect.VerdictSkip
	return Classify(ctx, target, opts)
}

// Classify resolves operands (expanding skip ranges via `revision.Walk`),
// validates term vocabulary rules, submits `refs/bisect/*` updates as a single
// repository batch, invalidates `BISECT_ANCESTORS_OK` and `BISECT_EXPECTED_REV`
// when any classified commit differs from the expected commit, appends native
// `BISECT_LOG` records, and advances.
func Classify(ctx context.Context, target Target, opts ClassifyOptions) (TransitionOutcome, error) {
	if ctx == nil {
		panic("bisect: nil context.Context in Classify is misuse")
	}
	if err := checkTargetReady(ctx, "Classify", target, opts.LockWaitBound); err != nil {
		return TransitionOutcome{}, err
	}
	format, err := validateTargetCapabilities("Classify", target, true)
	if err != nil {
		return TransitionOutcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return TransitionOutcome{}, err
	}

	stTree, refs, closer, err := openTargetState(ctx, "Classify", target)
	if err != nil {
		return TransitionOutcome{}, err
	}
	natSt, err := readBisectSnapshot(ctx, stTree, refs, target)
	if closer != nil {
		_ = closer.Close()
	}
	if err != nil {
		return TransitionOutcome{}, err
	}
	if natSt.Bisect == nil {
		return TransitionOutcome{}, &PreconditionError{
			Operation: "Classify",
			Rule:      "active-bisect",
			Reason:    "no bisection is in progress",
		}
	}
	bs := natSt.Bisect
	curTerms := (revbisect.Terms{Bad: bs.BadTerm, Good: bs.GoodTerm}).Effective()

	var verdict revbisect.Verdict
	resolvedTerms := curTerms
	writeNewTerms := false
	if opts.Term != "" {
		verdict, resolvedTerms, writeNewTerms, err = ResolveCommandTerm(curTerms, bs.HasTerms, opts.Term)
		if err != nil {
			return TransitionOutcome{}, err
		}
		if opts.Verdict != "" && opts.Verdict != verdict {
			return TransitionOutcome{}, &InvalidOptionsError{
				Operation: "Classify",
				Option:    "Term",
				Value:     opts.Term,
				Reason:    fmt.Sprintf("Term %q (%s) conflicts with Verdict %q", opts.Term, verdict, opts.Verdict),
			}
		}
	} else {
		switch opts.Verdict {
		case revbisect.VerdictBad, revbisect.VerdictGood, revbisect.VerdictSkip:
			verdict = opts.Verdict
			writeNewTerms = !bs.HasTerms && verdict != revbisect.VerdictSkip
		default:
			return TransitionOutcome{}, &InvalidOptionsError{
				Operation: "Classify",
				Option:    "Verdict",
				Value:     string(opts.Verdict),
				Reason:    "verdict must be good, bad, or skip",
			}
		}
	}

	totalOperands := len(opts.CommitIDs) + len(opts.Revisions)
	if verdict == revbisect.VerdictBad && totalOperands > 1 {
		return TransitionOutcome{}, &InvalidOptionsError{
			Operation: "Classify",
			Option:    "Revisions",
			Reason:    "at most one bad operand may be supplied",
		}
	}

	objs := effectiveObjects(target)
	var commits []object.Commit
	var operands []string

	if totalOperands == 0 {
		if bs.BisectHead.IsSet() {
			c, rErr := resolveCommitOperand(ctx, target.HeadRef(), objs, refs, format, "BISECT_HEAD", opts.RevParse)
			if rErr != nil {
				return TransitionOutcome{}, rErr
			}
			commits = append(commits, c)
			operands = append(operands, strings.ToLower(c.ID().String()))
		} else if head := target.HeadRef(); head.String() == "HEAD" {
			c, rErr := resolveCommitOperand(ctx, target.HeadRef(), objs, refs, format, "HEAD", opts.RevParse)
			if rErr != nil {
				return TransitionOutcome{}, rErr
			}
			commits = append(commits, c)
			operands = append(operands, strings.ToLower(c.ID().String()))
		} else {
			res, rErr := reference.Resolve(ctx, refs, head)
			if rErr != nil {
				if errors.Is(rErr, reference.ErrNotExist) {
					return TransitionOutcome{}, &revision.UnknownRevisionError{Expression: head.String(), Operand: head.String(), Reason: rErr.Error()}
				}
				return TransitionOutcome{}, rErr
			}
			if res.Unborn || !res.ID.IsSet() {
				return TransitionOutcome{}, &revision.UnknownRevisionError{Expression: head.String(), Operand: head.String(), Reason: "unborn reference"}
			}
			co, oErr := objs.Object(ctx, res.ID)
			if oErr != nil {
				if errors.Is(oErr, object.ErrNotFound) {
					return TransitionOutcome{}, &revision.UnknownRevisionError{Expression: head.String(), Operand: head.String(), Reason: oErr.Error()}
				}
				return TransitionOutcome{}, oErr
			}
			c, pErr := revision.PeelToCommit(ctx, object.BindReader(co, objs))
			if pErr != nil {
				return TransitionOutcome{}, pErr
			}
			boundC := object.BindReader(c, objs).(object.Commit)
			commits = append(commits, boundC)
			operands = append(operands, strings.ToLower(boundC.ID().String()))
		}
	} else {
		var expErr error
		commits, operands, expErr = expandClassifyOperands(ctx, "Classify", target.HeadRef(), objs, refs, format, verdict, opts.CommitIDs, opts.Revisions, opts.RevParse)
		if expErr != nil {
			return TransitionOutcome{}, expErr
		}
	}

	if len(commits) == 0 {
		// Empty skip range (e.g. `A..A`): advance without recording a commit.
		return Next(ctx, target, NextOptions{
			PathSelector:   opts.PathSelector,
			AllowEmptyGood: true,
			Actor:          opts.Actor,
			Filter:         opts.Filter,
			ReadOnly:       opts.ReadOnly,
			PathValidator:  opts.PathValidator,
			LockWaitBound:  opts.LockWaitBound,
		})
	}

	applied := make([]AppliedClassification, len(commits))
	commitIDs := make([]object.ID, len(commits))
	for i, c := range commits {
		subj, sErr := revbisect.ReadCommitSubject(ctx, c)
		if sErr != nil {
			return TransitionOutcome{}, sErr
		}
		var termWord, refName string
		switch verdict {
		case revbisect.VerdictBad:
			termWord = resolvedTerms.Bad
			refName = "refs/bisect/" + resolvedTerms.Bad
		case revbisect.VerdictGood:
			termWord = resolvedTerms.Good
			refName = "refs/bisect/" + resolvedTerms.Good + "-" + strings.ToLower(c.ID().String())
		case revbisect.VerdictSkip:
			termWord = "skip"
			refName = "refs/bisect/skip-" + strings.ToLower(c.ID().String())
		}
		commitIDs[i] = c.ID()
		applied[i] = AppliedClassification{
			Verdict:  verdict,
			Term:     termWord,
			RefName:  refName,
			CommitID: c.ID(),
			Operand:  operands[i],
			Subject:  subj,
		}
	}

	selector, err := compilePathSelector(ctx, bs.Names, opts.PathSelector)
	if err != nil {
		return TransitionOutcome{}, err
	}

	if target.wt != nil {
		var wtVerdict worktree.BisectVerdict
		switch verdict {
		case revbisect.VerdictBad:
			wtVerdict = worktree.BisectMarkBad
		case revbisect.VerdictGood:
			wtVerdict = worktree.BisectMarkGood
		case revbisect.VerdictSkip:
			wtVerdict = worktree.BisectMarkSkip
		}
		stepRes, mErr := target.wt.BisectMark(ctx, worktree.BisectMarkOptions{
			Commits:        commitIDs,
			Operands:       operands,
			Verdict:        wtVerdict,
			Terms:          resolvedTerms,
			EstablishTerms: writeNewTerms,
			NoCheckout:     bs.BisectHead.IsSet(),
			PathSelector:   selector,
			AllowEmptyGood: opts.AllowEmptyGood,
			Actor:          opts.Actor,
			Filter:         opts.Filter,
			ReadOnly:       opts.ReadOnly,
			PathValidator:  opts.PathValidator,
			LockWaitBound:  opts.LockWaitBound,
		})
		out := TransitionOutcome{
			Choice:                 stepRes.Choice,
			Terms:                  resolvedTerms,
			NoCheckout:             bs.BisectHead.IsSet(),
			CheckedOutID:           stepRes.CheckedOutID,
			WrittenPaths:           stepRes.WrittenPaths,
			RemovedPaths:           stepRes.RemovedPaths,
			AppliedClassifications: applied,
		}
		if logRes, lErr := Log(context.WithoutCancel(ctx), target); lErr == nil {
			out.Log = logRes.Raw
		}
		if mErr != nil {
			return out, wrapIfCanceled(ctx, "Classify", out, mErr)
		}
		return maybeAutoResetWhenFound(ctx, target, out, opts.Actor, opts.Filter, opts.ReadOnly, opts.PathValidator, opts.LockWaitBound)
	}

	// Bare / state-tree classification.
	wTree, wRefs, wCloser, err := openTargetState(ctx, "Classify", target)
	if err != nil {
		return TransitionOutcome{}, err
	}
	defer func() {
		if wCloser != nil {
			_ = wCloser.Close()
		}
	}()
	if writeNewTerms {
		if err := wTree.WriteFileAtomic(ctx, "BISECT_TERMS", []byte(resolvedTerms.Bad+"\n"+resolvedTerms.Good+"\n")); err != nil {
			return TransitionOutcome{}, err
		}
	}
	if err := applyBareBisectRefBatch(ctx, wTree, wRefs, format, applied, opts.LockWaitBound); err != nil {
		return TransitionOutcome{}, err
	}
	if bs.ExpectedRev.IsSet() {
		for _, ap := range applied {
			if ap.CommitID != bs.ExpectedRev {
				_ = wTree.RemoveFile(ctx, "BISECT_ANCESTORS_OK")
				if dErr := statefiles.DeleteRootRef(ctx, wRefs, "BISECT_EXPECTED_REV"); dErr != nil {
					return TransitionOutcome{}, dErr
				}
				break
			}
		}
	}
	var logBuf bytes.Buffer
	logBuf.Write(bs.Log)
	var logRecs []revbisect.LogRecord
	for _, ap := range applied {
		logRecs = append(logRecs, revbisect.LogRecord{
			Kind:     revbisect.LogKindClassify,
			Term:     ap.Term,
			CommitID: ap.CommitID,
			Operand:  ap.Operand,
			Subject:  ap.Subject,
		})
	}
	logBuf.Write(revbisect.FormatLog(logRecs))
	if err := wTree.WriteFileAtomic(ctx, "BISECT_LOG", logBuf.Bytes()); err != nil {
		return TransitionOutcome{}, err
	}
	out, advErr := advanceBareState(ctx, target, wTree, wRefs, format, selector, opts.AllowEmptyGood, true, opts.LockWaitBound)
	out.AppliedClassifications = applied
	if advErr != nil {
		return out, wrapIfCanceled(ctx, "Classify", out, advErr)
	}
	return out, nil
}

func expandClassifyOperands(
	ctx context.Context,
	opName string,
	headRef reference.Name,
	objs object.Reader,
	refs reference.Reader,
	format object.Format,
	verdict revbisect.Verdict,
	commitIDs []object.ID,
	specs []string,
	revOpts revparse.ResolveOptions,
) ([]object.Commit, []string, error) {
	refs, revOpts = aliasHeadForRevParse(headRef, refs, revOpts)
	var commits []object.Commit
	var operands []string
	for _, cid := range commitIDs {
		if err := object.ValidateLookupID(format, cid); err != nil {
			return nil, nil, err
		}
		co, oErr := objs.Object(ctx, cid)
		if oErr != nil {
			return nil, nil, oErr
		}
		pc, pErr := revision.PeelToCommit(ctx, object.BindReader(co, objs))
		if pErr != nil {
			return nil, nil, pErr
		}
		c := object.BindReader(pc, objs).(object.Commit)
		commits = append(commits, c)
		operands = append(operands, strings.ToLower(c.ID().String()))
	}
	for _, spec := range specs {
		res, rErr := revparse.Resolve(ctx, objs, refs, format, spec, revOpts)
		if rErr != nil {
			return nil, nil, rErr
		}
		if res.IsRange {
			if verdict != revbisect.VerdictSkip {
				return nil, nil, &InvalidOptionsError{
					Operation: opName,
					Option:    "Revisions",
					Value:     spec,
					Reason:    "range expressions are only supported for skip",
				}
			}
			_, wErr := revision.Walk(ctx, res.Range.Walk, func(ent revision.WalkEntry) error {
				c := object.BindReader(ent.Commit, objs).(object.Commit)
				commits = append(commits, c)
				operands = append(operands, strings.ToLower(c.ID().String()))
				return nil
			})
			if wErr != nil {
				return nil, nil, wErr
			}
			continue
		}
		co, oErr := objs.Object(ctx, res.Object.ID)
		if oErr != nil {
			return nil, nil, oErr
		}
		pc, pErr := revision.PeelToCommit(ctx, object.BindReader(co, objs))
		if pErr != nil {
			return nil, nil, pErr
		}
		c := object.BindReader(pc, objs).(object.Commit)
		commits = append(commits, c)
		operands = append(operands, strings.ToLower(c.ID().String()))
	}
	return commits, operands, nil
}

// -----------------------------------------------------------------------------
// Next
// -----------------------------------------------------------------------------

// NextOptions configures explicit [Next] using plain scalar fields.
type NextOptions struct {
	PathSelector   diff.Selector
	AllowEmptyGood bool
	Actor          opt.Val[object.Identity]
	Filter         worktree.Filter
	ReadOnly       worktree.ReadOnlyRule
	PathValidator  index.EntryValidator
	LockWaitBound  time.Duration
}

// DefaultNextOptions returns standard [NextOptions].
func DefaultNextOptions() NextOptions {
	return NextOptions{}
}

// Next computes the next bisection choice, refusing missing endpoints with
// [*PreconditionError] unless `AllowEmptyGood` authorizes root search, records
// `BISECT_EXPECTED_REV` before moving `HEAD` or `BISECT_HEAD`, and switches or
// updates `BISECT_HEAD`.
func Next(ctx context.Context, target Target, opts NextOptions) (TransitionOutcome, error) {
	if ctx == nil {
		panic("bisect: nil context.Context in Next is misuse")
	}
	return nextInternal(ctx, target, opts, ResetWhenFoundNone)
}

func nextInternal(ctx context.Context, target Target, opts NextOptions, resetWhenFound ResetWhenFoundMode) (TransitionOutcome, error) {
	if err := checkTargetReady(ctx, "Next", target, opts.LockWaitBound); err != nil {
		return TransitionOutcome{}, err
	}
	format, err := validateTargetCapabilities("Next", target, true)
	if err != nil {
		return TransitionOutcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return TransitionOutcome{}, err
	}

	stTree, refs, closer, err := openTargetState(ctx, "Next", target)
	if err != nil {
		return TransitionOutcome{}, err
	}
	natSt, err := readBisectSnapshot(ctx, stTree, refs, target)
	if closer != nil {
		_ = closer.Close()
	}
	if err != nil {
		return TransitionOutcome{}, err
	}
	if natSt.Bisect == nil {
		return TransitionOutcome{}, &PreconditionError{
			Operation: "Next",
			Rule:      "active-bisect",
			Reason:    "no bisection is in progress",
		}
	}
	bs := natSt.Bisect
	terms := (revbisect.Terms{Bad: bs.BadTerm, Good: bs.GoodTerm}).Effective()
	selector, err := compilePathSelector(ctx, bs.Names, opts.PathSelector)
	if err != nil {
		return TransitionOutcome{}, err
	}

	var out TransitionOutcome
	if target.wt != nil {
		stepRes, nErr := target.wt.BisectNext(ctx, worktree.BisectNextOptions{
			NoCheckout:       bs.BisectHead.IsSet(),
			ResetWhenFound:   resetWhenFound.toWorktreeMode(),
			AppendWaitingLog: false,
			PathSelector:     selector,
			AllowEmptyGood:   opts.AllowEmptyGood,
			Actor:            opts.Actor,
			Filter:           opts.Filter,
			ReadOnly:         opts.ReadOnly,
			PathValidator:    opts.PathValidator,
			LockWaitBound:    opts.LockWaitBound,
		})
		out = TransitionOutcome{
			Choice:       stepRes.Choice,
			Terms:        terms,
			NoCheckout:   bs.BisectHead.IsSet(),
			CheckedOutID: stepRes.CheckedOutID,
			WrittenPaths: stepRes.WrittenPaths,
			RemovedPaths: stepRes.RemovedPaths,
		}
		if logRes, lErr := Log(context.WithoutCancel(ctx), target); lErr == nil {
			out.Log = logRes.Raw
		}
		if nErr != nil {
			return out, wrapIfCanceled(ctx, "Next", out, nErr)
		}
	} else {
		wTree, wRefs, wCloser, oErr := openTargetState(ctx, "Next", target)
		if oErr != nil {
			return TransitionOutcome{}, oErr
		}
		out, err = advanceBareState(ctx, target, wTree, wRefs, format, selector, opts.AllowEmptyGood, false, opts.LockWaitBound)
		if wCloser != nil {
			_ = wCloser.Close()
		}
		if err != nil {
			return out, wrapIfCanceled(ctx, "Next", out, err)
		}
	}

	if out.Choice.Kind == revbisect.ChoiceWaiting {
		return out, &PreconditionError{
			Operation: "Next",
			Rule:      "missing-endpoints",
			Reason:    "both bad and good endpoints are required before next",
		}
	}
	return maybeAutoResetWhenFound(ctx, target, out, opts.Actor, opts.Filter, opts.ReadOnly, opts.PathValidator, opts.LockWaitBound)
}

// -----------------------------------------------------------------------------
// Reset
// -----------------------------------------------------------------------------

// ResetOptions configures [Reset] using plain scalar fields.
type ResetOptions struct {
	Target        string
	TargetCommit  object.ID
	TargetBranch  reference.Name
	RevParse      revparse.ResolveOptions
	Actor         opt.Val[object.Identity]
	Filter        worktree.Filter
	ReadOnly      worktree.ReadOnlyRule
	PathValidator index.EntryValidator
	LockWaitBound time.Duration
}

// DefaultResetOptions returns standard [ResetOptions].
func DefaultResetOptions() ResetOptions {
	return ResetOptions{
		RevParse: revparse.DefaultResolveOptions(),
	}
}

// ResetResult reports the outcome of [Reset].
type ResetResult struct {
	Unchanged      bool
	NoCheckout     bool
	RestoredBranch reference.Name
	RestoredCommit object.ID
	WrittenPaths   []string
	RemovedPaths   []string
}

func authorizeRecordedStartBranch(ctx context.Context, target Target) context.Context {
	stTree, refs, closer, err := openTargetState(ctx, "Reset", target)
	if err != nil {
		return ctx
	}
	natSt, rErr := readBisectSnapshot(ctx, stTree, refs, target)
	if closer != nil {
		_ = closer.Close()
	}
	if rErr != nil || natSt.Bisect == nil {
		return ctx
	}
	bs := natSt.Bisect
	if !bs.StartBranch.IsZero() {
		return reference.WithAllowCheckedOutRefs(ctx, bs.StartBranch)
	}
	if bs.Start != "" {
		if rn, nErr := reference.NewName("refs/heads/" + bs.Start); nErr == nil {
			return reference.WithAllowCheckedOutRefs(ctx, rn)
		}
	}
	return ctx
}

// Reset restores the recorded starting branch/commit (or explicit target)
// before withdrawing bisection-owned `BISECT_*` files and `refs/bisect/*`
// references while leaving any coexisting merge or sequence state untouched.
// When no bisection is active and no explicit target was supplied, Reset
// returns `ResetResult{Unchanged: true}`.
func Reset(ctx context.Context, target Target, opts ResetOptions) (ResetResult, error) {
	if ctx == nil {
		panic("bisect: nil context.Context in Reset is misuse")
	}
	targetSelectors := 0
	if opts.Target != "" {
		targetSelectors++
	}
	if opts.TargetCommit.IsSet() {
		targetSelectors++
	}
	if !opts.TargetBranch.IsZero() {
		targetSelectors++
	}
	if targetSelectors > 1 {
		return ResetResult{}, &InvalidOptionsError{
			Operation: "Reset",
			Option:    "Target",
			Reason:    "at most one of Target, TargetCommit, or TargetBranch may be specified",
		}
	}
	if err := checkTargetReady(ctx, "Reset", target, opts.LockWaitBound); err != nil {
		return ResetResult{}, err
	}
	hasExplicit := targetSelectors > 0
	format, err := validateTargetCapabilities("Reset", target, hasExplicit)
	if err != nil {
		return ResetResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ResetResult{}, err
	}

	stTree, refs, closer, err := openTargetState(ctx, "Reset", target)
	if err != nil {
		return ResetResult{}, err
	}
	natSt, err := readBisectSnapshot(ctx, stTree, refs, target)
	if closer != nil {
		_ = closer.Close()
	}
	if err != nil {
		return ResetResult{}, err
	}

	var resolvedBranch reference.Name
	var resolvedCommit object.ID
	if !opts.TargetBranch.IsZero() {
		resolvedBranch = opts.TargetBranch
		if target.wt == nil {
			res, rErr := reference.Resolve(ctx, refs, resolvedBranch)
			if rErr != nil {
				return ResetResult{}, rErr
			}
			if res.Unborn || !res.ID.IsSet() {
				return ResetResult{}, &reference.NotExistError{Name: resolvedBranch}
			}
			resolvedCommit = res.ID
		}
	} else if opts.TargetCommit.IsSet() {
		if err := object.ValidateLookupID(format, opts.TargetCommit); err != nil {
			return ResetResult{}, err
		}
		resolvedCommit = opts.TargetCommit
	} else if opts.Target != "" {
		objs := effectiveObjects(target)
		if objs == nil {
			return ResetResult{}, &object.CapabilityUnavailableError{
				Capability: "object.Reader",
				Subject:    "bisect.Reset",
			}
		}
		// Check if opts.Target names a local branch (`refs/heads/<Target>`) or full `refs/heads/...` so branch reattachment matches `checkout <branch>`.
		if strings.HasPrefix(opts.Target, "refs/heads/") {
			if rn, nErr := reference.NewName(opts.Target); nErr == nil {
				if res, lErr := reference.Resolve(ctx, refs, rn); lErr == nil && !res.Unborn && res.ID.IsSet() {
					resolvedBranch = rn
					resolvedCommit = res.ID
				}
			}
		} else if rn, nErr := reference.NewName("refs/heads/" + opts.Target); nErr == nil {
			if res, lErr := reference.Resolve(ctx, refs, rn); lErr == nil && !res.Unborn && res.ID.IsSet() {
				resolvedBranch = rn
				resolvedCommit = res.ID
			}
		}
		if !resolvedCommit.IsSet() {
			c, rErr := resolveCommitOperand(ctx, target.HeadRef(), objs, refs, format, opts.Target, opts.RevParse)
			if rErr != nil {
				return ResetResult{}, rErr
			}
			resolvedCommit = c.ID()
		}
	}
	if resolvedCommit.IsSet() && (target.wt == nil) {
		objs := effectiveObjects(target)
		if objs == nil {
			return ResetResult{}, &object.CapabilityUnavailableError{
				Capability: "object.Reader",
				Subject:    "bisect.Reset",
			}
		}
		co, oErr := objs.Object(ctx, resolvedCommit)
		if oErr != nil {
			return ResetResult{}, oErr
		}
		peeled, pErr := revision.PeelToCommit(ctx, object.BindReader(co, objs))
		if pErr != nil {
			return ResetResult{}, pErr
		}
		resolvedCommit = peeled.ID()
	}

	if natSt.Bisect == nil && !hasExplicit {
		return ResetResult{Unchanged: true}, nil
	}
	if natSt.Bisect == nil {
		return ResetResult{}, &PreconditionError{
			Operation: "Reset",
			Rule:      "active-bisect",
			Reason:    "no bisection is in progress",
		}
	}

	if target.wt != nil {
		resetCtx := authorizeRecordedStartBranch(ctx, target)
		if !resolvedBranch.IsZero() {
			resetCtx = reference.WithAllowCheckedOutRefs(resetCtx, resolvedBranch)
		}
		det, rErr := target.wt.BisectResetDetailed(resetCtx, worktree.BisectResetOptions{
			TargetBranch:  resolvedBranch,
			TargetCommit:  resolvedCommit,
			Actor:         opts.Actor,
			Filter:        opts.Filter,
			ReadOnly:      opts.ReadOnly,
			PathValidator: opts.PathValidator,
			LockWaitBound: opts.LockWaitBound,
		})
		if rErr != nil {
			return ResetResult{}, wrapWorktreeErr("Reset", rErr)
		}
		return ResetResult{
			NoCheckout:     det.NoCheckout,
			RestoredBranch: det.RestoredBranch,
			RestoredCommit: det.RestoredCommit,
			WrittenPaths:   det.WrittenPaths,
			RemovedPaths:   det.RemovedPaths,
		}, nil
	}

	// Bare / no-checkout state-tree reset.
	wTree, wRefs, wCloser, err := openTargetState(ctx, "Reset", target)
	if err != nil {
		return ResetResult{}, err
	}
	defer func() {
		if wCloser != nil {
			_ = wCloser.Close()
		}
	}()
	if err := statefiles.ClearBisectState(ctx, wTree, wRefs); err != nil {
		return ResetResult{}, err
	}
	return ResetResult{
		NoCheckout:     true,
		RestoredBranch: resolvedBranch,
		RestoredCommit: resolvedCommit,
	}, nil
}

func maybeAutoResetWhenFound(
	ctx context.Context,
	target Target,
	out TransitionOutcome,
	actor opt.Val[object.Identity],
	flt worktree.Filter,
	ro worktree.ReadOnlyRule,
	pv index.EntryValidator,
	waitBound time.Duration,
) (TransitionOutcome, error) {
	if out.Choice.Kind != revbisect.ChoiceFirstBad || out.NoCheckout {
		return out, nil
	}
	stTree, refs, closer, err := openTargetState(ctx, "ResetWhenFound", target)
	if err != nil {
		return out, err
	}
	natSt, rErr := readBisectSnapshot(ctx, stTree, refs, target)
	if closer != nil {
		_ = closer.Close()
	}
	if rErr != nil || natSt.Bisect == nil || natSt.Bisect.ResetWhenFound == "" {
		return out, rErr
	}
	mode, pErr := ParseResetWhenFound(natSt.Bisect.ResetWhenFound)
	if pErr != nil {
		return out, pErr
	}
	rOpts := DefaultResetOptions()
	rOpts.Actor = actor
	rOpts.Filter = flt
	rOpts.ReadOnly = ro
	rOpts.PathValidator = pv
	rOpts.LockWaitBound = waitBound
	if mode == ResetWhenFoundFound && out.Choice.Candidate != nil {
		rOpts.TargetCommit = out.Choice.Candidate.ID()
	}
	rRes, err := Reset(ctx, target, rOpts)
	if err != nil {
		return out, err
	}
	out.AutoReset = &rRes
	return out, nil
}

// -----------------------------------------------------------------------------
// Replay
// -----------------------------------------------------------------------------

// ReplayOptions configures [Replay] using plain scalar fields.
type ReplayOptions struct {
	PathSelector  diff.Selector
	RevParse      revparse.ResolveOptions
	Actor         opt.Val[object.Identity]
	Filter        worktree.Filter
	ReadOnly      worktree.ReadOnlyRule
	PathValidator index.EntryValidator
	LockWaitBound time.Duration
}

// DefaultReplayOptions returns standard [ReplayOptions].
func DefaultReplayOptions() ReplayOptions {
	return ReplayOptions{
		RevParse: revparse.DefaultResolveOptions(),
	}
}

// ReplayResult reports the completed step outcomes and final choice produced by
// [Replay].
type ReplayResult struct {
	ResetPrior bool
	Steps      []TransitionOutcome
	Final      TransitionOutcome
}

func parseStartReplayArgv(argv []string) (StartOptions, error) {
	sOpts := DefaultStartOptions()
	hasDoubleDash := slices.Contains(argv, "--")

	i := 0
	for i < len(argv) {
		arg := argv[i]
		if arg == "--" {
			i++
			break
		}
		switch {
		case arg == "--no-checkout":
			sOpts.NoCheckout = true
			i++
		case arg == "--first-parent":
			sOpts.FirstParent = true
			i++
		case arg == "--reset-when-found":
			sOpts.ResetWhenFound = ResetWhenFoundOriginal
			i++
		case strings.HasPrefix(arg, "--reset-when-found="):
			m, err := ParseResetWhenFound(strings.TrimPrefix(arg, "--reset-when-found="))
			if err != nil {
				return StartOptions{}, err
			}
			sOpts.ResetWhenFound = m
			i++
		case arg == "--term-good" || arg == "--term-old":
			if i+1 >= len(argv) {
				return StartOptions{}, &InvalidOptionsError{Operation: "Replay", Option: arg, Reason: "missing term value"}
			}
			if err := CheckTermFormat(argv[i+1], "good"); err != nil {
				return StartOptions{}, err
			}
			sOpts.Terms.Good = argv[i+1]
			i += 2
		case strings.HasPrefix(arg, "--term-good="):
			val := strings.TrimPrefix(arg, "--term-good=")
			if err := CheckTermFormat(val, "good"); err != nil {
				return StartOptions{}, err
			}
			sOpts.Terms.Good = val
			i++
		case strings.HasPrefix(arg, "--term-old="):
			val := strings.TrimPrefix(arg, "--term-old=")
			if err := CheckTermFormat(val, "good"); err != nil {
				return StartOptions{}, err
			}
			sOpts.Terms.Good = val
			i++
		case arg == "--term-bad" || arg == "--term-new":
			if i+1 >= len(argv) {
				return StartOptions{}, &InvalidOptionsError{Operation: "Replay", Option: arg, Reason: "missing term value"}
			}
			if err := CheckTermFormat(argv[i+1], "bad"); err != nil {
				return StartOptions{}, err
			}
			sOpts.Terms.Bad = argv[i+1]
			i += 2
		case strings.HasPrefix(arg, "--term-bad="):
			val := strings.TrimPrefix(arg, "--term-bad=")
			if err := CheckTermFormat(val, "bad"); err != nil {
				return StartOptions{}, err
			}
			sOpts.Terms.Bad = val
			i++
		case strings.HasPrefix(arg, "--term-new="):
			val := strings.TrimPrefix(arg, "--term-new=")
			if err := CheckTermFormat(val, "bad"); err != nil {
				return StartOptions{}, err
			}
			sOpts.Terms.Bad = val
			i++
		case strings.HasPrefix(arg, "--"):
			return StartOptions{}, &InvalidOptionsError{
				Operation: "Replay",
				Option:    "Start",
				Value:     arg,
				Reason:    fmt.Sprintf("unrecognized start option %q in replay log", arg),
			}
		default:
			if hasDoubleDash {
				if sOpts.Bad == "" {
					sOpts.Bad = arg
				} else {
					sOpts.Good = append(sOpts.Good, arg)
				}
				i++
				continue
			}
			// Without `--`, replay records either revisions or trailing pathspecs;
			// commit resolution check happens in Replay before mutating state.
			if sOpts.Bad == "" {
				sOpts.Bad = arg
			} else {
				sOpts.Good = append(sOpts.Good, arg)
			}
			i++
		}
	}
	if i < len(argv) {
		sOpts.Pathspecs = slices.Clone(argv[i:])
	}
	if len(argv) == 0 {
		sOpts.StartLogArgs = []string{}
	} else {
		sOpts.StartLogArgs = slices.Clone(argv)
	}
	return sOpts, nil
}

// Replay decodes native `BISECT_LOG` text strictly as structured data (never
// executing a shell), rejects empty logs or unsupported subcommands with
// [*InvalidOptionsError], resets any active bisection, applies recorded
// `start`, `terms`, and classifications in order, and advances at completion.
func Replay(ctx context.Context, target Target, logBytes []byte, opts ReplayOptions) (ReplayResult, error) {
	if ctx == nil {
		panic("bisect: nil context.Context in Replay is misuse")
	}
	if err := checkTargetReady(ctx, "Replay", target, opts.LockWaitBound); err != nil {
		return ReplayResult{}, err
	}
	format, err := validateTargetCapabilities("Replay", target, true)
	if err != nil {
		return ReplayResult{}, err
	}
	if len(bytes.TrimSpace(logBytes)) == 0 {
		return ReplayResult{}, &InvalidOptionsError{
			Operation: "Replay",
			Option:    "Log",
			Reason:    "empty bisection replay log",
		}
	}

	type replayCmd struct {
		cmd     string
		argTail string
		argv    []string
	}
	var parsed []replayCmd
	for _, rawLine := range strings.SplitAfter(string(logBytes), "\n") {
		line := trimLogLineEnd(rawLine)
		cmd, argTail, isCmd := parseCommandLine(line)
		if !isCmd {
			continue
		}
		if cmd == "" {
			return ReplayResult{}, &InvalidOptionsError{
				Operation: "Replay",
				Option:    "Command",
				Reason:    "missing git bisect subcommand in replay log",
			}
		}
		argv, aErr := splitQuotedOrBareArgv("Replay", argTail)
		if aErr != nil {
			return ReplayResult{}, aErr
		}
		if cmd == "terms" && len(argv) > 1 {
			return ReplayResult{}, &InvalidOptionsError{
				Operation: "Replay",
				Option:    "terms",
				Value:     argTail,
				Reason:    "git bisect terms accepts at most 1 option",
			}
		}
		if cmd == "terms" && len(argv) == 1 {
			switch argv[0] {
			case "--term-good", "--term-old", "--term-bad", "--term-new":
			default:
				return ReplayResult{}, &InvalidOptionsError{
					Operation: "Replay",
					Option:    "terms",
					Value:     argv[0],
					Reason:    "unsupported git bisect terms option",
				}
			}
		}
		// Reject known non-replay subcommands upfront as invalid porcelain options.
		switch cmd {
		case "help", "next", "reset", "visualize", "view", "replay", "log", "run":
			return ReplayResult{}, &InvalidOptionsError{
				Operation: "Replay",
				Option:    "Command",
				Value:     cmd,
				Reason:    fmt.Sprintf("unsupported replay command %q", cmd),
			}
		}
		parsed = append(parsed, replayCmd{cmd: cmd, argTail: argTail, argv: argv})
	}
	if len(parsed) == 0 {
		return ReplayResult{}, &InvalidOptionsError{
			Operation: "Replay",
			Option:    "Log",
			Reason:    "replay log contains no git bisect commands",
		}
	}
	if err := ctx.Err(); err != nil {
		return ReplayResult{}, err
	}

	var out ReplayResult
	rRes, rErr := Reset(ctx, target, ResetOptions{
		RevParse:      opts.RevParse,
		Actor:         opts.Actor,
		Filter:        opts.Filter,
		ReadOnly:      opts.ReadOnly,
		PathValidator: opts.PathValidator,
		LockWaitBound: opts.LockWaitBound,
	})
	if rErr != nil {
		return out, rErr
	}
	out.ResetPrior = !rRes.Unchanged

	objs := effectiveObjects(target)
	refs := effectiveReferences(target)

	// Replay applies start/terms and accumulates classification writes in order
	// before a single final automatic advancement.
	started := false
	classifiedSinceStart := false
	for _, item := range parsed {
		if cErr := ctx.Err(); cErr != nil {
			return out, wrapIfCanceled(ctx, "Replay", out.Final, cErr)
		}
		switch item.cmd {
		case "start":
			sOpts, pErr := parseStartReplayArgv(item.argv)
			if pErr != nil {
				return out, pErr
			}
			// Disambiguate unseparated revisions vs pathspecs when `--` was omitted.
			if !slices.Contains(item.argv, "--") && (sOpts.Bad != "" || len(sOpts.Good) > 0) {
				allPos := append([]string{sOpts.Bad}, sOpts.Good...)
				sOpts.Bad = ""
				sOpts.Good = nil
				for idx, cand := range allPos {
					if _, cErr := resolveCommitOperand(ctx, target.HeadRef(), objs, refs, format, cand, opts.RevParse); cErr == nil {
						if sOpts.Bad == "" {
							sOpts.Bad = cand
						} else {
							sOpts.Good = append(sOpts.Good, cand)
						}
					} else {
						sOpts.Pathspecs = append(slices.Clone(allPos[idx:]), sOpts.Pathspecs...)
						break
					}
				}
			}
			sOpts.PathSelector = opts.PathSelector
			sOpts.RevParse = opts.RevParse
			sOpts.Actor = opts.Actor
			sOpts.Filter = opts.Filter
			sOpts.ReadOnly = opts.ReadOnly
			sOpts.PathValidator = opts.PathValidator
			sOpts.LockWaitBound = opts.LockWaitBound
			stepOut, sErr := startWithoutAutoAdvanceForReplay(ctx, target, format, sOpts)
			if sErr != nil {
				return out, sErr
			}
			out.Steps = append(out.Steps, stepOut)
			out.Final = stepOut
			started = true
			classifiedSinceStart = false

		case "terms":
			if _, tErr := Terms(ctx, target); tErr != nil {
				return out, tErr
			}

		default:
			if len(item.argv) == 0 {
				return out, &InvalidOptionsError{
					Operation: "Replay",
					Option:    "Operand",
					Value:     item.cmd,
					Reason:    "missing revision operand in replay classification line",
				}
			}
			stepOut, cErr := recordReplayClassificationWithoutAdvance(ctx, target, format, item.cmd, item.argv, opts)
			if cErr != nil {
				return out, cErr
			}
			out.Steps = append(out.Steps, stepOut)
			out.Final = stepOut
			classifiedSinceStart = true
		}
	}

	if !started {
		stTree, sRefs, closer, oErr := openTargetState(ctx, "Replay", target)
		if oErr != nil {
			return out, oErr
		}
		natSt, rErr := readBisectSnapshot(ctx, stTree, sRefs, target)
		if closer != nil {
			_ = closer.Close()
		}
		if rErr != nil {
			return out, rErr
		}
		if natSt.Bisect == nil {
			return out, &PreconditionError{
				Operation: "Replay",
				Rule:      "active-bisect",
				Reason:    "replay log did not start a bisection session",
			}
		}
	}

	// Final automatic advancement after replaying all lines. When `start` was the
	// final mutating line, `startInternal` already performed initial advancement
	// without duplicate terminal log records; run only `maybeAutoResetWhenFound` on
	// `out.Final`.
	if !classifiedSinceStart {
		finalOut, rErr := maybeAutoResetWhenFound(ctx, target, out.Final, opts.Actor, opts.Filter, opts.ReadOnly, opts.PathValidator, opts.LockWaitBound)
		out.Final = finalOut
		return out, rErr
	}
	finalOut, advErr := autoAdvanceAfterReplay(ctx, target, format, opts)
	out.Final = finalOut
	if advErr != nil {
		return out, advErr
	}
	return out, nil
}

func startWithoutAutoAdvanceForReplay(ctx context.Context, target Target, _ object.Format, opts StartOptions) (TransitionOutcome, error) {
	return startInternal(ctx, target, opts, true)
}

func recordReplayClassificationWithoutAdvance(
	ctx context.Context,
	target Target,
	format object.Format,
	cmd string,
	argv []string,
	opts ReplayOptions,
) (TransitionOutcome, error) {
	stTree, refs, closer, err := openTargetState(ctx, "Replay", target)
	if err != nil {
		return TransitionOutcome{}, err
	}
	natSt, err := readBisectSnapshot(ctx, stTree, refs, target)
	if closer != nil {
		_ = closer.Close()
	}
	if err != nil {
		return TransitionOutcome{}, err
	}
	if natSt.Bisect == nil {
		return TransitionOutcome{}, &PreconditionError{
			Operation: "Replay",
			Rule:      "active-bisect",
			Reason:    "replay classification before git bisect start",
		}
	}
	bs := natSt.Bisect
	curTerms := (revbisect.Terms{Bad: bs.BadTerm, Good: bs.GoodTerm}).Effective()
	verdict, resolvedTerms, writeTerms, err := ResolveCommandTerm(curTerms, bs.HasTerms, cmd)
	if err != nil {
		return TransitionOutcome{}, err
	}
	if verdict == revbisect.VerdictBad && len(argv) > 1 {
		return TransitionOutcome{}, &InvalidOptionsError{
			Operation: "Replay",
			Option:    cmd,
			Reason:    "at most one bad operand is permitted",
		}
	}
	objs := effectiveObjects(target)
	commits, operands, err := expandClassifyOperands(ctx, "Replay", target.HeadRef(), objs, refs, format, verdict, nil, argv, opts.RevParse)
	if err != nil {
		return TransitionOutcome{}, err
	}
	if len(commits) == 0 {
		return TransitionOutcome{
			Terms:      resolvedTerms,
			NoCheckout: bs.BisectHead.IsSet() || target.wt == nil,
			Log:        slices.Clone(bs.Log),
		}, nil
	}

	applied := make([]AppliedClassification, len(commits))
	commitIDs := make([]object.ID, len(commits))
	for i, c := range commits {
		subj, sErr := revbisect.ReadCommitSubject(ctx, c)
		if sErr != nil {
			return TransitionOutcome{}, sErr
		}
		var termWord, refName string
		switch verdict {
		case revbisect.VerdictBad:
			termWord = resolvedTerms.Bad
			refName = "refs/bisect/" + resolvedTerms.Bad
		case revbisect.VerdictGood:
			termWord = resolvedTerms.Good
			refName = "refs/bisect/" + resolvedTerms.Good + "-" + strings.ToLower(c.ID().String())
		case revbisect.VerdictSkip:
			termWord = "skip"
			refName = "refs/bisect/skip-" + strings.ToLower(c.ID().String())
		}
		commitIDs[i] = c.ID()
		applied[i] = AppliedClassification{
			Verdict:  verdict,
			Term:     termWord,
			RefName:  refName,
			CommitID: c.ID(),
			Operand:  operands[i],
			Subject:  subj,
		}
	}

	if target.wt != nil {
		var wtVerdict worktree.BisectVerdict
		switch verdict {
		case revbisect.VerdictBad:
			wtVerdict = worktree.BisectMarkBad
		case revbisect.VerdictGood:
			wtVerdict = worktree.BisectMarkGood
		case revbisect.VerdictSkip:
			wtVerdict = worktree.BisectMarkSkip
		}
		if _, mErr := target.wt.BisectMark(ctx, worktree.BisectMarkOptions{
			Commits:        commitIDs,
			Operands:       operands,
			Verdict:        wtVerdict,
			Terms:          resolvedTerms,
			EstablishTerms: writeTerms,
			RecordOnly:     true,
			NoCheckout:     bs.BisectHead.IsSet(),
			Actor:          opts.Actor,
			Filter:         opts.Filter,
			ReadOnly:       opts.ReadOnly,
			PathValidator:  opts.PathValidator,
			LockWaitBound:  opts.LockWaitBound,
		}); mErr != nil {
			return TransitionOutcome{}, wrapIfCanceled(ctx, "Replay", TransitionOutcome{}, mErr)
		}
		var rawLog []byte
		if logRes, lErr := Log(context.WithoutCancel(ctx), target); lErr == nil {
			rawLog = logRes.Raw
		}
		return TransitionOutcome{
			Terms:                  resolvedTerms,
			NoCheckout:             bs.BisectHead.IsSet(),
			AppliedClassifications: applied,
			Log:                    rawLog,
		}, nil
	}

	wTree, wRefs, wCloser, err := openTargetState(ctx, "Replay", target)
	if err != nil {
		return TransitionOutcome{}, err
	}
	defer func() {
		if wCloser != nil {
			_ = wCloser.Close()
		}
	}()
	if writeTerms {
		if err := wTree.WriteFileAtomic(ctx, "BISECT_TERMS", []byte(resolvedTerms.Bad+"\n"+resolvedTerms.Good+"\n")); err != nil {
			return TransitionOutcome{}, err
		}
	}
	if err := applyBareBisectRefBatch(ctx, wTree, wRefs, format, applied, opts.LockWaitBound); err != nil {
		return TransitionOutcome{}, err
	}
	// if any replayed commit differs from ExpectedRev, invalidate
	// BISECT_ANCESTORS_OK and BISECT_EXPECTED_REV before subsequent choice!
	if bs.ExpectedRev.IsSet() {
		for _, ap := range applied {
			if ap.CommitID != bs.ExpectedRev {
				_ = wTree.RemoveFile(ctx, "BISECT_ANCESTORS_OK")
				if dErr := statefiles.DeleteRootRef(ctx, wRefs, "BISECT_EXPECTED_REV"); dErr != nil {
					return TransitionOutcome{}, dErr
				}
				break
			}
		}
	}
	var logBuf bytes.Buffer
	logBuf.Write(bs.Log)
	var recs []revbisect.LogRecord
	for _, ap := range applied {
		recs = append(recs, revbisect.LogRecord{
			Kind:     revbisect.LogKindClassify,
			Term:     ap.Term,
			CommitID: ap.CommitID,
			Operand:  ap.Operand,
			Subject:  ap.Subject,
		})
	}
	logBuf.Write(revbisect.FormatLog(recs))
	if err := wTree.WriteFileAtomic(ctx, "BISECT_LOG", logBuf.Bytes()); err != nil {
		return TransitionOutcome{}, err
	}
	return TransitionOutcome{
		Terms:                  resolvedTerms,
		NoCheckout:             true,
		AppliedClassifications: applied,
		Log:                    logBuf.Bytes(),
	}, nil
}

func autoAdvanceAfterReplay(ctx context.Context, target Target, format object.Format, opts ReplayOptions) (TransitionOutcome, error) {
	stTree, refs, closer, err := openTargetState(ctx, "Replay", target)
	if err != nil {
		return TransitionOutcome{}, err
	}
	natSt, err := readBisectSnapshot(ctx, stTree, refs, target)
	if closer != nil {
		_ = closer.Close()
	}
	if err != nil {
		return TransitionOutcome{}, err
	}
	if natSt.Bisect == nil {
		return TransitionOutcome{}, &PreconditionError{
			Operation: "Replay",
			Rule:      "active-bisect",
			Reason:    "replay log did not start a bisection session",
		}
	}
	bs := natSt.Bisect
	terms := (revbisect.Terms{Bad: bs.BadTerm, Good: bs.GoodTerm}).Effective()
	selector, err := compilePathSelector(ctx, bs.Names, opts.PathSelector)
	if err != nil {
		return TransitionOutcome{}, err
	}
	if target.wt != nil {
		stepRes, nErr := target.wt.BisectNext(ctx, worktree.BisectNextOptions{
			NoCheckout:       bs.BisectHead.IsSet(),
			AppendWaitingLog: true,
			PathSelector:     selector,
			Actor:            opts.Actor,
			Filter:           opts.Filter,
			ReadOnly:         opts.ReadOnly,
			PathValidator:    opts.PathValidator,
			LockWaitBound:    opts.LockWaitBound,
		})
		out := TransitionOutcome{
			Choice:       stepRes.Choice,
			Terms:        terms,
			NoCheckout:   bs.BisectHead.IsSet(),
			CheckedOutID: stepRes.CheckedOutID,
			WrittenPaths: stepRes.WrittenPaths,
			RemovedPaths: stepRes.RemovedPaths,
		}
		if logRes, lErr := Log(context.WithoutCancel(ctx), target); lErr == nil {
			out.Log = logRes.Raw
		}
		if nErr != nil {
			return out, wrapIfCanceled(ctx, "Replay", out, nErr)
		}
		return maybeAutoResetWhenFound(ctx, target, out, opts.Actor, opts.Filter, opts.ReadOnly, opts.PathValidator, opts.LockWaitBound)
	}
	wTree, wRefs, wCloser, err := openTargetState(ctx, "Replay", target)
	if err != nil {
		return TransitionOutcome{}, err
	}
	defer func() {
		if wCloser != nil {
			_ = wCloser.Close()
		}
	}()
	return advanceBareState(ctx, target, wTree, wRefs, format, selector, false, true, opts.LockWaitBound)
}

// -----------------------------------------------------------------------------
// Run
// -----------------------------------------------------------------------------

// RunOptions configures stateful automated [Run] over a
// [revbisect.TestPredicate] without spawning shell commands or subprocesses.
type RunOptions struct {
	ResetWhenFound ResetWhenFoundMode
	PathSelector   diff.Selector
	Actor          opt.Val[object.Identity]
	Filter         worktree.Filter
	ReadOnly       worktree.ReadOnlyRule
	PathValidator  index.EntryValidator
	LockWaitBound  time.Duration
}

// DefaultRunOptions returns standard [RunOptions].
func DefaultRunOptions() RunOptions {
	return RunOptions{}
}

// RunStep records one candidate evaluation and state transition during [Run].
type RunStep struct {
	Candidate   object.Commit
	TestOutcome revbisect.TestOutcome
	Outcome     TransitionOutcome
}

// RunResult reports the completed steps, stopped/aborted status, and final
// outcome of [Run].
type RunResult struct {
	Aborted        bool
	AbortedCommit  object.Commit
	LastDiagnostic string
	Steps          []RunStep
	Final          TransitionOutcome
}

// Run repeatedly evaluates the current candidate commit using predicate,
// records its `good`, `bad`, or `skip` verdict, and advances until a terminal
// choice, `abort` verdict (returned cleanly with `Aborted: true` while
// retaining state and diagnostics), cancellation, or dependency/test error.
func Run(ctx context.Context, target Target, predicate revbisect.TestPredicate, opts RunOptions) (RunResult, error) {
	if ctx == nil {
		panic("bisect: nil context.Context in Run is misuse")
	}
	if !opts.ResetWhenFound.Valid() {
		return RunResult{}, &InvalidOptionsError{
			Operation: "Run",
			Option:    "ResetWhenFound",
			Reason:    fmt.Sprintf("unknown ResetWhenFoundMode %d", opts.ResetWhenFound),
		}
	}
	if predicate == nil {
		return RunResult{}, &InvalidOptionsError{
			Operation: "Run",
			Option:    "Predicate",
			Reason:    "nil TestPredicate",
		}
	}
	if fn, ok := predicate.(revbisect.TestPredicateFunc); ok && fn == nil {
		return RunResult{}, &InvalidOptionsError{
			Operation: "Run",
			Option:    "Predicate",
			Reason:    "nil TestPredicateFunc",
		}
	}
	if err := checkTargetReady(ctx, "Run", target, opts.LockWaitBound); err != nil {
		return RunResult{}, err
	}
	format, err := validateTargetCapabilities("Run", target, true)
	if err != nil {
		return RunResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return RunResult{}, err
	}

	stTree, refs, closer, err := openTargetState(ctx, "Run", target)
	if err != nil {
		return RunResult{}, err
	}
	natSt, err := readBisectSnapshot(ctx, stTree, refs, target)
	if err != nil {
		if closer != nil {
			_ = closer.Close()
		}
		return RunResult{}, err
	}
	if natSt.Bisect == nil {
		if closer != nil {
			_ = closer.Close()
		}
		return RunResult{}, &PreconditionError{
			Operation: "Run",
			Rule:      "active-bisect",
			Reason:    "no bisection is in progress",
		}
	}
	noCheckout := natSt.Bisect.BisectHead.IsSet() || target.wt == nil
	if closer != nil {
		_ = closer.Close()
	}
	if opts.ResetWhenFound != ResetWhenFoundNone && noCheckout {
		return RunResult{}, &InvalidOptionsError{
			Operation: "Run",
			Option:    "ResetWhenFound",
			Reason:    "reset-when-found cannot be combined with no-checkout",
		}
	}

	// Ensure both bad and good endpoints exist, position the initial candidate, and
	// persist `BISECT_RESET_WHEN_FOUND` atomically under the worktree's operation
	// lock.
	curOut, nErr := nextInternal(ctx, target, NextOptions{
		PathSelector:  opts.PathSelector,
		Actor:         opts.Actor,
		Filter:        opts.Filter,
		ReadOnly:      opts.ReadOnly,
		PathValidator: opts.PathValidator,
		LockWaitBound: opts.LockWaitBound,
	}, opts.ResetWhenFound)
	var res RunResult
	res.Final = curOut
	if nErr != nil {
		return res, nErr
	}

	objs := effectiveObjects(target)
	tested := make(map[object.ID]bool)
	for curOut.Choice.Kind == revbisect.ChoiceNext || curOut.Choice.Kind == revbisect.ChoiceMergeBaseTest {
		cand := object.BindReader(curOut.Choice.Candidate, objs).(object.Commit)
		candID := cand.ID()
		if tested[candID] {
			return res, &revbisect.TestFailedError{
				Candidate: candID,
				Reason:    "automated bisection revisited an already classified candidate",
			}
		}
		tested[candID] = true

		if cErr := ctx.Err(); cErr != nil {
			return res, &CanceledError{
				Operation:     "Run",
				Steps:         slices.Clone(res.Steps),
				CurrentStopID: candID,
				Choice:        curOut.Choice,
				Cause:         cErr,
			}
		}

		tr, tErr := predicate.TestCommit(ctx, cand)
		if tr.Diagnostic != "" {
			res.LastDiagnostic = tr.Diagnostic
			if wTree, _, wCloser, oErr := openTargetState(context.WithoutCancel(ctx), "Run", target); oErr == nil {
				_ = wTree.WriteFileAtomic(context.WithoutCancel(ctx), "BISECT_RUN", []byte(tr.Diagnostic))
				if wCloser != nil {
					_ = wCloser.Close()
				}
			}
		}
		if tErr != nil {
			if cErr := ctx.Err(); cErr != nil && errors.Is(tErr, cErr) {
				return res, &CanceledError{
					Operation:     "Run",
					Steps:         slices.Clone(res.Steps),
					CurrentStopID: candID,
					Choice:        curOut.Choice,
					Cause:         tErr,
				}
			}
			var tfErr *revbisect.TestFailedError
			if errors.As(tErr, &tfErr) {
				return res, tErr
			}
			return res, &revbisect.TestFailedError{
				Candidate: candID,
				Verdict:   tr.Verdict,
				Cause:     tErr,
			}
		}
		if !tr.Verdict.Valid() {
			return res, &revbisect.TestFailedError{
				Candidate: candID,
				Verdict:   tr.Verdict,
				Reason:    fmt.Sprintf("unrecognized test verdict %q", tr.Verdict),
			}
		}
		if tr.Verdict == revbisect.VerdictAbort {
			res.Aborted = true
			res.AbortedCommit = cand
			return res, nil
		}

		cOpts := DefaultClassifyOptions()
		cOpts.Verdict = tr.Verdict
		cOpts.CommitIDs = []object.ID{candID}
		cOpts.PathSelector = opts.PathSelector
		cOpts.Actor = opts.Actor
		cOpts.Filter = opts.Filter
		cOpts.ReadOnly = opts.ReadOnly
		cOpts.PathValidator = opts.PathValidator
		cOpts.LockWaitBound = opts.LockWaitBound

		stepOut, cErr := Classify(ctx, target, cOpts)
		res.Steps = append(res.Steps, RunStep{
			Candidate:   cand,
			TestOutcome: tr,
			Outcome:     stepOut,
		})
		res.Final = stepOut
		if cErr != nil {
			var canc *CanceledError
			if errors.As(cErr, &canc) {
				canc.Steps = slices.Clone(res.Steps)
				return res, canc
			}
			if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(cErr, ctxErr) {
				return res, &CanceledError{
					Operation:              "Run",
					AppliedClassifications: slices.Clone(stepOut.AppliedClassifications),
					Steps:                  slices.Clone(res.Steps),
					CurrentStopID:          stepOut.CheckedOutID,
					Choice:                 stepOut.Choice,
					Cause:                  cErr,
				}
			}
			return res, cErr
		}
		curOut = stepOut
		_ = format
	}

	return res, nil
}

func wrapWorktreeErr(op string, err error) error {
	if err == nil {
		return nil
	}
	var opPre *worktree.OperationPreconditionError
	if errors.As(err, &opPre) && opPre != nil {
		return &PreconditionError{
			Operation: op,
			Rule:      opPre.Precondition,
			Reason:    opPre.Reason,
			Cause:     err,
		}
	}
	return err
}

func wrapIfCanceled(ctx context.Context, op string, out TransitionOutcome, err error) error {
	if err == nil {
		return nil
	}
	var existing *CanceledError
	if errors.As(err, &existing) {
		return err
	}
	if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
		return &CanceledError{
			Operation:              op,
			AppliedClassifications: slices.Clone(out.AppliedClassifications),
			CurrentStopID:          out.CheckedOutID,
			Choice:                 out.Choice,
			Cause:                  err,
		}
	}
	return wrapWorktreeErr(op, err)
}
