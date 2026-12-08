package diff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/greatliontech/git-go/object"
)

// BinaryMode represents a tristate binary classification setting.
type BinaryMode int8

const (
	// BinaryAuto (the zero value) defers to automatic size + NUL-byte
	// classification.
	BinaryAuto BinaryMode = 0
	// BinaryText (-1) forces text treatment.
	BinaryText BinaryMode = -1
	// BinaryBinary (1) forces binary treatment.
	BinaryBinary BinaryMode = 1
)

const (
	// DefaultBinarySizeThreshold is the default 512 MiB (536,870,912-byte) size
	// threshold for automatic binary classification.
	DefaultBinarySizeThreshold int64 = 512 * 1024 * 1024

	// BinaryPrefixScanLen is the 8,000-byte initial prefix length inspected for NUL
	// bytes during automatic binary classification.
	BinaryPrefixScanLen = 8000
)

// BinaryClassifier determines whether automatic content of the given original
// byte size and initial prefix (up to BinaryPrefixScanLen bytes) is binary.
type BinaryClassifier interface {
	IsBinary(ctx context.Context, size uint64, prefix []byte) (bool, error)
}

// BinaryClassifierFunc adapts an ordinary function to BinaryClassifier.
type BinaryClassifierFunc func(ctx context.Context, size uint64, prefix []byte) (bool, error)

// IsBinary implements BinaryClassifier.
func (f BinaryClassifierFunc) IsBinary(ctx context.Context, size uint64, prefix []byte) (bool, error) {
	if f == nil {
		return false, nil
	}
	return f(ctx, size, prefix)
}

type gitBinaryClassifier struct {
	threshold uint64
}

// GitBinaryClassifier returns Git's automatic binary classifier for the given
// size threshold in bytes: content strictly above threshold is binary, equality
// is admitted to the NUL test (so threshold == 0 classifies every nonempty
// input as binary and empty input as text), and any NUL byte within the first
// min(len(prefix), 8000) bytes classifies the content as binary.
func GitBinaryClassifier(threshold int64) BinaryClassifier {
	var t uint64
	if threshold > 0 {
		t = uint64(threshold)
	}
	return gitBinaryClassifier{threshold: t}
}

