package reffiles

import (
	"cmp"
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/reference"
)

func (s *Store) acquireLockRel(ctx context.Context, targetRel string, waitBound time.Duration) (hostLock, error) {
	return s.shared.host.acquireLock(ctx, targetRel, waitBound)
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("reffiles: nil context.Context is misuse")
	}
	return ctx.Err()
}

func translateAcquireError(err error, lockDisplayPath string, name reference.Name) error {
	return translateHostLockError(err, lockDisplayPath, "acquire-lock", name)
}

func mapLockfileError(err error, lockPath, op string, name reference.Name) error {
	c := lockfile.Classify(err)
	switch c.Kind {
	case lockfile.KindNone:
		return nil
	case lockfile.KindOutcomeUnknown:
		subj := cmp.Or(c.Path, lockPath)
		return &reference.OutcomeUnknownError{
			Subject:    subj,
			Cause:      c.Cause,
			CleanupErr: c.CleanupErr,
		}
	case lockfile.KindLockHeld:
		p := cmp.Or(c.Path, lockPath)
		return &reference.LockHeldError{
			Resource: p,
			Path:     p,
			Name:     name,
			Cause:    c.Cause,
		}
	case lockfile.KindCanceled:
		return c.Cause
	default:
		p := cmp.Or(c.Path, lockPath)
		o := cmp.Or(c.Op, op)
		return &reference.StorageFailureError{
			Path:       p,
			Op:         o,
			Err:        c.Cause,
			PriorErr:   c.PriorErr,
			CleanupErr: c.CleanupErr,
		}
	}
}

func (s *Store) writeStagedAtomicNoDirSync(ctx context.Context, targetRel string, data []byte) (renamed bool, err error) {
	return s.shared.host.writeStagedAtomicNoDirSync(ctx, targetRel, data)
}

func (s *Store) ensureDirTracking(ctx context.Context, relDir string, syncSet map[hostDirKey]struct{}) error {
	return ensureDirTrackingHost(ctx, s.shared.host, relDir, syncSet, nil)
}

func (s *Store) ensureDirTrackingCreated(ctx context.Context, relDir string, syncSet map[hostDirKey]struct{}, created *[]hostDirKey) error {
	return ensureDirTrackingHost(ctx, s.shared.host, relDir, syncSet, created)
}

func (s *Store) hasNonDirAncestorBelow(relDir string) (string, bool) {
	return hasNonDirAncestorBelowHost(s.shared.host, relDir)
}

func (s *Store) pruneEmptyLooseDirs(leafParentRel string, syncSet map[hostDirKey]struct{}) {
	s.pruneEmptyDirsUnder("", leafParentRel, false, syncSet)
}

func (s *Store) pruneEmptyLogDirs(leafParentRel string, syncSet map[hostDirKey]struct{}) {
	s.pruneEmptyDirsUnder("logs", leafParentRel, true, syncSet)
}

// pruneEmptyDirsUnder removes empty loose or reflog directories strictly below
// baseRel, honoring IgnorePath, MemberFilter, and RetainEmptyDir.
func (s *Store) pruneEmptyDirsUnder(baseRel, leafParentRel string, isLogs bool, syncSet map[hostDirKey]struct{}) {
	bg := context.Background()
	cur := leafParentRel
	for isStrictRelDescendant(cur, baseRel) {
		relSlash := relTrimBase(cur, baseRel)
		if !isLogs && (relSlash == "logs" || strings.HasPrefix(relSlash, "logs/")) {
			return
		}
		if !s.isMemberPath(relSlash, true) {
			return
		}
		if s.shared.retainEmptyDir != nil && s.shared.retainEmptyDir(relSlash) {
			return
		}
		parent := relParent(cur)
		if rmErr := s.shared.host.removeEmptyDir(bg, cur); rmErr != nil {
			if errors.Is(rmErr, os.ErrNotExist) || errors.Is(rmErr, filetree.ErrNoEntry) {
				delete(syncSet, hostDirKey{host: s.shared.host, relDir: cur})
				cur = parent
				continue
			}
			return
		}
		delete(syncSet, hostDirKey{host: s.shared.host, relDir: cur})
		if syncSet != nil {
			syncSet[hostDirKey{host: s.shared.host, relDir: parent}] = struct{}{}
		}
		cur = parent
	}
}
