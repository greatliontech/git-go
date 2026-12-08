package merge_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTreesPrecedenceZeroWritesAndPersistSeam(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-analysis-entry",
		"REQ-merge-tree-effect-scope",
		"REQ-merge-tree-inputs",
		"REQ-merge-tree-source",
		"REQ-merge-tree-empty-base",
		"REQ-merge-tree-record-objects",
		"REQ-merge-tree-build",
		"REQ-merge-tree-compose-before-add",
		"REQ-merge-tree-no-publication",
		"REQ-merge-tree-side-state",
		"REQ-merge-tree-content",
		"REQ-merge-tree-rename-defaults",
		"REQ-merge-tree-guarantee",
		"REQ-merge-tree-input-check",
		"REQ-merge-tree-failed-adds",
		"REQ-merge-tree-outcomes",
		"REQ-merge-tree-read-errors",
		"REQ-merge-tree-live",
		"REQ-merge-tree-precedence",
		"REQ-merge-tree-cancel",
		"REQ-merge-tree-release",
	)

	ctx := context.Background()
	s1 := newMemObjStore(object.SHA1)
	s256 := newMemObjStore(object.SHA256)

	tBase := mustTreeFromFiles(ctx, s1, map[string]fileSpec{
		"untouched/deep/file.txt": regFile("untouched\n"),
		"shared.txt":              regFile("line1\nline2\nline3\n"),
	})
	tOurs := mustTreeFromFiles(ctx, s1, map[string]fileSpec{
		"untouched/deep/file.txt": regFile("untouched\n"),
		"shared.txt":              regFile("ours1\nline2\nline3\n"),
	})
	tTheirs := mustTreeFromFiles(ctx, s1, map[string]fileSpec{
		"untouched/deep/file.txt": regFile("untouched\n"),
		"shared.txt":              regFile("line1\nline2\ntheirs3\n"),
	})
	t256 := mustTreeFromFiles(ctx, s256, map[string]fileSpec{"x.txt": regFile("x\n")})

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Invalid option and format mismatch beat pre-cancelled context (REQ-merge-tree-precedence).
	badOpts := merge.DefaultTreeOptions()
	badOpts.SimilarityMinimum = -1
	if _, err := merge.Trees(cancelledCtx, s1, tBase, tOurs, tTheirs, badOpts); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("invalid option on cancelled ctx = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := merge.Trees(cancelledCtx, s1, tBase, tOurs, t256, merge.DefaultTreeOptions()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("format mismatch on cancelled ctx = %v, want ErrFormatMismatch", err)
	}
	if _, err := merge.Trees(cancelledCtx, s1, tBase, nil, tTheirs, merge.DefaultTreeOptions()); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("nil ours tree on cancelled ctx = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := merge.Trees(cancelledCtx, s1, tBase, tOurs, tTheirs, merge.DefaultTreeOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("valid inputs on cancelled ctx = %v, want context.Canceled", err)
	}

	// Delete the deep blob inside "untouched/deep" from s1 to prove trivial directory reuse
	// does NOT expand or read untouched subtrees when no renames exist!
	untouchedEntries, _ := tBase.Entries(ctx)
	var untouchedDirID object.ID
	for _, e := range untouchedEntries {
		if e.Name() == "untouched" {
			untouchedDirID = e.TargetID()
			sub, _ := e.Object()
			deepEntries, _ := sub.(object.Tree).Entries(ctx)
			deepSub, _ := deepEntries[0].Object()
			leafEntries, _ := deepSub.(object.Tree).Entries(ctx)
			s1.mu.Lock()
			delete(s1.objects, leafEntries[0].TargetID())
			s1.mu.Unlock()
		}
	}

	res, err := merge.Trees(ctx, s1, tBase, tOurs, tTheirs, merge.DefaultTreeOptions())
	if err != nil {
		t.Fatalf("Trees: %v", err)
	}
	if !res.Clean() {
		t.Fatalf("expected clean merge, got conflicts %+v", res.Conflicts)
	}
	if s1.writes() != 0 {
		t.Fatalf("Trees wrote %d objects to store, want 0 (REQ-merge-tree-no-write)", s1.writes())
	}

	resEntries, err := res.Tree.Entries(ctx)
	if err != nil {
		t.Fatalf("res.Tree.Entries: %v", err)
	}
	foundUntouched := false
	for _, e := range resEntries {
		if e.Name() == "untouched" && e.TargetID() == untouchedDirID {
			foundUntouched = true
		}
	}
	if !foundUntouched {
		t.Fatalf("expected reused untouched directory ID %s in result tree", untouchedDirID)
	}

	// Restore deleted blob and verify Persist writes the newly built root tree and merged blob
	// into a fresh object store so it can be read back completely!
	_ = mustTreeFromFiles(ctx, s1, map[string]fileSpec{"untouched/deep/file.txt": regFile("untouched\n")})
	dstStore := newMemObjStore(object.SHA1)
	if err := dstStore.Persist(ctx, res.Tree); err != nil {
		t.Fatalf("dstStore.Persist(res.Tree): %v", err)
	}
	persistedRoot, err := dstStore.Object(ctx, res.TreeID())
	if err != nil {
		t.Fatalf("dstStore.Object(root): %v", err)
	}
	flat, err := readTreeFlat(ctx, persistedRoot.(object.Tree))
	if err != nil {
		t.Fatalf("readTreeFlat(persistedRoot): %v", err)
	}
	if flat["shared.txt"].content != "ours1\nline2\ntheirs3\n" ||
		flat["untouched/deep/file.txt"].content != "untouched\n" {
		t.Fatalf("persisted flat tree = %+v", flat)
	}

	// Nil base acts as an empty tree without reading any base object (REQ-merge-tree-empty-base).
	nilBaseOurs := mustTreeFromFiles(ctx, s1, map[string]fileSpec{"left.txt": regFile("left\n")})
	nilBaseTheirs := mustTreeFromFiles(ctx, s1, map[string]fileSpec{"right.txt": regFile("right\n")})
	resNilBase, err := merge.Trees(ctx, s1, nil, nilBaseOurs, nilBaseTheirs, merge.DefaultTreeOptions())
	if err != nil || !resNilBase.Clean() {
		t.Fatalf("Trees(nil base) = (clean=%v, err=%v)", resNilBase.Clean(), err)
	}
	flatNilBase, _ := readTreeFlat(ctx, resNilBase.Tree)
	if flatNilBase["left.txt"].content != "left\n" || flatNilBase["right.txt"].content != "right\n" {
		t.Fatalf("Trees(nil base) flat = %+v", flatNilBase)
	}
}

func TestTreesRenamesDirectoryRenamesAndCache(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-clean",
		"REQ-merge-tree-modify-delete",
		"REQ-merge-tree-labels",
		"REQ-merge-tree-renames",
		"REQ-merge-tree-detection-policy",
		"REQ-merge-tree-no-renames",
		"REQ-merge-tree-limit",
		"REQ-merge-tree-rename-cases",
		"REQ-merge-tree-directory-votes",
		"REQ-merge-tree-directory-policy",
		"REQ-merge-tree-directory-native",
		"REQ-merge-tree-messages",
		"REQ-merge-tree-message-types",
		"REQ-merge-tree-conflict-kinds",
	)

	ctx := context.Background()
	s := newMemObjStore(object.SHA1)

	content := "alpha\nbeta\ngamma\ndelta\nepsilon\nzeta\neta\ntheta\n"

	// 1. 1-to-1 rename + content edit on the other side + RenameCache population.
	tBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"old.txt": regFile(content)})
	tOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"renamed.txt": regFile(content)})
	tTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"old.txt": regFile(content + "added\n")})

	cache := merge.NewRenameCache()
	opts := merge.DefaultTreeOptions()
	opts.RenameCache = cache
	res1to1, err := merge.Trees(ctx, s, tBase, tOurs, tTheirs, opts)
	if err != nil || !res1to1.Clean() {
		t.Fatalf("1to1 rename merge = (%+v, %v)", res1to1.Conflicts, err)
	}
	flat1to1, _ := readTreeFlat(ctx, res1to1.Tree)
	if _, hasOld := flat1to1["old.txt"]; hasOld || flat1to1["renamed.txt"].content != content+"added\n" {
		t.Fatalf("1to1 rename result = %+v", flat1to1)
	}
	// Second run with populated cache produces identical result.
	resCached, err := merge.Trees(ctx, s, tBase, tOurs, tTheirs, opts)
	if err != nil || resCached.TreeID() != res1to1.TreeID() {
		t.Fatalf("cached rename merge = (%s, %v), want %s", resCached.TreeID(), err, res1to1.TreeID())
	}

	// 2. 1-to-2 divergent rename -> NoticeConflictRenameRename.
	tTheirsRen := mustTreeFromFiles(ctx, s, map[string]fileSpec{"other.txt": regFile(content)})
	res1to2, err := merge.Trees(ctx, s, tBase, tOurs, tTheirsRen, merge.DefaultTreeOptions())
	if err != nil || res1to2.Clean() || !slices.ContainsFunc(res1to2.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeConflictRenameRename
	}) {
		t.Fatalf("1to2 rename = (conflicts=%+v, notices=%+v, err=%v), want NoticeConflictRenameRename", res1to2.Conflicts, res1to2.Notices, err)
	}

	// 3. 2-to-1 colliding rename (clean premerges collide at target.txt as ConflictAddAdd + NoticeConflictContents).
	contentB := "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"
	tBase2 := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"src1.txt": regFile(content),
		"src2.txt": regFile(contentB),
	})
	tOurs2 := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"target.txt": regFile(content),
		"src2.txt":   regFile(contentB + "ours-edit\n"),
	})
	tTheirs2 := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"src1.txt":   regFile(content + "theirs-edit\n"),
		"target.txt": regFile(contentB),
	})
	res2to1, err := merge.Trees(ctx, s, tBase2, tOurs2, tTheirs2, merge.DefaultTreeOptions())
	if err != nil || res2to1.Clean() || len(res2to1.Conflicts) != 1 ||
		res2to1.Conflicts[0].Kind != merge.ConflictAddAdd ||
		res2to1.Conflicts[0].RenameSourcePath == "" {
		t.Fatalf("2to1 rename = (conflicts=%+v, notices=%+v, err=%v)", res2to1.Conflicts, res2to1.Notices, err)
	}

	// 4. Rename/delete -> ConflictModifyDelete + NoticeConflictRenameDelete.
	tTheirsDel := mustTreeFromFiles(ctx, s, map[string]fileSpec{})
	resRenDel, err := merge.Trees(ctx, s, tBase, tOurs, tTheirsDel, merge.DefaultTreeOptions())
	if err != nil || resRenDel.Clean() || resRenDel.Conflicts[0].Kind != merge.ConflictModifyDelete || !slices.ContainsFunc(resRenDel.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeConflictRenameDelete
	}) {
		t.Fatalf("rename/delete = (conflicts=%+v, notices=%+v, err=%v)", resRenDel.Conflicts, resRenDel.Notices, err)
	}

	// 5. Conflicted rename premerge + add collision -> NoticeConflictRenameCollides!
	tOursRenMod := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"renamed.txt": regFile(content + "ours-divergent\n"),
	})
	tTheirsAdd := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"old.txt":     regFile(content + "theirs-divergent\n"),
		"renamed.txt": regFile("brand new unrelated file\n"),
	})
	resRenAdd, err := merge.Trees(ctx, s, tBase, tOursRenMod, tTheirsAdd, merge.DefaultTreeOptions())
	if err != nil || resRenAdd.Clean() || !slices.ContainsFunc(resRenAdd.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeConflictRenameCollides
	}) {
		t.Fatalf("rename/add = (conflicts=%+v, notices=%+v, err=%v), want NoticeConflictRenameCollides", resRenAdd.Conflicts, resRenAdd.Notices, err)
	}

	// 6. Directory rename policies: False, Conflict (default), and True.
	dirBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"olddir/f1.txt": regFile(content),
		"olddir/f2.txt": regFile(contentB),
	})
	dirOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"newdir/f1.txt": regFile(content),
		"newdir/f2.txt": regFile(contentB),
	})
	dirTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"olddir/f1.txt":  regFile(content),
		"olddir/f2.txt":  regFile(contentB),
		"olddir/new.txt": regFile("added in olddir\n"),
	})

	optsFalse := merge.DefaultTreeOptions()
	optsFalse.DirectoryRenames = merge.DirectoryRenamesFalse
	resDirFalse, err := merge.Trees(ctx, s, dirBase, dirOurs, dirTheirs, optsFalse)
	if err != nil || !resDirFalse.Clean() {
		t.Fatalf("DirectoryRenameFalse = (%+v, %v)", resDirFalse.Conflicts, err)
	}
	flatDirFalse, _ := readTreeFlat(ctx, resDirFalse.Tree)
	if _, ok := flatDirFalse["olddir/new.txt"]; !ok {
		t.Fatalf("DirectoryRenameFalse should keep olddir/new.txt: %+v", flatDirFalse)
	}

	optsConflict := merge.DefaultTreeOptions()
	optsConflict.DirectoryRenames = merge.DirectoryRenamesConflict
	resDirConflict, err := merge.Trees(ctx, s, dirBase, dirOurs, dirTheirs, optsConflict)
	if err != nil || resDirConflict.Clean() || !slices.ContainsFunc(resDirConflict.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeConflictDirRenameSuggested
	}) {
		t.Fatalf("DirectoryRenameConflict = (clean=%v, notices=%+v, err=%v)", resDirConflict.Clean(), resDirConflict.Notices, err)
	}

	dirCache := merge.NewRenameCache()
	optsTrue := merge.DefaultTreeOptions()
	optsTrue.DirectoryRenames = merge.DirectoryRenamesTrue
	optsTrue.RenameCache = dirCache
	resDirTrue, err := merge.Trees(ctx, s, dirBase, dirOurs, dirTheirs, optsTrue)
	if err != nil || !resDirTrue.Clean() {
		t.Fatalf("DirectoryRenameTrue = (%+v, %v)", resDirTrue.Conflicts, err)
	}
	if len(resDirTrue.DetectionEvidence) == 0 {
		t.Fatalf("cold DirectoryRenameTrue expected non-empty DetectionEvidence")
	}
	flatDirTrue, _ := readTreeFlat(ctx, resDirTrue.Tree)
	if flatDirTrue["newdir/new.txt"].content != "added in olddir\n" {
		t.Fatalf("DirectoryRenameTrue should relocate olddir/new.txt -> newdir/new.txt: %+v", flatDirTrue)
	}
	// Sequential step on warm RenameCache (base = previous theirs, ours = previous resultTree, theirs = next commit adding olddir/step2.txt)
	// reuses cached side-1 pairs and reconstructs directory-rename votes without re-running side-1 detection!
	dirTheirsStep2 := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"olddir/f1.txt":    regFile(content),
		"olddir/f2.txt":    regFile(contentB),
		"olddir/new.txt":   regFile("added in olddir\n"),
		"olddir/step2.txt": regFile("added in step 2\n"),
	})
	resDirTrueStep2, err := merge.Trees(ctx, s, dirTheirs, resDirTrue.Tree, dirTheirsStep2, optsTrue)
	if err != nil || !resDirTrueStep2.Clean() {
		t.Fatalf("DirectoryRenameTrue sequential warm RenameCache = (clean=%v, conflicts=%+v, err=%v)",
			resDirTrueStep2.Clean(), resDirTrueStep2.Conflicts, err)
	}
	if len(resDirTrueStep2.DetectionEvidence) != 0 {
		t.Fatalf("warm RenameCache step should skip re-running detection, got %d evidence entries", len(resDirTrueStep2.DetectionEvidence))
	}
	flatDirStep2, _ := readTreeFlat(ctx, resDirTrueStep2.Tree)
	if flatDirStep2["newdir/step2.txt"].content != "added in step 2\n" {
		t.Fatalf("warm RenameCache should relocate olddir/step2.txt -> newdir/step2.txt: %+v", flatDirStep2)
	}

	// 7. Directory rename split tie (1 file -> dirA, 1 file -> dirB) -> NoticeConflictDirRenameUnclearSplit.
	dirOursSplit := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"dirA/f1.txt": regFile(content),
		"dirB/f2.txt": regFile(contentB),
	})
	resSplit, err := merge.Trees(ctx, s, dirBase, dirOursSplit, dirTheirs, optsTrue)
	if err != nil || resSplit.Clean() || !slices.ContainsFunc(resSplit.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeConflictDirRenameUnclearSplit
	}) {
		t.Fatalf("directory split = (conflicts=%+v, notices=%+v, err=%v), want NoticeConflictDirRenameUnclearSplit", resSplit.Conflicts, resSplit.Notices, err)
	}

	// 8. Exhaustive rename limit skip reports structured RenameLimitNotice (REQ-merge-tree-limit).
	limBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"s1.txt": regFile(content + "1\n"),
		"s2.txt": regFile(contentB + "2\n"),
	})
	limOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"d1.txt": regFile(content + "1-mod\n"),
		"d2.txt": regFile(contentB + "2-mod\n"),
	})
	limTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"s1.txt": regFile(content + "1-theirs\n"),
		"s2.txt": regFile(contentB + "2-theirs\n"),
	})
	limOpts := merge.DefaultTreeOptions()
	limOpts.RenameLimit = 1
	resLim, err := merge.Trees(ctx, s, limBase, limOurs, limTheirs, limOpts)
	if err != nil || resLim.RenameLimit == nil || resLim.RenameLimit.SuggestedLimit < 2 {
		t.Fatalf("expected RenameLimitNotice with SuggestedLimit>=2, got (%+v, %v)", resLim.RenameLimit, err)
	}
}

