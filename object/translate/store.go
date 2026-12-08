package translate

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"slices"
	"sync"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/signature"
)

type (
	// ReaderOptions configures a [TranslatingReader].
	ReaderOptions struct {
		Format              object.Format
		Table               MappingTable
		Location            string
		Formats             []signature.Format
		UnknownCommitHeader UnknownCommitHeaderFunc
	}
	// TranslatingReader decorates an [object.Reader] with bidirectional cross-hash object lookups.
	TranslatingReader struct {
		base                        object.Reader
		storageFormat, compatFormat object.Format
		table                       MappingTable
		convOpts                    ConvertOptions
		compatNav                   *compatNavReader
	}
	compatNavReader      struct{ tr *TranslatingReader }
	compatDerivedContent struct {
		tr                 *TranslatingReader
		compatID, nativeID object.ID
		nativeObj          object.Object
	}
	compatDerivedStream struct {
		ctx                               context.Context
		requestedID, nativeID, computedID object.ID
		location                          string
		data                              []byte
		pos                               int
		closed                            bool
	}
	compatBlobStream struct {
		ctx                        context.Context
		requestedID, nativeID      object.ID
		location                   string
		declaredSize, readSoFar    uint64
		rc                         io.ReadCloser
		nativeHasher, compatHasher *object.RawHasher
		terminalErr                error
		terminalReady              bool
		terminalDelivered          bool
		closed                     bool
	}
	// OpenOptions configures an [OpenTranslatingStore] wrapper.
	OpenOptions struct {
		Table               MappingTable
		Location            string
		LockWaitBound       time.Duration
		Formats             []signature.Format
		UnknownCommitHeader UnknownCommitHeaderFunc
	}
	// TranslatingStore decorates an [object.Store] with cross-hash mapping derivation on persistence and lookups.
	TranslatingStore struct {
		*TranslatingReader
		store         object.Store
		lockWaitBound time.Duration
	}
	translatingPersister struct {
		ts  *TranslatingStore
		dst object.Persister
	}
	stagedNativeObject struct {
		id       object.ID
		kind     object.Kind
		obj      object.Object
		data     []byte
		compatID object.ID
	}
	translatingPrefixResolver struct {
		r  *TranslatingReader
		pr object.PrefixResolver
	}
	translatingScanner struct {
		sc object.Scanner
	}
	translatingDeleter struct {
		s   *TranslatingStore
		del object.Deleter
	}
	translatingShallowSource struct {
		src shallow.Source
	}
	translatingShallowStore struct {
		s  *TranslatingStore
		ss shallow.Store
	}
	translatingPromisorChecker struct {
		r  *TranslatingReader
		pc promisor.Checker
	}
	translatingPromisorSource struct {
		r   *TranslatingReader
		src promisor.Source
	}
	translatingPromisorStore struct {
		s  *TranslatingStore
		ps promisor.Persister
	}
	translatingPromisorEvidence struct {
		pec promisor.EvidenceProvider
	}
	translatingStoredEntrySource struct {
		r *TranslatingReader
	}
	readOnlyTranslatingStore struct {
		r    *TranslatingReader
		base object.Store
	}
	readOnlyTranslatingPersister struct {
		r *TranslatingReader
	}
	readOnlyTranslatingDeleter       struct{}
	readOnlyTranslatingShallowStore  struct{ src shallow.Source }
	readOnlyTranslatingPromisorStore struct {
		r   *TranslatingReader
		src promisor.Source
	}
	readOnlyTranslatingPackPublisher struct{}
)

// DefaultReaderOptions returns standard [ReaderOptions].
func DefaultReaderOptions() ReaderOptions {
	return ReaderOptions{}
}

// DefaultOpenOptions returns standard [OpenOptions].
func DefaultOpenOptions() OpenOptions {
	return OpenOptions{}
}

var (
	_ object.Reader                = (*TranslatingReader)(nil)
	_ object.Formatter             = (*TranslatingReader)(nil)
	_ object.Checker               = (*TranslatingReader)(nil)
	_ object.StoreUnwrapper        = (*TranslatingReader)(nil)
	_ object.CapabilityInterceptor = (*TranslatingReader)(nil)
	_ object.CapabilityRestrictor  = (*TranslatingReader)(nil)
	_ object.Store                 = (*TranslatingStore)(nil)
	_ object.StoreUnwrapper        = (*TranslatingStore)(nil)
	_ object.CapabilityInterceptor = (*TranslatingStore)(nil)
	_ object.CapabilityRestrictor  = (*TranslatingStore)(nil)
)

func checkHistoryAdmission(ctx context.Context, target any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ss, ok := object.UnwrapAs[shallow.Source](target); ok {
		if b, err := ss.ShallowBoundary(ctx); err != nil || len(b) > 0 {
			return cmp.Or(err, error(&TranslationUnavailableError{ShallowBoundary: slices.Clone(b), Reason: "repository has a non-empty shallow boundary"}))
		}
	}
	if ps, ok := object.UnwrapAs[promisor.Source](target); ok {
		if p, err := ps.PromisorObjects(ctx); err != nil || len(p) > 0 {
			return cmp.Or(err, error(&TranslationUnavailableError{PromisorObjects: slices.Clone(p), PromisorProvenance: true, Reason: "repository holds objects with promisor provenance"}))
		}
		if p, err := ps.PromisedIDs(ctx); err != nil || len(p) > 0 {
			return cmp.Or(err, error(&TranslationUnavailableError{PromisedIDs: slices.Clone(p), PromisorProvenance: true, Reason: "repository records explicit promised object ids"}))
		}
	}
	if pec, ok := object.UnwrapAs[promisor.EvidenceProvider](target); ok {
		if ev, present, err := pec.HasPromisorEvidence(ctx); err != nil || present {
			return cmp.Or(err, error(&TranslationUnavailableError{PromisorEvidence: ev, PromisorProvenance: true, Reason: "repository contains explicit promisor sidecar evidence"}))
		}
	}
	return nil
}

func (c *compatNavReader) Format() object.Format { return c.tr.compatFormat }
func (c *compatNavReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return c.tr.Object(ctx, id)
}

