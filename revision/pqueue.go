package revision

import (
	"slices"

	"github.com/greatliontech/git-go/object"
)

type pqEntry struct {
	commit object.Commit
	ctr    uint64
}

// commitCompareFunc returns < 0 when a precedes b, > 0 when b precedes a, and
// 0 when equal priority (broken by earliest insertion counter).
type commitCompareFunc func(a, b object.Commit) int

// commitPrioQueue implements a dual-mode commit queue: when compare is
// non-nil it operates as a binary min-heap breaking equal-priority ties by
// monotonic insertion counter (FIFO); when compare is nil it operates as a
// LIFO stack supporting Reverse() for graph-order topological walks.
type commitPrioQueue struct {
	compare      commitCompareFunc
	insertionCtr uint64
	items        []pqEntry
}

func newCommitPrioQueue(compare commitCompareFunc) *commitPrioQueue {
	return &commitPrioQueue{compare: compare}
}

func (pq *commitPrioQueue) Len() int {
	if pq == nil {
		return 0
	}
	return len(pq.items)
}

func (pq *commitPrioQueue) less(i, j int) bool {
	a, b := pq.items[i], pq.items[j]
	if c := pq.compare(a.commit, b.commit); c != 0 {
		return c < 0
	}
	return a.ctr < b.ctr
}

func (pq *commitPrioQueue) Put(c object.Commit) {
	entry := pqEntry{commit: c, ctr: pq.insertionCtr}
	pq.insertionCtr++
	pq.items = append(pq.items, entry)
	if pq.compare == nil {
		return
	}
	for ix := len(pq.items) - 1; ix > 0; {
		parent := (ix - 1) / 2
		if !pq.less(ix, parent) {
			break
		}
		pq.items[parent], pq.items[ix] = pq.items[ix], pq.items[parent]
		ix = parent
	}
}

func (pq *commitPrioQueue) Peek() (object.Commit, bool) {
	if len(pq.items) == 0 {
		return nil, false
	}
	if pq.compare == nil {
		return pq.items[len(pq.items)-1].commit, true
	}
	return pq.items[0].commit, true
}

func (pq *commitPrioQueue) Get() (object.Commit, bool) {
	n := len(pq.items)
	if n == 0 {
		return nil, false
	}
	if pq.compare == nil {
		out := pq.items[n-1].commit
		pq.items[n-1] = pqEntry{}
		pq.items = pq.items[:n-1]
		return out, true
	}
	result := pq.items[0].commit
	last := pq.items[n-1]
	pq.items[n-1] = pqEntry{}
	pq.items = pq.items[:n-1]
	if len(pq.items) == 0 {
		return result, true
	}
	pq.items[0] = last
	for ix := 0; ix*2+1 < len(pq.items); {
		push := ix*2 + 1
		if push+1 < len(pq.items) && pq.less(push+1, push) {
			push++
		}
		if !pq.less(push, ix) {
			break
		}
		pq.items[ix], pq.items[push] = pq.items[push], pq.items[ix]
		ix = push
	}
	return result, true
}

// Reverse reverses a LIFO (compare == nil) queue in place so initially pushed
// items pop in insertion order while subsequent pushes pop in LIFO order.
func (pq *commitPrioQueue) Reverse() {
	if pq == nil || pq.compare != nil {
		panic("revision: commitPrioQueue.Reverse called on heap-mode queue")
	}
	slices.Reverse(pq.items)
}
