// Package zlibstream implements Git's RFC 1950 zlib framing without preset
// dictionaries (FDICT) and non-overreading single-stream inflation and
// deflation over Go's standard compress/zlib codec.
package zlibstream

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
)

// Standard RFC 1950 deflate compression levels re-exported from [compress/zlib].
const (
	NoCompression      = zlib.NoCompression
	BestSpeed          = zlib.BestSpeed
	BestCompression    = zlib.BestCompression
	DefaultCompression = zlib.DefaultCompression
)

// ValidateLevel validates a zlib compression level, accepting -1
// ([DefaultCompression]) and 0..9 ([NoCompression]..[BestCompression]).
func ValidateLevel(level int) error {
	if level < zlib.DefaultCompression || level > zlib.BestCompression {
		return &InvalidLevelError{Level: level}
	}
	return nil
}

// ValidateHeaderNoDict validates a 2-byte RFC 1950 zlib header in canonical order:
//  1. CM == 8 (deflate), CINFO <= 7 (<= 32 KiB window), and (CMF*256 + FLG) % 31 == 0.
//  2. FDICT ((FLG & 0x20) == 0), rejecting preset dictionaries.
func ValidateHeaderNoDict(hdr [2]byte) error {
	cmf, flg := hdr[0], hdr[1]
	if (cmf&0x0f) != 8 || (cmf>>4) > 7 || (uint16(cmf)*256+uint16(flg))%31 != 0 {
		return &HeaderError{
			Kind:   ErrInvalidHeader,
			Header: hdr,
			Reason: "invalid RFC 1950 zlib header",
		}
	}
	if (flg & 0x20) != 0 {
		return &HeaderError{
			Kind:   ErrPresetDictionary,
			Header: hdr,
			Reason: "preset dictionary (FDICT) not allowed",
		}
	}
	return nil
}

type pooledZlibReader struct {
	zr  io.ReadCloser
	src streamSource
}

var (
	zlibReaderPool  sync.Pool
	zlibWriterPools [zlib.BestCompression - zlib.DefaultCompression + 1]sync.Pool
)

// Stream is a non-overreading single-stream RFC 1950 reader. It reads from its
// underlying source without lookahead buffering (single-byte for bitstreams and
// exact-length reads for stored blocks and trailers) so compress/zlib never
// consumes bytes past the 4-byte Adler-32 trailer.
type Stream struct {
	br            io.ByteReader
	r             io.Reader
	pr            *pooledZlibReader
	record        bool
	consumed      []byte
	consumedCount uint64
	sourceErr     error
	closed        bool
	closeErr      error
}

// Open opens a non-overreading RFC 1950 [Stream] over r, rejecting malformed
// headers and preset dictionaries. Open always returns a non-nil *Stream so
// callers can inspect [Stream.Consumed], [Stream.ConsumedCount], and
// [Stream.SourceErr] even when an error occurs.
//
// Open panics if r is nil.
func Open(r io.Reader, recordCompressed bool) (*Stream, error) {
	if r == nil {
		panic("zlibstream: nil io.Reader in Open is misuse")
	}
	if br, ok := r.(io.ByteReader); ok {
		return OpenByteReader(br, recordCompressed)
	}
	return OpenByteReader(&singleByteReader{r: r}, recordCompressed)
}

