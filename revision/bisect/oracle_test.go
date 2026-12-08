//go:build gitgo_oracle

package bisect_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/stipulator/stipulate"
)

func loadOracleStore(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string) *memObjectStore {
	t.Helper()
	store := newMemObjectStore(object.SHA1)
	batchOut := h.RunTrimmed(ctx, repoDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	if batchOut == "" {
		return store
	}
	for _, line := range strings.Split(batchOut, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("unexpected batch-check line %q", line)
		}
		id, err := object.ParseID(object.SHA1, fields[0])
		if err != nil {
			t.Fatalf("ParseID(%s): %v", fields[0], err)
		}
		kind, err := object.ParseKind(fields[1])
		if err != nil {
			t.Fatalf("ParseKind(%s): %v", fields[1], err)
		}
		raw := h.Run(ctx, repoDir, "cat-file", fields[1], fields[0])
		lazy, err := object.NewLazyObject(id, kind, object.NewBytesContent(raw), nil)
		if err != nil {
			t.Fatalf("NewLazyObject(%s): %v", id, err)
		}
		store.put(lazy)
	}
	return store
}

func writeOracleFile(t *testing.T, repoDir, rel, content string) {
	t.Helper()
	full := filepath.Join(repoDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func oracleIdent(author string, sec int64) *testoracle.StepIdentity {
	return &testoracle.StepIdentity{
		AuthorName:     author,
		AuthorEmail:    strings.ToLower(author) + "@example.test",
		AuthorDate:     fmt.Sprintf("@%d +0000", sec),
		CommitterName:  "Committer",
		CommitterEmail: "committer@example.test",
		CommitterDate:  fmt.Sprintf("@%d +0000", sec),
	}
}

type parsedBisectVars struct {
	rev   object.ID
	nr    int
	good  int
	bad   int
	all   int
	steps int
}

func parseOracleBisectVars(t *testing.T, out string) parsedBisectVars {
	t.Helper()
	var res parsedBisectVars
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, "'")
		switch k {
		case "bisect_rev":
			if v != "" {
				id, err := object.ParseID(object.SHA1, v)
				if err != nil {
					t.Fatalf("parse bisect_rev %q: %v", v, err)
				}
				res.rev = id
			}
		case "bisect_nr":
			res.nr, _ = strconv.Atoi(v)
		case "bisect_good":
			res.good, _ = strconv.Atoi(v)
		case "bisect_bad":
			res.bad, _ = strconv.Atoi(v)
		case "bisect_all":
			res.all, _ = strconv.Atoi(v)
		case "bisect_steps":
			res.steps, _ = strconv.Atoi(v)
		}
	}
	return res
}

type parsedBisectAllRow struct {
	id   object.ID
	dist int
}

func parseOracleBisectAll(t *testing.T, out string) []parsedBisectAllRow {
	t.Helper()
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	rows := make([]parsedBisectAllRow, 0, len(lines))
	for _, l := range lines {
		hexTok, rest, _ := strings.Cut(l, " ")
		id, err := object.ParseID(object.SHA1, hexTok)
		if err != nil {
			t.Fatalf("ParseID(%q) in %q: %v", hexTok, l, err)
		}
		idx := strings.Index(rest, "dist=")
		if idx < 0 {
			t.Fatalf("missing dist= in %q", l)
		}
		after := rest[idx+len("dist="):]
		end := strings.IndexAny(after, ",)")
		if end < 0 {
			t.Fatalf("malformed dist decoration in %q", l)
		}
		d, err := strconv.Atoi(after[:end])
		if err != nil {
			t.Fatalf("parse dist in %q: %v", l, err)
		}
		rows = append(rows, parsedBisectAllRow{id: id, dist: d})
	}
	return rows
}

