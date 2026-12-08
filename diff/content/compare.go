// Package content implements byte and blob content comparison, size-first side
// loading with 8,000-byte automatic binary prefix peeking, per-path comparison
// profile seams, POSIX regular-expression adapters for ignore-matching-lines
// and function-heading extraction, diffstat and dirstat computation
// ([ComputeStat], [ComputeDirstat]), and diff post-processing pipelines
// ([RunPipeline], [ContentSearch], [OrderByOrderfile], [Rotate],
// [FilterByStatus]).
//
// [diff.ContentSource] separates metadata [diff.SideSizer] queries from
// [diff.SideReader] byte reads, and blob loading inspects declared metadata size
// and peeks at most the first 8,000 bytes ([diff.BinaryPrefixScanLen]) before
// materializing a full content stream. Oversized sides ([Options.BinarySizeThreshold]
// and [lines.Options.MaxComparisonSize]) and automatic binary blobs short-circuit
// without hydrating multi-megabyte object streams into memory.
package content

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
)

// BlobSide describes one side of a blob content comparison.
type BlobSide struct {
	// Present is false for an absent side (e.g., creation or deletion), which acts
	// as empty content without an object lookup.
	Present bool
	// Path is the root-relative path used for profile resolution.
	Path string
	// Mode is the tree entry mode for this side when known.
	Mode object.Mode
	// Blob is the typed blob domain object (either in-memory or reader-bound).
	Blob object.Blob
}

// PresentBlobSide constructs a present BlobSide for a domain object.Blob.
func PresentBlobSide(path string, mode object.Mode, blob object.Blob) BlobSide {
	return BlobSide{
		Present: true,
		Path:    path,
		Mode:    mode,
		Blob:    blob,
	}
}

// PresentReaderSide constructs a present BlobSide backed by a lazy reader-bound
// [object.Blob] over source and id.
func PresentReaderSide(path string, mode object.Mode, id object.ID, source object.Reader) (BlobSide, error) {
	if source == nil {
		return BlobSide{}, &object.InvalidLookupArgumentError{ID: id}
	}
	lazyObj, err := object.NewLazyObject(id, object.KindBlob, nil, source)
	if err != nil {
		return BlobSide{}, err
	}
	return PresentBlobSide(path, mode, lazyObj.(object.Blob)), nil
}

// AbsentBlobSide constructs an explicitly absent BlobSide.
func AbsentBlobSide(path string) BlobSide {
	return BlobSide{
		Present: false,
		Path:    path,
	}
}

// SideSummary records the identity, original size, and presence of one side of
// a content comparison.
type SideSummary struct {
	Present bool
	Path    string
	Mode    object.Mode
	ID      object.ID
	Size    uint64
}

// BinaryDifference represents a content comparison classified as binary on at
// least one side, carrying both sides' available identities, sizes, and
// presence without text hunks or line counts.
type BinaryDifference struct {
	Old SideSummary
	New SideSummary
}

// Difference holds the result of comparing two byte sequences or blobs.
type Difference struct {
	// Binary is true when either side was classified as binary. When Binary is
	// true, BinaryDiff is populated and HasLineCounts is false.
	Binary        bool
	BinaryDiff    BinaryDifference
	LineDiff      lines.Result
	HasLineCounts bool
}

type resolvedCompareConfig struct {
	lineOpts         lines.Options
	compiledMatchers []lines.LineMatcher
	explicitFinder   lines.FuncnameFinder
}