// OpenByteReader opens a non-overreading RFC 1950 [Stream] over br, rejecting
// malformed headers and preset dictionaries. OpenByteReader always returns a
// non-nil *Stream so callers can inspect [Stream.Consumed],
// [Stream.ConsumedCount], and [Stream.SourceErr] even when an error occurs.
//
// OpenByteReader panics if br is nil.
func OpenByteReader(br io.ByteReader, recordCompressed bool) (*Stream, error) {
	if br == nil {
		panic("zlibstream: nil io.ByteReader in OpenByteReader is misuse")
	}
	r, _ := br.(io.Reader)
	s := &Stream{
		br:     br,
		r:      r,
		record: recordCompressed,
	}

	var hdr [2]byte
	for i := range hdr {
		b, err := s.readRawByte()
		if err != nil {
			if s.sourceErr != nil {
				return s, s.sourceErr
			}
			return s, &HeaderError{
				Kind:      ErrInvalidHeader,
				Offset:    s.consumedCount,
				Truncated: true,
				Reason:    "truncated 2-byte zlib header",
			}
		}
		hdr[i] = b
	}

	if err := ValidateHeaderNoDict(hdr); err != nil {
		return s, err
	}

	var pr *pooledZlibReader
	if pooled := zlibReaderPool.Get(); pooled != nil {
		pr = pooled.(*pooledZlibReader)
	} else {
		pr = &pooledZlibReader{}
	}
	pr.src = streamSource{
		s:         s,
		replay:    hdr,
		replayLen: len(hdr),
	}
	var err error
	if pr.zr == nil {
		pr.zr, err = zlib.NewReader(&pr.src)
	} else {
		err = pr.zr.(zlib.Resetter).Reset(&pr.src, nil)
	}
	if err != nil {
		pr.src = streamSource{}
		if pr.zr != nil {
			zlibReaderPool.Put(pr)
		}
		if s.sourceErr != nil {
			return s, s.sourceErr
		}
		return s, &StreamError{
			Kind:   ErrCorruptStream,
			Reason: err.Error(),
			Cause:  err,
		}
	}
	s.pr = pr
	return s, nil
}

func (s *Stream) readRawByte() (byte, error) {
	if s.sourceErr != nil {
		return 0, s.sourceErr
	}
	b, err := s.br.ReadByte()
	if err != nil {
		if err != io.EOF {
			s.sourceErr = err
		}
		return 0, err
	}
	s.consumedCount++
	if s.record {
		s.consumed = append(s.consumed, b)
	}
	return b, nil
}

func (s *Stream) readRaw(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.sourceErr != nil {
		return 0, s.sourceErr
	}
	if s.r == nil {
		b, err := s.readRawByte()
		if err != nil {
			return 0, err
		}
		p[0] = b
		return 1, nil
	}
	const maxEmptyReads = 100
	for range maxEmptyReads {
		n, err := s.r.Read(p)
		if n < 0 || n > len(p) {
			if err != nil && err != io.EOF {
				s.sourceErr = err
				return 0, err
			}
			badErr := errors.New("zlibstream: invalid byte count from io.Reader")
			s.sourceErr = badErr
			return 0, badErr
		}
		if n > 0 {
			s.consumedCount += uint64(n)
			if s.record {
				s.consumed = append(s.consumed, p[:n]...)
			}
			if err != nil && err != io.EOF {
				s.sourceErr = err
			}
			return n, err
		}
		if err != nil {
			if err != io.EOF {
				s.sourceErr = err
			}
			return 0, err
		}
	}
	s.sourceErr = io.ErrNoProgress
	return 0, io.ErrNoProgress
}

// Read inflates bytes from the underlying RFC 1950 stream. Non-EOF errors from
// the underlying source are returned directly; zlib framing/deflate/checksum
// errors are wrapped in [*StreamError] with [ErrCorruptStream].
func (s *Stream) Read(p []byte) (int, error) {
	if s.closed {
		if s.closeErr != nil {
			return 0, s.closeErr
		}
		if s.sourceErr != nil {
			return 0, s.sourceErr
		}
		return 0, &StreamError{
			Kind:   ErrCorruptStream,
			Reason: "zlib stream closed",
		}
	}
	if s.pr == nil {
		if s.sourceErr != nil {
			return 0, s.sourceErr
		}
		return 0, &StreamError{
			Kind:   ErrCorruptStream,
			Reason: "zlib stream not open",
		}
	}
	n, err := s.pr.zr.Read(p)
	if err != nil {
		if s.sourceErr != nil {
			return n, s.sourceErr
		}
		if err != io.EOF {
			return n, &StreamError{
				Kind:   ErrCorruptStream,
				Reason: err.Error(),
				Cause:  err,
			}
		}
	}
	return n, err
}

