package static_test

import (
	"bytes"
	"context"
	"github.com/greatliontech/git-go/lib/opt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/loose"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/static"
)

type memPathReader struct {
	mu    sync.Mutex
	files map[string][]byte
	errs  map[string]error
	reads []string
}

func newMemPathReader() *memPathReader {
	return &memPathReader{
		files: make(map[string][]byte),
		errs:  make(map[string]error),
	}
}

func (m *memPathReader) put(path string, data []byte) {
	m.mu.Lock()
	m.files[path] = bytes.Clone(data)
	delete(m.errs, path)
	m.mu.Unlock()
}

func (m *memPathReader) setErr(path string, err error) {
	m.mu.Lock()
	m.errs[path] = err
	delete(m.files, path)
	m.mu.Unlock()
}

func (m *memPathReader) readLog() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.reads)
}

func (m *memPathReader) ReadPath(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads = append(m.reads, path)
	if err, ok := m.errs[path]; ok {
		return nil, err
	}
	if data, ok := m.files[path]; ok {
		return bytes.Clone(data), nil
	}
	return nil, &static.NoEntryError{Path: path}
}

type fakeObjectStore struct {
	mu     sync.RWMutex
	format object.Format
	objs   map[object.ID]object.Object
	errs   map[object.ID]error
}

func newFakeObjectStore(format object.Format, initial ...object.Object) *fakeObjectStore {
	s := &fakeObjectStore{
		format: format,
		objs:   make(map[object.ID]object.Object, len(initial)),
		errs:   make(map[object.ID]error),
	}
	for _, o := range initial {
		s.objs[o.ID()] = object.BindReader(o, s)
	}
	return s
}

func (s *fakeObjectStore) Format() object.Format { return s.format }

func (s *fakeObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err, ok := s.errs[id]; ok {
		return false, err
	}
	_, ok := s.objs[id]
	return ok, nil
}

func (s *fakeObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err, ok := s.errs[id]; ok {
		return nil, err
	}
	obj, ok := s.objs[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, s), nil
}

func (s *fakeObjectStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, 0, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var matches []object.ID
	for id := range s.objs {
		if object.MatchesPrefix(id, norm) {
			matches = append(matches, id)
		}
	}
	object.SortIDs(matches)
	switch len(matches) {
	case 0:
		return object.ID{}, &object.MissingObjectError{}
	case 1:
		return matches[0], nil
	default:
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
	}
}

