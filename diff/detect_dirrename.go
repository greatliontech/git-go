package diff

import (
	"context"
	"maps"
	"slices"
	"strings"
)

// RelevantSourceReason classifies why a source path is relevant to extended
// merge rename detection.
type RelevantSourceReason int

const (
	// RelevantNoMore indicates the source is no longer needed after directory
	// rename majority is already determinable.
	RelevantNoMore RelevantSourceReason = 0
	// RelevantContent indicates the source's individual rename pairing is
	// needed for three-way content merge.
	RelevantContent RelevantSourceReason = 1
	// RelevantLocation indicates the source is needed only to contribute to
	// directory rename counts.
	RelevantLocation RelevantSourceReason = 2
)

// RemovedDirDecision classifies whether a removed directory is relevant to
// directory rename detection in merge configuration.
type RemovedDirDecision int

const (
	// DirNotRelevant indicates the directory was not removed or is not
	// relevant for directory rename tracking.
	DirNotRelevant RemovedDirDecision = 0
	// DirRelevantForAncestor indicates the directory is tracked only because
	// an ancestor directory is relevant.
	DirRelevantForAncestor RemovedDirDecision = 1
	// DirRelevantForSelf indicates directory rename counts are needed for this
	// directory itself.
	DirRelevantForSelf RemovedDirDecision = 2
)

// KnownPair represents a cached rename or delete from a prior merge side in
// extended merge detection. When NewPath is empty, it represents a known
// delete.
type KnownPair struct {
	OldPath string
	NewPath string
}

// MergeDetectionConfig supplies extended directory-rename detection context for
// three-way merge rename analysis.
type MergeDetectionConfig struct {
	// RelevantSources restricts inexact and basename source candidates to keys
	// present in the map when non-nil, culling RelevantLocation sources once
	// their removed ancestor directories have a strict majority destination.
	RelevantSources map[string]RelevantSourceReason
	// RemovedDirs maps old directory paths to their RemovedDirDecision when
	// non-nil.
	RemovedDirs map[string]RemovedDirDecision
	// KnownPairs supplies previously established rename/delete pairs that seed
	// directory rename counts before the basename pass.
	KnownPairs []KnownPair
	// KeepDirRenameCounts requests that cleaned directory rename counts be
	// returned in DetectionReport.DirRenameCounts.
	KeepDirRenameCounts bool
}

func filterUnneededSources(
	queue []queueEntry,
	srcs []renameSource,
	detectingCopies bool,
	relevant map[string]RelevantSourceReason,
) []renameSource {
	if detectingCopies && relevant == nil {
		return srcs
	}
	kept := srcs[:0]
	for _, src := range srcs {
		if !detectingCopies && queue[src.queueIdx].sourceUses > 0 {
			continue
		}
		if relevant != nil {
			if _, ok := relevant[src.side.Path]; !ok {
				continue
			}
		}
		kept = append(kept, src)
	}
	return kept
}

type dirVoteTally struct {
	targets map[string]int
	unknown int
}

func (t *dirVoteTally) addTarget(dstDir string) {
	if t.targets == nil {
		t.targets = make(map[string]int)
	}
	t.targets[dstDir]++
}

func (t *dirVoteTally) bestTarget() (string, bool) {
	if len(t.targets) == 0 {
		return "", false
	}
	keys := make([]string, 0, len(t.targets))
	for dir := range t.targets {
		keys = append(keys, dir)
	}
	slices.Sort(keys)

	var bestDir string
	bestCount := 0
	for _, dir := range keys {
		if cnt := t.targets[dir]; cnt > bestCount {
			bestCount = cnt
			bestDir = dir
		}
	}
	return bestDir, bestCount > 0
}

func (t *dirVoteTally) hasStrictMajority() bool {
	var first, second int
	for _, cnt := range t.targets {
		if cnt >= first {
			second = first
			first = cnt
		} else if cnt > second {
			second = cnt
		}
	}
	return first > second+t.unknown
}

type dirRenameTracker struct {
	active        bool
	keepCounts    bool
	unmatchedByID map[string]int // destination path -> index in dsts
	votes         map[string]*dirVoteTally
	guesses       map[string]string
	trackedDirs   map[string]bool
	removedDirs   map[string]RemovedDirDecision
}

