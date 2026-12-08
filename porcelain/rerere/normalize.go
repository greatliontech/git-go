package rerere

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"

	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
)

// ConflictIdentity is the immutable hash-algorithm-tagged digest of normalized
// conflicting sides.
//
// ConflictIdentity is a comparable value type suitable for map keys and `==`.
type ConflictIdentity struct {
	format object.Format
	raw    [32]byte
}

// NewConflictIdentity parses a full lowercase hexadecimal conflict digest of
// the exact width of format (40 hex digits for SHA-1, 64 for SHA-256),
// rejecting uppercase letters, non-hex bytes, wrong lengths, and invalid
// formats with [*MalformedDataError].
func NewConflictIdentity(format object.Format, hexDigest string) (ConflictIdentity, error) {
	if !format.Valid() {
		return ConflictIdentity{}, &InvalidOptionsError{
			Operation: "NewConflictIdentity",
			Option:    "Format",
			Reason:    "unrecognized object.Format",
		}
	}
	wantHex := format.HexSize()
	if len(hexDigest) != wantHex {
		return ConflictIdentity{}, &MalformedDataError{
			Operation: "NewConflictIdentity",
			Field:     "identity",
			Reason:    fmt.Sprintf("hex length %d != %d for %s", len(hexDigest), wantHex, format),
		}
	}
	for i := 0; i < len(hexDigest); i++ {
		c := hexDigest[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ConflictIdentity{}, &MalformedDataError{
				Operation: "NewConflictIdentity",
				Field:     "identity",
				Offset:    i,
				HasOffset: true,
				Reason:    "conflict identity must be lowercase hexadecimal",
			}
		}
	}
	var out ConflictIdentity
	out.format = format
	if _, err := hex.Decode(out.raw[:format.RawSize()], []byte(hexDigest)); err != nil {
		return ConflictIdentity{}, &MalformedDataError{
			Operation: "NewConflictIdentity",
			Field:     "identity",
			Cause:     err,
		}
	}
	return out, nil
}

// ConflictIdentityFromRaw constructs a [ConflictIdentity] from raw digest bytes
// of length `format.RawSize()`.
func ConflictIdentityFromRaw(format object.Format, raw []byte) (ConflictIdentity, error) {
	if !format.Valid() {
		return ConflictIdentity{}, &InvalidOptionsError{
			Operation: "ConflictIdentityFromRaw",
			Option:    "Format",
			Reason:    "unrecognized object.Format",
		}
	}
	if len(raw) != format.RawSize() {
		return ConflictIdentity{}, &MalformedDataError{
			Operation: "ConflictIdentityFromRaw",
			Field:     "identity",
			Reason:    fmt.Sprintf("raw digest length %d != %d for %s", len(raw), format.RawSize(), format),
		}
	}
	var out ConflictIdentity
	out.format = format
	copy(out.raw[:format.RawSize()], raw)
	return out, nil
}

// IsZero reports whether id is the zero value.
func (id ConflictIdentity) IsZero() bool {
	return !id.format.Valid()
}

// Format returns the hash algorithm of id.
func (id ConflictIdentity) Format() object.Format {
	return id.format
}

// RawBytes returns a defensive copy of id's raw digest bytes, or nil if unset.
func (id ConflictIdentity) RawBytes() []byte {
	if !id.format.Valid() {
		return nil
	}
	out := make([]byte, id.format.RawSize())
	copy(out, id.raw[:id.format.RawSize()])
	return out
}

// Hex returns the lowercase hexadecimal conflict digest, or "" if unset.
func (id ConflictIdentity) Hex() string {
	if !id.format.Valid() {
		return ""
	}
	return hex.EncodeToString(id.raw[:id.format.RawSize()])
}

// String returns id.Hex().
func (id ConflictIdentity) String() string {
	return id.Hex()
}

// Compare orders two [ConflictIdentity] values deterministically by format then
// unsigned digest bytes.
func (id ConflictIdentity) Compare(other ConflictIdentity) int {
	if id.format != other.format {
		if id.format < other.format {
			return -1
		}
		return 1
	}
	if !id.format.Valid() {
		return 0
	}
	n := id.format.RawSize()
	return bytes.Compare(id.raw[:n], other.raw[:n])
}

