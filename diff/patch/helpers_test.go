package patch

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	mergetext "github.com/greatliontech/git-go/merge/text"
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

func mustMemBlob(format object.Format, data []byte) object.Blob {
	b, err := object.NewBlob(context.Background(), format, object.NewBytesContent(data))
	if err != nil {
		panic(err)
	}
	return b
}

type trackedReadCloser struct {
	r         *bytes.Reader
	closed    atomic.Bool
	closeErr  error
	readErr   error
	closeCall *atomic.Int64
}

func (rc *trackedReadCloser) Read(p []byte) (int, error) {
	if rc.readErr != nil {
		return 0, rc.readErr
	}
	return rc.r.Read(p)
}

func (rc *trackedReadCloser) Close() error {
	if rc.closed.CompareAndSwap(false, true) && rc.closeCall != nil {
		rc.closeCall.Add(1)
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
	callOrder  *[]string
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
	if b.orderMu != nil && b.callOrder != nil {
		b.orderMu.Lock()
		*b.callOrder = append(*b.callOrder, "size:"+b.label)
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
	if b.orderMu != nil && b.callOrder != nil {
		b.orderMu.Lock()
		*b.callOrder = append(*b.callOrder, "open:"+b.label)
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
func (t *testTree) Size(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return uint64(len(t.rawWire)), nil
}
func (t *testTree) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(t.rawWire)), nil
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

func (r *testObjectReader) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, o := range objs {
		if err, ok := r.errByID[o.ID()]; ok {
			return err
		}
		r.objects[o.ID()] = o
	}
	return nil
}

func (r *testObjectReader) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, r.format, 0, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	var matches []object.ID
	for id := range r.objects {
		if object.MatchesPrefix(id, norm) {
			matches = append(matches, id)
		}
	}
	object.SortIDs(matches)
	switch len(matches) {
	case 0:
		return object.ID{}, &object.MissingObjectError{}
	case 1:
		return matches[0], nil
	default:
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: norm, Candidates: matches}
	}
}

type mapProfileResolver struct {
	profiles map[string]content.PathProfile
	err      error
}

func (m *mapProfileResolver) ResolveProfile(ctx context.Context, path string) (content.PathProfile, error) {
	if err := ctx.Err(); err != nil {
		return content.PathProfile{}, err
	}
	if m.err != nil {
		return content.PathProfile{}, m.err
	}
	if prof, ok := m.profiles[path]; ok {
		return prof, nil
	}
	return content.DefaultProfile(), nil
}

type textconvCacheKey struct {
	sideID   object.ID
	identity string
}

type memTextconvCache struct {
	mu      sync.Mutex
	entries map[textconvCacheKey][]byte
	getErr  error
	putErr  error
	hits    int
	puts    int
}

func newMemTextconvCache() *memTextconvCache {
	return &memTextconvCache{
		entries: make(map[textconvCacheKey][]byte),
	}
}

func (c *memTextconvCache) Lookup(ctx context.Context, key textconvCacheKey) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.getErr != nil {
		return nil, false, c.getErr
	}
	val, ok := c.entries[key]
	if ok {
		c.hits++
		return bytes.Clone(val), true, nil
	}
	return nil, false, nil
}

func (c *memTextconvCache) Store(ctx context.Context, key textconvCacheKey, converted []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.putErr != nil {
		return c.putErr
	}
	c.puts++
	c.entries[key] = bytes.Clone(converted)
	return nil
}

