package lines_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorTypesAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-kinds",
		"REQ-line-diff-option-data",
		"REQ-line-diff-matching-failure",
		"REQ-line-diff-sequence-errors",
	)

	cause := errors.New("boom")

	optErr := &lines.InvalidLineOptionsError{
		Option: "ContextLines",
		Value:  "-1",
		Reason: "must be non-negative",
		Cause:  cause,
	}
	if optErr.Kind() != lines.ErrInvalidLineOptions {
		t.Fatalf("got kind %q, want %q", optErr.Kind(), lines.ErrInvalidLineOptions)
	}
	if !errors.Is(optErr, lines.ErrInvalidLineOptions) {
		t.Fatal("expected errors.Is(optErr, ErrInvalidLineOptions)")
	}
	if !errors.Is(optErr, cause) {
		t.Fatal("expected errors.Is(optErr, cause)")
	}
	if !strings.Contains(optErr.Error(), "ContextLines") || !strings.Contains(optErr.Error(), "-1") {
		t.Fatalf("unexpected error string: %q", optErr.Error())
	}

	optErrNoVal := &lines.InvalidLineOptionsError{
		Option: "IgnoreLines[0]",
		Reason: "nil matcher",
	}
	if !errors.Is(optErrNoVal.Unwrap(), lines.ErrInvalidLineOptions) {
		t.Fatalf("unexpected unwrap: %v", optErrNoVal.Unwrap())
	}
	if !strings.Contains(optErrNoVal.Error(), "IgnoreLines[0]") {
		t.Fatalf("unexpected error string: %q", optErrNoVal.Error())
	}

	ansErr := &lines.InvalidAlgorithmAnswerError{
		Rule:      lines.RuleBounds,
		PairIndex: 2,
		Detail:    "out of bounds",
	}
	if ansErr.Kind() != lines.ErrInvalidAlgorithmAnswer {
		t.Fatalf("got kind %q", ansErr.Kind())
	}
	if !errors.Is(ansErr, lines.ErrInvalidAlgorithmAnswer) {
		t.Fatal("expected errors.Is(ansErr, ErrInvalidAlgorithmAnswer)")
	}
	if !strings.Contains(ansErr.Error(), "pair=2") {
		t.Fatalf("unexpected error string: %q", ansErr.Error())
	}

	ansEOF := &lines.InvalidAlgorithmAnswerError{
		Rule:        lines.RuleCoverage,
		PairIndex:   1,
		EndOfAnswer: true,
		Detail:      "missing suffix",
	}
	if !strings.Contains(ansEOF.Error(), "end_of_answer") {
		t.Fatalf("unexpected error string: %q", ansEOF.Error())
	}

	algErr := &lines.LineAlgorithmFailedError{
		Algorithm: "custom",
		Cause:     cause,
	}
	if algErr.Kind() != lines.ErrLineAlgorithmFailed {
		t.Fatalf("got kind %q", algErr.Kind())
	}
	if !errors.Is(algErr, lines.ErrLineAlgorithmFailed) || !errors.Is(algErr, cause) {
		t.Fatal("expected errors.Is for LineAlgorithmFailedError")
	}
	if !strings.Contains(algErr.Error(), `"custom"`) {
		t.Fatalf("unexpected error string: %q", algErr.Error())
	}
	algErrUnnamed := &lines.LineAlgorithmFailedError{Cause: cause}
	if !strings.Contains(algErrUnnamed.Error(), "algorithm failed") {
		t.Fatalf("unexpected error string: %q", algErrUnnamed.Error())
	}

	sizeErr := &lines.ComparisonTooLargeError{
		Side:  lines.SideOld,
		Size:  200,
		Limit: 100,
	}
	if sizeErr.Kind() != lines.ErrComparisonTooLarge {
		t.Fatalf("got kind %q", sizeErr.Kind())
	}
	if !errors.Is(sizeErr, lines.ErrComparisonTooLarge) {
		t.Fatal("expected errors.Is(sizeErr, ErrComparisonTooLarge)")
	}
	if !strings.Contains(sizeErr.Error(), "old") || !strings.Contains(sizeErr.Error(), "200") {
		t.Fatalf("unexpected error string: %q", sizeErr.Error())
	}

	matchErr := &lines.LineMatchingError{
		Role:      lines.RoleFuncname,
		LineIndex: 7,
		Cause:     cause,
	}
	if matchErr.Kind() != lines.ErrLineMatchingFailed {
		t.Fatalf("got kind %q", matchErr.Kind())
	}
	if !errors.Is(matchErr, lines.ErrLineMatchingFailed) || !errors.Is(matchErr, cause) {
		t.Fatal("expected errors.Is for LineMatchingError")
	}
	if !strings.Contains(matchErr.Error(), "funcname") || !strings.Contains(matchErr.Error(), "line 7") {
		t.Fatalf("unexpected error string: %q", matchErr.Error())
	}

	// Distinguishability across all package sentinels (REQ-line-diff-kinds).
	sentinels := []error{
		lines.ErrInvalidLineOptions,
		lines.ErrInvalidAlgorithmAnswer,
		lines.ErrLineAlgorithmFailed,
		lines.ErrComparisonTooLarge,
		lines.ErrLineMatchingFailed,
	}
	errs := []error{optErr, ansErr, algErr, sizeErr, matchErr}
	for i, e := range errs {
		for j, s := range sentinels {
			if (i == j) != errors.Is(e, s) {
				t.Fatalf("error %d vs sentinel %d: got %v, want %v", i, j, errors.Is(e, s), i == j)
			}
		}
	}

	// Typed-nil receiver safety across Error(), Unwrap(), Is(), and Kind().
	var nilOpt *lines.InvalidLineOptionsError
	if nilOpt.Error() != "<nil>" || nilOpt.Unwrap() != nil || nilOpt.Is(lines.ErrInvalidLineOptions) || errors.Is(error(nilOpt), lines.ErrInvalidLineOptions) || nilOpt.Kind() != "" {
		t.Fatal("unexpected typed-nil behavior for InvalidLineOptionsError")
	}

	var nilAns *lines.InvalidAlgorithmAnswerError
	if nilAns.Error() != "<nil>" || nilAns.Unwrap() != nil || nilAns.Is(lines.ErrInvalidAlgorithmAnswer) || errors.Is(error(nilAns), lines.ErrInvalidAlgorithmAnswer) || nilAns.Kind() != "" {
		t.Fatal("unexpected typed-nil behavior for InvalidAlgorithmAnswerError")
	}

	var nilAlg *lines.LineAlgorithmFailedError
	if nilAlg.Error() != "<nil>" || nilAlg.Unwrap() != nil || nilAlg.Is(lines.ErrLineAlgorithmFailed) || errors.Is(error(nilAlg), lines.ErrLineAlgorithmFailed) || nilAlg.Kind() != "" {
		t.Fatal("unexpected typed-nil behavior for LineAlgorithmFailedError")
	}

	var nilSize *lines.ComparisonTooLargeError
	if nilSize.Error() != "<nil>" || nilSize.Unwrap() != nil || nilSize.Is(lines.ErrComparisonTooLarge) || errors.Is(error(nilSize), lines.ErrComparisonTooLarge) || nilSize.Kind() != "" {
		t.Fatal("unexpected typed-nil behavior for ComparisonTooLargeError")
	}

	var nilMatch *lines.LineMatchingError
	if nilMatch.Error() != "<nil>" || nilMatch.Unwrap() != nil || nilMatch.Is(lines.ErrLineMatchingFailed) || errors.Is(error(nilMatch), lines.ErrLineMatchingFailed) || nilMatch.Kind() != "" {
		t.Fatal("unexpected typed-nil behavior for LineMatchingError")
	}
}
