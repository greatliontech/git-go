package object_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

type mockVerifyFullSource struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func (m *mockVerifyFullSource) Format() object.Format { return m.format }
func (m *mockVerifyFullSource) Has(_ context.Context, id object.ID) (bool, error) {
	_, ok := m.objs[id]
	return ok, nil
}
func (m *mockVerifyFullSource) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := m.objs[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

type fixedSizeTestContent struct {
	size uint64
}

func (f *fixedSizeTestContent) Size(context.Context) (uint64, error) { return f.size, nil }
func (f *fixedSizeTestContent) Open(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(nil)), nil
}

type errContent struct {
	size    uint64
	sizeErr error
	openErr error
	reader  func() io.ReadCloser
}

func (e *errContent) Size(context.Context) (uint64, error) { return e.size, e.sizeErr }
func (e *errContent) Open(context.Context) (io.ReadCloser, error) {
	if e.openErr != nil {
		return nil, e.openErr
	}
	return e.reader(), nil
}

type invalidCountReader struct{}

func (invalidCountReader) Read([]byte) (int, error) { return -1, nil }
func (invalidCountReader) Close() error             { return nil }

func TestVerifyingReaderUnwrapAndCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("alpha")))
	if err != nil {
		t.Fatal(err)
	}
	src := &mockVerifyFullSource{
		format: object.SHA1,
		objs:   map[object.ID]object.Object{b1.ID(): b1},
	}

	vr := object.NewVerifyingReader(src)
	if object.UnwrapStore(vr) != src {
		t.Fatal("UnwrapStore(vr) != src")
	}
	if marker, ok := vr.(interface{ IsVerifyingReader() bool }); !ok || !marker.IsVerifyingReader() {
		t.Fatal("expected IsVerifyingReader() == true on NewVerifyingReader")
	}
	if vFmt, ok := object.UnwrapAs[object.Formatter](vr); !ok || vFmt.Format() != object.SHA1 {
		t.Fatalf("UnwrapAs[Formatter](vr) = (%v, %v), want SHA1", vFmt, ok)
	}
	if vChecker, ok := object.UnwrapAs[object.Checker](vr); !ok {
		t.Fatalf("expected UnwrapAs[Checker](vr) == true")
	} else if has, err := vChecker.Has(ctx, b1.ID()); err != nil || !has {
		t.Fatalf("vChecker.Has got (%v, %v), want (true, nil)", has, err)
	}

	minVR := object.NewVerifyingReader(minimalVerifyReader{obj: b1})
	if _, ok := object.UnwrapAs[object.Formatter](minVR); ok {
		t.Fatal("NewVerifyingReader over minimal Reader falsely advertised Formatter")
	}
	if _, ok := object.UnwrapAs[object.Checker](minVR); ok {
		t.Fatal("NewVerifyingReader over minimal Reader falsely advertised Checker")
	}
	if _, ok := object.UnwrapAs[object.PrefixResolver](minVR); ok {
		t.Fatal("NewVerifyingReader over minimal Reader falsely advertised PrefixResolver")
	}
	if _, ok := object.UnwrapAs[object.Scanner](minVR); ok {
		t.Fatal("NewVerifyingReader over minimal Reader falsely advertised Scanner")
	}
}

type minimalVerifyReader struct {
	obj object.Object
}

