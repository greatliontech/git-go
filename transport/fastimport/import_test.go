package fastimport_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport/fastimport"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestImportCommandsQueriesCheckpointsAndUnpromoted(t *testing.T) {
	stipulate.Covers(t,
		"REQ-fast-import-inputs",
		"REQ-fast-import-original",
		"REQ-fast-import-blob",
		"REQ-fast-import-commit",
		"REQ-fast-import-parents",
		"REQ-fast-import-modify",
		"REQ-fast-import-file-commands",
		"REQ-fast-import-notes",
		"REQ-fast-import-tag",
		"REQ-fast-import-reset",
		"REQ-fast-import-alias",
		"REQ-fast-import-query-mark",
		"REQ-fast-import-query-blob",
		"REQ-fast-import-query-tree",
		"REQ-fast-import-query-order",
		"REQ-fast-import-features",
		"REQ-fast-import-options",
		"REQ-fast-import-marks-feature",
		"REQ-fast-import-consume",
		"REQ-fast-import-checkpoint",
		"REQ-fast-import-unpublished",
		"REQ-fast-import-done",
		"REQ-fast-import-progress",
		"REQ-fast-import-guarantee",
		"REQ-fast-import-success",
		"REQ-fast-import-live",
	)
	ctx := context.Background()
	objs := newTestMemObjectStore(object.SHA1)
	refs := newTestMemRefStore(object.SHA1)
	marksAuth := newTestMemMarksAuthority()

	var replies bytes.Buffer
	var events []fastimport.Event

	stream := strings.Join([]string{
		"feature done",
		"feature get-mark",
		"feature cat-blob",
		"feature ls",
		"feature notes",
		"feature alias",
		"feature relative-marks",
		"feature export-marks=out.marks",
		"option vcs-other ignored-value",
		"option git quiet",
		"progress starting import",
		"blob",
		"mark :1",
		"original-oid legacy-blob-1",
		"data 12",
		"hello world\n",
		"get-mark :1",
		"cat-blob :1",
		"commit refs/heads/main",
		"mark :2",
		"committer Alice <alice@example.com> 1700000100 +0000",
		"data 15",
		"initial commit\n",
		"M 100644 :1 dir/sub/hello.txt",
		"M 100755 inline bin/run.sh",
		"cat-blob :1",
		"data 11",
		"#!/bin/sh\n\n",
		`ls "dir/sub/hello.txt"`,
		"C dir/sub/hello.txt dir/copy.txt",
		"R dir/sub/hello.txt dir/moved.txt",
		"",
		"checkpoint",
		"",
		"alias",
		"mark :20",
		"to :2",
		"commit refs/notes/commits",
		"committer Alice <alice@example.com> 1700000200 +0000",
		"data 10",
		"add notes\n",
		"N inline :20",
		"data 14",
		"reviewed-ok!\n\n",
		"tag v1.0",
		"mark :30",
		"from :20",
		"tagger Alice <alice@example.com> 1700000300 +0000",
		"data 9",
		"tag v1.0\n",
		"tag temp-tag",
		"from :20",
		"tagger Alice <alice@example.com> 1700000301 +0000",
		"data 9",
		"temp tag\n",
		"reset refs/tags/temp-tag",
		"from " + strings.Repeat("0", 40),
		"done",
		"",
	}, "\n")

	opts := fastimport.DefaultImportOptions()
	opts.Format = object.SHA1
	opts.Objects = objs
	opts.Persister = objs
	opts.Refs = refs
	opts.Updater = refs
	opts.MarksAuthority = marksAuth
	opts.Input = strings.NewReader(stream)
	opts.ReplyWriter = &replies
	opts.Events = fastimport.EventSinkFunc(func(ev fastimport.Event) {
		events = append(events, ev)
	})

	res, err := fastimport.Import(ctx, opts)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if res.CheckpointsCompleted != 1 || res.StreamCheckpoints != 1 {
		t.Fatalf("checkpoints = (%d, %d), want (1, 1)", res.CheckpointsCompleted, res.StreamCheckpoints)
	}
	if res.Marks[2] != res.Marks[20] {
		t.Fatalf("alias mark :20 (%s) != :2 (%s)", res.Marks[20], res.Marks[2])
	}
	if gotOrig := res.OriginalOIDs[res.Marks[1]]; gotOrig != "legacy-blob-1" {
		t.Fatalf("original-oid for :1 = %q, want legacy-blob-1", gotOrig)
	}

	// Verify main branch tree after M + C + R (dir/sub pruned when empty!).
	mainVal, err := refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || mainVal.TargetID() != res.Marks[2] {
		t.Fatalf("refs/heads/main = (%v, %v), want %s", mainVal, err, res.Marks[2])
	}
	commitObj, err := objs.Object(ctx, res.Marks[2])
	if err != nil {
		t.Fatal(err)
	}
	rootTree, err := commitObj.(object.Commit).Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := object.LookupPath(ctx, rootTree, "dir/sub"); !errors.Is(err, object.ErrMissingField) {
		t.Fatalf("expected empty dir/sub to be pruned after R, got err=%v", err)
	}
	if e, err := object.LookupPath(ctx, rootTree, "dir/moved.txt"); err != nil || e.TargetID() != res.Marks[1] {
		t.Fatalf("expected dir/moved.txt pointing to :1, got (%v, %v)", e, err)
	}
	if e, err := object.LookupPath(ctx, rootTree, "dir/copy.txt"); err != nil || e.TargetID() != res.Marks[1] {
		t.Fatalf("expected dir/copy.txt pointing to :1, got (%v, %v)", e, err)
	}

	// Verify temp-tag was dropped by null reset while v1.0 was applied.
	if _, err := refs.Lookup(ctx, reference.MustNewName("refs/tags/temp-tag")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("expected temp-tag to be absent after null reset, got %v", err)
	}
	if vTag, err := refs.Lookup(ctx, reference.MustNewName("refs/tags/v1.0")); err != nil || vTag.TargetID() != res.Marks[30] {
		t.Fatalf("refs/tags/v1.0 = (%v, %v), want %s", vTag, err, res.Marks[30])
	}

	// Verify note on commit :2.
	notesVal, err := refs.Lookup(ctx, reference.MustNewName("refs/notes/commits"))
	if err != nil {
		t.Fatal(err)
	}
	notesCommit, _ := objs.Object(ctx, notesVal.TargetID())
	notesRoot, _ := notesCommit.(object.Commit).Tree(ctx)
	nt, err := notes.Open(ctx, object.SHA1, notesRoot)
	if err != nil {
		t.Fatal(err)
	}
	noteBytes, hasNote, err := nt.GetBytes(ctx, res.Marks[2])
	if err != nil || !hasNote || string(noteBytes) != "reviewed-ok!\n\n" {
		t.Fatalf("note = (%q, %v, %v)", string(noteBytes), hasNote, err)
	}

	// Verify relative export-marks wrote under info/fast-import/out.marks.
	savedMarks, exists, _ := marksAuth.ReadMarks(ctx, "out.marks", true, false)
	if !exists || len(savedMarks) == 0 {
		t.Fatalf("expected info/fast-import/out.marks to be written")
	}

	// Verify query replies (get-mark, two cat-blobs, and intra-commit ls).
	replyStr := replies.String()
	blobHex := res.Marks[1].String()
	if !strings.HasPrefix(replyStr, blobHex+"\n"+blobHex+" blob 12\nhello world\n\n") {
		t.Fatalf("unexpected query reply prefix:\n%s", replyStr)
	}
	if !strings.Contains(replyStr, fmt.Sprintf("100644 blob %s\tdir/sub/hello.txt\n", blobHex)) {
		t.Fatalf("missing intra-commit ls reply in:\n%s", replyStr)
	}

	// Verify progress event was delivered.
	sawProgress := false
	for _, ev := range events {
		if ev.Kind == fastimport.EventProgress && ev.Message == "progress starting import" {
			sawProgress = true
		}
	}
	if !sawProgress {
		t.Fatalf("expected progress event in %+v", events)
	}

	// Verify UnpromotedDelivery stages without mutating base store until Promote.
	objs2 := newTestMemObjectStore(object.SHA1)
	unpromOpts := fastimport.DefaultImportOptions()
	unpromOpts.Format = object.SHA1
	unpromOpts.Objects = objs2
	unpromOpts.UnpromotedDelivery = true
	unpromOpts.Input = strings.NewReader("blob\nmark :1\ndata 4\nabc\n\ncheckpoint\ndone\n")
	unpromRes, err := fastimport.Import(ctx, unpromOpts)
	if err != nil || unpromRes.Unpromoted == nil {
		t.Fatalf("UnpromotedDelivery Import failed: %v", err)
	}
	defer unpromRes.Unpromoted.Close()
	heldBefore, _ := objs2.Has(ctx, unpromRes.Marks[1])
	if heldBefore {
		t.Fatalf("UnpromotedDelivery leaked staged blob into base store before Promote")
	}
	if _, err := unpromRes.Unpromoted.UnionView().Object(ctx, unpromRes.Marks[1]); err != nil {
		t.Fatalf("UnionView missing staged blob: %v", err)
	}
	if err := unpromRes.Unpromoted.Promote(ctx, objs2, nil, 100); err != nil {
		t.Fatalf("Unpromoted.Promote failed: %v", err)
	}
	heldAfter, _ := objs2.Has(ctx, unpromRes.Marks[1])
	if !heldAfter {
		t.Fatalf("expected blob in base store after Promote")
	}
}

