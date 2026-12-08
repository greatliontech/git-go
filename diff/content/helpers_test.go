package content_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
)

func computeObjectID(format object.Format, kind object.Kind, payload []byte) object.ID {
	if !format.Valid() {
		format = object.SHA1
	}
	h, err := object.NewRawHasher(format)
	if err != nil {
		panic(err)
	}
	hdr := fmt.Sprintf("%s %d\x00", kind.String(), len(payload))
	_, _ = h.Write([]byte(hdr))
	_, _ = h.Write(payload)
	id, err := h.SumID()
	if err != nil {
		panic(err)
	}
	return id
}

type trackedReadCloser struct {
	r         io.Reader
	bytesRead *atomic.Int64
	closed    atomic.Bool
	closeErr  error
	readErr   error
	closeCall *atomic.Int64
}

func (rc *trackedReadCloser) Read(p []byte) (int, error) {
	if rc.readErr != nil {
		return 0, rc.readErr
	}
	n, err := rc.r.Read(p)
	if n > 0 && rc.bytesRead != nil {
		rc.bytesRead.Add(int64(n))
	}
	return n, err
}

func (rc *trackedReadCloser) Close() error {
	if rc.closed.CompareAndSwap(false, true) {
		if rc.closeCall != nil {
			rc.closeCall.Add(1)
		}
	}
	return rc.closeErr
}

type testBlob struct {
	format       object.Format
	id           object.ID
	kindOverride object.Kind
	data         []byte
	declaredSize *uint64
	sizeErr      error
	openErr      error
	readErr      error
	closeErr     error
	maxChunkRead int

	sizeCalls  atomic.Int64
	openCalls  atomic.Int64
	closeCalls atomic.Int64
	bytesRead  atomic.Int64
	sizeOrder  *[]string
	orderMu    *sync.Mutex
	label      string
}

func newTestBlob(format object.Format, data []byte) *testBlob {
	if !format.Valid() {
		format = object.SHA1
	}
	return &testBlob{
		format: format,
		id:     computeObjectID(format, object.KindBlob, data),
		data:   bytes.Clone(data),
	}
}

func (b *testBlob) Format() object.Format { return b.format }
func (b *testBlob) Kind() object.Kind {
	if b.kindOverride != 0 {
		return b.kindOverride
	}
	return object.KindBlob
}
func (b *testBlob) ID() object.ID { return b.id }

