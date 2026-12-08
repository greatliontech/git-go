package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
)

const defaultMaxSymrefDepth = 64

// WorktreeRegistry enumerates the main and linked worktree sessions attached to
// a [Repository].
type WorktreeRegistry interface {
	MainWorktree(ctx context.Context) (*worktree.Worktree, error)
	LinkedWorktrees(ctx context.Context) ([]*worktree.Worktree, error)
}

var _ reference.CheckedOutWorktreeSource = (*Repository)(nil)

func collectCheckedOutFromRegistry(ctx context.Context, reg WorktreeRegistry) ([]reference.CheckedOutWorktree, error) {
	if reg == nil {
		return nil, nil
	}
	mainWT, err := reg.MainWorktree(ctx)
	if err != nil {
		return nil, err
	}
	linked, err := reg.LinkedWorktrees(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]reference.CheckedOutWorktree, 0, 1+len(linked))
	if mainWT != nil {
		out = append(out, reference.CheckedOutWorktree{
			ID:         mainWT.ID(),
			Path:       mainWT.Path(),
			HeadRef:    mainWT.HeadRef(),
			References: mainWT.References(),
		})
	}
	for _, wt := range linked {
		if wt != nil {
			out = append(out, reference.CheckedOutWorktree{
				ID:         wt.ID(),
				Path:       wt.Path(),
				HeadRef:    wt.HeadRef(),
				References: wt.References(),
			})
		}
	}
	return out, nil
}

// CheckedOutSource adapts reg into a [reference.CheckedOutWorktreeSource]
// usable by transport and fast-import packages without importing package repository.
func CheckedOutSource(reg WorktreeRegistry) reference.CheckedOutWorktreeSource {
	if reg == nil {
		return nil
	}
	if src, ok := reg.(reference.CheckedOutWorktreeSource); ok {
		return src
	}
	return reference.CheckedOutWorktreeSourceFunc(func(ctx context.Context) ([]reference.CheckedOutWorktree, error) {
		return collectCheckedOutFromRegistry(ctx, reg)
	})
}

