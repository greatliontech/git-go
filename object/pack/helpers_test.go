package pack_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
)

type memRandomAccessStorage struct {
	data []byte
}

func (m *memRandomAccessStorage) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if off >= int64(len(m.data)) {
		return 0, io.EOF
	}
	n := copy(p, m.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (m *memRandomAccessStorage) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	end := int(off) + len(p)
	if end > len(m.data) {
		grown := make([]byte, end)
		copy(grown, m.data)
		m.data = grown
	}
	return copy(m.data[off:end], p), nil
}

func (m *memRandomAccessStorage) Truncate(size int64) error {
	if size < 0 {
		return errors.New("negative size")
	}
	if int(size) <= len(m.data) {
		m.data = m.data[:size]
		return nil
	}
	grown := make([]byte, size)
	copy(grown, m.data)
	m.data = grown
	return nil
}

type stubPackStore struct {
	mu     sync.RWMutex
	format object.Format
	objs   map[object.ID]object.Object
}

func newStubPackStore(format object.Format) *stubPackStore {
	return &stubPackStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *stubPackStore) Format() object.Format { return s.format }

func checkTestCtx(ctx context.Context) error {
	if ctx == nil {
		panic("object/pack_test: nil Context")
	}
	return ctx.Err()
}

func (s *stubPackStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.ValidateLookupID(s.format, id); err != nil {
		return false, err
	}
	if err := checkTestCtx(ctx); err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.objs[id]
	return ok, nil
}