func TestTreesStructuralConflictsMaterializationResolverRenormAndPromisor(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-source",
		"REQ-merge-tree-conflict-descriptors",
		"REQ-merge-tree-conflict-marker-opt-in",
		"REQ-merge-tree-promisor-prefetch",
		"REQ-merge-tree-content",
		"REQ-merge-tree-modify-delete",
		"REQ-merge-tree-types",
		"REQ-merge-tree-symlink-favor",
		"REQ-merge-tree-conflict-kinds",
		"REQ-merge-tree-resolver",
		"REQ-merge-tree-resolver-default",
		"REQ-merge-tree-resolver-order",
		"REQ-merge-tree-resolver-footprint",
		"REQ-merge-tree-resolver-containment",
		"REQ-merge-tree-resolver-validation",
		"REQ-merge-tree-resolver-targets",
		"REQ-merge-tree-resolver-invalid",
		"REQ-merge-tree-resolver-report",
		"REQ-merge-tree-renormalize",
		"REQ-merge-tree-renormalize-delete",
	)

	ctx := context.Background()
	s := newMemObjStore(object.SHA1)

	// 1. D/F conflict: MaterializeConflicts=false vs MaterializeConflicts=true (`path~branch`).
	tBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"keep.txt": regFile("keep\n")})
	tOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"keep.txt": regFile("keep\n"),
		"df":       regFile("file on ours\n"),
	})
	tTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"keep.txt":     regFile("keep\n"),
		"df/child.txt": regFile("child under dir on theirs\n"),
	})

	opts := merge.DefaultTreeOptions()
	opts.OursLabel = "HEAD"
	opts.TheirsLabel = "topic"
	resNoMat, err := merge.Trees(ctx, s, tBase, tOurs, tTheirs, opts)
	if err != nil || resNoMat.Clean() {
		t.Fatalf("D/F unmaterialized = (clean=%v, err=%v)", resNoMat.Clean(), err)
	}
	flatNoMat, _ := readTreeFlat(ctx, resNoMat.Tree)
	if _, hasFile := flatNoMat["df"]; hasFile {
		t.Fatalf("MaterializeConflicts=false must not synthesize relocated file into Tree: %+v", flatNoMat)
	}
	if flatNoMat["df/child.txt"].content != "child under dir on theirs\n" {
		t.Fatalf("non-conflicted child under directory must remain in Tree: %+v", flatNoMat)
	}

	optsMat := opts
	optsMat.MaterializeConflicts = true
	resMat, err := merge.Trees(ctx, s, tBase, tOurs, tTheirs, optsMat)
	if err != nil || resMat.Clean() {
		t.Fatalf("D/F materialized = (clean=%v, err=%v)", resMat.Clean(), err)
	}
	flatMat, _ := readTreeFlat(ctx, resMat.Tree)
	if flatMat["df~HEAD"].content != "file on ours\n" || flatMat["df/child.txt"].content != "child under dir on theirs\n" {
		t.Fatalf("MaterializeConflicts=true expected df~HEAD and df/child.txt, got %+v", flatMat)
	}

	// 2. PathResolver validation: out-of-group path, invalid mode, missing target ID, and valid settlement.
	for _, tc := range []struct {
		name string
		ans  merge.PathResolveAnswer
	}{
		{
			name: "outside group path",
			ans: merge.PathResolveAnswer{
				Settled:     true,
				Assignments: []merge.PathAssignment{{Path: "unrelated.txt", Present: true, Mode: object.ModeRegular, ID: sampleID(object.SHA1, 0x11)}},
			},
		},
		{
			name: "invalid mode",
			ans: merge.PathResolveAnswer{
				Settled:     true,
				Assignments: []merge.PathAssignment{{Path: "df", Present: true, Mode: object.ModeDir, ID: sampleID(object.SHA1, 0x11)}},
			},
		},
		{
			name: "missing blob target",
			ans: merge.PathResolveAnswer{
				Settled:     true,
				Assignments: []merge.PathAssignment{{Path: "df", Present: true, Mode: object.ModeRegular, ID: sampleID(object.SHA1, 0x99)}},
			},
		},
		{
			name: "file/dir clash with remaining child",
			ans: merge.PathResolveAnswer{
				Settled:     true,
				Assignments: []merge.PathAssignment{{Path: "df", Present: true, Mode: object.ModeRegular, ID: resNoMat.Conflicts[0].Ours.ID}},
			},
		},
	} {
		badResOpts := opts
		badResOpts.Resolver = merge.PathResolverFunc(func(_ context.Context, _ merge.PathResolveRequest) (merge.PathResolveAnswer, error) {
			return tc.ans, nil
		})
		if _, rErr := merge.Trees(ctx, s, tBase, tOurs, tTheirs, badResOpts); !errors.Is(rErr, merge.ErrInvalidSeamAnswer) {
			t.Fatalf("PathResolver(%s) = %v, want ErrInvalidSeamAnswer", tc.name, rErr)
		}
	}

	// Valid PathResolver delete settlement on modify/delete resolves cleanly.
	mdBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"gone.txt": regFile("v1\n")})
	mdOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"gone.txt": regFile("v2\n")})
	mdTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{})
	settleOpts := merge.DefaultTreeOptions()
	settleOpts.Resolver = merge.FavorPathResolver(mergetext.FavorTheirs)
	resSettled, err := merge.Trees(ctx, s, mdBase, mdOurs, mdTheirs, settleOpts)
	if err != nil || !resSettled.Clean() || len(resSettled.Settlements) != 1 {
		t.Fatalf("settled modify/delete = (clean=%v, settlements=%+v, err=%v)", resSettled.Clean(), resSettled.Settlements, err)
	}

	// 3. Renormalizer normalizes CRLF vs LF before content merge.
	rnBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"eol.txt": regFile("a\r\nb\r\nc\r\n")})
	rnOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"eol.txt": regFile("a\nb\nc\n")})
	rnTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"eol.txt": regFile("a\r\nb\r\nc-mod\r\n")})
	rnOpts := merge.DefaultTreeOptions()
	rnOpts.Renormalize = true
	rnOpts.Renormalizer = merge.RenormalizerFunc(func(_ context.Context, _ string, raw []byte) ([]byte, error) {
		return []byte(strings.ReplaceAll(string(raw), "\r\n", "\n")), nil
	})
	resRN, err := merge.Trees(ctx, s, rnBase, rnOurs, rnTheirs, rnOpts)
	if err != nil || !resRN.Clean() {
		t.Fatalf("Renormalizer merge = (conflicts=%+v, err=%v)", resRN.Conflicts, err)
	}
	flatRN, _ := readTreeFlat(ctx, resRN.Tree)
	if flatRN["eol.txt"].content != "a\nb\nc-mod\n" {
		t.Fatalf("renormalized content = %q", flatRN["eol.txt"].content)
	}

	// Renormalize modify/delete: surviving side equals base after renormalization -> clean deletion (REQ-merge-tree-renormalize-delete)!
	rnDelTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{})
	resRNDel, err := merge.Trees(ctx, s, rnBase, rnOurs, rnDelTheirs, rnOpts)
	if err != nil || !resRNDel.Clean() {
		t.Fatalf("renormalized modify/delete = (clean=%v, conflicts=%+v, err=%v), want clean deletion", resRNDel.Clean(), resRNDel.Conflicts, err)
	}
	flatRNDel, _ := readTreeFlat(ctx, resRNDel.Tree)
	if _, exists := flatRNDel["eol.txt"]; exists {
		t.Fatalf("expected clean deletion of eol.txt, got %+v", flatRNDel)
	}

	// Symlink favor: FavorNone remains conflicted; FavorOurs and FavorTheirs settle cleanly (REQ-merge-tree-symlink-favor)!
	symBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"link": {mode: object.ModeSymlink, content: "target-base"}})
	symOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"link": {mode: object.ModeSymlink, content: "target-ours"}})
	symTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"link": {mode: object.ModeSymlink, content: "target-theirs"}})
	resSymNone, err := merge.Trees(ctx, s, symBase, symOurs, symTheirs, merge.DefaultTreeOptions())
	if err != nil || resSymNone.Clean() || resSymNone.Conflicts[0].Kind != merge.ConflictMetadata {
		t.Fatalf("symlink FavorNone = (clean=%v, conflicts=%+v, err=%v)", resSymNone.Clean(), resSymNone.Conflicts, err)
	}
	symOursOpts := merge.DefaultTreeOptions()
	symOursOpts.Content.Favor = mergetext.FavorOurs
	resSymOurs, err := merge.Trees(ctx, s, symBase, symOurs, symTheirs, symOursOpts)
	if err != nil || !resSymOurs.Clean() || len(resSymOurs.Settlements) != 1 {
		t.Fatalf("symlink FavorOurs = (clean=%v, settlements=%+v, err=%v)", resSymOurs.Clean(), resSymOurs.Settlements, err)
	}
	symTheirsOpts := merge.DefaultTreeOptions()
	symTheirsOpts.Content.Favor = mergetext.FavorTheirs
	resSymTheirs, err := merge.Trees(ctx, s, symBase, symOurs, symTheirs, symTheirsOpts)
	if err != nil || !resSymTheirs.Clean() {
		t.Fatalf("symlink FavorTheirs = (clean=%v, err=%v)", resSymTheirs.Clean(), err)
	}
	flatSymTheirs, _ := readTreeFlat(ctx, resSymTheirs.Tree)
	if flatSymTheirs["link"].content != "target-theirs" {
		t.Fatalf("symlink FavorTheirs target = %q, want target-theirs", flatSymTheirs["link"].content)
	}

	// 4. Promisor batch prefetching loads missing promised blobs in a batched fetch!
	remoteStore := newMemObjStore(object.SHA1)
	localStore := newMemObjStore(object.SHA1)
	pBase := mustTreeFromFiles(ctx, remoteStore, map[string]fileSpec{
		"f1.txt": regFile("1\n2\n3\n"),
		"f2.txt": regFile("a\nb\nc\n"),
	})
	pOurs := mustTreeFromFiles(ctx, remoteStore, map[string]fileSpec{
		"f1.txt": regFile("1-ours\n2\n3\n"),
		"f2.txt": regFile("a-ours\nb\nc\n"),
	})
	pTheirs := mustTreeFromFiles(ctx, remoteStore, map[string]fileSpec{
		"f1.txt": regFile("1\n2\n3-theirs\n"),
		"f2.txt": regFile("a\nb\nc-theirs\n"),
	})
	// Copy ONLY tree objects into localStore; blobs remain absent promised targets in remoteStore!
	remoteStore.mu.RLock()
	for id, rec := range remoteStore.objects {
		if rec.kind == object.KindTree {
			localStore.putRaw(id, rec.kind, rec.data)
		}
	}
	remoteStore.mu.RUnlock()

	promStore := promisor.WrapStore(localStore)
	lBaseObj, _ := localStore.Object(ctx, pBase.ID())
	lOursObj, _ := localStore.Object(ctx, pOurs.ID())
	lTheirsObj, _ := localStore.Object(ctx, pTheirs.ID())
	if err := promStore.PersistPromisor(ctx, lBaseObj, lOursObj, lTheirsObj); err != nil {
		t.Fatalf("PersistPromisor: %v", err)
	}

	var fetchBatches [][]object.ID
	promReader := promisor.NewReader(
		promStore,
		promisor.FetcherFunc(func(fCtx context.Context, ids ...object.ID) error {
			fetchBatches = append(fetchBatches, slices.Clone(ids))
			for _, id := range ids {
				remoteStore.mu.RLock()
				rec, ok := remoteStore.objects[id]
				remoteStore.mu.RUnlock()
				if ok {
					localStore.putRaw(id, rec.kind, rec.data)
				}
			}
			return fCtx.Err()
		}),
	)
	bTree, _ := promReader.Object(ctx, pBase.ID())
	oTree, _ := promReader.Object(ctx, pOurs.ID())
	tTree, _ := promReader.Object(ctx, pTheirs.ID())
	resProm, err := merge.Trees(ctx, promReader, bTree.(object.Tree), oTree.(object.Tree), tTree.(object.Tree), merge.DefaultTreeOptions())
	if err != nil || !resProm.Clean() {
		t.Fatalf("promisor merge = (clean=%v, err=%v)", resProm.Clean(), err)
	}
	if len(fetchBatches) != 1 || len(fetchBatches[0]) < 4 {
		t.Fatalf("expected 1 batched promisor fetch for content-merge blobs, got %+v", fetchBatches)
	}

	// 5. D/F collision where the competing directory's ONLY surviving descendant is conflicted (`MaterializeConflicts: false`):
	// must emit BOTH ConflictDirectoryFile ("d") and ConflictModifyDelete ("d/child"), never materializing "d" as a clean leaf!
	dfConfBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"d/child": regFile("v1\n")})
	dfConfOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"d": regFile("file_d\n")})
	dfConfTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"d/child": regFile("v2\n")})
	resDFConf, err := merge.Trees(ctx, s, dfConfBase, dfConfOurs, dfConfTheirs, merge.DefaultTreeOptions())
	if err != nil || resDFConf.Clean() || len(resDFConf.Conflicts) != 2 {
		t.Fatalf("D/F with conflicted-only child = (clean=%v, conflicts=%+v, err=%v), want 2 conflicts",
			resDFConf.Clean(), resDFConf.Conflicts, err)
	}
	flatDFConf, _ := readTreeFlat(ctx, resDFConf.Tree)
	if len(flatDFConf) != 0 {
		t.Fatalf("expected empty partial tree when both 'd' and 'd/child' are conflicted under MaterializeConflicts=false, got %+v", flatDFConf)
	}

	// Connected component in PathResolver: D/F at "d" + clean "d/clean.txt" + conflicted "d/mod.txt" under MaterializeConflicts=false
	// MUST arrive in ONE PathResolveRequest containing all 3 paths!
	ccBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"d/mod.txt": regFile("v1\n")})
	ccOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"d": regFile("file_d\n")})
	ccTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"d/clean.txt": regFile("c\n"), "d/mod.txt": regFile("v2\n")})
	var resolverGroups [][]string
	ccResOpts := merge.DefaultTreeOptions()
	ccResOpts.Resolver = merge.PathResolverFunc(func(_ context.Context, req merge.PathResolveRequest) (merge.PathResolveAnswer, error) {
		resolverGroups = append(resolverGroups, slices.Clone(req.AffectedPaths))
		return merge.PathResolveAnswer{Settled: false}, nil
	})
	if _, err := merge.Trees(ctx, s, ccBase, ccOurs, ccTheirs, ccResOpts); err != nil {
		t.Fatalf("Trees(connected D/F resolver): %v", err)
	}
	if len(resolverGroups) != 1 || !slices.Equal(resolverGroups[0], []string{"d", "d/clean.txt", "d/mod.txt"}) {
		t.Fatalf("PathResolver groups = %+v, want single group [d d/clean.txt d/mod.txt]", resolverGroups)
	}

	// Settling D/F in favor of file "d" when "d" also had a trivially reused empty directory "d/empty" succeeds cleanly!
	emptySubTree, _ := object.NewTree(ctx, object.SHA1, nil)
	_ = s.Persist(ctx, emptySubTree)
	emptyDirEnt, _ := object.NewEntry("empty", object.ModeDir, emptySubTree)
	fBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("child\n"))
	_ = s.Persist(ctx, fBlob)
	fEnt, _ := object.NewEntry("f", object.ModeRegular, fBlob)
	dTreeWithEmpty, _ := object.NewTree(ctx, object.SHA1, []object.Entry{emptyDirEnt, fEnt})
	_ = s.Persist(ctx, dTreeWithEmpty)
	dEntRoot, _ := object.NewEntry("d", object.ModeDir, dTreeWithEmpty)
	theirsWithEmptySub, _ := object.NewTree(ctx, object.SHA1, []object.Entry{dEntRoot})
	_ = s.Persist(ctx, theirsWithEmptySub)

	settleFileOpts := merge.DefaultTreeOptions()
	settleFileOpts.Resolver = merge.PathResolverFunc(func(_ context.Context, req merge.PathResolveRequest) (merge.PathResolveAnswer, error) {
		var ans []merge.PathAssignment
		for _, p := range req.AffectedPaths {
			if p == "d" {
				ans = append(ans, merge.PathAssignment{Path: "d", Present: true, Mode: object.ModeRegular, ID: fBlob.ID()})
			} else {
				ans = append(ans, merge.PathAssignment{Path: p, Present: false})
			}
		}
		return merge.PathResolveAnswer{Settled: true, Resolver: "file-wins", Assignments: ans}, nil
	})
	resFileWins, err := merge.Trees(ctx, s, nil, ccOurs, theirsWithEmptySub, settleFileOpts)
	if err != nil || !resFileWins.Clean() {
		t.Fatalf("settling D/F with reused empty child = (clean=%v, err=%v)", resFileWins.Clean(), err)
	}

	// 6. Premerged higher-stage blobs & FavorPathResolver on 1-to-2 rename + rename/add collision under MaterializeConflicts=false!
	sharedLines := "L1\nL2\nL3\nL4\nL5\nL6\nL7\nL8\n"
	ren12Base := mustTreeFromFiles(ctx, s, map[string]fileSpec{"old.txt": regFile(sharedLines + "base\n")})
	ren12Ours := mustTreeFromFiles(ctx, s, map[string]fileSpec{"new1.txt": regFile(sharedLines + "ours\n")})
	ren12Theirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"new2.txt": regFile(sharedLines + "theirs\n")})
	res12NoMat, err := merge.Trees(ctx, s, ren12Base, ren12Ours, ren12Theirs, merge.DefaultTreeOptions())
	mat12Opts := merge.DefaultTreeOptions()
	mat12Opts.MaterializeConflicts = true
	res12Mat, err2 := merge.Trees(ctx, s, ren12Base, ren12Ours, ren12Theirs, mat12Opts)
	if err != nil || err2 != nil || !slices.Equal(res12NoMat.HigherStages(), res12Mat.HigherStages()) {
		t.Fatalf("1to2 HigherStages mismatch between MaterializeConflicts=false and true:\nfalse=%+v\ntrue =%+v",
			res12NoMat.HigherStages(), res12Mat.HigherStages())
	}
	flat12Mat, err := readTreeFlat(ctx, res12Mat.Tree)
	if err != nil {
		t.Fatalf("readTreeFlat(res12Mat): %v", err)
	}
	if !strings.Contains(flat12Mat["new1.txt"].content, "<<<<<<<<") || !strings.Contains(flat12Mat["new2.txt"].content, "<<<<<<<<") {
		t.Fatalf("1to2 conflicting text premerge must emit 8-char conflict markers on both targets, got new1=%q new2=%q",
			flat12Mat["new1.txt"].content, flat12Mat["new2.txt"].content)
	}
	fav12Opts := merge.DefaultTreeOptions()
	fav12Opts.Resolver = merge.FavorPathResolver(mergetext.FavorOurs)
	res12Fav, err := merge.Trees(ctx, s, ren12Base, ren12Ours, ren12Theirs, fav12Opts)
	if err != nil || !res12Fav.Clean() {
		t.Fatalf("FavorPathResolver(Ours) on 1to2 rename = (clean=%v, err=%v)", res12Fav.Clean(), err)
	}
	flat12Fav, _ := readTreeFlat(ctx, res12Fav.Tree)
	if _, atNew1 := flat12Fav["new1.txt"]; !atNew1 || len(flat12Fav) != 1 {
		t.Fatalf("FavorPathResolver(Ours) on 1to2 must place entry at new1.txt (not old.txt), got %+v", flat12Fav)
	}

	// Rename/add collision with IgnoreSpaceChange + MaterializeConflicts=false must NOT silently drop ours's edit!
	raBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"old.txt": regFile(sharedLines + "base\n")})
	raOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"old.txt": regFile(sharedLines + "ours\n"),
		"new.txt": regFile(sharedLines + "theirs \n"),
	})
	raTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"new.txt": regFile(sharedLines + "theirs\n")})
	raOpts := merge.DefaultTreeOptions()
	raOpts.Content.Identity = lines.WhitespaceIdentity(lines.IgnoreSpaceChange)
	resRA, err := merge.Trees(ctx, s, raBase, raOurs, raTheirs, raOpts)
	if err != nil || resRA.Clean() || len(resRA.Conflicts) == 0 {
		t.Fatalf("rename/add unclean premerge must remain conflicted (got clean=%v, conflicts=%+v, err=%v)",
			resRA.Clean(), resRA.Conflicts, err)
	}

	// 7. Custom DetectionPolicy omitting unmatched deletions + deferred directory terminates cleanly without duplicating DetectionEvidence;
	// partial TreeOptions.Content works without zero-size cliff; explicit ProfileStandalone on Trees is rejected!
	custDetOpts := merge.DefaultTreeOptions()
	custDetOpts.BasenameFactor = 0
	custDetOpts.DetectionPolicy = diff.DetectionPolicyFunc(func(_ context.Context, _ diff.PolicyRequest) (diff.DetectionReport, error) {
		return diff.DetectionReport{
			Evidence: diff.DetectionEvidence{
				PolicyName: "custom",
			},
		}, nil
	})
	cdBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"src.txt": regFile(sharedLines)})
	cdOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"d1/a.txt": regFile("1\n"),
		"d2/b.txt": regFile("2\n"),
		"d3/c.txt": regFile("3\n"),
		"d4/d.txt": regFile("4\n"),
	})
	cdTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"src.txt": regFile(sharedLines + "mod\n")})
	resCD, err := merge.Trees(ctx, s, cdBase, cdOurs, cdTheirs, custDetOpts)
	if err != nil || len(resCD.DetectionEvidence) != 1 {
		t.Fatalf("custom DetectionPolicy with deferred dirs = (evidence=%d, err=%v), want 1 single-pass detection", len(resCD.DetectionEvidence), err)
	}

	for _, partialCase := range []struct {
		name string
		opts merge.TreeOptions
	}{
		{
			name: "FavorOurs",
			opts: merge.TreeOptions{Content: mergetext.Options{Favor: mergetext.FavorOurs}},
		},
		{
			name: "AlgorithmPatience",
			opts: merge.TreeOptions{DetectRenames: true, Content: mergetext.Options{Algorithm: lines.Patience(), Favor: mergetext.FavorOurs}},
		},
		{
			name: "MarkerSize9",
			opts: merge.TreeOptions{Content: mergetext.Options{MarkerSize: 9, Favor: mergetext.FavorOurs}},
		},
		{
			name: "AlgorithmAndMarkerSize",
			opts: merge.TreeOptions{Content: mergetext.Options{Algorithm: lines.Patience(), MarkerSize: 9, Favor: mergetext.FavorOurs}},
		},
		{
			name: "MergeTextDefaultOptions",
			opts: func() merge.TreeOptions {
				o := merge.DefaultTreeOptions()
				o.Content = mergetext.DefaultOptions()
				o.Content.Favor = mergetext.FavorOurs
				return o
			}(),
		},
	} {
		resPartialContent, pErr := merge.Trees(ctx, s, dfConfBase, dfConfTheirs, mustTreeFromFiles(ctx, s, map[string]fileSpec{"d/child": regFile("v3\n")}), partialCase.opts)
		if pErr != nil || !resPartialContent.Clean() {
			t.Fatalf("partial TreeOptions.Content (%s) = (clean=%v, err=%v)", partialCase.name, resPartialContent.Clean(), pErr)
		}
	}
	badProfileOpts := merge.DefaultTreeOptions()
	badProfileOpts.Content.Profile = mergetext.Profile(99)
	if _, err := merge.Trees(ctx, s, dfConfBase, dfConfOurs, dfConfTheirs, badProfileOpts); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("invalid Content.Profile(99) on Trees = %v, want ErrInvalidMergeOptions", err)
	}
	// Explicit MaxInputSize = 0 on DefaultTreeOptions() is preserved literally (classifies non-empty files as binary) rather than clobbered to 1023 MiB!
	zeroInputOpts := merge.DefaultTreeOptions()
	zeroInputOpts.Content.MaxInputSize = opt.Of[int64](0)
	resZeroInput, err := merge.Trees(ctx, s,
		mustTreeFromFiles(ctx, s, map[string]fileSpec{"f.txt": regFile("a\n\nb\n")}),
		mustTreeFromFiles(ctx, s, map[string]fileSpec{"f.txt": regFile("a1\n\nb\n")}),
		mustTreeFromFiles(ctx, s, map[string]fileSpec{"f.txt": regFile("a\n\nb2\n")}),
		zeroInputOpts,
	)
	if err != nil || resZeroInput.Clean() {
		t.Fatalf("explicit MaxInputSize=0 must preserve 0-byte binary fallback (got clean=%v, err=%v)", resZeroInput.Clean(), err)
	}
}

