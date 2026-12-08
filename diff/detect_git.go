package diff

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math/bits"
	"slices"

	"github.com/greatliontech/git-go/object"
)

const (
	// DefaultSimilarityMinimum is the default minimum rename/copy similarity score
	// (30000 = 50%) in SchemeGit60000.
	DefaultSimilarityMinimum = 30000

	// DefaultBasenameFactor is the default basename similarity factor (50).
	DefaultBasenameFactor = 50

	// DefaultDiffRenameLimit is the default exhaustive similarity matrix limit
	// (1000) in diff configuration.
	DefaultDiffRenameLimit = 1000

	// DefaultMergeRenameLimit is the default exhaustive similarity matrix limit
	// (7000) in merge configuration.
	DefaultMergeRenameLimit = 7000
)

// DetectionMode selects whether Git detection is off, detects renames only, or
// detects renames and copies.
type DetectionMode uint8

const (
	// DetectNone disables rename and copy detection.
	DetectNone DetectionMode = iota
	// DetectRenames (-M / --find-renames) detects exact, basename, and inexact
	// renames from deleted sources.
	DetectRenames
	// DetectCopies (-C / --find-copies) detects renames and copies from
	// deleted and modified sources (plus unchanged sources when
	// FindCopiesHarder is enabled).
	DetectCopies
)

// String returns a human-readable name for m.
func (m DetectionMode) String() string {
	switch m {
	case DetectNone:
		return "none"
	case DetectRenames:
		return "renames"
	case DetectCopies:
		return "copies"
	default:
		return fmt.Sprintf("DetectionMode(%d)", uint8(m))
	}
}

// GitDetectionOptions configures the standard Git rename and copy detection
// profile without consulting ambient configuration.
type GitDetectionOptions struct {
	// Mode selects DetectNone, DetectRenames (-M), or DetectCopies (-C).
	Mode DetectionMode
	// FindCopiesHarder (--find-copies-harder / -C -C) considers unchanged old-side
	// entries from DetectionOptions.CopySources as copy sources in addition to
	// deleted and modified entries.
	FindCopiesHarder bool
	// MinimumScore is the similarity threshold in 0..60000. Zero means literal 0
	// (-M0%); use DefaultGitDetectionOptions for the default 30000 (50%). A value
	// of 60000 runs only the exact pass.
	MinimumScore int
	// BasenameFactor is the integer factor F in 0..100 for the basename pass
	// minimum score. Zero means literal 0 (basename minimum equals MinimumScore);
	// use DefaultGitDetectionOptions for the default 50.
	BasenameFactor int
	// RenameLimit bounds the exhaustive similarity matrix (`sources * destinations
	// <= limit * limit`). In diff configuration, 0 means unlimited, > 0 bounds the
	// matrix, and negative values fail with ErrInvalidComparisonOptions; use
	// DefaultGitDetectionOptions for the default 1000. In merge configuration,
	// any value <= 0 selects DefaultMergeRenameLimit (7000).
	RenameLimit int
	// ExcludeEmptyBlobs (--no-rename-empty) excludes empty-blob sources and
	// destinations from candidate registration. Merge configuration always excludes
	// empty blobs.
	ExcludeEmptyBlobs bool
	// SingleFollow (--follow) restricts destination registration to the single
	// path when non-empty.
	SingleFollow string
	// Merge enables extended merge rename configuration when non-nil.
	Merge *MergeDetectionConfig
	// Scorer optionally overrides the inexact similarity scorer while keeping
	// the pass structure and tie-breaking. When nil, NewGitScorer is used.
	Scorer Scorer
	// Binary optionally resolves per-path text/binary scoring modes before
	// automatic NUL-byte scanning.
	Binary BinaryResolver
	// BinaryClassifier optionally overrides the automatic 8,000-byte NUL prefix
	// scan when Binary is nil or returns diff.BinaryAuto.
	BinaryClassifier BinaryClassifier
}

