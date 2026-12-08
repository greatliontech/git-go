package reference

import (
	"context"
	"errors"
	"slices"

	"github.com/greatliontech/git-go/object"
)

// TargetKindRule optionally requires direct updates targeting target to point
// to an object of the returned [object.Kind].
type TargetKindRule func(target Name) (object.Kind, bool)

// CheckedOutWorktree describes one attached worktree's HEAD reference slot and
// read-only reference source for checked-out-branch inspection without
// requiring a full worktree session or mutating reference store.
type CheckedOutWorktree struct {
	ID         string
	Path       string
	HeadRef    Name
	References Source
}

// CheckedOutTarget describes one reference reachable from an attached
// worktree's HEAD symbolic chain.
type CheckedOutTarget struct {
	WorktreeID   string
	WorktreePath string
	Name         Name
	Slot         SlotIdentity
}

// CollectCheckedOutTargets enumerates attached worktrees from src and walks
// each worktree's HEAD symbolic chain (up to 64 hops, stopping on cycles,
// non-symbolic targets, unborn missing targets, or corrupt symbolic links),
// returning every reachable target in enumeration order without duplicating
// cycle entries. Cancellation, deadline, and storage/I/O errors from ctx or
// lookups are propagated directly.
func CollectCheckedOutTargets(ctx context.Context, src CheckedOutWorktreeSource) ([]CheckedOutTarget, error) {
	if ctx == nil {
		panic("reference: nil context.Context in CollectCheckedOutTargets is misuse")
	}
	if src == nil {
		return nil, ctx.Err()
	}
	wts, err := src.CheckedOutWorktrees(ctx)
	if err != nil {
		return nil, err
	}
	var out []CheckedOutTarget
	for _, wt := range wts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if wt.HeadRef.IsZero() || wt.References == nil {
			continue
		}
		rawWT := RawSource(wt.References)
		if rawWT == nil {
			rawWT = wt.References
		}
		record := func(rName Name) {
			out = append(out, CheckedOutTarget{
				WorktreeID:   wt.ID,
				WorktreePath: wt.Path,
				Name:         rName,
				Slot:         ResolveSlotIdentity(wt.References, rName.String()),
			})
		}
		record(wt.HeadRef)
		visited := map[string]bool{wt.HeadRef.String(): true}
		cur := wt.HeadRef
		for range 64 {
			val, lErr := rawWT.Lookup(ctx, cur)
			if lErr != nil {
				if errors.Is(lErr, ErrNotExist) || errors.Is(lErr, ErrCorrupt) {
					break
				}
				return nil, lErr
			}
			if !val.IsSymbolic() {
				break
			}
			nxt := val.Target()
			if visited[nxt.String()] {
				break
			}
			visited[nxt.String()] = true
			record(nxt)
			cur = nxt
		}
	}
	return out, nil
}

// CheckedOutWorktreeSource enumerates attached worktrees for checked-out-branch
// inspection without coupling consumers to concrete worktree or repository
// types.
type CheckedOutWorktreeSource interface {
	CheckedOutWorktrees(ctx context.Context) ([]CheckedOutWorktree, error)
}

// CheckedOutWorktreeSourceFunc adapts an ordinary function to
// [CheckedOutWorktreeSource].
type CheckedOutWorktreeSourceFunc func(ctx context.Context) ([]CheckedOutWorktree, error)

// CheckedOutWorktrees invokes f(ctx), returning (nil, nil) when f is nil.
func (f CheckedOutWorktreeSourceFunc) CheckedOutWorktrees(ctx context.Context) ([]CheckedOutWorktree, error) {
	if ctx == nil {
		panic("reference: nil context.Context in CheckedOutWorktreeSourceFunc.CheckedOutWorktrees is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, nil
	}
	return f(ctx)
}

type (
	allowCheckedOutKey     struct{}
	allowCheckedOutRefsKey struct{}
)

// WithAllowCheckedOut returns a derived context overriding checked-out-branch
// protection for reference batches executed under ctx.
func WithAllowCheckedOut(ctx context.Context) context.Context {
	if ctx == nil {
		panic("reference: nil context.Context in WithAllowCheckedOut is misuse")
	}
	return context.WithValue(ctx, allowCheckedOutKey{}, true)
}

// AllowCheckedOut reports whether ctx carries the global checked-out-branch
// override attached by [WithAllowCheckedOut].
func AllowCheckedOut(ctx context.Context) bool {
	if ctx == nil {
		panic("reference: nil context.Context in AllowCheckedOut is misuse")
	}
	v, _ := ctx.Value(allowCheckedOutKey{}).(bool)
	return v
}

func allowCheckedOutRefsFromContext(ctx context.Context) []Name {
	v, _ := ctx.Value(allowCheckedOutRefsKey{}).([]Name)
	return v
}

// WithAllowCheckedOutRefs returns a derived context overriding checked-out-branch
// protection solely for the named target references while preserving protection
// for all other references.
func WithAllowCheckedOutRefs(ctx context.Context, refs ...Name) context.Context {
	if ctx == nil {
		panic("reference: nil context.Context in WithAllowCheckedOutRefs is misuse")
	}
	if len(refs) == 0 {
		return ctx
	}
	merged := slices.Clone(allowCheckedOutRefsFromContext(ctx))
	for _, ref := range refs {
		if !ref.IsZero() && !slices.Contains(merged, ref) {
			merged = append(merged, ref)
		}
	}
	if len(merged) == 0 {
		return ctx
	}
	return context.WithValue(ctx, allowCheckedOutRefsKey{}, merged)
}

// AllowCheckedOutRef reports whether ctx overrides checked-out-branch
// protection for name (either globally via [WithAllowCheckedOut] or specifically
// via [WithAllowCheckedOutRefs]).
func AllowCheckedOutRef(ctx context.Context, name Name) bool {
	if ctx == nil {
		panic("reference: nil context.Context in AllowCheckedOutRef is misuse")
	}
	if AllowCheckedOut(ctx) {
		return true
	}
	if name.IsZero() {
		return false
	}
	return slices.Contains(allowCheckedOutRefsFromContext(ctx), name)
}
