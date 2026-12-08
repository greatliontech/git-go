// Package opt provides zero-allocation, comparable, plain-value optional and
// tri-state option primitives ([Toggle] and [Val]) for option and override
// structures where an explicit false, zero, or empty value must be
// distinguished from unset without pointer fields or paired Has* booleans.
package opt

import "fmt"

// Toggle represents a plain-value tri-state boolean option whose zero value is
// [ToggleUnset].
type Toggle uint8

const (
	// ToggleUnset leaves the option unspecified so defaults or lower-precedence
	// layers apply.
	ToggleUnset Toggle = iota
	// ToggleFalse explicitly selects false.
	ToggleFalse
	// ToggleTrue explicitly selects true.
	ToggleTrue
)

// ToggleOf returns [ToggleTrue] when v is true and [ToggleFalse] otherwise.
func ToggleOf(v bool) Toggle {
	if v {
		return ToggleTrue
	}
	return ToggleFalse
}

// Valid reports whether t is [ToggleUnset], [ToggleFalse], or [ToggleTrue].
func (t Toggle) Valid() bool {
	return t <= ToggleTrue
}

// IsSet reports whether t explicitly specifies false or true.
func (t Toggle) IsSet() bool {
	return t == ToggleFalse || t == ToggleTrue
}

// IsTrue reports whether t is [ToggleTrue].
func (t Toggle) IsTrue() bool {
	return t == ToggleTrue
}

// IsFalse reports whether t is [ToggleFalse].
func (t Toggle) IsFalse() bool {
	return t == ToggleFalse
}

// Get returns (true, true) for [ToggleTrue], (false, true) for [ToggleFalse],
// and (false, false) when unset or invalid.
func (t Toggle) Get() (val, ok bool) {
	switch t {
	case ToggleFalse:
		return false, true
	case ToggleTrue:
		return true, true
	default:
		return false, false
	}
}

// Resolve returns t's explicit boolean value when set, or fallback otherwise.
func (t Toggle) Resolve(fallback bool) bool {
	if val, ok := t.Get(); ok {
		return val
	}
	return fallback
}

// String returns "unset", "false", "true", or "Toggle(<n>)" for out-of-range
// values.
func (t Toggle) String() string {
	switch t {
	case ToggleUnset:
		return "unset"
	case ToggleFalse:
		return "false"
	case ToggleTrue:
		return "true"
	default:
		return fmt.Sprintf("Toggle(%d)", uint8(t))
	}
}
