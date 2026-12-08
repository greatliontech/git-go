package maintenance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/syntax/gitdate"
)

// Default threshold and limit constants.
const (
	DefaultGCAuto                 = 6700
	DefaultGCAutoPackLimit        = 50
	DefaultLooseObjectsAuto       = 100
	DefaultIncrementalRepackAuto  = 10
	DefaultGeometricRepackAuto    = 6700
	DefaultGeometricSplitFactor   = 2
	DefaultCommitGraphAuto        = 100
	DefaultReflogExpireAuto       = 100
	DefaultWorktreePruneAuto      = 1
	DefaultRerereGCAuto           = 512
	DefaultLooseBatchSize         = 50000
	DefaultReftableAutoFactor     = 2
	DefaultReflogExpireDays       = 90
	DefaultReflogUnreachableDays  = 30
	DefaultPruneExpireDays        = 14
	DefaultWorktreePruneMonthsAgo = "3.months.ago"
	DefaultAggressiveWindow       = 250
	DefaultAggressiveDepth        = 50
)

// CountPrecision describes how a plan measurement count was obtained.
type CountPrecision uint8

const (
	// CountUnmeasured indicates that no count measurement was performed.
	CountUnmeasured CountPrecision = iota
	// CountExact indicates an exact full inventory count.
	CountExact
	// CountLowerBound indicates a bounded count that stopped once a threshold was reached.
	CountLowerBound
)

// String returns the canonical name of p.
func (p CountPrecision) String() string {
	switch p {
	case CountUnmeasured:
		return "unmeasured"
	case CountExact:
		return "exact"
	case CountLowerBound:
		return "lower-bound"
	default:
		return fmt.Sprintf("CountPrecision(%d)", uint8(p))
	}
}

// ComparisonOp describes the threshold comparison operator evaluated for a
// [TaskDecision].
type ComparisonOp string

const (
	// CompareNone indicates no numeric threshold comparison was evaluated.
	CompareNone ComparisonOp = ""
	// CompareGreater indicates a strict greater-than (>) threshold comparison.
	CompareGreater ComparisonOp = ">"
	// CompareGreaterOrEq indicates a greater-than-or-equal (>=) threshold comparison.
	CompareGreaterOrEq ComparisonOp = ">="
	// CompareForced indicates the task was forced due unconditionally.
	CompareForced ComparisonOp = "forced"
	// CompareDisabled indicates the task's auto threshold is disabled.
	CompareDisabled ComparisonOp = "disabled"
	// CompareExplicit indicates the task was explicitly selected without auto threshold filtering.
	CompareExplicit ComparisonOp = "explicit"
	// CompareSplitOrCount indicates a geometric pack split or loose-object count threshold check.
	CompareSplitOrCount ComparisonOp = "split-or-count>"
	// CompareAutoSelect indicates automatic task selection from a combined heuristic.
	CompareAutoSelect ComparisonOp = "auto-select"
)

// HistoryPolicyRule supplies per-reference or pattern-matched reflog expiry
// cutoffs (`gc.<pattern>.reflogExpire*`).
type HistoryPolicyRule struct {
	Pattern           string
	Matcher           pattern.Matcher
	Expire            gitdate.ExpiryCutoff
	ExpireUnreachable gitdate.ExpiryCutoff
}

// HistoryPolicy resolves total and unreachable reflog expiry cutoffs per
// reference name.
type HistoryPolicy struct {
	DefaultExpire            gitdate.ExpiryCutoff
	DefaultExpireUnreachable gitdate.ExpiryCutoff
	Rules                    []HistoryPolicyRule
	GlobCompiler             pattern.GlobCompiler
}

// DefaultHistoryPolicy returns standard 90-day total and 30-day unreachable
// cutoffs evaluated at now, with unconfigured `refs/stash` set to never expire.
func DefaultHistoryPolicy(now time.Time) HistoryPolicy {
	return HistoryPolicy{
		DefaultExpire:            gitdate.DaysAgoCutoff(now, DefaultReflogExpireDays),
		DefaultExpireUnreachable: gitdate.DaysAgoCutoff(now, DefaultReflogUnreachableDays),
		Rules: []HistoryPolicyRule{{
			Pattern:           "refs/stash",
			Expire:            gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
			ExpireUnreachable: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
		}},
	}
}

func compileHistoryPolicy(op, optionName string, p HistoryPolicy, fallbackCompiler pattern.GlobCompiler) (HistoryPolicy, error) {
	if !p.DefaultExpire.Valid() || !p.DefaultExpireUnreachable.Valid() {
		return HistoryPolicy{}, &InvalidOptionsError{
			Operation: op,
			Option:    optionName,
			Reason:    "invalid HistoryPolicy default expiry cutoff",
		}
	}
	glob := p.GlobCompiler
	if fn, ok := glob.(pattern.GlobCompilerFunc); ok && fn == nil {
		return HistoryPolicy{}, &InvalidOptionsError{
			Operation: op,
			Option:    "GlobCompiler",
			Reason:    "nil pattern.GlobCompilerFunc",
		}
	}
	if glob == nil {
		glob = fallbackCompiler
		if fn, ok := glob.(pattern.GlobCompilerFunc); ok && fn == nil {
			return HistoryPolicy{}, &InvalidOptionsError{
				Operation: op,
				Option:    "GlobCompiler",
				Reason:    "nil pattern.GlobCompilerFunc",
			}
		}
	}
	compiled := p
	if len(p.Rules) == 0 {
		return compiled, nil
	}
	rules := slices.Clone(p.Rules)
	for i, r := range rules {
		if !r.Expire.Valid() || !r.ExpireUnreachable.Valid() {
			return HistoryPolicy{}, &InvalidOptionsError{
				Operation: op,
				Option:    optionName,
				Value:     r.Pattern,
				Reason:    "invalid HistoryPolicyRule expiry cutoff",
			}
		}
		if !rules[i].Expire.IsSet() {
			rules[i].Expire = gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever}
		}
		if !rules[i].ExpireUnreachable.IsSet() {
			rules[i].ExpireUnreachable = gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever}
		}
		m := r.Matcher
		if m != nil {
			if fn, ok := m.(pattern.Func); ok && fn == nil {
				m = nil
			}
		}
		if m != nil || r.Pattern == "" {
			continue
		}
		if glob != nil {
			cm, err := glob.CompileGlob(r.Pattern, pattern.GlobOptions{})
			if err != nil {
				return HistoryPolicy{}, &InvalidOptionsError{
					Operation: op,
					Option:    optionName,
					Value:     r.Pattern,
					Reason:    err.Error(),
					Cause:     err,
				}
			}
			if cm == nil {
				return HistoryPolicy{}, &InvalidOptionsError{
					Operation: op,
					Option:    optionName,
					Value:     r.Pattern,
					Reason:    "glob compiler returned nil pattern.Matcher",
				}
			}
			rules[i].Matcher = cm
		} else {
			rules[i].Matcher = wildmatch.Compile(r.Pattern, wildmatch.Options{})
		}
	}
	compiled.Rules = rules
	return compiled, nil
}

