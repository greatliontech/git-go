package stash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

var stashRefName = reference.MustNewName("refs/stash")

// Target bundles the narrow store capabilities or worktree parts operated on by
// `porcelain/stash` as a single coherent source of truth.
type Target struct {
	format   object.Format
	objs     object.Reader
	refs     reference.Reader
	wt       *worktree.Worktree
	headRef  reference.Name
	cfg      porcwt.ConfigReader
	tracking revision.TrackingSource
}

func effectiveWorktreeHead(wt *worktree.Worktree) reference.Name {
	if wt != nil && !wt.HeadRef().IsZero() {
		return wt.HeadRef()
	}
	return reference.MustNewName("HEAD")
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
	return Target{
		format:  wt.Format(),
		objs:    wt.Objects(),
		refs:    wt.References(),
		wt:      wt,
		headRef: effectiveWorktreeHead(wt),
	}, nil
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
	return Target{
		format:  repo.Format(),
		objs:    repo.Objects(),
		refs:    repo.References(),
		headRef: repo.ImplicitHead(),
	}, nil
}

// ForStores constructs a [Target] directly from narrow `objs` and `refs`
// capability interfaces without requiring an assembled [*repository.Repository]
// or [*worktree.Worktree].
func ForStores(objs object.Reader, refs reference.Reader, format object.Format) (Target, error) {
	if objs == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForStores",
			Option:    "objs",
			Reason:    "object.Reader must not be nil",
		}
	}
	if refs == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForStores",
			Option:    "refs",
			Reason:    "reference.Reader must not be nil",
		}
	}
	var objFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
		objFmt = f.Format()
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
		format: effFmt,
		objs:   objs,
		refs:   refs,
	}, nil
}

