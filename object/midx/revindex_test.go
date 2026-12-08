package midx_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"pgregory.net/rapid"
)

func TestMIDXReverseIndexAndChainCodec(t *testing.T) {
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			mkID := func(b byte) object.ID {
				raw := bytes.Repeat([]byte{b}, format.RawSize())
				id, err := object.IDFromRawBytes(format, raw)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			entries := []midx.Entry{
				{ID: mkID(0x10), PackIndex: 0, Offset: 200},
				{ID: mkID(0x20), PackIndex: 1, Offset: 50},
				{ID: mkID(0x30), PackIndex: 1, Offset: 100},
				{ID: mkID(0x40), PackIndex: 0, Offset: 40},
			}
			midxSum := mkID(0xaa)

			const preceding = 7
			revBytes, err := midx.EncodeReverseIndex(format, entries, 1, preceding, midxSum)
			if err != nil {
				t.Fatalf("EncodeMIDXReverseIndex: %v", err)
			}
			gotOrder, err := midx.DecodeReverseIndex(format, revBytes, uint32(len(entries)), preceding, midxSum)
			if err != nil {
				t.Fatalf("DecodeMIDXReverseIndex: %v", err)
			}
			if !slices.Equal(gotOrder, []uint32{1, 2, 3, 0}) {
				t.Fatalf("gotOrder = %v, want [1 2 3 0]", gotOrder)
			}

			if _, err := midx.DecodeReverseIndex(format, revBytes, uint32(len(entries)), preceding, mkID(0xbb)); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("expected ErrInvalidPack on wrong MIDX checksum, got %v", err)
			}
			if _, err := midx.DecodeReverseIndex(format, revBytes, uint32(len(entries)), preceding+2, midxSum); !errors.Is(err, pack.ErrInvalid) {
				t.Fatalf("expected ErrInvalidPack on out-of-range precedingObjectCount, got %v", err)
			}
		})
	}

	var statusRep object.VerifyReport
	statusRep.Findings = []object.VerificationFinding{
		{Status: object.StatusChecked},
		{Status: object.StatusUnavailable},
		{Status: object.StatusConcurrentlyReplaced},
	}
	if !statusRep.OK() {
		t.Fatal("verify.VerifyReport with non-damaged findings should report OK() == true")
	}
	statusRep.Findings = append(statusRep.Findings, object.VerificationFinding{Status: object.StatusDamaged})
	if statusRep.OK() {
		t.Fatal("verify.VerifyReport with StatusDamaged finding should report OK() == false")
	}
}

func TestMIDXReverseIndexRoundTripProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 20).Draw(rt, "n")
		packCount := rapid.IntRange(1, 4).Draw(rt, "packCount")
		pref := rapid.IntRange(-1, packCount-1).Draw(rt, "pref")
		preceding := rapid.Uint32Range(0, 1000).Draw(rt, "preceding")

		var entries []midx.Entry
		usedOffsets := make(map[[2]uint64]bool)
		for i := range n {
			id, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{byte(i + 1)}, 20))
			if err != nil {
				rt.Fatal(err)
			}
			pIdx := uint32(rapid.IntRange(0, packCount-1).Draw(rt, fmt.Sprintf("p-%d", i)))
			off := rapid.Uint64Range(12, 100_000).Draw(rt, fmt.Sprintf("off-%d", i))
			for usedOffsets[[2]uint64{uint64(pIdx), off}] {
				off++
			}
			usedOffsets[[2]uint64{uint64(pIdx), off}] = true
			entries = append(entries, midx.Entry{ID: id, PackIndex: pIdx, Offset: off})
		}

		midxSum, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0xee}, 20))
		if err != nil {
			rt.Fatal(err)
		}
		encoded, err := midx.EncodeReverseIndex(object.SHA1, entries, pref, preceding, midxSum)
		if err != nil {
			rt.Fatalf("EncodeMIDXReverseIndex: %v", err)
		}
		got, err := midx.DecodeReverseIndex(object.SHA1, encoded, uint32(len(entries)), preceding, midxSum)
		if err != nil {
			rt.Fatalf("DecodeMIDXReverseIndex: %v", err)
		}
		want := midx.ComputeReverseOrder(entries, pref)
		if !slices.Equal(got, want) {
			rt.Fatalf("decoded order = %v, want %v", got, want)
		}
	})
}
