package revparse_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

// graphPresentRawPromisedReader reports id as present in Has so commitgraph
// TrustNativeChecksum serves cached graph topology/timestamps while raw Object
// reads still return promisor.ErrPromised from the underlying promisor store.
type graphPresentRawPromisedReader struct {
	object.Reader
	graphOnlyID object.ID
}

func (r graphPresentRawPromisedReader) Format() object.Format {
	if f, ok := object.UnwrapAs[object.Formatter](r.Reader); ok {
		return f.Format()
	}
	return object.SHA1
}

func (r graphPresentRawPromisedReader) UnwrapStore() object.Reader {
	return r.Reader
}

func (r graphPresentRawPromisedReader) Has(ctx context.Context, id object.ID) (bool, error) {
	if id == r.graphOnlyID {
		return true, ctx.Err()
	}
	if ch, ok := object.UnwrapAs[object.Checker](r.Reader); ok {
		return ch.Has(ctx, id)
	}
	_, err := r.Reader.Object(ctx, id)
	return err == nil, err
}

func TestEvalPrecedencePermissionDependencyAndCancellation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-allowlist",
		"REQ-revision-lookup-permission",
		"REQ-revision-dependency",
		"REQ-revision-cancel",
		"REQ-revision-outcomes",
		"REQ-revision-truthful",
		"REQ-revision-errors",
	)

	objs := newMemObjectStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// 1. FormRefused beats invalid Disambiguate, MissingDependency, FormatUnset, and context.Canceled (zero store reads).
	exprParent, _ := revparse.Parse(object.SHA1, "HEAD^1")
	refusedOpts := revparse.DefaultResolveOptions()
	refusedOpts.AllowedForms = revision.FormSpecialName | revision.FormReferenceName
	refusedOpts.Disambiguate = revision.DisambiguationHint(99)
	if _, err := revparse.Eval(cancelCtx, nil, nil, exprParent, refusedOpts); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("expected ErrFormRefused ahead of invalid Disambiguate, missing deps, and cancel, got %v", err)
	}
	if _, err := revparse.Resolve(cancelCtx, nil, nil, object.FormatUnset, "HEAD", revparse.ResolveOptions{AllowedForms: 0}); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("Resolve(FormatUnset, AllowedForms=0) = %v, want ErrFormRefused", err)
	}
	if _, err := revparse.Resolve(cancelCtx, nil, nil, object.FormatUnset, "HEAD", revparse.DefaultResolveOptions()); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("Resolve(FormatUnset, nil stores) = %v, want ErrMissingDependency", err)
	}

	// Unused store format does not fail evaluation when its category is not required.
	refs256 := newMemRefStore(object.SHA256)
	id256 := mustHexID(t, object.SHA256, '7')
	refs256.setDirect("HEAD", id256)
	head256Expr, _ := revparse.NewReference(reference.MustNewName("HEAD"))
	specialOnlyOpts := revparse.ResolveOptions{AllowedForms: revision.FormSpecialName}
	if gotUnused, err := revparse.Eval(context.Background(), objs, refs256, head256Expr, specialOnlyOpts); err != nil || gotUnused.Object.ID != id256 {
		t.Fatalf("Eval with unused SHA1 objs on SHA256 HEAD = (%+v, %v), want %s", gotUnused.Object, err, id256)
	}

	// 2. MissingDependency beats context.Canceled (zero store reads).
	if _, err := revparse.Eval(cancelCtx, nil, refs, exprParent, revparse.DefaultResolveOptions()); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("expected ErrMissingDependency(Objects) ahead of cancel, got %v", err)
	}
	if refs.reads() != 0 {
		t.Fatalf("dependency check touched refs (%d reads)", refs.reads())
	}

	// Reader without PrefixResolver/Scanner fails DepObjects when FormShortID is admitted.
	exprShort, _ := revparse.NewShortID(object.SHA1, "1234")
	if _, err := revparse.Eval(cancelCtx, readerOnlyObjects{base: objs}, refs, exprShort, revparse.DefaultResolveOptions()); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("readerOnlyObjects on short-id = %v, want ErrMissingDependency", err)
	}

	// Global search requires reference.Scanner on refs.
	exprGlob, _ := revparse.Parse(object.SHA1, ":/fix")
	if _, err := revparse.Eval(cancelCtx, objs, lookupOnlyRefs{base: refs}, exprGlob, revparse.DefaultResolveOptions()); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("lookupOnlyRefs on :/fix = %v, want ErrMissingDependency", err)
	}

	// Typed-nil *Func adapters are treated as missing dependencies.
	exprTrack, _ := revparse.Parse(object.SHA1, "main@{u}")
	trackOpts := revparse.DefaultResolveOptions()
	trackOpts.Tracking = revision.TrackingSourceFunc(nil)
	if _, err := revparse.Eval(cancelCtx, objs, refs, exprTrack, trackOpts); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("typed-nil TrackingSourceFunc = %v, want ErrMissingDependency", err)
	}

	exprDate, _ := revparse.Parse(object.SHA1, "main@{yesterday}")
	dateOpts := revparse.DefaultResolveOptions()
	dateOpts.History = refs
	dateOpts.DateParser = revparse.DateParserFunc(nil)
	if _, err := revparse.Eval(cancelCtx, objs, refs, exprDate, dateOpts); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("typed-nil DateParserFunc = %v, want ErrMissingDependency", err)
	}

	// Already-cancelled ctx fails with context.Canceled BEFORE invoking DateParser callback (REQ-revision-cancel).
	spyCalls := 0
	dateOpts.DateParser = revparse.DateParserFunc(func(string) (int64, error) {
		spyCalls++
		return 0, errors.New("bad date")
	})
	if _, err := revparse.Eval(cancelCtx, objs, refs, exprDate, dateOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Eval with DateParser = %v, want context.Canceled", err)
	}
	if _, err := revparse.Resolve(cancelCtx, objs, refs, object.SHA1, "main@{yesterday}", dateOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Resolve with DateParser = %v, want context.Canceled", err)
	}
	if spyCalls != 0 {
		t.Fatalf("DateParser invoked %d times when ctx was already cancelled", spyCalls)
	}

	// Non-cancelled ctx invokes DateParser BEFORE reading refs/history; rejected date fails as ErrInvalidExpression with 0 store reads.
	if _, err := revparse.Eval(context.Background(), objs, refs, exprDate, dateOpts); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("rejected date in Eval = %v, want ErrInvalidExpression", err)
	}
	if refs.reads() != 0 {
		t.Fatalf("rejected date touched refs (%d reads)", refs.reads())
	}

	exprOp, _ := revparse.NewOperationName(revparse.OperationFetchHead)
	opOpts := revparse.DefaultResolveOptions()
	opOpts.OperationNames = revparse.OperationNameSourceFunc(nil)
	if _, err := revparse.Eval(cancelCtx, nil, nil, exprOp, opOpts); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("typed-nil OperationNameSourceFunc = %v, want ErrMissingDependency", err)
	}

	// 3. Cancellation beats repository access once permission & dependencies pass.
	if _, err := revparse.Eval(cancelCtx, objs, refs, exprParent, revparse.DefaultResolveOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled once deps supplied, got %v", err)
	}
	if objs.reads() != 0 || refs.reads() != 0 {
		t.Fatalf("cancelled Eval performed repository reads (objs=%d, refs=%d)", objs.reads(), refs.reads())
	}

	// Nil context panics across entry points.
	for _, fn := range []func(){
		//nolint:staticcheck // Deliberate nil-context panic verification.
		func() { _, _ = revparse.Eval(nil, objs, refs, exprParent, revparse.DefaultResolveOptions()) },
		//nolint:staticcheck // Deliberate nil-context panic verification.
		func() {
			_, _ = revparse.Resolve(nil, objs, refs, object.SHA1, "HEAD", revparse.DefaultResolveOptions())
		},
		//nolint:staticcheck // Deliberate nil-context panic verification.
		func() { _, _ = revparse.ResolveObject(nil, objs, refs, exprParent, revparse.DefaultResolveOptions()) },
		//nolint:staticcheck // Deliberate nil-context panic verification.
		func() {
			_, _, _ = revparse.ResolveCommit(nil, objs, refs, exprParent, revparse.DefaultResolveOptions())
		},
	} {
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			fn()
		}()
		if !panicked {
			t.Fatal("expected panic on nil context")
		}
	}
}

