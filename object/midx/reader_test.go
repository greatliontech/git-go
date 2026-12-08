package midx_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"pgregory.net/rapid"
)

type readerTestFailer interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

type memObjectMap struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func (m *memObjectMap) Format() object.Format { return m.format }
func (m *memObjectMap) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := m.objs[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

type memPackHandle struct {
	name    string
	idx     *pack.Index
	indexed *pack.IndexedPack
}

func (h *memPackHandle) Name() string { return h.name }

func (h *memPackHandle) LookupByOffset(offset uint64) (uint32, pack.IndexEntry, bool) {
	entry, idxPos, ok := h.idx.LookupByOffset(offset)
	if !ok {
		return 0, pack.IndexEntry{}, false
	}
	return uint32(idxPos), entry, true
}

func (h *memPackHandle) HeaderAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, error) {
	return h.indexed.HeaderAtOffsetForID(ctx, id, offset)
}

func (h *memPackHandle) OpenAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	kind, sz, err := h.indexed.HeaderAtOffsetForID(ctx, id, offset)
	if err != nil {
		return object.KindInvalid, 0, nil, err
	}
	rc, err := h.indexed.OpenAtOffsetForID(ctx, id, offset, kind, sz)
	if err != nil {
		return object.KindInvalid, 0, nil, err
	}
	return kind, sz, rc, nil
}

type memStoredEntryPackHandle struct {
	*memPackHandle
}

func (h *memStoredEntryPackHandle) ReadStoredEntryAtOffset(ctx context.Context, offset uint64, id object.ID) (pack.StoredEntry, bool, error) {
	_, ie, ok := h.LookupByOffset(offset)
	if !ok || ie.ID != id {
		return pack.StoredEntry{}, false, &object.MissingObjectError{ID: id}
	}
	if h.idx.Version == 1 || !ie.HasCRC32 {
		_, _, err := h.HeaderAtOffsetForID(ctx, offset, id)
		return pack.StoredEntry{}, false, err
	}
	se, err := h.indexed.OpenStoredEntryAtOffset(ctx, id, offset)
	if err != nil {
		return pack.StoredEntry{}, false, err
	}
	return se, true, nil
}

func buildMemPack(t readerTestFailer, ctx context.Context, format object.Format, idxV1 bool, nameOverride string, objs ...object.Object) *memStoredEntryPackHandle {
	t.Helper()
	src := &memObjectMap{format: format, objs: make(map[object.ID]object.Object, len(objs))}
	ids := make([]object.ID, 0, len(objs))
	for _, obj := range objs {
		src.objs[obj.ID()] = obj
		ids = append(ids, obj.ID())
	}
	wRes, err := pack.Write(ctx, src, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}
	idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
	for i, e := range wRes.Entries {
		idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: !idxV1}
	}
	var idxBytes []byte
	if idxV1 {
		idxBytes, err = pack.EncodeIndexV1(format, idxEntries, wRes.PackChecksum)
	} else {
		idxBytes, err = pack.EncodeIndexV2(format, idxEntries, wRes.PackChecksum)
	}
	if err != nil {
		t.Fatalf("EncodeIndex: %v", err)
	}
	decodedIdx, err := pack.DecodeIndex(format, idxBytes)
	if err != nil {
		t.Fatalf("DecodeIndex: %v", err)
	}
	name := "pack-" + wRes.PackChecksum.String()
	if nameOverride != "" {
		name = nameOverride
	}
	ipOpts := pack.DefaultIndexedPackOptions()
	ipOpts.PackName = name
	indexed, err := pack.OpenIndexedPack(bytes.NewReader(wRes.PackBytes), int64(len(wRes.PackBytes)), decodedIdx, ipOpts)
	if err != nil {
		t.Fatalf("OpenIndexedPack: %v", err)
	}
	return &memStoredEntryPackHandle{
		memPackHandle: &memPackHandle{name: name, idx: decodedIdx, indexed: indexed},
	}
}

func encodeMIDXViewForPacks(t readerTestFailer, format object.Format, version uint8, useView bool, packs []*memStoredEntryPackHandle, excluded map[object.ID]struct{}) *midx.Decoded {
	t.Helper()
	cands := make([]midx.PackCandidate, len(packs))
	for i, pf := range packs {
		stem := pack.TrimStem(pf.Name())
		cands[i] = midx.PackCandidate{
			IdxName: stem + ".idx",
			Entries: pf.idx.Entries,
		}
	}
	packNames, entries, _, err := midx.SelectLocations(cands, version, "", false, excluded)
	if err != nil {
		t.Fatalf("SelectMIDXLocations: %v", err)
	}
	raw, _, err := midx.Encode(format, version, packNames, entries)
	if err != nil {
		t.Fatalf("EncodeMIDX: %v", err)
	}
	if useView {
		dec, err := midx.OpenView(format, raw)
		if err != nil {
			t.Fatalf("OpenMIDXView: %v", err)
		}
		return dec
	}
	dec, err := midx.Decode(format, raw)
	if err != nil {
		t.Fatalf("DecodeMIDX: %v", err)
	}
	return dec
}

type trackingReadCloser struct {
	io.Reader
	closed *atomic.Bool
}

func (t *trackingReadCloser) Close() error {
	t.closed.Store(true)
	return nil
}

type faultPackHandle struct {
	*memPackHandle
	mu          sync.Mutex
	corruptKind object.Kind
	corruptSize *uint64
	lastClosed  atomic.Bool
}

func (f *faultPackHandle) setHeaderFault(kind object.Kind, sz *uint64) {
	f.mu.Lock()
	f.corruptKind = kind
	f.corruptSize = sz
	f.mu.Unlock()
}

func (f *faultPackHandle) HeaderAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, error) {
	kind, sz, err := f.memPackHandle.HeaderAtOffsetForID(ctx, offset, id)
	if err != nil {
		return kind, sz, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.corruptKind != object.KindInvalid {
		kind = f.corruptKind
	}
	if f.corruptSize != nil {
		sz = *f.corruptSize
	}
	return kind, sz, nil
}

func (f *faultPackHandle) OpenAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	kind, sz, rc, err := f.memPackHandle.OpenAtOffsetForID(ctx, offset, id)
	if err != nil {
		return kind, sz, nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.corruptKind == object.KindInvalid && f.corruptSize == nil {
		return kind, sz, rc, nil
	}
	_ = rc.Close()
	if f.corruptKind != object.KindInvalid {
		kind = f.corruptKind
	}
	if f.corruptSize != nil {
		sz = *f.corruptSize
	}
	f.lastClosed.Store(false)
	return kind, sz, &trackingReadCloser{Reader: strings.NewReader("bad"), closed: &f.lastClosed}, nil
}

type dynamicReaderSource struct {
	mu        sync.Mutex
	layers    []*midx.Decoded
	packs     []midx.PackHandle
	layersErr error
	packsErr  error
	verifyFn  func(ctx context.Context, id object.ID, pf midx.PackHandle, attempt int) (bool, error)
}

func (d *dynamicReaderSource) ActiveMIDXLayers(context.Context) ([]*midx.Decoded, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.layersErr != nil {
		return nil, d.layersErr
	}
	return slices.Clone(d.layers), nil
}

func (d *dynamicReaderSource) MIDXPacks(context.Context) ([]midx.PackHandle, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.packsErr != nil {
		return nil, d.packsErr
	}
	return slices.Clone(d.packs), nil
}

func (d *dynamicReaderSource) VerifyPackHandle(ctx context.Context, id object.ID, pf midx.PackHandle, attempt int) (bool, error) {
	d.mu.Lock()
	fn := d.verifyFn
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, id, pf, attempt)
	}
	return true, nil
}