func validateAndPrepareOptions(ctx context.Context, opts Options) (resolvedCompareConfig, error) {
	if err := lines.ValidateOptions(opts.Lines); err != nil {
		return resolvedCompareConfig{}, err
	}
	if opts.BinarySizeThreshold < 0 {
		return resolvedCompareConfig{}, &lines.InvalidLineOptionsError{
			Option: "BinarySizeThreshold",
			Value:  fmt.Sprintf("%d", opts.BinarySizeThreshold),
			Reason: "binary size threshold must be non-negative",
		}
	}

	// Validate and compile explicit ignore-line patterns and explicit funcname
	// patterns upfront so invalid option syntax is refused ahead of blob format/ID
	// and cancellation checks.
	validateCtx := context.Background()
	if ctx != nil && ctx.Err() == nil {
		validateCtx = ctx
	}

	var compiledMatchers []lines.LineMatcher
	if len(opts.IgnoreLinePatterns) > 0 {
		m, err := CompileLineMatchers(validateCtx, opts.RegexCompiler, opts.IgnoreLinePatterns, opts.Locale)
		if err != nil {
			return resolvedCompareConfig{}, err
		}
		compiledMatchers = append(compiledMatchers, m...)
	}

	var explicitFinder lines.FuncnameFinder
	if opts.ExplicitFuncname != nil {
		f, err := CompileFuncname(validateCtx, opts.RegexCompiler, *opts.ExplicitFuncname, opts.Locale)
		if err != nil {
			return resolvedCompareConfig{}, err
		}
		explicitFinder = f
	}

	return resolvedCompareConfig{
		lineOpts:         opts.Lines,
		compiledMatchers: compiledMatchers,
		explicitFinder:   explicitFinder,
	}, nil
}

// Bytes compares oldBytes and newBytes under opts without consulting ambient
// configuration.
func Bytes(ctx context.Context, oldBytes, newBytes []byte, opts Options) (Difference, error) {
	if ctx == nil {
		panic("content: nil context.Context in Bytes is misuse")
	}
	cfg, err := validateAndPrepareOptions(ctx, opts)
	if err != nil {
		return Difference{}, err
	}
	if err := ctx.Err(); err != nil {
		return Difference{}, err
	}

	oldProfile, err := ResolveSideProfile(ctx, opts.Profiles, opts.OldPath)
	if err != nil {
		return Difference{}, err
	}
	newProfile, err := ResolveSideProfile(ctx, opts.Profiles, opts.NewPath)
	if err != nil {
		return Difference{}, err
	}

	oldLoaded, _, err := loadByteSliceSide(ctx, false, opts.OldPath, oldBytes, oldProfile, opts)
	if err != nil {
		return Difference{}, err
	}
	newLoaded, _, err := loadByteSliceSide(ctx, true, opts.NewPath, newBytes, newProfile, opts)
	if err != nil {
		return Difference{}, err
	}

	oldSummary := SideSummary{Present: true, Path: opts.OldPath, Size: oldLoaded.Size}
	newSummary := SideSummary{Present: true, Path: opts.NewPath, Size: newLoaded.Size}
	if oldLoaded.IsBinary || newLoaded.IsBinary {
		return Difference{
			Binary: true,
			BinaryDiff: BinaryDifference{
				Old: oldSummary,
				New: newSummary,
			},
			HasLineCounts: false,
		}, nil
	}

	oldAttrPresent := opts.OldPath != "" || opts.NewPath == ""
	lineDiff, err := runTextLineDiff(ctx, opts, cfg, oldProfile, newProfile, oldAttrPresent, oldLoaded.TextBytes, newLoaded.TextBytes)
	if err != nil {
		return Difference{}, err
	}
	return Difference{
		Binary:        false,
		LineDiff:      lineDiff,
		HasLineCounts: true,
	}, nil
}

