package pack_test

import (
	"bytes"
	"context"
	"errors"
	"hash/crc32"
	"io"
	"io/fs"
	"slices"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/replace"
	"pgregory.net/rapid"
)

func compressZlibTest(t *testing.T, data []byte) []byte {
	t.Helper()
	comp, err := zlibstream.Deflate(data, zlibstream.DefaultCompression)
	if err != nil {
		t.Fatalf("zlibstream.Deflate: %v", err)
	}
	return comp
}

type testPackPinRegistry struct {
	mu          sync.Mutex
	active      map[string]int
	invalidated map[string]bool
	deferred    map[string]bool
}

func newTestPackPinRegistry() *testPackPinRegistry {
	return &testPackPinRegistry{
		active:      make(map[string]int),
		invalidated: make(map[string]bool),
		deferred:    make(map[string]bool),
	}
}

func (r *testPackPinRegistry) AcquirePin(packID string, id object.ID, verify func() bool) (*testPackPin, bool) {
	if verify != nil && !verify() {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.invalidated[packID] {
		return nil, false
	}
	r.active[packID]++
	return &testPackPin{reg: r, packID: packID, id: id}, true
}

func (r *testPackPinRegistry) HasActivePins(packID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active[packID] > 0
}

func (r *testPackPinRegistry) MarkDeferred(packID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deferred[packID] = true
}

func (r *testPackPinRegistry) InvalidatePack(packID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.invalidated[packID] = true
}

type testPackPin struct {
	reg      *testPackPinRegistry
	packID   string
	id       object.ID
	once     sync.Once
	released bool
}

func (p *testPackPin) PackID() string      { return p.packID }
func (p *testPackPin) ObjectID() object.ID { return p.id }

func (p *testPackPin) Valid() bool {
	p.reg.mu.Lock()
	defer p.reg.mu.Unlock()
	return !p.released && !p.reg.invalidated[p.packID]
}

func (p *testPackPin) Release() error {
	p.once.Do(func() {
		p.reg.mu.Lock()
		p.released = true
		p.reg.active[p.packID]--
		p.reg.mu.Unlock()
	})
	return nil
}

type stubStoredEntryReader struct {
	format object.Format
	pins   *testPackPinRegistry
	objs   map[object.ID]object.Object
	packed map[object.ID]stubPackedEntry
}

type stubPackedEntry struct {
	packID     string
	kind       object.Kind
	size       uint64
	uncompSize uint64
	isDelta    bool
	baseID     object.ID
	compressed []byte
	crc        uint32
}

func (s *stubStoredEntryReader) Format() object.Format { return s.format }

func (s *stubStoredEntryReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	obj, ok := s.objs[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func (s *stubStoredEntryReader) ReadStoredEntry(ctx context.Context, id object.ID) (pack.StoredEntry, bool, error) {
	if err := pack.AdmitStoredEntryLookup(ctx, s.format, id); err != nil {
		return pack.StoredEntry{}, false, err
	}
	if _, ok := s.objs[id]; !ok {
		return pack.StoredEntry{}, false, &object.MissingObjectError{ID: id}
	}
	pe, ok := s.packed[id]
	if !ok {
		return pack.StoredEntry{}, false, nil
	}
	pin, acquired := s.pins.AcquirePin(pe.packID, id, func() bool { return true })
	if !acquired {
		return pack.StoredEntry{}, false, nil
	}
	stream := pack.NewCheckedEntryStream(
		ctx,
		id,
		uint64(len(pe.compressed)),
		pin,
		nil,
		io.NopCloser(bytes.NewReader(pe.compressed)),
	)
	uncompSize := pe.uncompSize
	if uncompSize == 0 {
		uncompSize = pe.size
	}
	return pack.StoredEntry{
		ID:               id,
		Kind:             pe.kind,
		ObjectSize:       pe.size,
		UncompressedSize: uncompSize,
		CompressedSize:   uint64(len(pe.compressed)),
		Checksum:         pe.crc,
		IsDelta:          pe.isDelta,
		BaseID:           pe.baseID,
		Stream:           stream,
		Pin:              pin,
	}, true, nil
}

type testWrappedStore struct {
	object.ReaderDecorator
}

func (w *testWrappedStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return w.Base.Object(ctx, id)
}

type testAnyUnwrapperReader struct {
	inner object.Reader
}

func (a *testAnyUnwrapperReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return a.inner.Object(ctx, id)
}

func (a *testAnyUnwrapperReader) UnwrapDecorator() any { return a.inner }

type testInterceptingStoredEntryReader struct {
	base  object.Reader
	block bool
}

type blockingStoredEntrySource struct {
	r *testInterceptingStoredEntryReader
}

func (b blockingStoredEntrySource) Format() object.Format {
	if f, ok := object.UnwrapAs[object.Formatter](b.r.base); ok {
		return f.Format()
	}
	return object.SHA1
}

func (b blockingStoredEntrySource) ReadStoredEntry(ctx context.Context, id object.ID) (pack.StoredEntry, bool, error) {
	if err := pack.AdmitStoredEntryLookup(ctx, b.Format(), id); err != nil {
		return pack.StoredEntry{}, false, err
	}
	obj, err := b.r.base.Object(ctx, id)
	if err != nil {
		return pack.StoredEntry{}, false, err
	}
	if _, err := obj.Size(ctx); err != nil {
		return pack.StoredEntry{}, false, err
	}
	if b.r.block {
		return pack.StoredEntry{}, false, nil
	}
	return pack.ReadStoredEntry(ctx, b.r.base, id)
}

func (r *testInterceptingStoredEntryReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.base.Object(ctx, id)
}

func (r *testInterceptingStoredEntryReader) UnwrapStore() object.Reader { return r.base }

func (r *testInterceptingStoredEntryReader) InterceptedCapabilities() []any {
	return []any{blockingStoredEntrySource{r: r}}
}

type testMultiStore struct {
	format  object.Format
	members []object.Reader
}

func (m *testMultiStore) Format() object.Format { return m.format }
func (m *testMultiStore) MemberReaders() []object.Reader {
	return slices.Clone(m.members)
}
func (m *testMultiStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	for _, member := range m.members {
		if obj, err := member.Object(ctx, id); err == nil {
			return obj, nil
		}
	}
	return nil, &object.MissingObjectError{ID: id}
}

func TestStalePinAndPackPinRegistry(t *testing.T) {
	ctx := context.Background()
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("hello pack\n")))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	id := blob.ID()

	staleErr := &pack.StalePinError{ID: id, Reason: "pack unlinked"}
	if !errors.Is(staleErr, pack.ErrStalePin) || staleErr.Error() == "" {
		t.Fatalf("expected %v to match ErrStalePin", staleErr)
	}

	reg := newTestPackPinRegistry()
	pin, ok := reg.AcquirePin("pack-1", id, func() bool { return true })
	if !ok || !pin.Valid() || !reg.HasActivePins("pack-1") {
		t.Fatalf("expected active valid pin")
	}
	reg.MarkDeferred("pack-1")
	if err := pin.Release(); err != nil || reg.HasActivePins("pack-1") {
		t.Fatalf("expected pin release")
	}

	cs := pack.NewCheckedEntryStream(ctx, id, 4, nil, nil, io.NopCloser(bytes.NewReader([]byte("abcd"))))
	if err := cs.Close(); err != nil {
		t.Fatalf("cs.Close: %v", err)
	}
	var b [1]byte
	if _, err := cs.Read(b[:]); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("checkedEntryStream.Read after Close = %v, want fs.ErrClosed", err)
	}
}