// NewTranslatingReader wraps base with cross-hash object reading and ID mapping under opts.
func NewTranslatingReader(ctx context.Context, base object.Reader, opts ReaderOptions) (*TranslatingReader, error) {
	must(ctx != nil && base != nil)
	storageFormat := opts.Format
	if f, ok := object.UnwrapAs[object.Formatter](base); ok && f.Format().Valid() {
		if storageFormat.Valid() && storageFormat != f.Format() {
			return nil, &object.FormatMismatchError{Expected: f.Format(), Actual: storageFormat}
		}
		storageFormat = f.Format()
	}
	compatFormat, err := OppositeFormat(storageFormat)
	if err := cmp.Or(err, signature.ValidateFormats(opts.Formats...), ctx.Err(), checkHistoryAdmission(ctx, base)); err != nil {
		return nil, err
	}
	table := opts.Table
	if table == nil {
		if table, err = NewMemoryTable(storageFormat, opts.Location); err != nil {
			return nil, err
		}
	}
	if table.StorageFormat() != storageFormat || table.CompatFormat() != compatFormat {
		return nil, &InconsistentPartsError{Part: "mapping-table", Path: table.Location(), ExpectedFormat: storageFormat, ActualFormat: table.StorageFormat(), ExpectedCompat: compatFormat, ActualCompat: table.CompatFormat(), Reason: "supplied MappingTable formats disagree with reader formats"}
	}
	convOpts := ConvertOptions{
		Formats:             slices.Clone(opts.Formats),
		UnknownCommitHeader: opts.UnknownCommitHeader,
	}
	tr := &TranslatingReader{base: base, storageFormat: storageFormat, compatFormat: compatFormat, table: table, convOpts: convOpts}
	tr.compatNav = &compatNavReader{tr: tr}
	return tr, nil
}

// Format returns the native storage hash format of r.
func (r *TranslatingReader) Format() object.Format { return r.storageFormat }

// CompatFormat returns the opposite compatibility hash format of r.
func (r *TranslatingReader) CompatFormat() object.Format { return r.compatFormat }

// Table returns the [MappingTable] backing r.
func (r *TranslatingReader) Table() MappingTable { return r.table }

// UnwrapStore returns the underlying [object.Reader] wrapped by r.
func (r *TranslatingReader) UnwrapStore() object.Reader                  { return r.base }
func (r *TranslatingReader) lookupTranslatingReader() *TranslatingReader { return r }

// CapabilityRestrictions implements [object.CapabilityRestrictor] so concrete
// stores, mutating capabilities, maintenance mutations, and raw pack access
// never bypass cross-hash translation boundaries.
func (r *TranslatingReader) CapabilityRestrictions() object.CapabilityRestriction {
	return object.RestrictConcrete |
		object.RestrictUnvalidatedWrites |
		object.RestrictDeletes |
		object.RestrictMaintenance |
		object.RestrictRawPackAccess
}

// ReaderOf resolves a [*TranslatingReader] from s across decorator layers
// (including [*TranslatingStore], [object.WrapValidator], replacement readers,
// and assembled repository object stores) via a read-only capability check.
func ReaderOf(s any) (*TranslatingReader, bool) {
	type provider interface {
		lookupTranslatingReader() *TranslatingReader
	}
	if p, ok := object.UnwrapAs[provider](s); ok && p != nil {
		if tr := p.lookupTranslatingReader(); tr != nil {
			return tr, true
		}
	}
	return nil, false
}

// ConvertOptions returns a defensive copy of r's [ConvertOptions].
func (r *TranslatingReader) ConvertOptions() ConvertOptions {
	return ConvertOptions{
		Formats:             slices.Clone(r.convOpts.Formats),
		UnknownCommitHeader: r.convOpts.UnknownCommitHeader,
	}
}

func hasStoredEntrySource(target object.Reader) bool {
	if _, ok := object.UnwrapAs[pack.StoredEntrySource](target); ok {
		return true
	}
	_, ok := object.UnwrapAs[object.MemberReaderProvider](target)
	return ok
}

// InterceptedCapabilities exposes translation-aware read-only capability adapters over r.base.
func (r *TranslatingReader) InterceptedCapabilities() []any {
	var caps []any
	if pr, ok := object.UnwrapAs[object.PrefixResolver](r.base); ok {
		caps = append(caps, translatingPrefixResolver{r: r, pr: pr})
	}
	if sc, ok := object.UnwrapAs[object.Scanner](r.base); ok {
		caps = append(caps, translatingScanner{sc: sc})
	}
	if ss, ok := object.UnwrapAs[shallow.Store](r.base); ok {
		caps = append(caps, readOnlyTranslatingShallowStore{src: ss})
	} else if src, ok := object.UnwrapAs[shallow.Source](r.base); ok {
		caps = append(caps, translatingShallowSource{src: src})
	}
	if ps, ok := object.UnwrapAs[promisor.Persister](r.base); ok {
		caps = append(caps, readOnlyTranslatingPromisorStore{r: r, src: ps})
	} else if psrc, ok := object.UnwrapAs[promisor.Source](r.base); ok {
		caps = append(caps, translatingPromisorSource{r: r, src: psrc})
	} else if pc, ok := object.UnwrapAs[promisor.Checker](r.base); ok {
		caps = append(caps, translatingPromisorChecker{r: r, pc: pc})
	}
	if pec, ok := object.UnwrapAs[promisor.EvidenceProvider](r.base); ok {
		caps = append(caps, translatingPromisorEvidence{pec: pec})
	}
	if hasStoredEntrySource(r.base) {
		caps = append(caps, translatingStoredEntrySource{r: r})
	}
	if st, ok := object.UnwrapAs[object.Store](r.base); ok {
		caps = append(caps, readOnlyTranslatingStore{r: r, base: st})
	} else if _, ok := object.UnwrapAs[object.Persister](r.base); ok {
		caps = append(caps, readOnlyTranslatingPersister{r: r})
	}
	if _, ok := object.UnwrapAs[object.Deleter](r.base); ok {
		caps = append(caps, readOnlyTranslatingDeleter{})
	}
	_, hasIdxPub := object.UnwrapAs[pack.IndexedPackPublisher](r.base)
	_, hasStreamPub := object.UnwrapAs[pack.PackStreamPublisher](r.base)
	if hasIdxPub || hasStreamPub {
		caps = append(caps, readOnlyTranslatingPackPublisher{})
	}
	return caps
}

func (p translatingPrefixResolver) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	must(ctx != nil)
	if err := object.AdmitPrefix(ctx, p.r.storageFormat, hexPrefix); err != nil {
		return object.ID{}, err
	}
	return p.pr.ResolvePrefix(ctx, hexPrefix)
}

func (sc translatingScanner) Each(ctx context.Context, fn func(object.ID) error) error {
	must(ctx != nil && fn != nil)
	return sc.sc.Each(ctx, fn)
}

func (s translatingShallowSource) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	must(ctx != nil)
	return s.src.ShallowBoundary(ctx)
}

func (r *TranslatingReader) checkIsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	must(ctx != nil)
	if err := cmp.Or(admitTableID(id, r.storageFormat), ctx.Err()); err != nil {
		return object.ID{}, false, err
	}
	return promisor.IsPromised(ctx, r.base, id)
}

