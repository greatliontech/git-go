package gc

import (
	"context"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
)

// RootSource yields reachability root object IDs for garbage collection.
type RootSource interface {
	Roots(ctx context.Context) ([]object.ID, error)
}

// RootSourceFunc adapts an ordinary function to [RootSource].
type RootSourceFunc func(ctx context.Context) ([]object.ID, error)

// Roots invokes f(ctx), or returns (nil, ctx.Err()) when f is nil.
func (f RootSourceFunc) Roots(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("gc: nil context.Context in Roots is misuse")
	}
	if f == nil {
		return nil, ctx.Err()
	}
	return f(ctx)
}

// StaticRoots returns a [RootSource] yielding a defensive copy of ids.
func StaticRoots(ids ...object.ID) RootSource {
	cloned := slices.Clone(ids)
	return RootSourceFunc(func(context.Context) ([]object.ID, error) {
		return slices.Clone(cloned), nil
	})
}

// PromisorRootSource returns a [RootSource] yielding all currently held
// promisor objects of src.
func PromisorRootSource(src promisor.Source) RootSource {
	if src == nil {
		panic("gc: nil PromisorSource in PromisorRootSource is misuse")
	}
	return RootSourceFunc(func(ctx context.Context) ([]object.ID, error) {
		return src.PromisorObjects(ctx)
	})
}

// ShallowRootSource returns a [RootSource] yielding all active shallow boundary
// commits of src.
func ShallowRootSource(src shallow.Source) RootSource {
	if src == nil {
		panic("gc: nil ShallowSource in ShallowRootSource is misuse")
	}
	return RootSourceFunc(func(ctx context.Context) ([]object.ID, error) {
		return src.ShallowBoundary(ctx)
	})
}