func TestMultiPackReaderConstructorsAndZeroValue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	src := &dynamicReaderSource{}
	if _, err := midx.NewMultiPackReader(object.FormatUnset, src, 0); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("NewMultiPackReader(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := midx.NewStaticMultiPackReader(object.FormatUnset, nil, nil, 0); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("NewStaticMultiPackReader(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := midx.NewMultiPackReader(object.SHA1, src, -1); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("NewMultiPackReader(min=-1) = %v, want ErrInvalidPrefix", err)
	}
	if _, err := midx.NewStaticMultiPackReader(object.SHA1, nil, nil, 41); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("NewStaticMultiPackReader(min=41) = %v, want ErrInvalidPrefix", err)
	}
	if _, err := midx.NewStaticMultiPackReader(object.SHA256, nil, nil, 65); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("NewStaticMultiPackReader(SHA256, min=65) = %v, want ErrInvalidPrefix", err)
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected NewMultiPackReader(..., nil, 0) to panic")
			}
		}()
		_, _ = midx.NewMultiPackReader(object.SHA1, nil, 0)
	}()

	var nilReader *midx.MultiPackReader
	if nilReader.Format() != object.FormatUnset {
		t.Fatalf("nil Format() = %v, want FormatUnset", nilReader.Format())
	}

	var zero midx.MultiPackReader
	if zero.Format() != object.FormatUnset {
		t.Fatalf("zero Format() = %v, want FormatUnset", zero.Format())
	}
	id := object.SHA1.EmptyBlobID()
	if _, err := zero.Has(ctx, id); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("zero Has() = %v, want ErrInvalidID", err)
	}
	if _, err := zero.Object(ctx, id); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("zero Object() = %v, want ErrInvalidID", err)
	}
	if _, err := zero.ResolvePrefix(ctx, "e69d"); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("zero ResolvePrefix() = %v, want ErrInvalidID", err)
	}
	if err := zero.Each(ctx, func(object.ID) error { return nil }); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("zero Each() = %v, want ErrInvalidID", err)
	}
	if _, _, err := zero.ReadStoredEntry(ctx, id); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("zero ReadStoredEntry() = %v, want ErrInvalidID", err)
	}
}

func TestBuildPackHandleMapVerifiedLayersAndLookupHelpers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alpha\n"))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("beta\n"))
	if err != nil {
		t.Fatal(err)
	}
	b3, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("gamma\n"))
	if err != nil {
		t.Fatal(err)
	}

	p1 := buildMemPack(t, ctx, object.SHA1, false, "objects/pack/pack-1111.pack", b1)
	p2 := buildMemPack(t, ctx, object.SHA1, false, `C:\repo\objects\pack\pack-2222.idx`, b1, b2)
	p3 := buildMemPack(t, ctx, object.SHA1, false, "pack-3333", b3)
	emptyName := &memStoredEntryPackHandle{memPackHandle: &memPackHandle{name: ".idx", idx: p1.idx, indexed: p1.indexed}}

	// Test value-receiver PackHandle, nil interface PackHandle, and directory/suffix normalization.
	type valuePackHandle struct{ *memPackHandle }
	valMap := midx.BuildPackHandleMap([]valuePackHandle{{p1.memPackHandle}})
	if valMap["pack-1111"].memPackHandle != p1.memPackHandle {
		t.Fatal("value PackHandle missing from BuildPackHandleMap")
	}
	ifaceMap := midx.BuildPackHandleMap([]midx.PackHandle{nil, emptyName, p1})
	if ifaceMap["pack-1111"] != p1 {
		t.Fatal("interface PackHandle missing from BuildPackHandleMap")
	}

	concreteMap := midx.BuildPackHandleMap([]*memStoredEntryPackHandle{emptyName, p1, p2})
	for _, key := range []string{"pack-1111", "pack-1111.idx", "pack-1111.pack"} {
		if concreteMap[key] != p1 {
			t.Fatalf("concreteMap[%q] = %v, want p1", key, concreteMap[key])
		}
	}
	for _, key := range []string{"pack-2222", "pack-2222.idx", "pack-2222.pack"} {
		if concreteMap[key] != p2 {
			t.Fatalf("concreteMap[%q] = %v, want p2", key, concreteMap[key])
		}
	}
	if _, exists := concreteMap[""]; exists {
		t.Fatal("unexpected empty key in BuildPackHandleMap")
	}

	l0 := encodeMIDXViewForPacks(t, object.SHA1, midx.Version1, true, []*memStoredEntryPackHandle{p1}, nil)
	l1 := encodeMIDXViewForPacks(t, object.SHA1, midx.Version2, true, []*memStoredEntryPackHandle{p2}, nil)
	l2 := encodeMIDXViewForPacks(t, object.SHA1, midx.Version2, true, []*memStoredEntryPackHandle{p3}, map[object.ID]struct{}{b1.ID(): {}, b2.ID(): {}})

	// Only p1 and p2 active -> l2 dropped, [l0, l1] verified; newest layer l1 wins for b1.
	verified := midx.VerifiedLayers([]*midx.Decoded{l0, l1, l2}, concreteMap)
	if len(verified) != 2 || verified[0] != l0 || verified[1] != l1 {
		t.Fatalf("VerifiedLayers = %v, want [l0, l1]", verified)
	}
	gotPF, _, gotEntry, ok := midx.LookupInLayers(b1.ID(), []*midx.Decoded{l0, l1, l2}, concreteMap)
	if !ok || gotPF != p2 || gotEntry.ID != b1.ID() {
		t.Fatalf("LookupInLayers(b1) = (%v, %+v, %v), want p2", gotPF, gotEntry, ok)
	}
	if _, _, _, ok := midx.LookupInLayers(b3.ID(), []*midx.Decoded{l0, l1, l2}, concreteMap); ok {
		t.Fatal("LookupInLayers(b3) unexpectedly succeeded from dropped layer l2")
	}

	// Empty layers and nil upper layer handling.
	if got := midx.VerifiedLayers[*memStoredEntryPackHandle](nil, concreteMap); got != nil {
		t.Fatalf("VerifiedLayers(nil) = %v, want nil", got)
	}
	if got := midx.VerifiedLayers([]*midx.Decoded{l0, nil, l1}, concreteMap); len(got) != 1 || got[0] != l0 {
		t.Fatalf("VerifiedLayers with nil middle layer = %v, want [l0]", got)
	}
	if _, _, _, ok := midx.LookupInLayers(object.ID{}, []*midx.Decoded{l0}, concreteMap); ok {
		t.Fatal("LookupInLayers(unset ID) unexpectedly succeeded")
	}

	// Broken base layer drops entire chain.
	onlyP2 := midx.BuildPackHandleMap([]*memStoredEntryPackHandle{p2})
	if got := midx.VerifiedLayers([]*midx.Decoded{l0, l1}, onlyP2); got != nil {
		t.Fatalf("VerifiedLayers with broken base layer = %v, want nil", got)
	}

	// Offset-ID mismatch in MIDX entry is rejected by LookupInLayers.
	wrongOffsetRaw, _, err := midx.Encode(object.SHA1, midx.Version1, []string{"pack-2222.idx"}, []midx.Entry{
		{ID: b1.ID(), PackIndex: 0, Offset: p2.idx.Entries[0].Offset + 9999},
	})
	if err != nil {
		t.Fatal(err)
	}
	wrongOffsetView, err := midx.OpenView(object.SHA1, wrongOffsetRaw)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := midx.LookupInLayers(b1.ID(), []*midx.Decoded{wrongOffsetView}, onlyP2); ok {
		t.Fatal("LookupInLayers accepted MIDX entry with non-matching pack offset")
	}

	// Swap IDs at valid offsets so LookupByOffset succeeds with a different ID.
	var off1, off2 uint64
	for _, ie := range p2.idx.Entries {
		if ie.ID == b1.ID() {
			off1 = ie.Offset
		}
		if ie.ID == b2.ID() {
			off2 = ie.Offset
		}
	}
	swappedRaw, _, err := midx.Encode(object.SHA1, midx.Version1, []string{"pack-2222.idx"}, []midx.Entry{
		{ID: b1.ID(), PackIndex: 0, Offset: off2},
		{ID: b2.ID(), PackIndex: 0, Offset: off1},
	})
	if err != nil {
		t.Fatal(err)
	}
	swappedView, err := midx.OpenView(object.SHA1, swappedRaw)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := midx.LookupInLayers(b1.ID(), []*midx.Decoded{swappedView}, onlyP2); ok {
		t.Fatal("LookupInLayers accepted MIDX entry whose pack offset belongs to a different ID")
	}
}

