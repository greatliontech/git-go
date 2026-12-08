package maintenance_test

import (
	"errors"
	"github.com/greatliontech/stipulator/stipulate"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/porcelain/maintenance"
	"pgregory.net/rapid"
)

func TestScheduleStrategyAndExplicitPhaseSelection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-explicit-order",
		"REQ-maintenance-native-order",
		"REQ-maintenance-strategy",
		"REQ-maintenance-strategy-invalid",
		"REQ-maintenance-schedule-select",
		"REQ-maintenance-schedule-defaults",
		"REQ-maintenance-schedule-additional",
		"REQ-maintenance-schedule-order",
		"REQ-maintenance-precedence",
	)

	// Strategy parsing (`REQ-maintenance-strategy`, `REQ-maintenance-strategy-invalid`).
	for raw, want := range map[string]maintenance.Strategy{
		"geometric":   maintenance.StrategyGeometric,
		" GEOMETRIC ": maintenance.StrategyGeometric,
		"gc":          maintenance.StrategyGC,
		"GC":          maintenance.StrategyGC,
		"incremental": maintenance.StrategyIncremental,
		"Incremental": maintenance.StrategyIncremental,
	} {
		got, err := maintenance.ParseStrategy(raw)
		if err != nil || got != want {
			t.Fatalf("ParseStrategy(%q) = (%v, %v), want %v", raw, got, err, want)
		}
	}
	for _, invalid := range []string{"", "none", "NONE", "daily", "unknown"} {
		if _, err := maintenance.ParseStrategy(invalid); !errors.Is(err, maintenance.ErrInvalidOptions) {
			t.Fatalf("ParseStrategy(%q) err = %v, want ErrInvalidOptions", invalid, err)
		}
	}

	// Schedule parsing (`REQ-maintenance-schedule-select`).
	for raw, want := range map[string]maintenance.ScheduleFrequency{
		"hourly":  maintenance.ScheduleHourly,
		"DAILY":   maintenance.ScheduleDaily,
		" Weekly": maintenance.ScheduleWeekly,
	} {
		got, err := maintenance.ParseRequestedSchedule(raw)
		if err != nil || got != want {
			t.Fatalf("ParseRequestedSchedule(%q) = (%v, %v), want %v", raw, got, err, want)
		}
	}
	for _, invalid := range []string{"", "none", "monthly", "yearly"} {
		if _, err := maintenance.ParseRequestedSchedule(invalid); !errors.Is(err, maintenance.ErrInvalidOptions) {
			t.Fatalf("ParseRequestedSchedule(%q) err = %v, want ErrInvalidOptions", invalid, err)
		}
	}
	if got := maintenance.ParseConfiguredSchedule("bogus-freq"); got != maintenance.ScheduleNone {
		t.Fatalf("ParseConfiguredSchedule(bogus) = %v, want ScheduleNone", got)
	}

	// Explicit task order (`REQ-maintenance-explicit-order`): foreground parts first in
	// caller order, then background parts in caller order, ignoring TaskEnabled.
	tasks, steps, err := maintenance.SelectTasksAndPhases(maintenance.TaskSelectionOptions{
		Tasks: []maintenance.TaskName{
			maintenance.TaskCommitGraph,
			maintenance.TaskReflogExpire,
			maintenance.TaskLooseObjects,
			maintenance.TaskGC,
			maintenance.TaskPackRefs,
		},
		TaskEnabled: map[maintenance.TaskName]bool{
			maintenance.TaskCommitGraph: false,
			maintenance.TaskPackRefs:    false,
		},
	})
	if err != nil {
		t.Fatalf("SelectTasksAndPhases(explicit): %v", err)
	}
	if len(tasks) != 5 {
		t.Fatalf("tasks = %v", tasks)
	}
	wantSteps := []maintenance.PhasedStep{
		{Task: maintenance.TaskReflogExpire, Phase: maintenance.PhaseForeground},
		{Task: maintenance.TaskGC, Phase: maintenance.PhaseForeground},
		{Task: maintenance.TaskPackRefs, Phase: maintenance.PhaseForeground},
		{Task: maintenance.TaskCommitGraph, Phase: maintenance.PhaseBackground},
		{Task: maintenance.TaskLooseObjects, Phase: maintenance.PhaseBackground},
		{Task: maintenance.TaskGC, Phase: maintenance.PhaseBackground},
	}
	if !slices.Equal(steps, wantSteps) {
		t.Fatalf("explicit steps = %+v, want %+v", steps, wantSteps)
	}

	// Duplicate explicit task and incompatible Schedule combinations fail up front.
	for _, bad := range []maintenance.TaskSelectionOptions{
		{Tasks: []maintenance.TaskName{maintenance.TaskGC, maintenance.TaskGC}},
		{Tasks: []maintenance.TaskName{"not-a-task"}},
		{Schedule: maintenance.ScheduleDaily, Auto: true},
		{Schedule: maintenance.ScheduleHourly, Tasks: []maintenance.TaskName{maintenance.TaskCommitGraph}},
		{Schedule: maintenance.ScheduleNone},
		{Strategy: maintenance.Strategy(99)},
	} {
		if _, _, sErr := maintenance.SelectTasksAndPhases(bad); !errors.Is(sErr, maintenance.ErrInvalidOptions) {
			t.Fatalf("SelectTasksAndPhases(%+v) err = %v, want ErrInvalidOptions", bad, sErr)
		}
	}

	// Scheduled defaults (`REQ-maintenance-schedule-defaults`, `REQ-maintenance-schedule-additional`,
	// `REQ-maintenance-schedule-order`).
	if sel, st, sErr := maintenance.SelectTasksAndPhases(maintenance.TaskSelectionOptions{
		Schedule: maintenance.ScheduleWeekly,
	}); sErr != nil || len(sel) != 0 || len(st) != 0 {
		t.Fatalf("scheduled without strategy = (%v, %v, %v), want empty", sel, st, sErr)
	}

	// Incremental weekly includes hourly (`commit-graph`, `prefetch`), daily (`loose-objects`, `incremental-repack`),
	// and weekly (`pack-refs`), with `prefetch` BEFORE `loose-objects` in background phase!
	_, incrSteps, err := maintenance.SelectTasksAndPhases(maintenance.TaskSelectionOptions{
		Schedule: maintenance.ScheduleWeekly,
		Strategy: maintenance.StrategyIncremental,
	})
	if err != nil {
		t.Fatalf("SelectTasksAndPhases(incremental weekly): %v", err)
	}
	wantIncrWeekly := []maintenance.PhasedStep{
		{Task: maintenance.TaskPackRefs, Phase: maintenance.PhaseForeground},
		{Task: maintenance.TaskPrefetch, Phase: maintenance.PhaseBackground},
		{Task: maintenance.TaskLooseObjects, Phase: maintenance.PhaseBackground},
		{Task: maintenance.TaskIncrementalRepack, Phase: maintenance.PhaseBackground},
		{Task: maintenance.TaskCommitGraph, Phase: maintenance.PhaseBackground},
	}
	if !slices.Equal(incrSteps, wantIncrWeekly) {
		t.Fatalf("incremental weekly steps = %+v, want %+v", incrSteps, wantIncrWeekly)
	}

	// Unscheduled native order (`REQ-maintenance-native-order`): `prefetch` runs AFTER `gc` background!
	_, nativeSteps, err := maintenance.SelectTasksAndPhases(maintenance.TaskSelectionOptions{
		Strategy: maintenance.StrategyGeometric,
		TaskEnabled: map[maintenance.TaskName]bool{
			maintenance.TaskLooseObjects: true,
			maintenance.TaskGC:           true,
			maintenance.TaskPrefetch:     true,
		},
	})
	if err != nil {
		t.Fatalf("SelectTasksAndPhases(unscheduled): %v", err)
	}
	gcBgIdx := slices.Index(nativeSteps, maintenance.PhasedStep{Task: maintenance.TaskGC, Phase: maintenance.PhaseBackground})
	prefBgIdx := slices.Index(nativeSteps, maintenance.PhasedStep{Task: maintenance.TaskPrefetch, Phase: maintenance.PhaseBackground})
	looseBgIdx := slices.Index(nativeSteps, maintenance.PhasedStep{Task: maintenance.TaskLooseObjects, Phase: maintenance.PhaseBackground})
	if looseBgIdx < 0 || gcBgIdx <= looseBgIdx || prefBgIdx <= gcBgIdx {
		t.Fatalf("unscheduled native order mismatch: %+v", nativeSteps)
	}
}

