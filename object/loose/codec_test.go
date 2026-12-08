package loose

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func TestShardPathsAndEncodingRoundTrip(t *testing.T) {
	ctx := context.Background()
	payload := []byte("hello loose toolbox\n")
	id, err := object.HashObject(ctx, object.SHA1, object.KindBlob, int64(len(payload)), bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("HashObject: %v", err)
	}
	hex := id.String()
	if !IsHexShardDir(hex[:2]) || IsHexShardDir("GG") || IsHexShardDir("0") || IsHexShardDir("AA") {
		t.Fatalf("IsHexShardDir unexpected")
	}
	if !IsLooseSuffix(object.SHA1, hex[2:]) || IsLooseSuffix(object.SHA1, strings.ToUpper(hex[2:])) || IsLooseSuffix(object.FormatUnset, hex[2:]) {
		t.Fatalf("IsLooseSuffix unexpected")
	}
	if rel, err := RelativePath(id); err != nil || rel != hex[:2]+"/"+hex[2:] {
		t.Fatalf("RelativePath = (%q, %v)", rel, err)
	}
	nullID, _ := object.SHA1.NullID()
	if _, err := RelativePath(nullID); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("RelativePath(null) = %v, want ErrInvalidLookupArgument", err)
	}
	if _, err := RelativePath(object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("RelativePath(unset) = %v, want ErrInvalidLookupArgument", err)
	}
	if parsed, ok := ParseObjectPath(object.SHA1, hex[:2], hex[2:]); !ok || parsed != id {
		t.Fatalf("ParseObjectPath = (%v, %v)", parsed, ok)
	}
	if _, ok := ParseObjectPath(object.SHA1, "00", strings.Repeat("0", 38)); ok {
		t.Fatalf("ParseObjectPath accepted null ID")
	}

	encoded, err := EncodeBytes(object.KindBlob, payload)
	if err != nil {
		t.Fatalf("EncodeBytes: %v", err)
	}
	var streamed bytes.Buffer
	if err := EncodeStream(ctx, &streamed, object.KindBlob, uint64(len(payload)), bytes.NewReader(payload), zlibstream.DefaultCompression); err != nil {
		t.Fatalf("EncodeStream: %v", err)
	}
	if !bytes.Equal(encoded, streamed.Bytes()) {
		t.Fatalf("EncodeStream bytes differ from EncodeBytes")
	}

	kind, sz, err := ReadHeaderFrom(bytes.NewReader(encoded), id, "mem")
	if err != nil || kind != object.KindBlob || sz != uint64(len(payload)) {
		t.Fatalf("ReadHeaderFrom = (%v, %d, %v)", kind, sz, err)
	}

	rc, err := OpenStreamFrom(ctx, io.NopCloser(bytes.NewReader(streamed.Bytes())), id, "mem", object.KindBlob, sz)
	if err != nil {
		t.Fatalf("OpenStreamFrom: %v", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %q, want %q", got, payload)
	}
}

func TestParseStoredTypeBytesAndParseDeclaredSize(t *testing.T) {
	id1, err := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	if k, err := ParseStoredTypeBytes(id1, []byte("commit"), "loose", false); err != nil || k != object.KindCommit {
		t.Fatalf("ParseStoredTypeBytes(commit) = (%v, %v)", k, err)
	}
	if _, err := ParseStoredTypeBytes(id1, []byte("weird"), "objects/11/111...", false); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ParseStoredTypeBytes(weird) = %v, want ErrCorrupt", err)
	}
	if _, err := ParseStoredTypeBytes(id1, nil, "pack-ofs-42", true); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ParseStoredTypeBytes(unavailable) = %v, want ErrCorrupt", err)
	}
	if sz, err := ParseDeclaredSize(id1, []byte("18446744073709551615")); err != nil || sz != math.MaxUint64 {
		t.Fatalf("ParseDeclaredSize(MaxUint64) = (%d, %v)", sz, err)
	}
	if _, err := ParseDeclaredSize(id1, []byte("18446744073709551616")); !errors.Is(err, object.ErrSizeOutOfRange) {
		t.Fatalf("ParseDeclaredSize(2^64) = %v, want ErrSizeOutOfRange", err)
	}
	if _, err := ParseDeclaredSize(id1, []byte("-1")); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ParseDeclaredSize(-1) = %v, want ErrCorrupt", err)
	}
	if _, err := ParseDeclaredSize(id1, nil); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ParseDeclaredSize(empty) = %v, want ErrCorrupt", err)
	}
}

func TestRapidLooseRoundTripAndShardPathProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		ctx := context.Background()
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(t, "format")
		kind := rapid.SampledFrom([]object.Kind{
			object.KindBlob, object.KindTree, object.KindCommit, object.KindTag,
		}).Draw(t, "kind")
		payload := rapid.SliceOfN(rapid.Byte(), 0, 512).Draw(t, "payload")

		id, err := object.HashObject(ctx, format, kind, int64(len(payload)), bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		rel, err := RelativePath(id)
		if err != nil {
			t.Fatalf("RelativePath(%s): %v", id, err)
		}
		hex := id.String()
		if !IsHexShardDir(hex[:2]) || !IsLooseSuffix(format, hex[2:]) || rel != hex[:2]+"/"+hex[2:] {
			t.Fatalf("unexpected shard path decomposition for %s: %q", id, rel)
		}
		if parsed, ok := ParseObjectPath(format, hex[:2], hex[2:]); !ok || parsed != id {
			t.Fatalf("ParseObjectPath(%s) = (%s, %v)", id, parsed, ok)
		}

		encoded, err := EncodeBytes(kind, payload)
		if err != nil {
			t.Fatalf("EncodeBytes: %v", err)
		}
		gotKind, gotSize, err := ReadHeaderFrom(bytes.NewReader(encoded), id, "rapid")
		if err != nil || gotKind != kind || gotSize != uint64(len(payload)) {
			t.Fatalf("ReadHeaderFrom = (%v, %d, %v), want (%v, %d, nil)", gotKind, gotSize, err, kind, len(payload))
		}
		rc, err := OpenStreamFrom(ctx, io.NopCloser(bytes.NewReader(encoded)), id, "rapid", gotKind, gotSize)
		if err != nil {
			t.Fatalf("OpenStreamFrom: %v", err)
		}
		gotPayload, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(gotPayload, payload) {
			t.Fatalf("OpenStreamFrom payload mismatch: err=%v", err)
		}
		var rep object.VerifyReport
		if err := VerifyLooseStream(ctx, format, bytes.NewReader(encoded), "rapid", id, &rep); err != nil || !rep.OK() {
			t.Fatalf("VerifyLooseStream = (%+v, %v)", rep, err)
		}
	})
}

type countingNonByteReadCloser struct {
	data   []byte
	pos    int
	reads  int
	closed bool
}

func (c *countingNonByteReadCloser) Read(p []byte) (int, error) {
	c.reads++
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	n := copy(p, c.data[c.pos:])
	c.pos += n
	return n, nil
}

func (c *countingNonByteReadCloser) Close() error {
	c.closed = true
	return nil
}

