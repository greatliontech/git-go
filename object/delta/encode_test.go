package delta_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
	"pgregory.net/rapid"
)

func TestDeltaCodecAndNameHash(t *testing.T) {
	if _, _, _, err := delta.InspectSizes([]byte{0x00, 0x00, 0x00}, 0); !errors.Is(err, delta.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for 3-byte delta (< 4-byte minimum), got %v", err)
	}
	// Unterminated base varint.
	if _, _, _, err := delta.InspectSizes([]byte{0x80, 0x80, 0x80, 0x80}, 0); !errors.Is(err, delta.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for unterminated base varint, got %v", err)
	}
	// Unterminated nonzero result varint.
	if _, _, _, err := delta.InspectSizes([]byte{0x00, 0x81, 0x80, 0x80}, 0); !errors.Is(err, delta.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for unterminated nonzero result varint, got %v", err)
	}
	// Overflowing varint (> uint64).
	overflowDelta := []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x02, 0x00}
	if _, _, _, err := delta.InspectSizes(overflowDelta, 0); !errors.Is(err, delta.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for varint overflow, got %v", err)
	}

	// Redundant zero continuation bytes in varints + result size 0 ending at end of delta.
	validZeroResultDelta := []byte{0x80, 0x00, 0x80, 0x80}
	bSz, rSz, _, err := delta.InspectSizes(validZeroResultDelta, 0)
	if err != nil || bSz != 0 || rSz != 0 {
		t.Fatalf("expected (0, 0, nil) for zero-result unterminated varint at EOF, got (%d, %d, %v)", bSz, rSz, err)
	}
	outZero, err := delta.Apply(nil, validZeroResultDelta, 0, 0)
	if err != nil || len(outZero) != 0 {
		t.Fatalf("Apply zero result: out=%v err=%v", outZero, err)
	}

	// Base size mismatch.
	if _, err := delta.Apply([]byte("short"), []byte{0x10, 0x01, 0x01, 'a'}, 0, 0); !errors.Is(err, delta.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for base size mismatch, got %v", err)
	}
	// Result size limit exceeded.
	var dLimErr *delta.LimitExceededError
	if _, err := delta.Apply([]byte("abcd"), []byte{0x04, 0x04, 0x90, 0x04}, 20, 2); !errors.Is(err, delta.ErrLimitExceeded) || !errors.As(err, &dLimErr) || dLimErr.Offset != 20 {
		t.Fatalf("expected ErrLimitExceeded with Offset=20, got %v (%+v)", err, dLimErr)
	}
	// Reserved instruction 0x00 must fail.
	if _, err := delta.Apply([]byte("abcd"), []byte{0x04, 0x01, 0x00, 0x00}, 0, 0); !errors.Is(err, delta.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for reserved 0x00 delta instruction, got %v", err)
	}
	// Add instruction exceeding delta payload or result size.
	if _, err := delta.Apply([]byte("abcd"), []byte{0x04, 0x05, 0x05, 'a'}, 0, 0); !errors.Is(err, delta.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for truncated literal add, got %v", err)
	}
	if _, err := delta.Apply([]byte("abcd"), []byte{0x04, 0x01, 0x02, 'a', 'b'}, 0, 0); !errors.Is(err, delta.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for literal add exceeding result size, got %v", err)
	}
	// Copy instruction out of base bounds or exceeding result size.
	if _, err := delta.Apply([]byte("abcd"), []byte{0x04, 0x04, 0x91, 0x02, 0x04}, 0, 0); !errors.Is(err, delta.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for copy out of base bounds, got %v", err)
	}
	if _, err := delta.Apply([]byte("abcd"), []byte{0x04, 0x02, 0x90, 0x04}, 0, 0); !errors.Is(err, delta.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for copy exceeding result size, got %v", err)
	}
	// Copy size 0 means 0x10000 (65536) bytes.
	base64k := bytes.Repeat([]byte("A"), 0x10000)
	delta64k := []byte{0x80, 0x80, 0x04, 0x80, 0x80, 0x04, 0x80}
	res64k, err := delta.Apply(base64k, delta64k, 0, 0)
	if err != nil || !bytes.Equal(res64k, base64k) {
		t.Fatalf("expected 0x80 copy instruction to copy 0x10000 bytes, err=%v", err)
	}

	// Diff empty/maxSize boundary behavior.
	if got := delta.Diff(nil, []byte("abc"), 0); got != nil {
		t.Fatalf("expected nil Diff for empty src, got %x", got)
	}
	if got := delta.Diff([]byte("abc"), nil, 0); got != nil {
		t.Fatalf("expected nil Diff for empty trg, got %x", got)
	}
	if got := delta.Diff([]byte("0123456789abcdef"), []byte("0123456789abcdef"), -1); got != nil {
		t.Fatalf("expected nil Diff for negative maxSize, got %x", got)
	}
	shared := bytes.Repeat([]byte("0123456789abcdef"), 64)
	edited := append(bytes.Clone(shared[:512]), append([]byte("middle-edit"), shared[512:]...)...)
	fullDelta := delta.Diff(shared, edited, 0)
	if len(fullDelta) == 0 || len(fullDelta) >= 64 {
		t.Fatalf("expected compact delta, got len=%d", len(fullDelta))
	}
	if cut := delta.Diff(shared, edited, 1); cut != nil {
		t.Fatalf("expected nil Diff when maxSize=1 is exceeded, got len=%d", len(cut))
	}

	// Dense bucket decimation (>32 identical-hash anchors), backward extension across
	// unaligned insertions, >64KiB multi-chunk copies, and <8-byte tiny sources.
	bigBlock := make([]byte, 0, 70000)
	for i := range 8750 {
		// Distinct 8-byte blocks so the copy exceeds 0x10000 bytes (65536).
		bigBlock = append(bigBlock,
			byte(i), byte(i>>8), byte(i>>16), byte(i*31+7),
			byte(i*17+3), byte(i*13+5), byte(i*7+11), byte(i*5+13))
	}
	bigTarget := append([]byte("hdr"), append(bytes.Clone(bigBlock[3:]), []byte("trl")...)...)
	bigDelta := delta.Diff(bigBlock, bigTarget, 0)
	if len(bigDelta) == 0 || len(bigDelta) >= 64 {
		t.Fatalf("expected compact >64KiB delta, got len=%d", len(bigDelta))
	}
	if got, err := delta.Apply(bigBlock, bigDelta, 0, 0); err != nil || !bytes.Equal(got, bigTarget) {
		t.Fatalf("Apply(>64KiB delta): err=%v eq=%v", err, bytes.Equal(got, bigTarget))
	}

	// Repetitive source with alternating blocks triggers dense bucket decimation without slowdown.
	repSrc := bytes.Repeat([]byte("AAAABBBBCCCCDDDD"), 256)
	repTrg := append([]byte("X"), repSrc[5:len(repSrc)-7]...)
	repDelta := delta.Diff(repSrc, repTrg, 0)
	if len(repDelta) == 0 || len(repDelta) >= 32 {
		t.Fatalf("expected compact repetitive delta, got len=%d", len(repDelta))
	}
	if got, err := delta.Apply(repSrc, repDelta, 0, 0); err != nil || !bytes.Equal(got, repTrg) {
		t.Fatalf("Apply(repetitive delta): err=%v eq=%v", err, bytes.Equal(got, repTrg))
	}

	// Encode + Apply round-trip across empty, multi-byte varint empty-target, tiny (<8B), and multi-block inputs.
	cases := [][2][]byte{
		{nil, nil},
		{make([]byte, 128), nil},
		{nil, []byte("a")},
		{[]byte("a"), nil},
		{[]byte("a"), []byte("b")},
		{[]byte("tiny123"), []byte("tiny123")},
		{[]byte("0123456789abcdef0123456789abcdef"), []byte("prefix-0123456789abcdef0123456789abcdef-suffix")},
		{bytes.Repeat([]byte("pattern-12345678"), 200), append(bytes.Repeat([]byte("pattern-12345678"), 199), []byte("tail-diff")...)},
	}
	for i, tc := range cases {
		d := delta.Encode(tc[0], tc[1])
		if len(d) < delta.MinPayloadBytes {
			t.Fatalf("case %d: delta length %d < 4", i, len(d))
		}
		got, err := delta.Apply(tc[0], d, 0, 0)
		if err != nil || !bytes.Equal(got, tc[1]) {
			t.Fatalf("case %d: Apply round-trip failed: err=%v", i, err)
		}
	}

	// NameHashV1 wire semantics (used by .bitmap hash cache).
	if delta.NameHashV1("dir/file.go") != delta.NameHashV1("dir/ file.go \t\n\r\x00ignored") {
		t.Fatalf("NameHashV1 did not ignore git whitespace or stop at NUL")
	}
}

