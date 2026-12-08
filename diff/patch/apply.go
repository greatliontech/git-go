package patch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
)

// PathOutcome describes the computed application outcome for one selected
// [FilePatch] in an [ApplicationReport].
type PathOutcome struct {
	PatchOrdinal       int
	Status             diff.Status
	OldPath            string
	NewPath            string
	OldPresent         bool
	NewPresent         bool
	OldMode            object.Mode
	NewMode            object.Mode
	ModeWarning        string
	HasResultContent   bool
	ResultContent      []byte
	ResultGitlinkID    object.ID
	IntentToAdd        bool
	ThreeWay           ThreeWayStages
	Hunks              []HunkOutcome
	RejectedHunks      []RejectedHunk
	WhitespaceFindings []WhitespaceFinding
	FixedWhitespace    int
}

// ConflictedThreeWay reports whether this path completed with an unresolved
// three-way merge conflict (`ThreeWay.Used && !ThreeWay.Clean`).
func (o PathOutcome) ConflictedThreeWay() bool {
	return o.ThreeWay.Used && !o.ThreeWay.Clean
}

// EffectivePath returns NewPath when NewPresent is true, or OldPath for a deletion.
func (o PathOutcome) EffectivePath() string {
	if o.NewPresent || o.NewPath != "" {
		return o.NewPath
	}
	return o.OldPath
}

// ApplicationReport holds the complete ordered path, hunk, whitespace, reject,
// and three-way outcomes of a destination-free patch application.
type ApplicationReport struct {
	Format             object.Format
	TargetProfile      TargetProfile
	CheckOnly          bool
	BoundTreeID        object.ID
	SelectedCount      int
	SkippedCount       int
	Paths              []PathOutcome
	WhitespaceFindings []WhitespaceFinding
}

// WhitespaceCount returns the total number of discovered whitespace findings
// across selected paths (`len(r.WhitespaceFindings)`).
func (r ApplicationReport) WhitespaceCount() int {
	return len(r.WhitespaceFindings)
}

// HasRejects reports whether any path in r recorded rejected hunks.
func (r ApplicationReport) HasRejects() bool {
	for _, po := range r.Paths {
		if len(po.RejectedHunks) > 0 {
			return true
		}
	}
	return false
}

// HasConflicts reports whether any path in r has an unresolved three-way conflict.
func (r ApplicationReport) HasConflicts() bool {
	for _, po := range r.Paths {
		if po.ConflictedThreeWay() {
			return true
		}
	}
	return false
}

// Clean reports whether the application completed with zero rejected hunks and
// zero unresolved three-way conflicts.
func (r ApplicationReport) Clean() bool {
	return !r.HasRejects() && !r.HasConflicts()
}

// TreeInstallResult holds the in-memory [object.Tree], root [object.ID], and
// persisted object IDs produced by [InstallTree].
type TreeInstallResult struct {
	Tree         object.Tree
	RootID       object.ID
	PersistedIDs []object.ID
}

func clonePathOutcome(po PathOutcome) PathOutcome {
	out := po
	if po.ResultContent != nil {
		out.ResultContent = bytes.Clone(po.ResultContent)
	}
	out.ThreeWay.Conflicts = slices.Clone(po.ThreeWay.Conflicts)
	out.ThreeWay.Settlements = slices.Clone(po.ThreeWay.Settlements)
	out.Hunks = slices.Clone(po.Hunks)
	if len(po.RejectedHunks) > 0 {
		out.RejectedHunks = make([]RejectedHunk, len(po.RejectedHunks))
		for i, rh := range po.RejectedHunks {
			rc := rh
			rc.Hunk = cloneFilePatch(FilePatch{Hunks: []Hunk{rh.Hunk}}).Hunks[0]
			rc.WireBytes = bytes.Clone(rh.WireBytes)
			out.RejectedHunks[i] = rc
		}
	}
	if len(po.WhitespaceFindings) > 0 {
		out.WhitespaceFindings = make([]WhitespaceFinding, len(po.WhitespaceFindings))
		for i, wf := range po.WhitespaceFindings {
			wc := wf
			wc.Spans = slices.Clone(wf.Spans)
			out.WhitespaceFindings[i] = wc
		}
	}
	return out
}

func cloneApplicationReport(r ApplicationReport) *ApplicationReport {
	out := r
	if len(r.Paths) > 0 {
		out.Paths = make([]PathOutcome, len(r.Paths))
		for i, po := range r.Paths {
			out.Paths[i] = clonePathOutcome(po)
		}
	}
	if len(r.WhitespaceFindings) > 0 {
		out.WhitespaceFindings = make([]WhitespaceFinding, len(r.WhitespaceFindings))
		for i, wf := range r.WhitespaceFindings {
			wc := wf
			wc.Spans = slices.Clone(wf.Spans)
			out.WhitespaceFindings[i] = wc
		}
	}
	return &out
}

func validateByteBufferTargetProfileAndPath(target FileState, opts ApplyOptions) error {
	if opts.TargetProfile != TargetFiles {
		return &InvalidApplyOptionsError{
			Option: "TargetProfile",
			Value:  opts.TargetProfile.String(),
			Reason: "byte-buffer application supports TargetFiles only; use Apply or ApplyWire with an index-capable TargetSource",
		}
	}
	if target.Present && target.Path != "" {
		if err := checkSingleApplyPath(1, target.Path, target.Mode, opts.PathSafety); err != nil {
			return err
		}
	}
	return nil
}

func validateByteBufferTargetID(target FileState, opts ApplyOptions) error {
	if target.Present && target.ID.IsSet() {
		if !target.ID.Format().Valid() {
			return &object.InvalidIDError{Format: target.ID.Format()}
		}
		if opts.Format.Valid() && target.ID.Format() != opts.Format {
			return &object.FormatMismatchError{
				Expected: opts.Format,
				Actual:   target.ID.Format(),
				ID:       target.ID,
			}
		}
	}
	return nil
}

func mergeSinglePathOutcomes(paths []PathOutcome) PathOutcome {
	if len(paths) == 0 {
		return PathOutcome{}
	}
	if len(paths) == 2 &&
		paths[0].OldPresent && !paths[0].NewPresent &&
		!paths[1].OldPresent && paths[1].NewPresent &&
		paths[0].OldPath == paths[1].NewPath {
		combined := paths[1]
		combined.PatchOrdinal = paths[0].PatchOrdinal
		combined.Status = diff.StatusTypeChanged
		combined.OldPath = paths[0].OldPath
		combined.OldPresent = true
		combined.OldMode = paths[0].OldMode
		if combined.ModeWarning == "" {
			combined.ModeWarning = paths[0].ModeWarning
		}
		combined.Hunks = append(slices.Clone(paths[0].Hunks), paths[1].Hunks...)
		combined.RejectedHunks = append(slices.Clone(paths[0].RejectedHunks), paths[1].RejectedHunks...)
		combined.WhitespaceFindings = append(slices.Clone(paths[0].WhitespaceFindings), paths[1].WhitespaceFindings...)
		combined.FixedWhitespace = paths[0].FixedWhitespace + paths[1].FixedWhitespace
		return combined
	}
	return paths[len(paths)-1]
}

func defaultByteBufferTargetPath(first FilePatch, opts ApplyOptions) string {
	expanded := expandFilePatchesForApply([]FilePatch{first})
	if opts.Reverse {
		for i := range expanded {
			expanded[i] = reverseFilePatchForApply(expanded[i])
		}
		slices.Reverse(expanded)
	}
	if len(expanded) == 0 {
		return ""
	}
	fp := prependDirectoryToFilePatch(expanded[0], mustNormDir(opts.Directory))
	if fp.Diff.Old.Present {
		return fp.Diff.Old.Path
	}
	return fp.Diff.New.Path
}

// ApplyBytes applies a single decoded [FilePatch] directly to an in-memory
// [FileState] byte buffer without requiring an [object.Reader], [object.Tree],
// or [diff.ContentSource].
func ApplyBytes(
	ctx context.Context,
	target FileState,
	fp FilePatch,
	opts ApplyOptions,
) (PathOutcome, error) {
	if ctx == nil {
		panic("patch: nil context.Context in ApplyBytes is misuse")
	}
	if err := ValidateApplyOptions(opts); err != nil {
		return PathOutcome{}, err
	}
	if err := validateByteBufferTargetProfileAndPath(target, opts); err != nil {
		return PathOutcome{}, err
	}
	// Check known unsafe paths on fp before validating target.ID format so
	// UnsafePathError precedes FormatMismatchError / InvalidIDError.
	expandedPreview := expandFilePatchesForApply([]FilePatch{fp})
	if opts.Reverse {
		for i := range expandedPreview {
			expandedPreview[i] = reverseFilePatchForApply(expandedPreview[i])
		}
		slices.Reverse(expandedPreview)
	}
	dirPfx := mustNormDir(opts.Directory)
	pathPfx := mustNormDir(opts.PathPrefix)
	compiledSel, selErr := compilePathSelection(pathPfx, opts.Selection, opts.GlobCompiler, "Selection")
	if selErr != nil {
		return PathOutcome{}, selErr
	}
	for i, efp := range expandedPreview {
		efp = prependDirectoryToFilePatch(efp, dirPfx)
		selPath := efp.Diff.New.Path
		if !efp.Diff.New.Present {
			selPath = efp.Diff.Old.Path
		}
		if !compiledSel.match(selPath) {
			continue
		}
		if err := checkKnownUnsafePaths(i+1, efp, opts.PathSafety); err != nil {
			return PathOutcome{}, err
		}
	}
	if err := validateByteBufferTargetID(target, opts); err != nil {
		return PathOutcome{}, err
	}
	files := make(map[string]FileState, 1)
	if target.Present {
		p := target.Path
		if p == "" {
			p = defaultByteBufferTargetPath(fp, opts)
		}
		cp := target
		cp.Path = p
		files[p] = cp
	}
	fmtUse := opts.Format
	if !fmtUse.Valid() && target.Present && target.ID.Format().Valid() {
		fmtUse = target.ID.Format()
	}
	if !fmtUse.Valid() {
		if inferred, conflict := inferFilePatchesFormat([]FilePatch{fp}); !conflict && inferred.Valid() {
			fmtUse = inferred
		}
	}
	p := Patch{
		Files:  []FilePatch{cloneFilePatch(fp)},
		Format: fmtUse,
	}
	rep, err := Apply(ctx, MemoryTargetSource(files), nil, p, opts)
	if err != nil {
		return PathOutcome{}, err
	}
	return mergeSinglePathOutcomes(rep.Paths), nil
}

