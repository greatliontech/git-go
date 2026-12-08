package bitmap_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPackAndMIDXPositionSpace(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-pack-order",
		"REQ-bitmap-midx-order",
		"REQ-bitmap-midx-layer-order",
		"REQ-bitmap-btmp",
	)

	// Enum Valid/String checks.
	if !bitmap.TrustVerified.Valid() || !bitmap.TrustNativeChecksum.Valid() || bitmap.TrustMode(99).Valid() {
		t.Fatal("unexpected TrustMode.Valid behavior")
	}
	if !bitmap.DamageFallback.Valid() || !bitmap.DamageError.Valid() || bitmap.DamagePolicy(99).Valid() {
		t.Fatal("unexpected DamagePolicy.Valid behavior")
	}
	if bitmap.TrustVerified.String() != "verified" || bitmap.DamageError.String() != "error" {
		t.Fatal("unexpected enum String values")
	}

	// Refusal on nil inputs or missing MIDX reverse mapping.
	if _, err := bitmap.NewPackPositionSpace(nil); !errors.Is(err, bitmap.ErrWritingRefused) {
		t.Fatalf("NewPackPositionSpace(nil) = %v, want ErrWritingRefused", err)
	}
	if _, err := bitmap.NewMIDXPositionSpace(nil, nil); !errors.Is(err, bitmap.ErrWritingRefused) {
		t.Fatalf("NewMIDXPositionSpace(nil) = %v, want ErrWritingRefused", err)
	}
	if _, err := bitmap.NewMIDXChainPositionSpace(nil); !errors.Is(err, bitmap.ErrWritingRefused) {
		t.Fatalf("NewMIDXChainPositionSpace(nil) = %v, want ErrWritingRefused", err)
	}

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			// 1. Single-pack offset order vs lexicographic ID order.
			// Deliberately place highest hex ID at smallest pack offset so bit 0 != index 0!
			idHigh := makeSyntheticID(t, format, 0xf0, 1)
			idMid := makeSyntheticID(t, format, 0x80, 2)
			idLow := makeSyntheticID(t, format, 0x10, 3)

			idx, packSpace := buildPackIndexAndSpace(t, format, []object.ID{idHigh, idMid, idLow}, 0xaa)
			if packSpace.Kind() != bitmap.TargetPack || packSpace.NumLayers() != 1 || packSpace.TotalCount() != 3 {
				t.Fatalf("unexpected packSpace metadata: kind=%v layers=%d count=%d", packSpace.Kind(), packSpace.NumLayers(), packSpace.TotalCount())
			}

			// Offset order: bit 0 = idHigh, bit 1 = idMid, bit 2 = idLow.
			// Lexicographic order: idx 0 = idLow, idx 1 = idMid, idx 2 = idHigh.
			for wantBit, id := range []object.ID{idHigh, idMid, idLow} {
				gotBit, ok := packSpace.BitPosition(id)
				if !ok || gotBit != uint32(wantBit) {
					t.Fatalf("BitPosition(%s) = (%d, %v), want (%d, true)", id, gotBit, ok, wantBit)
				}
				gotID, ok := packSpace.IDAtBit(uint32(wantBit))
				if !ok || gotID != id {
					t.Fatalf("IDAtBit(%d) = (%s, %v), want (%s, true)", wantBit, gotID, ok, id)
				}
			}
			for wantIdx, id := range []object.ID{idLow, idMid, idHigh} {
				gotIdx, ok := packSpace.IndexPosition(id)
				if !ok || gotIdx != uint32(wantIdx) {
					t.Fatalf("IndexPosition(%s) = (%d, %v), want (%d, true)", id, gotIdx, ok, wantIdx)
				}
			}

			// Valid .rev sidecar on pack agrees; corrupted .rev fails with CorruptError.
			revBytes, err := pack.EncodeReverseIndex(idx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := bitmap.NewPackPositionSpaceWithReverse(idx, revBytes); err != nil {
				t.Fatalf("NewPackPositionSpaceWithReverse valid: %v", err)
			}
			badRev := slices.Clone(revBytes)
			badRev[len(badRev)-1] ^= 0xff
			if _, err := bitmap.NewPackPositionSpaceWithReverse(idx, badRev); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("NewPackPositionSpaceWithReverse corrupt = %v, want ErrCorrupt", err)
			}

			// 2. MIDX without RIDX or .rev refuses with ErrWritingRefused.
			plainMIDX, _ := buildMIDXLayerWithChunks(
				t,
				format,
				[]string{"pack-a.idx", "pack-b.idx"},
				[]midx.Entry{
					{ID: idLow, PackIndex: 0, Offset: 100},
					{ID: idHigh, PackIndex: 1, Offset: 64},
				},
				1,
				0,
				false,
				false,
				false,
			)
			if _, err := bitmap.NewMIDXPositionSpace(plainMIDX, nil); !errors.Is(err, bitmap.ErrWritingRefused) {
				t.Fatalf("MIDX without reverse mapping = %v, want ErrWritingRefused", err)
			}

			// 3. Two-layer incremental MIDX chain:
			// Layer 0 (3 objects, embedded RIDX + BTMP, preferred pack 1)
			// Layer 1 (2 objects, .rev sidecar + BTMP, preferred pack 0, preceding = 3)
			l0Entries := []midx.Entry{
				{ID: idLow, PackIndex: 0, Offset: 200},
				{ID: idMid, PackIndex: 1, Offset: 128},
				{ID: idHigh, PackIndex: 1, Offset: 64},
			}
			l0MIDX, _ := buildMIDXLayerWithChunks(
				t, format,
				[]string{"pack-0.idx", "pack-1.idx"},
				l0Entries, 1, 0,
				true, true, false,
			)

			idTipA := makeSyntheticID(t, format, 0x30, 4)
			idTipB := makeSyntheticID(t, format, 0xb0, 5)
			l1Entries := []midx.Entry{
				{ID: idTipA, PackIndex: 1, Offset: 96},
				{ID: idTipB, PackIndex: 0, Offset: 64},
			}
			l1MIDX, l1Rev := buildMIDXLayerWithChunks(
				t, format,
				[]string{"pack-2.idx", "pack-3.idx"},
				l1Entries, 0, 3,
				false, true, true,
			)

			chainSpace, err := bitmap.NewMIDXChainPositionSpace([]bitmap.MIDXLayerInput{
				{MIDX: l0MIDX, Location: "layer0.midx"},
				{MIDX: l1MIDX, RevBytes: l1Rev, Location: "layer1.midx"},
			})
			if err != nil {
				t.Fatalf("NewMIDXChainPositionSpace: %v", err)
			}
			if chainSpace.NumLayers() != 2 || chainSpace.TotalCount() != 5 || chainSpace.TargetChecksum() != l1MIDX.Checksum {
				t.Fatalf("unexpected chainSpace metadata: layers=%d count=%d", chainSpace.NumLayers(), chainSpace.TotalCount())
			}

			// Layer 0 preferred pack 1 (idHigh@64 -> bit 0, idMid@128 -> bit 1), then pack 0 (idLow@200 -> bit 2).
			// Layer 1 preferred pack 0 (idTipB@64 -> bit 3), then pack 1 (idTipA@96 -> bit 4).
			wantBitOrder := []object.ID{idHigh, idMid, idLow, idTipB, idTipA}
			for bit, wantID := range wantBitOrder {
				gotID, ok := chainSpace.IDAtBit(uint32(bit))
				if !ok || gotID != wantID {
					t.Fatalf("chain IDAtBit(%d) = (%s, %v), want %s", bit, gotID, ok, wantID)
				}
				gotBit, ok := chainSpace.BitPosition(wantID)
				if !ok || gotBit != uint32(bit) {
					t.Fatalf("chain BitPosition(%s) = (%d, %v), want %d", wantID, gotBit, ok, bit)
				}
				idxPos, ok := chainSpace.IndexPositionForBit(uint32(bit))
				if !ok {
					t.Fatalf("IndexPositionForBit(%d) failed", bit)
				}
				roundBit, ok := chainSpace.BitPositionForIndex(idxPos)
				if !ok || roundBit != uint32(bit) {
					t.Fatalf("BitPositionForIndex(%d) = %d, want %d", idxPos, roundBit, bit)
				}
			}
		})
	}
}

