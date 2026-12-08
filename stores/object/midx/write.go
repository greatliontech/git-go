package objmidx

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/repack"
)

type treeRollbackCloser struct {
	lock filetree.FileLock
}

func (c treeRollbackCloser) Close() error {
	return c.lock.Rollback()
}

func mapMIDXTreeLockErr(subject, path string, err error) error {
	c := filetree.Classify(err)
	switch c.Kind {
	case filetree.KindNone:
		return nil
	case filetree.KindCanceled:
		return c.Cause
	case filetree.KindLockHeld:
		return &object.LockHeldError{Lock: cmp.Or(c.Path, path)}
	case filetree.KindOutcomeUnknown:
		return &object.OutcomeUnknownError{
			Subject:         subject,
			RenameCompleted: c.RenameCompleted,
			Cause:           cmp.Or(c.CombinedCause(), errors.New(err.Error())),
		}
	case filetree.KindOutsideRoot:
		return &object.StorageFailureError{Location: cmp.Or(c.Path, path), Cause: err}
	default:
		loc := cmp.Or(c.Path, path)
		if c.CleanupErr != nil && c.PriorErr != nil {
			return &object.StorageFailureError{Location: loc, Cause: c.CleanupErr, PriorCause: c.PriorErr}
		}
		return &object.StorageFailureError{Location: loc, Cause: cmp.Or(c.CombinedCause(), errors.New(err.Error()))}
	}
}

func mapMIDXLockfileErr(subject, path string, err error) error {
	c := lockfile.Classify(err)
	switch c.Kind {
	case lockfile.KindNone:
		return nil
	case lockfile.KindCanceled:
		return c.Cause
	case lockfile.KindLockHeld:
		return &object.LockHeldError{Lock: cmp.Or(c.Path, path)}
	case lockfile.KindOutcomeUnknown:
		return &object.OutcomeUnknownError{Subject: subject, RenameCompleted: c.RenameCompleted, Cause: c.CombinedCause()}
	default:
		loc := cmp.Or(c.Path, path)
		if c.CleanupErr != nil && c.PriorErr != nil {
			return &object.StorageFailureError{Location: loc, Cause: c.CleanupErr, PriorCause: c.PriorErr}
		}
		return &object.StorageFailureError{Location: loc, Cause: c.CombinedCause()}
	}
}

func (s *Store) acquireLockPath(ctx context.Context, lockPath string, waitBound time.Duration) (io.Closer, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s.tree != nil {
		relTarget := strings.TrimSuffix(filepath.ToSlash(lockPath), ".lock")
		lk, err := s.tree.LockFile(ctx, relTarget, filetree.LockOptions{
			WriteOptions: filetree.WriteOptions{CreateParents: true},
			WaitBound:    max(time.Duration(0), waitBound),
			CompanionPID: s.companionPID,
		})
		if err != nil {
			return nil, mapMIDXTreeLockErr(lockPath, lockPath, err)
		}
		return treeRollbackCloser{lock: lk}, nil
	}
	lf, err := lockfile.AcquirePath(ctx, lockPath, lockfile.AcquireOptions{
		WaitBound:     max(time.Duration(0), waitBound),
		Perm:          s.sharedPerm,
		BaseMode:      0o644,
		CreateParents: true,
		CompanionPID:  s.companionPID,
	})
	if err != nil {
		return nil, mapMIDXLockfileErr(lockPath, lockPath, err)
	}
	return lf, nil
}

// AcquireLock acquires multi-pack-index.lock for the store's pack directory,
// satisfying [repack.MIDXHost].
func (s *Store) AcquireLock(ctx context.Context, waitBound time.Duration) (io.Closer, error) {
	return s.acquireLockPath(ctx, s.midxLockPath(), waitBound)
}

// LockChainIfNeeded acquires multi-pack-index-chain.lock when force is true or
// an incremental MIDX chain file is currently present on disk.
func (s *Store) LockChainIfNeeded(ctx context.Context, force bool, waitBound time.Duration) (io.Closer, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	needLock := force
	if !needLock {
		chainPath := s.chainPath()
		if _, stErr := s.readStorageFile(ctx, chainPath); stErr == nil {
			needLock = true
		} else if isContextErr(stErr) {
			return nil, stErr
		} else if !errors.Is(stErr, os.ErrNotExist) {
			return nil, translateMIDXTreeErr(chainPath, stErr)
		}
	}
	if !needLock {
		return nil, nil
	}
	return s.acquireLockPath(ctx, s.chainLockPath(), waitBound)
}