// ApplyWireBytes parses raw single-file patch wire bytes (supporting
// `opts.Recount` and `opts.StripComponents`) and applies the decoded file patch
// directly to target in memory without requiring an [object.Reader] or
// [diff.ContentSource].
func ApplyWireBytes(
	ctx context.Context,
	target FileState,
	patchWire []byte,
	opts ApplyOptions,
) (PathOutcome, error) {
	if ctx == nil {
		panic("patch: nil context.Context in ApplyWireBytes is misuse")
	}
	if err := ValidateApplyOptions(opts); err != nil {
		return PathOutcome{}, err
	}
	if err := validateByteBufferTargetProfileAndPath(target, opts); err != nil {
		return PathOutcome{}, err
	}
	if err := validateByteBufferTargetID(target, opts); err != nil {
		return PathOutcome{}, err
	}
	if !opts.Format.Valid() && target.Present && target.ID.Format().Valid() {
		opts.Format = target.ID.Format()
	}
	if err := ctx.Err(); err != nil {
		return PathOutcome{}, err
	}
	parsed, err := parseWireForApply(ctx, patchWire, opts)
	if err != nil {
		return PathOutcome{}, err
	}
	if len(parsed.Files) == 0 {
		if !opts.AllowEmpty {
			return PathOutcome{}, &EmptyPatchRefusedError{
				Reason: "no valid patches in input",
			}
		}
		return PathOutcome{}, nil
	}
	if len(parsed.Files) > 1 && !(len(parsed.Files) == 2 &&
		parsed.Files[0].Diff.Status == diff.StatusDeleted &&
		parsed.Files[1].Diff.Status == diff.StatusAdded &&
		parsed.Files[0].Diff.Old.Path == parsed.Files[1].Diff.New.Path) {
		return PathOutcome{}, &InvalidApplyOptionsError{
			Option: "PatchWire",
			Value:  fmt.Sprintf("files=%d", len(parsed.Files)),
			Reason: "ApplyWireBytes requires a single-file patch; use ApplyWire for multi-path patches",
		}
	}
	files := make(map[string]FileState, 1)
	if target.Present {
		p := target.Path
		if p == "" {
			p = defaultByteBufferTargetPath(parsed.Files[0], opts)
		}
		cp := target
		cp.Path = p
		files[p] = cp
	}
	rep, err := Apply(ctx, MemoryTargetSource(files), nil, parsed, opts)
	if err != nil {
		return PathOutcome{}, err
	}
	return mergeSinglePathOutcomes(rep.Paths), nil
}

func validateTargetSourceCapabilities(src TargetSource, profile TargetProfile) (bool, error) {
	if src == nil {
		return false, &InvalidApplyOptionsError{
			Option: "TargetSource",
			Reason: "nil TargetSource",
		}
	}
	if fn, ok := src.(TargetSourceFunc); ok && fn == nil {
		return false, &InvalidApplyOptionsError{
			Option: "TargetSource",
			Reason: "nil TargetSourceFunc",
		}
	}
	if hi, ok := TargetSourceAs[HasIndexSource](src); ok {
		hasIdx := hi.HasIndexView()
		if !hasIdx && (profile == TargetCached || profile == TargetIndexAndFiles) {
			return false, &InvalidApplyOptionsError{
				Option: "TargetProfile",
				Value:  profile.String(),
				Reason: "index or cached target profile requires a TargetSource with an index view",
			}
		}
		return hasIdx, nil
	}
	return profile != TargetFiles, nil
}

