package text

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
)

// SettlementKind classifies how a changed or conflicting region was
// automatically settled.
type SettlementKind string

const (
	// SettlementOurs indicates a one-sided edit taken from ours.
	SettlementOurs SettlementKind = "ours"
	// SettlementTheirs indicates a one-sided edit taken from theirs.
	SettlementTheirs SettlementKind = "theirs"
	// SettlementEqual indicates an identity-equal edit on both sides (using ours' spelling).
	SettlementEqual SettlementKind = "equal"
	// SettlementResolver indicates a conflict settled by a [Resolver].
	SettlementResolver SettlementKind = "resolver"
	// SettlementBinary indicates a binary selection settled cleanly via inner-base or outer favor.
	SettlementBinary SettlementKind = "binary"
	// SettlementDriver indicates whole-file clean output accepted from a custom [Driver].
	SettlementDriver SettlementKind = "driver"
)

// Valid reports whether k is a defined [SettlementKind].
func (k SettlementKind) Valid() bool {
	switch k {
	case SettlementOurs, SettlementTheirs, SettlementEqual, SettlementResolver, SettlementBinary, SettlementDriver:
		return true
	default:
		return false
	}
}

// String returns the canonical name of k.
func (k SettlementKind) String() string {
	return string(k)
}

// Settlement records one automatically settled changed region or clean
// whole-file selection with its input and result line ranges and settling
// mechanism.
type Settlement struct {
	Kind      SettlementKind
	Base      lines.Range
	Ours      lines.Range
	Theirs    lines.Range
	Result    lines.Range
	Mechanism string
	Favor     Favor
	Driver    string
}

// AnalyzedRegion holds one [Region] from three-way text analysis together with
// any accepted [Resolver] settlement before conflict rendering.
type AnalyzedRegion struct {
	Region    Region
	Settled   bool
	Lines     []lines.Line
	Mechanism string
	Favor     Favor
}

// Analysis holds the pre-rendering result of three-way text content analysis
// and region resolution without presentation-specific parameters.
//
// When UnchangedFromTheirs is true (the base-to-ours zero-edit shortcut),
// [Render] emits [RegionUnchanged] slices from TheirsLines; otherwise (the
// false zero value), [Render] emits [RegionUnchanged] slices from OursLines.
type Analysis struct {
	Path                string
	Inner               bool
	Depth               int
	BaseLines           []lines.Line
	OursLines           []lines.Line
	TheirsLines         []lines.Line
	Regions             []AnalyzedRegion
	UnchangedFromTheirs bool
}

// RenderOptions configures presentation and result-size enforcement when
// rendering an [*Analysis] via [Render].
type RenderOptions struct {
	Presenter     Presenter
	Style         ConflictStyle
	MarkerSize    int
	BaseLabel     string
	OursLabel     string
	TheirsLabel   string
	MaxResultSize opt.Val[int64]
}

// DefaultRenderOptions returns default presentation options: [StyleMerge],
// [DefaultMarkerSize] (7), and [DefaultMaxResultSize] (1072693248 bytes).
func DefaultRenderOptions() RenderOptions {
	return RenderOptions{
		Style:         StyleMerge,
		MarkerSize:    DefaultMarkerSize,
		MaxResultSize: opt.Of(DefaultMaxResultSize),
	}
}

// UnresolvedCount returns the number of unresolved conflicting regions in a
// before rendering.
func (a *Analysis) UnresolvedCount() int {
	if a == nil {
		return 0
	}
	n := 0
	for _, ar := range a.Regions {
		if ar.Region.Kind == RegionConflict && !ar.Settled {
			n++
		}
	}
	return n
}

// Result holds the complete output of a three-way content merge.
type Result struct {
	Content          []byte
	Clean            bool
	BinaryConflict   bool
	ConflictCount    int
	Conflicts        []Conflict
	Settlements      []Settlement
	Driver           string
	MarkerSizeNotice *MarkerSizeNotice
}

type programRefusalError interface {
	error
	IsProgramRefusal() bool
}

func isProgramRefusal(err error) bool {
	if err == nil {
		return false
	}
	var pr programRefusalError
	return errors.As(err, &pr) && pr != nil && pr.IsProgramRefusal()
}

