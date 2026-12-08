package repository_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

type fixedMappingTable struct {
	storageFmt object.Format
	compatFmt  object.Format
}

func (m fixedMappingTable) Location() string             { return "mem:fixed" }
func (m fixedMappingTable) StorageFormat() object.Format { return m.storageFmt }
func (m fixedMappingTable) CompatFormat() object.Format  { return m.compatFmt }
func (m fixedMappingTable) LookupStorage(context.Context, object.ID) (object.ID, error) {
	return object.ID{}, nil
}
func (m fixedMappingTable) LookupCompat(context.Context, object.ID) (object.ID, error) {
	return object.ID{}, nil
}
func (m fixedMappingTable) MatchCompatPrefix(context.Context, string) ([]translate.Pair, error) {
	return nil, nil
}
func (m fixedMappingTable) PutPairs(context.Context, ...translate.Pair) error { return nil }

func TestRepositoryAssemblyCoherenceReadOnlyAndOptionalContext(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-parts",
		"REQ-repository-assemble",
		"REQ-repository-context",
		"REQ-repository-optional-parts",
		"REQ-repository-registry-authority",
		"REQ-repository-assembly-lifetime",
		"REQ-repository-parts-only",
		"REQ-repository-one-format",
		"REQ-repository-open-readonly",
		"REQ-repository-open-properties",
		"REQ-repository-open-mismatch",
		"REQ-repository-open-outcomes",
		"REQ-repository-live-assembly",
		"REQ-repository-fetch-promised",
		"REQ-repository-admission",
	)

	ctx := context.Background()
	objs1 := newMemObjStore(object.SHA1)
	objs256 := newMemObjStore(object.SHA256)
	refs1, brick1, _ := newMemRefStoreWithLog(object.SHA1)
	refs256, _, _ := newMemRefStoreWithLog(object.SHA256)

	// 1. DefaultOptions vs zero Options.
	defOpts := repository.DefaultOptions()
	if defOpts.ImplicitHead.String() != "HEAD" || defOpts.TargetKindRule != nil || defOpts.HistoryPolicy != nil {
		t.Fatalf("unexpected DefaultOptions: %+v", defOpts)
	}
	var zeroOpts repository.Options
	if !zeroOpts.ImplicitHead.IsZero() {
		t.Fatalf("expected zero ImplicitHead on zero Options, got %q", zeroOpts.ImplicitHead)
	}
	for _, uninit := range []*repository.Repository{nil, {}} {
		if uninit.Format().Valid() || !uninit.ImplicitHead().IsZero() || uninit.Objects() != nil || uninit.RawObjects() != nil || uninit.References() != nil || uninit.RawReferences() != nil || uninit.MappingTable() != nil {
			t.Fatalf("uninitialized Repository (%v) must return untyped nil/zero accessors", uninit)
		}
	}

	// 2. Direct assembly performs ZERO reads or writes (even when lookupErr / eachErr are poisoned!).
	brick1.shared.lookupErr = errors.New("HEAD must not be read on New")
	brick1.shared.eachErr = errors.New("refs must not be scanned on New")
	mapTable, err := translate.NewMemoryTable(object.SHA1, "mem:table")
	if err != nil {
		t.Fatal(err)
	}
	repoBare, err := repository.New(objs1, refs1, repository.Options{
		MappingTable: mapTable,
	})
	if err != nil {
		t.Fatalf("repository.New failed or probed storage unexpectedly: %v", err)
	}
	brick1.shared.lookupErr = nil
	brick1.shared.eachErr = nil

	if repoBare.Format() != object.SHA1 || repoBare.MappingTable() != mapTable || repoBare.RawReferences() != refs1 || !repoBare.ImplicitHead().IsZero() {
		t.Fatalf("unexpected assembled properties on repoBare")
	}
	if wt, err := repoBare.Worktree(ctx); err != nil || wt != nil {
		t.Fatalf("bare Worktree(ctx) = (%v, %v), want (nil, nil)", wt, err)
	}
	if wts, err := repoBare.Worktrees(ctx); err != nil || wts != nil {
		t.Fatalf("bare Worktrees(ctx) = (%v, %v), want (nil, nil)", wts, err)
	}

	// 3. RequireRegistry, RequireWorktree, and ResolveImplicitHead error contracts.
	if _, err := repoBare.RequireRegistry("checkout"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("RequireRegistry without registry = %v, want object.ErrCapabilityUnavailable", err)
	}
	if _, err := repoBare.RequireWorktree(ctx, "checkout"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("RequireWorktree without registry = %v, want object.ErrCapabilityUnavailable", err)
	}
	var missErr *repository.MissingContextError
	if _, err := repoBare.ResolveImplicitHead(ctx, "log"); !errors.Is(err, repository.ErrMissingContext) || !errors.As(err, &missErr) || missErr.Operation != "log" || missErr.Missing != "HEAD" {
		t.Fatalf("ResolveImplicitHead with zero ImplicitHead = %v (%+v), want ErrMissingContext(log, HEAD)", err, missErr)
	}

	// Empty registry (bare repo with registry attached -> main worktree nil -> ErrMissingContext).
	repoEmptyReg, err := repository.New(objs1, refs1, repository.Options{
		Registry:     &memWorktreeRegistry{},
		ImplicitHead: reference.MustNewName("HEAD"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if repoEmptyReg.ImplicitHead().String() != "HEAD" {
		t.Fatalf("ImplicitHead() = %q, want HEAD", repoEmptyReg.ImplicitHead())
	}
	if _, err := repoEmptyReg.WrapWorktreeReferences(nil); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("WrapWorktreeReferences(nil) = %v, want ErrInconsistentParts", err)
	}
	if _, err := repoEmptyReg.WrapWorktreeReferences(refs256); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("WrapWorktreeReferences(refs256) = %v, want ErrInconsistentParts", err)
	}
	wrappedOnce, err := repoEmptyReg.WrapWorktreeReferences(refs1)
	if err != nil {
		t.Fatalf("WrapWorktreeReferences(refs1): %v", err)
	}
	if wrappedTwice, err := repoEmptyReg.WrapWorktreeReferences(wrappedOnce); err != nil || wrappedTwice != wrappedOnce {
		t.Fatalf("WrapWorktreeReferences idempotence = (%v, %v), want exact wrappedOnce", wrappedTwice, err)
	}
	missErr = nil
	if _, err := repoEmptyReg.RequireWorktree(ctx, "status"); !errors.Is(err, repository.ErrMissingContext) || !errors.As(err, &missErr) || missErr.Missing != "worktree" {
		t.Fatalf("RequireWorktree on bare registry = %v (%+v), want ErrMissingContext(status, worktree)", err, missErr)
	}
	if _, err := repoEmptyReg.ResolveImplicitHead(ctx, "commit"); !errors.Is(err, repository.ErrMissingContext) {
		t.Fatalf("ResolveImplicitHead with absent HEAD = %v, want ErrMissingContext", err)
	}
	brick1.setSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
	headVal, err := repoEmptyReg.ResolveImplicitHead(ctx, "commit")
	if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/main" {
		t.Fatalf("ResolveImplicitHead(present HEAD) = (%v, %v)", headVal, err)
	}

	mainWT := mustOpenWorktree(objs1, refs1, "", "/repo", nil, nil)
	linkedWT := mustOpenWorktree(objs1, refs1, "wt1", "/repo-wt1", nil, nil)
	repoPopReg, err := repository.New(objs1, refs1, repository.Options{
		Registry: &memWorktreeRegistry{main: mainWT, linked: []*worktree.Worktree{linkedWT}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotMain, err := repoPopReg.Worktree(ctx); err != nil || gotMain != mainWT {
		t.Fatalf("Worktree(ctx) = (%v, %v), want mainWT", gotMain, err)
	}
	if gotReq, err := repoPopReg.RequireWorktree(ctx, "checkout"); err != nil || gotReq != mainWT {
		t.Fatalf("RequireWorktree(ctx) = (%v, %v), want mainWT", gotReq, err)
	}
	if gotLinked, err := repoPopReg.Worktrees(ctx); err != nil || len(gotLinked) != 1 || gotLinked[0] != linkedWT {
		t.Fatalf("Worktrees(ctx) = (%v, %v), want [linkedWT]", gotLinked, err)
	}

	// 4. InconsistentParts checks across all parts + pre-cancelled NewContext.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	brick1.shared.declaredWTErr = errors.New("should not be called when ctx is cancelled")
	if _, err := repository.NewContext(cancelledCtx, objs1, refs1, repository.Options{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewContext(cancelled) = %v, want context.Canceled", err)
	}
	brick1.shared.declaredWTErr = nil

	badAssemblyCases := []struct {
		name string
		objs object.Store
		refs reference.Store
		opts repository.Options
	}{
		{name: "nil objs", objs: nil, refs: refs1},
		{name: "nil refs", objs: objs1, refs: nil},
		{name: "unset objs format", objs: newMemObjStore(object.FormatUnset), refs: refs1},
		{name: "refs format mismatch", objs: objs1, refs: refs256},
		{
			name: "WrapReader nil return",
			objs: objs1,
			refs: refs1,
			opts: repository.Options{Object: repository.ObjectOptions{WrapReader: func(object.Reader) object.Reader { return nil }}},
		},
		{
			name: "WrapReader format mismatch",
			objs: objs1,
			refs: refs1,
			opts: repository.Options{Object: repository.ObjectOptions{WrapReader: func(object.Reader) object.Reader { return objs256 }}},
		},
		{
			name: "MappingTable storage format mismatch",
			objs: objs1,
			refs: refs1,
			opts: repository.Options{MappingTable: fixedMappingTable{storageFmt: object.SHA256, compatFmt: object.SHA1}},
		},
		{
			name: "MappingTable same compat format",
			objs: objs1,
			refs: refs1,
			opts: repository.Options{MappingTable: fixedMappingTable{storageFmt: object.SHA1, compatFmt: object.SHA1}},
		},
	}
	for _, tc := range badAssemblyCases {
		if _, err := repository.New(tc.objs, tc.refs, tc.opts); !errors.Is(err, repository.ErrInconsistentParts) {
			t.Fatalf("%s: New() = %v, want ErrInconsistentParts", tc.name, err)
		}
	}

	// Declared worktrees in storage with omitted Registry -> ErrInconsistentParts!
	brick1.shared.declaredWT = true
	if _, err := repository.New(objs1, refs1, repository.Options{}); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("declared worktrees without Registry = %v, want ErrInconsistentParts", err)
	}
	brick1.shared.declaredWT = false

	// 5. FetchPromised and IngestPack with ObjectOptions.Validator!
	if err := repoBare.FetchPromised(ctx, sampleID(object.SHA1, 0x11)); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("FetchPromised without fetcher = %v, want object.ErrCapabilityUnavailable", err)
	}
	var fetchedIDs []object.ID
	repoIngest, err := repository.New(newMemObjStore(object.SHA1), refs1, repository.Options{
		Object: repository.ObjectOptions{
			Validator: rejectSubstrValidator{forbidden: "REJECT_PACK"},
			PromisorFetcher: promisor.FetcherFunc(func(_ context.Context, ids ...object.ID) error {
				fetchedIDs = append(fetchedIDs, ids...)
				return nil
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pID := sampleID(object.SHA1, 0x21)
	if err := repoIngest.FetchPromised(ctx, pID, pID); err != nil || !slices.Equal(fetchedIDs, []object.ID{pID}) {
		t.Fatalf("FetchPromised deduplicated = (%v, %v)", fetchedIDs, err)
	}
	if err := repoIngest.FetchPromised(ctx, sampleID(object.SHA256, 0x22)); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("FetchPromised wrong format = %v, want ErrFormatMismatch", err)
	}

	// Build a valid pack and a forbidden pack in a scratch source store, then ingest via repoIngest.IngestPack!
	srcMem := newMemObjStore(object.SHA1)
	goodBlob := mustPersistBlob(ctx, srcMem, object.SHA1, "clean pack payload")
	goodPack := mustBuildPackBytes(ctx, srcMem, goodBlob.ID())
	ingRes, err := repoIngest.IngestPack(ctx, bytes.NewReader(goodPack), repository.PackIngestOptions{})
	if err != nil || ingRes.ConsumedBytes == 0 {
		t.Fatalf("IngestPack(goodPack) = (%+v, %v)", ingRes, err)
	}
	if held, _ := repoIngest.Objects().Has(ctx, goodBlob.ID()); !held {
		t.Fatalf("ingested goodBlob not held in repository store")
	}

	badBlob := mustPersistBlob(ctx, srcMem, object.SHA1, "payload with REJECT_PACK inside")
	badPack := mustBuildPackBytes(ctx, srcMem, badBlob.ID())
	if _, err := repoIngest.IngestPack(ctx, bytes.NewReader(badPack), repository.PackIngestOptions{}); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("IngestPack(badPack) bypassed ObjectOptions.Validator: %v", err)
	}
	if held, _ := repoIngest.Objects().Has(ctx, badBlob.ID()); held {
		t.Fatalf("rejected badBlob persisted during failed IngestPack")
	}

	// 6. Nil *Func adapters in Options behave as unset no-ops without panicking!
	var (
		nilRefVal  reference.ValidatorFunc
		nilFetch   promisor.FetcherFunc
		nilSize    promisor.SizeFetcherFunc
		nilHist    reflog.HistoryPolicyFunc
		nilTxHook  reference.TransactionHookFunc
		nilRootSrc gc.RootSourceFunc
	)
	repoNilFuncs, err := repository.New(objs1, refs1, repository.Options{
		Object: repository.ObjectOptions{
			PromisorFetcher:     nilFetch,
			PromisorSizeFetcher: nilSize,
		},
		ReferenceValidator: nilRefVal,
		HistoryPolicy:      nilHist,
		TransactionHook:    nilTxHook,
		ExtraRootSources:   []gc.RootSource{nilRootSrc},
	})
	if err != nil {
		t.Fatalf("New with nil *Func options failed: %v", err)
	}
	if repoNilFuncs.MappingTable() != nil {
		t.Fatalf("expected nil MappingTable, got %#v", repoNilFuncs.MappingTable())
	}
	if wt, err := repoNilFuncs.Worktree(ctx); err != nil || wt != nil {
		t.Fatalf("Worktree on nil Registry = (%v, %v)", wt, err)
	}
	if err := repoNilFuncs.FetchPromised(ctx, pID); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("FetchPromised on nil PromisorFetcher = %v, want ErrCapabilityUnavailable", err)
	}
	cNil := mustPersistCommit(ctx, repoNilFuncs.Objects(), object.SHA1, "nil-funcs-ok")
	if _, err := repoNilFuncs.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("refs/heads/nil-funcs"), New: reference.SetDirect(cNil.ID())}},
	}); err != nil {
		t.Fatalf("Update on nil *Func options failed: %v", err)
	}
	if _, err := repoNilFuncs.ReachabilityRoots(ctx); err != nil {
		t.Fatalf("ReachabilityRoots on nil ExtraRootSources failed: %v", err)
	}
}

