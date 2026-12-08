package reftable

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// DefaultStackLockTimeout is the default wait bound for acquiring
// tables.list.lock or per-table compaction locks in [DefaultStackOptions].
const DefaultStackLockTimeout = 100 * time.Millisecond

// DefaultStackCoordinationTimeout is the default wait bound for in-process
// whole-operation serialization in [DefaultStackOptions].
const DefaultStackCoordinationTimeout = time.Second

// ValidateStackLockTimeout validates a plain lock-timeout duration, failing
// with [*InvalidOptionsError] when negative. A zero duration performs one
// non-waiting lock attempt.
func ValidateStackLockTimeout(timeout time.Duration) (time.Duration, error) {
	if timeout < 0 {
		return 0, &InvalidOptionsError{
			Option: "LockTimeout",
			Value:  timeout.String(),
			Reason: "lock timeout must be non-negative",
		}
	}
	return timeout, nil
}

// ResolveLockTimeoutOverride resolves an optional per-operation lock-timeout
// override, inheriting defaultBound when override is unset and validating
// non-negativity via [ValidateStackLockTimeout] otherwise.
func ResolveLockTimeoutOverride(override opt.Val[time.Duration], defaultBound time.Duration) (time.Duration, error) {
	if d, ok := override.Get(); ok {
		return ValidateStackLockTimeout(d)
	}
	return defaultBound, nil
}

func validateStackCoordTimeout(timeout time.Duration) (time.Duration, error) {
	if timeout < 0 {
		return 0, &InvalidOptionsError{
			Option: "CoordinationLockTimeout",
			Value:  timeout.String(),
			Reason: "coordination lock timeout must be non-negative",
		}
	}
	return timeout, nil
}

// StackOptions configures [OpenStackStore] over a [StackHost].
// The zero value uses literal zero lock timeouts (one non-waiting attempt) and
// omits optional object-index sections; use [DefaultStackOptions] for standard
// interactive defaults.
type StackOptions struct {
	Writer                  WriterOptions
	CompactionFactor        int
	CompactionPolicy        CompactionPolicy
	LockTimeout             time.Duration
	CoordinationLockTimeout time.Duration
	Validator               reference.Validator
	ExcludeNames            func(reference.Name) bool
	TrackedSymref           reference.Name
	RetargetSymref          reference.Name
	CoordinationOwner       reference.StoreID
}

// DefaultStackOptions returns standard options for [OpenStackStore], enabling
// object-index sections, geometric compaction factor 2, and default lock wait
// bounds.
func DefaultStackOptions() StackOptions {
	return StackOptions{
		Writer:                  DefaultWriterOptions(),
		CompactionFactor:        DefaultCompactionFactor,
		LockTimeout:             DefaultStackLockTimeout,
		CoordinationLockTimeout: DefaultStackCoordinationTimeout,
	}
}

// ValidateStackOptions validates opts's writer, compaction-factor, lock-timeout,
// coordination-timeout, and symbolic-reference settings without accessing storage.
func ValidateStackOptions(opts StackOptions) error {
	_, _, _, err := resolveStackOptions(opts)
	return err
}

func resolveStackOptions(opts StackOptions) (compFactor int, lockTimeout, coordTimeout time.Duration, err error) {
	if _, err = ResolveWriterOptions(opts.Writer); err != nil {
		return 0, 0, 0, err
	}
	compFactor, err = ValidateCompactionOption(opts.CompactionFactor)
	if err != nil {
		return 0, 0, 0, err
	}
	lockTimeout, err = ValidateStackLockTimeout(opts.LockTimeout)
	if err != nil {
		return 0, 0, 0, err
	}
	coordTimeout, err = validateStackCoordTimeout(opts.CoordinationLockTimeout)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, symOpt := range []reference.Name{opts.TrackedSymref, opts.RetargetSymref} {
		if !symOpt.IsZero() {
			if _, err = reference.NewName(symOpt.String()); err != nil {
				return 0, 0, 0, err
			}
		}
	}
	return compFactor, lockTimeout, coordTimeout, nil
}