func (p translatingPromisorChecker) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	must(ctx != nil)
	if err := cmp.Or(admitTableID(id, p.r.storageFormat), ctx.Err()); err != nil {
		return object.ID{}, false, err
	}
	return p.pc.IsPromised(ctx, id)
}

func (p translatingPromisorSource) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	return p.r.checkIsPromised(ctx, id)
}

func (p translatingPromisorSource) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	must(ctx != nil)
	return p.src.PromisorObjects(ctx)
}

func (p translatingPromisorSource) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	must(ctx != nil)
	return p.src.PromisedIDs(ctx)
}

func (p translatingPromisorEvidence) HasPromisorEvidence(ctx context.Context) (string, bool, error) {
	must(ctx != nil)
	return p.pec.HasPromisorEvidence(ctx)
}

func (s translatingStoredEntrySource) Format() object.Format { return s.r.storageFormat }

func (s translatingStoredEntrySource) ReadStoredEntry(ctx context.Context, id object.ID) (pack.StoredEntry, bool, error) {
	must(ctx != nil)
	if err := pack.AdmitStoredEntryLookup(ctx, s.r.storageFormat, id); err != nil {
		return pack.StoredEntry{}, false, err
	}
	return pack.ReadStoredEntry(ctx, s.r.base, id)
}

func readOnlyRefusal(ctx context.Context, capability, semantics string) error {
	must(ctx != nil)
	return cmp.Or(ctx.Err(), error(&object.CapabilityUnavailableError{
		Capability:         capability,
		Subject:            "translate.TranslatingReader",
		RequestedSemantics: semantics,
	}))
}

func (s readOnlyTranslatingStore) Format() object.Format { return s.r.Format() }

func (s readOnlyTranslatingStore) Has(ctx context.Context, id object.ID) (bool, error) {
	return s.r.Has(ctx, id)
}

func (s readOnlyTranslatingStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return s.r.Object(ctx, id)
}

func (s readOnlyTranslatingStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	return (translatingPrefixResolver{r: s.r, pr: s.base}).ResolvePrefix(ctx, hexPrefix)
}

func (s readOnlyTranslatingStore) Each(ctx context.Context, fn func(object.ID) error) error {
	return (translatingScanner{sc: s.base}).Each(ctx, fn)
}

func (s readOnlyTranslatingStore) Persist(ctx context.Context, _ ...object.Object) error {
	return readOnlyRefusal(ctx, "object.Persister", "object persistence on read-only TranslatingReader")
}

func (p readOnlyTranslatingPersister) Format() object.Format { return p.r.Format() }

func (p readOnlyTranslatingPersister) Has(ctx context.Context, id object.ID) (bool, error) {
	return p.r.Has(ctx, id)
}

func (p readOnlyTranslatingPersister) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return p.r.Object(ctx, id)
}

func (readOnlyTranslatingPersister) Persist(ctx context.Context, _ ...object.Object) error {
	return readOnlyRefusal(ctx, "object.Persister", "object persistence on read-only TranslatingReader")
}

func (readOnlyTranslatingDeleter) Delete(ctx context.Context, _ ...object.ID) error {
	return readOnlyRefusal(ctx, "object.Deleter", "object deletion on read-only TranslatingReader")
}

func (s readOnlyTranslatingShallowStore) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	must(ctx != nil)
	return s.src.ShallowBoundary(ctx)
}

func (readOnlyTranslatingShallowStore) ChangeShallow(ctx context.Context, _ shallow.ChangeOptions) (shallow.ChangeResult, error) {
	return shallow.ChangeResult{}, readOnlyRefusal(ctx, "shallow.Store", "shallow boundary mutation on read-only TranslatingReader")
}

func (p readOnlyTranslatingPromisorStore) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	return p.r.checkIsPromised(ctx, id)
}

func (p readOnlyTranslatingPromisorStore) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	must(ctx != nil)
	return p.src.PromisorObjects(ctx)
}

func (p readOnlyTranslatingPromisorStore) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	must(ctx != nil)
	return p.src.PromisedIDs(ctx)
}

func (readOnlyTranslatingPromisorStore) PersistPromisor(ctx context.Context, _ ...object.Object) error {
	return readOnlyRefusal(ctx, "promisor.Persister", "promisor persistence on read-only TranslatingReader")
}

func (readOnlyTranslatingPackPublisher) PublishPack(ctx context.Context, _ []byte, _ []pack.IndexEntry, _ object.ID, _ pack.PublishOptions) (string, error) {
	return "", readOnlyRefusal(ctx, "pack.IndexedPackPublisher", "pack publication on read-only TranslatingReader")
}

func (readOnlyTranslatingPackPublisher) PublishPackStream(ctx context.Context, _ io.Reader, _ []pack.IndexEntry, _ object.ID, _ pack.PublishOptions) (string, error) {
	return "", readOnlyRefusal(ctx, "pack.PackStreamPublisher", "pack stream publication on read-only TranslatingReader")
}

func (r *TranslatingReader) tableLookup(ctx context.Context, srcID object.ID, dstFormat object.Format) (object.ID, error) {
	switch {
	case srcID.IsNull():
		return dstFormat.NullID()
	case srcID.Format() == dstFormat:
		return srcID, nil
	case (srcID.Format() == r.storageFormat || srcID.Format() == r.compatFormat) && (dstFormat == r.storageFormat || dstFormat == r.compatFormat):
		return pick(srcID.Format() == r.storageFormat, r.table.LookupStorage, r.table.LookupCompat)(ctx, srcID)
	default:
		return object.ID{}, &object.FormatMismatchError{Expected: dstFormat, Actual: srcID.Format(), ID: srcID}
	}
}

// Has reports whether id (in r's native storage format) is held by r's underlying reader.
func (r *TranslatingReader) Has(ctx context.Context, id object.ID) (bool, error) {
	must(ctx != nil)
	if err := cmp.Or(admitTableID(id, r.storageFormat), ctx.Err()); err != nil {
		return false, err
	}
	if c, ok := object.UnwrapAs[object.Checker](r.base); ok {
		return c.Has(ctx, id)
	}
	_, err := r.base.Object(ctx, id)
	return err == nil, errIf(err != nil && !errors.Is(err, object.ErrNotFound) && !errors.Is(err, promisor.ErrPromised), err)
}

func (r *TranslatingReader) admitReadID(ctx context.Context, id object.ID) (bool, error) {
	must(ctx != nil)
	return id.Format() == r.compatFormat, cmp.Or(errIf(id.IsSet() && id.Format() != r.storageFormat && id.Format() != r.compatFormat, fmtMismatch(r.storageFormat, id.Format(), id)), errIf(!id.IsSet() || id.IsNull(), &object.InvalidLookupArgumentError{ID: id}), ctx.Err())
}

