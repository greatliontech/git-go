package multi_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object/multi"
)

func TestAlternateConflictError(t *testing.T) {
	t.Parallel()

	var nilErr *multi.AlternateConflictError
	if nilErr.Error() != multi.ErrAlternateConflict.Error() {
		t.Fatalf("nil.Error() = %q, want %q", nilErr.Error(), multi.ErrAlternateConflict.Error())
	}
	if errors.Is(nilErr, multi.ErrAlternateConflict) {
		t.Fatal("typed-nil *AlternateConflictError falsely matched ErrAlternateConflict")
	}

	err := &multi.AlternateConflictError{
		Path:      "objects/info/alternates",
		Expected:  []string{"/a"},
		Actual:    []string{"/b"},
		Offending: "/b",
		Reason:    "changed concurrently",
	}
	if !errors.Is(err, multi.ErrAlternateConflict) {
		t.Fatalf("errors.Is(%v, ErrAlternateConflict) = false", err)
	}
	if !strings.Contains(err.Error(), "objects/info/alternates") || !strings.Contains(err.Error(), "changed concurrently") {
		t.Fatalf("unexpected Error(): %q", err.Error())
	}
}
