package maintenance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

// PackRefsConfig holds `pack-refs`-specific controls shared by standalone
// [PackRefsTaskOptions] and [RunOptions].
type PackRefsConfig struct {
	All               bool
	IncludeMatchers   []pattern.Matcher
	ExcludeMatchers   []pattern.Matcher
	IncludePatterns   []string
	ExcludePatterns   []string
	GlobCompiler      pattern.GlobCompiler
	Prune             bool
	ReftableStart     int
	ReftableEnd       int
	CleanUnlisted     bool
	LooseLockTimeout  time.Duration
	PackedLockTimeout time.Duration
}

// DefaultPackRefsConfig returns standard [PackRefsConfig] (`All: true`,
// `Prune: true`).
func DefaultPackRefsConfig() PackRefsConfig {
	return PackRefsConfig{
		All:   true,
		Prune: true,
	}
}

// PackRefsTaskOptions configures [PackRefs] across files (`packed-refs`) and
// reftable stack backends.
type PackRefsTaskOptions struct {
	PackRefsConfig
	Auto           bool
	ReftableFactor int
	ExecutionOptions
}

// DefaultPackRefsTaskOptions returns Git-compatible defaults for standalone
// `pack-refs` (`Prune: true`; defaults to `refs/tags/*` unless `All: true` or
// explicit `IncludeMatchers` / `IncludePatterns` are supplied).
func DefaultPackRefsTaskOptions() PackRefsTaskOptions {
	return PackRefsTaskOptions{
		PackRefsConfig: PackRefsConfig{
			Prune: true,
		},
		ReftableFactor: DefaultReftableAutoFactor,
	}
}

func isNilPatternMatcher(m pattern.Matcher) bool {
	if m == nil {
		return true
	}
	if fn, ok := m.(pattern.Func); ok && fn == nil {
		return true
	}
	return false
}

func resolvePackRefsMatchers(
	op string,
	optPrefix string,
	all bool,
	incMatchersIn []pattern.Matcher,
	excMatchersIn []pattern.Matcher,
	incPatterns []string,
	excPatterns []string,
	glob pattern.GlobCompiler,
) ([]pattern.Matcher, []pattern.Matcher, error) {
	if fn, ok := glob.(pattern.GlobCompilerFunc); ok && fn == nil {
		return nil, nil, &InvalidOptionsError{
			Operation: op,
			Option:    optPrefix + "GlobCompiler",
			Reason:    "nil pattern.GlobCompilerFunc",
		}
	}
	var incMatchers []pattern.Matcher
	for _, m := range incMatchersIn {
		if isNilPatternMatcher(m) {
			return nil, nil, &InvalidOptionsError{
				Operation: op,
				Option:    optPrefix + "IncludeMatchers",
				Reason:    "nil pattern.Matcher element",
			}
		}
		incMatchers = append(incMatchers, m)
	}
	var excMatchers []pattern.Matcher
	for _, m := range excMatchersIn {
		if isNilPatternMatcher(m) {
			return nil, nil, &InvalidOptionsError{
				Operation: op,
				Option:    optPrefix + "ExcludeMatchers",
				Reason:    "nil pattern.Matcher element",
			}
		}
		excMatchers = append(excMatchers, m)
	}
	compileGlob := func(pat string) (pattern.Matcher, error) {
		var m pattern.Matcher
		if glob != nil {
			var cErr error
			m, cErr = glob.CompileGlob(pat, pattern.GlobOptions{})
			if cErr != nil {
				return nil, &InvalidOptionsError{
					Operation: op,
					Option:    optPrefix + "GlobCompiler",
					Value:     pat,
					Reason:    cErr.Error(),
					Cause:     cErr,
				}
			}
		} else {
			m = wildmatch.Compile(pat, wildmatch.Options{})
		}
		if isNilPatternMatcher(m) {
			return nil, &InvalidOptionsError{
				Operation: op,
				Option:    optPrefix + "GlobCompiler",
				Reason:    "GlobCompiler returned nil matcher",
			}
		}
		return m, nil
	}
	for _, p := range incPatterns {
		m, err := compileGlob(p)
		if err != nil {
			return nil, nil, err
		}
		incMatchers = append(incMatchers, m)
	}
	if !all && len(incMatchers) == 0 && len(incPatterns) == 0 {
		m, err := compileGlob("refs/tags/*")
		if err != nil {
			return nil, nil, err
		}
		incMatchers = []pattern.Matcher{m}
	}
	for _, p := range excPatterns {
		m, err := compileGlob(p)
		if err != nil {
			return nil, nil, err
		}
		excMatchers = append(excMatchers, m)
	}
	return incMatchers, excMatchers, nil
}