func TestEvalParentsPeelingShallowRangesAndParentSets(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-parent",
		"REQ-revision-generation",
		"REQ-revision-step-promised",
		"REQ-revision-shallow",
		"REQ-revision-peel",
		"REQ-revision-peel-empty",
		"REQ-revision-peel-object",
		"REQ-revision-range",
		"REQ-revision-symmetric",
		"REQ-revision-range-promised",
		"REQ-revision-negative",
		"REQ-revision-parent-sets",
		"REQ-revision-hints",
		"REQ-revision-live",
	)

	ctx := context.Background()
	objs := newMemObjectStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	blob := mustBlob(t, objs, "hello\n")
	tree := mustTree(t, objs, treeSpec{Name: "hello.txt", Mode: object.ModeRegular, Object: blob})
	root := mustCommit(t, objs, tree, 1000, "root\n")
	left := mustCommit(t, objs, tree, 2000, "left\n", root)
	right := mustCommit(t, objs, tree, 3000, "right\n", root)
	merge := mustCommit(t, objs, tree, 4000, "merge\n", left, right)
	tagMerge := mustTag(t, objs, merge, "v-merge", 5000, "annotated merge\n")
	tagOuter := mustTag(t, objs, tagMerge, "v-outer", 6000, "nested tag\n")
	tagBlob := mustTag(t, objs, blob, "v-blob", 7000, "blob tag\n")

	refs.setSymbolic("HEAD", "refs/heads/main")
	refs.setDirect("refs/heads/main", merge.ID())
	refs.setDirect("refs/heads/left", left.ID())
	refs.setDirect("refs/heads/right", right.ID())
	refs.setDirect("refs/tags/v-outer", tagOuter.ID())
	refs.setDirect("refs/tags/v-blob", tagBlob.ID())

	opts := revparse.DefaultResolveOptions()

	// Parent & ancestor steps (including tag peeling and ^0 / ~0).
	for _, tc := range []struct {
		expr string
		want object.ID
	}{
		{"v-outer^0", merge.ID()},
		{"v-outer~0", merge.ID()},
		{"v-outer^", left.ID()},
		{"v-outer^1", left.ID()},
		{"v-outer^2", right.ID()},
		{"v-outer~1", left.ID()},
		{"v-outer~2", root.ID()},
		{"v-outer^{}", merge.ID()},
		{"v-outer^{object}", tagOuter.ID()},
		{"v-outer^{tag}", tagOuter.ID()},
		{"v-outer^{commit}", merge.ID()},
		{"v-outer^{tree}", tree.ID()},
		{"v-blob^{blob}", blob.ID()},
	} {
		res, err := revparse.Resolve(ctx, objs, refs, object.SHA1, tc.expr, opts)
		if err != nil || res.Object.ID != tc.want {
			t.Fatalf("Resolve(%q) = (%+v, %v), want %v", tc.expr, res.Object, err, tc.want)
		}
	}

	if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, "HEAD^3", opts); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("HEAD^3 = %v, want ErrUnknownRevision", err)
	}
	if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, "HEAD~3", opts); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("HEAD~3 = %v, want ErrUnknownRevision", err)
	}
	if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, "HEAD^{blob}", opts); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("HEAD^{blob} = %v, want ErrUnexpectedObjectType", err)
	}
	if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, "HEAD^{tag}", opts); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("HEAD^{tag} = %v, want ErrUnexpectedObjectType", err)
	}

	// ResolveCommit peels annotated tag to Commit.
	tagExpr, _ := revparse.Parse(object.SHA1, "v-outer")
	gotCommit, gotObjRes, err := revparse.ResolveCommit(ctx, objs, refs, tagExpr, opts)
	if err != nil || gotCommit.ID() != merge.ID() || gotObjRes.ID != tagOuter.ID() {
		t.Fatalf("ResolveCommit(v-outer) = (%v, %+v, %v)", gotCommit, gotObjRes, err)
	}

	// Top-level disambiguation context vs ResolveOptions.Disambiguate inside context-resetting ^{}:
	// Synthesize a commit and a blob colliding on prefix "abcd" whose commit tree contains "hello.txt" -> blob.
	colStore := newMemObjectStore(object.SHA1)
	colStore.put(blob, tree)
	var colBlob object.Blob
	var colCommit object.Commit
	for i := 0; ; i++ {
		b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("col-b-"+strconv.Itoa(i)))
		if strings.HasPrefix(b.ID().String(), "abcd") {
			colStore.put(b)
			colBlob = object.BindReader(b, colStore).(object.Blob)
			break
		}
	}
	for i := 0; ; i++ {
		c := mustCommitWithNonce(t, colStore, tree, int64(8000+i))
		if strings.HasPrefix(c.ID().String(), "abcd") {
			colStore.put(c)
			colCommit = object.BindReader(c, colStore).(object.Commit)
			break
		}
	}
	colRefs := newMemRefStore(object.SHA1)
	_ = colBlob

	// Case 1: ResolveCommit on "abcd^{}" with Disambiguate: HintNone resets hint inside ^{} and fails with *revision.AmbiguousIDError.
	peelEmptyExpr, _ := revparse.Parse(object.SHA1, "abcd^{}")
	var ambID *revision.AmbiguousIDError
	if _, _, err := revparse.ResolveCommit(ctx, colStore, colRefs, peelEmptyExpr, opts); !errors.As(err, &ambID) {
		t.Fatalf("ResolveCommit(abcd^{}, HintNone) = %v, want *revision.AmbiguousIDError", err)
	}
	// Case 2: ResolveCommit on "abcd" with Disambiguate: HintBlob overrides top-level hint to HintCommittish and selects colCommit.
	bareAbcdExpr, _ := revparse.Parse(object.SHA1, "abcd")
	blobHintOpts := opts
	blobHintOpts.Disambiguate = revision.HintBlob
	gotColCommit, _, err := revparse.ResolveCommit(ctx, colStore, colRefs, bareAbcdExpr, blobHintOpts)
	if err != nil || gotColCommit.ID() != colCommit.ID() {
		t.Fatalf("ResolveCommit(abcd, HintBlob) = (%v, %v), want %s", gotColCommit, err, colCommit.ID())
	}
	// Case 3: NewBlobExpressionResolver on "abcd^{}" with Disambiguate: HintNone resets hint inside ^{} and fails with *revision.AmbiguousIDError.
	berNone := revparse.NewBlobExpressionResolver(colStore, colRefs, opts)
	if _, err := berNone.ResolveBlobExpression(ctx, object.SHA1, "abcd^{}", revision.FormAll); !errors.As(err, &ambID) {
		t.Fatalf("ResolveBlobExpression(abcd^{}, HintNone) = %v, want *revision.AmbiguousIDError", err)
	}
	// Case 4: NewBlobExpressionResolver on "abcd^{}:hello.txt" with Disambiguate: HintCommit uses HintCommit inside ^{}!
	commitHintOpts := opts
	commitHintOpts.Disambiguate = revision.HintCommit
	berCommit := revparse.NewBlobExpressionResolver(colStore, colRefs, commitHintOpts)
	gotBerBlob, err := berCommit.ResolveBlobExpression(ctx, object.SHA1, "abcd^{}:hello.txt", revision.FormAll)
	if err != nil || gotBerBlob.ID != blob.ID() || !gotBerBlob.KindKnown || gotBerBlob.Kind != object.KindBlob {
		t.Fatalf("ResolveBlobExpression(abcd^{}:hello.txt, HintCommit) = (%+v, %v), want %s", gotBerBlob, err, blob.ID())
	}

	// Shallow boundary hides parents on ^n, ~n, ^@, ^!, ^- even though root/left/right exist in objs!
	shallowObjs := shallow.WithBoundaries(objs, []object.ID{merge.ID()})
	if _, err := revparse.Resolve(ctx, shallowObjs, refs, object.SHA1, "HEAD^1", opts); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("shallow HEAD^1 = %v, want ErrUnknownRevision", err)
	}
	if _, err := revparse.Resolve(ctx, shallowObjs, refs, object.SHA1, "HEAD~1", opts); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("shallow HEAD~1 = %v, want ErrUnknownRevision", err)
	}
	shallowParentsExpr, _ := revparse.Parse(object.SHA1, "HEAD^@")
	shallowParentsRes, err := revparse.ResolveRange(ctx, shallowObjs, refs, shallowParentsExpr, opts)
	if err != nil || !shallowParentsRes.Shallow || len(shallowParentsRes.Walk.Starts) != 0 {
		t.Fatalf("shallow HEAD^@ = (%+v, %v)", shallowParentsRes, err)
	}

	// Ranges & parent sets over full history.
	twoDotExpr, _ := revparse.Parse(object.SHA1, "left..HEAD")
	if _, err := revparse.ResolveObject(ctx, objs, refs, twoDotExpr, opts); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("ResolveObject(range) = %v, want ErrInvalidExpression", err)
	}
	if _, err := revparse.ResolveRange(ctx, objs, refs, tagExpr, opts); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("ResolveRange(single) = %v, want ErrInvalidExpression", err)
	}

	twoDotRes, err := revparse.ResolveRange(ctx, objs, refs, twoDotExpr, opts)
	if err != nil || twoDotRes.Kind != revparse.RangeTwoDot ||
		len(twoDotRes.Walk.Starts) != 1 || twoDotRes.Walk.Starts[0].ID() != merge.ID() ||
		len(twoDotRes.Walk.Excludes) != 1 || twoDotRes.Walk.Excludes[0].ID() != left.ID() {
		t.Fatalf("left..HEAD = (%+v, %v)", twoDotRes, err)
	}

	symExpr, _ := revparse.Parse(object.SHA1, "left...right")
	symRes, err := revparse.ResolveRange(ctx, objs, refs, symExpr, opts)
	if err != nil || symRes.Kind != revparse.RangeSymmetric ||
		symRes.Left.ID() != left.ID() || symRes.Right.ID() != right.ID() ||
		len(symRes.MergeBases) != 1 || symRes.MergeBases[0].ID() != root.ID() {
		t.Fatalf("left...right = (%+v, %v)", symRes, err)
	}

	negExpr, _ := revparse.Parse(object.SHA1, "^left")
	negRes, err := revparse.ResolveRange(ctx, objs, refs, negExpr, opts)
	if err != nil || negRes.Kind != revparse.RangeNegative || len(negRes.Walk.Starts) != 0 || len(negRes.Walk.Excludes) != 1 || negRes.Walk.Excludes[0].ID() != left.ID() {
		t.Fatalf("^left = (%+v, %v)", negRes, err)
	}

	allParExpr, _ := revparse.Parse(object.SHA1, "v-outer^@")
	allParRes, err := revparse.ResolveRange(ctx, objs, refs, allParExpr, opts)
	if err != nil || allParRes.Kind != revparse.RangeAllParents || len(allParRes.Walk.Starts) != 2 ||
		allParRes.Walk.Starts[0].ID() != left.ID() || allParRes.Walk.Starts[1].ID() != right.ID() {
		t.Fatalf("v-outer^@ = (%+v, %v)", allParRes, err)
	}

	commitOnlyExpr, _ := revparse.Parse(object.SHA1, "v-outer^!")
	commitOnlyRes, err := revparse.ResolveRange(ctx, objs, refs, commitOnlyExpr, opts)
	if err != nil || commitOnlyRes.Kind != revparse.RangeCommitOnly ||
		len(commitOnlyRes.Walk.Starts) != 1 || commitOnlyRes.Walk.Starts[0].ID() != merge.ID() ||
		len(commitOnlyRes.Walk.Excludes) != 2 {
		t.Fatalf("v-outer^! = (%+v, %v)", commitOnlyRes, err)
	}

	excl2Expr, _ := revparse.Parse(object.SHA1, "v-outer^-2")
	excl2Res, err := revparse.ResolveRange(ctx, objs, refs, excl2Expr, opts)
	if err != nil || excl2Res.Kind != revparse.RangeExcludeParent ||
		len(excl2Res.Walk.Starts) != 1 || excl2Res.Walk.Starts[0].ID() != merge.ID() ||
		len(excl2Res.Walk.Excludes) != 1 || excl2Res.Walk.Excludes[0].ID() != right.ID() {
		t.Fatalf("v-outer^-2 = (%+v, %v)", excl2Res, err)
	}
	exclBadExpr, _ := revparse.Parse(object.SHA1, "v-outer^-3")
	if _, err := revparse.ResolveRange(ctx, objs, refs, exclBadExpr, opts); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("v-outer^-3 = %v, want ErrUnknownRevision", err)
	}

	// Absent promised parent fails ^1 and ^@ with ErrPromised, while symmetric A...B reports PromisedCuts!
	promBase := newMemObjectStore(object.SHA1)
	promBase.put(blob, tree, left, right, merge) // Notice: root is absent from promBase!
	promStore := promisor.WrapStore(promBase)
	// Persist left and right as promisor commits so their absent parent `root` is classified as promised!
	if err := promStore.PersistPromisor(ctx, left, right); err != nil {
		t.Fatalf("PersistPromisor: %v", err)
	}

	if _, err := revparse.Resolve(ctx, promStore, refs, object.SHA1, "left^1", opts); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("promised parent step left^1 = %v, want promisor.ErrPromised", err)
	}
	leftParentsSet, _ := revparse.Parse(object.SHA1, "left^@")
	if _, err := revparse.ResolveRange(ctx, promStore, refs, leftParentsSet, opts); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("promised parent-set left^@ = %v, want promisor.ErrPromised", err)
	}
	promSymRes, err := revparse.ResolveRange(ctx, promStore, refs, symExpr, opts)
	if err != nil {
		t.Fatalf("promised symmetric left...right: %v", err)
	}
	wantCut := []revision.PromisedCut{{ID: root.ID(), Started: true}}
	if !slices.Equal(promSymRes.PromisedCuts, wantCut) {
		t.Fatalf("promSymRes.PromisedCuts = %+v, want %+v", promSymRes.PromisedCuts, wantCut)
	}

	// Commit-graph acceleration over a promisor store where `root` is present in
	// the commit-graph while its raw commit object is absent promised MUST still
	// report `root` in PromisedCuts on both message search and range endpoints!
	cgWriteOpts := commitgraph.DefaultWriteOptions()
	cgWriteOpts.Selection = commitgraph.SelectReachable
	cgWriteOpts.Commits = []object.ID{merge.ID()}
	cgBuilt, err := commitgraph.Build(ctx, objs, nil, cgWriteOpts)
	if err != nil || cgBuilt.File == nil {
		t.Fatalf("commitgraph.Build: (%+v, %v)", cgBuilt, err)
	}
	cgPromBase := graphPresentRawPromisedReader{
		Reader:      promStore,
		graphOnlyID: root.ID(),
	}
	cgPromReader, err := commitgraph.WrapReader(cgPromBase, cgBuilt.File, commitgraph.ReaderOptions{
		Trust: commitgraph.TrustNativeChecksum,
	})
	if err != nil {
		t.Fatalf("commitgraph.WrapReader: %v", err)
	}
	refs.setDirect("refs/heads/prom-root", root.ID())

	cgSearchOpts := opts
	cgSearchOpts.RegexCompiler = testERECompiler()
	cgSearchRes, cgSearchErr := revparse.Resolve(ctx, cgPromReader, refs, object.SHA1, "left^{/root}", cgSearchOpts)
	if !errors.Is(cgSearchErr, revision.ErrUnknownRevision) {
		t.Fatalf("cgPromReader search err = %v, want ErrUnknownRevision", cgSearchErr)
	}
	if !slices.Equal(cgSearchRes.Object.PromisedCuts, wantCut) {
		t.Fatalf("cgPromReader search PromisedCuts = %+v, want %+v", cgSearchRes.Object.PromisedCuts, wantCut)
	}

	cgRangeExpr, _ := revparse.Parse(object.SHA1, "prom-root..left")
	cgRangeRes, err := revparse.ResolveRange(ctx, cgPromReader, refs, cgRangeExpr, opts)
	if err != nil {
		t.Fatalf("cgPromReader ResolveRange(prom-root..left): %v", err)
	}
	wantExclCut := []revision.PromisedCut{{ID: root.ID(), Excluded: true}}
	if !slices.Equal(cgRangeRes.PromisedCuts, wantExclCut) {
		t.Fatalf("cgPromReader range PromisedCuts = %+v, want %+v", cgRangeRes.PromisedCuts, wantExclCut)
	}
}

