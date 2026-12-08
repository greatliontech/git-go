package bisect_test

import (
	"context"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"pgregory.net/rapid"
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

func (s *memObjectStore) deleteObject(id object.ID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, id)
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

type testTB interface {
	Helper()
	Fatalf(format string, args ...any)
}

func (s *memObjectStore) commit(tb testTB, id object.ID) object.Commit {
	tb.Helper()
	obj, err := s.Object(context.Background(), id)
	if err != nil {
		tb.Fatalf("store.Object(%s): %v", id, err)
	}
	return obj.(object.Commit)
}

func testIdent(name string, sec int64) object.Identity {
	return object.Identity{
		Name:  name,
		Email: strings.ToLower(strings.ReplaceAll(name, " ", ".")) + "@example.test",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 0},
	}
}

func mustHexID(tb testTB, format object.Format, seed byte) object.ID {
	tb.Helper()
	raw := make([]byte, format.RawSize())
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		tb.Fatalf("IDFromRawBytes: %v", err)
	}
	return id
}

func buildTreeFromFiles(tb testTB, store *memObjectStore, files map[string]string) object.Tree {
	tb.Helper()
	ctx := context.Background()
	empty, err := object.NewTree(ctx, store.format, nil)
	if err != nil {
		tb.Fatalf("NewTree(empty): %v", err)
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
	keys := slices.Sorted(maps.Keys(files))
	for _, relPath := range keys {
		b, bErr := object.NewBlob(ctx, store.format, object.NewStringContent(files[relPath]))
		if bErr != nil {
			tb.Fatalf("NewBlob(%s): %v", relPath, bErr)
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
			e, eErr := object.NewEntry(name, object.ModeRegular, b)
			if eErr != nil {
				tb.Fatalf("NewEntry(blob %s): %v", name, eErr)
			}
			entries = append(entries, e)
		}
		for name, sub := range n.subdirs {
			subTree := buildDir(sub)
			e, eErr := object.NewEntry(name, object.ModeDir, subTree)
			if eErr != nil {
				tb.Fatalf("NewEntry(dir %s): %v", name, eErr)
			}
			entries = append(entries, e)
		}
		tr, tErr := object.NewTree(ctx, store.format, entries)
		if tErr != nil {
			tb.Fatalf("NewTree: %v", tErr)
		}
		store.put(tr)
		return tr
	}

	built := buildDir(root)
	return object.BindReader(built, store).(object.Tree)
}

type commitOpts struct {
	message string
	files   map[string]string
}

func makeCommit(
	tb testTB,
	store *memObjectStore,
	committerSec int64,
	parents []object.Commit,
	opts commitOpts,
) object.Commit {
	tb.Helper()
	ctx := context.Background()
	tr := buildTreeFromFiles(tb, store, opts.files)
	msg := opts.message
	if msg == "" {
		msg = fmt.Sprintf("commit at %d\n", committerSec)
	}
	c, err := object.NewCommit(ctx, store.format, object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    testIdent("Author", committerSec),
		Committer: testIdent("Committer", committerSec),
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		tb.Fatalf("NewCommit: %v", err)
	}
	raw, err := object.ReadAll(ctx, c)
	if err != nil {
		tb.Fatalf("ReadAll(commit): %v", err)
	}
	wireCommit, err := object.NewLazyObject(c.ID(), object.KindCommit, object.NewBytesContent(raw), nil)
	if err != nil {
		tb.Fatalf("NewLazyObject(commit): %v", err)
	}
	store.put(wireCommit)
	return store.commit(tb, c.ID())
}

func makeAnnotatedTag(tb testTB, store *memObjectStore, name string, target object.Object, sec int64) object.Tag {
	tb.Helper()
	ctx := context.Background()
	tg, err := object.NewTag(ctx, store.format, object.TagSpec{
		Target:  target,
		Name:    name,
		Tagger:  opt.Of(object.Identity{Name: "Tagger", Email: "tagger@example.test", When: object.RecordedTime{Seconds: sec}}),
		Message: object.NewStringContent("tag " + name + "\n"),
	})
	if err != nil {
		tb.Fatalf("NewTag(%s): %v", name, err)
	}
	raw, err := object.ReadAll(ctx, tg)
	if err != nil {
		tb.Fatalf("ReadAll(tag): %v", err)
	}
	wireTag, err := object.NewLazyObject(tg.ID(), object.KindTag, object.NewBytesContent(raw), nil)
	if err != nil {
		tb.Fatalf("NewLazyObject(tag): %v", err)
	}
	store.put(wireTag)
	obj, err := store.Object(ctx, tg.ID())
	if err != nil {
		tb.Fatalf("Object(tag): %v", err)
	}
	return obj.(object.Tag)
}

func makeLinearChain(tb testTB, store *memObjectStore, n int) []object.Commit {
	tb.Helper()
	out := make([]object.Commit, n)
	var parents []object.Commit
	for i := range n {
		c := makeCommit(tb, store, int64(1000+i*100), parents, commitOpts{
			message: fmt.Sprintf("step %d\n", i),
			files: map[string]string{
				"tracked.txt": fmt.Sprintf("v%d\n", i),
			},
		})
		out[i] = c
		parents = []object.Commit{c}
	}
	return out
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

type generatedDAG struct {
	store     *memObjectStore
	commits   []object.Commit
	ancestors []map[int]bool
}

func drawCommitDAG(rt *rapid.T, minNodes, maxNodes int) generatedDAG {
	n := rapid.IntRange(minNodes, maxNodes).Draw(rt, "numCommits")
	store := newMemObjectStore(object.SHA1)
	commits := make([]object.Commit, n)
	anc := make([]map[int]bool, n)
	trackedVal := make([]string, n)

	for i := range n {
		anc[i] = map[int]bool{i: true}
		var parents []object.Commit
		var firstParentIdx int
		if i > 0 {
			maxParents := min(3, i)
			pCount := rapid.IntRange(1, maxParents).Draw(rt, fmt.Sprintf("pCount_%d", i))
			chosen := make(map[int]bool, pCount)
			for range pCount {
				pIdx := rapid.IntRange(0, i-1).Draw(rt, fmt.Sprintf("pIdx_%d", i))
				if !chosen[pIdx] {
					if len(parents) == 0 {
						firstParentIdx = pIdx
					}
					chosen[pIdx] = true
					parents = append(parents, commits[pIdx])
					for k := range anc[pIdx] {
						anc[i][k] = true
					}
				}
			}
		}
		// Allow mild clock skew on some commits while keeping positive timestamps.
		skew := rapid.Int64Range(-150, 150).Draw(rt, fmt.Sprintf("skew_%d", i))
		sec := int64(10000+i*100) + skew
		touchTracked := rapid.Bool().Draw(rt, fmt.Sprintf("touch_%d", i))
		if touchTracked || i == 0 {
			trackedVal[i] = fmt.Sprintf("tracked-%d\n", i)
		} else {
			trackedVal[i] = trackedVal[firstParentIdx]
		}
		files := map[string]string{
			"other.txt":   fmt.Sprintf("other-%d\n", i),
			"tracked.txt": trackedVal[i],
		}
		commits[i] = makeCommit(rt, store, sec, parents, commitOpts{
			message: fmt.Sprintf("node %d subject\n\nbody %d\n", i, i),
			files:   files,
		})
	}
	return generatedDAG{
		store:     store,
		commits:   commits,
		ancestors: anc,
	}
}
