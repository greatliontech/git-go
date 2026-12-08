package objcommitgraph

import (
	"bytes"
	"context"
	"errors"
	"path"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/revision/commitgraph"
)

type activeGraphLock struct {
	store         *Store
	treeLock      filetree.FileLock
	targetRelPath string
	lockRelPath   string
	held          bool
	committed     bool
}

func (s *Store) acquireGraphLock(
	ctx context.Context,
	targetRelPath string,
	lockRelPath string,
	createParents bool,
) (*activeGraphLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lk, err := s.tree.LockFile(ctx, targetRelPath, filetree.LockOptions{
		WriteOptions: filetree.WriteOptions{
			ReadOnly:      true,
			CreateParents: createParents,
		},
		WaitBound:    0,
		CompanionPID: s.opts.CompanionPID,
	})
	if err != nil {
		if filetree.Classify(err).Kind == filetree.KindLockHeld {
			return nil, &object.LockHeldError{Lock: lockRelPath}
		}
		return nil, translateTreeError(lockRelPath, err)
	}
	return &activeGraphLock{
		store:         s,
		treeLock:      lk,
		targetRelPath: targetRelPath,
		lockRelPath:   lockRelPath,
		held:          true,
	}, nil
}

func (l *activeGraphLock) rollback() error {
	if l == nil || !l.held || l.committed {
		return nil
	}
	l.held = false
	if l.treeLock == nil {
		return nil
	}
	err := l.treeLock.Rollback()
	if err == nil || errors.Is(err, filetree.ErrNoEntry) {
		return nil
	}
	return translateTreeError(l.lockRelPath, err)
}

func (l *activeGraphLock) commit(ctx context.Context, payload []byte, beforeCommit func()) error {
	if l == nil || !l.held || l.committed || l.treeLock == nil {
		return &object.StorageFailureError{
			Location: SingleGraphLockPath,
			Cause:    errors.New("commit-graph lock is not held"),
		}
	}
	if err := ctx.Err(); err != nil {
		return combineAbandonCleanup(err, l.lockRelPath, l.rollback())
	}
	if _, err := l.treeLock.Write(payload); err != nil {
		wErr := translateTreeError(l.lockRelPath, err)
		return combineAbandonCleanup(wErr, l.lockRelPath, l.rollback())
	}
	if err := l.treeLock.Sync(); err != nil {
		sErr := translateTreeError(l.lockRelPath, err)
		return combineAbandonCleanup(sErr, l.lockRelPath, l.rollback())
	}
	if beforeCommit != nil {
		beforeCommit()
	}
	if err := ctx.Err(); err != nil {
		return combineAbandonCleanup(err, l.lockRelPath, l.rollback())
	}
	if err := l.treeLock.Commit(); err != nil {
		l.held = false
		return translateTreeError(l.targetRelPath, err)
	}
	l.committed = true
	l.held = false
	if l.store.opts.syncDir != nil {
		if err := l.store.opts.syncDir(path.Dir(l.targetRelPath)); err != nil {
			return &object.OutcomeUnknownError{
				Subject:         l.targetRelPath,
				RenameCompleted: true,
				Cause:           err,
			}
		}
	}
	return nil
}

func combineAbandonCleanup(priorErr error, cleanupLoc string, cleanupErr error) error {
	if cleanupErr == nil {
		return priorErr
	}
	if priorErr == nil {
		return cleanupErr
	}
	var sf *object.StorageFailureError
	if errors.As(cleanupErr, &sf) && sf != nil {
		cp := *sf
		if cp.PriorCause == nil {
			cp.PriorCause = priorErr
		}
		return &cp
	}
	return &object.StorageFailureError{
		Location:   cleanupLoc,
		Cause:      cleanupErr,
		PriorCause: priorErr,
	}
}

