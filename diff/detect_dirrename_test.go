package diff_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestGitMergeDetectionConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-empty-sources",
		"REQ-tree-compare-limit-defaults",
		"REQ-tree-compare-merge-config",
		"REQ-tree-compare-content-scope",
	)
	ctx := context.Background()

	// Merge configuration (`Merge != nil`) tracks directory rename counts from exact/basename/known
	// pairs and culls RelevantLocation sources once their removed ancestor directory has a strict
	// majority target directory (REQ-tree-compare-merge-config, REQ-tree-compare-limit-defaults).
	base := bytes.Repeat([]byte("merge content line\n"), 10)
	eSrcLoc, bSrcLoc := makeBlobEntry("olddir/loc.txt", object.ModeRegular, base)
	eDstOther, _ := makeBlobEntry("newdir/other.txt", object.ModeRegular, append(bytes.Clone(base), []byte("mod\n")...))

	diffs := []diff.TreeDifference{
		{
			Path:   "olddir/loc.txt",
			Old:    diff.Side{Present: true, Path: "olddir/loc.txt", Mode: object.ModeRegular, ID: eSrcLoc.TargetID(), Entry: eSrcLoc},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "newdir/other.txt",
			New:    diff.Side{Present: true, Path: "newdir/other.txt", Mode: object.ModeRegular, ID: eDstOther.TargetID(), Entry: eDstOther},
			Status: diff.StatusAdded,
		},
	}

	gopts := diff.DefaultGitDetectionOptions()
	gopts.Mode = diff.DetectRenames
	gopts.RenameLimit = 0 // non-positive in merge mode selects DefaultMergeRenameLimit (7000)
	gopts.Merge = &diff.MergeDetectionConfig{
		RelevantSources: map[string]diff.RelevantSourceReason{
			"olddir/loc.txt": diff.RelevantLocation,
		},
		RemovedDirs: map[string]diff.RemovedDirDecision{
			"olddir": diff.DirRelevantForSelf,
			"":       diff.DirRelevantForAncestor,
		},
		KnownPairs: []diff.KnownPair{
			{OldPath: "olddir/k1.txt", NewPath: "newdir/k1.txt"},
			{OldPath: "olddir/k2.txt", NewPath: "newdir/k2.txt"},
		},
		KeepDirRenameCounts: true,
	}

	dopts := diff.DefaultDetectionOptions()
	dopts.Policy = diff.GitDetectionPolicy(gopts)
	dopts.Content = diff.EntryContentSource()

	rep, err := diff.Detect(ctx, diffs, dopts)
	if err != nil {
		t.Fatalf("Detect Merge config failed: %v", err)
	}
	if rep.Evidence.ConfiguredLimit != diff.DefaultMergeRenameLimit {
		t.Fatalf("ConfiguredLimit = %d, want %d", rep.Evidence.ConfiguredLimit, diff.DefaultMergeRenameLimit)
	}
	// Because KnownPairs already establish olddir -> newdir (count 2) and only 1 source remains in olddir,
	// location-only culling removes olddir/loc.txt (RelevantLocation) before the similarity pass!
	if bSrcLoc.openCalls.Load() != 0 {
		t.Fatalf("expected RelevantLocation source to be culled before reading content, got %d open calls", bSrcLoc.openCalls.Load())
	}
	if rep.DirRenameCounts["olddir"]["newdir"] != 2 {
		t.Fatalf("expected DirRenameCounts[olddir][newdir] = 2, got %+v", rep.DirRenameCounts)
	}
}

func TestGitMergeBasenameDisambiguationAndValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-empty-sources",
		"REQ-tree-compare-limit-defaults",
		"REQ-tree-compare-merge-config",
	)
	ctx := context.Background()

	// 1. Extended merge basename disambiguation uses KnownPairs directory majority
	// when a basename is non-unique across remaining sources.
	shared := bytes.Repeat([]byte("shared merge basename line\n"), 12)
	eSrc1, _ := makeBlobEntry("olddir/dup.txt", object.ModeRegular, shared)
	eSrc2, _ := makeBlobEntry("other/dup.txt", object.ModeRegular, bytes.Repeat([]byte("unrelated\n"), 12))
	eDst, _ := makeBlobEntry("newdir/dup.txt", object.ModeRegular, append(bytes.Clone(shared), []byte("tail\n")...))
	eEmptyOld, _ := makeBlobEntry("olddir/empty.txt", object.ModeRegular, nil)
	eEmptyNew, _ := makeBlobEntry("newdir/empty.txt", object.ModeRegular, nil)

	diffs := []diff.TreeDifference{
		{
			Path:   "olddir/dup.txt",
			Old:    diff.Side{Present: true, Path: "olddir/dup.txt", Mode: object.ModeRegular, ID: eSrc1.TargetID(), Entry: eSrc1},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "olddir/empty.txt",
			Old:    diff.Side{Present: true, Path: "olddir/empty.txt", Mode: object.ModeRegular, ID: eEmptyOld.TargetID(), Entry: eEmptyOld},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "other/dup.txt",
			Old:    diff.Side{Present: true, Path: "other/dup.txt", Mode: object.ModeRegular, ID: eSrc2.TargetID(), Entry: eSrc2},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "newdir/dup.txt",
			New:    diff.Side{Present: true, Path: "newdir/dup.txt", Mode: object.ModeRegular, ID: eDst.TargetID(), Entry: eDst},
			Status: diff.StatusAdded,
		},
		{
			Path:   "newdir/empty.txt",
			New:    diff.Side{Present: true, Path: "newdir/empty.txt", Mode: object.ModeRegular, ID: eEmptyNew.TargetID(), Entry: eEmptyNew},
			Status: diff.StatusAdded,
		},
	}

	gopts := diff.DefaultGitDetectionOptions()
	gopts.Mode = diff.DetectRenames
	gopts.RenameLimit = -5 // negative in merge mode also selects 7000
	gopts.Merge = &diff.MergeDetectionConfig{
		RelevantSources: map[string]diff.RelevantSourceReason{
			"olddir/dup.txt": diff.RelevantContent,
			"other/dup.txt":  diff.RelevantContent,
		},
		RemovedDirs: map[string]diff.RemovedDirDecision{
			"olddir": diff.DirRelevantForSelf,
		},
		KnownPairs: []diff.KnownPair{
			{OldPath: "olddir/a.txt", NewPath: "newdir/a.txt"},
		},
	}

	dopts := diff.DefaultDetectionOptions()
	dopts.Policy = diff.GitDetectionPolicy(gopts)
	dopts.Content = diff.EntryContentSource()
	rep, err := diff.Detect(ctx, diffs, dopts)
	if err != nil {
		t.Fatalf("Detect merge basename disambiguation failed: %v", err)
	}
	if rep.Evidence.ConfiguredLimit != diff.DefaultMergeRenameLimit {
		t.Fatalf("ConfiguredLimit = %d, want %d", rep.Evidence.ConfiguredLimit, diff.DefaultMergeRenameLimit)
	}
	// Empty blobs are excluded automatically in merge mode, and olddir/dup.txt -> newdir/dup.txt
	// pairs via PassBasename using directory rename guess olddir -> newdir!
	if len(rep.Evidence.Pairs) != 1 || rep.Evidence.Pairs[0].Pass != diff.PassBasename ||
		rep.Evidence.Pairs[0].Source.Path != "olddir/dup.txt" || rep.Evidence.Pairs[0].Destination.Path != "newdir/dup.txt" {
		t.Fatalf("unexpected merge basename pairs: %+v", rep.Evidence.Pairs)
	}

	// 2. Merge combined with copy detection or broken rewrite pairs fails with ErrInvalidComparisonOptions.
	copyMerge := gopts
	copyMerge.Mode = diff.DetectCopies
	badOpts := diff.DefaultDetectionOptions()
	badOpts.Policy = diff.GitDetectionPolicy(copyMerge)
	if _, err = diff.Detect(ctx, diffs, badOpts); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidComparisonOptions for Merge + DetectCopies, got %v", err)
	}

	brokenDiffs := []diff.TreeDifference{
		{
			Path:       "olddir/dup.txt",
			Old:        diff.Side{Present: true, Path: "olddir/dup.txt", Mode: object.ModeRegular, ID: eSrc1.TargetID(), Entry: eSrc1},
			Status:     diff.StatusDeleted,
			BrokenPair: true,
		},
	}
	if _, err = diff.Detect(ctx, brokenDiffs, dopts); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidComparisonOptions for Merge + BrokenPair, got %v", err)
	}

	// 3. Directory rename into repository root ("") disambiguates duplicate basenames.
	eRootDup, _ := makeBlobEntry("dup.txt", object.ModeRegular, append(bytes.Clone(shared), []byte("root\n")...))
	rootDiffs := []diff.TreeDifference{
		{
			Path:   "olddir/dup.txt",
			Old:    diff.Side{Present: true, Path: "olddir/dup.txt", Mode: object.ModeRegular, ID: eSrc1.TargetID(), Entry: eSrc1},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "other/dup.txt",
			Old:    diff.Side{Present: true, Path: "other/dup.txt", Mode: object.ModeRegular, ID: eSrc2.TargetID(), Entry: eSrc2},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "dup.txt",
			New:    diff.Side{Present: true, Path: "dup.txt", Mode: object.ModeRegular, ID: eRootDup.TargetID(), Entry: eRootDup},
			Status: diff.StatusAdded,
		},
	}
	gRoot := diff.DefaultGitDetectionOptions()
	gRoot.Mode = diff.DetectRenames
	gRoot.Merge = &diff.MergeDetectionConfig{
		RelevantSources: map[string]diff.RelevantSourceReason{
			"olddir/dup.txt": diff.RelevantContent,
			"other/dup.txt":  diff.RelevantContent,
		},
		RemovedDirs: map[string]diff.RemovedDirDecision{
			"olddir": diff.DirRelevantForSelf,
		},
		KnownPairs: []diff.KnownPair{
			{OldPath: "olddir/a.txt", NewPath: "a.txt"},
		},
		KeepDirRenameCounts: true,
	}
	dRoot := diff.DefaultDetectionOptions()
	dRoot.Policy = diff.GitDetectionPolicy(gRoot)
	dRoot.Content = diff.EntryContentSource()
	repRoot, err := diff.Detect(ctx, rootDiffs, dRoot)
	if err != nil {
		t.Fatalf("Detect merge root dir rename failed: %v", err)
	}
	if len(repRoot.Evidence.Pairs) != 1 || repRoot.Evidence.Pairs[0].Pass != diff.PassBasename ||
		repRoot.Evidence.Pairs[0].Source.Path != "olddir/dup.txt" || repRoot.Evidence.Pairs[0].Destination.Path != "dup.txt" {
		t.Fatalf("expected olddir/dup.txt -> dup.txt via PassBasename, got %+v", repRoot.Evidence.Pairs)
	}

	// 4. Root directory ("") with DirRelevantForSelf counts undecided root sources
	// as unknown votes so 1 known pair cannot falsely outweigh 2 undecided sources.
	rootShared := bytes.Repeat([]byte("root directory unknown vote line\n"), 12)
	eRootLoc1, _ := makeBlobEntry("b.txt", object.ModeRegular, rootShared)
	eRootLoc2, _ := makeBlobEntry("c.txt", object.ModeRegular, bytes.Repeat([]byte("second root source\n"), 12))
	eRootDst1, _ := makeBlobEntry("sub/b_renamed.txt", object.ModeRegular, append(bytes.Clone(rootShared), []byte("tail\n")...))
	rootUnknownDiffs := []diff.TreeDifference{
		{Path: "b.txt", Old: diff.Side{Present: true, Path: "b.txt", Mode: object.ModeRegular, ID: eRootLoc1.TargetID(), Entry: eRootLoc1}, Status: diff.StatusDeleted},
		{Path: "c.txt", Old: diff.Side{Present: true, Path: "c.txt", Mode: object.ModeRegular, ID: eRootLoc2.TargetID(), Entry: eRootLoc2}, Status: diff.StatusDeleted},
		{Path: "sub/b_renamed.txt", New: diff.Side{Present: true, Path: "sub/b_renamed.txt", Mode: object.ModeRegular, ID: eRootDst1.TargetID(), Entry: eRootDst1}, Status: diff.StatusAdded},
	}
	gRootUnknown := diff.DefaultGitDetectionOptions()
	gRootUnknown.Mode = diff.DetectRenames
	gRootUnknown.Merge = &diff.MergeDetectionConfig{
		RelevantSources: map[string]diff.RelevantSourceReason{
			"b.txt": diff.RelevantLocation,
			"c.txt": diff.RelevantLocation,
		},
		RemovedDirs: map[string]diff.RemovedDirDecision{
			"": diff.DirRelevantForSelf,
		},
		KnownPairs: []diff.KnownPair{
			{OldPath: "a.txt", NewPath: "sub/a.txt"},
		},
		KeepDirRenameCounts: true,
	}
	dRootUnknown := diff.DefaultDetectionOptions()
	dRootUnknown.Policy = diff.GitDetectionPolicy(gRootUnknown)
	dRootUnknown.Content = diff.EntryContentSource()
	repRootUnknown, err := diff.Detect(ctx, rootUnknownDiffs, dRootUnknown)
	if err != nil {
		t.Fatalf("Detect root unknown-vote test failed: %v", err)
	}
	if len(repRootUnknown.Evidence.Pairs) != 1 || repRootUnknown.Evidence.Pairs[0].Source.Path != "b.txt" {
		t.Fatalf("expected b.txt not to be prematurely culled (1 known <= 0 + 2 unknown), got %+v", repRootUnknown.Evidence.Pairs)
	}
}

func TestGitMergeDirectoryRenameProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-merge-config",
		"REQ-tree-compare-content-scope",
	)
	rapid.Check(t, func(rt *rapid.T) {
		knownN := rapid.IntRange(2, 5).Draw(rt, "knownN")
		locN := rapid.IntRange(1, knownN-1).Draw(rt, "locN")

		var knownPairs []diff.KnownPair
		for i := 0; i < knownN; i++ {
			knownPairs = append(knownPairs, diff.KnownPair{
				OldPath: fmt.Sprintf("olddir/known_%d.txt", i),
				NewPath: fmt.Sprintf("newdir/known_%d.txt", i),
			})
		}

		relevant := make(map[string]diff.RelevantSourceReason, locN)
		var diffs []diff.TreeDifference
		var blobs []*testBlob
		for i := 0; i < locN; i++ {
			p := fmt.Sprintf("olddir/loc_%d.txt", i)
			relevant[p] = diff.RelevantLocation
			e, b := makeBlobEntry(p, object.ModeRegular, []byte(fmt.Sprintf("loc content %d\n", i)))
			blobs = append(blobs, b)
			diffs = append(diffs, diff.TreeDifference{
				Path:   p,
				Old:    diff.Side{Present: true, Path: p, Mode: object.ModeRegular, ID: e.TargetID(), Entry: e},
				Status: diff.StatusDeleted,
			})
		}
		eDst, _ := makeBlobEntry("elsewhere/unmatched.txt", object.ModeRegular, []byte("unmatched destination\n"))
		diffs = append(diffs, diff.TreeDifference{
			Path:   "elsewhere/unmatched.txt",
			New:    diff.Side{Present: true, Path: "elsewhere/unmatched.txt", Mode: object.ModeRegular, ID: eDst.TargetID(), Entry: eDst},
			Status: diff.StatusAdded,
		})

		gopts := diff.DefaultGitDetectionOptions()
		gopts.Mode = diff.DetectRenames
		gopts.Merge = &diff.MergeDetectionConfig{
			RelevantSources: relevant,
			RemovedDirs: map[string]diff.RemovedDirDecision{
				"olddir": diff.DirRelevantForSelf,
			},
			KnownPairs:          knownPairs,
			KeepDirRenameCounts: true,
		}
		dopts := diff.DefaultDetectionOptions()
		dopts.Policy = diff.GitDetectionPolicy(gopts)
		dopts.Content = diff.EntryContentSource()

		rep, err := diff.Detect(context.Background(), diffs, dopts)
		if err != nil {
			rt.Fatalf("Detect merge failed: %v", err)
		}
		// Since knownN > locN, olddir -> newdir is strictly determinable before PassSimilarity,
		// so every RelevantLocation source must be culled without reading its blob content.
		for i, b := range blobs {
			if b.openCalls.Load() != 0 {
				rt.Fatalf("loc blob %d opened %d times despite determinable directory majority (known=%d, loc=%d)",
					i, b.openCalls.Load(), knownN, locN)
			}
		}
		if rep.DirRenameCounts["olddir"]["newdir"] != knownN {
			rt.Fatalf("DirRenameCounts[olddir][newdir] = %d, want %d", rep.DirRenameCounts["olddir"]["newdir"], knownN)
		}
	})
}
