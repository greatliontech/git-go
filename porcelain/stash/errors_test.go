package stash_test

import (
	"context"
	"errors"
	"io"
	"testing"

	porcstash "github.com/greatliontech/git-go/porcelain/stash"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestStashErrorsAndEventSinkContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-stash-outcomes",
		"REQ-stash-errors",
		"REQ-stash-precedence",
		"REQ-stash-record",
	)

	for _, k := range []porcstash.ErrorKind{
		porcstash.ErrInvalidOptions,
		porcstash.ErrInvalidStash,
		porcstash.ErrPreconditionFailed,
		porcstash.ErrSelectionEmpty,
	} {
		if k.Error() == "" {
			t.Fatalf("empty Error() for %v", k)
		}
	}
	if porcstash.ErrorKind("").String() != "porcelain/stash: unknown error" {
		t.Fatalf("unexpected ErrorKind(\"\"): %q", porcstash.ErrorKind("").String())
	}

	var nilOpt *porcstash.InvalidOptionsError
	if nilOpt.Kind() != "" || nilOpt.Error() != porcstash.ErrInvalidOptions.Error() || nilOpt.Unwrap() != nil || errors.Is(nilOpt, porcstash.ErrInvalidOptions) {
		t.Fatal("nil InvalidOptionsError receiver check failed")
	}
	optErr := &porcstash.InvalidOptionsError{Operation: "Push", Option: "UntrackedMode", Value: "99", Reason: "bad", Cause: io.EOF}
	if optErr.Kind() != porcstash.ErrInvalidOptions || !errors.Is(optErr, porcstash.ErrInvalidOptions) || !errors.Is(optErr, io.EOF) || optErr.Error() == "" {
		t.Fatalf("InvalidOptionsError matching failed: %v", optErr)
	}

	var nilSt *porcstash.InvalidStashError
	if nilSt.Kind() != "" || nilSt.Error() != porcstash.ErrInvalidStash.Error() || nilSt.Unwrap() != nil || errors.Is(nilSt, porcstash.ErrInvalidStash) {
		t.Fatal("nil InvalidStashError receiver check failed")
	}
	stErr := &porcstash.InvalidStashError{Operation: "Export", Check: "parents", Reason: "need 2..3", Cause: io.EOF}
	if stErr.Kind() != porcstash.ErrInvalidStash || !errors.Is(stErr, porcstash.ErrInvalidStash) || !errors.Is(stErr, worktree.ErrInvalidStash) || !errors.Is(stErr, io.EOF) {
		t.Fatalf("InvalidStashError matching failed: %v", stErr)
	}

	var nilPre *porcstash.PreconditionFailedError
	if nilPre.Kind() != "" || nilPre.Error() != porcstash.ErrPreconditionFailed.Error() || nilPre.Unwrap() != nil || errors.Is(nilPre, porcstash.ErrPreconditionFailed) {
		t.Fatal("nil PreconditionFailedError receiver check failed")
	}
	preErr := &porcstash.PreconditionFailedError{Operation: "Drop", Check: "stack", Subject: "HEAD", Reason: "not on stack", Cause: io.EOF}
	if preErr.Kind() != porcstash.ErrPreconditionFailed || !errors.Is(preErr, porcstash.ErrPreconditionFailed) || !errors.Is(preErr, worktree.ErrStashPreconditionFailed) || !errors.Is(preErr, io.EOF) {
		t.Fatalf("PreconditionFailedError matching failed: %v", preErr)
	}

	var nilEmp *porcstash.SelectionEmptyError
	if nilEmp.Kind() != "" || nilEmp.Error() != porcstash.ErrSelectionEmpty.Error() || nilEmp.Unwrap() != nil || errors.Is(nilEmp, porcstash.ErrSelectionEmpty) {
		t.Fatal("nil SelectionEmptyError receiver check failed")
	}
	empErr := &porcstash.SelectionEmptyError{Operation: "Push", Reason: "no hunks selected", Cause: io.EOF}
	if empErr.Kind() != porcstash.ErrSelectionEmpty || !errors.Is(empErr, porcstash.ErrSelectionEmpty) || !errors.Is(empErr, worktree.ErrStashSelectionEmpty) || !errors.Is(empErr, io.EOF) {
		t.Fatalf("SelectionEmptyError matching failed: %v", empErr)
	}

	var nilPhase *porcstash.PhaseFailureError
	if nilPhase.Error() == "" || nilPhase.Unwrap() != nil {
		t.Fatal("nil PhaseFailureError receiver check failed")
	}
	phErr := &porcstash.PhaseFailureError{Operation: "Pop", Phase: "drop", Cause: io.ErrClosedPipe}
	if !errors.Is(phErr, io.ErrClosedPipe) || phErr.Error() == "" {
		t.Fatalf("PhaseFailureError matching failed: %v", phErr)
	}

	if !porcstash.StepCompleted.Valid() || !porcstash.StepFailed.Valid() || porcstash.StepStatus(0).Valid() {
		t.Fatal("StepStatus.Valid mismatch")
	}
	if !porcstash.EventNotice.Valid() || !porcstash.EventStep.Valid() || porcstash.EventKind(0).Valid() {
		t.Fatal("EventKind.Valid mismatch")
	}

	var nilSink porcstash.EventSinkFunc
	nilSink.OnEvent(context.Background(), porcstash.Event{Operation: "Push", Kind: porcstash.EventStep})

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		var nilCtx context.Context
		nilSink.OnEvent(nilCtx, porcstash.Event{})
	}()
	if !panicked {
		t.Fatal("EventSinkFunc.OnEvent(nil, ...) did not panic")
	}
}
