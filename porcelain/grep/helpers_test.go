package grep_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/grep"
	"github.com/greatliontech/git-go/worktree"
)

type testFataler interface {
	Helper()
	Fatalf(format string, args ...any)
}

type memObjectStore struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func newMemObjectStore(format object.Format) *memObjectStore {
	if !format.Valid() {
		format = object.SHA1
	}
	return &memObjectStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *memObjectStore) Format() object.Format { return s.format }

func (s *memObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, ok := s.objs[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func (s *memObjectStore) putBlob(tb testFataler, data []byte) object.Blob {
	tb.Helper()
	b, err := object.NewBlob(context.Background(), s.format, object.NewBytesContent(data))
	if err != nil {
		tb.Fatalf("NewBlob: %v", err)
	}
	s.objs[b.ID()] = b
	return b
}

type unboundEntry struct {
	format object.Format
	name   string
	mode   object.Mode
	id     object.ID
}

func (e unboundEntry) Format() object.Format         { return e.format }
func (e unboundEntry) Name() string                  { return e.name }
func (e unboundEntry) Mode() object.Mode             { return e.mode }
func (e unboundEntry) TargetID() object.ID           { return e.id }
func (e unboundEntry) Object() (object.Object, bool) { return nil, false }

type treeEntrySpec struct {
	name   string
	mode   object.Mode
	id     object.ID
	target object.Object
}

func (s *memObjectStore) putTree(tb testFataler, specs ...treeEntrySpec) object.Tree {
	tb.Helper()
	entries := make([]object.Entry, 0, len(specs))
	for _, sp := range specs {
		var ent object.Entry
		var err error
		switch {
		case sp.target != nil:
			ent, err = object.NewEntry(sp.name, sp.mode, sp.target)
		case sp.mode == object.ModeGitlink:
			ent, err = object.NewGitlink(s.format, sp.name, sp.id)
		default:
			var lazy object.Object
			lazy, err = object.NewLazyObject(sp.id, object.KindBlob, nil, s)
			if err == nil {
				ent, err = object.NewEntry(sp.name, sp.mode, lazy)
			}
		}
		if err != nil {
			tb.Fatalf("NewEntry(%q): %v", sp.name, err)
		}
		entries = append(entries, ent)
	}
	tr, err := object.NewTree(context.Background(), s.format, entries)
	if err != nil {
		tb.Fatalf("NewTree: %v", err)
	}
	s.objs[tr.ID()] = tr
	return tr
}

func newMemWorkspace(tb testFataler, files map[string]string) *worktree.TreeWorkspace {
	tb.Helper()
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
	if err != nil {
		tb.Fatalf("NewTreeWorkspace: %v", err)
	}
	keys := slices.Sorted(maps.Keys(files))
	for _, p := range keys {
		if err := ws.WriteFile(context.Background(), p, bytes.NewReader([]byte(files[p])), worktree.WriteOptions{CreateParents: true}); err != nil {
			tb.Fatalf("WriteFile(%q): %v", p, err)
		}
	}
	return ws
}

func searchSingleBlob(t testFataler, content string, configure func(*grep.Options)) (grep.Result, error) {
	t.Helper()
	store := newMemObjectStore(object.SHA1)
	blob := store.putBlob(t, []byte(content))
	tr := store.putTree(t, treeEntrySpec{
		name:   "f.txt",
		mode:   object.ModeRegular,
		target: blob,
	})
	opts := grep.DefaultOptions()
	opts.Source = grep.Source{
		Kind:  grep.SourceTree,
		Trees: []grep.TreeOperand{{Tree: tr, Name: "HEAD"}},
	}
	configure(&opts)
	return grep.Search(context.Background(), opts)
}

var _ io.Reader = (*bytes.Reader)(nil)
var _ = fmt.Sprint
