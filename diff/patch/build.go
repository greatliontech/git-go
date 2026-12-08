package patch

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
)

// TempFileCleaner removes temporary files created by an external program
// adapter on completion, error, or cancellation, returning any paths whose
// removal failed alongside the cleanup error.
type TempFileCleaner interface {
	CleanupTempFiles() (retainedPaths []string, err error)
}

// TempFileCleanerFunc adapts a function to TempFileCleaner.
type TempFileCleanerFunc func() ([]string, error)

// CleanupTempFiles calls f(), or returns (nil, nil) when f is nil.
func (f TempFileCleanerFunc) CleanupTempFiles() ([]string, error) {
	if f == nil {
		return nil, nil
	}
	return f()
}

// FormatSubmoduleShort formats the synthetic short submodule content line
// "Subproject commit <id>[-dirty]\n" for a gitlink entry.
func FormatSubmoduleShort(id object.ID, dirty bool) []byte {
	if dirty {
		return []byte("Subproject commit " + id.String() + "-dirty\n")
	}
	return []byte("Subproject commit " + id.String() + "\n")
}

// BuildOptions configures structured Patch construction from ordered
// diff.TreeDifference items without consulting ambient configuration. Zero
// values represent literal zero/off states; use DefaultBuildOptions for
// standard defaults.
type BuildOptions struct {
	Source              diff.ContentSource
	Content             content.Options
	Render              RenderOptions
	SubmoduleMode       SubmoduleMode
	OldDirtySubmodules  map[string]bool
	NewDirtySubmodules  map[string]bool
	WorktreeOldSide     bool
	WorktreeNewSide     bool
	InboundConverter    diff.InboundConverter
	DetectionPolicyName string
	TempCleaner         TempFileCleaner
}

// DefaultBuildOptions returns BuildOptions populated with default content,
// rendering, and short-submodule settings.
func DefaultBuildOptions() BuildOptions {
	return BuildOptions{
		Content:       content.DefaultOptions(),
		Render:        DefaultRenderOptions(),
		SubmoduleMode: SubmoduleShort,
	}
}

type resolvedBuildConfig struct {
	render      resolvedRenderConfig
	submodule   SubmoduleMode
	algorithm   string
	context     int
	interHunk   int
	indentHeur  bool
	whitespace  lines.WhitespaceFlags
	funcContext bool
}

func validateAndResolveBuildOptions(ctx context.Context, diffs []diff.TreeDifference, opts BuildOptions) (resolvedBuildConfig, error) {
	if opts.SubmoduleMode != "" && opts.SubmoduleMode != SubmoduleShort {
		return resolvedBuildConfig{}, &InvalidPatchOptionsError{
			Option: "SubmoduleMode",
			Role:   "submodule",
			Value:  string(opts.SubmoduleMode),
			Reason: fmt.Sprintf("unsupported core submodule mode %q (only %q is supported in core)", opts.SubmoduleMode, SubmoduleShort),
		}
	}

	renderCfg, err := resolveRenderOptions(opts.Render)
	if err != nil {
		return resolvedBuildConfig{}, err
	}

	if _, err := content.ValidateContentWalkInput(ctx, diffs, opts.Content, opts.Source, renderCfg.format, true); err != nil {
		var walkValErr *content.WalkValidationError
		if errors.As(err, &walkValErr) {
			return resolvedBuildConfig{}, &InvalidPatchOptionsError{
				Option: walkValErr.Option,
				Role:   walkValErr.Role,
				Value:  walkValErr.Value,
				Reason: walkValErr.Reason,
				Cause:  walkValErr.Cause,
			}
		}
		return resolvedBuildConfig{}, err
	}

	for _, d := range diffs {
		if d.Score.Provenance != diff.ScoreProvenanceNone || d.Score.Scheme != "" {
			if _, err := validatePatchScoreConversion(d.Score, renderCfg.scoreConverter); err != nil {
				return resolvedBuildConfig{}, err
			}
		}
	}

	_, algName := content.ResolveEffectiveAlgorithm(opts.Content.Lines.Algorithm, nil, opts.Content.ConfiguredAlgorithm)

	return resolvedBuildConfig{
		render:      renderCfg,
		submodule:   SubmoduleShort,
		algorithm:   algName,
		context:     opts.Content.Lines.ContextLines,
		interHunk:   opts.Content.Lines.InterHunkContextLines,
		indentHeur:  opts.Content.Lines.IndentHeuristic,
		whitespace:  opts.Content.Lines.Whitespace,
		funcContext: opts.Content.Lines.FunctionContext,
	}, nil
}

