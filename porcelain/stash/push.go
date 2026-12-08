package stash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcdiff "github.com/greatliontech/git-go/porcelain/diff"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/worktree"
)

func effectiveStashNestedResolver(r worktree.NestedRepoResolver) worktree.NestedRepoResolver {
	if fn, ok := r.(worktree.NestedRepoResolverFunc); ok && fn == nil {
		return worktree.DotGitNestedRepoResolver()
	}
	if r == nil {
		return worktree.DotGitNestedRepoResolver()
	}
	return r
}

func selectorForAddItems(items []worktree.AddItem) diff.Selector {
	cloned := slices.Clone(items)
	return diff.SelectorFunc(func(ctx context.Context, in diff.SelectInput) (diff.Selection, error) {
		anySelect := false
		anyDescend := false
		for _, it := range cloned {
			if it.Matcher != nil {
				s, err := diff.ApplySelector(ctx, it.Matcher, in)
				if err != nil {
					return diff.Selection{}, err
				}
				if s.Select {
					anySelect = true
				}
				if s.Descendants.PermitsTraversal() {
					anyDescend = true
				}
				continue
			}
			p := strings.TrimSuffix(strings.TrimPrefix(it.Path, "./"), "/")
			if p == "" || p == "." {
				anySelect = true
				anyDescend = true
				continue
			}
			if in.Path == p || strings.HasPrefix(in.Path, p+"/") {
				anySelect = true
				if in.Kind == diff.SubjectDirectory {
					anyDescend = true
				}
				continue
			}
			if in.Kind == diff.SubjectDirectory && (in.Path == "" || strings.HasPrefix(p, in.Path+"/")) {
				anyDescend = true
			}
		}
		desc := diff.DescendantsExclude
		if in.Kind == diff.SubjectDirectory && anyDescend {
			desc = diff.DescendantsInclude
		}
		return diff.Selection{
			Select:      anySelect,
			Descendants: desc,
		}, nil
	})
}

