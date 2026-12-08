package objloose

import (
	"context"
	"errors"
	"os"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
)

// Delete removes the loose object files for ids.
func (s *Store) Delete(ctx context.Context, ids ...object.ID) error {
	for _, id := range ids {
		if err := object.ValidateLookupID(s.format, id); err != nil {
			return err
		}
	}
	if err := checkContext(ctx); err != nil || len(ids) == 0 {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tree != nil {
		for _, id := range ids {
			rel, err := relObjectPath(id)
			if err != nil {
				return err
			}
			if err := s.tree.Remove(ctx, rel); err == nil {
				s.touchShardID(id)
			} else if !errors.Is(err, filetree.ErrNoEntry) && !errors.Is(err, os.ErrNotExist) {
				return wrapLooseTreeErr(rel, object.ID{}, false, err)
			}
		}
		return nil
	}
	for _, id := range ids {
		p, _, err := s.storeObjectPath(id)
		if err != nil {
			return err
		}
		if removed, rmErr := removeLooseHostFile(p); rmErr != nil {
			return &object.StorageFailureError{Location: p, Cause: rmErr}
		} else if removed {
			s.touchShardID(id)
		}
	}
	return nil
}

// DeleteLoose removes a single loose object file and syncs its shard directory,
// satisfying [repack.LooseHost].
func (s *Store) DeleteLoose(ctx context.Context, id object.ID) (string, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return "", err
	}
	if s.tree != nil {
		rel, err := relObjectPath(id)
		if err != nil {
			return "", err
		}
		s.mu.Lock()
		rmErr := s.tree.Remove(ctx, rel)
		s.mu.Unlock()
		if rmErr != nil && !errors.Is(rmErr, filetree.ErrNoEntry) && !errors.Is(rmErr, os.ErrNotExist) {
			return "", wrapLooseTreeErr(rel, object.ID{}, false, rmErr)
		}
		if rmErr == nil {
			s.touchShardID(id)
		}
		return rel, nil
	}
	loosePath, shardDir, err := s.storeObjectPath(id)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	existed, rmErr := removeLooseHostFile(loosePath)
	s.mu.Unlock()
	if rmErr != nil {
		return "", &object.StorageFailureError{Location: loosePath, Cause: rmErr}
	}
	if existed {
		s.touchShardID(id)
	}
	if sErr := fsio.SyncDir(shardDir); sErr != nil && (existed || !errors.Is(sErr, os.ErrNotExist)) {
		return loosePath, &object.OutcomeUnknownError{Subject: loosePath, Cause: sErr}
	}
	return loosePath, nil
}
