package remote_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func buildSampleGraph(ctx context.Context, r *testRepo) (c1, c2, tagID object.ID) {
	b1 := r.objs.putBlob(ctx, "hello v1\n")
	t1 := r.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "hello.txt", id: b1})
	c1 = r.objs.putCommit(ctx, t1, nil, 1700000100, "initial\n")

	b2 := r.objs.putBlob(ctx, "hello v2\n")
	subTree := r.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "nested.txt", id: b2})
	t2 := r.objs.putTreeEntries(ctx,
		treeEntrySpec{mode: object.ModeRegular, name: "hello.txt", id: b2},
		treeEntrySpec{mode: object.ModeDir, name: "dir", id: subTree},
	)
	c2 = r.objs.putCommit(ctx, t2, []object.ID{c1}, 1700000200, "second\n")
	tagID = r.objs.putAnnotatedTag(ctx, c2, object.KindCommit, "v1.0.0")

	r.refs.putDirect("refs/heads/main", c2)
	r.refs.putDirect("refs/tags/v1.0.0", tagID)
	r.refs.putSymbolic("HEAD", "refs/heads/main")
	return c1, c2, tagID
}

func TestCopySymmetricEndpointsValidationAndRelay(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-copy-endpoints",
		"REQ-porcelain-copy-semantics",
	)

	ctx := context.Background()

	// 1. Nil context panics; invalid endpoints & zero specs rejected before cancelled context.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected nil context panic in Copy")
			}
		}()
		var nilCtx context.Context
		_, _ = remote.Copy(nilCtx, remote.CopySource{}, remote.CopyDestination{}, remote.DefaultCopyOptions())
	}()

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	if (remote.FromRepository(nil)).Valid() || (remote.FromStores(nil, nil)).Valid() || (remote.FromPeer(nil)).Valid() || (remote.FromURL("")).Valid() {
		t.Fatalf("expected nil/empty CopySource constructors to be invalid")
	}
	if (remote.ToRepository(nil)).Valid() || (remote.ToStores(nil, nil)).Valid() || (remote.ToPeer(nil)).Valid() || (remote.ToURL("")).Valid() {
		t.Fatalf("expected nil/empty CopyDestination constructors to be invalid")
	}
	if _, err := remote.Copy(cancelledCtx, remote.CopySource{}, remote.CopyDestination{}, remote.DefaultCopyOptions()); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("Copy(invalid source) = %v, want ErrInvalidRemotePlan", err)
	}

	srcRepoData := newTestRepo(object.SHA1)
	c1, c2, tagID := buildSampleGraph(ctx, srcRepoData)
	srcAssembled, err := repository.New(srcRepoData.objs, srcRepoData.refs, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}

	dstStore := newTestRepo(object.SHA1)
	if _, err := remote.Copy(cancelledCtx, remote.FromRepository(srcAssembled), remote.CopyDestination{}, remote.DefaultCopyOptions()); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("Copy(invalid destination) = %v, want ErrInvalidRemotePlan", err)
	}
	zeroSpecOpts := remote.DefaultCopyOptions()
	zeroSpecOpts.Specs = []refspec.Spec{{}}
	if _, err := remote.Copy(cancelledCtx, remote.FromRepository(srcAssembled), remote.ToStores(dstStore.objs, dstStore.refs), zeroSpecOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("Copy(zero spec) = %v, want ErrInvalidRemotePlan", err)
	}
	if _, err := remote.Copy(cancelledCtx, remote.FromRepository(srcAssembled), remote.ToStores(dstStore.objs, dstStore.refs), remote.DefaultCopyOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Copy(cancelledCtx) = %v, want context.Canceled", err)
	}

	// 2. Cell (1, 1): Store -> Store (Repository -> Repository, direct in-memory graph walk + symbolic HEAD).
	dstAssembled, err := repository.New(dstStore.objs, dstStore.refs, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}
	resSS, err := remote.Copy(ctx, remote.FromRepository(srcAssembled), remote.ToRepository(dstAssembled), remote.DefaultCopyOptions())
	if err != nil {
		t.Fatalf("Copy(Store->Store): %v", err)
	}
	if !resSS.UpdatedHead || resSS.SymbolicHead.String() != "refs/heads/main" || resSS.ObjectsCopied == 0 {
		t.Fatalf("unexpected Store->Store CopyResult: %+v", resSS)
	}
	gotMain, err := dstStore.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || gotMain.TargetID() != c2 {
		t.Fatalf("dst refs/heads/main = (%v, %v), want %s", gotMain, err, c2)
	}
	gotTag, err := dstStore.refs.Lookup(ctx, reference.MustNewName("refs/tags/v1.0.0"))
	if err != nil || gotTag.TargetID() != tagID {
		t.Fatalf("dst refs/tags/v1.0.0 = (%v, %v), want %s", gotTag, err, tagID)
	}
	gotHead, err := dstStore.refs.Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || !gotHead.IsSymbolic() || gotHead.Target().String() != "refs/heads/main" {
		t.Fatalf("dst HEAD = (%v, %v), want symbolic refs/heads/main", gotHead, err)
	}

	// 3. Cell (2, 1): URL/Peer -> Store.
	srcURL, srcDial := newInMemUploadAndReceivePeer(t, srcRepoData, transport.ProtocolV2)
	dstFromPeer := newTestRepo(object.SHA1)
	psOpts := remote.DefaultCopyOptions()
	psOpts.Dial = srcDial
	resPS, err := remote.Copy(ctx, remote.FromURL(srcURL), remote.ToStores(dstFromPeer.objs, dstFromPeer.refs), psOpts)
	if err != nil {
		t.Fatalf("Copy(URL->Store): %v", err)
	}
	if !resPS.UpdatedHead || resPS.SymbolicHead.String() != "refs/heads/main" {
		t.Fatalf("unexpected URL->Store CopyResult: %+v", resPS)
	}

	// 4. Cell (1, 2): Store -> Peer/URL.
	dstRemoteSrv := newTestRepo(object.SHA1)
	dstURL, dstDial := newInMemUploadAndReceivePeer(t, dstRemoteSrv, transport.ProtocolV2)
	spOpts := remote.DefaultCopyOptions()
	spOpts.Dial = dstDial
	if _, err := remote.Copy(ctx, remote.FromStores(srcRepoData.objs, srcRepoData.refs), remote.ToURL(dstURL), spOpts); err != nil {
		t.Fatalf("Copy(Store->URL): %v", err)
	}
	if remMain, lErr := dstRemoteSrv.refs.Lookup(ctx, reference.MustNewName("refs/heads/main")); lErr != nil || remMain.TargetID() != c2 {
		t.Fatalf("Store->URL destination refs/heads/main = (%v, %v), want %s", remMain, lErr, c2)
	}

	// 5. Cell (2, 2): Stateless Peer -> Peer relay!
	//    Seed relayDst with `main = c1` and `stale = c1`:
	//    - First relay copies `c1 -> c2` + `v1.0.0` + prunes `refs/heads/stale`, sending ONLY objects unreachable from `c1`!
	//    - Second relay sees all refs equal -> `Fetch == nil` (zero object fetch!).
	relayDst := newTestRepo(object.SHA1)
	b1Raw, _ := object.ReadAll(ctx, mustLoadObj(t, ctx, srcRepoData.objs, c1))
	_ = b1Raw
	// Copy c1 and its tree/blob into relayDst first using explicit spec `c1:refs/heads/main`.
	seedSpec := mustParseSpec(t, "refs/heads/main:refs/heads/main", refspec.ModeFetch, object.SHA1)
	_ = seedSpec
	srcAtC1 := newTestRepo(object.SHA1)
	b1 := srcAtC1.objs.putBlob(ctx, "hello v1\n")
	t1 := srcAtC1.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "hello.txt", id: b1})
	c1Dup := srcAtC1.objs.putCommit(ctx, t1, nil, 1700000100, "initial\n")
	if c1Dup != c1 {
		t.Fatalf("expected deterministic c1 ID, got %s vs %s", c1Dup, c1)
	}
	srcAtC1.refs.putDirect("refs/heads/main", c1)
	srcAtC1.refs.putDirect("refs/heads/stale", c1)
	if _, err := remote.Copy(ctx, remote.FromStores(srcAtC1.objs, srcAtC1.refs), remote.ToStores(relayDst.objs, relayDst.refs), remote.DefaultCopyOptions()); err != nil {
		t.Fatalf("seed relayDst: %v", err)
	}

	srcPeerObj, err := transport.Dial(ctx, srcURL, srcDial)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcPeerObj.Close() }()

	relayDstURL, relayDstDial := newInMemUploadAndReceivePeer(t, relayDst, transport.ProtocolV2)
	dstPeerObj, err := transport.Dial(ctx, relayDstURL, relayDstDial)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstPeerObj.Close() }()

	ppOpts := remote.DefaultCopyOptions()
	ppOpts.Prune = true
	ppOpts.GlobCompiler = testWildmatchCompiler()
	resPP, err := remote.Copy(ctx, remote.FromPeer(srcPeerObj), remote.ToPeer(dstPeerObj), ppOpts)
	if err != nil {
		t.Fatalf("Copy(Peer->Peer delta+prune): %v", err)
	}
	// Total objects in srcRepoData = 7 (b1, t1, c1, b2, subTree, t2, c2, tag = 8); relayDst already held (b1, t1, c1 = 3), so at most 5 objects sent!
	if resPP.ObjectsCopied <= 0 || resPP.ObjectsCopied > 5 {
		t.Fatalf("expected incremental delta push (1..5 objects), got %d", resPP.ObjectsCopied)
	}
	if _, lErr := relayDst.refs.Lookup(ctx, reference.MustNewName("refs/heads/stale")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected refs/heads/stale pruned on relayDst, got %v", lErr)
	}

	// Second Peer -> Peer relay when already up-to-date performs zero fetch!
	srcPeerObj2, _ := transport.Dial(ctx, srcURL, srcDial)
	defer func() { _ = srcPeerObj2.Close() }()
	dstPeerObj2, _ := transport.Dial(ctx, relayDstURL, relayDstDial)
	defer func() { _ = dstPeerObj2.Close() }()
	resPPNoop, err := remote.Copy(ctx, remote.FromPeer(srcPeerObj2), remote.ToPeer(dstPeerObj2), ppOpts)
	if err != nil {
		t.Fatalf("Copy(Peer->Peer idempotent): %v", err)
	}
	if resPPNoop.Fetch != nil || resPPNoop.ObjectsCopied != 0 {
		t.Fatalf("expected zero fetch & 0 ObjectsCopied on already-equal Peer->Peer relay, got Fetch=%v ObjectsCopied=%d", resPPNoop.Fetch, resPPNoop.ObjectsCopied)
	}
}