func (s *Store) selectPackObjects(ctx context.Context, packIndexes []string) ([]object.ID, error) {
	var out []object.ID
	for _, idxName := range packIndexes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !strings.HasSuffix(idxName, ".idx") || len(idxName) <= len(".idx") {
			return nil, &commitgraph.InvalidOptionsError{
				Option: "PackIndexes",
				Value:  idxName,
				Reason: "pack index name must end in .idx",
			}
		}
		relPath := "pack/" + idxName
		idxBytes, _, present, err := readConsistentFile(ctx, s.tree, relPath)
		if err != nil {
			return nil, translateTreeError(relPath, err)
		}
		if !present {
			return nil, &commitgraph.InvalidOptionsError{
				Option: "PackIndexes",
				Value:  idxName,
				Reason: "pack index does not exist in object directory",
			}
		}
		idxView, err := pack.OpenIndexView(s.format, idxBytes)
		if err != nil {
			return nil, &commitgraph.InvalidOptionsError{
				Option: "PackIndexes",
				Value:  idxName,
				Reason: "unreadable pack index",
				Cause:  err,
			}
		}
		count := idxView.OffsetRankCount()
		for rank := range count {
			entryIdx := idxView.EntryIndexAtOffsetRank(rank)
			out = append(out, idxView.Entry(int(entryIdx)).ID)
		}
	}
	return out, nil
}

// WriteCommitGraph implements [CommitGraphWriter], delegating to [Store.Write].
func (s *Store) WriteCommitGraph(ctx context.Context, opts WriteOptions) (WriteResult, error) {
	return s.Write(ctx, opts)
}

// Write builds and durably publishes a standalone or split commit-graph update
// under serialized zero-wait lockfiles, returning a [WriteResult] with its
// [UpdateSummary].
func (s *Store) Write(ctx context.Context, opts WriteOptions) (retRes WriteResult, retErr error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}

	// 1. Invalid tree path check before capability, option, ID, or cancel checks.
	for _, idxName := range opts.PackIndexes {
		if err := validatePackIndexTreePath(idxName); err != nil {
			return WriteResult{}, err
		}
	}

	// 2. Missing required capability check.
	if s == nil {
		return WriteResult{}, &object.CapabilityUnavailableError{
			Capability: "objcommitgraph.Store",
			Subject:    "objcommitgraph.Store.Write",
		}
	}
	checkScanner := opts.Selection == commitgraph.SelectAllHeld && len(opts.PackIndexes) == 0 && len(opts.Commits) == 0
	if checkScanner {
		authBase := commitgraph.UnwrapAuthoritativeReader(s.base)
		if _, ok := object.UnwrapAs[object.Scanner](authBase); !ok {
			if _, okOrig := object.UnwrapAs[object.Scanner](s.base); !okOrig {
				return WriteResult{}, &object.CapabilityUnavailableError{
					Capability: "object.Scanner",
					Subject:    "objcommitgraph.Store.Write",
				}
			}
		}
	}

	// 3–6. Validate options, format, supplied IDs, and already-raised cancellation.
	if err := PreflightWrite(ctx, s.format, opts); err != nil {
		return WriteResult{}, err
	}
	effectiveSelection, err := opts.resolveSelection()
	if err != nil {
		return WriteResult{}, err
	}
	if err := s.checkClosed(SingleGraphPath); err != nil {
		return WriteResult{}, err
	}

	// Shallow repository write no-op.
	boundary, err := s.shallowBoundary(ctx)
	if err != nil {
		return WriteResult{}, err
	}
	if len(boundary) > 0 {
		if err := ctx.Err(); err != nil {
			return WriteResult{}, err
		}
		return WriteResult{
			NoOp:        true,
			ShallowNoOp: true,
		}, nil
	}

	// Acquire info/commit-graph.lock (WaitBound == 0) before inspecting layout.
	singleLock, err := s.acquireGraphLock(ctx, SingleGraphPath, SingleGraphLockPath, true)
	if err != nil {
		return WriteResult{}, err
	}
	var chainLock *activeGraphLock
	var newlyInstalledLayers []string
	subjectChanged := false

	defer func() {
		if retErr != nil && !subjectChanged {
			for i := len(newlyInstalledLayers) - 1; i >= 0; i-- {
				lp := newlyInstalledLayers[i]
				rmErr := s.tree.Remove(context.Background(), lp)
				if rmErr != nil && !errors.Is(rmErr, filetree.ErrNoEntry) {
					retErr = combineAbandonCleanup(retErr, lp, translateTreeError(lp, rmErr))
					retRes = WriteResult{}
				}
			}
		}
		if chainLock != nil {
			if rbErr := chainLock.rollback(); rbErr != nil {
				retErr = combineAbandonCleanup(retErr, ChainFileLockPath, rbErr)
				if !subjectChanged {
					retRes = WriteResult{}
				}
			}
		}
		if rbErr := singleLock.rollback(); rbErr != nil {
			retErr = combineAbandonCleanup(retErr, SingleGraphLockPath, rbErr)
			if !subjectChanged {
				retRes = WriteResult{}
			}
		}
	}()

	if opts.Split != commitgraph.SplitNone {
		chainLock, err = s.acquireGraphLock(ctx, ChainFilePath, ChainFileLockPath, true)
		if err != nil {
			return WriteResult{}, err
		}
	}

	// Resolve pack-index commit selection under the lock before building.
	selectedCommits := slices.Clone(opts.Commits)
	if effectiveSelection == commitgraph.SelectPackCommits {
		if len(opts.PackIndexes) == 0 {
			selectedCommits = nil
		} else {
			selectedCommits, err = s.selectPackObjects(ctx, opts.PackIndexes)
			if err != nil {
				return WriteResult{}, err
			}
		}
	}

	if opts.Split == commitgraph.SplitNone {
		return s.writeStandaloneUnderLock(ctx, singleLock, effectiveSelection, selectedCommits, opts, &subjectChanged)
	}
	return s.writeSplitUnderLocks(
		ctx,
		chainLock,
		effectiveSelection,
		selectedCommits,
		opts,
		&newlyInstalledLayers,
		&subjectChanged,
	)
}

