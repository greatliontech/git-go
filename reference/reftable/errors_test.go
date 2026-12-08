package reftable

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestReftableErrors(t *testing.T) {
	t.Parallel()

	if ErrInvalidOptions.Error() != "reftable: invalid options" {
		t.Fatalf("ErrInvalidOptions.Error() = %q", ErrInvalidOptions.Error())
	}
	if ErrInvalidCompactionFactor.Error() != "reftable: invalid compaction factor" {
		t.Fatalf("ErrInvalidCompactionFactor.Error() = %q", ErrInvalidCompactionFactor.Error())
	}

	var nilOpt *InvalidOptionsError
	if nilOpt.Error() != ErrInvalidOptions.Error() || errors.Is(nilOpt, ErrInvalidOptions) {
		t.Fatalf("typed-nil *InvalidOptionsError misbehaved: %q", nilOpt.Error())
	}

	optWithReason := &InvalidOptionsError{Option: "BlockSize", Value: "-1", Reason: "must be non-negative"}
	if !errors.Is(optWithReason, ErrInvalidOptions) || errors.Is(optWithReason, ErrInvalidCompactionFactor) {
		t.Fatalf("InvalidOptionsError Is mismatch: %v", optWithReason)
	}
	if !strings.Contains(optWithReason.Error(), "BlockSize (-1)") || !strings.Contains(optWithReason.Error(), "must be non-negative") {
		t.Fatalf("InvalidOptionsError.Error() = %q", optWithReason.Error())
	}

	optNoReason := &InvalidOptionsError{Option: "RestartInterval", Value: "70000"}
	if !errors.Is(optNoReason, ErrInvalidOptions) || !strings.Contains(optNoReason.Error(), "RestartInterval (70000)") {
		t.Fatalf("InvalidOptionsError without Reason = %q", optNoReason.Error())
	}

	optEmptyVal := &InvalidOptionsError{Option: "BlockSize", Reason: "must be non-negative"}
	if optEmptyVal.Error() != "reftable: invalid option BlockSize: must be non-negative" {
		t.Fatalf("InvalidOptionsError with empty Value = %q", optEmptyVal.Error())
	}

	optOnlyName := &InvalidOptionsError{Option: "BlockSize"}
	if optOnlyName.Error() != "reftable: invalid option BlockSize" {
		t.Fatalf("InvalidOptionsError with only Option = %q", optOnlyName.Error())
	}

	factorErr := &InvalidCompactionFactorError{Factor: 300}
	if !errors.Is(factorErr, ErrInvalidCompactionFactor) || errors.Is(factorErr, ErrInvalidOptions) {
		t.Fatalf("InvalidCompactionFactorError Is mismatch: %v", factorErr)
	}
	if !strings.Contains(factorErr.Error(), "300") {
		t.Fatalf("InvalidCompactionFactorError.Error() = %q", factorErr.Error())
	}
}

func TestReftableErrorsRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		opt := rapid.StringMatching(`[A-Za-z]{1,16}`).Draw(rt, "opt")
		val := rapid.Int().Draw(rt, "val")
		reason := rapid.StringMatching(`[a-z0-9 ]{0,24}`).Draw(rt, "reason")

		errOpt := &InvalidOptionsError{Option: opt, Value: strconv.Itoa(val), Reason: reason}
		if !errors.Is(errOpt, ErrInvalidOptions) {
			rt.Fatalf("expected errors.Is(ErrInvalidOptions) for %v", errOpt)
		}
		if !strings.Contains(errOpt.Error(), opt) {
			rt.Fatalf("error string %q missing option %q", errOpt.Error(), opt)
		}

		errFac := &InvalidCompactionFactorError{Factor: val}
		if !errors.Is(errFac, ErrInvalidCompactionFactor) {
			rt.Fatalf("expected errors.Is(ErrInvalidCompactionFactor) for %v", errFac)
		}
	})
}
