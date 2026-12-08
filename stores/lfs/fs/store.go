// Package lfsfs provides confined directory-backed [lfs.PayloadStore],
// [lfs.RangePayloadReader], [lfs.IncompleteDownloadStore],
// [lfs.PayloadFileBorrower], [lfs.PayloadFileLinker],
// [lfs.RepositoryAvailabilityLookup], [lfs.TusUploadStore], and
// [lfs.LockStore] realizations over [filetree.Tree] and [lockfile].
package lfsfs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
)

const (
	// DefaultLockTimeout is the default cross-process lockfile wait bound.
	DefaultLockTimeout = 2 * time.Second

	metaStateRelPath = "meta/state.json"
)

// ObjectRelPath returns the canonical confined relative path
// `objects/<oid[0:2]>/<oid[2:4]>/<oid>` for `oid`.
func ObjectRelPath(oid lfs.OID) (string, error) {
	if !oid.IsSet() {
		return "", &lfs.InvalidOptionsError{Op: "layout", Option: "OID", Reason: "unset OID"}
	}
	h := oid.Hex()
	return "objects/" + h[0:2] + "/" + h[2:4] + "/" + h, nil
}

// IncompleteRelPath returns the canonical confined relative path
// `incomplete/<oid>.part` for `oid`.
func IncompleteRelPath(oid lfs.OID) (string, error) {
	if !oid.IsSet() {
		return "", &lfs.InvalidOptionsError{Op: "layout", Option: "OID", Reason: "unset OID"}
	}
	return "incomplete/" + oid.Hex() + ".part", nil
}

// Options configures [OpenTree] and [Open] using plain scalar fields paired
// with [DefaultOptions]. When `!OwningRepository.IsZero`, the store operates in
// immutable single-repository server mode owned by `OwningRepository`.
type Options struct {
	OwningRepository lfs.RepositoryID
	LockTimeout      time.Duration
	UnboundedWait    bool
	CreateRoot       bool
	SharedPerm       fsio.SharedPerm
}

// DefaultOptions returns standard [Options] with a 2s lock timeout and
// `CreateRoot: true`.
func DefaultOptions() Options {
	return Options{
		LockTimeout: DefaultLockTimeout,
		CreateRoot:  true,
	}
}

func validateOptions(opts Options) error {
	if !opts.UnboundedWait && opts.LockTimeout < 0 {
		return &lfs.InvalidOptionsError{
			Op:     "open-fs-store",
			Option: "LockTimeout",
			Reason: "LockTimeout must be non-negative unless UnboundedWait is true",
		}
	}
	return nil
}

func effectiveWait(lockTimeout time.Duration, unbounded bool) time.Duration {
	if unbounded {
		return time.Duration(math.MaxInt64)
	}
	if lockTimeout <= 0 {
		return 0
	}
	return lockTimeout
}

type persistedOIDAssoc struct {
	Repo      string   `json:"repo"`
	Size      int64    `json:"size"`
	Uploaders []string `json:"uploaders,omitempty"`
	UpdatedAt string   `json:"updated_at"`
}

type persistedOIDMeta struct {
	OID          string              `json:"oid"`
	Associations []persistedOIDAssoc `json:"associations,omitempty"`
}

type persistedRoot struct {
	ID        string `json:"id"`
	Repo      string `json:"repo,omitempty"`
	OID       string `json:"oid"`
	Size      int64  `json:"size"`
	CreatedAt string `json:"created_at"`
}

type persistedMetaState struct {
	NextSeq      uint64          `json:"next_seq"`
	PendingRoots []persistedRoot `json:"pending_roots,omitempty"`
}

type collectionHeldKey struct {
	store *Store
}

type collectionLockHolder struct {
	mu          sync.Mutex
	cond        *sync.Cond
	activeSpans int
	reentrantMu sync.Mutex
}

func newCollectionLockHolder() *collectionLockHolder {
	h := &collectionLockHolder{activeSpans: 1}
	h.cond = sync.NewCond(&h.mu)
	return h
}

func (h *collectionLockHolder) enterSpan() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	if h.activeSpans <= 0 {
		h.mu.Unlock()
		return false
	}
	h.activeSpans++
	h.mu.Unlock()
	return true
}

func (h *collectionLockHolder) exitSpan() {
	h.mu.Lock()
	h.activeSpans--
	if h.activeSpans <= 0 {
		h.cond.Broadcast()
	}
	h.mu.Unlock()
}

func (h *collectionLockHolder) exitOuterAndWait() {
	h.mu.Lock()
	h.activeSpans--
	for h.activeSpans > 0 {
		h.cond.Wait()
	}
	h.mu.Unlock()
}

// Store is a confined directory-backed [lfs.PayloadStore],
// [lfs.IncompleteDownloadStore], [lfs.RepositoryAvailabilityLookup], and (when
// backed by an OS directory via [Open] or [OpenTree] over [*filetree.OSTree])
// [lfs.PayloadFileBorrower] and [lfs.PayloadFileLinker] over [filetree.Tree].
type Store struct {
	tree     filetree.Tree
	ownsTree bool
	opts     Options

	mu              sync.Mutex
	closed          bool
	stageSeq        atomic.Uint64
	leaseSeq        uint64
	leases          map[lfs.RetentionLeaseID]lfs.RetentionLease
	incompleteInUse map[lfs.OID]bool
}

var (
	_ lfs.PayloadStore                 = (*Store)(nil)
	_ lfs.RangePayloadReader           = (*Store)(nil)
	_ lfs.IncompleteDownloadStore      = (*Store)(nil)
	_ lfs.PayloadFileBorrower          = (*Store)(nil)
	_ lfs.PayloadFileLinker            = (*Store)(nil)
	_ lfs.RepositoryAvailabilityLookup = (*Store)(nil)
)

// OpenTree constructs a confined [*Store] over `tree` without taking ownership
// of `tree.Close()`. When `tree` is an [*filetree.OSTree], host-path payload
// borrowing ([Store.BorrowPayloadFile]) is enabled identically to [Open].
func OpenTree(ctx context.Context, tree filetree.Tree, opts Options) (*Store, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in OpenTree is misuse")
	}
	if tree == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "open-fs-store",
			Option: "Tree",
			Reason: "nil filetree.Tree",
		}
	}
	if err := validateOptions(opts); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &Store{
		tree:            tree,
		opts:            opts,
		leases:          make(map[lfs.RetentionLeaseID]lfs.RetentionLease),
		incompleteInUse: make(map[lfs.OID]bool),
	}, nil
}

// Open opens a confined OS directory [*Store] rooted at `rootDir` via
// [filetree.OpenOS].
func Open(ctx context.Context, rootDir string, opts Options) (*Store, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Open is misuse")
	}
	if err := validateOptions(opts); err != nil {
		return nil, err
	}
	if rootDir == "" || strings.ContainsRune(rootDir, '\x00') {
		return nil, &lfs.InvalidOptionsError{
			Op:     "open-fs-store",
			Option: "RootDir",
			Reason: "LFS storage root directory path is empty or contains NUL",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "open-fs-store",
			Option: "RootDir",
			Reason: "cannot resolve LFS storage root path",
			Cause:  err,
		}
	}
	tr, err := filetree.OpenOS(absRoot, filetree.OSOptions{
		CreateRoot: opts.CreateRoot,
		Perm:       opts.SharedPerm,
	})
	if err != nil {
		return nil, translateStorageError("open-fs-store", lfs.PayloadPair{}, err)
	}
	st, err := OpenTree(ctx, tr, opts)
	if err != nil {
		_ = tr.Close()
		return nil, err
	}
	st.ownsTree = true
	return st, nil
}

// Close closes the underlying [filetree.Tree] if owned by s.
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
	owns := s.ownsTree
	tr := s.tree
	s.mu.Unlock()
	if owns && tr != nil {
		return tr.Close()
	}
	return nil
}

// OwningRepository reports the store's immutable owning repository when
// single-repository server mode (`!OwningRepository.IsZero`) is active.
func (s *Store) OwningRepository() (lfs.RepositoryID, bool) {
	if s == nil || s.opts.OwningRepository.IsZero() {
		return "", false
	}
	return s.opts.OwningRepository, true
}

func (s *Store) checkReady(op string) error {
	if s == nil || s.tree == nil {
		return &lfs.InvalidOptionsError{Op: op, Option: "Store", Reason: "nil lfsfs.Store"}
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return &filetree.StorageFailureError{Op: op, Err: os.ErrClosed}
	}
	return nil
}

func translateStorageError(op string, pair lfs.PayloadPair, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, filetree.ErrOutcomeUnknown) || errors.Is(err, lockfile.ErrOutcomeUnknown) {
		return &lfs.OutcomeUnknownError{
			Op:     op,
			Pair:   pair,
			Reason: err.Error(),
			Cause:  err,
		}
	}
	return err
}