func (b *testBlob) Size(ctx context.Context) (uint64, error) {
	b.sizeCalls.Add(1)
	if b.orderMu != nil && b.sizeOrder != nil {
		b.orderMu.Lock()
		*b.sizeOrder = append(*b.sizeOrder, "size:"+b.label)
		b.orderMu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if b.sizeErr != nil {
		return 0, b.sizeErr
	}
	if b.declaredSize != nil {
		return *b.declaredSize, nil
	}
	return uint64(len(b.data)), nil
}

func (b *testBlob) Open(ctx context.Context) (io.ReadCloser, error) {
	b.openCalls.Add(1)
	if b.orderMu != nil && b.sizeOrder != nil {
		b.orderMu.Lock()
		*b.sizeOrder = append(*b.sizeOrder, "open:"+b.label)
		b.orderMu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.openErr != nil {
		return nil, b.openErr
	}
	var r io.Reader = bytes.NewReader(b.data)
	if b.maxChunkRead > 0 {
		r = &chunkedReader{r: r, maxChunk: b.maxChunkRead}
	}
	return &trackedReadCloser{
		r:         r,
		bytesRead: &b.bytesRead,
		readErr:   b.readErr,
		closeErr:  b.closeErr,
		closeCall: &b.closeCalls,
	}, nil
}

type chunkedReader struct {
	r        io.Reader
	maxChunk int
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if len(p) > c.maxChunk {
		p = p[:c.maxChunk]
	}
	return c.r.Read(p)
}

type testEntry struct {
	format    object.Format
	name      string
	mode      object.Mode
	targetID  object.ID
	targetObj object.Object
}

func (e *testEntry) Format() object.Format { return e.format }
func (e *testEntry) Name() string          { return e.name }
func (e *testEntry) Mode() object.Mode     { return e.mode }
func (e *testEntry) TargetID() object.ID   { return e.targetID }
func (e *testEntry) Object() (object.Object, bool) {
	return e.targetObj, e.targetObj != nil
}

func makeBlobEntry(name string, mode object.Mode, data []byte) (*testEntry, *testBlob) {
	b := newTestBlob(object.SHA1, data)
	return &testEntry{
		format:    object.SHA1,
		name:      name,
		mode:      mode,
		targetID:  b.ID(),
		targetObj: b,
	}, b
}

type testTree struct {
	format  object.Format
	id      object.ID
	entries []object.Entry
	rawWire []byte
}

func newTestTree(format object.Format, entries ...object.Entry) *testTree {
	if !format.Valid() {
		format = object.SHA1
	}
	var wire bytes.Buffer
	for _, e := range entries {
		fmt.Fprintf(&wire, "%s %s\x00", e.Mode().OctalText(), e.Name())
		wire.Write(e.TargetID().RawBytes())
	}
	raw := wire.Bytes()
	return &testTree{
		format:  format,
		id:      computeObjectID(format, object.KindTree, raw),
		entries: entries,
		rawWire: raw,
	}
}

func (t *testTree) Format() object.Format { return t.format }
func (t *testTree) Kind() object.Kind     { return object.KindTree }
func (t *testTree) ID() object.ID         { return t.id }
func (t *testTree) Size(context.Context) (uint64, error) {
	return uint64(len(t.rawWire)), nil
}
func (t *testTree) Open(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(t.rawWire)), nil
}

type testObjectReader struct {
	format  object.Format
	objects map[object.ID]object.Object
	errByID map[object.ID]error
}

func newTestObjectReader(format object.Format, objs ...object.Object) *testObjectReader {
	if !format.Valid() {
		format = object.SHA1
	}
	r := &testObjectReader{
		format:  format,
		objects: make(map[object.ID]object.Object, len(objs)),
		errByID: make(map[object.ID]error),
	}
	for _, o := range objs {
		r.objects[o.ID()] = o
	}
	return r
}

func (r *testObjectReader) Format() object.Format { return r.format }

func (r *testObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err, ok := r.errByID[id]; ok {
		return nil, err
	}
	if obj, ok := r.objects[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

type testRegexCompiler struct {
	mu         sync.Mutex
	seenOpts   []regex.CompileOptions
	concurrent bool
}

func (c *testRegexCompiler) Compile(ctx context.Context, pattern string, opts regex.CompileOptions) (regex.Matcher, error) {
	c.mu.Lock()
	c.seenOpts = append(c.seenOpts, opts)
	c.mu.Unlock()

	expr := pattern
	var flags strings.Builder
	if opts.Newline {
		flags.WriteByte('m')
	}
	if opts.CaseInsensitive {
		flags.WriteByte('i')
	}
	if flags.Len() > 0 {
		expr = "(?" + flags.String() + ")" + expr
	}
	if !opts.Newline && !opts.CaseInsensitive {
		if re, err := regexp.CompilePOSIX(pattern); err == nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if c.concurrent {
				return &testConcurrentMatcher{re: re}, nil
			}
			return &testNonConcurrentMatcher{re: re}, nil
		}
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	re.Longest()
	if c.concurrent {
		return &testConcurrentMatcher{re: re}, nil
	}
	return &testNonConcurrentMatcher{re: re}, nil
}

type testNonConcurrentMatcher struct {
	re      *regexp.Regexp
	scratch int // unguarded state to catch unsynchronized concurrent calls under -race
}

func (m *testNonConcurrentMatcher) Capabilities() regex.Capabilities {
	return regex.Capabilities{
		Ranges:         true,
		Captures:       true,
		UTF8:           true,
		ConcurrentSafe: false,
	}
}

func (m *testNonConcurrentMatcher) Search(ctx context.Context, req regex.Request) (regex.Match, error) {
	if err := ctx.Err(); err != nil {
		return regex.Match{}, err
	}
	m.scratch++
	start, end, ok := req.Bounds()
	if !ok {
		return regex.Match{}, &regex.EngineFailedError{Detail: "invalid bounds"}
	}
	idx := m.re.FindStringSubmatchIndex(req.Subject[start:end])
	if idx == nil {
		return regex.Match{}, nil
	}
	return indicesToMatch(idx, start, req.MaxGroups), nil
}

type testConcurrentMatcher struct {
	re *regexp.Regexp
}

func (m *testConcurrentMatcher) Capabilities() regex.Capabilities {
	return regex.Capabilities{
		Ranges:         true,
		Captures:       true,
		UTF8:           true,
		ConcurrentSafe: true,
	}
}

func (m *testConcurrentMatcher) Search(ctx context.Context, req regex.Request) (regex.Match, error) {
	if err := ctx.Err(); err != nil {
		return regex.Match{}, err
	}
	start, end, ok := req.Bounds()
	if !ok {
		return regex.Match{}, &regex.EngineFailedError{Detail: "invalid bounds"}
	}
	idx := m.re.FindStringSubmatchIndex(req.Subject[start:end])
	if idx == nil {
		return regex.Match{}, nil
	}
	return indicesToMatch(idx, start, req.MaxGroups), nil
}

func indicesToMatch(idx []int, offset int, maxGroups int) regex.Match {
	overall := regex.Span{Start: offset + idx[0], End: offset + idx[1], Matched: true}
	if maxGroups == 0 {
		return regex.Match{Matched: true, Range: overall}
	}
	groups := len(idx) / 2
	if maxGroups > 0 && groups > maxGroups {
		groups = maxGroups
	}
	spans := make([]regex.Span, groups)
	for g := 0; g < groups; g++ {
		s, e := idx[2*g], idx[2*g+1]
		if s >= 0 && e >= s {
			spans[g] = regex.Span{Start: offset + s, End: offset + e, Matched: true}
		}
	}
	return regex.Match{
		Matched: true,
		Range:   overall,
		Groups:  spans,
	}
}

type faultyMatcher struct {
	caps      regex.Capabilities
	searchErr error
	result    regex.Match
}

func (m *faultyMatcher) Capabilities() regex.Capabilities {
	return m.caps
}

func (m *faultyMatcher) Search(ctx context.Context, _ regex.Request) (regex.Match, error) {
	if err := ctx.Err(); err != nil {
		return regex.Match{}, err
	}
	if m.searchErr != nil {
		return regex.Match{}, m.searchErr
	}
	return m.result, nil
}

type unnamedTestAlgorithm struct{}

func (unnamedTestAlgorithm) Diff(ctx context.Context, oldLines, newLines []lines.Line) ([]lines.RangePair, error) {
	return lines.Myers().Diff(ctx, oldLines, newLines)
}

func (t *testTree) Entries(ctx context.Context) ([]object.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]object.Entry, len(t.entries))
	copy(out, t.entries)
	return out, nil
}
func (t *testTree) Entry(ctx context.Context, name string) (object.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, e := range t.entries {
		if e.Name() == name {
			return e, nil
		}
	}
	return nil, &object.MissingFieldError{Field: name}
}

func makeDirTreeEntry(name string, tree *testTree) *testEntry {
	return &testEntry{
		format:    object.SHA1,
		name:      name,
		mode:      object.ModeDir,
		targetID:  tree.ID(),
		targetObj: tree,
	}
}

func makeSide(path string, mode object.Mode, data []byte) (diff.Side, *testBlob) {
	b := newTestBlob(object.SHA1, data)
	e := &testEntry{
		format:    object.SHA1,
		name:      path,
		mode:      mode,
		targetID:  b.ID(),
		targetObj: b,
	}
	return diff.Side{
		Present: true,
		Path:    path,
		Mode:    mode,
		ID:      b.ID(),
		Entry:   e,
	}, b
}

func newMemObjectReader() *testObjectReader {
	return newTestObjectReader(object.SHA1)
}

func (r *testObjectReader) putBlob(data []byte) object.ID {
	b := newTestBlob(r.format, data)
	r.objects[b.ID()] = b
	return b.ID()
}

func bytesRepeat(b []byte, count int) []byte {
	out := make([]byte, 0, len(b)*count)
	for range count {
		out = append(out, b...)
	}
	return out
}

func makeDirEntry(name string, sub *testTree) *testEntry {
	return &testEntry{
		format:    sub.Format(),
		name:      name,
		mode:      object.ModeDir,
		targetID:  sub.ID(),
		targetObj: sub,
	}
}

func newTestRegexCompiler() regex.Compiler {
	base := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	return regex.CompilerFunc(func(ctx context.Context, pattern string, opts regex.CompileOptions) (regex.Matcher, error) {
		inner, err := base.Compile(ctx, pattern, opts)
		if err != nil {
			return nil, err
		}
		return &subjectContextMatcher{
			inner:   inner,
			pattern: pattern,
			opts:    opts,
		}, nil
	})
}

type subjectContextMatcher struct {
	inner   regex.Matcher
	pattern string
	opts    regex.CompileOptions
}

func (m *subjectContextMatcher) Capabilities() regex.Capabilities {
	caps := m.inner.Capabilities()
	caps.SubjectContext = true
	return caps
}

func (m *subjectContextMatcher) Search(ctx context.Context, req regex.Request) (regex.Match, error) {
	if err := ctx.Err(); err != nil {
		return regex.Match{}, err
	}
	start, end, ok := req.Bounds()
	if !ok {
		return regex.Match{}, &regex.EngineFailedError{Detail: "invalid bounds"}
	}
	searchText := req.Subject[start:end]
	offset := start
	if req.NotBOL && strings.HasPrefix(m.pattern, "^") {
		nl := strings.IndexByte(searchText, '\n')
		if nl < 0 || !m.opts.Newline {
			return regex.Match{}, nil
		}
		searchText = searchText[nl+1:]
		offset += nl + 1
	}
	res, err := m.inner.Search(ctx, regex.Request{
		Subject:   searchText,
		MaxGroups: req.MaxGroups,
	})
	if err != nil || !res.Matched {
		return res, err
	}
	res.Range.Start += offset
	res.Range.End += offset
	for i := range res.Groups {
		if res.Groups[i].Matched {
			res.Groups[i].Start += offset
			res.Groups[i].End += offset
		}
	}
	return res, nil
}

type boolSubjectContextMatcher struct {
	inner regex.Matcher
}

func (boolSubjectContextMatcher) Capabilities() regex.Capabilities {
	return regex.Capabilities{
		SubjectContext: true,
		ConcurrentSafe: true,
	}
}

func (m boolSubjectContextMatcher) Search(ctx context.Context, req regex.Request) (regex.Match, error) {
	req.MaxGroups = 0
	res, err := m.inner.Search(ctx, req)
	if err != nil {
		return regex.Match{}, err
	}
	return regex.Match{Matched: res.Matched}, nil
}

type noSubjectContextMatcher struct {
	inner regex.Matcher
}

func (noSubjectContextMatcher) Capabilities() regex.Capabilities {
	return regex.Capabilities{
		Ranges:         true,
		Captures:       true,
		SubjectContext: false,
		ConcurrentSafe: true,
	}
}

func (m noSubjectContextMatcher) Search(ctx context.Context, req regex.Request) (regex.Match, error) {
	return m.inner.Search(ctx, req)
}
