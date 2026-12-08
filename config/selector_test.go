package config_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestValueSelectorConstructorsCancellationAndRuntimeFailure(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-value-pattern",
		"REQ-config-pattern-invalid",
		"REQ-config-precedence",
	)

	ctx := context.Background()
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()

	key := config.MustParseKey("core.x")
	valuelessEntry := config.Entry{Key: key, Valueless: true}
	emptyEntry := config.Entry{Key: key, Value: ""}
	helloEntry := config.Entry{Key: key, Value: "hello"}

	// SelectAllValues, SelectFixedValue, SelectValueless, SelectValueMatcher.
	if !config.SelectAllValues().Matches(valuelessEntry) || !config.SelectAllValues().Matches(helloEntry) {
		t.Fatal("SelectAllValues must match both valueless and valued entries")
	}
	if config.SelectFixedValue("").Matches(valuelessEntry) || !config.SelectFixedValue("").Matches(emptyEntry) {
		t.Fatal("SelectFixedValue(\"\") must match explicit empty value and reject valueless entry")
	}
	if !config.SelectValueless().Matches(valuelessEntry) || config.SelectValueless().Matches(emptyEntry) {
		t.Fatal("SelectValueless() must match only valueless entries")
	}
	if err := config.SelectFixedValue("a\x00b").Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("SelectFixedValue(NUL).Validate() = %v, want ErrInvalidConfig", err)
	}
	if err := config.SelectValueMatcher(nil, false).Validate(); !errors.Is(err, config.ErrInvalidPattern) {
		t.Fatalf("SelectValueMatcher(nil).Validate() = %v, want ErrInvalidPattern", err)
	}

	prefixMatcher := pattern.Func(func(s string) bool { return strings.HasPrefix(s, "hel") })
	if !config.SelectValueMatcher(prefixMatcher, false).Matches(helloEntry) {
		t.Fatal("SelectValueMatcher(prefix) failed to match hello")
	}
	if config.SelectValueMatcher(prefixMatcher, true).Matches(helloEntry) {
		t.Fatal("negated SelectValueMatcher(prefix) falsely matched hello")
	}
	emptyMatcher := pattern.Func(func(s string) bool { return s == "" })
	if !config.SelectValueMatcher(emptyMatcher, false).Matches(valuelessEntry) {
		t.Fatal("SelectValueMatcher must treat valueless entry as empty string")
	}

	// 1. Fixed NUL byte precedes cancelled context; valid fixed selector honors cancelled context.
	if _, err := config.CompileValueSelector(cancCtx, "a\x00b", true, nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("CompileValueSelector(fixed NUL, cancelled) = %v, want ErrInvalidConfig", err)
	}
	if _, err := config.CompileValueSelector(cancCtx, "plain", true, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("CompileValueSelector(fixed, cancelled) = %v, want context.Canceled", err)
	}

	// 2. Invalid regex precedes cancelled context; valid regex honors cancelled context; nil compiler fails with ErrInvalidPattern.
	if _, err := config.CompileValueSelector(cancCtx, "![unclosed", false, newPOSIXTestCompiler()); !errors.Is(err, config.ErrInvalidPattern) {
		t.Fatalf("CompileValueSelector(invalid regex, cancelled) = %v, want ErrInvalidPattern", err)
	}
	if _, err := config.CompileValueSelector(cancCtx, "^ok$", false, newPOSIXTestCompiler()); !errors.Is(err, context.Canceled) || errors.Is(err, config.ErrInvalidPattern) {
		t.Fatalf("CompileValueSelector(valid regex, cancelled) = %v, want context.Canceled without ErrInvalidPattern", err)
	}
	if _, err := config.CompileValueSelector(ctx, "^ok$", false, nil); !errors.Is(err, config.ErrInvalidPattern) || !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("CompileValueSelector(nil compiler) = %v, want ErrInvalidPattern wrapping regex.ErrCapabilityUnavailable", err)
	}
	nilMatcherComp := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return nil, nil
	})
	if _, err := config.CompileValueSelector(cancCtx, "^ok$", false, nilMatcherComp); !errors.Is(err, config.ErrInvalidPattern) || !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("CompileValueSelector(nil matcher, cancelled) = %v, want ErrInvalidPattern wrapping regex.ErrCapabilityUnavailable", err)
	}
	if err := config.SelectRegexMatcher(nil, false).Validate(); !errors.Is(err, config.ErrInvalidPattern) {
		t.Fatalf("SelectRegexMatcher(nil).Validate() = %v, want ErrInvalidPattern", err)
	}

	// 3. Negated runtime Search failure and cancellation are NEVER inverted into a positive match.
	errCostly := &regex.PatternTooCostlyError{
		Engine:  "test",
		Dialect: regex.DialectERE,
		Phase:   "match",
		Limit:   "match_steps",
		Bound:   10,
	}
	failingMatcher := regex.NewBooleanMatcher(false, func(_ context.Context, _ string) (bool, error) {
		return false, errCostly
	})
	negatedFailingSel := config.SelectRegexMatcher(failingMatcher, true)

	if matched, err := negatedFailingSel.MatchEntry(ctx, helloEntry); matched || !errors.Is(err, regex.ErrPatternTooCostly) {
		t.Fatalf("negated MatchEntry(failing) = (%v, %v), want (false, ErrPatternTooCostly)", matched, err)
	}
	if negatedFailingSel.Matches(helloEntry) {
		t.Fatal("negated Matches(failing) = true, want false")
	}

	okSel, err := config.CompileValueSelector(ctx, "!^nope$", false, newPOSIXTestCompiler())
	if err != nil {
		t.Fatalf("CompileValueSelector: %v", err)
	}
	if matched, err := okSel.MatchEntry(cancCtx, helloEntry); matched || !errors.Is(err, context.Canceled) {
		t.Fatalf("negated MatchEntry(cancelled) = (%v, %v), want (false, context.Canceled)", matched, err)
	}

	// 4. Malformed span from custom SelectRegexMatcher is rejected via regex.ValidateMatch
	// with regex.ErrEngineFailed rather than silently selecting or inverting under negation.
	badSpanMatcher := badSpanRegexMatcher{}
	for _, neg := range []bool{false, true} {
		badSel := config.SelectRegexMatcher(badSpanMatcher, neg)
		if matched, err := badSel.MatchEntry(ctx, helloEntry); matched || !errors.Is(err, regex.ErrEngineFailed) {
			t.Fatalf("MatchEntry(badSpanMatcher, neg=%v) = (%v, %v), want (false, ErrEngineFailed)", neg, matched, err)
		}
		if badSel.Matches(helloEntry) {
			t.Fatalf("Matches(badSpanMatcher, neg=%v) = true, want false", neg)
		}
	}
}

