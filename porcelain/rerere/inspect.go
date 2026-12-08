package rerere

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge/statefiles"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/worktree"
)

// InspectOptions configures pure read-only [Status] and [Remaining] using plain
// scalar fields.
type InspectOptions struct {
	Enabled       bool
	Format        object.Format
	PathValidator index.EntryValidator
}

// DefaultInspectOptions returns standard [InspectOptions] (`Enabled: true`).
func DefaultInspectOptions(format object.Format) InspectOptions {
	return InspectOptions{
		Enabled: true,
		Format:  format,
	}
}

// StatusResult holds structured tracked-conflict records from [Status] /
// [StatusWorktree] in bytewise path order.
type StatusResult struct {
	Disabled bool
	Records  []TrackedConflict
}

// RemainingKind distinguishes tracked rerere conflicts from unmerged index
// conflicts of kinds rerere cannot handle.
type RemainingKind uint8

const (
	// RemainingTracked indicates a conflict present in `MERGE_RR` whose index
	// path is not yet resolved at stage 0.
	RemainingTracked RemainingKind = 0
	// RemainingIneligibleUnmerged indicates an unmerged index path lacking both
	// regular-file stages 2 and 3 (delete/modify, symlink, submodule).
	RemainingIneligibleUnmerged RemainingKind = 1
)

// RemainingEntry describes one unresolved conflict path reported by [Remaining]
// / [RemainingWorktree].
type RemainingEntry struct {
	Path       string
	Kind       RemainingKind
	Identity   ConflictIdentity
	Variant    int
	HasTracked bool
}

// RemainingResult holds deduplicated unresolved conflict records in bytewise
// path order.
type RemainingResult struct {
	Disabled bool
	Entries  []RemainingEntry
}

// Status decodes tracked conflicts from rawMergeRR in bytewise path order
// without rescanning file markers or creating files/locks.
func Status(ctx context.Context, rawMergeRR []byte, opts InspectOptions) (StatusResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in Status is misuse")
	}
	if !opts.Format.Valid() {
		return StatusResult{}, &InvalidOptionsError{
			Operation: "Status",
			Option:    "Format",
			Reason:    "unrecognized object.Format",
		}
	}
	if err := ctx.Err(); err != nil {
		return StatusResult{}, err
	}
	if !opts.Enabled {
		return StatusResult{Disabled: true}, nil
	}
	recs, err := DecodeTracking(opts.Format, rawMergeRR, opts.PathValidator)
	if err != nil {
		return StatusResult{}, err
	}
	return StatusResult{Records: recs}, nil
}

// StatusWorktree inspects tracked conflicts on wt without rescanning workspace
// files or creating caches/locks.
func StatusWorktree(ctx context.Context, wt *worktree.Worktree, opts InspectOptions) (StatusResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in StatusWorktree is misuse")
	}
	if wt == nil {
		return StatusResult{}, &InvalidOptionsError{
			Operation: "StatusWorktree",
			Option:    "Worktree",
			Reason:    "nil *worktree.Worktree",
		}
	}
	if opts.Format == object.FormatUnset {
		opts.Format = wt.Format()
	} else if !opts.Format.Valid() {
		return StatusResult{}, &InvalidOptionsError{
			Operation: "StatusWorktree",
			Option:    "Format",
			Reason:    "unrecognized object.Format",
		}
	} else if opts.Format != wt.Format() {
		return StatusResult{}, &object.FormatMismatchError{Expected: wt.Format(), Actual: opts.Format}
	}
	if opts.PathValidator == nil {
		opts.PathValidator = wt.PathValidator()
	}
	if err := ctx.Err(); err != nil {
		return StatusResult{}, err
	}
	if !opts.Enabled {
		return StatusResult{Disabled: true}, nil
	}
	raw, _, err := wt.ReadMergeRR(ctx)
	if err != nil {
		return StatusResult{}, err
	}
	return Status(ctx, raw, opts)
}