// DefaultGitDetectionOptions returns GitDetectionOptions with detection
// disabled (DetectNone) and default similarity threshold (30000 = 50%),
// basename factor (50), and diff rename limit (1000).
func DefaultGitDetectionOptions() GitDetectionOptions {
	return GitDetectionOptions{
		Mode:           DetectNone,
		MinimumScore:   DefaultSimilarityMinimum,
		BasenameFactor: DefaultBasenameFactor,
		RenameLimit:    DefaultDiffRenameLimit,
	}
}

// GitDetectionPolicy returns a DetectionPolicy implementing the standard exact,
// basename, and bounded-matrix rename/copy detection profile.
func GitDetectionPolicy(opts GitDetectionOptions) DetectionPolicy {
	return &gitDetectionPolicy{opts: cloneGitDetectionOptions(opts)}
}

func cloneGitDetectionOptions(opts GitDetectionOptions) GitDetectionOptions {
	if fn, ok := opts.Scorer.(ScorerFunc); ok && fn == nil {
		opts.Scorer = nil
	}
	if fn, ok := opts.Binary.(BinaryResolverFunc); ok && fn == nil {
		opts.Binary = nil
	}
	if fn, ok := opts.BinaryClassifier.(BinaryClassifierFunc); ok && fn == nil {
		opts.BinaryClassifier = nil
	}
	if opts.Merge != nil {
		m := *opts.Merge
		m.RelevantSources = maps.Clone(opts.Merge.RelevantSources)
		m.RemovedDirs = maps.Clone(opts.Merge.RemovedDirs)
		m.KnownPairs = slices.Clone(opts.Merge.KnownPairs)
		opts.Merge = &m
	}
	return opts
}

type gitDetectionPolicy struct {
	opts GitDetectionOptions
}

func (p *gitDetectionPolicy) Name() string {
	if p.opts.Merge != nil {
		return "git-merge"
	}
	return "git"
}

func (p *gitDetectionPolicy) Scheme() ScoreScheme {
	if sc := scorerScheme(p.opts.Scorer); sc != "" {
		return sc
	}
	return SchemeGit60000
}

func (p *gitDetectionPolicy) RequiresCopyInventory() bool {
	return p.opts.FindCopiesHarder
}

func (p *gitDetectionPolicy) IsDetectionActive() bool {
	return p.opts.Mode != DetectNone || p.opts.FindCopiesHarder
}

func (p *gitDetectionPolicy) Validate() error {
	switch p.opts.Mode {
	case DetectNone, DetectRenames, DetectCopies:
	default:
		return &InvalidComparisonOptionsError{
			Option: "Mode",
			Value:  p.opts.Mode.String(),
			Reason: "unknown detection mode",
		}
	}
	if p.opts.MinimumScore < 0 || p.opts.MinimumScore > MaxGitScore {
		return &InvalidComparisonOptionsError{
			Option: "MinimumScore",
			Value:  fmt.Sprintf("%d", p.opts.MinimumScore),
			Reason: "similarity minimum score must be in 0..60000",
		}
	}
	if p.opts.BasenameFactor < 0 || p.opts.BasenameFactor > 100 {
		return &InvalidComparisonOptionsError{
			Option: "BasenameFactor",
			Value:  fmt.Sprintf("%d", p.opts.BasenameFactor),
			Reason: "basename factor must be in 0..100",
		}
	}
	if p.opts.Merge == nil && p.opts.RenameLimit < 0 {
		return &InvalidComparisonOptionsError{
			Option: "RenameLimit",
			Value:  fmt.Sprintf("%d", p.opts.RenameLimit),
			Reason: "diff rename limit must be non-negative",
		}
	}
	wantCopies := p.opts.Mode == DetectCopies || p.opts.FindCopiesHarder
	if p.opts.Merge != nil && wantCopies {
		return &InvalidComparisonOptionsError{
			Option: "Merge",
			Reason: "merge source restrictions cannot be combined with copy detection",
		}
	}
	return nil
}

type queueEntry struct {
	diff           TreeDifference
	origDiffIdx    int // index in req.Differences, or -1 if synthesized from CopySources
	copySourceIdx  int // index in req.CopySources when origDiffIdx == -1
	fromCopySource bool
	sourceUses     int
}

