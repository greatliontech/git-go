package refs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
)

// DeleteBranchOptions configures [DeleteBranch].
type DeleteBranchOptions struct {
	Name                    string
	BranchRef               reference.Name
	RemoteTracking          bool
	Force                   bool
	AllowCheckedOutOverride bool
	Committer               *merge.Actor
	IdentityResolver        merge.IdentityResolver
	Clock                   object.Clock
	HistoryMessageOverride  string
	LockWaitBound           time.Duration
	Events                  EventSink
}

// DefaultDeleteBranchOptions returns default [DeleteBranchOptions].
func DefaultDeleteBranchOptions() DeleteBranchOptions {
	return DeleteBranchOptions{}
}

// DeleteBranchResult reports the outcome of [DeleteBranch].
type DeleteBranchResult struct {
	Ref                   reference.Name
	Name                  string
	RemoteTracking        bool
	DeletedID             object.ID
	DeletedSymbolicTarget reference.Name
	ConfigSectionRemoved  bool
	BatchResult           reference.BatchResult
	Notices               []string
	Steps                 []StepRecord
}

func resolveHeadCommitOptional(ctx context.Context, target Target) (object.Commit, bool, error) {
	res, err := reference.Resolve(ctx, target.References(), target.headRefName())
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) || errors.Is(err, reference.ErrUnresolvable) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if res.Unborn || !res.ID.IsSet() {
		return nil, false, nil
	}
	c, pErr := peelIDToCommit(ctx, target.Objects(), res.ID)
	if pErr != nil {
		return nil, false, nil
	}
	return c, true, nil
}

func resolveRefCommitOptional(ctx context.Context, target Target, refName reference.Name) (object.Commit, bool, error) {
	if refName.IsZero() {
		return nil, false, nil
	}
	res, err := reference.Resolve(ctx, target.References(), refName)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) || errors.Is(err, reference.ErrUnresolvable) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if res.Unborn || !res.ID.IsSet() {
		return nil, false, nil
	}
	c, pErr := peelIDToCommit(ctx, target.Objects(), res.ID)
	if pErr != nil {
		return nil, false, nil
	}
	return c, true, nil
}

func lookupUpstreamRefForBranch(ctx context.Context, target Target, branchShort string) (reference.Name, bool, error) {
	if target.Config() != nil {
		info, err := target.Config().LookupBranchTracking(ctx, branchShort, target.Format(), target.References())
		if err != nil {
			return reference.Name{}, false, err
		}
		if !info.UpstreamRef.IsZero() {
			return info.UpstreamRef, info.PushesToUpstream, nil
		}
	}
	if target.Tracking() != nil {
		if bt, ok := target.Tracking().LookupBranchTracking(branchShort); ok && !bt.Upstream.IsZero() {
			pushes := !bt.Push.IsZero() && bt.Push == bt.Upstream
			return bt.Upstream, pushes, nil
		}
	}
	return reference.Name{}, false, nil
}