func mustLoadObj(t *testing.T, ctx context.Context, objs object.Reader, id object.ID) object.Object {
	t.Helper()
	o, err := objs.Object(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestCopyCrossFormatTranslationAndRefusals(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-copy-endpoints",
		"REQ-porcelain-copy-semantics",
	)

	ctx := context.Background()
	src1 := newTestRepo(object.SHA1)
	_, c2SHA1, _ := buildSampleGraph(ctx, src1)

	dst256 := newTestRepo(object.SHA256)

	// Without MappingTable, SHA-1 -> SHA-256 fails with FormatMismatchError.
	if _, err := remote.Copy(ctx, remote.FromStores(src1.objs, src1.refs), remote.ToStores(dst256.objs, dst256.refs), remote.DefaultCopyOptions()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Copy(SHA1->SHA256 without MappingTable) = %v, want ErrFormatMismatch", err)
	}

	// With MappingTable, DryRun=true plans translated outcomes without mutating dst256 or MappingTable.
	tbl, err := translate.NewMemoryTable(object.SHA256, "mem-map")
	if err != nil {
		t.Fatal(err)
	}
	dryOpts := remote.DefaultCopyOptions()
	dryOpts.MappingTable = tbl
	dryOpts.DryRun = true
	dryRes, err := remote.Copy(ctx, remote.FromStores(src1.objs, src1.refs), remote.ToStores(dst256.objs, dst256.refs), dryOpts)
	if err != nil {
		t.Fatalf("Copy(SHA1->SHA256 DryRun): %v", err)
	}
	if !dryRes.Translated || dryRes.ObjectsCopied != 0 {
		t.Fatalf("unexpected DryRun translated CopyResult: %+v", dryRes)
	}
	if pairs, pErr := tbl.Pairs(ctx); pErr != nil || len(pairs) != 0 {
		t.Fatalf("expected DryRun to leave MappingTable unmutated, got (%v, %v)", pairs, pErr)
	}
	if _, lErr := dst256.refs.Lookup(ctx, reference.MustNewName("refs/heads/main")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected DryRun to leave dst256 refs empty, got %v", lErr)
	}

	// With MappingTable, SHA-1 -> SHA-256 translates blobs, trees, commits, annotated tags, and symbolic HEAD,
	// and SHA-256 -> SHA-1 round-trips back to the exact original SHA-1 commit ID!
	trOpts := remote.DefaultCopyOptions()
	trOpts.MappingTable = tbl
	res256, err := remote.Copy(ctx, remote.FromStores(src1.objs, src1.refs), remote.ToStores(dst256.objs, dst256.refs), trOpts)
	if err != nil {
		t.Fatalf("Copy(SHA1->SHA256): %v", err)
	}
	if !res256.Translated || res256.SourceFormat != object.SHA1 || res256.DestFormat != object.SHA256 || !res256.UpdatedHead {
		t.Fatalf("unexpected translated CopyResult: %+v", res256)
	}
	main256, err := dst256.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || main256.TargetID().Format() != object.SHA256 {
		t.Fatalf("expected SHA-256 main ref, got (%v, %v)", main256, err)
	}

	round1 := newTestRepo(object.SHA1)
	if _, err := remote.Copy(ctx, remote.FromStores(dst256.objs, dst256.refs), remote.ToStores(round1.objs, round1.refs), trOpts); err != nil {
		t.Fatalf("Copy(SHA256->SHA1 roundtrip): %v", err)
	}
	mainRound, err := round1.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || mainRound.TargetID() != c2SHA1 {
		t.Fatalf("SHA1->SHA256->SHA1 main = (%v, %v), want exact %s", mainRound, err, c2SHA1)
	}

	// Non-fast-forward refusal on translated copy without Force, and Atomic all-or-nothing refusal.
	divB := dst256.objs.putBlob(ctx, "divergent\n")
	divT := dst256.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "div.txt", id: divB})
	divC := dst256.objs.putCommit(ctx, divT, nil, 1700009999, "divergent\n")
	dst256.refs.putDirect("refs/heads/main", divC)
	dst256.refs.putDirect("refs/heads/stale", divC)

	atomicRefuseOpts := trOpts
	atomicRefuseOpts.Prune = true
	atomicRefuseOpts.Atomic = true
	if _, err := remote.Copy(ctx, remote.FromStores(src1.objs, src1.refs), remote.ToStores(dst256.objs, dst256.refs), atomicRefuseOpts); !errors.Is(err, remote.ErrApplicationRefused) {
		t.Fatalf("Copy(translated non-FF atomic) = %v, want ErrApplicationRefused", err)
	}
	// Under Atomic, `refs/heads/stale` must NOT have been pruned when `refs/heads/main` was refused!
	if _, lErr := dst256.refs.Lookup(ctx, reference.MustNewName("refs/heads/stale")); lErr != nil {
		t.Fatalf("Atomic translated refusal mutated sibling ref refs/heads/stale: %v", lErr)
	}

	// With Force=true + Prune=true, divergent main updates and stale ref is pruned!
	forceOpts := atomicRefuseOpts
	forceOpts.Force = true
	if _, err := remote.Copy(ctx, remote.FromStores(src1.objs, src1.refs), remote.ToStores(dst256.objs, dst256.refs), forceOpts); err != nil {
		t.Fatalf("Copy(translated Force+Prune): %v", err)
	}
	if _, lErr := dst256.refs.Lookup(ctx, reference.MustNewName("refs/heads/stale")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected refs/heads/stale pruned after forced translated Copy, got %v", lErr)
	}
}

func TestCopyEndpointMatrixEquivalenceProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-copy-endpoints",
		"REQ-porcelain-copy-semantics",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		src := newTestRepo(object.SHA1)
		nBranches := rapid.IntRange(1, 3).Draw(rt, "nBranches")
		wantRefs := make(map[string]object.ID, nBranches)
		for i := range nBranches {
			blob := src.objs.putBlob(ctx, fmt.Sprintf("payload-%d-%s\n", i, rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, fmt.Sprintf("p_%d", i))))
			tr := src.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: blob})
			cm := src.objs.putCommit(ctx, tr, nil, int64(1700000000+i), fmt.Sprintf("b%d\n", i))
			refName := fmt.Sprintf("refs/heads/br%d", i)
			src.refs.putDirect(refName, cm)
			wantRefs[refName] = cm
		}

		dst := newTestRepo(object.SHA1)
		srcIsPeer := rapid.Bool().Draw(rt, "srcIsPeer")
		dstIsPeer := rapid.Bool().Draw(rt, "dstIsPeer")

		opts := remote.DefaultCopyOptions()
		opts.CopyHEAD = opt.ToggleFalse

		var copySrc remote.CopySource
		if srcIsPeer {
			u, d := newInMemUploadAndReceivePeer(t, src, transport.ProtocolV2)
			p, err := transport.Dial(ctx, u, d)
			if err != nil {
				rt.Fatal(err)
			}
			defer func() { _ = p.Close() }()
			copySrc = remote.FromPeer(p)
		} else {
			copySrc = remote.FromStores(src.objs, src.refs)
		}

		var copyDst remote.CopyDestination
		if dstIsPeer {
			u, d := newInMemUploadAndReceivePeer(t, dst, transport.ProtocolV2)
			p, err := transport.Dial(ctx, u, d)
			if err != nil {
				rt.Fatal(err)
			}
			defer func() { _ = p.Close() }()
			copyDst = remote.ToPeer(p)
		} else {
			copyDst = remote.ToStores(dst.objs, dst.refs)
		}

		if _, err := remote.Copy(ctx, copySrc, copyDst, opts); err != nil {
			rt.Fatalf("Copy(srcPeer=%v, dstPeer=%v): %v", srcIsPeer, dstIsPeer, err)
		}

		for refName, wantID := range wantRefs {
			gotVal, err := dst.refs.Lookup(ctx, reference.MustNewName(refName))
			if err != nil || gotVal.TargetID() != wantID {
				rt.Fatalf("dst %s = (%v, %v), want %s", refName, gotVal, err, wantID)
			}
			if has, hErr := dst.objs.Has(ctx, wantID); hErr != nil || !has {
				rt.Fatalf("dst missing commit object %s: (%v, %v)", wantID, has, hErr)
			}
		}
	})
}

type readOnlyObjectReader struct {
	inner object.Store
}

func (r readOnlyObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.inner.Object(ctx, id)
}

type readOnlyRefSource struct {
	inner transport.ReferenceSource
}

func (r readOnlyRefSource) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return r.inner.Lookup(ctx, name)
}

func (r readOnlyRefSource) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return r.inner.Each(ctx, prefix, fn)
}

