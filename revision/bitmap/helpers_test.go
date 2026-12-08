package bitmap_test

import (
	"bytes"
	"context"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/revision/bitmap"
)

type memStore struct {
	mu          sync.RWMutex
	format      object.Format
	objects     map[object.ID]object.Object
	scanOrder   []object.ID
	promised    map[object.ID]string
	failures    map[object.ID]error
	hasCalls    map[object.ID]int
	objectCalls map[object.ID]int
	openCalls   map[object.ID]int
}

func newMemStore(format object.Format) *memStore {
	return &memStore{
		format:      format,
		objects:     make(map[object.ID]object.Object),
		promised:    make(map[object.ID]string),
		failures:    make(map[object.ID]error),
		hasCalls:    make(map[object.ID]int),
		objectCalls: make(map[object.ID]int),
		openCalls:   make(map[object.ID]int),
	}
}

func (s *memStore) Format() object.Format { return s.format }

func (s *memStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.Lock()
	s.hasCalls[id]++
	err, fail := s.failures[id]
	_, ok := s.objects[id]
	s.mu.Unlock()
	if fail {
		return false, err
	}
	return ok, nil
}

func (s *memStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.objectCalls[id]++
	err, fail := s.failures[id]
	prom, isProm := s.promised[id]
	obj, ok := s.objects[id]
	s.mu.Unlock()
	if fail {
		return nil, err
	}
	if isProm {
		return nil, &promisor.PromisedError{ID: id, Reason: prom}
	}
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, s), nil
}

func (s *memStore) allIDs() []object.ID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.scanOrder)
}

type trackedContent struct {
	store *memStore
	id    object.ID
	raw   []byte
}

func (c trackedContent) Size(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return uint64(len(c.raw)), nil
}

func (c trackedContent) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.store.mu.Lock()
	c.store.openCalls[c.id]++
	c.store.mu.Unlock()
	return io.NopCloser(bytes.NewReader(c.raw)), nil
}

func (s *memStore) putWire(t testing.TB, obj object.Object) {
	t.Helper()
	raw, err := object.ReadAll(context.Background(), obj)
	if err != nil {
		t.Fatalf("ReadAll(%s): %v", obj.ID(), err)
	}
	s.putRawBytes(t, obj.ID(), obj.Kind(), raw)
}

func (s *memStore) putRawBytes(t testing.TB, id object.ID, kind object.Kind, raw []byte) {
	t.Helper()
	lazy, err := object.NewLazyObject(id, kind, trackedContent{
		store: s,
		id:    id,
		raw:   bytes.Clone(raw),
	}, nil)
	if err != nil {
		t.Fatalf("NewLazyObject(%s): %v", id, err)
	}
	s.mu.Lock()
	if _, exists := s.objects[id]; !exists {
		s.scanOrder = append(s.scanOrder, id)
	}
	s.objects[id] = lazy
	s.mu.Unlock()
}

func (s *memStore) deleteObject(id object.ID) {
	s.mu.Lock()
	delete(s.objects, id)
	s.mu.Unlock()
}

func testIdentity(name string, sec int64) object.Identity {
	return object.Identity{
		Name:  name,
		Email: strings.ToLower(strings.ReplaceAll(name, " ", ".")) + "@example.test",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 0},
	}
}

func buildTree(t testing.TB, store *memStore, files map[string]string) object.Tree {
	t.Helper()
	ctx := context.Background()
	if len(files) == 0 {
		empty, err := object.NewTree(ctx, store.format, nil)
		if err != nil {
			t.Fatalf("NewTree(empty): %v", err)
		}
		store.putWire(t, empty)
		obj, _ := store.Object(ctx, empty.ID())
		return obj.(object.Tree)
	}

	type dirNode struct {
		subdirs map[string]*dirNode
		blobs   map[string]object.Blob
	}
	root := &dirNode{
		subdirs: make(map[string]*dirNode),
		blobs:   make(map[string]object.Blob),
	}
	for _, relPath := range slices.Sorted(maps.Keys(files)) {
		b, err := object.NewBlob(ctx, store.format, object.NewStringContent(files[relPath]))
		if err != nil {
			t.Fatalf("NewBlob(%s): %v", relPath, err)
		}
		store.putWire(t, b)
		parts := strings.Split(relPath, "/")
		cur := root
		for _, comp := range parts[:len(parts)-1] {
			sub := cur.subdirs[comp]
			if sub == nil {
				sub = &dirNode{
					subdirs: make(map[string]*dirNode),
					blobs:   make(map[string]object.Blob),
				}
				cur.subdirs[comp] = sub
			}
			cur = sub
		}
		cur.blobs[parts[len(parts)-1]] = b
	}

	var buildDir func(n *dirNode) object.Tree
	buildDir = func(n *dirNode) object.Tree {
		var entries []object.Entry
		for name, b := range n.blobs {
			e, err := object.NewEntry(name, object.ModeRegular, b)
			if err != nil {
				t.Fatalf("NewEntry(blob %s): %v", name, err)
			}
			entries = append(entries, e)
		}
		for name, sub := range n.subdirs {
			subTree := buildDir(sub)
			e, err := object.NewEntry(name, object.ModeDir, subTree)
			if err != nil {
				t.Fatalf("NewEntry(dir %s): %v", name, err)
			}
			entries = append(entries, e)
		}
		tr, err := object.NewTree(ctx, store.format, entries)
		if err != nil {
			t.Fatalf("NewTree: %v", err)
		}
		store.putWire(t, tr)
		return tr
	}

	built := buildDir(root)
	obj, _ := store.Object(ctx, built.ID())
	return obj.(object.Tree)
}

