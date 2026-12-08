package worktree

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
)

// MaxPathComponentBytes is the maximum byte length (4096) of a single path
// component admitted in worktree and export operations.
const MaxPathComponentBytes = 4096

// Options configures a [Worktree] opened via [OpenWithOptions].
//
// Zero-value scalar fields carry literal false/empty semantics (no HeadRef,
// unlocked, reachable); when State is nil, [OpenWithOptions] allocates an
// in-memory [MemStateStore], and when Coordination is nil, [OpenWithOptions]
// allocates a fresh [Coordination] handle. [DefaultOptions] supplies standard
// Git defaults (`HeadRef: "HEAD"`).
type Options struct {
	ID            string
	Path          string
	HeadRef       reference.Name
	Locked        bool
	LockReason    string
	Unreachable   bool
	State         StateSource
	Coordination  *Coordination
	Ignore        Ignore
	Filter        Filter
	PathValidator index.EntryValidator
}

// DefaultOptions returns standard worktree options with HeadRef set to "HEAD".
func DefaultOptions() Options {
	return Options{
		HeadRef: reference.MustNewName("HEAD"),
	}
}

// IsRootReferenceSyntax reports whether raw is non-empty and consists solely of
// ASCII uppercase letters, '-', and '_'.
func IsRootReferenceSyntax(raw string) bool {
	if raw == "" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c < 'A' || c > 'Z') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// IsPrivateReference reports whether raw routes to a worktree's private
// reference store rather than a shared repository reference store.
func IsPrivateReference(raw string) bool {
	return IsRootReferenceSyntax(raw) ||
		strings.HasPrefix(raw, "refs/worktree/") ||
		strings.HasPrefix(raw, "refs/bisect/") ||
		strings.HasPrefix(raw, "refs/rewritten/")
}

// DefaultPrivateReferenceMatcher returns the standard per-worktree private
// reference matcher routing root uppercase names (`HEAD`, `ORIG_HEAD`, etc.)
// and `refs/worktree/*`, `refs/bisect/*`, and `refs/rewritten/*` to a
// worktree's private store.
func DefaultPrivateReferenceMatcher() pattern.Matcher {
	return pattern.Func(IsPrivateReference)
}

// TreeSessionOptions configures an isolated filesystem-free [Worktree] and
// [*TreeWorkspace] opened via [OpenTreeSession].
//
// Zero-value PrivateNames routes only the worktree's effective HeadRef (`"HEAD"`
// when Worktree.HeadRef is unset) to privateRefs; [DefaultTreeSessionOptions]
// supplies [DefaultPrivateReferenceMatcher] and [DefaultOptions]. At most one
// of Branch (symbolic HEAD) or Commit (detached HEAD) may be set.
type TreeSessionOptions struct {
	Branch       reference.Name
	Commit       object.ID
	PrivateNames pattern.Matcher
	Worktree     Options
}

// DefaultTreeSessionOptions returns standard [TreeSessionOptions] initialized
// with [DefaultPrivateReferenceMatcher] and [DefaultOptions].
func DefaultTreeSessionOptions() TreeSessionOptions {
	return TreeSessionOptions{
		PrivateNames: DefaultPrivateReferenceMatcher(),
		Worktree:     DefaultOptions(),
	}
}

