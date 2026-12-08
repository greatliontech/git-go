package revparse_test

import (
	"context"
	"github.com/greatliontech/git-go/lib/opt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/syntax/revparse"
)

func testERECompiler() regex.Compiler {
	return stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
}

// memObjectStore is a pure in-memory object.Store for unit, property, and
// oracle tests without importing stores/*.
type memObjectStore struct {
	mu       sync.RWMutex
	format   object.Format
	objs     map[object.ID]object.Object
	errByID  map[object.ID]error
	readHits int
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

func (s *memObjectStore) reads() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.readHits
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

func (s *memObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.Lock()
	s.readHits++
	inj := s.errByID[id]
	_, ok := s.objs[id]
	s.mu.Unlock()
	if inj != nil {
		return false, inj
	}
	return ok, nil
}

func (s *memObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.readHits++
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

func (s *memObjectStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, 4, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	s.mu.Lock()
	s.readHits++
	var matched []object.ID
	for id := range s.objs {
		if object.MatchesPrefix(id, norm) {
			matched = append(matched, id)
		}
	}
	s.mu.Unlock()
	if len(matched) == 0 {
		return object.ID{}, &object.MissingObjectError{}
	}
	if len(matched) == 1 {
		return matched[0], nil
	}
	object.SortIDs(matched)
	return object.ID{}, &object.AmbiguousPrefixError{
		Prefix:     norm,
		Candidates: matched,
	}
}

func (s *memObjectStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.readHits++
	ids := make([]object.ID, 0, len(s.objs))
	for id := range s.objs {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	object.SortIDs(ids)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *memObjectStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.put(objs...)
	return nil
}

// readerOnlyObjects exposes only object.Reader (no PrefixResolver or Scanner).
type readerOnlyObjects struct {
	base *memObjectStore
}

func (r readerOnlyObjects) Format() object.Format {
	return r.base.Format()
}

func (r readerOnlyObjects) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.base.Object(ctx, id)
}

// scannerOnlyObjects exposes object.Reader + object.Scanner (without PrefixResolver).
type scannerOnlyObjects struct {
	base *memObjectStore
}

func (r scannerOnlyObjects) Format() object.Format {
	return r.base.Format()
}

func (r scannerOnlyObjects) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.base.Object(ctx, id)
}

func (r scannerOnlyObjects) Each(ctx context.Context, fn func(object.ID) error) error {
	return r.base.Each(ctx, fn)
}

// unionMemberObjects implements object.MemberReaderProvider over borrowed sources.
type unionMemberObjects struct {
	format  object.Format
	members []object.Reader
}

func (u unionMemberObjects) Format() object.Format {
	return u.format
}

func (u unionMemberObjects) MemberReaders() []object.Reader {
	return slices.Clone(u.members)
}

func (u unionMemberObjects) Object(ctx context.Context, id object.ID) (object.Object, error) {
	for _, m := range u.members {
		obj, err := m.Object(ctx, id)
		if err == nil {
			return object.BindReader(obj, u), nil
		}
	}
	return nil, &object.MissingObjectError{ID: id}
}

// anyUnwrapperObjects implements object.Reader and object.AnyUnwrapper without
// object.StoreUnwrapper, verifying AnyUnwrapper traversal for prefix discovery.
type anyUnwrapperObjects struct {
	format object.Format
	inner  object.Reader
}

func (a anyUnwrapperObjects) Format() object.Format {
	return a.format
}

func (a anyUnwrapperObjects) UnwrapDecorator() any {
	return a.inner
}

func (a anyUnwrapperObjects) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return a.inner.Object(ctx, id)
}

// decoratorPrefixObjects embeds object.ReaderDecorator over a minimal reader
// while supplying object.PrefixResolver directly on the decorator.
type decoratorPrefixObjects struct {
	object.ReaderDecorator
	index *memObjectStore
}

func (d decoratorPrefixObjects) Format() object.Format {
	return d.index.Format()
}

func (d decoratorPrefixObjects) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return d.Base.Object(ctx, id)
}