func (s *Store) writeStandaloneUnderLock(
	ctx context.Context,
	singleLock *activeGraphLock,
	effectiveSelection commitgraph.SelectionMode,
	selectedCommits []object.ID,
	opts WriteOptions,
	subjectChanged *bool,
) (WriteResult, error) {
	var existingGraph commitgraph.Graph
	if !opts.IgnoreExisting {
		var err error
		existingGraph, err = s.discoverGraph(ctx, s.opts.Damage)
		if err != nil {
			return WriteResult{}, err
		}
	}

	tier1Opts := commitgraph.WriteOptions{
		Format:                s.format,
		Selection:             effectiveSelection,
		Commits:               selectedCommits,
		Append:                opts.Append,
		OrderByInput:          opts.OrderByInput,
		Split:                 commitgraph.SplitNone,
		ChangedPaths:          opts.ChangedPaths,
		BloomHashVersion:      opts.BloomHashVersion,
		BloomNumHashes:        opts.BloomNumHashes,
		BloomBitsPerEntry:     opts.BloomBitsPerEntry,
		MaxNewFilters:         opts.MaxNewFilters,
		DisableGenerationData: opts.DisableGenerationData,
		Location:              SingleGraphPath,
	}

	var existingSrc commitgraph.Source
	if existingGraph != nil {
		existingSrc = commitgraph.SourceFunc(func(context.Context) (commitgraph.Graph, error) {
			return existingGraph, nil
		})
	}

	built, err := commitgraph.Build(ctx, s.base, existingSrc, tier1Opts)
	if err != nil {
		return WriteResult{}, err
	}
	if built.NoOp {
		var removed []string
		if opts.IgnoreExisting {
			var rmErr error
			removed, rmErr = s.removeAllLocalGraphArtifacts(ctx)
			if rmErr != nil {
				return WriteResult{}, rmErr
			}
			if len(removed) > 0 {
				*subjectChanged = true
				s.InvalidateCache()
			}
		}
		return WriteResult{
			NoOp:        true,
			ShallowNoOp: built.ShallowNoOp,
			EmptyNoOp:   built.EmptyNoOp,
			Summary:     UpdateSummary{Removed: removed},
		}, nil
	}

	leftForExpiry, err := s.collectInactiveLocalSplitFiles(ctx)
	if err != nil {
		return WriteResult{}, err
	}

	if err := singleLock.commit(ctx, built.Bytes, s.opts.beforeChainCommit); err != nil {
		if errors.Is(err, object.ErrOutcomeUnknown) {
			*subjectChanged = true
			s.InvalidateCache()
		}
		return WriteResult{}, err
	}
	*subjectChanged = true
	var removedSplit []string
	if opts.IgnoreExisting && len(leftForExpiry) > 0 {
		cleanupCtx := context.WithoutCancel(ctx)
		for idx, rel := range leftForExpiry {
			if rmErr := s.tree.Remove(cleanupCtx, rel); rmErr == nil {
				removedSplit = append(removedSplit, rel)
			} else if !errors.Is(rmErr, filetree.ErrNoEntry) {
				s.InvalidateCache()
				return WriteResult{
					File:           built.File,
					CoveredCommits: built.CoveredCommits,
					Summary: UpdateSummary{
						Written:       []string{SingleGraphPath},
						LeftForExpiry: slices.Clone(leftForExpiry[idx:]),
						Removed:       removedSplit,
					},
				}, translateTreeError(rel, rmErr)
			}
		}
		leftForExpiry = nil
	}
	s.InvalidateCache()

	return WriteResult{
		File:           built.File,
		CoveredCommits: built.CoveredCommits,
		Summary: UpdateSummary{
			Written:       []string{SingleGraphPath},
			LeftForExpiry: leftForExpiry,
			Removed:       removedSplit,
		},
	}, nil
}