func TestStoredEntrySourcePrecedencePinsVerifyingAndUnwrappers(t *testing.T) {
	ctx := context.Background()
	payload := []byte("stored entry payload content\n")
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	id := blob.ID()

	compressed := compressZlibTest(t, payload)
	hdrBytes := []byte{0x30 | byte(len(payload)&0x0f), byte(len(payload) >> 4)}
	crc := crc32.ChecksumIEEE(append(slices.Clone(hdrBytes), compressed...))

	s1 := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs:   map[object.ID]object.Object{id: blob},
		packed: map[object.ID]stubPackedEntry{},
	}
	s2 := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs:   map[object.ID]object.Object{id: blob},
		packed: map[object.ID]stubPackedEntry{
			id: {
				packID:     "pack-test-1",
				kind:       object.KindBlob,
				size:       uint64(len(payload)),
				compressed: compressed,
				crc:        crc,
			},
		},
	}
	sMissing := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs:   map[object.ID]object.Object{},
		packed: map[object.ID]stubPackedEntry{},
	}

	// Opening precedence: wrong format -> FormatMismatchError ahead of cancellation.
	sha256Blob, err := object.NewBlob(ctx, object.SHA256, object.NewBytesContent(payload))
	if err != nil {
		t.Fatalf("NewBlob sha256: %v", err)
	}
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := pack.ReadStoredEntry(cancCtx, s2, sha256Blob.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch ahead of cancel, got %v", err)
	}

	// Absent ID (unset or null) -> ErrNotFound (MissingObjectError) ahead of cancellation.
	nullID, _ := object.SHA1.NullID()
	for _, badID := range []object.ID{{}, nullID} {
		if _, _, err := pack.ReadStoredEntry(cancCtx, s2, badID); !errors.Is(err, object.ErrNotFound) {
			t.Fatalf("expected ErrNotFound for absent ID %v ahead of cancel, got %v", badID, err)
		}
	}

	// Valid ID with cancelled context -> context.Canceled.
	if _, _, err := pack.ReadStoredEntry(cancCtx, s2, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Plain store (s1) holds object but has no stored entry -> (StoredEntry{}, false, nil).
	entry1, avail1, err := pack.ReadStoredEntry(ctx, s1, id)
	if err != nil || avail1 || entry1.Stream != nil {
		t.Fatalf("expected unavailable stored entry on s1, got avail=%v err=%v", avail1, err)
	}

	// Packed store (s2) returns stored entry with active pin and populated SourcePackID.
	entry2, avail2, err := pack.ReadStoredEntry(ctx, s2, id)
	if err != nil || !avail2 {
		t.Fatalf("expected available stored entry from s2, got avail=%v err=%v", avail2, err)
	}
	if entry2.SourcePackID != "pack-test-1" {
		t.Fatalf("entry2.SourcePackID = %q, want %q", entry2.SourcePackID, "pack-test-1")
	}
	if !s2.pins.HasActivePins("pack-test-1") {
		t.Fatalf("expected active pin on pack-test-1")
	}
	s2.pins.MarkDeferred("pack-test-1")
	if !entry2.Pin.Valid() {
		t.Fatalf("expected pin to remain valid while deferred")
	}
	gotCompressed, err := io.ReadAll(entry2.Stream)
	if err != nil || !bytes.Equal(gotCompressed, compressed) {
		t.Fatalf("ReadAll(entry2.Stream): err=%v", err)
	}
	if s2.pins.HasActivePins("pack-test-1") {
		t.Fatalf("expected pin to be released immediately on stream EOF")
	}
	if err := entry2.Close(); err != nil {
		t.Fatalf("entry2.Close: %v", err)
	}

	// Test StoreUnwrapper decorator forwarding.
	wrapped := &testWrappedStore{ReaderDecorator: object.ReaderDecorator{Base: s2}}
	wEntry, wAvail, err := pack.ReadStoredEntry(ctx, wrapped, id)
	if err != nil || !wAvail {
		t.Fatalf("ReadStoredEntry(wrapped): avail=%v err=%v", wAvail, err)
	}
	_ = wEntry.Close()

	// Test MemberReaderProvider forwarding (first member missing, second member has stored entry).
	multi := &testMultiStore{format: object.SHA1, members: []object.Reader{sMissing, wrapped}}
	mEntry, mAvail, err := pack.ReadStoredEntry(ctx, multi, id)
	if err != nil || !mAvail {
		t.Fatalf("ReadStoredEntry(multi): avail=%v err=%v", mAvail, err)
	}
	_ = mEntry.Close()

	// Test MemberReaderProvider when all members miss -> ErrNotFound.
	emptyMulti := &testMultiStore{format: object.SHA1, members: []object.Reader{sMissing}}
	if _, _, err := pack.ReadStoredEntry(ctx, emptyMulti, id); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("ReadStoredEntry(emptyMulti): got %v, want ErrNotFound", err)
	}

	// Test NewVerifyingReader over StoredEntrySource.
	vr := object.NewVerifyingReader(s2)
	vEntry, vAvail, err := pack.ReadStoredEntry(ctx, vr, id)
	if err != nil || !vAvail {
		t.Fatalf("ReadStoredEntry(vr): avail=%v err=%v", vAvail, err)
	}
	if _, err := io.ReadAll(vEntry.Stream); err != nil {
		t.Fatalf("ReadAll(vEntry.Stream): %v", err)
	}
	_ = vEntry.Close()

	// Test pin invalidation mid-stream -> ErrStalePin.
	vEntry2, vAvail2, err := pack.ReadStoredEntry(ctx, s2, id)
	if err != nil || !vAvail2 {
		t.Fatalf("ReadStoredEntry(s2): avail=%v err=%v", vAvail2, err)
	}
	s2.pins.InvalidatePack("pack-test-1")
	if _, err := io.ReadAll(vEntry2.Stream); !errors.Is(err, pack.ErrStalePin) {
		t.Fatalf("expected ErrStalePin after InvalidatePack, got %v", err)
	}
	_ = vEntry2.Close()

	// Test CapabilityInterceptor precedence ahead of StoreUnwrapper:
	// construct s3 with active, non-invalidated pins so bypassing interception
	// would wrongly succeed and return avail=true.
	s3 := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs:   map[object.ID]object.Object{id: blob},
		packed: map[object.ID]stubPackedEntry{
			id: {
				packID:     "pack-test-3",
				kind:       object.KindBlob,
				size:       uint64(len(payload)),
				compressed: compressed,
				crc:        crc,
			},
		},
	}
	interceptBlocked := &testInterceptingStoredEntryReader{base: s3, block: true}
	ibEntry, ibAvail, err := pack.ReadStoredEntry(ctx, interceptBlocked, id)
	if err != nil || ibAvail || ibEntry.Stream != nil {
		t.Fatalf("ReadStoredEntry(interceptBlocked): avail=%v err=%v, want unavailable without error", ibAvail, err)
	}
	// Also through AnyUnwrapper (DecoratorUnwrapper) ahead of StoreUnwrapper.
	anyWrappedBlocked := &testAnyUnwrapperReader{inner: interceptBlocked}
	abEntry, abAvail, err := pack.ReadStoredEntry(ctx, anyWrappedBlocked, id)
	if err != nil || abAvail || abEntry.Stream != nil {
		t.Fatalf("ReadStoredEntry(anyWrappedBlocked): avail=%v err=%v, want unavailable without error", abAvail, err)
	}
	anyWrappedOpen := &testAnyUnwrapperReader{inner: &testInterceptingStoredEntryReader{base: s3, block: false}}
	aoEntry, aoAvail, err := pack.ReadStoredEntry(ctx, anyWrappedOpen, id)
	if err != nil || !aoAvail {
		t.Fatalf("ReadStoredEntry(anyWrappedOpen): avail=%v err=%v, want available", aoAvail, err)
	}
	_ = aoEntry.Close()

	var nilEntry *pack.StoredEntry
	if err := nilEntry.Close(); err != nil {
		t.Fatalf("(*StoredEntry)(nil).Close() = %v, want nil", err)
	}

	// Stacked uncomparable and mixed comparable/uncomparable value-type decorators must not panic in ReadStoredEntry.
	uncompInner := uncomparableStoredEntryDecorator{ReaderDecorator: object.ReaderDecorator{Base: s3}, hook: func() {}}
	uncompOuter := uncomparableStoredEntryDecorator{ReaderDecorator: object.ReaderDecorator{Base: uncompInner}, hook: func() {}}
	ucEntry, ucAvail, err := pack.ReadStoredEntry(ctx, uncompOuter, id)
	if err != nil || !ucAvail {
		t.Fatalf("ReadStoredEntry(uncompOuter): avail=%v err=%v", ucAvail, err)
	}
	_ = ucEntry.Close()

	dynInnerUncomp := dynAnyUnwrapperReader{inner: s3, v: []string{"uncomp"}}
	dynOuterComp := dynAnyUnwrapperReader{inner: dynInnerUncomp, v: "ok"}
	dcEntry1, dcAvail1, err := pack.ReadStoredEntry(ctx, dynOuterComp, id)
	if err != nil || !dcAvail1 {
		t.Fatalf("ReadStoredEntry(dynOuterComp -> dynInnerUncomp): avail=%v err=%v", dcAvail1, err)
	}
	_ = dcEntry1.Close()

	dynInnerComp := dynAnyUnwrapperReader{inner: s3, v: "ok"}
	dynOuterUncomp := dynAnyUnwrapperReader{inner: dynInnerComp, v: []string{"uncomp"}}
	dcEntry2, dcAvail2, err := pack.ReadStoredEntry(ctx, dynOuterUncomp, id)
	if err != nil || !dcAvail2 {
		t.Fatalf("ReadStoredEntry(dynOuterUncomp -> dynInnerComp): avail=%v err=%v", dcAvail2, err)
	}
	_ = dcEntry2.Close()

	dynOuterUncomp2 := dynAnyUnwrapperReader{inner: dynInnerUncomp, v: []string{"other-uncomp"}}
	dcEntry3, dcAvail3, err := pack.ReadStoredEntry(ctx, dynOuterUncomp2, id)
	if err != nil || !dcAvail3 {
		t.Fatalf("ReadStoredEntry(dynOuterUncomp2 -> dynInnerUncomp): avail=%v err=%v", dcAvail3, err)
	}
	_ = dcEntry3.Close()
}

