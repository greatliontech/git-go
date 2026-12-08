package blame_test

import (
	"context"
	"math"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCopyScopeAndEntryScore(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-move-score",
		"REQ-blame-copy-strength",
		"REQ-blame-copy-score",
	)

	if blame.DefaultMoveScore != 20 {
		t.Fatalf("DefaultMoveScore = %d, want 20", blame.DefaultMoveScore)
	}
	if blame.DefaultCopyScore != 40 {
		t.Fatalf("DefaultCopyScore = %d, want 40", blame.DefaultCopyScore)
	}

	scopes := []struct {
		s     blame.CopyScope
		valid bool
		str   string
	}{
		{blame.CopyNone, true, "none"},
		{blame.CopyModified, true, "modified"},
		{blame.CopyCreatedOrModified, true, "created-or-modified"},
		{blame.CopyAllFiles, true, "all-files"},
		{blame.CopyScope(55), false, "CopyScope(55)"},
	}
	for _, tc := range scopes {
		if tc.s.Valid() != tc.valid {
			t.Fatalf("CopyScope(%d).Valid() = %v, want %v", tc.s, tc.s.Valid(), tc.valid)
		}
		if tc.s.String() != tc.str {
			t.Fatalf("CopyScope(%d).String() = %q, want %q", tc.s, tc.s.String(), tc.str)
		}
	}

	data := []byte("Abc_12!\n\t\nZ9\xff\ncafé42\n")
	starts := []int{0, 8, 10, 14, 22}
	if got := blame.EntryScore(data, starts, 0, 1); got != 5 {
		t.Fatalf("EntryScore(line 0) = %d, want 5", got)
	}
	if got := blame.EntryScore(data, starts, 1, 1); got != 0 {
		t.Fatalf("EntryScore(whitespace line 1) = %d, want 0", got)
	}
	if got := blame.EntryScore(data, starts, 2, 1); got != 2 {
		t.Fatalf("EntryScore(line 2 with high byte) = %d, want 2", got)
	}
	if got := blame.EntryScore(data, starts, 3, 1); got != 6 {
		t.Fatalf("EntryScore(UTF-8 line 3) = %d, want 6", got)
	}
	if got := blame.EntryScore(data, starts, 0, 4); got != 13 {
		t.Fatalf("EntryScore(all lines) = %d, want 13", got)
	}
	// Out-of-bounds / zero-count guards return 0.
	if got := blame.EntryScore(data, starts, 0, 0); got != 0 {
		t.Fatalf("EntryScore(count=0) = %d, want 0", got)
	}
	if got := blame.EntryScore(data, starts, -1, 1); got != 0 {
		t.Fatalf("EntryScore(start=-1) = %d, want 0", got)
	}
	if got := blame.EntryScore(data, starts, 2, 5); got != 0 {
		t.Fatalf("EntryScore(past end) = %d, want 0", got)
	}
	// Overflow-safe bounds checks on extreme positive values and empty lineStarts.
	for _, tc := range []struct {
		name   string
		starts []int
		start  int
		count  int
	}{
		{"start=MaxInt", starts, math.MaxInt, 1},
		{"count=MaxInt", starts, 0, math.MaxInt},
		{"start=1 count=MaxInt", starts, 1, math.MaxInt},
		{"nil starts", nil, 0, 1},
		{"len-1 starts", []int{0}, 0, 1},
	} {
		if got := blame.EntryScore(data, tc.starts, tc.start, tc.count); got != 0 {
			t.Fatalf("EntryScore(%s) = %d, want 0", tc.name, got)
		}
	}
}