func sameInterface(a, b any) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// WithWorktree returns a copy of t attached to wt's per-worktree references
// (preserving `t.format` and `t.objs`, or detaching `wt` while retaining `t`'s
// existing `objs` and `refs` when wt is nil).
func (t Target) WithWorktree(wt *worktree.Worktree) Target {
	t.wt = wt
	if wt != nil {
		t.refs = wt.References()
		t.headRef = effectiveWorktreeHead(wt)
	}
	return t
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

// WithConfig attaches optional branch/switch configuration capability to t.
func (t Target) WithConfig(cfg porcwt.ConfigReader) Target {
	t.cfg = cfg
	return t
}

// WithTracking attaches optional upstream/push tracking source to t.
func (t Target) WithTracking(tr revision.TrackingSource) Target {
	t.tracking = tr
	return t
}

// Valid reports whether t holds a valid format and non-nil object and reference
// readers.
func (t Target) Valid() bool {
	return t.format.Valid() && t.objs != nil && t.refs != nil
}

// Format returns the hash format of t.
func (t Target) Format() object.Format { return t.format }

// Objects returns the active [object.Reader] of t.
func (t Target) Objects() object.Reader { return t.objs }

// References returns the active [reference.Reader] of t.
func (t Target) References() reference.Reader { return t.refs }

// Worktree returns the optional [*worktree.Worktree] of t.
func (t Target) Worktree() *worktree.Worktree { return t.wt }

// HeadRef returns the effective HEAD reference name of t, defaulting when unset
// to `"HEAD"`.
func (t Target) HeadRef() reference.Name {
	if !t.headRef.IsZero() {
		return t.headRef
	}
	return reference.MustNewName("HEAD")
}

// Config returns the optional [porcwt.ConfigReader] of t.
func (t Target) Config() porcwt.ConfigReader { return t.cfg }

// Tracking returns the optional [revision.TrackingSource] of t.
func (t Target) Tracking() revision.TrackingSource { return t.tracking }

func (t Target) requireStores(op string) error {
	if !t.Valid() {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "target",
			Reason:    "target must be constructed via ForWorktree, ForRepository, or ForStores",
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
	return nil
}

func (t Target) requireReflogBatchUpdater(op string) error {
	if _, err := t.requireRefStore(op); err != nil {
		return err
	}
	if _, ok := reference.UnwrapAs[reflog.BatchUpdater](t.refs); !ok {
		return &object.CapabilityUnavailableError{
			Capability: "reflog.BatchUpdater",
			Subject:    op,
		}
	}
	return nil
}

func (t Target) requirePersister(op string) (object.Persister, error) {
	if err := t.requireStores(op); err != nil {
		return nil, err
	}
	if p, ok := t.objs.(object.Persister); ok && p != nil {
		return p, nil
	}
	if p, ok := object.UnwrapAs[object.Persister](t.objs); ok && p != nil {
		return p, nil
	}
	return nil, &object.CapabilityUnavailableError{
		Capability: "object.Persister",
		Subject:    op,
	}
}

func (t Target) requireRefStore(op string) (reference.Store, error) {
	if err := t.requireStores(op); err != nil {
		return nil, err
	}
	if st, ok := t.refs.(reference.Store); ok && st != nil {
		return st, nil
	}
	if st, ok := reference.UnwrapAs[reference.Store](t.refs); ok && st != nil {
		return st, nil
	}
	return nil, &object.CapabilityUnavailableError{
		Capability: "reference.Store",
		Subject:    op,
	}
}

func (t Target) requireWorktree(op string) (*worktree.Worktree, error) {
	if err := t.requireStores(op); err != nil {
		return nil, err
	}
	if t.wt == nil {
		return nil, &InvalidOptionsError{
			Operation: op,
			Option:    "target",
			Reason:    op + " requires a worktree target (ForWorktree)",
		}
	}
	if t.wt.Workspace() == nil || t.wt.IndexStore() == nil {
		return nil, &InvalidOptionsError{
			Operation: op,
			Option:    "target",
			Reason:    "Worktree must have both Workspace and IndexStore configured",
		}
	}
	return t.wt, nil
}

func (t Target) worktreePorcelainTarget() (porcwt.Target, error) {
	pt, err := porcwt.ForWorktree(t.wt)
	if err != nil {
		return porcwt.Target{}, err
	}
	if t.wt != nil && t.wt.HeadRef().IsZero() && !t.headRef.IsZero() {
		pt = pt.WithHeadRef(t.headRef)
	}
	if t.cfg != nil {
		pt = pt.WithConfig(t.cfg)
	}
	if t.tracking != nil {
		pt = pt.WithTracking(t.tracking)
	}
	return pt, nil
}

func (t Target) aliasedRefs() reference.Reader {
	return revparse.AliasHead(t.refs, t.HeadRef())
}

func (t Target) historySource() revparse.HistorySource {
	if t.refs == nil {
		return nil
	}
	return revparse.AliasHeadHistory(revparse.HistoryFromReferences(t.refs), t.HeadRef())
}

func validateStashIdentityHooks(op string, resolver merge.IdentityResolver, clk object.Clock) error {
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

func defaultStashRecordedTime(clk object.Clock) object.RecordedTime {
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

func resolveStashReflogIdentity(
	ctx context.Context,
	op string,
	committer *merge.Actor,
	resolver merge.IdentityResolver,
	clk object.Clock,
) (object.Identity, error) {
	if err := validateStashIdentityHooks(op, resolver, clk); err != nil {
		return object.Identity{}, err
	}
	defTime := defaultStashRecordedTime(clk)
	if committer != nil {
		when := defTime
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
			Name:  cmp.Or(committer.Name, "git stash"),
			Email: cmp.Or(committer.Email, "git@stash"),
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
		when := defTime
		if act.When != nil && act.When.Seconds >= 1 {
			when = *act.When
		}
		return object.Identity{
			Name:  cmp.Or(act.Name, "git stash"),
			Email: cmp.Or(act.Email, "git@stash"),
			When:  when,
		}, nil
	}
	return object.Identity{
		Name:  "git stash",
		Email: "git@stash",
		When:  defTime,
	}, nil
}

func resolveFallbackStashActor(actor *merge.Actor, clk object.Clock) *merge.Actor {
	defTime := defaultStashRecordedTime(clk)
	when := defTime
	name := "git stash"
	email := "git@stash"
	if actor != nil {
		if actor.Name != "" {
			name = actor.Name
		}
		if actor.Email != "" {
			email = actor.Email
		}
		if actor.When != nil && actor.When.Seconds >= 1 {
			when = *actor.When
		}
	}
	return merge.ActorFromIdentity(object.Identity{
		Name:  name,
		Email: email,
		When:  when,
	})
}

type inspectedStash struct {
	wCommit object.Commit
	hCommit object.Commit
	iCommit object.Commit
	uCommit object.Commit
	wTree   object.Tree
	hTree   object.Tree
	iTree   object.Tree
	uTree   object.Tree
}

func inspectStashCommits(ctx context.Context, op string, objs object.Reader, format object.Format, id object.ID, strictTopology bool) (inspectedStash, error) {
	var out inspectedStash
	if !id.IsSet() || id.Format() != format || id.IsNull() {
		return out, &InvalidStashError{
			Operation: op,
			ID:        id,
			Check:     "id",
			Reason:    "valid non-null stash commit ID is required",
		}
	}
	raw, err := objs.Object(ctx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return out, &InvalidStashError{
				Operation: op,
				ID:        id,
				Check:     "lookup",
				Reason:    "stash commit object not found",
				Cause:     err,
			}
		}
		return out, err
	}
	peeled, err := revision.PeelNonTag(ctx, object.BindReader(raw, objs))
	if err != nil {
		return out, err
	}
	wc, ok := peeled.(object.Commit)
	if !ok {
		return out, &InvalidStashError{
			Operation: op,
			ID:        id,
			Check:     "kind",
			Reason:    fmt.Sprintf("expected commit, got %s", peeled.Kind()),
		}
	}
	wc = object.BindReader(wc, objs).(object.Commit)
	parents, err := wc.Parents(ctx)
	if err != nil {
		return out, err
	}
	if len(parents) < 2 || (strictTopology && len(parents) > 3) {
		return out, &InvalidStashError{
			Operation: op,
			ID:        wc.ID(),
			Check:     "parents",
			Reason:    fmt.Sprintf("stash commit must have 2 or 3 parents, got %d", len(parents)),
		}
	}
	hc := object.BindReader(parents[0], objs).(object.Commit)
	ic := object.BindReader(parents[1], objs).(object.Commit)
	if strictTopology {
		iParents, pErr := ic.Parents(ctx)
		if pErr != nil {
			return out, pErr
		}
		if len(iParents) != 1 || iParents[0].ID() != hc.ID() {
			return out, &InvalidStashError{
				Operation: op,
				ID:        wc.ID(),
				Check:     "index-parent",
				Reason:    "index parent I must have H as its sole parent",
			}
		}
	}
	wt, err := wc.Tree(ctx)
	if err != nil {
		return out, err
	}
	ht, err := hc.Tree(ctx)
	if err != nil {
		return out, err
	}
	it, err := ic.Tree(ctx)
	if err != nil {
		return out, err
	}
	out.wCommit = wc
	out.hCommit = hc
	out.iCommit = ic
	out.wTree = object.BindReader(wt, objs).(object.Tree)
	out.hTree = object.BindReader(ht, objs).(object.Tree)
	out.iTree = object.BindReader(it, objs).(object.Tree)
	if len(parents) >= 3 {
		uc := object.BindReader(parents[2], objs).(object.Commit)
		if strictTopology {
			uParents, uErr := uc.Parents(ctx)
			if uErr != nil {
				return out, uErr
			}
			if len(uParents) != 0 {
				return out, &InvalidStashError{
					Operation: op,
					ID:        wc.ID(),
					Check:     "untracked-parent",
					Reason:    "untracked parent U must be parentless",
				}
			}
		}
		ut, uErr := uc.Tree(ctx)
		if uErr != nil {
			return out, uErr
		}
		out.uCommit = uc
		out.uTree = object.BindReader(ut, objs).(object.Tree)
	}
	return out, nil
}

// storeStashOnStack updates `refs/stash` to `stashID` with a required reflog
// entry, optionally deleting a historyless `refs/stash` first when
// `deleteHistoryless` is true (`Push`).
func storeStashOnStack(
	ctx context.Context,
	target Target,
	stashID object.ID,
	committer object.Identity,
	rawMessage string,
	deleteHistoryless bool,
	waitBound time.Duration,
	events EventSink,
	op string,
	steps *[]StepRecord,
) (changed bool, deletedHistoryless bool, err error) {
	refs, err := target.requireRefStore(op)
	if err != nil {
		return false, false, err
	}
	updCtx := ctx
	if target.wt != nil {
		updCtx = worktree.WithOwnUpdate(updCtx, target.wt)
	}

	var lockTimeout opt.Val[time.Duration]
	if waitBound > 0 {
		lockTimeout = opt.Of(waitBound)
	}

	curVal, lErr := refs.Lookup(ctx, stashRefName)
	refExists := lErr == nil
	if lErr != nil && !errors.Is(lErr, reference.ErrNotExist) {
		return false, false, lErr
	}

	expectOld := reference.ExpectAny()
	if deleteHistoryless && refExists {
		hasHist := false
		if hc, ok := reference.UnwrapAs[reflog.Checker](refs); ok {
			var hErr error
			hasHist, hErr = hc.HasHistory(ctx, stashRefName)
			if hErr != nil {
				return false, false, hErr
			}
		} else if hr, ok := reference.UnwrapAs[reflog.Reader](refs); ok {
			ents, hErr := hr.History(ctx, stashRefName)
			if hErr == nil && len(ents) > 0 {
				hasHist = true
			}
		}
		if !hasHist {
			// delete historyless `refs/stash` expecting its observed value (and `Exists:
			// false` history so `RetentionSurvivesAllDeletes` stores under
			// `core.logAllRefUpdates=always` never synthesize a delete reflog entry and
			// concurrent reflog appends fail cleanly), then store W expecting absence so
			// the first entry's old ID is zero.
			expRef := reference.ExpectValue(curVal)
			expHist := reflog.ExpectAbsent()
			if del, ok := reference.UnwrapAs[reflog.Deleter](refs); ok {
				if _, dErr := del.DeleteHistory(updCtx, reflog.DeleteRequest{
					Name:            stashRefName,
					RemoveAll:       true,
					DeleteRef:       true,
					ExpectedRef:     expRef,
					ExpectedHistory: expHist,
					LockTimeout:     lockTimeout,
				}); dErr != nil {
					return false, false, dErr
				}
			} else {
				delCtx := reflog.WithLogMetadata(updCtx, committer, "")
				if _, dErr := refs.Update(delCtx, reference.Batch{
					Updates: []reference.Update{{
						Name:    stashRefName,
						Old:     expRef,
						New:     reference.Delete(),
						NoDeref: true,
					}},
					LockTimeout: lockTimeout,
				}); dErr != nil {
					return false, false, dErr
				}
			}
			deletedHistoryless = true
			refExists = false
			expectOld = reference.ExpectNoRef()
			recordCompletedStep(ctx, events, steps, op, "delete-historyless-stash-ref", stashRefName.String())
		}
	}

	if refExists && curVal.IsDirect() && curVal.TargetID() == stashID {
		// Unchanged update: direct updates to an identical target ID append no history entry.
		return false, deletedHistoryless, nil
	}

	normMsg := merge.NormalizeHistoryMessage(rawMessage)
	res, err := reflog.Update(updCtx, refs, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name:    stashRefName,
			Old:     expectOld,
			New:     reference.SetDirect(stashID),
			NoDeref: true,
			Log: opt.Of(reflog.Input{
				Committer: committer,
				Message:   normMsg,
			}),
		}},
		LockTimeout: lockTimeout,
	})
	if err != nil {
		return false, deletedHistoryless, err
	}
	changed = len(res.Outcomes) > 0 && res.Outcomes[0].Applied
	if changed {
		recordCompletedStep(ctx, events, steps, op, "store-stash-ref", stashID.String())
	}
	return changed, deletedHistoryless, nil
}