type badSpanRegexMatcher struct{}

func (badSpanRegexMatcher) Capabilities() regex.Capabilities {
	return regex.Capabilities{Ranges: true}
}

func (badSpanRegexMatcher) Search(_ context.Context, _ regex.Request) (regex.Match, error) {
	return regex.Match{
		Matched: true,
		Range:   regex.Span{Start: 0, End: 999, Matched: true},
	}, nil
}

func TestValueSelectorRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-value-pattern")

	ctx := context.Background()
	comp := newPOSIXTestCompiler()
	key := config.MustParseKey("core.test")

	rapid.Check(t, func(rt *rapid.T) {
		val := drawConfigValue(rt, "val")
		valueless := rapid.Bool().Draw(rt, "valueless")
		entry := config.Entry{
			Key:       key,
			Value:     val,
			Valueless: valueless,
		}

		pat := rapid.SampledFrom([]string{"^true$", "origin", "line", "^$"}).Draw(rt, "pat")
		posSel, err := config.CompileValueSelector(ctx, pat, false, comp)
		if err != nil {
			rt.Fatalf("CompileValueSelector(%q): %v", pat, err)
		}
		negSel, err := config.CompileValueSelector(ctx, "!"+pat, false, comp)
		if err != nil {
			rt.Fatalf("CompileValueSelector(!%q): %v", pat, err)
		}

		posMatch, err := posSel.MatchEntry(ctx, entry)
		if err != nil {
			rt.Fatalf("posSel.MatchEntry: %v", err)
		}
		negMatch, err := negSel.MatchEntry(ctx, entry)
		if err != nil {
			rt.Fatalf("negSel.MatchEntry: %v", err)
		}
		if posMatch == negMatch {
			rt.Fatalf("negation did not invert valid match for pat=%q entry=%+v", pat, entry)
		}

		fixedSel, err := config.CompileValueSelector(ctx, val, true, nil)
		if err != nil {
			rt.Fatalf("CompileValueSelector(fixed): %v", err)
		}
		if fixedSel.Matches(entry) != !valueless {
			rt.Fatalf("fixed selector mismatch for val=%q valueless=%v", val, valueless)
		}
	})
}
