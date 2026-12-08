package repository_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
)

type replaceOneReader struct {
	object.ReaderDecorator
	target      object.ID
	replacement object.Object
}

func (r replaceOneReader) Format() object.Format {
	if f, ok := r.Base.(object.Formatter); ok {
		return f.Format()
	}
	return object.SHA1
}

func (r replaceOneReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if id == r.target {
		return r.replacement, nil
	}
	return r.Base.Object(ctx, id)
}

type rejectSubstrValidator struct {
	forbidden string
}

func (v rejectSubstrValidator) ValidateObject(ctx context.Context, obj object.Object) error {
	data, err := object.ReadAll(ctx, obj)
	if err != nil {
		return err
	}
	if len(v.forbidden) > 0 && slices.Contains(
		[]bool{containsBytes(data, []byte(v.forbidden))},
		true,
	) {
		return &object.InvalidObjectError{
			ID:     obj.ID(),
			Check:  "custom",
			Detail: "forbidden payload",
		}
	}
	return nil
}

func containsBytes(haystack, needle []byte) bool {
	if len(needle) == 0 {
		return true
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if slices.Equal(haystack[i:i+len(needle)], needle) {
			return true
		}
	}
	return false
}

func TestRepositoryObjectsDecoratorsAdmissionAndCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-admission",
		"REQ-repository-admission-default",
		"REQ-repository-reads",
		"REQ-repository-writes-through",
		"REQ-repository-fetch-on-miss",
	)

	ctx := context.Background()
	baseMem := newMemObjStore(object.SHA1)
	promBase := promisor.WrapStore(baseMem)
	refs, _, _ := newMemRefStoreWithLog(object.SHA1)

	origBlob := mustPersistBlob(ctx, baseMem, object.SHA1, "original")
	replBlob := mustPersistBlob(ctx, baseMem, object.SHA1, "replacement")

	// Prepare a promised blob referenced by a promisor tree whose blob is deleted locally.
	missingPromisedBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hydrated-on-miss"))
	if err != nil {
		t.Fatal(err)
	}
	entry, err := object.NewEntry("lazy.txt", object.ModeRegular, missingPromisedBlob)
	if err != nil {
		t.Fatal(err)
	}
	promTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	if err != nil {
		t.Fatal(err)
	}
	if err := promBase.PersistPromisor(ctx, promTree); err != nil {
		t.Fatal(err)
	}
	if err := baseMem.Delete(ctx, missingPromisedBlob.ID()); err != nil {
		t.Fatal(err)
	}

	var fetched []object.ID
	var sized []object.ID
	fetcher := promisor.FetcherFunc(func(fCtx context.Context, ids ...object.ID) error {
		fetched = append(fetched, ids...)
		for _, id := range ids {
			if id == missingPromisedBlob.ID() {
				if err := promBase.PersistPromisor(fCtx, missingPromisedBlob); err != nil {
					return err
				}
			}
		}
		return nil
	})
	sizeFetcher := promisor.SizeFetcherFunc(func(_ context.Context, ids ...object.ID) (map[object.ID]uint64, error) {
		sized = append(sized, ids...)
		out := make(map[object.ID]uint64, len(ids))
		for _, id := range ids {
			out[id] = 16
		}
		return out, nil
	})

	repo, err := repository.New(promBase, refs, repository.Options{
		Object: repository.ObjectOptions{
			Validator: rejectSubstrValidator{forbidden: "FORBIDDEN"},
			WrapReader: func(r object.Reader) object.Reader {
				return replaceOneReader{
					ReaderDecorator: object.ReaderDecorator{Base: r},
					target:          origBlob.ID(),
					replacement:     replBlob,
				}
			},
			PromisorFetcher:     fetcher,
			PromisorSizeFetcher: sizeFetcher,
		},
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}

	// 1. Objects() applies WrapReader replacement while RawObjects() reads unwrapped store.
	gotDecorated, err := repo.Objects().Object(ctx, origBlob.ID())
	if err != nil {
		t.Fatal(err)
	}
	decBytes, _ := object.ReadAll(ctx, gotDecorated)
	if string(decBytes) != "replacement" {
		t.Fatalf("Objects().Object(orig) = %q, want replacement", decBytes)
	}
	gotRaw, err := repo.RawObjects().Object(ctx, origBlob.ID())
	if err != nil {
		t.Fatal(err)
	}
	rawBytes, _ := object.ReadAll(ctx, gotRaw)
	if string(rawBytes) != "original" {
		t.Fatalf("RawObjects().Object(orig) = %q, want original", rawBytes)
	}

	// 2. RawObjects() does NOT fetch promised absences on miss; Objects() fetches on miss!
	if _, err := repo.RawObjects().Object(ctx, missingPromisedBlob.ID()); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("RawObjects().Object(promised) = %v, want promisor.ErrPromised", err)
	}
	if len(fetched) != 0 {
		t.Fatalf("RawObjects() triggered promisor fetch: %v", fetched)
	}

	// SizeFetcher capability is preserved on Objects() via UnwrapAs.
	sf, hasSF := object.UnwrapAs[promisor.SizeFetcher](repo.Objects())
	if !hasSF {
		t.Fatalf("expected promisor.SizeFetcher via object.UnwrapAs on repo.Objects()")
	}
	if sizes, err := sf.FetchSizes(ctx, missingPromisedBlob.ID()); err != nil || sizes[missingPromisedBlob.ID()] != 16 || len(sized) != 1 {
		t.Fatalf("SizeFetcher on Objects() = (%v, %v)", sizes, err)
	}

	gotHydrated, err := repo.Objects().Object(ctx, missingPromisedBlob.ID())
	if err != nil {
		t.Fatalf("Objects().Object(promised) hydration failed: %v", err)
	}
	hydBytes, _ := object.ReadAll(ctx, gotHydrated)
	if string(hydBytes) != "hydrated-on-miss" || len(fetched) != 1 {
		t.Fatalf("unexpected hydrated result %q (fetched=%v)", hydBytes, fetched)
	}

	// 3. Validator enforced on Persist (both Objects() and RawObjects()), bound unpersisted subgraphs, AND PersistPromisor!
	badBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("contains FORBIDDEN token"))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, badBlob); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("Objects().Persist(badBlob) = %v, want ErrInvalidObject", err)
	}
	if err := repo.RawObjects().Persist(ctx, badBlob); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("RawObjects().Persist(badBlob) = %v, want ErrInvalidObject", err)
	}
	if held, _ := baseMem.Has(ctx, badBlob.ID()); held {
		t.Fatalf("rejected badBlob was persisted into base store")
	}

	// Unpersisted child inside a Commit subgraph is also validated before Persist!
	badEntry, _ := object.NewEntry("bad.txt", object.ModeRegular, badBlob)
	badTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{badEntry})
	badCommit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      badTree,
		Author:    sampleIdent(100),
		Committer: sampleIdent(100),
		Message:   object.NewStringContent("clean commit message\n"),
	})
	if err := repo.Objects().Persist(ctx, badCommit); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("Objects().Persist(commit with bad child blob) = %v, want ErrInvalidObject", err)
	}

	// Optional capabilities (object.Deleter, promisor.Persister, promisor.Checker) preserved via object.UnwrapAs!
	ps, ok := object.UnwrapAs[promisor.Persister](repo.Objects())
	if !ok {
		t.Fatalf("expected promisor.Persister via object.UnwrapAs")
	}
	if err := ps.PersistPromisor(ctx, badBlob); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("PersistPromisor(badBlob) bypassed Validator: %v", err)
	}
	if _, ok := object.UnwrapAs[promisor.Checker](repo.Objects()); !ok {
		t.Fatalf("expected promisor.Checker via object.UnwrapAs")
	}
	del, ok := object.UnwrapAs[object.Deleter](repo.Objects())
	if !ok {
		t.Fatalf("expected object.Deleter via object.UnwrapAs")
	}
	if err := del.Delete(ctx, origBlob.ID()); err != nil {
		t.Fatalf("Delete via UnwrapAs: %v", err)
	}
	if held, _ := repo.Objects().Has(ctx, origBlob.ID()); held {
		t.Fatalf("deleted object still held")
	}
}

