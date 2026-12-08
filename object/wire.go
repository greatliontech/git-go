package object

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
)

type (
	// Header represents an extra name-value header field on a [Commit] or [Tag].
	Header struct{ Name, Value string }
	// RawHeader represents a single unfolded header line and its byte offset in
	// raw commit or tag wire content.
	RawHeader struct {
		Name, Value string
		Offset      uint64
	}
	rawHeader    = RawHeader
	rawTreeEntry struct {
		Mode Mode
		Name string
		ID   ID
	}
	baseObj struct {
		id                                                 ID
		kind                                               Kind
		content                                            Content
		reader                                             Reader
		entries, wireEntries, boundEntries                 []Entry
		tree                                               Tree
		parents                                            []Commit
		target                                             Object
		hasSpecEntries, hasParents, hasPayload, hasHeaders bool
		mu                                                 sync.Mutex
		resolved                                           Object
		resolvedOrigin                                     *baseObj
		cachedPayload                                      []byte
		cachedHeaders                                      []rawHeader
	}
	blobObject   struct{ *baseObj }
	treeObject   struct{ *baseObj }
	commitObject struct{ *baseObj }
	tagObject    struct{ *baseObj }
)

func newSingleInvalidError(check, field string) *InvalidObjectError {
	return &InvalidObjectError{Check: check, Field: field, Detail: fmt.Sprintf("check %s failed on %s", check, field)}
}
func checkRule(bad bool, check, field string) error {
	if bad {
		return newSingleInvalidError(check, field)
	}
	return nil
}
func isCommitReservedHeader(n string) bool {
	return n == "tree" || n == "parent" || n == "author" || n == "committer" || n == "encoding"
}
func isTagReservedHeader(n string) bool {
	return n == "object" || n == "type" || n == "tag" || n == "tagger"
}
func validateEntryName(name string) error {
	return cmp.Or(
		checkRule(name == "", "emptyName", "name"), checkRule(strings.Contains(name, "\x00"), "unencodableName", "name"),
		checkRule(strings.Contains(name, "/"), "fullPathname", "name"), checkRule(name == ".", "hasDot", "name"), checkRule(name == "..", "hasDotdot", "name"),
	)
}
func compareEntryNames(nameA string, modeA Mode, nameB string, modeB Mode) int {
	n := min(len(nameA), len(nameB))
	if c := strings.Compare(nameA[:n], nameB[:n]); c != 0 {
		return c
	}
	byteAt := func(name string, mode Mode) byte {
		if n < len(name) {
			return name[n]
		}
		if mode == ModeDir {
			return '/'
		}
		return 0
	}
	return cmp.Or(cmp.Compare(byteAt(nameA, modeA), byteAt(nameB, modeB)), cmp.Compare(len(nameA), len(nameB)))
}
func compareEntries(a, b Entry) int { return compareEntryNames(a.Name(), a.Mode(), b.Name(), b.Mode()) }

func interpretID(format Format, val, field string) (ID, error) {
	id, err := ParseID(format, val)
	if err != nil || id.IsNull() || id.String() != val {
		return ID{}, &MalformedObjectError{Field: field}
	}
	return id, nil
}
func validateSingleLineValue(val, field string) error {
	if val == "" || strings.ContainsAny(val, "\x00\n") {
		return &MalformedObjectError{Field: field}
	}
	return nil
}
func validateExtraHeaders(headers []Header, isReserved func(string) bool) error {
	for _, h := range headers {
		if err := cmp.Or(
			checkRule(h.Name == "" || strings.ContainsAny(h.Name, " \x00\n"), "unencodableHeader", h.Name),
			checkRule(isReserved(h.Name), "reservedHeader", h.Name),
			checkRule(strings.Contains(h.Value, "\x00"), "nulInHeader", h.Name),
			checkRule(strings.Contains(h.Value, "\r\n") || strings.HasSuffix(h.Value, "\n"), "unencodableHeader", h.Name),
		); err != nil {
			return err
		}
	}
	return nil
}