func readAndVerifyNative(ctx context.Context, fmt object.Format, obj object.Object, expectedID, errID object.ID, detail string) ([]byte, error) {
	data, err := object.ReadAll(ctx, obj)
	if err != nil {
		return nil, err
	}
	actualID, err := object.HashObject(ctx, fmt, obj.Kind(), int64(len(data)), bytes.NewReader(data))
	return data, cmp.Or(object.AttachSourceErrorID(errID, err), errIf(actualID != expectedID, &object.CorruptError{ID: errID, Detail: detail}))
}

func (r *TranslatingReader) convertFromNative(ctx context.Context, compatID, nativeID object.ID, nativeObj object.Object) (ConvertResult, error) {
	must(ctx != nil)
	if err := ctx.Err(); err != nil {
		return ConvertResult{}, AttachTranslatedReadError(compatID, nativeID, err)
	}
	nativeBytes, err := readAndVerifyNative(ctx, r.storageFormat, nativeObj, nativeID, compatID, "stored native object digest disagrees with mapped storage id")
	if err != nil {
		return ConvertResult{}, AttachTranslatedReadError(compatID, nativeID, err)
	}
	convRes, err := ConvertObjectWithOptions(ctx, nativeObj.Kind(), nativeBytes, r.storageFormat, r.compatFormat, r.tableLookup, r.convOpts)
	return convRes, AttachTranslatedReadError(compatID, nativeID, err)
}

func (c *compatDerivedContent) TranslatedNativeID() object.ID { return c.nativeID }
func (c *compatDerivedContent) Size(ctx context.Context) (uint64, error) {
	must(ctx != nil)
	if c.nativeObj.Kind() == object.KindBlob {
		if err := ctx.Err(); err != nil {
			return 0, AttachTranslatedReadError(c.compatID, c.nativeID, err)
		}
		sz, err := c.nativeObj.Size(ctx)
		return sz, AttachTranslatedReadError(c.compatID, c.nativeID, err)
	}
	r, err := c.tr.convertFromNative(ctx, c.compatID, c.nativeID, c.nativeObj)
	return uint64(len(r.Content)), err
}

func (c *compatDerivedContent) Open(ctx context.Context) (io.ReadCloser, error) {
	must(ctx != nil)
	if c.nativeObj.Kind() == object.KindBlob {
		if err := ctx.Err(); err != nil {
			return nil, AttachTranslatedReadError(c.compatID, c.nativeID, err)
		}
		sz, err := c.nativeObj.Size(ctx)
		if err != nil {
			return nil, AttachTranslatedReadError(c.compatID, c.nativeID, err)
		}
		rc, err := c.nativeObj.Open(ctx)
		if err != nil {
			return nil, AttachTranslatedReadError(c.compatID, c.nativeID, err)
		}
		nativeHasher, err := object.NewObjectHasher(c.tr.storageFormat, object.KindBlob, sz)
		if err != nil {
			_ = rc.Close()
			return nil, AttachTranslatedReadError(c.compatID, c.nativeID, err)
		}
		compatHasher, err := object.NewObjectHasher(c.tr.compatFormat, object.KindBlob, sz)
		if err != nil {
			_ = rc.Close()
			return nil, AttachTranslatedReadError(c.compatID, c.nativeID, err)
		}
		return &compatBlobStream{
			ctx:          ctx,
			requestedID:  c.compatID,
			nativeID:     c.nativeID,
			location:     c.tr.table.Location(),
			declaredSize: sz,
			rc:           rc,
			nativeHasher: nativeHasher,
			compatHasher: compatHasher,
		}, nil
	}
	r, err := c.tr.convertFromNative(ctx, c.compatID, c.nativeID, c.nativeObj)
	return pick[io.ReadCloser](err != nil, nil, object.NewCheckedContentStream(ctx, c.compatID, uint64(len(r.Content)), &compatDerivedStream{ctx: ctx, requestedID: c.compatID, nativeID: c.nativeID, computedID: r.ID, location: c.tr.table.Location(), data: r.Content})), err
}

func (s *compatDerivedStream) TranslatedNativeID() object.ID { return s.nativeID }
func (s *compatDerivedStream) Close() error                  { s.closed = true; return nil }
func (s *compatDerivedStream) Read(p []byte) (int, error) {
	if s.closed {
		return 0, fs.ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		return 0, AttachTranslatedReadError(s.requestedID, s.nativeID, err)
	}
	if s.pos < len(s.data) {
		n := copy(p, s.data[s.pos:])
		s.pos += n
		return n, nil
	}
	return 0, pick[error](s.computedID != s.requestedID, &TranslationConflictError{ID: s.requestedID, NativeID: s.nativeID, ExpectedID: s.requestedID, ComputedID: s.computedID, Location: s.location, Reason: "converted content id disagrees with requested compatibility id"}, io.EOF)
}

func (s *compatBlobStream) TranslatedNativeID() object.ID { return s.nativeID }

func (s *compatBlobStream) closeUnderlying() error {
	if s.rc == nil {
		return nil
	}
	rc := s.rc
	s.rc = nil
	return AttachTranslatedReadError(s.requestedID, s.nativeID, rc.Close())
}

func (s *compatBlobStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	cErr := s.closeUnderlying()
	if s.terminalReady && !s.terminalDelivered && s.terminalErr != nil && s.terminalErr != io.EOF {
		s.terminalDelivered = true
		return errors.Join(s.terminalErr, cErr)
	}
	return cErr
}

func (s *compatBlobStream) finishEOF() error {
	cErr := s.closeUnderlying()
	if s.readSoFar != s.declaredSize {
		return errors.Join(AttachTranslatedReadError(s.requestedID, s.nativeID, &object.CorruptError{ID: s.requestedID, Detail: "stored native blob size mismatch"}), cErr)
	}
	actualNative, nErr := s.nativeHasher.SumID()
	if nErr != nil {
		return errors.Join(AttachTranslatedReadError(s.requestedID, s.nativeID, nErr), cErr)
	}
	if actualNative != s.nativeID {
		return errors.Join(AttachTranslatedReadError(s.requestedID, s.nativeID, &object.CorruptError{ID: s.requestedID, Detail: "stored native object digest disagrees with mapped storage id"}), cErr)
	}
	actualCompat, kErr := s.compatHasher.SumID()
	if kErr != nil {
		return errors.Join(AttachTranslatedReadError(s.requestedID, s.nativeID, kErr), cErr)
	}
	if actualCompat != s.requestedID {
		return errors.Join(&TranslationConflictError{
			ID:         s.requestedID,
			NativeID:   s.nativeID,
			ExpectedID: s.requestedID,
			ComputedID: actualCompat,
			Location:   s.location,
			Reason:     "converted content id disagrees with requested compatibility id",
		}, cErr)
	}
	if cErr != nil {
		return cErr
	}
	return io.EOF
}

