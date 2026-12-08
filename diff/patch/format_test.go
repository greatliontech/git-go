package patch

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestFormatHeadersModesMovementRewriteAndIndex(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-header",
		"REQ-patch-prefix",
		"REQ-patch-modes",
		"REQ-patch-movement",
		"REQ-patch-rewrite",
		"REQ-patch-index",
		"REQ-patch-full-index",
		"REQ-patch-labels",
		"REQ-patch-hunk-header",
		"REQ-patch-hunk-lines",
		"REQ-patch-no-newline",
		"REQ-patch-no-empty-section",
		"REQ-patch-binary-notice",
	)

	ctx := context.Background()
	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")

	// 1. Creation: diff --git a/file with space.txt b/file with space.txt, new file mode, index 0000000..1111111 (no trailing mode), --- /dev/null (no tab), +++ b/file with space.txt\t
	addFP := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusAdded,
			Old:    diff.Side{Present: false, Path: "file with space.txt"},
			New:    diff.Side{Present: true, Path: "file with space.txt", Mode: object.ModeExecutable, ID: id1},
		},
		Hunks: []Hunk{{
			OldStart: 0, OldCount: 0,
			NewStart: 1, NewCount: 1,
			Lines: []HunkLine{{Kind: LineAdded, NewIndex: 0, Text: "hello", HasNewline: false}},
		}},
	}
	addOpts := DefaultRenderOptions()
	addOpts.QuotePath = false
	addOut, err := FormatFilePatch(ctx, addFP, addOpts)
	if err != nil {
		t.Fatalf("FormatFilePatch(added) failed: %v", err)
	}
	wantAdd := "diff --git a/file with space.txt b/file with space.txt\n" +
		"new file mode 100755\n" +
		"index 0000000..1111111\n" +
		"--- /dev/null\n" +
		"+++ b/file with space.txt\t\n" +
		"@@ -0,0 +1 @@\n" +
		"+hello\n" +
		"\\ No newline at end of file\n"
	if string(addOut) != wantAdd {
		t.Fatalf("added output mismatch:\ngot:\n%s\nwant:\n%s", string(addOut), wantAdd)
	}

	// 2. Rename with mode change and equal IDs under literal zero RenderOptions{} (empty SrcPrefix/DstPrefix, QuotePath: false, CompressionLevel: 0): omits index line, retains old mode / new mode and similarity / rename headers even with 0 hunks.
	renFP := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusRenamed,
			Score:  diff.RawAdapterGitScore(100),
			Old:    diff.Side{Present: true, Path: "old.sh", Mode: object.ModeRegular, ID: id1},
			New:    diff.Side{Present: true, Path: "new.sh", Mode: object.ModeExecutable, ID: id1},
		},
	}
	renOut, err := FormatFilePatch(ctx, renFP, RenderOptions{})
	if err != nil {
		t.Fatalf("FormatFilePatch(rename) failed: %v", err)
	}
	wantRen := "diff --git old.sh new.sh\n" +
		"old mode 100644\n" +
		"new mode 100755\n" +
		"similarity index 100%\n" +
		"rename from old.sh\n" +
		"rename to new.sh\n"
	if string(renOut) != wantRen {
		t.Fatalf("rename output mismatch:\ngot:\n%s\nwant:\n%s", string(renOut), wantRen)
	}

	// 3. Copy with content modification and FullIndex (emits full 40-hex index with mode because modes are equal).
	copyFP := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusCopied,
			Score:  diff.RawAdapterGitScore(85),
			Old:    diff.Side{Present: true, Path: "src.txt", Mode: object.ModeRegular, ID: id1},
			New:    diff.Side{Present: true, Path: "dst.txt", Mode: object.ModeRegular, ID: id2},
		},
		Hunks: []Hunk{{
			OldStart: 1, OldCount: 2,
			NewStart: 1, NewCount: 2,
			Heading: "fn main()",
			Lines: []HunkLine{
				{Kind: LineContext, OldIndex: 0, NewIndex: 0, Text: "ctx\n", HasNewline: true},
				{Kind: LineRemoved, OldIndex: 1, NewIndex: -1, Text: "old\n", HasNewline: true},
				{Kind: LineAdded, OldIndex: -1, NewIndex: 1, Text: "new\n", HasNewline: true},
			},
		}},
	}
	copyOpts := DefaultRenderOptions()
	copyOpts.SrcPrefix = "o/"
	copyOpts.DstPrefix = "w/"
	copyOpts.FullIndex = true
	copyOut, err := FormatFilePatch(ctx, copyFP, copyOpts)
	if err != nil {
		t.Fatalf("FormatFilePatch(copy) failed: %v", err)
	}
	wantCopy := "diff --git o/src.txt w/dst.txt\n" +
		"similarity index 85%\n" +
		"copy from src.txt\n" +
		"copy to dst.txt\n" +
		"index " + id1.String() + ".." + id2.String() + " 100644\n" +
		"--- o/src.txt\n" +
		"+++ w/dst.txt\n" +
		"@@ -1,2 +1,2 @@ fn main()\n" +
		" ctx\n" +
		"-old\n" +
		"+new\n"
	if string(copyOut) != wantCopy {
		t.Fatalf("copy output mismatch:\ngot:\n%s\nwant:\n%s", string(copyOut), wantCopy)
	}

	// 4. Complete rewrite emits dissimilarity index and single whole-old/whole-new hunk.
	rewFP := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusModified,
			Score:  diff.RawAdapterGitScore(92),
			Old:    diff.Side{Present: true, Path: "rew.txt", Mode: object.ModeRegular, ID: id1},
			New:    diff.Side{Present: true, Path: "rew.txt", Mode: object.ModeRegular, ID: id2},
		},
		IsRewrite:                   true,
		RewriteDissimilarityPercent: 92,
		Hunks: []Hunk{{
			OldStart: 1, OldCount: 2,
			NewStart: 1, NewCount: 1,
			Lines: []HunkLine{
				{Kind: LineRemoved, OldIndex: 0, Text: "a1\n", HasNewline: true},
				{Kind: LineRemoved, OldIndex: 1, Text: "a2\n", HasNewline: true},
				{Kind: LineAdded, NewIndex: 0, Text: "b1\n", HasNewline: true},
			},
		}},
	}
	rewOut, err := FormatFilePatch(ctx, rewFP, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("FormatFilePatch(rewrite) failed: %v", err)
	}
	wantRew := "diff --git a/rew.txt b/rew.txt\n" +
		"dissimilarity index 92%\n" +
		"index 1111111..2222222 100644\n" +
		"--- a/rew.txt\n" +
		"+++ b/rew.txt\n" +
		"@@ -1,2 +1 @@\n" +
		"-a1\n" +
		"-a2\n" +
		"+b1\n"
	if string(rewOut) != wantRew {
		t.Fatalf("rewrite output mismatch:\ngot:\n%s\nwant:\n%s", string(rewOut), wantRew)
	}

	// 5. Content-only modification with 0 hunks (suppressed by whitespace/ignore-lines) emits no section (REQ-patch-no-empty-section).
	emptyModFP := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "ws.txt", Mode: object.ModeRegular, ID: id1},
			New:    diff.Side{Present: true, Path: "ws.txt", Mode: object.ModeRegular, ID: id2},
		},
	}
	emptyOut, err := FormatFilePatch(ctx, emptyModFP, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("FormatFilePatch(emptyMod) failed: %v", err)
	}
	if len(emptyOut) != 0 {
		t.Fatalf("expected empty output for suppressed content-only modification, got %q", string(emptyOut))
	}

	// 6. Binary notice with absent old side uses /dev/null in notice and diff --git uses prefixed paths (REQ-patch-binary-notice, REQ-patch-header).
	binNoticeFP := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusAdded,
			Old:    diff.Side{Present: false, Path: "img.png"},
			New:    diff.Side{Present: true, Path: "img.png", Mode: object.ModeRegular, ID: id2},
		},
		IsBinary:     true,
		BinaryNotice: true,
	}
	binOut, err := FormatFilePatch(ctx, binNoticeFP, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("FormatFilePatch(binaryNotice) failed: %v", err)
	}
	wantBin := "diff --git a/img.png b/img.png\n" +
		"new file mode 100644\n" +
		"index 0000000..2222222\n" +
		"Binary files /dev/null and b/img.png differ\n"
	if string(binOut) != wantBin {
		t.Fatalf("binary notice mismatch:\ngot:\n%s\nwant:\n%s", string(binOut), wantBin)
	}

	// 7. RelativePrefix strips leading subdirectory from patch labels (REQ-patch-prefix).
	relFP := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "sub/dir/file.txt", Mode: object.ModeRegular, ID: id1},
			New:    diff.Side{Present: true, Path: "sub/dir/file.txt", Mode: object.ModeRegular, ID: id2},
		},
		Hunks: []Hunk{{
			OldStart: 1, OldCount: 1,
			NewStart: 1, NewCount: 1,
			Lines: []HunkLine{
				{Kind: LineRemoved, OldIndex: 0, NewIndex: -1, Text: "alpha\n", HasNewline: true},
				{Kind: LineAdded, OldIndex: -1, NewIndex: 0, Text: "beta\n", HasNewline: true},
			},
		}},
	}
	relOpts := DefaultRenderOptions()
	relOpts.RelativePrefix = "sub/"
	relOut, err := FormatFilePatch(ctx, relFP, relOpts)
	if err != nil {
		t.Fatalf("FormatFilePatch(RelativePrefix) failed: %v", err)
	}
	wantRel := "diff --git a/dir/file.txt b/dir/file.txt\n" +
		"index 1111111..2222222 100644\n" +
		"--- a/dir/file.txt\n" +
		"+++ b/dir/file.txt\n" +
		"@@ -1 +1 @@\n" +
		"-alpha\n" +
		"+beta\n"
	if string(relOut) != wantRel {
		t.Fatalf("relative prefix output mismatch:\ngot:\n%s\nwant:\n%s", string(relOut), wantRel)
	}
}

