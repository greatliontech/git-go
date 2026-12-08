package pack_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

type stubIndexedPackPublisherStore struct {
	*stubPackStore
	publishedPacks [][]byte
	publishedIdxs  [][]pack.IndexEntry
}

func indexEntriesForWritten(entries []pack.WrittenEntry) []pack.IndexEntry {
	out := make([]pack.IndexEntry, len(entries))
	for i, e := range entries {
		out[i] = pack.IndexEntry{
			ID:       e.ID,
			Offset:   e.Offset,
			CRC32:    e.CRC32,
			HasCRC32: true,
		}
	}
	return out
}

func (s *stubIndexedPackPublisherStore) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []pack.IndexEntry,
	packChecksum object.ID,
	_ pack.PublishOptions,
) (string, error) {
	if !packChecksum.IsSet() || !packChecksum.Format().Valid() {
		return "", &object.InvalidIDError{Format: packChecksum.Format()}
	}
	ingRes, err := pack.Ingest(ctx, s.Format(), bytes.NewReader(packBytes), pack.IngestOptions{
		Store:         s.stubPackStore,
		RecordEntries: true,
	})
	if err != nil {
		return "", err
	}
	if packChecksum != ingRes.PackChecksum || !pack.IndexEntriesMatchReceived(idxEntries, ingRes.Entries) {
		return "", &pack.InvalidError{Reason: "checksum or index mismatch"}
	}
	s.publishedPacks = append(s.publishedPacks, bytes.Clone(packBytes))
	s.publishedIdxs = append(s.publishedIdxs, slices.Clone(idxEntries))
	return "pack-validated", nil
}

func (s *stubIndexedPackPublisherStore) PublishPackStream(
	ctx context.Context,
	r io.Reader,
	idxEntries []pack.IndexEntry,
	packChecksum object.ID,
	opts pack.PublishOptions,
) (string, error) {
	packBytes, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	return s.PublishPack(ctx, packBytes, idxEntries, packChecksum, opts)
}

type persisterOnlyPackPublisher struct {
	base *stubIndexedPackPublisherStore
}

func (p persisterOnlyPackPublisher) Format() object.Format { return p.base.Format() }
func (p persisterOnlyPackPublisher) Persist(ctx context.Context, objs ...object.Object) error {
	return p.base.Persist(ctx, objs...)
}
func (p persisterOnlyPackPublisher) PublishPack(ctx context.Context, packBytes []byte, idxEntries []pack.IndexEntry, packChecksum object.ID, opts pack.PublishOptions) (string, error) {
	return p.base.PublishPack(ctx, packBytes, idxEntries, packChecksum, opts)
}
func (p persisterOnlyPackPublisher) PublishPackStream(ctx context.Context, r io.Reader, idxEntries []pack.IndexEntry, packChecksum object.ID, opts pack.PublishOptions) (string, error) {
	return p.base.PublishPackStream(ctx, r, idxEntries, packChecksum, opts)
}