// CutoffsForRef resolves the effective `(total, unreachable)` cutoffs for
// refName: explicit overrides take precedence when supplied by the caller;
// otherwise the first matching rule in `p.Rules` wins (compiling `Pattern` with
// `p.GlobCompiler` or non-pathname `wildmatch` when `Matcher` is nil);
// unconfigured `refs/stash` defaults to never-expire; all other references use
// `DefaultExpire` and `DefaultExpireUnreachable`.
func (p HistoryPolicy) CutoffsForRef(refName reference.Name) (total, unreachable gitdate.ExpiryCutoff, err error) {
	compiled, err := compileHistoryPolicy("CutoffsForRef", "Rules", p, nil)
	if err != nil {
		return gitdate.ExpiryCutoff{}, gitdate.ExpiryCutoff{}, err
	}
	raw := refName.String()
	for _, r := range compiled.Rules {
		m := r.Matcher
		if m != nil {
			if fn, ok := m.(pattern.Func); ok && fn == nil {
				m = nil
			}
		}
		if m != nil && m.Match(raw) {
			return r.Expire, r.ExpireUnreachable, nil
		}
	}
	never := gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever}
	if raw == "refs/stash" {
		return never, never, nil
	}
	defExp := p.DefaultExpire
	if !defExp.IsSet() {
		defExp = never
	}
	defUnreach := p.DefaultExpireUnreachable
	if !defUnreach.IsSet() {
		defUnreach = never
	}
	return defExp, defUnreach, nil
}

// ExtraCondition supplies an optional caller-named due predicate for tasks that
// have no native automatic condition.
type ExtraCondition struct {
	Name  string
	Check func(ctx context.Context, target Target) (bool, error)
}

// Thresholds holds explicit count limits, cutoffs, feature switches, and
// grace/split parameters for [Plan] and auto-filtered [Run].
//
// Zero-value scalar fields carry literal 0/false semantics (`0` disables native
// per-task auto thresholds and `gc.auto`). Call [DefaultThresholds] for Git's
// ready-made default values.
type Thresholds struct {
	GCAuto                int
	GCAutoPackLimit       int
	LooseObjectsAuto      int
	IncrementalRepackAuto int
	GeometricRepackAuto   int
	GeometricSplitFactor  int
	CommitGraphAuto       int
	ReflogExpireAuto      int
	WorktreePruneAuto     int
	RerereGCAuto          int
	ReftableAutoFactor    int
	CommitGraphEnabled    bool
	MultiPackIndexEnabled bool
	WorktreePruneCutoff   time.Time
	History               HistoryPolicy
	RerereCutoffs         rerere.Cutoffs
	ExtraConditions       map[TaskName]ExtraCondition
}

// DefaultThresholds returns Git's ready-made maintenance thresholds evaluated
// at now.
func DefaultThresholds(now time.Time) Thresholds {
	if now.IsZero() {
		now = time.Unix(0, 0).UTC()
	}
	wtCut, _ := gitdate.ParseExpiryDate(DefaultWorktreePruneMonthsAgo, now)
	return Thresholds{
		GCAuto:                DefaultGCAuto,
		GCAutoPackLimit:       DefaultGCAutoPackLimit,
		LooseObjectsAuto:      DefaultLooseObjectsAuto,
		IncrementalRepackAuto: DefaultIncrementalRepackAuto,
		GeometricRepackAuto:   DefaultGeometricRepackAuto,
		GeometricSplitFactor:  DefaultGeometricSplitFactor,
		CommitGraphAuto:       DefaultCommitGraphAuto,
		ReflogExpireAuto:      DefaultReflogExpireAuto,
		WorktreePruneAuto:     DefaultWorktreePruneAuto,
		RerereGCAuto:          DefaultRerereGCAuto,
		ReftableAutoFactor:    DefaultReftableAutoFactor,
		CommitGraphEnabled:    true,
		MultiPackIndexEnabled: true,
		WorktreePruneCutoff:   wtCut.WorktreePruneTime(),
		History:               DefaultHistoryPolicy(now),
		RerereCutoffs:         rerere.DefaultCutoffs(now),
	}
}

// TaskDecision records the point-in-time read-only inquiry result for one
// considered maintenance task.
type TaskDecision struct {
	Task      TaskName
	Due       bool
	Quantity  string
	Source    string
	Measured  int64
	Threshold int64
	Compare   ComparisonOp
	Precision CountPrecision
	Reason    string

	// Task-specific structured observation details retained as data:
	PackMeasurement       *PackMeasurement
	LooseOnlyDue          bool
	GeometricSplitStems   []string
	UncoveredSources      []UncoveredSourceMeasurement
	CommitGraphEnabled    bool
	HeadOnlyEstimate      bool
	WorktreeNativeCount   int
	WorktreeEligibleCount int
	WorktreeInquiry       *WorktreePruneInquiry
	FilesPackMeasurement  *FilesPackMeasurement
	ReftableSelection     *reftable.CompactionSelection
	RerereCount           *rerere.StaleCount
}