func (m minimalVerifyReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	if m.obj != nil && m.obj.ID() == id {
		return m.obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

type zeroNilBoundaryReader struct {
	data []byte
	pos  int
	step int
}

func (r *zeroNilBoundaryReader) Read(p []byte) (int, error) {
	r.step++
	if r.step%2 == 1 {
		return 0, nil
	}
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	p[0] = r.data[r.pos]
	r.pos++
	return 1, nil
}

func TestVerifyAdmissionAndSourceStreams(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1, err := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}

	shortStream := object.NewCheckedContentStream(ctx, id1, 10, io.NopCloser(strings.NewReader("short")))
	if _, err := io.ReadAll(shortStream); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("shortStream ReadAll = %v, want ErrCorrupt", err)
	}
	_ = shortStream.Close()

	overrunStream := object.NewCheckedContentStream(ctx, id1, 3, io.NopCloser(strings.NewReader("too-many-bytes")))
	if _, err := io.ReadAll(overrunStream); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("overrunStream ReadAll = %v, want ErrCorrupt", err)
	}
	_ = overrunStream.Close()

	badCountStream := object.NewCheckedContentStream(ctx, id1, 5, invalidCountReader{})
	if _, err := io.ReadAll(badCountStream); !errors.Is(err, object.ErrInvalidContentRead) {
		t.Fatalf("badCountStream ReadAll = %v, want ErrInvalidContentRead", err)
	}
	_ = badCountStream.Close()

	// Valid (0, nil) io.Reader returns mid-stream and at remaining == 0 must not trigger false ErrCorrupt.
	for _, payload := range [][]byte{nil, []byte("abc")} {
		zrStream := object.NewCheckedContentStream(ctx, id1, uint64(len(payload)), io.NopCloser(&zeroNilBoundaryReader{data: payload}))
		gotZR, zrErr := io.ReadAll(zrStream)
		if zrErr != nil || !bytes.Equal(gotZR, payload) {
			t.Fatalf("zeroNilBoundaryReader(%q) = (%q, %v), want (%q, nil)", payload, gotZR, zrErr, payload)
		}
		_ = zrStream.Close()
	}

	validBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("verified payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	tamperedObj, _ := object.NewLazyObject(id1, object.KindBlob, object.NewStringContent("wrong bytes"), nil)
	src := &mockVerifyFullSource{
		format: object.SHA1,
		objs: map[object.ID]object.Object{
			validBlob.ID(): validBlob,
			id1:            tamperedObj,
		},
	}
	vr := object.NewVerifyingReader(src)
	gotValid, err := vr.Object(ctx, validBlob.ID())
	if err != nil {
		t.Fatalf("vr.Object(valid) error: %v", err)
	}
	if wholeValid, err := object.ReadAll(ctx, gotValid); err != nil || string(wholeValid) != "verified payload\n" {
		t.Fatalf("ReadAll(valid) = (%q, %v), want (\"verified payload\\n\", nil)", wholeValid, err)
	}
	gotTampered, err := vr.Object(ctx, id1)
	if err != nil {
		t.Fatalf("vr.Object(tampered) error: %v", err)
	}
	if _, err := object.ReadAll(ctx, gotTampered); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ReadAll(tampered) = %v, want ErrCorrupt", err)
	}
	hugeContent := object.NewVerifyingContent(object.SHA1, object.KindBlob, id1, &fixedSizeTestContent{size: 1 << 61})
	if _, err := hugeContent.Open(ctx); !errors.Is(err, object.ErrLengthOutOfRange) {
		t.Fatalf("hugeContent.Open = %v, want ErrLengthOutOfRange", err)
	}

	for _, fn := range []func(){
		func() { _ = object.NewCheckedContentStream(nil, id1, 0, io.NopCloser(strings.NewReader(""))) },
		func() { _ = object.NewCheckedContentStream(ctx, id1, 0, nil) },
		func() { _ = object.NewVerifyingContent(object.SHA1, object.KindBlob, id1, nil) },
		func() { _ = object.NewVerifyingReader(nil) },
		func() { _, _, _ = object.VerifyObjectDigest(nil, object.SHA1, validBlob, true) },
		func() { _, _, _ = object.VerifyObjectDigest(ctx, object.SHA1, nil, true) },
		func() { _ = object.CompareObjects(nil, object.SHA1, validBlob, validBlob, true) },
		func() { _ = object.CompareObjects(ctx, object.SHA1, nil, validBlob, true) },
		func() { _ = object.CompareObjectWithReader(ctx, object.SHA1, validBlob, true, object.KindBlob, 0, nil) },
		func() {
			_ = object.ComparePayloads(nil, id1, object.KindBlob, object.KindBlob, 0, strings.NewReader(""), strings.NewReader(""))
		},
		func() {
			_ = object.ComparePayloads(ctx, id1, object.KindBlob, object.KindBlob, 0, nil, strings.NewReader(""))
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected misuse call to panic")
				}
			}()
			fn()
		}()
	}
	closedRC := object.NewCheckedContentStream(ctx, id1, 1, io.NopCloser(strings.NewReader("x")))
	_ = closedRC.Close()
	var closedBuf [1]byte
	if _, err := closedRC.Read(closedBuf[:]); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("checked stream Read after Close = %v, want fs.ErrClosed", err)
	}
}

