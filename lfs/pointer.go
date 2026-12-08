package lfs

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/greatliontech/git-go/object"
)

const (
	// MaxPointerBytes is the exclusive 1024-byte ceiling for LFS pointer
	// recognition, parsing, and encoding.
	MaxPointerBytes = 1024

	// MaxPayloadHashDomainBytes is the maximum representable payload size in the
	// SHA-256 hash domain (`2^61 - 1`).
	MaxPayloadHashDomainBytes int64 = (int64(1) << 61) - 1

	// VersionSpecV1 is the canonical Git LFS v1 pointer specification URL.
	VersionSpecV1 = "https://git-lfs.github.com/spec/v1"
	// VersionHawserV1 is the legacy Hawser v1 pointer specification URL accepted on parse.
	VersionHawserV1 = "https://hawser.github.com/spec/v1"
	// VersionGitMediaV2 is the legacy git-media v2 pointer specification URL accepted on parse.
	VersionGitMediaV2 = "http://git-media.io/v/2"

	oidPrefix = "sha256:"
)

// emptySHA256Bytes is SHA-256("") = e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855.
var emptySHA256Bytes = [32]byte{
	0xe3, 0xb0, 0xc4, 0x42, 0x98, 0xfc, 0x1c, 0x14,
	0x9a, 0xfb, 0xf4, 0xc8, 0x99, 0x6f, 0xb9, 0x24,
	0x27, 0xae, 0x41, 0xe4, 0x64, 0x9b, 0x93, 0x4c,
	0xa4, 0x95, 0x99, 0x1b, 0x78, 0x52, 0xb8, 0x55,
}

// OID is an immutable, comparable 32-byte SHA-256 payload digest independent of
// the repository's Git object hash format.
type OID struct {
	digest [32]byte
	set    bool
}

// EmptyPayloadOID returns the canonical SHA-256 digest of zero payload bytes.
func EmptyPayloadOID() OID {
	return OID{digest: emptySHA256Bytes, set: true}
}

// OIDFromBytes constructs a set [OID] from a 32-byte SHA-256 digest.
func OIDFromBytes(sum [32]byte) OID {
	return OID{digest: sum, set: true}
}

// OIDFromRawID converts a SHA-256 [object.ID] produced by
// [object.NewRawHasher]([object.SHA256]) into an [OID].
func OIDFromRawID(id object.ID) (OID, error) {
	if !id.IsSet() || id.Format() != object.SHA256 {
		return OID{}, &InvalidOptionsError{
			Option: "OID",
			Reason: "expected a set SHA-256 digest",
		}
	}
	raw := id.RawBytes()
	if len(raw) != 32 {
		return OID{}, &InvalidOptionsError{
			Option: "OID",
			Reason: "unexpected digest byte length",
		}
	}
	var out [32]byte
	copy(out[:], raw)
	return OID{digest: out, set: true}, nil
}

// ParseOID parses a 64-character lowercase ASCII hexadecimal SHA-256 digest
// without a `sha256:` prefix.
func ParseOID(hexStr string) (OID, error) {
	if len(hexStr) != 64 {
		return OID{}, &InvalidOptionsError{
			Option: "OID",
			Value:  hexStr,
			Reason: "SHA-256 digest must be 64 lowercase hexadecimal characters",
		}
	}
	for i := 0; i < 64; i++ {
		c := hexStr[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return OID{}, &InvalidOptionsError{
				Option: "OID",
				Value:  hexStr,
				Reason: "SHA-256 digest must use lowercase ASCII hexadecimal digits",
			}
		}
	}
	var sum [32]byte
	if _, err := hex.Decode(sum[:], []byte(hexStr)); err != nil {
		return OID{}, &InvalidOptionsError{
			Option: "OID",
			Value:  hexStr,
			Reason: "invalid hexadecimal SHA-256 digest",
			Cause:  err,
		}
	}
	return OID{digest: sum, set: true}, nil
}

// MustParseOID parses hexStr via [ParseOID] and panics on invalid input.
func MustParseOID(hexStr string) OID {
	oid, err := ParseOID(hexStr)
	if err != nil {
		panic(err)
	}
	return oid
}

