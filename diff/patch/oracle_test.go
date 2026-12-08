//go:build gitgo_oracle

package patch

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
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

func makeDirTreeEntry(name string, tr *testTree) *testEntry {
	return &testEntry{
		format:    object.SHA1,
		name:      name,
		mode:      object.ModeDir,
		targetID:  tr.ID(),
		targetObj: tr,
	}
}

func TestPatchOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-header",
		"REQ-patch-prefix",
		"REQ-patch-modes",
		"REQ-patch-movement",
		"REQ-patch-rewrite",
		"REQ-patch-index",
		"REQ-patch-full-index",
		"REQ-patch-abbrev",
		"REQ-patch-labels",
		"REQ-patch-hunk-header",
		"REQ-patch-hunk-lines",
		"REQ-patch-blank-empty",
		"REQ-patch-no-newline",
		"REQ-patch-no-empty-section",
		"REQ-patch-quoting",
		"REQ-patch-binary-notice",
		"REQ-patch-binary-request",
		"REQ-patch-binary-bodies",
		"REQ-patch-binary-choice",
		"REQ-patch-binary-length",
		"REQ-patch-binary-delta",
		"REQ-patch-binary-compression",
		"REQ-patch-base85",
		"REQ-patch-base85-alphabet",
		"REQ-patch-read-ordinary",
		"REQ-patch-read-binary",
		"REQ-patch-read-notice",
		"REQ-patch-wire-roundtrip",
		"REQ-patch-data-roundtrip",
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
	gitDetOpts := diff.DefaultGitDetectionOptions()
	gitDetOpts.Mode = diff.DetectRenames
	detOpts := diff.DefaultDetectionOptions()
	detOpts.Policy = diff.GitDetectionPolicy(gitDetOpts)
	detOpts.Content = diff.ReaderContentSource(store)
	detRep, err := diff.Detect(ctx, rawDiffs, detOpts)
	if err != nil {
		t.Fatalf("detect.Detect: %v", err)
	}
	detected := detRep.Differences

	// 1a. Ordinary patch with binary notices (`git diff --no-color --no-ext-diff -M c1 c2`)
	oraclePatchNotice := h.Run(ctx, repo, "diff", "--no-color", "--no-ext-diff", "-M", c1Hex, c2Hex)
	noticeBuildOpts := DefaultBuildOptions()
	noticeBuildOpts.Source = diff.ReaderContentSource(store)
	builtNotice, err := Build(ctx, detected, noticeBuildOpts)
	if err != nil {
		t.Fatalf("Build(notice): %v", err)
	}
	gotPatchNotice, err := Format(ctx, builtNotice, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format(notice): %v", err)
	}
	if !bytes.Equal(gotPatchNotice, oraclePatchNotice) {
		t.Fatalf("ordinary/notice patch mismatch vs git diff:\ngot:\n%s\nwant:\n%s", string(gotPatchNotice), string(oraclePatchNotice))
	}

	// 1b. Binary payload patch (`git diff --no-color --no-ext-diff -M --binary c1 c2`)
	oraclePatchBin := h.Run(ctx, repo, "diff", "--no-color", "--no-ext-diff", "-M", "--binary", c1Hex, c2Hex)
	binBuildOpts := DefaultBuildOptions()
	binBuildOpts.Source = diff.ReaderContentSource(store)
	binBuildOpts.Render.BinaryPayload = true
	builtBin, err := Build(ctx, detected, binBuildOpts)
	if err != nil {
		t.Fatalf("Build(--binary): %v", err)
	}
	binRenderOpts := DefaultRenderOptions()
	binRenderOpts.BinaryPayload = true
	gotPatchBin, err := Format(ctx, builtBin, binRenderOpts)
	if err != nil {
		t.Fatalf("Format(--binary): %v", err)
	}

	// Verify git apply --index applies our generated binary + text patch cleanly in forward (c1 -> c2) and reverse (c2 -> c1).
	patchFile := filepath.Join(t.TempDir(), "generated.patch")
	if err := os.WriteFile(patchFile, gotPatchBin, 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repo, "checkout", "-q", "-f", c1Hex)
	h.Run(ctx, repo, "apply", "--index", patchFile)
	if fwdDiff := h.Run(ctx, repo, "diff", "--cached", c2Hex); len(fwdDiff) != 0 {
		t.Fatalf("after forward git apply --index, index differs from c2:\n%s", string(fwdDiff))
	}
	if fwdWT := h.Run(ctx, repo, "diff"); len(fwdWT) != 0 {
		t.Fatalf("after forward git apply --index, worktree differs from index:\n%s", string(fwdWT))
	}
	h.Run(ctx, repo, "checkout", "-q", "-f", c2Hex)
	h.Run(ctx, repo, "apply", "--index", "-R", patchFile)
	if revDiff := h.Run(ctx, repo, "diff", "--cached", c1Hex); len(revDiff) != 0 {
		t.Fatalf("after reverse git apply --index -R, index differs from c1:\n%s", string(revDiff))
	}
	if revWT := h.Run(ctx, repo, "diff"); len(revWT) != 0 {
		t.Fatalf("after reverse git apply --index -R, worktree differs from index:\n%s", string(revWT))
	}
	h.Run(ctx, repo, "checkout", "-q", "-f", c2Hex)

	// Parse and round-trip the oracle binary patch bytes byte-for-byte, and verify
	// literal/delta selection and forward/reverse payload reconstruction match.
	parsedBin, err := Parse(ctx, oraclePatchBin, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse(oraclePatchBin): %v", err)
	}
	roundTripBin, err := Format(ctx, parsedBin, DefaultRenderOptions())
	if err != nil || !bytes.Equal(roundTripBin, oraclePatchBin) {
		t.Fatalf("Parse->Format round-trip mismatch on oraclePatchBin")
	}
	if len(builtBin.Files) != len(parsedBin.Files) {
		t.Fatalf("builtBin.Files len %d != parsedBin.Files len %d", len(builtBin.Files), len(parsedBin.Files))
	}
	binContents := map[string][2][]byte{
		"bin/small.bin": {binSmallOld, binSmallNew},
		"bin/large.bin": {binLargeOld, binLargeNew},
	}
	seenBin := 0
	for i := range builtBin.Files {
		gf, wf := builtBin.Files[i], parsedBin.Files[i]
		if !gf.IsBinary {
			continue
		}
		seenBin++
		if gf.Binary.Forward.Kind != wf.Binary.Forward.Kind ||
			gf.Binary.Reverse.Kind != wf.Binary.Reverse.Kind {
			t.Fatalf("binary FilePatch[%d] (%s) kind mismatch: got (%s, %s), want (%s, %s)",
				i, gf.Diff.New.Path,
				gf.Binary.Forward.Kind, gf.Binary.Reverse.Kind,
				wf.Binary.Forward.Kind, wf.Binary.Reverse.Kind)
		}
		pair, ok := binContents[gf.Diff.New.Path]
		if !ok {
			t.Fatalf("unexpected binary path %q", gf.Diff.New.Path)
		}
		gotNew, err := ApplyBinaryBody(pair[0], gf.Binary.Forward)
		if err != nil || !bytes.Equal(gotNew, pair[1]) {
			t.Fatalf("binary FilePatch[%d] (%s) forward ApplyBinaryBody failed: err=%v len=%d", i, gf.Diff.New.Path, err, len(gotNew))
		}
		gotOld, err := ApplyBinaryBody(pair[1], gf.Binary.Reverse)
		if err != nil || !bytes.Equal(gotOld, pair[0]) {
			t.Fatalf("binary FilePatch[%d] (%s) reverse ApplyBinaryBody failed: err=%v len=%d", i, gf.Diff.New.Path, err, len(gotOld))
		}
		if gf.Binary.Forward.Kind == BinaryKindLiteral && !bytes.Equal(gf.Binary.Forward.Data, wf.Binary.Forward.Data) {
			t.Fatalf("binary FilePatch[%d] (%s) literal forward payload mismatch", i, gf.Diff.New.Path)
		}
		if gf.Binary.Reverse.Kind == BinaryKindLiteral && !bytes.Equal(gf.Binary.Reverse.Data, wf.Binary.Reverse.Data) {
			t.Fatalf("binary FilePatch[%d] (%s) literal reverse payload mismatch", i, gf.Diff.New.Path)
		}
	}
	if seenBin != len(binContents) {
		t.Fatalf("verified %d binary patches, want %d", seenBin, len(binContents))
	}

	// 2. Zero-context patch (`-U0`)
	oracleU0 := h.Run(ctx, repo, "diff", "--no-color", "--no-ext-diff", "-M", "-U0", c1Hex, c2Hex)
	u0BuildOpts := DefaultBuildOptions()
	u0BuildOpts.Source = diff.ReaderContentSource(store)
	u0BuildOpts.Content.Lines.ContextLines = 0
	builtU0, err := Build(ctx, detected, u0BuildOpts)
	if err != nil {
		t.Fatalf("Build(-U0): %v", err)
	}
	gotU0, err := Format(ctx, builtU0, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format(-U0): %v", err)
	}
	if !bytes.Equal(gotU0, oracleU0) {
		t.Fatalf("-U0 patch mismatch:\ngot:\n%s\nwant:\n%s", string(gotU0), string(oracleU0))
	}
	// Verify native git apply --check --unidiff-zero accepts the text-only -U0 patch forward (c1) and reverse (c2).
	u0TextOnly := buildTextOnlyU0Patch(t, ctx, detected, store)
	u0PatchFile := filepath.Join(t.TempDir(), "u0.patch")
	if err := os.WriteFile(u0PatchFile, u0TextOnly, 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repo, "checkout", "-q", "-f", c1Hex)
	h.Run(ctx, repo, "apply", "--check", "--unidiff-zero", u0PatchFile)
	h.Run(ctx, repo, "checkout", "-q", "-f", c2Hex)
	h.Run(ctx, repo, "apply", "--check", "-R", "--unidiff-zero", u0PatchFile)
}

