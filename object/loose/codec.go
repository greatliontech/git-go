// Package loose implements the Git loose-object wire framing ("<kind> <size>\x00"
// inside an RFC 1950 zlib stream without a preset dictionary), two-character
// hexadecimal shard path naming ("00/" through "ff/"), and stream-based loose
// object verification.
package loose

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"strconv"
	"sync"

	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
)

const (
	maxLooseHeaderBytes = 64
	headerBufBytes      = 512
	streamChunkBytes    = 32 * 1024
)

var (
	looseHeaderBufPool sync.Pool
	looseStreamBufPool sync.Pool
)

func acquireBufferedByteReader(r io.Reader, pool *sync.Pool, size int) (io.ByteReader, *bufio.Reader) {
	if br, ok := r.(io.ByteReader); ok {
		return br, nil
	}
	var buf *bufio.Reader
	if pooled := pool.Get(); pooled != nil {
		buf = pooled.(*bufio.Reader)
		buf.Reset(r)
	} else {
		buf = bufio.NewReaderSize(r, size)
	}
	return buf, buf
}

func releaseBufferedByteReader(pool *sync.Pool, buf *bufio.Reader) {
	if buf == nil {
		return
	}
	buf.Reset(nil)
	pool.Put(buf)
}

// EncodeBytes encodes `<kind> <len>\x00<payload>` as a single RFC 1950 zlib
// stream at default compression without a preset dictionary.
func EncodeBytes(kind object.Kind, payload []byte) ([]byte, error) {
	return EncodeBytesLevel(kind, payload, zlibstream.DefaultCompression)
}