func TestImportSigningModesSubmoduleRewriteAndNonFastForward(t *testing.T) {
	stipulate.Covers(t,
		"REQ-fast-import-signature",
		"REQ-fast-import-submodule-rewrite",
		"REQ-fast-import-signing",
		"REQ-fast-import-reference-checks",
	)
	ctx := context.Background()
	objs := newTestMemObjectStore(object.SHA1)
	refs := newTestMemRefStore(object.SHA1)

	fakeArmor := "-----BEGIN PGP SIGNATURE-----\n\niQEzBAABCAAdFiEE\n=abcd\n-----END PGP SIGNATURE-----\n"
	signedStream := fmt.Sprintf(
		"commit refs/heads/main\nmark :1\ncommitter A <a@b> 1700000000 +0000\ngpgsig sha1 openpgp\ndata %d\n%s\ndata 4\nmsg\n\n",
		len(fakeArmor), fakeArmor,
	)

	// 1. signed-commits=abort refuses signed input and cannot be overridden by stream `option git signed-commits=strip`.
	abortOpts := fastimport.DefaultImportOptions()
	abortOpts.Format = object.SHA1
	abortOpts.Objects = objs
	abortOpts.Persister = objs
	abortOpts.SignedCommits = fastimport.SignAbort
	abortOpts.Input = strings.NewReader("option git signed-commits=strip\n" + signedStream)
	if _, err := fastimport.Import(ctx, abortOpts); !errors.Is(err, fastimport.ErrInvalidImportStream) {
		t.Fatalf("expected ErrInvalidImportStream for locked signed-commits=abort over stream strip, got %v", err)
	}

	// 2. sign-if-invalid replaces invalid signature with Signer output and emits warning.
	replacementArmor := "-----BEGIN PGP SIGNATURE-----\n\nREPLACED\n=9999\n-----END PGP SIGNATURE-----\n"
	var warnings int
	resignOpts := fastimport.DefaultImportOptions()
	resignOpts.Format = object.SHA1
	resignOpts.Objects = objs
	resignOpts.Persister = objs
	resignOpts.Refs = refs
	resignOpts.Updater = refs
	resignOpts.SignedCommits = fastimport.SignSignIfInvalid
	resignOpts.Verifier = signature.VerifierFunc(func(context.Context, []byte, []byte, signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{Valid: false}, nil
	})
	resignOpts.Signer = signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		return []byte(replacementArmor), nil
	})
	resignOpts.Events = fastimport.EventSinkFunc(func(ev fastimport.Event) {
		if ev.Kind == fastimport.EventWarning {
			warnings++
		}
	})
	resignOpts.Input = strings.NewReader(signedStream)
	resignRes, err := fastimport.Import(ctx, resignOpts)
	if err != nil || warnings == 0 {
		t.Fatalf("sign-if-invalid failed: err=%v, warnings=%d", err, warnings)
	}
	resignedObj, _ := objs.Object(ctx, resignRes.Marks[1])
	rawCommit, _ := object.ReadAll(ctx, resignedObj)
	if !bytes.Contains(rawCommit, []byte("REPLACED")) {
		t.Fatalf("expected replaced signature in commit:\n%s", string(rawCommit))
	}

	// 3. Non-fast-forward replacement of refs/heads/main without Force fails before updating refs.
	divergeStream := "reset refs/heads/main\ncommit refs/heads/main\ncommitter B <b@c> 1700000999 +0000\ndata 4\ndiv\n\n"
	nffOpts := fastimport.DefaultImportOptions()
	nffOpts.Format = object.SHA1
	nffOpts.Objects = objs
	nffOpts.Persister = objs
	nffOpts.Refs = refs
	nffOpts.Updater = refs
	nffOpts.Input = strings.NewReader(divergeStream)
	if _, err := fastimport.Import(ctx, nffOpts); !errors.Is(err, fastimport.ErrInvalidImportStream) {
		t.Fatalf("expected non-fast-forward failure without force, got %v", err)
	}

	// 4. Cross-format submodule rewrite (SHA-256 source gitlink -> SHA-1 destination gitlink).
	srcSubID, _ := object.ParseID(object.SHA256, strings.Repeat("a", 64))
	dstSubID, _ := object.ParseID(object.SHA1, strings.Repeat("b", 40))
	subStream := fmt.Sprintf(
		"commit refs/heads/subbranch\nmark :5\ncommitter A <a@b> 1700000000 +0000\ndata 4\nsub\nM 160000 %s submod\n",
		srcSubID.String(),
	)
	subOpts := fastimport.DefaultImportOptions()
	subOpts.Format = object.SHA1
	subOpts.Objects = objs
	subOpts.Persister = objs
	subOpts.Refs = refs
	subOpts.Updater = refs
	subOpts.SubmoduleRewrites = []fastimport.SubmoduleRewritePair{
		{
			Name: "sub1",
			From: map[uint64]object.ID{1: srcSubID},
			To:   map[uint64]object.ID{1: dstSubID},
		},
	}
	subOpts.Input = strings.NewReader(subStream)
	subRes, err := fastimport.Import(ctx, subOpts)
	if err != nil {
		t.Fatalf("submodule rewrite Import failed: %v", err)
	}
	subCommit, _ := objs.Object(ctx, subRes.Marks[5])
	subTree, _ := subCommit.(object.Commit).Tree(ctx)
	subEntry, err := subTree.Entry(ctx, "submod")
	if err != nil || subEntry.Mode() != object.ModeGitlink || subEntry.TargetID() != dstSubID {
		t.Fatalf("rewritten gitlink = (%v, %v), want %s", subEntry, err, dstSubID)
	}
}