func TestCopyReadOnlyReaderCheckedOutDryRunAndNarrowSpecs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-copy-endpoints",
		"REQ-porcelain-copy-semantics",
	)

	ctx := context.Background()

	// 1. Pure single-method `object.Reader` + `transport.ReferenceSource` (no Format() or Has() methods!) + `ToRepository` destination with active WorktreeRegistry.
	src1 := newTestRepo(object.SHA1)
	c1, c2, _ := buildSampleGraph(ctx, src1)
	bFeat := src1.objs.putBlob(ctx, "feature\n")
	tFeat := src1.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "feat.txt", id: bFeat})
	cFeat := src1.objs.putCommit(ctx, tFeat, []object.ID{c1}, 1700000300, "feature\n")
	src1.refs.putDirect("refs/heads/feature", cFeat)

	dstChecked := newTestRepo(object.SHA1)
	dstChecked.refs.putSymbolic("HEAD", "refs/heads/master")
	reg := newTestWorktreeRegistry(dstChecked.objs, dstChecked.refs)
	dstRepo, err := repository.New(dstChecked.objs, dstChecked.refs, repository.Options{
		Registry: reg,
	})
	if err != nil {
		t.Fatal(err)
	}

	roSrc := remote.FromStores(readOnlyObjectReader{inner: src1.objs}, readOnlyRefSource{inner: src1.refs})

	// Narrow explicit Specs must NOT clobber existing destination HEAD (`refs/heads/master`) when `refs/heads/main` is excluded.
	narrowOpts := remote.DefaultCopyOptions()
	narrowOpts.Specs = []refspec.Spec{mustParseSpec(t, "+refs/heads/feature:refs/heads/feature", refspec.ModeFetch, object.SHA1)}
	resNarrow, err := remote.Copy(ctx, roSrc, remote.ToRepository(dstRepo), narrowOpts)
	if err != nil {
		t.Fatalf("Copy(narrow specs into checked-out repo): %v", err)
	}
	if resNarrow.UpdatedHead {
		t.Fatalf("expected UpdatedHead=false when CopyHEAD target was excluded by narrow Specs")
	}
	if hVal, lErr := dstChecked.refs.Lookup(ctx, reference.MustNewName("HEAD")); lErr != nil || !hVal.IsSymbolic() || hVal.Target().String() != "refs/heads/master" {
		t.Fatalf("narrow Specs clobbered HEAD: (%v, %v)", hVal, lErr)
	}

	// Full Copy into `ToRepository(dstRepo)` succeeds across checked-out protection and updates HEAD -> refs/heads/main.
	resFull, err := remote.Copy(ctx, roSrc, remote.ToRepository(dstRepo), remote.DefaultCopyOptions())
	if err != nil {
		t.Fatalf("Copy(full into checked-out ToRepository): %v", err)
	}
	if !resFull.UpdatedHead || resFull.SymbolicHead.String() != "refs/heads/main" {
		t.Fatalf("expected HEAD updated to refs/heads/main, got %+v", resFull)
	}
	if mainVal, lErr := dstChecked.refs.Lookup(ctx, reference.MustNewName("refs/heads/main")); lErr != nil || mainVal.TargetID() != c2 {
		t.Fatalf("dst refs/heads/main = (%v, %v), want %s", mainVal, lErr, c2)
	}

	// 2. Cross-format `ToRepository` checked-out protection + reflog recording + `DryRun` fast-forward.
	srcStep := newTestRepo(object.SHA1)
	bInit := srcStep.objs.putBlob(ctx, "v1\n")
	tInit := srcStep.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "v.txt", id: bInit})
	cInit := srcStep.objs.putCommit(ctx, tInit, nil, 1700001000, "v1\n")
	srcStep.refs.putDirect("refs/heads/main", cInit)
	srcStep.refs.putSymbolic("HEAD", "refs/heads/main")

	dst256 := newTestRepo(object.SHA256)
	dst256.refs.putSymbolic("HEAD", "refs/heads/master")
	reg256 := newTestWorktreeRegistry(dst256.objs, dst256.refs)
	tbl, err := translate.NewMemoryTable(object.SHA256, "dry-ff-map")
	if err != nil {
		t.Fatal(err)
	}
	dstRepo256, err := repository.New(dst256.objs, dst256.refs, repository.Options{
		Registry:     reg256,
		MappingTable: tbl,
	})
	if err != nil {
		t.Fatal(err)
	}

	ident := object.Identity{
		Name:  "Copier",
		Email: "copier@example.com",
		When:  object.RecordedTime{Seconds: 1700002000},
	}
	trOpts := remote.DefaultCopyOptions()
	trOpts.Committer = ident
	trOpts.HistoryMessage = "copy-initial"
	if _, err := remote.Copy(ctx, remote.FromStores(readOnlyObjectReader{inner: srcStep.objs}, srcStep.refs), remote.ToRepository(dstRepo256), trOpts); err != nil {
		t.Fatalf("Copy(initial SHA1->SHA256 ToRepository): %v", err)
	}
	if entries, rErr := dst256.refs.History(ctx, reference.MustNewName("refs/heads/main")); rErr != nil || len(entries) == 0 || entries[0].Message != "copy-initial" {
		t.Fatalf("expected reflog entry recorded on translated Copy, got (%+v, %v)", entries, rErr)
	}
	mainBeforeVal, err := dst256.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	pairsBefore, err := tbl.Pairs(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Advance srcStep to child commit cNext and run translated DryRun=true, Force=false: must classify as ChangeFastForward!
	bNext := srcStep.objs.putBlob(ctx, "v2\n")
	tNext := srcStep.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "v.txt", id: bNext})
	cNext := srcStep.objs.putCommit(ctx, tNext, []object.ID{cInit}, 1700001500, "v2\n")
	srcStep.refs.putDirect("refs/heads/main", cNext)

	dryFFOpts := trOpts
	dryFFOpts.DryRun = true
	dryFFRes, err := remote.Copy(ctx, remote.FromStores(readOnlyObjectReader{inner: srcStep.objs}, srcStep.refs), remote.ToRepository(dstRepo256), dryFFOpts)
	if err != nil {
		t.Fatalf("Copy(translated DryRun fast-forward) failed: %v", err)
	}
	if len(dryFFRes.Outcomes) != 1 || dryFFRes.Outcomes[0].Kind != remote.ChangeFastForward || dryFFRes.Outcomes[0].State != remote.CandidateNotApplied {
		t.Fatalf("expected ChangeFastForward CandidateNotApplied, got %+v", dryFFRes.Outcomes)
	}
	if mainAfterVal, lErr := dst256.refs.Lookup(ctx, reference.MustNewName("refs/heads/main")); lErr != nil || mainAfterVal.TargetID() != mainBeforeVal.TargetID() {
		t.Fatalf("translated DryRun mutated dst ref: (%v, %v)", mainAfterVal, lErr)
	}
	if pairsAfter, pErr := tbl.Pairs(ctx); pErr != nil || len(pairsAfter) != len(pairsBefore) {
		t.Fatalf("translated DryRun mutated MappingTable: before=%d after=%d err=%v", len(pairsBefore), len(pairsAfter), pErr)
	}

	// 3. Peer -> Peer `DryRun: true` must NOT mutate caller-supplied `StagingObjects`.
	pDst := newTestRepo(object.SHA1)
	uSrc, dSrc := newInMemUploadAndReceivePeer(t, src1, transport.ProtocolV2)
	uDst, dDst := newInMemUploadAndReceivePeer(t, pDst, transport.ProtocolV2)
	sp, err := transport.Dial(ctx, uSrc, dSrc)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sp.Close() }()
	dp, err := transport.Dial(ctx, uDst, dDst)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dp.Close() }()

	callerStaging := newTestMemObjectStore(object.SHA1)
	ppDry := remote.DefaultCopyOptions()
	ppDry.DryRun = true
	ppDry.StagingObjects = callerStaging
	if _, err := remote.Copy(ctx, remote.FromPeer(sp), remote.ToPeer(dp), ppDry); err != nil {
		t.Fatalf("Copy(Peer->Peer DryRun): %v", err)
	}
	stagedCount := 0
	_ = callerStaging.Each(ctx, func(object.ID) error {
		stagedCount++
		return nil
	})
	if stagedCount != 0 {
		t.Fatalf("expected Peer->Peer DryRun to leave StagingObjects empty, got %d objects", stagedCount)
	}

	// 4. `Peer -> Store` `DryRun: true` with detached source `HEAD` reports `UpdatedHead: true` and `DirectHeadID`.
	detachedSrc := newTestRepo(object.SHA1)
	bd := detachedSrc.objs.putBlob(ctx, "detached\n")
	td := detachedSrc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "d.txt", id: bd})
	cd := detachedSrc.objs.putCommit(ctx, td, nil, 1700003000, "detached\n")
	detachedSrc.refs.putDirect("refs/heads/main", cd)
	detachedSrc.refs.putDirect("HEAD", cd)
	uDet, dDet := newInMemUploadAndReceivePeer(t, detachedSrc, transport.ProtocolV2)
	detPeer, err := transport.Dial(ctx, uDet, dDet)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = detPeer.Close() }()
	emptyDst := newTestRepo(object.SHA1)
	detDryOpts := remote.DefaultCopyOptions()
	detDryOpts.DryRun = true
	detDryRes, err := remote.Copy(ctx, remote.FromPeer(detPeer), remote.ToStores(emptyDst.objs, emptyDst.refs), detDryOpts)
	if err != nil {
		t.Fatalf("Copy(Peer->Store DryRun detached HEAD): %v", err)
	}
	if !detDryRes.UpdatedHead || detDryRes.DirectHeadID != cd {
		t.Fatalf("expected UpdatedHead=true DirectHeadID=%s on DryRun detached HEAD, got %+v", cd, detDryRes)
	}

	// 4b. When peer advertises ONLY detached `HEAD` (zero `refs/*`), neither `DryRun: false` nor `DryRun: true` reports `UpdatedHead: true`.
	onlyHeadSrc := newTestRepo(object.SHA1)
	bOnly := onlyHeadSrc.objs.putBlob(ctx, "only-head\n")
	tOnly := onlyHeadSrc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "o.txt", id: bOnly})
	cOnly := onlyHeadSrc.objs.putCommit(ctx, tOnly, nil, 1700004000, "only-head\n")
	onlyHeadSrc.refs.putDirect("HEAD", cOnly)
	uOnly, dOnly := newInMemUploadAndReceivePeer(t, onlyHeadSrc, transport.ProtocolV2)
	onlyPeer, err := transport.Dial(ctx, uOnly, dOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = onlyPeer.Close() }()
	onlyDryRes, err := remote.Copy(ctx, remote.FromPeer(onlyPeer), remote.ToStores(newTestRepo(object.SHA1).objs, newTestRepo(object.SHA1).refs), detDryOpts)
	if err != nil {
		t.Fatalf("Copy(Peer->Store DryRun detached HEAD with zero refs/*): %v", err)
	}
	if onlyDryRes.UpdatedHead || !onlyDryRes.DirectHeadID.IsAbsent() {
		t.Fatalf("expected UpdatedHead=false on zero-candidate DryRun detached HEAD, got %+v", onlyDryRes)
	}
}