// RetireActiveWithChainLock retires any active single-file or incremental MIDX
// files and sidecars, optionally forcing multi-pack-index-chain.lock acquisition.
func (s *Store) RetireActiveWithChainLock(ctx context.Context, forceChainLock bool, waitBound time.Duration) ([]string, error) {
	clf, err := s.LockChainIfNeeded(ctx, forceChainLock, waitBound)
	if err != nil {
		return nil, err
	}
	if clf != nil {
		defer func() { _ = clf.Close() }()
	}
	removed, _, err := s.CleanupInactiveChecksums(ctx, nil, false)
	return removed, err
}

// RetireActive retires any active single-file or incremental MIDX files and
// sidecars, satisfying [repack.MIDXHost].
func (s *Store) RetireActive(ctx context.Context, waitBound time.Duration) ([]string, error) {
	return s.RetireActiveWithChainLock(ctx, false, waitBound)
}

func (s *Store) rescanAndCollectCandidates(ctx context.Context) ([]midx.PackCandidate, error) {
	ps := s.packSource
	if ps == nil {
		return nil, &object.CapabilityUnavailableError{Capability: "PackSource", Subject: "stores/object/midx"}
	}
	if err := ps.Rescan(ctx); err != nil {
		return nil, err
	}
	cps, ok := ps.(midx.CandidatePackSource)
	if !ok {
		return nil, &object.CapabilityUnavailableError{Capability: "CandidatePackSource", Subject: "stores/object/midx"}
	}
	return cps.MIDXPackCandidates(), nil
}

// WriteLocked writes or retires the single-layer multi-pack-index while the
// caller already holds multi-pack-index.lock, satisfying [repack.MIDXHost].
func (s *Store) WriteLocked(ctx context.Context, spec repack.MIDXWriteSpec) (repack.MIDXWriteOutcome, error) {
	sources, err := s.rescanAndCollectCandidates(context.WithoutCancel(ctx))
	if err != nil {
		return repack.MIDXWriteOutcome{}, err
	}
	if len(sources) == 0 {
		_, rErr := s.RetireActive(ctx, spec.LockWaitBound)
		return repack.MIDXWriteOutcome{Unchanged: true}, rErr
	}
	clf, lErr := s.LockChainIfNeeded(ctx, false, spec.LockWaitBound)
	if lErr != nil {
		return repack.MIDXWriteOutcome{}, lErr
	}
	if clf != nil {
		defer func() { _ = clf.Close() }()
	}
	var bmWriter func(ctx context.Context, dec *midx.Decoded, revOrder []uint32) ([]byte, error)
	if spec.BitmapGenerator != nil {
		bmWriter = func(ctx context.Context, _ *midx.Decoded, revOrder []uint32) ([]byte, error) {
			return spec.BitmapGenerator(ctx, revOrder)
		}
	}
	wRes, err := s.WriteCandidates(ctx, sources, midx.CandidateWriteOptions{
		WriteReverseIndex: spec.WriteReverseIndex,
		WriteBitmap:       spec.WriteBitmap,
		BitmapWriter:      bmWriter,
		LockWaitBound:     spec.LockWaitBound,
	}, 2, 0)
	if err != nil {
		return repack.MIDXWriteOutcome{}, err
	}
	return repack.MIDXWriteOutcome{
		Checksum:     wRes.Checksum,
		WrittenPaths: wRes.WrittenPaths,
		ObjectCount:  wRes.ObjectCount,
		Unchanged:    wRes.Unchanged,
	}, nil
}

// Write validates opts, acquires multi-pack-index.lock (unless opts.SuppliedMIDXLock
// is non-nil) and multi-pack-index-chain.lock as needed, rescans the configured
// [midx.CandidatePackSource], and writes or compacts the multi-pack-index.
func (s *Store) Write(ctx context.Context, opts midx.CandidateWriteOptions) (midx.CandidateWriteResult, error) {
	return s.WriteWithSubject(ctx, opts, "stores/object/midx")
}