func (s *compatBlobStream) queueOrDeliverTerminal(n int, termErr error) (int, error) {
	s.terminalReady = true
	s.terminalErr = termErr
	if n > 0 {
		return n, nil
	}
	s.terminalDelivered = true
	return 0, termErr
}

func (s *compatBlobStream) Read(p []byte) (int, error) {
	if s.closed {
		return 0, fs.ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		_ = s.closeUnderlying()
		return 0, AttachTranslatedReadError(s.requestedID, s.nativeID, err)
	}
	if s.terminalReady {
		s.terminalDelivered = true
		return 0, s.terminalErr
	}
	if len(p) == 0 {
		return 0, nil
	}
	remaining := s.declaredSize - s.readSoFar
	reqLen := max(min(uint64(len(p)), remaining), 1)
	if remaining > 0 {
		reqLen = min(uint64(len(p)), remaining)
	}
	req := p[:reqLen]
	n, rErr := s.rc.Read(req)
	if n < 0 || n > len(req) {
		cErr := s.closeUnderlying()
		return 0, errors.Join(&object.InvalidContentReadError{Count: n, BufferSize: len(req)}, cErr)
	}
	if remaining == 0 && n > 0 {
		cErr := s.closeUnderlying()
		return 0, errors.Join(AttachTranslatedReadError(s.requestedID, s.nativeID, &object.CorruptError{ID: s.requestedID, Detail: "stored native blob exceeds declared size"}), cErr)
	}
	if n > 0 {
		s.readSoFar += uint64(n)
		_, _ = s.nativeHasher.Write(req[:n])
		_, _ = s.compatHasher.Write(req[:n])
	}
	if rErr == io.EOF {
		eofErr := s.finishEOF()
		if s.readSoFar < s.declaredSize {
			s.terminalReady = true
			s.terminalDelivered = true
			s.terminalErr = eofErr
			return 0, eofErr
		}
		return s.queueOrDeliverTerminal(n, eofErr)
	}
	if rErr != nil {
		cErr := s.closeUnderlying()
		return n, errors.Join(AttachTranslatedReadError(s.requestedID, s.nativeID, rErr), cErr)
	}
	if s.readSoFar == s.declaredSize {
		var extra [1]byte
		extraN, extraErr := s.rc.Read(extra[:])
		if extraN < 0 || extraN > 1 {
			cErr := s.closeUnderlying()
			return 0, errors.Join(&object.InvalidContentReadError{Count: extraN, BufferSize: 1}, cErr)
		}
		if extraN > 0 {
			cErr := s.closeUnderlying()
			overErr := errors.Join(AttachTranslatedReadError(s.requestedID, s.nativeID, &object.CorruptError{ID: s.requestedID, Detail: "stored native blob exceeds declared size"}), cErr)
			return s.queueOrDeliverTerminal(n, overErr)
		}
		if extraErr != nil && extraErr != io.EOF {
			cErr := s.closeUnderlying()
			return s.queueOrDeliverTerminal(n, errors.Join(AttachTranslatedReadError(s.requestedID, s.nativeID, extraErr), cErr))
		}
		if extraErr == io.EOF {
			return s.queueOrDeliverTerminal(n, s.finishEOF())
		}
	}
	return n, nil
}

// Object resolves id in either r's native storage format or its mapped compatibility format.
func (r *TranslatingReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	isCompat, err := r.admitReadID(ctx, id)
	if err != nil {
		return nil, err
	}
	if !isCompat {
		obj, err := r.base.Object(ctx, id)
		return pick(err != nil, nil, object.BindReader(obj, r)), object.AttachSourceErrorID(id, err)
	}
	nativeID, err := r.table.LookupCompat(ctx, id)
	if err != nil {
		return nil, AttachTranslatedReadError(id, object.ID{}, err)
	}
	nativeObj, err := r.base.Object(ctx, nativeID)
	if err != nil {
		return nil, AttachTranslatedReadError(id, nativeID, err)
	}
	return object.NewLazyObject(id, nativeObj.Kind(), &compatDerivedContent{tr: r, compatID: id, nativeID: nativeID, nativeObj: nativeObj}, r.compatNav)
}

func readTyped[T any](ctx context.Context, r *TranslatingReader, id object.ID, want object.Kind) (T, error) {
	var zero T
	obj, err := r.Object(ctx, id)
	if err != nil || obj.Kind() != want {
		return zero, cmp.Or(err, error(&object.UnexpectedObjectTypeError{ID: id, Expected: want, Actual: obj.Kind()}))
	}
	return obj.(T), nil
}

// Blob resolves id as an [object.Blob] in either native or compatibility format.
func (r *TranslatingReader) Blob(ctx context.Context, id object.ID) (object.Blob, error) {
	return readTyped[object.Blob](ctx, r, id, object.KindBlob)
}

// Tree resolves id as an [object.Tree] in either native or compatibility format.
func (r *TranslatingReader) Tree(ctx context.Context, id object.ID) (object.Tree, error) {
	return readTyped[object.Tree](ctx, r, id, object.KindTree)
}

// Commit resolves id as an [object.Commit] in either native or compatibility format.
func (r *TranslatingReader) Commit(ctx context.Context, id object.ID) (object.Commit, error) {
	return readTyped[object.Commit](ctx, r, id, object.KindCommit)
}

// Tag resolves id as an [object.Tag] in either native or compatibility format.
func (r *TranslatingReader) Tag(ctx context.Context, id object.ID) (object.Tag, error) {
	return readTyped[object.Tag](ctx, r, id, object.KindTag)
}

// Header returns the object kind and byte size of id in either native or compatibility format.
func (r *TranslatingReader) Header(ctx context.Context, id object.ID) (object.Kind, uint64, error) {
	isCompat, err := r.admitReadID(ctx, id)
	if err != nil {
		return object.KindInvalid, 0, err
	}
	obj, err := r.Object(ctx, id)
	if err != nil {
		return object.KindInvalid, 0, err
	}
	sz, err := obj.Size(ctx)
	return pick(err == nil, obj.Kind(), object.KindInvalid), sz, pick(isCompat, err, object.AttachSourceErrorID(id, err))
}