// PackRefs packs loose direct references into `packed-refs` (files backend) or
// compacts a selected contiguous reftable stack range (reftable backend).
func PackRefs(ctx context.Context, target Target, opts PackRefsTaskOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in PackRefs is misuse")
	}
	if _, err := target.validateNotEmpty("PackRefs"); err != nil {
		return TaskRecord{}, err
	}
	if opts.ReftableFactor < 0 || opts.ReftableFactor == 1 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "PackRefs",
			Option:    "ReftableFactor",
			Value:     fmt.Sprintf("%d", opts.ReftableFactor),
			Reason:    "reftable compaction factor must be 0 (default 2) or >= 2",
		}
	}
	if opts.ReftableStart < 0 || opts.ReftableEnd < opts.ReftableStart {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "PackRefs",
			Option:    "ReftableRange",
			Value:     fmt.Sprintf("%d..%d", opts.ReftableStart, opts.ReftableEnd),
			Reason:    "invalid reftable compaction range",
		}
	}
	if opts.LooseLockTimeout < 0 || opts.PackedLockTimeout < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "PackRefs",
			Option:    "LockTimeout",
			Reason:    "lock timeout must be non-negative",
		}
	}
	incMatchers, excMatchers, err := resolvePackRefsMatchers(
		"PackRefs",
		"",
		opts.All,
		opts.IncludeMatchers,
		opts.ExcludeMatchers,
		opts.IncludePatterns,
		opts.ExcludePatterns,
		opts.GlobCompiler,
	)
	if err != nil {
		return TaskRecord{}, err
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}

	if target.RawReferences() == nil && target.References() == nil {
		return TaskRecord{}, &reference.CapabilityUnavailableError{
			Capability: "pack-refs",
			Subject:    "PackRefs",
		}
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskPackRefs, Phase: PhaseForeground})
	rec := TaskRecord{Task: TaskPackRefs, Phase: PhaseForeground}

	if fp, ok := unwrapFilesRefPacker(target); ok && fp != nil {

		if opts.Auto {
			m, mErr := fp.MeasurePackRefs(ctx, FilesMeasurePackOptions{
				Include: incMatchers,
				Exclude: excMatchers,
				Objects: checkerForReader(target.RawObjects()),
			})
			if mErr != nil {
				return rec, mErr
			}
			if !m.AutoDue {
				rec.Unchanged = true
				rec.Skipped = true
				rec.Reason = "files packed-refs auto condition not due"
				emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskSkip, Task: TaskPackRefs, Phase: PhaseForeground})
				return rec, nil
			}
		}

		var peeler RefPeeler
		if rawObjs := target.RawObjects(); rawObjs != nil {
			peeler = RefPeelerFunc(func(pCtx context.Context, id object.ID) (object.ID, bool, error) {
				obj, oErr := rawObjs.Object(pCtx, id)
				if oErr != nil {
					if errors.Is(oErr, object.ErrNotFound) {
						return object.ID{}, false, nil
					}
					return object.ID{}, false, oErr
				}
				if obj.Kind() != object.KindTag {
					return object.ID{}, false, nil
				}
				peeled, pErr := object.PeelTag(pCtx, obj)
				if pErr != nil {
					if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, object.ErrMalformedObject) {
						return object.ID{}, true, nil
					}
					return object.ID{}, false, pErr
				}
				return peeled.ID(), true, nil
			})
		}

		pOpts := FilesPackOptions{
			Include:          incMatchers,
			Exclude:          excMatchers,
			Prune:            opts.Prune,
			Peel:             peeler,
			PeelTraitMatcher: wildmatch.Compile("refs/tags/*", wildmatch.Options{}),
		}
		if opts.LooseLockTimeout > 0 {
			pOpts.LooseLockTimeout = opt.Of(opts.LooseLockTimeout)
		}
		if opts.PackedLockTimeout > 0 {
			pOpts.PackedLockTimeout = opt.Of(opts.PackedLockTimeout)
		}
		res, pErr := fp.PackRefs(ctx, pOpts)
		if pErr != nil {
			rec.PackRefsResult = &res
			return rec, pErr
		}
		rec.PackRefsResult = &res
		rec.Unchanged = !res.PackedReplaced && len(res.RemovedLoose) == 0
		emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskPackRefs, Phase: PhaseForeground})
		return rec, nil
	}

	if rc, ok := unwrapReftableCompactor(target); ok && rc != nil {
		factor := cmp.Or(opts.ReftableFactor, DefaultReftableAutoFactor)
		var cLock opt.Val[time.Duration]
		if opts.PackedLockTimeout > 0 {
			cLock = opt.Of(opts.PackedLockTimeout)
		}
		cOpts := reftable.CompactOptions{
			Auto:        opts.Auto,
			Factor:      factor,
			Start:       opts.ReftableStart,
			End:         opts.ReftableEnd,
			LockTimeout: cLock,
		}
		if opts.Auto {
			sel, sErr := rc.SelectAutoCompaction(ctx, factor)
			if sErr != nil {
				return rec, sErr
			}
			if !sel.Selected {
				rec.Unchanged = true
				if opts.CleanUnlisted {
					clRes, clErr := rc.CleanUnlisted(ctx, reftable.CleanupOptions{LockTimeout: cLock})
					if clErr != nil {
						return rec, clErr
					}
					rec.ReftableCleanup = &clRes
					rec.RemovedFiles = append(rec.RemovedFiles, clRes.Removed...)
					rec.RetainedFiles = append(rec.RetainedFiles, clRes.Retained...)
					if len(clRes.Removed) > 0 {
						rec.Unchanged = false
					}
				}
				emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskPackRefs, Phase: PhaseForeground})
				return rec, nil
			}
		}

		cRes, cErr := rc.Compact(ctx, cOpts)
		if cErr != nil {
			rec.ReftableCompact = &cRes
			return rec, cErr
		}
		rec.ReftableCompact = &cRes
		if cRes.ReplacementTable != "" {
			rec.WrittenFiles = append(rec.WrittenFiles, cRes.ReplacementTable)
		}
		for _, ret := range cRes.Retirements {
			switch ret.Status {
			case reftable.RetirementRemoved:
				rec.RemovedFiles = append(rec.RemovedFiles, cmp.Or(ret.Path, ret.Name))
			case reftable.RetirementRetained:
				rec.RetainedFiles = append(rec.RetainedFiles, cmp.Or(ret.Path, ret.Name))
			}
		}
		rec.Unchanged = !cRes.Published && len(rec.RemovedFiles) == 0

		if opts.CleanUnlisted {
			clRes, clErr := rc.CleanUnlisted(ctx, reftable.CleanupOptions{LockTimeout: cLock})
			if clErr != nil {
				return rec, clErr
			}
			rec.ReftableCleanup = &clRes
			rec.RemovedFiles = append(rec.RemovedFiles, clRes.Removed...)
			rec.RetainedFiles = append(rec.RetainedFiles, clRes.Retained...)
			if len(clRes.Removed) > 0 {
				rec.Unchanged = false
			}
		}
		emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskPackRefs, Phase: PhaseForeground})
		return rec, nil
	}

	return TaskRecord{}, &reference.CapabilityUnavailableError{
		Capability: "pack-refs",
		Subject:    "PackRefs",
	}
}

// HistoryConfig holds `reflog-expire`-specific controls shared by standalone
// [HistoryExpiryOptions] and [RunOptions].
type HistoryConfig struct {
	All              bool
	References       []reference.Name
	GlobCompiler     pattern.GlobCompiler
	ExpireOverride   gitdate.ExpiryCutoff
	UnreachOverride  gitdate.ExpiryCutoff
	StaleFix         bool
	Rewrite          bool
	UpdateTip        bool
	DeleteRefIfEmpty bool
	ExplicitOrdinals []int
	ExpectedHistory  reflog.Expectation
	LockTimeout      time.Duration
}

// DefaultHistoryConfig returns standard [HistoryConfig] (`All: true`).
func DefaultHistoryConfig() HistoryConfig {
	return HistoryConfig{
		All: true,
	}
}

// HistoryExpiryOptions configures [ExpireHistory] (`reflog-expire`).
type HistoryExpiryOptions struct {
	HistoryConfig
	Policy HistoryPolicy
	ExecutionOptions
}

// DefaultHistoryExpiryOptions returns standard Git-compatible
// [HistoryExpiryOptions] evaluated at now (`DefaultHistoryPolicy(now)`).
func DefaultHistoryExpiryOptions(now time.Time) HistoryExpiryOptions {
	return HistoryExpiryOptions{
		Policy:           DefaultHistoryPolicy(now),
		ExecutionOptions: ExecutionOptions{EvaluationTime: now},
	}
}

