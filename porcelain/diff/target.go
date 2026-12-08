package diff

import (
	"context"
	"reflect"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

func sameInterface(a, b any) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// SubmoduleInspection describes a `0160000` gitlink entry's declaration name,
// `.gitmodules` ignore mode, and populated worktree state returned by a
// [SubmoduleInspector].
type SubmoduleInspection struct {
	// Name is the declared submodule name (for `PerSubmoduleIgnore[Name]` lookup).
	Name string
	// DeclaredIgnore is the `.gitmodules` declaration's `ignore` setting, if any.
	DeclaredIgnore submodule.IgnoreMode
	// ActualCommitID is the populated child repository's `HEAD` commit ID, if populated.
	ActualCommitID object.ID
	// NewCommits reports whether the populated child `HEAD` differs from the recorded gitlink ID.
	NewCommits bool
	// ModifiedContent reports whether the populated child has staged or unstaged tracked changes.
	ModifiedContent bool
	// UntrackedContent reports whether the populated child has untracked content.
	UntrackedContent bool
}

// DirtyUnderMode reports whether s has worktree dirtiness (modified or
// untracked content inside the submodule worktree) under the resolved ignore
// mode.
func (s SubmoduleInspection) DirtyUnderMode(mode submodule.IgnoreMode) bool {
	switch mode {
	case submodule.IgnoreAll, submodule.IgnoreDirty:
		return false
	case submodule.IgnoreNone:
		return s.ModifiedContent || s.UntrackedContent
	default:
		// submodule.IgnoreUntracked (default): suppress untracked-only dirtiness.
		return s.ModifiedContent
	}
}

// SubmoduleInspector inspects a submodule gitlink path without coupling
// `porcelain/diff` to `.gitmodules`, `.gitconfig`, or filesystem layout.
type SubmoduleInspector interface {
	InspectSubmodule(ctx context.Context, path string, recordedID object.ID) (SubmoduleInspection, error)
}

// SubmoduleInspectorFunc adapts an ordinary function to [SubmoduleInspector].
type SubmoduleInspectorFunc func(ctx context.Context, path string, recordedID object.ID) (SubmoduleInspection, error)

// InspectSubmodule invokes f(ctx, path, recordedID), returning a zero
// [SubmoduleInspection] when f is nil and panicking on a nil ctx.
func (f SubmoduleInspectorFunc) InspectSubmodule(ctx context.Context, path string, recordedID object.ID) (SubmoduleInspection, error) {
	if ctx == nil {
		panic("porcelain/diff: nil context.Context in SubmoduleInspectorFunc.InspectSubmodule is misuse")
	}
	if err := ctx.Err(); err != nil {
		return SubmoduleInspection{}, err
	}
	if f == nil {
		return SubmoduleInspection{}, nil
	}
	return f(ctx, path, recordedID)
}

func normSubmoduleInspector(ins SubmoduleInspector) SubmoduleInspector {
	if ins == nil {
		return nil
	}
	if fn, ok := ins.(SubmoduleInspectorFunc); ok && fn == nil {
		return nil
	}
	return ins
}

// Target bundles the narrow capabilities for [Diff].
//
// Target maintains a single source of truth for each capability: when attached
// to a [*worktree.Worktree] session via [ForWorktree] or [Target.WithWorktree],
// `idx` and `ws` reflect `wt.IndexStore` and `wt.Workspace`; overriding `idx`
// or `ws` individually via [Target.WithIndex] or [Target.WithWorkspace]
// detaches `wt` when the overridden part differs so no operation ever observes
// two competing index or workspace values.
type Target struct {
	format     object.Format
	objs       object.Reader
	refs       reference.Reader
	reflogs    reflog.Reader
	headRef    reference.Name
	idx        index.Reader
	ws         worktree.Workspace
	wt         *worktree.Worktree
	submodules SubmoduleInspector
}

// ForRepository constructs a [Target] backed by repo.
func ForRepository(repo *repository.Repository) (Target, error) {
	if repo == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForRepository",
			Option:    "repo",
			Reason:    "repository must not be nil",
		}
	}
	var rl reflog.Reader
	if r, ok := reference.UnwrapAs[reflog.Reader](repo.References()); ok {
		rl = r
	}
	return Target{
		format:  repo.Format(),
		objs:    repo.Objects(),
		refs:    repo.References(),
		reflogs: rl,
		headRef: repo.ImplicitHead(),
	}, nil
}

