//go:build gitgo_oracle

package blame_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/stipulator/stipulate"
)

func newBlameOracleHarness(t *testing.T) *testoracle.Harness {
	t.Helper()
	_ = testoracle.RequireGit(t)
	return testoracle.NewHarness(t,
		testoracle.WithConfig("core.commitGraph", "false"),
		testoracle.WithConfig("fetch.writeCommitGraph", "false"),
		testoracle.WithConfig("pack.useBitmaps", "false"),
	)
}

func loadOracleObjects(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string, format object.Format) *memObjectStore {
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

func mustOracleCommit(t *testing.T, ctx context.Context, store object.Reader, format object.Format, hex string) object.Commit {
	t.Helper()
	id, err := object.ParseID(format, strings.TrimSpace(hex))
	if err != nil {
		t.Fatalf("ParseID(%q): %v", hex, err)
	}
	obj, err := store.Object(ctx, id)
	if err != nil {
		t.Fatalf("store.Object(%s): %v", id, err)
	}
	c, ok := obj.(object.Commit)
	if !ok {
		t.Fatalf("object %s has kind %s, want commit", id, obj.Kind())
	}
	return c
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

func oracleIdent(name string, aSec, cSec int64) *testoracle.StepIdentity {
	return &testoracle.StepIdentity{
		AuthorName:     name,
		AuthorEmail:    strings.ToLower(name) + "@example.test",
		AuthorDate:     fmt.Sprintf("@%d +0000", aSec),
		CommitterName:  name,
		CommitterEmail: strings.ToLower(name) + "@example.test",
		CommitterDate:  fmt.Sprintf("@%d +0000", cSec),
	}
}

type oracleBlameRange struct {
	uncommitted bool
	commitID    object.ID
	origPath    string
	origStart   int
	finalStart  int
	lineCount   int
	boundary    bool
	ignored     bool
	unblamable  bool
	previous    blame.PreviousOrigin
}

func parseOracleCommitToken(t *testing.T, format object.Format, hex string) (object.ID, bool) {
	t.Helper()
	id, err := object.ParseID(format, hex)
	if err != nil {
		t.Fatalf("ParseID(%q): %v", hex, err)
	}
	if id.IsNull() {
		return object.ID{}, true
	}
	return id, false
}

func parsePreviousHeader(t *testing.T, format object.Format, rest string) blame.PreviousOrigin {
	t.Helper()
	hexLen := format.HexSize()
	if len(rest) <= hexLen || rest[hexLen] != ' ' {
		t.Fatalf("malformed previous header %q", rest)
	}
	id, err := object.ParseID(format, rest[:hexLen])
	if err != nil {
		t.Fatalf("ParseID(previous %q): %v", rest[:hexLen], err)
	}
	return blame.PreviousOrigin{
		CommitID: id,
		Path:     rest[hexLen+1:],
	}
}

func parseLinePorcelain(t *testing.T, format object.Format, raw string) []oracleBlameRange {
	t.Helper()
	if raw == "" {
		return nil
	}
	rawLines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	var out []oracleBlameRange
	idx := 0
	remainingInGroup := 0

	for idx < len(rawLines) {
		hdr := rawLines[idx]
		idx++
		fields := strings.Fields(hdr)
		if len(fields) != 3 && len(fields) != 4 {
			t.Fatalf("unexpected --line-porcelain header %q at line %d", hdr, idx)
		}
		cid, uncomm := parseOracleCommitToken(t, format, fields[0])
		orig1, err1 := strconv.Atoi(fields[1])
		final1, err2 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil {
			t.Fatalf("invalid coordinates in header %q", hdr)
		}

		groupCount := 0
		if len(fields) == 4 {
			var err3 error
			groupCount, err3 = strconv.Atoi(fields[3])
			if err3 != nil || groupCount <= 0 {
				t.Fatalf("invalid group count in header %q", hdr)
			}
		}

		var (
			origPath   string
			boundary   bool
			ignored    bool
			unblamable bool
			prev       blame.PreviousOrigin
			sawContent bool
		)
		for idx < len(rawLines) {
			line := rawLines[idx]
			idx++
			if strings.HasPrefix(line, "\t") {
				sawContent = true
				break
			}
			switch {
			case line == "boundary":
				boundary = true
			case line == "ignored":
				ignored = true
			case line == "unblamable":
				unblamable = true
			case strings.HasPrefix(line, "previous "):
				prev = parsePreviousHeader(t, format, strings.TrimPrefix(line, "previous "))
			case strings.HasPrefix(line, "filename "):
				origPath = strings.TrimPrefix(line, "filename ")
			}
		}
		if !sawContent {
			t.Fatalf("missing content line for header %q", hdr)
		}

		if len(fields) == 4 {
			if remainingInGroup != 0 {
				t.Fatalf("new group %q started with %d lines remaining in previous group", hdr, remainingInGroup)
			}
			out = append(out, oracleBlameRange{
				uncommitted: uncomm,
				commitID:    cid,
				origPath:    origPath,
				origStart:   orig1 - 1,
				finalStart:  final1 - 1,
				lineCount:   groupCount,
				boundary:    boundary,
				ignored:     ignored,
				unblamable:  unblamable,
				previous:    prev,
			})
			remainingInGroup = groupCount - 1
		} else {
			if remainingInGroup <= 0 || len(out) == 0 {
				t.Fatalf("unexpected continuation header %q outside group", hdr)
			}
			cur := out[len(out)-1]
			offset := cur.lineCount - remainingInGroup
			if cur.uncommitted != uncomm || cur.commitID != cid ||
				orig1-1 != cur.origStart+offset || final1-1 != cur.finalStart+offset ||
				cur.origPath != origPath || cur.boundary != boundary ||
				cur.ignored != ignored || cur.unblamable != unblamable {
				t.Fatalf("continuation line %q mismatched group %+v", hdr, cur)
			}
			remainingInGroup--
		}
	}
	if remainingInGroup != 0 {
		t.Fatalf("unterminated group at EOF (%d lines remaining)", remainingInGroup)
	}
	return out
}

func parseIncremental(t *testing.T, format object.Format, raw string) []oracleBlameRange {
	t.Helper()
	if raw == "" {
		return nil
	}
	rawLines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	commitBoundary := make(map[string]bool)
	var out []oracleBlameRange
	idx := 0

	for idx < len(rawLines) {
		hdr := rawLines[idx]
		idx++
		fields := strings.Fields(hdr)
		if len(fields) != 4 {
			t.Fatalf("unexpected --incremental header %q at line %d", hdr, idx)
		}
		hexTok := fields[0]
		cid, uncomm := parseOracleCommitToken(t, format, hexTok)
		orig1, err1 := strconv.Atoi(fields[1])
		final1, err2 := strconv.Atoi(fields[2])
		count, err3 := strconv.Atoi(fields[3])
		if err1 != nil || err2 != nil || err3 != nil || count <= 0 {
			t.Fatalf("invalid coordinates in incremental header %q", hdr)
		}

		var (
			origPath    string
			prev        blame.PreviousOrigin
			sawFilename bool
		)
		for idx < len(rawLines) {
			line := rawLines[idx]
			idx++
			switch {
			case line == "boundary":
				commitBoundary[hexTok] = true
			case strings.HasPrefix(line, "previous "):
				prev = parsePreviousHeader(t, format, strings.TrimPrefix(line, "previous "))
			case strings.HasPrefix(line, "filename "):
				origPath = strings.TrimPrefix(line, "filename ")
				sawFilename = true
			}
			if sawFilename {
				break
			}
		}
		if !sawFilename {
			t.Fatalf("missing filename line for incremental header %q", hdr)
		}
		out = append(out, oracleBlameRange{
			uncommitted: uncomm,
			commitID:    cid,
			origPath:    origPath,
			origStart:   orig1 - 1,
			finalStart:  final1 - 1,
			lineCount:   count,
			boundary:    commitBoundary[hexTok],
			previous:    prev,
		})
	}
	return out
}

type oracleCompareConfig struct {
	gitPreArgs  []string
	blameArgs   []string
	showRootCLI bool
}

func assertOracleBlameMatches(
	t *testing.T,
	ctx context.Context,
	h *testoracle.Harness,
	repoDir string,
	reader object.Reader,
	format object.Format,
	req blame.Request,
	cfg oracleCompareConfig,
) {
	t.Helper()

	porcelainArgs := make([]string, 0, 8+len(cfg.gitPreArgs)+len(cfg.blameArgs))
	porcelainArgs = append(porcelainArgs,
		"-c", "blame.markIgnoredLines=true",
		"-c", "blame.markUnblamableLines=true",
	)
	porcelainArgs = append(porcelainArgs, cfg.gitPreArgs...)
	porcelainArgs = append(porcelainArgs, "blame", "--line-porcelain")
	if cfg.showRootCLI {
		porcelainArgs = append(porcelainArgs, "--root")
	}
	porcelainArgs = append(porcelainArgs, cfg.blameArgs...)

	incArgs := make([]string, 0, 4+len(cfg.gitPreArgs)+len(cfg.blameArgs))
	incArgs = append(incArgs, cfg.gitPreArgs...)
	incArgs = append(incArgs, "blame", "--incremental")
	if cfg.showRootCLI {
		incArgs = append(incArgs, "--root")
	}
	incArgs = append(incArgs, cfg.blameArgs...)

	porcelainOut := string(h.Run(ctx, repoDir, porcelainArgs...))
	incOut := string(h.Run(ctx, repoDir, incArgs...))

	wantFinal := parseLinePorcelain(t, format, porcelainOut)
	wantStream := parseIncremental(t, format, incOut)

	gotRes, err := blame.Blame(ctx, reader, req)
	if err != nil {
		t.Fatalf("Blame(%v) failed: %v", cfg.blameArgs, err)
	}

	stream, err := blame.Open(ctx, reader, req)
	if err != nil {
		t.Fatalf("Open(%v) failed: %v", cfg.blameArgs, err)
	}
	var gotStream []blame.Range
	for {
		r, ok, nErr := stream.Next(ctx)
		if nErr != nil {
			_ = stream.Close()
			t.Fatalf("Stream.Next(%v) failed: %v", cfg.blameArgs, nErr)
		}
		if !ok {
			break
		}
		gotStream = append(gotStream, r)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Stream.Close(%v): %v", cfg.blameArgs, err)
	}

	checkRangeList := func(mode string, got []blame.Range, want []oracleBlameRange, checkIgnoreFlags bool) {
		if len(got) != len(want) {
			t.Fatalf("%s(%v): len(got)=%d != len(oracle)=%d\ngot=%+v\noracle=%+v",
				mode, cfg.blameArgs, len(got), len(want), got, want)
		}
		for i := range got {
			g, w := got[i], want[i]
			if !g.GroupBoundary {
				t.Fatalf("%s(%v)[%d]: GroupBoundary=false", mode, cfg.blameArgs, i)
			}
			if g.Uncommitted != w.uncommitted || g.CommitID != w.commitID {
				t.Fatalf("%s(%v)[%d] origin: got (uncommitted=%v id=%s), oracle (uncommitted=%v id=%s)",
					mode, cfg.blameArgs, i, g.Uncommitted, g.CommitID, w.uncommitted, w.commitID)
			}
			if g.OrigPath != w.origPath || g.OrigStart != w.origStart || g.FinalStart != w.finalStart || g.LineCount != w.lineCount {
				t.Fatalf("%s(%v)[%d] coords: got (%q orig=%d final=%d cnt=%d), oracle (%q orig=%d final=%d cnt=%d)",
					mode, cfg.blameArgs, i,
					g.OrigPath, g.OrigStart, g.FinalStart, g.LineCount,
					w.origPath, w.origStart, w.finalStart, w.lineCount)
			}
			if g.Previous != w.previous {
				t.Fatalf("%s(%v)[%d] previous: got %+v, oracle %+v", mode, cfg.blameArgs, i, g.Previous, w.previous)
			}
			if checkIgnoreFlags && (g.Ignored != w.ignored || g.Unblamable != w.unblamable) {
				t.Fatalf("%s(%v)[%d] ignore flags: got (ignored=%v unblamable=%v), oracle (ignored=%v unblamable=%v)",
					mode, cfg.blameArgs, i, g.Ignored, g.Unblamable, w.ignored, w.unblamable)
			}
			var expectedOracleBoundary bool
			if cfg.showRootCLI {
				expectedOracleBoundary = g.IsBoundary() && g.Boundary != blame.BoundaryShallow
			} else {
				expectedOracleBoundary = g.Root || g.IsBoundary()
			}
			if w.boundary != expectedOracleBoundary {
				t.Fatalf("%s(%v)[%d] boundary mismatch: got (Root=%v Boundary=%s), oracle boundary=%v",
					mode, cfg.blameArgs, i, g.Root, g.Boundary, w.boundary)
			}
		}
	}

	checkRangeList("Blame/--line-porcelain", gotRes.Ranges, wantFinal, true)
	checkRangeList("Open/--incremental", gotStream, wantStream, false)
}

func TestOracleBlameCoreMergesBoundariesWhitespaceAndAlgorithms(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-inputs",
		"REQ-blame-options",
		"REQ-blame-defaults",
		"REQ-blame-start-content",
		"REQ-blame-coordinates",
		"REQ-blame-exclusions",
		"REQ-blame-line-seam",
		"REQ-blame-pass",
		"REQ-blame-first-parent",
		"REQ-blame-boundaries",
		"REQ-blame-stream",
		"REQ-blame-native",
		"REQ-blame-live",
	)

	ctx := context.Background()
	h := newBlameOracleHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	// c1: root commit with 4 files (main, indent-heuristic case, incomplete final line, empty file).
	indentOld := "func first() {\n\tdoWork()\n}\n\nfunc third() {\n\tfinish()\n}\n"
	writeRepoFile(t, repoDir, "app.go", "package app\n\nfunc run() {\n\tstepOne()\n\tctxA()\n\tctxB()\n\tctxC()\n\tctxD()\n\tstepTwo()\n}\n")
	writeRepoFile(t, repoDir, "indent.go", indentOld)
	writeRepoFile(t, repoDir, "no_nl.txt", "alpha\nbeta_no_newline")
	writeRepoFile(t, repoDir, "empty.txt", "")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 1000, 1000),
		Args:     []string{"commit", "-m", "c1"},
	})
	c1Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Branch side1 & side2 for 3-parent octopus merge.
	h.Run(ctx, repoDir, "checkout", "-b", "side1", c1Hex)
	writeRepoFile(t, repoDir, "app.go", "package app\n\nfunc run() {\n\tsideOneEdit()\n\tctxA()\n\tctxB()\n\tctxC()\n\tctxD()\n\tstepTwo()\n}\n")
	h.Run(ctx, repoDir, "add", "app.go")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Bob", 1100, 1100),
		Args:     []string{"commit", "-m", "side1"},
	})

	h.Run(ctx, repoDir, "checkout", "-b", "side2", c1Hex)
	writeRepoFile(t, repoDir, "app.go", "package app\n\nfunc run() {\n\tstepOne()\n\tctxA()\n\tctxB()\n\tctxC()\n\tctxD()\n\tsideTwoEdit()\n\taddedBySideTwo()\n}\n")
	h.Run(ctx, repoDir, "add", "app.go")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Carol", 1200, 1200),
		Args:     []string{"commit", "-m", "side2"},
	})

	h.Run(ctx, repoDir, "checkout", "main")
	writeRepoFile(t, repoDir, "indent.go", "func first() {\n\tdoWork()\n}\n\nfunc second() {\n\tdoMiddle()\n}\n\nfunc third() {\n\tfinish()\n}\n")
	h.Run(ctx, repoDir, "add", "indent.go")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 1300, 1300),
		Args:     []string{"commit", "-m", "main-indent"},
	})
	cMain2Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Octopus merge main + side1 + side2.
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Dave", 1400, 1400),
		Args:     []string{"merge", "-m", "octopus", "side1", "side2"},
	})
	cOctoHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Whitespace-only re-indent + trailing incomplete line edit on top of octopus.
	writeRepoFile(t, repoDir, "app.go", "package app\n\nfunc run() {\n    sideOneEdit()\n\tctxA()\n\tctxB()\n\tctxC()\n\tctxD()\n\tsideTwoEdit()\n    addedBySideTwo()  \n\tfinalTouch()\n}\n")
	writeRepoFile(t, repoDir, "no_nl.txt", "alpha\nbeta_updated_without_nl")
	h.Run(ctx, repoDir, "add", "app.go", "no_nl.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Eve", 1500, 1500),
		Args:     []string{"commit", "-m", "top"},
	})
	cTopHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	store := loadOracleObjects(t, ctx, h, repoDir, object.SHA1)
	cTop := mustOracleCommit(t, ctx, store, object.SHA1, cTopHex)
	cOcto := mustOracleCommit(t, ctx, store, object.SHA1, cOctoHex)
	cMain2 := mustOracleCommit(t, ctx, store, object.SHA1, cMain2Hex)
	_ = c1Hex

	// Default, --root, ^exclude, --first-parent, and -w on app.go.
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: cTop, Path: "app.go", Options: blame.DefaultOptions()},
		oracleCompareConfig{blameArgs: []string{cTopHex, "--", "app.go"}},
	)
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: cTop, Path: "app.go", Options: blame.DefaultOptions()},
		oracleCompareConfig{blameArgs: []string{cTopHex, "--", "app.go"}, showRootCLI: true},
	)
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: cTop, Excludes: []object.Commit{cOcto}, Path: "app.go", Options: blame.DefaultOptions()},
		oracleCompareConfig{blameArgs: []string{"^" + cOctoHex, cTopHex, "--", "app.go"}, showRootCLI: true},
	)

	fpOpts := blame.DefaultOptions()
	fpOpts.FirstParent = true
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: cTop, Path: "app.go", Options: fpOpts},
		oracleCompareConfig{blameArgs: []string{"--first-parent", cTopHex, "--", "app.go"}},
	)

	wsOpts := blame.DefaultOptions()
	wsOpts.IgnoreWhitespace = true
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: cTop, Path: "app.go", Options: wsOpts},
		oracleCompareConfig{blameArgs: []string{"-w", cTopHex, "--", "app.go"}},
	)

	// Diff algorithms & indentHeuristic=false on indent.go.
	for _, tc := range []struct {
		name string
		alg  lines.Algorithm
	}{
		{"myers", lines.Myers()},
		{"minimal", lines.Minimal()},
		{"patience", lines.Patience()},
		{"histogram", lines.Histogram()},
	} {
		algOpts := blame.DefaultOptions()
		algOpts.Algorithm = tc.alg
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: cMain2, Path: "indent.go", Options: algOpts},
			oracleCompareConfig{blameArgs: []string{"--diff-algorithm=" + tc.name, cMain2Hex, "--", "indent.go"}},
		)
	}

	noIndentOpts := blame.DefaultOptions()
	noIndentOpts.IndentHeuristic = false
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: cMain2, Path: "indent.go", Options: noIndentOpts},
		oracleCompareConfig{
			gitPreArgs: []string{"-c", "diff.indentHeuristic=false"},
			blameArgs:  []string{cMain2Hex, "--", "indent.go"},
		},
	)

	// Incomplete final line and empty file.
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: cTop, Path: "no_nl.txt", Options: blame.DefaultOptions()},
		oracleCompareConfig{blameArgs: []string{cTopHex, "--", "no_nl.txt"}},
	)
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: cTop, Path: "empty.txt", Options: blame.DefaultOptions()},
		oracleCompareConfig{blameArgs: []string{cTopHex, "--", "empty.txt"}},
	)
}