type renameDest struct {
	queueIdx int
	side     Side
	matched  bool
	paired   TreeDifference
	pass     DetectionPass
	srcQIdx  int
}

type renameSource struct {
	queueIdx      int
	side          Side
	retainedScore Score
}

type renameLimitOutcome uint8

const (
	limitWithin renameLimitOutcome = iota
	limitSkipExhaustive
	limitDegradeHarder
)

type similarityCandidate struct {
	srcIdx   int
	dstIdx   int
	score    Score
	sameBase bool
}

func (p *gitDetectionPolicy) Detect(ctx context.Context, req PolicyRequest) (DetectionReport, error) {
	if ctx == nil {
		panic("diff: nil context.Context in DetectionPolicy.Detect is misuse")
	}
	if err := ctx.Err(); err != nil {
		return DetectionReport{}, err
	}
	tracker := resolveBoundTracker(req, p.Name(), p.Scheme())

	wantCopies := p.opts.Mode == DetectCopies || p.opts.FindCopiesHarder
	if !p.IsDetectionActive() {
		return DetectionReport{
			Differences: slices.Clone(req.Differences),
			Evidence:    tracker.snapshotEvidence(),
		}, nil
	}

	if p.opts.Merge != nil {
		for _, d := range req.Differences {
			if d.BrokenPair {
				return DetectionReport{}, &InvalidComparisonOptionsError{
					Option: "Merge",
					Reason: "merge source restrictions cannot be combined with rewrite breaking",
				}
			}
		}
	}

	minimumScore := p.opts.MinimumScore
	basenameFactor := p.opts.BasenameFactor
	renameLimit := p.opts.RenameLimit
	if p.opts.Merge != nil && renameLimit <= 0 {
		renameLimit = DefaultMergeRenameLimit
	}
	excludeEmpty := p.opts.ExcludeEmptyBlobs || p.opts.Merge != nil
	tracker.evidence.ConfiguredLimit = renameLimit

	queue := buildDetectionQueue(req.Differences, req.CopySources, p.opts.FindCopiesHarder)

	var dsts []renameDest
	var srcs []renameSource
	dstByQueueIdx := make(map[int]int)
	var brokenAddInQueue map[string]bool
	var brokenDestByPath map[string]int
	hasBrokenSrc := false

	for qIdx := range queue {
		d := queue[qIdx].diff
		switch {
		case !d.Old.Present:
			if !d.New.Present || d.Status == StatusUnmerged {
				continue
			}
			if d.BrokenPair {
				if brokenAddInQueue == nil {
					brokenAddInQueue = make(map[string]bool)
				}
				brokenAddInQueue[d.New.Path] = true
			}
			if p.opts.SingleFollow != "" && d.New.Path != p.opts.SingleFollow {
				continue
			}
			if excludeEmpty && IsEmptyBlobID(d.New.ID) {
				continue
			}
			dstIdx := len(dsts)
			dsts = append(dsts, renameDest{
				queueIdx: qIdx,
				side:     d.New,
				srcQIdx:  -1,
			})
			dstByQueueIdx[qIdx] = dstIdx
			if d.BrokenPair {
				if brokenDestByPath == nil {
					brokenDestByPath = make(map[string]int)
				}
				brokenDestByPath[d.New.Path] = dstIdx
			}

		case excludeEmpty && IsEmptyBlobID(d.Old.ID):
			continue

		case d.Status != StatusUnmerged && !d.New.Present:
			if d.BrokenPair {
				hasBrokenSrc = true
				if d.Score.Value == 0 && d.Score.Provenance == ScoreProvenanceNone {
					// A broken source below MergeScore is treated as already used by its
					// same-path entry during rename selection.
					queue[qIdx].sourceUses++
				}
			}
			srcs = append(srcs, renameSource{
				queueIdx:      qIdx,
				side:          d.Old,
				retainedScore: d.Score,
			})

		case wantCopies && d.Status != StatusUnmerged && d.Status != StatusRenamed && d.Status != StatusCopied:
			queue[qIdx].sourceUses++
			srcs = append(srcs, renameSource{
				queueIdx:      qIdx,
				side:          d.Old,
				retainedScore: d.Score,
			})
		}
	}

	tracker.evidence.CandidateSources = len(srcs)
	tracker.evidence.CandidateDestinations = len(dsts)

	if len(dsts) == 0 || len(srcs) == 0 {
		tracker.evidence.PassesSkipped = []DetectionPass{PassExact, PassBasename, PassSimilarity}
		tracker.evidence.RemainingSources = len(srcs)
		tracker.evidence.RemainingDestinations = len(dsts)
		return finalizeDetection(p.Name(), p.Scheme(), queue, dsts, dstByQueueIdx, brokenAddInQueue, brokenDestByPath, tracker, nil), nil
	}

	baseScorer := p.opts.Scorer
	if baseScorer == nil {
		baseScorer = NewGitScorer(GitScorerOptions{
			Binary:           p.opts.Binary,
			BinaryClassifier: p.opts.BinaryClassifier,
		})
	}
	scorer := &boundedScorer{
		base:    baseScorer,
		tracker: tracker,
	}

	acceptPair := func(dstIdx, srcIdx int, sc Score, pass DetectionPass) {
		src := srcs[srcIdx]
		dst := &dsts[dstIdx]
		queue[src.queueIdx].sourceUses++
		dst.matched = true
		dst.pass = pass
		dst.srcQIdx = src.queueIdx

		effectiveScore := sc
		if src.side.Path == dst.side.Path {
			effectiveScore = src.retainedScore
		}
		dst.paired = TreeDifference{
			Path:  dst.side.Path,
			Old:   src.side,
			New:   dst.side,
			Score: effectiveScore,
		}
	}

	// Pass 1: Exact object-ID matches.
	tracker.evidence.PassesRun = append(tracker.evidence.PassesRun, PassExact)
	matchedCount := findExactMatches(queue, srcs, dsts, wantCopies, acceptPair)

	if minimumScore == MaxGitScore {
		tracker.evidence.PassesSkipped = append(tracker.evidence.PassesSkipped, PassBasename, PassSimilarity)
		tracker.evidence.RemainingSources = countUnusedSources(queue, srcs)
		tracker.evidence.RemainingDestinations = len(dsts) - matchedCount
		return finalizeDetection(p.Name(), p.Scheme(), queue, dsts, dstByQueueIdx, brokenAddInQueue, brokenDestByPath, tracker, nil), nil
	}

	var dirTracker *dirRenameTracker
	var relevantSources map[string]RelevantSourceReason
	var removedDirs map[string]RemovedDirDecision
	if p.opts.Merge != nil {
		relevantSources = maps.Clone(p.opts.Merge.RelevantSources)
		removedDirs = maps.Clone(p.opts.Merge.RemovedDirs)
	}

	// Pass 2: Source pruning and basename matching.
	if wantCopies || hasBrokenSrc {
		tracker.evidence.PassesSkipped = append(tracker.evidence.PassesSkipped, PassBasename)
		srcs = filterUnneededSources(queue, srcs, wantCopies, relevantSources)
	} else {
		minBasenameScore := BasenameMinimum(minimumScore, basenameFactor)
		srcs = filterUnneededSources(queue, srcs, false, nil)
		dirTracker = newDirRenameTracker(dsts, relevantSources, removedDirs, p.opts.Merge)
		tracker.evidence.PassesRun = append(tracker.evidence.PassesRun, PassBasename)

		baseMatches, err := findBasenameMatches(
			ctx,
			srcs,
			dsts,
			minBasenameScore,
			dirTracker,
			relevantSources,
			scorer,
			tracker,
			acceptPair,
		)
		if err != nil {
			return DetectionReport{}, err
		}
		matchedCount += baseMatches

		srcs = filterUnneededSources(queue, srcs, false, relevantSources)
		srcs = cullResolvedLocationSources(srcs, dirTracker, relevantSources, removedDirs)
	}

	remainingDsts := len(dsts) - matchedCount
	remainingSrcs := len(srcs)
	tracker.evidence.RemainingSources = remainingSrcs
	tracker.evidence.RemainingDestinations = remainingDsts

	if remainingDsts == 0 || remainingSrcs == 0 {
		tracker.evidence.PassesSkipped = append(tracker.evidence.PassesSkipped, PassSimilarity)
		return finalizeDetection(p.Name(), p.Scheme(), queue, dsts, dstByQueueIdx, brokenAddInQueue, brokenDestByPath, tracker, dirTracker), nil
	}

	// Enforce rename limit and optional degradation of harder copy detection.
	skipUnmodified := false
	outcome, suggested := evaluateRenameLimit(remainingDsts, remainingSrcs, srcs, queue, renameLimit, p.opts.FindCopiesHarder)
	switch outcome {
	case limitSkipExhaustive:
		tracker.evidence.ExhaustiveSkipped = true
		tracker.evidence.SuggestedLimit = suggested
		tracker.evidence.RemainingUnknown = true
		tracker.evidence.PassesSkipped = append(tracker.evidence.PassesSkipped, PassSimilarity)
		return finalizeDetection(p.Name(), p.Scheme(), queue, dsts, dstByQueueIdx, brokenAddInQueue, brokenDestByPath, tracker, dirTracker), nil
	case limitDegradeHarder:
		tracker.evidence.DegradedHarderCopies = true
		tracker.evidence.SuggestedLimit = suggested
		skipUnmodified = true
	}

	// Pass 3: Exhaustive similarity scoring and greedy highest-score assignment.
	tracker.evidence.PassesRun = append(tracker.evidence.PassesRun, PassSimilarity)
	simMatches, err := runSimilarityPass(
		ctx,
		queue,
		srcs,
		dsts,
		minimumScore,
		wantCopies,
		skipUnmodified,
		scorer,
		tracker,
		dirTracker,
		acceptPair,
	)
	if err != nil {
		return DetectionReport{}, err
	}
	matchedCount += simMatches

	tracker.evidence.RemainingSources = countUnusedSources(queue, srcs)
	tracker.evidence.RemainingDestinations = len(dsts) - matchedCount

	return finalizeDetection(p.Name(), p.Scheme(), queue, dsts, dstByQueueIdx, brokenAddInQueue, brokenDestByPath, tracker, dirTracker), nil
}