// OpenStream opens a content reader for id in either native or compatibility format.
func (r *TranslatingReader) OpenStream(ctx context.Context, id object.ID) (io.ReadCloser, error) {
	if obj, err := r.Object(ctx, id); err != nil {
		return nil, err
	} else {
		return obj.Open(ctx)
	}
}

// MapID translates id into targetFormat using r's [MappingTable].
func (r *TranslatingReader) MapID(ctx context.Context, id object.ID, targetFormat object.Format) (object.ID, error) {
	must(ctx != nil)
	if err := cmp.Or(checkFormat(targetFormat), errIf(id.IsSet() && !id.Format().Valid(), fmtMismatch(targetFormat, id.Format(), id)), ctx.Err()); err != nil || !id.IsSet() {
		return object.ID{}, err
	}
	return r.tableLookup(ctx, id, targetFormat)
}

func (r *TranslatingReader) admitSign(ctx context.Context, base object.Object, signer signature.Signer) error {
	must(ctx != nil && signer != nil && base != nil)
	return cmp.Or(checkFormat(base.Format()), errIf(base.Format() != r.storageFormat, &object.FormatMismatchError{Expected: r.storageFormat, Actual: base.Format(), ID: base.ID()}))
}

// SignCommit dual-signs base in both native and compatibility formats using r's mapping table.
func (r *TranslatingReader) SignCommit(ctx context.Context, base object.Commit, signer signature.Signer, formats ...signature.Format) (res TranslatedCommitSignature, err error) {
	if len(formats) == 0 {
		formats = r.convOpts.Formats
	}
	if err = r.admitSign(ctx, base, signer); err == nil {
		if res, err = SignCommitTranslatedWithOptions(ctx, base, r.tableLookup, signer, ConvertOptions{
			Formats:             formats,
			UnknownCommitHeader: r.convOpts.UnknownCommitHeader,
		}); err == nil {
			res.NativeCommit, res.CompatCommit = object.BindReader(res.NativeCommit, r).(object.Commit), object.BindReader(res.CompatCommit, r.compatNav).(object.Commit)
		}
	}
	return
}

// SignTag dual-signs base in both native and compatibility formats using r's mapping table.
func (r *TranslatingReader) SignTag(ctx context.Context, base object.Tag, signer signature.Signer, formats ...signature.Format) (res TranslatedTagSignature, err error) {
	if len(formats) == 0 {
		formats = r.convOpts.Formats
	}
	if err = r.admitSign(ctx, base, signer); err == nil {
		if res, err = SignTagTranslated(ctx, base, r.tableLookup, signer, formats...); err == nil {
			res.NativeTag, res.CompatTag = object.BindReader(res.NativeTag, r).(object.Tag), object.BindReader(res.CompatTag, r.compatNav).(object.Tag)
		}
	}
	return
}

// OpenTranslatingStore wraps store with cross-hash translation on reads and persistence under opts.
func OpenTranslatingStore(ctx context.Context, store object.Store, opts OpenOptions) (*TranslatingStore, error) {
	must(ctx != nil && store != nil)
	tr, err := NewTranslatingReader(ctx, store, ReaderOptions{
		Format:              store.Format(),
		Table:               opts.Table,
		Location:            opts.Location,
		Formats:             opts.Formats,
		UnknownCommitHeader: opts.UnknownCommitHeader,
	})
	return pick(err != nil, nil, &TranslatingStore{TranslatingReader: tr, store: store, lockWaitBound: opts.LockWaitBound}), err
}

// Store returns the underlying [object.Store] wrapped by s.
func (s *TranslatingStore) Store() object.Store { return s.store }

// UnwrapStore returns the underlying [object.Reader] wrapped by s.
func (s *TranslatingStore) UnwrapStore() object.Reader { return s.store }

// ResolvePrefix resolves a hexadecimal prefix against s's native storage format.
func (s *TranslatingStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	must(ctx != nil)
	if err := object.AdmitPrefix(ctx, s.storageFormat, hexPrefix); err != nil {
		return object.ID{}, err
	}
	return s.store.ResolvePrefix(ctx, hexPrefix)
}

// Each invokes fn for every native storage object ID in s.
func (s *TranslatingStore) Each(ctx context.Context, fn func(object.ID) error) error {
	must(ctx != nil && fn != nil)
	return s.store.Each(ctx, fn)
}

// InterceptedCapabilities exposes translation-aware store capability adapters over s.store.
func (s *TranslatingStore) InterceptedCapabilities() []any {
	var caps []any
	if del, ok := object.UnwrapAs[object.Deleter](s.store); ok {
		caps = append(caps, translatingDeleter{s: s, del: del})
	}
	if ss, ok := object.UnwrapAs[shallow.Store](s.store); ok {
		caps = append(caps, translatingShallowStore{s: s, ss: ss})
	} else if src, ok := object.UnwrapAs[shallow.Source](s.store); ok {
		caps = append(caps, translatingShallowSource{src: src})
	}
	if ps, ok := object.UnwrapAs[promisor.Persister](s.store); ok {
		caps = append(caps, translatingPromisorStore{s: s, ps: ps})
	} else if psrc, ok := object.UnwrapAs[promisor.Source](s.store); ok {
		caps = append(caps, translatingPromisorSource{r: s.TranslatingReader, src: psrc})
	} else if pc, ok := object.UnwrapAs[promisor.Checker](s.store); ok {
		caps = append(caps, translatingPromisorChecker{r: s.TranslatingReader, pc: pc})
	}
	if pec, ok := object.UnwrapAs[promisor.EvidenceProvider](s.store); ok {
		caps = append(caps, translatingPromisorEvidence{pec: pec})
	}
	if hasStoredEntrySource(s.store) {
		caps = append(caps, translatingStoredEntrySource{r: s.TranslatingReader})
	}
	pub, hasIdxPub := object.UnwrapAs[pack.IndexedPackPublisher](s.store)
	spub, hasStreamPub := object.UnwrapAs[pack.PackStreamPublisher](s.store)
	switch {
	case hasIdxPub && hasStreamPub:
		caps = append(caps, translatingPackFullPublisher{
			translatingPackPublisher:       translatingPackPublisher{s: s, pub: pub},
			translatingPackStreamPublisher: translatingPackStreamPublisher{s: s, spub: spub},
		})
	case hasIdxPub:
		caps = append(caps, translatingPackPublisher{s: s, pub: pub})
	case hasStreamPub:
		caps = append(caps, translatingPackStreamPublisher{s: s, spub: spub})
	}
	return caps
}

func (d translatingDeleter) Delete(ctx context.Context, ids ...object.ID) error {
	must(ctx != nil)
	for _, id := range ids {
		if err := admitTableID(id, d.s.storageFormat); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return d.del.Delete(ctx, ids...)
}

func (ss translatingShallowStore) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	must(ctx != nil)
	return ss.ss.ShallowBoundary(ctx)
}

