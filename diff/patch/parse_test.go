package patch

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestParseOrdinaryTraditionalPrefixesAndNoPathAccess(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-read-inputs",
		"REQ-patch-read-ordinary",
		"REQ-patch-read-data",
		"REQ-patch-read-prefix",
		"REQ-patch-read-no-path-access",
		"REQ-patch-read-binary",
		"REQ-patch-read-notice",
	)

	ctx := context.Background()

	// 1. Git patch with quoted path, custom prefix, mode change, abbreviated index, and no-newline marker.
	// Also includes paths outside any repository root ("../outside/tab\tfile.txt") to verify Parse performs zero filesystem checks (REQ-patch-read-no-path-access).
	rawGit := "From 1234567890abcdef Mon Sep 17 00:00:00 2001\n" +
		"Subject: [PATCH] example\n\n" +
		"diff --git \"src/../outside/tab\\tfile.txt\" \"dst/../outside/tab\\tfile.txt\"\n" +
		"old mode 100644\n" +
		"new mode 100755\n" +
		"index 1111111..2222222\n" +
		"--- \"src/../outside/tab\\tfile.txt\"\t\n" +
		"+++ \"dst/../outside/tab\\tfile.txt\"\t\n" +
		"@@ -1,2 +1,2 @@ func demo()\n" +
		" ctx\n" +
		"-old\n" +
		"+new\n" +
		"\\ No newline at end of file\n"

	customPfxOpts := DefaultParseOptions()
	customPfxOpts.SrcPrefix = "src/"
	customPfxOpts.DstPrefix = "dst/"
	parsed, err := Parse(ctx, []byte(rawGit), customPfxOpts)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(parsed.Files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(parsed.Files))
	}
	fp := parsed.Files[0]
	if fp.Diff.Old.Path != "../outside/tab\tfile.txt" || fp.Diff.New.Path != "../outside/tab\tfile.txt" {
		t.Fatalf("unexpected decoded paths: old=%q new=%q", fp.Diff.Old.Path, fp.Diff.New.Path)
	}
	if fp.Diff.Old.Mode != object.ModeRegular || fp.Diff.New.Mode != object.ModeExecutable {
		t.Fatalf("unexpected modes: old=%o new=%o", fp.Diff.Old.Mode, fp.Diff.New.Mode)
	}
	if fp.OldAbbrev != "1111111" || fp.NewAbbrev != "2222222" || fp.Diff.Old.ID.IsSet() {
		t.Fatalf("expected abbreviated IDs without fabricating full IDs, got oldAbbrev=%q id=%v", fp.OldAbbrev, fp.Diff.Old.ID)
	}
	if len(fp.Hunks) != 1 || fp.Hunks[0].Heading != "func demo()" || len(fp.Hunks[0].Lines) != 3 {
		t.Fatalf("unexpected hunks: %+v", fp.Hunks)
	}
	if fp.Hunks[0].Lines[2].HasNewline || fp.Hunks[0].Lines[2].Text != "new" {
		t.Fatalf("expected final added line to lack newline, got %+v", fp.Hunks[0].Lines[2])
	}

	// 2. Traditional unified diff without `diff --git` header and with `-p` StripComponents (REQ-patch-read-ordinary, REQ-patch-read-prefix).
	rawTrad := "--- a/deep/nested/file.c\t2026-01-01 00:00:00 +0000\n" +
		"+++ b/deep/nested/file.c\t2026-01-01 00:00:01 +0000\n" +
		"@@ -1 +1 @@\n" +
		"-foo\n" +
		"+bar\n"
	pTrad, err := Parse(ctx, []byte(rawTrad), ParseOptions{
		StripComponents: 2,
	})
	if err != nil {
		t.Fatalf("Parse traditional unified failed: %v", err)
	}
	if len(pTrad.Files) != 1 || pTrad.Files[0].Diff.Old.Path != "nested/file.c" {
		t.Fatalf("unexpected traditional unified file: %+v", pTrad.Files)
	}

	// Zero ParseOptions{} strips 0 components (-p0 / --no-prefix).
	rawNoPfx := "diff --git plain.txt plain.txt\n--- plain.txt\n+++ plain.txt\n@@ -1 +1 @@\n-x\n+y\n"
	pNoPfx, err := Parse(ctx, []byte(rawNoPfx), ParseOptions{})
	if err != nil {
		t.Fatalf("Parse zero ParseOptions failed: %v", err)
	}
	if len(pNoPfx.Files) != 1 || pNoPfx.Files[0].Diff.Old.Path != "plain.txt" || pNoPfx.Files[0].PreservedWire.AmbiguousOldLabel {
		t.Fatalf("unexpected zero ParseOptions result: %+v (wire=%+v)", pNoPfx.Files, pNoPfx.Files[0].PreservedWire)
	}

	// Negative StripComponents and NUL/LF prefixes fail with ErrInvalidPatchOptions ahead of cancellation.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Parse(canceledCtx, []byte(rawNoPfx), ParseOptions{StripComponents: -1}); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions for StripComponents=-1, got %v", err)
	}
	if _, err := Parse(canceledCtx, []byte(rawNoPfx), ParseOptions{SrcPrefix: "bad\n"}); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions for LF in SrcPrefix, got %v", err)
	}

	// 3. Binary notice vs GIT binary patch payload (REQ-patch-read-binary, REQ-patch-read-notice).
	rawNotice := "diff --git a/bin.dat b/bin.dat\n" +
		"index 1111111..2222222 100644\n" +
		"Binary files a/bin.dat and b/bin.dat differ\n"
	pNotice, err := Parse(ctx, []byte(rawNotice), DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse binary notice failed: %v", err)
	}
	if !pNotice.Files[0].IsBinary || !pNotice.Files[0].BinaryNotice || pNotice.Files[0].HasBinaryPayload {
		t.Fatalf("expected binary notice without payload, got %+v", pNotice.Files[0])
	}

	oldBin := []byte("0123456789abcdef\x00binary-old")
	newBin := []byte("0123456789abcdef\x00binary-new")
	sOldBin, _ := makeSide("bin.dat", object.ModeRegular, oldBin)
	sNewBin, _ := makeSide("bin.dat", object.ModeRegular, newBin)
	buildBinOpts := DefaultBuildOptions()
	buildBinOpts.Render.BinaryPayload = true
	builtBin, err := Build(ctx, []diff.TreeDifference{{
		Status: diff.StatusModified, Old: sOldBin, New: sNewBin,
	}}, buildBinOpts)
	if err != nil {
		t.Fatalf("Build binary payload failed: %v", err)
	}
	renderBinOpts := DefaultRenderOptions()
	renderBinOpts.BinaryPayload = true
	binWire, err := Format(ctx, builtBin, renderBinOpts)
	if err != nil {
		t.Fatalf("Format binary payload failed: %v", err)
	}
	parsedBin, err := Parse(ctx, binWire, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse binary payload failed: %v", err)
	}
	if !parsedBin.Files[0].IsBinary || !parsedBin.Files[0].HasBinaryPayload {
		t.Fatalf("expected parsed binary payload, got %+v", parsedBin.Files[0])
	}
	gotNew, err := ApplyBinaryBody(oldBin, parsedBin.Files[0].Binary.Forward)
	if err != nil || !bytes.Equal(gotNew, newBin) {
		t.Fatalf("ApplyBinaryBody forward failed: err=%v, match=%v", err, bytes.Equal(gotNew, newBin))
	}
	gotOld, err := ApplyBinaryBody(newBin, parsedBin.Files[0].Binary.Reverse)
	if err != nil || !bytes.Equal(gotOld, oldBin) {
		t.Fatalf("ApplyBinaryBody reverse failed: err=%v, match=%v", err, bytes.Equal(gotOld, oldBin))
	}
}