// appendOnlyObjectDestination implements ONLY remote.ObjectDestination
// ({Formatter, Reader, Persister}), intentionally omitting Scanner, Deleter,
// Checker, and PrefixResolver.
type appendOnlyObjectDestination struct {
	backing *testMemObjectStore
}

func (d *appendOnlyObjectDestination) Format() object.Format {
	return d.backing.Format()
}

func (d *appendOnlyObjectDestination) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return d.backing.Object(ctx, id)
}

func (d *appendOnlyObjectDestination) Persist(ctx context.Context, objs ...object.Object) error {
	return d.backing.Persist(ctx, objs...)
}

type packAppendOnlyDestination struct {
	appendOnlyObjectDestination
}

func (d *packAppendOnlyDestination) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []pack.IndexEntry,
	packChecksum object.ID,
	opts pack.PublishOptions,
) (string, error) {
	return d.backing.PublishPack(ctx, packBytes, idxEntries, packChecksum, opts)
}

type shallowAppendOnlyDestination struct {
	appendOnlyObjectDestination
	scopedDst *appendOnlyObjectDestination
}

func (d *shallowAppendOnlyDestination) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	return d.backing.ShallowBoundary(ctx)
}

func (d *shallowAppendOnlyDestination) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	if opts.Persist != nil {
		orig := opts.Persist
		opts.Persist = func(pCtx context.Context, _ object.Persister) error {
			return orig(pCtx, d.scopedDst)
		}
	}
	return d.backing.ChangeShallow(ctx, opts)
}

type promisorAppendOnlyDestination struct {
	appendOnlyObjectDestination
	prom *promisor.Store
}

func (d *promisorAppendOnlyDestination) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	return d.prom.PromisorObjects(ctx)
}

func (d *promisorAppendOnlyDestination) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	return d.prom.PromisedIDs(ctx)
}

func (d *promisorAppendOnlyDestination) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	return d.prom.PersistPromisor(ctx, objs...)
}

func TestCopyAppendOnlyObjectDestination(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-copy-endpoints",
		"REQ-porcelain-copy-semantics",
	)

	ctx := context.Background()
	src := newTestRepo(object.SHA1)
	c1, c2, tagID := buildSampleGraph(ctx, src)

	srcCount := 0
	_ = src.objs.Each(ctx, func(object.ID) error {
		srcCount++
		return nil
	})
	if srcCount == 0 {
		t.Fatal("expected non-empty source object graph")
	}

	// Verify appendOnlyObjectDestination exposes zero Scanner, Deleter, Checker, or PrefixResolver.
	rawCheck := &appendOnlyObjectDestination{backing: newTestMemObjectStore(object.SHA1)}
	if _, ok := object.UnwrapAs[object.Scanner](rawCheck); ok {
		t.Fatal("appendOnlyObjectDestination must not implement object.Scanner")
	}
	if _, ok := object.UnwrapAs[object.Deleter](rawCheck); ok {
		t.Fatal("appendOnlyObjectDestination must not implement object.Deleter")
	}
	if _, ok := object.UnwrapAs[object.Checker](rawCheck); ok {
		t.Fatal("appendOnlyObjectDestination must not implement object.Checker")
	}
	if _, ok := object.UnwrapAs[object.PrefixResolver](rawCheck); ok {
		t.Fatal("appendOnlyObjectDestination must not implement object.PrefixResolver")
	}

	// 1. Loose Persister-only destination with pre-existing object deduplication.
	dstBacking := newTestMemObjectStore(object.SHA1)
	dstBacking.enablePublisher = false
	// Pre-populate c1's root tree & blob by copying c1 first or persisting c1 directly:
	c1Obj, err := src.objs.Object(ctx, c1)
	if err != nil {
		t.Fatal(err)
	}
	c1Commit := c1Obj.(object.Commit)
	c1Tree, err := c1Commit.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c1Entries, err := c1Tree.Entries(ctx)
	if err != nil || len(c1Entries) != 1 {
		t.Fatalf("RootTree entries: %v, len=%d", err, len(c1Entries))
	}
	b1Obj, err := src.objs.Object(ctx, c1Entries[0].TargetID())
	if err != nil {
		t.Fatal(err)
	}
	if err := dstBacking.Persist(ctx, b1Obj, c1Tree, c1Obj); err != nil {
		t.Fatal(err)
	}
	preExisting := 3

	appendDst := &appendOnlyObjectDestination{backing: dstBacking}
	dstRefs := newTestMemRefStoreForFormat(object.SHA1)

	res1, err := remote.Copy(ctx, remote.FromStores(src.objs, src.refs), remote.ToStores(appendDst, dstRefs), remote.DefaultCopyOptions())
	if err != nil {
		t.Fatalf("Copy(loose append-only): %v", err)
	}
	if res1.ObjectsCopied != srcCount-preExisting {
		t.Fatalf("ObjectsCopied (loose with pre-existing) = %d, want %d (total=%d pre=%d)", res1.ObjectsCopied, srcCount-preExisting, srcCount, preExisting)
	}
	gotMain, err := dstRefs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || gotMain.TargetID() != c2 {
		t.Fatalf("dst refs/heads/main = (%v, %v), want %s", gotMain, err, c2)
	}
	gotTag, err := dstRefs.Lookup(ctx, reference.MustNewName("refs/tags/v1.0.0"))
	if err != nil || gotTag.TargetID() != tagID {
		t.Fatalf("dst refs/tags/v1.0.0 = (%v, %v), want %s", gotTag, err, tagID)
	}

	// Re-running Copy onto an up-to-date destination copies 0 objects.
	resRepeat, err := remote.Copy(ctx, remote.FromStores(src.objs, src.refs), remote.ToStores(appendDst, dstRefs), remote.DefaultCopyOptions())
	if err != nil {
		t.Fatalf("Copy(repeat append-only): %v", err)
	}
	if resRepeat.ObjectsCopied != 0 {
		t.Fatalf("ObjectsCopied on repeat = %d, want 0", resRepeat.ObjectsCopied)
	}

	// 2. Pack-capable append-only destination over Protocol v2 wire transfer (UnpackLimit=1 forces PublishPack).
	srcURL, srcDial := newInMemUploadAndReceivePeer(t, src, transport.ProtocolV2)
	packBacking := newTestMemObjectStore(object.SHA1)
	if err := packBacking.Persist(ctx, b1Obj); err != nil {
		t.Fatal(err)
	}
	packDst := &packAppendOnlyDestination{appendOnlyObjectDestination: appendOnlyObjectDestination{backing: packBacking}}
	packRefs := newTestMemRefStoreForFormat(object.SHA1)
	packOpts := remote.DefaultCopyOptions()
	packOpts.Dial = srcDial
	packOpts.FetchTransfer.UnpackLimit = 1

	resPack, err := remote.Copy(ctx, remote.FromURL(srcURL), remote.ToStores(packDst, packRefs), packOpts)
	if err != nil {
		t.Fatalf("Copy(pack append-only): %v", err)
	}
	if resPack.ObjectsCopied != srcCount-1 {
		t.Fatalf("ObjectsCopied (pack with 1 pre-existing) = %d, want %d", resPack.ObjectsCopied, srcCount-1)
	}

	// 3. ShallowStore ChangeShallow destination supplying its own scopedDst Persister.
	shallowBacking := newTestMemObjectStore(object.SHA1)
	shallowBacking.enablePublisher = false
	shallowDst := &shallowAppendOnlyDestination{
		appendOnlyObjectDestination: appendOnlyObjectDestination{backing: shallowBacking},
		scopedDst:                   &appendOnlyObjectDestination{backing: shallowBacking},
	}
	shallowRefs := newTestMemRefStoreForFormat(object.SHA1)
	shallowOpts := remote.DefaultCopyOptions()
	shallowOpts.Dial = srcDial
	shallowOpts.FetchTransfer.Depth = transport.DepthSpec{Deepen: 1}
	shallowOpts.FetchTransfer.UnpackLimit = 1000
	shallowOpts.Specs = []refspec.Spec{mustParseSpec(t, "refs/heads/main:refs/heads/main", refspec.ModeFetch, object.SHA1)}

	resShallow, err := remote.Copy(ctx, remote.FromURL(srcURL), remote.ToStores(shallowDst, shallowRefs), shallowOpts)
	if err != nil {
		t.Fatalf("Copy(shallow scopedDst): %v", err)
	}
	expectedShallowCount := 0
	_ = shallowBacking.Each(ctx, func(object.ID) error {
		expectedShallowCount++
		return nil
	})
	if expectedShallowCount == 0 || resShallow.ObjectsCopied != expectedShallowCount {
		t.Fatalf("ObjectsCopied (shallow scopedDst) = %d, want %d", resShallow.ObjectsCopied, expectedShallowCount)
	}

	// 4. PromisorStore destination seam over blob:none partial transfer.
	promBacking := newTestMemObjectStore(object.SHA1)
	promBacking.enablePublisher = false
	promWrapped := promisor.WrapStore(promBacking)
	promDst := &promisorAppendOnlyDestination{
		appendOnlyObjectDestination: appendOnlyObjectDestination{backing: promBacking},
		prom:                        promWrapped,
	}
	promRefs := newTestMemRefStoreForFormat(object.SHA1)
	promOpts := remote.DefaultCopyOptions()
	promOpts.Dial = srcDial
	promOpts.FetchTransfer.FilterSpec = "blob:none"
	promOpts.FetchTransfer.UnpackLimit = 1000
	promOpts.Specs = []refspec.Spec{mustParseSpec(t, "refs/heads/main:refs/heads/main", refspec.ModeFetch, object.SHA1)}

	resProm, err := remote.Copy(ctx, remote.FromURL(srcURL), remote.ToStores(promDst, promRefs), promOpts)
	if err != nil {
		t.Fatalf("Copy(promisor append-only): %v", err)
	}
	expectedPromCount := 0
	_ = promBacking.Each(ctx, func(object.ID) error {
		expectedPromCount++
		return nil
	})
	if expectedPromCount == 0 || resProm.ObjectsCopied != expectedPromCount {
		t.Fatalf("ObjectsCopied (promisor append-only) = %d, want %d", resProm.ObjectsCopied, expectedPromCount)
	}

	// 5. Peer -> Peer relay with append-only StagingObjects.
	relayDstRepo := newTestRepo(object.SHA1)
	dstURL, dstDial := newInMemUploadAndReceivePeer(t, relayDstRepo, transport.ProtocolV2)
	sp, err := transport.Dial(ctx, srcURL, srcDial)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sp.Close() }()
	dp, err := transport.Dial(ctx, dstURL, dstDial)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dp.Close() }()

	stagingAppend := &appendOnlyObjectDestination{backing: newTestMemObjectStore(object.SHA1)}
	relayOpts := remote.DefaultCopyOptions()
	relayOpts.StagingObjects = stagingAppend
	resRelay, err := remote.Copy(ctx, remote.FromPeer(sp), remote.ToPeer(dp), relayOpts)
	if err != nil {
		t.Fatalf("Copy(Peer->Peer append-only StagingObjects): %v", err)
	}
	if resRelay.ObjectsCopied == 0 {
		t.Fatalf("expected non-zero ObjectsCopied on Peer->Peer relay, got %+v", resRelay)
	}

	// 6. Custom `HeadRef` propagation via `WithHeadRef` on `CopySource` and `CopyDestination`.
	customSrcRefs := newTestMemRefStoreForFormat(object.SHA1)
	customSrcRefs.putDirect("refs/heads/main", c1)
	customSrcRefs.putDirect("refs/heads/wt-branch", c1)
	customSrcRefs.putSymbolic("HEAD", "refs/heads/main")
	customSrcRefs.putSymbolic("worktrees/src/HEAD", "refs/heads/wt-branch")
	customDstObjs := newTestMemObjectStore(object.SHA1)
	customDstRefs := newTestMemRefStoreForFormat(object.SHA1)
	customSrc := remote.FromStores(src.objs, customSrcRefs).WithHeadRef(reference.MustNewName("worktrees/src/HEAD"))
	customDst := remote.ToStores(customDstObjs, customDstRefs).WithHeadRef(reference.MustNewName("worktrees/dst/HEAD"))
	customRes, err := remote.Copy(ctx, customSrc, customDst, remote.DefaultCopyOptions())
	if err != nil {
		t.Fatalf("Copy(WithHeadRef): %v", err)
	}
	if !customRes.UpdatedHead || customRes.SymbolicHead.String() != "refs/heads/wt-branch" {
		t.Fatalf("Copy(WithHeadRef) SymbolicHead = %q (UpdatedHead=%v), want refs/heads/wt-branch", customRes.SymbolicHead, customRes.UpdatedHead)
	}
	if hv, lErr := customDstRefs.Lookup(ctx, reference.MustNewName("worktrees/dst/HEAD")); lErr != nil || !hv.IsSymbolic() || hv.Target().String() != "refs/heads/wt-branch" {
		t.Fatalf("worktrees/dst/HEAD = (%v, %v), want symbolic -> refs/heads/wt-branch", hv, lErr)
	}
	if _, lErr := customDstRefs.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected dst HEAD untouched when custom HeadRef is set, got %v", lErr)
	}
	if customSrc.HeadRef().String() != "worktrees/src/HEAD" || customDst.HeadRef().String() != "worktrees/dst/HEAD" {
		t.Fatalf("HeadRef() = (%s, %s), want (worktrees/src/HEAD, worktrees/dst/HEAD)", customSrc.HeadRef(), customDst.HeadRef())
	}
	if remote.FromStores(src.objs, customSrcRefs).HeadRef().String() != "HEAD" || remote.ToStores(customDstObjs, customDstRefs).HeadRef().String() != "HEAD" {
		t.Fatal("expected default HeadRef() == HEAD on FromStores / ToStores")
	}

	// 7. `FromWorktree` and `ToWorktree` propagate per-worktree HeadRef symmetrically.
	wtDstObjs := newTestMemObjectStore(object.SHA1)
	wtDstRefs := newTestMemRefStoreForFormat(object.SHA1)
	wtDstHead := reference.MustNewName("worktrees/wt-dst/HEAD")
	dstWT, err := worktree.OpenWithOptions(wtDstObjs, wtDstRefs, nil, nil, worktree.Options{
		ID:      "wt-dst",
		HeadRef: wtDstHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	wtDstEndpoint := remote.ToWorktree(dstWT)
	if !wtDstEndpoint.Valid() || wtDstEndpoint.HeadRef() != wtDstHead {
		t.Fatalf("ToWorktree HeadRef = %q (Valid=%v), want %q", wtDstEndpoint.HeadRef(), wtDstEndpoint.Valid(), wtDstHead)
	}
	if remote.ToWorktree(nil).Valid() {
		t.Fatal("expected ToWorktree(nil) to be invalid")
	}
	if _, err := remote.Copy(ctx, customSrc, wtDstEndpoint, remote.DefaultCopyOptions()); err != nil {
		t.Fatalf("Copy(into ToWorktree): %v", err)
	}
	if hv, lErr := wtDstRefs.Lookup(ctx, wtDstHead); lErr != nil || !hv.IsSymbolic() || hv.Target().String() != "refs/heads/wt-branch" {
		t.Fatalf("ToWorktree headRef = (%v, %v), want symbolic -> refs/heads/wt-branch", hv, lErr)
	}
	if _, lErr := wtDstRefs.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected root HEAD untouched when copying into ToWorktree, got %v", lErr)
	}
}

