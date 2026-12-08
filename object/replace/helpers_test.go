package replace_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

type fakeSource struct {
	mu          sync.Mutex
	format      object.Format
	objects     map[object.ID]object.Object
	objectErrs  map[object.ID]error
	hasErrs     map[object.ID]error
	prefixErr   error
	eachErr     error
	persistErr  error
	objectCalls map[object.ID]int
	hasCalls    map[object.ID]int
	persisted   []object.ID
}

func newFakeSource(format object.Format, objs ...object.Object) *fakeSource {
	s := &fakeSource{
		format:      format,
		objects:     make(map[object.ID]object.Object, len(objs)),
		objectErrs:  make(map[object.ID]error),
		hasErrs:     make(map[object.ID]error),
		objectCalls: make(map[object.ID]int),
		hasCalls:    make(map[object.ID]int),
	}
	for _, o := range objs {
		s.objects[o.ID()] = o
	}
	return s
}

func (s *fakeSource) Format() object.Format { return s.format }

func (s *fakeSource) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hasCalls[id]++
	if err, ok := s.hasErrs[id]; ok {
		return false, err
	}
	_, ok := s.objects[id]
	return ok, nil
}

func (s *fakeSource) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objectCalls[id]++
	if err, ok := s.objectErrs[id]; ok {
		return nil, err
	}
	o, ok := s.objects[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return o, nil
}

func (s *fakeSource) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if err := object.AdmitPrefix(ctx, s.format, hexPrefix); err != nil {
		return object.ID{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prefixErr != nil {
		return object.ID{}, s.prefixErr
	}
	var matches []object.ID
	for id := range s.objects {
		if object.MatchesPrefix(id, hexPrefix) {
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

func (s *fakeSource) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.eachErr != nil {
		err := s.eachErr
		s.mu.Unlock()
		return err
	}
	ids := slices.Collect(maps.Keys(s.objects))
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

func (s *fakeSource) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.persistErr != nil {
		return s.persistErr
	}
	for _, o := range objs {
		s.objects[o.ID()] = o
		s.persisted = append(s.persisted, o.ID())
	}
	return nil
}

func (s *fakeSource) objectCallCount(id object.ID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.objectCalls[id]
}

type readerOnlyStub struct {
	objects map[object.ID]object.Object
}

func (r *readerOnlyStub) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o, ok := r.objects[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return o, nil
}

type formattedReaderStub struct {
	format  object.Format
	objects map[object.ID]object.Object
	err     error
}

func (r *formattedReaderStub) Format() object.Format { return r.format }

func (r *formattedReaderStub) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return nil, err
	}
	if r.err != nil {
		return nil, r.err
	}
	o, ok := r.objects[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return o, nil
}

type fakeRefScanner struct {
	mu        sync.Mutex
	refs      []reference.Ref
	eachErr   error
	eachCalls int
}

func newFakeRefScanner(refs ...reference.Ref) *fakeRefScanner {
	return &fakeRefScanner{refs: slices.Clone(refs)}
}

func (s *fakeRefScanner) setRefs(refs ...reference.Ref) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refs = slices.Clone(refs)
}

func (s *fakeRefScanner) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.eachCalls++
	if s.eachErr != nil {
		err := s.eachErr
		s.mu.Unlock()
		return err
	}
	snapshot := slices.Clone(s.refs)
	s.mu.Unlock()

	slices.SortFunc(snapshot, func(a, b reference.Ref) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, ref := range snapshot {
		if !strings.HasPrefix(ref.Name, prefix) {
			continue
		}
		if err := fn(ref); err != nil {
			return err
		}
	}
	return nil
}

type trackedObject struct {
	id        object.ID
	kind      object.Kind
	payload   []byte
	sizeErr   error
	openErr   error
	readErr   error
	closeErr  error
	mu        sync.Mutex
	sizeCalls int
	openCalls int
	closed    int
}

func (o *trackedObject) Format() object.Format { return o.id.Format() }
func (o *trackedObject) Kind() object.Kind     { return o.kind }
func (o *trackedObject) ID() object.ID         { return o.id }

func (o *trackedObject) Size(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sizeCalls++
	if o.sizeErr != nil {
		return 0, o.sizeErr
	}
	return uint64(len(o.payload)), nil
}

func (o *trackedObject) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.openCalls++
	if o.openErr != nil {
		return nil, o.openErr
	}
	return &trackedStream{
		ctx:    ctx,
		owner:  o,
		reader: bytes.NewReader(o.payload),
	}, nil
}