// Remaining returns structured unresolved-conflict entries combining tracked
// `MERGE_RR` paths that are not stage-0 resolved in idx with unmerged index
// paths of kinds rerere cannot handle (such as non-regular modes or missing
// sides), deduplicated in bytewise path order without reintroducing cleanly
// replayed regular files whose index stages remain unmerged.
func Remaining(
	ctx context.Context,
	rawMergeRR []byte,
	idx *index.Index,
	opts InspectOptions,
) (RemainingResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in Remaining is misuse")
	}
	if !opts.Format.Valid() {
		return RemainingResult{}, &InvalidOptionsError{
			Operation: "Remaining",
			Option:    "Format",
			Reason:    "unrecognized object.Format",
		}
	}
	if idx != nil && idx.Format() != opts.Format {
		return RemainingResult{}, &object.FormatMismatchError{Expected: opts.Format, Actual: idx.Format()}
	}
	if err := ctx.Err(); err != nil {
		return RemainingResult{}, err
	}
	if !opts.Enabled {
		return RemainingResult{Disabled: true}, nil
	}

	tracked, err := DecodeTracking(opts.Format, rawMergeRR, opts.PathValidator)
	if err != nil {
		return RemainingResult{}, err
	}
	cls := classifyIndexConflicts(idx)

	byPath := make(map[string]RemainingEntry, len(tracked)+len(cls.ineligibleUnmerged))
	for _, tc := range tracked {
		if cls.resolvedStage0[tc.Path] {
			continue
		}
		byPath[tc.Path] = RemainingEntry{
			Path:       tc.Path,
			Kind:       RemainingTracked,
			Identity:   tc.Identity,
			Variant:    tc.Variant,
			HasTracked: true,
		}
	}
	for _, p := range cls.ineligibleUnmerged {
		if _, exists := byPath[p]; exists {
			continue
		}
		byPath[p] = RemainingEntry{
			Path: p,
			Kind: RemainingIneligibleUnmerged,
		}
	}

	keys := make([]string, 0, len(byPath))
	for k := range byPath {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	entries := make([]RemainingEntry, 0, len(keys))
	for _, k := range keys {
		entries = append(entries, byPath[k])
	}
	return RemainingResult{Entries: entries}, nil
}

// RemainingWorktree inspects unresolved conflict paths on wt without mutating
// any repository or cache state.
func RemainingWorktree(ctx context.Context, wt *worktree.Worktree, opts InspectOptions) (RemainingResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in RemainingWorktree is misuse")
	}
	if wt == nil {
		return RemainingResult{}, &InvalidOptionsError{
			Operation: "RemainingWorktree",
			Option:    "Worktree",
			Reason:    "nil *worktree.Worktree",
		}
	}
	if opts.Format == object.FormatUnset {
		opts.Format = wt.Format()
	} else if !opts.Format.Valid() {
		return RemainingResult{}, &InvalidOptionsError{
			Operation: "RemainingWorktree",
			Option:    "Format",
			Reason:    "unrecognized object.Format",
		}
	} else if opts.Format != wt.Format() {
		return RemainingResult{}, &object.FormatMismatchError{Expected: wt.Format(), Actual: opts.Format}
	}
	if opts.PathValidator == nil {
		opts.PathValidator = wt.PathValidator()
	}
	if err := ctx.Err(); err != nil {
		return RemainingResult{}, err
	}
	if !opts.Enabled {
		return RemainingResult{Disabled: true}, nil
	}
	raw, _, err := wt.ReadMergeRR(ctx)
	if err != nil {
		return RemainingResult{}, err
	}
	idx, err := wt.Index(ctx)
	if err != nil {
		return RemainingResult{}, err
	}
	return Remaining(ctx, raw, idx, opts)
}

// -----------------------------------------------------------------------------
// Diff
// -----------------------------------------------------------------------------

// DiffOptions configures pure read-only [Diff] / [DiffWorktree] using plain
// scalar fields.
type DiffOptions struct {
	Enabled       bool
	Lines         lines.Options
	PathValidator index.EntryValidator
}

// DefaultDiffOptions returns standard [DiffOptions] (`Enabled: true`, 3 lines
// of context with Myers comparison).
func DefaultDiffOptions() DiffOptions {
	lo := lines.DefaultOptions()
	lo.Algorithm = lines.Myers()
	lo.ContextLines = 3
	return DiffOptions{
		Enabled: true,
		Lines:   lo,
	}
}

// DiffEntry holds the structured line comparison, uncolored [patch.FilePatch],
// and rendered unified diff (`--- a/<path>\n+++ b/<path>\n` + hunks) between a
// tracked preimage and its current working file.
type DiffEntry struct {
	Tracked      TrackedConflict
	Preimage     []byte
	WorkingBytes []byte
	Comparison   lines.Result
	FilePatch    patch.FilePatch
	UnifiedBytes []byte
}

// DiffResult holds per-path comparison results in bytewise path order.
type DiffResult struct {
	Disabled bool
	Entries  []DiffEntry
}

