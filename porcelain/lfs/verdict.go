package lfs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
)

const maxTagPeelDepth = 64

// ResolvablePointerVerdictOptions configures [NewResolvablePointerVerdict]
// using plain scalar fields paired with narrow [lfs.PointerVerdictStore]
// capabilities.
type ResolvablePointerVerdictOptions struct {
	Store lfs.PointerVerdictStore
	Repo  lfs.RepositoryID
	Clock object.Clock
}

// DefaultResolvablePointerVerdictOptions returns zero-valued
// [ResolvablePointerVerdictOptions].
func DefaultResolvablePointerVerdictOptions() ResolvablePointerVerdictOptions {
	return ResolvablePointerVerdictOptions{}
}

// GroupPointerVerdictDetail records host-private diagnostics and acquired
// retention leases per coalesced push group evaluated by
// [ResolvablePointerVerdict].
type GroupPointerVerdictDetail struct {
	GroupIndex  int
	Accepted    bool
	Checked     []lfs.PayloadPair
	Missing     []lfs.PayloadPair
	PrivateErrs []error
	LeaseID     lfs.RetentionLeaseID
}

// ResolvablePointerVerdict implements [transport.PushVerdict] by inspecting
// positive-size LFS pointer blobs in each coalesced push group's exact
// `NewForGroup` object set over the push quarantine composite reader, acquiring
// durable [lfs.RetentionLease] protection under the store's collection lock
// before accepting a group, and retaining lease ownership until the host
// explicitly calls [ResolvablePointerVerdict.ReleaseLeases] after durable
// reference publication or established non-application.
type ResolvablePointerVerdict struct {
	store lfs.PointerVerdictStore
	repo  lfs.RepositoryID
	clock object.Clock

	mu      sync.Mutex
	leases  []lfs.RetentionLeaseID
	details []GroupPointerVerdictDetail
}

var _ transport.PushVerdict = (*ResolvablePointerVerdict)(nil)

// NewResolvablePointerVerdict validates opts and constructs a
// [*ResolvablePointerVerdict].
func NewResolvablePointerVerdict(opts ResolvablePointerVerdictOptions) (*ResolvablePointerVerdict, error) {
	if opts.Store == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "pointer-verdict",
			Option: "Store",
			Reason: "PointerVerdictStore is required",
		}
	}
	if err := lfs.CheckStoreOwner(opts.Store, opts.Repo, "pointer-verdict"); err != nil {
		return nil, err
	}
	return &ResolvablePointerVerdict{
		store: opts.Store,
		repo:  opts.Repo,
		clock: opts.Clock,
	}, nil
}

// Details returns a copy of the per-group evaluation records from the verdict.
func (v *ResolvablePointerVerdict) Details() []GroupPointerVerdictDetail {
	if v == nil {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]GroupPointerVerdictDetail, len(v.details))
	for i, d := range v.details {
		d.Checked = slices.Clone(d.Checked)
		d.Missing = slices.Clone(d.Missing)
		d.PrivateErrs = slices.Clone(d.PrivateErrs)
		out[i] = d
	}
	return out
}

// HeldLeaseIDs returns a copy of the retention lease IDs currently owned by v.
func (v *ResolvablePointerVerdict) HeldLeaseIDs() []lfs.RetentionLeaseID {
	if v == nil {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.leases)
}

// ReleaseLeases withdraws all active retention leases acquired by v. Callers
// must invoke ReleaseLeases only after durable reference publication or
// established non-application—never while a reference update outcome remains
// unknown.
func (v *ResolvablePointerVerdict) ReleaseLeases(ctx context.Context) error {
	if ctx == nil {
		panic("porcelain/lfs: nil context.Context in ResolvablePointerVerdict.ReleaseLeases is misuse")
	}
	if v == nil {
		return nil
	}
	v.mu.Lock()
	ids := v.leases
	v.leases = nil
	v.mu.Unlock()

	var firstErr error
	var remaining []lfs.RetentionLeaseID
	for i, id := range ids {
		if err := v.store.ReleaseRetentionLease(ctx, id); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			remaining = append(remaining, ids[i:]...)
			break
		}
	}
	if len(remaining) > 0 {
		v.mu.Lock()
		v.leases = append(remaining, v.leases...)
		v.mu.Unlock()
	}
	return firstErr
}

