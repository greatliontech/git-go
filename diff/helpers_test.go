package diff_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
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
	r         *bytes.Reader
	closed    atomic.Bool
	closeErr  error
	readErr   error
	onClose   func()
	closeCall *atomic.Int64
}

func (rc *trackedReadCloser) Read(p []byte) (int, error) {
	if rc.readErr != nil {
		return 0, rc.readErr
	}
	return rc.r.Read(p)
}

func (rc *trackedReadCloser) Close() error {
	if rc.closed.CompareAndSwap(false, true) {
		if rc.closeCall != nil {
			rc.closeCall.Add(1)
		}
		if rc.onClose != nil {
			rc.onClose()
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

	sizeCalls  atomic.Int64
	openCalls  atomic.Int64
	closeCalls atomic.Int64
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
	return &trackedReadCloser{
		r:         bytes.NewReader(b.data),
		readErr:   b.readErr,
		closeErr:  b.closeErr,
		closeCall: &b.closeCalls,
	}, nil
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

type testTree struct {
	format       object.Format
	id           object.ID
	kindOverride object.Kind
	entries      []object.Entry
	entriesErr   error
	rawWire      []byte
	openErr      error
	readErr      error
	closeErr     error

	entriesCalls atomic.Int64
	openCalls    atomic.Int64
	closeCalls   atomic.Int64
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
func (t *testTree) Kind() object.Kind {
	if t.kindOverride != 0 {
		return t.kindOverride
	}
	return object.KindTree
}
func (t *testTree) ID() object.ID { return t.id }

func (t *testTree) Size(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return uint64(len(t.rawWire)), nil
}

func (t *testTree) Open(ctx context.Context) (io.ReadCloser, error) {
	t.openCalls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.openErr != nil {
		return nil, t.openErr
	}
	return &trackedReadCloser{
		r:         bytes.NewReader(t.rawWire),
		readErr:   t.readErr,
		closeErr:  t.closeErr,
		closeCall: &t.closeCalls,
	}, nil
}

func (t *testTree) Entries(ctx context.Context) ([]object.Entry, error) {
	t.entriesCalls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.entriesErr != nil {
		return nil, t.entriesErr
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

type testObjectReader struct {
	format  object.Format
	objects map[object.ID]object.Object
	errByID map[object.ID]error
}

func newTestObjectReader(format object.Format, objs ...object.Object) *testObjectReader {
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

func makeDirEntry(name string, sub *testTree) *testEntry {
	return &testEntry{
		format:    sub.Format(),
		name:      name,
		mode:      object.ModeDir,
		targetID:  sub.ID(),
		targetObj: sub,
	}
}

type anchorSelector struct {
	prefixes    []string
	hasWildcard bool
	allowStop   bool
	stopOnName  string
	calls       *atomic.Int64
}

func (s *anchorSelector) AllowsStopSiblingScan() bool {
	return s != nil && s.allowStop
}

func (s *anchorSelector) MaxDepthAnchors() (bool, []string) {
	if s == nil {
		return false, nil
	}
	return s.hasWildcard, slices.Clone(s.prefixes)
}

func (s *anchorSelector) Select(ctx context.Context, in diff.SelectInput) (diff.Selection, error) {
	if s.calls != nil {
		s.calls.Add(1)
	}
	if err := ctx.Err(); err != nil {
		return diff.Selection{}, err
	}
	if s.stopOnName != "" && in.Path == s.stopOnName {
		return diff.Selection{
			Select:          false,
			Descendants:     diff.DescendantsExclude,
			StopSiblingScan: true,
		}, nil
	}
	if len(s.prefixes) == 0 {
		return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
	}
	leading := false
	for _, raw := range s.prefixes {
		norm := strings.TrimRight(raw, "/")
		if norm == "" || in.Path == norm || strings.HasPrefix(in.Path, norm+"/") {
			return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
		}
		if in.Kind == diff.SubjectDirectory && strings.HasPrefix(norm, in.Path+"/") {
			leading = true
		}
	}
	if leading {
		return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
	}
	return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, nil
}

func (s *anchorSelector) SelectComponents(ctx context.Context, in diff.StructuralSelectInput) (diff.Selection, error) {
	if s.calls != nil {
		s.calls.Add(1)
	}
	if err := ctx.Err(); err != nil {
		return diff.Selection{}, err
	}
	joined := strings.Join(in.Components, "/")
	for _, c := range in.Components {
		if c == "." || c == ".." || strings.IndexByte(c, '/') >= 0 {
			return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, nil
		}
	}
	return s.Select(ctx, diff.SelectInput{
		Path:  joined,
		Kind:  in.Kind,
		Shape: in.Shape,
	})
}

type wrappingSelector struct {
	inner diff.Selector
}

func (w wrappingSelector) UnwrapSelector() diff.Selector {
	return w.inner
}

func (w wrappingSelector) Select(ctx context.Context, in diff.SelectInput) (diff.Selection, error) {
	return w.inner.Select(ctx, in)
}
