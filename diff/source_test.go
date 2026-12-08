package diff_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestGitBinaryClassifierAndThresholds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-classify",
		"REQ-line-diff-threshold",
	)
	ctx := context.Background()

	if diff.BinaryAuto != 0 || diff.BinaryText != -1 || diff.BinaryBinary != 1 {
		t.Fatalf("unexpected BinaryMode constants: auto=%d text=%d bin=%d",
			diff.BinaryAuto, diff.BinaryText, diff.BinaryBinary)
	}

	def := diff.GitBinaryClassifier(diff.DefaultBinarySizeThreshold)

	text8000 := bytes.Repeat([]byte("a"), diff.BinaryPrefixScanLen)
	isBin, err := def.IsBinary(ctx, uint64(len(text8000)), text8000)
	if err != nil || isBin {
		t.Fatalf("expected 8000 ASCII bytes to be text, got isBin=%v err=%v", isBin, err)
	}

	withNulAt7999 := bytes.Clone(text8000)
	withNulAt7999[7999] = 0
	isBin, err = def.IsBinary(ctx, uint64(len(withNulAt7999)), withNulAt7999)
	if err != nil || !isBin {
		t.Fatalf("expected NUL at index 7999 to be binary, got isBin=%v err=%v", isBin, err)
	}

	withNulAt8000 := append(bytes.Clone(text8000), 0)
	isBin, err = def.IsBinary(ctx, uint64(len(withNulAt8000)), withNulAt8000)
	if err != nil || isBin {
		t.Fatalf("expected NUL at index 8000 (beyond first 8000 bytes) to be text, got isBin=%v err=%v", isBin, err)
	}

	zeroClassifier := diff.GitBinaryClassifier(0)
	isBin, err = zeroClassifier.IsBinary(ctx, 0, nil)
	if err != nil || isBin {
		t.Fatalf("threshold 0 on empty content: got isBin=%v err=%v, want false", isBin, err)
	}
	isBin, err = zeroClassifier.IsBinary(ctx, 1, []byte("a"))
	if err != nil || !isBin {
		t.Fatalf("threshold 0 on 1-byte content: got isBin=%v err=%v, want true", isBin, err)
	}

	c10 := diff.GitBinaryClassifier(10)
	isBin, err = c10.IsBinary(ctx, 10, []byte("0123456789"))
	if err != nil || isBin {
		t.Fatalf("size == threshold without NUL: got isBin=%v err=%v, want false", isBin, err)
	}
	isBin, err = c10.IsBinary(ctx, 10, []byte("01234\x006789"))
	if err != nil || !isBin {
		t.Fatalf("size == threshold with NUL: got isBin=%v err=%v, want true", isBin, err)
	}
	isBin, err = c10.IsBinary(ctx, 11, []byte("0123456789a"))
	if err != nil || !isBin {
		t.Fatalf("size > threshold without NUL: got isBin=%v err=%v, want true", isBin, err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := def.IsBinary(canceledCtx, 0, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	custom := diff.BinaryClassifierFunc(func(_ context.Context, size uint64, _ []byte) (bool, error) {
		return size == 42, nil
	})
	if ok, err := custom.IsBinary(ctx, 42, nil); err != nil || !ok {
		t.Fatalf("BinaryClassifierFunc = (%v, %v), want (true, nil)", ok, err)
	}
}

func TestContentSourceAndConverters(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rename-detect-content",
		"REQ-tree-compare-size-first",
		"REQ-tree-compare-expected-type",
		"REQ-tree-compare-read-failure",
	)
	ctx := context.Background()

	var emptyFuncSrc diff.FuncContentSource
	if _, err := emptyFuncSrc.Size(ctx, diff.Side{}); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("empty FuncContentSource.Size = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := emptyFuncSrc.Read(ctx, diff.Side{}); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("empty FuncContentSource.Read = %v, want ErrCapabilityUnavailable", err)
	}

	var sizer diff.SideSizer = diff.FuncContentSource{
		SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) { return 5, nil },
	}
	var reader diff.SideReader = diff.FuncContentSource{
		ReadFunc: func(_ context.Context, _ diff.Side) ([]byte, error) { return []byte("hello"), nil },
	}
	if sz, err := sizer.Size(ctx, diff.Side{}); err != nil || sz != 5 {
		t.Fatalf("SideSizer.Size = (%d, %v)", sz, err)
	}
	if data, err := reader.Read(ctx, diff.Side{}); err != nil || string(data) != "hello" {
		t.Fatalf("SideReader.Read = (%q, %v)", data, err)
	}

	entry, blob := makeBlobEntry("a.txt", object.ModeRegular, []byte("payload\n"))
	entrySide := diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: blob.ID(), Entry: entry}
	entrySrc := diff.EntryContentSource()
	if sz, err := entrySrc.Size(ctx, entrySide); err != nil || sz != 8 {
		t.Fatalf("EntryContentSource.Size = (%d, %v)", sz, err)
	}
	if blob.openCalls.Load() != 0 {
		t.Fatalf("Size must not open blob stream, got %d open calls", blob.openCalls.Load())
	}
	if data, err := entrySrc.Read(ctx, entrySide); err != nil || string(data) != "payload\n" {
		t.Fatalf("EntryContentSource.Read = (%q, %v)", data, err)
	}
	if blob.closeCalls.Load() != 1 {
		t.Fatalf("Read must close blob stream, got %d close calls", blob.closeCalls.Load())
	}
	if _, err := entrySrc.Size(ctx, diff.Side{Present: true, Path: "missing.txt", ID: blob.ID()}); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("EntryContentSource without Entry = %v, want ErrCapabilityUnavailable", err)
	}

	treeObj := newTestTree(object.SHA1)
	wrongSize := uint64(99)
	badSizeBlob := newTestBlob(object.SHA1, []byte("short"))
	badSizeBlob.declaredSize = &wrongSize
	errStreamBlob := newTestBlob(object.SHA1, []byte("stream-err"))
	errStreamBlob.readErr = io.ErrUnexpectedEOF

	objReader := newTestObjectReader(object.SHA1, blob, treeObj, badSizeBlob, errStreamBlob)
	readerSrc := diff.ReaderContentSource(objReader)
	if data, err := readerSrc.Read(ctx, diff.Side{Present: true, Path: "a.txt", ID: blob.ID()}); err != nil || string(data) != "payload\n" {
		t.Fatalf("ReaderContentSource.Read = (%q, %v)", data, err)
	}
	if _, err := readerSrc.Size(ctx, diff.Side{Present: true, Path: "dir", ID: treeObj.ID()}); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("ReaderContentSource non-blob = %v, want ErrUnexpectedObjectType", err)
	}
	if _, err := readerSrc.Read(ctx, diff.Side{Present: true, Path: "corrupt.txt", ID: badSizeBlob.ID()}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ReaderContentSource declared size mismatch = %v, want ErrCorrupt", err)
	}
	if badSizeBlob.closeCalls.Load() != 1 {
		t.Fatalf("expected corrupt blob stream closed once, got %d", badSizeBlob.closeCalls.Load())
	}
	if _, err := readerSrc.Read(ctx, diff.Side{Present: true, Path: "eof.txt", ID: errStreamBlob.ID()}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("ReaderContentSource stream error = %v, want ErrUnexpectedEOF", err)
	}
	if errStreamBlob.closeCalls.Load() != 1 {
		t.Fatalf("expected failing blob stream closed once, got %d", errStreamBlob.closeCalls.Load())
	}

	inConv := diff.InboundConverterFunc(func(_ context.Context, _ string, content []byte) ([]byte, bool, error) {
		out := bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
		return out, !bytes.Equal(out, content), nil
	})
	converted, changed, err := inConv.ConvertToGit(ctx, "file.txt", []byte("a\r\nb\r\n"))
	if err != nil || !changed || string(converted) != "a\nb\n" {
		t.Fatalf("InboundConverterFunc = (%q, %v, %v)", converted, changed, err)
	}

	// SideOpener, ContentSourceUnwrapper, UnwrapContentSourceAs, and WithSideDirection / SideDirection.
	for _, fn := range []func(){
		func() { _ = diff.WithSideDirection(nil, true) }, //nolint:staticcheck // intentional nil-context test
		func() { _, _ = diff.SideDirection(nil) },        //nolint:staticcheck // intentional nil-context test
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected nil-context panic")
				}
			}()
			fn()
		}()
	}

	if dirVal, ok := diff.SideDirection(ctx); ok || dirVal {
		t.Fatalf("SideDirection(plain ctx) = (%v, %v), want (false, false)", dirVal, ok)
	}
	if dirVal, ok := diff.SideDirection(diff.WithSideDirection(ctx, true)); !ok || !dirVal {
		t.Fatalf("SideDirection(isNew=true) = (%v, %v), want (true, true)", dirVal, ok)
	}
	if dirVal, ok := diff.SideDirection(diff.WithSideDirection(ctx, false)); !ok || dirVal {
		t.Fatalf("SideDirection(isNew=false) = (%v, %v), want (false, true)", dirVal, ok)
	}

	opener, ok := diff.UnwrapContentSourceAs[diff.SideOpener](readerSrc)
	if !ok {
		t.Fatal("expected ReaderContentSource to implement SideOpener")
	}
	rc, openSz, err := opener.Open(ctx, diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: blob.ID()})
	if err != nil || openSz != 8 {
		t.Fatalf("opener.Open(blob) = (sz=%d, err=%v), want (8, nil)", openSz, err)
	}
	streamed, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(streamed) != "payload\n" {
		t.Fatalf("opener stream = (%q, %v), want (\"payload\\n\", nil)", streamed, err)
	}
	if _, _, err := opener.Open(ctx, diff.Side{Present: true, Path: "dir", Mode: object.ModeRegular, ID: treeObj.ID()}); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("opener.Open(non-blob) = %v, want ErrUnexpectedObjectType", err)
	}

	if fmter, ok := diff.UnwrapContentSourceAs[object.Formatter](readerSrc); !ok || fmter.Format() != object.SHA1 {
		t.Fatalf("UnwrapContentSourceAs[object.Formatter](readerSrc) = (%v, %v), want SHA1", fmter, ok)
	}
	if _, ok := diff.UnwrapContentSourceAs[diff.SideOpener](nil); ok {
		t.Fatal("expected UnwrapContentSourceAs(nil) == false")
	}
}

func TestBinaryClassifierProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-classify",
		"REQ-line-diff-threshold",
	)
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		threshold := rapid.Int64Range(-10, 64).Draw(rt, "threshold")
		data := rapid.SliceOfN(rapid.Byte(), 0, 128).Draw(rt, "data")
		size := uint64(len(data))

		got, err := diff.GitBinaryClassifier(threshold).IsBinary(ctx, size, data)
		if err != nil {
			rt.Fatalf("IsBinary failed: %v", err)
		}
		effThresh := uint64(0)
		if threshold > 0 {
			effThresh = uint64(threshold)
		}
		scan := data
		if len(scan) > diff.BinaryPrefixScanLen {
			scan = scan[:diff.BinaryPrefixScanLen]
		}
		want := size > effThresh || bytes.IndexByte(scan, 0) >= 0
		if got != want {
			rt.Fatalf("IsBinary(thresh=%d, size=%d) = %v, want %v", threshold, size, got, want)
		}
	})
}

type stubAbsentIDBlob struct {
	data     []byte
	closeErr error
}

func (b stubAbsentIDBlob) Format() object.Format                { return object.SHA1 }
func (b stubAbsentIDBlob) Kind() object.Kind                    { return object.KindBlob }
func (b stubAbsentIDBlob) ID() object.ID                        { return object.ID{} }
func (b stubAbsentIDBlob) Size(context.Context) (uint64, error) { return uint64(len(b.data)), nil }
func (b stubAbsentIDBlob) Open(context.Context) (io.ReadCloser, error) {
	return stubCloseRC{r: bytes.NewReader(b.data), closeErr: b.closeErr}, nil
}

