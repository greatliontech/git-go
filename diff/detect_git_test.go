package diff_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestGitExactRenamesAndTieBreaking(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-detection-default",
		"REQ-tree-compare-pair-data",
		"REQ-tree-compare-detection-order",
		"REQ-tree-compare-threshold",
		"REQ-tree-compare-pass-order",
		"REQ-tree-compare-exact",
		"REQ-tree-compare-exact-ties",
		"REQ-rename-detect-git-profile",
	)
	ctx := context.Background()

	// Exact rename pass pairs equal non-zero blob IDs across regular/executable
	// and symlink-to-symlink entries, breaking ties by:
	//   +1 unused source
	//   +1 same basename
	//   first source in registration order (REQ-tree-compare-exact, REQ-tree-compare-exact-ties).
	payload := []byte("exact content\n")
	eSrcOther, _ := makeBlobEntry("dir1/other.txt", object.ModeRegular, payload)
	eSrcSameBase, _ := makeBlobEntry("dir2/target.txt", object.ModeExecutable, payload)
	eDst1, _ := makeBlobEntry("out/target.txt", object.ModeRegular, payload)
	eDst2, _ := makeBlobEntry("out/second.txt", object.ModeRegular, payload)

	diffs := []diff.TreeDifference{
		{
			Path:   "dir1/other.txt",
			Old:    diff.Side{Present: true, Path: "dir1/other.txt", Mode: object.ModeRegular, ID: eSrcOther.TargetID(), Entry: eSrcOther},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "dir2/target.txt",
			Old:    diff.Side{Present: true, Path: "dir2/target.txt", Mode: object.ModeExecutable, ID: eSrcSameBase.TargetID(), Entry: eSrcSameBase},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "out/second.txt",
			New:    diff.Side{Present: true, Path: "out/second.txt", Mode: object.ModeRegular, ID: eDst2.TargetID(), Entry: eDst2},
			Status: diff.StatusAdded,
		},
		{
			Path:   "out/target.txt",
			New:    diff.Side{Present: true, Path: "out/target.txt", Mode: object.ModeRegular, ID: eDst1.TargetID(), Entry: eDst1},
			Status: diff.StatusAdded,
		},
	}

	gopts := diff.DefaultGitDetectionOptions()
	gopts.Mode = diff.DetectRenames
	gopts.MinimumScore = diff.MaxGitScore // 100% runs only exact pass (REQ-tree-compare-threshold)
	dopts := diff.DefaultDetectionOptions()
	dopts.Policy = diff.GitDetectionPolicy(gopts)

	rep, err := diff.Detect(ctx, diffs, dopts)
	if err != nil {
		t.Fatalf("Detect exact failed: %v", err)
	}
	if rep.Evidence.PolicyName != "git" {
		t.Fatalf("PolicyName = %q, want %q", rep.Evidence.PolicyName, "git")
	}
	if len(rep.Evidence.PassesRun) != 1 || rep.Evidence.PassesRun[0] != diff.PassExact {
		t.Fatalf("expected only PassExact to run at MinimumScore=60000, got %+v", rep.Evidence.PassesRun)
	}
	if len(rep.Differences) != 2 {
		t.Fatalf("expected 2 exact renames, got %+v", rep.Differences)
	}
	// During exact tie-breaking, out/target.txt and dir2/target.txt share basename "target.txt" (+1),
	// so out/target.txt pairs with dir2/target.txt and out/second.txt pairs with dir1/other.txt.
	if rep.Differences[0].Path != "out/second.txt" || rep.Differences[0].Old.Path != "dir1/other.txt" || rep.Differences[0].Status != diff.StatusRenamed {
		t.Fatalf("unexpected diff[0]: %+v", rep.Differences[0])
	}
	if rep.Differences[1].Path != "out/target.txt" || rep.Differences[1].Old.Path != "dir2/target.txt" || rep.Differences[1].Status != diff.StatusRenamed {
		t.Fatalf("unexpected diff[1]: %+v", rep.Differences[1])
	}

	// Exact search considers all identical-ID alternatives without an arbitrary cap:
	// place the matching-basename source after 110 other identical-ID deletions.
	var manyDiffs []diff.TreeDifference
	for i := range 110 {
		p := fmt.Sprintf("bulk/other_%03d.txt", i)
		e, _ := makeBlobEntry(p, object.ModeRegular, payload)
		manyDiffs = append(manyDiffs, diff.TreeDifference{
			Path:   p,
			Old:    diff.Side{Present: true, Path: p, Mode: object.ModeRegular, ID: e.TargetID(), Entry: e},
			Status: diff.StatusDeleted,
		})
	}
	eLate, _ := makeBlobEntry("late/needle.txt", object.ModeRegular, payload)
	eNeedleDst, _ := makeBlobEntry("dst/needle.txt", object.ModeRegular, payload)
	manyDiffs = append(manyDiffs,
		diff.TreeDifference{
			Path:   "late/needle.txt",
			Old:    diff.Side{Present: true, Path: "late/needle.txt", Mode: object.ModeRegular, ID: eLate.TargetID(), Entry: eLate},
			Status: diff.StatusDeleted,
		},
		diff.TreeDifference{
			Path:   "dst/needle.txt",
			New:    diff.Side{Present: true, Path: "dst/needle.txt", Mode: object.ModeRegular, ID: eNeedleDst.TargetID(), Entry: eNeedleDst},
			Status: diff.StatusAdded,
		},
	)
	manyRep, err := diff.Detect(ctx, manyDiffs, dopts)
	if err != nil {
		t.Fatalf("Detect >100 exact candidates failed: %v", err)
	}
	if len(manyRep.Evidence.Pairs) != 1 || manyRep.Evidence.Pairs[0].Source.Path != "late/needle.txt" {
		t.Fatalf("expected late/needle.txt beyond 100 candidates to win same-basename tie, got %+v", manyRep.Evidence.Pairs)
	}
}