func TestSearchDelta(t *testing.T) {
	ctx := context.Background()

	// Invalid negative options must return ErrInvalidSearchOptions.
	for _, bad := range []delta.SearchOptions{
		{Window: -1, SearchSize: 1024},
		{Window: 10, Threads: -1, SearchSize: 1024},
		{Window: 10, SearchSize: -1},
		{Window: 10, SearchSize: 1024, WindowMemory: -1},
	} {
		if _, err := delta.Search(ctx, nil, bad); !errors.Is(err, delta.ErrInvalidSearchOptions) {
			t.Fatalf("Search(%+v) = %v, want ErrInvalidSearchOptions", bad, err)
		}
	}

	c1 := bytes.Repeat([]byte("shared-block-0123456789abcdef\n"), 20)
	c2 := append([]byte("shifted-header\n"), append(bytes.Clone(c1), []byte("extra line\n")...)...)
	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(c1))
	if err != nil {
		t.Fatalf("NewBlob b1: %v", err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(c2))
	if err != nil {
		t.Fatalf("NewBlob b2: %v", err)
	}

	if def := delta.DefaultSearchOptions(); def.Window != 10 || def.Threads != 1 || def.SearchSize != 512*1024*1024 || def.WindowMemory != 0 || def.Filter != nil {
		t.Fatalf("DefaultSearchOptions() = %+v", def)
	}

	entries := []delta.WindowEntry{
		{
			ID:   b1.ID(),
			Kind: object.KindBlob,
			Size: uint64(len(c1)),
			Load: delta.StaticWindowContent(c1),
		},
		{
			ID:   b2.ID(),
			Kind: object.KindBlob,
			Size: uint64(len(c2)),
			Load: delta.StaticWindowContent(c2),
		},
	}

	resSingle, err := delta.Search(ctx, entries, delta.DefaultSearchOptions())
	if err != nil || !bytes.Equal(resSingle[b2.ID()].Delta, func() []byte {
		r0, _ := delta.Search(ctx, entries, delta.SearchOptions{Window: 10, SearchSize: 1024 * 1024, Threads: 0})
		return r0[b2.ID()].Delta
	}()) {
		t.Fatalf("DefaultSearchOptions vs Threads=0 mismatch: err=%v res=%+v", err, resSingle)
	}

	res, err := delta.Search(ctx, entries, delta.SearchOptions{
		Window:     10,
		SearchSize: 1024 * 1024,
		Threads:    2,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	sr, ok := res[b2.ID()]
	if !ok || sr.BaseID != b1.ID() {
		t.Fatalf("expected b2 to delta against b1, got %+v", res)
	}
	applied, err := delta.Apply(c1, sr.Delta, 0, 0)
	if err != nil || !bytes.Equal(applied, c2) {
		t.Fatalf("Apply on Search result failed: err=%v", err)
	}

	// CandidateFilter rejecting b1 must prevent delta selection.
	resFiltered, err := delta.Search(ctx, entries, delta.SearchOptions{
		Window:     10,
		SearchSize: 1024 * 1024,
		Filter: delta.CandidateFilterFunc(func(targetID, baseID object.ID) bool {
			return false
		}),
	})
	if err != nil {
		t.Fatalf("Search filtered: %v", err)
	}
	if len(resFiltered) != 0 {
		t.Fatalf("expected 0 deltas when CandidateFilter rejects all bases, got %d", len(resFiltered))
	}
}

func TestSearchPerKindAndIslandLRUCache(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	basePayload := bytes.Repeat([]byte("island-alpha-shared-segment-0123456789\n"), 24)
	baseBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(basePayload))
	if err != nil {
		t.Fatalf("NewBlob base: %v", err)
	}
	baseLoads := 0
	islandByID := map[object.ID]int{baseBlob.ID(): 1}

	var entries []delta.WindowEntry
	entries = append(entries, delta.WindowEntry{
		ID:   baseBlob.ID(),
		Kind: object.KindBlob,
		Size: uint64(len(basePayload)),
		Load: func(context.Context) ([]byte, error) {
			baseLoads++
			return basePayload, nil
		},
	})

	// Interleave 25 other-kind entries (commits/trees) and 15 island-2 blobs
	// so baseBlob sits well behind idx - Window for subsequent island-1 targets.
	commitLoads := 0
	for i := range 25 {
		rawID := bytes.Repeat([]byte{byte(0x20 + i)}, 20)
		cid, err := object.IDFromRawBytes(object.SHA1, rawID)
		if err != nil {
			t.Fatalf("IDFromRawBytes commit %d: %v", i, err)
		}
		entries = append(entries, delta.WindowEntry{
			ID:           cid,
			Kind:         object.KindCommit,
			Size:         128,
			SkipAsTarget: true,
			Load: func(context.Context) ([]byte, error) {
				commitLoads++
				return bytes.Repeat([]byte("c"), 128), nil
			},
		})
	}
	for i := range 15 {
		p := append(bytes.Repeat([]byte("island-two-unrelated-"), 20), byte('A'+i))
		bl, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(p))
		if err != nil {
			t.Fatalf("NewBlob island2 %d: %v", i, err)
		}
		islandByID[bl.ID()] = 2
		entries = append(entries, delta.WindowEntry{
			ID:           bl.ID(),
			Kind:         object.KindBlob,
			Size:         uint64(len(p)),
			SkipAsTarget: true,
			Load:         delta.StaticWindowContent(p),
		})
	}

	var island1Targets []object.ID
	for i := range 4 {
		p := append(bytes.Clone(basePayload), []byte{byte('0' + i), '\n'}...)
		bl, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(p))
		if err != nil {
			t.Fatalf("NewBlob island1 target %d: %v", i, err)
		}
		islandByID[bl.ID()] = 1
		island1Targets = append(island1Targets, bl.ID())
		entries = append(entries, delta.WindowEntry{
			ID:   bl.ID(),
			Kind: object.KindBlob,
			Size: uint64(len(p)),
			Load: delta.StaticWindowContent(p),
		})
	}

	res, err := delta.Search(ctx, entries, delta.SearchOptions{
		Window:     4,
		SearchSize: 1024 * 1024,
		Filter: delta.CandidateFilterFunc(func(targetID, baseID object.ID) bool {
			return islandByID[targetID] == islandByID[baseID]
		}),
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if commitLoads != 0 {
		t.Fatalf("expected 0 loads of interleaved commit entries during blob search, got %d", commitLoads)
	}
	if baseLoads != 1 {
		t.Fatalf("expected island-1 base blob to be loaded once and retained in LRU cache, got %d loads", baseLoads)
	}
	for _, tid := range island1Targets {
		if _, ok := res[tid]; !ok {
			t.Fatalf("expected delta result for island-1 target %s", tid)
		}
	}
}

func TestSearchSlidingWindowBackwardScanPreservesLRUOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Case 1: 80 active same-kind blobs with Window = 10 exceeds the 64-slot floor.
	// Backward candidate scans [t-1 .. t-W] must evict the oldest candidate (t-W)
	// rather than t-1, so every entry is loaded at most once.
	const countLarge = 80
	loadsLarge := make([]int, countLarge)
	entriesLarge := make([]delta.WindowEntry, 0, countLarge)
	sharedPrefix := bytes.Repeat([]byte("sliding-window-lru-order-line-"), 12)
	for i := range countLarge {
		idx := i
		payload := append(bytes.Clone(sharedPrefix), byte(i), byte(i>>4), '\n')
		bl, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
		if err != nil {
			t.Fatal(err)
		}
		entriesLarge = append(entriesLarge, delta.WindowEntry{
			ID:   bl.ID(),
			Kind: object.KindBlob,
			Size: uint64(len(payload)),
			Load: func(context.Context) ([]byte, error) {
				loadsLarge[idx]++
				return bytes.Clone(payload), nil
			},
		})
	}
	if _, err := delta.Search(ctx, entriesLarge, delta.SearchOptions{
		Window:     10,
		SearchSize: 1024 * 1024,
	}); err != nil {
		t.Fatalf("Search(80 blobs): %v", err)
	}
	for i, c := range loadsLarge {
		if c != 1 {
			t.Fatalf("80-blob sliding window reloaded entry %d %d times, want 1", i, c)
		}
	}

	// Case 2: Tight WindowMemory (6 KiB for ~1 KiB blobs with Window = 10) caps the
	// in-cache candidate set to 5 blobs; backward scans must still retain the 5 newest
	// candidates [t-1 .. t-5] without ever reloading a recent candidate!
	const countTight = 20
	loadsTight := make([]int, countTight)
	entriesTight := make([]delta.WindowEntry, 0, countTight)
	base1K := bytes.Repeat([]byte("tight-memory-window-"), 50) // 1000 bytes
	for i := range countTight {
		idx := i
		payload := append(bytes.Clone(base1K), bytes.Repeat([]byte{byte('a' + i)}, 24)...) // 1024 bytes
		bl, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
		if err != nil {
			t.Fatal(err)
		}
		entriesTight = append(entriesTight, delta.WindowEntry{
			ID:   bl.ID(),
			Kind: object.KindBlob,
			Size: uint64(len(payload)),
			Load: func(context.Context) ([]byte, error) {
				loadsTight[idx]++
				return bytes.Clone(payload), nil
			},
		})
	}
	// With Window = 10 and WindowMemory = 5 * 1024, target + 4 candidates == 5 KiB == maxCacheBytes
	// with zero spare slack; inverted MRU order puts t-2 at the eviction tail and forces reloads!
	if _, err := delta.Search(ctx, entriesTight, delta.SearchOptions{
		Window:       10,
		WindowMemory: 5 * 1024,
		SearchSize:   1024 * 1024,
	}); err != nil {
		t.Fatalf("Search(tight WindowMemory): %v", err)
	}
	for i, c := range loadsTight {
		if c != 1 {
			t.Fatalf("tight WindowMemory sliding window reloaded entry %d %d times, want 1", i, c)
		}
	}
}