func TestParseInvalidPatchesRejected(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-read-invalid", "REQ-patch-read-binary")

	ctx := context.Background()
	defOpts := DefaultParseOptions()
	cases := []struct {
		name string
		wire string
		opts ParseOptions
	}{
		{
			name: "truncated hunk body",
			wire: "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1,2 +1,2 @@\n ctx\n-old\n",
			opts: defOpts,
		},
		{
			name: "impossible hunk range 0,1",
			wire: "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -0,1 +1,1 @@\n-old\n+new\n",
			opts: defOpts,
		},
		{
			name: "misplaced no-newline marker before any line",
			wire: "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n\\ No newline at end of file\n-old\n+new\n",
			opts: defOpts,
		},
		{
			name: "duplicate no-newline marker",
			wire: "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-old\n\\ No newline at end of file\n\\ No newline at end of file\n+new\n",
			opts: defOpts,
		},
		{
			name: "dangling no-newline marker after completed hunk",
			wire: "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-old\n+new\n\\ No newline at end of file\n\\ No newline at end of file\n",
			opts: defOpts,
		},
		{
			name: "conflicting old mode without new mode",
			wire: "diff --git a/a.txt b/a.txt\nold mode 100644\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-old\n+new\n",
			opts: defOpts,
		},
		{
			name: "conflicting deleted file mode and non-dev-null plus label",
			wire: "diff --git a/a.txt b/a.txt\ndeleted file mode 100644\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +0,0 @@\n-old\n",
			opts: defOpts,
		},
		{
			name: "invalid quoted path in header",
			wire: "diff --git \"a/unterminated b/a.txt\n",
			opts: defOpts,
		},
		{
			name: "unterminated binary patch body",
			wire: "diff --git a/b.bin b/b.bin\nGIT binary patch\nliteral 0\n",
			opts: defOpts,
		},
		{
			name: "irreversible rewrite hunk rejected",
			wire: "diff --git a/a.txt b/a.txt\ndissimilarity index 90%\n--- a/a.txt\n+++ b/a.txt\n@@ -?,? +1 @@\n+new\n",
			opts: defOpts,
		},
		{
			name: "combined diff header rejected",
			wire: "diff --cc file.txt\n",
			opts: defOpts,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(ctx, []byte(tc.wire), tc.opts)
			if !errors.Is(err, ErrMalformedPatch) {
				t.Fatalf("%s: expected ErrMalformedPatch, got %v", tc.name, err)
			}
		})
	}
}