func TestSuppressBlankEmpty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-blank-empty",
	)

	ctx := context.Background()
	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")

	fp := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: id1},
			New:    diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: id2},
		},
		Hunks: []Hunk{{
			OldStart: 1, OldCount: 3,
			NewStart: 1, NewCount: 3,
			Lines: []HunkLine{
				{Kind: LineContext, OldIndex: 0, NewIndex: 0, Text: "\n", HasNewline: true},
				{Kind: LineRemoved, OldIndex: 1, NewIndex: -1, Text: "old\n", HasNewline: true},
				{Kind: LineAdded, OldIndex: -1, NewIndex: 1, Text: "new\n", HasNewline: true},
				{Kind: LineContext, OldIndex: 2, NewIndex: 2, Text: "keep\n", HasNewline: true},
			},
		}},
	}
	renderOpts := DefaultRenderOptions()
	renderOpts.SuppressBlankEmpty = true
	out, err := FormatFilePatch(ctx, fp, renderOpts)
	if err != nil {
		t.Fatalf("FormatFilePatch failed: %v", err)
	}
	want := "diff --git a/a.txt b/a.txt\n" +
		"index 1111111..2222222 100644\n" +
		"--- a/a.txt\n" +
		"+++ b/a.txt\n" +
		"@@ -1,3 +1,3 @@\n" +
		"\n" +
		"-old\n" +
		"+new\n" +
		" keep\n"
	if string(out) != want {
		t.Fatalf("output mismatch:\ngot:\n%s\nwant:\n%s", string(out), want)
	}

	parseOpts := DefaultParseOptions()
	parseOpts.SuppressBlankEmpty = true
	parsed, err := Parse(ctx, out, parseOpts)
	if err != nil {
		t.Fatalf("Parse(SuppressBlankEmpty) failed: %v", err)
	}
	if len(parsed.Files) != 1 || len(parsed.Files[0].Hunks) != 1 || parsed.Files[0].Hunks[0].Lines[0].Text != "\n" {
		t.Fatalf("unexpected parsed blank-empty context line: %+v", parsed.Files)
	}
}