var nextStackSharedOrderID atomic.Uint64

type stackShared struct {
	host             StackHost
	orderID          uint64
	format           object.Format
	writerOpts       WriterOptions
	compactionFactor int
	compactionPolicy CompactionPolicy
	lockTimeout      time.Duration
	coordTimeout     time.Duration
	trackedSymref    reference.Name
	retargetSymref   reference.Name
	coordOwner       reference.StoreID
	coordCh          chan struct{}
	cache            *stackCache
	cleanup          runtime.Cleanup
}

type boundStackReader struct {
	snap *cachedStackSnapshot
	sr   *StackReader
}

// StackStore implements a generic single-stack reftable [reference.Store] and
// [reflog.Store] engine over any [StackHost].
type StackStore struct {
	shared       *stackShared
	validator    reference.Validator
	excludeNames func(reference.Name) bool
	readerCache  atomic.Pointer[boundStackReader]
}

var (
	_ reference.Store                 = (*StackStore)(nil)
	_ reference.PeeledScanner         = (*StackStore)(nil)
	_ reflog.Store                    = (*StackStore)(nil)
	_ reference.PropertyReporter      = (*StackStore)(nil)
	_ reflog.PropertyReporter         = (*StackStore)(nil)
	_ reference.ValidatorReporter     = (*StackStore)(nil)
	_ reference.StoreIdentityReporter = (*StackStore)(nil)
	_ reference.ObjectIndexReader     = (*StackStore)(nil)
	_ reference.ValidatorBindable     = (*StackStore)(nil)
	_ reference.RawViewProvider       = (*StackStore)(nil)
	_ io.Closer                       = (*StackStore)(nil)
)

// OpenStackStore opens a reftable stack store over host without writing,
// compacting, or removing unlisted files, verifying that the current active
// stack metadata decodes with format.
func OpenStackStore(ctx context.Context, host StackHost, format object.Format, opts StackOptions) (*StackStore, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in OpenStackStore is misuse")
	}
	if host == nil {
		panic("reftable: nil StackHost in OpenStackStore is misuse")
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	compFactor, lockTimeout, coordTimeout, err := resolveStackOptions(opts)
	if err != nil {
		return nil, err
	}
	if err := checkStackContext(ctx); err != nil {
		return nil, err
	}

	cache := &stackCache{}
	sh := &stackShared{
		host:             host,
		orderID:          nextStackSharedOrderID.Add(1),
		format:           format,
		writerOpts:       opts.Writer,
		compactionFactor: compFactor,
		compactionPolicy: opts.CompactionPolicy,
		lockTimeout:      lockTimeout,
		coordTimeout:     coordTimeout,
		trackedSymref:    opts.TrackedSymref,
		retargetSymref:   opts.RetargetSymref,
		coordOwner:       opts.CoordinationOwner,
		coordCh:          make(chan struct{}, 1),
		cache:            cache,
	}
	sh.cleanup = runtime.AddCleanup(sh, closeStackCacheOnGC, cache)

	s := &StackStore{
		shared:       sh,
		validator:    reference.NormalizeValidator(opts.Validator),
		excludeNames: opts.ExcludeNames,
	}

	lease, err := s.acquireStack(ctx)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	lease.release()
	return s, nil
}

// Close releases all cached immutable table handles held by s and marks s
// closed so subsequent operations on s (and any shallow views created via
// [StackStore.BindValidator], [StackStore.WithValidator],
// [StackStore.WithExcludeNames], or [StackStore.RawStore]) fail with
// [*reference.StorageFailureError] wrapping [io/fs.ErrClosed]. Active in-flight
// read leases keep their tables open until released. Close is idempotent and
// safe to call on a nil receiver.
func (s *StackStore) Close() error {
	if s == nil || s.shared == nil {
		return nil
	}
	s.shared.cleanup.Stop()
	return s.shared.cache.close()
}