func (d decoratorPrefixObjects) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	return d.index.ResolvePrefix(ctx, hexPrefix)
}

// decoratorScannerObjects embeds object.ReaderDecorator over a minimal reader
// while supplying object.Scanner directly on the decorator.
type decoratorScannerObjects struct {
	object.ReaderDecorator
	index *memObjectStore
}

func (d decoratorScannerObjects) Format() object.Format {
	return d.index.Format()
}

func (d decoratorScannerObjects) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return d.Base.Object(ctx, id)
}

func (d decoratorScannerObjects) Each(ctx context.Context, fn func(object.ID) error) error {
	return d.index.Each(ctx, fn)
}

// selfInterceptingObjects embeds object.ReaderDecorator over a minimal reader,
// carries an uncomparable slice field, and returns duplicate self-entries
// (plus an optional object.PrefixResolver) from InterceptedCapabilities.
type selfInterceptingObjects struct {
	object.ReaderDecorator
	tags  []string
	index *memObjectStore
}

func (s selfInterceptingObjects) Format() object.Format {
	if s.index != nil {
		return s.index.Format()
	}
	return object.SHA1
}

func (s selfInterceptingObjects) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return s.Base.Object(ctx, id)
}

func (s selfInterceptingObjects) InterceptedCapabilities() []any {
	if s.index == nil {
		return []any{s, s}
	}
	return []any{s, s, s.index}
}

// onlyInterceptObjects implements object.Reader, object.Formatter, and
// object.CapabilityInterceptor without object.StoreUnwrapper.
type onlyInterceptObjects struct {
	format object.Format
	base   object.Reader
	caps   []any
}

func (o onlyInterceptObjects) Format() object.Format {
	return o.format
}

func (o onlyInterceptObjects) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return o.base.Object(ctx, id)
}

func (o onlyInterceptObjects) InterceptedCapabilities() []any {
	return o.caps
}

// memRefStore is an in-memory reference.Reader, reference.Scanner,
// reference.Formatter, and revparse.HistorySource.
type memRefStore struct {
	mu       sync.RWMutex
	format   object.Format
	refs     map[string]reference.Ref
	logs     map[string][]reflog.Entry // newest-first
	hasLog   map[string]bool
	errByRef map[string]error
	readHits int
}

var (
	_ reference.Store        = (*memRefStore)(nil)
	_ revparse.HistorySource = (*memRefStore)(nil)
)

func newMemRefStore(format object.Format) *memRefStore {
	return &memRefStore{
		format:   format,
		refs:     make(map[string]reference.Ref),
		logs:     make(map[string][]reflog.Entry),
		hasLog:   make(map[string]bool),
		errByRef: make(map[string]error),
	}
}

func (m *memRefStore) Format() object.Format {
	return m.format
}

func (m *memRefStore) reads() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.readHits
}

func (m *memRefStore) setDirect(raw string, id object.ID) {
	n := reference.MustNewName(raw)
	v := reference.MustDirect(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refs[raw] = reference.Ref{
		Name:      raw,
		ValidName: n,
		Value:     v,
	}
}

func (m *memRefStore) setSymbolic(raw, target string) {
	n := reference.MustNewName(raw)
	tn := reference.MustNewName(target)
	v := reference.MustSymbolic(tn)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refs[raw] = reference.Ref{
		Name:      raw,
		ValidName: n,
		Value:     v,
	}
}

func (m *memRefStore) setBroken(raw, detail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, _ := reference.NewName(raw)
	m.refs[raw] = reference.Ref{
		Name:         raw,
		ValidName:    n,
		Broken:       true,
		BrokenDetail: detail,
	}
}

func (m *memRefStore) setLookupErr(raw string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.errByRef[raw] = err
}

func (m *memRefStore) setHistoryNewestFirst(raw string, entries []reflog.Entry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hasLog[raw] = true
	m.logs[raw] = slices.Clone(entries)
}

func (m *memRefStore) clearHistory(raw string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.hasLog, raw)
	delete(m.logs, raw)
}

