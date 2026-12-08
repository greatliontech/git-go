// Package refreftable implements a reftable-layout reference store
// brick over a reftable/ stack directory (tables.list and immutable .ref files)
// by supplying an OS filesystem and lockfile [reftable.StackHost] to
// [reftable.StackStore].
package refreftable

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
)

// DefaultLockTimeout is the default wait bound in [DefaultOptions] for acquiring
// reftable tables.list.lock or per-table compaction locks.
const DefaultLockTimeout = reftable.DefaultStackLockTimeout

// DefaultCoordinationLockTimeout is the default wait bound in [DefaultOptions]
// for in-process whole-operation serialization.
const DefaultCoordinationLockTimeout = reftable.DefaultStackCoordinationTimeout

// ValidateLockTimeout validates a plain lock-timeout duration, failing with
// [*reftable.InvalidOptionsError] when negative. A zero duration performs one
// non-waiting lock attempt.
func ValidateLockTimeout(timeout time.Duration) (time.Duration, error) {
	return reftable.ValidateStackLockTimeout(timeout)
}

// Options configures [Open] and [OpenTree] for a reftable stack store brick.
// The zero value uses literal zero lock timeouts (one non-waiting lock attempt)
// and omits optional object-index sections; use [DefaultOptions] for standard
// interactive defaults.
type Options struct {
	Writer                  reftable.WriterOptions
	CompactionFactor        int
	CompactionPolicy        reftable.CompactionPolicy
	LockTimeout             time.Duration
	CoordinationLockTimeout time.Duration
	Perm                    fsio.SharedPerm
	CompanionPID            int
	Validator               reference.Validator
	ExcludeNames            func(reference.Name) bool
	// TrackedSymref optionally names the symbolic reference (such as HEAD) that
	// batch updates inspect and dual-log when updating its resolved direct target.
	// Zero disables implicit symbolic-reference dual-logging unless overridden per batch.
	TrackedSymref reference.Name
	// RetargetSymref optionally names the symbolic reference (such as HEAD) that
	// rename transfers inspect, retarget, and dual-log when its direct target is
	// Source. Zero disables implicit rename retargeting unless overridden per call.
	RetargetSymref    reference.Name
	CoordinationOwner reference.StoreID
}

// DefaultOptions returns standard options for [Open] and [OpenTree], enabling
// object-index sections, geometric compaction factor 2, and default lock wait bounds.
func DefaultOptions() Options {
	return Options{
		Writer:                  reftable.DefaultWriterOptions(),
		CompactionFactor:        reftable.DefaultCompactionFactor,
		LockTimeout:             DefaultLockTimeout,
		CoordinationLockTimeout: DefaultCoordinationLockTimeout,
	}
}

func toStackOptions(opts Options) reftable.StackOptions {
	return reftable.StackOptions{
		Writer:                  opts.Writer,
		CompactionFactor:        opts.CompactionFactor,
		CompactionPolicy:        opts.CompactionPolicy,
		LockTimeout:             opts.LockTimeout,
		CoordinationLockTimeout: opts.CoordinationLockTimeout,
		Validator:               opts.Validator,
		ExcludeNames:            opts.ExcludeNames,
		TrackedSymref:           opts.TrackedSymref,
		RetargetSymref:          opts.RetargetSymref,
		CoordinationOwner:       opts.CoordinationOwner,
	}
}

// ValidateOptions validates opts's writer, compaction-factor, lock-timeout,
// coordination-timeout, and symbolic-reference settings without accessing storage.
func ValidateOptions(opts Options) error {
	return reftable.ValidateStackOptions(toStackOptions(opts))
}

type storeIdentityKey struct {
	stack string
}

type sharedState struct {
	tree                 filetree.Tree
	stackDir             string
	canonicalStack       string
	perm                 fsio.SharedPerm
	companionPID         int
	openOpts             Options
	unlinkTable          func(path string) error
	beforeRecheckAcquire func()
}

// Store is a single-stack reftable [reference.Store] and [reflog.Store] backed
// by a filesystem stack directory ([Open]) or a confined [filetree.Tree]
// ([OpenTree]).
type Store struct {
	shared          *sharedState
	stack           *reftable.StackStore
	excludeNames    func(reference.Name) bool
	partitionFilter func(reference.Name) bool
}

