package gitignore_test

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

// memObjectStore is a concurrency-safe in-memory object.Reader for Tier 3 tests
// without importing stores/*.
type memObjectStore struct {
	mu      sync.RWMutex
	format  object.Format
	objs    map[object.ID]memObjRecord
	errByID map[object.ID]error
	reads   int
}

type memObjRecord struct {
	kind object.Kind
	raw  []byte
}

func newMemObjectStore(format object.Format) *memObjectStore {
	return &memObjectStore{
		format:  format,
		objs:    make(map[object.ID]memObjRecord),
		errByID: make(map[object.ID]error),
	}
}

func (s *memObjectStore) Format() object.Format {
	return s.format
}

func (s *memObjectStore) put(tb testing.TB, objs ...object.Object) {
	tb.Helper()
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, obj := range objs {
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			tb.Fatalf("object.ReadAll(%s): %v", obj.ID(), err)
		}
		s.objs[obj.ID()] = memObjRecord{
			kind: obj.Kind(),
			raw:  bytes.Clone(raw),
		}
	}
}

func (s *memObjectStore) putRawOverride(id object.ID, kind object.Kind, raw []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[id] = memObjRecord{
		kind: kind,
		raw:  bytes.Clone(raw),
	}
}

func (s *memObjectStore) setErr(id object.ID, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errByID[id] = err
}

func (s *memObjectStore) readCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.reads
}

func (s *memObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.reads++
	inj := s.errByID[id]
	rec, ok := s.objs[id]
	s.mu.Unlock()
	if inj != nil {
		return nil, inj
	}
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.NewLazyObject(id, rec.kind, object.NewBytesContent(bytes.Clone(rec.raw)), s)
}

func mustBlob(tb testing.TB, store *memObjectStore, content string) object.Blob {
	tb.Helper()
	ctx := context.Background()
	b, err := object.NewBlob(ctx, store.Format(), object.NewStringContent(content))
	if err != nil {
		tb.Fatalf("NewBlob: %v", err)
	}
	store.put(tb, b)
	return b
}

type pathBlobSpec struct {
	path    string
	mode    object.Mode
	content string
}

func mustBuildTree(tb testing.TB, store *memObjectStore, specs ...pathBlobSpec) object.Tree {
	tb.Helper()
	ctx := context.Background()
	if len(specs) == 0 {
		empty, err := object.NewTree(ctx, store.Format(), nil)
		if err != nil {
			tb.Fatalf("NewTree(empty): %v", err)
		}
		store.put(tb, empty)
		return empty
	}
	entries := make([]object.PathEntry, 0, len(specs))
	for _, sp := range specs {
		mode := sp.mode
		if mode == 0 {
			mode = object.ModeRegular
		}
		b := mustBlob(tb, store, sp.content)
		entries = append(entries, object.MustNewPathEntry(sp.path, mode, b))
	}
	root, err := object.PutPaths(ctx, store.Format(), nil, entries...)
	if err != nil {
		tb.Fatalf("PutPaths: %v", err)
	}
	persistTreeRecursive(tb, ctx, store, root)
	return root
}

func persistTreeRecursive(tb testing.TB, ctx context.Context, store *memObjectStore, tree object.Tree) {
	tb.Helper()
	ents, err := tree.Entries(ctx)
	if err != nil {
		tb.Fatalf("tree.Entries: %v", err)
	}
	for _, ent := range ents {
		if obj, ok := ent.Object(); ok && obj != nil {
			if sub, isTree := obj.(object.Tree); isTree {
				persistTreeRecursive(tb, ctx, store, sub)
			} else {
				store.put(tb, obj)
			}
		}
	}
	store.put(tb, tree)
}

func mustNewTreeWorkspace(tb testing.TB, format object.Format) *worktree.TreeWorkspace {
	tb.Helper()
	ws, err := worktree.NewTreeWorkspace(format, nil, nil)
	if err != nil {
		tb.Fatalf("NewTreeWorkspace: %v", err)
	}
	return ws
}

func mustWriteWSFile(tb testing.TB, ws worktree.Workspace, path, content string) {
	tb.Helper()
	err := ws.WriteFile(context.Background(), path, strings.NewReader(content), worktree.WriteOptions{
		CreateParents: true,
	})
	if err != nil {
		tb.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func mustMkdirWS(tb testing.TB, ws worktree.Workspace, path string) {
	tb.Helper()
	if err := ws.MkdirAll(context.Background(), path); err != nil {
		tb.Fatalf("MkdirAll(%s): %v", path, err)
	}
}

func mustSymlinkWS(tb testing.TB, ws worktree.Workspace, path, target string) {
	tb.Helper()
	if slash := strings.LastIndexByte(path, '/'); slash > 0 {
		mustMkdirWS(tb, ws, path[:slash])
	}
	if err := ws.PutSymlink(context.Background(), path, target, true); err != nil {
		tb.Fatalf("PutSymlink(%s -> %s): %v", path, target, err)
	}
}

// spyWorkspace wraps a worktree.Workspace to record accessed paths, inject
// read/lstat/open/close errors, override entry kinds/sizes, and forbid writes.
type spyWorkspace struct {
	base       worktree.Workspace
	mu         sync.Mutex
	lstatPaths []string
	openPaths  []string
	writes     int
	lstatHook  func(ctx context.Context, path string) (worktree.WorkspaceEntry, bool, error)
	openHook   func(ctx context.Context, path string) (io.ReadCloser, bool, error)
}

var _ worktree.Workspace = (*spyWorkspace)(nil)

func newSpyWorkspace(base worktree.Workspace) *spyWorkspace {
	return &spyWorkspace{base: base}
}

func (w *spyWorkspace) openedPaths() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.openPaths)
}

