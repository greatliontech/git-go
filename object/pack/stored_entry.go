package pack

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"reflect"

	"github.com/greatliontech/git-go/object"
)

type (
	// EntryPin tracks an active read pin on a stored pack entry.
	EntryPin interface {
		PackID() string
		ObjectID() object.ID
		Valid() bool
		Release() error
	}
	// StoredEntry describes a raw zlib-compressed pack entry available for direct reuse during pack writing.
	StoredEntry struct {
		ID                                           object.ID
		SourcePackID                                 string
		IsDelta                                      bool
		Kind                                         object.Kind
		ObjectSize, UncompressedSize, CompressedSize uint64
		BaseID                                       object.ID
		Checksum                                     uint32
		Stream                                       io.ReadCloser
		Pin                                          EntryPin
	}
	// StoredEntrySource is implemented by pack-backed object readers that support raw pack-entry reuse.
	StoredEntrySource interface {
		object.Formatter
		ReadStoredEntry(ctx context.Context, id object.ID) (StoredEntry, bool, error)
	}
	checkedEntryStream struct {
		ctx                                          context.Context
		id                                           object.ID
		compressedSize, readSoFar                    uint64
		pin                                          EntryPin
		verifyHooks                                  []func() error
		rc                                           io.ReadCloser
		eofReached, closedByCaller, underlyingClosed bool
		failedErr, closeErr                          error
	}
)

// Close closes e.Stream and releases e.Pin when present.
func (e *StoredEntry) Close() error {
	if e == nil {
		return nil
	}
	var err error
	if e.Stream != nil {
		err = e.Stream.Close()
	}
	if e.Pin != nil {
		err = errors.Join(err, e.Pin.Release())
	}
	return err
}

// AdmitStoredEntryLookup validates expectedFormat, id, and context cancellation for ReadStoredEntry.
func AdmitStoredEntryLookup(ctx context.Context, expectedFormat object.Format, id object.ID) error {
	if !expectedFormat.Valid() {
		return &object.InvalidIDError{Format: expectedFormat}
	}
	if id.IsSet() && id.Format() != expectedFormat {
		return &object.FormatMismatchError{Expected: expectedFormat, Actual: id.Format(), ID: id}
	}
	if !id.IsSet() || id.IsNull() {
		return &object.MissingObjectError{ID: id}
	}
	return checkContext(ctx)
}

const maxStoredEntryUnwrapDepth = 64

// ReadStoredEntry queries src (unwrapping decorators and union stores as needed) for a reusable raw pack entry.
func ReadStoredEntry(ctx context.Context, src object.Reader, id object.ID) (StoredEntry, bool, error) {
	if src == nil {
		panic("pack: nil Reader in ReadStoredEntry is misuse")
	}
	if f, ok := object.UnwrapAs[object.Formatter](src); ok && f.Format().Valid() {
		if err := AdmitStoredEntryLookup(ctx, f.Format(), id); err != nil {
			return StoredEntry{}, false, err
		}
	} else {
		if !id.IsSet() || id.IsNull() {
			return StoredEntry{}, false, &object.MissingObjectError{ID: id}
		}
		if err := checkContext(ctx); err != nil {
			return StoredEntry{}, false, err
		}
	}
	entry, available, err := readStoredEntryBounded(ctx, src, id, 0)
	populateSourcePackID(&entry, available)
	return entry, available, err
}

func populateSourcePackID(entry *StoredEntry, available bool) {
	if available && entry.SourcePackID == "" && entry.Pin != nil {
		entry.SourcePackID = entry.Pin.PackID()
	}
}

