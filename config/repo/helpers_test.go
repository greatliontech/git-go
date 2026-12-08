package repo_test

import (
	"context"
	"fmt"
	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type testObjStore struct {
	mu     sync.RWMutex
	format object.Format
	objs   map[object.ID]object.Object
}

func newTestObjStore(format object.Format) *testObjStore {
	return &testObjStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *testObjStore) Format() object.Format { return s.format }

func (s *testObjStore) Has(_ context.Context, id object.ID) (bool, error) {
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *testObjStore) Object(_ context.Context, id object.ID) (object.Object, error) {
	s.mu.RLock()
	obj, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func (s *testObjStore) Persist(ctx context.Context, objs ...object.Object) error {
	batch, err := object.CollectPersistBatch(ctx, s.format, s, nil, objs...)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range batch {
		lazy, lErr := object.NewLazyObject(b.Object.ID(), b.Kind, object.NewBytesContent(b.Data), s)
		if lErr != nil {
			return lErr
		}
		s.objs[b.Object.ID()] = lazy
	}
	return nil
}

func (s *testObjStore) ResolvePrefix(_ context.Context, hexPrefix string) (object.ID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var match object.ID
	var count int
	for id := range s.objs {
		if strings.HasPrefix(id.String(), hexPrefix) {
			match = id
			count++
		}
	}
	if count == 0 {
		return object.ID{}, &object.MissingObjectError{}
	}
	if count > 1 {
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix}
	}
	return match, nil
}

func (s *testObjStore) Each(_ context.Context, fn func(object.ID) error) error {
	s.mu.RLock()
	ids := make([]object.ID, 0, len(s.objs))
	for id := range s.objs {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	slices.SortFunc(ids, func(a, b object.ID) int { return strings.Compare(a.String(), b.String()) })
	for _, id := range ids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

type testRefStore struct {
	format object.Format
	refs   map[reference.Name]reference.Value
}

func (s *testRefStore) Format() object.Format { return s.format }

func (s *testRefStore) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	v, ok := s.refs[name]
	if !ok {
		return reference.Value{}, reference.ErrNotExist
	}
	return v, nil
}

func (s *testRefStore) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	names := make([]reference.Name, 0, len(s.refs))
	for n := range s.refs {
		if strings.HasPrefix(n.String(), prefix) {
			names = append(names, n)
		}
	}
	slices.SortFunc(names, func(a, b reference.Name) int { return strings.Compare(a.String(), b.String()) })
	for _, n := range names {
		if err := fn(reference.Ref{Name: n.String(), ValidName: n, Value: s.refs[n]}); err != nil {
			return err
		}
	}
	return nil
}

func (s *testRefStore) Update(context.Context, reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, nil
}

func mustParseLocalConfigView(t *testing.T, raw string) *config.View {
	t.Helper()
	src, err := config.Parse([]byte(raw), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  ".git/config",
	})
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	v, err := config.NewView(src)
	if err != nil {
		t.Fatalf("config.NewView: %v", err)
	}
	return &v
}

func assertPanics(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("expected panic for %s", label)
		}
	}()
	fn()
}

func buildTestCommit(
	t *testing.T,
	ctx context.Context,
	store *testObjStore,
	files map[string]string,
	parents []object.Commit,
	msg string,
) object.Commit {
	t.Helper()
	var entries []object.Entry
	for name, content := range files {
		b, err := object.NewBlob(ctx, store.Format(), object.NewStringContent(content))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Persist(ctx, b); err != nil {
			t.Fatal(err)
		}
		e, err := object.NewEntry(name, object.ModeRegular, b)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, e)
	}
	tr, err := object.NewTree(ctx, store.Format(), entries)
	if err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{
		Name:  "Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	cm, err := object.NewCommit(ctx, store.Format(), object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, cm); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(cm, store).(object.Commit)
}

type fatalfTB interface {
	Helper()
	Fatalf(format string, args ...any)
}

func mustParseConfigView(tb fatalfTB, scope config.Scope, raw string) *config.View {
	tb.Helper()
	src, err := config.Parse([]byte(raw), config.Origin{
		Scope: scope,
		Kind:  config.OriginKindFile,
		Name:  "test.cfg",
	})
	if err != nil {
		tb.Fatalf("Parse(%q): %v", raw, err)
	}
	v, err := config.NewView(src)
	if err != nil {
		tb.Fatalf("NewView: %v", err)
	}
	return &v
}

func writeConfigFile(t *testing.T, dir, relPath, content string) string {
	t.Helper()
	full := filepath.Join(dir, relPath)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", full, err)
	}
	return full
}

func realTempDir(t testing.TB) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	return real
}