// Diff compares each tracked preimage in rawMergeRR against its current file in
// ws using in-process line comparison and uncolored patch construction.
func Diff(
	ctx context.Context,
	store Store,
	ws worktree.Workspace,
	rawMergeRR []byte,
	opts DiffOptions,
) (DiffResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in Diff is misuse")
	}
	if store == nil {
		return DiffResult{}, &InvalidOptionsError{Operation: "Diff", Option: "Store", Reason: "nil rerere.Store"}
	}
	if !store.Format().Valid() {
		return DiffResult{}, &InvalidOptionsError{Operation: "Diff", Option: "Store.Format", Reason: "unrecognized object.Format"}
	}
	if ws == nil {
		return DiffResult{}, &object.CapabilityUnavailableError{
			Capability: "worktree.Workspace",
			Subject:    "rerere.Diff",
		}
	}
	if opts.Enabled {
		if err := lines.ValidateOptions(opts.Lines); err != nil {
			return DiffResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return DiffResult{}, err
	}
	if !opts.Enabled {
		return DiffResult{Disabled: true}, nil
	}

	tracked, err := DecodeTracking(store.Format(), rawMergeRR, opts.PathValidator)
	if err != nil {
		return DiffResult{}, err
	}
	if len(tracked) == 0 {
		return DiffResult{}, nil
	}

	lineOpts := opts.Lines
	if lineOpts.Algorithm == nil {
		lineOpts.Algorithm = lines.Myers()
	}

	entries := make([]DiffEntry, 0, len(tracked))
	for _, tc := range tracked {
		if err := ctx.Err(); err != nil {
			return DiffResult{}, err
		}
		preImg, pErr := store.ReadPreimage(ctx, tc.Identity, tc.Variant)
		if pErr != nil {
			return DiffResult{}, wrapOpFailure("Diff", tc.Path, tc.Identity, tc.Variant, true, pErr, nil, nil)
		}
		workBytes, wErr := ws.ReadFile(ctx, tc.Path)
		if wErr != nil {
			return DiffResult{}, wrapOpFailure("Diff", tc.Path, tc.Identity, tc.Variant, true, wErr, nil, nil)
		}

		cmpRes, cErr := lines.CompareBytes(ctx, preImg.Bytes, workBytes, lineOpts)
		if cErr != nil {
			return DiffResult{}, wrapOpFailure("Diff", tc.Path, tc.Identity, tc.Variant, true, cErr, nil, nil)
		}

		fp, unified, bErr := buildUncoloredRerereFilePatch(ctx, store.Format(), tc.Path, preImg.Bytes, workBytes, lineOpts)
		if bErr != nil {
			return DiffResult{}, wrapOpFailure("Diff", tc.Path, tc.Identity, tc.Variant, true, bErr, nil, nil)
		}

		entries = append(entries, DiffEntry{
			Tracked:      tc,
			Preimage:     bytes.Clone(preImg.Bytes),
			WorkingBytes: bytes.Clone(workBytes),
			Comparison:   cmpRes,
			FilePatch:    fp,
			UnifiedBytes: unified,
		})
	}
	return DiffResult{Entries: entries}, nil
}

func buildUncoloredRerereFilePatch(
	ctx context.Context,
	format object.Format,
	path string,
	preimage, working []byte,
	lineOpts lines.Options,
) (patch.FilePatch, []byte, error) {
	bOld, err := object.NewBlob(ctx, format, object.NewBytesContent(preimage))
	if err != nil {
		return patch.FilePatch{}, nil, err
	}
	bNew, err := object.NewBlob(ctx, format, object.NewBytesContent(working))
	if err != nil {
		return patch.FilePatch{}, nil, err
	}

	td := diff.TreeDifference{
		Path:   path,
		Status: diff.StatusModified,
		Old: diff.Side{
			Present: true,
			Path:    path,
			Mode:    object.ModeRegular,
			ID:      bOld.ID(),
		},
		New: diff.Side{
			Present: true,
			Path:    path,
			Mode:    object.ModeRegular,
			ID:      bNew.ID(),
		},
	}

	bOpts := patch.DefaultBuildOptions()
	bOpts.Render.Format = format
	bOpts.Content.ForceText = true
	bOpts.Content.Lines = lineOpts
	bOpts.Source = diff.FuncContentSource{
		SizeFunc: func(ctx context.Context, _ diff.Side) (uint64, error) {
			isNew, _ := diff.SideDirection(ctx)
			if !isNew {
				return uint64(len(preimage)), nil
			}
			return uint64(len(working)), nil
		},
		ReadFunc: func(ctx context.Context, _ diff.Side) ([]byte, error) {
			isNew, _ := diff.SideDirection(ctx)
			if !isNew {
				return preimage, nil
			}
			return working, nil
		},
	}

	built, err := patch.Build(ctx, []diff.TreeDifference{td}, bOpts)
	if err != nil {
		return patch.FilePatch{}, nil, err
	}
	var fp patch.FilePatch
	if len(built.Files) > 0 {
		fp = built.Files[0]
	} else {
		fp = patch.FilePatch{Diff: td}
	}

	// Render native `--- a/<path>\n+++ b/<path>\n` + uncolored unified hunks.
	var sb strings.Builder
	sb.WriteString("--- a/")
	sb.WriteString(path)
	sb.WriteByte('\n')
	sb.WriteString("+++ b/")
	sb.WriteString(path)
	sb.WriteByte('\n')
	if len(fp.Hunks) > 0 {
		rOpts := patch.DefaultRenderOptions()
		formatted, fErr := patch.FormatFilePatch(ctx, fp, rOpts)
		if fErr != nil {
			return patch.FilePatch{}, nil, fErr
		}
		// Copy from the first `@@ ` hunk header onward under canonical `--- a/<path>` / `+++ b/<path>` headers.
		if atIdx := bytes.Index(formatted, []byte("\n@@ ")); atIdx >= 0 {
			sb.Write(formatted[atIdx+1:])
		} else if bytes.HasPrefix(formatted, []byte("@@ ")) {
			sb.Write(formatted)
		}
	}
	return fp, []byte(sb.String()), nil
}