var (
	_ reference.Store                 = (*Store)(nil)
	_ reference.PeeledScanner         = (*Store)(nil)
	_ reflog.Store                    = (*Store)(nil)
	_ reference.PropertyReporter      = (*Store)(nil)
	_ reflog.PropertyReporter         = (*Store)(nil)
	_ reference.ValidatorReporter     = (*Store)(nil)
	_ reference.StoreIdentityReporter = (*Store)(nil)
	_ reference.ObjectIndexReader     = (*Store)(nil)
	_ reference.ValidatorBindable     = (*Store)(nil)
	_ reference.RawViewProvider       = (*Store)(nil)
	_ reftable.StackHost              = (*Store)(nil)
	_ reftable.DirectoryStackHost     = (*Store)(nil)
	_ reftable.StackOrderKeyer        = (*Store)(nil)
	_ reftable.CompactionRecheckHook  = (*Store)(nil)
	_ reftable.TablesListStatter      = (*Store)(nil)
	_ io.Closer                       = (*Store)(nil)
)

// Open opens a reftable reference store brick over stackDir (the reftable
// directory containing tables.list and .ref files) without writing, compacting,
// removing leftovers, or completing interrupted operations.
func Open(ctx context.Context, stackDir string, format object.Format, opts Options) (*Store, error) {
	if ctx == nil {
		panic("refreftable: nil context.Context in Open is misuse")
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if err := ValidateOptions(opts); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if stackDir == "" || strings.IndexByte(stackDir, 0) >= 0 {
		return nil, &reference.StorageFailureError{Path: stackDir, Op: "open", Err: os.ErrInvalid}
	}

	cleanDir := filepath.Clean(stackDir)
	fi, stErr := os.Stat(cleanDir)
	if stErr != nil {
		return nil, &reference.StorageFailureError{Path: cleanDir, Op: "stat-stack-dir", Err: stErr}
	}
	if !fi.IsDir() {
		return nil, &reference.StorageFailureError{Path: cleanDir, Op: "stat-stack-dir", Err: errors.New("reftable path is not a directory")}
	}
	if _, rdErr := os.ReadDir(cleanDir); rdErr != nil {
		return nil, &reference.StorageFailureError{Path: cleanDir, Op: "readdir-stack-dir", Err: rdErr}
	}

	canonicalStack := cleanDir
	if abs, absErr := filepath.Abs(cleanDir); absErr == nil {
		canonicalStack = abs
		if eval, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
			canonicalStack = eval
		}
	}

	opts.Validator = reference.NormalizeValidator(opts.Validator)
	savedOpts := opts

	s := &Store{
		shared: &sharedState{
			stackDir:       cleanDir,
			canonicalStack: canonicalStack,
			perm:           opts.Perm,
			companionPID:   opts.CompanionPID,
			openOpts:       savedOpts,
			unlinkTable:    os.Remove,
		},
		excludeNames: opts.ExcludeNames,
	}
	stackStore, err := reftable.OpenStackStore(ctx, s, format, toStackOptions(opts))
	if err != nil {
		return nil, err
	}
	s.stack = stackStore
	return s, nil
}

// StackDir returns the clean filesystem path of s's reftable stack directory.
func (s *Store) StackDir() string { return s.shared.stackDir }

// Close releases all cached immutable reftable file handles held by s and marks
// s closed so subsequent operations on s (and any shallow views created via
// [Store.BindValidator], [Store.WithValidator], [Store.WithExcludeNames],
// [Store.WithPartitionFilter], or [Store.RawStore]) fail with
// [*reference.StorageFailureError] wrapping [fs.ErrClosed]. Active in-flight
// read leases keep their tables open until released. Close is idempotent and
// safe to call on a nil receiver.
func (s *Store) Close() error {
	if s == nil || s.stack == nil {
		return nil
	}
	return s.stack.Close()
}

