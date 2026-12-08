package gc_test

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
)

type memGCStore struct {
	format  object.Format
	objs    map[object.ID]object.Object
	ages    map[object.ID]time.Time
	shallow []object.ID
	promObj []object.ID
	promIDs []object.ID
}

func newMemGCStore(format object.Format) *memGCStore {
	return &memGCStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
		ages:   make(map[object.ID]time.Time),
	}
}

func (s *memGCStore) Format() object.Format { return s.format }

func (s *memGCStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	obj, ok := s.objs[id]
	if !ok {
		if slices.Contains(s.promIDs, id) {
			return nil, &promisor.PromisedError{ID: id}
		}
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func (s *memGCStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ids := slices.Collect(maps.Keys(s.objs))
	object.SortIDs(ids)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *memGCStore) Delete(ctx context.Context, ids ...object.ID) error {
	for _, id := range ids {
		if err := object.AdmitLookup(ctx, s.format, id); err != nil {
			return err
		}
		delete(s.objs, id)
		delete(s.ages, id)
	}
	return nil
}

func (s *memGCStore) Age(_ context.Context, id object.ID) (time.Time, error) {
	age, ok := s.ages[id]
	if !ok {
		return time.Time{}, &object.MissingObjectError{ID: id}
	}
	return age, nil
}

func (s *memGCStore) ShallowBoundary(_ context.Context) ([]object.ID, error) {
	return slices.Clone(s.shallow), nil
}

func (s *memGCStore) ChangeShallow(_ context.Context, _ shallow.ChangeOptions) (shallow.ChangeResult, error) {
	return shallow.ChangeResult{Boundary: slices.Clone(s.shallow)}, nil
}

func (s *memGCStore) PromisorObjects(_ context.Context) ([]object.ID, error) {
	return slices.Clone(s.promObj), nil
}

func (s *memGCStore) PromisedIDs(_ context.Context) ([]object.ID, error) {
	return slices.Clone(s.promIDs), nil
}

var (
	_ object.Formatter = (*memGCStore)(nil)
	_ object.Reader    = (*memGCStore)(nil)
	_ object.Scanner   = (*memGCStore)(nil)
	_ object.Deleter   = (*memGCStore)(nil)
	_ gc.AgeReader     = (*memGCStore)(nil)
	_ shallow.Store    = (*memGCStore)(nil)
	_ promisor.Source  = (*memGCStore)(nil)
)
