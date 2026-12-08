package maintenance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/worktree"
)

// PreAutoGCInput carries immutable repository format, task, phase, and due
// decision details supplied to a [PreAutoGCHook].
type PreAutoGCInput struct {
	Format   object.Format
	Task     TaskName
	Phase    Phase
	Decision TaskDecision
}

// PreAutoGCDecision reports whether a [PreAutoGCHook] permitted execution and
// retains any exit status, captured output, or diagnostic reason.
type PreAutoGCDecision struct {
	Allowed  bool
	ExitCode int
	Stdout   []byte
	Stderr   []byte
	Reason   string
}

// PreAutoGCHook evaluates whether an auto-filtered maintenance run (or `gc`'s
// background phase) may proceed.
type PreAutoGCHook interface {
	EvaluatePreAutoGC(ctx context.Context, input PreAutoGCInput) (PreAutoGCDecision, error)
}

// PreAutoGCHookFunc adapts a function to [PreAutoGCHook].
type PreAutoGCHookFunc func(ctx context.Context, input PreAutoGCInput) (PreAutoGCDecision, error)

// EvaluatePreAutoGC invokes f(ctx, input), failing with
// [*object.CapabilityUnavailableError] when f is nil.
func (f PreAutoGCHookFunc) EvaluatePreAutoGC(ctx context.Context, input PreAutoGCInput) (PreAutoGCDecision, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in PreAutoGCHookFunc.EvaluatePreAutoGC is misuse")
	}
	if err := ctx.Err(); err != nil {
		return PreAutoGCDecision{}, err
	}
	if f == nil {
		return PreAutoGCDecision{}, &object.CapabilityUnavailableError{
			Capability: "maintenance.PreAutoGCHook",
			Subject:    "PreAutoGCHookFunc.EvaluatePreAutoGC",
		}
	}
	return f(ctx, input)
}

func isNilPreAutoGCHook(h PreAutoGCHook) bool {
	if h == nil {
		return true
	}
	fn, ok := h.(PreAutoGCHookFunc)
	return ok && fn == nil
}

// NativePreAutoGCRunner is satisfied implicitly by `*config/stores.PreAutoGCHook`
// so callers can adapt a native `pre-auto-gc` hook script via
// [AdaptPreAutoGCRunner] with zero cross-package coupling.
type NativePreAutoGCRunner interface {
	RunPreAutoGC(ctx context.Context) (allowed bool, exitCode int, stdout, stderr []byte, err error)
}

// AdaptPreAutoGCRunner adapts a [NativePreAutoGCRunner] to [PreAutoGCHook],
// returning nil when runner is nil.
func AdaptPreAutoGCRunner(runner NativePreAutoGCRunner) PreAutoGCHook {
	if runner == nil {
		return nil
	}
	return PreAutoGCHookFunc(func(ctx context.Context, _ PreAutoGCInput) (PreAutoGCDecision, error) {
		allowed, code, stdout, stderr, err := runner.RunPreAutoGC(ctx)
		return PreAutoGCDecision{
			Allowed:  allowed,
			ExitCode: code,
			Stdout:   stdout,
			Stderr:   stderr,
		}, err
	})
}

// RunOptions configures phased synchronous maintenance task execution.
//
// `Thresholds`, `PreAutoGC`, `RecentObjects`, `Writer`, and [ExecutionOptions]
// are the single source of truth across both start-time auto inquiry and task
// execution; task sub-structs carry only task-exclusive controls. Zero-value
// scalar fields carry literal 0/false semantics. Call [DefaultRunOptions] for
// Git-compatible default thresholds and per-task options.
type RunOptions struct {
	Selection     TaskSelectionOptions
	StandaloneGC  bool
	Thresholds    Thresholds
	PreAutoGC     PreAutoGCHook
	RecentObjects RecentObjectsSource
	Writer        PackWriterSettings

	GC                GCConfig
	Repack            RepackConfig
	Prune             PruneConfig
	LooseObjects      LooseObjectsConfig
	IncrementalRepack IncrementalRepackConfig
	GeometricRepack   GeometricRepackConfig
	MIDX              MIDXConfig
	CommitGraph       CommitGraphConfig
	Bitmaps           BitmapConfig
	PackRefs          PackRefsConfig
	History           HistoryConfig
	Refresh           worktree.RefreshOptions
	Prefetch          PrefetchConfig
	ServerInfo        ServerInfoConfig

	ExecutionOptions
}

// DefaultRunOptions returns standard Git-compatible [RunOptions] evaluated at
// now (`Selection.Auto: false` for explicit runs; set `Selection.Auto = true`
// for `maintenance run --auto`).
func DefaultRunOptions(now time.Time) RunOptions {
	now = normalizeEvalTime(now)
	return RunOptions{
		Thresholds:        DefaultThresholds(now),
		Writer:            DefaultPackWriterSettings(),
		GC:                DefaultGCConfig(now),
		Repack:            DefaultRepackConfig(),
		Prune:             DefaultPruneConfig(),
		LooseObjects:      DefaultLooseObjectsConfig(),
		IncrementalRepack: DefaultIncrementalRepackConfig(),
		GeometricRepack:   DefaultGeometricRepackConfig(now),
		MIDX:              DefaultMIDXConfig(),
		CommitGraph:       DefaultCommitGraphConfig(),
		Bitmaps:           DefaultBitmapConfig(),
		PackRefs:          DefaultPackRefsConfig(),
		History:           DefaultHistoryConfig(),
		Refresh:           worktree.DefaultRefreshOptions(),
		Prefetch:          DefaultPrefetchConfig(),
		ServerInfo:        DefaultServerInfoConfig(),
		ExecutionOptions:  DefaultExecutionOptions(now),
	}
}

