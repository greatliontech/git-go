package refreftable

import (
	"context"

	"github.com/greatliontech/git-go/reference/reftable"
)

var _ reftable.PhysicalStackInspector = (*Store)(nil)

// OpenPhysicalStack inspects s's listed reftable files and unlisted stack
// directory entries without taking writer locks, implementing
// [reftable.PhysicalStackInspector].
func (s *Store) OpenPhysicalStack(ctx context.Context) (reftable.PhysicalStackSnapshot, error) {
	return s.stack.OpenPhysicalStack(ctx)
}