func TestIndexedPackPublisherFuncAndValidatorInterception(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilPub pack.IndexedPackPublisherFunc
	if _, err := nilPub.PublishPack(ctx, nil, nil, object.ID{}, pack.DefaultPublishOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil IndexedPackPublisherFunc.PublishPack = %v, want ErrCapabilityUnavailable", err)
	}
	var nilStreamPub pack.PackStreamPublisherFunc
	if _, err := nilStreamPub.PublishPackStream(ctx, bytes.NewReader(nil), nil, object.ID{}, pack.DefaultPublishOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil PackStreamPublisherFunc.PublishPackStream = %v, want ErrCapabilityUnavailable", err)
	}

	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	called := false
	fn := pack.IndexedPackPublisherFunc(func(_ context.Context, _ []byte, _ []pack.IndexEntry, _ object.ID, _ pack.PublishOptions) (string, error) {
		called = true
		return "pack-fn", nil
	})
	if _, err := fn.PublishPack(cCtx, nil, nil, object.ID{}, pack.DefaultPublishOptions()); !errors.Is(err, context.Canceled) || called {
		t.Fatalf("cancelled PublishPack = %v (called=%v), want context.Canceled", err, called)
	}
	if name, err := fn.PublishPack(ctx, nil, nil, object.ID{}, pack.DefaultPublishOptions()); err != nil || name != "pack-fn" {
		t.Fatalf("PublishPack = (%q, %v), want (pack-fn, nil)", name, err)
	}

	streamFn := pack.PackStreamPublisherFunc(func(_ context.Context, _ io.Reader, _ []pack.IndexEntry, _ object.ID, _ pack.PublishOptions) (string, error) {
		called = true
		return "pack-stream-fn", nil
	})
	called = false
	if _, err := streamFn.PublishPackStream(cCtx, bytes.NewReader(nil), nil, object.ID{}, pack.DefaultPublishOptions()); !errors.Is(err, context.Canceled) || called {
		t.Fatalf("cancelled PublishPackStream = %v (called=%v), want context.Canceled", err, called)
	}
	if name, err := streamFn.PublishPackStream(ctx, bytes.NewReader(nil), nil, object.ID{}, pack.DefaultPublishOptions()); err != nil || name != "pack-stream-fn" {
		t.Fatalf("PublishPackStream = (%q, %v), want (pack-stream-fn, nil)", name, err)
	}

	rejectSentinel := errors.New("rejected packed blob")
	v := object.ValidatorFunc(func(vCtx context.Context, obj object.Object) error {
		raw, err := object.ReadAll(vCtx, obj)
		if err != nil {
			return err
		}
		if strings.Contains(string(raw), "BAD_PACK_BLOB") {
			return rejectSentinel
		}
		return nil
	})

	stage := newStubPackStore(object.SHA1)
	goodBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("good pack blob\n"))
	badBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("BAD_PACK_BLOB\n"))
	_ = stage.Persist(ctx, goodBlob, badBlob)

	goodPack, err := pack.Write(ctx, stage, []object.ID{goodBlob.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	badPack, err := pack.Write(ctx, stage, []object.ID{badBlob.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}

	base := &stubIndexedPackPublisherStore{stubPackStore: newStubPackStore(object.SHA1)}
	wrapped := object.WrapValidator(base, v)
	pub, ok := object.UnwrapAs[pack.IndexedPackPublisher](wrapped)
	if !ok {
		t.Fatal("expected UnwrapAs[pack.IndexedPackPublisher](WrapValidator(base, v)) == true")
	}
	streamPub, ok := object.UnwrapAs[pack.PackStreamPublisher](wrapped)
	if !ok {
		t.Fatal("expected UnwrapAs[pack.PackStreamPublisher](WrapValidator(base, v)) == true")
	}

	goodIdx := indexEntriesForWritten(goodPack.Entries)
	badIdx := indexEntriesForWritten(badPack.Entries)

	// Unset packChecksum fails uniformly with ErrInvalidID on both raw and validator-wrapped publishers.
	if _, err := base.PublishPack(ctx, goodPack.PackBytes, goodIdx, object.ID{}, pack.DefaultPublishOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("raw PublishPack(unset checksum) = %v, want ErrInvalidID", err)
	}
	if _, err := pub.PublishPack(ctx, goodPack.PackBytes, goodIdx, object.ID{}, pack.DefaultPublishOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("wrapped PublishPack(unset checksum) = %v, want ErrInvalidID", err)
	}
	if _, err := streamPub.PublishPackStream(ctx, bytes.NewReader(goodPack.PackBytes), goodIdx, object.ID{}, pack.DefaultPublishOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("wrapped PublishPackStream(unset checksum) = %v, want ErrInvalidID", err)
	}

	// Missing index entries on non-empty pack fails uniformly with ErrInvalid on both raw and wrapped publishers.
	if _, err := base.PublishPack(ctx, goodPack.PackBytes, nil, goodPack.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("raw PublishPack(nil idxEntries) = %v, want ErrInvalid", err)
	}
	if _, err := pub.PublishPack(ctx, goodPack.PackBytes, nil, goodPack.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("wrapped PublishPack(nil idxEntries) = %v, want ErrInvalid", err)
	}

	// Rejected pack payload fails with validator error before publishing on both PublishPack and PublishPackStream (seekable + non-seekable).
	if _, err := pub.PublishPack(ctx, badPack.PackBytes, badIdx, badPack.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, rejectSentinel) {
		t.Fatalf("PublishPack(badPack) = %v, want rejectSentinel", err)
	}
	if _, err := streamPub.PublishPackStream(ctx, bytes.NewReader(badPack.PackBytes), badIdx, badPack.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, rejectSentinel) {
		t.Fatalf("PublishPackStream(seekable badPack) = %v, want rejectSentinel", err)
	}
	if _, err := streamPub.PublishPackStream(ctx, io.NopCloser(bytes.NewReader(badPack.PackBytes)), badIdx, badPack.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, rejectSentinel) {
		t.Fatalf("PublishPackStream(non-seekable badPack) = %v, want rejectSentinel", err)
	}
	if len(base.publishedPacks) != 0 {
		t.Fatalf("rejected pack must not publish, got %d", len(base.publishedPacks))
	}

	// Mismatched checksum or trailing bytes fail with ErrInvalid before publishing.
	wrongSum, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	if _, err := pub.PublishPack(ctx, goodPack.PackBytes, goodIdx, wrongSum, pack.DefaultPublishOptions()); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPack(wrongSum) = %v, want ErrInvalid", err)
	}
	withTrailing := append(bytes.Clone(goodPack.PackBytes), 0xff)
	if _, err := pub.PublishPack(ctx, withTrailing, goodIdx, goodPack.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPack(trailing) = %v, want ErrInvalid", err)
	}
	if _, err := streamPub.PublishPackStream(ctx, bytes.NewReader(withTrailing), goodIdx, goodPack.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPackStream(seekable trailing) = %v, want ErrInvalid", err)
	}

	// Valid indexed pack publishes cleanly via slice, seekable stream, and non-seekable stream.
	if name, err := pub.PublishPack(ctx, goodPack.PackBytes, goodIdx, goodPack.PackChecksum, pack.DefaultPublishOptions()); err != nil || name != "pack-validated" {
		t.Fatalf("PublishPack(goodPack) = (%q, %v), want (pack-validated, nil)", name, err)
	}
	if name, err := streamPub.PublishPackStream(ctx, bytes.NewReader(goodPack.PackBytes), goodIdx, goodPack.PackChecksum, pack.DefaultPublishOptions()); err != nil || name != "pack-validated" {
		t.Fatalf("PublishPackStream(seekable goodPack) = (%q, %v), want (pack-validated, nil)", name, err)
	}
	if name, err := streamPub.PublishPackStream(ctx, io.NopCloser(bytes.NewReader(goodPack.PackBytes)), goodIdx, goodPack.PackChecksum, pack.DefaultPublishOptions()); err != nil || name != "pack-validated" {
		t.Fatalf("PublishPackStream(non-seekable goodPack) = (%q, %v), want (pack-validated, nil)", name, err)
	}
	if len(base.publishedIdxs) != 3 || len(base.publishedIdxs[0]) != 1 || base.publishedIdxs[0][0].ID != goodBlob.ID() {
		t.Fatalf("unexpected published index entries: %+v", base.publishedIdxs)
	}

	// Non-Store Persister wrapped via WrapPersisterValidator also intercepts IndexedPackPublisher and PackStreamPublisher.
	baseP := &stubIndexedPackPublisherStore{stubPackStore: newStubPackStore(object.SHA1)}
	wrappedP := object.WrapPersisterValidator(persisterOnlyPackPublisher{base: baseP}, v)
	pubP, ok := object.UnwrapAs[pack.IndexedPackPublisher](wrappedP)
	if !ok {
		t.Fatal("expected UnwrapAs[pack.IndexedPackPublisher](WrapPersisterValidator) == true")
	}
	streamPubP, ok := object.UnwrapAs[pack.PackStreamPublisher](wrappedP)
	if !ok {
		t.Fatal("expected UnwrapAs[pack.PackStreamPublisher](WrapPersisterValidator) == true")
	}
	if _, err := pubP.PublishPack(ctx, badPack.PackBytes, badIdx, badPack.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, rejectSentinel) {
		t.Fatalf("WrapPersisterValidator PublishPack(badPack) = %v, want rejectSentinel", err)
	}
	if _, err := streamPubP.PublishPackStream(ctx, bytes.NewReader(badPack.PackBytes), badIdx, badPack.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, rejectSentinel) {
		t.Fatalf("WrapPersisterValidator PublishPackStream(badPack) = %v, want rejectSentinel", err)
	}
}

type failingPackStreamReader struct {
	prefix []byte
	err    error
}

func (r *failingPackStreamReader) Read(p []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	if r.err != nil {
		return 0, r.err
	}
	return 0, io.EOF
}

type failingSeekablePackStreamReader struct {
	failingPackStreamReader
	seekErr error
}

func (r *failingSeekablePackStreamReader) Seek(_ int64, whence int) (int64, error) {
	if whence == io.SeekStart && r.seekErr != nil {
		return 0, r.seekErr
	}
	return 0, nil
}

func TestPublishPackStreamClassifiesReaderErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	stage := newStubPackStore(object.SHA1)
	b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("stream error classification\n"))
	_ = stage.Persist(ctx, b)
	written, err := pack.Write(ctx, stage, []object.ID{b.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	idx := indexEntriesForWritten(written.Entries)

	nopValidator := object.ValidatorFunc(func(context.Context, object.Object) error { return nil })
	base := &stubIndexedPackPublisherStore{stubPackStore: newStubPackStore(object.SHA1)}
	wrapped := object.WrapValidator(base, nopValidator)
	streamPub, ok := object.UnwrapAs[pack.PackStreamPublisher](wrapped)
	if !ok {
		t.Fatal("expected PackStreamPublisher on WrapValidator")
	}

	// Cancellation from reader stays context.Canceled and is NOT wrapped as StorageFailureError or InvalidError.
	_, err = streamPub.PublishPackStream(ctx, &failingPackStreamReader{
		prefix: written.PackBytes[:pack.HeaderSize],
		err:    context.Canceled,
	}, idx, written.PackChecksum, pack.DefaultPublishOptions())
	if !errors.Is(err, context.Canceled) || errors.Is(err, object.ErrStorageFailure) || errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPackStream(context.Canceled) = %v, want plain context.Canceled", err)
	}

	// Non-seekable raw I/O error becomes ErrStorageFailure rather than ErrInvalid / ErrCorrupt.
	ioBoom := errors.New("network stream reset")
	_, err = streamPub.PublishPackStream(ctx, &failingPackStreamReader{
		prefix: written.PackBytes[:pack.HeaderSize],
		err:    ioBoom,
	}, idx, written.PackChecksum, pack.DefaultPublishOptions())
	var sfErr *object.StorageFailureError
	if !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, ioBoom) || errors.Is(err, pack.ErrInvalid) || errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("PublishPackStream(non-seekable I/O error) = %v, want StorageFailureError with Cause=ioBoom", err)
	}

	// Seekable raw I/O error on Read and Seek also becomes ErrStorageFailure.
	sfErr = nil
	_, err = streamPub.PublishPackStream(ctx, &failingSeekablePackStreamReader{
		failingPackStreamReader: failingPackStreamReader{
			prefix: written.PackBytes[:pack.HeaderSize],
			err:    ioBoom,
		},
	}, idx, written.PackChecksum, pack.DefaultPublishOptions())
	if !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, ioBoom) || errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPackStream(seekable Read I/O error) = %v, want StorageFailureError with Cause=ioBoom", err)
	}
	sfErr = nil
	seekBoom := errors.New("disk seek failure")
	if _, err := streamPub.PublishPackStream(ctx, &failingSeekablePackStreamReader{
		failingPackStreamReader: failingPackStreamReader{
			prefix: bytes.Clone(written.PackBytes),
		},
		seekErr: seekBoom,
	}, idx, written.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, seekBoom) || errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("PublishPackStream(seekable Seek I/O error) = %v, want StorageFailureError with Cause=seekBoom", err)
	}

	// Non-seekable io.ByteReader (e.g. *bufio.Reader) preserves ReadByte through WrapPublishStreamReader + WrapTeePublishStreamReader.
	if name, err := streamPub.PublishPackStream(ctx, bufio.NewReader(bytes.NewReader(written.PackBytes)), idx, written.PackChecksum, pack.DefaultPublishOptions()); err != nil || name != "pack-validated" {
		t.Fatalf("PublishPackStream(bufio.Reader) = (%q, %v), want (pack-validated, nil)", name, err)
	}
	sfErr = nil
	if _, err := streamPub.PublishPackStream(ctx, bufio.NewReader(&failingPackStreamReader{
		prefix: written.PackBytes[:pack.HeaderSize],
		err:    ioBoom,
	}), idx, written.PackChecksum, pack.DefaultPublishOptions()); !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || !errors.Is(sfErr.Cause, ioBoom) {
		t.Fatalf("PublishPackStream(bufio.Reader I/O error) = %v, want StorageFailureError with Cause=ioBoom", err)
	}

	// CheckPublishedIngestMatch handles nil ingRes and defaults maxObjs=0 to 2^32 - 1.
	if err := pack.CheckPublishedIngestMatch(nil, 0, 0, idx, written.PackChecksum); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("CheckPublishedIngestMatch(nil) = %v, want ErrInvalid", err)
	}
	ingRes, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(written.PackBytes), pack.IngestOptions{RecordEntries: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := pack.CheckPublishedIngestMatch(ingRes, 0, 0, idx, written.PackChecksum); err != nil {
		t.Fatalf("CheckPublishedIngestMatch(maxObjs=0): %v", err)
	}
	for _, fn := range []func(){
		func() { _ = pack.WrapPublishStreamReader(nil) },
		func() { _ = pack.WrapTeePublishStreamReader(nil, &bytes.Buffer{}) },
		func() { _ = pack.WrapTeePublishStreamReader(bytes.NewReader(nil), nil) },
		func() {
			_, _ = pack.VerifyAndReplayPackStream(ctx, pack.VerifyPackStreamRequest{
				Stream: bytes.NewReader(written.PackBytes),
			})
		},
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
			t.Fatal("expected nil-argument misuse panic in publish helper")
		}
	}
}