// RunResult holds the structured outcome of a phased [Run].
type RunResult struct {
	Tasks       []TaskName
	Phases      []PhasedStep
	Records     []TaskRecord
	StepRecords []TaskRecord

	HookRefused         bool
	GCBackgroundRefused bool
	Refusal             *HookRefusedError

	CompletedSteps   []PhasedStep
	FailedStep       *PhasedStep
	UncertainSteps   []PhasedStep
	UnattemptedSteps []PhasedStep

	CompletedTasks   []TaskName
	FailedTask       TaskName
	UncertainTasks   []TaskName
	UnattemptedTasks []TaskName

	Notices []string
}

// RecordFor returns the consolidated [TaskRecord] for task if present.
func (r RunResult) RecordFor(task TaskName) (TaskRecord, bool) {
	for _, rec := range r.Records {
		if rec.Task == task {
			return rec, true
		}
	}
	return TaskRecord{}, false
}

func isOutcomeUnknown(err error) bool {
	return errors.Is(err, object.ErrOutcomeUnknown) ||
		errors.Is(err, reference.ErrOutcomeUnknown) ||
		errors.Is(err, index.ErrOutcomeUnknown) ||
		errors.Is(err, filetree.ErrOutcomeUnknown)
}

// Run executes the selected maintenance tasks synchronously across foreground
// then background phases.
func Run(ctx context.Context, target Target, opts RunOptions) (RunResult, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in Run is misuse")
	}
	effFmt, err := target.validateNotEmpty("Run")
	if err != nil {
		return RunResult{}, err
	}
	if opts.HoldBound < 0 {
		return RunResult{}, &InvalidOptionsError{
			Operation: "Run",
			Option:    "HoldBound",
			Reason:    "hold bound must be non-negative",
		}
	}
	if opts.LayoutLockWaitBound < 0 {
		return RunResult{}, &InvalidOptionsError{
			Operation: "Run",
			Option:    "LayoutLockWaitBound",
			Reason:    "layout lock wait bound must be non-negative",
		}
	}
	if opts.Thresholds.GeometricSplitFactor < 0 || opts.Thresholds.GeometricSplitFactor == 1 {
		return RunResult{}, &InvalidOptionsError{
			Operation: "Run",
			Option:    "Thresholds.GeometricSplitFactor",
			Value:     fmt.Sprintf("%d", opts.Thresholds.GeometricSplitFactor),
			Reason:    "geometric split factor must be 0 (default 2) or >= 2",
		}
	}
	if opts.Thresholds.ReftableAutoFactor < 0 || opts.Thresholds.ReftableAutoFactor == 1 {
		return RunResult{}, &InvalidOptionsError{
			Operation: "Run",
			Option:    "Thresholds.ReftableAutoFactor",
			Value:     fmt.Sprintf("%d", opts.Thresholds.ReftableAutoFactor),
			Reason:    "reftable auto compaction factor must be 0 (default 2) or >= 2",
		}
	}
	if !opts.Thresholds.RerereCutoffs.Resolved.Valid() || !opts.Thresholds.RerereCutoffs.Unresolved.Valid() {
		return RunResult{}, &InvalidOptionsError{
			Operation: "Run",
			Option:    "Thresholds.RerereCutoffs",
			Reason:    "invalid rerere expiry cutoff",
		}
	}

	selected, phases, err := SelectTasksAndPhases(opts.Selection)
	if err != nil {
		return RunResult{}, err
	}
	for _, t := range selected {
		if vErr := validateSelectedTaskOptions(ctx, effFmt, t, opts); vErr != nil {
			return RunResult{}, vErr
		}
	}
	if err := ctx.Err(); err != nil {
		return RunResult{}, err
	}

	res := RunResult{
		Tasks:       selected,
		Phases:      phases,
		Records:     make([]TaskRecord, 0, len(selected)),
		StepRecords: make([]TaskRecord, 0, len(phases)),
	}
	if len(phases) == 0 {
		return res, nil
	}

	recordsByTask := make(map[TaskName]TaskRecord, len(selected))
	var runWideHookAccepted bool

	for idx, step := range phases {
		if err := ctx.Err(); err != nil {
			return buildStoppedRunResult(res, selected, phases, idx, recordsByTask, nil, err)
		}

		// Start-time auto evaluation against then-current state.
		var startDec *TaskDecision
		if opts.Selection.Auto {
			th := opts.Thresholds
			if th.History.GlobCompiler == nil {
				th.History.GlobCompiler = opts.History.GlobCompiler
			}
			dec, dErr := evaluateTaskDecision(ctx, target, step.Task, true, th)
			if dErr != nil {
				return buildStoppedRunResult(res, selected, phases, idx, recordsByTask, nil, dErr)
			}
			if !dec.Due {
				skipRec := TaskRecord{
					Task:      step.Task,
					Phase:     step.Phase,
					Unchanged: true,
					Skipped:   true,
					Reason:    dec.Reason,
				}
				emitEvent(ctx, opts.Events, opts.Quiet, Event{
					Kind:    EventTaskSkip,
					Task:    step.Task,
					Phase:   step.Phase,
					Message: dec.Reason,
				})
				res.StepRecords = append(res.StepRecords, skipRec)
				res.CompletedSteps = append(res.CompletedSteps, step)
				mergeStepIntoTaskRecord(recordsByTask, step, skipRec)
				continue
			}
			startDec = &dec

			// invoke supplied `pre-auto-gc` once for the run-wide decision after the first
			// due condition and before any task work.
			if !runWideHookAccepted {
				if !isNilPreAutoGCHook(opts.PreAutoGC) {
					hDec, hErr := opts.PreAutoGC.EvaluatePreAutoGC(ctx, PreAutoGCInput{
						Format:   effFmt,
						Task:     step.Task,
						Phase:    step.Phase,
						Decision: dec,
					})
					if hErr != nil {
						return buildStoppedRunResult(res, selected, phases, idx, recordsByTask, nil, hErr)
					}
					if !hDec.Allowed {
						refusal := &HookRefusedError{
							Task:     step.Task,
							Phase:    step.Phase,
							ExitCode: hDec.ExitCode,
							Stdout:   slices.Clone(hDec.Stdout),
							Stderr:   slices.Clone(hDec.Stderr),
							Reason:   hDec.Reason,
						}
						res.HookRefused = true
						res.Refusal = refusal
						for _, rem := range phases[idx:] {
							skipRec := TaskRecord{
								Task:        rem.Task,
								Phase:       rem.Phase,
								Unchanged:   true,
								Skipped:     true,
								HookRefusal: refusal,
								Reason:      refusal.Error(),
							}
							res.StepRecords = append(res.StepRecords, skipRec)
							mergeStepIntoTaskRecord(recordsByTask, rem, skipRec)
						}
						res.UnattemptedSteps = slices.Clone(phases[idx:])
						res.Records = finalizeTaskRecords(selected, recordsByTask)
						return res, nil
					}
				}
				runWideHookAccepted = true
			} else if step.Task == TaskGC && step.Phase == PhaseBackground && !opts.StandaloneGC && !isNilPreAutoGCHook(opts.PreAutoGC) {
				// a non-standalone maintenance auto run reaching gc's background phase with its
				// condition still due invokes `pre-auto-gc` again before that phase's first
				// step; refusal skips ONLY gc's remaining steps while retaining foreground
				// records and continuing other selected tasks.
				hDec, hErr := opts.PreAutoGC.EvaluatePreAutoGC(ctx, PreAutoGCInput{
					Format:   effFmt,
					Task:     TaskGC,
					Phase:    PhaseBackground,
					Decision: dec,
				})
				if hErr != nil {
					return buildStoppedRunResult(res, selected, phases, idx, recordsByTask, nil, hErr)
				}
				if !hDec.Allowed {
					refusal := &HookRefusedError{
						Task:     TaskGC,
						Phase:    PhaseBackground,
						ExitCode: hDec.ExitCode,
						Stdout:   slices.Clone(hDec.Stdout),
						Stderr:   slices.Clone(hDec.Stderr),
						Reason:   hDec.Reason,
					}
					res.GCBackgroundRefused = true
					res.Refusal = refusal
					skipRec := TaskRecord{
						Task:        TaskGC,
						Phase:       PhaseBackground,
						Unchanged:   true,
						Skipped:     true,
						HookRefusal: refusal,
						Reason:      refusal.Error(),
					}
					emitEvent(ctx, opts.Events, opts.Quiet, Event{
						Kind:    EventTaskSkip,
						Task:    TaskGC,
						Phase:   PhaseBackground,
						Message: refusal.Error(),
					})
					res.StepRecords = append(res.StepRecords, skipRec)
					res.CompletedSteps = append(res.CompletedSteps, step)
					mergeStepIntoTaskRecord(recordsByTask, step, skipRec)
					continue
				}
			}
		}

		stepRec, sErr := executePhasedStep(ctx, target, step, opts, startDec)
		if sErr != nil {
			return buildStoppedRunResult(res, selected, phases, idx, recordsByTask, &stepRec, sErr)
		}
		res.StepRecords = append(res.StepRecords, stepRec)
		res.CompletedSteps = append(res.CompletedSteps, step)
		res.Notices = append(res.Notices, stepRec.Notices...)
		mergeStepIntoTaskRecord(recordsByTask, step, stepRec)
	}

	res.Records = finalizeTaskRecords(selected, recordsByTask)
	res.CompletedTasks = slices.Clone(selected)
	return res, nil
}