func TestOracleBlameWholeFileRenamesAndDiffRenamesIgnored(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-renames",
		"REQ-blame-defaults",
		"REQ-blame-config",
		"REQ-blame-native",
	)

	ctx := context.Background()
	h := newBlameOracleHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	writeRepoFile(t, repoDir, "alpha_old.txt", "rename_stable_line_one_111111\nrename_stable_line_two_222222\nrename_stable_line_three_333333\n")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 1000, 1000),
		Args:     []string{"commit", "-m", "c1"},
	})

	h.Run(ctx, repoDir, "mv", "alpha_old.txt", "beta_mid.txt")
	writeRepoFile(t, repoDir, "beta_mid.txt", "rename_stable_line_one_111111\nmodified_during_rename_222222\nrename_stable_line_three_333333\n")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Bob", 2000, 2000),
		Args:     []string{"commit", "-m", "c2"},
	})

	h.Run(ctx, repoDir, "mv", "beta_mid.txt", "gamma_new.txt")
	writeRepoFile(t, repoDir, "gamma_new.txt", "rename_stable_line_one_111111\nmodified_during_rename_222222\nrename_stable_line_three_333333\nappended_at_c3\n")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Carol", 3000, 3000),
		Args:     []string{"commit", "-m", "c3"},
	})
	c3Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	store := loadOracleObjects(t, ctx, h, repoDir, object.SHA1)
	c3 := mustOracleCommit(t, ctx, store, object.SHA1, c3Hex)

	// Default FollowRenames=true matches both default git blame AND git -c diff.renames=false blame!
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: c3, Path: "gamma_new.txt", Options: blame.DefaultOptions()},
		oracleCompareConfig{blameArgs: []string{c3Hex, "--", "gamma_new.txt"}},
	)
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: c3, Path: "gamma_new.txt", Options: blame.DefaultOptions()},
		oracleCompareConfig{
			gitPreArgs: []string{"-c", "diff.renames=false"},
			blameArgs:  []string{c3Hex, "--", "gamma_new.txt"},
		},
	)

	// FollowRenames=false matches --no-follow.
	noFollowOpts := blame.DefaultOptions()
	noFollowOpts.FollowRenames = false
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: c3, Path: "gamma_new.txt", Options: noFollowOpts},
		oracleCompareConfig{blameArgs: []string{"--no-follow", c3Hex, "--", "gamma_new.txt"}},
	)
}