// ExpireHistory expires reflog entries across selected histories via
// [reflog.Deleter].
func ExpireHistory(ctx context.Context, target Target, opts HistoryExpiryOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in ExpireHistory is misuse")
	}
	effFmt, err := target.validateNotEmpty("ExpireHistory")
	if err != nil {
		return TaskRecord{}, err
	}
	if opts.All && len(opts.References) > 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "ExpireHistory",
			Option:    "All/References",
			Reason:    "All and explicit References cannot be combined",
		}
	}
	if !opts.All && len(opts.References) == 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "ExpireHistory",
			Option:    "References",
			Reason:    "either All or at least one target reference must be selected",
		}
	}
	if len(opts.ExplicitOrdinals) > 0 {
		if opts.All || len(opts.References) != 1 {
			return TaskRecord{}, &InvalidOptionsError{
				Operation: "ExpireHistory",
				Option:    "ExplicitOrdinals",
				Reason:    "explicit ordinal-set selection requires exactly one named reference",
			}
		}
		if !opts.ExpectedHistory.IsSet() {
			return TaskRecord{}, &InvalidOptionsError{
				Operation: "ExpireHistory",
				Option:    "ExpectedHistory",
				Reason:    "explicit ordinal-set selection requires ExpectedHistory",
			}
		}
	} else if opts.ExpectedHistory.IsSet() {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "ExpireHistory",
			Option:    "ExpectedHistory",
			Reason:    "predicate expiry takes no ExpectedHistory",
		}
	}
	if !opts.ExpireOverride.Valid() {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "ExpireHistory",
			Option:    "ExpireOverride",
			Reason:    "invalid ExpireOverride cutoff",
		}
	}
	if !opts.UnreachOverride.Valid() {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "ExpireHistory",
			Option:    "UnreachOverride",
			Reason:    "invalid UnreachOverride cutoff",
		}
	}
	if opts.LockTimeout < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "ExpireHistory",
			Option:    "LockTimeout",
			Reason:    "lock timeout must be non-negative",
		}
	}
	compiledPolicy, pErr := compileHistoryPolicy("ExpireHistory", "Policy.Rules", opts.Policy, opts.GlobCompiler)
	if pErr != nil {
		return TaskRecord{}, pErr
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}

	guardedRefs := target.References()
	rawRefs := target.RawReferences()
	if guardedRefs == nil || rawRefs == nil {
		return TaskRecord{}, &reference.CapabilityUnavailableError{
			Capability: "reflog.Deleter",
			Subject:    "ExpireHistory",
		}
	}
	deleter, ok := reference.UnwrapAs[reflog.Deleter](guardedRefs)
	if !ok || deleter == nil {
		return TaskRecord{}, &reference.CapabilityUnavailableError{
			Capability: "reflog.Deleter",
			Subject:    "ExpireHistory",
		}
	}

	type historyTarget struct {
		resultKey reference.Name
		refName   reference.Name
		rawRefs   reference.Reader
		deleter   reflog.Deleter
		isHead    bool
	}

	var targets []historyTarget
	if opts.All {
		commonRaw := rawRefs
		sharedDeleter := deleter
		privateDeleter := deleter
		resolvedCommon := false
		if target.repo != nil || target.worktrees != nil {
			mainWT, mwErr := target.mainWorktree(ctx)
			if mwErr != nil {
				return TaskRecord{}, mwErr
			}
			if mainWT != nil && mainWT.References() != nil {
				commonGuarded := mainWT.References()
				commonRaw = reference.RawView(commonGuarded)
				if cd, dOK := reference.UnwrapAs[reflog.Deleter](commonGuarded); dOK && cd != nil {
					sharedDeleter = cd
					privateDeleter = cd
					resolvedCommon = true
				}
			}
		}
		if !resolvedCommon && target.repo != nil {
			if reg, rErr := target.repo.RequireRegistry("ExpireHistory"); rErr == nil && reg != nil {
				if crp, cOK := reg.(CommonReferenceProvider); cOK && crp != nil {
					if commonStore := crp.CommonReferences(); commonStore != nil {
						commonRaw = reference.RawView(commonStore)
						wrappedCommon, wErr := target.repo.WrapWorktreeReferences(commonStore)
						if wErr != nil {
							return TaskRecord{}, wErr
						}
						if cd, dOK := reference.UnwrapAs[reflog.Deleter](wrappedCommon); dOK && cd != nil {
							sharedDeleter = cd
							privateDeleter = cd
							resolvedCommon = true
						}
					}
				}
			}
		}
		if !resolvedCommon && target.worktrees != nil {
			if crp, cOK := target.worktrees.(CommonReferenceProvider); cOK && crp != nil {
				if commonStore := crp.CommonReferences(); commonStore != nil {
					commonRaw = reference.RawView(commonStore)
					if cd, dOK := reference.UnwrapAs[reflog.Deleter](commonStore); dOK && cd != nil {
						sharedDeleter = cd
						privateDeleter = cd
						resolvedCommon = true
					}
				}
			}
		}
		if !resolvedCommon {
			if pvp, pOK := reference.UnwrapAs[partition.PhysicalViewProvider](guardedRefs); pOK && pvp != nil {
				if shared := pvp.PhysicalViewSpec().Shared; shared != nil {
					commonRaw = reference.RawView(shared)
					if target.repo != nil {
						wrappedShared, wErr := target.repo.WrapWorktreeReferences(shared)
						if wErr != nil {
							return TaskRecord{}, wErr
						}
						if cd, dOK := reference.UnwrapAs[reflog.Deleter](wrappedShared); dOK && cd != nil {
							privateDeleter = cd
						}
					} else if cd, dOK := reference.UnwrapAs[reflog.Deleter](shared); dOK && cd != nil {
						privateDeleter = cd
					}
				}
			}
		}
		lister, lOK := reference.UnwrapAs[reflog.Lister](commonRaw)
		if !lOK || lister == nil {
			return TaskRecord{}, &reference.CapabilityUnavailableError{
				Capability: "reflog.Lister",
				Subject:    "ExpireHistory",
			}
		}
		listed, lErr := lister.HistoryNames(ctx)
		if lErr != nil {
			return TaskRecord{}, lErr
		}
		for _, n := range listed {
			del := sharedDeleter
			if repository.IsWorktreePrivateReference(n.String()) {
				del = privateDeleter
			}
			targets = append(targets, historyTarget{
				resultKey: n,
				refName:   n,
				rawRefs:   commonRaw,
				deleter:   del,
			})
		}
		if target.repo != nil || target.worktrees != nil {
			linkedWTs, wErr := target.linkedWorktrees(ctx)
			if wErr != nil {
				return TaskRecord{}, wErr
			}
			for wtIdx, lw := range linkedWTs {
				if lw == nil || lw.References() == nil {
					continue
				}
				wtGuarded := lw.References()
				wtRaw := reference.RawView(wtGuarded)
				wtLister, hasWL := reference.UnwrapAs[reflog.Lister](wtRaw)
				wtDeleter, hasWD := reference.UnwrapAs[reflog.Deleter](wtGuarded)
				if !hasWL || wtLister == nil || !hasWD || wtDeleter == nil {
					continue
				}
				wtNames, wnErr := wtLister.HistoryNames(ctx)
				if wnErr != nil {
					return TaskRecord{}, wnErr
				}
				var qualify func(string) string
				if pvp, pOK := reference.UnwrapAs[partition.PhysicalViewProvider](wtGuarded); pOK && pvp != nil {
					qualify = pvp.PhysicalViewSpec().QualifyPrivate
				}
				for _, n := range wtNames {
					wtHead := lw.HeadRef()
					isWTHead := !wtHead.IsZero() && n == wtHead
					if !repository.IsWorktreePrivateReference(n.String()) && !isWTHead {
						continue
					}
					resKey := n
					if repository.IsWorktreePrivateReference(n.String()) {
						if qualify != nil {
							if qName, qErr := reference.NewName(qualify(n.String())); qErr == nil {
								resKey = qName
							}
						} else if qName, qErr := reference.NewName(fmt.Sprintf("worktrees/%d/%s", wtIdx+1, n.String())); qErr == nil {
							resKey = qName
						}
					}
					targets = append(targets, historyTarget{
						resultKey: resKey,
						refName:   n,
						rawRefs:   wtRaw,
						deleter:   wtDeleter,
						isHead:    isWTHead,
					})
				}
			}
		}
	} else {
		for _, n := range opts.References {
			targets = append(targets, historyTarget{
				resultKey: n,
				refName:   n,
				rawRefs:   rawRefs,
				deleter:   deleter,
			})
		}
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskReflogExpire, Phase: PhaseForeground})
	rec := TaskRecord{
		Task:           TaskReflogExpire,
		Phase:          PhaseForeground,
		HistoryResults: make(map[reference.Name]reflog.Result, len(targets)),
		Unchanged:      true,
	}

	rawObjs := target.RawObjects()

	// Explicit ordinal-set mode.
	if len(opts.ExplicitOrdinals) > 0 {
		refName := targets[0].refName
		var delLock opt.Val[time.Duration]
		if opts.LockTimeout > 0 {
			delLock = opt.Of(opts.LockTimeout)
		}
		res, dErr := deleter.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:             refName,
			Ordinals:         slices.Clone(opts.ExplicitOrdinals),
			ExpectedHistory:  opts.ExpectedHistory,
			Rewrite:          opts.Rewrite,
			UpdateTip:        opts.UpdateTip,
			DeleteRefIfEmpty: opts.DeleteRefIfEmpty,
			LockTimeout:      delLock,
		})
		if dErr != nil {
			return rec, dErr
		}
		rec.HistoryResults[refName] = res
		rec.Unchanged = len(res.RemovedEntries) == 0 && (!res.HadSourceRef || res.HasSourceRef) && len(res.CompletedSteps) == 0
		emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskReflogExpire, Phase: PhaseForeground})
		return rec, nil
	}

	// Cache all direct reference tips when needed for `HEAD` / worktree `HEAD`
	// reachability preparation.
	var allTipCommits []object.ID
	var allTipsLoaded bool
	loadAllTipCommits := func() ([]object.ID, error) {
		if allTipsLoaded {
			return allTipCommits, nil
		}
		allTipsLoaded = true
		if rawObjs == nil {
			return nil, nil
		}
		refScanner, hasSc := reference.UnwrapAs[reference.Scanner](rawRefs)
		if !hasSc || refScanner == nil {
			return nil, &reference.CapabilityUnavailableError{
				Capability: "reference.Scanner",
				Subject:    "ExpireHistory",
			}
		}
		var tips []object.ID
		if err := refScanner.Each(ctx, "", func(r reference.Ref) error {
			if !r.Broken && r.Value.IsDirect() && !r.Value.TargetID().IsNull() {
				if c, cErr := peelToCommitStrictErr(ctx, rawObjs, r.Value.TargetID()); cErr != nil {
					return cErr
				} else if c != nil {
					tips = append(tips, c.ID())
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		wts, wErr := target.allWorktrees(ctx)
		if wErr != nil {
			return nil, wErr
		}
		for _, wt := range wts {
			if wtRefs := wt.References(); wtRefs != nil {
				if hRes, hErr := reference.ResolveWithOptions(ctx, wtRefs, wt.HeadRef(), reference.ResolveOptions{MaxSymrefDepth: 64}); hErr == nil && !hRes.Unborn && hRes.ID.IsSet() && !hRes.ID.IsNull() {
					if c, cErr := peelToCommitStrictErr(ctx, rawObjs, hRes.ID); cErr != nil {
						return nil, cErr
					} else if c != nil {
						tips = append(tips, c.ID())
					}
				}
			}
		}
		if imp := target.effectiveImplicitHead(); !imp.IsZero() {
			if hRes, hErr := reference.ResolveWithOptions(ctx, rawRefs, imp, reference.ResolveOptions{MaxSymrefDepth: 64}); hErr == nil && !hRes.Unborn && hRes.ID.IsSet() && !hRes.ID.IsNull() {
				if c, cErr := peelToCommitStrictErr(ctx, rawObjs, hRes.ID); cErr != nil {
					return nil, cErr
				} else if c != nil {
					tips = append(tips, c.ID())
				}
			}
		}
		allTipCommits = object.NormalizeIDSet(tips)
		return allTipCommits, nil
	}

	var customHeadNames map[reference.Name]bool
	var customHeadsLoaded bool
	isTargetHeadRef := func(ht historyTarget) (bool, error) {
		if ht.isHead || isOrdinaryOrWorktreeHead(ht.resultKey) || isOrdinaryOrWorktreeHead(ht.refName) {
			return true, nil
		}
		if target.wt != nil && !target.wt.HeadRef().IsZero() &&
			(ht.resultKey == target.wt.HeadRef() || ht.refName == target.wt.HeadRef()) {
			return true, nil
		}
		if imp := target.effectiveImplicitHead(); !imp.IsZero() &&
			(ht.resultKey == imp || ht.refName == imp) {
			return true, nil
		}
		if !customHeadsLoaded {
			customHeadsLoaded = true
			customHeadNames = make(map[reference.Name]bool)
			wts, wErr := target.allWorktrees(ctx)
			if wErr != nil {
				return false, wErr
			}
			for _, wt := range wts {
				if wt == nil || wt.HeadRef().IsZero() {
					continue
				}
				wh := wt.HeadRef()
				customHeadNames[wh] = true
				if wtRefs := wt.References(); wtRefs != nil {
					if pvp, pOK := reference.UnwrapAs[partition.PhysicalViewProvider](wtRefs); pOK && pvp != nil {
						if qFn := pvp.PhysicalViewSpec().QualifyPrivate; qFn != nil && repository.IsWorktreePrivateReference(wh.String()) {
							if qName, qErr := reference.NewName(qFn(wh.String())); qErr == nil {
								customHeadNames[qName] = true
							}
						}
					}
				}
			}
		}
		return customHeadNames[ht.resultKey] || customHeadNames[ht.refName], nil
	}

	staleCache := make(map[object.ID]bool) // true = complete commit, false = stale/missing/incomplete

	for _, ht := range targets {
		refName := ht.refName
		viewRawRefs := ht.rawRefs
		viewDeleter := ht.deleter
		if err := ctx.Err(); err != nil {
			return rec, err
		}
		totalCut, unreachCut, cErr := compiledPolicy.CutoffsForRef(ht.resultKey)
		if cErr != nil {
			return rec, cErr
		}
		if opts.ExpireOverride.IsSet() {
			totalCut = opts.ExpireOverride
		}
		if opts.UnreachOverride.IsSet() {
			unreachCut = opts.UnreachOverride
		}

		// Shortcut when both cutoffs are never and StaleFix is disabled.
		if !opts.StaleFix && (!totalCut.IsSet() || totalCut.Kind == gitdate.ExpiryNever) && (!unreachCut.IsSet() || unreachCut.Kind == gitdate.ExpiryNever) {
			continue
		}

		unconditionalUnreach := cutoffsUnreachNoLaterThanTotal(totalCut, unreachCut)
		var reachableCommits map[object.ID]bool

		if !unconditionalUnreach && unreachCut.IsSet() && unreachCut.Kind != gitdate.ExpiryNever {
			isHead, hErr := isTargetHeadRef(ht)
			if hErr != nil {
				return rec, hErr
			}
			if isHead {
				tips, tErr := loadAllTipCommits()
				if tErr != nil {
					return rec, tErr
				}
				var wErr error
				reachableCommits, wErr = collectCommitAncestors(ctx, rawObjs, tips)
				if wErr != nil {
					return rec, wErr
				}
			} else {
				tipID, hasTip, tErr := resolveRefDirectID(ctx, viewRawRefs, refName)
				if tErr != nil {
					return rec, tErr
				}
				if !hasTip || rawObjs == nil {
					unconditionalUnreach = true
				} else {
					cObj, cErr := peelToCommitStrictErr(ctx, rawObjs, tipID)
					if cErr != nil {
						return rec, cErr
					}
					if cObj == nil {
						unconditionalUnreach = true
					} else {
						var wErr error
						reachableCommits, wErr = collectCommitAncestors(ctx, rawObjs, []object.ID{cObj.ID()})
						if wErr != nil {
							return rec, wErr
						}
					}
				}
			}
		}

		// Pre-read current entries so any operational read failure during
		// reachability/peel/stale-fix inspection propagates cleanly without turning
		// read errors into permission to delete history.
		lr, hasLR := reference.UnwrapAs[reflog.Reader](viewRawRefs)
		var preEntries []reflog.Entry
		if hasLR && lr != nil {
			ents, rErr := lr.History(ctx, refName)
			if rErr != nil {
				if errors.Is(rErr, reference.ErrNotExist) {
					continue
				}
				return rec, rErr
			}
			preEntries = ents
		}

		peeledCommitByID := make(map[object.ID]object.ID) // entry ID -> peeled commit ID (zero if non-commit/missing)
		inspectEntryID := func(id object.ID) error {
			if !id.IsSet() || id.IsNull() || rawObjs == nil {
				return nil
			}
			if _, done := peeledCommitByID[id]; !done {
				cObj, cErr := peelToCommitStrictErr(ctx, rawObjs, id)
				if cErr != nil {
					return cErr
				}
				if cObj != nil {
					peeledCommitByID[id] = cObj.ID()
				} else {
					peeledCommitByID[id] = object.ID{}
				}
			}
			if opts.StaleFix {
				if _, checked := staleCache[id]; !checked {
					complete, sErr := isCompleteCommitTarget(ctx, effFmt, rawObjs, id)
					if sErr != nil {
						return sErr
					}
					staleCache[id] = complete
				}
			}
			return nil
		}

		for _, ent := range preEntries {
			if err := ctx.Err(); err != nil {
				return rec, err
			}
			if iErr := inspectEntryID(ent.OldID); iErr != nil {
				return rec, iErr
			}
			if iErr := inspectEntryID(ent.NewID); iErr != nil {
				return rec, iErr
			}
		}

		var predErr error
		predicate := func(_ int, entry reflog.Entry) bool {
			if predErr != nil {
				return false
			}
			// Lazily inspect any newly appended entry under lock if not pre-cached.
			for _, id := range []object.ID{entry.OldID, entry.NewID} {
				if id.IsSet() && !id.IsNull() {
					if _, seen := peeledCommitByID[id]; !seen {
						if err := inspectEntryID(id); err != nil {
							predErr = err
							return false
						}
					}
				}
			}

			if opts.StaleFix {
				if (entry.OldID.IsSet() && !entry.OldID.IsNull() && !staleCache[entry.OldID]) ||
					(entry.NewID.IsSet() && !entry.NewID.IsNull() && !staleCache[entry.NewID]) {
					return true
				}
			}

			ts := entry.Committer.When.Seconds
			if entryOlderThanCutoff(ts, totalCut) {
				return true
			}
			if entryOlderThanCutoff(ts, unreachCut) {
				if unconditionalUnreach {
					return true
				}
				if cID := peeledCommitByID[entry.OldID]; cID.IsSet() && !reachableCommits[cID] {
					return true
				}
				if cID := peeledCommitByID[entry.NewID]; cID.IsSet() && !reachableCommits[cID] {
					return true
				}
			}
			return false
		}

		var expLock opt.Val[time.Duration]
		if opts.LockTimeout > 0 {
			expLock = opt.Of(opts.LockTimeout)
		}
		res, dErr := viewDeleter.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:             refName,
			Predicate:        predicate,
			Rewrite:          opts.Rewrite,
			UpdateTip:        opts.UpdateTip,
			DeleteRefIfEmpty: opts.DeleteRefIfEmpty,
			LockTimeout:      expLock,
		})
		if predErr != nil {
			return rec, predErr
		}
		if dErr != nil {
			if errors.Is(dErr, reference.ErrNotExist) {
				continue
			}
			return rec, dErr
		}
		rec.HistoryResults[ht.resultKey] = res
		if len(res.RemovedEntries) > 0 || (res.HadSourceRef && !res.HasSourceRef) || len(res.CompletedSteps) > 0 {
			rec.Unchanged = false
		}
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskReflogExpire, Phase: PhaseForeground})
	return rec, nil
}