func TestRapidTreesCleanSymmetryZeroWritesAndDisjointConflicts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-effect-scope",
		"REQ-merge-tree-results",
		"REQ-merge-tree-conflict-marker-opt-in",
		"REQ-merge-tree-clean",
		"REQ-merge-tree-record-objects",
		"REQ-merge-tree-build",
		"REQ-merge-tree-no-publication",
		"REQ-merge-tree-side-state",
		"REQ-merge-tree-no-renames",
		"REQ-merge-tree-guarantee",
		"REQ-merge-tree-live",
		"REQ-merge-tree-finite",
	)

	pathsPool := []string{"a.txt", "b.txt", "dir1", "dir1/x.txt", "dir1/y.txt", "dir2/sub", "dir2/sub/z.txt"}
	linesPool := []string{"L1", "L2", "L3", "L4"}

	hasPrefixClash := func(existing map[string]fileSpec, candidate string) bool {
		for p := range existing {
			if strings.HasPrefix(p, candidate+"/") || strings.HasPrefix(candidate, p+"/") {
				return true
			}
		}
		return false
	}

	drawTree := func(rt *rapid.T, s *memObjStore, label string) object.Tree {
		files := make(map[string]fileSpec)
		for _, p := range pathsPool {
			if !rapid.Bool().Draw(rt, label+"_has_"+p) {
				continue
			}
			if hasPrefixClash(files, p) {
				continue
			}
			var sb strings.Builder
			for _, ln := range linesPool {
				switch rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("%s_%s_%s", label, p, ln)) {
				case 0:
					sb.WriteString(ln + "\n")
				case 1:
					sb.WriteString(ln + "_modA\n")
				case 2:
					sb.WriteString(ln + "_modB\n")
				}
			}
			mode := object.ModeRegular
			if rapid.IntRange(0, 4).Draw(rt, label+"_exec_"+p) == 0 {
				mode = object.ModeExecutable
			}
			files[p] = fileSpec{mode: mode, content: sb.String()}
		}
		return mustTreeFromFiles(context.Background(), s, files)
	}

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		s := newMemObjStore(object.SHA1)
		base := drawTree(rt, s, "base")
		ours := drawTree(rt, s, "ours")
		theirs := drawTree(rt, s, "theirs")

		opts := merge.DefaultTreeOptions()
		opts.DetectRenames = rapid.Bool().Draw(rt, "detectRenames")

		resOT, err := merge.Trees(ctx, s, base, ours, theirs, opts)
		if err != nil {
			rt.Fatalf("Trees(ours, theirs): %v", err)
		}
		if s.writes() != 0 {
			rt.Fatalf("Trees mutated backing store (%d writes)", s.writes())
		}

		// Compare MaterializeConflicts=false vs MaterializeConflicts=true: Clean() and conflict
		// paths/kinds MUST agree identically!
		matOpts := opts
		matOpts.MaterializeConflicts = true
		resMat, err := merge.Trees(ctx, s, base, ours, theirs, matOpts)
		if err != nil {
			rt.Fatalf("Trees(MaterializeConflicts=true): %v", err)
		}
		if resOT.Clean() != resMat.Clean() || len(resOT.Conflicts) != len(resMat.Conflicts) {
			rt.Fatalf("MaterializeConflicts parity violated: false=(clean=%v, n=%d) true=(clean=%v, n=%d)",
				resOT.Clean(), len(resOT.Conflicts), resMat.Clean(), len(resMat.Conflicts))
		}
		for i := range resOT.Conflicts {
			if resOT.Conflicts[i].Path != resMat.Conflicts[i].Path || resOT.Conflicts[i].Kind != resMat.Conflicts[i].Kind {
				rt.Fatalf("conflict[%d] mismatch: false=%+v true=%+v", i, resOT.Conflicts[i], resMat.Conflicts[i])
			}
		}

		resTO, err := merge.Trees(ctx, s, base, theirs, ours, opts)
		if err != nil {
			rt.Fatalf("Trees(theirs, ours): %v", err)
		}
		if resOT.Clean() != resTO.Clean() {
			rt.Fatalf("clean symmetry violated: OT=%v TO=%v", resOT.Clean(), resTO.Clean())
		}
		if resOT.Clean() && resOT.TreeID() != resTO.TreeID() {
			rt.Fatalf("clean merge TreeID mismatch: OT=%s TO=%s", resOT.TreeID(), resTO.TreeID())
		}

		// When MaterializeConflicts=false, every conflicted leaf path must NOT appear as a
		// synthesized leaf entry in resOT.Tree, and persisting resOT.Tree into a fresh store
		// must produce an identical readable snapshot!
		flat, err := readTreeFlat(ctx, resOT.Tree)
		if err != nil {
			rt.Fatalf("readTreeFlat: %v", err)
		}
		for _, c := range resOT.Conflicts {
			if _, inFlat := flat[c.Path]; inFlat {
				rt.Fatalf("MaterializeConflicts=false left conflicted leaf %q in Tree", c.Path)
			}
		}

		fresh := newMemObjStore(object.SHA1)
		if err := fresh.Persist(ctx, resOT.Tree); err != nil {
			rt.Fatalf("fresh.Persist: %v", err)
		}
		reloaded, err := fresh.Object(ctx, resOT.TreeID())
		if err != nil {
			rt.Fatalf("fresh.Object(root): %v", err)
		}
		flatReloaded, err := readTreeFlat(ctx, reloaded.(object.Tree))
		if err != nil || !maps.Equal(flat, flatReloaded) {
			rt.Fatalf("reloaded persisted tree mismatch: %+v vs %+v (err=%v)", flatReloaded, flat, err)
		}
	})
}