func TestGitEmptyBlobsAndBasenamePass(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-pass-order",
		"REQ-tree-compare-empty-sources",
		"REQ-tree-compare-basename-enabled",
		"REQ-tree-compare-basename-minimum",
		"REQ-tree-compare-basename-pairs",
		"REQ-rename-detect-git-profile",
	)
	ctx := context.Background()

	// 1. Empty blobs participate by default in diff configuration, and are excluded
	// when ExcludeEmptyBlobs is true or Merge != nil (REQ-tree-compare-empty-sources).
	eEmptyOld, _ := makeBlobEntry("old_empty.txt", object.ModeRegular, nil)
	eEmptyNew, _ := makeBlobEntry("new_empty.txt", object.ModeRegular, nil)
	emptyDiffs := []diff.TreeDifference{
		{
			Path:   "old_empty.txt",
			Old:    diff.Side{Present: true, Path: "old_empty.txt", Mode: object.ModeRegular, ID: eEmptyOld.TargetID(), Entry: eEmptyOld},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "new_empty.txt",
			New:    diff.Side{Present: true, Path: "new_empty.txt", Mode: object.ModeRegular, ID: eEmptyNew.TargetID(), Entry: eEmptyNew},
			Status: diff.StatusAdded,
		},
	}

	gDefault := diff.DefaultGitDetectionOptions()
	gDefault.Mode = diff.DetectRenames
	dDefault := diff.DefaultDetectionOptions()
	dDefault.Policy = diff.GitDetectionPolicy(gDefault)
	repDefault, err := diff.Detect(ctx, emptyDiffs, dDefault)
	if err != nil {
		t.Fatalf("Detect default empty blobs failed: %v", err)
	}
	if len(repDefault.Differences) != 1 || repDefault.Differences[0].Status != diff.StatusRenamed {
		t.Fatalf("expected empty blobs to pair as R100 by default, got %+v", repDefault.Differences)
	}

	gExcluded := diff.DefaultGitDetectionOptions()
	gExcluded.Mode = diff.DetectRenames
	gExcluded.ExcludeEmptyBlobs = true
	dExcluded := diff.DefaultDetectionOptions()
	dExcluded.Policy = diff.GitDetectionPolicy(gExcluded)
	repExcluded, err := diff.Detect(ctx, emptyDiffs, dExcluded)
	if err != nil {
		t.Fatalf("Detect ExcludeEmptyBlobs failed: %v", err)
	}
	if len(repExcluded.Differences) != 2 || repExcluded.Evidence.CandidateSources != 0 {
		t.Fatalf("expected empty blobs to be excluded when ExcludeEmptyBlobs=true, got %+v", repExcluded)
	}

	// 2. Basename pass runs when Mode == DetectRenames and no broken pair was registered,
	// pairing unique basenames; it is skipped when Mode == DetectCopies or when a broken pair
	// was registered (REQ-tree-compare-basename-enabled, REQ-tree-compare-basename-pairs).
	baseText := bytes.Repeat([]byte("shared line for basename pass\n"), 10)
	modText := append(bytes.Clone(baseText), []byte("extra line\n")...)
	eBaseOld, _ := makeBlobEntry("a/unique.txt", object.ModeRegular, baseText)
	eBaseNew, _ := makeBlobEntry("b/unique.txt", object.ModeRegular, modText)

	baseDiffs := []diff.TreeDifference{
		{
			Path:   "a/unique.txt",
			Old:    diff.Side{Present: true, Path: "a/unique.txt", Mode: object.ModeRegular, ID: eBaseOld.TargetID(), Entry: eBaseOld},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "b/unique.txt",
			New:    diff.Side{Present: true, Path: "b/unique.txt", Mode: object.ModeRegular, ID: eBaseNew.TargetID(), Entry: eBaseNew},
			Status: diff.StatusAdded,
		},
	}

	dBase := diff.DefaultDetectionOptions()
	dBase.Policy = diff.GitDetectionPolicy(gDefault)
	dBase.Content = diff.EntryContentSource()
	repBase, err := diff.Detect(ctx, baseDiffs, dBase)
	if err != nil {
		t.Fatalf("Detect basename pass failed: %v", err)
	}
	if len(repBase.Differences) != 1 || repBase.Differences[0].Evidence.Pass != diff.PassBasename {
		t.Fatalf("expected pairing in PassBasename, got %+v", repBase.Differences)
	}

	// When BrokenPair is true on a source, PassBasename is skipped and PassSimilarity runs instead
	// (REQ-tree-compare-basename-enabled).
	brokenDiffs := []diff.TreeDifference{
		{
			Path:       "a/unique.txt",
			Old:        diff.Side{Present: true, Path: "a/unique.txt", Mode: object.ModeRegular, ID: eBaseOld.TargetID(), Entry: eBaseOld},
			Status:     diff.StatusDeleted,
			Score:      diff.GitScore(45000),
			BrokenPair: true,
		},
		{
			Path:   "b/unique.txt",
			New:    diff.Side{Present: true, Path: "b/unique.txt", Mode: object.ModeRegular, ID: eBaseNew.TargetID(), Entry: eBaseNew},
			Status: diff.StatusAdded,
		},
	}
	repBroken, err := diff.Detect(ctx, brokenDiffs, dBase)
	if err != nil {
		t.Fatalf("Detect with broken source failed: %v", err)
	}
	if len(repBroken.Differences) != 1 || repBroken.Differences[0].Evidence.Pass != diff.PassSimilarity {
		t.Fatalf("expected PassBasename skipped and PassSimilarity used when broken source exists, got %+v", repBroken.Evidence)
	}

	// Broken pair whose new half is an empty blob excluded by ExcludeEmptyBlobs
	// must not mis-associate its broken deletion half with the next unrelated destination.
	otherText := bytes.Repeat([]byte("distinct other payload\n"), 10)
	eOtherSrc, _ := makeBlobEntry("other_src.txt", object.ModeRegular, otherText)
	eOtherDst, _ := makeBlobEntry("other_dst.txt", object.ModeRegular, otherText)
	brokenEmptyNewDiffs := []diff.TreeDifference{
		{
			Path:       "rewritten.txt",
			Old:        diff.Side{Present: true, Path: "rewritten.txt", Mode: object.ModeRegular, ID: eBaseOld.TargetID(), Entry: eBaseOld},
			New:        diff.Side{Present: false, Path: "rewritten.txt"},
			Status:     diff.StatusDeleted,
			Score:      diff.GitScore(diff.MaxGitScore),
			BrokenPair: true,
		},
		{
			Path:       "rewritten.txt",
			Old:        diff.Side{Present: false, Path: "rewritten.txt"},
			New:        diff.Side{Present: true, Path: "rewritten.txt", Mode: object.ModeRegular, ID: eEmptyNew.TargetID(), Entry: eEmptyNew},
			Status:     diff.StatusAdded,
			Score:      diff.GitScore(diff.MaxGitScore),
			BrokenPair: true,
		},
		{
			Path:   "other_src.txt",
			Old:    diff.Side{Present: true, Path: "other_src.txt", Mode: object.ModeRegular, ID: eOtherSrc.TargetID(), Entry: eOtherSrc},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "other_dst.txt",
			New:    diff.Side{Present: true, Path: "other_dst.txt", Mode: object.ModeRegular, ID: eOtherDst.TargetID(), Entry: eOtherDst},
			Status: diff.StatusAdded,
		},
	}
	repBrokenEmpty, err := diff.Detect(ctx, brokenEmptyNewDiffs, dExcluded)
	if err != nil {
		t.Fatalf("Detect broken pair with excluded empty new half failed: %v", err)
	}
	// rewritten.txt halves survive unpaired (so MergeBroken rejoins them into M100),
	// while other_src.txt -> other_dst.txt pairs cleanly as R100.
	mergedBrokenEmpty := diff.MergeBroken(repBrokenEmpty.Differences)
	if len(mergedBrokenEmpty) != 2 || mergedBrokenEmpty[0].Path != "rewritten.txt" || mergedBrokenEmpty[0].Status != diff.StatusModified ||
		mergedBrokenEmpty[1].Status != diff.StatusRenamed || mergedBrokenEmpty[1].Path != "other_dst.txt" {
		t.Fatalf("expected rewritten.txt rejoined + other_dst.txt renamed, got %+v", mergedBrokenEmpty)
	}
}

