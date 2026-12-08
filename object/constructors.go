// Package object defines Git's core object model and storage contracts: hash
// formats ([SHA1] and [SHA256]), object kinds, comparable object IDs, navigable
// domain objects ([Blob], [Tree], [Commit], and [Tag]), and narrow object store
// interfaces. Domain objects can be built in memory and persisted bottom-up to
// any backend implementing [Store] without coupling callers to loose files or
// packfiles. Concrete storage backends live in stores/object/mem,
// stores/object/loose, and stores/object/pack, while wire codecs and
// combinators live in object/pack, object/loose, object/multi, object/gc, and
// policy/objpolicy.
//
// # Start Here
//
//   - [ID], [Format], [Kind], [Mode], and [Identity]: core immutable value
//     types, plus [ParseID] and [ComputeID] for parsing and streaming SHA-1DC
//     or SHA-256 digests.
//   - [Object], [Blob], [Tree], [Commit], and [Tag]: navigable domain objects
//     constructed with [NewBlob], [NewTree], [NewCommit], and [NewTag], or
//     narrowed via [AsBlob], [AsTree], [AsCommit], and [AsTag].
//   - [ModifyTree], [LookupPath], [NewTreeFS], and [ReadAll]: edit trees
//     functionally, resolve paths, expose trees as an fs.FS, and read object
//     payloads.
//   - [Store], [Reader], [Checker], [Persister], [PrefixResolver], [Scanner],
//     and [Deleter]: narrow capability interfaces implemented by object
//     backends and unwrapped via [UnwrapAs].
//   - [CollectPersistBatch] and [WalkObjectGraph]: plan bottom-up persistence
//     batches for newly constructed object graphs.
//   - [Validator], [WrapValidator], [NewVerifyingReader], and [VerifyPhysical]:
//     enforce object admission rules and verify cryptographic and physical
//     store integrity.
package object

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"slices"

	"github.com/greatliontech/git-go/lib/opt"
)

type (
	stringContent string
	// Blob represents a Git blob object ([KindBlob]).
	Blob         interface{ Object }
	readerBinder interface{ BindReader(r Reader) Object }
	// Content provides repeatable, context-aware access to an object's declared
	// byte length and payload stream.
	Content interface {
		Size(ctx context.Context) (uint64, error)
		Open(ctx context.Context) (io.ReadCloser, error)
	}
	// SizedOpener is an optional single-method capability implemented by [Content]
	// and [Object] values that open a payload stream and report its declared byte
	// length in a single storage lookup.
	SizedOpener interface {
		OpenSized(ctx context.Context) (io.ReadCloser, uint64, error)
	}
	// Object is the common capability shared by all Git domain objects ([Blob],
	// [Tree], [Commit], and [Tag]).
	Object interface {
		Formatter
		Content
		Kind() Kind
		ID() ID
	}
	// Entry represents a single directory entry within a [Tree].
	Entry interface {
		Formatter
		Name() string
		Mode() Mode
		TargetID() ID
		Object() (Object, bool)
	}
	// Tree represents a Git directory tree object ([KindTree]) whose entries are
	// canonically ordered by Git tree sort order.
	Tree interface {
		Object
		Entries(ctx context.Context) ([]Entry, error)
		Entry(ctx context.Context, name string) (Entry, error)
	}
	// Commit represents a Git commit object ([KindCommit]).
	Commit interface {
		Object
		Tree(ctx context.Context) (Tree, error)
		Parents(ctx context.Context) ([]Commit, error)
		Author(ctx context.Context) (Identity, error)
		Committer(ctx context.Context) (Identity, error)
		Encoding(ctx context.Context) (string, bool, error)
		ExtraHeaders(ctx context.Context) ([]Header, error)
		Message(ctx context.Context) (Content, error)
	}
	// Tag represents an annotated Git tag object ([KindTag]).
	Tag interface {
		Object
		Target(ctx context.Context) (Object, error)
		Name(ctx context.Context) (string, error)
		Tagger(ctx context.Context) (Identity, bool, error)
		ExtraHeaders(ctx context.Context) ([]Header, error)
		Message(ctx context.Context) (Content, error)
	}
	// CommitSpec specifies the fields used by [NewCommit] to construct a [Commit].
	CommitSpec struct {
		Tree              Tree
		Parents           []Commit
		Author, Committer Identity
		Encoding          opt.Val[string]
		ExtraHeaders      []Header
		Message           Content
	}
	// TagSpec specifies the fields used by [NewTag] to construct an annotated [Tag].
	TagSpec struct {
		Target       Object
		Name         string
		Tagger       opt.Val[Identity]
		ExtraHeaders []Header
		Message      Content
	}
	entry struct {
		format   Format
		name     string
		mode     Mode
		targetID ID
		target   Object
		reader   Reader
	}
	framedContent struct {
		headerPrefix string
		body         Content
	}
	framedReadCloser struct {
		ctx      context.Context
		header   string
		body     io.ReadCloser
		closed   bool
		closeErr error
	}
)