// acquireConfinedTreeLock acquires an exclusive `.lock` entry strictly inside
// `tree` via [filetree.Tree.LockFile] and returns an idempotent release
// callback, wrapping [filetree.ErrLockHeld] with [*lockfile.LockHeldError] when
// `waitBound` expires.
func acquireConfinedTreeLock(
	ctx context.Context,
	tree filetree.Tree,
	relLockPath string,
	waitBound time.Duration,
) (func() error, error) {
	targetRel := strings.TrimSuffix(relLockPath, ".lock")
	fl, err := tree.LockFile(ctx, targetRel, filetree.LockOptions{
		WriteOptions: filetree.WriteOptions{
			CreateParents: true,
			OwnerOnly:     true,
		},
		WaitBound: waitBound,
	})
	if err != nil {
		if errors.Is(err, filetree.ErrLockHeld) {
			return nil, errors.Join(&lockfile.LockHeldError{Path: relLockPath}, err)
		}
		return nil, err
	}
	return fl.Rollback, nil
}

func (s *Store) withMetaLock(ctx context.Context, op string, fn func() error) error {
	if h, ok := ctx.Value(collectionHeldKey{store: s}).(*collectionLockHolder); ok && h.enterSpan() {
		defer h.exitSpan()
		h.reentrantMu.Lock()
		defer h.reentrantMu.Unlock()
		return fn()
	}

	relLock, err := acquireConfinedTreeLock(
		ctx,
		s.tree,
		"meta/state.lock",
		effectiveWait(s.opts.LockTimeout, s.opts.UnboundedWait),
	)
	if err != nil {
		return translateStorageError(op, lfs.PayloadPair{}, err)
	}
	defer func() { _ = relLock() }()
	return fn()
}

func objectMetaRelPath(oid lfs.OID) string {
	h := oid.Hex()
	return "meta/objects/" + h[0:2] + "/" + h[2:4] + "/" + h + ".json"
}

func objectMetaLockPath(oid lfs.OID) string {
	h := oid.Hex()
	return "meta/objects/" + h[0:2] + "/" + h[2:4] + "/" + h + ".lock"
}

func (s *Store) withObjectLock(ctx context.Context, op string, pair lfs.PayloadPair, fn func() error) error {
	relLock, err := acquireConfinedTreeLock(
		ctx,
		s.tree,
		objectMetaLockPath(pair.OID),
		effectiveWait(s.opts.LockTimeout, s.opts.UnboundedWait),
	)
	if err != nil {
		return translateStorageError(op, pair, err)
	}
	defer func() { _ = relLock() }()
	return fn()
}

func (s *Store) loadOIDMetaUnlocked(ctx context.Context, oid lfs.OID) (persistedOIDMeta, error) {
	rel := objectMetaRelPath(oid)
	raw, err := s.tree.ReadFile(ctx, rel)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return persistedOIDMeta{OID: oid.Hex()}, nil
		}
		return persistedOIDMeta{}, translateStorageError("read-meta", lfs.PayloadPair{OID: oid}, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return persistedOIDMeta{OID: oid.Hex()}, nil
	}
	var st persistedOIDMeta
	if err := json.Unmarshal(raw, &st); err != nil {
		return persistedOIDMeta{}, &lfs.PayloadCorruptError{
			Op:       "read-meta",
			Expected: lfs.PayloadPair{OID: oid},
			Reason:   "corrupt LFS object availability metadata file",
			Cause:    err,
		}
	}
	if st.OID != "" && st.OID != oid.Hex() {
		return persistedOIDMeta{}, &lfs.PayloadCorruptError{
			Op:       "read-meta",
			Expected: lfs.PayloadPair{OID: oid},
			Reason:   "mismatched OID in LFS object availability metadata file",
		}
	}
	for _, a := range st.Associations {
		if a.Repo == "" {
			return persistedOIDMeta{}, &lfs.PayloadCorruptError{
				Op:       "read-meta",
				Expected: lfs.PayloadPair{OID: oid},
				Reason:   "empty repository identity in LFS object availability metadata file",
			}
		}
		if vErr := (lfs.PayloadPair{OID: oid, Size: a.Size}).ValidateForStorage("read-meta"); vErr != nil {
			return persistedOIDMeta{}, &lfs.PayloadCorruptError{
				Op:       "read-meta",
				Expected: lfs.PayloadPair{OID: oid},
				Reason:   "corrupt association size in LFS object availability metadata file",
				Cause:    vErr,
			}
		}
		if _, tErr := time.Parse(time.RFC3339Nano, a.UpdatedAt); tErr != nil {
			return persistedOIDMeta{}, &lfs.PayloadCorruptError{
				Op:       "read-meta",
				Expected: lfs.PayloadPair{OID: oid},
				Reason:   "corrupt association timestamp in LFS object availability metadata file",
				Cause:    tErr,
			}
		}
	}
	st.OID = oid.Hex()
	return st, nil
}

func (s *Store) saveOIDMetaUnlocked(ctx context.Context, oid lfs.OID, st persistedOIDMeta) error {
	rel := objectMetaRelPath(oid)
	if len(st.Associations) == 0 {
		if rmErr := s.tree.Remove(ctx, rel); rmErr != nil && !errors.Is(rmErr, filetree.ErrNoEntry) && !errors.Is(rmErr, os.ErrNotExist) {
			return translateStorageError("write-meta", lfs.PayloadPair{OID: oid}, rmErr)
		}
		return nil
	}
	st.OID = oid.Hex()
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := s.tree.PublishFile(ctx, rel, raw, filetree.WriteOptions{
		CreateParents: true,
	}); err != nil {
		return translateStorageError("write-meta", lfs.PayloadPair{OID: oid}, err)
	}
	return nil
}

func (s *Store) loadMetaUnlocked(ctx context.Context) (persistedMetaState, error) {
	raw, err := s.tree.ReadFile(ctx, metaStateRelPath)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return persistedMetaState{}, nil
		}
		return persistedMetaState{}, translateStorageError("read-meta", lfs.PayloadPair{}, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return persistedMetaState{}, nil
	}
	var st persistedMetaState
	if err := json.Unmarshal(raw, &st); err != nil {
		return persistedMetaState{}, &lfs.PayloadCorruptError{
			Op:     "read-meta",
			Reason: "corrupt LFS store metadata file",
			Cause:  err,
		}
	}
	for _, r := range st.PendingRoots {
		if r.ID == "" {
			return persistedMetaState{}, &lfs.PayloadCorruptError{
				Op:     "read-meta",
				Reason: "empty pending-root ID in LFS metadata file",
			}
		}
		oid, oErr := lfs.ParseOID(r.OID)
		if oErr != nil {
			return persistedMetaState{}, &lfs.PayloadCorruptError{
				Op:     "read-meta",
				Reason: "corrupt pending-root OID in LFS metadata file",
				Cause:  oErr,
			}
		}
		if vErr := (lfs.PayloadPair{OID: oid, Size: r.Size}).ValidateForStorage("read-meta"); vErr != nil {
			return persistedMetaState{}, &lfs.PayloadCorruptError{
				Op:     "read-meta",
				Reason: "corrupt pending-root size in LFS metadata file",
				Cause:  vErr,
			}
		}
		if _, tErr := time.Parse(time.RFC3339Nano, r.CreatedAt); tErr != nil {
			return persistedMetaState{}, &lfs.PayloadCorruptError{
				Op:     "read-meta",
				Reason: "corrupt pending-root timestamp in LFS metadata file",
				Cause:  tErr,
			}
		}
	}
	return st, nil
}

func (s *Store) saveMetaUnlocked(ctx context.Context, st persistedMetaState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := s.tree.PublishFile(ctx, metaStateRelPath, raw, filetree.WriteOptions{
		CreateParents: true,
	}); err != nil {
		return translateStorageError("write-meta", lfs.PayloadPair{}, err)
	}
	return nil
}

// HasPayload reports whether `objects/<aa>/<bb>/<oid>` exists with exact byte
// size `pair.Size`.
func (s *Store) HasPayload(ctx context.Context, pair lfs.PayloadPair) (bool, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.HasPayload is misuse")
	}
	if err := s.checkReady("has"); err != nil {
		return false, err
	}
	if err := pair.ValidateForStorage("has"); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if pair.Size == 0 {
		return true, nil
	}

	relPath, err := ObjectRelPath(pair.OID)
	if err != nil {
		return false, err
	}
	info, err := s.tree.Lstat(ctx, relPath)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, translateStorageError("has", pair, err)
	}
	if info.Kind != filetree.KindRegular {
		return false, &lfs.PayloadCorruptError{
			Op:       "has",
			Expected: pair,
			Reason:   "LFS object entry is not a regular file",
		}
	}
	if int64(info.Size) != pair.Size {
		return false, &lfs.PayloadCorruptError{
			Op:            "has",
			Expected:      pair,
			ActualSize:    int64(info.Size),
			HasActualSize: true,
			Reason:        "on-disk LFS payload size differs from requested size",
		}
	}
	return true, nil
}