func (opts RunOptions) gcTaskOptions() GCOptions {
	return GCOptions{
		GCConfig:            opts.GC,
		Auto:                opts.Selection.Auto,
		History:             opts.Thresholds.History,
		WorktreePruneCutoff: opts.Thresholds.WorktreePruneCutoff,
		RerereCutoffs:       opts.Thresholds.RerereCutoffs,
		GCAuto:              opts.Thresholds.GCAuto,
		GCAutoPackLimit:     opts.Thresholds.GCAutoPackLimit,
		CommitGraphEnabled:  opts.Thresholds.CommitGraphEnabled,
		RecentObjects:       opts.RecentObjects,
		Writer:              opts.Writer,
		ExecutionOptions:    opts.ExecutionOptions,
	}
}

func (opts RunOptions) repackTaskOptions() RepackOptions {
	return RepackOptions{
		RepackConfig:     opts.Repack,
		RecentObjects:    opts.RecentObjects,
		Writer:           opts.Writer,
		ExecutionOptions: opts.ExecutionOptions,
	}
}

func executePhasedStep(
	ctx context.Context,
	target Target,
	step PhasedStep,
	opts RunOptions,
	startDec *TaskDecision,
) (TaskRecord, error) {
	switch step.Task {
	case TaskGC:
		gcOpts := opts.gcTaskOptions()
		if step.Phase == PhaseForeground {
			emitEvent(ctx, gcOpts.Events, gcOpts.Quiet, Event{Kind: EventTaskStart, Task: TaskGC, Phase: PhaseForeground})
			rec, err := runGCForegroundPhase(ctx, target, gcOpts)
			if err == nil {
				emitEvent(ctx, gcOpts.Events, gcOpts.Quiet, Event{Kind: EventTaskDone, Task: TaskGC, Phase: PhaseForeground})
			}
			return rec, err
		}
		emitEvent(ctx, gcOpts.Events, gcOpts.Quiet, Event{Kind: EventTaskStart, Task: TaskGC, Phase: PhaseBackground})
		rec, err := runGCBackgroundPhase(ctx, target, gcOpts, startDec)
		if err == nil {
			emitEvent(ctx, gcOpts.Events, gcOpts.Quiet, Event{Kind: EventTaskDone, Task: TaskGC, Phase: PhaseBackground})
		}
		return rec, err

	case TaskPackRefs:
		prCfg := opts.PackRefs
		prCfg.LooseLockTimeout = cmp.Or(prCfg.LooseLockTimeout, opts.LayoutLockWaitBound)
		prCfg.PackedLockTimeout = cmp.Or(prCfg.PackedLockTimeout, opts.LayoutLockWaitBound)
		return PackRefs(ctx, target, PackRefsTaskOptions{
			PackRefsConfig:   prCfg,
			Auto:             opts.Selection.Auto,
			ReftableFactor:   cmp.Or(opts.Thresholds.ReftableAutoFactor, DefaultReftableAutoFactor),
			ExecutionOptions: opts.ExecutionOptions,
		})

	case TaskReflogExpire:
		histCfg := opts.History
		histCfg.LockTimeout = cmp.Or(histCfg.LockTimeout, opts.LayoutLockWaitBound)
		return ExpireHistory(ctx, target, HistoryExpiryOptions{
			HistoryConfig:    histCfg,
			Policy:           opts.Thresholds.History,
			ExecutionOptions: opts.ExecutionOptions,
		})

	case TaskLooseObjects:
		return LooseObjects(ctx, target, LooseObjectsOptions{
			LooseObjectsConfig: opts.LooseObjects,
			Writer:             opts.Writer,
			ExecutionOptions:   opts.ExecutionOptions,
		})

	case TaskIncrementalRepack:
		return IncrementalRepack(ctx, target, IncrementalRepackOptions{
			IncrementalRepackConfig: opts.IncrementalRepack,
			MultiPackIndexEnabled:   opts.Thresholds.MultiPackIndexEnabled,
			Writer:                  opts.Writer,
			ExecutionOptions:        opts.ExecutionOptions,
		})

	case TaskGeometricRepack:
		return GeometricRepack(ctx, target, GeometricRepackOptions{
			GeometricRepackConfig: opts.GeometricRepack,
			SplitFactor:           cmp.Or(opts.Thresholds.GeometricSplitFactor, DefaultGeometricSplitFactor),
			MultiPackIndexEnabled: opts.Thresholds.MultiPackIndexEnabled,
			RecentObjects:         opts.RecentObjects,
			Writer:                opts.Writer,
			ExecutionOptions:      opts.ExecutionOptions,
		})

	case TaskCommitGraph:
		return RunCommitGraph(ctx, target, CommitGraphTaskOptions{
			CommitGraphConfig: opts.CommitGraph,
			Enabled:           opts.Thresholds.CommitGraphEnabled,
			EnforceEnableGate: true,
			ExecutionOptions:  opts.ExecutionOptions,
		})

	case TaskWorktreePrune:
		return PruneWorktrees(ctx, target, WorktreePruneOptions{
			Cutoff: opts.Thresholds.WorktreePruneCutoff,
			Quiet:  opts.Quiet,
			Events: opts.Events,
		})

	case TaskRerereGC:
		return ExpireRerere(ctx, target, RerereGCOptions{
			Cutoffs:       opts.Thresholds.RerereCutoffs,
			LockWaitBound: opts.LayoutLockWaitBound,
			Quiet:         opts.Quiet,
			Events:        opts.Events,
		})

	case TaskPrefetch:
		return Prefetch(ctx, target, PrefetchTaskOptions{
			PrefetchConfig:   opts.Prefetch,
			ExecutionOptions: opts.ExecutionOptions,
		})

	case TaskRefreshIndex:
		return RefreshIndex(ctx, target, RefreshIndexOptions{
			Refresh: opts.Refresh,
			Quiet:   opts.Quiet,
			Events:  opts.Events,
		})

	case TaskWriteBitmaps:
		return WriteBitmaps(ctx, target, BitmapTaskOptions{
			BitmapConfig:     opts.Bitmaps,
			ExecutionOptions: opts.ExecutionOptions,
		})

	case TaskUpdateServerInfo:
		return UpdateServerInfo(ctx, target, ServerInfoTaskOptions{
			ServerInfoConfig: opts.ServerInfo,
			ExecutionOptions: opts.ExecutionOptions,
		})

	case TaskRepack:
		return Repack(ctx, target, opts.repackTaskOptions())

	case TaskPrune:
		return Prune(ctx, target, PruneOptions{
			PruneConfig:      opts.Prune,
			RecentObjects:    opts.RecentObjects,
			ExecutionOptions: opts.ExecutionOptions,
		})

	case TaskMIDX:
		return RunMIDX(ctx, target, MIDXTaskOptions{
			MIDXConfig:       opts.MIDX,
			ExecutionOptions: opts.ExecutionOptions,
		})

	default:
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "Run",
			Option:    "Tasks",
			Value:     string(step.Task),
			Reason:    fmt.Sprintf("unsupported maintenance task %q", step.Task),
		}
	}
}