// WriteWithSubject behaves like [Store.Write], reporting subject in option
// capability diagnostics.
func (s *Store) WriteWithSubject(ctx context.Context, opts midx.CandidateWriteOptions, subject string) (midx.CandidateWriteResult, error) {
	if err := checkContext(ctx); err != nil {
		return midx.CandidateWriteResult{}, err
	}
	splitFactor, newLayerThreshold, err := midx.ValidateCandidateWriteOptions(opts, subject)
	if err != nil {
		return midx.CandidateWriteResult{}, err
	}
	waitBound := cmp.Or(opts.LockWaitBound, s.lockTimeout)
	if opts.SuppliedMIDXLock == nil {
		lf, lErr := s.AcquireLock(ctx, waitBound)
		if lErr != nil {
			return midx.CandidateWriteResult{}, lErr
		}
		defer func() { _ = lf.Close() }()
	}
	clf, lErr := s.LockChainIfNeeded(ctx, opts.Incremental || opts.Compact, waitBound)
	if lErr != nil {
		return midx.CandidateWriteResult{}, lErr
	}
	if clf != nil {
		defer func() { _ = clf.Close() }()
	}
	sources, err := s.rescanAndCollectCandidates(ctx)
	if err != nil {
		return midx.CandidateWriteResult{}, err
	}
	return s.WriteCandidates(ctx, sources, opts, splitFactor, newLayerThreshold)
}

func (s *Store) publishFileInDir(ctx context.Context, targetPath string, data []byte) error {
	if s.tree != nil {
		rel := filepath.ToSlash(targetPath)
		err := s.tree.PublishFile(ctx, rel, data, filetree.WriteOptions{
			ReadOnly:      true,
			CreateParents: true,
		})
		return translateMIDXTreeErr(rel, err)
	}
	c := lockfile.Classify(lockfile.WriteAtomic(ctx, targetPath, data, lockfile.TempOptions{Perm: s.sharedPerm, BaseMode: 0o444, CreateParents: true}))
	switch c.Kind {
	case lockfile.KindNone:
		return nil
	case lockfile.KindCanceled:
		return c.Cause
	case lockfile.KindOutcomeUnknown:
		return &object.OutcomeUnknownError{Subject: targetPath, RenameCompleted: c.RenameCompleted, Cause: c.CombinedCause()}
	default:
		if c.CleanupErr != nil && c.PriorErr != nil {
			return &object.StorageFailureError{Location: targetPath, Cause: c.CleanupErr, PriorCause: c.PriorErr}
		}
		return &object.StorageFailureError{Location: targetPath, Cause: c.CombinedCause()}
	}
}

// WriteCandidates encodes and publishes a single-file MIDX, incremental MIDX
// chain update, or MIDX chain compaction from explicit candidate pack indexes.
func (s *Store) WriteCandidates(ctx context.Context, sources []midx.PackCandidate, opts midx.CandidateWriteOptions, splitFactor, newLayerThreshold int) (midx.CandidateWriteResult, error) {
	defer s.InvalidateCache()
	if opts.Compact {
		return s.compactMIDXChainLocked(ctx, opts)
	}
	if opts.Incremental {
		return s.writeMIDXChainLocked(ctx, sources, opts, splitFactor, newLayerThreshold)
	}
	var res midx.CandidateWriteResult
	filtered, err := filterSubset(sources, opts.PackSubset)
	if err != nil {
		return res, err
	}
	selectedNames, entries, prefPackPos, err := midx.SelectLocations(filtered, 1, opts.PreferredPack, opts.WriteReverseIndex || opts.WriteBitmap, nil)
	if err != nil {
		return res, err
	}
	midxPath := s.midxPath()
	dec, checksum, err := s.encodeAndPublishMIDX(ctx, midxPath, 1, selectedNames, entries)
	if err != nil {
		return res, err
	}
	res.Path, res.Checksum, res.PackNames, res.ObjectCount, res.WrittenPaths = midxPath, checksum, selectedNames, len(entries), append(res.WrittenPaths, midxPath)
	if err := s.writeSidecars(ctx, s.packDir, dec, entries, prefPackPos, 0, opts, &res); err != nil {
		return res, err
	}
	removed, retained, cErr := s.CleanupInactiveChecksums(ctx, map[object.ID]bool{checksum: true}, false)
	res.RemovedPaths, res.RetainedPaths = append(res.RemovedPaths, removed...), append(res.RetainedPaths, retained...)
	return res, cErr
}