type countingBlobReader struct {
	inner     *memObjStore
	bytesRead atomic.Int64
}

func (r *countingBlobReader) Format() object.Format { return r.inner.Format() }

type testFuncContent struct {
	sizeFn func(context.Context) (uint64, error)
	openFn func(context.Context) (io.ReadCloser, error)
}

func (f testFuncContent) Size(ctx context.Context) (uint64, error) { return f.sizeFn(ctx) }
func (f testFuncContent) Open(ctx context.Context) (io.ReadCloser, error) {
	return f.openFn(ctx)
}

func (r *countingBlobReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.inner.Object(ctx, id)
	if err != nil || obj.Kind() != object.KindBlob {
		return obj, err
	}
	sz, err := obj.Size(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := object.ReadAll(ctx, obj)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(id, object.KindBlob, testFuncContent{
		sizeFn: func(context.Context) (uint64, error) { return sz, nil },
		openFn: func(context.Context) (io.ReadCloser, error) {
			return &countingReadCloser{r: bytes.NewReader(raw), total: &r.bytesRead}, nil
		},
	}, r)
}

type countingReadCloser struct {
	r     *bytes.Reader
	total *atomic.Int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	if len(p) > 1024 {
		p = p[:1024]
	}
	n, err := c.r.Read(p)
	c.total.Add(int64(n))
	return n, err
}

func (c *countingReadCloser) Close() error { return nil }

func TestORTBasePresentOIDsTrivialFastPathAndLazyBinary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newMemObjStore(object.SHA1)

	// 1. BasePresent (true on 3-way 0-byte base vs false on 2-way add/add) and BaseID/OursID/TheirsID forwarding via WithPathDrivers.
	var sawReqs []mergetext.DriverRequest
	tOpts := merge.DefaultTreeOptions()
	var err error
	tOpts.Content, err = mergetext.WithPathDrivers(
		tOpts.Content,
		func(_ context.Context, path string) (string, bool, error) {
			if path == "cfg.json" {
				return "json-drv", true, nil
			}
			return "", false, nil
		},
		mergetext.NamedDriver{
			Name: "json-drv",
			Driver: mergetext.DriverFunc(func(_ context.Context, req mergetext.DriverRequest) (mergetext.DriverResult, error) {
				sawReqs = append(sawReqs, req)
				return mergetext.DriverResult{Content: []byte("{\"merged\":true}\n"), Clean: true}, nil
			}),
		},
	)
	if err != nil {
		t.Fatalf("WithPathDrivers: %v", err)
	}

	emptyBaseTree := mustTreeFromFiles(ctx, s, map[string]fileSpec{"cfg.json": regFile("")})
	oursJSONTree := mustTreeFromFiles(ctx, s, map[string]fileSpec{"cfg.json": regFile("{\"a\":1}\n")})
	theirsJSONTree := mustTreeFromFiles(ctx, s, map[string]fileSpec{"cfg.json": regFile("{\"b\":2}\n")})

	res3Way, err := merge.Trees(ctx, s, emptyBaseTree, oursJSONTree, theirsJSONTree, tOpts)
	if err != nil || !res3Way.Clean() {
		t.Fatalf("3-way WithPathDrivers merge = (%+v, %v)", res3Way, err)
	}
	res2Way, err := merge.Trees(ctx, s, nil, oursJSONTree, theirsJSONTree, tOpts)
	if err != nil || !res2Way.Clean() {
		t.Fatalf("2-way add/add WithPathDrivers merge = (%+v, %v)", res2Way, err)
	}
	if len(sawReqs) != 2 {
		t.Fatalf("expected 2 driver invocations, got %d", len(sawReqs))
	}
	if !sawReqs[0].BasePresent || sawReqs[0].BaseID.IsAbsent() || sawReqs[0].OursID.IsAbsent() || sawReqs[0].TheirsID.IsAbsent() {
		t.Fatalf("3-way empty-base DriverRequest = %+v, want BasePresent=true and non-absent BaseID/OursID/TheirsID", sawReqs[0])
	}
	if sawReqs[1].BasePresent || !sawReqs[1].BaseID.IsAbsent() || sawReqs[1].OursID.IsAbsent() || sawReqs[1].TheirsID.IsAbsent() {
		t.Fatalf("2-way add/add DriverRequest = %+v, want BasePresent=false, absent BaseID, non-absent OursID/TheirsID", sawReqs[1])
	}

	// 2. O(1) root trivial fast-path returns winner tree and still rejects lazy missing/corrupt root trees.
	cache := merge.NewRenameCache()
	trivOpts := merge.DefaultTreeOptions()
	trivOpts.RenameCache = cache
	resTriv, err := merge.Trees(ctx, s, emptyBaseTree, emptyBaseTree, theirsJSONTree, trivOpts)
	if err != nil || !resTriv.Clean() || resTriv.TreeID() != theirsJSONTree.ID() {
		t.Fatalf("root trivial fast-path = (%+v, %v), want %s", resTriv, err, theirsJSONTree.ID())
	}
	missingID := sampleID(object.SHA1, 0xEE)
	lazyMissingTree, err := object.NewLazyObject(missingID, object.KindTree, testFuncContent{
		sizeFn: func(context.Context) (uint64, error) { return 0, &object.MissingObjectError{ID: missingID} },
		openFn: func(context.Context) (io.ReadCloser, error) { return nil, &object.MissingObjectError{ID: missingID} },
	}, s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := merge.Trees(ctx, s, lazyMissingTree.(object.Tree), lazyMissingTree.(object.Tree), theirsJSONTree, merge.DefaultTreeOptions()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("lazy missing root tree on trivial fast-path = %v, want ErrNotFound", err)
	}

	// 3. Lazy binary blob merge peeks <= 8,000 bytes per side without reading the full 24,000-byte payload.
	binBase := append([]byte{0x00, 'b'}, bytes.Repeat([]byte("x"), 24000)...)
	binOurs := append([]byte{0x00, 'o'}, bytes.Repeat([]byte("y"), 24000)...)
	binTheirs := append([]byte{0x00, 't'}, bytes.Repeat([]byte("z"), 24000)...)
	tBinBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"blob.bin": regFile(string(binBase))})
	tBinOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"blob.bin": regFile(string(binOurs))})
	tBinTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"blob.bin": regFile(string(binTheirs))})

	counting := &countingBlobReader{inner: s}
	favOursOpts := merge.DefaultTreeOptions()
	favOursOpts.Content.Favor = mergetext.FavorOurs
	resBin, err := merge.Trees(ctx, counting,
		object.BindReader(tBinBase, counting).(object.Tree),
		object.BindReader(tBinOurs, counting).(object.Tree),
		object.BindReader(tBinTheirs, counting).(object.Tree),
		favOursOpts,
	)
	if err != nil || !resBin.Clean() {
		t.Fatalf("lazy binary FavorOurs merge = (%+v, %v)", resBin, err)
	}
	if gotRead := counting.bytesRead.Load(); gotRead > int64(diff.BinaryPrefixScanLen)*3 {
		t.Fatalf("lazy binary merge read %d bytes, want <= %d (3 * 8000-byte prefix)", gotRead, diff.BinaryPrefixScanLen*3)
	}

	// 4. Premature EOF on a >8,000-byte blob during prefix NUL sniffing fails with object.ErrCorrupt
	// rather than silently classifying as binary, and MarkerSize overflow is checked even when Attributes == nil.
	tTextBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"blob.bin": regFile("plain text base\n")})
	entriesOurs, err := tBinOurs.Entries(ctx)
	if err != nil {
		t.Fatalf("tBinOurs.Entries: %v", err)
	}
	truncReader := &truncatingBlobReader{inner: s, targetID: entriesOurs[0].TargetID()}
	if _, err := merge.Trees(ctx, truncReader,
		object.BindReader(tTextBase, truncReader).(object.Tree),
		object.BindReader(tBinOurs, truncReader).(object.Tree),
		object.BindReader(tBinTheirs, truncReader).(object.Tree),
		favOursOpts,
	); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("truncated >8000-byte blob in prefix sniff = %v, want object.ErrCorrupt", err)
	}

	overflowMarkerOpts := merge.DefaultTreeOptions()
	overflowMarkerOpts.Inner = true
	overflowMarkerOpts.Depth = 1
	overflowMarkerOpts.Content.MarkerSize = 1<<31 - 1
	if _, err := merge.Trees(ctx, s, tBinBase, tBinOurs, tBinTheirs, overflowMarkerOpts); !errors.Is(err, mergetext.ErrInvalidMergeOptions) {
		t.Fatalf("MarkerSize int32 overflow with Attributes==nil on binary path = %v, want mergetext.ErrInvalidMergeOptions", err)
	}
}

