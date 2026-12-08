package object

import (
	"bytes"
	"context"
	"crypto/fips140"
	"crypto/sha1"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func referenceObjectID(format Format, kind Kind, data []byte) ID {
	var h hash.Hash
	if format == SHA1 {
		fips140.WithoutEnforcement(func() { h = sha1.New() })
	} else {
		h = sha256.New()
	}
	header := fmt.Sprintf("%s %d\x00", kind.String(), len(data))
	if format == SHA1 {
		fips140.WithoutEnforcement(func() {
			_, _ = h.Write([]byte(header))
			_, _ = h.Write(data)
		})
	} else {
		_, _ = h.Write([]byte(header))
		_, _ = h.Write(data)
	}
	var sum []byte
	if format == SHA1 {
		fips140.WithoutEnforcement(func() { sum = h.Sum(nil) })
	} else {
		sum = h.Sum(nil)
	}
	id, err := IDFromRawBytes(format, sum)
	if err != nil {
		panic(err)
	}
	return id
}

func TestHashObjectStandardVectorsAndFraming(t *testing.T) {
	ctx := context.Background()

	sha1Empty, err := HashObject(ctx, SHA1, KindBlob, 0, nil)
	if err != nil {
		t.Fatalf("HashObject(SHA1, empty) failed: %v", err)
	}
	if got, want := sha1Empty.String(), "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"; got != want {
		t.Fatalf("SHA1 empty blob = %s, want %s", got, want)
	}

	sha256Empty, err := HashObject(ctx, SHA256, KindBlob, 0, nil)
	if err != nil {
		t.Fatalf("HashObject(SHA256, empty) failed: %v", err)
	}
	if got, want := sha256Empty.String(), "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813"; got != want {
		t.Fatalf("SHA256 empty blob = %s, want %s", got, want)
	}

	panicOnRead := readerFunc(func([]byte) (int, error) {
		t.Fatal("HashObject invoked Read when length == 0")
		return 0, nil
	})
	for _, format := range []Format{SHA1, SHA256} {
		for _, kind := range []Kind{KindCommit, KindTree, KindBlob, KindTag} {
			got, err := HashObject(ctx, format, kind, 0, panicOnRead)
			if err != nil {
				t.Fatalf("HashObject(%s, %s, 0) failed: %v", format, kind, err)
			}
			want := referenceObjectID(format, kind, nil)
			if got != want {
				t.Fatalf("HashObject(%s, %s, 0) = %s, want %s", format, kind, got, want)
			}
		}
	}

	hello := []byte("hello world")
	withSuffix := append(slices.Clone(hello), []byte("-unread-trailing-bytes")...)
	for _, format := range []Format{SHA1, SHA256} {
		for _, kind := range []Kind{KindCommit, KindTree, KindBlob, KindTag} {
			r := bytes.NewReader(withSuffix)
			borrowed := &trackingReadCloser{Reader: r}
			got, err := HashObject(ctx, format, kind, int64(len(hello)), borrowed)
			if err != nil {
				t.Fatalf("HashObject(%s, %s, hello) failed: %v", format, kind, err)
			}
			want := referenceObjectID(format, kind, hello)
			if got != want {
				t.Fatalf("HashObject(%s, %s, hello) = %s, want %s", format, kind, got, want)
			}
			if r.Len() != len("-unread-trailing-bytes") {
				t.Fatalf("unread suffix length = %d, want %d", r.Len(), len("-unread-trailing-bytes"))
			}
			if borrowed.closed {
				t.Fatal("HashObject closed a borrowed io.Reader")
			}
		}
	}

	func() {
		defer func() {
			if r := recover(); r != "object: nil io.Reader with positive length is misuse" {
				t.Fatalf("HashObject(length=1, nil) panic = %v, want exact misuse message", r)
			}
		}()
		_, _ = HashObject(ctx, SHA1, KindBlob, 1, nil)
	}()
}

type trackingReadCloser struct {
	io.Reader
	closed   bool
	closeErr error
	onClose  func()
}

func (r *trackingReadCloser) Close() error {
	r.closed = true
	if r.onClose != nil {
		r.onClose()
	}
	return r.closeErr
}

func TestHashObjectAdmissionAndLengthBounds(t *testing.T) {
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	panicReader := readerFunc(func([]byte) (int, error) {
		t.Fatal("admission failure must not read from content")
		return 0, nil
	})

	for _, badFormat := range []Format{FormatUnset, Format(99)} {
		id, err := HashObject(cancelledCtx, badFormat, KindBlob, 0, panicReader)
		if id.IsSet() || !errors.Is(err, ErrInvalidID) {
			t.Fatalf("HashObject(badFormat=%d) = (%v, %v), want ErrInvalidID", badFormat, id, err)
		}
	}

	for _, badKind := range []Kind{KindInvalid, Kind(5), Kind(6), Kind(7), Kind(255)} {
		id, err := HashObject(cancelledCtx, SHA1, badKind, 0, panicReader)
		if id.IsSet() || !errors.Is(err, ErrInvalidKind) {
			t.Fatalf("HashObject(badKind=%d) = (%v, %v), want ErrInvalidKind", badKind, id, err)
		}
	}

	for _, format := range []Format{SHA1, SHA256} {
		for _, kind := range []Kind{KindCommit, KindTree, KindBlob, KindTag} {
			headerLen := int64(len(kind.String()) + 1 + 19 + 1)
			maxValidLength := (int64(1) << 61) - 1 - headerLen
			firstInvalidLength := (int64(1) << 61) - headerLen

			id, err := HashObject(cancelledCtx, format, kind, maxValidLength, panicReader)
			if id.IsSet() || !errors.Is(err, context.Canceled) {
				t.Fatalf("HashObject(%s, %s, maxValid=%d) = (%v, %v), want context.Canceled after passing admission",
					format, kind, maxValidLength, id, err)
			}

			for _, badLength := range []int64{math.MinInt64, -1, firstInvalidLength, firstInvalidLength + 1, math.MaxInt64} {
				id, err := HashObject(cancelledCtx, format, kind, badLength, panicReader)
				if id.IsSet() || !errors.Is(err, ErrLengthOutOfRange) || errors.Is(err, ErrInvalidID) {
					t.Fatalf("HashObject(%s, %s, badLength=%d) = (%v, %v), want ErrLengthOutOfRange",
						format, kind, badLength, id, err)
				}
				var rangeErr *LengthOutOfRangeError
				if !errors.As(err, &rangeErr) || rangeErr.Kind != kind || rangeErr.Length != badLength {
					t.Fatalf("LengthOutOfRangeError data = %+v, want Kind=%v Length=%d", rangeErr, kind, badLength)
				}
				wantMsg := fmt.Sprintf("object length out of range for %s: %d", kind.String(), badLength)
				if got := rangeErr.Error(); got != wantMsg {
					t.Fatalf("LengthOutOfRangeError.Error() = %q, want %q", got, wantMsg)
				}
			}
		}
	}
}

func TestHashObjectReaderOutcomesAndCancellation(t *testing.T) {
	ctx := context.Background()

	for _, format := range []Format{SHA1, SHA256} {
		for _, tc := range []struct {
			declared int64
			content  string
		}{
			{1, ""},
			{5, "abcd"},
			{100, strings.Repeat("x", 64)},
		} {
			id, err := HashObject(ctx, format, KindBlob, tc.declared, strings.NewReader(tc.content))
			if id.IsSet() || !errors.Is(err, ErrLengthMismatch) || errors.Is(err, ErrLengthOutOfRange) {
				t.Fatalf("HashObject(short %d/%d) = (%v, %v), want ErrLengthMismatch", len(tc.content), tc.declared, id, err)
			}
			var mismatchErr *LengthMismatchError
			if !errors.As(err, &mismatchErr) || mismatchErr.Declared != uint64(tc.declared) || mismatchErr.Actual != uint64(len(tc.content)) {
				t.Fatalf("LengthMismatchError = %+v, want Declared=%d Actual=%d", mismatchErr, tc.declared, len(tc.content))
			}
			wantMsg := fmt.Sprintf("object content length mismatch: declared %d, read %d", tc.declared, len(tc.content))
			if got := mismatchErr.Error(); got != wantMsg {
				t.Fatalf("LengthMismatchError.Error() = %q, want %q", got, wantMsg)
			}
		}
	}

	eofOnExactRead := 0
	exactEOFReader := readerFunc(func(p []byte) (int, error) {
		eofOnExactRead++
		return copy(p, "abc"), io.EOF
	})
	gotExact, err := HashObject(ctx, SHA1, KindBlob, 3, exactEOFReader)
	if err != nil || gotExact != referenceObjectID(SHA1, KindBlob, []byte("abc")) || eofOnExactRead != 1 {
		t.Fatalf("exact read with EOF = (%v, %v, reads=%d)", gotExact, err, eofOnExactRead)
	}

	for _, boom := range []error{
		errors.New("storage read failure"),
		fmt.Errorf("corrupt stream: %w", io.EOF),
	} {
		for _, count := range []int{-1, 0, 2, 99} {
			r := readerFunc(func(p []byte) (int, error) {
				if count > 0 && count <= len(p) {
					copy(p, "ab")
				}
				return count, boom
			})
			id, err := HashObject(ctx, SHA256, KindBlob, 4, r)
			if id.IsSet() || err != boom || errors.Is(err, ErrLengthMismatch) || errors.Is(err, ErrInvalidContentRead) {
				t.Fatalf("HashObject(count=%d, boom=%v) = (%v, %v), want exact boom", count, boom, id, err)
			}
		}
	}

	for _, count := range []int{-5, -1, 4, 100} {
		for _, readErr := range []error{nil, io.EOF} {
			r := readerFunc(func([]byte) (int, error) {
				return count, readErr
			})
			id, err := HashObject(ctx, SHA256, KindBlob, 3, r)
			if id.IsSet() || !errors.Is(err, ErrInvalidContentRead) || errors.Is(err, ErrLengthMismatch) {
				t.Fatalf("HashObject(invalid count=%d, err=%v) = (%v, %v), want ErrInvalidContentRead", count, readErr, id, err)
			}
			var invalidRead *InvalidContentReadError
			if !errors.As(err, &invalidRead) || invalidRead.Count != count || invalidRead.BufferSize != 3 {
				t.Fatalf("InvalidContentReadError = %+v, want Count=%d BufferSize=3", invalidRead, count)
			}
			wantMsg := fmt.Sprintf("invalid content read count %d for buffer of 3 bytes", count)
			if got := invalidRead.Error(); got != wantMsg {
				t.Fatalf("InvalidContentReadError.Error() = %q, want %q", got, wantMsg)
			}
		}
	}

	emptyReads := 0
	slowReader := readerFunc(func(p []byte) (int, error) {
		emptyReads++
		if emptyReads <= 1024 {
			return 0, nil
		}
		return copy(p, "z"), nil
	})
	gotSlow, err := HashObject(ctx, SHA1, KindBlob, 1, slowReader)
	if err != nil || gotSlow != referenceObjectID(SHA1, KindBlob, []byte("z")) || emptyReads != 1025 {
		t.Fatalf("HashObject with 1024 empty reads = (%v, %v, reads=%d)", gotSlow, err, emptyReads)
	}

	for _, format := range []Format{SHA1, SHA256} {
		cctx0, cancel0 := context.WithCancel(ctx)
		cancel0()
		if id, err := HashObject(cctx0, format, KindBlob, 0, nil); id.IsSet() || !errors.Is(err, context.Canceled) {
			t.Fatalf("HashObject(cancel, format=%s, len=0) = (%v, %v), want context.Canceled", format, id, err)
		}
		for _, preCancel := range []bool{true, false} {
			for _, length := range []int64{1, 2} {
				cctx, cancel := context.WithCancel(ctx)
				if preCancel {
					cancel()
				}
				reads := 0
				r := readerFunc(func(p []byte) (int, error) {
					reads++
					cancel()
					p[0] = 'a'
					return 1, nil
				})
				id, err := HashObject(cctx, format, KindBlob, length, r)
				cancel()
				if id.IsSet() || !errors.Is(err, context.Canceled) {
					t.Fatalf("HashObject(cancel, format=%s, pre=%v, len=%d) = (%v, %v), want context.Canceled",
						format, preCancel, length, id, err)
				}
				if preCancel && reads != 0 {
					t.Fatalf("pre-cancelled HashObject performed %d reads, want 0", reads)
				}
				if !preCancel && reads != 1 {
					t.Fatalf("mid-stream cancelled HashObject performed %d reads, want 1", reads)
				}
			}
		}
	}
}

//go:embed testdata/sha-mbles-1.b64
var shambles1B64 string

//go:embed testdata/sha-mbles-2.b64
var shambles2B64 string

func loadCollisionVectors(tb testing.TB) [][]byte {
	tb.Helper()
	checksums := []string{
		"3ead211681cec93d265c8ac123dd062e105408cebf82fa6e2b126f4f40bcb88c",
		"208feafe1c6a95c73f662514ac48761f25e1f3b74922521a98d9ce287f4a2197",
	}
	var vectors [][]byte
	for i, item := range []struct {
		name    string
		encoded string
	}{
		{"sha-mbles-1", shambles1B64},
		{"sha-mbles-2", shambles2B64},
	} {
		data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(item.encoded))
		if err != nil {
			tb.Fatal(err)
		}
		checksum := sha256.Sum256(data)
		if len(data) != 640 || hex.EncodeToString(checksum[:]) != checksums[i] {
			tb.Fatalf("unexpected collision vector %s: len=%d sha256=%x", item.name, len(data), checksum)
		}
		vectors = append(vectors, data)
	}
	return vectors
}

