package revparse_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDWIMLookupOrderAmbiguityDataAndHints(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-direct-reference",
		"REQ-revision-literal-operands",
		"REQ-revision-ambiguous-spelling",
		"REQ-revision-lookup-permission",
		"REQ-revision-object-result",
		"REQ-revision-full-id",
		"REQ-revision-short-id",
		"REQ-revision-id-length",
		"REQ-revision-hints",
		"REQ-revision-name-order",
		"REQ-revision-reference-resolution",
		"REQ-revision-operation-names",
		"REQ-revision-at",
		"REQ-revision-describe",
		"REQ-revision-ambiguity-data",
		"REQ-revision-ambiguous-prefix",
		"REQ-revision-read-failure",
	)

	ctx := context.Background()
	objs := newMemObjectStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	blob := mustBlob(t, objs, "blob-payload\n")
	tree := mustTree(t, objs, treeSpec{Name: "f.txt", Mode: object.ModeRegular, Object: blob})
	c1 := mustCommit(t, objs, tree, 1000, "initial\n")
	c2 := mustCommit(t, objs, tree, 2000, "second\n", c1)
	tagC1 := mustTag(t, objs, c1, "v1.0", 2500, "release\n")

	// 1. Full hex ID wins over matching branch name without requiring object existence,
	// while reporting the branch in Alternatives (REQ-revision-full-id, REQ-revision-ambiguity-data).
	missingFullHex := strings.Repeat("d", 40)
	refs.setDirect("refs/heads/"+missingFullHex, c1.ID())
	resFull, err := revparse.Resolve(ctx, objs, refs, object.SHA1, missingFullHex, revparse.DefaultResolveOptions())
	if err != nil {
		t.Fatalf("Resolve(40hex): %v", err)
	}
	if resFull.Object.ID.String() != missingFullHex || !resFull.Object.MatchedReference.IsZero() {
		t.Fatalf("unexpected full-id result: %+v", resFull.Object)
	}
	if len(resFull.Object.Alternatives) != 1 || resFull.Object.Alternatives[0].Reference.String() != "refs/heads/"+missingFullHex || resFull.Object.Alternatives[0].ID != c1.ID() {
		t.Fatalf("expected ref alternative on full-id resolution, got %+v", resFull.Object.Alternatives)
	}

	// Refusing FormFullID resolves the 40-hex branch name when present, and fails
	// with ErrFormRefused (not ErrUnknownRevision) when absent (REQ-revision-lookup-permission).
	noFullOpts := revparse.DefaultResolveOptions()
	noFullOpts.AllowedForms = revision.FormReferenceName
	resRefOnly, err := revparse.Resolve(ctx, nil, refs, object.SHA1, missingFullHex, noFullOpts)
	if err != nil || resRefOnly.Object.ID != c1.ID() || resRefOnly.Object.MatchedReference.String() != "refs/heads/"+missingFullHex {
		t.Fatalf("Resolve(40hex, names-only) = (%+v, %v)", resRefOnly.Object, err)
	}
	absentFullHex := strings.Repeat("e", 40)
	if _, err := revparse.Resolve(ctx, nil, refs, object.SHA1, absentFullHex, noFullOpts); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("Resolve(absent 40hex, names-only) = %v, want ErrFormRefused", err)
	}

	// 2. Six-rule precedence + Alternatives including object-prefix match (REQ-revision-name-order, REQ-revision-ambiguity-data).
	shortPfx := blob.ID().String()[:6]
	refs.setDirect("refs/tags/"+shortPfx, tagC1.ID())
	refs.setDirect("refs/heads/"+shortPfx, c2.ID())
	refs.setSymbolic("refs/remotes/"+shortPfx+"/HEAD", "refs/remotes/"+shortPfx+"/main")
	refs.setDirect("refs/remotes/"+shortPfx+"/main", c1.ID())

	resSix, err := revparse.Resolve(ctx, objs, refs, object.SHA1, shortPfx, revparse.DefaultResolveOptions())
	if err != nil {
		t.Fatalf("Resolve(shortPfx): %v", err)
	}
	if resSix.Object.ID != tagC1.ID() || resSix.Object.MatchedReference.String() != "refs/tags/"+shortPfx {
		t.Fatalf("tag should win over branch and prefix: %+v", resSix.Object)
	}
	// Expect 2 remaining ref alternatives + 1 object-prefix alternative.
	if len(resSix.Object.Alternatives) != 3 || !resSix.Object.Alternatives[2].IsObjectPrefix || resSix.Object.Alternatives[2].ID != blob.ID() {
		t.Fatalf("unexpected Alternatives: %+v", resSix.Object.Alternatives)
	}

	// Direct reference bypasses 6-rule expansion: NewReference("refs/heads/"+shortPfx) resolves c2 directly.
	directBranch, _ := revparse.NewReference(reference.MustNewName("refs/heads/" + shortPfx))
	resDirect, err := revparse.ResolveObject(ctx, nil, refs, directBranch, revparse.DefaultResolveOptions())
	if err != nil || resDirect.ID != c2.ID() || len(resDirect.Alternatives) != 0 {
		t.Fatalf("direct NewReference result = (%+v, %v)", resDirect, err)
	}

	// Names-only lookup of non-existent hex prefix "cafe" ends in ErrFormRefused without touching objs.
	objsBefore := objs.reads()
	if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, "cafe", noFullOpts); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("Resolve(cafe, names-only) = %v, want ErrFormRefused", err)
	}
	if objs.reads() != objsBefore {
		t.Fatalf("names-only lookup probed object store (%d -> %d)", objsBefore, objs.reads())
	}

	// 3. Bare `@`, `HEAD`, `FETCH_HEAD`, `MERGE_HEAD`, and strict refpolicy compatibility.
	refs.setSymbolic("HEAD", "refs/heads/main")
	refs.setDirect("refs/heads/main", c2.ID())
	resAt, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "@", revparse.DefaultResolveOptions())
	if err != nil || resAt.Object.ID != c2.ID() || resAt.Object.MatchedReference.String() != "HEAD" || resAt.Object.ResolvedReference.String() != "refs/heads/main" {
		t.Fatalf("Resolve(@) = (%+v, %v)", resAt.Object, err)
	}

	strictRefs := reference.WrapValidator(refs, refpolicy.NewValidator(refpolicy.DefaultOptions()))
	resStrictMain, err := revparse.Resolve(ctx, nil, strictRefs, object.SHA1, "main", revparse.DefaultResolveOptions())
	if err != nil || resStrictMain.Object.ID != c2.ID() || resStrictMain.Object.MatchedReference.String() != "refs/heads/main" {
		t.Fatalf("Resolve(main) over strict refpolicy validator = (%+v, %v)", resStrictMain.Object, err)
	}

	opOpts := revparse.DefaultResolveOptions()
	opOpts.OperationNames = revparse.OperationNames{
		FetchHead:  []revparse.FetchHeadRecord{{ID: c1.ID(), NotForMerge: false}},
		MergeHeads: []object.ID{c2.ID()},
	}
	resFH, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "FETCH_HEAD", opOpts)
	if err != nil || resFH.Object.ID != c1.ID() || !resFH.Object.MatchedReference.IsZero() {
		t.Fatalf("Resolve(FETCH_HEAD) = (%+v, %v)", resFH.Object, err)
	}
	resMH, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "MERGE_HEAD", opOpts)
	if err != nil || resMH.Object.ID != c2.ID() {
		t.Fatalf("Resolve(MERGE_HEAD) = (%+v, %v)", resMH.Object, err)
	}

	// 4. Describe spelling resolves trailing hex with commit disambiguation (REQ-revision-describe).
	descSpell := "v1.0-4-g" + c2.ID().String()[:8]
	resDesc, err := revparse.Resolve(ctx, objs, refs, object.SHA1, descSpell, revparse.DefaultResolveOptions())
	if err != nil || resDesc.Object.ID != c2.ID() || !resDesc.Object.MatchedReference.IsZero() {
		t.Fatalf("Resolve(%q) = (%+v, %v)", descSpell, resDesc.Object, err)
	}

	// 5. Short-ID disambiguation across Scanner-only and MemberReaders, hints, and AmbiguousIDError ordering.
	altStore := newMemObjectStore(object.SHA1)
	altBlob := mustBlob(t, altStore, "borrowed-alternates-blob\n")
	unionObjs := unionMemberObjects{
		format:  object.SHA1,
		members: []object.Reader{scannerOnlyObjects{base: objs}, scannerOnlyObjects{base: altStore}},
	}
	resBorrowed, err := revparse.Resolve(ctx, unionObjs, refs, object.SHA1, altBlob.ID().String()[:8], revparse.DefaultResolveOptions())
	if err != nil || resBorrowed.Object.ID != altBlob.ID() {
		t.Fatalf("Resolve(borrowed short-id) = (%+v, %v)", resBorrowed.Object, err)
	}

	// Unique prefix candidate wins even when hint does not match its kind (REQ-revision-hints).
	hintCommitOpts := revparse.DefaultResolveOptions()
	hintCommitOpts.Disambiguate = revision.HintCommit
	resUniqueBlob, err := revparse.Resolve(ctx, unionObjs, refs, object.SHA1, altBlob.ID().String()[:8], hintCommitOpts)
	if err != nil || resUniqueBlob.Object.ID != altBlob.ID() {
		t.Fatalf("unique blob prefix under HintCommit = (%+v, %v), want %v", resUniqueBlob.Object, err, altBlob.ID())
	}

	// Synthesize objects sharing a 4-nibble prefix across tag, commit, tree, blob to verify
	// hint disambiguation and AmbiguousIDError candidate ordering (tag, commit, tree, blob).
	collideStore := newMemObjectStore(object.SHA1)
	var (
		colBlob   object.Blob
		colTree   object.Tree
		colCommit object.Commit
		colTag    object.Tag
	)
	for i := 0; ; i++ {
		b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("b-"+strconv.Itoa(i)))
		if strings.HasPrefix(b.ID().String(), "abcd") {
			collideStore.put(b)
			colBlob = object.BindReader(b, collideStore).(object.Blob)
			break
		}
	}
	for i := 0; ; i++ {
		e, _ := object.NewEntry("f-"+strconv.Itoa(i), object.ModeRegular, colBlob)
		tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e})
		if strings.HasPrefix(tr.ID().String(), "abcd") {
			collideStore.put(tr)
			colTree = object.BindReader(tr, collideStore).(object.Tree)
			break
		}
	}
	for i := 0; ; i++ {
		c := mustCommitWithNonce(t, collideStore, colTree, int64(1000+i))
		if strings.HasPrefix(c.ID().String(), "abcd") {
			collideStore.put(c)
			colCommit = object.BindReader(c, collideStore).(object.Commit)
			break
		}
	}
	for i := 0; ; i++ {
		tg := mustTagWithNonce(t, collideStore, colCommit, int64(2000+i))
		if strings.HasPrefix(tg.ID().String(), "abcd") {
			collideStore.put(tg)
			colTag = object.BindReader(tg, collideStore).(object.Tag)
			break
		}
	}

	// HintNone -> AmbiguousIDError ordered [tag, commit, tree, blob].
	_, err = revparse.Resolve(ctx, collideStore, refs, object.SHA1, "abcd", revparse.DefaultResolveOptions())
	var ambErr *revision.AmbiguousIDError
	if !errors.As(err, &ambErr) || !errors.Is(err, revision.ErrAmbiguousID) {
		t.Fatalf("expected AmbiguousIDError on abcd, got %v", err)
	}
	wantOrder := []revision.AmbiguousCandidate{
		{ID: colTag.ID(), Kind: object.KindTag},
		{ID: colCommit.ID(), Kind: object.KindCommit},
		{ID: colTree.ID(), Kind: object.KindTree},
		{ID: colBlob.ID(), Kind: object.KindBlob},
	}
	if !slices.Equal(ambErr.Candidates, wantOrder) {
		t.Fatalf("AmbiguousIDError.Candidates = %+v, want %+v", ambErr.Candidates, wantOrder)
	}

	// HintCommit -> selects colCommit uniquely; HintTree -> colTree; HintBlob -> colBlob.
	for _, tc := range []struct {
		hint revision.DisambiguationHint
		want object.ID
	}{
		{revision.HintCommit, colCommit.ID()},
		{revision.HintTree, colTree.ID()},
		{revision.HintBlob, colBlob.ID()},
	} {
		o := revparse.DefaultResolveOptions()
		o.Disambiguate = tc.hint
		got, hErr := revparse.Resolve(ctx, collideStore, refs, object.SHA1, "abcd", o)
		if hErr != nil || got.Object.ID != tc.want {
			t.Fatalf("Resolve(abcd, %v) = (%+v, %v), want %v", tc.hint, got.Object, hErr, tc.want)
		}
	}

	// HintCommittish matches both colTag (peels to commit) and colCommit -> AmbiguousIDError with those 2!
	committishOpts := revparse.DefaultResolveOptions()
	committishOpts.Disambiguate = revision.HintCommittish
	_, err = revparse.Resolve(ctx, collideStore, refs, object.SHA1, "abcd", committishOpts)
	if !errors.As(err, &ambErr) || len(ambErr.Candidates) != 2 || ambErr.Candidates[0].ID != colTag.ID() || ambErr.Candidates[1].ID != colCommit.ID() {
		t.Fatalf("HintCommittish AmbiguousIDError = %+v, err=%v", ambErr, err)
	}

	// When 0 candidates match hint (e.g., 2 blobs sharing prefix under HintCommit), all candidates are reported.
	twoBlobsStore := newMemObjectStore(object.SHA1)
	twoBlobsStore.put(colBlob)
	for i := 0; ; i++ {
		b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("other-"+strconv.Itoa(i)))
		if strings.HasPrefix(b2.ID().String(), "abcd") && b2.ID() != colBlob.ID() {
			twoBlobsStore.put(b2)
			break
		}
	}
	_, err = revparse.Resolve(ctx, twoBlobsStore, refs, object.SHA1, "abcd", hintCommitOpts)
	if !errors.As(err, &ambErr) || len(ambErr.Candidates) != 2 {
		t.Fatalf("0-hint-match AmbiguousIDError = %+v, err=%v", ambErr, err)
	}

	// Symbolic cycle and corrupt reference propagate read failures rather than ErrUnknownRevision (REQ-revision-read-failure).
	refs.setSymbolic("refs/heads/cyc-a", "refs/heads/cyc-b")
	refs.setSymbolic("refs/heads/cyc-b", "refs/heads/cyc-a")
	if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, "cyc-a", revparse.DefaultResolveOptions()); !errors.Is(err, reference.ErrUnresolvable) {
		t.Fatalf("symbolic cycle err = %v, want reference.ErrUnresolvable", err)
	}
	refs.setBroken("refs/heads/corrupt-ref", "truncated loose ref")
	if _, err := revparse.Resolve(ctx, objs, refs, object.SHA1, "corrupt-ref", revparse.DefaultResolveOptions()); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("corrupt ref err = %v, want reference.ErrCorrupt", err)
	}

	// 6. *replace.Reader, object.ReaderDecorator, CapabilityInterceptor, and
	//    object.AnyUnwrapper prefix capability detection & fallback:
	//    - replace.MustNewReader(readerOnlyObjects, nil) lacks prefix/scan capability
	//      and must fail with ErrMissingDependency ahead of cancel, whereas
	//      replace.MustNewReader(scannerOnlyObjects, nil) falls back to Scanner.Each.
	//    - a decorator embedding object.ReaderDecorator{Base: minimalReader} that
	//      implements ResolvePrefix or Each itself resolves short-ID "abcd" cleanly.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	singleAbcdStore := newMemObjectStore(object.SHA1)
	singleAbcdStore.put(colBlob)

	repMinimal := replace.MustNewReader(readerOnlyObjects{base: singleAbcdStore}, nil)
	if _, err := revparse.Resolve(cancelCtx, repMinimal, refs, object.SHA1, "abcd", revparse.DefaultResolveOptions()); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("replace.Reader over minimal reader = %v, want ErrMissingDependency ahead of cancel", err)
	}
	repScanner := replace.MustNewReader(scannerOnlyObjects{base: singleAbcdStore}, nil)
	resRepScan, err := revparse.Resolve(ctx, repScanner, refs, object.SHA1, "abcd", revparse.DefaultResolveOptions())
	if err != nil || resRepScan.Object.ID != colBlob.ID() {
		t.Fatalf("replace.Reader over scanner-only reader = (%+v, %v), want %v", resRepScan.Object, err, colBlob.ID())
	}

	decPrefix := decoratorPrefixObjects{
		ReaderDecorator: object.ReaderDecorator{Base: readerOnlyObjects{base: singleAbcdStore}},
		index:           singleAbcdStore,
	}
	resDecPfx, err := revparse.Resolve(ctx, decPrefix, refs, object.SHA1, "abcd", revparse.DefaultResolveOptions())
	if err != nil || resDecPfx.Object.ID != colBlob.ID() {
		t.Fatalf("ReaderDecorator implementing ResolvePrefix over minimal base = (%+v, %v), want %v", resDecPfx.Object, err, colBlob.ID())
	}

	decScanner := decoratorScannerObjects{
		ReaderDecorator: object.ReaderDecorator{Base: readerOnlyObjects{base: singleAbcdStore}},
		index:           singleAbcdStore,
	}
	resDecScan, err := revparse.Resolve(ctx, decScanner, refs, object.SHA1, "abcd", revparse.DefaultResolveOptions())
	if err != nil || resDecScan.Object.ID != colBlob.ID() {
		t.Fatalf("ReaderDecorator implementing Each over minimal base = (%+v, %v), want %v", resDecScan.Object, err, colBlob.ID())
	}

	selfIntercept := selfInterceptingObjects{
		ReaderDecorator: object.ReaderDecorator{Base: readerOnlyObjects{base: singleAbcdStore}},
		tags:            []string{"uncomparable"},
		index:           singleAbcdStore,
	}
	resSelfIntercept, err := revparse.Resolve(ctx, selfIntercept, refs, object.SHA1, "abcd", revparse.DefaultResolveOptions())
	if err != nil || resSelfIntercept.Object.ID != colBlob.ID() {
		t.Fatalf("CapabilityInterceptor over minimal base = (%+v, %v), want %v", resSelfIntercept.Object, err, colBlob.ID())
	}

	selfInterceptMinimal := selfInterceptingObjects{
		ReaderDecorator: object.ReaderDecorator{Base: readerOnlyObjects{base: singleAbcdStore}},
		tags:            []string{"uncomparable", "duplicate-self"},
	}
	if _, err := revparse.Resolve(cancelCtx, selfInterceptMinimal, refs, object.SHA1, "abcd", revparse.DefaultResolveOptions()); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("uncomparable duplicate-self CapabilityInterceptor over minimal base = %v, want ErrMissingDependency", err)
	}

	// Deep chain of duplicate-self CapabilityInterceptors on member[0] must walk
	// in O(depth) without exhausting visit budget before reaching member[1].
	var deepBranch object.Reader = readerOnlyObjects{base: singleAbcdStore}
	for range 16 {
		deepBranch = selfInterceptingObjects{
			ReaderDecorator: object.ReaderDecorator{Base: deepBranch},
			tags:            []string{"uncomparable"},
		}
	}
	unionWithDeepIntercept := unionMemberObjects{
		format:  object.SHA1,
		members: []object.Reader{deepBranch, singleAbcdStore},
	}
	resUnionDeep, err := revparse.Resolve(ctx, unionWithDeepIntercept, refs, object.SHA1, "abcd", revparse.DefaultResolveOptions())
	if err != nil || resUnionDeep.Object.ID != colBlob.ID() {
		t.Fatalf("MemberReaderProvider after 16-deep CapabilityInterceptor chain = (%+v, %v), want %v", resUnionDeep.Object, err, colBlob.ID())
	}

	// Non-unwrapping CapabilityInterceptor returning a non-prefix capVal that
	// embeds ReaderDecorator{Base: singleAbcdStore} must report ErrMissingDependency
	// ahead of ctx.Err() (matching collectPrefixIDs).
	nonPrefixCapReader := onlyInterceptObjects{
		format: object.SHA1,
		base:   readerOnlyObjects{base: singleAbcdStore},
		caps:   []any{object.ReaderDecorator{Base: singleAbcdStore}},
	}
	if _, err := revparse.Resolve(cancelCtx, nonPrefixCapReader, refs, object.SHA1, "abcd", revparse.DefaultResolveOptions()); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("onlyInterceptObjects with non-prefix ReaderDecorator capVal under cancelCtx = %v, want ErrMissingDependency", err)
	}
	if _, err := revparse.Resolve(ctx, nonPrefixCapReader, refs, object.SHA1, "abcd", revparse.DefaultResolveOptions()); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("onlyInterceptObjects with non-prefix ReaderDecorator capVal under live ctx = %v, want ErrMissingDependency", err)
	}

	// Non-unwrapping CapabilityInterceptor returning replace.Reader in caps
	// reports ErrMissingDependency over minimal reader and resolves over PrefixResolver.
	interceptReplaceMinimal := onlyInterceptObjects{
		format: object.SHA1,
		base:   readerOnlyObjects{base: singleAbcdStore},
		caps:   []any{replace.MustNewReader(readerOnlyObjects{base: singleAbcdStore}, nil)},
	}
	if _, err := revparse.Resolve(cancelCtx, interceptReplaceMinimal, refs, object.SHA1, "abcd", revparse.DefaultResolveOptions()); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("onlyInterceptObjects with replace.Reader(minimal) capVal = %v, want ErrMissingDependency", err)
	}
	interceptReplaceFull := onlyInterceptObjects{
		format: object.SHA1,
		base:   readerOnlyObjects{base: singleAbcdStore},
		caps:   []any{replace.MustNewReader(singleAbcdStore, nil)},
	}
	resInterceptRep, err := revparse.Resolve(ctx, interceptReplaceFull, refs, object.SHA1, "abcd", revparse.DefaultResolveOptions())
	if err != nil || resInterceptRep.Object.ID != colBlob.ID() {
		t.Fatalf("onlyInterceptObjects with replace.Reader(store) capVal = (%+v, %v), want %v", resInterceptRep.Object, err, colBlob.ID())
	}

	anyMinimal := anyUnwrapperObjects{format: object.SHA1, inner: readerOnlyObjects{base: objs}}
	if _, err := revparse.Resolve(cancelCtx, anyMinimal, refs, object.SHA1, blob.ID().String()[:8], revparse.DefaultResolveOptions()); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("AnyUnwrapper over minimal reader = %v, want ErrMissingDependency", err)
	}
	anyScanner := anyUnwrapperObjects{format: object.SHA1, inner: scannerOnlyObjects{base: objs}}
	resAnyScan, err := revparse.Resolve(ctx, anyScanner, refs, object.SHA1, blob.ID().String()[:8], revparse.DefaultResolveOptions())
	if err != nil || resAnyScan.Object.ID != blob.ID() {
		t.Fatalf("AnyUnwrapper over scanner-only reader = (%+v, %v), want %v", resAnyScan.Object, err, blob.ID())
	}
}