// OpenTreeSession opens an isolated filesystem-free [*Worktree] and
// [*TreeWorkspace] over objs, partitioning sharedRefs and privateRefs via
// [github.com/greatliontech/git-go/reference/partition], initializing HEAD from
// opts.Branch or opts.Commit when set, and seeding idx via
// [index.Index.LoadTree] from the resolved commit tree.
func OpenTreeSession(
	ctx context.Context,
	objs object.Store,
	sharedRefs reference.Store,
	privateRefs reference.Store,
	idx index.Store,
	opts TreeSessionOptions,
) (*Worktree, *TreeWorkspace, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in OpenTreeSession is misuse")
	}
	if objs == nil {
		return nil, nil, &object.CapabilityUnavailableError{
			Capability: "object.Store",
			Subject:    "worktree.OpenTreeSession",
		}
	}
	if sharedRefs == nil {
		return nil, nil, &reference.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "worktree.OpenTreeSession",
		}
	}
	if privateRefs == nil {
		return nil, nil, &reference.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "worktree.OpenTreeSession",
		}
	}
	if idx == nil {
		return nil, nil, &object.CapabilityUnavailableError{
			Capability: "index.Store",
			Subject:    "worktree.OpenTreeSession",
		}
	}
	format := objs.Format()
	if !format.Valid() {
		return nil, nil, &object.InvalidIDError{Format: format}
	}
	for _, rf := range []object.Format{sharedRefs.Format(), privateRefs.Format(), idx.Format()} {
		if !rf.Valid() {
			return nil, nil, &object.InvalidIDError{Format: rf}
		}
		if rf != format {
			return nil, nil, &object.FormatMismatchError{Expected: format, Actual: rf}
		}
	}
	if reference.SameUnderlyingStore(sharedRefs, privateRefs) {
		return nil, nil, &InvalidOptionsError{
			Option: "privateRefs",
			Reason: "privateRefs must be distinct from sharedRefs",
		}
	}
	if !opts.Branch.IsZero() && opts.Commit.IsSet() {
		return nil, nil, &InvalidOptionsError{
			Option: "Branch",
			Reason: "Branch and Commit are mutually exclusive in TreeSessionOptions",
		}
	}
	if !opts.Branch.IsZero() {
		if _, err := reference.NewName(opts.Branch.String()); err != nil {
			return nil, nil, err
		}
	}
	if opts.Commit.IsSet() {
		if opts.Commit.IsNull() {
			return nil, nil, &InvalidOptionsError{
				Option: "Commit",
				Value:  opts.Commit.String(),
				Reason: "Commit cannot be the zero object ID",
			}
		}
		if opts.Commit.Format() != format {
			return nil, nil, &object.FormatMismatchError{
				Expected: format,
				Actual:   opts.Commit.Format(),
				ID:       opts.Commit,
			}
		}
	}
	wtOpts := opts.Worktree
	if wtOpts.HeadRef.IsZero() {
		wtOpts.HeadRef = reference.MustNewName("HEAD")
	} else if _, err := reference.NewName(wtOpts.HeadRef.String()); err != nil {
		return nil, nil, err
	}
	if !opts.Branch.IsZero() && opts.Branch == wtOpts.HeadRef {
		return nil, nil, &InvalidOptionsError{
			Option: "Branch",
			Value:  opts.Branch.String(),
			Reason: "Branch cannot equal HeadRef",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	headNameStr := wtOpts.HeadRef.String()
	privNames := opts.PrivateNames
	if fn, ok := privNames.(pattern.Func); ok && fn == nil {
		privNames = nil
	}
	if privNames == nil {
		privNames = pattern.Func(func(raw string) bool { return raw == headNameStr })
	} else {
		baseMatcher := privNames
		privNames = pattern.Func(func(raw string) bool {
			return raw == headNameStr || baseMatcher.Match(raw)
		})
	}
	partRefs := partition.New(sharedRefs, partition.Options{
		Private:      privateRefs,
		PrivateNames: privNames,
		Validator:    reference.ValidatorOf(sharedRefs),
	})

	loadCommitTree := func(cid object.ID) (object.Tree, error) {
		obj, err := objs.Object(ctx, cid)
		if err != nil {
			return nil, err
		}
		c, ok := obj.(object.Commit)
		if !ok {
			return nil, &object.UnexpectedObjectTypeError{
				ID:       cid,
				Expected: object.KindCommit,
				Actual:   obj.Kind(),
			}
		}
		t, err := c.Tree(ctx)
		if err != nil {
			return nil, err
		}
		return bindTree(t, objs), nil
	}

	var (
		baseTree  object.Tree
		headBatch *reference.Batch
	)
	switch {
	case !opts.Branch.IsZero():
		if res, rErr := reference.Resolve(ctx, partRefs, opts.Branch); rErr == nil && !res.Unborn && res.ID.IsSet() {
			t, tErr := loadCommitTree(res.ID)
			if tErr != nil {
				return nil, nil, tErr
			}
			baseTree = t
		} else if rErr != nil && !errors.Is(rErr, reference.ErrNotExist) {
			return nil, nil, rErr
		}
		headBatch = &reference.Batch{
			SkipObjectCheck: true,
			Updates: []reference.Update{{
				Name:    wtOpts.HeadRef,
				Old:     reference.ExpectAny(),
				New:     reference.SetSymbolic(opts.Branch),
				NoDeref: true,
			}},
		}

	case opts.Commit.IsSet():
		t, tErr := loadCommitTree(opts.Commit)
		if tErr != nil {
			return nil, nil, tErr
		}
		baseTree = t
		headBatch = &reference.Batch{
			Updates: []reference.Update{{
				Name:    wtOpts.HeadRef,
				Old:     reference.ExpectAny(),
				New:     reference.SetDirect(opts.Commit),
				NoDeref: true,
			}},
		}

	default:
		if res, rErr := reference.Resolve(ctx, partRefs, wtOpts.HeadRef); rErr == nil && !res.Unborn && res.ID.IsSet() {
			t, tErr := loadCommitTree(res.ID)
			if tErr != nil {
				return nil, nil, tErr
			}
			baseTree = t
		} else if rErr != nil && !errors.Is(rErr, reference.ErrNotExist) {
			return nil, nil, rErr
		}
	}

	seededIdx := index.New(format)
	validator := normEntryValidator(wtOpts.PathValidator)
	if validator == nil {
		if vp, ok := index.UnwrapAs[index.ValidatorProvider](idx); ok {
			validator = normEntryValidator(vp.Validator())
		}
	}
	if validator != nil {
		seededIdx.SetValidator(validator)
	}
	if baseTree != nil {
		if err := seededIdx.LoadTree(ctx, baseTree); err != nil {
			return nil, nil, err
		}
	}
	ws, err := NewTreeWorkspace(format, baseTree, objs)
	if err != nil {
		return nil, nil, err
	}

	lease, err := idx.LockIndex(ctx, 0)
	if err != nil {
		return nil, nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = lease.Rollback()
		}
	}()
	if headBatch != nil {
		if _, err := partRefs.Update(ctx, *headBatch); err != nil {
			return nil, nil, err
		}
	}
	if _, err := lease.Commit(ctx, seededIdx); err != nil {
		return nil, nil, err
	}
	committed = true

	wt, err := OpenWithOptions(objs, partRefs, ws, idx, wtOpts)
	if err != nil {
		return nil, nil, err
	}
	return wt, ws, nil
}

