package credfile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/lockfile"
)

// DefaultLockTimeout is the default 1000ms lock acquisition wait bound.
const DefaultLockTimeout = 1000 * time.Millisecond

// Options configures [Open], [OpenAll], [OpenTree], and [OpenTrees] using plain
// scalar fields whose zero values mean `0` (no lock waiting) and `false`.
type Options struct {
	Name          string
	LockTimeout   time.Duration
	UnboundedWait bool
	CreateParents bool
}

// DefaultOptions returns standard `.git-credentials` store options with a
// 1000ms lock timeout.
func DefaultOptions() Options {
	return Options{
		Name:          "store",
		LockTimeout:   DefaultLockTimeout,
		CreateParents: true,
	}
}

func validateOptions(o Options) error {
	if !o.UnboundedWait && o.LockTimeout < 0 {
		return &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "LockTimeout",
			Reason: "LockTimeout cannot be negative unless UnboundedWait is true",
		}
	}
	return nil
}

func effectiveWaitBound(o Options) time.Duration {
	if o.UnboundedWait {
		return time.Duration(math.MaxInt64)
	}
	if o.LockTimeout <= 0 {
		return 0
	}
	return o.LockTimeout
}

// TreeTarget binds a confined [filetree.Tree] and relative file path for
// [OpenTrees].
type TreeTarget struct {
	Tree filetree.Tree
	Path string
}

type targetSlot struct {
	hostPath string
	tree     filetree.Tree
	relPath  string
	ownsTree bool
}

// Store implements [credential.Source] over one or more `.git-credentials`
// files in precedence order.
type Store struct {
	name string
	opts Options

	mu     sync.Mutex
	closed bool
	slots  []targetSlot
}

var _ credential.Source = (*Store)(nil)

// Open opens a single-file `.git-credentials` [Store] at `path`.
func Open(ctx context.Context, path string, opts Options) (*Store, error) {
	if ctx == nil {
		panic("credfile: nil context.Context in Open is misuse")
	}
	return OpenAll(ctx, []string{path}, opts)
}

// OpenTree opens a single-file `.git-credentials` [Store] at relative `path`
// inside `tree` without taking Close ownership of `tree`.
func OpenTree(ctx context.Context, tree filetree.Tree, path string, opts Options) (*Store, error) {
	if ctx == nil {
		panic("credfile: nil context.Context in OpenTree is misuse")
	}
	return OpenTrees(ctx, []TreeTarget{{Tree: tree, Path: path}}, opts)
}

// OpenAll opens a multi-file `.git-credentials` [Store] over `paths` in
// precedence order.
func OpenAll(ctx context.Context, paths []string, opts Options) (*Store, error) {
	if ctx == nil {
		panic("credfile: nil context.Context in OpenAll is misuse")
	}
	if err := validateOptions(opts); err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "paths",
			Reason: "at least one credential store file path is required",
		}
	}
	slots := make([]targetSlot, 0, len(paths))
	for _, raw := range paths {
		if raw == "" || strings.ContainsRune(raw, '\x00') {
			return nil, &credential.InvalidCredentialError{
				Phase:  credential.PhaseValidate,
				Field:  "path",
				Reason: "credential store file path is empty or contains NUL",
			}
		}
		cleaned := filepath.Clean(raw)
		base := filepath.Base(cleaned)
		if base == "." || base == ".." || base == string(filepath.Separator) {
			return nil, &credential.InvalidCredentialError{
				Phase:  credential.PhaseValidate,
				Field:  "path",
				Reason: "credential store path must name a file",
			}
		}
		slots = append(slots, targetSlot{
			hostPath: cleaned,
			relPath:  base,
		})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := opts.Name
	if name == "" {
		name = "store"
	}
	return &Store{
		name:  name,
		opts:  opts,
		slots: slots,
	}, nil
}

