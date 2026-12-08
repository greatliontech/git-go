// Package objshallow implements a standalone .git/shallow file store brick
// coordinating shallow boundary reads and two-phase locked updates.
package objshallow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
)

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("objshallow: nil context.Context is misuse")
	}
	return ctx.Err()
}

// Options configures a file-backed shallow boundary Store.
//
// Zero-value scalar fields carry literal semantics (`LockTimeout: 0` performs
// a single non-waiting lock acquisition attempt).
type Options struct {
	SharedPerm    fsio.SharedPerm
	CompanionPID  int
	LockTimeout   time.Duration
	HoldExclusive func(ctx context.Context, fn func(context.Context) error) error
	HoldShared    func(ctx context.Context, fn func(context.Context) error) error
	PersistUnder  func(ctx context.Context, widened []object.ID, opts shallow.ChangeOptions) error
	State         func(ctx context.Context) (promised map[object.ID]object.ID, allHeld []object.ID, err error)
	SyncLocal     func(ctx context.Context, ids []object.ID) error
}

// DefaultOptions returns standard [Options] for [Open] and [OpenTree].
func DefaultOptions() Options {
	return Options{}
}

// Store manages a .git/shallow file and implements shallow.Store.
type Store struct {
	tree   filetree.Tree
	path   string
	format object.Format
	store  object.Store
	opts   Options

	mu          sync.RWMutex
	stampValid  bool
	cachedStamp fsio.FileStamp
	shallowSet  []object.ID
}

var _ shallow.Store = (*Store)(nil)

// ReadFile reads and parses a shallow file at path, returning nil, nil when
// the file does not exist.
func ReadFile(ctx context.Context, path string, format object.Format) ([]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	_, data, err := fsio.ReadNonDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, &object.StorageFailureError{Location: path, Cause: err}
	}
	return shallow.ParseFile(format, data, path)
}

// ReadTreeFile reads and parses a shallow file at relPath inside tree,
// returning nil, nil when the file does not exist.
func ReadTreeFile(ctx context.Context, tree filetree.Reader, relPath string, format object.Format) ([]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, &object.StorageFailureError{Location: relPath, Cause: errors.New("objshallow: nil filetree.Reader")}
	}
	data, err := tree.ReadFile(ctx, relPath)
	if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		c := filetree.Classify(err)
		if c.Kind == filetree.KindCanceled {
			return nil, c.Cause
		}
		if c.Kind == filetree.KindOutsideRoot {
			return nil, &object.StorageFailureError{Location: relPath, Cause: err}
		}
		if c.CleanupErr != nil && c.PriorErr != nil {
			return nil, &object.StorageFailureError{Location: relPath, Cause: c.CleanupErr, PriorCause: c.PriorErr}
		}
		return nil, &object.StorageFailureError{Location: relPath, Cause: cmp.Or(c.CombinedCause(), errors.New(err.Error()))}
	}
	return shallow.ParseFile(format, data, relPath)
}

func validateOpenInputs(ctx context.Context, format object.Format, objs object.Store, opts Options) error {
	if ctx == nil {
		panic("objshallow: nil context.Context is misuse")
	}
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	if objs != nil {
		objFmt := objs.Format()
		if !objFmt.Valid() {
			return &object.InvalidIDError{Format: objFmt}
		}
		if objFmt != format {
			return &object.FormatMismatchError{Expected: format, Actual: objFmt}
		}
	}
	if opts.LockTimeout < 0 {
		return &object.StorageFailureError{Cause: fmt.Errorf("objshallow: negative LockTimeout %s", opts.LockTimeout)}
	}
	return ctx.Err()
}