type closableObjStore struct {
	*memObjStore
	closes int
	err    error
}

func (c *closableObjStore) Close() error {
	c.closes++
	return c.err
}

type closableRefStore struct {
	reference.Store
	storeID reference.StoreID
	closes  int
	err     error
}

func (c *closableRefStore) StoreIdentity() reference.StoreID {
	if c.storeID.IsSet() {
		return c.storeID
	}
	if sir, ok := reference.UnwrapAs[reference.StoreIdentityReporter](c.Store); ok {
		return sir.StoreIdentity()
	}
	return reference.StoreID{}
}

func (c *closableRefStore) Close() error {
	c.closes++
	return c.err
}

type closableReaderDecorator struct {
	Base   object.Reader
	closes int
	err    error
}

func (c *closableReaderDecorator) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return c.Base.Object(ctx, id)
}

func (c *closableReaderDecorator) UnwrapStore() object.Reader {
	return c.Base
}

func (c *closableReaderDecorator) Close() error {
	c.closes++
	return c.err
}

type nonCompClosableObjStore struct {
	*memObjStore
	tag    []byte
	closes *int
}

func (c nonCompClosableObjStore) Close() error {
	*c.closes++
	return nil
}

type nonCompClosableRefStore struct {
	reference.Store
	tag    []byte
	closes *int
}