func wrapSeamExecutionError(ctx context.Context, role SeamRole, seamName, path string, err error) error {
	if errors.Is(err, ErrStorageFailure) || isProgramRefusal(err) {
		return err
	}
	if ctxErr := ctx.Err(); ctxErr != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return ctxErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var tooLarge *DriverResultTooLargeError
	if role == SeamDriver && errors.As(err, &tooLarge) && tooLarge != nil {
		cp := *tooLarge
		if seamName != "" {
			cp.Driver = seamName
		}
		if cp.Path == "" {
			cp.Path = path
		}
		return &cp
	}
	var optErr *InvalidMergeOptionsError
	if errors.As(err, &optErr) && optErr != nil {
		cp := *optErr
		if cp.Path == "" {
			cp.Path = path
		}
		return &cp
	}
	var seamAns *InvalidSeamAnswerError
	if errors.As(err, &seamAns) && seamAns != nil {
		cp := *seamAns
		if cp.Role == "" {
			cp.Role = role
		}
		if cp.Seam == "" {
			cp.Seam = seamName
		}
		if cp.Path == "" {
			cp.Path = path
		}
		return &cp
	}
	if errors.Is(err, ErrInvalidMergeOptions) ||
		errors.Is(err, ErrInvalidSeamAnswer) ||
		errors.Is(err, ErrDriverResultTooLarge) ||
		errors.Is(err, lines.ErrInvalidAlgorithmAnswer) ||
		errors.Is(err, lines.ErrLineAlgorithmFailed) {
		return err
	}
	var existing *MergeSeamFailedError
	if errors.As(err, &existing) && existing != nil {
		cp := *existing
		if cp.Role == "" {
			cp.Role = role
		}
		if cp.Seam == "" {
			cp.Seam = seamName
		}
		if cp.Path == "" {
			cp.Path = path
		}
		return &cp
	}
	return &MergeSeamFailedError{
		Role:  role,
		Seam:  seamName,
		Path:  path,
		Cause: err,
	}
}

func checkResultBound(path, driverName string, content []byte, bound int64) error {
	if int64(len(content)) > bound {
		return &DriverResultTooLargeError{
			Path:   path,
			Driver: driverName,
			Size:   int64(len(content)),
			Bound:  bound,
		}
	}
	return nil
}

func resolveAttributes(ctx context.Context, opts Options, path string) (PathAttributes, error) {
	if opts.Attributes == nil {
		return PathAttributes{}, nil
	}
	resolved, err := opts.Attributes.ResolveMergeAttributes(ctx, path)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return PathAttributes{}, ctxErr
		}
		return PathAttributes{}, err
	}
	if err := validatePathAttributes(path, resolved); err != nil {
		return PathAttributes{}, err
	}
	return resolved, nil
}

func effectiveMarkerSize(opts Options, req Request, attrs PathAttributes) (int, error) {
	baseSize := opts.MarkerSize
	if attrs.MarkerSize > 0 {
		baseSize = attrs.MarkerSize
	}
	if baseSize > math.MaxInt32-req.ExtraMarkerSize {
		return 0, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "MarkerSize",
			Reason: "effective marker size overflows 32-bit signed integer",
		}
	}
	return baseSize + req.ExtraMarkerSize, nil
}

// Analyze performs three-way line splitting, diff partitioning, boundary
// compaction, region combination/refinement, and conflict resolution without
// rendering final bytes or invoking a [Presenter].
func Analyze(ctx context.Context, opts Options, req Request) (*Analysis, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in Analyze is misuse")
	}
	if err := ValidateOptions(opts, req); err != nil {
		return nil, err
	}
	return analyzeResolved(ctx, opts, req)
}

