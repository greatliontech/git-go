package bisect

import (
	"math/bits"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
)

const reachabilityChunkBits = 4096

// Candidate pairs a non-TREESAME candidate commit with its reachable candidate
// weight and bisection distance min(Weight, Total - Weight).
type Candidate struct {
	Commit   object.Commit
	Weight   int
	Distance int
}

func candidateDistance(weight, total int) int {
	return min(weight, total-weight)
}

type bisectNode struct {
	commit             object.Commit
	treeSame           bool
	candBit            int
	interestingParents []int
	weight             int
}

// ComputeCandidates evaluates exact reachable candidate weights across the
// prepared walk entries.
//
// Each non-TREESAME commit's Weight is the number of distinct non-TREESAME
// commits reachable from it (including itself) within the visible graph, and
// its Distance is min(Weight, Total - Weight). When findAll is true, all
// non-TREESAME candidates are returned sorted by descending Distance then
// ascending full [object.ID]. When findAll is false, a single-element slice
// holding the top candidate under that same exact ordering is returned (or nil
// when no non-TREESAME candidate exists).
func ComputeCandidates(entries []revision.WalkEntry, firstParent, findAll bool) (candidates []Candidate, total int) {
	if len(entries) == 0 {
		return nil, 0
	}

	nodes := make([]bisectNode, 0, len(entries))
	entryParents := make([][]object.Commit, 0, len(entries))
	indexByID := make(map[object.ID]int, len(entries))
	for _, entry := range entries {
		if entry.Commit == nil {
			continue
		}
		cid := entry.Commit.ID()
		if _, dup := indexByID[cid]; dup {
			continue
		}
		bit := -1
		if !entry.TreeSame {
			bit = total
			total++
		}
		idx := len(nodes)
		nodes = append(nodes, bisectNode{
			commit:   entry.Commit,
			treeSame: entry.TreeSame,
			candBit:  bit,
		})
		entryParents = append(entryParents, entry.Parents)
		indexByID[cid] = idx
	}
	m := len(nodes)
	if total == 0 {
		return nil, 0
	}

	children := make([][]int, m)
	remParents := make([]int, m)
	for i, parentLimit := range entryParents {
		if firstParent && len(parentLimit) > 1 {
			parentLimit = parentLimit[:1]
		}
		var interesting []int
		for _, p := range parentLimit {
			if p == nil {
				continue
			}
			pIdx, ok := indexByID[p.ID()]
			if !ok || pIdx == i {
				continue
			}
			if !slices.Contains(interesting, pIdx) {
				interesting = append(interesting, pIdx)
			}
		}
		nodes[i].interestingParents = interesting
		remParents[i] = len(interesting)
		for _, pIdx := range interesting {
			children[pIdx] = append(children[pIdx], i)
		}
	}

	// Build downward-closed topological order (parents before children) via Kahn's algorithm.
	topo := make([]int, 0, m)
	inTopo := make([]bool, m)
	for i := range m {
		if remParents[i] == 0 {
			topo = append(topo, i)
			inTopo[i] = true
		}
	}
	topoHasMerge := false
	for head := 0; head < len(topo); head++ {
		u := topo[head]
		if len(nodes[u].interestingParents) >= 2 {
			topoHasMerge = true
		}
		for _, ch := range children[u] {
			remParents[ch]--
			if remParents[ch] == 0 {
				topo = append(topo, ch)
				inTopo[ch] = true
			}
		}
	}

	// Compute exact reachable counts for merge commits in topo via bounded-memory
	// chunked bitset unions with in-place bitset stealing along single-child edges.
	if topoHasMerge {
		computeMergeWeightsBitset(nodes, topo, total)
	}

	// Propagate exact weights for 0-parent and 1-parent nodes in topological order.
	for _, u := range topo {
		switch len(nodes[u].interestingParents) {
		case 0:
			if !nodes[u].treeSame {
				nodes[u].weight = 1
			}
		case 1:
			w := nodes[nodes[u].interestingParents[0]].weight
			if !nodes[u].treeSame {
				w++
			}
			nodes[u].weight = w
		}
	}

	// Exact DFS fallback for any cyclic or cycle-descendant nodes in synthetic slices.
	if len(topo) < m {
		stamps := make([]int, m)
		stampGen := 0
		var stack []int
		for i := range m {
			if inTopo[i] {
				continue
			}
			stampGen++
			gen := stampGen
			count := 0
			stack = append(stack[:0], i)
			stamps[i] = gen
			for len(stack) > 0 {
				cur := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if !nodes[cur].treeSame {
					count++
				}
				for _, pIdx := range nodes[cur].interestingParents {
					if stamps[pIdx] != gen {
						stamps[pIdx] = gen
						stack = append(stack, pIdx)
					}
				}
			}
			nodes[i].weight = count
		}
	}

	if !findAll {
		bestIdx := -1
		bestDist := -1
		var bestID object.ID
		for i := range nodes {
			if nodes[i].treeSame {
				continue
			}
			d := candidateDistance(nodes[i].weight, total)
			id := nodes[i].commit.ID()
			if bestIdx < 0 || d > bestDist || (d == bestDist && object.CompareID(id, bestID) < 0) {
				bestIdx = i
				bestDist = d
				bestID = id
			}
		}
		if bestIdx < 0 {
			return nil, total
		}
		return []Candidate{{
			Commit:   nodes[bestIdx].commit,
			Weight:   nodes[bestIdx].weight,
			Distance: bestDist,
		}}, total
	}

	out := make([]Candidate, 0, total)
	for i := range nodes {
		if nodes[i].treeSame {
			continue
		}
		w := nodes[i].weight
		out = append(out, Candidate{
			Commit:   nodes[i].commit,
			Weight:   w,
			Distance: candidateDistance(w, total),
		})
	}
	slices.SortFunc(out, func(a, b Candidate) int {
		if a.Distance != b.Distance {
			return b.Distance - a.Distance
		}
		return object.CompareID(a.Commit.ID(), b.Commit.ID())
	})
	return out, total
}