func (c nonCompClosableRefStore) Close() error {
	*c.closes++
	return nil
}

type nonCompClosableIdxStore struct {
	*memIdxStore
	tag    []byte
	closes *int
}

func (c nonCompClosableIdxStore) Close() error {
	*c.closes++
	return nil
}

type nonCompClosableWorkspace struct {
	*worktree.TreeWorkspace
	tag    []byte
	closes *int
}

func (c nonCompClosableWorkspace) Close() error {
	*c.closes++
	return nil
}

type nonCompClosableReaderDecorator struct {
	Base   object.Reader
	tag    []byte
	closes *int
}

func (c nonCompClosableReaderDecorator) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return c.Base.Object(ctx, id)
}

func (c nonCompClosableReaderDecorator) UnwrapStore() object.Reader {
	return c.Base
}

func (c nonCompClosableReaderDecorator) Close() error {
	*c.closes++
	return nil
}

type closableMappingTable struct {
	fixedMappingTable
	closes int
	err    error
}

func (c *closableMappingTable) Close() error {
	c.closes++
	return c.err
}

type closableIdxStore struct {
	*memIdxStore
	closes int
	err    error
}

func (c *closableIdxStore) Close() error {
	c.closes++
	return c.err
}

type closableWorkspace struct {
	*worktree.TreeWorkspace
	closes int
	err    error
}

