package blame_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/blame"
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

func ExampleBlame() {
	ctx := context.Background()
	store := newExampleObjectStore(object.SHA1)

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("package demo\n\nfunc Version() int { return 1 }\n"))
	store.put(b1)
	e1, _ := object.NewEntry("demo.go", object.ModeRegular, b1)
	t1, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1})
	store.put(t1)

	ident1 := object.Identity{Name: "Alice", Email: "alice@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      t1,
		Author:    ident1,
		Committer: ident1,
		Message:   object.NewStringContent("initial\n"),
	})
	store.put(c1)

	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("package demo\n\nfunc Version() int { return 2 }\n"))
	store.put(b2)
	e2, _ := object.NewEntry("demo.go", object.ModeRegular, b2)
	t2, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e2})
	store.put(t2)

	ident2 := object.Identity{Name: "Bob", Email: "bob@example.com", When: object.RecordedTime{Seconds: 1700000100}}
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      t2,
		Parents:   []object.Commit{c1},
		Author:    ident2,
		Committer: ident2,
		Message:   object.NewStringContent("bump version\n"),
	})
	store.put(c2)

	res, err := blame.Blame(ctx, store, blame.Request{
		Start:   c2,
		Path:    "demo.go",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		panic(err)
	}
	for _, r := range res.Ranges {
		fmt.Printf("lines %d..%d root=%v path=%s\n", r.FinalStart+1, r.FinalStart+r.LineCount, r.Root, r.OrigPath)
	}
	// Output:
	// lines 1..2 root=true path=demo.go
	// lines 3..3 root=false path=demo.go
}

func ExampleOpen() {
	ctx := context.Background()
	store := newExampleObjectStore(object.SHA1)

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("first\nsecond\n"))
	store.put(b1)
	e1, _ := object.NewEntry("notes.txt", object.ModeRegular, b1)
	t1, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1})
	store.put(t1)

	ident1 := object.Identity{Name: "Alice", Email: "alice@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      t1,
		Author:    ident1,
		Committer: ident1,
		Message:   object.NewStringContent("seed\n"),
	})
	store.put(c1)

	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("first\nsecond\nthird\n"))
	store.put(b2)
	e2, _ := object.NewEntry("notes.txt", object.ModeRegular, b2)
	t2, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e2})
	store.put(t2)

	ident2 := object.Identity{Name: "Bob", Email: "bob@example.com", When: object.RecordedTime{Seconds: 1700000100}}
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      t2,
		Parents:   []object.Commit{c1},
		Author:    ident2,
		Committer: ident2,
		Message:   object.NewStringContent("append third\n"),
	})
	store.put(c2)

	stream, err := blame.Open(ctx, store, blame.Request{
		Start:   c2,
		Path:    "notes.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		panic(err)
	}
	defer func() { _ = stream.Close() }()

	for {
		r, ok, err := stream.Next(ctx)
		if err != nil {
			panic(err)
		}
		if !ok {
			break
		}
		fmt.Printf("final=%d count=%d root=%v\n", r.FinalStart+1, r.LineCount, r.Root)
	}
	// Output:
	// final=3 count=1 root=false
	// final=1 count=2 root=true
}