func isOrdinaryOrWorktreeHead(name reference.Name) bool {
	s := name.String()
	if s == "HEAD" || s == "main-worktree/HEAD" {
		return true
	}
	if strings.HasPrefix(s, "worktrees/") {
		rest := strings.TrimPrefix(s, "worktrees/")
		if idx := strings.IndexByte(rest, '/'); idx > 0 && rest[idx+1:] == "HEAD" {
			return true
		}
	}
	return false
}

func cutoffsUnreachNoLaterThanTotal(total, unreach gitdate.ExpiryCutoff) bool {
	if !unreach.IsSet() || unreach.Kind == gitdate.ExpiryNever {
		return false
	}
	if total.Kind == gitdate.ExpiryAll {
		return true
	}
	if !total.IsSet() || total.Kind == gitdate.ExpiryNever {
		return false
	}
	if unreach.Kind == gitdate.ExpiryAll {
		return false
	}
	return unreach.Unix <= total.Unix
}

func resolveRefDirectID(ctx context.Context, refs reference.Reader, name reference.Name) (object.ID, bool, error) {
	res, err := reference.ResolveWithOptions(ctx, refs, name, reference.ResolveOptions{MaxSymrefDepth: 64})
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) || errors.Is(err, reference.ErrCorrupt) || errors.Is(err, reference.ErrUnresolvable) {
			return object.ID{}, false, nil
		}
		return object.ID{}, false, err
	}
	if res.Unborn || !res.ID.IsSet() || res.ID.IsNull() {
		return object.ID{}, false, nil
	}
	return res.ID, true, nil
}