func TestStaticMultiPackReaderChainFallbackPrefixEachAndStoredEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			basePayload := strings.Repeat("shared delta base line for multipack reader\n", 16)
			bBase, err := object.NewBlob(ctx, format, object.NewStringContent(basePayload))
			if err != nil {
				t.Fatal(err)
			}
			bDelta, err := object.NewBlob(ctx, format, object.NewStringContent(basePayload+"modified suffix\n"))
			if err != nil {
				t.Fatal(err)
			}
			bLayer2, err := object.NewBlob(ctx, format, object.NewStringContent("upper layer blob\n"))
			if err != nil {
				t.Fatal(err)
			}
			bUncovered, err := object.NewBlob(ctx, format, object.NewStringContent("broken layer3 blob\n"))
			if err != nil {
				t.Fatal(err)
			}

			// p0 uses Index v1 (no CRC32), p1 and p2 use Index v2 (with CRC32 and delta entries).
			p0 := buildMemPack(t, ctx, format, true, "", bBase)
			p1 := buildMemPack(t, ctx, format, false, "", bBase, bDelta)
			p2 := buildMemPack(t, ctx, format, false, "", bLayer2)
			pMissing := buildMemPack(t, ctx, format, false, "", bUncovered)

			l0 := encodeMIDXViewForPacks(t, format, midx.Version1, true, []*memStoredEntryPackHandle{p0}, nil)
			l1 := encodeMIDXViewForPacks(t, format, midx.Version2, true, []*memStoredEntryPackHandle{p1}, nil)
			l2 := encodeMIDXViewForPacks(t, format, midx.Version2, true, []*memStoredEntryPackHandle{p2}, map[object.ID]struct{}{
				bBase.ID():  {},
				bDelta.ID(): {},
			})
			l3Broken := encodeMIDXViewForPacks(t, format, midx.Version2, true, []*memStoredEntryPackHandle{pMissing}, nil)

			// Provide p0 as basic PackHandle (without StoredEntryPackHandle) and p1, p2 with StoredEntryPackHandle.
			// Do NOT provide pMissing so l3Broken is truncated by VerifiedLayers while l0..l2 remain usable.
			reader, err := midx.NewStaticMultiPackReader(
				format,
				[]*midx.Decoded{l0, l1, l2, l3Broken},
				[]midx.PackHandle{p0.memPackHandle, p1, p2},
				4,
			)
			if err != nil {
				t.Fatalf("NewStaticMultiPackReader: %v", err)
			}
			if reader.Format() != format {
				t.Fatalf("Format() = %v, want %v", reader.Format(), format)
			}

			// bBase is present in both l0 (p0, no StoredEntryPackHandle) and l1 (p1, StoredEntryPackHandle):
			// newest layer l1 must win, so ReadStoredEntry returns available=true!
			seBase, avail, err := pack.ReadStoredEntry(ctx, reader, bBase.ID())
			if err != nil || !avail {
				t.Fatalf("ReadStoredEntry(bBase) = (avail=%v, err=%v), want avail=true", avail, err)
			}
			_ = seBase.Close()

			seDelta, avail, err := pack.ReadStoredEntry(ctx, reader, bDelta.ID())
			if err != nil || !avail {
				t.Fatalf("ReadStoredEntry(bDelta) = (avail=%v, err=%v), want avail=true", avail, err)
			}
			_ = seDelta.Close()

			// Test verify.NewVerifyingReader integration over pack.ReadStoredEntry.
			vReader := object.NewVerifyingReader(reader)
			vSE, vAvail, err := pack.ReadStoredEntry(ctx, vReader, bLayer2.ID())
			if err != nil || !vAvail {
				t.Fatalf("ReadStoredEntry(VerifyingReader, bLayer2) = (avail=%v, err=%v)", vAvail, err)
			}
			if _, err := io.Copy(io.Discard, vSE.Stream); err != nil {
				t.Fatalf("drain verified stored entry stream: %v", err)
			}
			if err := vSE.Close(); err != nil {
				t.Fatalf("close verified stored entry: %v", err)
			}

			// Test pack.Write reusing raw entries directly from MultiPackReader.
			repacked, err := pack.Write(ctx, reader, []object.ID{bBase.ID(), bDelta.ID(), bLayer2.ID()}, pack.DefaultWriteOptions())
			if err != nil || len(repacked.Entries) != 3 {
				t.Fatalf("pack.Write over MultiPackReader = (%d entries, %v)", len(repacked.Entries), err)
			}

			// Dropped layer l3Broken is treated as absent.
			if ok, err := reader.Has(ctx, bUncovered.ID()); err != nil || ok {
				t.Fatalf("Has(bUncovered) = (%v, %v), want (false, nil)", ok, err)
			}
			if _, err := reader.Object(ctx, bUncovered.ID()); !errors.Is(err, object.ErrNotFound) {
				t.Fatalf("Object(bUncovered) = %v, want ErrMissing", err)
			}
			if _, _, err := reader.ReadStoredEntry(ctx, bUncovered.ID()); !errors.Is(err, object.ErrNotFound) {
				t.Fatalf("ReadStoredEntry(bUncovered) = %v, want ErrMissing", err)
			}

			// Verify Object contents across whole and delta entries.
			for _, wantObj := range []object.Object{bBase, bDelta, bLayer2} {
				ok, err := reader.Has(ctx, wantObj.ID())
				if err != nil || !ok {
					t.Fatalf("Has(%s) = (%v, %v)", wantObj.ID(), ok, err)
				}
				gotObj, err := reader.Object(ctx, wantObj.ID())
				if err != nil {
					t.Fatalf("Object(%s): %v", wantObj.ID(), err)
				}
				wantBytes, err := object.ReadAll(ctx, wantObj)
				if err != nil {
					t.Fatal(err)
				}
				gotBytes, err := object.ReadAll(ctx, gotObj)
				if err != nil || !bytes.Equal(gotBytes, wantBytes) {
					t.Fatalf("ReadAll(%s) mismatch: err=%v", wantObj.ID(), err)
				}
			}

			// Verify ResolvePrefix: minPrefixHexLen=4, uppercase hex, and missing prefix.
			if _, err := reader.ResolvePrefix(ctx, bBase.ID().String()[:3]); !errors.Is(err, object.ErrInvalidPrefix) {
				t.Fatalf("ResolvePrefix(<4 chars) = %v, want ErrInvalidPrefix", err)
			}
			upperPrefix := strings.ToUpper(bLayer2.ID().String()[:12])
			resolved, err := reader.ResolvePrefix(ctx, upperPrefix)
			if err != nil || resolved != bLayer2.ID() {
				t.Fatalf("ResolvePrefix(%s) = (%s, %v), want %s", upperPrefix, resolved, err, bLayer2.ID())
			}

			// Ambiguous empty prefix when minPrefixHexLen == 0.
			readerZeroMin, err := midx.NewStaticMultiPackReader(
				format,
				[]*midx.Decoded{l0, l1, l2},
				[]midx.PackHandle{p0.memPackHandle, p1, p2},
				0,
			)
			if err != nil {
				t.Fatal(err)
			}
			var ambErr *object.AmbiguousPrefixError
			if _, err := readerZeroMin.ResolvePrefix(ctx, ""); !errors.As(err, &ambErr) || len(ambErr.Candidates) != 3 {
				t.Fatalf("ResolvePrefix(\"\") = %v, want AmbiguousPrefixError with 3 candidates", err)
			}

			// Verify Each: unique sorted IDs and immediate cancellation stop.
			wantIDs := []object.ID{bBase.ID(), bDelta.ID(), bLayer2.ID()}
			object.SortIDs(wantIDs)
			var gotIDs []object.ID
			if err := reader.Each(ctx, func(id object.ID) error {
				gotIDs = append(gotIDs, id)
				return nil
			}); err != nil {
				t.Fatalf("Each: %v", err)
			}
			if !slices.Equal(gotIDs, wantIDs) {
				t.Fatalf("Each = %v, want %v", gotIDs, wantIDs)
			}

			eachCtx, cancel := context.WithCancel(ctx)
			calls := 0
			err = reader.Each(eachCtx, func(object.ID) error {
				calls++
				cancel()
				return nil
			})
			if !errors.Is(err, context.Canceled) || calls != 1 {
				t.Fatalf("Each cancel: calls=%d err=%v, want (1, context.Canceled)", calls, err)
			}
			func() {
				defer func() {
					if recover() == nil {
						t.Fatal("expected nil Each callback to panic")
					}
				}()
				_ = reader.Each(ctx, nil)
			}()

			// Verify ReadStoredEntry fallback when PackHandle does NOT implement StoredEntryPackHandle,
			// and when PackHandle uses a v1 index without CRC32.
			plainReader, err := midx.NewStaticMultiPackReader(format, []*midx.Decoded{l0}, []midx.PackHandle{p0.memPackHandle}, 0)
			if err != nil {
				t.Fatal(err)
			}
			if se, avail, err := plainReader.ReadStoredEntry(ctx, bBase.ID()); err != nil || avail || se.Stream != nil {
				t.Fatalf("plain PackHandle ReadStoredEntry = (%+v, %v, %v), want (empty, false, nil)", se, avail, err)
			}
			v1StoredReader, err := midx.NewStaticMultiPackReader(format, []*midx.Decoded{l0}, []midx.PackHandle{p0}, 0)
			if err != nil {
				t.Fatal(err)
			}
			if se, avail, err := v1StoredReader.ReadStoredEntry(ctx, bBase.ID()); err != nil || avail || se.Stream != nil {
				t.Fatalf("v1 idx StoredEntryPackHandle ReadStoredEntry = (%+v, %v, %v), want (empty, false, nil)", se, avail, err)
			}
		})
	}
}