func validateSelectedTaskOptions(_ context.Context, effFmt object.Format, task TaskName, opts RunOptions) error {
	switch task {
	case TaskGC:
		if !opts.GC.PruneExpire.Valid() {
			return &InvalidOptionsError{Operation: "Run", Option: "GC.PruneExpire", Reason: "invalid PruneExpire cutoff"}
		}
		if !opts.GC.KeepPackMode.Valid() {
			return &InvalidOptionsError{Operation: "Run", Option: "GC.KeepPackMode", Reason: "invalid keep-pack mode"}
		}
		if opts.GC.PackRefs > PackRefsNotBare {
			return &InvalidOptionsError{Operation: "Run", Option: "GC.PackRefs", Reason: "invalid PackRefsSelect"}
		}
		if opts.GC.FilterToPrefix != "" && opts.GC.Filter.IsZero() {
			return &InvalidOptionsError{Operation: "Run", Option: "GC.FilterToPrefix", Reason: "FilterToPrefix requires an object filter"}
		}
		if opts.GC.AggressiveWindow < 0 || opts.GC.AggressiveDepth < 0 {
			return &InvalidOptionsError{Operation: "Run", Option: "GC.AggressiveWindow/AggressiveDepth", Reason: "aggressive window and depth must be non-negative"}
		}
		if opts.GC.WriteCommitGraph && opts.Thresholds.CommitGraphEnabled {
			if err := opts.GC.CommitGraphWrite.Validate(); err != nil {
				return err
			}
		}
		if opts.GC.PruneReflogs {
			if _, err := compileHistoryPolicy("Run", "Thresholds.History.Rules", opts.Thresholds.History, nil); err != nil {
				return err
			}
		}
		return validateWriterBounds("Run.GC", opts.Writer)

	case TaskRepack:
		_, _, _, err := validateRepackOptions("Run.Repack", opts.repackTaskOptions())
		return err

	case TaskLooseObjects:
		if opts.LooseObjects.BatchSize < 0 {
			return &InvalidOptionsError{Operation: "Run", Option: "LooseObjects.BatchSize", Reason: "batch size must be >= 0"}
		}
		return validateWriterBounds("Run.LooseObjects", opts.Writer)

	case TaskIncrementalRepack:
		return validateWriterBounds("Run.IncrementalRepack", opts.Writer)

	case TaskGeometricRepack:
		if !opts.GeometricRepack.PruneExpire.Valid() {
			return &InvalidOptionsError{Operation: "Run", Option: "GeometricRepack.PruneExpire", Reason: "invalid PruneExpire cutoff"}
		}
		if opts.Thresholds.GeometricSplitFactor < 0 || opts.Thresholds.GeometricSplitFactor == 1 {
			return &InvalidOptionsError{Operation: "Run", Option: "Thresholds.GeometricSplitFactor", Reason: "geometric split factor must be 0 or >= 2"}
		}
		return validateWriterBounds("Run.GeometricRepack", opts.Writer)

	case TaskMIDX:
		if !opts.MIDX.Action.Valid() {
			return &InvalidOptionsError{Operation: "Run", Option: "MIDX.Action", Reason: "unknown MIDX action"}
		}
		splitFactor := cmp.Or(opts.MIDX.GeometricSplitFactor, 2)
		newLayerThresh := cmp.Or(opts.MIDX.NewLayerThreshold, 8)
		if splitFactor < 2 || newLayerThresh < 1 {
			return &InvalidOptionsError{Operation: "Run", Option: "MIDX", Reason: "invalid MIDX split factor or new-layer threshold"}
		}
		if opts.MIDX.Action == MIDXActionWrite {
			candOpts := midx.CandidateWriteOptions{
				Incremental:          opts.MIDX.Incremental,
				Compact:              opts.MIDX.Compact,
				CompactFrom:          opts.MIDX.CompactFrom,
				CompactTo:            opts.MIDX.CompactTo,
				Geometric:            opts.MIDX.Geometric,
				GeometricSplitFactor: splitFactor,
				NewLayerThreshold:    newLayerThresh,
				WriteReverseIndex:    opts.MIDX.WriteReverseIndex || opts.MIDX.WriteBitmap,
				PackSubset:           opts.MIDX.PackSubset,
				PreferredPack:        opts.MIDX.PreferredPack,
				MaintWaitBound:       opts.HoldBound,
				LockWaitBound:        opts.LayoutLockWaitBound,
			}
			if _, _, mErr := midx.ValidateCandidateWriteOptions(candOpts, "Run.MIDX"); mErr != nil {
				return mErr
			}
			if opts.MIDX.WriteBitmap {
				if bErr := bitmap.ValidateWriteOptions(opts.MIDX.BitmapOptions); bErr != nil {
					return bErr
				}
			}
		}
		return nil

	case TaskCommitGraph:
		return opts.CommitGraph.Write.Validate()

	case TaskWriteBitmaps:
		if opts.Bitmaps.PackStem != "" {
			if _, sErr := validatePackStemOption("Run.WriteBitmaps", "Bitmaps.PackStem", opts.Bitmaps.PackStem); sErr != nil {
				return sErr
			}
		}
		return bitmap.ValidateWriteOptions(opts.Bitmaps.Build)

	case TaskPackRefs:
		if opts.Thresholds.ReftableAutoFactor < 0 || opts.Thresholds.ReftableAutoFactor == 1 {
			return &InvalidOptionsError{Operation: "Run", Option: "Thresholds.ReftableAutoFactor", Reason: "reftable compaction factor must be 0 or >= 2"}
		}
		if opts.PackRefs.ReftableStart < 0 || opts.PackRefs.ReftableEnd < opts.PackRefs.ReftableStart {
			return &InvalidOptionsError{Operation: "Run", Option: "PackRefs", Reason: "invalid reftable range"}
		}
		if opts.PackRefs.LooseLockTimeout < 0 || opts.PackRefs.PackedLockTimeout < 0 {
			return &InvalidOptionsError{Operation: "Run", Option: "PackRefs.LockTimeout", Reason: "lock timeout must be non-negative"}
		}
		_, _, err := resolvePackRefsMatchers(
			"Run",
			"PackRefs.",
			opts.PackRefs.All,
			opts.PackRefs.IncludeMatchers,
			opts.PackRefs.ExcludeMatchers,
			opts.PackRefs.IncludePatterns,
			opts.PackRefs.ExcludePatterns,
			opts.PackRefs.GlobCompiler,
		)
		return err

	case TaskReflogExpire:
		ho := opts.History
		if !ho.ExpireOverride.Valid() {
			return &InvalidOptionsError{Operation: "Run", Option: "History.ExpireOverride", Reason: "invalid ExpireOverride cutoff"}
		}
		if !ho.UnreachOverride.Valid() {
			return &InvalidOptionsError{Operation: "Run", Option: "History.UnreachOverride", Reason: "invalid UnreachOverride cutoff"}
		}
		if ho.All && len(ho.References) > 0 {
			return &InvalidOptionsError{Operation: "Run", Option: "History.All/References", Reason: "All and References cannot be combined"}
		}
		if !ho.All && len(ho.References) == 0 {
			return &InvalidOptionsError{Operation: "Run", Option: "History.References", Reason: "either All or at least one target reference must be selected"}
		}
		if len(ho.ExplicitOrdinals) > 0 && (ho.All || len(ho.References) != 1 || !ho.ExpectedHistory.IsSet()) {
			return &InvalidOptionsError{Operation: "Run", Option: "History.ExplicitOrdinals", Reason: "explicit ordinal-set selection requires one reference and ExpectedHistory"}
		}
		if len(ho.ExplicitOrdinals) == 0 && ho.ExpectedHistory.IsSet() {
			return &InvalidOptionsError{Operation: "Run", Option: "History.ExpectedHistory", Reason: "predicate expiry takes no ExpectedHistory"}
		}
		if ho.LockTimeout < 0 {
			return &InvalidOptionsError{Operation: "Run", Option: "History.LockTimeout", Reason: "lock timeout must be non-negative"}
		}
		_, err := compileHistoryPolicy("Run", "Thresholds.History.Rules", opts.Thresholds.History, ho.GlobCompiler)
		return err

	case TaskPrune:
		if !opts.Prune.Expire.Valid() {
			return &InvalidOptionsError{Operation: "Run", Option: "Prune.Expire", Reason: "invalid Expire cutoff"}
		}
		for _, id := range opts.Prune.AdditionalRoots {
			if !id.IsSet() || id.IsNull() {
				return &InvalidOptionsError{Operation: "Run", Option: "Prune.AdditionalRoots", Reason: "additional root must be non-null"}
			}
			if id.Format() != effFmt {
				return &object.FormatMismatchError{Expected: effFmt, Actual: id.Format(), ID: id}
			}
		}
		return nil

	case TaskRefreshIndex:
		if opts.Refresh.LockWaitBound < 0 {
			return &InvalidOptionsError{Operation: "Run", Option: "Refresh.LockWaitBound", Reason: "lock wait bound must be non-negative"}
		}
		return index.ValidateStatOptions(opts.Refresh.Stat)

	case TaskPrefetch:
		if fn, ok := opts.Prefetch.SparsePatternParser.(pattern.PathPatternParserFunc); ok && fn == nil {
			return &InvalidOptionsError{Operation: "Run", Option: "Prefetch.SparsePatternParser", Reason: "typed-nil PathPatternParserFunc"}
		}
		for _, rem := range opts.Prefetch.Remotes {
			if rem.SkipFetchAll {
				continue
			}
			if _, rwErr := remote.RewritePrefetchSpecs(rem.FetchSpecs, effFmt); rwErr != nil {
				return rwErr
			}
		}
		return nil

	default:
		return nil
	}
}