// InvalidateCache evicts and releases all cached immutable reftable file
// handles held by s without closing s, so the next operation reloads
// tables.list and reopens active tables from storage. Active in-flight read
// leases remain valid until released. Safe to call on a nil receiver.
func (s *Store) InvalidateCache() {
	if s == nil || s.stack == nil {
		return
	}
	s.stack.InvalidateCache()
}

// StackPath implements [reftable.StackHost].
func (s *Store) StackPath() string {
	if s.shared.stackDir == "" {
		return "<tree>"
	}
	return s.shared.stackDir
}

// StackOrderKey implements [reftable.StackOrderKeyer] using the canonical
// symlink-resolved stack directory path so multi-stack lock acquisition uses a
// consistent order across symlinked or relative handles.
func (s *Store) StackOrderKey() string { return s.shared.canonicalStack }

// TablesListPath implements [reftable.DirectoryStackHost].
func (s *Store) TablesListPath() string {
	if s.shared.stackDir == "" {
		return "tables.list"
	}
	return filepath.Join(s.shared.stackDir, "tables.list")
}

// TablesListLockPath implements [reftable.DirectoryStackHost].
func (s *Store) TablesListLockPath() string {
	if s.shared.stackDir == "" {
		return "tables.list.lock"
	}
	return lockfile.LockPath(s.TablesListPath())
}

// TablePath implements [reftable.DirectoryStackHost].
func (s *Store) TablePath(name string) string {
	if s.shared.stackDir == "" {
		return name
	}
	return filepath.Join(s.shared.stackDir, name)
}

// Format returns the repository hash format of s.
func (s *Store) Format() object.Format { return s.stack.Format() }

// Validator returns the active [reference.Validator] bound to s, if any.
func (s *Store) Validator() reference.Validator { return s.stack.Validator() }

// WithValidator returns a shallow view over s sharing the same underlying stack
// coordination and locks while using v for name and value admission,
// implementing [reference.ValidatorBindable].
func (s *Store) WithValidator(v reference.Validator) reference.Store {
	return s.BindValidator(v)
}

func (s *Store) openOptions() Options {
	out := s.shared.openOpts
	out.Validator = s.Validator()
	out.ExcludeNames = s.excludeNames
	return out
}

// BindValidator returns a typed shallow view over s sharing the same underlying
// stack coordination and locks while using v for name and value admission.
func (s *Store) BindValidator(v reference.Validator) *Store {
	return &Store{
		shared:          s.shared,
		stack:           s.stack.BindValidator(v),
		excludeNames:    s.excludeNames,
		partitionFilter: s.partitionFilter,
	}
}

// WithExcludeNames returns a typed shallow view over s sharing the same
// underlying stack coordination and locks while filtering enumerated and
// looked-up names with fn.
func (s *Store) WithExcludeNames(fn func(reference.Name) bool) *Store {
	return &Store{
		shared:          s.shared,
		stack:           s.stack.WithExcludeNames(partition.CombineNamePredicates(fn, s.partitionFilter)),
		excludeNames:    fn,
		partitionFilter: s.partitionFilter,
	}
}

// WithPartitionFilter returns a typed shallow view over s sharing the same
// underlying stack coordination and locks while enforcing fn as a structural
// partition exclusion filter across reads, scans, mutations, and
// [Store.RawStore] views.
func (s *Store) WithPartitionFilter(fn func(reference.Name) bool) *Store {
	return &Store{
		shared:          s.shared,
		stack:           s.stack.WithExcludeNames(partition.CombineNamePredicates(s.excludeNames, fn)),
		excludeNames:    s.excludeNames,
		partitionFilter: fn,
	}
}

// RawStore returns an unfiltered wire-only [reference.Store] view over s
// sharing the same underlying stack coordination and locks while clearing
// Validator and caller ExcludeNames and preserving any structural partition
// filter, implementing [reference.RawViewProvider].
func (s *Store) RawStore() reference.Store {
	rawStack := s.stack.RawStackStore()
	if s.partitionFilter != nil {
		rawStack = rawStack.WithExcludeNames(s.partitionFilter)
	}
	return &Store{
		shared:          s.shared,
		stack:           rawStack,
		partitionFilter: s.partitionFilter,
	}
}

