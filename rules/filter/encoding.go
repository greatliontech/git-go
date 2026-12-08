package filter

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"unicode/utf8"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

// ByteOrder selects the platform or explicit byte order emitted for outbound
// UTF-16 and UTF-32 streams and assumed for BOM-less UTF-16LE-BOM inbound
// streams.
type ByteOrder uint8

const (
	// ByteOrderUnset indicates no byte order was specified.
	ByteOrderUnset ByteOrder = 0
	// ByteOrderLittle selects little-endian byte order.
	ByteOrderLittle ByteOrder = 1
	// ByteOrderBig selects big-endian byte order.
	ByteOrderBig ByteOrder = 2
)

// Valid reports whether o is [ByteOrderLittle] or [ByteOrderBig].
func (o ByteOrder) Valid() bool {
	return o == ByteOrderLittle || o == ByteOrderBig
}

// String returns the canonical name of o.
func (o ByteOrder) String() string {
	switch o {
	case ByteOrderUnset:
		return "unset"
	case ByteOrderLittle:
		return "little-endian"
	case ByteOrderBig:
		return "big-endian"
	default:
		return fmt.Sprintf("ByteOrder(%d)", uint8(o))
	}
}

// EncodingDirection selects whether [EncodingConverter] decodes working-tree
// bytes into UTF-8 or encodes UTF-8 into working-tree bytes.
type EncodingDirection uint8

const (
	// EncodeToUTF8 decodes declared working-tree encoding bytes into UTF-8.
	EncodeToUTF8 EncodingDirection = 1
	// EncodeFromUTF8 encodes stored UTF-8 bytes into the declared working-tree encoding.
	EncodeFromUTF8 EncodingDirection = 2
)

// Valid reports whether d is [EncodeToUTF8] or [EncodeFromUTF8].
func (d EncodingDirection) Valid() bool {
	return d == EncodeToUTF8 || d == EncodeFromUTF8
}

// String returns the canonical name of d.
func (d EncodingDirection) String() string {
	switch d {
	case EncodeToUTF8:
		return "to-utf8"
	case EncodeFromUTF8:
		return "from-utf8"
	default:
		return fmt.Sprintf("EncodingDirection(%d)", uint8(d))
	}
}

// EncodingConverter translates byte streams between a declared working-tree
// character encoding and canonical UTF-8.
type EncodingConverter interface {
	SupportsEncoding(codec string, dir EncodingDirection) bool
	ConvertEncoding(ctx context.Context, codec string, dir EncodingDirection, src io.Reader) (io.ReadCloser, error)
}

// RoundTripChecker decides whether inbound decoding for codec must verify that
// re-encoding the resulting UTF-8 reproduces the original input bytes.
type RoundTripChecker interface {
	CheckRoundTrip(codec string) bool
}

// RoundTripCheckerFunc adapts an ordinary function to [RoundTripChecker].
type RoundTripCheckerFunc func(codec string) bool

// CheckRoundTrip invokes f(codec), or returns false when f is nil.
func (f RoundTripCheckerFunc) CheckRoundTrip(codec string) bool {
	if f == nil {
		return false
	}
	return f(codec)
}

func asciiLower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if asciiLower(a[i]) != asciiLower(b[i]) {
			return false
		}
	}
	return true
}

func skipUTFPrefix(s string) (string, bool) {
	if len(s) < 3 {
		return "", false
	}
	if asciiLower(s[0]) != 'u' || asciiLower(s[1]) != 't' || asciiLower(s[2]) != 'f' {
		return "", false
	}
	rest := s[3:]
	if len(rest) > 0 && rest[0] == '-' {
		rest = rest[1:]
	}
	return rest, true
}

// SameUTFEncoding reports whether a and b name the same UTF encoding alias,
// matching an ASCII case-insensitive "utf" prefix, an optional single '-', and
// an ASCII case-insensitive remainder (for example "UTF-16BE" and "utf16be").
func SameUTFEncoding(a, b string) bool {
	ra, okA := skipUTFPrefix(a)
	rb, okB := skipUTFPrefix(b)
	if !okA || !okB {
		return false
	}
	return asciiEqualFold(ra, rb)
}

// IsUTF8Encoding reports whether name is a UTF-8 alias ("UTF-8", "utf8", etc.).
func IsUTF8Encoding(name string) bool {
	return SameUTFEncoding("UTF-8", name)
}