func TestSHA1CollisionDetectionAndErrorData(t *testing.T) {
	shattered1, err := base64.StdEncoding.DecodeString(
		"JVBERi0xLjMKJeLjz9MKCgoxIDAgb2JqCjw8L1dpZHRoIDIgMCBSL0hlaWdodCAzIDAgUi9UeXBlIDQgMCBSL1N1YnR5cGUgNSAwIFIvRmlsdGVyIDYgMCBSL0NvbG9yU3BhY2UgNyAwIFIvTGVuZ3RoIDggMCBSL0JpdHNQZXJDb21wb25lbnQgOD4+CnN0cmVhbQr/2P/+ACRTSEEtMSBpcyBkZWFkISEhISGFL+wJIzl1nDmxocY8TJfh//4Bc0bckWa2fhGPApq2IbJWD/nKZ8yox/hbqEx5AwwrPeIY+G2zqQkB1d9FwU8m/t+z3DjpasIv571yjw5FvOBG0jxXD+sUE5i7VS71oKgr4zH+pIA3uLXXHw4zLt+TrDUA603cDezBqGR5DHgsdiFWYN0wl5HQa9CvP5jNpLxGKbE=",
	)
	if err != nil {
		t.Fatal(err)
	}
	shattered2, err := base64.StdEncoding.DecodeString(
		"JVBERi0xLjMKJeLjz9MKCgoxIDAgb2JqCjw8L1dpZHRoIDIgMCBSL0hlaWdodCAzIDAgUi9UeXBlIDQgMCBSL1N1YnR5cGUgNSAwIFIvRmlsdGVyIDYgMCBSL0NvbG9yU3BhY2UgNyAwIFIvTGVuZ3RoIDggMCBSL0JpdHNQZXJDb21wb25lbnQgOD4+CnN0cmVhbQr/2P/+ACRTSEEtMSBpcyBkZWFkISEhISGFL+wJIzl1nDmxocY8TJfh//4Bf0bck6a2fgE7ApqqHbJWC0XKZ9aIx/hLjEx5H+ArPfYU+G2xaQkBxWtFwVMK/t+3YDjpcnIv561yjw5JBOBGwjBXD+nUE5ir4S71vJQr4zVCpIAtmLXXDyozLsN/rDUU503cDyzBqHTNDHgwWiFWZGEwl4lga9C/P5jNqARGKaE=",
	)
	if err != nil {
		t.Fatal(err)
	}
	shambles := loadCollisionVectors(t)

	for _, pair := range [][2][]byte{
		{shattered1, shattered2},
		{shambles[0], shambles[1]},
	} {
		var sum0, sum1 [20]byte
		fips140.WithoutEnforcement(func() {
			sum0 = sha1.Sum(pair[0])
			sum1 = sha1.Sum(pair[1])
		})
		if sum0 != sum1 || bytes.Equal(pair[0], pair[1]) {
			t.Fatal("fixture pair does not form a distinct SHA-1 collision")
		}
		wantSHA1ID, err := IDFromRawBytes(SHA1, sum0[:])
		if err != nil {
			t.Fatal(err)
		}

		for _, data := range pair {
			for _, fragment := range []int{1, 63, 64, 129, len(data)} {
				digest := newObjectDigest(SHA1)
				for rest := data; len(rest) > 0; {
					n := min(fragment, len(rest))
					digest.write(rest[:n])
					rest = rest[n:]
				}
				id, err := digest.result(SHA1)
				if id.IsSet() || !errors.Is(err, ErrCollisionDetected) {
					t.Fatalf("fragment=%d: digest.result = (%v, %v), want ErrCollisionDetected", fragment, id, err)
				}
				var collErr *CollisionDetectedError
				if !errors.As(err, &collErr) || collErr.SHA1 != wantSHA1ID {
					t.Fatalf("fragment=%d: CollisionDetectedError.SHA1 = %v, want standard SHA-1 %v", fragment, collErr, wantSHA1ID)
				}
				wantMsg := fmt.Sprintf("sha1 collision attack detected for digest %s", wantSHA1ID.String())
				if got := collErr.Error(); got != wantMsg {
					t.Fatalf("CollisionDetectedError.Error() = %q, want %q", got, wantMsg)
				}
			}

			framedID, err := HashObject(context.Background(), SHA1, KindBlob, int64(len(data)), bytes.NewReader(data))
			if err != nil || framedID != referenceObjectID(SHA1, KindBlob, data) {
				t.Fatalf("HashObject(SHA1, KindBlob, vector) = (%v, %v)", framedID, err)
			}
		}
	}
}