func scanRawTreeFrames(format Format, data []byte, fn func(offset uint64, modeText, name string, id ID) error) error {
	cur := NewTreeCursor(format, data)
	for cur.Next() {
		if fn != nil {
			if err := fn(cur.Offset(), string(cur.RawMode()), cur.Name(), cur.ID()); err != nil {
				return err
			}
		}
	}
	return cur.Err()
}
func encodeTree(format Format, entries []rawTreeEntry) ([]byte, error) {
	if !format.Valid() {
		return nil, &InvalidIDError{Format: format}
	}
	for _, e := range entries {
		if err := checkFormatMatch(format, e.ID.Format(), e.ID); err != nil {
			return nil, err
		}
	}
	for _, e := range entries {
		if err := cmp.Or(validateEntryName(e.Name), checkRule(!e.Mode.Valid(), "badFilemode", "mode"), checkRule(e.ID.IsAbsent(), "nullSha1", "id")); err != nil {
			return nil, err
		}
	}
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b rawTreeEntry) int { return compareEntryNames(a.Name, a.Mode, b.Name, b.Mode) })
	seen := make(map[string]struct{}, len(sorted))
	rawSize := format.RawSize()
	totalBytes := 0
	for _, e := range sorted {
		totalBytes += len(e.Mode.OctalText()) + 1 + len(e.Name) + 1 + rawSize
	}
	var buf []byte
	if totalBytes > 0 {
		buf = make([]byte, 0, totalBytes)
	}
	for _, e := range sorted {
		if _, dup := seen[e.Name]; dup {
			return nil, newSingleInvalidError("duplicateEntries", e.Name)
		}
		seen[e.Name] = struct{}{}
		buf = append(append(append(append(buf, e.Mode.OctalText()...), ' '), e.Name...), 0)
		buf = e.ID.AppendRawBytes(buf)
	}
	return buf, nil
}

// InspectHeaders parses the LF-delimited header region of raw commit or tag
// wire data, unfolding leading-space continuation lines and returning the
// unfolded headers, a freshly cloned copy of the body following the blank
// separator line (when present), and whether a blank separator line was found.
func InspectHeaders(data []byte) (headers []RawHeader, body []byte, hasSeparator bool, err error) {
	headers, body, hasSeparator, err = inspectHeaders(data)
	return headers, bytes.Clone(body), hasSeparator, err
}

func inspectHeaders(data []byte) (headers []rawHeader, body []byte, hasSeparator bool, err error) {
	if len(data) > 0 {
		headers = make([]rawHeader, 0, 6)
	}
	for offset := 0; offset < len(data); {
		line, _, hasLF := bytes.Cut(data[offset:], []byte{'\n'})
		nextOffset := offset + len(line) + 1
		if !hasLF {
			return nil, nil, false, &MalformedObjectError{Field: "header", Offset: uint64(offset)}
		}
		if len(line) == 0 {
			return headers, data[nextOffset:], true, nil
		}
		if line[0] == ' ' {
			if len(headers) == 0 {
				return nil, nil, false, &MalformedObjectError{Field: "header", Offset: uint64(offset)}
			}
			headers[len(headers)-1].Value += "\n" + string(line[1:])
		} else if name, val, ok := bytes.Cut(line, []byte{' '}); ok {
			headers = append(headers, rawHeader{Name: string(name), Value: string(val), Offset: uint64(offset)})
		} else {
			return nil, nil, false, &MalformedObjectError{Field: "header", Offset: uint64(offset)}
		}
		offset = nextOffset
	}
	return headers, nil, false, nil
}
func selectUniqueHeader(headers []rawHeader, name string) (rawHeader, bool, error) {
	var matched rawHeader
	var offsets []uint64
	for _, h := range headers {
		if h.Name == name {
			matched, offsets = h, append(offsets, h.Offset)
		}
	}
	if len(offsets) > 1 {
		return rawHeader{}, false, &DuplicateFieldError{Field: name, Offsets: offsets}
	}
	return matched, len(offsets) == 1, nil
}

// FormatHeader encodes a header name and (possibly multiline) value into a
// canonical Git wire header line, prefixing continuation lines with a single
// leading space and terminating the block with LF.
func FormatHeader(name, value string) string {
	return string(appendHdr(nil, name, value))
}

