//go:build gitgo_oracle

package diff_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestDiffTreesOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-files-shape",
		"REQ-tree-compare-top-shape",
		"REQ-tree-compare-directories-shape",
		"REQ-tree-compare-replacement",
		"REQ-tree-compare-order",
		"REQ-tree-compare-path-selection",
		"REQ-tree-compare-relative-selection",
		"REQ-tree-compare-depth",
		"REQ-tree-compare-native",
	)
	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repo := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, filepath.Dir(repo), "init", repo)
	h.Run(ctx, repo, "config", "user.name", "Oracle Tester")
	h.Run(ctx, repo, "config", "user.email", "oracle@example.com")

	// Commit 1: initial tree with files for additions, deletions, modifications,
	// unchanged subtree, and file->directory replacement.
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
	eExactSrc, _ := makeBlobEntry("exact_src.txt", object.ModeRegular, []byte("exact rename payload\n"))
	eInexactSrc, _ := makeBlobEntry("inexact_src.txt", object.ModeRegular, []byte(sharedBase+"old tail\n"))
	eKeepSrc, _ := makeBlobEntry("keep_copy_src.txt", object.ModeRegular, []byte(sharedBase))
	eRewriteOld, _ := makeBlobEntry("rewrite.txt", object.ModeRegular, []byte(rewriteOld))
	eReplaceFile, _ := makeBlobEntry("replace", object.ModeRegular, []byte("was a file\n"))
	eSubUnchanged, _ := makeBlobEntry("unchanged.txt", object.ModeRegular, []byte("stay put\n"))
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

	eCopiedDst, _ := makeBlobEntry("copied_from_keep.txt", object.ModeRegular, []byte(sharedBase+"copied tail\n"))
	eExactDst, _ := makeBlobEntry("exact_dst.txt", object.ModeRegular, []byte("exact rename payload\n"))
	eInexactDst, _ := makeBlobEntry("inexact_dst.txt", object.ModeRegular, []byte(sharedBase+"new tail\n"))
	eReplaceChild, _ := makeBlobEntry("child.txt", object.ModeRegular, []byte("now inside directory\n"))
	replaceDirTree := newTestTree(object.SHA1, eReplaceChild)
	eRewriteNew, _ := makeBlobEntry("rewrite.txt", object.ModeRegular, []byte(strings.Repeat("brand new rewritten content line\n", 20)))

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

	// 1. Structural comparison shapes: top-level, files-only (-r), and directories (-r -t).
	for _, tc := range []struct {
		name  string
		shape diff.Shape
		args  []string
	}{
		{"top-level", diff.ShapeTopLevel, []string{"diff-tree", "--raw", "--no-abbrev", tree1Hex, tree2Hex}},
		{"files-only", diff.ShapeFilesOnly, []string{"diff-tree", "-r", "--raw", "--no-abbrev", tree1Hex, tree2Hex}},
		{"directories", diff.ShapeDirectories, []string{"diff-tree", "-r", "-t", "--raw", "--no-abbrev", tree1Hex, tree2Hex}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := string(h.Run(ctx, repo, tc.args...))
			opts := diff.DefaultTreeWalkOptions()
			opts.Shape = tc.shape
			diffs, err := diff.Trees(ctx, tree1, tree2, opts)
			if err != nil {
				t.Fatalf("tree.Trees(%s) failed: %v", tc.name, err)
			}
			got := formatOracleRaw(diffs, object.SHA1, "")
			if got != want {
				t.Fatalf("shape %s mismatch:\ngot:\n%s\nwant:\n%s", tc.name, got, want)
			}
		})
	}

	// 2. Selector + --max-depth conformance via pure Selector + DepthAnchorProvider test double.
	depthDiffs, err := diff.Trees(ctx, tree1, tree2, diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: &anchorSelector{prefixes: []string{"replace"}},
		MaxDepth: opt.Of(0),
	})
	if err != nil {
		t.Fatalf("Trees with MaxDepth=0 failed: %v", err)
	}
	gotDepth := formatOracleRaw(depthDiffs, object.SHA1, "")
	wantDepth := string(h.Run(ctx, repo, "diff-tree", "-r", "--max-depth=0", "--raw", "--no-abbrev", tree1Hex, tree2Hex, "--", "replace"))
	if gotDepth != wantDepth {
		t.Fatalf("max-depth mismatch:\ngot:\n%s\nwant:\n%s", gotDepth, wantDepth)
	}

	// 3. RelativePrefix (--relative) conformance.
	relOpts := diff.DefaultTreeWalkOptions()
	relOpts.RelativePrefix = "replace"
	relDiffs, err := diff.Trees(ctx, tree1, tree2, relOpts)
	if err != nil {
		t.Fatalf("Trees with RelativePrefix=replace failed: %v", err)
	}
	gotRel := formatOracleRaw(relDiffs, object.SHA1, "replace")
	wantRel := string(h.Run(ctx, repo, "diff-tree", "-r", "--relative=replace", "--raw", "--no-abbrev", tree1Hex, tree2Hex))
	if gotRel != wantRel {
		t.Fatalf("relative mismatch:\ngot:\n%s\nwant:\n%s", gotRel, wantRel)
	}
}

func formatOracleRaw(diffs []diff.TreeDifference, fmtUse object.Format, relativePrefix string) string {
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
				oldMode, newMode, oldHex, newHex, byte(st), pct,
				diff.StripRelativePrefix(d.Old.Path, relativePrefix),
				diff.StripRelativePrefix(d.New.Path, relativePrefix))
			continue
		}
		statusText := string(byte(st))
		if st == diff.StatusModified && d.Score.Value > 0 {
			pct, _ := diff.GitSimilarityPercent(d.Score, nil)
			statusText = fmt.Sprintf("M%03d", pct)
		}
		fmt.Fprintf(&b, ":%s %s %s %s %s\t%s\n",
			oldMode, newMode, oldHex, newHex, statusText,
			diff.StripRelativePrefix(diff.EffectivePath(d), relativePrefix))
	}
	return b.String()
}

func writeRepoFile(t *testing.T, repo, relPath, content string) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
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