// NewBytesContent wraps an immutable copy of data as a repeatable [Content] stream.
func NewBytesContent(data []byte) Content { return stringContent(string(data)) }

// NewStringContent wraps s as a repeatable [Content] stream.
func NewStringContent(s string) Content { return stringContent(s) }
func (c stringContent) Size(ctx context.Context) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}
	return uint64(len(c)), nil
}
func (c stringContent) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	return &framedReadCloser{ctx: ctx, header: string(c)}, nil
}
func (c stringContent) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	if err := checkContext(ctx); err != nil {
		return nil, 0, err
	}
	return &framedReadCloser{ctx: ctx, header: string(c)}, uint64(len(c)), nil
}

// OpenContentSized opens c and returns its declared byte length, using
// [SizedOpener] when implemented by c and falling back to c.Size followed by
// c.Open otherwise.
func OpenContentSized(ctx context.Context, c Content) (io.ReadCloser, uint64, error) {
	if ctx == nil {
		panic("object: nil context.Context in OpenContentSized is misuse")
	}
	if c == nil {
		panic("object: nil Content in OpenContentSized is misuse")
	}
	if so, ok := c.(SizedOpener); ok {
		return so.OpenSized(ctx)
	}
	sz, err := c.Size(ctx)
	if err != nil {
		return nil, 0, err
	}
	rc, err := c.Open(ctx)
	if err != nil {
		return nil, 0, err
	}
	return rc, sz, nil
}

const maxReadAllPrealloc = 16 << 20