func validatePatchScoreConversion(score diff.Score, converter diff.ScoreConverter) (int, error) {
	converted, err := diff.ConvertToGitScore(score, converter)
	if err != nil {
		var invCmp *diff.InvalidComparisonOptionsError
		if errors.As(err, &invCmp) {
			return 0, &InvalidPatchOptionsError{
				Option: invCmp.Option,
				Role:   "score_conversion",
				Value:  invCmp.Value,
				Reason: invCmp.Reason,
			}
		}
		return 0, err
	}
	if converted.Value < 0 || converted.Value > diff.MaxGitScore {
		return 0, &InvalidPatchOptionsError{
			Option: "Score",
			Role:   "score_conversion",
			Value:  fmt.Sprintf("%d", converted.Value),
			Reason: "score must be in 0..60000",
		}
	}
	return (converted.Value * 100) / diff.MaxGitScore, nil
}

// Build constructs a structured Patch from ordered diff.TreeDifference items
// without rerunning tree comparison or rename/copy detection and without
// consulting ambient configuration.
func Build(ctx context.Context, diffs []diff.TreeDifference, opts BuildOptions) (retPatch Patch, retErr error) {
	if ctx == nil {
		panic("patch: nil context.Context in Build is misuse")
	}
	if opts.TempCleaner != nil {
		defer func() {
			retained, cleanErr := opts.TempCleaner.CleanupTempFiles()
			if cleanErr != nil {
				sfErr := &StorageFailureError{
					Operation: "cleanup_tempfiles",
					Paths:     retained,
					Reason:    "failed to remove adapter temporary files",
					Cause:     cleanErr,
				}
				if retErr == nil {
					retPatch = Patch{}
					retErr = sfErr
				} else {
					retErr = errors.Join(retErr, sfErr)
				}
			}
		}()
	}

	cfg, err := validateAndResolveBuildOptions(ctx, diffs, opts)
	if err != nil {
		return Patch{}, err
	}
	if err := ctx.Err(); err != nil {
		return Patch{}, err
	}

	var filePatches []FilePatch
	overallRecon := ReconstructionByteExact
	overallSuppressed := 0
	anyTextconv := false
	anyInbound := false

	for _, td := range diffs {
		if err := ctx.Err(); err != nil {
			return Patch{}, err
		}
		if td.Status == diff.StatusUnknown {
			continue
		}

		fp, err := buildOneFilePatch(ctx, td, opts, cfg)
		if err != nil {
			return Patch{}, err
		}
		overallSuppressed += fp.Stage.SuppressedEdits
		if fp.Stage.TextConverted {
			anyTextconv = true
		}
		if fp.Stage.InboundConverted {
			anyInbound = true
		}
		if fp.Reconstruction == ReconstructionReviewOnly {
			overallRecon = ReconstructionReviewOnly
		} else if fp.Reconstruction == ReconstructionLossyOrNormalized && overallRecon == ReconstructionByteExact {
			overallRecon = ReconstructionLossyOrNormalized
		}
		filePatches = append(filePatches, fp)
	}

	resolvedFmt := cfg.render.format
	if !resolvedFmt.Valid() {
		for _, fp := range filePatches {
			if fp.Diff.Old.ID.Format().Valid() {
				resolvedFmt = fp.Diff.Old.ID.Format()
				break
			}
			if fp.Diff.New.ID.Format().Valid() {
				resolvedFmt = fp.Diff.New.ID.Format()
				break
			}
		}
	}

	patchAlgName := cfg.algorithm
	if len(filePatches) > 0 {
		uniform := filePatches[0].Stage.AlgorithmName
		for _, fp := range filePatches[1:] {
			if fp.Stage.AlgorithmName != uniform {
				uniform = cfg.algorithm
				break
			}
		}
		patchAlgName = uniform
	}

	stage := StageProvenance{
		Available:             true,
		AlgorithmName:         patchAlgName,
		Whitespace:            cfg.whitespace,
		IndentHeuristic:       cfg.indentHeur,
		ContextLines:          cfg.context,
		InterHunkContextLines: cfg.interHunk,
		FunctionContext:       cfg.funcContext,
		SuppressedEdits:       overallSuppressed,
		DetectionPolicy:       opts.DetectionPolicyName,
		ScoreScheme:           diff.SchemeGit60000,
		TextConverted:         anyTextconv,
		InboundConverted:      anyInbound,
	}

	resolvedOpts := ResolvedPatchOptions{
		Known:                 true,
		SrcPrefix:             cfg.render.srcPrefix,
		DstPrefix:             cfg.render.dstPrefix,
		RelativePrefix:        cfg.render.relativePrefix,
		QuotePath:             cfg.render.quotePath,
		SuppressBlankEmpty:    cfg.render.suppressBlankEmpty,
		FullIndex:             cfg.render.fullIndex,
		BinaryPayload:         cfg.render.binaryPayload,
		CompressionLevel:      cfg.render.compressionLevel,
		SubmoduleMode:         cfg.submodule,
		AlgorithmName:         cfg.algorithm,
		Whitespace:            cfg.whitespace,
		IndentHeuristic:       cfg.indentHeur,
		ContextLines:          cfg.context,
		InterHunkContextLines: cfg.interHunk,
		FunctionContext:       cfg.funcContext,
		DefaultAbbrevLen:      cfg.render.abbrevLen,
	}

	return Patch{
		Files:           filePatches,
		Format:          resolvedFmt,
		OptionsKnown:    true,
		ResolvedOptions: resolvedOpts,
		Stage:           stage,
		Reconstruction:  overallRecon,
	}, nil
}