// ApplyWire parses raw patch wire bytes (applying `opts.StripComponents` once,
// optional `opts.Recount`, traditional timestamp/epoch rules, and unsupported
// shape refusal) and computes an [ApplicationReport] against src without
// mutating any destination.
func ApplyWire(
	ctx context.Context,
	src TargetSource,
	objs object.Reader,
	patchWire []byte,
	opts ApplyOptions,
) (ApplicationReport, error) {
	if ctx == nil {
		panic("patch: nil context.Context in ApplyWire is misuse")
	}
	if err := ValidateApplyOptions(opts); err != nil {
		return ApplicationReport{}, err
	}
	if _, err := validateTargetSourceCapabilities(src, opts.TargetProfile); err != nil {
		return ApplicationReport{}, err
	}
	knownFmt := resolveExplicitApplyFormat(opts.Format, src, objs)
	if knownFmt.Valid() {
		if err := checkApplyComponentFormats(knownFmt, src, objs, object.FormatUnset); err != nil {
			return ApplicationReport{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return ApplicationReport{}, err
	}
	parseOpts := opts
	parseOpts.Format = knownFmt
	parsed, err := parseWireForApply(ctx, patchWire, parseOpts)
	if err != nil {
		return ApplicationReport{}, err
	}
	return Apply(ctx, src, objs, parsed, opts)
}

type preparedApplyFile struct {
	ordinal      int
	fp           FilePatch
	origOrdinals []int
}

type patchPathState uint8

const (
	patchPathNone patchPathState = iota
	patchPathToBeDeleted
	patchPathWasDeleted
	patchPathModified
)

type patchPathEntry struct {
	state   patchPathState
	mode    object.Mode
	content []byte
	gitlink object.ID
}

func cloneApplyOptions(opts ApplyOptions) ApplyOptions {
	out := opts
	out.Selection = slices.Clone(opts.Selection)
	if opts.ExpectedPostimages != nil {
		exp := make(map[string][]byte, len(opts.ExpectedPostimages))
		for k, v := range opts.ExpectedPostimages {
			exp[k] = bytes.Clone(v)
		}
		out.ExpectedPostimages = exp
	}
	return out
}

// Apply computes a destination-free [ApplicationReport] for an already-decoded
// [Patch] against src (and optional objs for three-way base lookup) without
// stripping already-decoded paths a second time or mutating any destination.
func Apply(
	ctx context.Context,
	src TargetSource,
	objs object.Reader,
	p Patch,
	opts ApplyOptions,
) (ApplicationReport, error) {
	if ctx == nil {
		panic("patch: nil context.Context in Apply is misuse")
	}
	if err := ValidateApplyOptions(opts); err != nil {
		return ApplicationReport{}, err
	}
	if p.Format != object.FormatUnset && !p.Format.Valid() {
		return ApplicationReport{}, &InvalidApplyOptionsError{
			Option: "Patch.Format",
			Value:  fmt.Sprintf("%d", p.Format),
			Reason: "unknown object hash format on Patch",
		}
	}
	hasIndexView, err := validateTargetSourceCapabilities(src, opts.TargetProfile)
	if err != nil {
		return ApplicationReport{}, err
	}
	if _, hasExplicitIdx := TargetSourceAs[HasIndexSource](src); !hasExplicitIdx && opts.IntentToAdd {
		hasIndexView = true
	}

	opts = cloneApplyOptions(opts)
	dirPrefix, _ := normalizeApplyDirectory(opts.Directory)
	pathPrefix, _ := normalizeApplyDirectory(opts.PathPrefix)
	compiledSel, selErr := compilePathSelection(pathPrefix, opts.Selection, opts.GlobCompiler, "Selection")
	if selErr != nil {
		return ApplicationReport{}, selErr
	}

	expanded := expandFilePatchesForApplyWithPatchMeta(p)
	if opts.Reverse {
		for i := range expanded {
			expanded[i] = reverseFilePatchForApply(expanded[i])
		}
		slices.Reverse(expanded)
	}

	var candidateFiles []preparedApplyFile
	skippedCount := 0
	for i := range expanded {
		fp := prependDirectoryToFilePatch(expanded[i], dirPrefix)
		selPath := fp.Diff.New.Path
		if !fp.Diff.New.Present {
			selPath = fp.Diff.Old.Path
		}
		if !compiledSel.match(selPath) {
			skippedCount++
			continue
		}
		candidateFiles = append(candidateFiles, preparedApplyFile{
			ordinal: i + 1,
			fp:      fp,
		})
	}

	// 1. Known unsafe-path check ahead of object-ID / format checks and ctx.Err.
	for _, cf := range candidateFiles {
		if err := checkKnownUnsafePaths(cf.ordinal, cf.fp, opts.PathSafety); err != nil {
			return ApplicationReport{}, err
		}
	}

	// 2. Supplied object.ID and reader/source/patch format checks ahead of ctx.Err.
	format := resolveApplyFormat(opts.Format, src, objs, p.Format)
	if err := checkApplyComponentFormats(format, src, objs, p.Format); err != nil {
		return ApplicationReport{}, err
	}
	for _, cf := range candidateFiles {
		if err := validateSuppliedPatchIDs(cf.fp, format); err != nil {
			return ApplicationReport{}, err
		}
	}

	// 3. Initial cancellation check ahead of content reads and callbacks.
	if err := ctx.Err(); err != nil {
		return ApplicationReport{}, err
	}

	var report ApplicationReport
	report.Format = format
	report.TargetProfile = opts.TargetProfile
	report.CheckOnly = opts.CheckOnly
	if bt, ok := TargetSourceAs[BoundTreeSource](src); ok {
		if tid, has := bt.BoundTreeID(format); has {
			report.BoundTreeID = tid
		}
	}

	if len(expanded) == 0 {
		if !opts.AllowEmpty {
			return ApplicationReport{}, &EmptyPatchRefusedError{
				Reason: "no valid patches in input",
			}
		}
		return report, nil
	}

	// Optional HunkSelector runs after path selection and before applicability
	// checks.
	selected := make([]preparedApplyFile, 0, len(candidateFiles))
	if opts.HunkSelector != nil {
		for _, cf := range candidateFiles {
			if err := ctx.Err(); err != nil {
				return ApplicationReport{}, err
			}
			sel, hErr := opts.HunkSelector.SelectPatchHunks(ctx, HunkSelectionRequest{
				PatchOrdinal: cf.ordinal,
				File:         cloneFilePatch(cf.fp),
			})
			if hErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil && (errors.Is(hErr, context.Canceled) || errors.Is(hErr, context.DeadlineExceeded)) {
					return ApplicationReport{}, ctxErr
				}
				return ApplicationReport{}, hErr
			}
			if !sel.Selected {
				skippedCount++
				continue
			}
			validatedFP, vErr := validateSelectedReplacement(ctx, cf.ordinal, cf.fp, sel, format, opts)
			if vErr != nil {
				return ApplicationReport{}, vErr
			}
			selected = append(selected, preparedApplyFile{
				ordinal:      cf.ordinal,
				fp:           validatedFP,
				origOrdinals: slices.Clone(sel.OriginalHunkOrdinals),
			})
		}
	} else {
		selected = candidateFiles
	}

	report.SelectedCount = len(selected)
	report.SkippedCount = skippedCount
	if len(selected) == 0 {
		return report, nil
	}

	removedSymlinks := make(map[string]bool)
	keptSymlinks := make(map[string]bool)
	patchedPaths := make(map[string]patchPathEntry)
	priorNewSymlinks := make(map[string]bool)
	for _, sf := range selected {
		if err := ctx.Err(); err != nil {
			return ApplicationReport{}, err
		}
		fp := sf.fp
		oldMode := fp.Diff.Old.Mode
		if fp.Diff.Old.Present {
			beyond, bErr := pathIsBeyondSymlink(ctx, src, opts.TargetProfile, nil, nil, fp.Diff.Old.Path)
			if bErr != nil {
				return ApplicationReport{}, bErr
			}
			if beyond {
				return ApplicationReport{}, &UnsafePathError{
					Path:         fp.Diff.Old.Path,
					PatchOrdinal: sf.ordinal,
					Mode:         oldMode,
					Reason:       "reading path beyond a symbolic link",
				}
			}
			if oldMode == 0 {
				if priorNewSymlinks[fp.Diff.Old.Path] && fp.Diff.Status != diff.StatusRenamed && fp.Diff.Status != diff.StatusCopied {
					oldMode = object.ModeSymlink
				} else {
					pm, pErr := peekTargetMode(ctx, src, opts.TargetProfile, fp.Diff.Old.Path)
					if pErr != nil {
						return ApplicationReport{}, pErr
					}
					oldMode = pm
				}
			}
		}
		newMode := fp.Diff.New.Mode
		if fp.Diff.New.Present && newMode == 0 {
			if fp.Diff.Old.Present {
				newMode = oldMode
			} else {
				newMode = object.ModeRegular
			}
		}
		isCopy := fp.Diff.Status == diff.StatusCopied
		vacatesOld := !fp.Diff.New.Present || fp.Diff.Status == diff.StatusRenamed || (!isCopy && fp.Diff.Old.Path != fp.Diff.New.Path)
		if fp.Diff.Old.Present && oldMode == object.ModeSymlink && vacatesOld {
			if !keptSymlinks[fp.Diff.Old.Path] {
				removedSymlinks[fp.Diff.Old.Path] = true
			}
		}
		if fp.Diff.New.Present && newMode == object.ModeSymlink {
			keptSymlinks[fp.Diff.New.Path] = true
			delete(removedSymlinks, fp.Diff.New.Path)
			priorNewSymlinks[fp.Diff.New.Path] = true
		} else if !fp.Diff.New.Present {
			delete(priorNewSymlinks, fp.Diff.Old.Path)
		} else if fp.Diff.New.Present {
			delete(priorNewSymlinks, fp.Diff.New.Path)
		}
		if vacatesOld && fp.Diff.Old.Present {
			patchedPaths[fp.Diff.Old.Path] = patchPathEntry{state: patchPathToBeDeleted}
		}
	}

	var failures []PathFailure
	for _, sf := range selected {
		if err := ctx.Err(); err != nil {
			return ApplicationReport{}, err
		}
		outcome, failList, fatalErr := evaluateOneSelectedPatch(
			ctx,
			src,
			objs,
			sf,
			format,
			hasIndexView,
			removedSymlinks,
			keptSymlinks,
			patchedPaths,
			opts,
		)
		if fatalErr != nil {
			return ApplicationReport{}, fatalErr
		}
		if len(outcome.WhitespaceFindings) > 0 {
			report.WhitespaceFindings = append(report.WhitespaceFindings, outcome.WhitespaceFindings...)
		}
		if len(failList) > 0 {
			failures = append(failures, failList...)
			continue
		}
		report.Paths = append(report.Paths, outcome)
	}

	// Finalized symlink confinement sweep across all resulting destination paths so
	// section ordering (such as creating `sym/file` before renaming a symlink onto
	// `sym`) can never write through a symbolic link.
	for _, po := range report.Paths {
		if !po.NewPresent {
			continue
		}
		beyond, bErr := pathIsBeyondSymlink(ctx, src, opts.TargetProfile, removedSymlinks, keptSymlinks, po.NewPath)
		if bErr != nil {
			return ApplicationReport{}, bErr
		}
		if beyond {
			return ApplicationReport{}, &UnsafePathError{
				Path:         po.NewPath,
				PatchOrdinal: po.PatchOrdinal,
				Mode:         po.NewMode,
				Reason:       "affected file is beyond a symbolic link",
			}
		}
	}

	// Fatal whitespace error mode (`error` / `error-all`) refuses installation with
	// ErrPatchNotApplicable carrying all discovered findings.
	if report.WhitespaceCount() > 0 && (opts.WhitespaceAction == WhitespaceError || opts.WhitespaceAction == WhitespaceErrorAll) {
		hasWSFailure := false
		for _, f := range failures {
			if f.Condition == ConditionWhitespaceError {
				hasWSFailure = true
				break
			}
		}
		if !hasWSFailure {
			firstWS := report.WhitespaceFindings[0]
			failures = append(failures, PathFailure{
				Path:         firstWS.Path,
				PatchOrdinal: firstWS.PatchOrdinal,
				HunkOrdinal:  firstWS.HunkOrdinal,
				Condition:    ConditionWhitespaceError,
				Reason:       fmt.Sprintf("%d line(s) add whitespace errors", report.WhitespaceCount()),
			})
		}
	}

	if len(failures) > 0 {
		first := failures[0]
		return ApplicationReport{}, &NotApplicableError{
			Path:               first.Path,
			PatchOrdinal:       first.PatchOrdinal,
			HunkOrdinal:        first.HunkOrdinal,
			Condition:          first.Condition,
			Failures:           slices.Clone(failures),
			WhitespaceFindings: slices.Clone(report.WhitespaceFindings),
			Report:             cloneApplicationReport(report),
			Reason:             first.Reason,
		}
	}

	return report, nil
}

// InstallTree materializes a clean [ApplicationReport] onto base using
// [object.ModifyTree], persists all newly constructed blobs and trees to
// persister in bottom-up child-before-parent order, and returns the resulting
// root [object.Tree] and [object.ID] without mutating any reference.
func InstallTree(
	ctx context.Context,
	format object.Format,
	base object.Tree,
	objs object.Reader,
	persister object.Persister,
	report ApplicationReport,
) (TreeInstallResult, error) {
	if ctx == nil {
		panic("patch: nil context.Context in InstallTree is misuse")
	}
	if !format.Valid() {
		return TreeInstallResult{}, &InvalidApplyOptionsError{
			Option: "Format",
			Value:  fmt.Sprintf("%d", format),
			Reason: "valid object hash format is required for InstallTree",
		}
	}
	if persister == nil {
		return TreeInstallResult{}, &InvalidApplyOptionsError{
			Option: "Persister",
			Reason: "non-nil object.Persister is required for InstallTree",
		}
	}
	if report.CheckOnly {
		return TreeInstallResult{}, &InvalidApplyOptionsError{
			Option: "Report.CheckOnly",
			Reason: "check-only ApplicationReport cannot be installed",
		}
	}
	if report.Format.Valid() && report.Format != format {
		return TreeInstallResult{}, &object.FormatMismatchError{
			Expected: format,
			Actual:   report.Format,
		}
	}
	if base != nil {
		if base.Kind() != object.KindTree {
			return TreeInstallResult{}, &object.UnexpectedObjectTypeError{
				ID:       base.ID(),
				Expected: object.KindTree,
				Actual:   base.Kind(),
			}
		}
		if base.Format() != format {
			return TreeInstallResult{}, &object.FormatMismatchError{
				Expected: format,
				Actual:   base.Format(),
				ID:       base.ID(),
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return TreeInstallResult{}, err
	}

	// Verify snapshot binding.
	if report.BoundTreeID.IsSet() {
		if report.BoundTreeID.Format() != format {
			return TreeInstallResult{}, &object.FormatMismatchError{
				Expected: format,
				Actual:   report.BoundTreeID.Format(),
				ID:       report.BoundTreeID,
			}
		}
		var actualID object.ID
		if base != nil {
			actualID = base.ID()
		} else {
			emptyTree, err := object.NewTree(ctx, format, nil)
			if err != nil {
				return TreeInstallResult{}, err
			}
			actualID = emptyTree.ID()
		}
		if actualID != report.BoundTreeID {
			return TreeInstallResult{}, &StaleApplicationReportError{
				ExpectedTreeID: report.BoundTreeID,
				ActualTreeID:   actualID,
				Reason:         "base tree differs from the tree snapshot used to compute the ApplicationReport",
			}
		}
	}

	if report.HasRejects() || report.HasConflicts() {
		path := ""
		ord := 0
		cond := ConditionHunkMismatch
		for _, po := range report.Paths {
			if po.ConflictedThreeWay() {
				path = po.EffectivePath()
				ord = po.PatchOrdinal
				cond = ConditionThreeWayConflict
				break
			}
			if len(po.RejectedHunks) > 0 {
				path = po.EffectivePath()
				ord = po.PatchOrdinal
				cond = ConditionHunkMismatch
				break
			}
		}
		return TreeInstallResult{}, &NotApplicableError{
			Path:         path,
			PatchOrdinal: ord,
			Condition:    cond,
			Report:       cloneApplicationReport(report),
			Reason:       "cannot install ApplicationReport containing rejected hunks or unresolved three-way conflicts into an object.Tree",
		}
	}

	for _, po := range report.Paths {
		if po.NewPresent && po.NewMode != object.ModeGitlink && !po.HasResultContent {
			return TreeInstallResult{}, &InvalidApplyOptionsError{
				Path:   po.EffectivePath(),
				Option: "Report.Paths",
				Reason: "PathOutcome with NewPresent requires HasResultContent to install into an object.Tree",
			}
		}
	}

	// Fold ordered path outcomes into net final per-path TreeEdits:
	// 1. Initial source removals (`OldPresent && Status != StatusCopied`) vacate
	//    pre-patch tree entries (preserving swap-renames `[A->B, B->A]`).
	// 2. Writes (`NewPresent`) record the latest content/mode at `NewPath`, while
	//    explicit file deletions (`!NewPresent`) delete `OldPath` if no later
	//    path outcome recreates it (`lastDeleteIdx > lastWriteIdx`).
	type netEdit struct {
		del     bool
		mode    object.Mode
		content []byte
		gitlink object.ID
	}
	netByPath := make(map[string]netEdit, len(report.Paths)*2)
	for _, po := range report.Paths {
		if po.OldPresent && po.Status != diff.StatusCopied && po.OldPath != "" {
			netByPath[po.OldPath] = netEdit{del: true}
		}
	}
	for _, po := range report.Paths {
		if !po.NewPresent {
			if po.OldPath != "" {
				netByPath[po.OldPath] = netEdit{del: true}
			}
			continue
		}
		if po.NewPath != "" {
			netByPath[po.NewPath] = netEdit{
				del:     false,
				mode:    po.NewMode,
				content: po.ResultContent,
				gitlink: po.ResultGitlinkID,
			}
		}
	}

	touchedOrder := slices.Sorted(maps.Keys(netByPath))

	var edits []object.TreeEdit
	var leafBlobs []object.Object
	seenObj := make(map[object.ID]bool)
	dirPrefixes := make(map[string]bool)

	for _, p := range touchedOrder {
		ne := netByPath[p]
		recordParentDirs(dirPrefixes, p)
		if ne.del {
			edits = append(edits, object.DeleteTreeEdit(p))
			continue
		}
		if ne.mode == object.ModeGitlink {
			edit, err := object.NewGitlinkTreeEdit(format, p, ne.gitlink)
			if err != nil {
				return TreeInstallResult{}, err
			}
			edits = append(edits, edit)
			continue
		}
		blob, err := newMemoryBlob(ctx, format, ne.content)
		if err != nil {
			return TreeInstallResult{}, err
		}
		if !seenObj[blob.ID()] {
			seenObj[blob.ID()] = true
			leafBlobs = append(leafBlobs, blob)
		}
		edit, err := object.NewTreeEdit(p, ne.mode, blob)
		if err != nil {
			return TreeInstallResult{}, err
		}
		edits = append(edits, edit)
	}

	boundBase := base
	if boundBase != nil && objs != nil {
		boundBase = object.BindReader(boundBase, objs).(object.Tree)
	}
	newTree, err := object.ModifyTree(ctx, format, boundBase, edits...)
	if err != nil {
		return TreeInstallResult{}, err
	}

	// Collect newly built modified subtrees bottom-up along touched prefixes,
	// ending with newTree.
	var treeObjs []object.Object
	if err := collectModifiedSubtreesBottomUp(ctx, newTree, "", dirPrefixes, seenObj, &treeObjs); err != nil {
		return TreeInstallResult{}, err
	}

	toPersist := make([]object.Object, 0, len(leafBlobs)+len(treeObjs))
	toPersist = append(toPersist, leafBlobs...)
	toPersist = append(toPersist, treeObjs...)

	if len(toPersist) > 0 {
		if err := persister.Persist(ctx, toPersist...); err != nil {
			return TreeInstallResult{}, err
		}
	}

	persistedIDs := make([]object.ID, len(toPersist))
	for i, o := range toPersist {
		persistedIDs[i] = o.ID()
	}
	return TreeInstallResult{
		Tree:         newTree,
		RootID:       newTree.ID(),
		PersistedIDs: persistedIDs,
	}, nil
}

func collectModifiedSubtreesBottomUp(
	ctx context.Context,
	tr object.Tree,
	curPrefix string,
	dirPrefixes map[string]bool,
	seen map[object.ID]bool,
	out *[]object.Object,
) error {
	entries, err := tr.Entries(ctx)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Mode() != object.ModeDir {
			continue
		}
		childPath := entry.Name()
		if curPrefix != "" {
			childPath = curPrefix + "/" + entry.Name()
		}
		if !dirPrefixes[childPath] {
			continue
		}
		if obj, ok := entry.Object(); ok && obj != nil {
			if subTree, isTree := obj.(object.Tree); isTree {
				if err := collectModifiedSubtreesBottomUp(ctx, subTree, childPath, dirPrefixes, seen, out); err != nil {
					return err
				}
			}
		}
	}
	if !seen[tr.ID()] {
		seen[tr.ID()] = true
		*out = append(*out, tr)
	}
	return nil
}

func resolveExplicitApplyFormat(optFmt object.Format, src TargetSource, objs object.Reader) object.Format {
	if optFmt.Valid() {
		return optFmt
	}
	if f, ok := TargetSourceAs[object.Formatter](src); ok && f.Format().Valid() {
		return f.Format()
	}
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			return f.Format()
		}
	}
	return object.FormatUnset
}