// ParsePrefixedOID parses `sha256:<64-lowercase-hex>` under the pointer oid
// grammar.
func ParsePrefixedOID(raw string) (OID, error) {
	hexPart, ok := strings.CutPrefix(raw, oidPrefix)
	if !ok || len(hexPart) != 64 {
		return OID{}, &InvalidPointerError{
			Field:  "oid",
			Reason: "oid must be sha256: followed by 64 lowercase hexadecimal digits",
		}
	}
	for i := 0; i < 64; i++ {
		c := hexPart[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return OID{}, &InvalidPointerError{
				Field:  "oid",
				Reason: "oid hexadecimal digits must be lowercase ASCII 0-9a-f",
			}
		}
	}
	var sum [32]byte
	_, _ = hex.Decode(sum[:], []byte(hexPart))
	return OID{digest: sum, set: true}, nil
}

// IsSet reports whether o holds an initialized 32-byte SHA-256 digest.
func (o OID) IsSet() bool { return o.set }

// IsEmptyPayload reports whether o equals [EmptyPayloadOID].
func (o OID) IsEmptyPayload() bool { return o.set && o.digest == emptySHA256Bytes }

// Bytes returns the raw 32-byte digest (all zeros when unset).
func (o OID) Bytes() [32]byte { return o.digest }

// Hex returns the 64-character lowercase hexadecimal digest, or "" when unset.
func (o OID) Hex() string {
	if !o.set {
		return ""
	}
	return hex.EncodeToString(o.digest[:])
}

// Prefixed returns `"sha256:" + o.Hex()`, or "" when unset.
func (o OID) Prefixed() string {
	if !o.set {
		return ""
	}
	return oidPrefix + hex.EncodeToString(o.digest[:])
}

// String returns the 64-character lowercase hexadecimal digest, or "" when unset.
func (o OID) String() string { return o.Hex() }

// PayloadHasher computes streaming SHA-256 payload digests and byte counts over
// [object.NewRawHasher]([object.SHA256]) without importing crypto/sha256
// directly.
type PayloadHasher struct {
	raw  *object.RawHasher
	size int64
}

// NewPayloadHasher constructs a fresh streaming SHA-256 [PayloadHasher].
func NewPayloadHasher() *PayloadHasher {
	h, err := object.NewRawHasher(object.SHA256)
	if err != nil {
		panic(err)
	}
	return &PayloadHasher{raw: h}
}

// Write hashes p and advances the byte count, failing with [ErrInvalidOptions]
// if the cumulative length reaches `2^61` bytes.
func (h *PayloadHasher) Write(p []byte) (int, error) {
	if h == nil || h.raw == nil {
		return 0, &InvalidOptionsError{Op: "hash", Option: "PayloadHasher", Reason: "nil PayloadHasher"}
	}
	if int64(len(p)) > MaxPayloadHashDomainBytes-h.size {
		return 0, &InvalidOptionsError{
			Op:     "hash",
			Option: "Size",
			Reason: "payload size exceeds SHA-256 message domain (< 2^61 bytes)",
		}
	}
	_, _ = h.raw.Write(p)
	h.size += int64(len(p))
	return len(p), nil
}

// Size returns the number of bytes written to h so far.
func (h *PayloadHasher) Size() int64 {
	if h == nil {
		return 0
	}
	return h.size
}

// SumPair returns the finalized [PayloadPair] for the bytes written to h.
func (h *PayloadHasher) SumPair() (PayloadPair, error) {
	if h == nil || h.raw == nil {
		return PayloadPair{}, &InvalidOptionsError{Op: "hash", Option: "PayloadHasher", Reason: "nil PayloadHasher"}
	}
	id, err := h.raw.SumID()
	if err != nil {
		return PayloadPair{}, err
	}
	oid, err := OIDFromRawID(id)
	if err != nil {
		return PayloadPair{}, err
	}
	return PayloadPair{OID: oid, Size: h.size}, nil
}

// HashBytes computes the [PayloadPair] for data in memory.
func HashBytes(data []byte) (PayloadPair, error) {
	h := NewPayloadHasher()
	if _, err := h.Write(data); err != nil {
		return PayloadPair{}, err
	}
	return h.SumPair()
}

// PayloadPair identifies an LFS payload by its SHA-256 [OID] and byte length.
type PayloadPair struct {
	OID  OID
	Size int64
}