// ForWorktree constructs a [Target] backed by wt.
func ForWorktree(wt *worktree.Worktree) (Target, error) {
	if wt == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForWorktree",
			Option:    "wt",
			Reason:    "worktree must not be nil",
		}
	}
	var rl reflog.Reader
	if r, ok := reference.UnwrapAs[reflog.Reader](wt.References()); ok {
		rl = r
	}
	return Target{
		format:  wt.Format(),
		objs:    wt.Objects(),
		refs:    wt.References(),
		reflogs: rl,
		headRef: wt.HeadRef(),
		idx:     wt.IndexStore(),
		ws:      wt.Workspace(),
		wt:      wt,
	}, nil
}

// ForStores constructs a [Target] directly from narrow `objs` and optional
// `refs` capability interfaces without requiring an assembled
// [*repository.Repository] or [*worktree.Worktree].
func ForStores(objs object.Reader, refs reference.Reader, format object.Format) (Target, error) {
	if objs == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForStores",
			Option:    "objs",
			Reason:    "object.Reader must not be nil",
		}
	}
	var objFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
		objFmt = f.Format()
	}
	var refFmt object.Format
	if refs != nil {
		if f, ok := reference.UnwrapAs[object.Formatter](refs); ok && f.Format().Valid() {
			refFmt = f.Format()
		}
	}
	if objFmt.Valid() && refFmt.Valid() && objFmt != refFmt {
		return Target{}, &object.FormatMismatchError{Expected: objFmt, Actual: refFmt}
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
			Option:    "format",
			Reason:    "valid object.Format is required when stores do not implement object.Formatter",
		}
	}
	if objFmt.Valid() && effFmt != objFmt {
		return Target{}, &object.FormatMismatchError{Expected: objFmt, Actual: effFmt}
	}
	if refFmt.Valid() && effFmt != refFmt {
		return Target{}, &object.FormatMismatchError{Expected: refFmt, Actual: effFmt}
	}
	var rl reflog.Reader
	if refs != nil {
		if r, ok := reference.UnwrapAs[reflog.Reader](refs); ok {
			rl = r
		}
	}
	return Target{
		format:  effFmt,
		objs:    objs,
		refs:    refs,
		reflogs: rl,
	}, nil
}

// WithWorktree returns a copy of t attached to wt's per-worktree references,
// reflogs, head reference, index, workspace, and refresh session (when wt is
// nil, `wt`, `idx`, and `ws` are cleared).
func (t Target) WithWorktree(wt *worktree.Worktree) Target {
	t.wt = wt
	if wt != nil {
		t.refs = wt.References()
		if t.refs != nil {
			if r, ok := reference.UnwrapAs[reflog.Reader](t.refs); ok {
				t.reflogs = r
			} else {
				t.reflogs = nil
			}
		} else {
			t.reflogs = nil
		}
		t.headRef = wt.HeadRef()
		t.idx = wt.IndexStore()
		t.ws = wt.Workspace()
	} else {
		t.idx = nil
		t.ws = nil
	}
	return t
}

// WithHeadRef returns a copy of t resolving implicit HEAD comparisons against
// name (an empty name resets to `"HEAD"`), detaching any attached
// [*worktree.Worktree] whose HeadRef differs so Target never carries two
// competing head bindings.
func (t Target) WithHeadRef(name reference.Name) Target {
	if name.IsZero() {
		name = reference.MustNewName("HEAD")
	}
	t.headRef = name
	if t.wt != nil && name != effectiveWorktreeHead(t.wt) {
		t.wt = nil
	}
	return t
}

func effectiveWorktreeHead(wt *worktree.Worktree) reference.Name {
	if wt != nil && !wt.HeadRef().IsZero() {
		return wt.HeadRef()
	}
	return reference.MustNewName("HEAD")
}

