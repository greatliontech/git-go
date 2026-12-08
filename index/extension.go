package index

import (
	"bytes"
	"fmt"
	"slices"
)

// CustomExtension holds a non-reserved 4-byte index extension signature and its
// raw payload bytes carried across [*Index] operations and `DIRC` encoding.
type CustomExtension struct {
	Signature [4]byte
	Payload   []byte
}

// IsReservedExtensionSignature reports whether sig is zero or names one of the
// built-in structural or derived `DIRC` extension signatures (`TREE`, `REUC`,
// `link`, `sdir`, `UNTR`, `FSMN`, `EOIE`, `IEOT`).
func IsReservedExtensionSignature(sig [4]byte) bool {
	switch sig {
	case [4]byte{},
		[4]byte{'T', 'R', 'E', 'E'},
		[4]byte{'R', 'E', 'U', 'C'},
		[4]byte{'l', 'i', 'n', 'k'},
		[4]byte{'s', 'd', 'i', 'r'},
		[4]byte{'U', 'N', 'T', 'R'},
		[4]byte{'F', 'S', 'M', 'N'},
		[4]byte{'E', 'O', 'I', 'E'},
		[4]byte{'I', 'E', 'O', 'T'}:
		return true
	default:
		return false
	}
}

func cloneCustomExtensions(src []CustomExtension) []CustomExtension {
	if len(src) == 0 {
		return nil
	}
	out := make([]CustomExtension, len(src))
	for i, e := range src {
		out[i] = CustomExtension{
			Signature: e.Signature,
			Payload:   bytes.Clone(e.Payload),
		}
	}
	return out
}

// SetExtension attaches or replaces a custom 4-byte extension record on idx.
// Built-in structural and derived `DIRC` signatures (`TREE`, `REUC`, `link`,
// `sdir`, `UNTR`, `FSMN`, `EOIE`, `IEOT`) and the zero signature are rejected
// with [*InvalidOptionError].
func (idx *Index) SetExtension(sig [4]byte, payload []byte) error {
	if idx == nil {
		return &InvalidOptionError{Field: "Index", Reason: "nil Index in SetExtension"}
	}
	if IsReservedExtensionSignature(sig) {
		return &InvalidOptionError{
			Field:  "Signature",
			Reason: fmt.Sprintf("extension signature %q is zero or reserved for built-in index mechanics", string(sig[:])),
		}
	}
	cloned := bytes.Clone(payload)
	if cloned == nil && payload != nil {
		cloned = []byte{}
	}
	pos, found := slices.BinarySearchFunc(idx.customExtensions, sig, func(e CustomExtension, target [4]byte) int {
		return bytes.Compare(e.Signature[:], target[:])
	})
	rec := CustomExtension{Signature: sig, Payload: cloned}
	if found {
		idx.customExtensions[pos] = rec
	} else {
		idx.customExtensions = slices.Insert(idx.customExtensions, pos, rec)
	}
	return nil
}

// Extension returns a defensive copy of the custom extension payload stored
// under sig on idx, if present.
func (idx *Index) Extension(sig [4]byte) ([]byte, bool) {
	if idx == nil || len(idx.customExtensions) == 0 {
		return nil, false
	}
	pos, found := slices.BinarySearchFunc(idx.customExtensions, sig, func(e CustomExtension, target [4]byte) int {
		return bytes.Compare(e.Signature[:], target[:])
	})
	if !found {
		return nil, false
	}
	p := idx.customExtensions[pos].Payload
	if p == nil {
		return nil, true
	}
	out := make([]byte, len(p))
	copy(out, p)
	return out, true
}

// DeleteExtension removes the custom extension stored under sig on idx and
// reports whether an entry was removed.
func (idx *Index) DeleteExtension(sig [4]byte) bool {
	if idx == nil || len(idx.customExtensions) == 0 {
		return false
	}
	pos, found := slices.BinarySearchFunc(idx.customExtensions, sig, func(e CustomExtension, target [4]byte) int {
		return bytes.Compare(e.Signature[:], target[:])
	})
	if !found {
		return false
	}
	idx.customExtensions = slices.Delete(idx.customExtensions, pos, pos+1)
	return true
}

// Extensions returns a deep copy of all custom 4-byte extensions attached to
// idx in ascending signature order.
func (idx *Index) Extensions() []CustomExtension {
	if idx == nil {
		return nil
	}
	return cloneCustomExtensions(idx.customExtensions)
}