func TestGitSimilarityRankingCopiesAndRenameLimits(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-copy-inventory",
		"REQ-tree-compare-source-order",
		"REQ-tree-compare-copy-strength",
		"REQ-tree-compare-result-classification",
		"REQ-tree-compare-similarity-types",
		"REQ-tree-compare-similarity-rank",
		"REQ-tree-compare-similarity-ties",
		"REQ-tree-compare-limit-defaults",
		"REQ-tree-compare-limit",
		"REQ-tree-compare-limit-harder",
		"REQ-tree-compare-limit-report",
		"REQ-rename-detect-git-profile",
		"REQ-rename-detect-search-report",
	)
	ctx := context.Background()

	// 1. Copy detection (-C) and harder copy detection (-C -C) with interleaved CopySources
	// (REQ-tree-compare-copy-strength, REQ-tree-compare-copy-inventory, REQ-tree-compare-source-order, REQ-tree-compare-result-classification).
	sharedContent := bytes.Repeat([]byte("common line of code\n"), 10)
	slightMod := append(bytes.Clone(sharedContent), []byte("footer\n")...)

	eUnchanged, _ := makeBlobEntry("a_unchanged.txt", object.ModeRegular, sharedContent)
	eAddedCopy, _ := makeBlobEntry("z_copy.txt", object.ModeRegular, slightMod)

	harderDiffs := []diff.TreeDifference{
		{
			Path:   "z_copy.txt",
			New:    diff.Side{Present: true, Path: "z_copy.txt", Mode: object.ModeRegular, ID: eAddedCopy.TargetID(), Entry: eAddedCopy},
			Status: diff.StatusAdded,
		},
	}
	copySources := []diff.Side{
		{Present: true, Path: "a_unchanged.txt", Mode: object.ModeRegular, ID: eUnchanged.TargetID(), Entry: eUnchanged},
	}

	// Missing CopySources when FindCopiesHarder is true fails with ErrInvalidComparisonOptions.
	gHarder := diff.DefaultGitDetectionOptions()
	gHarder.Mode = diff.DetectCopies
	gHarder.FindCopiesHarder = true
	dMissingInv := diff.DefaultDetectionOptions()
	dMissingInv.Policy = diff.GitDetectionPolicy(gHarder)
	if _, err := diff.Detect(ctx, harderDiffs, dMissingInv); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidComparisonOptions when CopySources is nil, got %v", err)
	}

	dHarder := diff.DefaultDetectionOptions()
	dHarder.Policy = diff.GitDetectionPolicy(gHarder)
	dHarder.CopySources = copySources
	dHarder.Content = diff.EntryContentSource()
	repHarder, err := diff.Detect(ctx, harderDiffs, dHarder)
	if err != nil {
		t.Fatalf("Detect FindCopiesHarder failed: %v", err)
	}
	if len(repHarder.Differences) != 1 ||
		repHarder.Differences[0].Status != diff.StatusCopied ||
		repHarder.Differences[0].Old.Path != "a_unchanged.txt" ||
		!repHarder.Differences[0].Evidence.FromCopyInventory {
		t.Fatalf("expected C pairing from CopySources, got %+v", repHarder.Differences)
	}

	// 2. RenameLimit exceeded:
	// - When FindCopiesHarder is true and dropping unmodified copy sources brings the matrix
	//   within RenameLimit, DegradedHarderCopies is true and PassSimilarity still runs
	//   over modified/deleted sources (REQ-tree-compare-limit-harder, REQ-tree-compare-limit-report).
	// - When modified/deleted sources alone exceed RenameLimit, ExhaustiveSkipped is true
	//   and PassSimilarity is skipped (REQ-tree-compare-limit, REQ-tree-compare-limit-report).
	eDel1, _ := makeBlobEntry("del1.txt", object.ModeRegular, sharedContent)
	eAdd1, _ := makeBlobEntry("add1.txt", object.ModeRegular, slightMod)
	eAdd2, _ := makeBlobEntry("add2.txt", object.ModeRegular, append(bytes.Clone(sharedContent), []byte("two\n")...))
	cs1 := diff.Side{Present: true, Path: "cs1.txt", Mode: object.ModeRegular, ID: eUnchanged.TargetID(), Entry: eUnchanged}
	cs2 := diff.Side{Present: true, Path: "cs2.txt", Mode: object.ModeRegular, ID: eUnchanged.TargetID(), Entry: eUnchanged}

	// 1 deleted source + 2 unmodified copy sources = 3 sources, 1 destination -> 3*1 > 1*1,
	// but without unmodified copy sources: 1*1 <= 1*1 -> degrades -C -C to -C!
	gDegraded := diff.DefaultGitDetectionOptions()
	gDegraded.Mode = diff.DetectCopies
	gDegraded.FindCopiesHarder = true
	gDegraded.RenameLimit = 1
	dDegraded := diff.DefaultDetectionOptions()
	dDegraded.Policy = diff.GitDetectionPolicy(gDegraded)
	dDegraded.CopySources = []diff.Side{cs1, cs2}
	dDegraded.Content = diff.EntryContentSource()

	repDegraded, err := diff.Detect(ctx, []diff.TreeDifference{
		{
			Path:   "del1.txt",
			Old:    diff.Side{Present: true, Path: "del1.txt", Mode: object.ModeRegular, ID: eDel1.TargetID(), Entry: eDel1},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "add1.txt",
			New:    diff.Side{Present: true, Path: "add1.txt", Mode: object.ModeRegular, ID: eAdd1.TargetID(), Entry: eAdd1},
			Status: diff.StatusAdded,
		},
	}, dDegraded)
	if err != nil {
		t.Fatalf("Detect degraded harder copies failed: %v", err)
	}
	if !repDegraded.Evidence.DegradedHarderCopies || repDegraded.Evidence.ExhaustiveSkipped {
		t.Fatalf("expected DegradedHarderCopies=true ExhaustiveSkipped=false, got %+v", repDegraded.Evidence)
	}
	if len(repDegraded.Differences) != 1 || repDegraded.Differences[0].Status != diff.StatusRenamed {
		t.Fatalf("expected del1.txt -> add1.txt rename after degradation, got %+v", repDegraded.Differences)
	}

	// 1 deleted source + 2 destinations with RenameLimit = 1 -> 1*2 > 1*1 -> ExhaustiveSkipped!
	gSkipped := diff.DefaultGitDetectionOptions()
	gSkipped.Mode = diff.DetectCopies
	gSkipped.RenameLimit = 1
	dSkipped := diff.DefaultDetectionOptions()
	dSkipped.Policy = diff.GitDetectionPolicy(gSkipped)
	dSkipped.Content = diff.EntryContentSource()

	repSkipped, err := diff.Detect(ctx, []diff.TreeDifference{
		{
			Path:   "del1.txt",
			Old:    diff.Side{Present: true, Path: "del1.txt", Mode: object.ModeRegular, ID: eDel1.TargetID(), Entry: eDel1},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "add1.txt",
			New:    diff.Side{Present: true, Path: "add1.txt", Mode: object.ModeRegular, ID: eAdd1.TargetID(), Entry: eAdd1},
			Status: diff.StatusAdded,
		},
		{
			Path:   "add2.txt",
			New:    diff.Side{Present: true, Path: "add2.txt", Mode: object.ModeRegular, ID: eAdd2.TargetID(), Entry: eAdd2},
			Status: diff.StatusAdded,
		},
	}, dSkipped)
	if err != nil {
		t.Fatalf("Detect exhaustive skipped failed: %v", err)
	}
	if !repSkipped.Evidence.ExhaustiveSkipped || !repSkipped.Evidence.RemainingUnknown || repSkipped.Evidence.SuggestedLimit < 2 {
		t.Fatalf("expected ExhaustiveSkipped=true RemainingUnknown=true SuggestedLimit>=2, got %+v", repSkipped.Evidence)
	}

	// 3. Similarity pass evaluates all eligible pairs meeting MinimumScore without
	// a fixed per-destination slot cap: 5 sources compete across 5 destinations
	// where dst_last scores slightly higher against src_0..src_3 (which are won at
	// higher scores by dst_0..dst_3) and must still pair with its 5th candidate src_4.
	var uncappedDiffs []diff.TreeDifference
	scores := map[string]int{
		"s0->d0": 59000, "s1->d1": 59000, "s2->d2": 59000, "s3->d3": 59000,
		"s0->d4": 50000, "s1->d4": 49000, "s2->d4": 48000, "s3->d4": 47000, "s4->d4": 46000,
	}
	for i := range 5 {
		sp := fmt.Sprintf("src/s%d.txt", i)
		e, _ := makeBlobEntry(sp, object.ModeRegular, []byte(fmt.Sprintf("source %d\n", i)))
		uncappedDiffs = append(uncappedDiffs, diff.TreeDifference{
			Path:   sp,
			Old:    diff.Side{Present: true, Path: sp, Mode: object.ModeRegular, ID: e.TargetID(), Entry: e},
			Status: diff.StatusDeleted,
		})
	}
	for i := range 5 {
		dp := fmt.Sprintf("dst/d%d.txt", i)
		e, _ := makeBlobEntry(dp, object.ModeRegular, []byte(fmt.Sprintf("dest %d\n", i)))
		uncappedDiffs = append(uncappedDiffs, diff.TreeDifference{
			Path:   dp,
			New:    diff.Side{Present: true, Path: dp, Mode: object.ModeRegular, ID: e.TargetID(), Entry: e},
			Status: diff.StatusAdded,
		})
	}
	gUncapped := diff.DefaultGitDetectionOptions()
	gUncapped.Mode = diff.DetectRenames
	gUncapped.Scorer = diff.ScorerFunc(func(_ context.Context, req diff.ScoreRequest) (diff.Score, error) {
		key := fmt.Sprintf("%s->%s", req.Source.Path[4:6], req.Destination.Path[4:6])
		return diff.GitScore(scores[key]), nil
	})
	dUncapped := diff.DefaultDetectionOptions()
	dUncapped.Policy = diff.GitDetectionPolicy(gUncapped)
	repUncapped, err := diff.Detect(ctx, uncappedDiffs, dUncapped)
	if err != nil {
		t.Fatalf("Detect uncapped similarity failed: %v", err)
	}
	if len(repUncapped.Evidence.Pairs) != 5 {
		t.Fatalf("expected all 5 destinations paired (including 5th candidate s4->d4), got %+v", repUncapped.Evidence.Pairs)
	}
	lastPair := repUncapped.Evidence.Pairs[4]
	if lastPair.Source.Path != "src/s4.txt" || lastPair.Destination.Path != "dst/d4.txt" || lastPair.Score.Value != 46000 {
		t.Fatalf("expected 5th candidate s4->d4 (46000), got %+v", lastPair)
	}

	// 4. Large RenameLimit values (half-word bit shift and math.MaxInt) must not
	// overflow uint64 squaring and falsely skip PassSimilarity (use 2 sources x 1
	// destination so 2*1 > 1 also catches (2^63-1)^2 == 1 mod 2^64 wraparound).
	eDel2, _ := makeBlobEntry("del2.txt", object.ModeRegular, append(bytes.Clone(sharedContent), []byte("alt\n")...))
	for _, bigLim := range []int{int(uint(1) << (bits.UintSize / 2)), math.MaxInt} {
		gBig := diff.DefaultGitDetectionOptions()
		gBig.Mode = diff.DetectRenames
		gBig.RenameLimit = bigLim
		dBig := diff.DefaultDetectionOptions()
		dBig.Policy = diff.GitDetectionPolicy(gBig)
		dBig.Content = diff.EntryContentSource()
		repBig, err := diff.Detect(ctx, []diff.TreeDifference{
			{
				Path:   "del1.txt",
				Old:    diff.Side{Present: true, Path: "del1.txt", Mode: object.ModeRegular, ID: eDel1.TargetID(), Entry: eDel1},
				Status: diff.StatusDeleted,
			},
			{
				Path:   "del2.txt",
				Old:    diff.Side{Present: true, Path: "del2.txt", Mode: object.ModeRegular, ID: eDel2.TargetID(), Entry: eDel2},
				Status: diff.StatusDeleted,
			},
			{
				Path:   "add1.txt",
				New:    diff.Side{Present: true, Path: "add1.txt", Mode: object.ModeRegular, ID: eAdd1.TargetID(), Entry: eAdd1},
				Status: diff.StatusAdded,
			},
		}, dBig)
		if err != nil {
			t.Fatalf("Detect(RenameLimit=%d) failed: %v", bigLim, err)
		}
		if repBig.Evidence.ExhaustiveSkipped || len(repBig.Evidence.Pairs) != 1 {
			t.Fatalf("RenameLimit=%d falsely skipped exhaustive pass: %+v", bigLim, repBig.Evidence)
		}
	}

	// 5. Ranking tie-breakers: equal score prefers sameBase, then destination order
	// (dstIdx), then source order (srcIdx); two-phase DetectCopies assigns unused
	// sources before reusing already-paired sources; and reusing one deleted source
	// across 2+ destinations classifies earlier uses as Copy ('C') and the final
	// output pairing as Rename ('R').
	tieScorer := func(scoreTable map[string]int) diff.Scorer {
		return diff.ScorerFunc(func(_ context.Context, req diff.ScoreRequest) (diff.Score, error) {
			return diff.GitScore(scoreTable[req.Source.Path+"->"+req.Destination.Path]), nil
		})
	}
	makeSidePair := func(path string, body string) diff.Side {
		e, _ := makeBlobEntry(path, object.ModeRegular, []byte(body))
		return diff.Side{Present: true, Path: path, Mode: object.ModeRegular, ID: e.TargetID(), Entry: e}
	}

	// 5a-i. Dedicated sameBase tie-break: two deleted sources tie at 40000 (below
	// basename threshold 45000 so PassSimilarity runs) against one destination;
	// old/target.txt (srcIdx=1, sameBase=true) must beat old/a.txt (srcIdx=0).
	sameBaseDiffs := []diff.TreeDifference{
		{Path: "old/a.txt", Old: makeSidePair("old/a.txt", "src a"), Status: diff.StatusDeleted},
		{Path: "old/target.txt", Old: makeSidePair("old/target.txt", "src target"), Status: diff.StatusDeleted},
		{Path: "new/target.txt", New: makeSidePair("new/target.txt", "dst target"), Status: diff.StatusAdded},
	}
	gSameBase := diff.DefaultGitDetectionOptions()
	gSameBase.Mode = diff.DetectRenames
	gSameBase.Scorer = tieScorer(map[string]int{
		"old/a.txt->new/target.txt":      40000,
		"old/target.txt->new/target.txt": 40000,
	})
	dSameBase := diff.DefaultDetectionOptions()
	dSameBase.Policy = diff.GitDetectionPolicy(gSameBase)
	repSameBase, err := diff.Detect(ctx, sameBaseDiffs, dSameBase)
	if err != nil {
		t.Fatalf("Detect sameBase tie-breaker failed: %v", err)
	}
	if len(repSameBase.Evidence.Pairs) != 1 ||
		repSameBase.Evidence.Pairs[0].Pass != diff.PassSimilarity ||
		repSameBase.Evidence.Pairs[0].Source.Path != "old/target.txt" ||
		repSameBase.Evidence.Pairs[0].Destination.Path != "new/target.txt" {
		t.Fatalf("expected old/target.txt to win sameBase tie in PassSimilarity, got %+v", repSameBase.Evidence.Pairs)
	}

	// 5a-ii. Among equal (score, sameBase), earlier dstIdx wins contested source,
	// and earlier srcIdx wins for the same destination.
	tieDiffs := []diff.TreeDifference{
		{Path: "old/a.txt", Old: makeSidePair("old/a.txt", "src a"), Status: diff.StatusDeleted},
		{Path: "old/c.txt", Old: makeSidePair("old/c.txt", "src c"), Status: diff.StatusDeleted},
		{Path: "new/first.txt", New: makeSidePair("new/first.txt", "dst first"), Status: diff.StatusAdded},
		{Path: "new/second.txt", New: makeSidePair("new/second.txt", "dst second"), Status: diff.StatusAdded},
	}
	gTie := diff.DefaultGitDetectionOptions()
	gTie.Mode = diff.DetectRenames
	gTie.Scorer = tieScorer(map[string]int{
		"old/a.txt->new/first.txt":  40000,
		"old/c.txt->new/first.txt":  40000,
		"old/a.txt->new/second.txt": 40000,
		"old/c.txt->new/second.txt": 40000,
	})
	dTie := diff.DefaultDetectionOptions()
	dTie.Policy = diff.GitDetectionPolicy(gTie)
	repTie, err := diff.Detect(ctx, tieDiffs, dTie)
	if err != nil {
		t.Fatalf("Detect dstIdx/srcIdx tie-breakers failed: %v", err)
	}
	if len(repTie.Differences) != 2 ||
		repTie.Differences[0].Old.Path != "old/a.txt" || repTie.Differences[0].Path != "new/first.txt" ||
		repTie.Differences[1].Old.Path != "old/c.txt" || repTie.Differences[1].Path != "new/second.txt" {
		t.Fatalf("unexpected dstIdx/srcIdx tie-breaker pairings: %+v", repTie.Differences)
	}

	// 5b. Two-phase DetectCopies assigns unused lower-scoring source (src2 -> dst2 at 35000)
	// before allowing source reuse (src1 -> dst2 at 50000 after src1 -> dst1 at 55000).
	twoPhaseDiffs := []diff.TreeDifference{
		{Path: "s1.txt", Old: makeSidePair("s1.txt", "one"), Status: diff.StatusDeleted},
		{Path: "s2.txt", Old: makeSidePair("s2.txt", "two"), Status: diff.StatusDeleted},
		{Path: "d1.txt", New: makeSidePair("d1.txt", "dest one"), Status: diff.StatusAdded},
		{Path: "d2.txt", New: makeSidePair("d2.txt", "dest two"), Status: diff.StatusAdded},
	}
	gTwoPhase := diff.DefaultGitDetectionOptions()
	gTwoPhase.Mode = diff.DetectCopies
	gTwoPhase.Scorer = tieScorer(map[string]int{
		"s1.txt->d1.txt": 55000,
		"s1.txt->d2.txt": 50000,
		"s2.txt->d2.txt": 35000,
	})
	dTwoPhase := diff.DefaultDetectionOptions()
	dTwoPhase.Policy = diff.GitDetectionPolicy(gTwoPhase)
	repTwoPhase, err := diff.Detect(ctx, twoPhaseDiffs, dTwoPhase)
	if err != nil {
		t.Fatalf("Detect two-phase copies failed: %v", err)
	}
	if len(repTwoPhase.Differences) != 2 ||
		repTwoPhase.Differences[0].Old.Path != "s1.txt" || repTwoPhase.Differences[0].Status != diff.StatusRenamed ||
		repTwoPhase.Differences[1].Old.Path != "s2.txt" || repTwoPhase.Differences[1].Status != diff.StatusRenamed {
		t.Fatalf("expected unused s2.txt to pair with d2.txt before reusing s1.txt, got %+v", repTwoPhase.Differences)
	}

	// 5c. Deleted source reused across 2 destinations emits Copy ('C') first and Rename ('R') last.
	multiCopyDiffs := []diff.TreeDifference{
		{Path: "only_src.txt", Old: makeSidePair("only_src.txt", "deleted source"), Status: diff.StatusDeleted},
		{Path: "copy_first.txt", New: makeSidePair("copy_first.txt", "copy 1"), Status: diff.StatusAdded},
		{Path: "rename_last.txt", New: makeSidePair("rename_last.txt", "copy 2"), Status: diff.StatusAdded},
	}
	gMultiCopy := diff.DefaultGitDetectionOptions()
	gMultiCopy.Mode = diff.DetectCopies
	gMultiCopy.Scorer = tieScorer(map[string]int{
		"only_src.txt->copy_first.txt":  50000,
		"only_src.txt->rename_last.txt": 45000,
	})
	dMultiCopy := diff.DefaultDetectionOptions()
	dMultiCopy.Policy = diff.GitDetectionPolicy(gMultiCopy)
	repMultiCopy, err := diff.Detect(ctx, multiCopyDiffs, dMultiCopy)
	if err != nil {
		t.Fatalf("Detect multi-destination deleted source failed: %v", err)
	}
	if len(repMultiCopy.Differences) != 2 ||
		repMultiCopy.Differences[0].Path != "copy_first.txt" || repMultiCopy.Differences[0].Status != diff.StatusCopied ||
		repMultiCopy.Differences[1].Path != "rename_last.txt" || repMultiCopy.Differences[1].Status != diff.StatusRenamed {
		t.Fatalf("expected C then R for reused deleted source, got %+v", repMultiCopy.Differences)
	}

	// 6. When a broken pair is present under DetectRenames, sources already consumed
	// in PassExact or marked used below MergeScore must NOT be read during PassSimilarity.
	exactBody := bytes.Repeat([]byte("exact consumed line\n"), 12)
	eExSrc, bExSrc := makeBlobEntry("ex_src.txt", object.ModeRegular, exactBody)
	eExDst, _ := makeBlobEntry("ex_dst.txt", object.ModeRegular, exactBody)
	eBrkBelowSrc, bBrkBelowSrc := makeBlobEntry("brk.txt", object.ModeRegular, bytes.Repeat([]byte("broken below merge\n"), 12))
	eBrkBelowDst, _ := makeBlobEntry("brk.txt", object.ModeRegular, bytes.Repeat([]byte("new broken target!\n"), 12))
	eUnmatchedDst, _ := makeBlobEntry("unmatched.txt", object.ModeRegular, bytes.Repeat([]byte("unmatched file line\n"), 12))
	brokenScopeDiffs := []diff.TreeDifference{
		{Path: "ex_src.txt", Old: diff.Side{Present: true, Path: "ex_src.txt", Mode: object.ModeRegular, ID: eExSrc.TargetID(), Entry: eExSrc}, Status: diff.StatusDeleted},
		{Path: "ex_dst.txt", New: diff.Side{Present: true, Path: "ex_dst.txt", Mode: object.ModeRegular, ID: eExDst.TargetID(), Entry: eExDst}, Status: diff.StatusAdded},
		{Path: "brk.txt", Old: diff.Side{Present: true, Path: "brk.txt", Mode: object.ModeRegular, ID: eBrkBelowSrc.TargetID(), Entry: eBrkBelowSrc}, New: diff.Side{Path: "brk.txt"}, Status: diff.StatusDeleted, BrokenPair: true},
		{Path: "brk.txt", Old: diff.Side{Path: "brk.txt"}, New: diff.Side{Present: true, Path: "brk.txt", Mode: object.ModeRegular, ID: eBrkBelowDst.TargetID(), Entry: eBrkBelowDst}, Status: diff.StatusAdded, BrokenPair: true},
		{Path: "unmatched.txt", New: diff.Side{Present: true, Path: "unmatched.txt", Mode: object.ModeRegular, ID: eUnmatchedDst.TargetID(), Entry: eUnmatchedDst}, Status: diff.StatusAdded},
	}
	gScope := diff.DefaultGitDetectionOptions()
	gScope.Mode = diff.DetectRenames
	dScope := diff.DefaultDetectionOptions()
	dScope.Policy = diff.GitDetectionPolicy(gScope)
	dScope.Content = diff.EntryContentSource()
	if _, err := diff.Detect(ctx, brokenScopeDiffs, dScope); err != nil {
		t.Fatalf("Detect with exact + broken-below-merge failed: %v", err)
	}
	if bExSrc.openCalls.Load() != 0 || bBrkBelowSrc.openCalls.Load() != 0 {
		t.Fatalf("expected 0 openCalls on consumed exact & below-merge broken sources, got (%d, %d)",
			bExSrc.openCalls.Load(), bBrkBelowSrc.openCalls.Load())
	}

	// 7. Under literal -B0%/0%, a broken deletion carrying retained GitScore(0)
	// (ScoreProvenanceDetected) remains eligible as an unused rename source.
	eZeroRetSrc, _ := makeBlobEntry("zero_ret.txt", object.ModeRegular, exactBody)
	eZeroRetDst, _ := makeBlobEntry("zero_ret_moved.txt", object.ModeRegular, append(bytes.Clone(exactBody), []byte("tail\n")...))
	zeroRetDiffs := []diff.TreeDifference{
		{
			Path:       "zero_ret.txt",
			Old:        diff.Side{Present: true, Path: "zero_ret.txt", Mode: object.ModeRegular, ID: eZeroRetSrc.TargetID(), Entry: eZeroRetSrc},
			Status:     diff.StatusDeleted,
			Score:      diff.GitScore(0), // retained score 0 under -B0%/0%
			BrokenPair: true,
		},
		{
			Path:   "zero_ret_moved.txt",
			New:    diff.Side{Present: true, Path: "zero_ret_moved.txt", Mode: object.ModeRegular, ID: eZeroRetDst.TargetID(), Entry: eZeroRetDst},
			Status: diff.StatusAdded,
		},
	}
	repZeroRet, err := diff.Detect(ctx, zeroRetDiffs, dScope)
	if err != nil {
		t.Fatalf("Detect retained GitScore(0) broken source failed: %v", err)
	}
	if len(repZeroRet.Evidence.Pairs) != 1 || repZeroRet.Evidence.Pairs[0].Source.Path != "zero_ret.txt" {
		t.Fatalf("expected broken source with retained GitScore(0) to pair as rename, got %+v", repZeroRet.Evidence.Pairs)
	}

	// 8. Custom Scorer with custom ScoreScheme preserves its Score.Scheme through PassSimilarity.
	const customScheme diff.ScoreScheme = "custom-similarity-v1"
	gCustomScheme := diff.DefaultGitDetectionOptions()
	gCustomScheme.Mode = diff.DetectRenames
	gCustomScheme.Scorer = customSchemeScorer{scheme: customScheme, value: 42000}
	dCustomScheme := diff.DefaultDetectionOptions()
	dCustomScheme.Policy = diff.GitDetectionPolicy(gCustomScheme)
	repCustomScheme, err := diff.Detect(ctx, []diff.TreeDifference{
		{Path: "cs_src.txt", Old: makeSidePair("cs_src.txt", "custom src"), Status: diff.StatusDeleted},
		{Path: "cs_dst.txt", New: makeSidePair("cs_dst.txt", "custom dst"), Status: diff.StatusAdded},
	}, dCustomScheme)
	if err != nil {
		t.Fatalf("Detect custom scheme scorer failed: %v", err)
	}
	if len(repCustomScheme.Evidence.Pairs) != 1 || repCustomScheme.Evidence.Pairs[0].Score.Scheme != customScheme {
		t.Fatalf("expected PassSimilarity to preserve custom scheme %q, got %+v", customScheme, repCustomScheme.Evidence.Pairs)
	}
}

