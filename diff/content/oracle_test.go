//go:build gitgo_oracle

package content_test

import (
	"bytes"
	"context"
	"fmt"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func writeOracleFile(t *testing.T, repo, rel string, content []byte, mode os.FileMode) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(full, mode); err != nil {
		t.Fatal(err)
	}
}

func removeOracleFile(t *testing.T, repo, rel string) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.Remove(full); err != nil {
		t.Fatal(err)
	}
}

func TestStatAndDirstatOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-numstat",
		"REQ-patch-stat-data",
		"REQ-patch-stat-native",
		"REQ-patch-stat-entries",
		"REQ-patch-dirstat-params",
		"REQ-patch-dirstat-damage",
		"REQ-patch-live",
		"REQ-patch-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repo := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, filepath.Dir(repo), "init", repo)
	h.Run(ctx, repo, "config", "user.name", "Oracle Tester")
	h.Run(ctx, repo, "config", "user.email", "oracle@example.com")

	// Prepare Commit 1 files.
	textOld := []byte("alpha one\nbeta two\ngamma three\ndelta four\n")
	noNLOld := []byte("line1\nno-newline-old")
	binSmallOld := []byte{0x00, 0x01, 0x02, 0x03, 0x04}
	binLargeOld := bytes.Repeat([]byte("0123456789abcdef\x00"), 120)
	renSrcData := []byte(strings.Repeat("shared rename line content\n", 15) + "old tail\n")

	writeOracleFile(t, repo, "dir/text.txt", textOld, 0o644)
	writeOracleFile(t, repo, "dir/nonl.txt", noNLOld, 0o644)
	writeOracleFile(t, repo, "bin/small.bin", binSmallOld, 0o644)
	writeOracleFile(t, repo, "bin/large.bin", binLargeOld, 0o644)
	writeOracleFile(t, repo, "move/old_name.txt", renSrcData, 0o644)
	writeOracleFile(t, repo, "gone.txt", []byte("deleted file\n"), 0o644)

	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "c1")
	c1Hex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

	// Prepare Commit 2 files.
	textNew := []byte("alpha one\nbeta changed\ngamma three\ndelta four\nepsilon five   \n")
	noNLNew := []byte("line1\nno-newline-new")
	binSmallNew := []byte{0x00, 0x01, 0x02, 0x99, 0x88, 0x77}
	binLargeNew := bytes.Clone(binLargeOld)
	copy(binLargeNew[500:], []byte("patched-binary-delta-window\x00"))
	renDstData := []byte(strings.Repeat("shared rename line content\n", 15) + "new tail\n")
	longName := "dir/very_long_file_name_to_force_truncation.txt"
	longData := []byte("added line\n")

	writeOracleFile(t, repo, "dir/text.txt", textNew, 0o755)
	writeOracleFile(t, repo, "dir/nonl.txt", noNLNew, 0o644)
	writeOracleFile(t, repo, "bin/small.bin", binSmallNew, 0o644)
	writeOracleFile(t, repo, "bin/large.bin", binLargeNew, 0o644)
	removeOracleFile(t, repo, "move/old_name.txt")
	writeOracleFile(t, repo, "move/new_name.txt", renDstData, 0o644)
	removeOracleFile(t, repo, "gone.txt")
	writeOracleFile(t, repo, longName, longData, 0o644)

	h.Run(ctx, repo, "add", "-A")
	h.Run(ctx, repo, "commit", "-m", "c2")
	c2Hex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

	// Construct matching in-memory trees and object reader.
	eTextOld, bTextOld := makeBlobEntry("text.txt", object.ModeRegular, textOld)
	eNoNLOld, bNoNLOld := makeBlobEntry("nonl.txt", object.ModeRegular, noNLOld)
	dirTree1 := newTestTree(object.SHA1, eNoNLOld, eTextOld)

	eSmallOld, bSmallOld := makeBlobEntry("small.bin", object.ModeRegular, binSmallOld)
	eLargeOld, bLargeOld := makeBlobEntry("large.bin", object.ModeRegular, binLargeOld)
	binTree1 := newTestTree(object.SHA1, eLargeOld, eSmallOld)

	eMoveOld, bMoveOld := makeBlobEntry("old_name.txt", object.ModeRegular, renSrcData)
	moveTree1 := newTestTree(object.SHA1, eMoveOld)

	eGoneOld, bGoneOld := makeBlobEntry("gone.txt", object.ModeRegular, []byte("deleted file\n"))

	tree1 := newTestTree(
		object.SHA1,
		makeDirTreeEntry("bin", binTree1),
		makeDirTreeEntry("dir", dirTree1),
		eGoneOld,
		makeDirTreeEntry("move", moveTree1),
	)

	eTextNew, bTextNew := makeBlobEntry("text.txt", object.ModeExecutable, textNew)
	eNoNLNew, bNoNLNew := makeBlobEntry("nonl.txt", object.ModeRegular, noNLNew)
	eLongNew, bLongNew := makeBlobEntry("very_long_file_name_to_force_truncation.txt", object.ModeRegular, longData)
	dirTree2 := newTestTree(object.SHA1, eNoNLNew, eTextNew, eLongNew)

	eSmallNew, bSmallNew := makeBlobEntry("small.bin", object.ModeRegular, binSmallNew)
	eLargeNew, bLargeNew := makeBlobEntry("large.bin", object.ModeRegular, binLargeNew)
	binTree2 := newTestTree(object.SHA1, eLargeNew, eSmallNew)

	eMoveNew, bMoveNew := makeBlobEntry("new_name.txt", object.ModeRegular, renDstData)
	moveTree2 := newTestTree(object.SHA1, eMoveNew)

	tree2 := newTestTree(
		object.SHA1,
		makeDirTreeEntry("bin", binTree2),
		makeDirTreeEntry("dir", dirTree2),
		makeDirTreeEntry("move", moveTree2),
	)

	store := newTestObjectReader(
		object.SHA1,
		bTextOld, bNoNLOld, bSmallOld, bLargeOld, bMoveOld, bGoneOld,
		bTextNew, bNoNLNew, bLongNew, bSmallNew, bLargeNew, bMoveNew,
	)

	rawDiffs, err := diff.Trees(ctx, tree1, tree2, diff.DefaultTreeWalkOptions())
	if err != nil {
		t.Fatalf("tree.Trees: %v", err)
	}
	detOpts := diff.DefaultDetectionOptions()
	gitDet := diff.DefaultGitDetectionOptions()
	gitDet.Mode = diff.DetectRenames
	detOpts.Policy = diff.GitDetectionPolicy(gitDet)
	detOpts.Content = diff.ReaderContentSource(store)
	detRes, err := diff.Detect(ctx, rawDiffs, detOpts)
	if err != nil {
		t.Fatalf("detect.Detect: %v", err)
	}
	detected := detRes.Differences

	// 1. Structured ComputeStat verification against `git diff -M --numstat -z c1 c2`
	statOpts := content.DefaultStatOptions()
	statOpts.Source = diff.ReaderContentSource(store)
	statSummary, err := content.ComputeStat(ctx, detected, statOpts)
	if err != nil {
		t.Fatalf("ComputeStat: %v", err)
	}

	oracleNumstatZ := string(h.Run(ctx, repo, "diff", "--no-color", "-M", "--numstat", "-z", c1Hex, c2Hex))
	type numstatRecord struct {
		isBinary  bool
		added     uint64
		deleted   uint64
		isRenamed bool
		oldPath   string
		newPath   string
	}
	var wantNumstat []numstatRecord
	var wantInsertions, wantDeletions uint64
	rem := oracleNumstatZ
	for rem != "" {
		t1 := strings.IndexByte(rem, '\t')
		if t1 < 0 {
			t.Fatalf("malformed --numstat -z output: %q", oracleNumstatZ)
		}
		addStr := rem[:t1]
		rem = rem[t1+1:]
		t2 := strings.IndexByte(rem, '\t')
		if t2 < 0 {
			t.Fatalf("malformed --numstat -z output: %q", oracleNumstatZ)
		}
		delStr := rem[:t2]
		rem = rem[t2+1:]
		nul1 := strings.IndexByte(rem, 0)
		if nul1 < 0 {
			t.Fatalf("malformed --numstat -z output: %q", oracleNumstatZ)
		}
		firstPath := rem[:nul1]
		rem = rem[nul1+1:]

		var rec numstatRecord
		if firstPath == "" {
			nul2 := strings.IndexByte(rem, 0)
			if nul2 < 0 {
				t.Fatalf("malformed --numstat -z rename oldPath: %q", oracleNumstatZ)
			}
			rec.oldPath = rem[:nul2]
			rem = rem[nul2+1:]
			nul3 := strings.IndexByte(rem, 0)
			if nul3 < 0 {
				t.Fatalf("malformed --numstat -z rename newPath: %q", oracleNumstatZ)
			}
			rec.newPath = rem[:nul3]
			rem = rem[nul3+1:]
			rec.isRenamed = true
		} else {
			rec.oldPath = firstPath
			rec.newPath = firstPath
		}

		if addStr == "-" && delStr == "-" {
			rec.isBinary = true
		} else {
			addVal, err := strconv.ParseUint(addStr, 10, 64)
			if err != nil {
				t.Fatalf("parse added %q: %v", addStr, err)
			}
			delVal, err := strconv.ParseUint(delStr, 10, 64)
			if err != nil {
				t.Fatalf("parse deleted %q: %v", delStr, err)
			}
			rec.added = addVal
			rec.deleted = delVal
			wantInsertions += addVal
			wantDeletions += delVal
		}
		wantNumstat = append(wantNumstat, rec)
	}

	if len(statSummary.Entries) != len(wantNumstat) {
		t.Fatalf("ComputeStat entries len = %d, want %d", len(statSummary.Entries), len(wantNumstat))
	}
	if statSummary.FilesChanged != len(wantNumstat) ||
		statSummary.Insertions != wantInsertions ||
		statSummary.Deletions != wantDeletions {
		t.Fatalf("ComputeStat totals = (%d files, +%d, -%d), want (%d files, +%d, -%d)",
			statSummary.FilesChanged, statSummary.Insertions, statSummary.Deletions,
			len(wantNumstat), wantInsertions, wantDeletions)
	}
	for i, want := range wantNumstat {
		got := statSummary.Entries[i]
		if got.IsBinary != want.isBinary ||
			got.IsRenamed != want.isRenamed ||
			got.OldPath != want.oldPath ||
			got.NewPath != want.newPath {
			t.Fatalf("ComputeStat entry[%d] = %+v, want %+v", i, got, want)
		}
		if !want.isBinary && (got.Added != want.added || got.Deleted != want.deleted) {
			t.Fatalf("ComputeStat text entry[%d] counts = (+%d, -%d), want (+%d, -%d)",
				i, got.Added, got.Deleted, want.added, want.deleted)
		}
	}

	// 2. Structured ComputeDirstat verification (`changes`, `changes,0`, `lines,cumulative,0`, `files,0`)
	defaultChangesOpts := content.DefaultDirstatOptions()
	defaultChangesOpts.Source = diff.ReaderContentSource(store)

	for _, tc := range []struct {
		param string
		opts  content.DirstatOptions
	}{
		{
			param: "changes",
			opts:  defaultChangesOpts,
		},
		{
			param: "changes,0",
			opts: content.DirstatOptions{
				Mode:       content.DirstatChanges,
				Cumulative: false,
				Permille:   0,
				Source:     diff.ReaderContentSource(store),
				Content:    content.DefaultOptions(),
			},
		},
		{
			param: "lines,cumulative,0",
			opts: content.DirstatOptions{
				Mode:       content.DirstatLines,
				Cumulative: true,
				Permille:   0,
				Source:     diff.ReaderContentSource(store),
				Content:    content.DefaultOptions(),
			},
		},
		{
			param: "files,0",
			opts: content.DirstatOptions{
				Mode:       content.DirstatFiles,
				Cumulative: false,
				Permille:   0,
				Source:     diff.ReaderContentSource(store),
				Content:    content.DefaultOptions(),
			},
		},
	} {
		oracleDS := string(h.Run(ctx, repo, "diff", "--no-color", "-M", "--dirstat="+tc.param, c1Hex, c2Hex))
		entries, err := content.ComputeDirstat(ctx, detected, tc.opts)
		if err != nil {
			t.Fatalf("ComputeDirstat(%q): %v", tc.param, err)
		}

		var oracleLines []string
		for _, line := range strings.Split(strings.TrimSuffix(oracleDS, "\n"), "\n") {
			if line != "" {
				oracleLines = append(oracleLines, line)
			}
		}
		if len(entries) != len(oracleLines) {
			t.Fatalf("--dirstat=%s entries len = %d, want %d\noracle:\n%s", tc.param, len(entries), len(oracleLines), oracleDS)
		}
		for i, line := range oracleLines {
			trimmed := strings.TrimLeft(line, " ")
			pctIdx := strings.Index(trimmed, "% ")
			if pctIdx <= 0 {
				t.Fatalf("unexpected --dirstat line %q", line)
			}
			numStr := trimmed[:pctIdx]
			wantDir := trimmed[pctIdx+2:]
			dotIdx := strings.IndexByte(numStr, '.')
			if dotIdx <= 0 {
				t.Fatalf("unexpected --dirstat percentage %q", numStr)
			}
			whole, err1 := strconv.Atoi(numStr[:dotIdx])
			tenths, err2 := strconv.Atoi(numStr[dotIdx+1:])
			if err1 != nil || err2 != nil {
				t.Fatalf("invalid --dirstat percentage %q", numStr)
			}
			wantPermille := whole*10 + tenths
			if entries[i].Directory != wantDir || entries[i].Permille != wantPermille {
				t.Fatalf("--dirstat=%s entry[%d] = (%q, %d permille), want (%q, %d permille)",
					tc.param, i, entries[i].Directory, entries[i].Permille, wantDir, wantPermille)
			}
		}
	}
}

func TestPipelineDetectionSearchOrderRotateOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-source-order",
		"REQ-tree-compare-copy-strength",
		"REQ-tree-compare-result-classification",
		"REQ-tree-compare-detection-order",
		"REQ-tree-compare-order-stage",
		"REQ-tree-compare-exact",
		"REQ-tree-compare-basename-pairs",
		"REQ-tree-compare-score-chunks",
		"REQ-tree-compare-score-value",
		"REQ-tree-compare-similarity-rank",
		"REQ-tree-compare-similarity-ties",
		"REQ-tree-compare-break-decision",
		"REQ-tree-compare-break-pairing",
		"REQ-tree-compare-break-rejoin",
		"REQ-tree-compare-selection-order",
		"REQ-tree-compare-status-filter",
		"REQ-tree-compare-search-occurrences",
		"REQ-tree-compare-search-lines",
		"REQ-tree-compare-search-object",
		"REQ-tree-compare-rotation",
		"REQ-tree-compare-native",
		"REQ-rename-detect-git-profile",
	)
	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repo := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, filepath.Dir(repo), "init", repo)
	h.Run(ctx, repo, "config", "user.name", "Oracle Tester")
	h.Run(ctx, repo, "config", "user.email", "oracle@example.com")

	// Commit 1: initial tree with files for exact rename, inexact rename, copy,
	// rewrite break, and file->directory replacement.
	sharedBase := strings.Repeat("common line of text in repository\n", 20)
	rewriteOld := strings.Repeat("completely old content before rewrite\n", 20)
	writeRepoFile(t, repo, "exact_src.txt", "exact rename payload\n")
	writeRepoFile(t, repo, "inexact_src.txt", sharedBase+"old tail\n")
	writeRepoFile(t, repo, "keep_copy_src.txt", sharedBase)
	writeRepoFile(t, repo, "rewrite.txt", rewriteOld)
	writeRepoFile(t, repo, "replace", "was a file\n")
	writeRepoFile(t, repo, "sub/unchanged.txt", "stay put\n")

	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "c1")
	tree1Hex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD^{tree}")

	// Commit 2:
	removeRepoFile(t, repo, "exact_src.txt")
	writeRepoFile(t, repo, "exact_dst.txt", "exact rename payload\n")
	removeRepoFile(t, repo, "inexact_src.txt")
	writeRepoFile(t, repo, "inexact_dst.txt", sharedBase+"new tail\n")
	writeRepoFile(t, repo, "copied_from_keep.txt", sharedBase+"copied tail\n")
	writeRepoFile(t, repo, "rewrite.txt", strings.Repeat("brand new rewritten content line\n", 20))
	removeRepoFile(t, repo, "replace")
	writeRepoFile(t, repo, "replace/child.txt", "now inside directory\n")

	h.Run(ctx, repo, "add", "-A")
	h.Run(ctx, repo, "commit", "-m", "c2")
	tree2Hex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD^{tree}")

	// Build matching in-memory trees in git-go.
	eExactSrc, bExactSrc := makeBlobEntry("exact_src.txt", object.ModeRegular, []byte("exact rename payload\n"))
	eInexactSrc, bInexactSrc := makeBlobEntry("inexact_src.txt", object.ModeRegular, []byte(sharedBase+"old tail\n"))
	eKeepSrc, bKeepSrc := makeBlobEntry("keep_copy_src.txt", object.ModeRegular, []byte(sharedBase))
	eRewriteOld, bRewriteOld := makeBlobEntry("rewrite.txt", object.ModeRegular, []byte(rewriteOld))
	eReplaceFile, bReplaceFile := makeBlobEntry("replace", object.ModeRegular, []byte("was a file\n"))
	eSubUnchanged, bSubUnchanged := makeBlobEntry("unchanged.txt", object.ModeRegular, []byte("stay put\n"))
	subTree := newTestTree(object.SHA1, eSubUnchanged)

	tree1 := newTestTree(
		object.SHA1,
		eExactSrc,
		eInexactSrc,
		eKeepSrc,
		eReplaceFile,
		eRewriteOld,
		makeDirEntry("sub", subTree),
	)
	if tree1.ID().String() != tree1Hex {
		t.Fatalf("tree1 ID %s != oracle %s", tree1.ID(), tree1Hex)
	}

	eCopiedDst, bCopiedDst := makeBlobEntry("copied_from_keep.txt", object.ModeRegular, []byte(sharedBase+"copied tail\n"))
	eExactDst, bExactDst := makeBlobEntry("exact_dst.txt", object.ModeRegular, []byte("exact rename payload\n"))
	eInexactDst, bInexactDst := makeBlobEntry("inexact_dst.txt", object.ModeRegular, []byte(sharedBase+"new tail\n"))
	eReplaceChild, bReplaceChild := makeBlobEntry("child.txt", object.ModeRegular, []byte("now inside directory\n"))
	replaceDirTree := newTestTree(object.SHA1, eReplaceChild)
	eRewriteNew, bRewriteNew := makeBlobEntry("rewrite.txt", object.ModeRegular, []byte(strings.Repeat("brand new rewritten content line\n", 20)))

	tree2 := newTestTree(
		object.SHA1,
		eCopiedDst,
		eExactDst,
		eInexactDst,
		eKeepSrc,
		makeDirEntry("replace", replaceDirTree),
		eRewriteNew,
		makeDirEntry("sub", subTree),
	)
	if tree2.ID().String() != tree2Hex {
		t.Fatalf("tree2 ID %s != oracle %s", tree2.ID(), tree2Hex)
	}

	reader := newTestObjectReader(
		object.SHA1,
		bExactSrc, bInexactSrc, bKeepSrc, bRewriteOld, bReplaceFile, bSubUnchanged,
		bCopiedDst, bExactDst, bInexactDst, bReplaceChild, bRewriteNew,
	)

	copySources, err := diff.CollectCopySources(ctx, tree1, diff.DefaultTreeWalkOptions())
	if err != nil {
		t.Fatalf("CollectCopySources failed: %v", err)
	}
	baseDiffs, err := diff.Trees(ctx, tree1, tree2, diff.DefaultTreeWalkOptions())
	if err != nil {
		t.Fatalf("Trees failed: %v", err)
	}

	orderfileBytes := []byte("rewrite.txt\nreplace/*\n")
	orderfilePath := filepath.Join(t.TempDir(), "orderfile")
	if err := os.WriteFile(orderfilePath, orderfileBytes, 0o644); err != nil {
		t.Fatalf("WriteFile(orderfile): %v", err)
	}

	makeRenameDet := func() diff.DetectionOptions {
		d := diff.DefaultDetectionOptions()
		g := diff.DefaultGitDetectionOptions()
		g.Mode = diff.DetectRenames
		d.Policy = diff.GitDetectionPolicy(g)
		d.Content = diff.ReaderContentSource(reader)
		return d
	}
	makeHarderCopyDet := func() diff.DetectionOptions {
		d := diff.DefaultDetectionOptions()
		g := diff.DefaultGitDetectionOptions()
		g.Mode = diff.DetectCopies
		g.FindCopiesHarder = true
		d.Policy = diff.GitDetectionPolicy(g)
		d.CopySources = copySources
		d.Content = diff.ReaderContentSource(reader)
		return d
	}
	makeBreak := func() diff.BreakOptions {
		b := diff.DefaultBreakOptions()
		b.Enabled = true
		b.Content = diff.ReaderContentSource(reader)
		return b
	}

	caseRenames := content.DefaultPipelineOptions()
	caseRenames.Detection = makeRenameDet()

	caseBreakRenames := content.DefaultPipelineOptions()
	caseBreakRenames.Break = makeBreak()
	caseBreakRenames.Detection = makeRenameDet()

	caseBreakCopies := content.DefaultPipelineOptions()
	caseBreakCopies.Break = makeBreak()
	caseBreakCopies.Detection = makeHarderCopyDet()

	casePickaxeS := content.DefaultPipelineOptions()
	casePickaxeS.Detection = makeRenameDet()
	casePickaxeS.Search.Kind = content.PickaxeOccurrences
	casePickaxeS.Search.Needle = "new tail"
	casePickaxeS.Search.Source = diff.ReaderContentSource(reader)
	casePickaxeS.StatusFilter = content.StatusFilter{
		Included: map[diff.Status]bool{diff.StatusRenamed: true},
	}

	casePickaxeG := content.DefaultPipelineOptions()
	casePickaxeG.Detection = makeRenameDet()
	casePickaxeG.Search.Kind = content.PickaxeChangedLines
	casePickaxeG.Search.Needle = "rewritten content"
	casePickaxeG.Search.Content.RegexCompiler = newTestRegexCompiler()
	casePickaxeG.Search.Source = diff.ReaderContentSource(reader)

	caseFindObj := content.DefaultPipelineOptions()
	caseFindObj.Detection = makeRenameDet()
	caseFindObj.Search.Kind = content.PickaxeObjects
	caseFindObj.Search.Objects = []object.ID{eReplaceChild.TargetID()}

	orderRanker, err := content.OrderfileRanker(orderfileBytes, wildmatch.Compiler())
	if err != nil {
		t.Fatalf("OrderfileRanker: %v", err)
	}
	caseOrderRotate := content.DefaultPipelineOptions()
	caseOrderRotate.Detection = makeRenameDet()
	caseOrderRotate.Ranker = orderRanker
	caseOrderRotate.Rotate = content.RotateOptions{
		Path:   "replace/child.txt",
		Strict: true,
	}

	pipelineCases := []struct {
		name string
		opts content.PipelineOptions
		args []string
	}{
		{
			name: "renames -M",
			opts: caseRenames,
			args: []string{"diff-tree", "-r", "-M", "--raw", "--no-abbrev", tree1Hex, tree2Hex},
		},
		{
			name: "break and renames -B -M",
			opts: caseBreakRenames,
			args: []string{"diff-tree", "-r", "-B", "-M", "--raw", "--no-abbrev", tree1Hex, tree2Hex},
		},
		{
			name: "break and harder copies -B -C -C",
			opts: caseBreakCopies,
			args: []string{"diff-tree", "-r", "-B", "-C", "-C", "--raw", "--no-abbrev", tree1Hex, tree2Hex},
		},
		{
			name: "pickaxe -S and status filter",
			opts: casePickaxeS,
			args: []string{"diff-tree", "-r", "-M", "-Snew tail", "--diff-filter=R", "--raw", "--no-abbrev", tree1Hex, tree2Hex},
		},
		{
			name: "pickaxe -G changed lines",
			opts: casePickaxeG,
			args: []string{"diff-tree", "-r", "-M", "-Grewritten content", "--raw", "--no-abbrev", tree1Hex, tree2Hex},
		},
		{
			name: "find-object",
			opts: caseFindObj,
			args: []string{"diff-tree", "-r", "-M", "--find-object=" + eReplaceChild.TargetID().String(), "--raw", "--no-abbrev", tree1Hex, tree2Hex},
		},
		{
			name: "orderfile and rotate-to",
			opts: caseOrderRotate,
			args: []string{"diff-tree", "-r", "-M", "-O" + orderfilePath, "--rotate-to=replace/child.txt", "--raw", "--no-abbrev", tree1Hex, tree2Hex},
		},
	}

	for _, tc := range pipelineCases {
		t.Run(tc.name, func(t *testing.T) {
			want := string(h.Run(ctx, repo, tc.args...))
			res, err := content.RunPipeline(ctx, baseDiffs, tc.opts)
			if err != nil {
				t.Fatalf("RunPipeline(%s) failed: %v", tc.name, err)
			}
			got := formatOracleRaw(res.Diffs, object.SHA1)
			if got != want {
				t.Fatalf("pipeline %s mismatch:\ngot:\n%s\nwant:\n%s", tc.name, got, want)
			}
		})
	}
}