func analyzeResolved(ctx context.Context, opts Options, req Request) (*Analysis, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	rule := opts.Identity
	if rule == nil {
		rule = lines.ExactIdentity()
	}

	baseLines := lines.SplitLines(req.Base)
	oursLines := lines.SplitLines(req.Ours)
	theirsLines := lines.SplitLines(req.Theirs)

	oursPairs, err := runCompactedLineDiff(ctx, baseLines, oursLines, opts.Algorithm, rule, opts.IndentHeuristic)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	theirsPairs, err := runCompactedLineDiff(ctx, baseLines, theirsLines, opts.Algorithm, rule, opts.IndentHeuristic)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Unchanged-script rule under the Git region policy: when base->ours has no
	// edits, return theirs verbatim (populating complete Analysis.Regions); else
	// when base->theirs has no edits, return ours verbatim.
	_, isGitPolicy := opts.RegionPolicy.(gitRegionPolicy)
	if opts.RegionPolicy == nil || isGitPolicy {
		if !hasUnmatchedPair(oursPairs) {
			analyzed := make([]AnalyzedRegion, len(theirsPairs))
			for i, p := range theirsPairs {
				kind := RegionTheirs
				if p.Matched {
					kind = RegionUnchanged
				}
				analyzed[i] = AnalyzedRegion{
					Region: Region{
						Kind:   kind,
						Base:   p.Old,
						Ours:   p.Old,
						Theirs: p.New,
					},
				}
			}
			return &Analysis{
				Path:                req.Path,
				Inner:               req.Inner,
				Depth:               req.Depth,
				BaseLines:           baseLines,
				OursLines:           oursLines,
				TheirsLines:         theirsLines,
				Regions:             analyzed,
				UnchangedFromTheirs: true,
			}, nil
		}
		if !hasUnmatchedPair(theirsPairs) {
			analyzed := make([]AnalyzedRegion, len(oursPairs))
			for i, p := range oursPairs {
				kind := RegionOurs
				if p.Matched {
					kind = RegionUnchanged
				}
				analyzed[i] = AnalyzedRegion{
					Region: Region{
						Kind:   kind,
						Base:   p.Old,
						Ours:   p.New,
						Theirs: p.Old,
					},
				}
			}
			return &Analysis{
				Path:        req.Path,
				Inner:       req.Inner,
				Depth:       req.Depth,
				BaseLines:   baseLines,
				OursLines:   oursLines,
				TheirsLines: theirsLines,
				Regions:     analyzed,
			}, nil
		}
	}

	policy := opts.RegionPolicy
	isCustomPolicy := policy != nil && !isGitPolicy
	if policy == nil {
		policy = DefaultRegionPolicy()
	}

	rawRegions, err := policy.CombineRegions(ctx, RegionRequest{
		Path:            req.Path,
		Inner:           req.Inner,
		Depth:           req.Depth,
		BaseLines:       baseLines,
		OursLines:       oursLines,
		TheirsLines:     theirsLines,
		OursChanges:     oursPairs,
		TheirsChanges:   theirsPairs,
		Identity:        rule,
		Algorithm:       opts.Algorithm,
		IndentHeuristic: opts.IndentHeuristic,
		Profile:         opts.Profile,
		Style:           opts.Style,
	})
	if err != nil {
		return nil, wrapSeamExecutionError(ctx, SeamRegionPolicy, "RegionPolicy", req.Path, err)
	}
	if isCustomPolicy {
		if err := ValidateRegions(len(baseLines), len(oursLines), len(theirsLines), rawRegions, req.Path); err != nil {
			return nil, err
		}
	}

	effFavor := opts.Favor
	if req.Inner {
		effFavor = FavorNone
	}
	resolver := opts.Resolver
	resolverName := "favor"
	if resolver != nil {
		resolverName = "custom"
	} else {
		resolver = FavorResolver(effFavor)
	}

	analyzed := make([]AnalyzedRegion, len(rawRegions))
	for i, reg := range rawRegions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ar := AnalyzedRegion{Region: reg}
		if reg.Kind == RegionConflict {
			res, rErr := resolver.ResolveRegion(ctx, ResolveRequest{
				Path:        req.Path,
				Inner:       req.Inner,
				Depth:       req.Depth,
				RegionIndex: i,
				Region:      reg,
				BaseLines:   baseLines,
				OursLines:   oursLines,
				TheirsLines: theirsLines,
			})
			if rErr != nil {
				return nil, wrapSeamExecutionError(ctx, SeamResolver, resolverName, req.Path, rErr)
			}
			if res.Settled {
				if !res.Favor.Valid() {
					return nil, &InvalidSeamAnswerError{
						Role:        SeamResolver,
						Seam:        resolverName,
						Path:        req.Path,
						RegionIndex: i,
						HasRegion:   true,
						Answer:      res.Favor.String(),
						Rule:        "favor",
						Detail:      "resolver returned invalid Favor value",
					}
				}
				if vErr := validateSeamLines(SeamResolver, resolverName, req.Path, i, res.Lines); vErr != nil {
					return nil, vErr
				}
				ar.Settled = true
				ar.Lines = slices.Clone(res.Lines)
				ar.Mechanism = res.Mechanism
				if ar.Mechanism == "" {
					ar.Mechanism = resolverName
				}
				ar.Favor = res.Favor
			}
		}
		analyzed[i] = ar
	}

	return &Analysis{
		Path:        req.Path,
		Inner:       req.Inner,
		Depth:       req.Depth,
		BaseLines:   baseLines,
		OursLines:   oursLines,
		TheirsLines: theirsLines,
		Regions:     analyzed,
	}, nil
}

type renderedSegment struct {
	lines           []lines.Line
	byteCount       int64
	deferredDefault bool
	defaultReq      PresentRequest
	fromSeam        bool
	seamRole        SeamRole
	seamName        string
	regionIdx       int
	isConflict      bool
	isSettlement    bool
	settleKind      SettlementKind
	settleMech      string
	settleFavor     Favor
	region          Region
}