// IsZero reports whether p is the unset zero-value [PayloadPair] (`!p.OID.IsSet() && p.Size == 0`).
func (p PayloadPair) IsZero() bool {
	return !p.OID.IsSet() && p.Size == 0
}

// ValidateForStorage checks that p carries a set [OID] and a size in `[0, 2^61
// - 1]`.
func (p PayloadPair) ValidateForStorage(op string) error {
	if !p.OID.IsSet() {
		return &InvalidOptionsError{
			Op:     op,
			Option: "OID",
			Reason: "unset SHA-256 payload digest",
		}
	}
	if p.Size < 0 {
		return &InvalidOptionsError{
			Op:     op,
			Option: "Size",
			Value:  strconv.FormatInt(p.Size, 10),
			Reason: "payload size must be non-negative",
		}
	}
	if p.Size > MaxPayloadHashDomainBytes {
		return &InvalidOptionsError{
			Op:     op,
			Option: "Size",
			Value:  strconv.FormatInt(p.Size, 10),
			Reason: "payload size reaches or exceeds 2^61 bytes",
		}
	}
	if p.Size == 0 && !p.OID.IsEmptyPayload() {
		return &InvalidOptionsError{
			Op:     op,
			Option: "OID",
			Value:  p.OID.Hex(),
			Reason: "zero-byte payload must carry the SHA-256 of empty content",
		}
	}
	return nil
}

// ExtensionRecord describes one `ext-<priority>-<name> sha256:<hex>` record in
// an LFS [Pointer].
type ExtensionRecord struct {
	Priority int
	Name     string
	InputOID OID
}

// Pointer represents a decoded LFS pointer together with its original raw bytes
// and canonicality status.
type Pointer struct {
	version    string
	oid        OID
	size       int64
	extensions []ExtensionRecord
	raw        []byte
	canonical  bool
}

// Version returns the parsed version URL (or [VersionSpecV1] for zero-byte input).
func (p Pointer) Version() string { return p.version }

// OID returns the payload SHA-256 digest recorded in p.
func (p Pointer) OID() OID { return p.oid }

// Size returns the payload byte length recorded in p.
func (p Pointer) Size() int64 { return p.size }

// Pair returns the `(OID, Size)` [PayloadPair] recorded in p.
func (p Pointer) Pair() PayloadPair { return PayloadPair{OID: p.oid, Size: p.size} }

// IsZeroSize reports whether p denotes a zero-length payload (`Size() == 0`).
func (p Pointer) IsZeroSize() bool { return p.size == 0 }

// Extensions returns a copy of p's extension records sorted by increasing priority.
func (p Pointer) Extensions() []ExtensionRecord { return slices.Clone(p.extensions) }

// RawBytes returns a copy of the exact original pointer bytes parsed into p.
func (p Pointer) RawBytes() []byte { return bytes.Clone(p.raw) }

// Canonical reports whether the original pointer bytes match canonical encoding
// byte-for-byte.
func (p Pointer) Canonical() bool { return p.canonical }

func isAcceptedVersion(v string) bool {
	return v == VersionSpecV1 || v == VersionHawserV1 || v == VersionGitMediaV2
}

