package object

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
)

const streamCompareChunkBytes = 32 * 1024

type checkedContentStream struct {
	ctx                                          context.Context
	id                                           ID
	declaredSize, readSoFar                      uint64
	rc                                           io.ReadCloser
	eofReached, closedByCaller, underlyingClosed bool
	closeErr                                     error
}

type verifyingContent struct {
	format     Format
	kind       Kind
	expectedID ID
	base       Content
}

type verifyingStream struct {
	expectedID ID
	rc         io.ReadCloser
	hasher     *RawHasher
}

type verifyingReader struct {
	ReaderDecorator
}

// NewCheckedContentStream wraps rc to enforce that exactly declaredSize bytes
// are yielded before EOF, closing rc on EOF, error, or cancellation and
// attaching id to source errors.
func NewCheckedContentStream(ctx context.Context, id ID, declaredSize uint64, rc io.ReadCloser) io.ReadCloser {
	if ctx == nil {
		panic("object: nil context.Context is misuse")
	}
	if rc == nil {
		panic("object: nil io.ReadCloser is misuse")
	}
	return &checkedContentStream{ctx: ctx, id: id, declaredSize: declaredSize, rc: rc}
}

func (s *checkedContentStream) closeUnderlying() error {
	if !s.underlyingClosed {
		s.underlyingClosed = true
		s.closeErr = AttachSourceErrorID(s.id, s.rc.Close())
	}
	return s.closeErr
}

func (s *checkedContentStream) fail(err error) (int, error) {
	return 0, errors.Join(err, s.closeUnderlying())
}

