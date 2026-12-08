package object

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"slices"
)

const (
	// FormatUnset is the zero-value unset [Format].
	FormatUnset Format = 0
	// SHA1 is the 160-bit SHA-1DC Git object hash format.
	SHA1 Format = 1
	// SHA256 is the 256-bit SHA-256 Git object hash format.
	SHA256 Format = 2
	// SHA1RawSize is the byte length of a raw SHA-1 digest (20).
	SHA1RawSize = 20
	// SHA1HexSize is the character length of a hexadecimal SHA-1 digest (40).
	SHA1HexSize = 40
	// SHA256RawSize is the byte length of a raw SHA-256 digest (32).
	SHA256RawSize = 32
	// SHA256HexSize is the character length of a hexadecimal SHA-256 digest (64).
	SHA256HexSize = 64
)

var (
	formatNames    = [...]string{"", "sha1", "sha256", "unknown"}
	formatRawSizes = [...]int{0, SHA1RawSize, SHA256RawSize, 0}

	emptyBlobSHA1 = ID{
		format: SHA1,
		digest: [SHA256RawSize]byte{
			0xe6, 0x9d, 0xe2, 0x9b, 0xb2, 0xd1, 0xd6, 0x43, 0x4b, 0x8b,
			0x29, 0xae, 0x77, 0x5a, 0xd8, 0xc2, 0xe4, 0x8c, 0x53, 0x91,
		},
	}
	emptyBlobSHA256 = ID{
		format: SHA256,
		digest: [SHA256RawSize]byte{
			0x47, 0x3a, 0x0f, 0x4c, 0x3b, 0xe8, 0xa9, 0x36,
			0x81, 0xa2, 0x67, 0xe3, 0xb1, 0xe9, 0xa7, 0xdc,
			0xda, 0x11, 0x85, 0x43, 0x6f, 0xe1, 0x41, 0xf7,
			0x74, 0x91, 0x20, 0xa3, 0x03, 0x72, 0x18, 0x13,
		},
	}
	emptyTreeSHA1 = ID{
		format: SHA1,
		digest: [SHA256RawSize]byte{
			0x4b, 0x82, 0x5d, 0xc6, 0x42, 0xcb, 0x6e, 0xb9, 0xa0, 0x60,
			0xe5, 0x4b, 0xf8, 0xd6, 0x92, 0x88, 0xfb, 0xee, 0x49, 0x04,
		},
	}
	emptyTreeSHA256 = ID{
		format: SHA256,
		digest: [SHA256RawSize]byte{
			0x6e, 0xf1, 0x9b, 0x41, 0x22, 0x5c, 0x53, 0x69,
			0xf1, 0xc1, 0x04, 0xd4, 0x5d, 0x8d, 0x85, 0xef,
			0xa9, 0xb0, 0x57, 0xb5, 0x3b, 0x14, 0xb4, 0xb9,
			0xb9, 0x39, 0xdd, 0x74, 0xde, 0xcc, 0x53, 0x21,
		},
	}
)

type (
	// Format identifies a Git object hash algorithm ([SHA1] or [SHA256]).
	Format uint8
	// Formatter reports the [Format] bound to an object, entry, or store.
	Formatter interface{ Format() Format }
	// ID is an immutable, comparable Git object identifier carrying its [Format]
	// and digest bytes.
	ID struct {
		format Format
		digest [SHA256RawSize]byte
	}
)

// ParseFormat parses a canonical hash format name ("sha1" or "sha256").
func ParseFormat(name string) (Format, error) {
	if i := slices.Index(formatNames[1:3], name); i >= 0 {
		return Format(i + 1), nil
	}
	return 0, &InvalidIDError{Format: FormatUnset}
}

// Valid reports whether f is [SHA1] or [SHA256].
func (f Format) Valid() bool { return f == SHA1 || f == SHA256 }

// String returns the lowercase name of f ("sha1", "sha256", "", or "unknown").
func (f Format) String() string { return formatNames[min(uint(f), 3)] }

// RawSize returns the byte width of a raw digest in f, or 0 when !f.Valid().
func (f Format) RawSize() int { return formatRawSizes[min(uint(f), 3)] }

// HexSize returns the hexadecimal character width of a digest in f, or 0 when !f.Valid().
func (f Format) HexSize() int { return f.RawSize() * 2 }

// NullID returns the format-tagged all-zero null [ID] for f, or [*InvalidIDError] when !f.Valid().
func (f Format) NullID() (ID, error) {
	if !f.Valid() {
		return ID{}, &InvalidIDError{Format: f}
	}
	return ID{format: f}, nil
}

// EmptyBlobID returns the canonical empty-blob [ID] for f, or the zero [ID] when !f.Valid().
func (f Format) EmptyBlobID() ID {
	switch f {
	case SHA1:
		return emptyBlobSHA1
	case SHA256:
		return emptyBlobSHA256
	default:
		return ID{}
	}
}

// IsEmptyBlob reports whether id is the canonical empty-blob [ID] for its hash format.
func IsEmptyBlob(id ID) bool {
	return id.IsSet() && id == id.Format().EmptyBlobID()
}