// DiffWorktree compares tracked preimages on wt against wt's working files
// without mutating any repository or cache state.
func DiffWorktree(
	ctx context.Context,
	wt *worktree.Worktree,
	store Store,
	opts DiffOptions,
) (DiffResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in DiffWorktree is misuse")
	}
	if wt == nil {
		return DiffResult{}, &InvalidOptionsError{Operation: "DiffWorktree", Option: "Worktree", Reason: "nil *worktree.Worktree"}
	}
	if store == nil {
		return DiffResult{}, &InvalidOptionsError{Operation: "DiffWorktree", Option: "Store", Reason: "nil rerere.Store"}
	}
	if !store.Format().Valid() {
		return DiffResult{}, &InvalidOptionsError{Operation: "DiffWorktree", Option: "Store.Format", Reason: "unrecognized object.Format"}
	}
	if wt.Format() != store.Format() {
		return DiffResult{}, &object.FormatMismatchError{Expected: wt.Format(), Actual: store.Format()}
	}
	if wt.Workspace() == nil || !wt.Reachable() {
		return DiffResult{}, &object.CapabilityUnavailableError{
			Capability: "worktree.Workspace",
			Subject:    "rerere.DiffWorktree",
		}
	}
	if opts.PathValidator == nil {
		opts.PathValidator = wt.PathValidator()
	}
	if opts.Enabled {
		if err := lines.ValidateOptions(opts.Lines); err != nil {
			return DiffResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return DiffResult{}, err
	}
	if !opts.Enabled {
		return DiffResult{Disabled: true}, nil
	}
	raw, _, err := wt.ReadMergeRR(ctx)
	if err != nil {
		return DiffResult{}, err
	}
	return Diff(ctx, store, wt.Workspace(), raw, opts)
}

// -----------------------------------------------------------------------------
// Clear & Forget
// -----------------------------------------------------------------------------

// ClearOptions configures [Clear] and [ClearWorktree] using plain scalar
// fields.
type ClearOptions struct {
	Enabled       bool
	PathValidator index.EntryValidator
	LockWaitBound time.Duration
}

// DefaultClearOptions returns standard [ClearOptions] (`Enabled: true`).
func DefaultClearOptions() ClearOptions {
	return ClearOptions{Enabled: true}
}

// ClearResult reports cleared conflict entries and completed cache/tracking
// steps.
type ClearResult struct {
	Disabled   bool
	Cleared    []TrackedConflict
	CacheSteps []CacheStep
}

// Clear abandons unresolved recordings named by state's `MERGE_RR` (removing
// their `thisimage`, `postimage`, `preimage`, and empty identity directories
// while retaining complete replayable pairs and unrelated recordings) and
// withdraws `MERGE_RR`.
func Clear(
	ctx context.Context,
	store Store,
	state statefiles.WritableStateTree,
	opts ClearOptions,
) (ClearResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in Clear is misuse")
	}
	if store == nil {
		return ClearResult{}, &InvalidOptionsError{Operation: "Clear", Option: "Store", Reason: "nil rerere.Store"}
	}
	if !store.Format().Valid() {
		return ClearResult{}, &InvalidOptionsError{Operation: "Clear", Option: "Store.Format", Reason: "unrecognized object.Format"}
	}
	if state == nil {
		return ClearResult{}, &object.CapabilityUnavailableError{
			Capability: "statefiles.WritableStateTree",
			Subject:    "rerere.Clear",
		}
	}
	if opts.LockWaitBound < 0 {
		return ClearResult{}, &InvalidOptionsError{Operation: "Clear", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return ClearResult{}, err
	}
	if !opts.Enabled {
		return ClearResult{Disabled: true}, nil
	}

	lock, err := state.AcquireLock(ctx, "MERGE_RR", opts.LockWaitBound)
	if err != nil {
		return ClearResult{}, err
	}
	defer func() { _ = lock.Rollback() }()

	raw, rErr := state.ReadFile(ctx, "MERGE_RR")
	hadRR := rErr == nil
	if rErr != nil && !errors.Is(rErr, statefiles.ErrNoEntry) {
		return ClearResult{}, rErr
	}
	tracked, err := DecodeTracking(store.Format(), raw, opts.PathValidator)
	if err != nil {
		return ClearResult{}, err
	}

	var res ClearResult
	for _, tc := range tracked {
		if err := ctx.Err(); err != nil {
			return res, wrapOpFailure("Clear", tc.Path, tc.Identity, tc.Variant, true, err, res.CacheSteps, nil)
		}
		steps, cErr := store.ClearUnresolvedVariant(ctx, tc.Identity, tc.Variant, opts.LockWaitBound)
		res.CacheSteps = append(res.CacheSteps, steps...)
		if cErr != nil {
			return res, attachCompleted("Clear", tc.Path, tc.Identity, tc.Variant, true, cErr, res.CacheSteps)
		}
		res.Cleared = append(res.Cleared, tc)
	}

	if hadRR || len(tracked) > 0 {
		rmErr := state.RemoveFile(ctx, "MERGE_RR")
		if rmErr != nil && !errors.Is(rmErr, statefiles.ErrNoEntry) {
			return res, wrapOpFailure("Clear", "MERGE_RR", ConflictIdentity{}, 0, false, rmErr, res.CacheSteps, nil)
		}
		if sErr := state.SyncDir(ctx, "."); sErr != nil && !errors.Is(sErr, statefiles.ErrNoEntry) {
			return res, wrapOpFailure("Clear", "MERGE_RR", ConflictIdentity{}, 0, false, sErr, res.CacheSteps, []CacheStep{{Kind: StepRemoveTracking, Path: "MERGE_RR"}})
		}
		res.CacheSteps = append(res.CacheSteps, CacheStep{Kind: StepRemoveTracking, Path: "MERGE_RR"})
	}
	return res, nil
}

