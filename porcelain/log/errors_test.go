package log_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	porclog "github.com/greatliontech/git-go/porcelain/log"
)

func TestErrorsAndEventSinkContracts(t *testing.T) {
	t.Parallel()

	var nilInv *porclog.InvalidOptionsError
	if nilInv.Kind() != "" || nilInv.Error() == "" || nilInv.Unwrap() != nil || errors.Is(nilInv, porclog.ErrInvalidOptions) {
		t.Fatalf("unexpected nil InvalidOptionsError behavior")
	}

	var nilPre *porclog.PreconditionFailedError
	if nilPre.Kind() != "" || nilPre.Error() == "" || nilPre.Unwrap() != nil || errors.Is(nilPre, porclog.ErrPreconditionFailed) {
		t.Fatalf("unexpected nil PreconditionFailedError behavior")
	}

	if porclog.ErrorKind("").Error() == "" {
		t.Fatalf("expected non-empty zero ErrorKind.Error()")
	}

	cause := errors.New("underlying")
	inv := &porclog.InvalidOptionsError{
		Operation: "Log",
		Option:    "DiffMerges",
		Value:     "cc",
		Reason:    "unsupported",
		Cause:     cause,
	}
	if inv.Kind() != porclog.ErrInvalidOptions || !errors.Is(inv, porclog.ErrInvalidOptions) || !errors.Is(inv, cause) || !strings.Contains(inv.Error(), "DiffMerges") {
		t.Fatalf("unexpected InvalidOptionsError: %v", inv)
	}

	pre := &porclog.PreconditionFailedError{
		Operation: "Log",
		Check:     "conflict-head",
		Subject:   "MERGE_HEAD",
		Reason:    "absent",
		Cause:     cause,
	}
	if pre.Kind() != porclog.ErrPreconditionFailed || !errors.Is(pre, porclog.ErrPreconditionFailed) || !errors.Is(pre, cause) || !strings.Contains(pre.Error(), "MERGE_HEAD") {
		t.Fatalf("unexpected PreconditionFailedError: %v", pre)
	}

	if !porclog.EventNotice.Valid() || porclog.EventKind(99).Valid() || porclog.EventNotice.String() != "notice" {
		t.Fatalf("unexpected EventKind behavior")
	}

	var nilSink porclog.EventSinkFunc
	nilSink.OnEvent(context.Background(), porclog.Event{Kind: porclog.EventNotice, Message: "noop"})

	var events []porclog.Event
	sink := porclog.EventSinkFunc(func(_ context.Context, ev porclog.Event) {
		events = append(events, ev)
	})
	sink.OnEvent(context.Background(), porclog.Event{Operation: "Log", Phase: "reflog", Kind: porclog.EventNotice, Message: "pruned"})
	if len(events) != 1 || events[0].Message != "pruned" {
		t.Fatalf("unexpected recorded events: %+v", events)
	}

	defer func() {
		if recover() == nil {
			t.Fatalf("expected EventSinkFunc.OnEvent(nil, ...) to panic")
		}
	}()
	var nilCtx context.Context
	nilSink.OnEvent(nilCtx, porclog.Event{})
}