func buildOneFilePatch(
	ctx context.Context,
	td diff.TreeDifference,
	opts BuildOptions,
	cfg resolvedBuildConfig,
) (FilePatch, error) {
	if err := ctx.Err(); err != nil {
		return FilePatch{}, err
	}

	// Type changes between regular/executable file, symlink, and submodule split
	// into a deletion section followed by an addition section at the same path
	// while retaining single type-change provenance on the parent FilePatch.
	if td.Status == diff.StatusTypeChanged &&
		td.Old.Present && td.New.Present &&
		!diff.SameInterpretedFileType(td.Old.Mode, td.New.Mode) {
		delDiff := diff.TreeDifference{
			Status: diff.StatusDeleted,
			Old:    td.Old,
			New:    diff.Side{Present: false, Path: td.New.Path},
		}
		addDiff := diff.TreeDifference{
			Status: diff.StatusAdded,
			Old:    diff.Side{Present: false, Path: td.Old.Path},
			New:    td.New,
		}
		delHalf, err := buildSingleSectionPatch(ctx, delDiff, opts, cfg)
		if err != nil {
			return FilePatch{}, err
		}
		addHalf, err := buildSingleSectionPatch(ctx, addDiff, opts, cfg)
		if err != nil {
			return FilePatch{}, err
		}

		recon := ReconstructionByteExact
		if delHalf.Reconstruction != ReconstructionByteExact || addHalf.Reconstruction != ReconstructionByteExact {
			recon = ReconstructionLossyOrNormalized
		}
		if delHalf.Reconstruction == ReconstructionReviewOnly || addHalf.Reconstruction == ReconstructionReviewOnly {
			recon = ReconstructionReviewOnly
		}

		stage := delHalf.Stage
		stage.SuppressedEdits += addHalf.Stage.SuppressedEdits
		stage.TextConverted = delHalf.Stage.TextConverted || addHalf.Stage.TextConverted
		stage.InboundConverted = delHalf.Stage.InboundConverted || addHalf.Stage.InboundConverted
		stage.OldDriverName = delHalf.Stage.OldDriverName
		stage.NewDriverName = addHalf.Stage.NewDriverName

		return FilePatch{
			Diff:            td,
			Stage:           stage,
			Reconstruction:  recon,
			TypeChangeSplit: true,
			SplitHalves:     []FilePatch{delHalf, addHalf},
			OldAbbrev:       delHalf.OldAbbrev,
			NewAbbrev:       addHalf.NewAbbrev,
			OldAbbrevLen:    delHalf.OldAbbrevLen,
			NewAbbrevLen:    addHalf.NewAbbrevLen,
		}, nil
	}

	return buildSingleSectionPatch(ctx, td, opts, cfg)
}

