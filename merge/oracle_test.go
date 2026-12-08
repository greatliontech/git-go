//go:build gitgo_oracle

package merge_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/stipulator/stipulate"
)

func writeWorkFile(t *testing.T, repoDir, relPath string, data []byte, mode os.FileMode) {
	t.Helper()
	abs := filepath.Join(repoDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(abs, mode); err != nil {
		t.Fatal(err)
	}
}

func importGitRepoObjects(ctx context.Context, t *testing.T, h *testoracle.Harness, repoDir string) *memObjStore {
	t.Helper()
	store := newMemObjStore(object.SHA1)
	listRaw := h.Run(ctx, repoDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	for _, line := range strings.Split(strings.TrimSpace(string(listRaw)), "\n") {
		if line == "" {
			continue
		}
		hexStr, kindStr, ok := strings.Cut(line, " ")
		if !ok {
			t.Fatalf("unexpected cat-file line %q", line)
		}
		id, err := object.ParseID(object.SHA1, hexStr)
		if err != nil {
			t.Fatalf("ParseID(%q): %v", hexStr, err)
		}
		var kind object.Kind
		switch kindStr {
		case "blob":
			kind = object.KindBlob
		case "tree":
			kind = object.KindTree
		case "commit":
			kind = object.KindCommit
		case "tag":
			kind = object.KindTag
		default:
			t.Fatalf("unknown object kind %q", kindStr)
		}
		payload := h.Run(ctx, repoDir, "cat-file", kindStr, hexStr)
		store.putRaw(id, kind, payload)
	}
	return store
}

type oracleMergeTreeParsed struct {
	clean  bool
	treeID object.ID
	stages []merge.HigherStageEntry
}

func runOracleMergeTree(
	ctx context.Context,
	t *testing.T,
	h *testoracle.Harness,
	repoDir string,
	configs map[string]string,
	branch1, branch2 string,
) oracleMergeTreeParsed {
	t.Helper()
	stdout, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:     repoDir,
		Configs: configs,
		Args:    []string{"merge-tree", "--write-tree", "-z", branch1, branch2},
	})
	clean := true
	if err != nil {
		var exitErr *exec.ExitError
		if ok := errorAsExit(err, &exitErr); ok && exitErr.ExitCode() == 1 {
			clean = false
		} else {
			t.Fatalf("git merge-tree failed (err=%v, stderr=%s)", err, stderr)
		}
	}

	parts := bytes.Split(stdout, []byte{0})
	if len(parts) == 0 || len(parts[0]) == 0 {
		t.Fatalf("empty merge-tree stdout: %q", stdout)
	}
	treeID, pErr := object.ParseID(object.SHA1, string(parts[0]))
	if pErr != nil {
		t.Fatalf("ParseID(tree=%q): %v", parts[0], pErr)
	}

	var stages []merge.HigherStageEntry
	idx := 1
	for idx < len(parts) && len(parts[idx]) > 0 {
		rec := string(parts[idx])
		idx++

		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			t.Fatalf("unexpected stage record without tab %q", rec)
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			t.Fatalf("unexpected stage metadata %q", meta)
		}
		modeOct, mErr := strconv.ParseUint(fields[0], 8, 32)
		if mErr != nil {
			t.Fatalf("parse mode %q: %v", fields[0], mErr)
		}
		oid, oErr := object.ParseID(object.SHA1, fields[1])
		if oErr != nil {
			t.Fatalf("parse stage oid %q: %v", fields[1], oErr)
		}
		stNum, sErr := strconv.Atoi(fields[2])
		if sErr != nil {
			t.Fatalf("parse stage num %q: %v", fields[2], sErr)
		}
		stages = append(stages, merge.HigherStageEntry{
			Path:  path,
			Stage: stNum,
			Mode:  object.Mode(modeOct),
			ID:    oid,
		})
	}
	return oracleMergeTreeParsed{
		clean:  clean,
		treeID: treeID,
		stages: stages,
	}
}

