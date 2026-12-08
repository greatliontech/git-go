package revision_test

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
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
	defer s.mu.RUnlock()
	if err, ok := s.failures[id]; ok {
		return nil, err
	}
	if remote, ok := s.promised[id]; ok {
		return nil, &promisor.PromisedError{ID: id, Reason: remote}
	}
	obj, ok := s.objects[id]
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

func (s *memObjectStore) HasPromisorEvidence(ctx context.Context) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, remote := range s.promised {
		return remote, true, nil
	}
	return "", false, nil
}

func (s *memObjectStore) injectFailure(id object.ID, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[id] = err
}

func (s *memObjectStore) commit(t testing.TB, id object.ID) object.Commit {
	t.Helper()
	obj, err := s.Object(context.Background(), id)
	if err != nil {
		t.Fatalf("store.Object(%s): %v", id, err)
	}
	return obj.(object.Commit)
}

func testIdent(name string, sec int64) object.Identity {
	return object.Identity{
		Name:  name,
		Email: strings.ToLower(strings.ReplaceAll(name, " ", ".")) + "@example.com",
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

	// Build nested subtrees deterministically from path -> content.
	type dirNode struct {
		subdirs map[string]*dirNode
		blobs   map[string]object.Blob
	}
	root := &dirNode{
		subdirs: make(map[string]*dirNode),
		blobs:   make(map[string]object.Blob),
	}
	keys := slices.Sorted(maps.Keys(files))
	for _, relPath := range keys {
		b, err := object.NewBlob(ctx, store.format, object.NewStringContent(files[relPath]))
		if err != nil {
			t.Fatalf("NewBlob(%s): %v", relPath, err)
		}
		store.put(b)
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

type commitOpts struct {
	authorSec    int64
	hasAuthorSec bool
	authorName   string
	commitName   string
	message      string
	files        map[string]string
	encoding     *string
}

func makeCommit(
	t testing.TB,
	store *memObjectStore,
	committerSec int64,
	parents []object.Commit,
	opts commitOpts,
) object.Commit {
	t.Helper()
	ctx := context.Background()
	tr := buildTreeFromFiles(t, store, opts.files)
	aSec := committerSec
	if opts.hasAuthorSec {
		aSec = opts.authorSec
	}
	aName := opts.authorName
	if aName == "" {
		aName = "Author"
	}
	cName := opts.commitName
	if cName == "" {
		cName = "Committer"
	}
	msg := opts.message
	if msg == "" {
		msg = fmt.Sprintf("commit at %d\n", committerSec)
	}
	var encOpt opt.Val[string]
	if opts.encoding != nil {
		encOpt = opt.Of(*opts.encoding)
	}
	c, err := object.NewCommit(ctx, store.format, object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    testIdent(aName, aSec),
		Committer: testIdent(cName, committerSec),
		Encoding:  encOpt,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	raw, err := object.ReadAll(ctx, c)
	if err != nil {
		t.Fatalf("ReadAll(commit): %v", err)
	}
	wireCommit, err := object.NewLazyObject(c.ID(), object.KindCommit, object.NewBytesContent(raw), nil)
	if err != nil {
		t.Fatalf("NewLazyObject(commit): %v", err)
	}
	store.put(wireCommit)
	return store.commit(t, c.ID())
}

// topologyOnlyCommit implements object.Commit using ONLY Format(), Kind(), ID(),
// and Parents(ctx). Calling Tree, Author, Committer, Encoding, ExtraHeaders,
// Message, Size, or Open panics immediately to prove topology-only discipline.
type topologyOnlyCommit struct {
	id      object.ID
	parents []object.Commit
	reader  object.Reader
	failErr error
}

func (c *topologyOnlyCommit) Format() object.Format { return c.id.Format() }
func (c *topologyOnlyCommit) Kind() object.Kind     { return object.KindCommit }
func (c *topologyOnlyCommit) ID() object.ID         { return c.id }
func (c *topologyOnlyCommit) BoundReader() object.Reader {
	return c.reader
}
func (c *topologyOnlyCommit) Parents(ctx context.Context) ([]object.Commit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.failErr != nil {
		return nil, c.failErr
	}
	return slices.Clone(c.parents), nil
}
func (c *topologyOnlyCommit) Size(context.Context) (uint64, error) {
	panic("topologyOnlyCommit: Size called unexpectedly")
}
func (c *topologyOnlyCommit) Open(context.Context) (io.ReadCloser, error) {
	panic("topologyOnlyCommit: Open called unexpectedly")
}
func (c *topologyOnlyCommit) Tree(context.Context) (object.Tree, error) {
	panic("topologyOnlyCommit: Tree called unexpectedly")
}
func (c *topologyOnlyCommit) Author(context.Context) (object.Identity, error) {
	panic("topologyOnlyCommit: Author called unexpectedly")
}
func (c *topologyOnlyCommit) Committer(context.Context) (object.Identity, error) {
	panic("topologyOnlyCommit: Committer called unexpectedly")
}
func (c *topologyOnlyCommit) Encoding(context.Context) (string, bool, error) {
	panic("topologyOnlyCommit: Encoding called unexpectedly")
}
func (c *topologyOnlyCommit) ExtraHeaders(context.Context) ([]object.Header, error) {
	panic("topologyOnlyCommit: ExtraHeaders called unexpectedly")
}
func (c *topologyOnlyCommit) Message(context.Context) (object.Content, error) {
	panic("topologyOnlyCommit: Message called unexpectedly")
}

// graphOnlyCommit supports Parents and Committer (and optionally Author), while
// panicking on Tree/Size/Open/Message to verify REQ-ancestry-graph-only.
type graphOnlyCommit struct {
	topologyOnlyCommit
	committer object.Identity
	author    object.Identity
	allowAuth bool
}

func (c *graphOnlyCommit) Committer(ctx context.Context) (object.Identity, error) {
	if err := ctx.Err(); err != nil {
		return object.Identity{}, err
	}
	if c.failErr != nil {
		return object.Identity{}, c.failErr
	}
	return c.committer, nil
}

func (c *graphOnlyCommit) Author(ctx context.Context) (object.Identity, error) {
	if !c.allowAuth {
		panic("graphOnlyCommit: Author called unexpectedly")
	}
	if err := ctx.Err(); err != nil {
		return object.Identity{}, err
	}
	return c.author, nil
}

// countingCommit wraps an object.Commit, recording Parents/Committer/Tree reads
// and optionally exploding if explode is true.
type countingCommit struct {
	object.Commit
	mu             *sync.Mutex
	parentsReads   map[object.ID]int
	committerReads map[object.ID]int
	explode        bool
	openStreams    *int
}

func (c *countingCommit) Parents(ctx context.Context) ([]object.Commit, error) {
	if c.explode {
		panic(fmt.Sprintf("countingCommit: forbidden Parents read on %s", c.ID()))
	}
	c.mu.Lock()
	c.parentsReads[c.ID()]++
	c.mu.Unlock()
	ps, err := c.Commit.Parents(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]object.Commit, len(ps))
	for i, p := range ps {
		out[i] = &countingCommit{
			Commit:         p,
			mu:             c.mu,
			parentsReads:   c.parentsReads,
			committerReads: c.committerReads,
			openStreams:    c.openStreams,
		}
	}
	return out, nil
}

func (c *countingCommit) Committer(ctx context.Context) (object.Identity, error) {
	if c.explode {
		panic(fmt.Sprintf("countingCommit: forbidden Committer read on %s", c.ID()))
	}
	c.mu.Lock()
	c.committerReads[c.ID()]++
	c.mu.Unlock()
	return c.Commit.Committer(ctx)
}

type trackingReadCloser struct {
	io.ReadCloser
	mu          *sync.Mutex
	openStreams *int
	closed      bool
}

func (r *trackingReadCloser) Close() error {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		*r.openStreams--
	}
	r.mu.Unlock()
	return r.ReadCloser.Close()
}

func (c *countingCommit) Open(ctx context.Context) (io.ReadCloser, error) {
	rc, err := c.Commit.Open(ctx)
	if err != nil {
		return nil, err
	}
	if c.openStreams != nil {
		c.mu.Lock()
		*c.openStreams++
		c.mu.Unlock()
		return &trackingReadCloser{ReadCloser: rc, mu: c.mu, openStreams: c.openStreams}, nil
	}
	return rc, nil
}

// mockAccelReader decorates an object.Reader with GraphAccelerator capabilities.
type mockAccelReader struct {
	object.ReaderDecorator
	mu               sync.Mutex
	committerTimes   map[object.ID]int64
	generations      map[object.ID]uint32
	correctedDates   map[object.ID]uint64
	hasCorrectedMap  bool
	bloom            map[object.ID]map[string]bool
	timeCalls        int
	genCalls         int
	bloomCalls       int
	bloomCommitCalls map[object.ID]int
}

func newMockAccelReader(base object.Reader) *mockAccelReader {
	return &mockAccelReader{
		ReaderDecorator:  object.ReaderDecorator{Base: base},
		committerTimes:   make(map[object.ID]int64),
		generations:      make(map[object.ID]uint32),
		correctedDates:   make(map[object.ID]uint64),
		bloom:            make(map[object.ID]map[string]bool),
		bloomCommitCalls: make(map[object.ID]int),
	}
}

func (r *mockAccelReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.Base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj, r), nil
}

func (r *mockAccelReader) CommitterTime(ctx context.Context, id object.ID) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.timeCalls++
	ts, ok := r.committerTimes[id]
	return ts, ok, nil
}

