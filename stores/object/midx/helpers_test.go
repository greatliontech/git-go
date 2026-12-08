package objmidx_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
)

type testFailer interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

type memPackObjectReader struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func (r *memPackObjectReader) Format() object.Format { return r.format }
func (r *memPackObjectReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := r.objs[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

type testPackHandle struct {
	name     string
	packPath string
	idx      *pack.Index
	indexed  *pack.IndexedPack
}

func (h *testPackHandle) Name() string     { return h.name }
func (h *testPackHandle) PackPath() string { return h.packPath }
func (h *testPackHandle) LookupByOffset(offset uint64) (uint32, pack.IndexEntry, bool) {
	entry, idxPos, ok := h.idx.LookupByOffset(offset)
	if !ok {
		return 0, pack.IndexEntry{}, false
	}
	return uint32(idxPos), entry, true
}
func (h *testPackHandle) HeaderAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, error) {
	return h.indexed.HeaderAtOffsetForID(ctx, id, offset)
}
func (h *testPackHandle) OpenAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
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

type testStoredEntryPackHandle struct {
	*testPackHandle
}

func (h *testStoredEntryPackHandle) ReadStoredEntryAtOffset(ctx context.Context, offset uint64, id object.ID) (pack.StoredEntry, bool, error) {
	_, ie, ok := h.LookupByOffset(offset)
	if !ok || h.idx.Version == 1 || !ie.HasCRC32 {
		_, _, err := h.HeaderAtOffsetForID(ctx, offset, id)
		return pack.StoredEntry{}, false, err
	}
	se, err := h.indexed.OpenStoredEntryAtOffset(ctx, id, offset)
	if err != nil {
		return pack.StoredEntry{}, false, err
	}
	return se, true, nil
}

type testNoPathPackHandle struct {
	h *testPackHandle
}

func (n *testNoPathPackHandle) Name() string { return n.h.Name() }
func (n *testNoPathPackHandle) LookupByOffset(offset uint64) (uint32, pack.IndexEntry, bool) {
	return n.h.LookupByOffset(offset)
}
func (n *testNoPathPackHandle) HeaderAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, error) {
	return n.h.HeaderAtOffsetForID(ctx, offset, id)
}
func (n *testNoPathPackHandle) OpenAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	return n.h.OpenAtOffsetForID(ctx, offset, id)
}

type testPackSource struct {
	packDir       string
	format        object.Format
	mu            sync.Mutex
	packs         []*testPackHandle
	storedEntries bool
	omitPackPath  bool
	epoch         uint64
}

func newTestPackSource(packDir string, format object.Format) *testPackSource {
	return &testPackSource{packDir: packDir, format: format, epoch: 1}
}

func (s *testPackSource) setStoredEntriesEnabled(enabled bool) {
	s.mu.Lock()
	s.storedEntries = enabled
	s.epoch++
	s.mu.Unlock()
}

func (s *testPackSource) setOmitPackPath(omit bool) {
	s.mu.Lock()
	s.omitPackPath = omit
	s.epoch++
	s.mu.Unlock()
}

func (s *testPackSource) persistPack(t testFailer, ctx context.Context, objs ...object.Object) *testPackHandle {
	t.Helper()
	reader := &memPackObjectReader{format: s.format, objs: make(map[object.ID]object.Object, len(objs))}
	ids := make([]object.ID, 0, len(objs))
	for _, obj := range objs {
		reader.objs[obj.ID()] = obj
		ids = append(ids, obj.ID())
	}
	wRes, err := pack.Write(ctx, reader, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}
	idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
	for i, e := range wRes.Entries {
		idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
	}
	idxBytes, err := pack.EncodeIndexV2(s.format, idxEntries, wRes.PackChecksum)
	if err != nil {
		t.Fatalf("pack.EncodeIndexV2: %v", err)
	}
	decodedIdx, err := pack.DecodeIndex(s.format, idxBytes)
	if err != nil {
		t.Fatalf("pack.DecodeIndex: %v", err)
	}
	if err := os.MkdirAll(s.packDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	name := "pack-" + wRes.PackChecksum.String()
	packPath := filepath.Join(s.packDir, name+".pack")
	idxPath := filepath.Join(s.packDir, name+".idx")
	s.mu.Lock()
	if i := slices.IndexFunc(s.packs, func(existing *testPackHandle) bool { return existing.name == name }); i >= 0 {
		existing := s.packs[i]
		s.mu.Unlock()
		return existing
	}
	s.mu.Unlock()
	if err := os.WriteFile(packPath, wRes.PackBytes, 0o644); err != nil {
		t.Fatalf("WriteFile pack: %v", err)
	}
	if err := os.WriteFile(idxPath, idxBytes, 0o644); err != nil {
		t.Fatalf("WriteFile idx: %v", err)
	}
	ipOpts := pack.DefaultIndexedPackOptions()
	ipOpts.PackName = name
	indexed, err := pack.OpenIndexedPack(bytes.NewReader(wRes.PackBytes), int64(len(wRes.PackBytes)), decodedIdx, ipOpts)
	if err != nil {
		t.Fatalf("pack.OpenIndexedPack: %v", err)
	}
	h := &testPackHandle{name: name, packPath: packPath, idx: decodedIdx, indexed: indexed}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.packs = append(s.packs, h)
	s.epoch++
	return h
}

func (s *testPackSource) Rescan(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := len(s.packs)
	s.packs = slices.DeleteFunc(s.packs, func(h *testPackHandle) bool {
		_, err := os.Stat(h.packPath)
		return err != nil
	})
	if len(s.packs) != before {
		s.epoch++
	}
	return nil
}

func (s *testPackSource) MIDXPackEpoch() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch
}

func (s *testPackSource) MIDXPacks() []midx.PackHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]midx.PackHandle, len(s.packs))
	for i, h := range s.packs {
		switch {
		case s.omitPackPath:
			out[i] = &testNoPathPackHandle{h: h}
		case s.storedEntries:
			out[i] = &testStoredEntryPackHandle{testPackHandle: h}
		default:
			out[i] = h
		}
	}
	return out
}

func (s *testPackSource) handles() []*testPackHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.packs)
}

func (s *testPackSource) MIDXPackCandidates() []midx.PackCandidate {
	s.mu.Lock()
	packs := slices.Clone(s.packs)
	s.mu.Unlock()
	out := make([]midx.PackCandidate, 0, len(packs))
	for _, pf := range packs {
		fi, err := os.Stat(filepath.Join(s.packDir, pf.Name()+".pack"))
		if err != nil {
			continue
		}
		out = append(out, midx.PackCandidate{
			IdxName: pf.Name() + ".idx",
			Mtime:   fi.ModTime(),
			Entries: pf.idx.Entries,
		})
	}
	return out
}

func candidatesFromPacks(t testFailer, packDir string, packs []*testPackHandle) []midx.PackCandidate {
	t.Helper()
	out := make([]midx.PackCandidate, 0, len(packs))
	for _, pf := range packs {
		idxName := pf.Name() + ".idx"
		fi, err := os.Stat(filepath.Join(packDir, pf.Name()+".pack"))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, midx.PackCandidate{
			IdxName: idxName,
			Mtime:   fi.ModTime(),
			Entries: pf.idx.Entries,
		})
	}
	return out
}