// Worktree composes a [Workspace], an [index.Store], a reference view
// ([reference.Store]), and an operation state ([StateSource] / [StateStore])
// over an [object.Store].
type Worktree struct {
	format        object.Format
	id            string
	path          string
	headRef       reference.Name
	locked        bool
	lockReason    string
	unreachable   bool
	objs          object.Store
	refs          reference.Store
	ws            Workspace
	indexStore    index.Store
	state         StateSource
	coord         *Coordination
	ignore        Ignore
	filter        Filter
	pathValidator index.EntryValidator
}

// Open constructs a [Worktree] with [DefaultOptions] (`HeadRef: "HEAD"`).
func Open(objs object.Store, refs reference.Store, ws Workspace, idx index.Store) (*Worktree, error) {
	return OpenWithOptions(objs, refs, ws, idx, DefaultOptions())
}

// OpenWithOptions constructs a [Worktree] with explicit [Options], verifying
// store presence, hash-format agreement across all parts, and HeadRef framing
// without modifying any file, index entry, or stat fingerprint.
func OpenWithOptions(objs object.Store, refs reference.Store, ws Workspace, idx index.Store, opts Options) (*Worktree, error) {
	if objs == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Store",
			Subject:    "worktree.Open",
		}
	}
	if refs == nil {
		return nil, &reference.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "worktree.Open",
		}
	}
	format := objs.Format()
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	refFormat := refs.Format()
	if !refFormat.Valid() {
		return nil, &object.InvalidIDError{Format: refFormat}
	}
	if refFormat != format {
		return nil, &object.FormatMismatchError{
			Expected: format,
			Actual:   refFormat,
		}
	}
	if ws != nil {
		if wf, ok := UnwrapWorkspaceAs[object.Formatter](ws); ok {
			wsFormat := wf.Format()
			if !wsFormat.Valid() {
				return nil, &object.InvalidIDError{Format: wsFormat}
			}
			if wsFormat != format {
				return nil, &object.FormatMismatchError{
					Expected: format,
					Actual:   wsFormat,
				}
			}
		}
	}
	if idx != nil {
		idxStoreFormat := idx.Format()
		if !idxStoreFormat.Valid() {
			return nil, &object.InvalidIDError{Format: idxStoreFormat}
		}
		if idxStoreFormat != format {
			return nil, &object.FormatMismatchError{
				Expected: format,
				Actual:   idxStoreFormat,
			}
		}
	}
	if !opts.HeadRef.IsZero() {
		if _, err := reference.NewName(opts.HeadRef.String()); err != nil {
			return nil, err
		}
	}

	lockReason := ""
	if opts.Locked {
		lockReason = opts.LockReason
	}
	state := opts.State
	if state == nil {
		state = NewMemStateStore()
	}
	coord := opts.Coordination
	if coord == nil {
		coord = NewCoordination()
	}
	return &Worktree{
		format:        format,
		id:            opts.ID,
		path:          opts.Path,
		headRef:       opts.HeadRef,
		locked:        opts.Locked,
		lockReason:    lockReason,
		unreachable:   opts.Unreachable,
		objs:          objs,
		refs:          refs,
		ws:            ws,
		indexStore:    idx,
		state:         state,
		coord:         coord,
		ignore:        opts.Ignore,
		filter:        opts.Filter,
		pathValidator: normEntryValidator(opts.PathValidator),
	}, nil
}

