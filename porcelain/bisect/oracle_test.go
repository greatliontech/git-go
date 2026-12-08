//go:build gitgo_oracle

package bisect_test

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
	pbisect "github.com/greatliontech/git-go/porcelain/bisect"
	revbisect "github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleBisectStartClassifyLogReplayAndResetParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-terms",
		"REQ-bisect-start",
		"REQ-bisect-classify",
		"REQ-bisect-next",
		"REQ-bisect-reset",
		"REQ-bisect-log",
		"REQ-bisect-replay",
		"REQ-bisect-oracle",
	)
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	setupRepo := func() (string, []string) {
		dir := t.TempDir()
		h.Run(ctx, dir, "init", "--initial-branch=main")
		h.Run(ctx, dir, "config", "user.name", "Oracle User")
		h.Run(ctx, dir, "config", "user.email", "oracle@example.com")
		var shas []string
		for i := range 9 {
			if err := os.WriteFile(filepath.Join(dir, "val.txt"), []byte(fmt.Sprintf("v%d\n", i)), 0o644); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, dir, "add", "val.txt")
			h.Run(ctx, dir, "commit", "-m", fmt.Sprintf("commit %d", i))
			shas = append(shas, strings.TrimSpace(string(h.Run(ctx, dir, "rev-parse", "HEAD"))))
		}
		return dir, shas
	}

	oracleDir, shas := setupRepo()
	gitgoDir, shas2 := setupRepo()
	if len(shas2) != len(shas) || shas2[8] != shas[8] {
		t.Fatalf("deterministic setupRepo SHAs diverged: %v vs %v", shas, shas2)
	}

	idxByHex := make(map[string]int, len(shas))
	for i, sha := range shas {
		idxByHex[sha] = i
	}

	// 1. Run native `git bisect` with custom terms (`--term-bad=broken --term-good=fixed`),
	// skipping c4 and classifying commits against ground-truth bug at c6 until completion!
	isFirstBroken := func(out string) bool {
		return strings.Contains(out, "is the first 'broken' commit") ||
			strings.Contains(out, "is the first broken commit")
	}
	h.Run(ctx, oracleDir, "bisect", "start", "--term-bad=broken", "--term-good=fixed", shas[8], shas[0])
	oracleCand1 := strings.TrimSpace(string(h.Run(ctx, oracleDir, "rev-parse", "HEAD")))
	h.Run(ctx, oracleDir, "bisect", "skip")
	oracleDone := false
	for range len(shas) + 2 {
		cur := strings.TrimSpace(string(h.Run(ctx, oracleDir, "rev-parse", "HEAD")))
		term := "fixed"
		if idxByHex[cur] >= 6 {
			term = "broken"
		}
		out := string(h.Run(ctx, oracleDir, "bisect", term))
		if isFirstBroken(out) {
			if !strings.Contains(out, shas[6]) {
				t.Fatalf("oracle isolated wrong first-broken commit: %s (want %s)", out, shas[6])
			}
			oracleDone = true
			break
		}
	}
	if !oracleDone {
		t.Fatal("oracle skipped bisection did not converge within commit bound")
	}
	oracleLogBytes := h.Run(ctx, oracleDir, "bisect", "log")

	// 2. Drive git-go `porcelain/bisect` on `gitgoDir` with the same custom terms,
	// skip c4, and ground-truth bug at c6: verify identical initial midpoint,
	// identical isolated first-broken commit c6, and bidirectional BISECT_LOG replay!
	repo, err := gitdir.Open(ctx, filepath.Join(gitgoDir, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repo) }()
	wt, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	target, err := pbisect.ForWorktree(wt)
	if err != nil {
		t.Fatal(err)
	}

	sOpts := pbisect.DefaultStartOptions()
	sOpts.Terms = revbisect.Terms{Bad: "broken", Good: "fixed"}
	sOpts.Bad = shas[8]
	sOpts.Good = []string{shas[0]}
	st, err := pbisect.Start(ctx, target, sOpts)
	if err != nil || st.CheckedOutID.String() != oracleCand1 {
		t.Fatalf("Start cand = (%s, %v), want %s", st.CheckedOutID, err, oracleCand1)
	}
	st, err = pbisect.Skip(ctx, target, pbisect.DefaultClassifyOptions())
	if err != nil || st.Choice.Kind != revbisect.ChoiceNext {
		t.Fatalf("Skip = (%+v, %v)", st, err)
	}
	if st.CheckedOutID.String() == oracleCand1 || st.CheckedOutID.String() == shas[8] {
		t.Fatalf("Skip failed to step away from %s/%s, got %s", oracleCand1, shas[8], st.CheckedOutID)
	}
	for st.Choice.Kind == revbisect.ChoiceNext {
		cOpts := pbisect.DefaultClassifyOptions()
		if idxByHex[st.CheckedOutID.String()] >= 6 {
			cOpts.Term = "broken"
		} else {
			cOpts.Term = "fixed"
		}
		st, err = pbisect.Classify(ctx, target, cOpts)
		if err != nil {
			t.Fatalf("Classify(%s): %v", cOpts.Term, err)
		}
	}
	if st.Choice.Kind != revbisect.ChoiceFirstBad || st.Choice.Candidate.ID().String() != shas[6] {
		t.Fatalf("git-go isolated = (%+v), want ChoiceFirstBad %s", st.Choice, shas[6])
	}

	gitgoLog, err := pbisect.Log(ctx, target)
	if err != nil {
		t.Fatal(err)
	}

	// 3. Verify native `git bisect replay` accepts git-go's `BISECT_LOG` and finds c6,
	// AND git-go `Replay` accepts native `oracleLogBytes` and finds c6!
	logPath := filepath.Join(t.TempDir(), "bisect.log")
	if err := os.WriteFile(logPath, gitgoLog.Raw, 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, oracleDir, "bisect", "reset")
	replayOut := string(h.Run(ctx, oracleDir, "bisect", "replay", logPath))
	if !isFirstBroken(replayOut) || !strings.Contains(replayOut, shas[6]) {
		t.Fatalf("native git bisect replay did not isolate %s:\n%s", shas[6], replayOut)
	}

	if _, err := pbisect.Reset(ctx, target, pbisect.DefaultResetOptions()); err != nil {
		t.Fatalf("git-go Reset: %v", err)
	}
	repRes, err := pbisect.Replay(ctx, target, oracleLogBytes, pbisect.DefaultReplayOptions())
	if err != nil || repRes.Final.Choice.Kind != revbisect.ChoiceFirstBad || repRes.Final.Choice.Candidate.ID().String() != shas[6] {
		t.Fatalf("git-go Replay(oracleLogBytes) = (%+v, %v), want ChoiceFirstBad %s", repRes, err, shas[6])
	}

	// 4. Unskipped custom-term run verifies byte-for-byte BISECT_LOG parity!
	h.Run(ctx, oracleDir, "bisect", "reset")
	h.Run(ctx, oracleDir, "bisect", "start", "--term-bad=broken", "--term-good=fixed", shas[8], shas[0])
	unskippedDone := false
	for range len(shas) + 2 {
		cur := strings.TrimSpace(string(h.Run(ctx, oracleDir, "rev-parse", "HEAD")))
		term := "fixed"
		if idxByHex[cur] >= 6 {
			term = "broken"
		}
		if isFirstBroken(string(h.Run(ctx, oracleDir, "bisect", term))) {
			unskippedDone = true
			break
		}
	}
	if !unskippedDone {
		t.Fatal("oracle unskipped bisection did not converge within commit bound")
	}
	oracleUnskippedLog := h.Run(ctx, oracleDir, "bisect", "log")

	if _, err := pbisect.Reset(ctx, target, pbisect.DefaultResetOptions()); err != nil {
		t.Fatalf("git-go Reset before unskipped: %v", err)
	}
	st, err = pbisect.Start(ctx, target, sOpts)
	if err != nil {
		t.Fatal(err)
	}
	for st.Choice.Kind == revbisect.ChoiceNext {
		cOpts := pbisect.DefaultClassifyOptions()
		if idxByHex[st.CheckedOutID.String()] >= 6 {
			cOpts.Term = "broken"
		} else {
			cOpts.Term = "fixed"
		}
		st, err = pbisect.Classify(ctx, target, cOpts)
		if err != nil {
			t.Fatal(err)
		}
	}
	gitgoUnskippedLog, err := pbisect.Log(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gitgoUnskippedLog.Raw, oracleUnskippedLog) {
		t.Fatalf("unskipped BISECT_LOG mismatch vs native oracle:\ngit-go:\n%s\noracle:\n%s", gitgoUnskippedLog.Raw, oracleUnskippedLog)
	}

	if _, err := pbisect.Reset(ctx, target, pbisect.DefaultResetOptions()); err != nil {
		t.Fatalf("final Reset: %v", err)
	}
	symHead := strings.TrimSpace(string(h.Run(ctx, gitgoDir, "symbolic-ref", "HEAD")))
	if symHead != "refs/heads/main" {
		t.Fatalf("expected HEAD reattached to refs/heads/main after Reset, got %q", symHead)
	}
}