// ReadAll reads and returns the complete payload of obj, verifying that the
// number of bytes read matches obj.Size(ctx).
func ReadAll(ctx context.Context, obj Object) ([]byte, error) {
	if obj == nil {
		panic("object: nil Object in ReadAll is misuse")
	}
	id := obj.ID()
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if bo := rawBaseObj(obj); bo != nil {
		switch c := bo.content.(type) {
		case stringContent:
			if len(c) == 0 {
				return []byte{}, nil
			}
			return []byte(c), nil
		case *framedContent:
			if sc, ok := c.body.(stringContent); ok {
				total := len(c.headerPrefix) + len(sc)
				if total == 0 {
					return []byte{}, nil
				}
				out := make([]byte, total)
				n := copy(out, c.headerPrefix)
				copy(out[n:], sc)
				return out, nil
			}
		}
	}
	rc, size, err := OpenContentSized(ctx, obj)
	if err != nil {
		return nil, AttachSourceErrorID(id, err)
	}
	if size <= maxReadAllPrealloc {
		if size == 0 {
			var probe [1]byte
			nTotal := 0
			var readErr error
			for nTotal == 0 {
				n, rErr := rc.Read(probe[:])
				if n < 0 || n > 1 {
					if rErr != nil && rErr != io.EOF {
						readErr = rErr
					} else {
						readErr = &InvalidContentReadError{Count: n, BufferSize: 1}
					}
					break
				}
				nTotal += n
				if rErr != nil {
					if rErr != io.EOF {
						readErr = rErr
					}
					break
				}
			}
			if err := errors.Join(readErr, rc.Close()); err != nil {
				return nil, AttachSourceErrorID(id, err)
			}
			if nTotal > 0 {
				return nil, &CorruptError{ID: id}
			}
			return []byte{}, nil
		}
		buf := make([]byte, int(size))
		nTotal := 0
		var readErr error
		hitEOF := false
		for nTotal < len(buf) {
			n, rErr := rc.Read(buf[nTotal:])
			if n < 0 || n > len(buf)-nTotal {
				if rErr != nil && rErr != io.EOF {
					readErr = rErr
				} else {
					readErr = &InvalidContentReadError{Count: n, BufferSize: len(buf) - nTotal}
				}
				break
			}
			nTotal += n
			if rErr != nil {
				if rErr == io.EOF {
					hitEOF = true
				} else {
					readErr = rErr
				}
				break
			}
		}
		overrun := false
		if readErr == nil && !hitEOF && nTotal == len(buf) {
			for {
				var probe [1]byte
				n, rErr := rc.Read(probe[:])
				if n < 0 || n > 1 {
					if rErr != nil && rErr != io.EOF {
						readErr = rErr
					} else {
						readErr = &InvalidContentReadError{Count: n, BufferSize: 1}
					}
					break
				}
				if n > 0 {
					overrun = true
				}
				if rErr != nil {
					if rErr != io.EOF {
						readErr = rErr
					}
					break
				}
			}
		}
		if err := errors.Join(readErr, rc.Close()); err != nil {
			return nil, AttachSourceErrorID(id, err)
		}
		if overrun || uint64(nTotal) != size {
			return nil, &CorruptError{ID: id}
		}
		return buf, nil
	}
	initCap := int(min(size, maxReadAllPrealloc))
	var b bytes.Buffer
	if initCap > 0 {
		b.Grow(initCap + bytes.MinRead)
	}
	_, readErr := b.ReadFrom(rc)
	if err := errors.Join(readErr, rc.Close()); err != nil {
		return nil, AttachSourceErrorID(id, err)
	}
	buf := b.Bytes()
	if buf == nil {
		buf = []byte{}
	}
	if uint64(len(buf)) != size {
		return nil, &CorruptError{ID: id}
	}
	return buf, nil
}
func asTyped[T Object](obj Object, expected Kind) (T, error) {
	if obj == nil {
		panic("object: nil Object is misuse")
	}
	var zero T
	if obj.Kind() != expected {
		return zero, &UnexpectedObjectTypeError{ID: obj.ID(), Expected: expected, Actual: obj.Kind()}
	}
	if typed, ok := obj.(T); ok {
		return typed, nil
	}
	return newLinkObject(obj.ID(), expected, obj, nil).(T), nil
}
func asBlob(obj Object) (Blob, error)     { return asTyped[Blob](obj, KindBlob) }
func asTree(obj Object) (Tree, error)     { return asTyped[Tree](obj, KindTree) }
func asCommit(obj Object) (Commit, error) { return asTyped[Commit](obj, KindCommit) }
func asTag(obj Object) (Tag, error)       { return asTyped[Tag](obj, KindTag) }

// NewEntry constructs a validated non-gitlink [Entry] binding name and mode to target.
func NewEntry(name string, mode Mode, target Object) (Entry, error) {
	var format Format
	var tid ID
	if target != nil {
		format, tid = target.Format(), target.ID()
		if !format.Valid() {
			return nil, &InvalidIDError{Format: format}
		}
	}
	if err := cmp.Or(
		checkFormatMatch(format, tid.Format(), tid), validateEntryName(name),
		checkRule(!mode.Valid() || mode == ModeGitlink, "badFilemode", "mode"), checkRule(tid.IsAbsent(), "nullSha1", "id"),
	); err != nil {
		return nil, err
	}
	bound, err := asBlob(target)
	if mode == ModeDir {
		bound, err = asTree(target)
	}
	if err != nil {
		return nil, err
	}
	return &entry{format: format, name: name, mode: mode, targetID: tid, target: bound}, nil
}