func TestStreamingHasherVerifyDigestAndCompareHelpers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if _, err := object.NewObjectHasher(object.SHA1, object.KindInvalid, 0); !errors.Is(err, object.ErrInvalidKind) {
		t.Fatalf("NewObjectHasher(KindInvalid) = %v, want ErrInvalidKind", err)
	}
	if _, err := object.NewObjectHasher(object.SHA1, object.KindBlob, uint64(math.MaxInt64)+1); !errors.Is(err, object.ErrLengthOutOfRange) {
		t.Fatalf("NewObjectHasher(MaxInt64+1) = %v, want ErrLengthOutOfRange", err)
	}
	if _, err := object.NewObjectHasher(object.SHA1, object.KindBlob, 1<<61); !errors.Is(err, object.ErrLengthOutOfRange) {
		t.Fatalf("NewObjectHasher(1<<61) = %v, want ErrLengthOutOfRange", err)
	}

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("streaming-verify-payload\n")))
	if err != nil {
		t.Fatal(err)
	}
	present, match, err := object.VerifyObjectDigest(ctx, object.SHA1, b1, true)
	if err != nil || !present || !match {
		t.Fatalf("VerifyObjectDigest(valid) = (%v, %v, %v), want (true, true, nil)", present, match, err)
	}

	fakeID, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	mismatchObj, _ := object.NewLazyObject(fakeID, object.KindBlob, object.NewStringContent("wrong"), nil)
	present, match, err = object.VerifyObjectDigest(ctx, object.SHA1, mismatchObj, true)
	if err != nil || !present || match {
		t.Fatalf("VerifyObjectDigest(mismatch) = (%v, %v, %v), want (true, false, nil)", present, match, err)
	}

	// Non-root ErrNotFound on Size or Open returns (false, false, nil), whereas root returns MissingObjectError.
	missingOnSize, _ := object.NewLazyObject(fakeID, object.KindBlob, &errContent{sizeErr: &object.MissingObjectError{}}, nil)
	if present, match, err := object.VerifyObjectDigest(ctx, object.SHA1, missingOnSize, false); err != nil || present || match {
		t.Fatalf("VerifyObjectDigest(non-root missing Size) = (%v, %v, %v), want (false, false, nil)", present, match, err)
	}
	if _, _, err := object.VerifyObjectDigest(ctx, object.SHA1, missingOnSize, true); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("VerifyObjectDigest(root missing Size) = %v, want ErrMissing", err)
	}
	missingOnOpen, _ := object.NewLazyObject(fakeID, object.KindBlob, &errContent{size: 3, openErr: &object.MissingObjectError{}}, nil)
	if present, match, err := object.VerifyObjectDigest(ctx, object.SHA1, missingOnOpen, false); err != nil || present || match {
		t.Fatalf("VerifyObjectDigest(non-root missing Open) = (%v, %v, %v), want (false, false, nil)", present, match, err)
	}

	// CompareObjects and CompareObjectWithReader with zero-nil boundary streams.
	zrIncoming, _ := object.NewLazyObject(b1.ID(), object.KindBlob, &errContent{
		size: 25,
		reader: func() io.ReadCloser {
			return io.NopCloser(&zeroNilBoundaryReader{data: []byte("streaming-verify-payload\n")})
		},
	}, nil)
	if err := object.CompareObjectWithReader(ctx, object.SHA1, zrIncoming, true, object.KindBlob, 25, func() (io.ReadCloser, error) {
		return io.NopCloser(&zeroNilBoundaryReader{data: []byte("streaming-verify-payload\n")}), nil
	}); err != nil {
		t.Fatalf("CompareObjectWithReader(zeroNil equal) = %v, want nil", err)
	}
	if err := object.CompareObjects(ctx, object.SHA1, zrIncoming, b1, true); err != nil {
		t.Fatalf("CompareObjects(equal) = %v, want nil", err)
	}

	// Non-root ErrNotFound race in CompareObjects returns nil.
	if err := object.CompareObjects(ctx, object.SHA1, missingOnOpen, b1, false); err != nil {
		t.Fatalf("CompareObjects(non-root missing incoming) = %v, want nil", err)
	}
	if err := object.CompareObjects(ctx, object.SHA1, b1, missingOnSize, false); err != nil {
		t.Fatalf("CompareObjects(non-root missing expected) = %v, want nil", err)
	}

	// Kind, size, and payload collisions return ErrIDCollision, while identical spoofs with wrong ID return ErrCorrupt.
	spoofBytes, _ := object.NewLazyObject(b1.ID(), object.KindBlob, object.NewStringContent("different-25-byte-payload"), nil)
	if err := object.CompareObjects(ctx, object.SHA1, spoofBytes, b1, true); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("CompareObjects(byte collision) = %v, want ErrIDCollision", err)
	}
	spoofKind, _ := object.NewLazyObject(b1.ID(), object.KindTree, object.NewStringContent("streaming-verify-payload\n"), nil)
	if err := object.CompareObjects(ctx, object.SHA1, spoofKind, b1, true); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("CompareObjects(kind collision) = %v, want ErrIDCollision", err)
	}
	if err := object.CompareObjects(ctx, object.SHA1, mismatchObj, mismatchObj, true); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("CompareObjects(matching spoof with wrong digest) = %v, want ErrCorrupt", err)
	}

	// ComparePayloads: matching, (0, nil) boundary, kind mismatch, byte mismatch, short stream, and trailing bytes.
	if err := object.ComparePayloads(ctx, b1.ID(), object.KindBlob, object.KindBlob, 4,
		&zeroNilBoundaryReader{data: []byte("abcd")},
		&zeroNilBoundaryReader{data: []byte("abcd")},
	); err != nil {
		t.Fatalf("ComparePayloads(zeroNil match) = %v, want nil", err)
	}
	if err := object.ComparePayloads(ctx, b1.ID(), object.KindBlob, object.KindTree, 4, strings.NewReader("abcd"), strings.NewReader("abcd")); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("ComparePayloads(kind mismatch) = %v, want ErrIDCollision", err)
	}
	if err := object.ComparePayloads(ctx, b1.ID(), object.KindBlob, object.KindBlob, 4, strings.NewReader("abcd"), strings.NewReader("abce")); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("ComparePayloads(byte mismatch) = %v, want ErrIDCollision", err)
	}
	if err := object.ComparePayloads(ctx, b1.ID(), object.KindBlob, object.KindBlob, 4, strings.NewReader("abc"), strings.NewReader("abcd")); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("ComparePayloads(short actual) = %v, want ErrIDCollision", err)
	}
	if err := object.ComparePayloads(ctx, b1.ID(), object.KindBlob, object.KindBlob, 4, strings.NewReader("abcde"), strings.NewReader("abcd")); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("ComparePayloads(trailing actual) = %v, want ErrIDCollision", err)
	}
}

func TestStreamDigestAndCompareRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		p1 := rapid.SliceOfN(rapid.Byte(), 0, 4096).Draw(rt, "p1")
		p2 := rapid.SliceOfN(rapid.Byte(), 0, 4096).Draw(rt, "p2")

		b1, err := object.NewBlob(ctx, format, object.NewBytesContent(p1))
		if err != nil {
			rt.Fatal(err)
		}
		present, match, err := object.VerifyObjectDigest(ctx, format, b1, true)
		if err != nil || !present || !match {
			rt.Fatalf("VerifyObjectDigest(b1) = (%v, %v, %v)", present, match, err)
		}
		if err := object.CompareObjects(ctx, format, b1, b1, true); err != nil {
			rt.Fatalf("CompareObjects(b1, b1) = %v", err)
		}
		if err := object.ComparePayloads(ctx, b1.ID(), object.KindBlob, object.KindBlob, uint64(len(p1)), bytes.NewReader(p1), bytes.NewReader(p1)); err != nil {
			rt.Fatalf("ComparePayloads(p1, p1) = %v", err)
		}

		spoof, err := object.NewLazyObject(b1.ID(), object.KindBlob, object.NewBytesContent(p2), nil)
		if err != nil {
			rt.Fatal(err)
		}
		cmpErr := object.CompareObjects(ctx, format, spoof, b1, true)
		if bytes.Equal(p1, p2) {
			if cmpErr != nil {
				rt.Fatalf("CompareObjects(identical payload) = %v, want nil", cmpErr)
			}
		} else if !errors.Is(cmpErr, object.ErrIDCollision) {
			rt.Fatalf("CompareObjects(differing payload) = %v, want ErrIDCollision", cmpErr)
		}
	})
}
