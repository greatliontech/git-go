package lines_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestHistogramDiff(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-algorithms", "REQ-line-diff-algorithm-native")
	ctx := context.Background()

	// Histogram handles low-occurrence non-unique lines and implements MergedGroupRediffer.
	hist := lines.Histogram()
	if _, ok := hist.(lines.MergedGroupRediffer); !ok {
		t.Fatal("expected Histogram() to implement MergedGroupRediffer")
	}

	oldText := []byte("a\nb\na\nc\nd\n")
	newText := []byte("a\nx\na\ny\nd\n")
	oldL, newL := lines.SplitAndClassifyLines(oldText, newText, lines.ExactIdentity())

	pairs, err := hist.Diff(ctx, oldL, newL)
	if err != nil {
		t.Fatalf("Histogram failed: %v", err)
	}
	if err := lines.ValidatePartition(oldL, newL, pairs); err != nil {
		t.Fatalf("invalid partition: %v", err)
	}

	// Disjoint inputs (no common lines).
	disOld, disNew := lines.SplitAndClassifyLines([]byte("1\n2\n"), []byte("3\n4\n"), lines.ExactIdentity())
	disPairs, err := hist.Diff(ctx, disOld, disNew)
	if err != nil {
		t.Fatalf("Histogram failed on disjoint inputs: %v", err)
	}
	if len(disPairs) != 1 || disPairs[0].Matched {
		t.Fatalf("expected single unmatched pair, got %+v", disPairs)
	}

	// Low-frequency anchoring: Histogram anchors on a rare common line ("rare\n",
	// freq=1) even when a higher-frequency repeated block ("common\n" x4, freq=4)
	// is longer.
	rareOld, rareNew := lines.SplitAndClassifyLines(
		[]byte("common\ncommon\ncommon\ncommon\nrare\n"),
		[]byte("rare\ncommon\ncommon\ncommon\ncommon\n"),
		lines.ExactIdentity(),
	)
	rarePairs, err := hist.Diff(ctx, rareOld, rareNew)
	if err != nil {
		t.Fatalf("Histogram low-frequency failed: %v", err)
	}
	if err := lines.ValidatePartition(rareOld, rareNew, rarePairs); err != nil {
		t.Fatalf("Histogram low-frequency invalid partition: %v", err)
	}
	matchedRare := false
	for _, p := range rarePairs {
		if p.Matched {
			for k := range p.Old.Count {
				if rareOld[p.Old.Start+k].Raw == "rare\n" {
					matchedRare = true
				}
			}
		}
	}
	if !matchedRare {
		t.Fatalf("expected Histogram to anchor on rare line over higher-frequency block, got %+v", rarePairs)
	}

	// Cap boundary (128 stays in histogram anchoring; 129 and 160 fall back to Myers).
	for _, reps := range []int{128, 129, 160} {
		var hiOld, hiNew []byte
		for i := range reps {
			hiOld = append(hiOld, "repeat\n"...)
			if i == reps/2 {
				hiOld = append(hiOld, "only_old\n"...)
			}
			hiNew = append(hiNew, "repeat\n"...)
			if i == reps/2 {
				hiNew = append(hiNew, "only_new\n"...)
			}
		}
		hiOldL, hiNewL := lines.SplitAndClassifyLines(hiOld, hiNew, lines.ExactIdentity())
		hiPairs, err := hist.Diff(ctx, hiOldL, hiNewL)
		if err != nil {
			t.Fatalf("Histogram reps=%d failed: %v", reps, err)
		}
		if err := lines.ValidatePartition(hiOldL, hiNewL, hiPairs); err != nil {
			t.Fatalf("Histogram reps=%d invalid partition: %v", reps, err)
		}
	}

	// Cancellation check.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := hist.Diff(cancelCtx, oldL, newL); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestPropertyHistogramValidPartitions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-algorithms", "REQ-line-diff-partition-contract")
	ctx := context.Background()

	rapid.Check(t, func(t *rapid.T) {
		oldBytes := genDiffText().Draw(t, "old")
		newBytes := genDiffText().Draw(t, "new")
		oldL, newL := lines.SplitAndClassifyLines(oldBytes, newBytes, lines.ExactIdentity())

		pairs, err := lines.Histogram().Diff(ctx, oldL, newL)
		if err != nil {
			t.Fatalf("Histogram error: %v", err)
		}
		if err := lines.ValidatePartition(oldL, newL, pairs); err != nil {
			t.Fatalf("Histogram invalid partition: %v", err)
		}
	})
}