func peelToCommitStrictErr(ctx context.Context, r object.Reader, id object.ID) (object.Commit, error) {
	if !id.IsSet() || id.IsNull() || r == nil {
		return nil, nil
	}
	obj, err := r.Object(ctx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, object.ErrCorrupt) || errors.Is(err, object.ErrMalformedObject) || errors.Is(err, promisor.ErrPromised) {
			return nil, nil
		}
		return nil, err
	}
	peeled, err := object.PeelTag(ctx, obj)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, object.ErrCorrupt) || errors.Is(err, object.ErrMalformedObject) || errors.Is(err, promisor.ErrPromised) {
			return nil, nil
		}
		return nil, err
	}
	c, ok := peeled.(object.Commit)
	if !ok {
		return nil, nil
	}
	return c, nil
}

func collectCommitAncestors(ctx context.Context, r object.Reader, tips []object.ID) (map[object.ID]bool, error) {
	visited := make(map[object.ID]bool, len(tips))
	if r == nil || len(tips) == 0 {
		return visited, nil
	}
	stack := make([]object.ID, 0, len(tips))
	for _, id := range tips {
		if id.IsSet() && !id.IsNull() && !visited[id] {
			visited[id] = true
			stack = append(stack, id)
		}
	}
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		cObj, err := peelToCommitStrictErr(ctx, r, cur)
		if err != nil {
			return nil, err
		}
		if cObj == nil {
			continue
		}
		parents, pErr := cObj.Parents(ctx)
		if pErr != nil {
			if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, object.ErrCorrupt) || errors.Is(pErr, object.ErrMalformedObject) || errors.Is(pErr, promisor.ErrPromised) {
				continue
			}
			return nil, pErr
		}
		for _, pCommit := range parents {
			pid := pCommit.ID()
			if pid.IsSet() && !pid.IsNull() && !visited[pid] {
				visited[pid] = true
				stack = append(stack, pid)
			}
		}
	}
	return visited, nil
}

