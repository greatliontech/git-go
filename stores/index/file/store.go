package idxfile

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
)

const dircHeaderLen = 12

var (
	errStoreClosed   = fmt.Errorf("index file store is closed: %w", fs.ErrClosed)
	errLeaseReleased = errors.New("index file lease is no longer held")
)

type decodedSnapshot struct {
	Index     *index.Index
	Split     *dirc.SplitDelta
	Present   bool
	MTimeSec  uint32
	MTimeNsec uint32
	HasMTime  bool
}

type cachedIndexState struct {
	valid    bool
	rawBytes []byte
	info     filetree.EntryInfo
	decoded  decodedSnapshot
}

// Store implements [index.Store] as a `DIRC` and `sharedindex.<hex>` split-index
// persistence brick over [filetree.Tree].
type Store struct {
	opts     Options
	format   object.Format
	tree     filetree.Tree
	ownsTree bool

	sharedTree            filetree.Tree
	hasSeparateSharedTree bool

	mu     sync.RWMutex
	closed bool

	cacheMu sync.Mutex
	cache   cachedIndexState

	sharedMu    sync.Mutex
	sharedCache cachedSharedIndex
}

var (
	_ index.Store             = (*Store)(nil)
	_ index.WaitBounder       = (*Store)(nil)
	_ index.PathProvider      = (*Store)(nil)
	_ index.ValidatorProvider = (*Store)(nil)
)

// Open opens an OS-backed `DIRC` file index [Store] rooted at dir for format
// with opts.
func Open(ctx context.Context, dir string, format object.Format, opts Options) (*Store, error) {
	if ctx == nil {
		panic("idxfile: nil context.Context in Open is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !format.Valid() {
		return nil, &index.InvalidOptionError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid object format %v", format),
			Err:    &object.InvalidIDError{Format: format},
		}
	}
	if dir == "" {
		return nil, &index.InvalidOptionError{
			Field:  "Dir",
			Reason: "empty index directory",
		}
	}
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	osTree, err := filetree.OpenOS(dir, filetree.OSOptions{
		Perm:       opts.Perm,
		CreateRoot: opts.CreateParents,
	})
	if err != nil {
		return nil, translateTreeError(dir, "open", err)
	}
	return openWithTree(ctx, osTree, true, format, opts)
}

// OpenTree opens a `DIRC` file index [Store] over an existing confined
// [filetree.Tree] for format with opts without taking Close ownership of tree.
func OpenTree(ctx context.Context, tree filetree.Tree, format object.Format, opts Options) (*Store, error) {
	if ctx == nil {
		panic("idxfile: nil context.Context in OpenTree is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !format.Valid() {
		return nil, &index.InvalidOptionError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid object format %v", format),
			Err:    &object.InvalidIDError{Format: format},
		}
	}
	if tree == nil {
		return nil, &index.InvalidOptionError{
			Field:  "Tree",
			Reason: "nil filetree.Tree",
		}
	}
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	return openWithTree(ctx, tree, false, format, opts)
}

func openWithTree(ctx context.Context, tree filetree.Tree, ownsTree bool, format object.Format, opts Options) (*Store, error) {
	if opts.FileName == "" {
		opts.FileName = defaultIndexFileName
	}

	sharedTree := tree
	hasSeparateSharedTree := false
	if opts.SharedTree != nil && !samePhysicalTree(ctx, opts.SharedTree, tree) {
		sharedTree = opts.SharedTree
		hasSeparateSharedTree = true
	}

	opts.SharedTree = nil

	return &Store{
		opts:                  opts,
		format:                format,
		tree:                  tree,
		ownsTree:              ownsTree,
		sharedTree:            sharedTree,
		hasSeparateSharedTree: hasSeparateSharedTree,
	}, nil
}

func samePhysicalTree(ctx context.Context, a, b filetree.Tree) bool {
	if sameTreeInstance(a, b) {
		return true
	}
	rootA, okA, errA := filetree.ResolveHostRoot(ctx, a)
	rootB, okB, errB := filetree.ResolveHostRoot(ctx, b)
	return errA == nil && errB == nil && okA && okB && rootA == rootB
}

