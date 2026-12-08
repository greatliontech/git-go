//go:build gitgo_oracle

package revision_test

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
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
)

func loadOracleObjects(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string) *memObjectStore {
	t.Helper()
	return loadOracleObjectsFormat(t, ctx, h, repoDir, object.SHA1)
}

func loadOracleObjectsFormat(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string, format object.Format) *memObjectStore {
	t.Helper()
	store := newMemObjectStore(format)
	batchOut := h.RunTrimmed(ctx, repoDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	if batchOut == "" {
		return store
	}
	for _, line := range strings.Split(batchOut, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("unexpected batch-check line %q", line)
		}
		id, err := object.ParseID(format, fields[0])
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

func writeRepoFile(t *testing.T, repoDir, rel, content string) {
	t.Helper()
	full := filepath.Join(repoDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func parseHexLines(t *testing.T, text string) []object.ID {
	t.Helper()
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	out := make([]object.ID, len(lines))
	for i, l := range lines {
		tok := strings.Fields(strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(l, "-"), "<"), ">"), "="))[0]
		id, err := object.ParseID(object.SHA1, tok)
		if err != nil {
			t.Fatalf("ParseID(%q from line %q): %v", tok, l, err)
		}
		out[i] = id
	}
	return out
}

func oracleIdentAt(authorName string, aSec, cSec int64) *testoracle.StepIdentity {
	return &testoracle.StepIdentity{
		AuthorName:     authorName,
		AuthorEmail:    strings.ToLower(authorName) + "@example.test",
		AuthorDate:     fmt.Sprintf("@%d +0000", aSec),
		CommitterName:  "Committer",
		CommitterEmail: "committer@example.test",
		CommitterDate:  fmt.Sprintf("@%d +0000", cSec),
	}
}

func TestOracleAncestryAndMergeBases(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-ancestry-bases",
		"REQ-ancestry-order",
		"REQ-ancestry-ties",
		"REQ-ancestry-redundant-order",
		"REQ-ancestry-single",
		"REQ-ancestry-is-ancestor",
		"REQ-ancestry-counts",
		"REQ-ancestry-counts-exact",
		"REQ-ancestry-independent",
		"REQ-ancestry-many",
		"REQ-ancestry-octopus",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t,
		testoracle.WithConfig("core.commitGraph", "false"),
		testoracle.WithConfig("fetch.writeCommitGraph", "false"),
	)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	// Root commit at T=1000
	writeRepoFile(t, repoDir, "f.txt", "root\n")
	h.Run(ctx, repoDir, "add", "f.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdentAt("Alice", 1000, 1000),
		Args:     []string{"commit", "-m", "root"},
	})
	rootHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Equal-timestamp criss-cross bases b1 and b2 (both at T=2000)
	h.Run(ctx, repoDir, "checkout", "-b", "b1", rootHex)
	writeRepoFile(t, repoDir, "b1.txt", "b1\n")
	h.Run(ctx, repoDir, "add", "b1.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdentAt("Alice", 2000, 2000),
		Args:     []string{"commit", "-m", "b1"},
	})
	b1Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	h.Run(ctx, repoDir, "checkout", "-b", "b2", rootHex)
	writeRepoFile(t, repoDir, "b2.txt", "b2\n")
	h.Run(ctx, repoDir, "add", "b2.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdentAt("Bob", 2000, 2000),
		Args:     []string{"commit", "-m", "b2"},
	})
	b2Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// t1 merges b2 into b1 (parents [b1, b2]) at T=3000; t2 merges b1 into b2 (parents [b2, b1]) at T=3000!
	h.Run(ctx, repoDir, "checkout", "-b", "t1", b1Hex)
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdentAt("Alice", 3000, 3000),
		Args:     []string{"merge", "--no-ff", "-m", "t1", b2Hex},
	})
	t1Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	h.Run(ctx, repoDir, "checkout", "-b", "t2", b2Hex)
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdentAt("Bob", 3000, 3000),
		Args:     []string{"merge", "--no-ff", "-m", "t2", b1Hex},
	})
	t2Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	store := loadOracleObjects(t, ctx, h, repoDir)
	mustC := func(hex string) object.Commit {
		id, err := object.ParseID(object.SHA1, hex)
		if err != nil {
			t.Fatal(err)
		}
		return store.commit(t, id)
	}
	cRoot, cB1, cB2, cT1, cT2 := mustC(rootHex), mustC(b1Hex), mustC(b2Hex), mustC(t1Hex), mustC(t2Hex)

	// 1. merge-base --all order matches git 1:1 in BOTH directions!
	for _, pair := range [][2]object.Commit{{cT1, cT2}, {cT2, cT1}} {
		wantIDs := parseHexLines(t, h.RunTrimmed(ctx, repoDir, "merge-base", "--all", pair[0].ID().String(), pair[1].ID().String()))
		got, err := revision.MergeBases(ctx, pair[0], pair[1])
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(commitIDs(got.Bases), wantIDs) {
			t.Fatalf("MergeBases(%s, %s) = %v, oracle = %v", pair[0].ID(), pair[1].ID(), commitIDs(got.Bases), wantIDs)
		}
		singleWant := parseHexLines(t, h.RunTrimmed(ctx, repoDir, "merge-base", pair[0].ID().String(), pair[1].ID().String()))[0]
		singleGot, err := revision.SingleMergeBase(ctx, pair[0], pair[1])
		if err != nil || !singleGot.Found() || !singleGot.Multiple || singleGot.Base.ID() != singleWant {
			t.Fatalf("SingleMergeBase = (%+v, %v), want %s", singleGot, err, singleWant)
		}
	}

	// 2. merge-base --octopus and --independent and --is-ancestor.
	wantOct := parseHexLines(t, h.RunTrimmed(ctx, repoDir, "merge-base", "--all", "--octopus", t1Hex, t2Hex, b1Hex))
	gotOct, err := revision.OctopusMergeBases(ctx, cT1, cT2, cB1)
	if err != nil || !slices.Equal(commitIDs(gotOct.Bases), wantOct) {
		t.Fatalf("OctopusMergeBases = (%v, %v), oracle = %v", commitIDs(gotOct.Bases), err, wantOct)
	}

	wantInd := parseHexLines(t, h.RunTrimmed(ctx, repoDir, "merge-base", "--independent", t2Hex, rootHex, t1Hex, b2Hex))
	gotInd, err := revision.Independent(ctx, cT2, cRoot, cT1, cB2)
	if err != nil || !slices.Equal(commitIDs(gotInd.Commits), wantInd) {
		t.Fatalf("Independent = (%v, %v), oracle = %v", commitIDs(gotInd.Commits), err, wantInd)
	}

	_, _, ancErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repoDir,
		Args: []string{"merge-base", "--is-ancestor", t1Hex, t2Hex},
	})
	ancGot, err := revision.IsAncestor(ctx, cT1, cT2)
	if err != nil || ancGot.IsAncestor != (ancErr == nil) {
		t.Fatalf("IsAncestor(t1, t2) = %v, oracle exit err = %v", ancGot.IsAncestor, ancErr)
	}

	// 3. rev-list --left-right --count matches AheadBehind.
	lrOut := h.RunTrimmed(ctx, repoDir, "rev-list", "--left-right", "--count", t1Hex+"..."+t2Hex)
	lrFields := strings.Fields(lrOut)
	wantAhead, _ := strconv.Atoi(lrFields[0])
	wantBehind, _ := strconv.Atoi(lrFields[1])
	abGot, err := revision.AheadBehind(ctx, cT1, cT2)
	if err != nil || abGot.Ahead != wantAhead || abGot.Behind != wantBehind {
		t.Fatalf("AheadBehind = (%d, %d, %v), oracle = (%d, %d)", abGot.Ahead, abGot.Behind, err, wantAhead, wantBehind)
	}
}