func TestPropertyParsePrefixesAndQuoting(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-read-prefix",
		"REQ-patch-quoting",
		"REQ-patch-wire-roundtrip",
	)

	ctx := context.Background()
	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")

	rapid.Check(t, func(rt *rapid.T) {
		dir := rapid.StringMatching(`[a-z]{1,5}`).Draw(rt, "dir")
		name := rapid.StringMatching(`[a-z0-9_]{1,6}`).Draw(rt, "name")
		withTab := rapid.Bool().Draw(rt, "withTab")
		withSpace := rapid.Bool().Draw(rt, "withSpace")
		noPrefix := rapid.Bool().Draw(rt, "noPrefix")

		relPath := dir + "/" + name
		if withTab {
			relPath += "\t"
		}
		if withSpace {
			relPath += " "
		}
		relPath += ".txt"

		fp := FilePatch{
			Diff: diff.TreeDifference{
				Status: diff.StatusModified,
				Old:    diff.Side{Present: true, Path: relPath, Mode: object.ModeRegular, ID: id1},
				New:    diff.Side{Present: true, Path: relPath, Mode: object.ModeRegular, ID: id2},
			},
			Hunks: []Hunk{{
				OldStart: 1, OldCount: 1,
				NewStart: 1, NewCount: 1,
				Lines: []HunkLine{
					{Kind: LineRemoved, OldIndex: 0, NewIndex: -1, Text: "a\n", HasNewline: true},
					{Kind: LineAdded, OldIndex: -1, NewIndex: 0, Text: "b\n", HasNewline: true},
				},
			}},
		}

		renderOpts := DefaultRenderOptions()
		parseOpts := DefaultParseOptions()
		if noPrefix {
			renderOpts.SrcPrefix = ""
			renderOpts.DstPrefix = ""
			parseOpts.StripComponents = 0
		}

		wire, err := FormatFilePatch(ctx, fp, renderOpts)
		if err != nil {
			rt.Fatalf("FormatFilePatch: %v", err)
		}
		parsed, err := Parse(ctx, wire, parseOpts)
		if err != nil {
			rt.Fatalf("Parse: %v\nwire:\n%s", err, string(wire))
		}
		if len(parsed.Files) != 1 || parsed.Files[0].Diff.Old.Path != relPath || parsed.Files[0].Diff.New.Path != relPath {
			rt.Fatalf("decoded path mismatch: got old=%q new=%q, want %q",
				parsed.Files[0].Diff.Old.Path, parsed.Files[0].Diff.New.Path, relPath)
		}
		reRendered, err := Format(ctx, parsed, renderOpts)
		if err != nil || !bytes.Equal(reRendered, wire) {
			rt.Fatalf("unchanged wire round-trip mismatch: err=%v", err)
		}
	})
}

