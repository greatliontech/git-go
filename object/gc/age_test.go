package gc_test

import (
	"testing"
	"time"

	"github.com/greatliontech/git-go/object/gc"
	"pgregory.net/rapid"
)

func TestKeptAge(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	step := time.Second
	prevFuture := t0.Add(10 * time.Second)

	// Reachable objects advance to max(hadAge, switchTime).
	oldAge := t0.Add(-1 * time.Hour)
	if got := gc.KeptAge(oldAge, t0, true, step); !got.Equal(t0) {
		t.Fatalf("KeptAge(reachable, switch>prev) = %v, want %v", got, t0)
	}
	if got := gc.KeptAge(prevFuture, t0, true, step); !got.Equal(prevFuture) {
		t.Fatalf("KeptAge(reachable, prev>switch) = %v, want %v", got, prevFuture)
	}

	// Unreachable objects outside (switchTime, switchTime + step) preserve exact hadAge.
	oldSubSecAge := t0.Add(-10*time.Second + 500*time.Millisecond)
	if got := gc.KeptAge(oldSubSecAge, t0, false, step); !got.Equal(oldSubSecAge) {
		t.Fatalf("KeptAge(unreachable before switchTime) = %v, want %v", got, oldSubSecAge)
	}
	futureSubSecAge := t0.Add(10*time.Second + 500*time.Millisecond)
	if got := gc.KeptAge(futureSubSecAge, t0, false, step); !got.Equal(futureSubSecAge) {
		t.Fatalf("KeptAge(unreachable after switchTime+step) = %v, want %v", got, futureSubSecAge)
	}
	if got := gc.KeptAge(t0, t0, false, step); !got.Equal(t0) {
		t.Fatalf("KeptAge(unreachable at switchTime) = %v, want %v", got, t0)
	}
	if got := gc.KeptAge(t0.Add(step), t0, false, step); !got.Equal(t0.Add(step)) {
		t.Fatalf("KeptAge(unreachable at switchTime+step) = %v, want %v", got, t0.Add(step))
	}

	// Unreachable objects strictly inside (switchTime, switchTime + step) round up to switchTime + step.
	insideStepAge := t0.Add(500 * time.Millisecond)
	if got := gc.KeptAge(insideStepAge, t0, false, step); !got.Equal(t0.Add(step)) {
		t.Fatalf("KeptAge(inside (switchTime, switchTime+step)) = %v, want %v", got, t0.Add(step))
	}
	if got := gc.KeptAge(oldAge, t0, true, 0); !got.Equal(t0) {
		t.Fatalf("KeptAge(step=0) = %v, want %v", got, t0)
	}

	rapid.Check(t, func(rt *rapid.T) {
		hadNs := rapid.Int64Range(-1e12, 1e12).Draw(rt, "hadNs")
		swNs := rapid.Int64Range(-1e12, 1e12).Draw(rt, "swNs")
		stepNs := rapid.Int64Range(-10, 1e9).Draw(rt, "stepNs")
		reachable := rapid.Bool().Draw(rt, "reachable")

		had := time.Unix(1700000000, 0).UTC().Add(time.Duration(hadNs))
		sw := time.Unix(1700000000, 0).UTC().Add(time.Duration(swNs))
		got := gc.KeptAge(had, sw, reachable, time.Duration(stepNs))
		if got.Before(had) {
			rt.Fatalf("KeptAge(%v, %v, %v, %d) = %v < hadAge", had, sw, reachable, stepNs, got)
		}
		if reachable && got.Before(sw) {
			rt.Fatalf("KeptAge(reachable) = %v < switchTime %v", got, sw)
		}
	})
}