func validateWriterBounds(op string, ws PackWriterSettings) error {
	nh := cmp.Or(ws.NameHashVersion, 1)
	if nh != 1 && nh != 2 {
		return &InvalidOptionsError{Operation: op, Option: "Writer.NameHashVersion", Value: fmt.Sprintf("%d", ws.NameHashVersion), Reason: "name-hash version must be 1 or 2"}
	}
	if ws.Window < 0 || ws.Depth < 0 || ws.Threads < 0 || ws.SearchSize < 0 || ws.WindowMemory < 0 ||
		ws.CompressionLevel < -1 || ws.CompressionLevel > 9 ||
		ws.CruftWindow < 0 || ws.CruftDepth < 0 || ws.CruftThreads < 0 || ws.CruftWindowMemory < 0 {
		return &InvalidOptionsError{Operation: op, Option: "Writer", Reason: "pack writer bounds must be non-negative and compression level in [-1, 9]"}
	}
	return nil
}

func mergeStepIntoTaskRecord(recordsByTask map[TaskName]TaskRecord, step PhasedStep, stepRec TaskRecord) {
	prev, exists := recordsByTask[step.Task]
	if !exists {
		if step.Task == TaskGC {
			agg := TaskRecord{
				Task:              TaskGC,
				Phase:             step.Phase,
				Unchanged:         stepRec.Unchanged,
				Skipped:           stepRec.Skipped,
				HookRefusal:       stepRec.HookRefusal,
				Reason:            stepRec.Reason,
				Notices:           slices.Clone(stepRec.Notices),
				WrittenPacks:      slices.Clone(stepRec.WrittenPacks),
				RetiredPacks:      slices.Clone(stepRec.RetiredPacks),
				RemovedObjects:    slices.Clone(stepRec.RemovedObjects),
				RetainedObjects:   slices.Clone(stepRec.RetainedObjects),
				LoosenedObjects:   slices.Clone(stepRec.LoosenedObjects),
				ExportedPacks:     slices.Clone(stepRec.ExportedPacks),
				ExcludedPacks:     slices.Clone(stepRec.ExcludedPacks),
				WrittenFiles:      slices.Clone(stepRec.WrittenFiles),
				RemovedFiles:      slices.Clone(stepRec.RemovedFiles),
				RoundResult:       stepRec.RoundResult,
				CommitGraphResult: stepRec.CommitGraphResult,
				Substeps:          []TaskRecord{stepRec},
			}
			recordsByTask[step.Task] = agg
			return
		}
		recordsByTask[step.Task] = stepRec
		return
	}

	// Merge second phase (e.g. `TaskGC` background after foreground).
	prev.Phase = step.Phase
	prev.Unchanged = prev.Unchanged && stepRec.Unchanged
	prev.Skipped = prev.Skipped && stepRec.Skipped
	if stepRec.HookRefusal != nil {
		prev.HookRefusal = stepRec.HookRefusal
	}
	if stepRec.Reason != "" {
		prev.Reason = stepRec.Reason
	}
	prev.Notices = append(prev.Notices, stepRec.Notices...)
	prev.WrittenPacks = append(prev.WrittenPacks, stepRec.WrittenPacks...)
	prev.RetiredPacks = append(prev.RetiredPacks, stepRec.RetiredPacks...)
	prev.RemovedObjects = append(prev.RemovedObjects, stepRec.RemovedObjects...)
	prev.RetainedObjects = append(prev.RetainedObjects, stepRec.RetainedObjects...)
	prev.LoosenedObjects = append(prev.LoosenedObjects, stepRec.LoosenedObjects...)
	prev.ExportedPacks = append(prev.ExportedPacks, stepRec.ExportedPacks...)
	if len(stepRec.ExcludedPacks) > 0 {
		prev.ExcludedPacks = slices.Clone(stepRec.ExcludedPacks)
	}
	prev.WrittenFiles = append(prev.WrittenFiles, stepRec.WrittenFiles...)
	prev.RemovedFiles = append(prev.RemovedFiles, stepRec.RemovedFiles...)
	if stepRec.RoundResult != nil {
		prev.RoundResult = stepRec.RoundResult
	}
	if stepRec.CommitGraphResult != nil {
		prev.CommitGraphResult = stepRec.CommitGraphResult
	}
	prev.Substeps = append(prev.Substeps, stepRec)
	recordsByTask[step.Task] = prev
}

