package submodule_test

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

type memObjectStore struct {
	mu      sync.RWMutex
	format  object.Format
	objs    map[object.ID]memObjRecord
	errByID map[object.ID]error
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

func (s *memObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	inj := s.errByID[id]
	rec, ok := s.objs[id]
	s.mu.RUnlock()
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
	b, err := object.NewBlob(context.Background(), store.Format(), object.NewStringContent(content))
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

func mustWriteWSFile(tb testing.TB, ws worktree.Workspace, relPath, content string) {
	tb.Helper()
	err := ws.WriteFile(context.Background(), relPath, strings.NewReader(content), worktree.WriteOptions{
		CreateParents: true,
	})
	if err != nil {
		tb.Fatalf("WriteFile(%s): %v", relPath, err)
	}
}

func mustMkdirWS(tb testing.TB, ws worktree.Workspace, relPath string) {
	tb.Helper()
	if err := ws.MkdirAll(context.Background(), relPath); err != nil {
		tb.Fatalf("MkdirAll(%s): %v", relPath, err)
	}
}

func mustSymlinkWS(tb testing.TB, ws worktree.Workspace, relPath, target string) {
	tb.Helper()
	if slash := strings.LastIndexByte(relPath, '/'); slash > 0 {
		mustMkdirWS(tb, ws, relPath[:slash])
	}
	if err := ws.PutSymlink(context.Background(), relPath, target, true); err != nil {
		tb.Fatalf("PutSymlink(%s -> %s): %v", relPath, target, err)
	}
}

type spyWorkspace struct {
	base       worktree.Workspace
	mu         sync.Mutex
	lstatPaths []string
	openPaths  []string
	lstatHook  func(ctx context.Context, path string) (worktree.WorkspaceEntry, bool, error)
	openHook   func(ctx context.Context, path string) (io.ReadCloser, bool, error)
}

var _ worktree.Workspace = (*spyWorkspace)(nil)

func newSpyWorkspace(base worktree.Workspace) *spyWorkspace {
	return &spyWorkspace{base: base}
}

func (w *spyWorkspace) lstatedPaths() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.lstatPaths)
}

func (w *spyWorkspace) Properties() worktree.WorkspaceProperties {
	return w.base.Properties()
}

func (w *spyWorkspace) Lstat(ctx context.Context, relPath string) (worktree.WorkspaceEntry, error) {
	w.mu.Lock()
	w.lstatPaths = append(w.lstatPaths, relPath)
	hook := w.lstatHook
	w.mu.Unlock()
	if hook != nil {
		if ent, handled, err := hook(ctx, relPath); handled {
			return ent, err
		}
	}
	return w.base.Lstat(ctx, relPath)
}

func (w *spyWorkspace) Open(ctx context.Context, relPath string) (io.ReadCloser, error) {
	w.mu.Lock()
	w.openPaths = append(w.openPaths, relPath)
	hook := w.openHook
	w.mu.Unlock()
	if hook != nil {
		if rc, handled, err := hook(ctx, relPath); handled {
			return rc, err
		}
	}
	return w.base.Open(ctx, relPath)
}

func (w *spyWorkspace) ReadFile(ctx context.Context, relPath string) ([]byte, error) {
	return w.base.ReadFile(ctx, relPath)
}

func (w *spyWorkspace) Readlink(ctx context.Context, relPath string) (string, error) {
	return w.base.Readlink(ctx, relPath)
}

func (w *spyWorkspace) ReadDir(ctx context.Context, relPath string) ([]worktree.WorkspaceEntry, error) {
	return w.base.ReadDir(ctx, relPath)
}

func (w *spyWorkspace) WriteFile(ctx context.Context, relPath string, r io.Reader, opts worktree.WriteOptions) error {
	return w.base.WriteFile(ctx, relPath, r, opts)
}

func (w *spyWorkspace) PutSymlink(ctx context.Context, relPath, target string, replace bool) error {
	return w.base.PutSymlink(ctx, relPath, target, replace)
}

func (w *spyWorkspace) MkdirAll(ctx context.Context, relPath string) error {
	return w.base.MkdirAll(ctx, relPath)
}

func (w *spyWorkspace) Remove(ctx context.Context, relPath string) error {
	return w.base.Remove(ctx, relPath)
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

func assertPanics(tb testing.TB, fn func()) {
	tb.Helper()
	defer func() {
		if recover() == nil {
			tb.Fatal("expected panic, got none")
		}
	}()
	fn()
}