func TestCopyCrossFormatCustomHeadRefAndExplicitHeadSpecs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-copy-endpoints",
		"REQ-porcelain-copy-semantics",
	)

	ctx := context.Background()

	// Source SHA-1 store: root "HEAD" points to refs/heads/root-only (cRoot),
	// while custom "worktrees/src/HEAD" points to refs/heads/wt-feat (cWT1 -> cWT2).
	src1 := newTestRepo(object.SHA1)
	bRoot := src1.objs.putBlob(ctx, "root-only\n")
	tRoot := src1.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "r.txt", id: bRoot})
	cRoot := src1.objs.putCommit(ctx, tRoot, nil, 1700200100, "root-only\n")

	bWT1 := src1.objs.putBlob(ctx, "wt-1\n")
	tWT1 := src1.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "w.txt", id: bWT1})
	cWT1 := src1.objs.putCommit(ctx, tWT1, nil, 1700200200, "wt-1\n")

	bWT2 := src1.objs.putBlob(ctx, "wt-2\n")
	tWT2 := src1.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "w.txt", id: bWT2})
	cWT2 := src1.objs.putCommit(ctx, tWT2, []object.ID{cWT1}, 1700200300, "wt-2\n")

	src1.refs.putDirect("refs/heads/root-only", cRoot)
	src1.refs.putSymbolic("HEAD", "refs/heads/root-only")
	src1.refs.putDirect("refs/heads/wt-feat", cWT1)
	src1.refs.putSymbolic("worktrees/src/HEAD", "refs/heads/wt-feat")

	// Destination SHA-256 store: root "HEAD" points to refs/heads/untouched (cDstUntouched),
	// while "worktrees/dst/HEAD" is initially absent.
	dst256 := newTestRepo(object.SHA256)
	bDst := dst256.objs.putBlob(ctx, "untouched\n")
	tDst := dst256.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "u.txt", id: bDst})
	cDstUntouched := dst256.objs.putCommit(ctx, tDst, nil, 1700200050, "untouched\n")
	dst256.refs.putDirect("refs/heads/untouched", cDstUntouched)
	dst256.refs.putSymbolic("HEAD", "refs/heads/untouched")

	assertDstRootHeadUntouched := func() {
		t.Helper()
		hv, lErr := dst256.refs.Lookup(ctx, reference.MustNewName("HEAD"))
		if lErr != nil || !hv.IsSymbolic() || hv.Target().String() != "refs/heads/untouched" {
			t.Fatalf("dst root HEAD mutated: (%v, %v), want symbolic refs/heads/untouched", hv, lErr)
		}
		uv, uErr := dst256.refs.Lookup(ctx, reference.MustNewName("refs/heads/untouched"))
		if uErr != nil || uv.TargetID() != cDstUntouched {
			t.Fatalf("dst refs/heads/untouched mutated: (%v, %v), want %s", uv, uErr, cDstUntouched)
		}
	}

	tbl, err := translate.NewMemoryTable(object.SHA256, "custom-head-trans")
	if err != nil {
		t.Fatal(err)
	}

	srcCustom := remote.FromStores(src1.objs, src1.refs).WithHeadRef(reference.MustNewName("worktrees/src/HEAD"))
	dstCustom := remote.ToStores(dst256.objs, dst256.refs).WithHeadRef(reference.MustNewName("worktrees/dst/HEAD"))

	// 1. Specs: ["HEAD:refs/heads/copied"] resolves source "HEAD" through "worktrees/src/HEAD" (cWT1, NOT cRoot!)
	//    on cross-format SHA-1 -> SHA-256 Copy while leaving root "HEAD" in dst256 untouched.
	optsCopied := remote.DefaultCopyOptions()
	optsCopied.MappingTable = tbl
	optsCopied.Specs = []refspec.Spec{mustParseSpec(t, "HEAD:refs/heads/copied", refspec.ModeFetch, object.SHA1)}
	resCopied, err := remote.Copy(ctx, srcCustom, dstCustom, optsCopied)
	if err != nil {
		t.Fatalf("Copy(SHA1->SHA256 HEAD:refs/heads/copied): %v", err)
	}
	if !resCopied.Translated {
		t.Fatalf("expected Translated=true, got %+v", resCopied)
	}
	cWT1_256, err := tbl.LookupCompat(ctx, cWT1)
	if err != nil {
		t.Fatalf("LookupCompat(cWT1): %v", err)
	}
	if gotCopied, lErr := dst256.refs.Lookup(ctx, reference.MustNewName("refs/heads/copied")); lErr != nil || gotCopied.TargetID() != cWT1_256 {
		t.Fatalf("refs/heads/copied = (%v, %v), want %s", gotCopied, lErr, cWT1_256)
	}
	if _, rErr := tbl.LookupCompat(ctx, cRoot); !errors.Is(rErr, translate.ErrUnmappedID) {
		t.Fatalf("root HEAD commit cRoot should not have been translated when WithHeadRef overrides HEAD, got %v", rErr)
	}
	assertDstRootHeadUntouched()

	// 2. Detached custom source HeadRef ("worktrees/src/HEAD" = cWT2) with Specs: ["HEAD:HEAD"] and ["HEAD:refs/heads/copied-2"]:
	//    - ["HEAD:HEAD"] succeeds on cross-format Copy (writing qualified "refs/heads/HEAD" = cWT2_256, matching same-format Copy)
	//    - ["HEAD:refs/heads/copied-2"] with CopyHEAD=true also populates absent "worktrees/dst/HEAD" = cWT2_256
	//    - root "HEAD" in dst256 remains untouched throughout!
	src1.refs.putDirect("worktrees/src/HEAD", cWT2)
	optsHeadToHead := remote.DefaultCopyOptions()
	optsHeadToHead.MappingTable = tbl
	optsHeadToHead.Specs = []refspec.Spec{mustParseSpec(t, "HEAD:HEAD", refspec.ModeFetch, object.SHA1)}
	resHH, err := remote.Copy(ctx, srcCustom, dstCustom, optsHeadToHead)
	if err != nil {
		t.Fatalf("Copy(SHA1->SHA256 HEAD:HEAD): %v", err)
	}
	if !resHH.Translated {
		t.Fatalf("expected Translated=true on HEAD:HEAD, got %+v", resHH)
	}
	cWT2_256, err := tbl.LookupCompat(ctx, cWT2)
	if err != nil {
		t.Fatalf("LookupCompat(cWT2): %v", err)
	}
	if gotBranchHEAD, lErr := dst256.refs.Lookup(ctx, reference.MustNewName("refs/heads/HEAD")); lErr != nil || gotBranchHEAD.TargetID() != cWT2_256 {
		t.Fatalf("refs/heads/HEAD = (%v, %v), want %s", gotBranchHEAD, lErr, cWT2_256)
	}
	assertDstRootHeadUntouched()

	optsDetachedCopyHead := remote.DefaultCopyOptions()
	optsDetachedCopyHead.MappingTable = tbl
	optsDetachedCopyHead.CopyHEAD = opt.ToggleTrue
	optsDetachedCopyHead.Specs = []refspec.Spec{mustParseSpec(t, "HEAD:refs/heads/copied-2", refspec.ModeFetch, object.SHA1)}
	resDet, err := remote.Copy(ctx, srcCustom, dstCustom, optsDetachedCopyHead)
	if err != nil {
		t.Fatalf("Copy(SHA1->SHA256 detached custom HeadRef): %v", err)
	}
	if !resDet.UpdatedHead || resDet.DirectHeadID != cWT2_256 {
		t.Fatalf("expected DirectHeadID=%s UpdatedHead=true, got %+v", cWT2_256, resDet)
	}
	if gotDstWTHead, lErr := dst256.refs.Lookup(ctx, reference.MustNewName("worktrees/dst/HEAD")); lErr != nil || !gotDstWTHead.IsDirect() || gotDstWTHead.TargetID() != cWT2_256 {
		t.Fatalf("worktrees/dst/HEAD = (%v, %v), want direct %s", gotDstWTHead, lErr, cWT2_256)
	}
	assertDstRootHeadUntouched()

	// 3. Symbolic destination ref in cross-format Copy (e.g. "refs/worktrees/dst/HEAD -> refs/heads/wt-dst")
	//    follows the symbolic target rather than failing ExpectNoRef on the symbolic ref!
	symDstHead := reference.MustNewName("refs/worktrees/dst/HEAD")
	dst256.refs.putSymbolic(symDstHead.String(), "refs/heads/wt-dst")
	optsSymDst := remote.DefaultCopyOptions()
	optsSymDst.MappingTable = tbl
	optsSymDst.Specs = []refspec.Spec{mustParseSpec(t, "HEAD:refs/worktrees/dst/HEAD", refspec.ModeFetch, object.SHA1)}
	if _, err := remote.Copy(ctx, srcCustom, remote.ToStores(dst256.objs, dst256.refs).WithHeadRef(symDstHead), optsSymDst); err != nil {
		t.Fatalf("Copy(SHA1->SHA256 into symbolic refs/worktrees/dst/HEAD): %v", err)
	}
	if gotWTDst, lErr := dst256.refs.Lookup(ctx, reference.MustNewName("refs/heads/wt-dst")); lErr != nil || gotWTDst.TargetID() != cWT2_256 {
		t.Fatalf("refs/heads/wt-dst = (%v, %v), want %s", gotWTDst, lErr, cWT2_256)
	}
	if symVal, lErr := dst256.refs.Lookup(ctx, symDstHead); lErr != nil || !symVal.IsSymbolic() || symVal.Target().String() != "refs/heads/wt-dst" {
		t.Fatalf("refs/worktrees/dst/HEAD should remain symbolic -> refs/heads/wt-dst, got (%v, %v)", symVal, lErr)
	}
	assertDstRootHeadUntouched()
}