// InvalidateCache evicts and releases all cached immutable table handles held
// by s without closing s, so the next operation reloads tables.list and reopens
// active tables from host. Active in-flight read leases remain valid until
// released. Safe to call on a nil receiver.
func (s *StackStore) InvalidateCache() {
	if s == nil || s.shared == nil {
		return
	}
	_ = s.shared.cache.evictAll()
}

func (s *StackStore) checkClosed(op string) error {
	if s == nil || s.shared == nil || s.shared.cache.isClosed() {
		path := ""
		if s != nil && s.shared != nil && s.shared.host != nil {
			path = s.shared.host.StackPath()
		}
		return &reference.StorageFailureError{
			Path: path,
			Op:   op,
			Err:  fs.ErrClosed,
		}
	}
	return nil
}

func checkStackContext(ctx context.Context) error {
	if ctx == nil {
		panic("reftable: nil context.Context is misuse")
	}
	return ctx.Err()
}

// Host returns the underlying [StackHost] backing s.
func (s *StackStore) Host() StackHost { return s.shared.host }

// StackPath returns the logical or filesystem path of s's stack directory.
func (s *StackStore) StackPath() string { return s.shared.host.StackPath() }

// Format returns the repository hash format of s.
func (s *StackStore) Format() object.Format { return s.shared.format }

// Validator returns the active [reference.Validator] bound to s, if any.
func (s *StackStore) Validator() reference.Validator { return s.validator }

// WithValidator returns a shallow view over s sharing the same underlying stack
// coordination and locks while using v for name and value admission,
// implementing [reference.ValidatorBindable].
func (s *StackStore) WithValidator(v reference.Validator) reference.Store {
	return s.BindValidator(v)
}

// BindValidator returns a typed shallow view over s sharing the same underlying
// stack coordination and locks while using v for name and value admission.
func (s *StackStore) BindValidator(v reference.Validator) *StackStore {
	return &StackStore{
		shared:       s.shared,
		validator:    reference.NormalizeValidator(v),
		excludeNames: s.excludeNames,
	}
}

// WithExcludeNames returns a typed shallow view over s sharing the same
// underlying stack coordination and locks while filtering enumerated and
// looked-up names with fn.
func (s *StackStore) WithExcludeNames(fn func(reference.Name) bool) *StackStore {
	return &StackStore{
		shared:       s.shared,
		validator:    s.validator,
		excludeNames: fn,
	}
}

// RawStore returns an unfiltered wire-only [reference.Store] view over s
// sharing the same underlying stack coordination and locks while clearing both
// Validator and ExcludeNames, implementing [reference.RawViewProvider].
func (s *StackStore) RawStore() reference.Store {
	return s.RawStackStore()
}

// RawStackStore returns a typed unfiltered wire-only [*StackStore] view over s.
func (s *StackStore) RawStackStore() *StackStore {
	return &StackStore{shared: s.shared}
}

// StoreIdentity returns a comparable identity key for s's underlying stack so
// [reference.Migrate] detects self-migration across shallow views and handles.
func (s *StackStore) StoreIdentity() reference.StoreID {
	if ir, ok := s.shared.host.(reference.StoreIdentityReporter); ok {
		if id := ir.StoreIdentity(); id.IsSet() {
			return id
		}
	}
	return reference.StoreIDFrom(s.shared)
}

// Properties states the behavioral guarantees of a single-stack reftable store.
func (s *StackStore) Properties() reference.StoreProperties {
	return reference.StoreProperties{
		AtomicScope:           reference.AtomicWholeStore,
		ScanSnapshot:          true,
		CaseConflictsPossible: false,
		RefusedTransitions:    nil,
	}
}

