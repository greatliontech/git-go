package promisor_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
)

type examplePromisorBase struct {
	format   object.Format
	objs     map[object.ID]object.Object
	promised map[object.ID]object.ID
}

func (s *examplePromisorBase) Format() object.Format { return s.format }

func (s *examplePromisorBase) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := s.objs[id]; ok {
		return obj, nil
	}
	if srcID, ok := s.promised[id]; ok {
		return nil, &promisor.PromisedError{ID: id, SourceID: srcID}
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (s *examplePromisorBase) IsPromised(_ context.Context, id object.ID) (object.ID, bool, error) {
	srcID, ok := s.promised[id]
	return srcID, ok, nil
}

func ExampleNewReader() {
	ctx := context.Background()
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hydrated payload\n"))
	if err != nil {
		panic(err)
	}
	commitID, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")

	base := &examplePromisorBase{
		format:   object.SHA1,
		objs:     map[object.ID]object.Object{},
		promised: map[object.ID]object.ID{blob.ID(): commitID},
	}
	reader := promisor.NewReader(base, promisor.FetcherFunc(func(_ context.Context, ids ...object.ID) error {
		for _, id := range ids {
			if id == blob.ID() {
				base.objs[id] = blob
				delete(base.promised, id)
			}
		}
		return nil
	}))

	_, promisedBefore, _ := promisor.IsPromised(ctx, reader, blob.ID())
	obj, err := reader.Object(ctx, blob.ID())
	if err != nil {
		panic(err)
	}
	data, _ := object.ReadAll(ctx, obj)
	fmt.Printf("promisedBefore=%v kind=%s data=%q\n", promisedBefore, obj.Kind(), string(data))
	// Output:
	// promisedBefore=true kind=blob data="hydrated payload\n"
}