func isCompleteCommitTarget(ctx context.Context, format object.Format, r object.Reader, id object.ID) (bool, error) {
	cObj, err := peelToCommitStrictErr(ctx, r, id)
	if err != nil {
		return false, err
	}
	if cObj == nil {
		return false, nil
	}
	// Verify all parent commits and reachable tree/blob contents exist, propagating
	// operational storage failures while treating missing/corrupt objects as
	// incomplete.
	seed := map[object.ID]bool{cObj.ID(): true}
	var missing bool
	_, _, edges, walkErr := gc.WalkReachabilityBFS(ctx, gc.ReachabilityBFSConfig{
		RootSeeds: seed,
		Resolve: func(oid object.ID) (object.Format, object.Kind, uint64, []byte, bool, error) {
			obj, oErr := r.Object(ctx, oid)
			if oErr != nil {
				if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, object.ErrCorrupt) || errors.Is(oErr, object.ErrMalformedObject) || errors.Is(oErr, promisor.ErrPromised) {
					missing = true
					return format, object.KindInvalid, 0, nil, false, nil
				}
				return format, object.KindInvalid, 0, nil, false, oErr
			}
			b, bErr := object.ReadAll(ctx, obj)
			if bErr != nil {
				if errors.Is(bErr, object.ErrCorrupt) || errors.Is(bErr, object.ErrMalformedObject) || errors.Is(bErr, object.ErrNotFound) {
					missing = true
					return format, object.KindInvalid, 0, nil, false, nil
				}
				return format, object.KindInvalid, 0, nil, false, bErr
			}
			return format, obj.Kind(), uint64(len(b)), b, true, nil
		},
		HasChild: func(oid object.ID) (bool, error) {
			ok, hErr := objectHas(ctx, r, oid)
			if hErr != nil {
				if errors.Is(hErr, object.ErrCorrupt) || errors.Is(hErr, object.ErrMalformedObject) || errors.Is(hErr, promisor.ErrPromised) {
					missing = true
					return false, nil
				}
				return false, hErr
			}
			if !ok {
				missing = true
			}
			return ok, nil
		},
	})
	if walkErr != nil {
		return false, walkErr
	}
	return !missing && len(edges) == 0, nil
}

// WorktreePruneOptions configures [PruneWorktrees].
type WorktreePruneOptions struct {
	Cutoff time.Time
	Quiet  bool
	Events EventSink
}

// DefaultWorktreePruneOptions returns standard [WorktreePruneOptions] evaluated at now.
func DefaultWorktreePruneOptions(now time.Time) WorktreePruneOptions {
	if now.IsZero() {
		now = time.Unix(0, 0).UTC()
	}
	wtCut, _ := gitdate.ParseExpiryDate(DefaultWorktreePruneMonthsAgo, now)
	return WorktreePruneOptions{
		Cutoff: wtCut.WorktreePruneTime(),
	}
}

// PruneWorktrees unregisters unlocked unreachable linked worktrees older than
// opts.Cutoff.
func PruneWorktrees(ctx context.Context, target Target, opts WorktreePruneOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in PruneWorktrees is misuse")
	}
	if _, err := target.validateNotEmpty("PruneWorktrees"); err != nil {
		return TaskRecord{}, err
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}
	mgr, err := target.resolveWorktreeManager("PruneWorktrees")
	if err != nil {
		return TaskRecord{}, err
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskWorktreePrune, Phase: PhaseBackground})
	res, err := mgr.PruneWorktrees(ctx, opts.Cutoff)
	if err != nil {
		return TaskRecord{Task: TaskWorktreePrune, Phase: PhaseBackground, WorktreePruneResult: &res}, err
	}
	rec := TaskRecord{
		Task:                TaskWorktreePrune,
		Phase:               PhaseBackground,
		Unchanged:           len(res.Withdrawn) == 0,
		WorktreePruneResult: &res,
	}
	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskWorktreePrune, Phase: PhaseBackground})
	return rec, nil
}

// RefreshIndexOptions configures [RefreshIndex].
type RefreshIndexOptions struct {
	Refresh worktree.RefreshOptions
	Quiet   bool
	Events  EventSink
}

// DefaultRefreshIndexOptions returns standard [RefreshIndexOptions].
func DefaultRefreshIndexOptions() RefreshIndexOptions {
	return RefreshIndexOptions{
		Refresh: worktree.DefaultRefreshOptions(),
	}
}

// RefreshIndex refreshes cached stat fingerprints on stage-0 entries in the
// target worktree's index while retaining entry content and flags and reporting
// matching and nonmatching paths.
func RefreshIndex(ctx context.Context, target Target, opts RefreshIndexOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in RefreshIndex is misuse")
	}
	if _, err := target.validateNotEmpty("RefreshIndex"); err != nil {
		return TaskRecord{}, err
	}
	if opts.Refresh.LockWaitBound < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "RefreshIndex",
			Option:    "Refresh.LockWaitBound",
			Reason:    "lock wait bound must be non-negative",
		}
	}
	if err := index.ValidateStatOptions(opts.Refresh.Stat); err != nil {
		return TaskRecord{}, err
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}
	wt, err := target.resolveWorktree(ctx)
	if err != nil {
		return TaskRecord{}, err
	}
	if wt == nil {
		return TaskRecord{}, &object.CapabilityUnavailableError{
			Capability: "worktree.Worktree",
			Subject:    "RefreshIndex",
		}
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskRefreshIndex, Phase: PhaseBackground})
	rep, err := wt.RefreshIndexDetail(ctx, opts.Refresh)
	if err != nil {
		return TaskRecord{Task: TaskRefreshIndex, Phase: PhaseBackground}, err
	}
	rec := TaskRecord{
		Task:          TaskRefreshIndex,
		Phase:         PhaseBackground,
		Unchanged:     len(rep.Mutation.Updated) == 0,
		RefreshResult: &rep,
	}
	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskRefreshIndex, Phase: PhaseBackground})
	return rec, nil
}

// RerereGCOptions configures [ExpireRerere].
type RerereGCOptions struct {
	Cutoffs       rerere.Cutoffs
	LockWaitBound time.Duration
	Quiet         bool
	Events        EventSink
}

// DefaultRerereGCOptions returns standard 60-day / 15-day [RerereGCOptions]
// evaluated at now.
func DefaultRerereGCOptions(now time.Time) RerereGCOptions {
	return RerereGCOptions{
		Cutoffs: rerere.DefaultCutoffs(now),
	}
}