type dynAnyUnwrapperReader struct {
	inner object.Reader
	v     any
}

func (d dynAnyUnwrapperReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return d.inner.Object(ctx, id)
}

func (d dynAnyUnwrapperReader) UnwrapDecorator() any { return d.inner }

type uncomparableStoredEntryDecorator struct {
	object.ReaderDecorator
	hook func()
}

func (d uncomparableStoredEntryDecorator) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if d.hook != nil {
		d.hook()
	}
	return d.Base.Object(ctx, id)
}

func FuzzStoredEntrySourceAndPinRegistry(f *testing.F) {
	f.Add([]byte("alpha"), true)
	f.Add([]byte("beta-payload"), false)
	f.Fuzz(func(t *testing.T, payload []byte, deferPack bool) {
		if len(payload) > 4096 {
			return
		}
		ctx := context.Background()
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
		if err != nil {
			t.Fatalf("NewBlob: %v", err)
		}
		id := blob.ID()
		compressed := compressZlibTest(t, payload)
		crc := crc32.ChecksumIEEE(compressed)
		src := &stubStoredEntryReader{
			format: object.SHA1,
			pins:   newTestPackPinRegistry(),
			objs:   map[object.ID]object.Object{id: blob},
			packed: map[object.ID]stubPackedEntry{
				id: {
					packID:     "pack-fuzz",
					kind:       object.KindBlob,
					size:       uint64(len(payload)),
					compressed: compressed,
					crc:        crc,
				},
			},
		}
		entry, avail, err := pack.ReadStoredEntry(ctx, src, id)
		if err != nil || !avail {
			t.Fatalf("ReadStoredEntry: avail=%v err=%v", avail, err)
		}
		if deferPack {
			src.pins.MarkDeferred("pack-fuzz")
		}
		if !entry.Pin.Valid() {
			t.Fatalf("expected pin to remain valid")
		}
		data, err := io.ReadAll(entry.Stream)
		if err != nil || !bytes.Equal(data, compressed) {
			t.Fatalf("ReadAll: err=%v", err)
		}
		if src.pins.HasActivePins("pack-fuzz") {
			t.Fatalf("expected pin released after EOF")
		}
		_ = entry.Close()
	})
}

