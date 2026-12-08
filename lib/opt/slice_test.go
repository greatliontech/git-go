package opt_test

import (
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"pgregory.net/rapid"
)

func TestSliceUnsetEmptyAndNoAliasing(t *testing.T) {
	t.Parallel()

	var zero opt.Slice[int]
	if zero.IsSet() || zero.Len() != 0 || zero.String() != "<unset>" {
		t.Fatalf("zero Slice = (%v, %d, %q)", zero.IsSet(), zero.Len(), zero.String())
	}
	if got, ok := zero.Get(); ok || got != nil {
		t.Fatalf("zero.Get() = (%v, %v), want (nil, false)", got, ok)
	}
	if !slices.Equal(zero.ValueOr([]int{1, 2}), []int{1, 2}) {
		t.Fatal("zero.ValueOr did not return fallback")
	}
	if opt.UnsetSlice[int]().IsSet() {
		t.Fatal("UnsetSlice must be unset")
	}

	empty := opt.SliceOf[int](nil)
	if !empty.IsSet() || empty.Len() != 0 || empty.String() != "[]" {
		t.Fatalf("SliceOf(nil) = (%v, %d, %q)", empty.IsSet(), empty.Len(), empty.String())
	}
	if got, ok := empty.Get(); !ok || len(got) != 0 {
		t.Fatalf("SliceOf(nil).Get() = (%v, %v), want (empty, true)", got, ok)
	}
	if len(empty.ValueOr([]int{9})) != 0 {
		t.Fatal("SliceOf(nil).ValueOr must return empty override, not fallback")
	}

	rapid.Check(t, func(rt *rapid.T) {
		in := rapid.SliceOf(rapid.Int()).Draw(rt, "in")
		orig := slices.Clone(in)
		s := opt.SliceOf(in)
		if len(in) > 0 {
			in[0] ^= 0x55aa
		}
		got, ok := s.Get()
		if !ok || !slices.Equal(got, orig) {
			rt.Fatalf("input mutation leaked into Slice: got=%v want=%v", got, orig)
		}
		if len(got) > 0 {
			got[0] ^= 0x33cc
		}
		got2, _ := s.Get()
		if !slices.Equal(got2, orig) {
			rt.Fatalf("Get() slice mutation leaked into Slice: got=%v want=%v", got2, orig)
		}
	})
}
