package objpolicy_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/check"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/policy/objpolicy"
)

func TestWrapStoreUnwrapAndWrapPersister(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := objpolicy.StrictFsckOptions()

	basePlain := newStubStore(object.SHA1)
	wrappedPlain := objpolicy.WrapStore(basePlain, cfg)
	delPlain, ok := wrappedPlain.(object.Deleter)
	if !ok {
		t.Fatal("wrappedPlain lost object.Deleter")
	}
	if _, ok := object.UnwrapAs[object.Deleter](wrappedPlain); !ok {
		t.Fatal("object.UnwrapAs[object.Deleter](wrappedPlain) = false, want true")
	}
	if object.UnwrapStore(wrappedPlain) != basePlain {
		t.Fatal("UnwrapStore(wrappedPlain) did not return basePlain")
	}
	if object.ValidatorOf(wrappedPlain) == nil {
		t.Fatal("ValidatorOf(wrappedPlain) = nil, want active Validator")
	}
	if _, ok := object.UnwrapAs[*stubStore](wrappedPlain); ok {
		t.Fatal("object.UnwrapAs[*stubStore](wrappedPlain) = true, want false to prevent raw concrete store bypass")
	}

	bDel := mustBlob(t, object.SHA1, "delete-me\n")
	if err := wrappedPlain.Persist(ctx, bDel); err != nil {
		t.Fatalf("wrappedPlain.Persist(bDel): %v", err)
	}
	if err := delPlain.Delete(ctx, bDel.ID()); err != nil {
		t.Fatalf("delPlain.Delete(bDel): %v", err)
	}
	if has, _ := basePlain.Has(ctx, bDel.ID()); has {
		t.Fatal("expected bDel to be deleted from basePlain")
	}

	baseCustom := &customCapStore{stubStore: newStubStore(object.SHA1), tag: "cap-ok"}
	wrappedCustom := objpolicy.WrapStore(baseCustom, cfg)
	if capView, ok := object.UnwrapAs[customCapability](wrappedCustom); !ok || capView.CustomTag() != "cap-ok" {
		t.Fatalf("object.UnwrapAs[customCapability](wrappedCustom) = (%v, %v), want cap-ok", capView, ok)
	}

	b1 := mustBlob(t, object.SHA1, "ok\n")
	eDotGit, _ := object.NewEntry(".git", object.ModeRegular, b1)
	badTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eDotGit})

	sha256Blob := mustBlob(t, object.SHA256, "wrong format\n")
	sha256DotGitEntry, _ := object.NewEntry(".git", object.ModeRegular, sha256Blob)
	sha256BadTree, _ := object.NewTree(ctx, object.SHA256, []object.Entry{sha256DotGitEntry})
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := wrappedCustom.Persist(cctx, sha256BadTree); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Persist(cancelled + wrong-format invalid tree) = %v, want ErrFormatMismatch", err)
	}
	badPolicyCfg := objpolicy.Options{
		Overrides: map[check.ID]check.Severity{"unknownCheck": check.SeverityError},
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected Persist(cancelled, nil) to panic")
			}
		}()
		_ = objpolicy.WrapStore(baseCustom, badPolicyCfg).Persist(cctx, nil)
	}()

	wpBase := newStubStore(object.SHA1)
	wp := objpolicy.WrapPersister(wpBase, cfg)
	wpDel, ok := wp.(object.Deleter)
	if !ok {
		t.Fatal("WrapPersister(wpBase) lost object.Deleter")
	}
	if object.ValidatorOf(wp) == nil {
		t.Fatal("ValidatorOf(wp) = nil, want active Validator")
	}
	if _, ok := object.UnwrapAs[*stubStore](wp); ok {
		t.Fatal("object.UnwrapAs[*stubStore](wp) = true, want false to prevent raw concrete store bypass")
	}
	nestedStoreWP := objpolicy.WrapPersister(wp, cfg)
	if object.UnwrapStore(nestedStoreWP) != wpBase {
		t.Fatal("UnwrapStore(nestedStoreWP) did not return wpBase")
	}
	if _, ok := object.UnwrapAs[*stubStore](nestedStoreWP); ok {
		t.Fatal("object.UnwrapAs[*stubStore](nestedStoreWP) = true, want false to prevent raw concrete store bypass")
	}
	if err := wp.Persist(ctx, badTree); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("WrapPersister.Persist(badTree) = %v, want ErrInvalidObject", err)
	}
	if err := wp.Persist(ctx, b1); err != nil {
		t.Fatalf("WrapPersister.Persist(b1) = %v, want nil", err)
	}
	if err := wpDel.Delete(ctx, b1.ID()); err != nil {
		t.Fatalf("wpDel.Delete(b1): %v", err)
	}
	if has, _ := wpBase.Has(ctx, b1.ID()); has {
		t.Fatal("expected b1 to be deleted from wpBase")
	}
	if err := wp.Persist(ctx, b1); err != nil {
		t.Fatalf("WrapPersister.Persist(b1) second time = %v, want nil", err)
	}
	rootWithLeaf, err := object.PutPaths(ctx, object.SHA1, nil, object.MustNewPathEntry("dir/sub/file.txt", object.ModeRegular, b1))
	if err != nil {
		t.Fatalf("PutPaths: %v", err)
	}
	barePersister := &persisterOnlyStub{tag: "bare-cap"}
	wpBare := objpolicy.WrapPersister(barePersister, cfg)
	if _, ok := wpBare.(object.Deleter); ok {
		t.Fatal("wpBare falsely implements object.Deleter")
	}
	if _, ok := wpBare.(object.StoreUnwrapper); !ok {
		t.Fatal("wpBare lost object.StoreUnwrapper")
	}
	if got := object.UnwrapStore(wpBare); got != nil {
		t.Fatalf("UnwrapStore(wpBare) = %v, want nil", got)
	}
	// Regression: WrapPersister (and nested WrapPersister) over a non-Reader Persister preserves capabilities via AnyUnwrapper!
	if capView, ok := object.UnwrapAs[customCapability](wpBare); !ok || capView.CustomTag() != "bare-cap" {
		t.Fatalf("object.UnwrapAs[customCapability](wpBare) = (%v, %v), want bare-cap", capView, ok)
	}
	nestedBare := objpolicy.WrapPersister(wpBare, cfg)
	if capView, ok := object.UnwrapAs[customCapability](nestedBare); !ok || capView.CustomTag() != "bare-cap" {
		t.Fatalf("object.UnwrapAs[customCapability](nestedBare) = (%v, %v), want bare-cap", capView, ok)
	}
	if _, ok := object.UnwrapAs[*persisterOnlyStub](nestedBare); ok {
		t.Fatal("object.UnwrapAs[*persisterOnlyStub](nestedBare) = true, want false to prevent raw concrete persister bypass")
	}
	if err := wpBare.Persist(ctx, rootWithLeaf); err != nil {
		t.Fatalf("WrapPersister(barePersister).Persist(rootWithLeaf) = %v, want nil", err)
	}
	if len(barePersister.persisted) != 1 {
		t.Fatalf("len(barePersister.persisted) = %d, want 1", len(barePersister.persisted))
	}

	// Regression: WrapPersister over a non-Reader Persister decorator implementing
	// CapabilityInterceptor + StoreUnwrapper must inspect the intermediate
	// interceptor before unwrapping to the underlying raw store.
	rawUnderlying := &customCapStore{stubStore: newStubStore(object.SHA1), tag: "raw-unguarded"}
	inter := &interceptingPersisterStub{raw: rawUnderlying, interceptedTag: "intercepted-guarded"}
	wpInter := objpolicy.WrapPersister(inter, cfg)
	if capView, ok := object.UnwrapAs[customCapability](wpInter); !ok || capView.CustomTag() != "intercepted-guarded" {
		t.Fatalf("object.UnwrapAs[customCapability](wpInter) = (%v, %v), want intercepted-guarded", capView, ok)
	}
}