// EncodeBytesLevel encodes `<kind> <len>\x00<payload>` as a single RFC 1950
// zlib stream at the given compress/zlib level without a preset dictionary.
func EncodeBytesLevel(kind object.Kind, payload []byte, level int) ([]byte, error) {
	var buf bytes.Buffer
	if err := EncodeStream(context.Background(), &buf, kind, uint64(len(payload)), bytes.NewReader(payload), level); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// EncodeStream streams `<kind> <size>\x00` followed by exact size bytes from
// payload into w as a single RFC 1950 zlib stream at level without buffering
// the full object in memory.
func EncodeStream(ctx context.Context, w io.Writer, kind object.Kind, size uint64, payload io.Reader, level int) error {
	if w == nil {
		panic("loose: nil io.Writer in EncodeStream is misuse")
	}
	if size > 0 && payload == nil {
		panic("loose: nil payload io.Reader with positive size in EncodeStream is misuse")
	}
	if err := object.ValidateKind(kind); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	zw, err := zlibstream.NewWriterLevel(w, level)
	if err != nil {
		return &InvalidOptionsError{Field: "compression", Value: strconv.Itoa(level), Detail: err.Error()}
	}
	var hdr [maxLooseHeaderBytes]byte
	if _, err := zw.Write(appendLooseHeader(hdr[:0], kind, size)); err != nil {
		_ = zw.Close()
		return err
	}
	if payload != nil {
		buf := make([]byte, max(1, int(min(size, uint64(streamChunkBytes)))))
		var written uint64
		for {
			if err := checkContext(ctx); err != nil {
				_ = zw.Close()
				return err
			}
			n, rErr := payload.Read(buf)
			if n < 0 || n > len(buf) {
				_ = zw.Close()
				if rErr != nil && rErr != io.EOF {
					return rErr
				}
				return &object.InvalidContentReadError{Count: n, BufferSize: len(buf)}
			}
			if n > 0 {
				if uint64(n) > size-written {
					_ = zw.Close()
					return &object.LengthMismatchError{Declared: size, Actual: written + uint64(n)}
				}
				if _, wErr := zw.Write(buf[:n]); wErr != nil {
					_ = zw.Close()
					return wErr
				}
				written += uint64(n)
			}
			if rErr == io.EOF {
				break
			}
			if rErr != nil {
				_ = zw.Close()
				return rErr
			}
		}
		if written != size {
			_ = zw.Close()
			return &object.LengthMismatchError{Declared: size, Actual: written}
		}
	}
	return zw.Close()
}

func appendLooseHeader(dst []byte, kind object.Kind, size uint64) []byte {
	return append(strconv.AppendUint(append(append(dst, kind.String()...), ' '), size, 10), 0)
}

func corruptOrStorage(zs *zlibstream.Stream, id object.ID, location, detail string) error {
	if zs != nil && zs.SourceErr() != nil {
		return &object.StorageFailureError{ID: id, Location: location, Cause: zs.SourceErr()}
	}
	return &object.CorruptError{ID: id, Location: location, Detail: detail}
}

func openLooseZlibPrefix(br io.ByteReader, id object.ID, location string) (*zlibstream.Stream, object.Kind, uint64, error) {
	zs, err := zlibstream.OpenByteReader(br, false)
	if err != nil {
		return nil, object.KindInvalid, 0, corruptOrStorage(zs, id, location, err.Error())
	}
	kind, size, err := readAndParseLooseHeaderPrefix(zs, id, location)
	if err != nil {
		_ = zs.Close()
		return nil, object.KindInvalid, 0, err
	}
	return zs, kind, size, nil
}

// ReadHeaderFrom reads and validates only the RFC 1950 zlib header (rejecting
// preset dictionaries) and the `<type> <canonical-size>\x00` prefix from r
// without inflating the object's content payload.
func ReadHeaderFrom(r io.Reader, id object.ID, location string) (object.Kind, uint64, error) {
	if r == nil {
		panic("loose: nil io.Reader in ReadHeaderFrom is misuse")
	}
	br, pooled := acquireBufferedByteReader(r, &looseHeaderBufPool, headerBufBytes)
	defer releaseBufferedByteReader(&looseHeaderBufPool, pooled)
	zs, kind, size, err := openLooseZlibPrefix(br, id, location)
	if err != nil {
		return object.KindInvalid, 0, err
	}
	_ = zs.Close()
	return kind, size, nil
}

// OpenStreamFrom opens a streaming content reader over rc, verifying the RFC
// 1950 header, `<type> <size>\x00` prefix against expectedKind and expectedSize,
// exact content length, Adler-32 checksum, and absence of trailing bytes after
// the zlib stream.
func OpenStreamFrom(ctx context.Context, rc io.ReadCloser, id object.ID, location string, expectedKind object.Kind, expectedSize uint64) (io.ReadCloser, error) {
	if rc == nil {
		panic("loose: nil io.ReadCloser in OpenStreamFrom is misuse")
	}
	if err := object.ValidateKind(expectedKind); err != nil {
		_ = rc.Close()
		return nil, object.AttachSourceErrorID(id, err)
	}
	_, _, stream, err := openLooseStreamFrom(ctx, rc, id, location, true, expectedKind, expectedSize)
	return stream, err
}

// OpenAnyStreamFrom opens a streaming content reader over rc and returns its
// decoded [object.Kind] and declared byte size in a single pass, verifying the
// RFC 1950 header, `<type> <size>\x00` prefix, exact content length, Adler-32
// checksum, and absence of trailing bytes after the zlib stream.
func OpenAnyStreamFrom(ctx context.Context, rc io.ReadCloser, id object.ID, location string) (object.Kind, uint64, io.ReadCloser, error) {
	if rc == nil {
		panic("loose: nil io.ReadCloser in OpenAnyStreamFrom is misuse")
	}
	return openLooseStreamFrom(ctx, rc, id, location, false, object.KindInvalid, 0)
}

func openLooseStreamFrom(
	ctx context.Context,
	rc io.ReadCloser,
	id object.ID,
	location string,
	checkExpected bool,
	expectedKind object.Kind,
	expectedSize uint64,
) (object.Kind, uint64, io.ReadCloser, error) {
	if err := checkContext(ctx); err != nil {
		_ = rc.Close()
		return object.KindInvalid, 0, nil, err
	}
	br, pooled := acquireBufferedByteReader(rc, &looseStreamBufPool, streamChunkBytes)
	zs, kind, size, err := openLooseZlibPrefix(br, id, location)
	if err != nil {
		releaseBufferedByteReader(&looseStreamBufPool, pooled)
		_ = rc.Close()
		return object.KindInvalid, 0, nil, err
	}
	if checkExpected && (kind != expectedKind || size != expectedSize) {
		_ = zs.Close()
		releaseBufferedByteReader(&looseStreamBufPool, pooled)
		_ = rc.Close()
		return object.KindInvalid, 0, nil, &object.CorruptError{ID: id, Location: location, Detail: "loose object header disagrees with initial inspection"}
	}
	return kind, size, object.NewCheckedContentStream(ctx, id, size, &loosePayloadStream{
		id: id, location: location, rc: rc, zs: zs, pooledBuf: pooled,
	}), nil
}

type loosePayloadStream struct {
	id        object.ID
	location  string
	rc        io.ReadCloser
	zs        *zlibstream.Stream
	pooledBuf *bufio.Reader
	closed    bool
}

func (s *loosePayloadStream) Read(p []byte) (int, error) {
	n, err := s.zs.Read(p)
	if err == io.EOF {
		if zCloseErr := s.zs.Close(); zCloseErr != nil {
			return n, corruptOrStorage(s.zs, s.id, s.location, zCloseErr.Error())
		}
		if tErr := s.zs.VerifyNoTrailingBytes(); tErr != nil {
			return n, corruptOrStorage(s.zs, s.id, s.location, "trailing bytes after loose zlib stream")
		}
		return n, io.EOF
	}
	if err != nil {
		return n, corruptOrStorage(s.zs, s.id, s.location, err.Error())
	}
	return n, nil
}

func (s *loosePayloadStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	_ = s.zs.Close()
	releaseBufferedByteReader(&looseStreamBufPool, s.pooledBuf)
	s.pooledBuf = nil
	if err := s.rc.Close(); err != nil {
		return &object.StorageFailureError{ID: s.id, Location: s.location, Cause: err}
	}
	return nil
}

// ParseStoredTypeBytes parses the raw stored object type token from a loose
// header into an [object.Kind], returning [*object.CorruptError] on invalid or
// unavailable type tokens.
func ParseStoredTypeBytes(id object.ID, rawType []byte, location string, typeUnavailable bool) (object.Kind, error) {
	if typeUnavailable {
		return object.KindInvalid, &object.CorruptError{ID: id, Location: location, TypeUnavailable: true}
	}
	k, err := object.ParseKind(string(rawType))
	if err != nil {
		return object.KindInvalid, &object.CorruptError{ID: id, DeclaredType: slices.Clone(rawType), Location: location}
	}
	return k, nil
}

// ParseDeclaredSize parses the decimal byte-length digits from a loose object
// header, returning [*object.SizeOutOfRangeError] above math.MaxUint64 or
// [*object.CorruptError] on malformed digits.
func ParseDeclaredSize(id object.ID, digits []byte) (uint64, error) {
	val, err := strconv.ParseUint(string(digits), 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return 0, &object.SizeOutOfRangeError{ID: id, Digits: string(digits), MaxSupported: math.MaxUint64}
		}
		return 0, &object.CorruptError{ID: id}
	}
	return val, nil
}

