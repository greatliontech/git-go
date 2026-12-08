package maintenance

import (
	"fmt"
	"strings"
)

// TaskName identifies a maintenance task.
type TaskName string

const (
	// TaskGC identifies the full garbage-collection task ("gc").
	TaskGC TaskName = "gc"
	// TaskLooseObjects identifies the loose-object cleanup and batch-packing task ("loose-objects").
	TaskLooseObjects TaskName = "loose-objects"
	// TaskIncrementalRepack identifies the multi-pack-index incremental repack task ("incremental-repack").
	TaskIncrementalRepack TaskName = "incremental-repack"
	// TaskGeometricRepack identifies the geometric pack progression repack task ("geometric-repack").
	TaskGeometricRepack TaskName = "geometric-repack"
	// TaskCommitGraph identifies the commit-graph maintenance task ("commit-graph").
	TaskCommitGraph TaskName = "commit-graph"
	// TaskPackRefs identifies the reference packing or reftable compaction task ("pack-refs").
	TaskPackRefs TaskName = "pack-refs"
	// TaskReflogExpire identifies the reflog history expiration task ("reflog-expire").
	TaskReflogExpire TaskName = "reflog-expire"
	// TaskWorktreePrune identifies the stale linked-worktree administrative pruning task ("worktree-prune").
	TaskWorktreePrune TaskName = "worktree-prune"
	// TaskRerereGC identifies the recorded conflict-resolution expiration task ("rerere-gc").
	TaskRerereGC TaskName = "rerere-gc"
	// TaskPrefetch identifies the hidden remote prefetch task ("prefetch").
	TaskPrefetch TaskName = "prefetch"

	// TaskRefreshIndex identifies the explicit index stat-cache refresh task ("refresh-index").
	TaskRefreshIndex TaskName = "refresh-index"
	// TaskWriteBitmaps identifies the explicit reachability bitmap generation task ("write-bitmaps").
	TaskWriteBitmaps TaskName = "write-bitmaps"
	// TaskUpdateServerInfo identifies the explicit dumb-HTTP server-info update task ("server-info").
	TaskUpdateServerInfo TaskName = "server-info"
	// TaskRepack identifies the explicit pack rewrite task ("repack").
	TaskRepack TaskName = "repack"
	// TaskPrune identifies the explicit unreachable loose-object pruning task ("prune").
	TaskPrune TaskName = "prune"
	// TaskMIDX identifies the explicit multi-pack-index task ("midx").
	TaskMIDX TaskName = "midx"
)

func knownTasks() [16]TaskName {
	return [16]TaskName{
		TaskGC,
		TaskLooseObjects,
		TaskIncrementalRepack,
		TaskGeometricRepack,
		TaskCommitGraph,
		TaskPackRefs,
		TaskReflogExpire,
		TaskWorktreePrune,
		TaskRerereGC,
		TaskPrefetch,
		TaskRefreshIndex,
		TaskWriteBitmaps,
		TaskUpdateServerInfo,
		TaskRepack,
		TaskPrune,
		TaskMIDX,
	}
}

// Valid reports whether t is a recognized [TaskName].
func (t TaskName) Valid() bool {
	switch t {
	case TaskGC, TaskLooseObjects, TaskIncrementalRepack, TaskGeometricRepack,
		TaskCommitGraph, TaskPackRefs, TaskReflogExpire, TaskWorktreePrune,
		TaskRerereGC, TaskPrefetch, TaskRefreshIndex, TaskWriteBitmaps,
		TaskUpdateServerInfo, TaskRepack, TaskPrune, TaskMIDX:
		return true
	default:
		return false
	}
}

// IsNative reports whether t is one of the 10 native `git maintenance` tasks.
func (t TaskName) IsNative() bool {
	switch t {
	case TaskPrefetch, TaskLooseObjects, TaskIncrementalRepack, TaskGeometricRepack,
		TaskGC, TaskCommitGraph, TaskPackRefs, TaskReflogExpire,
		TaskWorktreePrune, TaskRerereGC:
		return true
	default:
		return false
	}
}

