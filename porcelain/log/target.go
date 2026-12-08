package log

import (
	"context"
	"fmt"
	"reflect"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

func sameInterface(a, b any) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// AlternateRefSource supplies advertised object IDs from alternate object
// repositories without coupling `porcelain/log` to `os/exec` or `.gitconfig`.
type AlternateRefSource interface {
	AlternateRefs(ctx context.Context) ([]object.ID, error)
}

// AlternateRefSourceFunc adapts an ordinary function to [AlternateRefSource].
type AlternateRefSourceFunc func(ctx context.Context) ([]object.ID, error)

// AlternateRefs invokes f(ctx), returning (nil, nil) when f is nil and
// panicking on a nil ctx.
func (f AlternateRefSourceFunc) AlternateRefs(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("porcelain/log: nil context.Context in AlternateRefSourceFunc.AlternateRefs is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, nil
	}
	return f(ctx)
}

func hasAlternateRefSource(s AlternateRefSource) bool {
	if s == nil {
		return false
	}
	if fn, ok := s.(AlternateRefSourceFunc); ok && fn == nil {
		return false
	}
	return true
}

// WorktreeRefView describes an additional worktree's read-only reference and
// optional reference-history capabilities for multi-worktree `--all` and
// `--reflog` enumeration.
type WorktreeRefView struct {
	WorktreeID string
	HeadRef    reference.Name
	References reference.Reader
	Reflogs    reflog.Reader
}

// WorktreeRefSource enumerates additional worktree reference views for
// multi-worktree `--all` and `--reflog` queries without requiring writable
// [*worktree.Worktree] or [*repository.Repository] handles.
type WorktreeRefSource interface {
	WorktreeRefViews(ctx context.Context) ([]WorktreeRefView, error)
}

// WorktreeRefSourceFunc adapts an ordinary function to [WorktreeRefSource].
type WorktreeRefSourceFunc func(ctx context.Context) ([]WorktreeRefView, error)

// WorktreeRefViews invokes f(ctx), returning (nil, nil) when f is nil and
// panicking on a nil ctx.
func (f WorktreeRefSourceFunc) WorktreeRefViews(ctx context.Context) ([]WorktreeRefView, error) {
	if ctx == nil {
		panic("porcelain/log: nil context.Context in WorktreeRefSourceFunc.WorktreeRefViews is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, nil
	}
	return f(ctx)
}

func hasWorktreeRefSource(s WorktreeRefSource) bool {
	if s == nil {
		return false
	}
	if fn, ok := s.(WorktreeRefSourceFunc); ok && fn == nil {
		return false
	}
	return true
}

// WorktreeRefsFromRegistry adapts a [repository.WorktreeRegistry] to
// [WorktreeRefSource], verifying that each attached main or linked worktree
// agrees with format.
func WorktreeRefsFromRegistry(reg repository.WorktreeRegistry, format object.Format) WorktreeRefSource {
	if reg == nil {
		return nil
	}
	return WorktreeRefSourceFunc(func(ctx context.Context) ([]WorktreeRefView, error) {
		var views []WorktreeRefView
		appendWT := func(wt *worktree.Worktree, isLinked bool) error {
			if wt == nil {
				return nil
			}
			if format.Valid() && wt.Format() != format {
				reason := "main worktree hash format disagrees with target"
				if isLinked {
					reason = fmt.Sprintf("linked worktree %q hash format disagrees with target", wt.ID())
				}
				return &repository.InconsistentPartsError{
					Part:           "worktree",
					ExpectedFormat: format,
					ActualFormat:   wt.Format(),
					Reason:         reason,
				}
			}
			var rl reflog.Reader
			if wt.References() != nil {
				if r, ok := reference.UnwrapAs[reflog.Reader](wt.References()); ok {
					rl = r
				}
			}
			views = append(views, WorktreeRefView{
				WorktreeID: wt.ID(),
				HeadRef:    wt.HeadRef(),
				References: wt.References(),
				Reflogs:    rl,
			})
			return nil
		}

		mainWT, err := reg.MainWorktree(ctx)
		if err != nil {
			return nil, err
		}
		if err := appendWT(mainWT, false); err != nil {
			return nil, err
		}

		linked, err := reg.LinkedWorktrees(ctx)
		if err != nil {
			return nil, err
		}
		for _, wt := range linked {
			if err := appendWT(wt, true); err != nil {
				return nil, err
			}
		}
		return views, nil
	})
}

// Target bundles the read-only object, reference, optional reference-history,
// optional index, optional operation-state, optional worktree-reference, and
// optional alternate-ref capabilities for `porcelain/log` queries.
type Target struct {
	format    object.Format
	objs      object.Reader
	refs      reference.Reader
	reflogs   reflog.Reader
	headRef   reference.Name
	idx       index.Reader
	state     worktree.StateSource
	altRefs   AlternateRefSource
	worktrees WorktreeRefSource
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
	var wtSrc WorktreeRefSource
	if reg, err := repo.RequireRegistry("ForRepository"); err == nil {
		wtSrc = WorktreeRefsFromRegistry(reg, repo.Format())
	}
	return Target{
		format:    repo.Format(),
		objs:      repo.Objects(),
		refs:      repo.References(),
		reflogs:   rl,
		headRef:   repo.ImplicitHead(),
		worktrees: wtSrc,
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
		state:   wt.StateSource(),
	}, nil
}

// ForStores constructs a [Target] directly from narrow capability interfaces
// (`objs` and optional `refs`) without requiring an assembled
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

// Valid reports whether t holds a valid format and non-nil [object.Reader].
func (t Target) Valid() bool {
	return t.format.Valid() && t.objs != nil
}

// Format returns the object hash format of t.
func (t Target) Format() object.Format { return t.format }

// Objects returns the [object.Reader] of t.
func (t Target) Objects() object.Reader { return t.objs }

// References returns the [reference.Reader] of t (may be nil when omitted).
func (t Target) References() reference.Reader { return t.refs }

// Reflogs returns the [reflog.Reader] of t (may be nil when unavailable).
func (t Target) Reflogs() reflog.Reader { return t.reflogs }

// Index returns the optional [index.Reader] of t.
func (t Target) Index() index.Reader { return t.idx }

// StateSource returns the optional [worktree.StateSource] of t.
func (t Target) StateSource() worktree.StateSource { return t.state }

// AlternateRefs returns the optional [AlternateRefSource] of t.
func (t Target) AlternateRefs() AlternateRefSource { return t.altRefs }

// WorktreeRefs returns the optional [WorktreeRefSource] of t.
func (t Target) WorktreeRefs() WorktreeRefSource { return t.worktrees }

// HeadRef returns the symbolic HEAD slot name of t, defaulting when unset to
// `"HEAD"`.
func (t Target) HeadRef() reference.Name {
	if t.headRef.IsZero() {
		return reference.MustNewName("HEAD")
	}
	return t.headRef
}

// WithHeadRef returns a copy of t resolving implicit HEAD queries against name
// (an empty name resets to `"HEAD"`).
func (t Target) WithHeadRef(name reference.Name) Target {
	if name.IsZero() {
		name = reference.MustNewName("HEAD")
	}
	t.headRef = name
	return t
}

// WithIndex returns a copy of t using idx for `:<stage>:<path>` resolution and
// conflict-history (`--merge`) path limiting.
func (t Target) WithIndex(idx index.Reader) Target {
	t.idx = idx
	return t
}

// WithStateSource returns a copy of t using state for conflict-history
// (`--merge`) pseudoref resolution.
func (t Target) WithStateSource(state worktree.StateSource) Target {
	t.state = state
	return t
}

// WithReflogs returns a copy of t using rl for reference-history selectors,
// `--reflog` enumeration, and reflog walks (pass nil to disable history).
func (t Target) WithReflogs(rl reflog.Reader) Target {
	t.reflogs = rl
	return t
}

// WithAlternateRefs returns a copy of t using src for `--alternate-refs`
// enumeration.
func (t Target) WithAlternateRefs(src AlternateRefSource) Target {
	t.altRefs = src
	return t
}

// WithWorktreeRefs returns a copy of t using src for multi-worktree `--all` and
// `--reflog` enumeration.
func (t Target) WithWorktreeRefs(src WorktreeRefSource) Target {
	t.worktrees = src
	return t
}

func (t Target) aliasedRefs() reference.Reader {
	return revparse.AliasHead(t.refs, t.HeadRef())
}

func (t Target) aliasedReflogs() reflog.Reader {
	return revparse.AliasHeadReflogs(t.reflogs, t.HeadRef())
}

func (t Target) historySource() revparse.HistorySource {
	return revparse.AliasHeadHistory(revparse.HistoryFromReflogs(t.reflogs), t.HeadRef())
}

func (t Target) validate(op string) error {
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
	if t.idx != nil {
		if f, ok := index.UnwrapAs[object.Formatter](t.idx); ok && f.Format().Valid() && f.Format() != t.format {
			return &object.FormatMismatchError{Expected: t.format, Actual: f.Format()}
		}
	}
	return nil
}