func filterSubset(sources []midx.PackCandidate, subset []string) ([]midx.PackCandidate, error) {
	if len(subset) == 0 {
		return sources, nil
	}
	allow := make(map[string]bool, len(subset))
	for _, raw := range subset {
		if name := strings.TrimSpace(raw); name != "" {
			allow[normIdxName(name)] = true
		}
	}
	var out []midx.PackCandidate
	for _, src := range sources {
		if allow[src.IdxName] {
			out = append(out, src)
		}
	}
	if len(out) == 0 {
		return nil, invOpt("PackSubset", strings.Join(subset, ","), "no pack files to index from supplied subset")
	}
	return out, nil
}

func (s *Store) writeSidecars(ctx context.Context, dir string, dec *midx.Decoded, entries []midx.Entry, prefPos int, prec uint32, opts midx.CandidateWriteOptions, res *midx.CandidateWriteResult) error {
	if !(opts.WriteReverseIndex || opts.WriteBitmap) {
		return nil
	}
	revBytes, err := midx.EncodeReverseIndex(s.format, entries, prefPos, prec, dec.Checksum)
	if err != nil {
		return err
	}
	revPath := midxLayerPath(dir, dec.Checksum, "rev")
	if err := s.publishFileInDir(ctx, revPath, revBytes); err != nil {
		return err
	}
	res.WrittenPaths = append(res.WrittenPaths, revPath)
	if !opts.WriteBitmap {
		return nil
	}
	bmBytes, err := opts.BitmapWriter(ctx, dec, midx.ComputeReverseOrder(entries, prefPos))
	if err != nil {
		return err
	}
	bmPath := midxLayerPath(dir, dec.Checksum, "bitmap")
	if err := s.publishFileInDir(ctx, bmPath, bmBytes); err != nil {
		return err
	}
	res.WrittenPaths = append(res.WrittenPaths, bmPath)
	return nil
}

func (s *Store) encodeAndPublishMIDX(ctx context.Context, targetPath string, version byte, packNames []string, entries []midx.Entry) (*midx.Decoded, object.ID, error) {
	midxBytes, checksum, err := midx.Encode(s.format, version, packNames, entries)
	if err != nil {
		return nil, object.ID{}, err
	}
	dec, err := midx.Decode(s.format, midxBytes)
	if err != nil {
		return nil, object.ID{}, err
	}
	return dec, checksum, s.publishFileInDir(ctx, cmp.Or(targetPath, midxLayerPath(s.chainDir(), checksum, "midx")), midxBytes)
}