func TestOracleLinearProbeCountsSkipsAndLogParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-oracle",
		"REQ-bisect-counts",
		"REQ-bisect-all-order",
		"REQ-bisect-single-order",
		"REQ-bisect-skips",
		"REQ-bisect-skip-away",
		"REQ-bisect-log",
		"REQ-bisect-run",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t,
		testoracle.WithConfig("core.commitGraph", "false"),
		testoracle.WithConfig("fetch.writeCommitGraph", "false"),
	)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	var commits []object.ID
	for i := range 9 {
		writeOracleFile(t, repoDir, "val.txt", fmt.Sprintf("v%d\n", i))
		h.Run(ctx, repoDir, "add", "val.txt")
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:      repoDir,
			Identity: oracleIdent("Alice", int64(1000+i*60)),
			Args:     []string{"commit", "-m", fmt.Sprintf("c%d commit", i)},
		})
		id, err := object.ParseID(object.SHA1, h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD"))
		if err != nil {
			t.Fatal(err)
		}
		commits = append(commits, id)
	}

	store := loadOracleStore(t, ctx, h, repoDir)

	// 1. Compare rev-list --bisect-vars and --bisect-all on c8 ^c0.
	varsOut := h.RunTrimmed(ctx, repoDir, "rev-list", "--bisect-vars", commits[8].String(), "^"+commits[0].String())
	wantVars := parseOracleBisectVars(t, varsOut)

	allCands, ch0, err := bisect.FindCandidates(ctx, store, bisect.State{
		Bad:  commits[8],
		Good: []object.ID{commits[0]},
	}, bisect.DefaultOptions())
	if err != nil || ch0.Kind != bisect.ChoiceNext {
		t.Fatalf("FindCandidates = (%+v, %v)", ch0, err)
	}
	if ch0.Candidate.ID() != commits[4] || ch0.Candidate.ID() != wantVars.rev {
		t.Fatalf("initial midpoint = %s, want c4=%s (oracle=%s)", ch0.Candidate.ID(), commits[4], wantVars.rev)
	}
	if ch0.Counts.RemainingHalfCount != wantVars.nr ||
		ch0.Counts.GoodHalfCount != wantVars.good ||
		ch0.Counts.BadHalfCount != wantVars.bad ||
		ch0.Counts.Total != wantVars.all ||
		ch0.Counts.EstimatedSteps != wantVars.steps {
		t.Fatalf("Counts = %+v, oracle vars = %+v", ch0.Counts, wantVars)
	}

	allOut := h.RunTrimmed(ctx, repoDir, "rev-list", "--bisect-all", commits[8].String(), "^"+commits[0].String())
	wantAll := parseOracleBisectAll(t, allOut)
	if len(allCands) != len(wantAll) {
		t.Fatalf("len(allCands)=%d, oracle=%d", len(allCands), len(wantAll))
	}
	for i := range wantAll {
		if allCands[i].Commit.ID() != wantAll[i].id || allCands[i].Distance != wantAll[i].dist {
			t.Fatalf("candidate[%d] = (%s, dist=%d), oracle = (%s, dist=%d)",
				i, allCands[i].Commit.ID(), allCands[i].Distance, wantAll[i].id, wantAll[i].dist)
		}
	}

	// 2. Step-by-step unskipped run: verify identical midpoint choices AND
	// byte-for-byte BISECT_LOG parity with native git bisect --no-checkout!
	startArgs := []string{"--no-checkout", commits[8].String(), commits[0].String()}
	h.Run(ctx, repoDir, append([]string{"bisect", "start"}, startArgs...)...)
	gotBisectHead := h.RunTrimmed(ctx, repoDir, "rev-parse", "BISECT_HEAD")
	if gotBisectHead != ch0.Candidate.ID().String() {
		t.Fatalf("after start BISECT_HEAD = %s, Choose = %s", gotBisectHead, ch0.Candidate.ID())
	}

	idxByID := make(map[object.ID]int, len(commits))
	for i, id := range commits {
		idxByID[id] = i
	}
	c8Subj, _ := bisect.ReadCommitSubject(ctx, store.commit(t, commits[8]))
	c0Subj, _ := bisect.ReadCommitSubject(ctx, store.commit(t, commits[0]))
	initialLogs := []bisect.LogRecord{
		{Kind: bisect.LogKindInitialCommit, Term: "bad", CommitID: commits[8], Subject: c8Subj},
		{Kind: bisect.LogKindInitialCommit, Term: "good", CommitID: commits[0], Subject: c0Subj},
		{Kind: bisect.LogKindStart, Args: startArgs},
	}

	// 2a. Unskipped convergence on bug introduced at c6: exact step + BISECT_LOG parity.
	ourUnskippedLogs := slices.Clone(initialLogs)
	unskippedState := bisect.State{
		Bad:                commits[8],
		Good:               []object.ID{commits[0]},
		ExpectedTest:       ch0.Candidate.ID(),
		AncestorsValidated: true,
	}
	curChoice := ch0
	for curChoice.Kind == bisect.ChoiceNext {
		candID := curChoice.Candidate.ID()
		verdict := bisect.VerdictGood
		cmd := "good"
		if idxByID[candID] >= 6 {
			verdict = bisect.VerdictBad
			cmd = "bad"
		}
		h.Run(ctx, repoDir, "bisect", cmd)
		tr, cErr := bisect.Classify(ctx, store, unskippedState, []bisect.Classification{
			{Verdict: verdict, CommitID: candID},
		}, bisect.DefaultOptions())
		if cErr != nil {
			t.Fatal(cErr)
		}
		ourUnskippedLogs = append(ourUnskippedLogs, tr.Log...)
		unskippedState = tr.State
		curChoice = tr.Choice
		if curChoice.Kind == bisect.ChoiceNext {
			headNow := h.RunTrimmed(ctx, repoDir, "rev-parse", "BISECT_HEAD")
			if headNow != curChoice.Candidate.ID().String() {
				t.Fatalf("unskipped step BISECT_HEAD=%s != Choose=%s", headNow, curChoice.Candidate.ID())
			}
		}
	}
	if curChoice.Kind != bisect.ChoiceFirstBad || curChoice.Candidate.ID() != commits[6] {
		t.Fatalf("unskipped run expected ChoiceFirstBad c6, got %+v", curChoice)
	}
	oracleUnskippedLog := string(h.Run(ctx, repoDir, "bisect", "log"))
	gotUnskippedLog := string(bisect.FormatLog(ourUnskippedLogs))
	if gotUnskippedLog != oracleUnskippedLog {
		t.Fatalf("unskipped BISECT_LOG byte mismatch:\ngot:\n%s\noracle:\n%s", gotUnskippedLog, oracleUnskippedLog)
	}

	// 2b. Skipped run: skip c4 -> clean-room skip-away selects a valid unskipped
	// candidate != c4 and != c8, converges to the exact same first-bad c6, and
	// native `git bisect replay` replays our BISECT_LOG cleanly!
	ourSkipLogs := slices.Clone(initialLogs)
	skipState := bisect.State{
		Bad:                commits[8],
		Good:               []object.ID{commits[0]},
		ExpectedTest:       ch0.Candidate.ID(),
		AncestorsValidated: true,
	}
	trSkip, err := bisect.Classify(ctx, store, skipState, []bisect.Classification{
		{Verdict: bisect.VerdictSkip, CommitID: ch0.Candidate.ID()},
	}, bisect.DefaultOptions())
	if err != nil || trSkip.Choice.Kind != bisect.ChoiceNext {
		t.Fatalf("Classify(skip c4) = (%+v, %v)", trSkip, err)
	}
	if trSkip.Choice.Candidate.ID() == commits[4] || trSkip.Choice.Candidate.ID() == commits[8] {
		t.Fatalf("skip-away failed to pick valid unskipped candidate: got %s", trSkip.Choice.Candidate.ID())
	}
	ourSkipLogs = append(ourSkipLogs, trSkip.Log...)
	skipState = trSkip.State
	curChoice = trSkip.Choice
	for curChoice.Kind == bisect.ChoiceNext {
		candID := curChoice.Candidate.ID()
		verdict := bisect.VerdictGood
		if idxByID[candID] >= 6 {
			verdict = bisect.VerdictBad
		}
		tr, cErr := bisect.Classify(ctx, store, skipState, []bisect.Classification{
			{Verdict: verdict, CommitID: candID},
		}, bisect.DefaultOptions())
		if cErr != nil {
			t.Fatal(cErr)
		}
		ourSkipLogs = append(ourSkipLogs, tr.Log...)
		skipState = tr.State
		curChoice = tr.Choice
	}
	if curChoice.Kind != bisect.ChoiceFirstBad || curChoice.Candidate.ID() != commits[6] {
		t.Fatalf("skipped run expected ChoiceFirstBad c6, got %+v", curChoice)
	}
	skipLogPath := filepath.Join(t.TempDir(), "skip-bisect.log")
	if err := os.WriteFile(skipLogPath, bisect.FormatLog(ourSkipLogs), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repoDir, "bisect", "reset")
	replayOut := string(h.Run(ctx, repoDir, "bisect", "replay", skipLogPath))
	if !strings.Contains(replayOut, commits[6].String()+" is the first 'bad' commit") &&
		!strings.Contains(replayOut, commits[6].String()+" is the first bad commit") {
		t.Fatalf("native git bisect replay of git-go skipped log did not isolate c6 (%s):\n%s", commits[6], replayOut)
	}
}