// OpenPayload opens a verified stream for `pair` from
// `objects/<oid[0:2]>/<oid[2:4]>/<oid>`.
func (s *Store) OpenPayload(ctx context.Context, pair lfs.PayloadPair, bounds lfs.IOBounds) (io.ReadCloser, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.OpenPayload is misuse")
	}
	if err := s.checkReady("get"); err != nil {
		return nil, err
	}
	if err := pair.ValidateForStorage("get"); err != nil {
		return nil, err
	}
	if err := lfs.CheckKnownSizeAdmission("get", pair.Size, bounds); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if pair.Size == 0 {
		return lfs.NewVerifiedPayloadReader(ctx, "get", pair, bounds, io.NopCloser(bytes.NewReader(nil)))
	}

	relPath, err := ObjectRelPath(pair.OID)
	if err != nil {
		return nil, err
	}
	info, statErr := s.tree.Lstat(ctx, relPath)
	if statErr != nil {
		if errors.Is(statErr, filetree.ErrNoEntry) || errors.Is(statErr, os.ErrNotExist) {
			return nil, &lfs.PayloadMissingError{Op: "get", Pair: pair}
		}
		return nil, translateStorageError("get", pair, statErr)
	}
	if info.Kind != filetree.KindRegular {
		return nil, &lfs.PayloadCorruptError{
			Op:       "get",
			Expected: pair,
			Reason:   "LFS object entry is not a regular file",
		}
	}
	rc, err := s.tree.Open(ctx, relPath)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return nil, &lfs.PayloadMissingError{Op: "get", Pair: pair}
		}
		return nil, translateStorageError("get", pair, err)
	}
	return lfs.NewVerifiedPayloadReader(ctx, "get", pair, bounds, rc)
}

// OpenPayloadRange opens a bounded `[offset, offset+length)` byte subrange of
// `pair` from `objects/<oid[0:2]>/<oid[2:4]>/<oid>` using direct seeking after
// verifying regular-file presence and exact byte size.
func (s *Store) OpenPayloadRange(ctx context.Context, pair lfs.PayloadPair, offset, length int64, bounds lfs.IOBounds) (io.ReadCloser, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.OpenPayloadRange is misuse")
	}
	if err := s.checkReady("get-range"); err != nil {
		return nil, err
	}
	if err := pair.ValidateForStorage("get-range"); err != nil {
		return nil, err
	}
	if err := lfs.CheckKnownSizeAdmission("get-range", pair.Size, bounds); err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 || offset > pair.Size || length > pair.Size-offset {
		return nil, &lfs.InvalidOptionsError{
			Op:     "get-range",
			Option: "Range",
			Reason: fmt.Sprintf("byte range [%d, %d+%d) out of bounds for payload size %d", offset, offset, length, pair.Size),
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if pair.Size == 0 {
		return lfs.NewBoundedRangeReader(ctx, "get-range", pair, 0, 0, bounds, io.NopCloser(bytes.NewReader(nil)))
	}

	relPath, err := ObjectRelPath(pair.OID)
	if err != nil {
		return nil, err
	}
	info, statErr := s.tree.Lstat(ctx, relPath)
	if statErr != nil {
		if errors.Is(statErr, filetree.ErrNoEntry) || errors.Is(statErr, os.ErrNotExist) {
			return nil, &lfs.PayloadMissingError{Op: "get-range", Pair: pair}
		}
		return nil, translateStorageError("get-range", pair, statErr)
	}
	if info.Kind != filetree.KindRegular {
		return nil, &lfs.PayloadCorruptError{
			Op:       "get-range",
			Expected: pair,
			Reason:   "LFS object entry is not a regular file",
		}
	}
	if int64(info.Size) != pair.Size {
		return nil, &lfs.PayloadCorruptError{
			Op:            "get-range",
			Expected:      pair,
			ActualSize:    int64(info.Size),
			HasActualSize: true,
			Reason:        "on-disk LFS payload size differs from requested size",
		}
	}
	if length == 0 {
		return lfs.NewBoundedRangeReader(ctx, "get-range", pair, offset, 0, bounds, io.NopCloser(bytes.NewReader(nil)))
	}

	rc, err := s.tree.Open(ctx, relPath)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return nil, &lfs.PayloadMissingError{Op: "get-range", Pair: pair}
		}
		return nil, translateStorageError("get-range", pair, err)
	}
	if offset > 0 {
		if seeker, ok := rc.(io.Seeker); ok {
			if _, sErr := seeker.Seek(offset, io.SeekStart); sErr != nil {
				_ = rc.Close()
				return nil, translateStorageError("get-range", pair, sErr)
			}
		} else {
			if n, cErr := io.CopyN(io.Discard, rc, offset); cErr != nil {
				_ = rc.Close()
				if errors.Is(cErr, io.EOF) {
					return nil, &lfs.PayloadCorruptError{
						Op:            "get-range",
						Expected:      pair,
						ActualSize:    n,
						HasActualSize: true,
						Reason:        "stored payload truncated before requested range start",
					}
				}
				return nil, translateStorageError("get-range", pair, cErr)
			}
		}
	}
	return lfs.NewBoundedRangeReader(ctx, "get-range", pair, offset, length, bounds, rc)
}

// PutPayload streams and hashes all bytes from r into confined `tmp/` staging,
// verifies `opts.Expected` even when `objects/<aa>/<bb>/<oid>` already exists,
// and atomically publishes the verified payload with any requested availability
// and pending-upload root.
func (s *Store) PutPayload(ctx context.Context, r io.Reader, opts lfs.PutPayloadOptions) (lfs.PutPayloadResult, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.PutPayload is misuse")
	}
	if err := s.checkReady("put"); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	if !s.opts.OwningRepository.IsZero() && !opts.RecordAvailability {
		return lfs.PutPayloadResult{}, &lfs.InvalidOptionsError{
			Op:     "put",
			Option: "RecordAvailability",
			Repo:   s.opts.OwningRepository,
			Reason: "single-repository server store rejects local cache writes without authorized upload",
		}
	}
	if opts.RecordAvailability {
		if err := lfs.CheckStoreOwner(s, opts.Repo, "put"); err != nil {
			return lfs.PutPayloadResult{}, err
		}
	}
	if err := lfs.ValidateIOBounds("put", opts.Bounds); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	if !opts.Expected.IsZero() {
		if err := opts.Expected.ValidateForStorage("put"); err != nil {
			return lfs.PutPayloadResult{}, err
		}
		if err := lfs.CheckKnownSizeAdmission("put", opts.Expected.Size, opts.Bounds); err != nil {
			return lfs.PutPayloadResult{}, err
		}
	}
	if r == nil {
		return lfs.PutPayloadResult{}, &lfs.InvalidOptionsError{Op: "put", Option: "Reader", Reason: "nil input reader"}
	}
	if err := ctx.Err(); err != nil {
		return lfs.PutPayloadResult{}, err
	}

	// Stage into confined `tmp/stage-<n>` via WriteStream while hashing & enforcing bounds!
	seq := s.stageSeq.Add(1)
	stageRel := fmt.Sprintf("tmp/stage-%d-%d", time.Now().UnixNano(), seq)
	defer func() {
		_ = s.tree.Remove(context.WithoutCancel(ctx), stageRel)
	}()

	pr, pw := io.Pipe()
	var writeStreamErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		writeStreamErr = s.tree.WriteStream(ctx, stageRel, pr, filetree.WriteOptions{
			CreateParents: true,
		})
		_ = pr.CloseWithError(writeStreamErr)
	}()

	pwClosed := false
	defer func() {
		if !pwClosed {
			_ = pw.CloseWithError(errors.New("lfsfs: payload stream aborted"))
			wg.Wait()
		}
	}()

	pair, verifyErr := lfs.ConsumeAndVerifyInput(ctx, "put", r, opts.Expected, opts.Bounds, pw)
	pwClosed = true
	_ = pw.CloseWithError(verifyErr)
	wg.Wait()

	if verifyErr != nil {
		return lfs.PutPayloadResult{}, verifyErr
	}
	if writeStreamErr != nil {
		return lfs.PutPayloadResult{}, translateStorageError("put", pair, writeStreamErr)
	}

	if pair.Size == 0 {
		_ = s.tree.Remove(context.WithoutCancel(ctx), stageRel)
		var res lfs.PutPayloadResult
		res.Pair = pair
		if opts.RecordAvailability {
			if err := s.withObjectLock(ctx, "put", pair, func() error {
				return s.recordAvailabilityLocked(ctx, pair, opts, &res)
			}); err != nil {
				return lfs.PutPayloadResult{}, err
			}
		}
		return res, nil
	}

	objRel, err := ObjectRelPath(pair.OID)
	if err != nil {
		return lfs.PutPayloadResult{}, err
	}

	var res lfs.PutPayloadResult
	res.Pair = pair
	publishFn := func() error {
		return s.withObjectLock(ctx, "put", pair, func() error {
			publishedNow := false
			info, statErr := s.tree.Lstat(ctx, objRel)
			if statErr == nil && info.Kind == filetree.KindRegular && int64(info.Size) == pair.Size {
				res.AlreadyExisted = true
			} else {
				stageRC, oErr := s.tree.Open(ctx, stageRel)
				if oErr != nil {
					return translateStorageError("put", pair, oErr)
				}
				pubErr := s.tree.PublishStream(ctx, objRel, stageRC, filetree.WriteOptions{
					CreateParents: true,
				})
				_ = stageRC.Close()
				if pubErr != nil {
					return translateStorageError("put", pair, pubErr)
				}
				publishedNow = true
			}
			metaCtx := context.WithoutCancel(ctx)
			if opts.RecordAvailability {
				if mErr := s.recordAvailabilityLocked(metaCtx, pair, opts, &res); mErr != nil {
					if publishedNow || errors.Is(mErr, lfs.ErrOutcomeUnknown) {
						return &lfs.OutcomeUnknownError{
							Op:     "put",
							Repo:   opts.Repo,
							Pair:   pair,
							Reason: "payload published before availability metadata update failed: " + mErr.Error(),
							Cause:  mErr,
						}
					}
					return mErr
				}
			}
			if opts.RegisterPendingRoot {
				if mErr := s.recordPendingRootLocked(metaCtx, pair, opts, &res); mErr != nil {
					if publishedNow || res.AvailabilityRecorded || errors.Is(mErr, lfs.ErrOutcomeUnknown) {
						return &lfs.OutcomeUnknownError{
							Op:     "put",
							Repo:   opts.Repo,
							Pair:   pair,
							Reason: "payload published before pending-root metadata update failed: " + mErr.Error(),
							Cause:  mErr,
						}
					}
					return mErr
				}
			}
			return nil
		})
	}
	if opts.RegisterPendingRoot {
		err = s.withMetaLock(ctx, "put", publishFn)
	} else {
		err = publishFn()
	}
	if err != nil {
		return lfs.PutPayloadResult{}, err
	}
	return res, nil
}

