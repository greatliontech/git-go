package content_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex/stdlib"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestInvalidPatternErrorAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-kinds",
		"REQ-line-diff-option-data",
	)

	cause := errors.New("syntax error")
	patErr := &content.InvalidPatternError{
		Role:    "funcname",
		Pattern: "[unclosed",
		Reason:  "unclosed bracket",
		Cause:   cause,
	}
	if patErr.Kind() != content.ErrInvalidPattern {
		t.Fatalf("got kind %q", patErr.Kind())
	}
	if !errors.Is(patErr, content.ErrInvalidPattern) || !errors.Is(patErr, lines.ErrInvalidLineOptions) || !errors.Is(patErr, cause) {
		t.Fatal("expected InvalidPatternError to match ErrInvalidPattern, ErrInvalidLineOptions, and cause")
	}
	if errors.Is(patErr, diff.ErrCapabilityUnavailable) {
		t.Fatal("InvalidPatternError must not match ErrCapabilityUnavailable")
	}
	if !strings.Contains(patErr.Error(), "[unclosed") {
		t.Fatalf("unexpected error string: %q", patErr.Error())
	}

	patErrNoCause := &content.InvalidPatternError{
		Role:    "funcname",
		Pattern: "!^foo",
		Reason:  "last expression must not be negated",
	}
	if !errors.Is(patErrNoCause.Unwrap(), content.ErrInvalidPattern) {
		t.Fatalf("unexpected unwrap: %v", patErrNoCause.Unwrap())
	}
	if !strings.Contains(patErrNoCause.Error(), "last expression must not be negated") {
		t.Fatalf("unexpected error string: %q", patErrNoCause.Error())
	}

	var nilPat *content.InvalidPatternError
	if nilPat.Error() != "<nil>" || nilPat.Unwrap() != nil || nilPat.Is(content.ErrInvalidPattern) || nilPat.Kind() != "" {
		t.Fatalf("typed-nil InvalidPatternError guard failed")
	}
	if errors.Is(error(nilPat), content.ErrInvalidPattern) || errors.Is(error(nilPat), lines.ErrInvalidLineOptions) {
		t.Fatal("errors.Is matched typed-nil *InvalidPatternError")
	}
}

func TestPropertyInvalidPatternErrorAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-kinds",
		"REQ-line-diff-option-data",
	)

	rapid.Check(t, func(rt *rapid.T) {
		role := rapid.SampledFrom([]string{"funcname", "ignore_lines", "pickaxe_changed_lines"}).Draw(rt, "role")
		pat := rapid.SampledFrom([]string{"[unclosed", "!^foo", ".*"}).Draw(rt, "pat")
		reason := rapid.SampledFrom([]string{"invalid syntax", "empty pattern", "negated last"}).Draw(rt, "reason")
		withCause := rapid.Bool().Draw(rt, "withCause")

		var cause error
		if withCause {
			cause = errors.New("synthetic regex cause")
		}

		patErr := &content.InvalidPatternError{Role: role, Pattern: pat, Reason: reason, Cause: cause}
		if patErr.Kind() != content.ErrInvalidPattern ||
			!errors.Is(patErr, content.ErrInvalidPattern) ||
			!errors.Is(patErr, lines.ErrInvalidLineOptions) ||
			errors.Is(patErr, diff.ErrCapabilityUnavailable) {
			rt.Fatalf("InvalidPatternError mismatch: %+v", patErr)
		}
		if withCause && !errors.Is(patErr, cause) {
			rt.Fatalf("InvalidPatternError lost cause")
		}
		if !withCause && patErr.Unwrap() != content.ErrInvalidPattern {
			rt.Fatalf("Unwrap() = %v, want ErrInvalidPattern", patErr.Unwrap())
		}
		if !strings.Contains(patErr.Error(), pat) {
			rt.Fatalf("unexpected InvalidPatternError.Error(): %q", patErr.Error())
		}
	})
}

func TestStatErrorsAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-outcomes",
		"REQ-patch-kinds",
		"REQ-patch-nondirectory",
		"REQ-patch-precedence",
	)

	rootCause := errors.New("underlying cause")

	invErr := &content.InvalidStatOptionsError{
		Option: "DirstatOptions.Permille",
		Role:   "dirstat",
		Value:  "1005",
		Reason: "dirstat permille cut-off must be in [0, 1000]",
		Cause:  rootCause,
	}
	if invErr.Kind() != content.ErrInvalidStatOptions {
		t.Fatalf("Kind() = %q, want %q", invErr.Kind(), content.ErrInvalidStatOptions)
	}
	if !errors.Is(invErr, content.ErrInvalidStatOptions) || !errors.Is(invErr, rootCause) {
		t.Fatalf("InvalidStatOptionsError should match ErrInvalidStatOptions and rootCause")
	}
	if !strings.Contains(invErr.Error(), "DirstatOptions.Permille") || !strings.Contains(invErr.Error(), "1005") {
		t.Fatalf("unexpected Error(): %q", invErr.Error())
	}

	invNoCause := &content.InvalidStatOptionsError{
		Option: "BinarySizeThreshold",
		Role:   "content_options",
		Value:  "-1",
		Reason: "binary size threshold must be non-negative",
	}
	if invNoCause.Unwrap() != content.ErrInvalidStatOptions {
		t.Fatalf("Unwrap() = %v, want ErrInvalidStatOptions", invNoCause.Unwrap())
	}
	if !strings.Contains(invNoCause.Error(), "BinarySizeThreshold") || !strings.Contains(invNoCause.Error(), "-1") {
		t.Fatalf("unexpected Error(): %q", invNoCause.Error())
	}

	invNoVal := &content.InvalidStatOptionsError{
		Role:   "nondirectory",
		Reason: "directory difference rows are not permitted",
	}
	if !strings.Contains(invNoVal.Error(), "nondirectory") {
		t.Fatalf("unexpected Error(): %q", invNoVal.Error())
	}
	if invNoVal.Unwrap() != content.ErrInvalidStatOptions {
		t.Fatalf("Unwrap() = %v, want ErrInvalidStatOptions", invNoVal.Unwrap())
	}

	var nilInv *content.InvalidStatOptionsError
	if nilInv.Error() != "<nil>" || nilInv.Unwrap() != nil || nilInv.Is(content.ErrInvalidStatOptions) || nilInv.Kind() != "" {
		t.Fatalf("nil InvalidStatOptionsError behavior: Error=%q Unwrap=%v Is=%v Kind=%q",
			nilInv.Error(), nilInv.Unwrap(), nilInv.Is(content.ErrInvalidStatOptions), nilInv.Kind())
	}

	// Verify sentinel distinctness across inherited error sentinels.
	sentinels := []error{
		content.ErrInvalidStatOptions,
		diff.ErrInvalidComparisonOptions,
		diff.ErrCapabilityUnavailable,
		lines.ErrInvalidLineOptions,
		lines.ErrComparisonTooLarge,
		content.ErrInvalidPattern,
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

	// Verify input validation and error precedence via ComputeStat.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// 1. Invalid lines.Options fails with ErrInvalidStatOptions (Role == "lines_options") ahead of ctx.Err().
	_, err := content.ComputeStat(canceledCtx, nil, content.StatOptions{
		Content: content.Options{
			Lines: lines.Options{ContextLines: -3},
		},
	})
	if !errors.Is(err, content.ErrInvalidStatOptions) || !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("invalid lines.Options err = %v, want ErrInvalidStatOptions + ErrInvalidLineOptions", err)
	}
	var gotInv *content.InvalidStatOptionsError
	if !errors.As(err, &gotInv) || gotInv.Role != "lines_options" {
		t.Fatalf("expected Role=lines_options, got %+v", gotInv)
	}

	// 2. Negative BinarySizeThreshold fails with ErrInvalidStatOptions (Role == "content_options") ahead of ctx.Err().
	_, err = content.ComputeStat(canceledCtx, nil, content.StatOptions{
		Content: content.Options{BinarySizeThreshold: -5},
	})
	if !errors.Is(err, content.ErrInvalidStatOptions) {
		t.Fatalf("negative BinarySizeThreshold err = %v, want ErrInvalidStatOptions", err)
	}
	if !errors.As(err, &gotInv) || gotInv.Role != "content_options" || gotInv.Option != "BinarySizeThreshold" {
		t.Fatalf("expected Option=BinarySizeThreshold Role=content_options, got %+v", gotInv)
	}

	// 3. Missing Source on ID-only Side maps to ErrInvalidStatOptions (Option == "Source", Role == "content_source"), distinct from diff.ErrInvalidComparisonOptions.
	blobID := computeObjectID(object.SHA1, object.KindBlob, []byte("hello\n"))
	_, err = content.ComputeStat(context.Background(), []diff.TreeDifference{{
		Status: diff.StatusAdded,
		New:    diff.Side{Present: true, Path: "only-id.txt", Mode: object.ModeRegular, ID: blobID},
	}}, content.DefaultStatOptions())
	if !errors.Is(err, content.ErrInvalidStatOptions) || errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("missing Source err = %v, want ErrInvalidStatOptions (distinct from diff.ErrInvalidComparisonOptions)", err)
	}
	if !errors.As(err, &gotInv) || gotInv.Option != "Source" || gotInv.Role != "content_source" {
		t.Fatalf("expected Option=Source Role=content_source, got %+v", gotInv)
	}

	// 4. Preflight validation of Content.IgnoreLinePatterns fails ahead of ctx.Err() and on empty/binary pairs in ComputeStat and ComputeDirstat.
	_, err = content.ComputeStat(canceledCtx, nil, content.StatOptions{
		Content: content.Options{
			IgnoreLinePatterns: []string{"[unclosed"},
			RegexCompiler:      stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true}),
		},
	})
	if !errors.Is(err, content.ErrInvalidPattern) {
		t.Fatalf("ComputeStat invalid IgnoreLinePatterns err = %v, want ErrInvalidPattern ahead of ctx.Err()", err)
	}
	_, err = content.ComputeStat(canceledCtx, nil, content.StatOptions{
		Content: content.Options{
			IgnoreLinePatterns: []string{"^ignore"},
		},
	})
	if !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("ComputeStat IgnoreLinePatterns without RegexCompiler err = %v, want ErrCapabilityUnavailable ahead of ctx.Err()", err)
	}
	_, err = content.ComputeDirstat(canceledCtx, nil, content.DirstatOptions{
		Mode: content.DirstatLines,
		Content: content.Options{
			IgnoreLinePatterns: []string{"[unclosed"},
			RegexCompiler:      stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true}),
		},
	})
	if !errors.Is(err, content.ErrInvalidPattern) {
		t.Fatalf("ComputeDirstat invalid IgnoreLinePatterns err = %v, want ErrInvalidPattern ahead of ctx.Err()", err)
	}
}

func TestRapidStatInvalidOptionsErrorProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-outcomes",
		"REQ-patch-kinds",
	)

	rapid.Check(t, func(rt *rapid.T) {
		opt := rapid.SampledFrom([]string{"", "DirstatOptions.Mode", "BinarySizeThreshold", "Source"}).Draw(rt, "opt")
		role := rapid.SampledFrom([]string{"dirstat", "content_options", "content_source", "nondirectory"}).Draw(rt, "role")
		val := rapid.SampledFrom([]string{"", "-1", "bogus", "sub/dir"}).Draw(rt, "val")
		reason := rapid.SampledFrom([]string{"invalid value", "missing source", "disallowed row"}).Draw(rt, "reason")
		withCause := rapid.Bool().Draw(rt, "withCause")

		var cause error
		if withCause {
			cause = errors.New("synthetic cause")
		}
		e := &content.InvalidStatOptionsError{
			Option: opt,
			Role:   role,
			Value:  val,
			Reason: reason,
			Cause:  cause,
		}
		if e.Kind() != content.ErrInvalidStatOptions {
			rt.Fatalf("Kind() = %q", e.Kind())
		}
		if !errors.Is(e, content.ErrInvalidStatOptions) {
			rt.Fatalf("errors.Is(e, ErrInvalidOptions) == false")
		}
		if withCause && !errors.Is(e, cause) {
			rt.Fatalf("errors.Is(e, cause) == false")
		}
		if !withCause && e.Unwrap() != content.ErrInvalidStatOptions {
			rt.Fatalf("Unwrap() = %v, want ErrInvalidOptions", e.Unwrap())
		}
		msg := e.Error()
		if !strings.HasPrefix(msg, "content: invalid stat option ") || !strings.Contains(msg, reason) {
			rt.Fatalf("unexpected Error() = %q", msg)
		}
	})
}