func buildSingleSectionPatch(
	ctx context.Context,
	td diff.TreeDifference,
	opts BuildOptions,
	cfg resolvedBuildConfig,
) (FilePatch, error) {
	if err := ctx.Err(); err != nil {
		return FilePatch{}, err
	}

	// Resolve profiles for old and new paths: the primary driver path is Old.Path
	// when the old side is present, or New.Path when the old side is absent on an
	// addition.
	attrPath := td.Old.Path
	if !td.Old.Present || attrPath == "" {
		attrPath = td.New.Path
	}
	oldPath := td.Old.Path
	if !td.Old.Present || oldPath == "" {
		oldPath = attrPath
	}
	newPath := td.New.Path
	if !td.New.Present || newPath == "" {
		newPath = attrPath
	}

	attrProf, err := content.ResolveSideProfile(ctx, opts.Content.Profiles, attrPath)
	if err != nil {
		return FilePatch{}, err
	}
	oldProf := attrProf
	if oldPath != attrPath {
		oldProf, err = content.ResolveSideProfile(ctx, opts.Content.Profiles, oldPath)
		if err != nil {
			return FilePatch{}, err
		}
	}
	newProf := attrProf
	if newPath != attrPath {
		newProf, err = content.ResolveSideProfile(ctx, opts.Content.Profiles, newPath)
		if err != nil {
			return FilePatch{}, err
		}
	}
	effAlg, effAlgName := content.ResolveEffectiveAlgorithm(
		opts.Content.Lines.Algorithm,
		attrProf.Algorithm,
		opts.Content.ConfiguredAlgorithm,
	)

	// Resolve ID abbreviations for index header & options-data.
	fmtUse := cfg.render.format
	if !fmtUse.Valid() {
		if td.Old.ID.Format().Valid() {
			fmtUse = td.Old.ID.Format()
		} else if td.New.ID.Format().Valid() {
			fmtUse = td.New.ID.Format()
		}
	}

	oldAbbrev, newAbbrev, err := resolvePairAbbrev(ctx, td, cfg.render, false, fmtUse)
	if err != nil {
		return FilePatch{}, err
	}

	// Check for rewrite score on StatusModified or StatusBroken.
	isRewrite := (td.Status == diff.StatusModified || td.Status == diff.StatusBroken) &&
		(td.Score.Value > 0 || td.Score.Provenance != diff.ScoreProvenanceNone)
	rewritePct := 0
	if isRewrite {
		rewritePct, err = validatePatchScoreConversion(td.Score, cfg.render.scoreConverter)
		if err != nil {
			return FilePatch{}, err
		}
	}

	// Check if this is an unmerged entry ('U'): no content hunks.
	if td.Status == diff.StatusUnmerged {
		return FilePatch{
			Diff:           td,
			Reconstruction: ReconstructionReviewOnly,
			Stage: StageProvenance{
				Available:       true,
				AlgorithmName:   effAlgName,
				Whitespace:      cfg.whitespace,
				IndentHeuristic: cfg.indentHeur,
				ContextLines:    cfg.context,
				DetectionPolicy: opts.DetectionPolicyName,
				ScoreScheme:     effectiveScoreScheme(td.Score),
				DriverName:      attrProf.Name,
				OldDriverName:   oldProf.Name,
				NewDriverName:   newProf.Name,
			},
		}, nil
	}

	// Check if both sides have identical non-zero object IDs and neither side is a
	// dirty submodule: metadata-only change (e.g., mode change or exact
	// rename/copy) carries empty text hunks without reading blob content.
	oldDirty := td.Old.Present && td.Old.Mode == object.ModeGitlink && opts.OldDirtySubmodules[td.Old.Path]
	newDirty := td.New.Present && td.New.Mode == object.ModeGitlink && opts.NewDirtySubmodules[td.New.Path]
	if td.Old.Present && td.New.Present &&
		td.Old.ID.IsSet() && !td.Old.ID.IsAbsent() && td.Old.ID == td.New.ID &&
		!oldDirty && !newDirty && !isRewrite {
		return FilePatch{
			Diff:              td,
			Reconstruction:    ReconstructionByteExact,
			OldDirtySubmodule: oldDirty,
			NewDirtySubmodule: newDirty,
			OldAbbrev:         oldAbbrev,
			NewAbbrev:         newAbbrev,
			OldAbbrevLen:      len(oldAbbrev),
			NewAbbrevLen:      len(newAbbrev),
			Stage: StageProvenance{
				Available:             true,
				AlgorithmName:         effAlgName,
				Whitespace:            cfg.whitespace,
				IndentHeuristic:       cfg.indentHeur,
				ContextLines:          cfg.context,
				InterHunkContextLines: cfg.interHunk,
				FunctionContext:       cfg.funcContext,
				DetectionPolicy:       opts.DetectionPolicyName,
				ScoreScheme:           effectiveScoreScheme(td.Score),
				DriverName:            attrProf.Name,
				OldDriverName:         oldProf.Name,
				NewDriverName:         newProf.Name,
			},
		}, nil
	}

	// Acquire and classify old and new side content (handling submodules,
	// symlinks, worktree inbound conversion, textconv, and binary classification).
	oldLoaded, err := loadPatchSide(ctx, false, td.Old, oldProf, oldDirty, cfg.render.binaryPayload, opts)
	if err != nil {
		return FilePatch{}, err
	}
	newLoaded, err := loadPatchSide(ctx, true, td.New, newProf, newDirty, cfg.render.binaryPayload, opts)
	if err != nil {
		return FilePatch{}, err
	}

	isBinary := oldLoaded.IsBinary || newLoaded.IsBinary
	textConverted := oldLoaded.TextConverted || newLoaded.TextConverted
	inboundConverted := oldLoaded.InboundConverted || newLoaded.InboundConverted

	stage := StageProvenance{
		Available:             true,
		AlgorithmName:         effAlgName,
		Whitespace:            cfg.whitespace,
		IndentHeuristic:       cfg.indentHeur,
		ContextLines:          cfg.context,
		InterHunkContextLines: cfg.interHunk,
		FunctionContext:       cfg.funcContext,
		DetectionPolicy:       opts.DetectionPolicyName,
		ScoreScheme:           effectiveScoreScheme(td.Score),
		DriverName:            attrProf.Name,
		OldDriverName:         oldProf.Name,
		NewDriverName:         newProf.Name,
		TextConverted:         textConverted,
		InboundConverted:      inboundConverted,
	}

	if isBinary {
		// Under --binary, index lines on binary sections use full-width IDs.
		if cfg.render.binaryPayload {
			oldAbbrev, newAbbrev, err = resolvePairAbbrev(ctx, td, cfg.render, true, fmtUse)
			if err != nil {
				return FilePatch{}, err
			}
		}
		fp := FilePatch{
			Diff:                        td,
			Stage:                       stage,
			IsBinary:                    true,
			OldSize:                     oldLoaded.Size,
			NewSize:                     newLoaded.Size,
			HasSizes:                    true,
			IsRewrite:                   isRewrite,
			RewriteDissimilarityPercent: rewritePct,
			OldAbbrev:                   oldAbbrev,
			NewAbbrev:                   newAbbrev,
			OldAbbrevLen:                len(oldAbbrev),
			NewAbbrevLen:                len(newAbbrev),
		}
		if cfg.render.binaryPayload {
			oldRaw := oldLoaded.RawBytes
			if td.Old.Present && !oldLoaded.RawLoaded {
				reloadedOld, rErr := loadPatchSide(ctx, false, td.Old, oldProf, oldDirty, true, opts)
				if rErr != nil {
					return FilePatch{}, rErr
				}
				oldRaw = reloadedOld.RawBytes
			}
			newRaw := newLoaded.RawBytes
			if td.New.Present && !newLoaded.RawLoaded {
				reloadedNew, rErr := loadPatchSide(ctx, true, td.New, newProf, newDirty, true, opts)
				if rErr != nil {
					return FilePatch{}, rErr
				}
				newRaw = reloadedNew.RawBytes
			}
			binPatch, err := BuildBinaryPatch(oldRaw, newRaw, cfg.render.compressionLevel)
			if err != nil {
				return FilePatch{}, err
			}
			fp.HasBinaryPayload = true
			fp.Binary = binPatch
			if inboundConverted {
				fp.Reconstruction = ReconstructionLossyOrNormalized
			} else {
				fp.Reconstruction = ReconstructionByteExact
			}
		} else {
			fp.BinaryNotice = true
			fp.Reconstruction = ReconstructionLossyOrNormalized
		}
		return fp, nil
	}

	// Text comparison: check for complete rewrite.
	var hunks []Hunk
	var lineRes lines.Result
	var hasLineRes bool
	if isRewrite {
		hunks, lineRes = buildRewriteHunks(oldLoaded.TextBytes, newLoaded.TextBytes)
		hasLineRes = true
	} else {
		lineRes, err = runPatchLineDiff(ctx, opts.Content, effAlg, oldProf, newProf, oldLoaded.TextBytes, newLoaded.TextBytes)
		if err != nil {
			return FilePatch{}, err
		}
		hasLineRes = true
		stage.SuppressedEdits = countSuppressedEdits(lineRes)
		hunks = convertLineHunks(lineRes.Hunks)
	}

	recon := ReconstructionByteExact
	if textConverted || inboundConverted || cfg.whitespace != lines.WhitespaceNone ||
		opts.Content.Lines.Identity != nil || stage.SuppressedEdits > 0 ||
		td.Old.Mode == object.ModeGitlink || td.New.Mode == object.ModeGitlink {
		recon = ReconstructionLossyOrNormalized
	}

	return FilePatch{
		Diff:                        td,
		Stage:                       stage,
		Reconstruction:              recon,
		IsBinary:                    false,
		OldSize:                     oldLoaded.Size,
		NewSize:                     newLoaded.Size,
		HasSizes:                    true,
		Hunks:                       hunks,
		LineDiff:                    lineRes,
		HasLineDiff:                 hasLineRes,
		IsRewrite:                   isRewrite,
		RewriteDissimilarityPercent: rewritePct,
		OldDirtySubmodule:           oldDirty,
		NewDirtySubmodule:           newDirty,
		OldAbbrev:                   oldAbbrev,
		NewAbbrev:                   newAbbrev,
		OldAbbrevLen:                len(oldAbbrev),
		NewAbbrevLen:                len(newAbbrev),
	}, nil
}

