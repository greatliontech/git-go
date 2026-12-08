package revision

import (
	"cmp"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

type pqTestCommit struct {
	object.Commit
	id       object.ID
	priority int64
}

func (c pqTestCommit) ID() object.ID { return c.id }

func TestCommitPrioQueueHeapFIFOAndLIFO(t *testing.T) {
	t.Parallel()

	var nilPQ *commitPrioQueue
	if nilPQ.Len() != 0 {
		t.Fatalf("nilPQ.Len() = %d, want 0", nilPQ.Len())
	}

	mkID := func(b byte) object.ID {
		raw := make([]byte, object.SHA1RawSize)
		raw[0] = b
		id, _ := object.IDFromRawBytes(object.SHA1, raw)
		return id
	}

	c1 := pqTestCommit{id: mkID(1), priority: 100}
	c2 := pqTestCommit{id: mkID(2), priority: 100}
	c3 := pqTestCommit{id: mkID(3), priority: 200}
	c4 := pqTestCommit{id: mkID(4), priority: 100}

	// Heap mode: higher priority first, equal priority broken by earliest insertion (FIFO).
	heapQ := newCommitPrioQueue(func(a, b object.Commit) int {
		return cmp.Compare(b.(pqTestCommit).priority, a.(pqTestCommit).priority)
	})
	if _, ok := heapQ.Peek(); ok {
		t.Fatal("empty Peek() = true")
	}
	if _, ok := heapQ.Get(); ok {
		t.Fatal("empty Get() = true")
	}
	heapQ.Put(c1)
	heapQ.Put(c2)
	heapQ.Put(c3)
	heapQ.Put(c4)

	var popped []byte
	for heapQ.Len() > 0 {
		peeked, ok := heapQ.Peek()
		if !ok {
			t.Fatal("Peek failed on non-empty heap")
		}
		got, ok := heapQ.Get()
		if !ok || got.ID() != peeked.ID() {
			t.Fatalf("Get() = %v, Peek() = %v", got, peeked)
		}
		popped = append(popped, got.ID().RawBytes()[0])
	}
	if !slices.Equal(popped, []byte{3, 1, 2, 4}) {
		t.Fatalf("heap pop order = %v, want [3 1 2 4]", popped)
	}

	// LIFO mode + Reverse(): initial reversed tips pop in input order, subsequent Puts pop LIFO!
	lifoQ := newCommitPrioQueue(nil)
	lifoQ.Put(c1)
	lifoQ.Put(c2)
	lifoQ.Reverse() // stack is [c2, c1], so top is c1!

	first, _ := lifoQ.Get()
	if first.ID() != c1.ID() {
		t.Fatalf("after Reverse(), first Get = %v, want c1", first.ID())
	}
	// Newly unlocked parents pushed in stored order (c3 then c4) pop c4 first (most recently eligible)!
	lifoQ.Put(c3)
	lifoQ.Put(c4)
	var lifoRest []byte
	for lifoQ.Len() > 0 {
		item, _ := lifoQ.Get()
		lifoRest = append(lifoRest, item.ID().RawBytes()[0])
	}
	if !slices.Equal(lifoRest, []byte{4, 3, 2}) {
		t.Fatalf("LIFO remaining order = %v, want [4 3 2]", lifoRest)
	}
}

func TestCommitPrioQueueRapidFIFOStability(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 60).Draw(rt, "n")
		type tagged struct {
			commit pqTestCommit
			seq    int
		}
		items := make([]tagged, n)
		for i := range n {
			raw := make([]byte, object.SHA1RawSize)
			raw[0] = byte(i + 1)
			id, _ := object.IDFromRawBytes(object.SHA1, raw)
			prio := rapid.Int64Range(0, 5).Draw(rt, "prio")
			items[i] = tagged{
				commit: pqTestCommit{id: id, priority: prio},
				seq:    i,
			}
		}

		pq := newCommitPrioQueue(func(a, b object.Commit) int {
			return cmp.Compare(b.(pqTestCommit).priority, a.(pqTestCommit).priority)
		})
		for _, it := range items {
			pq.Put(it.commit)
		}

		got := make([]object.ID, 0, n)
		for pq.Len() > 0 {
			c, _ := pq.Get()
			got = append(got, c.ID())
		}

		sorted := slices.Clone(items)
		slices.SortStableFunc(sorted, func(a, b tagged) int {
			return cmp.Compare(b.commit.priority, a.commit.priority)
		})
		want := make([]object.ID, n)
		for i, it := range sorted {
			want[i] = it.commit.ID()
		}
		if !slices.Equal(got, want) {
			rt.Fatalf("pq order = %v, want %v", got, want)
		}
	})
}