func compileStashAddItems(
	ctx context.Context,
	op string,
	prefix string,
	rawSpecs []string,
	explicitItems []worktree.AddItem,
	explicitSel diff.Selector,
	glob pattern.GlobCompiler,
	attrs attr.Reader,
) ([]worktree.AddItem, diff.Selector, error) {
	if fn, ok := glob.(pattern.GlobCompilerFunc); ok && fn == nil {
		return nil, nil, &InvalidOptionsError{
			Operation: op,
			Option:    "GlobCompiler",
			Reason:    "nil GlobCompilerFunc",
		}
	}
	if fn, ok := explicitSel.(diff.SelectorFunc); ok && fn == nil {
		return nil, nil, &InvalidOptionsError{
			Operation: op,
			Option:    "Selector",
			Reason:    "nil SelectorFunc",
		}
	}
	selModes := 0
	if len(rawSpecs) > 0 {
		selModes++
	}
	if len(explicitItems) > 0 {
		selModes++
	}
	if explicitSel != nil {
		selModes++
	}
	if selModes > 1 {
		return nil, nil, &InvalidOptionsError{
			Operation: op,
			Option:    "Selector",
			Reason:    "at most one of Pathspecs, Items, or Selector may be set",
		}
	}
	if explicitSel != nil {
		return []worktree.AddItem{{
			Original: "<selector>",
			Pattern:  true,
			Matcher:  explicitSel,
		}}, explicitSel, nil
	}
	if len(explicitItems) > 0 {
		return slices.Clone(explicitItems), selectorForAddItems(explicitItems), nil
	}
	if len(rawSpecs) == 0 {
		return nil, nil, nil
	}
	compileCtx := context.WithoutCancel(ctx)
	fullSpec, err := pathspec.ParseWithCompiler(compileCtx, prefix, pathspec.ScopeWholeTree, glob, rawSpecs...)
	if err != nil {
		return nil, nil, &InvalidOptionsError{
			Operation: op,
			Option:    "Pathspecs",
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	var fullSel diff.Selector
	if fullSpec.HasAttrPredicates() && attrs != nil {
		fullSel = fullSpec.SelectorWithAttrs(attrs)
	} else {
		fullSel = fullSpec.Selector()
	}

	items := make([]worktree.AddItem, len(rawSpecs))
	for i, raw := range rawSpecs {
		singleSpec, sErr := pathspec.ParseWithCompiler(compileCtx, prefix, pathspec.ScopeWholeTree, glob, raw)
		if sErr != nil {
			return nil, nil, &InvalidOptionsError{
				Operation: op,
				Option:    "Pathspecs",
				Value:     raw,
				Reason:    sErr.Error(),
				Cause:     sErr,
			}
		}
		var mSel diff.Selector
		if singleSpec.HasAttrPredicates() && attrs != nil {
			mSel = singleSpec.SelectorWithAttrs(attrs)
		} else {
			mSel = singleSpec.Selector()
		}
		isPat := singleSpec.HasWildcard() || singleSpec.HasExclude() || singleSpec.HasAttrPredicates()
		cleanLit := strings.TrimSuffix(strings.TrimPrefix(raw, "./"), "/")
		items[i] = worktree.AddItem{
			Path:     cleanLit,
			Original: raw,
			Pattern:  isPat,
			Matcher:  mSel,
		}
	}
	return items, fullSel, nil
}

// CreateOptions configures [Create].
type CreateOptions struct {
	Message            string
	Author             *merge.Actor
	Committer          *merge.Actor
	IdentityResolver   merge.IdentityResolver
	Clock              object.Clock
	Encoding           string
	RepairUTF8         bool
	AbbrevLen          int
	Abbreviator        object.IDAbbreviator
	Filter             worktree.Filter
	Ignore             worktree.Ignore
	PathValidator      index.EntryValidator
	NestedRepoResolver worktree.NestedRepoResolver
	LockWaitBound      time.Duration
	Events             EventSink
}

// DefaultCreateOptions returns default [CreateOptions].
func DefaultCreateOptions() CreateOptions {
	return CreateOptions{}
}

// CreateResult reports the outcome of [Create].
type CreateResult struct {
	NoChanges     bool
	StashCommitID object.ID
	Capture       worktree.CaptureStashResult
	Notices       []string
	Steps         []StepRecord
}

// Create captures tracked changes into a persisted 2-parent (`H, I`) stash
// commit `W` without cleaning files, moving `HEAD`, or writing `refs/stash`.
func Create(ctx context.Context, target Target, opts CreateOptions) (CreateResult, error) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in Create is misuse")
	}
	wt, err := target.requireWorktree("Create")
	if err != nil {
		return CreateResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return CreateResult{}, &InvalidOptionsError{
			Operation: "Create",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if err := validateStashIdentityHooks("Create", opts.IdentityResolver, opts.Clock); err != nil {
		return CreateResult{}, err
	}
	if opts.Author != nil && opts.Author.When != nil && opts.Author.When.Seconds < 1 {
		return CreateResult{}, &InvalidOptionsError{
			Operation: "Create",
			Option:    "Author.When",
			Reason:    "timestamp seconds must be >= 1",
		}
	}
	if opts.Committer != nil && opts.Committer.When != nil && opts.Committer.When.Seconds < 1 {
		return CreateResult{}, &InvalidOptionsError{
			Operation: "Create",
			Option:    "Committer.When",
			Reason:    "timestamp seconds must be >= 1",
		}
	}
	if opts.AbbrevLen < 0 {
		return CreateResult{}, &InvalidOptionsError{
			Operation: "Create",
			Option:    "AbbrevLen",
			Reason:    "AbbrevLen must be non-negative",
		}
	}
	if err := ctx.Err(); err != nil {
		return CreateResult{}, err
	}

	author := opts.Author
	if author == nil && opts.IdentityResolver == nil {
		author = resolveFallbackStashActor(nil, opts.Clock)
	}
	committer := opts.Committer
	if committer == nil && opts.IdentityResolver == nil {
		committer = resolveFallbackStashActor(author, opts.Clock)
	}

	nestedResolver := effectiveStashNestedResolver(opts.NestedRepoResolver)
	capRes, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		Message:            opts.Message,
		Author:             author,
		Committer:          committer,
		IdentityResolver:   opts.IdentityResolver,
		Clock:              opts.Clock,
		Encoding:           opts.Encoding,
		RepairUTF8:         opts.RepairUTF8,
		AbbrevLen:          opts.AbbrevLen,
		Abbreviator:        opts.Abbreviator,
		Filter:             opts.Filter,
		Ignore:             opts.Ignore,
		PathValidator:      opts.PathValidator,
		NestedRepoResolver: nestedResolver,
		LockWaitBound:      opts.LockWaitBound,
	})
	if err != nil {
		return CreateResult{}, translateWorktreeStashErr("Create", err)
	}
	if capRes.NoChanges {
		return CreateResult{NoChanges: true, Capture: capRes}, nil
	}

	out := CreateResult{
		StashCommitID: capRes.StashCommit.ID(),
		Capture:       capRes,
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "Create", "capture-stash", out.StashCommitID.String())
	return out, nil
}

// StoreOptions configures [Store].
type StoreOptions struct {
	StashID            object.ID
	UnpublishedObjects []object.Object
	Message            string
	Committer          *merge.Actor
	IdentityResolver   merge.IdentityResolver
	Clock              object.Clock
	LockWaitBound      time.Duration
	Events             EventSink
}

// DefaultStoreOptions returns default [StoreOptions].
func DefaultStoreOptions() StoreOptions {
	return StoreOptions{}
}

// StoreResult reports the outcome of [Store].
type StoreResult struct {
	StashCommitID object.ID
	Unchanged     bool
	Stored        bool
	PublishedIDs  []object.ID
	Message       string
	Notices       []string
	Steps         []StepRecord
}