func normalizedNowRFC3339(now time.Time) string {
	if now.IsZero() {
		return time.Now().UTC().Format(time.RFC3339Nano)
	}
	return now.UTC().Format(time.RFC3339Nano)
}

func (s *Store) recordAvailabilityLocked(ctx context.Context, pair lfs.PayloadPair, opts lfs.PutPayloadOptions, res *lfs.PutPayloadResult) error {
	st, err := s.loadOIDMetaUnlocked(ctx, pair.OID)
	if err != nil {
		return err
	}
	nowStr := normalizedNowRFC3339(opts.Now)
	repoStr := opts.Repo.String()
	found := false
	for i := range st.Associations {
		a := &st.Associations[i]
		if a.Repo == repoStr && a.Size == pair.Size {
			a.UpdatedAt = nowStr
			if !opts.Uploader.IsZero() && !slices.Contains(a.Uploaders, opts.Uploader.String()) {
				a.Uploaders = append(a.Uploaders, opts.Uploader.String())
			}
			found = true
			break
		}
	}
	if !found {
		var ups []string
		if !opts.Uploader.IsZero() {
			ups = []string{opts.Uploader.String()}
		}
		st.Associations = append(st.Associations, persistedOIDAssoc{
			Repo:      repoStr,
			Size:      pair.Size,
			Uploaders: ups,
			UpdatedAt: nowStr,
		})
	}
	if err := s.saveOIDMetaUnlocked(ctx, pair.OID, st); err != nil {
		return err
	}
	res.AvailabilityRecorded = true
	return nil
}

func (s *Store) recordPendingRootLocked(ctx context.Context, pair lfs.PayloadPair, opts lfs.PutPayloadOptions, res *lfs.PutPayloadResult) error {
	if pair.Size <= 0 {
		return nil
	}
	st, err := s.loadMetaUnlocked(ctx)
	if err != nil {
		return err
	}
	nowStr := normalizedNowRFC3339(opts.Now)
	st.NextSeq++
	rootID := fmt.Sprintf("root-%d", st.NextSeq)
	st.PendingRoots = append(st.PendingRoots, persistedRoot{
		ID:        rootID,
		Repo:      opts.Repo.String(),
		OID:       pair.OID.Hex(),
		Size:      pair.Size,
		CreatedAt: nowStr,
	})
	if err := s.saveMetaUnlocked(ctx, st); err != nil {
		return err
	}
	res.PendingRootID = rootID
	return nil
}

// HasAvailability reports whether `pair` is available to `repo`.
func (s *Store) HasAvailability(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (bool, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.HasAvailability is misuse")
	}
	if err := s.checkReady("has-availability"); err != nil {
		return false, err
	}
	if err := lfs.CheckStoreOwner(s, repo, "has-availability"); err != nil {
		return false, err
	}
	if err := pair.ValidateForStorage("has-availability"); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if pair.Size == 0 {
		return true, nil
	}

	phys, err := s.HasPayload(ctx, pair)
	if err != nil || !phys {
		return false, err
	}
	if !s.opts.OwningRepository.IsZero() {
		return true, nil
	}

	st, err := s.loadOIDMetaUnlocked(ctx, pair.OID)
	if err != nil {
		return false, err
	}
	repoStr := repo.String()
	for _, a := range st.Associations {
		if a.Repo == repoStr && a.Size == pair.Size {
			return true, nil
		}
	}
	return false, nil
}

// Availability returns the [lfs.AvailabilityRecord] for `(repo, pair)` when present.
func (s *Store) Availability(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (lfs.AvailabilityRecord, bool, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.Availability is misuse")
	}
	if err := s.checkReady("availability"); err != nil {
		return lfs.AvailabilityRecord{}, false, err
	}
	if err := lfs.CheckStoreOwner(s, repo, "availability"); err != nil {
		return lfs.AvailabilityRecord{}, false, err
	}
	if err := pair.ValidateForStorage("availability"); err != nil {
		return lfs.AvailabilityRecord{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.AvailabilityRecord{}, false, err
	}

	st, err := s.loadOIDMetaUnlocked(ctx, pair.OID)
	if err != nil {
		return lfs.AvailabilityRecord{}, false, err
	}
	repoStr := repo.String()
	for _, a := range st.Associations {
		if a.Repo == repoStr && a.Size == pair.Size {
			tVal, _ := time.Parse(time.RFC3339Nano, a.UpdatedAt)
			ups := make([]lfs.PrincipalID, len(a.Uploaders))
			for i, u := range a.Uploaders {
				ups[i] = lfs.NewPrincipalID(u)
			}
			return lfs.AvailabilityRecord{
				Repo:      repo,
				Pair:      pair,
				Uploaders: ups,
				UpdatedAt: tVal,
			}, true, nil
		}
	}
	return lfs.AvailabilityRecord{}, false, nil
}

// LookupAvailableByOID resolves a repository-available `(OID, Size)` pair for
// `oid` in `repo` without scanning shared storage across repositories.
func (s *Store) LookupAvailableByOID(ctx context.Context, repo lfs.RepositoryID, oid lfs.OID) (lfs.PayloadPair, bool, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.LookupAvailableByOID is misuse")
	}
	if err := s.checkReady("lookup-availability"); err != nil {
		return lfs.PayloadPair{}, false, err
	}
	if err := lfs.CheckStoreOwner(s, repo, "lookup-availability"); err != nil {
		return lfs.PayloadPair{}, false, err
	}
	if !oid.IsSet() {
		return lfs.PayloadPair{}, false, &lfs.InvalidOptionsError{
			Op:     "lookup-availability",
			Option: "OID",
			Repo:   repo,
			Reason: "SHA-256 OID must be set",
		}
	}
	if err := ctx.Err(); err != nil {
		return lfs.PayloadPair{}, false, err
	}
	if oid == lfs.EmptyPayloadOID() {
		return lfs.PayloadPair{OID: oid, Size: 0}, true, nil
	}

	relPath, err := ObjectRelPath(oid)
	if err != nil {
		return lfs.PayloadPair{}, false, err
	}
	if !s.opts.OwningRepository.IsZero() {
		info, statErr := s.tree.Lstat(ctx, relPath)
		if statErr != nil {
			if errors.Is(statErr, filetree.ErrNoEntry) || errors.Is(statErr, os.ErrNotExist) {
				return lfs.PayloadPair{}, false, nil
			}
			return lfs.PayloadPair{}, false, translateStorageError("lookup-availability", lfs.PayloadPair{OID: oid}, statErr)
		}
		if info.Kind != filetree.KindRegular {
			return lfs.PayloadPair{}, false, nil
		}
		return lfs.PayloadPair{OID: oid, Size: int64(info.Size)}, true, nil
	}

	st, err := s.loadOIDMetaUnlocked(ctx, oid)
	if err != nil {
		return lfs.PayloadPair{}, false, err
	}
	repoStr := repo.String()
	for _, a := range st.Associations {
		if a.Repo != repoStr {
			continue
		}
		cand := lfs.PayloadPair{OID: oid, Size: a.Size}
		info, statErr := s.tree.Lstat(ctx, relPath)
		if statErr != nil {
			if errors.Is(statErr, filetree.ErrNoEntry) || errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			return lfs.PayloadPair{}, false, translateStorageError("lookup-availability", cand, statErr)
		}
		if info.Kind == filetree.KindRegular && int64(info.Size) == a.Size {
			return cand, true, nil
		}
	}
	return lfs.PayloadPair{}, false, nil
}

// UploadAvailablePayload consumes and hashes every byte of r even when s
// already holds `expected`, then atomically publishes or reuses the payload
// with `repo` availability, `uploader`, and a durable pending-upload root.
func (s *Store) UploadAvailablePayload(
	ctx context.Context,
	repo lfs.RepositoryID,
	uploader lfs.PrincipalID,
	r io.Reader,
	expected lfs.PayloadPair,
	bounds lfs.IOBounds,
	now time.Time,
) (lfs.PutPayloadResult, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.UploadAvailablePayload is misuse")
	}
	if err := s.checkReady("upload"); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	if err := lfs.CheckStoreOwner(s, repo, "upload"); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	if uploader.IsZero() {
		return lfs.PutPayloadResult{}, &lfs.InvalidOptionsError{
			Op:     "upload",
			Option: "Uploader",
			Repo:   repo,
			Reason: "uploader principal identity is required",
		}
	}
	if err := expected.ValidateForStorage("upload"); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	return s.PutPayload(ctx, r, lfs.PutPayloadOptions{
		Expected:            expected,
		Bounds:              bounds,
		Repo:                repo,
		Uploader:            uploader,
		RecordAvailability:  true,
		RegisterPendingRoot: true,
		Now:                 now,
	})
}