var (
	utf16BEBOM = [2]byte{0xFE, 0xFF}
	utf16LEBOM = [2]byte{0xFF, 0xFE}
	utf32BEBOM = [4]byte{0x00, 0x00, 0xFE, 0xFF}
	utf32LEBOM = [4]byte{0xFF, 0xFE, 0x00, 0x00}
)

func hasUTF16BEBOM(data []byte) bool {
	return len(data) >= 2 && data[0] == utf16BEBOM[0] && data[1] == utf16BEBOM[1]
}

func hasUTF16LEBOM(data []byte) bool {
	return len(data) >= 2 && data[0] == utf16LEBOM[0] && data[1] == utf16LEBOM[1]
}

func hasUTF32BEBOM(data []byte) bool {
	return len(data) >= 4 && bytes.Equal(data[:4], utf32BEBOM[:])
}

func hasUTF32LEBOM(data []byte) bool {
	return len(data) >= 4 && bytes.Equal(data[:4], utf32LEBOM[:])
}

func validateInboundUTFBOM(codec string, data []byte, path string) error {
	if len(data) == 0 {
		return nil
	}
	if (SameUTFEncoding(codec, "UTF-16BE") || SameUTFEncoding(codec, "UTF-16LE")) &&
		(hasUTF16BEBOM(data) || hasUTF16LEBOM(data)) {
		return &EncodingError{
			Path:      path,
			Direction: worktree.FilterClean,
			Codec:     codec,
			Operation: "bom",
			Reason:    "byte-order mark is prohibited for explicit-endian UTF-16",
		}
	}
	if (SameUTFEncoding(codec, "UTF-32BE") || SameUTFEncoding(codec, "UTF-32LE")) &&
		(hasUTF32BEBOM(data) || hasUTF32LEBOM(data)) {
		return &EncodingError{
			Path:      path,
			Direction: worktree.FilterClean,
			Codec:     codec,
			Operation: "bom",
			Reason:    "byte-order mark is prohibited for explicit-endian UTF-32",
		}
	}
	if SameUTFEncoding(codec, "UTF-16") && !(hasUTF16BEBOM(data) || hasUTF16LEBOM(data)) {
		return &EncodingError{
			Path:      path,
			Direction: worktree.FilterClean,
			Codec:     codec,
			Operation: "bom",
			Reason:    "byte-order mark is required for UTF-16",
		}
	}
	if SameUTFEncoding(codec, "UTF-32") && !(hasUTF32BEBOM(data) || hasUTF32LEBOM(data)) {
		return &EncodingError{
			Path:      path,
			Direction: worktree.FilterClean,
			Codec:     codec,
			Operation: "bom",
			Reason:    "byte-order mark is required for UTF-32",
		}
	}
	return nil
}

type utfCodecKind uint8

const (
	utfCodecUnknown utfCodecKind = iota
	utfCodec8
	utfCodec16
	utfCodec16LE
	utfCodec16BE
	utfCodec16LEBOM
	utfCodec16BEBOM
	utfCodec32
	utfCodec32LE
	utfCodec32BE
)

func classifyUTFCodec(codec string, dir EncodingDirection) (utfCodecKind, bool) {
	if !dir.Valid() {
		return utfCodecUnknown, false
	}
	switch {
	case SameUTFEncoding(codec, "UTF-8"):
		return utfCodec8, true
	case SameUTFEncoding(codec, "UTF-16"):
		return utfCodec16, true
	case SameUTFEncoding(codec, "UTF-16LE"):
		return utfCodec16LE, true
	case SameUTFEncoding(codec, "UTF-16BE"):
		return utfCodec16BE, true
	case SameUTFEncoding(codec, "UTF-16LE-BOM"):
		return utfCodec16LEBOM, true
	case SameUTFEncoding(codec, "UTF-16BE-BOM"):
		if dir == EncodeFromUTF8 {
			return utfCodec16BEBOM, true
		}
		return utfCodecUnknown, false
	case SameUTFEncoding(codec, "UTF-32"):
		return utfCodec32, true
	case SameUTFEncoding(codec, "UTF-32LE"):
		return utfCodec32LE, true
	case SameUTFEncoding(codec, "UTF-32BE"):
		return utfCodec32BE, true
	default:
		return utfCodecUnknown, false
	}
}