type truncatingBlobReader struct {
	inner    *memObjStore
	targetID object.ID
}

func (r *truncatingBlobReader) Format() object.Format { return r.inner.Format() }

func (r *truncatingBlobReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if id == r.targetID {
		return object.NewLazyObject(id, object.KindBlob, testFuncContent{
			sizeFn: func(context.Context) (uint64, error) { return 24002, nil },
			openFn: func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader([]byte("\x00truncated"))), nil
			},
		}, r)
	}
	return r.inner.Object(ctx, id)
}

func TestTreesPreservesInMemoryBlobAcrossExactRenameAndModeChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	emptyStore := newMemObjStore(object.SHA1)

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("#!/bin/sh\necho in-memory\n")))
	if err != nil {
		t.Fatal(err)
	}
	baseEnt, err := object.NewEntry("old.sh", object.ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	oursEnt, err := object.NewEntry("renamed.sh", object.ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	theirsEnt, err := object.NewEntry("old.sh", object.ModeExecutable, blob)
	if err != nil {
		t.Fatal(err)
	}
	tBase, err := object.NewTree(ctx, object.SHA1, []object.Entry{baseEnt})
	if err != nil {
		t.Fatal(err)
	}
	tOurs, err := object.NewTree(ctx, object.SHA1, []object.Entry{oursEnt})
	if err != nil {
		t.Fatal(err)
	}
	tTheirs, err := object.NewTree(ctx, object.SHA1, []object.Entry{theirsEnt})
	if err != nil {
		t.Fatal(err)
	}

	res, err := merge.Trees(ctx, emptyStore, tBase, tOurs, tTheirs, merge.DefaultTreeOptions())
	if err != nil || !res.Clean() {
		t.Fatalf("Trees(exact rename + mode change) = (%+v, %v), want clean", res, err)
	}
	gotEnt, err := res.Tree.Entry(ctx, "renamed.sh")
	if err != nil {
		t.Fatalf("res.Tree.Entry(renamed.sh): %v", err)
	}
	if gotEnt.Mode() != object.ModeExecutable {
		t.Fatalf("renamed.sh mode = %o, want %o", gotEnt.Mode(), object.ModeExecutable)
	}
	gotObj, ok := gotEnt.Object()
	if !ok || gotObj == nil {
		t.Fatalf("gotEnt.Object() = (%v, %v), want in-memory blob", gotObj, ok)
	}
	gotBytes, err := object.ReadAll(ctx, gotObj)
	if err != nil || string(gotBytes) != "#!/bin/sh\necho in-memory\n" {
		t.Fatalf("ReadAll(renamed.sh) = (%q, %v)", gotBytes, err)
	}
}

type objectlessEntry struct {
	fmt     object.Format
	name    string
	mode    object.Mode
	id      object.ID
	fakeObj object.Object
	hasObj  bool
}

func (e objectlessEntry) Format() object.Format         { return e.fmt }
func (e objectlessEntry) Name() string                  { return e.name }
func (e objectlessEntry) Mode() object.Mode             { return e.mode }
func (e objectlessEntry) TargetID() object.ID           { return e.id }
func (e objectlessEntry) Object() (object.Object, bool) { return e.fakeObj, e.hasObj }

type objectlessTree struct {
	object.Tree
	entries []object.Entry
}

func (t objectlessTree) Entries(context.Context) ([]object.Entry, error) {
	return slices.Clone(t.entries), nil
}

func wrapObjectlessTree(ctx context.Context, tb testing.TB, tr object.Tree, bogusGitlinkObj object.Object) object.Tree {
	tb.Helper()
	ents, err := tr.Entries(ctx)
	if err != nil {
		tb.Fatal(err)
	}
	out := make([]object.Entry, len(ents))
	for i, e := range ents {
		oe := objectlessEntry{
			fmt:  e.Format(),
			name: e.Name(),
			mode: e.Mode(),
			id:   e.TargetID(),
		}
		if e.Mode() == object.ModeGitlink && bogusGitlinkObj != nil {
			oe.fakeObj = bogusGitlinkObj
			oe.hasObj = true
		}
		out[i] = oe
	}
	return objectlessTree{Tree: tr, entries: out}
}

func TestTreesExternalObjectlessEntriesPreserveDirsLeavesAndGitlinks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newMemObjStore(object.SHA1)
	subID, _ := object.ParseID(object.SHA1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	dummyBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("dummy\n"))
	if err != nil {
		t.Fatal(err)
	}

	tBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"keep.txt":     regFile("keep\n"),
		"shared/a.txt": regFile("a\n"),
		"submod":       gitlinkSpec(subID),
	})
	tOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"keep.txt":     regFile("keep\n"),
		"ours.txt":     regFile("ours\n"),
		"shared/a.txt": regFile("a\n"),
		"oursdir/x.go": regFile("package x\n"),
		"submod":       gitlinkSpec(subID),
	})
	tTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"keep.txt":       regFile("keep\n"),
		"theirs.txt":     regFile("theirs\n"),
		"shared/a.txt":   regFile("a\n"),
		"theirsdir/y.go": regFile("package y\n"),
		"submod":         gitlinkSpec(subID),
	})

	res, err := merge.Trees(
		ctx,
		s,
		wrapObjectlessTree(ctx, t, tBase, dummyBlob),
		wrapObjectlessTree(ctx, t, tOurs, dummyBlob),
		wrapObjectlessTree(ctx, t, tTheirs, dummyBlob),
		merge.DefaultTreeOptions(),
	)
	if err != nil || !res.Clean() {
		t.Fatalf("Trees(external objectless entries) = (%+v, %v), want clean", res, err)
	}
	for _, wantPath := range []string{"keep.txt", "ours.txt", "theirs.txt", "shared/a.txt", "oursdir/x.go", "theirsdir/y.go", "submod"} {
		if _, err := object.LookupPath(ctx, res.Tree, wantPath); err != nil {
			t.Fatalf("missing %q in merged tree: %v", wantPath, err)
		}
	}
}