// ParseTaskName parses raw case-insensitively into a canonical [TaskName].
func ParseTaskName(raw string) (TaskName, bool) {
	lower := TaskName(strings.ToLower(strings.TrimSpace(raw)))
	if lower.Valid() {
		return lower, true
	}
	return "", false
}

// Phase identifies the foreground or background execution phase of a task step.
type Phase uint8

const (
	// PhaseForeground executes synchronous foreground maintenance steps.
	PhaseForeground Phase = iota + 1
	// PhaseBackground executes deferred or background-eligible maintenance steps.
	PhaseBackground
)

// Valid reports whether p is [PhaseForeground] or [PhaseBackground].
func (p Phase) Valid() bool {
	return p == PhaseForeground || p == PhaseBackground
}

// String returns the canonical phase label (`"foreground"` or `"background"`).
func (p Phase) String() string {
	switch p {
	case PhaseForeground:
		return "foreground"
	case PhaseBackground:
		return "background"
	default:
		return fmt.Sprintf("Phase(%d)", uint8(p))
	}
}

// Strategy selects the maintenance task strategy.
type Strategy uint8

const (
	// StrategyUnset leaves the maintenance strategy unspecified.
	StrategyUnset Strategy = iota
	// StrategyGeometric selects the geometric repack maintenance strategy.
	StrategyGeometric
	// StrategyGC selects the traditional garbage-collection maintenance strategy.
	StrategyGC
	// StrategyIncremental selects the incremental multi-pack-index maintenance strategy.
	StrategyIncremental
)

// Valid reports whether s is a defined [Strategy] (including [StrategyUnset]).
func (s Strategy) Valid() bool {
	return s <= StrategyIncremental
}

// String returns the canonical lowercase strategy name.
func (s Strategy) String() string {
	switch s {
	case StrategyUnset:
		return ""
	case StrategyGeometric:
		return "geometric"
	case StrategyGC:
		return "gc"
	case StrategyIncremental:
		return "incremental"
	default:
		return fmt.Sprintf("Strategy(%d)", uint8(s))
	}
}

// ParseStrategy parses raw case-insensitively (`"geometric"`, `"gc"`, or
// `"incremental"`), rejecting `"none"` and unknown values.
func ParseStrategy(raw string) (Strategy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "geometric":
		return StrategyGeometric, nil
	case "gc":
		return StrategyGC, nil
	case "incremental":
		return StrategyIncremental, nil
	default:
		return StrategyUnset, &InvalidOptionsError{
			Operation: "ParseStrategy",
			Option:    "Strategy",
			Value:     raw,
			Reason:    fmt.Sprintf("unknown maintenance strategy %q", raw),
		}
	}
}

// ScheduleFrequency orders scheduled maintenance frequencies (`hourly` >
// `daily` > `weekly` > `none`).
type ScheduleFrequency uint8

const (
	// ScheduleUnset leaves the schedule frequency unspecified.
	ScheduleUnset ScheduleFrequency = iota
	// ScheduleNone selects all unscheduled explicit tasks without frequency filtering.
	ScheduleNone
	// ScheduleWeekly selects tasks scheduled for weekly (and more frequent) runs.
	ScheduleWeekly
	// ScheduleDaily selects tasks scheduled for daily (and hourly) runs.
	ScheduleDaily
	// ScheduleHourly selects tasks scheduled for hourly runs.
	ScheduleHourly
)

// Valid reports whether f is a defined [ScheduleFrequency].
func (f ScheduleFrequency) Valid() bool {
	return f <= ScheduleHourly
}

// String returns the canonical lowercase schedule frequency name.
func (f ScheduleFrequency) String() string {
	switch f {
	case ScheduleUnset:
		return ""
	case ScheduleNone:
		return "none"
	case ScheduleWeekly:
		return "weekly"
	case ScheduleDaily:
		return "daily"
	case ScheduleHourly:
		return "hourly"
	default:
		return fmt.Sprintf("ScheduleFrequency(%d)", uint8(f))
	}
}

