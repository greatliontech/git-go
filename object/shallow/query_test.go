package shallow_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
)

type countingShallowSource struct {
	calls    atomic.Int64
	boundary []object.ID
	err      error
}

func (s *countingShallowSource) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("nil ctx")
	}
	s.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.err != nil {
		return nil, s.err
	}
	return slices.Clone(s.boundary), nil
}

func TestWithQueryCacheAndReadBoundaryCached(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic", name)
			}
		}()
		fn()
	}

	assertPanics("WithQueryCache(nil)", func() {
		_ = shallow.WithQueryCache(nil) //nolint:staticcheck // testing nil context guard
	})
	assertPanics("ReadBoundaryCached(nil ctx)", func() {
		_, _ = shallow.ReadBoundaryCached(nil, shallow.StaticSource()) //nolint:staticcheck // testing nil context guard
	})
	assertPanics("ReadBoundaryCached(nil src)", func() {
		_, _ = shallow.ReadBoundaryCached(ctx, nil)
	})

	cachedCtx := shallow.WithQueryCache(ctx)
	if shallow.WithQueryCache(cachedCtx) != cachedCtx {
		t.Fatal("WithQueryCache on already-cached context must return the same context")
	}

	var nilFn shallow.SourceFunc
	if got, err := shallow.ReadBoundaryCached(cachedCtx, nilFn); err != nil || got != nil {
		t.Fatalf("ReadBoundaryCached(nil SourceFunc) = (%v, %v), want (nil, nil)", got, err)
	}

	c1 := mustCommit(t, ctx, object.SHA1, "c1")
	c2 := mustCommit(t, ctx, object.SHA1, "c2", c1)
	c3 := mustCommit(t, ctx, object.SHA1, "c3", c2)
	base := &mapReader{
		format: object.SHA1,
		objects: map[object.ID]object.Object{
			c1.ID(): c1,
			c2.ID(): c2,
			c3.ID(): c3,
		},
	}
	boom := errors.New("transient shallow read failure")
	src := &countingShallowSource{boundary: []object.ID{c2.ID()}, err: boom}

	// Transient errors must not poison the query cache.
	if _, err := shallow.ReadBoundaryCached(cachedCtx, src); !errors.Is(err, boom) {
		t.Fatalf("ReadBoundaryCached(error) = %v, want %v", err, boom)
	}
	if src.calls.Load() != 1 {
		t.Fatalf("calls after error = %d, want 1", src.calls.Load())
	}

	src.err = nil
	got1, err := shallow.ReadBoundaryCached(cachedCtx, src)
	if err != nil || !slices.Equal(got1, []object.ID{c2.ID()}) {
		t.Fatalf("ReadBoundaryCached(first success) = (%v, %v), want [%s]", got1, err, c2.ID())
	}
	if src.calls.Load() != 2 {
		t.Fatalf("calls after first success = %d, want 2", src.calls.Load())
	}

	// Mutating the returned slice must not corrupt cached state.
	got1[0] = c1.ID()

	// Subsequent ReadBoundaryCached, ResolveBoundary, WithSource, and Parents calls reuse the cache.
	got2, err := shallow.ReadBoundaryCached(cachedCtx, src)
	if err != nil || !slices.Equal(got2, []object.ID{c2.ID()}) {
		t.Fatalf("ReadBoundaryCached(cached) = (%v, %v), want [%s]", got2, err, c2.ID())
	}
	// Mutating the cache-hit slice must also leave cached state intact.
	got2[0] = c1.ID()
	got3, err := shallow.ReadBoundaryCached(cachedCtx, src)
	if err != nil || !slices.Equal(got3, []object.ID{c2.ID()}) {
		t.Fatalf("ReadBoundaryCached(after mutating cache-hit slice) = (%v, %v), want [%s]", got3, err, c2.ID())
	}
	wrapped := shallow.WithSource(base, src)
	resolved, err := shallow.ResolveBoundary(cachedCtx, object.SHA1, src, wrapped)
	if err != nil || !slices.Equal(resolved, []object.ID{c2.ID()}) {
		t.Fatalf("ResolveBoundary(cached) = (%v, %v), want [%s]", resolved, err, c2.ID())
	}
	c2Obj, err := wrapped.Object(cachedCtx, c2.ID())
	if err != nil {
		t.Fatal(err)
	}
	c2Parents, err := c2Obj.(object.Commit).Parents(cachedCtx)
	if err != nil || len(c2Parents) != 0 {
		t.Fatalf("c2.Parents(cached) = (%v, %v), want empty", c2Parents, err)
	}
	c3Obj, err := wrapped.Object(cachedCtx, c3.ID())
	if err != nil {
		t.Fatal(err)
	}
	c3Parents, err := c3Obj.(object.Commit).Parents(cachedCtx)
	if err != nil || len(c3Parents) != 1 || c3Parents[0].ID() != c2.ID() {
		t.Fatalf("c3.Parents(cached) = (%v, %v), want [%s]", c3Parents, err, c2.ID())
	}
	if src.calls.Load() != 2 {
		t.Fatalf("calls across cached walk operations = %d, want 2", src.calls.Load())
	}

	// Non-comparable SourceFunc values are never cached and run on every call.
	var fnCalls int
	fnSrc := shallow.SourceFunc(func(context.Context) ([]object.ID, error) {
		fnCalls++
		return []object.ID{c2.ID()}, nil
	})
	for range 3 {
		if b, fErr := shallow.ReadBoundaryCached(cachedCtx, fnSrc); fErr != nil || !slices.Equal(b, []object.ID{c2.ID()}) {
			t.Fatalf("ReadBoundaryCached(SourceFunc) = (%v, %v)", b, fErr)
		}
	}
	if fnCalls != 3 {
		t.Fatalf("non-comparable SourceFunc calls = %d, want 3", fnCalls)
	}

	// Cancellation on a derived context sharing the query cache must still honor ctx.Err().
	cancelCtx, cancel := context.WithCancel(cachedCtx)
	cancel()
	if _, err := shallow.ReadBoundaryCached(cancelCtx, src); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadBoundaryCached(canceled cachedCtx) = %v, want context.Canceled", err)
	}
}