// ReflogProperties states the Git reflog retention, record-size, and symref
// dual-logging guarantees of s.
func (s *StackStore) ReflogProperties() reflog.Properties {
	var tracked, retarget reference.Name
	if !s.shared.trackedSymref.IsZero() && !s.isExcludedRaw(s.shared.trackedSymref.String()) {
		tracked = s.shared.trackedSymref
	}
	if !s.shared.retargetSymref.IsZero() && !s.isExcludedRaw(s.shared.retargetSymref.String()) {
		retarget = s.shared.retargetSymref
	}
	return reflog.Properties{
		Retention:      reflog.RetentionSurvivesSymbolicDelete,
		MaxEntryBytes:  0,
		MaxRecordBytes: MaxHistoryRecordBytes,
		TrackedSymref:  tracked,
		RetargetSymref: retarget,
	}
}

func (s *StackStore) isExcludedRaw(raw string) bool {
	return s.excludeNames != nil && s.excludeNames(reference.RawName(raw))
}

func (s *StackStore) mutationValidator() reference.Validator {
	if s.excludeNames == nil {
		return s.validator
	}
	return reference.NewExcludeValidator(s.validator, s.excludeNames)
}

type cachedTable struct {
	name   string
	handle HostTable
	size   int64
	reader *TableReader
	refs   atomic.Int64
}

func (t *cachedTable) acquire() {
	if t.refs.Add(1) <= 1 {
		panic("reftable: acquired released cachedTable")
	}
}

func (t *cachedTable) release() error {
	if t.refs.Add(-1) == 0 && t.handle != nil {
		return t.handle.Close()
	}
	return nil
}

func releaseCachedTables(tables []*cachedTable) {
	for _, t := range tables {
		if t != nil {
			_ = t.release()
		}
	}
}

type cachedStackSnapshot struct {
	exists    bool
	stamp     TablesListStamp
	listBytes []byte
	listNames []string
	tables    []*cachedTable
	sr        *StackReader // validator == nil; callers bind s.validator on lease
	refs      atomic.Int64
}

func (sn *cachedStackSnapshot) acquire() {
	if sn.refs.Add(1) <= 1 {
		panic("reftable: acquired released cachedStackSnapshot")
	}
}

func (sn *cachedStackSnapshot) release() error {
	if sn.refs.Add(-1) != 0 {
		return nil
	}
	var errs []error
	for _, t := range sn.tables {
		if t != nil {
			if err := t.release(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

type stackCache struct {
	mu      sync.Mutex
	closed  bool
	stale   bool
	gen     uint64
	current *cachedStackSnapshot
}

func closeStackCacheOnGC(c *stackCache) {
	if c != nil {
		_ = c.close()
	}
}

func (c *stackCache) isClosed() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	return closed
}

// markStale forces the next read to reload tables.list while preserving
// current's open immutable table handles for name-keyed reuse (used after
// append-only table publication).
func (c *stackCache) markStale() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.stale = true
	c.gen++
	c.mu.Unlock()
}

// evictAll drops the cached stack snapshot and releases its references to all
// cached table handles immediately (used before unlinking retired tables in
// compaction). Active read leases retain their handles until released.
func (c *stackCache) evictAll() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	c.stale = false
	c.gen++
	old := c.current
	c.current = nil
	c.mu.Unlock()
	if old != nil {
		return old.release()
	}
	return nil
}

func (c *stackCache) close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.stale = false
	c.gen++
	old := c.current
	c.current = nil
	c.mu.Unlock()
	if old != nil {
		return old.release()
	}
	return nil
}

func (s *StackStore) readerForSnapshot(sn *cachedStackSnapshot) *StackReader {
	if s.validator == nil {
		return sn.sr
	}
	if cur := s.readerCache.Load(); cur != nil && cur.snap == sn {
		return cur.sr
	}
	sr := sn.sr.WithValidator(s.validator)
	s.readerCache.Store(&boundStackReader{snap: sn, sr: sr})
	return sr
}

type stackLease struct {
	snap     *cachedStackSnapshot
	sr       *StackReader
	released bool
}

func (l *stackLease) listNames() []string {
	if l == nil || l.snap == nil {
		return nil
	}
	return l.snap.listNames
}

func (l *stackLease) tables() []*cachedTable {
	if l == nil || l.snap == nil {
		return nil
	}
	return l.snap.tables
}

