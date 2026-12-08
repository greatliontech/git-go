package commitgraph_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/revision/commitgraph"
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

func (s *memStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	ids := slices.Clone(s.scanOrder)
	s.mu.RUnlock()
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.RLock()
		_, stillPresent := s.objects[id]
		s.mu.RUnlock()
		if !stillPresent {
			continue
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

type trackedBytesContent struct {
	store *memStore
	id    object.ID
	raw   []byte
}

func (c trackedBytesContent) Size(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return uint64(len(c.raw)), nil
}

func (c trackedBytesContent) Open(ctx context.Context) (io.ReadCloser, error) {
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
	lazy, err := object.NewLazyObject(id, kind, trackedBytesContent{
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

func (s *memStore) markPromised(id object.ID, remote string) {
	s.mu.Lock()
	delete(s.objects, id)
	s.promised[id] = remote
	s.mu.Unlock()
}

func (s *memStore) injectFailure(id object.ID, err error) {
	s.mu.Lock()
	s.failures[id] = err
	s.mu.Unlock()
}

func (s *memStore) resetCounters() {
	s.mu.Lock()
	clear(s.hasCalls)
	clear(s.objectCalls)
	clear(s.openCalls)
	s.mu.Unlock()
}

func (s *memStore) totalOpenCalls() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	total := 0
	for _, n := range s.openCalls {
		total += n
	}
	return total
}

func (s *memStore) commit(t testing.TB, id object.ID) object.Commit {
	t.Helper()
	obj, err := s.Object(context.Background(), id)
	if err != nil {
		t.Fatalf("Object(%s): %v", id, err)
	}
	return obj.(object.Commit)
}

type readerWithoutChecker struct {
	base object.Reader
}

func (r readerWithoutChecker) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.base.Object(ctx, id)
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
	empty, err := object.NewTree(ctx, store.format, nil)
	if err != nil {
		t.Fatalf("NewTree(empty): %v", err)
	}
	store.putWire(t, empty)
	if len(files) == 0 {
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

type commitSpecOpts struct {
	authorSec    int64
	hasAuthorSec bool
	authorName   string
	message      string
	files        map[string]string
	encoding     *string
	extraHeaders []object.Header
}

func makeCommit(
	t testing.TB,
	store *memStore,
	committerSec int64,
	parents []object.Commit,
	opts commitSpecOpts,
) object.Commit {
	t.Helper()
	ctx := context.Background()
	tr := buildTree(t, store, opts.files)
	aSec := committerSec
	if opts.hasAuthorSec {
		aSec = opts.authorSec
	}
	aName := opts.authorName
	if aName == "" {
		aName = "Author"
	}
	msg := opts.message
	if msg == "" {
		msg = fmt.Sprintf("commit at %d\n", committerSec)
	}
	var encOpt opt.Val[string]
	if opts.encoding != nil {
		encOpt = opt.Of(*opts.encoding)
	}
	c, err := object.NewCommit(ctx, store.format, object.CommitSpec{
		Tree:         tr,
		Parents:      parents,
		Author:       testIdentity(aName, aSec),
		Committer:    testIdentity("Committer", committerSec),
		Encoding:     encOpt,
		ExtraHeaders: opts.extraHeaders,
		Message:      object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	store.putWire(t, c)
	return store.commit(t, c.ID())
}

// makeRawCommit stores a handcrafted raw commit wire payload (allowing e.g.
// duplicate parent headers or arbitrary timestamps) and returns its bound Commit.
func makeRawCommit(
	t testing.TB,
	store *memStore,
	treeID object.ID,
	parentIDs []object.ID,
	authorSec, committerSec int64,
	msg string,
) object.Commit {
	t.Helper()
	ctx := context.Background()
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "tree %s\n", treeID)
	for _, pid := range parentIDs {
		fmt.Fprintf(&buf, "parent %s\n", pid)
	}
	fmt.Fprintf(&buf, "author Author <author@example.test> %d +0000\n", authorSec)
	fmt.Fprintf(&buf, "committer Committer <committer@example.test> %d +0000\n\n%s", committerSec, msg)
	raw := buf.Bytes()
	id, err := object.ComputeID(ctx, store.format, object.KindCommit, object.NewBytesContent(raw))
	if err != nil {
		t.Fatalf("ComputeID: %v", err)
	}
	store.putRawBytes(t, id, object.KindCommit, raw)
	return store.commit(t, id)
}

func makeSeedID(t testing.TB, format object.Format, seed byte) object.ID {
	t.Helper()
	raw := make([]byte, format.RawSize())
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		t.Fatalf("IDFromRawBytes: %v", err)
	}
	return id
}

type customChunk struct {
	id   uint32
	data []byte
}

func assembleCustomCGPH(t testing.TB, format object.Format, version, hashByte, baseGraphs uint8, chunks []customChunk) []byte {
	t.Helper()
	tocBytes := (len(chunks) + 1) * 12
	payloadStart := uint64(8 + tocBytes)

	var buf bytes.Buffer
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], 0x43475048)
	hdr[4] = version
	hdr[5] = hashByte
	hdr[6] = uint8(len(chunks))
	hdr[7] = baseGraphs
	buf.Write(hdr[:])

	curOff := payloadStart
	var row [12]byte
	for _, ch := range chunks {
		binary.BigEndian.PutUint32(row[0:4], ch.id)
		binary.BigEndian.PutUint64(row[4:12], curOff)
		buf.Write(row[:])
		curOff += uint64(len(ch.data))
	}
	binary.BigEndian.PutUint32(row[0:4], 0)
	binary.BigEndian.PutUint64(row[4:12], curOff)
	buf.Write(row[:])

	for _, ch := range chunks {
		buf.Write(ch.data)
	}

	hasher, err := object.NewRawHasher(format)
	if err != nil {
		t.Fatalf("NewRawHasher: %v", err)
	}
	_, _ = hasher.Write(buf.Bytes())
	sum, err := hasher.SumID()
	if err != nil {
		t.Fatalf("SumID: %v", err)
	}
	buf.Write(sum.RawBytes())
	return buf.Bytes()
}

func recomputeTrailer(t testing.TB, format object.Format, graphBytes []byte) []byte {
	t.Helper()
	out := bytes.Clone(graphBytes)
	rawSize := format.RawSize()
	body := out[:len(out)-rawSize]
	hasher, err := object.NewRawHasher(format)
	if err != nil {
		t.Fatalf("NewRawHasher: %v", err)
	}
	_, _ = hasher.Write(body)
	sum, err := hasher.SumID()
	if err != nil {
		t.Fatalf("SumID: %v", err)
	}
	copy(out[len(out)-rawSize:], sum.RawBytes())
	return out
}

func findChunkPayloadRange(f *commitgraph.File, chunkID uint32) (uint64, uint64, bool) {
	for _, sp := range f.Chunks() {
		if sp.ID == chunkID {
			return sp.Offset, sp.Length, true
		}
	}
	return 0, 0, false
}

// uncomparableStoreReader is an uncomparable value type implementing
// object.Reader, object.Formatter, object.Checker, and object.Scanner without
// UnwrapStore so it acts directly as a provenance root.
type uncomparableStoreReader struct {
	backing *memStore
	tags    map[string]int
}

func (r uncomparableStoreReader) Format() object.Format {
	return r.backing.Format()
}

func (r uncomparableStoreReader) Has(ctx context.Context, id object.ID) (bool, error) {
	return r.backing.Has(ctx, id)
}

func (r uncomparableStoreReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.backing.Object(ctx, id)
}

func (r uncomparableStoreReader) Each(ctx context.Context, fn func(object.ID) error) error {
	return r.backing.Each(ctx, fn)
}