// NewGitlink constructs a validated submodule gitlink [Entry] ([ModeGitlink]) referencing target.
func NewGitlink(format Format, name string, target ID) (Entry, error) {
	if !format.Valid() {
		return nil, &InvalidIDError{Format: format}
	}
	if err := cmp.Or(checkFormatMatch(format, target.Format(), target), validateEntryName(name), checkRule(target.IsAbsent(), "nullSha1", "id")); err != nil {
		return nil, err
	}
	return &entry{format: format, name: name, mode: ModeGitlink, targetID: target}, nil
}
func (e *entry) Format() Format { return e.format }
func (e *entry) Name() string   { return e.name }
func (e *entry) Mode() Mode     { return e.mode }
func (e *entry) TargetID() ID   { return e.targetID }
func (e *entry) Object() (Object, bool) {
	if e.mode == ModeGitlink {
		return nil, false
	}
	if e.target != nil {
		if e.reader != nil {
			return BindReader(e.target, e.reader), true
		}
		return e.target, true
	}
	if childKind, ok := e.mode.TargetKind(); ok {
		return newLinkObject(e.targetID, childKind, nil, e.reader), true
	}
	return nil, false
}
func (e *entry) withReader(r Reader) Entry {
	if r == nil || e.mode == ModeGitlink {
		return e
	}
	if e.target == nil {
		if _, ok := e.mode.TargetKind(); !ok {
			return e
		}
	}
	if e.reader != nil && sameComparableValue(e.reader, r) {
		return e
	}
	if e.reader == nil && e.target != nil && sameComparableValue(BoundReader(e.target), r) {
		return e
	}
	cp := *e
	cp.reader = r
	return &cp
}
func buildObject[T Object](ctx context.Context, format Format, b *baseObj, err error) (T, error) {
	var zero T
	if err != nil {
		return zero, err
	}
	if b.id, err = ComputeID(ctx, format, b.kind, b.content); err != nil {
		return zero, err
	}
	return b.wrap().(T), nil
}

// NewBlob hashes content under format and returns an in-memory [Blob].
func NewBlob(ctx context.Context, format Format, content Content) (Blob, error) {
	return buildObject[Blob](ctx, format, &baseObj{kind: KindBlob, content: content}, nil)
}