type customSchemeScorer struct {
	scheme diff.ScoreScheme
	value  int
}

func (s customSchemeScorer) Scheme() diff.ScoreScheme { return s.scheme }

func (s customSchemeScorer) Score(_ context.Context, _ diff.ScoreRequest) (diff.Score, error) {
	return diff.Score{
		Value:          s.value,
		Scheme:         s.scheme,
		OriginalScheme: s.scheme,
		Provenance:     diff.ScoreProvenanceDetected,
		UnroundedKnown: true,
	}, nil
}

func TestGitMinimumScoreZeroAndPlainScalarOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-threshold",
		"REQ-tree-compare-basename-minimum",
		"REQ-tree-compare-similarity-types",
		"REQ-tree-compare-limit-defaults",
		"REQ-tree-compare-options-first",
	)
	ctx := context.Background()

	defGit := diff.DefaultGitDetectionOptions()
	if defGit.Mode != diff.DetectNone ||
		defGit.MinimumScore != diff.DefaultSimilarityMinimum ||
		defGit.BasenameFactor != diff.DefaultBasenameFactor ||
		defGit.RenameLimit != diff.DefaultDiffRenameLimit {
		t.Fatalf("unexpected DefaultGitDetectionOptions() = %+v", defGit)
	}

	// 1. MinimumScore == 0 (-M0%) pairs completely dissimilar regular files with
	// score 0 rather than overwriting MinimumScore with 30000, while non-regular
	// symlinks with distinct IDs still do not pair inexact (REQ-tree-compare-similarity-types).
	eAlpha, _ := makeBlobEntry("alpha.txt", object.ModeRegular, []byte("aaaa\nbbbb\ncccc\n"))
	eOmega, _ := makeBlobEntry("omega.txt", object.ModeRegular, []byte("xxxx\nyyyy\nzzzz\n"))
	eSymOld, _ := makeBlobEntry("old.link", object.ModeSymlink, []byte("target_one"))
	eSymNew, _ := makeBlobEntry("new.link", object.ModeSymlink, []byte("target_two"))

	diffs := []diff.TreeDifference{
		{
			Path:   "alpha.txt",
			Old:    diff.Side{Present: true, Path: "alpha.txt", Mode: object.ModeRegular, ID: eAlpha.TargetID(), Entry: eAlpha},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "old.link",
			Old:    diff.Side{Present: true, Path: "old.link", Mode: object.ModeSymlink, ID: eSymOld.TargetID(), Entry: eSymOld},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "new.link",
			New:    diff.Side{Present: true, Path: "new.link", Mode: object.ModeSymlink, ID: eSymNew.TargetID(), Entry: eSymNew},
			Status: diff.StatusAdded,
		},
		{
			Path:   "omega.txt",
			New:    diff.Side{Present: true, Path: "omega.txt", Mode: object.ModeRegular, ID: eOmega.TargetID(), Entry: eOmega},
			Status: diff.StatusAdded,
		},
	}

	gZero := diff.GitDetectionOptions{
		Mode:           diff.DetectRenames,
		MinimumScore:   0, // -M0%
		BasenameFactor: 0,
		RenameLimit:    0, // 0 means unlimited in diff configuration
	}
	dZero := diff.DefaultDetectionOptions()
	dZero.Policy = diff.GitDetectionPolicy(gZero)
	dZero.Content = diff.EntryContentSource()

	repZero, err := diff.Detect(ctx, diffs, dZero)
	if err != nil {
		t.Fatalf("Detect(-M0%%) failed: %v", err)
	}
	if repZero.Evidence.ConfiguredLimit != 0 || repZero.Evidence.ExhaustiveSkipped {
		t.Fatalf("expected RenameLimit=0 to be unlimited in diff mode, got %+v", repZero.Evidence)
	}
	if len(repZero.Evidence.Pairs) != 1 {
		t.Fatalf("expected exactly 1 regular-file pairing and 0 symlink pairings at -M0%%, got %+v", repZero.Evidence.Pairs)
	}
	p := repZero.Evidence.Pairs[0]
	if p.Source.Path != "alpha.txt" || p.Destination.Path != "omega.txt" || p.Score.Value != 0 || p.Pass != diff.PassSimilarity {
		t.Fatalf("unexpected -M0%% pairing: %+v", p)
	}

	// Same unique basename at MinimumScore=0, BasenameFactor=0 pairs in PassBasename with score 0,
	// whereas BasenameFactor=50 requires 30000 in PassBasename and falls through to PassSimilarity.
	sameBaseDiffs := []diff.TreeDifference{
		{
			Path:   "d1/same.txt",
			Old:    diff.Side{Present: true, Path: "d1/same.txt", Mode: object.ModeRegular, ID: eAlpha.TargetID(), Entry: eAlpha},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "d2/same.txt",
			New:    diff.Side{Present: true, Path: "d2/same.txt", Mode: object.ModeRegular, ID: eOmega.TargetID(), Entry: eOmega},
			Status: diff.StatusAdded,
		},
	}
	repBase0, err := diff.Detect(ctx, sameBaseDiffs, dZero)
	if err != nil || len(repBase0.Evidence.Pairs) != 1 || repBase0.Evidence.Pairs[0].Pass != diff.PassBasename {
		t.Fatalf("expected PassBasename at MinimumScore=0 BasenameFactor=0, got %+v (err=%v)", repBase0.Evidence.Pairs, err)
	}
	gZero50 := gZero
	gZero50.BasenameFactor = 50
	dZero50 := dZero
	dZero50.Policy = diff.GitDetectionPolicy(gZero50)
	repBase50, err := diff.Detect(ctx, sameBaseDiffs, dZero50)
	if err != nil || len(repBase50.Evidence.Pairs) != 1 || repBase50.Evidence.Pairs[0].Pass != diff.PassSimilarity {
		t.Fatalf("expected PassSimilarity fallback at MinimumScore=0 BasenameFactor=50, got %+v (err=%v)", repBase50.Evidence.Pairs, err)
	}

	// 2. Option validation rejects out-of-range plain scalar fields.
	for _, bad := range []diff.GitDetectionOptions{
		{Mode: diff.DetectionMode(99)},
		{Mode: diff.DetectRenames, MinimumScore: -1},
		{Mode: diff.DetectRenames, MinimumScore: 60001},
		{Mode: diff.DetectRenames, BasenameFactor: -1},
		{Mode: diff.DetectRenames, BasenameFactor: 101},
		{Mode: diff.DetectRenames, RenameLimit: -1},
	} {
		dBad := diff.DefaultDetectionOptions()
		dBad.Policy = diff.GitDetectionPolicy(bad)
		if _, err := diff.Detect(ctx, diffs, dBad); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
			t.Fatalf("expected ErrInvalidComparisonOptions for %+v, got %v", bad, err)
		}
	}
}

func TestGitDetectionProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-exact",
		"REQ-tree-compare-detection-order",
		"REQ-rename-detect-git-profile",
	)
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 5).Draw(rt, "n")
		var diffs []diff.TreeDifference
		for i := 0; i < n; i++ {
			content := fmt.Sprintf("unique content for file %d\n%s", i, bytes.Repeat([]byte("line\n"), 20))
			oldPath := fmt.Sprintf("old/file_%d.txt", i)
			newPath := fmt.Sprintf("new/moved_%d.txt", i)
			eOld, _ := makeBlobEntry(oldPath, object.ModeRegular, []byte(content))
			eNew, _ := makeBlobEntry(newPath, object.ModeRegular, []byte(content))
			diffs = append(diffs,
				diff.TreeDifference{
					Path:   oldPath,
					Old:    diff.Side{Present: true, Path: oldPath, Mode: object.ModeRegular, ID: eOld.TargetID(), Entry: eOld},
					Status: diff.StatusDeleted,
				},
				diff.TreeDifference{
					Path:   newPath,
					New:    diff.Side{Present: true, Path: newPath, Mode: object.ModeRegular, ID: eNew.TargetID(), Entry: eNew},
					Status: diff.StatusAdded,
				},
			)
		}

		gopts := diff.DefaultGitDetectionOptions()
		gopts.Mode = diff.DetectRenames
		dopts := diff.DefaultDetectionOptions()
		dopts.Policy = diff.GitDetectionPolicy(gopts)

		rep, err := diff.Detect(context.Background(), diffs, dopts)
		if err != nil {
			rt.Fatalf("Detect failed: %v", err)
		}
		if len(rep.Differences) != n {
			rt.Fatalf("expected %d exact renames, got %d", n, len(rep.Differences))
		}
		for _, d := range rep.Differences {
			if d.Status != diff.StatusRenamed || d.Score.Value != diff.MaxGitScore {
				rt.Fatalf("expected R100, got %+v", d)
			}
		}
	})
}

