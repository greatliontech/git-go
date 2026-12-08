package reftable

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"time"

	"github.com/greatliontech/git-go/reference"
)

// HostEntryKind classifies an entry inside a reftable stack directory.
type HostEntryKind uint8

const (
	// HostEntryRegular identifies a regular file entry.
	HostEntryRegular HostEntryKind = 1
	// HostEntrySymlink identifies a symbolic link entry.
	HostEntrySymlink HostEntryKind = 2
	// HostEntryDir identifies a directory entry.
	HostEntryDir HostEntryKind = 3
	// HostEntryOther identifies any non-regular, non-symlink, non-directory entry.
	HostEntryOther HostEntryKind = 4
)

// String returns a human-readable name for k.
func (k HostEntryKind) String() string {
	switch k {
	case HostEntryRegular:
		return "regular"
	case HostEntrySymlink:
		return "symlink"
	case HostEntryDir:
		return "dir"
	case HostEntryOther:
		return "other"
	default:
		return fmt.Sprintf("HostEntryKind(%d)", uint8(k))
	}
}

// HostDirEntry describes one entry in a reftable stack directory.
type HostDirEntry struct {
	Name string
	Kind HostEntryKind
	Size int64
}

// HostTable is an opened immutable reftable file handle. Implementations that
// also implement [ReaderAtContext] receive caller contexts on all table reads.
type HostTable interface {
	io.ReaderAt
	io.Closer
	Size() int64
}

// StagedTable holds an uncommitted temporary compaction table before final
// publication under tables.list.lock.
type StagedTable interface {
	// Publish durably installs the staged table at a newly allocated unique
	// filename for [minUpdateIndex, maxUpdateIndex], returning the allocated
	// basename and a best-effort discard callback used if subsequent pre-commit
	// steps abort before tables.list is committed.
	Publish(ctx context.Context, minUpdateIndex, maxUpdateIndex uint64) (tableName string, discard func(), err error)
	// Cleanup discards any uncommitted temporary file best-effort.
	Cleanup() error
}

// TableLock represents an exclusive per-table <name>.lock held across compaction.
type TableLock interface {
	Release() error
}

// StackLock represents an exclusive tables.list.lock held for atomic stack
// publication or compaction list replacement.
type StackLock interface {
	LockPath() string
	// PublishTable allocates a unique <min>-<max>-<rand>.ref filename, stages
	// tableBytes durably, invokes beforeCommit (if non-nil) before modifying
	// tables.list, writes append(curNames, tableName) to tables.list.lock, and
	// commits tables.list.
	PublishTable(
		ctx context.Context,
		minUpdateIndex, maxUpdateIndex uint64,
		curNames []string,
		tableBytes []byte,
		beforeCommit func() error,
	) (tableName string, err error)
	// CommitTablesList writes listBytes to tables.list.lock and commits the
	// replacement tables.list. When commit fails with an uncertain directory
	// sync, outcomeUnknown is true so compaction retains any newly installed
	// table and reports input retirements as unattempted.
	CommitTablesList(ctx context.Context, listBytes []byte) (outcomeUnknown bool, err error)
	Rollback() error
}

// CompactionRecheckHook is optionally implemented by a [StackHost] to observe
// the window immediately before [StackStore.Compact] reacquires
// tables.list.lock when ReleaseListLockDuringWrite is enabled.
type CompactionRecheckHook interface {
	BeforeCompactionRecheck()
}

// StackOrderKeyer is optionally implemented by a [StackHost] to provide a
// canonical lock-ordering key (such as a symlink-resolved absolute directory
// path) when acquiring multiple stack write locks simultaneously.
type StackOrderKeyer interface {
	StackOrderKey() string
}

// TablesListStamp captures a comparable host-provided validity stamp for
// tables.list (such as filesystem device, inode, size, and modification time).
// When Valid is false, stat-based reuse is disabled and [*StackStore] falls
// back to reading tables.list bytes.
type TablesListStamp struct {
	Valid    bool
	DeviceID uint64
	Inode    uint64
	Size     int64
	ModSec   int64
	ModNsec  int32
}

// TablesListStatter is optionally implemented by a [StackHost] to validate
// tables.list metadata without reading its contents on cache hits and to
// capture an atomic validity stamp alongside tables.list bytes on cache misses.
type TablesListStatter interface {
	// StatTablesList inspects tables.list without reading its contents.
	// When tables.list is absent, exists is false and err is nil.
	// When tables.list exists but cannot be validly stamped, stamp.Valid is false.
	StatTablesList(ctx context.Context) (stamp TablesListStamp, exists bool, err error)
	// ReadTablesListStamped reads tables.list together with a validity stamp
	// captured atomically from the same file instance (for example via open,
	// fstat, and read). When tables.list is absent, exists is false and err is nil.
	ReadTablesListStamped(ctx context.Context) (data []byte, stamp TablesListStamp, exists bool, err error)
}