func TestHashObjectStrictFIPSRuntime(t *testing.T) {
	if os.Getenv("GITGO_HASH_FIPS_CHILD") == "1" {
		if !fips140.Enforced() {
			t.Fatal("strict FIPS 140 runtime was not active")
		}
		if _, err := sha1.New().Write([]byte("disallowed")); err == nil {
			t.Fatal("standard SHA-1 write unexpectedly succeeded outside WithoutEnforcement")
		}
		for _, format := range []Format{SHA1, SHA256} {
			for _, content := range []string{"", "strict-fips-blob"} {
				remaining := content
				r := readerFunc(func(p []byte) (int, error) {
					if !fips140.Enforced() {
						t.Fatal("HashObject leaked fips140.WithoutEnforcement into caller io.Reader callback")
					}
					n := copy(p, remaining)
					remaining = remaining[n:]
					return n, nil
				})
				got, err := HashObject(context.Background(), format, KindBlob, int64(len(content)), r)
				if err != nil {
					t.Fatalf("HashObject(%s) under strict FIPS failed: %v", format, err)
				}
				want := referenceObjectID(format, KindBlob, []byte(content))
				if got != want || !fips140.Enforced() || remaining != "" {
					t.Fatalf("HashObject(%s) = %v, want %v", format, got, want)
				}
			}
		}
		// Short-key NewHMAC (4-byte key < 112-bit FIPS minimum) must succeed for both SHA1 and SHA256
		// without leaking WithoutEnforcement outside Write/Sum/Reset.
		shortKey := []byte("Jefe")
		msg := []byte("what do ya want for nothing?")
		wantHMAC := map[Format]string{
			SHA1:   "effcdf6ae5eb2fa2d27416d5f184df9c259a7c79",
			SHA256: "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843",
		}
		for _, format := range []Format{SHA1, SHA256} {
			h, err := NewHMAC(format, shortKey)
			if err != nil {
				t.Fatalf("NewHMAC(%s, shortKey) under strict FIPS failed: %v", format, err)
			}
			_, _ = h.Write(msg)
			got := hex.EncodeToString(h.Sum(nil))
			if got != wantHMAC[format] || !fips140.Enforced() {
				t.Fatalf("NewHMAC(%s) = %s (enforced=%v), want %s", format, got, fips140.Enforced(), wantHMAC[format])
			}
			h.Reset()
			_, _ = h.Write(msg)
			if got2 := hex.EncodeToString(h.Sum(nil)); got2 != wantHMAC[format] || !fips140.Enforced() {
				t.Fatalf("NewHMAC(%s) after Reset = %s (enforced=%v), want %s", format, got2, fips140.Enforced(), wantHMAC[format])
			}
		}
		return
	}

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestHashObjectStrictFIPSRuntime$", "-test.v")
	cmd.Env = append(os.Environ(), "GITGO_HASH_FIPS_CHILD=1", "GODEBUG="+os.Getenv("GODEBUG")+",fips140=only")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("strict FIPS child failed: %v\n%s", err, output)
	}
}