func TestRenderProjectionScoreConversionAndModifiedWire(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-render-projection",
		"REQ-patch-score-conversion",
		"REQ-patch-modified-render",
		"REQ-patch-partial",
		"REQ-patch-precedence",
		"REQ-patch-success",
		"REQ-patch-live",
		"REQ-patch-finite",
	)

	ctx := context.Background()
	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")

	// Foreign score scheme without ScoreConverter fails with diff.ErrCapabilityUnavailable; with converter, projects into [0,100] (REQ-patch-score-conversion, REQ-patch-render-projection).
	foreignFP := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusRenamed,
			Score: diff.Score{
				Value:      750,
				Scheme:     "custom_permille",
				Provenance: diff.ScoreProvenanceDetected,
			},
			Old: diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: id1},
			New: diff.Side{Present: true, Path: "b.txt", Mode: object.ModeRegular, ID: id1},
		},
	}
	if _, err := FormatFilePatch(ctx, foreignFP, DefaultRenderOptions()); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected diff.ErrCapabilityUnavailable for foreign score without converter, got %v", err)
	}
	convOpts := DefaultRenderOptions()
	convOpts.ScoreConverter = diff.ScoreConverterFunc(func(s diff.Score) (int, error) {
		return (s.Value * 60000) / 1000, nil
	})
	convOut, err := FormatFilePatch(ctx, foreignFP, convOpts)
	if err != nil {
		t.Fatalf("FormatFilePatch with ScoreConverter failed: %v", err)
	}
	if !strings.Contains(string(convOut), "similarity index 75%\n") {
		t.Fatalf("expected similarity index 75%%, got:\n%s", string(convOut))
	}

	// Out-of-range converted score fails with ErrInvalidPatchOptions (distinct from diff.ErrInvalidComparisonOptions).
	badConvOpts := DefaultRenderOptions()
	badConvOpts.ScoreConverter = diff.ScoreConverterFunc(func(s diff.Score) (int, error) {
		return 65000, nil
	})
	if _, err := FormatFilePatch(ctx, foreignFP, badConvOpts); !errors.Is(err, ErrInvalidPatchOptions) || errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions (distinct from diff.ErrInvalidComparisonOptions) for score > 60000, got %v", err)
	}

	// Modified FromWire patch uses canonical generation for the entire replacement, refusing insufficient metadata (REQ-patch-modified-render).
	rawWire := []byte("Lead line\ndiff --git a/f.txt b/f.txt\nindex 1111111..2222222 100644\n--- a/f.txt\n+++ b/f.txt\n@@ -1 +1 @@\n-old\n+new\n")
	parsed, err := Parse(ctx, rawWire, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if parsed.LeadingText != "Lead line\n" {
		t.Fatalf("expected LeadingText %q on parsed patch, got %q", "Lead line\n", parsed.LeadingText)
	}
	// Mutating a hunk field directly WITHOUT manually setting Modified=true is detected automatically and triggers canonical generation; requesting FullIndex when only abbreviated IDs are known fails.
	modPatch := parsed
	modPatch.Files = append([]FilePatch(nil), parsed.Files...)
	modPatch.Files[0].Hunks = append([]Hunk(nil), parsed.Files[0].Hunks...)
	modPatch.Files[0].Hunks[0].Lines = append([]HunkLine(nil), parsed.Files[0].Hunks[0].Lines...)
	modPatch.Files[0].Hunks[0].Lines[1].Text = "updated\n"
	fullIdxOpts := DefaultRenderOptions()
	fullIdxOpts.FullIndex = true
	if _, err := Format(ctx, modPatch, fullIdxOpts); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions when FullIndex requested on modified abbreviated wire patch, got %v", err)
	}
	// With abbreviated index, canonical replacement succeeds even without Modified=true.
	modOut, err := Format(ctx, modPatch, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format modified wire patch failed: %v", err)
	}
	if !strings.Contains(string(modOut), "+updated\n") {
		t.Fatalf("expected canonical replacement to contain +updated, got:\n%s", string(modOut))
	}

	// Replacing a parsed wire patch's Files slice with an unsealed FilePatch is also detected as modified without setting Modified=true.
	replacedFilesPatch := parsed
	replacedFilesPatch.Files = []FilePatch{{
		Diff: diff.TreeDifference{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "f.txt", Mode: object.ModeRegular},
			New:    diff.Side{Present: true, Path: "f.txt", Mode: object.ModeRegular},
		},
		OldAbbrev: "3333333",
		NewAbbrev: "4444444",
		Hunks: []Hunk{{
			OldStart: 1, OldCount: 1, NewStart: 1, NewCount: 1,
			Lines: []HunkLine{
				{Kind: LineRemoved, Text: "old\n", HasNewline: true},
				{Kind: LineAdded, Text: "replaced\n", HasNewline: true},
			},
		}},
	}}
	replacedOut, err := Format(ctx, replacedFilesPatch, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format replacedFilesPatch failed: %v", err)
	}
	if !strings.Contains(string(replacedOut), "+replaced\n") || strings.Contains(string(replacedOut), "Lead line\n") {
		t.Fatalf("expected canonical output for replaced Files slice, got:\n%s", string(replacedOut))
	}

	// Mutating a parsed binary FilePatch's payload directly without setting Modified=true re-encodes the binary payload rather than replaying stale PreservedLines, including at CompressionLevel 0 (uncompressed DEFLATE store blocks).
	binOrig := []byte{0x00, 0x01, 0x02, 0x03}
	binNext := []byte{0x00, 0x04, 0x05, 0x06, 0x07}
	binOldSide, _ := makeSide("b.bin", object.ModeRegular, binOrig)
	binNewSide, _ := makeSide("b.bin", object.ModeRegular, binNext)
	binBuildOpts := DefaultBuildOptions()
	binBuildOpts.Render.BinaryPayload = true
	builtBin, err := Build(ctx, []diff.TreeDifference{{
		Status: diff.StatusModified, Old: binOldSide, New: binNewSide,
	}}, binBuildOpts)
	if err != nil {
		t.Fatalf("Build binary failed: %v", err)
	}
	binRenderOpts := DefaultRenderOptions()
	binRenderOpts.BinaryPayload = true
	binRenderOpts.FullIndex = true
	binWire, err := Format(ctx, builtBin, binRenderOpts)
	if err != nil {
		t.Fatalf("Format binary failed: %v", err)
	}
	parsedBin, err := Parse(ctx, binWire, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse binary failed: %v", err)
	}
	mutBinFP := parsedBin.Files[0]
	mutBinFP.Binary.Forward.Data = []byte{0x00, 0x99, 0x88, 0x77, 0x66}
	levelZeroOpts := RenderOptions{
		SrcPrefix:        DefaultSrcPrefix,
		DstPrefix:        DefaultDstPrefix,
		QuotePath:        true,
		BinaryPayload:    true,
		FullIndex:        true,
		CompressionLevel: 0,
	}
	mutBinOut, err := FormatFilePatch(ctx, mutBinFP, levelZeroOpts)
	if err != nil {
		t.Fatalf("FormatFilePatch mutated binary failed: %v", err)
	}
	reparsedMutBin, err := Parse(ctx, mutBinOut, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse mutated binary output failed: %v", err)
	}
	if !bytes.Equal(reparsedMutBin.Files[0].Binary.Forward.Data, mutBinFP.Binary.Forward.Data) {
		t.Fatalf("mutated binary payload round-trip mismatch: got %x, want %x", reparsedMutBin.Files[0].Binary.Forward.Data, mutBinFP.Binary.Forward.Data)
	}

	// Error precedence: invalid options > format mismatch > zero ID > canceled context (REQ-patch-precedence).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	sSHA1, _ := makeSide("a.txt", object.ModeRegular, []byte("a\n"))
	bSHA256 := newTestBlob(object.SHA256, []byte("b\n"))
	sSHA256 := diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: bSHA256.ID(), Entry: &testEntry{
		format: object.SHA256, name: "a.txt", mode: object.ModeRegular, targetID: bSHA256.ID(), targetObj: bSHA256,
	}}

	// 1. Invalid options beat format mismatch and canceled context.
	_, err = Build(canceledCtx, []diff.TreeDifference{{
		Status: diff.StatusModified, Old: sSHA1, New: sSHA256,
	}}, BuildOptions{
		Content: content.Options{Lines: lines.Options{ContextLines: -1}},
	})
	if !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("precedence 1 (invalid options): got %v, want ErrInvalidPatchOptions", err)
	}

	// 2. Format mismatch beats zero ID and canceled context.
	_, err = Build(canceledCtx, []diff.TreeDifference{{
		Status: diff.StatusModified, Old: sSHA1, New: sSHA256,
	}}, DefaultBuildOptions())
	if !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("precedence 2 (format mismatch): got %v, want ErrFormatMismatch", err)
	}

	// 3. Zero ID on present side without SideContent beats canceled context.
	_, err = Build(canceledCtx, []diff.TreeDifference{{
		Status: diff.StatusModified,
		Old:    diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: object.ID{}},
		New:    sSHA1,
	}}, DefaultBuildOptions())
	if !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("precedence 3 (zero ID): got %v, want ErrInvalidLookupArgument", err)
	}

	// 4. Canceled context beats object reads.
	_, err = Build(canceledCtx, []diff.TreeDifference{{
		Status: diff.StatusModified, Old: sSHA1, New: sSHA1,
	}}, DefaultBuildOptions())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("precedence 4 (canceled context): got %v, want context.Canceled", err)
	}

	// WriteFormat stops at first failing file patch without writing subsequent sections (REQ-patch-partial).
	validFP := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "ok.txt", Mode: object.ModeRegular, ID: id1},
			New:    diff.Side{Present: true, Path: "ok.txt", Mode: object.ModeRegular, ID: id2},
		},
		Hunks: []Hunk{{
			OldStart: 1, OldCount: 1, NewStart: 1, NewCount: 1,
			Lines: []HunkLine{{Kind: LineRemoved, OldIndex: 0, Text: "a\n", HasNewline: true}, {Kind: LineAdded, NewIndex: 0, Text: "b\n", HasNewline: true}},
		}},
	}
	var partialBuf bytes.Buffer
	err = WriteFormat(ctx, &partialBuf, Patch{
		Files: []FilePatch{foreignFP, validFP},
	}, DefaultRenderOptions())
	if !errors.Is(err, diff.ErrCapabilityUnavailable) || partialBuf.Len() != 0 {
		t.Fatalf("expected WriteFormat to fail on first section with 0 bytes written, got err=%v len=%d", err, partialBuf.Len())
	}
}