func makeConfigView(t testing.TB, entries ...config.Entry) *config.View {
	t.Helper()
	v := config.NewViewWithSkips(entries, nil)
	return &v
}

type fatalHelper interface {
	Helper()
	Fatalf(string, ...any)
}

func mustParseINIView(tb fatalHelper, scope config.Scope, name, raw string) *config.View {
	tb.Helper()
	src, err := config.Parse([]byte(raw), config.Origin{
		Scope: scope,
		Kind:  config.OriginKindFile,
		Name:  name,
	})
	if err != nil {
		tb.Fatalf("config.Parse(%s): %v", name, err)
	}
	v, err := config.NewView(src)
	if err != nil {
		tb.Fatalf("config.NewView(%s): %v", name, err)
	}
	return &v
}

func mustMultiScopeView(tb testing.TB, specs ...struct {
	scope config.Scope
	name  string
	raw   string
}) *config.View {
	tb.Helper()
	sources := make([]config.Source, len(specs))
	for i, sp := range specs {
		src, err := config.Parse([]byte(sp.raw), config.Origin{
			Scope: sp.scope,
			Kind:  config.OriginKindFile,
			Name:  sp.name,
		})
		if err != nil {
			tb.Fatalf("config.Parse(%s): %v", sp.name, err)
		}
		sources[i] = src
	}
	v, err := config.NewView(sources...)
	if err != nil {
		tb.Fatalf("config.NewView: %v", err)
	}
	return &v
}

func assertPanicsWithPrefix(tb testing.TB, wantPrefix string, fn func()) {
	tb.Helper()
	defer func() {
		r := recover()
		if r == nil {
			tb.Fatalf("expected panic with prefix %q, got none", wantPrefix)
		}
		msg := fmt.Sprint(r)
		if !strings.HasPrefix(msg, wantPrefix) {
			tb.Fatalf("panic = %q, want prefix %q", msg, wantPrefix)
		}
	}()
	fn()
}

type memObjectStore struct {
	mu     sync.RWMutex
	format object.Format
	objs   map[object.ID]object.Object
}

func newMemObjectStore(format object.Format) *memObjectStore {
	return &memObjectStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *memObjectStore) Format() object.Format {
	return s.format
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
	return obj, nil
}

type treeEntrySpec struct {
	Name   string
	Mode   object.Mode
	Object object.Object
}

func mustBlob(tb testing.TB, store *memObjectStore, content string) object.Blob {
	tb.Helper()
	b, err := object.NewBlob(context.Background(), store.Format(), object.NewStringContent(content))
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
		ent, err := object.NewEntry(sp.Name, sp.Mode, sp.Object)
		if err != nil {
			tb.Fatalf("NewEntry(%s): %v", sp.Name, err)
		}
		entries[i] = ent
	}
	tr, err := object.NewTree(context.Background(), store.Format(), entries)
	if err != nil {
		tb.Fatalf("NewTree: %v", err)
	}
	store.put(tr)
	return object.BindReader(tr, store).(object.Tree)
}

type absentIndexReader struct {
	format object.Format
}

func (r absentIndexReader) Format() object.Format {
	return r.format
}

func (r absentIndexReader) ReadIndex(ctx context.Context) (index.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return index.Snapshot{}, err
	}
	return index.Snapshot{Present: false}, nil
}

func mustIndexReader(tb testing.TB, format object.Format, entries ...index.Entry) index.Reader {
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
	return index.NewReader(idx)
}

func mustWorkspaceWithFiles(tb testing.TB, format object.Format, files map[string]string) *worktree.TreeWorkspace {
	tb.Helper()
	ws, err := worktree.NewTreeWorkspace(format, nil, nil)
	if err != nil {
		tb.Fatalf("NewTreeWorkspace: %v", err)
	}
	ctx := context.Background()
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		if idx := strings.LastIndexByte(p, '/'); idx > 0 {
			if err := ws.MkdirAll(ctx, p[:idx]); err != nil {
				tb.Fatalf("MkdirAll(%s): %v", p[:idx], err)
			}
		}
		if err := ws.WriteFile(ctx, p, strings.NewReader(files[p]), worktree.WriteOptions{}); err != nil {
			tb.Fatalf("WriteFile(%s): %v", p, err)
		}
	}
	return ws
}

type failingReader struct {
	prefix []byte
	sent   bool
	err    error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if !r.sent && len(r.prefix) > 0 {
		r.sent = true
		n := copy(p, r.prefix)
		return n, nil
	}
	if r.err != nil {
		return 0, r.err
	}
	return 0, io.ErrUnexpectedEOF
}