// NewTree validates, canonically sorts, and encodes entries under format,
// returning an in-memory [Tree].
func NewTree(ctx context.Context, format Format, entries []Entry) (Tree, error) {
	if !format.Valid() {
		return nil, &InvalidIDError{Format: format}
	}
	for _, e := range entries {
		if err := checkEntryFormat(format, e); err != nil {
			return nil, err
		}
	}
	normalized := make([]Entry, 0, len(entries))
	normBacking := make([]entry, len(entries))
	rawEntries := make([]rawTreeEntry, 0, len(entries))
	for i, e := range entries {
		if e == nil {
			return nil, newSingleInvalidError("badTree", "entry")
		}
		name, mode, tid := e.Name(), e.Mode(), e.TargetID()
		if mode == ModeGitlink {
			if _, hasObj := e.Object(); hasObj {
				return nil, newSingleInvalidError("badFilemode", "mode")
			}
			if !format.Valid() {
				return nil, &InvalidIDError{Format: format}
			}
			if err := cmp.Or(checkFormatMatch(format, tid.Format(), tid), validateEntryName(name), checkRule(tid.IsAbsent(), "nullSha1", "id")); err != nil {
				return nil, err
			}
			normBacking[i] = entry{format: format, name: name, mode: ModeGitlink, targetID: tid}
		} else if ie, ok := e.(*entry); ok && ie.target == nil {
			if !format.Valid() {
				return nil, &InvalidIDError{Format: format}
			}
			_, kindOK := mode.TargetKind()
			if err := cmp.Or(
				checkFormatMatch(format, ie.format, tid),
				checkFormatMatch(format, tid.Format(), tid),
				validateEntryName(name),
				checkRule(!kindOK || mode == ModeGitlink, "badFilemode", "mode"),
				checkRule(tid.IsAbsent(), "nullSha1", "id"),
			); err != nil {
				return nil, err
			}
			normBacking[i] = entry{format: format, name: name, mode: mode, targetID: tid, reader: ie.reader}
		} else {
			obj, _ := e.Object()
			var eFmt Format
			var objID ID
			if obj != nil {
				eFmt, objID = obj.Format(), obj.ID()
				if !eFmt.Valid() {
					return nil, &InvalidIDError{Format: eFmt}
				}
			}
			if err := cmp.Or(
				checkFormatMatch(eFmt, objID.Format(), objID), validateEntryName(name),
				checkRule(!mode.Valid() || mode == ModeGitlink, "badFilemode", "mode"), checkRule(objID.IsAbsent(), "nullSha1", "id"),
			); err != nil {
				return nil, err
			}
			bound, err := asBlob(obj)
			if mode == ModeDir {
				bound, err = asTree(obj)
			}
			if err := cmp.Or(err, checkRule(obj != nil && objID != tid, "badTree", name)); err != nil {
				return nil, err
			}
			normBacking[i] = entry{format: eFmt, name: name, mode: mode, targetID: objID, target: bound}
		}
		normalized = append(normalized, &normBacking[i])
		rawEntries = append(rawEntries, rawTreeEntry{Mode: mode, Name: name, ID: tid})
	}
	rawBytes, err := encodeTree(format, rawEntries)
	slices.SortFunc(normalized, compareEntries)
	return buildObject[Tree](ctx, format, &baseObj{
		kind:           KindTree,
		content:        NewStringContent(string(rawBytes)),
		cachedPayload:  rawBytes,
		hasPayload:     err == nil,
		entries:        normalized,
		hasSpecEntries: true,
	}, err)
}

// NewCommit validates and encodes spec under format, returning an in-memory [Commit].
func NewCommit(ctx context.Context, format Format, spec CommitSpec) (Commit, error) {
	hdr, err := encodeCommitSpecHeader(format, spec)
	return buildObject[Commit](ctx, format, &baseObj{kind: KindCommit, content: newFramedContent(hdr, spec.Message), tree: spec.Tree, parents: slices.Clone(spec.Parents), hasParents: true}, err)
}

// NewTag validates and encodes spec under format, returning an in-memory [Tag].
func NewTag(ctx context.Context, format Format, spec TagSpec) (Tag, error) {
	hdr, err := encodeTagSpecHeader(format, spec)
	return buildObject[Tag](ctx, format, &baseObj{kind: KindTag, content: newFramedContent(hdr, spec.Message), target: spec.Target}, err)
}
func newFramedContent(headerPrefix []byte, body Content) *framedContent {
	if body == nil {
		body = NewStringContent("")
	}
	return &framedContent{headerPrefix: string(headerPrefix), body: body}
}
func readerFormat(r Reader) (Format, bool) {
	for depth := 0; r != nil && depth <= maxStoreUnwrapDepth; depth++ {
		if u, ok := r.(StoreUnwrapper); ok {
			if f, ok := r.(Formatter); ok && f.Format() != FormatUnset {
				return f.Format(), true
			}
			r = u.UnwrapStore()
			continue
		}
		f, ok := r.(Formatter)
		if !ok {
			return FormatUnset, false
		}
		return f.Format(), true
	}
	return FormatUnset, false
}

// NewLazyObject constructs a typed [Object] ([Blob], [Tree], [Commit], or [Tag])
// backed by content and/or reader without eagerly parsing or hashing its payload.
func NewLazyObject(id ID, kind Kind, content Content, reader Reader) (Object, error) {
	if !id.IsSet() || id.IsNull() {
		return nil, &InvalidLookupArgumentError{ID: id}
	}
	if err := ValidateKind(kind); err != nil {
		return nil, err
	}
	if content == nil && reader == nil {
		panic("object: NewLazyObject with both nil Content and nil Reader is misuse")
	}
	if rFmt, ok := readerFormat(reader); ok {
		if err := checkFormatMatch(rFmt, id.Format(), id); err != nil {
			return nil, err
		}
	}
	return newLinkObject(id, kind, content, reader), nil
}
func newLinkObject(id ID, kind Kind, content Content, reader Reader) Object {
	return (&baseObj{id: id, kind: kind, content: content, reader: reader}).wrap()
}