func TestBufferedNonByteReaderStreamsVerifyAndPoolReuse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Build a 16 KiB payload with varied bytes so compressed form is several KiB.
	payload := make([]byte, 16*1024)
	for i := range payload {
		payload[i] = byte((i*131 + i/7) & 0xff)
	}
	id, err := object.HashObject(ctx, object.SHA1, object.KindBlob, int64(len(payload)), bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("HashObject: %v", err)
	}
	encoded, err := EncodeBytes(object.KindBlob, payload)
	if err != nil {
		t.Fatalf("EncodeBytes: %v", err)
	}

	// 1. ReadHeaderFrom buffers non-ByteReader input in a small bounded read instead of 1-byte reads.
	rHdr := &countingNonByteReadCloser{data: encoded}
	kind, sz, err := ReadHeaderFrom(rHdr, id, "buf-hdr")
	if err != nil || kind != object.KindBlob || sz != uint64(len(payload)) {
		t.Fatalf("ReadHeaderFrom = (%v, %d, %v)", kind, sz, err)
	}
	if rHdr.reads > 2 {
		t.Fatalf("ReadHeaderFrom issued %d Read calls, want <= 2", rHdr.reads)
	}

	// 2. OpenStreamFrom buffers non-ByteReader input and returns exact payload in few Read calls.
	rStream := &countingNonByteReadCloser{data: encoded}
	rc, err := OpenStreamFrom(ctx, rStream, id, "buf-stream", kind, sz)
	if err != nil {
		t.Fatalf("OpenStreamFrom: %v", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("OpenStreamFrom ReadAll: len=%d err=%v", len(got), err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("rc.Close(1): %v", err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("rc.Close(2): %v", err)
	}
	if !rStream.closed || rStream.reads > 4 {
		t.Fatalf("OpenStreamFrom closed=%v reads=%d, want closed=true reads<=4", rStream.closed, rStream.reads)
	}

	// 3. Trailing bytes are still detected as ErrCorrupt on buffered non-ByteReader streams.
	withTrailer := append(bytes.Clone(encoded), 0x42)
	rTrail := &countingNonByteReadCloser{data: withTrailer}
	rcTrail, err := OpenStreamFrom(ctx, rTrail, id, "buf-trail", kind, sz)
	if err != nil {
		t.Fatalf("OpenStreamFrom(trailing): %v", err)
	}
	if _, err := io.ReadAll(rcTrail); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("OpenStreamFrom(trailing) ReadAll = %v, want ErrCorrupt", err)
	}
	_ = rcTrail.Close()
	if !rTrail.closed {
		t.Fatal("expected trailing-byte stream Close to close underlying reader")
	}

	// 4. VerifyLooseStream buffers non-ByteReader input cleanly.
	rVer := &countingNonByteReadCloser{data: encoded}
	var rep object.VerifyReport
	if err := VerifyLooseStream(ctx, object.SHA1, rVer, "buf-verify", id, &rep); err != nil || !rep.OK() {
		t.Fatalf("VerifyLooseStream = (%+v, %v)", rep, err)
	}
	if rVer.reads > 4 {
		t.Fatalf("VerifyLooseStream issued %d Read calls, want <= 4", rVer.reads)
	}

	// 5. Concurrent pool acquire/release across ReadHeaderFrom, OpenStreamFrom (full & early close), and VerifyLooseStream.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 25 {
				k, s, hErr := ReadHeaderFrom(&countingNonByteReadCloser{data: encoded}, id, "conc-hdr")
				if hErr != nil || k != object.KindBlob || s != uint64(len(payload)) {
					t.Errorf("worker %d ReadHeaderFrom: (%v, %d, %v)", worker, k, s, hErr)
					return
				}
				src := &countingNonByteReadCloser{data: encoded}
				stream, oErr := OpenStreamFrom(ctx, src, id, "conc-stream", k, s)
				if oErr != nil {
					t.Errorf("worker %d OpenStreamFrom: %v", worker, oErr)
					return
				}
				if i%2 == 0 {
					var part [64]byte
					_, _ = stream.Read(part[:])
					_ = stream.Close()
				} else {
					b, rErr := io.ReadAll(stream)
					_ = stream.Close()
					if rErr != nil || !bytes.Equal(b, payload) {
						t.Errorf("worker %d ReadAll: err=%v len=%d", worker, rErr, len(b))
						return
					}
				}
				var vRep object.VerifyReport
				if vErr := VerifyLooseStream(ctx, object.SHA1, &countingNonByteReadCloser{data: encoded}, "conc-ver", id, &vRep); vErr != nil || !vRep.OK() {
					t.Errorf("worker %d VerifyLooseStream: (%+v, %v)", worker, vRep, vErr)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func FuzzLooseStreamCodec(f *testing.F) {
	ctx := context.Background()
	if enc, err := EncodeBytes(object.KindBlob, []byte("hello loose\n")); err == nil {
		f.Add(enc, false)
	}
	f.Add([]byte("x\x9c\x01\x00\x00\xff\xff"), true)

	f.Fuzz(func(_ *testing.T, data []byte, sha256 bool) {
		if len(data) > 1<<16 {
			return
		}
		format := object.SHA1
		hexID := "1111111111111111111111111111111111111111"
		if sha256 {
			format = object.SHA256
			hexID = "1111111111111111111111111111111111111111111111111111111111111111"
		}
		id, _ := object.ParseID(format, hexID)
		kind, sz, err := ReadHeaderFrom(io.NopCloser(bytes.NewReader(data)), id, "fuzz")
		if err == nil && sz <= 1<<18 {
			if rc, oErr := OpenStreamFrom(ctx, io.NopCloser(bytes.NewReader(data)), id, "fuzz", kind, sz); oErr == nil {
				_, _ = io.ReadAll(io.LimitReader(rc, 1<<18+1))
				_ = rc.Close()
			}
		}
		var rep object.VerifyReport
		_ = VerifyLooseStream(ctx, format, io.NopCloser(bytes.NewReader(data)), "fuzz", id, &rep)
	})
}

func TestOpenAnyStreamFromDirectErrorsAndResourceCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	payload := []byte("open-any-stream-direct-payload\n")
	id, err := object.HashObject(ctx, object.SHA1, object.KindBlob, int64(len(payload)), bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := EncodeBytes(object.KindBlob, payload)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Valid buffered non-ByteReader stream returns (kind, size, stream) in one pass and closes cleanly.
	srcOK := &countingNonByteReadCloser{data: encoded}
	kind, sz, stream, err := OpenAnyStreamFrom(ctx, srcOK, id, "any-ok")
	if err != nil || kind != object.KindBlob || sz != uint64(len(payload)) {
		t.Fatalf("OpenAnyStreamFrom(ok) = (%v, %d, %v)", kind, sz, err)
	}
	got, err := io.ReadAll(stream)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("OpenAnyStreamFrom ReadAll = (%q, %v)", got, err)
	}
	if err := stream.Close(); err != nil || !srcOK.closed {
		t.Fatalf("stream.Close() = %v, srcOK.closed=%v", err, srcOK.closed)
	}

	// 2. Trailing byte after zlib EOF on buffered non-ByteReader fails as ErrCorrupt and closes underlying rc.
	srcTrail := &countingNonByteReadCloser{data: append(bytes.Clone(encoded), 0x7f)}
	_, _, streamTrail, err := OpenAnyStreamFrom(ctx, srcTrail, id, "any-trail")
	if err != nil {
		t.Fatalf("OpenAnyStreamFrom(trailing): %v", err)
	}
	if _, err := io.ReadAll(streamTrail); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("OpenAnyStreamFrom(trailing) ReadAll = %v, want ErrCorrupt", err)
	}
	_ = streamTrail.Close()
	if !srcTrail.closed {
		t.Fatal("expected trailing-byte stream Close to close underlying ReadCloser")
	}

	// 3. Cancelled context closes rc immediately before reading.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	srcCancel := &countingNonByteReadCloser{data: encoded}
	if _, _, _, err := OpenAnyStreamFrom(cancelCtx, srcCancel, id, "any-cancel"); !errors.Is(err, context.Canceled) || !srcCancel.closed {
		t.Fatalf("OpenAnyStreamFrom(canceled) = %v (closed=%v), want context.Canceled with closed=true", err, srcCancel.closed)
	}

	// 4. Malformed header, oversized >MaxUint64 size, and corrupt zlib header all close rc on error.
	deflateRaw := func(raw []byte) []byte {
		var buf bytes.Buffer
		zw, wErr := zlibstream.NewWriterLevel(&buf, zlibstream.DefaultCompression)
		if wErr != nil {
			t.Fatal(wErr)
		}
		if _, wErr := zw.Write(raw); wErr != nil {
			t.Fatal(wErr)
		}
		if wErr := zw.Close(); wErr != nil {
			t.Fatal(wErr)
		}
		return buf.Bytes()
	}
	for _, tc := range []struct {
		name    string
		raw     []byte
		wantErr error
	}{
		{name: "malformed_header", raw: deflateRaw([]byte("bogus 4\x00abcd")), wantErr: object.ErrCorrupt},
		{name: "oversized_uint64", raw: deflateRaw([]byte("blob 18446744073709551616\x00")), wantErr: object.ErrSizeOutOfRange},
		{name: "corrupt_zlib_header", raw: []byte{0xff, 0xff, 0xff, 0xff}, wantErr: object.ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srcBad := &countingNonByteReadCloser{data: tc.raw}
			_, _, _, badErr := OpenAnyStreamFrom(ctx, srcBad, id, tc.name)
			if !errors.Is(badErr, tc.wantErr) || !srcBad.closed {
				t.Fatalf("OpenAnyStreamFrom(%s) = %v (closed=%v), want %v with closed=true", tc.name, badErr, srcBad.closed, tc.wantErr)
			}
		})
	}
}