type stubContent struct {
	sizeCalls  int
	openCalls  int
	closeCalls int
	size       uint64
	sizeErr    error
	openErr    error
	data       []byte
	closeErr   error
}

func (c *stubContent) Size(_ context.Context) (uint64, error) {
	c.sizeCalls++
	if c.sizeErr != nil {
		return 0, c.sizeErr
	}
	return c.size, nil
}

func (c *stubContent) Open(_ context.Context) (io.ReadCloser, error) {
	c.openCalls++
	if c.openErr != nil {
		return nil, c.openErr
	}
	return &trackingReadCloser{
		Reader:   bytes.NewReader(c.data),
		closeErr: c.closeErr,
		onClose:  func() { c.closeCalls++ },
	}, nil
}

func TestContentAndComputeID(t *testing.T) {
	ctx := context.Background()

	raw := []byte("immutable-payload")
	bc := NewBytesContent(raw)
	raw[0] = 'X'

	sz, err := bc.Size(ctx)
	if err != nil || sz != uint64(len("immutable-payload")) {
		t.Fatalf("NewBytesContent.Size() = (%d, %v)", sz, err)
	}

	for range 2 {
		rc, err := bc.Open(ctx)
		if err != nil {
			t.Fatalf("NewBytesContent.Open() failed: %v", err)
		}
		var collected []byte
		var chunk [5]byte
		for {
			n, rerr := rc.Read(chunk[:])
			collected = append(collected, chunk[:n]...)
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				t.Fatalf("rc.Read(chunk) failed: %v", rerr)
			}
		}
		if string(collected) != "immutable-payload" {
			t.Fatalf("chunked Read(NewBytesContent) = %q, want %q", collected, "immutable-payload")
		}
		if err := rc.Close(); err != nil {
			t.Fatalf("rc.Close() failed: %v", err)
		}
	}

	partialRC, err := bc.Open(ctx)
	if err != nil {
		t.Fatalf("NewBytesContent.Open() for partial read failed: %v", err)
	}
	var head [4]byte
	if n, err := partialRC.Read(head[:]); n != 4 || err != nil || string(head[:]) != "immu" {
		t.Fatalf("partialRC.Read(head) = (%d, %v, %q)", n, err, head[:n])
	}
	if err := partialRC.Close(); err != nil {
		t.Fatalf("partialRC.Close() #1 failed: %v", err)
	}
	if err := partialRC.Close(); err != nil {
		t.Fatalf("partialRC.Close() #2 failed: %v", err)
	}
	if n, err := partialRC.Read(head[:]); n != 0 || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("Read after Close = (%d, %v), want (0, fs.ErrClosed)", n, err)
	}

	sc := NewStringContent("hello")
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if sz, err := sc.Size(cancelledCtx); sz != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("NewStringContent.Size(cancelled) = (%d, %v), want (0, context.Canceled)", sz, err)
	}
	if rc, err := sc.Open(cancelledCtx); rc != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("NewStringContent.Open(cancelled) = (%v, %v), want (nil, context.Canceled)", rc, err)
	}
	readCtx, readCancel := context.WithCancel(ctx)
	rc, err := sc.Open(readCtx)
	if err != nil {
		t.Fatal(err)
	}
	readCancel()
	var buf [4]byte
	if n, err := rc.Read(buf[:]); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("NewStringContent stream Read(cancelled) = (%d, %v), want context.Canceled", n, err)
	}
	_ = rc.Close()

	// ComputeID admission and nil Content misuse panic.
	if _, err := ComputeID(ctx, FormatUnset, KindBlob, sc); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("ComputeID(FormatUnset) = %v, want ErrInvalidID", err)
	}
	for _, badKind := range []Kind{KindInvalid, Kind(99)} {
		if _, err := ComputeID(ctx, SHA1, badKind, sc); !errors.Is(err, ErrInvalidKind) {
			t.Fatalf("ComputeID(badKind=%d) = %v, want ErrInvalidKind", badKind, err)
		}
	}
	func() {
		defer func() {
			if r := recover(); r != "object: nil Content is misuse" {
				t.Fatalf("ComputeID(nil Content) panic = %v, want exact misuse message", r)
			}
		}()
		_, _ = ComputeID(ctx, SHA1, KindBlob, nil)
	}()

	wantBlobID := referenceObjectID(SHA256, KindBlob, []byte("hello"))
	gotID1, err := ComputeID(ctx, SHA256, KindBlob, sc)
	if err != nil || gotID1 != wantBlobID {
		t.Fatalf("ComputeID(SHA256, KindBlob, sc) = (%v, %v), want %v", gotID1, err, wantBlobID)
	}

	oversizedStub := &stubContent{size: math.MaxUint64, data: []byte("x")}
	if _, err := ComputeID(ctx, SHA1, KindBlob, oversizedStub); !errors.Is(err, ErrLengthOutOfRange) || oversizedStub.openCalls != 0 {
		t.Fatalf("ComputeID(MaxUint64) = %v (openCalls=%d), want ErrLengthOutOfRange with 0 opens", err, oversizedStub.openCalls)
	}

	sizeErrBoom := errors.New("size failure")
	if _, err := ComputeID(ctx, SHA1, KindBlob, &stubContent{sizeErr: sizeErrBoom}); !errors.Is(err, sizeErrBoom) {
		t.Fatalf("ComputeID(sizeErr) = %v, want sizeErrBoom", err)
	}
	openErrBoom := errors.New("open failure")
	if _, err := ComputeID(ctx, SHA1, KindBlob, &stubContent{size: 1, openErr: openErrBoom}); !errors.Is(err, openErrBoom) {
		t.Fatalf("ComputeID(openErr) = %v, want openErrBoom", err)
	}
	closeErrBoom := errors.New("close failure")
	closeErrStub := &stubContent{size: 1, data: []byte("a"), closeErr: closeErrBoom}
	if _, err := ComputeID(ctx, SHA1, KindBlob, closeErrStub); !errors.Is(err, closeErrBoom) || closeErrStub.closeCalls != 1 {
		t.Fatalf("ComputeID(closeErr) = %v (closeCalls=%d), want closeErrBoom with 1 close", err, closeErrStub.closeCalls)
	}
	shortWithCloseErr := &stubContent{size: 5, data: []byte("a"), closeErr: closeErrBoom}
	joinedErr := func() error {
		_, err := ComputeID(ctx, SHA1, KindBlob, shortWithCloseErr)
		return err
	}()
	if !errors.Is(joinedErr, ErrLengthMismatch) || !errors.Is(joinedErr, closeErrBoom) || shortWithCloseErr.closeCalls != 1 {
		t.Fatalf("ComputeID(short + closeErr) = %v (closeCalls=%d), want both ErrLengthMismatch and closeErrBoom with 1 close",
			joinedErr, shortWithCloseErr.closeCalls)
	}
}