type customCapTag string

func (t customCapTag) CustomTag() string { return string(t) }

type interceptingPersisterStub struct {
	raw            *customCapStore
	interceptedTag string
}

func (s *interceptingPersisterStub) Persist(ctx context.Context, objs ...object.Object) error {
	return s.raw.Persist(ctx, objs...)
}

func (s *interceptingPersisterStub) UnwrapStore() object.Reader { return s.raw }

func (s *interceptingPersisterStub) InterceptedCapabilities() []any {
	return []any{customCapTag(s.interceptedTag)}
}

func TestExactAndRawReadabilityPersistence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rawStore := newStubStore(object.SHA1)
	checkedBase := newStubStore(object.SHA1)
	checkedStore := objpolicy.WrapStore(checkedBase, objpolicy.GitDefaultOptions())

	rawPayload := []byte("tree not-a-valid-hex-oid\nauthor <anon@example.com> -100 +0000\n\nraw body\n")
	rawID, err := object.ComputeID(ctx, object.SHA1, object.KindCommit, object.NewBytesContent(rawPayload))
	if err != nil {
		t.Fatal(err)
	}
	rawObj, err := object.NewLazyObject(rawID, object.KindCommit, object.NewBytesContent(rawPayload), nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := rawStore.Persist(ctx, rawObj); err != nil {
		t.Fatalf("undecorated rawStore.Persist(rawObj) failed: %v", err)
	}
	gotObj, err := rawStore.Object(ctx, rawID)
	if err != nil {
		t.Fatalf("rawStore.Object(rawID): %v", err)
	}
	gotBytes, err := object.ReadAll(ctx, gotObj)
	if err != nil || string(gotBytes) != string(rawPayload) {
		t.Fatalf("rawStore ReadAll got (%q, %v), want exact rawPayload", string(gotBytes), err)
	}

	if err := checkedStore.Persist(ctx, rawObj); !errors.Is(err, object.ErrMalformedObject) {
		t.Fatalf("checkedStore.Persist(rawObj with malformed link) got %v, want ErrMalformedObject", err)
	}
	if has, _ := checkedBase.Has(ctx, rawID); has {
		t.Fatalf("checkedBase must not hold rejected rawObj")
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("x")))
	if err != nil {
		t.Fatal(err)
	}
	dotGitEntry, err := object.NewEntry(".git", object.ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	dotGitTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{dotGitEntry})
	if err != nil {
		t.Fatal(err)
	}
	if err := rawStore.Persist(ctx, dotGitTree); err != nil {
		t.Fatalf("undecorated rawStore.Persist(dotGitTree) failed: %v", err)
	}
	if err := checkedStore.Persist(ctx, dotGitTree); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("checkedStore.Persist(dotGitTree) got %v, want ErrInvalidObject", err)
	}
}