func (r *mockAccelReader) CommitGeneration(ctx context.Context, id object.ID) (uint32, uint64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.genCalls++
	gen, okGen := r.generations[id]
	if r.hasCorrectedMap {
		corr, okCorr := r.correctedDates[id]
		return gen, corr, okGen || okCorr, nil
	}
	return gen, uint64(gen), okGen, nil
}

func (r *mockAccelReader) MayContainChangedPath(ctx context.Context, id object.ID, path string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return true, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bloomCalls++
	r.bloomCommitCalls[id]++
	pm, ok := r.bloom[id]
	if !ok {
		return true, nil
	}
	return pm[path], nil
}

// uncomparableReader is a value-type object.Reader holding a map field so that
// unguarded interface == or map[any] indexing would panic at runtime.
type uncomparableReader struct {
	base  object.Reader
	extra map[string]int
}

func (u uncomparableReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := u.base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj, u), nil
}

func (u uncomparableReader) UnwrapStore() object.Reader { return u.base }

type plainObjectReader struct {
	base object.Reader
}

func (p plainObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return p.base.Object(ctx, id)
}

type memReflogReader struct {
	histories map[reference.Name][]reflog.Entry
	names     []reference.Name
	err       error
}

func (m *memReflogReader) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.err != nil {
		return nil, m.err
	}
	return slices.Clone(m.histories[name]), nil
}