// StoreIdentity returns a comparable canonical stack identity key so
// [reference.Migrate] detects self-migration across validator views, duplicate
// handles, and symlinked stack paths.
func (s *Store) StoreIdentity() reference.StoreID {
	if s.shared.tree != nil {
		return s.treeStoreIdentity()
	}
	return reference.StoreIDFrom(storeIdentityKey{stack: s.shared.canonicalStack})
}

// Properties states the behavioral guarantees of a single-stack reftable store.
func (s *Store) Properties() reference.StoreProperties {
	return s.stack.Properties()
}

// ReflogProperties states the Git reflog retention, record-size, and symref
// dual-logging guarantees of s.
func (s *Store) ReflogProperties() reflog.Properties {
	return s.stack.ReflogProperties()
}

// Lookup selects the newest table's record for name, treating a deletion record
// as absence rather than continuing to older tables.
func (s *Store) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.stack.Lookup(ctx, name)
}

// Each enumerates merged non-deleted references matching prefix in unsigned-byte
// Name order.
func (s *Store) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.stack.Each(ctx, prefix, fn)
}

// EachPeeled enumerates merged non-deleted references matching prefix in
// unsigned-byte Name order with type-2 peeled object IDs materialized on
// [reference.Ref.Value], implementing [reference.PeeledScanner].
func (s *Store) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.stack.EachPeeled(ctx, prefix, fn)
}

// RefsForObject returns all current direct references whose TargetID or
// PeeledID equals id in unsigned-byte Name order.
func (s *Store) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	return s.stack.RefsForObject(ctx, id)
}

type osHostTable struct {
	file *os.File
	size int64
}

func (t *osHostTable) ReadAt(p []byte, off int64) (int, error) { return t.file.ReadAt(p, off) }
func (t *osHostTable) Close() error                            { return t.file.Close() }
func (t *osHostTable) Size() int64                             { return t.size }

func stampFromFSIO(st fsio.FileStamp) reftable.TablesListStamp {
	if !st.Valid {
		return reftable.TablesListStamp{}
	}
	return reftable.TablesListStamp{
		Valid:    true,
		DeviceID: st.DeviceID,
		Inode:    st.Inode,
		Size:     st.Size,
		ModSec:   st.ModSec,
		ModNsec:  st.ModNsec,
	}
}

// StatTablesList implements [reftable.TablesListStatter].
func (s *Store) StatTablesList(ctx context.Context) (reftable.TablesListStamp, bool, error) {
	if err := ctx.Err(); err != nil {
		return reftable.TablesListStamp{}, false, err
	}
	if s.shared.tree != nil {
		return s.treeStatTablesList(ctx)
	}
	listPath := s.TablesListPath()
	fi, st, err := fsio.StatStamp(listPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return reftable.TablesListStamp{}, false, nil
		}
		return reftable.TablesListStamp{}, false, &reference.StorageFailureError{Path: listPath, Op: "read-tables-list", Err: err}
	}
	if !fi.Mode().IsRegular() {
		return reftable.TablesListStamp{}, true, nil
	}
	return stampFromFSIO(st), true, nil
}

// ReadTablesListStamped implements [reftable.TablesListStatter].
func (s *Store) ReadTablesListStamped(ctx context.Context) ([]byte, reftable.TablesListStamp, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, reftable.TablesListStamp{}, false, err
	}
	if s.shared.tree != nil {
		return s.treeReadTablesListStamped(ctx)
	}
	listPath := s.TablesListPath()
	_, data, st, err := fsio.ReadNonDirStamped(listPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, reftable.TablesListStamp{}, false, nil
		}
		return nil, reftable.TablesListStamp{}, false, &reference.StorageFailureError{Path: listPath, Op: "read-tables-list", Err: err}
	}
	return data, stampFromFSIO(st), true, nil
}

// ReadTablesList implements [reftable.StackHost].
func (s *Store) ReadTablesList(ctx context.Context) ([]byte, bool, error) {
	if s.shared.tree != nil {
		return s.treeReadTablesList(ctx)
	}
	listPath := s.TablesListPath()
	_, data, err := fsio.ReadNonDir(listPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, &reference.StorageFailureError{Path: listPath, Op: "read-tables-list", Err: err}
	}
	return data, true, nil
}

