package opt

import "fmt"

// Val holds an optional plain value of type T whose zero value is unset.
//
// Because both fields are unexported, it is structurally impossible to
// construct a [Val] carrying a value without marking it set. An instantiated
// Val[T] is comparable whenever T is comparable.
type Val[T any] struct {
	v   T
	set bool
}

// Of returns a set [Val] holding v (including the zero value of T).
func Of[T any](v T) Val[T] {
	return Val[T]{v: v, set: true}
}

// Unset returns an unset [Val] of type T.
func Unset[T any]() Val[T] {
	return Val[T]{}
}

// FromCond returns Of(v) when ok is true and Unset[T]() otherwise.
func FromCond[T any](v T, ok bool) Val[T] {
	if !ok {
		return Val[T]{}
	}
	return Val[T]{v: v, set: true}
}

// IsSet reports whether o holds an explicit value.
func (o Val[T]) IsSet() bool {
	return o.set
}

// Get returns (v, true) when o is set and (zero, false) when unset.
func (o Val[T]) Get() (val T, ok bool) {
	return o.v, o.set
}

// ValueOr returns o's value when set, or fallback when unset.
func (o Val[T]) ValueOr(fallback T) T {
	if o.set {
		return o.v
	}
	return fallback
}

// ValueOrZero returns o's value when set, or the zero value of T when unset.
func (o Val[T]) ValueOrZero() T {
	return o.v
}

// String formats o's value when set, or "<unset>" when unset.
func (o Val[T]) String() string {
	if !o.set {
		return "<unset>"
	}
	return fmt.Sprint(o.v)
}
