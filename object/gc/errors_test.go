package gc_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object/gc"
)

func TestGCErrors(t *testing.T) {
	t.Parallel()

	inv := &gc.InvalidOptionsError{Option: "Store", Reason: "nil"}
	if !errors.Is(inv, gc.ErrInvalidOptions) || !strings.Contains(inv.Error(), "Store") {
		t.Fatalf("InvalidOptionsError = %q", inv.Error())
	}

	refWithReason := &gc.RemovalRefusedError{Subject: "deadbeef", Reason: "precious"}
	if !errors.Is(refWithReason, gc.ErrRemovalRefused) || !strings.Contains(refWithReason.Error(), "precious") {
		t.Fatalf("RemovalRefusedError(with reason) = %q", refWithReason.Error())
	}

	refNoReason := &gc.RemovalRefusedError{Subject: "deadbeef"}
	if !errors.Is(refNoReason, gc.ErrRemovalRefused) || refNoReason.Error() != `removal refused for "deadbeef"` {
		t.Fatalf("RemovalRefusedError(no reason) = %q", refNoReason.Error())
	}

	var nilInv *gc.InvalidOptionsError
	var nilRef *gc.RemovalRefusedError
	if nilInv.Error() == "" || nilInv.Is(gc.ErrInvalidOptions) {
		t.Fatalf("typed-nil InvalidOptionsError misbehaved")
	}
	if nilRef.Error() == "" || nilRef.Is(gc.ErrRemovalRefused) {
		t.Fatalf("typed-nil RemovalRefusedError misbehaved")
	}

	sentinels := []error{
		gc.ErrInvalidOptions,
		gc.ErrRemovalRefused,
	}
	for i, a := range sentinels {
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Fatalf("sentinel %v falsely matched %v", a, b)
			}
		}
	}
}