func buildDetectionQueue(diffs []TreeDifference, copySources []Side, findCopiesHarder bool) []queueEntry {
	if !findCopiesHarder || len(copySources) == 0 {
		q := make([]queueEntry, len(diffs))
		for i, d := range diffs {
			q[i] = queueEntry{
				diff:          d,
				origDiffIdx:   i,
				copySourceIdx: -1,
			}
		}
		return q
	}

	seenOldPath := make(map[string]bool, len(diffs))
	for _, d := range diffs {
		if d.Old.Present {
			seenOldPath[d.Old.Path] = true
		}
	}

	q := make([]queueEntry, 0, len(diffs)+len(copySources))
	diffIdx := 0
	for csIdx, cs := range copySources {
		if !cs.Present {
			continue
		}
		for diffIdx < len(diffs) {
			d := diffs[diffIdx]
			dPath := EffectivePath(d)
			dIsDir := (d.Old.Present && d.Old.Mode == object.ModeDir) || (d.New.Present && d.New.Mode == object.ModeDir)
			if CompareTreePaths(dPath, dIsDir, cs.Path, cs.Mode == object.ModeDir) < 0 {
				q = append(q, queueEntry{
					diff:          d,
					origDiffIdx:   diffIdx,
					copySourceIdx: -1,
				})
				diffIdx++
			} else {
				break
			}
		}
		if seenOldPath[cs.Path] {
			for diffIdx < len(diffs) && EffectivePath(diffs[diffIdx]) == cs.Path {
				q = append(q, queueEntry{
					diff:          diffs[diffIdx],
					origDiffIdx:   diffIdx,
					copySourceIdx: -1,
				})
				diffIdx++
			}
			continue
		}
		q = append(q, queueEntry{
			diff: TreeDifference{
				Path:   cs.Path,
				Old:    cs,
				New:    cs,
				Status: StatusUnknown,
			},
			origDiffIdx:    -1,
			copySourceIdx:  csIdx,
			fromCopySource: true,
		})
	}
	for ; diffIdx < len(diffs); diffIdx++ {
		q = append(q, queueEntry{
			diff:          diffs[diffIdx],
			origDiffIdx:   diffIdx,
			copySourceIdx: -1,
		})
	}
	return q
}

