package commitgraph

import (
	"context"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
)

const (
	// MaxChangedPaths is the maximum number of changed files or distinct path
	// and ancestor-directory keys encoded in a per-commit Bloom filter before
	// emitting the single-byte 0xff overflow sentinel.
	MaxChangedPaths = 512

	// DefaultNumHashes is the fresh-graph hash function count for changed-path
	// Bloom filters.
	DefaultNumHashes uint32 = 7

	// DefaultBitsPerEntry is the fresh-graph bit budget per distinct path key
	// for changed-path Bloom filters.
	DefaultBitsPerEntry uint32 = 10

	// Murmur3Seed0 is the first 32-bit MurmurHash3 seed for Bloom double hashing.
	Murmur3Seed0 uint32 = 0x293ae76f

	// Murmur3Seed1 is the second 32-bit MurmurHash3 seed for Bloom double hashing.
	Murmur3Seed1 uint32 = 0x7e646e2c

	bloomHeaderBytes = 12
)

// ChangedPathsMode controls whether changed-path Bloom chunks are written.
type ChangedPathsMode uint8

const (
	// ChangedPathsInherit enables changed-path filters when the existing graph
	// carries supported Bloom settings and disables them otherwise.
	ChangedPathsInherit ChangedPathsMode = 0
	// ChangedPathsDisabled omits changed-path Bloom chunks.
	ChangedPathsDisabled ChangedPathsMode = 1
	// ChangedPathsEnabled writes BIDX and BDAT changed-path Bloom chunks.
	ChangedPathsEnabled ChangedPathsMode = 2
)

// Valid reports whether m is a defined [ChangedPathsMode].
func (m ChangedPathsMode) Valid() bool {
	return m <= ChangedPathsEnabled
}

// String returns the human-readable name of m.
func (m ChangedPathsMode) String() string {
	switch m {
	case ChangedPathsInherit:
		return "inherit"
	case ChangedPathsDisabled:
		return "disabled"
	case ChangedPathsEnabled:
		return "enabled"
	default:
		return fmt.Sprintf("ChangedPathsMode(%d)", m)
	}
}

// BloomHashVersion selects the MurmurHash3 byte-widening version for Bloom filters.
type BloomHashVersion uint32

const (
	// BloomVersionInherit inherits the existing graph's supported hash version
	// (defaulting to version 1 when writing a fresh graph, and accepting both
	// version 1 and version 2 when reading).
	BloomVersionInherit BloomHashVersion = 0
	// BloomVersion1 selects MurmurHash3 with signed 8-bit byte sign-extension.
	BloomVersion1 BloomHashVersion = 1
	// BloomVersion2 selects MurmurHash3 with unsigned 8-bit byte widening.
	BloomVersion2 BloomHashVersion = 2
)

// Valid reports whether v is a defined [BloomHashVersion] (inherit, 1, or 2).
func (v BloomHashVersion) Valid() bool {
	return v == BloomVersionInherit || v == BloomVersion1 || v == BloomVersion2
}

// String returns the human-readable name of v.
func (v BloomHashVersion) String() string {
	switch v {
	case BloomVersionInherit:
		return "inherit"
	case BloomVersion1:
		return "1"
	case BloomVersion2:
		return "2"
	default:
		return fmt.Sprintf("BloomHashVersion(%d)", v)
	}
}

// BloomSettings holds the three 32-bit header words of a BDAT chunk.
type BloomSettings struct {
	HashVersion  uint32
	NumHashes    uint32
	BitsPerEntry uint32
}

// DefaultBloomSettings returns the fresh-graph Bloom filter parameters
// (hash version 1, 7 hashes, 10 bits per entry).
func DefaultBloomSettings() BloomSettings {
	return BloomSettings{
		HashVersion:  uint32(BloomVersion1),
		NumHashes:    DefaultNumHashes,
		BitsPerEntry: DefaultBitsPerEntry,
	}
}

// Supported reports whether s carries a recognized hash version (1 or 2) and
// positive hash count and bits-per-entry values.
func (s BloomSettings) Supported() bool {
	return (s.HashVersion == 1 || s.HashVersion == 2) && s.NumHashes > 0 && s.BitsPerEntry > 0
}

