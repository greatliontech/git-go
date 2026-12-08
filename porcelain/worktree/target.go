package worktree

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	porcsub "github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

func sameInterface(a, b any) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// ConfigReader is the read-only configuration capability seam for
// `porcelain/worktree` compositions.
//
// `*config/remote.RepositoryConfigStore` satisfies ConfigReader implicitly.
type ConfigReader interface {
	porcrefs.ConfigReader
	GuessCheckoutRemoteBranches(
		ctx context.Context,
		shortBranch string,
		format object.Format,
	) (settings.CheckoutRemoteGuess, error)
}

// ConfigStore extends [ConfigReader] and [porcrefs.ConfigStore] with atomic
// branch-tracking mutations for `porcelain/worktree` compositions.
//
// `*config/remote.RepositoryConfigStore` satisfies ConfigStore implicitly.
type ConfigStore interface {
	ConfigReader
	porcrefs.ConfigStore
}

// Target wraps a [*worktree.Worktree] session or narrow store/workspace
// capabilities as a single source of truth for `porcelain/worktree` operations.
type Target struct {
	format     object.Format
	wt         *worktree.Worktree
	objs       object.Reader
	refs       reference.Reader
	idx        index.Reader
	ws         worktree.Workspace
	state      worktree.StateSource
	ignore     worktree.Ignore
	headRef    reference.Name
	cfg        ConfigReader
	tracking   revision.TrackingSource
	worktrees  porcrefs.WorktreeSource
	submodules *porcsub.Target
}

func effectiveWorktreeHead(wt *worktree.Worktree) reference.Name {
	if wt != nil && !wt.HeadRef().IsZero() {
		return wt.HeadRef()
	}
	return reference.MustNewName("HEAD")
}

// ForRepository constructs a [Target] backed by repo, attaching `repo.Worktree`
// when available and otherwise wiring `repo`'s narrow object and reference
// store capabilities.
func ForRepository(repo *repository.Repository) (Target, error) {
	if repo == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForRepository",
			Option:    "repo",
			Reason:    "repository must not be nil",
		}
	}
	if wt, err := repo.Worktree(context.Background()); err == nil && wt != nil {
		return ForWorktree(wt)
	}
	headRef := repo.ImplicitHead()
	if headRef.IsZero() {
		headRef = reference.MustNewName("HEAD")
	}
	return Target{
		format:  repo.Format(),
		objs:    repo.Objects(),
		refs:    repo.References(),
		headRef: headRef,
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
	var idxR index.Reader
	if wt.IndexStore() != nil {
		idxR = wt.IndexStore()
	}
	return Target{
		format:  wt.Format(),
		wt:      wt,
		objs:    wt.Objects(),
		refs:    wt.References(),
		idx:     idxR,
		ws:      wt.Workspace(),
		state:   wt.StateSource(),
		ignore:  wt.Ignore(),
		headRef: effectiveWorktreeHead(wt),
	}, nil
}

// ForWorkspace constructs a workspace-backed [Target] over a
// [worktree.Workspace] and optional [index.Reader] (for example for
// `Clean{DryRun: true}` without requiring object, reference, or index mutation
// capabilities).
func ForWorkspace(ws worktree.Workspace, idx index.Reader) (Target, error) {
	if ws == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForWorkspace",
			Option:    "ws",
			Reason:    "worktree.Workspace must not be nil",
		}
	}
	var effFmt object.Format
	if f, ok := worktree.UnwrapWorkspaceAs[object.Formatter](ws); ok && f.Format().Valid() {
		effFmt = f.Format()
	}
	if idx != nil {
		idxFmt := idx.Format()
		if !idxFmt.Valid() {
			return Target{}, &InvalidOptionsError{
				Operation: "ForWorkspace",
				Option:    "idx",
				Reason:    "index.Reader must report a valid object.Format",
			}
		}
		if effFmt.Valid() && effFmt != idxFmt {
			return Target{}, &object.FormatMismatchError{Expected: effFmt, Actual: idxFmt}
		}
		effFmt = idxFmt
	}
	return Target{
		format: effFmt,
		ws:     ws,
		idx:    idx,
	}, nil
}