func (c gitBinaryClassifier) IsBinary(ctx context.Context, size uint64, prefix []byte) (bool, error) {
	if ctx == nil {
		panic("diff: nil context.Context in GitBinaryClassifier.IsBinary is misuse")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if size > c.threshold {
		return true, nil
	}
	scan := prefix
	if len(scan) > BinaryPrefixScanLen {
		scan = scan[:BinaryPrefixScanLen]
	}
	return bytes.IndexByte(scan, 0) >= 0, nil
}

// SideSizer obtains the original byte size of a Side without reading its
// content stream.
type SideSizer interface {
	Size(ctx context.Context, side Side) (uint64, error)
}

// SideReader reads the full content bytes of a Side.
type SideReader interface {
	Read(ctx context.Context, side Side) ([]byte, error)
}

// SideOpener is an optional streaming capability on [ContentSource] opening a
// byte stream and returning the declared original byte size of a [Side] so
// automatic binary classification can peek the initial 8,000 bytes without
// buffering the full stream into memory.
type SideOpener interface {
	Open(ctx context.Context, side Side) (rc io.ReadCloser, size uint64, err error)
}

// ContentSource provides blob sizes and content bytes for similarity scoring,
// rewrite breaking, content search, diffstat/dirstat, whitespace checking, and
// patch construction.
type ContentSource interface {
	SideSizer
	SideReader
}

const maxContentSourceUnwrapDepth = 64

// ContentSourceUnwrapper is implemented by [ContentSource] decorators that wrap
// an underlying [ContentSource] while preserving optional capabilities
// discoverable via [UnwrapContentSourceAs].
type ContentSourceUnwrapper interface {
	UnwrapContentSource() ContentSource
}

// UnwrapContentSourceAs traverses [ContentSourceUnwrapper] decorators up to a
// bounded depth to discover an optional capability T on src.
func UnwrapContentSourceAs[T any](src ContentSource) (T, bool) {
	return unwrapContentSourceBounded[T](src, 0)
}

func unwrapContentSourceBounded[T any](src ContentSource, depth int) (T, bool) {
	var zero T
	if src == nil || depth > maxContentSourceUnwrapDepth {
		return zero, false
	}
	if matched, ok := src.(T); ok {
		return matched, true
	}
	if u, ok := src.(ContentSourceUnwrapper); ok {
		if next := u.UnwrapContentSource(); next != nil {
			return unwrapContentSourceBounded[T](next, depth+1)
		}
	}
	return zero, false
}

type sideDirectionKey struct{}

// WithSideDirection returns a derived context recording whether the side being
// accessed via a [ContentSource] is the new/postimage side (isNew == true) or
// the old/preimage side (isNew == false). Side loaders set this so composite
// sources (such as worktree vs. index overlays) can disambiguate old and new
// sides that share identical paths, modes, and absent/zero object IDs.
func WithSideDirection(ctx context.Context, isNew bool) context.Context {
	if ctx == nil {
		panic("diff: nil context.Context in WithSideDirection is misuse")
	}
	return context.WithValue(ctx, sideDirectionKey{}, isNew)
}

// SideDirection reports the old/new side direction attached to ctx by
// [WithSideDirection], if present.
func SideDirection(ctx context.Context) (isNew bool, ok bool) {
	if ctx == nil {
		panic("diff: nil context.Context in SideDirection is misuse")
	}
	v, has := ctx.Value(sideDirectionKey{}).(bool)
	return v, has
}

// FuncContentSource adapts SizeFunc and ReadFunc closures to ContentSource.
type FuncContentSource struct {
	SizeFunc func(ctx context.Context, side Side) (uint64, error)
	ReadFunc func(ctx context.Context, side Side) ([]byte, error)
}

// Size implements SideSizer.
func (f FuncContentSource) Size(ctx context.Context, side Side) (uint64, error) {
	if ctx == nil {
		panic("diff: nil context.Context in FuncContentSource.Size is misuse")
	}
	if f.SizeFunc == nil {
		return 0, &CapabilityUnavailableError{
			Capability: "content_source",
			Role:       "detection",
			Reason:     "ContentSource.Size is not configured",
		}
	}
	return f.SizeFunc(ctx, side)
}

// Read implements SideReader.
func (f FuncContentSource) Read(ctx context.Context, side Side) ([]byte, error) {
	if ctx == nil {
		panic("diff: nil context.Context in FuncContentSource.Read is misuse")
	}
	if f.ReadFunc == nil {
		return nil, &CapabilityUnavailableError{
			Capability: "content_source",
			Role:       "detection",
			Reason:     "ContentSource.Read is not configured",
		}
	}
	return f.ReadFunc(ctx, side)
}

// EntryContentSource returns a ContentSource that acquires blob sizes and
// content streams from each Side's attached object.Entry.
func EntryContentSource() ContentSource {
	return ReaderContentSource(nil)
}

// ReaderContentSource returns a ContentSource that acquires blob sizes and
// content streams from each Side's attached object.Entry when present, or from
// reader by Side.ID when Side.Entry is unset, verifying declared blob size on
// Read.
func ReaderContentSource(reader object.Reader) ContentSource {
	return readerContentSource{reader: reader}
}

type objectIDRequirer interface {
	requiresObjectID() bool
}

type readerContentSource struct {
	reader object.Reader
}

func (s readerContentSource) requiresObjectID() bool { return true }

func (s readerContentSource) UnwrapDecorator() any { return s.reader }

func (s readerContentSource) Format() object.Format {
	if s.reader != nil {
		if fmter, ok := object.UnwrapAs[object.Formatter](s.reader); ok {
			return fmter.Format()
		}
	}
	return object.FormatUnset
}

func (s readerContentSource) resolveBlob(ctx context.Context, side Side) (object.Blob, object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, object.ID{}, err
	}
	if side.Entry != nil {
		if obj, ok := side.Entry.Object(); ok && obj != nil {
			id := side.ID
			if id.IsAbsent() {
				id = obj.ID()
			}
			if obj.Kind() != object.KindBlob {
				return nil, object.ID{}, &object.UnexpectedObjectTypeError{
					ID:       id,
					Expected: object.KindBlob,
					Actual:   obj.Kind(),
				}
			}
			return obj, id, nil
		}
	}
	if s.reader == nil {
		return nil, object.ID{}, &CapabilityUnavailableError{
			Capability: "content_source",
			Role:       "detection",
			Reason:     fmt.Sprintf("no blob object or reader available for %q (%s)", side.Path, side.ID),
		}
	}
	obj, err := s.reader.Object(ctx, side.ID)
	if err != nil {
		return nil, object.ID{}, object.AttachSourceErrorID(side.ID, err)
	}
	if obj.Kind() != object.KindBlob {
		return nil, object.ID{}, &object.UnexpectedObjectTypeError{
			ID:       side.ID,
			Expected: object.KindBlob,
			Actual:   obj.Kind(),
		}
	}
	id := side.ID
	if id.IsAbsent() {
		id = obj.ID()
	}
	return obj, id, nil
}