func buildTextOnlyU0Patch(t *testing.T, ctx context.Context, detected []diff.TreeDifference, store object.Reader) []byte {
	t.Helper()
	var textDiffs []diff.TreeDifference
	for _, d := range detected {
		if strings.HasPrefix(d.Path, "bin/") {
			continue
		}
		textDiffs = append(textDiffs, d)
	}
	opts := DefaultBuildOptions()
	opts.Source = diff.ReaderContentSource(store)
	opts.Content.Lines.ContextLines = 0
	p, err := Build(ctx, textDiffs, opts)
	if err != nil {
		t.Fatalf("Build(text-only -U0): %v", err)
	}
	wire, err := Format(ctx, p, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format(text-only -U0): %v", err)
	}
	return wire
}

type oracleCatFileReader struct {
	h      *testoracle.Harness
	repo   string
	format object.Format
}

func (r *oracleCatFileReader) Format() object.Format { return r.format }

func (r *oracleCatFileReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	kindName := r.h.RunTrimmed(ctx, r.repo, "cat-file", "-t", id.String())
	kind, err := object.ParseKind(kindName)
	if err != nil {
		return nil, err
	}
	raw := r.h.Run(ctx, r.repo, "cat-file", kindName, id.String())
	return object.NewLazyObject(id, kind, object.NewBytesContent(raw), r)
}

