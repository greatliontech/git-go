package commitgraph_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/commitgraph"
)

type exampleObjectStore struct {
	format    object.Format
	objects   map[object.ID]object.Object
	scanOrder []object.ID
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

func (s *exampleObjectStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, id := range s.scanOrder {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, ok := s.objects[id]; !ok {
			continue
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func ExampleBuild() {
	ctx := context.Background()
	store := newExampleObjectStore(object.SHA1)

	emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		panic(err)
	}
	rawTree, err := object.ReadAll(ctx, emptyTree)
	if err != nil {
		panic(err)
	}
	lazyTree, err := object.NewLazyObject(emptyTree.ID(), object.KindTree, object.NewBytesContent(rawTree), nil)
	if err != nil {
		panic(err)
	}
	store.objects[emptyTree.ID()] = lazyTree
	store.scanOrder = append(store.scanOrder, emptyTree.ID())

	ident := object.Identity{
		Name:  "Author",
		Email: "author@example.test",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("initial\n"),
	})
	if err != nil {
		panic(err)
	}
	rawCommit, err := object.ReadAll(ctx, commit)
	if err != nil {
		panic(err)
	}
	lazyCommit, err := object.NewLazyObject(commit.ID(), object.KindCommit, object.NewBytesContent(rawCommit), nil)
	if err != nil {
		panic(err)
	}
	store.objects[commit.ID()] = lazyCommit
	store.scanOrder = append(store.scanOrder, commit.ID())

	opts := commitgraph.DefaultWriteOptions()
	opts.ChangedPaths = commitgraph.ChangedPathsEnabled
	res, err := commitgraph.Build(ctx, store, nil, opts)
	if err != nil {
		panic(err)
	}

	reader, err := commitgraph.WrapReader(store, res.File, commitgraph.DefaultReaderOptions())
	if err != nil {
		panic(err)
	}
	obj, err := reader.Object(ctx, commit.ID())
	if err != nil {
		panic(err)
	}
	sec, ok, err := reader.CommitterTime(ctx, obj.ID())
	if err != nil {
		panic(err)
	}
	fmt.Printf("commits=%d accelerated=%v time=%d\n", res.File.NumCommits(), ok, sec)
	// Output:
	// commits=1 accelerated=true time=1700000000
}

func ExampleInspectBytes() {
	ctx := context.Background()
	store := newExampleObjectStore(object.SHA1)

	emptyTree, _ := object.NewTree(ctx, object.SHA1, nil)
	rawTree, _ := object.ReadAll(ctx, emptyTree)
	lazyTree, _ := object.NewLazyObject(emptyTree.ID(), object.KindTree, object.NewBytesContent(rawTree), nil)
	store.objects[emptyTree.ID()] = lazyTree
	store.scanOrder = append(store.scanOrder, emptyTree.ID())

	ident := object.Identity{
		Name:  "Author",
		Email: "author@example.test",
		When:  object.RecordedTime{Seconds: 1_700_000_100, OffsetMinutes: 0},
	}
	commit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("inspect\n"),
	})
	rawCommit, _ := object.ReadAll(ctx, commit)
	lazyCommit, _ := object.NewLazyObject(commit.ID(), object.KindCommit, object.NewBytesContent(rawCommit), nil)
	store.objects[commit.ID()] = lazyCommit
	store.scanOrder = append(store.scanOrder, commit.ID())

	res, err := commitgraph.Build(ctx, store, nil, commitgraph.DefaultWriteOptions())
	if err != nil {
		panic(err)
	}

	report := commitgraph.InspectBytes(res.Bytes)
	fmt.Printf("version=%d checksum_valid=%v records=%d\n", report.Version, report.ChecksumValid, len(report.Records))
	// Output:
	// version=1 checksum_valid=true records=1
}
