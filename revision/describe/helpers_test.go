package describe_test

import (
	"context"
	"github.com/greatliontech/git-go/lib/opt"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision/describe"
)

type memObjectStore struct {
	mu       sync.RWMutex
	format   object.Format
	objects  map[object.ID]object.Object
	promised map[object.ID]string
	failures map[object.ID]error
}

func newMemObjectStore(format object.Format) *memObjectStore {
	return &memObjectStore{
		format:   format,
		objects:  make(map[object.ID]object.Object),
		promised: make(map[object.ID]string),
		failures: make(map[object.ID]error),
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
	s.mu.RLock()
	errInjected, hasErr := s.failures[id]
	remote, isProm := s.promised[id]
	obj, ok := s.objects[id]
	s.mu.RUnlock()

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

func (s *memObjectStore) ResolvePrefix(ctx context.Context, prefix string) (object.ID, error) {
	if ctx == nil {
		panic("nil context")
	}
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	norm := strings.ToLower(prefix)
	if len(norm) < 4 || len(norm) > s.format.HexSize() {
		return object.ID{}, &object.InvalidPrefixError{Format: s.format, Prefix: prefix}
	}
	for i := 0; i < len(norm); i++ {
		ch := norm[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return object.ID{}, &object.InvalidPrefixError{Format: s.format, Prefix: prefix}
		}
	}

	s.mu.RLock()
	var matches []object.ID
	for id := range s.objects {
		if strings.HasPrefix(id.String(), norm) {
			matches = append(matches, id)
		}
	}
	s.mu.RUnlock()

	if len(matches) == 0 {
		return object.ID{}, &object.MissingObjectError{}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	object.SortIDs(matches)
	return object.ID{}, &object.AmbiguousPrefixError{
		Prefix:     norm,
		Candidates: matches,
	}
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

func (s *memObjectStore) count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.objects)
}

func (s *memObjectStore) commit(t testing.TB, id object.ID) object.Commit {
	t.Helper()
	obj, err := s.Object(context.Background(), id)
	if err != nil {
		t.Fatalf("store.Object(%s): %v", id, err)
	}
	return obj.(object.Commit)
}

func (s *memObjectStore) blob(t testing.TB, id object.ID) object.Blob {
	t.Helper()
	obj, err := s.Object(context.Background(), id)
	if err != nil {
		t.Fatalf("store.Object(%s): %v", id, err)
	}
	return obj.(object.Blob)
}

type memRefView struct {
	mu        sync.RWMutex
	format    object.Format
	refs      map[string]reference.Ref
	lookupErr map[string]error
	scanErr   error
}

func newMemRefView(format object.Format) *memRefView {
	return &memRefView{
		format:    format,
		refs:      make(map[string]reference.Ref),
		lookupErr: make(map[string]error),
	}
}

func (v *memRefView) Format() object.Format { return v.format }

func (v *memRefView) setDirect(name string, id object.ID) {
	v.mu.Lock()
	defer v.mu.Unlock()
	vn := reference.MustNewName(name)
	v.refs[name] = reference.Ref{
		Name:      name,
		ValidName: vn,
		Value:     reference.MustDirect(id),
	}
}

func (v *memRefView) setSymbolic(name, target string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	vn := reference.MustNewName(name)
	vt := reference.MustNewName(target)
	v.refs[name] = reference.Ref{
		Name:      name,
		ValidName: vn,
		Value:     reference.MustSymbolic(vt),
	}
}

func (v *memRefView) setBroken(name, detail string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.refs[name] = reference.Ref{
		Name:         name,
		Broken:       true,
		BrokenDetail: detail,
	}
}

func (v *memRefView) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("nil context")
	}
	if _, err := reference.NewName(name.String()); err != nil {
		return reference.Value{}, err
	}
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	if err, ok := v.lookupErr[name.String()]; ok {
		return reference.Value{}, err
	}
	r, ok := v.refs[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	if r.Broken || r.Value.IsZero() {
		return reference.Value{}, &reference.CorruptError{
			Location: name.String(),
			Detail:   r.BrokenDetail,
		}
	}
	return r.Value, nil
}

func (v *memRefView) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	v.mu.RLock()
	if v.scanErr != nil {
		err := v.scanErr
		v.mu.RUnlock()
		return err
	}
	names := make([]string, 0, len(v.refs))
	for k := range v.refs {
		if strings.HasPrefix(k, prefix) {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	items := make([]reference.Ref, len(names))
	for i, k := range names {
		items[i] = v.refs[k]
	}
	v.mu.RUnlock()

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(item); err != nil {
			return err
		}
	}
	return nil
}

func testIdent(name string, sec int64) object.Identity {
	return object.Identity{
		Name:  name,
		Email: strings.ToLower(strings.ReplaceAll(name, " ", ".")) + "@example.test",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 0},
	}
}

