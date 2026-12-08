package promisor_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"pgregory.net/rapid"
)

func TestPrefetchAndFetchSizesBatchSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	backing := newMemPromisorBackingStore(object.SHA1)
	ws := promisor.WrapStore(backing)

	bLocal, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("already-local"))
	bProm1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promised-one-payload"))
	bProm2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promised-two-longer-payload"))
	stub1, _ := object.NewLazyObject(bProm1.ID(), object.KindBlob, nil, backing)
	stub2, _ := object.NewLazyObject(bProm2.ID(), object.KindBlob, nil, backing)

	e0, _ := object.NewEntry("0.txt", object.ModeRegular, bLocal)
	e1, _ := object.NewEntry("1.txt", object.ModeRegular, stub1)
	e2, _ := object.NewEntry("2.txt", object.ModeRegular, stub2)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e0, e1, e2})
	if err := ws.PersistPromisor(ctx, tree); err != nil {
		t.Fatalf("PersistPromisor: %v", err)
	}

	remoteBlobs := map[object.ID]object.Object{
		bProm1.ID(): bProm1,
		bProm2.ID(): bProm2,
	}

	var fetchBatches [][]object.ID
	var sizeBatches [][]object.ID
	fetcher := promisor.FetcherFunc(func(ctx context.Context, ids ...object.ID) error {
		fetchBatches = append(fetchBatches, slices.Clone(ids))
		for _, id := range ids {
			if obj, ok := remoteBlobs[id]; ok {
				if err := ws.Persist(ctx, obj); err != nil {
					return err
				}
			}
		}
		return nil
	})
	sizeFetcher := promisor.SizeFetcherFunc(func(ctx context.Context, ids ...object.ID) (map[object.ID]uint64, error) {
		sizeBatches = append(sizeBatches, slices.Clone(ids))
		out := make(map[object.ID]uint64, len(ids))
		for _, id := range ids {
			if obj, ok := remoteBlobs[id]; ok {
				sz, _ := obj.Size(ctx)
				out[id] = sz
			}
		}
		return out, nil
	})

	// Test WithSizeFetcher over NewPromisorReader + outer verify.NewVerifyingReader.
	decorated := object.NewVerifyingReader(
		promisor.WithSizeFetcher(
			promisor.NewReader(ws, fetcher),
			sizeFetcher,
		),
	)

	// 1. FetchSizes queries SizeFetcher in a single batch without hydrating full blobs!
	sizes, err := promisor.FetchSizes(ctx, decorated, bLocal.ID(), bProm2.ID(), bProm1.ID(), bProm2.ID())
	if err != nil {
		t.Fatalf("FetchSizes: %v", err)
	}
	if len(fetchBatches) != 0 {
		t.Fatalf("FetchSizes unexpectedly invoked full Fetcher: %v", fetchBatches)
	}
	if len(sizeBatches) != 1 || !slices.Equal(sizeBatches[0], []object.ID{bProm2.ID(), bProm1.ID()}) {
		t.Fatalf("sizeBatches = %v, want single batch [%s %s]", sizeBatches, bProm2.ID(), bProm1.ID())
	}
	localSz, _ := bLocal.Size(ctx)
	prom1Sz, _ := bProm1.Size(ctx)
	prom2Sz, _ := bProm2.Size(ctx)
	if sizes[bLocal.ID()] != localSz || sizes[bProm1.ID()] != prom1Sz || sizes[bProm2.ID()] != prom2Sz {
		t.Fatalf("FetchSizes mismatch: got %v", sizes)
	}

	// 2. Without SizeFetcher, FetchSizes on unhydrated promised objects propagates ErrPromised (and ErrCapabilityUnavailable) without hydrating blobs.
	noSizeReader := promisor.NewReader(ws, fetcher)
	if _, err := promisor.FetchSizes(ctx, noSizeReader, bProm1.ID()); !errors.Is(err, promisor.ErrPromised) || !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("FetchSizes without SizeFetcher = %v, want ErrPromised and ErrCapabilityUnavailable", err)
	}
	if len(fetchBatches) != 0 {
		t.Fatalf("FetchSizes without SizeFetcher invoked full Fetcher: %v", fetchBatches)
	}

	// 3. Empty IDs returns empty non-nil map / nil without invoking callbacks.
	emptySizes, err := promisor.FetchSizes(ctx, decorated)
	if err != nil || emptySizes == nil || len(emptySizes) != 0 {
		t.Fatalf("FetchSizes(empty) = (%v, %v), want empty non-nil map", emptySizes, err)
	}
	if err := promisor.Prefetch(ctx, decorated, bLocal.ID()); err != nil || len(fetchBatches) != 0 {
		t.Fatalf("Prefetch(only local) = %v, fetchBatches=%v", err, fetchBatches)
	}

	// 4. Prefetch batches all missing promised IDs in caller order in ONE Fetcher.Fetch call.
	if err := promisor.Prefetch(ctx, decorated, bLocal.ID(), bProm1.ID(), bProm2.ID(), bProm1.ID()); err != nil {
		t.Fatalf("Prefetch: %v", err)
	}
	if len(fetchBatches) != 1 || !slices.Equal(fetchBatches[0], []object.ID{bProm1.ID(), bProm2.ID()}) {
		t.Fatalf("fetchBatches = %v, want single batch [%s %s]", fetchBatches, bProm1.ID(), bProm2.ID())
	}
	if has1, _ := ws.Has(ctx, bProm1.ID()); !has1 {
		t.Fatal("bProm1 not hydrated after Prefetch")
	}
	if has2, _ := ws.Has(ctx, bProm2.ID()); !has2 {
		t.Fatal("bProm2 not hydrated after Prefetch")
	}

	// 5. Unknown unpromised ID fails with ErrMissing without invoking Fetcher.
	unknownID, _ := object.ParseID(object.SHA1, strings.Repeat("e", 40))
	if err := promisor.Prefetch(ctx, decorated, unknownID); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Prefetch(unknown) = %v, want ErrMissing", err)
	}
	if _, err := promisor.FetchSizes(ctx, decorated, unknownID); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("FetchSizes(unknown) = %v, want ErrMissing", err)
	}

	// 6. Error cases: FetchError, IncompleteFetchError, wrong format, absent ID, nil panics.
	del, _ := object.UnwrapAs[object.Deleter](ws)
	_ = del.Delete(ctx, bProm1.ID())

	boom := errors.New("remote hangup")
	errReader := promisor.NewReaderWithSizeFetcher(
		ws,
		promisor.FetcherFunc(func(context.Context, ...object.ID) error { return boom }),
		promisor.SizeFetcherFunc(func(context.Context, ...object.ID) (map[object.ID]uint64, error) { return nil, boom }),
	)
	if err := promisor.Prefetch(ctx, errReader, bProm1.ID()); !errors.Is(err, promisor.ErrFetchFailed) || !errors.Is(err, boom) {
		t.Fatalf("Prefetch(boom) = %v, want ErrFetchFailed wrapping boom", err)
	}
	if _, err := promisor.FetchSizes(ctx, errReader, bProm1.ID()); !errors.Is(err, promisor.ErrFetchFailed) || !errors.Is(err, boom) {
		t.Fatalf("FetchSizes(boom) = %v, want ErrFetchFailed wrapping boom", err)
	}

	noopReader := promisor.NewReaderWithSizeFetcher(
		ws,
		promisor.FetcherFunc(func(context.Context, ...object.ID) error { return nil }),
		promisor.SizeFetcherFunc(func(context.Context, ...object.ID) (map[object.ID]uint64, error) {
			return map[object.ID]uint64{}, nil
		}),
	)
	if err := promisor.Prefetch(ctx, noopReader, bProm1.ID()); !errors.Is(err, promisor.ErrIncompleteFetch) || !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("Prefetch(noop) = %v, want ErrIncompleteFetch and ErrPromised", err)
	}
	if _, err := promisor.FetchSizes(ctx, noopReader, bProm1.ID()); !errors.Is(err, promisor.ErrIncompleteFetch) || !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("FetchSizes(noop) = %v, want ErrIncompleteFetch and ErrPromised", err)
	}

	sha256ID, _ := object.ParseID(object.SHA256, strings.Repeat("a", 64))
	if err := promisor.Prefetch(ctx, decorated, sha256ID); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Prefetch(SHA256) = %v, want ErrFormatMismatch", err)
	}
	if err := promisor.Prefetch(ctx, decorated, object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("Prefetch(unset ID) = %v, want ErrInvalidLookupArgument", err)
	}

	for _, fn := range []func(){
		func() { _ = promisor.Prefetch(nil, decorated) },
		func() { _ = promisor.Prefetch(ctx, nil) },
		func() { _, _ = promisor.FetchSizes(nil, decorated) },
		func() { _, _ = promisor.FetchSizes(ctx, nil) },
		func() { _ = promisor.NewReaderWithSizeFetcher(nil, nil, nil) },
		func() { _ = promisor.WithSizeFetcher(nil, nil) },
		func() { _ = promisor.WithoutFetch(nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected misuse call to panic")
				}
			}()
			fn()
		}()
	}

	// 7. Regression: composite StoreUnwrapper with fallback tier + MemberReaderProvider union tier + CompatFormat decorator.
	fallbackStore := newMemPromisorBackingStore(object.SHA1)
	bFallback, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("fallback-only-payload\n"))
	_ = fallbackStore.Persist(ctx, bFallback)

	primaryBacking := newMemPromisorBackingStore(object.SHA1)
	primaryWS := promisor.WrapStore(primaryBacking)
	bPromUnion, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promised-in-union\n"))
	promStub, _ := object.NewLazyObject(bPromUnion.ID(), object.KindBlob, nil, primaryBacking)
	promEnt, _ := object.NewEntry("u.txt", object.ModeRegular, promStub)
	promTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{promEnt})
	_ = primaryWS.PersistPromisor(ctx, promTree)

	compFetchCalls, compSizeCalls := 0, 0
	prWithSize := promisor.NewReaderWithSizeFetcher(
		primaryWS,
		promisor.FetcherFunc(func(context.Context, ...object.ID) error {
			compFetchCalls++
			return primaryWS.Persist(ctx, bPromUnion)
		}),
		promisor.SizeFetcherFunc(func(_ context.Context, ids ...object.ID) (map[object.ID]uint64, error) {
			compSizeCalls++
			out := make(map[object.ID]uint64, len(ids))
			for _, id := range ids {
				if id == bPromUnion.ID() {
					sz, _ := bPromUnion.Size(ctx)
					out[id] = sz
				}
			}
			return out, nil
		}),
	)

	// Composite primary+fallback where UnwrapStore returns prWithSize: fallback object must still resolve!
	composite := &testCompositeFallbackReader{primary: prWithSize, fallback: fallbackStore}
	compSizes, err := promisor.FetchSizes(ctx, composite, bFallback.ID(), bPromUnion.ID())
	if err != nil {
		t.Fatalf("FetchSizes(composite): %v", err)
	}
	wantFallbackSz, _ := bFallback.Size(ctx)
	wantPromUnionSz, _ := bPromUnion.Size(ctx)
	if compSizes[bFallback.ID()] != wantFallbackSz || compSizes[bPromUnion.ID()] != wantPromUnionSz {
		t.Fatalf("FetchSizes(composite) = %v, want fallback=%d prom=%d", compSizes, wantFallbackSz, wantPromUnionSz)
	}
	if compFetchCalls != 0 || compSizeCalls != 1 {
		t.Fatalf("FetchSizes(composite) fetchCalls=%d sizeCalls=%d, want 0 and 1", compFetchCalls, compSizeCalls)
	}

	// MemberReaderProvider union where promisorReader is non-primary member[1]: must batch via SizeFetcher without calling Fetcher.
	unionReader := &testMemberUnionReader{
		format:  object.SHA1,
		members: []object.Reader{fallbackStore, prWithSize},
	}
	unionSizes, err := promisor.FetchSizes(ctx, unionReader, bFallback.ID(), bPromUnion.ID())
	if err != nil {
		t.Fatalf("FetchSizes(unionReader): %v", err)
	}
	if unionSizes[bFallback.ID()] != wantFallbackSz || unionSizes[bPromUnion.ID()] != wantPromUnionSz {
		t.Fatalf("FetchSizes(unionReader) = %v", unionSizes)
	}
	if compFetchCalls != 0 || compSizeCalls != 2 {
		t.Fatalf("FetchSizes(unionReader) fetchCalls=%d sizeCalls=%d, want 0 and 2", compFetchCalls, compSizeCalls)
	}
	if err := promisor.Prefetch(ctx, unionReader, bFallback.ID(), bPromUnion.ID()); err != nil {
		t.Fatalf("Prefetch(unionReader): %v", err)
	}
	if compFetchCalls != 1 {
		t.Fatalf("Prefetch(unionReader) fetchCalls=%d, want 1", compFetchCalls)
	}

	// StoreUnwrapper decorator (e.g. verify.NewVerifyingReader) over MemberReaderProvider union must still discover SizeFetcher/Fetcher!
	bPromWrappedUnion, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promised-under-verifying-union\n"))
	promStub2, _ := object.NewLazyObject(bPromWrappedUnion.ID(), object.KindBlob, nil, primaryBacking)
	promEnt2, _ := object.NewEntry("v.txt", object.ModeRegular, promStub2)
	promTree2, _ := object.NewTree(ctx, object.SHA1, []object.Entry{promEnt2})
	_ = primaryWS.PersistPromisor(ctx, promTree2)
	wrappedUnionCalls := 0
	prUnion2 := promisor.NewReaderWithSizeFetcher(
		primaryWS,
		promisor.FetcherFunc(func(context.Context, ...object.ID) error {
			return primaryWS.Persist(ctx, bPromWrappedUnion)
		}),
		promisor.SizeFetcherFunc(func(_ context.Context, ids ...object.ID) (map[object.ID]uint64, error) {
			wrappedUnionCalls++
			sz, _ := bPromWrappedUnion.Size(ctx)
			return map[object.ID]uint64{ids[0]: sz}, nil
		}),
	)
	wrappedUnion := object.NewVerifyingReader(&testMemberUnionReader{
		format:  object.SHA1,
		members: []object.Reader{fallbackStore, prUnion2},
	})
	wuSizes, err := promisor.FetchSizes(ctx, wrappedUnion, bPromWrappedUnion.ID())
	if err != nil || wrappedUnionCalls != 1 || wuSizes[bPromWrappedUnion.ID()] == 0 {
		t.Fatalf("FetchSizes(verify(union)) = (%v, %v), calls=%d", wuSizes, err, wrappedUnionCalls)
	}
	if err := promisor.Prefetch(ctx, wrappedUnion, bPromWrappedUnion.ID()); err != nil {
		t.Fatalf("Prefetch(verify(union)): %v", err)
	}

	// Composite Store implementing BOTH StoreUnwrapper (primary has no Fetcher) and MemberReaderProvider (fallback has SizeFetcher/Fetcher).
	bPromFallback, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promised-in-composite-fallback\n"))
	promStub3, _ := object.NewLazyObject(bPromFallback.ID(), object.KindBlob, nil, primaryBacking)
	promEnt3, _ := object.NewEntry("w.txt", object.ModeRegular, promStub3)
	promTree3, _ := object.NewTree(ctx, object.SHA1, []object.Entry{promEnt3})
	_ = primaryWS.PersistPromisor(ctx, promTree3)
	fbSizeCalls := 0
	prFallback := promisor.NewReaderWithSizeFetcher(
		primaryWS,
		promisor.FetcherFunc(func(context.Context, ...object.ID) error {
			return primaryWS.Persist(ctx, bPromFallback)
		}),
		promisor.SizeFetcherFunc(func(_ context.Context, ids ...object.ID) (map[object.ID]uint64, error) {
			fbSizeCalls++
			sz, _ := bPromFallback.Size(ctx)
			return map[object.ID]uint64{ids[0]: sz}, nil
		}),
	)
	dualComposite := &testStoreUnwrapperAndMembers{
		primary: fallbackStore,
		members: []object.Reader{fallbackStore, prFallback},
	}
	dcSizes, err := promisor.FetchSizes(ctx, dualComposite, bPromFallback.ID())
	if err != nil || fbSizeCalls != 1 || dcSizes[bPromFallback.ID()] == 0 {
		t.Fatalf("FetchSizes(dualComposite) = (%v, %v), calls=%d", dcSizes, err, fbSizeCalls)
	}
	if err := promisor.Prefetch(ctx, dualComposite, bPromFallback.ID()); err != nil {
		t.Fatalf("Prefetch(dualComposite): %v", err)
	}

	// Stacked uncomparable value-type decorators must not panic with runtime uncomparable interface equality.
	uncompInner := uncomparableHookDecorator{ReaderDecorator: object.ReaderDecorator{Base: dualComposite}, hook: func() {}}
	uncompOuter := uncomparableHookDecorator{ReaderDecorator: object.ReaderDecorator{Base: uncompInner}, hook: func() {}}
	if _, _, err := promisor.IsPromised(ctx, uncompOuter, bPromFallback.ID()); err != nil {
		t.Fatalf("IsPromised(uncompOuter): %v", err)
	}
	if _, err := promisor.FetchSizes(ctx, uncompOuter, bPromFallback.ID()); err != nil {
		t.Fatalf("FetchSizes(uncompOuter): %v", err)
	}
	if err := promisor.Prefetch(ctx, uncompOuter, bPromFallback.ID()); err != nil {
		t.Fatalf("Prefetch(uncompOuter): %v", err)
	}
}