func TestOracleCommitWalkOrdersSimplificationFollowGrepAndReflog(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-walk-native",
		"REQ-revision-walk-follow-native",
		"REQ-revision-peel-helper",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t,
		testoracle.WithConfig("core.commitGraph", "false"),
		testoracle.WithConfig("fetch.writeCommitGraph", "false"),
	)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	// Build a rich history with timestamp inversions, -s ours merge, cherry-pick,
	// rename + copy for --follow, annotated tag, and reflog entries!
	trackedBody := "alpha\nbeta\ngamma\ndelta\nepsilon\n"
	writeRepoFile(t, repoDir, "orig.txt", trackedBody)
	writeRepoFile(t, repoDir, "f.txt", "v0\n")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdentAt("Alice", 500, 500),
		Args:     []string{"commit", "-m", "init commit\ntopic: core"},
	})
	cInitHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Branch side: modifies f.txt (with timestamp inversion: author=600, committer=200)
	h.Run(ctx, repoDir, "checkout", "-b", "side", cInitHex)
	writeRepoFile(t, repoDir, "f.txt", "side-mod\n")
	h.Run(ctx, repoDir, "add", "f.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdentAt("Bob", 600, 200),
		Args:     []string{"commit", "-m", "side change\ntopic: side"},
	})
	cSideHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Mainline: merges side with "-s ours" (so f.txt stays "v0\n": TREESAME to init, !TREESAME to side!)
	h.Run(ctx, repoDir, "checkout", "main")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdentAt("Alice", 300, 700),
		Args:     []string{"merge", "--no-ff", "-s", "ours", "-m", "ours merge", cSideHex},
	})

	// Rename orig.txt -> moved.txt on main
	h.Run(ctx, repoDir, "mv", "orig.txt", "moved.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdentAt("Carol", 800, 800),
		Args:     []string{"commit", "-m", "rename file\ntopic: refactor"},
	})
	cRenameHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Unrelated commit on main
	writeRepoFile(t, repoDir, "noise.txt", "noise\n")
	h.Run(ctx, repoDir, "add", "noise.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdentAt("Alice", 900, 900),
		Args:     []string{"commit", "-m", "add noise"},
	})
	cMainHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Cherry branch from cSideHex cherry-picking noise.txt for --cherry-mark / --cherry-pick!
	h.Run(ctx, repoDir, "checkout", "-b", "cherry", cSideHex)
	writeRepoFile(t, repoDir, "noise.txt", "noise\n")
	h.Run(ctx, repoDir, "add", "noise.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdentAt("Dave", 950, 950),
		Args:     []string{"commit", "-m", "cherry noise"},
	})
	cCherryHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Annotated tag pointing to main
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdentAt("Alice", 960, 960),
		Args:     []string{"tag", "-a", "-m", "release v1", "v1.0", cMainHex},
	})
	tagHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/tags/v1.0")

	store := loadOracleObjects(t, ctx, h, repoDir)
	mustC := func(hex string) object.Commit {
		id, _ := object.ParseID(object.SHA1, hex)
		return store.commit(t, id)
	}
	cInit, cSide, cMain, cCherry := mustC(cInitHex), mustC(cSideHex), mustC(cMainHex), mustC(cCherryHex)

	// Verify PeelToCommit against v1.0^{commit}!
	tagID, _ := object.ParseID(object.SHA1, tagHex)
	tagObj, err := store.Object(ctx, tagID)
	if err != nil {
		t.Fatal(err)
	}
	peeledC, err := revision.PeelToCommit(ctx, tagObj)
	if err != nil || peeledC.ID() != cMain.ID() {
		t.Fatalf("PeelToCommit(v1.0) = (%v, %v), want %s", peeledC, err, cMain.ID())
	}

	// 1. Compare all orders, --reverse, --first-parent, and --boundary against git rev-list!
	orderCases := []struct {
		name string
		args []string
		opts revision.WalkOptions
	}{
		{"default", []string{cMainHex}, revision.WalkOptions{Order: revision.OrderDefault}},
		{"topo", []string{"--topo-order", cMainHex}, revision.WalkOptions{Order: revision.OrderTopological}},
		{"date", []string{"--date-order", cMainHex}, revision.WalkOptions{Order: revision.OrderDate}},
		{"author-date", []string{"--author-date-order", cMainHex}, revision.WalkOptions{Order: revision.OrderAuthorDate}},
		{"reverse-topo", []string{"--topo-order", "--reverse", cMainHex}, revision.WalkOptions{Order: revision.OrderTopological, Reverse: true}},
		{"first-parent-boundary", []string{"--first-parent", "--boundary", "-n", "2", cMainHex}, revision.WalkOptions{FirstParent: true, Boundary: true, MaxCount: opt.Of(2)}},
		{"ancestry-path", []string{"--ancestry-path", cInitHex + ".." + cMainHex}, revision.WalkOptions{AncestryPath: true}},
	}
	for _, tc := range orderCases {
		args := append([]string{"rev-list"}, tc.args...)
		want := parseHexLines(t, h.RunTrimmed(ctx, repoDir, args...))
		def := revision.WalkDefinition{Starts: []object.Commit{cMain}, Options: tc.opts}
		if tc.name == "ancestry-path" {
			def.Excludes = []object.Commit{cInit}
		}
		got, _, err := revision.Collect(ctx, def)
		if err != nil {
			t.Fatalf("%s: Collect failed: %v", tc.name, err)
		}
		if !slices.Equal(entryCommitIDs(got), want) {
			t.Fatalf("%s: got %v, oracle = %v", tc.name, entryCommitIDs(got), want)
		}
	}

	// 2. Compare --cherry-pick --left-right against git rev-list!
	wantCherryPick := parseHexLines(t, h.RunTrimmed(ctx, repoDir, "rev-list", "--cherry-pick", "--left-right", cMainHex+"..."+cCherryHex))
	gotCherryPick, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Symmetric: &revision.SymmetricPair{Left: cMain, Right: cCherry},
		Options: revision.WalkOptions{
			TrackSides:       true,
			PatchEquivalence: revision.PatchEquivOmit,
		},
	})
	if err != nil || !slices.Equal(entryCommitIDs(gotCherryPick), wantCherryPick) {
		t.Fatalf("--cherry-pick = (%v, %v), oracle = %v", entryCommitIDs(gotCherryPick), err, wantCherryPick)
	}

	// 3. Compare path simplification (--simplify-merges --parents on -s ours merge!) against git rev-list!
	rawSimp := strings.TrimSpace(h.RunTrimmed(ctx, repoDir, "rev-list", "--simplify-merges", "--parents", cMainHex, "--", "f.txt"))
	gotSimp, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{cMain},
		Options: revision.WalkOptions{
			PathSelector:   literalPathsSelector("f.txt"),
			Simplification: revision.SimplifyMerges,
			RewriteParents: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var formattedGot []string
	for _, e := range gotSimp {
		toks := []string{e.Commit.ID().String()}
		for _, p := range e.Parents {
			toks = append(toks, p.ID().String())
		}
		formattedGot = append(formattedGot, strings.Join(toks, " "))
	}
	if strings.Join(formattedGot, "\n") != rawSimp {
		t.Fatalf("--simplify-merges --parents:\ngot:\n%s\noracle:\n%s", strings.Join(formattedGot, "\n"), rawSimp)
	}
	_ = cSide

	// 4. Compare --follow (default, -c, and --cc) on moved.txt against git log --follow!
	for _, fCase := range []struct {
		flag string
		mode revision.FollowMergeMode
	}{
		{"", revision.FollowMergeOmit},
		{"-c", revision.FollowMergeCombined},
		{"--cc", revision.FollowMergeDenseCombined},
	} {
		fArgs := []string{"log", "--format=COMMIT:%H", "--follow"}
		if fCase.flag != "" {
			fArgs = append(fArgs, fCase.flag)
		}
		fArgs = append(fArgs, cMainHex, "--", "moved.txt")
		rawFollowOut := h.RunTrimmed(ctx, repoDir, fArgs...)
		var wantFollow []object.ID
		for _, line := range strings.Split(rawFollowOut, "\n") {
			if hex, ok := strings.CutPrefix(line, "COMMIT:"); ok {
				id, pErr := object.ParseID(object.SHA1, strings.TrimSpace(hex))
				if pErr != nil {
					t.Fatalf("ParseID(%q): %v", hex, pErr)
				}
				wantFollow = append(wantFollow, id)
			}
		}
		fOpts := revision.DefaultFollowOptions("moved.txt")
		fOpts.MergeMode = fCase.mode
		gotFollow, _, err := revision.Collect(ctx, revision.WalkDefinition{
			Starts:  []object.Commit{cMain},
			Options: revision.WalkOptions{Follow: &fOpts},
		})
		if err != nil || !slices.Equal(entryCommitIDs(gotFollow), wantFollow) {
			t.Fatalf("--follow %s moved.txt = (%v, %v), oracle = %v", fCase.flag, entryCommitIDs(gotFollow), err, wantFollow)
		}
	}

	// 4b. Compare default --parents --reverse, --maximal-only, and --no-walk --parents path walks against git rev-list!
	wantRevParents := parseHexLines(t, h.RunTrimmed(ctx, repoDir, "rev-list", "--reverse", "--parents", cMainHex, "--", "f.txt"))
	gotRevParents, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{cMain},
		Options: revision.WalkOptions{
			PathSelector:   literalPathsSelector("f.txt"),
			RewriteParents: true,
			Reverse:        true,
		},
	})
	if err != nil || !slices.Equal(entryCommitIDs(gotRevParents), wantRevParents) {
		t.Fatalf("--reverse --parents -- f.txt = (%v, %v), oracle = %v", entryCommitIDs(gotRevParents), err, wantRevParents)
	}

	wantMaxOnly := parseHexLines(t, h.RunTrimmed(ctx, repoDir, "rev-list", "--maximal-only", cMainHex, cSideHex, cInitHex))
	gotMaxOnly, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:  []object.Commit{cMain, cSide, cInit},
		Options: revision.WalkOptions{MaximalOnly: true},
	})
	if err != nil || !slices.Equal(entryCommitIDs(gotMaxOnly), wantMaxOnly) {
		t.Fatalf("Collect --maximal-only = (%v, %v), oracle = %v", entryCommitIDs(gotMaxOnly), err, wantMaxOnly)
	}

	cRename := mustC(cRenameHex)
	rawNoWalkParents := strings.TrimSpace(h.RunTrimmed(ctx, repoDir, "rev-list", "--no-walk", "--parents", cRenameHex, "--", "orig.txt"))
	gotNoWalkParents, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{cRename},
		Options: revision.WalkOptions{
			NoWalk:         revision.NoWalkSorted,
			PathSelector:   literalPathsSelector("orig.txt"),
			RewriteParents: true,
		},
	})
	if err != nil || len(gotNoWalkParents) != 1 {
		t.Fatalf("--no-walk --parents cRename -- orig.txt = (%v, %v), want 1 entry", entryCommitIDs(gotNoWalkParents), err)
	}
	nwLineToks := []string{gotNoWalkParents[0].Commit.ID().String()}
	for _, p := range gotNoWalkParents[0].Parents {
		nwLineToks = append(nwLineToks, p.ID().String())
	}
	if strings.Join(nwLineToks, " ") != rawNoWalkParents {
		t.Fatalf("--no-walk --parents cRename -- orig.txt = %q, oracle = %q", strings.Join(nwLineToks, " "), rawNoWalkParents)
	}

	// 5. Compare --grep + --author + --invert-grep against git rev-list!
	wantGrep := parseHexLines(t, h.RunTrimmed(ctx, repoDir, "rev-list", "--author=Alice", "--grep=noise", "--invert-grep", cMainHex))
	gotGrep, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{cMain},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				AuthorPatterns: []string{"Alice"},
				Patterns:       []string{"noise"},
				Engine:         revision.PatternBRE,
				RegexCompiler:  testPOSIXRegexCompiler(),
				Invert:         true,
			},
		},
	})
	if err != nil || !slices.Equal(entryCommitIDs(gotGrep), wantGrep) {
		t.Fatalf("--author + --invert-grep = (%v, %v), oracle = %v", entryCommitIDs(gotGrep), err, wantGrep)
	}

	// 6. Compare -g reflog walk against git rev-list -g refs/heads/main!
	wantReflog := parseHexLines(t, h.RunTrimmed(ctx, repoDir, "rev-list", "-g", "refs/heads/main"))
	logBytes, err := os.ReadFile(filepath.Join(repoDir, ".git", "logs", "refs", "heads", "main"))
	if err != nil {
		t.Fatal(err)
	}
	parsedLog, err := reflog.ParseLog(object.SHA1, "logs/refs/heads/main", logBytes)
	if err != nil {
		t.Fatal(err)
	}
	refMain, _ := reference.NewName("refs/heads/main")
	gotReflog, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Reflog: &revision.ReflogWalk{
			Starts:  []revision.ReflogStart{{Name: refMain, Selector: revision.ReflogSelectNone}},
			Reflogs: &memReflogReader{histories: map[reference.Name][]reflog.Entry{refMain: parsedLog}},
			Objects: store,
		},
	})
	if err != nil || !slices.Equal(entryCommitIDs(gotReflog), wantReflog) {
		t.Fatalf("-g reflog walk = (%v, %v), oracle = %v", entryCommitIDs(gotReflog), err, wantReflog)
	}
}

