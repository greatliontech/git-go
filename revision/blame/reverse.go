package blame

import (
	"context"
	"slices"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/revision"
)

type reverseChildGraph struct {
	children     map[object.ID][]object.Commit
	sinceCutSet  map[object.ID]struct{}
	shallow      bool
	promisedCuts []revision.PromisedCut
}

// buildReverseChildGraph computes the forward child adjacency map over
// Start..ReverseEnd.
//
// When firstParent is true, ReverseEnd must be distinct from Start and is
// walked backward strictly along first parents until Start is reached, failing
// with [*InvalidOptionsError] if Start does not lie on ReverseEnd's
// first-parent chain. When hasSince is true on that first-parent chain, any
// commit in (Start, ReverseEnd] whose committer time is below since and all of
// its remaining first-parent ancestors above Start are recorded in sinceCutSet.
//
// When firstParent is false, commits in Start..ReverseEnd are collected in
// default walk order (pruning commits below since and their ancestry when
// hasSince is true) and inverted so each parent's children preserve native
// reverse child precedence.
func buildReverseChildGraph(
	ctx context.Context,
	start object.Commit,
	reverseEnd object.Commit,
	firstParent bool,
	hasSince bool,
	since int64,
	gt *revision.GraphTracker,
) (reverseChildGraph, error) {
	children := make(map[object.ID][]object.Commit)

	if firstParent {
		if start.ID() == reverseEnd.ID() {
			return reverseChildGraph{}, &InvalidOptionsError{
				Option: "ReverseEnd",
				Value:  reverseEnd.ID().String(),
				Reason: "reverse first-parent blame requires ReverseEnd distinct from Start",
			}
		}

		var chain []object.Commit
		cur := reverseEnd
		for cur.ID() != start.ID() {
			if err := ctx.Err(); err != nil {
				return reverseChildGraph{}, err
			}
			parents, present, err := gt.ExpandParents(ctx, cur, revision.ExpandParentsOptions{
				Started:         true,
				FirstParentOnly: true,
				CheckCycles:     true,
			})
			if err != nil {
				return reverseChildGraph{}, err
			}
			if !present || len(parents) == 0 {
				break
			}
			first := parents[0]
			firstPresent, err := gt.ProbePresent(ctx, first, true, false)
			if err != nil {
				return reverseChildGraph{}, err
			}
			if !firstPresent {
				break
			}
			chain = append(chain, cur)
			children[first.ID()] = []object.Commit{cur}
			cur = first
		}
		if cur.ID() != start.ID() {
			return reverseChildGraph{}, &InvalidOptionsError{
				Option: "ReverseEnd",
				Value:  reverseEnd.ID().String(),
				Reason: "reverse first-parent blame requires Start on ReverseEnd's first-parent chain",
			}
		}

		var sinceCutSet map[object.ID]struct{}
		if hasSince {
			cut := false
			for _, c := range chain {
				if !cut {
					ts, present, err := gt.CommitterTime(ctx, c, true, false)
					if err != nil {
						return reverseChildGraph{}, err
					}
					if !present {
						return reverseChildGraph{}, &promisor.PromisedError{ID: c.ID()}
					}
					if ts < since {
						cut = true
					}
				}
				if cut {
					if sinceCutSet == nil {
						sinceCutSet = make(map[object.ID]struct{})
					}
					sinceCutSet[c.ID()] = struct{}{}
				}
			}
		}

		return reverseChildGraph{
			children:     children,
			sinceCutSet:  sinceCutSet,
			shallow:      gt.Shallow(),
			promisedCuts: gt.PromisedCuts(),
		}, nil
	}

	if start.ID() == reverseEnd.ID() {
		return reverseChildGraph{
			children:     children,
			shallow:      gt.Shallow(),
			promisedCuts: gt.PromisedCuts(),
		}, nil
	}

	walkOpts := revision.WalkOptions{
		Order: revision.OrderDefault,
	}
	if hasSince {
		walkOpts.MinTime = opt.Of(since)
		walkOpts.PruneMinTime = true
	}

	var entries []revision.WalkEntry
	report, err := revision.Walk(ctx, revision.WalkDefinition{
		Starts:   []object.Commit{reverseEnd},
		Excludes: []object.Commit{start},
		Options:  walkOpts,
	}, func(entry revision.WalkEntry) error {
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		return reverseChildGraph{}, err
	}

	// Iterating backward from oldest to newest appends each child in the exact
	// order produced by prepending while scanning newest to oldest.
	for i := len(entries) - 1; i >= 0; i-- {
		child := entries[i].Commit
		childID := child.ID()
		for _, parent := range entries[i].Parents {
			pid := parent.ID()
			existing := children[pid]
			if !slices.ContainsFunc(existing, func(c object.Commit) bool { return c.ID() == childID }) {
				children[pid] = append(existing, child)
			}
		}
	}

	return reverseChildGraph{
		children:     children,
		shallow:      report.Shallow,
		promisedCuts: report.PromisedCuts,
	}, nil
}