// Close idempotently closes the underlying zlib reader.
func (s *Stream) Close() error {
	if s.closed {
		return s.closeErr
	}
	s.closed = true
	if s.pr == nil {
		return nil
	}
	pr := s.pr
	s.pr = nil
	if zErr := pr.zr.Close(); zErr != nil {
		if s.sourceErr != nil {
			s.closeErr = s.sourceErr
		} else {
			s.closeErr = &StreamError{
				Kind:   ErrCorruptStream,
				Reason: zErr.Error(),
				Cause:  zErr,
			}
		}
	}
	pr.src = streamSource{}
	zlibReaderPool.Put(pr)
	return s.closeErr
}

// VerifyNoTrailingBytes verifies that the underlying source is at [io.EOF]
// with no trailing bytes remaining after the zlib stream.
func (s *Stream) VerifyNoTrailingBytes() error {
	if s.sourceErr != nil {
		return s.sourceErr
	}
	_, err := s.br.ReadByte()
	if err == nil {
		return &StreamError{
			Kind:   ErrTrailingBytes,
			Reason: "trailing bytes after zlib stream",
		}
	}
	if err != io.EOF {
		s.sourceErr = err
		return err
	}
	return nil
}

// SourceErr returns the first non-[io.EOF] error returned by the underlying
// reader, or nil if none occurred.
func (s *Stream) SourceErr() error {
	return s.sourceErr
}

// Consumed returns a copy of the compressed bytes read from the underlying
// source when recordCompressed was true, or nil otherwise.
func (s *Stream) Consumed() []byte {
	if !s.record {
		return nil
	}
	return bytes.Clone(s.consumed)
}

// ConsumedCount returns the exact number of compressed stream bytes read from
// the underlying source.
func (s *Stream) ConsumedCount() uint64 {
	return s.consumedCount
}

// streamSource implements io.Reader and io.ByteReader for compress/zlib without
// lookahead buffering, replaying the validated 2-byte header without recounting it.
type streamSource struct {
	s         *Stream
	replay    [2]byte
	replayPos int
	replayLen int
}

func (src *streamSource) ReadByte() (byte, error) {
	if src.replayPos < src.replayLen {
		b := src.replay[src.replayPos]
		src.replayPos++
		return b, nil
	}
	return src.s.readRawByte()
}

func (src *streamSource) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if src.replayPos < src.replayLen {
		n := copy(p, src.replay[src.replayPos:src.replayLen])
		src.replayPos += n
		return n, nil
	}
	return src.s.readRaw(p)
}

// singleByteReader adapts an io.Reader that does not implement io.ByteReader
// into a non-overreading io.ByteReader and exact-length io.Reader.
type singleByteReader struct {
	r          io.Reader
	one        [1]byte
	pendingErr error
}

func (b *singleByteReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.pendingErr != nil {
		err := b.pendingErr
		b.pendingErr = nil
		return 0, err
	}
	const maxEmptyReads = 100
	for range maxEmptyReads {
		n, err := b.r.Read(p)
		if n < 0 || n > len(p) {
			if err != nil && err != io.EOF {
				return 0, err
			}
			return 0, errors.New("zlibstream: invalid byte count from io.Reader")
		}
		if n > 0 {
			if err != nil {
				if err != io.EOF {
					return n, err
				}
				b.pendingErr = err
			}
			return n, nil
		}
		if err != nil {
			return 0, err
		}
	}
	return 0, io.ErrNoProgress
}

func (b *singleByteReader) ReadByte() (byte, error) {
	if b.pendingErr != nil {
		err := b.pendingErr
		b.pendingErr = nil
		return 0, err
	}
	const maxEmptyReads = 100
	for range maxEmptyReads {
		n, err := b.r.Read(b.one[:])
		if n < 0 || n > 1 {
			if err != nil && err != io.EOF {
				return 0, err
			}
			return 0, errors.New("zlibstream: invalid byte count from io.Reader")
		}
		if n == 1 {
			if err != nil {
				b.pendingErr = err
			}
			return b.one[0], nil
		}
		if err != nil {
			return 0, err
		}
	}
	return 0, io.ErrNoProgress
}