func TestHashObjectFragmentationProperties(t *testing.T) {
	ctx := context.Background()
	kinds := []Kind{KindCommit, KindTree, KindBlob, KindTag}
	formats := []Format{SHA1, SHA256}

	state := uint64(0x7368613164635f33)
	nextUint64 := func() uint64 {
		state += 0x9e3779b97f4a7c15
		z := state
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		return z ^ (z >> 31)
	}

	for i := 0; i < 128; i++ {
		dataLen := int(nextUint64() % 513)
		data := make([]byte, dataLen)
		for j := range data {
			data[j] = byte(nextUint64())
		}
		fragment := int(nextUint64()%128) + 1
		kind := kinds[i%len(kinds)]
		for _, format := range formats {
			want := referenceObjectID(format, kind, data)
			remaining := append(slices.Clone(data), []byte("unread-tail")...)
			r := readerFunc(func(p []byte) (int, error) {
				if len(remaining) == 0 {
					return 0, io.EOF
				}
				n := min(len(p), len(remaining), fragment)
				copy(p, remaining[:n])
				remaining = remaining[n:]
				return n, nil
			})
			got, err := HashObject(ctx, format, kind, int64(len(data)), r)
			if err != nil || got != want || string(remaining) != "unread-tail" {
				t.Fatalf("iter %d (%s, %s, len=%d, frag=%d): got=(%v, %v), want=%v, tail=%q",
					i, format, kind, len(data), fragment, got, err, want, remaining)
			}
		}
	}
}

