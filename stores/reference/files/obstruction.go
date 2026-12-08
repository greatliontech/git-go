package reffiles

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/reference"
)

type subtreeScanResult struct {
	descendantRef      string
	outsideEntryPath   string
	descendantLockPath string
	leftoverLogs       []string
}

func (s *Store) scanCreationSubtrees(ctx context.Context, tStr, lRel, lgRel string) (subtreeScanResult, error) {
	var res subtreeScanResult

	// Check packed-refs for any descendant with prefix tStr+"/".
	desc, err := s.firstPackedDescendant(ctx, tStr)
	if err != nil {
		return res, err
	}
	res.descendantRef = desc

	if lfi, exists, stErr := s.shared.host.lstat(ctx, lRel); stErr != nil {
		return res, mapTreeErrorToReference(stErr, s.displayPath(lRel), "lstat-loose")
	} else if exists && lfi.isDir() {
		if err := s.walkLooseObstructionSubtree(ctx, lRel, &res); err != nil {
			return res, err
		}
	}
	if lgRel != "" {
		if lfi, exists, stErr := s.shared.host.lstat(ctx, lgRel); stErr != nil {
			return res, mapTreeErrorToReference(stErr, s.displayPath(lgRel), "lstat-log")
		} else if exists && lfi.isDir() {
			if err := s.walkLogObstructionSubtree(ctx, lgRel, tStr, &res); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

func (s *Store) walkLooseObstructionSubtree(ctx context.Context, relPrefix string, res *subtreeScanResult) error {
	entries, exists, err := s.shared.host.readDir(ctx, relPrefix)
	if err != nil {
		return mapTreeErrorToReference(err, s.displayPath(relPrefix), "readdir")
	}
	if !exists {
		return nil
	}
	for _, de := range entries {
		base := de.name
		childRel := relPrefix + "/" + base
		childDisp := s.displayPath(childRel)
		if de.isDir() {
			if base[0] == '.' || strings.HasSuffix(base, ".lock") || !s.isMemberPath(childRel, true) {
				if res.outsideEntryPath == "" {
					res.outsideEntryPath = childDisp
				}
				continue
			}
			if err := s.walkLooseObstructionSubtree(ctx, childRel, res); err != nil {
				return err
			}
			continue
		}
		if strings.HasSuffix(base, ".lock") && base[0] != '.' {
			if res.descendantLockPath == "" || childDisp < res.descendantLockPath {
				res.descendantLockPath = childDisp
			}
			continue
		}
		if base[0] == '.' || !s.isMemberPath(childRel, false) || s.isExcludedRaw(childRel) {
			if res.outsideEntryPath == "" {
				res.outsideEntryPath = childDisp
			}
			continue
		}
		if res.descendantRef == "" || childRel < res.descendantRef {
			res.descendantRef = childRel
		}
	}
	return nil
}

func (s *Store) walkLogObstructionSubtree(ctx context.Context, logDirRel, refPrefix string, res *subtreeScanResult) error {
	entries, exists, err := s.shared.host.readDir(ctx, logDirRel)
	if err != nil {
		return mapTreeErrorToReference(err, s.displayPath(logDirRel), "readdir-logs")
	}
	if !exists {
		return nil
	}
	for _, de := range entries {
		base := de.name
		childLogRel := logDirRel + "/" + base
		childRefRel := refPrefix + "/" + base
		childDisp := s.displayPath(childLogRel)
		if de.isDir() {
			if base[0] == '.' || strings.HasSuffix(base, ".lock") || !s.isMemberPath(childRefRel, true) {
				if res.outsideEntryPath == "" {
					res.outsideEntryPath = childDisp
				}
				continue
			}
			if err := s.walkLogObstructionSubtree(ctx, childLogRel, childRefRel, res); err != nil {
				return err
			}
			continue
		}
		if strings.HasSuffix(base, ".lock") && base[0] != '.' {
			if res.descendantLockPath == "" || childDisp < res.descendantLockPath {
				res.descendantLockPath = childDisp
			}
			continue
		}
		if base[0] == '.' || !de.isRegular() || !s.isMemberPath(childRefRel, false) || s.isExcludedRaw(childRefRel) {
			if res.outsideEntryPath == "" {
				res.outsideEntryPath = childDisp
			}
			continue
		}
		res.leftoverLogs = append(res.leftoverLogs, childRefRel)
	}
	return nil
}

// classifyDirectoryObstruction classifies directory obstructions in exact
// priority order: (1) descendant reference -> NameConflictError; (2) non-lock
// entry outside reference membership -> BatchStorageFailureError without retry;
// (3) descendant native lock -> retry within deadline or LockHeldError(lockPath);
// (4) re-made directory holding only empty dirs/leftover logs -> retry within
// deadline or LockHeldError(loosePath).
func (s *Store) classifyDirectoryObstruction(
	ctx context.Context,
	tName reference.Name,
	lRel, lgRel string,
	u reference.Update,
	idx int,
	deadline time.Time,
	backoff *time.Duration,
	remadeDir bool,
	appliedUpdates []reference.Update,
) error {
	lDisp := s.displayPath(lRel)
	scan, err := s.scanCreationSubtrees(ctx, tName.String(), lRel, lgRel)
	if err != nil {
		return attachStepBatchErr(err, u, idx, appliedUpdates, lDisp)
	}
	if scan.descendantRef != "" {
		return &reference.NameConflictError{
			Name:        tName,
			Conflicting: reference.RawName(scan.descendantRef),
			Update:      reference.CloneUpdatePtr(u),
			Index:       idx,
			Applied:     slices.Clone(appliedUpdates),
		}
	}
	if scan.outsideEntryPath != "" {
		return &reference.BatchStorageFailureError{
			Path:    scan.outsideEntryPath,
			Update:  reference.CloneUpdatePtr(u),
			Index:   idx,
			Applied: slices.Clone(appliedUpdates),
			Cause:   os.ErrExist,
		}
	}
	if scan.descendantLockPath != "" {
		waited, wErr := lockfile.WaitBackoff(ctx, deadline, backoff)
		if wErr != nil {
			return wErr
		}
		if !waited {
			return &reference.LockHeldError{
				Resource: scan.descendantLockPath,
				Path:     scan.descendantLockPath,
				Name:     tName,
				Update:   reference.CloneUpdatePtr(u),
				Index:    idx,
				Applied:  slices.Clone(appliedUpdates),
			}
		}
		return nil
	}
	if remadeDir {
		waited, wErr := lockfile.WaitBackoff(ctx, deadline, backoff)
		if wErr != nil {
			return wErr
		}
		if !waited {
			return &reference.LockHeldError{
				Resource: lDisp,
				Path:     lDisp,
				Name:     tName,
				Update:   reference.CloneUpdatePtr(u),
				Index:    idx,
				Applied:  slices.Clone(appliedUpdates),
			}
		}
	}
	return nil
}

func (s *Store) prepareLooseAndLogPathsBeforeInstall(
	ctx context.Context,
	tName reference.Name,
	lRel, lgRel string,
	curExists bool,
	u reference.Update,
	idx int,
	deadline time.Time,
	backoff *time.Duration,
	stepSync map[hostDirKey]struct{},
	appliedUpdates []reference.Update,
) error {
	lDisp := s.displayPath(lRel)
	lgDisp := s.displayPath(lgRel)
	for {
		scan, err := s.scanCreationSubtrees(ctx, tName.String(), lRel, lgRel)
		if err != nil {
			return attachStepBatchErr(err, u, idx, appliedUpdates, lDisp)
		}
		if scan.descendantRef != "" {
			return &reference.NameConflictError{
				Name:        tName,
				Conflicting: reference.RawName(scan.descendantRef),
				Update:      reference.CloneUpdatePtr(u),
				Index:       idx,
				Applied:     slices.Clone(appliedUpdates),
			}
		}
		if scan.outsideEntryPath != "" {
			return &reference.BatchStorageFailureError{
				Path:    scan.outsideEntryPath,
				Update:  reference.CloneUpdatePtr(u),
				Index:   idx,
				Applied: slices.Clone(appliedUpdates),
				Cause:   os.ErrExist,
			}
		}
		if scan.descendantLockPath != "" {
			waited, wErr := lockfile.WaitBackoff(ctx, deadline, backoff)
			if wErr != nil {
				return wErr
			}
			if !waited {
				return &reference.LockHeldError{
					Resource: scan.descendantLockPath,
					Path:     scan.descendantLockPath,
					Name:     tName,
					Update:   reference.CloneUpdatePtr(u),
					Index:    idx,
					Applied:  slices.Clone(appliedUpdates),
				}
			}
			continue
		}

		// Clear logs/<name> directory before loose-path directory,
		// or unlink leftover regular file at logs/<name> on creation.
		retryPrep := false
		if lgRel != "" {
			if lfi, exists, stErr := s.shared.host.lstat(ctx, lgRel); stErr == nil && exists {
				if lfi.isDir() {
					slices.Sort(scan.leftoverLogs)
					for _, descRel := range scan.leftoverLogs {
						if s.isExcludedRaw(descRel) {
							continue
						}
						descLooseRel, dOK := looseRel(descRel)
						descLogRel, lgOK := logRel(descRel)
						if !dOK || !lgOK {
							continue
						}
						rem := max(time.Until(deadline), 0)
						var descCreated []hostDirKey
						cleanupDescCreated := func() {
							if len(descCreated) == 0 {
								return
							}
							cleanupSync := make(map[hostDirKey]struct{})
							_ = removeEmptyCreatedDirs(descCreated, cleanupSync)
							descCreated = nil
							if len(cleanupSync) > 0 {
								_, _ = syncTrackedDirs(cleanupSync)
							}
						}
						if mkErr := s.ensureDirTrackingCreated(ctx, relParent(descLooseRel), stepSync, &descCreated); mkErr != nil {
							_ = removeEmptyCreatedDirs(descCreated, stepSync)
							retryPrep = true
							break
						}
						descLockDisp := s.displayLockPath(descLooseRel)
						descLock, acqErr := s.acquireLockRel(ctx, descLooseRel, rem)
						if acqErr != nil {
							cleanupDescCreated()
							return attachStepBatchErr(translateAcquireError(acqErr, descLockDisp, tName), u, idx, appliedUpdates, descLockDisp)
						}
						_, descExists, _, _, chkErr := s.readCurrentAndRawUnderLock(ctx, descRel, descLooseRel)
						if chkErr != nil {
							_ = descLock.Rollback()
							cleanupDescCreated()
							return attachStepBatchErr(chkErr, u, idx, appliedUpdates, s.displayPath(descLooseRel))
						}
						if descExists {
							_ = descLock.Rollback()
							cleanupDescCreated()
							return &reference.NameConflictError{
								Name:        tName,
								Conflicting: reference.RawName(descRel),
								Update:      reference.CloneUpdatePtr(u),
								Index:       idx,
								Applied:     slices.Clone(appliedUpdates),
							}
						}
						if _, rmErr := s.shared.host.removeFile(ctx, descLogRel); rmErr != nil {
							_ = descLock.Rollback()
							cleanupDescCreated()
							if errors.Is(rmErr, reference.ErrOutcomeUnknown) {
								return &reference.BatchOutcomeUnknownError{
									Subject: tName.String(),
									Update:  reference.CloneUpdatePtr(u),
									Index:   idx,
									Applied: slices.Clone(appliedUpdates),
									Cause:   rmErr,
								}
							}
							return &reference.BatchStorageFailureError{
								Path:    s.displayPath(descLogRel),
								Update:  reference.CloneUpdatePtr(u),
								Index:   idx,
								Applied: slices.Clone(appliedUpdates),
								Cause:   rmErr,
							}
						}
						stepSync[hostDirKey{host: s.shared.host, relDir: relParent(descLogRel)}] = struct{}{}
						_ = descLock.Rollback()
						// Prune any empty loose dirs created just to take descLock.
						_ = removeEmptyCreatedDirs(descCreated, stepSync)
						pruneEmptySubdirsBelowHost(s.shared.host, lRel, relParent(descLooseRel), stepSync)
					}
					if !retryPrep {
						if rmDirErr := removeEmptyDirTreeHost(s.shared.host, lgRel, stepSync); rmDirErr != nil {
							if obsErr := s.classifyDirectoryObstruction(ctx, tName, lRel, lgRel, u, idx, deadline, backoff, true, appliedUpdates); obsErr != nil {
								return obsErr
							}
							continue
						}
					}
				} else if !curExists && !s.isExcludedRaw(tName.String()) {
					if !lfi.isRegular() {
						return &reference.BatchStorageFailureError{
							Path:    lgDisp,
							Update:  reference.CloneUpdatePtr(u),
							Index:   idx,
							Applied: slices.Clone(appliedUpdates),
							Cause:   os.ErrExist,
						}
					}
					if _, rmErr := s.shared.host.removeFile(ctx, lgRel); rmErr != nil {
						if errors.Is(rmErr, reference.ErrOutcomeUnknown) {
							return &reference.BatchOutcomeUnknownError{
								Subject: tName.String(),
								Update:  reference.CloneUpdatePtr(u),
								Index:   idx,
								Applied: slices.Clone(appliedUpdates),
								Cause:   rmErr,
							}
						}
						return &reference.BatchStorageFailureError{
							Path:    lgDisp,
							Update:  reference.CloneUpdatePtr(u),
							Index:   idx,
							Applied: slices.Clone(appliedUpdates),
							Cause:   rmErr,
						}
					}
					stepSync[hostDirKey{host: s.shared.host, relDir: relParent(lgRel)}] = struct{}{}
				}
			}
		}
		if retryPrep {
			if obsErr := s.classifyDirectoryObstruction(ctx, tName, lRel, lgRel, u, idx, deadline, backoff, true, appliedUpdates); obsErr != nil {
				return obsErr
			}
			continue
		}

		// Remove empty directory tree at loose path if occupied by a directory.
		if lfi, exists, stErr := s.shared.host.lstat(ctx, lRel); stErr == nil && exists && lfi.isDir() {
			if rmDirErr := removeEmptyDirTreeHost(s.shared.host, lRel, stepSync); rmDirErr != nil {
				if obsErr := s.classifyDirectoryObstruction(ctx, tName, lRel, lgRel, u, idx, deadline, backoff, true, appliedUpdates); obsErr != nil {
					return obsErr
				}
				continue
			}
		}
		parentRel := relParent(lRel)
		if mkErr := s.ensureDirTracking(ctx, parentRel, stepSync); mkErr != nil {
			if ancRel, obstructed := s.hasNonDirAncestorBelow(parentRel); obstructed && s.isMemberPath(ancRel, false) && !s.isExcludedRaw(ancRel) {
				return &reference.NameConflictError{
					Name:        tName,
					Conflicting: reference.RawName(ancRel),
					Update:      reference.CloneUpdatePtr(u),
					Index:       idx,
					Applied:     slices.Clone(appliedUpdates),
				}
			}
			return attachStepBatchErr(mkErr, u, idx, appliedUpdates, s.displayPath(parentRel))
		}
		return nil
	}
}

// ensureLogParentDirs removes any leftover ancestor regular log file whose
// reference is absent before creating parent directories under logs/.
func (s *Store) ensureLogParentDirs(lgRel string, stepSync map[hostDirKey]struct{}) error {
	bg := context.Background()
	cur := relParent(lgRel)
	for isStrictRelDescendant(cur, "logs") {
		if fi, exists, stErr := s.shared.host.lstat(bg, cur); stErr == nil && exists && !fi.isDir() {
			ancRef := relTrimBase(cur, "logs")
			if fi.isRegular() && s.isMemberPath(ancRef, false) && !s.isExcludedRaw(ancRef) {
				if ancLoose, ok := looseRel(ancRef); ok {
					if _, refExists, _, _, chkErr := s.readCurrentAndRawUnderLock(bg, ancRef, ancLoose); chkErr == nil && !refExists {
						if removed, rmErr := s.shared.host.removeFile(bg, cur); rmErr == nil && removed {
							stepSync[hostDirKey{host: s.shared.host, relDir: relParent(cur)}] = struct{}{}
						}
					}
				}
			}
		}
		cur = relParent(cur)
	}
	return s.ensureDirTracking(bg, relParent(lgRel), stepSync)
}

// clearLogPathForInstalledRef clears leftover logs and empty directories when
// logs/<name> is a directory after loose installation without descendant locks,
// failing if a non-member obstruction is encountered.
func (s *Store) clearLogPathForInstalledRef(
	lgRel, relPrefix string,
	stepSync map[hostDirKey]struct{},
) (obstructPath string, err error) {
	bg := context.Background()
	lgDisp := s.displayPath(lgRel)
	lfi, exists, stErr := s.shared.host.lstat(bg, lgRel)
	if stErr != nil {
		return lgDisp, stErr
	}
	if !exists {
		return "", nil
	}
	if !lfi.isDir() {
		if !lfi.isRegular() {
			return lgDisp, os.ErrExist
		}
		return "", nil
	}
	return s.clearLeftoverLogDirRecursive(bg, lgRel, relPrefix, stepSync)
}

func (s *Store) clearLeftoverLogDirRecursive(
	ctx context.Context,
	logDirRel, refPrefix string,
	stepSync map[hostDirKey]struct{},
) (obstructPath string, err error) {
	dirDisp := s.displayPath(logDirRel)
	entries, exists, rErr := s.shared.host.readDir(ctx, logDirRel)
	if rErr != nil {
		return dirDisp, rErr
	}
	if !exists {
		return "", nil
	}
	for _, de := range entries {
		base := de.name
		childLogRel := logDirRel + "/" + base
		childRefRel := refPrefix + "/" + base
		childDisp := s.displayPath(childLogRel)
		if de.isDir() {
			if base[0] == '.' || strings.HasSuffix(base, ".lock") || !s.isMemberPath(childRefRel, true) {
				return childDisp, os.ErrExist
			}
			if obs, cErr := s.clearLeftoverLogDirRecursive(ctx, childLogRel, childRefRel, stepSync); cErr != nil {
				return obs, cErr
			}
			continue
		}
		if base[0] == '.' || strings.HasSuffix(base, ".lock") || !de.isRegular() || !s.isMemberPath(childRefRel, false) || s.isExcludedRaw(childRefRel) {
			return childDisp, os.ErrExist
		}
		if _, rmErr := s.shared.host.removeFile(ctx, childLogRel); rmErr != nil {
			return childDisp, rmErr
		}
	}
	if rmErr := s.shared.host.removeEmptyDir(ctx, logDirRel); rmErr != nil && !os.IsNotExist(rmErr) {
		return dirDisp, rmErr
	}
	delete(stepSync, hostDirKey{host: s.shared.host, relDir: logDirRel})
	if stepSync != nil {
		stepSync[hostDirKey{host: s.shared.host, relDir: relParent(logDirRel)}] = struct{}{}
	}
	return "", nil
}