func sameTreeInstance(a, b filetree.Tree) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va := reflect.ValueOf(a)
	vb := reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	if va.Kind() == reflect.Pointer {
		return a == b
	}
	return va.Comparable() && vb.Comparable() && a == b
}

func (s *Store) fileName() string {
	if s == nil || s.opts.FileName == "" {
		return defaultIndexFileName
	}
	return s.opts.FileName
}

func (s *Store) lockFileName() string {
	return s.fileName() + ".lock"
}

// Format returns the object hash format of s, or [object.FormatUnset] when s is
// nil or uninitialized.
func (s *Store) Format() object.Format {
	if s == nil || !s.format.Valid() {
		return object.FormatUnset
	}
	return s.format
}

// StatOptions returns the store's configured [index.StatOptions].
func (s *Store) StatOptions() index.StatOptions {
	if s == nil {
		return index.DefaultStatOptions()
	}
	return s.opts.StatOptions
}

// WaitBound returns the store's configured default lock and mid-read retry wait
// bound.
func (s *Store) WaitBound() time.Duration {
	if s == nil {
		return 0
	}
	return s.opts.WaitBound
}

// IndexPath returns the configured index file name within the store's directory
// or confined tree.
func (s *Store) IndexPath() string {
	return s.fileName()
}

// Validator returns the store's configured optional [index.EntryValidator].
func (s *Store) Validator() index.EntryValidator {
	if s == nil {
		return nil
	}
	return s.opts.Validator
}

// Close closes the store and its owned [filetree.Tree] when opened via [Open].
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ownsTree := s.ownsTree
	tree := s.tree
	s.mu.Unlock()

	s.clearCache()
	s.clearSharedCache()

	if ownsTree && tree != nil {
		return tree.Close()
	}
	return nil
}

func (s *Store) readDecoded(ctx context.Context) (decodedSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return decodedSnapshot{}, err
	}
	if s == nil {
		return decodedSnapshot{}, &index.StorageFailureError{
			Path: defaultIndexFileName,
			Op:   "read",
			Err:  errStoreClosed,
		}
	}
	if err := s.opts.Validate(); err != nil {
		return decodedSnapshot{}, err
	}
	if err := s.checkClosed("read"); err != nil {
		return decodedSnapshot{}, err
	}
	return s.readDecodedWithWait(ctx, s.opts.WaitBound)
}

// ReadIndex reads a consistent, split-merged snapshot of the index file,
// preserving any `sdir` sparse-directory entries without requiring an
// [object.Reader].
func (s *Store) ReadIndex(ctx context.Context) (index.Snapshot, error) {
	if ctx == nil {
		panic("idxfile: nil context.Context in Store.ReadIndex is misuse")
	}
	dec, err := s.readDecoded(ctx)
	if err != nil {
		return index.Snapshot{}, attachCorruptFileIfEmpty(err, s.fileName())
	}
	snap, _, _, err := s.resolveDecoded(ctx, dec)
	if err != nil {
		return index.Snapshot{}, attachCorruptFileIfEmpty(err, s.fileName())
	}
	return snap, nil
}

