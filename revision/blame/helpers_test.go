package blame_test

import (
	"context"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/regex"
	regexstdlib "github.com/greatliontech/git-go/regex/stdlib"
)

type memObjectStore struct {
	mu       sync.RWMutex
	format   object.Format
	objects  map[object.ID]object.Object
	promised map[object.ID]string
	failures map[object.ID]error
	reads    map[object.ID]int
}

func newMemObjectStore(format object.Format) *memObjectStore {
	return &memObjectStore{
		format:   format,
		objects:  make(map[object.ID]object.Object),
		promised: make(map[object.ID]string),
		failures: make(map[object.ID]error),
		reads:    make(map[object.ID]int),
	}
}

func (s *memObjectStore) Format() object.Format { return s.format }

func (s *memObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err, ok := s.failures[id]; ok {
		return false, err
	}
	_, ok := s.objects[id]
	return ok, nil
}

func (s *memObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.reads[id]++
	errInjected, hasErr := s.failures[id]
	remote, isProm := s.promised[id]
	obj, ok := s.objects[id]
	s.mu.Unlock()

	if hasErr {
		return nil, errInjected
	}
	if isProm {
		return nil, &promisor.PromisedError{ID: id, Reason: remote}
	}
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, s), nil
}

func (s *memObjectStore) readCount(id object.ID) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.reads[id]
}

func (s *memObjectStore) snapshotIDs() []object.ID {
	s.mu.RLock()
	ids := make([]object.ID, 0, len(s.objects))
	for id := range s.objects {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	object.SortIDs(ids)
	return ids
}

func (s *memObjectStore) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return object.ID{}, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err, ok := s.failures[id]; ok {
		return object.ID{}, false, err
	}
	_, ok := s.promised[id]
	return object.ID{}, ok, nil
}

func (s *memObjectStore) put(objs ...object.Object) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range objs {
		s.objects[o.ID()] = o
	}
}

func (s *memObjectStore) markPromised(id object.ID, remote string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, id)
	s.promised[id] = remote
}

func (s *memObjectStore) injectFailure(id object.ID, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[id] = err
}

func mustHexID(tb testing.TB, format object.Format, fill byte) object.ID {
	tb.Helper()
	pair := fmt.Sprintf("%02x", fill)
	hex := strings.Repeat(pair, format.HexSize()/2)
	id, err := object.ParseID(format, hex)
	if err != nil {
		tb.Fatalf("ParseID(%q): %v", hex, err)
	}
	return id
}

func posixRegexCompiler() regex.Compiler {
	return regexstdlib.NewCompiler(regexstdlib.Options{AllowPOSIXDialects: true})
}

type fileSpec struct {
	mode    object.Mode
	content string
}

func regularFile(content string) fileSpec {
	return fileSpec{mode: object.ModeRegular, content: content}
}

func symlinkFile(target string) fileSpec {
	return fileSpec{mode: object.ModeSymlink, content: target}
}

func mustBuildTree(tb testing.TB, store *memObjectStore, files map[string]fileSpec, gitlinks map[string]object.ID) object.Tree {
	tb.Helper()
	ctx := context.Background()

	var edits []object.TreeEdit
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	for _, p := range paths {
		spec := files[p]
		mode := spec.mode
		if mode == 0 {
			mode = object.ModeRegular
		}
		blob, err := object.NewBlob(ctx, store.Format(), object.NewStringContent(spec.content))
		if err != nil {
			tb.Fatalf("NewBlob(%q): %v", p, err)
		}
		store.put(blob)
		edits = append(edits, object.MustNewTreeEdit(p, mode, blob))
	}

	linkPaths := make([]string, 0, len(gitlinks))
	for p := range gitlinks {
		linkPaths = append(linkPaths, p)
	}
	slices.Sort(linkPaths)
	for _, p := range linkPaths {
		glEdit, err := object.NewGitlinkTreeEdit(store.Format(), p, gitlinks[p])
		if err != nil {
			tb.Fatalf("NewGitlinkTreeEdit(%q): %v", p, err)
		}
		edits = append(edits, glEdit)
	}

	emptyRoot, err := object.NewTree(ctx, store.Format(), nil)
	if err != nil {
		tb.Fatalf("NewTree(empty): %v", err)
	}
	store.put(emptyRoot)
	if len(edits) == 0 {
		return object.BindReader(emptyRoot, store).(object.Tree)
	}

	built, err := object.ModifyTree(ctx, store.Format(), emptyRoot, edits...)
	if err != nil {
		tb.Fatalf("ModifyTree: %v", err)
	}
	persistTreeRecursive(tb, ctx, store, built)
	return object.BindReader(built, store).(object.Tree)
}