// EmptyTreeID returns the canonical empty-tree [ID] for f, or the zero [ID] when !f.Valid().
func (f Format) EmptyTreeID() ID {
	switch f {
	case SHA1:
		return emptyTreeSHA1
	case SHA256:
		return emptyTreeSHA256
	default:
		return ID{}
	}
}

// IsEmptyTree reports whether id is the canonical empty-tree [ID] for its hash format.
func IsEmptyTree(id ID) bool {
	return id.IsSet() && id == id.Format().EmptyTreeID()
}

// HashAlgorithmID returns the Git wire hash-algorithm identifier for f (1 for SHA-1, 2 for SHA-256, 0 otherwise).
func (f Format) HashAlgorithmID() uint32 {
	switch f {
	case SHA1:
		return 1
	case SHA256:
		return 2
	default:
		return 0
	}
}

// HashAlgorithmID returns the Git wire hash-algorithm identifier for format, or [*InvalidIDError] when !format.Valid().
func HashAlgorithmID(format Format) (uint32, error) {
	if id := format.HashAlgorithmID(); id != 0 {
		return id, nil
	}
	return 0, &InvalidIDError{Format: format}
}

// FormatFromHashAlgorithmID maps a Git wire hash-algorithm identifier (1 or 2) back to a [Format].
func FormatFromHashAlgorithmID(id uint32) (Format, bool) {
	switch id {
	case 1:
		return SHA1, true
	case 2:
		return SHA256, true
	default:
		return FormatUnset, false
	}
}

// ParseID parses a full-width hexadecimal string into an [ID] of format.
func ParseID(format Format, text string) (ID, error) { return parseHex(format, text) }

// ParseIDBytes parses a full-width hexadecimal byte slice into an [ID] of format.
func ParseIDBytes(format Format, text []byte) (ID, error) { return parseHex(format, text) }
func parseHex[S ~string | ~[]byte](format Format, text S) (ID, error) {
	if !format.Valid() || len(text) != format.HexSize() {
		return ID{}, &InvalidIDError{Format: format}
	}
	var id ID
	if _, err := hex.Decode(id.digest[:format.RawSize()], []byte(text)); err != nil {
		return ID{}, &InvalidIDError{Format: format}
	}
	id.format = format
	return id, nil
}

// IDFromRawBytes constructs an [ID] of format from a raw digest byte slice.
func IDFromRawBytes(format Format, raw []byte) (ID, error) {
	if !format.Valid() || len(raw) != format.RawSize() {
		return ID{}, &InvalidIDError{Format: format}
	}
	id := ID{format: format}
	copy(id.digest[:], raw)
	return id, nil
}

// IsSet reports whether id carries a valid [Format].
func (id ID) IsSet() bool { return id.format.Valid() }

// IsNull reports whether id carries a valid [Format] and an all-zero digest.
func (id ID) IsNull() bool { return id.format.Valid() && id.digest == [SHA256RawSize]byte{} }

// IsAbsent reports whether id has an all-zero digest (either unset or null).
func (id ID) IsAbsent() bool { return id.digest == [SHA256RawSize]byte{} }

// Format returns the hash [Format] of id.
func (id ID) Format() Format { return id.format }

// RawBytes returns a fresh copy of id's raw digest bytes, or nil when !id.IsSet().
func (id ID) RawBytes() []byte {
	if !id.IsSet() {
		return nil
	}
	return slices.Clone(id.digest[:id.format.RawSize()])
}

// AppendRawBytes appends id's raw digest bytes to dst and returns the extended
// slice, or returns dst unchanged when !id.IsSet().
func (id ID) AppendRawBytes(dst []byte) []byte {
	if !id.IsSet() {
		return dst
	}
	return append(dst, id.digest[:id.format.RawSize()]...)
}

// String returns the lowercase hexadecimal representation of id, or "" when !id.IsSet().
func (id ID) String() string {
	if !id.IsSet() {
		return ""
	}
	var buf [SHA256HexSize]byte
	return string(buf[:hex.Encode(buf[:], id.digest[:id.format.RawSize()])])
}

// Compare orders id against other by [Format] and then unsigned digest bytes.
func (id ID) Compare(other ID) int {
	return cmp.Or(cmp.Compare(id.format, other.format), bytes.Compare(id.digest[:id.format.RawSize()], other.digest[:other.format.RawSize()]))
}

// CompareID orders a and b using [ID.Compare].
func CompareID(a, b ID) int { return a.Compare(b) }

// SortIDs sorts ids in ascending [CompareID] order.
func SortIDs(ids []ID) { slices.SortFunc(ids, CompareID) }

func checkFormatMatch(expected, actual Format, id ID) error {
	if actual.Valid() && actual != expected {
		return &FormatMismatchError{Expected: expected, Actual: actual, ID: id}
	}
	return nil
}
func checkObjectFormat(format Format, obj Object) error {
	if obj == nil {
		return nil
	}
	return cmp.Or(checkFormatMatch(format, obj.Format(), obj.ID()), checkFormatMatch(format, obj.ID().Format(), obj.ID()))
}
func checkEntryFormat(format Format, e Entry) error {
	if e == nil {
		return nil
	}
	obj, _ := e.Object()
	return cmp.Or(checkFormatMatch(format, e.Format(), e.TargetID()), checkFormatMatch(format, e.TargetID().Format(), e.TargetID()), checkObjectFormat(format, obj))
}