// PlanResult is an immutable point-in-time maintenance inquiry answer.
type PlanResult struct {
	EvaluatedAt time.Time
	Auto        bool
	Tasks       []TaskName
	Phases      []PhasedStep
	Decisions   []TaskDecision
	Unattempted []TaskName
}

// DecisionFor returns the [TaskDecision] for task if present in r.Decisions.
func (r PlanResult) DecisionFor(task TaskName) (TaskDecision, bool) {
	for _, d := range r.Decisions {
		if d.Task == task {
			return d, true
		}
	}
	return TaskDecision{}, false
}

// PlanOptions configures a read-only [Plan] inquiry.
type PlanOptions struct {
	Selection      TaskSelectionOptions
	Thresholds     Thresholds
	GlobCompiler   pattern.GlobCompiler
	EvaluationTime time.Time
}

// DefaultPlanOptions returns standard auto-filtered [PlanOptions] evaluated at
// now with [DefaultThresholds] and the default unscheduled `geometric` strategy.
func DefaultPlanOptions(now time.Time) PlanOptions {
	return PlanOptions{
		Selection: TaskSelectionOptions{
			Auto: true,
		},
		Thresholds:     DefaultThresholds(now),
		EvaluationTime: now,
	}
}

// PlanGCThreshold performs a standalone read-only `gc --auto` threshold inquiry
// over target.
func PlanGCThreshold(ctx context.Context, target Target, gcAuto, gcAutoPackLimit int) (TaskDecision, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in PlanGCThreshold is misuse")
	}
	if _, err := target.validateNotEmpty("PlanGCThreshold"); err != nil {
		return TaskDecision{}, err
	}
	if err := ctx.Err(); err != nil {
		return TaskDecision{}, err
	}
	th := Thresholds{
		GCAuto:          gcAuto,
		GCAutoPackLimit: gcAutoPackLimit,
	}
	return evaluateTaskDecision(ctx, target, TaskGC, true, th)
}

// Plan evaluates which selected maintenance tasks are due at
// opts.EvaluationTime without acquiring locks, invoking `pre-auto-gc`, or
// mutating any repository state.
func Plan(ctx context.Context, target Target, opts PlanOptions) (PlanResult, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in Plan is misuse")
	}
	if _, err := target.validateNotEmpty("Plan"); err != nil {
		return PlanResult{}, err
	}
	if opts.Thresholds.GeometricSplitFactor < 0 || opts.Thresholds.GeometricSplitFactor == 1 {
		return PlanResult{}, &InvalidOptionsError{
			Operation: "Plan",
			Option:    "Thresholds.GeometricSplitFactor",
			Value:     fmt.Sprintf("%d", opts.Thresholds.GeometricSplitFactor),
			Reason:    "geometric split factor must be 0 (default 2) or >= 2",
		}
	}
	if opts.Thresholds.ReftableAutoFactor < 0 || opts.Thresholds.ReftableAutoFactor == 1 {
		return PlanResult{}, &InvalidOptionsError{
			Operation: "Plan",
			Option:    "Thresholds.ReftableAutoFactor",
			Value:     fmt.Sprintf("%d", opts.Thresholds.ReftableAutoFactor),
			Reason:    "reftable auto compaction factor must be 0 (default 2) or >= 2",
		}
	}
	if !opts.Thresholds.RerereCutoffs.Resolved.Valid() || !opts.Thresholds.RerereCutoffs.Unresolved.Valid() {
		return PlanResult{}, &InvalidOptionsError{
			Operation: "Plan",
			Option:    "Thresholds.RerereCutoffs",
			Reason:    "invalid rerere expiry cutoff",
		}
	}
	selected, phases, err := SelectTasksAndPhases(opts.Selection)
	if err != nil {
		return PlanResult{}, err
	}
	th := opts.Thresholds
	compiledHistory, err := compileHistoryPolicy("Plan", "Thresholds.History.Rules", th.History, opts.GlobCompiler)
	if err != nil {
		return PlanResult{}, err
	}
	th.History = compiledHistory
	if err := ctx.Err(); err != nil {
		return PlanResult{}, err
	}

	out := PlanResult{
		EvaluatedAt: opts.EvaluationTime,
		Auto:        opts.Selection.Auto,
		Tasks:       selected,
		Phases:      phases,
		Decisions:   make([]TaskDecision, 0, len(selected)),
	}
	for i, task := range selected {
		if err := ctx.Err(); err != nil {
			out.Unattempted = slices.Clone(selected[i:])
			return out, &PlanError{Task: task, Partial: out, Cause: err}
		}
		dec, dErr := evaluateTaskDecision(ctx, target, task, opts.Selection.Auto, th)
		if dErr != nil {
			out.Unattempted = slices.Clone(selected[i+1:])
			return out, &PlanError{Task: task, Partial: out, Cause: dErr}
		}
		out.Decisions = append(out.Decisions, dec)
	}
	return out, nil
}

