package diff

import (
	"context"
	"fmt"
	"math/bits"
)

const (
	// MinBreakSize is the 400-byte minimum size threshold below which a same-path
	// regular-blob modification is not broken.
	MinBreakSize uint64 = 400

	// DefaultBreakScore is the default minimum rewrite break score (30000 = 50%) in
	// SchemeGit60000.
	DefaultBreakScore = 30000

	// DefaultMergeScore is the default minimum deletion score (36000 = 60%) for
	// retaining a rewrite score when rejoining unpaired broken halves.
	DefaultMergeScore = 36000
)

// BreakOptions configures rewrite breaking (`-B[<n>][/<m>]`) without consulting
// ambient configuration.
type BreakOptions struct {
	// Enabled turns on rewrite breaking when true (default false).
	Enabled bool
	// BreakScore is the minimum edit/deletion score in 0..60000 required to
	// break a same-path pair. Zero means literal 0 (-B0%); use
	// DefaultBreakOptions() for the default 30000 (50%).
	BreakScore int
	// MergeScore is the minimum deletion score in 0..60000 required to retain
	// the rewrite score on a broken deletion or rejoined modification. Zero
	// means literal 0 (-B/0%); use DefaultBreakOptions() for the default
	// 36000 (60%).
	MergeScore int
	// Content supplies blob sizes and content bytes. When nil,
	// diff.EntryContentSource() is used to resolve Side.Entry objects.
	Content ContentSource
	// Binary optionally resolves per-path text/binary scoring modes before
	// automatic NUL-byte scanning.
	Binary BinaryResolver
	// BinaryClassifier optionally overrides the automatic 8,000-byte NUL prefix
	// scan when Binary is nil or returns diff.BinaryAuto.
	BinaryClassifier BinaryClassifier
}

// DefaultBreakOptions returns BreakOptions with Enabled false, BreakScore
// DefaultBreakScore (30000 = 50%), and MergeScore DefaultMergeScore (36000 =
// 60%).
func DefaultBreakOptions() BreakOptions {
	return BreakOptions{
		Enabled:    false,
		BreakScore: DefaultBreakScore,
		MergeScore: DefaultMergeScore,
	}
}

// ValidateBreakOptions validates opts and returns the effective break and merge
// scores in 0..60000, preserving 0 as literal 0 (-B0%/0%).
func ValidateBreakOptions(opts BreakOptions) (breakScore, mergeScore int, err error) {
	if opts.BreakScore < 0 || opts.BreakScore > MaxGitScore {
		return 0, 0, &InvalidComparisonOptionsError{
			Option: "BreakScore",
			Value:  fmt.Sprintf("%d", opts.BreakScore),
			Reason: "break score must be in 0..60000",
		}
	}
	if opts.MergeScore < 0 || opts.MergeScore > MaxGitScore {
		return 0, 0, &InvalidComparisonOptionsError{
			Option: "MergeScore",
			Value:  fmt.Sprintf("%d", opts.MergeScore),
			Reason: "merge score must be in 0..60000",
		}
	}
	return opts.BreakScore, opts.MergeScore, nil
}

// ShouldBreakDecision holds the intermediate byte/score quantities and final
// rewrite-breaking decision for a same-path blob pair.
type ShouldBreakDecision struct {
	Break         bool
	DeletionScore int
	EditScore     int
	SourceSize    uint64
	DestSize      uint64
	CopiedBytes   uint64
	AddedBytes    uint64
	RemovedBytes  uint64
}