func TestImportFramingParentsNotesTagsAndBoundsEdgeCases(t *testing.T) {
	stipulate.Covers(t,
		"REQ-fast-import-framing",
		"REQ-fast-import-commit",
		"REQ-fast-import-parents",
		"REQ-fast-import-notes",
		"REQ-fast-import-reset",
		"REQ-fast-import-alias",
		"REQ-fast-import-progress",
		"REQ-fast-import-query-order",
		"REQ-fast-import-outcomes",
	)
	ctx := context.Background()
	objs := newTestMemObjectStore(object.SHA1)
	refs := newTestMemRefStore(object.SHA1)

	// 1. Seed initial branch commit, then verify:
	//    - empty commit & clean merge commit with zero file changes
	//    - top-level `ls :mark ""` immediately after commit's terminating blank line sees bound mark
	//    - `reset` without `from` followed by blank line clears in-stream state without touching stored ref
	//    - `alias` with single optional trailing LF
	//    - 0-byte inline and marked notes are stored rather than deleting existing notes
	//    - `tag v1` followed by `reset refs/tags/v1\nfrom :2` keeps `:2` rather than stale `tag v1`
	var replies bytes.Buffer
	stream1 := "" +
		"blob\nmark :10\ndata 0\n\n" +
		"commit refs/heads/main\nmark :1\ncommitter A <a@b> 1700000000 +0000\ndata 5\ninit\nM 100644 inline f.txt\ndata 2\nhi\n\n" +
		"ls :1 \"\"\n" +
		"commit refs/heads/side\nmark :2\ncommitter A <a@b> 1700000001 +0000\ndata 5\nside\nfrom :1\n\n" +
		"commit refs/heads/main\nmark :3\ncommitter A <a@b> 1700000002 +0000\ndata 6\nmerge\nfrom :1\nmerge :2\n\n" +
		"commit refs/notes/commits\nmark :4\ncommitter A <a@b> 1700000003 +0000\ndata 6\nnotes\nN inline :1\ndata 4\nnon0\nN inline :1\ndata 0\nN :10 :2\n\n" +
		"tag v1\nfrom :1\ntagger A <a@b> 1700000004 +0000\ndata 4\ntag1\n" +
		"reset refs/tags/v1\nfrom :3\n\n" +
		"checkpoint\n" +
		"reset refs/heads/side\n\n" +
		"alias\nmark :9\nto :3\n\n"

	opts1 := fastimport.DefaultImportOptions()
	opts1.Format = object.SHA1
	opts1.Objects = objs
	opts1.Persister = objs
	opts1.Refs = refs
	opts1.Updater = refs
	opts1.ReplyWriter = &replies
	opts1.Input = strings.NewReader(stream1)
	res1, err := fastimport.Import(ctx, opts1)
	if err != nil {
		t.Fatalf("stream1 Import failed: %v", err)
	}
	if !strings.Contains(replies.String(), "040000 tree ") {
		t.Fatalf("expected top-level ls :1 reply, got %q", replies.String())
	}
	if res1.Marks[9] != res1.Marks[3] {
		t.Fatalf("alias mark :9 = %s, want :3 (%s)", res1.Marks[9], res1.Marks[3])
	}
	v1Val, err := refs.Lookup(ctx, reference.MustNewName("refs/tags/v1"))
	if err != nil || v1Val.TargetID() != res1.Marks[3] {
		t.Fatalf("expected reset refs/tags/v1 to win over earlier tag v1, got %v, %v", v1Val, err)
	}
	sideVal, err := refs.Lookup(ctx, reference.MustNewName("refs/heads/side"))
	if err != nil || sideVal.TargetID() != res1.Marks[2] {
		t.Fatalf("from-less reset altered stored refs/heads/side: %v, %v", sideVal, err)
	}
	// Both :1 and :2 must have 0-byte notes in refs/notes/commits (not deleted!).
	notesCommit, _ := objs.Object(ctx, res1.Marks[4])
	notesTree, _ := notesCommit.(object.Commit).Tree(ctx)
	eNote1, err := notesTree.Entry(ctx, res1.Marks[1].String())
	if err != nil || eNote1.TargetID() != res1.Marks[10] {
		t.Fatalf("expected 0-byte inline note on :1 (%s), got %v, %v", res1.Marks[10], eNote1, err)
	}
	eNote2, err := notesTree.Entry(ctx, res1.Marks[2].String())
	if err != nil || eNote2.TargetID() != res1.Marks[10] {
		t.Fatalf("expected 0-byte marked note on :2 (%s), got %v, %v", res1.Marks[10], eNote2, err)
	}

	// 2. Pre-existing branch in Refs receiving a `from`-less commit with Force=true MUST create a parentless root commit with empty tree!
	rootOnExisting := "commit refs/heads/main\nmark :1\ncommitter A <a@b> 1700000010 +0000\ndata 5\nroot\n\n"
	optsRoot := fastimport.DefaultImportOptions()
	optsRoot.Format = object.SHA1
	optsRoot.Objects = objs
	optsRoot.Persister = objs
	optsRoot.Refs = refs
	optsRoot.Updater = refs
	optsRoot.Force = true
	optsRoot.Input = strings.NewReader(rootOnExisting)
	resRoot, err := fastimport.Import(ctx, optsRoot)
	if err != nil {
		t.Fatalf("root commit on existing branch failed: %v", err)
	}
	rootCmObj, _ := objs.Object(ctx, resRoot.Marks[1])
	rootCm := object.BindReader(rootCmObj, objs).(object.Commit)
	rootParents, _ := rootCm.Parents(ctx)
	if len(rootParents) != 0 {
		t.Fatalf("expected 0 parents on from-less commit over existing branch, got %d", len(rootParents))
	}
	rootTr, _ := rootCm.Tree(ctx)
	rootEntries, _ := rootTr.Entries(ctx)
	if len(rootEntries) != 0 {
		t.Fatalf("expected empty tree on from-less commit over existing branch, got %d entries", len(rootEntries))
	}

	// 3. Self-referential `from refs/heads/main` fails, whereas `from refs/heads/main^0` resolves via RevisionResolver (including checkpoint overlay when Updater == nil).
	selfFromOpts := fastimport.DefaultImportOptions()
	selfFromOpts.Format = object.SHA1
	selfFromOpts.Objects = objs
	selfFromOpts.Persister = objs
	selfFromOpts.Refs = refs
	selfFromOpts.Input = strings.NewReader("commit refs/heads/main\ncommitter A <a@b> 1700000020 +0000\ndata 3\nhi\nfrom refs/heads/main\n\n")
	if _, err := fastimport.Import(ctx, selfFromOpts); !errors.Is(err, fastimport.ErrInvalidImportStream) {
		t.Fatalf("expected self-referential from refs/heads/main to fail, got %v", err)
	}

	chkStream := "" +
		"commit refs/heads/chk\nmark :1\ncommitter A <a@b> 1700000030 +0000\ndata 3\nc1\n\n" +
		"checkpoint\n" +
		"reset refs/heads/chk\n\n" +
		"commit refs/heads/chk\nmark :2\ncommitter A <a@b> 1700000031 +0000\ndata 3\nc2\nfrom refs/heads/chk^0\n\n"
	chkOpts := fastimport.DefaultImportOptions()
	chkOpts.Format = object.SHA1
	chkOpts.Objects = objs
	chkOpts.Persister = objs
	chkOpts.Refs = refs // Updater is nil -> checkpoint overlay must expose refs/heads/chk to RevisionResolver!
	chkOpts.RevisionResolver = fastimport.RevisionResolverFunc(func(ctx context.Context, expr string, _ object.Reader, r reference.Reader) (object.ID, error) {
		base, ok := strings.CutSuffix(expr, "^0")
		if !ok {
			return object.ID{}, errors.New("unsupported expr")
		}
		v, lErr := r.Lookup(ctx, reference.MustNewName(base))
		if lErr != nil {
			return object.ID{}, lErr
		}
		return v.TargetID(), nil
	})
	chkOpts.Input = strings.NewReader(chkStream)
	chkRes, err := fastimport.Import(ctx, chkOpts)
	if err != nil {
		t.Fatalf("checkpoint overlay RevisionResolver Import failed: %v", err)
	}
	c2Obj, _ := objs.Object(ctx, chkRes.Marks[2])
	c2Parents, _ := object.BindReader(c2Obj, objs).(object.Commit).Parents(ctx)
	if len(c2Parents) != 1 || c2Parents[0].ID() != chkRes.Marks[1] {
		t.Fatalf("expected c2 parent = :1 (%s), got %+v", chkRes.Marks[1], c2Parents)
	}

	// 4. Bare "progress" without space and top-level `ls "path"` without dataref must fail; constructed subtrees count against Bounds.MaxObjects.
	for _, bad := range []string{
		"progress\n",
		"commit refs/heads/x\ncommitter A <a@b> 1700000040 +0000\ndata 2\nx\nM 100644 inline f.txt\ndata 1\nx\n\nls \"f.txt\"\n",
	} {
		bOpts := fastimport.DefaultImportOptions()
		bOpts.Format = object.SHA1
		bOpts.Objects = objs
		bOpts.Persister = objs
		bOpts.ReplyWriter = &replies
		bOpts.Input = strings.NewReader(bad)
		if _, err := fastimport.Import(ctx, bOpts); !errors.Is(err, fastimport.ErrInvalidImportStream) {
			t.Fatalf("expected invalid stream for %q, got %v", bad, err)
		}
	}

	maxObjOpts := fastimport.DefaultImportOptions()
	maxObjOpts.Format = object.SHA1
	maxObjOpts.Objects = newTestMemObjectStore(object.SHA1)
	maxObjOpts.Persister = maxObjOpts.Objects.(*testMemObjectStore)
	maxObjOpts.Bounds.MaxObjects = 3 // 1 blob + 3 trees (root, a, b) + 1 commit = 5 > 3
	maxObjOpts.Input = strings.NewReader("commit refs/heads/t\ncommitter A <a@b> 1700000050 +0000\ndata 2\nt\nM 100644 inline a/b/c.txt\ndata 1\nx\n\n")
	if _, err := fastimport.Import(ctx, maxObjOpts); !errors.Is(err, fastimport.ErrInvalidImportStream) {
		t.Fatalf("expected subtree construction to enforce Bounds.MaxObjects, got %v", err)
	}

	// 5. Decorated Objects/Persister/Refs/Updater implementing AnyUnwrapper/DecoratorUnwrapper infer SHA-256 format, detect mismatch, and unwrap Checker!
	sha256Store := newTestMemObjectStore(object.SHA256)
	sha256Refs := newTestMemRefStore(object.SHA256)
	checkerHits := 0
	decReader := unwrappedFastImportReader{
		inner:   sha256Store,
		onCheck: func() { checkerHits++ },
	}
	decImp := fastimport.DefaultImportOptions()
	decImp.Objects = decReader
	decImp.Persister = unwrappedFastImportPersister{inner: sha256Store}
	decImp.Refs = unwrappedFastImportRefs{inner: sha256Refs}
	decImp.Updater = unwrappedFastImportUpdater{inner: sha256Refs}
	decImp.Input = strings.NewReader("blob\nmark :1\ndata 4\ns256\ncommit refs/heads/main\ncommitter A <a@b> 1700000060 +0000\ndata 2\nc\nM 100644 :1 f.txt\n\n")
	decImpRes, err := fastimport.Import(ctx, decImp)
	if err != nil || decImpRes.Marks[1].Format() != object.SHA256 {
		t.Fatalf("Import with decorated SHA-256 stores = (%+v, %v), want SHA-256 mark", decImpRes, err)
	}
	// Trigger importStagingBase.Has (`object.UnwrapAs[object.Checker]`) via `M 100644 <oid> g.txt` against base store!
	decImp2 := decImp
	decImp2.Input = strings.NewReader("commit refs/heads/main\ncommitter A <a@b> 1700000061 +0000\ndata 3\nc2\nfrom " + decImpRes.ReferenceOutcomes[0].NewID.String() + "\nM 100644 " + decImpRes.Marks[1].String() + " g.txt\n\n")
	if _, err := fastimport.Import(ctx, decImp2); err != nil {
		t.Fatalf("Import referencing existing blob in decorated Objects: %v", err)
	}
	if checkerHits == 0 {
		t.Fatal("expected importStagingBase.Has to unwrap object.Checker on decorated Objects")
	}
	misRefsImp := decImp
	misRefsImp.Refs = unwrappedFastImportRefs{inner: newTestMemRefStore(object.SHA1)}
	misRefsImp.Input = strings.NewReader("")
	if _, err := fastimport.Import(ctx, misRefsImp); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch on decorated Refs, got %v", err)
	}
	misUpdImp := decImp
	misUpdImp.Updater = unwrappedFastImportUpdater{inner: newTestMemRefStore(object.SHA1)}
	misUpdImp.Input = strings.NewReader("")
	if _, err := fastimport.Import(ctx, misUpdImp); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch on decorated Updater, got %v", err)
	}
}