func TestRapidDeltaRoundTripAndProperties(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		base := rapid.SliceOfN(rapid.Byte(), 0, 512).Draw(t, "base")
		// Construct target either independently or as an edit of base to exercise both literal and copy opcodes.
		var target []byte
		if len(base) > 0 && rapid.Bool().Draw(t, "editBase") {
			prefix := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(t, "prefix")
			suffix := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(t, "suffix")
			start := rapid.IntRange(0, len(base)).Draw(t, "start")
			end := rapid.IntRange(start, len(base)).Draw(t, "end")
			target = append(append(bytes.Clone(prefix), base[start:end]...), suffix...)
		} else {
			target = rapid.SliceOfN(rapid.Byte(), 0, 512).Draw(t, "target")
		}

		encoded := delta.Encode(base, target)
		if len(encoded) < delta.MinPayloadBytes {
			t.Fatalf("Encode length %d < %d", len(encoded), delta.MinPayloadBytes)
		}
		baseSz, resSz, hdrBytes, err := delta.InspectSizes(encoded, 0)
		if err != nil {
			t.Fatalf("InspectSizes failed: %v", err)
		}
		if baseSz != uint64(len(base)) || resSz != uint64(len(target)) || hdrBytes <= 0 {
			t.Fatalf("InspectSizes = (%d, %d, %d), want (%d, %d, >0)", baseSz, resSz, hdrBytes, len(base), len(target))
		}
		got, err := delta.Apply(base, encoded, 0, 0)
		if err != nil {
			t.Fatalf("Apply failed: %v", err)
		}
		if !bytes.Equal(got, target) {
			t.Fatalf("Apply round-trip mismatch: got %d bytes, want %d bytes", len(got), len(target))
		}
		if len(base) > 0 && len(target) > 0 {
			d := delta.Diff(base, target, 0)
			if len(d) == 0 {
				t.Fatalf("Diff returned empty for non-empty base/target")
			}
			if gotD, err := delta.Apply(base, d, 0, 0); err != nil || !bytes.Equal(gotD, target) {
				t.Fatalf("Apply(Diff) failed: err=%v", err)
			}
			if exact := delta.Diff(base, target, len(d)); !bytes.Equal(exact, d) {
				t.Fatalf("Diff(maxSize=%d) did not match unbounded Diff", len(d))
			}
			if len(d) > 1 {
				if tight := delta.Diff(base, target, len(d)-1); tight != nil {
					t.Fatalf("Diff(maxSize=%d) = len %d, want nil", len(d)-1, len(tight))
				}
			}
		}
		if len(target) > 1 {
			limit := uint64(len(target) - 1)
			_, lErr := delta.Apply(base, encoded, 0, limit)
			if !errors.Is(lErr, delta.ErrLimitExceeded) {
				t.Fatalf("expected ErrLimitExceeded with limit=%d for target len=%d, got %v", limit, len(target), lErr)
			}
		}
	})
}