func (s *Store) isProtectedUnlocked(st persistedMetaState, pair lfs.PayloadPair, opts lfs.DeletePayloadOptions) bool {
	s.mu.Lock()
	for _, l := range s.leases {
		if slices.Contains(l.Pairs, pair) {
			s.mu.Unlock()
			return true
		}
	}
	s.mu.Unlock()

	hexOID := pair.OID.Hex()
	for _, r := range st.PendingRoots {
		if r.OID == hexOID && r.Size == pair.Size {
			created, pErr := time.Parse(time.RFC3339Nano, r.CreatedAt)
			if pErr != nil || opts.GraceCutoff.IsZero() || !created.Before(opts.GraceCutoff) {
				return true
			}
		}
	}
	return false
}

// DeletePayload atomically removes `objects/<aa>/<bb>/<oid>` and its
// availability associations under the collection lock unless protected by an
// active pending root, borrow lease, or verdict retention lease.
func (s *Store) DeletePayload(ctx context.Context, pair lfs.PayloadPair, opts lfs.DeletePayloadOptions) (lfs.DeletePayloadResult, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.DeletePayload is misuse")
	}
	if err := s.checkReady("delete"); err != nil {
		return lfs.DeletePayloadResult{}, err
	}
	if err := pair.ValidateForStorage("delete"); err != nil {
		return lfs.DeletePayloadResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.DeletePayloadResult{}, err
	}
	if pair.Size == 0 {
		return lfs.DeletePayloadResult{Pair: pair, Outcome: lfs.DeleteAlreadyAbsent}, nil
	}

	relPath, err := ObjectRelPath(pair.OID)
	if err != nil {
		return lfs.DeletePayloadResult{}, err
	}

	var out lfs.DeletePayloadResult
	out.Pair = pair
	err = s.withMetaLock(ctx, "delete", func() error {
		return s.withObjectLock(ctx, "delete", pair, func() error {
			info, statErr := s.tree.Lstat(ctx, relPath)
			if statErr != nil {
				if errors.Is(statErr, filetree.ErrNoEntry) || errors.Is(statErr, os.ErrNotExist) {
					out.Outcome = lfs.DeleteAlreadyAbsent
					return nil
				}
				return translateStorageError("delete", pair, statErr)
			}
			if info.Kind != filetree.KindRegular || int64(info.Size) != pair.Size {
				out.Outcome = lfs.DeleteAlreadyAbsent
				return nil
			}

			st, mErr := s.loadMetaUnlocked(ctx)
			if mErr != nil {
				return mErr
			}
			if s.isProtectedUnlocked(st, pair, opts) {
				out.Outcome = lfs.DeleteRetainedProtected
				return nil
			}

			oidMeta, oErr := s.loadOIDMetaUnlocked(ctx, pair.OID)
			if oErr != nil {
				return oErr
			}

			if rErr := s.tree.Remove(ctx, relPath); rErr != nil && !errors.Is(rErr, filetree.ErrNoEntry) {
				return translateStorageError("delete", pair, rErr)
			}

			kept := oidMeta.Associations[:0]
			removed := 0
			for _, a := range oidMeta.Associations {
				if a.Size == pair.Size {
					removed++
					continue
				}
				kept = append(kept, a)
			}
			if removed > 0 {
				oidMeta.Associations = kept
				if sErr := s.saveOIDMetaUnlocked(context.WithoutCancel(ctx), pair.OID, oidMeta); sErr != nil {
					return &lfs.OutcomeUnknownError{
						Op:     "delete",
						Pair:   pair,
						Reason: "payload unlinked before availability metadata update failed: " + sErr.Error(),
						Cause:  sErr,
					}
				}
			}
			out.Outcome = lfs.DeleteRemoved
			out.RemovedAssociations = removed
			return nil
		})
	})
	if err != nil {
		return lfs.DeletePayloadResult{}, err
	}
	return out, nil
}

