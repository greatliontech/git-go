package gc_test

import (
	"context"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
)

func TestRootSources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")

	in := []object.ID{id1}
	rs := gc.StaticRoots(in...)
	in[0] = id2
	got, err := rs.Roots(ctx)
	if err != nil || !slices.Equal(got, []object.ID{id1}) {
		t.Fatalf("StaticRoots = (%v, %v), want [%s]", got, err, id1)
	}
	got[0] = id2
	got2, _ := rs.Roots(ctx)
	if !slices.Equal(got2, []object.ID{id1}) {
		t.Fatalf("StaticRoots returned aliased slice: %v", got2)
	}

	store := newMemGCStore(object.SHA1)
	store.promObj = []object.ID{id1}
	store.shallow = []object.ID{id2}

	promRoots, err := gc.PromisorRootSource(store).Roots(ctx)
	if err != nil || !slices.Equal(promRoots, []object.ID{id1}) {
		t.Fatalf("PromisorRootSource = (%v, %v), want [%s]", promRoots, err, id1)
	}
	shallowRoots, err := gc.ShallowRootSource(store).Roots(ctx)
	if err != nil || !slices.Equal(shallowRoots, []object.ID{id2}) {
		t.Fatalf("ShallowRootSource = (%v, %v), want [%s]", shallowRoots, err, id2)
	}
}