func evaluateTaskDecision(
	ctx context.Context,
	target Target,
	task TaskName,
	auto bool,
	th Thresholds,
) (TaskDecision, error) {
	if !auto {
		// Check required storage capabilities up front even for non-auto plans.
		if err := checkTaskInquiryCapability(target, task); err != nil {
			return TaskDecision{}, err
		}
		if cond, hasCond := th.ExtraConditions[task]; hasCond && cond.Check != nil {
			due, err := cond.Check(ctx, target)
			if err != nil {
				return TaskDecision{}, err
			}
			reason := cmp.Or(cond.Name, "supplied condition")
			return TaskDecision{
				Task:      task,
				Due:       due,
				Quantity:  "custom-condition",
				Source:    reason,
				Compare:   CompareExplicit,
				Precision: CountExact,
				Reason:    reason,
			}, nil
		}
		return TaskDecision{
			Task:               task,
			Due:                true,
			Quantity:           "selection",
			Source:             "explicit-or-scheduled-selection",
			Compare:            CompareExplicit,
			Precision:          CountUnmeasured,
			Reason:             "selected without auto-threshold filtering",
			CommitGraphEnabled: th.CommitGraphEnabled,
		}, nil
	}

	switch task {
	case TaskGC:
		return measureGCTask(ctx, target, th.GCAuto, th.GCAutoPackLimit)
	case TaskLooseObjects:
		return measureLooseObjectsTask(ctx, target, th.LooseObjectsAuto)
	case TaskIncrementalRepack:
		return measureIncrementalRepackTask(ctx, target, th.IncrementalRepackAuto, th.MultiPackIndexEnabled)
	case TaskGeometricRepack:
		return measureGeometricRepackTask(ctx, target, th.GeometricRepackAuto, cmp.Or(th.GeometricSplitFactor, DefaultGeometricSplitFactor))
	case TaskCommitGraph:
		return measureCommitGraphTask(ctx, target, th.CommitGraphAuto, th.CommitGraphEnabled)
	case TaskReflogExpire:
		return measureReflogExpireTask(ctx, target, th.ReflogExpireAuto, th.History)
	case TaskWorktreePrune:
		return measureWorktreePruneTask(ctx, target, th.WorktreePruneAuto, th.WorktreePruneCutoff)
	case TaskPackRefs:
		return measurePackRefsTask(ctx, target, cmp.Or(th.ReftableAutoFactor, DefaultReftableAutoFactor))
	case TaskRerereGC:
		return measureRerereGCTask(ctx, target, th.RerereGCAuto, th.RerereCutoffs)
	default:
		if err := checkTaskInquiryCapability(target, task); err != nil {
			return TaskDecision{}, err
		}
		if cond, hasCond := th.ExtraConditions[task]; hasCond && cond.Check != nil {
			due, err := cond.Check(ctx, target)
			if err != nil {
				return TaskDecision{}, err
			}
			reason := cmp.Or(cond.Name, "supplied condition")
			return TaskDecision{
				Task:      task,
				Due:       due,
				Quantity:  "custom-condition",
				Source:    reason,
				Compare:   CompareExplicit,
				Precision: CountExact,
				Reason:    reason,
			}, nil
		}
		return TaskDecision{
			Task:      task,
			Due:       false,
			Quantity:  "none",
			Source:    "task-definition",
			Compare:   CompareDisabled,
			Precision: CountUnmeasured,
			Reason:    fmt.Sprintf("task %q has no native automatic due condition", task),
		}, nil
	}
}

func checkTaskInquiryCapability(target Target, task TaskName) error {
	switch task {
	case TaskGC:
		if _, err := unwrapObjectCap[LooseCounter](target, "maintenance.LooseCounter", string(task)); err != nil {
			return err
		}
		_, err := unwrapObjectCap[PackMeasurer](target, "maintenance.PackMeasurer", string(task))
		return err
	case TaskLooseObjects:
		_, err := unwrapObjectCap[LooseCounter](target, "maintenance.LooseCounter", string(task))
		return err
	case TaskIncrementalRepack:
		_, err := unwrapObjectCap[UncoveredMeasurer](target, "maintenance.UncoveredMeasurer", string(task))
		return err
	case TaskGeometricRepack:
		if _, err := unwrapObjectCap[PackInspector](target, "maintenance.PackInspector", string(task)); err != nil {
			return err
		}
		_, err := unwrapObjectCap[LooseCounter](target, "maintenance.LooseCounter", string(task))
		return err
	case TaskRepack:
		_, err := unwrapObjectCap[RemovalRoundRunner](target, "maintenance.RemovalRoundRunner", string(task))
		return err
	case TaskPrune:
		_, err := unwrapObjectCap[LoosePruner](target, "maintenance.LoosePruner", string(task))
		return err
	case TaskMIDX:
		_, err := unwrapObjectCap[MIDXHost](target, "maintenance.MIDXHost", string(task))
		return err
	case TaskWriteBitmaps:
		_, err := unwrapObjectCap[BitmapWriter](target, "maintenance.BitmapWriter", string(task))
		return err
	case TaskWorktreePrune:
		_, err := resolveWorktreePruneInquirer(target, string(task))
		return err
	case TaskPackRefs:
		if target.RawReferences() == nil && target.References() == nil {
			return &reference.CapabilityUnavailableError{Capability: "pack-refs", Subject: string(task)}
		}
		if _, ok := unwrapFilesRefPacker(target); ok {
			return nil
		}
		if _, ok := unwrapReftableCompactor(target); ok {
			return nil
		}
		return &reference.CapabilityUnavailableError{Capability: "pack-refs", Subject: string(task)}
	case TaskRerereGC:
		if target.RerereStore() == nil {
			return &object.CapabilityUnavailableError{Capability: "rerere.Store", Subject: string(task)}
		}
		return nil
	default:
		return nil
	}
}