func TestEvalMessageSearchTreePathsIndexPathsAndSparseResolver(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-search",
		"REQ-revision-search-promised",
		"REQ-revision-search-report",
		"REQ-revision-search-pattern",
		"REQ-revision-search-provider",
		"REQ-revision-search-predicate-failure",
		"REQ-revision-direct-tree-path",
		"REQ-revision-tree-path",
		"REQ-revision-path-prefix",
		"REQ-revision-index-path",
		"REQ-revision-read-failure",
		"REQ-revision-value",
		"REQ-revision-finite",
		"REQ-revision-read-only",
		"REQ-object-walk-sparse-expression",
	)

	ctx := context.Background()
	objs := newMemObjectStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	blobFile := mustBlob(t, objs, "content-a\n")
	blobColon := mustBlob(t, objs, "colon-name\n")
	blobSparse := mustBlob(t, objs, "/*\n!/secret/\n")
	subTree := mustTree(t, objs,
		treeSpec{Name: "nested.txt", Mode: object.ModeRegular, Object: blobFile},
		treeSpec{Name: "a:b", Mode: object.ModeRegular, Object: blobColon},
	)
	rootTree := mustTree(t, objs,
		treeSpec{Name: "dir", Mode: object.ModeDir, Object: subTree},
		treeSpec{Name: "sparse-spec", Mode: object.ModeRegular, Object: blobSparse},
	)

	cBase := mustCommit(t, objs, rootTree, 1000, "initial import\n\ndetails line\n")
	// Equal committer timestamp 2000 across a, b, c to verify HEAD-first then reverse-lexicographic ref tie-breaking!
	cRefA := mustCommit(t, objs, rootTree, 2000, "shared-token from alpha\n", cBase)
	cRefB := mustCommit(t, objs, rootTree, 2000, "shared-token from beta\n", cBase)
	cRefZ := mustCommit(t, objs, rootTree, 2000, "!literal bang shared-token from zeta\n", cBase)

	refs.setSymbolic("HEAD", "refs/heads/beta")
	refs.setDirect("refs/heads/alpha", cRefA.ID())
	refs.setDirect("refs/heads/beta", cRefB.ID())
	refs.setDirect("refs/heads/zeta", cRefZ.ID())
	refs.setDirect("refs/tags/blob-tag", blobFile.ID()) // Non-commit ref must be skipped on :/text!

	opts := revparse.DefaultResolveOptions()

	// Missing RegexCompiler reports regex.ErrCapabilityUnavailable (NOT MissingDependencyError).
	if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, "HEAD^{/initial}", opts); !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("nil RegexCompiler err = %v, want regex.ErrCapabilityUnavailable", err)
	}
	opts.RegexCompiler = regex.CompilerFunc(nil)
	if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, ":/initial", opts); !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("typed-nil CompilerFunc err = %v, want regex.ErrCapabilityUnavailable", err)
	}

	opts.RegexCompiler = testERECompiler()

	// HEAD wins equal-committer-time tie on :/shared-token; when HEAD is detached at cBase, zeta (reverse lex) wins!
	resTieHead, err := revparse.Resolve(ctx, objs, refs, object.SHA1, ":/shared-token", opts)
	if err != nil || resTieHead.Object.ID != cRefB.ID() {
		t.Fatalf(":/shared-token with HEAD->beta = (%+v, %v), want %v", resTieHead.Object, err, cRefB.ID())
	}
	refs.setDirect("HEAD", cBase.ID())
	resTieRevLex, err := revparse.Resolve(ctx, objs, refs, object.SHA1, ":/shared-token", opts)
	if err != nil || resTieRevLex.Object.ID != cRefZ.ID() {
		t.Fatalf(":/shared-token reverse-lex = (%+v, %v), want zeta %v", resTieRevLex.Object, err, cRefZ.ID())
	}
	refs.setSymbolic("HEAD", "refs/heads/beta")

	// `!!` literal `!`, `!-` negation, newline mode disabled (`initial.*details` spans `\n` when Newline=false!), and empty `^{/}`.
	resBang, err := revparse.Resolve(ctx, objs, refs, object.SHA1, ":/!!literal bang", opts)
	if err != nil || resBang.Object.ID != cRefZ.ID() {
		t.Fatalf(":/!!literal bang = (%+v, %v), want %v", resBang.Object, err, cRefZ.ID())
	}
	resNeg, err := revparse.Resolve(ctx, objs, refs, object.SHA1, "HEAD^{/!-shared-token}", opts)
	if err != nil || resNeg.Object.ID != cBase.ID() {
		t.Fatalf("HEAD^{/!-shared-token} = (%+v, %v), want %v", resNeg.Object, err, cBase.ID())
	}
	resDotNL, err := revparse.Resolve(ctx, objs, refs, object.SHA1, "cBase^{/initial.*details}", func() revparse.ResolveOptions {
		refs.setDirect("refs/heads/cBase", cBase.ID())
		return opts
	}())
	if err != nil || resDotNL.Object.ID != cBase.ID() {
		t.Fatalf("Newline=false dot-across-LF search = (%+v, %v), want %v", resDotNL.Object, err, cBase.ID())
	}
	resEmptySearch, err := revparse.Resolve(ctx, objs, refs, object.SHA1, "HEAD^{/}", opts)
	if err != nil || resEmptySearch.Object.ID != cRefB.ID() {
		t.Fatalf("HEAD^{/} = (%+v, %v), want %v", resEmptySearch.Object, err, cRefB.ID())
	}

	// Direct MessagePredicate failure preserves cause and commit ID without RegexCompiler (REQ-revision-search-predicate-failure).
	sentinelErr := errors.New("predicate boom")
	headRefExpr, _ := revparse.NewReference(reference.MustNewName("HEAD"))
	predFailExpr, _ := revparse.WithMessageSearchPredicate(headRefExpr, revision.MessagePredicateFunc(func(_ context.Context, _ []byte) (bool, error) {
		return false, sentinelErr
	}), false)
	noRegexOpts := revparse.DefaultResolveOptions()
	_, predErr := revparse.Eval(ctx, objs, refs, predFailExpr, noRegexOpts)
	var spErr *revparse.SearchPredicateError
	if !errors.Is(predErr, sentinelErr) || !errors.As(predErr, &spErr) || spErr.CommitID != cRefB.ID() || !strings.Contains(predErr.Error(), cRefB.ID().String()) {
		t.Fatalf("predicate error = %v, want SearchPredicateError with CommitID=%s wrapping sentinel", predErr, cRefB.ID())
	}

	// Search promised cuts: both alongside a visible match AND beside ErrUnknownRevision when nothing matches!
	promBase := newMemObjectStore(object.SHA1)
	promBase.put(blobFile, blobColon, blobSparse, subTree, rootTree, cRefB) // cBase is absent!
	promStore := promisor.WrapStore(promBase)
	if err := promStore.PersistPromisor(ctx, cRefB); err != nil {
		t.Fatalf("PersistPromisor: %v", err)
	}
	// Searching for "initial" visits cRefB (no match), cuts promised parent cBase, and ends in ErrUnknownRevision + PromisedCuts=[cBase].
	noMatchRes, noMatchErr := revparse.Resolve(ctx, promStore, refs, object.SHA1, "HEAD^{/initial}", opts)
	if !errors.Is(noMatchErr, revision.ErrUnknownRevision) {
		t.Fatalf("promised search miss err = %v, want ErrUnknownRevision", noMatchErr)
	}
	wantBaseCut := []revision.PromisedCut{{ID: cBase.ID(), Started: true}}
	if !slices.Equal(noMatchRes.Object.PromisedCuts, wantBaseCut) {
		t.Fatalf("promised search miss cuts = %+v, want %+v", noMatchRes.Object.PromisedCuts, wantBaseCut)
	}
	// When a merge commit has an absent promised first parent (T=3000) and a visible older second parent (cBase, T=1000),
	// searching for "initial" cuts the promised parent AND returns cBase + PromisedCuts!
	promBase2 := newMemObjectStore(object.SHA1)
	cPromOnly := mustCommit(t, objs, rootTree, 2500, "promised-branch\n")
	cMergeProm := mustCommit(t, objs, rootTree, 3500, "top-merge\n", cPromOnly, cBase)
	promBase2.put(blobFile, blobColon, blobSparse, subTree, rootTree, cBase, cMergeProm) // cPromOnly is absent!
	promStore2 := promisor.WrapStore(promBase2)
	if err := promStore2.PersistPromisor(ctx, cMergeProm); err != nil {
		t.Fatalf("PersistPromisor(cMergeProm): %v", err)
	}
	refs2 := newMemRefStore(object.SHA1)
	refs2.setDirect("HEAD", cMergeProm.ID())
	matchWithCut, err := revparse.Resolve(ctx, promStore2, refs2, object.SHA1, "HEAD^{/initial}", opts)
	if err != nil || matchWithCut.Object.ID != cBase.ID() {
		t.Fatalf("promised search hit = (%+v, %v), want %v", matchWithCut.Object, err, cBase.ID())
	}
	if !slices.Equal(matchWithCut.Object.PromisedCuts, []revision.PromisedCut{{ID: cPromOnly.ID(), Started: true}}) {
		t.Fatalf("promised search hit cuts = %+v, want [%v]", matchWithCut.Object.PromisedCuts, cPromOnly.ID())
	}

	// Unreadable non-promised commit fails search instead of being skipped (REQ-revision-read-failure).
	corruptStore := newMemObjectStore(object.SHA1)
	corruptStore.put(cMergeProm, cBase)
	corruptStore.setErr(cPromOnly.ID(), &object.CorruptError{ID: cPromOnly.ID(), Detail: "bitrot"})
	if _, err := revparse.Resolve(ctx, corruptStore, refs2, object.SHA1, "HEAD^{/initial}", opts); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("corrupt ancestor during search = %v, want object.ErrCorrupt", err)
	}

	// Tree paths (`R:`, `R:dir/`, `R:dir/nested.txt`, `./` & `../` with CommandPrefix, invalid slashes, direct components).
	for _, tc := range []struct {
		expr   string
		prefix string
		want   object.ID
	}{
		{"HEAD:", "", rootTree.ID()},
		{"HEAD:dir", "", subTree.ID()},
		{"HEAD:dir/", "", subTree.ID()},
		{"HEAD:dir/nested.txt", "", blobFile.ID()},
		{"HEAD:./nested.txt", "dir", blobFile.ID()},
		{"HEAD:./", "dir", subTree.ID()},
		{"HEAD:../sparse-spec", "dir", blobSparse.ID()},
	} {
		o := opts
		o.CommandPrefix = tc.prefix
		got, tErr := revparse.Resolve(ctx, objs, refs, object.SHA1, tc.expr, o)
		if tErr != nil || got.Object.ID != tc.want {
			t.Fatalf("Resolve(%q, prefix=%q) = (%+v, %v), want %v", tc.expr, tc.prefix, got.Object, tErr, tc.want)
		}
	}
	for _, badTreeExpr := range []string{"HEAD:/", "HEAD:dir//", "HEAD:dir/nested.txt/"} {
		if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, badTreeExpr, opts); !errors.Is(err, revision.ErrUnknownRevision) {
			t.Fatalf("Resolve(%q) = %v, want ErrUnknownRevision", badTreeExpr, err)
		}
	}
	// Bare "." and ".." in R:path fail as OutsideRoot even when CommandPrefix is "dir/sub".
	for _, pfx := range []string{"", "dir", "dir/sub"} {
		o := opts
		o.CommandPrefix = pfx
		for _, dotTreeExpr := range []string{"HEAD:.", "HEAD:.."} {
			if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, dotTreeExpr, o); !errors.Is(err, object.ErrOutsideRoot) {
				t.Fatalf("Resolve(%q, prefix=%q) = %v, want object.ErrOutsideRoot", dotTreeExpr, pfx, err)
			}
		}
	}
	if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, "HEAD:../escape", opts); !errors.Is(err, object.ErrOutsideRoot) {
		t.Fatalf("HEAD:../escape = %v, want object.ErrOutsideRoot", err)
	}

	// Direct literal tree components look up "a:b" without colon splitting and reject "." as OutsideRoot.
	litCompExpr, _ := revparse.WithTreeComponents(headRefExpr, []string{"dir", "a:b"})
	litCompRes, err := revparse.ResolveObject(ctx, objs, refs, litCompExpr, opts)
	if err != nil || litCompRes.ID != blobColon.ID() {
		t.Fatalf("WithTreeComponents([dir, a:b]) = (%+v, %v), want %v", litCompRes, err, blobColon.ID())
	}
	dotCompExpr, _ := revparse.WithTreeComponents(headRefExpr, []string{"."})
	if _, err := revparse.ResolveObject(ctx, objs, refs, dotCompExpr, opts); !errors.Is(err, object.ErrOutsideRoot) {
		t.Fatalf("WithTreeComponents([.]) = %v, want object.ErrOutsideRoot", err)
	}

	// Index paths (`:path`, `:2:path`, `:4:f`, `./` & `../`, sparse directory rejection).
	idx := mustIndexWithEntries(t, object.SHA1,
		index.Entry{Path: "4:f", Stage: index.StageMerged, Mode: object.ModeRegular, ID: blobColon.ID()},
		index.Entry{Path: "dir/staged.txt", Stage: index.StageMerged, Mode: object.ModeRegular, ID: blobFile.ID()},
		index.Entry{Path: "conflict.txt", Stage: index.StageOurs, Mode: object.ModeRegular, ID: blobSparse.ID()},
		index.Entry{Path: "sparse-dir/", Stage: index.StageMerged, Mode: object.ModeDir, Flags: index.Flags{SkipWorktree: true}, ID: subTree.ID()},
	)
	opts.Index = index.NewReader(idx)
	opts.CommandPrefix = "dir"
	for _, tc := range []struct {
		expr string
		want object.ID
	}{
		{":dir/staged.txt", blobFile.ID()},
		{":0:dir/staged.txt", blobFile.ID()},
		{":./staged.txt", blobFile.ID()},
		{":../4:f", blobColon.ID()},
		{":4:f", blobColon.ID()},
		{":2:conflict.txt", blobSparse.ID()},
	} {
		got, iErr := revparse.Resolve(ctx, objs, refs, object.SHA1, tc.expr, opts)
		if iErr != nil || got.Object.ID != tc.want {
			t.Fatalf("Resolve(%q) = (%+v, %v), want %v", tc.expr, got.Object, iErr, tc.want)
		}
	}
	for _, missIdx := range []string{":conflict.txt", ":1:conflict.txt", ":sparse-dir/", ":.", ":.."} {
		if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, missIdx, opts); !errors.Is(err, revision.ErrUnknownRevision) {
			t.Fatalf("Resolve(%q) = %v, want ErrUnknownRevision", missIdx, err)
		}
	}
	subDirOpts := opts
	subDirOpts.CommandPrefix = "dir/sub"
	for _, dotIdx := range []string{":.", ":.."} {
		if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, dotIdx, subDirOpts); !errors.Is(err, revision.ErrUnknownRevision) {
			t.Fatalf("Resolve(%q, prefix=dir/sub) = %v, want ErrUnknownRevision", dotIdx, err)
		}
	}

	// SHA256 evaluation with opts.Index = index.NewReader(nil) (FormatUnset)
	// returns *revision.UnknownRevisionError on :file.txt and succeeds on HEAD
	// without *object.FormatMismatchError!
	objs256 := newMemObjectStore(object.SHA256)
	refs256 := newMemRefStore(object.SHA256)
	b256 := mustBlob(t, objs256, "sha256-data\n")
	t256 := mustTree(t, objs256, treeSpec{Name: "file.txt", Mode: object.ModeRegular, Object: b256})
	c256 := mustCommit(t, objs256, t256, 5000, "sha256 init\n")
	refs256.setDirect("HEAD", c256.ID())
	opts256NilIdx := revparse.DefaultResolveOptions()
	opts256NilIdx.Index = index.NewReader(nil)
	var unkErr *revision.UnknownRevisionError
	if _, err := revparse.Resolve(ctx, objs256, refs256, object.SHA256, ":file.txt", opts256NilIdx); !errors.As(err, &unkErr) {
		t.Fatalf("SHA256 :file.txt with index.NewReader(nil) = %v, want *revision.UnknownRevisionError", err)
	}
	gotHead256, err := revparse.Resolve(ctx, objs256, refs256, object.SHA256, "HEAD", opts256NilIdx)
	if err != nil || gotHead256.Object.ID != c256.ID() {
		t.Fatalf("SHA256 HEAD with index.NewReader(nil) = (%+v, %v), want %s", gotHead256.Object, err, c256.ID())
	}

	// Concurrent evaluation reuse over shared Expression (REQ-revision-value, REQ-revision-read-only).
	sharedExpr, _ := revparse.Parse(object.SHA1, "HEAD:dir/nested.txt")
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				r, cErr := revparse.Eval(ctx, objs, refs, sharedExpr, opts)
				if cErr != nil || r.Object.ID != blobFile.ID() {
					t.Errorf("concurrent Eval = (%+v, %v)", r, cErr)
				}
			}
		}()
	}
	wg.Wait()

	// NewBlobExpressionResolver integrates with revision.ParseFilterSpec ("sparse:oid=<value>").
	blobResolver := revparse.NewBlobExpressionResolver(objs, refs, opts)
	filterOpts := revision.DefaultParseFilterOptions()
	filterOpts.BlobResolver = blobResolver
	parsedFilter, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid=HEAD:sparse-spec", filterOpts)
	if err != nil || parsedFilter.Kind() != revision.FilterKindSparseBlob {
		t.Fatalf("ParseFilterSpec(sparse:oid=HEAD:sparse-spec) = (%+v, %v)", parsedFilter, err)
	}
	// Non-blob resolution on sparse:oid= fails with ErrInvalidObjectFilter because KindKnown=true and Kind=KindTree.
	if _, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid=HEAD:dir", filterOpts); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("ParseFilterSpec(sparse:oid=HEAD:dir) = %v, want ErrInvalidObjectFilter", err)
	}
	// Disallowed form category on sparse:oid= fails with ErrFormRefused.
	filterOpts.AllowedForms = revision.FormFullID
	if _, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid=HEAD:sparse-spec", filterOpts); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("ParseFilterSpec(refused form) = %v, want ErrFormRefused", err)
	}
	// sparse:oid=FETCH_HEAD:sparse-spec with AllowedForms=FormReferenceName|FormTreePath
	// resolves refs/heads/FETCH_HEAD when FormSpecialName is excluded!
	refs.setDirect("refs/heads/FETCH_HEAD", cRefB.ID())
	filterOpts.AllowedForms = revision.FormReferenceName | revision.FormTreePath
	fhFilter, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid=FETCH_HEAD:sparse-spec", filterOpts)
	if err != nil {
		t.Fatalf("ParseFilterSpec(sparse:oid=FETCH_HEAD:sparse-spec, FormReferenceName|FormTreePath): %v", err)
	}
	if sid, ok := fhFilter.SparseBlobID(); !ok || sid != blobSparse.ID() {
		t.Fatalf("FETCH_HEAD SparseBlobID = (%s, %v), want %s", sid, ok, blobSparse.ID())
	}

	// Brace-bearing reference spellings without @{ or ^{ ("rel-{1}", "refs/heads/rel-{1}",
	// "rel-{1}@{0}", "rel-{1}@{u}") and "sparse:oid=rel-{1}:sparse-spec" /
	// "sparse:oid=HEAD^{/[{]}:sparse-spec".
	cBracedMsg := mustCommit(t, objs, rootTree, 2500, "commit with {brace} in message\n", cRefB)
	refs.setDirect("HEAD", cBracedMsg.ID())
	refs.setDirect("refs/heads/rel-{1}", cRefA.ID())
	refs.setDirect("refs/remotes/origin/rel-up", cRefZ.ID())
	refs.setHistoryNewestFirst("refs/heads/rel-{1}", []reflog.Entry{
		{OldID: cBase.ID(), NewID: cRefA.ID(), Committer: testIdent("Dev", 2100, 0), Message: "branch: Created"},
	})
	braceOpts := opts
	braceOpts.CommandPrefix = ""
	braceOpts.History = refs
	braceOpts.Tracking = revision.TrackingMap{
		"rel-{1}": {Upstream: reference.MustNewName("refs/remotes/origin/rel-up")},
	}
	for _, tc := range []struct {
		expr string
		want object.ID
	}{
		{"rel-{1}", cRefA.ID()},
		{"refs/heads/rel-{1}", cRefA.ID()},
		{"rel-{1}@{0}", cRefA.ID()},
		{"rel-{1}@{u}", cRefZ.ID()},
		{"HEAD^{/[{]}~0", cBracedMsg.ID()},
		{"HEAD^{/[{]}~1", cRefB.ID()},
	} {
		got, bErr := revparse.Resolve(ctx, objs, refs, object.SHA1, tc.expr, braceOpts)
		if bErr != nil || got.Object.ID != tc.want {
			t.Fatalf("Resolve(%q) = (%+v, %v), want %s", tc.expr, got.Object, bErr, tc.want)
		}
	}
	braceFilterOpts := revision.DefaultParseFilterOptions()
	braceFilterOpts.BlobResolver = revparse.NewBlobExpressionResolver(objs, refs, braceOpts)
	for _, spec := range []string{
		"sparse:oid=rel-{1}:sparse-spec",
		"sparse:oid=HEAD^{/[{]}:sparse-spec",
	} {
		bf, bfErr := revision.ParseFilterSpec(ctx, object.SHA1, spec, braceFilterOpts)
		if bfErr != nil {
			t.Fatalf("ParseFilterSpec(%q): %v", spec, bfErr)
		}
		if sid, ok := bf.SparseBlobID(); !ok || sid != blobSparse.ID() {
			t.Fatalf("ParseFilterSpec(%q) SparseBlobID = (%s, %v), want %s", spec, sid, ok, blobSparse.ID())
		}
	}

	// Pre-cancellation allowlist, refused-before-invalid, malformed grammar, and
	// combine: second-subfilter checks via BlobExpressionChecker on NewBlobExpressionResolver.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	nilDepsResolver := revparse.NewBlobExpressionResolver(nil, nil, revparse.DefaultResolveOptions())
	hex40 := mustHexID(t, object.SHA1, '3').String()

	allowlistCases := []struct {
		expr    string
		refused revision.FormCategory
		admit   revision.FormCategory
	}{
		{expr: "HEAD^{/fix}", refused: revision.FormSpecialName | revision.FormPeeling, admit: revision.FormSpecialName | revision.FormMessageSearch},
		{expr: "HEAD^{/fix{1,2}}", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormMessageSearch},
		{expr: "HEAD^{/[{]}~0", refused: revision.FormAll &^ revision.FormAncestorStep, admit: revision.FormSpecialName | revision.FormMessageSearch | revision.FormAncestorStep},
		{expr: "HEAD^{/[{]}~1", refused: revision.FormAll &^ revision.FormAncestorStep, admit: revision.FormSpecialName | revision.FormMessageSearch | revision.FormAncestorStep},
		{expr: "HEAD^{/[{]}:sp", refused: revision.FormAll &^ revision.FormTreePath, admit: revision.FormSpecialName | revision.FormMessageSearch | revision.FormTreePath},
		{expr: "HEAD^{/bug{1,2}}:sp", refused: revision.FormAll &^ revision.FormTreePath, admit: revision.FormSpecialName | revision.FormMessageSearch | revision.FormTreePath},
		{expr: "HEAD^{/bug{1,2}: details}", refused: revision.FormSpecialName | revision.FormTreePath, admit: revision.FormSpecialName | revision.FormMessageSearch},
		{expr: "HEAD^{/bug{1,2}: details}~0", refused: revision.FormAll &^ revision.FormAncestorStep, admit: revision.FormSpecialName | revision.FormMessageSearch | revision.FormAncestorStep},
		{expr: "HEAD^{/bug{1,2}..fix}", refused: revision.FormSpecialName | revision.FormRange, admit: revision.FormSpecialName | revision.FormMessageSearch},
		{expr: "HEAD^{/}..fix}", refused: revision.FormAll &^ revision.FormMessageSearch, admit: revision.FormAll &^ revision.FormRange},
		{expr: "HEAD^{/[}]..fix}", refused: revision.FormAll &^ revision.FormMessageSearch, admit: revision.FormAll &^ revision.FormRange},
		{expr: "HEAD^{/[}]..fix}:sp", refused: revision.FormAll &^ revision.FormTreePath, admit: revision.FormAll &^ revision.FormRange},
		{expr: "HEAD^{/[}]..fix}^!", refused: revision.FormAll &^ revision.FormParentSet, admit: revision.FormAll &^ revision.FormRange},
		{expr: "HEAD^{/a}^-1}", refused: revision.FormAll &^ revision.FormMessageSearch, admit: revision.FormAll &^ revision.FormParentSet},
		{expr: "^HEAD^{/a}..b}", refused: revision.FormAll &^ revision.FormRange, admit: revision.FormSpecialName | revision.FormMessageSearch | revision.FormRange},
		{expr: "HEAD^{/[{]}..HEAD", refused: revision.FormAll &^ revision.FormRange, admit: revision.FormSpecialName | revision.FormMessageSearch | revision.FormRange},
		{expr: "HEAD^{/[{]}...HEAD", refused: revision.FormAll &^ revision.FormRange, admit: revision.FormSpecialName | revision.FormMessageSearch | revision.FormRange},
		{expr: "HEAD^{/[{]}^!", refused: revision.FormAll &^ revision.FormParentSet, admit: revision.FormSpecialName | revision.FormMessageSearch | revision.FormParentSet},
		{expr: "HEAD^{/[{]}^@", refused: revision.FormAll &^ revision.FormParentSet, admit: revision.FormSpecialName | revision.FormMessageSearch | revision.FormParentSet},
		{expr: "HEAD^{/[{]}^-1", refused: revision.FormAll &^ revision.FormParentSet, admit: revision.FormSpecialName | revision.FormMessageSearch | revision.FormParentSet},
		{expr: "HEAD^{/bug{1,2}^!}", refused: revision.FormSpecialName | revision.FormParentSet, admit: revision.FormSpecialName | revision.FormMessageSearch},
		{expr: "HEAD^{/a}b}", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormMessageSearch},
		{expr: "rel-{1}:sp", refused: revision.FormAll &^ revision.FormTreePath, admit: revision.FormReferenceName | revision.FormTreePath},
		{expr: "rel-{1}@{0}", refused: revision.FormAll &^ revision.FormReferenceHistory, admit: revision.FormReferenceName | revision.FormReferenceHistory},
		{expr: "rel-{1}@{u}", refused: revision.FormAll &^ revision.FormTracking, admit: revision.FormReferenceName | revision.FormTracking},
		{expr: "HEAD^{/!-neg}", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormMessageSearch},
		{expr: "HEAD^{/!!bang}", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormMessageSearch},
		{expr: ":/!-neg", refused: revision.FormSpecialName, admit: revision.FormMessageSearch},
		{expr: ":/!!bang", refused: revision.FormSpecialName, admit: revision.FormMessageSearch},
		{expr: "HEAD^{blob}", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormPeeling},
		{expr: "HEAD^{}", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormPeeling},
		{expr: "main@{u}", refused: revision.FormReferenceName, admit: revision.FormReferenceName | revision.FormTracking},
		{expr: "main@{UPSTREAM}", refused: revision.FormReferenceName, admit: revision.FormReferenceName | revision.FormTracking},
		{expr: "main@{Push}", refused: revision.FormReferenceName, admit: revision.FormReferenceName | revision.FormTracking},
		{expr: "@{u}", refused: revision.FormReferenceName | revision.FormTracking, admit: revision.FormSpecialName | revision.FormTracking},
		{expr: "@@{u}", refused: revision.FormReferenceName | revision.FormTracking, admit: revision.FormSpecialName | revision.FormTracking},
		{expr: "HEAD@{0}", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormReferenceHistory},
		{expr: "@{0}", refused: revision.FormReferenceName | revision.FormReferenceHistory, admit: revision.FormSpecialName | revision.FormReferenceHistory},
		{expr: "@{-1}", refused: revision.FormSpecialName | revision.FormReferenceName, admit: revision.FormReferenceHistory},
		{expr: "@{-1}@{u}@{0}", refused: revision.FormReferenceHistory, admit: revision.FormReferenceHistory | revision.FormTracking},
		{expr: "HEAD~2", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormAncestorStep},
		{expr: "HEAD^2", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormParentStep},
		{expr: "^HEAD", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormRange},
		{expr: "^1", refused: revision.FormFullID, admit: revision.FormReferenceName | revision.FormRange},
		{expr: "..main", refused: revision.FormReferenceName | revision.FormRange, admit: revision.FormSpecialName | revision.FormReferenceName | revision.FormRange},
		{expr: "HEAD^@", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormParentSet},
		{expr: "HEAD^!", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormParentSet},
		{expr: "HEAD^-1", refused: revision.FormSpecialName, admit: revision.FormSpecialName | revision.FormParentSet},
		{expr: "@", refused: revision.FormReferenceName, admit: revision.FormSpecialName},
		{expr: "FETCH_HEAD", refused: revision.FormFullID | revision.FormShortID, admit: revision.FormSpecialName},
		{expr: "FETCH_HEAD", refused: revision.FormFullID | revision.FormShortID, admit: revision.FormReferenceName},
		{expr: "MERGE_HEAD", refused: revision.FormFullID | revision.FormShortID, admit: revision.FormSpecialName},
		{expr: "MERGE_HEAD", refused: revision.FormFullID | revision.FormShortID, admit: revision.FormReferenceName},
		{expr: "FETCH_HEAD:sp", refused: revision.FormFullID | revision.FormTreePath, admit: revision.FormReferenceName | revision.FormTreePath},
		{expr: "MERGE_HEAD:sp", refused: revision.FormFullID | revision.FormTreePath, admit: revision.FormReferenceName | revision.FormTreePath},
		{expr: "HEAD", refused: revision.FormFullID | revision.FormShortID, admit: revision.FormSpecialName},
		{expr: "HEAD", refused: revision.FormFullID | revision.FormShortID, admit: revision.FormReferenceName},
		{expr: "ORIG_HEAD", refused: revision.FormFullID | revision.FormShortID, admit: revision.FormSpecialName},
		{expr: "AUTO_MERGE", refused: revision.FormFullID | revision.FormShortID, admit: revision.FormSpecialName},
		{expr: "deadbeef", refused: revision.FormFullID, admit: revision.FormShortID},
		{expr: "deadbeef", refused: revision.FormFullID, admit: revision.FormReferenceName},
		{expr: hex40, refused: revision.FormShortID, admit: revision.FormReferenceName},
		{expr: "v1.0-3-gdeadbeef", refused: revision.FormFullID | revision.FormShortID, admit: revision.FormDescribeSpelling},
		{expr: "v1.0-3-gdeadbeef", refused: revision.FormFullID | revision.FormShortID, admit: revision.FormReferenceName},
		{expr: "foo-gdeadbeef", refused: revision.FormDescribeSpelling, admit: revision.FormReferenceName},
		{expr: "refs/heads/main", refused: revision.FormFullID | revision.FormShortID | revision.FormSpecialName, admit: revision.FormReferenceName},
	}
	for _, tc := range allowlistCases {
		if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "sparse:oid="+tc.expr, revision.ParseFilterOptions{
			AllowedForms: tc.refused,
			BlobResolver: nilDepsResolver,
		}); !errors.Is(err, revision.ErrFormRefused) {
			t.Fatalf("expr %q with AllowedForms=%s: got %v, want ErrFormRefused", tc.expr, tc.refused, err)
		}
		_, admitErr := revision.ParseFilterSpec(canceledCtx, object.SHA1, "sparse:oid="+tc.expr, revision.ParseFilterOptions{
			AllowedForms: tc.admit,
			BlobResolver: nilDepsResolver,
		})
		if !errors.Is(admitErr, revision.ErrMissingDependency) && !errors.Is(admitErr, revision.ErrInvalidExpression) {
			t.Fatalf("expr %q with AllowedForms=%s and nil deps: got %v, want ErrMissingDependency or ErrInvalidExpression (range)", tc.expr, tc.admit, admitErr)
		}
	}

	refusedBeforeInvalid := []struct {
		expr    string
		allowed revision.FormCategory
	}{
		{expr: "..", allowed: revision.FormFullID},
		{expr: "...", allowed: revision.FormFullID},
		{expr: "^", allowed: revision.FormFullID},
		{expr: "~1", allowed: revision.FormFullID},
		{expr: "^{commit}", allowed: revision.FormAll &^ revision.FormPeeling},
		{expr: "^{/fix}", allowed: revision.FormAll &^ revision.FormMessageSearch},
		{expr: "^!", allowed: revision.FormFullID},
		{expr: "HEAD~abc", allowed: revision.FormSpecialName | revision.FormReferenceName},
		{expr: "HEAD^abc", allowed: revision.FormSpecialName | revision.FormReferenceName},
		{expr: "HEAD^{bogus}", allowed: revision.FormSpecialName | revision.FormReferenceName},
		{expr: "HEAD^{blob", allowed: revision.FormSpecialName | revision.FormReferenceName},
		{expr: "HEAD^{/unclosed", allowed: revision.FormSpecialName | revision.FormReferenceName},
		{expr: "HEAD^{/[^{]}", allowed: revision.FormSpecialName | revision.FormReferenceName},
		{expr: "HEAD^{/[^{]}", allowed: revision.FormAll &^ revision.FormPeeling},
		{expr: "HEAD^{/[^{]}", allowed: revision.FormAll &^ revision.FormMessageSearch},
		{expr: "HEAD^{/[{]}@{0}", allowed: revision.FormAll &^ revision.FormReferenceHistory},
		{expr: "HEAD^{/[{]}@{0}", allowed: revision.FormAll &^ revision.FormMessageSearch},
		{expr: "HEAD@{0", allowed: revision.FormSpecialName | revision.FormReferenceName},
		{expr: "HEAD^{commit}@{0}", allowed: revision.FormSpecialName | revision.FormReferenceName | revision.FormPeeling},
		{expr: "HEAD^{commit}@{0}", allowed: revision.FormSpecialName | revision.FormReferenceName | revision.FormReferenceHistory},
		{expr: "HEAD^!:sp", allowed: revision.FormSpecialName | revision.FormReferenceName | revision.FormTreePath},
	}
	for _, tc := range refusedBeforeInvalid {
		if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "sparse:oid="+tc.expr, revision.ParseFilterOptions{
			AllowedForms: tc.allowed,
			BlobResolver: nilDepsResolver,
		}); !errors.Is(err, revision.ErrFormRefused) {
			t.Fatalf("expr %q with AllowedForms=%s = %v, want ErrFormRefused ahead of ErrInvalidExpression", tc.expr, tc.allowed, err)
		}
	}

	for _, badExpr := range []string{
		"^", "..", "...", "--all", "~1", "^!",
		"HEAD~abc", "HEAD^abc", "HEAD^{unknown}", "HEAD^{blob", "HEAD^{/unclosed", "HEAD@{0",
		"HEAD^{/[^{]}", "HEAD^{/[{]}@{0}", ":/!bad", ":/!", "HEAD^{/!bad}", "HEAD^{/!}",
		"HEAD^-0", "HEAD^-99999999999999999999999", "HEAD~99999999999999999999999", "HEAD^99999999999999999999999",
		"HEAD^!:sp", "HEAD^{commit}@{0}",
		"main@{-1}", "@{-0}", "@{-99999999999999999999999}",
		"@{u}@{u}", "@{-1}@{u}@{u}", "@{u}@{-1}", "@{-1}@{-1}", "@{1}@{u}", "main@{1}@{1}", "main@{u}@{push}", "@{0}@{0}",
	} {
		if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "sparse:oid="+badExpr, revision.ParseFilterOptions{
			AllowedForms: revision.FormAll,
			BlobResolver: braceFilterOpts.BlobResolver,
		}); !errors.Is(err, revision.ErrInvalidExpression) {
			t.Fatalf("malformed expr %q = %v, want ErrInvalidExpression", badExpr, err)
		}
	}

	// Two-character ":/" has length 2 and parses as stage-0 index path "/" rather than ":/text" message search.
	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "sparse:oid=:/", revision.ParseFilterOptions{
		AllowedForms: revision.FormAll &^ revision.FormIndexPath,
		BlobResolver: braceFilterOpts.BlobResolver,
	}); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("sparse:oid=:/ without FormIndexPath = %v, want ErrFormRefused", err)
	}
	if _, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid=:/", revision.ParseFilterOptions{
		AllowedForms: revision.FormAll,
		BlobResolver: braceFilterOpts.BlobResolver,
	}); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("sparse:oid=:/ with FormAll = %v, want ErrUnknownRevision", err)
	}

	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "combine:sparse:oid=HEAD:sparse-spec+sparse:oid=HEAD%7e1:sparse-spec", revision.ParseFilterOptions{
		AllowedForms: revision.FormSpecialName | revision.FormTreePath,
		BlobResolver: braceFilterOpts.BlobResolver,
	}); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("combine second-subfilter FormRefused = %v, want ErrFormRefused ahead of cancel", err)
	}
}

