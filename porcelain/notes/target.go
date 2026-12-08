package notes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	objnotes "github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

// DefaultNotesRef is the default notes reference (`refs/notes/commits`).
const DefaultNotesRef = "refs/notes/commits"

// Outcome classifies the specialized completion ending of a notes operation.
type Outcome string

const (
	// OutcomeComplete reports that the operation completed its requested read or mutation.
	OutcomeComplete Outcome = "complete"
	// OutcomeUnchanged reports that no note edit marked the tree dirty so no commit was made.
	OutcomeUnchanged Outcome = "unchanged"
	// OutcomeAbsentNote reports a successful inspection where the target object has no note.
	OutcomeAbsentNote Outcome = "absent_note"
	// OutcomeDryRun reports a dry-run prune returning candidate IDs without writes.
	OutcomeDryRun Outcome = "dry_run"
	// OutcomeStoppedConflict reports an installed conflicted notes merge awaiting resolution.
	OutcomeStoppedConflict Outcome = "stopped_conflict"
)

// StepKind identifies a recorded publication or state step.
type StepKind string

const (
	// StepPersistObjects records object persistence to the object store.
	StepPersistObjects StepKind = "persist_objects"
	// StepUpdateReference records moving a notes reference.
	StepUpdateReference StepKind = "update_reference"
	// StepInstallMergeState records installing `.git/NOTES_MERGE_*` conflict state.
	StepInstallMergeState StepKind = "install_merge_state"
	// StepClearMergeState records clearing `.git/NOTES_MERGE_*` state.
	StepClearMergeState StepKind = "clear_merge_state"
)

// PublicationStep records one completed effect step.
type PublicationStep struct {
	Kind           StepKind
	Ref            reference.Name
	OldID          object.ID
	NewID          object.ID
	HistoryMessage string
	PersistedIDs   []object.ID
}

// Event describes an observable notes lifecycle event.
type Event struct {
	Step    StepKind
	Ref     reference.Name
	Message string
	ID      object.ID
}

// EventSink receives optional notes lifecycle events.
type EventSink interface {
	OnNotesEvent(event Event)
}

// EventSinkFunc adapts an ordinary function to [EventSink].
type EventSinkFunc func(event Event)

// OnNotesEvent invokes f(event) when f is non-nil.
func (f EventSinkFunc) OnNotesEvent(event Event) {
	if f == nil {
		return
	}
	f(event)
}

func emitEvent(sink EventSink, step StepKind, ref reference.Name, id object.ID, msg string) {
	if sink == nil {
		return
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return
	}
	sink.OnNotesEvent(Event{
		Step:    step,
		Ref:     ref,
		Message: msg,
		ID:      id,
	})
}

// Target holds the capability-typed object, reference, or worktree dependencies
// for porcelain notes operations with a single source of truth.
type Target struct {
	objs    object.Reader
	refs    reference.Reader
	wt      *worktree.Worktree
	state   statefiles.WritableStateTree
	format  object.Format
	headRef reference.Name
}

