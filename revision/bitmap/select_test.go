package bitmap_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestCommitSelectionWindowsAndOrdering(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-selection-order",
		"REQ-bitmap-selection-small",
		"REQ-bitmap-selection-windows",
		"REQ-bitmap-selection-choice",
	)

	// 1. Full unsigned 64-bit committer timestamp ordering (no 32-bit wraparound) + stable ties.
	c1 := bitmap.CommitCandidate{ID: makeSyntheticID(t, object.SHA1, 0x01, 1), CommitterTime: 100}
	c2 := bitmap.CommitCandidate{ID: makeSyntheticID(t, object.SHA1, 0x02, 2), CommitterTime: math.MaxUint64}
	c3 := bitmap.CommitCandidate{ID: makeSyntheticID(t, object.SHA1, 0x03, 3), CommitterTime: 100}

	ordered := bitmap.OrderCandidates([]bitmap.CommitCandidate{c1, c2, c3})
	wantOrder := []object.ID{c2.ID, c1.ID, c3.ID}
	gotOrder := []object.ID{ordered[0].ID, ordered[1].ID, ordered[2].ID}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("OrderCandidates = %v, want %v", gotOrder, wantOrder)
	}

	// Nil CommitSelectorFunc returns nil safely without panicking.
	var nilSel bitmap.CommitSelectorFunc
	if got := nilSel.SelectCommits(ordered); got != nil {
		t.Fatalf("nil CommitSelectorFunc.SelectCommits = %v, want nil", got)
	}

	// 2. <= 64 candidates selects every candidate.
	small := make([]bitmap.CommitCandidate, 64)
	for i := range small {
		small[i] = bitmap.CommitCandidate{
			ID:            makeSyntheticID(t, object.SHA1, 0x10, uint32(i+1)),
			CommitterTime: uint64(1000 - i),
		}
	}
	if got := bitmap.SelectCommits(small); len(got) != 64 {
		t.Fatalf("SelectCommits(64) len = %d, want 64", len(got))
	}

	// 3. Logarithmic windows above 64:
	// [0..63] -> 64 singleton windows,
	// [64..127] -> 32 windows of width 2,
	// [128..131] -> width 4,
	// [132..135] -> width 4,
	// [136..137] -> partial final window of width 2 (total 138 candidates -> 64+32+3 = 99 selected).
	cands := make([]bitmap.CommitCandidate, 138)
	for i := range cands {
		cands[i] = bitmap.CommitCandidate{
			ID:            makeSyntheticID(t, object.SHA1, 0x20, uint32(i)),
			CommitterTime: uint64(10000 - i),
			ParentCount:   1,
		}
	}
	// Window [64, 65]: neither preferred nor merge -> picks first (newest) commit 64.
	// Window [128, 131]: make 129 and 130 merges -> picks FIRST merge 129!
	cands[129].ParentCount = 2
	cands[130].ParentCount = 2
	// Window [132, 135]: make 132 merge, 134 preferred, 135 preferred -> picks FIRST preferred 134!
	cands[132].ParentCount = 2
	cands[134].Preferred = true
	cands[135].Preferred = true
	// Partial tail window [136, 137]: make 137 merge -> picks merge 137!
	cands[137].ParentCount = 2

	selected := bitmap.SelectCommits(cands)
	if len(selected) != 99 {
		t.Fatalf("SelectCommits(138) len = %d, want 99", len(selected))
	}
	if selected[63].ID != cands[63].ID {
		t.Fatalf("singleton [63] picked %s, want %s", selected[63].ID, cands[63].ID)
	}
	if selected[64].ID != cands[64].ID {
		t.Fatalf("window [64,65] picked %s, want newest commit 64 (%s)", selected[64].ID, cands[64].ID)
	}
	if selected[96].ID != cands[129].ID {
		t.Fatalf("window [128,131] picked %s, want first merge 129 (%s)", selected[96].ID, cands[129].ID)
	}
	if selected[97].ID != cands[134].ID {
		t.Fatalf("window [132,135] picked %s, want first preferred 134 (%s)", selected[97].ID, cands[134].ID)
	}
	if selected[98].ID != cands[137].ID {
		t.Fatalf("partial tail window [136,137] picked %s, want merge 137 (%s)", selected[98].ID, cands[137].ID)
	}

	// 4. Verify large-scale cap at 4096: for 140,000 candidates, octaves through
	// 131,072 contribute 64 + 11*32 = 416 windows, plus ceil((140000-131072)/4096) = 3 -> 419.
	const bigN = 140000
	bigCands := make([]bitmap.CommitCandidate, bigN)
	for i := range bigCands {
		bigCands[i] = bitmap.CommitCandidate{
			ID:            makeSyntheticID(t, object.SHA1, byte(i>>16), uint32(i+1)),
			CommitterTime: uint64(bigN - i),
		}
	}
	bigSelected := bitmap.SelectCommits(bigCands)
	if len(bigSelected) != 419 {
		t.Fatalf("SelectCommits(%d) len = %d, want 419", bigN, len(bigSelected))
	}
}