// ClearWorktree runs standalone `git rerere clear` on wt under operation
// exclusion and recorded transition semantics.
func ClearWorktree(
	ctx context.Context,
	wt *worktree.Worktree,
	store Store,
	opts ClearOptions,
) (ClearResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in ClearWorktree is misuse")
	}
	if wt == nil {
		return ClearResult{}, &InvalidOptionsError{Operation: "ClearWorktree", Option: "Worktree", Reason: "nil *worktree.Worktree"}
	}
	if store == nil {
		return ClearResult{}, &InvalidOptionsError{Operation: "ClearWorktree", Option: "Store", Reason: "nil rerere.Store"}
	}
	if !store.Format().Valid() {
		return ClearResult{}, &InvalidOptionsError{Operation: "ClearWorktree", Option: "Store.Format", Reason: "unrecognized object.Format"}
	}
	if wt.Format() != store.Format() {
		return ClearResult{}, &object.FormatMismatchError{Expected: wt.Format(), Actual: store.Format()}
	}
	if opts.LockWaitBound < 0 {
		return ClearResult{}, &InvalidOptionsError{Operation: "ClearWorktree", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if opts.PathValidator == nil {
		opts.PathValidator = wt.PathValidator()
	}
	if err := ctx.Err(); err != nil {
		return ClearResult{}, err
	}
	if !opts.Enabled {
		return ClearResult{Disabled: true}, nil
	}

	rec, err := NewRecorder(store, RecorderOptions{
		Enabled:       true,
		PathValidator: opts.PathValidator,
		LockWaitBound: opts.LockWaitBound,
	})
	if err != nil {
		return ClearResult{}, err
	}

	var out ClearResult
	hadTrackingFile := false
	_, err = wt.RunRerere(ctx, worktree.RerereWorktreeOptions{
		LockWaitBound: opts.LockWaitBound,
	}, func(rCtx context.Context, wctx worktree.RerereWorktreeContext) (worktree.ConflictRecordResult, error) {
		if wctx.AcquireMergeRR == nil {
			return worktree.ConflictRecordResult{}, &InvalidOptionsError{
				Operation: "ClearWorktree",
				Option:    "AcquireMergeRR",
				Reason:    "nil AcquireMergeRR callback",
			}
		}
		rrRes, cErr := rec.ClearConflicts(rCtx, worktree.ConflictClearRequest{
			LockWaitBound:  opts.LockWaitBound,
			AcquireMergeRR: wctx.AcquireMergeRR,
		})
		hadTrackingFile = rrRes.HasMergeRR
		out = rec.LastClearResult()
		return rrRes, cErr
	})
	if err != nil {
		return out, err
	}
	if hadTrackingFile || len(out.Cleared) > 0 {
		out.CacheSteps = append(out.CacheSteps, CacheStep{Kind: StepRemoveTracking, Path: "MERGE_RR"})
	}
	return out, nil
}

// ForgetOptions configures [Forget] and [ForgetWorktree] using plain scalar
// fields.
type ForgetOptions struct {
	Enabled       bool
	Selector      diff.Selector
	Pathspec      pathspec.Pathspec
	Attributes    attr.Reader
	MarkerSize    int
	Merge         mergetext.Options
	Clock         object.Clock
	PathValidator index.EntryValidator
	LockWaitBound time.Duration
}

// DefaultForgetOptions returns standard [ForgetOptions] (`Enabled: true`,
// `MarkerSize: 7`, [mergetext.DefaultOptions]).
func DefaultForgetOptions() ForgetOptions {
	return ForgetOptions{
		Enabled:    true,
		MarkerSize: mergetext.DefaultMarkerSize,
		Merge:      mergetext.DefaultOptions(),
	}
}

// ForgetResult reports forgotten resolutions, updated tracking records, and
// completed cache/tracking steps.
type ForgetResult struct {
	Disabled   bool
	Forgotten  []TrackedConflict
	Tracking   []TrackedConflict
	CacheSteps []CacheStep
}

func validateForgetInputs(op string, store Store, opts ForgetOptions) error {
	if store == nil {
		return &InvalidOptionsError{Operation: op, Option: "Store", Reason: "nil rerere.Store"}
	}
	if !store.Format().Valid() {
		return &InvalidOptionsError{Operation: op, Option: "Store.Format", Reason: "unrecognized object.Format"}
	}
	sel := opts.Selector
	if fn, ok := sel.(diff.SelectorFunc); ok && fn == nil {
		sel = nil
	}
	if sel != nil && len(opts.Pathspec.Items()) > 0 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Selector",
			Reason:    "Selector and Pathspec are mutually exclusive",
		}
	}
	if opts.MarkerSize < 0 {
		return &InvalidOptionsError{Operation: op, Option: "MarkerSize", Value: fmt.Sprintf("%d", opts.MarkerSize), Reason: "negative MarkerSize"}
	}
	if opts.LockWaitBound < 0 {
		return &InvalidOptionsError{Operation: op, Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return &InvalidOptionsError{Operation: op, Option: "Clock", Reason: "nil object.ClockFunc"}
	}
	return nil
}

