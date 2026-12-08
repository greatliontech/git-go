package content_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestResolveStatusAndStatusFilter(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-status",
		"REQ-tree-compare-status-filter",
		"REQ-tree-compare-status-filter-all",
	)

	id1 := computeObjectID(object.SHA1, object.KindBlob, []byte("1"))
	id2 := computeObjectID(object.SHA1, object.KindBlob, []byte("2"))

	raw := []diff.TreeDifference{
		{Path: "add.txt", New: diff.Side{Present: true, Path: "add.txt", Mode: object.ModeRegular, ID: id1}},
		{Path: "del.txt", Old: diff.Side{Present: true, Path: "del.txt", Mode: object.ModeRegular, ID: id1}},
		{Path: "mod.txt", Old: diff.Side{Present: true, Path: "mod.txt", Mode: object.ModeRegular, ID: id1}, New: diff.Side{Present: true, Path: "mod.txt", Mode: object.ModeRegular, ID: id2}},
		{Path: "brk.txt", Old: diff.Side{Present: true, Path: "brk.txt", Mode: object.ModeRegular, ID: id1}, New: diff.Side{Present: true, Path: "brk.txt", Mode: object.ModeRegular, ID: id2}, Score: diff.GitScore(42000)},
		{Path: "typ.txt", Old: diff.Side{Present: true, Path: "typ.txt", Mode: object.ModeRegular, ID: id1}, New: diff.Side{Present: true, Path: "typ.txt", Mode: object.ModeSymlink, ID: id2}},
		{Path: "same.txt", Old: diff.Side{Present: true, Path: "same.txt", Mode: object.ModeRegular, ID: id1}, New: diff.Side{Present: true, Path: "same.txt", Mode: object.ModeRegular, ID: id1}},
	}
	resolved := content.ResolveStatus(raw)
	wantStatuses := []diff.Status{
		diff.StatusAdded,
		diff.StatusDeleted,
		diff.StatusModified,
		diff.StatusModified,
		diff.StatusTypeChanged,
		diff.StatusUnknown,
	}
	for i, w := range wantStatuses {
		if resolved[i].Status != w {
			t.Fatalf("resolved[%d].Status = %q, want %q", i, resolved[i].Status, w)
		}
	}

	onlyB := content.FilterByStatus(resolved, content.StatusFilter{
		Included: map[diff.Status]bool{diff.StatusBroken: true},
	})
	if len(onlyB) != 1 || onlyB[0].Path != "brk.txt" {
		t.Fatalf("expected only brk.txt for StatusBroken, got %+v", onlyB)
	}
	onlyM := content.FilterByStatus(resolved, content.StatusFilter{
		Included: map[diff.Status]bool{diff.StatusModified: true},
	})
	if len(onlyM) != 1 || onlyM[0].Path != "mod.txt" {
		t.Fatalf("expected only mod.txt for StatusModified, got %+v", onlyM)
	}
}

func TestSelectProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-order-values",
		"REQ-tree-compare-rotation",
		"REQ-tree-compare-status-filter",
		"REQ-tree-compare-status-filter-all",
	)
	validStatuses := []diff.Status{
		diff.StatusAdded,
		diff.StatusCopied,
		diff.StatusDeleted,
		diff.StatusModified,
		diff.StatusRenamed,
		diff.StatusTypeChanged,
		diff.StatusUnknown,
		diff.StatusUnmerged,
		diff.StatusBroken,
	}

	t.Run("RotatePreservesCount", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			paths := rapid.SliceOfN(rapid.StringMatching(`[a-z]{1,6}\.txt`), 1, 8).Draw(rt, "paths")
			id := computeObjectID(object.SHA1, object.KindBlob, []byte("x"))
			diffs := make([]diff.TreeDifference, len(paths))
			for i, p := range paths {
				diffs[i] = diff.TreeDifference{
					Path:   p,
					New:    diff.Side{Present: true, Path: p, Mode: object.ModeRegular, ID: id},
					Status: diff.StatusAdded,
				}
			}

			target := paths[len(paths)/2]
			rot, err := content.Rotate(diffs, content.RotateOptions{Path: target, Strict: true})
			if err != nil {
				rt.Fatalf("Rotate failed: %v", err)
			}
			if len(rot) != len(diffs) || !strings.EqualFold(rot[0].Path, target) {
				rt.Fatalf("unexpected rotated slice: %+v", rot)
			}
		})
	})

	t.Run("ValidateStatusFilterAndFilterByStatus", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			b := byte(rapid.Uint8().Draw(rt, "rawByte"))
			probeSt := diff.Status(b)
			inExcluded := rapid.Bool().Draw(rt, "inExcluded")
			val := rapid.Bool().Draw(rt, "mapVal")
			probeFilter := content.StatusFilter{}
			if inExcluded {
				probeFilter.Excluded = map[diff.Status]bool{probeSt: val}
			} else {
				probeFilter.Included = map[diff.Status]bool{probeSt: val}
			}
			err := content.ValidateStatusFilter(probeFilter)
			if diff.ValidStatusLetter(probeSt) {
				if err != nil {
					rt.Fatalf("ValidateStatusFilter rejected valid status %q: %v", b, err)
				}
			} else {
				if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
					rt.Fatalf("ValidateStatusFilter accepted invalid status %q: %v", b, err)
				}
			}

			inc := make(map[diff.Status]bool)
			exc := make(map[diff.Status]bool)
			hasInc := false
			hasExc := false
			for _, st := range validStatuses {
				switch rapid.IntRange(0, 2).Draw(rt, "inc_"+string(st)) {
				case 1:
					inc[st] = false
				case 2:
					inc[st] = true
					hasInc = true
				}
				switch rapid.IntRange(0, 2).Draw(rt, "exc_"+string(st)) {
				case 1:
					exc[st] = false
				case 2:
					exc[st] = true
					hasExc = true
				}
			}
			allOrNone := rapid.Bool().Draw(rt, "allOrNone")
			filter := content.StatusFilter{
				Included:  inc,
				Excluded:  exc,
				AllOrNone: allOrNone,
			}
			if err := content.ValidateStatusFilter(filter); err != nil {
				rt.Fatalf("ValidateStatusFilter failed on valid filter: %v", err)
			}

			n := rapid.IntRange(0, 10).Draw(rt, "numDiffs")
			id1 := computeObjectID(object.SHA1, object.KindBlob, []byte("old"))
			id2 := computeObjectID(object.SHA1, object.KindBlob, []byte("new"))
			diffs := make([]diff.TreeDifference, n)
			for i := 0; i < n; i++ {
				st := validStatuses[rapid.IntRange(0, len(validStatuses)-1).Draw(rt, "diffSt")]
				d := diff.TreeDifference{
					Path:   rapid.StringMatching(`f[0-9]{1,2}\.txt`).Draw(rt, "diffPath"),
					Old:    diff.Side{Present: true, Path: "old", Mode: object.ModeRegular, ID: id1},
					New:    diff.Side{Present: true, Path: "new", Mode: object.ModeRegular, ID: id2},
					Status: st,
				}
				if st == diff.StatusBroken {
					d.Status = diff.StatusModified
					d.Score = diff.GitScore(40000)
				}
				diffs[i] = d
			}

			got := content.FilterByStatus(diffs, filter)
			active := hasInc || hasExc || allOrNone
			wantMatch := func(d diff.TreeDifference) bool {
				if !active {
					return true
				}
				eff := diff.FilterStatusLetter(d)
				if hasInc {
					return inc[eff] && !exc[eff]
				}
				if hasExc {
					return !exc[eff]
				}
				return false
			}

			var matched []diff.TreeDifference
			for _, d := range diffs {
				if wantMatch(d) {
					matched = append(matched, d)
				}
			}
			var want []diff.TreeDifference
			if !active {
				want = diffs
			} else if allOrNone {
				if len(matched) > 0 {
					want = diffs
				}
			} else {
				want = matched
			}

			if len(got) != len(want) {
				rt.Fatalf("FilterByStatus len = %d, want %d (filter=%+v)", len(got), len(want), filter)
			}
			for i := range want {
				if got[i].Path != want[i].Path || got[i].Status != want[i].Status || got[i].Score != want[i].Score {
					rt.Fatalf("FilterByStatus[%d] = %+v, want %+v", i, got[i], want[i])
				}
			}
		})
	})
}
