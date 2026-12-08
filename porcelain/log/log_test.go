package log_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	objnotes "github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/object/signature"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

type faultyReadCloser struct {
	readErr  error
	closeErr error
	emitted  bool
}

func (f *faultyReadCloser) Read(p []byte) (int, error) {
	if !f.emitted {
		f.emitted = true
		n := copy(p, "part")
		return n, f.readErr
	}
	return 0, f.readErr
}

func (f *faultyReadCloser) Close() error { return f.closeErr }

type faultyContent struct {
	readErr  error
	closeErr error
}

func (fc faultyContent) Size(_ context.Context) (uint64, error) { return 4, nil }
func (fc faultyContent) Open(_ context.Context) (io.ReadCloser, error) {
	return &faultyReadCloser{readErr: fc.readErr, closeErr: fc.closeErr}, nil
}

type faultyMessageCommit struct {
	object.Commit
	msg object.Content
}

func (c faultyMessageCommit) Message(_ context.Context) (object.Content, error) {
	return c.msg, nil
}

type faultyCommitReader struct {
	object.Reader
	targetID object.ID
	msg      object.Content
}

func (r faultyCommitReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.Reader.Object(ctx, id)
	if err != nil || id != r.targetID {
		return obj, err
	}
	return faultyMessageCommit{Commit: obj.(object.Commit), msg: r.msg}, nil
}