type oracleObjectRow struct {
	ID      object.ID
	Path    string
	HasPath bool
}

func parseOracleRevListObjectsZ(
	t *testing.T,
	format object.Format,
	store *memObjectStore,
	raw []byte,
) (rows []oracleObjectRow, omitted []object.ID, missing map[object.ID]revision.MissingObjectRecord) {
	t.Helper()
	missing = make(map[object.ID]revision.MissingObjectRecord)
	if len(raw) == 0 {
		return nil, nil, missing
	}
	parts := strings.Split(string(raw), "\x00")
	for i := 0; i < len(parts); i++ {
		tok := parts[i]
		if tok == "" {
			continue
		}
		// Note: `--filter-print-omitted` always prints `~<oid>\n` at the end.
		if strings.Contains(tok, "\n") {
			for _, subline := range strings.Split(tok, "\n") {
				if subline == "" {
					continue
				}
				if hex, ok := strings.CutPrefix(subline, "~"); ok {
					id, err := object.ParseID(format, hex)
					if err != nil {
						t.Fatalf("ParseID(omitted %q): %v", hex, err)
					}
					omitted = append(omitted, id)
				} else {
					t.Fatalf("unexpected newline token %q", subline)
				}
			}
			continue
		}
		if hex, ok := strings.CutPrefix(tok, "~"); ok {
			id, err := object.ParseID(format, hex)
			if err != nil {
				t.Fatalf("ParseID(omitted %q): %v", hex, err)
			}
			omitted = append(omitted, id)
			continue
		}
		id, err := object.ParseID(format, tok)
		if err != nil {
			t.Fatalf("ParseID(%q): %v", tok, err)
		}
		if i+1 < len(parts) && parts[i+1] == "missing=yes" {
			rec := revision.MissingObjectRecord{ID: id}
			i++
			for i+1 < len(parts) {
				nxt := parts[i+1]
				if pVal, ok := strings.CutPrefix(nxt, "path="); ok {
					rec.Path = pVal
					rec.HasPath = true
					i++
					continue
				}
				if tVal, ok := strings.CutPrefix(nxt, "type="); ok {
					k, kErr := object.ParseKind(tVal)
					if kErr != nil {
						t.Fatalf("ParseKind(%q): %v", tVal, kErr)
					}
					rec.ExpectedKind = k
					rec.HasExpectedKind = true
					i++
					continue
				}
				break
			}
			missing[id] = rec
			continue
		}
		if i+1 < len(parts) {
			if pVal, ok := strings.CutPrefix(parts[i+1], "path="); ok {
				i++
				rows = append(rows, oracleObjectRow{ID: id, Path: pVal, HasPath: true})
				continue
			}
		}
		// In `-z` mode, root trees (`name == ""`) omit `path=`, whereas commits
		// and unnamed blobs legitimately have HasPath=false.
		hasEmptyTreePath := false
		if store != nil {
			if obj, ok := store.objects[id]; ok && obj.Kind() == object.KindTree {
				hasEmptyTreePath = true
			}
		}
		rows = append(rows, oracleObjectRow{ID: id, Path: "", HasPath: hasEmptyTreePath})
	}
	object.SortIDs(omitted)
	omitted = slices.Compact(omitted)
	seen := make(map[object.ID]bool, len(rows))
	dedup := rows[:0]
	for _, r := range rows {
		if !seen[r.ID] {
			seen[r.ID] = true
			dedup = append(dedup, r)
		}
	}
	return dedup, omitted, missing
}