func isASCIIWordInitial(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func parsePointerExtensionKey(key string) (priority int, name string, ok bool) {
	rest, hasPfx := strings.CutPrefix(key, "ext-")
	if !hasPfx || len(rest) < 3 {
		return 0, "", false
	}
	if rest[0] < '0' || rest[0] > '9' || rest[1] != '-' {
		return 0, "", false
	}
	extName := rest[2:]
	if len(extName) == 0 || !isASCIIWordInitial(extName[0]) {
		return 0, "", false
	}
	// Ensure no ASCII space or control characters inside the key.
	for i := 0; i < len(extName); i++ {
		if extName[i] <= 0x20 || extName[i] == 0x7f {
			return 0, "", false
		}
	}
	return int(rest[0] - '0'), extName, true
}

func parsePointerSizeValue(val string, offset int) (int64, error) {
	if val == "" {
		return 0, &InvalidPointerError{
			Field:     "size",
			Offset:    offset,
			HasOffset: true,
			Reason:    "empty size value",
		}
	}
	s := val
	neg := false
	switch s[0] {
	case '+':
		s = s[1:]
	case '-':
		neg = true
		s = s[1:]
	}
	if s == "" {
		return 0, &InvalidPointerError{
			Field:     "size",
			Offset:    offset,
			HasOffset: true,
			Reason:    "size sign must be followed by decimal digits",
		}
	}
	var acc uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, &InvalidPointerError{
				Field:     "size",
				Offset:    offset,
				HasOffset: true,
				Reason:    "size must contain only ASCII decimal digits",
			}
		}
		d := uint64(c - '0')
		if neg {
			if d != 0 {
				return 0, &InvalidPointerError{
					Field:     "size",
					Offset:    offset,
					HasOffset: true,
					Reason:    "negative non-zero size is invalid",
				}
			}
			continue
		}
		if acc > (uint64(math.MaxInt64)-d)/10 {
			return 0, &InvalidPointerError{
				Field:     "size",
				Offset:    offset,
				HasOffset: true,
				Reason:    "size overflows 64-bit signed integer",
			}
		}
		acc = acc*10 + d
	}
	return int64(acc), nil
}

// RecognizePointer classifies complete blob bytes as an LFS [Pointer] iff
// `len(data) < 1024` and [ParsePointer] accepts the complete input. Non-pointer
// inputs return `(Pointer{}, false)` without error.
func RecognizePointer(data []byte) (Pointer, bool) {
	if len(data) >= MaxPointerBytes {
		return Pointer{}, false
	}
	p, err := ParsePointer(data)
	if err != nil {
		return Pointer{}, false
	}
	return p, true
}

