package refs_test

import (
	"context"
	"errors"
	"io"
	"testing"

	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorsAndEventSink(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-outcomes",
		"REQ-porcelain-precedence",
		"REQ-porcelain-events",
		"REQ-porcelain-results",
	)

	var nilInv *porcrefs.InvalidOptionsError
	if nilInv.Kind() != "" || nilInv.Error() == "" || nilInv.Unwrap() != nil || errors.Is(nilInv, porcrefs.ErrInvalidOptions) {
		t.Fatalf("nil InvalidOptionsError methods misbehaved")
	}
	inv := &porcrefs.InvalidOptionsError{
		Operation: "CreateBranch",
		Option:    "Name",
		Value:     "-bad",
		Reason:    "starts with dash",
		Cause:     io.EOF,
	}
	if inv.Kind() != porcrefs.ErrInvalidOptions || !errors.Is(inv, porcrefs.ErrInvalidOptions) || !errors.Is(inv, io.EOF) || inv.Error() == "" {
		t.Fatalf("InvalidOptionsError = %v", inv)
	}

	var nilPre *porcrefs.PreconditionFailedError
	if nilPre.Kind() != "" || nilPre.Error() == "" || nilPre.Unwrap() != nil || errors.Is(nilPre, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("nil PreconditionFailedError methods misbehaved")
	}
	pre := &porcrefs.PreconditionFailedError{
		Operation: "DeleteBranch",
		Check:     "merged",
		Subject:   "refs/heads/feat",
		Reason:    "not merged",
		Cause:     io.ErrUnexpectedEOF,
	}
	if pre.Kind() != porcrefs.ErrPreconditionFailed || !errors.Is(pre, porcrefs.ErrPreconditionFailed) || !errors.Is(pre, io.ErrUnexpectedEOF) || pre.Error() == "" {
		t.Fatalf("PreconditionFailedError = %v", pre)
	}

	var nilPhase *porcrefs.PhaseFailureError
	if nilPhase.Error() == "" || nilPhase.Unwrap() != nil {
		t.Fatalf("nil PhaseFailureError methods misbehaved")
	}
	pf := &porcrefs.PhaseFailureError{
		Operation: "CreateBranch",
		Phase:     "set-tracking-config",
		Steps:     []porcrefs.StepRecord{{Phase: "update-ref", Target: "refs/heads/feat", Status: porcrefs.StepCompleted}},
		Cause:     io.ErrClosedPipe,
	}
	if !errors.Is(pf, io.ErrClosedPipe) || pf.Error() == "" {
		t.Fatalf("PhaseFailureError = %v", pf)
	}

	var got []porcrefs.Event
	sink := porcrefs.EventSinkFunc(func(_ context.Context, ev porcrefs.Event) {
		got = append(got, ev)
	})
	sink.OnEvent(context.Background(), porcrefs.Event{
		Operation: "CreateBranch",
		Phase:     "update-ref",
		Kind:      porcrefs.EventStep,
		Message:   "done",
	})
	if len(got) != 1 || !got[0].Kind.Valid() || got[0].Kind.String() != "step" {
		t.Fatalf("EventSink got = %+v", got)
	}

	var nilSink porcrefs.EventSinkFunc
	nilSink.OnEvent(context.Background(), porcrefs.Event{})
}