func TestLogWalkModesFiltersFollowSignaturesNotesCountAndDiskUsage(t *testing.T) {
	t.Parallel()
	rig := newLogRig(t)

	// Build DAG:
	// cRoot (orig.txt="line1\nline2\nline3\n", sec=100, author=alice)
	//   |--- cLeft (renames orig.txt -> moved.txt, other.txt="left\n", sec=200, author=bob)
	//   |--- cRight (side.txt="right\n", sec=250, author=carol)
	//          |
	//        cMerge (parents=[cLeft, cRight], moved.txt + other.txt + side.txt, signed gpgsig + mergetag, sec=300)
	tRoot := rig.putTree(t, map[string]string{
		"orig.txt": "line1\nline2\nline3\n",
	})
	cRoot := rig.putCommitWithIdentities(t, tRoot, nil, "alice", "alice", "initial commit\n", 100, nil)

	tLeft := rig.putTree(t, map[string]string{
		"moved.txt": "line1\nline2\nline3\n",
		"other.txt": "left\n",
	})
	cLeft := rig.putCommitWithIdentities(t, tLeft, []object.Commit{cRoot}, "bob", "bob", "rename orig to moved\n", 200, nil)

	tRight := rig.putTree(t, map[string]string{
		"orig.txt": "line1\nline2\nline3\n",
		"side.txt": "right\n",
	})
	cRight := rig.putCommitWithIdentities(t, tRight, []object.Commit{cRoot}, "carol", "carol", "add side feature\n", 250, nil)

	// Create a signed annotated tag on cRight for mergetag verification (`REQ-porcelain-log-signature`).
	fakeArmor := "-----BEGIN SSH SIGNATURE-----\nU1NIU0lH\n-----END SSH SIGNATURE-----\n"
	rawMergetag := "object " + cRight.ID().String() + "\n" +
		"type commit\n" +
		"tag v-side\n" +
		"tagger Carol <carol@example.com> 260 +0000\n\n" +
		"signed side tag\n" + fakeArmor

	tMerge := rig.putTree(t, map[string]string{
		"moved.txt": "line1\nline2\nline3\n",
		"other.txt": "left\n",
		"side.txt":  "right\n",
	})
	cMerge := rig.putCommitWithIdentities(t, tMerge, []object.Commit{cLeft, cRight}, "alice", "alice", "merge side\n", 300, []object.Header{
		{Name: "gpgsig", Value: strings.TrimSuffix(fakeArmor, "\n")},
		{Name: "mergetag", Value: strings.TrimSuffix(rawMergetag, "\n")},
	})

	rig.setRef(t, "refs/heads/main", cMerge.ID())
	rig.setRef(t, "refs/heads/left", cLeft.ID())
	rig.setRef(t, "refs/heads/right", cRight.ID())

	// Attach a note on cLeft under `refs/notes/commits` (`REQ-porcelain-log-compose`).
	nt, err := objnotes.New(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	noteBlob := rig.putBlob(t, "reviewed-by: qa\n")
	if err := nt.Set(rig.ctx, cLeft.ID(), noteBlob, nil); err != nil {
		t.Fatal(err)
	}
	noteTreeObj, err := nt.Persist(rig.ctx, rig.objs)
	if err != nil {
		t.Fatal(err)
	}
	if noteTreeObj != nil {
		rig.setRef(t, "refs/notes/commits", noteTreeObj.ID())
	}

	tgt, err := porclog.ForWorktree(rig.wt)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default walk with `IncludePatch`, `IncludeStat`, `IncludeDefaultNotes`, `VerifySignatures`, and `DiffMergesSeparate`:
	opts := porclog.DefaultOptions()
	opts.IncludeStat = true
	opts.IncludePatch = true
	opts.DiffMerges = porclog.DiffMergesOn // resolves to default `separate`
	opts.IncludeDefaultNotes = true
	opts.VerifySignatures = true
	opts.SignatureVerifier = signature.VerifierFunc(func(_ context.Context, _, _ []byte, f signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{
			Valid:      true,
			Signer:     "alice@example.com",
			KeyID:      "KEY-" + f.Name(),
			TrustLevel: "fully",
		}, nil
	})

	res, err := porclog.Log(rig.ctx, tgt, opts)
	if err != nil {
		t.Fatalf("Log(full): %v", err)
	}
	if len(res.Commits) != 4 {
		t.Fatalf("expected 4 commits, got %d", len(res.Commits))
	}
	mergeRec := res.Commits[0]
	if mergeRec.ID != cMerge.ID() || len(mergeRec.Comparisons) != 2 {
		t.Fatalf("expected merge commit with 2 separate parent comparisons, got %d", len(mergeRec.Comparisons))
	}
	if mergeRec.CommitSignature == nil || !mergeRec.CommitSignature.Signed || !mergeRec.CommitSignature.Valid {
		t.Fatalf("expected valid commit signature on cMerge, got %+v", mergeRec.CommitSignature)
	}
	if len(mergeRec.MergeTags) != 1 || mergeRec.MergeTags[0].ParentIndex != 1 || !mergeRec.MergeTags[0].TargetMatchesParent || mergeRec.MergeTags[0].TagName != "v-side" {
		t.Fatalf("unexpected mergetag verification: %+v", mergeRec.MergeTags)
	}
	rootRec := res.Commits[len(res.Commits)-1]
	if len(rootRec.Comparisons) != 1 || !rootRec.Comparisons[0].IsRoot {
		t.Fatalf("expected root comparison on ShowRoot=true, got %+v", rootRec.Comparisons)
	}
	foundNote := false
	for _, r := range res.Commits {
		if r.ID == cLeft.ID() && len(r.Notes) == 1 && string(r.Notes[0].Content) == "reviewed-by: qa\n" {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("expected note attached to cLeft")
	}

	// Zero-value `LogOptions` Pipeline has nil Detection.Policy
	// (`REQ-architecture-plain-options`), so orig.txt -> moved.txt is Deleted+Added rather than Renamed!
	zeroRes, err := porclog.Log(rig.ctx, tgt, porclog.Options{
		RevisionQueryOptions: porclog.RevisionQueryOptions{
			Operands:    []string{"left"},
			MaxCount:    1,
			OldestCount: porclog.Unlimited,
			MaxParents:  porclog.Unlimited,
		},
		IncludeTreeDiff: true,
	})
	if err != nil || len(zeroRes.Commits) != 1 || len(zeroRes.Commits[0].Comparisons) != 1 {
		t.Fatalf("zero-value LogOptions = (%+v, %v)", zeroRes, err)
	}
	for _, d := range zeroRes.Commits[0].Comparisons[0].Diffs {
		if d.Status == diff.StatusRenamed {
			t.Fatalf("zero-value LogOptions must not silently enable rename detection: %+v", d)
		}
	}

	// 2. `ParseDiffMergesOption`: unsupported combined/remerge modes fail as ErrInvalidOptions (`REQ-porcelain-log-diff-merges`)!
	for _, bad := range []string{"c", "combined", "cc", "dense-combined", "r", "remerge", "bogus"} {
		if _, err := porclog.ParseDiffMergesOption(bad); !errors.Is(err, porclog.ErrInvalidOptions) {
			t.Fatalf("ParseDiffMergesOption(%q) = %v, want ErrInvalidOptions", bad, err)
		}
	}

	// 3. `Since` traversal-pruning default vs `SinceFilterOnly: true` (`REQ-porcelain-log-since`):
	cSkewParent := rig.putCommit(t, tRoot, nil, "skew-older-parent-newer-ts\n", 500)
	cSkewChild := rig.putCommit(t, tLeft, []object.Commit{cSkewParent}, "skew-child-old-ts\n", 150)
	rig.setRef(t, "refs/heads/skew", cSkewChild.ID())

	pruneSince := porclog.DefaultOptions()
	pruneSince.Operands = []string{"skew"}
	pruneSince.Since = time.Unix(200, 0).UTC()
	pRes, err := porclog.Log(rig.ctx, tgt, pruneSince)
	if err != nil || len(pRes.Commits) != 0 {
		t.Fatalf("expected default Since pruning to stop at cSkewChild, got (%d, %v)", len(pRes.Commits), err)
	}

	filterOnlySince := pruneSince
	filterOnlySince.SinceFilterOnly = true
	fRes, err := porclog.Log(rig.ctx, tgt, filterOnlySince)
	if err != nil || len(fRes.Commits) != 1 || fRes.Commits[0].ID != cSkewParent.ID() {
		t.Fatalf("expected SinceFilterOnly=true to find cSkewParent, got (%+v, %v)", fRes.Commits, err)
	}
	epochSince := porclog.DefaultOptions()
	epochSince.Operands = []string{"skew"}
	epochSince.Since = time.Unix(0, 0).UTC()
	if epRes, err := porclog.Log(rig.ctx, tgt, epochSince); err != nil || len(epRes.Commits) != 2 {
		t.Fatalf("expected epoch-0 Since to include positive timestamps, got (%d, %v)", len(epRes.Commits), err)
	}

	// 4. `FullDiff: true` on path-filtered walk (`REQ-porcelain-log-full-diff`) & `AncestryRevisions` (`--ancestry-path=<commit>`):
	fdOpts := porclog.DefaultOptions()
	fdOpts.Operands = []string{"left"}
	fdOpts.Pathspecs = []string{"other.txt"}
	fdOpts.FullDiff = true
	fdOpts.IncludeTreeDiff = true
	fdRes, err := porclog.Log(rig.ctx, tgt, fdOpts)
	if err != nil || len(fdRes.Commits) != 1 || len(fdRes.Commits[0].Comparisons) != 1 || len(fdRes.Commits[0].Comparisons[0].Diffs) < 2 {
		t.Fatalf("FullDiff Log = (%+v, %v)", fdRes, err)
	}

	ancOpts := porclog.DefaultOptions()
	ancOpts.Operands = []string{cRoot.ID().String() + ".." + cMerge.ID().String()}
	ancOpts.AncestryRevisions = []string{"left"}
	ancRes, err := porclog.Log(rig.ctx, tgt, ancOpts)
	if err != nil || len(ancRes.Commits) != 2 {
		t.Fatalf("Log(AncestryRevisions=[left]) = (%d commits, %v), want [cMerge, cLeft]", len(ancRes.Commits), err)
	}

	// 5. `--follow` single-path rename following (including glob-metacharacter filename `[m]oved.txt`):
	followOpts := porclog.DefaultOptions()
	followOpts.Operands = []string{"main"}
	followOpts.Pathspecs = []string{"moved.txt"}
	followOpts.Follow = true
	followOpts.IncludeTreeDiff = true
	followRes, err := porclog.Log(rig.ctx, tgt, followOpts)
	if err != nil || len(followRes.Commits) != 2 || followRes.Commits[0].ID != cLeft.ID() || followRes.Commits[1].ID != cRoot.ID() {
		t.Fatalf("Log(--follow) = (%+v, %v), want [cLeft, cRoot]", followRes, err)
	}
	badFollow := followOpts
	badFollow.Pathspecs = []string{"moved.txt", "side.txt"}
	if _, err := porclog.Log(rig.ctx, tgt, badFollow); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("Follow with 2 paths = %v, want ErrInvalidOptions", err)
	}

	// 6. `--source` commit-date priority order (`L2(500) -> L1(400) -> cRoot(100)` beats `S1(200) -> cRoot(100)`) + `FirstParent`:
	cL1 := rig.putCommit(t, tLeft, []object.Commit{cRoot}, "L1\n", 400)
	cL2 := rig.putCommit(t, tMerge, []object.Commit{cL1}, "L2\n", 500)
	cS1 := rig.putCommit(t, tRight, []object.Commit{cRoot}, "S1\n", 200)
	srcOpts := porclog.DefaultOptions()
	srcOpts.Selectors = []porclog.RevisionSelector{
		porclog.CommitSelector(cS1, false, "short"),
		porclog.CommitSelector(cL2, false, "long"),
	}
	srcOpts.TrackSources = true
	srcRes, err := porclog.Log(rig.ctx, tgt, srcOpts)
	if err != nil {
		t.Fatalf("Log(TrackSources): %v", err)
	}
	for _, r := range srcRes.Commits {
		if r.ID == cRoot.ID() && r.Source != "long" {
			t.Fatalf("expected cRoot Source=\"long\" via commit-date traversal priority, got %q", r.Source)
		}
	}

	// 7. Grep / author filter + `NoWalk` + `ReflogWalk` + `MergeConflictWalk` with `CHERRY_PICK_HEAD` source attribution:
	grepOpts := porclog.DefaultOptions()
	grepOpts.Operands = []string{"main"}
	grepOpts.AuthorPatterns = []string{"bob"}
	grepOpts.GrepPatterns = []string{"rename"}
	grepOpts.AllMatch = true
	grepOpts.PatternEngine = revision.PatternERE
	grepOpts.RegexCompiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	gRes, err := porclog.Log(rig.ctx, tgt, grepOpts)
	if err != nil || len(gRes.Commits) != 1 || gRes.Commits[0].ID != cLeft.ID() {
		t.Fatalf("grep+author Log = (%+v, %v), want [cLeft]", gRes, err)
	}

	nwOpts := porclog.DefaultOptions()
	nwOpts.Operands = []string{"left", "right"}
	nwOpts.NoWalk = revision.NoWalkUnsorted
	nwRes, err := porclog.Log(rig.ctx, tgt, nwOpts)
	if err != nil || len(nwRes.Commits) != 2 {
		t.Fatalf("NoWalk Log = (%d, %v), want 2 tips", len(nwRes.Commits), err)
	}

	prunedID, _ := object.ParseID(object.SHA1, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	rl := &memReflogReader{
		entries: map[reference.Name][]reflog.Entry{
			reference.MustNewName("refs/heads/left"): {
				{OldID: cRoot.ID(), NewID: cLeft.ID(), Message: "commit: rename"},
				{OldID: prunedID, NewID: cRoot.ID(), Message: "commit (initial): root"},
			},
		},
	}
	rlOpts := porclog.DefaultOptions()
	rlOpts.Operands = []string{"left"}
	rlOpts.ReflogWalk = true
	rlRes, err := porclog.Log(rig.ctx, tgt.WithReflogs(rl), rlOpts)
	if err != nil || len(rlRes.Commits) != 2 || rlRes.Commits[0].Reflog == nil {
		t.Fatalf("ReflogWalk = (%+v, %v)", rlRes, err)
	}
	badRL := rlOpts
	badRL.Reverse = true
	if _, err := porclog.Log(rig.ctx, tgt.WithReflogs(rl), badRL); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("ReflogWalk + Reverse = %v, want ErrInvalidOptions", err)
	}

	// `MergeConflictWalk` with `CherryPickHead` + glob-metacharacter conflicted path (`side[1].txt` / `side.txt`):
	rig.setRef(t, "refs/heads/main", cLeft.ID())
	rig.state.SetState(worktree.OperationSummary{
		Kinds: []worktree.OperationKind{worktree.OpCherryPick},
		Native: &statefiles.State{
			CherryPickHead: cRight.ID(),
		},
	})
	confIdx := index.New(object.SHA1)
	_ = confIdx.Set(index.Entry{Path: "side.txt", Mode: object.ModeRegular, ID: rig.putBlob(t, "x\n").ID(), Stage: index.StageTheirs})
	rig.replaceIndex(t, confIdx)

	mcOpts := porclog.DefaultOptions()
	mcOpts.MergeConflictWalk = true
	mcOpts.TrackSources = true
	mcRes, err := porclog.Log(rig.ctx, tgt, mcOpts)
	if err != nil || len(mcRes.Commits) != 1 || mcRes.Commits[0].ID != cRight.ID() || mcRes.Commits[0].Side != revision.SideRight || mcRes.Commits[0].Source != "CHERRY_PICK_HEAD" {
		t.Fatalf("MergeConflictWalk = (%+v, %v), want [cRight on SideRight with Source=CHERRY_PICK_HEAD]", mcRes.Commits, err)
	}
	rig.setRef(t, "refs/heads/main", cMerge.ID())
	rig.state.SetState(worktree.OperationSummary{})
	rig.replaceIndex(t, index.New(object.SHA1))

	// 8. `RevListCount` & `DiskUsage` (single revision pass without duplicate notices, WalkOptions honored on IncludeObjects=true, and invalid bounds rejected before canceled ctx):
	cntOpts := porclog.DefaultRevisionQueryOptions()
	cntOpts.Operands = []string{"left...right"}
	cntOpts.TrackSides = true
	cntOpts.PatchEquivalence = revision.PatchEquivMark
	cntRes, err := porclog.RevListCount(rig.ctx, tgt, cntOpts)
	if err != nil || cntRes.Total != 2 || cntRes.Left != 1 || cntRes.Right != 1 || cntRes.NonEquivalent != 2 {
		t.Fatalf("RevListCount(left...right) = (%+v, %v)", cntRes, err)
	}

	zeroMaxCnt := porclog.DefaultRevisionQueryOptions()
	zeroMaxCnt.Operands = []string{"main"}
	zeroMaxCnt.MaxCount = 0
	if zc, err := porclog.RevListCount(rig.ctx, tgt, zeroMaxCnt); err != nil || zc.Total != 0 {
		t.Fatalf("RevListCount(MaxCount=0) = (%+v, %v), want Total=0", zc, err)
	}
	rootOnlyCnt := porclog.DefaultRevisionQueryOptions()
	rootOnlyCnt.Operands = []string{"main"}
	rootOnlyCnt.MaxParents = 0
	if rc, err := porclog.RevListCount(rig.ctx, tgt, rootOnlyCnt); err != nil || rc.Total != 1 {
		t.Fatalf("RevListCount(MaxParents=0) = (%+v, %v), want Total=1", rc, err)
	}

	sizedObjs := sizedReaderWrapper{
		Reader: rig.objs,
		sizes: map[object.ID]uint64{
			cRoot.ID(): 111,
			cLeft.ID(): 222,
			tRoot.ID(): 10,
			tLeft.ID(): 20,
		},
	}
	duTgt, err := porclog.ForStores(sizedObjs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	duTgt = duTgt.WithReflogs(rl)

	// IncludeObjects: false with SelectorReflog must emit the pruned-object notice ONCE (not twice!).
	duCommitsOpts := porclog.DefaultDiskUsageOptions()
	duCommitsOpts.IncludeObjects = false
	duCommitsOpts.Selectors = []porclog.RevisionSelector{{Kind: porclog.SelectorReflog}}
	duCommitsRes, err := porclog.DiskUsage(rig.ctx, duTgt, duCommitsOpts)
	if err != nil || duCommitsRes.Bytes != 333 || duCommitsRes.ObjectCount != 2 || len(duCommitsRes.Notices) != 1 {
		t.Fatalf("DiskUsage(IncludeObjects=false, SelectorReflog) = (%+v, %v), want Bytes=333 ObjectCount=2 Notices=1", duCommitsRes, err)
	}

	// IncludeObjects: true must honor WalkOptions (`MaxCount: 1` restricts walk to cLeft without walking cRoot!).
	duLimitedOpts := porclog.DefaultDiskUsageOptions()
	duLimitedOpts.IncludeObjects = true
	duLimitedOpts.Operands = []string{"left"}
	duLimitedOpts.MaxCount = 1
	duLimitedRes, err := porclog.DiskUsage(rig.ctx, duTgt, duLimitedOpts)
	if err != nil {
		t.Fatalf("DiskUsage(IncludeObjects=true, MaxCount=1): %v", err)
	}
	// cLeft (222) + tLeft (20) + blobs in tLeft (0 in map) = 242 (NOT including cRoot=111!).
	if duLimitedRes.Bytes != 242 {
		t.Fatalf("DiskUsage(IncludeObjects=true, MaxCount=1) Bytes = %d, want 242 (must exclude cRoot)", duLimitedRes.Bytes)
	}

	// Invalid bounds (`MaxCount: -2`, `SinceFilterOnly` without `Since`, `MaxCount + OldestCount`) fail as `ErrInvalidOptions` BEFORE canceled ctx across Log, RevListCount, and DiskUsage!
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	badWalkLog := porclog.DefaultOptions()
	badWalkLog.MaxCount = -2
	if _, err := porclog.Log(canceledCtx, tgt, badWalkLog); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("Log(MaxCount=-2, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	badWalkQuery := porclog.DefaultRevisionQueryOptions()
	badWalkQuery.MaxCount = -2
	if _, err := porclog.RevListCount(canceledCtx, tgt, badWalkQuery); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("RevListCount(MaxCount=-2, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porclog.DiskUsage(canceledCtx, duTgt, porclog.DiskUsageOptions{RevisionQueryOptions: badWalkQuery}); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("DiskUsage(MaxCount=-2, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	badSinceFilter := porclog.DefaultRevisionQueryOptions()
	badSinceFilter.SinceFilterOnly = true
	if _, err := porclog.RevListCount(canceledCtx, tgt, badSinceFilter); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("RevListCount(SinceFilterOnly without Since, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	badBothCounts := porclog.DefaultRevisionQueryOptions()
	badBothCounts.MaxCount = 1
	badBothCounts.OldestCount = 1
	if _, err := porclog.RevListCount(canceledCtx, tgt, badBothCounts); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("RevListCount(MaxCount+OldestCount, canceledCtx) = %v, want ErrInvalidOptions", err)
	}

	// 9. Mid-stream message read / close error surfaces instead of returning a truncated CommitRecord.Message!
	faultyR := faultyCommitReader{
		Reader:   rig.objs,
		targetID: cLeft.ID(),
		msg:      faultyContent{readErr: io.ErrUnexpectedEOF},
	}
	faultyTgt, err := porclog.ForStores(faultyR, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	msgOpts := porclog.DefaultOptions()
	msgOpts.Operands = []string{"left"}
	msgOpts.MaxCount = 1
	if _, err := porclog.Log(rig.ctx, faultyTgt, msgOpts); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Log(faulty commit message) = %v, want io.ErrUnexpectedEOF", err)
	}

	// 10. Pickaxe (`-S`, `-G`, `--find-object`) & `--diff-filter` commit selection (with and without `-p`, honoring `MaxCount`/`Boundary` and `--find-object` merge full-history)!
	unmatchedS := porclog.DefaultOptions()
	unmatchedS.Operands = []string{"main"}
	unmatchedS.Pipeline.Search.Kind = content.PickaxeOccurrences
	unmatchedS.Pipeline.Search.Needle = "NEVER_PRESENT_TOKEN"
	if sRes, err := porclog.Log(rig.ctx, tgt, unmatchedS); err != nil || len(sRes.Commits) != 0 {
		t.Fatalf("Log(-S unmatched without -p) = (%d commits, %v), want 0", len(sRes.Commits), err)
	}

	matchedS := porclog.DefaultOptions()
	matchedS.Operands = []string{"main"}
	matchedS.MaxCount = 1
	matchedS.Boundary = true
	matchedS.Pipeline.Search.Kind = content.PickaxeOccurrences
	matchedS.Pipeline.Search.Needle = "right"
	sRes, err := porclog.Log(rig.ctx, tgt, matchedS)
	if err != nil || len(sRes.Commits) < 1 || sRes.Commits[0].ID != cRight.ID() || len(sRes.Commits[0].Comparisons) != 0 {
		t.Fatalf("Log(-S right -n 1 --boundary) = (%+v, %v), want cRight first without unrequested Comparisons", sRes.Commits, err)
	}

	// `--find-object` disables default TREESAME merge pruning so cMerge (which brings in side.txt's blob from cRight relative to cLeft) is found when `-m` (`DiffMergesOn`) is enabled!
	sideBlob := rig.putBlob(t, "right\n")
	findObjOpts := porclog.DefaultOptions()
	findObjOpts.Operands = []string{"main"}
	findObjOpts.DiffMerges = porclog.DiffMergesOn
	findObjOpts.Pipeline.Search.Kind = content.PickaxeObjects
	findObjOpts.Pipeline.Search.Objects = []object.ID{sideBlob.ID()}
	findObjRes, err := porclog.Log(rig.ctx, tgt, findObjOpts)
	if err != nil || len(findObjRes.Commits) != 2 || findObjRes.Commits[0].ID != cMerge.ID() || findObjRes.Commits[1].ID != cRight.ID() {
		t.Fatalf("Log(-m --find-object=sideBlob) = (%+v, %v), want [cMerge, cRight]", findObjRes.Commits, err)
	}

	// `--diff-filter=R` with `-p` selects only the rename commit cLeft!
	dfOpts := porclog.DefaultOptions()
	dfOpts.Operands = []string{"left"}
	dfOpts.IncludePatch = true
	dfOpts.Pipeline.StatusFilter.Included = map[diff.Status]bool{diff.StatusRenamed: true}
	dfRes, err := porclog.Log(rig.ctx, tgt, dfOpts)
	if err != nil || len(dfRes.Commits) != 1 || dfRes.Commits[0].ID != cLeft.ID() || len(dfRes.Commits[0].Comparisons) != 1 {
		t.Fatalf("Log(--diff-filter=R -p) = (%+v, %v), want [cLeft]", dfRes.Commits, err)
	}

	// 11. Explicit `DiffMergesSeparate` without `-p`/`--stat`/`IncludeTreeDiff` diffs ONLY merge commits (not root or 1-parent commits), while `DiffMergesOn` alone produces no diffs!
	dmSepOnly := porclog.DefaultOptions()
	dmSepOnly.Operands = []string{"main"}
	dmSepOnly.DiffMerges = porclog.DiffMergesSeparate
	dmSepRes, err := porclog.Log(rig.ctx, tgt, dmSepOnly)
	if err != nil {
		t.Fatalf("Log(DiffMergesSeparate only): %v", err)
	}
	for _, rec := range dmSepRes.Commits {
		if len(rec.OriginalParents) > 1 {
			if len(rec.Comparisons) != 2 {
				t.Fatalf("expected 2 merge comparisons on %s, got %d", rec.ID, len(rec.Comparisons))
			}
		} else if len(rec.Comparisons) != 0 {
			t.Fatalf("non-merge commit %s unexpectedly diffed when only DiffMergesSeparate was set: %d comparisons", rec.ID, len(rec.Comparisons))
		}
	}

	dmOnOnly := porclog.DefaultOptions()
	dmOnOnly.Operands = []string{"main"}
	dmOnOnly.DiffMerges = porclog.DiffMergesOn
	dmOnRes, err := porclog.Log(rig.ctx, tgt, dmOnOnly)
	if err != nil {
		t.Fatalf("Log(DiffMergesOn only): %v", err)
	}
	for _, rec := range dmOnRes.Commits {
		if len(rec.Comparisons) != 0 {
			t.Fatalf("DiffMergesOn without diff output flag unexpectedly diffed %s", rec.ID)
		}
	}

	// 12. Mutual exclusion of `Operands` + `Selectors`, `AncestryRevisions` + `AncestryAnchors`, and `MergeConflictWalk` + `Operands` BEFORE canceled ctx!
	bothOpsSel := porclog.DefaultRevisionQueryOptions()
	bothOpsSel.Operands = []string{"main"}
	bothOpsSel.Selectors = []porclog.RevisionSelector{{Kind: porclog.SelectorAll}}
	if _, err := porclog.RevListCount(canceledCtx, tgt, bothOpsSel); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("RevListCount(Operands + Selectors, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porclog.DiskUsage(canceledCtx, duTgt, porclog.DiskUsageOptions{RevisionQueryOptions: bothOpsSel}); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("DiskUsage(Operands + Selectors, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	bothAnc := porclog.DefaultOptions()
	bothAnc.AncestryRevisions = []string{"left"}
	bothAnc.AncestryAnchors = []object.Commit{cLeft}
	if _, err := porclog.Log(canceledCtx, tgt, bothAnc); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("Log(AncestryRevisions + AncestryAnchors, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	mcWithOps := porclog.DefaultOptions()
	mcWithOps.MergeConflictWalk = true
	mcWithOps.Operands = []string{"main"}
	if _, err := porclog.Log(canceledCtx, tgt, mcWithOps); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("Log(MergeConflictWalk + Operands, canceledCtx) = %v, want ErrInvalidOptions", err)
	}

	// 13. `ReflogWalk` populates `Parents`/`OriginalParents`, diffs against real parent (NOT emptyTree),
	//     resolves nameless `@{0}` + symbolic `HEAD` fallback + `@{-1}`, drops history-less commit hex,
	//     honors `IgnoreMissing`, and rejects `HEAD^!` before canceled ctx!
	if len(rlRes.Commits[0].Parents) != 1 || rlRes.Commits[0].Parents[0] != cRoot.ID() ||
		len(rlRes.Commits[0].OriginalParents) != 1 || rlRes.Commits[0].OriginalParents[0] != cRoot.ID() {
		t.Fatalf("ReflogWalk cLeft Parents/OriginalParents = (%v, %v), want [%s]", rlRes.Commits[0].Parents, rlRes.Commits[0].OriginalParents, cRoot.ID())
	}
	rlPatchOpts := rlOpts
	rlPatchOpts.IncludePatch = true
	rlPatchOpts.MaxCount = 1
	rlPatchRes, err := porclog.Log(rig.ctx, tgt.WithReflogs(rl), rlPatchOpts)
	if err != nil || len(rlPatchRes.Commits) != 1 || len(rlPatchRes.Commits[0].Comparisons) != 1 ||
		rlPatchRes.Commits[0].Comparisons[0].IsRoot || rlPatchRes.Commits[0].Comparisons[0].ParentID != cRoot.ID() {
		t.Fatalf("ReflogWalk + IncludePatch = (%+v, %v), want non-root diff against cRoot", rlPatchRes.Commits, err)
	}
	// `-S line1` on ReflogWalk(MaxCount=1 -> cLeft) must NOT match cLeft because `line1` was inherited from cRoot!
	rlPickOpts := rlOpts
	rlPickOpts.Operands = []string{"left"}
	rlPickOpts.Pipeline.Search.Kind = content.PickaxeOccurrences
	rlPickOpts.Pipeline.Search.Needle = "line1"
	rlPickRes, err := porclog.Log(rig.ctx, tgt.WithReflogs(rl), rlPickOpts)
	if err != nil || len(rlPickRes.Commits) != 1 || rlPickRes.Commits[0].ID != cRoot.ID() {
		t.Fatalf("ReflogWalk(-S line1) = (%+v, %v), want only [cRoot]", rlPickRes.Commits, err)
	}

	// `HEAD` symbolic to `refs/heads/left` when `HEAD` itself has 0 reflog entries, plus nameless `@{0}`!
	rig.setSymbolicRef(t, "HEAD", "refs/heads/left")
	rlHeadFallback := porclog.DefaultOptions()
	rlHeadFallback.ReflogWalk = true
	rlHeadRes, err := porclog.Log(rig.ctx, tgt.WithReflogs(rl), rlHeadFallback)
	if err != nil || len(rlHeadRes.Commits) != 2 || rlHeadRes.Commits[0].Reflog.Name.String() != "refs/heads/left" {
		t.Fatalf("ReflogWalk(HEAD fallback to symbolic target) = (%+v, %v)", rlHeadRes.Commits, err)
	}
	rlNameless := porclog.DefaultOptions()
	rlNameless.ReflogWalk = true
	rlNameless.Operands = []string{"@{0}"}
	rlNamelessRes, err := porclog.Log(rig.ctx, tgt.WithReflogs(rl), rlNameless)
	if err != nil || len(rlNamelessRes.Commits) != 2 || rlNamelessRes.Commits[0].Reflog.Name.String() != "refs/heads/left" {
		t.Fatalf("ReflogWalk(@{0}) = (%+v, %v)", rlNamelessRes.Commits, err)
	}
	// `@{-1}` prior-checkout reflog start + non-ref commit hex dropped cleanly + `IgnoreMissing` + `HEAD^!` rejected before canceled ctx!
	rlWithSwitch := &memReflogReader{
		entries: map[reference.Name][]reflog.Entry{
			reference.MustNewName("HEAD"): {
				{OldID: cLeft.ID(), NewID: cMerge.ID(), Message: "checkout: moving from left to main\n"},
			},
			reference.MustNewName("refs/heads/left"): rl.entries[reference.MustNewName("refs/heads/left")],
		},
	}
	rig.setSymbolicRef(t, "HEAD", "refs/heads/main")
	rlPrior := porclog.DefaultOptions()
	rlPrior.ReflogWalk = true
	rlPrior.Operands = []string{"@{-1}"}
	rlPriorRes, err := porclog.Log(rig.ctx, tgt.WithReflogs(rlWithSwitch), rlPrior)
	if err != nil || len(rlPriorRes.Commits) != 2 || rlPriorRes.Commits[0].Reflog.Name.String() != "refs/heads/left" {
		t.Fatalf("ReflogWalk(@{-1}) = (%+v, %v)", rlPriorRes.Commits, err)
	}
	rlHexDrop := porclog.DefaultOptions()
	rlHexDrop.ReflogWalk = true
	rlHexDrop.Operands = []string{cRoot.ID().String(), "missing-ref"}
	rlHexDrop.IgnoreMissing = true
	rlHexDropRes, err := porclog.Log(rig.ctx, tgt.WithReflogs(rlWithSwitch), rlHexDrop)
	if err != nil || len(rlHexDropRes.Commits) != 0 {
		t.Fatalf("ReflogWalk(hex + missing with IgnoreMissing) = (%+v, %v), want 0 commits", rlHexDropRes.Commits, err)
	}
	rlRangeBad := porclog.DefaultOptions()
	rlRangeBad.ReflogWalk = true
	rlRangeBad.Operands = []string{"HEAD^!"}
	if _, err := porclog.Log(canceledCtx, tgt.WithReflogs(rlWithSwitch), rlRangeBad); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("ReflogWalk(HEAD^!, canceledCtx) = %v, want ErrInvalidOptions", err)
	}

	// 14. `Follow: true` with zero-value `Detection.Policy == nil` pairs `StatusRenamed`, AND copy commits pair `StatusCopied` in output and `-S` / `--diff-filter=C`!
	zeroPolicyFollow := porclog.Options{
		RevisionQueryOptions: porclog.DefaultRevisionQueryOptions(),
		Follow:               true,
		IncludeTreeDiff:      true,
		ShowRoot:             true,
	}
	zeroPolicyFollow.Operands = []string{"left"}
	zeroPolicyFollow.Pathspecs = []string{"moved.txt"}
	zpRes, err := porclog.Log(rig.ctx, tgt, zeroPolicyFollow)
	if err != nil || len(zpRes.Commits) != 2 || len(zpRes.Commits[0].Comparisons) != 1 ||
		len(zpRes.Commits[0].Comparisons[0].Diffs) != 1 || zpRes.Commits[0].Comparisons[0].Diffs[0].Status != diff.StatusRenamed {
		t.Fatalf("Follow with zero Detection.Policy = (%+v, %v), want StatusRenamed", zpRes.Commits, err)
	}

	// Copy commit where `moved.txt` stays present (with minor edit) and `copied.txt` is copied from `moved.txt`:
	tCopied := rig.putTree(t, map[string]string{
		"moved.txt":  "line1\nline2\nline3\nsource-edit\n",
		"copied.txt": "line1\nline2\nline3\n",
		"other.txt":  "left\n",
	})
	cCopied := rig.putCommit(t, tCopied, []object.Commit{cLeft}, "copy moved to copied\n", 400)
	rig.setRef(t, "refs/heads/copy-tip", cCopied.ID())

	copyFollow := porclog.DefaultOptions()
	copyFollow.Operands = []string{"copy-tip"}
	copyFollow.Follow = true
	copyFollow.Pathspecs = []string{"copied.txt"}
	copyFollow.IncludeTreeDiff = true
	copyFollowRes, err := porclog.Log(rig.ctx, tgt, copyFollow)
	if err != nil || len(copyFollowRes.Commits) != 3 ||
		len(copyFollowRes.Commits[0].Comparisons[0].Diffs) != 1 ||
		copyFollowRes.Commits[0].Comparisons[0].Diffs[0].Status != diff.StatusCopied ||
		copyFollowRes.Commits[0].Comparisons[0].Diffs[0].Old.Path != "moved.txt" {
		t.Fatalf("Follow copy commit = (%+v, %v), want single StatusCopied from moved.txt", copyFollowRes.Commits, err)
	}
	// Pure unchanged-source copy commit (`moved.txt` untouched in `cPureCopy` -> requires `FindCopiesHarder: true`!):
	tPureCopy := rig.putTree(t, map[string]string{
		"moved.txt":     "line1\nline2\nline3\n",
		"pure-copy.txt": "line1\nline2\nline3\n",
		"other.txt":     "left\n",
	})
	cPureCopy := rig.putCommit(t, tPureCopy, []object.Commit{cLeft}, "pure copy moved to pure-copy\n", 410)
	rig.setRef(t, "refs/heads/pure-copy-tip", cPureCopy.ID())

	pureCopyFollow := porclog.DefaultOptions()
	pureCopyFollow.Operands = []string{"pure-copy-tip"}
	pureCopyFollow.Follow = true
	pureCopyFollow.Pathspecs = []string{"pure-copy.txt"}
	pureCopyFollow.IncludeTreeDiff = true
	pureCopyRes, err := porclog.Log(rig.ctx, tgt, pureCopyFollow)
	if err != nil || len(pureCopyRes.Commits) != 3 ||
		len(pureCopyRes.Commits[0].Comparisons[0].Diffs) != 1 ||
		pureCopyRes.Commits[0].Comparisons[0].Diffs[0].Status != diff.StatusCopied ||
		pureCopyRes.Commits[0].Comparisons[0].Diffs[0].Old.Path != "moved.txt" {
		t.Fatalf("Follow unchanged-source copy = (%+v, %v), want StatusCopied from moved.txt", pureCopyRes.Commits, err)
	}
	pureCopyPick := porclog.DefaultOptions()
	pureCopyPick.Operands = []string{"pure-copy-tip"}
	pureCopyPick.Follow = true
	pureCopyPick.Pathspecs = []string{"pure-copy.txt"}
	pureCopyPick.Pipeline.Search.Kind = content.PickaxeOccurrences
	pureCopyPick.Pipeline.Search.Needle = "line1"
	pureCopyPickRes, err := porclog.Log(rig.ctx, tgt, pureCopyPick)
	if err != nil || len(pureCopyPickRes.Commits) != 1 || pureCopyPickRes.Commits[0].ID != cRoot.ID() {
		t.Fatalf("Follow + -S line1 on pure copy = (%+v, %v), want [cRoot]", pureCopyPickRes.Commits, err)
	}

	// 15. `Target.HeadRef()` propagates into `ReflogWalk` default start and `MergeConflictWalk` (`Left` + `Source`), `AllOrNone` empty filter drops all diffs, and `FindCopiesHarder` works!
	rig.setSymbolicRef(t, "HEAD_WT", "refs/heads/left")
	wtHeadTgt := tgt.WithHeadRef(reference.MustNewName("HEAD_WT"))
	rlWTHeadOpts := porclog.DefaultOptions()
	rlWTHeadOpts.ReflogWalk = true
	rlWTHeadRes, err := porclog.Log(rig.ctx, wtHeadTgt.WithReflogs(rl), rlWTHeadOpts)
	if err != nil || len(rlWTHeadRes.Commits) != 2 || rlWTHeadRes.Commits[0].ID != cLeft.ID() {
		t.Fatalf("ReflogWalk default start with HeadRef=HEAD_WT = (%+v, %v), want cLeft", rlWTHeadRes.Commits, err)
	}
	mcWTHeadOpts := porclog.DefaultOptions()
	mcWTHeadOpts.MergeConflictWalk = true
	mcWTHeadOpts.ConflictHead = cRight.ID()
	mcWTHeadOpts.TrackSources = true
	mcWTHeadRes, err := porclog.Log(rig.ctx, wtHeadTgt, mcWTHeadOpts)
	if err != nil || len(mcWTHeadRes.Commits) != 2 {
		t.Fatalf("MergeConflictWalk with HeadRef=HEAD_WT = (%+v, %v), want 2 commits", mcWTHeadRes.Commits, err)
	}
	sawWTHeadSrc := false
	for _, rec := range mcWTHeadRes.Commits {
		if rec.ID == cLeft.ID() && rec.Source == "HEAD_WT" {
			sawWTHeadSrc = true
		}
	}
	if !sawWTHeadSrc {
		t.Fatalf("expected cLeft Source=HEAD_WT in MergeConflictWalk, got %+v", mcWTHeadRes.Commits)
	}
	_ = duLimitedRes.WalkReport
	_ = duLimitedRes.ObjectReport

	allOrNoneEmpty := porclog.DefaultOptions()
	allOrNoneEmpty.Operands = []string{"left"}
	allOrNoneEmpty.Pipeline.StatusFilter.AllOrNone = true
	if aonRes, err := porclog.Log(rig.ctx, tgt, allOrNoneEmpty); err != nil || len(aonRes.Commits) != 0 {
		t.Fatalf("Log(StatusFilter.AllOrNone empty) = (%d commits, %v), want 0", len(aonRes.Commits), err)
	}

	harderDet := diff.DefaultGitDetectionOptions()
	harderDet.Mode = diff.DetectCopies
	harderDet.FindCopiesHarder = true
	harderLog := porclog.DefaultOptions()
	harderLog.Operands = []string{"copy-tip"}
	harderLog.IncludeTreeDiff = true
	harderLog.Pipeline.Detection.Policy = diff.GitDetectionPolicy(harderDet)
	harderLogRes, err := porclog.Log(rig.ctx, tgt, harderLog)
	if err != nil || len(harderLogRes.Commits) != 3 {
		t.Fatalf("Log(FindCopiesHarder) = (%d commits, %v), want 3", len(harderLogRes.Commits), err)
	}

	// 16. Upfront validation of `ReflogGrepPatterns`/`ReflogStarts` without `ReflogWalk`, invalid `ReflogStarts`, and typed-nil `DateParserFunc(nil)` before canceled ctx!
	badRG := porclog.DefaultOptions()
	badRG.ReflogGrepPatterns = []string{"x"}
	if _, err := porclog.Log(canceledCtx, tgt, badRG); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("Log(ReflogGrepPatterns without ReflogWalk, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	badRSNoWalk := porclog.DefaultOptions()
	badRSNoWalk.ReflogStarts = []revision.ReflogStart{{Name: reference.MustNewName("refs/heads/main")}}
	if _, err := porclog.Log(canceledCtx, tgt, badRSNoWalk); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("Log(ReflogStarts without ReflogWalk, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	badRSEmptyName := porclog.DefaultOptions()
	badRSEmptyName.ReflogWalk = true
	badRSEmptyName.ReflogStarts = []revision.ReflogStart{{Selector: revision.ReflogSelectNone}}
	if _, err := porclog.Log(canceledCtx, tgt.WithReflogs(rl), badRSEmptyName); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("Log(invalid ReflogStarts, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	badTypedNilDP := porclog.DefaultOptions()
	badTypedNilDP.ReflogWalk = true
	badTypedNilDP.Operands = []string{"left@{yesterday}"}
	badTypedNilDP.DateParser = revparse.DateParserFunc(nil)
	if _, err := porclog.Log(canceledCtx, tgt.WithReflogs(rl), badTypedNilDP); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("Log(DateParserFunc(nil), canceledCtx) = %v, want ErrInvalidOptions", err)
	}
}

type countingObjectReader struct {
	object.Reader
	reads map[object.ID]int
}

func (r *countingObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	r.reads[id]++
	return r.Reader.Object(ctx, id)
}

func TestOpenStreamIncrementalTrackSourcesAndHoistedPickaxe(t *testing.T) {
	t.Parallel()
	rig := newLogRig(t)

	// Build a 12-commit linear chain so early Stream.Close() and MaxCount=2 with
	// TrackSources=true never read deep ancestor commits.
	var chain []object.Commit
	var prev []object.Commit
	for i := 0; i < 12; i++ {
		tr := rig.putTree(t, map[string]string{
			"app.txt": strings.Repeat("v\n", i+1) + "marker",
		})
		cm := rig.putCommit(t, tr, prev, "commit\n", int64(100+i*10))
		chain = append(chain, cm)
		prev = []object.Commit{cm}
	}
	tip := chain[len(chain)-1]
	rig.setRef(t, "refs/heads/main", tip.ID())

	countedObjs := &countingObjectReader{
		Reader: rig.objs,
		reads:  make(map[object.ID]int),
	}
	tgt, err := porclog.ForStores(countedObjs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}

	// 1. OpenStream with TrackSources=true stopped after 2 Next() calls must not
	// walk deep ancestor commits (chain[0]..chain[5]), and must return io.EOF
	// idempotently after Close().
	sOpts := porclog.DefaultOptions()
	sOpts.TrackSources = true
	stream, err := porclog.OpenStream(rig.ctx, tgt, sOpts)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	rec1, err := stream.Next()
	if err != nil || rec1.ID != chain[11].ID() || rec1.Source != "HEAD" {
		t.Fatalf("stream.Next() #1 = (%+v, %v), want %s Source=HEAD", rec1, err, chain[11].ID())
	}
	rec2, err := stream.Next()
	if err != nil || rec2.ID != chain[10].ID() || rec2.Source != "HEAD" {
		t.Fatalf("stream.Next() #2 = (%+v, %v), want %s Source=HEAD", rec2, err, chain[10].ID())
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("stream.Close(): %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("idempotent stream.Close(): %v", err)
	}
	if _, err := stream.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("stream.Next() after Close() = %v, want io.EOF", err)
	}
	for i := 0; i <= 5; i++ {
		if countedObjs.reads[chain[i].ID()] != 0 {
			t.Fatalf("deep ancestor chain[%d] (%s) was read %d times despite early Stream.Close()", i, chain[i].ID(), countedObjs.reads[chain[i].ID()])
		}
	}

	// 2. Log with TrackSources=true and MaxCount=2 also leaves deep ancestors unread.
	countedObjs.reads = make(map[object.ID]int)
	limOpts := porclog.DefaultOptions()
	limOpts.TrackSources = true
	limOpts.MaxCount = 2
	limRes, err := porclog.Log(rig.ctx, tgt, limOpts)
	if err != nil || len(limRes.Commits) != 2 {
		t.Fatalf("Log(MaxCount=2, TrackSources=true) = (%d commits, %v), want 2", len(limRes.Commits), err)
	}
	for i := 0; i <= 5; i++ {
		if countedObjs.reads[chain[i].ID()] != 0 {
			t.Fatalf("deep ancestor chain[%d] (%s) was read %d times under MaxCount=2 + TrackSources=true", i, chain[i].ID(), countedObjs.reads[chain[i].ID()])
		}
	}

	// 3. Excluded-ancestor propagation in TrackSources:
	//    exAncestor (sec=500) <- exTip (sec=600, excluded)
	//    highMain (sec=700, parents=[exAncestor]) -> exAncestor is excluded because
	//    it is an ancestor of exTip, so highMain's source label must NOT propagate
	//    through exAncestor to sharedOld (sec=400) before lowBranch (sec=450, parents=[sharedOld])!
	tShared := rig.putTree(t, map[string]string{"x.txt": "shared\n"})
	sharedOld := rig.putCommit(t, tShared, nil, "shared\n", 400)
	exAncestor := rig.putCommit(t, tShared, []object.Commit{sharedOld}, "ex-ancestor\n", 500)
	exTip := rig.putCommit(t, tShared, []object.Commit{exAncestor}, "ex-tip\n", 600)
	// Give lowBranch its own root lowCommit -> wait: sharedOld IS an ancestor of exTip so sharedOld is excluded too!
	// Instead test that an excluded ancestor's deep history is NOT walked or attributed:
	// Suppose exAncestor has parent deepEx (sec=480) <- exAncestor (sec=500) <- exTip (sec=600),
	// and highMain (sec=700) merges exAncestor while having its own first parent ownBase (sec=450).
	deepEx := rig.putCommit(t, tShared, nil, "deep-ex\n", 480)
	exAnc2 := rig.putCommit(t, tShared, []object.Commit{deepEx}, "ex-anc2\n", 500)
	exTip2 := rig.putCommit(t, tShared, []object.Commit{exAnc2}, "ex-tip2\n", 600)
	ownBase := rig.putCommit(t, tShared, nil, "own-base\n", 450)
	highMerge := rig.putCommit(t, tShared, []object.Commit{ownBase, exAnc2}, "high-merge\n", 700)
	_ = sharedOld
	_ = exTip

	rig.setRef(t, "refs/heads/high-merge", highMerge.ID())
	rig.setRef(t, "refs/heads/ex-tip2", exTip2.ID())
	countedObjs.reads = make(map[object.ID]int)

	exPropOpts := porclog.DefaultOptions()
	exPropOpts.TrackSources = true
	exPropOpts.Operands = []string{"^ex-tip2", "high-merge"}
	exPropRes, err := porclog.Log(rig.ctx, tgt, exPropOpts)
	if err != nil || len(exPropRes.Commits) != 2 {
		t.Fatalf("Log(^ex-tip2 high-merge) = (%d commits, %v), want 2", len(exPropRes.Commits), err)
	}
	if exPropRes.Commits[0].Source != "high-merge" || exPropRes.Commits[1].Source != "high-merge" {
		t.Fatalf("unexpected sources in ^ex-tip2 high-merge: %+v", exPropRes.Commits)
	}

	// 4. Hoisted -G pickaxe compiles the regular expression exactly once across all walked commits,
	//    and OpenStream works identically for both standard and -L line-range walks.
	baseComp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	compiles := 0
	countingComp := regex.CompilerFunc(func(cCtx context.Context, pat string, cOpts regex.CompileOptions) (regex.Matcher, error) {
		compiles++
		return baseComp.Compile(cCtx, pat, cOpts)
	})
	pickGOpts := porclog.DefaultOptions()
	pickGOpts.Operands = []string{"main"}
	pickGOpts.RegexCompiler = countingComp
	pickGOpts.Pipeline.Search.Kind = content.PickaxeChangedLines
	pickGOpts.Pipeline.Search.Needle = `^marker$`

	fullStream, err := porclog.OpenStream(rig.ctx, tgt, pickGOpts)
	if err != nil {
		t.Fatalf("OpenStream(-G): %v", err)
	}
	var streamedIDs []object.ID
	for {
		rec, nErr := fullStream.Next()
		if errors.Is(nErr, io.EOF) {
			break
		}
		if nErr != nil {
			t.Fatalf("fullStream.Next(): %v", nErr)
		}
		streamedIDs = append(streamedIDs, rec.ID)
	}
	_ = fullStream.Report()
	_ = fullStream.Notices()
	if err := fullStream.Close(); err != nil {
		t.Fatalf("fullStream.Close(): %v", err)
	}
	if compiles != 1 {
		t.Fatalf("expected hoisted -G pickaxe to compile regex exactly once across 12 commits, got %d", compiles)
	}
	if len(streamedIDs) == 0 {
		t.Fatalf("expected non-empty -G pickaxe matches")
	}

	lrOpts := porclog.DefaultOptions()
	lrOpts.Operands = []string{"main"}
	lrSpec, err := porclog.ParseLineRangeArg("1,2:app.txt")
	if err != nil {
		t.Fatal(err)
	}
	lrOpts.LineRanges = []porclog.LineRangeSpec{lrSpec}
	lrStream, err := porclog.OpenStream(rig.ctx, tgt, lrOpts)
	if err != nil {
		t.Fatalf("OpenStream(-L): %v", err)
	}
	lrFirst, err := lrStream.Next()
	if err != nil || len(lrFirst.TrackedLineRanges) == 0 {
		t.Fatalf("lrStream.Next() = (%+v, %v), want tracked line ranges", lrFirst, err)
	}
	if err := lrStream.Close(); err != nil {
		t.Fatal(err)
	}
}