func TestOracleMergedFirstParentAndPathSelectorParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-oracle",
		"REQ-bisect-weight",
		"REQ-bisect-first-parent",
		"REQ-bisect-selection",
		"REQ-bisect-terminal-choice",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t,
		testoracle.WithConfig("core.commitGraph", "false"),
		testoracle.WithConfig("fetch.writeCommitGraph", "false"),
	)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	// Build diamond + octopus DAG touching alpha.txt and beta.txt.
	writeOracleFile(t, repoDir, "alpha.txt", "a0\n")
	writeOracleFile(t, repoDir, "beta.txt", "b0\n")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Alice", 1000),
		Args: []string{"commit", "-m", "base"},
	})
	baseHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Branch left: 2 commits touching alpha.txt and beta.txt.
	h.Run(ctx, repoDir, "checkout", "-b", "left", baseHex)
	writeOracleFile(t, repoDir, "alpha.txt", "a1\n")
	h.Run(ctx, repoDir, "add", "alpha.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Alice", 1100),
		Args: []string{"commit", "-m", "left-1"},
	})
	writeOracleFile(t, repoDir, "beta.txt", "b1\n")
	h.Run(ctx, repoDir, "add", "beta.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Alice", 1200),
		Args: []string{"commit", "-m", "left-2"},
	})
	leftHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Branch mid: 2 commits touching beta.txt only.
	h.Run(ctx, repoDir, "checkout", "-b", "mid", baseHex)
	writeOracleFile(t, repoDir, "beta.txt", "mid-1\n")
	h.Run(ctx, repoDir, "add", "beta.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Bob", 1150),
		Args: []string{"commit", "-m", "mid-1"},
	})
	midHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Branch right: 1 commit touching gamma.txt.
	h.Run(ctx, repoDir, "checkout", "-b", "right", baseHex)
	writeOracleFile(t, repoDir, "gamma.txt", "g1\n")
	h.Run(ctx, repoDir, "add", "gamma.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Carol", 1180),
		Args: []string{"commit", "-m", "right-1"},
	})
	rightHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Mainline: merge left, then octopus-merge mid + right? Let's merge mid (resolving beta.txt) + right!
	h.Run(ctx, repoDir, "checkout", "main")
	writeOracleFile(t, repoDir, "main.txt", "m1\n")
	h.Run(ctx, repoDir, "add", "main.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Alice", 1250),
		Args: []string{"commit", "-m", "main-1"},
	})
	main1Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Alice", 1300),
		Args: []string{"merge", "--no-ff", "-m", "merge left", leftHex},
	})
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Alice", 1400),
		Args: []string{"merge", "--no-ff", "-s", "ours", "-m", "ours merge mid and right", midHex, rightHex},
	})
	writeOracleFile(t, repoDir, "alpha.txt", "a2\n")
	h.Run(ctx, repoDir, "add", "alpha.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Alice", 1500),
		Args: []string{"commit", "-m", "tip alpha"},
	})
	tipHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	store := loadOracleStore(t, ctx, h, repoDir)
	baseID, _ := object.ParseID(object.SHA1, baseHex)
	tipID, _ := object.ParseID(object.SHA1, tipHex)

	modes := []struct {
		name        string
		firstParent bool
		path        string
	}{
		{name: "full DAG", firstParent: false, path: ""},
		{name: "first-parent", firstParent: true, path: ""},
		{name: "path alpha.txt", firstParent: false, path: "alpha.txt"},
		{name: "first-parent + path alpha.txt", firstParent: true, path: "alpha.txt"},
	}

	for _, m := range modes {
		var opts bisect.Options
		if m.path != "" {
			opts.PathSelector = literalPathsSelector(m.path)
		}
		st := bisect.State{
			Bad:         tipID,
			Good:        []object.ID{baseID},
			FirstParent: m.firstParent,
		}

		argsVars := []string{"rev-list", "--bisect-vars"}
		argsAll := []string{"rev-list", "--bisect-all"}
		if m.firstParent {
			argsVars = append(argsVars, "--first-parent")
			argsAll = append(argsAll, "--first-parent")
		}
		argsVars = append(argsVars, tipHex, "^"+baseHex)
		argsAll = append(argsAll, tipHex, "^"+baseHex)
		if m.path != "" {
			argsVars = append(argsVars, "--", m.path)
			argsAll = append(argsAll, "--", m.path)
		}

		wantVars := parseOracleBisectVars(t, h.RunTrimmed(ctx, repoDir, argsVars...))
		wantAll := parseOracleBisectAll(t, h.RunTrimmed(ctx, repoDir, argsAll...))

		cands, ch, err := bisect.FindCandidates(ctx, store, st, opts)
		if err != nil {
			t.Fatalf("%s: FindCandidates err: %v", m.name, err)
		}
		if ch.Candidate.ID() != wantVars.rev {
			t.Fatalf("%s: chosen = %s, oracle = %s", m.name, ch.Candidate.ID(), wantVars.rev)
		}
		if ch.Counts.Total != wantVars.all ||
			ch.Counts.GoodHalfCount != wantVars.good ||
			ch.Counts.BadHalfCount != wantVars.bad ||
			ch.Counts.RemainingHalfCount != wantVars.nr ||
			ch.Counts.EstimatedSteps != wantVars.steps {
			t.Fatalf("%s: counts = %+v, oracle = %+v", m.name, ch.Counts, wantVars)
		}
		if len(cands) != len(wantAll) {
			t.Fatalf("%s: len(cands)=%d, oracle=%d", m.name, len(cands), len(wantAll))
		}
		for i := range wantAll {
			if cands[i].Commit.ID() != wantAll[i].id || cands[i].Distance != wantAll[i].dist {
				t.Fatalf("%s: cand[%d]=(%s,%d), oracle=(%s,%d)",
					m.name, i, cands[i].Commit.ID(), cands[i].Distance, wantAll[i].id, wantAll[i].dist)
			}
		}
	}

	// Non-first-parent Good under FirstParent: true:
	// leftHex is reachable from tipHex ONLY through the 2nd parent of "merge left".
	// Verify preliminary all-parent ancestry succeeds without merge-base checkout and
	// all-parent exclusion of leftHex excludes baseHex while keeping main-1 in the
	// first-parent candidate set!
	leftID, _ := object.ParseID(object.SHA1, leftHex)
	wantFPNonFPVars := parseOracleBisectVars(t, h.RunTrimmed(ctx, repoDir, "rev-list", "--bisect-vars", "--first-parent", tipHex, "^"+leftHex))
	wantFPNonFPAll := parseOracleBisectAll(t, h.RunTrimmed(ctx, repoDir, "rev-list", "--bisect-all", "--first-parent", tipHex, "^"+leftHex))
	fpCands, fpCh, err := bisect.FindCandidates(ctx, store, bisect.State{
		Bad:         tipID,
		Good:        []object.ID{leftID},
		FirstParent: true,
	}, bisect.DefaultOptions())
	if err != nil {
		t.Fatalf("FirstParent with 2nd-parent Good FindCandidates: %v", err)
	}
	if fpCh.Kind != bisect.ChoiceNext || !fpCh.AncestorsValidated || fpCh.Candidate.ID() != wantFPNonFPVars.rev || len(fpCands) != len(wantFPNonFPAll) {
		t.Fatalf("FirstParent with 2nd-parent Good = (%+v, len=%d), oracle=(%+v, len=%d)",
			fpCh, len(fpCands), wantFPNonFPVars, len(wantFPNonFPAll))
	}
	for i := range wantFPNonFPAll {
		if fpCands[i].Commit.ID() != wantFPNonFPAll[i].id || fpCands[i].Distance != wantFPNonFPAll[i].dist {
			t.Fatalf("FirstParent 2nd-parent Good cand[%d]=(%s,%d), oracle=(%s,%d)",
				i, fpCands[i].Commit.ID(), fpCands[i].Distance, wantFPNonFPAll[i].id, wantFPNonFPAll[i].dist)
		}
	}
	h.Run(ctx, repoDir, "bisect", "start", "--no-checkout", "--first-parent", tipHex, leftHex)
	if gotHead := h.RunTrimmed(ctx, repoDir, "rev-parse", "BISECT_HEAD"); gotHead != fpCh.Candidate.ID().String() {
		t.Fatalf("FirstParent 2nd-parent Good BISECT_HEAD = %s, Choose = %s", gotHead, fpCh.Candidate.ID())
	}
	h.Run(ctx, repoDir, "bisect", "reset")

	// Divergent unmerged Good under FirstParent: true triggers ChoiceMergeBaseTest on main1Hex!
	h.Run(ctx, repoDir, "checkout", "-b", "divergent-fp", main1Hex)
	writeOracleFile(t, repoDir, "div.txt", "div\n")
	h.Run(ctx, repoDir, "add", "div.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Dave", 1600),
		Args: []string{"commit", "-m", "divergent-fp-1"},
	})
	divHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
	divStore := loadOracleStore(t, ctx, h, repoDir)
	main1ID, _ := object.ParseID(object.SHA1, main1Hex)
	divID, _ := object.ParseID(object.SHA1, divHex)

	h.Run(ctx, repoDir, "bisect", "start", "--no-checkout", "--first-parent", tipHex, divHex)
	if gotHead := h.RunTrimmed(ctx, repoDir, "rev-parse", "BISECT_HEAD"); gotHead != main1Hex {
		t.Fatalf("FirstParent divergent Good BISECT_HEAD = %s, want merge base %s", gotHead, main1Hex)
	}
	divCh, err := bisect.Choose(ctx, divStore, bisect.State{
		Bad:         tipID,
		Good:        []object.ID{divID},
		FirstParent: true,
	}, bisect.DefaultOptions())
	if err != nil || divCh.Kind != bisect.ChoiceMergeBaseTest || divCh.Candidate.ID() != main1ID {
		t.Fatalf("FirstParent divergent Good Choose = (%+v, %v), want ChoiceMergeBaseTest %s", divCh, err, main1ID)
	}
	h.Run(ctx, repoDir, "bisect", "reset")
}