func TestDynamicMultiPackReaderRetryStaleHeaderDisagreementAndFormatTruncation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("dynamic reader payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	p1 := buildMemPack(t, ctx, object.SHA1, false, "pack-dyn-1", b1)
	faultHandle := &faultPackHandle{memPackHandle: p1.memPackHandle}
	l0 := encodeMIDXViewForPacks(t, object.SHA1, midx.Version1, true, []*memStoredEntryPackHandle{p1}, nil)

	// Wrong-format upper layer is truncated while valid lower layer remains readable.
	b256, err := object.NewBlob(ctx, object.SHA256, object.NewStringContent("sha256 layer\n"))
	if err != nil {
		t.Fatal(err)
	}
	p256 := buildMemPack(t, ctx, object.SHA256, false, "pack-256", b256)
	l1WrongFmt := encodeMIDXViewForPacks(t, object.SHA256, midx.Version1, true, []*memStoredEntryPackHandle{p256}, nil)

	dynSrc := &dynamicReaderSource{
		layers: []*midx.Decoded{l0, l1WrongFmt},
		packs:  []midx.PackHandle{faultHandle},
	}
	reader, err := midx.NewMultiPackReader(object.SHA1, dynSrc, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Verify retry on attempt == 0 when VerifyPackHandle triggers refresh.
	attempts := 0
	dynSrc.verifyFn = func(_ context.Context, _ object.ID, _ midx.PackHandle, attempt int) (bool, error) {
		attempts++
		return attempt > 0, nil
	}
	obj, err := reader.Object(ctx, b1.ID())
	if err != nil {
		t.Fatalf("Object after single VerifyPackHandle retry: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("VerifyPackHandle attempts = %d, want 2", attempts)
	}
	dynSrc.verifyFn = nil

	// Mutate header size -> Size() and Open() return ErrCorrupt, and Open() closes the stream.
	badSize := uint64(9999)
	faultHandle.setHeaderFault(object.KindInvalid, &badSize)
	if _, err := obj.Size(ctx); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("obj.Size with mutated size = %v, want ErrCorrupt", err)
	}
	if _, err := obj.Open(ctx); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("obj.Open with mutated size = %v, want ErrCorrupt", err)
	}
	if !faultHandle.lastClosed.Load() {
		t.Fatal("expected obj.Open to close stream when reopened header disagrees")
	}

	// Mutate header kind -> Size() and Open() return ErrCorrupt.
	faultHandle.setHeaderFault(object.KindTree, nil)
	if _, err := obj.Size(ctx); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("obj.Size with mutated kind = %v, want ErrCorrupt", err)
	}
	if _, err := obj.Open(ctx); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("obj.Open with mutated kind = %v, want ErrCorrupt", err)
	}
	faultHandle.setHeaderFault(object.KindInvalid, nil)

	// Disappearing MIDX layer after Object() -> Size() and Open() return ErrStale.
	dynSrc.mu.Lock()
	dynSrc.layers = nil
	dynSrc.mu.Unlock()
	if _, err := obj.Size(ctx); !errors.Is(err, object.ErrStale) {
		t.Fatalf("obj.Size after MIDX retired = %v, want ErrStale", err)
	}
	if _, err := obj.Open(ctx); !errors.Is(err, object.ErrStale) {
		t.Fatalf("obj.Open after MIDX retired = %v, want ErrStale", err)
	}

	// VerifyPackHandle returning (false, nil) on both attempts treats entry as absent/stale.
	dynSrc.mu.Lock()
	dynSrc.layers = []*midx.Decoded{l0}
	dynSrc.verifyFn = func(context.Context, object.ID, midx.PackHandle, int) (bool, error) {
		return false, nil
	}
	dynSrc.mu.Unlock()
	if ok, err := reader.Has(ctx, b1.ID()); err != nil || ok {
		t.Fatalf("Has with unusable pack = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := obj.Size(ctx); !errors.Is(err, object.ErrStale) {
		t.Fatalf("obj.Size with unusable pack = %v, want ErrStale", err)
	}

	// Storage failure from ReaderSource attaches source ID.
	ioFailure := &object.StorageFailureError{Cause: errors.New("io boom")}
	dynSrc.mu.Lock()
	dynSrc.verifyFn = func(context.Context, object.ID, midx.PackHandle, int) (bool, error) {
		return false, ioFailure
	}
	dynSrc.mu.Unlock()
	var sfErr *object.StorageFailureError
	if _, err := reader.Object(ctx, b1.ID()); !errors.As(err, &sfErr) || sfErr.ID != b1.ID() {
		t.Fatalf("Object with VerifyPackHandle failure = %v, want StorageFailureError with ID=%s", err, b1.ID())
	}

	dynSrc.mu.Lock()
	dynSrc.verifyFn = nil
	dynSrc.layersErr = ioFailure
	dynSrc.mu.Unlock()
	if _, err := reader.Has(ctx, b1.ID()); !errors.As(err, &sfErr) || sfErr.ID != b1.ID() {
		t.Fatalf("Has with ActiveMIDXLayers failure = %v, want StorageFailureError with ID=%s", err, b1.ID())
	}
	if _, err := reader.ResolvePrefix(ctx, b1.ID().String()[:6]); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("ResolvePrefix with ActiveMIDXLayers failure = %v, want ErrStorageFailure", err)
	}
	if err := reader.Each(ctx, func(object.ID) error { return nil }); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Each with ActiveMIDXLayers failure = %v, want ErrStorageFailure", err)
	}
	if _, _, err := reader.ReadStoredEntry(ctx, b1.ID()); !errors.As(err, &sfErr) || sfErr.ID != b1.ID() {
		t.Fatalf("ReadStoredEntry with ActiveMIDXLayers failure = %v, want StorageFailureError with ID=%s", err, b1.ID())
	}

	// MIDXPacks failure, wrong-format base layer, uncovered packs, callback stop error, and closed IndexedPack errors.
	dynSrc.mu.Lock()
	dynSrc.layersErr = nil
	dynSrc.packsErr = ioFailure
	dynSrc.layers = []*midx.Decoded{l0}
	dynSrc.mu.Unlock()
	if _, err := reader.Has(ctx, b1.ID()); !errors.As(err, &sfErr) || sfErr.ID != b1.ID() {
		t.Fatalf("Has with MIDXPacks failure = %v, want StorageFailureError", err)
	}

	dynSrc.mu.Lock()
	dynSrc.packsErr = nil
	dynSrc.layers = []*midx.Decoded{l1WrongFmt}
	dynSrc.mu.Unlock()
	if ok, err := reader.Has(ctx, b1.ID()); err != nil || ok {
		t.Fatalf("Has with wrong-format base layer = (%v, %v), want (false, nil)", ok, err)
	}

	pOther := buildMemPack(t, ctx, object.SHA1, false, "pack-other", b1)
	dynSrc.mu.Lock()
	dynSrc.layers = []*midx.Decoded{l0}
	dynSrc.packs = []midx.PackHandle{pOther}
	dynSrc.mu.Unlock()
	if ok, err := reader.Has(ctx, b1.ID()); err != nil || ok {
		t.Fatalf("Has with uncovered active pack = (%v, %v), want (false, nil)", ok, err)
	}

	dynSrc.mu.Lock()
	dynSrc.layers = []*midx.Decoded{l0, l0}
	dynSrc.packs = []midx.PackHandle{faultHandle}
	dynSrc.mu.Unlock()
	stopSentinel := errors.New("stop-each")
	if err := reader.Each(ctx, func(object.ID) error { return stopSentinel }); !errors.Is(err, stopSentinel) {
		t.Fatalf("Each callback sentinel = %v, want stopSentinel", err)
	}
	if resolved, err := reader.ResolvePrefix(ctx, b1.ID().String()[:8]); err != nil || resolved != b1.ID() {
		t.Fatalf("ResolvePrefix across duplicate layers = (%s, %v)", resolved, err)
	}

	// Nil context panics and canceled context errors on lazy Object.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected nil context in Has to panic")
			}
		}()
		_, _ = reader.Has(nil, b1.ID()) //nolint:staticcheck // intentional nil context test
	}()
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := obj.Size(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("obj.Size(canceled) = %v, want context.Canceled", err)
	}
	if _, err := obj.Open(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("obj.Open(canceled) = %v, want context.Canceled", err)
	}

	// Closing underlying IndexedPack surfaces ErrStale on Object, Size, Open, and plain ReadStoredEntry.
	objBeforeClose, err := reader.Object(ctx, b1.ID())
	if err != nil {
		t.Fatal(err)
	}
	_ = p1.indexed.Close()
	if _, err := reader.Object(ctx, b1.ID()); !errors.Is(err, object.ErrStale) {
		t.Fatalf("Object on closed IndexedPack = %v, want ErrStale", err)
	}
	if _, err := objBeforeClose.Size(ctx); !errors.Is(err, object.ErrStale) {
		t.Fatalf("obj.Size on closed IndexedPack = %v, want ErrStale", err)
	}
	if _, err := objBeforeClose.Open(ctx); !errors.Is(err, object.ErrStale) {
		t.Fatalf("obj.Open on closed IndexedPack = %v, want ErrStale", err)
	}
	if _, _, err := reader.ReadStoredEntry(ctx, b1.ID()); !errors.Is(err, object.ErrStale) {
		t.Fatalf("plain ReadStoredEntry on closed IndexedPack = %v, want ErrStale", err)
	}
	if _, _, err := reader.ReadStoredEntry(ctx, b256.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ReadStoredEntry(wrong format) = %v, want ErrFormatMismatch", err)
	}
}

func TestMultiPackReaderRapidProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var pool []object.Object
	for i := range 8 {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(fmt.Sprintf("rapid-midx-reader-blob-%d", i))))
		if err != nil {
			t.Fatal(err)
		}
		pool = append(pool, b)
	}

	rapid.Check(t, func(rt *rapid.T) {
		layerCount := rapid.IntRange(1, 3).Draw(rt, "layerCount")
		useView := rapid.Bool().Draw(rt, "useView")

		var layers []*midx.Decoded
		var activeHandles []midx.PackHandle
		expected := make(map[object.ID][]byte)

		for l := range layerCount {
			numObjs := rapid.IntRange(1, 4).Draw(rt, fmt.Sprintf("numObjs-%d", l))
			var chosen []object.Object
			seenInPack := make(map[object.ID]bool)
			for j := range numObjs {
				cand := pool[rapid.IntRange(0, len(pool)-1).Draw(rt, fmt.Sprintf("obj-%d-%d", l, j))]
				if !seenInPack[cand.ID()] {
					seenInPack[cand.ID()] = true
					chosen = append(chosen, cand)
				}
			}
			pf := buildMemPack(rt, ctx, object.SHA1, false, fmt.Sprintf("pack-layer-%d-%d", l, len(chosen)), chosen...)
			version := midx.Version1
			if l > 0 {
				version = midx.Version2
			}
			dec := encodeMIDXViewForPacks(rt, object.SHA1, version, useView, []*memStoredEntryPackHandle{pf}, nil)
			layers = append(layers, dec)

			// Optionally break the final upper layer by omitting its pack handle when layerCount > 1.
			dropThisLayer := l == layerCount-1 && l > 0 && rapid.Bool().Draw(rt, "dropTopLayer")
			if !dropThisLayer {
				activeHandles = append(activeHandles, pf)
				for _, obj := range chosen {
					raw, err := object.ReadAll(ctx, obj)
					if err != nil {
						rt.Fatal(err)
					}
					expected[obj.ID()] = raw
				}
			}
		}

		reader, err := midx.NewStaticMultiPackReader(object.SHA1, layers, activeHandles, 0)
		if err != nil {
			rt.Fatalf("NewStaticMultiPackReader: %v", err)
		}

		wantIDs := slices.Collect(maps.Keys(expected))
		object.SortIDs(wantIDs)

		var gotIDs []object.ID
		if err := reader.Each(ctx, func(id object.ID) error {
			gotIDs = append(gotIDs, id)
			return nil
		}); err != nil {
			rt.Fatalf("Each: %v", err)
		}
		if !slices.Equal(gotIDs, wantIDs) {
			rt.Fatalf("Each = %v, want %v", gotIDs, wantIDs)
		}

		for _, obj := range pool {
			id := obj.ID()
			wantPayload, isPresent := expected[id]
			has, err := reader.Has(ctx, id)
			if err != nil || has != isPresent {
				rt.Fatalf("Has(%s) = (%v, %v), want %v", id, has, err, isPresent)
			}
			if !isPresent {
				if _, err := reader.Object(ctx, id); !errors.Is(err, object.ErrNotFound) {
					rt.Fatalf("Object(absent %s) = %v, want ErrMissing", id, err)
				}
				continue
			}
			gotObj, err := reader.Object(ctx, id)
			if err != nil {
				rt.Fatalf("Object(%s): %v", id, err)
			}
			gotPayload, err := object.ReadAll(ctx, gotObj)
			if err != nil || !bytes.Equal(gotPayload, wantPayload) {
				rt.Fatalf("ReadAll(%s) mismatch: err=%v", id, err)
			}
			resolved, err := reader.ResolvePrefix(ctx, id.String())
			if err != nil || resolved != id {
				rt.Fatalf("ResolvePrefix(%s) = (%s, %v)", id, resolved, err)
			}
			se, avail, err := pack.ReadStoredEntry(ctx, reader, id)
			if err != nil || !avail {
				rt.Fatalf("ReadStoredEntry(%s) = (avail=%v, err=%v)", id, avail, err)
			}
			_ = se.Close()
		}
	})
}

