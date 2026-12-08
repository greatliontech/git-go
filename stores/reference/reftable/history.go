package refreftable

import (
	"context"

	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
)

// History returns surviving history entries for name in descending update-index
// order, omitting existence markers.
func (s *Store) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return s.stack.History(ctx, name)
}

// HasHistory reports whether any non-deleted log record exists for name,
// including existence markers.
func (s *Store) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return s.stack.HasHistory(ctx, name)
}

// HistoryNames returns every reference name in s that has at least one
// non-deleted log record, including existence markers, in unsigned-byte Name
// order.
func (s *Store) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return s.stack.HistoryNames(ctx)
}

// AppendHistory publishes one log-only table at a fresh update index containing
// the normalized history entry and no reference records.
func (s *Store) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	return s.stack.AppendHistory(ctx, req)
}

// ImportHistory replaces or seeds the reflog history for name in chronological
// oldest-to-newest order without modifying the reference value, or writes a
// type-1 existence marker when entries is empty.
func (s *Store) ImportHistory(ctx context.Context, name reference.Name, entries []reflog.Entry) error {
	return s.stack.ImportHistory(ctx, name, entries)
}

// Expire performs explicit predicate-based history expiry under tables.list.lock
// while retaining any caller-supplied coordination lock hold through durable
// completion.
func (s *Store) Expire(ctx context.Context, opts reftable.ExpireOptions) (reflog.Result, error) {
	return s.stack.Expire(ctx, opts)
}

// DeleteHistory deletes selected history entries (by ordinal set or predicate)
// or removes the whole log in one atomic reftable publication, retaining the
// oldest surviving entry's original OldID on rewrite and installing an existence
// marker when all entries are deleted without removing the log.
func (s *Store) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	return s.stack.DeleteHistory(ctx, req)
}
