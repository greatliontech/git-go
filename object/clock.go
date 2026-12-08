package object

import "time"

// Clock supplies wall-clock readings and filesystem mtime step granularity for
// object age calculations and grace-period pruning.
type Clock interface {
	Now() time.Time
	Step() time.Duration
}

// ClockFunc adapts a wall-clock callback (such as [time.Now]) to [Clock] with
// a 1-nanosecond step granularity. A nil ClockFunc falls back to [time.Now].
type ClockFunc func() time.Time

// Now returns f() when f is non-nil, or [time.Now] otherwise.
func (f ClockFunc) Now() time.Time {
	if f == nil {
		return time.Now()
	}
	return f()
}

// Step returns [time.Nanosecond].
func (f ClockFunc) Step() time.Duration {
	if f == nil {
		return time.Nanosecond
	}
	return time.Nanosecond
}

type fixedClock struct {
	now time.Time
}

func (c fixedClock) Now() time.Time      { return c.now }
func (c fixedClock) Step() time.Duration { return time.Nanosecond }

// FixedClock returns a comparable [Clock] that always reports now with a
// 1-nanosecond step granularity.
func FixedClock(now time.Time) Clock { return fixedClock{now: now} }

// SystemClock returns a [Clock] backed by [time.Now] with nanosecond step.
func SystemClock() Clock { return ClockFunc(time.Now) }

// RefreshAge computes the refreshed modification age for an existing object
// whose previous age was prev, ensuring strict advancement by at least step.
func RefreshAge(prev, now time.Time, step time.Duration) time.Time {
	if step <= 0 {
		step = time.Nanosecond
	}
	if nextAfterPrev := prev.Add(step); !now.After(nextAfterPrev) {
		return nextAfterPrev
	}
	return now
}