// Open opens a shallow boundary Store at path for format and loads any existing
// shallow boundary. objs may be nil when only read-only [shallow.Source]
// access is required; when non-nil, its format must be valid and match format.
func Open(ctx context.Context, path string, format object.Format, objs object.Store, opts Options) (*Store, error) {
	if err := validateOpenInputs(ctx, format, objs, opts); err != nil {
		return nil, err
	}
	if path == "" {
		return nil, &object.StorageFailureError{Cause: errors.New("objshallow: empty shallow file path")}
	}
	s := &Store{
		path:   path,
		format: format,
		store:  objs,
		opts:   opts,
	}
	if _, err := s.readCurrent(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// OpenTree opens a shallow boundary Store at relPath inside a confined
// [filetree.Tree] without taking Close ownership of tree.
func OpenTree(ctx context.Context, tree filetree.Tree, relPath string, format object.Format, objs object.Store, opts Options) (*Store, error) {
	if err := validateOpenInputs(ctx, format, objs, opts); err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, &object.StorageFailureError{Cause: errors.New("objshallow: nil filetree.Tree")}
	}
	if _, err := filetree.ValidatePath(relPath, false); err != nil {
		return nil, &object.StorageFailureError{Location: relPath, Cause: err}
	}
	if _, err := filetree.ValidatePath(relPath+".lock", false); err != nil {
		return nil, &object.StorageFailureError{Location: relPath + ".lock", Cause: err}
	}
	ids, err := ReadTreeFile(ctx, tree, relPath, format)
	if err != nil {
		return nil, err
	}
	return &Store{
		tree:       tree,
		path:       relPath,
		format:     format,
		store:      objs,
		opts:       opts,
		shallowSet: slices.Clone(ids),
	}, nil
}

func (s *Store) readCurrent(ctx context.Context) ([]object.ID, error) {
	if s.tree != nil {
		ids, err := ReadTreeFile(ctx, s.tree, s.path, s.format)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.shallowSet = slices.Clone(ids)
		s.mu.Unlock()
		return slices.Clone(ids), nil
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	hasStamp := s.stampValid && s.cachedStamp.Valid
	s.mu.RUnlock()
	if hasStamp {
		fi, st, err := fsio.StatStamp(s.path)
		if err == nil && fi.Mode().IsRegular() && st.Valid {
			s.mu.RLock()
			if s.stampValid && s.cachedStamp == st {
				cached := slices.Clone(s.shallowSet)
				s.mu.RUnlock()
				return cached, nil
			}
			s.mu.RUnlock()
		} else if errors.Is(err, os.ErrNotExist) {
			s.mu.Lock()
			s.stampValid = false
			s.cachedStamp = fsio.FileStamp{}
			s.shallowSet = nil
			s.mu.Unlock()
			return nil, nil
		}
	}
	_, data, st, err := fsio.ReadNonDirStamped(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.mu.Lock()
		s.stampValid = false
		s.cachedStamp = fsio.FileStamp{}
		s.shallowSet = nil
		s.mu.Unlock()
		return nil, nil
	} else if err != nil {
		return nil, &object.StorageFailureError{Location: s.path, Cause: err}
	}
	ids, err := shallow.ParseFile(s.format, data, s.path)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.shallowSet = slices.Clone(ids)
	if st.Valid {
		s.stampValid = true
		s.cachedStamp = st
	} else {
		s.stampValid = false
		s.cachedStamp = fsio.FileStamp{}
	}
	s.mu.Unlock()
	return slices.Clone(ids), nil
}

// Path returns the filesystem or relative tree path of the shallow file.
func (s *Store) Path() string { return s.path }

// Format returns the hash format of the shallow boundary.
func (s *Store) Format() object.Format { return s.format }

// ShallowSet returns the latest shallow boundary, refreshing from storage when
// readable and falling back to the last observed boundary otherwise.
//
// Callers holding a [context.Context] should prefer [Store.ShallowBoundary] so
// storage reads honor cancellation and deadlines.
func (s *Store) ShallowSet() []object.ID {
	if ids, err := s.readCurrent(context.Background()); err == nil {
		return ids
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.shallowSet)
}

// ShallowBoundary reads and returns the current shallow boundary from storage.
func (s *Store) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	return s.readCurrent(ctx)
}

func (s *Store) setBoundary(ids []object.ID) {
	s.mu.Lock()
	s.stampValid = false
	s.cachedStamp = fsio.FileStamp{}
	s.shallowSet = slices.Clone(ids)
	s.mu.Unlock()
}

func lookupShallowCommit(ctx context.Context, r object.Reader, id, commitID object.ID, notCommitReason string) (bool, error) {
	obj, err := r.Object(ctx, id)
	if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
		return false, nil
	} else if err != nil || obj.Kind() == object.KindCommit {
		return err == nil, err
	}
	return true, &shallow.InvalidChangeError{ID: id, CommitID: commitID, ActualKind: obj.Kind(), Reason: notCommitReason}
}

