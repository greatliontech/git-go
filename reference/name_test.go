package reference_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestWireNameFramingAndCapabilities(t *testing.T) {
	t.Parallel()

	// Core Name framing admits custom hierarchies and root names without Git policy whitelists.
	for _, s := range []string{
		"HEAD",
		"MAIN",
		"FOO",
		"channels/stable",
		"tenants/acme/main",
		"refs/heads/main",
		"refs/tags/v1.0.0",
	} {
		n, err := reference.NewName(s)
		if err != nil || n.String() != s {
			t.Fatalf("NewName(%q) = (%v, %v), want wire-valid", s, n, err)
		}
		if got := reference.MustNewName(s); got != n {
			t.Fatalf("MustNewName(%q) = %v, want %v", s, got, n)
		}
	}

	// Empty and NUL/LF/CR-containing strings violate wire framing.
	for _, bad := range []string{"", "a\x00b", "a\nb", "a\rb"} {
		if _, err := reference.NewName(bad); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("NewName(%q) = %v, want ErrInvalidName", bad, err)
		}
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = reference.MustNewName(bad)
		}()
		if !panicked {
			t.Fatalf("MustNewName(%q) did not panic", bad)
		}
	}

	// Unsigned-byte ordering: 'Z' (0x5a) < 'a' (0x61), '-' (0x2d) < '/' (0x2f).
	if reference.Compare(reference.MustNewName("refs/heads/Z"), reference.MustNewName("refs/heads/a")) >= 0 {
		t.Fatal("expected unsigned-byte comparison 'Z' < 'a'")
	}
}

func FuzzReferenceNamesAndValues(f *testing.F) {
	stipulate.Covers(f, "REQ-reference-name-bytes", "REQ-reference-value")

	f.Add("HEAD", "refs/heads/main")
	f.Add("refs/heads/a", "refs/heads/a-1")
	f.Add("//refs///heads//topic", "FETCH_HEAD")
	f.Add("refs/tags/v1.0", "refs/tags/v1.0.lock")

	f.Fuzz(func(t *testing.T, a, b string) {
		na, nb := reference.RawName(a), reference.RawName(b)
		if got, want := reference.Compare(na, nb), strings.Compare(a, b); got != want {
			t.Fatalf("Compare(%q, %q) = %d, want %d", a, b, got, want)
		}
		if reference.Compare(na, na) != 0 || reference.Compare(na, nb) != -reference.Compare(nb, na) {
			t.Fatalf("Compare antisymmetry violated for %q and %q", a, b)
		}

		// NewName enforces wire framing (non-empty, no NUL/LF/CR) without policy whitelists.
		wantWire := a != "" && !strings.ContainsAny(a, "\x00\r\n")
		parsed, err := reference.NewName(a)
		if (err == nil) != wantWire {
			t.Fatalf("NewName(%q) err=%v, wantWire=%v", a, err, wantWire)
		}
		if err != nil && !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("NewName(%q) error = %v, want ErrInvalidName", a, err)
		}
		if err == nil {
			if got := reference.MustNewName(a); got != parsed {
				t.Fatalf("MustNewName(%q) = %v, want %v", a, got, parsed)
			}
			sym, serr := reference.NewSymbolic(parsed)
			if serr != nil || !sym.IsSymbolic() || sym.Target() != parsed {
				t.Fatalf("NewSymbolic(%q) = (%v, %v)", parsed, sym, serr)
			}
		}

		// Value constructors reject unset and null IDs.
		if _, derr := reference.NewDirect(object.ID{}); !errors.Is(derr, reference.ErrInvalidNewValue) {
			t.Fatalf("NewDirect(zero) = %v, want ErrInvalidNewValue", derr)
		}
		if _, derr := reference.NewDirect(reference.NullID(object.SHA1)); !errors.Is(derr, reference.ErrInvalidNewValue) {
			t.Fatalf("NewDirect(null) = %v, want ErrInvalidNewValue", derr)
		}
	})
}