// ExpireRerere expires stale conflict recordings in target's [rerere.Store].
func ExpireRerere(ctx context.Context, target Target, opts RerereGCOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in ExpireRerere is misuse")
	}
	if _, err := target.validateNotEmpty("ExpireRerere"); err != nil {
		return TaskRecord{}, err
	}
	if opts.LockWaitBound < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "ExpireRerere",
			Option:    "LockWaitBound",
			Reason:    "lock wait bound must be non-negative",
		}
	}
	if !opts.Cutoffs.Resolved.Valid() || !opts.Cutoffs.Unresolved.Valid() {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "ExpireRerere",
			Option:    "Cutoffs",
			Reason:    "invalid rerere expiry cutoff",
		}
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}
	rr := target.RerereStore()
	if rr == nil {
		return TaskRecord{}, &object.CapabilityUnavailableError{
			Capability: "rerere.Store",
			Subject:    "ExpireRerere",
		}
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskRerereGC, Phase: PhaseBackground})
	expRes, err := rr.Expire(ctx, rerere.ExpireOptions{
		Cutoffs:       opts.Cutoffs,
		LockWaitBound: opts.LockWaitBound,
	})
	if err != nil {
		return TaskRecord{Task: TaskRerereGC, Phase: PhaseBackground, RerereExpireResult: &expRes}, err
	}
	rec := TaskRecord{
		Task:               TaskRerereGC,
		Phase:              PhaseBackground,
		Unchanged:          len(expRes.RemovedVariants) == 0 && len(expRes.RemovedDirs) == 0,
		RerereExpireResult: &expRes,
	}
	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskRerereGC, Phase: PhaseBackground})
	return rec, nil
}

// PrefetchConfig holds `prefetch`-specific remote/transport controls shared by
// standalone [PrefetchTaskOptions] and [RunOptions].
type PrefetchConfig struct {
	Remotes             []remote.Remote
	Peers               map[string]transport.Peer
	Dial                transport.DialOptions
	Transfer            remote.FetchTransferOptions
	BundleBootstrap     opt.Val[remote.BundleBootstrapConfig]
	BlobResolver        revision.BlobExpressionResolver
	GlobCompiler        pattern.GlobCompiler
	SparsePatternParser pattern.PathPatternParser
	Committer           object.Identity
	TransportEvents     transport.EventSink
}

// DefaultPrefetchConfig returns standard [PrefetchConfig].
func DefaultPrefetchConfig() PrefetchConfig {
	def := remote.DefaultPrefetchOptions()
	return PrefetchConfig{
		Dial:                def.Dial,
		Transfer:            def.Transfer,
		SparsePatternParser: wildmatch.PathPatternParser(wildmatch.DefaultPathPatternOptions()),
	}
}

// PrefetchTaskOptions configures [Prefetch] over single-source-of-truth
// repository/store capabilities from [Target].
type PrefetchTaskOptions struct {
	PrefetchConfig
	ExecutionOptions
}

// DefaultPrefetchTaskOptions returns standard [PrefetchTaskOptions].
func DefaultPrefetchTaskOptions() PrefetchTaskOptions {
	return PrefetchTaskOptions{
		PrefetchConfig: DefaultPrefetchConfig(),
	}
}

// Prefetch fetches every configured remote not marked `SkipFetchAll` into
// `refs/prefetch/...` with pruning enabled, tags and `FETCH_HEAD` disabled,
// submodule recursion disabled, and progress quiet iff opts.Quiet is true.
func Prefetch(ctx context.Context, target Target, opts PrefetchTaskOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in Prefetch is misuse")
	}
	effFmt, err := target.validateNotEmpty("Prefetch")
	if err != nil {
		return TaskRecord{}, err
	}
	if fn, ok := opts.SparsePatternParser.(pattern.PathPatternParserFunc); ok && fn == nil {
		return TaskRecord{}, &InvalidOptionsError{Operation: "Prefetch", Option: "SparsePatternParser", Reason: "typed-nil PathPatternParserFunc"}
	}
	for _, rem := range opts.Remotes {
		if rem.SkipFetchAll {
			continue
		}
		if _, rwErr := remote.RewritePrefetchSpecs(rem.FetchSpecs, effFmt); rwErr != nil {
			return TaskRecord{}, rwErr
		}
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}

	objs := target.Objects()
	rawObjs := target.RawObjects()
	guardedRefs := target.References()
	var persister object.Persister
	if rawObjs != nil {
		if p, ok := object.UnwrapAs[object.Persister](rawObjs); ok {
			persister = p
		}
	}
	if persister == nil && objs != nil {
		if p, ok := object.UnwrapAs[object.Persister](objs); ok {
			persister = p
		}
	}
	var localRefs transport.ReferenceSource
	var updater reference.Updater
	var refValidator reference.Validator
	if guardedRefs != nil {
		if rs, ok := guardedRefs.(transport.ReferenceSource); ok {
			localRefs = rs
		} else if src, sErr := resolveReferenceSource(effFmt, guardedRefs, true, "Prefetch"); sErr == nil {
			localRefs = src
		}
		if u, ok := reference.UnwrapAs[reference.Updater](guardedRefs); ok {
			updater = u
		}
		if st, ok := reference.UnwrapAs[reference.Store](guardedRefs); ok && st != nil {
			refValidator = reference.ValidatorOf(st)
		}
	}
	pOpts := remote.PrefetchOptions{
		Format:              effFmt,
		Remotes:             slices.Clone(opts.Remotes),
		Peers:               opts.Peers,
		Dial:                opts.Dial,
		Transfer:            opts.Transfer,
		BundleBootstrap:     opts.BundleBootstrap,
		Objects:             objs,
		Persister:           persister,
		LocalReferences:     localRefs,
		Updater:             updater,
		Validator:           refValidator,
		BlobResolver:        opts.BlobResolver,
		GlobCompiler:        opts.GlobCompiler,
		SparsePatternParser: opts.SparsePatternParser,
		Committer:           opts.Committer,
		Events:              opts.TransportEvents,
	}
	if rawObjs != nil {
		if pub, ok := object.UnwrapAs[pack.IndexedPackPublisher](rawObjs); ok {
			pOpts.Publisher = pub
		}
		if sh, ok := object.UnwrapAs[shallow.Store](rawObjs); ok {
			pOpts.Shallow = sh
		}
		if ps, ok := object.UnwrapAs[promisor.Persister](rawObjs); ok {
			pOpts.Promisor = ps
		}
		if ga, ok := object.UnwrapAs[revision.GraphAccelerator](rawObjs); ok {
			pOpts.GraphAccelerator = ga
		}
	}
	if pOpts.GlobCompiler == nil {
		pOpts.GlobCompiler = wildmatch.Compiler()
	}
	pOpts.Transfer.NoProgress = opts.Quiet
	if opts.Quiet {
		pOpts.Events = nil
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskPrefetch, Phase: PhaseBackground})
	res, err := remote.Prefetch(ctx, pOpts)
	rec := TaskRecord{
		Task:           TaskPrefetch,
		Phase:          PhaseBackground,
		Unchanged:      len(res.CompletedRemotes) == 0,
		PrefetchResult: &res,
	}
	if err != nil {
		return rec, err
	}
	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskPrefetch, Phase: PhaseBackground})
	return rec, nil
}

// ServerInfoReport summarizes static dumb-HTTP server-info file publications
// and removals.
type ServerInfoReport struct {
	Written     []string
	Unchanged   []string
	Removed     []string
	Completed   []string
	Failed      string
	Uncertain   []string
	Unattempted []string
}

// ServerInfoConfig holds `update-server-info`-specific controls shared by
// standalone [ServerInfoTaskOptions] and [RunOptions].
type ServerInfoConfig struct {
	Force bool
}

// DefaultServerInfoConfig returns standard [ServerInfoConfig].
func DefaultServerInfoConfig() ServerInfoConfig {
	return ServerInfoConfig{}
}