// HeadRef returns the symbolic HEAD slot name of t, defaulting when unset to
// `"HEAD"`.
func (t Target) HeadRef() reference.Name {
	if t.headRef.IsZero() {
		return reference.MustNewName("HEAD")
	}
	return t.headRef
}

// WithIndex returns a copy of t using idx for index-backed comparisons,
// detaching any previously attached [*worktree.Worktree] if idx is not that
// worktree's index store.
func (t Target) WithIndex(idx index.Reader) Target {
	t.idx = idx
	if t.wt != nil && !sameInterface(index.Reader(t.wt.IndexStore()), idx) {
		t.wt = nil
	}
	return t
}

// WithWorkspace returns a copy of t using ws for worktree-file comparisons,
// detaching any previously attached [*worktree.Worktree] if ws is not that
// worktree's workspace.
func (t Target) WithWorkspace(ws worktree.Workspace) Target {
	t.ws = ws
	if t.wt != nil && !sameInterface(t.wt.Workspace(), ws) {
		t.wt = nil
	}
	return t
}

// WithReflogs returns a copy of t using rl for reference-history selectors
// (`@{N}`, `@{date}`, `@{-N}`) during operand resolution (pass nil to disable).
func (t Target) WithReflogs(rl reflog.Reader) Target {
	t.reflogs = rl
	return t
}

// WithSubmodules returns a copy of t using inspector for submodule gitlink
// inspection.
func (t Target) WithSubmodules(inspector SubmoduleInspector) Target {
	t.submodules = inspector
	return t
}

func (t Target) aliasedRefs() reference.Reader {
	return revparse.AliasHead(t.refs, t.HeadRef())
}

func (t Target) historySource() revparse.HistorySource {
	return revparse.AliasHeadHistory(revparse.HistoryFromReflogs(t.reflogs), t.HeadRef())
}

// Valid reports whether t holds a valid format and non-nil [object.Reader].
func (t Target) Valid() bool {
	return t.format.Valid() && t.objs != nil
}

// Format returns the object hash format of t.
func (t Target) Format() object.Format { return t.format }

// Objects returns the [object.Reader] of t.
func (t Target) Objects() object.Reader { return t.objs }

// References returns the optional [reference.Reader] of t.
func (t Target) References() reference.Reader { return t.refs }

// Reflogs returns the optional [reflog.Reader] of t.
func (t Target) Reflogs() reflog.Reader { return t.reflogs }

// Index returns the optional [index.Reader] of t.
func (t Target) Index() index.Reader { return t.idx }

// Workspace returns the optional [worktree.Workspace] of t.
func (t Target) Workspace() worktree.Workspace { return t.ws }

// Worktree returns the optional [*worktree.Worktree] attached to t.
func (t Target) Worktree() *worktree.Worktree { return t.wt }

// Submodules returns the optional [SubmoduleInspector] attached to t.
func (t Target) Submodules() SubmoduleInspector { return t.submodules }

func (t Target) validateBase(op string) error {
	if !t.Valid() {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "target",
			Reason:    "target must be constructed with a valid format and non-nil object.Reader",
		}
	}
	if !t.headRef.IsZero() {
		if _, err := reference.NewName(t.headRef.String()); err != nil {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "Target.HeadRef",
				Value:     t.headRef.String(),
				Reason:    err.Error(),
				Cause:     err,
			}
		}
	}
	if t.wt != nil {
		if t.wt.Format() != t.format {
			return &object.FormatMismatchError{Expected: t.format, Actual: t.wt.Format()}
		}
		if !sameInterface(object.Reader(t.wt.Objects()), t.objs) {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "target",
				Reason:    "attached Worktree does not share Target's object.Reader",
			}
		}
	}
	if t.idx != nil {
		if f, ok := index.UnwrapAs[object.Formatter](t.idx); ok && f.Format().Valid() && f.Format() != t.format {
			return &object.FormatMismatchError{Expected: t.format, Actual: f.Format()}
		}
	}
	if t.ws != nil {
		if f, ok := worktree.UnwrapWorkspaceAs[object.Formatter](t.ws); ok && f.Format().Valid() && f.Format() != t.format {
			return &object.FormatMismatchError{Expected: t.format, Actual: f.Format()}
		}
	}
	return nil
}