func (l *stackLease) release() {
	if l == nil || l.released {
		return
	}
	l.released = true
	snap := l.snap
	l.snap = nil
	l.sr = nil
	if snap != nil {
		_ = snap.release()
	}
}

func closeHostTables(tables []HostTable) {
	for _, ht := range tables {
		if ht != nil {
			_ = ht.Close()
		}
	}
}

func (s *StackStore) tryAcquireCachedStack(ctx context.Context) (stackLease, bool, error) {
	c := s.shared.cache
	host := s.shared.host
	statter, hasStatter := host.(TablesListStatter)
	if !hasStatter {
		if c.isClosed() {
			return stackLease{}, false, s.checkClosed("read-stack")
		}
		return stackLease{}, false, nil
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return stackLease{}, false, s.checkClosed("read-stack")
	}
	hasFresh := c.current != nil && !c.stale && (!c.current.exists || c.current.stamp.Valid)
	c.mu.Unlock()
	if !hasFresh {
		return stackLease{}, false, nil
	}

	stamp, exists, err := statter.StatTablesList(ctx)
	if err != nil {
		return stackLease{}, false, err
	}
	if exists && !stamp.Valid {
		return stackLease{}, false, nil
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return stackLease{}, false, s.checkClosed("read-stack")
	}
	if c.current != nil && !c.stale {
		matched := (!exists && !c.current.exists) ||
			(exists && c.current.exists && c.current.stamp.Valid && c.current.stamp == stamp)
		if matched {
			sn := c.current
			sn.acquire()
			c.mu.Unlock()
			return stackLease{
				snap: sn,
				sr:   s.readerForSnapshot(sn),
			}, true, nil
		}
	}
	c.mu.Unlock()
	return stackLease{}, false, nil
}

func (s *StackStore) acquireStack(ctx context.Context) (stackLease, error) {
	if err := checkStackContext(ctx); err != nil {
		return stackLease{}, err
	}
	if lease, hit, err := s.tryAcquireCachedStack(ctx); err != nil || hit {
		return lease, err
	}
	return s.loadStack(ctx, false)
}

func (s *StackStore) openLockedStack(ctx context.Context) (stackLease, error) {
	if err := checkStackContext(ctx); err != nil {
		return stackLease{}, err
	}
	return s.loadStack(ctx, true)
}

