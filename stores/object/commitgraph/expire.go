package objcommitgraph

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/commitgraph"
)

// Expire removes an inactive local commit-graph-chain file (when a usable
// standalone info/commit-graph is active) before unlinking any unreferenced
// local info/commit-graphs/*.graph files whose modification time is at most
// opts.ExpireBefore (defaulting to current wall-clock time when zero).
func (s *Store) Expire(ctx context.Context, opts ExpireOptions) (retSummary ExpireSummary, retErr error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if s == nil {
		return ExpireSummary{}, &object.CapabilityUnavailableError{
			Capability: "objcommitgraph.Store",
			Subject:    "objcommitgraph.Store.Expire",
		}
	}
	if err := ctx.Err(); err != nil {
		return ExpireSummary{}, err
	}
	if err := s.checkClosed(SingleGraphPath); err != nil {
		return ExpireSummary{}, err
	}

	cutoff := opts.ExpireBefore
	if cutoff.IsZero() {
		cutoff = s.now()
	}

	singleLock, err := s.acquireGraphLock(ctx, SingleGraphPath, SingleGraphLockPath, true)
	if err != nil {
		return ExpireSummary{}, err
	}
	var chainLock *activeGraphLock
	anyRemoved := false

	defer func() {
		if chainLock != nil {
			if rbErr := chainLock.rollback(); rbErr != nil {
				retErr = combineAbandonCleanup(retErr, ChainFileLockPath, rbErr)
			}
		}
		if rbErr := singleLock.rollback(); rbErr != nil {
			retErr = combineAbandonCleanup(retErr, SingleGraphLockPath, rbErr)
		}
		if anyRemoved {
			s.InvalidateCache()
		}
	}()

	dirInfo, dirErr := s.tree.Lstat(ctx, SplitGraphsDir)
	if dirErr != nil {
		if errors.Is(dirErr, filetree.ErrNoEntry) {
			return ExpireSummary{}, nil
		}
		return ExpireSummary{}, translateTreeError(SplitGraphsDir, dirErr)
	}
	if dirInfo.Kind != filetree.KindDirectory {
		return ExpireSummary{}, &object.StorageFailureError{
			Location: SplitGraphsDir,
			Cause:    errors.New("info/commit-graphs is not a directory"),
		}
	}

	chainLock, err = s.acquireGraphLock(ctx, ChainFilePath, ChainFileLockPath, false)
	if err != nil {
		return ExpireSummary{}, err
	}

	// Recheck current active local layout under exclusion.
	singleBytes, _, singlePresent, err := readConsistentFile(ctx, s.tree, SingleGraphPath)
	if err != nil {
		return ExpireSummary{}, translateTreeError(SingleGraphPath, err)
	}
	singleUsable := false
	if singlePresent {
		f, fErr := openDirectoryLayerFile(s.format, singleBytes, SingleGraphPath)
		if fErr == nil && f.NumBaseGraphs() > 0 {
			fErr = &object.CorruptError{
				Location: SingleGraphPath,
				Detail:   "standalone commit-graph file declares non-zero base graph count",
			}
		}
		if fErr == nil {
			singleUsable = true
		} else if s.opts.Damage == commitgraph.DamageError {
			return ExpireSummary{}, fErr
		}
	}

	chainBytes, _, chainPresent, err := readConsistentFile(ctx, s.tree, ChainFilePath)
	if err != nil {
		return ExpireSummary{}, translateTreeError(ChainFilePath, err)
	}

	activeLocalLayers := make(map[string]bool)
	var candidates []string

	if chainPresent {
		if singleUsable {
			// unlink inactive commit-graph-chain before any.graph layer.
			candidates = append(candidates, ChainFilePath)
		} else {
			checksums, pErr := commitgraph.ParseChainFile(s.format, chainBytes, ChainFilePath)
			if pErr == nil {
				for _, csum := range checksums {
					activeLocalLayers[LayerFilePath(csum)] = true
				}
			} else if s.opts.Damage == commitgraph.DamageError {
				return ExpireSummary{}, toCorruptError(ChainFilePath, pErr)
			} else {
				// Best-effort protect any recognizable hex lines in a damaged chain file.
				for line := range strings.SplitSeq(string(chainBytes), "\n") {
					trimmed := strings.TrimSpace(line)
					if id, idErr := object.ParseID(s.format, strings.ToLower(trimmed)); idErr == nil && !id.IsNull() {
						activeLocalLayers[LayerFilePath(id)] = true
					}
				}
			}
		}
	}
	if !singleUsable && len(s.sources) > 1 {
		activeGraph, gErr := s.discoverGraph(ctx, s.opts.Damage)
		if gErr != nil {
			return ExpireSummary{}, gErr
		}
		if activeChain, ok := activeGraph.(*commitgraph.Chain); ok && activeChain != nil {
			for _, csum := range activeChain.Checksums() {
				activeLocalLayers[LayerFilePath(csum)] = true
			}
		}
	}

	entries, err := s.tree.ReadDir(ctx, SplitGraphsDir)
	if err != nil && !errors.Is(err, filetree.ErrNoEntry) {
		return ExpireSummary{}, translateTreeError(SplitGraphsDir, err)
	}
	slices.SortFunc(entries, func(a, b filetree.EntryInfo) int {
		return strings.Compare(a.Name, b.Name)
	})

	for _, e := range entries {
		if e.Kind != filetree.KindRegular || !strings.HasSuffix(e.Name, ".graph") {
			continue
		}
		relPath := SplitGraphsDir + "/" + e.Name
		if activeLocalLayers[relPath] {
			continue
		}
		if e.HasModTime && e.ModTime.After(cutoff) {
			continue
		}
		candidates = append(candidates, relPath)
	}

	if len(candidates) == 0 {
		return ExpireSummary{}, nil
	}

	var summary ExpireSummary
	for i, relPath := range candidates {
		if err := ctx.Err(); err != nil {
			if i == 0 {
				return ExpireSummary{}, err
			}
			summary.Unapplied = slices.Clone(candidates[i:])
			return summary, err
		}

		removed, uncertain, uErr := s.unlinkExpireCandidate(relPath)
		if uErr != nil {
			if uncertain {
				anyRemoved = true
				summary.Uncertain = relPath
				summary.Unapplied = slices.Clone(candidates[i+1:])
			} else {
				summary.Unapplied = slices.Clone(candidates[i:])
			}
			return summary, uErr
		}
		if removed {
			anyRemoved = true
			summary.Removed = append(summary.Removed, relPath)
		}

		if i+1 < len(candidates) {
			if err := ctx.Err(); err != nil {
				summary.Unapplied = slices.Clone(candidates[i+1:])
				return summary, err
			}
		}
	}

	return summary, nil
}

func (s *Store) unlinkExpireCandidate(relPath string) (removed bool, uncertain bool, err error) {
	relDir := path.Dir(relPath)

	rmErr := s.tree.Remove(context.Background(), relPath)
	if rmErr != nil {
		c := filetree.Classify(rmErr)
		if c.Kind == filetree.KindNoEntry {
			return false, false, nil
		}
		if c.Kind == filetree.KindOutcomeUnknown {
			return false, true, translateTreeError(relPath, rmErr)
		}
		return false, false, translateTreeError(relPath, rmErr)
	}
	if s.opts.afterExpireUnlink != nil {
		s.opts.afterExpireUnlink(relPath)
	}
	if s.opts.syncDir != nil {
		if syncErr := s.opts.syncDir(relDir); syncErr != nil {
			return false, true, &object.OutcomeUnknownError{
				Subject:         relPath,
				RenameCompleted: true,
				Cause:           syncErr,
			}
		}
	}
	return true, false, nil
}