func TestTreesExternalInvalidEntriesFailWithExactPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newMemObjStore(object.SHA1)

	validSub := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"ok.txt": regFile("ok\n"),
	})
	blobA, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("blob-a\n"))
	if err != nil {
		t.Fatal(err)
	}
	blobB, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("blob-b\n"))
	if err != nil {
		t.Fatal(err)
	}
	emptyRoot := mustTreeFromFiles(ctx, s, nil)
	oursMarker := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"ours.txt": regFile("ours\n"),
	})
	theirsRoot := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"theirs.txt": regFile("theirs\n"),
	})

	// 1. Deferred trivial directory merge with invalid directory entry names must fail with InvalidMergeTreeError (not silently drop the directory).
	for _, badDirName := range []string{"..", "a/b"} {
		badOurs := objectlessTree{
			Tree: oursMarker,
			entries: []object.Entry{
				objectlessEntry{
					fmt:  object.SHA1,
					name: badDirName,
					mode: object.ModeDir,
					id:   validSub.ID(),
				},
			},
		}
		_, err := merge.Trees(ctx, s, emptyRoot, badOurs, theirsRoot, merge.DefaultTreeOptions())
		var invErr *merge.InvalidMergeTreeError
		if !errors.As(err, &invErr) || invErr.Path != badDirName {
			t.Fatalf("Trees(deferred bad dir %q) err = %v (inv=%+v), want InvalidMergeTreeError at Path=%q", badDirName, err, invErr, badDirName)
		}
	}

	// 2. Unchanged external entries under "sub" must report InvalidMergeTreeError.Path as "sub/<entry>" rather than "sub".
	cases := []struct {
		name     string
		badEntry objectlessEntry
		wantPath string
	}{
		{
			name: "dotdot_under_sub",
			badEntry: objectlessEntry{
				fmt:     object.SHA1,
				name:    "..",
				mode:    object.ModeRegular,
				id:      blobA.ID(),
				fakeObj: blobA,
				hasObj:  true,
			},
			wantPath: "sub/..",
		},
		{
			name: "wrong_kind_under_sub",
			badEntry: objectlessEntry{
				fmt:     object.SHA1,
				name:    "badkind",
				mode:    object.ModeRegular,
				id:      validSub.ID(),
				fakeObj: validSub,
				hasObj:  true,
			},
			wantPath: "sub/badkind",
		},
		{
			name: "mismatched_target_id_under_sub",
			badEntry: objectlessEntry{
				fmt:     object.SHA1,
				name:    "badid",
				mode:    object.ModeRegular,
				id:      blobA.ID(),
				fakeObj: blobB,
				hasObj:  true,
			},
			wantPath: "sub/badid",
		},
	}
	for _, tc := range cases {
		subTree := objectlessTree{
			Tree:    validSub,
			entries: []object.Entry{tc.badEntry},
		}
		oursSubValid := mustTreeFromFiles(ctx, s, map[string]fileSpec{"ours_extra.txt": regFile("ours-extra\n")})
		oursSubEnts, _ := oursSubValid.Entries(ctx)
		oursSubTree := objectlessTree{
			Tree:    oursSubValid,
			entries: append(slices.Clone(oursSubEnts), tc.badEntry),
		}
		theirsSubValid := mustTreeFromFiles(ctx, s, map[string]fileSpec{"extra.txt": regFile("extra\n")})
		theirsSubEnts, _ := theirsSubValid.Entries(ctx)
		theirsSubTree := objectlessTree{
			Tree:    theirsSubValid,
			entries: append(slices.Clone(theirsSubEnts), tc.badEntry),
		}
		baseRoot := mustTreeFromFiles(ctx, s, map[string]fileSpec{"keep.txt": regFile("keep\n")})
		baseEnts, _ := baseRoot.Entries(ctx)
		dirEnt := objectlessEntry{
			fmt:     object.SHA1,
			name:    "sub",
			mode:    object.ModeDir,
			id:      validSub.ID(),
			fakeObj: subTree,
			hasObj:  true,
		}
		oursDirEnt := objectlessEntry{
			fmt:     object.SHA1,
			name:    "sub",
			mode:    object.ModeDir,
			id:      oursSubValid.ID(),
			fakeObj: oursSubTree,
			hasObj:  true,
		}
		theirsDirEnt := objectlessEntry{
			fmt:     object.SHA1,
			name:    "sub",
			mode:    object.ModeDir,
			id:      theirsSubValid.ID(),
			fakeObj: theirsSubTree,
			hasObj:  true,
		}
		baseWrap := objectlessTree{Tree: baseRoot, entries: append(slices.Clone(baseEnts), dirEnt)}
		oursRoot := mustTreeFromFiles(ctx, s, map[string]fileSpec{"keep.txt": regFile("keep\n"), "o.txt": regFile("o\n")})
		oursEnts, _ := oursRoot.Entries(ctx)
		oursWrap := objectlessTree{Tree: oursRoot, entries: append(slices.Clone(oursEnts), oursDirEnt)}
		theirsRootMod := mustTreeFromFiles(ctx, s, map[string]fileSpec{"keep.txt": regFile("keep\n"), "t.txt": regFile("t\n")})
		theirsModEnts, _ := theirsRootMod.Entries(ctx)
		theirsWrap := objectlessTree{Tree: theirsRootMod, entries: append(slices.Clone(theirsModEnts), theirsDirEnt)}

		_, err := merge.Trees(ctx, s, baseWrap, oursWrap, theirsWrap, merge.DefaultTreeOptions())
		var invErr *merge.InvalidMergeTreeError
		if !errors.As(err, &invErr) || invErr.Path != tc.wantPath {
			t.Fatalf("Trees(%s) err = %v (inv=%+v), want InvalidMergeTreeError at Path=%q", tc.name, err, invErr, tc.wantPath)
		}
	}
}

func TestTreesCopiedSubdirDirRenameDistinctDFAndCleanSplit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newMemObjStore(object.SHA1)
	bodyA := "alpha\nbeta\ngamma\ndelta\nepsilon\nzeta\neta\ntheta\n"
	bodyB := "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"

	// 1. Directory rename relocating an added file into an unchanged copied
	// subdirectory (both clean placement and blocked file-in-way inside it).
	dirBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"old/a.txt":        regFile(bodyA),
		"new/sub/keep.txt": regFile("keep\n"),
	})
	dirOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"new/a.txt":        regFile(bodyA),
		"new/sub/keep.txt": regFile("keep\n"),
	})
	dirTheirsClean := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"old/a.txt":         regFile(bodyA),
		"old/sub/added.txt": regFile("added\n"),
		"new/sub/keep.txt":  regFile("keep\n"),
	})
	optsTrue := merge.DefaultTreeOptions()
	optsTrue.DirectoryRenames = merge.DirectoryRenamesTrue
	resCopiedClean, err := merge.Trees(ctx, s, dirBase, dirOurs, dirTheirsClean, optsTrue)
	if err != nil || !resCopiedClean.Clean() {
		t.Fatalf("dir rename into copied subdir (clean) = (conflicts=%+v, notices=%+v, err=%v)", resCopiedClean.Conflicts, resCopiedClean.Notices, err)
	}
	flatCopiedClean, err := readTreeFlat(ctx, resCopiedClean.Tree)
	if err != nil {
		t.Fatalf("readTreeFlat(resCopiedClean): %v", err)
	}
	if flatCopiedClean["new/sub/keep.txt"].content != "keep\n" || flatCopiedClean["new/sub/added.txt"].content != "added\n" {
		t.Fatalf("dir rename into copied subdir entries = %+v", flatCopiedClean)
	}
	if _, stillOld := flatCopiedClean["old/sub/added.txt"]; stillOld {
		t.Fatalf("old/sub/added.txt should have been relocated: %+v", flatCopiedClean)
	}

	dirTheirsBlocked := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"old/a.txt":        regFile(bodyA),
		"old/sub/keep.txt": regFile("other-keep\n"),
		"new/sub/keep.txt": regFile("keep\n"),
	})
	resCopiedBlocked, err := merge.Trees(ctx, s, dirBase, dirOurs, dirTheirsBlocked, optsTrue)
	if err != nil || resCopiedBlocked.Clean() || !slices.ContainsFunc(resCopiedBlocked.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeConflictDirRenameFileInWay
	}) {
		t.Fatalf("dir rename blocked inside copied subdir = (clean=%v, notices=%+v, err=%v), want NoticeConflictDirRenameFileInWay",
			resCopiedBlocked.Clean(), resCopiedBlocked.Notices, err)
	}

	// 2. Directory split on ours with ZERO additions under the split directory
	// on theirs must remain clean (no spurious NoticeConflictDirRenameUnclearSplit).
	splitBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"old/f1.txt": regFile(bodyA),
		"old/f2.txt": regFile(bodyB),
	})
	splitOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"dirA/f1.txt": regFile(bodyA),
		"dirB/f2.txt": regFile(bodyB),
	})
	splitTheirsNoAdd := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"old/f1.txt": regFile(bodyA + "edit1\n"),
		"old/f2.txt": regFile(bodyB + "edit2\n"),
	})
	resSplitClean, err := merge.Trees(ctx, s, splitBase, splitOurs, splitTheirsNoAdd, optsTrue)
	if err != nil || !resSplitClean.Clean() {
		t.Fatalf("dir split with no opposite-side additions = (clean=%v, conflicts=%+v, notices=%+v, err=%v)",
			resSplitClean.Clean(), resSplitClean.Conflicts, resSplitClean.Notices, err)
	}
	if slices.ContainsFunc(resSplitClean.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeConflictDirRenameUnclearSplit
	}) {
		t.Fatalf("unexpected NoticeConflictDirRenameUnclearSplit with no additions: %+v", resSplitClean.Notices)
	}

	// 3. Rename-vs-type-change onto opposite side's directory keeps the
	// type-changed entry cleanly at src and reports modify/delete + D/F at p
	// (relocating p~theirs under MaterializeConflicts=true and p~base under Inner=true).
	dfBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"src": regFile(bodyA),
		"p/c": regFile("base-child\n"),
	})
	dfOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"src": {mode: object.ModeSymlink, content: "symlink-target"},
		"p/c": regFile("ours-child\n"),
	})
	dfTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"p": regFile(bodyA + "theirs-edit\n"),
	})

	matOpts := merge.DefaultTreeOptions()
	matOpts.MaterializeConflicts = true
	resDFMat, err := merge.Trees(ctx, s, dfBase, dfOurs, dfTheirs, matOpts)
	if err != nil || resDFMat.Clean() {
		t.Fatalf("rename-vs-type-change + D/F (materialize) = (clean=%v, conflicts=%+v, err=%v)", resDFMat.Clean(), resDFMat.Conflicts, err)
	}
	flatDFMat, err := readTreeFlat(ctx, resDFMat.Tree)
	if err != nil {
		t.Fatalf("readTreeFlat(resDFMat): %v", err)
	}
	if flatDFMat["src"].mode != object.ModeSymlink || flatDFMat["src"].content != "symlink-target" {
		t.Fatalf("rename-vs-type-change must keep symlink cleanly at src: %+v", flatDFMat)
	}
	if _, hasChild := flatDFMat["p/c"]; !hasChild {
		t.Fatalf("rename-vs-type-change + D/F (materialize) missing p/c: %+v", flatDFMat)
	}
	if _, hasOurs := flatDFMat["p~ours"]; hasOurs {
		t.Fatalf("rename-vs-type-change must not teleport symlink to p~ours: %+v", flatDFMat)
	}
	if _, hasTheirs := flatDFMat["p~theirs"]; !hasTheirs {
		t.Fatalf("rename-vs-type-change + D/F (materialize) missing p~theirs: %+v", flatDFMat)
	}

	innerOpts := merge.DefaultTreeOptions()
	innerOpts.Inner = true
	innerOpts.Depth = 1
	resDFInner, err := merge.Trees(ctx, s, dfBase, dfOurs, dfTheirs, innerOpts)
	if err != nil {
		t.Fatalf("rename-vs-type-change + D/F (inner) failed: %v", err)
	}
	flatDFInner, err := readTreeFlat(ctx, resDFInner.Tree)
	if err != nil {
		t.Fatalf("readTreeFlat(resDFInner): %v", err)
	}
	if flatDFInner["src"].mode != object.ModeSymlink {
		t.Fatalf("rename-vs-type-change + D/F (inner) missing symlink src: %+v", flatDFInner)
	}
	if _, hasChild := flatDFInner["p/c"]; !hasChild {
		t.Fatalf("rename-vs-type-change + D/F (inner) missing p/c: %+v", flatDFInner)
	}
	if _, hasReloc := flatDFInner["p~Temporary merge branch 2"]; !hasReloc {
		t.Fatalf("rename-vs-type-change + D/F (inner) missing relocated p~Temporary merge branch 2: %+v", flatDFInner)
	}

	// 4. Bidirectional directory renames targeting the same unchanged copied
	// subdirectory must not silently overwrite an existing file inside it.
	biBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"dirA/a1.txt":             regFile(bodyA + "a1\n"),
		"dirA/a2.txt":             regFile(bodyB + "a2\n"),
		"dirB/b1.txt":             regFile(bodyA + "b1\n"),
		"dirB/b2.txt":             regFile(bodyB + "b2\n"),
		"shared/sub/existing.txt": regFile("keep\n"),
	})
	biOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"shared/a1.txt":           regFile(bodyA + "a1\n"),
		"shared/a2.txt":           regFile(bodyB + "a2\n"),
		"dirB/b1.txt":             regFile(bodyA + "b1\n"),
		"dirB/b2.txt":             regFile(bodyB + "b2\n"),
		"dirB/sub/existing.txt":   regFile("from-ours\n"),
		"shared/sub/existing.txt": regFile("keep\n"),
	})
	biTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"shared/b1.txt":           regFile(bodyA + "b1\n"),
		"shared/b2.txt":           regFile(bodyB + "b2\n"),
		"dirA/a1.txt":             regFile(bodyA + "a1\n"),
		"dirA/a2.txt":             regFile(bodyB + "a2\n"),
		"dirA/sub/new.txt":        regFile("from-theirs\n"),
		"shared/sub/existing.txt": regFile("keep\n"),
	})
	resBi, err := merge.Trees(ctx, s, biBase, biOurs, biTheirs, optsTrue)
	if err != nil || resBi.Clean() {
		t.Fatalf("bidirectional dir rename onto copied subdir = (clean=%v, notices=%+v, err=%v), want NoticeConflictDirRenameFileInWay",
			resBi.Clean(), resBi.Notices, err)
	}
	if !slices.ContainsFunc(resBi.Notices, func(n merge.Notice) bool { return n.Type == merge.NoticeConflictDirRenameFileInWay }) {
		t.Fatalf("bidirectional dir rename missing NoticeConflictDirRenameFileInWay: %+v", resBi.Notices)
	}
	flatBi, err := readTreeFlat(ctx, resBi.Tree)
	if err != nil {
		t.Fatalf("readTreeFlat(resBi): %v", err)
	}
	if flatBi["shared/sub/existing.txt"].content != "keep\n" || flatBi["dirB/sub/existing.txt"].content != "from-ours\n" || flatBi["shared/sub/new.txt"].content != "from-theirs\n" {
		t.Fatalf("bidirectional dir rename onto copied subdir corrupted entries: %+v", flatBi)
	}
}