func TestEvaluateAllProgrammaticConstructorsSHA1AndSHA256(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			objs := newMemObjectStore(format)
			refs := newMemRefStore(format)

			blob := mustBlob(t, objs, "payload-"+format.String()+"\n")
			subTree := mustTree(t, objs, treeSpec{Name: "leaf.txt", Mode: object.ModeRegular, Object: blob})
			rootTree := mustTree(t, objs, treeSpec{Name: "dir", Mode: object.ModeDir, Object: subTree})
			c1 := mustCommit(t, objs, rootTree, 1700000100, "first commit\n\nbody one\n")
			c2 := mustCommit(t, objs, rootTree, 1700000200, "second commit\n\nbody two\n", c1)
			cSide := mustCommit(t, objs, rootTree, 1700000250, "side commit\n\nbody side\n", c1)
			cMerge := mustCommit(t, objs, rootTree, 1700000300, "merge commit\n\nbody merge\n", c2, cSide)
			tagMerge := mustTag(t, objs, cMerge, "v1.0", 1700000350, "annotated\n")

			refs.setSymbolic("HEAD", "refs/heads/main")
			refs.setDirect("refs/heads/main", cMerge.ID())
			refs.setDirect("refs/heads/side", cSide.ID())
			refs.setDirect("refs/tags/v1.0", tagMerge.ID())
			refs.setDirect("refs/remotes/origin/main", c2.ID())
			refs.setDirect("refs/remotes/origin/side", c1.ID())

			refs.setHistoryNewestFirst("HEAD", []reflog.Entry{
				{OldID: cSide.ID(), NewID: cMerge.ID(), Committer: testIdent("Dev", 1700000300, 0), Message: "checkout: moving from side to main"},
			})
			refs.setHistoryNewestFirst("refs/heads/main", []reflog.Entry{
				{OldID: c2.ID(), NewID: cMerge.ID(), Committer: testIdent("Dev", 1700000300, 0), Message: "merge"},
			})
			refs.setHistoryNewestFirst("refs/remotes/origin/side", []reflog.Entry{
				{OldID: c1.ID(), NewID: c1.ID(), Committer: testIdent("Dev", 1700000100, 0), Message: "fetch"},
			})

			idx := mustIndexWithEntries(t, format,
				index.Entry{Path: "staged.txt", Stage: index.StageMerged, Mode: object.ModeRegular, ID: blob.ID()},
			)

			opts := revparse.DefaultResolveOptions()
			opts.History = refs
			opts.Index = index.NewReader(idx)
			opts.RegexCompiler = testERECompiler()
			opts.OperationNames = revparse.OperationNames{
				FetchHead:  []revparse.FetchHeadRecord{{ID: cSide.ID()}},
				MergeHeads: []object.ID{c2.ID()},
			}
			opts.Tracking = revision.TrackingMap{
				"main":            {Upstream: reference.MustNewName("refs/remotes/origin/main"), Push: reference.MustNewName("refs/remotes/origin/main")},
				"refs/heads/main": {Push: reference.MustNewName("refs/remotes/origin/main")},
				"side":            {Upstream: reference.MustNewName("refs/remotes/origin/side"), Push: reference.MustNewName("refs/remotes/origin/side")},
			}

			bHead := revparse.BaseHEAD()
			bAt := revparse.BaseAt()
			bRef, err := revparse.BaseReference(reference.MustNewName("refs/heads/main"))
			if err != nil {
				t.Fatal(err)
			}
			bSpell, err := revparse.BaseSpelling("main")
			if err != nil {
				t.Fatal(err)
			}
			bPrior, err := revparse.BasePriorCheckout(1)
			if err != nil {
				t.Fatal(err)
			}

			mustConstruct := func(expr revparse.Expression, cErr error) revparse.Expression {
				t.Helper()
				if cErr != nil {
					t.Fatalf("constructor failed: %v", cErr)
				}
				return expr
			}

			predMatchFirst := revision.MessagePredicateFunc(func(_ context.Context, msg []byte) (bool, error) {
				return strings.Contains(string(msg), "body one"), nil
			})

			eLit := mustConstruct(revparse.NewLiteralID(cMerge.ID()))
			eShort := mustConstruct(revparse.NewShortID(format, cMerge.ID().String()[:10]))
			eRef := mustConstruct(revparse.NewReference(reference.MustNewName("refs/heads/main")))
			eAt := revparse.NewAt()
			eOp := mustConstruct(revparse.NewOperationName(revparse.OperationFetchHead))
			eAmbig := mustConstruct(revparse.NewAmbiguousSpelling(format, "v1.0"))
			ePrior := mustConstruct(revparse.NewPriorCheckout(1))
			eTrackSpell := mustConstruct(revparse.NewTracking(bSpell, revparse.TrackingUpstream))
			eTrackRef := mustConstruct(revparse.NewTracking(bRef, revparse.TrackingPush))
			if _, err := revparse.NewTracking(bRef, revparse.TrackingNone); !errors.Is(err, revision.ErrInvalidExpression) {
				t.Fatalf("NewTracking(TrackingNone) = %v, want ErrInvalidExpression", err)
			}
			eHistHead := mustConstruct(revparse.NewHistoryOrdinal(bHead, revparse.TrackingNone, 0))
			eHistAt := mustConstruct(revparse.NewHistoryOrdinal(bAt, revparse.TrackingNone, 0))
			eHistRef := mustConstruct(revparse.NewHistoryOrdinal(bRef, revparse.TrackingNone, 1))
			eHistPrior := mustConstruct(revparse.NewHistoryInstant(bPrior, revparse.TrackingUpstream, 1700000100))
			eIdx := mustConstruct(revparse.NewIndexPath(0, "staged.txt"))
			eGlobPat := mustConstruct(revparse.NewGlobalSearchPattern("first commit", false))
			eGlobPred := mustConstruct(revparse.NewGlobalSearchPredicate(predMatchFirst, false))
			eParent := mustConstruct(revparse.WithParent(eLit, 2))
			eAnc := mustConstruct(revparse.WithAncestor(eShort, 2))
			ePeel := mustConstruct(revparse.WithPeel(eAmbig, revparse.PeelCommit))
			eMsgPat := mustConstruct(revparse.WithMessageSearchPattern(eRef, "second commit", false))
			eMsgPred := mustConstruct(revparse.WithMessageSearchPredicate(eAt, predMatchFirst, false))
			eTreeComp := mustConstruct(revparse.WithTreeComponents(eLit, []string{"dir", "leaf.txt"}))
			eTreePath := mustConstruct(revparse.WithTreePath(eOp, "dir/leaf.txt"))

			singleChecks := []struct {
				name string
				expr revparse.Expression
				want object.ID
			}{
				{"NewLiteralID", eLit, cMerge.ID()},
				{"NewShortID", eShort, cMerge.ID()},
				{"NewReference", eRef, cMerge.ID()},
				{"NewAt", eAt, cMerge.ID()},
				{"NewOperationName", eOp, cSide.ID()},
				{"NewAmbiguousSpelling", eAmbig, tagMerge.ID()},
				{"NewPriorCheckout", ePrior, cSide.ID()},
				{"NewTracking(BaseSpelling)", eTrackSpell, c2.ID()},
				{"NewTracking(BaseReference)", eTrackRef, c2.ID()},
				{"NewHistoryOrdinal(BaseHEAD)", eHistHead, cMerge.ID()},
				{"NewHistoryOrdinal(BaseAt)", eHistAt, cMerge.ID()},
				{"NewHistoryOrdinal(BaseReference)", eHistRef, c2.ID()},
				{"NewHistoryInstant(BasePriorCheckout+Upstream)", eHistPrior, c1.ID()},
				{"NewIndexPath", eIdx, blob.ID()},
				{"NewGlobalSearchPattern", eGlobPat, c1.ID()},
				{"NewGlobalSearchPredicate", eGlobPred, c1.ID()},
				{"WithParent", eParent, cSide.ID()},
				{"WithAncestor", eAnc, c1.ID()},
				{"WithPeel", ePeel, cMerge.ID()},
				{"WithMessageSearchPattern", eMsgPat, c2.ID()},
				{"WithMessageSearchPredicate", eMsgPred, c1.ID()},
				{"WithTreeComponents", eTreeComp, blob.ID()},
				{"WithTreePath", eTreePath, blob.ID()},
			}
			for _, sc := range singleChecks {
				res, sErr := revparse.ResolveObject(ctx, objs, refs, sc.expr, opts)
				if sErr != nil || res.ID != sc.want {
					t.Fatalf("%s (%v): got (%+v, %v), want %s", sc.name, format, res, sErr, sc.want)
				}
			}

			eTwoDot := mustConstruct(revparse.NewTwoDotRange(ePrior, eRef))
			eSym := mustConstruct(revparse.NewSymmetricRange(eTrackSpell, ePrior))
			eNeg := mustConstruct(revparse.NewNegative(ePrior))
			eAllP := mustConstruct(revparse.NewAllParentsSet(eLit))
			eOnly := mustConstruct(revparse.NewCommitOnlySet(eLit))
			eExclP := mustConstruct(revparse.NewExcludeParentSet(eLit, 2))

			for _, rc := range []struct {
				name     string
				expr     revparse.Expression
				wantKind revparse.RangeKind
			}{
				{"NewTwoDotRange", eTwoDot, revparse.RangeTwoDot},
				{"NewSymmetricRange", eSym, revparse.RangeSymmetric},
				{"NewNegative", eNeg, revparse.RangeNegative},
				{"NewAllParentsSet", eAllP, revparse.RangeAllParents},
				{"NewCommitOnlySet", eOnly, revparse.RangeCommitOnly},
				{"NewExcludeParentSet", eExclP, revparse.RangeExcludeParent},
			} {
				rRes, rErr := revparse.ResolveRange(ctx, objs, refs, rc.expr, opts)
				if rErr != nil || rRes.Kind != rc.wantKind {
					t.Fatalf("%s (%v): got (%+v, %v), want kind %v", rc.name, format, rRes, rErr, rc.wantKind)
				}
			}
		})
	}
}

func TestEvalStepEquivalenceProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	objs := newMemObjectStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	blob := mustBlob(t, objs, "p\n")
	tree := mustTree(t, objs, treeSpec{Name: "p", Mode: object.ModeRegular, Object: blob})

	const chainLen = 8
	commits := make([]object.Commit, chainLen)
	for i := 0; i < chainLen; i++ {
		var parents []object.Commit
		if i > 0 {
			parents = []object.Commit{commits[i-1]}
		}
		commits[i] = mustCommit(t, objs, tree, int64(1000+i*10), "c\n", parents...)
	}
	refs.setDirect("HEAD", commits[chainLen-1].ID())
	opts := revparse.DefaultResolveOptions()

	rapid.Check(t, func(t *rapid.T) {
		a := rapid.IntRange(0, 5).Draw(t, "a")
		b := rapid.IntRange(0, 5).Draw(t, "b")
		head, _ := revparse.NewReference(reference.MustNewName("HEAD"))
		step1, _ := revparse.WithAncestor(head, a)
		step2, _ := revparse.WithAncestor(step1, b)
		combined, _ := revparse.WithAncestor(head, a+b)

		resChained, errChained := revparse.ResolveObject(ctx, objs, refs, step2, opts)
		resCombined, errCombined := revparse.ResolveObject(ctx, objs, refs, combined, opts)

		total := a + b
		if total >= chainLen {
			if !errors.Is(errChained, revision.ErrUnknownRevision) || !errors.Is(errCombined, revision.ErrUnknownRevision) {
				t.Fatalf("steps=%d: chained=%v combined=%v, want ErrUnknownRevision", total, errChained, errCombined)
			}
			return
		}
		wantID := commits[chainLen-1-total].ID()
		if errChained != nil || errCombined != nil || resChained.ID != wantID || resCombined.ID != wantID {
			t.Fatalf("steps=%d: chained=(%v,%v) combined=(%v,%v), want %v", total, resChained.ID, errChained, resCombined.ID, errCombined, wantID)
		}
	})
}

