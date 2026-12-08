package pack

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
)

func init() {
	object.RegisterValidatorCapabilities(func(base, _ object.Store, v object.Validator) []any {
		return buildValidatedPublisherCapabilities(base, base.Format(), base, v)
	})
	object.RegisterPersisterValidatorCapabilities(func(base, _ object.Persister, checker object.Checker, v object.Validator) []any {
		var format object.Format
		if f, ok := object.UnwrapAs[object.Formatter](base); ok && f != nil {
			format = f.Format()
		} else if f, ok := object.UnwrapAs[object.Formatter](checker); ok && f != nil {
			format = f.Format()
		}
		baseReader, _ := object.UnwrapAs[object.Reader](base)
		return buildValidatedPublisherCapabilities(base, format, baseReader, v)
	})
}

func buildValidatedPublisherCapabilities(base any, format object.Format, baseReader object.Reader, v object.Validator) []any {
	pub, hasPub := object.UnwrapAs[IndexedPackPublisher](base)
	streamPub, hasStreamPub := object.UnwrapAs[PackStreamPublisher](base)
	if !hasPub && !hasStreamPub {
		return nil
	}
	core := &validatedPackPublisher{
		pub:        pub,
		streamPub:  streamPub,
		format:     format,
		baseReader: baseReader,
		v:          v,
	}
	switch {
	case hasPub && hasStreamPub:
		return []any{core}
	case hasPub:
		return []any{IndexedPackPublisherFunc(core.PublishPack)}
	default:
		return []any{PackStreamPublisherFunc(core.PublishPackStream)}
	}
}

// PublishOptions configures direct indexed-pack publication through an
// [IndexedPackPublisher] or [PackStreamPublisher].
type PublishOptions struct {
	Promisor          bool
	Keep              bool
	WriteReverseIndex bool
	PromisorRefs      []promisor.Ref
	KeepReason        string
	ModTime           time.Time
	MaxObjects        uint64
}

// DefaultPublishOptions returns standard [PublishOptions] with MaxObjects set
// to 2^32 - 1.
func DefaultPublishOptions() PublishOptions {
	return PublishOptions{
		MaxObjects: math.MaxUint32,
	}
}

// IndexedPackPublisher is implemented by stores that can publish pre-ingested
// pack bytes and index entries directly as a packfile.
type IndexedPackPublisher interface {
	PublishPack(ctx context.Context, packBytes []byte, idxEntries []IndexEntry, packChecksum object.ID, opts PublishOptions) (packName string, err error)
}

// IndexedPackPublisherFunc adapts an ordinary function to [IndexedPackPublisher].
type IndexedPackPublisherFunc func(ctx context.Context, packBytes []byte, idxEntries []IndexEntry, packChecksum object.ID, opts PublishOptions) (packName string, err error)

