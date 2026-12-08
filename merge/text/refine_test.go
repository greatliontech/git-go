package text_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestStyleMergeRefinementAndProfileGapSimplification(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-refinement",
		"REQ-merge-content-profile",
	)

	ctx := context.Background()

	// 1. Five alphanumeric lines between two sub-conflicts inside one containing base extent:
	// neither ProfileTree nor ProfileStandalone coalesces them; both retain the containing base provenance.
	base := []byte("old1\nold2\n")
	ours := []byte("OURS_A\nalnum1\nalnum2\nalnum3\nalnum4\nalnum5\nOURS_B\n")
	theirs := []byte("THEIRS_A\nalnum1\nalnum2\nalnum3\nalnum4\nalnum5\nTHEIRS_B\n")

	for _, prof := range []text.Profile{text.ProfileStandalone, text.ProfileTree} {
		opts := text.DefaultOptions()
		opts.Profile = prof
		res, err := text.Merge(ctx, opts, text.Request{
			Base:   base,
			Ours:   ours,
			Theirs: theirs,
			Path:   "alnum5.txt",
		})
		if err != nil {
			t.Fatalf("Merge(%v) failed: %v", prof, err)
		}
		if res.ConflictCount != 2 {
			t.Fatalf("Merge(%v) ConflictCount = %d, want 2\n%s", prof, res.ConflictCount, res.Content)
		}
		// Both refined conflicts retain the containing base extent [0, +2].
		for i, c := range res.Conflicts {
			if c.Base != (lines.Range{Start: 0, Count: 2}) {
				t.Fatalf("Merge(%v) conflict[%d].Base = %+v, want {Start:0, Count:2}", prof, i, c.Base)
			}
		}
	}

	// 2. Three alphanumeric lines between two sub-conflicts stay separate (2 conflicts)
	// in BOTH profiles because alphanumeric lines are never treated as trivial gaps.
	ours3 := []byte("OURS_A\nalnum1\nalnum2\nalnum3\nOURS_B\n")
	theirs3 := []byte("THEIRS_A\nalnum1\nalnum2\nalnum3\nTHEIRS_B\n")
	for _, prof := range []text.Profile{text.ProfileStandalone, text.ProfileTree} {
		opts := text.DefaultOptions()
		opts.Profile = prof
		res, err := text.Merge(ctx, opts, text.Request{
			Base:   base,
			Ours:   ours3,
			Theirs: theirs3,
			Path:   "alnum3.txt",
		})
		if err != nil {
			t.Fatalf("Merge(%v) 3-alnum-gap failed: %v", prof, err)
		}
		if res.ConflictCount != 2 {
			t.Fatalf("Merge(%v) 3-alnum-gap ConflictCount = %d, want 2\n%s", prof, res.ConflictCount, res.Content)
		}
	}

	// 3. Whitespace-only gap (any length, including > 3 lines) coalesces into 1 conflict
	// in BOTH ProfileTree and ProfileStandalone.
	oursWS := []byte("OURS_A\n\n  \n\t\n \r\nOURS_B\n")
	theirsWS := []byte("THEIRS_A\n\n  \n\t\n \r\nTHEIRS_B\n")
	for _, prof := range []text.Profile{text.ProfileStandalone, text.ProfileTree} {
		opts := text.DefaultOptions()
		opts.Profile = prof
		res, err := text.Merge(ctx, opts, text.Request{
			Base:   base,
			Ours:   oursWS,
			Theirs: theirsWS,
			Path:   "ws4.txt",
		})
		if err != nil {
			t.Fatalf("Merge(%v) ws4 failed: %v", prof, err)
		}
		if res.ConflictCount != 1 {
			t.Fatalf("Merge(%v) ws4 ConflictCount = %d, want 1\n%s", prof, res.ConflictCount, res.Content)
		}
	}

	// 4. Punctuation-only gaps (both 1-line and 4-line, no Unicode letter or digit):
	// ProfileStandalone coalesces into 1 conflict; ProfileTree preserves 2 conflicts.
	for _, tc := range []struct {
		name   string
		ours   []byte
		theirs []byte
	}{
		{
			name:   "punct1",
			ours:   []byte("OURS_A\n}\nOURS_B\n"),
			theirs: []byte("THEIRS_A\n}\nTHEIRS_B\n"),
		},
		{
			name:   "punct4",
			ours:   []byte("OURS_A\n}\n{\n---\n;\nOURS_B\n"),
			theirs: []byte("THEIRS_A\n}\n{\n---\n;\nTHEIRS_B\n"),
		},
	} {
		standaloneOpts := text.DefaultOptions()
		standaloneOpts.Profile = text.ProfileStandalone
		resStandalone, err := text.Merge(ctx, standaloneOpts, text.Request{
			Base:   base,
			Ours:   tc.ours,
			Theirs: tc.theirs,
			Path:   tc.name + ".txt",
		})
		if err != nil {
			t.Fatalf("standalone %s failed: %v", tc.name, err)
		}
		if resStandalone.ConflictCount != 1 {
			t.Fatalf("ProfileStandalone %s ConflictCount = %d, want 1\n%s", tc.name, resStandalone.ConflictCount, resStandalone.Content)
		}

		treeOpts := text.DefaultOptions()
		treeOpts.Profile = text.ProfileTree
		resTree, err := text.Merge(ctx, treeOpts, text.Request{
			Base:   base,
			Ours:   tc.ours,
			Theirs: tc.theirs,
			Path:   tc.name + ".txt",
		})
		if err != nil {
			t.Fatalf("tree %s failed: %v", tc.name, err)
		}
		if resTree.ConflictCount != 2 {
			t.Fatalf("ProfileTree %s ConflictCount = %d, want 2\n%s", tc.name, resTree.ConflictCount, resTree.Content)
		}
	}

	// 5. Non-ASCII Unicode letters and digits are treated as meaningful separators
	// (2 conflicts) in BOTH ProfileStandalone and ProfileTree.
	for _, tc := range []struct {
		name string
		gap  string
	}{
		{name: "unicode_letter", gap: "α\n"},
		{name: "unicode_digit", gap: "٢\n"},
	} {
		for _, prof := range []text.Profile{text.ProfileStandalone, text.ProfileTree} {
			opts := text.DefaultOptions()
			opts.Profile = prof
			res, err := text.Merge(ctx, opts, text.Request{
				Base:   base,
				Ours:   []byte("OURS_A\n" + tc.gap + "OURS_B\n"),
				Theirs: []byte("THEIRS_A\n" + tc.gap + "THEIRS_B\n"),
				Path:   tc.name + ".txt",
			})
			if err != nil {
				t.Fatalf("Merge(%v) %s failed: %v", prof, tc.name, err)
			}
			if res.ConflictCount != 2 {
				t.Fatalf("Merge(%v) %s ConflictCount = %d, want 2\n%s", prof, tc.name, res.ConflictCount, res.Content)
			}
		}
	}

	// 6. Merge-style internal refinement producing 0 edits settles cleanly with ours' spelling:
	// under Patience, "a\n" is duplicated in Ours (so Patience anchors unique "m\n" at
	// Old[0]==New[1]) while "m\n" is duplicated in Theirs (so Patience anchors unique "a\n"
	// at Old[1]==New[0]), producing unequal base extents whose expanded conflict postimages
	// ("a\nm\n") refine to 0 edits.
	eqOpts := text.DefaultOptions()
	eqOpts.Algorithm = lines.Patience()
	resZeroEdits, err := text.Merge(ctx, eqOpts, text.Request{
		Base:   []byte("m\na\ns1\ns2\ns3\ns4\ntail\n"),
		Ours:   []byte("a\nm\ns1\ns2\ns3\ns4\na\n"),
		Theirs: []byte("a\nm\ns1\ns2\ns3\ns4\nm\n"),
		Path:   "refined_eq.txt",
	})
	if err != nil {
		t.Fatalf("refined equal failed: %v", err)
	}
	if resZeroEdits.Clean || resZeroEdits.ConflictCount != 1 {
		t.Fatalf("unexpected clean=%v conflict count=%d", resZeroEdits.Clean, resZeroEdits.ConflictCount)
	}
	// First region ("a\nm\n") MUST be settled as SettlementEqual (no conflict at top of file; only tail conflicts)!
	if len(resZeroEdits.Settlements) != 1 || resZeroEdits.Settlements[0].Kind != text.SettlementEqual {
		t.Fatalf("expected SettlementEqual from 0-edit conflict refinement, got settlements=%+v\ncontent:\n%s",
			resZeroEdits.Settlements, resZeroEdits.Content)
	}

	// 7. Cross-component coalescing across distinct parent conflicts MUST union
	// their Base, Ours, and Theirs ranges across both profiles (whitespace gap)
	// and in ProfileStandalone only (punctuation gap), including multi-hop chains.
	wsSepBase := []byte("b0\n \nb2\n")
	wsSepOurs := []byte("O0\n \nO2\n")
	wsSepTheirs := []byte("T0\n \nT2\n")
	for _, prof := range []text.Profile{text.ProfileStandalone, text.ProfileTree} {
		opts := text.DefaultOptions()
		opts.Profile = prof
		res, err := text.Merge(ctx, opts, text.Request{
			Base:   wsSepBase,
			Ours:   wsSepOurs,
			Theirs: wsSepTheirs,
			Path:   "cross_ws.txt",
		})
		if err != nil {
			t.Fatalf("cross-component ws Merge(%v) failed: %v", prof, err)
		}
		if res.ConflictCount != 1 {
			t.Fatalf("cross-component ws Merge(%v) ConflictCount = %d, want 1\n%s", prof, res.ConflictCount, res.Content)
		}
		wantRange := lines.Range{Start: 0, Count: 3}
		if got := res.Conflicts[0]; got.Base != wantRange || got.Ours != wantRange || got.Theirs != wantRange {
			t.Fatalf("cross-component ws Merge(%v) conflict = %+v, want [0,+3) on all sides", prof, got)
		}
	}

	punctSepBase := []byte("b0\n}\nb2\n")
	punctSepOurs := []byte("O0\n}\nO2\n")
	punctSepTheirs := []byte("T0\n}\nT2\n")
	{
		opts := text.DefaultOptions()
		opts.Profile = text.ProfileStandalone
		res, err := text.Merge(ctx, opts, text.Request{
			Base:   punctSepBase,
			Ours:   punctSepOurs,
			Theirs: punctSepTheirs,
			Path:   "cross_punct.txt",
		})
		if err != nil {
			t.Fatalf("cross-component punct standalone failed: %v", err)
		}
		if res.ConflictCount != 1 {
			t.Fatalf("cross-component punct standalone ConflictCount = %d, want 1", res.ConflictCount)
		}
		wantRange := lines.Range{Start: 0, Count: 3}
		if got := res.Conflicts[0]; got.Base != wantRange || got.Ours != wantRange || got.Theirs != wantRange {
			t.Fatalf("cross-component punct standalone conflict = %+v, want [0,+3) on all sides", got)
		}
	}
	{
		opts := text.DefaultOptions()
		opts.Profile = text.ProfileTree
		res, err := text.Merge(ctx, opts, text.Request{
			Base:   punctSepBase,
			Ours:   punctSepOurs,
			Theirs: punctSepTheirs,
			Path:   "cross_punct.txt",
		})
		if err != nil {
			t.Fatalf("cross-component punct tree failed: %v", err)
		}
		if res.ConflictCount != 2 {
			t.Fatalf("cross-component punct tree ConflictCount = %d, want 2", res.ConflictCount)
		}
		if res.Conflicts[0].Base != (lines.Range{Start: 0, Count: 1}) ||
			res.Conflicts[1].Base != (lines.Range{Start: 2, Count: 1}) {
			t.Fatalf("cross-component punct tree bases = (%+v, %+v), want ([0,+1), [2,+1))",
				res.Conflicts[0].Base, res.Conflicts[1].Base)
		}
	}

	// 8. Three distinct parent conflicts chained across two whitespace-only lines
	// coalesce into a single conflict spanning all 5 lines on every side.
	for _, prof := range []text.Profile{text.ProfileStandalone, text.ProfileTree} {
		opts := text.DefaultOptions()
		opts.Profile = prof
		res, err := text.Merge(ctx, opts, text.Request{
			Base:   []byte("b0\n \nb2\n\t\nb4\n"),
			Ours:   []byte("O0\n \nO2\n\t\nO4\n"),
			Theirs: []byte("T0\n \nT2\n\t\nT4\n"),
			Path:   "chain3_ws.txt",
		})
		if err != nil {
			t.Fatalf("3-conflict ws chain Merge(%v) failed: %v", prof, err)
		}
		if res.ConflictCount != 1 {
			t.Fatalf("3-conflict ws chain Merge(%v) ConflictCount = %d, want 1", prof, res.ConflictCount)
		}
		wantRange := lines.Range{Start: 0, Count: 5}
		if got := res.Conflicts[0]; got.Base != wantRange || got.Ours != wantRange || got.Theirs != wantRange {
			t.Fatalf("3-conflict ws chain Merge(%v) conflict = %+v, want [0,+5) on all sides", prof, got)
		}
	}
}