// ServerInfoTaskOptions configures explicit [UpdateServerInfo].
type ServerInfoTaskOptions struct {
	ServerInfoConfig
	ExecutionOptions
}

// DefaultServerInfoTaskOptions returns standard [ServerInfoTaskOptions].
func DefaultServerInfoTaskOptions() ServerInfoTaskOptions {
	return ServerInfoTaskOptions{
		ServerInfoConfig: DefaultServerInfoConfig(),
	}
}

// UpdateServerInfo explicitly generates, preflights, and atomically publishes
// `info/refs`, `objects/info/packs`, and `info/rev-cache` cleanup.
func UpdateServerInfo(ctx context.Context, target Target, opts ServerInfoTaskOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in UpdateServerInfo is misuse")
	}
	if _, err := target.validateNotEmpty("UpdateServerInfo"); err != nil {
		return TaskRecord{}, err
	}
	if !target.hasCommonTree() {
		return TaskRecord{}, &object.CapabilityUnavailableError{
			Capability: "CommonTree",
			Subject:    "UpdateServerInfo",
		}
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskUpdateServerInfo, Phase: PhaseBackground})
	rep, err := target.updateServerInfo(ctx, opts.Force)
	if err != nil {
		return TaskRecord{Task: TaskUpdateServerInfo, Phase: PhaseBackground, ServerInfoResult: &rep}, err
	}

	rec := TaskRecord{
		Task:             TaskUpdateServerInfo,
		Phase:            PhaseBackground,
		Unchanged:        len(rep.Written) == 0 && len(rep.Removed) == 0,
		WrittenFiles:     slices.Clone(rep.Written),
		RemovedFiles:     slices.Clone(rep.Removed),
		RetainedFiles:    slices.Clone(rep.Unchanged),
		ServerInfoResult: &rep,
	}
	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskUpdateServerInfo, Phase: PhaseBackground})
	return rec, nil
}

// ConfigEditor is the narrow atomic configuration-editing seam consumed by
// [Register] and [Unregister].
//
// `*config/stores.MaintenanceConfigEditor` satisfies ConfigEditor implicitly.
type ConfigEditor interface {
	ReadState(ctx context.Context) (hasStrategy bool, allScopeRepos []string, targetRepos []string, err error)
	EditLocal(ctx context.Context, setIncrementalStrategy bool) error
	AddTargetRepo(ctx context.Context, canonicalPath string) error
	RemoveTargetRepo(ctx context.Context, canonicalPath string) (removed bool, err error)
}

// RegisterOptions configures [Register].
type RegisterOptions struct {
	RepoPath string
	Editor   ConfigEditor
}

// DefaultRegisterOptions returns standard [RegisterOptions].
func DefaultRegisterOptions() RegisterOptions {
	return RegisterOptions{}
}

// RegisterResult summarizes the outcome of [Register].
type RegisterResult struct {
	RepoPath          string
	LocalAutoDisabled bool
	LocalStrategySet  bool
	AddedToTarget     bool
	AlreadyRegistered bool
}

// Register sets repository-local `maintenance.auto=false`, sets
// `maintenance.strategy=incremental` when no strategy is configured, and
// appends `opts.RepoPath` to `maintenance.repo` in the target global or
// explicit config file unless already present in any supplied scope.
func Register(ctx context.Context, opts RegisterOptions) (RegisterResult, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in Register is misuse")
	}
	if strings.TrimSpace(opts.RepoPath) == "" || strings.ContainsRune(opts.RepoPath, 0) {
		return RegisterResult{}, &InvalidOptionsError{
			Operation: "Register",
			Option:    "RepoPath",
			Value:     opts.RepoPath,
			Reason:    "canonical repository path must be non-empty",
		}
	}
	if opts.Editor == nil {
		return RegisterResult{}, &object.CapabilityUnavailableError{
			Capability: "maintenance.ConfigEditor",
			Subject:    "Register",
		}
	}
	if err := ctx.Err(); err != nil {
		return RegisterResult{}, err
	}

	hasStrat, allRepos, _, err := opts.Editor.ReadState(ctx)
	if err != nil {
		return RegisterResult{}, err
	}
	setIncr := !hasStrat
	if err := opts.Editor.EditLocal(ctx, setIncr); err != nil {
		return RegisterResult{}, err
	}

	already := slices.Contains(allRepos, opts.RepoPath)
	res := RegisterResult{
		RepoPath:          opts.RepoPath,
		LocalAutoDisabled: true,
		LocalStrategySet:  setIncr,
		AlreadyRegistered: already,
	}
	if !already {
		if err := opts.Editor.AddTargetRepo(ctx, opts.RepoPath); err != nil {
			return res, err
		}
		res.AddedToTarget = true
	}
	return res, nil
}

// UnregisterOptions configures [Unregister].
type UnregisterOptions struct {
	RepoPath string
	Force    bool
	Editor   ConfigEditor
}

// DefaultUnregisterOptions returns standard [UnregisterOptions].
func DefaultUnregisterOptions() UnregisterOptions {
	return UnregisterOptions{}
}

// UnregisterResult summarizes the outcome of [Unregister].
type UnregisterResult struct {
	RepoPath  string
	Removed   bool
	Unchanged bool
}

// Unregister removes all exact `maintenance.repo` entries matching
// `opts.RepoPath` from the target global or explicit configuration file,
// leaving local maintenance settings untouched and refusing absent registration
// with [ErrPreconditionFailed] unless `opts.Force` is true.
func Unregister(ctx context.Context, opts UnregisterOptions) (UnregisterResult, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in Unregister is misuse")
	}
	if strings.TrimSpace(opts.RepoPath) == "" || strings.ContainsRune(opts.RepoPath, 0) {
		return UnregisterResult{}, &InvalidOptionsError{
			Operation: "Unregister",
			Option:    "RepoPath",
			Value:     opts.RepoPath,
			Reason:    "canonical repository path must be non-empty",
		}
	}
	if opts.Editor == nil {
		return UnregisterResult{}, &object.CapabilityUnavailableError{
			Capability: "maintenance.ConfigEditor",
			Subject:    "Unregister",
		}
	}
	if err := ctx.Err(); err != nil {
		return UnregisterResult{}, err
	}

	_, _, targetRepos, err := opts.Editor.ReadState(ctx)
	if err != nil {
		return UnregisterResult{}, err
	}
	if !slices.Contains(targetRepos, opts.RepoPath) {
		if !opts.Force {
			return UnregisterResult{}, &PreconditionFailedError{
				Operation: "Unregister",
				Check:     "registered-repository",
				Subject:   opts.RepoPath,
				Reason:    fmt.Sprintf("repository %q is not registered in maintenance.repo", opts.RepoPath),
			}
		}
		return UnregisterResult{RepoPath: opts.RepoPath, Unchanged: true}, nil
	}

	removed, err := opts.Editor.RemoveTargetRepo(ctx, opts.RepoPath)
	if err != nil {
		return UnregisterResult{}, err
	}
	if !removed && !opts.Force {
		return UnregisterResult{}, &PreconditionFailedError{
			Operation: "Unregister",
			Check:     "registered-repository",
			Subject:   opts.RepoPath,
			Reason:    fmt.Sprintf("repository %q was not present in target configuration file", opts.RepoPath),
		}
	}
	return UnregisterResult{
		RepoPath:  opts.RepoPath,
		Removed:   removed,
		Unchanged: !removed,
	}, nil
}
