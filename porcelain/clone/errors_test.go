package clone_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/porcelain/clone"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorsSentinelsUnwrapAndNilSafety(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-outcomes",
		"REQ-porcelain-precedence",
		"REQ-porcelain-clone-compatible-failure",
	)

	if got := clone.ErrorKind("").Error(); got != "clone: error" {
		t.Fatalf("empty ErrorKind.Error() = %q, want %q", got, "clone: error")
	}
	if got := clone.ErrInvalidOptions.Error(); got != "clone: invalid options" {
		t.Fatalf("ErrInvalidOptions.Error() = %q", got)
	}
	if got := clone.ErrPreconditionFailed.Error(); got != "clone: precondition failed" {
		t.Fatalf("ErrPreconditionFailed.Error() = %q", got)
	}

	root := errors.New("underlying cause")

	var nilInv *clone.InvalidOptionsError
	if nilInv.Kind() != "" || nilInv.Error() != "<nil>" || nilInv.Unwrap() != nil || nilInv.Is(clone.ErrInvalidOptions) {
		t.Fatal("nil InvalidOptionsError receiver did not behave safely")
	}
	inv := &clone.InvalidOptionsError{
		Operation: "Clone",
		Option:    "Depth",
		Value:     "-1",
		Reason:    "must be non-negative",
		Cause:     root,
	}
	if inv.Kind() != clone.ErrInvalidOptions || !errors.Is(inv, clone.ErrInvalidOptions) || !errors.Is(inv, root) {
		t.Fatalf("InvalidOptionsError matching failed: %v", inv)
	}
	if !strings.Contains(inv.Error(), "Depth=-1") || !strings.Contains(inv.Error(), "must be non-negative") {
		t.Fatalf("unexpected InvalidOptionsError.Error() = %q", inv.Error())
	}
	invCauseOnly := &clone.InvalidOptionsError{Operation: "Populate", Cause: root}
	if !strings.Contains(invCauseOnly.Error(), root.Error()) {
		t.Fatalf("expected Cause in InvalidOptionsError.Error(), got %q", invCauseOnly.Error())
	}

	var nilPre *clone.PreconditionFailedError
	if nilPre.Kind() != "" || nilPre.Error() != "<nil>" || nilPre.Unwrap() != nil || nilPre.Is(clone.ErrPreconditionFailed) {
		t.Fatal("nil PreconditionFailedError receiver did not behave safely")
	}
	pre := &clone.PreconditionFailedError{
		Operation: "Clone",
		Check:     "reject-shallow",
		Subject:   "origin",
		Reason:    "remote is shallow",
		Cause:     root,
	}
	if pre.Kind() != clone.ErrPreconditionFailed || !errors.Is(pre, clone.ErrPreconditionFailed) || !errors.Is(pre, root) {
		t.Fatalf("PreconditionFailedError matching failed: %v", pre)
	}
	if !strings.Contains(pre.Error(), "[reject-shallow origin]") {
		t.Fatalf("unexpected PreconditionFailedError.Error() = %q", pre.Error())
	}
	preCauseOnly := &clone.PreconditionFailedError{Operation: "Clone", Cause: root}
	if !strings.Contains(preCauseOnly.Error(), root.Error()) {
		t.Fatalf("expected Cause in PreconditionFailedError.Error(), got %q", preCauseOnly.Error())
	}

	var nilCompat *clone.CompatibleCheckoutError
	if nilCompat.Error() != "<nil>" || nilCompat.Unwrap() != nil {
		t.Fatal("nil CompatibleCheckoutError receiver did not behave safely")
	}
	compat := &clone.CompatibleCheckoutError{
		Phase: "checkout",
		Cause: root,
	}
	if !errors.Is(compat, root) || !strings.Contains(compat.Error(), "checkout failed after repository publication") {
		t.Fatalf("unexpected CompatibleCheckoutError: %v", compat)
	}
	compatNoCause := &clone.CompatibleCheckoutError{Phase: "submodules"}
	if compatNoCause.Error() != "clone (submodules failed after repository publication)" {
		t.Fatalf("unexpected CompatibleCheckoutError without cause: %q", compatNoCause.Error())
	}
}