// PublishPack invokes f, panicking on nil ctx and returning
// [*object.CapabilityUnavailableError] when f is nil.
func (f IndexedPackPublisherFunc) PublishPack(ctx context.Context, packBytes []byte, idxEntries []IndexEntry, packChecksum object.ID, opts PublishOptions) (string, error) {
	if ctx == nil {
		panic("pack: nil context.Context in IndexedPackPublisherFunc.PublishPack is misuse")
	}
	if f == nil {
		return "", cmp.Or(ctx.Err(), error(&object.CapabilityUnavailableError{Capability: "pack.IndexedPackPublisher"}))
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return f(ctx, packBytes, idxEntries, packChecksum, opts)
}

// PackStreamPublisher is implemented by stores that can publish a pack stream
// and index entries directly as a packfile without buffering the entire pack in memory.
type PackStreamPublisher interface {
	PublishPackStream(ctx context.Context, r io.Reader, idxEntries []IndexEntry, packChecksum object.ID, opts PublishOptions) (packName string, err error)
}

// PackStreamPublisherFunc adapts an ordinary function to [PackStreamPublisher].
type PackStreamPublisherFunc func(ctx context.Context, r io.Reader, idxEntries []IndexEntry, packChecksum object.ID, opts PublishOptions) (packName string, err error)

// PublishPackStream invokes f, panicking on nil ctx and returning
// [*object.CapabilityUnavailableError] when f is nil.
func (f PackStreamPublisherFunc) PublishPackStream(ctx context.Context, r io.Reader, idxEntries []IndexEntry, packChecksum object.ID, opts PublishOptions) (string, error) {
	if ctx == nil {
		panic("pack: nil context.Context in PackStreamPublisherFunc.PublishPackStream is misuse")
	}
	if r == nil {
		panic("pack: nil io.Reader in PackStreamPublisherFunc.PublishPackStream is misuse")
	}
	if f == nil {
		return "", cmp.Or(ctx.Err(), error(&object.CapabilityUnavailableError{Capability: "pack.PackStreamPublisher"}))
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return f(ctx, r, idxEntries, packChecksum, opts)
}

// IndexEntriesFromReceived converts ingested [ReceivedEntry] descriptors into
// [IndexEntry] records with CRC-32 checksums populated.
func IndexEntriesFromReceived(entries []ReceivedEntry) []IndexEntry {
	idxEntries := make([]IndexEntry, len(entries))
	for i, e := range entries {
		idxEntries[i] = IndexEntry{
			ID:       e.ID,
			Offset:   e.Offset,
			CRC32:    e.CRC32,
			HasCRC32: true,
		}
	}
	return idxEntries
}

// IndexEntriesMatchReceived reports whether supplied describes the exact same
// set of object IDs, offsets, and (where HasCRC32 is set) CRC-32 checksums as
// ingested.
func IndexEntriesMatchReceived(supplied []IndexEntry, ingested []ReceivedEntry) bool {
	if len(supplied) != len(ingested) {
		return false
	}
	type entryKey struct {
		id     object.ID
		offset uint64
		crc32  uint32
		hasCRC bool
	}
	want := make([]entryKey, len(ingested))
	for i, e := range ingested {
		want[i] = entryKey{id: e.ID, offset: e.Offset, crc32: e.CRC32, hasCRC: true}
	}
	got := make([]entryKey, len(supplied))
	for i, e := range supplied {
		got[i] = entryKey{id: e.ID, offset: e.Offset, crc32: e.CRC32, hasCRC: e.HasCRC32}
	}
	cmpKey := func(a, b entryKey) int {
		if c := a.id.Compare(b.id); c != 0 {
			return c
		}
		return cmp.Compare(a.offset, b.offset)
	}
	slices.SortFunc(want, cmpKey)
	slices.SortFunc(got, cmpKey)
	for i := range want {
		if got[i].id != want[i].id || got[i].offset != want[i].offset {
			return false
		}
		if got[i].hasCRC && got[i].crc32 != want[i].crc32 {
			return false
		}
	}
	return true
}

type validatedPackPublisher struct {
	pub        IndexedPackPublisher
	streamPub  PackStreamPublisher
	format     object.Format
	baseReader object.Reader
	v          object.Validator
}

// PreflightPublish validates packChecksum against expectedFormat and checks
// that len(idxEntries) does not exceed opts.MaxObjects (defaulting to 2^32-1),
// returning the resolved hash format and effective max-object limit.
func PreflightPublish(expectedFormat object.Format, idxEntries []IndexEntry, packChecksum object.ID, opts PublishOptions) (object.Format, uint64, error) {
	if !packChecksum.IsSet() || !packChecksum.Format().Valid() {
		return object.FormatUnset, 0, &object.InvalidIDError{Format: packChecksum.Format()}
	}
	if expectedFormat.Valid() && packChecksum.Format() != expectedFormat {
		return object.FormatUnset, 0, &object.FormatMismatchError{
			Expected: expectedFormat,
			Actual:   packChecksum.Format(),
			ID:       packChecksum,
		}
	}
	maxObjs := cmp.Or(opts.MaxObjects, uint64(math.MaxUint32))
	if uint64(len(idxEntries)) > maxObjs {
		return object.FormatUnset, 0, &WritingOverflowError{
			Count:  uint64(len(idxEntries)),
			Limit:  maxObjs,
			Reason: "self-contained pack object count exceeds 2^32 - 1",
		}
	}
	return cmp.Or(expectedFormat, packChecksum.Format()), maxObjs, nil
}

// CheckPublishedIngestMatch verifies that ingested pack entries and checksum
// agree with idxEntries, packChecksum, and maxObjs (defaulting 0 to 2^32 - 1).
func CheckPublishedIngestMatch(ingRes *IngestResult, stagedCount, maxObjs uint64, idxEntries []IndexEntry, packChecksum object.ID) error {
	if ingRes == nil {
		return &InvalidError{Reason: "missing ingested pack result"}
	}
	maxObjs = cmp.Or(maxObjs, uint64(math.MaxUint32))
	if entryCount := max(uint64(len(ingRes.Entries)), stagedCount); entryCount > maxObjs {
		return &WritingOverflowError{
			Count:  entryCount,
			Limit:  maxObjs,
			Reason: "self-contained pack object count exceeds 2^32 - 1",
		}
	}
	if packChecksum != ingRes.PackChecksum {
		return &InvalidError{Reason: "supplied pack checksum disagrees with ingested pack trailer"}
	}
	if !IndexEntriesMatchReceived(idxEntries, ingRes.Entries) {
		return &InvalidError{Reason: "supplied index entries disagree with ingested pack entries"}
	}
	return nil
}

func (p *validatedPackPublisher) preflightPublish(idxEntries []IndexEntry, packChecksum object.ID, opts PublishOptions) (object.Format, uint64, error) {
	return PreflightPublish(p.format, idxEntries, packChecksum, opts)
}

func (p *validatedPackPublisher) checkIngestMatch(ingRes *IngestResult, maxObjs uint64, idxEntries []IndexEntry, packChecksum object.ID) error {
	return CheckPublishedIngestMatch(ingRes, 0, maxObjs, idxEntries, packChecksum)
}

// ClassifyPublishStreamError wraps non-domain, non-context stream I/O errors in
// [*object.StorageFailureError] while preserving EOF, cancellation, and pack/object
// validation errors unchanged.
func ClassifyPublishStreamError(err error) error {
	if err == nil ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		isContextErr(err) ||
		errors.Is(err, object.ErrStorageFailure) ||
		errors.Is(err, object.ErrCorrupt) ||
		errors.Is(err, ErrInvalid) ||
		errors.Is(err, ErrLimitExceeded) {
		return err
	}
	return &object.StorageFailureError{Cause: err}
}

func classifyPublishStreamErr(err error) error { return ClassifyPublishStreamError(err) }

type publishStreamReader struct {
	r io.Reader
}

func (r *publishStreamReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	return n, classifyPublishStreamErr(err)
}

type seekablePublishStreamReader struct {
	rs io.ReadSeeker
}

func (r *seekablePublishStreamReader) Read(p []byte) (int, error) {
	n, err := r.rs.Read(p)
	return n, classifyPublishStreamErr(err)
}

func (r *seekablePublishStreamReader) Seek(offset int64, whence int) (int64, error) {
	pos, err := r.rs.Seek(offset, whence)
	return pos, classifyPublishStreamErr(err)
}

type bytePublishStreamReader struct {
	r  io.Reader
	br io.ByteReader
}

func (r *bytePublishStreamReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	return n, classifyPublishStreamErr(err)
}

func (r *bytePublishStreamReader) ReadByte() (byte, error) {
	b, err := r.br.ReadByte()
	return b, classifyPublishStreamErr(err)
}

// WrapPublishStreamReader wraps r so non-domain I/O errors classify via
// [ClassifyPublishStreamError] while preserving [io.ReadSeeker] and
// [io.ByteReader] capabilities. It panics if r is nil.
func WrapPublishStreamReader(r io.Reader) io.Reader {
	if r == nil {
		panic("pack: nil io.Reader in WrapPublishStreamReader is misuse")
	}
	if rs, ok := r.(io.ReadSeeker); ok {
		return &seekablePublishStreamReader{rs: rs}
	}
	if br, ok := r.(io.ByteReader); ok {
		return &bytePublishStreamReader{r: r, br: br}
	}
	return &publishStreamReader{r: r}
}

type teePublishStreamReader struct {
	r   io.Reader
	dst *bytes.Buffer
}

func (r *teePublishStreamReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		_, _ = r.dst.Write(p[:n])
	}
	return n, err
}

type byteTeePublishStreamReader struct {
	teePublishStreamReader
	br io.ByteReader
}

func (r *byteTeePublishStreamReader) ReadByte() (byte, error) {
	b, err := r.br.ReadByte()
	if err == nil {
		_ = r.dst.WriteByte(b)
	}
	return b, err
}

// WrapTeePublishStreamReader wraps an already error-classified stream r so all
// bytes read are appended to dst while preserving [io.ByteReader] capability.
// It panics if r or dst is nil.
func WrapTeePublishStreamReader(r io.Reader, dst *bytes.Buffer) io.Reader {
	if r == nil || dst == nil {
		panic("pack: nil io.Reader or *bytes.Buffer in WrapTeePublishStreamReader is misuse")
	}
	if br, ok := r.(io.ByteReader); ok {
		return &byteTeePublishStreamReader{
			teePublishStreamReader: teePublishStreamReader{r: r, dst: dst},
			br:                     br,
		}
	}
	return &teePublishStreamReader{r: r, dst: dst}
}

// VerifyPackStreamRequest configures [VerifyAndReplayPackStream].
type VerifyPackStreamRequest struct {
	ExpectedFormat object.Format
	Stream         io.Reader
	IndexEntries   []IndexEntry
	PackChecksum   object.ID
	Options        PublishOptions
	Ingest         IngestOptions
	StagedCount    func() uint64
	BeforePublish  func(context.Context) error
	Publish        func(context.Context, io.Reader) (string, error)
}

// VerifyAndReplayPackStream ingests req.Stream under req.Ingest (rewinding
// seekable streams without buffering and buffering non-seekable streams),
// verifies zero trailing bytes and [CheckPublishedIngestMatch], invokes
// optional req.BeforePublish, and replays the verified pack stream into
// req.Publish.
func VerifyAndReplayPackStream(ctx context.Context, req VerifyPackStreamRequest) (string, error) {
	if ctx == nil {
		panic("pack: nil context.Context in VerifyAndReplayPackStream is misuse")
	}
	if req.Stream == nil {
		panic("pack: nil Stream in VerifyAndReplayPackStream is misuse")
	}
	if req.Publish == nil {
		panic("pack: nil Publish in VerifyAndReplayPackStream is misuse")
	}
	effFormat, maxObjs, err := PreflightPublish(req.ExpectedFormat, req.IndexEntries, req.PackChecksum, req.Options)
	if err != nil {
		return "", err
	}
	localCtx := object.WithoutPromisorFetch(ctx)
	if rs, ok := req.Stream.(io.ReadSeeker); ok {
		startOff, sErr := rs.Seek(0, io.SeekCurrent)
		if sErr == nil {
			wrs := &seekablePublishStreamReader{rs: rs}
			ingRes, ingErr := Ingest(localCtx, effFormat, wrs, req.Ingest)
			if ingErr != nil {
				return "", ingErr
			}
			var trail [1]byte
			if n, tErr := wrs.Read(trail[:]); n > 0 || (tErr != nil && !errors.Is(tErr, io.EOF)) {
				if tErr != nil && !errors.Is(tErr, io.EOF) {
					return "", tErr
				}
				return "", &InvalidError{Reason: "pack stream has trailing unconsumed bytes"}
			}
			var stagedCount uint64
			if req.StagedCount != nil {
				stagedCount = req.StagedCount()
			}
			if err := CheckPublishedIngestMatch(ingRes, stagedCount, maxObjs, req.IndexEntries, req.PackChecksum); err != nil {
				return "", err
			}
			if req.BeforePublish != nil {
				if err := req.BeforePublish(ctx); err != nil {
					return "", err
				}
			}
			if _, sErr := wrs.Seek(startOff, io.SeekStart); sErr != nil {
				return "", sErr
			}
			return req.Publish(ctx, bufio.NewReader(io.LimitReader(wrs, int64(ingRes.ConsumedBytes))))
		}
	}
	wrappedR := WrapPublishStreamReader(req.Stream)
	var replayBuf bytes.Buffer
	ingRes, ingErr := Ingest(localCtx, effFormat, WrapTeePublishStreamReader(wrappedR, &replayBuf), req.Ingest)
	if ingErr != nil {
		return "", ingErr
	}
	var trail [1]byte
	if n, tErr := wrappedR.Read(trail[:]); n > 0 || (tErr != nil && !errors.Is(tErr, io.EOF)) {
		if tErr != nil && !errors.Is(tErr, io.EOF) {
			return "", tErr
		}
		return "", &InvalidError{Reason: "pack stream has trailing unconsumed bytes"}
	}
	var stagedCount uint64
	if req.StagedCount != nil {
		stagedCount = req.StagedCount()
	}
	if err := CheckPublishedIngestMatch(ingRes, stagedCount, maxObjs, req.IndexEntries, req.PackChecksum); err != nil {
		return "", err
	}
	if req.BeforePublish != nil {
		if err := req.BeforePublish(ctx); err != nil {
			return "", err
		}
	}
	return req.Publish(ctx, bytes.NewReader(replayBuf.Bytes()[:min(uint64(replayBuf.Len()), ingRes.ConsumedBytes)]))
}

func (p *validatedPackPublisher) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []IndexEntry,
	packChecksum object.ID,
	opts PublishOptions,
) (string, error) {
	if ctx == nil {
		panic("pack: nil context.Context in PublishPack is misuse")
	}
	effFormat, maxObjs, err := p.preflightPublish(idxEntries, packChecksum, opts)
	if err != nil {
		return "", err
	}
	localCtx := object.WithoutPromisorFetch(ctx)
	ingRes, err := Ingest(localCtx, effFormat, bytes.NewReader(packBytes), IngestOptions{
		BaseSource:    p.baseReader,
		RecordEntries: false,
		Policy:        p.v,
	})
	if err != nil {
		return "", err
	}
	if uint64(len(packBytes)) != ingRes.ConsumedBytes {
		return "", &InvalidError{Reason: "pack byte slice has trailing unconsumed bytes"}
	}
	if err := p.checkIngestMatch(ingRes, maxObjs, idxEntries, packChecksum); err != nil {
		return "", err
	}
	return p.pub.PublishPack(ctx, packBytes, idxEntries, packChecksum, opts)
}

func (p *validatedPackPublisher) PublishPackStream(
	ctx context.Context,
	r io.Reader,
	idxEntries []IndexEntry,
	packChecksum object.ID,
	opts PublishOptions,
) (string, error) {
	if ctx == nil {
		panic("pack: nil context.Context in PublishPackStream is misuse")
	}
	if r == nil {
		panic("pack: nil io.Reader in PublishPackStream is misuse")
	}
	return VerifyAndReplayPackStream(ctx, VerifyPackStreamRequest{
		ExpectedFormat: p.format,
		Stream:         r,
		IndexEntries:   idxEntries,
		PackChecksum:   packChecksum,
		Options:        opts,
		Ingest: IngestOptions{
			BaseSource:    p.baseReader,
			RecordEntries: false,
			Policy:        p.v,
		},
		Publish: func(pubCtx context.Context, verified io.Reader) (string, error) {
			return p.streamPub.PublishPackStream(pubCtx, verified, idxEntries, packChecksum, opts)
		},
	})
}