func (s *Store) removeAllLocalGraphArtifacts(ctx context.Context) ([]string, error) {
	var removed []string
	tryRemove := func(rel string) error {
		if err := s.tree.Remove(ctx, rel); err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				return nil
			}
			return translateTreeError(rel, err)
		}
		removed = append(removed, rel)
		return nil
	}
	if err := tryRemove(SingleGraphPath); err != nil {
		return removed, err
	}
	splitFiles, err := s.collectInactiveLocalSplitFiles(ctx)
	if err != nil {
		return removed, err
	}
	for _, rel := range splitFiles {
		if err := tryRemove(rel); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

func (s *Store) collectInactiveLocalSplitFiles(ctx context.Context) ([]string, error) {
	var left []string
	if _, err := s.tree.Lstat(ctx, ChainFilePath); err == nil {
		left = append(left, ChainFilePath)
	} else if !errors.Is(err, filetree.ErrNoEntry) {
		return nil, translateTreeError(ChainFilePath, err)
	}

	entries, err := s.tree.ReadDir(ctx, SplitGraphsDir)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return left, nil
		}
		return nil, translateTreeError(SplitGraphsDir, err)
	}
	var graphFiles []string
	for _, e := range entries {
		if e.Kind == filetree.KindRegular && strings.HasSuffix(e.Name, ".graph") {
			graphFiles = append(graphFiles, SplitGraphsDir+"/"+e.Name)
		}
	}
	slices.Sort(graphFiles)
	left = append(left, graphFiles...)
	return left, nil
}