func (m *memReflogReader) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.err != nil {
		return nil, m.err
	}
	if len(m.names) > 0 {
		return slices.Clone(m.names), nil
	}
	out := make([]reference.Name, 0, len(m.histories))
	for k := range m.histories {
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b reference.Name) int {
		return strings.Compare(a.String(), b.String())
	})
	return out, nil
}

// noTreeAssocCommit implements topology + committer projections while returning
// (nil, nil) or treeErr from Tree(ctx) to exercise REQ-object-walk-projection-inputs.
type noTreeAssocCommit struct {
	graphOnlyCommit
	treeErr error
}

func (c *noTreeAssocCommit) Tree(ctx context.Context) (object.Tree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, c.treeErr
}

// trackingObjectReader counts Object/Size/Open calls per ID and tracks open
// io.ReadCloser streams to verify REQ-object-walk-blob-none and REQ-object-walk-release.
type trackingObjectReader struct {
	object.ReaderDecorator
	mu          sync.Mutex
	lookups     map[object.ID]int
	sizeReads   map[object.ID]int
	openReads   map[object.ID]int
	openStreams int
}

func newTrackingObjectReader(base object.Reader) *trackingObjectReader {
	return &trackingObjectReader{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		lookups:         make(map[object.ID]int),
		sizeReads:       make(map[object.ID]int),
		openReads:       make(map[object.ID]int),
	}
}