func mustCommitWithNonce(tb testing.TB, store *memObjectStore, tr object.Tree, sec int64) object.Commit {
	tb.Helper()
	id := testIdent("Author", sec, 0)
	c, err := object.NewCommit(context.Background(), store.Format(), object.CommitSpec{
		Tree:      tr,
		Author:    id,
		Committer: id,
		Message:   object.NewStringContent("msg\n"),
	})
	if err != nil {
		tb.Fatalf("NewCommit: %v", err)
	}
	return c
}

func mustTagWithNonce(tb testing.TB, store *memObjectStore, target object.Object, sec int64) object.Tag {
	tb.Helper()
	id := testIdent("Tagger", sec, 0)
	tg, err := object.NewTag(context.Background(), store.Format(), object.TagSpec{
		Target:  target,
		Name:    "tag",
		Tagger:  opt.Of(id),
		Message: object.NewStringContent("tag\n"),
	})
	if err != nil {
		tb.Fatalf("NewTag: %v", err)
	}
	return tg
}

func TestReferenceHistoryPriorCheckoutAndTracking(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-direct-selectors",
		"REQ-revision-history-lookup",
		"REQ-revision-history-number",
		"REQ-revision-history-default",
		"REQ-revision-history-date",
		"REQ-revision-history-truncation",
		"REQ-revision-date-context",
		"REQ-revision-prior-checkout",
		"REQ-revision-tracking",
		"REQ-revision-tracking-input",
		"REQ-revision-tracking-compose",
	)

	ctx := context.Background()
	refs := newMemRefStore(object.SHA1)
	id0 := mustHexID(t, object.SHA1, '1')
	id1 := mustHexID(t, object.SHA1, '2')
	id2 := mustHexID(t, object.SHA1, '3')
	idUp0 := mustHexID(t, object.SHA1, '4')
	idUp1 := mustHexID(t, object.SHA1, '5')
	idPush := mustHexID(t, object.SHA1, '6')
	idDetached := mustHexID(t, object.SHA1, '7')
	nullID, _ := object.SHA1.NullID()

	refs.setSymbolic("HEAD", "refs/heads/main")
	refs.setDirect("refs/heads/main", id2)
	refs.setDirect("refs/tags/v-prev", id0)
	refs.setDirect("refs/remotes/origin/main", idUp1)
	refs.setDirect("refs/remotes/publish/main", idPush)
	refs.setDirect("refs/remotes/origin/prev", idUp0)

	// Newest-first reflog entries for main:
	// [0]: id1 -> id2 at T=200_000_000 (+0200 = +120m)
	// [1]: id0 -> id1 at T=150_000_000 (-0500 = -300m)
	refs.setHistoryNewestFirst("refs/heads/main", []reflog.Entry{
		{OldID: id1, NewID: id2, Committer: testIdent("Dev", 200_000_000, 120), Message: "commit: two"},
		{OldID: id0, NewID: id1, Committer: testIdent("Dev", 150_000_000, -300), Message: "commit: one"},
	})
	// HEAD reflog has checkout entries (including tag name and detached hex) and differs at @{1} from main@{1}.
	refs.setHistoryNewestFirst("HEAD", []reflog.Entry{
		{OldID: id0, NewID: id2, Committer: testIdent("Dev", 200_000_000, 0), Message: "checkout: moving from prev to main"},
		{OldID: idDetached, NewID: id0, Committer: testIdent("Dev", 180_000_000, 0), Message: "checkout: moving from " + idDetached.String() + " to prev"},
		{OldID: nullID, NewID: idDetached, Committer: testIdent("Dev", 120_000_000, 0), Message: "checkout: moving from v-prev to " + idDetached.String()},
	})
	refs.setDirect("refs/heads/prev", id1)
	refs.setHistoryNewestFirst("refs/remotes/origin/prev", []reflog.Entry{
		{OldID: id0, NewID: idUp0, Committer: testIdent("Dev", 160_000_000, 0), Message: "fetch"},
	})

	opts := revparse.DefaultResolveOptions()
	opts.History = refs
	opts.Tracking = revision.TrackingMap{
		"main": {
			Upstream: reference.MustNewName("refs/remotes/origin/main"),
			Push:     reference.MustNewName("refs/remotes/publish/main"),
		},
		"prev": {
			Upstream: reference.MustNewName("refs/remotes/origin/prev"),
		},
	}
	opts.DateParser = revparse.DateParserFunc(func(spec string) (int64, error) {
		switch spec {
		case "mid":
			return 175_000_000, nil
		case "ancient":
			return 100_000_000, nil
		default:
			return 0, errors.New("unknown date")
		}
	})

	// Ordinal selection: main@{0} = id2, main@{1} = id1, main@{2} (n == len) = oldest.OldID = id0, main@{3} = unknown.
	for _, tc := range []struct {
		expr string
		want object.ID
	}{
		{"main@{0}", id2},
		{"main@{1}", id1},
		{"main@{2}", id0},
		{"@{1}", id1},  // Nameless @{1} uses current branch refs/heads/main!
		{"@@{1}", id0}, // @@{1} substitutes @ -> HEAD and reads HEAD's own history!
		{"HEAD@{1}", id0},
		{"@{-1}", id1},            // branch "prev"
		{"@{-2}", idDetached},     // detached full hex ID
		{"@{-3}", id0},            // tag "v-prev" via 6-rule lookup!
		{"@{u}", idUp1},           // current branch upstream
		{"HEAD@{PUSH}", idPush},   // case-insensitive @{PUSH}
		{"@{-1}@{u}@{1}", id0},    // chained prior-checkout -> upstream -> oldest OldID!
		{"main@{150000000}", id1}, // >= 100_000_000 epoch instant without DateParser!
	} {
		res, err := revparse.Resolve(ctx, nil, refs, object.SHA1, tc.expr, opts)
		if err != nil || res.Object.ID != tc.want {
			t.Fatalf("Resolve(%q) = (%+v, %v), want %v", tc.expr, res.Object, err, tc.want)
		}
	}

	if _, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "main@{3}", opts); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("main@{3} = %v, want ErrUnknownRevision", err)
	}
	// Literal non-expanded branch name on tracking: "refs/heads/main@{u}" looks up literal "refs/heads/main" and fails!
	if _, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "refs/heads/main@{u}", opts); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("refs/heads/main@{u} = %v, want ErrUnknownRevision", err)
	}

	// Date selection at mid (175_000_000): entries[0] is at 200M with OldID=id1 (non-absent),
	// entries[1] is at 150M <= 175M -> selects entries[1].NewID = id1 without truncation.
	resMid, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "main@{mid}", opts)
	if err != nil || resMid.Object.ID != id1 || resMid.Object.HistoryTruncation.Truncated {
		t.Fatalf("main@{mid} = (%+v, %v)", resMid.Object, err)
	}

	// Date selection preceding all entries (100_000_000 < 150_000_000): selects oldest.OldID = id0
	// and reports HistoryTruncation with EarliestTimestamp=150_000_000, EarliestTZMinutes=-300.
	resAnc, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "main@{ancient}", opts)
	if err != nil || resAnc.Object.ID != id0 {
		t.Fatalf("main@{ancient} = (%+v, %v)", resAnc.Object, err)
	}
	wantTrunc := revparse.HistoryTruncation{
		Truncated:         true,
		EarliestTimestamp: 150_000_000,
		EarliestTZMinutes: -300,
	}
	if resAnc.Object.HistoryTruncation != wantTrunc {
		t.Fatalf("HistoryTruncation = %+v, want %+v", resAnc.Object.HistoryTruncation, wantTrunc)
	}

	// Gap at top of history (entries[0] has ts <= atTime, i == 0 so no newer entry, and ts < atTime):
	// retains reference's current target, whereas exact ts == atTime selects entries[0].NewID (REQ-revision-history-date).
	refs.setDirect("refs/heads/gapped", id2)
	refs.setHistoryNewestFirst("refs/heads/gapped", []reflog.Entry{
		{OldID: nullID, NewID: id0, Committer: testIdent("Dev", 150_000_000, 0), Message: "old"},
		{OldID: id0, NewID: id1, Committer: testIdent("Dev", 100_000_000, 0), Message: "epoch-boundary"},
	})
	resGap, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "gapped@{mid}", opts)
	if err != nil || resGap.Object.ID != id2 {
		t.Fatalf("gapped@{mid} = (%+v, %v), want current target %v", resGap.Object, err, id2)
	}
	resExactGap, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "gapped@{150000000}", opts)
	if err != nil || resExactGap.Object.ID != id0 {
		t.Fatalf("gapped@{150000000} = (%+v, %v), want exact entry NewID %v", resExactGap.Object, err, id0)
	}
	// Exact 100_000_000 is an epoch instant (selecting entry at T=100_000_000 -> id1 because entries[0].OldID is null,
	// except ts == atTime selects e.NewID = id1!), whereas 99_999_999 is an ordinal out of range (ErrUnknownRevision)!
	resEpochBoundary, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "gapped@{100000000}", opts)
	if err != nil || resEpochBoundary.Object.ID != id1 || resEpochBoundary.Object.HistoryTruncation.Truncated {
		t.Fatalf("gapped@{100000000} = (%+v, %v), want %v without truncation", resEpochBoundary.Object, err, id1)
	}
	if _, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "gapped@{99999999}", opts); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("gapped@{99999999} = %v, want ErrUnknownRevision (ordinal < 100_000_000)", err)
	}
	// When entries[0].OldID is null and entries[1].ts < atTime < entries[0].ts, hasPrevOld is false -> retains currentID (id2).
	resNullPrevOld, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "gapped@{125000000}", opts)
	if err != nil || resNullPrevOld.Object.ID != id2 {
		t.Fatalf("gapped@{125000000} = (%+v, %v), want current target %v", resNullPrevOld.Object, err, id2)
	}

	// Zero-entry history vs absent history for nameless @{0}, @@{0}, and <name>@{0}:
	// - Nameless @{0} resolves current HEAD target even when HasHistory == false (or 0 entries),
	//   while @{1} and @{mid} fail with ErrUnknownRevision.
	// - Named emptylog@{0} and @@{0} succeed with current target when HasHistory == true && len == 0,
	//   and fail with ErrUnknownRevision when HasHistory == false or ordinal >= 1 or date!
	zRefs := newMemRefStore(object.SHA1)
	zRefs.setSymbolic("HEAD", "refs/heads/nolog")
	zRefs.setDirect("refs/heads/nolog", id1)
	zRefs.setDirect("refs/heads/emptylog", id2)
	zRefs.setHistoryNewestFirst("refs/heads/emptylog", nil)
	zOpts := opts
	zOpts.History = zRefs

	resNamelessNoLog, err := revparse.Resolve(ctx, nil, zRefs, object.SHA1, "@{0}", zOpts)
	if err != nil || resNamelessNoLog.Object.ID != id1 {
		t.Fatalf("nameless @{0} without log = (%+v, %v), want %v", resNamelessNoLog.Object, err, id1)
	}
	for _, failNoLog := range []string{"@{1}", "@{mid}", "nolog@{0}", "nolog@{1}", "nolog@{mid}", "@@{0}"} {
		if _, err := revparse.Resolve(ctx, nil, zRefs, object.SHA1, failNoLog, zOpts); !errors.Is(err, revision.ErrUnknownRevision) {
			t.Fatalf("Resolve(%q) without log = %v, want ErrUnknownRevision", failNoLog, err)
		}
	}
	resEmptyLog0, err := revparse.Resolve(ctx, nil, zRefs, object.SHA1, "emptylog@{0}", zOpts)
	if err != nil || resEmptyLog0.Object.ID != id2 {
		t.Fatalf("emptylog@{0} = (%+v, %v), want %v", resEmptyLog0.Object, err, id2)
	}
	for _, failEmptyLog := range []string{"emptylog@{1}", "emptylog@{mid}"} {
		if _, err := revparse.Resolve(ctx, nil, zRefs, object.SHA1, failEmptyLog, zOpts); !errors.Is(err, revision.ErrUnknownRevision) {
			t.Fatalf("Resolve(%q) with 0-entry log = %v, want ErrUnknownRevision", failEmptyLog, err)
		}
	}
	zRefs.setHistoryNewestFirst("HEAD", nil)
	resAtAtEmpty0, err := revparse.Resolve(ctx, nil, zRefs, object.SHA1, "@@{0}", zOpts)
	if err != nil || resAtAtEmpty0.Object.ID != id1 {
		t.Fatalf("@@{0} with 0-entry HEAD log = (%+v, %v), want %v", resAtAtEmpty0.Object, err, id1)
	}
	if _, err := revparse.Resolve(ctx, nil, zRefs, object.SHA1, "@@{1}", zOpts); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("@@{1} with 0-entry HEAD log = %v, want ErrUnknownRevision", err)
	}

	// @@{0} AllowedForms enforcement: when FormReferenceName is refused, refs/heads/HEAD
	// must NOT be matched or leaked into Alternatives!
	zRefs.setDirect("refs/heads/HEAD", id0)
	zRefs.setHistoryNewestFirst("refs/heads/HEAD", []reflog.Entry{
		{OldID: nullID, NewID: id0, Committer: testIdent("Dev", 190_000_000, 0), Message: "branch HEAD"},
	})
	specialOnlyHistOpts := zOpts
	specialOnlyHistOpts.AllowedForms = revision.FormSpecialName | revision.FormReferenceHistory
	resAtAtNoLeak, err := revparse.Resolve(ctx, nil, zRefs, object.SHA1, "@@{0}", specialOnlyHistOpts)
	if err != nil || resAtAtNoLeak.Object.ID != id1 || len(resAtAtNoLeak.Object.Alternatives) != 0 {
		t.Fatalf("@@{0} special-only = (%+v, %v), want (%v, 0 alts)", resAtAtNoLeak.Object, err, id1)
	}
	zRefs.clearHistory("HEAD")
	if _, err := revparse.Resolve(ctx, nil, zRefs, object.SHA1, "@@{0}", specialOnlyHistOpts); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("@@{0} when HEAD lacks log and refs/heads/HEAD is refused = %v, want ErrFormRefused", err)
	}

	// @{-n} AllowedForms enforcement & @{-n}@{u} literal branch / HEAD handling.
	histOnlyOpts := opts
	histOnlyOpts.AllowedForms = revision.FormReferenceHistory | revision.FormSpecialName
	if _, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "@{-1}", histOnlyOpts); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("@{-1} -> branch prev with FormReferenceName refused = %v, want ErrFormRefused", err)
	}
	// Detached full-hex @{-2} succeeds without FormReferenceName.
	resDetachedPrior, err := revparse.Resolve(ctx, nil, refs, object.SHA1, "@{-2}", histOnlyOpts)
	if err != nil || resDetachedPrior.Object.ID != idDetached {
		t.Fatalf("@{-2} detached with FormReferenceName refused = (%+v, %v), want %v", resDetachedPrior.Object, err, idDetached)
	}

	// @{-n}@{u} must NOT strip "refs/heads/" from recorded source, and must resolve "HEAD" via current branch!
	pRefs := newMemRefStore(object.SHA1)
	pRefs.setSymbolic("HEAD", "refs/heads/main")
	pRefs.setDirect("refs/heads/main", id2)
	pRefs.setDirect("refs/remotes/origin/main", idUp1)
	pRefs.setHistoryNewestFirst("HEAD", []reflog.Entry{
		{OldID: id0, NewID: id2, Committer: testIdent("Dev", 200_000_000, 0), Message: "checkout: moving from refs/heads/main to side"},
		{OldID: id1, NewID: id0, Committer: testIdent("Dev", 190_000_000, 0), Message: "checkout: moving from HEAD to refs/heads/main"},
	})
	pOpts := opts
	pOpts.History = pRefs
	if _, err := revparse.Resolve(ctx, nil, pRefs, object.SHA1, "@{-1}@{u}", pOpts); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("@{-1}@{u} on literal 'refs/heads/main' = %v, want ErrUnknownRevision", err)
	}
	resPriorHeadTrack, err := revparse.Resolve(ctx, nil, pRefs, object.SHA1, "@{-2}@{u}", pOpts)
	if err != nil || resPriorHeadTrack.Object.ID != idUp1 {
		t.Fatalf("@{-2}@{u} on 'HEAD' = (%+v, %v), want %v", resPriorHeadTrack.Object, err, idUp1)
	}
}

func TestHistoryDateSelectionProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		nEntries := rapid.IntRange(1, 6).Draw(t, "nEntries")
		refs := newMemRefStore(object.SHA1)
		nullID, _ := object.SHA1.NullID()

		// Build newest-first entries with strictly decreasing timestamps.
		entries := make([]reflog.Entry, nEntries)
		curTS := int64(200_000_000)
		ids := make([]object.ID, nEntries+1)
		for i := range ids {
			ids[i] = mustHexID(t, object.SHA1, byte('1'+i))
		}
		for i := 0; i < nEntries; i++ {
			oldVal := ids[i+1]
			if i == nEntries-1 && rapid.Bool().Draw(t, "nullOldestOld") {
				oldVal = nullID
			}
			entries[i] = reflog.Entry{
				OldID:     oldVal,
				NewID:     ids[i],
				Committer: testIdent("Dev", curTS, 60),
				Message:   "step",
			}
			curTS -= int64(rapid.IntRange(10, 1000).Draw(t, "stepSec"))
		}
		refs.setDirect("refs/heads/b", ids[0])
		refs.setHistoryNewestFirst("refs/heads/b", entries)

		opts := revparse.DefaultResolveOptions()
		opts.History = refs

		// Property 1: Every ordinal 0..nEntries-1 selects entries[ord].NewID.
		ord := rapid.IntRange(0, nEntries-1).Draw(t, "ord")
		baseB, _ := revparse.BaseReference(reference.MustNewName("refs/heads/b"))
		ordExpr, _ := revparse.NewHistoryOrdinal(baseB, revparse.TrackingNone, ord)
		resOrd, err := revparse.ResolveObject(context.Background(), nil, refs, ordExpr, opts)
		if err != nil || resOrd.ID != entries[ord].NewID {
			t.Fatalf("ordinal %d got (%v, %v), want %v", ord, resOrd.ID, err, entries[ord].NewID)
		}

		// Property 2: Timestamp strictly before oldest entry always sets Truncated=true.
		oldest := entries[nEntries-1]
		instExpr, _ := revparse.NewHistoryInstant(baseB, revparse.TrackingNone, oldest.Committer.When.Seconds-1)
		resInst, err := revparse.ResolveObject(context.Background(), nil, refs, instExpr, opts)
		if err != nil || !resInst.HistoryTruncation.Truncated || resInst.HistoryTruncation.EarliestTimestamp != oldest.Committer.When.Seconds {
			t.Fatalf("truncation property failed: (%+v, %v)", resInst, err)
		}
	})
}

