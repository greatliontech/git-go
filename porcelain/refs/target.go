package refs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

func sameInterface(a, b any) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// ConfigReader is the read-only configuration capability seam for branch, tag,
// and reference-listing compositions.
//
// `*config/remote.RepositoryConfigStore` satisfies ConfigReader implicitly.
type ConfigReader interface {
	ReadBranchSettings(ctx context.Context) (settings.BranchSettings, error)
	LookupBranchTracking(
		ctx context.Context,
		branch string,
		format object.Format,
		refs reference.Reader,
	) (settings.BranchTrackingInfo, error)
	ResolveRemoteTrackingMatches(
		ctx context.Context,
		targetRef reference.Name,
		format object.Format,
	) ([]settings.RemoteTrackingMatch, error)
}

// ConfigStore extends [ConfigReader] with atomic branch-section and
// upstream-tracking configuration mutations.
//
// `*config/remote.RepositoryConfigStore` satisfies ConfigStore implicitly,
// while pure programmatic callers may supply an in-memory or database-backed
// implementation without `.gitconfig` files on disk.
type ConfigStore interface {
	ConfigReader
	SetBranchTracking(
		ctx context.Context,
		req settings.SetBranchTrackingRequest,
	) error
	UnsetBranchUpstream(
		ctx context.Context,
		branch string,
		waitBound time.Duration,
	) (existed bool, err error)
	RemoveBranchSection(
		ctx context.Context,
		branch string,
		waitBound time.Duration,
	) (removed bool, err error)
	RenameBranchSection(
		ctx context.Context,
		oldBranch, newBranch string,
		waitBound time.Duration,
	) (renamed bool, err error)
	CopyBranchSection(
		ctx context.Context,
		srcBranch, dstBranch string,
		waitBound time.Duration,
	) (copied bool, err error)
}

// WorktreeAttachment describes a worktree's checked-out reference state for
// [ListReferences] and checked-out branch inspection.
type WorktreeAttachment struct {
	WorktreeID       string
	HeadRef          reference.Name
	CheckedOutBranch reference.Name
	HeadCommitID     object.ID
	Detached         bool
	Unborn           bool
}

// WorktreeSource enumerates attached worktree states without coupling
// `porcelain/refs` to concrete `.git/worktrees` layout.
type WorktreeSource interface {
	WorktreeAttachments(ctx context.Context) ([]WorktreeAttachment, error)
}

// WorktreeSourceFunc adapts an ordinary function to [WorktreeSource].
type WorktreeSourceFunc func(ctx context.Context) ([]WorktreeAttachment, error)

// WorktreeAttachments invokes f(ctx), returning (nil, nil) when f is nil and
// panicking on a nil ctx.
func (f WorktreeSourceFunc) WorktreeAttachments(ctx context.Context) ([]WorktreeAttachment, error) {
	if ctx == nil {
		panic("porcelain/refs: nil context.Context in WorktreeSourceFunc.WorktreeAttachments is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, nil
	}
	return f(ctx)
}

func hasWorktreeSource(s WorktreeSource) bool {
	if s == nil {
		return false
	}
	if fn, ok := s.(WorktreeSourceFunc); ok && fn == nil {
		return false
	}
	return true
}

func inspectWorktreeAttachment(ctx context.Context, wt *worktree.Worktree) (WorktreeAttachment, error) {
	if wt == nil {
		return WorktreeAttachment{}, nil
	}
	headRef := wt.HeadRef()
	if headRef.IsZero() {
		headRef = reference.MustNewName("HEAD")
	}
	att := WorktreeAttachment{
		WorktreeID: wt.ID(),
		HeadRef:    headRef,
	}
	wtRefs := wt.References()
	if wtRefs == nil {
		return att, nil
	}
	val, err := wtRefs.Lookup(ctx, headRef)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			att.Unborn = true
			return att, nil
		}
		return WorktreeAttachment{}, err
	}
	if val.IsSymbolic() {
		att.CheckedOutBranch = val.Target()
		res, rErr := reference.Resolve(ctx, wtRefs, headRef)
		if rErr != nil {
			if errors.Is(rErr, reference.ErrNotExist) || errors.Is(rErr, reference.ErrUnresolvable) {
				att.Unborn = true
				return att, nil
			}
			return WorktreeAttachment{}, rErr
		}
		if res.Unborn || !res.ID.IsSet() {
			att.Unborn = true
		} else {
			att.HeadCommitID = res.ID
		}
		return att, nil
	}
	att.Detached = true
	att.HeadCommitID = val.TargetID()
	return att, nil
}