func readStoredEntryBounded(ctx context.Context, src object.Reader, id object.ID, depth int) (StoredEntry, bool, error) {
	if depth > maxStoredEntryUnwrapDepth {
		obj, err := src.Object(ctx, id)
		if err != nil {
			return StoredEntry{}, false, object.AttachSourceErrorID(id, err)
		}
		_, err = obj.Size(ctx)
		return StoredEntry{}, false, object.AttachSourceErrorID(id, err)
	}
	if vr, ok := src.(interface {
		IsVerifyingReader() bool
		UnwrapStore() object.Reader
	}); ok && vr.IsVerifyingReader() {
		inner := vr.UnwrapStore()
		if inner == nil || object.SameReader(inner, src) {
			obj, err := src.Object(ctx, id)
			if err != nil {
				return StoredEntry{}, false, object.AttachSourceErrorID(id, err)
			}
			_, err = obj.Size(ctx)
			return StoredEntry{}, false, object.AttachSourceErrorID(id, err)
		}
		entry, available, err := readStoredEntryBounded(ctx, inner, id, depth+1)
		if err != nil {
			return StoredEntry{}, false, object.AttachSourceErrorID(id, err)
		}
		if !available {
			obj, oErr := src.Object(ctx, id)
			if oErr != nil {
				return StoredEntry{}, false, object.AttachSourceErrorID(id, oErr)
			}
			uSize, szErr := obj.Size(ctx)
			if szErr != nil {
				return StoredEntry{}, false, object.AttachSourceErrorID(id, szErr)
			}
			_, hdrErr := object.FormatObjectHeader(obj.Kind(), uSize)
			return StoredEntry{}, false, object.AttachSourceErrorID(id, hdrErr)
		}
		if _, hErr := object.FormatObjectHeader(entry.Kind, entry.ObjectSize); hErr != nil {
			_ = entry.Close()
			return StoredEntry{}, false, object.AttachSourceErrorID(id, hErr)
		}
		verifyReconstructed := func() error {
			obj, oErr := src.Object(ctx, id)
			if oErr != nil {
				return object.AttachSourceErrorID(id, oErr)
			}
			rc, openErr := obj.Open(ctx)
			if openErr != nil {
				return object.AttachSourceErrorID(id, openErr)
			}
			defer func() { _ = rc.Close() }()
			_, copyErr := io.Copy(io.Discard, rc)
			return object.AttachSourceErrorID(id, copyErr)
		}
		if cs, ok := entry.Stream.(*checkedEntryStream); ok {
			cs.addVerifyHook(verifyReconstructed)
		} else {
			entry.Stream = NewCheckedEntryStream(ctx, id, entry.CompressedSize, entry.Pin, verifyReconstructed, entry.Stream)
		}
		populateSourcePackID(&entry, true)
		return entry, true, nil
	}
	if srs, ok := src.(interface {
		ResolveStoredEntrySource(ctx context.Context, id object.ID) (object.Reader, bool, error)
	}); ok {
		delegate, allowReuse, err := srs.ResolveStoredEntrySource(ctx, id)
		if err != nil {
			return StoredEntry{}, false, object.AttachSourceErrorID(id, err)
		}
		if !allowReuse || delegate == nil || object.SameReader(delegate, src) {
			return StoredEntry{}, false, nil
		}
		return readStoredEntryBounded(ctx, delegate, id, depth+1)
	}
	if ses, ok := src.(StoredEntrySource); ok {
		entry, available, err := ses.ReadStoredEntry(ctx, id)
		populateSourcePackID(&entry, available && err == nil)
		return entry, available, object.AttachSourceErrorID(id, err)
	}
	const accelMask = object.RestrictRawPackAccess | object.RestrictAccelerators | object.RestrictAll
	if gci, ok := src.(object.GuardedCapabilityInterceptor); ok {
		for _, gc := range gci.GuardedInterceptedCapabilities() {
			val, mask := object.UnwrapGuardedCapability(gc)
			if val == nil || mask&accelMask != 0 {
				continue
			}
			if ses, ok := val.(StoredEntrySource); ok {
				entry, available, err := ses.ReadStoredEntry(ctx, id)
				populateSourcePackID(&entry, available && err == nil)
				return entry, available, object.AttachSourceErrorID(id, err)
			}
		}
	} else if ci, ok := src.(object.CapabilityInterceptor); ok {
		for _, capVal := range ci.InterceptedCapabilities() {
			val, mask := object.UnwrapGuardedCapability(capVal)
			if val == nil || mask&accelMask != 0 {
				continue
			}
			if ses, ok := val.(StoredEntrySource); ok {
				entry, available, err := ses.ReadStoredEntry(ctx, id)
				populateSourcePackID(&entry, available && err == nil)
				return entry, available, object.AttachSourceErrorID(id, err)
			}
		}
	}
	allowUnwrap := true
	if cr, hasRestrictor := src.(object.CapabilityRestrictor); hasRestrictor {
		if cr.CapabilityRestrictions()&accelMask != 0 {
			allowUnwrap = false
		}
	}
	if allowUnwrap {
		if au, ok := src.(object.AnyUnwrapper); ok {
			if next, ok := au.UnwrapDecorator().(object.Reader); ok && next != nil && !object.SameReader(next, src) {
				return readStoredEntryBounded(ctx, next, id, depth+1)
			}
		}
		var (
			members   []object.Reader
			isMulti   bool
			memberErr error
		)
		if cmu, ok := src.(object.ContextMemberReaderProvider); ok {
			isMulti = true
			members, memberErr = cmu.MemberReadersContext(ctx)
		} else if mu, ok := src.(object.MemberReaderProvider); ok {
			isMulti = true
			members = mu.MemberReaders()
		}
		if isMulti {
			if memberErr != nil {
				return StoredEntry{}, false, object.AttachSourceErrorID(id, memberErr)
			}
			var errs []error
			foundUnavailable := false
			for _, m := range members {
				if m == nil {
					continue
				}
				entry, available, err := readStoredEntryBounded(ctx, m, id, depth+1)
				if err != nil {
					if isContextErr(err) {
						return StoredEntry{}, false, err
					}
					if !foundUnavailable {
						errs = append(errs, err)
					}
					continue
				}
				if available {
					populateSourcePackID(&entry, true)
					return entry, true, nil
				}
				foundUnavailable = true
			}
			if foundUnavailable {
				return StoredEntry{}, false, nil
			}
			for _, err := range errs {
				if isContextErr(err) {
					return StoredEntry{}, false, err
				}
			}
			for _, err := range errs {
				if !errors.Is(err, object.ErrNotFound) {
					return StoredEntry{}, false, object.AttachSourceErrorID(id, err)
				}
			}
			return StoredEntry{}, false, &object.MissingObjectError{ID: id}
		}
		if u, ok := src.(object.StoreUnwrapper); ok {
			if inner := u.UnwrapStore(); inner != nil && !object.SameReader(inner, src) {
				return readStoredEntryBounded(ctx, inner, id, depth+1)
			}
		}
	}
	obj, err := src.Object(ctx, id)
	if err != nil {
		return StoredEntry{}, false, object.AttachSourceErrorID(id, err)
	}
	_, err = obj.Size(ctx)
	return StoredEntry{}, false, object.AttachSourceErrorID(id, err)
}

