package zlibstream

import (
	"bytes"
	"compress/zlib"
	"errors"
	"io"
	"math"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type readerOnly struct {
	r io.Reader
}

func (ro readerOnly) Read(p []byte) (int, error) {
	return ro.r.Read(p)
}

type byteReaderOnly struct {
	br io.ByteReader
}

func (bro byteReaderOnly) ReadByte() (byte, error) {
	return bro.br.ReadByte()
}

type zeroProgressReader struct{}

func (zeroProgressReader) Read([]byte) (int, error) {
	return 0, nil
}

type failingReader struct {
	prefix []byte
	pos    int
	err    error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if f.pos < len(f.prefix) {
		n := copy(p, f.prefix[f.pos:])
		f.pos += n
		return n, nil
	}
	return 0, f.err
}

func (f *failingReader) ReadByte() (byte, error) {
	if f.pos < len(f.prefix) {
		b := f.prefix[f.pos]
		f.pos++
		return b, nil
	}
	return 0, f.err
}

func TestValidateLevel(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-binary-compression", "REQ-patch-compression-config")

	for level := -1; level <= 9; level++ {
		if err := ValidateLevel(level); err != nil {
			t.Fatalf("ValidateLevel(%d) unexpected error: %v", level, err)
		}
	}
	for _, bad := range []int{zlib.HuffmanOnly, -3, -100, 10, 42} {
		err := ValidateLevel(bad)
		if !errors.Is(err, ErrInvalidLevel) {
			t.Fatalf("ValidateLevel(%d) = %v, want ErrInvalidLevel", bad, err)
		}
		var lvlErr *InvalidLevelError
		if !errors.As(err, &lvlErr) || lvlErr.Level != bad {
			t.Fatalf("ValidateLevel(%d) = %#v, want Level=%d", bad, err, bad)
		}
		if _, dErr := Deflate([]byte("abc"), bad); !errors.Is(dErr, ErrInvalidLevel) {
			t.Fatalf("Deflate(_, %d) = %v, want ErrInvalidLevel", bad, dErr)
		}
		var wBuf bytes.Buffer
		if _, wErr := NewWriterLevel(&wBuf, bad); !errors.Is(wErr, ErrInvalidLevel) {
			t.Fatalf("NewWriterLevel(_, %d) = %v, want ErrInvalidLevel", bad, wErr)
		}
	}

	var defBuf bytes.Buffer
	zw := NewWriter(&defBuf)
	if _, err := zw.Write([]byte("streaming writer test")); err != nil {
		t.Fatalf("NewWriter.Write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("NewWriter.Close: %v", err)
	}
	gotDef, err := InflateBytesExact(defBuf.Bytes(), uint64(len("streaming writer test")))
	if err != nil || string(gotDef) != "streaming writer test" {
		t.Fatalf("InflateBytesExact(NewWriter) = (%q, %v)", gotDef, err)
	}

	for _, fn := range []func(){
		func() { _ = NewWriter(nil) },
		func() { _, _ = NewWriterLevel(nil, DefaultCompression) },
	} {
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			fn()
		}()
		if !panicked {
			t.Fatal("expected nil io.Writer to panic")
		}
	}
}

func TestCanonicalHeaderValidationOrder(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-binary-compression", "REQ-patch-read-binary")

	// 1. Corrupt RFC 1950 headers that ALSO have the FDICT bit (0x20) set MUST
	// fail with ErrInvalidHeader first, NEVER ErrPresetDictionary.
	invalidWithFDICT := [][2]byte{
		{0x00, 0x20}, // CM=0 (!= 8), FDICT=1
		{0x78, 0x21}, // CM=8, CINFO=7, FDICT=1, FCHECK != 0 (0x7821 % 31 == 1)
		{0x88, 0x2d}, // CM=8, CINFO=8 (> 7), FDICT=1, (0x88*256+0x2d) == 34861 == 31*1124+17 -> bad CINFO & FCHECK
		{0x88, 0x3c}, // CM=8, CINFO=8 (> 7), FDICT=1, (0x88*256+0x3c) == 34876 == 31*1125+1 -> adjust to 0x3b (34875 = 31*1125)!
		{0x88, 0x3b}, // CM=8, CINFO=8 (> 7), FDICT=1, (0x883b % 31 == 0)! Tests CINFO > 7 specifically.
	}
	for _, hdr := range invalidWithFDICT {
		err := ValidateHeaderNoDict(hdr)
		if !errors.Is(err, ErrInvalidHeader) {
			t.Fatalf("ValidateHeaderNoDict([0x%02x, 0x%02x]) = %v, want ErrInvalidHeader", hdr[0], hdr[1], err)
		}
		if errors.Is(err, ErrPresetDictionary) {
			t.Fatalf("ValidateHeaderNoDict([0x%02x, 0x%02x]) falsely matched ErrPresetDictionary", hdr[0], hdr[1])
		}

		s, openErr := Open(bytes.NewReader(hdr[:]), true)
		if !errors.Is(openErr, ErrInvalidHeader) || errors.Is(openErr, ErrPresetDictionary) {
			t.Fatalf("Open([0x%02x, 0x%02x]) = %v, want ErrInvalidHeader", hdr[0], hdr[1], openErr)
		}
		if s.ConsumedCount() != 2 || !bytes.Equal(s.Consumed(), hdr[:]) {
			t.Fatalf("Open consumed = (%d, %x), want (2, %x)", s.ConsumedCount(), s.Consumed(), hdr)
		}
	}

	// 2. A valid RFC 1950 header with FDICT=1 produced by zlib.NewWriterLevelDict
	// MUST fail with ErrPresetDictionary.
	var dictBuf bytes.Buffer
	zw, err := zlib.NewWriterLevelDict(&dictBuf, zlib.DefaultCompression, []byte("preset-dict"))
	if err != nil {
		t.Fatalf("NewWriterLevelDict: %v", err)
	}
	if _, err := zw.Write([]byte("preset-dict payload")); err != nil {
		t.Fatalf("zw.Write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zw.Close: %v", err)
	}
	dictBytes := dictBuf.Bytes()
	var dictHdr [2]byte
	copy(dictHdr[:], dictBytes[:2])

	err = ValidateHeaderNoDict(dictHdr)
	if !errors.Is(err, ErrPresetDictionary) || errors.Is(err, ErrInvalidHeader) {
		t.Fatalf("ValidateHeaderNoDict(FDICT) = %v, want ErrPresetDictionary", err)
	}
	if _, infErr := InflateBytesExact(dictBytes, uint64(len("preset-dict payload"))); !errors.Is(infErr, ErrPresetDictionary) {
		t.Fatalf("InflateBytesExact(FDICT) = %v, want ErrPresetDictionary", infErr)
	}
}

func TestTruncatedHeadersAndSourceErrors(t *testing.T) {
	t.Parallel()

	// 0-byte input -> Offset 0, Truncated: true.
	s0, err0 := Open(bytes.NewReader(nil), true)
	var hErr0 *HeaderError
	if !errors.Is(err0, ErrInvalidHeader) || !errors.As(err0, &hErr0) || !hErr0.Truncated || hErr0.Offset != 0 {
		t.Fatalf("0-byte Open = %#v, want truncated HeaderError at offset 0", err0)
	}
	if s0.ConsumedCount() != 0 || len(s0.Consumed()) != 0 {
		t.Fatalf("0-byte Consumed = (%d, %x), want (0, empty)", s0.ConsumedCount(), s0.Consumed())
	}

	// 1-byte input -> Offset 1, Truncated: true.
	s1, err1 := Open(readerOnly{r: bytes.NewReader([]byte{0x78})}, true)
	var hErr1 *HeaderError
	if !errors.Is(err1, ErrInvalidHeader) || !errors.As(err1, &hErr1) || !hErr1.Truncated || hErr1.Offset != 1 {
		t.Fatalf("1-byte Open = %#v, want truncated HeaderError at offset 1", err1)
	}
	if s1.ConsumedCount() != 1 || !bytes.Equal(s1.Consumed(), []byte{0x78}) {
		t.Fatalf("1-byte Consumed = (%d, %x), want (1, 78)", s1.ConsumedCount(), s1.Consumed())
	}

	// Underlying non-EOF reader error passthrough at offset 0, offset 1, mid-stream, and trailing check.
	diskErr := errors.New("simulated I/O failure")
	validCompressed, err := Deflate([]byte("hello world"), zlib.DefaultCompression)
	if err != nil {
		t.Fatalf("Deflate: %v", err)
	}

	for _, cut := range []int{0, 1, 2, len(validCompressed) - 2} {
		fr := &failingReader{prefix: validCompressed[:cut], err: diskErr}
		gotPayload, gotConsumed, gotErr := InflateExact(readerOnly{r: fr}, uint64(len("hello world")), true)
		if !errors.Is(gotErr, diskErr) {
			t.Fatalf("cut=%d: InflateExact err = %v, want diskErr", cut, gotErr)
		}
		if errors.Is(gotErr, ErrInvalidHeader) || errors.Is(gotErr, ErrCorruptStream) || errors.Is(gotErr, ErrSizeMismatch) {
			t.Fatalf("cut=%d: source error falsely classified as codec error: %v", cut, gotErr)
		}
		if gotPayload != nil {
			t.Fatalf("cut=%d: expected nil payload on error", cut)
		}
		if !bytes.Equal(gotConsumed, validCompressed[:cut]) {
			t.Fatalf("cut=%d: gotConsumed = %x, want %x", cut, gotConsumed, validCompressed[:cut])
		}
	}

	// Source error during VerifyNoTrailingBytes (and sticky SourceErr on repeat calls).
	frAfter := &failingReader{prefix: validCompressed, err: diskErr}
	sAfter, err := OpenByteReader(byteReaderOnly{br: frAfter}, true)
	if err != nil {
		t.Fatalf("OpenByteReader: %v", err)
	}
	body, err := io.ReadAll(sAfter)
	if err != nil || string(body) != "hello world" {
		t.Fatalf("ReadAll = (%q, %v)", body, err)
	}
	if err := sAfter.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sAfter.VerifyNoTrailingBytes(); !errors.Is(err, diskErr) || !errors.Is(sAfter.SourceErr(), diskErr) {
		t.Fatalf("VerifyNoTrailingBytes = %v (SourceErr=%v), want diskErr", err, sAfter.SourceErr())
	}
	if err := sAfter.VerifyNoTrailingBytes(); !errors.Is(err, diskErr) {
		t.Fatalf("second VerifyNoTrailingBytes = %v, want sticky diskErr", err)
	}

	// Read/Close on uninitialized Stream after failed Open (both header error and source error).
	if _, rErr := s0.Read(make([]byte, 1)); !errors.Is(rErr, ErrCorruptStream) {
		t.Fatalf("Read on failed header Stream = %v, want ErrCorruptStream", rErr)
	}
	if cErr := s0.Close(); cErr != nil {
		t.Fatalf("Close on failed header Stream = %v, want nil", cErr)
	}
	sFailOpen, fErr := Open(readerOnly{r: &failingReader{err: diskErr}}, false)
	if !errors.Is(fErr, diskErr) {
		t.Fatalf("Open(failingReader) = %v, want diskErr", fErr)
	}
	if _, rErr := sFailOpen.Read(make([]byte, 1)); !errors.Is(rErr, diskErr) {
		t.Fatalf("Read on source-failed Stream = %v, want diskErr", rErr)
	}

	// Zero-progress io.Reader surfaces io.ErrNoProgress rather than spinning forever.
	noProgR := zeroProgressReader{}
	if _, npErr := Open(noProgR, false); !errors.Is(npErr, io.ErrNoProgress) {
		t.Fatalf("Open(zeroProgressReader) = %v, want io.ErrNoProgress", npErr)
	}
}

func TestNonOverreadingStreamAndSentinelPreservation(t *testing.T) {
	t.Parallel()

	const sentinel = "SENTINEL_AFTER_ZLIB"
	payload := []byte("non-overreading payload across compression levels\nline two\n")

	for level := -1; level <= 9; level++ {
		compressed, err := Deflate(payload, level)
		if err != nil {
			t.Fatalf("level %d Deflate: %v", level, err)
		}
		framed := append(bytes.Clone(compressed), sentinel...)

		// 1. InflateByteReaderExact over bytes.Reader.
		br := bytes.NewReader(framed)
		got, consumed, err := InflateByteReaderExact(br, uint64(len(payload)), true)
		if err != nil {
			t.Fatalf("level %d InflateByteReaderExact: %v", level, err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("level %d payload mismatch", level)
		}
		if !bytes.Equal(consumed, compressed) {
			t.Fatalf("level %d consumed = %d bytes, want %d bytes", level, len(consumed), len(compressed))
		}
		if br.Len() != len(sentinel) {
			t.Fatalf("level %d remaining bytes = %d, want %d", level, br.Len(), len(sentinel))
		}
		rest, _ := io.ReadAll(br)
		if string(rest) != sentinel {
			t.Fatalf("level %d rest = %q, want %q", level, rest, sentinel)
		}

		// 2. Open over a pure io.Reader (no io.ByteReader) preserves trailing bytes in rawR.
		rawR := bytes.NewReader(framed)
		s, err := Open(readerOnly{r: rawR}, true)
		if err != nil {
			t.Fatalf("level %d Open(readerOnly): %v", level, err)
		}
		streamOut, err := io.ReadAll(s)
		if err != nil {
			t.Fatalf("level %d ReadAll: %v", level, err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("level %d Close: %v", level, err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("level %d second idempotent Close: %v", level, err)
		}
		if !bytes.Equal(streamOut, payload) {
			t.Fatalf("level %d streamOut mismatch", level)
		}
		if s.ConsumedCount() != uint64(len(compressed)) || !bytes.Equal(s.Consumed(), compressed) {
			t.Fatalf("level %d Open consumed = (%d, %d), want %d", level, s.ConsumedCount(), len(s.Consumed()), len(compressed))
		}
		if rawR.Len() != len(sentinel) {
			t.Fatalf("level %d rawR.Len() = %d, want %d", level, rawR.Len(), len(sentinel))
		}

		// 3. Open over iotest.DataErrReader on exact compressed bytes exercises (1, io.EOF) on the final Adler-32 byte.
		sDataErr, err := Open(readerOnly{r: iotest.DataErrReader(bytes.NewReader(compressed))}, true)
		if err != nil {
			t.Fatalf("level %d Open(DataErrReader): %v", level, err)
		}
		gotDataErr, err := io.ReadAll(sDataErr)
		if err != nil || !bytes.Equal(gotDataErr, payload) {
			t.Fatalf("level %d DataErrReader ReadAll = (%v, match=%v)", level, err, bytes.Equal(gotDataErr, payload))
		}
		if err := sDataErr.VerifyNoTrailingBytes(); err != nil {
			t.Fatalf("level %d DataErrReader VerifyNoTrailingBytes: %v", level, err)
		}
		if err := sDataErr.Close(); err != nil {
			t.Fatalf("level %d DataErrReader Close: %v", level, err)
		}
	}
}

func TestInflateBytesExactErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-binary-compression", "REQ-patch-read-binary", "REQ-patch-read-invalid")

	payload := []byte("exact size and checksum verification")
	compressed, err := Deflate(payload, zlib.DefaultCompression)
	if err != nil {
		t.Fatalf("Deflate: %v", err)
	}

	// Trailing bytes rejected by InflateBytesExact and VerifyNoTrailingBytes.
	withTrailing := append(bytes.Clone(compressed), 0x00)
	if _, err := InflateBytesExact(withTrailing, uint64(len(payload))); !errors.Is(err, ErrTrailingBytes) {
		t.Fatalf("InflateBytesExact(trailing) = %v, want ErrTrailingBytes", err)
	}
	sTrail, err := Open(bytes.NewReader(withTrailing), false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := io.ReadAll(sTrail); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := sTrail.VerifyNoTrailingBytes(); !errors.Is(err, ErrTrailingBytes) {
		t.Fatalf("VerifyNoTrailingBytes = %v, want ErrTrailingBytes", err)
	}

	// Wrong Adler-32 trailer -> ErrCorruptStream.
	badAdler := bytes.Clone(compressed)
	badAdler[len(badAdler)-1] ^= 0xff
	if _, err := InflateBytesExact(badAdler, uint64(len(payload))); !errors.Is(err, ErrCorruptStream) {
		t.Fatalf("InflateBytesExact(badAdler) = %v, want ErrCorruptStream", err)
	}

	// Truncated compressed stream (mid-deflate and mid-Adler-32) -> ErrCorruptStream (NOT ErrSizeMismatch).
	for _, chop := range []int{3, len(compressed) - 2} {
		if _, err := InflateBytesExact(compressed[:chop], uint64(len(payload))); !errors.Is(err, ErrCorruptStream) {
			t.Fatalf("chop=%d: InflateBytesExact = %v, want ErrCorruptStream", chop, err)
		}
		if errors.Is(err, ErrSizeMismatch) {
			t.Fatalf("chop=%d: truncated compressed stream falsely matched ErrSizeMismatch", chop)
		}
	}

	// Declared expectedSize larger than valid uncompressed payload -> ErrSizeMismatch (Truncated: true).
	_, err = InflateBytesExact(compressed, uint64(len(payload)+5))
	var smTrunc *SizeMismatchError
	if !errors.Is(err, ErrSizeMismatch) || !errors.As(err, &smTrunc) || !smTrunc.Truncated || smTrunc.Actual != uint64(len(payload)) {
		t.Fatalf("larger expectedSize err = %#v, want Truncated SizeMismatchError", err)
	}

	// Empty uncompressed payload when expectedSize > 0 -> ErrSizeMismatch (Truncated: true, Actual: 0).
	emptyComp, err := Deflate(nil, zlib.DefaultCompression)
	if err != nil {
		t.Fatalf("Deflate(nil): %v", err)
	}
	if got, err := InflateBytesExact(emptyComp, 0); err != nil || len(got) != 0 {
		t.Fatalf("InflateBytesExact(empty, 0) = (%x, %v)", got, err)
	}
	_, err = InflateBytesExact(emptyComp, 4)
	if !errors.Is(err, ErrSizeMismatch) || !errors.As(err, &smTrunc) || !smTrunc.Truncated || smTrunc.Actual != 0 {
		t.Fatalf("empty with expectedSize=4 err = %#v, want Actual=0 Truncated SizeMismatchError", err)
	}

	// Declared expectedSize smaller than valid uncompressed payload -> ErrSizeMismatch (Exceeded: true).
	_, err = InflateBytesExact(compressed, uint64(len(payload)-1))
	var smExc *SizeMismatchError
	if !errors.Is(err, ErrSizeMismatch) || !errors.As(err, &smExc) || !smExc.Exceeded || smExc.Actual != uint64(len(payload)) {
		t.Fatalf("smaller expectedSize err = %#v, want Exceeded SizeMismatchError", err)
	}
	_, err = InflateBytesExact(compressed, 0)
	if !errors.Is(err, ErrSizeMismatch) || !errors.As(err, &smExc) || !smExc.Exceeded || smExc.Actual != 1 {
		t.Fatalf("expectedSize=0 on non-empty err = %#v, want Exceeded SizeMismatchError", err)
	}

	// Huge declared expectedSize (<= math.MaxInt) on a small stream fails incrementally with Truncated SizeMismatchError without multi-GiB preallocation.
	_, err = InflateBytesExact(compressed, 1<<30)
	if !errors.Is(err, ErrSizeMismatch) || !errors.As(err, &smTrunc) || !smTrunc.Truncated || smTrunc.Actual != uint64(len(payload)) {
		t.Fatalf("1 GiB expectedSize on short stream err = %#v, want Truncated SizeMismatchError", err)
	}
	// Multi-chunk inflation above 64 KiB succeeds cleanly.
	bigPayload := bytes.Repeat([]byte("abcd1234"), 10000) // 80 KiB
	bigComp, err := Deflate(bigPayload, zlib.BestSpeed)
	if err != nil {
		t.Fatalf("Deflate(80 KiB): %v", err)
	}
	bigOut, err := InflateBytesExact(bigComp, uint64(len(bigPayload)))
	if err != nil || !bytes.Equal(bigOut, bigPayload) {
		t.Fatalf("InflateBytesExact(80 KiB) failed: err=%v len=%d", err, len(bigOut))
	}

	// Declared expectedSize > math.MaxInt -> ErrSizeMismatch (Overflow: true).
	_, err = InflateBytesExact(emptyComp, uint64(math.MaxInt)+1)
	var smOv *SizeMismatchError
	if !errors.Is(err, ErrSizeMismatch) || !errors.As(err, &smOv) || !smOv.Overflow {
		t.Fatalf("overflow expectedSize err = %#v, want Overflow SizeMismatchError", err)
	}
	_, _, err = InflateExact(readerOnly{r: bytes.NewReader(emptyComp)}, math.MaxUint64, false)
	if !errors.Is(err, ErrSizeMismatch) || !errors.As(err, &smOv) || !smOv.Overflow {
		t.Fatalf("InflateExact overflow err = %#v, want Overflow SizeMismatchError", err)
	}
}

func TestNilReaderPanics(t *testing.T) {
	t.Parallel()

	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic on nil input", name)
			}
		}()
		fn()
	}

	mustPanic("Open", func() { _, _ = Open(nil, false) })
	mustPanic("OpenByteReader", func() { _, _ = OpenByteReader(nil, false) })
	mustPanic("InflateExact", func() { _, _, _ = InflateExact(nil, 0, false) })
	mustPanic("InflateByteReaderExact", func() { _, _, _ = InflateByteReaderExact(nil, 0, false) })
}

func TestRapidDeflateInflateAndHeaderProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-binary-compression", "REQ-patch-read-binary")

	rapid.Check(t, func(t *rapid.T) {
		payload := rapid.SliceOfBytesMatching(`[\x00-\xff]*`).Draw(t, "payload")
		if len(payload) > 4096 {
			payload = payload[:4096]
		}
		level := rapid.IntRange(-1, 9).Draw(t, "level")
		trailing := rapid.SliceOfBytesMatching(`[\x00-\xff]*`).Draw(t, "trailing")

		compressed, err := Deflate(payload, level)
		if err != nil {
			t.Fatalf("Deflate(len=%d, level=%d): %v", len(payload), level, err)
		}
		if len(compressed) < 6 {
			t.Fatalf("compressed stream shorter than 2-byte header + 4-byte trailer: %d", len(compressed))
		}
		var hdr [2]byte
		copy(hdr[:], compressed[:2])
		if err := ValidateHeaderNoDict(hdr); err != nil {
			t.Fatalf("ValidateHeaderNoDict(%x): %v", hdr, err)
		}

		// Standalone exact inflation succeeds when no trailing bytes exist and rejects trailing bytes otherwise.
		gotExact, err := InflateBytesExact(compressed, uint64(len(payload)))
		if err != nil {
			t.Fatalf("InflateBytesExact: %v", err)
		}
		if !bytes.Equal(gotExact, payload) {
			t.Fatalf("InflateBytesExact round-trip mismatch")
		}

		combined := append(bytes.Clone(compressed), trailing...)
		br := bytes.NewReader(combined)
		gotStream, consumed, err := InflateExact(readerOnly{r: br}, uint64(len(payload)), true)
		if err != nil {
			t.Fatalf("InflateExact: %v", err)
		}
		if !bytes.Equal(gotStream, payload) {
			t.Fatalf("InflateExact payload mismatch")
		}
		if !bytes.Equal(consumed, compressed) {
			t.Fatalf("InflateExact consumed %d bytes, want %d", len(consumed), len(compressed))
		}
		if br.Len() != len(trailing) {
			t.Fatalf("InflateExact overread: br.Len() = %d, want %d", br.Len(), len(trailing))
		}

		if len(trailing) > 0 {
			if _, err := InflateBytesExact(combined, uint64(len(payload))); !errors.Is(err, ErrTrailingBytes) {
				t.Fatalf("expected ErrTrailingBytes for %d trailing bytes, got %v", len(trailing), err)
			}
		}
	})

	rapid.Check(t, func(t *rapid.T) {
		b0 := rapid.Byte().Draw(t, "b0")
		b1 := rapid.Byte().Draw(t, "b1")
		hdr := [2]byte{b0, b1}

		rfcValid := (b0&0x0f) == 8 && (b0>>4) <= 7 && (uint16(b0)*256+uint16(b1))%31 == 0
		hasDict := (b1 & 0x20) != 0

		err := ValidateHeaderNoDict(hdr)
		switch {
		case !rfcValid:
			if !errors.Is(err, ErrInvalidHeader) || errors.Is(err, ErrPresetDictionary) {
				t.Fatalf("hdr=%x: got %v, want ErrInvalidHeader", hdr, err)
			}
		case hasDict:
			if !errors.Is(err, ErrPresetDictionary) || errors.Is(err, ErrInvalidHeader) {
				t.Fatalf("hdr=%x: got %v, want ErrPresetDictionary", hdr, err)
			}
		default:
			if err != nil {
				t.Fatalf("hdr=%x: unexpected error %v", hdr, err)
			}
		}
	})
}

