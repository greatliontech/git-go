package gitdir

import (
	"context"

	"github.com/greatliontech/git-go/object"
)

// Delete removes ids from s via s's composed [repack.NewDeleter] over s's
// maintenance, MIDX, pack, and loose bricks.
func (s *ObjectStore) Delete(ctx context.Context, ids ...object.ID) error {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return err
		}
	}
	return s.deleter.Delete(ctx, ids...)
}