// Valid reports whether t holds initialized object and reference readers.
func (t Target) Valid() bool {
	return t.objs != nil && t.refs != nil && t.format.Valid()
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

// Worktree returns the bound [*worktree.Worktree], if any.
func (t Target) Worktree() *worktree.Worktree {
	return t.wt
}

// HeadRef returns the implicit head reference name used when a target object
// revision is omitted (defaulting to `"HEAD"`).
func (t Target) HeadRef() reference.Name {
	if t.headRef.IsZero() {
		return reference.MustNewName("HEAD")
	}
	return t.headRef
}

func effectiveWorktreeHead(wt *worktree.Worktree) reference.Name {
	if wt != nil && !wt.HeadRef().IsZero() {
		return wt.HeadRef()
	}
	return reference.MustNewName("HEAD")
}

// WithHeadRef returns a copy of t resolving omitted object revisions through
// headRef (defaulting to `"HEAD"` when zero), detaching any bound
// [*worktree.Worktree] whose HeadRef differs so t never carries two competing
// head bindings.
func (t Target) WithHeadRef(headRef reference.Name) Target {
	if headRef.IsZero() {
		headRef = reference.MustNewName("HEAD")
	}
	if t.wt != nil && headRef != effectiveWorktreeHead(t.wt) {
		if t.state == nil {
			if wst, ok := t.wt.StateSource().(statefiles.WritableStateTree); ok {
				t.state = wst
			}
		}
		t.wt = nil
	}
	t.headRef = headRef
	return t
}

// ForStores constructs a [Target] from narrow [object.Reader] and
// [reference.Reader] capabilities. Mutating operations unwrap
// [object.Persister] and [reference.Store] on demand.
func ForStores(objs object.Reader, refs reference.Reader, format object.Format) (Target, error) {
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "notes.ForStores",
		}
	}
	if refs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "notes.ForStores",
		}
	}
	if format != object.FormatUnset && !format.Valid() {
		return Target{}, &InvalidOptionsError{
			Operation: "ForStores",
			Option:    "Format",
			Value:     fmt.Sprint(format),
			Reason:    "invalid object.Format",
		}
	}
	fmtUse, err := inferTargetFormat(objs, refs)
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
		objs:    objs,
		refs:    refs,
		format:  fmtUse,
		headRef: reference.MustNewName("HEAD"),
	}, nil
}

// ForRepository constructs a [Target] backed by repo.
func ForRepository(repo *repository.Repository) (Target, error) {
	if repo == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForRepository",
			Option:    "Repository",
			Reason:    "nil *repository.Repository",
		}
	}
	objs := repo.Objects()
	refs := repo.References()
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "notes.ForRepository",
		}
	}
	if refs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "notes.ForRepository",
		}
	}
	fmtUse, err := inferTargetFormat(objs, refs)
	if err != nil {
		return Target{}, err
	}
	if !fmtUse.Valid() {
		fmtUse = cmp.Or(repo.Format(), object.SHA1)
	}
	head := repo.ImplicitHead()
	if head.IsZero() {
		head = reference.MustNewName("HEAD")
	}
	return Target{
		objs:    objs,
		refs:    refs,
		format:  fmtUse,
		headRef: head,
	}, nil
}

// ForWorktree constructs a worktree-backed [Target] deriving objects,
// per-worktree references, and `.git/NOTES_MERGE_*` operation state exclusively
// from wt.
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
			Subject:    "notes.ForWorktree",
		}
	}
	if refs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "notes.ForWorktree",
		}
	}
	fmtUse, err := inferTargetFormat(objs, refs)
	if err != nil {
		return Target{}, err
	}
	if wt.Format().Valid() {
		if fmtUse.Valid() && fmtUse != wt.Format() {
			return Target{}, &object.FormatMismatchError{Expected: wt.Format(), Actual: fmtUse}
		}
		fmtUse = wt.Format()
	}
	if !fmtUse.Valid() {
		fmtUse = object.SHA1
	}
	head := wt.HeadRef()
	if head.IsZero() {
		head = reference.MustNewName("HEAD")
	}
	return Target{
		objs:    objs,
		refs:    refs,
		wt:      wt,
		format:  fmtUse,
		headRef: head,
	}, nil
}

// WithStateTree attaches an explicit [statefiles.WritableStateTree] to a
// non-worktree [Target] so `.git/NOTES_MERGE_*` state can be installed,
// finalized, or aborted without a worktree. Calling WithStateTree on a
// [ForWorktree] target is rejected to preserve a single source of truth for
// operation state.
func (t Target) WithStateTree(state statefiles.WritableStateTree) (Target, error) {
	if state == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "WithStateTree",
			Option:    "State",
			Reason:    "nil statefiles.WritableStateTree",
		}
	}
	if t.wt != nil {
		return Target{}, &InvalidOptionsError{
			Operation: "WithStateTree",
			Option:    "State",
			Reason:    "cannot attach an explicit WritableStateTree to a worktree-backed Target",
		}
	}
	if _, err := t.requireRefStore("Target.WithStateTree"); err != nil {
		return Target{}, err
	}
	t.state = state
	return t, nil
}