func finalizeTaskRecords(selected []TaskName, recordsByTask map[TaskName]TaskRecord) []TaskRecord {
	out := make([]TaskRecord, 0, len(selected))
	for _, t := range selected {
		if rec, ok := recordsByTask[t]; ok {
			out = append(out, rec)
		}
	}
	return out
}

func buildStoppedRunResult(
	res RunResult,
	selected []TaskName,
	phases []PhasedStep,
	failedIdx int,
	recordsByTask map[TaskName]TaskRecord,
	partialStep *TaskRecord,
	cause error,
) (RunResult, error) {
	failed := phases[failedIdx]
	res.FailedStep = &failed
	res.FailedTask = failed.Task
	if isOutcomeUnknown(cause) {
		res.UncertainSteps = []PhasedStep{failed}
		res.UncertainTasks = []TaskName{failed.Task}
	}
	if failedIdx+1 < len(phases) {
		res.UnattemptedSteps = slices.Clone(phases[failedIdx+1:])
	}
	if partialStep != nil && partialStep.Task != "" {
		res.StepRecords = append(res.StepRecords, *partialStep)
		mergeStepIntoTaskRecord(recordsByTask, failed, *partialStep)
	}
	res.Records = finalizeTaskRecords(selected, recordsByTask)

	doneTaskSet := make(map[TaskName]bool)
	remainingTaskSet := make(map[TaskName]bool)
	for _, s := range phases[failedIdx:] {
		remainingTaskSet[s.Task] = true
	}
	for _, s := range res.CompletedSteps {
		if !remainingTaskSet[s.Task] {
			doneTaskSet[s.Task] = true
		}
	}
	attemptedSet := make(map[TaskName]bool)
	for _, s := range phases[:failedIdx+1] {
		attemptedSet[s.Task] = true
	}
	for _, t := range selected {
		switch {
		case doneTaskSet[t]:
			res.CompletedTasks = append(res.CompletedTasks, t)
		case !attemptedSet[t]:
			res.UnattemptedTasks = append(res.UnattemptedTasks, t)
		}
	}

	return res, &PartialRunError{
		FailedTask: failed.Task,
		Phase:      failed.Phase,
		Result:     res,
		Cause:      cause,
	}
}