func TestTreesEdgeCasesRenameCacheNoticesAndDirRenames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newMemObjStore(object.SHA1)
	bodyA := "alpha\nbeta\ngamma\ndelta\nepsilon\nzeta\neta\ntheta\n"
	bodyB := "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"

	// 1. Custom DetectionPolicy returning a self-rename (oldPath == newPath) must
	// not delete the entry.
	selfBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"keep.txt": regFile(bodyA),
		"del.txt":  regFile(bodyB),
	})
	selfOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"keep.txt": regFile(bodyA + "ours\n"),
		"add.txt":  regFile(bodyB),
	})
	selfTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"keep.txt": regFile(bodyA),
		"del.txt":  regFile(bodyB + "theirs\n"),
	})
	selfOpts := merge.DefaultTreeOptions()
	selfOpts.DetectionPolicy = diff.DetectionPolicyFunc(func(_ context.Context, req diff.PolicyRequest) (diff.DetectionReport, error) {
		var out []diff.TreeDifference
		for _, d := range req.Differences {
			if d.Old.Present {
				out = append(out, diff.TreeDifference{
					Path:   "keep.txt",
					Old:    diff.Side{Present: true, Path: "keep.txt", Mode: object.ModeRegular},
					New:    diff.Side{Present: true, Path: "keep.txt", Mode: object.ModeRegular},
					Status: diff.StatusRenamed,
				})
				break
			}
		}
		return diff.DetectionReport{Differences: out}, nil
	})
	resSelf, err := merge.Trees(ctx, s, selfBase, selfOurs, selfTheirs, selfOpts)
	if err != nil {
		t.Fatalf("self-rename custom policy failed: %v", err)
	}
	flatSelf, err := readTreeFlat(ctx, resSelf.Tree)
	if err != nil {
		t.Fatalf("readTreeFlat(resSelf): %v", err)
	}
	if flatSelf["keep.txt"].content != bodyA+"ours\n" {
		t.Fatalf("self-rename must preserve keep.txt, got %+v", flatSelf)
	}

	// 2. Base-present file deleted on addSide blocks directory rename and preserves
	// its modify/delete conflict rather than merging an unrelated new file onto it.
	blkBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"olddir/f1.txt":     regFile(bodyA),
		"olddir/f2.txt":     regFile(bodyB),
		"newdir/victim.txt": regFile("victim-base\n"),
	})
	blkOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"newdir/f1.txt":     regFile(bodyA),
		"newdir/f2.txt":     regFile(bodyB),
		"newdir/victim.txt": regFile("victim-ours\n"),
	})
	blkTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"olddir/f1.txt":     regFile(bodyA),
		"olddir/f2.txt":     regFile(bodyB),
		"olddir/victim.txt": regFile("BRAND_NEW\n"),
	})
	dirTrueOpts := merge.DefaultTreeOptions()
	dirTrueOpts.DirectoryRenames = merge.DirectoryRenamesTrue
	resBlk, err := merge.Trees(ctx, s, blkBase, blkOurs, blkTheirs, dirTrueOpts)
	if err != nil || resBlk.Clean() {
		t.Fatalf("base-file blocker = (clean=%v, err=%v)", resBlk.Clean(), err)
	}
	if !slices.ContainsFunc(resBlk.Notices, func(n merge.Notice) bool { return n.Type == merge.NoticeConflictDirRenameFileInWay }) {
		t.Fatalf("expected NoticeConflictDirRenameFileInWay, got %+v", resBlk.Notices)
	}
	if !slices.ContainsFunc(resBlk.Conflicts, func(c merge.Conflict) bool {
		return c.Path == "newdir/victim.txt" && c.Kind == merge.ConflictModifyDelete
	}) {
		t.Fatalf("expected ConflictModifyDelete at newdir/victim.txt, got %+v", resBlk.Conflicts)
	}

	// 3. Nested directory renames propagate votes upward from old/sub -> new/sub
	// to relocate both old/added.txt and old/newsub/added.txt.
	nestBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"old/sub/f1.txt": regFile(bodyA),
		"old/sub/f2.txt": regFile(bodyB),
	})
	nestOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"new/sub/f1.txt": regFile(bodyA),
		"new/sub/f2.txt": regFile(bodyB),
	})
	nestTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"old/sub/f1.txt":       regFile(bodyA),
		"old/sub/f2.txt":       regFile(bodyB),
		"old/added.txt":        regFile("direct\n"),
		"old/newsub/added.txt": regFile("nested-new\n"),
	})
	resNest, err := merge.Trees(ctx, s, nestBase, nestOurs, nestTheirs, dirTrueOpts)
	if err != nil || !resNest.Clean() {
		t.Fatalf("nested dir rename = (clean=%v, conflicts=%+v, notices=%+v, err=%v)", resNest.Clean(), resNest.Conflicts, resNest.Notices, err)
	}
	flatNest, _ := readTreeFlat(ctx, resNest.Tree)
	if flatNest["new/added.txt"].content != "direct\n" || flatNest["new/newsub/added.txt"].content != "nested-new\n" {
		t.Fatalf("nested dir rename entries = %+v", flatNest)
	}

	// 4. Transitive directory re-rename (dumbdir -> smrtdir on ours, otherdir -> dumbdir on theirs)
	// skips the transitive relocation with NoticeDirRenameSkippedBothSides.
	transBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"dumbdir/afile":  regFile(bodyA),
		"otherdir/x1":    regFile(bodyB),
		"otherdir/x2":    regFile(bodyA + "x2\n"),
		"otherdir/bfile": regFile("keep\n"),
	})
	transOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"smrtdir/afile":  regFile(bodyA),
		"otherdir/x1":    regFile(bodyB),
		"otherdir/x2":    regFile(bodyA + "x2\n"),
		"otherdir/bfile": regFile("keep\n"),
		"otherdir/added": regFile("from-ours\n"),
	})
	transTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"dumbdir/afile": regFile(bodyA),
		"dumbdir/x1":    regFile(bodyB),
		"dumbdir/x2":    regFile(bodyA + "x2\n"),
		"dumbdir/bfile": regFile("keep\n"),
		"dumbdir/added": regFile("from-theirs\n"),
	})
	resTrans, err := merge.Trees(ctx, s, transBase, transOurs, transTheirs, dirTrueOpts)
	if err != nil || !resTrans.Clean() {
		t.Fatalf("transitive dir re-rename = (clean=%v, conflicts=%+v, notices=%+v, err=%v)", resTrans.Clean(), resTrans.Conflicts, resTrans.Notices, err)
	}
	if !slices.ContainsFunc(resTrans.Notices, func(n merge.Notice) bool { return n.Type == merge.NoticeDirRenameSkippedBothSides }) {
		t.Fatalf("expected NoticeDirRenameSkippedBothSides, got %+v", resTrans.Notices)
	}
	flatTrans, _ := readTreeFlat(ctx, resTrans.Tree)
	if flatTrans["smrtdir/added"].content != "from-theirs\n" || flatTrans["otherdir/added"].content != "from-ours\n" {
		t.Fatalf("transitive dir re-rename entries = %+v", flatTrans)
	}

	// 5. NoticeConflictContents emitted alongside binary, mode-only, symlink, and submodule conflicts.
	hasContentsNotice := func(notices []merge.Notice) bool {
		return slices.ContainsFunc(notices, func(n merge.Notice) bool { return n.Type == merge.NoticeConflictContents })
	}
	binBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"b.bin": regFile("a\x00base")})
	binOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"b.bin": regFile("a\x00ours")})
	binTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"b.bin": regFile("a\x00theirs")})
	resBin, err := merge.Trees(ctx, s, binBase, binOurs, binTheirs, merge.DefaultTreeOptions())
	if err != nil || !hasContentsNotice(resBin.Notices) {
		t.Fatalf("binary conflict missing NoticeConflictContents: notices=%+v err=%v", resBin.Notices, err)
	}
	modeOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"m.sh": {mode: object.ModeRegular, content: "same\n"}})
	modeTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"m.sh": {mode: object.ModeExecutable, content: "same\n"}})
	resMode, err := merge.Trees(ctx, s, nil, modeOurs, modeTheirs, merge.DefaultTreeOptions())
	if err != nil || !hasContentsNotice(resMode.Notices) {
		t.Fatalf("mode-only conflict missing NoticeConflictContents: notices=%+v err=%v", resMode.Notices, err)
	}
	symBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"lnk": {mode: object.ModeSymlink, content: "base"}})
	symOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"lnk": {mode: object.ModeSymlink, content: "ours"}})
	symTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"lnk": {mode: object.ModeSymlink, content: "theirs"}})
	resSym, err := merge.Trees(ctx, s, symBase, symOurs, symTheirs, merge.DefaultTreeOptions())
	if err != nil || !hasContentsNotice(resSym.Notices) {
		t.Fatalf("symlink conflict missing NoticeConflictContents: notices=%+v err=%v", resSym.Notices, err)
	}
	subBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"sub": {mode: object.ModeGitlink, gitlink: sampleID(object.SHA1, 0x01)}})
	subOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"sub": {mode: object.ModeGitlink, gitlink: sampleID(object.SHA1, 0x02)}})
	subTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"sub": {mode: object.ModeGitlink, gitlink: sampleID(object.SHA1, 0x03)}})
	resSub, err := merge.Trees(ctx, s, subBase, subOurs, subTheirs, merge.DefaultTreeOptions())
	if err != nil || !hasContentsNotice(resSub.Notices) {
		t.Fatalf("submodule conflict missing NoticeConflictContents: notices=%+v err=%v", resSub.Notices, err)
	}

	// 6. 1-to-2 rename + single-side rename onto one target must be independent of
	// alphabetical path order (aaa.txt vs zzz.txt).
	for _, singleName := range []string{"aaa.txt", "zzz.txt"} {
		ordBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
			singleName: regFile(bodyA),
			"old.txt":  regFile(bodyB),
		})
		ordOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
			"new2.txt": regFile(bodyA),
			"new1.txt": regFile(bodyB),
		})
		ordTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
			singleName: regFile(bodyA + "theirs-edit\n"),
			"new2.txt": regFile(bodyB),
		})
		resOrd, err := merge.Trees(ctx, s, ordBase, ordOurs, ordTheirs, merge.DefaultTreeOptions())
		if err != nil || !slices.ContainsFunc(resOrd.Notices, func(n merge.Notice) bool { return n.Type == merge.NoticeConflictRenameRename }) {
			t.Fatalf("1to2 + single rename (%s) missing NoticeConflictRenameRename: notices=%+v err=%v", singleName, resOrd.Notices, err)
		}
	}

	// 7. Clean 2-to-1 colliding rename where both premerges produce identical
	// content resolves cleanly without spurious forceConflict.
	c21Base := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"src1.txt": regFile(bodyA + "same\n"),
		"src2.txt": regFile(bodyA + "same\n"),
	})
	c21Ours := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"target.txt": regFile(bodyA + "final\n"),
		"src2.txt":   regFile(bodyA + "same\n"),
	})
	c21Theirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"src1.txt":   regFile(bodyA + "same\n"),
		"target.txt": regFile(bodyA + "final\n"),
	})
	resC21, err := merge.Trees(ctx, s, c21Base, c21Ours, c21Theirs, merge.DefaultTreeOptions())
	if err != nil || !resC21.Clean() {
		t.Fatalf("clean 2to1 identical premerge = (clean=%v, conflicts=%+v, notices=%+v, err=%v)", resC21.Clean(), resC21.Conflicts, resC21.Notices, err)
	}

	// 8. Entry-kind guards:
	// 8a. 2-to-1 rename where one source was replaced with a gitlink must not crash trying to read commit as blob.
	glID := sampleID(object.SHA1, 0x42)
	gl21Base := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"old1.txt": regFile(bodyA),
		"old2.txt": regFile(bodyB),
	})
	gl21Ours := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"dst.txt":  regFile(bodyA),
		"old2.txt": {mode: object.ModeGitlink, gitlink: glID},
	})
	gl21Theirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"old1.txt": {mode: object.ModeGitlink, gitlink: glID},
		"dst.txt":  regFile(bodyB),
	})
	if _, err := merge.Trees(ctx, s, gl21Base, gl21Ours, gl21Theirs, merge.DefaultTreeOptions()); err != nil {
		t.Fatalf("2to1 rename with gitlink typechange failed: %v", err)
	}

	// 8b. Symlink base sharing exact blob ID with regular ours must run 2-way add/add, not fast-forward to theirs.
	symRegBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"x": {mode: object.ModeSymlink, content: "hello\n"}})
	symRegOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"x": regFile("hello\n")})
	symRegTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"x": regFile("world\n")})
	resSymReg, err := merge.Trees(ctx, s, symRegBase, symRegOurs, symRegTheirs, merge.DefaultTreeOptions())
	if err != nil || resSymReg.Clean() {
		t.Fatalf("symlink base + regular ours with same blob ID must conflict (2-way add/add), got clean=%v err=%v", resSymReg.Clean(), err)
	}

	// 9. RenameCache safety: mid-run cancellation leaves prior cache intact, and
	// SimilarityMinimum change invalidates warm reuse.
	rc := merge.NewRenameCache()
	rcBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"olddir/f1.txt": regFile(bodyA),
		"olddir/f2.txt": regFile(bodyB),
	})
	rcOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"newdir/f1.txt": regFile(bodyA),
		"newdir/f2.txt": regFile(bodyB),
	})
	rcTheirs1 := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"olddir/f1.txt": regFile(bodyA),
		"olddir/f2.txt": regFile(bodyB),
		"olddir/s1.txt": regFile("step1\n"),
	})
	rcOpts := merge.DefaultTreeOptions()
	rcOpts.DirectoryRenames = merge.DirectoryRenamesTrue
	rcOpts.RenameCache = rc
	resRC1, err := merge.Trees(ctx, s, rcBase, rcOurs, rcTheirs1, rcOpts)
	if err != nil || !resRC1.Clean() {
		t.Fatalf("rc step 1 = (%+v, %v)", resRC1.Conflicts, err)
	}
	// Canceled step 2 must not corrupt rc.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := merge.Trees(canceledCtx, s, rcTheirs1, resRC1.Tree, rcTheirs1, rcOpts); err == nil {
		t.Fatalf("canceled merge unexpectedly succeeded")
	}
	// Changing SimilarityMinimum must prevent blind warm reuse (runs fresh detection).
	rcTheirs2 := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"olddir/f1.txt": regFile(bodyA),
		"olddir/f2.txt": regFile(bodyB),
		"olddir/s1.txt": regFile("step1\n"),
		"olddir/s2.txt": regFile("step2\n"),
	})
	rcChangedOpts := rcOpts
	rcChangedOpts.SimilarityMinimum = 55000
	resRC2, err := merge.Trees(ctx, s, rcTheirs1, resRC1.Tree, rcTheirs2, rcChangedOpts)
	if err != nil || !resRC2.Clean() {
		t.Fatalf("rc step 2 (changed SimilarityMinimum) = (%+v, %v)", resRC2.Conflicts, err)
	}
	if len(resRC2.DetectionEvidence) == 0 {
		t.Fatalf("changing SimilarityMinimum must re-run detection rather than reusing stale warm cache")
	}

	// 10. Low edge cases:
	// 10a. Rename/delete with mode-only change (0644 -> 0755) must NOT emit extra NoticeConflictModifyDelete.
	rdBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"a.sh": regFile(bodyA)})
	rdOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"b.sh": {mode: object.ModeExecutable, content: bodyA}})
	rdTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{})
	resRD, err := merge.Trees(ctx, s, rdBase, rdOurs, rdTheirs, merge.DefaultTreeOptions())
	if err != nil || resRD.Clean() {
		t.Fatalf("rename/delete mode-only = (clean=%v, err=%v)", resRD.Clean(), err)
	}
	if slices.ContainsFunc(resRD.Notices, func(n merge.Notice) bool { return n.Type == merge.NoticeConflictModifyDelete }) {
		t.Fatalf("rename/delete mode-only must not emit extra NoticeConflictModifyDelete: %+v", resRD.Notices)
	}

	// 10b. Renormalizer is called even on a present 0-byte base blob.
	var sawEmptyBase bool
	rnOpts := merge.DefaultTreeOptions()
	rnOpts.Renormalize = true
	rnOpts.Renormalizer = merge.RenormalizerFunc(func(_ context.Context, _ string, content []byte) ([]byte, error) {
		if len(content) == 0 {
			sawEmptyBase = true
		}
		return content, nil
	})
	ebBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"e.txt": regFile("")})
	ebOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"e.txt": regFile("ours\n")})
	ebTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"e.txt": regFile("theirs\n")})
	if _, err := merge.Trees(ctx, s, ebBase, ebOurs, ebTheirs, rnOpts); err != nil {
		t.Fatalf("0-byte base renormalize failed: %v", err)
	}
	if !sawEmptyBase {
		t.Fatalf("Renormalizer was not called on present 0-byte base blob")
	}

	// 10c. ResolveMergeAttributes invoked at most once per text path.
	attrCalls := 0
	attrOpts := merge.DefaultTreeOptions()
	attrOpts.Content.Attributes = mergetext.AttributeResolverFunc(func(_ context.Context, _ string) (mergetext.PathAttributes, error) {
		attrCalls++
		return mergetext.PathAttributes{}, nil
	})
	atBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"t.txt": regFile("L1\nL2\nL3\n")})
	atOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"t.txt": regFile("L1-o\nL2\nL3\n")})
	atTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"t.txt": regFile("L1\nL2\nL3-t\n")})
	if _, err := merge.Trees(ctx, s, atBase, atOurs, atTheirs, attrOpts); err != nil {
		t.Fatalf("attribute single-call merge failed: %v", err)
	}
	if attrCalls != 1 {
		t.Fatalf("ResolveMergeAttributes called %d times for one path, want 1", attrCalls)
	}

	// 10d. Symlink FavorOurs must NOT record a PathSettlement on 1-to-2 rename premerge.
	sym12Base := mustTreeFromFiles(ctx, s, map[string]fileSpec{"old": {mode: object.ModeSymlink, content: "base-target"}})
	sym12Ours := mustTreeFromFiles(ctx, s, map[string]fileSpec{"new1": {mode: object.ModeSymlink, content: "ours-target"}})
	sym12Theirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"new2": {mode: object.ModeSymlink, content: "theirs-target"}})
	symFavOpts := merge.DefaultTreeOptions()
	symFavOpts.Content.Favor = mergetext.FavorOurs
	resSym12, err := merge.Trees(ctx, s, sym12Base, sym12Ours, sym12Theirs, symFavOpts)
	if err != nil {
		t.Fatalf("1to2 symlink FavorOurs failed: %v", err)
	}
	if len(resSym12.Settlements) != 0 {
		t.Fatalf("1to2 symlink premerge must not emit spurious PathSettlement, got %+v", resSym12.Settlements)
	}

	// 10e. Custom PathResolver is invoked on inner distinct-mode conflicts.
	innerDistinctCalled := false
	innerResOpts := merge.DefaultTreeOptions()
	innerResOpts.Inner = true
	innerResOpts.Depth = 1
	innerResOpts.Resolver = merge.PathResolverFunc(func(_ context.Context, req merge.PathResolveRequest) (merge.PathResolveAnswer, error) {
		innerDistinctCalled = true
		return merge.PathResolveAnswer{
			Settled:  true,
			Resolver: "keep-ours",
			Assignments: []merge.PathAssignment{{
				Path:    "f",
				Present: true,
				Mode:    req.Conflicts[0].Ours.Mode,
				ID:      req.Conflicts[0].Ours.ID,
			}},
		}, nil
	})
	idBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"f": regFile("base\n")})
	idOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"f": regFile("ours\n")})
	idTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"f": {mode: object.ModeSymlink, content: "target"}})
	resInnerDistinct, err := merge.Trees(ctx, s, idBase, idOurs, idTheirs, innerResOpts)
	if err != nil || !innerDistinctCalled || !resInnerDistinct.Clean() {
		t.Fatalf("inner distinct-mode custom resolver = (called=%v, clean=%v, err=%v)", innerDistinctCalled, resInnerDistinct.Clean(), err)
	}

	// 10f. Rename/add where other side replaced symlink source with gitlink and
	// added a regular file at dst must take Subcase B instead of feeding gitlink
	// into symlink merge.
	sgBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{"old": {mode: object.ModeSymlink, content: "symlink-body"}})
	sgOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{"dst": {mode: object.ModeSymlink, content: "symlink-body"}})
	sgTheirs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"old": {mode: object.ModeGitlink, gitlink: glID},
		"dst": regFile("regular-body\n"),
	})
	sgOpts := merge.DefaultTreeOptions()
	sgOpts.Content.Favor = mergetext.FavorTheirs
	resSG, err := merge.Trees(ctx, s, sgBase, sgOurs, sgTheirs, sgOpts)
	if err != nil {
		t.Fatalf("symlink-vs-gitlink rename/add failed: %v", err)
	}
	for _, c := range resSG.Conflicts {
		if c.Path == "dst" && c.Ours != nil && c.Ours.Mode == object.ModeSymlink && c.Ours.ID == glID {
			t.Fatalf("symlink-vs-gitlink rename/add produced ModeSymlink pointing at gitlink commit ID: %+v", c)
		}
	}
}
