package worktree_test

import (
	"context"
	"errors"
	"io"
	"testing"

	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorsAndEventSinkContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-outcomes",
		"REQ-porcelain-precedence",
		"REQ-porcelain-results",
		"REQ-porcelain-events",
	)

	if porcwt.ErrInvalidOptions.Error() == "" || porcwt.ErrPreconditionFailed.Error() == "" {
		t.Fatal("ErrorKind labels must be non-empty")
	}
	if porcwt.ErrorKind("custom").String() != "custom" {
		t.Fatalf("unexpected custom ErrorKind string: %q", porcwt.ErrorKind("custom").String())
	}

	var nilInv *porcwt.InvalidOptionsError
	if nilInv.Error() != porcwt.ErrInvalidOptions.Error() || nilInv.Unwrap() != nil || errors.Is(nilInv, porcwt.ErrInvalidOptions) || nilInv.Kind() != "" {
		t.Fatal("nil InvalidOptionsError receiver did not guard cleanly")
	}
	inv := &porcwt.InvalidOptionsError{
		Operation: "Switch",
		Option:    "Mode",
		Value:     "bad",
		Reason:    "unknown mode",
		Cause:     io.EOF,
	}
	if inv.Kind() != porcwt.ErrInvalidOptions || !errors.Is(inv, porcwt.ErrInvalidOptions) || !errors.Is(inv, io.EOF) || inv.Error() == "" {
		t.Fatalf("InvalidOptionsError matching failed: %v", inv)
	}

	var nilPre *porcwt.PreconditionFailedError
	if nilPre.Error() != porcwt.ErrPreconditionFailed.Error() || nilPre.Unwrap() != nil || errors.Is(nilPre, porcwt.ErrPreconditionFailed) || nilPre.Kind() != "" {
		t.Fatal("nil PreconditionFailedError receiver did not guard cleanly")
	}
	pre := &porcwt.PreconditionFailedError{
		Operation: "Reset",
		Check:     "no-merge-head",
		Subject:   "HEAD",
		Reason:    "merge in progress",
		Cause:     io.ErrUnexpectedEOF,
	}
	if pre.Kind() != porcwt.ErrPreconditionFailed || !errors.Is(pre, porcwt.ErrPreconditionFailed) || !errors.Is(pre, io.ErrUnexpectedEOF) || pre.Error() == "" {
		t.Fatalf("PreconditionFailedError matching failed: %v", pre)
	}

	var nilPhase *porcwt.PhaseFailureError
	if nilPhase.Error() == "" || nilPhase.Unwrap() != nil {
		t.Fatal("nil PhaseFailureError receiver did not guard cleanly")
	}
	ph := &porcwt.PhaseFailureError{
		Operation:    "Clean",
		Phase:        "remove-untracked",
		AppliedPaths: []string{"a.tmp"},
		Steps:        []porcwt.StepRecord{{Phase: "select", Target: "worktree", Status: porcwt.StepCompleted}},
		Cause:        io.ErrClosedPipe,
	}
	if !errors.Is(ph, io.ErrClosedPipe) || ph.Error() == "" {
		t.Fatalf("PhaseFailureError matching failed: %v", ph)
	}

	if !porcwt.StepCompleted.Valid() || !porcwt.StepFailed.Valid() || porcwt.StepStatus(0).Valid() {
		t.Fatal("StepStatus.Valid mismatch")
	}
	if porcwt.StepCompleted.String() != "completed" || porcwt.StepFailed.String() != "failed" || porcwt.StepStatus(99).String() != "StepStatus(99)" {
		t.Fatal("StepStatus.String mismatch")
	}
	if !porcwt.EventNotice.Valid() || !porcwt.EventStep.Valid() || porcwt.EventKind(0).Valid() {
		t.Fatal("EventKind.Valid mismatch")
	}
	if porcwt.EventNotice.String() != "notice" || porcwt.EventStep.String() != "step" || porcwt.EventKind(99).String() != "EventKind(99)" {
		t.Fatal("EventKind.String mismatch")
	}

	// Nil EventSinkFunc must be a safe no-op for non-nil ctx and panic on nil ctx.
	var nilSink porcwt.EventSinkFunc
	nilSink.OnEvent(context.Background(), porcwt.Event{Operation: "Switch", Kind: porcwt.EventStep})

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		var nilCtx context.Context
		nilSink.OnEvent(nilCtx, porcwt.Event{})
	}()
	if !panicked {
		t.Fatal("EventSinkFunc.OnEvent(nil, ...) did not panic")
	}
}