func inferTargetFormat(objs object.Reader, refs reference.Reader) (object.Format, error) {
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

func (t Target) validateReadable(op string) error {
	if t.objs == nil {
		return &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "notes." + op,
		}
	}
	if t.refs == nil {
		return &object.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "notes." + op,
		}
	}
	return nil
}

func (t Target) requireRefStore(op string) (reference.Store, error) {
	if err := t.validateReadable(op); err != nil {
		return nil, err
	}
	refStore, ok := reference.UnwrapAs[reference.Store](t.refs)
	if !ok {
		return nil, &object.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "notes." + op,
		}
	}
	return refStore, nil
}

func (t Target) requireMutateStores(op string) (object.Persister, reference.Store, error) {
	if err := t.validateReadable(op); err != nil {
		return nil, nil, err
	}
	persister, ok := object.UnwrapAs[object.Persister](t.objs)
	if !ok {
		return nil, nil, &object.CapabilityUnavailableError{
			Capability: "object.Persister",
			Subject:    "notes." + op,
		}
	}
	refStore, ok := reference.UnwrapAs[reference.Store](t.refs)
	if !ok {
		return nil, nil, &object.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "notes." + op,
		}
	}
	return persister, refStore, nil
}

func (t Target) validateWritable(op string) error {
	_, _, err := t.requireMutateStores(op)
	return err
}

// RefSelection specifies explicit, environment, or configured notes reference
// inputs in precedence order.
type RefSelection struct {
	Ref           reference.Name
	Explicit      string
	EnvNotesRef   string
	ConfiguredRef reference.Name
}

// ExpandRefName expands an explicit notes reference spelling: `"refs/notes/"`
// is kept verbatim, `"notes/"` gains `"refs/"`, and all other spellings gain
// `"refs/notes/"`.
func ExpandRefName(raw string) (reference.Name, error) {
	if raw == "" {
		return reference.Name{}, &InvalidOptionsError{
			Option: "Explicit",
			Reason: "notes reference spelling must not be empty",
		}
	}
	var full string
	switch {
	case strings.HasPrefix(raw, "refs/notes/"):
		full = raw
	case strings.HasPrefix(raw, "notes/"):
		full = "refs/" + raw
	default:
		full = "refs/notes/" + raw
	}
	if !refpolicy.IsValidRefName(full) {
		return reference.Name{}, &InvalidOptionsError{
			Option: "Ref",
			Value:  raw,
			Reason: fmt.Sprintf("invalid notes reference name %q", full),
		}
	}
	n, err := reference.NewName(full)
	if err != nil {
		return reference.Name{}, &InvalidOptionsError{
			Option: "Ref",
			Value:  raw,
			Reason: err.Error(),
			Cause:  err,
		}
	}
	return n, nil
}

// ResolveRefName resolves sel in precedence order: `Ref` / `Explicit` (mutually
// exclusive; `Explicit` expanded via [ExpandRefName]) -> `EnvNotesRef` (full
// reference name) -> `ConfiguredRef` -> `refs/notes/commits`.
func ResolveRefName(sel RefSelection) (reference.Name, error) {
	if !sel.Ref.IsZero() && sel.Explicit != "" {
		return reference.Name{}, &InvalidOptionsError{
			Operation: "ResolveRefName",
			Option:    "Ref",
			Reason:    "Ref and Explicit are mutually exclusive",
		}
	}
	if !sel.Ref.IsZero() {
		if !refpolicy.IsValidRefName(sel.Ref.String()) {
			return reference.Name{}, &InvalidOptionsError{
				Option: "Ref",
				Value:  sel.Ref.String(),
				Reason: "invalid notes reference name",
			}
		}
		return sel.Ref, nil
	}
	if sel.Explicit != "" {
		return ExpandRefName(sel.Explicit)
	}
	if sel.EnvNotesRef != "" {
		if !refpolicy.IsValidRefName(sel.EnvNotesRef) {
			return reference.Name{}, &InvalidOptionsError{
				Option: "EnvNotesRef",
				Value:  sel.EnvNotesRef,
				Reason: "GIT_NOTES_REF must be a valid full reference name",
			}
		}
		n, err := reference.NewName(sel.EnvNotesRef)
		if err != nil {
			return reference.Name{}, &InvalidOptionsError{
				Option: "EnvNotesRef",
				Value:  sel.EnvNotesRef,
				Reason: err.Error(),
				Cause:  err,
			}
		}
		return n, nil
	}
	if !sel.ConfiguredRef.IsZero() {
		if !refpolicy.IsValidRefName(sel.ConfiguredRef.String()) {
			return reference.Name{}, &InvalidOptionsError{
				Option: "ConfiguredRef",
				Value:  sel.ConfiguredRef.String(),
				Reason: "core.notesRef must be a valid full reference name",
			}
		}
		return sel.ConfiguredRef, nil
	}
	return reference.MustNewName(DefaultNotesRef), nil
}