func exactModesCompatible(srcMode, dstMode object.Mode) bool {
	if IsRegularOrExecutableMode(srcMode) && IsRegularOrExecutableMode(dstMode) {
		return true
	}
	sm, ok1 := InterpretedMode(srcMode)
	if !ok1 {
		sm = srcMode
	}
	dm, ok2 := InterpretedMode(dstMode)
	if !ok2 {
		dm = dstMode
	}
	return sm == dm
}

func findExactMatches(
	queue []queueEntry,
	srcs []renameSource,
	dsts []renameDest,
	wantCopies bool,
	acceptPair func(dstIdx, srcIdx int, sc Score, pass DetectionPass),
) int {
	byID := make(map[object.ID][]int, len(srcs))
	for srcIdx, src := range srcs {
		if src.side.ID.IsAbsent() {
			continue
		}
		byID[src.side.ID] = append(byID[src.side.ID], srcIdx)
	}

	matched := 0
	for dstIdx := range dsts {
		target := dsts[dstIdx].side
		if target.ID.IsAbsent() {
			continue
		}
		candidates := byID[target.ID]
		if len(candidates) == 0 {
			continue
		}

		bestSrcIdx := -1
		bestRank := -1
		for _, srcIdx := range candidates {
			src := srcs[srcIdx]
			if !exactModesCompatible(src.side.Mode, target.Mode) {
				continue
			}
			used := queue[src.queueIdx].sourceUses > 0
			if used && !wantCopies {
				continue
			}
			rank := 0
			if !used {
				rank++
			}
			if sameBasename(src.side.Path, target.Path) {
				rank++
			}
			if rank > bestRank {
				bestSrcIdx = srcIdx
				bestRank = rank
				if rank == 2 {
					break
				}
			}
		}
		if bestSrcIdx >= 0 {
			acceptPair(dstIdx, bestSrcIdx, GitScore(MaxGitScore), PassExact)
			matched++
		}
	}
	return matched
}

