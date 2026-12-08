package grep_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/porcelain/grep"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorKindsNilReceiversAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-grep-outcomes",
		"REQ-grep-read-errors",
		"REQ-grep-size",
	)

	for _, tc := range []struct {
		kind grep.SourceKind
		str  string
		ok   bool
	}{
		{grep.SourceTree, "tree", true},
		{grep.SourceIndex, "index", true},
		{grep.SourceWorktree, "worktree", true},
		{grep.SourceNoIndex, "no-index", true},
		{0, "source-kind(0)", false},
	} {
		if tc.kind.String() != tc.str || tc.kind.Valid() != tc.ok {
			t.Fatalf("SourceKind(%d) = (%q, %v), want (%q, %v)", tc.kind, tc.kind.String(), tc.kind.Valid(), tc.str, tc.ok)
		}
	}

	for _, tc := range []struct {
		mode grep.BinaryHandling
		str  string
		ok   bool
	}{
		{grep.BinaryDefault, "default", true},
		{grep.BinarySkip, "skip", true},
		{grep.BinaryText, "text", true},
		{grep.BinaryHandling(99), "binary-handling(99)", false},
	} {
		if tc.mode.String() != tc.str || tc.mode.Valid() != tc.ok {
			t.Fatalf("BinaryHandling(%d) = (%q, %v)", tc.mode, tc.mode.String(), tc.mode.Valid())
		}
	}

	for _, tc := range []struct {
		st  grep.SubmoduleStatus
		str string
	}{
		{grep.SubmoduleAvailable, "available"},
		{grep.SubmoduleInactive, "inactive"},
		{grep.SubmoduleUnavailable, "unavailable"},
		{0, "submodule-status(0)"},
	} {
		if tc.st.String() != tc.str {
			t.Fatalf("SubmoduleStatus(%d).String() = %q, want %q", tc.st, tc.st.String(), tc.str)
		}
	}

	for _, tc := range []struct {
		mode grep.IgnoreMode
		str  string
		ok   bool
	}{
		{grep.IgnoreDefault, "default", true},
		{grep.IgnoreStandard, "standard", true},
		{grep.IgnoreNone, "none", true},
		{grep.IgnoreMode(99), "ignore-mode(99)", false},
	} {
		if tc.mode.String() != tc.str || tc.mode.Valid() != tc.ok {
			t.Fatalf("IgnoreMode(%d) = (%q, %v), want (%q, %v)", tc.mode, tc.mode.String(), tc.mode.Valid(), tc.str, tc.ok)
		}
	}

	// Nil pointer-receiver guards.
	var nilOpt *grep.InvalidOptionsError
	var nilPat *grep.InvalidPatternError
	var nilEng *grep.EngineFailedError
	var nilCost *grep.PatternTooCostlyError
	var nilSz *grep.SizeExceededError
	var nilRead *grep.ReadError
	var nilCanc *grep.CanceledError

	if nilOpt.Kind() != "" || nilOpt.Error() == "" || nilOpt.Is(grep.ErrInvalidOptions) || nilOpt.Unwrap() != nil {
		t.Fatal("nil InvalidOptionsError receiver unsafe")
	}
	if nilPat.Kind() != "" || nilPat.Error() == "" || nilPat.Is(grep.ErrInvalidPattern) || nilPat.Unwrap() != nil {
		t.Fatal("nil InvalidPatternError receiver unsafe")
	}
	if nilEng.Kind() != "" || nilEng.Error() == "" || nilEng.Is(grep.ErrEngineFailed) || nilEng.Unwrap() != nil {
		t.Fatal("nil EngineFailedError receiver unsafe")
	}
	if nilCost.Error() == "" || nilCost.Is(regex.ErrPatternTooCostly) || nilCost.Unwrap() != nil {
		t.Fatal("nil PatternTooCostlyError receiver unsafe")
	}
	if nilSz.Kind() != "" || nilSz.Error() == "" || nilSz.Is(grep.ErrSizeExceeded) {
		t.Fatal("nil SizeExceededError receiver unsafe")
	}
	if nilRead.Error() == "" || nilRead.Unwrap() != nil {
		t.Fatal("nil ReadError receiver unsafe")
	}
	if nilCanc.Error() == "" || nilCanc.Unwrap() != nil {
		t.Fatal("nil CanceledError receiver unsafe")
	}

	// Non-nil error matching and Unwrap chains.
	rootCause := errors.New("boom")
	patErr := &grep.InvalidPatternError{
		Engine:    "go-regexp",
		Dialect:   regex.DialectERE,
		Pattern:   "[unclosed",
		Origin:    "cli",
		Offset:    0,
		HasOffset: true,
		Detail:    "missing ]",
		Cause:     rootCause,
	}
	optErr := &grep.InvalidOptionsError{Option: "Workers", Reason: "negative"}
	if optErr.Kind() != grep.ErrInvalidOptions || !errors.Is(optErr, grep.ErrInvalidOptions) || optErr.Error() == "" {
		t.Fatalf("InvalidOptionsError matching failed: %v", optErr)
	}
	if patErr.Kind() != grep.ErrInvalidPattern || !errors.Is(patErr, grep.ErrInvalidPattern) || !errors.Is(patErr, regex.ErrInvalidPattern) || !errors.Is(patErr, rootCause) || patErr.Error() == "" {
		t.Fatalf("InvalidPatternError matching failed: %v", patErr)
	}

	engErr := &grep.EngineFailedError{
		Engine:  "custom",
		Dialect: regex.DialectGo,
		Path:    "a.txt",
		Line:    4,
		Detail:  "invalid span",
		Cause:   rootCause,
	}
	if engErr.Kind() != grep.ErrEngineFailed || !errors.Is(engErr, grep.ErrEngineFailed) || !errors.Is(engErr, regex.ErrEngineFailed) || !errors.Is(engErr, rootCause) || engErr.Error() == "" {
		t.Fatalf("EngineFailedError matching failed: %v", engErr)
	}

	costErr := &grep.PatternTooCostlyError{
		Engine: "go-regexp",
		Limit:  "match_steps",
		Bound:  10,
		Path:   "a.txt",
		Line:   2,
		Cause:  rootCause,
	}
	if !errors.Is(costErr, regex.ErrPatternTooCostly) || !errors.Is(costErr, rootCause) || costErr.Error() == "" {
		t.Fatalf("PatternTooCostlyError matching failed: %v", costErr)
	}

	szErr := &grep.SizeExceededError{Path: "big.bin", Bound: 100, Observed: 200, Textconv: true}
	if szErr.Kind() != grep.ErrSizeExceeded || !errors.Is(szErr, grep.ErrSizeExceeded) || szErr.Error() == "" {
		t.Fatalf("SizeExceededError matching failed: %v", szErr)
	}

	readErr := &grep.ReadError{Source: grep.SourceIdentity{Kind: grep.SourceTree}, Path: "x.txt", Cause: rootCause}
	if !errors.Is(readErr, rootCause) || readErr.Error() == "" {
		t.Fatalf("ReadError matching failed: %v", readErr)
	}

	cancErr := &grep.CanceledError{Cause: context.Canceled}
	if !errors.Is(cancErr, context.Canceled) || cancErr.Error() == "" {
		t.Fatalf("CanceledError matching failed: %v", cancErr)
	}
}
