package objloose

import "time"

type fixedTestClock struct {
	now  time.Time
	step time.Duration
}

func (c fixedTestClock) Now() time.Time      { return c.now }
func (c fixedTestClock) Step() time.Duration { return c.step }