func resolveApplyFormat(optFmt object.Format, src TargetSource, objs object.Reader, patchFmt object.Format) object.Format {
	if explicit := resolveExplicitApplyFormat(optFmt, src, objs); explicit.Valid() {
		return explicit
	}
	if patchFmt.Valid() {
		return patchFmt
	}
	return object.SHA1
}

func checkApplyComponentFormats(format object.Format, src TargetSource, objs object.Reader, patchFmt object.Format) error {
	if f, ok := TargetSourceAs[object.Formatter](src); ok && f.Format().Valid() && f.Format() != format {
		return &object.FormatMismatchError{
			Expected: format,
			Actual:   f.Format(),
		}
	}
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() && f.Format() != format {
			return &object.FormatMismatchError{
				Expected: format,
				Actual:   f.Format(),
			}
		}
	}
	if patchFmt.Valid() && patchFmt != format {
		return &object.FormatMismatchError{
			Expected: format,
			Actual:   patchFmt,
		}
	}
	return nil
}

func peekTargetMode(ctx context.Context, src TargetSource, profile TargetProfile, path string) (object.Mode, error) {
	if profile == TargetCached || profile == TargetIndexAndFiles {
		e, err := src.LookupTarget(ctx, TargetViewIndex, path)
		if err != nil {
			return 0, err
		}
		if e.Present && !e.IntentToAdd && e.Mode != object.ModeDir {
			return e.Mode, nil
		}
		return 0, nil
	}
	e, err := src.LookupTarget(ctx, TargetViewWorking, path)
	if err != nil {
		return 0, err
	}
	if e.Present {
		return e.Mode, nil
	}
	return 0, nil
}

func clearImplicitIndexNewMode(fp *FilePatch) {
	if !fp.Diff.Old.Present || !fp.Diff.New.Present || fp.Diff.New.Mode == 0 {
		return
	}
	if fp.PreservedWire != nil {
		if !fp.PreservedWire.TraditionalUnified && !fp.PreservedWire.hasExplicitNewMode {
			fp.Diff.New.Mode = 0
		}
		return
	}
	if fp.Diff.Old.Mode != 0 && fp.Diff.Old.Mode == fp.Diff.New.Mode {
		fp.Diff.New.Mode = 0
	}
}

func expandFilePatchesForApplyWithPatchMeta(p Patch) []FilePatch {
	expanded := expandFilePatchesForApply(p.Files)
	for i := range expanded {
		if p.Reconstruction == ReconstructionReviewOnly && expanded[i].Reconstruction == ReconstructionUnknown {
			expanded[i].Reconstruction = ReconstructionReviewOnly
		}
		if p.Stage.TextConverted {
			expanded[i].Stage.TextConverted = true
		}
	}
	return expanded
}

func expandFilePatchesForApply(files []FilePatch) []FilePatch {
	out := make([]FilePatch, 0, len(files))
	for _, fp := range files {
		if fp.TypeChangeSplit && len(fp.SplitHalves) == 2 {
			h0 := cloneFilePatch(fp.SplitHalves[0])
			h1 := cloneFilePatch(fp.SplitHalves[1])
			if fp.Reconstruction == ReconstructionReviewOnly {
				h0.Reconstruction = ReconstructionReviewOnly
				h1.Reconstruction = ReconstructionReviewOnly
			}
			if fp.Stage.TextConverted {
				h0.Stage.TextConverted = true
				h1.Stage.TextConverted = true
			}
			out = append(out, h0, h1)
			continue
		}
		if fp.Diff.Status == diff.StatusTypeChanged && fp.Diff.Old.Present && fp.Diff.New.Present && len(fp.SplitHalves) == 0 &&
			!diff.SameInterpretedFileType(fp.Diff.Old.Mode, fp.Diff.New.Mode) {
			cp := cloneFilePatch(fp)
			delHunks, addHunks := splitInlineTypeChangeHunks(cp.Hunks)
			delFP := FilePatch{
				Diff: diff.TreeDifference{
					Status: diff.StatusDeleted,
					Old:    cp.Diff.Old,
					New:    diff.Side{Present: false, Path: cp.Diff.Old.Path},
				},
				Stage:          cp.Stage,
				Reconstruction: cp.Reconstruction,
				Hunks:          delHunks,
			}
			addFP := FilePatch{
				Diff: diff.TreeDifference{
					Status: diff.StatusAdded,
					Old:    diff.Side{Present: false, Path: cp.Diff.New.Path},
					New:    cp.Diff.New,
				},
				Stage:            cp.Stage,
				Reconstruction:   cp.Reconstruction,
				IsBinary:         cp.IsBinary,
				HasBinaryPayload: cp.HasBinaryPayload,
				Binary:           cp.Binary,
				Hunks:            addHunks,
			}
			out = append(out, delFP, addFP)
			continue
		}
		cp := cloneFilePatch(fp)
		clearImplicitIndexNewMode(&cp)
		out = append(out, cp)
	}
	return out
}

func splitInlineTypeChangeHunks(hunks []Hunk) (delHunks, addHunks []Hunk) {
	if len(hunks) == 0 {
		return nil, nil
	}
	var delLines, addLines []HunkLine
	for _, h := range hunks {
		for _, hl := range h.Lines {
			switch hl.Kind {
			case LineRemoved:
				cp := hl
				cp.OldIndex = len(delLines)
				cp.NewIndex = -1
				delLines = append(delLines, cp)
			case LineAdded:
				cp := hl
				cp.OldIndex = -1
				cp.NewIndex = len(addLines)
				addLines = append(addLines, cp)
			default:
				return nil, hunks
			}
		}
	}
	if len(delLines) > 0 {
		delHunks = []Hunk{{
			OldStart: 1,
			OldCount: len(delLines),
			NewStart: 0,
			NewCount: 0,
			Lines:    delLines,
		}}
	}
	if len(addLines) > 0 {
		addHunks = []Hunk{{
			OldStart: 0,
			OldCount: 0,
			NewStart: 1,
			NewCount: len(addLines),
			Lines:    addLines,
		}}
	}
	return delHunks, addHunks
}