func (s *Store) resolveDecoded(
	ctx context.Context,
	dec decodedSnapshot,
) (index.Snapshot, *index.Index, object.ID, error) {
	if !dec.Present {
		return index.Snapshot{
			Index:   dec.Index,
			Present: false,
		}, nil, object.ID{}, nil
	}
	if dec.Split == nil {
		return index.Snapshot{
			Index:     dec.Index,
			Present:   true,
			MTimeSec:  dec.MTimeSec,
			MTimeNsec: dec.MTimeNsec,
			HasMTime:  dec.HasMTime,
		}, nil, object.ID{}, nil
	}

	sharedID := dec.Split.Link.SharedID
	if !sharedID.IsSet() || sharedID.IsAbsent() {
		merged, err := dirc.MergeSplit(nil, dec.Split, s.opts.Validator)
		if err != nil {
			return index.Snapshot{}, nil, object.ID{}, attachCorruptFileIfEmpty(err, s.fileName())
		}
		return index.Snapshot{
			Index:     merged,
			Present:   true,
			MTimeSec:  dec.MTimeSec,
			MTimeNsec: dec.MTimeNsec,
			HasMTime:  dec.HasMTime,
		}, nil, object.ID{}, nil
	}

	sharedIdx, err := s.readSharedIndex(ctx, sharedID)
	if err != nil {
		return index.Snapshot{}, nil, object.ID{}, err
	}
	merged, err := dirc.MergeSplit(sharedIdx, dec.Split, s.opts.Validator)
	if err != nil {
		return index.Snapshot{}, nil, object.ID{}, attachCorruptFileIfEmpty(err, s.fileName())
	}
	return index.Snapshot{
		Index:     merged,
		Present:   true,
		MTimeSec:  dec.MTimeSec,
		MTimeNsec: dec.MTimeNsec,
		HasMTime:  dec.HasMTime,
	}, sharedIdx, sharedID, nil
}

func attachCorruptFileIfEmpty(err error, fileName string) error {
	if err == nil || fileName == "" {
		return err
	}
	var ce *index.CorruptError
	if errors.As(err, &ce) && ce != nil && ce.File == "" {
		cp := *ce
		cp.File = fileName
		return &cp
	}
	return err
}

func cloneSplitDelta(sd *dirc.SplitDelta) *dirc.SplitDelta {
	if sd == nil {
		return nil
	}
	var customCopy []index.CustomExtension
	if len(sd.CustomExtensions) > 0 {
		customCopy = make([]index.CustomExtension, len(sd.CustomExtensions))
		for i, ext := range sd.CustomExtensions {
			customCopy[i] = index.CustomExtension{
				Signature: ext.Signature,
				Payload:   bytes.Clone(ext.Payload),
			}
		}
	}
	return &dirc.SplitDelta{
		Format:           sd.Format,
		Version:          sd.Version,
		SkipHash:         sd.SkipHash,
		Checksum:         sd.Checksum,
		SparseDirs:       sd.SparseDirs,
		Link:             dirc.CloneLinkExtension(sd.Link),
		Replacements:     slices.Clone(sd.Replacements),
		Added:            slices.Clone(sd.Added),
		ResolveUndo:      slices.Clone(sd.ResolveUndo),
		CacheTree:        index.CloneCacheTree(sd.CacheTree),
		Extensions:       slices.Clone(sd.Extensions),
		CustomExtensions: customCopy,
	}
}

func cloneDecodedSnapshot(d decodedSnapshot) decodedSnapshot {
	out := d
	if d.Index != nil {
		out.Index = d.Index.Clone()
	}
	if d.Split != nil {
		out.Split = cloneSplitDelta(d.Split)
	}
	return out
}

func (s *Store) clearCache() {
	s.cacheMu.Lock()
	s.cache = cachedIndexState{}
	s.cacheMu.Unlock()
}

func (s *Store) lookupCache(rawBytes []byte, info filetree.EntryInfo) (decodedSnapshot, bool) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if !s.cache.valid {
		return decodedSnapshot{}, false
	}
	if !sameCacheEntryInfo(info, s.cache.info) || !bytes.Equal(rawBytes, s.cache.rawBytes) {
		return decodedSnapshot{}, false
	}
	return cloneDecodedSnapshot(s.cache.decoded), true
}

func (s *Store) storeCache(rawBytes []byte, info filetree.EntryInfo, dec decodedSnapshot) {
	rawCopy := slices.Clone(rawBytes)
	decCopy := cloneDecodedSnapshot(dec)
	s.cacheMu.Lock()
	s.cache = cachedIndexState{
		valid:    true,
		rawBytes: rawCopy,
		info:     info,
		decoded:  decCopy,
	}
	s.cacheMu.Unlock()
}