// OpenTableFile implements [reftable.StackHost].
func (s *Store) OpenTableFile(ctx context.Context, name string) (reftable.HostTable, error) {
	if s.shared.tree != nil {
		return s.treeOpenTableFile(ctx, name)
	}
	tPath := s.TablePath(name)
	f, err := fsio.OpenSharedRead(tPath)
	if err != nil {
		return nil, &reference.StorageFailureError{Path: tPath, Op: "open-table", Err: err}
	}
	fi, stErr := f.Stat()
	if stErr != nil {
		_ = f.Close()
		return nil, &reference.StorageFailureError{Path: tPath, Op: "stat-table", Err: stErr}
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, &reference.StorageFailureError{Path: tPath, Op: "stat-table", Err: errors.New("listed table is not a regular file")}
	}
	return &osHostTable{file: f, size: fi.Size()}, nil
}

func classifyFileMode(mode fs.FileMode) reftable.HostEntryKind {
	switch {
	case mode&fs.ModeSymlink != 0:
		return reftable.HostEntrySymlink
	case mode.IsDir():
		return reftable.HostEntryDir
	case mode.IsRegular():
		return reftable.HostEntryRegular
	default:
		return reftable.HostEntryOther
	}
}

// ListEntries implements [reftable.DirectoryStackHost].
func (s *Store) ListEntries(ctx context.Context) ([]reftable.HostDirEntry, error) {
	if s.shared.tree != nil {
		return s.treeListEntries(ctx)
	}
	entries, err := os.ReadDir(s.shared.stackDir)
	if err != nil {
		return nil, &reference.StorageFailureError{Path: s.shared.stackDir, Op: "readdir-stack-dir", Err: err}
	}
	out := make([]reftable.HostDirEntry, 0, len(entries))
	for _, de := range entries {
		mode := de.Type()
		var sz int64
		if mode == fs.ModeIrregular || mode.IsRegular() {
			fi, iErr := os.Lstat(filepath.Join(s.shared.stackDir, de.Name()))
			if iErr != nil {
				if errors.Is(iErr, os.ErrNotExist) {
					continue
				}
				return nil, &reference.StorageFailureError{Path: filepath.Join(s.shared.stackDir, de.Name()), Op: "lstat-entry", Err: iErr}
			}
			mode = fi.Mode()
			sz = fi.Size()
		}
		out = append(out, reftable.HostDirEntry{
			Name: de.Name(),
			Kind: classifyFileMode(mode),
			Size: sz,
		})
	}
	return out, nil
}

// StatEntry implements [reftable.DirectoryStackHost].
func (s *Store) StatEntry(ctx context.Context, name string) (reftable.HostDirEntry, bool, error) {
	if s.shared.tree != nil {
		return s.treeStatEntry(ctx, name)
	}
	full := s.TablePath(name)
	fi, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return reftable.HostDirEntry{}, false, nil
		}
		return reftable.HostDirEntry{}, false, &reference.StorageFailureError{Path: full, Op: "lstat-entry", Err: err}
	}
	return reftable.HostDirEntry{
		Name: name,
		Kind: classifyFileMode(fi.Mode()),
		Size: fi.Size(),
	}, true, nil
}

// HasTableLock implements [reftable.DirectoryStackHost].
func (s *Store) HasTableLock(ctx context.Context, tableName string) (bool, error) {
	if s.shared.tree != nil {
		return s.treeHasTableLock(ctx, tableName)
	}
	lockPath := lockfile.LockPath(s.TablePath(tableName))
	_, err := os.Lstat(lockPath)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, &reference.StorageFailureError{Path: lockPath, Op: "lstat-table-lock", Err: err}
}

// BeforeCompactionRecheck implements [reftable.CompactionRecheckHook].
func (s *Store) BeforeCompactionRecheck() {
	if s.shared.beforeRecheckAcquire != nil {
		s.shared.beforeRecheckAcquire()
	}
}
