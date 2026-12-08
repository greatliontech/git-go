package reftable

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// PhysicalStackSnapshot captures the raw physical state of a reftable stack
// directory inspected without taking writer locks.
type PhysicalStackSnapshot struct {
	Format                 object.Format
	Tables                 []StackTable
	FailedCorruptTableName string
	FailedCorruptErr       error
	RemainingNames         []string
	UnexaminedPaths        []string
	CloseFn                func() error
}

// Close releases any underlying file handles held by s. It is safe to call on
// a nil receiver or a snapshot with a nil CloseFn.
func (s *PhysicalStackSnapshot) Close() error {
	if s == nil || s.CloseFn == nil {
		return nil
	}
	return s.CloseFn()
}

// PhysicalStackInspector is optionally implemented by reftable-backed
// reference stores (such as [*StackStore] and stores/reference/reftable.Store)
// that expose raw stack tables and directory state for forensic verification.
//
// Implementations read tables.list without acquiring writer locks, open each
// listed table in oldest-to-newest stack order, stop at the first corrupt
// table by recording FailedCorruptTableName, FailedCorruptErr, and
// RemainingNames while keeping the already-opened prefix in Tables, return
// storage I/O or context errors directly after closing any opened handles, and
// populate UnexaminedPaths with sorted unlisted regular, symlink, and other
// non-directory entries in the stack directory excluding tables.list.
type PhysicalStackInspector interface {
	OpenPhysicalStack(ctx context.Context) (PhysicalStackSnapshot, error)
}

var _ PhysicalStackInspector = (*StackStore)(nil)

// OpenPhysicalStack inspects s's listed reftable files and unlisted stack
// directory entries without taking writer locks, implementing
// [PhysicalStackInspector].
func (s *StackStore) OpenPhysicalStack(ctx context.Context) (PhysicalStackSnapshot, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in OpenPhysicalStack is misuse")
	}
	format := s.shared.format
	if err := checkStackContext(ctx); err != nil {
		return PhysicalStackSnapshot{Format: format}, err
	}
	if err := s.checkClosed("inspect-stack"); err != nil {
		return PhysicalStackSnapshot{Format: format}, err
	}

	host := s.shared.host
	for range 16 {
		if cErr := checkStackContext(ctx); cErr != nil {
			return PhysicalStackSnapshot{Format: format}, cErr
		}
		listBytes, listExists, lErr := host.ReadTablesList(ctx)
		if lErr != nil {
			return PhysicalStackSnapshot{
				Format:          format,
				UnexaminedPaths: []string{hostTablesListPath(host)},
			}, lErr
		}
		var names []string
		if listExists {
			names, lErr = ParseTablesList(listBytes)
			if lErr != nil {
				return PhysicalStackSnapshot{
					Format:          format,
					UnexaminedPaths: []string{hostTablesListPath(host)},
				}, lErr
			}
		}

		opened := make([]HostTable, 0, len(names))
		tables := make([]StackTable, 0, len(names))
		var failedName string
		var failedErr error
		var remaining []string
		reloaded := false

		for i, base := range names {
			if cErr := checkStackContext(ctx); cErr != nil {
				closeHostTables(opened)
				return PhysicalStackSnapshot{
					Format:         format,
					RemainingNames: slices.Clone(names[i:]),
				}, cErr
			}
			ht, oErr := host.OpenTableFile(ctx, base)
			if oErr != nil {
				if errors.Is(oErr, fs.ErrNotExist) {
					afterBytes, afterExists, rErr := host.ReadTablesList(ctx)
					if rErr == nil && (afterExists != listExists || !bytes.Equal(listBytes, afterBytes)) {
						closeHostTables(opened)
						reloaded = true
						break
					}
				}
				closeHostTables(opened)
				return PhysicalStackSnapshot{
					Format:         format,
					RemainingNames: slices.Clone(names[i:]),
				}, oErr
			}
			tr, tErr := OpenTableContext(ctx, ht, ht.Size(), format)
			if tErr != nil {
				_ = ht.Close()
				if errors.Is(tErr, reference.ErrCorrupt) {
					failedName = base
					failedErr = tErr
					if i+1 < len(names) {
						remaining = slices.Clone(names[i+1:])
					}
					break
				}
				closeHostTables(opened)
				return PhysicalStackSnapshot{
					Format:         format,
					RemainingNames: slices.Clone(names[i:]),
				}, tErr
			}
			opened = append(opened, ht)
			tables = append(tables, StackTable{Name: base, Reader: tr})
		}
		if reloaded {
			continue
		}

		var unexamined []string
		if dirHost, ok := host.(DirectoryStackHost); ok {
			dirEntries, dErr := dirHost.ListEntries(ctx)
			if dErr != nil {
				closeHostTables(opened)
				return PhysicalStackSnapshot{Format: format}, dErr
			}
			listedSet := make(map[string]struct{}, len(names))
			for _, n := range names {
				listedSet[n] = struct{}{}
			}
			for _, ent := range dirEntries {
				if ent.Name == "tables.list" || ent.Kind == HostEntryDir {
					continue
				}
				if _, listed := listedSet[ent.Name]; listed {
					continue
				}
				unexamined = append(unexamined, ent.Name)
			}
			slices.Sort(unexamined)
		}

		var closeOnce sync.Once
		var closeErr error
		closeFn := func() error {
			closeOnce.Do(func() {
				var errs []error
				for _, ht := range opened {
					if ht != nil {
						if err := ht.Close(); err != nil {
							errs = append(errs, err)
						}
					}
				}
				closeErr = errors.Join(errs...)
			})
			return closeErr
		}

		return PhysicalStackSnapshot{
			Format:                 format,
			Tables:                 tables,
			FailedCorruptTableName: failedName,
			FailedCorruptErr:       failedErr,
			RemainingNames:         remaining,
			UnexaminedPaths:        unexamined,
			CloseFn:                closeFn,
		}, nil
	}

	return PhysicalStackSnapshot{Format: format}, &reference.StorageFailureError{
		Path: hostTablesListPath(host),
		Op:   "inspect-tables-list",
		Err:  errors.New("concurrent tables.list churn exceeded retry bound"),
	}
}