func errorAsExit(err error, target **exec.ExitError) bool {
	for err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func TestOracleMergeTreeCommitsDirectoryRenamesAndCrissCross(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-stage-data",
		"REQ-merge-tree-types",
		"REQ-merge-tree-labels",
		"REQ-merge-tree-renames",
		"REQ-merge-tree-rename-cases",
		"REQ-merge-tree-directory-votes",
		"REQ-merge-tree-directory-policy",
		"REQ-merge-tree-directory-native",
		"REQ-merge-tree-commits",
		"REQ-merge-tree-base-label",
		"REQ-merge-tree-base-order",
		"REQ-merge-tree-virtual-base",
		"REQ-merge-tree-inner-conflicts",
		"REQ-merge-tree-marker-depth",
		"REQ-merge-tree-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	// Scenario 1: Clean 1-to-1 rename + edit, 1-to-2 rename conflict, D/F conflict, and directory renames!
	repo := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, filepath.Dir(repo), "init", "-b", "main", repo)

	sharedA := strings.Repeat("alpha line for rename similarity\n", 8)
	sharedB := strings.Repeat("beta line for dir rename vote\n", 8)
	writeWorkFile(t, repo, "ren.txt", []byte(sharedA), 0o644)
	writeWorkFile(t, repo, "olddir/f1.txt", []byte(sharedA+"f1\n"), 0o644)
	writeWorkFile(t, repo, "olddir/f2.txt", []byte(sharedB+"f2\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "base")

	// Branch "ours": move olddir -> newdir, rename ren.txt -> ren_ours.txt, add file "df"
	h.Run(ctx, repo, "checkout", "-b", "ours")
	h.Run(ctx, repo, "mv", "olddir", "newdir")
	h.Run(ctx, repo, "mv", "ren.txt", "ren_ours.txt")
	writeWorkFile(t, repo, "df", []byte("file on ours\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "ours")

	// Branch "theirs": add olddir/added.txt, rename ren.txt -> ren_theirs.txt, add directory "df/child.txt"
	h.Run(ctx, repo, "checkout", "-b", "theirs", "main")
	writeWorkFile(t, repo, "olddir/added.txt", []byte("added in olddir\n"), 0o644)
	h.Run(ctx, repo, "mv", "ren.txt", "ren_theirs.txt")
	writeWorkFile(t, repo, "df/child.txt", []byte("child under df\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "theirs")

	oursID, _ := object.ParseID(object.SHA1, h.RunTrimmed(ctx, repo, "rev-parse", "ours"))
	theirsID, _ := object.ParseID(object.SHA1, h.RunTrimmed(ctx, repo, "rev-parse", "theirs"))
	store := importGitRepoObjects(ctx, t, h, repo)
	cOursObj, _ := store.Object(ctx, oursID)
	cTheirsObj, _ := store.Object(ctx, theirsID)

	for _, tc := range []struct {
		cfgVal string
		pol    merge.DirectoryRenamePolicy
	}{
		{"false", merge.DirectoryRenamesFalse},
		{"true", merge.DirectoryRenamesTrue},
		{"conflict", merge.DirectoryRenamesConflict},
	} {
		want := runOracleMergeTree(ctx, t, h, repo, map[string]string{
			"merge.directoryRenames": tc.cfgVal,
		}, "ours", "theirs")

		opts := merge.DefaultCommitMergeOptions()
		opts.Tree.OursLabel = "ours"
		opts.Tree.TheirsLabel = "theirs"
		opts.Tree.MaterializeConflicts = true
		opts.Tree.DirectoryRenames = tc.pol

		got, err := merge.Commits(ctx, store, cOursObj.(object.Commit), cTheirsObj.(object.Commit), opts)
		if err != nil {
			t.Fatalf("Commits(dirRenames=%s): %v", tc.cfgVal, err)
		}
		if got.Clean() != want.clean {
			t.Fatalf("dirRenames=%s Clean() = %v, oracle = %v", tc.cfgVal, got.Clean(), want.clean)
		}
		if got.TreeID() != want.treeID {
			t.Fatalf("dirRenames=%s TreeID = %s, oracle = %s", tc.cfgVal, got.TreeID(), want.treeID)
		}
		if !slices.Equal(got.HigherStages(), want.stages) {
			t.Fatalf("dirRenames=%s HigherStages = %+v, oracle = %+v", tc.cfgVal, got.HigherStages(), want.stages)
		}
	}

	// Scenario 2: Criss-cross merge with inner conflict materialized into virtual base!
	ccRepo := filepath.Join(t.TempDir(), "crisscross")
	h.Run(ctx, filepath.Dir(ccRepo), "init", "-b", "main", ccRepo)
	writeWorkFile(t, ccRepo, "f.txt", []byte("1\n2\n3\n4\n5\n"), 0o644)
	h.Run(ctx, ccRepo, "add", ".")
	h.Run(ctx, ccRepo, "commit", "-m", "root")

	h.Run(ctx, ccRepo, "checkout", "-b", "a", "main")
	writeWorkFile(t, ccRepo, "f.txt", []byte("left-top\n2\n3\n4\n5\n"), 0o644)
	h.Run(ctx, ccRepo, "commit", "-am", "A")

	h.Run(ctx, ccRepo, "checkout", "-b", "b", "main")
	writeWorkFile(t, ccRepo, "f.txt", []byte("right-top\n2\n3\n4\n5\n"), 0o644)
	h.Run(ctx, ccRepo, "commit", "-am", "B")

	h.Run(ctx, ccRepo, "checkout", "-b", "m1", "a")
	_, _, _ = h.Execute(ctx, testoracle.RunRequest{Dir: ccRepo, Args: []string{"merge", "b"}})
	writeWorkFile(t, ccRepo, "f.txt", []byte("resolved-top\n2\n3\n4\nm1-bot\n"), 0o644)
	h.Run(ctx, ccRepo, "add", "f.txt")
	h.Run(ctx, ccRepo, "commit", "-m", "M1")

	h.Run(ctx, ccRepo, "checkout", "-b", "m2", "b")
	_, _, _ = h.Execute(ctx, testoracle.RunRequest{Dir: ccRepo, Args: []string{"merge", "a"}})
	writeWorkFile(t, ccRepo, "f.txt", []byte("resolved-top\n2\n3\n4\nm2-bot\n"), 0o644)
	h.Run(ctx, ccRepo, "add", "f.txt")
	h.Run(ctx, ccRepo, "commit", "-m", "M2")

	wantCC := runOracleMergeTree(ctx, t, h, ccRepo, nil, "m1", "m2")
	ccStore := importGitRepoObjects(ctx, t, h, ccRepo)
	m1ID, _ := object.ParseID(object.SHA1, h.RunTrimmed(ctx, ccRepo, "rev-parse", "m1"))
	m2ID, _ := object.ParseID(object.SHA1, h.RunTrimmed(ctx, ccRepo, "rev-parse", "m2"))
	cM1, _ := ccStore.Object(ctx, m1ID)
	cM2, _ := ccStore.Object(ctx, m2ID)

	ccOpts := merge.DefaultCommitMergeOptions()
	ccOpts.Tree.OursLabel = "m1"
	ccOpts.Tree.TheirsLabel = "m2"
	ccOpts.Tree.MaterializeConflicts = true
	gotCC, err := merge.Commits(ctx, ccStore, cM1.(object.Commit), cM2.(object.Commit), ccOpts)
	if err != nil {
		t.Fatalf("Commits(criss-cross): %v", err)
	}
	if gotCC.TreeID() != wantCC.treeID || !slices.Equal(gotCC.HigherStages(), wantCC.stages) {
		t.Fatalf("criss-cross mismatch:\ngot  tree=%s stages=%+v\nwant tree=%s stages=%+v",
			gotCC.TreeID(), gotCC.HigherStages(), wantCC.treeID, wantCC.stages)
	}
}

func TestOracleCommitAndTagBitForBitAndReflogWording(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-commit-native",
		"REQ-merge-commit-like-utf8",
		"REQ-merge-commit-history-commit",
		"REQ-merge-commit-tag-history-text",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repo := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, filepath.Dir(repo), "init", "-b", "main", repo)

	writeWorkFile(t, repo, "hello.txt", []byte("hello world\n"), 0o644)
	h.Run(ctx, repo, "add", ".")

	// 1. Native git commit with Signoff + Strip + Latin-1 invalid UTF-8 byte repair!
	rawInvalidMsg := []byte{'I', 'n', 'i', 't', ' ', 'c', 'a', 'f', 0xe9, ' ', ' ', '\n', '#', ' ', 'd', 'r', 'o', 'p', 'p', 'e', 'd', '\n'}
	msgFile := filepath.Join(t.TempDir(), "MSG")
	if err := os.WriteFile(msgFile, rawInvalidMsg, 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repo, "commit", "--cleanup=strip", "-s", "-F", msgFile)
	wantCommitHex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")
	wantReflogMsg := h.RunTrimmed(ctx, repo, "log", "-g", "-1", "--format=%gs", "refs/heads/main")

	// 2. Native git annotated tag with --create-reflog!
	h.Run(ctx, repo, "tag", "--create-reflog", "-a", "-m", "Release v1.0.0  \n# comment\n", "v1.0.0", "HEAD")
	wantTagObjHex := h.RunTrimmed(ctx, repo, "rev-parse", "refs/tags/v1.0.0")
	tagLogBytes, err := os.ReadFile(filepath.Join(repo, ".git", "logs", "refs", "tags", "v1.0.0"))
	if err != nil {
		t.Fatalf("read tag reflog: %v", err)
	}
	_, wantTagReflog, _ := strings.Cut(strings.TrimRight(string(tagLogBytes), "\n"), "\t")

	// Reproduce both in git-go!
	store := importGitRepoObjects(ctx, t, h, repo)
	treeHex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD^{tree}")
	treeID, _ := object.ParseID(object.SHA1, treeHex)
	treeObj, _ := store.Object(ctx, treeID)

	refs, refBrick, logBack := newMemRefStore(object.SHA1)
	refBrick.setSymbolic("HEAD", "refs/heads/main")

	stepIdent := testoracle.DefaultStepIdentity()
	when := object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0}
	actor := &merge.Actor{
		Name:  stepIdent.AuthorName,
		Email: stepIdent.AuthorEmail,
		When:  &when,
	}

	cReq := merge.DefaultCreateCommitRequest()
	cReq.Ref = reference.MustNewName("HEAD")
	cReq.Expectation = merge.Expect(reference.ExpectNoRef())
	cReq.HistoryMode = reflog.HistoryAlways
	cReq.Prepare.Tree = treeObj.(object.Tree)
	cReq.Prepare.Author = actor
	cReq.Prepare.Committer = actor
	cReq.Prepare.Message = rawInvalidMsg
	cReq.Prepare.CleanupMode = merge.CleanupStrip
	cReq.Prepare.Signoff = true
	cReq.Prepare.RepairUTF8 = true

	cRes, err := merge.CreateCommit(ctx, store, store, refs, cReq)
	if err != nil {
		t.Fatalf("CreateCommit: %v", err)
	}
	if cRes.ID().String() != wantCommitHex {
		gotBytes, _ := object.ReadAll(ctx, cRes.Prepared.Commit)
		wantBytes := h.Run(ctx, repo, "cat-file", "commit", wantCommitHex)
		t.Fatalf("Commit ID mismatch: got %s, oracle %s\ngot:\n%q\nwant:\n%q",
			cRes.ID(), wantCommitHex, gotBytes, wantBytes)
	}
	mainHist, _ := logBack.History(ctx, reference.MustNewName("refs/heads/main"))
	if len(mainHist) != 1 || mainHist[0].Message != wantReflogMsg {
		t.Fatalf("commit reflog = %+v, oracle = %q", mainHist, wantReflogMsg)
	}

	// Annotated tag + --create-reflog parity!
	abbrevHex := h.RunTrimmed(ctx, repo, "rev-parse", "--short", wantCommitHex)
	ann := merge.DefaultTagAnnotation()
	ann.Tagger = actor
	ann.Message = []byte("Release v1.0.0  \n# comment\n")
	tReq := merge.DefaultCreateTagRequest()
	tReq.Target = cRes.ID()
	tReq.Name = "v1.0.0"
	tReq.Annotation = &ann
	tReq.HistoryMode = reflog.HistoryAlways
	tReq.TargetAbbrevLen = len(abbrevHex)

	tRes, err := merge.CreateTag(ctx, store, store, refs, tReq)
	if err != nil {
		t.Fatalf("CreateTag: %v", err)
	}
	if tRes.RefTargetID().String() != wantTagObjHex {
		gotTagBytes, _ := object.ReadAll(ctx, tRes.Prepared.Tag)
		wantTagBytes := h.Run(ctx, repo, "cat-file", "tag", wantTagObjHex)
		t.Fatalf("Tag ID mismatch: got %s, oracle %s\ngot:\n%q\nwant:\n%q",
			tRes.RefTargetID(), wantTagObjHex, gotTagBytes, wantTagBytes)
	}
	tagHist, _ := logBack.History(ctx, tRes.Ref)
	if len(tagHist) != 1 || tagHist[0].Message != wantTagReflog {
		t.Fatalf("tag reflog = %+v, oracle = %q", tagHist, wantTagReflog)
	}
}

func stripOracleEditorHelpComments(raw []byte) string {
	// Native git appends "\n# Rebase <range> onto <onto> (<N> commands)\n# Commands:\n..."
	s := string(raw)
	if idx := strings.Index(s, "\n# Rebase "); idx >= 0 {
		s = s[:idx+1]
	}
	return strings.TrimRight(s, "\n") + "\n"
}

func TestOracleSequencePlanTodoAndReplayCommitParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-sequence-native-plan",
		"REQ-merge-sequence-native-commits",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repo := filepath.Join(t.TempDir(), "seqrepo")
	h.Run(ctx, filepath.Dir(repo), "init", "-b", "main", repo)

	writeWorkFile(t, repo, "base.txt", []byte("base\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "Base commit")

	// Advance main so rebase onto main actually rewrites!
	writeWorkFile(t, repo, "main.txt", []byte("main\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "Main advance")
	mainHex := h.RunTrimmed(ctx, repo, "rev-parse", "main")

	// Build feature topology from main~1 with a sub-branch, a merge, and a fixup!
	h.Run(ctx, repo, "checkout", "-b", "feature", "main~1")
	writeWorkFile(t, repo, "f1.txt", []byte("alpha\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "Add alpha")
	h.Run(ctx, repo, "branch", "stacked")
	stackedHex := h.RunTrimmed(ctx, repo, "rev-parse", "stacked")

	h.Run(ctx, repo, "checkout", "-b", "side-work")
	writeWorkFile(t, repo, "side.txt", []byte("side\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "Side work")

	h.Run(ctx, repo, "checkout", "feature")
	writeWorkFile(t, repo, "f2.txt", []byte("beta\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "Add beta")

	h.Run(ctx, repo, "merge", "--no-ff", "-m", "Merge branch 'side-work'", "side-work")

	writeWorkFile(t, repo, "f1.txt", []byte("alpha-fixed\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "fixup! Add alpha")
	featHex := h.RunTrimmed(ctx, repo, "rev-parse", "feature")
	sideHex := h.RunTrimmed(ctx, repo, "rev-parse", "side-work")

	store := importGitRepoObjects(ctx, t, h, repo)

	// 1. Capture native Git's generated git-rebase-todo via GIT_SEQUENCE_EDITOR that copies $1 before exiting 1!
	todoCapturePath := filepath.Join(t.TempDir(), "captured-todo")
	_, _, _ = h.Execute(ctx, testoracle.RunRequest{
		Dir: repo,
		ExtraEnv: map[string]string{
			"GIT_SEQUENCE_EDITOR": "cp \"$1\" \"" + todoCapturePath + "\" && false",
		},
		Args: []string{"rebase", "-i", "--rebase-merges", "--autosquash", "--update-refs", "-x", "true", "main"},
	})
	oracleTodoRaw, err := os.ReadFile(todoCapturePath)
	if err != nil {
		t.Fatalf("read captured oracle todo: %v", err)
	}
	wantTodo := stripOracleEditorHelpComments(oracleTodoRaw)

	// Determine abbreviation width used by native Git!
	shortSample := h.RunTrimmed(ctx, repo, "rev-parse", "--short", featHex)

	mustCommitByHex := func(hex string) object.Commit {
		id, pErr := object.ParseID(object.SHA1, hex)
		if pErr != nil {
			t.Fatal(pErr)
		}
		o, oErr := store.Object(ctx, id)
		if oErr != nil {
			t.Fatal(oErr)
		}
		return o.(object.Commit)
	}

	planReq := merge.DefaultPlanSequenceRequest()
	planReq.Branch = mustCommitByHex(featHex)
	planReq.BranchRef = reference.MustNewName("refs/heads/feature")
	planReq.Upstream = mustCommitByHex(mainHex)
	planReq.RebaseMerges = true
	planReq.Autosquash = true
	planReq.UpdateRefs = true
	planReq.ExecCommands = [][]byte{[]byte("true")}
	planReq.AbbrevLen = len(shortSample)
	planReq.LocalBranches = []merge.BranchDecoration{
		{Ref: reference.MustNewName("refs/heads/feature"), Target: mustCommitByHex(featHex).ID()},
		{Ref: reference.MustNewName("refs/heads/main"), Target: mustCommitByHex(mainHex).ID()},
		{Ref: reference.MustNewName("refs/heads/side-work"), Target: mustCommitByHex(sideHex).ID()},
		{Ref: reference.MustNewName("refs/heads/stacked"), Target: mustCommitByHex(stackedHex).ID()},
	}

	planRes, err := merge.PlanSequence(ctx, store, planReq)
	if err != nil {
		t.Fatalf("PlanSequence: %v", err)
	}
	gotTodo := strings.TrimRight(string(planRes.CanonicalTodoBytes), "\n") + "\n"
	if gotTodo != wantTodo {
		t.Fatalf("generated todo mismatch vs native Git:\ngot:\n%s\n--- want ---\n%s", gotTodo, wantTodo)
	}

	// 2. Compare CherryPick (-x -s), Revert, and RunSequence (rebase) commit IDs bit-for-bit against native Git!
	stepIdent := testoracle.DefaultStepIdentity()
	fixedSec := int64(1700001234)
	fixedWhen := object.RecordedTime{Seconds: fixedSec, OffsetMinutes: 0}
	fixedActor := &merge.Actor{
		Name:  stepIdent.CommitterName,
		Email: stepIdent.CommitterEmail,
		When:  &fixedWhen,
	}
	fixedStepIdent := testoracle.StepIdentity{
		AuthorName:     stepIdent.AuthorName,
		AuthorEmail:    stepIdent.AuthorEmail,
		AuthorDate:     "1700001234 +0000",
		CommitterName:  stepIdent.CommitterName,
		CommitterEmail: stepIdent.CommitterEmail,
		CommitterDate:  "1700001234 +0000",
	}

	// 2a. CherryPick -x -s of side-work onto main!
	h.Run(ctx, repo, "checkout", "-B", "cp-branch", mainHex)
	if _, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:      repo,
		Identity: &fixedStepIdent,
		Args:     []string{"cherry-pick", "-x", "-s", sideHex},
	}); err != nil {
		t.Fatalf("git cherry-pick failed: %v (%s)", err, stderr)
	}
	wantCPHex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

	cpReq := merge.DefaultCherryPickRequest()
	cpReq.CurrentTip = mustCommitByHex(mainHex)
	cpReq.Source = mustCommitByHex(sideHex)
	cpReq.Prepare.Committer = fixedActor
	cpReq.Prepare.RecordOrigin = true
	cpReq.Prepare.Signoff = true
	cpRes, err := merge.CherryPick(ctx, store, cpReq)
	if err != nil {
		t.Fatalf("merge.CherryPick: %v", err)
	}
	if cpRes.Commit.ID().String() != wantCPHex {
		gotB, _ := object.ReadAll(ctx, cpRes.Commit)
		wantB := h.Run(ctx, repo, "cat-file", "commit", wantCPHex)
		t.Fatalf("CherryPick commit ID mismatch: got %s, oracle %s\ngot:\n%q\nwant:\n%q", cpRes.Commit.ID(), wantCPHex, gotB, wantB)
	}

	// 2b. Revert of wantCPHex!
	storeWithCP := importGitRepoObjects(ctx, t, h, repo)
	if _, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:      repo,
		Identity: &fixedStepIdent,
		Args:     []string{"revert", "--no-edit", "HEAD"},
	}); err != nil {
		t.Fatalf("git revert failed: %v (%s)", err, stderr)
	}
	wantRevHex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

	cpCommitObj, _ := storeWithCP.Object(ctx, cpRes.Commit.ID())
	revReq := merge.DefaultRevertRequest()
	revReq.CurrentTip = cpCommitObj.(object.Commit)
	revReq.Source = cpCommitObj.(object.Commit)
	revReq.Prepare.Author = fixedActor
	revReq.Prepare.Committer = fixedActor
	revRes, err := merge.Revert(ctx, storeWithCP, revReq)
	if err != nil {
		t.Fatalf("merge.Revert: %v", err)
	}
	if revRes.Commit.ID().String() != wantRevHex {
		gotB, _ := object.ReadAll(ctx, revRes.Commit)
		wantB := h.Run(ctx, repo, "cat-file", "commit", wantRevHex)
		t.Fatalf("Revert commit ID mismatch: got %s, oracle %s\ngot:\n%q\nwant:\n%q", revRes.Commit.ID(), wantRevHex, gotB, wantB)
	}

	// 2c. Full RunSequence execution of the --rebase-merges --autosquash plan vs native Git!
	h.Run(ctx, repo, "checkout", "feature")
	if _, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:      repo,
		Identity: &fixedStepIdent,
		ExtraEnv: map[string]string{
			"GIT_SEQUENCE_EDITOR": "true",
		},
		Args: []string{"rebase", "-i", "--rebase-merges", "--autosquash", "--update-refs", "main"},
	}); err != nil {
		t.Fatalf("git rebase -i failed: %v (%s)", err, stderr)
	}
	wantRebasedHex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

	// Re-plan without -x "true" so instruction list matches the executed rebase!
	planNoExec := planReq
	planNoExec.ExecCommands = nil
	planNoExecRes, err := merge.PlanSequence(ctx, store, planNoExec)
	if err != nil {
		t.Fatalf("PlanSequence(no exec): %v", err)
	}
	runReq := merge.DefaultRunSequenceRequest()
	runReq.CurrentTip = planNoExecRes.Onto
	runReq.Onto = planNoExecRes.Onto
	runReq.Instructions = planNoExecRes.Instructions
	runReq.Options.Prepare.Committer = fixedActor
	runRes, err := merge.RunSequence(ctx, store, nil, nil, runReq)
	if err != nil || runRes.Stopped {
		t.Fatalf("RunSequence: (%+v, %v)", runRes, err)
	}
	if runRes.CurrentTip.ID().String() != wantRebasedHex {
		gotB, _ := object.ReadAll(ctx, runRes.CurrentTip)
		wantB := h.Run(ctx, repo, "cat-file", "commit", wantRebasedHex)
		t.Fatalf("RunSequence rebased commit ID mismatch: got %s, oracle %s\ngot:\n%q\nwant:\n%q",
			runRes.CurrentTip.ID(), wantRebasedHex, gotB, wantB)
	}
}

func TestOracleMergeTreeDistinctModesRenameDFAndDirRenameEdgeCases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	checkCase := func(
		t *testing.T,
		name string,
		configs map[string]string,
		dirPolicy merge.DirectoryRenamePolicy,
		setup func(repoDir string),
	) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			h.Run(ctx, repo, "init", "-b", "main")
			h.Run(ctx, repo, "config", "user.name", "Oracle")
			h.Run(ctx, repo, "config", "user.email", "oracle@example.com")
			setup(repo)

			want := runOracleMergeTree(ctx, t, h, repo, configs, "main", "theirs")
			store := importGitRepoObjects(ctx, t, h, repo)

			baseTreeHex := h.RunTrimmed(ctx, repo, "rev-parse", "base^{tree}")
			oursTreeHex := h.RunTrimmed(ctx, repo, "rev-parse", "main^{tree}")
			theirsTreeHex := h.RunTrimmed(ctx, repo, "rev-parse", "theirs^{tree}")

			baseID, _ := object.ParseID(object.SHA1, baseTreeHex)
			oursID, _ := object.ParseID(object.SHA1, oursTreeHex)
			theirsID, _ := object.ParseID(object.SHA1, theirsTreeHex)
			baseObj, _ := store.Object(ctx, baseID)
			oursObj, _ := store.Object(ctx, oursID)
			theirsObj, _ := store.Object(ctx, theirsID)

			opts := merge.DefaultTreeOptions()
			opts.MaterializeConflicts = true
			opts.DirectoryRenames = dirPolicy
			opts.OursLabel = "main"
			opts.TheirsLabel = "theirs"
			got, err := merge.Trees(ctx, store, baseObj.(object.Tree), oursObj.(object.Tree), theirsObj.(object.Tree), opts)
			if err != nil {
				t.Fatalf("merge.Trees(%s): %v", name, err)
			}
			if got.Clean() != want.clean {
				t.Fatalf("%s Clean()=%v, oracle=%v (conflicts=%+v, notices=%+v)", name, got.Clean(), want.clean, got.Conflicts, got.Notices)
			}
			if got.TreeID() != want.treeID {
				t.Fatalf("%s TreeID()=%s, oracle=%s (notices=%+v)", name, got.TreeID(), want.treeID, got.Notices)
			}
			if !slices.Equal(got.HigherStages(), want.stages) {
				t.Fatalf("%s HigherStages mismatch:\ngot =%+v\nwant=%+v", name, got.HigherStages(), want.stages)
			}
		})
	}

	shared := "L1\nL2\nL3\nL4\nL5\nL6\nL7\nL8\n"

	// 1. 1-to-2 conflicting text rename (8-char conflict markers in premerged stages & outer tree).
	checkCase(t, "1to2_conflicting_text_premerge", nil, merge.DirectoryRenamesFalse, func(repo string) {
		writeWorkFile(t, repo, "old.txt", []byte(shared+"base\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		h.Run(ctx, repo, "rm", "old.txt")
		writeWorkFile(t, repo, "new2.txt", []byte(shared+"theirs\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		h.Run(ctx, repo, "rm", "old.txt")
		writeWorkFile(t, repo, "new1.txt", []byte(shared+"ours\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})

	// 2. Distinct-mode: regular (modified) vs symlink (with regular base).
	checkCase(t, "distinct_reg_vs_symlink_with_base", nil, merge.DirectoryRenamesFalse, func(repo string) {
		writeWorkFile(t, repo, "f", []byte("v0\n"), 0o644)
		h.Run(ctx, repo, "add", "f")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		if err := os.Remove(filepath.Join(repo, "f")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("target", filepath.Join(repo, "f")); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repo, "add", "f")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		writeWorkFile(t, repo, "f", []byte("v1\n"), 0o644)
		h.Run(ctx, repo, "add", "f")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})

	// 3. Distinct-mode: add/add regular vs symlink (no base).
	checkCase(t, "distinct_add_add_reg_vs_symlink", nil, merge.DirectoryRenamesFalse, func(repo string) {
		writeWorkFile(t, repo, "keep", []byte("init\n"), 0o644)
		h.Run(ctx, repo, "add", "keep")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		if err := os.Symlink("target", filepath.Join(repo, "f")); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repo, "add", "f")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		writeWorkFile(t, repo, "f", []byte("v1\n"), 0o644)
		h.Run(ctx, repo, "add", "f")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})

	// 4. Distinct-mode: add/add symlink vs gitlink (relocates both).
	checkCase(t, "distinct_add_add_symlink_vs_gitlink", nil, merge.DirectoryRenamesFalse, func(repo string) {
		writeWorkFile(t, repo, "keep", []byte("init\n"), 0o644)
		h.Run(ctx, repo, "add", "keep")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")
		baseCommit := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		h.Run(ctx, repo, "update-index", "--add", "--cacheinfo", "160000,"+baseCommit+",f")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		if err := os.Symlink("target", filepath.Join(repo, "f")); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repo, "add", "f")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})

	// 5. Rename onto opposite side's directory (ours owns d/child.txt + edits src.txt; theirs renames src.txt -> d).
	checkCase(t, "rename_onto_opposite_dir_df", nil, merge.DirectoryRenamesFalse, func(repo string) {
		writeWorkFile(t, repo, "src.txt", []byte(shared), 0o644)
		writeWorkFile(t, repo, "d/child.txt", []byte("c1\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		h.Run(ctx, repo, "mv", "src.txt", "d_tmp")
		h.Run(ctx, repo, "rm", "-r", "d")
		h.Run(ctx, repo, "mv", "d_tmp", "d")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		writeWorkFile(t, repo, "src.txt", []byte(shared+"ours-edit\n"), 0o644)
		writeWorkFile(t, repo, "d/child.txt", []byte("c2\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})

	// 6. Base-present file deleted on theirs blocks directory rename from olddir -> newdir.
	checkCase(t, "dir_rename_blocked_by_base_deleted_file", map[string]string{"merge.directoryRenames": "true"}, merge.DirectoryRenamesTrue, func(repo string) {
		writeWorkFile(t, repo, "olddir/f1.txt", []byte(shared+"1\n"), 0o644)
		writeWorkFile(t, repo, "olddir/f2.txt", []byte(shared+"2\n"), 0o644)
		writeWorkFile(t, repo, "newdir/victim.txt", []byte("victim-base\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		h.Run(ctx, repo, "rm", "newdir/victim.txt")
		writeWorkFile(t, repo, "olddir/victim.txt", []byte("BRAND_NEW\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		h.Run(ctx, repo, "mv", "olddir/f1.txt", "newdir/f1.txt")
		h.Run(ctx, repo, "mv", "olddir/f2.txt", "newdir/f2.txt")
		writeWorkFile(t, repo, "newdir/victim.txt", []byte("victim-ours\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})

	// 7. Nested directory rename propagates votes upward for both direct and new-subdir additions.
	checkCase(t, "nested_dir_rename_vote_propagation", map[string]string{"merge.directoryRenames": "true"}, merge.DirectoryRenamesTrue, func(repo string) {
		writeWorkFile(t, repo, "old/sub/f1.txt", []byte(shared+"1\n"), 0o644)
		writeWorkFile(t, repo, "old/sub/f2.txt", []byte(shared+"2\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		writeWorkFile(t, repo, "old/added.txt", []byte("direct\n"), 0o644)
		writeWorkFile(t, repo, "old/newsub/added.txt", []byte("nested-new\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		if err := os.MkdirAll(filepath.Join(repo, "new/sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repo, "mv", "old/sub/f1.txt", "new/sub/f1.txt")
		h.Run(ctx, repo, "mv", "old/sub/f2.txt", "new/sub/f2.txt")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})

	// 8. Deleted base directory does not block relocating a file onto that path.
	checkCase(t, "dir_rename_onto_deleted_base_dir", map[string]string{"merge.directoryRenames": "true"}, merge.DirectoryRenamesTrue, func(repo string) {
		writeWorkFile(t, repo, "olddir/f1.txt", []byte(shared+"1\n"), 0o644)
		writeWorkFile(t, repo, "olddir/f2.txt", []byte(shared+"2\n"), 0o644)
		writeWorkFile(t, repo, "newdir/sub/gone.txt", []byte("gone\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		h.Run(ctx, repo, "rm", "-r", "newdir/sub")
		writeWorkFile(t, repo, "olddir/sub", []byte("file-sub\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		h.Run(ctx, repo, "rm", "-r", "newdir/sub")
		if err := os.MkdirAll(filepath.Join(repo, "newdir"), 0o755); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repo, "mv", "olddir/f1.txt", "newdir/f1.txt")
		h.Run(ctx, repo, "mv", "olddir/f2.txt", "newdir/f2.txt")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})

	// 9. Deleted base file replaced by a directory on ours does not block relocating
	// additions under that directory.
	checkCase(t, "dir_rename_under_base_file_replaced_by_dir", map[string]string{"merge.directoryRenames": "true"}, merge.DirectoryRenamesTrue, func(repo string) {
		writeWorkFile(t, repo, "olddir/f1.txt", []byte(shared+"1\n"), 0o644)
		writeWorkFile(t, repo, "olddir/f2.txt", []byte(shared+"2\n"), 0o644)
		writeWorkFile(t, repo, "newdir/sub", []byte("old-file\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		h.Run(ctx, repo, "rm", "newdir/sub")
		writeWorkFile(t, repo, "olddir/root.txt", []byte("root-added\n"), 0o644)
		writeWorkFile(t, repo, "olddir/sub/added.txt", []byte("added\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		h.Run(ctx, repo, "mv", "olddir/f1.txt", "newdir/f1.txt")
		h.Run(ctx, repo, "mv", "olddir/f2.txt", "newdir/f2.txt")
		h.Run(ctx, repo, "rm", "newdir/sub")
		writeWorkFile(t, repo, "newdir/sub/existing.txt", []byte("existing\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})

	// 10. Directory rename bringing a detected file rename back onto its own base path.
	checkCase(t, "dir_rename_brings_file_back_to_self", map[string]string{"merge.directoryRenames": "true"}, merge.DirectoryRenamesTrue, func(repo string) {
		writeWorkFile(t, repo, "source/subdir/foo", []byte(shared+"foo\n"), 0o644)
		writeWorkFile(t, repo, "source/bar", []byte(shared+"bar\n"), 0o644)
		writeWorkFile(t, repo, "source/baz", []byte(shared+"baz\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		h.Run(ctx, repo, "mv", "source/bar", "source/subdir/bar")
		writeWorkFile(t, repo, "source/baz", []byte(shared+"baz\nv2\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		h.Run(ctx, repo, "mv", "source/subdir/foo", "source/foo")
		writeWorkFile(t, repo, "source/bar", []byte(shared+"bar\nv2\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})

	// 11. Directory rename blocked by existing file in target subdirectory (Case Y).
	checkCase(t, "dir_rename_blocked_by_existing_file_in_target_subdir", map[string]string{"merge.directoryRenames": "true"}, merge.DirectoryRenamesTrue, func(repo string) {
		writeWorkFile(t, repo, "dirA/sub/a1.txt", []byte(shared+"a1\n"), 0o644)
		writeWorkFile(t, repo, "dirA/sub/a2.txt", []byte(shared+"a2\n"), 0o644)
		writeWorkFile(t, repo, "shared/sub/existing.txt", []byte("keep\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		writeWorkFile(t, repo, "dirA/sub/existing.txt", []byte("from-theirs\n"), 0o644)
		h.Run(ctx, repo, "add", ".")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		h.Run(ctx, repo, "mv", "dirA/sub/a1.txt", "shared/sub/a1.txt")
		h.Run(ctx, repo, "mv", "dirA/sub/a2.txt", "shared/sub/a2.txt")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})

	// 12. Rename-vs-type-change (unmodified rename + opposite-side symlink): keeps
	// symlink cleanly at foo and reports modify/delete at bar.
	checkCase(t, "rename_vs_typechange_unmodified", nil, merge.DirectoryRenamesFalse, func(repo string) {
		writeWorkFile(t, repo, "foo", []byte(shared), 0o644)
		h.Run(ctx, repo, "add", "foo")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		if err := os.Remove(filepath.Join(repo, "foo")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("target", filepath.Join(repo, "foo")); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repo, "add", "foo")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		h.Run(ctx, repo, "mv", "foo", "bar")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})

	// 13. Rename-vs-type-change (modified rename + opposite-side symlink).
	checkCase(t, "rename_vs_typechange_modified", nil, merge.DirectoryRenamesFalse, func(repo string) {
		writeWorkFile(t, repo, "foo", []byte(shared), 0o644)
		h.Run(ctx, repo, "add", "foo")
		h.Run(ctx, repo, "commit", "-m", "base")
		h.Run(ctx, repo, "tag", "base")

		h.Run(ctx, repo, "checkout", "-b", "theirs")
		if err := os.Remove(filepath.Join(repo, "foo")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("target", filepath.Join(repo, "foo")); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repo, "add", "foo")
		h.Run(ctx, repo, "commit", "-m", "theirs")

		h.Run(ctx, repo, "checkout", "main")
		h.Run(ctx, repo, "mv", "foo", "bar")
		writeWorkFile(t, repo, "bar", []byte(shared+"edit\n"), 0o644)
		h.Run(ctx, repo, "add", "bar")
		h.Run(ctx, repo, "commit", "-m", "ours")
	})
}