// CheckedOutWorktrees implements [reference.CheckedOutWorktreeSource] over r's
// attached [WorktreeRegistry], returning `(nil, nil)` when bare or registryless.
func (r *Repository) CheckedOutWorktrees(ctx context.Context) ([]reference.CheckedOutWorktree, error) {
	if ctx == nil {
		panic("repository: nil context.Context in Repository.CheckedOutWorktrees is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.registry == nil {
		return nil, nil
	}
	return collectCheckedOutFromRegistry(ctx, r.registry)
}

// WorktreeManager is an optional capability interface implemented by mutable
// [WorktreeRegistry] providers (such as `.git/worktrees` directory registries
// and non-directory [ProviderRegistry] instances) to manage registered linked
// worktrees.
type WorktreeManager interface {
	WorktreeRegistry
	ListWorktreeRegistrations(ctx context.Context) ([]worktree.RegistrationInfo, error)
	AddWorktree(ctx context.Context, opts worktree.AddWorktreeOptions) (*worktree.Worktree, worktree.RegistrationInfo, error)
	LockWorktree(ctx context.Context, target worktree.Target, reason string) error
	UnlockWorktree(ctx context.Context, target worktree.Target) error
	MoveWorktree(ctx context.Context, target worktree.Target, newPath string) (worktree.RegistrationInfo, error)
	RemoveWorktree(ctx context.Context, target worktree.Target, opts worktree.RemoveWorktreeOptions) error
	PruneWorktrees(ctx context.Context, cutoff time.Time) (worktree.PruneResult, error)
}

// WorktreeStorageReporter is optionally implemented by storage-backed
// [reference.Store] implementations (discovered via [reference.UnwrapAs]) to
// report whether underlying storage declares associated worktrees.
type WorktreeStorageReporter interface {
	HasDeclaredWorktrees() (bool, error)
}

// Binder is optionally implemented by a [WorktreeRegistry] (such as
// [ProviderRegistry] or a directory-backed registry) so [New] and [NewContext]
// automatically bind the constructed [*Repository] onto the registry.
type Binder interface {
	BindRepository(repo *Repository) error
}

type worktreeProtection struct {
	wt               *worktree.Worktree
	wtRefs           reference.Store
	rawRefs          reference.Store
	fallbackID       reference.StoreID
	hasHeadRef       bool
	headRefKey       reference.SlotIdentity
	hasHeadLeaf      bool
	headLeafKey      reference.SlotIdentity
	headLeafPredKey  reference.SlotIdentity
	headChainKeys    map[reference.SlotIdentity]struct{}
	protectedKeys    map[reference.SlotIdentity]string
	checkedOutLeaves map[reference.SlotIdentity]struct{}
}

type checkedOutSnapshot struct {
	worktrees []worktreeProtection
}

func resolveStoreSlot(view reference.Store, fallbackID reference.StoreID, rawName string) reference.SlotIdentity {
	if view == nil {
		return reference.SlotIdentity{FullName: rawName}
	}
	slot := reference.ResolveSlotIdentity(view, rawName)
	if !slot.Store.IsSet() {
		if raw := reference.RawView(view); raw != nil {
			if rawSlot := reference.ResolveSlotIdentity(raw, rawName); rawSlot.Store.IsSet() {
				return rawSlot
			}
		}
		slot.Store = fallbackID
	}
	return slot
}

func viewFallbackIDForSnapshot(ctx context.Context, view reference.Store, snap checkedOutSnapshot) reference.StoreID {
	if view == nil || resolveStoreSlot(view, reference.StoreID{}, "").Store.IsSet() {
		return reference.StoreID{}
	}
	if ownWT := worktree.OwnUpdateWorktree(ctx); ownWT != nil {
		for _, wp := range snap.worktrees {
			if worktree.IsOwnUpdate(ctx, wp.wt) && wp.fallbackID.IsSet() {
				return wp.fallbackID
			}
		}
	}
	return reference.NewStoreID()
}

func isOwnUpdateForProtection(ctx context.Context, wp worktreeProtection) bool {
	if worktree.IsOwnUpdate(ctx, wp.wt) {
		return true
	}
	ownWT := worktree.OwnUpdateWorktree(ctx)
	if ownWT == nil || wp.wt == nil {
		return false
	}
	if ownWT.Format() != wp.wt.Format() || ownWT.ID() != wp.wt.ID() || ownWT.HeadRef() != wp.wt.HeadRef() {
		return false
	}
	ownRefs := ownWT.References()
	if wp.hasHeadRef {
		if ownRefs == nil || !wp.headRefKey.Store.IsSet() {
			return false
		}
		ownKey := resolveStoreSlot(ownRefs, reference.StoreID{}, ownWT.HeadRef().String())
		return ownKey.Store.IsSet() && ownKey == wp.headRefKey
	}
	return ownRefs != nil && wp.wtRefs != nil && reference.SameUnderlyingStore(ownRefs, wp.wtRefs)
}

func (r *Repository) snapshotCheckedOut(ctx context.Context) (checkedOutSnapshot, error) {
	if r.registry == nil {
		return checkedOutSnapshot{}, nil
	}
	var wts []*worktree.Worktree
	seenWT := make(map[*worktree.Worktree]struct{})
	addWT := func(wt *worktree.Worktree) error {
		if wt == nil {
			return nil
		}
		if wt.Format() != r.format {
			return &InconsistentPartsError{
				Part:           "worktree",
				ExpectedFormat: r.format,
				ActualFormat:   wt.Format(),
				Reason:         fmt.Sprintf("worktree %q hash format %q disagrees with repository format %q", wt.ID(), wt.Format(), r.format),
			}
		}
		if _, dup := seenWT[wt]; !dup {
			seenWT[wt] = struct{}{}
			wts = append(wts, wt)
		}
		return nil
	}

	mainWT, err := r.registry.MainWorktree(ctx)
	if err != nil {
		return checkedOutSnapshot{}, err
	}
	if err := addWT(mainWT); err != nil {
		return checkedOutSnapshot{}, err
	}
	linkedWTs, err := r.registry.LinkedWorktrees(ctx)
	if err != nil {
		return checkedOutSnapshot{}, err
	}
	for _, wt := range linkedWTs {
		if err := addWT(wt); err != nil {
			return checkedOutSnapshot{}, err
		}
	}
	if len(wts) == 0 {
		return checkedOutSnapshot{}, nil
	}

	out := make([]worktreeProtection, 0, len(wts))
	for _, wt := range wts {
		wp, err := inspectWorktreeProtection(ctx, wt)
		if err != nil {
			return checkedOutSnapshot{}, err
		}
		out = append(out, wp)
	}
	return checkedOutSnapshot{worktrees: out}, nil
}

func inspectWorktreeProtection(ctx context.Context, wt *worktree.Worktree) (worktreeProtection, error) {
	wtRefs := wt.References()
	rawWT := reference.RawView(wtRefs)
	var fbID reference.StoreID
	if wtRefs != nil && !resolveStoreSlot(wtRefs, reference.StoreID{}, "").Store.IsSet() {
		fbID = reference.NewStoreID()
	}
	wp := worktreeProtection{
		wt:               wt,
		wtRefs:           wtRefs,
		rawRefs:          rawWT,
		fallbackID:       fbID,
		headChainKeys:    make(map[reference.SlotIdentity]struct{}),
		protectedKeys:    make(map[reference.SlotIdentity]string),
		checkedOutLeaves: make(map[reference.SlotIdentity]struct{}),
	}

	headRef := wt.HeadRef()
	if !headRef.IsZero() && rawWT != nil {
		headKey := resolveStoreSlot(wtRefs, fbID, headRef.String())
		wp.hasHeadRef = true
		wp.headRefKey = headKey
		wp.protectedKeys[headKey] = fmt.Sprintf("%q is the worktree's active HEAD reference", headRef)
		wp.headChainKeys[headKey] = struct{}{}

		val, err := rawWT.Lookup(ctx, headRef)
		if err != nil && !errors.Is(err, reference.ErrNotExist) && !errors.Is(err, reference.ErrCorrupt) {
			return worktreeProtection{}, err
		}
		if err == nil && val.IsSymbolic() {
			visited := map[reference.SlotIdentity]struct{}{headKey: {}}
			predKey := headKey
			cur := val.Target()
			for hops := 1; ; hops++ {
				curKey := resolveStoreSlot(wtRefs, fbID, cur.String())
				wp.headChainKeys[curKey] = struct{}{}
				if _, cycle := visited[curKey]; cycle || hops > defaultMaxSymrefDepth {
					wp.protectedKeys[curKey] = fmt.Sprintf("%q is checked out via symbolic reference chain from %q", cur, headRef)
					wp.checkedOutLeaves[curKey] = struct{}{}
					wp.hasHeadLeaf = true
					wp.headLeafKey = curKey
					wp.headLeafPredKey = predKey
					break
				}
				visited[curKey] = struct{}{}
				nextVal, lErr := rawWT.Lookup(ctx, cur)
				if lErr != nil {
					if errors.Is(lErr, reference.ErrNotExist) || errors.Is(lErr, reference.ErrCorrupt) {
						reason := fmt.Sprintf("unborn branch %q is checked out in worktree", cur)
						if errors.Is(lErr, reference.ErrCorrupt) {
							reason = fmt.Sprintf("broken reference %q is checked out in worktree", cur)
						}
						wp.protectedKeys[curKey] = reason
						wp.checkedOutLeaves[curKey] = struct{}{}
						wp.hasHeadLeaf = true
						wp.headLeafKey = curKey
						wp.headLeafPredKey = predKey
						break
					}
					return worktreeProtection{}, lErr
				}
				if nextVal.IsDirect() {
					wp.protectedKeys[curKey] = fmt.Sprintf("reference %q is checked out in worktree", cur)
					wp.checkedOutLeaves[curKey] = struct{}{}
					wp.hasHeadLeaf = true
					wp.headLeafKey = curKey
					wp.headLeafPredKey = predKey
					break
				}
				wp.protectedKeys[curKey] = fmt.Sprintf("symbolic reference %q lies on the active HEAD chain", cur)
				predKey = curKey
				cur = nextVal.Target()
			}
		}
	}

	opSum, err := wt.OperationState(ctx)
	if err != nil {
		return worktreeProtection{}, err
	}
	for _, pRef := range opSum.ProtectedRefs {
		if pRef.IsZero() || rawWT == nil {
			continue
		}
		k := resolveStoreSlot(wtRefs, fbID, pRef.String())
		if _, exists := wp.protectedKeys[k]; !exists {
			wp.protectedKeys[k] = fmt.Sprintf("reference %q is protected by an active worktree operation", pRef)
		}
		wp.checkedOutLeaves[k] = struct{}{}
	}
	return wp, nil
}

type overlayEntry struct {
	deleted bool
	val     reference.Value
}

func resolveHeadLeafWithOverlay(
	ctx context.Context,
	wtRefs reference.Store,
	rawWT reference.Store,
	fallbackID reference.StoreID,
	headRef reference.Name,
	overlay map[reference.SlotIdentity]overlayEntry,
) (reference.SlotIdentity, reference.Name, bool, error) {
	if headRef.IsZero() || rawWT == nil {
		return reference.SlotIdentity{}, reference.Name{}, false, nil
	}
	lookup := func(n reference.Name) (reference.Value, bool, error) {
		k := resolveStoreSlot(wtRefs, fallbackID, n.String())
		if ov, ok := overlay[k]; ok {
			if ov.deleted {
				return reference.Value{}, false, nil
			}
			return ov.val, true, nil
		}
		v, err := rawWT.Lookup(ctx, n)
		if err != nil {
			if errors.Is(err, reference.ErrNotExist) || errors.Is(err, reference.ErrCorrupt) {
				return reference.Value{}, false, nil
			}
			return reference.Value{}, false, err
		}
		return v, true, nil
	}

	headVal, ok, err := lookup(headRef)
	if err != nil || !ok || !headVal.IsSymbolic() {
		return reference.SlotIdentity{}, reference.Name{}, false, err
	}
	visited := map[reference.SlotIdentity]struct{}{resolveStoreSlot(wtRefs, fallbackID, headRef.String()): {}}
	cur := headVal.Target()
	for hops := 1; ; hops++ {
		curKey := resolveStoreSlot(wtRefs, fallbackID, cur.String())
		if _, cycle := visited[curKey]; cycle || hops > defaultMaxSymrefDepth {
			return curKey, cur, true, nil
		}
		visited[curKey] = struct{}{}
		v, exists, err := lookup(cur)
		if err != nil {
			return reference.SlotIdentity{}, reference.Name{}, false, err
		}
		if !exists || v.IsDirect() {
			return curKey, cur, true, nil
		}
		cur = v.Target()
	}
}

func (r *Repository) checkBatchCheckedOut(
	ctx context.Context,
	view reference.Store,
	updates []reference.Update,
	resolvedTargets []reference.Name,
	curEntries []refCurrentState,
	rejected []bool,
) error {
	if reference.AllowCheckedOut(ctx) || r.registry == nil || len(updates) == 0 {
		return nil
	}
	snap, err := r.snapshotCheckedOut(ctx)
	if err != nil || len(snap.worktrees) == 0 {
		return err
	}

	viewFB := viewFallbackIDForSnapshot(ctx, view, snap)
	overlay := make(map[reference.SlotIdentity]overlayEntry, len(updates))
	for i, u := range updates {
		if i < len(rejected) && rejected[i] {
			continue
		}
		tName := resolvedTargets[i]
		if tName.IsZero() {
			tName = u.Name
		}
		tKey := resolveStoreSlot(view, viewFB, tName.String())
		switch u.New.Kind() {
		case reference.UpdateSet:
			overlay[tKey] = overlayEntry{val: u.New.Value()}
		case reference.UpdateDelete:
			overlay[tKey] = overlayEntry{deleted: true}
		}
	}

	for i, u := range updates {
		if i < len(rejected) && rejected[i] {
			continue
		}
		cur := curEntries[i]
		if !stateChanges(cur.exists, cur.val, cur.broken, u.New) {
			continue
		}
		tName := resolvedTargets[i]
		if tName.IsZero() {
			tName = u.Name
		}
		opKey := resolveStoreSlot(view, viewFB, u.Name.String())
		tKey := resolveStoreSlot(view, viewFB, tName.String())

		// 1. Direct or dereferenced mutation of a protected reference or chain member.
		allowTarget := reference.AllowCheckedOutRef(ctx, tName) || (tKey.FullName != "" && reference.AllowCheckedOutRef(ctx, reference.RawName(tKey.FullName)))
		allowOperand := reference.AllowCheckedOutRef(ctx, u.Name) || (opKey.FullName != "" && reference.AllowCheckedOutRef(ctx, reference.RawName(opKey.FullName)))
		for _, wp := range snap.worktrees {
			if isOwnUpdateForProtection(ctx, wp) {
				continue
			}
			if !allowTarget {
				if reason, ok := wp.protectedKeys[tKey]; ok {
					return &CheckedOutBranchError{
						Update:       reference.CloneUpdate(u),
						WorktreeID:   wp.wt.ID(),
						WorktreePath: wp.wt.Path(),
						Reason:       reason,
					}
				}
			}
			if opKey != tKey && !allowOperand {
				if reason, ok := wp.protectedKeys[opKey]; ok {
					return &CheckedOutBranchError{
						Update:       reference.CloneUpdate(u),
						WorktreeID:   wp.wt.ID(),
						WorktreePath: wp.wt.Path(),
						Reason:       reason,
					}
				}
			}
		}

		// 2. Cross-worktree symbolic collision: if this update sets a symbolic value on
		// a worktree's HeadRef or any chain member (including converting its
		// checked-out leaf into a symbolic reference), ensure the resulting leaf branch
		// is not checked out in another worktree.
		if u.New.Kind() == reference.UpdateSet && u.New.Value().IsSymbolic() {
			for wpIdx, wp := range snap.worktrees {
				if !wp.hasHeadRef {
					continue
				}
				_, inChain := wp.headChainKeys[tKey]
				if tKey != wp.headRefKey && !inChain {
					continue
				}
				leafKey, leafName, hasLeaf, err := resolveHeadLeafWithOverlay(ctx, wp.wtRefs, wp.rawRefs, wp.fallbackID, wp.wt.HeadRef(), overlay)
				if err != nil {
					return err
				}
				if !hasLeaf {
					continue
				}
				if reference.AllowCheckedOutRef(ctx, leafName) ||
					(leafKey.FullName != "" && reference.AllowCheckedOutRef(ctx, reference.RawName(leafKey.FullName))) {
					continue
				}
				for otherIdx, otherWP := range snap.worktrees {
					if otherIdx == wpIdx {
						continue
					}
					if _, taken := otherWP.checkedOutLeaves[leafKey]; taken {
						return &CheckedOutBranchError{
							Update:       reference.CloneUpdate(u),
							WorktreeID:   otherWP.wt.ID(),
							WorktreePath: otherWP.wt.Path(),
							Reason:       fmt.Sprintf("branch %q is already checked out in another worktree", leafKey.FullName),
						}
					}
				}
			}
		}
	}
	return nil
}

// CheckBranchNotCheckedOut verifies that branch (and any symbolic reference
// leaf it resolves to) is not already checked out or operation-protected in any
// attached worktree unless allowOverride or context checked-out overrides
// authorize it.
func (r *Repository) CheckBranchNotCheckedOut(ctx context.Context, branch reference.Name, allowOverride bool) error {
	if ctx == nil {
		panic("repository: nil context.Context in CheckBranchNotCheckedOut is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil || branch.IsZero() || allowOverride || reference.AllowCheckedOut(ctx) || r.registry == nil {
		return nil
	}
	snap, err := r.snapshotCheckedOut(ctx)
	if err != nil || len(snap.worktrees) == 0 {
		return err
	}

	rawBase := reference.RawView(r.baseRefs)
	if rawBase == nil {
		rawBase = r.baseRefs
	}
	visited := map[reference.SlotIdentity]struct{}{}
	cur := branch
	var leafKey reference.SlotIdentity
	for hops := 0; ; hops++ {
		curKey := resolveStoreSlot(r.baseRefs, r.baseRefFallbackID, cur.String())
		if _, cycle := visited[curKey]; cycle || hops >= defaultMaxSymrefDepth {
			leafKey = curKey
			break
		}
		visited[curKey] = struct{}{}
		val, lErr := rawBase.Lookup(ctx, cur)
		if lErr != nil {
			if errors.Is(lErr, reference.ErrNotExist) || errors.Is(lErr, reference.ErrCorrupt) {
				leafKey = curKey
				break
			}
			return lErr
		}
		if val.IsDirect() {
			leafKey = curKey
			break
		}
		cur = val.Target()
	}
	if reference.AllowCheckedOutRef(ctx, cur) ||
		(leafKey.FullName != "" && reference.AllowCheckedOutRef(ctx, reference.RawName(leafKey.FullName))) {
		return nil
	}

	headUpdate := reference.Update{
		Name: reference.MustNewName("HEAD"),
		New:  reference.SetSymbolic(branch),
	}
	for _, wp := range snap.worktrees {
		if _, taken := wp.checkedOutLeaves[leafKey]; taken {
			return &CheckedOutBranchError{
				Update:       headUpdate,
				WorktreeID:   wp.wt.ID(),
				WorktreePath: wp.wt.Path(),
				Reason:       fmt.Sprintf("branch %q is already checked out in worktree", leafKey.FullName),
			}
		}
	}
	return nil
}

// RequireWorktreeManager returns the repository's [WorktreeManager] capability,
// failing before any change with [*object.CapabilityUnavailableError] when no
// registry is attached or the attached registry is read-only.
func (r *Repository) RequireWorktreeManager(op string) (WorktreeManager, error) {
	reg, err := r.RequireRegistry(op)
	if err != nil {
		return nil, err
	}
	mgr, ok := reg.(WorktreeManager)
	if !ok || mgr == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "worktree-manager",
			Subject:    op,
		}
	}
	return mgr, nil
}

