package loose

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
)

func TestFramingRejectionsAndVerifyLooseStream(t *testing.T) {
	ctx := context.Background()
	payload := []byte("verify loose payload")
	id, _ := object.HashObject(ctx, object.SHA1, object.KindBlob, int64(len(payload)), bytes.NewReader(payload))
	otherID, _ := object.HashObject(ctx, object.SHA1, object.KindBlob, 5, strings.NewReader("other"))

	encoded, _ := EncodeBytes(object.KindBlob, payload)

	var rep object.VerifyReport
	if err := VerifyLooseStream(ctx, object.SHA1, bytes.NewReader(encoded), "good", id, &rep); err != nil || !rep.OK() || len(rep.Findings) != 0 {
		t.Fatalf("VerifyLooseStream(good) = (%+v, %v)", rep, err)
	}

	// Identity mismatch.
	var mismatchRep object.VerifyReport
	if err := VerifyLooseStream(ctx, object.SHA1, bytes.NewReader(encoded), "good", otherID, &mismatchRep); err != nil || mismatchRep.OK() || mismatchRep.Findings[0].Check != "loose-identity" || mismatchRep.Findings[0].Status != object.StatusDamaged {
		t.Fatalf("mismatchRep = (%+v, %v)", mismatchRep, err)
	}

	// Preset dictionary (FDICT: CMF=0x78, FLG=0xbb with FDICT bit 0x20 and FCHECK valid) rejected.
	dictStream := []byte{0x78, 0xbb, 0x00, 0x00, 0x00, 0x01}
	if _, _, err := ReadHeaderFrom(bytes.NewReader(dictStream), id, "dict"); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ReadHeaderFrom(FDICT) = %v, want ErrCorrupt", err)
	}
	var dictRep object.VerifyReport
	if err := VerifyLooseStream(ctx, object.SHA1, bytes.NewReader(dictStream), "dict", id, &dictRep); err != nil || dictRep.OK() || dictRep.Findings[0].Check != "loose-zlib-header" {
		t.Fatalf("dictRep = (%+v, %v)", dictRep, err)
	}

	// Non-canonical zero-padded size rejected.
	padBytes, _ := zlibstream.Deflate([]byte("blob 04\x00test"), zlibstream.DefaultCompression)
	if _, _, err := ReadHeaderFrom(bytes.NewReader(padBytes), id, "pad"); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ReadHeaderFrom(04) = %v, want ErrCorrupt", err)
	}

	// Trailing bytes rejected on stream and verify.
	withTrailing := append(bytes.Clone(encoded), 'X')
	rcTrail, err := OpenStreamFrom(ctx, io.NopCloser(bytes.NewReader(withTrailing)), id, "trail", object.KindBlob, uint64(len(payload)))
	if err != nil {
		t.Fatalf("OpenStreamFrom(trail): %v", err)
	}
	if _, err := io.ReadAll(rcTrail); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ReadAll(trail) = %v, want ErrCorrupt", err)
	}
	_ = rcTrail.Close()

	var trailRep object.VerifyReport
	if err := VerifyLooseStream(ctx, object.SHA1, bytes.NewReader(withTrailing), "trail", id, &trailRep); err != nil || trailRep.OK() || trailRep.Findings[0].Check != "loose-trailing-bytes" {
		t.Fatalf("trailRep = (%+v, %v)", trailRep, err)
	}

	// Declared size mismatch in VerifyLooseStream.
	wrongSizeBytes, _ := zlibstream.Deflate([]byte("blob 99\x00short"), zlibstream.DefaultCompression)
	var sizeRep object.VerifyReport
	if err := VerifyLooseStream(ctx, object.SHA1, bytes.NewReader(wrongSizeBytes), "size", id, &sizeRep); err != nil || sizeRep.OK() || sizeRep.Findings[0].Check != "loose-size" {
		t.Fatalf("sizeRep = (%+v, %v)", sizeRep, err)
	}

	// Cancellation check.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := VerifyLooseStream(cctx, object.SHA1, bytes.NewReader(encoded), "good", id, &rep); !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyLooseStream(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := OpenStreamFrom(cctx, io.NopCloser(bytes.NewReader(encoded)), id, "good", object.KindBlob, uint64(len(payload))); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenStreamFrom(cancelled) = %v, want context.Canceled", err)
	}
}

