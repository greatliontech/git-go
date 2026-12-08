package content_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRotateStrictNonStrictAndSkip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-tree-compare-rotation")

	id := computeObjectID(object.SHA1, object.KindBlob, []byte("x"))
	diffs := []diff.TreeDifference{
		{Path: "a.txt", New: diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: id}, Status: diff.StatusAdded},
		{Path: "c.txt", Old: diff.Side{Present: true, Path: "old.txt", Mode: object.ModeRegular, ID: id}, New: diff.Side{Present: true, Path: "c.txt", Mode: object.ModeRegular, ID: id}, Status: diff.StatusRenamed},
		{Path: "e.txt", Old: diff.Side{Present: true, Path: "e.txt", Mode: object.ModeRegular, ID: id}, Status: diff.StatusDeleted},
	}

	// Empty path returns clone unchanged.
	noop, err := content.Rotate(diffs, content.RotateOptions{})
	if err != nil || len(noop) != 3 || noop[0].Path != "a.txt" {
		t.Fatalf("empty RotateOptions = (%+v, %v)", noop, err)
	}

	// Strict exact match rotates prefix to tail.
	rotStrict, err := content.Rotate(diffs, content.RotateOptions{Path: "c.txt", Strict: true})
	if err != nil || len(rotStrict) != 3 || rotStrict[0].Path != "c.txt" || rotStrict[1].Path != "e.txt" || rotStrict[2].Path != "a.txt" {
		t.Fatalf("Rotate strict = (%+v, %v)", rotStrict, err)
	}

	// Non-strict falls back to first greater path ("b.txt" -> "c.txt").
	rotNonStrict, err := content.Rotate(diffs, content.RotateOptions{Path: "b.txt", Strict: false})
	if err != nil || len(rotNonStrict) != 3 || rotNonStrict[0].Path != "c.txt" || rotNonStrict[2].Path != "a.txt" {
		t.Fatalf("Rotate non-strict = (%+v, %v)", rotNonStrict, err)
	}

	// Non-strict past all paths leaves slice unchanged.
	rotPastEnd, err := content.Rotate(diffs, content.RotateOptions{Path: "z.txt", Strict: false})
	if err != nil || len(rotPastEnd) != 3 || rotPastEnd[0].Path != "a.txt" {
		t.Fatalf("Rotate non-strict past end = (%+v, %v)", rotPastEnd, err)
	}

	// Strict missing fails with ErrInvalidComparisonOptions.
	if _, err := content.Rotate(diffs, content.RotateOptions{Path: "b.txt", Strict: true}); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidComparisonOptions on strict missing path, got %v", err)
	}
	if _, err := content.Rotate(nil, content.RotateOptions{Path: "a.txt", Strict: true}); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidComparisonOptions on empty slice with strict path, got %v", err)
	}

	// Skip drops elements before rotation target.
	skipped, err := content.Rotate(diffs, content.RotateOptions{Path: "b.txt", Strict: false, Skip: true})
	if err != nil || len(skipped) != 2 || skipped[0].Path != "c.txt" || skipped[1].Path != "e.txt" {
		t.Fatalf("Rotate skip = (%+v, %v)", skipped, err)
	}
}

func TestRapidRotateProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-tree-compare-rotation")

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

		idx := rapid.IntRange(0, len(paths)-1).Draw(rt, "targetIdx")
		target := paths[idx]
		firstMatch := 0
		for i, p := range paths {
			if p == target {
				firstMatch = i
				break
			}
		}

		rot, err := content.Rotate(diffs, content.RotateOptions{Path: target, Strict: true})
		if err != nil {
			rt.Fatalf("Rotate strict: %v", err)
		}
		if len(rot) != len(diffs) || rot[0].Path != target {
			rt.Fatalf("unexpected rotated slice: %+v", rot)
		}

		skipped, err := content.Rotate(diffs, content.RotateOptions{Path: target, Strict: true, Skip: true})
		if err != nil {
			rt.Fatalf("Rotate skip: %v", err)
		}
		if len(skipped) != len(diffs)-firstMatch {
			rt.Fatalf("len(skipped) = %d, want %d", len(skipped), len(diffs)-firstMatch)
		}
	})
}