// PostCommandMode selects explicit post-operation maintenance behavior.
type PostCommandMode uint8

const (
	// PostCommandNone disables post-operation maintenance.
	PostCommandNone PostCommandMode = iota
	// PostCommandPlanOnly evaluates and returns a point-in-time maintenance plan without mutating storage.
	PostCommandPlanOnly
	// PostCommandRunAuto runs due auto-filtered maintenance tasks synchronously.
	PostCommandRunAuto
)

// Valid reports whether m is a defined [PostCommandMode].
func (m PostCommandMode) Valid() bool {
	return m <= PostCommandRunAuto
}

// PostCommandOptions configures [RunPostCommand] and [WithPostMaintenance].
type PostCommandOptions struct {
	Mode PostCommandMode
	Run  RunOptions
}

// DefaultPostCommandOptions returns standard [PostCommandOptions] (`Mode: PostCommandNone`).
func DefaultPostCommandOptions(now time.Time) PostCommandOptions {
	return PostCommandOptions{
		Mode: PostCommandNone,
		Run:  DefaultRunOptions(now),
	}
}

// PostCommandResult holds the point-in-time [PlanResult] and optional
// synchronous auto [RunResult] produced by [RunPostCommand].
type PostCommandResult struct {
	Mode PostCommandMode
	Plan *PlanResult
	Run  *RunResult
}