func TestParseStripComponentsLeadingAndConsecutiveSlashes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Leading slash with -p1 (DefaultParseOptions): "--- /file.txt" -> "file.txt".
	rawLeadingP1 := []byte("--- /file.txt\n+++ /file.txt\n@@ -1 +1 @@\n-old\n+new\n")
	parsedP1, err := Parse(ctx, rawLeadingP1, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse leading-slash -p1 failed: %v", err)
	}
	if len(parsedP1.Files) != 1 ||
		parsedP1.Files[0].Diff.Old.Path != "file.txt" ||
		parsedP1.Files[0].Diff.New.Path != "file.txt" ||
		parsedP1.Files[0].PreservedWire.AmbiguousOldLabel ||
		parsedP1.Files[0].PreservedWire.AmbiguousNewLabel {
		t.Fatalf("unexpected -p1 leading-slash parse: %+v", parsedP1.Files)
	}

	// 2. Leading slash "/dir/file.txt" and consecutive slashes "a//file.txt" with -p2 -> "file.txt".
	for _, raw := range [][]byte{
		[]byte("--- /dir/file.txt\n+++ /dir/file.txt\n@@ -1 +1 @@\n-old\n+new\n"),
		[]byte("--- a//file.txt\n+++ b//file.txt\n@@ -1 +1 @@\n-old\n+new\n"),
	} {
		optsP2 := DefaultParseOptions()
		optsP2.StripComponents = 2
		parsedP2, pErr := Parse(ctx, raw, optsP2)
		if pErr != nil {
			t.Fatalf("Parse -p2 failed on %q: %v", string(raw), pErr)
		}
		if len(parsedP2.Files) != 1 ||
			parsedP2.Files[0].Diff.Old.Path != "file.txt" ||
			parsedP2.Files[0].Diff.New.Path != "file.txt" ||
			parsedP2.Files[0].PreservedWire.AmbiguousOldLabel ||
			parsedP2.Files[0].PreservedWire.AmbiguousNewLabel {
			t.Fatalf("unexpected -p2 parse: %+v", parsedP2.Files)
		}
	}

	// 3. Trailing-slash-only label "a/" with -p1 leaves empty remainder and stays ambiguous.
	rawTrailingOnly := []byte("--- a/\n+++ b/\n@@ -1 +1 @@\n-old\n+new\n")
	parsedAmb, err := Parse(ctx, rawTrailingOnly, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse trailing-slash label failed: %v", err)
	}
	if len(parsedAmb.Files) != 1 || !parsedAmb.Files[0].PreservedWire.AmbiguousOldLabel || !parsedAmb.Files[0].PreservedWire.AmbiguousNewLabel {
		t.Fatalf("expected trailing-slash-only label to remain ambiguous, got %+v", parsedAmb.Files)
	}
}

func TestParseTrailingSignatureAndBaseCommitRoundtrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-read-ordinary", "REQ-patch-wire-roundtrip")

	ctx := context.Background()
	trailing := "\nbase-commit: 1111111111111111111111111111111111111111\n-- \ncustom-sig\n\n"
	raw := []byte("diff --git a/file.txt b/file.txt\n" +
		"index 1111111..2222222 100644\n" +
		"--- a/file.txt\n" +
		"+++ b/file.txt\n" +
		"@@ -1 +1 @@\n" +
		"-old\n" +
		"+new\n" +
		trailing)

	parsed, err := Parse(ctx, raw, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse patch with trailing signature/base-commit failed: %v", err)
	}
	if len(parsed.Files) != 1 || len(parsed.Files[0].Hunks) != 1 {
		t.Fatalf("expected 1 file with 1 hunk, got %+v", parsed.Files)
	}
	if parsed.TrailingText != trailing {
		t.Fatalf("TrailingText = %q, want %q", parsed.TrailingText, trailing)
	}
	out, err := Format(ctx, parsed, DefaultRenderOptions())
	if err != nil || !bytes.Equal(out, raw) {
		t.Fatalf("Format round-trip mismatch: err=%v, got=%q", err, string(out))
	}

	// Verify section-level reconstruction fallback when PreservedWireBytes is nil.
	parsedNoTopWire := parsed
	parsedNoTopWire.PreservedWireBytes = nil
	out2, err := Format(ctx, parsedNoTopWire, DefaultRenderOptions())
	if err != nil || !bytes.Equal(out2, raw) {
		t.Fatalf("Format section-level round-trip mismatch: err=%v, got=%q", err, string(out2))
	}
}