// RegisterPendingRoot durably records a pending-upload root under the
// collection lock.
func (s *Store) RegisterPendingRoot(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair, now time.Time) (lfs.PendingUploadRoot, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.RegisterPendingRoot is misuse")
	}
	if err := s.checkReady("register-root"); err != nil {
		return lfs.PendingUploadRoot{}, err
	}
	if err := pair.ValidateForStorage("register-root"); err != nil {
		return lfs.PendingUploadRoot{}, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.PendingUploadRoot{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	var out lfs.PendingUploadRoot
	err := s.withMetaLock(ctx, "register-root", func() error {
		st, lErr := s.loadMetaUnlocked(ctx)
		if lErr != nil {
			return lErr
		}
		st.NextSeq++
		id := fmt.Sprintf("root-%d", st.NextSeq)
		st.PendingRoots = append(st.PendingRoots, persistedRoot{
			ID:        id,
			Repo:      repo.String(),
			OID:       pair.OID.Hex(),
			Size:      pair.Size,
			CreatedAt: now.Format(time.RFC3339Nano),
		})
		if sErr := s.saveMetaUnlocked(ctx, st); sErr != nil {
			return sErr
		}
		out = lfs.PendingUploadRoot{
			ID:        id,
			Repo:      repo,
			Pair:      pair,
			CreatedAt: now,
		}
		return nil
	})
	if err != nil {
		return lfs.PendingUploadRoot{}, err
	}
	return out, nil
}

// RefreshPendingRoot refreshes `rootID`'s creation timestamp under the collection lock.
func (s *Store) RefreshPendingRoot(ctx context.Context, rootID string, now time.Time) error {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.RefreshPendingRoot is misuse")
	}
	if err := s.checkReady("refresh-root"); err != nil {
		return err
	}
	if rootID == "" {
		return &lfs.InvalidOptionsError{Op: "refresh-root", Option: "RootID", Reason: "empty root ID"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	return s.withMetaLock(ctx, "refresh-root", func() error {
		st, lErr := s.loadMetaUnlocked(ctx)
		if lErr != nil {
			return lErr
		}
		found := false
		for i := range st.PendingRoots {
			if st.PendingRoots[i].ID == rootID {
				st.PendingRoots[i].CreatedAt = now.Format(time.RFC3339Nano)
				found = true
				break
			}
		}
		if !found {
			return &lfs.InvalidOptionsError{Op: "refresh-root", Option: "RootID", Value: rootID, Reason: "unknown pending upload root"}
		}
		return s.saveMetaUnlocked(ctx, st)
	})
}

// WithdrawPendingRoot withdraws `rootID` under the collection lock.
func (s *Store) WithdrawPendingRoot(ctx context.Context, rootID string) error {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.WithdrawPendingRoot is misuse")
	}
	if err := s.checkReady("withdraw-root"); err != nil {
		return err
	}
	if rootID == "" {
		return &lfs.InvalidOptionsError{Op: "withdraw-root", Option: "RootID", Reason: "empty root ID"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	return s.withMetaLock(ctx, "withdraw-root", func() error {
		st, lErr := s.loadMetaUnlocked(ctx)
		if lErr != nil {
			return lErr
		}
		kept := st.PendingRoots[:0]
		changed := false
		for _, r := range st.PendingRoots {
			if r.ID == rootID {
				changed = true
				continue
			}
			kept = append(kept, r)
		}
		if !changed {
			return nil
		}
		st.PendingRoots = kept
		return s.saveMetaUnlocked(ctx, st)
	})
}

// ExpirePendingRoots withdraws pending-upload roots strictly older than
// `cutoff` under the collection lock when no active retention lease relies on
// them.
func (s *Store) ExpirePendingRoots(ctx context.Context, cutoff time.Time) ([]string, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.ExpirePendingRoots is misuse")
	}
	if err := s.checkReady("expire-roots"); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var expired []string
	err := s.withMetaLock(ctx, "expire-roots", func() error {
		st, lErr := s.loadMetaUnlocked(ctx)
		if lErr != nil {
			return lErr
		}
		s.mu.Lock()
		activeLeases := make([]lfs.RetentionLease, 0, len(s.leases))
		for _, l := range s.leases {
			activeLeases = append(activeLeases, l)
		}
		s.mu.Unlock()

		kept := st.PendingRoots[:0]
		for _, r := range st.PendingRoots {
			created, pErr := time.Parse(time.RFC3339Nano, r.CreatedAt)
			oid, oErr := lfs.ParseOID(r.OID)
			if pErr != nil || oErr != nil || !created.Before(cutoff) {
				kept = append(kept, r)
				continue
			}
			pair := lfs.PayloadPair{OID: oid, Size: r.Size}
			leased := false
			for _, l := range activeLeases {
				if (r.Repo == "" || l.Repo.String() == r.Repo) && slices.Contains(l.Pairs, pair) {
					leased = true
					break
				}
			}
			if leased {
				kept = append(kept, r)
				continue
			}
			expired = append(expired, r.ID)
		}
		if len(expired) > 0 {
			st.PendingRoots = kept
			if sErr := s.saveMetaUnlocked(ctx, st); sErr != nil {
				return sErr
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(expired)
	return expired, nil
}

// PendingRoots returns a sorted snapshot of durable pending-upload roots.
func (s *Store) PendingRoots(ctx context.Context) ([]lfs.PendingUploadRoot, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.PendingRoots is misuse")
	}
	if err := s.checkReady("pending-roots"); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	st, err := s.loadMetaUnlocked(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]lfs.PendingUploadRoot, 0, len(st.PendingRoots))
	for _, r := range st.PendingRoots {
		oid, oErr := lfs.ParseOID(r.OID)
		if oErr != nil {
			continue
		}
		created, _ := time.Parse(time.RFC3339Nano, r.CreatedAt)
		out = append(out, lfs.PendingUploadRoot{
			ID:        r.ID,
			Repo:      lfs.NewRepositoryID(r.Repo),
			Pair:      lfs.PayloadPair{OID: oid, Size: r.Size},
			CreatedAt: created,
		})
	}
	slices.SortFunc(out, func(a, b lfs.PendingUploadRoot) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

// AcquireRetentionLease registers an active retention lease protecting `pairs`
// from collection and pending-root expiry.
func (s *Store) AcquireRetentionLease(ctx context.Context, repo lfs.RepositoryID, pairs []lfs.PayloadPair, now time.Time) (lfs.RetentionLease, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.AcquireRetentionLease is misuse")
	}
	if err := s.checkReady("acquire-lease"); err != nil {
		return lfs.RetentionLease{}, err
	}
	for _, p := range pairs {
		if err := p.ValidateForStorage("acquire-lease"); err != nil {
			return lfs.RetentionLease{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return lfs.RetentionLease{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.leaseSeq++
	id := lfs.NewRetentionLeaseID(fmt.Sprintf("lease-%d", s.leaseSeq))
	lease := lfs.RetentionLease{
		ID:        id,
		Repo:      repo,
		Pairs:     slices.Clone(pairs),
		CreatedAt: now,
	}
	s.leases[id] = lease
	return lease, nil
}

// ReleaseRetentionLease withdraws `leaseID`.
func (s *Store) ReleaseRetentionLease(ctx context.Context, leaseID lfs.RetentionLeaseID) error {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.ReleaseRetentionLease is misuse")
	}
	if err := s.checkReady("release-lease"); err != nil {
		return err
	}
	if leaseID.IsZero() {
		return &lfs.InvalidOptionsError{Op: "release-lease", Option: "LeaseID", Reason: "empty lease ID"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mu.Lock()
	delete(s.leases, leaseID)
	s.mu.Unlock()
	return nil
}

// ActiveRetentionLeases returns a sorted snapshot of active retention leases.
func (s *Store) ActiveRetentionLeases(ctx context.Context) ([]lfs.RetentionLease, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.ActiveRetentionLeases is misuse")
	}
	if err := s.checkReady("active-leases"); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]lfs.RetentionLease, 0, len(s.leases))
	for _, l := range s.leases {
		l.Pairs = slices.Clone(l.Pairs)
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b lfs.RetentionLease) int { return cmp.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

// StoredPayloads scans `objects/<2-hex>/<2-hex>/<64-hex>` beneath the confined
// root while ignoring `tmp/` and `incomplete/`.
func (s *Store) StoredPayloads(ctx context.Context) ([]lfs.PayloadPair, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.StoredPayloads is misuse")
	}
	if err := s.checkReady("stored-payloads"); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	lvl1, err := s.tree.ReadDir(ctx, "objects")
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, translateStorageError("stored-payloads", lfs.PayloadPair{}, err)
	}

	var out []lfs.PayloadPair
	for _, d1 := range lvl1 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if d1.Kind != filetree.KindDirectory || len(d1.Name) != 2 {
			continue
		}
		lvl2, err2 := s.tree.ReadDir(ctx, "objects/"+d1.Name)
		if err2 != nil {
			if errors.Is(err2, filetree.ErrNoEntry) {
				continue
			}
			return nil, translateStorageError("stored-payloads", lfs.PayloadPair{}, err2)
		}
		for _, d2 := range lvl2 {
			if d2.Kind != filetree.KindDirectory || len(d2.Name) != 2 {
				continue
			}
			leaves, err3 := s.tree.ReadDir(ctx, "objects/"+d1.Name+"/"+d2.Name)
			if err3 != nil {
				if errors.Is(err3, filetree.ErrNoEntry) {
					continue
				}
				return nil, translateStorageError("stored-payloads", lfs.PayloadPair{}, err3)
			}
			for _, leaf := range leaves {
				if leaf.Kind != filetree.KindRegular || len(leaf.Name) != 64 {
					continue
				}
				if leaf.Name[0:2] != d1.Name || leaf.Name[2:4] != d2.Name {
					continue
				}
				oid, oErr := lfs.ParseOID(leaf.Name)
				if oErr != nil {
					continue
				}
				out = append(out, lfs.PayloadPair{OID: oid, Size: int64(leaf.Size)})
			}
		}
	}

	slices.SortFunc(out, func(a, b lfs.PayloadPair) int {
		if c := cmp.Compare(a.OID.Hex(), b.OID.Hex()); c != 0 {
			return c
		}
		return cmp.Compare(a.Size, b.Size)
	})
	return out, nil
}

// RunUnderCollectionLock executes fn while holding s's in-process and
// cross-process collection lock. Reentrant calls using the callback context
// `lctx` succeed without self-deadlocking.
func (s *Store) RunUnderCollectionLock(ctx context.Context, fn func(ctx context.Context) error) error {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.RunUnderCollectionLock is misuse")
	}
	if err := s.checkReady("collection-lock"); err != nil {
		return err
	}
	if fn == nil {
		return &lfs.InvalidOptionsError{Op: "collection-lock", Option: "fn", Reason: "nil callback"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if h, ok := ctx.Value(collectionHeldKey{store: s}).(*collectionLockHolder); ok && h.enterSpan() {
		defer h.exitSpan()
		return fn(ctx)
	}

	relLock, err := acquireConfinedTreeLock(
		ctx,
		s.tree,
		"meta/state.lock",
		effectiveWait(s.opts.LockTimeout, s.opts.UnboundedWait),
	)
	if err != nil {
		return translateStorageError("collection-lock", lfs.PayloadPair{}, err)
	}
	defer func() { _ = relLock() }()

	holder := newCollectionLockHolder()
	defer holder.exitOuterAndWait()
	return fn(context.WithValue(ctx, collectionHeldKey{store: s}, holder))
}

// BorrowPayloadFile returns the absolute host path of a verified payload file
// inside an OS-backed [*Store] ([Open] or [OpenTree] over [*filetree.OSTree])
// together with a release callback holding a retention lease so collection
// cannot remove the file while borrowed.
func (s *Store) BorrowPayloadFile(ctx context.Context, pair lfs.PayloadPair) (hostPath string, release func() error, ok bool, err error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.BorrowPayloadFile is misuse")
	}
	if err := s.checkReady("borrow-file"); err != nil {
		return "", nil, false, err
	}
	if err := pair.ValidateForStorage("borrow-file"); err != nil {
		return "", nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return "", nil, false, err
	}
	if pair.Size == 0 {
		return "", nil, false, nil
	}
	rooter, hasRoot := filetree.UnwrapAs[filetree.HostRooter](s.tree)
	if !hasRoot || rooter == nil || rooter.RootPath() == "" {
		return "", nil, false, nil
	}
	objRel, err := ObjectRelPath(pair.OID)
	if err != nil {
		return "", nil, false, err
	}

	// Acquire a retention lease BEFORE verifying presence so concurrent DeletePayload cannot unlink it!
	lease, err := s.AcquireRetentionLease(ctx, "", []lfs.PayloadPair{pair}, time.Now().UTC())
	if err != nil {
		return "", nil, false, err
	}
	has, hErr := s.HasPayload(ctx, pair)
	if hErr != nil || !has {
		_ = s.ReleaseRetentionLease(context.WithoutCancel(ctx), lease.ID)
		return "", nil, false, hErr
	}

	// Verify digest before handing path to external agent.
	rc, oErr := s.OpenPayload(ctx, pair, lfs.DefaultIOBounds())
	if oErr != nil {
		_ = s.ReleaseRetentionLease(context.WithoutCancel(ctx), lease.ID)
		return "", nil, false, oErr
	}
	_, copyErr := io.Copy(io.Discard, rc)
	closeErr := rc.Close()
	if copyErr != nil || closeErr != nil {
		_ = s.ReleaseRetentionLease(context.WithoutCancel(ctx), lease.ID)
		if copyErr != nil {
			return "", nil, false, copyErr
		}
		return "", nil, false, closeErr
	}

	absFile, ok, fErr := filetree.ResolveHostRegularFile(ctx, s.tree, objRel)
	if fErr != nil || !ok {
		_ = s.ReleaseRetentionLease(context.WithoutCancel(ctx), lease.ID)
		if errors.Is(fErr, context.Canceled) || errors.Is(fErr, context.DeadlineExceeded) {
			return "", nil, false, fErr
		}
		return "", nil, false, nil
	}
	var relOnce sync.Once
	relFn := func() error {
		var rErr error
		relOnce.Do(func() {
			rErr = s.ReleaseRetentionLease(context.Background(), lease.ID)
		})
		return rErr
	}
	return absFile, relFn, true, nil
}

func hasTopLevelTreeCap[T any](t any) bool {
	if _, ok := t.(T); ok {
		return true
	}
	if ic, ok := t.(filetree.TreeCapabilityInterceptor); ok {
		for _, c := range ic.InterceptedTreeCapabilities() {
			if c != nil {
				if _, ok := c.(T); ok {
					return true
				}
			}
		}
	}
	return false
}

// LinkVerifiedPayload attempts to publish a verified regular-file payload at
// `srcHostPath` into `s` by hard-linking when `s` is backed by an
// [*filetree.OSTree] on the same filesystem, verifying size, SHA-256, and inode
// identity before atomic publication and returning `linked == false` with `err
// == nil` when hard-linking is unavailable or fails so callers can fall back to
// streaming [Store.PutPayload].
func (s *Store) LinkVerifiedPayload(ctx context.Context, srcHostPath string, opts lfs.PutPayloadOptions) (res lfs.PutPayloadResult, linked bool, err error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.LinkVerifiedPayload is misuse")
	}
	if err := s.checkReady("link-payload"); err != nil {
		return lfs.PutPayloadResult{}, false, err
	}
	if !s.opts.OwningRepository.IsZero() && !opts.RecordAvailability {
		return lfs.PutPayloadResult{}, false, &lfs.InvalidOptionsError{
			Op:     "link-payload",
			Option: "RecordAvailability",
			Repo:   s.opts.OwningRepository,
			Reason: "single-repository server store rejects local cache writes without authorized upload",
		}
	}
	if opts.RecordAvailability {
		if err := lfs.CheckStoreOwner(s, opts.Repo, "link-payload"); err != nil {
			return lfs.PutPayloadResult{}, false, err
		}
	}
	if err := lfs.ValidateIOBounds("link-payload", opts.Bounds); err != nil {
		return lfs.PutPayloadResult{}, false, err
	}
	if opts.Expected.IsZero() {
		return lfs.PutPayloadResult{}, false, &lfs.InvalidOptionsError{Op: "link-payload", Option: "Expected", Reason: "Expected PayloadPair is required"}
	}
	if err := opts.Expected.ValidateForStorage("link-payload"); err != nil {
		return lfs.PutPayloadResult{}, false, err
	}
	if err := lfs.CheckKnownSizeAdmission("link-payload", opts.Expected.Size, opts.Bounds); err != nil {
		return lfs.PutPayloadResult{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.PutPayloadResult{}, false, err
	}
	linker, hasLinker := filetree.UnwrapAs[filetree.ExternalFileLinker](s.tree)
	renamer, hasRenamer := filetree.UnwrapAs[filetree.Renamer](s.tree)
	if !hasLinker || linker == nil || !hasRenamer || renamer == nil || srcHostPath == "" || opts.Expected.Size == 0 {
		return lfs.PutPayloadResult{}, false, nil
	}
	if _, hasRoot := filetree.UnwrapAs[filetree.HostRooter](s.tree); hasRoot && (!hasTopLevelTreeCap[filetree.ExternalFileLinker](s.tree) || !hasTopLevelTreeCap[filetree.Renamer](s.tree)) {
		_, rootOK, rErr := filetree.ResolveHostRoot(ctx, s.tree)
		if rErr != nil {
			return lfs.PutPayloadResult{}, false, rErr
		}
		if !rootOK {
			return lfs.PutPayloadResult{}, false, nil
		}
	}

	objRel, err := ObjectRelPath(opts.Expected.OID)
	if err != nil {
		return lfs.PutPayloadResult{}, false, err
	}

	seq := s.stageSeq.Add(1)
	tmpRel := fmt.Sprintf("tmp/link-%d-%d", time.Now().UnixNano(), seq)
	defer func() {
		_ = s.tree.Remove(context.WithoutCancel(ctx), tmpRel)
	}()

	var pair lfs.PayloadPair
	linkedTmp, linkErr := linker.LinkExternalRegularFile(ctx, srcHostPath, tmpRel, true, false, func(r io.Reader) error {
		var vErr error
		pair, vErr = lfs.ConsumeAndVerifyInput(ctx, "link-payload", r, opts.Expected, opts.Bounds, io.Discard)
		return vErr
	})
	if linkErr != nil {
		return lfs.PutPayloadResult{}, false, translateStorageError("link-payload", opts.Expected, linkErr)
	}
	if !linkedTmp {
		return lfs.PutPayloadResult{}, false, nil
	}

	res.Pair = pair
	linkPublishFn := func() error {
		return s.withObjectLock(ctx, "link-payload", pair, func() error {
			publishedNow := false
			info, statErr := s.tree.Lstat(ctx, objRel)
			if statErr != nil && !errors.Is(statErr, filetree.ErrNoEntry) && !errors.Is(statErr, os.ErrNotExist) {
				return translateStorageError("link-payload", pair, statErr)
			}
			if statErr == nil && info.Kind == filetree.KindRegular && int64(info.Size) == pair.Size {
				res.AlreadyExisted = true
			} else {
				if lastSlash := strings.LastIndexByte(objRel, '/'); lastSlash > 0 {
					if mkErr := s.tree.MkdirAll(ctx, objRel[:lastSlash]); mkErr != nil {
						return translateStorageError("link-payload", pair, mkErr)
					}
				}
				if renErr := renamer.Rename(ctx, tmpRel, objRel, true); renErr != nil {
					return translateStorageError("link-payload", pair, renErr)
				}
				publishedNow = true
			}
			metaCtx := context.WithoutCancel(ctx)
			if opts.RecordAvailability {
				if mErr := s.recordAvailabilityLocked(metaCtx, pair, opts, &res); mErr != nil {
					if publishedNow || errors.Is(mErr, lfs.ErrOutcomeUnknown) {
						return &lfs.OutcomeUnknownError{
							Op:     "link-payload",
							Repo:   opts.Repo,
							Pair:   pair,
							Reason: "payload linked before availability metadata update failed: " + mErr.Error(),
							Cause:  mErr,
						}
					}
					return mErr
				}
			}
			if opts.RegisterPendingRoot {
				if mErr := s.recordPendingRootLocked(metaCtx, pair, opts, &res); mErr != nil {
					if publishedNow || res.AvailabilityRecorded || errors.Is(mErr, lfs.ErrOutcomeUnknown) {
						return &lfs.OutcomeUnknownError{
							Op:     "link-payload",
							Repo:   opts.Repo,
							Pair:   pair,
							Reason: "payload linked before pending-root metadata update failed: " + mErr.Error(),
							Cause:  mErr,
						}
					}
					return mErr
				}
			}
			return nil
		})
	}
	var lockErr error
	if opts.RegisterPendingRoot {
		lockErr = s.withMetaLock(ctx, "link-payload", linkPublishFn)
	} else {
		lockErr = linkPublishFn()
	}
	if lockErr != nil {
		return lfs.PutPayloadResult{}, false, lockErr
	}
	return res, true, nil
}

// ClaimIncomplete exclusively claims `incomplete/<oid>.part` when available,
// streaming writes directly into confined storage without buffering the full
// partial file in memory.
func (s *Store) ClaimIncomplete(ctx context.Context, oid lfs.OID) (lfs.IncompleteLease, bool, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in Store.ClaimIncomplete is misuse")
	}
	if err := s.checkReady("claim-incomplete"); err != nil {
		return nil, false, err
	}
	if !oid.IsSet() {
		return nil, false, &lfs.InvalidOptionsError{Op: "claim-incomplete", Option: "OID", Reason: "unset OID"}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	s.mu.Lock()
	if s.incompleteInUse[oid] {
		s.mu.Unlock()
		return nil, false, nil
	}
	s.incompleteInUse[oid] = true
	s.mu.Unlock()

	relLock, lErr := acquireConfinedTreeLock(ctx, s.tree, "incomplete/"+oid.Hex()+".part.lock", 0)
	if lErr != nil {
		s.mu.Lock()
		delete(s.incompleteInUse, oid)
		s.mu.Unlock()
		if errors.Is(lErr, lockfile.ErrLockHeld) {
			return nil, false, nil
		}
		return nil, false, translateStorageError("claim-incomplete", lfs.PayloadPair{OID: oid}, lErr)
	}

	relPart, _ := IncompleteRelPath(oid)
	var existingSize int64
	info, stErr := s.tree.Lstat(ctx, relPart)
	if stErr != nil {
		if !errors.Is(stErr, filetree.ErrNoEntry) && !errors.Is(stErr, os.ErrNotExist) {
			_ = relLock()
			s.mu.Lock()
			delete(s.incompleteInUse, oid)
			s.mu.Unlock()
			return nil, false, translateStorageError("claim-incomplete", lfs.PayloadPair{OID: oid}, stErr)
		}
	} else {
		if info.Kind != filetree.KindRegular {
			_ = relLock()
			s.mu.Lock()
			delete(s.incompleteInUse, oid)
			s.mu.Unlock()
			return nil, false, &lfs.PayloadCorruptError{
				Op:       "claim-incomplete",
				Expected: lfs.PayloadPair{OID: oid},
				Reason:   "incomplete download entry is not a regular file",
			}
		}
		if int64(info.Size) > lfs.MaxPayloadHashDomainBytes {
			_ = relLock()
			s.mu.Lock()
			delete(s.incompleteInUse, oid)
			s.mu.Unlock()
			return nil, false, &lfs.PayloadCorruptError{
				Op:            "claim-incomplete",
				Expected:      lfs.PayloadPair{OID: oid},
				ActualSize:    int64(info.Size),
				HasActualSize: true,
				Reason:        "incomplete download file exceeds SHA-256 hash domain (< 2^61 bytes)",
			}
		}
		existingSize = int64(info.Size)
	}

	return &fsIncompleteLease{
		store:         s,
		oid:           oid,
		relPart:       relPart,
		relLock:       relLock,
		size:          existingSize,
		persistedSize: existingSize,
	}, true, nil
}

type fsIncompleteLease struct {
	store   *Store
	oid     lfs.OID
	relPart string
	relLock func() error

	mu            sync.Mutex
	size          int64
	persistedSize int64
	resetPending  bool
	closed        bool

	pipeW      *io.PipeWriter
	streamStop context.CancelFunc
	streamDone chan error
}

func (l *fsIncompleteLease) OID() lfs.OID { return l.oid }

func (l *fsIncompleteLease) Size() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.size
}

type closeOnEOFReader struct {
	rc     io.ReadCloser
	closed bool
}

func (r *closeOnEOFReader) Read(p []byte) (int, error) {
	if r.closed {
		return 0, io.EOF
	}
	n, err := r.rc.Read(p)
	if err != nil {
		r.close()
	}
	return n, err
}

func (r *closeOnEOFReader) close() {
	if r != nil && !r.closed {
		r.closed = true
		_ = r.rc.Close()
	}
}

func (l *fsIncompleteLease) startStreamLocked() error {
	if l.pipeW != nil {
		return nil
	}
	pr, pw := io.Pipe()
	sctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	resumeExisting := !l.resetPending && l.persistedSize > 0

	go func() {
		var src io.Reader = pr
		var existingWrap *closeOnEOFReader
		if resumeExisting {
			rc, oErr := l.store.tree.Open(sctx, l.relPart)
			if oErr != nil {
				_ = pr.CloseWithError(oErr)
				done <- oErr
				return
			}
			existingWrap = &closeOnEOFReader{rc: rc}
			src = io.MultiReader(existingWrap, pr)
		}
		pubErr := l.store.tree.PublishStream(sctx, l.relPart, src, filetree.WriteOptions{
			CreateParents: true,
		})
		existingWrap.close()
		_ = pr.CloseWithError(pubErr)
		done <- pubErr
	}()

	l.pipeW = pw
	l.streamStop = cancel
	l.streamDone = done
	return nil
}

func (l *fsIncompleteLease) flushStreamLocked() error {
	if l.pipeW != nil {
		pw := l.pipeW
		done := l.streamDone
		cancel := l.streamStop
		l.pipeW = nil
		l.streamDone = nil
		l.streamStop = nil
		_ = pw.Close()
		err := <-done
		cancel()
		if err != nil {
			return translateStorageError("incomplete-write", lfs.PayloadPair{OID: l.oid, Size: l.size}, err)
		}
		l.persistedSize = l.size
		l.resetPending = false
		return nil
	}
	if l.resetPending {
		if rmErr := l.store.tree.Remove(context.Background(), l.relPart); rmErr != nil && !errors.Is(rmErr, filetree.ErrNoEntry) && !errors.Is(rmErr, os.ErrNotExist) {
			return translateStorageError("incomplete-reset", lfs.PayloadPair{OID: l.oid}, rmErr)
		}
		l.persistedSize = 0
		l.resetPending = false
	}
	return nil
}

func (l *fsIncompleteLease) abortStreamLocked() {
	if l.pipeW != nil {
		pw := l.pipeW
		done := l.streamDone
		cancel := l.streamStop
		l.pipeW = nil
		l.streamDone = nil
		l.streamStop = nil
		cancel()
		_ = pw.CloseWithError(context.Canceled)
		<-done
	}
}

func (l *fsIncompleteLease) HashExisting(ctx context.Context) (lfs.OID, int64, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in IncompleteLease.HashExisting is misuse")
	}
	if err := ctx.Err(); err != nil {
		return lfs.OID{}, 0, err
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return lfs.OID{}, 0, io.ErrClosedPipe
	}
	flushErr := l.flushStreamLocked()
	curSize := l.size
	l.mu.Unlock()
	if flushErr != nil {
		return lfs.OID{}, 0, flushErr
	}
	if curSize == 0 {
		return lfs.EmptyPayloadOID(), 0, nil
	}
	rc, err := l.store.tree.Open(ctx, l.relPart)
	if err != nil {
		return lfs.OID{}, 0, translateStorageError("hash-incomplete", lfs.PayloadPair{OID: l.oid, Size: curSize}, err)
	}
	defer func() { _ = rc.Close() }()
	pair, err := lfs.ConsumeAndVerifyInput(ctx, "hash-incomplete", rc, lfs.PayloadPair{}, lfs.DefaultIOBounds(), io.Discard)
	if err != nil {
		return lfs.OID{}, 0, err
	}
	return pair.OID, pair.Size, nil
}

func (l *fsIncompleteLease) Reset() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return io.ErrClosedPipe
	}
	l.abortStreamLocked()
	l.size = 0
	l.resetPending = true
	return nil
}

func (l *fsIncompleteLease) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, io.ErrClosedPipe
	}
	if int64(len(p)) > lfs.MaxPayloadHashDomainBytes-l.size {
		return 0, &lfs.InvalidOptionsError{
			Op:     "incomplete-write",
			Option: "Size",
			Reason: "payload size exceeds SHA-256 hash domain (< 2^61 bytes)",
		}
	}
	if len(p) == 0 {
		return 0, nil
	}
	if err := l.startStreamLocked(); err != nil {
		return 0, err
	}
	n, wErr := l.pipeW.Write(p)
	l.size += int64(n)
	if wErr != nil {
		l.abortStreamLocked()
		return n, translateStorageError("incomplete-write", lfs.PayloadPair{OID: l.oid, Size: l.size}, wErr)
	}
	return n, nil
}