func TestObjectResultTreeAndIndexPathProvenance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	objs := newMemObjectStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	shBlob := mustBlob(t, objs, "#!/bin/sh\necho hi\n")
	shEnt, err := object.NewEntry("run.sh", object.ModeExecutable, shBlob)
	if err != nil {
		t.Fatal(err)
	}
	subTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{shEnt})
	if err != nil {
		t.Fatal(err)
	}
	objs.put(subTree)
	dirEnt, err := object.NewEntry("bin", object.ModeDir, subTree)
	if err != nil {
		t.Fatal(err)
	}
	rootTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{dirEnt})
	if err != nil {
		t.Fatal(err)
	}
	objs.put(rootTree)
	cm := mustCommit(t, objs, rootTree, 1700000000, "fix: bug in run.sh\n")
	refs.setDirect("HEAD", cm.ID())

	ro := revparse.DefaultResolveOptions()
	ro.CommandPrefix = "bin/"
	idxVal := mustIndexWithEntries(t, object.SHA1, index.Entry{
		Path:  "bin/run.sh",
		Mode:  object.ModeExecutable,
		ID:    shBlob.ID(),
		Stage: index.StageMerged,
	})
	ro.Index = index.NewReader(idxVal)

	for _, exprStr := range []string{"HEAD:./run.sh", "HEAD:bin/run.sh", ":0:./run.sh", ":0:bin/run.sh"} {
		parsed, pErr := revparse.Parse(object.SHA1, exprStr)
		if pErr != nil {
			t.Fatalf("Parse(%q): %v", exprStr, pErr)
		}
		res, eErr := revparse.ResolveObject(ctx, objs, refs, parsed, ro)
		if eErr != nil {
			t.Fatalf("ResolveObject(%q): %v", exprStr, eErr)
		}
		if res.ID != shBlob.ID() || res.Path != "bin/run.sh" || res.Mode != object.ModeExecutable {
			t.Fatalf("ResolveObject(%q) = (id=%s, path=%q, mode=%v), want (%s, bin/run.sh, 100755)", exprStr, res.ID, res.Path, res.Mode, shBlob.ID())
		}
	}

	// Programmatic WithPeel(PeelBlob) over a tree-path expression preserves Path and Mode provenance.
	baseExpr, err := revparse.Parse(object.SHA1, "HEAD:bin/run.sh")
	if err != nil {
		t.Fatal(err)
	}
	peeledExpr, err := revparse.WithPeel(baseExpr, revparse.PeelBlob)
	if err != nil {
		t.Fatal(err)
	}
	peeledRes, err := revparse.ResolveObject(ctx, objs, refs, peeledExpr, ro)
	if err != nil {
		t.Fatalf("ResolveObject(WithPeel): %v", err)
	}
	if peeledRes.ID != shBlob.ID() || peeledRes.Path != "bin/run.sh" || peeledRes.Mode != object.ModeExecutable {
		t.Fatalf("ResolveObject(WithPeel) = (id=%s, path=%q, mode=%v)", peeledRes.ID, peeledRes.Path, peeledRes.Mode)
	}
}