func reverseFilePatchForApply(fp FilePatch) FilePatch {
	out := cloneFilePatch(fp)
	oldSide := out.Diff.Old
	newSide := out.Diff.New
	out.Diff.Old = newSide
	out.Diff.New = oldSide

	// When an ordinary modification carried only an index-line old mode (`New.Mode == 0`),
	// keep `Old.Mode = oldSide.Mode` and `New.Mode = 0` so reversed application
	// likewise preserves the observed target mode.
	if newSide.Mode == 0 && newSide.Present {
		out.Diff.Old.Mode = oldSide.Mode
		out.Diff.New.Mode = 0
	}

	switch out.Diff.Status {
	case diff.StatusAdded:
		out.Diff.Status = diff.StatusDeleted
		out.Diff.New.Present = false
		out.Diff.New.Path = out.Diff.Old.Path
		out.Diff.New.Mode = 0
		out.Diff.New.ID = object.ID{}
	case diff.StatusDeleted:
		out.Diff.Status = diff.StatusAdded
		out.Diff.Old.Present = false
		out.Diff.Old.Path = out.Diff.New.Path
		out.Diff.Old.Mode = 0
		out.Diff.Old.ID = object.ID{}
	}

	out.OldAbbrev, out.NewAbbrev = out.NewAbbrev, out.OldAbbrev
	out.OldAbbrevLen, out.NewAbbrevLen = out.NewAbbrevLen, out.OldAbbrevLen
	out.OldSize, out.NewSize = out.NewSize, out.OldSize
	if out.PreservedWire != nil {
		pw := *out.PreservedWire
		pw.OldFullIDKnown, pw.NewFullIDKnown = pw.NewFullIDKnown, pw.OldFullIDKnown
		pw.OldModeKnown, pw.NewModeKnown = pw.NewModeKnown, pw.OldModeKnown
		out.PreservedWire = &pw
	}

	if out.IsBinary {
		out.Binary = BinaryPatch{
			Forward: out.Binary.Reverse,
			Reverse: out.Binary.Forward,
		}
	}

	for hIdx := range out.Hunks {
		h := &out.Hunks[hIdx]
		h.OldStart, h.NewStart = h.NewStart, h.OldStart
		h.OldCount, h.NewCount = h.NewCount, h.OldCount
		h.OldStartZeroBased, h.NewStartZeroBased = h.NewStartZeroBased, h.OldStartZeroBased
		h.PreservedHeader = ""
		for lIdx := range h.Lines {
			hl := &h.Lines[lIdx]
			hl.OldIndex, hl.NewIndex = hl.NewIndex, hl.OldIndex
			switch hl.Kind {
			case LineRemoved:
				hl.Kind = LineAdded
			case LineAdded:
				hl.Kind = LineRemoved
			}
		}
	}
	return out
}

func prependDirectoryToFilePatch(fp FilePatch, dirPrefix string) FilePatch {
	if dirPrefix == "" {
		return fp
	}
	out := fp
	if out.Diff.Old.Present && out.Diff.Old.Path != "" {
		out.Diff.Old.Path = dirPrefix + "/" + out.Diff.Old.Path
	}
	if out.Diff.New.Present && out.Diff.New.Path != "" {
		out.Diff.New.Path = dirPrefix + "/" + out.Diff.New.Path
	}
	if !out.Diff.Old.Present {
		out.Diff.Old.Path = out.Diff.New.Path
	}
	if !out.Diff.New.Present {
		out.Diff.New.Path = out.Diff.Old.Path
	}
	return out
}

func checkApplyPathStructural(path string) (string, bool) {
	if path == "" {
		return "empty path", false
	}
	if strings.ContainsRune(path, '\x00') {
		return "path contains NUL byte", false
	}
	if strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return "path has leading or trailing slash", false
	}
	parts := strings.Split(path, "/")
	for _, comp := range parts {
		switch comp {
		case "":
			return "path contains empty component", false
		case ".":
			return "path contains '.' component", false
		case "..":
			return "path escapes root via '..' component", false
		}
	}
	return "", true
}

func checkSingleApplyPath(ordinal int, path string, mode object.Mode, policy PathSafetyPolicy) error {
	if reason, ok := checkApplyPathStructural(path); !ok {
		return &UnsafePathError{
			Path:         path,
			PatchOrdinal: ordinal,
			Mode:         mode,
			Reason:       reason,
		}
	}
	if policy != nil {
		if err := policy.CheckApplyPath(path, mode); err != nil {
			return &UnsafePathError{
				Path:         path,
				PatchOrdinal: ordinal,
				Mode:         mode,
				Reason:       err.Error(),
				Cause:        err,
			}
		}
	}
	return nil
}

func checkKnownUnsafePaths(ordinal int, fp FilePatch, policy PathSafetyPolicy) error {
	if !fp.Diff.New.Present {
		return checkSingleApplyPath(ordinal, fp.Diff.Old.Path, fp.Diff.Old.Mode, policy)
	}
	if fp.Diff.Old.Present {
		if err := checkSingleApplyPath(ordinal, fp.Diff.Old.Path, fp.Diff.Old.Mode, policy); err != nil {
			return err
		}
	}
	return checkSingleApplyPath(ordinal, fp.Diff.New.Path, fp.Diff.New.Mode, policy)
}

func validateSuppliedPatchIDs(fp FilePatch, format object.Format) error {
	for _, side := range []diff.Side{fp.Diff.Old, fp.Diff.New} {
		if !side.ID.IsSet() {
			continue
		}
		if !side.ID.Format().Valid() {
			return &object.InvalidIDError{Format: side.ID.Format()}
		}
		if format.Valid() && side.ID.Format() != format {
			return &object.FormatMismatchError{
				Expected: format,
				Actual:   side.ID.Format(),
				ID:       side.ID,
			}
		}
	}
	return nil
}

func matchesSelectedPathIdentity(repl, orig FilePatch) bool {
	if !repl.Diff.Old.Present && !repl.Diff.New.Present {
		return false
	}
	origOld := orig.Diff.Old.Path
	origNew := orig.Diff.New.Path
	switch {
	case !orig.Diff.Old.Present && orig.Diff.New.Present:
		return !repl.Diff.Old.Present && repl.Diff.New.Present && repl.Diff.New.Path == origNew
	case orig.Diff.Old.Present && !orig.Diff.New.Present:
		if !repl.Diff.Old.Present || repl.Diff.Old.Path != origOld {
			return false
		}
		return !repl.Diff.New.Present || repl.Diff.New.Path == origOld
	case origOld == origNew:
		return repl.Diff.Old.Present && repl.Diff.New.Present && repl.Diff.Old.Path == origOld && repl.Diff.New.Path == origNew
	default:
		if !repl.Diff.Old.Present || !repl.Diff.New.Present || repl.Diff.Old.Path != origOld {
			return false
		}
		return repl.Diff.New.Path == origNew || repl.Diff.New.Path == origOld
	}
}

func parseSelectedReplacementWire(
	ctx context.Context,
	orig FilePatch,
	wire []byte,
	format object.Format,
	opts ApplyOptions,
) (FilePatch, error) {
	// 1. Canonical Format output (`a/` and `b/` single-component prefixes on
	//    already-stripped, already-Directory-prepended, already-reversed `req.File`).
	pCanon := opts
	pCanon.Format = format
	pCanon.StripComponents = DefaultStripComponents
	pCanon.Directory = ""
	pCanon.Reverse = false
	canonParsed, canonErr := parseWireForApply(ctx, wire, pCanon)
	if canonErr == nil && len(canonParsed.Files) == 1 && matchesSelectedPathIdentity(canonParsed.Files[0], orig) {
		return canonParsed.Files[0], nil
	}

	// 2. Prefix-free Format output (`SrcPrefix: "", DstPrefix: ""`).
	pZero := pCanon
	pZero.StripComponents = 0
	zeroParsed, zeroErr := parseWireForApply(ctx, wire, pZero)
	if zeroErr == nil && len(zeroParsed.Files) == 1 && matchesSelectedPathIdentity(zeroParsed.Files[0], orig) {
		return zeroParsed.Files[0], nil
	}

	// 3. Edited raw wire section (`PreservedWire.RawSection`) carrying original
	//    `opts.StripComponents` before `opts.Reverse` and `opts.Directory`.
	pRaw := opts
	pRaw.Format = format
	rawParsed, rawErr := parseWireForApply(ctx, wire, pRaw)
	if rawErr == nil && len(rawParsed.Files) == 1 {
		fRaw := rawParsed.Files[0]
		if opts.Reverse {
			fRaw = reverseFilePatchForApply(fRaw)
		}
		fRaw = prependDirectoryToFilePatch(fRaw, mustNormDir(opts.Directory))
		if matchesSelectedPathIdentity(fRaw, orig) {
			return fRaw, nil
		}
	}

	if canonErr == nil {
		if len(canonParsed.Files) != 1 {
			return FilePatch{}, &MalformedPatchError{
				Section: "hunk_selection",
				Reason:  fmt.Sprintf("selected replacement wire must contain 1 file section, got %d", len(canonParsed.Files)),
			}
		}
		return canonParsed.Files[0], nil
	}
	if zeroErr == nil && len(zeroParsed.Files) == 1 {
		return zeroParsed.Files[0], nil
	}
	if rawErr == nil && len(rawParsed.Files) == 1 {
		return rawParsed.Files[0], nil
	}
	return FilePatch{}, canonErr
}

func validateSelectedReplacement(
	ctx context.Context,
	ordinal int,
	orig FilePatch,
	sel HunkSelection,
	format object.Format,
	opts ApplyOptions,
) (FilePatch, error) {
	var repl FilePatch
	if len(sel.ReplacementWire) > 0 {
		parsedRepl, err := parseSelectedReplacementWire(ctx, orig, sel.ReplacementWire, format, opts)
		if err != nil {
			return FilePatch{}, err
		}
		repl = parsedRepl
	} else {
		repl = cloneFilePatch(sel.Replacement)
		if !repl.Diff.Old.Present && !repl.Diff.New.Present {
			return FilePatch{}, &MalformedPatchError{
				Section: "hunk_selection",
				Reason:  "selected replacement cannot have both old and new sides absent",
			}
		}
		if err := validateConstructedFilePatch(ordinal-1, repl); err != nil {
			return FilePatch{}, err
		}
		clearImplicitIndexNewMode(&repl)
	}

	if !repl.Diff.Old.Present && !repl.Diff.New.Present {
		return FilePatch{}, &MalformedPatchError{
			Section: "hunk_selection",
			Reason:  "selected replacement cannot have both old and new sides absent",
		}
	}

	// Verify path identity and presence transitions remain within orig's file pair.
	origOld := orig.Diff.Old.Path
	origNew := orig.Diff.New.Path
	switch {
	case !orig.Diff.Old.Present && orig.Diff.New.Present:
		// Original creation: must remain a creation at origNew.
		if repl.Diff.Old.Present || !repl.Diff.New.Present || repl.Diff.New.Path != origNew {
			return FilePatch{}, &MalformedPatchError{
				Section: "hunk_selection",
				Reason:  fmt.Sprintf("hunk selector altered creation path or presence for %q", origNew),
			}
		}
	case orig.Diff.Old.Present && !orig.Diff.New.Present:
		// Original deletion: may remain a deletion of origOld or keep origOld with partial removal hunks.
		if !repl.Diff.Old.Present || repl.Diff.Old.Path != origOld {
			return FilePatch{}, &MalformedPatchError{
				Section: "hunk_selection",
				Reason:  fmt.Sprintf("hunk selector altered deletion old path from %q", origOld),
			}
		}
		if repl.Diff.New.Present {
			if repl.Diff.New.Path != origOld {
				return FilePatch{}, &MalformedPatchError{
					Section: "hunk_selection",
					Reason:  fmt.Sprintf("hunk selector changed surviving path from %q to %q", origOld, repl.Diff.New.Path),
				}
			}
			repl.Diff.Status = diff.StatusModified
		}
	case origOld == origNew:
		// Original in-place modification: must remain an in-place modification on origOld.
		if !repl.Diff.Old.Present || !repl.Diff.New.Present || repl.Diff.Old.Path != origOld || repl.Diff.New.Path != origNew {
			return FilePatch{}, &MalformedPatchError{
				Section: "hunk_selection",
				Reason:  fmt.Sprintf("hunk selector altered in-place modification path or presence for %q", origOld),
			}
		}
	default:
		// Original rename or copy (`origOld != origNew`): must keep Old == origOld, and
		// New may either stay origNew (retaining rename/copy) or revert to origOld (in-place edit).
		if !repl.Diff.Old.Present || !repl.Diff.New.Present || repl.Diff.Old.Path != origOld {
			return FilePatch{}, &MalformedPatchError{
				Section: "hunk_selection",
				Reason:  fmt.Sprintf("hunk selector altered rename/copy source path from %q", origOld),
			}
		}
		if repl.Diff.New.Path != origNew && repl.Diff.New.Path != origOld {
			return FilePatch{}, &MalformedPatchError{
				Section: "hunk_selection",
				Reason:  fmt.Sprintf("hunk selector changed new path from %q to %q", origNew, repl.Diff.New.Path),
			}
		}
		if repl.Diff.New.Path == origOld {
			repl.Diff.Status = diff.StatusModified
		}
	}

	if !repl.Diff.Old.Present {
		for _, h := range repl.Hunks {
			if h.OldCount > 0 {
				return FilePatch{}, &MalformedPatchError{
					Section: "hunk_selection",
					Reason:  "new file replacement hunk depends on old contents",
				}
			}
		}
	}
	if !repl.Diff.New.Present {
		for _, h := range repl.Hunks {
			if h.NewCount > 0 {
				return FilePatch{}, &MalformedPatchError{
					Section: "hunk_selection",
					Reason:  "deleted file replacement hunk still has new contents",
				}
			}
		}
	}

	if err := checkKnownUnsafePaths(ordinal, repl, opts.PathSafety); err != nil {
		return FilePatch{}, err
	}
	if err := validateSuppliedPatchIDs(repl, format); err != nil {
		return FilePatch{}, err
	}
	return repl, nil
}