func sameCacheEntryInfo(a, b filetree.EntryInfo) bool {
	if a.Kind != b.Kind || a.Size != b.Size {
		return false
	}
	if a.HasIdentity != b.HasIdentity {
		return false
	}
	if a.HasIdentity && !filetree.SameFile(a, b) {
		return false
	}
	if a.HasModTime != b.HasModTime {
		return false
	}
	if a.HasModTime && !a.ModTime.Equal(b.ModTime) {
		return false
	}
	if a.HasChangeTime != b.HasChangeTime {
		return false
	}
	if a.HasChangeTime && !a.ChangeTime.Equal(b.ChangeTime) {
		return false
	}
	return true
}

func (s *Store) readDecodedWithWait(ctx context.Context, waitBound time.Duration) (decodedSnapshot, error) {
	rawBytes, info, present, err := s.readConsistentIndexBytes(ctx, waitBound)
	if err != nil {
		return decodedSnapshot{}, err
	}
	if !present {
		s.clearCache()
		emptyIdx, nErr := index.NewWithOptions(s.format, index.Options{
			Version:   s.opts.Version,
			Validator: s.opts.Validator,
		})
		if nErr != nil {
			emptyIdx = index.New(s.format)
		}
		return decodedSnapshot{
			Index:   emptyIdx,
			Present: false,
		}, nil
	}

	if cached, ok := s.lookupCache(rawBytes, info); ok {
		return cached, nil
	}

	idx, splitDelta, err := dirc.DecodeSplit(rawBytes, dirc.DecodeOptions{
		Format:            s.format,
		File:              s.fileName(),
		Validator:         s.opts.Validator,
		ExtensionDecoders: s.opts.ExtensionDecoders,
	})
	if err != nil {
		return decodedSnapshot{}, attachCorruptFileIfEmpty(err, s.fileName())
	}

	dec := decodedSnapshot{
		Index:    idx,
		Split:    splitDelta,
		Present:  true,
		HasMTime: info.HasModTime,
	}
	if info.HasModTime {
		dec.MTimeSec = uint32(info.ModTime.Unix())
		dec.MTimeNsec = uint32(info.ModTime.Nanosecond())
	}

	s.storeCache(rawBytes, info, dec)
	return cloneDecodedSnapshot(dec), nil
}

func (s *Store) readConsistentIndexBytes(ctx context.Context, waitBound time.Duration) ([]byte, filetree.EntryInfo, bool, error) {
	fileName := s.fileName()
	var deadline time.Time
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, filetree.EntryInfo{}, false, err
		}
		infoBefore, err := s.tree.Lstat(ctx, fileName)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				return nil, filetree.EntryInfo{}, false, nil
			}
			return nil, filetree.EntryInfo{}, false, translateTreeError(fileName, "lstat", err)
		}
		if infoBefore.Kind != filetree.KindRegular {
			return nil, filetree.EntryInfo{}, false, &index.StorageFailureError{
				Path: fileName,
				Op:   "lstat",
				Err:  fmt.Errorf("index entry has non-regular kind %v", infoBefore.Kind),
			}
		}

		if s.opts.onReadRetry != nil {
			s.opts.onReadRetry(attempt)
		}

		data, readErr := s.tree.ReadFile(ctx, fileName)
		if readErr != nil {
			if errors.Is(readErr, filetree.ErrNoEntry) {
				if waitErr := waitForReadRetry(ctx, fileName, waitBound, &deadline, true); waitErr != nil {
					return nil, filetree.EntryInfo{}, false, waitErr
				}
				continue
			}
			return nil, filetree.EntryInfo{}, false, translateTreeError(fileName, "read", readErr)
		}

		infoAfter, err := s.tree.Lstat(ctx, fileName)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				if waitErr := waitForReadRetry(ctx, fileName, waitBound, &deadline, true); waitErr != nil {
					return nil, filetree.EntryInfo{}, false, waitErr
				}
				continue
			}
			return nil, filetree.EntryInfo{}, false, translateTreeError(fileName, "lstat", err)
		}

		if !sameIndexFileSnapshot(infoBefore, infoAfter, len(data)) {
			if waitErr := waitForReadRetry(ctx, fileName, waitBound, &deadline, false); waitErr != nil {
				return nil, filetree.EntryInfo{}, false, waitErr
			}
			continue
		}
		return data, infoAfter, true, nil
	}
}