func (s readerContentSource) Size(ctx context.Context, side Side) (uint64, error) {
	if ctx == nil {
		panic("diff: nil context.Context in ContentSource.Size is misuse")
	}
	blob, id, err := s.resolveBlob(ctx, side)
	if err != nil {
		return 0, err
	}
	sz, err := blob.Size(ctx)
	if err != nil {
		return 0, object.AttachSourceErrorID(id, err)
	}
	return sz, nil
}

func (s readerContentSource) Read(ctx context.Context, side Side) ([]byte, error) {
	if ctx == nil {
		panic("diff: nil context.Context in ContentSource.Read is misuse")
	}
	blob, id, err := s.resolveBlob(ctx, side)
	if err != nil {
		return nil, err
	}
	rc, sz, err := object.OpenContentSized(ctx, blob)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	return readOpenedBlobStream(rc, id, sz)
}

func (s readerContentSource) Open(ctx context.Context, side Side) (io.ReadCloser, uint64, error) {
	if ctx == nil {
		panic("diff: nil context.Context in ContentSource.Open is misuse")
	}
	blob, id, err := s.resolveBlob(ctx, side)
	if err != nil {
		return nil, 0, err
	}
	rc, sz, err := object.OpenContentSized(ctx, blob)
	if err != nil {
		return nil, 0, object.AttachSourceErrorID(id, err)
	}
	return idAttachReadCloser{rc: rc, id: id}, sz, nil
}

type idAttachReadCloser struct {
	rc io.ReadCloser
	id object.ID
}

func (r idAttachReadCloser) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if err != nil && err != io.EOF {
		return n, object.AttachSourceErrorID(r.id, err)
	}
	return n, err
}

func (r idAttachReadCloser) Close() error {
	if err := r.rc.Close(); err != nil {
		return object.AttachSourceErrorID(r.id, err)
	}
	return nil
}

const maxDiffBlobPrealloc = 16 << 20

func readOpenedBlobStream(rc io.ReadCloser, id object.ID, expectedSize uint64) ([]byte, error) {
	var (
		data    []byte
		readErr error
	)
	if expectedSize == 0 {
		var probe [1]byte
		n, rErr := rc.Read(probe[:])
		if n > 0 {
			data = probe[:n]
		}
		if rErr != nil && rErr != io.EOF {
			readErr = rErr
		}
	} else if expectedSize <= maxDiffBlobPrealloc {
		buf := make([]byte, 0, int(expectedSize))
		for len(buf) < cap(buf) {
			n, rErr := rc.Read(buf[len(buf):cap(buf)])
			if n > 0 {
				buf = buf[:len(buf)+n]
			}
			if rErr != nil {
				if rErr != io.EOF {
					readErr = rErr
				}
				break
			}
		}
		if readErr == nil && len(buf) == cap(buf) {
			var probe [64]byte
			n, rErr := rc.Read(probe[:])
			if n > 0 {
				buf = append(buf, probe[:n]...)
			}
			if rErr == nil {
				var rest []byte
				rest, readErr = io.ReadAll(rc)
				if len(rest) > 0 {
					buf = append(buf, rest...)
				}
			} else if rErr != io.EOF {
				readErr = rErr
			}
		}
		data = buf
	} else {
		data, readErr = io.ReadAll(rc)
	}
	closeErr := rc.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	if uint64(len(data)) != expectedSize {
		return nil, &object.CorruptError{
			ID:     id,
			Detail: fmt.Sprintf("blob stream length %d does not match declared size %d", len(data), expectedSize),
		}
	}
	return data, nil
}

// ReadBlobStreamWithID reads and closes blob.Open(ctx), attaches blob.ID() (or
// fallbackID when blob.ID() is absent) to source errors, and verifies that the
// delivered stream length equals expectedSize.
func ReadBlobStreamWithID(ctx context.Context, blob object.Blob, fallbackID object.ID, expectedSize uint64) ([]byte, error) {
	if ctx == nil {
		panic("diff: nil context.Context in ReadBlobStreamWithID is misuse")
	}
	if blob == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Blob",
			Subject:    "diff.ReadBlobStreamWithID",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := blob.ID()
	if id.IsAbsent() {
		id = fallbackID
	}
	rc, err := blob.Open(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	return readOpenedBlobStream(rc, id, expectedSize)
}

// InboundConverter applies comparison-only worktree inbound normalization
// (CRLF/clean filter).
type InboundConverter interface {
	ConvertToGit(ctx context.Context, path string, content []byte) (converted []byte, changed bool, err error)
}

// InboundConverterFunc adapts an ordinary function to InboundConverter.
type InboundConverterFunc func(ctx context.Context, path string, content []byte) ([]byte, bool, error)

// ConvertToGit implements InboundConverter.
func (f InboundConverterFunc) ConvertToGit(ctx context.Context, path string, content []byte) ([]byte, bool, error) {
	if f == nil {
		return content, false, nil
	}
	return f(ctx, path, content)
}