func TestOracleBlameMovesAndCopyScopes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-move-score",
		"REQ-blame-copy-strength",
		"REQ-blame-copy-score",
		"REQ-blame-pass",
		"REQ-blame-native",
	)

	ctx := context.Background()
	h := newBlameOracleHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	movedBlock := "MovedAlphaNumericBlockWithTwentyFiveChars12\n"
	tieLine := "DuplicateCandidateBlockWithThirtyChars1234\n"
	untouchedCopy := "UntouchedLibraryHelperWithOverFortyFiveAlnumChars123456\n"
	modifiedCopy := "ModifiedSourceHelperWithOverFortyFiveAlnumChars1234567\n"

	writeRepoFile(t, repoDir, "mover.txt", tieLine+"separator_one\n"+tieLine+"separator_two\n"+movedBlock+"anchor_bottom\n")
	writeRepoFile(t, repoDir, "untouched.txt", untouchedCopy)
	writeRepoFile(t, repoDir, "modsrc.txt", modifiedCopy+"keep_modsrc_tail\n")
	writeRepoFile(t, repoDir, "existing.txt", "existing_header\n")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 1000, 1000),
		Args:     []string{"commit", "-m", "c1"},
	})

	// c2: moves movedBlock + tieLine inside mover.txt, modifies modsrc.txt,
	// creates created.txt copying from untouched.txt + modsrc.txt, and appends untouchedCopy to existing.txt.
	writeRepoFile(t, repoDir, "mover.txt", movedBlock+"anchor_bottom\n"+tieLine)
	writeRepoFile(t, repoDir, "modsrc.txt", "replaced_head\nkeep_modsrc_tail\n")
	writeRepoFile(t, repoDir, "created.txt", "// created\n"+modifiedCopy+untouchedCopy)
	writeRepoFile(t, repoDir, "existing.txt", "existing_header\n"+untouchedCopy)
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Bob", 2000, 2000),
		Args:     []string{"commit", "-m", "c2"},
	})
	c2Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	store := loadOracleObjects(t, ctx, h, repoDir, object.SHA1)
	c2 := mustOracleCommit(t, ctx, store, object.SHA1, c2Hex)

	// -M default, -M15, -M80 on mover.txt (including equal-score tie selection).
	for _, score := range []int{0, 15, 80} {
		opts := blame.DefaultOptions()
		opts.DetectMoves = true
		flag := "-M"
		if score > 0 {
			opts.MoveScore = score
			flag = fmt.Sprintf("-M%d", score)
		}
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: c2, Path: "mover.txt", Options: opts},
			oracleCompareConfig{blameArgs: []string{flag, c2Hex, "--", "mover.txt"}},
		)
	}

	// -C, -C -C, -C -C -C, and -C25 across created.txt and existing.txt.
	for _, path := range []string{"created.txt", "existing.txt"} {
		optsC1 := blame.DefaultOptions()
		optsC1.CopyScope = blame.CopyModified
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: c2, Path: path, Options: optsC1},
			oracleCompareConfig{blameArgs: []string{"-C", c2Hex, "--", path}},
		)

		optsC1Custom := blame.DefaultOptions()
		optsC1Custom.CopyScope = blame.CopyModified
		optsC1Custom.CopyScore = 25
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: c2, Path: path, Options: optsC1Custom},
			oracleCompareConfig{blameArgs: []string{"-C25", c2Hex, "--", path}},
		)

		optsC2 := blame.DefaultOptions()
		optsC2.CopyScope = blame.CopyCreatedOrModified
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: c2, Path: path, Options: optsC2},
			oracleCompareConfig{blameArgs: []string{"-C", "-C", c2Hex, "--", path}},
		)

		optsC3 := blame.DefaultOptions()
		optsC3.CopyScope = blame.CopyAllFiles
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: c2, Path: path, Options: optsC3},
			oracleCompareConfig{blameArgs: []string{"-C", "-C", "-C", c2Hex, "--", path}},
		)
	}
}