// NewCheckedEntryStream wraps rc with compressed-length, pin-validity, and EOF verification checks.
func NewCheckedEntryStream(ctx context.Context, id object.ID, compressedSize uint64, pin EntryPin, verifyOnEOF func() error, rc io.ReadCloser) io.ReadCloser {
	if ctx == nil {
		panic("pack: nil context.Context is misuse")
	}
	if rc == nil {
		panic("pack: nil io.ReadCloser is misuse")
	}
	var hooks []func() error
	if verifyOnEOF != nil {
		hooks = append(hooks, verifyOnEOF)
	}
	return &checkedEntryStream{ctx: ctx, id: id, compressedSize: compressedSize, pin: pin, verifyHooks: hooks, rc: rc}
}

func (s *checkedEntryStream) addVerifyHook(fn func() error) {
	if fn != nil {
		s.verifyHooks = append(s.verifyHooks, fn)
	}
}

func (s *checkedEntryStream) closeUnderlying() error {
	if !s.underlyingClosed {
		s.underlyingClosed = true
		cErr := object.AttachSourceErrorID(s.id, s.rc.Close())
		var pErr error
		if s.pin != nil {
			pErr = object.AttachSourceErrorID(s.id, s.pin.Release())
		}
		s.closeErr = errors.Join(cErr, pErr)
	}
	return s.closeErr
}