// ShouldBreak evaluates whether a same-path blob modification (oldSide,
// newSide) should be broken into a deletion and addition under opts.
func ShouldBreak(ctx context.Context, oldSide, newSide Side, opts BreakOptions) (ShouldBreakDecision, error) {
	if ctx == nil {
		panic("diff: nil context.Context in ShouldBreak is misuse")
	}
	breakScore, _, err := ValidateBreakOptions(opts)
	if err != nil {
		return ShouldBreakDecision{}, err
	}
	if err := ctx.Err(); err != nil {
		return ShouldBreakDecision{}, err
	}

	if !oldSide.Present || !newSide.Present || oldSide.Path != newSide.Path {
		return ShouldBreakDecision{}, nil
	}
	if !IsBlobEntryMode(oldSide.Mode) || !IsBlobEntryMode(newSide.Mode) {
		return ShouldBreakDecision{}, nil
	}

	// Regular/non-regular (symlink) transitions break outright without reading
	// blob sizes or content.
	if IsRegularOrExecutableMode(oldSide.Mode) != IsRegularOrExecutableMode(newSide.Mode) {
		return ShouldBreakDecision{
			Break:         true,
			DeletionScore: MaxGitScore,
			EditScore:     MaxGitScore,
		}, nil
	}

	if oldSide.ID.IsSet() && !oldSide.ID.IsNull() && oldSide.ID == newSide.ID {
		return ShouldBreakDecision{}, nil
	}

	content := opts.Content
	if content == nil {
		content = EntryContentSource()
	}

	oldCtx := WithSideDirection(ctx, false)
	newCtx := WithSideDirection(ctx, true)

	// Obtain both sizes via Size(ctx) before opening content streams.
	srcSize, err := content.Size(oldCtx, oldSide)
	if err != nil {
		return ShouldBreakDecision{}, err
	}
	dstSize, err := content.Size(newCtx, newSide)
	if err != nil {
		return ShouldBreakDecision{}, err
	}

	maxSize := max(srcSize, dstSize)
	if maxSize < MinBreakSize || srcSize == 0 {
		return ShouldBreakDecision{
			SourceSize: srcSize,
			DestSize:   dstSize,
		}, nil
	}

	srcData, err := content.Read(oldCtx, oldSide)
	if err != nil {
		return ShouldBreakDecision{}, err
	}
	dstData, err := content.Read(newCtx, newSide)
	if err != nil {
		return ShouldBreakDecision{}, err
	}

	srcBin, err := ClassifyScoringBinaryWithClassifier(ctx, oldSide.Path, srcData, opts.Binary, opts.BinaryClassifier)
	if err != nil {
		return ShouldBreakDecision{}, err
	}
	dstBin, err := ClassifyScoringBinaryWithClassifier(ctx, newSide.Path, dstData, opts.Binary, opts.BinaryClassifier)
	if err != nil {
		return ShouldBreakDecision{}, err
	}

	srcCopied, literalAdded := CompareSpectrums(
		ComputeSpectrum(srcData, srcBin),
		ComputeSpectrum(dstData, dstBin),
	)

	copied := min(srcCopied, srcSize)
	var added uint64
	if dstSize > copied {
		added = min(literalAdded, dstSize-copied)
	}
	removed := srcSize - copied

	deletionScore := scaledRatio(removed, srcSize, MaxGitScore)
	editScore := scaledSumRatio(removed, added, maxSize, MaxGitScore)

	return ShouldBreakDecision{
		Break:         deletionScore > breakScore || editScore >= breakScore,
		DeletionScore: deletionScore,
		EditScore:     editScore,
		SourceSize:    srcSize,
		DestSize:      dstSize,
		CopiedBytes:   copied,
		AddedBytes:    added,
		RemovedBytes:  removed,
	}, nil
}

// scaledRatio computes floor(num * scale / den) without 64-bit intermediate
// multiplication overflow. Caller guarantees den > 0 and num <= den.
func scaledRatio(num, den uint64, scale int) int {
	hi, lo := bits.Mul64(num, uint64(scale))
	q, _ := bits.Div64(hi, lo, den)
	return int(q)
}

// scaledSumRatio computes floor((a + b) * scale / den) without 64-bit overflow
// even when a + b exceeds math.MaxUint64. Caller guarantees den > 0, a <= den,
// and b <= den.
func scaledSumRatio(a, b, den uint64, scale int) int {
	sumLo, carry := bits.Add64(a, b, 0)
	hi, lo := bits.Mul64(sumLo, uint64(scale))
	hi += carry * uint64(scale)
	q, _ := bits.Div64(hi, lo, den)
	return int(q)
}