func (s *Store) writeSplitUnderLocks(
	ctx context.Context,
	chainLock *activeGraphLock,
	effectiveSelection commitgraph.SelectionMode,
	selectedCommits []object.ID,
	opts WriteOptions,
	newlyInstalledLayers *[]string,
	subjectChanged *bool,
) (WriteResult, error) {
	// Check whether a local single-file commit-graph is present so single-to-split
	// conversion can verify and expire it under the lock.
	selectedSingleBytes, selectedSingleInfo, hadLocalSingle, err := readConsistentFile(ctx, s.tree, SingleGraphPath)
	if err != nil {
		return WriteResult{}, translateTreeError(SingleGraphPath, err)
	}

	var selectedSingleID object.ID
	if hadLocalSingle && len(selectedSingleBytes) >= s.format.RawSize() {
		selectedSingleID, _ = object.IDFromRawBytes(s.format, selectedSingleBytes[len(selectedSingleBytes)-s.format.RawSize():])
	}

	var existingGraph commitgraph.Graph
	if !opts.IgnoreExisting {
		var err error
		existingGraph, err = s.discoverGraph(ctx, s.opts.Damage)
		if err != nil {
			return WriteResult{}, err
		}
	}

	var existingLayers []commitgraph.LayerInput
	changedPathsMode := opts.ChangedPaths
	bloomHashVersion := opts.BloomHashVersion
	bloomNumHashes := opts.BloomNumHashes
	bloomBitsPerEntry := opts.BloomBitsPerEntry
	appendMode := opts.Append

	switch g := existingGraph.(type) {
	case *commitgraph.Chain:
		existingLayers = g.LayerInputs()
	case *commitgraph.File:
		if g.Location() == SingleGraphPath {
			existingLayers = []commitgraph.LayerInput{{
				File:     g,
				Location: SingleGraphPath,
				Local:    true,
			}}
		} else {
			// Alternate standalone info/commit-graph cannot be referenced as a
			// graph-<hash>.graph split base or renamed; inherit its Bloom settings
			// and [WriteOptions.Append] commits into a self-contained local split layer.
			var altBloomPtr *commitgraph.BloomSettings
			if bs, ok := g.BloomSettings(); ok {
				altBloomPtr = &bs
			}
			bEnabled, bSettings, rErr := commitgraph.ResolveBloomWriteSettings(
				changedPathsMode,
				bloomHashVersion,
				bloomNumHashes,
				bloomBitsPerEntry,
				altBloomPtr,
			)
			if rErr != nil {
				return WriteResult{}, rErr
			}
			if bEnabled {
				changedPathsMode = commitgraph.ChangedPathsEnabled
				if bSettings.HashVersion == 2 {
					bloomHashVersion = commitgraph.BloomVersion2
				} else {
					bloomHashVersion = commitgraph.BloomVersion1
				}
				bloomNumHashes = bSettings.NumHashes
				bloomBitsPerEntry = bSettings.BitsPerEntry
			} else {
				changedPathsMode = commitgraph.ChangedPathsDisabled
			}
			if appendMode {
				extra, aErr := appendHeldCommitsFromFile(ctx, commitgraph.UnwrapAuthoritativeReader(s.base), g, effectiveSelection, selectedCommits)
				if aErr != nil {
					return WriteResult{}, aErr
				}
				selectedCommits = extra
				if effectiveSelection == commitgraph.SelectAllHeld {
					// SelectAllHeld already scans all held commits, including alternate ones.
					selectedCommits = nil
				} else {
					effectiveSelection = commitgraph.SelectCommits
				}
				appendMode = false
			}
		}
	}

	tier1Opts := commitgraph.WriteOptions{
		Format:                s.format,
		Selection:             effectiveSelection,
		Commits:               selectedCommits,
		Append:                appendMode,
		OrderByInput:          opts.OrderByInput,
		Split:                 opts.Split,
		SizeMultiple:          opts.SizeMultiple,
		MaxCommits:            opts.MaxCommits,
		ChangedPaths:          changedPathsMode,
		BloomHashVersion:      bloomHashVersion,
		BloomNumHashes:        bloomNumHashes,
		BloomBitsPerEntry:     bloomBitsPerEntry,
		MaxNewFilters:         opts.MaxNewFilters,
		DisableGenerationData: opts.DisableGenerationData,
	}

	built, err := commitgraph.BuildSplit(ctx, s.base, existingLayers, tier1Opts)
	if err != nil {
		return WriteResult{}, err
	}
	if built.NoOp {
		if opts.IgnoreExisting {
			removed, rmErr := s.removeAllLocalGraphArtifacts(ctx)
			if rmErr != nil {
				return WriteResult{}, rmErr
			}
			if len(removed) > 0 {
				*subjectChanged = true
				s.InvalidateCache()
			}
			return WriteResult{
				NoOp:        true,
				ShallowNoOp: built.ShallowNoOp,
				EmptyNoOp:   built.EmptyNoOp,
				Summary:     UpdateSummary{Removed: removed},
			}, nil
		}
		if singleFile, isSingle := existingGraph.(*commitgraph.File); isSingle && singleFile != nil {
			return WriteResult{
				NoOp:           true,
				ShallowNoOp:    built.ShallowNoOp,
				EmptyNoOp:      built.EmptyNoOp,
				File:           singleFile,
				Chain:          nil,
				CoveredCommits: collectFileCommits(singleFile),
			}, nil
		}
		var covered []object.ID
		if built.Chain != nil {
			covered = collectChainCommits(built.Chain)
		}
		return WriteResult{
			NoOp:           true,
			ShallowNoOp:    built.ShallowNoOp,
			EmptyNoOp:      built.EmptyNoOp,
			Chain:          built.Chain,
			CoveredCommits: covered,
		}, nil
	}

	var writtenPaths []string
	activeChainLayerPaths := make(map[string]bool, len(built.RetainedBases)+1)

	// 1. Install and make durable any retained local base layer that originated
	// from single-file info/commit-graph and is not yet in info/commit-graphs/.
	for i := range built.RetainedBases {
		rb := &built.RetainedBases[i]
		if !rb.Local {
			continue
		}
		targetRel := LayerFilePath(rb.File.Checksum())
		activeChainLayerPaths[targetRel] = true
		rb.Location = targetRel
		created, existed, iErr := s.installDurableGraphLayer(ctx, targetRel, rb.File.Bytes())
		if iErr != nil {
			return WriteResult{}, iErr
		}
		if created && !existed {
			*newlyInstalledLayers = append(*newlyInstalledLayers, targetRel)
		}
		if created {
			writtenPaths = append(writtenPaths, targetRel)
		}
	}

	// 2. Install and make durable the newly built tip layer.
	newTipRel := LayerFilePath(built.NewLayer.Checksum())
	activeChainLayerPaths[newTipRel] = true
	tipCreated, tipExisted, err := s.installDurableGraphLayer(ctx, newTipRel, built.NewLayerBytes)
	if err != nil {
		return WriteResult{}, err
	}
	if tipCreated && !tipExisted {
		*newlyInstalledLayers = append(*newlyInstalledLayers, newTipRel)
	}
	if tipCreated {
		writtenPaths = append(writtenPaths, newTipRel)
	}

	// Rebuild Chain with canonical layer locations so Chain.Layers()[i].Location()
	// names each layer's on-disk info/commit-graphs/graph-<checksum>.graph path.
	finalTipFile, err := commitgraph.OpenFileAt(s.format, built.NewLayerBytes, newTipRel)
	if err != nil {
		return WriteResult{}, err
	}
	finalInputs := make([]commitgraph.LayerInput, 0, len(built.RetainedBases)+1)
	for _, rb := range built.RetainedBases {
		loc := rb.Location
		f := rb.File
		if rb.Local && f.Location() != loc {
			if reopened, rErr := commitgraph.OpenFileAt(s.format, f.Bytes(), loc); rErr == nil {
				f = reopened
			}
		}
		finalInputs = append(finalInputs, commitgraph.LayerInput{
			File:     f,
			Location: loc,
			Local:    rb.Local,
		})
	}
	finalInputs = append(finalInputs, commitgraph.LayerInput{
		File:     finalTipFile,
		Location: newTipRel,
		Local:    true,
	})
	finalChain, err := commitgraph.OpenChain(s.format, finalInputs)
	if err != nil {
		return WriteResult{}, err
	}

	// 3. Single-to-split conversion recheck and durable unlink.
	var removedPaths []string
	if hadLocalSingle {
		if err := ctx.Err(); err != nil {
			return WriteResult{}, err
		}
		unlinked, uErr := s.verifyAndUnlinkSingleBase(ctx, selectedSingleInfo, selectedSingleBytes, selectedSingleID, subjectChanged)
		if uErr != nil {
			if *subjectChanged {
				return WriteResult{
					Summary: UpdateSummary{
						Written: slices.Clone(writtenPaths),
						Removed: slices.Clone(removedPaths),
					},
				}, uErr
			}
			return WriteResult{}, uErr
		}
		if unlinked {
			removedPaths = append(removedPaths, SingleGraphPath)
		}
		if s.opts.afterSingleUnlink != nil {
			s.opts.afterSingleUnlink()
		}
		if err := ctx.Err(); err != nil {
			s.InvalidateCache()
			return WriteResult{
				Summary: UpdateSummary{
					Written: slices.Clone(writtenPaths),
					Removed: slices.Clone(removedPaths),
				},
			}, err
		}
	}

	// 4. Atomically publish info/commit-graphs/commit-graph-chain via commit-graph-chain.lock.
	if err := chainLock.commit(ctx, built.ChainBytes, s.opts.beforeChainCommit); err != nil {
		if errors.Is(err, object.ErrOutcomeUnknown) {
			*subjectChanged = true
			s.InvalidateCache()
		}
		if *subjectChanged {
			s.InvalidateCache()
			return WriteResult{
				Summary: UpdateSummary{
					Written: slices.Clone(writtenPaths),
					Removed: slices.Clone(removedPaths),
				},
			}, err
		}
		return WriteResult{}, err
	}
	*subjectChanged = true
	writtenPaths = append(writtenPaths, ChainFilePath)
	s.InvalidateCache()

	if opts.IgnoreExisting {
		cleanupCtx := context.WithoutCancel(ctx)
		partialSplitRes := func() WriteResult {
			return WriteResult{
				Chain:          finalChain,
				CoveredCommits: built.CoveredCommits,
				Summary: UpdateSummary{
					Written: writtenPaths,
					Removed: removedPaths,
				},
			}
		}
		if rmErr := s.tree.Remove(cleanupCtx, SingleGraphPath); rmErr == nil {
			removedPaths = append(removedPaths, SingleGraphPath)
		} else if !errors.Is(rmErr, filetree.ErrNoEntry) {
			s.InvalidateCache()
			return partialSplitRes(), translateTreeError(SingleGraphPath, rmErr)
		}
		if entries, dErr := s.tree.ReadDir(cleanupCtx, SplitGraphsDir); dErr == nil {
			for _, e := range entries {
				if e.Kind != filetree.KindRegular || !strings.HasSuffix(e.Name, ".graph") {
					continue
				}
				rel := SplitGraphsDir + "/" + e.Name
				if activeChainLayerPaths[rel] {
					continue
				}
				if rmErr := s.tree.Remove(cleanupCtx, rel); rmErr == nil {
					removedPaths = append(removedPaths, rel)
				} else if !errors.Is(rmErr, filetree.ErrNoEntry) {
					s.InvalidateCache()
					return partialSplitRes(), translateTreeError(rel, rmErr)
				}
			}
		} else if !errors.Is(dErr, filetree.ErrNoEntry) {
			s.InvalidateCache()
			return partialSplitRes(), translateTreeError(SplitGraphsDir, dErr)
		}
		s.InvalidateCache()
	}

	// 5. Refresh mtime on superseded local.graph layers.
	bgCtx := context.Background()
	now := s.now()
	var touchedPaths []string
	var leftForExpiry []string
	seenSuperseded := make(map[string]bool)
	for _, ml := range built.MergedLocalLayers {
		if !ml.Local || ml.Location == SingleGraphPath || activeChainLayerPaths[ml.Location] || seenSuperseded[ml.Location] {
			continue
		}
		seenSuperseded[ml.Location] = true
		if _, tErr := s.tree.SetModTime(bgCtx, ml.Location, now); tErr == nil {
			touchedPaths = append(touchedPaths, ml.Location)
			leftForExpiry = append(leftForExpiry, ml.Location)
		} else if !errors.Is(tErr, filetree.ErrNoEntry) {
			return WriteResult{
				Chain:          finalChain,
				CoveredCommits: built.CoveredCommits,
				Summary: UpdateSummary{
					Written:       writtenPaths,
					Touched:       touchedPaths,
					LeftForExpiry: leftForExpiry,
					Removed:       removedPaths,
				},
			}, translateTreeError(ml.Location, tErr)
		}
	}

	return WriteResult{
		Chain:          finalChain,
		CoveredCommits: built.CoveredCommits,
		Summary: UpdateSummary{
			Written:       writtenPaths,
			Touched:       touchedPaths,
			LeftForExpiry: leftForExpiry,
			Removed:       removedPaths,
		},
	}, nil
}