type countingPackHandle struct {
	*memPackHandle
	nameCalls   atomic.Int64
	headerCalls atomic.Int64
}

func (c *countingPackHandle) Name() string {
	c.nameCalls.Add(1)
	return c.memPackHandle.Name()
}

func (c *countingPackHandle) HeaderAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, error) {
	c.headerCalls.Add(1)
	return c.memPackHandle.HeaderAtOffsetForID(ctx, offset, id)
}

type incomparablePackHandle struct {
	inner *memPackHandle
	tag   []byte // slice field makes this struct dynamically incomparable
}

func (h incomparablePackHandle) Name() string { return h.inner.Name() }
func (h incomparablePackHandle) LookupByOffset(offset uint64) (uint32, pack.IndexEntry, bool) {
	return h.inner.LookupByOffset(offset)
}
func (h incomparablePackHandle) HeaderAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, error) {
	return h.inner.HeaderAtOffsetForID(ctx, offset, id)
}
func (h incomparablePackHandle) OpenAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	return h.inner.OpenAtOffsetForID(ctx, offset, id)
}

func TestMultiPackReaderSnapshotCachingIncomparableHandleAndIndexOnlyHas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("cached-midx-1\n"))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("cached-midx-2\n"))
	if err != nil {
		t.Fatal(err)
	}
	p1 := buildMemPack(t, ctx, object.SHA1, false, "pack-cache-1", b1)
	p2 := buildMemPack(t, ctx, object.SHA1, false, "pack-cache-2", b2)
	c1 := &countingPackHandle{memPackHandle: p1.memPackHandle}
	c2 := &countingPackHandle{memPackHandle: p2.memPackHandle}

	l0 := encodeMIDXViewForPacks(t, object.SHA1, midx.Version1, true, []*memStoredEntryPackHandle{p1}, nil)
	l1 := encodeMIDXViewForPacks(t, object.SHA1, midx.Version2, true, []*memStoredEntryPackHandle{p2}, nil)

	dynSrc := &dynamicReaderSource{
		layers: []*midx.Decoded{l0},
		packs:  []midx.PackHandle{c1},
	}
	reader, err := midx.NewMultiPackReader(object.SHA1, dynSrc, 0)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Has confirms presence via verified MIDX + pack index without invoking HeaderAtOffsetForID,
	// and repeated lookups reuse the cached pack map without calling BuildPackHandleMap (pf.Name()) again.
	for range 10 {
		ok, err := reader.Has(ctx, b1.ID())
		if err != nil || !ok {
			t.Fatalf("Has(b1) = (%v, %v), want (true, nil)", ok, err)
		}
	}
	if got := c1.headerCalls.Load(); got != 0 {
		t.Fatalf("Has invoked HeaderAtOffsetForID %d times, want 0", got)
	}
	if got := c1.nameCalls.Load(); got != 1 {
		t.Fatalf("repeated Has over unchanged source called pf.Name() %d times, want 1", got)
	}

	// 2. Updating layers/packs invalidates the cached snapshot automatically.
	dynSrc.mu.Lock()
	dynSrc.layers = []*midx.Decoded{l0, l1}
	dynSrc.packs = []midx.PackHandle{c1, c2}
	dynSrc.mu.Unlock()

	if ok, err := reader.Has(ctx, b2.ID()); err != nil || !ok {
		t.Fatalf("Has(b2) after source update = (%v, %v), want (true, nil)", ok, err)
	}
	if got := c2.nameCalls.Load(); got != 1 {
		t.Fatalf("c2.Name() called %d times, want 1", got)
	}
	for range 5 {
		if ok, err := reader.Has(ctx, b2.ID()); err != nil || !ok {
			t.Fatalf("repeated Has(b2) = (%v, %v)", ok, err)
		}
	}
	if got := c2.nameCalls.Load(); got != 1 {
		t.Fatalf("cached Has(b2) called c2.Name() %d times, want 1", got)
	}

	// 2b. Explicit InvalidateCache() and empty-source transitions drop the cached snapshot.
	reader.InvalidateCache()
	if ok, err := reader.Has(ctx, b2.ID()); err != nil || !ok {
		t.Fatalf("Has(b2) after InvalidateCache = (%v, %v), want (true, nil)", ok, err)
	}
	if got := c2.nameCalls.Load(); got != 2 {
		t.Fatalf("Has(b2) after InvalidateCache called c2.Name() %d times, want 2", got)
	}
	dynSrc.mu.Lock()
	dynSrc.layers = nil
	dynSrc.mu.Unlock()
	if ok, err := reader.Has(ctx, b2.ID()); err != nil || ok {
		t.Fatalf("Has(b2) with empty layers = (%v, %v), want (false, nil)", ok, err)
	}
	dynSrc.mu.Lock()
	dynSrc.layers = []*midx.Decoded{l0, l1}
	dynSrc.mu.Unlock()
	if ok, err := reader.Has(ctx, b2.ID()); err != nil || !ok {
		t.Fatalf("Has(b2) after empty-source clear = (%v, %v), want (true, nil)", ok, err)
	}
	if got := c2.nameCalls.Load(); got != 3 {
		t.Fatalf("Has(b2) after empty-source clear called c2.Name() %d times, want 3 (cache must clear on empty layers)", got)
	}
	var nilR *midx.MultiPackReader
	nilR.InvalidateCache()

	// 3. Dynamically incomparable PackHandle values do not panic on snapshot comparison.
	incompSrc := &dynamicReaderSource{
		layers: []*midx.Decoded{l0},
		packs:  []midx.PackHandle{incomparablePackHandle{inner: p1.memPackHandle, tag: []byte("non-comparable")}},
	}
	incompReader, err := midx.NewMultiPackReader(object.SHA1, incompSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		ok, err := incompReader.Has(ctx, b1.ID())
		if err != nil || !ok {
			t.Fatalf("incomparable PackHandle Has(b1) = (%v, %v), want (true, nil)", ok, err)
		}
	}

	// 4. Concurrent repack retiring a pack mid-Object (ErrStale on attempt 0)
	// refreshes the dynamic source and falls back cleanly to ErrMissing when
	// superseded (or succeeds against the replacement MIDX).
	staleOnce := &staleOncePackHandle{inner: p1.memPackHandle}
	refreshSrc := &refreshableReaderSource{
		dynamicReaderSource: dynamicReaderSource{
			layers: []*midx.Decoded{l0},
			packs:  []midx.PackHandle{staleOnce},
		},
		onRefresh: func(s *refreshableReaderSource) {
			s.mu.Lock()
			s.layers = nil
			s.packs = []midx.PackHandle{p2.memPackHandle}
			s.mu.Unlock()
		},
	}
	retryReader, err := midx.NewMultiPackReader(object.SHA1, refreshSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := retryReader.Object(ctx, b1.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Object after mid-lookup repack retirement = %v, want ErrMissing fallback", err)
	}
	if got := refreshSrc.refreshCalls.Load(); got != 1 {
		t.Fatalf("RefreshAfterReadFailure calls = %d, want 1", got)
	}

	// 5. InvalidateCache() ABA guard prevents an in-flight load (including one
	// entering DynamicCacheRefresher.InvalidateMIDXCache) started before
	// InvalidateCache() from overwriting the cache with stale packs after
	// InvalidateCache() returns.
	entered := make(chan struct{})
	proceed := make(chan struct{})
	abaSrc := &abaReaderSource{
		dynamicReaderSource: dynamicReaderSource{
			layers: []*midx.Decoded{l0, l1},
			packs:  []midx.PackHandle{c1},
		},
		onPacks: func() {
			select {
			case <-entered:
			default:
				close(entered)
				<-proceed
			}
		},
	}
	abaReader, err := midx.NewMultiPackReader(object.SHA1, abaSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	doneLoad := make(chan error, 1)
	go func() {
		_, lErr := abaReader.Has(ctx, b1.ID())
		doneLoad <- lErr
	}()
	<-entered
	abaSrc.mu.Lock()
	abaSrc.layers = []*midx.Decoded{l0, l1}
	abaSrc.packs = []midx.PackHandle{c1, c2}
	abaSrc.mu.Unlock()
	abaReader.InvalidateCache()
	close(proceed)
	if err := <-doneLoad; err != nil {
		t.Fatalf("in-flight Has: %v", err)
	}
	if ok, err := abaReader.Has(ctx, b2.ID()); err != nil || !ok {
		t.Fatalf("Has(b2) after InvalidateCache ABA race = (%v, %v), want (true, nil)", ok, err)
	}
}

type staleOncePackHandle struct {
	inner  *memPackHandle
	failed atomic.Bool
}

func (h *staleOncePackHandle) Name() string { return h.inner.Name() }
func (h *staleOncePackHandle) LookupByOffset(offset uint64) (uint32, pack.IndexEntry, bool) {
	return h.inner.LookupByOffset(offset)
}
func (h *staleOncePackHandle) HeaderAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, error) {
	if h.failed.CompareAndSwap(false, true) {
		return object.KindInvalid, 0, &object.StaleError{ID: id}
	}
	return h.inner.HeaderAtOffsetForID(ctx, offset, id)
}
func (h *staleOncePackHandle) OpenAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	return h.inner.OpenAtOffsetForID(ctx, offset, id)
}