func appendHdr(buf []byte, k, v string) []byte {
	return append(append(append(append(buf, k...), ' '), strings.ReplaceAll(v, "\n", "\n ")...), '\n')
}
func appendExtraHeaders(buf []byte, extra []Header) []byte {
	for _, h := range extra {
		buf = appendHdr(buf, h.Name, h.Value)
	}
	return append(buf, '\n')
}
func formatCommitHeader(format Format, treeID ID, parentIDs []ID, author, committer Identity, encoding string, extraHeaders []Header) ([]byte, error) {
	if !format.Valid() {
		return nil, &InvalidIDError{Format: format}
	}
	for _, id := range append([]ID{treeID}, parentIDs...) {
		if err := checkFormatMatch(format, id.Format(), id); err != nil {
			return nil, err
		}
	}
	if err := cmp.Or(checkRule(!treeID.IsSet(), "missingTree", "tree"), checkRule(treeID.IsNull(), "badTreeSha1", "tree")); err != nil {
		return nil, err
	}
	seenParents := make(map[ID]struct{}, len(parentIDs))
	for _, pid := range parentIDs {
		if _, dup := seenParents[pid]; pid.IsAbsent() || dup {
			return nil, cmp.Or(checkRule(pid.IsAbsent(), "badParentSha1", "parent"), checkRule(true, "duplicateParent", "parent"))
		}
		seenParents[pid] = struct{}{}
	}
	badEnc := strings.ContainsAny(encoding, "\n\r") || strings.Trim(encoding, " \t") != encoding
	if err := cmp.Or(
		validateIdentity(author, "author"), validateIdentity(committer, "committer"),
		checkRule(strings.Contains(encoding, "\x00"), "nulInHeader", "encoding"), checkRule(badEnc, "unencodableHeader", "encoding"),
		validateExtraHeaders(extraHeaders, isCommitReservedHeader),
	); err != nil {
		return nil, err
	}
	buf := appendHdr(nil, "tree", treeID.String())
	for _, pid := range parentIDs {
		buf = appendHdr(buf, "parent", pid.String())
	}
	buf = appendHdr(appendHdr(buf, "author", formatIdentity(author)), "committer", formatIdentity(committer))
	if encoding != "" {
		buf = appendHdr(buf, "encoding", encoding)
	}
	return appendExtraHeaders(buf, extraHeaders), nil
}
func formatTagHeader(format Format, targetID ID, targetKind Kind, name string, tagger *Identity, extraHeaders []Header) ([]byte, error) {
	if !format.Valid() {
		return nil, &InvalidIDError{Format: format}
	}
	var taggerErr error
	if tagger != nil {
		taggerErr = validateIdentity(*tagger, "tagger")
	}
	if err := cmp.Or(
		checkFormatMatch(format, targetID.Format(), targetID),
		checkRule(!targetID.IsSet(), "missingObject", "object"), checkRule(targetID.IsNull(), "badObjectSha1", "object"),
		checkRule(!targetKind.Valid(), "badType", "type"), checkRule(name == "", "missingTagEntry", "tag"),
		checkRule(strings.Contains(name, "\x00"), "nulInHeader", "tag"), checkRule(strings.Contains(name, "\n") || strings.HasSuffix(name, "\r"), "badTagName", "tag"),
		taggerErr, validateExtraHeaders(extraHeaders, isTagReservedHeader),
	); err != nil {
		return nil, err
	}
	buf := appendHdr(appendHdr(appendHdr(nil, "object", targetID.String()), "type", targetKind.String()), "tag", name)
	if tagger != nil {
		buf = appendHdr(buf, "tagger", formatIdentity(*tagger))
	}
	return appendExtraHeaders(buf, extraHeaders), nil
}
func encodeCommitSpecHeader(format Format, spec CommitSpec) ([]byte, error) {
	var treeID ID
	if spec.Tree != nil {
		treeID = spec.Tree.ID()
	}
	parentIDs := make([]ID, len(spec.Parents))
	for i, p := range spec.Parents {
		if p != nil {
			parentIDs[i] = p.ID()
		}
	}
	var enc string
	if specEnc, ok := spec.Encoding.Get(); ok {
		enc = cmp.Or(specEnc, "\n")
	}
	return formatCommitHeader(format, treeID, parentIDs, spec.Author, spec.Committer, enc, spec.ExtraHeaders)
}
func encodeTagSpecHeader(format Format, spec TagSpec) ([]byte, error) {
	var targetID ID
	var targetKind Kind
	if spec.Target != nil {
		targetID, targetKind = spec.Target.ID(), spec.Target.Kind()
	}
	var taggerPtr *Identity
	if taggerVal, ok := spec.Tagger.Get(); ok {
		taggerPtr = &taggerVal
	}
	return formatTagHeader(format, targetID, targetKind, spec.Name, taggerPtr, spec.ExtraHeaders)
}

func (b *baseObj) wrap() Object {
	switch b.kind {
	case KindBlob:
		return &blobObject{b}
	case KindTree:
		return &treeObject{b}
	case KindCommit:
		return &commitObject{b}
	default:
		return &tagObject{b}
	}
}
func (b *baseObj) Format() Format           { return b.id.Format() }
func (b *baseObj) Kind() Kind               { return b.kind }
func (b *baseObj) ID() ID                   { return b.id }
func (b *baseObj) hasInMemoryPayload() bool { return b.content != nil || b.hasSpecEntries }
func (b *baseObj) BoundReader() Reader {
	if b == nil {
		return nil
	}
	return b.reader
}
func (b *baseObj) hasBoundLinks() bool {
	return b.kind != KindBlob && (b.hasSpecEntries || b.tree != nil || b.hasParents || b.target != nil || b.reader != nil)
}
func (b *baseObj) withSignedContent(id ID, content Content) Object {
	b.mu.Lock()
	defer b.mu.Unlock()
	return (&baseObj{
		id: id, kind: b.kind, content: content, reader: b.reader,
		tree: b.tree, parents: b.parents, hasParents: b.hasParents, target: b.target,
	}).wrap()
}