type testCompositeFallbackReader struct {
	primary  object.Reader
	fallback *memPromisorBackingStore
}

func (c *testCompositeFallbackReader) Format() object.Format      { return object.SHA1 }
func (c *testCompositeFallbackReader) UnwrapStore() object.Reader { return c.primary }
func (c *testCompositeFallbackReader) Has(ctx context.Context, id object.ID) (bool, error) {
	if h, ok := object.UnwrapAs[object.Checker](c.primary); ok {
		if held, err := h.Has(ctx, id); err != nil || held {
			return held, err
		}
	}
	return c.fallback.Has(ctx, id)
}
func (c *testCompositeFallbackReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := c.primary.Object(ctx, id)
	if err == nil || errors.Is(err, promisor.ErrPromised) {
		return obj, err
	}
	return c.fallback.Object(ctx, id)
}

type uncomparableHookDecorator struct {
	object.ReaderDecorator
	hook func()
}

func (d uncomparableHookDecorator) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if d.hook != nil {
		d.hook()
	}
	return d.Base.Object(ctx, id)
}

type testStoreUnwrapperAndMembers struct {
	primary object.Reader
	members []object.Reader
}

func (c *testStoreUnwrapperAndMembers) Format() object.Format          { return object.SHA1 }
func (c *testStoreUnwrapperAndMembers) UnwrapStore() object.Reader     { return c.primary }
func (c *testStoreUnwrapperAndMembers) MemberReaders() []object.Reader { return c.members }
func (c *testStoreUnwrapperAndMembers) Has(ctx context.Context, id object.ID) (bool, error) {
	return (&testMemberUnionReader{format: object.SHA1, members: c.members}).Has(ctx, id)
}
func (c *testStoreUnwrapperAndMembers) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return (&testMemberUnionReader{format: object.SHA1, members: c.members}).Object(ctx, id)
}