func (s *Store) writeMIDXChainLocked(ctx context.Context, sources []midx.PackCandidate, opts midx.CandidateWriteOptions, splitFactor, newLayerThreshold int) (midx.CandidateWriteResult, error) {
	var res midx.CandidateWriteResult
	var chainChecksums []object.ID
	var layers []*midx.Decoded
	chainDir, chainPath, midxPath := s.chainDir(), s.chainPath(), s.midxPath()
	if s.tree != nil {
		relChainDir := filepath.ToSlash(chainDir)
		if err := s.tree.MkdirAll(ctx, relChainDir); err != nil {
			return res, translateMIDXTreeErr(relChainDir, err)
		}
	} else if err := fsio.EnsureDir(chainDir, s.sharedPerm); err != nil {
		return res, &object.StorageFailureError{Cause: err}
	}
	nonIncData, nonIncErr := s.readStorageFile(ctx, midxPath)
	if nonIncErr != nil && !errors.Is(nonIncErr, os.ErrNotExist) {
		if isContextErr(nonIncErr) {
			return res, nonIncErr
		}
		return res, &object.StorageFailureError{Cause: nonIncErr}
	}
	convertingFromNonInc := nonIncErr == nil
	if convertingFromNonInc {
		dec, dErr := midx.Decode(s.format, nonIncData)
		if dErr != nil {
			return res, &object.CorruptError{Location: midxPath, Detail: dErr.Error()}
		}
		for _, item := range []struct {
			ext  string
			data []byte
		}{{"midx", nonIncData}, {"rev", nil}, {"bitmap", nil}} {
			data := item.data
			if data == nil {
				var rErr error
				data, rErr = s.readStorageFile(ctx, midxLayerPath(s.packDir, dec.Checksum, item.ext))
				if isContextErr(rErr) {
					return res, rErr
				}
			}
			if len(data) > 0 {
				dst := midxLayerPath(chainDir, dec.Checksum, item.ext)
				if err := s.publishFileInDir(ctx, dst, data); err != nil {
					return res, err
				}
				res.WrittenPaths = append(res.WrittenPaths, dst)
			}
		}
		chainChecksums, layers = []object.ID{dec.Checksum}, []*midx.Decoded{dec}
	} else if chainBytes, cErr := s.readStorageFile(ctx, chainPath); cErr == nil {
		parsedIDs, pErr := midx.ParseChain(s.format, chainBytes)
		if pErr != nil {
			return res, &object.CorruptError{Location: chainPath, Detail: pErr.Error()}
		}
		if layers, pErr = s.loadChainLayers(ctx, parsedIDs); pErr != nil {
			return res, pErr
		}
		chainChecksums = parsedIDs
	} else if isContextErr(cErr) {
		return res, cErr
	} else if !errors.Is(cErr, os.ErrNotExist) {
		return res, &object.StorageFailureError{Cause: cErr}
	}
	if opts.Geometric && len(layers) > 0 && (layers[len(layers)-1].Count() >= newLayerThreshold || opts.RewrittenTipEntryCount > 0) {
		layers, chainChecksums = layers[:len(layers)-1], chainChecksums[:len(chainChecksums)-1]
	}
	basePacks, baseIDs, preceding64 := make(map[string]bool), make(map[object.ID]struct{}), uint64(0)
	for _, l := range layers {
		for _, pn := range l.PackNames {
			basePacks[pn] = true
		}
		lCount := l.Count()
		for j := range lCount {
			baseIDs[l.Entry(j).ID] = struct{}{}
		}
		if preceding64 += uint64(lCount); preceding64 > math.MaxUint32 {
			return res, invOpt("PrecedingObjectCount", strconv.FormatUint(preceding64, 10), "cumulative MIDX chain object count exceeds 2^32 - 1")
		}
	}
	filtered, err := filterSubset(sources, opts.PackSubset)
	if err != nil {
		return res, err
	}
	var candidates []midx.PackCandidate
	for _, src := range filtered {
		if !basePacks[src.IdxName] {
			candidates = append(candidates, src)
		}
	}
	unchanged := func() (midx.CandidateWriteResult, error) {
		res.Path, res.Checksum, res.ChainChecksums, res.Unchanged = chainPath, chainChecksums[len(chainChecksums)-1], slices.Clone(chainChecksums), true
		return res, nil
	}
	if len(candidates) == 0 {
		if convertingFromNonInc && len(chainChecksums) > 0 {
			return s.finishChainPublish(ctx, chainPath, midxPath, true, chainChecksums, nil, 0, res)
		}
		if len(chainChecksums) > 0 {
			return unchanged()
		}
		return res, invOpt("Packs", "", "no kept packs available to write MIDX layer")
	}
	selectedNames, entries, prefPackPos, err := midx.SelectLocations(candidates, 1, opts.PreferredPack, opts.WriteReverseIndex || opts.WriteBitmap, baseIDs)
	if err != nil {
		if len(chainChecksums) > 0 && len(entries) == 0 && opts.PreferredPack == "" {
			return unchanged()
		}
		return res, err
	}
	decLayer, layerChecksum, err := s.encodeAndPublishMIDX(ctx, "", 1, selectedNames, entries)
	if err != nil {
		return res, err
	}
	res.WrittenPaths = append(res.WrittenPaths, midxLayerPath(chainDir, layerChecksum, "midx"))
	if err := s.writeSidecars(ctx, chainDir, decLayer, entries, prefPackPos, uint32(preceding64), opts, &res); err != nil {
		return res, err
	}
	layers, chainChecksums = append(layers, decLayer), append(chainChecksums, layerChecksum)
	for opts.Geometric && len(layers) >= 2 {
		idx := len(layers) - 1
		for idx >= 1 && layers[idx].Count() < layers[idx-1].Count()/splitFactor {
			idx--
		}
		if idx < 1 {
			break
		}
		compactedDec, compactedID, cErr := s.compactLayerSlice(ctx, layers, idx-1, idx, opts, &res)
		if cErr != nil {
			return res, cErr
		}
		layers, chainChecksums = slices.Replace(layers, idx-1, idx+1, compactedDec), slices.Replace(chainChecksums, idx-1, idx+1, compactedID)
	}
	return s.finishChainPublish(ctx, chainPath, midxPath, convertingFromNonInc, chainChecksums, selectedNames, len(entries), res)
}

