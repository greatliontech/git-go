package patch

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDirectConstructAndSequenceProjection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-construct-data",
		"REQ-patch-sequence-projection",
		"REQ-patch-stage-provenance",
		"REQ-patch-reconstruction-status",
		"REQ-patch-application-distinction",
		"REQ-patch-nondirectory",
	)

	ctx := context.Background()

	// 1. Direct construction via NewPatch preserves unknown generation metadata.
	sOld, _ := makeSide("file.txt", object.ModeRegular, []byte("a\n"))
	sNew, _ := makeSide("file.txt", object.ModeRegular, []byte("b\n"))
	fp := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusModified,
			Old:    sOld,
			New:    sNew,
		},
		Reconstruction: ReconstructionUnknown,
		Hunks: []Hunk{{
			OldStart: 1,
			OldCount: 1,
			NewStart: 1,
			NewCount: 1,
			Lines: []HunkLine{
				{Kind: LineRemoved, OldIndex: 0, NewIndex: -1, Text: "a\n", HasNewline: true},
				{Kind: LineAdded, OldIndex: -1, NewIndex: 0, Text: "b\n", HasNewline: true},
			},
		}},
	}
	p, err := NewPatch([]FilePatch{fp}, object.SHA1, nil, nil)
	if err != nil {
		t.Fatalf("NewPatch failed: %v", err)
	}
	if p.OptionsKnown || p.Stage.Available || p.Reconstruction != ReconstructionUnknown {
		t.Fatalf("unexpected metadata on NewPatch: OptionsKnown=%v, Stage.Available=%v, Reconstruction=%v", p.OptionsKnown, p.Stage.Available, p.Reconstruction)
	}

	// Reject directory row in NewPatch.
	dirFP := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "dir", Mode: object.ModeDir},
			New:    diff.Side{Present: true, Path: "dir", Mode: object.ModeDir},
		},
	}
	if _, err := NewPatch([]FilePatch{dirFP}, object.SHA1, nil, nil); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions for directory row, got %v", err)
	}

	// Reject inconsistent hunk counts in NewPatch.
	badHunkFP := fp
	badHunkFP.Hunks = []Hunk{{OldStart: 1, OldCount: 2, NewStart: 1, NewCount: 1}}
	if _, err := NewPatch([]FilePatch{badHunkFP}, object.SHA1, nil, nil); !errors.Is(err, ErrMalformedPatch) {
		t.Fatalf("expected ErrMalformedPatch for inconsistent hunk counts, got %v", err)
	}

	// 2. ProjectPartitionHunks with complete mapping -> ReconstructionByteExact.
	oldText := "one\ntwo\n"
	newText := "one\nTWO\n"
	seqExact := DefaultSequenceMap()
	seqExact.OldText = oldText
	seqExact.NewText = newText
	seqExact.OldSpans = []SequenceSpan{
		{ByteOffset: 0, ByteLen: 4, HasNewline: true},
		{ByteOffset: 4, ByteLen: 4, HasNewline: true},
	}
	seqExact.NewSpans = []SequenceSpan{
		{ByteOffset: 0, ByteLen: 4, HasNewline: true},
		{ByteOffset: 4, ByteLen: 4, HasNewline: true},
	}
	partition := []lines.RangePair{
		{Old: lines.Range{Start: 0, Count: 1}, New: lines.Range{Start: 0, Count: 1}, Matched: true},
		{Old: lines.Range{Start: 1, Count: 1}, New: lines.Range{Start: 1, Count: 1}},
	}
	hunks, recon, err := ProjectPartitionHunks(ctx, partition, seqExact)
	if err != nil {
		t.Fatalf("ProjectPartitionHunks failed: %v", err)
	}
	if recon != ReconstructionByteExact || len(hunks) != 1 || len(hunks[0].Lines) != 3 {
		t.Fatalf("got recon=%v, hunks=%+v", recon, hunks)
	}

	// Zero ContextLines on SequenceMap means literal 0 context lines.
	seqZeroCtx := seqExact
	seqZeroCtx.ContextLines = 0
	hunksU0, reconU0, err := ProjectPartitionHunks(ctx, partition, seqZeroCtx)
	if err != nil {
		t.Fatalf("ProjectPartitionHunks(ContextLines=0) failed: %v", err)
	}
	if reconU0 != ReconstructionByteExact || len(hunksU0) != 1 || len(hunksU0[0].Lines) != 2 {
		t.Fatalf("expected 2 hunk lines at ContextLines=0, got recon=%v, hunks=%+v", reconU0, hunksU0)
	}

	// Negative ContextLines fails with *InvalidPatchOptionsError ahead of cancellation.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	seqNegCtx := seqExact
	seqNegCtx.ContextLines = -1
	if _, _, err := ProjectPartitionHunks(canceledCtx, partition, seqNegCtx); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions for negative ContextLines, got %v", err)
	}

	// Uncompared gap in SequenceMap -> ReconstructionLossyOrNormalized.
	seqGap := seqExact
	seqGap.OldText = "SKIP\none\ntwo\n"
	seqGap.OldSpans = []SequenceSpan{
		{ByteOffset: 5, ByteLen: 4, HasNewline: true},
		{ByteOffset: 9, ByteLen: 4, HasNewline: true},
	}
	_, reconGap, err := ProjectPartitionHunks(ctx, partition, seqGap)
	if err != nil {
		t.Fatalf("ProjectPartitionHunks with gap failed: %v", err)
	}
	if reconGap != ReconstructionLossyOrNormalized {
		t.Fatalf("got recon=%v, want ReconstructionLossyOrNormalized", reconGap)
	}

	// Missing required span mapping -> ErrInvalidPatchOptions.
	if _, _, err := ProjectPartitionHunks(ctx, partition, SequenceMap{OldText: "nonempty"}); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions for missing spans, got %v", err)
	}
}