func TestSelectTasksAndPhasesProperties(t *testing.T) {
	t.Parallel()

	allTasks := []maintenance.TaskName{
		maintenance.TaskGC,
		maintenance.TaskLooseObjects,
		maintenance.TaskIncrementalRepack,
		maintenance.TaskGeometricRepack,
		maintenance.TaskCommitGraph,
		maintenance.TaskPackRefs,
		maintenance.TaskReflogExpire,
		maintenance.TaskWorktreePrune,
		maintenance.TaskRerereGC,
		maintenance.TaskPrefetch,
		maintenance.TaskRefreshIndex,
		maintenance.TaskWriteBitmaps,
		maintenance.TaskUpdateServerInfo,
	}

	rapid.Check(t, func(rt *rapid.T) {
		perm := rapid.Permutation(allTasks).Draw(rt, "perm")
		n := rapid.IntRange(1, len(allTasks)).Draw(rt, "n")
		chosen := perm[:n]

		gotTasks, steps, err := maintenance.SelectTasksAndPhases(maintenance.TaskSelectionOptions{
			Tasks: chosen,
			Auto:  rapid.Bool().Draw(rt, "auto"),
		})
		if err != nil {
			rt.Fatalf("SelectTasksAndPhases: %v", err)
		}
		if !slices.Equal(gotTasks, chosen) {
			rt.Fatalf("gotTasks = %v, want %v", gotTasks, chosen)
		}

		// Every foreground step must precede every background step, and relative order
		// within each phase must match `chosen`.
		seenBg := false
		var fgTasks, bgTasks []maintenance.TaskName
		for _, st := range steps {
			if st.Phase == maintenance.PhaseForeground {
				if seenBg {
					rt.Fatalf("foreground step %+v appeared after background step in %+v", st, steps)
				}
				fgTasks = append(fgTasks, st.Task)
			} else {
				seenBg = true
				bgTasks = append(bgTasks, st.Task)
			}
		}
		for i := 1; i < len(fgTasks); i++ {
			if slices.Index(chosen, fgTasks[i-1]) >= slices.Index(chosen, fgTasks[i]) {
				rt.Fatalf("foreground relative order violated: %v vs %v", fgTasks, chosen)
			}
		}
		for i := 1; i < len(bgTasks); i++ {
			if slices.Index(chosen, bgTasks[i-1]) >= slices.Index(chosen, bgTasks[i]) {
				rt.Fatalf("background relative order violated: %v vs %v", bgTasks, chosen)
			}
		}
	})
}