// UnicodeConverter implements [EncodingConverter] for strict UTF-8, UTF-16, and
// UTF-32 encodings and their BOM/endianness variants without replacement
// characters.
type UnicodeConverter struct {
	order ByteOrder
}

var _ EncodingConverter = (*UnicodeConverter)(nil)

// NewUnicodeConverter constructs a [UnicodeConverter] with the given default
// platform [ByteOrder] ([ByteOrderLittle] or [ByteOrderBig]).
func NewUnicodeConverter(order ByteOrder) (*UnicodeConverter, error) {
	if !order.Valid() {
		return nil, &InvalidOptionsError{
			Option: "ByteOrder",
			Value:  order.String(),
			Reason: "byte order must be little-endian or big-endian",
		}
	}
	return &UnicodeConverter{order: order}, nil
}

// DefaultUnicodeConverter returns a [UnicodeConverter] using [ByteOrderLittle].
func DefaultUnicodeConverter() *UnicodeConverter {
	return &UnicodeConverter{order: ByteOrderLittle}
}

// ByteOrder returns c's configured default [ByteOrder].
func (c *UnicodeConverter) ByteOrder() ByteOrder {
	if c == nil {
		return ByteOrderUnset
	}
	if !c.order.Valid() {
		return ByteOrderLittle
	}
	return c.order
}

// AcceptedNames returns the canonical encoding names supported by c in dir.
func (c *UnicodeConverter) AcceptedNames(dir EncodingDirection) []string {
	switch dir {
	case EncodeToUTF8:
		return []string{
			"UTF-8",
			"UTF-16",
			"UTF-16LE",
			"UTF-16BE",
			"UTF-16LE-BOM",
			"UTF-32",
			"UTF-32LE",
			"UTF-32BE",
		}
	case EncodeFromUTF8:
		return []string{
			"UTF-8",
			"UTF-16",
			"UTF-16LE",
			"UTF-16BE",
			"UTF-16LE-BOM",
			"UTF-16BE-BOM",
			"UTF-32",
			"UTF-32LE",
			"UTF-32BE",
		}
	default:
		return nil
	}
}

// SupportsEncoding reports whether c supports codec in dir.
func (c *UnicodeConverter) SupportsEncoding(codec string, dir EncodingDirection) bool {
	if c == nil {
		return false
	}
	_, ok := classifyUTFCodec(codec, dir)
	return ok
}

func readAllWithContext(ctx context.Context, r io.Reader) ([]byte, error) {
	var out []byte
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := r.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, err
		}
	}
}

type encodedBytesReader struct {
	ctx    context.Context
	data   []byte
	pos    int
	mu     sync.Mutex
	closed bool
}

func (r *encodedBytesReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, errors.New("rules/filter: encoding stream closed")
	}
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	if r.pos >= len(r.data) {
		return n, io.EOF
	}
	return n, nil
}

func (r *encodedBytesReader) Close() error {
	r.mu.Lock()
	r.closed = true
	r.data = nil
	r.mu.Unlock()
	return nil
}

