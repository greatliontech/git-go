package diff_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorKindsStructuredErrorsAndNilGuards(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-outcomes",
		"REQ-tree-compare-error-kinds",
	)

	cause := errors.New("root cause")

	// 1. InvalidComparisonOptionsError
	invErr := &diff.InvalidComparisonOptionsError{
		Option: "MinimumScore",
		Value:  "-5",
		Reason: "must be in 0..60000",
		Cause:  cause,
	}
	if invErr.Kind() != diff.ErrInvalidComparisonOptions || invErr.Kind().Error() != string(diff.ErrInvalidComparisonOptions) {
		t.Fatalf("Kind() = %q, want %q", invErr.Kind(), diff.ErrInvalidComparisonOptions)
	}
	if !errors.Is(invErr, diff.ErrInvalidComparisonOptions) || !errors.Is(invErr, cause) {
		t.Fatalf("errors.Is failed on %v", invErr)
	}
	if !strings.Contains(invErr.Error(), "MinimumScore") || !strings.Contains(invErr.Error(), "-5") {
		t.Fatalf("unexpected Error() = %q", invErr.Error())
	}

	invNoVal := &diff.InvalidComparisonOptionsError{
		Option: "CopySources",
		Reason: "missing inventory",
	}
	if !errors.Is(invNoVal.Unwrap(), diff.ErrInvalidComparisonOptions) {
		t.Fatalf("Unwrap() = %v, want ErrInvalidComparisonOptions", invNoVal.Unwrap())
	}
	if !strings.Contains(invNoVal.Error(), "CopySources") {
		t.Fatalf("unexpected Error() = %q", invNoVal.Error())
	}

	var nilInv *diff.InvalidComparisonOptionsError
	if nilInv.Kind() != "" || nilInv.Error() != "<nil>" || nilInv.Unwrap() != nil || nilInv.Is(diff.ErrInvalidComparisonOptions) {
		t.Fatalf("typed-nil InvalidComparisonOptionsError guard failed")
	}
	if errors.Is(error(nilInv), diff.ErrInvalidComparisonOptions) {
		t.Fatal("errors.Is matched typed-nil *InvalidComparisonOptionsError")
	}

	// 2. CapabilityUnavailableError
	capErr := &diff.CapabilityUnavailableError{
		Capability: "score_converter",
		Role:       "score_rendering",
		Reason:     "missing converter",
		Cause:      cause,
	}
	if capErr.Kind() != diff.ErrCapabilityUnavailable {
		t.Fatalf("Kind() = %q, want %q", capErr.Kind(), diff.ErrCapabilityUnavailable)
	}
	if !errors.Is(capErr, diff.ErrCapabilityUnavailable) || !errors.Is(capErr, cause) {
		t.Fatalf("errors.Is failed on %v", capErr)
	}
	if !strings.Contains(capErr.Error(), "score_converter") || !strings.Contains(capErr.Error(), "missing converter") {
		t.Fatalf("unexpected Error() = %q", capErr.Error())
	}

	capNoReason := &diff.CapabilityUnavailableError{
		Capability: "content_source",
		Role:       "detection",
	}
	if capNoReason.Unwrap() != diff.ErrCapabilityUnavailable || !strings.Contains(capNoReason.Error(), "content_source") {
		t.Fatalf("unexpected capNoReason: %v", capNoReason)
	}

	var nilCap *diff.CapabilityUnavailableError
	if nilCap.Kind() != "" || nilCap.Error() != "<nil>" || nilCap.Unwrap() != nil || nilCap.Is(diff.ErrCapabilityUnavailable) {
		t.Fatalf("typed-nil CapabilityUnavailableError guard failed")
	}
	if errors.Is(error(nilCap), diff.ErrCapabilityUnavailable) {
		t.Fatal("errors.Is matched typed-nil *CapabilityUnavailableError")
	}

	// 3. OutsideRootError
	outErr := &diff.OutsideRootError{
		Path:   "../escape",
		Detail: "unusable component",
		Cause:  cause,
	}
	if outErr.Kind() != diff.ErrOutsideRoot {
		t.Fatalf("Kind() = %q, want %q", outErr.Kind(), diff.ErrOutsideRoot)
	}
	if !errors.Is(outErr, diff.ErrOutsideRoot) || !errors.Is(outErr, cause) {
		t.Fatalf("errors.Is failed on %v", outErr)
	}
	if !strings.Contains(outErr.Error(), "../escape") || !strings.Contains(outErr.Error(), "unusable component") {
		t.Fatalf("unexpected Error() = %q", outErr.Error())
	}

	outNoDetail := &diff.OutsideRootError{Path: "/abs"}
	if outNoDetail.Unwrap() != diff.ErrOutsideRoot || !strings.Contains(outNoDetail.Error(), "/abs") {
		t.Fatalf("unexpected outNoDetail: %v", outNoDetail)
	}

	var nilOut *diff.OutsideRootError
	if nilOut.Kind() != "" || nilOut.Error() != "<nil>" || nilOut.Unwrap() != nil || nilOut.Is(diff.ErrOutsideRoot) {
		t.Fatalf("typed-nil OutsideRootError guard failed")
	}
	if errors.Is(error(nilOut), diff.ErrOutsideRoot) {
		t.Fatal("errors.Is matched typed-nil *OutsideRootError")
	}
}

