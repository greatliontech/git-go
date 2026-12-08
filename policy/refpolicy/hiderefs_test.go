package refpolicy_test

import (
	"testing"

	"github.com/greatliontech/git-go/policy/refpolicy"
)

func TestParseHideRefRuleAndIsReferenceHidden(t *testing.T) {
	t.Parallel()

	rules := []refpolicy.HideRefRule{
		refpolicy.ParseHideRefRule("refs/hidden///"),
		refpolicy.ParseHideRefRule("!refs/hidden/public/"),
		refpolicy.ParseHideRefRule("^refs/namespaces/ns/refs/secret"),
	}
	if rules[0] != (refpolicy.HideRefRule{Prefix: "refs/hidden"}) {
		t.Fatalf("rules[0] = %+v", rules[0])
	}
	if rules[1] != (refpolicy.HideRefRule{Negated: true, Prefix: "refs/hidden/public"}) {
		t.Fatalf("rules[1] = %+v", rules[1])
	}
	if rules[2] != (refpolicy.HideRefRule{FullSpace: true, Prefix: "refs/namespaces/ns/refs/secret"}) {
		t.Fatalf("rules[2] = %+v", rules[2])
	}

	cases := []struct {
		stripped string
		full     string
		want     bool
	}{
		{stripped: "refs/heads/main", full: "refs/namespaces/ns/refs/heads/main", want: false},
		{stripped: "refs/hidden", full: "refs/hidden", want: true},
		{stripped: "refs/hidden/private/a", full: "refs/hidden/private/a", want: true},
		{stripped: "refs/hidden2", full: "refs/hidden2", want: false},
		{stripped: "refs/hidden/public", full: "refs/hidden/public", want: false},
		{stripped: "refs/hidden/public/x", full: "refs/hidden/public/x", want: false},
		{stripped: "refs/secret/x", full: "refs/namespaces/ns/refs/secret/x", want: true},
		{stripped: "", full: "", want: false},
	}
	for _, tc := range cases {
		if got := refpolicy.IsReferenceHidden(tc.stripped, tc.full, rules); got != tc.want {
			t.Errorf("IsReferenceHidden(%q, %q) = %v, want %v", tc.stripped, tc.full, got, tc.want)
		}
	}

	// Empty prefix rules ("", "/", "!", "^") match nothing rather than all references.
	for _, rawEmpty := range []string{"", "/", "!", "^", "!/", "^/"} {
		emptyRules := []refpolicy.HideRefRule{refpolicy.ParseHideRefRule(rawEmpty)}
		if refpolicy.IsReferenceHidden("refs/heads/main", "refs/heads/main", emptyRules) {
			t.Fatalf("expected empty prefix rule %q to match nothing", rawEmpty)
		}
	}
	negEmpty := []refpolicy.HideRefRule{
		refpolicy.ParseHideRefRule("refs/heads"),
		refpolicy.ParseHideRefRule("!"),
	}
	if !refpolicy.IsReferenceHidden("refs/heads/main", "refs/heads/main", negEmpty) {
		t.Fatalf("expected negated empty prefix rule '!' not to unhide refs/heads/main")
	}
}