// ForStores constructs a [Target] from narrow store capabilities for store-only
// worktree porcelain operations such as `Reset{Mode: worktree.ResetSoft}` and
// `ResetPaths`. Attach an [index.Reader] via [Target.WithIndex] and a
// [worktree.Workspace] via [Target.WithWorkspace] when needed.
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
	return Target{
		format:  effFmt,
		objs:    objs,
		refs:    refs,
		headRef: reference.MustNewName("HEAD"),
	}, nil
}

// WithIndex returns a copy of t with idx bound as its [index.Reader] capability,
// detaching any previously attached [*worktree.Worktree] if idx differs from
// that worktree's index store.
func (t Target) WithIndex(idx index.Reader) Target {
	t.idx = idx
	if t.wt != nil && !sameInterface(index.Reader(t.wt.IndexStore()), idx) {
		t.wt = nil
	}
	if t.wt == nil && t.objs == nil {
		var effFmt object.Format
		if idx != nil && idx.Format().Valid() {
			effFmt = idx.Format()
		} else if t.ws != nil {
			if f, ok := worktree.UnwrapWorkspaceAs[object.Formatter](t.ws); ok && f != nil && f.Format().Valid() {
				effFmt = f.Format()
			}
		}
		t.format = effFmt
	}
	return t
}

// WithWorkspace returns a copy of t with ws bound as its [worktree.Workspace]
// capability on store-backed or workspace-backed targets, detaching any
// previously attached [*worktree.Worktree] if ws differs from that worktree's
// workspace.
func (t Target) WithWorkspace(ws worktree.Workspace) Target {
	t.ws = ws
	if t.wt != nil && !sameInterface(t.wt.Workspace(), ws) {
		t.wt = nil
	}
	if t.wt == nil && t.objs == nil {
		var effFmt object.Format
		if t.idx != nil && t.idx.Format().Valid() {
			effFmt = t.idx.Format()
		} else if ws != nil {
			if f, ok := worktree.UnwrapWorkspaceAs[object.Formatter](ws); ok && f != nil && f.Format().Valid() {
				effFmt = f.Format()
			}
		}
		t.format = effFmt
	}
	return t
}

// WithState returns a copy of t using state for operation-state inspection and
// cleanup on store-backed targets, detaching any attached [*worktree.Worktree]
// when state differs from that worktree's state source.
func (t Target) WithState(state worktree.StateSource) Target {
	t.state = state
	if t.wt != nil && !sameInterface(t.wt.StateSource(), state) {
		t.wt = nil
	}
	return t
}

// WithIgnore returns a copy of t using ig as the default ignore matcher when
// not overridden in operation options.
func (t Target) WithIgnore(ig worktree.Ignore) Target {
	if fn, ok := ig.(worktree.IgnoreFunc); ok && fn == nil {
		ig = nil
	}
	t.ignore = ig
	return t
}

func (t Target) checkoutIgnore() worktree.Ignore {
	if t.ignore != nil {
		if fn, ok := t.ignore.(worktree.IgnoreFunc); ok && fn == nil {
			// fall through
		} else {
			return t.ignore
		}
	}
	if t.wt != nil && t.wt.Ignore() != nil {
		return worktree.IgnoreFunc(func(context.Context, string, bool) (bool, error) {
			return false, nil
		})
	}
	return nil
}

// WithHeadRef returns a copy of t resolving implicit HEAD operations against
// headRef (an empty name resets to `"HEAD"`), detaching any attached
// [*worktree.Worktree] whose HeadRef differs so Target never carries two
// competing head bindings.
func (t Target) WithHeadRef(headRef reference.Name) Target {
	if headRef.IsZero() {
		headRef = reference.MustNewName("HEAD")
	}
	t.headRef = headRef
	if t.wt != nil && headRef != effectiveWorktreeHead(t.wt) {
		t.wt = nil
	}
	return t
}