func (ss translatingShallowStore) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	must(ctx != nil)
	if err := cmp.Or(shallow.AdmitChangeOptions(ctx, ss.s.storageFormat, opts), errIf(len(opts.Replacement) > 0, &TranslationUnavailableError{ShallowBoundary: slices.Clone(opts.Replacement), Publication: "ChangeShallow", Reason: "non-empty shallow replacement boundary is unavailable while translation is active"})); err != nil {
		return shallow.ChangeResult{}, err
	}
	if len(opts.Objects) > 0 {
		if err := ss.s.TranslateObjects(ctx, opts.Objects...); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	if opts.Persist != nil {
		origPersist := opts.Persist
		opts.Persist = func(ctx context.Context, dst object.Persister) error {
			return origPersist(ctx, translatingPersister{ts: ss.s, dst: dst})
		}
	}
	return ss.ss.ChangeShallow(ctx, opts)
}

func (ps translatingPromisorStore) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	return ps.s.checkIsPromised(ctx, id)
}

func (ps translatingPromisorStore) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	must(ctx != nil)
	return ps.ps.PromisorObjects(ctx)
}

func (ps translatingPromisorStore) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	must(ctx != nil)
	return ps.ps.PromisedIDs(ctx)
}

func (ps translatingPromisorStore) PersistPromisor(ctx context.Context, _ ...object.Object) error {
	must(ctx != nil)
	return cmp.Or(ctx.Err(), error(&TranslationUnavailableError{PromisorProvenance: true, Publication: "PersistPromisor", Reason: "promisor publication is unavailable while translation is active"}))
}

func checkObjectsFormat(want object.Format, objs []object.Object) error {
	for _, o := range objs {
		must(o != nil)
		if o.Format() != want {
			return &object.FormatMismatchError{Expected: want, Actual: o.Format(), ID: o.ID()}
		}
	}
	return nil
}

// TranslateObjects derives and records cross-hash mappings for objs and their
// reachable closure into s.Table() without persisting objs to s.store.
func (s *TranslatingStore) TranslateObjects(ctx context.Context, objs ...object.Object) error {
	must(ctx != nil)
	b, _, err := s.collectObjectBatch(ctx, objs)
	if err != nil {
		return err
	}
	if v := object.ValidatorOf(s.store); v != nil && len(objs) > 0 {
		if err := object.ValidatePersistBatch(ctx, s.storageFormat, s.store, v, objs...); err != nil {
			return err
		}
	}
	return s.deriveAndUnionBatch(ctx, b)
}

func (p translatingPersister) Persist(ctx context.Context, objs ...object.Object) error {
	if err := p.ts.TranslateObjects(ctx, objs...); err != nil {
		return err
	}
	return p.dst.Persist(ctx, objs...)
}

func dualHashBlob(ctx context.Context, storageFormat, compatFormat object.Format, obj object.Object, expectedID, errID object.ID, detail string) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	size, err := obj.Size(ctx)
	if err != nil {
		return object.ID{}, object.AttachSourceErrorID(errID, err)
	}
	rc, err := obj.Open(ctx)
	if err != nil {
		return object.ID{}, object.AttachSourceErrorID(errID, err)
	}
	checked := object.NewCheckedContentStream(ctx, errID, size, rc)
	defer func() { _ = checked.Close() }()

	nativeHasher, err := object.NewObjectHasher(storageFormat, object.KindBlob, size)
	if err != nil {
		return object.ID{}, object.AttachSourceErrorID(errID, err)
	}
	compatHasher, err := object.NewObjectHasher(compatFormat, object.KindBlob, size)
	if err != nil {
		return object.ID{}, object.AttachSourceErrorID(errID, err)
	}
	bufp := dualHashBufPool.Get().(*[32 * 1024]byte)
	defer dualHashBufPool.Put(bufp)
	buf := bufp[:]
	for {
		n, rErr := checked.Read(buf)
		if n > 0 {
			_, _ = nativeHasher.Write(buf[:n])
			_, _ = compatHasher.Write(buf[:n])
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return object.ID{}, rErr
		}
	}
	if cErr := checked.Close(); cErr != nil {
		return object.ID{}, cErr
	}
	nativeSum, err := nativeHasher.SumID()
	if err != nil {
		return object.ID{}, object.AttachSourceErrorID(errID, err)
	}
	if nativeSum != expectedID {
		return object.ID{}, &object.CorruptError{ID: errID, Detail: detail}
	}
	compatSum, err := compatHasher.SumID()
	if err != nil {
		return object.ID{}, object.AttachSourceErrorID(errID, err)
	}
	return compatSum, nil
}

var dualHashBufPool = sync.Pool{
	New: func() any {
		return new([32 * 1024]byte)
	},
}

func (s *TranslatingStore) ownsAuthoritativeObject(obj object.Object) bool {
	if s == nil || obj == nil {
		return false
	}
	return object.HasAuthoritativeReader(obj, func(cur object.Reader) bool {
		return object.SameReader(cur, s) || object.SameReader(cur, s.TranslatingReader) || object.SameReader(cur, s.store)
	})
}

func (s *TranslatingStore) collectObjectBatch(ctx context.Context, objs []object.Object) ([]stagedNativeObject, []object.ID, error) {
	if err := cmp.Or(checkObjectsFormat(s.storageFormat, objs), ctx.Err()); err != nil || len(objs) == 0 {
		return nil, nil, err
	}
	rootSet := make(map[object.ID]bool, len(objs))
	for _, o := range objs {
		rootSet[o.ID()] = true
	}
	var ordered []stagedNativeObject
	var ids []object.ID
	byID := make(map[object.ID]stagedNativeObject)

	verifyAgainstStore := func(obj object.Object) error {
		id := obj.ID()
		if !rootSet[id] && !object.HasInMemoryPayload(obj) && s.ownsAuthoritativeObject(obj) {
			return nil
		}
		heldObj, err := s.store.Object(ctx, id)
		if err != nil {
			return err
		}
		return object.CompareObjects(ctx, s.storageFormat, obj, heldObj, rootSet[id])
	}

	recordObj := func(obj object.Object, alreadyHeld bool) error {
		id := obj.ID()
		if obj.Format() != s.storageFormat || id.Format() != s.storageFormat {
			return &object.FormatMismatchError{Expected: s.storageFormat, Actual: obj.Format(), ID: id}
		}
		if alreadyHeld && !rootSet[id] {
			return verifyAgainstStore(obj)
		}
		var rec stagedNativeObject
		if obj.Kind() == object.KindBlob {
			compatID, err := dualHashBlob(ctx, s.storageFormat, s.compatFormat, obj, id, id, "submitted object content digest disagrees with object id")
			if err != nil {
				return err
			}
			rec = stagedNativeObject{id: id, kind: object.KindBlob, obj: obj, compatID: compatID}
		} else {
			data, err := readAndVerifyNative(ctx, s.storageFormat, obj, id, id, "submitted object content digest disagrees with object id")
			if err != nil {
				return err
			}
			rec = stagedNativeObject{id: id, kind: obj.Kind(), obj: obj, data: data}
		}
		if prev, seen := byID[id]; seen {
			if prev.kind != rec.kind {
				return &object.IDCollisionError{ID: id, ExpectedKind: prev.kind, ActualKind: rec.kind}
			}
			if rec.kind == object.KindBlob {
				if prev.compatID != rec.compatID {
					return &object.IDCollisionError{ID: id, ExpectedKind: prev.kind, ActualKind: rec.kind}
				}
			} else if !bytes.Equal(prev.data, rec.data) {
				return &object.IDCollisionError{ID: id, ExpectedKind: prev.kind, ActualKind: rec.kind}
			}
			return nil
		}
		if alreadyHeld {
			if err := verifyAgainstStore(obj); err != nil {
				return err
			}
		}
		byID[id], ordered, ids = rec, append(ordered, rec), append(ids, id)
		return nil
	}
	err := object.WalkObjectGraph(ctx, s.store, func(u object.Object) error { return recordObj(u, false) }, recordObj, objs...)
	return ordered, ids, err
}

