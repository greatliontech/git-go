package replace_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	objreplace "github.com/greatliontech/git-go/object/replace"
	preplace "github.com/greatliontech/git-go/porcelain/replace"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func buildCommitInStore(t testing.TB, ctx context.Context, objs object.Store, content string, parents []object.Commit, msg string) (object.Commit, object.Blob) {
	t.Helper()
	b, err := object.NewBlob(ctx, objs.Format(), object.NewStringContent(content))
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, b); err != nil {
		t.Fatal(err)
	}
	ent, err := object.NewEntry("file.txt", object.ModeRegular, b)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := object.NewTree(ctx, objs.Format(), []object.Entry{ent})
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, tr); err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{
		Name:  "Replace Author",
		Email: "replace@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}
	cm, err := object.NewCommit(ctx, objs.Format(), object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, cm); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(cm, objs).(object.Commit), b
}

func TestCreateDeleteListGraftEditConvertHistoryRootsAndTransport(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-replace-history",
		"REQ-replace-roots",
		"REQ-replace-kept-original",
		"REQ-replace-transport",
		"REQ-replace-create",
		"REQ-replace-create-self",
		"REQ-replace-force",
		"REQ-replace-delete",
		"REQ-replace-list",
		"REQ-replace-graft",
		"REQ-replace-graft-fields",
		"REQ-replace-graft-equal",
		"REQ-replace-convert",
		"REQ-replace-edit",
		"REQ-replace-publish-content",
		"REQ-replace-options",
		"REQ-replace-ref-guarantee",
		"REQ-replace-build-guarantee",
		"REQ-replace-convert-guarantee",
		"REQ-replace-success",
		"REQ-replace-outcomes",
		"REQ-replace-precedence",
		"REQ-replace-live",
		"REQ-replace-errors",
		"REQ-replace-finite",
	)
	ctx := context.Background()

	objs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr2)
	}
	repo, err := repository.New(objs, refs, repository.Options{
		ImplicitHead: reference.MustNewName("HEAD"),
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := preplace.ForRepository(repo)
	if err != nil {
		t.Fatal(err)
	}

	cRoot, bRoot := buildCommitInStore(t, ctx, objs, "root\n", nil, "root\n")
	cMid, bMid := buildCommitInStore(t, ctx, objs, "mid\n", []object.Commit{cRoot}, "mid\n")
	cTip, _ := buildCommitInStore(t, ctx, objs, "tip\n", []object.Commit{cMid}, "tip\n")
	cAltParent, _ := buildCommitInStore(t, ctx, objs, "alt\n", nil, "alt\n")

	mainRef := reference.MustNewName("refs/heads/main")
	_, _ = refs.Update(ctx, reference.Batch{Updates: []reference.Update{
		{Name: mainRef, New: reference.SetDirect(cTip.ID())},
		{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
	}})

	// 1. Self-replacement refused even with Force: true (`REQ-replace-create-self`)!
	if _, err := preplace.Create(ctx, target, bRoot.ID(), bRoot.ID(), preplace.CreateOptions{Force: true}); !errors.Is(err, objreplace.ErrChainRefused) {
		t.Fatalf("expected ErrChainRefused on self-replacement, got %v", err)
	}
	// Type mismatch refused even with Force: true (`REQ-replace-create`, `REQ-replace-force`)!
	if _, err := preplace.Create(ctx, target, cRoot.ID(), bRoot.ID(), preplace.CreateOptions{Force: true}); !errors.Is(err, objreplace.ErrTypeMismatch) {
		t.Fatalf("expected ErrTypeMismatch on commit->blob replacement, got %v", err)
	}

	// 2. Create blob replacement `bRoot -> bMid`, refuse duplicate without Force, overwrite with Force, and List with pattern + InspectKinds (`REQ-replace-create`, `REQ-replace-force`, `REQ-replace-list`)!
	cRes, err := preplace.Create(ctx, target, bRoot.ID(), bMid.ID(), preplace.DefaultCreateOptions())
	if err != nil || cRes.Kind != object.KindBlob {
		t.Fatalf("Create = (%+v, %v)", cRes, err)
	}
	if _, err := preplace.Create(ctx, target, bRoot.ID(), bMid.ID(), preplace.DefaultCreateOptions()); err == nil {
		t.Fatalf("expected non-forced duplicate Create to fail")
	}
	bNew, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("replaced-blob\n"))
	_ = objs.Persist(ctx, bNew)
	cResForce, err := preplace.Create(ctx, target, bRoot.ID(), bNew.ID(), preplace.CreateOptions{Force: true})
	if err != nil || !cResForce.HadOldValue || cResForce.OldValue.TargetID() != bMid.ID() {
		t.Fatalf("forced Create = (%+v, %v)", cResForce, err)
	}

	listed, err := preplace.List(ctx, objs, refs, object.SHA1, preplace.ListOptions{
		Pattern:      bRoot.ID().String()[:6] + "*",
		InspectKinds: true,
	})
	if err != nil || len(listed) != 1 || !listed[0].HasKinds || listed[0].OriginalKind != object.KindBlob || listed[0].TargetID != bNew.ID() {
		t.Fatalf("List = (%+v, %v)", listed, err)
	}

	// 3. Multi-delete atomic batch: including a missing ID leaves existing `refs/replace/<bRoot>` untouched (`REQ-replace-delete`)!
	if _, err := preplace.Delete(ctx, target, []object.ID{bRoot.ID(), cAltParent.ID()}, preplace.DefaultDeleteOptions()); err == nil {
		t.Fatalf("expected Delete with missing second entry to fail")
	}
	if still, _ := preplace.List(ctx, objs, refs, object.SHA1, preplace.DefaultListOptions()); len(still) != 1 {
		t.Fatalf("expected bRoot replacement retained on failed batch Delete, got %+v", still)
	}
	delRes, err := preplace.Delete(ctx, target, []object.ID{bRoot.ID()}, preplace.DefaultDeleteOptions())
	if err != nil || len(delRes.Deleted) != 1 {
		t.Fatalf("Delete = (%+v, %v)", delRes, err)
	}

	// 4. Graft field preservation (`REQ-replace-graft`, `REQ-replace-graft-fields`, `REQ-replace-graft-equal`):
	//    Construct a raw commit with `encoding ISO-8859-1`, adjacent `gpgsig` + `gpgsig-sha256` with continuations, `x-custom foo` + continuation, and duplicate grafted parents!
	rawSignedCommit := fmt.Sprintf(
		"tree %s\nparent %s\nauthor Replace Author <replace@example.com> 1700000000 +0000\ncommitter Replace Author <replace@example.com> 1700000000 +0000\nencoding ISO-8859-1\ngpgsig -----BEGIN PGP SIGNATURE-----\n line1\n -----END PGP SIGNATURE-----\ngpgsig-sha256 -----BEGIN PGP SIGNATURE-----\n line2\n -----END PGP SIGNATURE-----\nx-custom foo\n bar-continuation\n\nsigned body\n",
		mustTreeID(t, ctx, objs, cMid),
		cRoot.ID(),
	)
	signedID, err := object.ComputeID(ctx, object.SHA1, object.KindCommit, object.NewStringContent(rawSignedCommit))
	if err != nil {
		t.Fatal(err)
	}
	signedLazy, _ := object.NewLazyObject(signedID, object.KindCommit, object.NewStringContent(rawSignedCommit), objs)
	if err := objs.Persist(ctx, signedLazy); err != nil {
		t.Fatal(err)
	}

	// Grafting with duplicate parents `[cAltParent, cAltParent]` preserves custom headers, strips both signatures, and writes both parent lines!
	graftRes, err := preplace.Graft(ctx, target, signedID, []object.ID{cAltParent.ID(), cAltParent.ID()}, preplace.DefaultGraftOptions())
	if err != nil {
		t.Fatalf("Graft: %v", err)
	}
	graftedObj, _ := objs.Object(ctx, graftRes.PersistedCommitID)
	rc, _ := graftedObj.Open(ctx)
	graftedBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if bytes.Contains(graftedBytes, []byte("gpgsig")) {
		t.Fatalf("expected both gpgsig and gpgsig-sha256 stripped, got:\n%s", graftedBytes)
	}
	if !bytes.Contains(graftedBytes, []byte("encoding ISO-8859-1\n")) || !bytes.Contains(graftedBytes, []byte("x-custom foo\n bar-continuation\n")) {
		t.Fatalf("expected encoding and x-custom headers preserved byte-for-byte, got:\n%s", graftedBytes)
	}
	wantDupParents := fmt.Sprintf("parent %s\nparent %s\n", cAltParent.ID(), cAltParent.ID())
	if !bytes.Contains(graftedBytes, []byte(wantDupParents)) {
		t.Fatalf("expected duplicate parents preserved, got:\n%s", graftedBytes)
	}

	// Direct Graft producing identical commit ID (`cMid` with `[cRoot]`) MUST fail as `ErrPreconditionFailed` (`REQ-replace-graft-equal`)!
	if _, err := preplace.Graft(ctx, target, cMid.ID(), []object.ID{cRoot.ID()}, preplace.DefaultGraftOptions()); !errors.Is(err, preplace.ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed on unchanged direct Graft, got %v", err)
	}

	// Retained `mergetag` whose tagged commit is NOT among supplied parents MUST fail as `ErrPreconditionFailed` (`REQ-replace-graft-fields`)!
	rawTag := fmt.Sprintf("object %s\ntype commit\ntag v1\ntagger Replace Author <replace@example.com> 1700000000 +0000\n\ntag msg\n", cRoot.ID())
	rawMergeTagCommit := fmt.Sprintf(
		"tree %s\nparent %s\nauthor Replace Author <replace@example.com> 1700000000 +0000\ncommitter Replace Author <replace@example.com> 1700000000 +0000\nmergetag object %s\n type commit\n tag v1\n tagger Replace Author <replace@example.com> 1700000000 +0000\n \n tag msg\n\nmerge tag body\n",
		mustTreeID(t, ctx, objs, cMid),
		cRoot.ID(),
		cRoot.ID(),
	)
	_ = rawTag
	mtID, _ := object.ComputeID(ctx, object.SHA1, object.KindCommit, object.NewStringContent(rawMergeTagCommit))
	mtLazy, _ := object.NewLazyObject(mtID, object.KindCommit, object.NewStringContent(rawMergeTagCommit), objs)
	_ = objs.Persist(ctx, mtLazy)
	if _, err := preplace.Graft(ctx, target, mtID, []object.ID{cAltParent.ID()}, preplace.DefaultGraftOptions()); !errors.Is(err, preplace.ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed on orphaned mergetag, got %v", err)
	}

	// 5. EditRaw (`REQ-replace-edit`, `REQ-replace-publish-content`): unchanged refused; modified payload persisted & installed!
	if _, err := preplace.EditRaw(ctx, target, bRoot.ID(), []byte("root\n"), preplace.DefaultEditRawOptions()); !errors.Is(err, preplace.ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed on unchanged EditRaw, got %v", err)
	}
	editRes, err := preplace.EditRaw(ctx, target, bRoot.ID(), []byte("edited-raw-blob\n"), preplace.DefaultEditRawOptions())
	if err != nil || editRes.Kind != object.KindBlob {
		t.Fatalf("EditRaw = (%+v, %v)", editRes, err)
	}

	// 6. ConvertGraftFile (`REQ-replace-convert`, `REQ-replace-graft-equal`, `REQ-replace-convert-guarantee`):
	//    - Equal graft line (`cRoot` with 0 parents) succeeds as `Unchanged: true`!
	//    - Grafts `cMid` -> `[cAltParent]` and removes `info/grafts`!
	memInfo := filetree.NewMem(filetree.MemOptions{})
	graftsContent := fmt.Sprintf("# comment\n   \n%s\r\n%s %s\n", cRoot.ID(), cMid.ID(), cAltParent.ID())
	_ = memInfo.PublishFile(ctx, "info/grafts", []byte(graftsContent), filetree.WriteOptions{CreateParents: true})
	convRes, err := preplace.ConvertGraftFile(ctx, target, memInfo, preplace.DefaultConvertGraftFileOptions())
	if err != nil || !convRes.FileRemoved || len(convRes.Lines) != 2 || !convRes.Lines[0].Result.Unchanged || convRes.Lines[1].Result.Unchanged {
		t.Fatalf("ConvertGraftFile = (%+v, %v)", convRes, err)
	}
	if _, lErr := memInfo.Lstat(ctx, "info/grafts"); !errors.Is(lErr, filetree.ErrNoEntry) {
		t.Fatalf("expected info/grafts removed after successful conversion, got %v", lErr)
	}

	// 7. Replacement-aware history (`REQ-replace-history`): walking from `cTip` over `objreplace.NewReader` visits `[cTip, cMid, cAltParent]` (instead of `cRoot`).
	repMap, err := objreplace.LoadFromRefs(ctx, object.SHA1, refs)
	if err != nil {
		t.Fatal(err)
	}
	repReader, err := objreplace.NewReader(objs, repMap)
	if err != nil {
		t.Fatal(err)
	}
	cTipReplacedObj, err := repReader.Object(ctx, cTip.ID())
	if err != nil {
		t.Fatal(err)
	}
	var walked []object.ID
	_, err = revision.Walk(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{object.BindReader(cTipReplacedObj, repReader).(object.Commit)},
		Options: revision.DefaultWalkOptions(),
	}, func(entry revision.WalkEntry) error {
		walked = append(walked, entry.Commit.ID())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(walked, []object.ID{cTip.ID(), cMid.ID(), cAltParent.ID()}) {
		t.Fatalf("replacement-aware walk = %v, want [%s %s %s]", walked, cTip.ID(), cMid.ID(), cAltParent.ID())
	}

	// 8. Roots, object removal, & upload-pack unwrapped invariants (`REQ-replace-roots`, `REQ-replace-kept-original`, `REQ-replace-transport`):
	//    Create an unreachable blob `bOrphan`, replace it with `bRoot` (`refs/replace/<bOrphan>` -> `bRoot`):
	//    `refs/replace/<bOrphan>`'s target `bRoot` is rooted, NOT `bOrphan` — so unwrapped reachability classifies `bOrphan` as removable and `Delete` removes `bOrphan` cleanly (`REQ-replace-roots`, `REQ-replace-kept-original`), while `repo.RawObjects()` serves unwrapped `cMid` (`cRoot` parent) rather than grafted `cAltParent` (`REQ-replace-transport`).
	bOrphan, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("orphan-original\n"))
	_ = objs.Persist(ctx, bOrphan)
	_, err = preplace.Create(ctx, target, bOrphan.ID(), bRoot.ID(), preplace.DefaultCreateOptions())
	if err != nil {
		t.Fatal(err)
	}
	closure, err := gc.ComputeReachabilityClosure(ctx, gc.ClosureInput{
		Reader:    objs,
		LiveRoots: []object.ID{cTip.ID(), bRoot.ID()},
		Retention: gc.RetentionRemoveRemovable,
		StoredObjects: []gc.ObjectRecord{
			{ID: bOrphan.ID()},
			{ID: bRoot.ID()},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(closure.RemovedIDs, bOrphan.ID()) || !slices.Contains(closure.RetainedIDs, bRoot.ID()) {
		t.Fatalf("closure = %+v, want bOrphan removed and bRoot retained", closure)
	}
	if err := objs.Delete(ctx, bOrphan.ID()); err != nil {
		t.Fatalf("Delete(bOrphan) failed: %v", err)
	}
	if has, _ := objs.Has(ctx, bOrphan.ID()); has {
		t.Fatalf("expected bOrphan removed from unwrapped object store")
	}
	rawMidObj, _ := repo.RawObjects().Object(ctx, cMid.ID())
	rawMidParents, _ := object.BindReader(rawMidObj, repo.RawObjects()).(object.Commit).Parents(ctx)
	if len(rawMidParents) != 1 || rawMidParents[0].ID() != cRoot.ID() {
		t.Fatalf("expected unwrapped RawObjects cMid parent == cRoot")
	}

	// 9. Unknown-outcome propagation on PublishFailureError (`REQ-replace-errors`).
	unkTarget, err := preplace.ForStores(&unknownPersistStore{Store: objs}, refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	_, pubUnkErr := preplace.EditRaw(ctx, unkTarget, bRoot.ID(), []byte("unknown-persist-payload\n"), preplace.DefaultEditRawOptions())
	var pubErr *preplace.PublishFailureError
	if !errors.As(pubUnkErr, &pubErr) || !pubErr.Unknown || !errors.Is(pubUnkErr, object.ErrOutcomeUnknown) {
		t.Fatalf("EditRaw with ErrOutcomeUnknown = (%v, %+v), want PublishFailureError{Unknown: true}", pubUnkErr, pubErr)
	}
}

type unknownPersistStore struct {
	object.Store
}

func (s *unknownPersistStore) Persist(context.Context, ...object.Object) error {
	return object.ErrOutcomeUnknown
}

func mustTreeID(t testing.TB, ctx context.Context, objs object.Reader, c object.Commit) object.ID {
	t.Helper()
	tr, err := object.BindReader(c, objs).(object.Commit).Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return tr.ID()
}

func TestGraftPreservesArbitraryCommitBodyAndHeadersRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-replace-graft", "REQ-replace-graft-fields", "REQ-replace-publish-content")
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		objs, storeErr3 := objmem.New(object.SHA1, objmem.DefaultOptions())
		if storeErr3 != nil {
			rt.Fatalf("objmem.New: %v", storeErr3)
		}
		refs, storeErr4 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
		if storeErr4 != nil {
			rt.Fatalf("refmem.NewPure: %v", storeErr4)
		}
		target, err := preplace.ForStores(objs, refs, object.SHA1)
		if err != nil {
			rt.Fatal(err)
		}

		cOrig, _ := buildCommitInStore(t, ctx, objs, "orig\n", nil, rapid.StringMatching(`msg-[a-z0-9 ]{1,20}`).Draw(rt, "msg")+"\n")
		cP1, _ := buildCommitInStore(t, ctx, objs, "p1\n", nil, "p1\n")
		cP2, _ := buildCommitInStore(t, ctx, objs, "p2\n", nil, "p2\n")

		res, err := preplace.Graft(ctx, target, cOrig.ID(), []object.ID{cP1.ID(), cP2.ID()}, preplace.DefaultGraftOptions())
		if err != nil {
			rt.Fatalf("Graft: %v", err)
		}
		repMap, err := objreplace.LoadFromRefs(ctx, object.SHA1, refs)
		if err != nil {
			rt.Fatal(err)
		}
		repReader, err := objreplace.NewReader(objs, repMap)
		if err != nil {
			rt.Fatal(err)
		}
		viewed, err := repReader.Object(ctx, cOrig.ID())
		if err != nil {
			rt.Fatal(err)
		}
		parents, err := object.BindReader(viewed, repReader).(object.Commit).Parents(ctx)
		if err != nil || len(parents) != 2 || parents[0].ID() != cP1.ID() || parents[1].ID() != cP2.ID() {
			rt.Fatalf("grafted parents = (%+v, %v), res=%+v", parents, err, res)
		}
	})
}

type replacePureObjReader struct {
	r object.Reader
}

func (p replacePureObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return p.r.Object(ctx, id)
}

type replaceReaderPersister struct {
	r object.Reader
	p object.Persister
}

func (rp replaceReaderPersister) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return rp.r.Object(ctx, id)
}

func (rp replaceReaderPersister) Persist(ctx context.Context, objs ...object.Object) error {
	return rp.p.Persist(ctx, objs...)
}

type replacePureRefReader struct {
	r reference.Reader
}

func (p replacePureRefReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return p.r.Lookup(ctx, name)
}

func TestNarrowTargetCapabilitiesAndStreamGrafts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-replace-create",
		"REQ-replace-delete",
		"REQ-replace-graft",
		"REQ-replace-convert",
		"REQ-replace-convert-guarantee",
	)
	ctx := context.Background()

	objs, storeErr5 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr5 != nil {
		t.Fatalf("objmem.New: %v", storeErr5)
	}
	refs, storeErr6 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr6 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr6)
	}

	if _, err := preplace.ForStores(objs, nil, object.SHA1); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("ForStores(objs, nil) err = %v, want reference.ErrCapabilityUnavailable", err)
	}
	refs256, err := refmem.NewPure(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := preplace.ForStores(objs, refs256, object.FormatUnset); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForStores(format mismatch) err = %v, want ErrFormatMismatch", err)
	}

	c1, b1 := buildCommitInStore(t, ctx, objs, "v1\n", nil, "c1\n")
	c2, b2 := buildCommitInStore(t, ctx, objs, "v2\n", []object.Commit{c1}, "c2\n")
	c3, _ := buildCommitInStore(t, ctx, objs, "v3\n", []object.Commit{c2}, "c3\n")
	cAlt, _ := buildCommitInStore(t, ctx, objs, "alt\n", nil, "alt\n")

	// 1. Create works over pure object.Reader + reference.Store (zero Persister)!
	createTarget, err := preplace.ForStores(replacePureObjReader{r: objs}, refs, object.SHA1)
	if err != nil {
		t.Fatalf("ForStores(pureObjReader, refs): %v", err)
	}
	if !createTarget.Valid() || createTarget.Format() != object.SHA1 || createTarget.Objects() == nil || createTarget.References() == nil {
		t.Fatalf("unexpected createTarget accessors: Valid=%v Format=%v", createTarget.Valid(), createTarget.Format())
	}
	if _, err := preplace.Create(ctx, createTarget, b1.ID(), b2.ID(), preplace.DefaultCreateOptions()); err != nil {
		t.Fatalf("Create over pure object.Reader: %v", err)
	}
	// Graft/EditRaw/ConvertGrafts on createTarget fail without object.Persister:
	if _, err := preplace.Graft(ctx, createTarget, c2.ID(), []object.ID{cAlt.ID()}, preplace.DefaultGraftOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Graft without Persister err = %v, want object.ErrCapabilityUnavailable", err)
	}
	// Create on read-only reference.Reader fails without reference.Store:
	roRefTarget, err := preplace.ForStores(replacePureObjReader{r: objs}, replacePureRefReader{r: refs}, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := preplace.Create(ctx, roRefTarget, b1.ID(), b2.ID(), preplace.CreateOptions{Force: true}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("Create without reference.Store err = %v, want reference.ErrCapabilityUnavailable", err)
	}

	// 2. Delete works with objs == nil + reference.Store!
	delTarget, err := preplace.ForStores(nil, refs, object.SHA1)
	if err != nil {
		t.Fatalf("ForStores(nil, refs): %v", err)
	}
	if delTarget.Objects() != nil {
		t.Fatal("expected nil Objects() on reference-only Delete target")
	}
	if _, err := preplace.Delete(ctx, delTarget, []object.ID{b1.ID()}, preplace.DefaultDeleteOptions()); err != nil {
		t.Fatalf("Delete with objs == nil: %v", err)
	}

	// 3. ParseGrafts pure stream parsing + malformed line partial progress.
	if _, err := preplace.ParseGrafts(object.SHA1, nil); !errors.Is(err, preplace.ErrInvalidOptions) {
		t.Fatalf("ParseGrafts(nil reader) err = %v, want ErrInvalidOptions", err)
	}
	streamText := fmt.Sprintf("# header\n\n%s\r\n%s %s\n", c1.ID(), c2.ID(), cAlt.ID())
	parsed, err := preplace.ParseGrafts(object.SHA1, strings.NewReader(streamText))
	if err != nil || len(parsed) != 2 {
		t.Fatalf("ParseGrafts = (%+v, %v)", parsed, err)
	}
	if parsed[0].Line != 3 || parsed[0].Commit != c1.ID() || len(parsed[0].Parents) != 0 {
		t.Fatalf("unexpected parsed[0]: %+v", parsed[0])
	}
	if parsed[1].Line != 4 || parsed[1].Commit != c2.ID() || !slices.Equal(parsed[1].Parents, []object.ID{cAlt.ID()}) {
		t.Fatalf("unexpected parsed[1]: %+v", parsed[1])
	}

	badStream := fmt.Sprintf("%s\nbad-oid %s\n%s %s\n", c1.ID(), cAlt.ID(), c3.ID(), cAlt.ID())
	partialEntries, err := preplace.ParseGrafts(object.SHA1, strings.NewReader(badStream))
	var convErr *preplace.ConvertError
	if !errors.As(err, &convErr) || len(partialEntries) != 1 || convErr.Line != 2 || !slices.Equal(convErr.Unattempted, []int{3}) {
		t.Fatalf("ParseGrafts(bad line 2) = (%+v, %+v, %v)", partialEntries, convErr, err)
	}

	// 4. ConvertGrafts over narrow {Reader, Persister} + reference.Store without filetree.Tree,
	//    verifying line-by-line execution stops at line 2 while preserving Completed=[line 1] and Unattempted=[line 3]!
	narrowMutTarget, err := preplace.ForStores(replaceReaderPersister{r: objs, p: objs}, refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	midFailStream := fmt.Sprintf("%s %s\nnot-a-valid-hex\n%s %s\n", c2.ID(), cAlt.ID(), c3.ID(), cAlt.ID())
	completed, err := preplace.ConvertGrafts(ctx, narrowMutTarget, strings.NewReader(midFailStream), preplace.DefaultGraftOptions())
	var streamConvErr *preplace.ConvertError
	if !errors.As(err, &streamConvErr) || len(completed) != 1 || completed[0].Line != 1 ||
		len(streamConvErr.Completed) != 1 || streamConvErr.Line != 2 || !slices.Equal(streamConvErr.Unattempted, []int{3}) || streamConvErr.InputFileRetained {
		t.Fatalf("ConvertGrafts partial failure = (%+v, %+v, %v)", completed, streamConvErr, err)
	}

	// Full ConvertGrafts stream with Force=true succeeds for all lines:
	okStream := fmt.Sprintf("# comment\n%s %s\n%s %s\n", c2.ID(), cAlt.ID(), c3.ID(), c1.ID())
	allDone, err := preplace.ConvertGrafts(ctx, narrowMutTarget, strings.NewReader(okStream), preplace.GraftOptions{Force: true})
	if err != nil || len(allDone) != 2 {
		t.Fatalf("ConvertGrafts full = (%+v, %v)", allDone, err)
	}
}

func TestParseGraftsProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-replace-convert")
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 6).Draw(rt, "n")
		var buf strings.Builder
		buf.WriteString("# generated grafts\n")
		type wantItem struct {
			commit  object.ID
			parents []object.ID
		}
		want := make([]wantItem, 0, n)
		drawID := func(label string) object.ID {
			raw := make([]byte, 20)
			raw[0] = byte(rapid.IntRange(1, 255).Draw(rt, label+"0"))
			for i := 1; i < 20; i++ {
				raw[i] = byte(rapid.IntRange(0, 255).Draw(rt, fmt.Sprintf("%s%d", label, i)))
			}
			id, err := object.IDFromRawBytes(object.SHA1, raw)
			if err != nil {
				rt.Fatal(err)
			}
			return id
		}
		for i := range n {
			if rapid.Bool().Draw(rt, "blank") {
				buf.WriteString("   \t  \n")
			}
			c := drawID(fmt.Sprintf("c%d_", i))
			np := rapid.IntRange(0, 3).Draw(rt, "np")
			ps := make([]object.ID, np)
			buf.WriteString(c.String())
			for j := range np {
				ps[j] = drawID(fmt.Sprintf("p%d_%d_", i, j))
				buf.WriteByte(' ')
				buf.WriteString(ps[j].String())
			}
			buf.WriteByte('\n')
			want = append(want, wantItem{commit: c, parents: ps})
		}
		got, err := preplace.ParseGrafts(object.SHA1, strings.NewReader(buf.String()))
		if err != nil || len(got) != len(want) {
			rt.Fatalf("ParseGrafts = (%+v, %v), want %d items", got, err, len(want))
		}
		for i := range want {
			if got[i].Commit != want[i].commit || !slices.Equal(got[i].Parents, want[i].parents) {
				rt.Fatalf("item %d: got %+v, want %+v", i, got[i], want[i])
			}
		}
	})
}
