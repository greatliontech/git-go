package reference

import (
	"github.com/greatliontech/git-go/object"
)

// ValueKind classifies a stored reference value.
type ValueKind uint8

const (
	// ValueInvalid is the unset zero-value [ValueKind].
	ValueInvalid ValueKind = 0
	// ValueDirect indicates a [Value] holding a direct [object.ID].
	ValueDirect ValueKind = 1
	// ValueSymbolic indicates a [Value] holding a symbolic target [Name].
	ValueSymbolic ValueKind = 2
)

// Value is an immutable reference target: either a Direct non-zero [object.ID]
// (with optional cached peeled ID) or a Symbolic target [Name].
type Value struct {
	kind   ValueKind
	id     object.ID
	peeled object.ID
	target Name
}

// NewDirect constructs a Direct reference Value holding a non-null object.ID.
func NewDirect(id object.ID) (Value, error) {
	if !id.IsSet() || id.IsNull() {
		return Value{}, &InvalidNewValueError{Reason: "direct reference requires non-zero object ID"}
	}
	return Value{kind: ValueDirect, id: id}, nil
}

// NewDirectPeeled constructs a Direct reference Value with an optional non-null peeled object.ID.
func NewDirectPeeled(id, peeled object.ID) (Value, error) {
	v, err := NewDirect(id)
	if err != nil {
		return Value{}, err
	}
	if peeled.IsSet() {
		if peeled.IsNull() || peeled.Format() != id.Format() {
			return Value{}, &InvalidNewValueError{Reason: "invalid peeled object ID"}
		}
		v.peeled = peeled
	}
	return v, nil
}

// MustDirect is like [NewDirect] but panics if id is unset or null.
func MustDirect(id object.ID) Value {
	v, err := NewDirect(id)
	if err != nil {
		panic(err)
	}
	return v
}

// NewSymbolic constructs a Symbolic reference Value targeting target.
// target must satisfy wire-framing invariants ([NewName]).
func NewSymbolic(target Name) (Value, error) {
	if _, err := NewName(target.String()); err != nil {
		return Value{}, &InvalidNewValueError{Reason: "symbolic target fails wire framing"}
	}
	return Value{kind: ValueSymbolic, target: target}, nil
}

// MustSymbolic is like [NewSymbolic] but panics if target fails wire framing.
func MustSymbolic(target Name) Value {
	v, err := NewSymbolic(target)
	if err != nil {
		panic(err)
	}
	return v
}

// Kind returns the classification of v.
func (v Value) Kind() ValueKind { return v.kind }

// IsZero reports whether v is unset.
func (v Value) IsZero() bool { return v.kind == ValueInvalid }

// IsDirect reports whether v holds a direct object ID.
func (v Value) IsDirect() bool { return v.kind == ValueDirect }

// IsSymbolic reports whether v holds a symbolic reference target.
func (v Value) IsSymbolic() bool { return v.kind == ValueSymbolic }

// TargetID returns the direct object ID when v is direct, or the zero ID otherwise.
func (v Value) TargetID() object.ID { return v.id }

// Target returns the symbolic target name when v is symbolic, or the zero Name otherwise.
func (v Value) Target() Name { return v.target }

// PeeledID returns the cached peeled object ID and true when v is direct and carries a peeled ID.
func (v Value) PeeledID() (object.ID, bool) {
	if v.kind == ValueDirect && v.peeled.IsSet() {
		return v.peeled, true
	}
	return object.ID{}, false
}

// String formats v for diagnostic display.
func (v Value) String() string {
	switch v.kind {
	case ValueDirect:
		return v.id.String()
	case ValueSymbolic:
		return "ref: " + v.target.String()
	default:
		return "<unset>"
	}
}

// Ref represents one entry yielded by [Scanner.Each] or [PeeledScanner.EachPeeled],
// either a valid reference with its Value or a broken reference with its raw name
// and diagnostic evidence. PeelCertified reports whether the storage backend
// guarantees that Value's peeled status is complete without opening the target
// object (either Value carries a PeeledID or the target was verified at pack/write
// time not to peel to another object, such as an unshadowed packed-refs entry
// under the fully-peeled header trait).
type Ref struct {
	Name          string
	ValidName     Name
	Value         Value
	PeelCertified bool
	Broken        bool
	BrokenDetail  string
	RawBytes      []byte
}

// NullID returns format's all-zero object ID, or an unset ID if format is invalid.
func NullID(format object.Format) object.ID {
	id, _ := format.NullID()
	return id
}