func TestOracleMergeBaseCheckSkippedMergeBaseAndAmbiguousSkippedLog(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-oracle",
		"REQ-bisect-bases",
		"REQ-bisect-base-choice",
		"REQ-bisect-base-validation",
		"REQ-bisect-terminal-choice",
		"REQ-bisect-log",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t,
		testoracle.WithConfig("core.commitGraph", "false"),
		testoracle.WithConfig("fetch.writeCommitGraph", "false"),
	)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	writeOracleFile(t, repoDir, "f.txt", "root\n")
	h.Run(ctx, repoDir, "add", "f.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Alice", 1000),
		Args: []string{"commit", "-m", "root"},
	})
	writeOracleFile(t, repoDir, "f.txt", "mb\n")
	h.Run(ctx, repoDir, "add", "f.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Alice", 1100),
		Args: []string{"commit", "-m", "merge base"},
	})
	mbHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Bad branch: mb -> b1 -> b2 -> b3
	var badChain []string
	for i := 1; i <= 3; i++ {
		writeOracleFile(t, repoDir, "f.txt", fmt.Sprintf("b%d\n", i))
		h.Run(ctx, repoDir, "add", "f.txt")
		h.RunWith(ctx, testoracle.RunRequest{
			Dir: repoDir, Identity: oracleIdent("Alice", int64(1100+i*100)),
			Args: []string{"commit", "-m", fmt.Sprintf("bad-%d", i)},
		})
		badChain = append(badChain, h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD"))
	}

	// Divergent good branch: mb -> g1
	h.Run(ctx, repoDir, "checkout", "-b", "good-side", mbHex)
	writeOracleFile(t, repoDir, "g.txt", "g1\n")
	h.Run(ctx, repoDir, "add", "g.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: repoDir, Identity: oracleIdent("Bob", 1500),
		Args: []string{"commit", "-m", "good-side-1"},
	})
	goodSideHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	store := loadOracleStore(t, ctx, h, repoDir)
	mustID := func(hex string) object.ID {
		id, err := object.ParseID(object.SHA1, hex)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	mbID := mustID(mbHex)
	b1ID, b2ID, b3ID := mustID(badChain[0]), mustID(badChain[1]), mustID(badChain[2])
	goodSideID := mustID(goodSideHex)

	// 1. Start divergent bisect: oracle checks out mbID; Choose returns ChoiceMergeBaseTest on mbID!
	h.Run(ctx, repoDir, "bisect", "start", "--no-checkout", b3ID.String(), goodSideID.String())
	if head := h.RunTrimmed(ctx, repoDir, "rev-parse", "BISECT_HEAD"); head != mbHex {
		t.Fatalf("divergent BISECT_HEAD = %s, want merge base %s", head, mbHex)
	}
	chMB, err := bisect.Choose(ctx, store, bisect.State{
		Bad:  b3ID,
		Good: []object.ID{goodSideID},
	}, bisect.DefaultOptions())
	if err != nil || chMB.Kind != bisect.ChoiceMergeBaseTest || chMB.Candidate.ID() != mbID {
		t.Fatalf("Choose = (%+v, %v), want ChoiceMergeBaseTest %s", chMB, err, mbID)
	}

	// 2. Skip the merge base -> oracle warns and advances to ordinary midpoint;
	//    Classify emits SkippedBaseNotice and selects identical midpoint!
	h.Run(ctx, repoDir, "bisect", "skip")
	afterMBSkipHead := h.RunTrimmed(ctx, repoDir, "rev-parse", "BISECT_HEAD")

	trSkipMB, err := bisect.Classify(ctx, store, bisect.State{
		Bad:          b3ID,
		Good:         []object.ID{goodSideID},
		ExpectedTest: mbID,
	}, []bisect.Classification{
		{Verdict: bisect.VerdictSkip, CommitID: mbID},
	}, bisect.DefaultOptions())
	if err != nil || trSkipMB.Choice.Kind != bisect.ChoiceNext {
		t.Fatalf("Classify(skip merge base) = (%+v, %v)", trSkipMB, err)
	}
	if trSkipMB.Choice.Candidate.ID().String() != afterMBSkipHead {
		t.Fatalf("after skipping merge base: Classify=%s, oracle=%s", trSkipMB.Choice.Candidate.ID(), afterMBSkipHead)
	}
	h.Run(ctx, repoDir, "bisect", "reset")

	// 3. Ambiguous skipped ending: skip BOTH b1 and b2 between mb (good) and b3 (bad),
	//    comparing both stdout tried-list order AND exact BISECT_LOG bytes!
	sArgs := []string{"--no-checkout", b3ID.String(), mbID.String()}
	h.Run(ctx, repoDir, append([]string{"bisect", "start"}, sArgs...)...)
	stdout, _, exitErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repoDir,
		Args: []string{"bisect", "skip", b1ID.String(), b2ID.String()},
	})
	if exitErr == nil {
		t.Fatalf("expected exit code 2 on only-skipped-left, got nil error")
	}

	trAmb, err := bisect.Classify(ctx, store, bisect.State{
		Bad:                b3ID,
		Good:               []object.ID{mbID},
		ExpectedTest:       b2ID,
		AncestorsValidated: true,
	}, []bisect.Classification{
		{Verdict: bisect.VerdictSkip, CommitID: b1ID},
		{Verdict: bisect.VerdictSkip, CommitID: b2ID},
	}, bisect.DefaultOptions())
	if err != nil || trAmb.Choice.Kind != bisect.ChoiceAmbiguousSkipped {
		t.Fatalf("Classify ambiguous = (%+v, %v)", trAmb, err)
	}

	// Extract full hex IDs printed in stdout after "could be any of:".
	var oracleTried []object.ID
	_, afterHeader, foundHdr := strings.Cut(string(stdout), "could be any of:\n")
	if !foundHdr {
		t.Fatalf("missing 'could be any of:' in oracle stdout:\n%s", string(stdout))
	}
	for _, line := range strings.Split(afterHeader, "\n") {
		line = strings.TrimSpace(line)
		if len(line) == 40 {
			if parsed, pErr := object.ParseID(object.SHA1, line); pErr == nil {
				oracleTried = append(oracleTried, parsed)
			}
		}
	}
	if !slices.Equal(trAmb.Choice.Tried, oracleTried) {
		t.Fatalf("Tried order = %v, oracle = %v", trAmb.Choice.Tried, oracleTried)
	}

	b3Subj, _ := bisect.ReadCommitSubject(ctx, store.commit(t, b3ID))
	mbSubj, _ := bisect.ReadCommitSubject(ctx, store.commit(t, mbID))
	ambLogs := append([]bisect.LogRecord{
		{Kind: bisect.LogKindInitialCommit, Term: "bad", CommitID: b3ID, Subject: b3Subj},
		{Kind: bisect.LogKindInitialCommit, Term: "good", CommitID: mbID, Subject: mbSubj},
		{Kind: bisect.LogKindStart, Args: sArgs},
	}, trAmb.Log...)

	oracleAmbLog := string(h.Run(ctx, repoDir, "bisect", "log"))
	gotAmbLog := string(bisect.FormatLog(ambLogs))
	if gotAmbLog != oracleAmbLog {
		t.Fatalf("ambiguous BISECT_LOG mismatch:\ngot:\n%s\noracle:\n%s", gotAmbLog, oracleAmbLog)
	}
}