// WithConfig returns a copy of t using cfg for optional branch-tracking and
// checkout-guess configuration operations.
func (t Target) WithConfig(cfg ConfigReader) Target {
	t.cfg = cfg
	return t
}

// WithTracking returns a copy of t using tr for `@{upstream}` and `@{push}`
// revision-expression evaluation.
func (t Target) WithTracking(tr revision.TrackingSource) Target {
	t.tracking = tr
	return t
}

// WithWorktrees returns a copy of t using src for multi-worktree checked-out
// branch inspection.
func (t Target) WithWorktrees(src porcrefs.WorktreeSource) Target {
	t.worktrees = src
	return t
}

// WithSubmodules returns a copy of t using sub for optional submodule
// recursion, absorption, removal, and relocation.
func (t Target) WithSubmodules(sub *porcsub.Target) Target {
	t.submodules = sub
	return t
}

// Valid reports whether t was constructed with valid worktree, store, or
// workspace capabilities.
func (t Target) Valid() bool {
	if t.wt != nil {
		return t.wt.Format().Valid() && t.wt.Objects() != nil && t.wt.References() != nil
	}
	return (t.format.Valid() && t.objs != nil) || t.ws != nil
}

// Format returns the object hash format of t (or `object.FormatUnset` on a
// format-untyped [ForWorkspace] target).
func (t Target) Format() object.Format {
	if t.wt != nil {
		return t.wt.Format()
	}
	return t.format
}

// Worktree returns the underlying [*worktree.Worktree] of t, if any.
func (t Target) Worktree() *worktree.Worktree { return t.wt }

// HeadRef returns the effective HEAD reference name of t (`wt.HeadRef()` when
// attached to a worktree, `t`'s configured head reference when non-zero, or `"HEAD"`).
func (t Target) HeadRef() reference.Name {
	return t.headRefName()
}

// Config returns the optional [ConfigReader] attached to t.
func (t Target) Config() ConfigReader { return t.cfg }

// Tracking returns the optional [revision.TrackingSource] attached to t.
func (t Target) Tracking() revision.TrackingSource { return t.tracking }

// Worktrees returns the optional [porcrefs.WorktreeSource] attached to t.
func (t Target) Worktrees() porcrefs.WorktreeSource { return t.worktrees }

// Submodules returns the optional [*porcsub.Target] attached to t.
func (t Target) Submodules() *porcsub.Target { return t.submodules }

func (t Target) effectiveObjects() object.Reader {
	if t.wt != nil {
		return t.wt.Objects()
	}
	return t.objs
}

func (t Target) effectiveRefs() reference.Reader {
	if t.wt != nil {
		return t.wt.References()
	}
	return t.refs
}

func (t Target) effectiveIndex() index.Reader {
	if t.wt != nil && t.wt.IndexStore() != nil {
		return t.wt.IndexStore()
	}
	return t.idx
}

func (t Target) requireConfigStore(subject string) (ConfigStore, error) {
	if t.cfg == nil {
		return nil, nil
	}
	cs, ok := t.cfg.(ConfigStore)
	if !ok {
		return nil, &object.CapabilityUnavailableError{
			Capability: "worktree.ConfigStore",
			Subject:    subject,
		}
	}
	return cs, nil
}

func (t Target) checkWorkspaceFormat() error {
	if t.idx != nil {
		idxFmt := t.idx.Format()
		if !idxFmt.Valid() {
			return &InvalidOptionsError{
				Operation: "Target",
				Option:    "idx",
				Reason:    "index.Reader must report a valid object.Format",
			}
		}
		if t.Format().Valid() && idxFmt != t.Format() {
			return &object.FormatMismatchError{
				Expected: t.Format(),
				Actual:   idxFmt,
			}
		}
	}
	if t.ws != nil && t.Format().Valid() {
		if f, ok := worktree.UnwrapWorkspaceAs[object.Formatter](t.ws); ok && f.Format().Valid() && f.Format() != t.Format() {
			return &object.FormatMismatchError{
				Expected: t.Format(),
				Actual:   f.Format(),
			}
		}
	}
	return nil
}