func (s *Store) finishChainPublish(ctx context.Context, chainPath, midxPath string, removeNonInc bool, chainChecksums []object.ID, packNames []string, objCount int, res midx.CandidateWriteResult) (midx.CandidateWriteResult, error) {
	if err := s.publishFileInDir(ctx, chainPath, midx.FormatChain(chainChecksums)); err != nil {
		return res, err
	}
	res.WrittenPaths, res.Path, res.Checksum, res.ChainChecksums, res.PackNames, res.ObjectCount = append(res.WrittenPaths, chainPath), chainPath, chainChecksums[len(chainChecksums)-1], slices.Clone(chainChecksums), packNames, objCount
	if removeNonInc {
		if s.tree != nil {
			relMidx := filepath.ToSlash(midxPath)
			if err := s.tree.Remove(ctx, relMidx); err != nil && !errors.Is(err, filetree.ErrNoEntry) && !errors.Is(err, os.ErrNotExist) {
				return res, translateMIDXTreeErr(relMidx, err)
			}
		} else {
			if _, err := removeMIDXHostFile(midxPath); err != nil {
				return res, &object.StorageFailureError{Location: midxPath, Cause: err}
			}
			if err := fsio.SyncDir(s.packDir); err != nil {
				return res, &object.OutcomeUnknownError{Subject: midxPath, RenameCompleted: true, Cause: err}
			}
		}
		res.RemovedPaths = append(res.RemovedPaths, midxPath)
	}
	activeSet := make(map[object.ID]bool, len(chainChecksums))
	for _, cid := range chainChecksums {
		activeSet[cid] = true
	}
	removed, retained, cErr := s.CleanupInactiveChecksums(ctx, activeSet, true)
	res.RemovedPaths, res.RetainedPaths = append(res.RemovedPaths, removed...), append(res.RetainedPaths, retained...)
	return res, cErr
}

func (s *Store) compactMIDXChainLocked(ctx context.Context, opts midx.CandidateWriteOptions) (midx.CandidateWriteResult, error) {
	var res midx.CandidateWriteResult
	chainPath := s.chainPath()
	chainBytes, err := s.readStorageFile(ctx, chainPath)
	if err != nil {
		if isContextErr(err) {
			return res, err
		}
		if errors.Is(err, os.ErrNotExist) {
			return res, invOpt("CompactRange", fmt.Sprintf("%d..%d", opts.CompactFrom, opts.CompactTo), "no MIDX chain present to compact")
		}
		return res, &object.StorageFailureError{Cause: err}
	}
	chainChecksums, err := midx.ParseChain(s.format, chainBytes)
	if err != nil {
		return res, &object.CorruptError{Location: chainPath, Detail: err.Error()}
	}
	if opts.CompactFrom < 0 || opts.CompactTo >= len(chainChecksums) || opts.CompactFrom > opts.CompactTo {
		return res, invOpt("CompactRange", fmt.Sprintf("%d..%d", opts.CompactFrom, opts.CompactTo), "compaction range out of bounds for active MIDX chain")
	}
	layers, err := s.loadChainLayers(ctx, chainChecksums)
	if err != nil {
		return res, err
	}
	compactedDec, compactedID, err := s.compactLayerSlice(ctx, layers, opts.CompactFrom, opts.CompactTo, opts, &res)
	if err != nil {
		return res, err
	}
	newChecksums := slices.Replace(slices.Clone(chainChecksums), opts.CompactFrom, opts.CompactTo+1, compactedID)
	res, err = s.finishChainPublish(ctx, chainPath, "", false, newChecksums, compactedDec.PackNames, compactedDec.Count(), res)
	res.Checksum = compactedID
	return res, err
}