func (s *Store) installDurableGraphLayer(
	ctx context.Context,
	relPath string,
	payload []byte,
) (written bool, preexisted bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	info, stErr := s.tree.Lstat(ctx, relPath)
	if stErr == nil {
		preexisted = true
		if info.Kind == filetree.KindRegular {
			existingBytes, rErr := s.tree.ReadFile(ctx, relPath)
			if rErr != nil && !errors.Is(rErr, filetree.ErrNoEntry) {
				return false, true, translateTreeError(relPath, rErr)
			}
			if rErr == nil && bytes.Equal(existingBytes, payload) {
				return false, true, nil
			}
		}
	} else if !errors.Is(stErr, filetree.ErrNoEntry) {
		return false, false, translateTreeError(relPath, stErr)
	}

	if err := s.tree.PublishFile(ctx, relPath, payload, filetree.WriteOptions{
		ReadOnly:      true,
		CreateParents: true,
	}); err != nil {
		return false, preexisted, translateTreeError(relPath, err)
	}
	return true, preexisted, nil
}

func (s *Store) verifyAndUnlinkSingleBase(
	ctx context.Context,
	selectedInfo filetree.EntryInfo,
	selectedBytes []byte,
	selectedID object.ID,
	subjectChanged *bool,
) (bool, error) {
	curInfo, err := s.tree.Lstat(ctx, SingleGraphPath)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			// Absent file means conversion's first step was already applied.
			return false, nil
		}
		return false, translateTreeError(SingleGraphPath, err)
	}
	if curInfo.Kind != filetree.KindRegular {
		return false, &commitgraph.GraphReplacedError{
			Path:     SingleGraphPath,
			Expected: selectedID,
			Reason:   "single commit-graph path was replaced by a non-regular entry",
		}
	}
	curBytes, rErr := s.tree.ReadFile(ctx, SingleGraphPath)
	if rErr != nil {
		if errors.Is(rErr, filetree.ErrNoEntry) {
			return false, nil
		}
		return false, translateTreeError(SingleGraphPath, rErr)
	}

	sameIdentity := (!selectedInfo.HasIdentity || !curInfo.HasIdentity || filetree.SameFile(selectedInfo, curInfo)) &&
		curInfo.Size == selectedInfo.Size &&
		bytes.Equal(curBytes, selectedBytes)
	if !sameIdentity {
		var actualID object.ID
		if len(curBytes) >= s.format.RawSize() {
			actualID, _ = object.IDFromRawBytes(s.format, curBytes[len(curBytes)-s.format.RawSize():])
		}
		return false, &commitgraph.GraphReplacedError{
			Path:     SingleGraphPath,
			Expected: selectedID,
			Actual:   actualID,
			Reason:   "single commit-graph file was replaced before conversion unlink",
		}
	}

	if err := ctx.Err(); err != nil {
		return false, err
	}

	rmErr := s.tree.Remove(context.Background(), SingleGraphPath)
	if rmErr != nil {
		c := filetree.Classify(rmErr)
		if c.Kind == filetree.KindNoEntry {
			return false, nil
		}
		if c.Kind == filetree.KindOutcomeUnknown {
			*subjectChanged = true
			s.InvalidateCache()
			return false, translateTreeError(SingleGraphPath, rmErr)
		}
		return false, translateTreeError(SingleGraphPath, rmErr)
	}
	*subjectChanged = true
	if s.opts.syncDir != nil {
		if syncErr := s.opts.syncDir("info"); syncErr != nil {
			s.InvalidateCache()
			return false, &object.OutcomeUnknownError{
				Subject:         SingleGraphPath,
				RenameCompleted: true,
				Cause:           syncErr,
			}
		}
	}
	return true, nil
}

