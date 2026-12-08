package patch

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestWireRoundTripAndDataRoundTripWithMetadata(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-wire-roundtrip",
		"REQ-patch-data-roundtrip",
	)

	ctx := context.Background()

	// 1. Wire-to-wire round-trip preserves exact bytes (including leading mail header, custom abbreviations, and trailing text).
	wire := []byte("Leading commentary\n" +
		"diff --git a/f.txt b/f.txt\n" +
		"index 1234567..89abcdef 100644\n" +
		"--- a/f.txt\n" +
		"+++ b/f.txt\n" +
		"@@ -1 +1 @@ custom heading\n" +
		"-hello\n" +
		"+world\n")
	parsed, err := Parse(ctx, wire, DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	reRendered, err := Format(ctx, parsed, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format failed: %v", err)
	}
	if !bytes.Equal(reRendered, wire) {
		t.Fatalf("wire round-trip mismatch:\ngot:\n%s\nwant:\n%s", string(reRendered), string(wire))
	}

	// 2. Data-to-data round-trip across type-change split, exact rename (omitted modes/IDs on wire), suppressed content-only modification, and abbreviated IDs using ReconstructionMetadata.
	sRenOld, _ := makeSide("old_name.txt", object.ModeRegular, []byte("same\n"))
	sRenNew := sRenOld
	sRenNew.Path = "new_name.txt"

	sTypeOld, _ := makeSide("kind.entry", object.ModeRegular, []byte("regular\n"))
	sTypeNew, _ := makeSide("kind.entry", object.ModeSymlink, []byte("symtarget"))

	sWsOld, _ := makeSide("ws_only.txt", object.ModeRegular, []byte("hello world\n"))
	sWsNew, _ := makeSide("ws_only.txt", object.ModeRegular, []byte("hello   world\n"))

	diffs := []diff.TreeDifference{
		{
			Status: diff.StatusRenamed,
			Score:  diff.RawAdapterGitScore(100),
			Old:    sRenOld,
			New:    sRenNew,
		},
		{
			Status: diff.StatusTypeChanged,
			Old:    sTypeOld,
			New:    sTypeNew,
		},
		{
			Status: diff.StatusModified,
			Old:    sWsOld,
			New:    sWsNew,
		},
	}

	buildOpts := DefaultBuildOptions()
	buildOpts.DetectionPolicyName = "git"
	buildOpts.Content.Lines.Whitespace = lines.IgnoreAllSpace
	origPatch, err := Build(ctx, diffs, buildOpts)
	if err != nil {
		t.Fatalf("Build origPatch failed: %v", err)
	}
	origWire, err := Format(ctx, origPatch, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format origPatch failed: %v", err)
	}

	meta := ExtractReconstructionMetadata(origPatch)
	parseOpts := DefaultParseOptions()
	parseOpts.Reconstruction = &meta
	restored, err := Parse(ctx, origWire, parseOpts)
	if err != nil {
		t.Fatalf("Parse with ReconstructionMetadata failed: %v", err)
	}

	if len(restored.Files) != 3 {
		t.Fatalf("expected 3 restored files (typechange re-unified + omitted ws_only restored), got %d", len(restored.Files))
	}
	if restored.Files[0].Diff.Old.ID != sRenOld.ID || restored.Files[0].Diff.Old.Mode != object.ModeRegular {
		t.Fatalf("expected full ID and mode restored on exact rename, got %+v", restored.Files[0].Diff.Old)
	}
	if restored.Files[1].Diff.Status != diff.StatusTypeChanged || !restored.Files[1].TypeChangeSplit {
		t.Fatalf("expected StatusTypeChanged restored on split typechange, got %+v", restored.Files[1])
	}
	if restored.Files[2].Diff.Old.Path != "ws_only.txt" || restored.Files[2].Diff.New.ID != sWsNew.ID {
		t.Fatalf("expected omitted content-only FilePatch restored, got %+v", restored.Files[2])
	}

	// Conflicting reconstruction metadata is refused as ErrInvalidPatchOptions (REQ-patch-data-roundtrip).
	badFileMeta := meta.Files[0]
	badFileMeta.Diff.Old.Mode = object.ModeExecutable
	wireWithMode := []byte("diff --git a/old_name.txt b/new_name.txt\nindex 1111111..1111111 100644\nrename from old_name.txt\nrename to new_name.txt\n")
	badSingleMeta := ReconstructionMetadata{
		Format: object.SHA1,
		Files:  []ReconstructionFileMetadata{badFileMeta},
	}
	badParseOpts := DefaultParseOptions()
	badParseOpts.Reconstruction = &badSingleMeta
	if _, err := Parse(ctx, wireWithMode, badParseOpts); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions on conflicting reconstruction mode, got %v", err)
	}

	// Conflicting hash format between ParseOptions and ReconstructionMetadata fails with ErrInvalidPatchOptions.
	sha256Meta := ReconstructionMetadata{Format: object.SHA256}
	conflictFmtOpts := DefaultParseOptions()
	conflictFmtOpts.Format = object.SHA1
	conflictFmtOpts.Reconstruction = &sha256Meta
	if _, err := Parse(ctx, nil, conflictFmtOpts); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions on format conflict, got %v", err)
	}
}

func TestPropertyFormatParseRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-wire-roundtrip",
		"REQ-patch-data-roundtrip",
		"REQ-patch-read-ordinary",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		oldLines := rapid.SliceOfN(rapid.StringMatching(`[a-zA-Z0-9 _.-]{0,16}`), 0, 8).Draw(rt, "oldLines")
		newLines := rapid.SliceOfN(rapid.StringMatching(`[a-zA-Z0-9 _.-]{0,16}`), 0, 8).Draw(rt, "newLines")
		oldTrailingNL := rapid.Bool().Draw(rt, "oldTrailingNL")
		newTrailingNL := rapid.Bool().Draw(rt, "newTrailingNL")

		var oldBuf, newBuf bytes.Buffer
		for i, l := range oldLines {
			oldBuf.WriteString(l)
			if i+1 < len(oldLines) || oldTrailingNL {
				oldBuf.WriteByte('\n')
			}
		}
		for i, l := range newLines {
			newBuf.WriteString(l)
			if i+1 < len(newLines) || newTrailingNL {
				newBuf.WriteByte('\n')
			}
		}

		sOld, _ := makeSide("dir/sample.txt", object.ModeRegular, oldBuf.Bytes())
		sNew, _ := makeSide("dir/sample.txt", object.ModeRegular, newBuf.Bytes())
		if sOld.ID == sNew.ID {
			return
		}

		td := diff.TreeDifference{
			Status: diff.StatusModified,
			Old:    sOld,
			New:    sNew,
		}
		buildOpts := DefaultBuildOptions()
		buildOpts.Render.FullIndex = true
		built, err := Build(ctx, []diff.TreeDifference{td}, buildOpts)
		if err != nil {
			rt.Fatalf("Build failed: %v", err)
		}
		renderOpts := DefaultRenderOptions()
		renderOpts.FullIndex = true
		wire, err := Format(ctx, built, renderOpts)
		if err != nil {
			rt.Fatalf("Format failed: %v", err)
		}

		meta := ExtractReconstructionMetadata(built)
		parseOpts := DefaultParseOptions()
		parseOpts.Reconstruction = &meta
		parsed, err := Parse(ctx, wire, parseOpts)
		if err != nil {
			rt.Fatalf("Parse failed: %v\nwire:\n%s", err, string(wire))
		}

		wireAgain, err := Format(ctx, parsed, renderOpts)
		if err != nil {
			rt.Fatalf("Format(parsed) failed: %v", err)
		}
		if !bytes.Equal(wireAgain, wire) {
			rt.Fatalf("round-trip wire mismatch:\ngot:\n%s\nwant:\n%s", string(wireAgain), string(wire))
		}
		if len(parsed.Files) != len(built.Files) {
			rt.Fatalf("file count mismatch: got %d, want %d", len(parsed.Files), len(built.Files))
		}
		if len(parsed.Files) == 1 {
			if parsed.Files[0].Diff.Old.ID != built.Files[0].Diff.Old.ID ||
				parsed.Files[0].Diff.New.ID != built.Files[0].Diff.New.ID {
				rt.Fatalf("restored ID mismatch: got %v..%v, want %v..%v",
					parsed.Files[0].Diff.Old.ID, parsed.Files[0].Diff.New.ID,
					built.Files[0].Diff.Old.ID, built.Files[0].Diff.New.ID)
			}
		}
	})
}