func TestGitDetectionPolicyMergeConfigImmutability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	body := bytes.Repeat([]byte("shared merge content line\n"), 20)
	eOld, _ := makeBlobEntry("olddir/a.txt", object.ModeRegular, body)
	eNew, _ := makeBlobEntry("newdir/b.txt", object.ModeRegular, append(bytes.Clone(body), []byte("extra\n")...))

	diffs := []diff.TreeDifference{
		{
			Path:   "olddir/a.txt",
			Old:    diff.Side{Present: true, Path: "olddir/a.txt", Mode: object.ModeRegular, ID: eOld.TargetID(), Entry: eOld},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "newdir/b.txt",
			New:    diff.Side{Present: true, Path: "newdir/b.txt", Mode: object.ModeRegular, ID: eNew.TargetID(), Entry: eNew},
			Status: diff.StatusAdded,
		},
	}

	relSources := map[string]diff.RelevantSourceReason{
		"olddir/a.txt": diff.RelevantContent,
	}
	removedDirs := map[string]diff.RemovedDirDecision{
		"olddir": diff.DirRelevantForSelf,
	}
	knownPairs := []diff.KnownPair{
		{OldPath: "olddir/seed.txt", NewPath: "newdir/seed.txt"},
	}

	gopts := diff.DefaultGitDetectionOptions()
	gopts.Mode = diff.DetectRenames
	gopts.Merge = &diff.MergeDetectionConfig{
		RelevantSources:     relSources,
		RemovedDirs:         removedDirs,
		KnownPairs:          knownPairs,
		KeepDirRenameCounts: true,
	}
	pol := diff.GitDetectionPolicy(gopts)

	// Mutate caller maps/slices and struct after policy construction.
	delete(relSources, "olddir/a.txt")
	delete(removedDirs, "olddir")
	knownPairs[0] = diff.KnownPair{OldPath: "olddir/seed.txt", NewPath: "wrongdir/seed.txt"}
	gopts.Merge.KeepDirRenameCounts = false

	dopts := diff.DefaultDetectionOptions()
	dopts.Policy = pol
	dopts.Content = diff.EntryContentSource()
	rep, err := diff.Detect(ctx, diffs, dopts)
	if err != nil {
		t.Fatalf("Detect failed: %v", err)
	}
	if rep.Evidence.PolicyName != "git-merge" {
		t.Fatalf("PolicyName = %q, want %q", rep.Evidence.PolicyName, "git-merge")
	}
	if len(rep.Differences) != 1 || rep.Differences[0].Status != diff.StatusRenamed {
		t.Fatalf("expected olddir/a.txt -> newdir/b.txt rename preserved after caller map mutation, got %+v", rep.Differences)
	}
	if rep.DirRenameCounts["olddir"]["newdir"] != 2 {
		t.Fatalf("expected DirRenameCounts[olddir][newdir]==2 preserved after caller slice mutation, got %+v", rep.DirRenameCounts)
	}

	// Absent/unset IDs must not falsely pair as exact R100 renames when contents differ.
	eUnsetOld, _ := makeBlobEntry("u_old.txt", object.ModeRegular, []byte("totally different old content\n"))
	eUnsetNew, _ := makeBlobEntry("u_new.txt", object.ModeRegular, []byte("1234567890 unrelated new bytes\n"))
	unsetDiffs := []diff.TreeDifference{
		{
			Path:   "u_old.txt",
			Old:    diff.Side{Present: true, Path: "u_old.txt", Mode: object.ModeRegular, Entry: eUnsetOld},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "u_new.txt",
			New:    diff.Side{Present: true, Path: "u_new.txt", Mode: object.ModeRegular, Entry: eUnsetNew},
			Status: diff.StatusAdded,
		},
	}
	unsetOpts := diff.DefaultDetectionOptions()
	gUnset := diff.DefaultGitDetectionOptions()
	gUnset.Mode = diff.DetectRenames
	unsetOpts.Policy = diff.GitDetectionPolicy(gUnset)
	unsetOpts.Content = diff.EntryContentSource()
	unsetRep, err := diff.Detect(ctx, unsetDiffs, unsetOpts)
	if err != nil {
		t.Fatalf("Detect on unset-ID sides failed: %v", err)
	}
	if len(unsetRep.Differences) != 2 ||
		unsetRep.Differences[0].Status != diff.StatusDeleted ||
		unsetRep.Differences[1].Status != diff.StatusAdded {
		t.Fatalf("expected unset-ID dissimilar sides to remain D+A rather than false R100, got %+v", unsetRep.Differences)
	}

	// Unpaired modifications with unset or null IDs on both sides and equal mode must be retained as 'M', not dropped as 'X'.
	nullSHA1, _ := object.SHA1.NullID()
	absentModDiffs := []diff.TreeDifference{
		{
			Path:   "unset_mod.txt",
			Old:    diff.Side{Present: true, Path: "unset_mod.txt", Mode: object.ModeRegular, Entry: eUnsetOld},
			New:    diff.Side{Present: true, Path: "unset_mod.txt", Mode: object.ModeRegular, Entry: eUnsetNew},
			Status: diff.StatusModified,
		},
		{
			Path:   "null_mod.txt",
			Old:    diff.Side{Present: true, Path: "null_mod.txt", Mode: object.ModeRegular, ID: nullSHA1, Entry: eUnsetOld},
			New:    diff.Side{Present: true, Path: "null_mod.txt", Mode: object.ModeRegular, ID: nullSHA1, Entry: eUnsetNew},
			Status: diff.StatusModified,
		},
	}
	absentModRep, err := diff.Detect(ctx, absentModDiffs, unsetOpts)
	if err != nil {
		t.Fatalf("Detect on absent-ID modified pairs failed: %v", err)
	}
	if len(absentModRep.Differences) != 2 ||
		absentModRep.Differences[0].Status != diff.StatusModified ||
		absentModRep.Differences[1].Status != diff.StatusModified {
		t.Fatalf("expected absent-ID modified pairs retained as M, got %+v", absentModRep.Differences)
	}
}

func TestGitDetectionBinaryClassifierSymmetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Build LF vs CRLF pair containing a NUL byte in the header:
	// - Default NUL scan classifies both as binary, so CRLF chunks do not match LF chunks (remains D + A).
	// - Custom BinaryClassifier returning false classifies both as text, stripping '\r' before '\n' so they pair as R.
	// - Explicit BinaryBinary from BinaryResolver overrides custom BinaryClassifier returning false (remains D + A).
	var lfBuf, crlfBuf bytes.Buffer
	lfBuf.WriteString("hdr\x00\n")
	crlfBuf.WriteString("hdr\x00\r\n")
	for i := range 20 {
		fmt.Fprintf(&lfBuf, "shared rename line %02d\n", i)
		fmt.Fprintf(&crlfBuf, "shared rename line %02d\r\n", i)
	}
	eOld, _ := makeBlobEntry("src.dat", object.ModeRegular, lfBuf.Bytes())
	eNew, _ := makeBlobEntry("dst.dat", object.ModeRegular, crlfBuf.Bytes())
	diffs := []diff.TreeDifference{
		{
			Path:   "src.dat",
			Old:    diff.Side{Present: true, Path: "src.dat", Mode: object.ModeRegular, ID: eOld.TargetID(), Entry: eOld},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "dst.dat",
			New:    diff.Side{Present: true, Path: "dst.dat", Mode: object.ModeRegular, ID: eNew.TargetID(), Entry: eNew},
			Status: diff.StatusAdded,
		},
	}

	gDefault := diff.DefaultGitDetectionOptions()
	gDefault.Mode = diff.DetectRenames
	dDefault := diff.DefaultDetectionOptions()
	dDefault.Policy = diff.GitDetectionPolicy(gDefault)
	dDefault.Content = diff.EntryContentSource()

	repDefault, err := diff.Detect(ctx, diffs, dDefault)
	if err != nil {
		t.Fatalf("Detect default failed: %v", err)
	}
	if len(repDefault.Differences) != 2 {
		t.Fatalf("expected NUL-containing LF/CRLF pair to stay unpaired by default, got %+v", repDefault.Differences)
	}

	gCustomText := gDefault
	gCustomText.Binary = diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
		return diff.BinaryAuto, nil
	})
	gCustomText.BinaryClassifier = diff.BinaryClassifierFunc(func(_ context.Context, _ uint64, _ []byte) (bool, error) {
		return false, nil
	})
	dCustomText := dDefault
	dCustomText.Policy = diff.GitDetectionPolicy(gCustomText)
	repCustomText, err := diff.Detect(ctx, diffs, dCustomText)
	if err != nil {
		t.Fatalf("Detect custom BinaryClassifier failed: %v", err)
	}
	if len(repCustomText.Differences) != 1 || repCustomText.Differences[0].Status != diff.StatusRenamed {
		t.Fatalf("expected custom BinaryClassifier=false to pair LF/CRLF as StatusRenamed, got %+v", repCustomText.Differences)
	}

	gExplicitBin := gCustomText
	gExplicitBin.Binary = diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
		return diff.BinaryBinary, nil
	})
	dExplicitBin := dDefault
	dExplicitBin.Policy = diff.GitDetectionPolicy(gExplicitBin)
	repExplicitBin, err := diff.Detect(ctx, diffs, dExplicitBin)
	if err != nil {
		t.Fatalf("Detect explicit BinaryBinary over BinaryClassifier failed: %v", err)
	}
	if len(repExplicitBin.Differences) != 2 {
		t.Fatalf("expected explicit BinaryBinary to override BinaryClassifier=false, got %+v", repExplicitBin.Differences)
	}

	rapid.Check(t, func(rt *rapid.T) {
		resKind := rapid.IntRange(0, 3).Draw(rt, "resKind") // 0:nil, 1:Auto, 2:Text, 3:Binary
		customBin := rapid.Bool().Draw(rt, "customBin")
		g := gDefault
		if resKind > 0 {
			m := []diff.BinaryMode{diff.BinaryAuto, diff.BinaryText, diff.BinaryBinary}[resKind-1]
			g.Binary = diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
				return m, nil
			})
		}
		g.BinaryClassifier = diff.BinaryClassifierFunc(func(_ context.Context, _ uint64, _ []byte) (bool, error) {
			return customBin, nil
		})
		d := dDefault
		d.Policy = diff.GitDetectionPolicy(g)
		rep, err := diff.Detect(ctx, diffs, d)
		if err != nil {
			rt.Fatalf("Detect failed: %v", err)
		}
		effBin := customBin
		if resKind == 2 {
			effBin = false
		} else if resKind == 3 {
			effBin = true
		}
		wantRenamed := !effBin
		gotRenamed := len(rep.Differences) == 1 && rep.Differences[0].Status == diff.StatusRenamed
		if gotRenamed != wantRenamed {
			rt.Fatalf("gotRenamed=%v, want %v (resKind=%d customBin=%v)", gotRenamed, wantRenamed, resKind, customBin)
		}
	})
}