func newTestThreeWayMerger() ThreeWayMerger {
	return ThreeWayMergerFunc(func(ctx context.Context, req ThreeWayMergeRequest) (ThreeWayMergeResult, error) {
		opts := mergetext.DefaultOptions()
		opts.Profile = mergetext.ProfileTree
		switch req.Favor {
		case ThreeWayFavorOurs:
			opts.Favor = mergetext.FavorOurs
		case ThreeWayFavorTheirs:
			opts.Favor = mergetext.FavorTheirs
		}
		if req.Union {
			opts.Attributes = mergetext.StaticAttributes(mergetext.PathAttributes{
				Merge: mergetext.ValueMergeAttr(mergetext.DriverUnion),
			})
			res, err := mergetext.Merge(ctx, opts, mergetext.Request{
				Base:        req.Base,
				Ours:        req.Ours,
				Theirs:      req.Theirs,
				Path:        req.Path,
				BaseLabel:   "base",
				OursLabel:   "ours",
				TheirsLabel: "theirs",
			})
			if err != nil {
				return ThreeWayMergeResult{}, err
			}
			var out []byte
			if res.Clean {
				out = res.Content
			}
			return ThreeWayMergeResult{
				Clean:          res.Clean,
				BinaryConflict: res.BinaryConflict,
				Content:        out,
			}, nil
		}
		analysis, err := mergetext.Analyze(ctx, opts, mergetext.Request{
			Base:        req.Base,
			Ours:        req.Ours,
			Theirs:      req.Theirs,
			Path:        req.Path,
			BaseLabel:   "base",
			OursLabel:   "ours",
			TheirsLabel: "theirs",
		})
		if err != nil {
			return ThreeWayMergeResult{}, err
		}
		if analysis.UnresolvedCount() == 0 {
			rendered, err := mergetext.Render(ctx, analysis, mergetext.DefaultRenderOptions())
			if err != nil {
				return ThreeWayMergeResult{}, err
			}
			settlements := make([]ThreeWaySettlement, len(rendered.Settlements))
			for i, st := range rendered.Settlements {
				settlements[i] = ThreeWaySettlement{
					Kind:   string(st.Kind),
					Base:   st.Base,
					Ours:   st.Ours,
					Theirs: st.Theirs,
					Result: st.Result,
				}
			}
			return ThreeWayMergeResult{
				Clean:       true,
				Content:     rendered.Content,
				Settlements: settlements,
			}, nil
		}
		conflicts := make([]ThreeWayConflict, 0, analysis.UnresolvedCount())
		for _, ar := range analysis.Regions {
			if ar.Region.Kind == mergetext.RegionConflict && !ar.Settled {
				conflicts = append(conflicts, ThreeWayConflict{
					Base:   ar.Region.Base,
					Ours:   ar.Region.Ours,
					Theirs: ar.Region.Theirs,
				})
			}
		}
		return ThreeWayMergeResult{
			Clean:     false,
			Conflicts: conflicts,
		}, nil
	})
}

func newTestThreeWayPresenter() ThreeWayPresenter {
	return ThreeWayPresenterFunc(func(ctx context.Context, req ThreeWayMergeRequest, res ThreeWayMergeResult) ([]byte, []ThreeWayConflict, error) {
		if res.BinaryConflict {
			return bytes.Clone(req.Ours), res.Conflicts, nil
		}
		opts := mergetext.DefaultOptions()
		opts.Profile = mergetext.ProfileTree
		mRes, err := mergetext.Merge(ctx, opts, mergetext.Request{
			Base:        req.Base,
			Ours:        req.Ours,
			Theirs:      req.Theirs,
			Path:        req.Path,
			BaseLabel:   "base",
			OursLabel:   "ours",
			TheirsLabel: "theirs",
		})
		if err != nil {
			return nil, nil, err
		}
		conflicts := make([]ThreeWayConflict, len(mRes.Conflicts))
		for i, c := range mRes.Conflicts {
			conflicts[i] = ThreeWayConflict{
				Base:   c.Base,
				Ours:   c.Ours,
				Theirs: c.Theirs,
				Result: c.Result,
			}
		}
		return mRes.Content, conflicts, nil
	})
}

func buildBenchPatchFixture(tb testing.TB) ([]byte, []byte, diff.TreeDifference, Patch) {
	tb.Helper()
	ctx := context.Background()
	var oldBuf, newBuf bytes.Buffer
	for i := range 600 {
		fmt.Fprintf(&oldBuf, "func handler_%04d(x int) int { return x + %d }\n", i, i)
		if i%45 == 10 {
			fmt.Fprintf(&newBuf, "func handler_%04d(x int) int {\n\treturn x*%d + 1\n}\n", i, i)
		} else {
			fmt.Fprintf(&newBuf, "func handler_%04d(x int) int { return x + %d }\n", i, i)
		}
	}
	oldBytes := bytes.Clone(oldBuf.Bytes())
	newBytes := bytes.Clone(newBuf.Bytes())

	oldBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(oldBytes))
	if err != nil {
		tb.Fatal(err)
	}
	newBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(newBytes))
	if err != nil {
		tb.Fatal(err)
	}
	oldEnt, err := object.NewEntry("handlers.go", object.ModeRegular, oldBlob)
	if err != nil {
		tb.Fatal(err)
	}
	newEnt, err := object.NewEntry("handlers.go", object.ModeRegular, newBlob)
	if err != nil {
		tb.Fatal(err)
	}

	td := diff.TreeDifference{
		Status: diff.StatusModified,
		Old: diff.Side{
			Present: true,
			Path:    "handlers.go",
			Mode:    object.ModeRegular,
			ID:      oldBlob.ID(),
			Entry:   oldEnt,
		},
		New: diff.Side{
			Present: true,
			Path:    "handlers.go",
			Mode:    object.ModeRegular,
			ID:      newBlob.ID(),
			Entry:   newEnt,
		},
	}
	built, err := Build(ctx, []diff.TreeDifference{td}, DefaultBuildOptions())
	if err != nil {
		tb.Fatal(err)
	}
	wire, err := Format(ctx, built, DefaultRenderOptions())
	if err != nil {
		tb.Fatal(err)
	}
	return oldBytes, wire, td, built
}