func TestPositionSpaceBijectionProperty(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 24).Draw(rt, "n")
		ids := make([]object.ID, n)
		for i := range n {
			b0 := byte(rapid.Uint8().Draw(rt, "b0"))
			ids[i] = makeSyntheticID(t, object.SHA1, b0, uint32(i+1))
		}
		_, space := buildPackIndexAndSpace(t, object.SHA1, ids, 0x77)
		for pos := uint32(0); pos < uint32(n); pos++ {
			id, ok := space.IDAtBit(pos)
			if !ok || id != ids[pos] {
				rt.Fatalf("IDAtBit(%d) = %s, want %s", pos, id, ids[pos])
			}
			gotBit, ok := space.BitPosition(id)
			if !ok || gotBit != pos {
				rt.Fatalf("BitPosition(%s) = %d, want %d", id, gotBit, pos)
			}
			idxPos, ok := space.IndexPosition(id)
			if !ok {
				rt.Fatalf("IndexPosition(%s) failed", id)
			}
			idFromIdx, ok := space.IDAtIndex(idxPos)
			if !ok || idFromIdx != id {
				rt.Fatalf("IDAtIndex(%d) = %s, want %s", idxPos, idFromIdx, id)
			}
		}
	})
}

type stubMIDXPackHandleNoChecksum struct {
	name string
}

func (h stubMIDXPackHandleNoChecksum) Name() string { return h.name }
func (h stubMIDXPackHandleNoChecksum) LookupByOffset(uint64) (uint32, pack.IndexEntry, bool) {
	return 0, pack.IndexEntry{}, false
}
func (h stubMIDXPackHandleNoChecksum) HeaderAtOffsetForID(context.Context, uint64, object.ID) (object.Kind, uint64, error) {
	return object.KindInvalid, 0, object.ErrNotFound
}
func (h stubMIDXPackHandleNoChecksum) OpenAtOffsetForID(context.Context, uint64, object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	return object.KindInvalid, 0, nil, object.ErrNotFound
}

