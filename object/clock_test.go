package object_test

import (
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func TestClockAndAgeRules(t *testing.T) {
	t.Parallel()

	sys := object.SystemClock()
	if sys.Step() != time.Nanosecond {
		t.Fatalf("SystemClock().Step() = %v, want 1ns", sys.Step())
	}
	if sys.Now().IsZero() {
		t.Fatalf("SystemClock().Now() is zero")
	}

	fixed := time.Date(2026, 5, 1, 8, 30, 0, 0, time.UTC)
	cf := object.ClockFunc(func() time.Time { return fixed })
	if !cf.Now().Equal(fixed) || cf.Step() != time.Nanosecond {
		t.Fatalf("ClockFunc = (Now=%v, Step=%v), want (%v, 1ns)", cf.Now(), cf.Step(), fixed)
	}
	var nilCF object.ClockFunc
	if nilCF.Now().IsZero() || nilCF.Step() != time.Nanosecond {
		t.Fatalf("nil ClockFunc = (Now=%v, Step=%v), want non-zero and 1ns", nilCF.Now(), nilCF.Step())
	}
	fc := object.FixedClock(fixed)
	if !fc.Now().Equal(fixed) || fc.Step() != time.Nanosecond || fc != object.FixedClock(fixed) {
		t.Fatalf("FixedClock = (Now=%v, Step=%v), want (%v, 1ns)", fc.Now(), fc.Step(), fixed)
	}

	t0 := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	step := time.Second

	prevPast := t0.Add(-5 * time.Second)
	if got := object.RefreshAge(prevPast, t0, step); !got.Equal(t0) {
		t.Fatalf("RefreshAge(past) = %v, want %v", got, t0)
	}
	if got := object.RefreshAge(t0, t0, step); !got.Equal(t0.Add(step)) {
		t.Fatalf("RefreshAge(now) = %v, want %v", got, t0.Add(step))
	}
	prevFuture := t0.Add(10 * time.Second)
	if got := object.RefreshAge(prevFuture, t0, step); !got.Equal(prevFuture.Add(step)) {
		t.Fatalf("RefreshAge(future) = %v, want %v", got, prevFuture.Add(step))
	}
	if got := object.RefreshAge(t0, t0, 0); !got.Equal(t0.Add(time.Nanosecond)) {
		t.Fatalf("RefreshAge(step=0) = %v, want %v", got, t0.Add(time.Nanosecond))
	}
	if got := object.RefreshAge(t0, t0, -time.Second); !got.Equal(t0.Add(time.Nanosecond)) {
		t.Fatalf("RefreshAge(step<0) = %v, want %v", got, t0.Add(time.Nanosecond))
	}

	rapid.Check(t, func(rt *rapid.T) {
		prevNs := rapid.Int64Range(-1e15, 1e15).Draw(rt, "prevNs")
		nowNs := rapid.Int64Range(-1e15, 1e15).Draw(rt, "nowNs")
		rawStep := time.Duration(rapid.Int64Range(-1e9, 10e9).Draw(rt, "stepNs"))

		prev := time.Unix(0, prevNs).UTC()
		now := time.Unix(0, nowNs).UTC()
		effStep := rawStep
		if effStep <= 0 {
			effStep = time.Nanosecond
		}

		got := object.RefreshAge(prev, now, rawStep)
		minNext := prev.Add(effStep)
		if got.Before(minNext) {
			rt.Fatalf("RefreshAge(%v, %v, %v) = %v < prev+effStep (%v)", prev, now, rawStep, got, minNext)
		}
		if got.Before(now) {
			rt.Fatalf("RefreshAge(%v, %v, %v) = %v < now (%v)", prev, now, rawStep, got, now)
		}
		if now.After(minNext) && !got.Equal(now) {
			rt.Fatalf("RefreshAge(%v, %v, %v) = %v, want now %v", prev, now, rawStep, got, now)
		}
		if !now.After(minNext) && !got.Equal(minNext) {
			rt.Fatalf("RefreshAge(%v, %v, %v) = %v, want minNext %v", prev, now, rawStep, got, minNext)
		}
	})
}