func loadPatchSide(
	ctx context.Context,
	isNew bool,
	side diff.Side,
	prof content.PathProfile,
	dirtySubmodule bool,
	forceReadBinary bool,
	opts BuildOptions,
) (content.LoadedSide, error) {
	if !side.Present {
		return content.LoadedSide{RawLoaded: true}, nil
	}
	if side.Mode == object.ModeGitlink {
		if err := ctx.Err(); err != nil {
			return content.LoadedSide{}, err
		}
		synth := FormatSubmoduleShort(side.ID, dirtySubmodule)
		return content.LoadedSide{
			RawBytes:  synth,
			RawLoaded: true,
			TextBytes: synth,
			Size:      uint64(len(synth)),
			IsBinary:  false,
		}, nil
	}

	allowTextconv := opts.Content.AllowTextconv && side.Mode != object.ModeSymlink
	isWorktreeSide := (isNew && opts.WorktreeNewSide) || (!isNew && opts.WorktreeOldSide)

	if allowTextconv && prof.Textconv != nil {
		origTC := prof.Textconv
		prof.Textconv = func(ctx context.Context, in content.TextconvInput) ([]byte, error) {
			out, tcErr := origTC(ctx, in)
			if tcErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				var sfErr *StorageFailureError
				if (errors.Is(tcErr, ErrStorageFailure) || errors.Is(tcErr, object.ErrStorageFailure)) && !errors.As(tcErr, &sfErr) {
					return nil, &StorageFailureError{
						Operation: "textconv_cache",
						Paths:     []string{side.Path},
						Reason:    tcErr.Error(),
						Cause:     tcErr,
					}
				}
				return nil, tcErr
			}
			return out, nil
		}
	}

	loaded, err := content.LoadSideContent(ctx, isNew, side, prof, content.SideLoadOptions{
		Source:           opts.Source,
		Content:          opts.Content,
		InboundConverter: opts.InboundConverter,
		WorktreeSide:     isWorktreeSide,
		ForceReadBinary:  forceReadBinary,
	})
	if err != nil {
		var invCmp *diff.InvalidComparisonOptionsError
		if errors.As(err, &invCmp) {
			return content.LoadedSide{}, &InvalidPatchOptionsError{
				Option: invCmp.Option,
				Role:   "content_source",
				Value:  invCmp.Value,
				Reason: invCmp.Reason,
			}
		}
		var capErr *diff.CapabilityUnavailableError
		if errors.As(err, &capErr) && capErr.Capability == "content_source" {
			return content.LoadedSide{}, &InvalidPatchOptionsError{
				Option: "Source",
				Role:   "content_source",
				Reason: capErr.Reason,
			}
		}
		return content.LoadedSide{}, err
	}
	return loaded, nil
}