func TestStoredDeltaReuseHonorsIslandBoundaries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	core := bytes.Repeat([]byte("stored-delta-island-shared-payload-0123456789\n"), 48)
	baseBytes := append(slices.Clone(core), []byte("base-tail\n")...)
	targetBytes := append(slices.Clone(core), []byte("target-tail\n")...)

	baseBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(baseBytes))
	if err != nil {
		t.Fatalf("NewBlob base: %v", err)
	}
	targetBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(targetBytes))
	if err != nil {
		t.Fatalf("NewBlob target: %v", err)
	}

	rawDelta := delta.Encode(baseBytes, targetBytes)
	compBase := compressZlibTest(t, baseBytes)
	compDelta := compressZlibTest(t, rawDelta)

	newStore := func() *stubStoredEntryReader {
		return &stubStoredEntryReader{
			format: object.SHA1,
			pins:   newTestPackPinRegistry(),
			objs: map[object.ID]object.Object{
				baseBlob.ID():   baseBlob,
				targetBlob.ID(): targetBlob,
			},
			packed: map[object.ID]stubPackedEntry{
				baseBlob.ID(): {
					packID:     "pack-isl-reuse",
					kind:       object.KindBlob,
					size:       uint64(len(baseBytes)),
					compressed: compBase,
				},
				targetBlob.ID(): {
					packID:     "pack-isl-reuse",
					kind:       object.KindBlob,
					size:       uint64(len(targetBytes)),
					uncompSize: uint64(len(rawDelta)),
					isDelta:    true,
					baseID:     baseBlob.ID(),
					compressed: compDelta,
				},
			},
		}
	}

	// Disable new delta search (Window = 0) so IsDelta comes exclusively from stored-delta reuse.
	baseOpts := pack.DefaultWriteOptions()
	baseOpts.Window = 0

	// 1. In-pack stored delta across non-subset overlapping islands ({"shared","fork-2"} vs {"shared","fork-1"}) -> dropped.
	crossOpts := baseOpts
	crossOpts.IslandMarks = map[object.ID][]string{
		baseBlob.ID():   {"shared", "fork-1"},
		targetBlob.ID(): {"shared", "fork-2"},
	}
	crossRes, err := pack.Write(ctx, newStore(), []object.ID{baseBlob.ID(), targetBlob.ID()}, crossOpts)
	if err != nil {
		t.Fatalf("Write cross-island stored delta: %v", err)
	}
	for _, e := range crossRes.Entries {
		if e.ID == targetBlob.ID() && e.IsDelta {
			t.Fatalf("expected cross-island stored delta to be dropped, got delta against %s", e.BaseID)
		}
	}
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(crossRes.PackBytes), pack.DefaultIngestOptions()); err != nil {
		t.Fatalf("Ingest crossRes: %v", err)
	}

	// 2. In-pack stored delta against superset-island base ({"fork-1"} ⊆ {"shared","fork-1"}) -> reused.
	superOpts := baseOpts
	superOpts.IslandMarks = map[object.ID][]string{
		baseBlob.ID():   {"shared", "fork-1"},
		targetBlob.ID(): {"fork-1"},
	}
	superRes, err := pack.Write(ctx, newStore(), []object.ID{baseBlob.ID(), targetBlob.ID()}, superOpts)
	if err != nil {
		t.Fatalf("Write superset stored delta: %v", err)
	}
	reusedInPack := false
	for _, e := range superRes.Entries {
		if e.ID == targetBlob.ID() {
			reusedInPack = e.IsDelta && e.BaseID == baseBlob.ID()
		}
	}
	if !reusedInPack {
		t.Fatalf("expected superset-island stored delta to be reused: %+v", superRes.Entries)
	}

	// 3. Thin-pack external base (base not in requestedIDs): rejected across islands, reused on superset island.
	thinCrossOpts := baseOpts
	thinCrossOpts.AllowThin = true
	thinCrossOpts.ReceiverHasIDs = []object.ID{baseBlob.ID()}
	thinCrossOpts.IslandMarks = map[object.ID][]string{
		baseBlob.ID():   {"fork-2"},
		targetBlob.ID(): {"fork-1"},
	}
	thinCrossRes, err := pack.Write(ctx, newStore(), []object.ID{targetBlob.ID()}, thinCrossOpts)
	if err != nil {
		t.Fatalf("Write thin cross-island stored delta: %v", err)
	}
	if len(thinCrossRes.Entries) != 1 || thinCrossRes.Entries[0].IsDelta {
		t.Fatalf("expected thin cross-island stored delta to be dropped: %+v", thinCrossRes.Entries)
	}

	thinSuperOpts := thinCrossOpts
	thinSuperOpts.IslandMarks = map[object.ID][]string{
		baseBlob.ID():   {"fork-1", "shared"},
		targetBlob.ID(): {"fork-1"},
	}
	thinSuperRes, err := pack.Write(ctx, newStore(), []object.ID{targetBlob.ID()}, thinSuperOpts)
	if err != nil {
		t.Fatalf("Write thin superset stored delta: %v", err)
	}
	if len(thinSuperRes.Entries) != 1 || !thinSuperRes.Entries[0].IsDelta || thinSuperRes.Entries[0].BaseID != baseBlob.ID() {
		t.Fatalf("expected thin superset stored delta to be reused: %+v", thinSuperRes.Entries)
	}
}

