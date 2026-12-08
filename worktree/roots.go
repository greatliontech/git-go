package worktree

import (
	"context"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/reference/reflog"
)

// ReachabilityRoots collects all deduplicated, sorted local [object.ID] roots
// protected by w: direct and symbolic targets in w's unfiltered reference view
// (including w.HeadRef, reflog histories, and extra reference roots), stage
// 0..3 index entries and REUC resolution-undo records (excluding 0160000
// gitlinks naming another repository and intent-to-add placeholders), and
// active operation-state roots.
func (w *Worktree) ReachabilityRoots(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.ReachabilityRoots is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ids, err := reflog.CollectViewRoots(ctx, w.format, w.refs, w.headRef)
	if err != nil {
		return nil, err
	}
	appendValid := func(id object.ID) error {
		if !id.IsSet() {
			return nil
		}
		if id.Format() != w.format {
			return &object.FormatMismatchError{
				Expected: w.format,
				Actual:   id.Format(),
				ID:       id,
			}
		}
		if !id.IsNull() {
			ids = append(ids, id)
		}
		return nil
	}

	idx, err := w.Index(ctx)
	if err != nil {
		return nil, err
	}
	for _, id := range idx.RootIDs() {
		if err := appendValid(id); err != nil {
			return nil, err
		}
	}
	for _, rec := range idx.ResolveUndo() {
		for _, st := range rec.Stages {
			if st.Mode == 0 || st.Mode == object.ModeGitlink {
				continue
			}
			if err := appendValid(st.ID); err != nil {
				return nil, err
			}
		}
	}

	opState, err := w.OperationState(ctx)
	if err != nil {
		return nil, err
	}
	for _, id := range opState.ReachabilityRoots {
		if err := appendValid(id); err != nil {
			return nil, err
		}
	}

	return object.NormalizeIDSet(ids), nil
}

// RootSource adapts w into a [gc.RootSource] for object-store garbage
// collection and reachability verification.
func (w *Worktree) RootSource() gc.RootSource {
	if w == nil {
		panic("worktree: nil Worktree in RootSource is misuse")
	}
	return gc.RootSourceFunc(w.ReachabilityRoots)
}