func appendHeldCommitsFromFile(
	ctx context.Context,
	authBase object.Reader,
	f *commitgraph.File,
	mode commitgraph.SelectionMode,
	selected []object.ID,
) ([]object.ID, error) {
	if mode == commitgraph.SelectAllHeld {
		return nil, nil
	}
	checker, hasChecker := object.UnwrapAs[object.Checker](authBase)
	out := make([]object.ID, 0, int(f.NumCommits())+len(selected))
	seen := make(map[object.ID]bool, int(f.NumCommits())+len(selected))
	for pos := uint32(0); pos < f.NumCommits(); pos++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cid, err := f.CommitID(pos)
		if err != nil {
			return nil, err
		}
		if hasChecker {
			held, hErr := checker.Has(ctx, cid)
			if hErr != nil {
				return nil, hErr
			}
			if !held {
				continue
			}
		} else {
			obj, oErr := authBase.Object(ctx, cid)
			if oErr != nil || obj.Kind() != object.KindCommit {
				continue
			}
		}
		if !seen[cid] {
			seen[cid] = true
			out = append(out, cid)
		}
	}
	for _, cid := range selected {
		if !seen[cid] {
			seen[cid] = true
			out = append(out, cid)
		}
	}
	return out, nil
}

func collectFileCommits(f *commitgraph.File) []object.ID {
	if f == nil {
		return nil
	}
	out := make([]object.ID, 0, f.NumCommits())
	for pos := uint32(0); pos < f.NumCommits(); pos++ {
		if cid, err := f.CommitID(pos); err == nil {
			out = append(out, cid)
		}
	}
	object.SortIDs(out)
	return out
}

func collectChainCommits(c *commitgraph.Chain) []object.ID {
	if c == nil {
		return nil
	}
	seen := make(map[object.ID]struct{}, c.NumCommits())
	for _, lf := range c.Layers() {
		for pos := uint32(0); pos < lf.NumCommits(); pos++ {
			if cid, err := lf.CommitID(pos); err == nil {
				seen[cid] = struct{}{}
			}
		}
	}
	out := make([]object.ID, 0, len(seen))
	for cid := range seen {
		out = append(out, cid)
	}
	object.SortIDs(out)
	return out
}