func TestOracleBlameLineRangeSelectors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-ranges",
		"REQ-blame-selection-union",
		"REQ-blame-coordinates",
		"REQ-blame-native",
	)

	ctx := context.Background()
	h := newBlameOracleHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	src1 := strings.Join([]string{
		"// top comment",
		"int alphaFunc(int x) {",
		"    int marker = x + 1;",
		"    return marker;",
		"}",
		"int betaFunc(int y) {",
		"    int marker = y * 2;",
		"    return marker;",
		"}",
		"int gammaFunc(void) {",
		"    return 0;",
		"}",
	}, "\n") + "\n"
	writeRepoFile(t, repoDir, "funcs.txt", src1)
	blankFuncs1 := "// top comment\n\nint alphaFunc(int x) {\n    return x;\n}\nint betaFunc(void) {\n    return 2;\n}\n"
	writeRepoFile(t, repoDir, "blank_funcs.txt", blankFuncs1)
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 1000, 1000),
		Args:     []string{"commit", "-m", "c1"},
	})

	src2 := strings.Replace(src1, "int marker = y * 2;", "int marker = y * 4;", 1)
	writeRepoFile(t, repoDir, "funcs.txt", src2)
	writeRepoFile(t, repoDir, "blank_funcs.txt", strings.Replace(blankFuncs1, "return x;", "return x + 1;", 1))
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Bob", 2000, 2000),
		Args:     []string{"commit", "-m", "c2"},
	})
	c2Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	store := loadOracleObjects(t, ctx, h, repoDir, object.SHA1)
	c2 := mustOracleCommit(t, ctx, store, object.SHA1, c2Hex)
	comp := posixRegexCompiler()

	selectorSets := [][]string{
		{"2,5"},
		{",4"},
		{"9,"},
		{"3,+3"},
		{"6,-3"},
		{"/marker/,+2"},
		{"/marker/,+1", "/marker/,+2"},
		{"/betaFunc/,+2", "^/alphaFunc/,+2"},
		{":betaFunc"},
		{":betaFunc", "^:alphaFunc"},
		{"2,6", "4,9"}, // overlapping union
	}

	for _, rawSpecs := range selectorSets {
		opts := blame.DefaultOptions()
		opts.RegexCompiler = comp
		var cliArgs []string
		for _, raw := range rawSpecs {
			parsed, err := blame.ParseRangeSpec(raw)
			if err != nil {
				t.Fatalf("ParseRangeSpec(%q): %v", raw, err)
			}
			opts.Ranges = append(opts.Ranges, parsed)
			cliArgs = append(cliArgs, "-L", raw)
		}
		cliArgs = append(cliArgs, c2Hex, "--", "funcs.txt")
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: c2, Path: "funcs.txt", Options: opts},
			oracleCompareConfig{blameArgs: cliArgs},
		)
	}

	// Leading-newline function selector (-L 1,1 -L ":\nint alphaFunc") matching across a preceding blank line.
	leadOpts := blame.DefaultOptions()
	leadOpts.RegexCompiler = comp
	for _, raw := range []string{"1,1", ":\nint alphaFunc"} {
		parsed, err := blame.ParseRangeSpec(raw)
		if err != nil {
			t.Fatalf("ParseRangeSpec(%q): %v", raw, err)
		}
		leadOpts.Ranges = append(leadOpts.Ranges, parsed)
	}
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: c2, Path: "blank_funcs.txt", Options: leadOpts},
		oracleCompareConfig{blameArgs: []string{"-L", "1,1", "-L", ":\nint alphaFunc", c2Hex, "--", "blank_funcs.txt"}},
	)
}