// BreakRewrites splits eligible same-path blob modifications in diffs into
// broken deletion and addition halves according to opts, leaving all other
// differences intact.
func BreakRewrites(ctx context.Context, diffs []TreeDifference, opts BreakOptions) ([]TreeDifference, error) {
	if ctx == nil {
		panic("diff: nil context.Context in BreakRewrites is misuse")
	}
	_, mergeScore, err := ValidateBreakOptions(opts)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(diffs) == 0 {
		return nil, nil
	}
	if err := ValidateCandidatePaths(diffs, nil); err != nil {
		return nil, err
	}

	out := make([]TreeDifference, 0, len(diffs))
	for _, d := range diffs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if d.Status != StatusUnmerged &&
			d.Old.Present && d.New.Present &&
			d.Old.Path == d.New.Path &&
			IsBlobEntryMode(d.Old.Mode) && IsBlobEntryMode(d.New.Mode) {
			dec, err := ShouldBreak(ctx, d.Old, d.New, opts)
			if err != nil {
				return nil, err
			}
			if dec.Break {
				var retainedScore Score
				if dec.DeletionScore >= mergeScore {
					retainedScore = GitScore(dec.DeletionScore)
				}
				delHalf := TreeDifference{
					Path: d.Old.Path,
					Old:  d.Old,
					New: Side{
						Present: false,
						Path:    d.Old.Path,
						Provenance: EntryProvenance{
							Available:           d.Old.Provenance.Available,
							FromReplacement:     d.Old.Provenance.FromReplacement,
							ReplacementRootPath: d.Old.Provenance.ReplacementRootPath,
						},
					},
					Status:     StatusDeleted,
					Score:      retainedScore,
					BrokenPair: true,
				}
				addHalf := TreeDifference{
					Path: d.New.Path,
					Old: Side{
						Present: false,
						Path:    d.New.Path,
						Provenance: EntryProvenance{
							Available:           d.New.Provenance.Available,
							FromReplacement:     d.New.Provenance.FromReplacement,
							ReplacementRootPath: d.New.Provenance.ReplacementRootPath,
						},
					},
					New:        d.New,
					Status:     StatusAdded,
					Score:      retainedScore,
					BrokenPair: true,
				}
				out = append(out, delHalf, addHalf)
				continue
			}
			d.Score = Score{}
			d.BrokenPair = false
		}
		out = append(out, d)
	}
	return out, nil
}

// MergeBroken rejoins broken deletion and addition halves that survived
// detection unpaired back into their same-path modifications, retaining their
// deletion score only when it reached the retained rewrite minimum.
func MergeBroken(diffs []TreeDifference) []TreeDifference {
	if len(diffs) == 0 {
		return nil
	}

	// Pre-match surviving opposite broken halves per path in FIFO order so
	// rejoining runs in linear time while preserving the earlier half's position.
	partner := make([]int, len(diffs))
	for i := range partner {
		partner[i] = -1
	}
	openDel := make(map[string][]int)
	openAdd := make(map[string][]int)

	for i, d := range diffs {
		if !d.BrokenPair || d.Old.Path != d.New.Path {
			continue
		}
		path := d.Old.Path
		switch {
		case d.Old.Present && !d.New.Present:
			if queue := openAdd[path]; len(queue) > 0 {
				mate := queue[0]
				openAdd[path] = queue[1:]
				partner[mate] = i
				partner[i] = mate
			} else {
				openDel[path] = append(openDel[path], i)
			}
		case !d.Old.Present && d.New.Present:
			if queue := openDel[path]; len(queue) > 0 {
				mate := queue[0]
				openDel[path] = queue[1:]
				partner[mate] = i
				partner[i] = mate
			} else {
				openAdd[path] = append(openAdd[path], i)
			}
		}
	}

	rejoinedPaths := make(map[string]bool)
	out := make([]TreeDifference, 0, len(diffs))

	for i, d := range diffs {
		mate := partner[i]
		if mate >= 0 {
			if mate < i {
				// Already emitted at the earlier half's position.
				continue
			}
			first, second := d, diffs[mate]
			delSide, addSide := first.Old, second.New
			if !first.Old.Present {
				delSide, addSide = second.Old, first.New
			}
			rejoined := TreeDifference{
				Path:  delSide.Path,
				Old:   delSide,
				New:   addSide,
				Score: first.Score,
			}
			rejoined.Status = ComputeStructuralStatus(rejoined)
			out = append(out, rejoined)
			rejoinedPaths[delSide.Path] = true
			continue
		}

		// An unpaired broken half whose peer was consumed elsewhere remains as a
		// standalone deletion or addition without a rewrite score.
		if d.BrokenPair && (!d.Old.Present || !d.New.Present) {
			d.BrokenPair = false
			d.Score = Score{}
		}
		out = append(out, d)
	}

	// Rejoining a broken pair restores the old path as a retained modification in
	// the tree, so any other destination paired against it is classified as a
	// Copy ('C') rather than a Rename ('R').
	if len(rejoinedPaths) > 0 {
		for i := range out {
			if out[i].Status == StatusRenamed && rejoinedPaths[out[i].Old.Path] {
				out[i].Status = StatusCopied
			}
		}
	}
	return out
}