// ListWorktrees lists all main and linked worktree registrations with their
// path, HEAD, lock state, initializing/removing markers, and storage
// reachability.
func (r *Repository) ListWorktrees(ctx context.Context) ([]worktree.RegistrationInfo, error) {
	if ctx == nil {
		panic("repository: nil context.Context in ListWorktrees is misuse")
	}
	mgr, err := r.RequireWorktreeManager("list-worktrees")
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return mgr.ListWorktreeRegistrations(ctx)
}

// AddWorktree registers and returns a new linked [*worktree.Worktree] session
// with an empty index, no operation in progress, and zero working files
// written.
func (r *Repository) AddWorktree(ctx context.Context, opts worktree.AddWorktreeOptions) (*worktree.Worktree, worktree.RegistrationInfo, error) {
	if ctx == nil {
		panic("repository: nil context.Context in AddWorktree is misuse")
	}
	mgr, err := r.RequireWorktreeManager("add-worktree")
	if err != nil {
		return nil, worktree.RegistrationInfo{}, err
	}
	if err := ctx.Err(); err != nil {
		return nil, worktree.RegistrationInfo{}, err
	}
	if _, isBinder := mgr.(Binder); !isBinder {
		hasBranch := !opts.Branch.IsZero()
		hasCommit := opts.Commit.IsSet()
		refVal := reference.ValidatorOf(r.References())
		if hasBranch && !hasCommit && opts.Path != "" && (opts.Lock || opts.LockReason == "") && strings.HasPrefix(opts.Branch.String(), "refs/heads/") {
			if err := validateWorktreeAddHeadRef(ctx, refVal, opts.Branch, object.ID{}, true); err != nil {
				return nil, worktree.RegistrationInfo{}, err
			}
			if cErr := r.CheckBranchNotCheckedOut(ctx, opts.Branch, opts.AllowCheckedOut); cErr != nil {
				return nil, worktree.RegistrationInfo{}, cErr
			}
		} else if hasCommit && !hasBranch && opts.Path != "" && (opts.Lock || opts.LockReason == "") && opts.Commit.Format() == r.format && !opts.Commit.IsNull() {
			if err := validateWorktreeAddHeadRef(ctx, refVal, reference.Name{}, opts.Commit, false); err != nil {
				return nil, worktree.RegistrationInfo{}, err
			}
		}
	}
	wt, info, err := mgr.AddWorktree(ctx, opts)
	if err != nil {
		return nil, worktree.RegistrationInfo{}, err
	}
	if wt != nil && wt.Format() != r.format {
		return nil, worktree.RegistrationInfo{}, &InconsistentPartsError{
			Part:           "worktree",
			ExpectedFormat: r.format,
			ActualFormat:   wt.Format(),
			Reason:         fmt.Sprintf("added worktree format %q disagrees with repository format %q", wt.Format(), r.format),
		}
	}
	return wt, info, nil
}

