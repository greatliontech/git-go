package lines_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestMyersAndMinimalDiff(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-algorithms", "REQ-line-diff-algorithm-native")
	ctx := context.Background()

	// Empty inputs.
	pairs, err := lines.Myers().Diff(ctx, nil, nil)
	if err != nil || len(pairs) != 0 {
		t.Fatalf("expected empty partition, got %v, %v", pairs, err)
	}

	// Unclassified raw lines work directly when passed to Myers/Minimal.
	rawOld := lines.SplitLines([]byte("a\nb\nc\n"))
	rawNew := lines.SplitLines([]byte("a\nx\nc\n"))
	for _, alg := range []lines.Algorithm{lines.Myers(), lines.Minimal()} {
		p, err := alg.Diff(ctx, rawOld, rawNew)
		if err != nil {
			t.Fatalf("%s failed: %v", lines.AlgorithmName(alg), err)
		}
		if err := lines.ValidatePartition(rawOld, rawNew, p); err != nil {
			t.Fatalf("%s produced invalid partition: %v", lines.AlgorithmName(alg), err)
		}
		if len(p) != 3 || !p[0].Matched || p[1].Matched || !p[2].Matched {
			t.Fatalf("%s unexpected pairs: %+v", lines.AlgorithmName(alg), p)
		}
	}

	// Large multi-match input exercising interior record cleanup and non-minimal snake heuristics.
	var oldSB, newSB strings.Builder
	for i := 0; i < 60; i++ {
		oldSB.WriteString("common_multimatch\n")
		if i%3 == 0 {
			oldSB.WriteString("old_only_" + string(rune('A'+(i%26))) + "\n")
		} else {
			oldSB.WriteString("shared\n")
		}
		newSB.WriteString("common_multimatch\n")
		if i%4 == 0 {
			newSB.WriteString("new_only_" + string(rune('a'+(i%26))) + "\n")
		} else {
			newSB.WriteString("shared\n")
		}
	}
	oldL, newL := lines.SplitAndClassifyLines([]byte(oldSB.String()), []byte(newSB.String()), lines.ExactIdentity())
	for _, alg := range []lines.Algorithm{lines.Myers(), lines.Minimal()} {
		p, err := alg.Diff(ctx, oldL, newL)
		if err != nil {
			t.Fatalf("%s failed on large input: %v", lines.AlgorithmName(alg), err)
		}
		if err := lines.ValidatePartition(oldL, newL, p); err != nil {
			t.Fatalf("%s invalid partition on large input: %v", lines.AlgorithmName(alg), err)
		}
	}

	// Large high-edit-distance input exercising the non-minimal Myers budget cutoff.
	var bigOldSB, bigNewSB strings.Builder
	for i := range 700 {
		bigOldSB.WriteString("a_")
		bigOldSB.WriteByte(byte('0' + (i % 10)))
		bigOldSB.WriteByte('\n')
		bigOldSB.WriteString("b_")
		bigOldSB.WriteByte(byte('0' + ((i * 3) % 10)))
		bigOldSB.WriteByte('\n')

		bigNewSB.WriteString("b_")
		bigNewSB.WriteByte(byte('0' + ((i * 7) % 10)))
		bigNewSB.WriteByte('\n')
		bigNewSB.WriteString("a_")
		bigNewSB.WriteByte(byte('0' + ((i * 9) % 10)))
		bigNewSB.WriteByte('\n')
	}
	bigOld, bigNew := lines.SplitAndClassifyLines([]byte(bigOldSB.String()), []byte(bigNewSB.String()), lines.ExactIdentity())
	bigPairs, err := lines.Myers().Diff(ctx, bigOld, bigNew)
	if err != nil {
		t.Fatalf("Myers high-edit-distance failed: %v", err)
	}
	if err := lines.ValidatePartition(bigOld, bigNew, bigPairs); err != nil {
		t.Fatalf("Myers high-edit-distance invalid partition: %v", err)
	}

	// Cancellation check.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := lines.Myers().Diff(cancelCtx, oldL, newL); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func referenceMinEditDistance(oldL, newL []lines.Line) int {
	n, m := len(oldL), len(newL)
	prev := make([]int, m+1)
	cur := make([]int, m+1)
	for i := 1; i <= n; i++ {
		for j := 1; j <= m; j++ {
			if oldL[i-1].Class == newL[j-1].Class {
				cur[j] = prev[j-1] + 1
			} else {
				cur[j] = max(prev[j], cur[j-1])
			}
		}
		prev, cur = cur, prev
		clear(cur)
	}
	lcs := prev[m]
	return (n - lcs) + (m - lcs)
}

func TestPropertyMyersAndMinimalValidPartitions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-algorithms", "REQ-line-diff-algorithm-native", "REQ-line-diff-partition-contract")
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		oldBytes := genDiffText().Draw(rt, "old")
		newBytes := genDiffText().Draw(rt, "new")
		oldL, newL := lines.SplitAndClassifyLines(oldBytes, newBytes, lines.ExactIdentity())
		wantMinEdits := referenceMinEditDistance(oldL, newL)

		for _, alg := range []lines.Algorithm{lines.Myers(), lines.Minimal()} {
			pairs, err := alg.Diff(ctx, oldL, newL)
			if err != nil {
				rt.Fatalf("%s error: %v", lines.AlgorithmName(alg), err)
			}
			if err := lines.ValidatePartition(oldL, newL, pairs); err != nil {
				rt.Fatalf("%s invalid partition: %v", lines.AlgorithmName(alg), err)
			}
			edits := 0
			for _, p := range pairs {
				if !p.Matched {
					edits += p.Old.Count + p.New.Count
				}
			}
			if lines.AlgorithmName(alg) == "minimal" && edits != wantMinEdits {
				rt.Fatalf("Minimal edit distance = %d, want exact minimum %d (old=%d new=%d)",
					edits, wantMinEdits, len(oldL), len(newL))
			}
		}
	})
}