// DeleteBranch deletes a local branch (`refs/heads/<Name>`) or local
// remote-tracking reference (`refs/remotes/<Name>` when `RemoteTracking` is
// true), enforcing merged-ancestry checks unless `Force` is true and removing
// any `[branch "<Name>"]` configuration section for local branches.
func DeleteBranch(ctx context.Context, target Target, opts DeleteBranchOptions) (DeleteBranchResult, error) {
	if ctx == nil {
		panic("porcelain/refs: nil context.Context in DeleteBranch is misuse")
	}
	refStore, err := target.requireRefStore("DeleteBranch")
	if err != nil {
		return DeleteBranchResult{}, err
	}
	if opts.Name != "" && !opts.BranchRef.IsZero() {
		return DeleteBranchResult{}, &InvalidOptionsError{
			Operation: "DeleteBranch",
			Option:    "BranchRef",
			Reason:    "Name and BranchRef cannot both be set",
		}
	}
	if opts.Name == "" && opts.BranchRef.IsZero() {
		return DeleteBranchResult{}, &InvalidOptionsError{
			Operation: "DeleteBranch",
			Option:    "Name",
			Reason:    "Name or BranchRef is required",
		}
	}
	if opts.LockWaitBound < 0 {
		return DeleteBranchResult{}, &InvalidOptionsError{
			Operation: "DeleteBranch",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if err := validateRefCommitterInputs("DeleteBranch", opts.Committer, opts.IdentityResolver, opts.Clock); err != nil {
		return DeleteBranchResult{}, err
	}

	var targetRef reference.Name
	if !opts.BranchRef.IsZero() {
		s := opts.BranchRef.String()
		if short, ok := strings.CutPrefix(s, "refs/heads/"); ok {
			if opts.RemoteTracking {
				return DeleteBranchResult{}, &InvalidOptionsError{
					Operation: "DeleteBranch",
					Option:    "BranchRef",
					Value:     s,
					Reason:    "refs/heads/* BranchRef conflicts with RemoteTracking: true",
				}
			}
			_, targetRef, _, err = validateLocalBranchInput("DeleteBranch", "Name", "BranchRef", "", opts.BranchRef, false)
			if err != nil {
				return DeleteBranchResult{}, err
			}
			opts.Name = short
		} else if short, ok := strings.CutPrefix(s, "refs/remotes/"); ok {
			if short == "" || strings.HasPrefix(short, "-") || !refpolicy.IsValidRefName(s) {
				return DeleteBranchResult{}, &InvalidOptionsError{
					Operation: "DeleteBranch",
					Option:    "BranchRef",
					Value:     s,
					Reason:    "must be a valid refs/remotes/* remote-tracking reference",
				}
			}
			targetRef = opts.BranchRef
			opts.Name = short
			opts.RemoteTracking = true
		} else {
			return DeleteBranchResult{}, &InvalidOptionsError{
				Operation: "DeleteBranch",
				Option:    "BranchRef",
				Value:     s,
				Reason:    "BranchRef must be under refs/heads/ or refs/remotes/",
			}
		}
	} else if opts.RemoteTracking {
		if strings.HasPrefix(opts.Name, "-") {
			return DeleteBranchResult{}, &InvalidOptionsError{
				Operation: "DeleteBranch",
				Option:    "Name",
				Value:     opts.Name,
				Reason:    "not a valid remote-tracking branch name",
			}
		}
		full := "refs/remotes/" + opts.Name
		if !refpolicy.IsValidRefName(full) {
			return DeleteBranchResult{}, &InvalidOptionsError{
				Operation: "DeleteBranch",
				Option:    "Name",
				Value:     opts.Name,
				Reason:    "remote-tracking branch name fails reference-format rules",
			}
		}
		targetRef, err = reference.NewName(full)
		if err != nil {
			return DeleteBranchResult{}, &InvalidOptionsError{
				Operation: "DeleteBranch",
				Option:    "Name",
				Value:     opts.Name,
				Reason:    err.Error(),
				Cause:     err,
			}
		}
	} else {
		targetRef, err = validateShortBranchName("DeleteBranch", opts.Name)
		if err != nil {
			return DeleteBranchResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return DeleteBranchResult{}, err
	}
	committer, err := resolveReflogCommitter(ctx, "DeleteBranch", opts.Committer, opts.IdentityResolver, opts.Clock)
	if err != nil {
		return DeleteBranchResult{}, err
	}

	return deleteBranchInternal(ctx, target, refStore, targetRef, opts, committer, nil, true)
}

func deleteBranchInternal(
	ctx context.Context,
	target Target,
	refStore reference.Store,
	targetRef reference.Name,
	opts DeleteBranchOptions,
	committer object.Identity,
	pinnedOld *reference.Expectation,
	allowHeadFallback bool,
) (DeleteBranchResult, error) {
	curVal, existed, err := inspectDirectOrMissingRef(ctx, refStore, targetRef)
	if err != nil {
		return DeleteBranchResult{}, err
	}
	if !existed {
		return DeleteBranchResult{}, &PreconditionFailedError{
			Operation: "DeleteBranch",
			Check:     "branch-exists",
			Subject:   targetRef.String(),
			Reason:    fmt.Sprintf("branch %q not found", opts.Name),
			Cause:     &reference.NotExistError{Name: targetRef},
		}
	}

	if !opts.RemoteTracking && !opts.AllowCheckedOutOverride {
		atts, aErr := target.effectiveWorktreeAttachments(ctx)
		if aErr != nil {
			return DeleteBranchResult{}, aErr
		}
		for _, att := range atts {
			if !att.Detached && att.CheckedOutBranch == targetRef {
				return DeleteBranchResult{}, &PreconditionFailedError{
					Operation: "DeleteBranch",
					Check:     "not-checked-out",
					Subject:   targetRef.String(),
					Observed:  att.WorktreeID,
					Reason:    fmt.Sprintf("cannot delete branch %q checked out in worktree %q", opts.Name, att.WorktreeID),
				}
			}
		}
	}

	var out DeleteBranchResult
	out.Ref = targetRef
	out.Name = opts.Name
	out.RemoteTracking = opts.RemoteTracking
	if curVal.IsDirect() {
		out.DeletedID = curVal.TargetID()
	} else {
		out.DeletedSymbolicTarget = curVal.Target()
	}

	if !opts.RemoteTracking && !opts.Force {
		if !curVal.IsDirect() {
			return out, &PreconditionFailedError{
				Operation: "DeleteBranch",
				Check:     "merged-ancestry",
				Subject:   targetRef.String(),
				Reason:    "symbolic branch cannot be verified as merged without Force",
			}
		}
		branchCommit, pErr := peelIDToCommit(ctx, target.Objects(), curVal.TargetID())
		if pErr != nil {
			return out, &PreconditionFailedError{
				Operation: "DeleteBranch",
				Check:     "merged-ancestry",
				Subject:   targetRef.String(),
				Reason:    "branch tip does not peel to a commit",
				Cause:     pErr,
			}
		}

		upRef, _, uErr := lookupUpstreamRefForBranch(ctx, target, opts.Name)
		if uErr != nil {
			return out, uErr
		}
		upCommit, hasUpCommit, uResErr := resolveRefCommitOptional(ctx, target, upRef)
		if uResErr != nil {
			return out, uResErr
		}
		headCommit, hasHeadCommit, hResErr := resolveHeadCommitOptional(ctx, target)
		if hResErr != nil {
			return out, hResErr
		}

		var checkTarget object.Commit
		var checkName string
		usedUpstream := false
		if hasUpCommit {
			checkTarget = upCommit
			checkName = upRef.String()
			usedUpstream = true
		} else if allowHeadFallback && hasHeadCommit {
			checkTarget = headCommit
			checkName = target.headRefName().String()
		} else {
			return out, &PreconditionFailedError{
				Operation: "DeleteBranch",
				Check:     "merged-ancestry",
				Subject:   targetRef.String(),
				Reason:    fmt.Sprintf("branch %q is not fully merged (no resolvable comparison commit)", opts.Name),
			}
		}

		ancRes, aErr := revision.IsAncestor(ctx, branchCommit, checkTarget)
		if aErr != nil {
			return out, aErr
		}

		if usedUpstream && hasHeadCommit {
			headAnc, hAncErr := revision.IsAncestor(ctx, branchCommit, headCommit)
			if hAncErr != nil {
				return out, hAncErr
			}
			if ancRes.IsAncestor && !headAnc.IsAncestor {
				emitNotice(
					ctx,
					opts.Events,
					&out.Notices,
					"DeleteBranch",
					"merged-check",
					targetRef.String(),
					fmt.Sprintf("branch %q was merged into %s, but not yet merged to HEAD", opts.Name, checkName),
				)
			} else if !ancRes.IsAncestor && headAnc.IsAncestor {
				note := fmt.Sprintf("branch %q is merged to HEAD, but not merged into upstream %s", opts.Name, checkName)
				emitNotice(ctx, opts.Events, &out.Notices, "DeleteBranch", "merged-check", targetRef.String(), note)
				return out, &PreconditionFailedError{
					Operation: "DeleteBranch",
					Check:     "merged-ancestry",
					Subject:   targetRef.String(),
					Observed:  checkName,
					Notices:   slices.Clone(out.Notices),
					Reason:    note,
				}
			}
		}

		if !ancRes.IsAncestor {
			return out, &PreconditionFailedError{
				Operation: "DeleteBranch",
				Check:     "merged-ancestry",
				Subject:   targetRef.String(),
				Observed:  checkName,
				Notices:   slices.Clone(out.Notices),
				Reason:    fmt.Sprintf("branch %q is not fully merged into %s", opts.Name, checkName),
			}
		}
	}

	var cfgStore ConfigStore
	if !opts.RemoteTracking && target.Config() != nil {
		var cErr error
		cfgStore, cErr = target.requireConfigStore("DeleteBranch")
		if cErr != nil {
			return out, cErr
		}
	}

	oldExp := reference.ExpectValue(curVal)
	if pinnedOld != nil {
		oldExp = *pinnedOld
	}

	msg := opts.HistoryMessageOverride
	batchCtx := repository.WithLogMetadata(ctx, committer, msg)
	if opts.AllowCheckedOutOverride {
		batchCtx = reference.WithAllowCheckedOutRefs(batchCtx, targetRef)
	}

	bRes, err := refStore.Update(batchCtx, reference.Batch{
		Updates: []reference.Update{{
			Name:    targetRef,
			Old:     oldExp,
			New:     reference.Delete(),
			NoDeref: true,
		}},
		LockTimeout: effectiveLockTimeout(opts.LockWaitBound),
	})
	if err != nil {
		return out, err
	}
	out.BatchResult = bRes
	recordCompletedStep(ctx, opts.Events, &out.Steps, "DeleteBranch", "delete-ref", targetRef.String())

	if !opts.RemoteTracking && cfgStore != nil {
		removed, cErr := cfgStore.RemoveBranchSection(ctx, opts.Name, opts.LockWaitBound)
		if cErr != nil {
			return out, &PhaseFailureError{
				Operation: "DeleteBranch",
				Phase:     "remove-branch-config",
				Steps:     slices.Clone(out.Steps),
				Notices:   slices.Clone(out.Notices),
				Cause:     cErr,
			}
		}
		out.ConfigSectionRemoved = removed
		if removed {
			recordCompletedStep(ctx, opts.Events, &out.Steps, "DeleteBranch", "remove-branch-config", opts.Name)
		}
	}

	return out, nil
}

// DeleteMergedBranchesOptions configures [DeleteMergedBranches].
type DeleteMergedBranchesOptions struct {
	UpstreamPatterns []string
	UpstreamRefs     []reference.Name
	UpstreamMatchers []pattern.Matcher
	BranchPatterns   []string
	BranchMatchers   []pattern.Matcher
	GlobCompiler     pattern.GlobCompiler
	DryRun           bool
	Committer        *merge.Actor
	IdentityResolver merge.IdentityResolver
	Clock            object.Clock
	LockWaitBound    time.Duration
	Events           EventSink
}

// DefaultDeleteMergedBranchesOptions returns default [DeleteMergedBranchesOptions].
func DefaultDeleteMergedBranchesOptions() DeleteMergedBranchesOptions {
	return DeleteMergedBranchesOptions{}
}

// DeleteMergedBranchesResult reports the selected, deleted, protected, and
// upstream-cleared branches from [DeleteMergedBranches].
type DeleteMergedBranchesResult struct {
	DryRun          bool
	Selected        []string
	Deleted         []DeleteBranchResult
	ProtectedBases  []string
	ClearedUpstream []string
	SkippedOptOut   []string
	Notices         []string
	Steps           []StepRecord
}

func hasWildmatchChars(s string) bool {
	return strings.ContainsAny(s, "*?[\\")
}

func validateMatcherSlice(op, optName string, matchers []pattern.Matcher) error {
	for _, m := range matchers {
		if m == nil {
			return &InvalidOptionsError{
				Operation: op,
				Option:    optName,
				Reason:    "matcher must not be nil",
			}
		}
		if fn, ok := m.(pattern.Func); ok && fn == nil {
			return &InvalidOptionsError{
				Operation: op,
				Option:    optName,
				Reason:    "nil pattern.Func",
			}
		}
	}
	return nil
}

func validateGlobCompiler(op string, glob pattern.GlobCompiler) error {
	if fn, ok := glob.(pattern.GlobCompilerFunc); ok && fn == nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "GlobCompiler",
			Reason:    "nil GlobCompilerFunc",
		}
	}
	return nil
}

func compilePathnameWildmatch(op string, glob pattern.GlobCompiler, pat string) (pattern.Matcher, error) {
	if err := validateGlobCompiler(op, glob); err != nil {
		return nil, err
	}
	if glob != nil {
		m, err := glob.CompileGlob(pat, pattern.GlobOptions{Pathname: true, CaseFold: false})
		if err != nil {
			return nil, &InvalidOptionsError{
				Operation: op,
				Option:    "GlobCompiler",
				Value:     pat,
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		if m == nil {
			return nil, &InvalidOptionsError{
				Operation: op,
				Option:    "GlobCompiler",
				Value:     pat,
				Reason:    "GlobCompiler returned nil Matcher",
			}
		}
		if fn, ok := m.(pattern.Func); ok && fn == nil {
			return nil, &InvalidOptionsError{
				Operation: op,
				Option:    "GlobCompiler",
				Value:     pat,
				Reason:    "GlobCompiler returned nil pattern.Func",
			}
		}
		return m, nil
	}
	return wildmatch.Compile(pat, wildmatch.Options{Pathname: true, CaseFold: false}), nil
}

type compiledUpstreamPattern struct {
	isGlob    bool
	matcher   pattern.Matcher
	exactName reference.Name
}

func validateUpstreamPatternInputs(
	op string,
	patOpt, refOpt, matcherOpt string,
	rawPatterns []string,
	exactRefs []reference.Name,
	explicitMatchers []pattern.Matcher,
	glob pattern.GlobCompiler,
) error {
	if err := validateGlobCompiler(op, glob); err != nil {
		return err
	}
	if err := validateMatcherSlice(op, matcherOpt, explicitMatchers); err != nil {
		return err
	}
	for _, pat := range rawPatterns {
		if pat == "" {
			return &InvalidOptionsError{
				Operation: op,
				Option:    patOpt,
				Reason:    "upstream pattern must not be empty",
			}
		}
	}
	for _, uRef := range exactRefs {
		if uRef.IsZero() {
			return &InvalidOptionsError{
				Operation: op,
				Option:    refOpt,
				Reason:    "upstream reference must not be zero",
			}
		}
		s := uRef.String()
		if !strings.HasPrefix(s, "refs/heads/") && !strings.HasPrefix(s, "refs/remotes/") {
			return &InvalidOptionsError{
				Operation: op,
				Option:    refOpt,
				Value:     s,
				Reason:    "upstream reference must be under refs/heads/ or refs/remotes/",
			}
		}
	}
	return nil
}

func compileUpstreamPatterns(
	ctx context.Context,
	target Target,
	op string,
	patOpt, refOpt, matcherOpt string,
	rawPatterns []string,
	exactRefs []reference.Name,
	explicitMatchers []pattern.Matcher,
	glob pattern.GlobCompiler,
) ([]compiledUpstreamPattern, error) {
	if err := validateUpstreamPatternInputs(op, patOpt, refOpt, matcherOpt, rawPatterns, exactRefs, explicitMatchers, glob); err != nil {
		return nil, err
	}
	out := make([]compiledUpstreamPattern, 0, len(rawPatterns)+len(exactRefs)+len(explicitMatchers))
	for _, pat := range rawPatterns {
		if hasWildmatchChars(pat) {
			m, err := compilePathnameWildmatch(op, glob, pat)
			if err != nil {
				return nil, err
			}
			out = append(out, compiledUpstreamPattern{
				isGlob:  true,
				matcher: m,
			})
			continue
		}
		// Non-glob pattern MUST resolve unambiguously to a local or remote-tracking branch.
		matched, count, err := dwimBranchOrRemoteOnly(ctx, target.References(), pat)
		if err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, &PreconditionFailedError{
				Operation: op,
				Check:     "upstream-pattern",
				Subject:   pat,
				Reason:    fmt.Sprintf("upstream pattern %q does not match an existing local or remote-tracking branch", pat),
			}
		}
		if count > 1 {
			return nil, &PreconditionFailedError{
				Operation: op,
				Check:     "upstream-pattern-unambiguous",
				Subject:   pat,
				Reason:    fmt.Sprintf("upstream pattern %q is ambiguous across multiple branches", pat),
			}
		}
		out = append(out, compiledUpstreamPattern{
			exactName: matched,
		})
	}
	for _, uRef := range exactRefs {
		res, rErr := reference.Resolve(ctx, target.References(), uRef)
		if rErr != nil || res.Unborn || !res.ID.IsSet() || res.Name.IsZero() {
			return nil, &PreconditionFailedError{
				Operation: op,
				Check:     "upstream-pattern",
				Subject:   uRef.String(),
				Reason:    fmt.Sprintf("upstream reference %q does not resolve to an existing branch", uRef),
				Cause:     rErr,
			}
		}
		resStr := res.Name.String()
		if !strings.HasPrefix(resStr, "refs/heads/") && !strings.HasPrefix(resStr, "refs/remotes/") {
			return nil, &PreconditionFailedError{
				Operation: op,
				Check:     "upstream-pattern",
				Subject:   uRef.String(),
				Observed:  resStr,
				Reason:    fmt.Sprintf("upstream reference %q resolves to %q outside refs/heads/ and refs/remotes/", uRef, resStr),
			}
		}
		out = append(out, compiledUpstreamPattern{
			exactName: res.Name,
		})
	}
	for _, m := range explicitMatchers {
		out = append(out, compiledUpstreamPattern{
			isGlob:  true,
			matcher: m,
		})
	}
	return out, nil
}

func dwimBranchOrRemoteOnly(ctx context.Context, refs reference.Reader, spelling string) (reference.Name, int, error) {
	candidates := []string{
		spelling,
		"refs/" + spelling,
		"refs/heads/" + spelling,
		"refs/remotes/" + spelling,
		"refs/remotes/" + spelling + "/HEAD",
	}
	var first reference.Name
	seen := make(map[string]bool, len(candidates))
	count := 0
	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return reference.Name{}, 0, err
		}
		if !refpolicy.IsValidRefName(cand) {
			continue
		}
		cn, nErr := reference.NewName(cand)
		if nErr != nil {
			continue
		}
		res, rErr := reference.Resolve(ctx, refs, cn)
		if rErr != nil {
			if errors.Is(rErr, reference.ErrNotExist) ||
				errors.Is(rErr, reference.ErrInvalidName) ||
				errors.Is(rErr, reference.ErrUnresolvable) {
				continue
			}
			return reference.Name{}, 0, rErr
		}
		if res.Unborn || !res.ID.IsSet() || res.Name.IsZero() {
			continue
		}
		resolvedStr := res.Name.String()
		if !strings.HasPrefix(resolvedStr, "refs/heads/") && !strings.HasPrefix(resolvedStr, "refs/remotes/") {
			continue
		}
		if seen[resolvedStr] {
			continue
		}
		seen[resolvedStr] = true
		if count == 0 {
			first = res.Name
		}
		count++
	}
	return first, count, nil
}