// Store validates that the target commit provides `W`'s tree, `H`'s
// commit/tree, and `I`'s tree, publishes any owned `UnpublishedObjects` before
// reference use, and sets `refs/stash` with a required history entry (`Created
// via "git stash store".` when `Message` is empty).
func Store(ctx context.Context, target Target, opts StoreOptions) (StoreResult, error) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in Store is misuse")
	}
	if err := target.requireStores("Store"); err != nil {
		return StoreResult{}, err
	}
	if err := target.requireReflogBatchUpdater("Store"); err != nil {
		return StoreResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return StoreResult{}, &InvalidOptionsError{
			Operation: "Store",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	stashID := opts.StashID
	if !stashID.IsSet() || stashID.IsNull() {
		return StoreResult{}, &InvalidOptionsError{
			Operation: "Store",
			Option:    "StashID",
			Reason:    "non-null StashID is required",
		}
	}
	if stashID.Format() != target.format {
		return StoreResult{}, &object.FormatMismatchError{
			Expected: target.format,
			Actual:   stashID.Format(),
		}
	}
	var toPersist []object.Object
	for _, o := range opts.UnpublishedObjects {
		if o != nil {
			if o.Format() != target.format {
				return StoreResult{}, &object.FormatMismatchError{
					Expected: target.format,
					Actual:   o.Format(),
				}
			}
			toPersist = append(toPersist, o)
		}
	}
	if err := validateStashIdentityHooks("Store", opts.IdentityResolver, opts.Clock); err != nil {
		return StoreResult{}, err
	}
	if opts.Committer != nil && opts.Committer.When != nil && opts.Committer.When.Seconds < 1 {
		return StoreResult{}, &InvalidOptionsError{
			Operation: "Store",
			Option:    "Committer.When",
			Reason:    "timestamp seconds must be >= 1",
		}
	}
	if err := ctx.Err(); err != nil {
		return StoreResult{}, err
	}
	committer, err := resolveStashReflogIdentity(ctx, "Store", opts.Committer, opts.IdentityResolver, opts.Clock)
	if err != nil {
		return StoreResult{}, err
	}

	var out StoreResult
	out.StashCommitID = stashID

	// Publish any caller-owned unpublished objects BEFORE validating/updating
	// `refs/stash`.
	if len(toPersist) > 0 {
		persister, pErr := target.requirePersister("Store")
		if pErr != nil {
			return out, pErr
		}
		if err := persister.Persist(ctx, toPersist...); err != nil {
			return out, err
		}
		for _, o := range toPersist {
			out.PublishedIDs = append(out.PublishedIDs, o.ID())
		}
		recordCompletedStep(ctx, opts.Events, &out.Steps, "Store", "publish-objects", fmt.Sprintf("%d objects", len(toPersist)))
	}

	// Validate W's tree, H's commit/tree, and I's tree (`strictTopology: false`).
	if _, err := inspectStashCommits(ctx, "Store", target.objs, target.format, stashID, false); err != nil {
		return out, err
	}

	msg := opts.Message
	if msg == "" {
		msg = `Created via "git stash store".`
	}
	out.Message = msg

	changed, _, err := storeStashOnStack(
		ctx,
		target,
		stashID,
		committer,
		msg,
		false,
		opts.LockWaitBound,
		opts.Events,
		"Store",
		&out.Steps,
	)
	if err != nil {
		if len(out.PublishedIDs) > 0 {
			return out, &PhaseFailureError{
				Operation:     "Store",
				Phase:         "store-stash-ref",
				StashCommitID: stashID,
				PublishedIDs:  slices.Clone(out.PublishedIDs),
				Steps:         slices.Clone(out.Steps),
				Cause:         err,
			}
		}
		return out, err
	}
	out.Stored = changed
	out.Unchanged = !changed
	return out, nil
}

// KeepIndexMode controls whether [Push] retains staged index changes after
// capturing the stash.
type KeepIndexMode uint8

const (
	// KeepIndexDefault resets staged index entries in non-patch modes (`false`)
	// and retains the live index in hunk-filtered (`HunkSelector != nil`) mode (`true`).
	KeepIndexDefault KeepIndexMode = iota
	// KeepIndexFalse (`--no-keep-index`) resets staged index entries even in
	// hunk-filtered patch mode.
	KeepIndexFalse
	// KeepIndexTrue (`--keep-index`) retains staged index changes after capture.
	KeepIndexTrue
)

// Valid reports whether m is a defined [KeepIndexMode].
func (m KeepIndexMode) Valid() bool {
	return m <= KeepIndexTrue
}

// String returns the canonical name of m.
func (m KeepIndexMode) String() string {
	switch m {
	case KeepIndexDefault:
		return "default"
	case KeepIndexFalse:
		return "false"
	case KeepIndexTrue:
		return "true"
	default:
		return fmt.Sprintf("KeepIndexMode(%d)", uint8(m))
	}
}

// PushOptions configures [Push].
type PushOptions struct {
	Message            string
	StagedOnly         bool
	UntrackedMode      worktree.StashUntrackedMode
	KeepIndex          KeepIndexMode
	HunkSelector       patch.HunkSelector
	CommandPrefix      string
	Pathspecs          []string
	Items              []worktree.AddItem
	Selector           diff.Selector
	GlobCompiler       pattern.GlobCompiler
	Attrs              attr.Reader
	Author             *merge.Actor
	Committer          *merge.Actor
	IdentityResolver   merge.IdentityResolver
	Clock              object.Clock
	Encoding           string
	RepairUTF8         bool
	AbbrevLen          int
	Abbreviator        object.IDAbbreviator
	Sparse             worktree.SparseMatcher
	Filter             worktree.Filter
	Ignore             worktree.Ignore
	ReadOnly           worktree.ReadOnlyRule
	PathValidator      index.EntryValidator
	NestedRepoResolver worktree.NestedRepoResolver
	LockWaitBound      time.Duration
	Events             EventSink
}

// DefaultPushOptions returns default [PushOptions].
func DefaultPushOptions() PushOptions {
	return PushOptions{}
}

// PushResult reports the structured outcome of [Push].
type PushResult struct {
	NoChanges          bool
	StashCommitID      object.ID
	DeletedHistoryless bool
	StackStored        bool
	Capture            worktree.CaptureStashResult
	CleanResult        *porcwt.CleanResult
	ResetResult        *porcwt.ResetResult
	RestoreResult      *porcwt.RestoreResult
	CleanedPaths       []string
	Notices            []string
	Steps              []StepRecord
}

func hasNonNilHunkSelector(sel patch.HunkSelector) (bool, error) {
	if sel == nil {
		return false, nil
	}
	if fn, ok := sel.(patch.HunkSelectorFunc); ok && fn == nil {
		return false, &InvalidOptionsError{
			Operation: "Push",
			Option:    "HunkSelector",
			Reason:    "nil HunkSelectorFunc",
		}
	}
	return true, nil
}

// Push captures tracked (and optional untracked/ignored) changes into `W`,
// stores `W` on `refs/stash` with required history (first deleting any
// historyless `refs/stash`), and executes mode-appropriate worktree/index
// cleanup while retaining the stored stash entry if a post-publication cleanup
// phase fails.
func Push(ctx context.Context, target Target, opts PushOptions) (PushResult, error) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in Push is misuse")
	}
	wt, err := target.requireWorktree("Push")
	if err != nil {
		return PushResult{}, err
	}
	if err := target.requireReflogBatchUpdater("Push"); err != nil {
		return PushResult{}, err
	}
	if !opts.UntrackedMode.Valid() {
		return PushResult{}, &InvalidOptionsError{
			Operation: "Push",
			Option:    "UntrackedMode",
			Value:     fmt.Sprintf("%d", opts.UntrackedMode),
			Reason:    "unknown StashUntrackedMode",
		}
	}
	if !opts.KeepIndex.Valid() {
		return PushResult{}, &InvalidOptionsError{
			Operation: "Push",
			Option:    "KeepIndex",
			Value:     opts.KeepIndex.String(),
			Reason:    "unknown KeepIndexMode",
		}
	}
	if err := validateStashIdentityHooks("Push", opts.IdentityResolver, opts.Clock); err != nil {
		return PushResult{}, err
	}
	if opts.Author != nil && opts.Author.When != nil && opts.Author.When.Seconds < 1 {
		return PushResult{}, &InvalidOptionsError{
			Operation: "Push",
			Option:    "Author.When",
			Reason:    "timestamp seconds must be >= 1",
		}
	}
	if opts.Committer != nil && opts.Committer.When != nil && opts.Committer.When.Seconds < 1 {
		return PushResult{}, &InvalidOptionsError{
			Operation: "Push",
			Option:    "Committer.When",
			Reason:    "timestamp seconds must be >= 1",
		}
	}
	if opts.AbbrevLen < 0 {
		return PushResult{}, &InvalidOptionsError{
			Operation: "Push",
			Option:    "AbbrevLen",
			Reason:    "AbbrevLen must be non-negative",
		}
	}
	isPatchMode, err := hasNonNilHunkSelector(opts.HunkSelector)
	if err != nil {
		return PushResult{}, err
	}
	if isPatchMode && opts.UntrackedMode != worktree.StashUntrackedNone {
		return PushResult{}, &InvalidOptionsError{
			Operation: "Push",
			Option:    "UntrackedMode",
			Reason:    "hunk-filtered stash push cannot be combined with untracked or ignored file inclusion",
		}
	}
	if !isPatchMode && opts.StagedOnly && opts.UntrackedMode != worktree.StashUntrackedNone {
		return PushResult{}, &InvalidOptionsError{
			Operation: "Push",
			Option:    "UntrackedMode",
			Reason:    "staged-only stash push cannot be combined with untracked or ignored file inclusion",
		}
	}
	if opts.LockWaitBound < 0 {
		return PushResult{}, &InvalidOptionsError{
			Operation: "Push",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}

	items, pathSel, err := compileStashAddItems(ctx, "Push", opts.CommandPrefix, opts.Pathspecs, opts.Items, opts.Selector, opts.GlobCompiler, opts.Attrs)
	if err != nil {
		return PushResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return PushResult{}, err
	}

	// hunk-filtered capture defaults KeepIndex ON unless explicitly disabled
	// (`KeepIndexFalse`), and takes precedence over StagedOnly!
	var effKeepIndex bool
	switch opts.KeepIndex {
	case KeepIndexTrue:
		effKeepIndex = true
	case KeepIndexFalse:
		effKeepIndex = false
	case KeepIndexDefault:
		effKeepIndex = isPatchMode
	}
	effStagedOnly := opts.StagedOnly && !isPatchMode

	author := opts.Author
	if author == nil && opts.IdentityResolver == nil {
		author = resolveFallbackStashActor(nil, opts.Clock)
	}
	committerActor := opts.Committer
	if committerActor == nil && opts.IdentityResolver == nil {
		committerActor = resolveFallbackStashActor(author, opts.Clock)
	}
	reflogIdent, err := resolveStashReflogIdentity(ctx, "Push", committerActor, opts.IdentityResolver, opts.Clock)
	if err != nil {
		return PushResult{}, err
	}

	// Phase 1: Capture and persist stash objects.
	nestedResolver := effectiveStashNestedResolver(opts.NestedRepoResolver)
	capRes, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		Message:            opts.Message,
		StagedOnly:         effStagedOnly,
		UntrackedMode:      opts.UntrackedMode,
		Items:              items,
		HunkSelector:       opts.HunkSelector,
		Author:             author,
		Committer:          committerActor,
		IdentityResolver:   opts.IdentityResolver,
		Clock:              opts.Clock,
		Encoding:           opts.Encoding,
		RepairUTF8:         opts.RepairUTF8,
		AbbrevLen:          opts.AbbrevLen,
		Abbreviator:        opts.Abbreviator,
		Filter:             opts.Filter,
		Ignore:             opts.Ignore,
		PathValidator:      opts.PathValidator,
		NestedRepoResolver: nestedResolver,
		LockWaitBound:      opts.LockWaitBound,
	})
	if err != nil {
		return PushResult{}, translateWorktreeStashErr("Push", err)
	}
	if capRes.NoChanges {
		return PushResult{NoChanges: true, Capture: capRes}, nil
	}

	stashID := capRes.StashCommit.ID()
	out := PushResult{
		StashCommitID: stashID,
		Capture:       capRes,
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "Push", "capture-stash", stashID.String())

	// Phase 2: Store W on `refs/stash` with required history (deleting any
	// historyless `refs/stash` first)!
	changed, delHistless, err := storeStashOnStack(
		ctx,
		target,
		stashID,
		reflogIdent,
		string(capRes.Message),
		true,
		opts.LockWaitBound,
		opts.Events,
		"Push",
		&out.Steps,
	)
	out.DeletedHistoryless = delHistless
	out.StackStored = changed
	if err != nil {
		return out, &PhaseFailureError{
			Operation:     "Push",
			Phase:         "store-stash-ref",
			StashCommitID: stashID,
			PublishedIDs:  slices.Clone(capRes.PersistedIDs),
			StackStored:   false,
			Steps:         slices.Clone(out.Steps),
			Cause:         err,
		}
	}

	wtTarget, err := target.worktreePorcelainTarget()
	if err != nil {
		return out, err
	}

	wrapCleanupErr := func(phase string, cErr error) error {
		return &PhaseFailureError{
			Operation:     "Push",
			Phase:         phase,
			StashCommitID: stashID,
			PublishedIDs:  slices.Clone(capRes.PersistedIDs),
			StackStored:   out.StackStored,
			AppliedPaths:  slices.Clone(out.CleanedPaths),
			Steps:         slices.Clone(out.Steps),
			Notices:       slices.Clone(out.Notices),
			Cause:         cErr,
		}
	}

	isPathLimited := len(items) > 0
	iTreeEntries, _ := capRes.IndexTree.Entries(ctx)
	iNonEmpty := len(iTreeEntries) > 0

	// Phase 3: Post-store worktree & index cleanup.
	switch {
	case isPatchMode:
		// reverse-apply the selected H->W hunks (`H` vs `W`) to worktree files,
		// retaining unselected file edits; retain live index when `effKeepIndex` is
		// true, otherwise reset index entries under pathspec (or all entries) to `H`
		// followed by explicit index metadata refresh!
		diffTgt, dErr := porcdiff.ForStores(target.objs, target.refs, target.format)
		if dErr != nil {
			return out, wrapCleanupErr("patch-cleanup-diff", dErr)
		}
		dOpts := porcdiff.DefaultOptions()
		dOpts.Mode = porcdiff.ModeTreeToTree
		hTree, hErr := capRes.HeadCommit.Tree(ctx)
		if hErr != nil {
			return out, wrapCleanupErr("patch-cleanup-head-tree", hErr)
		}
		dOpts.Old = porcdiff.TreeEndpoint(object.BindReader(hTree, target.objs).(object.Tree))
		dOpts.New = porcdiff.TreeEndpoint(capRes.WorktreeTree)
		dOpts.IncludeStat = false
		dOpts.IncludeDirstat = false
		dOpts.CheckWhitespace = false
		dOpts.IncludePatch = true
		dOpts.PatchRender.FullIndex = true
		dOpts.PatchRender.BinaryPayload = true
		dOpts.Events = diffEventSinkAdapter("Push", opts.Events)
		dRes, dErr := porcdiff.Diff(ctx, diffTgt, dOpts)
		if dErr != nil {
			return out, wrapCleanupErr("patch-cleanup-diff", dErr)
		}
		out.Notices = append(out.Notices, dRes.Notices...)
		if dRes.Patch != nil && len(dRes.Patch.Files) > 0 {
			apOpts := worktree.DefaultApplyPatchOptions()
			apOpts.Patch = *dRes.Patch
			apOpts.Apply.TargetProfile = patch.TargetFiles
			apOpts.Apply.Reverse = true
			apOpts.Filter = opts.Filter
			apOpts.ReadOnly = opts.ReadOnly
			apOpts.PathValidator = opts.PathValidator
			apOpts.LockWaitBound = opts.LockWaitBound
			apRes, aErr := wt.ApplyPatch(ctx, apOpts)
			if aErr != nil {
				return out, wrapCleanupErr("patch-cleanup-files", aErr)
			}
			out.CleanedPaths = append(out.CleanedPaths, apRes.FileInstall.WrittenPaths...)
			out.CleanedPaths = append(out.CleanedPaths, apRes.FileInstall.RemovedPaths...)
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Push", "patch-cleanup-files", fmt.Sprintf("%d paths", len(out.CleanedPaths)))
		}
		if !effKeepIndex {
			hTree, hErr := capRes.HeadCommit.Tree(ctx)
			if hErr != nil {
				return out, wrapCleanupErr("patch-cleanup-reset-index", hErr)
			}
			rstSel := pathSel
			if rstSel == nil {
				rstSel = diff.SelectorFunc(func(_ context.Context, _ diff.SelectInput) (diff.Selection, error) {
					return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
				})
			}
			if _, rErr := wt.ResetPaths(ctx, object.BindReader(hTree, target.objs).(object.Tree), rstSel, opts.LockWaitBound); rErr != nil {
				return out, wrapCleanupErr("patch-cleanup-reset-index", rErr)
			}
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Push", "patch-cleanup-reset-index", target.HeadRef().String())
			if _, rfErr := wt.RefreshIndex(ctx, worktree.DefaultRefreshOptions()); rfErr != nil {
				return out, wrapCleanupErr("patch-cleanup-refresh-index", rfErr)
			}
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Push", "patch-cleanup-refresh-index", "index")
		}

	case effStagedOnly:
		// reverse-apply H->I patch to worktree files (`TargetFiles`, retaining
		// unrelated unstaged edits), then reset selected index entries to H unless
		// `effKeepIndex` is true!
		hTree, hErr := capRes.HeadCommit.Tree(ctx)
		if hErr != nil {
			return out, wrapCleanupErr("staged-cleanup-head-tree", hErr)
		}
		boundHTree := object.BindReader(hTree, target.objs).(object.Tree)
		diffTgt, dErr := porcdiff.ForStores(target.objs, target.refs, target.format)
		if dErr != nil {
			return out, wrapCleanupErr("staged-cleanup-diff", dErr)
		}
		dOpts := porcdiff.DefaultOptions()
		dOpts.Mode = porcdiff.ModeTreeToTree
		dOpts.Old = porcdiff.TreeEndpoint(boundHTree)
		dOpts.New = porcdiff.TreeEndpoint(capRes.IndexTree)
		dOpts.Selector = pathSel
		dOpts.IncludeStat = false
		dOpts.IncludeDirstat = false
		dOpts.CheckWhitespace = false
		dOpts.IncludePatch = true
		dOpts.PatchRender.FullIndex = true
		dOpts.PatchRender.BinaryPayload = true
		dOpts.Events = diffEventSinkAdapter("Push", opts.Events)
		dRes, dErr := porcdiff.Diff(ctx, diffTgt, dOpts)
		if dErr != nil {
			return out, wrapCleanupErr("staged-cleanup-diff", dErr)
		}
		out.Notices = append(out.Notices, dRes.Notices...)
		if dRes.Patch != nil && len(dRes.Patch.Files) > 0 {
			apOpts := worktree.DefaultApplyPatchOptions()
			apOpts.Patch = *dRes.Patch
			apOpts.Apply.TargetProfile = patch.TargetFiles
			apOpts.Apply.Reverse = true
			apOpts.Filter = opts.Filter
			apOpts.ReadOnly = opts.ReadOnly
			apOpts.PathValidator = opts.PathValidator
			apOpts.LockWaitBound = opts.LockWaitBound
			apRes, aErr := wt.ApplyPatch(ctx, apOpts)
			if aErr != nil {
				return out, wrapCleanupErr("staged-cleanup-files", aErr)
			}
			out.CleanedPaths = append(out.CleanedPaths, apRes.FileInstall.WrittenPaths...)
			out.CleanedPaths = append(out.CleanedPaths, apRes.FileInstall.RemovedPaths...)
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Push", "staged-cleanup-files", fmt.Sprintf("%d paths", len(out.CleanedPaths)))
		}
		if !effKeepIndex {
			rstSel := pathSel
			if rstSel == nil {
				rstSel = diff.SelectorFunc(func(_ context.Context, _ diff.SelectInput) (diff.Selection, error) {
					return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
				})
			}
			if _, rErr := wt.ResetPaths(ctx, boundHTree, rstSel, opts.LockWaitBound); rErr != nil {
				return out, wrapCleanupErr("staged-cleanup-reset-index", rErr)
			}
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Push", "staged-cleanup-reset-index", target.HeadRef().String())
		}

	case isPathLimited:
		// clean untracked under pathspec if requested, stage selected paths (`wt.Add`),
		// compute binary patch `H -> staged(selected)` and reverse-apply to BOTH index
		// and files (`TargetIndexAndFiles`), then restore no-overlay from `I` when
		// `effKeepIndex && iNonEmpty`!
		if opts.UntrackedMode != worktree.StashUntrackedNone {
			clOpts := porcwt.CleanOptions{
				Force:              true,
				Directories:        true,
				IncludeIgnored:     opts.UntrackedMode == worktree.StashUntrackedAll,
				Ignore:             opts.Ignore,
				NestedRepoResolver: nestedResolver,
				Selector:           pathSel,
				GlobCompiler:       opts.GlobCompiler,
				Attrs:              opts.Attrs,
				Events:             wtEventSinkAdapter("Push", opts.Events),
			}
			clRes, clErr := porcwt.Clean(ctx, wtTarget, clOpts)
			if clErr != nil {
				return out, wrapCleanupErr("path-cleanup-clean", clErr)
			}
			out.CleanResult = &clRes
			out.Notices = append(out.Notices, clRes.Notices...)
			out.CleanedPaths = append(out.CleanedPaths, clRes.RemovedPaths...)
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Push", "path-cleanup-clean", fmt.Sprintf("%d paths", len(clRes.RemovedPaths)))
		}

		// Stage selected tracked paths into index so index == files on selected paths.
		// When untracked inclusion is enabled, an item may legitimately match only
		// untracked files (already cleaned above) and zero tracked entries.
		for _, it := range items {
			if _, aErr := wt.Add(ctx, worktree.AddOptions{
				Items:             []worktree.AddItem{it},
				UpdateTrackedOnly: true,
				Filter:            opts.Filter,
				Ignore:            opts.Ignore,
				PathValidator:     opts.PathValidator,
				LockWaitBound:     opts.LockWaitBound,
			}); aErr != nil {
				if opts.UntrackedMode != worktree.StashUntrackedNone && errors.Is(aErr, worktree.ErrNothingMatched) {
					continue
				}
				return out, wrapCleanupErr("path-cleanup-add", aErr)
			}
		}

		hTree, hErr := capRes.HeadCommit.Tree(ctx)
		if hErr != nil {
			return out, wrapCleanupErr("path-cleanup-head-tree", hErr)
		}
		boundHTree := object.BindReader(hTree, target.objs).(object.Tree)

		diffTgt, dErr := porcdiff.ForWorktree(wt)
		if dErr != nil {
			return out, wrapCleanupErr("path-cleanup-diff", dErr)
		}
		dOpts := porcdiff.DefaultOptions()
		dOpts.Mode = porcdiff.ModeTreeToIndex
		dOpts.Old = porcdiff.TreeEndpoint(boundHTree)
		dOpts.Selector = pathSel
		dOpts.IncludeStat = false
		dOpts.IncludeDirstat = false
		dOpts.CheckWhitespace = false
		dOpts.IncludePatch = true
		dOpts.PatchRender.FullIndex = true
		dOpts.PatchRender.BinaryPayload = true
		dOpts.Events = diffEventSinkAdapter("Push", opts.Events)
		dRes, dErr := porcdiff.Diff(ctx, diffTgt, dOpts)
		if dErr != nil {
			return out, wrapCleanupErr("path-cleanup-diff", dErr)
		}
		out.Notices = append(out.Notices, dRes.Notices...)
		if dRes.Patch != nil && len(dRes.Patch.Files) > 0 {
			apOpts := worktree.DefaultApplyPatchOptions()
			apOpts.Patch = *dRes.Patch
			apOpts.Apply.TargetProfile = patch.TargetIndexAndFiles
			apOpts.Apply.Reverse = true
			apOpts.Filter = opts.Filter
			apOpts.ReadOnly = opts.ReadOnly
			apOpts.PathValidator = opts.PathValidator
			apOpts.LockWaitBound = opts.LockWaitBound
			apRes, aErr := wt.ApplyPatch(ctx, apOpts)
			if aErr != nil {
				return out, wrapCleanupErr("path-cleanup-reverse-apply", aErr)
			}
			out.CleanedPaths = append(out.CleanedPaths, apRes.FileInstall.WrittenPaths...)
			out.CleanedPaths = append(out.CleanedPaths, apRes.FileInstall.RemovedPaths...)
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Push", "path-cleanup-reverse-apply", fmt.Sprintf("%d paths", len(out.CleanedPaths)))
		}

		if effKeepIndex && iNonEmpty {
			rOpts := porcwt.RestoreOptions{
				SourceTree:    capRes.IndexTree,
				Staged:        true,
				Worktree:      true,
				Overlay:       false,
				Selector:      pathSel,
				GlobCompiler:  opts.GlobCompiler,
				Attrs:         opts.Attrs,
				Sparse:        opts.Sparse,
				Filter:        opts.Filter,
				ReadOnly:      opts.ReadOnly,
				PathValidator: opts.PathValidator,
				LockWaitBound: opts.LockWaitBound,
				Events:        wtEventSinkAdapter("Push", opts.Events),
			}
			rRes, rErr := porcwt.Restore(ctx, wtTarget, rOpts)
			if rErr != nil {
				var preErr *porcwt.PreconditionFailedError
				if opts.UntrackedMode != worktree.StashUntrackedNone &&
					errors.As(rErr, &preErr) && preErr != nil && preErr.Check == "pathspec-matched" {
					// Selection matched only untracked paths absent from IndexTree; nothing tracked to restore.
				} else {
					return out, wrapCleanupErr("path-cleanup-keep-index", rErr)
				}
			} else {
				out.RestoreResult = &rRes
				out.Notices = append(out.Notices, rRes.Notices...)
				recordCompletedStep(ctx, opts.Events, &out.Steps, "Push", "path-cleanup-keep-index", fmt.Sprintf("%d paths", len(rRes.SelectedPaths)))
			}
		}

	default:
		// ordinary whole-tree push! 1. Clean with single-level force + directories when
		// untracked inclusion selected.
		if opts.UntrackedMode != worktree.StashUntrackedNone {
			clRes, clErr := porcwt.Clean(ctx, wtTarget, porcwt.CleanOptions{
				Force:              true,
				Directories:        true,
				IncludeIgnored:     opts.UntrackedMode == worktree.StashUntrackedAll,
				Ignore:             opts.Ignore,
				NestedRepoResolver: nestedResolver,
				Events:             wtEventSinkAdapter("Push", opts.Events),
			})
			if clErr != nil {
				return out, wrapCleanupErr("clean-untracked", clErr)
			}
			out.CleanResult = &clRes
			out.Notices = append(out.Notices, clRes.Notices...)
			out.CleanedPaths = append(out.CleanedPaths, clRes.RemovedPaths...)
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Push", "clean-untracked", fmt.Sprintf("%d paths", len(clRes.RemovedPaths)))
		}

		// 2. Whole hard reset to H (`ORIG_HEAD`, `QuitAll`).
		rstRes, rErr := porcwt.Reset(ctx, wtTarget, porcwt.ResetOptions{
			Mode:                   worktree.ResetHard,
			TargetCommitID:         capRes.HeadCommit.ID(),
			HistoryMessageOverride: "reset: moving to " + target.HeadRef().String(),
			Sparse:                 opts.Sparse,
			Filter:                 opts.Filter,
			ReadOnly:               opts.ReadOnly,
			PathValidator:          opts.PathValidator,
			Committer:              merge.ActorFromIdentity(reflogIdent),
			LockWaitBound:          opts.LockWaitBound,
			Events:                 wtEventSinkAdapter("Push", opts.Events),
		})
		if rErr != nil {
			return out, wrapCleanupErr("reset-hard", rErr)
		}
		out.ResetResult = &rstRes
		out.Notices = append(out.Notices, rstRes.Notices...)
		out.CleanedPaths = append(out.CleanedPaths, rstRes.Checkout.WrittenPaths...)
		out.CleanedPaths = append(out.CleanedPaths, rstRes.Checkout.RemovedPaths...)
		recordCompletedStep(ctx, opts.Events, &out.Steps, "Push", "reset-hard", capRes.HeadCommit.ID().String())

		// 3. When `KeepIndex` is enabled and `I` is nonempty, restore no-overlay
		// from `I` (`Staged: true, Worktree: true, Overlay: false`)!
		if effKeepIndex && iNonEmpty {
			allSel := diff.SelectorFunc(func(_ context.Context, _ diff.SelectInput) (diff.Selection, error) {
				return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
			})
			restRes, restErr := porcwt.Restore(ctx, wtTarget, porcwt.RestoreOptions{
				SourceTree:    capRes.IndexTree,
				Staged:        true,
				Worktree:      true,
				Overlay:       false,
				Selector:      allSel,
				Sparse:        opts.Sparse,
				Filter:        opts.Filter,
				ReadOnly:      opts.ReadOnly,
				PathValidator: opts.PathValidator,
				LockWaitBound: opts.LockWaitBound,
				Events:        wtEventSinkAdapter("Push", opts.Events),
			})
			if restErr != nil {
				return out, wrapCleanupErr("restore-keep-index", restErr)
			}
			out.RestoreResult = &restRes
			out.Notices = append(out.Notices, restRes.Notices...)
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Push", "restore-keep-index", fmt.Sprintf("%d paths", len(restRes.SelectedPaths)))
		}
	}

	return out, nil
}
