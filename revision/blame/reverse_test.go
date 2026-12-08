package blame_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestReverseBlameLinearBoundariesAndSince(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-reverse",
		"REQ-blame-since",
		"REQ-blame-boundaries",
		"REQ-blame-coordinates",
		"REQ-blame-revision-list",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	t1 := mustBuildTree(t, store, map[string]fileSpec{
		"doc.txt": regularFile("survives\nchanges_at_c2\nchanges_at_c3\n"),
	}, nil)
	c1 := mustCommit(t, store, t1, nil, 1000, "c1\n")

	t2 := mustBuildTree(t, store, map[string]fileSpec{
		"doc.txt": regularFile("survives\nupdated_c2\nchanges_at_c3\n"),
	}, nil)
	c2 := mustCommit(t, store, t2, []object.Commit{c1}, 2000, "c2\n")

	t3 := mustBuildTree(t, store, map[string]fileSpec{
		"doc.txt": regularFile("survives\nupdated_c2\nupdated_c3\n"),
	}, nil)
	c3 := mustCommit(t, store, t3, []object.Commit{c2}, 3000, "c3\n")

	t4 := mustBuildTree(t, store, map[string]fileSpec{
		"doc.txt": regularFile("survives\nupdated_c2\nupdated_c3\n"),
	}, nil)
	c4 := mustCommit(t, store, t4, []object.Commit{c3}, 4000, "c4\n")

	res, err := blame.Blame(ctx, store, blame.Request{
		Start:      c1,
		ReverseEnd: c4,
		Path:       "doc.txt",
		Options:    blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(reverse) failed: %v", err)
	}
	if len(res.Ranges) != 3 {
		t.Fatalf("got %d ranges (%+v), want 3", len(res.Ranges), res.Ranges)
	}

	// Line 0 survives all the way through ReverseEnd (c4): ReverseEnd is NOT a boundary.
	if r := res.Ranges[0]; r.CommitID != c4.ID() || r.IsBoundary() || r.Boundary != blame.BoundaryNone || r.Root || r.OrigStart != 0 || r.FinalStart != 0 || r.LineCount != 1 {
		t.Fatalf("range[0] = %+v", r)
	}
	// Line 1 changed immediately in c2 -> last survived in Start (c1: excluded boundary + parentless root).
	if r := res.Ranges[1]; r.CommitID != c1.ID() || !r.IsBoundary() || r.Boundary != blame.BoundaryExcluded || !r.Root || r.OrigStart != 1 || r.FinalStart != 1 || r.LineCount != 1 {
		t.Fatalf("range[1] = %+v", r)
	}
	// Line 2 survived into c2 and changed in c3 -> last survived in c2.
	if r := res.Ranges[2]; r.CommitID != c2.ID() || r.IsBoundary() || r.Boundary != blame.BoundaryNone || r.Root || r.OrigStart != 2 || r.FinalStart != 2 || r.LineCount != 1 {
		t.Fatalf("range[2] = %+v", r)
	}

	// Reverse blame starting at non-root Start (c2..c4) marks Start (c2) as BoundaryExcluded with Root=false.
	resNonRootStart, err := blame.Blame(ctx, store, blame.Request{
		Start:      c2,
		ReverseEnd: c4,
		Path:       "doc.txt",
		Options:    blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(reverse c2..c4) failed: %v", err)
	}
	if len(resNonRootStart.Ranges) != 2 ||
		resNonRootStart.Ranges[0].CommitID != c4.ID() || resNonRootStart.Ranges[0].IsBoundary() ||
		resNonRootStart.Ranges[1].CommitID != c2.ID() || resNonRootStart.Ranges[1].Boundary != blame.BoundaryExcluded || resNonRootStart.Ranges[1].Root {
		t.Fatalf("unexpected c2..c4 reverse ranges: %+v", resNonRootStart.Ranges)
	}

	// Start == ReverseEnd:
	// - FirstParent=false settles immediately at Start with BoundaryExcluded.
	// - FirstParent=true fails upfront (even ahead of canceled ctx) with ErrInvalidOptions.
	resSameEnd, err := blame.Blame(ctx, store, blame.Request{
		Start:      c3,
		ReverseEnd: c3,
		Path:       "doc.txt",
		Options:    blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(reverse c3..c3, FirstParent=false) failed: %v", err)
	}
	if len(resSameEnd.Ranges) != 1 || resSameEnd.Ranges[0].CommitID != c3.ID() ||
		resSameEnd.Ranges[0].Boundary != blame.BoundaryExcluded || resSameEnd.Ranges[0].Root || resSameEnd.Ranges[0].LineCount != 3 {
		t.Fatalf("unexpected c3..c3 reverse ranges: %+v", resSameEnd.Ranges)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	fpSameOpts := blame.DefaultOptions()
	fpSameOpts.FirstParent = true
	var invOpt *blame.InvalidOptionsError
	if _, err := blame.Open(canceledCtx, store, blame.Request{
		Start:      c3,
		ReverseEnd: c3,
		Path:       "doc.txt",
		Options:    fpSameOpts,
	}); !errors.As(err, &invOpt) || invOpt.Option != "ReverseEnd" {
		t.Fatalf("expected InvalidOptionsError(ReverseEnd) for FirstParent Start==ReverseEnd, got %v", err)
	}

	// Since cutoff in reverse blame (REQ-blame-since):
	// 1) FirstParent=false with Since=2500 prunes c2 (2000 < 2500) from child discovery,
	//    leaving Start (c1) with no discovered children so all lines settle at c1 (BoundaryExcluded).
	sinceOpts := blame.DefaultOptions()
	sinceOpts.Since = opt.Of(int64(2500))
	resSinceAll, err := blame.Blame(ctx, store, blame.Request{
		Start:      c1,
		ReverseEnd: c4,
		Path:       "doc.txt",
		Options:    sinceOpts,
	})
	if err != nil {
		t.Fatalf("Blame(reverse Since=2500, FirstParent=false) failed: %v", err)
	}
	if len(resSinceAll.Ranges) != 1 || resSinceAll.Ranges[0].CommitID != c1.ID() ||
		resSinceAll.Ranges[0].Boundary != blame.BoundaryExcluded || resSinceAll.Ranges[0].LineCount != 3 {
		t.Fatalf("unexpected reverse Since=2500 (FirstParent=false) ranges: %+v", resSinceAll.Ranges)
	}

	// 2) FirstParent=true with Since=2500 retains the full first-parent child chain
	//    (c1 -> c2 -> c3 -> c4) while marking c2 (time 2000 < 2500) as BoundarySince!
	sinceFPOpts := sinceOpts
	sinceFPOpts.FirstParent = true
	resSinceFP, err := blame.Blame(ctx, store, blame.Request{
		Start:      c1,
		ReverseEnd: c4,
		Path:       "doc.txt",
		Options:    sinceFPOpts,
	})
	if err != nil {
		t.Fatalf("Blame(reverse Since=2500, FirstParent=true) failed: %v", err)
	}
	if len(resSinceFP.Ranges) != 3 {
		t.Fatalf("got %d ranges (%+v), want 3", len(resSinceFP.Ranges), resSinceFP.Ranges)
	}
	if r := resSinceFP.Ranges[0]; r.CommitID != c4.ID() || r.Boundary != blame.BoundaryNone {
		t.Fatalf("sinceFP range[0] = %+v", r)
	}
	if r := resSinceFP.Ranges[1]; r.CommitID != c1.ID() || r.Boundary != blame.BoundaryExcluded {
		t.Fatalf("sinceFP range[1] = %+v", r)
	}
	if r := resSinceFP.Ranges[2]; r.CommitID != c2.ID() || !r.IsBoundary() || r.Boundary != blame.BoundarySince {
		t.Fatalf("sinceFP range[2] = %+v, want c2 with BoundarySince", r)
	}

	// 3) Non-monotonic committer timestamps (s1@1000 <- s2@3000 <- s3@2000 <- s4@4000) with Since=2500:
	//    - FirstParent=false: PruneMinTime prunes s3 (2000 < 2500) AND its ancestor s2 (despite 3000 >= 2500),
	//      so s1 has no children and settles at s1 (BoundaryExcluded).
	//    - FirstParent=true: cut at s3 (2000 < 2500) propagates down the chain to s2 (3000 >= 2500),
	//      so a line surviving into s2 and changing in s3 is marked BoundarySince!
	ts1 := mustBuildTree(t, store, map[string]fileSpec{"skew.txt": regularFile("stays_until_s2\n")}, nil)
	cs1 := mustCommit(t, store, ts1, nil, 1000, "s1\n")
	ts2 := mustBuildTree(t, store, map[string]fileSpec{"skew.txt": regularFile("stays_until_s2\n")}, nil)
	cs2 := mustCommit(t, store, ts2, []object.Commit{cs1}, 3000, "s2\n")
	ts3 := mustBuildTree(t, store, map[string]fileSpec{"skew.txt": regularFile("changed_at_s3\n")}, nil)
	cs3 := mustCommit(t, store, ts3, []object.Commit{cs2}, 2000, "s3\n")
	ts4 := mustBuildTree(t, store, map[string]fileSpec{"skew.txt": regularFile("changed_at_s3\n")}, nil)
	cs4 := mustCommit(t, store, ts4, []object.Commit{cs3}, 4000, "s4\n")

	resSkewAll, err := blame.Blame(ctx, store, blame.Request{
		Start:      cs1,
		ReverseEnd: cs4,
		Path:       "skew.txt",
		Options:    sinceOpts,
	})
	if err != nil {
		t.Fatalf("Blame(reverse skew, FirstParent=false) failed: %v", err)
	}
	if len(resSkewAll.Ranges) != 1 || resSkewAll.Ranges[0].CommitID != cs1.ID() || resSkewAll.Ranges[0].Boundary != blame.BoundaryExcluded {
		t.Fatalf("expected PruneMinTime to prune cs2 behind cs3, got %+v", resSkewAll.Ranges)
	}

	resSkewFP, err := blame.Blame(ctx, store, blame.Request{
		Start:      cs1,
		ReverseEnd: cs4,
		Path:       "skew.txt",
		Options:    sinceFPOpts,
	})
	if err != nil {
		t.Fatalf("Blame(reverse skew, FirstParent=true) failed: %v", err)
	}
	if len(resSkewFP.Ranges) != 1 || resSkewFP.Ranges[0].CommitID != cs2.ID() || resSkewFP.Ranges[0].Boundary != blame.BoundarySince {
		t.Fatalf("expected sinceCutSet propagation onto cs2, got %+v", resSkewFP.Ranges)
	}

	// ParentOverrides in reverse blame (both FirstParent=false and FirstParent=true):
	// Override c4's parent directly to c1 (skipping c2 and c3).
	ovStore := shallow.WithParentOverrides(store, map[object.ID][]object.ID{
		c4.ID(): {c1.ID()},
	})
	for _, fp := range []bool{false, true} {
		ovOpts := blame.DefaultOptions()
		ovOpts.FirstParent = fp
		resOv, oErr := blame.Blame(ctx, ovStore, blame.Request{
			Start:      c1,
			ReverseEnd: c4,
			Path:       "doc.txt",
			Options:    ovOpts,
		})
		if oErr != nil {
			t.Fatalf("Blame(reverse ParentOverrides, fp=%v) failed: %v", fp, oErr)
		}
		if len(resOv.Ranges) != 2 ||
			resOv.Ranges[0].CommitID != c4.ID() || resOv.Ranges[0].LineCount != 1 ||
			resOv.Ranges[1].CommitID != c1.ID() || resOv.Ranges[1].LineCount != 2 || resOv.Ranges[1].Boundary != blame.BoundaryExcluded {
			t.Fatalf("unexpected reverse ParentOverrides (fp=%v) ranges: %+v", fp, resOv.Ranges)
		}
	}
}

func TestReverseBlameTopicBranchesFirstParentAndChildOrder(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-reverse",
		"REQ-blame-first-parent",
		"REQ-blame-options",
		"REQ-blame-precedence",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// DAG:
	//        +---C1
	//       /      \
	// A0--A1--*A2--*A3
	//   \     /
	//    B1-B2
	// A0 introduces "line0\n"; B2 changes it to "line0changed\n"; A2 merges B2 into A1; A3 merges C1 into A2.
	tA0 := mustBuildTree(t, store, map[string]fileSpec{
		"file.txt": regularFile("line0\n"),
		"side.txt": regularFile("base\n"),
	}, nil)
	cA0 := mustCommit(t, store, tA0, nil, 1000, "A0\n")

	tA1 := mustBuildTree(t, store, map[string]fileSpec{
		"file.txt": regularFile("line0\n"),
		"side.txt": regularFile("a1\n"),
	}, nil)
	cA1 := mustCommit(t, store, tA1, []object.Commit{cA0}, 1100, "A1\n")

	tB1 := mustBuildTree(t, store, map[string]fileSpec{
		"file.txt": regularFile("line0\n"),
		"side.txt": regularFile("b1\n"),
	}, nil)
	cB1 := mustCommit(t, store, tB1, []object.Commit{cA0}, 1200, "B1\n")

	tB2 := mustBuildTree(t, store, map[string]fileSpec{
		"file.txt": regularFile("line0changed\n"),
		"side.txt": regularFile("b1\n"),
	}, nil)
	cB2 := mustCommit(t, store, tB2, []object.Commit{cB1}, 1300, "B2\n")

	tA2 := mustBuildTree(t, store, map[string]fileSpec{
		"file.txt": regularFile("line0changed\n"),
		"side.txt": regularFile("a2\n"),
	}, nil)
	cA2 := mustCommit(t, store, tA2, []object.Commit{cA1, cB2}, 1400, "A2\n")

	tC1 := mustBuildTree(t, store, map[string]fileSpec{
		"file.txt": regularFile("line0\n"),
		"side.txt": regularFile("c1\n"),
	}, nil)
	cC1 := mustCommit(t, store, tC1, []object.Commit{cA1}, 1500, "C1\n")

	tA3 := mustBuildTree(t, store, map[string]fileSpec{
		"file.txt": regularFile("line0changed\n"),
		"side.txt": regularFile("a3\n"),
	}, nil)
	cA3 := mustCommit(t, store, tA3, []object.Commit{cA2, cC1}, 1600, "A3\n")

	// With FirstParent=true on A0..A3, attribution walks strictly A0 -> A1 -> A2 -> A3
	// and attributes line0 to A1 (the last first-parent commit before A2 merged B2).
	fpOpts := blame.DefaultOptions()
	fpOpts.FirstParent = true
	resFP, err := blame.Blame(ctx, store, blame.Request{
		Start:      cA0,
		ReverseEnd: cA3,
		Path:       "file.txt",
		Options:    fpOpts,
	})
	if err != nil {
		t.Fatalf("Blame(reverse, FirstParent) failed: %v", err)
	}
	if len(resFP.Ranges) != 1 || resFP.Ranges[0].CommitID != cA1.ID() {
		t.Fatalf("got %+v, want single range on A1 (%s)", resFP.Ranges, cA1.ID())
	}

	// Without FirstParent, A1's children in walk-inverted order include A2 (1400) and C1 (1500):
	// oldest-to-newest inversion places A2 before C1 on A1, and A1 before B1 on A0;
	// on A0, first child A1 has identical blob -> transfers to A1; on A1, A2 changed line0
	// while second child C1 still has identical blob -> transfers to C1, then C1's child A3 changed it -> C1!
	resAll, err := blame.Blame(ctx, store, blame.Request{
		Start:      cA0,
		ReverseEnd: cA3,
		Path:       "file.txt",
		Options:    blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(reverse, all parents) failed: %v", err)
	}
	if len(resAll.Ranges) != 1 || resAll.Ranges[0].CommitID != cC1.ID() {
		t.Fatalf("got %+v, want single range on C1 (%s)", resAll.Ranges, cC1.ID())
	}

	// FirstParent=true when Start (B1) is NOT on ReverseEnd's (A3) first-parent chain fails with ErrInvalidOptions.
	if _, err := blame.Blame(ctx, store, blame.Request{
		Start:      cB1,
		ReverseEnd: cA3,
		Path:       "file.txt",
		Options:    fpOpts,
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions when Start is off first-parent chain, got %v", err)
	}

	// Incompatible request combinations with ReverseEnd != nil fail before canceled context.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	if _, err := blame.Open(canceledCtx, store, blame.Request{
		Start:       cA0,
		ReverseEnd:  cA3,
		Path:        "file.txt",
		Uncommitted: &blame.UncommittedContent{Bytes: []byte("x\n")},
		Options:     blame.DefaultOptions(),
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for ReverseEnd + Uncommitted, got %v", err)
	}

	if _, err := blame.Open(canceledCtx, store, blame.Request{
		Start:      cA0,
		ReverseEnd: cA3,
		Excludes:   []object.Commit{cB1},
		Path:       "file.txt",
		Options:    blame.DefaultOptions(),
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for ReverseEnd + Excludes, got %v", err)
	}
}

func TestReverseBlameForwardRenameFollowing(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-reverse",
		"REQ-blame-renames",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	content1 := "shared_alpha_line_for_rename_detection_1\nshared_beta_line_for_rename_detection_2\nwill_change_after_rename\n"
	t1 := mustBuildTree(t, store, map[string]fileSpec{
		"old_name.txt": regularFile(content1),
	}, nil)
	c1 := mustCommit(t, store, t1, nil, 1000, "c1\n")

	// c2 renames old_name.txt -> new_name.txt identically.
	t2 := mustBuildTree(t, store, map[string]fileSpec{
		"new_name.txt": regularFile(content1),
	}, nil)
	c2 := mustCommit(t, store, t2, []object.Commit{c1}, 2000, "c2 rename\n")

	// c3 modifies line 3 in new_name.txt.
	content3 := "shared_alpha_line_for_rename_detection_1\nshared_beta_line_for_rename_detection_2\nmodified_in_c3\n"
	t3 := mustBuildTree(t, store, map[string]fileSpec{
		"new_name.txt": regularFile(content3),
	}, nil)
	c3 := mustCommit(t, store, t3, []object.Commit{c2}, 3000, "c3 edit\n")

	// FollowRenames=true (default): follows old_name.txt -> new_name.txt.
	resFollow, err := blame.Blame(ctx, store, blame.Request{
		Start:      c1,
		ReverseEnd: c3,
		Path:       "old_name.txt",
		Options:    blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(reverse, FollowRenames=true) failed: %v", err)
	}
	if len(resFollow.Ranges) != 2 {
		t.Fatalf("got %d ranges (%+v), want 2", len(resFollow.Ranges), resFollow.Ranges)
	}
	if r0 := resFollow.Ranges[0]; r0.CommitID != c3.ID() || r0.OrigPath != "new_name.txt" || r0.IsBoundary() || r0.Boundary != blame.BoundaryNone || r0.LineCount != 2 {
		t.Fatalf("range[0] = %+v", r0)
	}
	if r1 := resFollow.Ranges[1]; r1.CommitID != c2.ID() || r1.OrigPath != "new_name.txt" || r1.IsBoundary() || r1.LineCount != 1 {
		t.Fatalf("range[1] = %+v", r1)
	}

	// FollowRenames=false: stops at c1 (Start -> BoundaryExcluded) because old_name.txt is absent in c2.
	noFollowOpts := blame.DefaultOptions()
	noFollowOpts.FollowRenames = false
	resNoFollow, err := blame.Blame(ctx, store, blame.Request{
		Start:      c1,
		ReverseEnd: c3,
		Path:       "old_name.txt",
		Options:    noFollowOpts,
	})
	if err != nil {
		t.Fatalf("Blame(reverse, FollowRenames=false) failed: %v", err)
	}
	if len(resNoFollow.Ranges) != 1 || resNoFollow.Ranges[0].CommitID != c1.ID() || resNoFollow.Ranges[0].OrigPath != "old_name.txt" || resNoFollow.Ranges[0].Boundary != blame.BoundaryExcluded || resNoFollow.Ranges[0].LineCount != 3 {
		t.Fatalf("unexpected FollowRenames=false ranges: %+v", resNoFollow.Ranges)
	}
}

func TestReverseBlamePartitionProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-reverse",
		"REQ-blame-coordinates",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		store := newMemObjectStore(object.SHA1)
		numCommits := rapid.IntRange(2, 6).Draw(rt, "numCommits")
		commits := make([]object.Commit, 0, numCommits)
		commitSet := make(map[object.ID]bool, numCommits)

		for i := range numCommits {
			numLines := rapid.IntRange(1, 7).Draw(rt, fmt.Sprintf("lines_%d", i))
			var sb strings.Builder
			for j := range numLines {
				tok := rapid.SampledFrom([]string{"alpha", "beta", "gamma", "delta"}).Draw(rt, fmt.Sprintf("tok_%d_%d", i, j))
				sb.WriteString(tok)
				sb.WriteByte('\n')
			}
			tr := mustBuildTree(t, store, map[string]fileSpec{
				"r.txt": regularFile(sb.String()),
			}, nil)
			var parents []object.Commit
			if i > 0 {
				parents = []object.Commit{commits[i-1]}
			}
			c := mustCommit(t, store, tr, parents, int64(1000+i*100), fmt.Sprintf("c%d\n", i))
			commits = append(commits, c)
			commitSet[c.ID()] = true
		}

		start := commits[0]
		end := commits[len(commits)-1]
		res, err := blame.Blame(ctx, store, blame.Request{
			Start:      start,
			ReverseEnd: end,
			Path:       "r.txt",
			Options:    blame.DefaultOptions(),
		})
		if err != nil {
			rt.Fatalf("Blame(reverse) failed: %v", err)
		}

		cursor := 0
		for i, r := range res.Ranges {
			if !commitSet[r.CommitID] {
				rt.Fatalf("range %d attributed to unknown commit %s", i, r.CommitID)
			}
			if r.FinalStart != cursor || r.LineCount <= 0 || r.OrigStart < 0 {
				rt.Fatalf("range %d invalid coordinates: %+v (cursor=%d)", i, r, cursor)
			}
			if r.CommitID == start.ID() {
				if !r.IsBoundary() || r.Boundary != blame.BoundaryExcluded {
					rt.Fatalf("range %d at Start missing BoundaryExcluded: %+v", i, r)
				}
			} else if r.IsBoundary() {
				rt.Fatalf("range %d not at Start has unexpected Boundary: %+v", i, r)
			}
			cursor += r.LineCount
		}
		if cursor != res.Report.TotalLines {
			rt.Fatalf("covered %d lines, want TotalLines=%d", cursor, res.Report.TotalLines)
		}
	})
}