func sameIndexFileSnapshot(before, after filetree.EntryInfo, readLen int) bool {
	if after.Kind != filetree.KindRegular {
		return false
	}
	if before.Size != after.Size || before.Size != uint64(readLen) {
		return false
	}
	if before.HasIdentity && after.HasIdentity && !filetree.SameFile(before, after) {
		return false
	}
	if before.HasModTime && after.HasModTime && !before.ModTime.Equal(after.ModTime) {
		return false
	}
	if before.HasChangeTime && after.HasChangeTime && !before.ChangeTime.Equal(after.ChangeTime) {
		return false
	}
	return true
}

func waitForReadRetry(
	ctx context.Context,
	fileName string,
	waitBound time.Duration,
	deadline *time.Time,
	sleepOnFirst bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if waitBound <= 0 {
		return &index.LockHeldError{Path: fileName}
	}
	now := time.Now()
	var sleepDur time.Duration
	if deadline.IsZero() {
		// Anchor the retry wait bound when mid-read displacement is first
		// observed so slow initial file I/O does not consume the retry budget
		// before a single retry can run.
		*deadline = now.Add(waitBound)
		if !sleepOnFirst {
			return nil
		}
		sleepDur = min(2*time.Millisecond, waitBound)
	} else {
		if !now.Before(*deadline) {
			return &index.LockHeldError{Path: fileName}
		}
		sleepDur = min(2*time.Millisecond, deadline.Sub(now))
	}
	timer := time.NewTimer(sleepDur)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// LockIndex acquires `<FileName>.lock` within waitBound, loads, validates, and
// split-merges the current index snapshot under exclusion, and returns an
// [index.Lease].
func (s *Store) LockIndex(ctx context.Context, waitBound time.Duration) (index.Lease, error) {
	if ctx == nil {
		panic("idxfile: nil context.Context in Store.LockIndex is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &index.InvalidOptionError{
			Field:  "WaitBound",
			Reason: fmt.Sprintf("negative wait bound %v", waitBound),
		}
	}
	if s == nil {
		return nil, &index.StorageFailureError{
			Path: defaultIndexFileName,
			Op:   "lock",
			Err:  errStoreClosed,
		}
	}
	if err := s.opts.Validate(); err != nil {
		return nil, err
	}
	if err := s.checkClosed("lock"); err != nil {
		return nil, err
	}

	rawLock, err := s.acquireIndexLock(ctx, waitBound)
	if err != nil {
		return nil, err
	}

	if s.opts.afterLockAcquire != nil {
		s.opts.afterLockAcquire()
	}

	dec, err := s.readDecodedWithWait(ctx, waitBound)
	if err != nil {
		opErr := attachCorruptFileIfEmpty(err, s.fileName())
		return nil, index.CombineRollbackError(opErr, rawLock.rollback(), s.lockFileName())
	}

	snap, baseShared, baseSharedID, err := s.resolveDecoded(ctx, dec)
	if err != nil {
		opErr := attachCorruptFileIfEmpty(err, s.fileName())
		return nil, index.CombineRollbackError(opErr, rawLock.rollback(), s.lockFileName())
	}

	return &fileLease{
		store:        s,
		rawLock:      rawLock,
		snap:         snap,
		baseShared:   baseShared,
		baseSharedID: baseSharedID,
		held:         true,
	}, nil
}

// ReplaceIndex atomically replaces `<FileName>` under `<FileName>.lock` if the
// current split-merged decoded state agrees by value and presence with base.
func (s *Store) ReplaceIndex(ctx context.Context, base index.Snapshot, next *index.Index) (snap index.Snapshot, retErr error) {
	if ctx == nil {
		panic("idxfile: nil context.Context in Store.ReplaceIndex is misuse")
	}
	if err := ctx.Err(); err != nil {
		return index.Snapshot{}, err
	}
	if s == nil {
		return index.Snapshot{}, &index.StorageFailureError{
			Path: defaultIndexFileName,
			Op:   "replace",
			Err:  errStoreClosed,
		}
	}
	if err := s.opts.Validate(); err != nil {
		return index.Snapshot{}, err
	}
	if err := s.validateCandidate(next); err != nil {
		return index.Snapshot{}, err
	}
	if err := s.checkClosed("replace"); err != nil {
		return index.Snapshot{}, err
	}

	lease, err := s.LockIndex(ctx, s.opts.WaitBound)
	if err != nil {
		return index.Snapshot{}, err
	}
	defer func() {
		if rbErr := lease.Rollback(); rbErr != nil {
			retErr = index.CombineRollbackError(retErr, rbErr, s.lockFileName())
			if retErr != nil {
				snap = index.Snapshot{}
			}
		}
	}()

	if !index.SnapshotEqualValue(lease.Snapshot(), base) {
		return index.Snapshot{}, &index.ReplacedError{
			Path:   s.fileName(),
			Reason: "persisted index value or presence changed since snapshot was taken",
		}
	}
	return lease.Commit(ctx, next)
}

func (s *Store) checkClosed(op string) error {
	if s == nil {
		return &index.StorageFailureError{
			Path: defaultIndexFileName,
			Op:   op,
			Err:  errStoreClosed,
		}
	}
	s.mu.RLock()
	closed := s.closed || s.tree == nil || s.sharedTree == nil
	s.mu.RUnlock()
	if closed {
		return &index.StorageFailureError{
			Path: s.fileName(),
			Op:   op,
			Err:  errStoreClosed,
		}
	}
	return nil
}

func (s *Store) validateCandidate(next *index.Index) error {
	if next == nil {
		return &index.InvalidEntryError{Reason: "nil replacement index"}
	}
	if next.Format() != s.Format() {
		return &index.InvalidEntryError{
			Reason: fmt.Sprintf("replacement index format %v does not match store format %v", next.Format(), s.Format()),
		}
	}
	allowSparseDirs := next.HasSparseDirs()
	for _, e := range next.Entries() {
		if err := index.ValidateEntry(e, s.Format(), allowSparseDirs, s.opts.Validator); err != nil {
			return err
		}
	}
	for _, r := range next.ResolveUndo() {
		if err := index.ValidateResolveUndoEntry(r, s.Format(), s.opts.Validator); err != nil {
			return err
		}
	}
	return nil
}

type activeIndexLock struct {
	fl       filetree.FileLock
	released bool
	fileName string
	lockName string
}

func (l *activeIndexLock) rollback() error {
	if l == nil || l.released {
		return nil
	}
	l.released = true
	if l.fl != nil {
		if err := l.fl.Rollback(); err != nil {
			return translateTreeError(l.lockName, "rollback", err)
		}
	}
	return nil
}

func (s *Store) acquireIndexLock(ctx context.Context, waitBound time.Duration) (*activeIndexLock, error) {
	fileName := s.fileName()
	lockName := s.lockFileName()
	fl, err := s.tree.LockFile(ctx, fileName, filetree.LockOptions{
		WriteOptions: filetree.WriteOptions{
			CreateParents: s.opts.CreateParents,
		},
		WaitBound:    waitBound,
		CompanionPID: s.opts.CompanionPID,
	})
	if err != nil {
		return nil, translateTreeError(lockName, "acquire-lock", err)
	}
	return &activeIndexLock{fl: fl, fileName: fileName, lockName: lockName}, nil
}

type fileLease struct {
	mu           sync.Mutex
	store        *Store
	rawLock      *activeIndexLock
	snap         index.Snapshot
	baseShared   *index.Index
	baseSharedID object.ID
	held         bool
}

func (l *fileLease) Snapshot() index.Snapshot {
	if l == nil {
		return index.Snapshot{}
	}
	cp := l.snap
	if cp.Index != nil {
		cp.Index = cp.Index.Clone()
	}
	return cp
}

func (l *fileLease) Rollback() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return nil
	}
	l.held = false
	return l.rawLock.rollback()
}