func (w *spyWorkspace) lstatedPaths() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.lstatPaths)
}

func (w *spyWorkspace) writeCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writes
}

func (w *spyWorkspace) Properties() worktree.WorkspaceProperties {
	return w.base.Properties()
}

func (w *spyWorkspace) Lstat(ctx context.Context, path string) (worktree.WorkspaceEntry, error) {
	w.mu.Lock()
	w.lstatPaths = append(w.lstatPaths, path)
	hook := w.lstatHook
	w.mu.Unlock()
	if hook != nil {
		if ent, handled, err := hook(ctx, path); handled {
			return ent, err
		}
	}
	return w.base.Lstat(ctx, path)
}

func (w *spyWorkspace) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	w.mu.Lock()
	w.openPaths = append(w.openPaths, path)
	hook := w.openHook
	w.mu.Unlock()
	if hook != nil {
		if rc, handled, err := hook(ctx, path); handled {
			return rc, err
		}
	}
	return w.base.Open(ctx, path)
}

func (w *spyWorkspace) ReadFile(ctx context.Context, path string) ([]byte, error) {
	return w.base.ReadFile(ctx, path)
}

func (w *spyWorkspace) Readlink(ctx context.Context, path string) (string, error) {
	return w.base.Readlink(ctx, path)
}

func (w *spyWorkspace) ReadDir(ctx context.Context, path string) ([]worktree.WorkspaceEntry, error) {
	return w.base.ReadDir(ctx, path)
}

func (w *spyWorkspace) WriteFile(ctx context.Context, path string, r io.Reader, opts worktree.WriteOptions) error {
	w.mu.Lock()
	w.writes++
	w.mu.Unlock()
	return w.base.WriteFile(ctx, path, r, opts)
}

func (w *spyWorkspace) PutSymlink(ctx context.Context, path, target string, replace bool) error {
	w.mu.Lock()
	w.writes++
	w.mu.Unlock()
	return w.base.PutSymlink(ctx, path, target, replace)
}

func (w *spyWorkspace) MkdirAll(ctx context.Context, path string) error {
	w.mu.Lock()
	w.writes++
	w.mu.Unlock()
	return w.base.MkdirAll(ctx, path)
}

func (w *spyWorkspace) Remove(ctx context.Context, path string) error {
	w.mu.Lock()
	w.writes++
	w.mu.Unlock()
	return w.base.Remove(ctx, path)
}

type failingReadCloser struct {
	r        io.Reader
	readErr  error
	closeErr error
}

func (f *failingReadCloser) Read(p []byte) (int, error) {
	if f.readErr != nil {
		return 0, f.readErr
	}
	if f.r == nil {
		return 0, io.EOF
	}
	return f.r.Read(p)
}

func (f *failingReadCloser) Close() error {
	return f.closeErr
}

type errIndexReader struct {
	format object.Format
	err    error
}

func (r errIndexReader) Format() object.Format {
	return r.format
}

func (r errIndexReader) ReadIndex(ctx context.Context) (index.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return index.Snapshot{}, err
	}
	return index.Snapshot{}, r.err
}

func assertPanics(tb testing.TB, fn func()) {
	tb.Helper()
	defer func() {
		if recover() == nil {
			tb.Fatal("expected panic, got none")
		}
	}()
	fn()
}

type singleBlobReader struct {
	blob object.Blob
}

func (r singleBlobReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id == r.blob.ID() {
		return r.blob, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

// syntheticStreamReadCloser streams a synthetic payload of totalLen bytes
// without allocating 100 MiB, implementing neither Stat() nor io.ReadSeeker.
type syntheticStreamReadCloser struct {
	pos      int64
	totalLen int64
	fillByte byte
}

func (s *syntheticStreamReadCloser) Read(p []byte) (int, error) {
	if s.pos >= s.totalLen {
		return 0, io.EOF
	}
	n := len(p)
	if rem := s.totalLen - s.pos; int64(n) > rem {
		n = int(rem)
	}
	for i := range n {
		p[i] = s.fillByte
	}
	s.pos += int64(n)
	return n, nil
}

func (s *syntheticStreamReadCloser) Close() error { return nil }

type syntheticLargeBlob struct {
	id           object.ID
	declaredSize int64
	totalLen     int64
	fillByte     byte
	opened       *bool
}

func (b syntheticLargeBlob) Format() object.Format { return b.id.Format() }
func (b syntheticLargeBlob) Kind() object.Kind     { return object.KindBlob }
func (b syntheticLargeBlob) ID() object.ID         { return b.id }
func (b syntheticLargeBlob) Size(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if b.declaredSize > 0 {
		return uint64(b.declaredSize), nil
	}
	return uint64(b.totalLen), nil
}
func (b syntheticLargeBlob) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.opened != nil {
		*b.opened = true
	}
	return &syntheticStreamReadCloser{
		totalLen: b.totalLen,
		fillByte: b.fillByte,
	}, nil
}