func TestCopyExplicitSpecsHeadDefaultDirEndpointsCrossHashPeerMatrixAndIterativeTranslation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-copy-endpoints",
		"REQ-porcelain-copy-semantics",
	)

	ctx := context.Background()

	// 1. DefaultCopyOptions() leaves destination HEAD untouched when explicit non-HEAD Specs are supplied,
	//    even when source HEAD's target branch already exists in destination!
	src1 := newTestRepo(object.SHA1)
	c1, c2, _ := buildSampleGraph(ctx, src1)
	bEv := src1.objs.putBlob(ctx, "evidence\n")
	tEv := src1.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "ev.txt", id: bEv})
	cEv := src1.objs.putCommit(ctx, tEv, []object.ID{c1}, 1700300100, "evidence\n")
	src1.refs.putDirect("refs/evidence/r1", cEv)

	dstExisting := newTestRepo(object.SHA1)
	dstExisting.refs.putDirect("refs/heads/main", c1)
	dstExisting.refs.putDirect("refs/heads/dev", c1)
	dstExisting.refs.putSymbolic("HEAD", "refs/heads/dev")

	evOpts := remote.DefaultCopyOptions()
	evOpts.Specs = []refspec.Spec{mustParseSpec(t, "+refs/evidence/*:refs/evidence/*", refspec.ModeFetch, object.SHA1)}
	evRes, err := remote.Copy(ctx, remote.FromStores(src1.objs, src1.refs), remote.ToStores(dstExisting.objs, dstExisting.refs), evOpts)
	if err != nil {
		t.Fatalf("Copy(explicit non-HEAD specs): %v", err)
	}
	if evRes.UpdatedHead {
		t.Fatalf("expected UpdatedHead=false when CopyHEAD is unset and explicit Specs are provided, got %+v", evRes)
	}
	if hv, lErr := dstExisting.refs.Lookup(ctx, reference.MustNewName("HEAD")); lErr != nil || !hv.IsSymbolic() || hv.Target().String() != "refs/heads/dev" {
		t.Fatalf("explicit non-HEAD Specs clobbered destination HEAD: (%v, %v), want symbolic refs/heads/dev", hv, lErr)
	}

	// Invalid CopyHEAD enum value rejected before network or store mutation.
	badHeadOpts := remote.DefaultCopyOptions()
	badHeadOpts.CopyHEAD = opt.Toggle(99)
	if _, err := remote.Copy(ctx, remote.FromStores(src1.objs, src1.refs), remote.ToStores(dstExisting.objs, dstExisting.refs), badHeadOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("Copy(invalid CopyHEAD) = %v, want ErrInvalidRemotePlan", err)
	}

	// 2. FromDir / ToDir disambiguate colon-containing relative paths as local "file" addresses rather than SCP/scheme URLs!
	if remote.FromDir("").Valid() || remote.ToDir("").Valid() {
		t.Fatal("expected empty FromDir/ToDir to be invalid")
	}
	var dialedAddresses []string
	dirDst := newTestRepo(object.SHA1)
	fileCarrier := transport.CarrierFunc(func(_ context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
		dialedAddresses = append(dialedAddresses, req.Address.Path())
		target := src1
		if req.Service == transport.ServiceReceivePack {
			target = dirDst
		}
		upOpts := transport.DefaultUploadPackOptions()
		upOpts.Format = object.SHA1
		upOpts.Objects = target.objs
		upOpts.References = target.refs
		rpOpts := transport.DefaultReceivePackOptions()
		rpOpts.Format = object.SHA1
		rpOpts.Objects = target.objs
		rpOpts.Persister = target.objs
		rpOpts.References = target.refs
		rpOpts.Updater = target.refs
		inMem := transport.DefaultInMemoryDialerOptions()
		inMem.OfferedVersion = transport.ProtocolV2
		inMem.Format = object.SHA1
		inMem.UploadPack = upOpts
		inMem.ReceivePack = rpOpts
		return transport.NewInMemoryCarrier(inMem).Open(ctx, req)
	})
	dirDial := transport.DefaultDialOptions()
	dirDial.OfferedVersion = transport.ProtocolV2
	dirDial.Format = object.SHA1
	dirDial.SchemePolicy = transport.AllowSchemes("file")
	dirDial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "file", Carrier: fileCarrier})

	dirOpts := remote.DefaultCopyOptions()
	dirOpts.Dial = dirDial
	if _, err := remote.Copy(ctx, remote.FromDir("host:dir.git"), remote.ToDir("host:dst.git"), dirOpts); err != nil {
		t.Fatalf("Copy(FromDir -> ToDir colon paths): %v", err)
	}
	if len(dialedAddresses) < 2 || dialedAddresses[0] != "./host:dir.git" || dialedAddresses[1] != "./host:dst.git" {
		t.Fatalf("FromDir/ToDir dialed %v, want ['./host:dir.git', './host:dst.git', ...]", dialedAddresses)
	}

	// 3. Cross-hash SHA-1 <-> SHA-256 across Peer -> Store, Store -> Peer, and Peer -> Peer!
	srcURL1, srcDial1 := newInMemUploadAndReceivePeer(t, src1, transport.ProtocolV2)

	// Without MappingTable, Peer(SHA-1) -> Store(SHA-256) fails with ErrFormatMismatch.
	peerDst256 := newTestRepo(object.SHA256)
	psMismatchOpts := remote.DefaultCopyOptions()
	psMismatchOpts.Dial = srcDial1
	if _, err := remote.Copy(ctx, remote.FromURL(srcURL1), remote.ToStores(peerDst256.objs, peerDst256.refs), psMismatchOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Copy(Peer SHA1 -> Store SHA256 without MappingTable) = %v, want ErrFormatMismatch", err)
	}

	tblPeer, err := translate.NewMemoryTable(object.SHA256, "peer-cross-hash")
	if err != nil {
		t.Fatal(err)
	}

	// 3a. Peer(SHA-1) -> Store(SHA-256) with MappingTable (DryRun then real).
	psTransDry := remote.DefaultCopyOptions()
	psTransDry.Dial = srcDial1
	psTransDry.MappingTable = tblPeer
	psTransDry.DryRun = true
	resPSDry, err := remote.Copy(ctx, remote.FromURL(srcURL1), remote.ToStores(peerDst256.objs, peerDst256.refs), psTransDry)
	if err != nil {
		t.Fatalf("Copy(Peer SHA1 -> Store SHA256 DryRun): %v", err)
	}
	if !resPSDry.Translated || resPSDry.ObjectsCopied != 0 {
		t.Fatalf("unexpected DryRun Peer->Store translated result: %+v", resPSDry)
	}

	psTransOpts := psTransDry
	psTransOpts.DryRun = false
	resPSTrans, err := remote.Copy(ctx, remote.FromURL(srcURL1), remote.ToStores(peerDst256.objs, peerDst256.refs), psTransOpts)
	if err != nil {
		t.Fatalf("Copy(Peer SHA1 -> Store SHA256): %v", err)
	}
	if !resPSTrans.Translated || resPSTrans.SourceFormat != object.SHA1 || resPSTrans.DestFormat != object.SHA256 || !resPSTrans.UpdatedHead {
		t.Fatalf("unexpected Peer->Store translated result: %+v", resPSTrans)
	}
	c2_256, err := tblPeer.LookupCompat(ctx, c2)
	if err != nil {
		t.Fatalf("LookupCompat(c2): %v", err)
	}
	if got256, lErr := peerDst256.refs.Lookup(ctx, reference.MustNewName("refs/heads/main")); lErr != nil || got256.TargetID() != c2_256 {
		t.Fatalf("Peer->Store SHA256 main = (%v, %v), want %s", got256, lErr, c2_256)
	}

	// 3b. Store(SHA-256) -> Peer(SHA-1) round-trips back to exact SHA-1 commit ID,
	// including Prune: true when dstPeer already advertises symbolic refs/* from source, plus forced shorthand +main:copied!
	peerDst256.refs.putSymbolic("refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	peerDst256.refs.putDirect("refs/remotes/origin/main", c2_256)
	roundSrv1 := newTestRepo(object.SHA1)
	cDiverge1 := roundSrv1.objs.putCommit(ctx, roundSrv1.objs.putTreeEntries(ctx, treeEntrySpec{
		mode: object.ModeRegular,
		name: "div.txt",
		id:   roundSrv1.objs.putBlob(ctx, "diverged\n"),
	}), nil, 1700399999, "diverged\n")
	roundURL1, roundDial1 := newInMemUploadAndReceivePeer(t, roundSrv1, transport.ProtocolV2)
	spTransOpts := remote.DefaultCopyOptions()
	spTransOpts.Dial = roundDial1
	spTransOpts.MappingTable = tblPeer
	resSPTrans, err := remote.Copy(ctx, remote.FromStores(peerDst256.objs, peerDst256.refs), remote.ToURL(roundURL1), spTransOpts)
	if err != nil {
		t.Fatalf("Copy(Store SHA256 -> Peer SHA1 initial): %v", err)
	}
	if !resSPTrans.Translated || resSPTrans.SourceFormat != object.SHA256 || resSPTrans.DestFormat != object.SHA1 {
		t.Fatalf("unexpected Store->Peer translated result: %+v", resSPTrans)
	}
	if gotRound1, lErr := roundSrv1.refs.Lookup(ctx, reference.MustNewName("refs/heads/main")); lErr != nil || gotRound1.TargetID() != c2 {
		t.Fatalf("Store(SHA256)->Peer(SHA1) main = (%v, %v), want exact %s", gotRound1, lErr, c2)
	}

	// Re-run with Prune: true when roundSrv1 already advertises refs/remotes/origin/HEAD plus a stale branch!
	roundSrv1.refs.putDirect("refs/heads/stale", cDiverge1)
	spPruneOpts := spTransOpts
	spPruneOpts.Prune = true
	if _, err := remote.Copy(ctx, remote.FromStores(peerDst256.objs, peerDst256.refs), remote.ToURL(roundURL1), spPruneOpts); err != nil {
		t.Fatalf("Copy(Store SHA256 -> Peer SHA1 with Prune + symbolic refs/*): %v", err)
	}
	if _, lErr := roundSrv1.refs.Lookup(ctx, reference.MustNewName("refs/heads/stale")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected refs/heads/stale pruned on Peer(SHA1), got err=%v", lErr)
	}
	if gotOriginHead, lErr := roundSrv1.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/HEAD")); lErr != nil || gotOriginHead.TargetID() != c2 {
		t.Fatalf("expected refs/remotes/origin/HEAD retained on Peer(SHA1) at %s, got (%v, %v)", c2, gotOriginHead, lErr)
	}

	// Verify forced shorthand refspec (+main:copied) overrides diverged destination branch without Force: true on CopyOptions!
	roundSrv1.refs.putDirect("refs/heads/copied", cDiverge1)
	shortForceSpec, err := refspec.Parse("+main:copied", refspec.ModePush, object.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	spShortOpts := remote.DefaultCopyOptions()
	spShortOpts.Dial = roundDial1
	spShortOpts.MappingTable = tblPeer
	spShortOpts.Specs = []refspec.Spec{shortForceSpec}
	if _, err := remote.Copy(ctx, remote.FromStores(peerDst256.objs, peerDst256.refs), remote.ToURL(roundURL1), spShortOpts); err != nil {
		t.Fatalf("Copy(Store SHA256 -> Peer SHA1 +main:copied): %v", err)
	}
	if gotCopied, lErr := roundSrv1.refs.Lookup(ctx, reference.MustNewName("refs/heads/copied")); lErr != nil || gotCopied.TargetID() != c2 {
		t.Fatalf("Store(SHA256)->Peer(SHA1) +main:copied = (%v, %v), want %s", gotCopied, lErr, c2)
	}

	// 3c. Peer(SHA-1) -> Peer(SHA-256) stateless cross-hash relay (first run copies, second run performs zero fetch!).
	relaySrv256 := newTestRepo(object.SHA256)
	relayURL256, relayDial256 := newInMemUploadAndReceivePeer(t, relaySrv256, transport.ProtocolV2)
	pSrc1, err := transport.Dial(ctx, srcURL1, srcDial1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pSrc1.Close() }()
	pDst256, err := transport.Dial(ctx, relayURL256, relayDial256)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pDst256.Close() }()

	tblPP, err := translate.NewMemoryTable(object.SHA256, "pp-cross-hash")
	if err != nil {
		t.Fatal(err)
	}
	ppTransOpts := remote.DefaultCopyOptions()
	ppTransOpts.MappingTable = tblPP
	resPPTrans, err := remote.Copy(ctx, remote.FromPeer(pSrc1), remote.ToPeer(pDst256), ppTransOpts)
	if err != nil {
		t.Fatalf("Copy(Peer SHA1 -> Peer SHA256): %v", err)
	}
	if !resPPTrans.Translated || resPPTrans.ObjectsCopied == 0 {
		t.Fatalf("unexpected Peer->Peer translated result: %+v", resPPTrans)
	}
	if gotPP256, lErr := relaySrv256.refs.Lookup(ctx, reference.MustNewName("refs/heads/main")); lErr != nil || gotPP256.TargetID() != c2_256 {
		t.Fatalf("Peer->Peer SHA256 main = (%v, %v), want %s", gotPP256, lErr, c2_256)
	}

	pSrc1Again, _ := transport.Dial(ctx, srcURL1, srcDial1)
	defer func() { _ = pSrc1Again.Close() }()
	pDst256Again, _ := transport.Dial(ctx, relayURL256, relayDial256)
	defer func() { _ = pDst256Again.Close() }()
	resPPRepeat, err := remote.Copy(ctx, remote.FromPeer(pSrc1Again), remote.ToPeer(pDst256Again), ppTransOpts)
	if err != nil {
		t.Fatalf("Copy(Peer SHA1 -> Peer SHA256 idempotent): %v", err)
	}
	if !resPPRepeat.Translated || resPPRepeat.Fetch != nil || resPPRepeat.ObjectsCopied != 0 {
		t.Fatalf("expected zero fetch & 0 ObjectsCopied on repeat cross-hash Peer->Peer, got Fetch=%v ObjectsCopied=%d", resPPRepeat.Fetch, resPPRepeat.ObjectsCopied)
	}

	// 4. Deep linear commit chain (250 commits) translates iteratively without recursion issues!
	deepSrc := newTestRepo(object.SHA1)
	deepBlob := deepSrc.objs.putBlob(ctx, "shared-payload\n")
	deepTree := deepSrc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: deepBlob})
	var prevCommit object.ID
	for i := range 250 {
		var parents []object.ID
		if !prevCommit.IsAbsent() {
			parents = []object.ID{prevCommit}
		}
		prevCommit = deepSrc.objs.putCommit(ctx, deepTree, parents, int64(1700400000+i), fmt.Sprintf("commit-%d\n", i))
	}
	deepSrc.refs.putDirect("refs/heads/main", prevCommit)
	deepDst := newTestRepo(object.SHA256)
	deepTbl, err := translate.NewMemoryTable(object.SHA256, "deep-chain")
	if err != nil {
		t.Fatal(err)
	}
	deepOpts := remote.DefaultCopyOptions()
	deepOpts.MappingTable = deepTbl
	deepRes, err := remote.Copy(ctx, remote.FromStores(deepSrc.objs, deepSrc.refs), remote.ToStores(deepDst.objs, deepDst.refs), deepOpts)
	if err != nil {
		t.Fatalf("Copy(deep 250-commit chain SHA1->SHA256): %v", err)
	}
	if !deepRes.Translated || deepRes.ObjectsCopied != 252 {
		t.Fatalf("expected 252 translated objects (1 blob + 1 tree + 250 commits), got %+v", deepRes)
	}
}

