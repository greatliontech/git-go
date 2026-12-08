package midx_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"pgregory.net/rapid"
)

func TestMIDXChainLocationsAndRepackBatch(t *testing.T) {
	t.Parallel()
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		mkID := func(b byte) object.ID {
			raw := bytes.Repeat([]byte{b}, format.RawSize())
			id, err := object.IDFromRawBytes(format, raw)
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		chainIDs := []object.ID{mkID(0x01), mkID(0x02), mkID(0x03)}
		chainBytes := midx.FormatChain(chainIDs)
		if strings.ToLower(string(chainBytes)) != string(chainBytes) {
			t.Fatalf("FormatMIDXChain must emit lowercase hex: %q", string(chainBytes))
		}
		parsedChain, err := midx.ParseChain(format, chainBytes)
		if err != nil || !slices.Equal(parsedChain, chainIDs) {
			t.Fatalf("ParseMIDXChain = (%v, %v), want (%v, nil)", parsedChain, err, chainIDs)
		}
		emptyChain, err := midx.ParseChain(format, nil)
		if err != nil || len(emptyChain) != 0 {
			t.Fatalf("ParseMIDXChain(empty) = (%v, %v)", emptyChain, err)
		}
		if _, err := midx.ParseChain(format, []byte("short\n")); !errors.Is(err, pack.ErrInvalid) {
			t.Fatalf("ParseMIDXChain(short) = %v, want ErrInvalidPack", err)
		}
	}

	mkID := func(b byte) object.ID {
		id, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{b}, 20))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	idSharedPref := mkID(0x01)
	idSharedMtime := mkID(0x02)
	idSharedTie := mkID(0x03)
	idExcluded := mkID(0x04)

	tOld := time.Unix(1700000000, 0)
	tNew := time.Unix(1700000100, 0)

	candidates := []midx.PackCandidate{
		{
			IdxName: "pack-cccc.idx",
			Mtime:   tOld,
			Entries: []pack.IndexEntry{
				{ID: idSharedPref, Offset: 100},
				{ID: idSharedMtime, Offset: 200},
			},
		},
		{
			IdxName: "pack-bbbb.idx",
			Mtime:   tNew,
			Entries: []pack.IndexEntry{
				{ID: idSharedPref, Offset: 300},
				{ID: idSharedMtime, Offset: 400},
				{ID: idSharedTie, Offset: 500},
				{ID: idExcluded, Offset: 600},
			},
		},
		{
			IdxName: "pack-aaaa.idx",
			Mtime:   tNew,
			Entries: []pack.IndexEntry{
				{ID: idSharedTie, Offset: 700},
			},
		},
	}

	packNames, entries, prefIdx, err := midx.SelectLocations(
		candidates,
		midx.Version1,
		"pack-cccc.pack",
		true,
		map[object.ID]struct{}{idExcluded: {}},
	)
	if err != nil {
		t.Fatalf("SelectMIDXLocations: %v", err)
	}
	if !slices.Equal(packNames, []string{"pack-aaaa.idx", "pack-bbbb.idx", "pack-cccc.idx"}) || prefIdx != 2 {
		t.Fatalf("packNames=%v prefIdx=%d", packNames, prefIdx)
	}
	if len(entries) != 3 {
		t.Fatalf("entries len = %d, want 3 (idExcluded omitted)", len(entries))
	}
	if entries[0].ID != idSharedPref || entries[0].PackIndex != 2 || entries[0].Offset != 100 {
		t.Fatalf("idSharedPref selection = %+v, want PackIndex=2 Offset=100", entries[0])
	}
	if entries[1].ID != idSharedMtime || entries[1].PackIndex != 2 || entries[1].Offset != 200 {
		t.Fatalf("idSharedMtime selection = %+v, want PackIndex=2 Offset=200", entries[1])
	}
	if entries[2].ID != idSharedTie || entries[2].PackIndex != 0 || entries[2].Offset != 700 {
		t.Fatalf("idSharedTie selection = %+v, want PackIndex=0 Offset=700", entries[2])
	}

	_, entriesNoPref, noPrefIdx, err := midx.SelectLocations(candidates, midx.Version1, "", false, nil)
	if err != nil || noPrefIdx != -1 {
		t.Fatalf("SelectMIDXLocations(noPref): idx=%d err=%v", noPrefIdx, err)
	}
	if entriesNoPref[1].ID != idSharedMtime || entriesNoPref[1].PackIndex != 1 || entriesNoPref[1].Offset != 400 {
		t.Fatalf("idSharedMtime without preferred pack = %+v, want PackIndex=1 Offset=400", entriesNoPref[1])
	}

	repackCands := []midx.RepackCandidate{
		{IdxName: "pack-keep.idx", Mtime: tOld, EntryCount: 10, SelectedCount: 10, PackBytes: 1000, Keep: true},
		{IdxName: "pack-cruft.idx", Mtime: tOld, EntryCount: 10, SelectedCount: 10, PackBytes: 1000, Cruft: true},
		{IdxName: "pack-huge.idx", Mtime: tOld, EntryCount: 10, SelectedCount: 10, PackBytes: 50000},
		{IdxName: "pack-p2.idx", Mtime: tNew, EntryCount: 10, SelectedCount: 5, PackBytes: 4000},
		{IdxName: "pack-p1.idx", Mtime: tOld, EntryCount: 10, SelectedCount: 10, PackBytes: 3000},
	}
	batchAll := midx.SelectRepackBatch(repackCands, 0)
	if !slices.Equal(batchAll, []string{"pack-huge.idx", "pack-p1.idx", "pack-p2.idx"}) {
		t.Fatalf("SelectMIDXRepackBatch(budget=0) = %v", batchAll)
	}
	batchBudget := midx.SelectRepackBatch(repackCands, 6000)
	if !slices.Equal(batchBudget, []string{"pack-p1.idx", "pack-p2.idx"}) {
		t.Fatalf("SelectMIDXRepackBatch(budget=6000) = %v, want [pack-p1.idx pack-p2.idx]", batchBudget)
	}
	batchCross := midx.SelectRepackBatch(repackCands, 3500)
	if !slices.Equal(batchCross, []string{"pack-p1.idx", "pack-p2.idx"}) {
		t.Fatalf("SelectMIDXRepackBatch(budget=3500) = %v, want [pack-p1.idx pack-p2.idx]", batchCross)
	}
	if batchTooSmall := midx.SelectRepackBatch(repackCands, 2500); batchTooSmall != nil {
		t.Fatalf("SelectMIDXRepackBatch(budget=2500) = %v, want nil (<2 packs)", batchTooSmall)
	}

	// 64-bit PackBytes >= 2^50 and batchSize == math.MaxUint64 must not overflow uint64 arithmetic.
	const overMaxInt = uint64(1)<<63 + 1024
	largeCands := []midx.RepackCandidate{
		{IdxName: "pack-1.idx", Mtime: tOld, EntryCount: 1, SelectedCount: 1, PackBytes: overMaxInt},
		{IdxName: "pack-2.idx", Mtime: tNew, EntryCount: 1, SelectedCount: 1, PackBytes: 2048},
	}
	if got := midx.SelectRepackBatch(largeCands, 4096); got != nil {
		t.Fatalf("SelectRepackBatch(overMaxInt under small budget) = %v, want nil (no 64-bit wraparound)", got)
	}
	if got := midx.SelectRepackBatch(largeCands, ^uint64(0)); !slices.Equal(got, []string{"pack-1.idx", "pack-2.idx"}) {
		t.Fatalf("SelectRepackBatch(MaxUint64) = %v, want [pack-1.idx pack-2.idx]", got)
	}

	// Exact nearest-integer rational scaling: 1 of 100000 selected in a 100000-byte pack
	// contributes exactly 1 byte (would underflow to 0 under 14-bit fixed-point), and
	// 2 of 3 selected in a 10-byte pack rounds to 7 (skipping under budget=7, selecting under budget=8).
	smallRatioCands := []midx.RepackCandidate{
		{IdxName: "pack-a.idx", Mtime: tOld, EntryCount: 100000, SelectedCount: 1, PackBytes: 100000},
		{IdxName: "pack-b.idx", Mtime: tNew, EntryCount: 100000, SelectedCount: 1, PackBytes: 100000},
	}
	if got := midx.SelectRepackBatch(smallRatioCands, 1); got != nil {
		t.Fatalf("SelectRepackBatch(exact 1B vs budget=1) = %v, want nil", got)
	}
	if got := midx.SelectRepackBatch(smallRatioCands, 2); !slices.Equal(got, []string{"pack-a.idx", "pack-b.idx"}) {
		t.Fatalf("SelectRepackBatch(exact 1B+1B vs budget=2) = %v, want [pack-a.idx pack-b.idx]", got)
	}
	roundCands := []midx.RepackCandidate{
		{IdxName: "pack-r1.idx", Mtime: tOld, EntryCount: 3, SelectedCount: 2, PackBytes: 10}, // round(20/3) = 7
		{IdxName: "pack-r2.idx", Mtime: tNew, EntryCount: 3, SelectedCount: 1, PackBytes: 10}, // round(10/3) = 3
	}
	if got := midx.SelectRepackBatch(roundCands, 7); got != nil {
		t.Fatalf("SelectRepackBatch(round 7 skipped at budget=7) = %v, want nil", got)
	}
	if got := midx.SelectRepackBatch(roundCands, 8); !slices.Equal(got, []string{"pack-r1.idx", "pack-r2.idx"}) {
		t.Fatalf("SelectRepackBatch(round 7+3 at budget=8) = %v, want [pack-r1.idx pack-r2.idx]", got)
	}

	// Exact half-up tie: round(1 * 1 / 2) = 1 (skipped under budget=1, selected under budget=2).
	halfUpCands := []midx.RepackCandidate{
		{IdxName: "pack-h1.idx", Mtime: tOld, EntryCount: 2, SelectedCount: 1, PackBytes: 1},
		{IdxName: "pack-h2.idx", Mtime: tNew, EntryCount: 2, SelectedCount: 1, PackBytes: 1},
	}
	if got := midx.SelectRepackBatch(halfUpCands, 1); got != nil {
		t.Fatalf("SelectRepackBatch(half-up tie 1 vs budget=1) = %v, want nil", got)
	}
	if got := midx.SelectRepackBatch(halfUpCands, 2); !slices.Equal(got, []string{"pack-h1.idx", "pack-h2.idx"}) {
		t.Fatalf("SelectRepackBatch(half-up tie 1+1 vs budget=2) = %v, want [pack-h1.idx pack-h2.idx]", got)
	}

	// Full 128-bit multiplication/division path (SelectedCount < EntryCount with hi > 0):
	// (MaxUint64 - 1) * MaxUint64 / MaxUint64 == MaxUint64 - 1 without overflow or panic.
	mul128Cands := []midx.RepackCandidate{
		{IdxName: "pack-hi1.idx", Mtime: tOld, EntryCount: math.MaxUint64, SelectedCount: math.MaxUint64 - 1, PackBytes: math.MaxUint64},
		{IdxName: "pack-hi2.idx", Mtime: tNew, EntryCount: math.MaxUint64, SelectedCount: 1, PackBytes: math.MaxUint64},
	}
	if got := midx.SelectRepackBatch(mul128Cands, math.MaxUint64-1); got != nil {
		t.Fatalf("SelectRepackBatch(128-bit exact MaxUint64-1 skipped at equal budget) = %v, want nil", got)
	}
	if got := midx.SelectRepackBatch(mul128Cands, math.MaxUint64); !slices.Equal(got, []string{"pack-hi1.idx", "pack-hi2.idx"}) {
		t.Fatalf("SelectRepackBatch(128-bit MaxUint64-1 + 1 at budget=MaxUint64) = %v, want [pack-hi1.idx pack-hi2.idx]", got)
	}
}

func TestMIDXChainRoundTripProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 12).Draw(rt, "n")
		ids := make([]object.ID, 0, n)
		for i := range n {
			raw := rapid.SliceOfN(rapid.Byte(), 20, 20).Draw(rt, fmt.Sprintf("id-%d", i))
			id, err := object.IDFromRawBytes(object.SHA1, raw)
			if err != nil {
				rt.Fatal(err)
			}
			ids = append(ids, id)
		}
		formatted := midx.FormatChain(ids)
		got, err := midx.ParseChain(object.SHA1, formatted)
		if err != nil {
			rt.Fatalf("ParseMIDXChain: %v", err)
		}
		if !slices.Equal(got, ids) {
			rt.Fatalf("got %v, want %v", got, ids)
		}
	})
}