func loadOracleCommit(t *testing.T, ctx context.Context, r *oracleCatFileReader, hexID string) object.Commit {
	t.Helper()
	id, err := object.ParseID(r.format, hexID)
	if err != nil {
		t.Fatalf("ParseID(%q): %v", hexID, err)
	}
	obj, err := r.Object(ctx, id)
	if err != nil {
		t.Fatalf("Object(%s): %v", id, err)
	}
	return obj.(object.Commit)
}

func TestPatchIDOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-sequence-patch-input",
		"REQ-merge-sequence-patch-normalize",
		"REQ-merge-sequence-patch-sum",
		"REQ-merge-sequence-patch-empty",
	)

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			h := testoracle.NewHarness(t)
			repo := filepath.Join(t.TempDir(), "repo-"+format.String())
			h.Run(ctx, filepath.Dir(repo), "init", "--object-format="+format.String(), repo)
			h.Run(ctx, repo, "config", "user.name", "Oracle PatchID")
			h.Run(ctx, repo, "config", "user.email", "patchid@example.com")

			reader := &oracleCatFileReader{h: h, repo: repo, format: format}

			// Root commit with multiple files (including spaces/quotes in path and missing final LF).
			writeOracleFile(t, repo, "src/alpha.txt", []byte("one\ntwo\nthree\nfour\nfive\n"), 0o644)
			writeOracleFile(t, repo, "src/space name.txt", []byte("no-trailing-lf"), 0o644)
			h.Run(ctx, repo, "add", ".")
			h.Run(ctx, repo, "commit", "-m", "c0-root")
			c0Hex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

			// Commit 1: text modification + addition.
			writeOracleFile(t, repo, "src/alpha.txt", []byte("one\ntwo-changed\nthree\nfour\nfive\n"), 0o644)
			writeOracleFile(t, repo, "src/added.txt", []byte("alpha\nbeta\vvt\f\n"), 0o755)
			h.Run(ctx, repo, "add", ".")
			h.Run(ctx, repo, "commit", "-m", "c1-text")
			c1Hex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

			// Verify c1 against standalone `git diff-tree -p --no-renames | git patch-id --stable`.
			diffTreePatch := h.Run(ctx, repo, "diff-tree", "-p", "--no-renames", c1Hex)
			standaloneOut := strings.TrimSpace(string(h.RunStdin(ctx, repo, diffTreePatch, "patch-id", "--stable")))
			standaloneFields := strings.Fields(standaloneOut)
			if len(standaloneFields) != 2 {
				t.Fatalf("unexpected git patch-id output: %q", standaloneOut)
			}
			c1Commit := loadOracleCommit(t, ctx, reader, c1Hex)
			gotC1, defined, err := ComputeCommitPatchID(ctx, c1Commit, nil)
			if err != nil || !defined {
				t.Fatalf("ComputeCommitPatchID(c1): id=%v defined=%v err=%v", gotC1, defined, err)
			}
			if gotC1.String() != standaloneFields[0] {
				t.Fatalf("c1 patch-id = %s, standalone git patch-id --stable = %s", gotC1, standaloneFields[0])
			}

			// Commit 2: binary addition + pure mode change + symlink + gitlink.
			writeOracleFile(t, repo, "bin/data.bin", []byte{0x00, 0xde, 0xad, 0xbe, 0xef, 0x01}, 0o644)
			if err := os.Chmod(filepath.Join(repo, "src/space name.txt"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../src/alpha.txt", filepath.Join(repo, "bin/link")); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, repo, "add", "-A")
			h.Run(ctx, repo, "update-index", "--add", "--cacheinfo", "160000,"+c0Hex+",submod")
			h.Run(ctx, repo, "commit", "-m", "c2-mixed")
			c2Hex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

			// Commit 3: type change (regular file -> symlink) + quoted path.
			removeOracleFile(t, repo, "src/added.txt")
			if err := os.Symlink("alpha.txt", filepath.Join(repo, "src/added.txt")); err != nil {
				t.Fatal(err)
			}
			writeOracleFile(t, repo, "src/\"quoted\".txt", []byte("quoted path line\n"), 0o644)
			h.Run(ctx, repo, "add", "-A")
			h.Run(ctx, repo, "commit", "-m", "c3-typechange")
			c3Hex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

			// Commit 4: empty commit.
			h.Run(ctx, repo, "commit", "--allow-empty", "-m", "c4-empty")
			c4Hex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

			// Top marker commit so `git -c diff.renames=false format-patch --base=c0 -1 HEAD`
			// emits exact prerequisite-patch-id lines for c1..c4!
			writeOracleFile(t, repo, "top.txt", []byte("top\n"), 0o644)
			h.Run(ctx, repo, "add", "top.txt")
			h.Run(ctx, repo, "commit", "-m", "c5-top")

			fpOut := string(h.Run(ctx, repo, "-c", "diff.renames=false", "format-patch", "--stdout", "--base="+c0Hex, "-1", "HEAD"))
			var wantPrereqs []string
			for line := range strings.SplitSeq(fpOut, "\n") {
				if after, ok := strings.CutPrefix(line, "prerequisite-patch-id: "); ok {
					wantPrereqs = append(wantPrereqs, strings.TrimSpace(after))
				}
			}
			if len(wantPrereqs) != 4 {
				t.Fatalf("expected 4 prerequisite-patch-id lines, got %d:\n%s", len(wantPrereqs), fpOut)
			}

			for idx, cHex := range []string{c1Hex, c2Hex, c3Hex, c4Hex} {
				cm := loadOracleCommit(t, ctx, reader, cHex)
				gotID, def, cErr := ComputeCommitPatchID(ctx, cm, nil)
				if cErr != nil || !def {
					t.Fatalf("commit[%d] (%s): defined=%v err=%v", idx, cHex, def, cErr)
				}
				if gotID.String() != wantPrereqs[idx] {
					t.Fatalf("commit[%d] (%s) ComputeCommitPatchID = %s, native git prerequisite-patch-id = %s",
						idx, cHex, gotID, wantPrereqs[idx])
				}
			}

			// Verify git rev-list --cherry-mark across diverging branches with:
			// - whitespace-varied cherry-equivalent commit ('=' mark)
			// - VT/FF-altered commit ('+' / '-' non-equivalent mark)
			// - merge commit (undefined patch-id, never marked '=')
			h.Run(ctx, repo, "checkout", "-q", "-b", "side", c0Hex)
			// Equivalent to c1-text with extra spaces/tabs in changed lines and different commit order/metadata.
			writeOracleFile(t, repo, "src/added.txt", []byte("  alpha \t\n\tbeta\vvt\f  \n"), 0o755)
			writeOracleFile(t, repo, "src/alpha.txt", []byte("one\n  two-changed \t\nthree\nfour\nfive\n"), 0o644)
			h.Run(ctx, repo, "add", ".")
			h.Run(ctx, repo, "commit", "-m", "side-c1-equiv")
			sideEquivHex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

			// Non-equivalent when '\v' is replaced by ' '.
			writeOracleFile(t, repo, "src/vt.txt", []byte("has\vvertical-tab\n"), 0o644)
			h.Run(ctx, repo, "add", ".")
			h.Run(ctx, repo, "commit", "-m", "side-vt")
			sideVTHex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

			h.Run(ctx, repo, "checkout", "-q", "-b", "mainline", c1Hex)
			writeOracleFile(t, repo, "src/vt.txt", []byte("has vertical-tab\n"), 0o644)
			h.Run(ctx, repo, "add", ".")
			h.Run(ctx, repo, "commit", "-m", "main-space-not-vt")
			mainSpaceHex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

			// Merge commit on mainline.
			h.Run(ctx, repo, "checkout", "-q", "-b", "other-arm", c0Hex)
			writeOracleFile(t, repo, "arm.txt", []byte("arm\n"), 0o644)
			h.Run(ctx, repo, "add", "arm.txt")
			h.Run(ctx, repo, "commit", "-m", "arm")
			h.Run(ctx, repo, "checkout", "-q", "mainline")
			h.Run(ctx, repo, "merge", "--no-ff", "-m", "merge-arm", "other-arm")
			mergeHex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

			cherryOut := strings.TrimSpace(string(h.Run(ctx, repo, "rev-list", "--cherry-mark", "--left-right", "mainline...side")))
			marks := make(map[string]byte)
			for line := range strings.SplitSeq(cherryOut, "\n") {
				if len(line) > 1 {
					marks[line[1:]] = line[0]
				}
			}
			if marks[c1Hex] != '=' || marks[sideEquivHex] != '=' {
				t.Fatalf("expected '=' cherry-mark on %s and %s, got:\n%s", c1Hex, sideEquivHex, cherryOut)
			}
			if marks[sideVTHex] == '=' || marks[mainSpaceHex] == '=' {
				t.Fatalf("expected VT vs space commits NOT to match in cherry-mark:\n%s", cherryOut)
			}
			if marks[mergeHex] == '=' {
				t.Fatalf("merge commit must not be marked '=':\n%s", cherryOut)
			}

			sideEquivID, def, err := ComputeCommitPatchID(ctx, loadOracleCommit(t, ctx, reader, sideEquivHex), nil)
			if err != nil || !def || sideEquivID != gotC1 {
				t.Fatalf("sideEquiv patch ID = (%v, %v, %v), want (%v, true, nil)", sideEquivID, def, err, gotC1)
			}
			sideVTID, def, err := ComputeCommitPatchID(ctx, loadOracleCommit(t, ctx, reader, sideVTHex), nil)
			if err != nil || !def {
				t.Fatalf("sideVT patch ID: def=%v err=%v", def, err)
			}
			mainSpaceID, def, err := ComputeCommitPatchID(ctx, loadOracleCommit(t, ctx, reader, mainSpaceHex), nil)
			if err != nil || !def {
				t.Fatalf("mainSpace patch ID: def=%v err=%v", def, err)
			}
			if sideVTID == mainSpaceID {
				t.Fatalf("VT commit and space commit collided: %s", sideVTID)
			}
			mergeID, def, err := ComputeCommitPatchID(ctx, loadOracleCommit(t, ctx, reader, mergeHex), nil)
			if err != nil || def || mergeID.IsSet() {
				t.Fatalf("merge commit patch ID = (%v, %v, %v), want (unset, false, nil)", mergeID, def, err)
			}
		})
	}
}

func TestPatchApplyOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-paths",
		"REQ-patch-apply-selection",
		"REQ-patch-apply-hunk-order",
		"REQ-patch-apply-search",
		"REQ-patch-apply-context",
		"REQ-patch-apply-zero-context",
		"REQ-patch-apply-whitespace-match",
		"REQ-patch-apply-whitespace-action",
		"REQ-patch-apply-eof",
		"REQ-patch-apply-recount",
		"REQ-patch-apply-reverse",
		"REQ-patch-apply-path-changes",
		"REQ-patch-apply-binary",
		"REQ-patch-apply-threeway-input",
		"REQ-patch-apply-threeway-order",
		"REQ-patch-apply-threeway-conflicts",
		"REQ-patch-apply-reject",
		"REQ-patch-apply-install-tree",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repo := filepath.Join(t.TempDir(), "apply-repo")
	h.Run(ctx, filepath.Dir(repo), "init", repo)
	h.Run(ctx, repo, "config", "user.name", "Oracle Apply")
	h.Run(ctx, repo, "config", "user.email", "apply@example.com")

	// Commit 1: text, binary, swap-rename A & B, and whitespace file.
	writeOracleFile(t, repo, "doc.txt", []byte("hdr1\nhdr2\nmid_old\nftr1\nftr2\n"), 0o644)
	writeOracleFile(t, repo, "swapA.txt", []byte("alpha-swap\n"), 0o644)
	writeOracleFile(t, repo, "swapB.txt", []byte("beta-swap\n"), 0o644)
	bin1 := append(bytes.Repeat([]byte("binary-seed-\x00"), 20), 0x01)
	writeOracleFile(t, repo, "data.bin", bin1, 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "base")
	baseTreeHex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD^{tree}")

	// Commit 2: modify doc.txt, swap swapA <-> swapB, update data.bin (pack-delta), add new_exec (+x).
	writeOracleFile(t, repo, "doc.txt", []byte("hdr1\nhdr2\nmid_new\nftr1\nftr2\n"), 0o644)
	writeOracleFile(t, repo, "swapA.txt", []byte("beta-swap\n"), 0o644)
	writeOracleFile(t, repo, "swapB.txt", []byte("alpha-swap\n"), 0o644)
	bin2 := append(bytes.Clone(bin1), 0xFE, 0xFD)
	writeOracleFile(t, repo, "data.bin", bin2, 0o644)
	writeOracleFile(t, repo, "new_exec", []byte("#!/bin/sh\necho ok\n"), 0o755)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "change")
	newTreeHex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD^{tree}")

	// Capture Git's full-index binary+rename patch!
	patchWire := h.Run(ctx, repo, "diff", "--binary", "--full-index", "-M", "HEAD~1", "HEAD")

	// Load base and new trees from Oracle Git into our pure testObjectReader.
	reader := loadOracleObjectsIntoReader(t, ctx, h, repo)
	baseID, err := object.ParseID(object.SHA1, baseTreeHex)
	if err != nil {
		t.Fatal(err)
	}
	baseTreeObj, err := reader.Object(ctx, baseID)
	if err != nil {
		t.Fatal(err)
	}
	baseTree := baseTreeObj.(object.Tree)

	// 1. Forward ApplyWire + InstallTree MUST match native Git's exact newTreeHex!
	fwdRep, err := ApplyWire(ctx, TreeTargetSource(baseTree, reader), reader, patchWire, DefaultApplyOptions())
	if err != nil {
		t.Fatalf("ApplyWire forward failed: %v", err)
	}
	fwdRes, err := InstallTree(ctx, object.SHA1, baseTree, reader, reader, fwdRep)
	if err != nil {
		t.Fatalf("InstallTree forward failed: %v", err)
	}
	if fwdRes.RootID.String() != newTreeHex {
		t.Fatalf("forward RootID = %s, want native Git %s", fwdRes.RootID, newTreeHex)
	}

	// 2. Reverse ApplyWire + InstallTree MUST match native Git's exact baseTreeHex!
	revOpts := DefaultApplyOptions()
	revOpts.Reverse = true
	revRep, err := ApplyWire(ctx, TreeTargetSource(fwdRes.Tree, reader), reader, patchWire, revOpts)
	if err != nil {
		t.Fatalf("ApplyWire reverse failed: %v", err)
	}
	revRes, err := InstallTree(ctx, object.SHA1, fwdRes.Tree, reader, reader, revRep)
	if err != nil {
		t.Fatalf("InstallTree reverse failed: %v", err)
	}
	if revRes.RootID.String() != baseTreeHex {
		t.Fatalf("reverse RootID = %s, want native Git %s", revRes.RootID, baseTreeHex)
	}

	// 3. Context reduction (`git apply -C1`), `--whitespace=fix`, `--ignore-space-change`, and `--3way` parity!
	wsPatch := []byte(
		"diff --git a/doc.txt b/doc.txt\n" +
			"--- a/doc.txt\n" +
			"+++ b/doc.txt\n" +
			"@@ -1,5 +1,5 @@\n" +
			" hdr1\n" +
			" hdr 2\n" +
			"-mid old\n" +
			"+ \tmid_fixed   \n" +
			" ftr1\n" +
			" ftr2\n",
	)
	shiftedDoc := []byte("PREAMBLE\nDIFF_HDR1\nhdr \t 2\nmid   old\nftr1\nDIFF_FTR2\n")
	writeOracleFile(t, repo, "doc.txt", shiftedDoc, 0o644)
	patchFile := filepath.Join(t.TempDir(), "ws.patch")
	if err := os.WriteFile(patchFile, wsPatch, 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repo, "apply", "-C1", "--ignore-space-change", "--whitespace=fix", patchFile)
	gitFixedBytes, err := os.ReadFile(filepath.Join(repo, "doc.txt"))
	if err != nil {
		t.Fatal(err)
	}

	goWSOpts := DefaultApplyOptions()
	goWSOpts.ReduceContext = true
	goWSOpts.MinContext = 1
	goWSOpts.WhitespaceMatch = WhitespaceMatchSpaceChange
	goWSOpts.WhitespaceAction = WhitespaceFix
	goWSOut, err := ApplyWireBytes(ctx, FileState{Path: "doc.txt", Present: true, Content: shiftedDoc}, wsPatch, goWSOpts)
	if err != nil {
		t.Fatalf("ApplyWireBytes(-C1 --ignore-space-change --whitespace=fix) failed: %v", err)
	}
	if !bytes.Equal(goWSOut.ResultContent, gitFixedBytes) {
		t.Fatalf("ApplyWireBytes bytes = %q, want native Git %q", goWSOut.ResultContent, gitFixedBytes)
	}

	// Blank-at-EOF fix parity against native Git!
	eofPatch := []byte(
		"diff --git a/eof.txt b/eof.txt\n" +
			"--- a/eof.txt\n" +
			"+++ b/eof.txt\n" +
			"@@ -1,1 +1,3 @@\n" +
			" keep\n" +
			"+added\n" +
			"+\n",
	)
	writeOracleFile(t, repo, "eof.txt", []byte("keep\n"), 0o644)
	eofPatchFile := filepath.Join(t.TempDir(), "eof.patch")
	if err := os.WriteFile(eofPatchFile, eofPatch, 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repo, "apply", "--whitespace=fix", eofPatchFile)
	gitEOFBytes, err := os.ReadFile(filepath.Join(repo, "eof.txt"))
	if err != nil {
		t.Fatal(err)
	}
	eofFixOpts := DefaultApplyOptions()
	eofFixOpts.WhitespaceAction = WhitespaceFix
	goEOFOut, err := ApplyWireBytes(ctx, FileState{Path: "eof.txt", Present: true, Content: []byte("keep\n")}, eofPatch, eofFixOpts)
	if err != nil {
		t.Fatalf("ApplyWireBytes(--whitespace=fix blank-at-EOF) failed: %v", err)
	}
	if !bytes.Equal(goEOFOut.ResultContent, gitEOFBytes) {
		t.Fatalf("ApplyWireBytes blank-at-EOF = %q, want native Git %q", goEOFOut.ResultContent, gitEOFBytes)
	}

	// 4. Native `git apply --3way` clean merge parity!
	h.Run(ctx, repo, "checkout", "-f", "HEAD~1")
	docPatch3 := h.Run(ctx, repo, "diff", "HEAD", "HEAD@{1}", "--", "doc.txt")
	// Diverge line 1 in a new commit so --3way merges cleanly!
	writeOracleFile(t, repo, "doc.txt", []byte("OURS_TOP\nhdr2\nmid_old\nftr1\nftr2\n"), 0o644)
	h.Run(ctx, repo, "add", "doc.txt")
	h.Run(ctx, repo, "commit", "-m", "ours-diverge")
	p3File := filepath.Join(t.TempDir(), "3way.patch")
	if err := os.WriteFile(p3File, docPatch3, 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repo, "apply", "--3way", p3File)
	git3WayBytes, err := os.ReadFile(filepath.Join(repo, "doc.txt"))
	if err != nil {
		t.Fatal(err)
	}

	o3 := DefaultApplyOptions()
	o3.ThreeWay.Policy = ThreeWayFirst
	o3.ThreeWay.Merger = newTestThreeWayMerger()
	rep3, err := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"doc.txt": {Present: true, Content: []byte("OURS_TOP\nhdr2\nmid_old\nftr1\nftr2\n")},
	}), reader, docPatch3, o3)
	if err != nil {
		t.Fatalf("ApplyWire(--3way) failed: %v", err)
	}
	if !bytes.Equal(rep3.Paths[0].ResultContent, git3WayBytes) {
		t.Fatalf("ApplyWire(--3way) = %q, want native Git %q", rep3.Paths[0].ResultContent, git3WayBytes)
	}
}

func loadOracleObjectsIntoReader(t *testing.T, ctx context.Context, h *testoracle.Harness, repo string) *testObjectReader {
	t.Helper()
	r := newTestObjectReader(object.SHA1)
	list := strings.TrimSpace(string(h.Run(ctx, repo, "cat-file", "--batch-check=%(objectname) %(objecttype)", "--batch-all-objects")))
	for line := range strings.SplitSeq(list, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		id, err := object.ParseID(object.SHA1, fields[0])
		if err != nil {
			t.Fatal(err)
		}
		raw := h.Run(ctx, repo, "cat-file", fields[1], fields[0])
		switch fields[1] {
		case "blob":
			r.objects[id] = mustMemBlob(object.SHA1, raw)
		case "tree":
			tr, err := object.NewLazyObject(id, object.KindTree, object.NewBytesContent(raw), r)
			if err != nil {
				t.Fatal(err)
			}
			r.objects[id] = tr
		}
	}
	return r
}