func (s *Store) compactLayerSlice(ctx context.Context, layers []*midx.Decoded, from, to int, opts midx.CandidateWriteOptions, res *midx.CandidateWriteResult) (*midx.Decoded, object.ID, error) {
	chainDir, wantRev := s.chainDir(), opts.WriteReverseIndex || opts.WriteBitmap
	readRev := func(l *midx.Decoded) []byte {
		b, _ := s.readStorageFile(ctx, midxLayerPath(chainDir, l.Checksum, "rev"))
		return b
	}
	packNames, entries, oldPreceding, err := midx.MergeLayers(s.format, layers, from, to, wantRev, readRev)
	if err != nil {
		return nil, object.ID{}, err
	}
	dec, layerChecksum, err := s.encodeAndPublishMIDX(ctx, "", 2, packNames, entries)
	if err != nil {
		return nil, object.ID{}, err
	}
	res.WrittenPaths = append(res.WrittenPaths, midxLayerPath(chainDir, layerChecksum, "midx"))
	if err := s.writeSidecars(ctx, chainDir, dec, entries, 0, oldPreceding[from], opts, res); err != nil {
		return nil, object.ID{}, err
	}
	newAfter := uint64(oldPreceding[from]) + uint64(dec.Count())
	for k := to + 1; k < len(layers); k++ {
		if newAfter+uint64(layers[k].Count()) > math.MaxUint32 {
			return nil, object.ID{}, invOpt("PrecedingObjectCount", strconv.FormatUint(newAfter+uint64(layers[k].Count()), 10), "cumulative MIDX chain object count exceeds 2^32 - 1")
		}
		newPrec, later := uint32(newAfter), layers[k]
		revPath := midxLayerPath(chainDir, later.Checksum, "rev")
		statOK, statErr := s.storageFileExists(ctx, revPath)
		if statErr != nil {
			return nil, object.ID{}, statErr
		}
		if newPrec != oldPreceding[k] && (statOK || wantRev) {
			prefIdx, _ := midx.InferPreferredPackOrder(s.format, later, oldPreceding[k], readRev(later))
			revBytes, rErr := midx.EncodeReverseIndex(s.format, later.Entries, prefIdx, newPrec, later.Checksum)
			if rErr != nil {
				return nil, object.ID{}, rErr
			}
			if err := s.publishFileInDir(ctx, revPath, revBytes); err != nil {
				return nil, object.ID{}, err
			}
			res.WrittenPaths = append(res.WrittenPaths, revPath)
		}
		newAfter += uint64(later.Count())
	}
	return dec, layerChecksum, nil
}

func removeMIDXHostFile(path string) (removed bool, err error) {
	_, id, stErr := fsio.LstatWithIdentity(path)
	if stErr != nil {
		if errors.Is(stErr, os.ErrNotExist) {
			return false, nil
		}
		return false, stErr
	}
	if rmErr := fsio.UnlinkOwnedOpenFile(path, nil, id); rmErr != nil {
		return false, rmErr
	}
	return true, nil
}