func groupPushCommands(cmds []transport.ResolvedPushCommand, g transport.CoalescedCommandGroup) []transport.PushCommand {
	if len(g.MemberIndices) > 0 {
		out := make([]transport.PushCommand, 0, len(g.MemberIndices))
		for _, idx := range g.MemberIndices {
			if idx >= 0 && idx < len(cmds) {
				out = append(out, cmds[idx].Original)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return []transport.PushCommand{{
		Old: g.Old,
		New: g.New,
		Ref: g.ResolvedName,
	}}
}

// EvaluatePush implements [transport.PushVerdict].
func (v *ResolvablePointerVerdict) EvaluatePush(ctx context.Context, req transport.PushVerdictRequest) (transport.PushVerdictResult, error) {
	if ctx == nil {
		panic("porcelain/lfs: nil context.Context in ResolvablePointerVerdict.EvaluatePush is misuse")
	}
	if v == nil || v.store == nil {
		return transport.PushVerdictResult{}, &lfs.InvalidOptionsError{
			Op:     "pointer-verdict",
			Option: "Verdict",
			Reason: "nil ResolvablePointerVerdict",
		}
	}
	if err := lfs.CheckStoreOwner(v.store, v.repo, "pointer-verdict"); err != nil {
		return transport.PushVerdictResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return transport.PushVerdictResult{}, err
	}
	if req.Objects == nil && len(req.Groups) > 0 {
		return transport.PushVerdictResult{}, &lfs.InvalidOptionsError{
			Op:     "pointer-verdict",
			Option: "Objects",
			Reason: "nil PushVerdictRequest.Objects reader",
		}
	}

	now := time.Now().UTC()
	if v.clock != nil {
		now = v.clock.Now().UTC()
	}

	var (
		res           transport.PushVerdictResult
		acquiredNow   []lfs.RetentionLeaseID
		details       []GroupPointerVerdictDetail
		anyGroupFails bool
	)

	cleanupAcquired := func() {
		bg := context.WithoutCancel(ctx)
		for _, lid := range acquiredNow {
			_ = v.store.ReleaseRetentionLease(bg, lid)
		}
	}

	for _, g := range req.Groups {
		if g.Refused || g.New.IsNull() {
			continue
		}
		if err := ctx.Err(); err != nil {
			cleanupAcquired()
			return transport.PushVerdictResult{}, err
		}

		// inspect exact per-group new object set; propagate any walk/cut error
		// directly.
		newIDs, err := req.Sets.NewForGroup(ctx, g.GroupIndex)
		if err != nil {
			cleanupAcquired()
			return transport.PushVerdictResult{}, err
		}

		var needed []lfs.PayloadPair
		var badStorageDomain bool
		seenPairs := make(map[lfs.PayloadPair]struct{})
		for _, id := range newIDs {
			obj, oErr := req.Objects.Object(ctx, id)
			if oErr != nil {
				cleanupAcquired()
				return transport.PushVerdictResult{}, oErr
			}
			if obj.Kind() != object.KindBlob {
				continue
			}
			ptr, isPtr, pErr := lfs.InspectBlobPointer(ctx, obj)
			if pErr != nil {
				cleanupAcquired()
				return transport.PushVerdictResult{}, pErr
			}
			if !isPtr || ptr.IsZeroSize() {
				continue
			}
			pair := ptr.Pair()
			if err := pair.ValidateForStorage("pointer-verdict"); err != nil {
				anyGroupFails = true
				badStorageDomain = true
				res.GroupRejections = append(res.GroupRejections, transport.GroupRejection{
					GroupIndex: g.GroupIndex,
					Reason:     "invalid LFS pointer size",
					Cause: &transport.VerdictRejectedError{
						Scope:    g.ResolvedName.String(),
						Commands: groupPushCommands(req.Commands, g),
						Reason:   "invalid LFS pointer size",
						Cause:    err,
					},
				})
				details = append(details, GroupPointerVerdictDetail{
					GroupIndex:  g.GroupIndex,
					Accepted:    false,
					Checked:     needed,
					PrivateErrs: []error{err},
				})
				break
			}
			if _, dup := seenPairs[pair]; !dup {
				seenPairs[pair] = struct{}{}
				needed = append(needed, pair)
			}
		}
		if badStorageDomain {
			continue
		}

		if len(needed) == 0 {
			details = append(details, GroupPointerVerdictDetail{
				GroupIndex: g.GroupIndex,
				Accepted:   true,
			})
			continue
		}

		// Atomically check availability + presence AND register the retention lease
		// under the store's collection lock!
		var (
			missingPairs []lfs.PayloadPair
			privateErrs  []error
			lease        lfs.RetentionLease
		)
		lockErr := v.store.RunUnderCollectionLock(ctx, func(lctx context.Context) error {
			for _, pair := range needed {
				avail, aErr := v.store.HasAvailability(lctx, v.repo, pair)
				if aErr != nil {
					return aErr
				}
				phys, pErr := v.store.HasPayload(lctx, pair)
				if pErr != nil {
					return pErr
				}
				if !avail {
					missingPairs = append(missingPairs, pair)
					privMsg := "payload unavailable for repository"
					if phys {
						privMsg = "payload exists in shared store without availability for repository"
					}
					privateErrs = append(privateErrs, lfs.NewUnavailableAsMissingError("pointer-verdict", v.repo, pair, "", privMsg))
					continue
				}
				if !phys {
					missingPairs = append(missingPairs, pair)
					privateErrs = append(privateErrs, &lfs.PayloadMissingError{
						Op:   "pointer-verdict",
						Repo: v.repo,
						Pair: pair,
					})
				}
			}
			if len(missingPairs) > 0 {
				return nil
			}
			var acqErr error
			lease, acqErr = v.store.AcquireRetentionLease(lctx, v.repo, needed, now)
			return acqErr
		})
		if lockErr != nil {
			cleanupAcquired()
			return transport.PushVerdictResult{}, lockErr
		}

		if len(missingPairs) > 0 {
			anyGroupFails = true
			// client-visible rejection text is identical whether physically absent or
			// unavailable to v.repo!
			clientReason := fmt.Sprintf("missing LFS objects (%d)", len(missingPairs))
			res.GroupRejections = append(res.GroupRejections, transport.GroupRejection{
				GroupIndex: g.GroupIndex,
				Reason:     clientReason,
				Cause: &transport.VerdictRejectedError{
					Scope:    g.ResolvedName.String(),
					Commands: groupPushCommands(req.Commands, g),
					Reason:   clientReason,
					Cause:    privateErrs[0],
				},
			})
			details = append(details, GroupPointerVerdictDetail{
				GroupIndex:  g.GroupIndex,
				Accepted:    false,
				Checked:     needed,
				Missing:     missingPairs,
				PrivateErrs: privateErrs,
			})
			continue
		}

		acquiredNow = append(acquiredNow, lease.ID)
		details = append(details, GroupPointerVerdictDetail{
			GroupIndex: g.GroupIndex,
			Accepted:   true,
			Checked:    needed,
			LeaseID:    lease.ID,
		})
	}

	// Under atomic push, any group rejection aborts all reference updates, so no
	// group from this evaluation will publish; release newly acquired leases now.
	if req.Atomic && anyGroupFails {
		cleanupAcquired()
		acquiredNow = nil
	}

	v.mu.Lock()
	v.leases = append(v.leases, acquiredNow...)
	v.details = details
	v.mu.Unlock()

	return res, nil
}

// ============================================================================
// Lock Push Verdict
// ============================================================================

// LockPushVerdictOptions configures [NewLockPushVerdict] using plain scalar
// fields paired with a narrow [lfs.LockStore] capability.
type LockPushVerdictOptions struct {
	Locks  lfs.LockStore
	Repo   lfs.RepositoryID
	Pusher lfs.PrincipalID
}

// DefaultLockPushVerdictOptions returns zero-valued [LockPushVerdictOptions].
func DefaultLockPushVerdictOptions() LockPushVerdictOptions {
	return LockPushVerdictOptions{}
}

// LockPushVerdict implements [transport.PushVerdict] by comparing each command
// group's old and new trees against a guarded repository lock snapshot, holding
// the lock-mutation guard until [LockPushVerdict.ReleaseGuard] is called after
// reference updates finish.
type LockPushVerdict struct {
	locks  lfs.LockStore
	repo   lfs.RepositoryID
	pusher lfs.PrincipalID

	mu      sync.Mutex
	release lfs.LockGuardReleaseFunc
}

var _ transport.PushVerdict = (*LockPushVerdict)(nil)

// NewLockPushVerdict validates opts and constructs a [*LockPushVerdict].
func NewLockPushVerdict(opts LockPushVerdictOptions) (*LockPushVerdict, error) {
	if opts.Locks == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lock-verdict",
			Option: "Locks",
			Reason: "LockStore is required",
		}
	}
	if opts.Repo.IsZero() {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lock-verdict",
			Option: "Repo",
			Reason: "repository identity is required",
		}
	}
	if opts.Pusher.IsZero() {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lock-verdict",
			Option: "Pusher",
			Reason: "pusher principal identity is required",
		}
	}
	return &LockPushVerdict{
		locks:  opts.Locks,
		repo:   opts.Repo,
		pusher: opts.Pusher,
	}, nil
}