func checkWriteScope(op string, ref reference.Name) error {
	if !strings.HasPrefix(ref.String(), "refs/notes/") {
		return &PreconditionError{
			Operation: op,
			Check:     "write-scope",
			Ref:       ref,
			Reason:    fmt.Sprintf("refusing to modify notes reference %q outside refs/notes/", ref),
		}
	}
	return nil
}

// ObjectSpec identifies an annotated target object by typed [object.ID] or
// revision expression. When both ID and Revision are zero/empty, single-object
// operations default to [Target.HeadRef].
type ObjectSpec struct {
	ID       object.ID
	Revision string
}

func (t Target) resolveObjectSpec(ctx context.Context, op, field string, spec ObjectSpec, defaultToHead bool) (object.ID, error) {
	if spec.ID.IsSet() && spec.Revision != "" {
		return object.ID{}, &InvalidOptionsError{
			Operation: op,
			Option:    field,
			Reason:    "cannot specify both ID and Revision on ObjectSpec",
		}
	}
	if spec.ID.IsSet() {
		if !spec.ID.Format().Valid() {
			return object.ID{}, &object.InvalidIDError{Format: spec.ID.Format()}
		}
		if spec.ID.Format() != t.format {
			return object.ID{}, &object.FormatMismatchError{Expected: t.format, Actual: spec.ID.Format(), ID: spec.ID}
		}
		if spec.ID.IsNull() {
			return object.ID{}, &object.InvalidLookupArgumentError{ID: spec.ID}
		}
		return spec.ID, nil
	}
	rev := spec.Revision
	if rev == "" {
		if !defaultToHead {
			return object.ID{}, &InvalidOptionsError{
				Operation: op,
				Option:    field,
				Reason:    "target object ID or Revision is required",
			}
		}
		head := t.HeadRef()
		if head.String() == "HEAD" {
			rev = "HEAD"
		} else {
			res, err := reference.Resolve(ctx, t.refs, head)
			if err != nil {
				if errors.Is(err, reference.ErrNotExist) {
					return object.ID{}, &revision.UnknownRevisionError{Expression: head.String(), Operand: head.String(), Reason: err.Error()}
				}
				return object.ID{}, err
			}
			if res.Unborn || !res.ID.IsSet() {
				return object.ID{}, &revision.UnknownRevisionError{Expression: head.String(), Operand: head.String(), Reason: "unborn reference"}
			}
			if _, err := t.objs.Object(ctx, res.ID); err != nil {
				if errors.Is(err, object.ErrNotFound) {
					return object.ID{}, &revision.UnknownRevisionError{Expression: head.String(), Operand: head.String(), Reason: err.Error()}
				}
				return object.ID{}, err
			}
			return res.ID, nil
		}
	}
	expr, err := revparse.ParseWithOptions(t.format, rev, revparse.DefaultParseOptions())
	if err != nil {
		return object.ID{}, err
	}
	refs, revOpts := t.revparseInputs()
	oRes, err := revparse.ResolveObject(ctx, t.objs, refs, expr, revOpts)
	if err != nil {
		return object.ID{}, err
	}
	return oRes.ID, nil
}