func newDirRenameTracker(
	dsts []renameDest,
	relevant map[string]RelevantSourceReason,
	removedDirs map[string]RemovedDirDecision,
	mergeCfg *MergeDetectionConfig,
) *dirRenameTracker {
	if removedDirs == nil && relevant == nil {
		return nil
	}
	tr := &dirRenameTracker{
		active:        true,
		keepCounts:    mergeCfg != nil && mergeCfg.KeepDirRenameCounts,
		unmatchedByID: make(map[string]int, len(dsts)),
		votes:         make(map[string]*dirVoteTally),
		guesses:       make(map[string]string),
		removedDirs:   removedDirs,
	}

	if removedDirs != nil {
		tr.trackedDirs = make(map[string]bool, len(removedDirs))
		for dir := range removedDirs {
			tr.trackedDirs[dir] = true
		}
	} else {
		tr.trackedDirs = make(map[string]bool, len(relevant))
		for p := range relevant {
			dir, _ := splitDirBase(p)
			tr.trackedDirs[dir] = true
		}
	}

	for i := range dsts {
		if !dsts[i].matched {
			tr.unmatchedByID[dsts[i].side.Path] = i
			continue
		}
		tr.recordPair(dsts[i].paired.Old.Path, dsts[i].side.Path)
	}

	if mergeCfg != nil {
		for _, kp := range mergeCfg.KnownPairs {
			if kp.NewPath != "" {
				tr.recordPair(kp.OldPath, kp.NewPath)
			}
		}
	}

	for srcDir, tally := range tr.votes {
		if best, ok := tally.bestTarget(); ok {
			tr.guesses[srcDir] = best
		}
	}
	return tr
}

func (tr *dirRenameTracker) tallyFor(srcDir string) *dirVoteTally {
	t := tr.votes[srcDir]
	if t == nil {
		t = &dirVoteTally{}
		tr.votes[srcDir] = t
	}
	return t
}

func (tr *dirRenameTracker) recordPair(oldPath, newPath string) {
	if tr == nil || !tr.active || newPath == "" {
		return
	}
	oldCur, newCur := oldPath, newPath
	for level := 0; ; level++ {
		var oldSeg, newSeg string
		oldCur, oldSeg = splitDirBase(oldCur)
		if tr.trackedDirs != nil && !tr.trackedDirs[oldCur] {
			break
		}
		newCur, newSeg = splitDirBase(newCur)
		if level > 0 && oldSeg != newSeg {
			break
		}

		decision := DirNotRelevant
		if tr.removedDirs != nil {
			decision = tr.removedDirs[oldCur]
		}
		if decision == DirRelevantForSelf || level == 0 {
			tr.tallyFor(oldCur).addTarget(newCur)
		}
		if decision == DirNotRelevant || oldCur == "" || newCur == "" {
			break
		}
	}
}

func (tr *dirRenameTracker) guessDestIndex(oldPath string) int {
	if tr == nil || !tr.active {
		return -1
	}
	oldDir, base := splitDirBase(oldPath)
	newDir, ok := tr.guesses[oldDir]
	if !ok {
		return -1
	}
	candidate := base
	if newDir != "" {
		candidate = newDir + "/" + base
	}
	if idx, ok := tr.unmatchedByID[candidate]; ok {
		return idx
	}
	return -1
}

func (tr *dirRenameTracker) exportCounts() map[string]map[string]int {
	if tr == nil || !tr.active || !tr.keepCounts {
		return nil
	}
	out := make(map[string]map[string]int)
	for srcDir, tally := range tr.votes {
		if tr.trackedDirs != nil && !tr.trackedDirs[srcDir] {
			continue
		}
		if len(tally.targets) > 0 {
			out[srcDir] = maps.Clone(tally.targets)
		}
	}
	return out
}

