package repository

import (
	"context"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/reference/reflog"
)

// ReachabilityRoots collects the deduplicated, sorted local [object.ID] root
// set across the repository's unfiltered reference view (including direct and
// peeled targets, resolved symbolic chains, reflog histories, and extra
// recovery roots), all attached main and linked worktrees (`HEAD`, `index`, and
// active operation state), and any configured [Options.ExtraRootSources].
func (r *Repository) ReachabilityRoots(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("repository: nil context.Context in ReachabilityRoots is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ids, err := reflog.CollectViewRoots(ctx, r.format, r.baseRefs, r.implicitHead)
	if err != nil {
		return nil, err
	}
	appendValid := func(id object.ID) error {
		if !id.IsSet() {
			return nil
		}
		if id.Format() != r.format {
			return &object.FormatMismatchError{
				Expected: r.format,
				Actual:   id.Format(),
				ID:       id,
			}
		}
		if !id.IsNull() {
			ids = append(ids, id)
		}
		return nil
	}

	if r.registry != nil {
		mainWT, err := r.registry.MainWorktree(ctx)
		if err != nil {
			return nil, err
		}
		if mainWT != nil {
			if mainWT.Format() != r.format {
				return nil, &object.FormatMismatchError{
					Expected: r.format,
					Actual:   mainWT.Format(),
				}
			}
			wtRoots, wErr := mainWT.ReachabilityRoots(ctx)
			if wErr != nil {
				return nil, wErr
			}
			for _, id := range wtRoots {
				if err := appendValid(id); err != nil {
					return nil, err
				}
			}
		}

		linkedWTs, err := r.registry.LinkedWorktrees(ctx)
		if err != nil {
			return nil, err
		}
		for _, wt := range linkedWTs {
			if wt == nil {
				continue
			}
			if wt.Format() != r.format {
				return nil, &object.FormatMismatchError{
					Expected: r.format,
					Actual:   wt.Format(),
				}
			}
			wtRoots, wErr := wt.ReachabilityRoots(ctx)
			if wErr != nil {
				return nil, wErr
			}
			for _, id := range wtRoots {
				if err := appendValid(id); err != nil {
					return nil, err
				}
			}
		}
	}

	for _, src := range r.extraRoots {
		if src == nil {
			continue
		}
		extra, err := src.Roots(ctx)
		if err != nil {
			return nil, err
		}
		for _, id := range extra {
			if err := appendValid(id); err != nil {
				return nil, err
			}
		}
	}

	return object.NormalizeIDSet(ids), nil
}

// RootSource adapts r into a [gc.RootSource] for object-store reachability
// walks and garbage collection.
func (r *Repository) RootSource() gc.RootSource {
	if r == nil {
		panic("repository: nil Repository in RootSource is misuse")
	}
	return gc.RootSourceFunc(r.ReachabilityRoots)
}