func (l *fsIncompleteLease) releaseClaim() {
	if l.relLock != nil {
		_ = l.relLock()
		l.relLock = nil
	}
	l.store.mu.Lock()
	delete(l.store.incompleteInUse, l.oid)
	l.store.mu.Unlock()
}

func (l *fsIncompleteLease) PublishVerified(ctx context.Context, expected lfs.PayloadPair, bounds lfs.IOBounds) (lfs.PutPayloadResult, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in IncompleteLease.PublishVerified is misuse")
	}
	if expected.IsZero() {
		return lfs.PutPayloadResult{}, &lfs.InvalidOptionsError{
			Op:     "incomplete-publish",
			Option: "Expected",
			Reason: "expected (OID, Size) is required to publish an incomplete download",
		}
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return lfs.PutPayloadResult{}, io.ErrClosedPipe
	}
	flushErr := l.flushStreamLocked()
	curSize := l.size
	l.closed = true
	l.mu.Unlock()

	defer l.releaseClaim()

	if flushErr != nil {
		_ = l.store.tree.Remove(context.WithoutCancel(ctx), l.relPart)
		return lfs.PutPayloadResult{}, flushErr
	}

	var src io.Reader = bytes.NewReader(nil)
	var rc io.ReadCloser
	if curSize > 0 {
		opened, oErr := l.store.tree.Open(ctx, l.relPart)
		if oErr != nil {
			_ = l.store.tree.Remove(context.WithoutCancel(ctx), l.relPart)
			return lfs.PutPayloadResult{}, translateStorageError("incomplete-publish", expected, oErr)
		}
		rc = opened
		src = opened
	}
	res, err := l.store.PutPayload(ctx, src, lfs.PutPayloadOptions{
		Expected: expected,
		Bounds:   bounds,
	})
	if rc != nil {
		_ = rc.Close()
	}
	_ = l.store.tree.Remove(context.WithoutCancel(ctx), l.relPart)
	if err != nil {
		return lfs.PutPayloadResult{}, err
	}
	return res, nil
}

func (l *fsIncompleteLease) CloseRetain() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	flushErr := l.flushStreamLocked()
	curSize := l.size
	l.closed = true
	l.mu.Unlock()

	defer l.releaseClaim()

	if flushErr != nil {
		return flushErr
	}
	if curSize == 0 {
		_ = l.store.tree.Remove(context.Background(), l.relPart)
	}
	return nil
}

func (l *fsIncompleteLease) Abandon() error {
	l.mu.Lock()
	l.abortStreamLocked()
	l.closed = true
	l.size = 0
	l.mu.Unlock()

	defer l.releaseClaim()
	_ = l.store.tree.Remove(context.Background(), l.relPart)
	return nil
}
