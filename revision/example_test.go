package revision_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
)

type exampleObjectStore struct {
	format  object.Format
	objects map[object.ID]object.Object
}

func newExampleObjectStore(format object.Format) *exampleObjectStore {
	return &exampleObjectStore{
		format:  format,
		objects: make(map[object.ID]object.Object),
	}
}

func (s *exampleObjectStore) Format() object.Format { return s.format }

func (s *exampleObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	_, ok := s.objects[id]
	return ok, nil
}

func (s *exampleObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	obj, ok := s.objects[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, s), nil
}

func (s *exampleObjectStore) put(objs ...object.Object) {
	for _, o := range objs {
		s.objects[o.ID()] = o
	}
}

func ExampleIsAncestor() {
	ctx := context.Background()
	emptyTree, _ := object.NewTree(ctx, object.SHA1, nil)
	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("root\n"),
	})
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Parents:   []object.Commit{c1},
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("child\n"),
	})

	res, err := revision.IsAncestor(ctx, c1, c2)
	fmt.Println(err == nil, res.IsAncestor)
	// Output:
	// true true
}

func ExampleWalk() {
	ctx := context.Background()
	emptyTree, _ := object.NewTree(ctx, object.SHA1, nil)
	mkIdent := func(sec int64) object.Identity {
		return object.Identity{
			Name:  "Alice",
			Email: "alice@example.com",
			When:  object.RecordedTime{Seconds: sec},
		}
	}
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Author:    mkIdent(100),
		Committer: mkIdent(100),
		Message:   object.NewStringContent("first\n"),
	})
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Parents:   []object.Commit{c1},
		Author:    mkIdent(200),
		Committer: mkIdent(200),
		Message:   object.NewStringContent("second\n"),
	})

	var visited []object.ID
	_, err := revision.Walk(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c2},
	}, func(entry revision.WalkEntry) error {
		visited = append(visited, entry.Commit.ID())
		return nil
	})
	fmt.Println(err == nil, len(visited), visited[0] == c2.ID(), visited[1] == c1.ID())
	// Output:
	// true 2 true true
}

func ExampleParseFilterSpec() {
	ctx := context.Background()
	f, err := revision.ParseFilterSpec(ctx, object.SHA1, "combine:blob:limit=1k+tree:2", revision.DefaultParseFilterOptions())
	wire, wErr := revision.FormatFilterSpec(f)
	fmt.Println(err == nil, wErr == nil, wire)
	// Output:
	// true true combine:blob:limit=1024+tree:2
}

func ExampleCollectObjects() {
	ctx := context.Background()
	store := newExampleObjectStore(object.SHA1)
	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	store.put(blob)
	entry, _ := object.NewEntry("README.md", object.ModeRegular, blob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	store.put(tree)
	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 100},
	}
	commit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("init\n"),
	})
	store.put(commit)

	entries, rep, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(commit, store).(object.Commit)}},
		Options: revision.ObjectWalkOptions{
			Filter:        revision.FilterBlobNone(),
			ReportOmitted: true,
		},
	})
	fmt.Println(err == nil, len(entries), len(rep.Omitted) == 1 && rep.Omitted[0] == blob.ID())
	// Output:
	// true 2 true
}

func ExampleLastModified() {
	ctx := context.Background()
	store := newExampleObjectStore(object.SHA1)
	mkIdent := func(sec int64) object.Identity {
		return object.Identity{
			Name:  "Alice",
			Email: "alice@example.com",
			When:  object.RecordedTime{Seconds: sec},
		}
	}
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("a\n"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("b\n"))
	store.put(b1, b2)

	eA, _ := object.NewEntry("a.txt", object.ModeRegular, b1)
	t1, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eA})
	store.put(t1)
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      t1,
		Author:    mkIdent(100),
		Committer: mkIdent(100),
		Message:   object.NewStringContent("first\n"),
	})
	store.put(c1)

	eB, _ := object.NewEntry("b.txt", object.ModeRegular, b2)
	t2, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eA, eB})
	store.put(t2)
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      t2,
		Parents:   []object.Commit{c1},
		Author:    mkIdent(200),
		Committer: mkIdent(200),
		Message:   object.NewStringContent("second\n"),
	})
	store.put(c2)

	out, _, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start: object.BindReader(c2, store).(object.Commit),
	})
	fmt.Println(err == nil, len(out), out[0].Path, out[0].CommitID == c2.ID(), out[1].Path, out[1].CommitID == c1.ID())
	// Output:
	// true 2 b.txt true a.txt true
}