// InflateByteReaderExact inflates a single RFC 1950 stream from br whose
// uncompressed payload must equal expectedSize bytes, leaving any trailing
// bytes after the 4-byte Adler-32 trailer unread in br.
//
// InflateByteReaderExact panics if br is nil.
func InflateByteReaderExact(br io.ByteReader, expectedSize uint64, recordCompressed bool) (payload []byte, consumed []byte, err error) {
	if br == nil {
		panic("zlibstream: nil io.ByteReader in InflateByteReaderExact is misuse")
	}
	if expectedSize > uint64(math.MaxInt) {
		return nil, nil, &SizeMismatchError{
			Declared: expectedSize,
			Overflow: true,
		}
	}
	s, err := OpenByteReader(br, recordCompressed)
	if err != nil {
		return nil, s.Consumed(), err
	}
	return inflateStreamExact(s, expectedSize)
}

// InflateExact inflates a single RFC 1950 stream from r whose uncompressed
// payload must equal expectedSize bytes, leaving any trailing bytes after the
// 4-byte Adler-32 trailer unread in r.
//
// InflateExact panics if r is nil.
func InflateExact(r io.Reader, expectedSize uint64, recordCompressed bool) ([]byte, []byte, error) {
	if r == nil {
		panic("zlibstream: nil io.Reader in InflateExact is misuse")
	}
	if br, ok := r.(io.ByteReader); ok {
		return InflateByteReaderExact(br, expectedSize, recordCompressed)
	}
	if expectedSize > uint64(math.MaxInt) {
		return nil, nil, &SizeMismatchError{
			Declared: expectedSize,
			Overflow: true,
		}
	}
	s, err := Open(r, recordCompressed)
	if err != nil {
		return nil, s.Consumed(), err
	}
	return inflateStreamExact(s, expectedSize)
}

func inflateStreamExact(s *Stream, expectedSize uint64) ([]byte, []byte, error) {
	const maxInitialAlloc = 64 * 1024
	var out []byte
	if expectedSize <= maxInitialAlloc {
		out = make([]byte, int(expectedSize))
		if expectedSize > 0 {
			n, rErr := io.ReadFull(s, out)
			if rErr != nil {
				_ = s.Close()
				if s.SourceErr() != nil {
					return nil, s.Consumed(), s.SourceErr()
				}
				if (errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF)) && !errors.Is(rErr, ErrCorruptStream) {
					return nil, s.Consumed(), &SizeMismatchError{
						Declared:  expectedSize,
						Actual:    uint64(n),
						Truncated: true,
					}
				}
				return nil, s.Consumed(), rErr
			}
		}
	} else {
		var buf bytes.Buffer
		buf.Grow(maxInitialAlloc)
		n, rErr := io.CopyN(&buf, s, int64(expectedSize))
		if rErr != nil {
			_ = s.Close()
			if s.SourceErr() != nil {
				return nil, s.Consumed(), s.SourceErr()
			}
			if (errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF)) && !errors.Is(rErr, ErrCorruptStream) {
				return nil, s.Consumed(), &SizeMismatchError{
					Declared:  expectedSize,
					Actual:    uint64(n),
					Truncated: true,
				}
			}
			return nil, s.Consumed(), rErr
		}
		out = buf.Bytes()
	}

	var extra [1]byte
	extraN, extraErr := s.Read(extra[:])
	if s.SourceErr() != nil {
		_ = s.Close()
		return nil, s.Consumed(), s.SourceErr()
	}
	if extraN > 0 || extraErr == nil {
		_ = s.Close()
		return nil, s.Consumed(), &SizeMismatchError{
			Declared: expectedSize,
			Actual:   expectedSize + uint64(extraN),
			Exceeded: true,
		}
	}
	if extraErr != io.EOF {
		_ = s.Close()
		return nil, s.Consumed(), extraErr
	}
	if cErr := s.Close(); cErr != nil {
		return nil, s.Consumed(), cErr
	}
	return out, s.Consumed(), nil
}

// InflateBytesExact inflates compressed as a standalone RFC 1950 stream of
// exact uncompressed size expectedSize, rejecting any trailing bytes after the
// 4-byte Adler-32 trailer with [ErrTrailingBytes].
func InflateBytesExact(compressed []byte, expectedSize uint64) ([]byte, error) {
	br := bytes.NewReader(compressed)
	out, _, err := InflateByteReaderExact(br, expectedSize, false)
	if err != nil {
		return nil, err
	}
	if br.Len() != 0 {
		return nil, &StreamError{
			Kind:   ErrTrailingBytes,
			Reason: fmt.Sprintf("%d trailing bytes after zlib stream", br.Len()),
		}
	}
	return out, nil
}