func normEntryValidator(v index.EntryValidator) index.EntryValidator {
	if fn, ok := v.(index.EntryValidatorFunc); ok && fn == nil {
		return nil
	}
	return v
}

// CheckWorktreePath validates a slash-separated relative worktree path against
// structural path-safety invariants (non-empty, no NUL byte, no leading or
// trailing '/', no empty '//' segment, no '.' or '..' segment, and no segment
// exceeding [MaxPathComponentBytes]) plus validator when non-nil, returning
// [*UnsafePathError] on any violation.
func CheckWorktreePath(path string, mode object.Mode, validator index.EntryValidator) error {
	if path == "" {
		return &UnsafePathError{Path: path, Rule: "empty-path"}
	}
	if strings.IndexByte(path, 0) >= 0 {
		return &UnsafePathError{Path: path, Rule: "nul-byte"}
	}
	if strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return &UnsafePathError{Path: path, Rule: "slash-boundary"}
	}
	for rest := path; ; {
		var seg string
		slash := strings.IndexByte(rest, '/')
		if slash == 0 {
			return &UnsafePathError{Path: path, Rule: "empty-component"}
		}
		if slash > 0 {
			seg, rest = rest[:slash], rest[slash+1:]
		} else {
			seg = rest
		}
		switch seg {
		case ".":
			return &UnsafePathError{Path: path, Rule: "dot-component"}
		case "..":
			return &UnsafePathError{Path: path, Rule: "dotdot-component"}
		}
		if len(seg) > MaxPathComponentBytes {
			return &UnsafePathError{Path: path, Rule: "component-too-long"}
		}
		if slash < 0 {
			break
		}
	}
	validator = normEntryValidator(validator)
	if validator != nil {
		checkMode := mode
		if checkMode == 0 {
			checkMode = object.ModeRegular
		}
		if err := validator.ValidateEntry(path, checkMode, index.StageMerged); err != nil {
			return &UnsafePathError{
				Path:  path,
				Rule:  err.Error(),
				Cause: err,
			}
		}
	}
	return nil
}