func TestFormatFilePatchNullIDBinaryEmitsNotice(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	nullID, _ := object.SHA1.NullID()
	fp := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "doc.bin", Mode: object.ModeRegular, ID: nullID},
			New:    diff.Side{Present: true, Path: "doc.bin", Mode: object.ModeRegular, ID: nullID},
		},
		IsBinary: true,
	}
	out, err := FormatFilePatch(ctx, fp, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("FormatFilePatch NullID binary failed: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, "Binary files a/doc.bin and b/doc.bin differ\n") {
		t.Fatalf("expected binary notice for NullID binary pair, got:\n%s", s)
	}
	if strings.Contains(s, "\nindex ") {
		t.Fatalf("expected no index line when both sides have NullID, got:\n%s", s)
	}
}

func TestPropertyFormatHunkHeaderAndLabels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-hunk-header",
		"REQ-patch-prefix",
		"REQ-patch-labels",
	)

	ctx := context.Background()
	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")

	rapid.Check(t, func(rt *rapid.T) {
		oldStart := rapid.IntRange(0, 50).Draw(rt, "oldStart")
		oldCount := rapid.IntRange(0, 10).Draw(rt, "oldCount")
		newStart := rapid.IntRange(0, 50).Draw(rt, "newStart")
		newCount := rapid.IntRange(0, 10).Draw(rt, "newCount")
		heading := rapid.StringMatching(`[a-zA-Z0-9_() ]{0,16}`).Draw(rt, "heading")

		hdr := FormatHunkHeader(oldStart, oldCount, newStart, newCount, heading)
		if !strings.HasPrefix(hdr, "@@ -") || !strings.HasSuffix(hdr, "\n") {
			rt.Fatalf("malformed FormatHunkHeader: %q", hdr)
		}
		if oldCount == 1 && strings.Contains(strings.Split(hdr, " ")[1], ",") {
			rt.Fatalf("expected omitted ',1' on old range in %q", hdr)
		}
		if newCount == 1 && strings.Contains(strings.Split(hdr, " ")[2], ",") {
			rt.Fatalf("expected omitted ',1' on new range in %q", hdr)
		}

		subDir := rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "subDir")
		base := rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "base")
		hasSpace := rapid.Bool().Draw(rt, "hasSpace")
		fileName := base + ".txt"
		if hasSpace {
			fileName = base + " space.txt"
		}
		fullPath := subDir + "/" + fileName

		fp := FilePatch{
			Diff: diff.TreeDifference{
				Status: diff.StatusModified,
				Old:    diff.Side{Present: true, Path: fullPath, Mode: object.ModeRegular, ID: id1},
				New:    diff.Side{Present: true, Path: fullPath, Mode: object.ModeRegular, ID: id2},
			},
			Hunks: []Hunk{{
				OldStart: 1, OldCount: 1,
				NewStart: 1, NewCount: 1,
				Lines: []HunkLine{
					{Kind: LineRemoved, OldIndex: 0, NewIndex: -1, Text: "x\n", HasNewline: true},
					{Kind: LineAdded, OldIndex: -1, NewIndex: 0, Text: "y\n", HasNewline: true},
				},
			}},
		}
		opts := DefaultRenderOptions()
		opts.RelativePrefix = subDir + "/"
		opts.QuotePath = false
		out, err := FormatFilePatch(ctx, fp, opts)
		if err != nil {
			rt.Fatalf("FormatFilePatch: %v", err)
		}
		s := string(out)
		wantFirstLine := "diff --git a/" + fileName + " b/" + fileName + "\n"
		if !strings.HasPrefix(s, wantFirstLine) {
			rt.Fatalf("FormatFilePatch header = %q, want prefix %q", s, wantFirstLine)
		}
		wantPlusLabel := "+++ b/" + fileName + "\n"
		if hasSpace {
			wantPlusLabel = "+++ b/" + fileName + "\t\n"
		}
		if !strings.Contains(s, wantPlusLabel) {
			rt.Fatalf("FormatFilePatch missing %q in:\n%s", wantPlusLabel, s)
		}
	})
}