func persistTreeRecursive(tb testing.TB, ctx context.Context, store *memObjectStore, tr object.Tree) {
	tb.Helper()
	store.put(tr)
	entries, err := tr.Entries(ctx)
	if err != nil {
		tb.Fatalf("tree.Entries: %v", err)
	}
	for _, e := range entries {
		if e.Mode() != object.ModeDir {
			continue
		}
		obj, ok := e.Object()
		if !ok || obj == nil {
			continue
		}
		if sub, isTree := obj.(object.Tree); isTree {
			persistTreeRecursive(tb, ctx, store, sub)
		}
	}
}

func mustCommit(
	tb testing.TB,
	store *memObjectStore,
	tree object.Tree,
	parents []object.Commit,
	committerSec int64,
	msg string,
) object.Commit {
	tb.Helper()
	ctx := context.Background()
	ident := object.Identity{
		Name:  "Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: committerSec},
	}
	c, err := object.NewCommit(ctx, store.Format(), object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		tb.Fatalf("NewCommit(%q): %v", msg, err)
	}
	store.put(c)
	return object.BindReader(c, store).(object.Commit)
}

func mustAnnotatedTag(
	tb testing.TB,
	store *memObjectStore,
	name string,
	target object.Object,
	taggerSec int64,
) object.Tag {
	tb.Helper()
	ctx := context.Background()
	ident := object.Identity{
		Name:  "Tagger",
		Email: "tagger@example.com",
		When:  object.RecordedTime{Seconds: taggerSec},
	}
	tg, err := object.NewTag(ctx, store.Format(), object.TagSpec{
		Target:  target,
		Name:    name,
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("tag " + name + "\n"),
	})
	if err != nil {
		tb.Fatalf("NewTag(%q): %v", name, err)
	}
	store.put(tg)
	return object.BindReader(tg, store).(object.Tag)
}

// plainUnboundReader implements ONLY object.Reader (no Formatter or Checker)
// and returns wire-backed objects with a nil bound reader so tests verify that
// blame binds every loaded Commit and Tree to its effective reader.
type plainUnboundReader struct {
	raw map[object.ID]rawStoredObj
}

type rawStoredObj struct {
	kind  object.Kind
	bytes []byte
}

func newPlainUnboundReader(store *memObjectStore) *plainUnboundReader {
	ctx := context.Background()
	r := &plainUnboundReader{raw: make(map[object.ID]rawStoredObj)}
	store.mu.RLock()
	defer store.mu.RUnlock()
	for id, obj := range store.objects {
		b, err := object.ReadAll(ctx, obj)
		if err != nil {
			panic(err)
		}
		r.raw[id] = rawStoredObj{kind: obj.Kind(), bytes: b}
	}
	return r
}

func (r *plainUnboundReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rec, ok := r.raw[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.NewLazyObject(id, rec.kind, object.NewBytesContent(slices.Clone(rec.bytes)), nil)
}

func mustUnboundCommit(tb testing.TB, r *plainUnboundReader, id object.ID) object.Commit {
	tb.Helper()
	obj, err := r.Object(context.Background(), id)
	if err != nil {
		tb.Fatalf("unbound Object(%s): %v", id, err)
	}
	return obj.(object.Commit)
}

type stubBadTree struct {
	object.Tree
	fmt  object.Format
	id   object.ID
	kind object.Kind
}

func (s stubBadTree) Format() object.Format { return s.fmt }
func (s stubBadTree) ID() object.ID         { return s.id }
func (s stubBadTree) Kind() object.Kind     { return s.kind }