// NormalizeOptions configures [Normalize] using plain scalar fields.
type NormalizeOptions struct {
	Format     object.Format
	MarkerSize int
	Path       string
}

// DefaultNormalizeOptions returns standard [NormalizeOptions] for format with
// [mergetext.DefaultMarkerSize] (`7`).
func DefaultNormalizeOptions(format object.Format) NormalizeOptions {
	return NormalizeOptions{
		Format:     format,
		MarkerSize: mergetext.DefaultMarkerSize,
	}
}

// NormalizeResult holds the normalized whole-file preimage/thisimage bytes and
// conflict identity produced by [Normalize].
type NormalizeResult struct {
	HasConflict   bool
	Identity      ConflictIdentity
	Normalized    []byte
	ConflictCount int
}

// RecognizeMarkerLine inspects a physical line (including its trailing `\n`
// when present) against native conflict-marker recognition rules:
//   - exact `markerSize` copies of `<`, `|`, `=`, or `>`,
//   - followed immediately at index `markerSize` by `' '`, `'\t'`, `'\n'`, or
//     `'\r'`, and
//   - for `<` and `>`, that following byte at index `markerSize` must be `' '`.
//
// RecognizeMarkerLine returns `'<', '|', '=', '>'` when recognized, or `0`
// otherwise.
func RecognizeMarkerLine(line []byte, markerSize int) byte {
	if markerSize <= 0 || len(line) < markerSize+1 {
		return 0
	}
	first := line[0]
	switch first {
	case '<', '|', '=', '>':
	default:
		return 0
	}
	for i := 1; i < markerSize; i++ {
		if line[i] != first {
			return 0
		}
	}
	next := line[markerSize]
	if (first == '<' || first == '>') && next != ' ' {
		return 0
	}
	switch next {
	case ' ', '\t', '\n', '\r':
		return first
	default:
		return 0
	}
}

type byteLineCursor struct {
	data   []byte
	offset int
}

func (c *byteLineCursor) nextLine() (line []byte, lineOffset int, ok bool) {
	if c.offset >= len(c.data) {
		return nil, c.offset, false
	}
	start := c.offset
	nl := bytes.IndexByte(c.data[start:], '\n')
	if nl < 0 {
		c.offset = len(c.data)
		return c.data[start:], start, true
	}
	end := start + nl + 1
	c.offset = end
	return c.data[start:end], start, true
}

func appendNormalizedMarker(dst *bytes.Buffer, ch byte, markerSize int) {
	for i := 0; i < markerSize; i++ {
		dst.WriteByte(ch)
	}
	dst.WriteByte('\n')
}

func appendContextUntilNUL(dst *bytes.Buffer, line []byte) {
	if nul := bytes.IndexByte(line, 0); nul >= 0 {
		dst.Write(line[:nul])
		return
	}
	dst.Write(line)
}

type conflictHunkPart uint8

const (
	hunkSide1 conflictHunkPart = iota
	hunkSide2
	hunkAncestor
)