func (l *fileLease) Commit(ctx context.Context, next *index.Index) (index.Snapshot, error) {
	if ctx == nil {
		panic("idxfile: nil context.Context in Lease.Commit is misuse")
	}
	if l == nil {
		return index.Snapshot{}, &index.StorageFailureError{
			Op:  "commit",
			Err: errLeaseReleased,
		}
	}
	if err := ctx.Err(); err != nil {
		return index.Snapshot{}, err
	}
	if err := l.store.opts.Validate(); err != nil {
		return index.Snapshot{}, err
	}
	if err := l.store.validateCandidate(next); err != nil {
		return index.Snapshot{}, err
	}
	if err := l.store.checkClosed("commit"); err != nil {
		return index.Snapshot{}, index.CombineRollbackError(err, l.Rollback(), l.store.lockFileName())
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return index.Snapshot{}, &index.StorageFailureError{
			Path: l.store.lockFileName(),
			Op:   "commit",
			Err:  errLeaseReleased,
		}
	}

	localBytes, splitDelta, knownStandalone, err := l.store.encodeCommitPayload(ctx, next, l.baseShared, l.baseSharedID)
	if err != nil {
		l.held = false
		return index.Snapshot{}, index.CombineRollbackError(err, l.rawLock.rollback(), l.store.lockFileName())
	}

	snap, err := l.store.commitBytesUnderLock(ctx, l.rawLock, localBytes, next, splitDelta, knownStandalone)
	l.held = false
	if err != nil {
		return index.Snapshot{}, index.CombineRollbackError(err, l.rawLock.rollback(), l.store.lockFileName())
	}
	return snap, nil
}

