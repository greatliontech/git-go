package diff_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
	porcdiff "github.com/greatliontech/git-go/porcelain/diff"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorsAndEventSinkContracts(t *testing.T) {
	t.Parallel()

	var nilInv *porcdiff.InvalidOptionsError
	if nilInv.Error() != "<nil>" || nilInv.Unwrap() != nil || errors.Is(nilInv, porcdiff.ErrInvalidOptions) || nilInv.Kind() != "" {
		t.Fatalf("unexpected nil InvalidOptionsError behavior")
	}

	var nilPre *porcdiff.PreconditionFailedError
	if nilPre.Error() != "<nil>" || nilPre.Unwrap() != nil || errors.Is(nilPre, porcdiff.ErrPreconditionFailed) || nilPre.Kind() != "" {
		t.Fatalf("unexpected nil PreconditionFailedError behavior")
	}

	cause := errors.New("root cause")
	inv := &porcdiff.InvalidOptionsError{
		Operation: "Diff",
		Option:    "CompareStage",
		Value:     "9",
		Reason:    "out of range",
		Cause:     cause,
	}
	if !errors.Is(inv, porcdiff.ErrInvalidOptions) || !errors.Is(inv, cause) {
		t.Fatalf("InvalidOptionsError must match ErrInvalidOptions and unwrap Cause")
	}
	if !strings.Contains(inv.Error(), "CompareStage") || !strings.Contains(inv.Error(), `"9"`) {
		t.Fatalf("unexpected InvalidOptionsError text: %q", inv.Error())
	}

	invNoVal := &porcdiff.InvalidOptionsError{
		Operation: "Diff",
		Option:    "MergeBase",
		Reason:    "incompatible",
	}
	if !strings.Contains(invNoVal.Error(), "MergeBase") {
		t.Fatalf("unexpected InvalidOptionsError text without value: %q", invNoVal.Error())
	}

	invOpOnly := &porcdiff.InvalidOptionsError{
		Operation: "NoIndex",
		Reason:    "bad input",
	}
	if !strings.Contains(invOpOnly.Error(), "NoIndex") {
		t.Fatalf("unexpected InvalidOptionsError text without option: %q", invOpOnly.Error())
	}

	pre := &porcdiff.PreconditionFailedError{
		Operation: "Diff",
		Check:     "merge-base",
		Refs:      []string{"a", "b"},
		Reason:    "no merge base found",
		Cause:     cause,
	}
	if pre.Kind() != porcdiff.ErrPreconditionFailed || !errors.Is(pre, porcdiff.ErrPreconditionFailed) || !errors.Is(pre, cause) {
		t.Fatalf("PreconditionFailedError must report Kind, match ErrPreconditionFailed, and unwrap Cause")
	}
	if !strings.Contains(pre.Error(), "merge-base") {
		t.Fatalf("unexpected PreconditionFailedError text: %q", pre.Error())
	}

	if porcdiff.ErrInvalidOptions.Error() == "" || porcdiff.ErrPreconditionFailed.Error() == "" || porcdiff.ErrorKind("custom").String() != "custom" {
		t.Fatalf("unexpected ErrorKind strings")
	}
	if porcdiff.EventNotice.String() != "notice" || porcdiff.EventKind(99).String() == "" {
		t.Fatalf("unexpected EventKind strings")
	}
	if !porcdiff.EventNotice.Valid() || porcdiff.EventKind(0).Valid() || porcdiff.EventKind(99).Valid() {
		t.Fatalf("unexpected EventKind.Valid() behavior")
	}

	// Nil EventSinkFunc is a safe no-op on valid ctx and panics on nil ctx.
	var nilSink porcdiff.EventSinkFunc
	nilSink.OnEvent(context.Background(), porcdiff.Event{Kind: porcdiff.EventNotice, Message: "ok"})

	var got []porcdiff.Event
	sink := porcdiff.EventSinkFunc(func(_ context.Context, ev porcdiff.Event) {
		got = append(got, ev)
	})
	sink.OnEvent(context.Background(), porcdiff.Event{Operation: "Diff", Phase: "merge-base", Kind: porcdiff.EventNotice, Message: "m"})
	if len(got) != 1 || got[0].Message != "m" {
		t.Fatalf("unexpected recorded events: %+v", got)
	}

	defer func() {
		if recover() == nil {
			t.Fatalf("expected EventSinkFunc.OnEvent(nil, ...) to panic")
		}
	}()
	var nilCtx context.Context
	nilSink.OnEvent(nilCtx, porcdiff.Event{})
}

func TestCheckErrorsAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-outcomes",
		"REQ-patch-kinds",
		"REQ-patch-check-inputs",
	)

	wsCause := &whitespace.InvalidRuleError{
		Option: "whitespace",
		Value:  "tabwidth=0",
		Reason: "tabwidth must be in 1..63",
	}

	invWithCause := &porcdiff.InvalidOptionsError{
		Operation: "CheckWhitespace",
		Option:    "CheckOptions.DefaultRule",
		Value:     "tabwidth=0",
		Reason:    wsCause.Error(),
		Cause:     wsCause,
	}
	if invWithCause.Kind() != porcdiff.ErrInvalidOptions {
		t.Fatalf("Kind() = %q, want %q", invWithCause.Kind(), porcdiff.ErrInvalidOptions)
	}
	if !errors.Is(invWithCause, porcdiff.ErrInvalidOptions) || !errors.Is(invWithCause, whitespace.ErrInvalidRule) {
		t.Fatalf("InvalidOptionsError with whitespace Cause must match ErrInvalidOptions and whitespace.ErrInvalidRule")
	}
	if invWithCause.Unwrap() != wsCause {
		t.Fatalf("Unwrap() = %v, want wsCause", invWithCause.Unwrap())
	}
	if !strings.Contains(invWithCause.Error(), "CheckOptions.DefaultRule") || !strings.Contains(invWithCause.Error(), "tabwidth=0") {
		t.Fatalf("unexpected Error(): %q", invWithCause.Error())
	}

	invNoValWithCause := &porcdiff.InvalidOptionsError{
		Operation: "CheckWhitespace",
		Option:    "CheckOptions.DefaultRule",
		Reason:    "mutually exclusive",
		Cause:     wsCause,
	}
	if !strings.Contains(invNoValWithCause.Error(), "CheckOptions.DefaultRule: mutually exclusive:") {
		t.Fatalf("unexpected Error(): %q", invNoValWithCause.Error())
	}

	invNoCause := &porcdiff.InvalidOptionsError{
		Operation: "CheckWhitespace",
		Option:    "CheckOptions.ConflictMarkerSize",
		Value:     "-1",
		Reason:    "conflict marker size must be non-negative",
	}
	if invNoCause.Unwrap() != nil {
		t.Fatalf("Unwrap() = %v, want nil", invNoCause.Unwrap())
	}
	if !errors.Is(invNoCause, porcdiff.ErrInvalidOptions) {
		t.Fatalf("expected errors.Is(invNoCause, ErrInvalidOptions)")
	}
	if errors.Is(invNoCause, whitespace.ErrInvalidRule) || errors.Is(invNoCause, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("InvalidOptionsError without Cause must not match other sentinels")
	}
	if !strings.Contains(invNoCause.Error(), "-1") {
		t.Fatalf("unexpected Error(): %q", invNoCause.Error())
	}

	invOptOnly := &porcdiff.InvalidOptionsError{
		Option: "content_source",
		Reason: "missing reader",
	}
	if !strings.Contains(invOptOnly.Error(), "content_source: missing reader") {
		t.Fatalf("unexpected Error(): %q", invOptOnly.Error())
	}

	var nilInv *porcdiff.InvalidOptionsError
	if nilInv.Error() != "<nil>" || nilInv.Unwrap() != nil || nilInv.Is(porcdiff.ErrInvalidOptions) || nilInv.Kind() != "" {
		t.Fatalf("unexpected nil InvalidOptionsError behavior: Error=%q Unwrap=%v Kind=%q",
			nilInv.Error(), nilInv.Unwrap(), nilInv.Kind())
	}

	sentinels := []error{
		porcdiff.ErrInvalidOptions,
		whitespace.ErrInvalidRule,
		diff.ErrInvalidComparisonOptions,
		diff.ErrCapabilityUnavailable,
		content.ErrInvalidPattern,
		driver.ErrDiffDriverFailed,
		driver.ErrProgramRefused,
		lines.ErrInvalidLineOptions,
		attr.ErrUnavailable,
		object.ErrFormatMismatch,
		object.ErrInvalidLookupArgument,
	}
	for i := range sentinels {
		for j := range sentinels {
			if i == j {
				continue
			}
			if errors.Is(sentinels[i], sentinels[j]) {
				t.Fatalf("sentinel[%d] (%v) falsely matches sentinel[%d] (%v)", i, sentinels[i], j, sentinels[j])
			}
		}
	}
}

func TestRapidInvalidOptionsErrorProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-kinds")

	rapid.Check(t, func(rt *rapid.T) {
		op := rapid.StringMatching(`[a-zA-Z]{0,12}`).Draw(rt, "op")
		opt := rapid.StringMatching(`[a-zA-Z0-9._]{1,16}`).Draw(rt, "opt")
		val := rapid.StringMatching(`[a-zA-Z0-9_-]{0,12}`).Draw(rt, "val")
		reason := rapid.StringMatching(`[a-z ]{1,20}`).Draw(rt, "reason")
		withCause := rapid.Bool().Draw(rt, "withCause")

		var cause error
		if withCause {
			cause = errors.New("inner")
		}
		err := &porcdiff.InvalidOptionsError{
			Operation: op,
			Option:    opt,
			Value:     val,
			Reason:    reason,
			Cause:     cause,
		}
		if err.Kind() != porcdiff.ErrInvalidOptions {
			rt.Fatalf("Kind() = %q", err.Kind())
		}
		if !errors.Is(err, porcdiff.ErrInvalidOptions) {
			rt.Fatalf("errors.Is(err, ErrInvalidOptions) = false")
		}
		if withCause && !errors.Is(err, cause) {
			rt.Fatalf("errors.Is(err, cause) = false")
		}
		if !withCause && err.Unwrap() != nil {
			rt.Fatalf("Unwrap() = %v, want nil", err.Unwrap())
		}
		if !strings.Contains(err.Error(), opt) || !strings.Contains(err.Error(), reason) {
			rt.Fatalf("Error() %q missing option %q or reason %q", err.Error(), opt, reason)
		}
	})
}