// StackHost abstracts the minimal table-list and immutable-table storage and
// publication primitives required by [*StackStore] without coupling package
// reftable to OS filesystem, directory-entry, or `.lock`-file mechanics.
//
// Hosts that also implement [reference.StoreIdentityReporter] supply a stable
// [reference.StoreID] across independent handles, hosts implementing
// [TablesListStatter] enable metadata-validated tables.list reuse without
// re-reading tables.list bytes on cache hits, and directory-backed hosts may
// optionally implement [DirectoryStackHost] to enable per-table compaction
// `.lock` coordination, directory fsyncs, and physical orphan inspection or
// cleanup.
type StackHost interface {
	StackPath() string

	// ReadTablesList reads raw tables.list bytes, returning exists == false and
	// a nil error when tables.list is absent.
	ReadTablesList(ctx context.Context) (data []byte, exists bool, err error)
	// OpenTableFile opens an immutable table file by basename. When the file is
	// absent, the returned error satisfies errors.Is(err, fs.ErrNotExist).
	OpenTableFile(ctx context.Context, name string) (HostTable, error)

	AcquireStackLock(ctx context.Context, waitBound time.Duration) (StackLock, error)
	StageTable(ctx context.Context, tableBytes []byte) (StagedTable, error)
	// UnlinkTable unlinks name from the stack. When an active open reader
	// prevents removal, busy is true alongside the underlying error.
	UnlinkTable(name string) (busy bool, err error)
}

// DirectoryStackHost is optionally implemented by directory-backed [StackHost]
// implementations to support physical directory enumeration, per-table `.lock`
// coordination, custom diagnostic paths, and stack directory synchronization
// during compaction retirement, [StackStore.OpenPhysicalStack], and
// [StackStore.CleanUnlisted].
type DirectoryStackHost interface {
	StackHost
	TablesListPath() string
	TablesListLockPath() string
	TablePath(name string) string
	// ListEntries lists non-vanished entries in the stack directory without
	// following symbolic links.
	ListEntries(ctx context.Context) ([]HostDirEntry, error)
	// StatEntry inspects a single entry in the stack directory without
	// following symbolic links, returning exists == false when absent.
	StatEntry(ctx context.Context, name string) (entry HostDirEntry, exists bool, err error)
	// HasTableLock reports whether <tableName>.lock currently exists.
	HasTableLock(ctx context.Context, tableName string) (bool, error)
	AcquireTableLock(ctx context.Context, tableName string, waitBound time.Duration) (TableLock, error)
	SyncStackDir() error
}

func hostTablesListPath(host StackHost) string {
	if dh, ok := host.(DirectoryStackHost); ok {
		return dh.TablesListPath()
	}
	return path.Join(host.StackPath(), "tables.list")
}

func hostTablesListLockPath(host StackHost) string {
	if dh, ok := host.(DirectoryStackHost); ok {
		return dh.TablesListLockPath()
	}
	return path.Join(host.StackPath(), "tables.list.lock")
}

func hostTablePath(host StackHost, name string) string {
	if dh, ok := host.(DirectoryStackHost); ok {
		return dh.TablePath(name)
	}
	return path.Join(host.StackPath(), name)
}

// AllocRandomTableName allocates a unique canonical reftable filename for
// [minUpdateIndex, maxUpdateIndex] in stackPath by probing exists up to 64
// times with cryptographic random 32-bit suffixes.
func AllocRandomTableName(
	stackPath string,
	minUpdateIndex, maxUpdateIndex uint64,
	exists func(name string) (bool, error),
) (string, error) {
	for range 64 {
		var rnd [4]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return "", &reference.StorageFailureError{Path: stackPath, Op: "rand-table-name", Err: err}
		}
		name := FormatTableName(minUpdateIndex, maxUpdateIndex, binary.BigEndian.Uint32(rnd[:]))
		if exists == nil {
			return name, nil
		}
		taken, err := exists(name)
		if err != nil {
			return "", err
		}
		if !taken {
			return name, nil
		}
	}
	return "", &reference.StorageFailureError{
		Path: stackPath,
		Op:   "alloc-table-name",
		Err:  errors.New("exhausted unique reftable filename attempts"),
	}
}