type stubMIDXPackHandleWithChecksum struct {
	stubMIDXPackHandleNoChecksum
	checksum object.ID
}

func (h stubMIDXPackHandleWithChecksum) PackChecksum() object.ID { return h.checksum }

func TestHasAllMIDXPacksRequiresMatchingTrailerChecksums(t *testing.T) {
	t.Parallel()
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			sumA := makeSyntheticID(t, format, 0x11, 1)
			sumB := makeSyntheticID(t, format, 0x22, 2)
			wrongSum := makeSyntheticID(t, format, 0x99, 9)

			idA := makeSyntheticID(t, format, 0x31, 3)
			idB := makeSyntheticID(t, format, 0x41, 4)

			pnA := "pack-" + sumA.String() + ".idx"
			pnB := "pack-" + sumB.String() + ".idx"
			decCanonical, _ := buildMIDXLayerWithChunks(
				t, format,
				[]string{pnA, pnB},
				[]midx.Entry{
					{ID: idA, PackIndex: 0, Offset: 64},
					{ID: idB, PackIndex: 1, Offset: 64},
				},
				0, 0, true, false, false,
			)
			spaceCanonical, err := bitmap.NewMIDXPositionSpace(decCanonical, nil)
			if err != nil {
				t.Fatalf("NewMIDXPositionSpace: %v", err)
			}

			// 1. All packs present with matching PackChecksum() -> true.
			okHandles := []midx.PackHandle{
				stubMIDXPackHandleWithChecksum{stubMIDXPackHandleNoChecksum{name: pnA}, sumA},
				stubMIDXPackHandleWithChecksum{stubMIDXPackHandleNoChecksum{name: pnB}, sumB},
			}
			if !spaceCanonical.HasAllMIDXPacks(okHandles) {
				t.Fatal("HasAllMIDXPacks(matching pack-<checksum>.idx handles) = false, want true")
			}

			// 2. Handle lacking PackChecksum() -> false.
			if spaceCanonical.HasAllMIDXPacks([]midx.PackHandle{
				stubMIDXPackHandleNoChecksum{name: pnA},
				stubMIDXPackHandleWithChecksum{stubMIDXPackHandleNoChecksum{name: pnB}, sumB},
			}) {
				t.Fatal("HasAllMIDXPacks(handle without PackChecksum) = true, want false")
			}

			// 3. Mismatched PackChecksum() or unset PackChecksum() -> false.
			if spaceCanonical.HasAllMIDXPacks([]midx.PackHandle{
				stubMIDXPackHandleWithChecksum{stubMIDXPackHandleNoChecksum{name: pnA}, wrongSum},
				stubMIDXPackHandleWithChecksum{stubMIDXPackHandleNoChecksum{name: pnB}, sumB},
			}) {
				t.Fatal("HasAllMIDXPacks(mismatched checksum) = true, want false")
			}
			if spaceCanonical.HasAllMIDXPacks([]midx.PackHandle{
				stubMIDXPackHandleWithChecksum{stubMIDXPackHandleNoChecksum{name: pnA}, object.ID{}},
				stubMIDXPackHandleWithChecksum{stubMIDXPackHandleNoChecksum{name: pnB}, sumB},
			}) {
				t.Fatal("HasAllMIDXPacks(unset checksum) = true, want false")
			}

			// 4. Custom non-pack-<hex>.idx stems in MIDX PNAM -> false even when PackChecksum() is implemented.
			for _, customName := range []string{"custom.idx", "pack-short.idx"} {
				decCustom, _ := buildMIDXLayerWithChunks(
					t, format,
					[]string{customName},
					[]midx.Entry{{ID: idA, PackIndex: 0, Offset: 64}},
					0, 0, true, false, false,
				)
				spaceCustom, err := bitmap.NewMIDXPositionSpace(decCustom, nil)
				if err != nil {
					t.Fatalf("NewMIDXPositionSpace(%s): %v", customName, err)
				}
				if spaceCustom.HasAllMIDXPacks([]midx.PackHandle{
					stubMIDXPackHandleWithChecksum{stubMIDXPackHandleNoChecksum{name: customName}, sumA},
				}) {
					t.Fatalf("HasAllMIDXPacks(%s) = true, want false", customName)
				}
			}

			// 5. Pack PositionSpace and nil PositionSpace -> false.
			_, packSpace := buildPackIndexAndSpace(t, format, []object.ID{idA}, 0x55)
			if packSpace.HasAllMIDXPacks(okHandles) || (*bitmap.PositionSpace)(nil).HasAllMIDXPacks(okHandles) {
				t.Fatal("HasAllMIDXPacks on TargetPack or nil space = true, want false")
			}
		})
	}
}