// ReleaseGuard releases any active lock-snapshot mutation guard acquired during
// [LockPushVerdict.EvaluatePush].
func (v *LockPushVerdict) ReleaseGuard() error {
	if v == nil {
		return nil
	}
	v.mu.Lock()
	rel := v.release
	v.release = nil
	v.mu.Unlock()
	return rel.Release()
}

// EvaluatePush implements [transport.PushVerdict].
func (v *LockPushVerdict) EvaluatePush(ctx context.Context, req transport.PushVerdictRequest) (transport.PushVerdictResult, error) {
	if ctx == nil {
		panic("porcelain/lfs: nil context.Context in LockPushVerdict.EvaluatePush is misuse")
	}
	if v == nil || v.locks == nil {
		return transport.PushVerdictResult{}, &lfs.InvalidOptionsError{
			Op:     "lock-verdict",
			Option: "Verdict",
			Reason: "nil LockPushVerdict",
		}
	}
	if err := ctx.Err(); err != nil {
		return transport.PushVerdictResult{}, err
	}
	if req.Objects == nil && len(req.Groups) > 0 {
		return transport.PushVerdictResult{}, &lfs.InvalidOptionsError{
			Op:     "lock-verdict",
			Option: "Objects",
			Reason: "nil PushVerdictRequest.Objects reader",
		}
	}

	snap, release, err := v.locks.SnapshotLocksGuarded(ctx, v.repo)
	if err != nil {
		return transport.PushVerdictResult{}, err
	}
	v.mu.Lock()
	prevRel := v.release
	v.release = release
	v.mu.Unlock()
	_ = prevRel.Release()

	locksByPath := make(map[string]lfs.Lock, len(snap.Locks))
	for _, lk := range snap.Locks {
		locksByPath[lk.Path] = lk
	}

	var (
		res           transport.PushVerdictResult
		anyAccepted   bool
		anyGroupFails bool
	)

	for _, g := range req.Groups {
		if g.Refused {
			continue
		}
		if err := ctx.Err(); err != nil {
			_ = v.ReleaseGuard()
			return transport.PushVerdictResult{}, err
		}

		oldTree, hasOldErr, oldRejectReason, err := peelTargetToTree(ctx, req.Objects, g.Old)
		if err != nil {
			_ = v.ReleaseGuard()
			return transport.PushVerdictResult{}, err
		}
		if hasOldErr {
			anyGroupFails = true
			res.GroupRejections = append(res.GroupRejections, transport.GroupRejection{
				GroupIndex: g.GroupIndex,
				Reason:     oldRejectReason,
				Cause: &transport.VerdictRejectedError{
					Scope:    g.ResolvedName.String(),
					Commands: groupPushCommands(req.Commands, g),
					Reason:   oldRejectReason,
				},
			})
			continue
		}

		newTree, hasNewErr, newRejectReason, err := peelTargetToTree(ctx, req.Objects, g.New)
		if err != nil {
			_ = v.ReleaseGuard()
			return transport.PushVerdictResult{}, err
		}
		if hasNewErr {
			anyGroupFails = true
			res.GroupRejections = append(res.GroupRejections, transport.GroupRejection{
				GroupIndex: g.GroupIndex,
				Reason:     newRejectReason,
				Cause: &transport.VerdictRejectedError{
					Scope:    g.ResolvedName.String(),
					Commands: groupPushCommands(req.Commands, g),
					Reason:   newRejectReason,
				},
			})
			continue
		}

		if len(locksByPath) == 0 {
			anyAccepted = true
			continue
		}

		var conflict *lfs.Lock
		for diffItem, dErr := range diff.WalkTrees(ctx, oldTree, newTree, diff.DefaultTreeWalkOptions()) {
			if dErr != nil {
				_ = v.ReleaseGuard()
				return transport.PushVerdictResult{}, dErr
			}
			if lk, locked := locksByPath[diffItem.Path]; locked && lk.OwnerID != v.pusher {
				lkCopy := lk
				conflict = &lkCopy
				break
			}
		}
		if conflict != nil {
			anyGroupFails = true
			heldErr := &lfs.LockHeldError{
				Op:          "push-verdict",
				Repo:        v.repo,
				Path:        conflict.Path,
				LockID:      conflict.ID,
				Existing:    *conflict,
				HasExisting: true,
				Reason:      fmt.Sprintf("cannot modify locked file %q", conflict.Path),
			}
			clientReason := fmt.Sprintf("locked file %q", conflict.Path)
			res.GroupRejections = append(res.GroupRejections, transport.GroupRejection{
				GroupIndex: g.GroupIndex,
				Reason:     clientReason,
				Cause: &transport.VerdictRejectedError{
					Scope:    g.ResolvedName.String(),
					Commands: groupPushCommands(req.Commands, g),
					Reason:   clientReason,
					Cause:    heldErr,
				},
			})
			continue
		}
		anyAccepted = true
	}

	if !anyAccepted || (req.Atomic && anyGroupFails) {
		_ = v.ReleaseGuard()
	}
	return res, nil
}