func computeMergeWeightsBitset(nodes []bisectNode, topo []int, total int) {
	m := len(nodes)
	ancOfMerge := make([]bool, m)
	for k := len(topo) - 1; k >= 0; k-- {
		u := topo[k]
		if len(nodes[u].interestingParents) >= 2 {
			ancOfMerge[u] = true
		}
		if ancOfMerge[u] {
			for _, p := range nodes[u].interestingParents {
				ancOfMerge[p] = true
			}
		}
	}

	baseRemChildren := make([]int, m)
	for _, u := range topo {
		if !ancOfMerge[u] {
			continue
		}
		for _, p := range nodes[u].interestingParents {
			baseRemChildren[p]++
		}
	}

	bitsets := make([][]uint64, m)
	rem := make([]int, m)

	for lo := 0; lo < total; lo += reachabilityChunkBits {
		hi := min(lo+reachabilityChunkBits, total)
		words := (hi - lo + 63) / 64
		copy(rem, baseRemChildren)
		var freeList [][]uint64

		allocBits := func() []uint64 {
			if n := len(freeList); n > 0 {
				bs := freeList[n-1]
				freeList = freeList[:n-1]
				clear(bs)
				return bs
			}
			return make([]uint64, words)
		}
		releaseBits := func(idx int) {
			freeList = append(freeList, bitsets[idx])
			bitsets[idx] = nil
		}

		for _, u := range topo {
			if !ancOfMerge[u] {
				continue
			}
			parents := nodes[u].interestingParents
			var bs []uint64
			stolenParent := -1
			for _, p := range parents {
				if rem[p] == 1 {
					bs = bitsets[p]
					bitsets[p] = nil
					rem[p] = 0
					stolenParent = p
					break
				}
			}
			if bs == nil {
				bs = allocBits()
			}
			for _, p := range parents {
				if p == stolenParent {
					continue
				}
				pbs := bitsets[p]
				for w := range words {
					bs[w] |= pbs[w]
				}
				rem[p]--
				if rem[p] == 0 {
					releaseBits(p)
				}
			}
			if b := nodes[u].candBit; b >= lo && b < hi {
				bit := b - lo
				bs[bit/64] |= uint64(1) << (uint(bit) & 63)
			}
			if len(parents) >= 2 {
				cnt := 0
				for _, w := range bs {
					cnt += bits.OnesCount64(w)
				}
				nodes[u].weight += cnt
			}
			if rem[u] > 0 {
				bitsets[u] = bs
			} else {
				freeList = append(freeList, bs)
			}
		}
	}
}