// ResolveBloomWriteSettings resolves whether changed-path Bloom data is written
// and its effective header settings from explicit write options and optional
// existing graph settings.
func ResolveBloomWriteSettings(
	mode ChangedPathsMode,
	requestedVersion BloomHashVersion,
	numHashes uint32,
	bitsPerEntry uint32,
	existing *BloomSettings,
) (enabled bool, resolved BloomSettings, err error) {
	if !mode.Valid() {
		return false, BloomSettings{}, &InvalidOptionsError{
			Option: "ChangedPaths",
			Value:  fmt.Sprintf("%d", mode),
			Reason: "unknown changed-paths mode",
		}
	}
	if !requestedVersion.Valid() {
		return false, BloomSettings{}, &InvalidOptionsError{
			Option: "BloomHashVersion",
			Value:  fmt.Sprintf("%d", requestedVersion),
			Reason: "Bloom hash version must be inherit (0), 1, or 2",
		}
	}

	hasSupported := existing != nil && existing.Supported()
	switch mode {
	case ChangedPathsEnabled:
		enabled = true
	case ChangedPathsDisabled:
		enabled = false
	case ChangedPathsInherit:
		enabled = hasSupported
	}

	resolved = DefaultBloomSettings()
	if hasSupported {
		resolved.HashVersion = existing.HashVersion
		resolved.NumHashes = existing.NumHashes
		resolved.BitsPerEntry = existing.BitsPerEntry
	}
	if requestedVersion == BloomVersion1 || requestedVersion == BloomVersion2 {
		resolved.HashVersion = uint32(requestedVersion)
	}
	if numHashes > 0 {
		resolved.NumHashes = numHashes
	}
	if bitsPerEntry > 0 {
		resolved.BitsPerEntry = bitsPerEntry
	}
	return enabled, resolved, nil
}

// BloomAnswer represents the three-valued outcome of querying a [BloomFilter].
type BloomAnswer uint8

const (
	// BloomUnusable indicates that the filter is absent, uncomputed, uses
	// unsupported settings, or cannot safely answer the query (such as a
	// version-1 query containing bytes >= 0x80).
	BloomUnusable BloomAnswer = 0
	// BloomDefinitelyNot proves that the queried path did not change relative
	// to the commit's first parent.
	BloomDefinitelyNot BloomAnswer = 1
	// BloomMaybe indicates that the queried path may have changed and requires
	// authoritative tree comparison.
	BloomMaybe BloomAnswer = 2
)

// String returns the human-readable name of a.
func (a BloomAnswer) String() string {
	switch a {
	case BloomUnusable:
		return "unusable"
	case BloomDefinitelyNot:
		return "definitely-not"
	case BloomMaybe:
		return "maybe"
	default:
		return fmt.Sprintf("BloomAnswer(%d)", a)
	}
}

func signedByte32(b byte) uint32 {
	return uint32(int32(int8(b)))
}

// Murmur3V1 computes 32-bit MurmurHash3 using signed 8-bit byte sign-extension
// prior to block shifts/ORs and tail shifts/XORs (hash version 1).
func Murmur3V1(seed uint32, data []byte) uint32 {
	return murmur3V1Seq(seed, data)
}

func murmur3V1Seq[B ~string | ~[]byte](seed uint32, data B) uint32 {
	const (
		c1 uint32 = 0xcc9e2d51
		c2 uint32 = 0x1b873593
		m  uint32 = 5
		n  uint32 = 0xe6546b64
	)
	h := seed
	nblocks := len(data) / 4
	for i := range nblocks {
		b0 := signedByte32(data[4*i])
		b1 := signedByte32(data[4*i+1]) << 8
		b2 := signedByte32(data[4*i+2]) << 16
		b3 := signedByte32(data[4*i+3]) << 24
		k := b0 | b1 | b2 | b3
		k *= c1
		k = bits.RotateLeft32(k, 15)
		k *= c2
		h ^= k
		h = bits.RotateLeft32(h, 13)*m + n
	}

	tail := data[nblocks*4:]
	var k1 uint32
	switch len(tail) {
	case 3:
		k1 ^= signedByte32(tail[2]) << 16
		fallthrough
	case 2:
		k1 ^= signedByte32(tail[1]) << 8
		fallthrough
	case 1:
		k1 ^= signedByte32(tail[0])
		k1 *= c1
		k1 = bits.RotateLeft32(k1, 15)
		k1 *= c2
		h ^= k1
	}

	return finalizeMurmur3(h, uint32(len(data)))
}