func measureGCTask(ctx context.Context, target Target, gcAuto, gcAutoPackLimit int) (TaskDecision, error) {
	counter, cErr := unwrapObjectCap[LooseCounter](target, "maintenance.LooseCounter", "gc")
	if cErr != nil {
		return TaskDecision{}, cErr
	}
	measurer, mErr := unwrapObjectCap[PackMeasurer](target, "maintenance.PackMeasurer", "gc")
	if mErr != nil {
		return TaskDecision{}, mErr
	}
	if gcAuto <= 0 {
		return TaskDecision{
			Task:      TaskGC,
			Due:       false,
			Quantity:  "local-loose-objects-or-non-keep-packs",
			Source:    "gc.auto",
			Measured:  0,
			Threshold: int64(gcAuto),
			Compare:   CompareDisabled,
			Precision: CountUnmeasured,
			Reason:    "gc.auto <= 0 disables both collection heuristics",
		}, nil
	}

	looseLimit := gcAuto + 1
	if gcAuto == math.MaxInt {
		looseLimit = 0
	}
	looseCount, stopped, err := counter.CountLooseUpTo(ctx, looseLimit)
	if err != nil {
		return TaskDecision{}, err
	}
	looseDue := looseCount > gcAuto
	loosePrec := CountExact
	if stopped {
		loosePrec = CountLowerBound
	}

	var pm *PackMeasurement
	packDue := false
	if gcAutoPackLimit > 0 {
		m, pErr := measurer.MeasurePacks(ctx)
		if pErr != nil {
			return TaskDecision{}, pErr
		}
		pm = &m
		packDue = m.Count > gcAutoPackLimit
	}

	if packDue {
		return TaskDecision{
			Task:            TaskGC,
			Due:             true,
			Quantity:        "local-non-keep-packs",
			Source:          "objects/pack",
			Measured:        int64(pm.Count),
			Threshold:       int64(gcAutoPackLimit),
			Compare:         CompareGreater,
			Precision:       CountExact,
			Reason:          fmt.Sprintf("local non-keep packs %d > gc.autoPackLimit %d", pm.Count, gcAutoPackLimit),
			PackMeasurement: pm,
			LooseOnlyDue:    false,
		}, nil
	}
	if looseDue {
		return TaskDecision{
			Task:            TaskGC,
			Due:             true,
			Quantity:        "local-loose-objects",
			Source:          "objects/00..ff",
			Measured:        int64(looseCount),
			Threshold:       int64(gcAuto),
			Compare:         CompareGreater,
			Precision:       loosePrec,
			Reason:          fmt.Sprintf("local loose objects %d > gc.auto %d", looseCount, gcAuto),
			PackMeasurement: pm,
			LooseOnlyDue:    true,
		}, nil
	}
	return TaskDecision{
		Task:            TaskGC,
		Due:             false,
		Quantity:        "local-loose-objects",
		Source:          "objects/00..ff",
		Measured:        int64(looseCount),
		Threshold:       int64(gcAuto),
		Compare:         CompareGreater,
		Precision:       loosePrec,
		Reason:          fmt.Sprintf("local loose objects %d <= gc.auto %d and non-keep pack limit not exceeded", looseCount, gcAuto),
		PackMeasurement: pm,
	}, nil
}

func measureLooseObjectsTask(ctx context.Context, target Target, limit int) (TaskDecision, error) {
	counter, err := unwrapObjectCap[LooseCounter](target, "maintenance.LooseCounter", "loose-objects")
	if err != nil {
		return TaskDecision{}, err
	}
	if limit == 0 {
		return TaskDecision{
			Task:      TaskLooseObjects,
			Due:       false,
			Quantity:  "local-loose-objects",
			Source:    "objects/00..ff",
			Threshold: 0,
			Compare:   CompareDisabled,
			Precision: CountUnmeasured,
			Reason:    "loose-objects auto limit is zero",
		}, nil
	}
	if limit < 0 {
		return TaskDecision{
			Task:      TaskLooseObjects,
			Due:       true,
			Quantity:  "local-loose-objects",
			Source:    "objects/00..ff",
			Threshold: int64(limit),
			Compare:   CompareForced,
			Precision: CountUnmeasured,
			Reason:    "negative loose-objects auto limit forces execution",
		}, nil
	}
	count, stopped, err := counter.CountLooseUpTo(ctx, limit)
	if err != nil {
		return TaskDecision{}, err
	}
	prec := CountExact
	if stopped {
		prec = CountLowerBound
	}
	due := count >= limit
	return TaskDecision{
		Task:      TaskLooseObjects,
		Due:       due,
		Quantity:  "local-loose-objects",
		Source:    "objects/00..ff",
		Measured:  int64(count),
		Threshold: int64(limit),
		Compare:   CompareGreaterOrEq,
		Precision: prec,
		Reason:    fmt.Sprintf("local loose objects %d vs limit %d", count, limit),
	}, nil
}

func measureIncrementalRepackTask(ctx context.Context, target Target, limit int, midxEnabled bool) (TaskDecision, error) {
	measurer, err := unwrapObjectCap[UncoveredMeasurer](target, "maintenance.UncoveredMeasurer", "incremental-repack")
	if err != nil {
		return TaskDecision{}, err
	}
	sources, err := measurer.MeasureUncoveredSources(ctx)
	if err != nil {
		return TaskDecision{}, err
	}
	var total int
	for _, s := range sources {
		total += s.Measurement.Count
	}
	if !midxEnabled {
		return TaskDecision{
			Task:             TaskIncrementalRepack,
			Due:              false,
			Quantity:         "uncovered-packs",
			Source:           "objects/pack+alternates",
			Measured:         int64(total),
			Threshold:        int64(limit),
			Compare:          CompareDisabled,
			Precision:        CountExact,
			Reason:           "core.multiPackIndex=false disables incremental-repack",
			UncoveredSources: sources,
		}, nil
	}
	if limit == 0 {
		return TaskDecision{
			Task:             TaskIncrementalRepack,
			Due:              false,
			Quantity:         "uncovered-packs",
			Source:           "objects/pack+alternates",
			Measured:         int64(total),
			Threshold:        0,
			Compare:          CompareDisabled,
			Precision:        CountExact,
			Reason:           "incremental-repack auto limit is zero",
			UncoveredSources: sources,
		}, nil
	}
	if limit < 0 {
		return TaskDecision{
			Task:             TaskIncrementalRepack,
			Due:              true,
			Quantity:         "uncovered-packs",
			Source:           "objects/pack+alternates",
			Measured:         int64(total),
			Threshold:        int64(limit),
			Compare:          CompareForced,
			Precision:        CountExact,
			Reason:           "negative incremental-repack auto limit forces execution",
			UncoveredSources: sources,
		}, nil
	}
	due := total >= limit
	return TaskDecision{
		Task:             TaskIncrementalRepack,
		Due:              due,
		Quantity:         "uncovered-packs",
		Source:           "objects/pack+alternates",
		Measured:         int64(total),
		Threshold:        int64(limit),
		Compare:          CompareGreaterOrEq,
		Precision:        CountExact,
		Reason:           fmt.Sprintf("uncovered packs %d vs limit %d", total, limit),
		UncoveredSources: sources,
	}, nil
}