func TestPseudoMergeGroupSelectionAndPowerLaw(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-pseudo-inputs",
		"REQ-bitmap-pseudo-candidates",
		"REQ-bitmap-pseudo-stable",
		"REQ-bitmap-pseudo-unstable",
	)

	evalTime := time.Date(2026, time.May, 15, 12, 0, 0, 0, time.UTC)
	def := bitmap.DefaultPseudoMergeGroup("remotes", "refs/remotes/([^/]+)/", evalTime)
	if def.Decay != 1 || def.SampleRate != 1 || def.MaxMerges != 64 || def.StableSize != 512 {
		t.Fatalf("unexpected DefaultPseudoMergeGroup scalars: %+v", def)
	}
	wantUnstable := evalTime.Add(-7 * 24 * time.Hour).Unix()
	wantStable := time.Date(2026, time.April, 15, 12, 0, 0, 0, time.UTC).Unix()
	if def.UnstableCutoff != wantUnstable || def.StableCutoff != wantStable {
		t.Fatalf("cutoffs = (%d, %d), want (%d, %d)", def.UnstableCutoff, def.StableCutoff, wantUnstable, wantStable)
	}
	if err := bitmap.ValidatePseudoMergeGroup(def); err != nil {
		t.Fatalf("ValidatePseudoMergeGroup(default): %v", err)
	}

	// Validation error cases.
	badGroups := []bitmap.PseudoMergeGroup{
		{Name: "g", Pattern: "", Decay: 1, SampleRate: 1, MaxMerges: 8, StableSize: 8},
		{Name: "g", Pattern: "refs/", Decay: 1, SampleRate: 1, UnstableCutoff: 100, StableCutoff: 200, MaxMerges: 8, StableSize: 8},
		{Name: "g", Pattern: "refs/", Decay: -0.1, SampleRate: 1, MaxMerges: 8, StableSize: 8},
		{Name: "g", Pattern: "refs/", Decay: 1, SampleRate: 0, MaxMerges: 8, StableSize: 8},
		{Name: "g", Pattern: "refs/", Decay: 1, SampleRate: 1.5, MaxMerges: 8, StableSize: 8},
		{Name: "g", Pattern: "refs/", Decay: 1, SampleRate: 1, MaxMerges: -1, StableSize: 8},
		{Name: "g", Pattern: "refs/", Decay: 1, SampleRate: 1, MaxMerges: 8, StableSize: 0},
	}
	for _, bg := range badGroups {
		if err := bitmap.ValidatePseudoMergeGroup(bg); !errors.Is(err, bitmap.ErrInvalidOptions) {
			t.Fatalf("ValidatePseudoMergeGroup(%+v) = %v, want ErrInvalidOptions", bg, err)
		}
	}

	compiler := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})

	// Power-law cumulative partition: 10,000 unstable commits, decay = 1.5, maxMerges = 6, sampleRate = 1
	// -> strictly decreasing spans covering all 10,000 commits: {5469, 1934, 1052, 684, 489, 372}.
	refs10k := make([]bitmap.ResolvedRefCandidate, 10000)
	for i := range refs10k {
		refs10k[i] = bitmap.ResolvedRefCandidate{
			Name:          fmt.Sprintf("refs/tags/t-%05d", i),
			CommitID:      makeSyntheticID(t, object.SHA1, byte(i>>8), uint32(i+1)),
			CommitterTime: int64(1000 + i),
		}
	}
	powerGroup := bitmap.PseudoMergeGroup{
		Name:           "power",
		Pattern:        "refs/tags/",
		Decay:          1.5,
		SampleRate:     1.0,
		UnstableCutoff: 50000,
		StableCutoff:   0,
		MaxMerges:      6,
		StableSize:     512,
	}
	pms, err := bitmap.SelectPseudoMerges(context.Background(), []bitmap.PseudoMergeGroup{powerGroup}, refs10k, compiler)
	if err != nil {
		t.Fatalf("SelectPseudoMerges(10k): %v", err)
	}
	wantSizes := []int{5469, 1934, 1052, 684, 489, 372}
	if len(pms) != len(wantSizes) {
		t.Fatalf("len(pms) = %d, want %d", len(pms), len(wantSizes))
	}
	totalCovered := 0
	for i, wantSz := range wantSizes {
		if len(pms[i].Commits) != wantSz {
			t.Fatalf("pms[%d] len = %d, want %d", i, len(pms[i].Commits), wantSz)
		}
		if pms[i].SubGroup != "refs/tags/" || pms[i].Stable {
			t.Fatalf("unexpected pms[%d] metadata: %+v", i, pms[i])
		}
		totalCovered += len(pms[i].Commits)
	}
	if totalCovered != 10000 {
		t.Fatalf("total covered = %d, want 10000", totalCovered)
	}

	// Unbounded capture-group naming (all 16 participating captures joined with '-'),
	// stable chunking, ordinary-bitmap exclusion from unstable pool, and sampleRate stride.
	pat16 := "refs/(a)/(b)/(c)/(d)/(e)/(f)/(g)/(h)/(i)/(j)/(k)/(l)/(m)/(n)/(o)/(p)"
	capRefs := []bitmap.ResolvedRefCandidate{
		{
			Name:              "refs/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p1",
			CommitID:          makeSyntheticID(t, object.SHA1, 0x41, 1),
			CommitterTime:     100, // stable (<= 200), even if HasOrdinaryBitmap is true!
			HasOrdinaryBitmap: true,
		},
		{
			Name:          "refs/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p2",
			CommitID:      makeSyntheticID(t, object.SHA1, 0x42, 2),
			CommitterTime: 150, // stable
		},
		{
			Name:          "refs/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p3",
			CommitID:      makeSyntheticID(t, object.SHA1, 0x43, 3),
			CommitterTime: 180, // stable (3rd -> second stable chunk of size 2)
		},
		{
			Name:              "refs/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p4",
			CommitID:          makeSyntheticID(t, object.SHA1, 0x44, 4),
			CommitterTime:     300, // unstable, but HasOrdinaryBitmap -> excluded!
			HasOrdinaryBitmap: true,
		},
		{
			Name:          "refs/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p5",
			CommitID:      makeSyntheticID(t, object.SHA1, 0x45, 5),
			CommitterTime: 310, // unstable index 0 -> sampled (0 % 2 == 0)
		},
		{
			Name:          "refs/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p6",
			CommitID:      makeSyntheticID(t, object.SHA1, 0x46, 6),
			CommitterTime: 320, // unstable index 1 -> skipped by sampleRate 0.5
		},
		{
			Name:          "refs/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p7",
			CommitID:      makeSyntheticID(t, object.SHA1, 0x47, 7),
			CommitterTime: 330, // unstable index 2 -> sampled (2 % 2 == 0)
		},
	}
	capGroup := bitmap.PseudoMergeGroup{
		Name:           "caps",
		Pattern:        pat16,
		Decay:          1.0,
		SampleRate:     0.5,
		StableCutoff:   200,
		UnstableCutoff: 400,
		MaxMerges:      4,
		StableSize:     2,
	}
	capPMs, err := bitmap.SelectPseudoMerges(context.Background(), []bitmap.PseudoMergeGroup{capGroup}, capRefs, compiler)
	if err != nil {
		t.Fatalf("SelectPseudoMerges(caps): %v", err)
	}
	wantSub := "a-b-c-d-e-f-g-h-i-j-k-l-m-n-o-p"
	if len(capPMs) != 4 {
		t.Fatalf("len(capPMs) = %d, want 4 (2 stable chunks + 2 sampled unstable buckets)", len(capPMs))
	}
	if capPMs[0].SubGroup != wantSub || !capPMs[0].Stable || len(capPMs[0].Commits) != 2 {
		t.Fatalf("unexpected capPMs[0]: %+v", capPMs[0])
	}
	if !capPMs[1].Stable || len(capPMs[1].Commits) != 1 {
		t.Fatalf("unexpected capPMs[1]: %+v", capPMs[1])
	}
	var sampledUnstable []object.ID
	for _, pm := range capPMs[2:] {
		if pm.Stable || pm.SubGroup != wantSub {
			t.Fatalf("unexpected unstable pm: %+v", pm)
		}
		sampledUnstable = append(sampledUnstable, pm.Commits...)
	}
	if !slices.Equal(sampledUnstable, []object.ID{capRefs[4].CommitID, capRefs[6].CommitID}) {
		t.Fatalf("sampled unstable commits = %v, want [%s %s]", sampledUnstable, capRefs[4].CommitID, capRefs[6].CommitID)
	}

	// Extreme tiny SampleRate (1e-300) and large Decay (1000) never overflow or produce NaN.
	extremeGroup := bitmap.PseudoMergeGroup{
		Name:           "extreme",
		Pattern:        "refs/tags/",
		Decay:          1000,
		SampleRate:     1e-300,
		UnstableCutoff: 50000,
		StableCutoff:   0,
		MaxMerges:      4,
		StableSize:     512,
	}
	extPMs, err := bitmap.SelectPseudoMerges(context.Background(), []bitmap.PseudoMergeGroup{extremeGroup}, refs10k[:10], compiler)
	if err != nil {
		t.Fatalf("SelectPseudoMerges(extreme): %v", err)
	}
	if len(extPMs) != 1 || len(extPMs[0].Commits) != 1 || extPMs[0].Commits[0] != refs10k[0].CommitID {
		t.Fatalf("extreme pseudo-merges = %+v, want single commit refs10k[0]", extPMs)
	}

	// Alias refs pointing to the same commit within one sub-group are deduplicated
	// BEFORE stable chunking and unstable power-law partitioning/sampling.
	cDupStable := makeSyntheticID(t, object.SHA1, 0x61, 1)
	cOtherStable := makeSyntheticID(t, object.SHA1, 0x62, 2)
	cDupUnstable := makeSyntheticID(t, object.SHA1, 0x63, 3)
	cOtherUnstable := makeSyntheticID(t, object.SHA1, 0x64, 4)
	aliasRefs := []bitmap.ResolvedRefCandidate{
		{Name: "refs/remotes/origin/pr-1", CommitID: cDupStable, CommitterTime: 100},
		{Name: "refs/remotes/origin/pr-1-alias1", CommitID: cDupStable, CommitterTime: 100},
		{Name: "refs/remotes/origin/pr-1-alias2", CommitID: cDupStable, CommitterTime: 100},
		{Name: "refs/remotes/origin/pr-2", CommitID: cOtherStable, CommitterTime: 150},
		{Name: "refs/remotes/origin/pr-3", CommitID: cDupUnstable, CommitterTime: 300},
		{Name: "refs/remotes/origin/pr-3-alias", CommitID: cDupUnstable, CommitterTime: 300},
		{Name: "refs/remotes/origin/pr-4", CommitID: cOtherUnstable, CommitterTime: 350},
	}
	aliasGroup := bitmap.PseudoMergeGroup{
		Name:           "aliases",
		Pattern:        "refs/remotes/([^/]+)/",
		Decay:          1.0,
		SampleRate:     1.0,
		StableCutoff:   200,
		UnstableCutoff: 400,
		MaxMerges:      2,
		StableSize:     2,
	}
	aliasPMs, err := bitmap.SelectPseudoMerges(context.Background(), []bitmap.PseudoMergeGroup{aliasGroup}, aliasRefs, compiler)
	if err != nil {
		t.Fatalf("SelectPseudoMerges(aliases): %v", err)
	}
	// Stable: 2 unique commits fit into 1 chunk of StableSize=2 ({cDupStable, cOtherStable}).
	// Unstable: 2 unique commits split across 2 power-law buckets without duplicating cDupUnstable.
	var gotStable [][]object.ID
	var gotUnstable []object.ID
	for _, pm := range aliasPMs {
		if pm.Stable {
			gotStable = append(gotStable, pm.Commits)
		} else {
			gotUnstable = append(gotUnstable, pm.Commits...)
		}
	}
	if len(gotStable) != 1 || !slices.Equal(gotStable[0], []object.ID{cDupStable, cOtherStable}) {
		t.Fatalf("deduplicated stable chunks = %v, want single chunk [%s %s]", gotStable, cDupStable, cOtherStable)
	}
	if !slices.Equal(gotUnstable, []object.ID{cDupUnstable, cOtherUnstable}) {
		t.Fatalf("deduplicated unstable commits = %v, want [%s %s]", gotUnstable, cDupUnstable, cOtherUnstable)
	}
}

