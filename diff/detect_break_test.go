package diff_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestShouldBreakEligibilityAndDecision(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-break-defaults",
		"REQ-tree-compare-break-eligibility",
		"REQ-tree-compare-break-decision",
		"REQ-tree-compare-break-pairing",
		"REQ-tree-compare-break-rejoin",
		"REQ-tree-compare-size-first",
		"REQ-tree-compare-content-scope",
	)
	ctx := context.Background()

	defBreak := diff.DefaultBreakOptions()
	if defBreak.Enabled || defBreak.BreakScore != diff.DefaultBreakScore || defBreak.MergeScore != diff.DefaultMergeScore {
		t.Fatalf("unexpected DefaultBreakOptions() = %+v", defBreak)
	}
	enabledBreak := defBreak
	enabledBreak.Enabled = true

	// 1. Regular <-> symlink transition breaks outright with score 60000 without
	// reading blob sizes or content (REQ-tree-compare-break-eligibility).
	eReg, bReg := makeBlobEntry("link_or_file", object.ModeRegular, []byte("short"))
	eSym, bSym := makeBlobEntry("link_or_file", object.ModeSymlink, []byte("target"))
	oldSide := diff.Side{Present: true, Path: "link_or_file", Mode: object.ModeRegular, ID: eReg.TargetID(), Entry: eReg}
	newSide := diff.Side{Present: true, Path: "link_or_file", Mode: object.ModeSymlink, ID: eSym.TargetID(), Entry: eSym}

	dec, err := diff.ShouldBreak(ctx, oldSide, newSide, enabledBreak)
	if err != nil {
		t.Fatalf("ShouldBreak(regular->symlink) failed: %v", err)
	}
	if !dec.Break || dec.DeletionScore != diff.MaxGitScore || dec.EditScore != diff.MaxGitScore {
		t.Fatalf("expected regular->symlink to break with 60000, got %+v", dec)
	}
	if bReg.sizeCalls.Load() != 0 || bSym.sizeCalls.Load() != 0 {
		t.Fatalf("expected 0 size calls for regular->symlink transition, got %d, %d",
			bReg.sizeCalls.Load(), bSym.sizeCalls.Load())
	}

	// 2. Blobs smaller than MinBreakSize (400 bytes) check Size(ctx) first and
	// do not break or open content streams (REQ-tree-compare-break-eligibility, REQ-tree-compare-size-first, REQ-tree-compare-content-scope).
	var order []string
	var mu sync.Mutex
	eSmall1, bSmall1 := makeBlobEntry("small.txt", object.ModeRegular, bytes.Repeat([]byte("a\n"), 100)) // 200 bytes
	eSmall2, bSmall2 := makeBlobEntry("small.txt", object.ModeRegular, bytes.Repeat([]byte("b\n"), 100)) // 200 bytes
	bSmall1.label = "old"
	bSmall1.sizeOrder = &order
	bSmall1.orderMu = &mu
	bSmall2.label = "new"
	bSmall2.sizeOrder = &order
	bSmall2.orderMu = &mu

	decSmall, err := diff.ShouldBreak(
		ctx,
		diff.Side{Present: true, Path: "small.txt", Mode: object.ModeRegular, ID: eSmall1.TargetID(), Entry: eSmall1},
		diff.Side{Present: true, Path: "small.txt", Mode: object.ModeRegular, ID: eSmall2.TargetID(), Entry: eSmall2},
		enabledBreak,
	)
	if err != nil {
		t.Fatalf("ShouldBreak(small) failed: %v", err)
	}
	if decSmall.Break || bSmall1.openCalls.Load() != 0 || bSmall2.openCalls.Load() != 0 {
		t.Fatalf("expected small blobs (<400B) not to break or open streams, got dec=%+v open=(%d,%d)",
			decSmall, bSmall1.openCalls.Load(), bSmall2.openCalls.Load())
	}
	if len(order) != 2 || order[0] != "size:old" || order[1] != "size:new" {
		t.Fatalf("expected size calls before open, got %v", order)
	}

	// 3. Complete rewrite >= 400 bytes breaks and retains score when deletionScore >= MergeScore
	// (REQ-tree-compare-break-decision, REQ-tree-compare-break-pairing, REQ-tree-compare-break-rejoin).
	eBigOld, _ := makeBlobEntry("rewrite.txt", object.ModeRegular, bytes.Repeat([]byte("old line content\n"), 30)) // 510 bytes
	eBigNew, _ := makeBlobEntry("rewrite.txt", object.ModeRegular, bytes.Repeat([]byte("completely new!\n"), 30))  // 480 bytes
	dRewrite := diff.TreeDifference{
		Path:   "rewrite.txt",
		Old:    diff.Side{Present: true, Path: "rewrite.txt", Mode: object.ModeRegular, ID: eBigOld.TargetID(), Entry: eBigOld},
		New:    diff.Side{Present: true, Path: "rewrite.txt", Mode: object.ModeRegular, ID: eBigNew.TargetID(), Entry: eBigNew},
		Status: diff.StatusModified,
	}

	broken, err := diff.BreakRewrites(ctx, []diff.TreeDifference{dRewrite}, enabledBreak)
	if err != nil {
		t.Fatalf("BreakRewrites failed: %v", err)
	}
	if len(broken) != 2 ||
		broken[0].Status != diff.StatusDeleted || !broken[0].BrokenPair || broken[0].Score.Value != diff.MaxGitScore ||
		broken[1].Status != diff.StatusAdded || !broken[1].BrokenPair || broken[1].Score.Value != diff.MaxGitScore {
		t.Fatalf("expected broken D and A halves with score 60000, got %+v", broken)
	}

	// Rejoining unpaired broken halves restores the modification with its retained rewrite score
	// (REQ-tree-compare-break-rejoin).
	rejoined := diff.MergeBroken(broken)
	if len(rejoined) != 1 || rejoined[0].Status != diff.StatusModified || rejoined[0].Score.Value != diff.MaxGitScore {
		t.Fatalf("expected rejoined M with retained score 60000, got %+v", rejoined)
	}

	// Rejoining broken halves in reversed [add, del] order also converts any
	// outgoing Rename from the rejoined path into a Copy.
	revWithRename := []diff.TreeDifference{
		broken[1], // broken add half
		{
			Path:   "clone.txt",
			Old:    dRewrite.Old,
			New:    diff.Side{Present: true, Path: "clone.txt", Mode: object.ModeRegular, ID: dRewrite.Old.ID},
			Status: diff.StatusRenamed,
			Score:  diff.GitScore(diff.MaxGitScore),
		},
		broken[0], // broken del half
	}
	rejoinedRev := diff.MergeBroken(revWithRename)
	if len(rejoinedRev) != 2 || rejoinedRev[0].Status != diff.StatusModified || rejoinedRev[0].Path != "rewrite.txt" ||
		rejoinedRev[1].Status != diff.StatusCopied || rejoinedRev[1].Path != "clone.txt" {
		t.Fatalf("expected rejoined rewrite.txt + clone.txt downgraded to Copy, got %+v", rejoinedRev)
	}

	// 3b. Plain scalar zero values (-B0%/0%): BreakScore == 0 and MergeScore == 0
	// mean literal 0 rather than being overwritten with 30000/36000.
	kept80 := bytes.Repeat([]byte("shared_line_k\n"), 40) // 560 bytes
	old20 := append(bytes.Clone(kept80), bytes.Repeat([]byte("removed_line_\n"), 10)...)
	new20 := append(bytes.Clone(kept80), bytes.Repeat([]byte("inserted_line\n"), 10)...)
	eModOld, _ := makeBlobEntry("mod20.txt", object.ModeRegular, old20)
	eModNew, _ := makeBlobEntry("mod20.txt", object.ModeRegular, new20)
	dMod20 := diff.TreeDifference{
		Path:   "mod20.txt",
		Old:    diff.Side{Present: true, Path: "mod20.txt", Mode: object.ModeRegular, ID: eModOld.TargetID(), Entry: eModOld},
		New:    diff.Side{Present: true, Path: "mod20.txt", Mode: object.ModeRegular, ID: eModNew.TargetID(), Entry: eModNew},
		Status: diff.StatusModified,
	}
	unbrokenDefault, err := diff.BreakRewrites(ctx, []diff.TreeDifference{dMod20}, enabledBreak)
	if err != nil || len(unbrokenDefault) != 1 {
		t.Fatalf("expected 20%% edit not to break under DefaultBreakOptions, got %+v (err=%v)", unbrokenDefault, err)
	}
	brokenZeroZero, err := diff.BreakRewrites(ctx, []diff.TreeDifference{dMod20}, diff.BreakOptions{
		Enabled:    true,
		BreakScore: 0,
		MergeScore: 0,
	})
	if err != nil || len(brokenZeroZero) != 2 || brokenZeroZero[0].Score.Value <= 0 {
		t.Fatalf("expected 20%% edit to break and retain score > 0 under -B0%%/0%%, got %+v (err=%v)", brokenZeroZero, err)
	}

	// 4. Exact monotonic break boundary: when 501 of 1001 bytes are removed and 0 added,
	// deletionScore = editScore = floor(501 * 60000 / 1001) = 30029, so BreakScore=30029
	// breaks while BreakScore=30030 does not (REQ-tree-compare-break-decision).
	partKept := bytes.Repeat([]byte("keep12345\n"), 50)                 // 500 bytes
	partRemoved := append(bytes.Repeat([]byte("drop12345\n"), 50), 'x') // 501 bytes
	fullSrc := append(bytes.Clone(partKept), partRemoved...)            // 1001 bytes
	eBoundOld, _ := makeBlobEntry("bound.txt", object.ModeRegular, fullSrc)
	eBoundNew, _ := makeBlobEntry("bound.txt", object.ModeRegular, partKept)

	atBoundOpts := enabledBreak
	atBoundOpts.BreakScore = 30029
	decAtBound, err := diff.ShouldBreak(
		ctx,
		diff.Side{Present: true, Path: "bound.txt", Mode: object.ModeRegular, ID: eBoundOld.TargetID(), Entry: eBoundOld},
		diff.Side{Present: true, Path: "bound.txt", Mode: object.ModeRegular, ID: eBoundNew.TargetID(), Entry: eBoundNew},
		atBoundOpts,
	)
	if err != nil {
		t.Fatalf("ShouldBreak(at-bound) failed: %v", err)
	}
	if !decAtBound.Break || decAtBound.DeletionScore != 30029 || decAtBound.EditScore != 30029 {
		t.Fatalf("expected Break=true at exact threshold 30029, got %+v", decAtBound)
	}

	aboveBoundOpts := enabledBreak
	aboveBoundOpts.BreakScore = 30030
	decAboveBound, err := diff.ShouldBreak(
		ctx,
		diff.Side{Present: true, Path: "bound.txt", Mode: object.ModeRegular, ID: eBoundOld.TargetID(), Entry: eBoundOld},
		diff.Side{Present: true, Path: "bound.txt", Mode: object.ModeRegular, ID: eBoundNew.TargetID(), Entry: eBoundNew},
		aboveBoundOpts,
	)
	if err != nil {
		t.Fatalf("ShouldBreak(above-bound) failed: %v", err)
	}
	if decAboveBound.Break {
		t.Fatalf("expected Break=false when scores (30029) < BreakScore (30030), got %+v", decAboveBound)
	}

	// 4b. Deletion-score branch triggers independently when deletionScore > breakScore
	// while editScore < breakScore (text CRLF omits '\r' from counted added bytes
	// while raw dstSize remains the denominator).
	keptLine := []byte("keep12345\n") // 10 bytes
	delOnlySrc := append(bytes.Clone(keptLine), bytes.Repeat([]byte("drop12345\n"), 39)...)
	delOnlyDst := append(bytes.Clone(keptLine), bytes.Repeat([]byte("\r\n"), 500)...)
	eDelOnlyOld, _ := makeBlobEntry("delbranch.txt", object.ModeRegular, delOnlySrc)
	eDelOnlyNew, _ := makeBlobEntry("delbranch.txt", object.ModeRegular, delOnlyDst)
	delBranchOpts := enabledBreak
	delBranchOpts.BreakScore = 55000 // deletionScore=58500 > 55000, editScore=52871 < 55000
	decDelBranch, err := diff.ShouldBreak(
		ctx,
		diff.Side{Present: true, Path: "delbranch.txt", Mode: object.ModeRegular, ID: eDelOnlyOld.TargetID(), Entry: eDelOnlyOld},
		diff.Side{Present: true, Path: "delbranch.txt", Mode: object.ModeRegular, ID: eDelOnlyNew.TargetID(), Entry: eDelOnlyNew},
		delBranchOpts,
	)
	if err != nil {
		t.Fatalf("ShouldBreak(deletion-branch) failed: %v", err)
	}
	if !decDelBranch.Break || decDelBranch.DeletionScore <= 55000 || decDelBranch.EditScore >= 55000 {
		t.Fatalf("expected Break=true via deletionScore>55000 with editScore<55000, got %+v", decDelBranch)
	}

	// 4c. Overflow-free editScore when removed + added exceeds math.MaxUint64.
	hugeBreakOpts := enabledBreak
	hugeBreakOpts.BreakScore = diff.MaxGitScore
	hugeBreakOpts.Content = diff.FuncContentSource{
		SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) {
			return math.MaxUint64 - 5, nil
		},
		ReadFunc: func(sCtx context.Context, _ diff.Side) ([]byte, error) {
			if isNew, _ := diff.SideDirection(sCtx); isNew {
				return []byte("new-bytes\n"), nil
			}
			return []byte("old-bytes\n"), nil
		},
	}
	decHuge, err := diff.ShouldBreak(
		ctx,
		diff.Side{Present: true, Path: "huge.txt", Mode: object.ModeRegular, ID: eBoundOld.TargetID()},
		diff.Side{Present: true, Path: "huge.txt", Mode: object.ModeRegular, ID: eBoundNew.TargetID()},
		hugeBreakOpts,
	)
	if err != nil {
		t.Fatalf("ShouldBreak(huge) failed: %v", err)
	}
	if !decHuge.Break || decHuge.EditScore < diff.MaxGitScore {
		t.Fatalf("expected overflow-free Break=true with EditScore>=60000, got %+v", decHuge)
	}

	// 5. BreakRewrites clears prior score when an eligible modification
	// does not break, propagates BinaryResolver errors, and rejects unusable
	// paths with ErrOutsideRoot.
	notBroken, err := diff.BreakRewrites(ctx, []diff.TreeDifference{
		{
			Path:   "bound.txt",
			Old:    diff.Side{Present: true, Path: "bound.txt", Mode: object.ModeRegular, ID: eBoundOld.TargetID(), Entry: eBoundOld},
			New:    diff.Side{Present: true, Path: "bound.txt", Mode: object.ModeRegular, ID: eBoundNew.TargetID(), Entry: eBoundNew},
			Status: diff.StatusModified,
			Score:  diff.RawAdapterGitScore(85),
		},
	}, aboveBoundOpts)
	if err != nil {
		t.Fatalf("BreakRewrites(above-bound) failed: %v", err)
	}
	if len(notBroken) != 1 || notBroken[0].Score.Value != 0 {
		t.Fatalf("expected non-breaking pair to have score cleared, got %+v", notBroken)
	}

	binBoom := errors.New("binary resolver boom")
	failBinOpts := enabledBreak
	failBinOpts.Binary = diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
		return diff.BinaryAuto, binBoom
	})
	if _, err = diff.BreakRewrites(ctx, []diff.TreeDifference{dRewrite}, failBinOpts); !errors.Is(err, binBoom) {
		t.Fatalf("expected BinaryResolver error %v, got %v", binBoom, err)
	}

	// Custom BinaryClassifier overrides automatic NUL scan on BreakRewrites / ShouldBreak
	// when Binary is nil or BinaryAuto, and is overridden by explicit BinaryText / BinaryBinary.
	var lfBreakBuf, crlfBreakBuf bytes.Buffer
	for i := range 30 {
		lfBreakBuf.WriteString("break line content ")
		lfBreakBuf.WriteByte(byte('0' + (i % 10)))
		lfBreakBuf.WriteByte(byte('A' + (i / 10)))
		lfBreakBuf.WriteByte('\n')
		crlfBreakBuf.WriteString("break line content ")
		crlfBreakBuf.WriteByte(byte('0' + (i % 10)))
		crlfBreakBuf.WriteByte(byte('A' + (i / 10)))
		crlfBreakBuf.WriteString("\r\n")
	}
	eLFBrk, _ := makeBlobEntry("eol.txt", object.ModeRegular, lfBreakBuf.Bytes())
	eCRLFBrk, _ := makeBlobEntry("eol.txt", object.ModeRegular, crlfBreakBuf.Bytes())
	dEOL := diff.TreeDifference{
		Path:   "eol.txt",
		Old:    diff.Side{Present: true, Path: "eol.txt", Mode: object.ModeRegular, ID: eLFBrk.TargetID(), Entry: eLFBrk},
		New:    diff.Side{Present: true, Path: "eol.txt", Mode: object.ModeRegular, ID: eCRLFBrk.TargetID(), Entry: eCRLFBrk},
		Status: diff.StatusModified,
	}
	dEOLRev := diff.TreeDifference{
		Path:   "eol_rev.txt",
		Old:    diff.Side{Present: true, Path: "eol_rev.txt", Mode: object.ModeRegular, ID: eCRLFBrk.TargetID(), Entry: eCRLFBrk},
		New:    diff.Side{Present: true, Path: "eol_rev.txt", Mode: object.ModeRegular, ID: eLFBrk.TargetID(), Entry: eLFBrk},
		Status: diff.StatusModified,
	}
	// Default text mode strips '\r' before '\n' on both old and new sides -> 0 removed bytes -> neither breaks.
	eolDefault, err := diff.BreakRewrites(ctx, []diff.TreeDifference{dEOL, dEOLRev}, enabledBreak)
	if err != nil || len(eolDefault) != 2 {
		t.Fatalf("expected LF<->CRLF modifications not to break in text mode, got (%+v, %v)", eolDefault, err)
	}
	// Custom BinaryClassifier forcing binary hashes '\r' into every chunk on both old and new sides -> both break into D + A!
	customBinBreak := enabledBreak
	customBinBreak.BinaryClassifier = diff.BinaryClassifierFunc(func(_ context.Context, _ uint64, _ []byte) (bool, error) {
		return true, nil
	})
	eolBroken, err := diff.BreakRewrites(ctx, []diff.TreeDifference{dEOL, dEOLRev}, customBinBreak)
	if err != nil || len(eolBroken) != 4 || !eolBroken[0].BrokenPair || !eolBroken[2].BrokenPair {
		t.Fatalf("expected LF<->CRLF modifications to break when BinaryClassifier forces binary, got (%+v, %v)", eolBroken, err)
	}
	// Explicit BinaryText from BinaryResolver overrides BinaryClassifier returning true.
	explicitTextBreak := customBinBreak
	explicitTextBreak.Binary = diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
		return diff.BinaryText, nil
	})
	eolExplicitText, err := diff.BreakRewrites(ctx, []diff.TreeDifference{dEOL, dEOLRev}, explicitTextBreak)
	if err != nil || len(eolExplicitText) != 2 {
		t.Fatalf("expected explicit BinaryText to override BinaryClassifier in BreakRewrites, got (%+v, %v)", eolExplicitText, err)
	}

	_, err = diff.BreakRewrites(ctx, []diff.TreeDifference{
		{
			Path:   "..",
			Old:    diff.Side{Present: true, Path: "..", Mode: object.ModeRegular, ID: eBoundOld.TargetID(), Entry: eBoundOld},
			New:    diff.Side{Present: true, Path: "..", Mode: object.ModeRegular, ID: eBoundNew.TargetID(), Entry: eBoundNew},
			Status: diff.StatusModified,
		},
	}, enabledBreak)
	if !errors.Is(err, diff.ErrOutsideRoot) {
		t.Fatalf("expected ErrOutsideRoot on unusable path in BreakRewrites, got %v", err)
	}

	// 6. Invalid BreakScore / MergeScore fails with ErrInvalidComparisonOptions,
	// while 0 returns literal 0.
	bs0, ms0, err := diff.ValidateBreakOptions(diff.BreakOptions{})
	if err != nil || bs0 != 0 || ms0 != 0 {
		t.Fatalf("ValidateBreakOptions(zero) = (%d, %d, %v), want (0, 0, nil)", bs0, ms0, err)
	}
	_, _, err = diff.ValidateBreakOptions(diff.BreakOptions{BreakScore: -1})
	if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidComparisonOptions for negative BreakScore, got %v", err)
	}
	_, _, err = diff.ValidateBreakOptions(diff.BreakOptions{MergeScore: 60001})
	if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidComparisonOptions for MergeScore > 60000, got %v", err)
	}
}

func TestBreakProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-break-pairing",
		"REQ-tree-compare-break-rejoin",
	)
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 6).Draw(rt, "n")
		diffs := make([]diff.TreeDifference, 0, n*2)
		for i := 0; i < n; i++ {
			path := rapid.StringMatching(`file[0-9]\.txt`).Draw(rt, "path")
			broken := rapid.Bool().Draw(rt, "broken")
			scoreVal := rapid.IntRange(0, diff.MaxGitScore).Draw(rt, "score")
			id1 := computeObjectID(object.SHA1, object.KindBlob, []byte(path+"old"))
			id2 := computeObjectID(object.SHA1, object.KindBlob, []byte(path+"new"))
			if broken {
				sc := diff.GitScore(scoreVal)
				diffs = append(diffs,
					diff.TreeDifference{
						Path:       path,
						Old:        diff.Side{Present: true, Path: path, Mode: object.ModeRegular, ID: id1},
						New:        diff.Side{Present: false, Path: path},
						Status:     diff.StatusDeleted,
						Score:      sc,
						BrokenPair: true,
					},
					diff.TreeDifference{
						Path:       path,
						Old:        diff.Side{Present: false, Path: path},
						New:        diff.Side{Present: true, Path: path, Mode: object.ModeRegular, ID: id2},
						Status:     diff.StatusAdded,
						Score:      sc,
						BrokenPair: true,
					},
				)
			} else {
				diffs = append(diffs, diff.TreeDifference{
					Path:   path,
					Old:    diff.Side{Present: true, Path: path, Mode: object.ModeRegular, ID: id1},
					New:    diff.Side{Present: true, Path: path, Mode: object.ModeRegular, ID: id2},
					Status: diff.StatusModified,
				})
			}
		}

		merged := diff.MergeBroken(diffs)
		for _, d := range merged {
			if d.BrokenPair {
				rt.Fatalf("MergeBroken left BrokenPair=true on %+v", d)
			}
			if !d.Old.Present || !d.New.Present {
				rt.Fatalf("expected all pairs rejoined, got one-sided %+v", d)
			}
		}
	})

	// Property: ShouldBreak with custom BinaryClassifier matches explicit BinaryResolver of the effective mode.
	ctx := context.Background()
	var lfBuf, crlfBuf bytes.Buffer
	for i := range 30 {
		lfBuf.WriteString("prop break line ")
		lfBuf.WriteByte(byte('0' + (i % 10)))
		lfBuf.WriteByte(byte('A' + (i / 10)))
		lfBuf.WriteByte('\n')
		crlfBuf.WriteString("prop break line ")
		crlfBuf.WriteByte(byte('0' + (i % 10)))
		crlfBuf.WriteByte(byte('A' + (i / 10)))
		crlfBuf.WriteString("\r\n")
	}
	eLF, _ := makeBlobEntry("prop.txt", object.ModeRegular, lfBuf.Bytes())
	eCRLF, _ := makeBlobEntry("prop.txt", object.ModeRegular, crlfBuf.Bytes())
	sLF := diff.Side{Present: true, Path: "prop.txt", Mode: object.ModeRegular, ID: eLF.TargetID(), Entry: eLF}
	sCRLF := diff.Side{Present: true, Path: "prop.txt", Mode: object.ModeRegular, ID: eCRLF.TargetID(), Entry: eCRLF}

	rapid.Check(t, func(rt *rapid.T) {
		resKind := rapid.IntRange(0, 3).Draw(rt, "resKind") // 0:nil, 1:Auto, 2:Text, 3:Binary
		customBin := rapid.Bool().Draw(rt, "customBin")
		opts := diff.DefaultBreakOptions()
		opts.Enabled = true
		if resKind > 0 {
			m := []diff.BinaryMode{diff.BinaryAuto, diff.BinaryText, diff.BinaryBinary}[resKind-1]
			opts.Binary = diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
				return m, nil
			})
		}
		opts.BinaryClassifier = diff.BinaryClassifierFunc(func(_ context.Context, _ uint64, _ []byte) (bool, error) {
			return customBin, nil
		})
		dec, err := diff.ShouldBreak(ctx, sLF, sCRLF, opts)
		if err != nil {
			rt.Fatalf("ShouldBreak failed: %v", err)
		}
		effBin := customBin
		if resKind == 2 {
			effBin = false
		} else if resKind == 3 {
			effBin = true
		}
		if dec.Break != effBin {
			rt.Fatalf("dec.Break = %v, want %v (resKind=%d customBin=%v)", dec.Break, effBin, resKind, customBin)
		}
	})

	// Same-path NullID sides disambiguate old vs new via SideDirection(ctx) in ShouldBreak.
	nullID, _ := object.SHA1.NullID()
	oldRewrite := bytes.Repeat([]byte("completely old content line\n"), 20)
	newRewrite := bytes.Repeat([]byte("brand new rewritten content\n"), 20)
	sameNullOld := diff.Side{Present: true, Path: "same.txt", Mode: object.ModeRegular, ID: nullID}
	sameNullNew := diff.Side{Present: true, Path: "same.txt", Mode: object.ModeRegular, ID: nullID}
	dirBreakOpts := diff.DefaultBreakOptions()
	dirBreakOpts.Enabled = true
	dirBreakOpts.Content = diff.FuncContentSource{
		SizeFunc: func(sCtx context.Context, _ diff.Side) (uint64, error) {
			if isNew, ok := diff.SideDirection(sCtx); ok && isNew {
				return uint64(len(newRewrite)), nil
			}
			return uint64(len(oldRewrite)), nil
		},
		ReadFunc: func(sCtx context.Context, _ diff.Side) ([]byte, error) {
			if isNew, ok := diff.SideDirection(sCtx); ok && isNew {
				return newRewrite, nil
			}
			return oldRewrite, nil
		},
	}
	dirDec, err := diff.ShouldBreak(ctx, sameNullOld, sameNullNew, dirBreakOpts)
	if err != nil || !dirDec.Break {
		t.Fatalf("ShouldBreak on same-path NullID overlay = (%+v, %v), want Break=true", dirDec, err)
	}
}