func measureGeometricRepackTask(ctx context.Context, target Target, limit, splitFactor int) (TaskDecision, error) {
	inspector, err := unwrapObjectCap[PackInspector](target, "maintenance.PackInspector", "geometric-repack")
	if err != nil {
		return TaskDecision{}, err
	}
	counter, err := unwrapObjectCap[LooseCounter](target, "maintenance.LooseCounter", "geometric-repack")
	if err != nil {
		return TaskDecision{}, err
	}
	if splitFactor <= 1 {
		splitFactor = DefaultGeometricSplitFactor
	}
	if limit == 0 {
		return TaskDecision{
			Task:      TaskGeometricRepack,
			Due:       false,
			Quantity:  "geometric-split-or-loose-objects",
			Source:    "objects/pack+objects/00..ff",
			Threshold: 0,
			Compare:   CompareDisabled,
			Precision: CountUnmeasured,
			Reason:    "geometric-repack auto limit is zero",
		}, nil
	}
	if limit < 0 {
		return TaskDecision{
			Task:      TaskGeometricRepack,
			Due:       true,
			Quantity:  "geometric-split-or-loose-objects",
			Source:    "objects/pack+objects/00..ff",
			Threshold: int64(limit),
			Compare:   CompareForced,
			Precision: CountUnmeasured,
			Reason:    "negative geometric-repack auto limit forces execution",
		}, nil
	}
	inv, err := inspector.InspectPackInventory(ctx, false)
	if err != nil {
		return TaskDecision{}, err
	}
	var ordinary []repack.PackCandidate
	for _, item := range inv {
		if item.Local && !item.Candidate.Keep && !item.Candidate.Cruft && !item.Candidate.Promisor {
			ordinary = append(ordinary, item.Candidate)
		}
	}
	splitStems, err := repack.SelectGeometricSplit(ordinary, splitFactor)
	if err != nil {
		return TaskDecision{}, err
	}
	if len(splitStems) > 0 {
		return TaskDecision{
			Task:                TaskGeometricRepack,
			Due:                 true,
			Quantity:            "geometric-ordinary-split",
			Source:              "objects/pack",
			Measured:            int64(len(splitStems)),
			Threshold:           1,
			Compare:             CompareSplitOrCount,
			Precision:           CountExact,
			Reason:              fmt.Sprintf("ordinary pack group has geometric split of %d packs (factor %d)", len(splitStems), splitFactor),
			GeometricSplitStems: splitStems,
		}, nil
	}
	looseLimit := limit + 1
	if limit == math.MaxInt {
		looseLimit = 0
	}
	looseCount, stopped, err := counter.CountLooseUpTo(ctx, looseLimit)
	if err != nil {
		return TaskDecision{}, err
	}
	prec := CountExact
	if stopped {
		prec = CountLowerBound
	}
	looseDue := looseCount > limit
	return TaskDecision{
		Task:      TaskGeometricRepack,
		Due:       looseDue,
		Quantity:  "local-loose-objects",
		Source:    "objects/00..ff",
		Measured:  int64(looseCount),
		Threshold: int64(limit),
		Compare:   CompareSplitOrCount,
		Precision: prec,
		Reason:    fmt.Sprintf("no ordinary geometric split; local loose objects %d vs %d", looseCount, limit),
	}, nil
}

func measureCommitGraphTask(ctx context.Context, target Target, limit int, cgEnabled bool) (TaskDecision, error) {
	rawObjs := target.RawObjects()
	rawRefs := target.RawReferences()
	if rawObjs == nil || rawRefs == nil {
		return TaskDecision{}, &object.CapabilityUnavailableError{
			Capability: "object-and-reference-reader",
			Subject:    "commit-graph",
		}
	}
	refScanner, hasScanner := reference.UnwrapAs[reference.Scanner](rawRefs)
	if !hasScanner || refScanner == nil {
		return TaskDecision{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Scanner",
			Subject:    "commit-graph",
		}
	}
	if limit == 0 {
		return TaskDecision{
			Task:               TaskCommitGraph,
			Due:                false,
			Quantity:           "commits-outside-graph",
			Source:             "references+commit-graph",
			Threshold:          0,
			Compare:            CompareDisabled,
			Precision:          CountUnmeasured,
			Reason:             "commit-graph auto limit is zero",
			CommitGraphEnabled: cgEnabled,
		}, nil
	}
	if limit < 0 {
		return TaskDecision{
			Task:               TaskCommitGraph,
			Due:                true,
			Quantity:           "commits-outside-graph",
			Source:             "references+commit-graph",
			Threshold:          int64(limit),
			Compare:            CompareForced,
			Precision:          CountUnmeasured,
			Reason:             "negative commit-graph auto limit forces due decision",
			CommitGraphEnabled: cgEnabled,
		}, nil
	}

	var loadedGraph commitgraph.Graph
	if cgSrc, ok := object.UnwrapAs[commitgraph.Source](target.Objects()); ok && cgSrc != nil {
		g, gErr := cgSrc.CommitGraph(ctx)
		if gErr != nil {
			return TaskDecision{}, gErr
		}
		loadedGraph = g
	}

	inGraph := func(id object.ID) bool {
		if loadedGraph == nil {
			return false
		}
		_, ok := loadedGraph.Lookup(id)
		return ok
	}

	tips, err := commitgraph.CollectReachableTips(ctx, refScanner, rawObjs)
	if err != nil {
		return TaskDecision{}, err
	}
	seen := make(map[object.ID]bool)
	count := 0
	stopped := false

	for _, tip := range tips {
		if err := ctx.Err(); err != nil {
			return TaskDecision{}, err
		}
		if seen[tip] {
			continue
		}
		seen[tip] = true
		if inGraph(tip) {
			continue
		}
		cObj, cErr := peelToCommitStrictErr(ctx, rawObjs, tip)
		if cErr != nil {
			return TaskDecision{}, cErr
		}
		if cObj == nil {
			continue
		}
		count++
		if count >= limit {
			stopped = true
			break
		}
		stack := []object.Commit{cObj}
		for len(stack) > 0 && !stopped {
			if err := ctx.Err(); err != nil {
				return TaskDecision{}, err
			}
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			parents, pErr := cur.Parents(ctx)
			if pErr != nil {
				if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, object.ErrCorrupt) || errors.Is(pErr, object.ErrMalformedObject) || errors.Is(pErr, promisor.ErrPromised) {
					continue
				}
				return TaskDecision{}, pErr
			}
			for _, pCommit := range parents {
				pid := pCommit.ID()
				if !pid.IsSet() || pid.IsNull() || seen[pid] || inGraph(pid) {
					continue
				}
				loadedParent, lErr := peelToCommitStrictErr(ctx, rawObjs, pid)
				if lErr != nil {
					return TaskDecision{}, lErr
				}
				if loadedParent == nil {
					continue
				}
				seen[pid] = true
				count++
				if count >= limit {
					stopped = true
					break
				}
				stack = append(stack, loadedParent)
			}
		}
		if stopped {
			break
		}
	}

	prec := CountExact
	if stopped {
		prec = CountLowerBound
	}
	return TaskDecision{
		Task:               TaskCommitGraph,
		Due:                count >= limit,
		Quantity:           "commits-outside-graph",
		Source:             "references+commit-graph",
		Measured:           int64(count),
		Threshold:          int64(limit),
		Compare:            CompareGreaterOrEq,
		Precision:          prec,
		Reason:             fmt.Sprintf("reachable commits outside loaded graph %d vs limit %d", count, limit),
		CommitGraphEnabled: cgEnabled,
	}, nil
}

