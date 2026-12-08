package multi_test

import (
	"context"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
)

type sliceTier struct {
	format object.Format
	objs   []object.Object
}

func (t sliceTier) Format() object.Format { return t.format }

func (t sliceTier) Has(_ context.Context, id object.ID) (bool, error) {
	return slices.ContainsFunc(t.objs, func(o object.Object) bool { return o.ID() == id }), nil
}

func (t sliceTier) Object(_ context.Context, id object.ID) (object.Object, error) {
	for _, o := range t.objs {
		if o.ID() == id {
			return o, nil
		}
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (t sliceTier) ResolvePrefix(ctx context.Context, prefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, t.format, 0, prefix)
	if err != nil {
		return object.ID{}, err
	}
	for _, o := range t.objs {
		if object.MatchesPrefix(o.ID(), norm) {
			return o.ID(), nil
		}
	}
	return object.ID{}, &object.MissingObjectError{}
}

func (t sliceTier) Each(_ context.Context, fn func(object.ID) error) error {
	for _, o := range t.objs {
		if err := fn(o.ID()); err != nil {
			return err
		}
	}
	return nil
}

func ExampleNewDynamicUnion() {
	ctx := context.Background()
	localBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("local\n"))
	altBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alternate\n"))

	union, err := multi.NewDynamicUnion(object.SHA1, multi.StaticTiers(
		multi.LocalTier(sliceTier{format: object.SHA1, objs: []object.Object{localBlob}}),
		multi.ExternalTier(sliceTier{format: object.SHA1, objs: []object.Object{altBlob}}),
	), multi.DefaultUnionOptions())
	if err != nil {
		panic(err)
	}

	hasLocal, _ := union.HasLocal(ctx, altBlob.ID())
	hasAny, _ := union.Has(ctx, altBlob.ID())
	alts := multi.ParseAlternates(multi.FormatAlternates([]string{"../shared/objects", "#odd/objects"}))
	fmt.Printf("hasLocal=%v hasAny=%v alternates=%q\n", hasLocal, hasAny, alts)
	// Output:
	// hasLocal=false hasAny=true alternates=["../shared/objects" "#odd/objects"]
}