// ParseRequestedSchedule parses an explicit requested schedule frequency
// (`"hourly"`, `"daily"`, or `"weekly"`), rejecting `"none"` and unknown names
// as [*InvalidOptionsError].
func ParseRequestedSchedule(raw string) (ScheduleFrequency, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "hourly":
		return ScheduleHourly, nil
	case "daily":
		return ScheduleDaily, nil
	case "weekly":
		return ScheduleWeekly, nil
	default:
		return ScheduleUnset, &InvalidOptionsError{
			Operation: "ParseRequestedSchedule",
			Option:    "Schedule",
			Value:     raw,
			Reason:    fmt.Sprintf("unrecognized schedule frequency %q (want hourly, daily, or weekly)", raw),
		}
	}
}

// ParseConfiguredSchedule parses a configured `maintenance.<task>.schedule`
// value case-insensitively, mapping unknown names to [ScheduleNone].
func ParseConfiguredSchedule(raw string) ScheduleFrequency {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "hourly":
		return ScheduleHourly
	case "daily":
		return ScheduleDaily
	case "weekly":
		return ScheduleWeekly
	default:
		return ScheduleNone
	}
}

// PhasedStep pairs a selected [TaskName] with one execution [Phase].
//
// `TaskGC` expands into a foreground step (`pack-refs` + `reflog-expire`) and a
// background step (`worktree-prune`, `rerere-gc`, pack rewrite/prune, garbage
// cleanup, and `commit-graph`); `TaskPackRefs` and `TaskReflogExpire` are
// foreground steps; all other tasks execute in the background phase.
type PhasedStep struct {
	Task  TaskName
	Phase Phase
}

// TaskSelectionOptions configures task selection and phased expansion across
// explicit, unscheduled-strategy, and scheduled-frequency modes.
type TaskSelectionOptions struct {
	Tasks        []TaskName
	Auto         bool
	Schedule     ScheduleFrequency
	Strategy     Strategy
	TaskEnabled  map[TaskName]bool
	TaskSchedule map[TaskName]ScheduleFrequency
}

// DefaultTaskSelectionOptions returns zero-value [TaskSelectionOptions]
// selecting the default unscheduled maintenance strategy.
func DefaultTaskSelectionOptions() TaskSelectionOptions {
	return TaskSelectionOptions{}
}

func taskHasForeground(t TaskName) bool {
	return t == TaskGC || t == TaskPackRefs || t == TaskReflogExpire
}

func taskHasBackground(t TaskName) bool {
	return t != TaskPackRefs && t != TaskReflogExpire
}

func unscheduledStrategyDefaults(s Strategy) map[TaskName]bool {
	out := make(map[TaskName]bool)
	switch s {
	case StrategyGC, StrategyIncremental:
		out[TaskGC] = true
	default:
		// Default unscheduled strategy is geometric.
		out[TaskGeometricRepack] = true
		out[TaskCommitGraph] = true
		out[TaskPackRefs] = true
		out[TaskReflogExpire] = true
		out[TaskWorktreePrune] = true
		out[TaskRerereGC] = true
	}
	return out
}

func scheduledStrategyDefaults(s Strategy, hasStrategy bool) (map[TaskName]bool, map[TaskName]ScheduleFrequency) {
	enabled := make(map[TaskName]bool)
	freq := make(map[TaskName]ScheduleFrequency)
	if !hasStrategy || s == StrategyUnset {
		return enabled, freq
	}
	switch s {
	case StrategyGC:
		enabled[TaskGC] = true
		freq[TaskGC] = ScheduleDaily
	case StrategyIncremental:
		enabled[TaskCommitGraph] = true
		freq[TaskCommitGraph] = ScheduleHourly
		enabled[TaskPrefetch] = true
		freq[TaskPrefetch] = ScheduleHourly
		enabled[TaskLooseObjects] = true
		freq[TaskLooseObjects] = ScheduleDaily
		enabled[TaskIncrementalRepack] = true
		freq[TaskIncrementalRepack] = ScheduleDaily
		enabled[TaskPackRefs] = true
		freq[TaskPackRefs] = ScheduleWeekly
	case StrategyGeometric:
		enabled[TaskCommitGraph] = true
		freq[TaskCommitGraph] = ScheduleHourly
		enabled[TaskGeometricRepack] = true
		freq[TaskGeometricRepack] = ScheduleDaily
		enabled[TaskPackRefs] = true
		freq[TaskPackRefs] = ScheduleDaily
		enabled[TaskRerereGC] = true
		freq[TaskRerereGC] = ScheduleWeekly
		enabled[TaskReflogExpire] = true
		freq[TaskReflogExpire] = ScheduleWeekly
		enabled[TaskWorktreePrune] = true
		freq[TaskWorktreePrune] = ScheduleWeekly
	}
	return enabled, freq
}