func TestComparisonErrorSentinelDistinctness(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-outcomes",
		"REQ-tree-compare-error-kinds",
	)

	sentinels := []error{
		diff.ErrInvalidComparisonOptions,
		diff.ErrCapabilityUnavailable,
		diff.ErrOutsideRoot,
		object.ErrUnexpectedObjectType,
		object.ErrMalformedObject,
		object.ErrFormatMismatch,
		object.ErrInvalidLookupArgument,
	}
	for i := range sentinels {
		for j := range sentinels {
			if i == j {
				continue
			}
			if errors.Is(sentinels[i], sentinels[j]) {
				t.Fatalf("sentinel[%d] (%v) falsely matches sentinel[%d] (%v)",
					i, sentinels[i], j, sentinels[j])
			}
		}
	}
}

func TestPropertyComparisonErrorsAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-outcomes",
		"REQ-tree-compare-error-kinds",
	)

	rapid.Check(t, func(rt *rapid.T) {
		opt := rapid.SampledFrom([]string{"MinimumScore", "RenameLimit", "BasenameFactor", "CopySources"}).Draw(rt, "opt")
		val := rapid.SampledFrom([]string{"", "-1", "70000", "invalid"}).Draw(rt, "val")
		reason := rapid.SampledFrom([]string{"", "out of range", "missing inventory", "unsupported mode"}).Draw(rt, "reason")
		withCause := rapid.Bool().Draw(rt, "withCause")

		var cause error
		if withCause {
			cause = errors.New("synthetic cause")
		}

		inv := &diff.InvalidComparisonOptionsError{Option: opt, Value: val, Reason: reason, Cause: cause}
		capE := &diff.CapabilityUnavailableError{Capability: opt, Role: "test", Reason: reason, Cause: cause}
		outE := &diff.OutsideRootError{Path: opt, Detail: reason, Cause: cause}

		if !errors.Is(inv, diff.ErrInvalidComparisonOptions) || errors.Is(inv, diff.ErrCapabilityUnavailable) || errors.Is(inv, diff.ErrOutsideRoot) {
			rt.Fatalf("unexpected sentinel matching on inv: %+v", inv)
		}
		if !errors.Is(capE, diff.ErrCapabilityUnavailable) || errors.Is(capE, diff.ErrInvalidComparisonOptions) || errors.Is(capE, diff.ErrOutsideRoot) {
			rt.Fatalf("unexpected sentinel matching on capE: %+v", capE)
		}
		if !errors.Is(outE, diff.ErrOutsideRoot) || errors.Is(outE, diff.ErrInvalidComparisonOptions) || errors.Is(outE, diff.ErrCapabilityUnavailable) {
			rt.Fatalf("unexpected sentinel matching on outE: %+v", outE)
		}

		for _, item := range []struct {
			err  error
			sent error
		}{
			{inv, diff.ErrInvalidComparisonOptions},
			{capE, diff.ErrCapabilityUnavailable},
			{outE, diff.ErrOutsideRoot},
		} {
			if withCause && !errors.Is(item.err, cause) {
				rt.Fatalf("errors.Is(%T, cause) == false", item.err)
			}
			if !withCause && errors.Unwrap(item.err) != item.sent {
				rt.Fatalf("Unwrap(%T) = %v, want %v", item.err, errors.Unwrap(item.err), item.sent)
			}
			if !strings.Contains(item.err.Error(), opt) {
				rt.Fatalf("Error() missing %q: %q", opt, item.err.Error())
			}
		}
	})
}

func TestDetectionErrorsAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rename-detect-bound-enforcement",
		"REQ-rename-detect-endings",
		"REQ-tree-compare-outcomes",
		"REQ-tree-compare-error-kinds",
	)

	limErr := &diff.DetectionLimitExceededError{
		LimitKind: diff.LimitScoringInvocations,
		Bound:     10,
		Observed:  11,
		PartialEvidence: diff.DetectionEvidence{
			ScoringInvocations: 10,
		},
	}
	if limErr.Kind() != diff.ErrDetectionLimitExceeded {
		t.Fatalf("Kind() = %q, want %q", limErr.Kind(), diff.ErrDetectionLimitExceeded)
	}
	if !errors.Is(limErr, diff.ErrDetectionLimitExceeded) || !errors.Is(limErr.Unwrap(), diff.ErrDetectionLimitExceeded) {
		t.Fatalf("errors.Is/Unwrap failed on %v", limErr)
	}
	if !strings.Contains(limErr.Error(), "scoring_invocations") {
		t.Fatalf("unexpected Error() = %q", limErr.Error())
	}

	bytesErr := &diff.DetectionLimitExceededError{
		LimitKind: diff.LimitContentBytes,
		Bound:     100,
		Observed:  120,
	}
	if !strings.Contains(bytesErr.Error(), "content_bytes") {
		t.Fatalf("unexpected Error() = %q", bytesErr.Error())
	}

	var nilLim *diff.DetectionLimitExceededError
	if nilLim.Kind() != "" {
		t.Fatalf("nilLim.Kind() = %q, want empty", nilLim.Kind())
	}
	if nilLim.Error() != "<nil>" {
		t.Fatalf("nilLim.Error() = %q, want <nil>", nilLim.Error())
	}
	if nilLim.Unwrap() != nil {
		t.Fatalf("nilLim.Unwrap() = %v, want nil", nilLim.Unwrap())
	}
	if nilLim.Is(diff.ErrDetectionLimitExceeded) {
		t.Fatal("nilLim.Is(ErrDetectionLimitExceeded) = true, want false")
	}
	if errors.Is(error(nilLim), diff.ErrDetectionLimitExceeded) {
		t.Fatal("errors.Is matched typed-nil *DetectionLimitExceededError")
	}

	sentinels := []error{
		diff.ErrDetectionLimitExceeded,
		diff.ErrInvalidComparisonOptions,
		diff.ErrCapabilityUnavailable,
		diff.ErrOutsideRoot,
		object.ErrUnexpectedObjectType,
		object.ErrMalformedObject,
		object.ErrFormatMismatch,
		object.ErrInvalidLookupArgument,
	}
	for i := range sentinels {
		for j := range sentinels {
			if i == j {
				continue
			}
			if errors.Is(sentinels[i], sentinels[j]) {
				t.Fatalf("sentinel[%d] (%v) falsely matches sentinel[%d] (%v)",
					i, sentinels[i], j, sentinels[j])
			}
		}
	}
}

func TestPropertyDetectionErrorsAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rename-detect-bound-enforcement",
		"REQ-rename-detect-endings",
		"REQ-tree-compare-outcomes",
		"REQ-tree-compare-error-kinds",
	)

	rapid.Check(t, func(rt *rapid.T) {
		kind := rapid.SampledFrom([]diff.DetectionLimitKind{
			diff.LimitScoringInvocations,
			diff.LimitContentBytes,
		}).Draw(rt, "kind")
		bound := rapid.Uint64Range(0, 10000).Draw(rt, "bound")
		observed := bound + rapid.Uint64Range(1, 500).Draw(rt, "delta")

		e := &diff.DetectionLimitExceededError{
			LimitKind: kind,
			Bound:     bound,
			Observed:  observed,
		}
		if e.Kind() != diff.ErrDetectionLimitExceeded {
			rt.Fatalf("Kind() = %q", e.Kind())
		}
		if !errors.Is(e, diff.ErrDetectionLimitExceeded) || e.Unwrap() != diff.ErrDetectionLimitExceeded {
			rt.Fatalf("errors.Is/Unwrap mismatch on %+v", e)
		}
		if errors.Is(e, diff.ErrInvalidComparisonOptions) || errors.Is(e, diff.ErrCapabilityUnavailable) {
			rt.Fatalf("false sentinel match on %+v", e)
		}
		if !strings.Contains(e.Error(), string(kind)) {
			rt.Fatalf("unexpected Error() = %q", e.Error())
		}
	})
}
