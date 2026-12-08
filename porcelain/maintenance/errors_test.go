package maintenance_test

import (
	"errors"
	"github.com/greatliontech/stipulator/stipulate"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/porcelain/maintenance"
)

func TestErrorSentinelsAndTypedErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-plan-failure",
		"REQ-maintenance-run-stop",
		"REQ-maintenance-outcomes",
		"REQ-integrity-lost-found-endings",
	)

	if got := maintenance.ErrorKind("").Error(); got != "maintenance: error" {
		t.Fatalf("empty ErrorKind.Error() = %q", got)
	}
	if got := maintenance.ErrInvalidOptions.Error(); got != "maintenance: invalid options" {
		t.Fatalf("ErrInvalidOptions.Error() = %q", got)
	}

	var nilInv *maintenance.InvalidOptionsError
	if nilInv.Error() != "<nil>" || nilInv.Kind() != "" || nilInv.Unwrap() != nil || nilInv.Is(maintenance.ErrInvalidOptions) {
		t.Fatalf("nil InvalidOptionsError methods misbehaved")
	}

	var nilPrec *maintenance.PreconditionFailedError
	if nilPrec.Error() != "<nil>" || nilPrec.Kind() != "" || nilPrec.Unwrap() != nil || nilPrec.Is(maintenance.ErrPreconditionFailed) {
		t.Fatalf("nil PreconditionFailedError methods misbehaved")
	}

	var nilHook *maintenance.HookRefusedError
	if nilHook.Error() != "<nil>" || nilHook.Kind() != "" || nilHook.Unwrap() != nil || nilHook.Is(maintenance.ErrHookRefused) {
		t.Fatalf("nil HookRefusedError methods misbehaved")
	}

	var nilPlan *maintenance.PlanError
	if nilPlan.Error() != "<nil>" || nilPlan.Unwrap() != nil {
		t.Fatalf("nil PlanError methods misbehaved")
	}

	var nilRun *maintenance.PartialRunError
	if nilRun.Error() != "<nil>" || nilRun.Unwrap() != nil {
		t.Fatalf("nil PartialRunError methods misbehaved")
	}

	var nilLF *maintenance.LostFoundError
	if nilLF.Error() != "<nil>" || nilLF.Unwrap() != nil {
		t.Fatalf("nil LostFoundError methods misbehaved")
	}

	rootCause := errors.New("underlying cause")

	inv := &maintenance.InvalidOptionsError{
		Operation: "Run",
		Option:    "Schedule",
		Value:     "yearly",
		Reason:    "unrecognized schedule",
		Cause:     rootCause,
	}
	if !errors.Is(inv, maintenance.ErrInvalidOptions) || !errors.Is(inv, rootCause) || inv.Kind() != maintenance.ErrInvalidOptions {
		t.Fatalf("InvalidOptionsError matching failed: %v", inv)
	}
	if !strings.Contains(inv.Error(), "Schedule=yearly") {
		t.Fatalf("InvalidOptionsError.Error() = %q", inv.Error())
	}
	invCauseOnly := &maintenance.InvalidOptionsError{Operation: "Plan", Cause: rootCause}
	if !strings.Contains(invCauseOnly.Error(), "underlying cause") {
		t.Fatalf("invCauseOnly.Error() = %q", invCauseOnly.Error())
	}

	prec := &maintenance.PreconditionFailedError{
		Operation: "Unregister",
		Check:     "registered-repository",
		Subject:   "/tmp/repo",
		Reason:    "not registered",
		Cause:     rootCause,
	}
	if !errors.Is(prec, maintenance.ErrPreconditionFailed) || !errors.Is(prec, rootCause) || prec.Kind() != maintenance.ErrPreconditionFailed {
		t.Fatalf("PreconditionFailedError matching failed: %v", prec)
	}
	if !strings.Contains(prec.Error(), "/tmp/repo") {
		t.Fatalf("PreconditionFailedError.Error() = %q", prec.Error())
	}

	hr := &maintenance.HookRefusedError{
		Task:     maintenance.TaskGC,
		Phase:    maintenance.PhaseForeground,
		ExitCode: 2,
		Cause:    rootCause,
	}
	if !errors.Is(hr, maintenance.ErrHookRefused) || !errors.Is(hr, rootCause) || hr.Kind() != maintenance.ErrHookRefused {
		t.Fatalf("HookRefusedError matching failed: %v", hr)
	}
	if !strings.Contains(hr.Error(), "exit code 2") {
		t.Fatalf("HookRefusedError.Error() = %q", hr.Error())
	}
	hrReason := &maintenance.HookRefusedError{
		Task:   maintenance.TaskGC,
		Phase:  maintenance.PhaseBackground,
		Reason: "battery low",
	}
	if !strings.Contains(hrReason.Error(), "battery low") {
		t.Fatalf("hrReason.Error() = %q", hrReason.Error())
	}

	pe := &maintenance.PlanError{Task: maintenance.TaskLooseObjects, Cause: rootCause}
	if !errors.Is(pe, rootCause) || !strings.Contains(pe.Error(), "loose-objects") {
		t.Fatalf("PlanError failed: %v", pe)
	}
	peNoCause := &maintenance.PlanError{Task: maintenance.TaskGC}
	if !strings.Contains(peNoCause.Error(), "gc") {
		t.Fatalf("peNoCause.Error() = %q", peNoCause.Error())
	}

	pre := &maintenance.PartialRunError{FailedTask: maintenance.TaskRepack, Phase: maintenance.PhaseBackground, Cause: rootCause}
	if !errors.Is(pre, rootCause) || !strings.Contains(pre.Error(), "repack") {
		t.Fatalf("PartialRunError failed: %v", pre)
	}
	preNoCause := &maintenance.PartialRunError{FailedTask: maintenance.TaskRepack, Phase: maintenance.PhaseBackground}
	if !strings.Contains(preNoCause.Error(), "stopped") {
		t.Fatalf("preNoCause.Error() = %q", preNoCause.Error())
	}

	lfe := &maintenance.LostFoundError{Path: "lost-found/other/abc", Cause: rootCause}
	if !errors.Is(lfe, rootCause) || !strings.Contains(lfe.Error(), "lost-found/other/abc") {
		t.Fatalf("LostFoundError failed: %v", lfe)
	}
	lfeNoPath := &maintenance.LostFoundError{Cause: rootCause}
	if !strings.Contains(lfeNoPath.Error(), "underlying cause") {
		t.Fatalf("lfeNoPath.Error() = %q", lfeNoPath.Error())
	}
	lfeBare := &maintenance.LostFoundError{}
	if lfeBare.Error() != "maintenance: lost-found failed" {
		t.Fatalf("lfeBare.Error() = %q", lfeBare.Error())
	}
}
