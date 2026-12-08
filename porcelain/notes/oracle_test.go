//go:build gitgo_oracle

package notes_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	pnotes "github.com/greatliontech/git-go/porcelain/notes"
	"github.com/greatliontech/stipulator/stipulate"
)

func newProbeHarness(t *testing.T) *testoracle.Harness {
	t.Helper()
	return testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
		AuthorName:     "Probe",
		AuthorEmail:    "probe@example.test",
		AuthorDate:     "1700000000 +0000",
		CommitterName:  "Probe",
		CommitterEmail: "probe@example.test",
		CommitterDate:  "1700000000 +0000",
	}))
}

func runOracleWithProbeEnv(t *testing.T, h *testoracle.Harness, ctx context.Context, dir string, args ...string) []byte {
	t.Helper()
	return h.Run(ctx, dir, args...)
}

// normalizeCommitForSemanticParity keeps author, committer, parent count, and
// exact commit message body while abstracting tree and parent OIDs whose
// internal fanout layouts may differ across implementations.
func normalizeCommitForSemanticParity(raw []byte) (parentCount int, normalized string) {
	hdr, body, _ := bytes.Cut(raw, []byte("\n\n"))
	var kept []string
	for _, line := range strings.Split(string(hdr), "\n") {
		switch {
		case strings.HasPrefix(line, "tree "):
			continue
		case strings.HasPrefix(line, "parent "):
			parentCount++
		default:
			kept = append(kept, line)
		}
	}
	return parentCount, strings.Join(kept, "\n") + "\n\n" + string(body)
}

func verifyPorcelainNotesSemanticParity(
	t *testing.T,
	h *testoracle.Harness,
	ctx context.Context,
	label, oracleDir, gitgoDir, ref string,
) {
	t.Helper()
	oList := strings.TrimSpace(string(runOracleWithProbeEnv(t, h, ctx, oracleDir, "notes", "--ref="+ref, "list")))
	gList := strings.TrimSpace(string(runOracleWithProbeEnv(t, h, ctx, gitgoDir, "notes", "--ref="+ref, "list")))
	if gList != oList {
		t.Fatalf("%s git notes list mismatch:\ngit-go:\n%s\noracle:\n%s", label, gList, oList)
	}
	oRawCommit := runOracleWithProbeEnv(t, h, ctx, oracleDir, "cat-file", "commit", ref)
	gRawCommit := runOracleWithProbeEnv(t, h, ctx, gitgoDir, "cat-file", "commit", ref)
	oParents, oNorm := normalizeCommitForSemanticParity(oRawCommit)
	gParents, gNorm := normalizeCommitForSemanticParity(gRawCommit)
	if gParents != oParents || gNorm != oNorm {
		t.Fatalf("%s commit semantics mismatch (parents go=%d oracle=%d):\ngit-go:\n%s\noracle:\n%s",
			label, gParents, oParents, gNorm, oNorm)
	}
	oReflog := strings.TrimSpace(string(runOracleWithProbeEnv(t, h, ctx, oracleDir, "log", "-g", "-1", "--format=%gs", ref)))
	gReflog := strings.TrimSpace(string(runOracleWithProbeEnv(t, h, ctx, gitgoDir, "log", "-g", "-1", "--format=%gs", ref)))
	if gReflog != oReflog {
		t.Fatalf("%s reflog = %q, oracle = %q", label, gReflog, oReflog)
	}
	runOracleWithProbeEnv(t, h, ctx, gitgoDir, "fsck", "--strict", "--no-dangling")
}