// Blobs compares oldSide and newSide under opts, checking option validity
// first, then hash format agreement, then zero/invalid blob IDs, then
// cancellation, and calling Blob.Size(ctx) before Blob.Open(ctx) during
// automatic binary classification.
func Blobs(ctx context.Context, oldSide, newSide BlobSide, opts Options) (Difference, error) {
	if ctx == nil {
		panic("content: nil context.Context in Blobs is misuse")
	}
	// 1. Validate options first.
	cfg, err := validateAndPrepareOptions(ctx, opts)
	if err != nil {
		return Difference{}, err
	}

	// 2. Check hash format mismatches on present sides before zero/invalid ID
	// checks or cancellation.
	oldFmt, oldFmtID, err := validateSideFormat(oldSide)
	if err != nil {
		return Difference{}, err
	}
	newFmt, newFmtID, err := validateSideFormat(newSide)
	if err != nil {
		return Difference{}, err
	}
	if oldFmt.Valid() && newFmt.Valid() && oldFmt != newFmt {
		return Difference{}, &object.FormatMismatchError{
			Expected: oldFmt,
			Actual:   newFmt,
			ID:       newFmtID,
		}
	}
	_ = oldFmtID

	// 3. Check zero/invalid IDs on present sides before cancellation.
	if err := validateSideID(oldSide); err != nil {
		return Difference{}, err
	}
	if err := validateSideID(newSide); err != nil {
		return Difference{}, err
	}

	// 4. Check already-raised cancellation before opening blob streams or invoking
	// profile resolvers/textconv.
	if err := ctx.Err(); err != nil {
		return Difference{}, err
	}

	oldProfile := DefaultProfile()
	if oldSide.Present {
		oldProfile, err = ResolveSideProfile(ctx, opts.Profiles, oldSide.Path)
		if err != nil {
			return Difference{}, err
		}
	}
	newProfile := DefaultProfile()
	if newSide.Present {
		if newSide.Path == oldSide.Path && oldSide.Present {
			newProfile = oldProfile
		} else {
			newProfile, err = ResolveSideProfile(ctx, opts.Profiles, newSide.Path)
			if err != nil {
				return Difference{}, err
			}
		}
	}

	oldLoaded, oldSummary, err := loadBlobComparisonSide(ctx, false, oldSide, oldProfile, opts)
	if err != nil {
		return Difference{}, err
	}
	newLoaded, newSummary, err := loadBlobComparisonSide(ctx, true, newSide, newProfile, opts)
	if err != nil {
		return Difference{}, err
	}

	if oldLoaded.IsBinary || newLoaded.IsBinary {
		return Difference{
			Binary: true,
			BinaryDiff: BinaryDifference{
				Old: oldSummary,
				New: newSummary,
			},
			HasLineCounts: false,
		}, nil
	}

	lineDiff, err := runTextLineDiff(ctx, opts, cfg, oldProfile, newProfile, oldSide.Present, oldLoaded.TextBytes, newLoaded.TextBytes)
	if err != nil {
		return Difference{}, err
	}
	return Difference{
		Binary:        false,
		LineDiff:      lineDiff,
		HasLineCounts: true,
	}, nil
}

func loadByteSliceSide(
	ctx context.Context,
	isNew bool,
	path string,
	rawBytes []byte,
	profile PathProfile,
	opts Options,
) (LoadedSide, object.ID, error) {
	side := diff.Side{
		Present: true,
		Path:    path,
		Mode:    object.ModeRegular,
	}
	return loadResolvedSide(ctx, isNew, side, nil, profile, SideLoadOptions{
		Source: diff.FuncContentSource{
			SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) {
				return uint64(len(rawBytes)), nil
			},
			ReadFunc: func(_ context.Context, _ diff.Side) ([]byte, error) {
				return rawBytes, nil
			},
		},
		Content: opts,
	})
}

func loadBlobComparisonSide(
	ctx context.Context,
	isNew bool,
	blobSide BlobSide,
	profile PathProfile,
	opts Options,
) (LoadedSide, SideSummary, error) {
	if !blobSide.Present {
		return LoadedSide{RawLoaded: true}, SideSummary{
			Present: false,
			Path:    blobSide.Path,
			Mode:    blobSide.Mode,
		}, nil
	}
	side := diff.Side{
		Present: true,
		Path:    blobSide.Path,
		Mode:    blobSide.Mode,
		ID:      blobSide.Blob.ID(),
	}
	loaded, resolvedID, err := loadResolvedSide(ctx, isNew, side, blobSide.Blob, profile, SideLoadOptions{
		Content: opts,
	})
	if err != nil {
		return LoadedSide{}, SideSummary{}, err
	}
	return loaded, SideSummary{
		Present: true,
		Path:    blobSide.Path,
		Mode:    blobSide.Mode,
		ID:      resolvedID,
		Size:    loaded.Size,
	}, nil
}