func mustNormDir(d string) string {
	n, _ := normalizeApplyDirectory(d)
	return n
}

func pathIsBeyondSymlink(
	ctx context.Context,
	src TargetSource,
	profile TargetProfile,
	removedSymlinks, keptSymlinks map[string]bool,
	path string,
) (bool, error) {
	cur := path
	for {
		sl := strings.LastIndexByte(cur, '/')
		if sl <= 0 {
			break
		}
		cur = cur[:sl]
		if keptSymlinks[cur] {
			return true, nil
		}
		if removedSymlinks[cur] {
			continue
		}
		if profile != TargetFiles {
			idxEntry, err := src.LookupTarget(ctx, TargetViewIndex, cur)
			if err != nil {
				return false, err
			}
			if idxEntry.Present && idxEntry.Mode == object.ModeSymlink {
				return true, nil
			}
		}
		if profile != TargetCached {
			workEntry, err := src.LookupTarget(ctx, TargetViewWorking, cur)
			if err != nil {
				return false, err
			}
			if workEntry.Present && workEntry.Mode == object.ModeSymlink {
				return true, nil
			}
		}
	}
	return false, nil
}

func sameModeFileType(a, b object.Mode) bool {
	return (uint32(a) & 0o170000) == (uint32(b) & 0o170000)
}

func entriesAgreeIndexAndWorking(idxEntry, workEntry TargetEntry, trustExec bool) bool {
	if idxEntry.HasMatchCheck {
		return idxEntry.MatchesWorking
	}
	if !workEntry.Present {
		return false
	}
	if idxEntry.Mode == object.ModeGitlink {
		return workEntry.Mode == object.ModeDir || (workEntry.Mode == object.ModeGitlink && workEntry.ID == idxEntry.ID)
	}
	if !sameModeFileType(idxEntry.Mode, workEntry.Mode) {
		return false
	}
	if trustExec && idxEntry.Mode != workEntry.Mode {
		return false
	}
	return bytes.Equal(idxEntry.Content, workEntry.Content)
}

func parseSubprojectCommitLine(data []byte, format object.Format) (object.ID, bool) {
	s := strings.TrimSuffix(string(data), "\n")
	hexStr, ok := strings.CutPrefix(s, "Subproject commit ")
	if !ok {
		return object.ID{}, false
	}
	id, err := object.ParseID(format, hexStr)
	if err != nil {
		return object.ID{}, false
	}
	return id, true
}

