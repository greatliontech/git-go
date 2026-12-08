package content

import (
	"context"
	"slices"

	"github.com/greatliontech/git-go/diff"
)

// PipelineOptions configures the full post-comparison difference transformation
// and selection pipeline.
type PipelineOptions struct {
	// Break configures optional rewrite breaking.
	Break diff.BreakOptions
	// Detection configures optional rename/copy detection.
	Detection diff.DetectionOptions
	// Search configures optional pickaxe content search.
	Search ContentSearchOptions
	// Ranker optionally supplies a Ranker for stage-5 ordering (see OrderfileRanker).
	Ranker Ranker
	// Rotate configures optional path rotation/skip.
	Rotate RotateOptions
	// StatusFilter optionally supplies a typed StatusFilter.
	StatusFilter StatusFilter
}

// DefaultPipelineOptions returns PipelineOptions populated with standard break,
// detection, and content-search defaults.
func DefaultPipelineOptions() PipelineOptions {
	return PipelineOptions{
		Break:     diff.DefaultBreakOptions(),
		Detection: diff.DefaultDetectionOptions(),
		Search:    DefaultContentSearchOptions(),
	}
}

// PipelineResult holds the final ordered differences and detection report from
// RunPipeline.
type PipelineResult struct {
	Diffs  []diff.TreeDifference
	Report diff.DetectionReport
}

// ValidatePipelineOptions validates all stage options in opts upfront.
func ValidatePipelineOptions(opts PipelineOptions) error {
	if _, _, err := diff.ValidateBreakOptions(opts.Break); err != nil {
		return err
	}
	if _, err := diff.ValidateDetectionOptions(opts.Detection); err != nil {
		return err
	}
	if err := ValidateContentSearchOptions(opts.Search); err != nil {
		return err
	}
	if err := ValidateStatusFilter(opts.StatusFilter); err != nil {
		return err
	}
	return nil
}

// RunPipeline executes the post-comparison transformation and selection stages
// in canonical order:
//  1. Rewrite breaking ([diff.BreakRewrites])
//  2. Rename and copy detection ([diff.Detect])
//  3. Rejoining broken halves ([diff.MergeBroken])
//  4. Content search ([ContentSearch])
//  5. Orderfile / ranker ordering ([OrderByRanker] / [OrderByOrderfile])
//  6. Rotation ([Rotate])
//  7. Status assignment ([ResolveStatus])
//  8. Status filter ([FilterByStatus])
func RunPipeline(ctx context.Context, diffs []diff.TreeDifference, opts PipelineOptions) (PipelineResult, error) {
	if ctx == nil {
		panic("content: nil context.Context in RunPipeline is misuse")
	}
	if fn, ok := opts.Ranker.(RankerFunc); ok && fn == nil {
		opts.Ranker = nil
	}
	opts.Search = normalizeContentSearchOptions(opts.Search)
	if err := ValidatePipelineOptions(opts); err != nil {
		return PipelineResult{}, err
	}
	compileCtx := context.Background()
	if ctx.Err() == nil {
		compileCtx = ctx
	}
	occMatcher := opts.Search.OccurrenceMatcher
	lineMatcher := opts.Search.ChangedLineMatcher
	fromGPattern := false
	if occMatcher == nil && opts.Search.Kind == PickaxeOccurrences {
		var err error
		occMatcher, err = buildOccurrenceMatcher(compileCtx, opts.Search)
		if err != nil {
			return PipelineResult{}, err
		}
	}
	if lineMatcher == nil && opts.Search.Kind == PickaxeChangedLines {
		var err error
		lineMatcher, err = buildChangedLineMatcher(compileCtx, opts.Search)
		if err != nil {
			return PipelineResult{}, err
		}
		fromGPattern = true
	}
	detPolicy, _ := diff.ValidateDetectionOptions(opts.Detection)
	detActive := detPolicy != nil
	if ar, ok := detPolicy.(diff.ActivityReporter); ok {
		detActive = ar.IsDetectionActive()
	}
	if opts.Break.Enabled || detActive {
		if err := diff.ValidateCandidatePaths(diffs, opts.Detection.CopySources); err != nil {
			return PipelineResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return PipelineResult{}, err
	}

	cur := slices.Clone(diffs)
	var err error

	// 1. Rewrite breaking (-B).
	if opts.Break.Enabled {
		cur, err = diff.BreakRewrites(ctx, cur, opts.Break)
		if err != nil {
			return PipelineResult{}, err
		}
	}

	// 2. Rename and copy detection (-M / -C).
	var report diff.DetectionReport
	if detActive {
		report, err = diff.Detect(ctx, cur, opts.Detection)
		if err != nil {
			return PipelineResult{}, err
		}
		cur = report.Differences
	}

	// 3. Rejoin unpaired broken halves.
	if opts.Break.Enabled {
		cur = diff.MergeBroken(cur)
	}

	// 4. Content search (-S / -G / --find-object / direct predicate).
	searchActive := opts.Search.Predicate != nil ||
		occMatcher != nil ||
		lineMatcher != nil ||
		opts.Search.Kind != PickaxeNone
	if searchActive {
		if err := ctx.Err(); err != nil {
			return PipelineResult{}, err
		}
		cur, err = contentSearchPrecompiled(ctx, cur, opts.Search, occMatcher, lineMatcher, fromGPattern)
		if err != nil {
			return PipelineResult{}, err
		}
	}

	// 5. Ordering (Ranker / OrderfileRanker).
	if opts.Ranker != nil {
		cur = OrderByRanker(cur, opts.Ranker)
	}

	// 6. Rotation (--rotate-to / --skip-to).
	if opts.Rotate.Path != "" {
		cur, err = Rotate(cur, opts.Rotate)
		if err != nil {
			return PipelineResult{}, err
		}
	}

	// 7. Status assignment (ResolveStatus).
	cur = ResolveStatus(cur)

	// 8. Status filter.
	if StatusFilterActive(opts.StatusFilter) {
		cur = FilterByStatus(cur, opts.StatusFilter)
	}

	return PipelineResult{
		Diffs:  cur,
		Report: report,
	}, nil
}
