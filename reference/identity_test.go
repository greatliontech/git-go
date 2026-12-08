package reference_test

import (
	"strings"
	"testing"

	"github.com/greatliontech/git-go/reference"
)

func TestStoreIDEqualityDistinctnessAndUncomparablePanic(t *testing.T) {
	t.Parallel()

	var zero reference.StoreID
	if zero.IsSet() {
		t.Fatal("expected zero StoreID.IsSet() == false")
	}

	id1 := reference.NewStoreID()
	id2 := reference.NewStoreID()
	if !id1.IsSet() || !id2.IsSet() {
		t.Fatal("expected NewStoreID().IsSet() == true")
	}
	if id1 == id2 {
		t.Fatal("expected distinct NewStoreID() values not to compare equal")
	}
	cp1 := id1
	if cp1 != id1 {
		t.Fatal("expected copied StoreID to compare equal")
	}

	type canonKey struct {
		root string
	}
	fromA1 := reference.StoreIDFrom(canonKey{root: "/repo/.git"})
	fromA2 := reference.StoreIDFrom(canonKey{root: "/repo/.git"})
	fromB := reference.StoreIDFrom(canonKey{root: "/other/.git"})
	if !fromA1.IsSet() || fromA1 != fromA2 {
		t.Fatalf("StoreIDFrom equal keys = (%v, %v), want equal set IDs", fromA1, fromA2)
	}
	if fromA1 == fromB || fromA1 == id1 {
		t.Fatal("expected distinct StoreIDFrom keys not to collide")
	}

	ptrA := new(int)
	ptrB := new(int)
	if reference.StoreIDFrom(ptrA) != reference.StoreIDFrom(ptrA) {
		t.Fatal("expected identical pointer keys to produce equal StoreIDs")
	}
	if reference.StoreIDFrom(ptrA) == reference.StoreIDFrom(ptrB) {
		t.Fatal("expected distinct pointer keys to produce distinct StoreIDs")
	}

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{
			name: "nil any",
			fn:   func() { _ = reference.StoreIDFrom[any](nil) },
		},
		{
			name: "slice in any",
			fn:   func() { _ = reference.StoreIDFrom[any]([]int{1}) },
		},
		{
			name: "struct wrapping slice in any",
			fn:   func() { _ = reference.StoreIDFrom(struct{ v any }{v: []int{1}}) },
		},
	} {
		func() {
			defer func() {
				rec := recover()
				if rec == nil || !strings.Contains(rec.(string), "misuse") {
					t.Fatalf("%s: expected misuse panic, got %v", tc.name, rec)
				}
			}()
			tc.fn()
		}()
	}
}