func matchesForgetPath(
	ctx context.Context,
	sel diff.Selector,
	ps pathspec.Pathspec,
	attrs attr.Reader,
	path string,
) (bool, error) {
	if fn, ok := sel.(diff.SelectorFunc); ok && fn == nil {
		sel = nil
	}
	if sel != nil {
		res, err := diff.ApplySelector(ctx, sel, diff.SelectInput{
			Path:  path,
			Kind:  diff.SubjectRegular,
			Shape: diff.ShapeFilesOnly,
		})
		if err != nil {
			return false, err
		}
		return res.Select, nil
	}
	if len(ps.Items()) == 0 {
		return true, nil
	}
	mk, err := ps.Match(ctx, path, diff.SubjectRegular, attrs)
	if err != nil {
		return false, err
	}
	return mk.Matched(), nil
}

func readStageBlobBytes(ctx context.Context, objs object.Reader, e index.Entry, present bool) ([]byte, error) {
	if !present || !e.ID.IsSet() || e.ID.IsNull() {
		return nil, nil
	}
	obj, err := objs.Object(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	b, ok := obj.(object.Blob)
	if !ok {
		return nil, &object.UnexpectedObjectTypeError{ID: e.ID, Expected: object.KindBlob, Actual: obj.Kind()}
	}
	rc, err := b.Open(ctx)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	_, rErr := buf.ReadFrom(rc)
	cErr := rc.Close()
	if jErr := errors.Join(rErr, cErr); jErr != nil {
		return nil, jErr
	}
	return buf.Bytes(), nil
}

func executeForgetCore(
	ctx context.Context,
	opName string,
	store Store,
	idx *index.Index,
	objs object.Reader,
	opts ForgetOptions,
	readMergeRR func(context.Context) ([]byte, bool, error),
) (ForgetResult, worktree.ConflictRecordResult, error) {
	if idx == nil {
		return ForgetResult{}, worktree.ConflictRecordResult{}, &object.CapabilityUnavailableError{
			Capability: "index.Index",
			Subject:    "rerere." + opName,
		}
	}
	if objs == nil {
		return ForgetResult{}, worktree.ConflictRecordResult{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "rerere." + opName,
		}
	}
	if idx.Format() != store.Format() {
		return ForgetResult{}, worktree.ConflictRecordResult{}, &object.FormatMismatchError{
			Expected: store.Format(),
			Actual:   idx.Format(),
		}
	}

	// Reconstruct conflict stages from `ResolveUndo` in an in-memory clone ONLY,
	// never publishing the reconstructed index.
	reconstructedIdx := idx.Clone()
	for _, ru := range reconstructedIdx.ResolveUndo() {
		matched, mErr := matchesForgetPath(ctx, opts.Selector, opts.Pathspec, opts.Attributes, ru.Path)
		if mErr != nil {
			return ForgetResult{}, worktree.ConflictRecordResult{}, mErr
		}
		if !matched {
			continue
		}
		if reconstructedIdx.IsPathConflicted(ru.Path) {
			continue
		}
		_, _ = reconstructedIdx.Remove(ru.Path)
		for stIdx, st := range ru.Stages {
			if st.Mode == 0 || !st.ID.IsSet() {
				continue
			}
			_, _ = reconstructedIdx.SetWithOptions(index.Entry{
				Path:  ru.Path,
				Mode:  st.Mode,
				ID:    st.ID,
				Stage: index.Stage(stIdx + 1),
			}, index.SetOptions{})
		}
	}

	cls := classifyIndexConflicts(reconstructedIdx)
	var selectedPaths []string
	for _, p := range cls.eligibleThreeStage {
		matched, mErr := matchesForgetPath(ctx, opts.Selector, opts.Pathspec, opts.Attributes, p)
		if mErr != nil {
			return ForgetResult{}, worktree.ConflictRecordResult{}, mErr
		}
		if matched {
			selectedPaths = append(selectedPaths, p)
		}
	}
	// Unmatched pathspec returns unchanged success without acquiring locks.
	if len(selectedPaths) == 0 {
		return ForgetResult{}, worktree.ConflictRecordResult{}, nil
	}

	rawMergeRR, _, err := readMergeRR(ctx)
	if err != nil {
		return ForgetResult{}, worktree.ConflictRecordResult{}, err
	}
	initialTracked, err := DecodeTracking(store.Format(), rawMergeRR, opts.PathValidator)
	if err != nil {
		return ForgetResult{}, worktree.ConflictRecordResult{}, err
	}
	trackedMap := make(map[string]TrackedConflict, len(initialTracked))
	for _, tc := range initialTracked {
		trackedMap[tc.Path] = tc
	}

	now := effectiveClockTime(opts.Clock)

	var res ForgetResult
	for i, p := range selectedPaths {
		if err := ctx.Err(); err != nil {
			return res, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, ConflictIdentity{}, 0, false, err, res.CacheSteps, nil)
		}
		e1, has1 := reconstructedIdx.EntryStage(p, index.StageBase)
		e2, has2 := reconstructedIdx.EntryStage(p, index.StageOurs)
		e3, has3 := reconstructedIdx.EntryStage(p, index.StageTheirs)
		b1, bErr := readStageBlobBytes(ctx, objs, e1, has1)
		if bErr != nil {
			return res, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, ConflictIdentity{}, 0, false, bErr, res.CacheSteps, nil)
		}
		b2, bErr := readStageBlobBytes(ctx, objs, e2, has2)
		if bErr != nil {
			return res, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, ConflictIdentity{}, 0, false, bErr, res.CacheSteps, nil)
		}
		b3, bErr := readStageBlobBytes(ctx, objs, e3, has3)
		if bErr != nil {
			return res, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, ConflictIdentity{}, 0, false, bErr, res.CacheSteps, nil)
		}

		mSize, mErr := effectiveMarkerSizeForPath(ctx, opts.MarkerSize, opts.Merge, p)
		if mErr != nil {
			return res, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, ConflictIdentity{}, 0, false, mErr, res.CacheSteps, nil)
		}
		mOpts := replayMergeOptions(opts.Merge, mSize)
		mRes, mergeErr := mergetext.Merge(ctx, mOpts, mergetext.Request{
			Path:        p,
			Base:        b1,
			Ours:        b2,
			Theirs:      b3,
			BaseLabel:   "",
			OursLabel:   "ours",
			TheirsLabel: "theirs",
		})
		if mergeErr != nil {
			return res, worktree.ConflictRecordResult{}, wrapOpFailure(opName, p, ConflictIdentity{}, 0, false, mergeErr, res.CacheSteps, nil)
		}

		norm, nErr := Normalize(ctx, mRes.Content, NormalizeOptions{
			Format:     store.Format(),
			MarkerSize: mSize,
			Path:       p,
		})
		if nErr != nil || !norm.HasConflict {
			return res, worktree.ConflictRecordResult{}, &ResolutionAbsentError{
				Operation:        opName,
				Path:             p,
				FailedPaths:      []string{p},
				UnattemptedPaths: slices.Clone(selectedPaths[i+1:]),
				Completed:        slices.Clone(res.CacheSteps),
			}
		}

		chosenVar, found, fSteps, fErr := store.ForgetVariant(
			ctx,
			norm.Identity,
			func(sCtx context.Context, _ int, preImg, postImg Image) (bool, error) {
				tryRes, tErr := runReplayThreeWay(sCtx, opts.Merge, mSize, p, preImg.Bytes, norm.Normalized, postImg.Bytes)
				if tErr != nil {
					return false, tErr
				}
				return tryRes.Clean, nil
			},
			norm.Normalized,
			now,
			opts.LockWaitBound,
		)
		res.CacheSteps = append(res.CacheSteps, fSteps...)
		if fErr != nil {
			return res, worktree.ConflictRecordResult{}, attachCompleted(opName, p, norm.Identity, chosenVar, found, fErr, res.CacheSteps)
		}
		if !found {
			return res, worktree.ConflictRecordResult{}, &ResolutionAbsentError{
				Operation:        opName,
				Path:             p,
				Identity:         norm.Identity,
				FailedPaths:      []string{p},
				UnattemptedPaths: slices.Clone(selectedPaths[i+1:]),
				Completed:        slices.Clone(res.CacheSteps),
			}
		}

		tc := TrackedConflict{
			Path:     p,
			Identity: norm.Identity,
			Variant:  chosenVar,
		}
		trackedMap[p] = tc
		res.Forgotten = append(res.Forgotten, tc)
	}

	keys := make([]string, 0, len(trackedMap))
	for k := range trackedMap {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	finalTracking := make([]TrackedConflict, 0, len(keys))
	for _, k := range keys {
		finalTracking = append(finalTracking, trackedMap[k])
	}
	encoded, eErr := EncodeTracking(finalTracking, opts.PathValidator)
	if eErr != nil {
		return res, worktree.ConflictRecordResult{}, eErr
	}
	res.Tracking = finalTracking
	return res, worktree.ConflictRecordResult{
		HasMergeRR:   true,
		MergeRRBytes: encoded,
	}, nil
}