func TestOracleNotesFanoutEditsAndHistoryParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-notes-reference",
		"REQ-notes-inspection",
		"REQ-notes-add",
		"REQ-notes-append",
		"REQ-notes-copy",
		"REQ-notes-remove",
		"REQ-notes-messages",
		"REQ-notes-nochange",
		"REQ-notes-oracle",
	)
	ctx := context.Background()
	h := newProbeHarness(t)

	setupBase := func() (string, []object.ID) {
		dir := t.TempDir()
		runOracleWithProbeEnv(t, h, ctx, dir, "init", "--initial-branch=main")
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("root\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runOracleWithProbeEnv(t, h, ctx, dir, "add", "f.txt")
		runOracleWithProbeEnv(t, h, ctx, dir, "commit", "-m", "root")

		repo, err := gitdir.Open(ctx, filepath.Join(dir, ".git"), gitdir.DefaultOpenOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = gitdir.Close(repo) }()

		// Persist 300 deterministically distinct blob objects so both oracle and git-go share identical IDs:
		ids := make([]object.ID, 300)
		blobs := make([]object.Object, 300)
		for i := range 300 {
			b, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("blob-payload-%03d\n", i)))
			if bErr != nil {
				t.Fatal(bErr)
			}
			blobs[i] = b
			ids[i] = b.ID()
		}
		if err := repo.Objects().Persist(ctx, blobs...); err != nil {
			t.Fatal(err)
		}
		return dir, ids
	}

	oracleDir, ids := setupBase()
	gitgoDir, ids2 := setupBase()
	if ids[0] != ids2[0] || ids[299] != ids2[299] {
		t.Fatal("deterministic blob IDs diverged")
	}

	repo, err := gitdir.Open(ctx, filepath.Join(gitgoDir, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repo) }()
	wt, err := repo.RequireWorktree(ctx, "notes")
	if err != nil {
		t.Fatal(err)
	}
	target, err := pnotes.ForWorktree(wt)
	if err != nil {
		t.Fatal(err)
	}

	// Compare after 1 note, 2 notes, and 300 notes (`REQ-notes-oracle` probe):
	for idx := range 2 {
		msg := fmt.Sprintf("note-for-%03d", idx)
		runOracleWithProbeEnv(t, h, ctx, oracleDir, "notes", "add", "-m", msg, ids[idx].String())

		req := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte(msg)))
		req.Object = pnotes.ObjectSpec{ID: ids[idx]}
		req.Identity = probeIdentityOptions()
		if _, aErr := pnotes.Add(ctx, target, req); aErr != nil {
			t.Fatalf("git-go Add[%d]: %v", idx, aErr)
		}
		verifyPorcelainNotesSemanticParity(t, h, ctx, fmt.Sprintf("checkpoint_%d", idx+1), oracleDir, gitgoDir, "refs/notes/commits")
		// Verify flat 40-hex root entries at 1 and 2 notes (REQ-notes-fanout probe).
		lsFlat := strings.TrimSpace(string(runOracleWithProbeEnv(t, h, ctx, gitgoDir, "ls-tree", "--name-only", "refs/notes/commits")))
		for _, name := range strings.Split(lsFlat, "\n") {
			if len(name) != 40 {
				t.Fatalf("expected flat 40-hex root entry at %d note(s), got %q", idx+1, name)
			}
		}
	}

	// Populate annotations 2..298 via batch copy on both oracle (`notes copy --stdin`)
	// and git-go (`CopyBatch`), then add the 300th note via `notes add` to exercise
	// the 2/38 fanout transition at 300 notes:
	var stdinBuf bytes.Buffer
	copyPairs := make([]pnotes.CopyPairSpec, 0, 297)
	for idx := 2; idx < 299; idx++ {
		_, _ = fmt.Fprintf(&stdinBuf, "%s %s\n", ids[0], ids[idx])
		copyPairs = append(copyPairs, pnotes.CopyPairSpec{
			From: pnotes.ObjectSpec{ID: ids[0]},
			To:   pnotes.ObjectSpec{ID: ids[idx]},
		})
	}
	h.RunStdin(ctx, oracleDir, stdinBuf.Bytes(), "notes", "copy", "--stdin")
	if _, err := pnotes.CopyBatch(ctx, target, pnotes.CopyBatchRequest{
		Pairs:    copyPairs,
		Identity: probeIdentityOptions(),
	}); err != nil {
		t.Fatalf("CopyBatch: %v", err)
	}
	verifyPorcelainNotesSemanticParity(t, h, ctx, "copy_batch_299", oracleDir, gitgoDir, "refs/notes/commits")

	runOracleWithProbeEnv(t, h, ctx, oracleDir, "notes", "add", "-m", "note-for-299", ids[299].String())
	add300 := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("note-for-299")))
	add300.Object = pnotes.ObjectSpec{ID: ids[299]}
	add300.Identity = probeIdentityOptions()
	if _, err := pnotes.Add(ctx, target, add300); err != nil {
		t.Fatalf("Add[299]: %v", err)
	}
	verifyPorcelainNotesSemanticParity(t, h, ctx, "checkpoint_300", oracleDir, gitgoDir, "refs/notes/commits")

	// Verify git-go wrote 2/38 fanout directories at 300 notes.
	lsTree300 := strings.TrimSpace(string(runOracleWithProbeEnv(t, h, ctx, gitgoDir, "ls-tree", "--name-only", "refs/notes/commits")))
	for _, name := range strings.Split(lsTree300, "\n") {
		if len(name) != 2 {
			t.Fatalf("expected 2-hex fanout dir at 300 notes in git-go repo, got %q", name)
		}
	}

	// Append and remove parity on ids[0]:
	runOracleWithProbeEnv(t, h, ctx, oracleDir, "notes", "append", "-m", "second paragraph", ids[0].String())
	appReq := pnotes.DefaultAppendRequest(pnotes.LiteralBytes([]byte("second paragraph")))
	appReq.Object = pnotes.ObjectSpec{ID: ids[0]}
	appReq.Identity = probeIdentityOptions()
	if _, err := pnotes.Append(ctx, target, appReq); err != nil {
		t.Fatal(err)
	}
	verifyPorcelainNotesSemanticParity(t, h, ctx, "after_append", oracleDir, gitgoDir, "refs/notes/commits")
	oShow := string(runOracleWithProbeEnv(t, h, ctx, oracleDir, "notes", "show", ids[0].String()))
	gShow := string(runOracleWithProbeEnv(t, h, ctx, gitgoDir, "notes", "show", ids[0].String()))
	if gShow != oShow {
		t.Fatalf("after append show mismatch: go=%q oracle=%q", gShow, oShow)
	}

	runOracleWithProbeEnv(t, h, ctx, oracleDir, "notes", "remove", ids[0].String())
	if _, err := pnotes.Remove(ctx, target, pnotes.RemoveRequest{
		Objects:  []pnotes.ObjectSpec{{ID: ids[0]}},
		Identity: probeIdentityOptions(),
	}); err != nil {
		t.Fatal(err)
	}
	verifyPorcelainNotesSemanticParity(t, h, ctx, "after_remove", oracleDir, gitgoDir, "refs/notes/commits")
}