func findBasenameMatches(
	ctx context.Context,
	srcs []renameSource,
	dsts []renameDest,
	minScore int,
	dirTracker *dirRenameTracker,
	relevant map[string]RelevantSourceReason,
	scorer Scorer,
	content ContentSource,
	acceptPair func(dstIdx, srcIdx int, sc Score, pass DetectionPass),
) (int, error) {
	// Track unique basename occurrences across sources and unmatched destinations
	// (-1 marks a basename that appears more than once).
	uniqueSrc := make(map[string]int, len(srcs))
	for i, src := range srcs {
		_, base := splitDirBase(src.side.Path)
		if _, dup := uniqueSrc[base]; dup {
			uniqueSrc[base] = -1
		} else {
			uniqueSrc[base] = i
		}
	}
	uniqueDst := make(map[string]int, len(dsts))
	for i, dst := range dsts {
		if dst.matched {
			continue
		}
		_, base := splitDirBase(dst.side.Path)
		if _, dup := uniqueDst[base]; dup {
			uniqueDst[base] = -1
		} else {
			uniqueDst[base] = i
		}
	}

	matched := 0
	for i, src := range srcs {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if relevant != nil {
			if _, ok := relevant[src.side.Path]; !ok {
				continue
			}
		}
		_, base := splitDirBase(src.side.Path)
		dstIdx, ok := uniqueDst[base]
		if !ok {
			continue
		}
		srcIdx := uniqueSrc[base]
		if srcIdx == -1 || dstIdx == -1 {
			srcIdx = i
			dstIdx = dirTracker.guessDestIndex(src.side.Path)
		}
		if dstIdx < 0 || dsts[dstIdx].matched {
			continue
		}
		one := srcs[srcIdx].side
		two := dsts[dstIdx].side
		if !IsRegularOrExecutableMode(one.Mode) || !IsRegularOrExecutableMode(two.Mode) {
			continue
		}
		sc, err := scorer.Score(ctx, ScoreRequest{
			Source:       one,
			Destination:  two,
			MinimumScore: minScore,
			Content:      content,
		})
		if err != nil {
			return 0, err
		}
		if sc.Value < minScore {
			continue
		}
		acceptPair(dstIdx, srcIdx, sc, PassBasename)
		matched++
		dirTracker.recordPair(one.Path, two.Path)
	}
	return matched, nil
}

func cullResolvedLocationSources(
	srcs []renameSource,
	dirTracker *dirRenameTracker,
	relevant map[string]RelevantSourceReason,
	removedDirs map[string]RemovedDirDecision,
) []renameSource {
	if removedDirs == nil || relevant == nil || dirTracker == nil || !dirTracker.active {
		return srcs
	}

	// Count remaining undecided sources under each relevant removed directory,
	// including the repository root ("") when tracked in removedDirs.
	for _, src := range srcs {
		dir, _ := splitDirBase(src.side.Path)
		for {
			if removedDirs[dir] == DirNotRelevant {
				break
			}
			dirTracker.tallyFor(dir).unknown++
			if dir == "" {
				break
			}
			dir, _ = splitDirBase(dir)
		}
	}

	// Downgrade any removed directory whose leading target already holds a strict
	// majority even if all remaining undecided sources voted for the runner-up.
	for srcDir, tally := range dirTracker.votes {
		if removedDirs[srcDir] == DirRelevantForSelf && tally.hasStrictMajority() {
			removedDirs[srcDir] = DirRelevantForAncestor
		}
	}

	kept := srcs[:0]
	for _, src := range srcs {
		reason, ok := relevant[src.side.Path]
		if !ok {
			continue
		}
		if reason == RelevantLocation && !ancestorsNeedSelfVotes(src.side.Path, removedDirs) {
			relevant[src.side.Path] = RelevantNoMore
			continue
		}
		kept = append(kept, src)
	}
	return kept
}

func ancestorsNeedSelfVotes(path string, removedDirs map[string]RemovedDirDecision) bool {
	dir, _ := splitDirBase(path)
	for {
		decision := removedDirs[dir]
		if decision == DirNotRelevant {
			return false
		}
		if decision == DirRelevantForSelf {
			return true
		}
		if dir == "" {
			return false
		}
		dir, _ = splitDirBase(dir)
	}
}

func sameBasename(pathA, pathB string) bool {
	_, baseA := splitDirBase(pathA)
	_, baseB := splitDirBase(pathB)
	return baseA == baseB
}

func splitDirBase(p string) (dir, base string) {
	idx := strings.LastIndexByte(p, '/')
	if idx < 0 {
		return "", p
	}
	return p[:idx], p[idx+1:]
}