// SelectTasksAndPhases resolves the ordered unique [TaskName] list and expanded
// synchronous foreground/background [PhasedStep] sequence.
func SelectTasksAndPhases(opts TaskSelectionOptions) ([]TaskName, []PhasedStep, error) {
	reqSched := opts.Schedule
	if !reqSched.Valid() || reqSched == ScheduleNone {
		return nil, nil, &InvalidOptionsError{
			Operation: "SelectTasksAndPhases",
			Option:    "Schedule",
			Value:     reqSched.String(),
			Reason:    "requested schedule must be unset, hourly, daily, or weekly",
		}
	}
	if !opts.Strategy.Valid() {
		return nil, nil, &InvalidOptionsError{
			Operation: "SelectTasksAndPhases",
			Option:    "Strategy",
			Value:     opts.Strategy.String(),
			Reason:    "invalid maintenance strategy",
		}
	}
	if reqSched != ScheduleUnset {
		if opts.Auto {
			return nil, nil, &InvalidOptionsError{
				Operation: "SelectTasksAndPhases",
				Option:    "Schedule",
				Value:     reqSched.String(),
				Reason:    "scheduled selection cannot be combined with Auto threshold filtering",
			}
		}
		if len(opts.Tasks) > 0 {
			return nil, nil, &InvalidOptionsError{
				Operation: "SelectTasksAndPhases",
				Option:    "Schedule",
				Value:     reqSched.String(),
				Reason:    "scheduled selection cannot be combined with an explicit task list",
			}
		}
	}
	for t := range opts.TaskEnabled {
		if !t.Valid() {
			return nil, nil, &InvalidOptionsError{
				Operation: "SelectTasksAndPhases",
				Option:    "TaskEnabled",
				Value:     string(t),
				Reason:    "unknown task name in TaskEnabled",
			}
		}
	}
	for t, f := range opts.TaskSchedule {
		if !t.Valid() {
			return nil, nil, &InvalidOptionsError{
				Operation: "SelectTasksAndPhases",
				Option:    "TaskSchedule",
				Value:     string(t),
				Reason:    "unknown task name in TaskSchedule",
			}
		}
		if !f.Valid() {
			return nil, nil, &InvalidOptionsError{
				Operation: "SelectTasksAndPhases",
				Option:    "TaskSchedule",
				Value:     f.String(),
				Reason:    "invalid schedule frequency in TaskSchedule",
			}
		}
	}

	// 1. Explicit task list.
	if len(opts.Tasks) > 0 {
		seen := make(map[TaskName]bool, len(opts.Tasks))
		selected := make([]TaskName, 0, len(opts.Tasks))
		for _, raw := range opts.Tasks {
			canon, ok := ParseTaskName(string(raw))
			if !ok {
				return nil, nil, &InvalidOptionsError{
					Operation: "SelectTasksAndPhases",
					Option:    "Tasks",
					Value:     string(raw),
					Reason:    fmt.Sprintf("unknown maintenance task %q", raw),
				}
			}
			if seen[canon] {
				return nil, nil, &InvalidOptionsError{
					Operation: "SelectTasksAndPhases",
					Option:    "Tasks",
					Value:     string(canon),
					Reason:    fmt.Sprintf("task %q cannot be selected multiple times", canon),
				}
			}
			seen[canon] = true
			selected = append(selected, canon)
		}
		var steps []PhasedStep
		for _, t := range selected {
			if taskHasForeground(t) {
				steps = append(steps, PhasedStep{Task: t, Phase: PhaseForeground})
			}
		}
		for _, t := range selected {
			if taskHasBackground(t) {
				steps = append(steps, PhasedStep{Task: t, Phase: PhaseBackground})
			}
		}
		return selected, steps, nil
	}

	// 2. Scheduled frequency selection.
	if reqSched != ScheduleUnset {
		hasStrat := opts.Strategy != StrategyUnset
		enabled, freq := scheduledStrategyDefaults(opts.Strategy, hasStrat)
		for t, en := range opts.TaskEnabled {
			enabled[t] = en
		}
		for t, sc := range opts.TaskSchedule {
			if sc == ScheduleUnset {
				freq[t] = ScheduleNone
			} else {
				freq[t] = sc
			}
		}
		selectedSet := make(map[TaskName]bool)
		for _, t := range knownTasks() {
			if !enabled[t] {
				continue
			}
			tf := freq[t]
			if tf >= reqSched && tf != ScheduleNone && tf != ScheduleUnset {
				selectedSet[t] = true
			}
		}
		// Scheduled foreground order: gc(fg), pack-refs, reflog-expire.
		// Scheduled background order: prefetch, loose-objects, incremental-repack,
		// geometric-repack, gc(bg), commit-graph, worktree-prune, rerere-gc, plus any
		// explicitly enabled extra tasks in canonical order.
		fgOrder := []TaskName{TaskGC, TaskPackRefs, TaskReflogExpire}
		bgOrder := []TaskName{
			TaskPrefetch,
			TaskLooseObjects,
			TaskIncrementalRepack,
			TaskGeometricRepack,
			TaskGC,
			TaskCommitGraph,
			TaskWorktreePrune,
			TaskRerereGC,
			TaskRefreshIndex,
			TaskWriteBitmaps,
			TaskUpdateServerInfo,
			TaskRepack,
			TaskPrune,
			TaskMIDX,
		}
		return buildOrderedSelection(selectedSet, fgOrder, bgOrder), buildOrderedSteps(selectedSet, fgOrder, bgOrder), nil
	}

	// 3. Unscheduled strategy selection.
	effStrat := opts.Strategy
	if effStrat == StrategyUnset {
		effStrat = StrategyGeometric
	}
	enabled := unscheduledStrategyDefaults(effStrat)
	for t, en := range opts.TaskEnabled {
		enabled[t] = en
	}
	fgOrder := []TaskName{TaskGC, TaskPackRefs, TaskReflogExpire}
	bgOrder := []TaskName{
		TaskLooseObjects,
		TaskIncrementalRepack,
		TaskGeometricRepack,
		TaskGC,
		TaskPrefetch,
		TaskCommitGraph,
		TaskWorktreePrune,
		TaskRerereGC,
		TaskRefreshIndex,
		TaskWriteBitmaps,
		TaskUpdateServerInfo,
		TaskRepack,
		TaskPrune,
		TaskMIDX,
	}
	return buildOrderedSelection(enabled, fgOrder, bgOrder), buildOrderedSteps(enabled, fgOrder, bgOrder), nil
}

func buildOrderedSelection(selected map[TaskName]bool, fgOrder, bgOrder []TaskName) []TaskName {
	seen := make(map[TaskName]bool)
	var out []TaskName
	for _, t := range fgOrder {
		if selected[t] && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, t := range bgOrder {
		if selected[t] && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func buildOrderedSteps(selected map[TaskName]bool, fgOrder, bgOrder []TaskName) []PhasedStep {
	var steps []PhasedStep
	for _, t := range fgOrder {
		if selected[t] && taskHasForeground(t) {
			steps = append(steps, PhasedStep{Task: t, Phase: PhaseForeground})
		}
	}
	for _, t := range bgOrder {
		if selected[t] && taskHasBackground(t) {
			steps = append(steps, PhasedStep{Task: t, Phase: PhaseBackground})
		}
	}
	return steps
}