type errStoredEntryReader struct {
	format object.Format
	err    error
}

func (e *errStoredEntryReader) Format() object.Format { return e.format }

func (e *errStoredEntryReader) Object(_ context.Context, _ object.ID) (object.Object, error) {
	return nil, e.err
}

func TestReadStoredEntryUnionFallbackAndSourcePackID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	payload := []byte("union fallback stored entry payload\n")
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	id := blob.ID()
	compressed := compressZlibTest(t, payload)
	hdrBytes, _ := pack.EncodeEntryHeader(pack.EntryBlob, uint64(len(payload)))
	crc := pack.ComputeEntryCRC32(hdrBytes, compressed)

	looseLike := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs:   map[object.ID]object.Object{id: blob},
		packed: map[object.ID]stubPackedEntry{},
	}
	packedMember := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs:   map[object.ID]object.Object{id: blob},
		packed: map[object.ID]stubPackedEntry{
			id: {
				packID:     "pack-member-1",
				kind:       object.KindBlob,
				size:       uint64(len(payload)),
				compressed: compressed,
				crc:        crc,
			},
		},
	}
	missingMember := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs:   map[object.ID]object.Object{},
		packed: map[object.ID]stubPackedEntry{},
	}
	failingMember := &errStoredEntryReader{
		format: object.SHA1,
		err:    &object.StorageFailureError{Cause: errors.New("secondary member offline")},
	}
	cancellingMember := &errStoredEntryReader{
		format: object.SHA1,
		err:    context.DeadlineExceeded,
	}

	// 1. Member 0 holds id with available=false; member 1 holds id with available=true -> returns member 1's stored entry.
	unionHit := &testMultiStore{format: object.SHA1, members: []object.Reader{looseLike, packedMember}}
	se, avail, err := pack.ReadStoredEntry(ctx, unionHit, id)
	if err != nil || !avail {
		t.Fatalf("ReadStoredEntry(loose -> packed) = (avail=%v, err=%v), want (true, nil)", avail, err)
	}
	if se.SourcePackID != "pack-member-1" {
		t.Fatalf("SourcePackID = %q, want %q", se.SourcePackID, "pack-member-1")
	}
	_ = se.Close()

	// 2. Member 0 holds id with available=false; later members miss or fail with non-context errors -> returns (StoredEntry{}, false, nil).
	unionSecondaryErr := &testMultiStore{format: object.SHA1, members: []object.Reader{looseLike, missingMember, failingMember}}
	se2, avail2, err := pack.ReadStoredEntry(ctx, unionSecondaryErr, id)
	if err != nil || avail2 || se2.Stream != nil {
		t.Fatalf("ReadStoredEntry(loose -> missing -> storageErr) = (avail=%v, err=%v), want (false, nil)", avail2, err)
	}

	// 3. Member 0 holds id with available=false; later member returns context error -> propagates context error.
	unionCtxErr := &testMultiStore{format: object.SHA1, members: []object.Reader{looseLike, cancellingMember}}
	if _, _, err := pack.ReadStoredEntry(ctx, unionCtxErr, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ReadStoredEntry(loose -> DeadlineExceeded) = %v, want DeadlineExceeded", err)
	}

	// 4. Member 0 fails with storage error and no member holds id -> returns storage error.
	unionPrimaryErr := &testMultiStore{format: object.SHA1, members: []object.Reader{failingMember, missingMember}}
	if _, _, err := pack.ReadStoredEntry(ctx, unionPrimaryErr, id); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("ReadStoredEntry(storageErr -> missing) = %v, want ErrStorageFailure", err)
	}
}