func entryOlderThanCutoff(ts int64, cutoff gitdate.ExpiryCutoff) bool {
	switch cutoff.Kind {
	case gitdate.ExpiryNever, gitdate.ExpiryUnset:
		return false
	case gitdate.ExpiryAll:
		return true
	default:
		return ts < cutoff.Unix
	}
}

func measureReflogExpireTask(ctx context.Context, target Target, limit int, policy HistoryPolicy) (TaskDecision, error) {
	refs := target.RawReferences()
	if target.wt != nil && target.wt.References() != nil {
		wtRefs := target.wt.References()
		if st, ok := reference.UnwrapAs[reference.Store](wtRefs); ok && st != nil && reference.ValidatorOf(st) != nil {
			wtRefs = reference.RawView(st)
		}
		if _, ok := reference.UnwrapAs[reflog.Reader](wtRefs); ok {
			refs = wtRefs
		}
	}
	objs := target.RawObjects()
	if refs == nil {
		return TaskDecision{}, &reference.CapabilityUnavailableError{
			Capability: "reflog.Reader",
			Subject:    "reflog-expire",
		}
	}
	lr, ok := reference.UnwrapAs[reflog.Reader](refs)
	if !ok || lr == nil {
		return TaskDecision{}, &reference.CapabilityUnavailableError{
			Capability: "reflog.Reader",
			Subject:    "reflog-expire",
		}
	}
	if limit == 0 {
		return TaskDecision{
			Task:             TaskReflogExpire,
			Due:              false,
			Quantity:         "head-reflog-expiry-candidates",
			Source:           "logs/HEAD",
			Threshold:        0,
			Compare:          CompareDisabled,
			Precision:        CountUnmeasured,
			Reason:           "reflog-expire auto limit is zero",
			HeadOnlyEstimate: true,
		}, nil
	}
	if limit < 0 {
		return TaskDecision{
			Task:             TaskReflogExpire,
			Due:              true,
			Quantity:         "head-reflog-expiry-candidates",
			Source:           "logs/HEAD",
			Threshold:        int64(limit),
			Compare:          CompareForced,
			Precision:        CountUnmeasured,
			Reason:           "negative reflog-expire auto limit forces execution",
			HeadOnlyEstimate: true,
		}, nil
	}

	headName := reference.MustNewName("HEAD")
	if target.wt != nil && !target.wt.HeadRef().IsZero() {
		headName = target.wt.HeadRef()
	} else if imp := target.effectiveImplicitHead(); !imp.IsZero() {
		headName = imp
	}
	entries, err := lr.History(ctx, headName)
	if err != nil && !errors.Is(err, reference.ErrNotExist) {
		return TaskDecision{}, err
	}
	totalCut, unreachCut, cErr := policy.CutoffsForRef(headName)
	if cErr != nil {
		return TaskDecision{}, cErr
	}

	peelCache := make(map[object.ID]bool)
	peelsToCommit := func(id object.ID) (bool, error) {
		if !id.IsSet() || id.IsNull() || objs == nil {
			return false, nil
		}
		if cached, ok := peelCache[id]; ok {
			return cached, nil
		}
		c, pErr := peelToCommitStrictErr(ctx, objs, id)
		if pErr != nil {
			return false, pErr
		}
		res := c != nil
		peelCache[id] = res
		return res, nil
	}

	count := 0
	stopped := false
	for _, ent := range entries {
		if err := ctx.Err(); err != nil {
			return TaskDecision{}, err
		}
		ts := ent.Committer.When.Seconds
		cand := entryOlderThanCutoff(ts, totalCut)
		if !cand && entryOlderThanCutoff(ts, unreachCut) {
			oldCommit, oErr := peelsToCommit(ent.OldID)
			if oErr != nil {
				return TaskDecision{}, oErr
			}
			if oldCommit {
				cand = true
			} else {
				newCommit, nErr := peelsToCommit(ent.NewID)
				if nErr != nil {
					return TaskDecision{}, nErr
				}
				cand = newCommit
			}
		}
		if cand {
			count++
			if count >= limit {
				stopped = true
				break
			}
		}
	}
	prec := CountExact
	if stopped {
		prec = CountLowerBound
	}
	return TaskDecision{
		Task:             TaskReflogExpire,
		Due:              count >= limit,
		Quantity:         "head-reflog-expiry-candidates",
		Source:           "logs/HEAD",
		Measured:         int64(count),
		Threshold:        int64(limit),
		Compare:          CompareGreaterOrEq,
		Precision:        prec,
		Reason:           fmt.Sprintf("HEAD reflog expiry estimate %d vs limit %d", count, limit),
		HeadOnlyEstimate: true,
	}, nil
}