func FuzzHashObjectFraming(f *testing.F) {
	f.Add([]byte{}, uint8(0), uint8(0))
	f.Add([]byte("content"), uint8(2), uint8(3))
	f.Add(bytes.Repeat([]byte{0xff}, 65), uint8(63), uint8(1))

	f.Fuzz(func(t *testing.T, data []byte, fragment uint8, choice uint8) {
		ctx := context.Background()
		kinds := []Kind{KindCommit, KindTree, KindBlob, KindTag}
		kind := kinds[int(choice)%len(kinds)]
		for _, format := range []Format{SHA1, SHA256} {
			input := append(slices.Clone(data), []byte("suffix")...)
			reader := bytes.NewReader(input)
			fragSize := int(fragment) + 1
			fragmented := readerFunc(func(p []byte) (int, error) {
				return reader.Read(p[:min(len(p), fragSize)])
			})
			id, err := HashObject(ctx, format, kind, int64(len(data)), fragmented)
			var collision *CollisionDetectedError
			if err != nil && !errors.As(err, &collision) {
				t.Fatalf("unexpected error: %v", err)
			}
			if err != nil && format != SHA1 {
				t.Fatalf("collision error reported under %s", format)
			}
			if err == nil && id != referenceObjectID(format, kind, data) {
				t.Fatalf("digest mismatch for %s %s (len=%d)", format, kind, len(data))
			}
			if reader.Len() != len("suffix") || (err != nil && id.IsSet()) {
				t.Fatalf("unread suffix len=%d (want %d) or failed id set=%v", reader.Len(), len("suffix"), id)
			}
		}
	})
}