func evaluateOneSelectedPatch(
	ctx context.Context,
	src TargetSource,
	objs object.Reader,
	sf preparedApplyFile,
	format object.Format,
	hasIndexView bool,
	removedSymlinks, keptSymlinks map[string]bool,
	patchedPaths map[string]patchPathEntry,
	opts ApplyOptions,
) (PathOutcome, []PathFailure, error) {
	fp := sf.fp
	ord := sf.ordinal
	effPath := fp.Diff.New.Path
	if !fp.Diff.New.Present {
		effPath = fp.Diff.Old.Path
	}

	// Unsupported patch shape checks.
	if fp.Diff.Status == diff.StatusUnmerged || fp.Reconstruction == ReconstructionReviewOnly {
		return PathOutcome{}, []PathFailure{{
			Path:         effPath,
			PatchOrdinal: ord,
			Condition:    ConditionUnsupportedPatchShape,
			Reason:       "unmerged or review-only patch entry cannot be applied",
		}}, nil
	}
	if fp.Stage.TextConverted {
		return PathOutcome{}, []PathFailure{{
			Path:         effPath,
			PatchOrdinal: ord,
			Condition:    ConditionUnsupportedPatchShape,
			Reason:       "text-converted patch lacks applicable preimage bytes",
		}}, nil
	}
	if fp.BinaryNotice && !fp.HasBinaryPayload {
		return PathOutcome{}, []PathFailure{{
			Path:         effPath,
			PatchOrdinal: ord,
			Condition:    ConditionBinaryMissingPayload,
			Reason:       "binary diff notice omits payload",
		}}, nil
	}

	// Resolve effective whitespace rule for this path by passing baseRule into
	// WhitespaceResolver (leaving plain zero Flags: 0 untouched when no flags are set).
	wsRule := normalizeWhitespaceRule(opts.WhitespaceRule)
	if opts.WhitespaceResolver != nil {
		resolvedRule, rErr := opts.WhitespaceResolver.ResolveWhitespaceRule(ctx, effPath, wsRule)
		if rErr != nil {
			return PathOutcome{}, nil, rErr
		}
		resolvedRule = normalizeWhitespaceRule(resolvedRule)
		if vErr := whitespace.ValidateRule(resolvedRule); vErr != nil {
			return PathOutcome{}, nil, &InvalidApplyOptionsError{
				Path:   effPath,
				Option: "WhitespaceResolver",
				Reason: vErr.Error(),
				Cause:  vErr,
			}
		}
		wsRule = resolvedRule
	}

	isCopy := fp.Diff.Status == diff.StatusCopied
	isRename := fp.Diff.Status == diff.StatusRenamed

	var prevEntry *patchPathEntry
	if fp.Diff.Old.Present && !isCopy && !isRename {
		if entry, ok := patchedPaths[fp.Diff.Old.Path]; ok {
			if entry.state == patchPathWasDeleted {
				return PathOutcome{}, []PathFailure{{
					Path:         fp.Diff.Old.Path,
					PatchOrdinal: ord,
					Condition:    ConditionPathDeleted,
					Reason:       fmt.Sprintf("path %q was already renamed or deleted by an earlier patch", fp.Diff.Old.Path),
				}}, nil
			}
			if entry.state == patchPathModified {
				cp := entry
				prevEntry = &cp
			}
		}
	}

	var preimageBytes []byte
	var observedOldMode object.Mode
	var modeWarning string
	submoduleWithoutIndex := false

	if fp.Diff.Old.Present {
		oldName := fp.Diff.Old.Path
		beyond, bErr := pathIsBeyondSymlink(ctx, src, opts.TargetProfile, nil, nil, oldName)
		if bErr != nil {
			return PathOutcome{}, nil, bErr
		}
		if beyond {
			return PathOutcome{}, nil, &UnsafePathError{
				Path:         oldName,
				PatchOrdinal: ord,
				Mode:         fp.Diff.Old.Mode,
				Reason:       "reading path beyond a symbolic link",
			}
		}

		if prevEntry != nil {
			observedOldMode = prevEntry.mode
			preimageBytes = bytes.Clone(prevEntry.content)
		} else {
			loadedBytes, loadedMode, subNoIdx, promNew, fail, fatalErr := loadOldTargetEntry(
				ctx,
				src,
				fp,
				ord,
				format,
				hasIndexView,
				opts,
			)
			if fatalErr != nil {
				return PathOutcome{}, nil, fatalErr
			}
			if promNew {
				fp.Diff.Old.Present = false
				fp.Diff.Status = diff.StatusAdded
			} else if fail != nil {
				return PathOutcome{}, []PathFailure{*fail}, nil
			} else {
				preimageBytes = loadedBytes
				observedOldMode = loadedMode
				submoduleWithoutIndex = subNoIdx
			}
		}
	}

	if fp.Diff.Old.Present {
		if fp.Diff.Old.Mode == 0 {
			fp.Diff.Old.Mode = observedOldMode
		}
		if observedOldMode != 0 && !sameModeFileType(observedOldMode, fp.Diff.Old.Mode) {
			if !(submoduleWithoutIndex && observedOldMode == object.ModeDir && fp.Diff.Old.Mode == object.ModeGitlink) {
				return PathOutcome{}, []PathFailure{{
					Path:         fp.Diff.Old.Path,
					PatchOrdinal: ord,
					Condition:    ConditionModeMismatch,
					Reason:       fmt.Sprintf("%q has mode %06o, expected type of %06o", fp.Diff.Old.Path, uint32(observedOldMode), uint32(fp.Diff.Old.Mode)),
				}}, nil
			}
		}
		if observedOldMode != 0 && observedOldMode != fp.Diff.Old.Mode && !submoduleWithoutIndex {
			modeWarning = fmt.Sprintf("%s has mode %06o, expected %06o", fp.Diff.Old.Path, uint32(observedOldMode), uint32(fp.Diff.Old.Mode))
		}
		if fp.Diff.New.Present && fp.Diff.New.Mode == 0 {
			if submoduleWithoutIndex {
				fp.Diff.New.Mode = fp.Diff.Old.Mode
			} else {
				fp.Diff.New.Mode = observedOldMode
			}
		}
	}

	if fp.Diff.New.Present && fp.Diff.New.Mode == 0 {
		if !fp.Diff.Old.Present {
			fp.Diff.New.Mode = object.ModeRegular
		} else {
			fp.Diff.New.Mode = fp.Diff.Old.Mode
		}
	}

	// Re-run PathSafetyPolicy now that Old.Mode and New.Mode are resolved from
	// TargetSource (catching e.g. 100%-similarity rename of a symlink onto
	// `.gitmodules`/`.gitattributes`/`.gitignore`), ahead of destination occupation
	// and applicability checks.
	if opts.PathSafety != nil {
		if err := checkKnownUnsafePaths(ord, fp, opts.PathSafety); err != nil {
			return PathOutcome{}, nil, err
		}
	}

	// Beyond-symlink check on destination path ahead of destination occupation so
	// writing behind an active symlink fails with ErrUnsafePath without probing
	// through the symlink.
	if fp.Diff.New.Present {
		beyond, bErr := pathIsBeyondSymlink(ctx, src, opts.TargetProfile, removedSymlinks, keptSymlinks, fp.Diff.New.Path)
		if bErr != nil {
			return PathOutcome{}, nil, bErr
		}
		if beyond {
			return PathOutcome{}, nil, &UnsafePathError{
				Path:         fp.Diff.New.Path,
				PatchOrdinal: ord,
				Mode:         fp.Diff.New.Mode,
				Reason:       "affected file is beyond a symbolic link",
			}
		}
	}

	// Destination occupation check for creations, renames, copies, and cross-path edits.
	directToThreeWay := false
	if fp.Diff.New.Present && (!fp.Diff.Old.Present || isRename || isCopy || fp.Diff.Old.Path != fp.Diff.New.Path) {
		newName := fp.Diff.New.Path
		okIfExists := false
		if entry, ok := patchedPaths[newName]; ok && (entry.state == patchPathWasDeleted || entry.state == patchPathToBeDeleted) {
			okIfExists = true
		}
		occupiedCond, occupiedReason, occErr := checkDestinationAvailable(
			ctx,
			src,
			newName,
			okIfExists,
			hasIndexView,
			removedSymlinks,
			keptSymlinks,
			opts,
		)
		if occErr != nil {
			return PathOutcome{}, nil, occErr
		}
		if occupiedCond != "" {
			if opts.ThreeWay.Policy == ThreeWayFirst {
				directToThreeWay = true
			} else {
				return PathOutcome{}, []PathFailure{{
					Path:         newName,
					PatchOrdinal: ord,
					Condition:    occupiedCond,
					Reason:       occupiedReason,
				}}, nil
			}
		}
	}

	if fp.Diff.Old.Present && fp.Diff.New.Present {
		if !sameModeFileType(fp.Diff.Old.Mode, fp.Diff.New.Mode) {
			return PathOutcome{}, []PathFailure{{
				Path:         fp.Diff.New.Path,
				PatchOrdinal: ord,
				Condition:    ConditionModeMismatch,
				Reason:       fmt.Sprintf("new mode %06o of %q does not match file type of old mode %06o", uint32(fp.Diff.New.Mode), fp.Diff.New.Path, uint32(fp.Diff.Old.Mode)),
			}}, nil
		}
	}

	targetMode := fp.Diff.New.Mode
	if !fp.Diff.New.Present {
		targetMode = fp.Diff.Old.Mode
	}

	outcome := PathOutcome{
		PatchOrdinal: ord,
		Status:       fp.Diff.Status,
		OldPath:      fp.Diff.Old.Path,
		NewPath:      fp.Diff.New.Path,
		OldPresent:   fp.Diff.Old.Present,
		NewPresent:   fp.Diff.New.Present,
		OldMode:      fp.Diff.Old.Mode,
		NewMode:      fp.Diff.New.Mode,
		ModeWarning:  modeWarning,
		IntentToAdd:  opts.IntentToAdd && opts.TargetProfile == TargetFiles && hasIndexView && !fp.Diff.Old.Present && fp.Diff.New.Present,
	}

	// Handle file-only gitlink without index: ignore gitlink commit hunks.
	if submoduleWithoutIndex {
		if fp.Diff.New.Present {
			outcome.HasResultContent = true
			outcome.ResultContent = []byte{}
			if fp.Diff.New.ID.IsSet() {
				outcome.ResultGitlinkID = fp.Diff.New.ID
			} else if format.Valid() && len(fp.NewAbbrev) == format.HexSize() {
				if gid, gErr := object.ParseID(format, fp.NewAbbrev); gErr == nil {
					outcome.ResultGitlinkID = gid
				}
			}
		}
		recordPatchedPath(patchedPaths, fp, outcome)
		return outcome, nil, nil
	}

	if !fp.IsBinary && opts.WhitespaceAction != WhitespaceNowarn {
		probeRes, _ := applyTextFragments(effPath, ord, preimageBytes, fp.Hunks, sf.origOrdinals, targetMode, wsRule, opts, false)
		outcome.WhitespaceFindings = probeRes.whitespaceFindings
	}

	loadThreeWayOurs := func() ([]byte, *PathFailure, error) {
		if fp.Diff.Old.Present {
			return preimageBytes, nil, nil
		}
		// Occupied-destination creation under ThreeWayFirst: load existing target bytes at New.Path.
		curBytes, _, _, _, fail, lErr := loadExistingNewTargetForThreeWay(ctx, src, fp, ord, format, hasIndexView, opts)
		return curBytes, fail, lErr
	}

	applyDirect := func() ([]PathFailure, bool) {
		if fp.IsBinary {
			bOut, cond, reason, okBin := applyBinaryPatchContent(effPath, preimageBytes, fp, format)
			if !okBin {
				return []PathFailure{{
					Path:         effPath,
					PatchOrdinal: ord,
					Condition:    cond,
					Reason:       reason,
				}}, false
			}
			outcome.HasResultContent = fp.Diff.New.Present
			if fp.Diff.New.Present {
				outcome.ResultContent = bOut
			}
			if !fp.Diff.New.Present && len(bOut) != 0 {
				return []PathFailure{{
					Path:         effPath,
					PatchOrdinal: ord,
					Condition:    ConditionRemovalLeavesContent,
					Reason:       "removal patch leaves file contents",
				}}, false
			}
			return nil, true
		}

		fragRes, okFrag := applyTextFragments(effPath, ord, preimageBytes, fp.Hunks, sf.origOrdinals, targetMode, wsRule, opts, false)
		outcome.WhitespaceFindings = fragRes.whitespaceFindings
		outcome.FixedWhitespace = fragRes.fixedWhitespace
		outcome.Hunks = fragRes.hunkOutcomes
		outcome.RejectedHunks = fragRes.rejectedHunks
		if !okFrag {
			return []PathFailure{{
				Path:         effPath,
				PatchOrdinal: ord,
				HunkOrdinal:  fragRes.failedHunkOrd,
				Condition:    fragRes.failedCondition,
				Reason:       fragRes.failedReason,
			}}, false
		}
		if !fp.Diff.New.Present && len(fragRes.content) != 0 {
			return []PathFailure{{
				Path:         effPath,
				PatchOrdinal: ord,
				Condition:    ConditionRemovalLeavesContent,
				Reason:       "removal patch leaves file contents",
			}}, false
		}
		if fp.Diff.New.Present {
			outcome.HasResultContent = true
			outcome.ResultContent = fragRes.content
			if fp.Diff.New.Mode == object.ModeGitlink {
				gid, okGID := parseSubprojectCommitLine(fragRes.content, format)
				if !okGID {
					return []PathFailure{{
						Path:         effPath,
						PatchOrdinal: ord,
						Condition:    ConditionSubmoduleMismatch,
						Reason:       fmt.Sprintf("corrupt gitlink postimage for %q", effPath),
					}}, false
				}
				outcome.ResultGitlinkID = gid
			}
		}
		return nil, true
	}

	switch opts.ThreeWay.Policy {
	case ThreeWayNone:
		if fails, ok := applyDirect(); !ok {
			return outcome, fails, nil
		}

	case ThreeWayFirst:
		oursBytes, oursFail, oursErr := loadThreeWayOurs()
		if oursErr != nil {
			return outcome, nil, oursErr
		}
		if oursFail != nil {
			if directToThreeWay {
				return outcome, []PathFailure{*oursFail}, nil
			}
			if fails, ok := applyDirect(); !ok {
				return outcome, fails, nil
			}
			break
		}
		tw := runThreeWayAttempt(ctx, objs, fp, sf.origOrdinals, ord, oursBytes, targetMode, wsRule, format, directToThreeWay, opts)
		if tw.fatalErr != nil {
			return outcome, nil, tw.fatalErr
		}
		if tw.whitespaceRefused {
			outcome.WhitespaceFindings = tw.wsFindings
			return outcome, []PathFailure{{
				Path:         effPath,
				PatchOrdinal: ord,
				Condition:    ConditionWhitespaceError,
				Reason:       tw.reason,
			}}, nil
		}
		if tw.skipped || tw.unavailable {
			if directToThreeWay {
				if tw.mergeErr != nil {
					return outcome, nil, tw.mergeErr
				}
				cond := tw.condition
				if cond == "" {
					cond = ConditionThreeWayUnavailable
				}
				return outcome, []PathFailure{{
					Path:         effPath,
					PatchOrdinal: ord,
					Condition:    cond,
					Reason:       tw.reason,
				}}, nil
			}
			if fails, ok := applyDirect(); !ok {
				return outcome, fails, nil
			}
		} else {
			outcome.WhitespaceFindings = tw.wsFindings
			outcome.FixedWhitespace = tw.fixedWS
			outcome.ThreeWay = tw.stages
			outcome.HasResultContent = tw.hasResultContent
			outcome.ResultContent = tw.resultContent
		}

	case ThreeWayFallbackAfterFailure:
		directFails, okDirect := applyDirect()
		if !okDirect {
			tw := runThreeWayAttempt(ctx, objs, fp, sf.origOrdinals, ord, preimageBytes, targetMode, wsRule, format, false, opts)
			if tw.fatalErr != nil {
				return outcome, nil, tw.fatalErr
			}
			if tw.whitespaceRefused {
				outcome.WhitespaceFindings = tw.wsFindings
				return outcome, []PathFailure{{
					Path:         effPath,
					PatchOrdinal: ord,
					Condition:    ConditionWhitespaceError,
					Reason:       tw.reason,
				}}, nil
			}
			if tw.skipped || tw.unavailable {
				if tw.mergeErr != nil {
					return outcome, nil, tw.mergeErr
				}
				if tw.unavailable && tw.condition == ConditionThreeWayUnavailable {
					return outcome, []PathFailure{{
						Path:         effPath,
						PatchOrdinal: ord,
						Condition:    ConditionThreeWayUnavailable,
						Reason:       tw.reason,
					}}, nil
				}
				return outcome, directFails, nil
			}
			outcome.Hunks = nil
			outcome.RejectedHunks = nil
			outcome.WhitespaceFindings = tw.wsFindings
			outcome.FixedWhitespace = tw.fixedWS
			outcome.ThreeWay = tw.stages
			outcome.HasResultContent = tw.hasResultContent
			outcome.ResultContent = tw.resultContent
		}
	}

	// Expected postimage verification.
	if len(opts.ExpectedPostimages) > 0 && outcome.NewPresent {
		if expBytes, hasExp := opts.ExpectedPostimages[outcome.NewPath]; hasExp {
			if !outcome.HasResultContent || !bytes.Equal(outcome.ResultContent, expBytes) {
				return outcome, []PathFailure{{
					Path:         outcome.NewPath,
					PatchOrdinal: ord,
					Condition:    ConditionExpectedPostimageMismatch,
					Reason:       fmt.Sprintf("computed postimage for %q does not match required expected postimage", outcome.NewPath),
				}}, nil
			}
		}
	}

	recordPatchedPath(patchedPaths, fp, outcome)
	return outcome, nil, nil
}