func TestMoveDetectionThresholdAndSplitting(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-blame-move-score")

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Moved block has exactly 20 alphanumeric characters -> EntryScore == 20.
	movedLine := "MovedBlock1234567890\n" // 20 alnum -> score = 20
	t1 := mustBuildTree(t, store, map[string]fileSpec{
		"move.txt": regularFile(movedLine + "middle_anchor_line_staying_put\n"),
	}, nil)
	c1 := mustCommit(t, store, t1, nil, 1000, "c1\n")

	// Move movedLine below middle_anchor_line_staying_put in c2.
	t2 := mustBuildTree(t, store, map[string]fileSpec{
		"move.txt": regularFile("middle_anchor_line_staying_put\n" + movedLine),
	}, nil)
	c2 := mustCommit(t, store, t2, []object.Commit{c1}, 2000, "c2 move\n")

	// Without DetectMoves, line 2 stays on c2.
	resOff, err := blame.Blame(ctx, store, blame.Request{
		Start:   c2,
		Path:    "move.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(DetectMoves=false) failed: %v", err)
	}
	if len(resOff.Ranges) != 2 || resOff.Ranges[1].CommitID != c2.ID() {
		t.Fatalf("expected moved line on c2 when DetectMoves=false, got %+v", resOff.Ranges)
	}

	// MoveScore=21 requires score >= 21, so score=20 is NOT moved.
	strictOpts := blame.DefaultOptions()
	strictOpts.DetectMoves = true
	strictOpts.MoveScore = 21
	resStrict, err := blame.Blame(ctx, store, blame.Request{
		Start:   c2,
		Path:    "move.txt",
		Options: strictOpts,
	})
	if err != nil {
		t.Fatalf("Blame(MoveScore=21) failed: %v", err)
	}
	if len(resStrict.Ranges) != 2 || resStrict.Ranges[1].CommitID != c2.ID() {
		t.Fatalf("expected score=20 rejected at MoveScore=21, got %+v", resStrict.Ranges)
	}

	// MoveScore=20 (default): score=20 >= 20 -> attributed to c1 at OrigStart=0!
	moveOpts := blame.DefaultOptions()
	moveOpts.DetectMoves = true
	resMoved, err := blame.Blame(ctx, store, blame.Request{
		Start:   c2,
		Path:    "move.txt",
		Options: moveOpts,
	})
	if err != nil {
		t.Fatalf("Blame(MoveScore=20) failed: %v", err)
	}
	// Note: line 0 has OrigStart=1, line 1 has OrigStart=0 -> non-contiguous OrigStart so 2 ranges, both on c1!
	if len(resMoved.Ranges) != 2 ||
		resMoved.Ranges[0].CommitID != c1.ID() || resMoved.Ranges[0].OrigStart != 1 ||
		resMoved.Ranges[1].CommitID != c1.ID() || resMoved.Ranges[1].OrigStart != 0 {
		t.Fatalf("unexpected moved attribution: %+v", resMoved.Ranges)
	}

	// MoveScore=0 accepts a punctuation-only moved line (EntryScore == 0 >= 0).
	tPunct1 := mustBuildTree(t, store, map[string]fileSpec{
		"punct.txt": regularFile("---\nanchor_line\n"),
	}, nil)
	cPunct1 := mustCommit(t, store, tPunct1, nil, 2500, "p1\n")
	tPunct2 := mustBuildTree(t, store, map[string]fileSpec{
		"punct.txt": regularFile("anchor_line\n---\n"),
	}, nil)
	cPunct2 := mustCommit(t, store, tPunct2, []object.Commit{cPunct1}, 2600, "p2\n")
	zeroOpts := blame.DefaultOptions()
	zeroOpts.DetectMoves = true
	zeroOpts.MoveScore = 0
	resZero, err := blame.Blame(ctx, store, blame.Request{Start: cPunct2, Path: "punct.txt", Options: zeroOpts})
	if err != nil {
		t.Fatalf("Blame(MoveScore=0) failed: %v", err)
	}
	if len(resZero.Ranges) != 2 || resZero.Ranges[1].CommitID != cPunct1.ID() || resZero.Ranges[1].OrigStart != 0 {
		t.Fatalf("MoveScore=0 punctuation move = %+v, want cPunct1 OrigStart=0", resZero.Ranges)
	}

	// Multi-block recursive worklist prefix+suffix splitting: a single 5-line
	// added hunk holds [movedB (25 alnum), fresh1, movedMid (36 alnum), fresh2,
	// movedA (22 alnum)]. movedMid has the highest score so it matches first,
	// pushing both non-nil prefix and non-nil suffix into nextQueue so movedB
	// and movedA resolve on the next worklist iteration.
	movedA := "MovedBlockAlphaTwoTwo1\n"                 // 22 alnum
	movedMid := "MovedMiddleBlockLongestThirtyTwo1234\n" // 36 alnum
	movedB := "MovedBlockBetaTwentyFive1\n"              // 25 alnum
	tSplit1 := mustBuildTree(t, store, map[string]fileSpec{
		"split.txt": regularFile(movedA + movedMid + movedB + "anchor_line_one_staying_fixed\n" + "anchor_line_two_staying_fixed\n"),
	}, nil)
	cSplit1 := mustCommit(t, store, tSplit1, nil, 2700, "split1\n")
	tSplit2 := mustBuildTree(t, store, map[string]fileSpec{
		"split.txt": regularFile("anchor_line_one_staying_fixed\n" + "anchor_line_two_staying_fixed\n" +
			movedB + "fresh_line_one\n" + movedMid + "fresh_line_two\n" + movedA),
	}, nil)
	cSplit2 := mustCommit(t, store, tSplit2, []object.Commit{cSplit1}, 2800, "split2\n")
	resSplit, err := blame.Blame(ctx, store, blame.Request{Start: cSplit2, Path: "split.txt", Options: moveOpts})
	if err != nil {
		t.Fatalf("Blame(multi-block worklist split) failed: %v", err)
	}
	if len(resSplit.Ranges) != 6 ||
		resSplit.Ranges[0].CommitID != cSplit1.ID() || resSplit.Ranges[0].OrigStart != 3 || resSplit.Ranges[0].LineCount != 2 ||
		resSplit.Ranges[1].CommitID != cSplit1.ID() || resSplit.Ranges[1].OrigStart != 2 || resSplit.Ranges[1].LineCount != 1 ||
		resSplit.Ranges[2].CommitID != cSplit2.ID() || resSplit.Ranges[2].LineCount != 1 ||
		resSplit.Ranges[3].CommitID != cSplit1.ID() || resSplit.Ranges[3].OrigStart != 1 || resSplit.Ranges[3].LineCount != 1 ||
		resSplit.Ranges[4].CommitID != cSplit2.ID() || resSplit.Ranges[4].LineCount != 1 ||
		resSplit.Ranges[5].CommitID != cSplit1.ID() || resSplit.Ranges[5].OrigStart != 0 || resSplit.Ranges[5].LineCount != 1 {
		t.Fatalf("multi-block worklist split = %+v", resSplit.Ranges)
	}

	// Equal-score intra-file move tie-break selects earliest matching block in parent.
	dupMoved := "DuplicateMovedBlock12345\n" // 24 alnum
	tEq1 := mustBuildTree(t, store, map[string]fileSpec{
		"eq.txt": regularFile(dupMoved + "middle_sep_one\n" + dupMoved + "middle_sep_two\n"),
	}, nil)
	cEq1 := mustCommit(t, store, tEq1, nil, 2900, "eq1\n")
	tEq2 := mustBuildTree(t, store, map[string]fileSpec{
		"eq.txt": regularFile("middle_sep_one\n" + "middle_sep_two\n" + dupMoved),
	}, nil)
	cEq2 := mustCommit(t, store, tEq2, []object.Commit{cEq1}, 2950, "eq2\n")
	resEq, err := blame.Blame(ctx, store, blame.Request{Start: cEq2, Path: "eq.txt", Options: moveOpts})
	if err != nil {
		t.Fatalf("Blame(equal-score move tie-break) failed: %v", err)
	}
	lastEq := resEq.Ranges[len(resEq.Ranges)-1]
	if lastEq.CommitID != cEq1.ID() || lastEq.OrigStart != 0 {
		t.Fatalf("equal-score move tie-break last range = %+v, want cEq1 OrigStart=0", lastEq)
	}
}