// Murmur3V2 computes 32-bit MurmurHash3 using unsigned 8-bit byte widening
// (hash version 2).
func Murmur3V2(seed uint32, data []byte) uint32 {
	return murmur3V2Seq(seed, data)
}

func murmur3V2Seq[B ~string | ~[]byte](seed uint32, data B) uint32 {
	const (
		c1 uint32 = 0xcc9e2d51
		c2 uint32 = 0x1b873593
		m  uint32 = 5
		n  uint32 = 0xe6546b64
	)
	h := seed
	nblocks := len(data) / 4
	for i := range nblocks {
		b0 := uint32(data[4*i])
		b1 := uint32(data[4*i+1]) << 8
		b2 := uint32(data[4*i+2]) << 16
		b3 := uint32(data[4*i+3]) << 24
		k := b0 | b1 | b2 | b3
		k *= c1
		k = bits.RotateLeft32(k, 15)
		k *= c2
		h ^= k
		h = bits.RotateLeft32(h, 13)*m + n
	}

	tail := data[nblocks*4:]
	var k1 uint32
	switch len(tail) {
	case 3:
		k1 ^= uint32(tail[2]) << 16
		fallthrough
	case 2:
		k1 ^= uint32(tail[1]) << 8
		fallthrough
	case 1:
		k1 ^= uint32(tail[0])
		k1 *= c1
		k1 = bits.RotateLeft32(k1, 15)
		k1 *= c2
		h ^= k1
	}

	return finalizeMurmur3(h, uint32(len(data)))
}

func finalizeMurmur3(h, length uint32) uint32 {
	h ^= length
	h ^= h >> 16
	h *= 0x85ebca6b
	h ^= h >> 13
	h *= 0xc2b2ae35
	h ^= h >> 16
	return h
}

func murmur3Pair[B ~string | ~[]byte](key B, version uint32) (h0, h1 uint32) {
	if version == 2 {
		return murmur3V2Seq(Murmur3Seed0, key), murmur3V2Seq(Murmur3Seed1, key)
	}
	return murmur3V1Seq(Murmur3Seed0, key), murmur3V1Seq(Murmur3Seed1, key)
}

// BloomKeyHashes computes the settings.NumHashes double-hashed 32-bit values
// for a single path key, returning false when settings are unsupported.
func BloomKeyHashes(key string, settings BloomSettings) ([]uint32, bool) {
	if !settings.Supported() {
		return nil, false
	}
	h0, h1 := murmur3Pair(key, settings.HashVersion)
	out := make([]uint32, settings.NumHashes)
	for i := range settings.NumHashes {
		out[i] = h0 + i*h1
	}
	return out, true
}

// BloomFilter represents an immutable per-commit changed-path Bloom filter
// paired with its BDAT [BloomSettings].
type BloomFilter struct {
	data     []byte
	settings BloomSettings
}

// NewBloomFilter constructs an immutable [BloomFilter] over a defensive copy of data.
func NewBloomFilter(data []byte, settings BloomSettings) BloomFilter {
	return BloomFilter{
		data:     slices.Clone(data),
		settings: settings,
	}
}

func viewBloomFilter(data []byte, settings BloomSettings) BloomFilter {
	return BloomFilter{
		data:     data,
		settings: settings,
	}
}

// Settings returns the filter's BDAT header parameters.
func (f BloomFilter) Settings() BloomSettings { return f.settings }

// Bytes returns a copy of the raw filter byte slice.
func (f BloomFilter) Bytes() []byte { return slices.Clone(f.data) }

// Len returns the filter length in bytes (0 when uncomputed).
func (f BloomFilter) Len() int { return len(f.data) }

// IsUncomputed reports whether the filter is 0 bytes (equal adjacent BIDX offsets).
func (f BloomFilter) IsUncomputed() bool { return len(f.data) == 0 }

