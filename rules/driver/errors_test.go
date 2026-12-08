package driver_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDriverErrorsAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-driver-permission",
		"REQ-patch-driver-failure",
		"REQ-patch-outcomes",
		"REQ-patch-kinds",
	)

	if driver.ErrDiffDriverFailed.String() != driver.ErrDiffDriverFailed.Error() || driver.ErrProgramRefused.String() != driver.ErrProgramRefused.Error() {
		t.Fatalf("ErrorKind.String() mismatch")
	}
	cause := errors.New("process failed")
	drvErrExit := &driver.DiffDriverFailedError{
		Driver:   "custom",
		Program:  "pdf2txt",
		Role:     "textconv",
		Path:     "a.pdf",
		ExitCode: 2,
		HasExit:  true,
	}
	if drvErrExit.Kind() != driver.ErrDiffDriverFailed || !errors.Is(drvErrExit, driver.ErrDiffDriverFailed) {
		t.Fatalf("unexpected DiffDriverFailedError: %+v", drvErrExit)
	}
	if drvErrExit.Unwrap() != driver.ErrDiffDriverFailed {
		t.Fatalf("expected Unwrap() == ErrDiffDriverFailed, got %v", drvErrExit.Unwrap())
	}
	if !strings.Contains(drvErrExit.Error(), "status 2") {
		t.Fatalf("unexpected error string: %q", drvErrExit.Error())
	}

	drvErrCause := &driver.DiffDriverFailedError{
		Driver:  "custom",
		Program: "pdf2txt",
		Role:    "textconv",
		Path:    "a.pdf",
		Cause:   cause,
	}
	if !errors.Is(drvErrCause, cause) || !strings.Contains(drvErrCause.Error(), "process failed") {
		t.Fatalf("unexpected DiffDriverFailedError with cause: %v", drvErrCause)
	}

	refErr := &driver.ProgramRefusedError{
		Program: "pdf2txt",
		Role:    "textconv",
		Path:    "doc.pdf",
	}
	if refErr.Kind() != driver.ErrProgramRefused || !errors.Is(refErr, driver.ErrProgramRefused) {
		t.Fatalf("unexpected ProgramRefusedError: %+v", refErr)
	}
	if refErr.Unwrap() != driver.ErrProgramRefused {
		t.Fatalf("expected Unwrap() == ErrProgramRefused, got %v", refErr.Unwrap())
	}
	if !strings.Contains(refErr.Error(), "pdf2txt") {
		t.Fatalf("unexpected error string: %q", refErr.Error())
	}
	if !refErr.IsProgramRefusal() {
		t.Fatal("expected (*ProgramRefusedError).IsProgramRefusal() == true")
	}
	if !driver.ErrProgramRefused.IsProgramRefusal() || driver.ErrDiffDriverFailed.IsProgramRefusal() {
		t.Fatal("driver.ErrorKind.IsProgramRefusal() mismatch")
	}

	// Sentinel distinctness.
	sentinels := []error{
		driver.ErrDiffDriverFailed,
		driver.ErrProgramRefused,
		diff.ErrCapabilityUnavailable,
		content.ErrInvalidPattern,
	}
	for i := range sentinels {
		for j := range sentinels {
			if i != j && errors.Is(sentinels[i], sentinels[j]) {
				t.Fatalf("sentinel %v falsely matched %v", sentinels[i], sentinels[j])
			}
		}
	}

	// Nil receiver safety.
	var nilDrv *driver.DiffDriverFailedError
	if nilDrv.Kind() != "" || nilDrv.Error() != "<nil>" || nilDrv.Unwrap() != nil || nilDrv.Is(driver.ErrDiffDriverFailed) {
		t.Fatal("typed-nil DiffDriverFailedError guard failed")
	}
	if errors.Is(error(nilDrv), driver.ErrDiffDriverFailed) {
		t.Fatal("errors.Is matched typed-nil *DiffDriverFailedError")
	}

	var nilRef *driver.ProgramRefusedError
	if nilRef.Kind() != "" || nilRef.Error() != "<nil>" || nilRef.Unwrap() != nil || nilRef.Is(driver.ErrProgramRefused) || nilRef.IsProgramRefusal() {
		t.Fatal("typed-nil ProgramRefusedError guard failed")
	}
	if errors.Is(error(nilRef), driver.ErrProgramRefused) {
		t.Fatal("errors.Is matched typed-nil *ProgramRefusedError")
	}
}

func TestPropertyDriverErrorsAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-driver-permission",
		"REQ-patch-driver-failure",
	)

	rapid.Check(t, func(rt *rapid.T) {
		role := rapid.SampledFrom([]string{"textconv", "external"}).Draw(rt, "role")
		withCause := rapid.Bool().Draw(rt, "withCause")
		hasExit := rapid.Bool().Draw(rt, "hasExit")
		exitCode := rapid.IntRange(1, 255).Draw(rt, "exitCode")

		var cause error
		if withCause {
			cause = errors.New("synthetic driver cause")
		}

		drvErr := &driver.DiffDriverFailedError{
			Driver:   "drv",
			Program:  "prog",
			Role:     role,
			Path:     "a/b.txt",
			ExitCode: exitCode,
			HasExit:  hasExit,
			Cause:    cause,
		}
		if drvErr.Kind() != driver.ErrDiffDriverFailed ||
			!errors.Is(drvErr, driver.ErrDiffDriverFailed) ||
			errors.Is(drvErr, driver.ErrProgramRefused) ||
			errors.Is(drvErr, diff.ErrCapabilityUnavailable) {
			rt.Fatalf("DiffDriverFailedError mismatch: %+v", drvErr)
		}
		if withCause && !errors.Is(drvErr, cause) {
			rt.Fatal("DiffDriverFailedError lost cause")
		}

		refErr := &driver.ProgramRefusedError{Program: "prog", Role: role, Path: "a/b.txt"}
		if refErr.Kind() != driver.ErrProgramRefused ||
			!errors.Is(refErr, driver.ErrProgramRefused) ||
			errors.Is(refErr, driver.ErrDiffDriverFailed) {
			rt.Fatalf("ProgramRefusedError mismatch: %+v", refErr)
		}
	})
}
