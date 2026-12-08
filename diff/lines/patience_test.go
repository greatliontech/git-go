package lines_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPatienceDiffAndAnchors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-algorithms", "REQ-line-diff-algorithm-native", "REQ-line-diff-anchors")
	ctx := context.Background()

	// Unique lines anchor the diff even when braces/blank lines repeat more often.
	oldText := []byte("func a() {\n\treturn 1\n}\n\nfunc b() {\n\treturn 2\n}\n")
	newText := []byte("func a() {\n\treturn 1\n}\n\nfunc inserted() {\n\treturn 0\n}\n\nfunc b() {\n\treturn 2\n}\n")
	oldL, newL := lines.SplitAndClassifyLines(oldText, newText, lines.ExactIdentity())

	pairs, err := lines.Patience().Diff(ctx, oldL, newL)
	if err != nil {
		t.Fatalf("Patience failed: %v", err)
	}
	if err := lines.ValidatePartition(oldL, newL, pairs); err != nil {
		t.Fatalf("invalid partition: %v", err)
	}

	// Anchored patience (--anchored): pins unique matching line starting with the anchor prefix.
	oldAnchored := []byte("block\nanchor_1\nblock\nanchor_2\nblock\n")
	newAnchored := []byte("block\nanchor_2\nblock\nanchor_1\nblock\n")
	oA, nA := lines.SplitAndClassifyLines(oldAnchored, newAnchored, lines.ExactIdentity())

	p1, err := lines.Patience("anchor_1").Diff(ctx, oA, nA)
	if err != nil {
		t.Fatalf("Patience(anchor_1) failed: %v", err)
	}
	if err := lines.ValidatePartition(oA, nA, p1); err != nil {
		t.Fatalf("invalid partition: %v", err)
	}

	p2, err := lines.Patience("anchor_2").Diff(ctx, oA, nA)
	if err != nil {
		t.Fatalf("Patience(anchor_2) failed: %v", err)
	}
	if err := lines.ValidatePartition(oA, nA, p2); err != nil {
		t.Fatalf("invalid partition: %v", err)
	}

	// Anchor 1 vs Anchor 2 must select different matched unique lines.
	var matched1, matched2 string
	for _, pr := range p1 {
		if pr.Matched {
			for i := 0; i < pr.Old.Count; i++ {
				if raw := oA[pr.Old.Start+i].Raw; raw == "anchor_1\n" || raw == "anchor_2\n" {
					matched1 = raw
				}
			}
		}
	}
	for _, pr := range p2 {
		if pr.Matched {
			for i := 0; i < pr.Old.Count; i++ {
				if raw := oA[pr.Old.Start+i].Raw; raw == "anchor_1\n" || raw == "anchor_2\n" {
					matched2 = raw
				}
			}
		}
	}
	if matched1 != "anchor_1\n" || matched2 != "anchor_2\n" {
		t.Fatalf("expected anchor_1 and anchor_2 to be pinned respectively, got %q and %q", matched1, matched2)
	}

	// Regression: repeated boundary lines ("beta") must not become spuriously
	// unique by prematurely trimming matching edges before counting uniqueness.
	repOld := []byte("alpha\nbeta\nalpha\nalpha\ngamma\nbeta\nend")
	repNew := []byte("alpha\nbeta\nbeta\nalpha\nalpha\ngamma\nalpha\nend")
	rOldL, rNewL := lines.SplitAndClassifyLines(repOld, repNew, lines.ExactIdentity())
	repPairs, err := lines.Patience().Diff(ctx, rOldL, rNewL)
	if err != nil {
		t.Fatalf("Patience repeated-boundary failed: %v", err)
	}
	if err := lines.ValidatePartition(rOldL, rNewL, repPairs); err != nil {
		t.Fatalf("invalid partition: %v", err)
	}
	matchedGamma := false
	for _, p := range repPairs {
		if p.Matched {
			for k := range p.Old.Count {
				if rOldL[p.Old.Start+k].Raw == "gamma\n" {
					matchedGamma = true
				}
			}
		}
	}
	if !matchedGamma {
		t.Fatalf("expected unique line gamma to remain matched across repeated boundary lines, got %+v", repPairs)
	}

	// Conflicting anchors, empty anchor prefix, and zero-match anchor prefix
	// must all fall back cleanly to valid partitions (REQ-line-diff-anchors).
	for _, anchors := range [][]string{
		{"anchor_1", "anchor_2"},
		{""},
		{"no_matching_prefix"},
	} {
		ap, err := lines.Patience(anchors...).Diff(ctx, oA, nA)
		if err != nil {
			t.Fatalf("Patience(%v) failed: %v", anchors, err)
		}
		if err := lines.ValidatePartition(oA, nA, ap); err != nil {
			t.Fatalf("Patience(%v) invalid partition: %v", anchors, err)
		}
	}

	// Many small non-unique gaps interleaved with unique anchors must stay linear
	// in time/memory (regression against O(N^2) sparse-class fallback allocation).
	var sparseOld, sparseNew strings.Builder
	for i := range 2000 {
		u := "u_" + strconv.Itoa(i) + "\n"
		d := "d_" + strconv.Itoa(i) + "\n"
		sparseOld.WriteString(u)
		sparseOld.WriteString(d)
		sparseOld.WriteString(d)
		sparseOld.WriteString("shared\nshared\n")

		sparseNew.WriteString(u)
		sparseNew.WriteString("shared\nshared\n")
		sparseNew.WriteString(d)
		sparseNew.WriteString(d)
	}
	sOldL, sNewL := lines.SplitAndClassifyLines([]byte(sparseOld.String()), []byte(sparseNew.String()), lines.ExactIdentity())
	sPairs, err := lines.Patience().Diff(ctx, sOldL, sNewL)
	if err != nil {
		t.Fatalf("Patience sparse-fallback failed: %v", err)
	}
	if err := lines.ValidatePartition(sOldL, sNewL, sPairs); err != nil {
		t.Fatalf("Patience sparse-fallback invalid partition: %v", err)
	}

	// Cancellation check.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := lines.Patience().Diff(cancelCtx, oldL, newL); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestPropertyPatienceValidPartitions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-algorithms", "REQ-line-diff-anchors", "REQ-line-diff-partition-contract")
	ctx := context.Background()

	rapid.Check(t, func(t *rapid.T) {
		oldBytes := genDiffText().Draw(t, "old")
		newBytes := genDiffText().Draw(t, "new")
		oldL, newL := lines.SplitAndClassifyLines(oldBytes, newBytes, lines.ExactIdentity())

		alg := lines.Patience("func ", "alpha")
		pairs, err := alg.Diff(ctx, oldL, newL)
		if err != nil {
			t.Fatalf("Patience error: %v", err)
		}
		if err := lines.ValidatePartition(oldL, newL, pairs); err != nil {
			t.Fatalf("Patience invalid partition: %v", err)
		}
	})
}