func checkShallowReplacements(ctx context.Context, r object.Reader, replacement []object.ID, incoming map[object.ID]object.Kind, requireHeld bool) error {
	for _, repID := range replacement {
		if kind, ok := incoming[repID]; ok {
			if kind != object.KindCommit {
				return &shallow.InvalidChangeError{ID: repID, CommitID: repID, ActualKind: kind, Reason: "replacement shallow entry is not a commit"}
			}
		} else if held, err := lookupShallowCommit(ctx, r, repID, repID, "replacement shallow entry is not a commit"); err != nil {
			return err
		} else if !held && requireHeld {
			return &shallow.InvalidChangeError{ID: repID, CommitID: repID, Reason: "replacement shallow commit is not held in store"}
		}
	}
	return nil
}

func (s *Store) holdExclusive(ctx context.Context, fn func(context.Context) error) error {
	if s.opts.HoldExclusive != nil {
		return s.opts.HoldExclusive(ctx, fn)
	}
	return fn(ctx)
}

func (s *Store) holdShared(ctx context.Context, fn func(context.Context) error) error {
	if s.opts.HoldShared != nil {
		return s.opts.HoldShared(ctx, fn)
	}
	return fn(ctx)
}

func (s *Store) persistUnder(ctx context.Context, widened []object.ID, opts shallow.ChangeOptions) error {
	if s.opts.PersistUnder != nil {
		return s.opts.PersistUnder(ctx, widened, opts)
	}
	if len(opts.Objects) > 0 {
		if err := s.store.Persist(ctx, opts.Objects...); err != nil {
			return err
		}
	}
	if opts.Persist != nil {
		if err := opts.Persist(ctx, s.store); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) loadState(ctx context.Context) (map[object.ID]object.ID, []object.ID, error) {
	if s.opts.State != nil {
		return s.opts.State(ctx)
	}
	var allHeld []object.ID
	if err := s.store.Each(ctx, func(id object.ID) error {
		allHeld = append(allHeld, id)
		return nil
	}); err != nil {
		return nil, nil, err
	}
	return nil, allHeld, nil
}

func (s *Store) isParentPromised(ctx context.Context, promisedMap map[object.ID]object.ID, id object.ID) (bool, error) {
	if promisedMap != nil {
		return promisedMap[id].IsSet(), nil
	}
	_, ok, err := promisor.IsPromised(ctx, s.store, id)
	return ok, err
}

// ChangeShallow performs a two-phase locked shallow boundary update on s.
func (s *Store) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	if err := shallow.AdmitChangeOptions(ctx, s.format, opts); err != nil {
		return shallow.ChangeResult{}, err
	}
	if s.store == nil {
		return shallow.ChangeResult{}, &object.CapabilityUnavailableError{Capability: "ShallowStore", Subject: s.path}
	}
	incoming := make(map[object.ID]object.Kind, len(opts.Objects))
	for _, obj := range opts.Objects {
		incoming[obj.ID()] = obj.Kind()
	}
	expected, replacement := object.NormalizeIDSet(opts.Expected), object.NormalizeIDSet(opts.Replacement)
	lockPath, sharedDir := s.path+".lock", filepath.Dir(s.path)
	var previousBoundary, retainedOld, widened []object.ID
	checkWidened := func(c context.Context, reason string) error {
		obs, err := s.readCurrent(c)
		if err == nil && !slices.Equal(obs, widened) {
			err = &shallow.ConflictError{Expected: widened, Actual: obs, Path: s.path, Reason: reason}
		}
		return err
	}
	mapTreeLockErr := func(err error) error {
		c := filetree.Classify(err)
		switch c.Kind {
		case filetree.KindNone:
			return nil
		case filetree.KindCanceled:
			return c.Cause
		case filetree.KindLockHeld:
			return &shallow.LockedError{Lock: cmp.Or(c.Path, lockPath)}
		case filetree.KindOutcomeUnknown:
			return &object.OutcomeUnknownError{
				Subject:         s.path,
				RenameCompleted: c.RenameCompleted,
				Cause:           cmp.Or(c.CombinedCause(), errors.New(err.Error())),
			}
		case filetree.KindOutsideRoot:
			return &object.StorageFailureError{Location: cmp.Or(c.Path, s.path), Cause: err}
		default:
			if c.CleanupErr != nil && c.PriorErr != nil {
				return &object.StorageFailureError{Location: cmp.Or(c.Path, s.path), Cause: c.CleanupErr, PriorCause: c.PriorErr}
			}
			return &object.StorageFailureError{Location: cmp.Or(c.Path, s.path), Cause: cmp.Or(c.CombinedCause(), errors.New(err.Error()))}
		}
	}
	mapLockErr := func(err error) error {
		c := lockfile.Classify(err)
		switch c.Kind {
		case lockfile.KindNone:
			return nil
		case lockfile.KindCanceled:
			return c.Cause
		case lockfile.KindLockHeld:
			return &shallow.LockedError{Lock: cmp.Or(c.Path, lockPath)}
		case lockfile.KindOutcomeUnknown:
			return &object.OutcomeUnknownError{Subject: s.path, RenameCompleted: c.RenameCompleted, Cause: c.CombinedCause()}
		default:
			if c.CleanupErr != nil && c.PriorErr != nil {
				return &object.StorageFailureError{Location: cmp.Or(c.Path, s.path), Cause: c.CleanupErr, PriorCause: c.PriorErr}
			}
			return &object.StorageFailureError{Location: cmp.Or(c.Path, s.path), Cause: c.CombinedCause()}
		}
	}
	runLockedWrite := func(prepare func(context.Context) ([]object.ID, error)) error {
		return s.holdExclusive(ctx, func(c context.Context) error {
			if s.tree != nil {
				fl, err := s.tree.LockFile(c, s.path, filetree.LockOptions{
					WriteOptions: filetree.WriteOptions{CreateParents: true},
					WaitBound:    s.opts.LockTimeout,
					CompanionPID: s.opts.CompanionPID,
				})
				if err != nil {
					return mapTreeLockErr(err)
				}
				defer func() { _ = fl.Rollback() }()
				target, err := prepare(c)
				if err != nil {
					return err
				} else if len(target) == 0 {
					if err := checkContext(c); err != nil {
						return err
					} else if rErr := s.tree.Remove(c, s.path); rErr != nil && !errors.Is(rErr, filetree.ErrNoEntry) && !errors.Is(rErr, os.ErrNotExist) {
						if filetree.Classify(rErr).RenameCompleted {
							s.setBoundary(target)
						}
						return mapTreeLockErr(rErr)
					}
					_ = fl.Rollback()
				} else {
					encoded, _ := shallow.FormatFile(s.format, target)
					if _, wErr := fl.Write(encoded); wErr != nil {
						return mapTreeLockErr(wErr)
					} else if err := checkContext(c); err != nil {
						return err
					} else if err := fl.Commit(); err != nil {
						if filetree.Classify(err).RenameCompleted {
							s.setBoundary(target)
						}
						return mapTreeLockErr(err)
					}
				}
				s.setBoundary(target)
				return nil
			}
			if err := fsio.EnsureDir(sharedDir, s.opts.SharedPerm); err != nil {
				return &object.StorageFailureError{Cause: err}
			}
			fl, err := lockfile.Acquire(c, s.path, lockfile.AcquireOptions{
				WaitBound:    s.opts.LockTimeout,
				Perm:         s.opts.SharedPerm,
				BaseMode:     0o644,
				CompanionPID: s.opts.CompanionPID,
			})
			if err != nil {
				return mapLockErr(err)
			}
			defer func() { _ = fl.Rollback() }()
			target, err := prepare(c)
			if err != nil {
				return err
			} else if len(target) == 0 {
				if err := checkContext(c); err != nil {
					return err
				} else if rErr := os.Remove(s.path); rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
					return &object.StorageFailureError{Cause: rErr}
				} else if err := fsio.SyncDir(sharedDir); err != nil {
					s.setBoundary(target)
					return &object.OutcomeUnknownError{Subject: s.path, RenameCompleted: true, Cause: err}
				}
				_ = fl.Rollback()
			} else {
				encoded, _ := shallow.FormatFile(s.format, target)
				if _, wErr := fl.Write(encoded); wErr != nil {
					return &object.StorageFailureError{Cause: wErr}
				} else if err := fl.Commit(c); err != nil {
					if lockfile.Classify(err).RenameCompleted {
						s.setBoundary(target)
					}
					return mapLockErr(err)
				}
			}
			s.setBoundary(target)
			return nil
		})
	}
	if err := runLockedWrite(func(lockCtx context.Context) ([]object.ID, error) {
		actualOld, err := s.readCurrent(lockCtx)
		if err != nil {
			return nil, err
		}
		s.setBoundary(actualOld)
		for _, id := range actualOld {
			if held, err := s.store.Has(lockCtx, id); err != nil {
				return nil, err
			} else if held {
				retainedOld = append(retainedOld, id)
			}
		}
		if !slices.Equal(actualOld, expected) && !slices.Equal(retainedOld, expected) {
			return nil, &shallow.ConflictError{Expected: expected, Actual: actualOld, Path: s.path, Reason: "expected shallow set does not match current shallow set"}
		}
		previousBoundary, widened = slices.Clone(actualOld), object.NormalizeIDSet(append(slices.Clone(retainedOld), replacement...))
		return widened, checkShallowReplacements(lockCtx, s.store, replacement, incoming, len(opts.Objects) == 0 && opts.Persist == nil)
	}); err != nil {
		return shallow.ChangeResult{}, err
	}
	if err := s.holdShared(ctx, func(lockCtx context.Context) error {
		if err := checkWidened(lockCtx, "shallow set modified concurrently before object persistence"); err != nil {
			return err
		}
		return s.persistUnder(lockCtx, widened, opts)
	}); err != nil {
		return shallow.ChangeResult{}, err
	}
	if err := runLockedWrite(func(lockCtx context.Context) ([]object.ID, error) {
		if err := checkWidened(lockCtx, "shallow set modified concurrently before narrowing"); err != nil {
			return nil, err
		}
		promisedMap, allHeld, err := s.loadState(lockCtx)
		if err := errors.Join(checkShallowReplacements(lockCtx, s.store, replacement, nil, true), err); err != nil {
			return nil, err
		}
		var localParents []object.ID
		for _, commitID := range object.NormalizeIDSet(append(allHeld, retainedOld...)) {
			obj, err := s.store.Object(lockCtx, commitID)
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) || (err == nil && obj.Kind() != object.KindCommit) {
				continue
			} else if err != nil {
				return nil, err
			}
			var links []object.Link
			if raw, rErr := object.ReadAll(lockCtx, obj); rErr != nil {
				return nil, rErr
			} else if links, err = object.ReadLinks(s.format, object.KindCommit, raw); err != nil {
				return nil, err
			}
			for _, link := range links {
				if link.ExpectedKind == object.KindCommit {
					if held, err := lookupShallowCommit(lockCtx, s.store, link.ID, commitID, "held commit parent is not a commit"); err != nil {
						return nil, err
					} else if held {
						localParents = append(localParents, link.ID)
					} else if !slices.Contains(replacement, commitID) {
						isProm, pErr := s.isParentPromised(lockCtx, promisedMap, link.ID)
						if pErr != nil {
							return nil, pErr
						}
						if !isProm {
							return nil, &shallow.InvalidChangeError{ID: link.ID, CommitID: commitID, Reason: "commit parent is neither held nor exempt under replacement shallow boundary"}
						}
					}
				}
			}
		}
		if len(localParents) > 0 && s.opts.SyncLocal != nil {
			return replacement, s.opts.SyncLocal(lockCtx, localParents)
		}
		return replacement, nil
	}); err != nil {
		return shallow.ChangeResult{}, err
	}
	return shallow.ChangeResult{Previous: previousBoundary, Boundary: replacement}, nil
}
