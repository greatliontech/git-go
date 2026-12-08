package index

import (
	"bytes"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
)

func TestCustomExtensionModel(t *testing.T) {
	t.Parallel()

	var nilIdx *Index
	if err := nilIdx.SetExtension([4]byte{'C', 'U', 'S', 'T'}, []byte("x")); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("nilIdx.SetExtension = %v, want ErrInvalidOption", err)
	}
	if p, ok := nilIdx.Extension([4]byte{'C', 'U', 'S', 'T'}); ok || p != nil {
		t.Fatalf("nilIdx.Extension = (%v, %v), want (nil, false)", p, ok)
	}
	if nilIdx.DeleteExtension([4]byte{'C', 'U', 'S', 'T'}) {
		t.Fatal("nilIdx.DeleteExtension returned true")
	}
	if nilIdx.Extensions() != nil {
		t.Fatal("nilIdx.Extensions() != nil")
	}

	idx := New(object.SHA1)
	for _, bad := range [][4]byte{
		{},
		{'T', 'R', 'E', 'E'},
		{'R', 'E', 'U', 'C'},
		{'l', 'i', 'n', 'k'},
		{'s', 'd', 'i', 'r'},
		{'U', 'N', 'T', 'R'},
		{'F', 'S', 'M', 'N'},
		{'E', 'O', 'I', 'E'},
		{'I', 'E', 'O', 'T'},
	} {
		if err := idx.SetExtension(bad, []byte("x")); !errors.Is(err, ErrInvalidOption) {
			t.Fatalf("SetExtension(%q) = %v, want ErrInvalidOption", string(bad[:]), err)
		}
	}

	optSig := [4]byte{'C', 'U', 'S', 'T'}
	reqSig := [4]byte{'c', 'u', 's', 't'}
	if err := idx.SetExtension(reqSig, []byte("req-v1")); err != nil {
		t.Fatalf("SetExtension(cust): %v", err)
	}
	if err := idx.SetExtension(optSig, []byte("opt-v1")); err != nil {
		t.Fatalf("SetExtension(CUST): %v", err)
	}

	// Extensions() returns sorted ascending signature order ('CUST' < 'cust') and defensive copies.
	all := idx.Extensions()
	if len(all) != 2 || all[0].Signature != optSig || all[1].Signature != reqSig {
		t.Fatalf("Extensions() = %+v", all)
	}
	gotOpt, ok := idx.Extension(optSig)
	if !ok || !bytes.Equal(gotOpt, []byte("opt-v1")) {
		t.Fatalf("Extension(CUST) = (%q, %v)", gotOpt, ok)
	}
	gotOpt[0] = 'X'
	gotOptAgain, _ := idx.Extension(optSig)
	if !bytes.Equal(gotOptAgain, []byte("opt-v1")) {
		t.Fatalf("Extension payload aliased caller slice: %q", gotOptAgain)
	}

	cloned := idx.Clone()
	if !cloned.DeleteExtension(optSig) || cloned.DeleteExtension(optSig) {
		t.Fatal("DeleteExtension on clone behaved unexpectedly")
	}
	if _, stillPresent := idx.Extension(optSig); !stillPresent {
		t.Fatal("DeleteExtension on clone mutated original Index")
	}
}