func (t Target) revparseInputs() (reference.Reader, revparse.ResolveOptions) {
	opts := revparse.DefaultResolveOptions()
	head := t.HeadRef()
	refs := revparse.AliasHead(t.refs, head)
	if t.refs != nil {
		opts.History = revparse.AliasHeadHistory(revparse.HistoryFromReferences(t.refs), head)
	}
	return refs, opts
}

func (t Target) loadReadNotesTree(ctx context.Context, notesRef reference.Name) (*objnotes.Tree, object.ID, error) {
	res, err := reference.Resolve(ctx, t.refs, notesRef)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			nt, nErr := objnotes.New(t.format)
			return nt, object.ID{}, nErr
		}
		return nil, object.ID{}, err
	}
	if res.Unborn || !res.ID.IsSet() {
		nt, nErr := objnotes.New(t.format)
		return nt, object.ID{}, nErr
	}
	obj, err := t.objs.Object(ctx, res.ID)
	if err != nil {
		return nil, object.ID{}, object.AttachSourceErrorID(res.ID, err)
	}
	bound := object.BindReader(obj, t.objs)
	if bound.Kind() == object.KindTag {
		peeled, pErr := revision.PeelNonTag(ctx, bound)
		if pErr != nil {
			return nil, object.ID{}, pErr
		}
		bound = object.BindReader(peeled, t.objs)
	}
	var rootTree object.Tree
	switch bound.Kind() {
	case object.KindCommit:
		tr, tErr := bound.(object.Commit).Tree(ctx)
		if tErr != nil {
			return nil, object.ID{}, object.AttachSourceErrorID(bound.ID(), tErr)
		}
		rootTree = object.BindReader(tr, t.objs).(object.Tree)
	case object.KindTree:
		rootTree = bound.(object.Tree)
	default:
		return nil, object.ID{}, &object.UnexpectedObjectTypeError{
			ID:       bound.ID(),
			Expected: object.KindTree,
			Actual:   bound.Kind(),
		}
	}
	nt, err := objnotes.Open(ctx, t.format, rootTree)
	if err != nil {
		return nil, object.ID{}, err
	}
	return nt, res.ID, nil
}

func (t Target) loadWriteNotesState(ctx context.Context, notesRef reference.Name) (*objnotes.Tree, object.Commit, reference.Expectation, object.ID, error) {
	res, err := reference.Resolve(ctx, t.refs, notesRef)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			nt, nErr := objnotes.New(t.format)
			return nt, nil, reference.ExpectNoRef(), object.ID{}, nErr
		}
		return nil, nil, reference.Expectation{}, object.ID{}, err
	}
	if res.Unborn || !res.ID.IsSet() {
		nt, nErr := objnotes.New(t.format)
		return nt, nil, reference.ExpectNoRef(), object.ID{}, nErr
	}
	obj, err := t.objs.Object(ctx, res.ID)
	if err != nil {
		return nil, nil, reference.Expectation{}, object.ID{}, object.AttachSourceErrorID(res.ID, err)
	}
	bound := object.BindReader(obj, t.objs)
	if bound.Kind() == object.KindTree {
		return nil, nil, reference.Expectation{}, object.ID{}, &object.UnexpectedObjectTypeError{
			ID:       res.ID,
			Expected: object.KindCommit,
			Actual:   object.KindTree,
		}
	}
	peeled, err := revision.PeelToKind(ctx, bound, object.KindCommit)
	if err != nil {
		return nil, nil, reference.Expectation{}, object.ID{}, err
	}
	parent := object.BindReader(peeled, t.objs).(object.Commit)
	rootTree, err := parent.Tree(ctx)
	if err != nil {
		return nil, nil, reference.Expectation{}, object.ID{}, object.AttachSourceErrorID(parent.ID(), err)
	}
	nt, err := objnotes.Open(ctx, t.format, object.BindReader(rootTree, t.objs).(object.Tree))
	if err != nil {
		return nil, nil, reference.Expectation{}, object.ID{}, err
	}
	return nt, parent, reference.ExpectID(res.ID), res.ID, nil
}