func TestPropertyNewPatchAndSequenceProjection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-construct-data",
		"REQ-patch-sequence-projection",
		"REQ-patch-reconstruction-status",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		oldWords := rapid.SliceOfN(rapid.StringMatching(`[a-z]{1,6}`), 0, 6).Draw(rt, "oldWords")
		newWords := rapid.SliceOfN(rapid.StringMatching(`[a-z]{1,6}`), 0, 6).Draw(rt, "newWords")
		ctxLines := rapid.IntRange(0, 3).Draw(rt, "ctxLines")
		addPrefixGap := rapid.Bool().Draw(rt, "addPrefixGap")

		buildSeqSide := func(words []string, withGap bool) (string, []SequenceSpan) {
			var sb strings.Builder
			if withGap && len(words) > 0 {
				sb.WriteString("GAP\n")
			}
			spans := make([]SequenceSpan, len(words))
			for i, w := range words {
				off := sb.Len()
				sb.WriteString(w)
				sb.WriteByte('\n')
				spans[i] = SequenceSpan{
					ByteOffset: off,
					ByteLen:    len(w) + 1,
					HasNewline: true,
				}
			}
			return sb.String(), spans
		}

		oldText, oldSpans := buildSeqSide(oldWords, addPrefixGap)
		newText, newSpans := buildSeqSide(newWords, false)
		var partition []lines.RangePair
		if len(oldWords) > 0 || len(newWords) > 0 {
			partition = []lines.RangePair{{
				Old: lines.Range{Start: 0, Count: len(oldWords)},
				New: lines.Range{Start: 0, Count: len(newWords)},
			}}
		}

		hunks, recon, err := ProjectPartitionHunks(ctx, partition, SequenceMap{
			OldText:      oldText,
			NewText:      newText,
			OldSpans:     oldSpans,
			NewSpans:     newSpans,
			ContextLines: ctxLines,
		})
		if err != nil {
			rt.Fatalf("ProjectPartitionHunks: %v", err)
		}
		wantLossy := addPrefixGap && len(oldWords) > 0
		if wantLossy && recon != ReconstructionLossyOrNormalized {
			rt.Fatalf("expected ReconstructionLossyOrNormalized with gap, got %v", recon)
		}
		if !wantLossy && recon != ReconstructionByteExact {
			rt.Fatalf("expected ReconstructionByteExact without gap, got %v", recon)
		}

		fp := FilePatch{
			Diff: diff.TreeDifference{
				Status: diff.StatusModified,
				Old:    diff.Side{Present: true, Path: "f.txt", Mode: object.ModeRegular},
				New:    diff.Side{Present: true, Path: "f.txt", Mode: object.ModeRegular},
			},
			Reconstruction: recon,
			Hunks:          hunks,
		}
		constructed, err := NewPatch([]FilePatch{fp}, object.SHA1, nil, nil)
		if err != nil {
			rt.Fatalf("NewPatch: %v", err)
		}
		if constructed.Reconstruction != recon {
			rt.Fatalf("NewPatch Reconstruction = %v, want %v", constructed.Reconstruction, recon)
		}
		// Mutating caller input slice after NewPatch must not mutate Patch.Files.
		if len(fp.Hunks) > 0 && len(fp.Hunks[0].Lines) > 0 {
			origText := constructed.Files[0].Hunks[0].Lines[0].Text
			fp.Hunks[0].Lines[0].Text = "MUTATED\n"
			if constructed.Files[0].Hunks[0].Lines[0].Text != origText {
				rt.Fatalf("NewPatch failed to clone Hunk.Lines")
			}
		}
	})
}