// OpenTrees opens a `.git-credentials` [Store] over caller-supplied
// [filetree.Tree] targets without taking `Close` ownership of the trees.
func OpenTrees(ctx context.Context, targets []TreeTarget, opts Options) (*Store, error) {
	if ctx == nil {
		panic("credfile: nil context.Context in OpenTrees is misuse")
	}
	if err := validateOptions(opts); err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "targets",
			Reason: "at least one TreeTarget is required",
		}
	}
	slots := make([]targetSlot, 0, len(targets))
	for _, t := range targets {
		if t.Tree == nil {
			return nil, &credential.InvalidCredentialError{
				Phase:  credential.PhaseValidate,
				Field:  "Tree",
				Reason: "nil filetree.Tree in TreeTarget",
			}
		}
		if _, pErr := filetree.ValidatePath(t.Path, false); pErr != nil {
			return nil, &credential.InvalidCredentialError{
				Phase:  credential.PhaseValidate,
				Field:  "Path",
				Reason: "invalid relative file path in TreeTarget",
			}
		}
		if _, lErr := filetree.ValidatePath(t.Path+".lock", false); lErr != nil {
			return nil, &credential.InvalidCredentialError{
				Phase:  credential.PhaseValidate,
				Field:  "Path",
				Reason: "invalid lockfile path for TreeTarget",
			}
		}
		slots = append(slots, targetSlot{
			tree:    t.Tree,
			relPath: t.Path,
		})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := opts.Name
	if name == "" {
		name = "store"
	}
	return &Store{
		name:  name,
		opts:  opts,
		slots: slices.Clone(slots),
	}, nil
}

// Name returns the store's diagnostic source name.
func (s *Store) Name() string {
	if s == nil {
		return "store"
	}
	return s.name
}

// String returns a diagnostic summary of s without exposing paths or contents.
func (s *Store) String() string {
	if s == nil {
		return "credfile.Store{<nil>}"
	}
	return fmt.Sprintf("credfile.Store{name=%q, files=%d}", s.name, len(s.slots))
}

// GoString returns [Store.String].
func (s *Store) GoString() string { return s.String() }

// Format implements [fmt.Formatter] without reflecting into internal state.
func (s *Store) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, s.String()) }

// Close releases any internally opened [filetree.Tree] handles.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var errs []error
	for i := range s.slots {
		if s.slots[i].ownsTree && s.slots[i].tree != nil {
			if err := s.slots[i].tree.Close(); err != nil {
				errs = append(errs, err)
			}
			s.slots[i].tree = nil
		}
	}
	return errors.Join(errs...)
}