func runPatchLineDiff(
	ctx context.Context,
	opts content.Options,
	effAlg lines.Algorithm,
	oldProf, newProf content.PathProfile,
	oldText, newText []byte,
) (lines.Result, error) {
	lineOpts := opts.Lines
	lineOpts.Algorithm = effAlg
	if len(opts.IgnoreLinePatterns) > 0 {
		matchers, err := content.CompileLineMatchers(ctx, opts.RegexCompiler, opts.IgnoreLinePatterns, opts.Locale)
		if err != nil {
			return lines.Result{}, err
		}
		combined := make([]lines.LineMatcher, 0, len(lineOpts.IgnoreLines)+len(matchers))
		combined = append(combined, lineOpts.IgnoreLines...)
		combined = append(combined, matchers...)
		lineOpts.IgnoreLines = combined
	}
	if lineOpts.Funcname == nil || lines.IsDefaultFuncnameFinder(lineOpts.Funcname) {
		if opts.ExplicitFuncname != nil {
			f, err := content.CompileFuncname(ctx, opts.RegexCompiler, *opts.ExplicitFuncname, opts.Locale)
			if err != nil {
				return lines.Result{}, err
			}
			lineOpts.Funcname = f
		} else if lineOpts.Funcname != nil {
			if pat, ok := content.ResolveEffectiveFuncname(nil, oldProf, newProf); ok {
				f, err := content.CompileFuncname(ctx, opts.RegexCompiler, pat, opts.Locale)
				if err != nil {
					return lines.Result{}, err
				}
				lineOpts.Funcname = f
			}
		}
	}
	return lines.CompareBytes(ctx, oldText, newText, lineOpts)
}