// CleanupInactiveChecksums removes stale MIDX layer, `.rev`, and `.bitmap`
// files whose checksums are not in activeChecksums, returning removed and
// retained paths.
func (s *Store) CleanupInactiveChecksums(ctx context.Context, activeChecksums map[object.ID]bool, incrementalActive bool) (removed []string, retained []string, err error) {
	if err := checkContext(ctx); err != nil {
		return nil, nil, err
	}
	isFileActive := func(name string) bool {
		for cid := range activeChecksums {
			hex := cid.String()
			if name == "multi-pack-index-"+hex+".midx" || name == "multi-pack-index-"+hex+".rev" || name == "multi-pack-index-"+hex+".bitmap" {
				return true
			}
		}
		return false
	}
	for _, inChain := range []bool{false, true} {
		dir := s.packDir
		if inChain {
			dir = s.chainDir()
		}
		if s.tree != nil {
			relDir := filepath.ToSlash(dir)
			entries, rErr := s.tree.ReadDir(ctx, relDir)
			if rErr != nil {
				if errors.Is(rErr, filetree.ErrNoEntry) || errors.Is(rErr, os.ErrNotExist) {
					continue
				}
				return removed, retained, translateMIDXTreeErr(relDir, rErr)
			}
			removeChainFirst := inChain && (!incrementalActive || len(activeChecksums) == 0)
			if removeChainFirst {
				chainFull := filepath.Join(dir, "multi-pack-index-chain")
				relChain := filepath.ToSlash(chainFull)
				if rmErr := s.tree.Remove(ctx, relChain); rmErr == nil {
					removed = append(removed, chainFull)
				} else if !errors.Is(rmErr, filetree.ErrNoEntry) && !errors.Is(rmErr, os.ErrNotExist) {
					return removed, retained, translateMIDXTreeErr(relChain, rmErr)
				}
			}
			for _, e := range entries {
				name := e.Name
				if e.Kind == filetree.KindDirectory || strings.HasSuffix(name, ".lock") {
					continue
				}
				if removeChainFirst && name == "multi-pack-index-chain" {
					continue
				}
				var managed, keep bool
				if !inChain && name == "multi-pack-index" {
					managed, keep = true, !incrementalActive && len(activeChecksums) > 0
				} else if inChain && name == "multi-pack-index-chain" {
					managed, keep = true, incrementalActive && len(activeChecksums) > 0
				} else if strings.HasPrefix(name, "multi-pack-index-") && (strings.HasSuffix(name, ".rev") || strings.HasSuffix(name, ".bitmap") || (inChain && strings.HasSuffix(name, ".midx"))) {
					managed, keep = true, (inChain == incrementalActive) && isFileActive(name)
				}
				if managed {
					fullPath := filepath.Join(dir, name)
					if keep {
						retained = append(retained, fullPath)
					} else {
						relFull := filepath.ToSlash(fullPath)
						if rmErr := s.tree.Remove(ctx, relFull); rmErr == nil {
							removed = append(removed, fullPath)
						} else if !errors.Is(rmErr, filetree.ErrNoEntry) && !errors.Is(rmErr, os.ErrNotExist) {
							return removed, retained, translateMIDXTreeErr(relFull, rmErr)
						}
					}
				}
			}
			continue
		}
		entries, rErr := os.ReadDir(dir)
		if rErr != nil {
			if errors.Is(rErr, os.ErrNotExist) {
				continue
			}
			return removed, retained, &object.StorageFailureError{Location: dir, Cause: rErr}
		}
		removeChainFirst := inChain && (!incrementalActive || len(activeChecksums) == 0)
		if removeChainFirst {
			chainFull := filepath.Join(dir, "multi-pack-index-chain")
			if didRemove, rmErr := removeMIDXHostFile(chainFull); rmErr != nil {
				return removed, retained, &object.StorageFailureError{Location: chainFull, Cause: rmErr}
			} else if didRemove {
				removed = append(removed, chainFull)
				_ = fsio.SyncDir(dir)
			}
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || strings.HasSuffix(name, ".lock") {
				continue
			}
			if removeChainFirst && name == "multi-pack-index-chain" {
				continue
			}
			var managed, keep bool
			if !inChain && name == "multi-pack-index" {
				managed, keep = true, !incrementalActive && len(activeChecksums) > 0
			} else if inChain && name == "multi-pack-index-chain" {
				managed, keep = true, incrementalActive && len(activeChecksums) > 0
			} else if strings.HasPrefix(name, "multi-pack-index-") && (strings.HasSuffix(name, ".rev") || strings.HasSuffix(name, ".bitmap") || (inChain && strings.HasSuffix(name, ".midx"))) {
				managed, keep = true, (inChain == incrementalActive) && isFileActive(name)
			}
			if managed {
				fullPath := filepath.Join(dir, name)
				if keep {
					retained = append(retained, fullPath)
				} else if didRemove, rmErr := removeMIDXHostFile(fullPath); rmErr != nil {
					return removed, retained, &object.StorageFailureError{Location: fullPath, Cause: rmErr}
				} else if didRemove {
					removed = append(removed, fullPath)
				}
			}
		}
		_ = fsio.SyncDir(dir)
	}
	s.InvalidateCache()
	return removed, retained, nil
}
