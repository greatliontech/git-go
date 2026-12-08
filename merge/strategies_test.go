package merge_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/merge"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestBuiltInStrategiesRunStrategiesTieBreakAndCustomSeam(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-strategies",
		"REQ-merge-tree-custom-inputs",
		"REQ-merge-tree-custom-status",
		"REQ-merge-tree-strategy-attempts",
		"REQ-merge-tree-resolve",
		"REQ-merge-tree-resolve-content",
		"REQ-merge-tree-resolve-options",
		"REQ-merge-tree-resolve-result",
		"REQ-merge-tree-ours",
		"REQ-merge-tree-octopus",
		"REQ-merge-tree-octopus-history",
		"REQ-merge-tree-octopus-conflict",
		"REQ-merge-tree-octopus-empty",
	)

	ctx := context.Background()
	s := newMemObjStore(object.SHA1)

	tBase := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"common.txt": regFile("base\n"),
	})
	cBase := mustCommit(ctx, s, tBase, nil, "base\n", 100)

	tOurs := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"common.txt": regFile("base\n"),
		"ours.txt":   regFile("ours\n"),
	})
	cOurs := mustCommit(ctx, s, tOurs, []object.Commit{cBase}, "ours\n", 200)

	tH1 := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"common.txt": regFile("base\n"),
		"h1.txt":     regFile("h1\n"),
	})
	cH1 := mustCommit(ctx, s, tH1, []object.Commit{cBase}, "h1\n", 210)

	tH2 := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"common.txt": regFile("base\n"),
		"h2.txt":     regFile("h2\n"),
	})
	cH2 := mustCommit(ctx, s, tH2, []object.Commit{cBase}, "h2\n", 220)

	// 1. OursStrategy always returns Ours's exact tree cleanly even across multiple conflicting heads!
	tConflict := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"common.txt": regFile("conflict\n"),
		"ours.txt":   regFile("clash\n"),
	})
	cConflict := mustCommit(ctx, s, tConflict, []object.Commit{cBase}, "conflict\n", 230)

	oursRes, attempts, err := merge.RunStrategies(ctx, s, []merge.Strategy{merge.OursStrategy()}, merge.StrategyRequest{
		Ours:  cOurs,
		Heads: []object.Commit{cH1, cConflict},
	})
	if err != nil || oursRes.Status != merge.StrategyClean || oursRes.TreeID() != tOurs.ID() || len(attempts) != 1 {
		t.Fatalf("OursStrategy = (%+v, %+v, %v)", oursRes, attempts, err)
	}

	// 2. Octopus: empty heads returns ours tree; accumulating virtual-commit history updates merge bases across steps;
	// conflicted head stops early and reports UnattemptedHeads.
	octEmpty, err := merge.Octopus(ctx, s, cOurs, nil, merge.DefaultCommitMergeOptions())
	if err != nil || octEmpty.TreeID() != tOurs.ID() {
		t.Fatalf("Octopus(empty) = (%+v, %v)", octEmpty, err)
	}

	// Build cH3 branching off cH1 (NOT cBase!): after step 1 merges cH1 into acc (virtual commit with parents cOurs, cH1),
	// step 2's merge base between acc and cH3 MUST be cH1 (REQ-merge-tree-octopus-history)!
	tH3 := mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"common.txt": regFile("base\n"),
		"h1.txt":     regFile("h1-updated-in-h3\n"),
	})
	cH3 := mustCommit(ctx, s, tH3, []object.Commit{cH1}, "h3 on h1\n", 225)

	octClean, err := merge.Octopus(ctx, s, cOurs, []object.Commit{cH1, cH3}, merge.DefaultCommitMergeOptions())
	if err != nil || !octClean.Clean() || len(octClean.UnattemptedHeads) != 0 || len(octClean.Steps) != 2 {
		t.Fatalf("Octopus(accumulating history) = (%+v, %v)", octClean, err)
	}
	if len(octClean.Steps[1].Result.Bases) != 1 || octClean.Steps[1].Result.Bases[0].ID() != cH1.ID() {
		t.Fatalf("Octopus step 2 base = %+v, want [cH1=%s]", octClean.Steps[1].Result.Bases, cH1.ID())
	}
	flatOct, _ := readTreeFlat(ctx, octClean.Tree)
	if flatOct["ours.txt"].content != "ours\n" || flatOct["h1.txt"].content != "h1-updated-in-h3\n" {
		t.Fatalf("Octopus flat tree = %+v", flatOct)
	}

	// Conflicted first head stops before cH2!
	tOursMod := mustTreeFromFiles(ctx, s, map[string]fileSpec{"common.txt": regFile("ours-mod\n")})
	cOursMod := mustCommit(ctx, s, tOursMod, []object.Commit{cBase}, "ours-mod\n", 240)
	octStop, err := merge.Octopus(ctx, s, cOursMod, []object.Commit{cConflict, cH2}, merge.DefaultCommitMergeOptions())
	if err != nil || octStop.Clean() || len(octStop.Steps) != 1 || len(octStop.UnattemptedHeads) != 1 || octStop.UnattemptedHeads[0].ID() != cH2.ID() {
		t.Fatalf("Octopus(stop at conflict) = (%+v, %v)", octStop, err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	for _, badOctOpts := range []merge.CommitMergeOptions{
		{StrategyOverrides: merge.TreeStrategyOverrides{Renames: merge.RenameOverrideThreshold, RenameScore: 999999}},
		{StrategyOverrides: merge.TreeStrategyOverrides{Subtree: merge.SubtreeOverridePrefix, SubtreePrefix: "../escape"}},
	} {
		if _, err := merge.Octopus(ctx, s, cOurs, nil, badOctOpts); !errors.Is(err, merge.ErrInvalidMergeOptions) {
			t.Fatalf("Octopus(empty heads, invalid StrategyOverrides) = %v, want ErrInvalidMergeOptions", err)
		}
		if _, err := merge.Octopus(canceledCtx, s, cOurs, []object.Commit{cH1}, badOctOpts); !errors.Is(err, merge.ErrInvalidMergeOptions) {
			t.Fatalf("Octopus(canceledCtx, invalid StrategyOverrides) = %v, want ErrInvalidMergeOptions", err)
		}
	}

	// ParseTreeStrategyOverrides + FormatTokens round-trip (including sub-1% RenameScore clamping).
	subPctTokens := (merge.TreeStrategyOverrides{
		Renames:     merge.RenameOverrideThreshold,
		RenameScore: 300,
		Favor:       mergetext.FavorOurs,
	}).FormatTokens()
	parsedSubPct, err := merge.ParseTreeStrategyOverrides(merge.StrategyNameOrt, merge.TreeStrategyOverrides{}, subPctTokens)
	if err != nil || parsedSubPct.Renames != merge.RenameOverrideThreshold || parsedSubPct.RenameScore != 600 || parsedSubPct.Favor != mergetext.FavorOurs {
		t.Fatalf("ParseTreeStrategyOverrides(%v) = (%+v, %v), want 1%% threshold + FavorOurs", subPctTokens, parsedSubPct, err)
	}

	// 3. ResolveStrategy:
	// - refuses typed StrategyOverrides on single-strategy run,
	//   and declines them with StrategyNotHandled in a multi-strategy list!
	// - accepts repository-configured TreeOptions (e.g. Myers algorithm, Renormalize, DirectoryRenamesTrue) when StrategyOverrides.IsZero()!
	// - declines/refuses 0 bases (unrelated roots) and != 1 remote heads!
	// - keeps differing add/add conflicted even when text would merge cleanly!
	// - retains ours when unresolved without merged content (e.g. symlink conflict with MaterializeConflicts=true)!
	// - cleanly resolves a newly added file "d" when the other side's directory "d/old.txt" was deleted by aggressive resolution!
	for _, badReq := range []merge.StrategyRequest{
		{Ours: cOurs, Heads: []object.Commit{cH1}, Options: merge.CommitMergeOptions{StrategyOverrides: merge.TreeStrategyOverrides{Algorithm: lines.Patience()}}},
		{Ours: cOurs, Heads: []object.Commit{cH1}, Options: merge.CommitMergeOptions{StrategyOverrides: merge.TreeStrategyOverrides{Favor: mergetext.FavorOurs}}},
		{Ours: cOurs, Heads: []object.Commit{cH1}, Options: merge.CommitMergeOptions{StrategyOverrides: merge.TreeStrategyOverrides{Whitespace: lines.IgnoreAllSpace}}},
		{Ours: cOurs, Heads: []object.Commit{cH1}, Options: merge.CommitMergeOptions{StrategyOverrides: merge.TreeStrategyOverrides{Subtree: merge.SubtreeOverridePrefix, SubtreePrefix: "sub"}}},
		{Ours: cOurs, Heads: []object.Commit{cH1}, Options: merge.CommitMergeOptions{StrategyOverrides: merge.TreeStrategyOverrides{Renormalize: merge.RenormalizeOverrideEnable}}},
		{Ours: cOurs, Heads: []object.Commit{cH1, cH2}},
	} {
		if _, _, err := merge.RunStrategies(ctx, s, []merge.Strategy{merge.ResolveStrategy()}, badReq); !errors.Is(err, merge.ErrInvalidMergeOptions) {
			t.Fatalf("single ResolveStrategy on invalid request = %v, want ErrInvalidMergeOptions", err)
		}
	}

	// Unrelated root (0 bases): single ResolveStrategy fails with ErrInvalidMergeOptions; multi-strategy falls back to OrtStrategy!
	cOrphan := mustCommit(ctx, s, mustTreeFromFiles(ctx, s, map[string]fileSpec{"orphan.txt": regFile("o\n")}), nil, "orphan\n", 250)
	if _, _, err := merge.RunStrategies(ctx, s, []merge.Strategy{merge.ResolveStrategy()}, merge.StrategyRequest{
		Ours:  cOurs,
		Heads: []object.Commit{cOrphan},
	}); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("single ResolveStrategy on unrelated root = %v, want ErrInvalidMergeOptions", err)
	}
	fbUnrel, fbUnrelAttempts, err := merge.RunStrategies(ctx, s, []merge.Strategy{
		merge.ResolveStrategy(),
		merge.OrtStrategy(merge.StrategyNameOrt),
	}, merge.StrategyRequest{
		Ours:  cOurs,
		Heads: []object.Commit{cOrphan},
	})
	if err != nil || fbUnrel.Status != merge.StrategyClean || len(fbUnrelAttempts) != 2 || fbUnrelAttempts[0].Status != merge.StrategyNotHandled {
		t.Fatalf("unrelated multi-strategy fallback = (%+v, %+v, %v)", fbUnrel, fbUnrelAttempts, err)
	}

	// ResolveStrategy succeeds directly AND as first entry in a multi-strategy list when Options == DefaultCommitMergeOptions()
	// OR when repository-level TreeOptions (Myers, Renormalize, DirectoryRenamesTrue) are set without StrategyOverrides!
	repoCfgOpts := merge.DefaultCommitMergeOptions()
	repoCfgOpts.Tree.Content.Algorithm = lines.Myers()
	repoCfgOpts.Tree.Renormalize = true
	repoCfgOpts.Tree.DirectoryRenames = merge.DirectoryRenamesTrue
	for _, okOpts := range []merge.CommitMergeOptions{merge.DefaultCommitMergeOptions(), repoCfgOpts} {
		defSolveRes, defSolveAttempts, err := merge.RunStrategies(ctx, s, []merge.Strategy{
			merge.ResolveStrategy(),
			merge.OrtStrategy(merge.StrategyNameOrt),
		}, merge.StrategyRequest{
			Ours:    cOurs,
			Heads:   []object.Commit{cH1},
			Options: okOpts,
		})
		if err != nil || defSolveRes.Status != merge.StrategyClean || len(defSolveAttempts) != 1 || defSolveAttempts[0].Name != merge.StrategyNameResolve {
			t.Fatalf("ResolveStrategy without StrategyOverrides = (%+v, %+v, %v), want clean on 1st attempt", defSolveRes, defSolveAttempts, err)
		}
	}

	// Multi-strategy fallback on typed StrategyOverrides (`FavorOurs`, `RenameOverrideDisable`, and `Algorithm: Patience`):
	// ResolveStrategy declines -> OrtStrategy succeeds!
	ortFavorOpts := merge.DefaultCommitMergeOptions()
	ortFavorOpts.StrategyOverrides.Favor = mergetext.FavorOurs
	fbRes, fbAttempts, err := merge.RunStrategies(ctx, s, []merge.Strategy{
		merge.ResolveStrategy(),
		merge.OrtStrategy(merge.StrategyNameOrt),
	}, merge.StrategyRequest{
		Ours:    cOursMod,
		Heads:   []object.Commit{cConflict},
		Options: ortFavorOpts,
	})
	if err != nil || fbRes.Status != merge.StrategyClean || len(fbAttempts) != 2 || fbAttempts[0].Status != merge.StrategyNotHandled {
		t.Fatalf("typed StrategyOverrides FavorOurs fallback = (%+v, %+v, %v)", fbRes, fbAttempts, err)
	}
	noRenamesOpts := merge.DefaultCommitMergeOptions()
	noRenamesOpts.StrategyOverrides.Renames = merge.RenameOverrideDisable
	fbZeroSim, fbZeroSimAttempts, err := merge.RunStrategies(ctx, s, []merge.Strategy{
		merge.ResolveStrategy(),
		merge.OrtStrategy(merge.StrategyNameOrt),
	}, merge.StrategyRequest{
		Ours:    cOurs,
		Heads:   []object.Commit{cH1},
		Options: noRenamesOpts,
	})
	if err != nil || fbZeroSim.Status != merge.StrategyClean || len(fbZeroSimAttempts) != 2 || fbZeroSimAttempts[0].Status != merge.StrategyNotHandled {
		t.Fatalf("RenameOverrideDisable fallback = (%+v, %+v, %v)", fbZeroSim, fbZeroSimAttempts, err)
	}
	fbPatience, fbPatienceAttempts, err := merge.RunStrategies(ctx, s, []merge.Strategy{
		merge.ResolveStrategy(),
		merge.OrtStrategy(merge.StrategyNameOrt),
	}, merge.StrategyRequest{
		Ours:  cOurs,
		Heads: []object.Commit{cH1},
		Options: merge.CommitMergeOptions{
			StrategyOverrides: merge.TreeStrategyOverrides{
				Algorithm: lines.Patience(),
			},
		},
	})
	if err != nil || fbPatience.Status != merge.StrategyClean || len(fbPatienceAttempts) != 2 || fbPatienceAttempts[0].Status != merge.StrategyNotHandled {
		t.Fatalf("StrategyOverrides{Algorithm: Patience} fallback = (%+v, %+v, %v)", fbPatience, fbPatienceAttempts, err)
	}

	// Aggressive directory deletion + file addition at "d": base has "d/old.txt", ours deletes "d/old.txt" and adds file "d",
	// theirs leaves "d/old.txt" unchanged -> ResolveStrategy deletes "d/old.txt" and stages "d" cleanly!
	dfBase := mustCommit(ctx, s, mustTreeFromFiles(ctx, s, map[string]fileSpec{"d/old.txt": regFile("v1\n")}), nil, "df-base\n", 300)
	dfOurs := mustCommit(ctx, s, mustTreeFromFiles(ctx, s, map[string]fileSpec{"d": regFile("file-d\n")}), []object.Commit{dfBase}, "df-ours\n", 310)
	dfTheirs := mustCommit(ctx, s, mustTreeFromFiles(ctx, s, map[string]fileSpec{"d/old.txt": regFile("v1\n"), "other.txt": regFile("x\n")}), []object.Commit{dfBase}, "df-theirs\n", 320)
	resDFClean, _, err := merge.RunStrategies(ctx, s, []merge.Strategy{merge.ResolveStrategy()}, merge.StrategyRequest{
		Ours:  dfOurs,
		Heads: []object.Commit{dfTheirs},
	})
	if err != nil || resDFClean.Status != merge.StrategyClean {
		t.Fatalf("ResolveStrategy aggressive dir deletion + file addition = (status=%v, conflicts=%+v, err=%v), want clean",
			resDFClean.Status, resDFClean.Conflicts, err)
	}
	flatDFClean, _ := readTreeFlat(ctx, resDFClean.Tree)
	if flatDFClean["d"].content != "file-d\n" || flatDFClean["other.txt"].content != "x\n" {
		t.Fatalf("ResolveStrategy flatDFClean = %+v", flatDFClean)
	}

	// Differing add/add + unresolved symlink in ResolveStrategy: add/add stays conflicted, symlink retains ours when materialized!
	aaOurs := mustCommit(ctx, s, mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"common.txt": regFile("base\n"),
		"added.txt":  regFile("left\n"),
		"sym":        {mode: object.ModeSymlink, content: "ours-target"},
	}), []object.Commit{cBase}, "aa-ours\n", 330)
	aaTheirs := mustCommit(ctx, s, mustTreeFromFiles(ctx, s, map[string]fileSpec{
		"common.txt": regFile("base\n"),
		"added.txt":  regFile("right\n"),
		"sym":        {mode: object.ModeSymlink, content: "theirs-target"},
	}), []object.Commit{cBase}, "aa-theirs\n", 340)
	matOpts := merge.CommitMergeOptions{}
	matOpts.Tree.MaterializeConflicts = true
	resAAConf, _, err := merge.RunStrategies(ctx, s, []merge.Strategy{merge.ResolveStrategy()}, merge.StrategyRequest{
		Ours:    aaOurs,
		Heads:   []object.Commit{aaTheirs},
		Options: matOpts,
	})
	if err != nil || resAAConf.Status != merge.StrategyConflicted || len(resAAConf.Conflicts) != 2 {
		t.Fatalf("ResolveStrategy add/add + symlink = (%+v, %v)", resAAConf, err)
	}
	flatAAConf, _ := readTreeFlat(ctx, resAAConf.Tree)
	if flatAAConf["sym"].content != "ours-target" {
		t.Fatalf("ResolveStrategy unresolved symlink = %q, want ours-target", flatAAConf["sym"].content)
	}

	// Multi-base ResolveStrategy: two bases where ours matches base1 and theirs modified -> resolves to theirs!
	mbRoot := mustCommit(ctx, s, mustTreeFromFiles(ctx, s, map[string]fileSpec{"m.txt": regFile("0\n")}), nil, "r\n", 400)
	mb1 := mustCommit(ctx, s, mustTreeFromFiles(ctx, s, map[string]fileSpec{"m.txt": regFile("b1\n")}), []object.Commit{mbRoot}, "b1\n", 410)
	mb2 := mustCommit(ctx, s, mustTreeFromFiles(ctx, s, map[string]fileSpec{"m.txt": regFile("b2\n")}), []object.Commit{mbRoot}, "b2\n", 420)
	mbOurs := mustCommit(ctx, s, mustTreeFromFiles(ctx, s, map[string]fileSpec{"m.txt": regFile("b1\n")}), []object.Commit{mb1, mb2}, "mb-ours\n", 430)
	mbTheirs := mustCommit(ctx, s, mustTreeFromFiles(ctx, s, map[string]fileSpec{"m.txt": regFile("new-theirs\n")}), []object.Commit{mb1, mb2}, "mb-theirs\n", 440)
	resMB, _, err := merge.RunStrategies(ctx, s, []merge.Strategy{merge.ResolveStrategy()}, merge.StrategyRequest{
		Ours:  mbOurs,
		Heads: []object.Commit{mbTheirs},
	})
	if err != nil || resMB.Status != merge.StrategyClean || len(resMB.Bases) != 2 {
		t.Fatalf("multi-base ResolveStrategy = (%+v, %v)", resMB, err)
	}
	flatMB, _ := readTreeFlat(ctx, resMB.Tree)
	if flatMB["m.txt"].content != "new-theirs\n" {
		t.Fatalf("multi-base ResolveStrategy m.txt = %q, want new-theirs", flatMB["m.txt"].content)
	}

	// 4. Tie-breaking across multiple conflicted strategies: equal conflict count AND equal diff count
	// against refTree (tOurs) selects LATER strategy (`score <= bestScore`).
	stratA := merge.NamedStrategy("custom-a", func(_ context.Context, _ object.Reader, _ merge.StrategyRequest) (merge.StrategyResult, error) {
		return merge.StrategyResult{
			Status: merge.StrategyConflicted,
			CommitMergeResult: merge.CommitMergeResult{
				TreeResult: merge.TreeResult{
					Tree: tH1,
					Conflicts: []merge.Conflict{{
						Path: "common.txt",
						Kind: merge.ConflictBothModified,
						Ours: &merge.StageEntry{Path: "common.txt", Mode: object.ModeRegular, ID: sampleID(object.SHA1, 0x11)},
					}},
				},
			},
		}, nil
	})
	stratB := merge.NamedStrategy("custom-b", func(_ context.Context, _ object.Reader, _ merge.StrategyRequest) (merge.StrategyResult, error) {
		return merge.StrategyResult{
			Status: merge.StrategyConflicted,
			CommitMergeResult: merge.CommitMergeResult{
				TreeResult: merge.TreeResult{
					Tree: tH2,
					Conflicts: []merge.Conflict{{
						Path: "common.txt",
						Kind: merge.ConflictBothModified,
						Ours: &merge.StageEntry{Path: "common.txt", Mode: object.ModeRegular, ID: sampleID(object.SHA1, 0x22)},
					}},
				},
			},
		}, nil
	})
	tieRes, tieAttempts, err := merge.RunStrategies(ctx, s, []merge.Strategy{stratA, stratB}, merge.StrategyRequest{
		Ours:  cOurs,
		Heads: []object.Commit{cConflict},
	})
	if err != nil || len(tieAttempts) != 2 || tieRes.TreeID() != tH2.ID() {
		t.Fatalf("RunStrategies tie-break picked %s (err=%v), want stratB %s", tieRes.TreeID(), err, tH2.ID())
	}

	// 5. Seam validation on custom Strategy results -> ErrInvalidSeamAnswer; all strategies declining -> ErrMergeStrategyFailed.
	s256 := newMemObjStore(object.SHA256)
	t256 := mustTreeFromFiles(ctx, s256, map[string]fileSpec{"x.txt": regFile("x\n")})
	for _, badRes := range []merge.StrategyResult{
		{Status: merge.StrategyClean}, // nil Tree
		{Status: merge.StrategyClean, CommitMergeResult: merge.CommitMergeResult{TreeResult: merge.TreeResult{Tree: t256}}}, // format mismatch
		{Status: merge.StrategyClean, CommitMergeResult: merge.CommitMergeResult{TreeResult: merge.TreeResult{
			Tree:    tOurs,
			Notices: []merge.Notice{{Type: merge.NoticeConflictDirRenameUnclearSplit, Paths: []string{"d"}}},
		}}}, // StrategyClean but !Clean()
		{Status: merge.StrategyConflicted, CommitMergeResult: merge.CommitMergeResult{TreeResult: merge.TreeResult{Tree: tOurs}}}, // StrategyConflicted with 0 conflicts
		{Status: merge.StrategyConflicted, CommitMergeResult: merge.CommitMergeResult{TreeResult: merge.TreeResult{
			Tree: tOurs,
			Conflicts: []merge.Conflict{{
				Path: "a.txt",
				Kind: merge.ConflictBothModified,
				Ours: &merge.StageEntry{Path: "a.txt", Mode: object.ModeDir, ID: sampleID(object.SHA1, 0x11)},
			}},
		}}}, // ModeDir on StageEntry
	} {
		captured := badRes
		badStrat := merge.NamedStrategy("bad", func(_ context.Context, _ object.Reader, _ merge.StrategyRequest) (merge.StrategyResult, error) {
			return captured, nil
		})
		if _, _, err := merge.RunStrategies(ctx, s, []merge.Strategy{badStrat}, merge.StrategyRequest{Ours: cOurs, Heads: []object.Commit{cH1}}); !errors.Is(err, merge.ErrInvalidSeamAnswer) {
			t.Fatalf("malformed custom strategy result (%+v) = %v, want ErrInvalidSeamAnswer", captured, err)
		}
	}
	declineStrat := merge.NamedStrategy("decline", func(_ context.Context, _ object.Reader, _ merge.StrategyRequest) (merge.StrategyResult, error) {
		return merge.StrategyResult{Status: merge.StrategyNotHandled, Diagnostic: "no thanks"}, nil
	})
	if _, _, err := merge.RunStrategies(ctx, s, []merge.Strategy{declineStrat}, merge.StrategyRequest{Ours: cOurs, Heads: []object.Commit{cH1}}); !errors.Is(err, merge.ErrMergeStrategyFailed) {
		t.Fatalf("all strategies declined = %v, want ErrMergeStrategyFailed", err)
	}

	// 6. ResolveStrategy accepts base TreeOptions (Drivers, Selector, DetectRenames=false) when
	// StrategyOverrides.IsZero(), and declines/fails when StrategyOverrides (such as RenameOverrideDisable) is active!
	baseRepoOpts := merge.DefaultCommitMergeOptions()
	baseRepoOpts.Tree.DetectRenames = false
	baseRepoOpts.Tree.SimilarityMinimum = 0
	drvSet, err := mergetext.DefaultDriverSet()
	if err != nil {
		t.Fatalf("DefaultDriverSet: %v", err)
	}
	baseRepoOpts.Tree.Content.Drivers = drvSet
	resCleanBase, _, err := merge.RunStrategies(ctx, s, []merge.Strategy{merge.ResolveStrategy()}, merge.StrategyRequest{
		Ours:    cOurs,
		Heads:   []object.Commit{cH1},
		Options: baseRepoOpts,
	})
	if err != nil || resCleanBase.Status != merge.StrategyClean {
		t.Fatalf("ResolveStrategy with base repo TreeOptions = (%+v, %v), want StrategyClean", resCleanBase, err)
	}

	withNoRenamesOverride := baseRepoOpts
	withNoRenamesOverride.StrategyOverrides = merge.TreeStrategyOverrides{
		Renames: merge.RenameOverrideDisable,
	}
	if _, _, err := merge.RunStrategies(ctx, s, []merge.Strategy{merge.ResolveStrategy()}, merge.StrategyRequest{
		Ours:    cOurs,
		Heads:   []object.Commit{cH1},
		Options: withNoRenamesOverride,
	}); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("sole ResolveStrategy with RenameOverrideDisable = %v, want ErrInvalidMergeOptions", err)
	}
	resFallback, fbAttempts, err := merge.RunStrategies(ctx, s, []merge.Strategy{merge.ResolveStrategy(), merge.OrtStrategy()}, merge.StrategyRequest{
		Ours:    cOurs,
		Heads:   []object.Commit{cH1},
		Options: withNoRenamesOverride,
	})
	if err != nil || len(fbAttempts) != 2 || fbAttempts[0].Status != merge.StrategyNotHandled || resFallback.Status != merge.StrategyClean {
		t.Fatalf("Resolve->Ort fallback on RenameOverrideDisable = (%+v, attempts=%+v, err=%v)", resFallback, fbAttempts, err)
	}
}
