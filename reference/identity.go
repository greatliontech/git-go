package reference

import (
	"reflect"

	"github.com/greatliontech/git-go/object"
)

// StoreID is an opaque, immutable, unconditionally comparable identity token
// representing a physical or in-memory store instance.
type StoreID = object.StoreID

// NewStoreID allocates a fresh StoreID distinct from every other StoreID.
func NewStoreID() StoreID {
	return object.NewStoreID()
}

// StoreIDFrom derives a deterministic StoreID from a comparable key (such as a
// canonical path struct or shared-state pointer). StoreIDFrom panics if key is
// nil or dynamically uncomparable (for example, an interface or struct field
// holding a slice, map, or function).
func StoreIDFrom[T comparable](key T) StoreID {
	var v any = key
	if v == nil || !reflect.ValueOf(v).Comparable() {
		panic("reference: nil or dynamically uncomparable key in StoreIDFrom is misuse")
	}
	return object.StoreIDFrom(key)
}

func fallbackStoreID(v any) StoreID {
	if v == nil || !reflect.ValueOf(v).Comparable() {
		return StoreID{}
	}
	return object.StoreIDFrom(v)
}