func TestParseFormatUnsetAcceptsSHA256AndPreserves40HexPrefixes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	hex40Old := strings.Repeat("a", 40)
	hex40New := strings.Repeat("b", 40)
	raw40 := []byte("diff --git a/f.txt b/f.txt\n" +
		"index " + hex40Old + ".." + hex40New + " 100644\n" +
		"--- a/f.txt\n" +
		"+++ b/f.txt\n" +
		"@@ -1 +1 @@\n-old\n+new\n")

	// Under DefaultParseOptions() (FormatUnset), 40-hex prefixes are NOT coerced to SHA-1 Side.ID!
	p40, err := Parse(ctx, raw40, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse(40-hex FormatUnset): %v", err)
	}
	if p40.Format != object.FormatUnset {
		t.Fatalf("p40.Format = %v, want FormatUnset", p40.Format)
	}
	if p40.Files[0].Diff.Old.ID.IsSet() || p40.Files[0].Diff.New.ID.IsSet() {
		t.Fatalf("expected unset Side.ID for ambiguous 40-hex under FormatUnset, got %v..%v",
			p40.Files[0].Diff.Old.ID, p40.Files[0].Diff.New.ID)
	}
	if p40.Files[0].OldAbbrev != hex40Old || p40.Files[0].NewAbbrev != hex40New {
		t.Fatalf("unexpected OldAbbrev/NewAbbrev: %q..%q", p40.Files[0].OldAbbrev, p40.Files[0].NewAbbrev)
	}

	// Explicit Format: SHA1 populates full SHA-1 Side.ID at len==40 and rejects len==64.
	sha1Opts := DefaultParseOptions()
	sha1Opts.Format = object.SHA1
	p40SHA1, err := Parse(ctx, raw40, sha1Opts)
	if err != nil {
		t.Fatalf("Parse(40-hex explicit SHA1): %v", err)
	}
	if !p40SHA1.Files[0].Diff.Old.ID.IsSet() || p40SHA1.Files[0].Diff.Old.ID.Format() != object.SHA1 {
		t.Fatalf("expected SHA1 Side.ID under explicit Format: SHA1, got %v", p40SHA1.Files[0].Diff.Old.ID)
	}

	// Unambiguous 64-hex SHA-256 index headers succeed under DefaultParseOptions() and populate SHA-256 Side.ID!
	hex64Old := strings.Repeat("c", 64)
	hex64New := strings.Repeat("d", 64)
	raw64 := []byte("diff --git a/f.txt b/f.txt\n" +
		"index " + hex64Old + ".." + hex64New + " 100644\n" +
		"--- a/f.txt\n" +
		"+++ b/f.txt\n" +
		"@@ -1 +1 @@\n-old\n+new\n")
	p64, err := Parse(ctx, raw64, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse(64-hex FormatUnset): %v", err)
	}
	if p64.Format != object.SHA256 || p64.Files[0].Diff.Old.ID.Format() != object.SHA256 || p64.Files[0].Diff.New.ID.Format() != object.SHA256 {
		t.Fatalf("expected SHA-256 format and Side.IDs on 64-hex patch, got format=%v old=%v new=%v",
			p64.Format, p64.Files[0].Diff.Old.ID, p64.Files[0].Diff.New.ID)
	}
	if _, err := Parse(ctx, raw64, sha1Opts); !errors.Is(err, ErrMalformedPatch) {
		t.Fatalf("Parse(64-hex under explicit Format: SHA1) = %v, want ErrMalformedPatch", err)
	}

	// 65-hex is rejected even under FormatUnset.
	raw65 := []byte("diff --git a/f.txt b/f.txt\n" +
		"index " + strings.Repeat("e", 65) + ".." + hex64New + " 100644\n" +
		"--- a/f.txt\n" +
		"+++ b/f.txt\n" +
		"@@ -1 +1 @@\n-old\n+new\n")
	if _, err := Parse(ctx, raw65, DefaultParseOptions()); !errors.Is(err, ErrMalformedPatch) {
		t.Fatalf("Parse(65-hex FormatUnset) = %v, want ErrMalformedPatch", err)
	}

	// 41..63-hex abbreviated index headers under FormatUnset infer Format: SHA256 while keeping Side.ID unset!
	raw48 := []byte("diff --git a/f.txt b/f.txt\n" +
		"index " + strings.Repeat("a", 48) + ".." + strings.Repeat("b", 48) + " 100644\n" +
		"--- a/f.txt\n" +
		"+++ b/f.txt\n" +
		"@@ -1 +1 @@\n-old\n+new\n")
	p48, err := Parse(ctx, raw48, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse(48-hex FormatUnset): %v", err)
	}
	if p48.Format != object.SHA256 || p48.Files[0].Diff.Old.ID.IsSet() || p48.Files[0].Diff.New.ID.IsSet() {
		t.Fatalf("expected inferred Format=SHA256 with unset Side.ID on 48-hex abbreviated patch, got format=%v old=%v new=%v",
			p48.Format, p48.Files[0].Diff.Old.ID, p48.Files[0].Diff.New.ID)
	}

	// SHA-256 submodule (160000) patches with abbreviated index headers infer SHA-256 from "Subproject commit <64-hex>"
	// and apply cleanly across ApplyWire, ApplyWireBytes, and ApplyBytes with DefaultApplyOptions()!
	subOld256, _ := object.ParseID(object.SHA256, strings.Repeat("1", 64))
	subNew256, _ := object.ParseID(object.SHA256, strings.Repeat("2", 64))
	subCreateWire := []byte("diff --git a/sub b/sub\n" +
		"new file mode 160000\n" +
		"index " + strings.Repeat("0", 7) + ".." + subNew256.String()[:7] + "\n" +
		"--- /dev/null\n" +
		"+++ b/sub\n" +
		"@@ -0,0 +1 @@\n" +
		"+Subproject commit " + subNew256.String() + "\n")
	parsedSubCreate, err := Parse(ctx, subCreateWire, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse(SHA-256 gitlink create): %v", err)
	}
	if parsedSubCreate.Format != object.SHA256 {
		t.Fatalf("parsedSubCreate.Format = %v, want SHA-256", parsedSubCreate.Format)
	}
	if rep, err := ApplyWire(ctx, MemoryTargetSource(nil), nil, subCreateWire, DefaultApplyOptions()); err != nil || len(rep.Paths) != 1 || rep.Paths[0].ResultGitlinkID != subNew256 {
		t.Fatalf("ApplyWire(SHA-256 gitlink create) = (%+v, %v)", rep, err)
	}
	if out, err := ApplyWireBytes(ctx, FileState{Present: false}, subCreateWire, DefaultApplyOptions()); err != nil || out.ResultGitlinkID != subNew256 {
		t.Fatalf("ApplyWireBytes(SHA-256 gitlink create) = (%+v, %v)", out, err)
	}
	if out, err := ApplyBytes(ctx, FileState{Present: false}, parsedSubCreate.Files[0], DefaultApplyOptions()); err != nil || out.ResultGitlinkID != subNew256 {
		t.Fatalf("ApplyBytes(SHA-256 gitlink create) = (%+v, %v)", out, err)
	}

	subModWire := []byte("diff --git a/sub b/sub\n" +
		"index " + subOld256.String()[:7] + ".." + subNew256.String()[:7] + " 160000\n" +
		"--- a/sub\n" +
		"+++ b/sub\n" +
		"@@ -1 +1 @@\n" +
		"-Subproject commit " + subOld256.String() + "\n" +
		"+Subproject commit " + subNew256.String() + "\n")
	subSrc := MemoryIndexAndFilesTargetSource(
		map[string]TargetEntry{"sub": {Present: true, Mode: object.ModeGitlink, ID: subOld256}},
		map[string]FileState{"sub": {Present: true, Mode: object.ModeGitlink, ID: subOld256}},
	)
	cachedOpts := DefaultApplyOptions()
	cachedOpts.TargetProfile = TargetIndexAndFiles
	if rep, err := ApplyWire(ctx, subSrc, nil, subModWire, cachedOpts); err != nil || len(rep.Paths) != 1 || rep.Paths[0].ResultGitlinkID != subNew256 {
		t.Fatalf("ApplyWire(SHA-256 gitlink modify) = (%+v, %v)", rep, err)
	}

	// Conflicting SHA-1 gitlink and SHA-256 gitlink in the same patch fails Parse with ErrMalformedPatch.
	subSHA1 := strings.Repeat("3", 40)
	mixedGitlinkWire := append(bytes.Clone(subCreateWire), []byte(
		"diff --git a/sub2 b/sub2\n"+
			"new file mode 160000\n"+
			"index 0000000.."+subSHA1[:7]+"\n"+
			"--- /dev/null\n"+
			"+++ b/sub2\n"+
			"@@ -0,0 +1 @@\n"+
			"+Subproject commit "+subSHA1+"\n")...)
	if _, err := Parse(ctx, mixedGitlinkWire, DefaultParseOptions()); !errors.Is(err, ErrMalformedPatch) {
		t.Fatalf("Parse(mixed SHA-256 and SHA-1 gitlinks) = %v, want ErrMalformedPatch", err)
	}
}