func TestOracleBlameIgnoreRevsAndFiles(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-ignore",
		"REQ-blame-ignore-files",
		"REQ-blame-native",
	)

	ctx := context.Background()
	h := newBlameOracleHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	writeRepoFile(t, repoDir, "file.txt", "line1\n")
	h.Run(ctx, repoDir, "add", "file.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 1000, 1000),
		Args:     []string{"commit", "-m", "A"},
	})

	writeRepoFile(t, repoDir, "file.txt", "line1\nline2\n")
	h.Run(ctx, repoDir, "add", "file.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Bob", 2000, 2000),
		Args:     []string{"commit", "-m", "B"},
	})

	// X reformats lines 1-2; annotated tag XT points to X.
	writeRepoFile(t, repoDir, "file.txt", "line-one\nline-two\n")
	h.Run(ctx, repoDir, "add", "file.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Carol", 3000, 3000),
		Args:     []string{"commit", "-m", "X"},
	})
	xHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
	xTreeHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD^{tree}")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Tagger", 3050, 3050),
		Args:     []string{"tag", "-a", "-m", "annotated X", "XT", xHex},
	})
	xtHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "XT")

	// Y modifies lines 1-2 and adds unblamable lines y3, y4.
	writeRepoFile(t, repoDir, "file.txt", "line-one-change\nline-two-changed\ny3\ny4\n")
	h.Run(ctx, repoDir, "add", "file.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Dave", 4000, 4000),
		Args:     []string{"commit", "-m", "Y"},
	})
	yHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Z touches lines 1-2 on top of Y, plus merge commit M on a separate file.
	writeRepoFile(t, repoDir, "file.txt", "line-one-Z\nline-two-Z\ny3\ny4\n")
	writeRepoFile(t, repoDir, "merge.txt", "M1\nM2\nM3\n")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Eve", 5000, 5000),
		Args:     []string{"commit", "-m", "Z"},
	})
	zHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	h.Run(ctx, repoDir, "checkout", "-b", "m-side", zHex)
	writeRepoFile(t, repoDir, "merge.txt", "M1\nM2\nSIDE_THREE\n")
	h.Run(ctx, repoDir, "add", "merge.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Frank", 5100, 5100),
		Args:     []string{"commit", "-m", "m-side"},
	})

	h.Run(ctx, repoDir, "checkout", "main")
	writeRepoFile(t, repoDir, "merge.txt", "MAIN_ONE\nM2\nM3\n")
	h.Run(ctx, repoDir, "add", "merge.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Grace", 5200, 5200),
		Args:     []string{"commit", "-m", "m-main"},
	})
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Heidi", 5300, 5300),
		Args:     []string{"merge", "-m", "M", "m-side"},
	})
	mHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Write skip-list file containing comment, tree OID (skipped!), annotated tag XT, and Y.
	skipFileContent := fmt.Sprintf("# skip list\n%s # tree oid skipped\n%s\n%s\n", xTreeHex, xtHex, yHex)
	skipFilePath := filepath.Join(t.TempDir(), "ignore.revs")
	if err := os.WriteFile(skipFilePath, []byte(skipFileContent), 0o644); err != nil {
		t.Fatal(err)
	}

	store := loadOracleObjects(t, ctx, h, repoDir, object.SHA1)
	cZ := mustOracleCommit(t, ctx, store, object.SHA1, zHex)
	cM := mustOracleCommit(t, ctx, store, object.SHA1, mHex)

	parsedSkipIDs, err := blame.ParseIgnoreRevs(ctx, store, object.SHA1, []byte(skipFileContent))
	if err != nil {
		t.Fatalf("ParseIgnoreRevs failed: %v", err)
	}

	optsSkipFile := blame.DefaultOptions()
	optsSkipFile.IgnoreRevs = parsedSkipIDs
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: cZ, Path: "file.txt", Options: optsSkipFile},
		oracleCompareConfig{blameArgs: []string{"--ignore-revs-file", skipFilePath, zHex, "--", "file.txt"}},
	)

	// Also ignore Z explicitly on top of skip-list file.
	optsAllIgnored := blame.DefaultOptions()
	optsAllIgnored.IgnoreRevs = append(append([]object.ID(nil), parsedSkipIDs...), cZ.ID())
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: cZ, Path: "file.txt", Options: optsAllIgnored},
		oracleCompareConfig{blameArgs: []string{"--ignore-revs-file", skipFilePath, "--ignore-rev", zHex, zHex, "--", "file.txt"}},
	)

	// Ignored merge M.
	optsIgnoreMerge := blame.DefaultOptions()
	optsIgnoreMerge.IgnoreRevs = []object.ID{cM.ID()}
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: cM, Path: "merge.txt", Options: optsIgnoreMerge},
		oracleCompareConfig{blameArgs: []string{"--ignore-rev", mHex, mHex, "--", "merge.txt"}},
	)
}