func TestFormatDetectsZeroFileAndGranularFieldMutationsOnParsedPatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Non-empty commentary patch with 0 files: mutating Patch metadata switches to canonical empty output.
	commentary := []byte("From someone\nSubject: [PATCH] commentary only\n\nNo diff sections.\n")
	pZero, err := Parse(ctx, commentary, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse(commentary): %v", err)
	}
	unchangedOut, err := Format(ctx, pZero, DefaultRenderOptions())
	if err != nil || !bytes.Equal(unchangedOut, commentary) {
		t.Fatalf("Format(unchanged commentary) = (%q, %v), want exact commentary", unchangedOut, err)
	}
	pZeroMut := pZero
	pZeroMut.Format = object.SHA256
	if out, err := Format(ctx, pZeroMut, DefaultRenderOptions()); err != nil || len(out) != 0 {
		t.Fatalf("Format(mutated 0-file Patch) = (%q, %v), want empty canonical output", out, err)
	}

	// 2. Parsed patch with LeadingText + 1 file, then clearing Files and PreservedWireBytes: must emit empty output, not stale LeadingText.
	wireWithLead := []byte("leading prose\n" +
		"diff --git a/f.txt b/f.txt\n" +
		"index 1111111..2222222 100644\n" +
		"--- a/f.txt\n" +
		"+++ b/f.txt\n" +
		"@@ -1 +1 @@\n" +
		"-old\n" +
		"+new\n")
	parsed, err := Parse(ctx, wireWithLead, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse(wireWithLead): %v", err)
	}
	cleared := parsed
	cleared.PreservedWireBytes = nil
	cleared.Files = nil
	if out, err := Format(ctx, cleared, DefaultRenderOptions()); err != nil || len(out) != 0 {
		t.Fatalf("Format(cleared Files) = (%q, %v), want empty canonical output", out, err)
	}

	// 2b. Dropping Files while keeping unsealed PreservedWireBytes (or forging PreservedWireBytes on a FromWire 0-file patch) must also emit empty canonical output.
	droppedKeepWire := parsed
	droppedKeepWire.Files = nil
	droppedKeepWire.LeadingText = string(droppedKeepWire.PreservedWireBytes)
	droppedKeepWire.TrailingText = ""
	if out, err := Format(ctx, droppedKeepWire, DefaultRenderOptions()); err != nil || len(out) != 0 {
		t.Fatalf("Format(dropped Files keeping PreservedWireBytes) = (%q, %v), want empty canonical output", out, err)
	}
	forgedZero := pZero
	forgedZero.PreservedWireBytes = []byte("forged\n")
	forgedZero.LeadingText = "forged\n"
	if out, err := Format(ctx, forgedZero, DefaultRenderOptions()); err != nil || len(out) != 0 {
		t.Fatalf("Format(forged PreservedWireBytes on FromWire 0-file patch) = (%q, %v), want empty canonical output", out, err)
	}

	// 2c. Mutating Side.Entry.Object() presence on a reconstructed parsed patch triggers canonical rendering.
	oldBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("old\n"))
	if err != nil {
		t.Fatal(err)
	}
	newBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("new\n"))
	if err != nil {
		t.Fatal(err)
	}
	oldEntWithObj, err := object.NewEntry("f.txt", object.ModeRegular, oldBlob)
	if err != nil {
		t.Fatal(err)
	}
	newEntWithObj, err := object.NewEntry("f.txt", object.ModeRegular, newBlob)
	if err != nil {
		t.Fatal(err)
	}
	builtRecon, err := Build(ctx, []diff.TreeDifference{{
		Status: diff.StatusModified,
		Path:   "f.txt",
		Old: diff.Side{
			Present: true,
			Path:    "f.txt",
			Mode:    object.ModeRegular,
			ID:      oldBlob.ID(),
			Entry:   oldEntWithObj,
		},
		New: diff.Side{
			Present: true,
			Path:    "f.txt",
			Mode:    object.ModeRegular,
			ID:      newBlob.ID(),
			Entry:   newEntWithObj,
		},
	}}, DefaultBuildOptions())
	if err != nil {
		t.Fatalf("Build(recon): %v", err)
	}
	builtBytes, err := Format(ctx, builtRecon, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format(builtRecon): %v", err)
	}
	reconMeta := ExtractReconstructionMetadata(builtRecon)
	reconWire := append([]byte("leading prose\n"), builtBytes...)
	reconParsed, err := Parse(ctx, reconWire, ParseOptions{Format: object.SHA1, Reconstruction: &reconMeta})
	if err != nil {
		t.Fatalf("Parse(recon): %v", err)
	}
	reconMut := reconParsed
	reconMut.Files = append([]FilePatch(nil), reconMut.Files...)
	reconMut.Files[0].Diff.Old.Entry = objectlessPatchEntry{
		fmt:  object.SHA1,
		name: "f.txt",
		mode: object.ModeRegular,
		id:   oldBlob.ID(),
	}
	if out, err := Format(ctx, reconMut, DefaultRenderOptions()); err != nil || bytes.HasPrefix(out, []byte("leading prose\n")) {
		t.Fatalf("Format(Side.Entry.Object mutation) = (%q, %v), want canonical regeneration without leading prose", out, err)
	}

	// 3. Mutating HunkLine.OldIndex, LineDiff, Binary metadata, or Side.Entry on a parsed FilePatch triggers canonical rendering (omitting LeadingText).
	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	gitlinkEnt, err := object.NewGitlink(object.SHA1, "f.txt", id1)
	if err != nil {
		t.Fatal(err)
	}
	mutations := []struct {
		name   string
		mutate func(p *Patch)
	}{
		{
			name: "HunkLine.OldIndex",
			mutate: func(p *Patch) {
				p.Files[0].Hunks = append([]Hunk(nil), p.Files[0].Hunks...)
				p.Files[0].Hunks[0].Lines = append([]HunkLine(nil), p.Files[0].Hunks[0].Lines...)
				p.Files[0].Hunks[0].Lines[0].OldIndex = 99
			},
		},
		{
			name: "FilePatch.LineDiff",
			mutate: func(p *Patch) {
				p.Files[0].LineDiff = lines.Result{OldLines: []lines.Line{{Raw: "old\n"}}}
			},
		},
		{
			name: "FilePatch.Binary.Forward.DeclaredSize",
			mutate: func(p *Patch) {
				p.Files[0].Binary.Forward.DeclaredSize = 7
			},
		},
		{
			name: "FilePatch.Diff.Old.Entry",
			mutate: func(p *Patch) {
				p.Files[0].Diff.Old.Entry = gitlinkEnt
			},
		},
	}
	for _, tc := range mutations {
		cp, err := Parse(ctx, wireWithLead, DefaultParseOptions())
		if err != nil {
			t.Fatal(err)
		}
		tc.mutate(&cp)
		out, err := Format(ctx, cp, DefaultRenderOptions())
		if err != nil {
			t.Fatalf("Format(%s): %v", tc.name, err)
		}
		if bytes.HasPrefix(out, []byte("leading prose\n")) {
			t.Fatalf("Format(%s) replayed stale PreservedWireBytes:\n%s", tc.name, out)
		}
	}
}