func matchesAnyUpstreamPattern(upRef reference.Name, patterns []compiledUpstreamPattern) bool {
	full := upRef.String()
	stripped := full
	if s, ok := strings.CutPrefix(full, "refs/heads/"); ok {
		stripped = s
	} else if s, ok := strings.CutPrefix(full, "refs/remotes/"); ok {
		stripped = s
	} else {
		return false
	}
	for _, p := range patterns {
		if p.isGlob {
			if p.matcher.Match(stripped) {
				return true
			}
		} else if upRef == p.exactName {
			return true
		}
	}
	return false
}

func matchesBranchFilter(shortName string, matchers []pattern.Matcher) bool {
	if len(matchers) == 0 {
		return true
	}
	for _, m := range matchers {
		if m.Match(shortName) {
			return true
		}
	}
	return false
}

// DeleteMergedBranches selects and deletes local branches merged into their
// matching configured upstream, protecting stacked local bases and optionally
// running in dry-run mode.
func DeleteMergedBranches(ctx context.Context, target Target, opts DeleteMergedBranchesOptions) (DeleteMergedBranchesResult, error) {
	if ctx == nil {
		panic("porcelain/refs: nil context.Context in DeleteMergedBranches is misuse")
	}
	var refStore reference.Store
	var cfgStore ConfigStore
	if opts.DryRun {
		if err := target.validateRead("DeleteMergedBranches"); err != nil {
			return DeleteMergedBranchesResult{}, err
		}
	} else {
		var err error
		refStore, err = target.requireRefStore("DeleteMergedBranches")
		if err != nil {
			return DeleteMergedBranchesResult{}, err
		}
		cfgStore, err = target.requireConfigStore("DeleteMergedBranches")
		if err != nil {
			return DeleteMergedBranchesResult{}, err
		}
	}
	if len(opts.UpstreamPatterns)+len(opts.UpstreamRefs)+len(opts.UpstreamMatchers) == 0 {
		return DeleteMergedBranchesResult{}, &InvalidOptionsError{
			Operation: "DeleteMergedBranches",
			Option:    "UpstreamPatterns",
			Reason:    "at least one upstream pattern, ref, or matcher is required",
		}
	}
	if opts.LockWaitBound < 0 {
		return DeleteMergedBranchesResult{}, &InvalidOptionsError{
			Operation: "DeleteMergedBranches",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if err := validateUpstreamPatternInputs(
		"DeleteMergedBranches",
		"UpstreamPatterns",
		"UpstreamRefs",
		"UpstreamMatchers",
		opts.UpstreamPatterns,
		opts.UpstreamRefs,
		opts.UpstreamMatchers,
		opts.GlobCompiler,
	); err != nil {
		return DeleteMergedBranchesResult{}, err
	}
	if err := validateMatcherSlice("DeleteMergedBranches", "BranchMatchers", opts.BranchMatchers); err != nil {
		return DeleteMergedBranchesResult{}, err
	}
	branchMatchers := make([]pattern.Matcher, 0, len(opts.BranchPatterns)+len(opts.BranchMatchers))
	for _, bp := range opts.BranchPatterns {
		if bp == "" {
			return DeleteMergedBranchesResult{}, &InvalidOptionsError{
				Operation: "DeleteMergedBranches",
				Option:    "BranchPatterns",
				Reason:    "branch filter pattern must not be empty",
			}
		}
		m, cErr := compilePathnameWildmatch("DeleteMergedBranches", opts.GlobCompiler, bp)
		if cErr != nil {
			return DeleteMergedBranchesResult{}, cErr
		}
		branchMatchers = append(branchMatchers, m)
	}
	branchMatchers = append(branchMatchers, opts.BranchMatchers...)
	if err := validateRefCommitterInputs("DeleteMergedBranches", opts.Committer, opts.IdentityResolver, opts.Clock); err != nil {
		return DeleteMergedBranchesResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return DeleteMergedBranchesResult{}, err
	}
	var committer object.Identity
	if !opts.DryRun {
		var err error
		committer, err = resolveReflogCommitter(ctx, "DeleteMergedBranches", opts.Committer, opts.IdentityResolver, opts.Clock)
		if err != nil {
			return DeleteMergedBranchesResult{}, err
		}
	}

	compiledUp, err := compileUpstreamPatterns(
		ctx,
		target,
		"DeleteMergedBranches",
		"UpstreamPatterns",
		"UpstreamRefs",
		"UpstreamMatchers",
		opts.UpstreamPatterns,
		opts.UpstreamRefs,
		opts.UpstreamMatchers,
		opts.GlobCompiler,
	)
	if err != nil {
		return DeleteMergedBranchesResult{}, err
	}

	var optOutMap map[string]bool
	if target.Config() != nil {
		bs, cErr := target.Config().ReadBranchSettings(ctx)
		if cErr != nil {
			return DeleteMergedBranchesResult{}, cErr
		}
		optOutMap = bs.DeleteMergedOptOut
	}

	checkedOutSet := make(map[string]bool)
	atts, aErr := target.effectiveWorktreeAttachments(ctx)
	if aErr != nil {
		return DeleteMergedBranchesResult{}, aErr
	}
	for _, att := range atts {
		if !att.Detached && !att.CheckedOutBranch.IsZero() {
			checkedOutSet[att.CheckedOutBranch.String()] = true
		}
	}

	type localBranchInfo struct {
		short      string
		ref        reference.Name
		val        reference.Value
		upRef      reference.Name
		pushesToUp bool
	}
	var allLocal []localBranchInfo
	rawScanner, hasScanner := rawReferenceReader(target.References()).(reference.Scanner)
	if !hasScanner {
		rawScanner, hasScanner = reference.UnwrapAs[reference.Scanner](target.References())
	}
	if !hasScanner {
		return DeleteMergedBranchesResult{}, &object.CapabilityUnavailableError{
			Capability: "reference.Scanner",
			Subject:    "DeleteMergedBranches",
		}
	}
	if err := rawScanner.Each(ctx, "refs/heads/", func(ent reference.Ref) error {
		if !strings.HasPrefix(ent.Name, "refs/heads/") || ent.Value.IsSymbolic() {
			return nil
		}
		short := strings.TrimPrefix(ent.Name, "refs/heads/")
		rn, nErr := reference.NewName(ent.Name)
		if nErr != nil {
			return nil
		}
		upRef, pushes, uErr := lookupUpstreamRefForBranch(ctx, target, short)
		if uErr != nil {
			return uErr
		}
		allLocal = append(allLocal, localBranchInfo{
			short:      short,
			ref:        rn,
			val:        ent.Value,
			upRef:      upRef,
			pushesToUp: pushes,
		})
		return nil
	}); err != nil {
		return DeleteMergedBranchesResult{}, err
	}

	out := DeleteMergedBranchesResult{DryRun: opts.DryRun}
	candidateMap := make(map[string]localBranchInfo)
	var candidateOrder []string

	for _, b := range allLocal {
		if !matchesBranchFilter(b.short, branchMatchers) {
			continue
		}
		if checkedOutSet[b.ref.String()] {
			continue
		}
		if b.upRef.IsZero() || !matchesAnyUpstreamPattern(b.upRef, compiledUp) {
			continue
		}
		if b.pushesToUp {
			continue
		}
		upCommit, hasUp, uErr := resolveRefCommitOptional(ctx, target, b.upRef)
		if uErr != nil {
			return out, uErr
		}
		if !hasUp {
			continue
		}
		bCommit, pErr := peelIDToCommit(ctx, target.Objects(), b.val.TargetID())
		if pErr != nil {
			continue
		}
		anc, aErr := revision.IsAncestor(ctx, bCommit, upCommit)
		if aErr != nil {
			return out, aErr
		}
		if !anc.IsAncestor {
			continue
		}
		if optOutMap[b.short] {
			out.SkippedOptOut = append(out.SkippedOptOut, b.short)
			emitNotice(
				ctx,
				opts.Events,
				&out.Notices,
				"DeleteMergedBranches",
				"select",
				b.ref.String(),
				fmt.Sprintf("skipping branch %q due to branch.%s.deleteMerged=false", b.short, b.short),
			)
			continue
		}
		candidateMap[b.short] = b
		candidateOrder = append(candidateOrder, b.short)
	}

	// Single-pass stacked-base protection: protect each candidate branch directly
	// used as the local `refs/heads/<base>` upstream of a branch outside the
	// initial candidate set; if a protected branch's own local upstream remains in
	// the candidate set and is deleted, its `remote` and `merge` settings are
	// cleared afterward.
	protectedSet := make(map[string]bool)
	for _, other := range allLocal {
		if _, inCand := candidateMap[other.short]; inCand {
			continue
		}
		upShort, ok := strings.CutPrefix(other.upRef.String(), "refs/heads/")
		if !ok {
			continue
		}
		if _, candBase := candidateMap[upShort]; candBase {
			protectedSet[upShort] = true
		}
	}

	var finalCandidates []localBranchInfo
	for _, short := range candidateOrder {
		if protectedSet[short] {
			out.ProtectedBases = append(out.ProtectedBases, short)
			emitNotice(
				ctx,
				opts.Events,
				&out.Notices,
				"DeleteMergedBranches",
				"protect-stacked",
				"refs/heads/"+short,
				fmt.Sprintf("retaining branch %q because unmerged or excluded branches use it as upstream", short),
			)
			continue
		}
		if b, ok := candidateMap[short]; ok {
			out.Selected = append(out.Selected, b.short)
			finalCandidates = append(finalCandidates, b)
		}
	}

	if opts.DryRun || len(finalCandidates) == 0 {
		return out, nil
	}

	deletedRefSet := make(map[string]bool, len(finalCandidates))
	for _, b := range finalCandidates {
		exp := reference.ExpectValue(b.val)
		dRes, dErr := deleteBranchInternal(ctx, target, refStore, b.ref, DeleteBranchOptions{
			Name:          b.short,
			LockWaitBound: opts.LockWaitBound,
			Events:        opts.Events,
		}, committer, &exp, false)
		if dErr != nil {
			return out, &PhaseFailureError{
				Operation: "DeleteMergedBranches",
				Phase:     "delete-branch:" + b.short,
				Steps:     slices.Clone(out.Steps),
				Notices:   slices.Clone(out.Notices),
				Cause:     dErr,
			}
		}
		out.Deleted = append(out.Deleted, dRes)
		out.Notices = append(out.Notices, dRes.Notices...)
		out.Steps = append(out.Steps, dRes.Steps...)
		deletedRefSet[b.ref.String()] = true
	}

	// Clear `remote` and `merge` configuration of protected bases whose own local
	// upstream was deleted.
	if cfgStore != nil && len(out.ProtectedBases) > 0 {
		byShort := make(map[string]localBranchInfo, len(allLocal))
		for _, b := range allLocal {
			byShort[b.short] = b
		}
		for _, protShort := range out.ProtectedBases {
			info, ok := byShort[protShort]
			if !ok || !deletedRefSet[info.upRef.String()] {
				continue
			}
			existed, uErr := cfgStore.UnsetBranchUpstream(ctx, protShort, opts.LockWaitBound)
			if uErr != nil {
				return out, &PhaseFailureError{
					Operation: "DeleteMergedBranches",
					Phase:     "clear-protected-upstream:" + protShort,
					Steps:     slices.Clone(out.Steps),
					Notices:   slices.Clone(out.Notices),
					Cause:     uErr,
				}
			}
			if existed {
				out.ClearedUpstream = append(out.ClearedUpstream, protShort)
				recordCompletedStep(ctx, opts.Events, &out.Steps, "DeleteMergedBranches", "clear-protected-upstream", protShort)
			}
		}
	}

	return out, nil
}
