// Package gc provides store-agnostic reachability closure computation,
// mark-and-sweep garbage collection, root-source composition, context-tracked
// maintenance-lock coordination, and kept-object age helpers.
//
// It operates purely over object-graph and optional promisor/shallow store
// capabilities without pack or multi-pack-index format dependencies, so
// non-pack backends (such as database or cloud object stores) can run
// reachability and sweep passes directly. Pack and MIDX physical compaction
// lives in package repack.
package gc

import "time"

// KeptAge computes the effective retained age for an object kept across a
// compaction or removal switch at switchTime with filesystem mtime granularity step.
//
// When reachableFromRoot is true, the kept age is max(hadAge, switchTime).
// When reachableFromRoot is false, hadAge is preserved unless hadAge fell
// strictly inside the open interval (switchTime, switchTime + step), in which
// case it is rounded up to switchTime + step so sub-step age ordering relative
// to switchTime is not lost.
func KeptAge(hadAge, switchTime time.Time, reachableFromRoot bool, step time.Duration) time.Time {
	if step <= 0 {
		step = time.Nanosecond
	}
	if reachableFromRoot {
		if switchTime.After(hadAge) {
			return switchTime
		}
		return hadAge
	}
	upper := switchTime.Add(step)
	if hadAge.After(switchTime) && hadAge.Before(upper) {
		return upper
	}
	return hadAge
}