type failingWriter struct {
	limit   int
	written int
	err     error
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.written >= f.limit {
		return 0, f.err
	}
	remain := f.limit - f.written
	if len(p) <= remain {
		f.written += len(p)
		return len(p), nil
	}
	f.written += remain
	return remain, f.err
}

func TestPooledReaderWriterLifecycleAndConcurrency(t *testing.T) {
	t.Parallel()

	payload := bytes.Repeat([]byte("pooled-zlib-roundtrip-line\n"), 64)
	compressed, err := Deflate(payload, DefaultCompression)
	if err != nil {
		t.Fatalf("Deflate: %v", err)
	}

	// Read after Close on a valid Stream returns ErrCorruptStream rather than touching pooled state.
	s, err := OpenByteReader(bytes.NewReader(compressed), false)
	if err != nil {
		t.Fatalf("OpenByteReader: %v", err)
	}
	if _, err := io.ReadAll(s); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, rErr := s.Read(make([]byte, 8)); !errors.Is(rErr, ErrCorruptStream) {
		t.Fatalf("Read after Close = %v, want ErrCorruptStream", rErr)
	}

	// Writer Flush, idempotent Close, Write/Flush after Close, and pool recovery after underlying Write failure.
	var okBuf bytes.Buffer
	zw, err := NewWriterLevel(&okBuf, BestSpeed)
	if err != nil {
		t.Fatalf("NewWriterLevel: %v", err)
	}
	if _, err := zw.Write(payload[:32]); err != nil {
		t.Fatalf("Write(1): %v", err)
	}
	if err := zw.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if _, err := zw.Write(payload[32:]); err != nil {
		t.Fatalf("Write(2): %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("Close(1): %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("Close(2): %v", err)
	}
	if _, wErr := zw.Write([]byte("late")); wErr == nil {
		t.Fatal("expected Write after Close to fail")
	}
	if fErr := zw.Flush(); fErr == nil {
		t.Fatal("expected Flush after Close to fail")
	}
	gotFlushed, err := InflateBytesExact(okBuf.Bytes(), uint64(len(payload)))
	if err != nil || !bytes.Equal(gotFlushed, payload) {
		t.Fatalf("InflateBytesExact(flushed) = (len=%d, err=%v)", len(gotFlushed), err)
	}

	sinkErr := errors.New("sink write failure")
	fw := &failingWriter{limit: 4, err: sinkErr}
	badZw, err := NewWriterLevel(fw, BestSpeed)
	if err != nil {
		t.Fatalf("NewWriterLevel(failingWriter): %v", err)
	}
	_, _ = badZw.Write(payload)
	cErr1 := badZw.Close()
	cErr2 := badZw.Close()
	if !errors.Is(cErr1, sinkErr) || !errors.Is(cErr2, sinkErr) {
		t.Fatalf("Close on failing writer = (%v, %v), want sinkErr", cErr1, cErr2)
	}

	// Concurrent Deflate + NewWriterLevel + InflateBytesExact + corrupt-stream recovery across levels -1..9.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for iter := range 40 {
				level := ((worker + iter) % 11) - 1
				msg := append(bytes.Clone(payload), byte(worker), byte(iter))
				comp, dErr := Deflate(msg, level)
				if dErr != nil {
					t.Errorf("Deflate(level=%d): %v", level, dErr)
					return
				}
				corrupt := bytes.Clone(comp)
				corrupt[len(corrupt)-1] ^= 0x55
				if _, badErr := InflateBytesExact(corrupt, uint64(len(msg))); !errors.Is(badErr, ErrCorruptStream) {
					t.Errorf("InflateBytesExact(corrupt) = %v, want ErrCorruptStream", badErr)
					return
				}
				out, iErr := InflateBytesExact(comp, uint64(len(msg)))
				if iErr != nil || !bytes.Equal(out, msg) {
					t.Errorf("InflateBytesExact(valid, level=%d): err=%v match=%v", level, iErr, bytes.Equal(out, msg))
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

type countingReaderOnly struct {
	data  []byte
	pos   int
	reads int
}

func (c *countingReaderOnly) Read(p []byte) (int, error) {
	c.reads++
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	n := copy(p, c.data[c.pos:])
	c.pos += n
	return n, nil
}

type countingByteAndReader struct {
	data      []byte
	pos       int
	reads     int
	byteReads int
	endErr    error
}

func (c *countingByteAndReader) Read(p []byte) (int, error) {
	c.reads++
	if c.pos >= len(c.data) {
		if c.endErr != nil {
			return 0, c.endErr
		}
		return 0, io.EOF
	}
	n := copy(p, c.data[c.pos:])
	c.pos += n
	if c.pos >= len(c.data) && c.endErr != nil {
		return n, c.endErr
	}
	return n, nil
}

func (c *countingByteAndReader) ReadByte() (byte, error) {
	c.byteReads++
	if c.pos >= len(c.data) {
		if c.endErr != nil {
			return 0, c.endErr
		}
		return 0, io.EOF
	}
	b := c.data[c.pos]
	c.pos++
	return b, nil
}

type bogusBulkReader struct {
	prefix []byte
	pos    int
	badN   int
	badErr error
}

func (b *bogusBulkReader) Read(p []byte) (int, error) {
	if b.pos < len(b.prefix) {
		n := copy(p, b.prefix[b.pos:])
		b.pos += n
		return n, nil
	}
	return b.badN, b.badErr
}

func (b *bogusBulkReader) ReadByte() (byte, error) {
	if b.pos < len(b.prefix) {
		ch := b.prefix[b.pos]
		b.pos++
		return ch, nil
	}
	return 0, io.EOF
}

func TestWriterNilReceiverAndBulkStoredBlockNoOverread(t *testing.T) {
	t.Parallel()

	// Nil *Writer guards Write, Flush, and Close cleanly.
	var nilWriter *Writer
	if _, err := nilWriter.Write([]byte("x")); err == nil {
		t.Fatal("expected (*Writer)(nil).Write to return error")
	}
	if err := nilWriter.Flush(); err == nil {
		t.Fatal("expected (*Writer)(nil).Flush to return error")
	}
	if err := nilWriter.Close(); err != nil {
		t.Fatalf("(*Writer)(nil).Close() = %v, want nil", err)
	}

	// Concrete *Writer from NewWriter exposes Flush directly.
	var directBuf bytes.Buffer
	directW := NewWriter(&directBuf)
	if _, err := directW.Write([]byte("part-1-")); err != nil {
		t.Fatalf("directW.Write(1): %v", err)
	}
	if err := directW.Flush(); err != nil {
		t.Fatalf("directW.Flush(): %v", err)
	}
	if directBuf.Len() == 0 {
		t.Fatal("expected Flush() to write compressed bytes to underlying writer")
	}
	if _, err := directW.Write([]byte("part-2")); err != nil {
		t.Fatalf("directW.Write(2): %v", err)
	}
	if err := directW.Close(); err != nil {
		t.Fatalf("directW.Close(): %v", err)
	}
	gotDirect, err := InflateBytesExact(directBuf.Bytes(), uint64(len("part-1-part-2")))
	if err != nil || string(gotDirect) != "part-1-part-2" {
		t.Fatalf("InflateBytesExact(directW) = (%q, %v)", gotDirect, err)
	}

	// Stored deflate block (64 KiB, NoCompression) followed by trailing sentinel:
	// streamSource.Read must bulk-read stored blocks without overreading a single trailing byte.
	payload := make([]byte, 64*1024)
	for i := range payload {
		payload[i] = byte((i*31 + 17) & 0xff)
	}
	storedZlib, err := Deflate(payload, NoCompression)
	if err != nil {
		t.Fatalf("Deflate(NoCompression): %v", err)
	}
	trailing := []byte("NEXT-PACK-ENTRY-SENTINEL")
	combined := append(bytes.Clone(storedZlib), trailing...)

	// 1. io.Reader-only source (through singleByteReader.Read).
	ro := &countingReaderOnly{data: combined}
	s1, err := Open(ro, true)
	if err != nil {
		t.Fatalf("Open(countingReaderOnly): %v", err)
	}
	out1, err := io.ReadAll(s1)
	if err != nil || !bytes.Equal(out1, payload) {
		t.Fatalf("ReadAll(countingReaderOnly): len=%d err=%v", len(out1), err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("s1.Close: %v", err)
	}
	if s1.ConsumedCount() != uint64(len(storedZlib)) || !bytes.Equal(s1.Consumed(), storedZlib) {
		t.Fatalf("s1 consumed mismatch: count=%d want=%d", s1.ConsumedCount(), len(storedZlib))
	}
	if !bytes.Equal(combined[ro.pos:], trailing) {
		t.Fatalf("s1 overread trailing bytes: remaining=%q want=%q", combined[ro.pos:], trailing)
	}
	if ro.reads > 64 {
		t.Fatalf("expected bulk Read on 64 KiB stored block (<=64 Read calls), got %d", ro.reads)
	}

	// 2. Combined io.ByteReader + io.Reader source.
	br := &countingByteAndReader{data: combined}
	s2, err := OpenByteReader(br, true)
	if err != nil {
		t.Fatalf("OpenByteReader(countingByteAndReader): %v", err)
	}
	out2, err := io.ReadAll(s2)
	if err != nil || !bytes.Equal(out2, payload) {
		t.Fatalf("ReadAll(countingByteAndReader): len=%d err=%v", len(out2), err)
	}
	if err := s2.Close(); err != nil {
		t.Fatalf("s2.Close: %v", err)
	}
	if s2.ConsumedCount() != uint64(len(storedZlib)) || !bytes.Equal(s2.Consumed(), storedZlib) {
		t.Fatalf("s2 consumed mismatch: count=%d want=%d", s2.ConsumedCount(), len(storedZlib))
	}
	if !bytes.Equal(combined[br.pos:], trailing) {
		t.Fatalf("s2 overread trailing bytes: remaining=%q want=%q", combined[br.pos:], trailing)
	}
	if br.reads == 0 || br.reads > 32 || br.byteReads > 64 {
		t.Fatalf("expected bulk Read dispatch on stored block, got reads=%d byteReads=%d", br.reads, br.byteReads)
	}

	// 3. Non-EOF error returned alongside final trailer bytes must NOT be swallowed as clean EOF
	// (for both OpenByteReader and Open(readerOnly) via singleByteReader.Read).
	diskErr := errors.New("trailer read error")
	errOnEnd := &countingByteAndReader{data: storedZlib, endErr: diskErr}
	sErr, err := OpenByteReader(errOnEnd, false)
	if err != nil {
		t.Fatalf("OpenByteReader(errOnEnd): %v", err)
	}
	if _, rErr := io.ReadAll(sErr); !errors.Is(rErr, diskErr) {
		t.Fatalf("ReadAll(errOnEnd) = %v, want diskErr", rErr)
	}
	if !errors.Is(sErr.SourceErr(), diskErr) {
		t.Fatalf("SourceErr() = %v, want diskErr", sErr.SourceErr())
	}
	_ = sErr.Close()

	errOnEndRO := &countingByteAndReader{data: storedZlib, endErr: diskErr}
	sErrRO, err := Open(readerOnly{r: errOnEndRO}, false)
	if err != nil {
		t.Fatalf("Open(readerOnly errOnEnd): %v", err)
	}
	if _, rErr := io.ReadAll(sErrRO); !errors.Is(rErr, diskErr) {
		t.Fatalf("ReadAll(readerOnly errOnEnd) = %v, want diskErr", rErr)
	}
	if !errors.Is(sErrRO.SourceErr(), diskErr) {
		t.Fatalf("readerOnly SourceErr() = %v, want diskErr", sErrRO.SourceErr())
	}
	_ = sErrRO.Close()

	// 4. Invalid byte counts returned by bulk Read fail cleanly with sourceErr.
	for _, badN := range []int{-1, 100000} {
		// Provide 2-byte zlib header + 5-byte deflate stored header so flate enters bulk Read for stored payload.
		bogus := &bogusBulkReader{prefix: storedZlib[:7], badN: badN}
		sBad, openErr := OpenByteReader(bogus, false)
		if openErr != nil {
			t.Fatalf("OpenByteReader(bogus badN=%d): %v", badN, openErr)
		}
		if _, rErr := io.ReadAll(sBad); rErr == nil || sBad.SourceErr() == nil {
			t.Fatalf("bogus bulk Read(badN=%d) = (%v, sourceErr=%v), want error", badN, rErr, sBad.SourceErr())
		}
		_ = sBad.Close()
	}

	// 5. Both singleByteReader.Read (io.Reader-only) and Stream.readRaw (io.ByteReader+io.Reader)
	// return io.ErrNoProgress on repeated (0, nil) reads.
	sNoProgRO, err := Open(readerOnly{r: &bogusBulkReader{prefix: storedZlib[:7], badN: 0, badErr: nil}}, false)
	if err != nil {
		t.Fatalf("Open(noProgress readerOnly): %v", err)
	}
	if _, rErr := io.ReadAll(sNoProgRO); !errors.Is(rErr, io.ErrNoProgress) {
		t.Fatalf("ReadAll(noProgress readerOnly) = %v, want io.ErrNoProgress", rErr)
	}
	_ = sNoProgRO.Close()

	sNoProgBR, err := OpenByteReader(&bogusBulkReader{prefix: storedZlib[:7], badN: 0, badErr: nil}, false)
	if err != nil {
		t.Fatalf("OpenByteReader(noProgress): %v", err)
	}
	if _, rErr := io.ReadAll(sNoProgBR); !errors.Is(rErr, io.ErrNoProgress) {
		t.Fatalf("ReadAll(noProgress byteReader) = %v, want io.ErrNoProgress", rErr)
	}
	_ = sNoProgBR.Close()
}