func TestCopyScopesStrengthImpliesMoveAndProvenance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-copy-strength",
		"REQ-blame-copy-score",
		"REQ-blame-move-score",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	subID := mustHexID(t, object.SHA1, 0x77)

	copiedBlock := "CopiedFunctionBodyWithMoreThanFortyAlnumChars12345\n"

	// Commit 1: untouched.go has copiedBlock, existing.go has header, plus a submodule gitlink.
	t1 := mustBuildTree(t, store, map[string]fileSpec{
		"existing.go":  regularFile("package p\n"),
		"untouched.go": regularFile(copiedBlock),
	}, map[string]object.ID{
		"vendor/sub": subID,
	})
	c1 := mustCommit(t, store, t1, nil, 1000, "c1\n")

	// Commit 2: appends copiedBlock into existing.go WITHOUT modifying untouched.go,
	// AND creates brandnew.go with copiedBlock!
	t2 := mustBuildTree(t, store, map[string]fileSpec{
		"existing.go":  regularFile("package p\n" + copiedBlock),
		"untouched.go": regularFile(copiedBlock),
		"brandnew.go":  regularFile("// new header\n" + copiedBlock),
	}, map[string]object.ID{
		"vendor/sub": subID,
	})
	c2 := mustCommit(t, store, t2, []object.Commit{c1}, 2000, "c2\n")

	// 1. On brandnew.go (created in c2, so no same-path origin in c1):
	//    - CopyModified (-C): untouched.go was NOT modified in c2 -> stays on c2.
	//    - CopyCreatedOrModified (-C -C): brandnew.go has no same-path origin -> searches untouched.go -> attributes to c1 ("untouched.go")!
	optsC1 := blame.DefaultOptions()
	optsC1.CopyScope = blame.CopyModified
	resNewC1, err := blame.Blame(ctx, store, blame.Request{Start: c2, Path: "brandnew.go", Options: optsC1})
	if err != nil {
		t.Fatalf("Blame(brandnew.go, CopyModified) failed: %v", err)
	}
	if len(resNewC1.Ranges) != 1 || resNewC1.Ranges[0].CommitID != c2.ID() {
		t.Fatalf("CopyModified must not scan unmodified untouched.go: %+v", resNewC1.Ranges)
	}

	optsC2 := blame.DefaultOptions()
	optsC2.CopyScope = blame.CopyCreatedOrModified
	resNewC2, err := blame.Blame(ctx, store, blame.Request{Start: c2, Path: "brandnew.go", Options: optsC2})
	if err != nil {
		t.Fatalf("Blame(brandnew.go, CopyCreatedOrModified) failed: %v", err)
	}
	if len(resNewC2.Ranges) != 2 ||
		resNewC2.Ranges[0].CommitID != c2.ID() ||
		resNewC2.Ranges[1].CommitID != c1.ID() || resNewC2.Ranges[1].OrigPath != "untouched.go" {
		t.Fatalf("CopyCreatedOrModified on new file failed: %+v", resNewC2.Ranges)
	}

	// 2. On existing.go (same-path origin DOES exist in c1):
	//    - CopyCreatedOrModified (-C -C): does NOT scan unmodified untouched.go -> stays on c2!
	//    - CopyAllFiles (-C -C -C): scans ALL files in c1 -> attributes to c1 ("untouched.go")!
	resExistC2, err := blame.Blame(ctx, store, blame.Request{Start: c2, Path: "existing.go", Options: optsC2})
	if err != nil {
		t.Fatalf("Blame(existing.go, CopyCreatedOrModified) failed: %v", err)
	}
	if len(resExistC2.Ranges) != 2 || resExistC2.Ranges[1].CommitID != c2.ID() {
		t.Fatalf("CopyCreatedOrModified on existing file must not scan unmodified files: %+v", resExistC2.Ranges)
	}

	optsC3 := blame.DefaultOptions()
	optsC3.CopyScope = blame.CopyAllFiles
	resExistC3, err := blame.Blame(ctx, store, blame.Request{Start: c2, Path: "existing.go", Options: optsC3})
	if err != nil {
		t.Fatalf("Blame(existing.go, CopyAllFiles) failed: %v", err)
	}
	if len(resExistC3.Ranges) != 2 ||
		resExistC3.Ranges[0].CommitID != c1.ID() || resExistC3.Ranges[0].OrigPath != "existing.go" ||
		resExistC3.Ranges[1].CommitID != c1.ID() || resExistC3.Ranges[1].OrigPath != "untouched.go" {
		t.Fatalf("CopyAllFiles on existing file failed: %+v", resExistC3.Ranges)
	}

	// 3. CopyScope != CopyNone implies intra-file move detection even when DetectMoves == false!
	moved25 := "IntraFileMovedLineWith25Alnum\n"
	tMove1 := mustBuildTree(t, store, map[string]fileSpec{
		"impl.go": regularFile(moved25 + "keep_anchor_line_here\n"),
	}, nil)
	cMove1 := mustCommit(t, store, tMove1, nil, 3000, "m1\n")
	tMove2 := mustBuildTree(t, store, map[string]fileSpec{
		"impl.go": regularFile("keep_anchor_line_here\n" + moved25),
	}, nil)
	cMove2 := mustCommit(t, store, tMove2, []object.Commit{cMove1}, 3100, "m2\n")

	impliedOpts := blame.DefaultOptions()
	impliedOpts.DetectMoves = false
	impliedOpts.CopyScope = blame.CopyModified
	resImplied, err := blame.Blame(ctx, store, blame.Request{
		Start:   cMove2,
		Path:    "impl.go",
		Options: impliedOpts,
	})
	if err != nil {
		t.Fatalf("Blame(CopyModified implies DetectMoves) failed: %v", err)
	}
	if len(resImplied.Ranges) != 2 || resImplied.Ranges[1].CommitID != cMove1.ID() {
		t.Fatalf("CopyScope != CopyNone must imply move detection, got %+v", resImplied.Ranges)
	}

	// 4. Multi-origin same-commit split file ("one" + "two" modified in same commit, then combined).
	oneLines := "alpha_file_one_line_111111111111\nalpha_file_one_line_222222222222\n"
	twoLines := "beta_file_two_line_111111111111\nbeta_file_two_line_222222222222\n"
	tBase := mustBuildTree(t, store, map[string]fileSpec{
		"one.txt": regularFile(oneLines),
		"two.txt": regularFile(twoLines),
	}, nil)
	cBase := mustCommit(t, store, tBase, nil, 4000, "base\n")

	tMod := mustBuildTree(t, store, map[string]fileSpec{
		"one.txt": regularFile("alpha_file_one_line_111111111111\nmodified_one_22222222222222222\n"),
		"two.txt": regularFile("beta_file_two_line_111111111111\nmodified_two_22222222222222222\n"),
	}, nil)
	cMod := mustCommit(t, store, tMod, []object.Commit{cBase}, 4100, "mod\n")

	tComb := mustBuildTree(t, store, map[string]fileSpec{
		"combined.txt": regularFile(
			"alpha_file_one_line_111111111111\nmodified_one_22222222222222222\n" +
				"beta_file_two_line_111111111111\nmodified_two_22222222222222222\n",
		),
	}, nil)
	cComb := mustCommit(t, store, tComb, []object.Commit{cMod}, 4200, "comb\n")

	combOpts := blame.DefaultOptions()
	combOpts.CopyScope = blame.CopyModified
	combOpts.CopyScore = 20
	resComb, err := blame.Blame(ctx, store, blame.Request{
		Start:   cComb,
		Path:    "combined.txt",
		Options: combOpts,
	})
	if err != nil {
		t.Fatalf("Blame(combined.txt) failed: %v", err)
	}
	if len(resComb.Ranges) != 4 {
		t.Fatalf("got %d ranges (%+v), want 4", len(resComb.Ranges), resComb.Ranges)
	}
	if resComb.Ranges[0].CommitID != cBase.ID() || resComb.Ranges[0].OrigPath != "one.txt" {
		t.Fatalf("comb[0] = %+v", resComb.Ranges[0])
	}
	if resComb.Ranges[1].CommitID != cMod.ID() || resComb.Ranges[1].OrigPath != "one.txt" ||
		!resComb.Ranges[1].Previous.IsSet() || resComb.Ranges[1].Previous != (blame.PreviousOrigin{CommitID: cBase.ID(), Path: "one.txt"}) {
		t.Fatalf("comb[1] = %+v, prev=%+v", resComb.Ranges[1], resComb.Ranges[1].Previous)
	}
	if resComb.Ranges[2].CommitID != cBase.ID() || resComb.Ranges[2].OrigPath != "two.txt" {
		t.Fatalf("comb[2] = %+v", resComb.Ranges[2])
	}
	if resComb.Ranges[3].CommitID != cMod.ID() || resComb.Ranges[3].OrigPath != "two.txt" ||
		!resComb.Ranges[3].Previous.IsSet() || resComb.Ranges[3].Previous != (blame.PreviousOrigin{CommitID: cBase.ID(), Path: "two.txt"}) {
		t.Fatalf("comb[3] = %+v, prev=%+v", resComb.Ranges[3], resComb.Ranges[3].Previous)
	}

	// 5. Equal-score cross-file copy tie breaks deterministically to earliest path
	// (a_src.txt before z_src.txt), AND CopyScore < MoveScore still evaluates
	// spans skipped by MoveScore!
	shared25 := "SharedCopyLineTwentyFive1\n" // 25 alnum chars
	tTie1 := mustBuildTree(t, store, map[string]fileSpec{
		"a_src.txt":  regularFile(shared25),
		"z_src.txt":  regularFile(shared25),
		"target.txt": regularFile("existing_header\n"),
	}, nil)
	cTie1 := mustCommit(t, store, tTie1, nil, 5000, "tie1\n")
	tTie2 := mustBuildTree(t, store, map[string]fileSpec{
		"a_src.txt":  regularFile("changed_a\n"),
		"z_src.txt":  regularFile("changed_z\n"),
		"target.txt": regularFile("existing_header\n" + shared25),
	}, nil)
	cTie2 := mustCommit(t, store, tTie2, []object.Commit{cTie1}, 5100, "tie2\n")

	lowCopyOpts := blame.DefaultOptions()
	lowCopyOpts.DetectMoves = true
	lowCopyOpts.MoveScore = 50 // > 25: skips shared25 during intra-file move pass
	lowCopyOpts.CopyScope = blame.CopyModified
	lowCopyOpts.CopyScore = 20 // <= 25: picks up shared25 during copy pass
	resTie, err := blame.Blame(ctx, store, blame.Request{Start: cTie2, Path: "target.txt", Options: lowCopyOpts})
	if err != nil {
		t.Fatalf("Blame(CopyScore < MoveScore tie-break): %v", err)
	}
	if len(resTie.Ranges) != 2 || resTie.Ranges[1].CommitID != cTie1.ID() || resTie.Ranges[1].OrigPath != "a_src.txt" {
		t.Fatalf("CopyScore < MoveScore tie-break = %+v, want cTie1 a_src.txt", resTie.Ranges)
	}

	// 6. Duplicate-parent-blob merge regression: both P1 and P2 contain the same
	// blob at "a.txt" (so P2's origin is deduplicated), and P2 has an unmodified
	// "unmod.txt". CopyCreatedOrModified must recognize that "a.txt" existed in
	// P2 (not scanning unmodified "unmod.txt"), and CopyModified with
	// CopyScore < MoveScore must still exclude "a.txt" from P2's copy candidates.
	unmodBlock := "UnmodifiedDonorBlockWithMoreThanFortyAlnumChars12345\n"
	dupMoved25 := "MovedFromParentATxt25Chrs\n" // 25 alnum
	tDupP1 := mustBuildTree(t, store, map[string]fileSpec{
		"a.txt":     regularFile(dupMoved25 + "base_anchor_header_line\n"),
		"unmod.txt": regularFile(unmodBlock),
	}, nil)
	cDupP1 := mustCommit(t, store, tDupP1, nil, 6000, "dupP1\n")
	tDupP2 := mustBuildTree(t, store, map[string]fileSpec{
		"a.txt":     regularFile(dupMoved25 + "base_anchor_header_line\n"),
		"unmod.txt": regularFile(unmodBlock),
		"extra.txt": regularFile("branch_two_file\n"),
	}, nil)
	cDupP2 := mustCommit(t, store, tDupP2, nil, 6100, "dupP2\n")
	tDupM := mustBuildTree(t, store, map[string]fileSpec{
		"a.txt":     regularFile("base_anchor_header_line\n" + dupMoved25 + unmodBlock),
		"unmod.txt": regularFile(unmodBlock),
		"extra.txt": regularFile("branch_two_file\n"),
	}, nil)
	cDupM := mustCommit(t, store, tDupM, []object.Commit{cDupP1, cDupP2}, 6200, "dupM\n")

	dupC2Opts := blame.DefaultOptions()
	dupC2Opts.CopyScope = blame.CopyCreatedOrModified
	resDupC2, err := blame.Blame(ctx, store, blame.Request{Start: cDupM, Path: "a.txt", Options: dupC2Opts})
	if err != nil {
		t.Fatalf("Blame(duplicate-parent CopyCreatedOrModified): %v", err)
	}
	if len(resDupC2.Ranges) != 3 || resDupC2.Ranges[2].CommitID != cDupM.ID() {
		t.Fatalf("duplicate-parent CopyCreatedOrModified must not scan unmodified unmod.txt: %+v", resDupC2.Ranges)
	}

	dupLowCopyOpts := blame.DefaultOptions()
	dupLowCopyOpts.DetectMoves = true
	dupLowCopyOpts.MoveScore = 50 // > 25: rejects intra-file move of dupMoved25
	dupLowCopyOpts.CopyScope = blame.CopyModified
	dupLowCopyOpts.CopyScore = 20 // <= 25: must NOT match P2's same-path "a.txt"
	resDupLow, err := blame.Blame(ctx, store, blame.Request{Start: cDupM, Path: "a.txt", Options: dupLowCopyOpts})
	if err != nil {
		t.Fatalf("Blame(duplicate-parent CopyScore < MoveScore): %v", err)
	}
	if len(resDupLow.Ranges) != 2 || resDupLow.Ranges[1].CommitID != cDupM.ID() || resDupLow.Ranges[1].LineCount != 2 {
		t.Fatalf("duplicate-parent CopyModified must exclude same-path a.txt in P2: %+v", resDupLow.Ranges)
	}
}

func TestEntryScoreProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-blame-move-score")

	tokens := []string{
		"a", "Z", "0", "9", "_", " ", "\t", "!", "-",
		"α", "Ω", "Ж", "漢", "３", "—", "€", "\u00a0", "\u3000",
		"\xff", "\xfe",
	}

	rapid.Check(t, func(rt *rapid.T) {
		numLines := rapid.IntRange(1, 15).Draw(rt, "numLines")
		rawLines := make([][]byte, numLines)
		starts := make([]int, numLines+1)
		var buf []byte
		for i := range numLines {
			starts[i] = len(buf)
			tokCount := rapid.IntRange(0, 18).Draw(rt, "tokCount")
			var line []byte
			for range tokCount {
				tok := rapid.SampledFrom(tokens).Draw(rt, "tok")
				line = append(line, tok...)
			}
			line = append(line, '\n')
			rawLines[i] = line
			buf = append(buf, line...)
		}
		starts[numLines] = len(buf)

		start := rapid.IntRange(0, numLines-1).Draw(rt, "start")
		count := rapid.IntRange(1, numLines-start).Draw(rt, "count")

		want := 0
		for i := start; i < start+count; i++ {
			rem := rawLines[i]
			for len(rem) > 0 {
				r, w := utf8.DecodeRune(rem)
				rem = rem[w:]
				if r == utf8.RuneError && w == 1 {
					continue
				}
				if unicode.IsLetter(r) || unicode.IsDigit(r) {
					want++
				}
			}
		}

		got := blame.EntryScore(buf, starts, start, count)
		if got != want {
			rt.Fatalf("EntryScore(start=%d, count=%d) = %d, want %d", start, count, got, want)
		}
	})
}