type refreshableReaderSource struct {
	dynamicReaderSource
	refreshCalls atomic.Int64
	onRefresh    func(*refreshableReaderSource)
}

func (s *refreshableReaderSource) InvalidateMIDXCache() {}
func (s *refreshableReaderSource) RefreshIfMIDXChanged(context.Context) (bool, error) {
	return false, nil
}
func (s *refreshableReaderSource) RefreshAfterReadFailure(context.Context) error {
	s.refreshCalls.Add(1)
	if s.onRefresh != nil {
		s.onRefresh(s)
	}
	return nil
}

type abaReaderSource struct {
	dynamicReaderSource
	onPacks func()
}

func (s *abaReaderSource) InvalidateMIDXCache()                               {}
func (s *abaReaderSource) RefreshIfMIDXChanged(context.Context) (bool, error) { return false, nil }
func (s *abaReaderSource) RefreshAfterReadFailure(context.Context) error      { return nil }

func (s *abaReaderSource) MIDXPacks(ctx context.Context) ([]midx.PackHandle, error) {
	p, err := s.dynamicReaderSource.MIDXPacks(ctx)
	if s.onPacks != nil {
		s.onPacks()
	}
	return p, err
}

type epochCountingSource struct {
	refreshableReaderSource
	epoch     atomic.Uint64
	packCalls atomic.Int64
}