func (s *checkedContentStream) Read(p []byte) (int, error) {
	if s.closedByCaller {
		return 0, fs.ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		_ = s.closeUnderlying()
		return 0, err
	}
	if s.eofReached {
		return 0, io.EOF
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
	n, err := s.rc.Read(req)
	if n < 0 || n > len(req) {
		return s.fail(&InvalidContentReadError{Count: n, BufferSize: len(req)})
	}
	if remaining == 0 && n > 0 {
		return s.fail(&CorruptError{ID: s.id})
	}
	s.readSoFar += uint64(n)
	if err == io.EOF {
		if s.readSoFar < s.declaredSize {
			return s.fail(&CorruptError{ID: s.id})
		}
		if cErr := s.closeUnderlying(); cErr != nil {
			return n, cErr
		}
		s.eofReached = true
		return n, io.EOF
	}
	if err != nil {
		return s.fail(AttachSourceErrorID(s.id, err))
	}
	return n, nil
}

func (s *checkedContentStream) Close() error {
	s.closedByCaller = true
	return s.closeUnderlying()
}

// NewObjectHasher validates kind and size, writes the canonical
// "<kind> <size>\x00" Git object header to a new RawHasher for format, and
// returns the initialized hasher.
func NewObjectHasher(format Format, kind Kind, size uint64) (*RawHasher, error) {
	header, err := FormatObjectHeader(kind, size)
	if err != nil {
		return nil, err
	}
	hasher, err := NewRawHasher(format)
	if err != nil {
		return nil, err
	}
	_, _ = hasher.Write(header)
	return hasher, nil
}

// VerifyObjectDigest streams obj through NewCheckedContentStream and
// NewObjectHasher, returning (false, false, nil) when !isRoot and Size or Open
// fails with [ErrNotFound], or (true, computed == obj.ID(), nil) once the
// stream completes.
func VerifyObjectDigest(ctx context.Context, format Format, obj Object, isRoot bool) (present bool, match bool, err error) {
	if ctx == nil {
		panic("object: nil context.Context is misuse")
	}
	if obj == nil {
		panic("object: nil Object in VerifyObjectDigest is misuse")
	}
	id, kind := obj.ID(), obj.Kind()
	if err := ctx.Err(); err != nil {
		return false, false, AttachSourceErrorID(id, err)
	}
	rc, size, err := OpenContentSized(ctx, obj)
	if err != nil {
		if !isRoot && errors.Is(err, ErrNotFound) {
			return false, false, nil
		}
		return false, false, AttachSourceErrorID(id, err)
	}
	checked := NewCheckedContentStream(ctx, id, size, rc)
	defer func() { _ = checked.Close() }()

	hasher, err := NewObjectHasher(format, kind, size)
	if err != nil {
		return false, false, AttachSourceErrorID(id, err)
	}
	var buf [streamCompareChunkBytes]byte
	for {
		if err := ctx.Err(); err != nil {
			return false, false, AttachSourceErrorID(id, err)
		}
		n, rErr := checked.Read(buf[:])
		if n > 0 {
			_, _ = hasher.Write(buf[:n])
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return false, false, AttachSourceErrorID(id, rErr)
		}
	}
	if err := checked.Close(); err != nil {
		return false, false, AttachSourceErrorID(id, err)
	}
	computedID, err := hasher.SumID()
	if err != nil {
		return false, false, AttachSourceErrorID(id, err)
	}
	return true, computedID == id, nil
}

// CompareObjectWithReader verifies that incoming's streaming digest under
// format matches incoming.ID() while comparing its kind, size, and payload
// bytes against expectedKind, expectedSize, and openExpected.
func CompareObjectWithReader(
	ctx context.Context,
	format Format,
	incoming Object,
	isRoot bool,
	expectedKind Kind,
	expectedSize uint64,
	openExpected func() (io.ReadCloser, error),
) error {
	if ctx == nil {
		panic("object: nil context.Context is misuse")
	}
	if incoming == nil {
		panic("object: nil Object in CompareObjectWithReader is misuse")
	}
	if openExpected == nil {
		panic("object: nil openExpected in CompareObjectWithReader is misuse")
	}
	id, kind := incoming.ID(), incoming.Kind()
	if err := ctx.Err(); err != nil {
		return AttachSourceErrorID(id, err)
	}
	inRC, inSize, err := OpenContentSized(ctx, incoming)
	if err != nil {
		if !isRoot && errors.Is(err, ErrNotFound) {
			return nil
		}
		return AttachSourceErrorID(id, err)
	}
	inStream := NewCheckedContentStream(ctx, id, inSize, inRC)
	defer func() { _ = inStream.Close() }()

	expRC, err := openExpected()
	if err != nil {
		if !isRoot && errors.Is(err, ErrNotFound) {
			return nil
		}
		return AttachSourceErrorID(id, err)
	}
	defer func() { _ = expRC.Close() }()

	hasher, err := NewObjectHasher(format, kind, inSize)
	if err != nil {
		return AttachSourceErrorID(id, err)
	}
	equal := kind == expectedKind && inSize == expectedSize
	var inBuf, expBuf [streamCompareChunkBytes]byte
	for {
		if err := ctx.Err(); err != nil {
			return AttachSourceErrorID(id, err)
		}
		n, rErr := inStream.Read(inBuf[:])
		if n > 0 {
			_, _ = hasher.Write(inBuf[:n])
			if equal {
				if _, eErr := io.ReadFull(expRC, expBuf[:n]); eErr != nil {
					if errors.Is(eErr, io.EOF) || errors.Is(eErr, io.ErrUnexpectedEOF) {
						equal = false
					} else {
						return AttachSourceErrorID(id, eErr)
					}
				} else if !bytes.Equal(inBuf[:n], expBuf[:n]) {
					equal = false
				}
			}
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return AttachSourceErrorID(id, rErr)
		}
	}
	if err := inStream.Close(); err != nil {
		return AttachSourceErrorID(id, err)
	}
	if equal {
		var extra [1]byte
		if _, extraErr := io.ReadFull(expRC, extra[:]); extraErr == nil {
			equal = false
		} else if !errors.Is(extraErr, io.EOF) {
			return AttachSourceErrorID(id, extraErr)
		}
		if err := expRC.Close(); err != nil {
			return AttachSourceErrorID(id, err)
		}
	}
	computedID, err := hasher.SumID()
	if err != nil {
		return AttachSourceErrorID(id, err)
	}
	if !equal {
		return &IDCollisionError{ID: id, ExpectedKind: expectedKind, ActualKind: kind}
	}
	if computedID != id {
		return &CorruptError{ID: id, Detail: "persisted object digest mismatch"}
	}
	return nil
}

// CompareObjects verifies incoming's streaming digest under format while
// comparing its kind, size, and payload bytes against expected.
func CompareObjects(ctx context.Context, format Format, incoming, expected Object, isRoot bool) error {
	if ctx == nil {
		panic("object: nil context.Context is misuse")
	}
	if incoming == nil || expected == nil {
		panic("object: nil Object in CompareObjects is misuse")
	}
	id := incoming.ID()
	if err := ctx.Err(); err != nil {
		return AttachSourceErrorID(id, err)
	}
	expSize, err := expected.Size(ctx)
	if err != nil {
		if !isRoot && errors.Is(err, ErrNotFound) {
			return nil
		}
		return AttachSourceErrorID(id, err)
	}
	return CompareObjectWithReader(ctx, format, incoming, isRoot, expected.Kind(), expSize, func() (io.ReadCloser, error) {
		rc, oErr := expected.Open(ctx)
		if oErr != nil {
			return nil, oErr
		}
		return NewCheckedContentStream(ctx, id, expSize, rc), nil
	})
}

// ComparePayloads compares expectedKind vs actualKind and streams exactly size
// bytes from actual and expected, returning IDCollisionError on kind, length,
// or byte mismatch.
func ComparePayloads(ctx context.Context, id ID, expectedKind, actualKind Kind, size uint64, actual, expected io.Reader) error {
	if ctx == nil {
		panic("object: nil context.Context is misuse")
	}
	if actual == nil || expected == nil {
		panic("object: nil io.Reader in ComparePayloads is misuse")
	}
	if err := ctx.Err(); err != nil {
		return AttachSourceErrorID(id, err)
	}
	if expectedKind != actualKind {
		return &IDCollisionError{ID: id, ExpectedKind: expectedKind, ActualKind: actualKind}
	}
	var bufA, bufB [streamCompareChunkBytes]byte
	for remaining := size; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return AttachSourceErrorID(id, err)
		}
		req := int(min(remaining, uint64(len(bufA))))
		n, aErr := io.ReadFull(actual, bufA[:req])
		if aErr != nil && !errors.Is(aErr, io.EOF) && !errors.Is(aErr, io.ErrUnexpectedEOF) {
			return AttachSourceErrorID(id, aErr)
		}
		m, eErr := io.ReadFull(expected, bufB[:req])
		if eErr != nil && !errors.Is(eErr, io.EOF) && !errors.Is(eErr, io.ErrUnexpectedEOF) {
			return AttachSourceErrorID(id, eErr)
		}
		if n != req || m != req || !bytes.Equal(bufA[:req], bufB[:req]) {
			return &IDCollisionError{ID: id, ExpectedKind: expectedKind, ActualKind: actualKind}
		}
		remaining -= uint64(req)
	}
	var extra [1]byte
	if _, extraErr := io.ReadFull(actual, extra[:]); extraErr == nil {
		return &IDCollisionError{ID: id, ExpectedKind: expectedKind, ActualKind: actualKind}
	} else if !errors.Is(extraErr, io.EOF) {
		return AttachSourceErrorID(id, extraErr)
	}
	if _, extraErr := io.ReadFull(expected, extra[:]); extraErr == nil {
		return &IDCollisionError{ID: id, ExpectedKind: expectedKind, ActualKind: actualKind}
	} else if !errors.Is(extraErr, io.EOF) {
		return AttachSourceErrorID(id, extraErr)
	}
	return nil
}

