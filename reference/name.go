package reference

import "strings"

// Name is a reference name value; use [NewName] for wire-framed validation or
// [RawName] to pass unvalidated input to operations that report invalid names
// ahead of other checks.
type Name struct {
	raw string
}

// RawName wraps raw bytes as a Name without upfront validation.
func RawName(raw string) Name { return Name{raw: raw} }

// NewName constructs a wire-framed Name, rejecting empty strings and NUL, LF, or CR bytes.
func NewName(raw string) (Name, error) {
	if raw == "" {
		return Name{}, &InvalidNameError{Name: raw, Reason: "empty reference name"}
	}
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case 0, '\n', '\r':
			return Name{}, &InvalidNameError{Name: raw, Reason: "contains NUL, LF, or CR"}
		}
	}
	return Name{raw: raw}, nil
}

// MustNewName is like [NewName] but panics if raw fails wire framing.
func MustNewName(raw string) Name {
	n, err := NewName(raw)
	if err != nil {
		panic(err)
	}
	return n
}

// String returns the raw byte string of n.
func (n Name) String() string { return n.raw }

// IsZero reports whether n is the zero-value Name.
func (n Name) IsZero() bool { return n.raw == "" }

// Compare orders a and b byte-by-byte as unsigned values.
func Compare(a, b Name) int { return strings.Compare(a.raw, b.raw) }
