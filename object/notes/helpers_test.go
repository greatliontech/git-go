package notes

import (
	"context"
	"encoding/binary"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

// memObjectStore is a minimal in-memory object.Reader, object.Checker, and
// object.Persister used by pure Tier 1 unit tests without importing stores/*.
type memObjectStore struct {
	format object.Format
	mu     sync.RWMutex
	objs   map[object.ID]object.Object
}

func newMemObjectStore(format object.Format) *memObjectStore {
	return &memObjectStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *memObjectStore) Format() object.Format { return s.format }

func (s *memObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *memObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	obj, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, s), nil
}

func (s *memObjectStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, obj := range objs {
		if obj == nil {
			continue
		}
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			return err
		}
		var stored object.Object
		switch obj.Kind() {
		case object.KindBlob:
			stored, err = object.NewBlob(ctx, s.format, object.NewBytesContent(raw))
		case object.KindTree:
			// Re-decode from raw tree bytes bound to s so child entries resolve
			// lazily through s rather than retaining spec-time in-memory objects.
			lazy, lErr := object.NewLazyObject(obj.ID(), object.KindTree, object.NewBytesContent(raw), s)
			err = lErr
			stored = lazy
		default:
			stored, err = object.NewLazyObject(obj.ID(), obj.Kind(), object.NewBytesContent(raw), s)
		}
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.objs[obj.ID()] = stored
		s.mu.Unlock()
	}
	return nil
}

// countingTree wraps an object.Tree and counts Entries and Entry calls on both
// itself and each immediate child ModeDir subtree by child name so tests can
// prove REQ-notes-subtree-reuse zero-read guarantees.
type countingTree struct {
	inner       object.Tree
	rootReads   atomic.Int64
	mu          sync.Mutex
	subdirReads map[string]*atomic.Int64
}

func wrapCountingTree(root object.Tree) *countingTree {
	return &countingTree{
		inner:       root,
		subdirReads: make(map[string]*atomic.Int64),
	}
}

func (c *countingTree) Format() object.Format                    { return c.inner.Format() }
func (c *countingTree) Kind() object.Kind                        { return c.inner.Kind() }
func (c *countingTree) ID() object.ID                            { return c.inner.ID() }
func (c *countingTree) Size(ctx context.Context) (uint64, error) { return c.inner.Size(ctx) }
func (c *countingTree) Open(ctx context.Context) (io.ReadCloser, error) {
	return c.inner.Open(ctx)
}

func (c *countingTree) counterFor(name string) *atomic.Int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	cnt := c.subdirReads[name]
	if cnt == nil {
		cnt = &atomic.Int64{}
		c.subdirReads[name] = cnt
	}
	return cnt
}

func (c *countingTree) ReadsForSubdir(name string) int64 {
	return c.counterFor(name).Load()
}

func (c *countingTree) Entries(ctx context.Context) ([]object.Entry, error) {
	c.rootReads.Add(1)
	entries, err := c.inner.Entries(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]object.Entry, len(entries))
	for i, e := range entries {
		if e.Mode() == object.ModeDir {
			obj, ok := e.Object()
			if ok && obj != nil {
				if subTree, ok := obj.(object.Tree); ok {
					cnt := c.counterFor(e.Name())
					wrappedSub := &leafCountingSubtree{inner: subTree, reads: cnt}
					wrappedEntry, nErr := object.NewEntry(e.Name(), object.ModeDir, wrappedSub)
					if nErr != nil {
						return nil, nErr
					}
					out[i] = wrappedEntry
					continue
				}
			}
		}
		out[i] = e
	}
	return out, nil
}

func (c *countingTree) Entry(ctx context.Context, name string) (object.Entry, error) {
	c.rootReads.Add(1)
	return c.inner.Entry(ctx, name)
}

type leafCountingSubtree struct {
	inner object.Tree
	reads *atomic.Int64
}

func (s *leafCountingSubtree) Format() object.Format                    { return s.inner.Format() }
func (s *leafCountingSubtree) Kind() object.Kind                        { return s.inner.Kind() }
func (s *leafCountingSubtree) ID() object.ID                            { return s.inner.ID() }
func (s *leafCountingSubtree) Size(ctx context.Context) (uint64, error) { return s.inner.Size(ctx) }
func (s *leafCountingSubtree) Open(ctx context.Context) (io.ReadCloser, error) {
	return s.inner.Open(ctx)
}