// Format returns the hash algorithm shared by the worktree's parts.
func (w *Worktree) Format() object.Format { return w.format }

// ID returns the worktree's registration identifier (empty for main or
// unregistered standalone worktrees).
func (w *Worktree) ID() string { return w.id }

// Path returns the configured root path of the worktree's storage, if any.
func (w *Worktree) Path() string { return w.path }

// HeadRef returns the worktree's configured HEAD reference name (for example
// "HEAD", or "" when unset).
func (w *Worktree) HeadRef() reference.Name { return w.headRef }

// Locked reports whether the worktree is locked and the recorded lock reason.
func (w *Worktree) Locked() (bool, string) {
	if !w.locked {
		return false, ""
	}
	return true, w.lockReason
}

// Reachable reports whether the worktree's workspace storage could be reached.
func (w *Worktree) Reachable() bool { return !w.unreachable }

// Objects returns the worktree's [object.Store].
func (w *Worktree) Objects() object.Store { return w.objs }

// References returns the worktree's reference view ([reference.Store]: the
// repository's own view for the main worktree or a per-worktree partitioned
// view for a linked worktree).
func (w *Worktree) References() reference.Store { return w.refs }

// Workspace returns the worktree's [Workspace], or nil when workspace storage
// is unavailable.
func (w *Worktree) Workspace() Workspace { return w.ws }

// IndexStore returns the optional backing [index.Store] configured on w.
func (w *Worktree) IndexStore() index.Store { return w.indexStore }

// StateSource returns the [StateSource] configured on w (defaulting to an
// in-memory [MemStateStore] when [Options.State] was omitted).
func (w *Worktree) StateSource() StateSource { return w.state }

// Coordination returns the in-process [Coordination] handle governing w's
// operation exclusion and transient recovery frames.
func (w *Worktree) Coordination() *Coordination { return w.coord }

// Ignore returns the optional [Ignore] evaluator configured on w.
func (w *Worktree) Ignore() Ignore { return w.ignore }

// Filter returns the optional content [Filter] configured on w.
func (w *Worktree) Filter() Filter { return w.filter }

// PathValidator returns the effective [index.EntryValidator] configured on w or
// discovered from w's [index.Store].
func (w *Worktree) PathValidator() index.EntryValidator {
	if w.pathValidator != nil {
		return w.pathValidator
	}
	if w.indexStore != nil {
		if vp, ok := index.UnwrapAs[index.ValidatorProvider](w.indexStore); ok {
			return normEntryValidator(vp.Validator())
		}
	}
	return nil
}

func (w *Worktree) effectiveHeadRef() reference.Name {
	if !w.headRef.IsZero() {
		return w.headRef
	}
	return reference.MustNewName("HEAD")
}

type heldOpEntry struct {
	coord  *Coordination
	active *atomic.Bool
}

type heldOpContextKey struct{}

func (w *Worktree) isHeldInContext(ctx context.Context) bool {
	if ctx == nil || w == nil || w.coord == nil {
		return false
	}
	entries, _ := ctx.Value(heldOpContextKey{}).([]heldOpEntry)
	for _, ent := range entries {
		if ent.coord == w.coord && ent.active != nil && ent.active.Load() {
			return true
		}
	}
	return false
}

// HoldOperation acquires w's worktree operation exclusion up to waitBound and
// returns a derived [context.Context] under which nested operations on w reuse
// the held exclusion without recursively reacquiring it, alongside an
// idempotent release callback.
func (w *Worktree) HoldOperation(ctx context.Context, waitBound time.Duration) (context.Context, func(), error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.HoldOperation is misuse")
	}
	if w == nil {
		return nil, nil, &InvalidOptionsError{
			Option: "Worktree",
			Reason: "nil *worktree.Worktree",
		}
	}
	if waitBound < 0 {
		return nil, nil, &InvalidOptionsError{
			Option: "LockWaitBound",
			Reason: "LockWaitBound must not be negative",
		}
	}
	if w.isHeldInContext(ctx) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		return ctx, func() {}, nil
	}
	rawRelease, err := w.acquireOpLock(ctx, waitBound)
	if err != nil {
		return nil, nil, err
	}
	active := &atomic.Bool{}
	active.Store(true)
	prev, _ := ctx.Value(heldOpContextKey{}).([]heldOpEntry)
	next := make([]heldOpEntry, 0, len(prev)+1)
	next = append(next, prev...)
	next = append(next, heldOpEntry{coord: w.coord, active: active})
	heldCtx := context.WithValue(ctx, heldOpContextKey{}, next)

	var once sync.Once
	return heldCtx, func() {
		once.Do(func() {
			active.Store(false)
			rawRelease()
		})
	}, nil
}