// NewVerifyingContent wraps base so that reading to EOF verifies both the
// declared size and the canonical Git object hash expectedID under format and kind.
func NewVerifyingContent(format Format, kind Kind, expectedID ID, base Content) Content {
	if base == nil {
		panic("object: nil Content in NewVerifyingContent is misuse")
	}
	return &verifyingContent{format: format, kind: kind, expectedID: expectedID, base: base}
}

func (c *verifyingContent) Size(ctx context.Context) (uint64, error) {
	sz, err := c.base.Size(ctx)
	return sz, AttachSourceErrorID(c.expectedID, err)
}

func (c *verifyingContent) Open(ctx context.Context) (io.ReadCloser, error) {
	rc, _, err := c.OpenSized(ctx)
	return rc, err
}

func (c *verifyingContent) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	rc, uSize, err := OpenContentSized(ctx, c.base)
	if err != nil {
		return nil, 0, AttachSourceErrorID(c.expectedID, err)
	}
	hasher, err := NewObjectHasher(c.format, c.kind, uSize)
	if err != nil {
		_ = rc.Close()
		return nil, 0, AttachSourceErrorID(c.expectedID, err)
	}
	checked := NewCheckedContentStream(ctx, c.expectedID, uSize, rc)
	return &verifyingStream{expectedID: c.expectedID, rc: checked, hasher: hasher}, uSize, nil
}

func (s *verifyingStream) Read(p []byte) (int, error) {
	n, err := s.rc.Read(p)
	_, _ = s.hasher.Write(p[:n])
	if err == io.EOF {
		actualID, hErr := s.hasher.SumID()
		if hErr != nil {
			return 0, AttachSourceErrorID(s.expectedID, hErr)
		}
		if actualID != s.expectedID {
			return 0, &CorruptError{ID: s.expectedID}
		}
	}
	return n, err
}

func (s *verifyingStream) Close() error { return s.rc.Close() }

// NewVerifyingReader decorates r so every opened object stream verifies its
// declared byte length and canonical Git object digest at EOF.
func NewVerifyingReader(r Reader) Reader {
	if r == nil {
		panic("object: nil Reader in NewVerifyingReader is misuse")
	}
	return &verifyingReader{ReaderDecorator: ReaderDecorator{Base: r}}
}

func (vr *verifyingReader) IsVerifyingReader() bool { return true }

func (vr *verifyingReader) CapabilityRestrictions() CapabilityRestriction {
	return RestrictConcrete | RestrictRawPackAccess
}

func (vr *verifyingReader) Object(ctx context.Context, id ID) (Object, error) {
	obj, err := vr.Base.Object(ctx, id)
	if err != nil {
		return nil, AttachSourceErrorID(id, err)
	}
	return NewLazyObject(obj.ID(), obj.Kind(), NewVerifyingContent(obj.Format(), obj.Kind(), obj.ID(), obj), vr)
}