func formatOracleRaw(diffs []diff.TreeDifference, fmtUse object.Format) string {
	nullHex := strings.Repeat("0", 40)
	if fmtUse == object.SHA256 {
		nullHex = strings.Repeat("0", 64)
	}
	var b strings.Builder
	for _, d := range diffs {
		st := d.Status
		if st == 0 {
			st = diff.ComputeStructuralStatus(d)
		}
		if st == diff.StatusUnknown {
			continue
		}
		oldMode, oldHex := "000000", nullHex
		if d.Old.Present {
			oldMode = fmt.Sprintf("%06o", uint32(d.Old.Mode))
			oldHex = d.Old.ID.String()
		}
		newMode, newHex := "000000", nullHex
		if d.New.Present {
			newMode = fmt.Sprintf("%06o", uint32(d.New.Mode))
			newHex = d.New.ID.String()
		}
		if st == diff.StatusRenamed || st == diff.StatusCopied {
			pct, _ := diff.GitSimilarityPercent(d.Score, nil)
			fmt.Fprintf(&b, ":%s %s %s %s %c%03d\t%s\t%s\n",
				oldMode, newMode, oldHex, newHex, byte(st), pct, d.Old.Path, d.New.Path)
			continue
		}
		statusText := string(byte(st))
		if st == diff.StatusModified && d.Score.Value > 0 {
			pct, _ := diff.GitSimilarityPercent(d.Score, nil)
			statusText = fmt.Sprintf("M%03d", pct)
		}
		fmt.Fprintf(&b, ":%s %s %s %s %s\t%s\n",
			oldMode, newMode, oldHex, newHex, statusText, diff.EffectivePath(d))
	}
	return b.String()
}

func writeRepoFile(t *testing.T, repo, relPath, body string) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", full, err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", full, err)
	}
}

func removeRepoFile(t *testing.T, repo, relPath string) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(relPath))
	if err := os.RemoveAll(full); err != nil {
		t.Fatalf("RemoveAll(%s): %v", full, err)
	}
}
