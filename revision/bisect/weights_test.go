package bisect_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestComputeCandidatesOrderingExactMidpointAndTreeSame(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-weight",
		"REQ-bisect-first-parent",
		"REQ-bisect-all-order",
		"REQ-bisect-single-order",
	)

	// Empty and all-TREESAME slices.
	if cands, total := bisect.ComputeCandidates(nil, false, true); cands != nil || total != 0 {
		t.Fatalf("empty ComputeCandidates = (%v, %d), want (nil, 0)", cands, total)
	}

	store := newMemObjectStore(object.SHA1)
	chain := makeLinearChain(t, store, 6) // c0..c5

	allTreeSame := []revision.WalkEntry{
		{Commit: chain[2], Parents: []object.Commit{chain[1]}, TreeSame: true},
		{Commit: chain[1], Parents: []object.Commit{chain[0]}, TreeSame: true},
	}
	if cands, total := bisect.ComputeCandidates(allTreeSame, false, false); cands != nil || total != 0 {
		t.Fatalf("all-TreeSame ComputeCandidates = (%v, %d), want (nil, 0)", cands, total)
	}

	// 5 non-TREESAME commits (c1..c5 above excluded c0): c2 has weight 2 (dist 2)
	// and c3 has weight 3 (dist 2). Both single-selection and all-candidate output
	// break equal-distance ties by ascending full object ID.
	entries := []revision.WalkEntry{
		{Commit: chain[5], Parents: []object.Commit{chain[4]}},
		{Commit: chain[4], Parents: []object.Commit{chain[3]}},
		{Commit: chain[3], Parents: []object.Commit{chain[2]}},
		{Commit: chain[2], Parents: []object.Commit{chain[1]}},
		{Commit: chain[1], Parents: []object.Commit{chain[0]}},
	}
	all, totalAll := bisect.ComputeCandidates(entries, false, true)
	if totalAll != 5 || len(all) != 5 {
		t.Fatalf("all 5-commit selection len=%d total=%d", len(all), totalAll)
	}
	if all[0].Distance != 2 || all[1].Distance != 2 {
		t.Fatalf("expected top two candidates at distance 2, got %+v", all[:2])
	}
	if object.CompareID(all[0].Commit.ID(), all[1].Commit.ID()) >= 0 {
		t.Fatalf("equal-distance tie not sorted by ascending ID: %s vs %s", all[0].Commit.ID(), all[1].Commit.ID())
	}
	single, total := bisect.ComputeCandidates(entries, false, false)
	if total != 5 || len(single) != 1 || single[0] != all[0] {
		t.Fatalf("single 5-commit selection = (%+v, %d), want top all-candidate %+v", single, total, all[0])
	}

	// Y-merge with N=6: branch A (weights 1, 2), branch B (weights 1, 2), merge M
	// joining A2+B2 (weight 5), tip T (weight 6). Max distance is 2 (tied between
	// A2 and B2); single selection matches all[0] (min OID among A2, B2).
	a1 := makeCommit(t, store, 2000, []object.Commit{chain[0]}, commitOpts{message: "a1\n", files: map[string]string{"a.txt": "1"}})
	a2 := makeCommit(t, store, 2100, []object.Commit{a1}, commitOpts{message: "a2\n", files: map[string]string{"a.txt": "2"}})
	b1 := makeCommit(t, store, 2200, []object.Commit{chain[0]}, commitOpts{message: "b1\n", files: map[string]string{"b.txt": "1"}})
	b2 := makeCommit(t, store, 2300, []object.Commit{b1}, commitOpts{message: "b2\n", files: map[string]string{"b.txt": "2"}})
	m := makeCommit(t, store, 2400, []object.Commit{a2, b2}, commitOpts{message: "m\n", files: map[string]string{"a.txt": "2", "b.txt": "2"}})
	tip := makeCommit(t, store, 2500, []object.Commit{m}, commitOpts{message: "tip\n", files: map[string]string{"a.txt": "3", "b.txt": "2"}})

	yEntries := []revision.WalkEntry{
		{Commit: tip, Parents: []object.Commit{m}},
		{Commit: m, Parents: []object.Commit{a2, b2}},
		{Commit: b2, Parents: []object.Commit{b1}},
		{Commit: b1, Parents: []object.Commit{chain[0]}},
		{Commit: a2, Parents: []object.Commit{a1}},
		{Commit: a1, Parents: []object.Commit{chain[0]}},
	}
	yAll, yTotalAll := bisect.ComputeCandidates(yEntries, false, true)
	ySingle, yTotal := bisect.ComputeCandidates(yEntries, false, false)
	if yTotal != 6 || yTotalAll != 6 || len(ySingle) != 1 || ySingle[0] != yAll[0] || ySingle[0].Distance != 2 {
		t.Fatalf("Y-merge single = (%+v, %d), want top all-candidate %+v (dist=2)", ySingle, yTotal, yAll[0])
	}

	// FirstParent=true restricts interesting parents of m to a2 only, so m gets weight 3.
	fpAll, _ := bisect.ComputeCandidates(yEntries, true, true)
	foundM := false
	for _, c := range fpAll {
		if c.Commit.ID() == m.ID() {
			foundM = true
			if c.Weight != 3 {
				t.Fatalf("first-parent weight(m) = %d, want 3", c.Weight)
			}
		}
	}
	if !foundM {
		t.Fatalf("merge m missing from first-parent candidates")
	}

	// Duplicate parent edges and self-edges in synthetic entries are deduplicated cleanly.
	dupEntries := []revision.WalkEntry{
		{Commit: a2, Parents: []object.Commit{a1, a1, a2}},
		{Commit: a1, Parents: []object.Commit{a1}},
	}
	dupAll, dupTotal := bisect.ComputeCandidates(dupEntries, false, true)
	if dupTotal != 2 || len(dupAll) != 2 {
		t.Fatalf("dup/self-edge ComputeCandidates = (%+v, %d)", dupAll, dupTotal)
	}
	for _, c := range dupAll {
		if c.Commit.ID() == a1.ID() && c.Weight != 1 {
			t.Fatalf("a1 weight = %d, want 1", c.Weight)
		}
		if c.Commit.ID() == a2.ID() && c.Weight != 2 {
			t.Fatalf("a2 weight = %d, want 2", c.Weight)
		}
	}

	// Duplicate Commit.ID() entries and nil Commit/Parents elements are deduplicated
	// and ignored cleanly without inflating total or corrupting Distance.
	dupIDEntries := []revision.WalkEntry{
		{Commit: nil},
		{Commit: a2, Parents: []object.Commit{nil, a1}},
		{Commit: a1},
		{Commit: a1},
	}
	dupIDAll, dupIDTotal := bisect.ComputeCandidates(dupIDEntries, false, true)
	if dupIDTotal != 2 || len(dupIDAll) != 2 {
		t.Fatalf("duplicate-ID ComputeCandidates = (%+v, %d), want 2 distinct candidates", dupIDAll, dupIDTotal)
	}
	for _, c := range dupIDAll {
		switch c.Commit.ID() {
		case a1.ID():
			if c.Weight != 1 || c.Distance != 1 {
				t.Fatalf("a1 = (%d, %d), want (1, 1)", c.Weight, c.Distance)
			}
		case a2.ID():
			if c.Weight != 2 || c.Distance != 0 {
				t.Fatalf("a2 = (%d, %d), want (2, 0)", c.Weight, c.Distance)
			}
		default:
			t.Fatalf("unexpected candidate %s", c.Commit.ID())
		}
	}

	// Synthetic cyclic WalkEntry slice (plus acyclic child above cycle) terminates
	// cleanly with exact reachable counts.
	cyclicEntries := []revision.WalkEntry{
		{Commit: b1, Parents: []object.Commit{a2}},
		{Commit: a2, Parents: []object.Commit{a1}},
		{Commit: a1, Parents: []object.Commit{a2}},
	}
	cycCands, cycTotal := bisect.ComputeCandidates(cyclicEntries, false, true)
	if cycTotal != 3 || len(cycCands) != 3 {
		t.Fatalf("cyclic fallback ComputeCandidates = (%+v, %d)", cycCands, cycTotal)
	}
	for _, c := range cycCands {
		wantW := 2
		if c.Commit.ID() == b1.ID() {
			wantW = 3
		}
		if c.Weight != wantW {
			t.Fatalf("cyclic node %s weight = %d, want %d", c.Commit.ID(), c.Weight, wantW)
		}
	}
}

