package commitgraph_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestMurmur3AndBloomReferenceVectors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-bloom-hash",
		"REQ-commit-graph-bloom-versions",
		"REQ-commit-graph-bloom-size",
		"REQ-commit-graph-bloom-sentinels",
		"REQ-commit-graph-bloom-keys",
	)

	// Unseeded (seed=0) MurmurHash3 v2 vectors, including 7-byte high-bit input.
	unseededCases := []struct {
		in   []byte
		want uint32
	}{
		{[]byte(""), 0x00000000},
		{[]byte("Hello world!"), 0x627b0c2c},
		{[]byte("The quick brown fox jumps over the lazy dog"), 0x2e4ff723},
		{[]byte{0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}, 0xa183ccfd},
	}
	for _, tc := range unseededCases {
		if got := commitgraph.Murmur3V2(0, tc.in); got != tc.want {
			t.Fatalf("Murmur3V2(0, %x) = 0x%08x, want 0x%08x", tc.in, got, tc.want)
		}
	}

	// Verify v1 signed-byte widening diverges from v2 on non-ASCII bytes in both
	// 4-byte blocks and 1..3-byte tails.
	for _, nonASCII := range [][]byte{
		{0x80},
		{0x01, 0x80},
		{0x01, 0x02, 0x80},
		{0x80, 0x01, 0x02, 0x03},
		{0x01, 0x80, 0x02, 0x03},
		{0x01, 0x02, 0x80, 0x03},
	} {
		v1 := commitgraph.Murmur3V1(commitgraph.Murmur3Seed0, nonASCII)
		v2 := commitgraph.Murmur3V2(commitgraph.Murmur3Seed0, nonASCII)
		if v1 == v2 {
			t.Fatalf("expected Murmur3V1 and Murmur3V2 to differ on %x, both returned 0x%08x", nonASCII, v1)
		}
	}

	// Single-key Bloom hash & 2-byte filter vectors under default settings (v1, 7 hashes, 10 bits).
	settings := commitgraph.DefaultBloomSettings()
	keyVectors := []struct {
		key        string
		wantHashes []uint32
		wantBytes  []byte
	}{
		{
			key:        "",
			wantHashes: []uint32{0x5615800c, 0x5b966560, 0x61174ab4, 0x66983008, 0x6c19155c, 0x7199fab0, 0x771ae004},
			wantBytes:  []byte{0x11, 0x11},
		},
		{
			key:        " ",
			wantHashes: []uint32{0xf178874c, 0x5f3d6eb6, 0xcd025620, 0x3ac73d8a, 0xa88c24f4, 0x16510c5e, 0x8415f3c8},
			wantBytes:  []byte{0x51, 0x55},
		},
		{
			key:        "Hello world!",
			wantHashes: []uint32{0xb270de9b, 0x1bb6f26e, 0x84fd0641, 0xee431a14, 0x57892de7, 0xc0cf41ba, 0x2a15558d},
			wantBytes:  []byte{0x92, 0x6c},
		},
		{
			key:        "file.txt",
			wantHashes: []uint32{0x20ab385b, 0xf5237fe2, 0xc99bc769, 0x9e140ef0, 0x728c5677, 0x47049dfe, 0x1b7ce585},
			wantBytes:  []byte{0xa5, 0x4a},
		},
	}
	for _, tc := range keyVectors {
		gotHashes, ok := commitgraph.BloomKeyHashes(tc.key, settings)
		if !ok || !slices.Equal(gotHashes, tc.wantHashes) {
			t.Fatalf("BloomKeyHashes(%q) = %#x, want %#x", tc.key, gotHashes, tc.wantHashes)
		}
		bf, err := commitgraph.BuildBloomFilterFromKeys([]string{tc.key}, settings)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(bf.Bytes(), tc.wantBytes) {
			t.Fatalf("BuildBloomFilterFromKeys(%q) = %x, want %x", tc.key, bf.Bytes(), tc.wantBytes)
		}
	}

	// Commit tree-diff vectors:
	// 1. Empty commit (0 changed paths) -> 1-byte 0x00 sentinel.
	ctx := context.Background()
	store := newMemStore(object.SHA1)
	cEmpty := makeCommit(t, store, 100, nil, commitSpecOpts{})
	trEmpty, _ := cEmpty.Tree(ctx)
	bfEmpty, err := commitgraph.ComputeCommitBloomFilter(ctx, trEmpty, nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	if !bfEmpty.IsEmptyChanged() || !bytes.Equal(bfEmpty.Bytes(), []byte{0x00}) {
		t.Fatalf("empty commit filter = %x, want 00", bfEmpty.Bytes())
	}

	// 2. Commit with 10 files under smallDir/0..9 (11 distinct keys -> ceil(110/8) = 14 bytes).
	tenFiles := make(map[string]string, 10)
	for i := range 10 {
		tenFiles[fmt.Sprintf("smallDir/%d", i)] = fmt.Sprintf("%d\n", i)
	}
	cTen := makeCommit(t, store, 200, []object.Commit{cEmpty}, commitSpecOpts{files: tenFiles})
	trTen, _ := cTen.Tree(ctx)
	bfTen, err := commitgraph.ComputeCommitBloomFilter(ctx, trTen, trEmpty, settings)
	if err != nil {
		t.Fatal(err)
	}
	wantTen := []byte{0x02, 0xb3, 0xc4, 0xa0, 0x34, 0xe7, 0xfe, 0xeb, 0xcb, 0x47, 0xfe, 0xa0, 0xe8, 0x72}
	if !bytes.Equal(bfTen.Bytes(), wantTen) {
		t.Fatalf("10-change commit filter = %x, want %x", bfTen.Bytes(), wantTen)
	}

	// 3. Commit with <= 512 changed files (512 files in bigDir/0..511 -> 513 distinct keys including "bigDir") -> 0xff sentinel!
	dirOverflow := make(map[string]string, 512)
	for i := range 512 {
		dirOverflow[fmt.Sprintf("bigDir/%d", i)] = "x\n"
	}
	cDirOverflow := makeCommit(t, store, 300, nil, commitSpecOpts{files: dirOverflow})
	trDirOverflow, _ := cDirOverflow.Tree(ctx)
	bfDirOverflow, err := commitgraph.ComputeCommitBloomFilter(ctx, trDirOverflow, nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	if !bfDirOverflow.IsTruncatedLarge() || !bytes.Equal(bfDirOverflow.Bytes(), []byte{0xff}) {
		t.Fatalf("512-file + 1-dir commit filter = %x, want ff", bfDirOverflow.Bytes())
	}

	// 4. Commit with 513 top-level changed files (> 512 changed files) -> 0xff sentinel!
	fileOverflow := make(map[string]string, 513)
	for i := range 513 {
		fileOverflow[fmt.Sprintf("f_%03d", i)] = "x\n"
	}
	cFileOverflow := makeCommit(t, store, 400, nil, commitSpecOpts{files: fileOverflow})
	trFileOverflow, _ := cFileOverflow.Tree(ctx)
	bfFileOverflow, err := commitgraph.ComputeCommitBloomFilter(ctx, trFileOverflow, nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	if !bfFileOverflow.IsTruncatedLarge() || !bytes.Equal(bfFileOverflow.Bytes(), []byte{0xff}) {
		t.Fatalf("513-file commit filter = %x, want ff", bfFileOverflow.Bytes())
	}

	// 5. Huge BitsPerEntry (math.MaxUint32) overflows 32-bit BIDX offset ceiling -> *UnrepresentableGraphError!
	hugeSettings := commitgraph.BloomSettings{
		HashVersion:  1,
		NumHashes:    7,
		BitsPerEntry: math.MaxUint32,
	}
	var unrepErr *commitgraph.UnrepresentableGraphError
	if _, err := commitgraph.BuildBloomFilterFromKeys([]string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}, hugeSettings); !errors.As(err, &unrepErr) || unrepErr.Limit != "bloom_data_size" {
		t.Fatalf("BuildBloomFilterFromKeys(BitsPerEntry=MaxUint32) = %v, want UnrepresentableGraphError(bloom_data_size)", err)
	}
	unrepErr = nil
	if _, err := commitgraph.ComputeCommitBloomFilter(ctx, trTen, trEmpty, hugeSettings); !errors.As(err, &unrepErr) || unrepErr.Limit != "bloom_data_size" {
		t.Fatalf("ComputeCommitBloomFilter(BitsPerEntry=MaxUint32) = %v, want UnrepresentableGraphError(bloom_data_size)", err)
	}
}

func TestBloomSettingsInheritanceAndUnusableQueries(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-bloom-defaults",
		"REQ-commit-graph-bloom-written-parameters",
		"REQ-commit-graph-bloom-unusable",
	)

	// Fresh graph with inherit -> disabled, hash version 1, 7 hashes, 10 bits.
	en, res, err := commitgraph.ResolveBloomWriteSettings(commitgraph.ChangedPathsInherit, commitgraph.BloomVersionInherit, 0, 0, nil)
	if err != nil || en || res != commitgraph.DefaultBloomSettings() {
		t.Fatalf("fresh inherit = (%v, %+v, %v)", en, res, err)
	}

	// Existing graph with supported custom settings (v2, 9 hashes, 12 bits) -> inherit enables and preserves settings!
	existingV2 := &commitgraph.BloomSettings{HashVersion: 2, NumHashes: 9, BitsPerEntry: 12}
	en, res, err = commitgraph.ResolveBloomWriteSettings(commitgraph.ChangedPathsInherit, commitgraph.BloomVersionInherit, 0, 0, existingV2)
	if err != nil || !en || res != *existingV2 {
		t.Fatalf("existing v2 inherit = (%v, %+v, %v)", en, res, err)
	}

	// Explicit BloomVersion1 overrides only HashVersion while keeping inherited NumHashes & BitsPerEntry.
	en, res, err = commitgraph.ResolveBloomWriteSettings(commitgraph.ChangedPathsInherit, commitgraph.BloomVersion1, 0, 0, existingV2)
	if err != nil || !en || res.HashVersion != 1 || res.NumHashes != 9 || res.BitsPerEntry != 12 {
		t.Fatalf("explicit version override = (%v, %+v, %v)", en, res, err)
	}

	// Explicit ChangedPathsDisabled disables writing even when existing carries supported Bloom.
	en, _, err = commitgraph.ResolveBloomWriteSettings(commitgraph.ChangedPathsDisabled, commitgraph.BloomVersionInherit, 0, 0, existingV2)
	if err != nil || en {
		t.Fatalf("explicit disabled = (%v, %v), want false", en, err)
	}

	// Unsupported existing settings are ignored on inherit.
	unsupportedExisting := &commitgraph.BloomSettings{HashVersion: 3, NumHashes: 7, BitsPerEntry: 10}
	en, res, err = commitgraph.ResolveBloomWriteSettings(commitgraph.ChangedPathsInherit, commitgraph.BloomVersionInherit, 0, 0, unsupportedExisting)
	if err != nil || en || res != commitgraph.DefaultBloomSettings() {
		t.Fatalf("unsupported existing inherit = (%v, %+v, %v)", en, res, err)
	}

	// Invalid modes / versions fail as ErrInvalidOptions.
	if _, _, err := commitgraph.ResolveBloomWriteSettings(commitgraph.ChangedPathsMode(99), commitgraph.BloomVersionInherit, 0, 0, nil); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for invalid ChangedPathsMode, got %v", err)
	}
	if _, _, err := commitgraph.ResolveBloomWriteSettings(commitgraph.ChangedPathsEnabled, commitgraph.BloomHashVersion(3), 0, 0, nil); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for BloomHashVersion(3), got %v", err)
	}

	// Unusable filter conditions MUST return BloomUnusable (never BloomDefinitelyNot!).
	uncomputed := commitgraph.NewBloomFilter(nil, commitgraph.DefaultBloomSettings())
	if got := uncomputed.QueryPath("a.txt"); got != commitgraph.BloomUnusable {
		t.Fatalf("0-byte filter QueryPath = %v, want BloomUnusable", got)
	}
	badVer := commitgraph.NewBloomFilter([]byte{0x00}, commitgraph.BloomSettings{HashVersion: 3, NumHashes: 7, BitsPerEntry: 10})
	if got := badVer.QueryPath("a.txt"); got != commitgraph.BloomUnusable {
		t.Fatalf("version-3 filter QueryPath = %v, want BloomUnusable", got)
	}
	zeroHashes := commitgraph.NewBloomFilter([]byte{0x00}, commitgraph.BloomSettings{HashVersion: 2, NumHashes: 0, BitsPerEntry: 10})
	if got := zeroHashes.QueryPath("a.txt"); got != commitgraph.BloomUnusable {
		t.Fatalf("0-hash filter QueryPath = %v, want BloomUnusable", got)
	}
	zeroBits := commitgraph.NewBloomFilter([]byte{0x00}, commitgraph.BloomSettings{HashVersion: 2, NumHashes: 7, BitsPerEntry: 0})
	if got := zeroBits.QueryPath("a.txt"); got != commitgraph.BloomUnusable {
		t.Fatalf("0-bits filter QueryPath = %v, want BloomUnusable", got)
	}

	// Version 1 query containing byte >= 0x80 MUST return BloomUnusable even on 0x00 empty sentinel!
	v1Empty := commitgraph.NewBloomFilter([]byte{0x00}, commitgraph.DefaultBloomSettings())
	if got := v1Empty.QueryPath("dir/caf\xc3\xa9.txt"); got != commitgraph.BloomUnusable {
		t.Fatalf("v1 non-ASCII QueryPath = %v, want BloomUnusable", got)
	}
	if got := v1Empty.QueryKey("caf\xc3\xa9.txt"); got != commitgraph.BloomUnusable {
		t.Fatalf("v1 non-ASCII QueryKey = %v, want BloomUnusable", got)
	}
	// Version 2 query on the same 0x00 filter safely concludes BloomDefinitelyNot!
	v2Empty := commitgraph.NewBloomFilter([]byte{0x00}, commitgraph.BloomSettings{HashVersion: 2, NumHashes: 7, BitsPerEntry: 10})
	if got := v2Empty.QueryPath("dir/caf\xc3\xa9.txt"); got != commitgraph.BloomDefinitelyNot {
		t.Fatalf("v2 non-ASCII QueryPath on 0x00 = %v, want BloomDefinitelyNot", got)
	}

	// Root, dot, dot-dot, and empty-segment queries return BloomUnusable.
	for _, p := range []string{"", "/", ".", "./a", "a/./b", "a/../b", "a//b"} {
		if got := v2Empty.QueryPath(p); got != commitgraph.BloomUnusable {
			t.Fatalf("QueryPath(%q) = %v, want BloomUnusable", p, got)
		}
	}
}

