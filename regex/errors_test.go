package regex_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorKindsAndStructuredErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-compile-endings",
		"REQ-regex-match-endings",
		"REQ-regex-provider-unavailable",
		"REQ-regex-provider-answer",
	)

	sentinels := []error{
		regex.ErrInvalidPattern,
		regex.ErrPatternTooCostly,
		regex.ErrEngineFailed,
		regex.ErrCapabilityUnavailable,
	}

	for i, s1 := range sentinels {
		if s1.Error() == "" {
			t.Fatalf("sentinel %d has empty Error()", i)
		}
		for j, s2 := range sentinels {
			if i != j && errors.Is(s1, s2) {
				t.Fatalf("sentinel %v falsely matched %v", s1, s2)
			}
		}
	}

	// Nil pointer receivers must be safe across Error(), Is(), and Unwrap().
	var nilInvalid *regex.InvalidPatternError
	var nilCostly *regex.PatternTooCostlyError
	var nilFailed *regex.EngineFailedError
	var nilCap *regex.CapabilityUnavailableError

	if nilInvalid.Kind() != "" || nilInvalid.Error() != string(regex.ErrInvalidPattern) || errors.Is(nilInvalid, regex.ErrInvalidPattern) || nilInvalid.Unwrap() != nil {
		t.Fatalf("unexpected nil InvalidPatternError behavior: %q", nilInvalid.Error())
	}
	if nilCostly.Kind() != "" || nilCostly.Error() != string(regex.ErrPatternTooCostly) || errors.Is(nilCostly, regex.ErrPatternTooCostly) || nilCostly.Unwrap() != nil {
		t.Fatalf("unexpected nil PatternTooCostlyError behavior: %q", nilCostly.Error())
	}
	if nilFailed.Kind() != "" || nilFailed.Error() != string(regex.ErrEngineFailed) || errors.Is(nilFailed, regex.ErrEngineFailed) || nilFailed.Unwrap() != nil {
		t.Fatalf("unexpected nil EngineFailedError behavior: %q", nilFailed.Error())
	}
	if nilCap.Kind() != "" || nilCap.Error() != string(regex.ErrCapabilityUnavailable) || errors.Is(nilCap, regex.ErrCapabilityUnavailable) || errors.Unwrap(nilCap) != nil {
		t.Fatalf("unexpected nil CapabilityUnavailableError behavior: %q", nilCap.Error())
	}

	cause := errors.New("underlying cause")
	cases := []struct {
		name       string
		err        error
		wantKind   error
		wantUnwrap error
		wantSubstr []string
	}{
		{
			name: "InvalidPatternError full",
			err: &regex.InvalidPatternError{
				Engine:    "go-regexp",
				Dialect:   regex.DialectERE,
				Pattern:   "a\x00b",
				Origin:    "pack.island",
				Offset:    1,
				HasOffset: true,
				Detail:    "pattern contains NUL byte",
				Err:       cause,
			},
			wantKind:   regex.ErrInvalidPattern,
			wantUnwrap: cause,
			wantSubstr: []string{"go-regexp/ERE", "pack.island", "byte 1", `"a\x00b"`, "NUL byte"},
		},
		{
			name: "InvalidPatternError dialect and err only",
			err: &regex.InvalidPatternError{
				Dialect: regex.DialectBRE,
				Err:     cause,
			},
			wantKind:   regex.ErrInvalidPattern,
			wantUnwrap: cause,
			wantSubstr: []string{"(BRE)", "underlying cause"},
		},
		{
			name: "InvalidPatternError engine only",
			err: &regex.InvalidPatternError{
				Engine: "custom",
			},
			wantKind:   regex.ErrInvalidPattern,
			wantSubstr: []string{"(custom)"},
		},
		{
			name: "PatternTooCostlyError observed",
			err: &regex.PatternTooCostlyError{
				Engine:      "go-regexp",
				Dialect:     regex.DialectGo,
				Phase:       "compile",
				Limit:       "nesting",
				Bound:       256,
				Observed:    300,
				HasObserved: true,
				Origin:      "grep",
				Err:         cause,
			},
			wantKind:   regex.ErrPatternTooCostly,
			wantUnwrap: cause,
			wantSubstr: []string{"go-regexp/Go", "during compile", "from grep", "nesting 300 exceeds bound 256"},
		},
		{
			name: "PatternTooCostlyError without observed",
			err: &regex.PatternTooCostlyError{
				Engine: "pcre2",
				Phase:  "match",
				Limit:  "match_steps",
				Bound:  10_000_000,
			},
			wantKind:   regex.ErrPatternTooCostly,
			wantSubstr: []string{"(pcre2)", "during match", "match_steps exceeded bound 10000000"},
		},
		{
			name: "PatternTooCostlyError dialect and err only",
			err: &regex.PatternTooCostlyError{
				Dialect: regex.DialectPerl,
				Err:     cause,
			},
			wantKind:   regex.ErrPatternTooCostly,
			wantUnwrap: cause,
			wantSubstr: []string{"(PCRE2)", "underlying cause"},
		},
		{
			name: "EngineFailedError full",
			err: &regex.EngineFailedError{
				Engine:  "custom",
				Dialect: regex.DialectPerl,
				Origin:  "diff",
				Detail:  "invalid span",
				Err:     cause,
			},
			wantKind:   regex.ErrEngineFailed,
			wantUnwrap: cause,
			wantSubstr: []string{"custom/PCRE2", "from diff", "invalid span"},
		},
		{
			name: "EngineFailedError dialect and err",
			err: &regex.EngineFailedError{
				Dialect: regex.DialectERE,
				Err:     cause,
			},
			wantKind:   regex.ErrEngineFailed,
			wantUnwrap: cause,
			wantSubstr: []string{"(ERE)", "underlying cause"},
		},
		{
			name: "EngineFailedError engine only",
			err: &regex.EngineFailedError{
				Engine: "boolean",
			},
			wantKind:   regex.ErrEngineFailed,
			wantSubstr: []string{"(boolean)"},
		},
		{
			name: "CapabilityUnavailableError full",
			err: &regex.CapabilityUnavailableError{
				Capability: "subject_context",
				Dialect:    regex.DialectGo,
				Detail:     "not supported",
			},
			wantKind:   regex.ErrCapabilityUnavailable,
			wantSubstr: []string{"(subject_context)", "for dialect Go", "not supported"},
		},
	}

	for _, tc := range cases {
		if !errors.Is(tc.err, tc.wantKind) {
			t.Fatalf("%s: errors.Is(%v, %v) = false", tc.name, tc.err, tc.wantKind)
		}
		for _, other := range sentinels {
			if other != tc.wantKind && errors.Is(tc.err, other) {
				t.Fatalf("%s: errors.Is(%v, %v) = true, want false", tc.name, tc.err, other)
			}
		}
		if kd, ok := tc.err.(interface{ Kind() regex.ErrorKind }); !ok || error(kd.Kind()) != tc.wantKind {
			t.Fatalf("%s: Kind() mismatch", tc.name)
		}
		if tc.wantUnwrap != nil && !errors.Is(tc.err, tc.wantUnwrap) {
			t.Fatalf("%s: expected Unwrap to match %v", tc.name, tc.wantUnwrap)
		}
		msg := tc.err.Error()
		for _, sub := range tc.wantSubstr {
			if !strings.Contains(msg, sub) {
				t.Fatalf("%s: Error() = %q, missing substring %q", tc.name, msg, sub)
			}
		}
	}
}

func TestErrorSentinelRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		pat := rapid.String().Draw(rt, "pat")
		origin := rapid.String().Draw(rt, "origin")
		detail := rapid.String().Draw(rt, "detail")
		offset := rapid.IntRange(0, 1024).Draw(rt, "offset")
		hasOff := rapid.Bool().Draw(rt, "hasOff")

		err := &regex.InvalidPatternError{
			Engine:    "prop",
			Dialect:   regex.DialectERE,
			Pattern:   pat,
			Origin:    origin,
			Offset:    offset,
			HasOffset: hasOff,
			Detail:    detail,
		}
		if !errors.Is(err, regex.ErrInvalidPattern) {
			rt.Fatal("InvalidPatternError must match ErrInvalidPattern")
		}
		if errors.Is(err, regex.ErrPatternTooCostly) || errors.Is(err, regex.ErrEngineFailed) || errors.Is(err, regex.ErrCapabilityUnavailable) {
			rt.Fatal("InvalidPatternError matched wrong sentinel")
		}
		if err.Error() == "" {
			rt.Fatal("Error() must be non-empty")
		}
	})
}