func (s *checkedEntryStream) fail(err error) (int, error) {
	s.failedErr = errors.Join(err, s.closeUnderlying())
	return 0, s.failedErr
}

func (s *checkedEntryStream) Read(p []byte) (int, error) {
	if s.closedByCaller {
		return 0, fs.ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		_ = s.closeUnderlying()
		s.failedErr = err
		return 0, s.failedErr
	}
	if s.failedErr != nil {
		return 0, s.failedErr
	}
	if s.eofReached {
		return 0, io.EOF
	}
	if s.pin != nil && !s.pin.Valid() {
		_ = s.closeUnderlying()
		s.failedErr = &StalePinError{ID: s.id, Reason: "pinned stored form is no longer kept"}
		return 0, s.failedErr
	}
	if len(p) == 0 {
		return 0, nil
	}
	remaining := s.compressedSize - s.readSoFar
	reqLen := max(min(uint64(len(p)), remaining), 1)
	if remaining > 0 {
		reqLen = min(uint64(len(p)), remaining)
	}
	req := p[:reqLen]
	n, err := s.rc.Read(req)
	if n < 0 || n > len(req) {
		return s.fail(&object.InvalidContentReadError{Count: n, BufferSize: len(req)})
	}
	if s.pin != nil && !s.pin.Valid() {
		return s.fail(&StalePinError{ID: s.id, Reason: "pinned stored form is no longer kept"})
	}
	if remaining == 0 && n > 0 {
		return s.fail(&object.CorruptError{ID: s.id, Detail: "entry stream exceeded declared compressed size"})
	}
	s.readSoFar += uint64(n)
	if s.readSoFar == s.compressedSize && err == nil && n > 0 {
		var probe [1]byte
		pn, pErr := s.rc.Read(probe[:])
		if pn < 0 || pn > 1 {
			return s.fail(&object.InvalidContentReadError{Count: pn, BufferSize: 1})
		}
		if pn > 0 {
			return s.fail(&object.CorruptError{ID: s.id, Detail: "entry stream exceeded declared compressed size"})
		}
		err = pErr
	}
	if err == io.EOF {
		if s.readSoFar < s.compressedSize {
			return s.fail(&object.CorruptError{ID: s.id, Detail: "entry stream ended before declared compressed size"})
		}
		for _, hook := range s.verifyHooks {
			if vErr := hook(); vErr != nil {
				return s.fail(object.AttachSourceErrorID(s.id, vErr))
			}
		}
		if cErr := s.closeUnderlying(); cErr != nil {
			s.failedErr = cErr
			return n, cErr
		}
		s.eofReached = true
		return n, io.EOF
	}
	if err != nil {
		return s.fail(object.AttachSourceErrorID(s.id, err))
	}
	return n, nil
}

func (s *checkedEntryStream) Close() error {
	s.closedByCaller = true
	return s.closeUnderlying()
}

// UnwrapEntryStream returns the underlying raw entry stream wrapped by s.
func (s *checkedEntryStream) UnwrapEntryStream() io.ReadCloser {
	return s.rc
}

func isCRCVerifiedStream(r io.Reader) bool {
	cur := r
	for range maxStoredEntryUnwrapDepth {
		if cur == nil {
			return false
		}
		if v, ok := cur.(interface{ isCRCVerifiedEntryStream() bool }); ok && v.isCRCVerifiedEntryStream() {
			return true
		}
		u, ok := cur.(interface{ UnwrapEntryStream() io.ReadCloser })
		if !ok {
			return false
		}
		next := u.UnwrapEntryStream()
		if next == nil || sameStream(next, cur) {
			return false
		}
		cur = next
	}
	return false
}

func sameStream(a, b io.Reader) bool {
	if a == nil || b == nil {
		return false
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}
