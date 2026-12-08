package object

import (
	"reflect"
	"unique"
)

// StoreID is an opaque, immutable, unconditionally comparable identity token
// representing a physical or in-memory object store instance.
type StoreID struct {
	h unique.Handle[any]
}

// NewStoreID allocates a fresh StoreID distinct from every other StoreID.
func NewStoreID() StoreID {
	return StoreID{h: unique.Make[any](new(byte))}
}

// StoreIDFrom derives a deterministic StoreID from a comparable key (such as a
// canonical path struct or shared-state pointer). StoreIDFrom panics if key is
// nil or dynamically uncomparable (for example, an interface or struct field
// holding a slice, map, or function).
func StoreIDFrom[T comparable](key T) StoreID {
	var v any = key
	if v == nil || !reflect.ValueOf(v).Comparable() {
		panic("object: nil or dynamically uncomparable key in StoreIDFrom is misuse")
	}
	return StoreID{h: unique.Make[any](v)}
}

// IsSet reports whether id is non-zero.
func (id StoreID) IsSet() bool {
	return id != StoreID{}
}