func (s *leafCountingSubtree) Entries(ctx context.Context) ([]object.Entry, error) {
	s.reads.Add(1)
	return s.inner.Entries(ctx)
}

func (s *leafCountingSubtree) Entry(ctx context.Context, name string) (object.Entry, error) {
	s.reads.Add(1)
	return s.inner.Entry(ctx, name)
}

func deterministicID(t testing.TB, format object.Format, seed uint64) object.ID {
	t.Helper()
	h, err := object.NewRawHasher(format)
	if err != nil {
		t.Fatalf("NewRawHasher: %v", err)
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], seed)
	_, _ = h.Write(buf[:])
	id, err := h.SumID()
	if err != nil {
		t.Fatalf("SumID: %v", err)
	}
	return id
}

func idWithBytePrefix(t testing.TB, format object.Format, prefix []byte, fill byte) object.ID {
	t.Helper()
	raw := make([]byte, format.RawSize())
	for i := range raw {
		raw[i] = fill
	}
	copy(raw, prefix)
	if allZero(raw) {
		raw[len(raw)-1] = 1
	}
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		t.Fatalf("IDFromRawBytes: %v", err)
	}
	return id
}

func allZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func mustBlob(t testing.TB, format object.Format, data string) object.Blob {
	t.Helper()
	b, err := object.NewBlob(context.Background(), format, object.NewStringContent(data))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	return b
}

func mustEntry(t testing.TB, name string, mode object.Mode, target object.Object) object.Entry {
	t.Helper()
	e, err := object.NewEntry(name, mode, target)
	if err != nil {
		t.Fatalf("NewEntry(%s): %v", name, err)
	}
	return e
}

func mustBuildPathTree(t testing.TB, format object.Format, files map[string]object.Entry) object.Tree {
	t.Helper()
	ctx := context.Background()
	if len(files) == 0 {
		tr, err := object.NewTree(ctx, format, nil)
		if err != nil {
			t.Fatalf("NewTree(empty): %v", err)
		}
		return tr
	}
	updates := make([]object.PathEntry, 0, len(files))
	for path, entry := range files {
		parts := strings.Split(path, "/")
		last := parts[len(parts)-1]
		var leaf object.Entry
		var err error
		if entry.Mode() == object.ModeGitlink {
			leaf, err = object.NewGitlink(format, last, entry.TargetID())
		} else {
			obj, _ := entry.Object()
			leaf, err = object.NewEntry(last, entry.Mode(), obj)
		}
		if err != nil {
			t.Fatalf("NewEntry(%s): %v", path, err)
		}
		updates = append(updates, object.PathEntry{Path: path, Entry: leaf})
	}
	tr, err := object.PutPaths(ctx, format, nil, updates...)
	if err != nil {
		t.Fatalf("PutPaths: %v", err)
	}
	return tr
}

type testFataler interface {
	Helper()
	Fatalf(format string, args ...any)
}

func collectTreePathsRecursive(t testFataler, root object.Tree, prefix string, out map[string]object.Entry) {
	t.Helper()
	entries, err := root.Entries(context.Background())
	if err != nil {
		t.Fatalf("Entries(%q): %v", prefix, err)
	}
	for _, e := range entries {
		p := e.Name()
		if prefix != "" {
			p = prefix + "/" + e.Name()
		}
		if e.Mode() == object.ModeDir {
			obj, ok := e.Object()
			if !ok || obj == nil {
				t.Fatalf("ModeDir entry %q missing Object", p)
			}
			collectTreePathsRecursive(t, obj.(object.Tree), p, out)
			continue
		}
		out[p] = e
	}
}

func rapidNonNullID(format object.Format) *rapid.Generator[object.ID] {
	return rapid.Custom(func(rt *rapid.T) object.ID {
		raw := rapid.SliceOfN(rapid.Byte(), format.RawSize(), format.RawSize()).Draw(rt, "raw")
		if allZero(raw) {
			raw[len(raw)-1] = 1
		}
		id, err := object.IDFromRawBytes(format, raw)
		if err != nil {
			rt.Fatalf("IDFromRawBytes: %v", err)
		}
		return id
	})
}