// WorktreesFromRegistry adapts a [repository.WorktreeRegistry] to
// [WorktreeSource].
func WorktreesFromRegistry(reg repository.WorktreeRegistry, format object.Format) WorktreeSource {
	if reg == nil {
		return nil
	}
	return WorktreeSourceFunc(func(ctx context.Context) ([]WorktreeAttachment, error) {
		var out []WorktreeAttachment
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
			att, err := inspectWorktreeAttachment(ctx, wt)
			if err != nil {
				return err
			}
			out = append(out, att)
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
		return out, nil
	})
}

// Target bundles the capability interfaces operated on by `porcelain/refs`.
//
// Target maintains a single source of truth for each part: when attached to a
// [*worktree.Worktree] via [ForWorktree] or [Target.WithWorktree], `objs` and
// `refs` reflect `wt.Objects` and `wt.References`, and reference-history access
// is derived directly from `refs` via `reference.UnwrapAs`.
type Target struct {
	format    object.Format
	objs      object.Reader
	refs      reference.Reader
	wt        *worktree.Worktree
	headRef   reference.Name
	worktrees WorktreeSource
	cfg       ConfigReader
	tracking  revision.TrackingSource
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
	var wtSrc WorktreeSource
	if reg, err := repo.RequireRegistry("ForRepository"); err == nil {
		wtSrc = WorktreesFromRegistry(reg, repo.Format())
	}
	return Target{
		format:    repo.Format(),
		objs:      repo.Objects(),
		refs:      repo.References(),
		headRef:   repo.ImplicitHead(),
		worktrees: wtSrc,
	}, nil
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
		format: effFmt,
		objs:   objs,
		refs:   refs,
	}, nil
}

// WithWorktree returns a copy of t attached to wt's per-worktree references
// (preserving `t.format` and `t.objs`, or detaching `wt` while retaining
// `objs` and `refs` when wt is nil).
func (t Target) WithWorktree(wt *worktree.Worktree) Target {
	t.wt = wt
	if wt != nil {
		t.refs = wt.References()
		t.headRef = effectiveWorktreeHead(wt)
	}
	return t
}

// WithHeadRef returns a copy of t resolving implicit HEAD comparisons against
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

// WithConfig returns a copy of t using cfg for optional branch-tracking,
// upstream, section, and sort configuration operations.
func (t Target) WithConfig(cfg ConfigReader) Target {
	t.cfg = cfg
	return t
}

// WithWorktrees returns a copy of t using src for worktree-attachment reporting.
func (t Target) WithWorktrees(src WorktreeSource) Target {
	t.worktrees = src
	return t
}

// WithTracking returns a copy of t using tr for `@{upstream}` and `@{push}`
// revision-expression evaluation.
func (t Target) WithTracking(tr revision.TrackingSource) Target {
	t.tracking = tr
	return t
}

// Valid reports whether t holds a valid format and non-nil object and reference
// readers.
func (t Target) Valid() bool {
	return t.format.Valid() && t.objs != nil && t.refs != nil
}

// Format returns the object hash format of t.
func (t Target) Format() object.Format { return t.format }

// Objects returns the [object.Reader] of t.
func (t Target) Objects() object.Reader { return t.objs }

// References returns the [reference.Reader] of t.
func (t Target) References() reference.Reader { return t.refs }

// Reflogs returns the [reflog.Reader] unwrapped from `t.References()`, if any.
func (t Target) Reflogs() reflog.Reader {
	if t.refs == nil {
		return nil
	}
	rl, _ := reference.UnwrapAs[reflog.Reader](t.refs)
	return rl
}

// Worktree returns the optional [*worktree.Worktree] attached to t.
func (t Target) Worktree() *worktree.Worktree { return t.wt }