func (t Target) validateHeadRef(op string) error {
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
	return nil
}

func (t Target) requireWorktree(op string, needWorkspace, needIndex bool) (*worktree.Worktree, error) {
	if err := t.validateHeadRef(op); err != nil {
		return nil, err
	}
	if t.wt == nil || !t.wt.Format().Valid() || t.wt.Objects() == nil || t.wt.References() == nil {
		return nil, &InvalidOptionsError{
			Operation: op,
			Option:    "target",
			Reason:    "target must be constructed from a valid *worktree.Worktree",
		}
	}
	if needIndex && t.wt.IndexStore() == nil {
		return nil, &InvalidOptionsError{
			Operation: op,
			Option:    "target",
			Reason:    "Worktree has no configured index.Store",
		}
	}
	if needWorkspace && t.wt.Workspace() == nil {
		return nil, &InvalidOptionsError{
			Operation: op,
			Option:    "target",
			Reason:    "Worktree has no configured Workspace",
		}
	}
	return t.wt, nil
}

func (t Target) refsTarget() (porcrefs.Target, error) {
	var rt porcrefs.Target
	var err error
	if t.wt != nil {
		rt, err = porcrefs.ForWorktree(t.wt)
		if err == nil && t.wt.HeadRef().IsZero() && !t.headRef.IsZero() {
			rt = rt.WithHeadRef(t.headRef)
		}
	} else {
		rt, err = porcrefs.ForStores(t.objs, t.refs, t.format)
		if err == nil && !t.headRef.IsZero() {
			rt = rt.WithHeadRef(t.headRef)
		}
	}
	if err != nil {
		return porcrefs.Target{}, err
	}
	if t.cfg != nil {
		rt = rt.WithConfig(t.cfg)
	}
	if t.tracking != nil {
		rt = rt.WithTracking(t.tracking)
	}
	if t.worktrees != nil {
		rt = rt.WithWorktrees(t.worktrees)
	}
	return rt, nil
}

func (t Target) aliasedRefs() reference.Reader {
	return revparse.AliasHead(t.effectiveRefs(), t.headRefName())
}

func (t Target) historySource() revparse.HistorySource {
	refs := t.effectiveRefs()
	if refs == nil {
		return nil
	}
	return revparse.AliasHeadHistory(revparse.HistoryFromReferences(refs), t.headRefName())
}

func (t Target) headRefName() reference.Name {
	if !t.headRef.IsZero() {
		return t.headRef
	}
	return reference.MustNewName("HEAD")
}

func validateWorktreeIdentityHooks(op string, resolver merge.IdentityResolver, clk object.Clock) error {
	if fn, ok := resolver.(merge.IdentityResolverFunc); ok && fn == nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "IdentityResolver",
			Reason:    "nil IdentityResolverFunc",
		}
	}
	if fn, ok := clk.(object.ClockFunc); ok && fn == nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Clock",
			Reason:    "nil ClockFunc",
		}
	}
	return nil
}

func validateWorktreeCommitterInputs(op string, committer *merge.Actor, resolver merge.IdentityResolver, clk object.Clock) error {
	if err := validateWorktreeIdentityHooks(op, resolver, clk); err != nil {
		return err
	}
	if committer != nil && committer.When != nil && committer.When.Seconds < 1 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Committer.When",
			Reason:    "timestamp seconds must be >= 1",
		}
	}
	return nil
}

func defaultWorktreeRecordedTime(clk object.Clock) object.RecordedTime {
	if clk != nil {
		now := clk.Now()
		_, offSec := now.Zone()
		return object.RecordedTime{
			Seconds:       max(int64(1), now.Unix()),
			OffsetMinutes: int16(offSec / 60),
		}
	}
	return object.RecordedTime{Seconds: 1, OffsetMinutes: 0}
}