// BindReader returns a view of obj whose outgoing object references resolve
// lazily through r when r is non-nil.
func BindReader(obj Object, r Reader) Object {
	if r != nil {
		if b, ok := obj.(readerBinder); ok {
			return b.BindReader(r)
		}
	}
	return obj
}
func (f *framedContent) Size(ctx context.Context) (uint64, error) {
	bodySize, err := f.body.Size(ctx)
	if err != nil {
		return 0, err
	}
	return uint64(len(f.headerPrefix)) + bodySize, nil
}
func (f *framedContent) Open(ctx context.Context) (io.ReadCloser, error) {
	bodyRC, err := f.body.Open(ctx)
	if err != nil {
		return nil, err
	}
	return &framedReadCloser{ctx: ctx, header: f.headerPrefix, body: bodyRC}, nil
}
func (r *framedReadCloser) Read(p []byte) (int, error) {
	if r.closed {
		return 0, fs.ErrClosed
	}
	if err := checkContext(r.ctx); err != nil {
		return 0, err
	}
	if len(r.header) > 0 {
		n := copy(p, r.header)
		r.header = r.header[n:]
		return n, nil
	}
	if r.body == nil {
		return 0, io.EOF
	}
	return r.body.Read(p)
}

type framedBodyReader framedReadCloser

func (r *framedBodyReader) Read(p []byte) (int, error) {
	return (*framedReadCloser)(r).Read(p)
}

func (r *framedReadCloser) WriteTo(w io.Writer) (int64, error) {
	if r.closed {
		return 0, fs.ErrClosed
	}
	if err := checkContext(r.ctx); err != nil {
		return 0, err
	}
	var total int64
	if len(r.header) > 0 {
		n, err := io.WriteString(w, r.header)
		if n < 0 || n > len(r.header) {
			n = 0
			if err == nil {
				err = errors.New("object: invalid write result")
			}
		}
		r.header = r.header[n:]
		total += int64(n)
		if err != nil {
			return total, err
		}
		if len(r.header) > 0 {
			return total, io.ErrShortWrite
		}
	}
	if r.body == nil {
		return total, nil
	}
	if r.closed {
		return total, fs.ErrClosed
	}
	if err := checkContext(r.ctx); err != nil {
		return total, err
	}
	if fb, ok := r.body.(*framedReadCloser); ok {
		n, err := fb.WriteTo(w)
		return total + n, err
	}
	n, err := io.Copy(w, (*framedBodyReader)(r))
	return total + n, err
}
func (r *framedReadCloser) Close() error {
	if r.closed {
		return r.closeErr
	}
	r.closed = true
	if r.body != nil {
		r.closeErr = r.body.Close()
	}
	return r.closeErr
}

// ReadCommitMessageBytes reads and closes c.Message(ctx), attaching c.ID() to
// any returned source error via [AttachSourceErrorID].
func ReadCommitMessageBytes(ctx context.Context, c Commit) ([]byte, error) {
	if ctx == nil {
		panic("object: nil context.Context in ReadCommitMessageBytes is misuse")
	}
	if c == nil {
		return nil, &UnexpectedObjectTypeError{Expected: KindCommit}
	}
	mc, err := c.Message(ctx)
	if err != nil {
		return nil, AttachSourceErrorID(c.ID(), err)
	}
	rc, err := mc.Open(ctx)
	if err != nil {
		return nil, AttachSourceErrorID(c.ID(), err)
	}
	raw, readErr := io.ReadAll(rc)
	if joinErr := errors.Join(readErr, rc.Close()); joinErr != nil {
		return nil, AttachSourceErrorID(c.ID(), joinErr)
	}
	return raw, nil
}