func measureWorktreePruneTask(ctx context.Context, target Target, limit int, cutoff time.Time) (TaskDecision, error) {
	inqReg, err := resolveWorktreePruneInquirer(target, "worktree-prune")
	if err != nil {
		return TaskDecision{}, err
	}
	if limit == 0 {
		return TaskDecision{
			Task:      TaskWorktreePrune,
			Due:       false,
			Quantity:  "prunable-worktrees",
			Source:    "worktrees",
			Threshold: 0,
			Compare:   CompareDisabled,
			Precision: CountUnmeasured,
			Reason:    "worktree-prune auto limit is zero",
		}, nil
	}
	if limit < 0 {
		return TaskDecision{
			Task:      TaskWorktreePrune,
			Due:       true,
			Quantity:  "prunable-worktrees",
			Source:    "worktrees",
			Threshold: int64(limit),
			Compare:   CompareForced,
			Precision: CountUnmeasured,
			Reason:    "negative worktree-prune auto limit forces execution",
		}, nil
	}

	inq, iErr := inqReg.InquirePrune(ctx, cutoff)
	if iErr != nil {
		return TaskDecision{}, iErr
	}
	natCount := len(inq.NativeCandidates)
	eligCount := len(inq.Eligible)
	return TaskDecision{
		Task:                  TaskWorktreePrune,
		Due:                   natCount >= limit,
		Quantity:              "native-prunable-worktrees",
		Source:                "worktrees",
		Measured:              int64(natCount),
		Threshold:             int64(limit),
		Compare:               CompareGreaterOrEq,
		Precision:             CountExact,
		Reason:                fmt.Sprintf("native prunable worktree candidates %d (executable %d) vs limit %d", natCount, eligCount, limit),
		WorktreeNativeCount:   natCount,
		WorktreeEligibleCount: eligCount,
		WorktreeInquiry:       &inq,
	}, nil
}

func measurePackRefsTask(ctx context.Context, target Target, reftableFactor int) (TaskDecision, error) {
	if target.RawReferences() == nil && target.References() == nil {
		return TaskDecision{}, &reference.CapabilityUnavailableError{
			Capability: "pack-refs",
			Subject:    "pack-refs",
		}
	}
	if fp, ok := unwrapFilesRefPacker(target); ok && fp != nil {
		m, err := fp.MeasurePackRefs(ctx, FilesMeasurePackOptions{
			Objects: checkerForReader(target.RawObjects()),
		})
		if err != nil {
			return TaskDecision{}, err
		}
		return TaskDecision{
			Task:                 TaskPackRefs,
			Due:                  m.AutoDue,
			Quantity:             "eligible-loose-references",
			Source:               "refs+packed-refs",
			Measured:             int64(m.EligibleLoose),
			Threshold:            int64(m.Threshold),
			Compare:              CompareGreaterOrEq,
			Precision:            CountExact,
			Reason:               fmt.Sprintf("files eligible loose refs %d vs auto threshold %d (packed-refs %d bytes)", m.EligibleLoose, m.Threshold, m.PackedBytes),
			FilesPackMeasurement: &m,
		}, nil
	}
	if rc, ok := unwrapReftableCompactor(target); ok && rc != nil {
		if reftableFactor <= 1 {
			reftableFactor = DefaultReftableAutoFactor
		}
		sel, err := rc.SelectAutoCompaction(ctx, reftableFactor)
		if err != nil {
			return TaskDecision{}, err
		}
		span := 0
		if sel.Selected {
			span = sel.End - sel.Start
		}
		return TaskDecision{
			Task:              TaskPackRefs,
			Due:               sel.Selected,
			Quantity:          "reftable-auto-compaction-range",
			Source:            "reftable/tables.list",
			Measured:          int64(span),
			Threshold:         2,
			Compare:           CompareAutoSelect,
			Precision:         CountExact,
			Reason:            fmt.Sprintf("reftable auto compaction selected=%v [%d..%d)", sel.Selected, sel.Start, sel.End),
			ReftableSelection: &sel,
		}, nil
	}
	return TaskDecision{}, &reference.CapabilityUnavailableError{
		Capability: "pack-refs",
		Subject:    "pack-refs",
	}
}

func measureRerereGCTask(ctx context.Context, target Target, limit int, cutoffs rerere.Cutoffs) (TaskDecision, error) {
	rr := target.RerereStore()
	if rr == nil {
		return TaskDecision{}, &object.CapabilityUnavailableError{
			Capability: "rerere.Store",
			Subject:    "rerere-gc",
		}
	}
	if limit == 0 {
		return TaskDecision{
			Task:      TaskRerereGC,
			Due:       false,
			Quantity:  "stale-rerere-variants",
			Source:    "rr-cache",
			Threshold: 0,
			Compare:   CompareDisabled,
			Precision: CountUnmeasured,
			Reason:    "rerere-gc auto limit is zero",
		}, nil
	}
	if limit < 0 {
		return TaskDecision{
			Task:      TaskRerereGC,
			Due:       true,
			Quantity:  "stale-rerere-variants",
			Source:    "rr-cache",
			Threshold: int64(limit),
			Compare:   CompareForced,
			Precision: CountUnmeasured,
			Reason:    "negative rerere-gc auto limit forces execution",
		}, nil
	}
	staleCount, err := rr.CountStale(ctx, rerere.CountStaleOptions{
		Cutoffs:   cutoffs,
		Threshold: limit,
	})
	if err != nil {
		return TaskDecision{}, err
	}
	prec := CountExact
	if staleCount.LowerBound {
		prec = CountLowerBound
	}
	return TaskDecision{
		Task:        TaskRerereGC,
		Due:         staleCount.Count >= limit,
		Quantity:    "stale-rerere-variants",
		Source:      "rr-cache",
		Measured:    int64(staleCount.Count),
		Threshold:   int64(limit),
		Compare:     CompareGreaterOrEq,
		Precision:   prec,
		Reason:      fmt.Sprintf("rerere stale count %d vs limit %d", staleCount.Count, limit),
		RerereCount: &staleCount,
	}, nil
}