func TestReaderStorageFailuresCancellationAndZeroSizeEncodeStream(t *testing.T) {
	ctx := context.Background()
	payload := []byte("storage failure test payload with enough bytes to span deflate stream")
	id, err := object.HashObject(ctx, object.SHA1, object.KindBlob, int64(len(payload)), bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("HashObject: %v", err)
	}
	encoded, err := EncodeBytesLevel(object.KindBlob, payload, zlibstream.NoCompression)
	if err != nil {
		t.Fatalf("EncodeBytesLevel: %v", err)
	}

	diskErr := errors.New("simulated EIO")
	for _, failAt := range []int{0, 1, 2, 5, 10, len(encoded) - 2, len(encoded)} {
		r1 := &failingReaderAt{data: encoded, failPos: failAt, err: diskErr}
		if failAt <= 12 {
			_, _, hErr := ReadHeaderFrom(r1, id, "loose-loc")
			var sf *object.StorageFailureError
			if !errors.As(hErr, &sf) || !errors.Is(sf.Cause, diskErr) || sf.ID != id || sf.Location != "loose-loc" {
				t.Fatalf("ReadHeaderFrom(failAt=%d) = %v, want *StorageFailureError wrapping diskErr", failAt, hErr)
			}
		}

		r2 := &failingReaderAt{data: encoded, failPos: failAt, err: diskErr}
		rc, oErr := OpenStreamFrom(ctx, r2, id, "loose-loc", object.KindBlob, uint64(len(payload)))
		if oErr != nil {
			var sf *object.StorageFailureError
			if !errors.As(oErr, &sf) || !errors.Is(sf.Cause, diskErr) || !r2.closed {
				t.Fatalf("OpenStreamFrom(failAt=%d) = %v (closed=%v), want *StorageFailureError", failAt, oErr, r2.closed)
			}
		} else {
			_, rdErr := io.ReadAll(rc)
			_ = rc.Close()
			var sf *object.StorageFailureError
			if !errors.As(rdErr, &sf) || !errors.Is(sf.Cause, diskErr) || !r2.closed {
				t.Fatalf("OpenStreamFrom.ReadAll(failAt=%d) = %v (closed=%v), want *StorageFailureError", failAt, rdErr, r2.closed)
			}
		}

		r3 := &failingReaderAt{data: encoded, failPos: failAt, err: diskErr}
		var rep object.VerifyReport
		vErr := VerifyLooseStream(ctx, object.SHA1, r3, "loose-loc", id, &rep)
		var sf *object.StorageFailureError
		if !errors.As(vErr, &sf) || !errors.Is(sf.Cause, diskErr) || len(rep.Findings) != 0 {
			t.Fatalf("VerifyLooseStream(failAt=%d) = (%v, findings=%+v), want *StorageFailureError and 0 findings", failAt, vErr, rep.Findings)
		}
	}

	// Upfront cancellation on OpenStreamFrom closes rc without reading from it.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	unreadRC := &failingReaderAt{data: encoded, failPos: len(encoded) + 1, err: diskErr}
	if _, err := OpenStreamFrom(cctx, unreadRC, id, "loose-loc", object.KindBlob, uint64(len(payload))); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenStreamFrom(cancelled) = %v, want context.Canceled", err)
	}
	if unreadRC.reads != 0 || !unreadRC.closed {
		t.Fatalf("OpenStreamFrom(cancelled) reads=%d closed=%v, want reads=0 closed=true", unreadRC.reads, unreadRC.closed)
	}

	// EncodeStream with size == 0 reads non-nil payload to detect trailing bytes and reader errors.
	var dst bytes.Buffer
	if err := EncodeStream(ctx, &dst, object.KindBlob, 0, nil, zlibstream.DefaultCompression); err != nil {
		t.Fatalf("EncodeStream(size=0, nil) = %v, want nil", err)
	}
	dst.Reset()
	if err := EncodeStream(ctx, &dst, object.KindBlob, 0, strings.NewReader(""), zlibstream.DefaultCompression); err != nil {
		t.Fatalf("EncodeStream(size=0, empty) = %v, want nil", err)
	}
	dst.Reset()
	var lm *object.LengthMismatchError
	if err := EncodeStream(ctx, &dst, object.KindBlob, 0, strings.NewReader("extra"), zlibstream.DefaultCompression); !errors.As(err, &lm) || lm.Declared != 0 || lm.Actual != 1 {
		t.Fatalf("EncodeStream(size=0, extra) = %v, want LengthMismatchError{0,1}", err)
	}
	dst.Reset()
	if err := EncodeStream(ctx, &dst, object.KindBlob, 0, &failingReaderAt{failPos: 0, err: diskErr}, zlibstream.DefaultCompression); !errors.Is(err, diskErr) {
		t.Fatalf("EncodeStream(size=0, failingReader) = %v, want diskErr", err)
	}
	dst.Reset()
	if err := EncodeStream(ctx, &dst, object.KindBlob, 4, bogusCountReader{count: -1}, zlibstream.DefaultCompression); !errors.Is(err, object.ErrInvalidContentRead) {
		t.Fatalf("EncodeStream(negative read count) = %v, want ErrInvalidContentRead", err)
	}
	dst.Reset()
	if err := EncodeStream(ctx, &dst, object.KindBlob, 4, bogusCountReader{count: 99}, zlibstream.DefaultCompression); !errors.Is(err, object.ErrInvalidContentRead) {
		t.Fatalf("EncodeStream(oversized read count) = %v, want ErrInvalidContentRead", err)
	}
	dst.Reset()
	if err := EncodeStream(ctx, &dst, object.KindBlob, 4, bogusCountReader{count: -1, err: diskErr}, zlibstream.DefaultCompression); !errors.Is(err, diskErr) {
		t.Fatalf("EncodeStream(negative read count + diskErr) = %v, want diskErr", err)
	}

	var statusRep object.VerifyReport
	statusRep.Findings = []object.VerificationFinding{
		{Status: object.StatusChecked},
		{Status: object.StatusUnavailable},
		{Status: object.StatusConcurrentlyReplaced},
	}
	if !statusRep.OK() {
		t.Fatal("VerifyReport with non-damaged findings should report OK() == true")
	}
	statusRep.Findings = append(statusRep.Findings, object.VerificationFinding{Status: object.StatusDamaged})
	if statusRep.OK() {
		t.Fatal("VerifyReport with StatusDamaged finding should report OK() == false")
	}

	// VerifyLooseStreamWithOptions invokes OnRawCopy with exact path, offset 0, claimed ID, declared type, and payload, and propagates callback errors.
	var cbGotID object.ID
	var cbGotPath, cbGotType string
	var cbGotPayload []byte
	var optsRep object.VerifyReport
	if err := VerifyLooseStreamWithOptions(ctx, object.SHA1, bytes.NewReader(encoded), "aa/bb", id, &optsRep, object.VerifyOptions{
		OnRawCopy: func(_ context.Context, path string, offset uint64, gotID object.ID, decl []byte, raw []byte) error {
			if offset != 0 {
				t.Fatalf("offset = %d, want 0", offset)
			}
			cbGotPath = path
			cbGotID = gotID
			cbGotType = string(decl)
			cbGotPayload = bytes.Clone(raw)
			return nil
		},
	}); err != nil || !optsRep.OK() || cbGotPath != "aa/bb" || cbGotID != id || cbGotType != "blob" || !bytes.Equal(cbGotPayload, payload) {
		t.Fatalf("VerifyLooseStreamWithOptions = (err=%v, path=%q, id=%s, type=%q, payload=%q)", err, cbGotPath, cbGotID, cbGotType, cbGotPayload)
	}
	sentinelErr := errors.New("stop-on-raw-copy")
	var errRep object.VerifyReport
	if err := VerifyLooseStreamWithOptions(ctx, object.SHA1, bytes.NewReader(encoded), "aa/bb", id, &errRep, object.VerifyOptions{
		OnRawCopy: func(context.Context, string, uint64, object.ID, []byte, []byte) error { return sentinelErr },
	}); !errors.Is(err, sentinelErr) {
		t.Fatalf("VerifyLooseStreamWithOptions(cb error) = %v, want sentinelErr", err)
	}
}
