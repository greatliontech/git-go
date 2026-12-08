package bisect_test

import (
	"context"
	"errors"
	"testing"

	pbisect "github.com/greatliontech/git-go/porcelain/bisect"
	revbisect "github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorsNilGuardsIsAndUnwrap(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-outcomes", "REQ-bisect-cancel")

	var nilInv *pbisect.InvalidOptionsError
	if nilInv.Error() != pbisect.ErrInvalidOptions.Error() || nilInv.Is(pbisect.ErrInvalidOptions) || nilInv.Unwrap() != nil {
		t.Fatalf("nil InvalidOptionsError violated contract")
	}

	var nilPre *pbisect.PreconditionError
	if nilPre.Error() != pbisect.ErrPrecondition.Error() || nilPre.Is(pbisect.ErrPrecondition) || nilPre.Unwrap() != nil {
		t.Fatalf("nil PreconditionError violated contract")
	}

	var nilCanc *pbisect.CanceledError
	if nilCanc.Error() != "<nil>" || nilCanc.Unwrap() != nil {
		t.Fatalf("nil CanceledError violated contract")
	}

	sentinel := errors.New("underlying")
	inv := &pbisect.InvalidOptionsError{
		Operation: "Start",
		Option:    "Terms",
		Value:     "bad",
		Reason:    "invalid",
		Cause:     sentinel,
	}
	if !errors.Is(inv, pbisect.ErrInvalidOptions) || !errors.Is(inv, revbisect.ErrInvalidOptions) || !errors.Is(inv, sentinel) {
		t.Fatalf("InvalidOptionsError matching failed: %v", inv)
	}

	pre := &pbisect.PreconditionError{
		Operation: "Next",
		Rule:      "active-bisect",
		Reason:    "no bisection in progress",
		Cause:     sentinel,
	}
	if !errors.Is(pre, pbisect.ErrPrecondition) || !errors.Is(pre, sentinel) {
		t.Fatalf("PreconditionError matching failed: %v", pre)
	}

	canc := &pbisect.CanceledError{
		Operation: "Run",
		Cause:     context.Canceled,
	}
	if !errors.Is(canc, context.Canceled) {
		t.Fatalf("CanceledError did not unwrap context.Canceled")
	}
}