func TestOracleBlameReverseAndFirstParent(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-reverse",
		"REQ-blame-first-parent",
		"REQ-blame-since",
		"REQ-blame-boundaries",
		"REQ-blame-renames",
		"REQ-blame-native",
	)

	ctx := context.Background()
	h := newBlameOracleHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	// Topic-branch DAG + forward rename:
	writeRepoFile(t, repoDir, "topic.txt", "line0_survives\nline1_changes_in_b2\n")
	writeRepoFile(t, repoDir, "ren_old.txt", "forward_rename_anchor_line_one\nforward_rename_anchor_line_two\n")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 1700001000, 1700001000),
		Args:     []string{"commit", "-m", "A0"},
	})
	a0Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	writeRepoFile(t, repoDir, "other.txt", "a1\n")
	h.Run(ctx, repoDir, "mv", "ren_old.txt", "ren_new.txt")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 1700001100, 1700001100),
		Args:     []string{"commit", "-m", "A1"},
	})
	a1Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	h.Run(ctx, repoDir, "checkout", "-b", "topic-b", a0Hex)
	writeRepoFile(t, repoDir, "topic.txt", "line0_survives\nline1_modified_by_b\n")
	h.Run(ctx, repoDir, "add", "topic.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Bob", 1700001200, 1700001200),
		Args:     []string{"commit", "-m", "B1"},
	})

	h.Run(ctx, repoDir, "checkout", "main")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Carol", 1700001300, 1700001300),
		Args:     []string{"merge", "-m", "A2", "topic-b"},
	})

	writeRepoFile(t, repoDir, "ren_new.txt", "forward_rename_anchor_line_one\nmodified_after_forward_rename\n")
	h.Run(ctx, repoDir, "add", "ren_new.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Dave", 1700001400, 1700001400),
		Args:     []string{"commit", "-m", "A3"},
	})
	a3Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	store := loadOracleObjects(t, ctx, h, repoDir, object.SHA1)
	cA0 := mustOracleCommit(t, ctx, store, object.SHA1, a0Hex)
	cA1 := mustOracleCommit(t, ctx, store, object.SHA1, a1Hex)
	cA3 := mustOracleCommit(t, ctx, store, object.SHA1, a3Hex)

	// 1. --reverse A0..A3 and --reverse A1..A3 (non-root Start settling line1 at A1 with BoundaryExcluded
	// and line0 surviving to A3 with BoundaryNone), both without and with --root!
	for _, showRoot := range []bool{false, true} {
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: cA0, ReverseEnd: cA3, Path: "topic.txt", Options: blame.DefaultOptions()},
			oracleCompareConfig{blameArgs: []string{"--reverse", a0Hex + ".." + a3Hex, "--", "topic.txt"}, showRootCLI: showRoot},
		)
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: cA0, ReverseEnd: cA3, Path: "ren_old.txt", Options: blame.DefaultOptions()},
			oracleCompareConfig{blameArgs: []string{"--reverse", a0Hex + ".." + a3Hex, "--", "ren_old.txt"}, showRootCLI: showRoot},
		)
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: cA1, ReverseEnd: cA3, Path: "topic.txt", Options: blame.DefaultOptions()},
			oracleCompareConfig{blameArgs: []string{"--reverse", a1Hex + ".." + a3Hex, "--", "topic.txt"}, showRootCLI: showRoot},
		)

		fpOpts := blame.DefaultOptions()
		fpOpts.FirstParent = true
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: cA0, ReverseEnd: cA3, Path: "topic.txt", Options: fpOpts},
			oracleCompareConfig{blameArgs: []string{"--reverse", "--first-parent", a0Hex + ".." + a3Hex, "--", "topic.txt"}, showRootCLI: showRoot},
		)
	}

	// Verify structured Boundary values on A1..A3 explicitly:
	// line0 survives to A3 (BoundaryNone), line1 settles at non-root Start A1 (BoundaryExcluded, Root=false).
	resA1ToA3, err := blame.Blame(ctx, store, blame.Request{
		Start: cA1, ReverseEnd: cA3, Path: "topic.txt", Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(reverse A1..A3) failed: %v", err)
	}
	if len(resA1ToA3.Ranges) != 2 ||
		resA1ToA3.Ranges[0].CommitID != cA3.ID() || resA1ToA3.Ranges[0].Boundary != blame.BoundaryNone ||
		resA1ToA3.Ranges[1].CommitID != cA1.ID() || resA1ToA3.Ranges[1].Boundary != blame.BoundaryExcluded || resA1ToA3.Ranges[1].Root {
		t.Fatalf("unexpected structured boundaries on A1..A3: %+v", resA1ToA3.Ranges)
	}

	// 2. --reverse --since=@1700001250 WITHOUT --first-parent vs WITH --first-parent on A0..A3:
	// - Without --first-parent: A1 (1700001100) and B1 (1700001200) are pruned (< 1700001250), so A0 has no children and settles at A0 (BoundaryExcluded).
	// - With --first-parent: walks A0 -> A1 -> A2 -> A3; line1 settles at A1 (1700001100 < 1700001250 -> BoundarySince, boundary=true even with --root)
	//   while line0 survives to A3 (1700001400 >= 1700001250 -> BoundaryNone, boundary=false)!
	sinceOpts := blame.DefaultOptions()
	sinceOpts.Since = opt.Of(int64(1700001250))
	for _, showRoot := range []bool{false, true} {
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: cA0, ReverseEnd: cA3, Path: "topic.txt", Options: sinceOpts},
			oracleCompareConfig{blameArgs: []string{"--reverse", "--since=@1700001250", a0Hex + ".." + a3Hex, "--", "topic.txt"}, showRootCLI: showRoot},
		)

		sinceFPOpts := sinceOpts
		sinceFPOpts.FirstParent = true
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: cA0, ReverseEnd: cA3, Path: "topic.txt", Options: sinceFPOpts},
			oracleCompareConfig{blameArgs: []string{"--reverse", "--first-parent", "--since=@1700001250", a0Hex + ".." + a3Hex, "--", "topic.txt"}, showRootCLI: showRoot},
		)
	}
	sinceFPOpts := sinceOpts
	sinceFPOpts.FirstParent = true
	resSinceFP, err := blame.Blame(ctx, store, blame.Request{
		Start: cA0, ReverseEnd: cA3, Path: "topic.txt", Options: sinceFPOpts,
	})
	if err != nil {
		t.Fatalf("Blame(reverse --first-parent --since=@1700001250) failed: %v", err)
	}
	if len(resSinceFP.Ranges) != 2 ||
		resSinceFP.Ranges[0].CommitID != cA3.ID() || resSinceFP.Ranges[0].Boundary != blame.BoundaryNone ||
		resSinceFP.Ranges[1].CommitID != cA1.ID() || resSinceFP.Ranges[1].Boundary != blame.BoundarySince {
		t.Fatalf("expected BoundaryNone on A3 and BoundarySince on A1, got %+v", resSinceFP.Ranges)
	}

	// 3. --reverse HEAD (Start == ReverseEnd, FirstParent: false -> BoundaryExcluded on A3)
	// vs --reverse --first-parent A3..A3 (rejected by both native Git and blame.Blame).
	for _, showRoot := range []bool{false, true} {
		assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
			blame.Request{Start: cA3, ReverseEnd: cA3, Path: "topic.txt", Options: blame.DefaultOptions()},
			oracleCompareConfig{blameArgs: []string{"--reverse", "HEAD", "--", "topic.txt"}, showRootCLI: showRoot},
		)
	}
	if _, _, cliErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repoDir,
		Args: []string{"blame", "--reverse", "--first-parent", a3Hex + ".." + a3Hex, "--", "topic.txt"},
	}); cliErr == nil {
		t.Fatal("expected native Git to reject --reverse --first-parent A..A")
	}
	fpOpts := blame.DefaultOptions()
	fpOpts.FirstParent = true
	if _, err := blame.Blame(ctx, store, blame.Request{
		Start: cA3, ReverseEnd: cA3, Path: "topic.txt", Options: fpOpts,
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for Start==ReverseEnd with FirstParent=true, got %v", err)
	}
}

