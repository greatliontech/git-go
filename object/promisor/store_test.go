package promisor_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/stipulator/stipulate"
)

type stubPromisorReader struct {
	format   object.Format
	objs     map[object.ID]object.Object
	promised map[object.ID]object.ID
}

func (s *stubPromisorReader) Format() object.Format { return s.format }

func (s *stubPromisorReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if obj, ok := s.objs[id]; ok {
		return object.BindReader(obj, s), nil
	}
	if srcID, ok := s.promised[id]; ok {
		return nil, &promisor.PromisedError{ID: id, SourceID: srcID}
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (s *stubPromisorReader) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, false, err
	}
	srcID, ok := s.promised[id]
	return srcID, ok, nil
}
func (s *stubPromisorReader) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	var ids []object.ID
	for id := range s.objs {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	return ids, nil
}
func (s *stubPromisorReader) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	var ids []object.ID
	for id := range s.promised {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	return ids, nil
}

type plainReader struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func (r *plainReader) Format() object.Format { return r.format }
func (r *plainReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	obj, ok := r.objs[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func TestPromisorCodecReaderAndWalk(t *testing.T) {
	ctx := context.Background()
	id1, err := object.ParseID(object.SHA1, strings.Repeat("1", 40))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	id2, err := object.ParseID(object.SHA1, strings.Repeat("2", 40))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}

	promBytes, err := promisor.FormatFile(object.SHA1, []promisor.Ref{
		{ID: id1, RefName: "refs/heads/main"},
		{ID: id2, RefName: "refs/tags/v1.0"},
	})
	if err != nil {
		t.Fatalf("FormatPromisorFile: %v", err)
	}
	parsed := promisor.ParseFile(object.SHA1, append(promBytes, []byte("arbitrary comment\n")...))
	if len(parsed) != 2 || parsed[0].ID != id1 || parsed[0].RefName != "refs/heads/main" || parsed[1].ID != id2 {
		t.Fatalf("unexpected ParsePromisorFile result: %+v", parsed)
	}
	if _, err := promisor.FormatFile(object.SHA1, []promisor.Ref{{ID: id1, RefName: "bad\nref"}}); !errors.Is(err, promisor.ErrInvalidRef) {
		t.Fatalf("expected ErrInvalidPromisorRef for newline in refname, got %v", err)
	}

	// Build a commit chain c2 -> c1 where c1 is promised.
	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	e1, _ := object.NewEntry("a.txt", object.ModeRegular, blob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1})
	ident := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 1000}}
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c1\n"),
	})
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   []object.Commit{c1},
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c2\n"),
	})

	// Regression: NewPromisorReader over a plain object.Reader must NOT falsely advertise PromisorSource or PromisorChecker!
	plainWrapped := promisor.NewReader(&plainReader{format: object.SHA1}, nil)
	if _, ok := object.UnwrapAs[promisor.Source](plainWrapped); ok {
		t.Fatal("UnwrapAs[PromisorSource](NewPromisorReader(plainReader)) = true, want false")
	}
	if _, ok := object.UnwrapAs[promisor.Checker](plainWrapped); ok {
		t.Fatal("UnwrapAs[PromisorChecker](NewPromisorReader(plainReader)) = true, want false")
	}

	stub := &stubPromisorReader{
		format: object.SHA1,
		objs: map[object.ID]object.Object{
			blob.ID(): blob,
			tree.ID(): tree,
			c2.ID():   c2,
		},
		promised: map[object.ID]object.ID{
			c1.ID(): c2.ID(),
		},
	}

	// NewPromisorReader with nil Fetcher surfaces ErrPromised and unwraps PromisorSource + PromisorChecker via object.UnwrapAs.
	noFetchReader := promisor.NewReader(stub, nil)
	if ps, ok := object.UnwrapAs[promisor.Source](noFetchReader); !ok {
		t.Fatalf("expected NewPromisorReader over PromisorSource to unwrap PromisorSource")
	} else {
		promObjs, pErr := ps.PromisorObjects(ctx)
		if pErr != nil || len(promObjs) != 3 {
			t.Fatalf("PromisorObjects = (%v, %v), want 3 IDs", promObjs, pErr)
		}
		promIDs, iErr := ps.PromisedIDs(ctx)
		if iErr != nil || len(promIDs) != 1 || promIDs[0] != c1.ID() {
			t.Fatalf("PromisedIDs = (%v, %v), want [%s]", promIDs, iErr, c1.ID())
		}
	}
	if srcID, promised, err := promisor.IsPromised(ctx, noFetchReader, c1.ID()); err != nil || !promised || srcID != c2.ID() {
		t.Fatalf("IsPromised(c1) = (%v, %v, %v), want (%v, true, nil)", srcID, promised, err, c2.ID())
	}
	if _, err := noFetchReader.Object(ctx, c1.ID()); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("expected ErrPromised when fetch is nil, got %v", err)
	}

	// NewPromisorReader with FetcherFunc fetches c1 on demand.
	fetchedCount := 0
	fetchReader := promisor.NewReader(stub, promisor.FetcherFunc(func(ctx context.Context, ids ...object.ID) error {
		fetchedCount++
		for _, id := range ids {
			if id == c1.ID() {
				stub.objs[c1.ID()] = c1
				delete(stub.promised, c1.ID())
			}
		}
		return nil
	}))
	gotObj, err := fetchReader.Object(ctx, c1.ID())
	if err != nil || gotObj.ID() != c1.ID() || fetchedCount != 1 {
		t.Fatalf("NewPromisorReader fetch failed: obj=%v err=%v fetchedCount=%d", gotObj, err, fetchedCount)
	}

	// Regression: NewPromisorReader.Object wraps Fetcher errors with ErrFetchFailed and incomplete fetches with ErrIncompleteFetch+ErrPromised, and respects WithoutFetch.
	idUnfetched, _ := object.ParseID(object.SHA1, strings.Repeat("9", 40))
	stub.promised[idUnfetched] = c2.ID()
	boom := errors.New("network failure")
	errFetchReader := promisor.NewReader(stub, promisor.FetcherFunc(func(context.Context, ...object.ID) error {
		return boom
	}))
	if _, err := errFetchReader.Object(promisor.WithoutFetch(ctx), idUnfetched); !errors.Is(err, promisor.ErrPromised) || errors.Is(err, promisor.ErrFetchFailed) {
		t.Fatalf("WithoutFetch Object err = %v, want plain ErrPromised without invoking Fetcher", err)
	}
	if _, err := errFetchReader.Object(ctx, idUnfetched); !errors.Is(err, promisor.ErrFetchFailed) || !errors.Is(err, boom) {
		t.Fatalf("errFetchReader.Object = %v, want ErrFetchFailed wrapping boom", err)
	}
	noopFetchReader := promisor.NewReader(stub, promisor.FetcherFunc(func(context.Context, ...object.ID) error {
		return nil
	}))
	if _, err := noopFetchReader.Object(ctx, idUnfetched); !errors.Is(err, promisor.ErrIncompleteFetch) || !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("noopFetchReader.Object = %v, want ErrIncompleteFetch and ErrPromised", err)
	}

	// CollectDirectLinks & RecordPromisedLinks extract direct outgoing links from held promisor objects.
	c2Raw, err := object.ReadAll(ctx, c2)
	if err != nil {
		t.Fatalf("ReadAll(c2): %v", err)
	}
	direct := promisor.CollectDirectLinks(object.SHA1, object.KindCommit, c2Raw)
	if !slices.Contains(direct, tree.ID()) || !slices.Contains(direct, c1.ID()) {
		t.Fatalf("CollectDirectLinks(c2) = %v, want tree %s and parent %s", direct, tree.ID(), c1.ID())
	}
	promisedMap := make(map[object.ID]object.ID)
	promisor.RecordPromisedLinks(promisedMap, object.SHA1, c2.ID(), object.KindCommit, c2Raw)
	if promisedMap[c1.ID()] != c2.ID() || promisedMap[tree.ID()] != c2.ID() {
		t.Fatalf("RecordPromisedLinks = %v", promisedMap)
	}
}