type checkerInterceptStore struct {
	*testMemObjectStore
	onCheck func()
}

func (c checkerInterceptStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if c.onCheck != nil {
		c.onCheck()
	}
	return c.testMemObjectStore.Has(ctx, id)
}

type unwrappedFastImportReader struct {
	inner   object.Reader
	onCheck func()
}

func (r unwrappedFastImportReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.inner.Object(ctx, id)
}

func (r unwrappedFastImportReader) UnwrapDecorator() any {
	if ts, ok := r.inner.(*testMemObjectStore); ok && r.onCheck != nil {
		return checkerInterceptStore{testMemObjectStore: ts, onCheck: r.onCheck}
	}
	return r.inner
}

type unwrappedFastImportPersister struct {
	inner object.Persister
}

func (p unwrappedFastImportPersister) Persist(ctx context.Context, objs ...object.Object) error {
	return p.inner.Persist(ctx, objs...)
}

func (p unwrappedFastImportPersister) UnwrapDecorator() any { return p.inner }

type unwrappedFastImportRefs struct {
	inner reference.Reader
}

func (r unwrappedFastImportRefs) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return r.inner.Lookup(ctx, name)
}

func (r unwrappedFastImportRefs) UnwrapDecorator() any { return r.inner }

type unwrappedFastImportUpdater struct {
	inner reference.Updater
}