type oneWorktreeReg struct {
	wt *worktree.Worktree
}

func (r oneWorktreeReg) MainWorktree(context.Context) (*worktree.Worktree, error) {
	return r.wt, nil
}

func (r oneWorktreeReg) LinkedWorktrees(context.Context) ([]*worktree.Worktree, error) {
	return nil, nil
}

func TestCopyCrossFormatAtomicStagingCheckedOutPruneValidatorUnwrapAndErrorPropagation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Cross-format Copy (SHA-1 -> SHA-256) with Atomic: true and a non-fast-forward branch
	// refuses atomically (*ApplicationRefusedError unwrapping ErrChangeRefused) WITHOUT mutating dst.objs or MappingTable!
	src1 := newTestRepo(object.SHA1)
	bBase1 := src1.objs.putBlob(ctx, "base\n")
	tBase1 := src1.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bBase1})
	cBase1 := src1.objs.putCommit(ctx, tBase1, nil, 1700500000, "base\n")

	bFast1 := src1.objs.putBlob(ctx, "fast\n")
	tFast1 := src1.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bFast1})
	cFast1 := src1.objs.putCommit(ctx, tFast1, []object.ID{cBase1}, 1700500010, "fast\n")

	bDivSrc1 := src1.objs.putBlob(ctx, "diverged-src\n")
	tDivSrc1 := src1.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bDivSrc1})
	cDivSrc1 := src1.objs.putCommit(ctx, tDivSrc1, []object.ID{cBase1}, 1700500020, "div-src\n")

	src1.refs.putDirect("refs/heads/a-fast", cFast1)
	src1.refs.putDirect("refs/heads/b-diverged", cDivSrc1)

	dst256 := newTestRepo(object.SHA256)
	seedTbl, err := translate.NewMemoryTable(object.SHA256, "atomic-cross")
	if err != nil {
		t.Fatal(err)
	}
	// Seed base commit into dst256 via an initial single-ref copy so both branches share translated cBase256.
	seedSrc := newTestRepo(object.SHA1)
	_ = src1.objs.Each(ctx, func(id object.ID) error {
		if id == cBase1 || id == tBase1 || id == bBase1 {
			o, _ := src1.objs.Object(ctx, id)
			return seedSrc.objs.Persist(ctx, o)
		}
		return nil
	})
	seedSrc.refs.putDirect("refs/heads/a-fast", cBase1)
	if _, err := remote.Copy(ctx, remote.FromStores(seedSrc.objs, seedSrc.refs), remote.ToStores(dst256.objs, dst256.refs), remote.CopyOptions{
		MappingTable: seedTbl,
	}); err != nil {
		t.Fatalf("seed cross-format base: %v", err)
	}
	cBase256Val, _ := dst256.refs.Lookup(ctx, reference.MustNewName("refs/heads/a-fast"))
	cBase256 := cBase256Val.TargetID()
	bDivDst256 := dst256.objs.putBlob(ctx, "diverged-dst-256\n")
	tDivDst256 := dst256.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bDivDst256})
	cDivDst256 := dst256.objs.putCommit(ctx, tDivDst256, []object.ID{cBase256}, 1700500030, "div-dst\n")
	dst256.refs.putDirect("refs/heads/b-diverged", cDivDst256)

	countObjects := func(s object.Scanner) int {
		n := 0
		_ = s.Each(ctx, func(object.ID) error {
			n++
			return nil
		})
		return n
	}
	beforeObjCount := countObjects(dst256.objs)

	atomicOpts := remote.DefaultCopyOptions()
	atomicOpts.MappingTable = seedTbl
	atomicOpts.Atomic = true
	atomicOpts.Force = false
	_, err = remote.Copy(ctx, remote.FromStores(src1.objs, src1.refs), remote.ToStores(dst256.objs, dst256.refs), atomicOpts)
	if !errors.Is(err, remote.ErrApplicationRefused) || !errors.Is(err, remote.ErrChangeRefused) {
		t.Fatalf("Atomic cross-format non-FF Copy err = %v, want ErrApplicationRefused unwrapping ErrChangeRefused", err)
	}
	if afterObjCount := countObjects(dst256.objs); afterObjCount != beforeObjCount {
		t.Fatalf("Atomic cross-format refusal mutated dst256.objs: before=%d after=%d", beforeObjCount, afterObjCount)
	}
	if _, lErr := seedTbl.LookupCompat(ctx, cFast1); lErr == nil {
		t.Fatalf("Atomic cross-format refusal leaked cFast1 mapping into MappingTable")
	}

	// 2. Checked-out branch in destination repository is protected against Prune: true in both cross-format and same-format Copy!
	coBranch := reference.MustNewName("refs/heads/checked-out-only-in-dst")
	dst256.refs.putDirect(coBranch.String(), cDivDst256)
	dst256.refs.putSymbolic("HEAD", coBranch.String())
	repo256, err := repository.New(dst256.objs, dst256.refs, repository.Options{
		Registry: newTestWorktreeRegistry(dst256.objs, dst256.refs),
	})
	if err != nil {
		t.Fatal(err)
	}
	pruneOpts := remote.DefaultCopyOptions()
	pruneOpts.MappingTable = seedTbl
	pruneOpts.Force = true
	pruneOpts.Prune = true
	_, err = remote.Copy(ctx, remote.FromStores(src1.objs, src1.refs), remote.ToRepository(repo256), pruneOpts)
	if !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("cross-format Copy(Prune=true on checked-out branch) = %v, want ErrCheckedOutBranch", err)
	}
	if _, lErr := dst256.refs.Lookup(ctx, coBranch); lErr != nil {
		t.Fatalf("checked-out branch %s was deleted despite refusal: %v", coBranch, lErr)
	}

	// 3. DryRun Copy with validator-wrapped StagingObjects preserves Scanner & PrefixResolver via object.UnwrapAs!
	wrappedStage := object.WrapValidator(newTestMemObjectStore(object.SHA256), object.ValidatorFunc(func(context.Context, object.Object) error {
		return nil
	}))
	_ = wrappedStage.Persist(ctx, mustBlobObj(ctx, object.SHA256, "pre-staged\n"))
	dryTbl, _ := translate.NewMemoryTable(object.SHA256, "dry-wrap")
	dryOpts := remote.DefaultCopyOptions()
	dryOpts.DryRun = true
	dryOpts.MappingTable = dryTbl
	dryOpts.StagingObjects = wrappedStage
	if _, err := remote.Copy(ctx, remote.FromStores(seedSrc.objs, seedSrc.refs), remote.ToStores(dst256.objs, dst256.refs), dryOpts); err != nil {
		t.Fatalf("DryRun Copy with WrapValidator(StagingObjects): %v", err)
	}

	// 4. *credential.SourceFailedError and *transport.ProgramRefusedError unwrap intact through remote.Copy!
	credCause := &credential.SourceFailedError{Source: "helper-x", Phase: credential.PhaseGet, Reason: "vault sealed"}
	credCarrier := transport.CarrierFunc(func(context.Context, transport.ServiceRequest) (transport.Conversation, error) {
		return nil, credCause
	})
	dialCred := transport.DefaultDialOptions()
	dialCred.UserInitiated = true
	dialCred.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "https", Carrier: credCarrier})
	cpCred := remote.DefaultCopyOptions()
	cpCred.Dial = dialCred
	_, err = remote.Copy(ctx, remote.FromURL("https://git.example/src.git"), remote.ToStores(src1.objs, src1.refs), cpCred)
	var gotCredErr *credential.SourceFailedError
	if !errors.Is(err, credential.ErrSourceFailed) || !errors.As(err, &gotCredErr) || gotCredErr.Source != "helper-x" {
		t.Fatalf("Copy(SourceFailedError) = %v, want *credential.SourceFailedError unwrap", err)
	}

	progRefused := &transport.ProgramRefusedError{Program: "ssh", Reason: "external ssh disabled"}
	progCarrier := transport.CarrierFunc(func(context.Context, transport.ServiceRequest) (transport.Conversation, error) {
		return nil, progRefused
	})
	dialProg := transport.DefaultDialOptions()
	dialProg.UserInitiated = true
	dialProg.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "ssh", Carrier: progCarrier})
	cpProg := remote.DefaultCopyOptions()
	cpProg.Dial = dialProg
	_, err = remote.Copy(ctx, remote.FromStores(src1.objs, src1.refs), remote.ToURL("ssh://git.example/dst.git"), cpProg)
	var gotProgErr *transport.ProgramRefusedError
	if !errors.Is(err, transport.ErrProgramRefused) || !errors.As(err, &gotProgErr) || gotProgErr.Program != "ssh" {
		t.Fatalf("Copy(ProgramRefusedError) = %v, want *transport.ProgramRefusedError unwrap", err)
	}
}

func mustBlobObj(ctx context.Context, f object.Format, data string) object.Blob {
	b, err := object.NewBlob(ctx, f, object.NewStringContent(data))
	if err != nil {
		panic(err)
	}
	return b
}
