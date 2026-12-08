package gc_test

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
)

type exampleGCStore struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func (s *exampleGCStore) Format() object.Format { return s.format }

func (s *exampleGCStore) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := s.objs[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (s *exampleGCStore) Each(_ context.Context, fn func(object.ID) error) error {
	ids := slices.Collect(maps.Keys(s.objs))
	object.SortIDs(ids)
	for _, id := range ids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *exampleGCStore) Delete(_ context.Context, ids ...object.ID) error {
	for _, id := range ids {
		delete(s.objs, id)
	}
	return nil
}

func ExampleCollect() {
	ctx := context.Background()
	kept, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("reachable\n"))
	if err != nil {
		panic(err)
	}
	unreachable, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("orphan\n"))
	if err != nil {
		panic(err)
	}
	store := &exampleGCStore{
		format: object.SHA1,
		objs:   map[object.ID]object.Object{kept.ID(): kept, unreachable.ID(): unreachable},
	}

	opts := gc.DefaultCollectOptions()
	opts.RootSources = []gc.RootSource{gc.StaticRoots(kept.ID())}
	res, err := gc.Collect(ctx, store, opts)
	if err != nil {
		panic(err)
	}
	fmt.Printf("retained=%d removed=%d keptRemains=%v\n", len(res.RetainedIDs), len(res.RemovedIDs), res.RetainedIDs[0] == kept.ID())
	// Output:
	// retained=1 removed=1 keptRemains=true
}