func recordPatchedPath(patchedPaths map[string]patchPathEntry, fp FilePatch, outcome PathOutcome) {
	if outcome.NewPresent {
		patchedPaths[outcome.NewPath] = patchPathEntry{
			state:   patchPathModified,
			mode:    outcome.NewMode,
			content: bytes.Clone(outcome.ResultContent),
			gitlink: outcome.ResultGitlinkID,
		}
	}
	if !outcome.NewPresent || fp.Diff.Status == diff.StatusRenamed || (outcome.OldPresent && fp.Diff.Status != diff.StatusCopied && outcome.OldPath != outcome.NewPath) {
		patchedPaths[outcome.OldPath] = patchPathEntry{
			state: patchPathWasDeleted,
		}
	}
}

func canPromoteTraditionalToNew(fp FilePatch) bool {
	if fp.PreservedWire == nil || !fp.PreservedWire.TraditionalUnified {
		return false
	}
	if !fp.Diff.Old.Present || !fp.Diff.New.Present {
		return false
	}
	if len(fp.Hunks) != 1 {
		return false
	}
	return fp.Hunks[0].OldCount == 0
}

func loadOldTargetEntry(
	ctx context.Context,
	src TargetSource,
	fp FilePatch,
	ord int,
	format object.Format,
	hasIndexView bool,
	opts ApplyOptions,
) (content []byte, mode object.Mode, subNoIdx bool, promoteNew bool, fail *PathFailure, fatalErr error) {
	_ = hasIndexView
	oldName := fp.Diff.Old.Path
	switch opts.TargetProfile {
	case TargetCached:
		idxEntry, err := src.LookupTarget(ctx, TargetViewIndex, oldName)
		if err != nil {
			return nil, 0, false, false, nil, err
		}
		if !idxEntry.Present || idxEntry.IntentToAdd || idxEntry.Mode == object.ModeDir {
			if canPromoteTraditionalToNew(fp) {
				return nil, 0, false, true, nil, nil
			}
			return nil, 0, false, false, &PathFailure{
				Path:         oldName,
				PatchOrdinal: ord,
				Condition:    ConditionPreimageMissing,
				Reason:       fmt.Sprintf("%q does not exist in index", oldName),
			}, nil
		}
		return extractEntryBytes(idxEntry, format), idxEntry.Mode, false, false, nil, nil

	case TargetIndexAndFiles:
		idxEntry, err := src.LookupTarget(ctx, TargetViewIndex, oldName)
		if err != nil {
			return nil, 0, false, false, nil, err
		}
		if !idxEntry.Present || idxEntry.IntentToAdd || idxEntry.Mode == object.ModeDir {
			if canPromoteTraditionalToNew(fp) {
				return nil, 0, false, true, nil, nil
			}
			return nil, 0, false, false, &PathFailure{
				Path:         oldName,
				PatchOrdinal: ord,
				Condition:    ConditionPreimageMissing,
				Reason:       fmt.Sprintf("%q does not exist in index", oldName),
			}, nil
		}
		workEntry, wErr := src.LookupTarget(ctx, TargetViewWorking, oldName)
		if wErr != nil {
			return nil, 0, false, false, nil, wErr
		}
		if !entriesAgreeIndexAndWorking(idxEntry, workEntry, opts.TrustExecutableBit) {
			return nil, 0, false, false, &PathFailure{
				Path:         oldName,
				PatchOrdinal: ord,
				Condition:    ConditionIndexMismatch,
				Reason:       fmt.Sprintf("%q does not match index", oldName),
			}, nil
		}
		return extractEntryBytes(idxEntry, format), idxEntry.Mode, false, false, nil, nil

	default: // TargetFiles
		if fp.Diff.Old.Mode == object.ModeGitlink {
			workEntry, err := src.LookupTarget(ctx, TargetViewWorking, oldName)
			if err != nil {
				return nil, 0, false, false, nil, err
			}
			if !workEntry.Present || (workEntry.Mode != object.ModeDir && workEntry.Mode != object.ModeGitlink) {
				return nil, 0, false, false, &PathFailure{
					Path:         oldName,
					PatchOrdinal: ord,
					Condition:    ConditionPreimageMissing,
					Reason:       fmt.Sprintf("submodule directory %q is not present", oldName),
				}, nil
			}
			if workEntry.Mode == object.ModeGitlink {
				return extractEntryBytes(workEntry, format), object.ModeGitlink, false, false, nil, nil
			}
			return nil, workEntry.Mode, true, false, nil, nil
		}

		workEntry, err := src.LookupTarget(ctx, TargetViewWorking, oldName)
		if err != nil {
			return nil, 0, false, false, nil, err
		}
		if !workEntry.Present || workEntry.Mode == object.ModeDir {
			if canPromoteTraditionalToNew(fp) {
				return nil, 0, false, true, nil, nil
			}
			return nil, 0, false, false, &PathFailure{
				Path:         oldName,
				PatchOrdinal: ord,
				Condition:    ConditionPreimageMissing,
				Reason:       fmt.Sprintf("%q does not exist in target", oldName),
			}, nil
		}
		effMode := workEntry.Mode
		if !opts.TrustExecutableBit && (effMode == object.ModeRegular || effMode == object.ModeExecutable) {
			if fp.Diff.Old.Mode == object.ModeRegular || fp.Diff.Old.Mode == object.ModeExecutable {
				effMode = fp.Diff.Old.Mode
			}
		}
		rawBytes := extractEntryBytes(workEntry, format)
		// Inbound conversion for regular files when configured and patch old side has
		// no CRLF.
		if opts.InboundConverter != nil && !fp.IsBinary &&
			(effMode == object.ModeRegular || effMode == object.ModeExecutable) &&
			!hunkHasCRLFInOld(fp.Hunks) {
			conv, changed, cErr := opts.InboundConverter.ConvertToGit(ctx, oldName, rawBytes)
			if cErr != nil {
				return nil, 0, false, false, nil, cErr
			}
			if changed {
				rawBytes = conv
			}
		}
		return rawBytes, effMode, false, false, nil, nil
	}
}

func loadExistingNewTargetForThreeWay(
	ctx context.Context,
	src TargetSource,
	fp FilePatch,
	ord int,
	format object.Format,
	hasIndexView bool,
	opts ApplyOptions,
) ([]byte, object.Mode, bool, bool, *PathFailure, error) {
	probe := fp
	probe.Diff.Old = diff.Side{
		Present: true,
		Path:    fp.Diff.New.Path,
		Mode:    fp.Diff.New.Mode,
	}
	return loadOldTargetEntry(ctx, src, probe, ord, format, hasIndexView, opts)
}

func extractEntryBytes(entry TargetEntry, format object.Format) []byte {
	if entry.Mode == object.ModeGitlink {
		id := entry.ID
		if !id.IsSet() {
			id = nullObjectID(format)
		}
		return []byte(fmt.Sprintf("Subproject commit %s\n", id.String()))
	}
	return bytes.Clone(entry.Content)
}

func checkDestinationAvailable(
	ctx context.Context,
	src TargetSource,
	newName string,
	okIfExists bool,
	hasIndexView bool,
	removedSymlinks, keptSymlinks map[string]bool,
	opts ApplyOptions,
) (ApplyFailureCondition, string, error) {
	checkIndex := opts.TargetProfile == TargetCached || opts.TargetProfile == TargetIndexAndFiles
	if checkIndex && (!okIfExists || opts.TargetProfile != TargetCached) && hasIndexView {
		idxEntry, err := src.LookupTarget(ctx, TargetViewIndex, newName)
		if err != nil {
			return "", "", err
		}
		if idxEntry.Present && idxEntry.Mode != object.ModeDir {
			if !okIfExists && !idxEntry.IntentToAdd {
				return ConditionTargetExists, fmt.Sprintf("%q already exists in index", newName), nil
			}
			if opts.TargetProfile != TargetCached && idxEntry.IntentToAdd {
				return ConditionIndexMismatch, fmt.Sprintf("%q has intent-to-add entry in index and does not match working tree", newName), nil
			}
		}
	}
	if opts.TargetProfile == TargetCached {
		return "", "", nil
	}

	workEntry, err := src.LookupTarget(ctx, TargetViewWorking, newName)
	if err != nil {
		return "", "", err
	}
	if workEntry.Present {
		if workEntry.Mode == object.ModeDir || okIfExists {
			return "", "", nil
		}
		// Only ignore an existing working-tree entry when it was seen through a
		// leading working-tree symlink that is being removed by this patchset.
		beyondRemoved, bErr := hasRemovedLeadingSymlinkInWorking(ctx, src, removedSymlinks, keptSymlinks, newName)
		if bErr != nil {
			return "", "", bErr
		}
		if beyondRemoved {
			return "", "", nil
		}
		return ConditionTargetExists, fmt.Sprintf("%q already exists in working tree", newName), nil
	}
	return "", "", nil
}

func hasRemovedLeadingSymlinkInWorking(ctx context.Context, src TargetSource, removedSymlinks, keptSymlinks map[string]bool, path string) (bool, error) {
	cur := path
	for {
		sl := strings.LastIndexByte(cur, '/')
		if sl <= 0 {
			return false, nil
		}
		cur = cur[:sl]
		if !removedSymlinks[cur] || keptSymlinks[cur] {
			continue
		}
		e, err := src.LookupTarget(ctx, TargetViewWorking, cur)
		if err != nil {
			return false, err
		}
		if e.Present && e.Mode == object.ModeSymlink {
			return true, nil
		}
	}
}