// HasBoundLinks reports whether obj carries bound child object links or a bound
// [Reader] suitable for recursive graph traversal without re-opening raw wire bytes.
func HasBoundLinks(obj Object) bool {
	if obj == nil || obj.Kind() == KindBlob {
		return false
	}
	if BoundReader(obj) != nil {
		return true
	}
	cur := obj
	for depth := 0; cur != nil && depth <= maxStoreUnwrapDepth; depth++ {
		if b, ok := cur.(interface{ hasBoundLinks() bool }); ok {
			return b.hasBoundLinks()
		}
		u, ok := cur.(interface{ UnwrapObject() Object })
		if !ok {
			break
		}
		cur = u.UnwrapObject()
	}
	return true
}

// HasInMemoryPayload reports whether obj already holds materialized in-memory
// payload or entry state rather than requiring a backing [Reader] resolution.
func HasInMemoryPayload(obj Object) bool {
	if obj == nil {
		return false
	}
	cur := obj
	for depth := 0; cur != nil && depth <= maxStoreUnwrapDepth; depth++ {
		if b, ok := cur.(interface{ hasInMemoryPayload() bool }); ok {
			return b.hasInMemoryPayload()
		}
		u, ok := cur.(interface{ UnwrapObject() Object })
		if !ok {
			break
		}
		cur = u.UnwrapObject()
	}
	return true
}

// WithSignedContent returns a new [Object] of base's kind with the given signed
// id and content while preserving any bound child links or [Reader] carried by
// base, falling back to [NewLazyObject] for external [Object] implementations.
func WithSignedContent(base Object, id ID, content Content) (Object, error) {
	if base == nil {
		panic("object: nil Object in WithSignedContent is misuse")
	}
	if content == nil {
		panic("object: nil Content in WithSignedContent is misuse")
	}
	if !id.IsSet() || id.IsNull() {
		return nil, &InvalidLookupArgumentError{ID: id}
	}
	if err := checkObjectFormat(id.Format(), base); err != nil {
		return nil, err
	}
	if err := ValidateKind(base.Kind()); err != nil {
		return nil, err
	}
	r := BoundReader(base)
	baseID := base.ID()
	cur := base
	for depth := 0; cur != nil && depth <= maxStoreUnwrapDepth; depth++ {
		if w, ok := cur.(interface{ withSignedContent(ID, Content) Object }); ok {
			signed := w.withSignedContent(id, content)
			if r != nil {
				signed = BindReader(signed, r)
			}
			return signed, nil
		}
		u, ok := cur.(interface{ UnwrapObject() Object })
		if !ok {
			break
		}
		next := u.UnwrapObject()
		if next == nil || next.ID() != baseID {
			break
		}
		cur = next
	}
	return NewLazyObject(id, base.Kind(), content, r)
}
func sameComparableValue(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va := reflect.ValueOf(a)
	vb := reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	if va.Kind() == reflect.Pointer {
		return a == b
	}
	return va.Comparable() && vb.Comparable() && a == b
}

func (b *baseObj) cloneWithReader(r Reader) *baseObj {
	b.mu.Lock()
	defer b.mu.Unlock()
	return &baseObj{
		id: b.id, kind: b.kind, content: b.content, reader: r,
		entries: b.entries, wireEntries: b.wireEntries, hasSpecEntries: b.hasSpecEntries,
		tree: b.tree, parents: b.parents, hasParents: b.hasParents, target: b.target,
		cachedPayload: b.cachedPayload, hasPayload: b.hasPayload, cachedHeaders: b.cachedHeaders, hasHeaders: b.hasHeaders,
	}
}

func (b *baseObj) BindReader(r Reader) Object {
	if sameComparableValue(b.reader, r) {
		return b.wrap()
	}
	return b.cloneWithReader(r).wrap()
}

func (o *blobObject) BindReader(r Reader) Object {
	if sameComparableValue(o.reader, r) {
		return o
	}
	return &blobObject{o.cloneWithReader(r)}
}

func (o *treeObject) BindReader(r Reader) Object {
	if sameComparableValue(o.reader, r) {
		return o
	}
	return &treeObject{o.cloneWithReader(r)}
}

func (o *commitObject) BindReader(r Reader) Object {
	if sameComparableValue(o.reader, r) {
		return o
	}
	return &commitObject{o.cloneWithReader(r)}
}

func (o *tagObject) BindReader(r Reader) Object {
	if sameComparableValue(o.reader, r) {
		return o
	}
	return &tagObject{o.cloneWithReader(r)}
}
func rawBaseObj(obj Object) *baseObj {
	switch o := obj.(type) {
	case *baseObj:
		return o
	case *blobObject:
		return o.baseObj
	case *treeObject:
		return o.baseObj
	case *commitObject:
		return o.baseObj
	case *tagObject:
		return o.baseObj
	default:
		return nil
	}
}