// IsEmptyChanged reports whether the filter is the single-byte 0x00 sentinel
// representing zero changed paths.
func (f BloomFilter) IsEmptyChanged() bool { return len(f.data) == 1 && f.data[0] == 0x00 }

// IsTruncatedLarge reports whether the filter is the single-byte 0xff sentinel
// representing more than [MaxChangedPaths] changed files or distinct keys.
func (f BloomFilter) IsTruncatedLarge() bool { return len(f.data) == 1 && f.data[0] == 0xff }

func hasNonASCIIByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

func isUsableBloomQueryPath(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	for rem := trimmed; ; {
		idx := strings.IndexByte(rem, '/')
		comp := rem
		if idx >= 0 {
			comp = rem[:idx]
		}
		if comp == "" || comp == "." || comp == ".." {
			return false
		}
		if idx < 0 {
			return true
		}
		rem = rem[idx+1:]
	}
}

func (f BloomFilter) containsKeyString(key string) bool {
	mod := uint64(len(f.data)) * 8
	h0, h1 := murmur3Pair(key, f.settings.HashVersion)
	for i := range f.settings.NumHashes {
		h := h0 + i*h1
		bitPos := uint64(h) % mod
		if f.data[bitPos/8]&(byte(1)<<(bitPos%8)) == 0 {
			return false
		}
	}
	return true
}

func addKeyToFilterString(dst []byte, key string, settings BloomSettings) {
	mod := uint64(len(dst)) * 8
	h0, h1 := murmur3Pair(key, settings.HashVersion)
	for i := range settings.NumHashes {
		h := h0 + i*h1
		bitPos := uint64(h) % mod
		dst[bitPos/8] |= byte(1) << (bitPos % 8)
	}
}

// QueryKey tests a single literal path key against f without splitting slashes,
// returning [BloomUnusable] if f has unsupported settings, zero bytes, or uses
// hash version 1 with a key byte >= 0x80.
func (f BloomFilter) QueryKey(key string) BloomAnswer {
	if !f.settings.Supported() || len(f.data) == 0 {
		return BloomUnusable
	}
	if f.settings.HashVersion == 1 && hasNonASCIIByte(key) {
		return BloomUnusable
	}
	if !f.containsKeyString(key) {
		return BloomDefinitelyNot
	}
	return BloomMaybe
}

// QueryPath tests a repository-relative path and all of its leading directory
// prefixes against f. It returns [BloomUnusable] if f is empty/unsupported, if
// path normalizes to root or contains "." / ".." / empty segments, or if f uses
// hash version 1 and path contains any byte >= 0x80.
func (f BloomFilter) QueryPath(path string) BloomAnswer {
	if !f.settings.Supported() || len(f.data) == 0 {
		return BloomUnusable
	}
	trimmed := strings.Trim(path, "/")
	if !isUsableBloomQueryPath(trimmed) {
		return BloomUnusable
	}
	if f.settings.HashVersion == 1 && hasNonASCIIByte(trimmed) {
		return BloomUnusable
	}
	if !f.containsKeyString(trimmed) {
		return BloomDefinitelyNot
	}
	for i := len(trimmed) - 1; i > 0; i-- {
		if trimmed[i] == '/' {
			if !f.containsKeyString(trimmed[:i]) {
				return BloomDefinitelyNot
			}
		}
	}
	return BloomMaybe
}

// BuildBloomFilterFromKeys builds a [BloomFilter] from distinct path keys
// (which callers have already expanded to include ancestor directory prefixes),
// emitting 0x00 for 0 keys, 0xff for > [MaxChangedPaths] distinct keys, and
// ceil(len(distinct)*BitsPerEntry/8) bytes otherwise.
func BuildBloomFilterFromKeys(keys []string, settings BloomSettings) (BloomFilter, error) {
	if !settings.Supported() {
		return BloomFilter{}, &InvalidOptionsError{
			Option: "BloomSettings",
			Reason: "unsupported Bloom filter settings",
		}
	}
	if len(keys) == 0 {
		return BloomFilter{data: []byte{0x00}, settings: settings}, nil
	}
	unique := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		unique[k] = struct{}{}
	}
	if len(unique) == 0 {
		return BloomFilter{data: []byte{0x00}, settings: settings}, nil
	}
	if len(unique) > MaxChangedPaths {
		return BloomFilter{data: []byte{0xff}, settings: settings}, nil
	}
	return buildBloomFromKeyMap(unique, settings)
}