func (u unwrappedFastImportUpdater) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return u.inner.Update(ctx, batch)
}

func (u unwrappedFastImportUpdater) UnwrapDecorator() any { return u.inner }

type memRandomAccessBuf struct {
	buf []byte
}

func (m *memRandomAccessBuf) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if off >= int64(len(m.buf)) {
		return 0, io.EOF
	}
	n := copy(p, m.buf[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (m *memRandomAccessBuf) WriteAt(p []byte, off int64) (int, error) {
	end := int(off) + len(p)
	if end > len(m.buf) {
		grown := make([]byte, end)
		copy(grown, m.buf)
		m.buf = grown
	}
	return copy(m.buf[off:], p), nil
}

func (m *memRandomAccessBuf) Truncate(size int64) error {
	if size < int64(len(m.buf)) {
		m.buf = m.buf[:size]
	} else if size > int64(len(m.buf)) {
		grown := make([]byte, size)
		copy(grown, m.buf)
		m.buf = grown
	}
	return nil
}

type streamPubRecorder struct {
	dst         *testMemObjectStore
	streamCalls int
	packSizes   []int
}

func (r *streamPubRecorder) Format() object.Format { return r.dst.Format() }

func (r *streamPubRecorder) PublishPack(ctx context.Context, packBytes []byte, idxEntries []pack.IndexEntry, packChecksum object.ID, opts pack.PublishOptions) (string, error) {
	return r.PublishPackStream(ctx, bytes.NewReader(packBytes), idxEntries, packChecksum, opts)
}

func (r *streamPubRecorder) PublishPackStream(ctx context.Context, rd io.Reader, _ []pack.IndexEntry, packChecksum object.ID, _ pack.PublishOptions) (string, error) {
	raw, err := io.ReadAll(rd)
	if err != nil {
		return "", err
	}
	if _, err := pack.Ingest(ctx, r.dst.Format(), bytes.NewReader(raw), pack.IngestOptions{
		Store:               r.dst,
		MaxInputBytes:       16 << 20,
		MaxWholeObjectBytes: 16 << 20,
		MaxDeltaResultBytes: 16 << 20,
		MaxDeltaChainDepth:  50,
		MaxWorkspaceBytes:   16 << 20,
	}); err != nil {
		return "", err
	}
	r.streamCalls++
	r.packSizes = append(r.packSizes, len(raw))
	return "pack-" + packChecksum.String(), nil
}

func TestImportSlotIdentityCheckedOutAndStreamingPackPromotion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Namespaced SlotIdentity checked-out branch protection:
	//    Root `refs/heads/main` checked out in main worktree MUST NOT falsely block
	//    importing `refs/heads/main` into `namespace.Wrap(refs, "ns1")`, whereas
	//    checking out `refs/namespaces/ns1/refs/heads/main` MUST block with both
	//    `fastimport.ErrCheckedOutBranch` and `repository.ErrCheckedOutBranch`.
	baseRefs := newTestMemRefStore(object.SHA1)
	nsPfx, err := namespace.NewPrefix("refs/namespaces/ns1")
	if err != nil {
		t.Fatal(err)
	}
	nsRefs := namespace.Wrap(baseRefs, nsPfx)
	_, _ = baseRefs.Update(ctx, reference.Batch{Updates: []reference.Update{
		{Name: reference.RawName("HEAD"), New: reference.SetSymbolic(reference.MustNewName("refs/heads/main"))},
		{Name: reference.RawName("WT_NS_HEAD"), New: reference.SetSymbolic(reference.MustNewName("refs/namespaces/ns1/refs/heads/main"))},
	}})

	simpleCommit := "commit refs/heads/main\ncommitter A <a@b> 1700000000 +0000\ndata 3\nhi\n\n"
	nsObjs := newTestMemObjectStore(object.SHA1)
	nsImp := fastimport.DefaultImportOptions()
	nsImp.Format = object.SHA1
	nsImp.Objects = nsObjs
	nsImp.Persister = nsObjs
	nsImp.Refs = nsRefs
	nsImp.Updater = nsRefs
	nsImp.Worktrees = reference.CheckedOutWorktreeSourceFunc(func(context.Context) ([]reference.CheckedOutWorktree, error) {
		return []reference.CheckedOutWorktree{{
			ID:         "main",
			Path:       "/repo",
			HeadRef:    reference.RawName("HEAD"),
			References: baseRefs,
		}}, nil
	})
	nsImp.Input = strings.NewReader(simpleCommit)
	if _, err := fastimport.Import(ctx, nsImp); err != nil {
		t.Fatalf("root checked-out refs/heads/main falsely blocked namespaced import: %v", err)
	}

	nsImpBlocked := nsImp
	nsImpBlocked.Force = true
	nsImpBlocked.Worktrees = reference.CheckedOutWorktreeSourceFunc(func(context.Context) ([]reference.CheckedOutWorktree, error) {
		return []reference.CheckedOutWorktree{{
			ID:         "wt-ns",
			Path:       "/repo-ns",
			HeadRef:    reference.RawName("WT_NS_HEAD"),
			References: baseRefs,
		}}, nil
	})
	nsImpBlocked.Input = strings.NewReader(simpleCommit)
	_, blockedErr := fastimport.Import(ctx, nsImpBlocked)
	if !errors.Is(blockedErr, fastimport.ErrCheckedOutBranch) || !errors.Is(blockedErr, repository.ErrCheckedOutBranch) {
		t.Fatalf("namespaced checked-out branch err = %v, want fastimport.ErrCheckedOutBranch & repository.ErrCheckedOutBranch", blockedErr)
	}

	// Updater-level checked-out rejection (e.g. repo.References()) also matches both sentinels!
	nsImpUpdaterBlocked := nsImp
	nsImpUpdaterBlocked.Force = true
	nsImpUpdaterBlocked.Worktrees = nil
	nsImpUpdaterBlocked.Updater = checkedOutRejectingUpdater{Updater: nsRefs}
	nsImpUpdaterBlocked.Input = strings.NewReader(simpleCommit)
	_, updBlockedErr := fastimport.Import(ctx, nsImpUpdaterBlocked)
	if !errors.Is(updBlockedErr, fastimport.ErrCheckedOutBranch) || !errors.Is(updBlockedErr, repository.ErrCheckedOutBranch) {
		t.Fatalf("Updater checked-out branch err = %v, want fastimport.ErrCheckedOutBranch & repository.ErrCheckedOutBranch", updBlockedErr)
	}
	var fiCO *fastimport.CheckedOutBranchError
	if !errors.As(updBlockedErr, &fiCO) || fiCO.Update.Name != reference.MustNewName("refs/heads/main") || fiCO.WorktreeID != "wt-ns" {
		t.Fatalf("Updater CheckedOutBranchError lost structured details: %+v", fiCO)
	}

	// Stream `option git signed-commits=sign-if-invalid` without `=<keyid>` preserves caller SignedCommitsKeyID!
	var sawKeyID string
	keyImp := fastimport.DefaultImportOptions()
	keyImp.Format = object.SHA1
	keyImp.Objects = newTestMemObjectStore(object.SHA1)
	keyImp.Persister = keyImp.Objects.(object.Persister)
	keyImp.SignedCommitsKeyID = "caller-default-key"
	keyImp.Verifier = signature.VerifierFunc(func(context.Context, []byte, []byte, signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{Valid: false}, nil
	})
	keyImp.KeyedSigners = fastimport.KeyedSignerResolverFunc(func(_ context.Context, keyID string) (signature.Signer, error) {
		sawKeyID = keyID
		return signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
			return []byte("-----BEGIN PGP SIGNATURE-----\n\nKEYED\n=1111\n-----END PGP SIGNATURE-----\n"), nil
		}), nil
	})
	fakeArmor := "-----BEGIN PGP SIGNATURE-----\n\niQEzBAABCAAdFiEE\n=abcd\n-----END PGP SIGNATURE-----\n"
	keyImp.Input = strings.NewReader(fmt.Sprintf(
		"option git signed-commits=sign-if-invalid\n"+
			"commit refs/heads/main\ncommitter A <a@b> 1700000000 +0000\ngpgsig sha1 openpgp\ndata %d\n%s\ndata 3\nhi\n\n",
		len(fakeArmor), fakeArmor,
	))
	if _, err := fastimport.Import(ctx, keyImp); err != nil || sawKeyID != "caller-default-key" {
		t.Fatalf("stream signed-commits without keyid clobbered caller SignedCommitsKeyID: saw=%q err=%v", sawKeyID, err)
	}

	// 2. PackTemp + PackStreamPublisher streams pack promotion without Persister, and MaxPackSize splits packs.
	pubDst := newTestMemObjectStore(object.SHA1)
	pubRec := &streamPubRecorder{dst: pubDst}
	packTemp := &memRandomAccessBuf{}
	streamImp := fastimport.DefaultImportOptions()
	streamImp.Format = object.SHA1
	streamImp.Objects = pubDst
	streamImp.PackPublisher = pubRec
	streamImp.PackTemp = packTemp
	streamImp.UnpackLimit = 0
	streamImp.Input = strings.NewReader(
		"blob\nmark :1\ndata 64\n" + strings.Repeat("a", 64) + "\n" +
			"commit refs/heads/main\ncommitter A <a@b> 1700000001 +0000\ndata 3\nc1\nM 100644 :1 a.txt\n\n",
	)
	streamRes, err := fastimport.Import(ctx, streamImp)
	if err != nil {
		t.Fatalf("streaming PackTemp Import failed: %v", err)
	}
	if pubRec.streamCalls != 1 {
		t.Fatalf("pubRec.streamCalls = %d, want 1", pubRec.streamCalls)
	}
	if has, _ := pubDst.Has(ctx, streamRes.Marks[1]); !has {
		t.Fatal("expected PackStreamPublisher destination to hold imported blob")
	}

	splitDst := newTestMemObjectStore(object.SHA1)
	splitRec := &streamPubRecorder{dst: splitDst}
	splitTemp := &memRandomAccessBuf{}
	splitImp := fastimport.DefaultImportOptions()
	splitImp.Format = object.SHA1
	splitImp.Objects = splitDst
	splitImp.PackPublisher = splitRec
	splitImp.PackTemp = splitTemp
	splitImp.UnpackLimit = 0
	splitImp.Tuning = opt.Of(fastimport.StreamTuning{MaxPackSize: 128})
	splitImp.Input = strings.NewReader(
		"blob\nmark :1\ndata 200\n" + strings.Repeat("x", 200) + "\n" +
			"blob\nmark :2\ndata 200\n" + strings.Repeat("y", 200) + "\n" +
			"commit refs/heads/main\ncommitter A <a@b> 1700000002 +0000\ndata 3\nc2\nM 100644 :1 x.txt\nM 100644 :2 y.txt\n\n",
	)
	if _, err := fastimport.Import(ctx, splitImp); err != nil {
		t.Fatalf("MaxPackSize split Import failed: %v", err)
	}
	if splitRec.streamCalls < 2 {
		t.Fatalf("expected MaxPackSize=128 to publish >=2 split packs, got %d", splitRec.streamCalls)
	}
	if len(splitTemp.buf) != 0 {
		t.Fatalf("expected splitTemp to be truncated to 0 after split publication, got %d", len(splitTemp.buf))
	}

	// PackTemp WriteAt failure must propagate directly (never swallowed into Persister or misreported as CapabilityUnavailable)!
	enospcErr := errors.New("simulated ENOSPC on PackTemp")
	failTempImp := streamImp
	failTempImp.PackTemp = failingRandomAccessBuf{err: enospcErr}
	failTempImp.Input = strings.NewReader(
		"blob\nmark :1\ndata 64\n" + strings.Repeat("z", 64) + "\n",
	)
	if _, err := fastimport.Import(ctx, failTempImp); !errors.Is(err, enospcErr) {
		t.Fatalf("PackTemp WriteAt failure = %v, want %v", err, enospcErr)
	}
}

type failingRandomAccessBuf struct {
	err error
}

func (f failingRandomAccessBuf) WriteAt([]byte, int64) (int, error) { return 0, f.err }
func (f failingRandomAccessBuf) ReadAt([]byte, int64) (int, error)  { return 0, f.err }
func (f failingRandomAccessBuf) Truncate(int64) error               { return nil }

type checkedOutRejectingUpdater struct {
	reference.Updater
}

func (u checkedOutRejectingUpdater) UnwrapStore() reference.Reader {
	if r, ok := u.Updater.(reference.Reader); ok {
		return r
	}
	return nil
}

func (u checkedOutRejectingUpdater) Update(_ context.Context, batch reference.Batch) (reference.BatchResult, error) {
	var upd reference.Update
	if len(batch.Updates) > 0 {
		upd = batch.Updates[0]
	}
	return reference.BatchResult{}, &repository.CheckedOutBranchError{
		Update:     upd,
		WorktreeID: "wt-ns",
		Reason:     "checked out in repository",
	}
}