func (r *trackingObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	r.mu.Lock()
	r.lookups[id]++
	r.mu.Unlock()
	obj, err := r.Base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	wrapped, wErr := object.NewLazyObject(obj.ID(), obj.Kind(), &trackingContent{
		inner: obj,
		id:    obj.ID(),
		owner: r,
	}, r)
	if wErr != nil {
		return nil, wErr
	}
	return wrapped, nil
}

type trackingContent struct {
	inner object.Object
	id    object.ID
	owner *trackingObjectReader
}

func (c *trackingContent) Size(ctx context.Context) (uint64, error) {
	c.owner.mu.Lock()
	c.owner.sizeReads[c.id]++
	c.owner.mu.Unlock()
	return c.inner.Size(ctx)
}

func (c *trackingContent) Open(ctx context.Context) (io.ReadCloser, error) {
	rc, err := c.inner.Open(ctx)
	if err != nil {
		return nil, err
	}
	c.owner.mu.Lock()
	c.owner.openReads[c.id]++
	c.owner.openStreams++
	c.owner.mu.Unlock()
	return &trackingReadCloser{
		ReadCloser:  rc,
		mu:          &c.owner.mu,
		openStreams: &c.owner.openStreams,
	}, nil
}

func literalPathsSelector(paths ...string) diff.Selector {
	return diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		for _, target := range paths {
			if in.Path == target {
				return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
			}
			if in.Kind == diff.SubjectDirectory && strings.HasPrefix(target, in.Path+"/") {
				return diff.Selection{Select: false, Descendants: diff.DescendantsInclude}, nil
			}
			if strings.HasPrefix(in.Path, target+"/") && in.Shape == diff.ShapeFilesOnly {
				return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
			}
		}
		return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, nil
	})
}

func testPOSIXRegexCompiler() regex.Compiler {
	return stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
}

func buildBenchHistory(tb testing.TB, count int) (*memObjectStore, object.Commit) {
	tb.Helper()
	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	blobs := make([]object.Blob, 16)
	for i := range blobs {
		bl, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(fmt.Appendf(nil, "initial-%d\n", i)))
		if err != nil {
			tb.Fatal(err)
		}
		store.put(bl)
		blobs[i] = bl
	}

	commits := make([]object.Commit, 0, count)
	for i := range count {
		slot := i % len(blobs)
		bl, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(fmt.Appendf(nil, "updated-%d-rev-%d\n", slot, i)))
		if err != nil {
			tb.Fatal(err)
		}
		store.put(bl)
		blobs[slot] = bl

		entries := make([]object.Entry, 0, len(blobs))
		for j, cur := range blobs {
			ent, err := object.NewEntry(fmt.Sprintf("file_%02d.txt", j), object.ModeRegular, cur)
			if err != nil {
				tb.Fatal(err)
			}
			entries = append(entries, ent)
		}
		tr, err := object.NewTree(ctx, object.SHA1, entries)
		if err != nil {
			tb.Fatal(err)
		}
		store.put(tr)

		var parents []object.Commit
		if i > 0 {
			parents = append(parents, commits[i-1])
		}
		if i > 10 && i%9 == 0 {
			parents = append(parents, commits[i-7])
		}
		ident := testIdent("Walker", 1700000000+int64(i)*30)
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tr,
			Parents:   parents,
			Author:    ident,
			Committer: ident,
			Message:   object.NewBytesContent(fmt.Appendf(nil, "commit %d\n", i)),
		})
		if err != nil {
			tb.Fatal(err)
		}
		store.put(cm)
		commits = append(commits, store.commit(tb, cm.ID()))
	}
	return store, commits[len(commits)-1]
}