func (b *baseObj) resolveObject(ctx context.Context) (Object, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.resolved != nil {
		return b.resolved, nil
	}
	if b.reader == nil {
		return nil, &MissingObjectError{ID: b.id}
	}
	obj, err := b.reader.Object(ctx, b.id)
	if err != nil {
		return nil, AttachSourceErrorID(b.id, err)
	}
	if obj.Kind() != b.kind {
		return nil, &UnexpectedObjectTypeError{ID: b.id, Expected: b.kind, Actual: obj.Kind()}
	}
	if obj.ID() != b.id {
		return nil, &CorruptError{ID: b.id}
	}
	resolved := BindReader(obj, b.reader)
	if rb := rawBaseObj(resolved); rb != nil && rb.content == nil && sameComparableValue(rb.reader, b.reader) {
		return nil, &MissingObjectError{ID: b.id}
	}
	if orig := rawBaseObj(obj); orig != nil && orig.content != nil {
		b.resolvedOrigin = orig
	}
	b.resolved = resolved
	return b.resolved, nil
}
func (b *baseObj) contentSource(ctx context.Context) (Content, error) {
	if b.content != nil {
		return b.content, nil
	}
	return b.resolveObject(ctx)
}
func (b *baseObj) Size(ctx context.Context) (uint64, error) {
	src, err := b.contentSource(ctx)
	if err != nil {
		return 0, err
	}
	sz, err := src.Size(ctx)
	return sz, AttachSourceErrorID(b.id, err)
}
func (b *baseObj) Open(ctx context.Context) (io.ReadCloser, error) {
	src, err := b.contentSource(ctx)
	if err != nil {
		return nil, err
	}
	rc, err := src.Open(ctx)
	return rc, AttachSourceErrorID(b.id, err)
}
func (b *baseObj) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	src, err := b.contentSource(ctx)
	if err != nil {
		return nil, 0, err
	}
	rc, sz, err := OpenContentSized(ctx, src)
	return rc, sz, AttachSourceErrorID(b.id, err)
}
func readReadCloserSized(rc io.ReadCloser, sizeHint uint64) ([]byte, error) {
	if sizeHint == 0 || sizeHint > maxReadAllPrealloc {
		data, readErr := io.ReadAll(rc)
		return data, errors.Join(readErr, rc.Close())
	}
	buf := make([]byte, 0, int(sizeHint))
	for len(buf) < cap(buf) {
		n, rErr := rc.Read(buf[len(buf):cap(buf)])
		if n > 0 {
			buf = buf[:len(buf)+n]
		}
		if rErr != nil {
			if rErr == io.EOF {
				rErr = nil
			}
			return buf, errors.Join(rErr, rc.Close())
		}
	}
	var probe [64]byte
	n, rErr := rc.Read(probe[:])
	if n > 0 {
		buf = append(buf, probe[:n]...)
	}
	if rErr != nil {
		if rErr == io.EOF {
			rErr = nil
		}
		return buf, errors.Join(rErr, rc.Close())
	}
	rest, readErr := io.ReadAll(rc)
	if len(rest) > 0 {
		buf = append(buf, rest...)
	}
	return buf, errors.Join(readErr, rc.Close())
}

