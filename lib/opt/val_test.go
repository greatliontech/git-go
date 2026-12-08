package opt_test

import (
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestValZeroAmbiguousValuesComparabilityAndCopyIsolation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-responsibilities",
		"REQ-architecture-plain-options",
	)

	var unsetInt opt.Val[int]
	if unsetInt != opt.Unset[int]() || unsetInt.IsSet() {
		t.Fatalf("zero Val[int] = %+v, want unset", unsetInt)
	}
	if v, ok := unsetInt.Get(); v != 0 || ok {
		t.Fatalf("unset Get() = (%d, %v), want (0, false)", v, ok)
	}
	if got := unsetInt.ValueOr(42); got != 42 {
		t.Fatalf("unset ValueOr(42) = %d, want 42", got)
	}
	if got := unsetInt.ValueOrZero(); got != 0 {
		t.Fatalf("unset ValueOrZero() = %d, want 0", got)
	}
	if unsetInt.String() != "<unset>" {
		t.Fatalf("unset String() = %q, want <unset>", unsetInt.String())
	}

	explicitZero := opt.Of(0)
	if !explicitZero.IsSet() || explicitZero == unsetInt {
		t.Fatalf("Of(0) must be set and unequal to Unset[int]()")
	}
	if v, ok := explicitZero.Get(); v != 0 || !ok {
		t.Fatalf("Of(0).Get() = (%d, %v), want (0, true)", v, ok)
	}
	if got := explicitZero.ValueOr(42); got != 0 {
		t.Fatalf("Of(0).ValueOr(42) = %d, want 0", got)
	}
	if got := explicitZero.ValueOrZero(); got != 0 {
		t.Fatalf("Of(0).ValueOrZero() = %d, want 0", got)
	}
	if explicitZero.String() != "0" {
		t.Fatalf("Of(0).String() = %q, want 0", explicitZero.String())
	}

	explicitEmpty := opt.Of("")
	if !explicitEmpty.IsSet() || explicitEmpty == opt.Unset[string]() || explicitEmpty.ValueOr("fallback") != "" {
		t.Fatalf("Of(\"\") failed zero-string distinction")
	}
	if opt.FromCond("x", false) != opt.Unset[string]() || opt.FromCond("x", true) != opt.Of("x") {
		t.Fatalf("FromCond mismatch")
	}

	// Shallow copy of a struct embedding Val[T] never aliases state.
	type sampleOpts struct {
		MaxDepth opt.Val[int]
	}
	base := sampleOpts{MaxDepth: opt.Of(3)}
	derived := base
	derived.MaxDepth = opt.Of(0)
	if base.MaxDepth != opt.Of(3) || derived.MaxDepth != opt.Of(0) {
		t.Fatalf("value-copy isolation failed: base=%v derived=%v", base, derived)
	}

	// Map-key comparability works directly at compile time and runtime.
	seen := map[opt.Val[int]]string{
		opt.Unset[int](): "unset",
		opt.Of(0):        "zero",
		opt.Of(7):        "seven",
	}
	if len(seen) != 3 || seen[unsetInt] != "unset" || seen[explicitZero] != "zero" {
		t.Fatalf("map comparability mismatch: %v", seen)
	}

	// Composite value structs containing slices also instantiate Val[T] cleanly.
	type compositeVal struct {
		Items []string
	}
	var unsetComp opt.Val[compositeVal]
	setZeroComp := opt.Of(compositeVal{})
	if unsetComp.IsSet() || !setZeroComp.IsSet() {
		t.Fatal("composite Val[T] IsSet() mismatch")
	}

	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.Int().Draw(rt, "n")
		fb := rapid.Int().Draw(rt, "fb")
		set := rapid.Bool().Draw(rt, "set")
		v := opt.FromCond(n, set)
		if v.IsSet() != set {
			rt.Fatalf("IsSet() = %v, want %v", v.IsSet(), set)
		}
		got, ok := v.Get()
		if ok != set {
			rt.Fatalf("Get() ok = %v, want %v", ok, set)
		}
		if set {
			if got != n || v.ValueOr(fb) != n || v.ValueOrZero() != n || v != opt.Of(n) {
				rt.Fatalf("set Val(%d) violated accessors", n)
			}
		} else {
			if got != 0 || v.ValueOr(fb) != fb || v.ValueOrZero() != 0 || v != opt.Unset[int]() {
				rt.Fatalf("unset Val violated zero/fallback invariants")
			}
		}
	})
}