func TestFormatObjectHeader(t *testing.T) {
	for _, invalidKind := range []Kind{0, 5, Kind(255)} {
		hdr, err := FormatObjectHeader(invalidKind, 0)
		if hdr != nil || !errors.Is(err, ErrInvalidKind) {
			t.Fatalf("FormatObjectHeader(%d, 0) = (%q, %v), want (nil, ErrInvalidKind)", invalidKind, hdr, err)
		}
		// InvalidKind takes precedence over out-of-range size.
		hdr, err = FormatObjectHeader(invalidKind, math.MaxUint64)
		if hdr != nil || !errors.Is(err, ErrInvalidKind) {
			t.Fatalf("FormatObjectHeader(%d, MaxUint64) = (%q, %v), want (nil, ErrInvalidKind)", invalidKind, hdr, err)
		}
	}

	for _, kind := range []Kind{KindCommit, KindTree, KindBlob, KindTag} {
		hdr0, err := FormatObjectHeader(kind, 0)
		if err != nil {
			t.Fatalf("FormatObjectHeader(%s, 0) failed: %v", kind, err)
		}
		if want := fmt.Sprintf("%s 0\x00", kind); !bytes.Equal(hdr0, []byte(want)) {
			t.Fatalf("FormatObjectHeader(%s, 0) = %q, want %q", kind, hdr0, want)
		}

		// At the 1<<61 ceiling, size has 19 decimal digits; total header length is len(kind) + 1 + 19 + 1.
		headerLen := uint64(len(kind.String()) + 1 + 19 + 1)
		maxValid := maxMessageBytes - headerLen
		hdrMax, err := FormatObjectHeader(kind, maxValid)
		if err != nil {
			t.Fatalf("FormatObjectHeader(%s, maxValid=%d) failed: %v", kind, maxValid, err)
		}
		if want := fmt.Sprintf("%s %d\x00", kind, maxValid); !bytes.Equal(hdrMax, []byte(want)) {
			t.Fatalf("FormatObjectHeader(%s, maxValid) = %q, want %q", kind, hdrMax, want)
		}
		if uint64(len(hdrMax))+maxValid != maxMessageBytes {
			t.Fatalf("total message length = %d, want %d", uint64(len(hdrMax))+maxValid, maxMessageBytes)
		}

		for _, bad := range []struct {
			size       uint64
			wantSigned int64
		}{
			{maxValid + 1, int64(maxValid + 1)},
			{1 << 61, 1 << 61},
			{uint64(math.MaxInt64), math.MaxInt64},
			{uint64(math.MaxInt64) + 1, math.MaxInt64},
			{math.MaxUint64, math.MaxInt64},
		} {
			got, err := FormatObjectHeader(kind, bad.size)
			var rangeErr *LengthOutOfRangeError
			if got != nil || !errors.Is(err, ErrLengthOutOfRange) || !errors.As(err, &rangeErr) {
				t.Fatalf("FormatObjectHeader(%s, %d) = (%q, %v), want *LengthOutOfRangeError", kind, bad.size, got, err)
			}
			if rangeErr.Kind != kind || rangeErr.Length != bad.wantSigned {
				t.Fatalf("FormatObjectHeader(%s, %d) rangeErr = %+v, want Kind=%s Length=%d",
					kind, bad.size, rangeErr, kind, bad.wantSigned)
			}
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		kind := rapid.SampledFrom([]Kind{KindCommit, KindTree, KindBlob, KindTag}).Draw(rt, "kind")
		size := rapid.Uint64Max(1<<60).Draw(rt, "size")
		hdr, err := FormatObjectHeader(kind, size)
		if err != nil {
			rt.Fatalf("FormatObjectHeader(%s, %d) unexpected error: %v", kind, size, err)
		}
		want := fmt.Sprintf("%s %d\x00", kind, size)
		if !bytes.Equal(hdr, []byte(want)) {
			rt.Fatalf("FormatObjectHeader(%s, %d) = %q, want %q", kind, size, hdr, want)
		}
	})
}

func TestNewHMAC(t *testing.T) {
	t.Parallel()

	// RFC 2202 / RFC 4231 test case 2: key = "Jefe", data = "what do ya want for nothing?"
	key := []byte("Jefe")
	msg := []byte("what do ya want for nothing?")
	cases := []struct {
		format Format
		want   string
	}{
		{SHA1, "effcdf6ae5eb2fa2d27416d5f184df9c259a7c79"},
		{SHA256, "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843"},
	}
	for _, tc := range cases {
		h, err := NewHMAC(tc.format, key)
		if err != nil {
			t.Fatalf("NewHMAC(%s): %v", tc.format, err)
		}
		_, _ = h.Write(msg)
		if got := hex.EncodeToString(h.Sum(nil)); got != tc.want {
			t.Fatalf("NewHMAC(%s) = %s, want %s", tc.format, got, tc.want)
		}
	}

	if _, err := NewHMAC(FormatUnset, key); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("NewHMAC(FormatUnset) err = %v, want ErrInvalidID", err)
	}
}