// Get searches configured credential files in precedence order and returns the
// first matching entry.
func (s *Store) Get(ctx context.Context, req credential.Request) (credential.Credential, bool, error) {
	if ctx == nil {
		panic("credfile: nil context.Context in Store.Get is misuse")
	}
	if err := req.Validate(); err != nil {
		return credential.Credential{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return credential.Credential{}, false, err
	}
	if s == nil {
		return credential.Credential{}, false, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return credential.Credential{}, false, &credential.SourceFailedError{
			Destination: req.Destination,
			Phase:       credential.PhaseGet,
			Source:      s.name,
			Reason:      "credential file store is closed",
			Cause:       fs.ErrClosed,
		}
	}

	lookupDest := req.Destination.WithoutHTTPPath(req.UseHTTPPath)
	q := credential.StoreQuery{
		Protocol: lookupDest.Scheme(),
		Host:     lookupDest.HelperHost(),
		Path:     lookupDest.Path(),
		Username: req.Username,
	}

	for i := range s.slots {
		data, exists, rErr := s.readSlotBytesLocked(ctx, &s.slots[i], req.Destination)
		if rErr != nil {
			return credential.Credential{}, false, rErr
		}
		if !exists {
			continue
		}
		if entry, ok := credential.LookupStoreBytes(data, q); ok {
			cred, cErr := credential.NewBasic(
				lookupDest,
				entry.Username,
				entry.Password,
				credential.BasicOptions{},
			)
			if cErr != nil {
				return credential.Credential{}, false, cErr
			}
			return cred, true, nil
		}
	}
	return credential.Credential{}, false, nil
}

// ReportOutcome persists approved credentials (`store`) or removes rejected
// credentials (`erase`) under an owner-only `0600` lockfile.
func (s *Store) ReportOutcome(ctx context.Context, outcome credential.Outcome) error {
	if ctx == nil {
		panic("credfile: nil context.Context in Store.ReportOutcome is misuse")
	}
	if err := outcome.Validate(); err != nil {
		return err
	}
	phase := credential.PhaseApprove
	if outcome.Kind == credential.OutcomeRejected {
		phase = credential.PhaseReject
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return nil
	}

	dest := outcome.Destination
	if dest.IsZero() {
		dest = outcome.Credential.Destination()
	}
	storeDest := dest.WithoutHTTPPath(outcome.UseHTTPPath)
	cred := outcome.Credential
	waitBound := effectiveWaitBound(s.opts)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return &credential.SourceFailedError{
			Destination: dest,
			Phase:       phase,
			Source:      s.name,
			Reason:      "credential file store is closed",
			Cause:       fs.ErrClosed,
		}
	}

	switch outcome.Kind {
	case credential.OutcomeApproved:
		if cred.Ephemeral() {
			return nil
		}
		entry := credential.StoreEntry{
			Protocol: storeDest.Scheme(),
			Host:     storeDest.HelperHost(),
			Path:     storeDest.Path(),
			Username: cred.Username(),
			Password: cred.Password(),
		}
		if entry.Protocol == "" || (entry.Host == "" && entry.Path == "") || entry.Username == "" || entry.Password == "" {
			return nil
		}
		targetIdx := 0
		for i := range s.slots {
			exists, eErr := s.slotExistsLocked(ctx, &s.slots[i])
			if eErr != nil {
				return classifyWriteError(s.name, credential.PhaseApprove, dest, waitBound, eErr, cred.Secrets()...)
			}
			if exists {
				targetIdx = i
				break
			}
		}
		return s.rewriteSlotLocked(ctx, &s.slots[targetIdx], credential.PhaseApprove, dest, cred.Secrets(), func(existing []byte) ([]byte, bool, error) {
			return credential.StoreInBytes(existing, entry)
		})

	case credential.OutcomeRejected:
		q := credential.StoreQuery{
			Protocol: storeDest.Scheme(),
			Host:     storeDest.HelperHost(),
			Path:     storeDest.Path(),
			Username: cred.Username(),
			Password: cred.Password(),
		}
		if q.IsBlank() {
			return nil
		}
		for i := range s.slots {
			exists, eErr := s.slotExistsLocked(ctx, &s.slots[i])
			if eErr != nil {
				return classifyWriteError(s.name, credential.PhaseReject, dest, waitBound, eErr, cred.Secrets()...)
			}
			if !exists {
				continue
			}
			if err := s.rewriteSlotLocked(ctx, &s.slots[i], credential.PhaseReject, dest, cred.Secrets(), func(existing []byte) ([]byte, bool, error) {
				next, _ := credential.EraseFromBytes(existing, q)
				// Existing files are rewritten under lock even when 0 lines matched.
				return next, true, nil
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) ensureSlotTreeLocked(slot *targetSlot, createRoot bool) (filetree.Tree, error) {
	if slot.tree != nil {
		return slot.tree, nil
	}
	dir := filepath.Dir(slot.hostPath)
	tr, err := filetree.OpenOS(dir, filetree.OSOptions{
		CreateRoot: createRoot,
	})
	if err != nil {
		return nil, err
	}
	slot.tree = tr
	slot.ownsTree = true
	return tr, nil
}

func (s *Store) slotExistsLocked(ctx context.Context, slot *targetSlot) (bool, error) {
	if slot.hostPath != "" {
		_, err := os.Lstat(slot.hostPath)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return false, nil
		}
		return false, err
	}
	_, err := slot.tree.Lstat(ctx, slot.relPath)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return false, nil
	}
	return false, err
}

func (s *Store) readSlotBytesLocked(ctx context.Context, slot *targetSlot, dest credential.Destination) ([]byte, bool, error) {
	tr, err := s.ensureSlotTreeLocked(slot, false)
	if err != nil {
		missing, cErr := classifyReadError(s.name, dest, err)
		if missing {
			return nil, false, nil
		}
		return nil, false, cErr
	}
	data, rErr := tr.ReadFile(ctx, slot.relPath)
	if rErr != nil {
		missing, cErr := classifyReadError(s.name, dest, rErr)
		if missing {
			return nil, false, nil
		}
		return nil, false, cErr
	}
	return data, true, nil
}

func (s *Store) readSlotBytesUnderLock(
	ctx context.Context,
	slot *targetSlot,
	phase credential.Phase,
	dest credential.Destination,
	waitBound time.Duration,
	secrets []string,
) ([]byte, error) {
	tr, err := s.ensureSlotTreeLocked(slot, false)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, classifyWriteError(s.name, phase, dest, waitBound, err, secrets...)
	}
	data, rErr := tr.ReadFile(ctx, slot.relPath)
	if rErr != nil {
		if errors.Is(rErr, filetree.ErrNoEntry) || errors.Is(rErr, os.ErrNotExist) {
			return nil, nil
		}
		return nil, classifyWriteError(s.name, phase, dest, waitBound, rErr, secrets...)
	}
	return data, nil
}

func (s *Store) rewriteSlotLocked(
	ctx context.Context,
	slot *targetSlot,
	phase credential.Phase,
	dest credential.Destination,
	secrets []string,
	transform func(existing []byte) (next []byte, write bool, err error),
) (retErr error) {
	waitBound := effectiveWaitBound(s.opts)

	if slot.hostPath != "" {
		fl, err := lockfile.Acquire(ctx, slot.hostPath, lockfile.AcquireOptions{
			WaitBound:     waitBound,
			BaseMode:      0o600,
			CreateParents: s.opts.CreateParents,
		})
		if err != nil {
			return classifyWriteError(s.name, phase, dest, waitBound, err, secrets...)
		}
		committed := false
		defer func() {
			if !committed {
				if rbErr := fl.Rollback(); rbErr != nil && !errors.Is(rbErr, os.ErrNotExist) && retErr == nil {
					retErr = classifyWriteError(s.name, phase, dest, waitBound, rbErr, secrets...)
				}
			}
		}()

		existing, rErr := s.readSlotBytesUnderLock(ctx, slot, phase, dest, waitBound, secrets)
		if rErr != nil {
			return rErr
		}
		next, write, tErr := transform(existing)
		if tErr != nil {
			return tErr
		}
		if !write {
			return nil
		}
		if _, wErr := fl.Write(next); wErr != nil {
			return classifyWriteError(s.name, phase, dest, waitBound, wErr, secrets...)
		}
		if cErr := fl.Commit(ctx); cErr != nil {
			return classifyWriteError(s.name, phase, dest, waitBound, cErr, secrets...)
		}
		committed = true
		return nil
	}

	// Confined `filetree.Tree` path (`OpenTree` / `OpenTrees`).
	fl, err := slot.tree.LockFile(ctx, slot.relPath, filetree.LockOptions{
		WriteOptions: filetree.WriteOptions{
			OwnerOnly:     true,
			CreateParents: s.opts.CreateParents,
		},
		WaitBound: waitBound,
	})
	if err != nil {
		return classifyWriteError(s.name, phase, dest, waitBound, err, secrets...)
	}
	committed := false
	defer func() {
		if !committed {
			if rbErr := fl.Rollback(); rbErr != nil && !errors.Is(rbErr, os.ErrNotExist) && !errors.Is(rbErr, filetree.ErrNoEntry) && retErr == nil {
				retErr = classifyWriteError(s.name, phase, dest, waitBound, rbErr, secrets...)
			}
		}
	}()

	existing, rErr := s.readSlotBytesUnderLock(ctx, slot, phase, dest, waitBound, secrets)
	if rErr != nil {
		return rErr
	}
	next, write, tErr := transform(existing)
	if tErr != nil {
		return tErr
	}
	if !write {
		return nil
	}
	if _, wErr := fl.Write(next); wErr != nil {
		return classifyWriteError(s.name, phase, dest, waitBound, wErr, secrets...)
	}
	if cErr := fl.Commit(); cErr != nil {
		return classifyWriteError(s.name, phase, dest, waitBound, cErr, secrets...)
	}
	committed = true
	return nil
}