func (c *closableWorkspace) Close() error {
	c.closes++
	return c.err
}

type closableStateSource struct {
	*worktree.MemStateSource
	closes int
	err    error
}

func (c *closableStateSource) Close() error {
	c.closes++
	return c.err
}

func TestRepositoryCloseLifecycle(t *testing.T) {
	t.Parallel()

	var nilRepo *repository.Repository
	if err := nilRepo.Close(); err != nil {
		t.Fatalf("nil Repository.Close() = %v, want nil", err)
	}

	errObj := errors.New("obj close boom")
	errRef := errors.New("ref close boom")
	errMap := errors.New("map close boom")
	errWrap := errors.New("reader wrap close boom")
	errWS := errors.New("ws close boom")
	errIdx := errors.New("idx close boom")
	errPriv := errors.New("priv ref close boom")
	errState := errors.New("state close boom")

	baseObjs := &closableObjStore{memObjStore: newMemObjStore(object.SHA1), err: errObj}
	valObjs := object.WrapValidator(baseObjs, object.ValidatorFunc(func(context.Context, object.Object) error { return nil }))

	sharedOwnerID := reference.NewStoreID()
	baseRefsBrick, _, _ := newMemRefStoreWithLog(object.SHA1)
	baseRefs := &closableRefStore{Store: baseRefsBrick, storeID: sharedOwnerID, err: errRef}
	valRefs := reference.WrapValidator(baseRefs, reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error { return nil }))

	privRefsBrick, _, _ := newMemRefStoreWithLog(object.SHA1)
	privRefs := &closableRefStore{Store: privRefsBrick, storeID: sharedOwnerID, err: errPriv}

	errPriv2 := errors.New("priv2 ref close boom")
	privRefs2Brick, _, _ := newMemRefStoreWithLog(object.SHA1)
	privRefs2 := &closableRefStore{Store: privRefs2Brick, storeID: sharedOwnerID, err: errPriv2}

	errWrapInner := errors.New("reader wrap inner close boom")
	wrapReaderInner := &closableReaderDecorator{err: errWrapInner}
	wrapReader := &closableReaderDecorator{err: errWrap}
	mt := &closableMappingTable{
		fixedMappingTable: fixedMappingTable{storageFmt: object.SHA1, compatFmt: object.SHA256},
		err:               errMap,
	}

	treeWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, baseObjs)
	if err != nil {
		t.Fatal(err)
	}
	mainWS := &closableWorkspace{TreeWorkspace: treeWS, err: errWS}
	mainIdxBase := &closableIdxStore{memIdxStore: newMemIdxStore(object.SHA1, index.New(object.SHA1), true), err: errIdx}
	mainIdx := index.WrapValidator(mainIdxBase, index.EntryValidatorFunc(func(string, object.Mode, index.Stage) error { return nil }))
	mainState := &closableStateSource{MemStateSource: worktree.NewMemStateSource(worktree.OperationSummary{}), err: errState}

	roReg := &memWorktreeRegistry{}
	repo, err := repository.New(valObjs, valRefs, repository.Options{
		Object: repository.ObjectOptions{
			WrapReader: func(r object.Reader) object.Reader {
				wrapReaderInner.Base = r
				wrapReader.Base = wrapReaderInner
				return wrapReader
			},
		},
		Registry:     roReg,
		MappingTable: mt,
		ImplicitHead: reference.MustNewName("HEAD"),
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}

	mainWT, err := worktree.OpenWithOptions(repo.Objects(), repo.References(), mainWS, mainIdx, worktree.Options{
		Path:    "/repo",
		HeadRef: reference.MustNewName("HEAD"),
		State:   mainState,
	})
	if err != nil {
		t.Fatal(err)
	}
	linkedPart := partition.New(valRefs, partition.Options{
		Private:      privRefs,
		PrivateNames: repository.DefaultPrivateReferenceMatcher(),
	})
	linkedGuarded, err := repo.WrapWorktreeReferences(linkedPart)
	if err != nil {
		t.Fatal(err)
	}
	linkedWT, err := worktree.OpenWithOptions(repo.Objects(), linkedGuarded, mainWS, mainIdx, worktree.Options{
		ID:      "wt1",
		Path:    "/repo-wt1",
		HeadRef: reference.MustNewName("HEAD"),
		State:   mainState,
	})
	if err != nil {
		t.Fatal(err)
	}
	linkedPart2 := partition.New(valRefs, partition.Options{
		Private:      privRefs2,
		PrivateNames: repository.DefaultPrivateReferenceMatcher(),
	})
	linkedGuarded2, err := repo.WrapWorktreeReferences(linkedPart2)
	if err != nil {
		t.Fatal(err)
	}
	linkedWT2, err := worktree.OpenWithOptions(repo.Objects(), linkedGuarded2, mainWS, mainIdx, worktree.Options{
		ID:      "wt2",
		Path:    "/repo-wt2",
		HeadRef: reference.MustNewName("HEAD"),
		State:   mainState,
	})
	if err != nil {
		t.Fatal(err)
	}
	roReg.main = mainWT
	roReg.linked = []*worktree.Worktree{linkedWT, linkedWT2}

	closeErr := repo.Close()
	for _, want := range []error{errObj, errRef, errMap, errWrap, errWrapInner, errWS, errIdx, errPriv, errPriv2, errState} {
		if !errors.Is(closeErr, want) {
			t.Fatalf("Repository.Close() = %v, missing %v", closeErr, want)
		}
	}
	if secondErr := repo.Close(); secondErr != nil {
		t.Fatalf("second idempotent Repository.Close() = %v, want nil", secondErr)
	}
	if baseObjs.closes != 1 || baseRefs.closes != 1 || mt.closes != 1 ||
		wrapReader.closes != 1 || wrapReaderInner.closes != 1 ||
		mainWS.closes != 1 || mainIdxBase.closes != 1 || privRefs.closes != 1 || privRefs2.closes != 1 || mainState.closes != 1 {
		t.Fatalf("shared closers were not closed exactly once: objs=%d refs=%d mt=%d wrap=%d wrapInner=%d ws=%d idx=%d priv=%d priv2=%d state=%d",
			baseObjs.closes, baseRefs.closes, mt.closes, wrapReader.closes, wrapReaderInner.closes,
			mainWS.closes, mainIdxBase.closes, privRefs.closes, privRefs2.closes, mainState.closes)
	}

	// Non-comparable value-type io.Closer implementations must be closed once (never double-closed or skipped).
	var ncObjCloses, ncRefCloses, ncPrivCloses, ncStandalonePrivCloses, ncWSCloses, ncIdxCloses, ncWrapCloses int
	ncObjs := nonCompClosableObjStore{memObjStore: newMemObjStore(object.SHA1), tag: []byte("o"), closes: &ncObjCloses}
	ncRefsBrick, _, _ := newMemRefStoreWithLog(object.SHA1)
	ncRefs := nonCompClosableRefStore{Store: ncRefsBrick, tag: []byte("r"), closes: &ncRefCloses}
	ncPrivBrick, _, _ := newMemRefStoreWithLog(object.SHA1)
	ncPriv := nonCompClosableRefStore{Store: ncPrivBrick, tag: []byte("p"), closes: &ncPrivCloses}
	ncStandaloneBrick, _, _ := newMemRefStoreWithLog(object.SHA1)
	ncStandalonePriv := nonCompClosableRefStore{Store: ncStandaloneBrick, tag: []byte("s"), closes: &ncStandalonePrivCloses}
	ncWS := nonCompClosableWorkspace{TreeWorkspace: treeWS, tag: []byte("w"), closes: &ncWSCloses}
	ncIdx := nonCompClosableIdxStore{memIdxStore: newMemIdxStore(object.SHA1, index.New(object.SHA1), true), tag: []byte("i"), closes: &ncIdxCloses}
	ncReg := &memWorktreeRegistry{}
	ncRepo, err := repository.New(
		ncObjs,
		ncRefs,
		repository.Options{
			Object: repository.ObjectOptions{
				WrapReader: func(r object.Reader) object.Reader {
					return nonCompClosableReaderDecorator{Base: r, tag: []byte("d"), closes: &ncWrapCloses}
				},
			},
			Registry: ncReg,
		},
	)
	if err != nil {
		t.Fatalf("repository.New(non-comparable): %v", err)
	}
	ncMainWT, err := worktree.OpenWithOptions(ncRepo.Objects(), ncRepo.References(), ncWS, ncIdx, worktree.Options{Path: "/nc"})
	if err != nil {
		t.Fatal(err)
	}
	ncLinkedPart := partition.New(ncRefs, partition.Options{
		Private:      ncPriv,
		PrivateNames: repository.DefaultPrivateReferenceMatcher(),
	})
	ncLinkedGuarded, err := ncRepo.WrapWorktreeReferences(ncLinkedPart)
	if err != nil {
		t.Fatal(err)
	}
	ncLinkedWT, err := worktree.OpenWithOptions(ncRepo.Objects(), ncLinkedGuarded, nil, nil, worktree.Options{ID: "nc-wt", Path: "/nc-wt"})
	if err != nil {
		t.Fatal(err)
	}
	ncStandaloneGuarded, err := ncRepo.WrapWorktreeReferences(ncStandalonePriv)
	if err != nil {
		t.Fatal(err)
	}
	ncStandaloneWT, err := worktree.OpenWithOptions(ncRepo.Objects(), ncStandaloneGuarded, nil, nil, worktree.Options{ID: "nc-wt2", Path: "/nc-wt2"})
	if err != nil {
		t.Fatal(err)
	}
	ncReg.main = ncMainWT
	ncReg.linked = []*worktree.Worktree{ncLinkedWT, ncStandaloneWT}
	if err := ncRepo.Close(); err != nil {
		t.Fatalf("ncRepo.Close(): %v", err)
	}
	if ncObjCloses != 1 || ncRefCloses != 1 || ncPrivCloses != 1 || ncStandalonePrivCloses != 1 || ncWSCloses != 1 || ncIdxCloses != 1 || ncWrapCloses != 1 {
		t.Fatalf("non-comparable closer counts = objs:%d refs:%d priv:%d standalonePriv:%d ws:%d idx:%d wrap:%d, want all 1",
			ncObjCloses, ncRefCloses, ncPrivCloses, ncStandalonePrivCloses, ncWSCloses, ncIdxCloses, ncWrapCloses)
	}
}