func sliceLinesByteCount(ls []lines.Line) int64 {
	var total int64
	for _, l := range ls {
		total = satAddInt64(total, int64(len(l.Raw)))
	}
	return total
}

// Render assembles final merged bytes, unresolved [Conflict] ranges, and
// [Settlement] records from an [*Analysis] using opts.Presenter (or
// [DefaultPresenter] when nil) and enforces opts.MaxResultSize.
func Render(ctx context.Context, analysis *Analysis, opts RenderOptions) (Result, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in Render is misuse")
	}
	return renderWithDriver(ctx, analysis, opts, DriverText)
}

func renderWithDriver(ctx context.Context, analysis *Analysis, opts RenderOptions, driverName string) (Result, error) {
	if analysis == nil {
		return Result{}, &InvalidMergeOptionsError{
			Option: "Analysis",
			Reason: "nil Analysis",
		}
	}
	if !opts.Style.Valid() {
		return Result{}, &InvalidMergeOptionsError{
			Path:   analysis.Path,
			Option: "Style",
			Value:  opts.Style.String(),
			Reason: "conflict style must be merge, diff3, or zdiff3",
		}
	}
	if opts.MarkerSize <= 0 || opts.MarkerSize > math.MaxInt32 {
		return Result{}, &InvalidMergeOptionsError{
			Path:   analysis.Path,
			Option: "MarkerSize",
			Value:  fmt.Sprintf("%d", opts.MarkerSize),
			Reason: "marker size must be in [1, 2147483647]",
		}
	}
	effMaxResultSize := DefaultMaxResultSize
	if v, ok := opts.MaxResultSize.Get(); ok {
		if v < 0 {
			return Result{}, &InvalidMergeOptionsError{
				Path:   analysis.Path,
				Option: "MaxResultSize",
				Value:  fmt.Sprintf("%d", v),
				Reason: "result byte bound must be nonnegative",
			}
		}
		effMaxResultSize = v
	}
	if fn, ok := opts.Presenter.(PresenterFunc); ok && fn == nil {
		return Result{}, &InvalidMergeOptionsError{
			Path:   analysis.Path,
			Option: "Presenter",
			Reason: "nil PresenterFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	if err := validateAnalyzedRegions("Analysis", len(analysis.BaseLines), len(analysis.OursLines), len(analysis.TheirsLines), analysis.Regions, analysis.Path); err != nil {
		return Result{}, err
	}

	presenter := opts.Presenter
	_, isStdPresenter := presenter.(gitPresenter)
	isDefaultPresenter := presenter == nil || isStdPresenter
	presenterName := "default"
	if presenter != nil && !isStdPresenter {
		presenterName = "custom"
	} else if presenter == nil {
		presenter = DefaultPresenter()
	}

	segments := make([]renderedSegment, 0, len(analysis.Regions))
	for i, ar := range analysis.Regions {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		reg := ar.Region
		switch reg.Kind {
		case RegionUnchanged:
			var part []lines.Line
			if analysis.UnchangedFromTheirs {
				part = analysis.TheirsLines[reg.Theirs.Start:reg.Theirs.End()]
			} else {
				part = analysis.OursLines[reg.Ours.Start:reg.Ours.End()]
			}
			segments = append(segments, renderedSegment{
				lines:     part,
				byteCount: sliceLinesByteCount(part),
				regionIdx: i,
				region:    reg,
			})
		case RegionOurs:
			part := analysis.OursLines[reg.Ours.Start:reg.Ours.End()]
			segments = append(segments, renderedSegment{
				lines:        part,
				byteCount:    sliceLinesByteCount(part),
				regionIdx:    i,
				isSettlement: true,
				settleKind:   SettlementOurs,
				settleMech:   "one-sided:ours",
				region:       reg,
			})
		case RegionTheirs:
			part := analysis.TheirsLines[reg.Theirs.Start:reg.Theirs.End()]
			segments = append(segments, renderedSegment{
				lines:        part,
				byteCount:    sliceLinesByteCount(part),
				regionIdx:    i,
				isSettlement: true,
				settleKind:   SettlementTheirs,
				settleMech:   "one-sided:theirs",
				region:       reg,
			})
		case RegionEqual:
			part := analysis.OursLines[reg.Ours.Start:reg.Ours.End()]
			segments = append(segments, renderedSegment{
				lines:        part,
				byteCount:    sliceLinesByteCount(part),
				regionIdx:    i,
				isSettlement: true,
				settleKind:   SettlementEqual,
				settleMech:   "equal",
				region:       reg,
			})
		case RegionConflict:
			if ar.Settled {
				seam := ar.Mechanism
				if seam == "" {
					seam = "custom"
				}
				if !ar.Favor.Valid() {
					return Result{}, &InvalidSeamAnswerError{
						Role:        SeamResolver,
						Seam:        seam,
						Path:        analysis.Path,
						RegionIndex: i,
						HasRegion:   true,
						Answer:      ar.Favor.String(),
						Rule:        "favor",
						Detail:      "settled region carries invalid Favor value",
					}
				}
				if err := validateSeamLines(SeamResolver, seam, analysis.Path, i, ar.Lines); err != nil {
					return Result{}, err
				}
				segments = append(segments, renderedSegment{
					lines:        ar.Lines,
					byteCount:    sliceLinesByteCount(ar.Lines),
					fromSeam:     true,
					seamRole:     SeamResolver,
					seamName:     seam,
					regionIdx:    i,
					isSettlement: true,
					settleKind:   SettlementResolver,
					settleMech:   seam,
					settleFavor:  ar.Favor,
					region:       reg,
				})
				continue
			}

			presReq := PresentRequest{
				Path:        analysis.Path,
				Inner:       analysis.Inner,
				Depth:       analysis.Depth,
				RegionIndex: i,
				Region:      reg,
				BaseLines:   analysis.BaseLines,
				OursLines:   analysis.OursLines,
				TheirsLines: analysis.TheirsLines,
				Style:       opts.Style,
				MarkerSize:  opts.MarkerSize,
				BaseLabel:   opts.BaseLabel,
				OursLabel:   opts.OursLabel,
				TheirsLabel: opts.TheirsLabel,
			}
			if isDefaultPresenter {
				segments = append(segments, renderedSegment{
					byteCount:       defaultPresentByteCount(presReq),
					deferredDefault: true,
					defaultReq:      presReq,
					regionIdx:       i,
					isConflict:      true,
					region:          reg,
				})
				continue
			}

			presLines, pErr := presenter.PresentConflict(ctx, presReq)
			if pErr != nil {
				return Result{}, wrapSeamExecutionError(ctx, SeamPresenter, presenterName, analysis.Path, pErr)
			}
			if err := validateSeamLines(SeamPresenter, presenterName, analysis.Path, i, presLines); err != nil {
				return Result{}, err
			}
			segments = append(segments, renderedSegment{
				lines:      presLines,
				byteCount:  sliceLinesByteCount(presLines),
				fromSeam:   true,
				seamRole:   SeamPresenter,
				seamName:   presenterName,
				regionIdx:  i,
				isConflict: true,
				region:     reg,
			})
		}
	}

	// Reject a resolver or presenter answer whose final line lacks a trailing
	// newline when followed by later non-empty result output.
	hasLaterNonEmpty := make([]bool, len(segments))
	seenNonEmpty := false
	for i := len(segments) - 1; i >= 0; i-- {
		hasLaterNonEmpty[i] = seenNonEmpty
		if segments[i].byteCount > 0 {
			seenNonEmpty = true
		}
	}
	for i, seg := range segments {
		if !seg.fromSeam || len(seg.lines) == 0 || !hasLaterNonEmpty[i] {
			continue
		}
		lastIdx := len(seg.lines) - 1
		if !seg.lines[lastIdx].HasFinalLF() {
			return Result{}, &InvalidSeamAnswerError{
				Role:         seg.seamRole,
				Seam:         seg.seamName,
				Path:         analysis.Path,
				RegionIndex:  seg.regionIdx,
				HasRegion:    true,
				LineIndex:    lastIdx,
				HasLineIndex: true,
				Answer:       seg.lines[lastIdx].Raw,
				Rule:         "incomplete_line_before_trailing_output",
				Detail:       "incomplete final line in seam answer precedes non-empty trailing result output",
			}
		}
	}

	var totalBytes int64
	for _, seg := range segments {
		totalBytes = satAddInt64(totalBytes, seg.byteCount)
	}
	if totalBytes > effMaxResultSize || totalBytes > int64(math.MaxInt) {
		return Result{}, &DriverResultTooLargeError{
			Path:   analysis.Path,
			Driver: driverName,
			Size:   totalBytes,
			Bound:  effMaxResultSize,
		}
	}

	for i := range segments {
		if !segments[i].deferredDefault {
			continue
		}
		presLines, pErr := presenter.PresentConflict(ctx, segments[i].defaultReq)
		if pErr != nil {
			return Result{}, wrapSeamExecutionError(ctx, SeamPresenter, presenterName, analysis.Path, pErr)
		}
		segments[i].lines = presLines
	}

	var buf bytes.Buffer
	buf.Grow(int(totalBytes))
	var conflicts []Conflict
	var settlements []Settlement
	curResLine := 0

	for _, seg := range segments {
		segCount := len(seg.lines)
		resRange := lines.Range{Start: curResLine, Count: segCount}
		for _, l := range seg.lines {
			_, _ = buf.WriteString(l.Raw)
		}
		curResLine += segCount

		if seg.isConflict {
			conflicts = append(conflicts, Conflict{
				Base:   seg.region.Base,
				Ours:   seg.region.Ours,
				Theirs: seg.region.Theirs,
				Result: resRange,
			})
		} else if seg.isSettlement {
			settlements = append(settlements, Settlement{
				Kind:      seg.settleKind,
				Base:      seg.region.Base,
				Ours:      seg.region.Ours,
				Theirs:    seg.region.Theirs,
				Result:    resRange,
				Mechanism: seg.settleMech,
				Favor:     seg.settleFavor,
				Driver:    driverName,
			})
		}
	}

	outBytes := buf.Bytes()
	if outBytes == nil {
		outBytes = []byte{}
	}
	return Result{
		Content:       outBytes,
		Clean:         len(conflicts) == 0,
		ConflictCount: len(conflicts),
		Conflicts:     conflicts,
		Settlements:   settlements,
		Driver:        driverName,
	}, nil
}

func attachMarkerSizeNotice(res Result, attrs PathAttributes) Result {
	if attrs.HasMarkerSizeNotice {
		n := attrs.MarkerSizeNotice
		res.MarkerSizeNotice = &n
	}
	return res
}

// Merge performs full three-way content merging: validating options ahead of
// cancellation, resolving path attributes, selecting the driver (with
// single-step inner recursive substitution), running built-in text/binary/union
// or a custom [Driver], validating driver ranges, and enforcing
// opts.MaxResultSize.
func Merge(ctx context.Context, opts Options, req Request) (Result, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in Merge is misuse")
	}
	if err := ValidateOptions(opts, req); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	// Resolve path attributes via Options.Attributes.
	attrs, err := resolveAttributes(ctx, opts, req.Path)
	if err != nil {
		return Result{}, err
	}

	effMarkerSize, err := effectiveMarkerSize(opts, req, attrs)
	if err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	availNames := opts.Drivers.AvailableNames()
	cfgNames := opts.Drivers.ConfiguredNames()

	selector := opts.Selector
	selectorName := "default"
	if selector != nil {
		if _, isStd := selector.(defaultSelector); !isStd {
			selectorName = "custom"
		}
	} else {
		selector = DefaultSelector("")
	}

	choice, sErr := selector.SelectDriver(ctx, SelectionRequest{
		Path:              req.Path,
		Inner:             req.Inner,
		Depth:             req.Depth,
		Attributes:        attrs,
		AvailableDrivers:  availNames,
		ConfiguredDrivers: cfgNames,
	})
	if sErr != nil {
		return Result{}, wrapSeamExecutionError(ctx, SeamSelector, selectorName, req.Path, sErr)
	}

	var entry resolvedDriverEntry
	var found bool
	if choice.BuiltinOnly() {
		entry, found = opts.Drivers.lookupBuiltin(choice.Name())
	} else {
		entry, found = opts.Drivers.lookupNamed(choice.Name())
	}
	if !found {
		return Result{}, &InvalidSeamAnswerError{
			Role:   SeamSelector,
			Seam:   selectorName,
			Path:   req.Path,
			Answer: choice.Name(),
			Rule:   "unknown_driver",
			Detail: "selector returned a driver name outside the provided driver set",
		}
	}

	// Single-step inner recursive substitution.
	if req.Inner && entry.isConfigured {
		if subName, hasRec := entry.configured.Recursive.Get(); hasRec {
			if subEntry, ok := opts.Drivers.lookupNamed(subName); ok {
				entry = subEntry
			} else {
				entry = opts.Drivers.lookupBuiltinDirect(DriverText)
			}
		}
	}

	// Selected configured driver lacking its command fails as invalid merge options
	// even when its name shadows a built-in.
	if entry.isConfigured && entry.configured.MissingCommand {
		return Result{}, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Driver",
			Value:  entry.name,
			Reason: "selected configured merge driver lacks command",
		}
	}

	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	effFavor := opts.Favor
	if req.Inner {
		effFavor = FavorNone
	}
	effMaxInput := effectiveMaxInputSize(opts)
	effMaxResult := effectiveMaxResultSize(opts)

	// When an unshadowed built-in LineDriver or UnionDriver registered via
	// NewDriverSet selects binary fallback, transition to the DriverSet's built-in
	// "binary" slot so both execution and Result.Driver reflect binary handling.
	if !entry.isConfigured && !entry.isDefaultContext {
		if cb, ok := entry.builtin.(configuredBuiltinDriver); ok && cb.name == entry.name && (cb.name == DriverText || cb.name == DriverUnion) {
			if shouldSelectBinary(req.Base, req.Ours, req.Theirs, cb.opts.Classification, effectiveMaxInputSize(cb.opts)) {
				if cb.name == DriverUnion {
					effFavor = FavorNone
				}
				entry = opts.Drivers.lookupBuiltinDirect(DriverBinary)
			}
		}
	}

	// Contextual default built-in execution paths preserve exact region-level settlements.
	if !entry.isConfigured && entry.isDefaultContext {
		switch entry.defaultName {
		case DriverBinary:
			res, bErr := executeStdBinary(req, effFavor, DriverBinary, effMaxResult)
			if bErr != nil {
				return Result{}, bErr
			}
			return attachMarkerSizeNotice(res, attrs), nil
		case DriverText:
			if shouldSelectBinary(req.Base, req.Ours, req.Theirs, opts.Classification, effMaxInput) {
				res, bErr := executeStdBinary(req, effFavor, DriverBinary, effMaxResult)
				if bErr != nil {
					return Result{}, bErr
				}
				return attachMarkerSizeNotice(res, attrs), nil
			}
			analysis, aErr := analyzeResolved(ctx, opts, req)
			if aErr != nil {
				return Result{}, aErr
			}
			res, rErr := renderWithDriver(ctx, analysis, RenderOptions{
				Presenter:     opts.Presenter,
				Style:         opts.Style,
				MarkerSize:    effMarkerSize,
				BaseLabel:     req.BaseLabel,
				OursLabel:     req.OursLabel,
				TheirsLabel:   req.TheirsLabel,
				MaxResultSize: opt.Of(effMaxResult),
			}, DriverText)
			if rErr != nil {
				return Result{}, rErr
			}
			return attachMarkerSizeNotice(res, attrs), nil
		case DriverUnion:
			// Built-in union uses FavorNone if its binary decision selects binary, and
			// UnionResolver (even in inner merges!) when text is admitted.
			if shouldSelectBinary(req.Base, req.Ours, req.Theirs, opts.Classification, effMaxInput) {
				res, bErr := executeStdBinary(req, FavorNone, DriverBinary, effMaxResult)
				if bErr != nil {
					return Result{}, bErr
				}
				return attachMarkerSizeNotice(res, attrs), nil
			}
			unionOpts := opts
			unionOpts.Favor = FavorNone
			unionOpts.Resolver = UnionResolver()
			analysis, aErr := analyzeResolved(ctx, unionOpts, req)
			if aErr != nil {
				return Result{}, aErr
			}
			res, rErr := renderWithDriver(ctx, analysis, RenderOptions{
				Presenter:     opts.Presenter,
				Style:         opts.Style,
				MarkerSize:    effMarkerSize,
				BaseLabel:     req.BaseLabel,
				OursLabel:     req.OursLabel,
				TheirsLabel:   req.TheirsLabel,
				MaxResultSize: opt.Of(effMaxResult),
			}, DriverUnion)
			if rErr != nil {
				return Result{}, rErr
			}
			return attachMarkerSizeNotice(res, attrs), nil
		}
	}

	var drv Driver
	if entry.isConfigured {
		drv = entry.configured.Driver
	} else {
		drv = entry.builtin
	}

	drvRes, dErr := drv.MergeContent(ctx, DriverRequest{
		Base:          slices.Clone(req.Base),
		Ours:          slices.Clone(req.Ours),
		Theirs:        slices.Clone(req.Theirs),
		BasePresent:   req.BasePresent.Resolve(true),
		BaseID:        req.BaseID,
		OursID:        req.OursID,
		TheirsID:      req.TheirsID,
		Path:          req.Path,
		BaseLabel:     req.BaseLabel,
		OursLabel:     req.OursLabel,
		TheirsLabel:   req.TheirsLabel,
		Inner:         req.Inner,
		Depth:         req.Depth,
		MarkerSize:    effMarkerSize,
		Favor:         effFavor,
		Style:         opts.Style,
		MaxResultSize: opt.Of(effMaxResult),
	})
	if dErr != nil {
		return Result{}, wrapSeamExecutionError(ctx, SeamDriver, entry.name, req.Path, dErr)
	}

	if err := validateDriverResultHeader(entry.name, req.Path, drvRes); err != nil {
		return Result{}, err
	}
	if drvRes.Conflicts == nil && len(drvRes.Settlements) == 0 {
		if err := checkResultBound(req.Path, entry.name, drvRes.Content, effMaxResult); err != nil {
			return Result{}, err
		}
	}

	baseLines := lines.SplitLines(req.Base)
	oursLines := lines.SplitLines(req.Ours)
	theirsLines := lines.SplitLines(req.Theirs)

	conflicts, resLines, vErr := ValidateDriverResult(baseLines, oursLines, theirsLines, entry.name, req.Path, drvRes)
	if vErr != nil {
		return Result{}, vErr
	}
	if err := checkResultBound(req.Path, entry.name, drvRes.Content, effMaxResult); err != nil {
		return Result{}, err
	}

	outBytes := slices.Clone(drvRes.Content)
	if outBytes == nil {
		outBytes = []byte{}
	}

	var settlements []Settlement
	if drvRes.Settlements != nil {
		if len(drvRes.Settlements) > 0 {
			settlements = slices.Clone(drvRes.Settlements)
			for i := range settlements {
				if settlements[i].Driver == "" {
					settlements[i].Driver = entry.name
				}
			}
		}
	} else if drvRes.Clean {
		settlements = []Settlement{{
			Kind:      SettlementDriver,
			Base:      lines.Range{Start: 0, Count: len(baseLines)},
			Ours:      lines.Range{Start: 0, Count: len(oursLines)},
			Theirs:    lines.Range{Start: 0, Count: len(theirsLines)},
			Result:    lines.Range{Start: 0, Count: len(resLines)},
			Mechanism: "driver:" + entry.name,
			Driver:    entry.name,
		}}
	}

	return attachMarkerSizeNotice(Result{
		Content:        outBytes,
		Clean:          drvRes.Clean,
		BinaryConflict: drvRes.BinaryConflict,
		ConflictCount:  len(conflicts),
		Conflicts:      conflicts,
		Settlements:    settlements,
		Driver:         entry.name,
	}, attrs), nil
}

