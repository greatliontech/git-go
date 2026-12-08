package opt

import (
	"fmt"
	"slices"
)

// Slice holds an immutable optional slice of elements of type T whose zero
// value is unset, distinguishing an explicit empty slice ([SliceOf] with nil or
// empty input) from an unspecified option ([UnsetSlice]) without pointer fields
// or shared backing-array aliasing.
type Slice[T any] struct {
	s   []T
	set bool
}

// SliceOf returns a set [Slice] holding a cloned copy of s (including nil/empty
// slices).
func SliceOf[T any](s []T) Slice[T] {
	return Slice[T]{s: slices.Clone(s), set: true}
}

// UnsetSlice returns an unset [Slice] of element type T.
func UnsetSlice[T any]() Slice[T] {
	return Slice[T]{}
}

// IsSet reports whether o holds an explicit slice override.
func (o Slice[T]) IsSet() bool {
	return o.set
}

// Get returns a defensive copy of o's slice and true when set, or (nil, false)
// when unset.
func (o Slice[T]) Get() ([]T, bool) {
	if !o.set {
		return nil, false
	}
	return slices.Clone(o.s), true
}

// ValueOr returns a defensive copy of o's slice when set, or a defensive copy
// of fallback when unset.
func (o Slice[T]) ValueOr(fallback []T) []T {
	if o.set {
		return slices.Clone(o.s)
	}
	return slices.Clone(fallback)
}

// Len returns the number of elements in o when set, or 0 when unset.
func (o Slice[T]) Len() int {
	return len(o.s)
}

// String formats o's slice when set, or "<unset>" when unset.
func (o Slice[T]) String() string {
	if !o.set {
		return "<unset>"
	}
	return fmt.Sprint(o.s)
}