func TestOracleNotesFiveMergeStrategiesAndManualCommitParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-notes-merge-config",
		"REQ-notes-base",
		"REQ-notes-trivial-merge",
		"REQ-notes-keyed-merge",
		"REQ-notes-ours-theirs",
		"REQ-notes-concatenate",
		"REQ-notes-sort-uniq",
		"REQ-notes-manual",
		"REQ-notes-merge-controls",
		"REQ-notes-merge-message",
		"REQ-notes-complete",
		"REQ-notes-oracle",
	)
	ctx := context.Background()
	h := newProbeHarness(t)

	setupDivergent := func() (string, string, string) {
		dir := t.TempDir()
		runOracleWithProbeEnv(t, h, ctx, dir, "init", "--initial-branch=main")
		for i := range 2 {
			if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(fmt.Sprintf("v%d\n", i)), 0o644); err != nil {
				t.Fatal(err)
			}
			runOracleWithProbeEnv(t, h, ctx, dir, "add", "f.txt")
			runOracleWithProbeEnv(t, h, ctx, dir, "commit", "-m", fmt.Sprintf("c%d", i))
		}
		c0 := strings.TrimSpace(string(runOracleWithProbeEnv(t, h, ctx, dir, "rev-parse", "HEAD~1")))
		c1 := strings.TrimSpace(string(runOracleWithProbeEnv(t, h, ctx, dir, "rev-parse", "HEAD")))

		// Base note on c0:
		runOracleWithProbeEnv(t, h, ctx, dir, "notes", "add", "-m", "base", c0)
		baseTip := strings.TrimSpace(string(runOracleWithProbeEnv(t, h, ctx, dir, "rev-parse", "refs/notes/commits")))
		runOracleWithProbeEnv(t, h, ctx, dir, "update-ref", "refs/notes/remote", baseTip)

		// Local modifies c0 to "z\na\n":
		runOracleWithProbeEnv(t, h, ctx, dir, "notes", "add", "-f", "-m", "z\na", c0)
		// Remote modifies c0 to "b\na\n" and adds c1:
		runOracleWithProbeEnv(t, h, ctx, dir, "notes", "--ref=remote", "add", "-f", "-m", "b\na", c0)
		runOracleWithProbeEnv(t, h, ctx, dir, "notes", "--ref=remote", "add", "-m", "only-remote", c1)
		return dir, c0, c1
	}

	for _, strat := range []string{"ours", "theirs", "union", "cat_sort_uniq"} {
		oDir, c0, c1 := setupDivergent()
		gDir, _, _ := setupDivergent()

		runOracleWithProbeEnv(t, h, ctx, oDir, "notes", "merge", "-s", strat, "remote")

		repo, err := gitdir.Open(ctx, filepath.Join(gDir, ".git"), gitdir.DefaultOpenOptions())
		if err != nil {
			t.Fatal(err)
		}
		wt, err := repo.RequireWorktree(ctx, "notes")
		if err != nil {
			_ = gitdir.Close(repo)
			t.Fatal(err)
		}
		target, err := pnotes.ForWorktree(wt)
		if err != nil {
			_ = gitdir.Close(repo)
			t.Fatal(err)
		}
		mReq := pnotes.DefaultMergeRequest("remote")
		parsedStrat, ok := pnotes.ParseMergeStrategy(strat)
		if !ok {
			_ = gitdir.Close(repo)
			t.Fatalf("ParseMergeStrategy(%q) failed", strat)
		}
		mReq.Strategy = parsedStrat
		mReq.Identity = probeIdentityOptions()
		_, err = pnotes.Merge(ctx, target, mReq)
		_ = gitdir.Close(repo)
		if err != nil {
			t.Fatalf("strategy %s: %v", strat, err)
		}

		verifyPorcelainNotesSemanticParity(t, h, ctx, "strategy_"+strat, oDir, gDir, "refs/notes/commits")
		for _, targetHex := range []string{c0, c1} {
			oNote := string(runOracleWithProbeEnv(t, h, ctx, oDir, "notes", "show", targetHex))
			gNote := string(runOracleWithProbeEnv(t, h, ctx, gDir, "notes", "show", targetHex))
			if gNote != oNote {
				t.Fatalf("strategy %s note(%s) = %q, oracle = %q", strat, targetHex, gNote, oNote)
			}
		}
	}

	// 1. Manual merge started by native Git -> finalized by git-go (`REQ-notes-merge-controls`).
	oDir, c0, _ := setupDivergent()
	gDir, _, _ := setupDivergent()

	if _, _, mErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  oDir,
		Args: []string{"notes", "merge", "-s", "manual", "remote"},
	}); mErr == nil {
		t.Fatalf("expected conflict exit status from native git notes merge -s manual (oracle)")
	}
	oWtPath := filepath.Join(oDir, ".git", "NOTES_MERGE_WORKTREE", c0)
	if _, sErr := os.Stat(oWtPath); sErr != nil {
		t.Fatalf("expected oracle NOTES_MERGE_WORKTREE/%s: %v", c0, sErr)
	}
	if err := os.WriteFile(oWtPath, []byte("manual-resolved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runOracleWithProbeEnv(t, h, ctx, oDir, "notes", "merge", "--commit")

	if _, _, mErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  gDir,
		Args: []string{"notes", "merge", "-s", "manual", "remote"},
	}); mErr == nil {
		t.Fatalf("expected conflict exit status from native git notes merge -s manual (git-go target)")
	}
	gWtPath := filepath.Join(gDir, ".git", "NOTES_MERGE_WORKTREE", c0)
	if _, sErr := os.Stat(gWtPath); sErr != nil {
		t.Fatalf("expected NOTES_MERGE_WORKTREE/%s: %v", c0, sErr)
	}
	if err := os.WriteFile(gWtPath, []byte("manual-resolved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo, err := gitdir.Open(ctx, filepath.Join(gDir, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.RequireWorktree(ctx, "notes")
	if err != nil {
		_ = gitdir.Close(repo)
		t.Fatal(err)
	}
	target, err := pnotes.ForWorktree(wt)
	if err != nil {
		_ = gitdir.Close(repo)
		t.Fatal(err)
	}
	_, err = pnotes.MergeFinalize(ctx, target, pnotes.MergeFinalizeOptions{
		Identity: probeIdentityOptions(),
	})
	_ = gitdir.Close(repo)
	if err != nil {
		t.Fatal(err)
	}
	verifyPorcelainNotesSemanticParity(t, h, ctx, "manual_git_to_gitgo", oDir, gDir, "refs/notes/commits")
	if _, sErr := os.Lstat(filepath.Join(gDir, ".git", "NOTES_MERGE_REF")); !os.IsNotExist(sErr) {
		t.Fatalf("expected NOTES_MERGE_REF removed after MergeFinalize, got %v", sErr)
	}

	// 2. Reverse direction: manual merge started by git-go -> finalized by native Git (`git notes merge --commit`).
	revDir, revC0, _ := setupDivergent()
	revRepo, err := gitdir.Open(ctx, filepath.Join(revDir, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	revWt, err := revRepo.RequireWorktree(ctx, "notes")
	if err != nil {
		_ = gitdir.Close(revRepo)
		t.Fatal(err)
	}
	revTarget, err := pnotes.ForWorktree(revWt)
	if err != nil {
		_ = gitdir.Close(revRepo)
		t.Fatal(err)
	}
	revReq := pnotes.DefaultMergeRequest("remote")
	revReq.Strategy = pnotes.MergeStrategyManual
	revReq.Identity = probeIdentityOptions()
	revRes, err := pnotes.Merge(ctx, revTarget, revReq)
	_ = gitdir.Close(revRepo)
	if err != nil {
		t.Fatalf("git-go manual Merge: %v", err)
	}
	if len(revRes.NoteConflicts) != 1 {
		t.Fatalf("expected 1 note conflict from git-go manual Merge, got %d (outcome=%s)", len(revRes.NoteConflicts), revRes.Outcome)
	}
	revWtPath := filepath.Join(revDir, ".git", "NOTES_MERGE_WORKTREE", revC0)
	if _, sErr := os.Stat(revWtPath); sErr != nil {
		t.Fatalf("expected git-go NOTES_MERGE_WORKTREE/%s: %v", revC0, sErr)
	}
	if err := os.WriteFile(revWtPath, []byte("manual-resolved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runOracleWithProbeEnv(t, h, ctx, revDir, "notes", "merge", "--commit")
	verifyPorcelainNotesSemanticParity(t, h, ctx, "manual_gitgo_to_git", oDir, revDir, "refs/notes/commits")
	if _, sErr := os.Lstat(filepath.Join(revDir, ".git", "NOTES_MERGE_REF")); !os.IsNotExist(sErr) {
		t.Fatalf("expected NOTES_MERGE_REF removed after native git notes merge --commit, got %v", sErr)
	}
}