// ParsePointer parses data under the LFS pointer wire grammar.
func ParsePointer(data []byte) (Pointer, error) {
	if len(data) >= MaxPointerBytes {
		return Pointer{}, &InvalidPointerError{
			Field:     "pointer",
			Offset:    MaxPointerBytes,
			HasOffset: true,
			Reason:    fmt.Sprintf("pointer length %d must be fewer than %d bytes", len(data), MaxPointerBytes),
		}
	}
	if len(data) == 0 {
		return Pointer{
			version:   VersionSpecV1,
			oid:       EmptyPayloadOID(),
			size:      0,
			raw:       nil,
			canonical: true,
		}, nil
	}
	if !utf8.Valid(data) {
		return Pointer{}, &InvalidPointerError{
			Field:     "pointer",
			Offset:    invalidUTF8Offset(data),
			HasOffset: true,
			Reason:    "pointer bytes are not valid UTF-8",
		}
	}

	str := string(data)
	startOff := 0
	for startOff < len(str) {
		r, w := utf8.DecodeRuneInString(str[startOff:])
		if !unicode.IsSpace(r) {
			break
		}
		startOff += w
	}
	endOff := len(str)
	for endOff > startOff {
		r, w := utf8.DecodeLastRuneInString(str[:endOff])
		if !unicode.IsSpace(r) {
			break
		}
		endOff -= w
	}

	trimmed := str[startOff:endOff]
	if trimmed == "" {
		return Pointer{}, &InvalidPointerError{
			Field:     "version",
			Offset:    startOff,
			HasOffset: true,
			Reason:    "missing required version line",
		}
	}

	// Required ordinary keys appear strictly in order:
	//   stage 0 -> expecting version (or ext-*)
	//   stage 1 -> expecting oid (or ext-*)
	//   stage 2 -> expecting size (or ext-*)
	//   stage 3 -> after size: no non-empty line allowed
	stage := 0
	var (
		version string
		oid     OID
		size    int64
	)
	extByPriority := make(map[int]ExtensionRecord)
	extKeyByPriority := make(map[int]string)

	linePos := startOff
	rem := trimmed
	for {
		var rawLine string
		nl := strings.IndexByte(rem, '\n')
		if nl >= 0 {
			rawLine = rem[:nl]
		} else {
			rawLine = rem
		}
		line := strings.TrimSuffix(rawLine, "\r")
		if line != "" {
			if stage == 3 {
				return Pointer{}, &InvalidPointerError{
					Field:     "size",
					Offset:    linePos,
					HasOffset: true,
					Reason:    "unexpected non-empty line after size",
				}
			}
			sp := strings.IndexByte(line, ' ')
			if sp <= 0 {
				return Pointer{}, &InvalidPointerError{
					Field:     "line",
					Offset:    linePos,
					HasOffset: true,
					Reason:    "pointer line must contain key and value separated by ASCII space",
				}
			}
			key := line[:sp]
			val := line[sp+1:]
			valOffset := linePos + sp + 1

			if strings.HasPrefix(key, "ext-") {
				prio, extName, ok := parsePointerExtensionKey(key)
				if !ok {
					return Pointer{}, &InvalidPointerError{
						Field:     key,
						Offset:    linePos,
						HasOffset: true,
						Reason:    "malformed extension key",
					}
				}
				if prevKey, exists := extKeyByPriority[prio]; exists && prevKey != key {
					return Pointer{}, &InvalidPointerError{
						Field:     key,
						Offset:    linePos,
						HasOffset: true,
						Reason:    fmt.Sprintf("conflicting extension keys %q and %q share priority %d", prevKey, key, prio),
					}
				}
				extOID, err := ParsePrefixedOID(val)
				if err != nil {
					return Pointer{}, &InvalidPointerError{
						Field:     key,
						Offset:    valOffset,
						HasOffset: true,
						Reason:    "extension value must be sha256:<64-lowercase-hex>",
						Cause:     err,
					}
				}
				extKeyByPriority[prio] = key
				extByPriority[prio] = ExtensionRecord{
					Priority: prio,
					Name:     extName,
					InputOID: extOID,
				}
			} else {
				switch key {
				case "version":
					if stage != 0 {
						return Pointer{}, &InvalidPointerError{
							Field:     "version",
							Offset:    linePos,
							HasOffset: true,
							Reason:    "duplicate or out-of-order version key",
						}
					}
					if !isAcceptedVersion(val) {
						return Pointer{}, &InvalidPointerError{
							Field:     "version",
							Offset:    valOffset,
							HasOffset: true,
							Reason:    fmt.Sprintf("unsupported pointer version %q", val),
						}
					}
					version = val
					stage = 1
				case "oid":
					if stage != 1 {
						reason := "oid must appear after version and before size"
						if stage > 1 {
							reason = "duplicate or out-of-order oid key"
						}
						return Pointer{}, &InvalidPointerError{
							Field:     "oid",
							Offset:    linePos,
							HasOffset: true,
							Reason:    reason,
						}
					}
					parsedOID, err := ParsePrefixedOID(val)
					if err != nil {
						return Pointer{}, &InvalidPointerError{
							Field:     "oid",
							Offset:    valOffset,
							HasOffset: true,
							Reason:    "invalid oid value",
							Cause:     err,
						}
					}
					oid = parsedOID
					stage = 2
				case "size":
					if stage != 2 {
						return Pointer{}, &InvalidPointerError{
							Field:     "size",
							Offset:    linePos,
							HasOffset: true,
							Reason:    "size must appear after version and oid",
						}
					}
					parsedSize, err := parsePointerSizeValue(val, valOffset)
					if err != nil {
						return Pointer{}, err
					}
					size = parsedSize
					stage = 3
				default:
					return Pointer{}, &InvalidPointerError{
						Field:     key,
						Offset:    linePos,
						HasOffset: true,
						Reason:    fmt.Sprintf("unknown pointer key %q", key),
					}
				}
			}
		}
		if nl < 0 {
			break
		}
		linePos += nl + 1
		rem = rem[nl+1:]
	}

	switch stage {
	case 0:
		return Pointer{}, &InvalidPointerError{
			Field:     "version",
			Offset:    startOff,
			HasOffset: true,
			Reason:    "missing required version key",
		}
	case 1:
		return Pointer{}, &InvalidPointerError{
			Field:     "oid",
			Offset:    endOff,
			HasOffset: true,
			Reason:    "missing required oid key",
		}
	case 2:
		return Pointer{}, &InvalidPointerError{
			Field:     "size",
			Offset:    endOff,
			HasOffset: true,
			Reason:    "missing required size key",
		}
	}

	var exts []ExtensionRecord
	if len(extByPriority) > 0 {
		exts = make([]ExtensionRecord, 0, len(extByPriority))
		for _, rec := range extByPriority {
			exts = append(exts, rec)
		}
		slices.SortFunc(exts, func(a, b ExtensionRecord) int {
			return cmp.Compare(a.Priority, b.Priority)
		})
	}

	canonBytes, cErr := EncodePointer(oid, size, exts)
	isCanon := cErr == nil && bytes.Equal(data, canonBytes)

	return Pointer{
		version:    version,
		oid:        oid,
		size:       size,
		extensions: exts,
		raw:        bytes.Clone(data),
		canonical:  isCanon,
	}, nil
}