type testMemberUnionReader struct {
	format  object.Format
	members []object.Reader
}

func (u *testMemberUnionReader) Format() object.Format          { return u.format }
func (u *testMemberUnionReader) MemberReaders() []object.Reader { return u.members }
func (u *testMemberUnionReader) Has(ctx context.Context, id object.ID) (bool, error) {
	for _, m := range u.members {
		if c, ok := object.UnwrapAs[object.Checker](m); ok {
			if held, err := c.Has(ctx, id); err != nil || held {
				return held, err
			}
		}
	}
	return false, nil
}
func (u *testMemberUnionReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	var firstNonMissing error
	for _, m := range u.members {
		obj, err := m.Object(ctx, id)
		if err == nil {
			return obj, nil
		}
		if !errors.Is(err, object.ErrNotFound) && firstNonMissing == nil {
			firstNonMissing = err
		}
	}
	if firstNonMissing != nil {
		return nil, firstNonMissing
	}
	return nil, &object.MissingObjectError{ID: id}
}

func TestPrefetchAndFetchSizesRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		backing := newMemPromisorBackingStore(object.SHA1)
		ws := promisor.WrapStore(backing)

		nBlobs := rapid.IntRange(1, 6).Draw(rt, "nBlobs")
		remote := make(map[object.ID]object.Object, nBlobs)
		var entries []object.Entry
		var allIDs []object.ID
		var wantFetch []object.ID
		for i := range nBlobs {
			payload := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(rt, "payload")
			payload = append(payload, byte(i+1))
			blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
			if err != nil {
				rt.Fatal(err)
			}
			remote[blob.ID()] = blob
			allIDs = append(allIDs, blob.ID())
			omit := rapid.Bool().Draw(rt, "omit")
			target := object.Object(blob)
			if omit {
				target, _ = object.NewLazyObject(blob.ID(), object.KindBlob, nil, backing)
				wantFetch = append(wantFetch, blob.ID())
			}
			ent, err := object.NewEntry(string(rune('a'+i)), object.ModeRegular, target)
			if err != nil {
				rt.Fatal(err)
			}
			entries = append(entries, ent)
		}
		tree, err := object.NewTree(ctx, object.SHA1, entries)
		if err != nil {
			rt.Fatal(err)
		}
		if err := ws.PersistPromisor(ctx, tree); err != nil {
			rt.Fatal(err)
		}

		fetchCalls := 0
		sizeCalls := 0
		r := promisor.NewReaderWithSizeFetcher(
			ws,
			promisor.FetcherFunc(func(ctx context.Context, ids ...object.ID) error {
				fetchCalls++
				for _, id := range ids {
					if err := ws.Persist(ctx, remote[id]); err != nil {
						return err
					}
				}
				return nil
			}),
			promisor.SizeFetcherFunc(func(ctx context.Context, ids ...object.ID) (map[object.ID]uint64, error) {
				sizeCalls++
				out := make(map[object.ID]uint64, len(ids))
				for _, id := range ids {
					sz, _ := remote[id].Size(ctx)
					out[id] = sz
				}
				return out, nil
			}),
		)

		sizes, err := promisor.FetchSizes(ctx, r, allIDs...)
		if err != nil {
			rt.Fatalf("FetchSizes: %v", err)
		}
		if fetchCalls != 0 {
			rt.Fatalf("FetchSizes invoked Fetcher %d times", fetchCalls)
		}
		wantCalls := 0
		if len(wantFetch) > 0 {
			wantCalls = 1
		}
		if sizeCalls != wantCalls {
			rt.Fatalf("sizeCalls = %d, want %d", sizeCalls, wantCalls)
		}
		for _, id := range allIDs {
			wantSz, _ := remote[id].Size(ctx)
			if sizes[id] != wantSz {
				rt.Fatalf("size[%s] = %d, want %d", id, sizes[id], wantSz)
			}
		}

		if err := promisor.Prefetch(ctx, r, allIDs...); err != nil {
			rt.Fatalf("Prefetch: %v", err)
		}
		if fetchCalls != wantCalls {
			rt.Fatalf("fetchCalls = %d, want %d", fetchCalls, wantCalls)
		}
	})
}