type (
	configuredStubReader struct {
		plainReader
		configured bool
	}
	evidenceStubReader struct {
		plainReader
		evidence    string
		hasEvidence bool
		evidenceErr error
		sourceCalls int
	}
	mapperOnlyStubReader struct {
		plainReader
		promised map[object.ID]object.ID
		err      error
	}
	checkerOnlyStubReader struct {
		plainReader
	}
	ctxMemberErrReader struct {
		plainReader
		err error
	}
)

func (r *configuredStubReader) PromisorConfigured() bool { return r.configured }

func (r *evidenceStubReader) HasPromisorEvidence(ctx context.Context) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	return r.evidence, r.hasEvidence, r.evidenceErr
}
func (r *evidenceStubReader) PromisorObjects(context.Context) ([]object.ID, error) {
	r.sourceCalls++
	return nil, errors.New("unexpected PromisorObjects scan after HasPromisorEvidence")
}
func (r *evidenceStubReader) PromisedIDs(context.Context) ([]object.ID, error) {
	r.sourceCalls++
	return nil, errors.New("unexpected PromisedIDs scan after HasPromisorEvidence")
}

func (r *mapperOnlyStubReader) PromisedIDMap(ctx context.Context) (map[object.ID]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.promised, r.err
}

func (r *checkerOnlyStubReader) IsPromised(context.Context, object.ID) (object.ID, bool, error) {
	return object.ID{}, false, nil
}