func TestWrapStoreInterceptsShallowAndPromisor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1 := mustBlob(t, object.SHA1, "valid\n")
	dotGitEntry, _ := object.NewEntry(".git", object.ModeRegular, b1)
	badTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{dotGitEntry})

	baseNoDel := &storeWithoutDeleter{s: newStubStore(object.SHA1)}
	wrappedNoDel := objpolicy.WrapStore(baseNoDel, objpolicy.GitDefaultOptions())
	if _, ok := wrappedNoDel.(object.Deleter); ok {
		t.Fatal("wrappedNoDel falsely implements object.Deleter")
	}
	if _, ok := object.UnwrapAs[object.Deleter](wrappedNoDel); ok {
		t.Fatal("UnwrapAs[object.Deleter](wrappedNoDel) = true, want false")
	}
	if object.UnwrapStore(wrappedNoDel) != baseNoDel {
		t.Fatal("UnwrapStore(wrappedNoDel) did not return baseNoDel")
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	for _, fn := range []func(){
		func() { _ = objpolicy.Validate(nil, b1, objpolicy.DefaultOptions()) },
		func() {
			_ = objpolicy.Validate(cctx, nil, objpolicy.Options{
				Overrides: map[check.ID]check.Severity{"unknownCheck": check.SeverityError},
			})
		},
		func() {
			_, _ = objpolicy.CheckRawObject(nil, object.FormatUnset, []byte("blob"), b1, objpolicy.Options{
				Overrides: map[check.ID]check.Severity{"unknownCheck": check.SeverityError},
			})
		},
		func() {
			_ = objpolicy.WrapStore(baseNoDel, objpolicy.Options{
				Overrides: map[check.ID]check.Severity{"unknownCheck": check.SeverityError},
			}).Persist(nil, b1)
		},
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

	cfgOrig := objpolicy.GitDefaultOptions()
	polProj := cfgOrig.ToCheckPolicy()
	if polProj.Strict != cfgOrig.Strict || polProj.Overrides[objpolicy.CheckHasDotgit] != check.SeverityError {
		t.Fatalf("ToCheckPolicy() = %+v", polProj)
	}
	polProj.Overrides[objpolicy.CheckHasDotgit] = check.SeverityIgnore
	if cfgOrig.Overrides[objpolicy.CheckHasDotgit] != check.SeverityError {
		t.Fatal("ToCheckPolicy() failed to clone Overrides map")
	}

	base := &stubFullStore{stubStore: newStubStore(object.SHA1)}
	wrapped := objpolicy.WrapStore(base, objpolicy.GitDefaultOptions())

	shView, ok := object.UnwrapAs[shallow.Store](wrapped)
	if !ok {
		t.Fatal("object.UnwrapAs[shallow.Store](wrapped) = false, want true")
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	wrongBlob, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("wrong\n"))
	if _, err := shView.ChangeShallow(canceledCtx, shallow.ChangeOptions{
		Expected: []object.ID{{}},
		Objects:  []object.Object{wrongBlob},
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ChangeShallow(wrongBlob + unset Expected + canceled) = %v, want ErrFormatMismatch", err)
	}
	if _, err := shView.ChangeShallow(canceledCtx, shallow.ChangeOptions{
		Expected: []object.ID{{}},
		Objects:  []object.Object{badTree},
	}); !errors.Is(err, shallow.ErrInvalidChange) {
		t.Fatalf("ChangeShallow(unset Expected + badTree + canceled) = %v, want ErrInvalidShallowChange", err)
	}
	if _, err := shView.ChangeShallow(ctx, shallow.ChangeOptions{
		Objects: []object.Object{badTree},
	}); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("ChangeShallow(badTree) = %v, want ErrInvalidObject", err)
	}
	if _, err := shView.ChangeShallow(ctx, shallow.ChangeOptions{
		Persist: func(pCtx context.Context, dst object.Persister) error {
			return dst.Persist(pCtx, badTree)
		},
	}); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("ChangeShallow(Persist badTree) = %v, want ErrInvalidObject", err)
	}
	if len(base.shallowPersisted) != 0 {
		t.Fatalf("base.shallowPersisted = %d after rejected ChangeShallow, want 0", len(base.shallowPersisted))
	}
	if _, err := shView.ChangeShallow(ctx, shallow.ChangeOptions{
		Objects: []object.Object{b1},
	}); err != nil {
		t.Fatalf("ChangeShallow(b1) = %v, want nil", err)
	}
	if len(base.shallowPersisted) != 1 {
		t.Fatalf("base.shallowPersisted = %d, want 1", len(base.shallowPersisted))
	}

	prView, ok := object.UnwrapAs[promisor.Persister](wrapped)
	if !ok {
		t.Fatal("object.UnwrapAs[promisor.Persister](wrapped) = false, want true")
	}
	if err := prView.PersistPromisor(ctx, badTree); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("PersistPromisor(badTree) = %v, want ErrInvalidObject", err)
	}
	if len(base.promisorPersisted) != 0 {
		t.Fatalf("base.promisorPersisted = %d after rejected PersistPromisor, want 0", len(base.promisorPersisted))
	}
	if err := prView.PersistPromisor(ctx, b1); err != nil {
		t.Fatalf("PersistPromisor(b1) = %v, want nil", err)
	}
	if len(base.promisorPersisted) != 1 {
		t.Fatalf("base.promisorPersisted = %d, want 1", len(base.promisorPersisted))
	}

	// WrapPersister also intercepts Store, ShallowStore, and PromisorStore with validation.
	baseP := &stubFullStore{stubStore: newStubStore(object.SHA1)}
	wrappedP := objpolicy.WrapPersister(baseP, objpolicy.GitDefaultOptions())
	if stView, ok := object.UnwrapAs[object.Store](wrappedP); !ok {
		t.Fatal("expected UnwrapAs[object.Store](wrappedP) == true")
	} else if err := stView.Persist(ctx, badTree); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("WrapPersister UnwrapAs[Store].Persist(badTree) = %v, want ErrInvalidObject", err)
	}
	if shP, ok := object.UnwrapAs[shallow.Store](wrappedP); !ok {
		t.Fatal("expected UnwrapAs[shallow.Store](wrappedP) == true")
	} else if _, err := shP.ChangeShallow(ctx, shallow.ChangeOptions{Objects: []object.Object{badTree}}); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("WrapPersister UnwrapAs[ShallowStore].ChangeShallow(badTree) = %v, want ErrInvalidObject", err)
	}
	if prP, ok := object.UnwrapAs[promisor.Persister](wrappedP); !ok {
		t.Fatal("expected UnwrapAs[promisor.Persister](wrappedP) == true")
	} else if err := prP.PersistPromisor(ctx, badTree); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("WrapPersister UnwrapAs[PromisorStore].PersistPromisor(badTree) = %v, want ErrInvalidObject", err)
	}

	// Persist on WrapStore with an unheld promised lazy child stub must NOT invoke PromisorFetcher!
	fetchCalls := 0
	promisedBlobID := mustBlob(t, object.SHA1, "absent-promised\n").ID()
	promReader := promisor.NewReader(
		promisedStubReader{base: base, promisedID: promisedBlobID},
		promisor.FetcherFunc(func(context.Context, ...object.ID) error {
			fetchCalls++
			return errors.New("PromisorFetcher must not be called during objpolicy Persist")
		}),
	)
	lazyPromisedBlob, err := object.NewLazyObject(promisedBlobID, object.KindBlob, nil, promReader)
	if err != nil {
		t.Fatal(err)
	}
	entPromised, _ := object.NewEntry("promised.txt", object.ModeRegular, lazyPromisedBlob)
	treeWithPromised, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entPromised})
	if err := wrapped.Persist(ctx, treeWithPromised); err != nil {
		t.Fatalf("WrapStore.Persist(treeWithPromised) = %v, want nil", err)
	}
	if fetchCalls != 0 {
		t.Fatalf("PromisorFetcher called %d times during objpolicy Persist, want 0", fetchCalls)
	}
}

type promisedStubReader struct {
	base       object.Reader
	promisedID object.ID
}

func (r promisedStubReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if id == r.promisedID {
		return nil, &promisor.PromisedError{ID: id}
	}
	return r.base.Object(ctx, id)
}