// HeadRef returns the effective HEAD reference name of t (`wt.HeadRef()` when
// attached to a worktree, `t`'s configured head reference when non-zero, or `"HEAD"`).
func (t Target) HeadRef() reference.Name {
	return t.headRefName()
}

// Config returns the optional [ConfigReader] attached to t.
func (t Target) Config() ConfigReader { return t.cfg }

// Worktrees returns the configured [WorktreeSource], or a dynamic
// single-worktree [WorktreeSource] derived from `t.Worktree()` when no
// multi-worktree source is configured and `t.Worktree()` is non-nil.
func (t Target) Worktrees() WorktreeSource {
	if hasWorktreeSource(t.worktrees) {
		return t.worktrees
	}
	if t.wt != nil {
		wt := t.wt
		return WorktreeSourceFunc(func(ctx context.Context) ([]WorktreeAttachment, error) {
			att, err := inspectWorktreeAttachment(ctx, wt)
			if err != nil {
				return nil, err
			}
			return []WorktreeAttachment{att}, nil
		})
	}
	return nil
}

func (t Target) effectiveWorktreeAttachments(ctx context.Context) ([]WorktreeAttachment, error) {
	ws := t.Worktrees()
	if hasWorktreeSource(ws) {
		atts, err := ws.WorktreeAttachments(ctx)
		if err != nil {
			return nil, err
		}
		if t.wt != nil {
			wtAtt, wErr := inspectWorktreeAttachment(ctx, t.wt)
			if wErr != nil {
				return nil, wErr
			}
			replaced := false
			for i := range atts {
				if atts[i].WorktreeID == wtAtt.WorktreeID {
					atts[i] = wtAtt
					replaced = true
					break
				}
			}
			if !replaced {
				atts = append(atts, wtAtt)
			}
		}
		return atts, nil
	}
	if t.refs != nil {
		headRef := t.headRefName()
		val, err := t.refs.Lookup(ctx, headRef)
		if err != nil {
			if errors.Is(err, reference.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
		if val.IsSymbolic() {
			return []WorktreeAttachment{{
				HeadRef:          headRef,
				CheckedOutBranch: val.Target(),
			}}, nil
		}
	}
	return nil, nil
}

// Tracking returns the optional [revision.TrackingSource] attached to t.
func (t Target) Tracking() revision.TrackingSource { return t.tracking }

func (t Target) aliasedRefs() reference.Reader {
	return revparse.AliasHead(t.refs, t.headRefName())
}

func (t Target) historySource() revparse.HistorySource {
	return revparse.AliasHeadHistory(revparse.HistoryFromReflogs(t.Reflogs()), t.headRefName())
}

func (t Target) validateRead(op string) error {
	if !t.Valid() {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "target",
			Reason:    "target must hold a valid format and non-nil object and reference readers",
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

func (t Target) requireRefStore(op string) (reference.Store, error) {
	if err := t.validateRead(op); err != nil {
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

func (t Target) requirePersister(op string) (object.Persister, error) {
	if err := t.validateRead(op); err != nil {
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

func (t Target) requireConfigStore(subject string) (ConfigStore, error) {
	if t.cfg == nil {
		return nil, nil
	}
	cs, ok := t.cfg.(ConfigStore)
	if !ok {
		return nil, &object.CapabilityUnavailableError{
			Capability: "refs.ConfigStore",
			Subject:    subject,
		}
	}
	return cs, nil
}

func (t Target) headRefName() reference.Name {
	if !t.headRef.IsZero() {
		return t.headRef
	}
	return reference.MustNewName("HEAD")
}

func validateRefIdentityHooks(op string, resolver merge.IdentityResolver, clk object.Clock) error {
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

func validateRefCommitterInputs(op string, committer *merge.Actor, resolver merge.IdentityResolver, clk object.Clock) error {
	if err := validateRefIdentityHooks(op, resolver, clk); err != nil {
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

func defaultRefRecordedTime(clk object.Clock) object.RecordedTime {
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
	if err := validateRefIdentityHooks(op, resolver, clk); err != nil {
		return object.Identity{}, err
	}
	defWhen := defaultRefRecordedTime(clk)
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