func TestRapidReadStoredEntryUnionFallback(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		payload := rapid.SliceOfN(rapid.Byte(), 1, 128).Draw(rt, "payload")
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
		if err != nil {
			rt.Fatal(err)
		}
		id := blob.ID()
		comp := compressZlibTest(t, payload)

		memberCount := rapid.IntRange(1, 5).Draw(rt, "memberCount")
		members := make([]object.Reader, memberCount)
		wantAvail := false
		wantAnyClean := false
		var wantPackID string
		for i := range memberCount {
			mode := rapid.IntRange(0, 3).Draw(rt, "memberMode")
			switch mode {
			case 0: // missing
				members[i] = &stubStoredEntryReader{
					format: object.SHA1,
					pins:   newTestPackPinRegistry(),
					objs:   map[object.ID]object.Object{},
					packed: map[object.ID]stubPackedEntry{},
				}
			case 1: // loose / unavailable
				members[i] = &stubStoredEntryReader{
					format: object.SHA1,
					pins:   newTestPackPinRegistry(),
					objs:   map[object.ID]object.Object{id: blob},
					packed: map[object.ID]stubPackedEntry{},
				}
				wantAnyClean = true
			case 2: // packed available
				packID := rapid.SampledFrom([]string{"pack-a", "pack-b", "pack-c"}).Draw(rt, "packID")
				members[i] = &stubStoredEntryReader{
					format: object.SHA1,
					pins:   newTestPackPinRegistry(),
					objs:   map[object.ID]object.Object{id: blob},
					packed: map[object.ID]stubPackedEntry{
						id: {packID: packID, kind: object.KindBlob, size: uint64(len(payload)), compressed: comp},
					},
				}
				if !wantAvail {
					wantAvail = true
					wantPackID = packID
				}
				wantAnyClean = true
			default: // storage error
				members[i] = &errStoredEntryReader{
					format: object.SHA1,
					err:    &object.StorageFailureError{Cause: errors.New("probe failure")},
				}
			}
		}

		union := &testMultiStore{format: object.SHA1, members: members}
		se, avail, err := pack.ReadStoredEntry(ctx, union, id)
		if wantAvail {
			if err != nil || !avail || se.SourcePackID != wantPackID {
				rt.Fatalf("got (avail=%v, src=%q, err=%v), want (true, %q, nil)", avail, se.SourcePackID, err, wantPackID)
			}
			_ = se.Close()
		} else if wantAnyClean {
			if err != nil || avail {
				rt.Fatalf("got (avail=%v, err=%v), want (false, nil)", avail, err)
			}
		} else if err == nil {
			rt.Fatalf("expected error when all members miss or fail, got avail=%v", avail)
		}
	})
}