func (s *stubPackStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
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

func (s *stubPackStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if err := object.AdmitPrefix(ctx, s.format, hexPrefix); err != nil {
		return object.ID{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var matched []object.ID
	for id := range s.objs {
		if strings.HasPrefix(id.String(), hexPrefix) {
			matched = append(matched, id)
		}
	}
	if len(matched) == 0 {
		return object.ID{}, &object.MissingObjectError{}
	}
	if len(matched) > 1 {
		object.SortIDs(matched)
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matched}
	}
	return matched[0], nil
}

func (s *stubPackStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := checkTestCtx(ctx); err != nil {
		return err
	}
	s.mu.RLock()
	var ids []object.ID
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

func (s *stubPackStore) Persist(ctx context.Context, objs ...object.Object) error {
	return object.WalkUnpersisted(ctx, s, func(unpersisted object.Object) error {
		data, err := object.ReadAll(ctx, unpersisted)
		if err != nil {
			return err
		}
		leaf, err := object.NewLazyObject(unpersisted.ID(), unpersisted.Kind(), object.NewBytesContent(data), s)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.objs[unpersisted.ID()] = leaf
		s.mu.Unlock()
		return nil
	}, objs...)
}

func (s *stubPackStore) Delete(ctx context.Context, ids ...object.ID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		delete(s.objs, id)
	}
	return nil
}

type stubObjectValidator struct{}

func (stubObjectValidator) ValidateObject(ctx context.Context, obj object.Object) error {
	if obj.Kind() == object.KindBlob {
		return nil
	}
	_, err := object.Links(ctx, obj)
	return err
}

func buildSampleGraph(t *testing.T, format object.Format) (*stubPackStore, []object.ID) {
	t.Helper()
	ctx := context.Background()
	st := newStubPackStore(format)

	b1, err := object.NewBlob(ctx, format, object.NewBytesContent([]byte("alpha line 1\nalpha line 2\nshared block 0123456789abcdef\n")))
	if err != nil {
		t.Fatalf("NewBlob b1: %v", err)
	}
	b2, err := object.NewBlob(ctx, format, object.NewBytesContent([]byte("alpha line 1\nalpha line 2\nshared block 0123456789abcdef\nmodified tail\n")))
	if err != nil {
		t.Fatalf("NewBlob b2: %v", err)
	}
	b3, err := object.NewBlob(ctx, format, object.NewBytesContent([]byte("readme content\n")))
	if err != nil {
		t.Fatalf("NewBlob b3: %v", err)
	}

	eSubFile, err := object.NewEntry("file.txt", object.ModeRegular, b2)
	if err != nil {
		t.Fatalf("NewEntry file.txt: %v", err)
	}
	subTree, err := object.NewTree(ctx, format, []object.Entry{eSubFile})
	if err != nil {
		t.Fatalf("NewTree subTree: %v", err)
	}
	eReadme, _ := object.NewEntry("README.md", object.ModeRegular, b3)
	eATxt, _ := object.NewEntry("a.txt", object.ModeRegular, b1)
	eSub, _ := object.NewEntry("sub", object.ModeDir, subTree)
	rootTree, err := object.NewTree(ctx, format, []object.Entry{eReadme, eATxt, eSub})
	if err != nil {
		t.Fatalf("NewTree rootTree: %v", err)
	}

	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	commit, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      rootTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewBytesContent([]byte("initial commit\n")),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	tag, err := object.NewTag(ctx, format, object.TagSpec{
		Target:  commit,
		Name:    "v1.0.0",
		Tagger:  opt.Of(ident),
		Message: object.NewBytesContent([]byte("release v1.0.0\n")),
	})
	if err != nil {
		t.Fatalf("NewTag: %v", err)
	}

	if err := st.Persist(ctx, tag); err != nil {
		t.Fatalf("st.Persist: %v", err)
	}
	ids := []object.ID{
		b1.ID(),
		b2.ID(),
		b3.ID(),
		subTree.ID(),
		rootTree.ID(),
		commit.ID(),
		tag.ID(),
	}
	return st, ids
}

type cancellingValidator struct {
	cancel context.CancelFunc
}

func (v cancellingValidator) ValidateObject(_ context.Context, _ object.Object) error {
	v.cancel()
	return context.Canceled
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

type byteCountingReader struct {
	r     io.Reader
	count uint64
}

func (c *byteCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.count += uint64(n)
	}
	return n, err
}

type oversizedObjectReader struct {
	object.Reader
	targetID     object.ID
	reportedSize uint64
}

func (r *oversizedObjectReader) Format() object.Format {
	if f, ok := r.Reader.(object.Formatter); ok {
		return f.Format()
	}
	return object.SHA1
}

func (r *oversizedObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.Reader.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	if id == r.targetID {
		return oversizedObject{Object: obj, sz: r.reportedSize}, nil
	}
	return obj, nil
}

type oversizedObject struct {
	object.Object
	sz uint64
}

func (o oversizedObject) Size(_ context.Context) (uint64, error) {
	return o.sz, nil
}

type byteCountingReaderAt struct {
	r     io.ReaderAt
	bytes uint64
}

func (c *byteCountingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	if n > 0 {
		c.bytes += uint64(n)
	}
	return n, err
}

type stubPackReader struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func newStubPackReader(format object.Format) *stubPackReader {
	return &stubPackReader{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *stubPackReader) Format() object.Format {
	return s.format
}

func (s *stubPackReader) Has(_ context.Context, id object.ID) (bool, error) {
	_, ok := s.objs[id]
	return ok, nil
}

func (s *stubPackReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	o, ok := s.objs[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return o, nil
}

func (s *stubPackReader) ResolvePrefix(_ context.Context, hexPrefix string) (object.ID, error) {
	for id := range s.objs {
		if strings.HasPrefix(id.String(), hexPrefix) {
			return id, nil
		}
	}
	return object.ID{}, &object.MissingObjectError{}
}

func (s *stubPackReader) Each(_ context.Context, fn func(object.ID) error) error {
	for id := range s.objs {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func buildBenchPackObjects(tb testing.TB) (*stubPackStore, []object.ID) {
	tb.Helper()
	ctx := context.Background()
	src := newStubPackStore(object.SHA1)

	var baseLines []string
	for line := range 120 {
		baseLines = append(baseLines, fmt.Sprintf("package engine // line %03d: shared source content for delta compression\n", line))
	}

	var ids []object.ID
	var parents []object.Commit
	for rev := range 48 {
		lines := append([]string(nil), baseLines...)
		lines[rev%len(lines)] = fmt.Sprintf("package engine // line %03d: modified at revision %d\n", rev%len(lines), rev)
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(strings.Join(lines, "")))
		if err != nil {
			tb.Fatal(err)
		}
		metaBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(fmt.Appendf(nil, "readme-v%d\n", rev)))
		if err != nil {
			tb.Fatal(err)
		}
		entCode, err := object.NewEntry("engine.go", object.ModeRegular, blob)
		if err != nil {
			tb.Fatal(err)
		}
		entDoc, err := object.NewEntry("README.md", object.ModeRegular, metaBlob)
		if err != nil {
			tb.Fatal(err)
		}
		tr, err := object.NewTree(ctx, object.SHA1, []object.Entry{entDoc, entCode})
		if err != nil {
			tb.Fatal(err)
		}
		ident := object.Identity{
			Name:  "Bench Author",
			Email: "bench@example.com",
			When:  object.RecordedTime{Seconds: 1700000000 + int64(rev)*60},
		}
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tr,
			Parents:   parents,
			Author:    ident,
			Committer: ident,
			Message:   object.NewBytesContent(fmt.Appendf(nil, "commit %d\n", rev)),
		})
		if err != nil {
			tb.Fatal(err)
		}
		if err := src.Persist(ctx, cm); err != nil {
			tb.Fatal(err)
		}
		ids = append(ids, blob.ID(), metaBlob.ID(), tr.ID(), cm.ID())
		parents = []object.Commit{cm}
	}
	return src, ids
}