func readAndParseLooseHeaderPrefix(zs *zlibstream.Stream, id object.ID, location string) (object.Kind, uint64, error) {
	var hdrBuf [maxLooseHeaderBytes]byte
	hdrLen, foundNul := 0, false
	var one [1]byte
	for hdrLen < len(hdrBuf) {
		n, err := zs.Read(one[:])
		if n > 0 {
			if one[0] == 0 {
				foundNul = true
				break
			}
			hdrBuf[hdrLen] = one[0]
			hdrLen++
		}
		if err != nil {
			if err == io.EOF && zs.SourceErr() == nil {
				break
			}
			return object.KindInvalid, 0, corruptOrStorage(zs, id, location, err.Error())
		}
	}
	if !foundNul {
		return object.KindInvalid, 0, corruptOrStorage(zs, id, location, "missing NUL terminator in loose object header")
	}
	header := hdrBuf[:hdrLen]
	spIdx := bytes.IndexByte(header, ' ')
	if spIdx <= 0 || spIdx == len(header)-1 {
		return object.KindInvalid, 0, &object.CorruptError{ID: id, Location: location, Detail: "malformed loose object header"}
	}
	kind, err := ParseStoredTypeBytes(id, header[:spIdx], location, false)
	if err != nil {
		return object.KindInvalid, 0, err
	}
	sizeBytes := header[spIdx+1:]
	if !isCanonicalDecimal(sizeBytes) {
		return object.KindInvalid, 0, &object.CorruptError{ID: id, Location: location, Detail: "non-canonical decimal size in loose object header"}
	}
	size, err := ParseDeclaredSize(id, sizeBytes)
	return kind, size, err
}

func isCanonicalDecimal(digits []byte) bool {
	if len(digits) == 0 || (len(digits) > 1 && digits[0] == '0') {
		return false
	}
	for _, b := range digits {
		if b < '0' || b > '9' {
			return false
		}
	}
	return true
}