func (b *baseObj) readPayload(ctx context.Context) ([]byte, error) {
	b.mu.Lock()
	ok, data := b.hasPayload, b.cachedPayload
	b.mu.Unlock()
	if ok {
		return data, nil
	}
	switch c := b.content.(type) {
	case stringContent:
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		data = []byte(c)
		b.mu.Lock()
		b.cachedPayload, b.hasPayload = data, true
		b.mu.Unlock()
		return data, nil
	case *framedContent:
		if sc, isStr := c.body.(stringContent); isStr {
			if err := checkContext(ctx); err != nil {
				return nil, err
			}
			data = make([]byte, len(c.headerPrefix)+len(sc))
			n := copy(data, c.headerPrefix)
			copy(data[n:], sc)
			b.mu.Lock()
			b.cachedPayload, b.hasPayload = data, true
			b.mu.Unlock()
			return data, nil
		}
	}
	var rb *baseObj
	if b.content == nil && b.reader != nil {
		res, err := b.resolveObject(ctx)
		if err != nil {
			return nil, err
		}
		b.mu.Lock()
		rb = b.resolvedOrigin
		b.mu.Unlock()
		if rb == nil {
			rb = rawBaseObj(res)
		}
		if rb != nil {
			rb.mu.Lock()
			rbOK, rbData := rb.hasPayload, rb.cachedPayload
			rb.mu.Unlock()
			if rbOK {
				b.mu.Lock()
				b.cachedPayload, b.hasPayload = rbData, true
				b.mu.Unlock()
				return rbData, nil
			}
		}
	}
	src, err := b.contentSource(ctx)
	if err != nil {
		return nil, err
	}
	var (
		rc       io.ReadCloser
		sizeHint uint64
	)
	if so, ok := src.(SizedOpener); ok {
		rc, sizeHint, err = so.OpenSized(ctx)
		if err != nil {
			return nil, AttachSourceErrorID(b.id, err)
		}
	} else {
		if b.kind != KindBlob && src != nil {
			if sz, szErr := src.Size(ctx); szErr == nil {
				sizeHint = sz
			}
		}
		rc, err = src.Open(ctx)
		if err != nil {
			return nil, AttachSourceErrorID(b.id, err)
		}
	}
	data, err = readReadCloserSized(rc, sizeHint)
	if err != nil {
		return nil, AttachSourceErrorID(b.id, err)
	}
	b.mu.Lock()
	b.cachedPayload, b.hasPayload = data, true
	b.mu.Unlock()
	if rb != nil && rb != b && rb.content != nil {
		rb.mu.Lock()
		if !rb.hasPayload {
			rb.cachedPayload, rb.hasPayload = data, true
		}
		rb.mu.Unlock()
	}
	return data, nil
}
func (b *baseObj) loadHeaders(ctx context.Context) ([]rawHeader, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	b.mu.Lock()
	ok, headers := b.hasHeaders, b.cachedHeaders
	b.mu.Unlock()
	if ok {
		return headers, nil
	}
	var rb *baseObj
	if b.content == nil && b.reader != nil {
		res, err := b.resolveObject(ctx)
		if err != nil {
			return nil, err
		}
		b.mu.Lock()
		rb = b.resolvedOrigin
		b.mu.Unlock()
		if rb == nil {
			rb = rawBaseObj(res)
		}
		if rb != nil {
			rb.mu.Lock()
			rbOK, rbHeaders := rb.hasHeaders, rb.cachedHeaders
			rb.mu.Unlock()
			if rbOK {
				b.mu.Lock()
				b.cachedHeaders, b.hasHeaders = rbHeaders, true
				b.mu.Unlock()
				return rbHeaders, nil
			}
			if fc, isFC := rb.content.(*framedContent); isFC {
				headers, _, _, err = inspectHeaders([]byte(fc.headerPrefix))
				if err == nil {
					rb.mu.Lock()
					rb.cachedHeaders, rb.hasHeaders = headers, true
					rb.mu.Unlock()
					b.mu.Lock()
					b.cachedHeaders, b.hasHeaders = headers, true
					b.mu.Unlock()
				}
				return headers, err
			}
		}
	}
	var data []byte
	var err error
	if fc, ok := b.content.(*framedContent); ok {
		data = []byte(fc.headerPrefix)
	} else if data, err = b.readPayload(ctx); err != nil {
		return nil, err
	}
	headers, _, _, err = inspectHeaders(data)
	if err == nil {
		b.mu.Lock()
		b.cachedHeaders, b.hasHeaders = headers, true
		b.mu.Unlock()
		if rb != nil && rb != b && rb.content != nil {
			rb.mu.Lock()
			if !rb.hasPayload {
				rb.cachedPayload, rb.hasPayload = data, true
			}
			rb.cachedHeaders, rb.hasHeaders = headers, true
			rb.mu.Unlock()
		}
	}
	return headers, err
}
func (b *baseObj) uniqueHeader(ctx context.Context, name string, required bool) (rawHeader, bool, error) {
	headers, err := b.loadHeaders(ctx)
	if err != nil {
		return rawHeader{}, false, err
	}
	hdr, ok, err := selectUniqueHeader(headers, name)
	if err == nil && !ok && required {
		err = &MissingFieldError{Field: name}
	}
	return hdr, ok, err
}
func (b *baseObj) idHeader(ctx context.Context, name string) (ID, error) {
	hdr, _, err := b.uniqueHeader(ctx, name, true)
	if err != nil {
		return ID{}, err
	}
	return interpretID(b.Format(), hdr.Value, name)
}
func (b *baseObj) identityHeader(ctx context.Context, name string, required bool) (Identity, bool, error) {
	hdr, ok, err := b.uniqueHeader(ctx, name, required)
	if err != nil || !ok {
		return Identity{}, false, err
	}
	id, err := interpretIdentity(hdr.Value, name)
	return id, err == nil, err
}
func (b *baseObj) singleLineHeader(ctx context.Context, name string, required bool) (string, bool, error) {
	hdr, ok, err := b.uniqueHeader(ctx, name, required)
	if err != nil || !ok {
		return "", false, err
	}
	err = validateSingleLineValue(hdr.Value, name)
	return hdr.Value, err == nil, err
}
func (b *baseObj) ExtraHeaders(ctx context.Context) ([]Header, error) {
	headers, err := b.loadHeaders(ctx)
	if err != nil {
		return nil, err
	}
	isReserved := isTagReservedHeader
	if b.kind == KindCommit {
		isReserved = isCommitReservedHeader
	}
	var extra []Header
	for _, h := range headers {
		if !isReserved(h.Name) {
			extra = append(extra, Header{Name: h.Name, Value: h.Value})
		}
	}
	return extra, nil
}
func (b *baseObj) Message(ctx context.Context) (Content, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if fc, ok := b.content.(*framedContent); ok {
		return fc.body, nil
	}
	data, err := b.readPayload(ctx)
	if err != nil {
		return nil, err
	}
	if after, ok := bytes.CutPrefix(data, []byte("\n")); ok {
		return NewBytesContent(after), nil
	}
	if _, after, ok := bytes.Cut(data, []byte("\n\n")); ok {
		return NewBytesContent(after), nil
	}
	return nil, &MissingFieldError{Field: "message"}
}
func (t *treeObject) bindEntries(entries []Entry) []Entry {
	if t.reader == nil || len(entries) == 0 {
		return entries
	}
	backing := make([]entry, len(entries))
	out := make([]Entry, len(entries))
	anyChanged := false
	for i, rawE := range entries {
		e := rawE.(*entry)
		if e.mode == ModeGitlink {
			out[i] = e
			continue
		}
		if e.target == nil {
			if _, ok := e.mode.TargetKind(); !ok {
				out[i] = e
				continue
			}
		}
		if e.reader != nil && sameComparableValue(e.reader, t.reader) {
			out[i] = e
			continue
		}
		if e.reader == nil && e.target != nil && sameComparableValue(BoundReader(e.target), t.reader) {
			out[i] = e
			continue
		}
		anyChanged = true
		backing[i] = *e
		backing[i].reader = t.reader
		out[i] = &backing[i]
	}
	if !anyChanged {
		return entries
	}
	return out
}
func (t *treeObject) decodeCursorEntry(cur *TreeCursor) (Entry, error) {
	mode, _, err := cur.Mode()
	if err != nil {
		return nil, err
	}
	name := cur.Name()
	id := cur.ID()
	if _, ok := mode.TargetKind(); ok {
		return &entry{format: t.Format(), name: name, mode: mode, targetID: id, reader: t.reader}, nil
	}
	return &entry{format: t.Format(), name: name, mode: ModeGitlink, targetID: id}, nil
}
func (t *treeObject) Entries(ctx context.Context) ([]Entry, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.boundEntries != nil {
		out := slices.Clone(t.boundEntries)
		t.mu.Unlock()
		return out, nil
	}
	if t.hasSpecEntries {
		bound := t.bindEntries(t.entries)
		t.boundEntries = bound
		out := slices.Clone(bound)
		t.mu.Unlock()
		return out, nil
	}
	if t.wireEntries != nil {
		bound := t.bindEntries(t.wireEntries)
		t.boundEntries = bound
		out := slices.Clone(bound)
		t.mu.Unlock()
		return out, nil
	}
	t.mu.Unlock()
	if t.content == nil {
		resolved, err := t.resolveObject(ctx)
		if err != nil {
			return nil, err
		}
		if rt, ok := resolved.(Tree); ok && (t.reader == nil || sameComparableValue(BoundReader(rt), t.reader)) {
			ents, eErr := rt.Entries(ctx)
			if eErr != nil {
				return nil, AttachSourceErrorID(t.id, eErr)
			}
			return ents, nil
		}
	}
	data, err := t.readPayload(ctx)
	if err != nil {
		return nil, err
	}
	format := t.Format()
	count := 0
	scanCur := NewTreeCursor(format, data)
	for scanCur.Next() {
		if _, _, err := scanCur.Mode(); err != nil {
			return nil, err
		}
		count++
	}
	if err := scanCur.Err(); err != nil {
		return nil, err
	}
	var parsed []Entry
	if count == 0 {
		parsed = []Entry{}
	} else {
		var namesStr string
		if sc, ok := t.content.(stringContent); ok && len(sc) == len(data) {
			namesStr = string(sc)
		} else {
			namesStr = string(data)
		}
		backing := make([]entry, count)
		parsed = make([]Entry, count)
		cur := NewTreeCursor(format, data)
		idx := 0
		for cur.Next() {
			mode, _, err := cur.Mode()
			if err != nil {
				return nil, err
			}
			nameStart := int(cur.Offset()) + len(cur.RawMode()) + 1
			name := namesStr[nameStart : nameStart+len(cur.NameBytes())]
			var entReader Reader
			if _, ok := mode.TargetKind(); ok {
				entReader = t.reader
			} else {
				mode = ModeGitlink
			}
			backing[idx] = entry{
				format:   format,
				name:     name,
				mode:     mode,
				targetID: cur.ID(),
				reader:   entReader,
			}
			parsed[idx] = &backing[idx]
			idx++
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.wireEntries = parsed
	t.boundEntries = parsed
	return slices.Clone(parsed), nil
}
func (t *treeObject) Entry(ctx context.Context, name string) (Entry, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if t.hasSpecEntries {
		if i := slices.IndexFunc(t.entries, func(e Entry) bool { return e.Name() == name }); i >= 0 {
			return t.entries[i].(*entry).withReader(t.reader), nil
		}
		return nil, &MissingFieldError{Field: name}
	}
	data, err := t.readPayload(ctx)
	if err != nil {
		return nil, err
	}
	var matched Entry
	var matchErr error
	var offsets []uint64
	cur := NewTreeCursor(t.Format(), data)
	for cur.Next() {
		if string(cur.NameBytes()) == name {
			matched, matchErr = t.decodeCursorEntry(&cur)
			offsets = append(offsets, cur.Offset())
		}
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	if len(offsets) == 0 {
		return nil, &MissingFieldError{Field: name}
	}
	if len(offsets) > 1 {
		return nil, &DuplicateFieldError{Field: name, Offsets: offsets}
	}
	return matched, matchErr
}
func (c *commitObject) Tree(ctx context.Context) (Tree, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if c.tree != nil {
		return BindReader(c.tree, c.reader).(Tree), nil
	}
	treeID, err := c.idHeader(ctx, "tree")
	if err != nil {
		return nil, err
	}
	return newLinkObject(treeID, KindTree, nil, c.reader).(Tree), nil
}
func (c *commitObject) Parents(ctx context.Context) ([]Commit, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if !c.hasParents && c.content == nil && c.reader != nil {
		obj, err := c.resolveObject(ctx)
		if err != nil {
			return nil, err
		}
		if resolved, ok := obj.(Commit); ok && resolved != Commit(c) {
			rc, isInternal := resolved.(*commitObject)
			if !isInternal {
				ps, pErr := resolved.Parents(ctx)
				if pErr != nil {
					return nil, AttachSourceErrorID(c.id, pErr)
				}
				if c.reader != nil {
					for i, p := range ps {
						ps[i] = BindReader(p, c.reader).(Commit)
					}
				}
				return ps, nil
			}
			if rc.hasParents {
				out := make([]Commit, len(rc.parents))
				for i, p := range rc.parents {
					out[i] = BindReader(p, c.reader).(Commit)
				}
				return out, nil
			}
		}
	}
	if c.hasParents {
		out := make([]Commit, len(c.parents))
		for i, p := range c.parents {
			out[i] = BindReader(p, c.reader).(Commit)
		}
		return out, nil
	}
	headers, err := c.loadHeaders(ctx)
	if err != nil {
		return nil, err
	}
	var parents []Commit
	for _, h := range headers {
		if h.Name == "parent" {
			pid, err := interpretID(c.Format(), h.Value, "parent")
			if err != nil {
				return nil, err
			}
			parents = append(parents, newLinkObject(pid, KindCommit, nil, c.reader).(Commit))
		}
	}
	return parents, nil
}
func (c *commitObject) Author(ctx context.Context) (Identity, error) {
	id, _, err := c.identityHeader(ctx, "author", true)
	return id, err
}
func (c *commitObject) Committer(ctx context.Context) (Identity, error) {
	id, _, err := c.identityHeader(ctx, "committer", true)
	return id, err
}
func (c *commitObject) Encoding(ctx context.Context) (string, bool, error) {
	return c.singleLineHeader(ctx, "encoding", false)
}
func (t *tagObject) Target(ctx context.Context) (Object, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if t.target != nil {
		return BindReader(t.target, t.reader), nil
	}
	targetID, err := t.idHeader(ctx, "object")
	if err != nil {
		return nil, err
	}
	typeHdr, _, err := t.uniqueHeader(ctx, "type", true)
	if err != nil {
		return nil, err
	}
	targetKind, err := ParseKind(typeHdr.Value)
	if err != nil {
		return nil, &MalformedObjectError{Field: "type", Offset: typeHdr.Offset}
	}
	return newLinkObject(targetID, targetKind, nil, t.reader), nil
}
func (t *tagObject) Name(ctx context.Context) (string, error) {
	s, _, err := t.singleLineHeader(ctx, "tag", true)
	return s, err
}
func (t *tagObject) Tagger(ctx context.Context) (Identity, bool, error) {
	return t.identityHeader(ctx, "tagger", false)
}
