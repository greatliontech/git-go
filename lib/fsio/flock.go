package fsio

import (
	"context"
	"os"
	"time"
)

// LockFileShared acquires a blocking shared advisory file lock on f.
func LockFileShared(f *os.File) error {
	if f == nil {
		return os.ErrInvalid
	}
	return platformLockFile(f, false)
}

// LockFileExclusive acquires a blocking exclusive advisory file lock on f.
func LockFileExclusive(f *os.File) error {
	if f == nil {
		return os.ErrInvalid
	}
	return platformLockFile(f, true)
}

// UnlockFile releases a shared or exclusive file lock previously acquired on f.
func UnlockFile(f *os.File) error {
	if f == nil {
		return os.ErrInvalid
	}
	return platformUnlockFile(f)
}

// WaitBackoffStep sleeps up to min(time.Until(deadline), backoff) while doubling
// backoff from an initial 1ms step up to maxBackoff, returning `(nextBackoff,
// true, nil)` when another retry step may proceed, `(backoff, false, nil)` when
// deadline has elapsed, or `(backoff, false, ctx.Err())` when ctx cancels.
func WaitBackoffStep(ctx context.Context, deadline time.Time, backoff, maxBackoff time.Duration) (time.Duration, bool, error) {
	if ctx == nil {
		panic("fsio: nil context.Context in WaitBackoffStep is misuse")
	}
	if err := ctx.Err(); err != nil {
		return backoff, false, err
	}
	if backoff <= 0 {
		backoff = time.Millisecond
	}
	if maxBackoff <= 0 {
		maxBackoff = 10 * time.Millisecond
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		return backoff, false, nil
	}
	waitStep := min(rem, backoff)
	next := backoff
	if next < maxBackoff {
		next = min(next*2, maxBackoff)
	}
	timer := time.NewTimer(waitStep)
	select {
	case <-ctx.Done():
		timer.Stop()
		return next, false, ctx.Err()
	case <-timer.C:
		return next, true, nil
	}
}
