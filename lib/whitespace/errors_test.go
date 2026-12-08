package whitespace

import (
	"errors"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestInvalidRuleErrorFormattingAndMatching(t *testing.T) {
	t.Parallel()

	if ErrInvalidRule.Error() != "whitespace: invalid rule" {
		t.Fatalf("ErrInvalidRule.Error() = %q", ErrInvalidRule.Error())
	}

	var nilErr *InvalidRuleError
	if got := nilErr.Error(); got != "<nil>" {
		t.Fatalf("nil InvalidRuleError.Error() = %q, want <nil>", got)
	}
	if errors.Is(nilErr, ErrInvalidRule) {
		t.Fatal("typed nil *InvalidRuleError must not match ErrInvalidRule")
	}

	cases := []*InvalidRuleError{
		{Option: "whitespace.tabwidth", Value: "0", Reason: "out of range"},
		{Option: "Rule.Flags", Reason: "mutually exclusive"},
		{Reason: "bad rule"},
		{},
	}
	otherErr := errors.New("other")
	for _, tc := range cases {
		if !errors.Is(tc, ErrInvalidRule) {
			t.Fatalf("expected errors.Is(%#v, ErrInvalidRule)", tc)
		}
		if errors.Is(tc, otherErr) {
			t.Fatalf("unexpected match with unrelated error for %#v", tc)
		}
		msg := tc.Error()
		if msg == "" || msg == "<nil>" {
			t.Fatalf("unexpected Error() = %q for %#v", msg, tc)
		}
		if tc.Reason != "" && !strings.Contains(msg, tc.Reason) {
			t.Fatalf("Error() = %q missing Reason %q", msg, tc.Reason)
		}
	}
}

func TestInvalidRuleErrorProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		opt := rapid.String().Draw(t, "option")
		val := rapid.String().Draw(t, "value")
		reason := rapid.String().Draw(t, "reason")
		err := &InvalidRuleError{Option: opt, Value: val, Reason: reason}
		if !errors.Is(err, ErrInvalidRule) {
			t.Fatal("InvalidRuleError must match ErrInvalidRule")
		}
		if err.Error() == "" || err.Error() == "<nil>" {
			t.Fatalf("InvalidRuleError.Error() = %q", err.Error())
		}
	})
}
