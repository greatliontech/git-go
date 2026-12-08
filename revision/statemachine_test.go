package revision_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRandomDAGDifferentialInvariantsRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-ancestry-bases",
		"REQ-ancestry-unordered",
		"REQ-ancestry-is-ancestor",
		"REQ-ancestry-counts",
		"REQ-ancestry-counts-exact",
		"REQ-revision-walk-reach",
		"REQ-revision-walk-exact",
		"REQ-revision-walk-topology-order",
		"REQ-revision-walk-date-order",
		"REQ-revision-walk-author-order",
		"REQ-revision-walk-topological-sequence",
	)
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(2, 16).Draw(rt, "numCommits")
		store := newMemObjectStore(object.SHA1)
		commits := make([]object.Commit, n)
		adj := make([][]int, n)

		for i := range n {
			var parents []object.Commit
			if i > 0 {
				maxP := min(i, 3)
				pCount := rapid.IntRange(0, maxP).Draw(rt, "pCount")
				chosen := make(map[int]bool)
				for range pCount {
					pIdx := rapid.IntRange(0, i-1).Draw(rt, "pIdx")
					if chosen[pIdx] {
						continue
					}
					chosen[pIdx] = true
					adj[i] = append(adj[i], pIdx)
					parents = append(parents, commits[pIdx])
				}
			}
			// Deliberately draw arbitrary skewed/equal timestamps!
			cSec := rapid.Int64Range(10, 50).Draw(rt, "committerSec")
			aSec := rapid.Int64Range(10, 50).Draw(rt, "authorSec")
			fVal := rapid.StringMatching(`[a-c]`).Draw(rt, "fVal")
			commits[i] = makeCommit(t, store, cSec, parents, commitOpts{
				hasAuthorSec: true,
				authorSec:    aSec,
				message:      fmt.Sprintf("node %d at %d\n", i, cSec),
				files:        map[string]string{"f.txt": fVal},
			})
		}

		// Reference exact ancestor sets in the generated DAG.
		ancOf := func(idx int) map[int]bool {
			vis := map[int]bool{idx: true}
			q := []int{idx}
			for len(q) > 0 {
				cur := q[0]
				q = q[1:]
				for _, p := range adj[cur] {
					if !vis[p] {
						vis[p] = true
						q = append(q, p)
					}
				}
			}
			return vis
		}

		iA := rapid.IntRange(0, n-1).Draw(rt, "iA")
		iB := rapid.IntRange(0, n-1).Draw(rt, "iB")
		cA, cB := commits[iA], commits[iB]
		ancA, ancB := ancOf(iA), ancOf(iB)

		// 1. IsAncestor exactness.
		ancRes, err := revision.IsAncestor(ctx, cA, cB)
		if err != nil {
			rt.Fatalf("IsAncestor: %v", err)
		}
		if ancRes.IsAncestor != ancB[iA] {
			rt.Fatalf("IsAncestor(%d, %d) = %v, want %v", iA, iB, ancRes.IsAncestor, ancB[iA])
		}

		// 2. AheadBehind exact set cardinalities (independent of timestamp skew!).
		wantAhead, wantBehind := 0, 0
		for k := range ancA {
			if !ancB[k] {
				wantAhead++
			}
		}
		for k := range ancB {
			if !ancA[k] {
				wantBehind++
			}
		}
		ab, err := revision.AheadBehind(ctx, cA, cB)
		if err != nil || ab.Ahead != wantAhead || ab.Behind != wantBehind {
			rt.Fatalf("AheadBehind = (%+v, %v), want (%d, %d)", ab, err, wantAhead, wantBehind)
		}

		// 3. Ordered MergeBases and UnorderedMergeBases return the EXACT same set of best common ancestors!
		var wantBest []object.ID
		for k := range n {
			if !ancA[k] || !ancB[k] {
				continue
			}
			dominated := false
			for m := range n {
				if m != k && ancA[m] && ancB[m] && ancOf(m)[k] {
					dominated = true
					break
				}
			}
			if !dominated {
				wantBest = append(wantBest, commits[k].ID())
			}
		}
		object.SortIDs(wantBest)

		ordMB, err := revision.MergeBases(ctx, cA, cB)
		if err != nil {
			rt.Fatalf("MergeBases: %v", err)
		}
		unordMB, err := revision.UnorderedMergeBases(ctx, cA, cB)
		if err != nil {
			rt.Fatalf("UnorderedMergeBases: %v", err)
		}
		gotOrdSorted := commitIDs(ordMB.Bases)
		object.SortIDs(gotOrdSorted)
		gotUnordSorted := commitIDs(unordMB.Bases)
		object.SortIDs(gotUnordSorted)
		if !slices.Equal(gotOrdSorted, wantBest) || !slices.Equal(gotUnordSorted, wantBest) {
			rt.Fatalf("MergeBases set mismatch: ord=%v unord=%v want=%v", gotOrdSorted, gotUnordSorted, wantBest)
		}

		// 4. Walk reachability and topological child-before-parent invariant across all 5 orders!
		for _, ord := range []revision.WalkOrder{
			revision.OrderDefault,
			revision.OrderDate,
			revision.OrderAuthorDate,
			revision.OrderTopological,
			revision.OrderTopologyOnly,
		} {
			entries, _, err := revision.Collect(ctx, revision.WalkDefinition{
				Starts:   []object.Commit{cA},
				Excludes: []object.Commit{cB},
				Options:  revision.WalkOptions{Order: ord},
			})
			if err != nil {
				rt.Fatalf("Walk(order=%v): %v", ord, err)
			}
			if len(entries) != wantAhead {
				rt.Fatalf("Walk(order=%v) len = %d, want %d", ord, len(entries), wantAhead)
			}
			if ord != revision.OrderDefault {
				posMap := make(map[object.ID]int, len(entries))
				for idx, e := range entries {
					posMap[e.Commit.ID()] = idx
				}
				for k := range ancA {
					if ancB[k] {
						continue
					}
					childPos := posMap[commits[k].ID()]
					for _, pIdx := range adj[k] {
						if ancB[pIdx] {
							continue
						}
						parentPos := posMap[commits[pIdx].ID()]
						if parentPos < childPos {
							rt.Fatalf("order %v placed parent %d (pos %d) before child %d (pos %d)", ord, pIdx, parentPos, k, childPos)
						}
					}
				}
			}
		}
	})
}