func (s *TranslatingStore) loadVerifiedStoreObject(ctx context.Context, id object.ID) (stagedNativeObject, bool, error) {
	if held, err := s.store.Has(ctx, id); err != nil || !held {
		return stagedNativeObject{}, false, err
	}
	obj, err := s.store.Object(ctx, id)
	if err == nil {
		if obj.Kind() == object.KindBlob {
			if compatID, rErr := dualHashBlob(ctx, s.storageFormat, s.compatFormat, obj, id, id, "stored object content digest disagrees with lookup id"); rErr == nil {
				return stagedNativeObject{id: id, kind: object.KindBlob, obj: obj, compatID: compatID}, true, nil
			} else {
				err = rErr
			}
		} else if data, rErr := readAndVerifyNative(ctx, s.storageFormat, obj, id, id, "stored object content digest disagrees with lookup id"); rErr == nil {
			return stagedNativeObject{id: id, kind: obj.Kind(), obj: obj, data: data}, true, nil
		} else {
			err = rErr
		}
	}
	return stagedNativeObject{}, false, errIf(!errors.Is(err, object.ErrNotFound) && !errors.Is(err, promisor.ErrPromised), err)
}

func (s *TranslatingStore) deriveAndUnionBatch(ctx context.Context, batch []stagedNativeObject) error {
	if len(batch) == 0 {
		return nil
	}
	batchByID := make(map[object.ID]stagedNativeObject, len(batch))
	for _, b := range batch {
		batchByID[b.id] = b
	}
	constants, _ := ConstantPairs(s.storageFormat)
	constantByStorage := map[object.ID]object.ID{
		constants[0].StorageID: constants[0].CompatID,
		constants[1].StorageID: constants[1].CompatID,
	}
	derived, inStack := make(map[object.ID]object.ID, len(batch)), make(map[object.ID]int)
	var stack []object.ID
	var deriveID func(ctx context.Context, rootID, callerID object.ID, callerKind object.Kind, id object.ID, isRoot bool) (object.ID, error)
	deriveID = func(ctx context.Context, rootID, callerID object.ID, callerKind object.Kind, id object.ID, isRoot bool) (object.ID, error) {
		if idx, cyc := inStack[id]; cyc {
			return object.ID{}, &UntranslatableObjectError{ID: rootID, NativeID: callerID, Kind: callerKind, Cycle: append(slices.Clone(stack[idx:]), id), Location: s.table.Location(), Reason: "conversion dependency cycle"}
		}
		if cID := derived[id]; cID.IsSet() {
			return cID, nil
		}
		if !isRoot {
			if cID, ok := constantByStorage[id]; ok {
				return cID, nil
			}
			if cID, err := s.table.LookupStorage(ctx, id); err == nil {
				return cID, nil
			} else if !errors.Is(err, ErrUnmappedID) {
				return object.ID{}, err
			}
		}
		item, ok := batchByID[id]
		if !ok {
			var err error
			if item, ok, err = s.loadVerifiedStoreObject(ctx, id); err != nil || !ok {
				return object.ID{}, cmp.Or(err, error(&UnmappedIDError{ID: id, RequestedID: rootID, NativeID: callerID, DependencyID: id, TargetFormat: s.compatFormat, Location: s.table.Location()}))
			}
		}
		if item.kind == object.KindBlob && item.compatID.IsSet() {
			derived[id] = item.compatID
			return item.compatID, nil
		}
		inStack[id], stack = len(stack), append(stack, id)
		defer func() { stack = stack[:len(stack)-1]; delete(inStack, id) }()
		convRes, err := ConvertObjectWithOptions(ctx, item.kind, item.data, s.storageFormat, s.compatFormat, func(ctx context.Context, depID object.ID, _ object.Format) (object.ID, error) {
			return deriveID(ctx, rootID, item.id, item.kind, depID, false)
		}, s.convOpts)
		if err != nil {
			return object.ID{}, AttachUntranslatableErrorInfo(item.id, item.id, s.table.Location(), err)
		}
		derived[id] = convRes.ID
		return convRes.ID, nil
	}
	for _, item := range batch {
		if _, err := deriveID(ctx, item.id, item.id, item.kind, item.id, true); err != nil {
			return err
		}
	}
	newPairs := make([]Pair, 0, len(derived))
	for sID, cID := range derived {
		newPairs = append(newPairs, Pair{StorageID: sID, CompatID: cID})
	}
	validated, err := ValidatePairs(s.storageFormat, s.compatFormat, newPairs, s.table.Location())
	if err != nil {
		return err
	}
	if s.lockWaitBound != 0 {
		if bp, ok := s.table.(boundedPairPutter); ok {
			return bp.PutPairsWithWait(ctx, s.lockWaitBound, validated...)
		}
	}
	return s.table.PutPairs(ctx, validated...)
}

// Persist derives cross-hash mappings for objs and their reachable closure and persists them to s.store.
func (s *TranslatingStore) Persist(ctx context.Context, objs ...object.Object) error {
	must(ctx != nil)
	if err := s.TranslateObjects(ctx, objs...); err != nil || len(objs) == 0 {
		return err
	}
	return s.store.Persist(ctx, objs...)
}