func (s *fakeObjectStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	ids := make([]object.ID, 0, len(s.objs))
	for id := range s.objs {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	object.SortIDs(ids)
	for _, id := range ids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *fakeObjectStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range objs {
		s.objs[o.ID()] = object.BindReader(o, s)
	}
	return nil
}

type fakeRefStore struct {
	format object.Format
	refs   map[string]reference.Ref
	val    reference.Validator
}

func newFakeRefStore(format object.Format) *fakeRefStore {
	return &fakeRefStore{
		format: format,
		refs:   make(map[string]reference.Ref),
	}
}

func (s *fakeRefStore) Format() object.Format          { return s.format }
func (s *fakeRefStore) Validator() reference.Validator { return s.val }

func (s *fakeRefStore) WithValidator(v reference.Validator) reference.Store {
	cp := *s
	cp.val = v
	return &cp
}

func (s *fakeRefStore) putDirect(name string, id object.ID) {
	n := reference.MustNewName(name)
	s.refs[name] = reference.Ref{
		Name:      name,
		ValidName: n,
		Value:     reference.MustDirect(id),
	}
}

func (s *fakeRefStore) putSymbolic(name, target string) {
	n := reference.MustNewName(name)
	s.refs[name] = reference.Ref{
		Name:      name,
		ValidName: n,
		Value:     reference.MustSymbolic(reference.MustNewName(target)),
	}
}

func (s *fakeRefStore) putBroken(name, detail string) {
	s.refs[name] = reference.Ref{
		Name:         name,
		Broken:       true,
		BrokenDetail: detail,
	}
}

func (s *fakeRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	r, ok := s.refs[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	if r.Broken {
		return reference.Value{}, &reference.CorruptError{Location: r.Name, Detail: r.BrokenDetail}
	}
	return r.Value, nil
}

func (s *fakeRefStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	keys := make([]string, 0, len(s.refs))
	for k := range s.refs {
		if strings.HasPrefix(k, prefix) {
			if s.val != nil && !reference.IncludeInScan(s.val, k) {
				continue
			}
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := fn(s.refs[k]); err != nil {
			return err
		}
	}
	return nil
}

func (s *fakeRefStore) Update(context.Context, reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, &reference.CapabilityUnavailableError{Capability: "Update"}
}

type stubPolicyRefusalError struct {
	msg string
}

func (e *stubPolicyRefusalError) Error() string            { return e.msg }
func (e *stubPolicyRefusalError) IsURLPolicyRefusal() bool { return e != nil }

func testIdent() object.Identity {
	return object.Identity{
		Name:  "Static Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
}

func mustTestBlob(tb testing.TB, format object.Format, data string) object.Blob {
	tb.Helper()
	b, err := object.NewBlob(context.Background(), format, object.NewStringContent(data))
	if err != nil {
		tb.Fatalf("NewBlob: %v", err)
	}
	return b
}

func mustTestTree(tb testing.TB, format object.Format, name string, target object.Object) object.Tree {
	tb.Helper()
	ent, err := object.NewEntry(name, object.ModeRegular, target)
	if err != nil {
		tb.Fatalf("NewEntry: %v", err)
	}
	tr, err := object.NewTree(context.Background(), format, []object.Entry{ent})
	if err != nil {
		tb.Fatalf("NewTree: %v", err)
	}
	return tr
}

func mustTestCommit(tb testing.TB, format object.Format, tree object.Tree, msg string, parents ...object.Commit) object.Commit {
	tb.Helper()
	id := testIdent()
	c, err := object.NewCommit(context.Background(), format, object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    id,
		Committer: id,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		tb.Fatalf("NewCommit: %v", err)
	}
	return c
}

func mustTestTag(tb testing.TB, format object.Format, target object.Object, tagName, msg string) object.Tag {
	tb.Helper()
	id := testIdent()
	tag, err := object.NewTag(context.Background(), format, object.TagSpec{
		Target:  target,
		Name:    tagName,
		Tagger:  opt.Of(id),
		Message: object.NewStringContent(msg),
	})
	if err != nil {
		tb.Fatalf("NewTag: %v", err)
	}
	return tag
}

func mustEncodeLooseObject(tb testing.TB, obj object.Object) (string, []byte) {
	tb.Helper()
	payload, err := object.ReadAll(context.Background(), obj)
	if err != nil {
		tb.Fatalf("ReadAll: %v", err)
	}
	rawLoose, err := loose.EncodeBytes(obj.Kind(), payload)
	if err != nil {
		tb.Fatalf("loose.EncodeBytes: %v", err)
	}
	rel, err := loose.RelativePath(obj.ID())
	if err != nil {
		tb.Fatalf("loose.RelativePath: %v", err)
	}
	return "objects/" + rel, rawLoose
}

func mustBuildPackAndIdx(tb testing.TB, format object.Format, objs ...object.Object) (packName string, packBytes, idxBytes []byte) {
	tb.Helper()
	store := newFakeObjectStore(format, objs...)
	ids := make([]object.ID, len(objs))
	for i, o := range objs {
		ids[i] = o.ID()
	}
	wr, err := pack.Write(context.Background(), store, ids, pack.DefaultWriteOptions())
	if err != nil {
		tb.Fatalf("pack.Write: %v", err)
	}
	idxEntries := make([]pack.IndexEntry, len(wr.Entries))
	for i, we := range wr.Entries {
		idxEntries[i] = pack.IndexEntry{
			ID:       we.ID,
			Offset:   we.Offset,
			CRC32:    we.CRC32,
			HasCRC32: true,
		}
	}
	idxRaw, err := pack.EncodeIndexV2(format, idxEntries, wr.PackChecksum)
	if err != nil {
		tb.Fatalf("pack.EncodeIndexV2: %v", err)
	}
	return "pack-" + wr.PackChecksum.String() + ".pack", wr.PackBytes, idxRaw
}