func mustHexID(t testing.TB, format object.Format, seed byte) object.ID {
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

func makeBlob(t testing.TB, store *memObjectStore, content string) object.Blob {
	t.Helper()
	b, err := object.NewBlob(context.Background(), store.format, object.NewStringContent(content))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	store.put(b)
	return object.BindReader(b, store).(object.Blob)
}

func buildTreeFromFiles(t testing.TB, store *memObjectStore, files map[string]string) object.Tree {
	t.Helper()
	ctx := context.Background()
	empty, err := object.NewTree(ctx, store.format, nil)
	if err != nil {
		t.Fatalf("NewTree(empty): %v", err)
	}
	store.put(empty)
	if len(files) == 0 {
		return object.BindReader(empty, store).(object.Tree)
	}

	type dirNode struct {
		subdirs map[string]*dirNode
		blobs   map[string]object.Blob
	}
	root := &dirNode{
		subdirs: make(map[string]*dirNode),
		blobs:   make(map[string]object.Blob),
	}
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, relPath := range keys {
		b := makeBlob(t, store, files[relPath])
		parts := strings.Split(relPath, "/")
		cur := root
		for _, dirName := range parts[:len(parts)-1] {
			sub, ok := cur.subdirs[dirName]
			if !ok {
				sub = &dirNode{
					subdirs: make(map[string]*dirNode),
					blobs:   make(map[string]object.Blob),
				}
				cur.subdirs[dirName] = sub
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
		store.put(tr)
		return tr
	}

	built := buildDir(root)
	return object.BindReader(built, store).(object.Tree)
}

func makeCommit(
	t testing.TB,
	store *memObjectStore,
	sec int64,
	msg string,
	files map[string]string,
	parents ...object.Commit,
) object.Commit {
	t.Helper()
	ctx := context.Background()
	tr := buildTreeFromFiles(t, store, files)
	ident := testIdent("Committer", sec)
	c, err := object.NewCommit(ctx, store.format, object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg + "\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit(%q): %v", msg, err)
	}
	store.put(c)
	return object.BindReader(c, store).(object.Commit)
}

func makeAnnotatedTag(
	t testing.TB,
	store *memObjectStore,
	embeddedName string,
	target object.Object,
	taggerSec *int64,
	msg string,
) object.Tag {
	t.Helper()
	var tagger opt.Val[object.Identity]
	if taggerSec != nil {
		tagger = opt.Of(testIdent("Tagger", *taggerSec))
	}
	tg, err := object.NewTag(context.Background(), store.format, object.TagSpec{
		Target:  target,
		Name:    embeddedName,
		Tagger:  tagger,
		Message: object.NewStringContent(msg + "\n"),
	})
	if err != nil {
		t.Fatalf("NewTag(%q): %v", embeddedName, err)
	}
	store.put(tg)
	return object.BindReader(tg, store).(object.Tag)
}

func makeDirectRef(name string, id object.ID) reference.Ref {
	vn := reference.MustNewName(name)
	return reference.Ref{
		Name:      name,
		ValidName: vn,
		Value:     reference.MustDirect(id),
	}
}

func makeSymbolicRef(name, target string) reference.Ref {
	vn := reference.MustNewName(name)
	vt := reference.MustNewName(target)
	return reference.Ref{
		Name:      name,
		ValidName: vn,
		Value:     reference.MustSymbolic(vt),
	}
}

func mustPanicNilContext(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("%s: expected panic on nil context", label)
		}
	}()
	fn()
}

func mustCompilePatterns(t testing.TB, patterns ...string) []pattern.Matcher {
	t.Helper()
	m, err := describe.CompilePatterns(wildmatch.Compiler(), patterns...)
	if err != nil {
		t.Fatalf("CompilePatterns(%v): %v", patterns, err)
	}
	return m
}