func (w *Worktree) acquireOpLock(ctx context.Context, waitBound time.Duration) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if w.isHeldInContext(ctx) {
		return func() {}, nil
	}
	select {
	case <-w.coord.opCh:
		if err := ctx.Err(); err != nil {
			w.coord.opCh <- struct{}{}
			return nil, err
		}
		var once sync.Once
		return func() {
			once.Do(func() {
				w.coord.opCh <- struct{}{}
			})
		}, nil
	default:
	}
	if waitBound <= 0 {
		return nil, &index.LockHeldError{Path: "worktree-operation"}
	}
	timer := time.NewTimer(waitBound)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, &index.LockHeldError{Path: "worktree-operation"}
	case <-w.coord.opCh:
		var once sync.Once
		return func() {
			once.Do(func() {
				w.coord.opCh <- struct{}{}
			})
		}, nil
	}
}

// OpenWritableStateTree opens w's writable administrative state tree via w's
// configured [StateStore] ([statefiles.WritableStateTreeOpener]), failing with
// [*object.CapabilityUnavailableError] when w was configured with a read-only
// [StateSource].
func (w *Worktree) OpenWritableStateTree(ctx context.Context) (statefiles.WritableStateTree, io.Closer, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.OpenWritableStateTree is misuse")
	}
	if w == nil {
		return nil, nil, &InvalidOptionsError{
			Option: "Worktree",
			Reason: "nil *worktree.Worktree",
		}
	}
	tree, closer, _, err := w.openWritableState(ctx)
	return tree, closer, err
}

func (w *Worktree) openWritableState(ctx context.Context) (statefiles.WritableStateTree, io.Closer, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	if w.state != nil {
		if opener, ok := w.state.(statefiles.WritableStateTreeOpener); ok {
			tree, closer, err := opener.OpenWritableStateTree(ctx)
			if err != nil {
				if errors.Is(err, statefiles.ErrNoEntry) {
					return nil, nil, false, &WorkspaceError{Kind: ErrStorageFailure, Op: "open-state", Cause: err}
				}
				return nil, nil, false, translateNativeStateErr(err, "open-state")
			}
			if closer == nil {
				closer = nopCloser{}
			}
			return tree, closer, true, nil
		}
	}
	return nil, nil, false, &object.CapabilityUnavailableError{
		Capability: "worktree.StateStore",
		Subject:    "worktree",
	}
}

func (w *Worktree) requireWritableState(ctx context.Context) error {
	_, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return err
	}
	if closer != nil {
		_ = closer.Close()
	}
	return nil
}

func (w *Worktree) readNativeState(ctx context.Context) (statefiles.State, bool, error) {
	if w.state != nil {
		if opener, ok := w.state.(statefiles.WritableStateTreeOpener); ok {
			tree, closer, err := opener.OpenWritableStateTree(ctx)
			if err != nil {
				if errors.Is(err, statefiles.ErrNoEntry) {
					st, rErr := statefiles.ReadNative(ctx, &memWritableStateTree{}, w.refs, statefiles.ReadOptions{Format: w.format})
					if rErr != nil {
						return statefiles.State{}, false, translateNativeStateReadErr(rErr)
					}
					return st, false, nil
				}
				return statefiles.State{}, false, translateNativeStateReadErr(err)
			}
			if closer != nil {
				defer func() { _ = closer.Close() }()
			}
			st, rErr := statefiles.ReadNative(ctx, tree, w.refs, statefiles.ReadOptions{Format: w.format})
			if rErr != nil {
				return statefiles.State{}, true, translateNativeStateReadErr(rErr)
			}
			return st, true, nil
		}
		sum, err := w.state.ReadState(ctx)
		if err != nil {
			return statefiles.State{}, false, err
		}
		if sum.Native != nil {
			return *sum.Native.Clone(), false, nil
		}
	}
	return statefiles.State{}, false, nil
}