// Writer is a pooled RFC 1950 zlib stream writer without a preset dictionary.
// Callers must invoke [Writer.Close] to emit the Adler-32 trailer and return
// the underlying compressor to the internal pool.
type Writer struct {
	zw       *zlib.Writer
	level    int
	closed   bool
	closeErr error
}

func acquireZlibWriter(w io.Writer, level int) (*zlib.Writer, error) {
	if err := ValidateLevel(level); err != nil {
		return nil, err
	}
	idx := level - zlib.DefaultCompression
	if pooled := zlibWriterPools[idx].Get(); pooled != nil {
		zw := pooled.(*zlib.Writer)
		zw.Reset(w)
		return zw, nil
	}
	return zlib.NewWriterLevel(w, level)
}

func releaseZlibWriter(zw *zlib.Writer, level int) {
	if zw == nil {
		return
	}
	zw.Reset(io.Discard)
	zlibWriterPools[level-zlib.DefaultCompression].Put(zw)
}

// Write compresses and writes p into the underlying RFC 1950 stream.
func (w *Writer) Write(p []byte) (int, error) {
	if w == nil || w.closed || w.zw == nil {
		if w != nil && w.closeErr != nil {
			return 0, w.closeErr
		}
		return 0, errors.New("zlibstream: write on closed writer")
	}
	return w.zw.Write(p)
}

// Flush flushes any buffered compressed data to the underlying writer.
func (w *Writer) Flush() error {
	if w == nil || w.closed || w.zw == nil {
		if w != nil && w.closeErr != nil {
			return w.closeErr
		}
		return errors.New("zlibstream: flush on closed writer")
	}
	return w.zw.Flush()
}

// Close idempotently finalizes the RFC 1950 stream and returns the underlying
// compressor to the pool.
func (w *Writer) Close() error {
	if w == nil {
		return nil
	}
	if w.closed {
		return w.closeErr
	}
	w.closed = true
	zw := w.zw
	w.zw = nil
	if zw != nil {
		w.closeErr = zw.Close()
		releaseZlibWriter(zw, w.level)
	}
	return w.closeErr
}

// NewWriter opens an RFC 1950 zlib stream writer over w at [DefaultCompression]
// without a preset dictionary.
//
// NewWriter panics if w is nil.
func NewWriter(w io.Writer) *Writer {
	if w == nil {
		panic("zlibstream: nil io.Writer in NewWriter is misuse")
	}
	zw, err := acquireZlibWriter(w, DefaultCompression)
	if err != nil {
		panic(err)
	}
	return &Writer{zw: zw, level: DefaultCompression}
}

// NewWriterLevel opens an RFC 1950 zlib stream writer over w at level (-1 or
// 0..9) without a preset dictionary.
//
// NewWriterLevel panics if w is nil.
func NewWriterLevel(w io.Writer, level int) (*Writer, error) {
	if w == nil {
		panic("zlibstream: nil io.Writer in NewWriterLevel is misuse")
	}
	zw, err := acquireZlibWriter(w, level)
	if err != nil {
		return nil, err
	}
	return &Writer{zw: zw, level: level}, nil
}

// Deflate compresses data into an RFC 1950 zlib stream without a preset
// dictionary at level (-1 or 0..9).
func Deflate(data []byte, level int) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := acquireZlibWriter(&buf, level)
	if err != nil {
		return nil, err
	}
	if len(data) > 0 {
		buf.Grow(max(64, len(data)/4+18))
	}
	if _, err := zw.Write(data); err != nil {
		_ = zw.Close()
		releaseZlibWriter(zw, level)
		return nil, err
	}
	if err := zw.Close(); err != nil {
		releaseZlibWriter(zw, level)
		return nil, err
	}
	releaseZlibWriter(zw, level)
	return buf.Bytes(), nil
}