// ConvertEncoding converts src according to codec and dir.
func (c *UnicodeConverter) ConvertEncoding(
	ctx context.Context,
	codec string,
	dir EncodingDirection,
	src io.Reader,
) (io.ReadCloser, error) {
	if ctx == nil {
		panic("rules/filter: nil context.Context in UnicodeConverter.ConvertEncoding is misuse")
	}
	if !dir.Valid() {
		return nil, &InvalidOptionsError{
			Option: "EncodingDirection",
			Value:  dir.String(),
			Reason: "encoding direction must be to-utf8 or from-utf8",
		}
	}
	if src == nil {
		return nil, &InvalidOptionsError{
			Direction: filterDirectionForEncoding(dir),
			Option:    "Source",
			Reason:    "nil source reader",
		}
	}
	if c == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "working-tree-encoding:" + codec,
		}
	}
	kind, ok := classifyUTFCodec(codec, dir)
	if !ok {
		return nil, &object.CapabilityUnavailableError{
			Capability: "working-tree-encoding:" + codec,
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	raw, err := readAllWithContext(ctx, src)
	if err != nil {
		return nil, err
	}

	if len(raw) == 0 {
		return &encodedBytesReader{ctx: ctx}, nil
	}

	var out []byte
	switch dir {
	case EncodeToUTF8:
		out, err = c.decodeToUTF8(kind, codec, raw)
	case EncodeFromUTF8:
		out, err = c.encodeFromUTF8(kind, codec, raw)
	}
	if err != nil {
		return nil, err
	}
	return &encodedBytesReader{ctx: ctx, data: out}, nil
}

func filterDirectionForEncoding(dir EncodingDirection) worktree.FilterDirection {
	if dir == EncodeToUTF8 {
		return worktree.FilterClean
	}
	return worktree.FilterSmudge
}

func (c *UnicodeConverter) decodeToUTF8(kind utfCodecKind, codec string, data []byte) ([]byte, error) {
	if err := validateInboundUTFBOM(codec, data, ""); err != nil {
		return nil, err
	}
	switch kind {
	case utfCodec8:
		if !utf8.Valid(data) {
			return nil, &EncodingError{
				Direction: worktree.FilterClean,
				Codec:     codec,
				Operation: "decode",
				Reason:    "invalid UTF-8 byte sequence",
			}
		}
		out := make([]byte, len(data))
		copy(out, data)
		return out, nil

	case utfCodec16:
		var order ByteOrder
		switch {
		case hasUTF16BEBOM(data):
			order = ByteOrderBig
		case hasUTF16LEBOM(data):
			order = ByteOrderLittle
		default:
			return nil, &EncodingError{
				Direction: worktree.FilterClean,
				Codec:     codec,
				Operation: "bom",
				Reason:    "byte-order mark is required for UTF-16",
			}
		}
		return decodeUTF16Units(codec, data[2:], order)

	case utfCodec16LE:
		return decodeUTF16Units(codec, data, ByteOrderLittle)

	case utfCodec16BE:
		return decodeUTF16Units(codec, data, ByteOrderBig)

	case utfCodec16LEBOM:
		switch {
		case hasUTF16BEBOM(data):
			return decodeUTF16Units(codec, data[2:], ByteOrderBig)
		case hasUTF16LEBOM(data):
			return decodeUTF16Units(codec, data[2:], ByteOrderLittle)
		default:
			return decodeUTF16Units(codec, data, c.ByteOrder())
		}

	case utfCodec32:
		var order ByteOrder
		switch {
		case hasUTF32BEBOM(data):
			order = ByteOrderBig
		case hasUTF32LEBOM(data):
			order = ByteOrderLittle
		default:
			return nil, &EncodingError{
				Direction: worktree.FilterClean,
				Codec:     codec,
				Operation: "bom",
				Reason:    "byte-order mark is required for UTF-32",
			}
		}
		return decodeUTF32Units(codec, data[4:], order)

	case utfCodec32LE:
		return decodeUTF32Units(codec, data, ByteOrderLittle)

	case utfCodec32BE:
		return decodeUTF32Units(codec, data, ByteOrderBig)

	default:
		return nil, &object.CapabilityUnavailableError{
			Capability: "working-tree-encoding:" + codec,
		}
	}
}

func decodeUTF16Units(codec string, body []byte, order ByteOrder) ([]byte, error) {
	if len(body)%2 != 0 {
		return nil, &EncodingError{
			Direction: worktree.FilterClean,
			Codec:     codec,
			Operation: "decode",
			Reason:    "incomplete UTF-16 code unit",
		}
	}
	readU16 := binary.LittleEndian.Uint16
	if order == ByteOrderBig {
		readU16 = binary.BigEndian.Uint16
	}

	out := make([]byte, 0, len(body))
	for i := 0; i < len(body); i += 2 {
		u1 := readU16(body[i : i+2])
		switch {
		case u1 >= 0xD800 && u1 <= 0xDBFF:
			if i+4 > len(body) {
				return nil, &EncodingError{
					Direction: worktree.FilterClean,
					Codec:     codec,
					Operation: "decode",
					Reason:    "unpaired high surrogate at end of UTF-16 input",
				}
			}
			u2 := readU16(body[i+2 : i+4])
			if u2 < 0xDC00 || u2 > 0xDFFF {
				return nil, &EncodingError{
					Direction: worktree.FilterClean,
					Codec:     codec,
					Operation: "decode",
					Reason:    "unpaired high surrogate in UTF-16 input",
				}
			}
			r := rune(0x10000 + ((uint32(u1) - 0xD800) << 10) + (uint32(u2) - 0xDC00))
			out = utf8.AppendRune(out, r)
			i += 2
		case u1 >= 0xDC00 && u1 <= 0xDFFF:
			return nil, &EncodingError{
				Direction: worktree.FilterClean,
				Codec:     codec,
				Operation: "decode",
				Reason:    "unpaired low surrogate in UTF-16 input",
			}
		default:
			out = utf8.AppendRune(out, rune(u1))
		}
	}
	return out, nil
}

func decodeUTF32Units(codec string, body []byte, order ByteOrder) ([]byte, error) {
	if len(body)%4 != 0 {
		return nil, &EncodingError{
			Direction: worktree.FilterClean,
			Codec:     codec,
			Operation: "decode",
			Reason:    "incomplete UTF-32 code unit",
		}
	}
	readU32 := binary.LittleEndian.Uint32
	if order == ByteOrderBig {
		readU32 = binary.BigEndian.Uint32
	}

	out := make([]byte, 0, len(body)/2)
	for i := 0; i < len(body); i += 4 {
		u := readU32(body[i : i+4])
		if u > 0x10FFFF || (u >= 0xD800 && u <= 0xDFFF) {
			return nil, &EncodingError{
				Direction: worktree.FilterClean,
				Codec:     codec,
				Operation: "decode",
				Reason:    "invalid Unicode scalar value in UTF-32 input",
			}
		}
		out = utf8.AppendRune(out, rune(u))
	}
	return out, nil
}

func (c *UnicodeConverter) encodeFromUTF8(kind utfCodecKind, codec string, data []byte) ([]byte, error) {
	if !utf8.Valid(data) {
		return nil, &EncodingError{
			Direction: worktree.FilterSmudge,
			Codec:     codec,
			Operation: "encode",
			Reason:    "invalid UTF-8 byte sequence",
		}
	}

	switch kind {
	case utfCodec8:
		out := make([]byte, len(data))
		copy(out, data)
		return out, nil

	case utfCodec16:
		return encodeUTF16Units(data, c.ByteOrder(), true), nil
	case utfCodec16LE:
		return encodeUTF16Units(data, ByteOrderLittle, false), nil
	case utfCodec16BE:
		return encodeUTF16Units(data, ByteOrderBig, false), nil
	case utfCodec16LEBOM:
		return encodeUTF16Units(data, ByteOrderLittle, true), nil
	case utfCodec16BEBOM:
		return encodeUTF16Units(data, ByteOrderBig, true), nil

	case utfCodec32:
		return encodeUTF32Units(data, c.ByteOrder(), true), nil
	case utfCodec32LE:
		return encodeUTF32Units(data, ByteOrderLittle, false), nil
	case utfCodec32BE:
		return encodeUTF32Units(data, ByteOrderBig, false), nil

	default:
		return nil, &object.CapabilityUnavailableError{
			Capability: "working-tree-encoding:" + codec,
		}
	}
}

func encodeUTF16Units(data []byte, order ByteOrder, withBOM bool) []byte {
	appendU16 := binary.LittleEndian.AppendUint16
	bom := utf16LEBOM[:]
	if order == ByteOrderBig {
		appendU16 = binary.BigEndian.AppendUint16
		bom = utf16BEBOM[:]
	}
	capHint := len(data) * 2
	if withBOM {
		capHint += 2
	}
	out := make([]byte, 0, capHint)
	if withBOM {
		out = append(out, bom...)
	}
	for len(data) > 0 {
		r, width := utf8.DecodeRune(data)
		data = data[width:]
		if r <= 0xFFFF {
			out = appendU16(out, uint16(r))
			continue
		}
		v := uint32(r) - 0x10000
		hi := uint16(0xD800 + (v >> 10))
		lo := uint16(0xDC00 + (v & 0x3FF))
		out = appendU16(out, hi)
		out = appendU16(out, lo)
	}
	return out
}

func encodeUTF32Units(data []byte, order ByteOrder, withBOM bool) []byte {
	appendU32 := binary.LittleEndian.AppendUint32
	bom := utf32LEBOM[:]
	if order == ByteOrderBig {
		appendU32 = binary.BigEndian.AppendUint32
		bom = utf32BEBOM[:]
	}
	capHint := len(data) * 4
	if withBOM {
		capHint += 4
	}
	out := make([]byte, 0, capHint)
	if withBOM {
		out = append(out, bom...)
	}
	for len(data) > 0 {
		r, width := utf8.DecodeRune(data)
		data = data[width:]
		out = appendU32(out, uint32(r))
	}
	return out
}
