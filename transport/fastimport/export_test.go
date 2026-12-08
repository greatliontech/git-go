package fastimport_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/fastimport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestExportFramingRenamesAnonymizeAndPolicies(t *testing.T) {
	stipulate.Covers(t,
		"REQ-fast-import-export-inputs",
		"REQ-fast-import-produce",
		"REQ-fast-import-produce-framing",
		"REQ-fast-import-export-policy",
		"REQ-fast-import-export-selection",
		"REQ-fast-import-export-detection",
		"REQ-fast-import-anonymize",
		"REQ-fast-import-anonymize-content",
		"REQ-fast-import-anonymize-seeds",
		"REQ-fast-import-export-marks-input",
		"REQ-fast-import-export-marks",
		"REQ-fast-import-export-metadata",
		"REQ-fast-import-precedence",
	)
	ctx := context.Background()
	srcObjs := newTestMemObjectStore(object.SHA1)
	srcRefs := newTestMemRefStore(object.SHA1)

	// Populate initial history via Import.
	seedStream := strings.Join([]string{
		"blob",
		"mark :1",
		"data 28",
		"alpha line 1\nalpha line 2\n!\n",
		"commit refs/heads/main",
		"mark :2",
		"author Alice <alice@corp.internal> 1700000100 +0000",
		"committer Bob <bob@corp.internal> 1700000105 +0000",
		"data 12",
		"first msg\n\n!",
		"M 100644 :1 secret/file one.txt",
		"commit refs/heads/main",
		"mark :3",
		"author Alice <alice@corp.internal> 1700000200 +0000",
		"committer Bob <bob@corp.internal> 1700000205 +0000",
		"data 13",
		"rename msg\n\n!",
		`R "secret/file one.txt" "secret/file two.txt"`,
		"tag v1",
		"from :3",
		"data 8",
		"release\n",
		"",
	}, "\n")
	impOpts := fastimport.DefaultImportOptions()
	impOpts.Format = object.SHA1
	impOpts.Objects = srcObjs
	impOpts.Persister = srcObjs
	impOpts.Refs = srcRefs
	impOpts.Updater = srcRefs
	impOpts.Input = strings.NewReader(seedStream)
	impRes, err := fastimport.Import(ctx, impOpts)
	if err != nil {
		t.Fatalf("seed Import failed: %v", err)
	}

	v1SeedVal, err := srcRefs.Lookup(ctx, reference.MustNewName("refs/tags/v1"))
	if err != nil {
		t.Fatal(err)
	}
	// 1. Export with rename detection, fake-missing-tagger, mark-tags, original-oid, done feature.
	var expBuf bytes.Buffer
	expOpts := fastimport.DefaultExportOptions()
	expOpts.Format = object.SHA1
	expOpts.Objects = srcObjs
	expOpts.Selected = []fastimport.ExportRefSelection{
		{Name: reference.MustNewName("refs/heads/main"), ID: impRes.Marks[3]},
		{Name: reference.MustNewName("refs/tags/v1"), ID: v1SeedVal.TargetID()},
	}
	expOpts.Detection.Mode = diff.DetectRenames
	expOpts.FakeMissingTagger = true
	expOpts.MarkTags = true
	expOpts.ShowOriginalIDs = true
	expOpts.UseDoneFeature = true
	expOpts.ProgressInterval = 1
	expOpts.Output = &expBuf

	expRes, err := fastimport.Export(ctx, expOpts)
	if err != nil {
		t.Fatalf("Export failed: %v", err)
	}
	outText := expBuf.String()
	if !strings.HasPrefix(outText, "feature done\n") || !strings.HasSuffix(outText, "done\n") {
		t.Fatalf("missing feature done / terminal done:\n%s", outText)
	}
	if !strings.Contains(outText, `R "secret/file one.txt" "secret/file two.txt"`) {
		t.Fatalf("expected rename record with space-quoted paths in:\n%s", outText)
	}
	if !strings.Contains(outText, "tagger Unspecified Tagger <unspecified-tagger> 0 +0000\n") {
		t.Fatalf("expected fake-missing-tagger in:\n%s", outText)
	}
	// Revision marks must contain commits + tag (since MarkTags=true), NOT blob marks!
	for _, markedID := range expRes.Marks {
		if markedID == impRes.Marks[1] {
			t.Fatalf("blob mark leaked into exported revision marks: %+v", expRes.Marks)
		}
	}

	// Round-trip the exported stream into a fresh store and verify identical tip commit & tree!
	dstObjs := newTestMemObjectStore(object.SHA1)
	dstRefs := newTestMemRefStore(object.SHA1)
	rtOpts := fastimport.DefaultImportOptions()
	rtOpts.Format = object.SHA1
	rtOpts.Objects = dstObjs
	rtOpts.Persister = dstObjs
	rtOpts.Refs = dstRefs
	rtOpts.Updater = dstRefs
	rtOpts.Input = bytes.NewReader(expBuf.Bytes())
	_, err = fastimport.Import(ctx, rtOpts)
	if err != nil {
		t.Fatalf("round-trip Import failed: %v", err)
	}
	rtMainVal, err := dstRefs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || rtMainVal.TargetID() != impRes.Marks[3] {
		t.Fatalf("round-trip commit ID mismatch: got %v (%v), want %s", rtMainVal, err, impRes.Marks[3])
	}

	// 2. Anonymized export with seeds conceals identities, paths, refs, and blobs while preserving seeds.
	var anonBuf bytes.Buffer
	anon, err := fastimport.NewAnonymizer(
		fastimport.AnonymizeSeed{From: "main", To: opt.Of("public-main")},
		fastimport.AnonymizeSeed{From: "secret", To: opt.Of("keptdir")},
		fastimport.AnonymizeSeed{From: "https://corp:8443", To: opt.Of("https://anon:443")},
	)
	if err != nil {
		t.Fatalf("NewAnonymizer: %v", err)
	}
	anonOpts := fastimport.DefaultExportOptions()
	anonOpts.Format = object.SHA1
	anonOpts.Objects = srcObjs
	anonOpts.Selected = []fastimport.ExportRefSelection{
		{Name: reference.MustNewName("refs/heads/main"), ID: impRes.Marks[3]},
	}
	anonOpts.Anonymizer = anon
	anonOpts.Output = &anonBuf
	if _, err := fastimport.Export(ctx, anonOpts); err != nil {
		t.Fatalf("Anonymize Export failed: %v", err)
	}
	anonStr := anonBuf.String()
	if strings.Contains(anonStr, "corp.internal") || strings.Contains(anonStr, "file one") || strings.Contains(anonStr, "alpha line") {
		t.Fatalf("anonymized output leaked secret tokens:\n%s", anonStr)
	}
	if !strings.Contains(anonStr, "refs/heads/public-main") || !strings.Contains(anonStr, "keptdir/p1") {
		t.Fatalf("expected anonymize-map seeds in:\n%s", anonStr)
	}
	if !strings.Contains(anonStr, "author Contributor 1 <contributor-1@example.invalid>") || !strings.Contains(anonStr, "committer Contributor 2 <contributor-2@example.invalid>") {
		t.Fatalf("expected deterministic clean-room anonymized identities in:\n%s", anonStr)
	}
	// Anonymized stream round-trips cleanly back through Import.
	anonDstObjs := newTestMemObjectStore(object.SHA1)
	anonDstRefs := newTestMemRefStore(object.SHA1)
	anonImp := fastimport.DefaultImportOptions()
	anonImp.Format = object.SHA1
	anonImp.Objects = anonDstObjs
	anonImp.Persister = anonDstObjs
	anonImp.Refs = anonDstRefs
	anonImp.Updater = anonDstRefs
	anonImp.Input = bytes.NewReader(anonBuf.Bytes())
	if _, err := fastimport.Import(ctx, anonImp); err != nil {
		t.Fatalf("Import of anonymized export failed: %v\n%s", err, anonStr)
	}

	// 3. Combining ImportMarksPath and ImportMarksIfExistsPath fails as InvalidExportRequestError before output.
	badOpts := fastimport.DefaultExportOptions()
	badOpts.Format = object.SHA1
	badOpts.Objects = srcObjs
	badOpts.ImportMarksPath = "a.marks"
	badOpts.ImportMarksIfExistsPath = "b.marks"
	var emptyOut bytes.Buffer
	badOpts.Output = &emptyOut
	if _, err := fastimport.Export(ctx, badOpts); !errors.Is(err, fastimport.ErrInvalidExportRequest) || emptyOut.Len() != 0 {
		t.Fatalf("expected preflight InvalidExportRequestError with 0 bytes written, got err=%v, len=%d", err, emptyOut.Len())
	}

	// 5. Excluded branch reset without ReferenceExcludedParents emits null-OID reset; nested annotated tags (`v2 -> v1 -> commit`) round-trip with MarkTags=true.
	v1Obj, _ := srcObjs.Object(ctx, v1SeedVal.TargetID())
	tagger := object.Identity{Name: "T", Email: "t@e", When: object.RecordedTime{Seconds: 1700000100}}
	v2Tag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  v1Obj,
		Name:    "v2",
		Tagger:  opt.Of(tagger),
		Message: object.NewStringContent("outer nested tag\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = srcObjs.Persist(ctx, v2Tag)

	var nestedBuf bytes.Buffer
	nestedExp := fastimport.DefaultExportOptions()
	nestedExp.Format = object.SHA1
	nestedExp.Objects = srcObjs
	nestedExp.Selected = []fastimport.ExportRefSelection{
		{Name: reference.MustNewName("refs/heads/main"), ID: impRes.Marks[3]},
		{Name: reference.MustNewName("refs/tags/v2"), ID: v2Tag.ID()},
		{Name: reference.MustNewName("refs/heads/excluded-branch"), ID: impRes.Marks[2]},
	}
	nestedExp.Excluded = []object.ID{impRes.Marks[2]}
	nestedExp.MarkTags = true
	nestedExp.Output = &nestedBuf
	if _, err := fastimport.Export(ctx, nestedExp); err != nil {
		t.Fatalf("nested tag / excluded ref Export failed: %v", err)
	}
	if !strings.Contains(nestedBuf.String(), "reset refs/heads/excluded-branch\nfrom "+reference.NullID(object.SHA1).String()+"\n") {
		t.Fatalf("expected null-OID reset for excluded branch without ReferenceExcludedParents, got:\n%s", nestedBuf.String())
	}

	nestedDstObjs := newTestMemObjectStore(object.SHA1)
	nestedDstRefs := newTestMemRefStore(object.SHA1)
	nestedImp := fastimport.DefaultImportOptions()
	nestedImp.Format = object.SHA1
	nestedImp.Objects = nestedDstObjs
	nestedImp.Persister = nestedDstObjs
	nestedImp.Refs = nestedDstRefs
	nestedImp.Updater = nestedDstRefs
	nestedImp.ImportedMarks = map[uint64]object.ID{99: impRes.Marks[2]}
	_ = nestedDstObjs.Persist(ctx, mustCollectClosureForTest(ctx, t, srcObjs, impRes.Marks[2])...)
	nestedImp.Input = bytes.NewReader(nestedBuf.Bytes())
	if _, err := fastimport.Import(ctx, nestedImp); err != nil {
		t.Fatalf("Import of nested tag export failed: %v\nStream:\n%s", err, nestedBuf.String())
	}
	v2Imported, err := nestedDstRefs.Lookup(ctx, reference.MustNewName("refs/tags/v2"))
	if err != nil {
		t.Fatalf("nested tag v2 lookup failed: %v", err)
	}
	outerImportedObj, err := nestedDstObjs.Object(ctx, v2Imported.TargetID())
	if err != nil || outerImportedObj.Kind() != object.KindTag {
		t.Fatalf("expected imported outer tag object, got %v, %v", outerImportedObj, err)
	}
	innerTarget, err := object.BindReader(outerImportedObj, nestedDstObjs).(object.Tag).Target(ctx)
	if err != nil || innerTarget.Kind() != object.KindTag {
		t.Fatalf("expected outer tag target to be inner annotated KindTag, got %v, %v", innerTarget, err)
	}
	innerLoaded, err := nestedDstObjs.Object(ctx, innerTarget.ID())
	if err != nil {
		t.Fatal(err)
	}
	mainImported, err := nestedDstRefs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	commitTarget, err := object.BindReader(innerLoaded, nestedDstObjs).(object.Tag).Target(ctx)
	if err != nil || commitTarget.ID() != mainImported.TargetID() {
		t.Fatalf("expected inner tag target = %s, got %v (%v)", mainImported.TargetID(), commitTarget, err)
	}

	// Decorated Objects implementing object.AnyUnwrapper infers format and detects format mismatch when opts.Format == FormatUnset.
	var decExpOut bytes.Buffer
	decExp := fastimport.DefaultExportOptions()
	decExp.Output = &decExpOut
	decExp.Objects = unwrappedFastImportReader{inner: nestedDstObjs}
	decExp.Selected = []fastimport.ExportRefSelection{{Name: reference.MustNewName("refs/heads/main"), ID: mainImported.TargetID()}}
	if _, err := fastimport.Export(ctx, decExp); err != nil {
		t.Fatalf("Export with decorated Objects (FormatUnset): %v", err)
	}
	misExp := decExp
	misExp.Objects = unwrappedFastImportReader{inner: newTestMemObjectStore(object.SHA256)}
	if _, err := fastimport.Export(ctx, misExp); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Export format mismatch on decorated Objects = %v, want ErrFormatMismatch", err)
	}
}