// EncodePointer encodes `(oid, size, exts)` into canonical LFS pointer bytes.
//
// Zero-size pointers encode as an empty byte slice (`len == 0`); positive-size
// pointers emit `version`, extensions in increasing priority `0..9`, `oid`, and
// `size` with LF terminators and reject outputs of 1024 bytes or more with
// [*InvalidPointerError].
func EncodePointer(oid OID, size int64, exts []ExtensionRecord) ([]byte, error) {
	if size < 0 || size > MaxPayloadHashDomainBytes {
		return nil, &InvalidPointerError{
			Field:  "size",
			Reason: "pointer size must be in [0, 2^61 - 1]",
		}
	}
	if size > 0 && !oid.IsSet() {
		return nil, &InvalidPointerError{
			Field:  "oid",
			Reason: "positive-size pointer requires a set SHA-256 oid",
		}
	}

	var sortedExts []ExtensionRecord
	if len(exts) > 0 {
		sortedExts = slices.Clone(exts)
		seenPrio := make(map[int]string, len(sortedExts))
		for _, rec := range sortedExts {
			if rec.Priority < 0 || rec.Priority > 9 {
				return nil, &InvalidPointerError{
					Field:  fmt.Sprintf("ext-%d-%s", rec.Priority, rec.Name),
					Reason: "pointer extension priority must be a single digit 0..9",
				}
			}
			if !utf8.ValidString(rec.Name) {
				return nil, &InvalidPointerError{
					Field:  "ext",
					Reason: "extension name must be valid UTF-8",
				}
			}
			key := fmt.Sprintf("ext-%d-%s", rec.Priority, rec.Name)
			if _, _, ok := parsePointerExtensionKey(key); !ok {
				return nil, &InvalidPointerError{
					Field:  key,
					Reason: "invalid pointer extension name",
				}
			}
			if !rec.InputOID.IsSet() {
				return nil, &InvalidPointerError{
					Field:  key,
					Reason: "extension input oid is unset",
				}
			}
			if prev, dup := seenPrio[rec.Priority]; dup {
				return nil, &InvalidPointerError{
					Field:  key,
					Reason: fmt.Sprintf("duplicate pointer extension priority %d (%q)", rec.Priority, prev),
				}
			}
			seenPrio[rec.Priority] = key
		}
		slices.SortFunc(sortedExts, func(a, b ExtensionRecord) int {
			return cmp.Compare(a.Priority, b.Priority)
		})
	}
	if size == 0 {
		return []byte{}, nil
	}

	var b bytes.Buffer
	_, _ = fmt.Fprintf(&b, "version %s\n", VersionSpecV1)
	for _, rec := range sortedExts {
		_, _ = fmt.Fprintf(&b, "ext-%d-%s %s\n", rec.Priority, rec.Name, rec.InputOID.Prefixed())
	}
	_, _ = fmt.Fprintf(&b, "oid %s\n", oid.Prefixed())
	_, _ = fmt.Fprintf(&b, "size %d\n", size)

	out := b.Bytes()
	if len(out) >= MaxPointerBytes {
		return nil, &InvalidPointerError{
			Field:     "pointer",
			Offset:    MaxPointerBytes,
			HasOffset: true,
			Reason:    fmt.Sprintf("encoded pointer length %d reaches or exceeds %d bytes", len(out), MaxPointerBytes),
		}
	}
	return out, nil
}

func invalidUTF8Offset(b []byte) int {
	off := 0
	for off < len(b) {
		r, w := utf8.DecodeRune(b[off:])
		if r == utf8.RuneError && w == 1 {
			return off
		}
		off += w
	}
	return 0
}