func executeStdBinary(req Request, favor Favor, driverName string, maxResultSize int64) (Result, error) {
	var chosen []byte
	var clean bool
	var mech string
	var usedFavor Favor

	switch {
	case req.Inner:
		chosen = slices.Clone(req.Base)
		clean = true
		mech = "binary:inner-base"
	case favor == FavorOurs:
		chosen = slices.Clone(req.Ours)
		clean = true
		mech = "binary:ours"
		usedFavor = FavorOurs
	case favor == FavorTheirs:
		chosen = slices.Clone(req.Theirs)
		clean = true
		mech = "binary:theirs"
		usedFavor = FavorTheirs
	default:
		chosen = slices.Clone(req.Ours)
		clean = false
	}

	if err := checkResultBound(req.Path, driverName, chosen, maxResultSize); err != nil {
		return Result{}, err
	}
	if chosen == nil {
		chosen = []byte{}
	}

	baseLines := lines.SplitLines(req.Base)
	oursLines := lines.SplitLines(req.Ours)
	theirsLines := lines.SplitLines(req.Theirs)
	resLines := lines.SplitLines(chosen)

	if clean {
		return Result{
			Content:       chosen,
			Clean:         true,
			ConflictCount: 0,
			Settlements: []Settlement{{
				Kind:      SettlementBinary,
				Base:      lines.Range{Start: 0, Count: len(baseLines)},
				Ours:      lines.Range{Start: 0, Count: len(oursLines)},
				Theirs:    lines.Range{Start: 0, Count: len(theirsLines)},
				Result:    lines.Range{Start: 0, Count: len(resLines)},
				Mechanism: mech,
				Favor:     usedFavor,
				Driver:    driverName,
			}},
			Driver: driverName,
		}, nil
	}

	return Result{
		Content:        chosen,
		Clean:          false,
		BinaryConflict: true,
		ConflictCount:  1,
		Conflicts: []Conflict{{
			Base:   lines.Range{Start: 0, Count: len(baseLines)},
			Ours:   lines.Range{Start: 0, Count: len(oursLines)},
			Theirs: lines.Range{Start: 0, Count: len(theirsLines)},
			Result: lines.Range{Start: 0, Count: len(resLines)},
		}},
		Driver: driverName,
	}, nil
}