func resolveReflogCommitter(
	ctx context.Context,
	op string,
	committer *merge.Actor,
	resolver merge.IdentityResolver,
	clk object.Clock,
) (object.Identity, error) {
	if err := validateWorktreeIdentityHooks(op, resolver, clk); err != nil {
		return object.Identity{}, err
	}
	defWhen := defaultWorktreeRecordedTime(clk)
	if committer != nil {
		when := defWhen
		if committer.When != nil {
			if committer.When.Seconds < 1 {
				return object.Identity{}, &InvalidOptionsError{
					Operation: op,
					Option:    "Committer.When",
					Reason:    "timestamp seconds must be >= 1",
				}
			}
			when = *committer.When
		}
		return object.Identity{
			Name:  cmp.Or(committer.Name, "git-go"),
			Email: cmp.Or(committer.Email, "git-go@localhost"),
			When:  when,
		}, nil
	}
	if resolver != nil {
		if err := ctx.Err(); err != nil {
			return object.Identity{}, err
		}
		act, err := resolver.ResolveIdentity(ctx, merge.IdentityReflog)
		if err != nil {
			return object.Identity{}, err
		}
		when := defWhen
		if act.When != nil && act.When.Seconds >= 1 {
			when = *act.When
		}
		return object.Identity{
			Name:  cmp.Or(act.Name, "git-go"),
			Email: cmp.Or(act.Email, "git-go@localhost"),
			When:  when,
		}, nil
	}
	return object.Identity{
		Name:  "git-go",
		Email: "git-go@localhost",
		When:  defWhen,
	}, nil
}

