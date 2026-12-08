package archive_test

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// memObjectStore is a pure Tier 1 in-memory object store for unit and oracle
// tests in transport/archive (`0` Tier 2/3 imports).
type memObjectStore struct {
	format object.Format
	mu     sync.RWMutex
	objs   map[object.ID]object.Object
}

func newMemObjectStore(f object.Format) *memObjectStore {
	return &memObjectStore{
		format: f,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *memObjectStore) Format() object.Format { return s.format }

func (s *memObjectStore) PutRaw(ctx context.Context, kind object.Kind, r io.Reader) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return object.ID{}, err
	}
	content := object.NewBytesContent(data)
	id, err := object.ComputeID(ctx, s.format, kind, content)
	if err != nil {
		return object.ID{}, err
	}
	obj, err := object.NewLazyObject(id, kind, content, s)
	if err != nil {
		return object.ID{}, err
	}
	s.mu.Lock()
	s.objs[id] = obj
	s.mu.Unlock()
	return id, nil
}

func (s *memObjectStore) Persist(ctx context.Context, objs ...object.Object) error {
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
	return object.BindReader(obj, s), nil
}

func (s *memObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	return ok, nil
}

func hashBlobID(f object.Format, data []byte) object.ID {
	id, err := object.ComputeID(context.Background(), f, object.KindBlob, object.NewBytesContent(data))
	if err != nil {
		panic(err)
	}
	return id
}

type memRefStore struct {
	mu   sync.RWMutex
	refs map[string]reference.Value
}

func newMemRefStore() *memRefStore {
	return &memRefStore{refs: make(map[string]reference.Value)}
}

func (r *memRefStore) Set(name string, val reference.Value) {
	r.mu.Lock()
	r.refs[name] = val
	r.mu.Unlock()
}

func (r *memRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	r.mu.RLock()
	val, ok := r.refs[name.String()]
	r.mu.RUnlock()
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return val, nil
}

func (r *memRefStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.RLock()
	snap := maps.Clone(r.refs)
	r.mu.RUnlock()

	names := make([]string, 0, len(snap))
	for k := range snap {
		if strings.HasPrefix(k, prefix) {
			names = append(names, k)
		}
	}
	slices.SortFunc(names, cmp.Compare)
	for _, k := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := reference.NewName(k)
		if err != nil {
			continue
		}
		if err := fn(reference.Ref{Name: k, ValidName: n, Value: snap[k]}); err != nil {
			return err
		}
	}
	return nil
}

type treeFileSpec struct {
	path string
	mode object.Mode
	data []byte
	id   object.ID // used for ModeGitlink when set
}

func mustBuildTree(t testing.TB, store *memObjectStore, files []treeFileSpec) object.Tree {
	t.Helper()
	ctx := context.Background()

	type dirNode struct {
		files map[string]treeFileSpec
		dirs  map[string]*dirNode
	}
	root := &dirNode{
		files: make(map[string]treeFileSpec),
		dirs:  make(map[string]*dirNode),
	}

	for _, f := range files {
		parts := strings.Split(f.path, "/")
		cur := root
		for _, seg := range parts[:len(parts)-1] {
			nxt, ok := cur.dirs[seg]
			if !ok {
				nxt = &dirNode{
					files: make(map[string]treeFileSpec),
					dirs:  make(map[string]*dirNode),
				}
				cur.dirs[seg] = nxt
			}
			cur = nxt
		}
		cur.files[parts[len(parts)-1]] = f
	}

	var writeNode func(n *dirNode) object.Tree
	writeNode = func(n *dirNode) object.Tree {
		var entries []object.Entry
		for name, sub := range n.dirs {
			subTree := writeNode(sub)
			ent, err := object.NewEntry(name, object.ModeDir, subTree)
			if err != nil {
				t.Fatalf("NewEntry(%s): %v", name, err)
			}
			entries = append(entries, ent)
		}
		for name, f := range n.files {
			if f.mode == object.ModeGitlink {
				ent, err := object.NewGitlink(store.Format(), name, f.id)
				if err != nil {
					t.Fatalf("NewGitlink(%s): %v", name, err)
				}
				entries = append(entries, ent)
				continue
			}
			blob, err := object.NewBlob(ctx, store.Format(), object.NewBytesContent(bytes.Clone(f.data)))
			if err != nil {
				t.Fatalf("NewBlob(%s): %v", f.path, err)
			}
			if err := store.Persist(ctx, blob); err != nil {
				t.Fatalf("Persist(blob): %v", err)
			}
			ent, err := object.NewEntry(name, f.mode, blob)
			if err != nil {
				t.Fatalf("NewEntry(%s): %v", name, err)
			}
			entries = append(entries, ent)
		}
		tr, err := object.NewTree(ctx, store.Format(), entries)
		if err != nil {
			t.Fatalf("NewTree: %v", err)
		}
		if err := store.Persist(ctx, tr); err != nil {
			t.Fatalf("Persist(tree): %v", err)
		}
		loaded, err := store.Object(ctx, tr.ID())
		if err != nil {
			t.Fatalf("Object(tree): %v", err)
		}
		return loaded.(object.Tree)
	}

	return writeNode(root)
}

func mustBuildCommit(t testing.TB, store *memObjectStore, tree object.Tree, parents []object.Commit, ts int64, msg string) object.Commit {
	t.Helper()
	ctx := context.Background()
	ident := object.Identity{
		Name:  "Archive Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: ts, OffsetMinutes: 0},
	}
	cm, err := object.NewCommit(ctx, store.Format(), object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	if err := store.Persist(ctx, cm); err != nil {
		t.Fatalf("Persist(commit): %v", err)
	}
	loaded, err := store.Object(ctx, cm.ID())
	if err != nil {
		t.Fatalf("Object(commit): %v", err)
	}
	return loaded.(object.Commit)
}

func fixedClock(sec int64) object.Clock {
	return object.ClockFunc(func() time.Time {
		return time.Unix(sec, 0).UTC()
	})
}