func buildRewriteHunks(oldBytes, newBytes []byte) ([]Hunk, lines.Result) {
	oldLines := lines.SplitLines(oldBytes)
	newLines := lines.SplitLines(newBytes)
	res := lines.Result{
		OldLines:     oldLines,
		NewLines:     newLines,
		AddedLines:   len(newLines),
		RemovedLines: len(oldLines),
	}

	var hLines []HunkLine
	for i, l := range oldLines {
		hLines = append(hLines, HunkLine{
			Kind:       LineRemoved,
			OldIndex:   i,
			NewIndex:   -1,
			Text:       l.Raw,
			HasNewline: l.HasFinalLF(),
		})
	}
	for i, l := range newLines {
		hLines = append(hLines, HunkLine{
			Kind:       LineAdded,
			OldIndex:   -1,
			NewIndex:   i,
			Text:       l.Raw,
			HasNewline: l.HasFinalLF(),
		})
	}

	oldStart := 1
	if len(oldLines) == 0 {
		oldStart = 0
	}
	newStart := 1
	if len(newLines) == 0 {
		newStart = 0
	}

	h := Hunk{
		OldStart:          oldStart,
		OldCount:          len(oldLines),
		NewStart:          newStart,
		NewCount:          len(newLines),
		OldStartZeroBased: 0,
		NewStartZeroBased: 0,
		Lines:             hLines,
		Edits: []lines.EditRange{{
			Old: lines.Range{Start: 0, Count: len(oldLines)},
			New: lines.Range{Start: 0, Count: len(newLines)},
		}},
	}
	return []Hunk{h}, res
}