func (w *Worktree) withdrawRetiredStashFrameLocked(ctx context.Context) error {
	w.coord.frameMu.Lock()
	sf := w.coord.stashFrame
	activeTr := w.coord.activeTransition
	w.coord.frameMu.Unlock()
	if sf == nil || activeTr != nil {
		return nil
	}
	idx, err := w.Index(ctx)
	if err != nil {
		return err
	}
	if stashFrameIsLive(sf, idx) {
		return nil
	}
	// Clean up or restore AUTO_MERGE if sf installed one and it has not been
	// natively replaced or removed.
	if sf.InstalledAutoMerge.IsSet() {
		curAuto, natSt, nErr := w.readAutoMergeLocked(ctx)
		if nErr != nil {
			return nErr
		}
		if curAuto == sf.InstalledAutoMerge {
			enclosingRemains := sf.PriorAutoMerge.IsSet() && natSt.InProgress()
			wOpts := statefiles.WriteOptions{Format: w.format}
			if enclosingRemains {
				if err := statefiles.SetRootRef(WithOwnUpdate(ctx, w), w.refs, "AUTO_MERGE", sf.PriorAutoMerge, wOpts); err != nil {
					return err
				}
			} else {
				if err := statefiles.DeleteRootRef(WithOwnUpdate(ctx, w), w.refs, "AUTO_MERGE"); err != nil {
					return err
				}
			}
		}
	}
	w.coord.frameMu.Lock()
	if w.coord.stashFrame == sf {
		w.coord.stashFrame = nil
	}
	w.coord.frameMu.Unlock()
	return nil
}

func (w *Worktree) readAutoMergeLocked(ctx context.Context) (object.ID, statefiles.State, error) {
	natSt, _, err := w.readNativeState(ctx)
	if err != nil {
		return object.ID{}, statefiles.State{}, err
	}
	curAuto := natSt.AutoMerge
	if !curAuto.IsSet() {
		if rawRefs := reference.RawView(w.refs); rawRefs != nil {
			if curVal, lErr := rawRefs.Lookup(ctx, reference.MustNewName("AUTO_MERGE")); lErr == nil && curVal.IsDirect() {
				curAuto = curVal.TargetID()
			}
		}
	}
	return curAuto, natSt, nil
}

// Index returns an independent [*index.Index] snapshot for w without mutating
// any storage file, index entry, or stat fingerprint.
func (w *Worktree) Index(ctx context.Context) (*index.Index, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Index is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if w.indexStore != nil {
		snap, err := w.indexStore.ReadIndex(ctx)
		if err != nil {
			return nil, err
		}
		if snap.Index != nil {
			if snap.Index.Format() != w.format {
				return nil, &object.FormatMismatchError{
					Expected: w.format,
					Actual:   snap.Index.Format(),
				}
			}
			return snap.Index.Clone(), nil
		}
	}
	return index.New(w.format), nil
}