// Forget forgets recorded resolutions for current conflicts in idx (or
// reconstructed from `ResolveUndo`) matching opts.Selector or opts.Pathspec,
// removing each selected variant's `postimage`, replacing its `preimage` with
// the reconstructed conflict, and updating `MERGE_RR` in state while leaving
// working files and the published index unchanged.
func Forget(
	ctx context.Context,
	store Store,
	state statefiles.WritableStateTree,
	idx *index.Index,
	objs object.Reader,
	opts ForgetOptions,
) (ForgetResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in Forget is misuse")
	}
	if err := validateForgetInputs("Forget", store, opts); err != nil {
		return ForgetResult{}, err
	}
	if state == nil {
		return ForgetResult{}, &object.CapabilityUnavailableError{
			Capability: "statefiles.WritableStateTree",
			Subject:    "rerere.Forget",
		}
	}
	if err := ctx.Err(); err != nil {
		return ForgetResult{}, err
	}
	if !opts.Enabled {
		return ForgetResult{Disabled: true}, nil
	}

	var heldLock statefiles.StateLock
	defer func() {
		if heldLock != nil {
			_ = heldLock.Rollback()
		}
	}()

	res, rrRes, err := executeForgetCore(ctx, "Forget", store, idx, objs, opts, func(rCtx context.Context) ([]byte, bool, error) {
		l, lErr := state.AcquireLock(rCtx, "MERGE_RR", opts.LockWaitBound)
		if lErr != nil {
			return nil, false, lErr
		}
		heldLock = l
		raw, rErr := state.ReadFile(rCtx, "MERGE_RR")
		if rErr != nil {
			if errors.Is(rErr, statefiles.ErrNoEntry) {
				return nil, false, nil
			}
			return nil, false, rErr
		}
		return raw, true, nil
	})
	if err != nil {
		return res, err
	}
	if !rrRes.HasMergeRR {
		return res, nil
	}
	if _, wErr := heldLock.Write(rrRes.MergeRRBytes); wErr != nil {
		return res, wrapOpFailure("Forget", "MERGE_RR", ConflictIdentity{}, 0, false, wErr, res.CacheSteps, nil)
	}
	cErr := heldLock.Commit(ctx)
	heldLock = nil
	if cErr != nil {
		return res, wrapOpFailure("Forget", "MERGE_RR", ConflictIdentity{}, 0, false, cErr, res.CacheSteps, nil)
	}
	if sErr := state.SyncDir(ctx, "."); sErr != nil && !errors.Is(sErr, statefiles.ErrNoEntry) {
		return res, wrapOpFailure("Forget", "MERGE_RR", ConflictIdentity{}, 0, false, sErr, res.CacheSteps, []CacheStep{{Kind: StepPublishTracking, Path: "MERGE_RR"}})
	}
	res.CacheSteps = append(res.CacheSteps, CacheStep{Kind: StepPublishTracking, Path: "MERGE_RR"})
	return res, nil
}