type stubCloseRC struct {
	r        io.Reader
	closeErr error
}

func (r stubCloseRC) Read(p []byte) (int, error) { return r.r.Read(p) }
func (r stubCloseRC) Close() error               { return r.closeErr }

func TestReadBlobStreamWithID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fallbackID := computeObjectID(object.SHA1, object.KindBlob, []byte("abc"))

	defer func() {
		if recover() == nil {
			t.Fatal("expected nil context panic in ReadBlobStreamWithID")
		}
	}()

	if _, err := diff.ReadBlobStreamWithID(ctx, nil, fallbackID, 0); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ReadBlobStreamWithID(nil blob) = %v, want ErrCapabilityUnavailable", err)
	}

	got, err := diff.ReadBlobStreamWithID(ctx, stubAbsentIDBlob{data: []byte("abc")}, fallbackID, 3)
	if err != nil || string(got) != "abc" {
		t.Fatalf("ReadBlobStreamWithID(valid) = (%q, %v)", got, err)
	}

	// Declared-size mismatch reports CorruptError carrying fallbackID when blob.ID() is absent.
	_, err = diff.ReadBlobStreamWithID(ctx, stubAbsentIDBlob{data: []byte("abc")}, fallbackID, 5)
	var ce *object.CorruptError
	if !errors.As(err, &ce) || ce.ID != fallbackID {
		t.Fatalf("ReadBlobStreamWithID(size mismatch) = %v, want CorruptError with ID=%s", err, fallbackID)
	}

	// Close() error after EOF attaches fallbackID.
	_, err = diff.ReadBlobStreamWithID(ctx, stubAbsentIDBlob{
		data:     []byte("abc"),
		closeErr: &object.CorruptError{Detail: "bad close"},
	}, fallbackID, 3)
	if !errors.As(err, &ce) || ce.ID != fallbackID {
		t.Fatalf("ReadBlobStreamWithID(closeErr) = %v, want CorruptError with ID=%s", err, fallbackID)
	}

	_, _ = diff.ReadBlobStreamWithID(nil, stubAbsentIDBlob{}, fallbackID, 0) //nolint:staticcheck // testing nil context guard
}
