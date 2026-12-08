package reftable

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCompactionMergeAndGeometricSelector(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-reftable-auto-select",
		"REQ-reftable-auto-ending",
		"REQ-reftable-compact-range",
		"REQ-reftable-compact-tombstone",
		"REQ-reftable-compact-empty",
	)

	ctx := context.Background()
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Precedence: invalid factor / options before cancelled context (REQ-reftable-auto-ending).
	if _, err := SelectGeometricCompaction(cancelCtx, object.SHA1, nil, -1); !errors.Is(err, ErrInvalidCompactionFactor) {
		t.Fatalf("SelectGeometricCompaction(-1) on cancelled ctx = %v, want ErrInvalidCompactionFactor", err)
	}
	if _, _, _, _, err := MergeTablesForCompaction(cancelCtx, object.SHA1, nil, true, WriterOptions{BlockSize: -5}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("MergeTablesForCompaction invalid opts on cancelled ctx = %v, want ErrInvalidOptions", err)
	}

	// Geometric byte-size selector and custom CompactionPolicy checks (REQ-reftable-auto-select).
	mkInfos := func(sizes ...int64) []CompactionTableInfo {
		out := make([]CompactionTableInfo, len(sizes))
		for i, sz := range sizes {
			out[i] = CompactionTableInfo{
				Name:     fmt.Sprintf("t%d.ref", i),
				Version:  FormatVersionSHA1,
				ByteSize: sz,
			}
		}
		return out
	}

	// Strictly geometric descending byte sizes [6400, 3200, 1600, 800, 400, 200] at default factor 2 -> none.
	selNone, err := SelectGeometricCompaction(ctx, object.SHA1, mkInfos(6400, 3200, 1600, 800, 400, 200), 0)
	if err != nil || selNone.Selected || selNone.Factor != 2 || len(selNone.Observations) != 6 {
		t.Fatalf("SelectGeometricCompaction geometric = (%+v, %v), want Selected=false", selNone, err)
	}

	// [5000, 500, 250, 250] at factor 2 -> newest violation [2,4) sums to 500, absorbs idx 1 (500 < 2*500 -> sum 1000),
	// stops before idx 0 (5000 >= 2*1000) -> [1, 4).
	selRange, err := SelectGeometricCompaction(ctx, object.SHA1, mkInfos(5000, 500, 250, 250), 2)
	if err != nil || !selRange.Selected || selRange.Start != 1 || selRange.End != 4 {
		t.Fatalf("SelectGeometricCompaction [5000,500,250,250] = (%+v, %v), want [1,4)", selRange, err)
	}

	// [1000, 500, 250, 250] at factor 2 -> cascades all the way to [0, 4).
	selFull, err := SelectGeometricCompaction(ctx, object.SHA1, mkInfos(1000, 500, 250, 250), 2)
	if err != nil || !selFull.Selected || selFull.Start != 0 || selFull.End != 4 {
		t.Fatalf("SelectGeometricCompaction [1000,500,250,250] = (%+v, %v), want [0,4)", selFull, err)
	}

	// SHA-256 v2 minimal equal tables (100B each) -> [0, 2) with exact ByteSize reported.
	selSHA256, err := SelectGeometricCompaction(ctx, object.SHA256, []CompactionTableInfo{
		{Name: "a.ref", Version: FormatVersionSHA256, ByteSize: 100},
		{Name: "b.ref", Version: FormatVersionSHA256, ByteSize: 100},
	}, 2)
	if err != nil || !selSHA256.Selected || selSHA256.Start != 0 || selSHA256.End != 2 || selSHA256.Observations[0].ByteSize != 100 {
		t.Fatalf("SelectGeometricCompaction sha256 equal minimal = (%+v, %v)", selSHA256, err)
	}

	// Custom CompactionPolicy seam overrides default geometric logic and validates returned bounds.
	customSel, err := SelectCompaction(ctx, object.SHA1, mkInfos(6400, 3200, 1600), 2, CompactionPolicyFunc(func(obs []CompactionObservation, factor int) CompactionRange {
		if factor != 2 || len(obs) != 3 {
			return CompactionRange{}
		}
		return CompactionRange{Selected: true, Start: 0, End: 2}
	}))
	if err != nil || !customSel.Selected || customSel.Start != 0 || customSel.End != 2 {
		t.Fatalf("SelectCompaction custom = (%+v, %v), want [0,2)", customSel, err)
	}
	for _, badRange := range []CompactionRange{
		{Selected: true, Start: -1, End: 2},
		{Selected: true, Start: 0, End: 1},
		{Selected: true, Start: 1, End: 4},
	} {
		if _, err := SelectCompaction(ctx, object.SHA1, mkInfos(6400, 3200, 1600), 2, CompactionPolicyFunc(func([]CompactionObservation, int) CompactionRange {
			return badRange
		})); !errors.Is(err, ErrInvalidOptions) {
			t.Fatalf("SelectCompaction invalid range %+v = %v, want ErrInvalidOptions", badRange, err)
		}
	}
	// Policy override on CompactOptions with Auto=false fails preflight.
	if _, _, _, err := ValidateCompactOptions(CompactOptions{
		Auto:   false,
		Policy: CompactionPolicyFunc(func([]CompactionObservation, int) CompactionRange { return CompactionRange{} }),
	}, DefaultWriterOptions(), DefaultCompactionFactor, DefaultStackLockTimeout); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("ValidateCompactOptions(Auto=false, Policy!=nil) = %v, want ErrInvalidOptions", err)
	}

	// MergeTablesForCompaction: tombstone retention vs dropping & empty result (REQ-reftable-compact-tombstone, REQ-reftable-compact-empty).
	tDel1, _ := WriteTable(object.SHA1, 1, 1, []RefRecord{
		{Name: "refs/heads/temp", UpdateIndex: 1, Type: RefTypeDelete},
	}, []LogRecord{
		{Name: "refs/heads/temp", UpdateIndex: 1, Type: LogTypeDelete},
	}, DefaultWriterOptions())
	tDel2, _ := WriteTable(object.SHA1, 2, 2, []RefRecord{
		{Name: "refs/heads/temp", UpdateIndex: 2, Type: RefTypeDelete},
	}, nil, DefaultWriterOptions())
	trD1, _ := OpenTable(bytes.NewReader(tDel1), int64(len(tDel1)), object.SHA1)
	trD2, _ := OpenTable(bytes.NewReader(tDel2), int64(len(tDel2)), object.SHA1)

	// With older tables below (dropTombstones=false), tombstones are preserved with range [1, 2].
	keptData, minI, maxI, hasRecs, err := MergeTablesForCompaction(ctx, object.SHA1, []*TableReader{trD1, trD2}, false, DefaultWriterOptions())
	if err != nil || !hasRecs || minI != 1 || maxI != 2 {
		t.Fatalf("MergeTablesForCompaction(drop=false) = (has=%v, [%d,%d], %v)", hasRecs, minI, maxI, err)
	}
	trKept, err := OpenTable(bytes.NewReader(keptData), int64(len(keptData)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable kept: %v", err)
	}
	// Delete-only, symbolic-only, and null-ID-only tables must omit empty 'o' blocks and validate cleanly.
	probeID := mustID(t, object.SHA1, strings.Repeat("c", 40))
	symOnlyBytes, err := WriteTable(object.SHA1, 1, 1, []RefRecord{
		{Name: "HEAD", UpdateIndex: 1, Type: RefTypeSymbolic, Target: "refs/heads/main"},
	}, nil, DefaultWriterOptions())
	if err != nil {
		t.Fatalf("WriteTable symOnly: %v", err)
	}
	trSymOnly, err := OpenTable(bytes.NewReader(symOnlyBytes), int64(len(symOnlyBytes)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable symOnly: %v", err)
	}
	nullOnlyBytes, err := WriteTable(object.SHA1, 1, 1, []RefRecord{
		{Name: "refs/heads/nullonly", UpdateIndex: 1, Type: RefTypeDirect, ID: mustNullID(t, object.SHA1)},
	}, nil, DefaultWriterOptions())
	if err != nil {
		t.Fatalf("WriteTable nullOnly: %v", err)
	}
	trNullOnly, err := OpenTable(bytes.NewReader(nullOnlyBytes), int64(len(nullOnlyBytes)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable nullOnly: %v", err)
	}
	for _, tc := range []struct {
		name string
		tr   *TableReader
	}{
		{name: "del1", tr: trD1},
		{name: "del2", tr: trD2},
		{name: "kept", tr: trKept},
		{name: "sym-only", tr: trSymOnly},
		{name: "null-only", tr: trNullOnly},
	} {
		if tc.tr.Meta().HasObjs {
			t.Fatalf("%s unexpectedly emitted an 'o' section: %+v", tc.name, tc.tr.Meta())
		}
		if err := tc.tr.ValidateAllSections(ctx); err != nil {
			t.Fatalf("%s ValidateAllSections: %v", tc.name, err)
		}
		if matches, rErr := tc.tr.RefsForObject(ctx, probeID); rErr != nil || len(matches) != 0 {
			t.Fatalf("%s RefsForObject = (%v, %v), want empty", tc.name, matches, rErr)
		}
	}

	rec, ok, err := trKept.LookupRefRecord(ctx, "refs/heads/temp")
	if err != nil || !ok || rec.Type != RefTypeDelete || rec.UpdateIndex != 2 {
		t.Fatalf("kept tombstone = (%+v, %v, %v)", rec, ok, err)
	}

	// At bottom of stack (dropTombstones=true), all tombstones drop -> hasRecords == false, data == nil!
	droppedData, minI, maxI, hasRecs, err := MergeTablesForCompaction(ctx, object.SHA1, []*TableReader{trD1, trD2}, true, DefaultWriterOptions())
	if err != nil || hasRecs || droppedData != nil || minI != 1 || maxI != 2 {
		t.Fatalf("MergeTablesForCompaction(drop=true) = (len=%d, has=%v, [%d,%d], %v)", len(droppedData), hasRecs, minI, maxI, err)
	}
}

func TestSelectGeometricCompactionRapidProperties(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		count := rapid.IntRange(0, 10).Draw(rt, "count")
		factor := rapid.IntRange(1, 8).Draw(rt, "factor")
		infos := make([]CompactionTableInfo, count)
		for i := range count {
			adj := rapid.Int64Range(1, 10_000).Draw(rt, "adj")
			infos[i] = CompactionTableInfo{
				Name:     fmt.Sprintf("t%d.ref", i),
				Version:  FormatVersionSHA1,
				ByteSize: adj + 92,
			}
		}

		sel, err := SelectGeometricCompaction(ctx, object.SHA1, infos, factor)
		if err != nil {
			rt.Fatalf("SelectGeometricCompaction: %v", err)
		}
		if len(sel.Observations) != count {
			rt.Fatalf("observations len = %d, want %d", len(sel.Observations), count)
		}
		if count < 2 && sel.Selected {
			rt.Fatalf("selected range on %d tables: %+v", count, sel)
		}
		if sel.Selected {
			if sel.Start < 0 || sel.End > count || sel.End-sel.Start < 2 {
				rt.Fatalf("invalid selected range [%d, %d) for count %d", sel.Start, sel.End, count)
			}
			// Every newer adjacent pair after sel.End-1 already satisfies geometric decay.
			for k := sel.End; k < count; k++ {
				if uint64(infos[k-1].ByteSize) < uint64(factor)*uint64(infos[k].ByteSize) {
					rt.Fatalf("uncompacted newer violation at %d after selected [%d,%d)", k, sel.Start, sel.End)
				}
			}
			// If Start > 0, the preceding table satisfies size[Start-1] >= factor * sum(size[Start:End]).
			if sel.Start > 0 {
				var sum uint64
				for k := sel.Start; k < sel.End; k++ {
					sum += uint64(infos[k].ByteSize)
				}
				if uint64(infos[sel.Start-1].ByteSize) < uint64(factor)*sum {
					rt.Fatalf("preceding table %d (%d) violates ratio %d * %d after [%d,%d)", sel.Start-1, infos[sel.Start-1].ByteSize, factor, sum, sel.Start, sel.End)
				}
			}
		} else {
			// No selection implies every adjacent pair already satisfies size[k-1] >= factor * size[k].
			for k := 1; k < count; k++ {
				if uint64(infos[k-1].ByteSize) < uint64(factor)*uint64(infos[k].ByteSize) {
					rt.Fatalf("missed geometric violation at %d (%d < %d*%d)", k, infos[k-1].ByteSize, factor, infos[k].ByteSize)
				}
			}
		}
	})
}
