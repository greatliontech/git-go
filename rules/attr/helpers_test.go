package attr_test

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/worktree"
)

// memObjectStore is a concurrency-safe in-memory object.Reader and
// object.Formatter for unit and oracle tests without importing stores/*.
type memObjectStore struct {
	mu      sync.RWMutex
	format  object.Format
	objs    map[object.ID]object.Object
	errByID map[object.ID]error
	reads   int
}

func newMemObjectStore(format object.Format) *memObjectStore {
	return &memObjectStore{
		format:  format,
		objs:    make(map[object.ID]object.Object),
		errByID: make(map[object.ID]error),
	}
}

func (s *memObjectStore) Format() object.Format {
	return s.format
}

func (s *memObjectStore) readCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.reads
}

func (s *memObjectStore) put(objs ...object.Object) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()
	for _, o := range objs {
		if raw, err := object.ReadAll(ctx, o); err == nil {
			if lazy, lErr := object.NewLazyObject(o.ID(), o.Kind(), object.NewBytesContent(raw), s); lErr == nil {
				s.objs[o.ID()] = lazy
				continue
			}
		}
		s.objs[o.ID()] = object.BindReader(o, s)
	}
}

func (s *memObjectStore) setErr(id object.ID, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errByID[id] = err
}

func (s *memObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.reads++
	inj := s.errByID[id]
	obj, ok := s.objs[id]
	s.mu.Unlock()
	if inj != nil {
		return nil, inj
	}
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

type treeEntrySpec struct {
	Name   string
	Mode   object.Mode
	Object object.Object
}

func mustBlob(tb testing.TB, store *memObjectStore, data string) object.Blob {
	tb.Helper()
	b, err := object.NewBlob(context.Background(), store.Format(), object.NewStringContent(data))
	if err != nil {
		tb.Fatalf("NewBlob: %v", err)
	}
	store.put(b)
	return object.BindReader(b, store).(object.Blob)
}

func mustBytesBlob(tb testing.TB, store *memObjectStore, data []byte) object.Blob {
	tb.Helper()
	b, err := object.NewBlob(context.Background(), store.Format(), object.NewBytesContent(data))
	if err != nil {
		tb.Fatalf("NewBlob: %v", err)
	}
	store.put(b)
	return object.BindReader(b, store).(object.Blob)
}

func mustTree(tb testing.TB, store *memObjectStore, specs ...treeEntrySpec) object.Tree {
	tb.Helper()
	entries := make([]object.Entry, len(specs))
	for i, sp := range specs {
		e, err := object.NewEntry(sp.Name, sp.Mode, sp.Object)
		if err != nil {
			tb.Fatalf("NewEntry(%s): %v", sp.Name, err)
		}
		entries[i] = e
	}
	tr, err := object.NewTree(context.Background(), store.Format(), entries)
	if err != nil {
		tb.Fatalf("NewTree: %v", err)
	}
	store.put(tr)
	return object.BindReader(tr, store).(object.Tree)
}

func mustCommit(tb testing.TB, store *memObjectStore, tr object.Tree) object.Commit {
	tb.Helper()
	ident := object.Identity{
		Name:  "Author",
		Email: "author@example.test",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	c, err := object.NewCommit(context.Background(), store.Format(), object.CommitSpec{
		Tree:      tr,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("test commit\n"),
	})
	if err != nil {
		tb.Fatalf("NewCommit: %v", err)
	}
	store.put(c)
	return object.BindReader(c, store).(object.Commit)
}

func mustHexID(tb testing.TB, format object.Format, ch byte) object.ID {
	tb.Helper()
	id, err := object.ParseID(format, strings.Repeat(string(ch), format.HexSize()))
	if err != nil {
		tb.Fatalf("ParseID: %v", err)
	}
	return id
}

func mustIndex(tb testing.TB, format object.Format, entries ...index.Entry) *index.Index {
	tb.Helper()
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b index.Entry) int {
		return index.CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
	})
	idx, err := index.NewFromOrderedEntriesWithOptions(format, sorted, index.OrderedOptions{
		Version:         3,
		AllowSparseDirs: true,
	})
	if err != nil {
		tb.Fatalf("NewFromOrderedEntriesWithOptions: %v", err)
	}
	return idx
}

func mustWorkspace(tb testing.TB, format object.Format, base object.Tree, objs object.Reader) *worktree.TreeWorkspace {
	tb.Helper()
	ws, err := worktree.NewTreeWorkspace(format, base, objs)
	if err != nil {
		tb.Fatalf("NewTreeWorkspace: %v", err)
	}
	return ws
}

// repeatZeroReadCloser streams remaining zero bytes up to a fixed total without
// pre-allocating a large backing slice.
type repeatZeroReadCloser struct {
	remaining int64
	readErr   error
	closeErr  error
}

func (r *repeatZeroReadCloser) Read(p []byte) (int, error) {
	if r.readErr != nil {
		return 0, r.readErr
	}
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > r.remaining {
		n = int(r.remaining)
	}
	clear(p[:n])
	r.remaining -= int64(n)
	return n, nil
}

func (r *repeatZeroReadCloser) Close() error {
	return r.closeErr
}

// hookWorkspace wraps a worktree.Workspace to inject controlled Lstat/Open
// behaviors (such as KindOther entries, concurrent replacement between Lstat
// and Open, or oversized streams) in unit tests.
type hookWorkspace struct {
	worktree.Workspace
	lstatHook func(ctx context.Context, path string) (worktree.WorkspaceEntry, error, bool)
	openHook  func(ctx context.Context, path string) (io.ReadCloser, error, bool)
}

func (w *hookWorkspace) Lstat(ctx context.Context, path string) (worktree.WorkspaceEntry, error) {
	if w.lstatHook != nil {
		if ent, err, handled := w.lstatHook(ctx, path); handled {
			return ent, err
		}
	}
	return w.Workspace.Lstat(ctx, path)
}

func (w *hookWorkspace) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	if w.openHook != nil {
		if rc, err, handled := w.openHook(ctx, path); handled {
			return rc, err
		}
	}
	return w.Workspace.Open(ctx, path)
}

type customKindSource struct {
	kind attr.SourceKind
	name string
}

func (s customKindSource) Kind() attr.SourceKind { return s.kind }
func (s customKindSource) Name() string          { return s.name }
func (s customKindSource) ReadSource(context.Context) (attr.SourceData, error) {
	return attr.SourceData{Present: true, Data: []byte("* text\n")}, nil
}

type dynamicAttrSource struct {
	mu    sync.RWMutex
	kind  attr.SourceKind
	name  string
	data  attr.SourceData
	reads int
}

func (s *dynamicAttrSource) Kind() attr.SourceKind {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.kind
}

func (s *dynamicAttrSource) Name() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.name
}

func (s *dynamicAttrSource) ReadSource(context.Context) (attr.SourceData, error) {
	s.mu.Lock()
	s.reads++
	d := s.data
	s.mu.Unlock()
	return d, nil
}

func (s *dynamicAttrSource) ReadCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.reads
}

func (s *dynamicAttrSource) Update(kind attr.SourceKind, name string, data attr.SourceData) {
	s.mu.Lock()
	s.kind = kind
	s.name = name
	s.data = data
	s.mu.Unlock()
}