func mustCollectClosureForTest(ctx context.Context, t *testing.T, r object.Reader, commitID object.ID) []object.Object {
	t.Helper()
	var out []object.Object
	cmObj, err := r.Object(ctx, commitID)
	if err != nil {
		t.Fatal(err)
	}
	cm := object.BindReader(cmObj, r).(object.Commit)
	tr, err := cm.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var walkTree func(object.Tree)
	walkTree = func(treeObj object.Tree) {
		entries, eErr := object.BindReader(treeObj, r).(object.Tree).Entries(ctx)
		if eErr != nil {
			t.Fatal(eErr)
		}
		for _, e := range entries {
			child, cErr := r.Object(ctx, e.TargetID())
			if cErr != nil {
				t.Fatal(cErr)
			}
			if child.Kind() == object.KindTree {
				walkTree(child.(object.Tree))
			} else {
				out = append(out, child)
			}
		}
		loadedTree, _ := r.Object(ctx, treeObj.ID())
		out = append(out, loadedTree)
	}
	walkTree(tr)
	out = append(out, cmObj)
	return out
}

func TestExportImportRoundTripProperty(t *testing.T) {
	stipulate.Covers(t,
		"REQ-fast-import-produce",
		"REQ-fast-import-consume",
		"REQ-fast-import-live",
	)
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objsA := newTestMemObjectStore(object.SHA1)
		refsA := newTestMemRefStore(object.SHA1)

		b1Data := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(rt, "b1")
		b2Data := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(rt, "b2")
		b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(b1Data))
		if err != nil {
			rt.Fatal(err)
		}
		b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(b2Data))
		if err != nil {
			rt.Fatal(err)
		}
		_ = objsA.Persist(ctx, b1, b2)

		e1, _ := object.NewEntry("a.bin", object.ModeRegular, b1)
		e2, _ := object.NewEntry("run-tool", object.ModeExecutable, b2)
		tr, err := object.NewTree(ctx, object.SHA1, []object.Entry{e1, e2})
		if err != nil {
			rt.Fatal(err)
		}
		_ = objsA.Persist(ctx, tr)

		ident := object.Identity{
			Name:  "Prop User",
			Email: "prop@example.com",
			When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 60},
		}
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tr,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent("prop commit\n"),
		})
		if err != nil {
			rt.Fatal(err)
		}
		_ = objsA.Persist(ctx, cm)
		_ = refsA.Update // keep store ready

		var stream bytes.Buffer
		expOpts := fastimport.DefaultExportOptions()
		expOpts.Format = object.SHA1
		expOpts.Objects = objsA
		expOpts.Selected = []fastimport.ExportRefSelection{
			{Name: reference.MustNewName("refs/heads/main"), ID: cm.ID()},
		}
		expOpts.FullTree = rapid.Bool().Draw(rt, "fullTree")
		expOpts.UseDoneFeature = rapid.Bool().Draw(rt, "done")
		expOpts.Output = &stream
		if _, err := fastimport.Export(ctx, expOpts); err != nil {
			rt.Fatalf("Export failed: %v", err)
		}

		objsB := newTestMemObjectStore(object.SHA1)
		refsB := newTestMemRefStore(object.SHA1)
		impOpts := fastimport.DefaultImportOptions()
		impOpts.Format = object.SHA1
		impOpts.Objects = objsB
		impOpts.Persister = objsB
		impOpts.Refs = refsB
		impOpts.Updater = refsB
		impOpts.Input = &stream
		if _, err := fastimport.Import(ctx, impOpts); err != nil {
			rt.Fatalf("Import failed: %v", err)
		}
		gotVal, err := refsB.Lookup(ctx, reference.MustNewName("refs/heads/main"))
		if err != nil || gotVal.TargetID() != cm.ID() {
			rt.Fatalf("round-trip commit ID %v (%v) != %s", gotVal, err, cm.ID())
		}
	})
}