// peelTargetToTree peels annotated tags to their ultimate target and extracts a
// [object.Tree] from a commit or tree target, reporting non-tree targets (such
// as a blob) as a per-command verdict refusal.
func peelTargetToTree(ctx context.Context, objs object.Reader, id object.ID) (tree object.Tree, rejectCmd bool, rejectReason string, err error) {
	if !id.IsSet() || id.IsNull() {
		return nil, false, "", nil
	}
	curID := id
	for depth := 0; depth <= maxTagPeelDepth; depth++ {
		obj, oErr := objs.Object(ctx, curID)
		if oErr != nil {
			if errors.Is(oErr, object.ErrMalformedObject) {
				return nil, true, "target object does not resolve to a tree", nil
			}
			return nil, false, "", oErr
		}
		obj = object.BindReader(obj, objs)
		switch o := obj.(type) {
		case object.Tree:
			return o, false, "", nil
		case object.Commit:
			tr, tErr := o.Tree(ctx)
			if tErr != nil {
				return nil, false, "", tErr
			}
			return object.BindReader(tr, objs).(object.Tree), false, "", nil
		case object.Tag:
			target, tErr := o.Target(ctx)
			if tErr != nil {
				if errors.Is(tErr, object.ErrMalformedObject) {
					return nil, true, "tag target does not resolve to a tree", nil
				}
				return nil, false, "", tErr
			}
			curID = target.ID()
		default:
			return nil, true, fmt.Sprintf("non-tree push target kind %s cannot satisfy lock check", obj.Kind()), nil
		}
	}
	return nil, true, "tag chain exceeds maximum peel depth", nil
}