func (s *StackStore) loadStack(ctx context.Context, locked bool) (stackLease, error) {
	c := s.shared.cache
	host := s.shared.host
	statter, hasStatter := host.(TablesListStatter)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return stackLease{}, s.checkClosed("read-stack")
	}
	loadGen := c.gen
	prevSnap := c.current
	prevStale := c.stale
	if prevSnap != nil {
		prevSnap.acquire()
	}
	c.mu.Unlock()
	defer func() {
		if prevSnap != nil {
			_ = prevSnap.release()
		}
	}()

	var prevByName map[string]*cachedTable
	if prevSnap != nil && len(prevSnap.tables) > 0 {
		prevByName = make(map[string]*cachedTable, len(prevSnap.tables))
		for _, ct := range prevSnap.tables {
			prevByName[ct.name] = ct
		}
	}

	maxAttempts := 16
	if locked {
		maxAttempts = 1
	}

	for range maxAttempts {
		if err := checkStackContext(ctx); err != nil {
			return stackLease{}, err
		}

		var (
			listBytes  []byte
			stamp      TablesListStamp
			listExists bool
			err        error
		)
		if hasStatter {
			listBytes, stamp, listExists, err = statter.ReadTablesListStamped(ctx)
		} else {
			listBytes, listExists, err = host.ReadTablesList(ctx)
		}
		if err != nil {
			return stackLease{}, err
		}

		// When tables.list content matches prevSnap byte-for-byte, reuse the
		// existing open tables and validated StackReader without re-opening or
		// re-parsing any .ref table.
		if prevSnap != nil && prevSnap.exists == listExists && bytes.Equal(prevSnap.listBytes, listBytes) {
			if !prevStale && prevSnap.stamp == stamp {
				prevSnap.acquire()
				return stackLease{
					snap: prevSnap,
					sr:   s.readerForSnapshot(prevSnap),
				}, nil
			}
			tables := make([]*cachedTable, len(prevSnap.tables))
			for i, ct := range prevSnap.tables {
				ct.acquire()
				tables[i] = ct
			}
			sn := &cachedStackSnapshot{
				exists:    listExists,
				stamp:     stamp,
				listBytes: prevSnap.listBytes,
				listNames: prevSnap.listNames,
				tables:    tables,
				sr:        prevSnap.sr,
			}
			sn.refs.Store(1)
			s.installCachedSnapshot(sn, loadGen)
			return stackLease{
				snap: sn,
				sr:   s.readerForSnapshot(sn),
			}, nil
		}

		var names []string
		if listExists {
			names, err = ParseTablesList(listBytes)
			if err != nil {
				return stackLease{}, err
			}
		}
		if len(names) == 0 {
			sr, sErr := NewStackReader(s.shared.format, nil)
			if sErr != nil {
				return stackLease{}, sErr
			}
			sn := &cachedStackSnapshot{
				exists:    listExists,
				stamp:     stamp,
				listBytes: slices.Clone(listBytes),
				sr:        sr,
			}
			sn.refs.Store(1)
			s.installCachedSnapshot(sn, loadGen)
			return stackLease{
				snap: sn,
				sr:   s.readerForSnapshot(sn),
			}, nil
		}

		tables := make([]*cachedTable, 0, len(names))
		stackTables := make([]StackTable, 0, len(names))
		reloaded := false

		for _, base := range names {
			if cErr := checkStackContext(ctx); cErr != nil {
				releaseCachedTables(tables)
				return stackLease{}, cErr
			}
			if cached, ok := prevByName[base]; ok {
				cached.acquire()
				tables = append(tables, cached)
				stackTables = append(stackTables, StackTable{Name: base, Reader: cached.reader})
				continue
			}
			ht, oErr := host.OpenTableFile(ctx, base)
			if oErr != nil {
				releaseCachedTables(tables)
				if !locked && errors.Is(oErr, fs.ErrNotExist) {
					afterBytes, afterExists, rErr := host.ReadTablesList(ctx)
					if rErr != nil {
						return stackLease{}, rErr
					}
					if afterExists != listExists || !bytes.Equal(listBytes, afterBytes) {
						reloaded = true
						break
					}
				}
				return stackLease{}, oErr
			}
			sz := ht.Size()
			tr, tErr := OpenTableContext(ctx, ht, sz, s.shared.format)
			if tErr != nil {
				_ = ht.Close()
				releaseCachedTables(tables)
				return stackLease{}, tErr
			}
			ct := &cachedTable{name: base, handle: ht, size: sz, reader: tr}
			ct.refs.Store(1)
			tables = append(tables, ct)
			stackTables = append(stackTables, StackTable{Name: base, Reader: tr})
		}
		if reloaded {
			continue
		}

		sr, sErr := NewStackReader(s.shared.format, stackTables)
		if sErr != nil {
			releaseCachedTables(tables)
			return stackLease{}, sErr
		}
		sn := &cachedStackSnapshot{
			exists:    listExists,
			stamp:     stamp,
			listBytes: slices.Clone(listBytes),
			listNames: names,
			tables:    tables,
			sr:        sr,
		}
		sn.refs.Store(1)
		s.installCachedSnapshot(sn, loadGen)
		return stackLease{
			snap: sn,
			sr:   s.readerForSnapshot(sn),
		}, nil
	}
	return stackLease{}, &reference.StorageFailureError{
		Path: hostTablesListPath(host),
		Op:   "read-tables-list",
		Err:  errors.New("concurrent tables.list churn exceeded retry bound"),
	}
}