type stubRegexMatcher struct {
	caps regex.Capabilities
	res  regex.Match
	err  error
}

func (m stubRegexMatcher) Capabilities() regex.Capabilities {
	return m.caps
}

func (m stubRegexMatcher) Search(context.Context, regex.Request) (regex.Match, error) {
	return m.res, m.err
}

func TestSelectPseudoMergesMatcherCapabilitiesAndUnboundedCaptures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	refs := []bitmap.ResolvedRefCandidate{
		{
			Name:          "refs/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p1",
			CommitID:      makeSyntheticID(t, object.SHA1, 0x51, 1),
			CommitterTime: 100,
		},
		{
			Name:          "refs/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p2",
			CommitID:      makeSyntheticID(t, object.SHA1, 0x52, 2),
			CommitterTime: 110,
		},
	}

	plainGroup := []bitmap.PseudoMergeGroup{{
		Name:           "plain",
		Pattern:        "refs/",
		Decay:          1,
		SampleRate:     1,
		StableCutoff:   500,
		UnstableCutoff: 500,
		MaxMerges:      4,
		StableSize:     4,
	}}

	// 1. Matcher lacking Ranges capability -> ErrCapabilityUnavailable.
	noRangesComp := regex.CompilerFunc(func(context.Context, string, regex.CompileOptions) (regex.Matcher, error) {
		return stubRegexMatcher{caps: regex.Capabilities{Ranges: false}}, nil
	})
	if _, err := bitmap.SelectPseudoMerges(ctx, plainGroup, refs, noRangesComp); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("missing Ranges capability = %v, want ErrCapabilityUnavailable", err)
	}

	// 2. Pattern with capture group + Matcher lacking Captures capability -> ErrCapabilityUnavailable.
	capGroup := []bitmap.PseudoMergeGroup{{
		Name:           "cap",
		Pattern:        "refs/([^/]+)/",
		Decay:          1,
		SampleRate:     1,
		StableCutoff:   500,
		UnstableCutoff: 500,
		MaxMerges:      4,
		StableSize:     4,
	}}
	noCapturesComp := regex.CompilerFunc(func(context.Context, string, regex.CompileOptions) (regex.Matcher, error) {
		return stubRegexMatcher{caps: regex.Capabilities{Ranges: true, Captures: false}}, nil
	})
	if _, err := bitmap.SelectPseudoMerges(ctx, capGroup, refs, noCapturesComp); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("missing Captures capability = %v, want ErrCapabilityUnavailable", err)
	}

	// 3. Matcher returning out-of-bounds Range -> ValidateMatch error (ErrEngineFailed).
	badSpanComp := regex.CompilerFunc(func(context.Context, string, regex.CompileOptions) (regex.Matcher, error) {
		return stubRegexMatcher{
			caps: regex.Capabilities{Ranges: true},
			res:  regex.Match{Matched: true, Range: regex.Span{Start: 500, End: 600, Matched: true}},
		}, nil
	})
	if _, err := bitmap.SelectPseudoMerges(ctx, plainGroup, refs, badSpanComp); !errors.Is(err, regex.ErrEngineFailed) {
		t.Fatalf("out-of-bounds match span = %v, want regex.ErrEngineFailed", err)
	}

	// 4. 17-group pattern where group 16 is optional/unmatched and group 17 matches ->
	// MaxGroups: -1 includes all participating captures beyond 15 cleanly.
	compiler := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	pat17Opt16 := "refs/(a)/(b)/(c)/(d)/(e)/(f)/(g)/(h)/(i)/(j)/(k)/(l)/(m)/(n)/(o)/(opt16/)?(p)"
	group17 := []bitmap.PseudoMergeGroup{{
		Name:           "g17",
		Pattern:        pat17Opt16,
		Decay:          1,
		SampleRate:     1,
		StableCutoff:   500,
		UnstableCutoff: 500,
		MaxMerges:      4,
		StableSize:     4,
	}}
	pms17, err := bitmap.SelectPseudoMerges(ctx, group17, refs, compiler)
	if err != nil {
		t.Fatalf("SelectPseudoMerges(g17): %v", err)
	}
	if len(pms17) != 1 || pms17[0].SubGroup != "a-b-c-d-e-f-g-h-i-j-k-l-m-n-o-p" {
		t.Fatalf("unexpected pms17: %+v", pms17)
	}
}