func compilePathspecs(
	ctx context.Context,
	op string,
	prefix string,
	rawSpecs []string,
	explicitSel diff.Selector,
	glob pattern.GlobCompiler,
	attrs attr.Reader,
) (diff.Selector, *pathspec.Pathspec, error) {
	if fn, ok := glob.(pattern.GlobCompilerFunc); ok && fn == nil {
		return nil, nil, &InvalidOptionsError{
			Operation: op,
			Option:    "GlobCompiler",
			Reason:    "nil GlobCompilerFunc",
		}
	}
	if explicitSel != nil {
		if fn, ok := explicitSel.(diff.SelectorFunc); ok && fn == nil {
			explicitSel = nil
		}
	}
	if explicitSel != nil && len(rawSpecs) > 0 {
		return nil, nil, &InvalidOptionsError{
			Operation: op,
			Option:    "Selector",
			Reason:    "Selector and Pathspecs cannot both be set",
		}
	}
	if explicitSel != nil {
		return explicitSel, nil, nil
	}
	if len(rawSpecs) == 0 {
		return nil, nil, nil
	}
	spec, err := pathspec.ParseWithCompiler(context.WithoutCancel(ctx), prefix, pathspec.ScopeWholeTree, glob, rawSpecs...)
	if err != nil {
		return nil, nil, &InvalidOptionsError{
			Operation: op,
			Option:    "Pathspecs",
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	if spec.HasAttrPredicates() && attrs != nil {
		return spec.SelectorWithAttrs(attrs), &spec, nil
	}
	return spec.Selector(), &spec, nil
}

func peelObjectIDToCommit(ctx context.Context, objs object.Reader, id object.ID) (object.Commit, error) {
	raw, err := objs.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	peeled, err := revision.PeelToKind(ctx, object.BindReader(raw, objs), object.KindCommit)
	if err != nil {
		return nil, err
	}
	return peeled.(object.Commit), nil
}

func peelObjectIDToTree(ctx context.Context, objs object.Reader, id object.ID) (object.Tree, error) {
	raw, err := objs.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	peeled, err := revision.PeelToKind(ctx, object.BindReader(raw, objs), object.KindTree)
	if err != nil {
		return nil, err
	}
	return object.BindReader(peeled, objs).(object.Tree), nil
}

func resolveSingleRevision(
	ctx context.Context,
	target Target,
	op string,
	optionName string,
	rawSpec string,
	hint revision.DisambiguationHint,
	dateParser revparse.DateParser,
	allowFetch bool,
) (revparse.ObjectResult, error) {
	objs := target.effectiveObjects()
	refs := target.effectiveRefs()
	headName := target.headRefName()
	if rawSpec == "" || rawSpec == headName.String() {
		if refs == nil {
			return revparse.ObjectResult{}, &PreconditionFailedError{
				Operation: op,
				Check:     optionName,
				Subject:   headName.String(),
				Reason:    "target has no configured reference.Reader",
			}
		}
		res, rErr := reference.Resolve(ctx, refs, headName)
		if rErr != nil {
			return revparse.ObjectResult{}, &PreconditionFailedError{
				Operation: op,
				Check:     optionName,
				Subject:   headName.String(),
				Reason:    rErr.Error(),
				Cause:     rErr,
			}
		}
		if res.Unborn || !res.ID.IsSet() {
			return revparse.ObjectResult{}, &PreconditionFailedError{
				Operation: op,
				Check:     optionName,
				Subject:   headName.String(),
				Reason:    fmt.Sprintf("%s is unborn", headName),
			}
		}
		if _, oErr := objs.Object(ctx, res.ID); oErr != nil {
			return revparse.ObjectResult{}, &PreconditionFailedError{
				Operation: op,
				Check:     optionName,
				Subject:   headName.String(),
				Reason:    oErr.Error(),
				Cause:     oErr,
			}
		}
		return revparse.ObjectResult{
			ID:                res.ID,
			ResolvedReference: res.Name,
			MatchedReference:  headName,
		}, nil
	}
	idxR := target.effectiveIndex()
	rOpts := revparse.DefaultResolveOptions()
	rOpts.Disambiguate = hint
	rOpts.History = target.historySource()
	rOpts.Tracking = target.tracking
	if idxR != nil {
		rOpts.Index = idxR
	}
	rOpts.DateParser = dateParser
	rOpts.AllowPromisorFetch = allowFetch

	res, err := revparse.Resolve(ctx, objs, target.aliasedRefs(), target.Format(), rawSpec, rOpts)
	if err != nil {
		return revparse.ObjectResult{}, &PreconditionFailedError{
			Operation: op,
			Check:     optionName,
			Subject:   rawSpec,
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	if res.IsRange {
		return revparse.ObjectResult{}, &InvalidOptionsError{
			Operation: op,
			Option:    optionName,
			Value:     rawSpec,
			Reason:    "revision must resolve to a single object, not a range",
		}
	}
	return res.Object, nil
}

func inspectHeadState(ctx context.Context, target Target) (branch reference.Name, detached, unborn bool, commitID object.ID, headTree object.Tree, err error) {
	objs := target.effectiveObjects()
	refs := target.effectiveRefs()
	if refs == nil {
		return reference.Name{}, false, true, object.ID{}, nil, nil
	}
	headRef := target.headRefName()
	val, lErr := refs.Lookup(ctx, headRef)
	if lErr != nil {
		if errors.Is(lErr, reference.ErrNotExist) {
			return reference.Name{}, false, true, object.ID{}, nil, nil
		}
		return reference.Name{}, false, false, object.ID{}, nil, lErr
	}
	if val.IsSymbolic() {
		branch = val.Target()
		res, rErr := reference.Resolve(ctx, refs, headRef)
		if rErr != nil {
			if errors.Is(rErr, reference.ErrNotExist) || errors.Is(rErr, reference.ErrUnresolvable) {
				return branch, false, true, object.ID{}, nil, nil
			}
			return reference.Name{}, false, false, object.ID{}, nil, rErr
		}
		if res.Unborn || !res.ID.IsSet() {
			return branch, false, true, object.ID{}, nil, nil
		}
		commitID = res.ID
	} else {
		detached = true
		commitID = val.TargetID()
	}
	c, cErr := peelObjectIDToCommit(ctx, objs, commitID)
	if cErr != nil {
		return branch, detached, false, commitID, nil, cErr
	}
	tr, tErr := c.Tree(ctx)
	if tErr != nil {
		return branch, detached, false, commitID, nil, tErr
	}
	return branch, detached, false, c.ID(), object.BindReader(tr, objs).(object.Tree), nil
}