func (m *memRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	raw := name.String()
	m.mu.Lock()
	m.readHits++
	inj := m.errByRef[raw]
	r, ok := m.refs[raw]
	m.mu.Unlock()
	if inj != nil {
		return reference.Value{}, inj
	}
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	if r.Broken {
		return reference.Value{}, &reference.CorruptError{Location: raw, Detail: r.BrokenDetail}
	}
	return r.Value, nil
}

func (m *memRefStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	m.readHits++
	keys := make([]string, 0, len(m.refs))
	for k := range m.refs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	snap := make([]reference.Ref, len(keys))
	for i, k := range keys {
		snap[i] = m.refs[k]
	}
	m.mu.Unlock()

	for _, r := range snap {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(r); err != nil {
			return err
		}
	}
	return nil
}

func (m *memRefStore) Update(ctx context.Context, _ reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, ctx.Err()
}

func (m *memRefStore) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	names := make([]string, 0, len(m.logs))
	for k := range m.logs {
		names = append(names, k)
	}
	slices.Sort(names)
	out := make([]reference.Name, 0, len(names))
	for _, k := range names {
		if n, err := reference.NewName(k); err == nil {
			out = append(out, n)
		}
	}
	return out, nil
}

func (m *memRefStore) DeleteHistory(ctx context.Context, _ reflog.DeleteRequest) (reflog.Result, error) {
	return reflog.Result{}, ctx.Err()
}

func (m *memRefStore) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.Lock()
	m.readHits++
	inj := m.errByRef[name.String()]
	ok := m.hasLog[name.String()]
	m.mu.Unlock()
	if inj != nil {
		return false, inj
	}
	return ok, nil
}

func (m *memRefStore) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.readHits++
	inj := m.errByRef[name.String()]
	out := slices.Clone(m.logs[name.String()])
	m.mu.Unlock()
	if inj != nil {
		return nil, inj
	}
	return out, nil
}

// lookupOnlyRefs exposes only reference.Reader (without Scanner or HistorySource).
type lookupOnlyRefs struct {
	base *memRefStore
}

func (r lookupOnlyRefs) Format() object.Format {
	return r.base.Format()
}

func (r lookupOnlyRefs) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return r.base.Lookup(ctx, name)
}

func testIdent(name string, sec int64, tzMin int16) object.Identity {
	return object.Identity{
		Name:  name,
		Email: strings.ToLower(name) + "@example.test",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: tzMin},
	}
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

type testFataler interface {
	Fatalf(format string, args ...any)
}

type treeSpec struct {
	Name   string
	Mode   object.Mode
	Object object.Object
}

func mustTree(tb testFataler, store *memObjectStore, specs ...treeSpec) object.Tree {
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

func mustCommit(tb testFataler, store *memObjectStore, tr object.Tree, sec int64, msg string, parents ...object.Commit) object.Commit {
	id := testIdent("Author", sec, 0)
	c, err := object.NewCommit(context.Background(), store.Format(), object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    id,
		Committer: id,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		tb.Fatalf("NewCommit: %v", err)
	}
	store.put(c)
	return object.BindReader(c, store).(object.Commit)
}

func mustTag(tb testFataler, store *memObjectStore, target object.Object, tagName string, sec int64, msg string) object.Tag {
	id := testIdent("Tagger", sec, 0)
	tg, err := object.NewTag(context.Background(), store.Format(), object.TagSpec{
		Target:  target,
		Name:    tagName,
		Tagger:  opt.Of(id),
		Message: object.NewStringContent(msg),
	})
	if err != nil {
		tb.Fatalf("NewTag: %v", err)
	}
	store.put(tg)
	return object.BindReader(tg, store).(object.Tag)
}

func mustHexID(tb testFataler, format object.Format, hexByte byte) object.ID {
	id, err := object.ParseID(format, strings.Repeat(string(hexByte), format.HexSize()))
	if err != nil {
		tb.Fatalf("ParseID: %v", err)
	}
	return id
}

func mustIndexWithEntries(tb testing.TB, format object.Format, entries ...index.Entry) *index.Index {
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