func parseConflictBlock(
	ctx context.Context,
	cur *byteLineCursor,
	markerSize int,
	path string,
	openOffset int,
	hasher *object.RawHasher,
	out *bytes.Buffer,
) error {
	part := hunkSide1
	var one, two bytes.Buffer

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, lineOff, ok := cur.nextLine()
		if !ok {
			return &MalformedDataError{
				Operation: "Normalize",
				Path:      path,
				Field:     "conflict-marker",
				Offset:    openOffset,
				HasOffset: true,
				Reason:    "unterminated conflict hunk before end of file",
			}
		}
		marker := RecognizeMarkerLine(line, markerSize)
		switch marker {
		case '<':
			var nested bytes.Buffer
			if err := parseConflictBlock(ctx, cur, markerSize, path, lineOff, nil, &nested); err != nil {
				return err
			}
			// Nested conflict appends to side 1 when inside outer side 1, and to side 2
			// when inside outer ancestor or outer side 2.
			if part == hunkSide1 {
				one.Write(nested.Bytes())
			} else {
				two.Write(nested.Bytes())
			}
		case '|':
			if part != hunkSide1 {
				return &MalformedDataError{
					Operation: "Normalize",
					Path:      path,
					Field:     "conflict-marker",
					Offset:    lineOff,
					HasOffset: true,
					Reason:    "unexpected '|' ancestor marker outside first conflict side",
				}
			}
			part = hunkAncestor
		case '=':
			if part != hunkSide1 && part != hunkAncestor {
				return &MalformedDataError{
					Operation: "Normalize",
					Path:      path,
					Field:     "conflict-marker",
					Offset:    lineOff,
					HasOffset: true,
					Reason:    "unexpected '=' separator marker in second conflict side",
				}
			}
			part = hunkSide2
		case '>':
			if part != hunkSide2 {
				return &MalformedDataError{
					Operation: "Normalize",
					Path:      path,
					Field:     "conflict-marker",
					Offset:    lineOff,
					HasOffset: true,
					Reason:    "unexpected '>' closing marker before '=' separator",
				}
			}
			s1 := one.Bytes()
			s2 := two.Bytes()
			if bytes.Compare(s1, s2) > 0 {
				s1, s2 = s2, s1
			}
			appendNormalizedMarker(out, '<', markerSize)
			out.Write(s1)
			appendNormalizedMarker(out, '=', markerSize)
			out.Write(s2)
			appendNormalizedMarker(out, '>', markerSize)
			if hasher != nil {
				_, _ = hasher.Write(s1)
				_, _ = hasher.Write([]byte{0})
				_, _ = hasher.Write(s2)
				_, _ = hasher.Write([]byte{0})
			}
			return nil
		default:
			switch part {
			case hunkSide1:
				one.Write(line)
			case hunkAncestor:
				// Discard diff3/zdiff3 ancestor lines.
			case hunkSide2:
				two.Write(line)
			}
		}
	}
}

// Normalize scans data for native conflict markers of width opts.MarkerSize,
// normalizing each conflict block (discarding ancestor sections, sorting both
// sides lexicographically as unsigned byte sequences, and wrapping them in
// unlabeled `<`/`=`/`>` marker lines) while copying surrounding non-conflict
// physical lines up to their first NUL byte and hashing top-level sorted side
// pairs (`side1 + NUL + side2 + NUL`) using opts.Format.
func Normalize(ctx context.Context, data []byte, opts NormalizeOptions) (NormalizeResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in Normalize is misuse")
	}
	if !opts.Format.Valid() {
		return NormalizeResult{}, &InvalidOptionsError{
			Operation: "Normalize",
			Option:    "Format",
			Reason:    "unrecognized object.Format",
		}
	}
	if opts.MarkerSize <= 0 {
		return NormalizeResult{}, &InvalidOptionsError{
			Operation: "Normalize",
			Option:    "MarkerSize",
			Value:     fmt.Sprintf("%d", opts.MarkerSize),
			Reason:    "MarkerSize must be positive",
		}
	}
	if err := ctx.Err(); err != nil {
		return NormalizeResult{}, err
	}

	hasher, err := object.NewRawHasher(opts.Format)
	if err != nil {
		return NormalizeResult{}, err
	}

	cur := byteLineCursor{data: data}
	var out bytes.Buffer
	out.Grow(len(data))
	conflictCount := 0

	for {
		if err := ctx.Err(); err != nil {
			return NormalizeResult{}, err
		}
		line, lineOff, ok := cur.nextLine()
		if !ok {
			break
		}
		if RecognizeMarkerLine(line, opts.MarkerSize) == '<' {
			var block bytes.Buffer
			if err := parseConflictBlock(ctx, &cur, opts.MarkerSize, opts.Path, lineOff, hasher, &block); err != nil {
				return NormalizeResult{}, err
			}
			out.Write(block.Bytes())
			conflictCount++
		} else {
			appendContextUntilNUL(&out, line)
		}
	}

	if conflictCount == 0 {
		return NormalizeResult{
			HasConflict: false,
			Normalized:  out.Bytes(),
		}, nil
	}

	rawID, err := hasher.SumID()
	if err != nil {
		return NormalizeResult{}, err
	}
	id, err := ConflictIdentityFromRaw(opts.Format, rawID.RawBytes())
	if err != nil {
		return NormalizeResult{}, err
	}
	return NormalizeResult{
		HasConflict:   true,
		Identity:      id,
		Normalized:    out.Bytes(),
		ConflictCount: conflictCount,
	}, nil
}