func (s *Store) commitBytesUnderLock(
	ctx context.Context,
	rawLock *activeIndexLock,
	indexBytes []byte,
	committed *index.Index,
	split *dirc.SplitDelta,
	knownStandalone bool,
) (index.Snapshot, error) {
	if err := s.checkClosed("commit"); err != nil {
		return index.Snapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return index.Snapshot{}, err
	}

	fileName := s.fileName()
	lockName := s.lockFileName()

	if _, err := rawLock.fl.Write(indexBytes); err != nil {
		rawLock.released = true
		return index.Snapshot{}, translateTreeError(lockName, "write-lock", errors.Join(err, rawLock.fl.Rollback()))
	}
	if s.opts.beforeCommit != nil {
		s.opts.beforeCommit()
	}
	if err := ctx.Err(); err != nil {
		return index.Snapshot{}, err
	}
	rawLock.released = true
	if err := rawLock.fl.Commit(); err != nil {
		s.clearCache()
		return index.Snapshot{}, translateTreeError(fileName, "commit", err)
	}
	if s.opts.syncDir != nil {
		if err := s.opts.syncDir(""); err != nil {
			s.clearCache()
			return index.Snapshot{}, &index.OutcomeUnknownError{
				Path:            fileName,
				Op:              "fsync-dir",
				RenameCompleted: true,
				Err:             err,
			}
		}
	}

	// Build the returned Snapshot from the committed state without failing if ctx
	// was cancelled after visibility.
	bgCtx := context.Background()
	infoAfter, lstatErr := s.tree.Lstat(bgCtx, fileName)

	committedIdx := committed.Clone()
	if s.opts.Validator != nil && committedIdx.Validator() == nil {
		committedIdx.SetValidator(s.opts.Validator)
	}
	var encVer uint32
	if len(indexBytes) >= 8 {
		encVer = binary.BigEndian.Uint32(indexBytes[4:8])
		if encVer >= 2 && encVer <= 4 {
			_ = committedIdx.SetVersion(encVer)
		}
	}
	if !s.opts.WriteCacheTree {
		committedIdx.SetCacheTree(nil)
	} else {
		committedIdx.PruneCacheTree()
	}
	for _, ext := range committedIdx.Extensions() {
		sig := dirc.ExtensionSignatureFromBytes(ext.Signature)
		if _, hasDec := s.opts.ExtensionDecoders[sig]; !hasDec && sig.IsOptional() {
			committedIdx.DeleteExtension(ext.Signature)
		}
	}

	rawLen := s.format.RawSize()
	var sumID object.ID
	skipHash := s.opts.SkipHash
	if len(indexBytes) >= dircHeaderLen+rawLen {
		trailer := indexBytes[len(indexBytes)-rawLen:]
		if isAllZero(trailer) {
			skipHash = true
		} else if parsedID, err := object.IDFromRawBytes(s.format, trailer); err == nil {
			sumID = parsedID
			skipHash = false
		}
	}
	committedIdx.SetChecksum(sumID)
	committedIdx.SetSkipHash(skipHash)

	outSnap := index.Snapshot{
		Index:   committedIdx,
		Present: true,
	}
	if lstatErr == nil && infoAfter.HasModTime {
		outSnap.HasMTime = true
		outSnap.MTimeSec = uint32(infoAfter.ModTime.Unix())
		outSnap.MTimeNsec = uint32(infoAfter.ModTime.Nanosecond())
	}

	if lstatErr != nil || infoAfter.Kind != filetree.KindRegular || infoAfter.Size != uint64(len(indexBytes)) {
		s.clearCache()
		return outSnap, nil
	}

	cachedDec := decodedSnapshot{
		Present:   true,
		MTimeSec:  outSnap.MTimeSec,
		MTimeNsec: outSnap.MTimeNsec,
		HasMTime:  outSnap.HasMTime,
	}
	hasCustomExts := len(committed.Extensions()) > 0
	switch {
	case split != nil && !hasCustomExts:
		sd := cloneSplitDelta(split)
		if encVer >= 2 && encVer <= 4 {
			sd.Version = encVer
		}
		sd.SkipHash = skipHash
		sd.Checksum = sumID
		if !s.opts.WriteCacheTree {
			sd.CacheTree = nil
		} else {
			sd.CacheTree = index.PruneInvalidCacheTree(sd.CacheTree)
		}
		cachedDec.Split = sd
		s.storeCache(indexBytes, infoAfter, cachedDec)
	case (knownStandalone || !bytes.Contains(indexBytes, []byte("link"))) && !hasCustomExts:
		cachedDec.Index = committedIdx.Clone()
		s.storeCache(indexBytes, infoAfter, cachedDec)
	default:
		decIdx, decSplit, dErr := dirc.DecodeSplit(indexBytes, dirc.DecodeOptions{
			Format:            s.format,
			File:              fileName,
			Validator:         s.opts.Validator,
			ExtensionDecoders: s.opts.ExtensionDecoders,
		})
		if dErr == nil {
			if decIdx != nil && s.opts.Validator != nil && decIdx.Validator() == nil {
				decIdx.SetValidator(s.opts.Validator)
			}
			cachedDec.Index = decIdx
			cachedDec.Split = decSplit
			s.storeCache(indexBytes, infoAfter, cachedDec)
		} else {
			s.clearCache()
		}
	}

	return outSnap, nil
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func translateTreeError(path, op string, err error) error {
	c := filetree.Classify(err)
	switch c.Kind {
	case filetree.KindNone:
		return nil
	case filetree.KindCanceled:
		return c.Cause
	case filetree.KindLockHeld:
		return &index.LockHeldError{
			Path: cmp.Or(c.Path, path),
			Err:  c.Cause,
		}
	case filetree.KindOutcomeUnknown:
		return &index.OutcomeUnknownError{
			Path:            path,
			Op:              op,
			RenameCompleted: c.RenameCompleted,
			Err:             c.CombinedCause(),
		}
	case filetree.KindOutsideRoot:
		return &index.StorageFailureError{
			Path: path,
			Op:   op,
			Err:  err,
		}
	default:
		return &index.StorageFailureError{
			Path: path,
			Op:   op,
			Err:  c.CombinedCause(),
		}
	}
}