func TestLargeHistoryExactMidpointAndMultiChunkBitset(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-weight", "REQ-bisect-single-order")

	makeStubCommit := func(i int) object.Commit {
		raw := make([]byte, object.SHA1RawSize)
		raw[0] = byte(i >> 8)
		raw[1] = byte(i)
		raw[2] = 0x5a
		id, err := object.IDFromRawBytes(object.SHA1, raw)
		if err != nil {
			t.Fatal(err)
		}
		lazy, err := object.NewLazyObject(id, object.KindCommit, object.NewStringContent(fmt.Sprintf("stub %d", i)), nil)
		if err != nil {
			t.Fatal(err)
		}
		return lazy.(object.Commit)
	}

	// 1. 3072-commit linear chain: exact selection picks true midpoint weight 1536
	// (no approximate N/1024 shortcut).
	const nLinear = 3072
	linCommits := make([]object.Commit, nLinear)
	for i := range nLinear {
		linCommits[i] = makeStubCommit(i)
	}
	linEntries := make([]revision.WalkEntry, nLinear)
	for i := range nLinear {
		idx := nLinear - 1 - i
		var parents []object.Commit
		if idx > 0 {
			parents = []object.Commit{linCommits[idx-1]}
		}
		linEntries[i] = revision.WalkEntry{Commit: linCommits[idx], Parents: parents}
	}
	single, total := bisect.ComputeCandidates(linEntries, false, false)
	if total != nLinear || len(single) != 1 {
		t.Fatalf("expected 1 candidate of %d, got (%d, %d)", nLinear, len(single), total)
	}
	if single[0].Weight != 1536 || single[0].Distance != 1536 || single[0].Commit.ID() != linCommits[1535].ID() {
		t.Fatalf("linear 3072 picked weight=%d dist=%d id=%s, want weight=1536 dist=1536 id=%s",
			single[0].Weight, single[0].Distance, single[0].Commit.ID(), linCommits[1535].ID())
	}

	// 2. Multi-chunk diamond DAG (> 4096 non-TREESAME candidates) with a shared
	// non-TREESAME trunk of 4200 commits (spanning chunks 0 and 1!) feeding two
	// diverging branches of 200 commits each, joined by TWO merges (so the shared
	// trunk tip has rem[p] > 1 exercising the non-stealing allocBits+OR path, and
	// both merges must deduplicate all 4200 shared ancestors across both chunks).
	const (
		trunkLen  = 4200
		sideLen   = 200
		wantTotal = trunkLen + 2*sideLen + 2 // trunk + sideA + sideB + merge1 + merge2
	)
	// Node layout:
	//   0 = TREESAME root
	//   1..4200 = shared non-TREESAME trunk (spans chunk 0 [0..4095] & chunk 1 [4096..4199])
	//   4201..4400 = side A (200 commits off trunk tip 4200)
	//   4401..4600 = side B (200 commits off trunk tip 4200)
	//   4601 = merge1(sideA tip, sideB tip) -> exact weight = 4200 + 200 + 200 + 1 = 4601
	//   4602 = merge2(merge1, sideB tip)    -> exact weight = 4200 + 200 + 200 + 2 = 4602
	const totalNodes = 1 + wantTotal
	dagCommits := make([]object.Commit, totalNodes)
	for i := range totalNodes {
		dagCommits[i] = makeStubCommit(10000 + i)
	}
	dagEntries := make([]revision.WalkEntry, 0, totalNodes)
	dagEntries = append(dagEntries, revision.WalkEntry{Commit: dagCommits[0], TreeSame: true})
	for i := 1; i <= trunkLen; i++ {
		dagEntries = append(dagEntries, revision.WalkEntry{Commit: dagCommits[i], Parents: []object.Commit{dagCommits[i-1]}})
	}
	for i := 1; i <= sideLen; i++ {
		parent := dagCommits[trunkLen]
		if i > 1 {
			parent = dagCommits[trunkLen+i-1]
		}
		dagEntries = append(dagEntries, revision.WalkEntry{Commit: dagCommits[trunkLen+i], Parents: []object.Commit{parent}})
	}
	sideBStart := trunkLen + sideLen
	for i := 1; i <= sideLen; i++ {
		parent := dagCommits[trunkLen]
		if i > 1 {
			parent = dagCommits[sideBStart+i-1]
		}
		dagEntries = append(dagEntries, revision.WalkEntry{Commit: dagCommits[sideBStart+i], Parents: []object.Commit{parent}})
	}
	sideATip := dagCommits[trunkLen+sideLen]
	sideBTip := dagCommits[sideBStart+sideLen]
	merge1Idx := sideBStart + sideLen + 1
	merge2Idx := merge1Idx + 1
	dagEntries = append(dagEntries,
		revision.WalkEntry{Commit: dagCommits[merge1Idx], Parents: []object.Commit{sideATip, sideBTip}},
		revision.WalkEntry{Commit: dagCommits[merge2Idx], Parents: []object.Commit{dagCommits[merge1Idx], sideBTip}},
	)

	dagAll, dagTotal := bisect.ComputeCandidates(dagEntries, false, true)
	if dagTotal != wantTotal || len(dagAll) != wantTotal {
		t.Fatalf("multi-chunk diamond DAG total = %d (len %d), want %d", dagTotal, len(dagAll), wantTotal)
	}
	weightByID := make(map[object.ID]int, len(dagAll))
	for _, c := range dagAll {
		weightByID[c.Commit.ID()] = c.Weight
	}
	if w := weightByID[dagCommits[trunkLen].ID()]; w != trunkLen {
		t.Fatalf("trunk tip weight = %d, want %d", w, trunkLen)
	}
	if w := weightByID[sideATip.ID()]; w != trunkLen+sideLen {
		t.Fatalf("sideA tip weight = %d, want %d", w, trunkLen+sideLen)
	}
	if w := weightByID[dagCommits[merge1Idx].ID()]; w != wantTotal-1 {
		t.Fatalf("multi-chunk merge1 weight = %d, want %d (must deduplicate %d shared trunk ancestors across chunks)", w, wantTotal-1, trunkLen)
	}
	if w := weightByID[dagCommits[merge2Idx].ID()]; w != wantTotal {
		t.Fatalf("multi-chunk merge2 weight = %d, want %d", w, wantTotal)
	}
	dagSingle, _ := bisect.ComputeCandidates(dagEntries, false, false)
	if len(dagSingle) != 1 || dagSingle[0] != dagAll[0] || dagSingle[0].Distance != wantTotal/2 {
		t.Fatalf("multi-chunk diamond single = %+v, want %+v (dist=%d)", dagSingle, dagAll[0], wantTotal/2)
	}
}

func TestComputeCandidatesExactReferenceOracleRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-weight",
		"REQ-bisect-first-parent",
		"REQ-bisect-all-order",
		"REQ-bisect-single-order",
	)

	rapid.Check(t, func(rt *rapid.T) {
		m := rapid.IntRange(1, 28).Draw(rt, "numEntries")
		firstParent := rapid.Bool().Draw(rt, "firstParent")

		commits := make([]object.Commit, m)
		for i := range m {
			raw := make([]byte, object.SHA1RawSize)
			for b := range raw {
				raw[b] = byte(rapid.Uint8().Draw(rt, fmt.Sprintf("id_%d_%d", i, b)))
			}
			raw[0] = byte(i + 1)
			id, err := object.IDFromRawBytes(object.SHA1, raw)
			if err != nil {
				rt.Fatal(err)
			}
			lazy, err := object.NewLazyObject(id, object.KindCommit, object.NewStringContent("x"), nil)
			if err != nil {
				rt.Fatal(err)
			}
			commits[i] = lazy.(object.Commit)
		}

		parentsByIdx := make([][]object.Commit, m)
		treeSameByIdx := make([]bool, m)
		for i := range m {
			treeSameByIdx[i] = rapid.Bool().Draw(rt, fmt.Sprintf("ts_%d", i))
			if i > 0 {
				pCount := rapid.IntRange(0, min(3, i)).Draw(rt, fmt.Sprintf("pc_%d", i))
				seen := make(map[int]bool)
				for range pCount {
					p := rapid.IntRange(0, i-1).Draw(rt, fmt.Sprintf("p_%d", i))
					if !seen[p] {
						seen[p] = true
						parentsByIdx[i] = append(parentsByIdx[i], commits[p])
					}
				}
			}
		}

		perm := rapid.Permutation(slices.Collect(func(yield func(int) bool) {
			for i := range m {
				if !yield(i) {
					return
				}
			}
		})).Draw(rt, "emissionOrder")

		entries := make([]revision.WalkEntry, m)
		inSet := make(map[object.ID]int, m)
		wantTotal := 0
		for pos, dagIdx := range perm {
			entries[pos] = revision.WalkEntry{
				Commit:   commits[dagIdx],
				Parents:  parentsByIdx[dagIdx],
				TreeSame: treeSameByIdx[dagIdx],
			}
			inSet[commits[dagIdx].ID()] = dagIdx
			if !treeSameByIdx[dagIdx] {
				wantTotal++
			}
		}

		// Independent brute-force reachability oracle for every node.
		wantWeight := make(map[object.ID]int, m)
		for i := range m {
			if treeSameByIdx[i] {
				continue
			}
			visited := make(map[int]bool)
			stack := []int{i}
			visited[i] = true
			cnt := 0
			for len(stack) > 0 {
				cur := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if !treeSameByIdx[cur] {
					cnt++
				}
				ps := parentsByIdx[cur]
				if firstParent && len(ps) > 1 {
					ps = ps[:1]
				}
				for _, p := range ps {
					pIdx := inSet[p.ID()]
					if !visited[pIdx] {
						visited[pIdx] = true
						stack = append(stack, pIdx)
					}
				}
			}
			wantWeight[commits[i].ID()] = cnt
		}

		allGot, totalGot := bisect.ComputeCandidates(entries, firstParent, true)
		if totalGot != wantTotal {
			rt.Fatalf("total = %d, want %d", totalGot, wantTotal)
		}
		if len(allGot) != wantTotal {
			rt.Fatalf("len(allGot) = %d, want %d", len(allGot), wantTotal)
		}
		for i, c := range allGot {
			expW, ok := wantWeight[c.Commit.ID()]
			if !ok {
				rt.Fatalf("unexpected TREESAME or unknown candidate %s", c.Commit.ID())
			}
			if c.Weight != expW {
				rt.Fatalf("weight(%s) = %d, want %d", c.Commit.ID(), c.Weight, expW)
			}
			expDist := min(expW, wantTotal-expW)
			if c.Distance != expDist {
				rt.Fatalf("distance(%s) = %d, want %d", c.Commit.ID(), c.Distance, expDist)
			}
			if i > 0 {
				prev := allGot[i-1]
				if prev.Distance < c.Distance ||
					(prev.Distance == c.Distance && object.CompareID(prev.Commit.ID(), c.Commit.ID()) >= 0) {
					rt.Fatalf("sort order violated at %d: %+v before %+v", i, prev, c)
				}
			}
		}

		singleGot, singleTotal := bisect.ComputeCandidates(entries, firstParent, false)
		if singleTotal != wantTotal {
			rt.Fatalf("single total = %d, want %d", singleTotal, wantTotal)
		}
		if wantTotal == 0 {
			if len(singleGot) != 0 {
				rt.Fatalf("expected empty singleGot, got %+v", singleGot)
			}
			return
		}
		if len(singleGot) != 1 || singleGot[0] != allGot[0] {
			rt.Fatalf("single choice = %+v, want exact top all-candidate %+v", singleGot, allGot[0])
		}
	})
}