func evaluateRenameLimit(
	numDestinations, numSources int,
	srcs []renameSource,
	queue []queueEntry,
	renameLimit int,
	findCopiesHarder bool,
) (renameLimitOutcome, int) {
	if renameLimit <= 0 {
		return limitWithin, 0
	}
	limHi, limLo := bits.Mul64(uint64(renameLimit), uint64(renameLimit))
	if prodLE128(uint64(numDestinations), uint64(numSources), limHi, limLo) {
		return limitWithin, 0
	}
	suggested := max(numSources, numDestinations)
	if !findCopiesHarder {
		return limitSkipExhaustive, suggested
	}
	changedSources := 0
	for _, src := range srcs {
		if !queue[src.queueIdx].fromCopySource {
			changedSources++
		}
	}
	if prodLE128(uint64(numDestinations), uint64(changedSources), limHi, limLo) {
		return limitDegradeHarder, suggested
	}
	return limitSkipExhaustive, suggested
}

func prodLE128(a, b, limHi, limLo uint64) bool {
	hi, lo := bits.Mul64(a, b)
	return hi < limHi || (hi == limHi && lo <= limLo)
}

func runSimilarityPass(
	ctx context.Context,
	queue []queueEntry,
	srcs []renameSource,
	dsts []renameDest,
	minimumScore int,
	wantCopies bool,
	skipUnmodified bool,
	scorer Scorer,
	content ContentSource,
	dirTracker *dirRenameTracker,
	acceptPair func(dstIdx, srcIdx int, sc Score, pass DetectionPass),
) (int, error) {
	var candidates []similarityCandidate

	for dstIdx := range dsts {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if dsts[dstIdx].matched {
			continue
		}
		target := dsts[dstIdx].side
		if !IsRegularOrExecutableMode(target.Mode) {
			continue
		}
		for srcIdx, src := range srcs {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if skipUnmodified && queue[src.queueIdx].fromCopySource {
				continue
			}
			if !IsRegularOrExecutableMode(src.side.Mode) {
				continue
			}
			sc, err := scorer.Score(ctx, ScoreRequest{
				Source:       src.side,
				Destination:  target,
				MinimumScore: minimumScore,
				Content:      content,
			})
			if err != nil {
				return 0, err
			}
			if sc.Value < minimumScore {
				continue
			}
			if sc.Scheme == "" && sc.Provenance == ScoreProvenanceNone {
				sc = GitScore(sc.Value)
			}
			candidates = append(candidates, similarityCandidate{
				srcIdx:   srcIdx,
				dstIdx:   dstIdx,
				score:    sc,
				sameBase: sameBasename(src.side.Path, target.Path),
			})
		}
	}

	if len(candidates) == 0 {
		return 0, nil
	}

	slices.SortFunc(candidates, func(a, b similarityCandidate) int {
		if c := cmp.Compare(b.score.Value, a.score.Value); c != 0 {
			return c
		}
		if a.sameBase != b.sameBase {
			if a.sameBase {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.dstIdx, b.dstIdx); c != 0 {
			return c
		}
		return cmp.Compare(a.srcIdx, b.srcIdx)
	})

	assign := func(allowReuse bool) int {
		count := 0
		for _, cand := range candidates {
			if dsts[cand.dstIdx].matched {
				continue
			}
			src := srcs[cand.srcIdx]
			if !allowReuse && queue[src.queueIdx].sourceUses > 0 {
				continue
			}
			acceptPair(cand.dstIdx, cand.srcIdx, cand.score, PassSimilarity)
			count++
			dirTracker.recordPair(src.side.Path, dsts[cand.dstIdx].side.Path)
		}
		return count
	}

	matched := assign(false)
	if wantCopies {
		matched += assign(true)
	}
	return matched, nil
}

func finalizeDetection(
	policyName string,
	scheme ScoreScheme,
	queue []queueEntry,
	dsts []renameDest,
	dstByQueueIdx map[int]int,
	brokenAddInQueue map[string]bool,
	brokenDestByPath map[string]int,
	tracker *boundTracker,
	dirTracker *dirRenameTracker,
) DetectionReport {
	type emittedEntry struct {
		diff    TreeDifference
		srcQIdx int
		isPair  bool
		dstIdx  int
	}

	emitted := make([]emittedEntry, 0, len(queue))
	var consumedDelIndices []int
	var consumedDstIndices []int

	for qIdx := range queue {
		qe := &queue[qIdx]
		d := qe.diff

		if d.Status == StatusUnmerged {
			emitted = append(emitted, emittedEntry{diff: d, srcQIdx: qIdx})
			continue
		}
		if !d.Old.Present && d.New.Present {
			if dstIdx, ok := dstByQueueIdx[qIdx]; ok && dsts[dstIdx].matched {
				emitted = append(emitted, emittedEntry{
					diff:    dsts[dstIdx].paired,
					srcQIdx: dsts[dstIdx].srcQIdx,
					isPair:  true,
					dstIdx:  dstIdx,
				})
				if qe.origDiffIdx >= 0 {
					consumedDstIndices = append(consumedDstIndices, qe.origDiffIdx)
				}
			} else {
				emitted = append(emitted, emittedEntry{diff: d, srcQIdx: qIdx})
			}
			continue
		}
		if d.Old.Present && !d.New.Present {
			drop := false
			if d.BrokenPair && brokenAddInQueue[d.Old.Path] {
				// Drop the broken deletion half only when its same-path addition mate
				// was paired with another source; otherwise keep both halves so
				// MergeBroken can rejoin them into a modification.
				if mateDstIdx, ok := brokenDestByPath[d.Old.Path]; ok && dsts[mateDstIdx].matched {
					drop = true
				}
			} else if qe.sourceUses > 0 {
				drop = true
			}
			if drop {
				if qe.origDiffIdx >= 0 {
					consumedDelIndices = append(consumedDelIndices, qe.origDiffIdx)
				}
			} else {
				emitted = append(emitted, emittedEntry{diff: d, srcQIdx: qIdx})
			}
			continue
		}
		if !qe.fromCopySource && ComputeStructuralStatus(d) != StatusUnknown {
			emitted = append(emitted, emittedEntry{diff: d, srcQIdx: qIdx})
		}
	}

	// If both halves of a broken same-path pair survived unpaired, rejoining them
	// keeps the old path modified in the tree, so any other destination paired
	// with that source becomes a Copy ('C') rather than a Rename ('R').
	survivingBrokenDel := make(map[string]int)
	survivingBrokenAdd := make(map[string]bool)
	for _, entry := range emitted {
		if entry.diff.BrokenPair && entry.diff.Old.Path == entry.diff.New.Path {
			if entry.diff.Old.Present && !entry.diff.New.Present {
				survivingBrokenDel[entry.diff.Old.Path] = entry.srcQIdx
			} else if !entry.diff.Old.Present && entry.diff.New.Present {
				survivingBrokenAdd[entry.diff.New.Path] = true
			}
		}
	}
	for path, delQIdx := range survivingBrokenDel {
		if survivingBrokenAdd[path] {
			queue[delQIdx].sourceUses++
		}
	}

	consumedDelSet := make(map[int]bool, len(consumedDelIndices))
	for _, idx := range consumedDelIndices {
		consumedDelSet[idx] = true
	}

	outDiffs := make([]TreeDifference, 0, len(emitted))
	var pairEvidences []PairEvidence

	for _, entry := range emitted {
		d := entry.diff
		if entry.isPair {
			dst := dsts[entry.dstIdx]
			srcQE := queue[dst.srcQIdx]
			if d.Old.Path == d.New.Path {
				d.Status = ComputeStructuralStatus(d)
			} else {
				queue[entry.srcQIdx].sourceUses--
				if queue[entry.srcQIdx].sourceUses > 0 {
					d.Status = StatusCopied
				} else {
					d.Status = StatusRenamed
				}
			}
			srcIdx := srcQE.origDiffIdx
			fromCopyInv := false
			if srcQE.fromCopySource {
				srcIdx = srcQE.copySourceIdx
				fromCopyInv = true
			}
			dstOrigIdx := queue[dst.queueIdx].origDiffIdx
			ev := PairEvidence{
				PolicyName:        policyName,
				Pass:              dst.pass,
				SourceIndex:       srcIdx,
				FromCopyInventory: fromCopyInv,
				DestinationIndex:  dstOrigIdx,
				Source:            d.Old,
				Destination:       d.New,
				Score:             d.Score,
				SourceConsumed:    !fromCopyInv && srcIdx >= 0 && consumedDelSet[srcIdx],
			}
			pairEvidences = append(pairEvidences, ev)
			evCopy := ev
			d.Evidence = &evCopy
		}
		outDiffs = append(outDiffs, d)
	}

	ev := tracker.snapshotEvidence()
	ev.PolicyName = policyName
	ev.ScoreScheme = scheme
	ev.Pairs = pairEvidences
	ev.ConsumedDeletionIndices = consumedDelIndices
	ev.ConsumedDestinationIndices = consumedDstIndices

	return DetectionReport{
		Differences:     outDiffs,
		Evidence:        ev,
		DirRenameCounts: dirTracker.exportCounts(),
	}
}

func countUnusedSources(queue []queueEntry, srcs []renameSource) int {
	n := 0
	for _, s := range srcs {
		if queue[s.queueIdx].sourceUses == 0 {
			n++
		}
	}
	return n
}