func TestOracleObjectWalkAndFiltersSHA1AndSHA256(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-plain-exclusion",
		"REQ-object-walk-order",
		"REQ-object-walk-path",
		"REQ-object-walk-root-path",
		"REQ-object-walk-provided",
		"REQ-object-walk-blob-none",
		"REQ-object-walk-blob-limit",
		"REQ-object-walk-tree-depth",
		"REQ-object-walk-depth-revisit",
		"REQ-object-walk-type",
		"REQ-object-walk-sparse",
		"REQ-object-walk-sparse-direct-evidence",
		"REQ-object-walk-combine",
		"REQ-object-walk-filter-native",
		"REQ-object-walk-omitted",
		"REQ-object-walk-omitted-type",
		"REQ-object-walk-missing-omit",
		"REQ-object-walk-missing-commit",
		"REQ-object-walk-missing-report",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			h := testoracle.NewHarness(t,
				testoracle.WithConfig("core.commitGraph", "false"),
				testoracle.WithConfig("fetch.writeCommitGraph", "false"),
				testoracle.WithConfig("pack.useBitmaps", "false"),
			)
			repoDir := filepath.Join(t.TempDir(), "repo")
			initArgs := []string{"init", "-b", "main"}
			if format == object.SHA256 {
				initArgs = append(initArgs, "--object-format=sha256")
			}
			initArgs = append(initArgs, repoDir)
			h.Run(ctx, "", initArgs...)

			// Commit 1: restored content ("orig-small") + nested dir.
			writeRepoFile(t, repoDir, "restored.txt", "orig\n")
			writeRepoFile(t, repoDir, "dir/sub/keep.txt", "keep\n")
			writeRepoFile(t, repoDir, "dir/sub/drop.txt", "0123456789abcdef\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleIdentAt("Alice", 100, 100),
				Args:     []string{"commit", "-m", "c1"},
			})
			c1Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

			// Commit 2: replaces restored.txt, adds deep shared subtree.
			writeRepoFile(t, repoDir, "restored.txt", "temporary-replacement-longer\n")
			writeRepoFile(t, repoDir, "a/b/sub/keep.txt", "keep\n")
			writeRepoFile(t, repoDir, "a/b/sub/drop.txt", "0123456789abcdef\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleIdentAt("Alice", 200, 200),
				Args:     []string{"commit", "-m", "c2"},
			})
			c2Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

			// Commit 3: restores restored.txt to "orig\n" and adds space-containing path.
			writeRepoFile(t, repoDir, "restored.txt", "orig\n")
			writeRepoFile(t, repoDir, "space name.txt", "sp\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleIdentAt("Alice", 300, 300),
				Args:     []string{"commit", "-m", "c3"},
			})
			c3Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

			// Annotated tag "vt" on c3.
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleIdentAt("Alice", 310, 310),
				Args:     []string{"tag", "-a", "-m", "tagged", "vt", c3Hex},
			})
			vtHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/tags/vt")

			// Write sparse-checkout pattern blob into repo object database.
			sparseSpec := "/dir/\n!**/drop.txt\n"
			sparseTmp := filepath.Join(t.TempDir(), "sparse-patterns")
			if err := os.WriteFile(sparseTmp, []byte(sparseSpec), 0o644); err != nil {
				t.Fatal(err)
			}
			sparseHex := h.RunTrimmed(ctx, repoDir, "hash-object", "-w", sparseTmp)
			sparseID, err := object.ParseID(format, sparseHex)
			if err != nil {
				t.Fatal(err)
			}

			store := loadOracleObjectsFormat(t, ctx, h, repoDir, format)
			// Build a second store WITHOUT sparseID to verify FilterSparseSelection needs no blob!
			storeWithoutSparseBlob := loadOracleObjectsFormat(t, ctx, h, repoDir, format)
			delete(storeWithoutSparseBlob.objects, sparseID)

			mustID := func(hex string) object.ID {
				id, pErr := object.ParseID(format, hex)
				if pErr != nil {
					t.Fatal(pErr)
				}
				return id
			}
			c1 := store.commit(t, mustID(c1Hex))
			c2 := store.commit(t, mustID(c2Hex))
			c3 := store.commit(t, mustID(c3Hex))
			_ = c1
			vtID := mustID(vtHex)
			dirSubHex := h.RunTrimmed(ctx, repoDir, "rev-parse", c3Hex+":dir/sub")
			dirSubID := mustID(dirSubHex)

			// 1. Compare filter matrix (with ReportOmitted and both FilterProvidedObjects modes) against git rev-list -z --objects!
			filterSpecs := []string{
				"",
				"blob:none",
				"blob:limit=0",
				"blob:limit=10",
				"tree:0",
				"tree:1",
				"tree:2",
				"tree:3",
				"object:type=commit",
				"object:type=tree",
				"object:type=blob",
				"object:type=tag",
				"sparse:oid=" + sparseHex,
				"combine:blob:limit=10+tree:3",
				"combine:object:type=tree+blob:limit=10",
			}

			for _, spec := range filterSpecs {
				for _, filterProvided := range []bool{false, true} {
					var f revision.ObjectFilter
					if spec != "" {
						f, err = revision.ParseFilterSpec(ctx, format, spec, revision.DefaultParseFilterOptions())
						if err != nil {
							t.Fatalf("ParseFilterSpec(%q): %v", spec, err)
						}
					}

					args := []string{"rev-list", "-z", "--objects"}
					if spec != "" {
						args = append(args, "--filter="+spec, "--filter-print-omitted")
						if filterProvided {
							args = append(args, "--filter-provided-objects")
						}
					}
					args = append(args, "vt", c3Hex+":dir/sub", "^"+c2Hex)

					rawOut := h.Run(ctx, repoDir, args...)
					wantRows, wantOmitted, _ := parseOracleRevListObjectsZ(t, format, store, rawOut)

					gotEntries, gotRep, wErr := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
						Commits: revision.WalkDefinition{
							Excludes: []object.Commit{c2},
						},
						Roots: []revision.ExplicitRoot{
							revision.ExplicitNamedTagRoot(vtID, "vt"),
							revision.ExplicitTreePathRoot(dirSubID, "dir/sub"),
						},
						Options: revision.ObjectWalkOptions{
							Filter:                f,
							FilterProvidedObjects: filterProvided,
							ReportOmitted:         spec != "",
							SparsePatternParser:   wildmatch.PathPatternParser(wildmatch.PathPatternOptions{}),
						},
					})
					if wErr != nil {
						t.Fatalf("WalkObjects(spec=%q, provided=%v): %v", spec, filterProvided, wErr)
					}

					gotRows := make([]oracleObjectRow, len(gotEntries))
					for i, e := range gotEntries {
						gotRows[i] = oracleObjectRow{ID: e.ID, Path: e.Path, HasPath: e.HasPath}
					}
					if !slices.Equal(gotRows, wantRows) {
						t.Fatalf("spec=%q provided=%v rows mismatch:\ngot:  %+v\nwant: %+v", spec, filterProvided, gotRows, wantRows)
					}
					if spec != "" && !slices.Equal(gotRep.Omitted, wantOmitted) {
						t.Fatalf("spec=%q provided=%v omitted mismatch:\ngot:  %v\nwant: %v", spec, filterProvided, gotRep.Omitted, wantOmitted)
					}

					// For sparse:oid, also assert exact equality with direct FilterSparseBlob and blob-free FilterSparseSelection!
					if strings.HasPrefix(spec, "sparse:oid=") {
						directBlobF, _ := revision.FilterSparseBlob(sparseID)
						directSelF, _ := revision.FilterSparseSelection(
							revision.NewSparsePatternSelection(wildmatch.ParsePathPatterns([]byte(sparseSpec), wildmatch.PathPatternOptions{})),
						)
						c2NoBlob := storeWithoutSparseBlob.commit(t, c2.ID())
						for idx, df := range []revision.ObjectFilter{directBlobF, directSelF} {
							targetStore := store
							excCommit := c2
							if idx == 1 {
								targetStore = storeWithoutSparseBlob
								excCommit = c2NoBlob
							}
							walkOpts := revision.ObjectWalkOptions{
								Filter:                df,
								FilterProvidedObjects: filterProvided,
								ReportOmitted:         true,
							}
							if idx == 0 {
								walkOpts.SparsePatternParser = wildmatch.PathPatternParser(wildmatch.PathPatternOptions{})
							}
							dOut, dRep, dErr := revision.CollectObjects(ctx, targetStore, revision.ObjectWalkDefinition{
								Commits: revision.WalkDefinition{Excludes: []object.Commit{excCommit}},
								Roots: []revision.ExplicitRoot{
									revision.ExplicitNamedTagRoot(vtID, "vt"),
									revision.ExplicitTreePathRoot(dirSubID, "dir/sub"),
								},
								Options: walkOpts,
							})
							if dErr != nil || !slices.Equal(dOut, gotEntries) || !slices.Equal(dRep.Omitted, gotRep.Omitted) {
								t.Fatalf("direct sparse variant %d mismatch: err=%v", idx, dErr)
							}
						}
					}
				}
			}

			// 2. Compare --missing=print-info -z with a hidden loose blob ("space name.txt") against git rev-list!
			missBlobHex := h.RunTrimmed(ctx, repoDir, "rev-parse", c3Hex+":space name.txt")
			missBlobID := mustID(missBlobHex)
			objFile := filepath.Join(repoDir, ".git", "objects", missBlobHex[:2], missBlobHex[2:])
			hiddenFile := objFile + ".hidden"
			if err := os.Rename(objFile, hiddenFile); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.Rename(hiddenFile, objFile) }()

			rawMiss := h.Run(ctx, repoDir, "rev-list", "-z", "--objects", "--missing=print-info", c3Hex, "^"+c2Hex)
			missStore := loadOracleObjectsFormat(t, ctx, h, repoDir, format)
			wantMissRows, _, wantMissMap := parseOracleRevListObjectsZ(t, format, missStore, rawMiss)
			gotMissEntries, gotMissRep, err := revision.CollectObjects(ctx, missStore, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{missStore.commit(t, c3.ID())},
					Excludes: []object.Commit{missStore.commit(t, c2.ID())},
				},
				Options: revision.ObjectWalkOptions{MissingPolicy: revision.MissingReport},
			})
			if err != nil {
				t.Fatalf("MissingReport oracle walk: %v", err)
			}
			gotMissRows := make([]oracleObjectRow, len(gotMissEntries))
			for i, e := range gotMissEntries {
				gotMissRows[i] = oracleObjectRow{ID: e.ID, Path: e.Path, HasPath: e.HasPath}
			}
			if !slices.Equal(gotMissRows, wantMissRows) {
				t.Fatalf("MissingReport rows mismatch:\ngot:  %+v\nwant: %+v", gotMissRows, wantMissRows)
			}
			if len(gotMissRep.MissingObjects) != 1 || gotMissRep.MissingObjects[0] != wantMissMap[missBlobID] {
				t.Fatalf("MissingObjects = %+v, oracle = %+v", gotMissRep.MissingObjects, wantMissMap)
			}

			// 3. Compare positive PruneMinTime cutoff (--max-age=150) against native git rev-list --objects:
			// C0@100 ("f":"hello") <- C1@200 ("f":"hello", "g":"world") retains "f":"hello"!
			pmDir := filepath.Join(t.TempDir(), "pmrepo")
			pmInit := []string{"init", "-b", "main"}
			if format == object.SHA256 {
				pmInit = append(pmInit, "--object-format=sha256")
			}
			pmInit = append(pmInit, pmDir)
			h.Run(ctx, "", pmInit...)

			writeRepoFile(t, pmDir, "f", "hello")
			h.Run(ctx, pmDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      pmDir,
				Identity: oracleIdentAt("Alice", 100, 100),
				Args:     []string{"commit", "-m", "pm0"},
			})
			writeRepoFile(t, pmDir, "g", "world")
			h.Run(ctx, pmDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      pmDir,
				Identity: oracleIdentAt("Alice", 200, 200),
				Args:     []string{"commit", "-m", "pm1"},
			})
			pm1Hex := h.RunTrimmed(ctx, pmDir, "rev-parse", "HEAD")

			pmStore := loadOracleObjectsFormat(t, ctx, h, pmDir, format)
			rawPM := h.Run(ctx, pmDir, "rev-list", "-z", "--objects", "--max-age=150", pm1Hex)
			wantPMRows, _, _ := parseOracleRevListObjectsZ(t, format, pmStore, rawPM)

			pm1ID, err := object.ParseID(format, pm1Hex)
			if err != nil {
				t.Fatal(err)
			}
			gotPMEntries, _, err := revision.CollectObjects(ctx, pmStore, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts: []object.Commit{pmStore.commit(t, pm1ID)},
					Options: revision.WalkOptions{
						MinTime:      opt.Of(int64(150)),
						PruneMinTime: true,
					},
				},
			})
			if err != nil {
				t.Fatalf("PruneMinTime oracle walk: %v", err)
			}
			gotPMRows := make([]oracleObjectRow, len(gotPMEntries))
			for i, e := range gotPMEntries {
				gotPMRows[i] = oracleObjectRow{ID: e.ID, Path: e.Path, HasPath: e.HasPath}
			}
			if !slices.Equal(gotPMRows, wantPMRows) {
				t.Fatalf("PruneMinTime oracle rows mismatch:\ngot:  %+v\nwant: %+v", gotPMRows, wantPMRows)
			}
		})
	}
}

