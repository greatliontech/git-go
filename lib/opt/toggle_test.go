package opt_test

import (
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestToggleZeroValueStatesAndResolution(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-responsibilities",
		"REQ-architecture-plain-options",
	)

	var zero opt.Toggle
	if zero != opt.ToggleUnset {
		t.Fatalf("zero Toggle = %v, want ToggleUnset", zero)
	}

	cases := []struct {
		name     string
		toggle   opt.Toggle
		valid    bool
		set      bool
		isTrue   bool
		isFalse  bool
		getVal   bool
		getOK    bool
		resFalse bool
		resTrue  bool
		str      string
	}{
		{
			name:     "unset",
			toggle:   opt.ToggleUnset,
			valid:    true,
			set:      false,
			isTrue:   false,
			isFalse:  false,
			getVal:   false,
			getOK:    false,
			resFalse: false,
			resTrue:  true,
			str:      "unset",
		},
		{
			name:     "false",
			toggle:   opt.ToggleFalse,
			valid:    true,
			set:      true,
			isTrue:   false,
			isFalse:  true,
			getVal:   false,
			getOK:    true,
			resFalse: false,
			resTrue:  false,
			str:      "false",
		},
		{
			name:     "true",
			toggle:   opt.ToggleTrue,
			valid:    true,
			set:      true,
			isTrue:   true,
			isFalse:  false,
			getVal:   true,
			getOK:    true,
			resFalse: true,
			resTrue:  true,
			str:      "true",
		},
		{
			name:     "invalid-99",
			toggle:   opt.Toggle(99),
			valid:    false,
			set:      false,
			isTrue:   false,
			isFalse:  false,
			getVal:   false,
			getOK:    false,
			resFalse: false,
			resTrue:  true,
			str:      "Toggle(99)",
		},
	}

	for _, tc := range cases {
		if got := tc.toggle.Valid(); got != tc.valid {
			t.Fatalf("%s: Valid() = %v, want %v", tc.name, got, tc.valid)
		}
		if got := tc.toggle.IsSet(); got != tc.set {
			t.Fatalf("%s: IsSet() = %v, want %v", tc.name, got, tc.set)
		}
		if got := tc.toggle.IsTrue(); got != tc.isTrue {
			t.Fatalf("%s: IsTrue() = %v, want %v", tc.name, got, tc.isTrue)
		}
		if got := tc.toggle.IsFalse(); got != tc.isFalse {
			t.Fatalf("%s: IsFalse() = %v, want %v", tc.name, got, tc.isFalse)
		}
		if v, ok := tc.toggle.Get(); v != tc.getVal || ok != tc.getOK {
			t.Fatalf("%s: Get() = (%v, %v), want (%v, %v)", tc.name, v, ok, tc.getVal, tc.getOK)
		}
		if got := tc.toggle.Resolve(false); got != tc.resFalse {
			t.Fatalf("%s: Resolve(false) = %v, want %v", tc.name, got, tc.resFalse)
		}
		if got := tc.toggle.Resolve(true); got != tc.resTrue {
			t.Fatalf("%s: Resolve(true) = %v, want %v", tc.name, got, tc.resTrue)
		}
		if got := tc.toggle.String(); got != tc.str {
			t.Fatalf("%s: String() = %q, want %q", tc.name, got, tc.str)
		}
	}

	if opt.ToggleOf(false) != opt.ToggleFalse || opt.ToggleOf(true) != opt.ToggleTrue {
		t.Fatalf("ToggleOf mismatch: false=%v true=%v", opt.ToggleOf(false), opt.ToggleOf(true))
	}

	rapid.Check(t, func(rt *rapid.T) {
		b := rapid.Bool().Draw(rt, "b")
		fb := rapid.Bool().Draw(rt, "fb")
		tg := opt.ToggleOf(b)
		if !tg.Valid() || !tg.IsSet() || tg.Resolve(fb) != b {
			rt.Fatalf("ToggleOf(%v) violated set/resolve contract", b)
		}
		raw := opt.Toggle(rapid.Uint8().Draw(rt, "raw"))
		if raw.Valid() != (raw == opt.ToggleUnset || raw == opt.ToggleFalse || raw == opt.ToggleTrue) {
			rt.Fatalf("Toggle(%d).Valid() = %v", raw, raw.Valid())
		}
	})
}
