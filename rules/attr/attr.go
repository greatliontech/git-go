// Package attr implements Git's four-state path attribute model, attribute file
// and blob parsing, attribute macro ("[attr]<name>") expansion, explicit
// rule-source composition, builtin_objectmode evaluation, and narrow attribute
// lookup capabilities.
//
// [NewRuleSet] recognizes statically immutable in-memory rule sources
// ([BytesTreeSource] and [NewBytesSource]) so compiled attribute lists are
// reused across queries without per-query reparsing, caches all sources when
// [Options.CacheSources] is true, and attaches a per-query index snapshot cache
// only when a live index-backed [TreeSource] or index is configured.
package attr

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/greatliontech/git-go/worktree"
)

// Mode classifies an attribute state or attribute predicate requirement.
type Mode uint8

const (
	// Unspecified represents an unspecified attribute (!ATTR or absent).
	Unspecified Mode = iota
	// Set represents a set boolean attribute (ATTR).
	Set
	// Unset represents an unset boolean attribute (-ATTR).
	Unset
	// Value represents a string-valued attribute (ATTR=VALUE).
	Value
)

// String returns a human-readable name for m.
func (m Mode) String() string {
	switch m {
	case Unspecified:
		return "unspecified"
	case Set:
		return "set"
	case Unset:
		return "unset"
	case Value:
		return "value"
	default:
		return fmt.Sprintf("Mode(%d)", uint8(m))
	}
}

// Valid reports whether m is one of [Unspecified], [Set], [Unset], or [Value].
func (m Mode) Valid() bool {
	return m <= Value
}

// State represents the resolved four-state value of an attribute for a path.
//
// Its fields are unexported so invalid combinations (such as an out-of-range
// Mode or a non-empty value when Mode != Value) are unrepresentable. The zero
// value is [UnspecifiedState].
type State struct {
	mode  Mode
	value string
}

// UnspecifiedState returns a [State] for an unspecified attribute (!ATTR or absent).
func UnspecifiedState() State { return State{} }

// SetState returns a [State] for a set boolean attribute (ATTR).
func SetState() State { return State{mode: Set} }

// UnsetState returns a [State] for an unset boolean attribute (-ATTR).
func UnsetState() State { return State{mode: Unset} }

// ValueState returns a [State] for an attribute with the given byte-string value.
func ValueState(val string) State { return State{mode: Value, value: val} }

// Mode returns s's attribute mode.
func (s State) Mode() Mode { return s.mode }

// Value returns s's string value when s.Mode() == [Value], or "" otherwise.
func (s State) Value() string { return s.value }

// String returns a human-readable representation of s.
func (s State) String() string {
	if s.mode == Value {
		return fmt.Sprintf("value(%q)", s.value)
	}
	return s.mode.String()
}

// IsValidName reports whether name is a valid Git attribute name (non-empty,
// does not start with '-', and consists solely of ASCII [-A-Za-z0-9_.] bytes).
func IsValidName(name string) bool {
	if len(name) == 0 || name[0] == '-' {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_') {
			return false
		}
	}
	return true
}

// Reader resolves requested attribute names for a root-relative path without
// coupling callers to a specific attribute rule storage layer.
type Reader interface {
	CheckAttrs(ctx context.Context, path string, names []string) ([]State, error)
}

// ReaderFunc adapts an ordinary function to [Reader].
type ReaderFunc func(ctx context.Context, path string, names []string) ([]State, error)

// CheckAttrs implements [Reader].
func (f ReaderFunc) CheckAttrs(ctx context.Context, path string, names []string) ([]State, error) {
	if ctx == nil {
		panic("attr: nil context.Context in ReaderFunc.CheckAttrs is misuse")
	}
	if err := worktree.ValidatePath(path, false); err != nil {
		return nil, err
	}
	for _, n := range names {
		if !IsValidName(n) {
			return nil, &InvalidNameError{Name: n}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		var attrName string
		if len(names) > 0 {
			attrName = names[0]
		}
		return nil, &UnavailableError{
			Path:   path,
			Attr:   attrName,
			Detail: "attribute lookup requires a supplied attr.Reader",
		}
	}
	return f(ctx, path, names)
}

// EmptyReader returns a [Reader] representing an available empty attribute rule
// set that answers [UnspecifiedState] for every requested attribute.
func EmptyReader() Reader {
	return ReaderFunc(func(ctx context.Context, _ string, names []string) ([]State, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return make([]State, len(names)), nil
	})
}

// MapReader returns an in-memory [Reader] backed by a deep clone of rules
// (root-relative path -> attribute name -> [State]). Missing paths or
// unmentioned attributes answer [UnspecifiedState].
func MapReader(rules map[string]map[string]State) Reader {
	var cloned map[string]map[string]State
	if len(rules) > 0 {
		cloned = make(map[string]map[string]State, len(rules))
		for path, pathAttrs := range rules {
			if len(pathAttrs) > 0 {
				cloned[path] = maps.Clone(pathAttrs)
			}
		}
	}
	return ReaderFunc(func(ctx context.Context, path string, names []string) ([]State, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out := make([]State, len(names))
		pathAttrs := cloned[path]
		for i, name := range names {
			if st, ok := pathAttrs[name]; ok {
				out[i] = st
			}
		}
		return out, nil
	})
}

// Check resolves names on path using reader, enforcing outside-root,
// invalid-name, and cancellation precedence while normalizing missing-reader,
// underlying-reader, and answer-count errors into [*UnavailableError].
func Check(ctx context.Context, reader Reader, path string, names ...string) ([]State, error) {
	if ctx == nil {
		panic("attr: nil context.Context in Check is misuse")
	}
	if err := worktree.ValidatePath(path, false); err != nil {
		return nil, err
	}
	for _, n := range names {
		if !IsValidName(n) {
			return nil, &InvalidNameError{Name: n}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, nil
	}
	if reader == nil {
		return nil, &UnavailableError{
			Path:   path,
			Attr:   names[0],
			Detail: "attribute lookup requires a supplied attr.Reader",
		}
	}
	firstName := names[0]
	reqCount := len(names)
	states, err := reader.CheckAttrs(ctx, path, slices.Clone(names))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
			return nil, err
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
		}
		if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalidName) || errors.Is(err, worktree.ErrOutsideRoot) {
			return nil, err
		}
		return nil, &UnavailableError{
			Path:   path,
			Attr:   firstName,
			Detail: "attribute reader failed",
			Err:    err,
		}
	}
	if len(states) != reqCount {
		return nil, &UnavailableError{
			Path:   path,
			Attr:   firstName,
			Detail: fmt.Sprintf("attribute reader returned %d answers for %d requested attributes", len(states), reqCount),
		}
	}
	return states, nil
}

// QueryOptional queries reader (when non-nil) for name on path, returning
// [UnspecifiedState] when reader is nil or delegating to [Check] otherwise.
func QueryOptional(ctx context.Context, reader Reader, path, name string) (State, error) {
	if ctx == nil {
		panic("attr: nil context.Context in QueryOptional is misuse")
	}
	if err := worktree.ValidatePath(path, false); err != nil {
		return UnspecifiedState(), err
	}
	if !IsValidName(name) {
		return UnspecifiedState(), &InvalidNameError{Name: name}
	}
	if err := ctx.Err(); err != nil {
		return UnspecifiedState(), err
	}
	if reader == nil {
		return UnspecifiedState(), nil
	}
	states, err := Check(ctx, reader, path, name)
	if err != nil {
		return UnspecifiedState(), err
	}
	return states[0], nil
}