type failingContextMemberUnion struct {
	format object.Format
	err    error
}

func (u *failingContextMemberUnion) Format() object.Format { return u.format }

func (u *failingContextMemberUnion) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, u.format, id); err != nil {
		return nil, err
	}
	return nil, u.err
}

func (u *failingContextMemberUnion) MemberReaders() []object.Reader {
	// Legacy errorless MemberReaders returns nil; ReadStoredEntry must prefer MemberReadersContext!
	return nil
}

func (u *failingContextMemberUnion) MemberReadersContext(ctx context.Context) ([]object.Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, u.err
}

func TestReadStoredEntryContextMemberReaderProviderPropagatesErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("ctx-member-probe\n")))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		err  error
		kind error
	}{
		{err: &object.StorageFailureError{Cause: errors.New("alternates I/O failure")}, kind: object.ErrStorageFailure},
		{err: &object.CorruptError{Detail: "corrupt info/alternates"}, kind: object.ErrCorrupt},
	} {
		u := &failingContextMemberUnion{format: object.SHA1, err: tc.err}
		_, avail, gotErr := pack.ReadStoredEntry(ctx, u, b.ID())
		if avail || !errors.Is(gotErr, tc.kind) {
			t.Fatalf("ReadStoredEntry(ContextMemberReaderProvider err=%v) = (avail=%v, err=%v), want %v (not MissingObjectError)", tc.err, avail, gotErr, tc.kind)
		}
	}

	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	u := &failingContextMemberUnion{format: object.SHA1, err: errors.New("unreachable")}
	if _, _, gotErr := pack.ReadStoredEntry(cancCtx, u, b.ID()); !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("ReadStoredEntry(canceled) = %v, want context.Canceled", gotErr)
	}
}

func TestReadStoredEntryAndWriteRespectReplaceReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	unrepBytes := []byte("unreplaced-raw-pack-payload\n")
	origBytes := []byte("orig-short\n")
	repBytes := []byte("replacement-longer-streamed-payload-0123456789\n")

	bUnrep, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(unrepBytes))
	bOrig, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(origBytes))
	bRep, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(repBytes))
	e1, _ := object.NewEntry("f.txt", object.ModeRegular, bUnrep)
	tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1})
	sig := object.Identity{Name: "T", Email: "t@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tr, Author: sig, Committer: sig, Message: object.NewStringContent("c1\n"),
	})
	idMissing, _ := object.ParseID(object.SHA1, "9999999999999999999999999999999999999999")

	compUnrep := compressZlibTest(t, unrepBytes)
	compOrig := compressZlibTest(t, origBytes)
	compRep := compressZlibTest(t, repBytes)
	compCommit, _ := object.ReadAll(ctx, c1)
	compCommitZ := compressZlibTest(t, compCommit)

	base := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs: map[object.ID]object.Object{
			bUnrep.ID(): bUnrep,
			bOrig.ID():  bOrig,
			bRep.ID():   bRep,
			tr.ID():     tr,
			c1.ID():     c1,
		},
		packed: map[object.ID]stubPackedEntry{
			bUnrep.ID(): {packID: "pack-unrep", kind: object.KindBlob, size: uint64(len(unrepBytes)), compressed: compUnrep},
			bOrig.ID():  {packID: "pack-orig", kind: object.KindBlob, size: uint64(len(origBytes)), compressed: compOrig},
			bRep.ID():   {packID: "pack-rep", kind: object.KindBlob, size: uint64(len(repBytes)), compressed: compRep},
			c1.ID():     {packID: "pack-c1", kind: object.KindCommit, size: uint64(len(compCommit)), compressed: compCommitZ},
		},
	}

	// 1. Valid replacement bOrig -> bRep: unreplaced delegates raw pack reuse; replaced suppresses raw pack reuse and streams repBytes!
	mpValid, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: bOrig.ID(), TargetID: bRep.ID()})
	if err != nil {
		t.Fatal(err)
	}
	rValid := replace.MustNewReader(base, mpValid)

	seUnrep, availUnrep, err := pack.ReadStoredEntry(ctx, rValid, bUnrep.ID())
	if err != nil || !availUnrep || seUnrep.SourcePackID != "pack-unrep" {
		t.Fatalf("ReadStoredEntry(unreplaced) = (avail=%v, src=%q, err=%v), want (true, pack-unrep, nil)", availUnrep, seUnrep.SourcePackID, err)
	}
	_ = seUnrep.Close()

	seOrig, availOrig, err := pack.ReadStoredEntry(ctx, rValid, bOrig.ID())
	if err != nil || availOrig || seOrig.Stream != nil {
		t.Fatalf("ReadStoredEntry(replaced) = (avail=%v, err=%v), want (false, nil)", availOrig, err)
	}

	// pack.Write with ReuseObjects: true (default) must write repBytes for bOrig rather than reusing bOrig's raw pack frame!
	wOpts := pack.DefaultWriteOptions()
	wOpts.Window = 0
	wr, err := pack.Write(ctx, rValid, []object.ID{bUnrep.ID(), bOrig.ID()}, wOpts)
	if err != nil {
		t.Fatalf("pack.Write(rValid): %v", err)
	}
	var gotOrigUncomp uint64
	for _, ent := range wr.Entries {
		if ent.ID == bOrig.ID() {
			gotOrigUncomp = ent.UncompressedSize
		}
	}
	if gotOrigUncomp != uint64(len(repBytes)) {
		t.Fatalf("pack.Write(ReuseObjects=true) wrote UncompressedSize=%d for replaced bOrig, want %d (replacement payload)", gotOrigUncomp, len(repBytes))
	}
	ingested, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(wr.PackBytes), pack.IngestOptions{RecordEntries: true})
	if err != nil {
		t.Fatalf("pack.Ingest(wr): %v", err)
	}
	hasRepPayload := false
	for _, ie := range ingested.Entries {
		if ie.ID == bRep.ID() {
			hasRepPayload = true
		}
	}
	if !hasRepPayload {
		t.Fatalf("ingested pack did not contain replacement payload digest %s; entries=%+v", bRep.ID(), ingested.Entries)
	}

	// 2. Cycle, kind mismatch, and missing target MUST propagate in both ReadStoredEntry and pack.Write(ReuseObjects: true)!
	mpCycle, _ := replace.NewMap(object.SHA1, replace.Entry{OriginalID: bOrig.ID(), TargetID: bOrig.ID()})
	rCycle := replace.MustNewReader(base, mpCycle)
	if _, _, err := pack.ReadStoredEntry(ctx, rCycle, bOrig.ID()); !errors.Is(err, replace.ErrChainRefused) {
		t.Fatalf("ReadStoredEntry(cycle) = %v, want ErrChainRefused", err)
	}
	if _, err := pack.Write(ctx, rCycle, []object.ID{bOrig.ID()}, wOpts); !errors.Is(err, replace.ErrChainRefused) {
		t.Fatalf("pack.Write(cycle) = %v, want ErrChainRefused", err)
	}

	mpMismatch, _ := replace.NewMap(object.SHA1, replace.Entry{OriginalID: c1.ID(), TargetID: bRep.ID()})
	rMismatch := replace.MustNewReader(base, mpMismatch)
	if _, _, err := pack.ReadStoredEntry(ctx, rMismatch, c1.ID()); !errors.Is(err, replace.ErrTypeMismatch) {
		t.Fatalf("ReadStoredEntry(mismatch) = %v, want ErrTypeMismatch", err)
	}
	if _, err := pack.Write(ctx, rMismatch, []object.ID{c1.ID()}, wOpts); !errors.Is(err, replace.ErrTypeMismatch) {
		t.Fatalf("pack.Write(mismatch) = %v, want ErrTypeMismatch", err)
	}

	mpMissing, _ := replace.NewMap(object.SHA1, replace.Entry{OriginalID: bOrig.ID(), TargetID: idMissing})
	rMissing := replace.MustNewReader(base, mpMissing)
	if _, _, err := pack.ReadStoredEntry(ctx, rMissing, bOrig.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("ReadStoredEntry(missing target) = %v, want ErrNotFound", err)
	}
	if _, err := pack.Write(ctx, rMissing, []object.ID{bOrig.ID()}, wOpts); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("pack.Write(missing target) = %v, want ErrNotFound", err)
	}
}

