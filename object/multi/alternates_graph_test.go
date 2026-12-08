package multi_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object/multi"
	"pgregory.net/rapid"
)

func TestResolveGraphDepthFirstCycleSuppressionAndDepthBound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Root -> A -> B -> Root (cycle), A -> C, Root -> B (diamond duplicate), chain D0..D7 (exceeds DefaultMaxDepth=5).
	edges := map[string][]string{
		"root": {"A", "B", "D0"},
		"A":    {"B", "C"},
		"B":    {"root", "A"},
		"D0":   {"D1"},
		"D1":   {"D2"},
		"D2":   {"D3"},
		"D3":   {"D4"},
		"D4":   {"D5"},
		"D5":   {"D6"},
	}

	nodes, err := multi.ResolveAlternatesGraph(
		ctx,
		"root",
		multi.DefaultMaxAlternateDepth,
		func(_ context.Context, parent string, _ int) ([]multi.AlternateCandidateNode[string], error) {
			var out []multi.AlternateCandidateNode[string]
			for _, k := range edges[parent] {
				out = append(out, multi.AlternateCandidateNode[string]{
					Key:      k,
					RawEntry: "../" + k,
				})
			}
			return out, nil
		},
		func(_ context.Context, key, _ string, _ int) (string, bool, error) {
			return "store:" + key, true, nil
		},
	)
	if err != nil {
		t.Fatalf("ResolveGraph: %v", err)
	}

	var gotKeys []string
	for _, n := range nodes {
		gotKeys = append(gotKeys, n.Key)
	}
	// Depth 0: A, D0; Depth 1 from A: B, C; Depth 1..5 from D0: D1..D5 (D6 at depth 6 is excluded).
	wantKeys := []string{"A", "B", "C", "D0", "D1", "D2", "D3", "D4", "D5"}
	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("gotKeys = %v, want %v", gotKeys, wantKeys)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := multi.ResolveAlternatesGraph(
		cctx,
		"root",
		multi.DefaultMaxAlternateDepth,
		func(context.Context, string, int) ([]multi.AlternateCandidateNode[string], error) {
			return nil, nil
		},
		func(context.Context, string, string, int) (int, bool, error) {
			return 0, true, nil
		},
	); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ResolveGraph = %v, want context.Canceled", err)
	}

	// Diamond DFS order: root -> [A, C] and A -> [C, B] MUST emit [A, C, B] (not [A, B, C]) and open C only once!
	diamondEdges := map[string][]string{
		"root": {"A", "C"},
		"A":    {"C", "B"},
	}
	openCounts := make(map[string]int)
	diamondNodes, err := multi.ResolveAlternatesGraph(
		ctx,
		"root",
		multi.DefaultMaxAlternateDepth,
		func(_ context.Context, p string, _ int) ([]multi.AlternateCandidateNode[string], error) {
			out := make([]multi.AlternateCandidateNode[string], len(diamondEdges[p]))
			for i, k := range diamondEdges[p] {
				out[i] = multi.AlternateCandidateNode[string]{Key: k, RawEntry: k}
			}
			return out, nil
		},
		func(_ context.Context, k, _ string, _ int) (string, bool, error) {
			openCounts[k]++
			return k, true, nil
		},
	)
	if err != nil {
		t.Fatalf("diamond ResolveGraph: %v", err)
	}
	var gotDiamond []string
	for _, n := range diamondNodes {
		gotDiamond = append(gotDiamond, n.Key)
	}
	if !slices.Equal(gotDiamond, []string{"A", "C", "B"}) {
		t.Fatalf("diamond order = %v, want [A C B]", gotDiamond)
	}
	if openCounts["C"] != 1 {
		t.Fatalf("openCounts[C] = %d, want 1", openCounts["C"])
	}

	// Depth-5 diamond suppression: root -> [D0, D5], D0->D1->D2->D3->D4->D5, D5 -> [X].
	// True DFS admits D5 at depth 5 (suppressing X at depth 6) and then skips root's duplicate D5!
	depth5Diamond := map[string][]string{
		"root": {"D0", "D5"},
		"D0":   {"D1"},
		"D1":   {"D2"},
		"D2":   {"D3"},
		"D3":   {"D4"},
		"D4":   {"D5"},
		"D5":   {"X"},
	}
	d5Nodes, err := multi.ResolveAlternatesGraph(
		ctx,
		"root",
		multi.DefaultMaxAlternateDepth,
		func(_ context.Context, p string, _ int) ([]multi.AlternateCandidateNode[string], error) {
			out := make([]multi.AlternateCandidateNode[string], len(depth5Diamond[p]))
			for i, k := range depth5Diamond[p] {
				out[i] = multi.AlternateCandidateNode[string]{Key: k, RawEntry: k}
			}
			return out, nil
		},
		func(_ context.Context, k, _ string, _ int) (string, bool, error) {
			return k, true, nil
		},
	)
	if err != nil {
		t.Fatalf("depth5Diamond ResolveGraph: %v", err)
	}
	var gotD5 []string
	for _, n := range d5Nodes {
		gotD5 = append(gotD5, n.Key)
	}
	if !slices.Equal(gotD5, []string{"D0", "D1", "D2", "D3", "D4", "D5"}) {
		t.Fatalf("depth5Diamond keys = %v, want [D0 D1 D2 D3 D4 D5] (X must be suppressed)", gotD5)
	}

	// Unusable candidate (ok == false) is not admitted and does not recurse into its children.
	unusableEdges := map[string][]string{
		"root":   {"broken", "usable"},
		"broken": {"secret"},
	}
	uNodes, err := multi.ResolveAlternatesGraph(
		ctx,
		"root",
		multi.DefaultMaxAlternateDepth,
		func(_ context.Context, p string, _ int) ([]multi.AlternateCandidateNode[string], error) {
			out := make([]multi.AlternateCandidateNode[string], len(unusableEdges[p]))
			for i, k := range unusableEdges[p] {
				out[i] = multi.AlternateCandidateNode[string]{Key: k, RawEntry: k}
			}
			return out, nil
		},
		func(_ context.Context, k, _ string, _ int) (string, bool, error) {
			if k == "broken" {
				return "", false, nil
			}
			return k, true, nil
		},
	)
	if err != nil || len(uNodes) != 1 || uNodes[0].Key != "usable" {
		t.Fatalf("unusable ResolveGraph = (%v, %v), want [usable]", uNodes, err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		numNodes := rapid.IntRange(1, 8).Draw(rt, "numNodes")
		maxDepth := rapid.IntRange(-1, 6).Draw(rt, "maxDepth")
		adj := make([][]int, numNodes)
		for i := range numNodes {
			adj[i] = rapid.SliceOfN(rapid.IntRange(0, numNodes-1), 0, 4).Draw(rt, "edges")
		}
		res, err := multi.ResolveAlternatesGraph(
			ctx,
			0,
			maxDepth,
			func(_ context.Context, p int, _ int) ([]multi.AlternateCandidateNode[int], error) {
				out := make([]multi.AlternateCandidateNode[int], len(adj[p]))
				for i, nxt := range adj[p] {
					out[i] = multi.AlternateCandidateNode[int]{Key: nxt}
				}
				return out, nil
			},
			func(_ context.Context, k int, _ string, _ int) (int, bool, error) {
				return k, true, nil
			},
		)
		if err != nil {
			rt.Fatalf("ResolveGraph: %v", err)
		}
		seen := map[int]bool{0: true}
		for _, n := range res {
			if seen[n.Key] {
				rt.Fatalf("duplicate or root key %d in ResolveGraph result", n.Key)
			}
			seen[n.Key] = true
			if n.Depth < 0 || n.Depth > maxDepth {
				rt.Fatalf("node depth %d out of bounds [0, %d]", n.Depth, maxDepth)
			}
		}
	})
}