// LockWorktree records a persistent lock and reason on target.
func (r *Repository) LockWorktree(ctx context.Context, target worktree.Target, reason string) error {
	if ctx == nil {
		panic("repository: nil context.Context in LockWorktree is misuse")
	}
	mgr, err := r.RequireWorktreeManager("lock-worktree")
	if err != nil {
		return err
	}
	return mgr.LockWorktree(ctx, target, reason)
}

// UnlockWorktree removes any persistent lock on target.
func (r *Repository) UnlockWorktree(ctx context.Context, target worktree.Target) error {
	if ctx == nil {
		panic("repository: nil context.Context in UnlockWorktree is misuse")
	}
	mgr, err := r.RequireWorktreeManager("unlock-worktree")
	if err != nil {
		return err
	}
	return mgr.UnlockWorktree(ctx, target)
}

// MoveWorktree relocates target's worktree storage and updates its registered
// path.
func (r *Repository) MoveWorktree(ctx context.Context, target worktree.Target, newPath string) (worktree.RegistrationInfo, error) {
	if ctx == nil {
		panic("repository: nil context.Context in MoveWorktree is misuse")
	}
	mgr, err := r.RequireWorktreeManager("move-worktree")
	if err != nil {
		return worktree.RegistrationInfo{}, err
	}
	return mgr.MoveWorktree(ctx, target, newPath)
}

// RemoveWorktree unregisters target and deletes its workspace, index, and
// operation state after checking refusal preconditions.
func (r *Repository) RemoveWorktree(ctx context.Context, target worktree.Target, opts worktree.RemoveWorktreeOptions) error {
	if ctx == nil {
		panic("repository: nil context.Context in RemoveWorktree is misuse")
	}
	mgr, err := r.RequireWorktreeManager("remove-worktree")
	if err != nil {
		return err
	}
	return mgr.RemoveWorktree(ctx, target, opts)
}

// PruneWorktrees unregisters unlocked unreachable linked worktrees older than
// cutoff.
func (r *Repository) PruneWorktrees(ctx context.Context, cutoff time.Time) (worktree.PruneResult, error) {
	if ctx == nil {
		panic("repository: nil context.Context in PruneWorktrees is misuse")
	}
	mgr, err := r.RequireWorktreeManager("prune-worktrees")
	if err != nil {
		return worktree.PruneResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return worktree.PruneResult{}, err
	}
	return mgr.PruneWorktrees(ctx, cutoff)
}