func TestBloomFilterZeroFalseNegativesAndASCIIEquivalenceRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-bloom-keys",
		"REQ-commit-graph-bloom-versions",
		"REQ-commit-graph-bloom-safe",
	)

	// Property 1: Murmur3V1 == Murmur3V2 on all ASCII (< 0x80) inputs.
	rapid.Check(t, func(rt *rapid.T) {
		seed := rapid.Uint32().Draw(rt, "seed")
		n := rapid.IntRange(0, 40).Draw(rt, "len")
		buf := make([]byte, n)
		for i := range buf {
			buf[i] = rapid.ByteRange(0, 0x7f).Draw(rt, "b")
		}
		if v1, v2 := commitgraph.Murmur3V1(seed, buf), commitgraph.Murmur3V2(seed, buf); v1 != v2 {
			rt.Fatalf("ASCII mismatch for %x: v1=0x%08x v2=0x%08x", buf, v1, v2)
		}
	})

	// Property 2: Zero false negatives across v1 and v2 on arbitrary nested file sets!
	rapid.Check(t, func(rt *rapid.T) {
		ver := rapid.SampledFrom([]uint32{1, 2}).Draw(rt, "ver")
		numHashes := rapid.Uint32Range(1, 10).Draw(rt, "hashes")
		bitsPerEntry := rapid.Uint32Range(1, 16).Draw(rt, "bits")
		settings := commitgraph.BloomSettings{
			HashVersion:  ver,
			NumHashes:    numHashes,
			BitsPerEntry: bitsPerEntry,
		}

		numPaths := rapid.IntRange(0, 24).Draw(rt, "numPaths")
		compGen := rapid.OneOf(
			rapid.SampledFrom([]string{"a", "b", "dir", "sub", "file.go", "caf\xc3\xa9", "\x80\xff"}),
			rapid.StringMatching(`[a-z0-9_-]{1,8}`),
		)
		var changedFiles []string
		keySet := make(map[string]struct{})
		for range numPaths {
			depth := rapid.IntRange(1, 4).Draw(rt, "depth")
			parts := make([]string, depth)
			for d := range depth {
				parts[d] = compGen.Draw(rt, "comp")
			}
			full := strings.Join(parts, "/")
			changedFiles = append(changedFiles, full)
			for d := 1; d <= len(parts); d++ {
				keySet[strings.Join(parts[:d], "/")] = struct{}{}
			}
		}

		keys := make([]string, 0, len(keySet))
		for k := range keySet {
			keys = append(keys, k)
		}
		bf, err := commitgraph.BuildBloomFilterFromKeys(keys, settings)
		if err != nil {
			rt.Fatal(err)
		}
		if len(keys) == 0 && !bf.IsEmptyChanged() {
			rt.Fatalf("expected 0x00 for empty key set, got %x", bf.Bytes())
		}
		for _, k := range keys {
			ans := bf.QueryPath(k)
			if ans == commitgraph.BloomDefinitelyNot {
				rt.Fatalf("FALSE NEGATIVE on changed key %q (ver=%d, filter=%x)", k, ver, bf.Bytes())
			}
		}
		_ = changedFiles
	})
}