func buildBloomFromKeyMap(unique map[string]struct{}, settings BloomSettings) (BloomFilter, error) {
	byteLen := (uint64(len(unique))*uint64(settings.BitsPerEntry) + 7) / 8
	if byteLen == 0 {
		byteLen = 1
	}
	if byteLen > math.MaxUint32 || uint64(bloomHeaderBytes)+byteLen > uint64(math.MaxInt) {
		return BloomFilter{}, &UnrepresentableGraphError{
			Limit:  "bloom_data_size",
			Value:  byteLen,
			Max:    math.MaxUint32,
			Reason: "Bloom filter byte length exceeds 32-bit BIDX offset limit",
		}
	}
	buf := make([]byte, int(byteLen))
	for k := range unique {
		addKeyToFilterString(buf, k, settings)
	}
	return BloomFilter{data: buf, settings: settings}, nil
}

func addPathAndAncestors(dst map[string]struct{}, path string) {
	p := strings.Trim(path, "/")
	if p == "" {
		return
	}
	for {
		dst[p] = struct{}{}
		slash := strings.LastIndexByte(p, '/')
		if slash <= 0 {
			break
		}
		p = p[:slash]
	}
}

// ComputeCommitBloomFilter computes the changed-path [BloomFilter] for
// commitTree relative to firstParentTree (nil for a root commit) with rename
// detection disabled.
func ComputeCommitBloomFilter(
	ctx context.Context,
	commitTree object.Tree,
	firstParentTree object.Tree,
	settings BloomSettings,
) (BloomFilter, error) {
	if err := checkContext(ctx); err != nil {
		return BloomFilter{}, err
	}
	if !settings.Supported() {
		return BloomFilter{}, &InvalidOptionsError{
			Option: "BloomSettings",
			Reason: "unsupported Bloom filter settings",
		}
	}

	var changedFiles int
	keySet := make(map[string]struct{})
	for d, err := range diff.WalkTrees(ctx, firstParentTree, commitTree, diff.DefaultTreeWalkOptions()) {
		if err != nil {
			return BloomFilter{}, err
		}
		changedFiles++
		if changedFiles > MaxChangedPaths {
			return BloomFilter{data: []byte{0xff}, settings: settings}, nil
		}
		addPathAndAncestors(keySet, d.Path)
	}

	if len(keySet) == 0 {
		return BloomFilter{data: []byte{0x00}, settings: settings}, nil
	}
	if len(keySet) > MaxChangedPaths {
		return BloomFilter{data: []byte{0xff}, settings: settings}, nil
	}
	return buildBloomFromKeyMap(keySet, settings)
}

// treeHasHighBitEntry reports whether t or any reachable subtree contains an
// entry name with a byte >= 0x80, memoizing subtree answers in memo.
func treeHasHighBitEntry(ctx context.Context, t object.Tree, memo map[object.ID]bool) (bool, error) {
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	if t == nil {
		return false, nil
	}
	tid := t.ID()
	if cached, ok := memo[tid]; ok {
		return cached, nil
	}
	entries, err := t.Entries(ctx)
	if err != nil {
		return false, object.AttachSourceErrorID(tid, err)
	}
	for _, e := range entries {
		if hasNonASCIIByte(e.Name()) {
			memo[tid] = true
			return true, nil
		}
		if e.Mode() == object.ModeDir {
			obj, ok := e.Object()
			if !ok || obj == nil {
				return false, &object.UnexpectedObjectTypeError{ID: e.TargetID(), Expected: object.KindTree}
			}
			sub, ok := obj.(object.Tree)
			if !ok {
				return false, &object.UnexpectedObjectTypeError{ID: e.TargetID(), Expected: object.KindTree, Actual: obj.Kind()}
			}
			hasHigh, err := treeHasHighBitEntry(ctx, sub, memo)
			if err != nil {
				return false, err
			}
			if hasHigh {
				memo[tid] = true
				return true, nil
			}
		}
	}
	memo[tid] = false
	return false, nil
}