func convertLineHunks(src []lines.Hunk) []Hunk {
	if len(src) == 0 {
		return nil
	}
	out := make([]Hunk, len(src))
	for i, lh := range src {
		oldStart, oldCount := lh.OldHeaderRange()
		newStart, newCount := lh.NewHeaderRange()
		hls := make([]HunkLine, len(lh.Lines))
		for j, l := range lh.Lines {
			var kind LineKind
			switch l.Kind {
			case lines.HunkLineContext:
				kind = LineContext
			case lines.HunkLineRemoved:
				kind = LineRemoved
			case lines.HunkLineAdded:
				kind = LineAdded
			}
			hls[j] = HunkLine{
				Kind:       kind,
				OldIndex:   l.OldIndex,
				NewIndex:   l.NewIndex,
				Text:       l.Line.Raw,
				HasNewline: l.Line.HasFinalLF(),
			}
		}
		out[i] = Hunk{
			OldStart:          oldStart,
			OldCount:          oldCount,
			NewStart:          newStart,
			NewCount:          newCount,
			OldStartZeroBased: lh.OldRange.Start,
			NewStartZeroBased: lh.NewRange.Start,
			Heading:           lh.FunctionHeading,
			Lines:             hls,
			Edits:             slices.Clone(lh.Edits),
		}
	}
	return out
}

func countSuppressedEdits(res lines.Result) int {
	count := 0
	oldPos := 0
	newPos := 0
	checkGap := func(oldEnd, newEnd int) {
		oldLen := oldEnd - oldPos
		newLen := newEnd - newPos
		if oldLen != newLen {
			count++
			return
		}
		for k := 0; k < oldLen; k++ {
			if res.OldLines[oldPos+k].Raw != res.NewLines[newPos+k].Raw {
				count++
				return
			}
		}
	}

	for _, h := range res.Hunks {
		checkGap(h.OldRange.Start, h.NewRange.Start)
		for _, ed := range h.Edits {
			if ed.Ignored {
				count++
			}
		}
		for _, hl := range h.Lines {
			if hl.Kind == lines.HunkLineContext &&
				hl.OldIndex >= 0 && hl.OldIndex < len(res.OldLines) &&
				hl.NewIndex >= 0 && hl.NewIndex < len(res.NewLines) {
				if res.OldLines[hl.OldIndex].Raw != res.NewLines[hl.NewIndex].Raw {
					count++
				}
			}
		}
		oldPos = h.OldRange.End()
		newPos = h.NewRange.End()
	}
	checkGap(len(res.OldLines), len(res.NewLines))
	return count
}

func effectiveScoreScheme(s diff.Score) diff.ScoreScheme {
	if s.Scheme != "" {
		return s.Scheme
	}
	return diff.SchemeGit60000
}