func TestExportDeepIterativeCommitChainAndStreamingBlobs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	objs := newTestMemObjectStore(object.SHA1)

	blobPayload := bytes.Repeat([]byte("streamed-blob-line-0123456789\n"), 2048)
	blobObj, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(blobPayload))
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, blobObj); err != nil {
		t.Fatal(err)
	}
	ent, err := object.NewEntry("payload.bin", object.ModeRegular, blobObj)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, tr); err != nil {
		t.Fatal(err)
	}

	ident := object.Identity{
		Name:  "Deep Author",
		Email: "deep@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	const chainLen = 512
	var prev object.Commit
	for i := range chainLen {
		var parents []object.Commit
		if prev != nil {
			parents = []object.Commit{prev}
		}
		cm, cErr := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tr,
			Parents:   parents,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent(strings.Repeat("c", (i%7)+1) + "\n"),
		})
		if cErr != nil {
			t.Fatal(cErr)
		}
		if err := objs.Persist(ctx, cm); err != nil {
			t.Fatal(err)
		}
		prev = cm
	}

	var out bytes.Buffer
	expOpts := fastimport.DefaultExportOptions()
	expOpts.Format = object.SHA1
	expOpts.Objects = objs
	expOpts.Selected = []fastimport.ExportRefSelection{
		{Name: reference.MustNewName("refs/heads/main"), ID: prev.ID()},
	}
	expOpts.Output = &out
	res, err := fastimport.Export(ctx, expOpts)
	if err != nil {
		t.Fatalf("deep iterative Export failed: %v", err)
	}
	if len(res.Marks) != chainLen {
		t.Fatalf("len(res.Marks) = %d, want %d", len(res.Marks), chainLen)
	}

	dstObjs := newTestMemObjectStore(object.SHA1)
	dstRefs := newTestMemRefStore(object.SHA1)
	impOpts := fastimport.DefaultImportOptions()
	impOpts.Format = object.SHA1
	impOpts.Objects = dstObjs
	impOpts.Persister = dstObjs
	impOpts.Refs = dstRefs
	impOpts.Updater = dstRefs
	impOpts.Input = &out
	if _, err := fastimport.Import(ctx, impOpts); err != nil {
		t.Fatalf("re-import of deep exported stream failed: %v", err)
	}
	gotTip, err := dstRefs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || gotTip.TargetID() != prev.ID() {
		t.Fatalf("re-imported tip = (%v, %v), want %s", gotTip, err, prev.ID())
	}
}