// OperationState reads and returns a defensive copy of w's active
// [OperationSummary] without modifying storage.
func (w *Worktree) OperationState(ctx context.Context) (OperationSummary, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.OperationState is misuse")
	}
	if err := ctx.Err(); err != nil {
		return OperationSummary{}, err
	}

	var out OperationSummary
	if w.state != nil {
		st, err := ReadStateSource(ctx, w.state, w.refs, w.format)
		if err != nil {
			return OperationSummary{}, err
		}
		out = st.Clone()
	}

	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	sf := w.coord.stashFrame.Clone()
	var seqStartIdx *index.Index
	if w.coord.sequenceStartIndex != nil {
		seqStartIdx = w.coord.sequenceStartIndex.Clone()
	}
	seqImgs := make([]SavedPathState, 0, len(w.coord.sequenceImages))
	for _, img := range w.coord.sequenceImages {
		seqImgs = append(seqImgs, img)
	}
	w.coord.frameMu.RUnlock()

	appendKind := func(k OperationKind) {
		if k != "" && !slices.Contains(out.Kinds, k) {
			out.Kinds = append(out.Kinds, k)
		}
	}
	appendRoot := func(id object.ID) {
		if id.IsSet() && !id.IsNull() && !slices.Contains(out.ReachabilityRoots, id) {
			out.ReachabilityRoots = append(out.ReachabilityRoots, id)
		}
	}
	appendIndexRoots := func(idx *index.Index) {
		if idx == nil {
			return
		}
		for _, id := range idx.RootIDs() {
			appendRoot(id)
		}
	}
	appendPathRoots := func(m map[string]SavedPathState) {
		for _, ps := range m {
			if ps.Mode != object.ModeGitlink {
				appendRoot(ps.BlobID)
			}
		}
	}

	if tr != nil {
		appendKind(tr.Operation)
		if tr.Operation != OpBisect && tr.Operation != OpNotesMerge {
			out.BlocksCheckout = true
		}
		appendRoot(tr.ExpectedHeadID)
		appendRoot(tr.TargetHeadID)
		appendRoot(tr.ConcludingCommitID)
		appendIndexRoots(tr.BeforeIndex)
		appendIndexRoots(tr.AfterIndex)
		appendPathRoots(tr.BeforePaths)
		appendPathRoots(tr.AfterPaths)
	}
	appendIndexRoots(seqStartIdx)
	for _, img := range seqImgs {
		if img.Mode != object.ModeGitlink {
			appendRoot(img.BlobID)
		}
	}

	if sf != nil {
		live := tr != nil && tr.Operation == OpStashApply
		if !live && tr == nil {
			if idx, idxErr := w.Index(ctx); idxErr == nil {
				live = stashFrameIsLive(sf, idx)
			} else if errors.Is(idxErr, context.Canceled) || errors.Is(idxErr, context.DeadlineExceeded) {
				return OperationSummary{}, idxErr
			}
		}
		if live {
			appendKind(OpStashApply)
			appendRoot(sf.StashCommitID)
			appendRoot(sf.BaseTreeID)
			appendRoot(sf.PriorAutoMerge)
			appendRoot(sf.InstalledAutoMerge)
			appendIndexRoots(sf.BeforeIndex)
			appendPathRoots(sf.BeforePaths)
		}
	}

	return out, nil
}

type ownUpdateKey struct{}

// WithOwnUpdate attaches wt to ctx as the worktree performing an own HEAD or
// checked-out branch transition so repository checked-out branch guards exempt
// that worktree's own updates.
func WithOwnUpdate(ctx context.Context, wt *Worktree) context.Context {
	if ctx == nil {
		panic("worktree: nil context.Context in WithOwnUpdate is misuse")
	}
	return context.WithValue(ctx, ownUpdateKey{}, wt)
}

// OwnUpdateWorktree returns the [*Worktree] attached to ctx via [WithOwnUpdate],
// or nil if none is attached.
func OwnUpdateWorktree(ctx context.Context) *Worktree {
	if ctx == nil {
		panic("worktree: nil context.Context in OwnUpdateWorktree is misuse")
	}
	wt, _ := ctx.Value(ownUpdateKey{}).(*Worktree)
	return wt
}

// IsOwnUpdate reports whether ctx carries an own-update token for the logical
// worktree session wt (matching either pointer identity or shared
// [Coordination]).
func IsOwnUpdate(ctx context.Context, wt *Worktree) bool {
	got := OwnUpdateWorktree(ctx)
	if got == nil || wt == nil {
		return false
	}
	return got == wt || (got.coord != nil && got.coord == wt.coord)
}