func TestStyleDiff3AndZDiff3RefinementRules(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-diff3-regions",
		"REQ-merge-content-base-marker",
	)

	ctx := context.Background()

	base := []byte("orig1\norig2\n")
	ours := []byte("common_pre\nOURS_MID\nsame_in_mid_1\nsame_in_mid_2\nsame_in_mid_3\nsame_in_mid_4\nOURS_END\ncommon_suf\n")
	theirs := []byte("common_pre\nTHEIRS_MID\nsame_in_mid_1\nsame_in_mid_2\nsame_in_mid_3\nsame_in_mid_4\nTHEIRS_END\ncommon_suf\n")

	// StyleDiff3: no prefix/suffix trimming and no internal refinement -> 1 conflict spanning [0, +8] on both sides.
	d3Opts := text.DefaultOptions()
	d3Opts.Style = text.StyleDiff3
	resD3, err := text.Merge(ctx, d3Opts, text.Request{
		Base:        base,
		Ours:        ours,
		Theirs:      theirs,
		BaseLabel:   "base",
		OursLabel:   "ours",
		TheirsLabel: "theirs",
		Path:        "d3.txt",
	})
	if err != nil {
		t.Fatalf("StyleDiff3 failed: %v", err)
	}
	if resD3.ConflictCount != 1 {
		t.Fatalf("StyleDiff3 ConflictCount = %d, want 1", resD3.ConflictCount)
	}
	if resD3.Conflicts[0].Ours != (lines.Range{Start: 0, Count: 8}) ||
		resD3.Conflicts[0].Theirs != (lines.Range{Start: 0, Count: 8}) ||
		resD3.Conflicts[0].Base != (lines.Range{Start: 0, Count: 2}) {
		t.Fatalf("StyleDiff3 conflict ranges = %+v", resD3.Conflicts[0])
	}

	// StyleZDiff3: trims common_pre and common_suf, leaves interior common lines untrimmed (1 conflict [1, +6]),
	// AND retains the untrimmed base extent [0, +2]!
	zd3Opts := text.DefaultOptions()
	zd3Opts.Style = text.StyleZDiff3
	resZD3, err := text.Merge(ctx, zd3Opts, text.Request{
		Base:        base,
		Ours:        ours,
		Theirs:      theirs,
		BaseLabel:   "base",
		OursLabel:   "ours",
		TheirsLabel: "theirs",
		Path:        "zd3.txt",
	})
	if err != nil {
		t.Fatalf("StyleZDiff3 failed: %v", err)
	}
	if resZD3.ConflictCount != 1 {
		t.Fatalf("StyleZDiff3 ConflictCount = %d, want 1", resZD3.ConflictCount)
	}
	if resZD3.Conflicts[0].Ours != (lines.Range{Start: 1, Count: 6}) ||
		resZD3.Conflicts[0].Theirs != (lines.Range{Start: 1, Count: 6}) ||
		resZD3.Conflicts[0].Base != (lines.Range{Start: 0, Count: 2}) {
		t.Fatalf("StyleZDiff3 conflict ranges = %+v, want Ours=[1,+6] Theirs=[1,+6] Base=[0,+2]", resZD3.Conflicts[0])
	}
	wantZD3 := "common_pre\n" +
		"<<<<<<< ours\nOURS_MID\nsame_in_mid_1\nsame_in_mid_2\nsame_in_mid_3\nsame_in_mid_4\nOURS_END\n" +
		"||||||| base\norig1\norig2\n" +
		"=======\nTHEIRS_MID\nsame_in_mid_1\nsame_in_mid_2\nsame_in_mid_3\nsame_in_mid_4\nTHEIRS_END\n" +
		">>>>>>> theirs\n" +
		"common_suf\n"
	if string(resZD3.Content) != wantZD3 {
		t.Fatalf("StyleZDiff3 output mismatch:\ngot:\n%s\nwant:\n%s", resZD3.Content, wantZD3)
	}
}