func makeCommit(
	t testing.TB,
	store *memStore,
	sec int64,
	parents []object.Commit,
	files map[string]string,
	msg string,
) object.Commit {
	t.Helper()
	ctx := context.Background()
	tr := buildTree(t, store, files)
	if msg == "" {
		msg = fmt.Sprintf("commit %d\n", sec)
	}
	c, err := object.NewCommit(ctx, store.format, object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    testIdentity("Author", sec),
		Committer: testIdentity("Committer", sec),
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	store.putWire(t, c)
	obj, _ := store.Object(ctx, c.ID())
	return obj.(object.Commit)
}

func makeTag(
	t testing.TB,
	store *memStore,
	name string,
	target object.Object,
	sec int64,
) object.Tag {
	t.Helper()
	ctx := context.Background()
	tagger := testIdentity("Tagger", sec)
	tg, err := object.NewTag(ctx, store.format, object.TagSpec{
		Target:  target,
		Name:    name,
		Tagger:  opt.Of(tagger),
		Message: object.NewStringContent(fmt.Sprintf("tag %s\n", name)),
	})
	if err != nil {
		t.Fatalf("NewTag(%s): %v", name, err)
	}
	store.putWire(t, tg)
	obj, _ := store.Object(ctx, tg.ID())
	return obj.(object.Tag)
}

func makeSyntheticID(t testing.TB, format object.Format, seed byte, idx uint32) object.ID {
	t.Helper()
	raw := make([]byte, format.RawSize())
	raw[0] = seed
	raw[1] = byte(idx >> 24)
	raw[2] = byte(idx >> 16)
	raw[3] = byte(idx >> 8)
	raw[4] = byte(idx)
	for i := 5; i < len(raw); i++ {
		raw[i] = seed ^ byte(i) ^ byte(idx)
	}
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// buildPackIndexAndSpace creates a PackIndex and PositionSpace assigning
// increasing pack offsets in the exact order of idsInOffsetOrder.
func buildPackIndexAndSpace(
	t testing.TB,
	format object.Format,
	idsInOffsetOrder []object.ID,
	packSeed byte,
) (*pack.Index, *bitmap.PositionSpace) {
	t.Helper()
	packSum := makeSyntheticID(t, format, packSeed, uint32(len(idsInOffsetOrder)+1))
	entries := make([]pack.IndexEntry, len(idsInOffsetOrder))
	for i, id := range idsInOffsetOrder {
		entries[i] = pack.IndexEntry{
			ID:     id,
			Offset: uint64(64 + i*128),
			CRC32:  uint32(i + 1),
		}
	}
	idxBytes, err := pack.EncodeIndexV2WithLargeOffsetThreshold(format, entries, packSum, 0)
	if err != nil {
		t.Fatalf("EncodeIndexV2: %v", err)
	}
	idx, err := pack.DecodeIndex(format, idxBytes)
	if err != nil {
		t.Fatalf("DecodeIndex: %v", err)
	}
	space, err := bitmap.NewPackPositionSpace(idx)
	if err != nil {
		t.Fatalf("NewPackPositionSpace: %v", err)
	}
	return idx, space
}

// buildMIDXLayerWithChunks builds a DecodedMIDX with optional embedded RIDX and BTMP chunks,
// plus optional .rev sidecar bytes.
func buildMIDXLayerWithChunks(
	t testing.TB,
	format object.Format,
	packNames []string,
	entries []midx.Entry,
	preferredPack int,
	preceding uint32,
	embedRIDX bool,
	embedBTMP bool,
	emitRevSidecar bool,
) (*midx.Decoded, []byte) {
	t.Helper()
	entries = slices.Clone(entries)
	slices.SortFunc(entries, func(a, b midx.Entry) int {
		return bytes.Compare(a.ID.RawBytes(), b.ID.RawBytes())
	})
	baseBytes, _, err := midx.Encode(format, midx.Version1, packNames, entries)
	if err != nil {
		t.Fatalf("EncodeMIDX: %v", err)
	}
	revOrder := midx.ComputeReverseOrder(entries, preferredPack)

	var extras []midx.ExtraChunk
	if embedRIDX {
		ridxData, rErr := midx.EncodeEmbeddedReverseOrder(revOrder, preceding)
		if rErr != nil {
			t.Fatalf("EncodeEmbeddedReverseOrder: %v", rErr)
		}
		extras = append(extras, midx.ExtraChunk{ID: midx.ChunkRIDX, Data: ridxData})
	}
	if embedBTMP {
		spans, sErr := midx.ComputeBitmappedPacks(len(packNames), entries, revOrder, preceding)
		if sErr != nil {
			t.Fatalf("ComputeBitmappedPacks: %v", sErr)
		}
		extras = append(extras, midx.ExtraChunk{ID: midx.ChunkBTMP, Data: midx.EncodeBitmappedPacks(spans)})
	}

	finalBytes := baseBytes
	if len(extras) > 0 {
		finalBytes, _, err = midx.AppendChunks(format, baseBytes, extras...)
		if err != nil {
			t.Fatalf("AppendMIDXChunks: %v", err)
		}
	}
	dec, err := midx.Decode(format, finalBytes)
	if err != nil {
		t.Fatalf("DecodeMIDX: %v", err)
	}

	var revBytes []byte
	if emitRevSidecar {
		revBytes, err = midx.EncodeReverseIndex(format, entries, preferredPack, preceding, dec.Checksum)
		if err != nil {
			t.Fatalf("EncodeMIDXReverseIndex: %v", err)
		}
	}
	return dec, revBytes
}

func recomputeBitmapTrailer(t testing.TB, format object.Format, raw []byte) []byte {
	t.Helper()
	cloned := bytes.Clone(raw)
	bodyEnd := len(cloned) - format.RawSize()
	sum, err := pack.ComputeRawStreamDigest(format, cloned[:bodyEnd])
	if err != nil {
		t.Fatal(err)
	}
	copy(cloned[bodyEnd:], sum.RawBytes())
	return cloned
}

func buildBenchBitmapFixture(tb testing.TB, commitCount int) (*memStore, *bitmap.PositionSpace, []bitmap.CommitCandidate, object.ID, object.ID) {
	tb.Helper()
	ctx := context.Background()
	store := newMemStore(object.SHA1)
	putObj := func(obj object.Object) {
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			tb.Fatal(err)
		}
		lazy, err := object.NewLazyObject(obj.ID(), obj.Kind(), object.NewBytesContent(raw), nil)
		if err != nil {
			tb.Fatal(err)
		}
		store.objects[obj.ID()] = lazy
		store.scanOrder = append(store.scanOrder, obj.ID())
	}

	blobs := make([]object.Blob, 12)
	for i := range blobs {
		bl, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(fmt.Appendf(nil, "init-%d\n", i)))
		if err != nil {
			tb.Fatal(err)
		}
		putObj(bl)
		blobs[i] = bl
	}

	commits := make([]object.Commit, 0, commitCount)
	for i := range commitCount {
		slot := i % len(blobs)
		bl, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(fmt.Appendf(nil, "rev-%d-slot-%d\n", i, slot)))
		if err != nil {
			tb.Fatal(err)
		}
		putObj(bl)
		blobs[slot] = bl

		ents := make([]object.Entry, len(blobs))
		for j, cur := range blobs {
			ent, err := object.NewEntry(fmt.Sprintf("f_%02d.txt", j), object.ModeRegular, cur)
			if err != nil {
				tb.Fatal(err)
			}
			ents[j] = ent
		}
		tr, err := object.NewTree(ctx, object.SHA1, ents)
		if err != nil {
			tb.Fatal(err)
		}
		putObj(tr)

		var parents []object.Commit
		if i > 0 {
			parents = append(parents, commits[i-1])
		}
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tr,
			Parents:   parents,
			Author:    testIdentity("Author", int64(1700000000+i*60)),
			Committer: testIdentity("Committer", int64(1700000000+i*60)),
			Message:   object.NewBytesContent(fmt.Appendf(nil, "c %d\n", i)),
		})
		if err != nil {
			tb.Fatal(err)
		}
		putObj(cm)
		commits = append(commits, cm)
	}

	allIDs := store.allIDs()
	idxEntries := make([]pack.IndexEntry, len(allIDs))
	for i, id := range allIDs {
		idxEntries[i] = pack.IndexEntry{ID: id, Offset: uint64(64 + i*128)}
	}
	packSum, err := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	if err != nil {
		tb.Fatal(err)
	}
	idxBytes, err := pack.EncodeIndexV2WithLargeOffsetThreshold(object.SHA1, idxEntries, packSum, 0)
	if err != nil {
		tb.Fatal(err)
	}
	idx, err := pack.DecodeIndex(object.SHA1, idxBytes)
	if err != nil {
		tb.Fatal(err)
	}
	space, err := bitmap.NewPackPositionSpace(idx)
	if err != nil {
		tb.Fatal(err)
	}
	tipID := commits[len(commits)-1].ID()
	baseID := commits[len(commits)/2].ID()
	cands, err := bitmap.CollectTargetCandidates(ctx, store, space, []object.ID{tipID})
	if err != nil {
		tb.Fatal(err)
	}
	return store, space, cands, tipID, baseID
}