type trackedStream struct {
	ctx        context.Context
	owner      *trackedObject
	reader     *bytes.Reader
	closedOnce sync.Once
}

func (s *trackedStream) Read(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if s.owner.readErr != nil {
		return 0, s.owner.readErr
	}
	return s.reader.Read(p)
}

func (s *trackedStream) Close() error {
	s.closedOnce.Do(func() {
		s.owner.mu.Lock()
		s.owner.closed++
		s.owner.mu.Unlock()
	})
	return s.owner.closeErr
}

func mustID(tb testing.TB, format object.Format, seed byte) object.ID {
	tb.Helper()
	raw := make([]byte, format.RawSize())
	raw[0] = seed
	raw[len(raw)-1] = seed ^ 0x5a
	if seed == 0 {
		raw[0] = 1
	}
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		tb.Fatalf("IDFromRawBytes: %v", err)
	}
	return id
}

func mustBlob(tb testing.TB, format object.Format, data string) object.Blob {
	tb.Helper()
	b, err := object.NewBlob(context.Background(), format, object.NewStringContent(data))
	if err != nil {
		tb.Fatalf("NewBlob: %v", err)
	}
	return b
}

func mustTree(tb testing.TB, format object.Format, fileName string, blob object.Blob) object.Tree {
	tb.Helper()
	ent, err := object.NewEntry(fileName, object.ModeRegular, blob)
	if err != nil {
		tb.Fatalf("NewEntry: %v", err)
	}
	tr, err := object.NewTree(context.Background(), format, []object.Entry{ent})
	if err != nil {
		tb.Fatalf("NewTree: %v", err)
	}
	return tr
}

func mustCommit(tb testing.TB, format object.Format, msg string, parents ...object.Commit) object.Commit {
	tb.Helper()
	b := mustBlob(tb, format, "blob:"+msg)
	tr := mustTree(tb, format, "file.txt", b)
	return mustCommitWithTree(tb, format, tr, msg, parents...)
}

func mustCommitWithTree(tb testing.TB, format object.Format, tr object.Tree, msg string, parents ...object.Commit) object.Commit {
	tb.Helper()
	ident := object.Identity{
		Name:  "Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	c, err := object.NewCommit(context.Background(), format, object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg + "\n"),
	})
	if err != nil {
		tb.Fatalf("NewCommit: %v", err)
	}
	return c
}

func mustTag(tb testing.TB, format object.Format, name string, target object.Object, msg string) object.Tag {
	tb.Helper()
	ident := object.Identity{
		Name:  "Tagger",
		Email: "tagger@example.com",
		When:  object.RecordedTime{Seconds: 1700000100},
	}
	tg, err := object.NewTag(context.Background(), format, object.TagSpec{
		Target:  target,
		Name:    name,
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent(msg + "\n"),
	})
	if err != nil {
		tb.Fatalf("NewTag: %v", err)
	}
	return tg
}

func walkCommitIDs(ctx context.Context, r object.Reader, start object.ID) ([]object.ID, error) {
	var order []object.ID
	seen := make(map[object.ID]bool)
	obj, err := r.Object(ctx, start)
	if err != nil {
		return nil, err
	}
	root, ok := obj.(object.Commit)
	if !ok {
		return nil, errors.New("start object is not a Commit")
	}
	queue := []object.Commit{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur.ID()] {
			continue
		}
		seen[cur.ID()] = true
		order = append(order, cur.ID())
		parents, err := cur.Parents(ctx)
		if err != nil {
			return nil, err
		}
		queue = append(queue, parents...)
	}
	return order, nil
}