// RunPostCommand performs explicit post-operation maintenance: when Mode is
// [PostCommandNone], it is a no-op; when [PostCommandPlanOnly], it returns the
// point-in-time auto [PlanResult]; when [PostCommandRunAuto], it obtains the
// point-in-time plan and then synchronously executes [Run] with start-time auto
// evaluation.
func RunPostCommand(ctx context.Context, target Target, opts PostCommandOptions) (PostCommandResult, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in RunPostCommand is misuse")
	}
	if !opts.Mode.Valid() {
		return PostCommandResult{}, &InvalidOptionsError{
			Operation: "RunPostCommand",
			Option:    "Mode",
			Reason:    "unknown PostCommandMode",
		}
	}
	if opts.Mode == PostCommandNone {
		return PostCommandResult{Mode: PostCommandNone}, nil
	}

	sel := opts.Run.Selection
	sel.Auto = true
	planRes, err := Plan(ctx, target, PlanOptions{
		Selection:      sel,
		Thresholds:     opts.Run.Thresholds,
		GlobCompiler:   opts.Run.History.GlobCompiler,
		EvaluationTime: opts.Run.EvaluationTime,
	})
	if err != nil {
		return PostCommandResult{Mode: opts.Mode}, err
	}
	if opts.Mode == PostCommandPlanOnly {
		return PostCommandResult{
			Mode: PostCommandPlanOnly,
			Plan: &planRes,
		}, nil
	}

	runOpts := opts.Run
	runOpts.Selection.Auto = true
	runRes, runErr := Run(ctx, target, runOpts)
	return PostCommandResult{
		Mode: PostCommandRunAuto,
		Plan: &planRes,
		Run:  &runRes,
	}, runErr
}

// WithPostMaintenance composes a completed primary operation `(primary,
// primaryErr)` with explicit post-command maintenance, skipping maintenance if
// `primaryErr != nil` and preserving `primary` unchanged even if post-command
// maintenance fails.
func WithPostMaintenance[R any](
	ctx context.Context,
	primary R,
	primaryErr error,
	target Target,
	opts PostCommandOptions,
) (R, PostCommandResult, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in WithPostMaintenance is misuse")
	}
	if primaryErr != nil || opts.Mode == PostCommandNone {
		return primary, PostCommandResult{Mode: opts.Mode}, primaryErr
	}
	postRes, mErr := RunPostCommand(ctx, target, opts)
	return primary, postRes, mErr
}