func (s *epochCountingSource) MIDXPackEpoch() uint64 { return s.epoch.Load() }

func (s *epochCountingSource) MIDXPacks(ctx context.Context) ([]midx.PackHandle, error) {
	s.packCalls.Add(1)
	return s.refreshableReaderSource.MIDXPacks(ctx)
}

func TestMultiPackReaderPackEpochSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("epoch-blob-1"))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("epoch-blob-2"))
	if err != nil {
		t.Fatal(err)
	}
	p1 := buildMemPack(t, ctx, object.SHA1, false, "", b1)
	p2 := buildMemPack(t, ctx, object.SHA1, false, "", b2)
	l0 := encodeMIDXViewForPacks(t, object.SHA1, midx.Version1, true, []*memStoredEntryPackHandle{p1}, nil)
	l1 := encodeMIDXViewForPacks(t, object.SHA1, midx.Version1, true, []*memStoredEntryPackHandle{p2}, map[object.ID]struct{}{b1.ID(): {}})

	src := &epochCountingSource{}
	src.layers = []*midx.Decoded{l0, l1}
	src.packs = []midx.PackHandle{p1, p2}

	r, err := midx.NewMultiPackReader(object.SHA1, src, 0)
	if err != nil {
		t.Fatal(err)
	}

	// 1. MIDXPackEpoch() == 0 disables epoch short-circuiting so MIDXPacks is queried every lookup.
	src.epoch.Store(0)
	src.packCalls.Store(0)
	for range 3 {
		if ok, err := r.Has(ctx, b1.ID()); err != nil || !ok {
			t.Fatalf("Has(b1, epoch=0) = (%v, %v), want (true, nil)", ok, err)
		}
	}
	if got := src.packCalls.Load(); got != 3 {
		t.Fatalf("MIDXPacks calls at epoch=0 = %d, want 3", got)
	}

	// 2. Non-zero MIDXPackEpoch() caches verified layers with 0 redundant MIDXPacks calls on steady state.
	src.epoch.Store(5)
	src.packCalls.Store(0)
	for range 4 {
		if ok, err := r.Has(ctx, b2.ID()); err != nil || !ok {
			t.Fatalf("Has(b2, epoch=5) = (%v, %v), want (true, nil)", ok, err)
		}
	}
	if got := src.packCalls.Load(); got != 1 {
		t.Fatalf("MIDXPacks calls across 4 steady-state lookups at epoch=5 = %d, want 1", got)
	}

	// 3. Advancing MIDXPackEpoch() when pack inventory changes re-verifies immediately.
	src.mu.Lock()
	src.packs = []midx.PackHandle{p1} // drop p2 so l1 is truncated
	src.mu.Unlock()
	src.epoch.Store(6)
	if ok, err := r.Has(ctx, b2.ID()); err != nil || ok {
		t.Fatalf("Has(b2) after pack removal + epoch bump = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := r.Has(ctx, b1.ID()); err != nil || !ok {
		t.Fatalf("Has(b1) after upper-layer truncation = (%v, %v), want (true, nil)", ok, err)
	}

	// 4. InvalidateCache forces fresh MIDXPacks call even at unchanged epoch.
	beforeRefreshCalls := src.packCalls.Load()
	r.InvalidateCache()
	if ok, err := r.Has(ctx, b1.ID()); err != nil || !ok {
		t.Fatalf("Has(b1) after InvalidateCache = (%v, %v), want (true, nil)", ok, err)
	}
	if src.packCalls.Load() <= beforeRefreshCalls {
		t.Fatalf("InvalidateCache did not invalidate epoch snapshot: packCalls=%d", src.packCalls.Load())
	}
}

func TestMultiPackReaderDirectReadHeaderAndOpenObjectSized(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx-direct-sized-open\n"))
	if err != nil {
		t.Fatal(err)
	}
	missing, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx-direct-missing\n"))
	if err != nil {
		t.Fatal(err)
	}
	wrongFmt, err := object.NewBlob(ctx, object.SHA256, object.NewStringContent("midx-direct-sha256\n"))
	if err != nil {
		t.Fatal(err)
	}

	p1 := buildMemPack(t, ctx, object.SHA1, false, "", b1)
	l0 := encodeMIDXViewForPacks(t, object.SHA1, midx.Version1, true, []*memStoredEntryPackHandle{p1}, nil)
	src := &epochCountingSource{}
	src.layers = []*midx.Decoded{l0}
	src.packs = []midx.PackHandle{p1}
	r, err := midx.NewMultiPackReader(object.SHA1, src, 0)
	if err != nil {
		t.Fatal(err)
	}

	kind, sz, err := r.ReadHeader(ctx, b1.ID())
	if err != nil || kind != object.KindBlob || sz != uint64(len("midx-direct-sized-open\n")) {
		t.Fatalf("ReadHeader(b1) = (%v, %d, %v)", kind, sz, err)
	}
	oKind, oSz, rc, err := r.OpenObjectSized(ctx, b1.ID())
	if err != nil || oKind != object.KindBlob || oSz != sz {
		t.Fatalf("OpenObjectSized(b1) = (%v, %d, %v)", oKind, oSz, err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(got) != "midx-direct-sized-open\n" {
		t.Fatalf("OpenObjectSized ReadAll = (%q, %v)", got, err)
	}

	if _, _, err := r.ReadHeader(ctx, object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("ReadHeader(zero) = %v, want ErrInvalidLookupArgument", err)
	}
	if _, _, _, err := r.OpenObjectSized(ctx, wrongFmt.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("OpenObjectSized(wrongFmt) = %v, want ErrFormatMismatch", err)
	}
	if _, _, err := r.ReadHeader(ctx, missing.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("ReadHeader(missing) = %v, want ErrNotFound", err)
	}
	if _, _, _, err := r.OpenObjectSized(ctx, missing.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("OpenObjectSized(missing) = %v, want ErrNotFound", err)
	}
}