func validateSideFormat(side BlobSide) (object.Format, object.ID, error) {
	if !side.Present || side.Blob == nil {
		return object.FormatUnset, object.ID{}, nil
	}
	bFmt := side.Blob.Format()
	id := side.Blob.ID()
	if bFmt.Valid() && id.Format().Valid() && bFmt != id.Format() {
		return object.FormatUnset, id, &object.FormatMismatchError{
			Expected: bFmt,
			Actual:   id.Format(),
			ID:       id,
		}
	}
	if bFmt.Valid() {
		return bFmt, id, nil
	}
	return id.Format(), id, nil
}

func validateSideID(side BlobSide) error {
	if !side.Present {
		return nil
	}
	if side.Blob == nil {
		return &object.InvalidLookupArgumentError{}
	}
	if !side.Blob.Format().Valid() {
		return &object.InvalidIDError{Format: side.Blob.Format()}
	}
	id := side.Blob.ID()
	if !id.IsSet() || id.IsNull() {
		return &object.InvalidLookupArgumentError{ID: id}
	}
	return nil
}

func runTextLineDiff(
	ctx context.Context,
	opts Options,
	cfg resolvedCompareConfig,
	oldProfile, newProfile PathProfile,
	oldPresent bool,
	oldText, newText []byte,
) (lines.Result, error) {
	if err := ctx.Err(); err != nil {
		return lines.Result{}, err
	}
	lineOpts := cfg.lineOpts

	// Resolve algorithm using stateless precedence: explicit Lines.Algorithm >
	// primary profile Algorithm (old path when present, else new path) >
	// ConfiguredAlgorithm > Myers.
	primaryProfile := oldProfile
	if !oldPresent {
		primaryProfile = newProfile
	}
	effAlg, _ := ResolveEffectiveAlgorithm(lineOpts.Algorithm, primaryProfile.Algorithm, opts.ConfiguredAlgorithm)
	lineOpts.Algorithm = effAlg

	// Combine compiled -I patterns with any existing lineOpts.IgnoreLines.
	if len(cfg.compiledMatchers) > 0 {
		allMatchers := make([]lines.LineMatcher, 0, len(lineOpts.IgnoreLines)+len(cfg.compiledMatchers))
		allMatchers = append(allMatchers, lineOpts.IgnoreLines...)
		allMatchers = append(allMatchers, cfg.compiledMatchers...)
		lineOpts.IgnoreLines = allMatchers
	}

	// Resolve function-heading finder: an explicit caller FuncnamePattern overrides
	// nil or default Funcname, while PathProfile.Funcname applies only when
	// lineOpts.Funcname is the built-in default recognizer (preserving
	// lineOpts.Funcname == nil as heading suppression).
	if lineOpts.Funcname == nil || lines.IsDefaultFuncnameFinder(lineOpts.Funcname) {
		if cfg.explicitFinder != nil {
			lineOpts.Funcname = cfg.explicitFinder
		} else if lineOpts.Funcname != nil {
			if pat, ok := ResolveEffectiveFuncname(nil, oldProfile, newProfile); ok {
				f, err := CompileFuncname(ctx, opts.RegexCompiler, pat, opts.Locale)
				if err != nil {
					return lines.Result{}, err
				}
				lineOpts.Funcname = f
			}
		}
	}

	return lines.CompareBytes(ctx, oldText, newText, lineOpts)
}