func (r *ctxMemberErrReader) MemberReaders() []object.Reader { return nil }
func (r *ctxMemberErrReader) MemberReadersContext(ctx context.Context) ([]object.Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, r.err
}

func TestHasActivePromisor(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bitmap-walk-eligibility")
	ctx := context.Background()

	// 1. Nil context panics; cancelled context returns ctx.Err(); nil reader returns (false, nil).
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context")
			}
		}()
		_, _ = promisor.HasActivePromisor(nil, nil) //nolint:staticcheck // testing nil context panic
	}()

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if active, err := promisor.HasActivePromisor(cancelledCtx, &plainReader{format: object.SHA1}); !errors.Is(err, context.Canceled) || active {
		t.Fatalf("HasActivePromisor(cancelled) = (%v, %v), want (false, context.Canceled)", active, err)
	}
	if active, err := promisor.HasActivePromisor(ctx, nil); err != nil || active {
		t.Fatalf("HasActivePromisor(nil reader) = (%v, %v), want (false, nil)", active, err)
	}

	// 2. Plain reader and empty promisor-capable wrappers report false without invoking Fetcher/SizeFetcher.
	plain := &plainReader{format: object.SHA1}
	if active, err := promisor.HasActivePromisor(ctx, plain); err != nil || active {
		t.Fatalf("HasActivePromisor(plain) = (%v, %v), want (false, nil)", active, err)
	}
	emptyStub := &stubPromisorReader{format: object.SHA1}
	for _, r := range []object.Reader{
		emptyStub,
		promisor.NewClassifierReader(emptyStub),
		promisor.NewReader(emptyStub, nil),
		promisor.NewReader(emptyStub, promisor.FetcherFunc(nil)),
		promisor.WithSizeFetcher(emptyStub, nil),
		promisor.WithSizeFetcher(emptyStub, promisor.SizeFetcherFunc(nil)),
	} {
		if active, err := promisor.HasActivePromisor(ctx, r); err != nil || active {
			t.Fatalf("HasActivePromisor(%T) = (%v, %v), want (false, nil)", r, active, err)
		}
	}

	// 3. Non-nil Fetcher or SizeFetcher reports true without invoking remote callbacks.
	fetchInvoked := false
	withFetcher := promisor.NewReader(plain, promisor.FetcherFunc(func(context.Context, ...object.ID) error {
		fetchInvoked = true
		return nil
	}))
	if active, err := promisor.HasActivePromisor(ctx, withFetcher); err != nil || !active || fetchInvoked {
		t.Fatalf("HasActivePromisor(withFetcher) = (%v, %v, invoked=%v), want (true, nil, false)", active, err, fetchInvoked)
	}

	sizeInvoked := false
	withSize := promisor.WithSizeFetcher(plain, promisor.SizeFetcherFunc(func(context.Context, ...object.ID) (map[object.ID]uint64, error) {
		sizeInvoked = true
		return nil, nil
	}))
	if active, err := promisor.HasActivePromisor(ctx, withSize); err != nil || !active || sizeInvoked {
		t.Fatalf("HasActivePromisor(withSize) = (%v, %v, invoked=%v), want (true, nil, false)", active, err, sizeInvoked)
	}

	// 4. PromisorConfigured() == false vs true.
	if active, err := promisor.HasActivePromisor(ctx, &configuredStubReader{plainReader: *plain, configured: false}); err != nil || active {
		t.Fatalf("HasActivePromisor(configured=false) = (%v, %v), want (false, nil)", active, err)
	}
	if active, err := promisor.HasActivePromisor(ctx, &configuredStubReader{plainReader: *plain, configured: true}); err != nil || !active {
		t.Fatalf("HasActivePromisor(configured=true) = (%v, %v), want (true, nil)", active, err)
	}

	// 5. HasPromisorEvidence short-circuits without scanning PromisorObjects/PromisedIDs.
	evFalse := &evidenceStubReader{plainReader: *plain, hasEvidence: false}
	if active, err := promisor.HasActivePromisor(ctx, evFalse); err != nil || active || evFalse.sourceCalls != 0 {
		t.Fatalf("HasActivePromisor(ev=false) = (%v, %v, calls=%d), want (false, nil, 0)", active, err, evFalse.sourceCalls)
	}
	evTrue := &evidenceStubReader{plainReader: *plain, evidence: "pack-1.promisor", hasEvidence: true}
	if active, err := promisor.HasActivePromisor(ctx, evTrue); err != nil || !active || evTrue.sourceCalls != 0 {
		t.Fatalf("HasActivePromisor(ev=true) = (%v, %v, calls=%d), want (true, nil, 0)", active, err, evTrue.sourceCalls)
	}
	boom := errors.New("probe failed")
	evErr := &evidenceStubReader{plainReader: *plain, evidenceErr: boom}
	if _, err := promisor.HasActivePromisor(ctx, evErr); !errors.Is(err, boom) {
		t.Fatalf("HasActivePromisor(evErr) = %v, want boom", err)
	}

	// 6. PromisorSource with held promisor object vs promised ID vs mapper-only vs checker-only vs member error.
	idA, _ := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	idB, _ := object.ParseID(object.SHA1, strings.Repeat("b", 40))
	blobA, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("a"))
	withPromObj := &stubPromisorReader{format: object.SHA1, objs: map[object.ID]object.Object{idA: blobA}}
	if active, err := promisor.HasActivePromisor(ctx, withPromObj); err != nil || !active {
		t.Fatalf("HasActivePromisor(PromisorObjects>0) = (%v, %v), want (true, nil)", active, err)
	}
	withPromisedID := &stubPromisorReader{format: object.SHA1, promised: map[object.ID]object.ID{idB: idA}}
	if active, err := promisor.HasActivePromisor(ctx, withPromisedID); err != nil || !active {
		t.Fatalf("HasActivePromisor(PromisedIDs>0) = (%v, %v), want (true, nil)", active, err)
	}

	if active, err := promisor.HasActivePromisor(ctx, &mapperOnlyStubReader{plainReader: *plain}); err != nil || active {
		t.Fatalf("HasActivePromisor(mapper empty) = (%v, %v), want (false, nil)", active, err)
	}
	if active, err := promisor.HasActivePromisor(ctx, &mapperOnlyStubReader{plainReader: *plain, promised: map[object.ID]object.ID{idB: idA}}); err != nil || !active {
		t.Fatalf("HasActivePromisor(mapper non-empty) = (%v, %v), want (true, nil)", active, err)
	}
	if _, err := promisor.HasActivePromisor(ctx, &mapperOnlyStubReader{plainReader: *plain, err: boom}); !errors.Is(err, boom) {
		t.Fatalf("HasActivePromisor(mapper err) = %v, want boom", err)
	}
	if active, err := promisor.HasActivePromisor(ctx, &checkerOnlyStubReader{plainReader: *plain}); err != nil || !active {
		t.Fatalf("HasActivePromisor(checker-only) = (%v, %v), want (true, nil)", active, err)
	}
	if _, err := promisor.HasActivePromisor(ctx, &ctxMemberErrReader{plainReader: *plain, err: boom}); !errors.Is(err, boom) {
		t.Fatalf("HasActivePromisor(ctxMemberErrReader) = %v, want boom", err)
	}
}