type objectlessPatchEntry struct {
	fmt  object.Format
	name string
	mode object.Mode
	id   object.ID
}

func (e objectlessPatchEntry) Format() object.Format         { return e.fmt }
func (e objectlessPatchEntry) Name() string                  { return e.name }
func (e objectlessPatchEntry) Mode() object.Mode             { return e.mode }
func (e objectlessPatchEntry) TargetID() object.ID           { return e.id }
func (e objectlessPatchEntry) Object() (object.Object, bool) { return nil, false }

func TestFormatDetectsBit63PairMutationsAndSplitHalfModified(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	wireWithLead := []byte("leading prose\n" +
		"diff --git a/file.txt b/file.txt\n" +
		"index 1111111..2222222 100644\n" +
		"--- a/file.txt\n" +
		"+++ b/file.txt\n" +
		"@@ -1,2 +1,2 @@\n" +
		" keep\n" +
		"-old\n" +
		"+new\n")

	pairMutations := []struct {
		name      string
		mutate    func(p *Patch)
		expectErr error
	}{
		{
			name: "OldSize_NewSize_bit63",
			mutate: func(p *Patch) {
				p.Files[0].OldSize ^= 1 << 63
				p.Files[0].NewSize ^= 1 << 63
			},
		},
		{
			name: "HunkLine_OldIndex_NewIndex_bit63",
			mutate: func(p *Patch) {
				p.Files[0].Hunks = append([]Hunk(nil), p.Files[0].Hunks...)
				p.Files[0].Hunks[0].Lines = append([]HunkLine(nil), p.Files[0].Hunks[0].Lines...)
				p.Files[0].Hunks[0].Lines[0].OldIndex ^= math.MinInt
				p.Files[0].Hunks[0].Lines[0].NewIndex ^= math.MinInt
			},
		},
		{
			name: "Hunk_OldStart_OldCount_bit63",
			mutate: func(p *Patch) {
				p.Files[0].Hunks = append([]Hunk(nil), p.Files[0].Hunks...)
				p.Files[0].Hunks[0].OldStart ^= math.MinInt
				p.Files[0].Hunks[0].OldCount ^= math.MinInt
			},
			expectErr: ErrMalformedPatch,
		},
	}

	for _, tc := range pairMutations {
		cp, err := Parse(ctx, wireWithLead, DefaultParseOptions())
		if err != nil {
			t.Fatalf("Parse(%s): %v", tc.name, err)
		}
		tc.mutate(&cp)
		out, err := Format(ctx, cp, DefaultRenderOptions())
		if tc.expectErr != nil {
			if !errors.Is(err, tc.expectErr) {
				t.Fatalf("Format(%s) err = %v, want %v (out=%q)", tc.name, err, tc.expectErr, out)
			}
			continue
		}
		if err != nil {
			t.Fatalf("Format(%s): %v", tc.name, err)
		}
		if bytes.HasPrefix(out, []byte("leading prose\n")) {
			t.Fatalf("Format(%s) replayed stale PreservedWireBytes:\n%s", tc.name, out)
		}
	}

	// Setting Modified on a SplitHalves child of a reconstructed TypeChangeSplit
	// wire patch must trigger canonical regeneration rather than stale replay.
	oldBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("regular\n")))
	if err != nil {
		t.Fatal(err)
	}
	newBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("symtarget")))
	if err != nil {
		t.Fatal(err)
	}
	oldEnt, err := object.NewEntry("link", object.ModeRegular, oldBlob)
	if err != nil {
		t.Fatal(err)
	}
	newEnt, err := object.NewEntry("link", object.ModeSymlink, newBlob)
	if err != nil {
		t.Fatal(err)
	}
	builtTC, err := Build(ctx, []diff.TreeDifference{{
		Status: diff.StatusTypeChanged,
		Old:    diff.Side{Present: true, Path: "link", Mode: object.ModeRegular, ID: oldBlob.ID(), Entry: oldEnt},
		New:    diff.Side{Present: true, Path: "link", Mode: object.ModeSymlink, ID: newBlob.ID(), Entry: newEnt},
	}}, DefaultBuildOptions())
	if err != nil {
		t.Fatalf("Build(typechange): %v", err)
	}
	tcWire, err := Format(ctx, builtTC, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format(builtTC): %v", err)
	}
	meta := ExtractReconstructionMetadata(builtTC)
	opts := DefaultParseOptions()
	opts.Reconstruction = &meta
	wireWithLeadTC := append([]byte("leading prose\n"), tcWire...)
	tp, err := Parse(ctx, wireWithLeadTC, opts)
	if err != nil {
		t.Fatalf("Parse(typechange): %v", err)
	}
	if len(tp.Files) != 1 || !tp.Files[0].TypeChangeSplit || len(tp.Files[0].SplitHalves) != 2 {
		t.Fatalf("unexpected parsed typechange shape: files=%d split=%v halves=%d",
			len(tp.Files), len(tp.Files) > 0 && tp.Files[0].TypeChangeSplit, len(tp.Files[0].SplitHalves))
	}
	// Baseline unmodified replay preserves leading prose.
	unmodifiedOut, err := Format(ctx, tp, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format(unmodified typechange): %v", err)
	}
	if !bytes.HasPrefix(unmodifiedOut, []byte("leading prose\n")) {
		t.Fatalf("unmodified Format(typechange) did not preserve leading prose:\n%s", unmodifiedOut)
	}
	// Flagging SplitHalves[0].Modified must trigger canonical regeneration.
	tp.Files[0].SplitHalves[0].Modified = true
	out, err := Format(ctx, tp, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format(SplitHalves[0].Modified): %v", err)
	}
	if bytes.HasPrefix(out, []byte("leading prose\n")) {
		t.Fatalf("Format(SplitHalves[0].Modified) replayed stale PreservedWireBytes:\n%s", out)
	}
}