func TestOracleBlameSinceParentOverridesContentsShallowAndSHA256(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-since",
		"REQ-blame-revision-list",
		"REQ-blame-exclusions",
		"REQ-blame-boundaries",
		"REQ-blame-inputs",
		"REQ-blame-native",
	)

	ctx := context.Background()
	h := newBlameOracleHarness(t)
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	writeRepoFile(t, repoDir, "hist.txt", "c1_line\nc2_target\nc3_target\n")
	h.Run(ctx, repoDir, "add", "hist.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 1700001000, 1700001000),
		Args:     []string{"commit", "-m", "c1"},
	})
	c1Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	writeRepoFile(t, repoDir, "hist.txt", "c1_line\nc2_updated\nc3_target\n")
	h.Run(ctx, repoDir, "add", "hist.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Bob", 1700002000, 1700002000),
		Args:     []string{"commit", "-m", "c2"},
	})
	c2Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	writeRepoFile(t, repoDir, "hist.txt", "c1_line\nc2_updated\nc3_updated\n")
	h.Run(ctx, repoDir, "add", "hist.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Carol", 1700003000, 1700003000),
		Args:     []string{"commit", "-m", "c3"},
	})
	c3Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	store := loadOracleObjects(t, ctx, h, repoDir, object.SHA1)
	c3 := mustOracleCommit(t, ctx, store, object.SHA1, c3Hex)
	_ = c2Hex

	// 1. --since=@1700002500 cutoff stops at c2 (timestamp 1700002000 < 1700002500).
	sinceOpts := blame.DefaultOptions()
	sinceOpts.Since = opt.Of(int64(1700002500))
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{Start: c3, Path: "hist.txt", Options: sinceOpts},
		oracleCompareConfig{blameArgs: []string{"--since=@1700002500", c3Hex, "--", "hist.txt"}},
	)

	// 2. -S <revs-file> parent overrides (override c3's parent directly to c1).
	revsData := []byte(c3Hex + " " + c1Hex + "\n" + c1Hex + "\n")
	revsPath := filepath.Join(tmp, "revs.graft")
	if err := os.WriteFile(revsPath, revsData, 0o644); err != nil {
		t.Fatal(err)
	}
	overrides, err := blame.ParseParentOverrides(revsData, object.SHA1)
	if err != nil {
		t.Fatalf("ParseParentOverrides: %v", err)
	}
	assertOracleBlameMatches(t, ctx, h, repoDir, shallow.WithParentOverrides(store, overrides), object.SHA1,
		blame.Request{Start: c3, Path: "hist.txt", Options: blame.DefaultOptions()},
		oracleCompareConfig{blameArgs: []string{"-S", revsPath, c3Hex, "--", "hist.txt"}},
	)

	// 3. --contents <file> synthetic uncommitted origin.
	contentsBytes := []byte("c1_line\nuncommitted_edit\nc3_updated\n")
	contentsPath := filepath.Join(tmp, "contents.txt")
	if err := os.WriteFile(contentsPath, contentsBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	assertOracleBlameMatches(t, ctx, h, repoDir, store, object.SHA1,
		blame.Request{
			Start:       c3,
			Path:        "hist.txt",
			Uncommitted: &blame.UncommittedContent{Bytes: contentsBytes},
			Options:     blame.DefaultOptions(),
		},
		oracleCompareConfig{blameArgs: []string{"--contents", contentsPath, c3Hex, "--", "hist.txt"}},
	)

	// 4. Shallow clone (--depth=2) boundary.
	shallowDir := filepath.Join(tmp, "shallow")
	h.Run(ctx, "", "-c", "protocol.file.allow=always", "clone", "--depth=2", "file://"+repoDir, shallowDir)
	shallowStore := loadOracleObjects(t, ctx, h, shallowDir, object.SHA1)
	shallowBytes, err := os.ReadFile(filepath.Join(shallowDir, ".git", "shallow"))
	if err != nil {
		t.Fatalf("read .git/shallow: %v", err)
	}
	shallowIDs, err := shallow.ParseFile(object.SHA1, shallowBytes, ".git/shallow")
	if err != nil {
		t.Fatalf("ParseShallowFile: %v", err)
	}
	shallowReader := shallow.WithBoundaries(shallowStore, shallowIDs)
	c3Shallow := mustOracleCommit(t, ctx, shallowReader, object.SHA1, c3Hex)
	assertOracleBlameMatches(t, ctx, h, shallowDir, shallowReader, object.SHA1,
		blame.Request{Start: c3Shallow, Path: "hist.txt", Options: blame.DefaultOptions()},
		oracleCompareConfig{blameArgs: []string{c3Hex, "--", "hist.txt"}},
	)

	// 5. SHA-256 repository attribution and streaming.
	sha256Dir := filepath.Join(tmp, "repo256")
	h.Run(ctx, "", "init", "--object-format=sha256", "-b", "main", sha256Dir)
	writeRepoFile(t, sha256Dir, "sha256.txt", "first256\nsecond256\n")
	h.Run(ctx, sha256Dir, "add", "sha256.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      sha256Dir,
		Identity: oracleIdent("Alice", 1000, 1000),
		Args:     []string{"commit", "-m", "s1"},
	})
	writeRepoFile(t, sha256Dir, "sha256.txt", "first256\nchanged256\nthird256\n")
	h.Run(ctx, sha256Dir, "add", "sha256.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      sha256Dir,
		Identity: oracleIdent("Bob", 2000, 2000),
		Args:     []string{"commit", "-m", "s2"},
	})
	s2Hex := h.RunTrimmed(ctx, sha256Dir, "rev-parse", "HEAD")

	store256 := loadOracleObjects(t, ctx, h, sha256Dir, object.SHA256)
	cS2 := mustOracleCommit(t, ctx, store256, object.SHA256, s2Hex)
	assertOracleBlameMatches(t, ctx, h, sha256Dir, store256, object.SHA256,
		blame.Request{Start: cS2, Path: "sha256.txt", Options: blame.DefaultOptions()},
		oracleCompareConfig{blameArgs: []string{s2Hex, "--", "sha256.txt"}},
	)
}