type countingValidator struct {
	count     *atomic.Int32
	forbidden string
}

func (v countingValidator) ValidateObject(ctx context.Context, obj object.Object) error {
	if v.count != nil {
		v.count.Add(1)
	}
	return rejectSubstrValidator{forbidden: v.forbidden}.ValidateObject(ctx, obj)
}

func TestIngestPackWithWrapReaderReplacementShallowAndPackPublisherCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-repository-admission-translation")
	ctx := context.Background()

	baseStore := newMemShallowPackObjStore(object.SHA1)
	refs, _, _ := newMemRefStoreWithLog(object.SHA1)

	origBlob := mustPersistBlob(ctx, baseStore, object.SHA1, "held-original")
	replBlob := mustPersistBlob(ctx, baseStore, object.SHA1, "wrapped-replacement")
	boundaryID := sampleID(object.SHA1, 0x55)

	var valCalls atomic.Int32
	var persistFetchCalls atomic.Int32
	repo, err := repository.New(baseStore, refs, repository.Options{
		Object: repository.ObjectOptions{
			Validator: countingValidator{count: &valCalls, forbidden: "BAD_OBJ"},
			WrapReader: func(r object.Reader) object.Reader {
				withReplace := replaceOneReader{
					ReaderDecorator: object.ReaderDecorator{Base: r},
					target:          origBlob.ID(),
					replacement:     replBlob,
				}
				return shallow.WithBoundaries(withReplace, []object.ID{boundaryID})
			},
			PromisorFetcher: promisor.FetcherFunc(func(_ context.Context, _ ...object.ID) error {
				persistFetchCalls.Add(1)
				return nil
			}),
		},
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}

	// 1. IngestPack uses raw baseObjs as Store: already-held origBlob rewritten by WrapReader
	//    does NOT cause false IDCollisionError, and Object.Validator runs once per pack entry!
	srcMem := newMemObjStore(object.SHA1)
	_ = mustPersistBlob(ctx, srcMem, object.SHA1, "held-original")
	freshBlob := mustPersistBlob(ctx, srcMem, object.SHA1, "fresh-pack-blob")
	packBytes, packIdx, packChecksum := mustBuildIndexedPack(ctx, srcMem, origBlob.ID(), freshBlob.ID())

	valCalls.Store(0)
	var extraPolicyCalls atomic.Int32
	ingRes, err := repo.IngestPack(ctx, bytes.NewReader(packBytes), repository.PackIngestOptions{
		Policy: countingValidator{count: &extraPolicyCalls},
	})
	if err != nil {
		t.Fatalf("IngestPack with WrapReader replacement failed: %v", err)
	}
	if len(ingRes.Entries) != 2 {
		t.Fatalf("IngestPack entries = %d, want 2", len(ingRes.Entries))
	}
	if got := valCalls.Load(); got != 2 {
		t.Fatalf("Object.Validator calls during 2-entry IngestPack = %d, want 2 (once per entry)", got)
	}
	if got := extraPolicyCalls.Load(); got != 2 {
		t.Fatalf("PackIngestOptions.Policy calls = %d, want 2", got)
	}

	// 2. WrapReader read capability (ShallowSource) is exposed on Objects(), NOT RawObjects().
	ssRead, ok := object.UnwrapAs[shallow.Source](repo.Objects())
	if !ok {
		t.Fatal("expected shallow.Source via UnwrapAs on repo.Objects()")
	}
	gotBoundary, err := ssRead.ShallowBoundary(ctx)
	if err != nil || !slices.Equal(gotBoundary, []object.ID{boundaryID}) {
		t.Fatalf("Objects() ShallowBoundary = (%v, %v), want [%s]", gotBoundary, err, boundaryID)
	}
	rawSS, ok := object.UnwrapAs[shallow.Source](repo.RawObjects())
	if !ok {
		t.Fatal("expected base shallow.Store to satisfy ShallowSource on RawObjects()")
	}
	if rawB, err := rawSS.ShallowBoundary(ctx); err != nil || len(rawB) != 0 {
		t.Fatalf("RawObjects() leaked WrapReader ShallowSource: (%v, %v)", rawB, err)
	}

	// 3. UnwrapAs[shallow.Store] enforces Object.Validator on BOTH opts.Objects and opts.Persist!
	ssWrite, ok := object.UnwrapAs[shallow.Store](repo.Objects())
	if !ok {
		t.Fatal("expected shallow.Store via UnwrapAs on repo.Objects()")
	}
	badObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("BAD_OBJ payload"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ssWrite.ChangeShallow(ctx, shallow.ChangeOptions{
		Replacement: []object.ID{boundaryID},
		Objects:     []object.Object{badObj},
	}); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("ChangeShallow(Objects=badObj) = %v, want ErrInvalidObject", err)
	}
	if _, err := ssWrite.ChangeShallow(ctx, shallow.ChangeOptions{
		Replacement: []object.ID{boundaryID},
		Persist: func(pCtx context.Context, dst object.Persister) error {
			return dst.Persist(pCtx, badObj)
		},
	}); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("ChangeShallow(Persist=badObj) = %v, want ErrInvalidObject", err)
	}
	goodShallowBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("good-shallow-blob"))
	if _, err := ssWrite.ChangeShallow(ctx, shallow.ChangeOptions{
		Replacement: []object.ID{boundaryID},
		Persist: func(pCtx context.Context, dst object.Persister) error {
			return dst.Persist(pCtx, goodShallowBlob)
		},
	}); err != nil {
		t.Fatalf("ChangeShallow(good) failed: %v", err)
	}

	// 4. UnwrapAs[pack.IndexedPackPublisher] validates packBytes before publishing!
	pub, ok := object.UnwrapAs[pack.IndexedPackPublisher](repo.Objects())
	if !ok {
		t.Fatal("expected pack.IndexedPackPublisher via UnwrapAs on repo.Objects()")
	}
	badPackObj := mustPersistBlob(ctx, srcMem, object.SHA1, "contains BAD_OBJ")
	badPackBytes, badPackIdx, badPackChecksum := mustBuildIndexedPack(ctx, srcMem, badPackObj.ID())
	if _, err := pub.PublishPack(ctx, badPackBytes, badPackIdx, badPackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("PublishPack(badPack) = %v, want ErrInvalidObject", err)
	}
	if held, _ := baseStore.Has(ctx, badPackObj.ID()); held {
		t.Fatal("rejected pack object was persisted")
	}
	if packName, err := pub.PublishPack(ctx, packBytes, packIdx, packChecksum, pack.DefaultPublishOptions()); err != nil || packName == "" {
		t.Fatalf("PublishPack(goodPack) = (%q, %v)", packName, err)
	}

	// 5. Persist with a lazy unheld child stub bound to repo.Objects() does NOT trigger PromisorFetcher!
	unheldParentID := sampleID(object.SHA1, 0x99)
	lazyParentObj, err := object.NewLazyObject(unheldParentID, object.KindCommit, nil, repo.Objects())
	if err != nil {
		t.Fatal(err)
	}
	emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	childCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Parents:   []object.Commit{lazyParentObj.(object.Commit)},
		Author:    sampleIdent(500),
		Committer: sampleIdent(500),
		Message:   object.NewStringContent("commit over lazy unheld parent\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	persistFetchCalls.Store(0)
	if err := repo.Objects().Persist(ctx, childCommit); err != nil {
		t.Fatalf("Persist(childCommit with lazy unheld parent) failed: %v", err)
	}
	if got := persistFetchCalls.Load(); got != 0 {
		t.Fatalf("Persist triggered %d PromisorFetcher calls on lazy unheld child stub, want 0", got)
	}

	// ChangeShallow also suppresses PromisorFetcher on unheld lazy child stubs,
	// blocks raw concrete/combined write unwraps, and exposes ValidatorOf!
	if object.ValidatorOf(repo.Objects()) == nil || object.ValidatorOf(repo.RawObjects()) == nil {
		t.Fatal("expected non-nil object.ValidatorOf on repo.Objects() and repo.RawObjects()")
	}
	if _, ok := object.UnwrapAs[*memShallowPackObjStore](repo.Objects()); ok {
		t.Fatal("UnwrapAs[*memShallowPackObjStore](repo.Objects()) must be blocked when Object.Validator is set")
	}
	if _, ok := object.UnwrapAs[*memShallowPackObjStore](repo.RawObjects()); ok {
		t.Fatal("UnwrapAs[*memShallowPackObjStore](repo.RawObjects()) must be blocked when Object.Validator is set")
	}
	if _, ok := object.UnwrapAs[interface {
		object.Store
		shallow.Store
	}](repo.Objects()); ok {
		t.Fatal("combined unvalidated write interface unwrap must be blocked on repo.Objects()")
	}
	childCommit2, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Parents:   []object.Commit{lazyParentObj.(object.Commit)},
		Author:    sampleIdent(501),
		Committer: sampleIdent(501),
		Message:   object.NewStringContent("shallow commit over lazy unheld parent\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	persistFetchCalls.Store(0)
	if _, err := ssWrite.ChangeShallow(ctx, shallow.ChangeOptions{
		Replacement: []object.ID{childCommit2.ID()},
		Objects:     []object.Object{childCommit2},
	}); err != nil {
		t.Fatalf("ChangeShallow(childCommit2 with lazy unheld parent) failed: %v", err)
	}
	if got := persistFetchCalls.Load(); got != 0 {
		t.Fatalf("ChangeShallow triggered %d PromisorFetcher calls on lazy unheld child stub, want 0", got)
	}

	// 6. ChangeShallow pre-cancel format/null checks & PublishPack packChecksum format checks!
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ssWrite.ChangeShallow(cancelledCtx, shallow.ChangeOptions{
		Replacement: []object.ID{sampleID(object.SHA256, 0x44)},
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ChangeShallow(cancelled wrong-format Replacement) = %v, want ErrFormatMismatch", err)
	}
	if _, err := ssWrite.ChangeShallow(cancelledCtx, shallow.ChangeOptions{
		Replacement: []object.ID{object.ID{}},
	}); !errors.Is(err, shallow.ErrInvalidChange) {
		t.Fatalf("ChangeShallow(cancelled unset Replacement) = %v, want ErrInvalidShallowChange", err)
	}
	if _, err := pub.PublishPack(ctx, packBytes, packIdx, sampleID(object.SHA256, 0x33), pack.DefaultPublishOptions()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("PublishPack(wrong-format packChecksum) = %v, want ErrFormatMismatch", err)
	}

	// 7. Non-comparable and mixed comparable/uncomparable object.Store / Reader wrappers never panic in sameObjectReader!
	nonCompBase := nonComparableObjStoreWrapper{
		Store: newMemObjStore(object.SHA1),
		inner: shallow.WithBoundaries(newMemObjStore(object.SHA1), []object.ID{boundaryID}),
		extra: []int{1, 2, 3},
	}
	repoNonComp, err := repository.New(nonCompBase, refs, repository.Options{})
	if err != nil {
		t.Fatalf("New(nonComparableObjStoreWrapper): %v", err)
	}
	if rawCaps, ok := repoNonComp.RawObjects().(object.GuardedCapabilityInterceptor); ok && len(rawCaps.GuardedInterceptedCapabilities()) != 0 {
		t.Fatalf("RawObjects() walked reader chain on non-comparable base store: %v", rawCaps.GuardedInterceptedCapabilities())
	}

	dynBaseUncomp := dynObjStoreWrapper{Store: newMemObjStore(object.SHA1), v: []string{"uncomp"}}
	repoMix1, err := repository.New(dynBaseUncomp, refs, repository.Options{
		Object: repository.ObjectOptions{
			WrapReader: func(r object.Reader) object.Reader {
				return dynObjStoreWrapper{
					Store: dynBaseUncomp.Store,
					inner: r,
					caps:  []any{shallow.WithBoundaries(r, []object.ID{boundaryID})},
					v:     "ok",
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("New(dynBaseUncomp with comparable reader wrapper): %v", err)
	}
	if ci, ok := repoMix1.Objects().(object.GuardedCapabilityInterceptor); !ok || len(ci.GuardedInterceptedCapabilities()) == 0 {
		t.Fatalf("expected GuardedInterceptedCapabilities on repoMix1.Objects() without panic")
	}

	dynBaseComp := dynObjStoreWrapper{Store: newMemObjStore(object.SHA1), v: "ok"}
	repoMix2, err := repository.New(dynBaseComp, refs, repository.Options{
		Object: repository.ObjectOptions{
			WrapReader: func(r object.Reader) object.Reader {
				return dynObjStoreWrapper{
					Store: dynBaseComp.Store,
					inner: r,
					caps:  []any{shallow.WithBoundaries(r, []object.ID{boundaryID})},
					v:     []string{"uncomp"},
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("New(dynBaseComp with uncomparable reader wrapper): %v", err)
	}
	if ci, ok := repoMix2.Objects().(object.GuardedCapabilityInterceptor); !ok || len(ci.GuardedInterceptedCapabilities()) == 0 {
		t.Fatalf("expected GuardedInterceptedCapabilities on repoMix2.Objects() without panic")
	}
	repoMix3, err := repository.New(dynBaseUncomp, refs, repository.Options{
		Object: repository.ObjectOptions{
			WrapReader: func(r object.Reader) object.Reader {
				return dynObjStoreWrapper{
					Store: dynBaseUncomp.Store,
					inner: r,
					caps:  []any{shallow.WithBoundaries(r, []object.ID{boundaryID})},
					v:     []string{"other-uncomp"},
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("New(dynBaseUncomp with uncomparable reader wrapper): %v", err)
	}
	if ci, ok := repoMix3.Objects().(object.GuardedCapabilityInterceptor); !ok || len(ci.GuardedInterceptedCapabilities()) == 0 {
		t.Fatalf("expected GuardedInterceptedCapabilities on repoMix3.Objects() without panic")
	}
}

type nonComparableObjStoreWrapper struct {
	object.Store
	inner object.Reader
	extra []int
}

func (w nonComparableObjStoreWrapper) UnwrapStore() object.Reader { return w.inner }

type dynObjStoreWrapper struct {
	object.Store
	inner object.Reader
	caps  []any
	v     any
}

func (w dynObjStoreWrapper) UnwrapStore() object.Reader     { return w.inner }
func (w dynObjStoreWrapper) InterceptedCapabilities() []any { return w.caps }

type accelBaseStore struct {
	object.Store
}

func (*accelBaseStore) CommitterTime(context.Context, object.ID) (int64, bool, error) {
	return 100, true, nil
}

func (*accelBaseStore) CommitGeneration(context.Context, object.ID) (uint32, uint64, bool, error) {
	return 1, 100, true, nil
}

func (*accelBaseStore) MayContainChangedPath(context.Context, object.ID, string) (bool, error) {
	return true, nil
}

func (*accelBaseStore) AccelerateObjectWalk(context.Context, revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
	return revision.ObjectAccelerationPlan{}, false, nil
}

func (*accelBaseStore) ReadStoredEntry(context.Context, object.ID) (pack.StoredEntry, bool, error) {
	return pack.StoredEntry{}, false, nil
}

func (*accelBaseStore) StoredSize(context.Context, object.ID) (uint64, error) {
	return 42, nil
}

func (*accelBaseStore) CustomReadTag() string { return "ok" }

type activeReplaceWrapper struct {
	object.ReaderDecorator
	active bool
}

func (w activeReplaceWrapper) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return w.Base.Object(ctx, id)
}

func (w activeReplaceWrapper) HasActiveReplacements() bool { return w.active }

type customReadTagCap interface {
	CustomReadTag() string
}

type generationOnlyCap interface {
	CommitGeneration(context.Context, object.ID) (uint32, uint64, bool, error)
}

func TestObjectsCapabilityRestrictionsWithActiveReplacements(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-repository-reads")

	base := &accelBaseStore{Store: newMemObjStore(object.SHA1)}
	refs, _, _ := newMemRefStoreWithLog(object.SHA1)

	repoInactive, err := repository.New(base, refs, repository.Options{
		Object: repository.ObjectOptions{
			WrapReader: func(r object.Reader) object.Reader {
				return activeReplaceWrapper{ReaderDecorator: object.ReaderDecorator{Base: r}, active: false}
			},
		},
	})
	if err != nil {
		t.Fatalf("New(inactive replacements): %v", err)
	}
	if _, ok := object.UnwrapAs[*accelBaseStore](repoInactive.Objects()); !ok {
		t.Fatal("expected *accelBaseStore unwrap when replacements are inactive")
	}
	if _, ok := object.UnwrapAs[revision.GraphAccelerator](repoInactive.Objects()); !ok {
		t.Fatal("expected GraphAccelerator unwrap when replacements are inactive")
	}
	if _, ok := object.UnwrapAs[revision.ObjectReachabilityAccelerator](repoInactive.Objects()); !ok {
		t.Fatal("expected ObjectReachabilityAccelerator unwrap when replacements are inactive")
	}
	if _, ok := object.UnwrapAs[pack.StoredEntrySource](repoInactive.Objects()); !ok {
		t.Fatal("expected StoredEntrySource unwrap when replacements are inactive")
	}
	if _, ok := object.UnwrapAs[object.StoredSizeReader](repoInactive.Objects()); !ok {
		t.Fatal("expected StoredSizeReader unwrap when replacements are inactive")
	}
	if _, ok := object.UnwrapAs[generationOnlyCap](repoInactive.Objects()); !ok {
		t.Fatal("expected single-method GraphAccelerator sub-interface unwrap when replacements are inactive")
	}

	repoActive, err := repository.New(base, refs, repository.Options{
		Object: repository.ObjectOptions{
			WrapReader: func(r object.Reader) object.Reader {
				return activeReplaceWrapper{ReaderDecorator: object.ReaderDecorator{Base: r}, active: true}
			},
		},
	})
	if err != nil {
		t.Fatalf("New(active replacements): %v", err)
	}
	if _, ok := object.UnwrapAs[*accelBaseStore](repoActive.Objects()); ok {
		t.Fatal("concrete *accelBaseStore must not unwrap when replacements are active")
	}
	if _, ok := object.UnwrapAs[revision.GraphAccelerator](repoActive.Objects()); ok {
		t.Fatal("GraphAccelerator must not unwrap when replacements are active")
	}
	if _, ok := object.UnwrapAs[revision.ObjectReachabilityAccelerator](repoActive.Objects()); ok {
		t.Fatal("ObjectReachabilityAccelerator must not unwrap when replacements are active")
	}
	if _, ok := object.UnwrapAs[pack.StoredEntrySource](repoActive.Objects()); ok {
		t.Fatal("StoredEntrySource must not unwrap when replacements are active")
	}
	if _, ok := object.UnwrapAs[object.StoredSizeReader](repoActive.Objects()); ok {
		t.Fatal("unintercepted StoredSizeReader must not unwrap when replacements are active")
	}
	if _, ok := object.UnwrapAs[generationOnlyCap](repoActive.Objects()); ok {
		t.Fatal("single-method GraphAccelerator sub-interface must not unwrap when replacements are active")
	}
	if tag, ok := object.UnwrapAs[customReadTagCap](repoActive.Objects()); !ok || tag.CustomReadTag() != "ok" {
		t.Fatalf("unrelated read capability must still unwrap when replacements are active, got (%v, %v)", tag, ok)
	}
	if _, ok := object.UnwrapAs[object.Formatter](repoActive.Objects()); !ok {
		t.Fatal("object.Formatter must remain reachable when replacements are active")
	}
	if cr, ok := repoActive.Objects().(object.CapabilityRestrictor); !ok || cr.CapabilityRestrictions()&object.RestrictAccelerators == 0 {
		t.Fatal("CapabilityRestrictions() must include RestrictAccelerators when replacements are active")
	}
	if _, ok := object.UnwrapAs[revision.GraphAccelerator](repoActive.RawObjects()); !ok {
		t.Fatal("RawObjects() must retain underlying GraphAccelerator even when Objects() has active replacements")
	}

	defObj := repository.DefaultObjectOptions()
	if defObj.Validator != nil || defObj.WrapReader != nil || defObj.PromisorFetcher != nil || defObj.PromisorSizeFetcher != nil {
		t.Fatalf("DefaultObjectOptions() = %+v, want zero options", defObj)
	}
	defIng := repository.DefaultPackIngestOptions()
	if defIng != (repository.PackIngestOptions{}) {
		t.Fatalf("DefaultPackIngestOptions() = %+v, want zero options", defIng)
	}
}

type wrapReaderEntryAndTagDecorator struct {
	object.Reader
}

func (d *wrapReaderEntryAndTagDecorator) UnwrapStore() object.Reader { return d.Reader }

func (*wrapReaderEntryAndTagDecorator) ReadStoredEntry(context.Context, object.ID) (pack.StoredEntry, bool, error) {
	return pack.StoredEntry{}, false, nil
}

func (d *wrapReaderEntryAndTagDecorator) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	obj, err := d.Reader.Object(ctx, id)
	if err != nil {
		return 0, err
	}
	return obj.Size(ctx)
}

func (*wrapReaderEntryAndTagDecorator) CustomReadTag() string { return "inner-wrap" }

type activeReplaceStore struct {
	*accelBaseStore
}

func (*activeReplaceStore) HasActiveReplacements() bool { return true }

func TestObjectsWithholdWrapReaderAcceleratorsUnderActiveReplaceReader(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-repository-reads")

	ctx := context.Background()
	plainBase := newMemObjStore(object.SHA1)
	origBlob := mustPersistBlob(ctx, plainBase, object.SHA1, "orig")
	replBlob := mustPersistBlob(ctx, plainBase, object.SHA1, "replacement-longer")
	refs, _, _ := newMemRefStoreWithLog(object.SHA1)

	activeMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: origBlob.ID(),
		TargetID:   replBlob.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	boundaryID := sampleID(object.SHA1, 0x77)

	repo, err := repository.New(plainBase, refs, repository.Options{
		Object: repository.ObjectOptions{
			WrapReader: func(r object.Reader) object.Reader {
				inner := &wrapReaderEntryAndTagDecorator{Reader: r}
				withShallow := shallow.WithBoundaries(inner, []object.ID{boundaryID})
				bmReader, bErr := bitmap.WrapReader(
					withShallow,
					bitmap.SourceFunc(func(context.Context) (*bitmap.Family, error) { return nil, nil }),
					bitmap.DefaultReaderOptions(),
				)
				if bErr != nil {
					t.Fatalf("bitmap.WrapReader: %v", bErr)
				}
				cgReader, cErr := commitgraph.WrapReader(
					bmReader,
					commitgraph.SourceFunc(func(context.Context) (commitgraph.Graph, error) { return nil, nil }),
					commitgraph.DefaultReaderOptions(),
				)
				if cErr != nil {
					t.Fatalf("commitgraph.WrapReader: %v", cErr)
				}
				return replace.MustNewReader(cgReader, activeMap)
			},
		},
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}

	if _, ok := object.UnwrapAs[revision.GraphAccelerator](repo.Objects()); ok {
		t.Fatal("GraphAccelerator inside WrapReader must not unwrap under active replace.Reader")
	}
	if _, ok := object.UnwrapAs[generationOnlyCap](repo.Objects()); ok {
		t.Fatal("single-method GraphAccelerator sub-interface inside WrapReader must not unwrap under active replace.Reader")
	}
	if _, ok := object.UnwrapAs[revision.ObjectReachabilityAccelerator](repo.Objects()); ok {
		t.Fatal("ObjectReachabilityAccelerator inside WrapReader must not unwrap under active replace.Reader")
	}
	if _, ok := object.UnwrapAs[revision.PreWalkObjectAccelerator](repo.Objects()); ok {
		t.Fatal("PreWalkObjectAccelerator inside WrapReader must not unwrap under active replace.Reader")
	}
	if _, ok := object.UnwrapAs[bitmap.ReachabilityProvider](repo.Objects()); ok {
		t.Fatal("bitmap.ReachabilityProvider inside WrapReader must not unwrap under active replace.Reader")
	}
	if _, ok := object.UnwrapAs[pack.StoredEntrySource](repo.Objects()); ok {
		t.Fatal("StoredEntrySource inside WrapReader must not unwrap under active replace.Reader")
	}
	if _, ok := object.UnwrapAs[*commitgraph.Reader](repo.Objects()); ok {
		t.Fatal("concrete *commitgraph.Reader must not unwrap under active replace.Reader")
	}
	// replace.Reader's own replacement-aware StoredSizeReader, replace.Source, inner non-accelerator read caps, and base Deleter remain reachable.
	if rs, ok := object.UnwrapAs[replace.Source](repo.Objects()); !ok || !rs.HasActiveReplacements() {
		t.Fatalf("expected active replace.Source on repo.Objects(), got (%v, %v)", rs, ok)
	}
	if ssr, ok := object.UnwrapAs[object.StoredSizeReader](repo.Objects()); !ok {
		t.Fatal("expected replacement-aware StoredSizeReader from replace.Reader")
	} else if sz, sErr := ssr.StoredSize(ctx, origBlob.ID()); sErr != nil || sz != uint64(len("replacement-longer")) {
		t.Fatalf("StoredSize(origBlob) = (%d, %v), want (%d, nil)", sz, sErr, len("replacement-longer"))
	}
	if tag, ok := object.UnwrapAs[customReadTagCap](repo.Objects()); !ok || tag.CustomReadTag() != "inner-wrap" {
		t.Fatalf("expected non-accelerator customReadTagCap past replace.Reader, got (%v, %v)", tag, ok)
	}
	if ss, ok := object.UnwrapAs[shallow.Source](repo.Objects()); !ok {
		t.Fatal("expected shallow.Source past replace.Reader")
	} else if b, bErr := ss.ShallowBoundary(ctx); bErr != nil || !slices.Equal(b, []object.ID{boundaryID}) {
		t.Fatalf("ShallowBoundary = (%v, %v), want [%s]", b, bErr, boundaryID)
	}
	if _, ok := object.UnwrapAs[object.Deleter](repo.Objects()); !ok {
		t.Fatal("expected base object.Deleter on repo.Objects() despite read-only replace.Reader in WrapReader")
	}

	// Active replacement source directly on baseObjs (WrapReader == nil) also withholds accelerators.
	baseWithReplace := &activeReplaceStore{accelBaseStore: &accelBaseStore{Store: newMemObjStore(object.SHA1)}}
	repoBaseRepl, err := repository.New(baseWithReplace, refs, repository.Options{})
	if err != nil {
		t.Fatalf("repository.New(baseWithReplace): %v", err)
	}
	if _, ok := object.UnwrapAs[revision.GraphAccelerator](repoBaseRepl.Objects()); ok {
		t.Fatal("GraphAccelerator on baseObjs with active replacements must not unwrap")
	}

	// Custom replace.Source without CapabilityRestrictor over WrapReader accelerators also withholds inner accelerators.
	repoCustomRepl, err := repository.New(plainBase, refs, repository.Options{
		Object: repository.ObjectOptions{
			WrapReader: func(r object.Reader) object.Reader {
				inner := &wrapReaderEntryAndTagDecorator{Reader: r}
				cgReader, cErr := commitgraph.WrapReader(
					inner,
					commitgraph.SourceFunc(func(context.Context) (commitgraph.Graph, error) { return nil, nil }),
					commitgraph.DefaultReaderOptions(),
				)
				if cErr != nil {
					t.Fatalf("commitgraph.WrapReader: %v", cErr)
				}
				return activeReplaceWrapper{ReaderDecorator: object.ReaderDecorator{Base: cgReader}, active: true}
			},
		},
	})
	if err != nil {
		t.Fatalf("repository.New(repoCustomRepl): %v", err)
	}
	if _, ok := object.UnwrapAs[revision.GraphAccelerator](repoCustomRepl.Objects()); ok {
		t.Fatal("GraphAccelerator inside WrapReader beneath custom replace.Source must not unwrap")
	}
	if _, ok := object.UnwrapAs[object.StoredSizeReader](repoCustomRepl.Objects()); ok {
		t.Fatal("unintercepted StoredSizeReader inside WrapReader beneath custom replace.Source must not unwrap")
	}
	if tag, ok := object.UnwrapAs[customReadTagCap](repoCustomRepl.Objects()); !ok || tag.CustomReadTag() != "inner-wrap" {
		t.Fatalf("expected non-accelerator customReadTagCap past custom replace.Source, got (%v, %v)", tag, ok)
	}

	// CapabilityRestrictor in WrapReader (without active replacements) also blocks baseObjs read capabilities
	// across UnwrapAs, object.StoredSize, and pack.ResolveChunkSource while preserving baseObjs Deleter!
	filterBase := &chunkAndSizeBaseStore{accelBaseStore: &accelBaseStore{Store: newMemObjStore(object.SHA1)}}
	repoFiltered, err := repository.New(filterBase, refs, repository.Options{
		Object: repository.ObjectOptions{
			WrapReader: func(r object.Reader) object.Reader {
				inner := &chunkAndSizeDecorator{Reader: r}
				withVerify := object.NewVerifyingReader(inner)
				return &blockSizeAndGraphFilterReader{Reader: withVerify}
			},
		},
	})
	if err != nil {
		t.Fatalf("repository.New(repoFiltered): %v", err)
	}
	if _, ok := object.UnwrapAs[revision.GraphAccelerator](repoFiltered.Objects()); ok {
		t.Fatal("GraphAccelerator on baseObjs must not bypass WrapReader CapabilityRestrictor")
	}
	if _, ok := object.UnwrapAs[object.StoredSizeReader](repoFiltered.Objects()); ok {
		t.Fatal("StoredSizeReader must not bypass WrapReader CapabilityRestrictor")
	}
	if _, err := object.StoredSize(ctx, repoFiltered.Objects(), origBlob.ID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("object.StoredSize across WrapReader CapabilityRestrictor = %v, want ErrCapabilityUnavailable", err)
	}
	if _, ok, err := pack.ResolveChunkSource(ctx, repoFiltered.Objects()); err != nil || ok {
		t.Fatalf("pack.ResolveChunkSource across VerifyingReader in WrapReader = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok := object.UnwrapAs[pack.ChunkSource](repoFiltered.Objects()); ok {
		t.Fatal("UnwrapAs[pack.ChunkSource] across VerifyingReader in WrapReader must return false")
	}
	if _, ok := object.UnwrapAs[object.Deleter](repoFiltered.Objects()); !ok {
		t.Fatal("object.Deleter on baseObjs must remain reachable despite read CapabilityRestrictor in WrapReader")
	}

	// RestrictAll in WrapReader propagates RestrictAll so custom read tags, shallow.Source, and promisor.Source
	// on baseObjs do NOT leak (with or without Validator), while baseObjs Deleter and IndexedPackPublisher stay reachable.
	for _, withVal := range []bool{false, true} {
		promBase := &restrictAllBaseStore{
			chunkAndSizeBaseStore: &chunkAndSizeBaseStore{
				accelBaseStore: &accelBaseStore{Store: newMemObjStore(object.SHA1)},
			},
			boundary: boundaryID,
		}
		var val object.Validator
		if withVal {
			val = object.ValidatorFunc(func(context.Context, object.Object) error { return nil })
		}
		repoAll, aErr := repository.New(promBase, refs, repository.Options{
			Object: repository.ObjectOptions{
				Validator: val,
				WrapReader: func(r object.Reader) object.Reader {
					return &restrictAllWrapReader{Reader: r}
				},
			},
		})
		if aErr != nil {
			t.Fatalf("repository.New(RestrictAll withVal=%v): %v", withVal, aErr)
		}
		if _, ok := object.UnwrapAs[customReadTagCap](repoAll.Objects()); ok {
			t.Fatalf("withVal=%v: customReadTagCap on baseObjs leaked past WrapReader RestrictAll", withVal)
		}
		if _, ok := object.UnwrapAs[shallow.Source](repoAll.Objects()); ok {
			t.Fatalf("withVal=%v: shallow.Source on baseObjs leaked past WrapReader RestrictAll", withVal)
		}
		if _, ok := object.UnwrapAs[promisor.Source](repoAll.Objects()); ok {
			t.Fatalf("withVal=%v: promisor.Source on baseObjs leaked past WrapReader RestrictAll", withVal)
		}
		if srcs, dErr := promisor.DiscoverSources(ctx, repoAll.Objects()); dErr != nil || len(srcs) != 0 {
			t.Fatalf("withVal=%v: promisor.DiscoverSources leaked past RestrictAll: (%d, %v)", withVal, len(srcs), dErr)
		}
		if _, ok := object.UnwrapAs[object.Deleter](repoAll.Objects()); !ok {
			t.Fatalf("withVal=%v: baseObjs object.Deleter must remain reachable despite WrapReader RestrictAll", withVal)
		}
		if _, ok := object.UnwrapAs[pack.IndexedPackPublisher](repoAll.Objects()); !ok {
			t.Fatalf("withVal=%v: baseObjs pack.IndexedPackPublisher must remain reachable despite WrapReader RestrictAll", withVal)
		}
	}

	// Multi-interface WrapReader node implementing BOTH an accelerator/write AND shallow.Source beneath active replace.Reader:
	// shallow.Source stays reachable via UnwrapAs and shallow.ResolveBoundary while GraphAccelerator and shallow.Store stay withheld!
	repoMultiIface, err := repository.New(plainBase, refs, repository.Options{
		Object: repository.ObjectOptions{
			WrapReader: func(r object.Reader) object.Reader {
				multi := &multiIfaceAccelAndShallowStore{Reader: r, boundary: boundaryID}
				return replace.MustNewReader(multi, activeMap)
			},
		},
	})
	if err != nil {
		t.Fatalf("repository.New(multiIface): %v", err)
	}
	if _, ok := object.UnwrapAs[revision.GraphAccelerator](repoMultiIface.Objects()); ok {
		t.Fatal("GraphAccelerator on multi-interface node must be withheld under active replace.Reader")
	}
	if _, ok := object.UnwrapAs[shallow.Store](repoMultiIface.Objects()); ok {
		t.Fatal("shallow.Store write capability on WrapReader node must be withheld")
	}
	if ss, ok := object.UnwrapAs[shallow.Source](repoMultiIface.Objects()); !ok {
		t.Fatal("shallow.Source on multi-interface WrapReader node must remain reachable")
	} else if b, bErr := ss.ShallowBoundary(ctx); bErr != nil || !slices.Equal(b, []object.ID{boundaryID}) {
		t.Fatalf("multi-interface ShallowBoundary = (%v, %v), want [%s]", b, bErr, boundaryID)
	}
	if b, bErr := shallow.ResolveBoundary(ctx, object.SHA1, nil, repoMultiIface.Objects()); bErr != nil || !slices.Equal(b, []object.ID{boundaryID}) {
		t.Fatalf("shallow.ResolveBoundary on multi-interface WrapReader node = (%v, %v), want [%s]", b, bErr, boundaryID)
	}

	// Read-only translate.TranslatingReader in WrapReader emits refusal stubs for Deleter, IndexedPackPublisher,
	// shallow.Store, and promisor.Persister; none of those refusal stubs may shadow baseObjs store-level mutations
	// (with or without Validator), while read-only capabilities (translate.ReaderOf, shallow.Source, promisor.Source)
	// remain reachable.
	type commitGraphWriterProbe interface {
		WriteCommitGraph(context.Context) error
	}
	for _, withVal := range []bool{false, true} {
		mutBase := &translatingWrapBaseStore{
			restrictAllBaseStore: &restrictAllBaseStore{
				chunkAndSizeBaseStore: &chunkAndSizeBaseStore{
					accelBaseStore: &accelBaseStore{Store: newMemObjStore(object.SHA1)},
				},
			},
		}
		var val object.Validator
		if withVal {
			val = object.ValidatorFunc(func(context.Context, object.Object) error { return nil })
		}
		var tr *translate.TranslatingReader
		repoTrans, tErr := repository.New(mutBase, refs, repository.Options{
			Object: repository.ObjectOptions{
				Validator: val,
				WrapReader: func(r object.Reader) object.Reader {
					var trErr error
					tr, trErr = translate.NewTranslatingReader(ctx, r, translate.DefaultReaderOptions())
					if trErr != nil {
						t.Fatalf("NewTranslatingReader: %v", trErr)
					}
					return tr
				},
			},
		})
		if tErr != nil {
			t.Fatalf("repository.New(TranslatingReader withVal=%v): %v", withVal, tErr)
		}
		if gotTR, ok := translate.ReaderOf(repoTrans.Objects()); !ok || gotTR != tr {
			t.Fatalf("withVal=%v: translate.ReaderOf = (%v, %v), want (%v, true)", withVal, gotTR, ok, tr)
		}
		if _, ok := object.UnwrapAs[shallow.Source](repoTrans.Objects()); !ok {
			t.Fatalf("withVal=%v: shallow.Source must remain reachable", withVal)
		}
		if _, ok := object.UnwrapAs[promisor.Source](repoTrans.Objects()); !ok {
			t.Fatalf("withVal=%v: promisor.Source must remain reachable", withVal)
		}
		if del, ok := object.UnwrapAs[object.Deleter](repoTrans.Objects()); !ok {
			t.Fatalf("withVal=%v: object.Deleter must unwrap to baseObjs", withVal)
		} else if dErr := del.Delete(ctx, origBlob.ID()); dErr != nil {
			t.Fatalf("withVal=%v: Delete shadowed by TranslatingReader refusal stub: %v", withVal, dErr)
		}
		if pub, ok := object.UnwrapAs[pack.IndexedPackPublisher](repoTrans.Objects()); !ok {
			t.Fatalf("withVal=%v: pack.IndexedPackPublisher must unwrap to baseObjs/validated adapter", withVal)
		} else if !withVal {
			if name, pErr := pub.PublishPack(ctx, nil, nil, object.ID{}, pack.DefaultPublishOptions()); pErr != nil || name != "pack-ok" {
				t.Fatalf("withVal=false: PublishPack shadowed by TranslatingReader refusal stub: (%q, %v)", name, pErr)
			}
		} else {
			if _, pErr := pub.PublishPack(ctx, nil, nil, object.ID{}, pack.DefaultPublishOptions()); errors.Is(pErr, object.ErrCapabilityUnavailable) {
				t.Fatalf("withVal=true: PublishPack shadowed by TranslatingReader refusal stub: %v", pErr)
			}
		}
		if ss, ok := object.UnwrapAs[shallow.Store](repoTrans.Objects()); !ok {
			t.Fatalf("withVal=%v: shallow.Store must unwrap to baseObjs/validated adapter", withVal)
		} else if _, sErr := ss.ChangeShallow(ctx, shallow.ChangeOptions{}); errors.Is(sErr, object.ErrCapabilityUnavailable) {
			t.Fatalf("withVal=%v: ChangeShallow shadowed by TranslatingReader refusal stub: %v", withVal, sErr)
		}
		if ps, ok := object.UnwrapAs[promisor.Persister](repoTrans.Objects()); !ok {
			t.Fatalf("withVal=%v: promisor.Persister must unwrap to baseObjs/validated adapter", withVal)
		} else if pErr := ps.PersistPromisor(ctx); pErr != nil {
			t.Fatalf("withVal=%v: PersistPromisor shadowed by TranslatingReader refusal stub: %v", withVal, pErr)
		}
		if cgw, ok := object.UnwrapAs[commitGraphWriterProbe](repoTrans.Objects()); !ok {
			t.Fatalf("withVal=%v: CommitGraphWriter must unwrap to baseObjs", withVal)
		} else if cErr := cgw.WriteCommitGraph(ctx); cErr != nil {
			t.Fatalf("withVal=%v: WriteCommitGraph failed: %v", withVal, cErr)
		}
	}
}

type translatingWrapBaseStore struct {
	*restrictAllBaseStore
}

func (*translatingWrapBaseStore) WriteCommitGraph(context.Context) error { return nil }

type restrictAllWrapReader struct {
	object.Reader
}

func (r *restrictAllWrapReader) UnwrapStore() object.Reader { return r.Reader }
func (*restrictAllWrapReader) CapabilityRestrictions() object.CapabilityRestriction {
	return object.RestrictAll
}

type restrictAllBaseStore struct {
	*chunkAndSizeBaseStore
	boundary object.ID
}

func (s *restrictAllBaseStore) ShallowBoundary(context.Context) ([]object.ID, error) {
	if !s.boundary.IsSet() {
		return nil, nil
	}
	return []object.ID{s.boundary}, nil
}
func (*restrictAllBaseStore) ChangeShallow(context.Context, shallow.ChangeOptions) (shallow.ChangeResult, error) {
	return shallow.ChangeResult{}, nil
}
func (*restrictAllBaseStore) PromisorObjects(context.Context) ([]object.ID, error) { return nil, nil }
func (*restrictAllBaseStore) PromisedIDs(context.Context) ([]object.ID, error)     { return nil, nil }
func (*restrictAllBaseStore) PersistPromisor(context.Context, ...object.Object) error {
	return nil
}
func (*restrictAllBaseStore) PublishPack(context.Context, []byte, []pack.IndexEntry, object.ID, pack.PublishOptions) (string, error) {
	return "pack-ok", nil
}

type multiIfaceAccelAndShallowStore struct {
	object.Reader
	boundary object.ID
}

func (m *multiIfaceAccelAndShallowStore) UnwrapStore() object.Reader { return m.Reader }
func (*multiIfaceAccelAndShallowStore) CommitterTime(context.Context, object.ID) (int64, bool, error) {
	return 100, true, nil
}
func (*multiIfaceAccelAndShallowStore) CommitGeneration(context.Context, object.ID) (uint32, uint64, bool, error) {
	return 1, 100, true, nil
}
func (*multiIfaceAccelAndShallowStore) MayContainChangedPath(context.Context, object.ID, string) (bool, error) {
	return true, nil
}
func (m *multiIfaceAccelAndShallowStore) ShallowBoundary(context.Context) ([]object.ID, error) {
	return []object.ID{m.boundary}, nil
}
func (*multiIfaceAccelAndShallowStore) ChangeShallow(context.Context, shallow.ChangeOptions) (shallow.ChangeResult, error) {
	return shallow.ChangeResult{}, nil
}

type blockSizeAndGraphFilterReader struct {
	object.Reader
}

func (r *blockSizeAndGraphFilterReader) UnwrapStore() object.Reader { return r.Reader }

func (r *blockSizeAndGraphFilterReader) CapabilityRestrictions() object.CapabilityRestriction {
	return object.RestrictConcrete | object.RestrictAccelerators
}

type chunkAndSizeBaseStore struct {
	*accelBaseStore
}

func (*chunkAndSizeBaseStore) Delete(context.Context, ...object.ID) error {
	return nil
}

func (*chunkAndSizeBaseStore) PlanPackChunks(context.Context, []object.ID, pack.ChunkOptions) ([]pack.ChunkSpan, []object.ID, error) {
	return nil, nil, nil
}

func (*chunkAndSizeBaseStore) OpenPackChunk(context.Context, pack.ChunkSpan) (pack.Chunk, error) {
	return pack.Chunk{}, nil
}

type chunkAndSizeDecorator struct {
	object.Reader
}

func (*chunkAndSizeDecorator) Format() object.Format { return object.SHA1 }

func (d *chunkAndSizeDecorator) UnwrapStore() object.Reader { return d.Reader }

func (*chunkAndSizeDecorator) StoredSize(context.Context, object.ID) (uint64, error) {
	return 77, nil
}

func (*chunkAndSizeDecorator) PlanPackChunks(context.Context, []object.ID, pack.ChunkOptions) ([]pack.ChunkSpan, []object.ID, error) {
	return nil, nil, nil
}

func (*chunkAndSizeDecorator) OpenPackChunk(context.Context, pack.ChunkSpan) (pack.Chunk, error) {
	return pack.Chunk{}, nil
}