type restrictedStoredEntryUnion struct {
	*testMultiStore
	mask object.CapabilityRestriction
}

func (u *restrictedStoredEntryUnion) CapabilityRestrictions() object.CapabilityRestriction {
	return u.mask
}

func TestReadStoredEntryHonorsCapabilityRestrictorOnMemberReaderProvider(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	payload := []byte("member-entry\n")
	b, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
	comp := compressZlibTest(t, payload)
	member := &stubStoredEntryReader{
		format: object.SHA1,
		pins:   newTestPackPinRegistry(),
		objs:   map[object.ID]object.Object{b.ID(): b},
		packed: map[object.ID]stubPackedEntry{
			b.ID(): {packID: "member.pack", kind: object.KindBlob, size: uint64(len(payload)), compressed: comp},
		},
	}

	// Unrestricted MemberReaderProvider yields stored entry from member pack.
	openUnion := &restrictedStoredEntryUnion{
		testMultiStore: &testMultiStore{format: object.SHA1, members: []object.Reader{member}},
		mask:           object.RestrictNone,
	}
	entry, avail, err := pack.ReadStoredEntry(ctx, openUnion, b.ID())
	if err != nil || !avail {
		t.Fatalf("ReadStoredEntry(RestrictNone union) = (avail=%v, err=%v), want (true, nil)", avail, err)
	}
	_ = entry.Close()

	// RestrictRawPackAccess, RestrictAccelerators, and RestrictAll on MemberReaderProvider all block raw member reuse.
	for _, mask := range []object.CapabilityRestriction{
		object.RestrictRawPackAccess,
		object.RestrictAccelerators,
		object.RestrictAll,
	} {
		blockedUnion := &restrictedStoredEntryUnion{
			testMultiStore: &testMultiStore{format: object.SHA1, members: []object.Reader{member}},
			mask:           mask,
		}
		if e, ok, rErr := pack.ReadStoredEntry(ctx, blockedUnion, b.ID()); rErr != nil || ok {
			_ = e.Close()
			t.Fatalf("ReadStoredEntry(union mask=%s) = (ok=%v, err=%v), want (false, nil)", mask, ok, rErr)
		}
	}
}
