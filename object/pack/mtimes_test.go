package pack_test

import (
	"bytes"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"pgregory.net/rapid"
)

func TestMtimesCodecAndClamp(t *testing.T) {
	t.Parallel()

	if got := pack.ClampMtimeSeconds(time.Unix(-100, 0)); got != 0 {
		t.Fatalf("ClampMtimeSeconds(-100) = %d, want 0", got)
	}
	if got := pack.ClampMtimeSeconds(time.Unix(100, 1)); got != 101 {
		t.Fatalf("ClampMtimeSeconds(100.000000001) = %d, want 101", got)
	}
	if got := pack.ClampMtimeSeconds(time.Unix(int64(math.MaxUint32)+500, 0)); got != math.MaxUint32 {
		t.Fatalf("ClampMtimeSeconds(>MaxUint32) = %d, want MaxUint32", got)
	}

	if _, err := pack.EncodeMtimes(nil, nil, time.Unix(0, 0)); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for nil PackIndex, got %v", err)
	}
	if _, err := pack.DecodeMtimes(nil, nil); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for nil PackIndex, got %v", err)
	}

	idA, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x01}, 20))
	idB, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x02}, 20))
	packSum, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0xee}, 20))
	idxBytes, _ := pack.EncodeIndexV2(object.SHA1, []pack.IndexEntry{
		{ID: idA, Offset: 12, HasCRC32: true},
		{ID: idB, Offset: 48, HasCRC32: true},
	}, packSum)
	idx, _ := pack.DecodeIndex(object.SHA1, idxBytes)

	mtBytes, err := pack.EncodeMtimes(idx, map[object.ID]time.Time{
		idA: time.Unix(1700000010, 5),
	}, time.Unix(1700000000, 0))
	if err != nil {
		t.Fatalf("EncodeMtimes: %v", err)
	}
	got, err := pack.DecodeMtimes(idx, mtBytes)
	if err != nil || !slices.Equal(got, []uint32{1700000011, 1700000000}) {
		t.Fatalf("DecodeMtimes = (%v, %v), want ([1700000011 1700000000], nil)", got, err)
	}

	corrupt := slices.Clone(mtBytes)
	corrupt[0] = 'X'
	if _, err := pack.DecodeMtimes(idx, corrupt); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("expected ErrInvalidPack for corrupt magic, got %v", err)
	}
}

func TestRapidMtimesRoundTrip(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		n := rapid.IntRange(0, 10).Draw(rt, "n")
		entries := make([]pack.IndexEntry, 0, n)
		ages := make(map[object.ID]time.Time, n)
		seen := make(map[object.ID]bool, n)
		for i := range n {
			raw := rapid.SliceOfN(rapid.Byte(), format.RawSize(), format.RawSize()).Draw(rt, "raw")
			raw[0] |= 1
			id, _ := object.IDFromRawBytes(format, raw)
			if seen[id] {
				continue
			}
			seen[id] = true
			entries = append(entries, pack.IndexEntry{ID: id, Offset: uint64(12 + i*32), HasCRC32: true})
			sec := rapid.Int64Range(-10, int64(math.MaxUint32)+10).Draw(rt, "sec")
			nsec := rapid.Int64Range(0, 999_999_999).Draw(rt, "nsec")
			ages[id] = time.Unix(sec, nsec)
		}
		packSum, _ := object.IDFromRawBytes(format, bytes.Repeat([]byte{0xef}, format.RawSize()))
		idxBytes, _ := pack.EncodeIndexV2(format, entries, packSum)
		idx, _ := pack.DecodeIndex(format, idxBytes)

		defAge := time.Unix(1700000000, 0)
		mtBytes, err := pack.EncodeMtimes(idx, ages, defAge)
		if err != nil {
			rt.Fatal(err)
		}
		got, err := pack.DecodeMtimes(idx, mtBytes)
		if err != nil || len(got) != len(idx.Entries) {
			rt.Fatalf("DecodeMtimes err=%v len=%d", err, len(got))
		}
		for i, e := range idx.Entries {
			want := pack.ClampMtimeSeconds(ages[e.ID])
			if got[i] != want {
				rt.Fatalf("entry %d mtime = %d, want %d", i, got[i], want)
			}
		}
	})
}