// ForgetWorktree runs standalone `git rerere forget` on wt under operation
// exclusion and recorded transition semantics.
func ForgetWorktree(
	ctx context.Context,
	wt *worktree.Worktree,
	store Store,
	opts ForgetOptions,
) (ForgetResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in ForgetWorktree is misuse")
	}
	if wt == nil {
		return ForgetResult{}, &InvalidOptionsError{Operation: "ForgetWorktree", Option: "Worktree", Reason: "nil *worktree.Worktree"}
	}
	if err := validateForgetInputs("ForgetWorktree", store, opts); err != nil {
		return ForgetResult{}, err
	}
	if wt.Format() != store.Format() {
		return ForgetResult{}, &object.FormatMismatchError{Expected: wt.Format(), Actual: store.Format()}
	}
	if opts.PathValidator == nil {
		opts.PathValidator = wt.PathValidator()
	}
	if err := ctx.Err(); err != nil {
		return ForgetResult{}, err
	}
	if !opts.Enabled {
		return ForgetResult{Disabled: true}, nil
	}

	var out ForgetResult
	_, err := wt.RunRerere(ctx, worktree.RerereWorktreeOptions{
		LockWaitBound: opts.LockWaitBound,
	}, func(rCtx context.Context, wctx worktree.RerereWorktreeContext) (worktree.ConflictRecordResult, error) {
		fRes, rrRes, fErr := executeForgetCore(rCtx, "ForgetWorktree", store, wctx.Index, wctx.Objects, opts, wctx.AcquireMergeRR)
		out = fRes
		return rrRes, fErr
	})
	if err != nil {
		return out, err
	}
	if len(out.Forgotten) > 0 {
		out.CacheSteps = append(out.CacheSteps, CacheStep{Kind: StepPublishTracking, Path: "MERGE_RR"})
	}
	return out, nil
}