func (s *StackStore) installCachedSnapshot(sn *cachedStackSnapshot, loadGen uint64) {
	c := s.shared.cache
	var replaced *cachedStackSnapshot
	c.mu.Lock()
	if !c.closed && c.gen == loadGen {
		sn.acquire()
		replaced = c.current
		c.current = sn
		c.stale = false
		c.gen++
	}
	c.mu.Unlock()
	if replaced != nil {
		_ = replaced.release()
	}
}

// Lookup reads name's stored value from the newest covering table without
// following symbolic targets.
func (s *StackStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in Lookup is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, name, s.validator); err != nil {
		return reference.Value{}, err
	}
	if err := checkStackContext(ctx); err != nil {
		return reference.Value{}, err
	}
	if err := s.checkClosed("lookup"); err != nil {
		return reference.Value{}, err
	}
	if s.excludeNames != nil && s.excludeNames(name) {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	lease, err := s.acquireStack(ctx)
	if err != nil {
		return reference.Value{}, err
	}
	defer lease.release()
	return lease.sr.Lookup(ctx, name)
}

// Each enumerates all references matching prefix from one coherent stack
// snapshot in unsigned-byte Name order.
func (s *StackStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("reftable: nil context.Context in Each is misuse")
	}
	if fn == nil {
		panic("reftable: nil callback in Each is misuse")
	}
	if err := checkStackContext(ctx); err != nil {
		return err
	}
	lease, err := s.acquireStack(ctx)
	if err != nil {
		return err
	}
	defer lease.release()

	return lease.sr.Each(ctx, prefix, func(ref reference.Ref) error {
		if s.isExcludedRaw(ref.Name) {
			return nil
		}
		return fn(ref)
	})
}

// EachPeeled enumerates all references matching prefix from one coherent stack
// snapshot in unsigned-byte Name order while preserving peeled tag target
// object IDs stored in [RefTypePeeled] records, implementing
// [reference.PeeledScanner].
func (s *StackStore) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("reftable: nil context.Context in EachPeeled is misuse")
	}
	if fn == nil {
		panic("reftable: nil callback in EachPeeled is misuse")
	}
	if err := checkStackContext(ctx); err != nil {
		return err
	}
	lease, err := s.acquireStack(ctx)
	if err != nil {
		return err
	}
	defer lease.release()

	return lease.sr.EachPeeled(ctx, prefix, func(ref reference.Ref) error {
		if s.isExcludedRaw(ref.Name) {
			return nil
		}
		return fn(ref)
	})
}

// RefsForObject returns all current direct references whose TargetID or
// PeeledID equals id in unsigned-byte Name order.
func (s *StackStore) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in RefsForObject is misuse")
	}
	if err := object.AdmitLookup(ctx, s.shared.format, id); err != nil {
		return nil, err
	}
	lease, err := s.acquireStack(ctx)
	if err != nil {
		return nil, err
	}
	defer lease.release()

	names, err := lease.sr.RefsForObject(ctx, id)
	if err != nil {
		return nil, err
	}
	if s.excludeNames == nil || len(names) == 0 {
		return names, nil
	}
	out := make([]reference.Name, 0, len(names))
	for _, n := range names {
		if !s.excludeNames(n) {
			out = append(out, n)
		}
	}
	return out, nil
}

func (s *StackStore) isBrokenStoredForDelete(ctx context.Context, rawName string) (bool, error) {
	if s.isExcludedRaw(rawName) {
		return false, nil
	}
	noCancel := context.WithoutCancel(ctx)
	lease, err := s.acquireStack(noCancel)
	if err != nil {
		return false, err
	}
	defer lease.release()

	return lease.sr.IsBrokenStoredForDelete(noCancel, rawName)
}

func (s *StackStore) acquireCoord(ctx context.Context, override opt.Val[time.Duration]) (func(), error) {
	bound := s.shared.coordTimeout
	if d, ok := override.Get(); ok {
		bound = d
	}
	return reference.AcquireChannelLock(
		ctx,
		s.shared.coordCh,
		bound,
		"reftable-coordination",
		hostTablesListLockPath(s.shared.host),
	)
}