func TestOracleLastModifiedSHA1AndSHA256(t *testing.T) {
	t.Parallel()

	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			h := testoracle.NewHarness(t,
				testoracle.WithConfig("core.commitGraph", "false"),
				testoracle.WithConfig("fetch.writeCommitGraph", "false"),
			)
			repoDir := filepath.Join(t.TempDir(), "repo")
			initArgs := []string{"init", "-b", "main"}
			if format == object.SHA256 {
				initArgs = append(initArgs, "--object-format=sha256")
			}
			initArgs = append(initArgs, repoDir)
			h.Run(ctx, "", initArgs...)

			// Build diamond cherry-pick + nested tree history.
			writeRepoFile(t, repoDir, "file.txt", "base\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleIdentAt("Alice", 100, 100),
				Args:     []string{"commit", "-m", "c1"},
			})
			c1Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

			// Left branch adds a/file.txt and shared.txt
			h.Run(ctx, repoDir, "checkout", "-b", "left", c1Hex)
			writeRepoFile(t, repoDir, "a/file.txt", "left-a\n")
			writeRepoFile(t, repoDir, "shared.txt", "same-cherry\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleIdentAt("Alice", 200, 200),
				Args:     []string{"commit", "-m", "left"},
			})
			leftHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

			// Right branch adds a/b/file.txt and identical shared.txt (with newer timestamp 300)
			h.Run(ctx, repoDir, "checkout", "-b", "right", c1Hex)
			writeRepoFile(t, repoDir, "a/b/file.txt", "right-ab\n")
			writeRepoFile(t, repoDir, "shared.txt", "same-cherry\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleIdentAt("Bob", 300, 300),
				Args:     []string{"commit", "-m", "right"},
			})
			rightHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

			// Merge right into left on main (stored parent order: [left, right]!)
			h.Run(ctx, repoDir, "checkout", "-b", "merged", leftHex)
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleIdentAt("Alice", 400, 400),
				Args:     []string{"merge", "--no-ff", "-m", "merge", rightHex},
			})
			mergeHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

			store := loadOracleObjectsFormat(t, ctx, h, repoDir, format)
			mustC := func(hex string) object.Commit {
				id, pErr := object.ParseID(format, hex)
				if pErr != nil {
					t.Fatal(pErr)
				}
				return store.commit(t, id)
			}
			c1, cMerge := mustC(c1Hex), mustC(mergeHex)

			cases := []struct {
				name string
				args []string
				req  revision.LastModifiedRequest
			}{
				{
					name: "default",
					args: []string{"last-modified", "-z", mergeHex},
					req:  revision.LastModifiedRequest{Start: cMerge},
				},
				{
					name: "recursive",
					args: []string{"last-modified", "-z", "-r", mergeHex},
					req: revision.LastModifiedRequest{
						Start:   cMerge,
						Options: revision.LastModifiedOptions{Recursive: true},
					},
				},
				{
					name: "recursive-show-trees",
					args: []string{"last-modified", "-z", "-r", "-t", mergeHex},
					req: revision.LastModifiedRequest{
						Start:   cMerge,
						Options: revision.LastModifiedOptions{Recursive: true, IncludeTrees: true},
					},
				},
				{
					name: "max-depth-1",
					args: []string{"last-modified", "-z", "--max-depth=1", mergeHex},
					req: revision.LastModifiedRequest{
						Start:   cMerge,
						Options: revision.LastModifiedOptions{MaxDepth: 1},
					},
				},
				{
					name: "exclude-c1",
					args: []string{"last-modified", "-z", c1Hex + ".." + mergeHex},
					req: revision.LastModifiedRequest{
						Start:    cMerge,
						Excludes: []object.Commit{c1},
					},
				},
				{
					name: "max-count-1",
					args: []string{"last-modified", "-z", "-1", mergeHex},
					req: revision.LastModifiedRequest{
						Start:   cMerge,
						Options: revision.LastModifiedOptions{MaxCount: opt.Of(1)},
					},
				},
			}

			for _, tc := range cases {
				raw := string(h.Run(ctx, repoDir, tc.args...))
				type lmRow struct {
					Boundary bool
					ID       object.ID
					Path     string
				}
				var want []lmRow
				for _, rec := range strings.Split(raw, "\x00") {
					if rec == "" {
						continue
					}
					commitPart, pathPart, ok := strings.Cut(rec, "\t")
					if !ok {
						t.Fatalf("unexpected last-modified record %q", rec)
					}
					boundary := false
					if trimmed, hasCaret := strings.CutPrefix(commitPart, "^"); hasCaret {
						boundary = true
						commitPart = trimmed
					}
					id, pErr := object.ParseID(format, commitPart)
					if pErr != nil {
						t.Fatalf("ParseID(%q): %v", commitPart, pErr)
					}
					want = append(want, lmRow{Boundary: boundary, ID: id, Path: pathPart})
				}
				// Canonicalize path order within adjacent same-commit runs on oracle output
				// (native git iterates an internal hashmap per commit).
				for i := 0; i < len(want); {
					j := i + 1
					for j < len(want) && want[j].ID == want[i].ID && want[j].Boundary == want[i].Boundary {
						j++
					}
					if j-i > 1 {
						slices.SortFunc(want[i:j], func(a, b lmRow) int {
							return strings.Compare(a.Path, b.Path)
						})
					}
					i = j
				}

				gotEntries, _, lErr := revision.LastModified(ctx, tc.req)
				if lErr != nil {
					t.Fatalf("%s: LastModified failed: %v", tc.name, lErr)
				}
				got := make([]lmRow, len(gotEntries))
				for i, e := range gotEntries {
					got[i] = lmRow{Boundary: e.Boundary, ID: e.CommitID, Path: e.Path}
				}
				if !slices.Equal(got, want) {
					t.Fatalf("%s mismatch:\ngot:  %+v\nwant: %+v", tc.name, got, want)
				}
			}
		})
	}
}