func TestPromisorReaderStoredSizeHydrationAndWithoutFetch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	bPromised, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hydrated-blob"))
	bStillAbsent, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("never-persisted"))
	bFailFetch, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("fetch-boom"))

	// Non-StoredSizeReader base withholds StoredSizeReader on NewPromisorReader.
	noSz := promisor.NewReader(&stubPromisorReader{format: object.SHA1}, promisor.FetcherFunc(func(context.Context, ...object.ID) error {
		return nil
	}))
	if _, ok := object.UnwrapAs[object.StoredSizeReader](noSz); ok {
		t.Fatal("UnwrapAs[StoredSizeReader](noSz) = true, want false")
	}
	if _, err := object.StoredSize(ctx, noSz, bPromised.ID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("StoredSize(noSz) = %v, want ErrCapabilityUnavailable", err)
	}

	sizedBacking := &sizedMemPromisorStore{memPromisorBackingStore: newMemPromisorBackingStore(object.SHA1)}
	ws := promisor.WrapStore(sizedBacking)

	lazyProm, _ := object.NewLazyObject(bPromised.ID(), object.KindBlob, nil, sizedBacking)
	lazyAbsent, _ := object.NewLazyObject(bStillAbsent.ID(), object.KindBlob, nil, sizedBacking)
	lazyFail, _ := object.NewLazyObject(bFailFetch.ID(), object.KindBlob, nil, sizedBacking)
	e1, _ := object.NewEntry("a.txt", object.ModeRegular, lazyProm)
	e2, _ := object.NewEntry("b.txt", object.ModeRegular, lazyAbsent)
	e3, _ := object.NewEntry("c.txt", object.ModeRegular, lazyFail)
	promTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{e1, e2, e3})
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.PersistPromisor(ctx, promTree); err != nil {
		t.Fatal(err)
	}

	var fetched []object.ID
	fetchBoom := errors.New("network down")
	pr := promisor.NewReader(ws, promisor.FetcherFunc(func(fCtx context.Context, ids ...object.ID) error {
		fetched = append(fetched, ids...)
		for _, id := range ids {
			if id == bFailFetch.ID() {
				return fetchBoom
			}
			if id == bPromised.ID() {
				if err := ws.PersistPromisor(fCtx, bPromised); err != nil {
					return err
				}
			}
		}
		return nil
	}))

	if _, ok := object.UnwrapAs[object.StoredSizeReader](pr); !ok {
		t.Fatal("UnwrapAs[StoredSizeReader](pr) = false, want true")
	}

	// 1. WithoutFetch suppresses fetcher and surfaces *PromisedError.
	if _, err := object.StoredSize(promisor.WithoutFetch(ctx), pr, bPromised.ID()); !errors.Is(err, promisor.ErrPromised) || len(fetched) != 0 {
		t.Fatalf("StoredSize(WithoutFetch) = %v (fetched=%v), want ErrPromised with 0 fetches", err, fetched)
	}

	// 2. Normal context hydrates via Fetcher and returns StoredSize.
	sz, err := object.StoredSize(ctx, pr, bPromised.ID())
	wantSz := uint64(len("hydrated-blob")) + 16
	if err != nil || sz != wantSz || !slices.Equal(fetched, []object.ID{bPromised.ID()}) {
		t.Fatalf("StoredSize(hydrated) = (%d, %v, fetched=%v), want (%d, nil, [%s])", sz, err, fetched, wantSz, bPromised.ID())
	}

	// 3. Fetch failure wraps *FetchError.
	_, err = object.StoredSize(ctx, pr, bFailFetch.ID())
	var fe *promisor.FetchError
	if !errors.Is(err, promisor.ErrFetchFailed) || !errors.As(err, &fe) || !errors.Is(err, fetchBoom) {
		t.Fatalf("StoredSize(fetchFailure) = %v, want *FetchError wrapping fetchBoom", err)
	}

	// 4. Fetch returning nil without hydrating object returns *IncompleteFetchError.
	_, err = object.StoredSize(ctx, pr, bStillAbsent.ID())
	var inc *promisor.IncompleteFetchError
	if !errors.Is(err, promisor.ErrIncompleteFetch) || !errors.As(err, &inc) || inc.SourceID != promTree.ID() {
		t.Fatalf("StoredSize(incompleteFetch) = %v, want *IncompleteFetchError from %s", err, promTree.ID())
	}
}