func TestResolveReflogStartFallbackOrderAndSelectors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-revision-walk-reflog-start")
	ctx := context.Background()
	refs := newMemRefStore(object.SHA1)
	id1 := mustHexID(t, object.SHA1, '1')
	id2 := mustHexID(t, object.SHA1, '2')

	refs.setDirect("refs/heads/main", id1)
	refs.setSymbolic("HEAD", "refs/heads/main")
	// Note: HEAD has NO reflog entries; refs/heads/main HAS reflog entries!
	refs.setHistoryNewestFirst("refs/heads/main", []reflog.Entry{
		{OldID: id2, NewID: id1, Committer: testIdent("Dev", 1700000200, 0), Message: "commit: tip"},
		{NewID: id2, Committer: testIdent("Dev", 1700000100, 0), Message: "commit: root"},
	})
	// refs/foo exists WITHOUT reflog, while refs/heads/foo exists WITH reflog!
	refs.setDirect("refs/foo", id2)
	refs.setDirect("refs/heads/foo", id1)
	refs.setHistoryNewestFirst("refs/heads/foo", []reflog.Entry{
		{NewID: id1, Committer: testIdent("Dev", 1700000300, 0), Message: "branch: foo"},
	})
	// Remote ref only reachable via 6-rule DWIM (`origin/topic` -> `refs/remotes/origin/topic`):
	refs.setDirect("refs/remotes/origin/topic", id1)
	refs.setHistoryNewestFirst("refs/remotes/origin/topic", []reflog.Entry{
		{NewID: id1, Committer: testIdent("Dev", 1700000400, 0), Message: "fetch: topic"},
	})

	opts := revparse.DefaultResolveOptions()
	opts.History = refs

	// 1. `"HEAD"` falls back to resolved symbolic target `"refs/heads/main"` when HEAD itself has 0 entries!
	eHead, _ := revparse.Parse(object.SHA1, "HEAD")
	stHead, ok, err := revparse.ResolveReflogStart(ctx, refs, eHead, opts)
	if err != nil || !ok || stHead.Name.String() != "refs/heads/main" || stHead.Selector != revision.ReflogSelectNone {
		t.Fatalf("ResolveReflogStart(HEAD) = (%+v, %v, %v), want refs/heads/main", stHead, ok, err)
	}

	// 2. Nameless `"@{0}"` walks `"refs/heads/main"` (and fails when HEAD is detached)!
	eNameless, _ := revparse.Parse(object.SHA1, "@{0}")
	stNameless, ok, err := revparse.ResolveReflogStart(ctx, refs, eNameless, opts)
	if err != nil || !ok || stNameless.Name.String() != "refs/heads/main" || stNameless.Selector != revision.ReflogSelectIndex || stNameless.Index != 0 {
		t.Fatalf("ResolveReflogStart(@{0}) = (%+v, %v, %v)", stNameless, ok, err)
	}

	// 3. `"foo"` skips empty `refs/foo` and selects `refs/heads/foo`!
	eFoo, _ := revparse.Parse(object.SHA1, "foo")
	stFoo, ok, err := revparse.ResolveReflogStart(ctx, refs, eFoo, opts)
	if err != nil || !ok || stFoo.Name.String() != "refs/heads/foo" {
		t.Fatalf("ResolveReflogStart(foo) = (%+v, %v, %v), want refs/heads/foo", stFoo, ok, err)
	}

	// 4. `"origin/topic"` falls back to unambiguous 6-rule history DWIM (`refs/remotes/origin/topic`)!
	eRemote, _ := revparse.Parse(object.SHA1, "origin/topic")
	stRemote, ok, err := revparse.ResolveReflogStart(ctx, refs, eRemote, opts)
	if err != nil || !ok || stRemote.Name.String() != "refs/remotes/origin/topic" {
		t.Fatalf("ResolveReflogStart(origin/topic) = (%+v, %v, %v)", stRemote, ok, err)
	}

	// 5. Hex-like branch name (`"dead"`) succeeds without any object.Reader!
	refs.setDirect("refs/heads/dead", id1)
	refs.setHistoryNewestFirst("refs/heads/dead", []reflog.Entry{
		{NewID: id1, Committer: testIdent("Dev", 1700000200, 0), Message: "skew-newer-pos"},
		{NewID: id2, Committer: testIdent("Dev", 1700000500, 0), Message: "skew-older-pos"},
	})
	eDead, _ := revparse.Parse(object.SHA1, "dead")
	stDead, ok, err := revparse.ResolveReflogStart(ctx, refs, eDead, opts)
	if err != nil || !ok || stDead.Name.String() != "refs/heads/dead" {
		t.Fatalf("ResolveReflogStart(dead) = (%+v, %v, %v), want refs/heads/dead", stDead, ok, err)
	}

	// 6. Non-monotonic reflog timestamps (`[200, 500]` with `@1700000300`) retain the start (`200 <= 300`)!
	baseDead, _ := revparse.BaseReference(reference.MustNewName("refs/heads/dead"))
	eSkewDate, _ := revparse.NewHistoryInstant(baseDead, revparse.TrackingNone, 1700000300)
	stSkew, ok, err := revparse.ResolveReflogStart(ctx, refs, eSkewDate, opts)
	if err != nil || !ok || stSkew.Selector != revision.ReflogSelectDate {
		t.Fatalf("ResolveReflogStart(non-monotonic date) = (%+v, %v, %v), want ok=true", stSkew, ok, err)
	}

	// 7. `readerOnlyReflogs` returning `reference.ErrNotExist` on `"HEAD"` / `"main"` falls through to `"refs/heads/main"`!
	roAdapterOpts := revparse.DefaultResolveOptions()
	roAdapterOpts.History = revparse.HistoryFromReflogs(readerOnlyReflogs{
		entries: map[reference.Name][]reflog.Entry{
			reference.MustNewName("refs/heads/main"): {
				{NewID: id1, Committer: testIdent("Dev", 1700000200, 0), Message: "commit: tip"},
			},
		},
	})
	stErrNotExist, ok, err := revparse.ResolveReflogStart(ctx, refs, eHead, roAdapterOpts)
	if err != nil || !ok || stErrNotExist.Name.String() != "refs/heads/main" {
		t.Fatalf("ResolveReflogStart(ErrNotExist fallback) = (%+v, %v, %v)", stErrNotExist, ok, err)
	}

	// 8. `AllowedForms` check runs BEFORE `History == nil` (`REQ-revision-allowlist`)!
	refusedOpts := revparse.ResolveOptions{AllowedForms: revision.FormFullID}
	if _, _, fErr := revparse.ResolveReflogStart(ctx, refs, eHead, refusedOpts); !errors.Is(fErr, revision.ErrFormRefused) {
		t.Fatalf("ResolveReflogStart(FormFullID, History=nil) = %v, want ErrFormRefused", fErr)
	}

	// 9. Detached HEAD rejects nameless `"@{0}"` with ErrUnknownRevision!
	refs.setDirect("HEAD", id1)
	if _, _, dErr := revparse.ResolveReflogStart(ctx, refs, eNameless, opts); !errors.Is(dErr, revision.ErrUnknownRevision) {
		t.Fatalf("detached HEAD ResolveReflogStart(@{0}) = %v, want ErrUnknownRevision", dErr)
	}
}
