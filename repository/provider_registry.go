package repository

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/worktree"
)

// ProviderMainWorktree configures the optional main worktree attached to a
// [ProviderRegistry].
type ProviderMainWorktree struct {
	Path       string
	Workspace  worktree.Workspace
	IndexStore index.Store
	State      worktree.StateSource
	Locked     bool
	LockReason string
}

// ProviderLinkedWorktree seeds an existing or crash-recovered linked worktree
// registration into a [ProviderRegistry] at construction time.
type ProviderLinkedWorktree struct {
	ID           string
	Path         string
	Workspace    worktree.Workspace
	IndexStore   index.Store
	PrivateRefs  reference.Store
	State        worktree.StateSource
	Locked       bool
	LockReason   string
	Initializing bool
	Removing     bool
}

// ProviderRegistryOptions configures a non-directory [ProviderRegistry].
//
// Zero-value fields carry literal minimal structural semantics (`PrivateNames
// == nil` routes only `"HEAD"` to each linked worktree's private reference
// store, and `BranchNames == nil` admits any valid non-HEAD reference name as a
// symbolic worktree branch); [DefaultProviderRegistryOptions] supplies the
// standard per-worktree private-reference and `refs/heads/*` branch matchers.
type ProviderRegistryOptions struct {
	Main          *ProviderMainWorktree
	Linked        []ProviderLinkedWorktree
	PrivateNames  pattern.Matcher
	BranchNames   pattern.Matcher
	Ignore        worktree.Ignore
	Filter        worktree.Filter
	PathValidator index.EntryValidator
}

// IsRootReferenceSyntax reports whether raw is non-empty and consists solely of
// ASCII uppercase letters, '-', and '_'.
func IsRootReferenceSyntax(raw string) bool {
	return worktree.IsRootReferenceSyntax(raw)
}

// IsWorktreePrivateReference reports whether raw routes to a worktree's private
// reference store rather than the shared repository reference store.
func IsWorktreePrivateReference(raw string) bool {
	return worktree.IsPrivateReference(raw)
}

// DefaultPrivateReferenceMatcher returns the standard per-worktree private
// reference matcher routing root uppercase names (`HEAD`, `ORIG_HEAD`, etc.)
// and `refs/worktree/*`, `refs/bisect/*`, and `refs/rewritten/*` to a linked
// worktree's private store.
func DefaultPrivateReferenceMatcher() pattern.Matcher {
	return worktree.DefaultPrivateReferenceMatcher()
}

// DefaultBranchReferenceMatcher returns the standard branch reference matcher
// admitting names under `refs/heads/`.
func DefaultBranchReferenceMatcher() pattern.Matcher {
	return pattern.Func(func(raw string) bool {
		return strings.HasPrefix(raw, "refs/heads/") && len(raw) > len("refs/heads/")
	})
}

// DefaultProviderRegistryOptions returns standard [ProviderRegistryOptions].
func DefaultProviderRegistryOptions() ProviderRegistryOptions {
	return ProviderRegistryOptions{
		PrivateNames: DefaultPrivateReferenceMatcher(),
		BranchNames:  DefaultBranchReferenceMatcher(),
	}
}

type providerLinkedEntry struct {
	id             string
	path           string
	ws             worktree.Workspace
	idx            index.Store
	privRefs       reference.Store
	partRefs       reference.Store
	state          worktree.StateSource
	coord          *worktree.Coordination
	locked         bool
	lockReason     string
	initializing   bool
	unfinalizedAdd bool
	removing       bool
}

type providerMissingPrivateStore struct {
	format object.Format
	id     string
}

func (m *providerMissingPrivateStore) Format() object.Format { return m.format }

func (m *providerMissingPrivateStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("repository: nil context.Context in providerMissingPrivateStore.Lookup is misuse")
	}
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	return reference.Value{}, &reference.NotExistError{Name: name}
}

func (m *providerMissingPrivateStore) Each(ctx context.Context, _ string, _ func(reference.Ref) error) error {
	if ctx == nil {
		panic("repository: nil context.Context in providerMissingPrivateStore.Each is misuse")
	}
	return ctx.Err()
}

func (m *providerMissingPrivateStore) Update(ctx context.Context, _ reference.Batch) (reference.BatchResult, error) {
	if ctx == nil {
		panic("repository: nil context.Context in providerMissingPrivateStore.Update is misuse")
	}
	if err := ctx.Err(); err != nil {
		return reference.BatchResult{}, err
	}
	return reference.BatchResult{}, &reference.StorageFailureError{
		Path: m.id,
		Op:   "update-missing-private-store",
		Err:  errors.New("linked worktree private reference store is unavailable"),
	}
}

func validateWorktreeAddHeadRef(
	ctx context.Context,
	v reference.Validator,
	branch reference.Name,
	commit object.ID,
	symbolic bool,
) error {
	v = reference.NormalizeValidator(v)
	if v == nil {
		return nil
	}
	headName := reference.MustNewName("HEAD")
	var newState reference.NewState
	targetName := headName
	if symbolic {
		if err := v.Validate(ctx, reference.ValidationRequest{
			Op:              reference.ValidateOpUpdateOperand,
			OriginalName:    branch,
			New:             reference.Unchanged(),
			SkipObjectCheck: true,
		}); err != nil {
			return err
		}
		newState = reference.SetSymbolic(branch)
		targetName = branch
	} else {
		newState = reference.SetDirect(commit)
	}
	if err := v.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateOperand,
		OriginalName: headName,
		Old:          reference.ExpectNoRef(),
		New:          newState,
		NoDeref:      true,
	}); err != nil {
		return err
	}
	return v.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateTarget,
		OriginalName: headName,
		TargetName:   targetName,
		Old:          reference.ExpectNoRef(),
		New:          newState,
		NoDeref:      true,
	})
}

// ProviderRegistry implements [WorktreeManager], [Binder], and [io.Closer] over
// a non-directory [worktree.StorageProvider] without inventing `.git` link
// files.
type ProviderRegistry struct {
	objs         object.Store
	sharedRefs   reference.Store
	provider     worktree.StorageProvider
	boundary     worktree.RelocationBoundary
	privateNames pattern.Matcher
	branchNames  pattern.Matcher
	ignore       worktree.Ignore
	filter       worktree.Filter
	pathVal      index.EntryValidator

	opMu sync.Mutex

	mu         sync.Mutex
	closed     bool
	repo       *Repository
	hasMain    bool
	mainPath   string
	mainWS     worktree.Workspace
	mainIdx    index.Store
	mainState  worktree.StateSource
	mainCoord  *worktree.Coordination
	mainLocked bool
	mainReason string
	linked     map[string]*providerLinkedEntry
}

var errProviderRegistryClosed = errors.New("repository: provider registry is closed")

var (
	_ WorktreeManager = (*ProviderRegistry)(nil)
	_ Binder          = (*ProviderRegistry)(nil)
	_ io.Closer       = (*ProviderRegistry)(nil)
)

// NewProviderRegistry constructs a non-directory [ProviderRegistry] over objs,
// sharedRefs, and provider.
func NewProviderRegistry(
	objs object.Store,
	sharedRefs reference.Store,
	provider worktree.StorageProvider,
	opts ProviderRegistryOptions,
) (*ProviderRegistry, error) {
	if objs == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Store",
			Subject:    "repository.NewProviderRegistry",
		}
	}
	if sharedRefs == nil {
		return nil, &reference.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "repository.NewProviderRegistry",
		}
	}
	if provider == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "worktree.StorageProvider",
			Subject:    "repository.NewProviderRegistry",
		}
	}
	boundary, ok := worktree.RelocationBoundaryOf(provider)
	if !ok || !boundary.Valid() {
		return nil, &worktree.InvalidOptionsError{
			Option: "Provider",
			Reason: "StorageProvider must implement exactly one of AtomicStorageRelocator or PhasedStorageRelocator",
		}
	}
	fmtObj := objs.Format()
	if !fmtObj.Valid() {
		return nil, &object.InvalidIDError{Format: fmtObj}
	}
	if sharedRefs.Format() != fmtObj {
		return nil, &InconsistentPartsError{
			Part:           "references",
			ExpectedFormat: fmtObj,
			ActualFormat:   sharedRefs.Format(),
			Reason:         "shared reference store format disagrees with object store",
		}
	}

	privNames := opts.PrivateNames
	if fn, ok := privNames.(pattern.Func); ok && fn == nil {
		privNames = nil
	}
	if privNames == nil {
		privNames = pattern.Func(func(raw string) bool { return raw == "HEAD" })
	}
	branchNames := opts.BranchNames
	if fn, ok := branchNames.(pattern.Func); ok && fn == nil {
		branchNames = nil
	}

	reg := &ProviderRegistry{
		objs:         objs,
		sharedRefs:   sharedRefs,
		provider:     provider,
		boundary:     boundary,
		privateNames: privNames,
		branchNames:  branchNames,
		ignore:       opts.Ignore,
		filter:       opts.Filter,
		pathVal:      opts.PathValidator,
		linked:       make(map[string]*providerLinkedEntry, len(opts.Linked)),
	}
	if opts.Main != nil {
		if opts.Main.IndexStore != nil && opts.Main.IndexStore.Format() != fmtObj {
			return nil, &InconsistentPartsError{
				Part:           "main.index",
				ExpectedFormat: fmtObj,
				ActualFormat:   opts.Main.IndexStore.Format(),
				Reason:         "main worktree index format disagrees with object store",
			}
		}
		mainState := opts.Main.State
		if mainState == nil {
			mainState = worktree.NewMemStateStore()
		}
		reg.hasMain = true
		reg.mainPath = opts.Main.Path
		reg.mainWS = opts.Main.Workspace
		reg.mainIdx = opts.Main.IndexStore
		reg.mainState = mainState
		reg.mainCoord = worktree.NewCoordination()
		reg.mainLocked = opts.Main.Locked
		if opts.Main.Locked {
			reg.mainReason = opts.Main.LockReason
		}
	}

	for _, lw := range opts.Linked {
		if !worktree.ValidateRegistrationID(lw.ID) {
			return nil, &worktree.InvalidOptionsError{
				Option: "Linked.ID",
				Value:  lw.ID,
				Reason: "invalid linked registration identifier",
			}
		}
		if _, exists := reg.linked[lw.ID]; exists {
			return nil, &worktree.ExistsError{
				Name:   lw.ID,
				Path:   lw.Path,
				Reason: "duplicate linked registration identifier",
			}
		}
		if lw.Path != "" && reg.pathListedLocked(lw.Path) {
			return nil, &worktree.ExistsError{
				Name:   lw.ID,
				Path:   lw.Path,
				Reason: "duplicate linked worktree path",
			}
		}
		if lw.PrivateRefs != nil && lw.PrivateRefs.Format() != fmtObj {
			return nil, &InconsistentPartsError{
				Part:           "linked.references",
				ExpectedFormat: fmtObj,
				ActualFormat:   lw.PrivateRefs.Format(),
				Reason:         "linked worktree private reference format disagrees with object store",
			}
		}
		if lw.IndexStore != nil && lw.IndexStore.Format() != fmtObj {
			return nil, &InconsistentPartsError{
				Part:           "linked.index",
				ExpectedFormat: fmtObj,
				ActualFormat:   lw.IndexStore.Format(),
				Reason:         "linked worktree index format disagrees with object store",
			}
		}
		baseStoreVal := reference.ValidatorOf(sharedRefs)
		var partRefs reference.Store
		if lw.PrivateRefs != nil {
			partRefs = partition.New(sharedRefs, partition.Options{
				Private:      lw.PrivateRefs,
				PrivateNames: privNames,
				Validator:    baseStoreVal,
			})
		}
		reason := ""
		if lw.Locked {
			reason = lw.LockReason
		}
		st := lw.State
		if st == nil {
			st = worktree.NewMemStateStore()
		}
		isInit := lw.Initializing
		reg.linked[lw.ID] = &providerLinkedEntry{
			id:             lw.ID,
			path:           lw.Path,
			ws:             lw.Workspace,
			idx:            lw.IndexStore,
			privRefs:       lw.PrivateRefs,
			partRefs:       partRefs,
			state:          st,
			coord:          worktree.NewCoordination(),
			locked:         lw.Locked,
			lockReason:     reason,
			initializing:   isInit,
			unfinalizedAdd: isInit,
			removing:       lw.Removing,
		}
	}
	return reg, nil
}

func (r *ProviderRegistry) closedError(op, path string) error {
	return &worktree.WorkspaceError{
		Kind:  worktree.ErrStorageFailure,
		Op:    op,
		Path:  path,
		Cause: errProviderRegistryClosed,
	}
}

// Close closes any closable main and linked worktree workspaces, index stores,
// private reference stores, state sources, and storage provider attached to r,
// without closing the borrowed repository object or shared reference store.
// Close is idempotent and safe to call on a nil receiver.
func (r *ProviderRegistry) Close() error {
	if r == nil {
		return nil
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	mainWS := r.mainWS
	mainIdx := r.mainIdx
	mainState := r.mainState
	snap := r.sortedLinkedSnapshotLocked()
	provider := r.provider
	r.mu.Unlock()

	var (
		seen []io.Closer
		errs []error
	)
	closeWorktreeParts(&seen, &errs, mainWS, mainIdx, nil, mainState, false)
	for _, ent := range snap {
		closeWorktreeParts(&seen, &errs, ent.ws, ent.idx, ent.privRefs, ent.state, true)
	}
	if provider != nil {
		if c, ok := provider.(io.Closer); ok {
			closeOnce(&seen, &errs, c)
		}
	}
	return errors.Join(errs...)
}

// BindRepository attaches repo so worktree sessions opened by r inherit repo's
// object reader decorations and repository-wide reference guards.
func (r *ProviderRegistry) BindRepository(repo *Repository) error {
	if r == nil {
		return &worktree.InvalidOptionsError{
			Option: "ProviderRegistry",
			Reason: "nil ProviderRegistry receiver",
		}
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return r.closedError("bind-repository", r.mainPath)
	}
	r.mu.Unlock()
	if repo != nil && repo.Format() != r.objs.Format() {
		return &InconsistentPartsError{
			Part:           "repository",
			ExpectedFormat: r.objs.Format(),
			ActualFormat:   repo.Format(),
			Reason:         "bound repository format disagrees with ProviderRegistry",
		}
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return r.closedError("bind-repository", r.mainPath)
	}
	r.repo = repo
	r.mu.Unlock()
	return nil
}

func (r *ProviderRegistry) effectiveObjectsLocked() object.Store {
	if r.repo != nil {
		return r.repo.Objects()
	}
	return r.objs
}

func (r *ProviderRegistry) effectiveRefValidatorLocked() reference.Validator {
	if r.repo != nil {
		if vr, ok := reference.UnwrapAs[reference.ValidatorReporter](r.repo.References()); ok && vr != nil {
			if v := reference.NormalizeValidator(vr.Validator()); v != nil {
				return v
			}
		}
	}
	if vr, ok := reference.UnwrapAs[reference.ValidatorReporter](r.sharedRefs); ok && vr != nil {
		return reference.NormalizeValidator(vr.Validator())
	}
	return nil
}

func (r *ProviderRegistry) buildSessionLocked(
	id string,
	path string,
	ws worktree.Workspace,
	idx index.Store,
	baseRefs reference.Store,
	isMain bool,
	state worktree.StateSource,
	coord *worktree.Coordination,
	locked bool,
	lockReason string,
	reachable bool,
) (*worktree.Worktree, error) {
	effObjs := r.effectiveObjectsLocked()
	effRefs := baseRefs
	if effRefs == nil {
		if isMain {
			effRefs = r.sharedRefs
		} else {
			effRefs = partition.New(r.sharedRefs, partition.Options{
				Private:      &providerMissingPrivateStore{format: r.objs.Format(), id: id},
				PrivateNames: r.privateNames,
				Validator:    reference.ValidatorOf(r.sharedRefs),
			})
		}
	}
	headRef := reference.MustNewName("HEAD")
	if r.repo != nil {
		if isMain {
			effRefs = r.repo.References()
		} else {
			wrapped, err := r.repo.WrapWorktreeReferences(effRefs)
			if err != nil {
				return nil, err
			}
			effRefs = wrapped
		}
	}
	var useWS worktree.Workspace
	if reachable {
		useWS = ws
	}
	return worktree.OpenWithOptions(effObjs, effRefs, useWS, idx, worktree.Options{
		ID:            id,
		Path:          path,
		HeadRef:       headRef,
		Locked:        locked,
		LockReason:    lockReason,
		Unreachable:   !reachable,
		State:         state,
		Coordination:  coord,
		Ignore:        r.ignore,
		Filter:        r.filter,
		PathValidator: r.pathVal,
	})
}

func (r *ProviderRegistry) sortedLinkedSnapshotLocked() []*providerLinkedEntry {
	out := make([]*providerLinkedEntry, 0, len(r.linked))
	for _, ent := range r.linked {
		cpy := *ent
		out = append(out, &cpy)
	}
	slices.SortFunc(out, func(a, b *providerLinkedEntry) int {
		return cmp.Compare(a.id, b.id)
	})
	return out
}

// CheckedOutWorktrees implements [reference.CheckedOutWorktreeSource] over r.
func (r *ProviderRegistry) CheckedOutWorktrees(ctx context.Context) ([]reference.CheckedOutWorktree, error) {
	if ctx == nil {
		panic("repository: nil context.Context in ProviderRegistry.CheckedOutWorktrees is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return collectCheckedOutFromRegistry(ctx, r)
}

// MainWorktree returns the main [*worktree.Worktree], or `(nil, nil)` when bare.
func (r *ProviderRegistry) MainWorktree(ctx context.Context) (*worktree.Worktree, error) {
	if ctx == nil {
		panic("repository: nil context.Context in ProviderRegistry.MainWorktree is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.closed {
		p := r.mainPath
		r.mu.Unlock()
		return nil, r.closedError("main-worktree", p)
	}
	if !r.hasMain {
		r.mu.Unlock()
		return nil, nil
	}
	path := r.mainPath
	ws := r.mainWS
	idx := r.mainIdx
	st := r.mainState
	locked := r.mainLocked
	reason := r.mainReason
	r.mu.Unlock()

	reachable := ws != nil
	if path != "" {
		if ok, rErr := r.provider.Reachable(ctx, "", path); rErr == nil {
			reachable = ok && ws != nil
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, r.closedError("main-worktree", path)
	}
	return r.buildSessionLocked("", path, ws, idx, r.sharedRefs, true, st, r.mainCoord, locked, reason, reachable)
}

// LinkedWorktrees returns the registered linked [*worktree.Worktree] sessions in ID order.
func (r *ProviderRegistry) LinkedWorktrees(ctx context.Context) ([]*worktree.Worktree, error) {
	if ctx == nil {
		panic("repository: nil context.Context in ProviderRegistry.LinkedWorktrees is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.closed {
		p := r.mainPath
		r.mu.Unlock()
		return nil, r.closedError("linked-worktrees", p)
	}
	snap := r.sortedLinkedSnapshotLocked()
	r.mu.Unlock()

	out := make([]*worktree.Worktree, 0, len(snap))
	for _, ent := range snap {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reachable, rErr := r.provider.Reachable(ctx, ent.id, ent.path)
		if rErr != nil {
			reachable = false
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, r.closedError("linked-worktrees", ent.path)
		}
		wt, err := r.buildSessionLocked(ent.id, ent.path, ent.ws, ent.idx, ent.partRefs, false, ent.state, ent.coord, ent.locked, ent.lockReason, reachable)
		r.mu.Unlock()
		if err != nil {
			return nil, err
		}
		out = append(out, wt)
	}
	return out, nil
}

func inspectProviderHead(ctx context.Context, refs reference.Store) (val reference.Value, hasHead, broken bool, err error) {
	if refs == nil {
		return reference.Value{}, false, false, nil
	}
	raw := reference.RawView(refs)
	if raw == nil {
		raw = refs
	}
	v, lErr := raw.Lookup(ctx, reference.MustNewName("HEAD"))
	if lErr == nil {
		return v, true, false, nil
	}
	if errors.Is(lErr, reference.ErrNotExist) {
		return reference.Value{}, false, false, nil
	}
	if errors.Is(lErr, reference.ErrCorrupt) {
		return reference.Value{}, false, true, nil
	}
	return reference.Value{}, false, false, lErr
}

// ListWorktreeRegistrations yields every main and linked registration with its
// path, HEAD, lock state, initializing/removing flags, and reachability.
func (r *ProviderRegistry) ListWorktreeRegistrations(ctx context.Context) ([]worktree.RegistrationInfo, error) {
	if ctx == nil {
		panic("repository: nil context.Context in ProviderRegistry.ListWorktreeRegistrations is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	r.mu.Lock()
	if r.closed {
		p := r.mainPath
		r.mu.Unlock()
		return nil, r.closedError("list", p)
	}
	hasMain := r.hasMain
	mainPath := r.mainPath
	mainWS := r.mainWS
	mainLocked := r.mainLocked
	mainReason := r.mainReason
	snap := r.sortedLinkedSnapshotLocked()
	r.mu.Unlock()

	var regs []worktree.RegistrationInfo
	if hasMain {
		reachable := mainWS != nil
		if mainPath != "" {
			if ok, rErr := r.provider.Reachable(ctx, "", mainPath); rErr == nil {
				reachable = ok && mainWS != nil
			}
		}
		hv, hasH, broken, hErr := inspectProviderHead(ctx, r.sharedRefs)
		if hErr != nil {
			return nil, hErr
		}
		regs = append(regs, worktree.RegistrationInfo{
			IsMain:     true,
			Path:       mainPath,
			Head:       hv,
			HasHead:    hasH,
			HeadBroken: broken,
			Locked:     mainLocked,
			LockReason: mainReason,
			Reachable:  reachable,
		})
	}

	for _, ent := range snap {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reachable, rErr := r.provider.Reachable(ctx, ent.id, ent.path)
		if rErr != nil {
			reachable = false
		}
		hv, hasH, broken, hErr := inspectProviderHead(ctx, ent.partRefs)
		if hErr != nil {
			return nil, hErr
		}
		regs = append(regs, worktree.RegistrationInfo{
			ID:           ent.id,
			IsMain:       false,
			Path:         ent.path,
			Head:         hv,
			HasHead:      hasH,
			HeadBroken:   broken,
			Locked:       ent.locked,
			LockReason:   ent.lockReason,
			Initializing: ent.initializing,
			Removing:     ent.removing,
			Reachable:    reachable,
		})
	}
	return regs, nil
}

func (r *ProviderRegistry) resolveTargetLocked(target worktree.Target) (isMain bool, ent *providerLinkedEntry, err error) {
	if target.IsZero() {
		return false, nil, &worktree.InvalidOptionsError{
			Option: "Target",
			Reason: "empty worktree Target",
		}
	}
	if target.HasContradiction() {
		// Check whether an ID or Path selector names an unregistered worktree first.
		if target.ID != "" {
			if _, ok := r.linked[target.ID]; !ok {
				return false, nil, &worktree.NotRegisteredError{Name: target.ID}
			}
		}
		if target.Path != "" {
			found := r.hasMain && r.mainPath == target.Path
			if !found {
				for _, le := range r.linked {
					if le.path == target.Path {
						found = true
						break
					}
				}
			}
			if !found {
				return false, nil, &worktree.NotRegisteredError{Name: target.Path}
			}
		}
		if target.Main && !r.hasMain {
			return false, nil, &worktree.NotRegisteredError{Name: "main"}
		}
		return false, nil, &worktree.InvalidOptionsError{
			Option: "Target",
			Value:  target.Label(),
			Reason: "contradictory main/ID/Path worktree selectors",
		}
	}
	if target.Main {
		if !r.hasMain {
			return false, nil, &worktree.NotRegisteredError{Name: "main"}
		}
		return true, nil, nil
	}
	if target.ID != "" {
		le, ok := r.linked[target.ID]
		if !ok {
			return false, nil, &worktree.NotRegisteredError{Name: target.ID}
		}
		return false, le, nil
	}
	if r.hasMain && r.mainPath == target.Path {
		return true, nil, nil
	}
	for _, le := range r.linked {
		if le.path == target.Path {
			return false, le, nil
		}
	}
	return false, nil, &worktree.NotRegisteredError{Name: target.Path}
}

func (r *ProviderRegistry) pathListedLocked(path string) bool {
	if r.hasMain && r.mainPath == path {
		return true
	}
	for _, ent := range r.linked {
		if ent.path == path {
			return true
		}
	}
	return false
}

func resolveSymbolicLeafName(ctx context.Context, store reference.Reader, start reference.Name) (reference.Name, bool, error) {
	if store == nil || start.IsZero() {
		return reference.Name{}, false, nil
	}
	visited := make(map[string]struct{}, 4)
	cur := start
	for hops := 0; ; hops++ {
		rawCur := cur.String()
		if _, seen := visited[rawCur]; seen || hops >= defaultMaxSymrefDepth {
			return cur, true, nil
		}
		visited[rawCur] = struct{}{}
		val, err := store.Lookup(ctx, cur)
		if err != nil {
			if errors.Is(err, reference.ErrNotExist) || errors.Is(err, reference.ErrCorrupt) {
				return cur, true, nil
			}
			return reference.Name{}, false, err
		}
		if val.IsDirect() {
			return cur, true, nil
		}
		cur = val.Target()
	}
}

func (r *ProviderRegistry) checkBranchNotCheckedOutStandalone(
	ctx context.Context,
	branch reference.Name,
	allowOverride bool,
) error {
	if branch.IsZero() || allowOverride || reference.AllowCheckedOut(ctx) || reference.AllowCheckedOutRef(ctx, branch) {
		return nil
	}
	rawShared := reference.RawView(r.sharedRefs)
	if rawShared == nil {
		rawShared = r.sharedRefs
	}
	targetLeaf, ok, err := resolveSymbolicLeafName(ctx, rawShared, branch)
	if err != nil || !ok {
		return err
	}
	if reference.AllowCheckedOutRef(ctx, targetLeaf) {
		return nil
	}

	headUpdate := reference.Update{
		Name: reference.MustNewName("HEAD"),
		New:  reference.SetSymbolic(branch),
	}
	checkView := func(id, path string, refs reference.Store, state worktree.StateSource) error {
		if refs != nil {
			rawRefs := reference.RawView(refs)
			if rawRefs == nil {
				rawRefs = refs
			}
			headVal, hErr := rawRefs.Lookup(ctx, reference.MustNewName("HEAD"))
			if hErr == nil && headVal.IsSymbolic() {
				leaf, hasLeaf, lErr := resolveSymbolicLeafName(ctx, rawRefs, headVal.Target())
				if lErr != nil {
					return lErr
				}
				if hasLeaf && leaf == targetLeaf {
					return &CheckedOutBranchError{
						Update:       headUpdate,
						WorktreeID:   id,
						WorktreePath: path,
						Reason:       fmt.Sprintf("branch %q is already checked out in worktree", targetLeaf),
					}
				}
			} else if hErr != nil && !errors.Is(hErr, reference.ErrNotExist) && !errors.Is(hErr, reference.ErrCorrupt) {
				return hErr
			}
		}
		if state != nil {
			opSum, sErr := worktree.ReadStateSource(ctx, state, refs, r.objs.Format())
			if sErr != nil {
				return sErr
			}
			for _, pr := range opSum.ProtectedRefs {
				if pr == targetLeaf {
					return &CheckedOutBranchError{
						Update:       headUpdate,
						WorktreeID:   id,
						WorktreePath: path,
						Reason:       fmt.Sprintf("branch %q is protected by an active worktree operation", targetLeaf),
					}
				}
			}
		}
		return nil
	}

	r.mu.Lock()
	if r.closed {
		p := r.mainPath
		r.mu.Unlock()
		return r.closedError("check-checked-out", p)
	}
	hasMain := r.hasMain
	mainPath := r.mainPath
	mainState := r.mainState
	snap := r.sortedLinkedSnapshotLocked()
	r.mu.Unlock()

	if hasMain {
		if err := checkView("", mainPath, r.sharedRefs, mainState); err != nil {
			return err
		}
	}
	for _, ent := range snap {
		if err := checkView(ent.id, ent.path, ent.partRefs, ent.state); err != nil {
			return err
		}
	}
	return nil
}

// AddWorktree adds a linked worktree to r.
func (r *ProviderRegistry) AddWorktree(
	ctx context.Context,
	opts worktree.AddWorktreeOptions,
) (*worktree.Worktree, worktree.RegistrationInfo, error) {
	if ctx == nil {
		panic("repository: nil context.Context in ProviderRegistry.AddWorktree is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, worktree.RegistrationInfo{}, err
	}
	if opts.Path == "" || strings.IndexByte(opts.Path, 0) >= 0 {
		return nil, worktree.RegistrationInfo{}, &worktree.InvalidOptionsError{
			Option: "Path",
			Value:  opts.Path,
			Reason: "Path must be non-empty without NUL bytes",
		}
	}
	if opts.ID != "" && !worktree.ValidateRegistrationID(opts.ID) {
		return nil, worktree.RegistrationInfo{}, &worktree.InvalidOptionsError{
			Option: "ID",
			Value:  opts.ID,
			Reason: "invalid registration identifier",
		}
	}
	if !opts.Lock && opts.LockReason != "" {
		return nil, worktree.RegistrationInfo{}, &worktree.InvalidOptionsError{
			Option: "LockReason",
			Value:  opts.LockReason,
			Reason: "LockReason requires Lock to be true",
		}
	}

	hasBranch := !opts.Branch.IsZero()
	hasCommit := opts.Commit.IsSet()
	if hasBranch == hasCommit {
		return nil, worktree.RegistrationInfo{}, &worktree.InvalidOptionsError{
			Option: "Branch/Commit",
			Reason: "exactly one of Branch (symbolic HEAD) or Commit (detached HEAD) must be supplied",
		}
	}

	format := r.objs.Format()
	if hasBranch {
		rawBr := opts.Branch.String()
		if _, err := reference.NewName(rawBr); err != nil {
			return nil, worktree.RegistrationInfo{}, err
		}
		if rawBr == "HEAD" {
			return nil, worktree.RegistrationInfo{}, &worktree.InvalidOptionsError{
				Option: "Branch",
				Value:  rawBr,
				Reason: "worktree branch must not be HEAD",
			}
		}
		if r.branchNames != nil && !r.branchNames.Match(rawBr) {
			return nil, worktree.RegistrationInfo{}, &worktree.InvalidOptionsError{
				Option: "Branch",
				Value:  rawBr,
				Reason: "worktree branch is not admitted by configured BranchNames matcher",
			}
		}
	} else {
		if opts.Commit.Format() != format {
			return nil, worktree.RegistrationInfo{}, &object.FormatMismatchError{
				Expected: format,
				Actual:   opts.Commit.Format(),
				ID:       opts.Commit,
			}
		}
	}

	r.opMu.Lock()
	defer r.opMu.Unlock()

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, worktree.RegistrationInfo{}, r.closedError("add", opts.Path)
	}
	repo := r.repo
	effObjs := r.effectiveObjectsLocked()
	refVal := r.effectiveRefValidatorLocked()
	if r.pathListedLocked(opts.Path) {
		r.mu.Unlock()
		return nil, worktree.RegistrationInfo{}, &worktree.ExistsError{Path: opts.Path, Reason: "path is already registered"}
	}
	if opts.ID != "" {
		if _, taken := r.linked[opts.ID]; taken {
			r.mu.Unlock()
			return nil, worktree.RegistrationInfo{}, &worktree.ExistsError{Name: opts.ID, Path: opts.Path, Reason: "registration ID is already taken"}
		}
	}
	r.mu.Unlock()

	occupied, occErr := r.provider.HasOccupiedPath(ctx, opts.Path)
	if occErr != nil {
		return nil, worktree.RegistrationInfo{}, occErr
	}
	if occupied {
		return nil, worktree.RegistrationInfo{}, &worktree.ExistsError{Path: opts.Path, Reason: "destination path holds an entry"}
	}

	if hasCommit {
		if vErr := validateWorktreeAddHeadRef(ctx, refVal, reference.Name{}, opts.Commit, false); vErr != nil {
			return nil, worktree.RegistrationInfo{}, vErr
		}
		obj, oErr := effObjs.Object(ctx, opts.Commit)
		if oErr != nil {
			return nil, worktree.RegistrationInfo{}, oErr
		}
		if obj.Kind() != object.KindCommit {
			return nil, worktree.RegistrationInfo{}, &object.UnexpectedObjectTypeError{
				ID:       opts.Commit,
				Expected: object.KindCommit,
				Actual:   obj.Kind(),
			}
		}
	} else {
		if vErr := validateWorktreeAddHeadRef(ctx, refVal, opts.Branch, object.ID{}, true); vErr != nil {
			return nil, worktree.RegistrationInfo{}, vErr
		}
		if repo != nil {
			if cErr := repo.CheckBranchNotCheckedOut(ctx, opts.Branch, opts.AllowCheckedOut); cErr != nil {
				return nil, worktree.RegistrationInfo{}, cErr
			}
		} else {
			if cErr := r.checkBranchNotCheckedOutStandalone(ctx, opts.Branch, opts.AllowCheckedOut); cErr != nil {
				return nil, worktree.RegistrationInfo{}, cErr
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, worktree.RegistrationInfo{}, err
	}

	// Claim initializing registration under mutex.
	r.mu.Lock()
	if r.pathListedLocked(opts.Path) {
		r.mu.Unlock()
		return nil, worktree.RegistrationInfo{}, &worktree.ExistsError{Path: opts.Path, Reason: "path is already registered"}
	}
	chosenID := opts.ID
	if chosenID != "" {
		if _, taken := r.linked[chosenID]; taken {
			r.mu.Unlock()
			return nil, worktree.RegistrationInfo{}, &worktree.ExistsError{Name: chosenID, Path: opts.Path, Reason: "registration ID is already taken"}
		}
	} else {
		base := worktree.SanitizeWorktreeID(opts.Path)
		chosenID = base
		for suffix := 1; ; suffix++ {
			if _, taken := r.linked[chosenID]; !taken {
				break
			}
			chosenID = base + strconv.Itoa(suffix)
		}
	}
	claim := &providerLinkedEntry{
		id:             chosenID,
		path:           opts.Path,
		coord:          worktree.NewCoordination(),
		locked:         true,
		lockReason:     "initializing\n",
		initializing:   true,
		unfinalizedAdd: true,
	}
	r.linked[chosenID] = claim
	r.mu.Unlock()

	var (
		createdParts worktree.ProviderParts
		haveParts    bool
	)
	abandonClaim := func(origErr error) (*worktree.Worktree, worktree.RegistrationInfo, error) {
		if errors.Is(origErr, worktree.ErrOutcomeUnknown) {
			// Durability is unknown: retain the initializing-locked claim for explicit
			// caller recovery, preserving any opened handles so Close() or RemoveWorktree
			// can release them.
			if haveParts {
				r.mu.Lock()
				if claim.ws == nil && claim.idx == nil && claim.privRefs == nil && claim.state == nil {
					claim.ws = createdParts.Workspace
					claim.idx = createdParts.IndexStore
					claim.privRefs = createdParts.PrivateRefs
					claim.state = createdParts.State
				}
				r.mu.Unlock()
			}
			return nil, worktree.RegistrationInfo{}, origErr
		}
		if haveParts {
			r.mu.Lock()
			claim.ws = nil
			claim.idx = nil
			claim.privRefs = nil
			claim.partRefs = nil
			claim.state = nil
			r.mu.Unlock()
			var (
				seen    []io.Closer
				ignored []error
			)
			closeWorktreeParts(&seen, &ignored, createdParts.Workspace, createdParts.IndexStore, createdParts.PrivateRefs, createdParts.State, true)
		}
		_, rmErr := r.provider.RemoveLinked(context.WithoutCancel(ctx), chosenID, opts.Path)
		if rmErr != nil {
			if errors.Is(rmErr, worktree.ErrOutcomeUnknown) {
				return nil, worktree.RegistrationInfo{}, rmErr
			}
			// Cleanup failed: keep the initializing-locked claim so the caller can unlock
			// and remove/prune it later.
			return nil, worktree.RegistrationInfo{}, &worktree.WorkspaceError{
				Kind:  worktree.ErrStorageFailure,
				Op:    "cleanup-add",
				Path:  opts.Path,
				Cause: errors.Join(origErr, rmErr),
			}
		}
		r.mu.Lock()
		delete(r.linked, chosenID)
		r.mu.Unlock()
		return nil, worktree.RegistrationInfo{}, origErr
	}

	parts, pErr := r.provider.CreateLinked(ctx, chosenID, opts.Path, format)
	if pErr != nil {
		return abandonClaim(pErr)
	}
	createdParts = parts
	haveParts = true
	if parts.PrivateRefs == nil {
		return abandonClaim(&reference.CapabilityUnavailableError{
			Capability: "private reference.Store",
			Subject:    "ProviderRegistry.AddWorktree",
		})
	}
	if parts.PrivateRefs.Format() != format {
		return abandonClaim(&InconsistentPartsError{
			Part:           "linked.references",
			ExpectedFormat: format,
			ActualFormat:   parts.PrivateRefs.Format(),
			Reason:         "created private reference store format disagrees with object store",
		})
	}
	if parts.IndexStore != nil && parts.IndexStore.Format() != format {
		return abandonClaim(&InconsistentPartsError{
			Part:           "linked.index",
			ExpectedFormat: format,
			ActualFormat:   parts.IndexStore.Format(),
			Reason:         "created index store format disagrees with object store",
		})
	}

	partRefs := partition.New(r.sharedRefs, partition.Options{
		Private:      parts.PrivateRefs,
		PrivateNames: r.privateNames,
		Validator:    reference.ValidatorOf(r.sharedRefs),
	})
	st := parts.State
	if st == nil {
		st = worktree.NewMemStateStore()
	}
	r.mu.Lock()
	claim.ws = parts.Workspace
	claim.idx = parts.IndexStore
	claim.privRefs = parts.PrivateRefs
	claim.partRefs = partRefs
	claim.state = st
	r.mu.Unlock()

	var headNew reference.NewState
	var headVal reference.Value
	var hvErr error
	if hasBranch {
		headNew = reference.SetSymbolic(opts.Branch)
		headVal, hvErr = reference.NewSymbolic(opts.Branch)
	} else {
		headNew = reference.SetDirect(opts.Commit)
		headVal, hvErr = reference.NewDirect(opts.Commit)
	}
	if hvErr != nil {
		return abandonClaim(hvErr)
	}
	if _, uErr := parts.PrivateRefs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name:    reference.MustNewName("HEAD"),
				Old:     reference.ExpectAny(),
				New:     headNew,
				NoDeref: true,
			},
		},
	}); uErr != nil {
		return abandonClaim(uErr)
	}

	if parts.IndexStore != nil {
		lease, lErr := parts.IndexStore.LockIndex(ctx, 0)
		if lErr != nil {
			return abandonClaim(lErr)
		}
		if _, iErr := lease.Commit(ctx, index.New(format)); iErr != nil {
			_ = lease.Rollback()
			return abandonClaim(iErr)
		}
	}

	if err := ctx.Err(); err != nil {
		return abandonClaim(err)
	}

	r.mu.Lock()
	claim.initializing = false
	claim.unfinalizedAdd = false
	if opts.Lock {
		claim.locked = true
		claim.lockReason = opts.LockReason
	} else {
		claim.locked = false
		claim.lockReason = ""
	}
	wt, wErr := r.buildSessionLocked(chosenID, opts.Path, claim.ws, claim.idx, claim.partRefs, false, claim.state, claim.coord, claim.locked, claim.lockReason, claim.ws != nil)
	info := worktree.RegistrationInfo{
		ID:           chosenID,
		IsMain:       false,
		Path:         opts.Path,
		Head:         headVal,
		HasHead:      true,
		Locked:       claim.locked,
		LockReason:   claim.lockReason,
		Initializing: false,
		Reachable:    claim.ws != nil,
	}
	r.mu.Unlock()
	if wErr != nil {
		return abandonClaim(wErr)
	}
	return wt, info, nil
}

// LockWorktree records a persistent lock and reason on target.
func (r *ProviderRegistry) LockWorktree(ctx context.Context, target worktree.Target, reason string) error {
	if ctx == nil {
		panic("repository: nil context.Context in ProviderRegistry.LockWorktree is misuse")
	}
	r.mu.Lock()
	_, _, err := r.resolveTargetLocked(target)
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if cErr := ctx.Err(); cErr != nil {
		return cErr
	}

	r.opMu.Lock()
	defer r.opMu.Unlock()

	r.mu.Lock()
	isMain, ent, err := r.resolveTargetLocked(target)
	if err != nil {
		r.mu.Unlock()
		return err
	}
	if cErr := ctx.Err(); cErr != nil {
		r.mu.Unlock()
		return cErr
	}
	if r.closed {
		p := r.mainPath
		if !isMain && ent != nil {
			p = ent.path
		}
		r.mu.Unlock()
		return r.closedError("lock", p)
	}
	if isMain {
		r.mainLocked = true
		r.mainReason = reason
	} else {
		ent.locked = true
		ent.lockReason = reason
	}
	r.mu.Unlock()
	return nil
}

// UnlockWorktree removes any persistent lock on target.
func (r *ProviderRegistry) UnlockWorktree(ctx context.Context, target worktree.Target) error {
	if ctx == nil {
		panic("repository: nil context.Context in ProviderRegistry.UnlockWorktree is misuse")
	}
	r.mu.Lock()
	_, _, err := r.resolveTargetLocked(target)
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if cErr := ctx.Err(); cErr != nil {
		return cErr
	}

	r.opMu.Lock()
	defer r.opMu.Unlock()

	r.mu.Lock()
	isMain, ent, err := r.resolveTargetLocked(target)
	if err != nil {
		r.mu.Unlock()
		return err
	}
	if cErr := ctx.Err(); cErr != nil {
		r.mu.Unlock()
		return cErr
	}
	if r.closed {
		p := r.mainPath
		if !isMain && ent != nil {
			p = ent.path
		}
		r.mu.Unlock()
		return r.closedError("unlock", p)
	}
	if isMain {
		r.mainLocked = false
		r.mainReason = ""
	} else {
		ent.locked = false
		ent.lockReason = ""
		ent.initializing = false
	}
	r.mu.Unlock()
	return nil
}

// MoveWorktree relocates a non-directory linked worktree using r's
// [worktree.StorageProvider] relocation capability.
func (r *ProviderRegistry) MoveWorktree(
	ctx context.Context,
	target worktree.Target,
	newPath string,
) (worktree.RegistrationInfo, error) {
	if ctx == nil {
		panic("repository: nil context.Context in ProviderRegistry.MoveWorktree is misuse")
	}
	r.mu.Lock()
	_, _, preErr := r.resolveTargetLocked(target)
	r.mu.Unlock()
	if preErr != nil {
		return worktree.RegistrationInfo{}, preErr
	}
	if cErr := ctx.Err(); cErr != nil {
		return worktree.RegistrationInfo{}, cErr
	}

	r.opMu.Lock()
	defer r.opMu.Unlock()

	r.mu.Lock()
	isMain, ent, err := r.resolveTargetLocked(target)
	if err != nil {
		r.mu.Unlock()
		return worktree.RegistrationInfo{}, err
	}
	if cErr := ctx.Err(); cErr != nil {
		r.mu.Unlock()
		return worktree.RegistrationInfo{}, cErr
	}
	if r.closed {
		p := r.mainPath
		if !isMain && ent != nil {
			p = ent.path
		}
		r.mu.Unlock()
		return worktree.RegistrationInfo{}, r.closedError("move", p)
	}
	if isMain {
		mainPath := r.mainPath
		r.mu.Unlock()
		return worktree.RegistrationInfo{}, &worktree.MainWorktreeRefusedError{
			Operation: "move",
			Path:      mainPath,
		}
	}
	if ent.locked {
		id, p, reason := ent.id, ent.path, ent.lockReason
		r.mu.Unlock()
		return worktree.RegistrationInfo{}, &worktree.LockedError{
			ID:     id,
			Path:   p,
			Reason: reason,
		}
	}
	if r.pathListedLocked(newPath) {
		r.mu.Unlock()
		return worktree.RegistrationInfo{}, &worktree.ExistsError{
			Path:   newPath,
			Reason: "destination path is already registered",
		}
	}
	id := ent.id
	oldPath := ent.path
	partRefs := ent.partRefs
	incompleteOrRemoving := ent.removing || ent.unfinalizedAdd
	r.mu.Unlock()

	if newPath == "" || strings.IndexByte(newPath, 0) >= 0 {
		return worktree.RegistrationInfo{}, &worktree.InvalidOptionsError{
			Option: "NewPath",
			Value:  newPath,
			Reason: "destination path must be non-empty without NUL bytes",
		}
	}

	occupied, occErr := r.provider.HasOccupiedPath(ctx, newPath)
	if occErr != nil {
		return worktree.RegistrationInfo{}, occErr
	}
	if occupied {
		return worktree.RegistrationInfo{}, &worktree.ExistsError{
			Path:   newPath,
			Reason: "destination path holds an entry",
		}
	}
	if incompleteOrRemoving {
		return worktree.RegistrationInfo{}, &worktree.WorkspaceError{
			Kind:  worktree.ErrStorageFailure,
			Op:    "move",
			Path:  oldPath,
			Cause: errors.New("worktree registration is incomplete or partially removed"),
		}
	}
	if err := ctx.Err(); err != nil {
		return worktree.RegistrationInfo{}, err
	}

	var newWS worktree.Workspace
	switch r.boundary {
	case worktree.RelocationAtomic:
		reloc := r.provider.(worktree.AtomicStorageRelocator)
		movedWS, mErr := reloc.RelocateAndPublish(ctx, id, oldPath, newPath)
		if mErr != nil {
			if errors.Is(mErr, context.Canceled) || errors.Is(mErr, context.DeadlineExceeded) || errors.Is(mErr, worktree.ErrOutcomeUnknown) {
				return worktree.RegistrationInfo{}, mErr
			}
			return worktree.RegistrationInfo{}, &worktree.ProviderRelocationError{
				Kind:    worktree.ErrStorageFailure,
				ID:      id,
				OldPath: oldPath,
				NewPath: newPath,
				Cause:   mErr,
			}
		}
		newWS = movedWS

	case worktree.RelocationPhased:
		reloc := r.provider.(worktree.PhasedStorageRelocator)
		movedWS, mErr := reloc.RelocateStorage(ctx, id, oldPath, newPath)
		if mErr != nil {
			if errors.Is(mErr, context.Canceled) || errors.Is(mErr, context.DeadlineExceeded) || errors.Is(mErr, worktree.ErrOutcomeUnknown) {
				return worktree.RegistrationInfo{}, mErr
			}
			return worktree.RegistrationInfo{}, &worktree.ProviderRelocationError{
				Kind:    worktree.ErrStorageFailure,
				ID:      id,
				OldPath: oldPath,
				NewPath: newPath,
				Cause:   mErr,
			}
		}
		newWS = movedWS

		// Phase 1 committed: finish Phase 2 even if ctx is cancelled afterward,
		// reporting outcome unknown with recoverable location data on failure.
		pubErr := reloc.PublishLocation(context.WithoutCancel(ctx), id, oldPath, newPath)
		if pubErr != nil {
			var prevWS worktree.Workspace
			r.mu.Lock()
			if cur, ok := r.linked[id]; ok {
				prevWS = cur.ws
				cur.ws = newWS
			}
			r.mu.Unlock()
			closeReplacedWorkspace(prevWS, newWS)
			return worktree.RegistrationInfo{}, &worktree.ProviderRelocationError{
				Kind:            worktree.ErrOutcomeUnknown,
				ID:              id,
				OldPath:         oldPath,
				NewPath:         newPath,
				CompletedPhases: []string{"relocate-storage"},
				Cause:           pubErr,
			}
		}
	}

	r.mu.Lock()
	cur, ok := r.linked[id]
	if !ok {
		r.mu.Unlock()
		return worktree.RegistrationInfo{}, &worktree.NotRegisteredError{Name: id}
	}
	prevWS := cur.ws
	cur.path = newPath
	cur.ws = newWS
	r.mu.Unlock()
	closeReplacedWorkspace(prevWS, newWS)

	hv, hasH, broken, hErr := inspectProviderHead(context.WithoutCancel(ctx), partRefs)
	if hErr != nil {
		return worktree.RegistrationInfo{}, hErr
	}
	return worktree.RegistrationInfo{
		ID:         id,
		IsMain:     false,
		Path:       newPath,
		Head:       hv,
		HasHead:    hasH,
		HeadBroken: broken,
		Reachable:  newWS != nil,
	}, nil
}

// RemoveWorktree removes a linked worktree registration and its parts after
// enforcing refusal order and recording the `removing` marker.
func (r *ProviderRegistry) RemoveWorktree(
	ctx context.Context,
	target worktree.Target,
	opts worktree.RemoveWorktreeOptions,
) error {
	if ctx == nil {
		panic("repository: nil context.Context in ProviderRegistry.RemoveWorktree is misuse")
	}
	r.mu.Lock()
	_, _, preErr := r.resolveTargetLocked(target)
	r.mu.Unlock()
	if preErr != nil {
		return preErr
	}
	if cErr := ctx.Err(); cErr != nil {
		return cErr
	}

	r.opMu.Lock()
	defer r.opMu.Unlock()

	r.mu.Lock()
	isMain, ent, err := r.resolveTargetLocked(target)
	if err != nil {
		r.mu.Unlock()
		return err
	}
	if cErr := ctx.Err(); cErr != nil {
		r.mu.Unlock()
		return cErr
	}
	if r.closed {
		p := r.mainPath
		if !isMain && ent != nil {
			p = ent.path
		}
		r.mu.Unlock()
		return r.closedError("remove", p)
	}
	if isMain {
		mainPath := r.mainPath
		r.mu.Unlock()
		return &worktree.MainWorktreeRefusedError{
			Operation: "remove",
			Path:      mainPath,
		}
	}
	if ent.locked {
		id, p, reason := ent.id, ent.path, ent.lockReason
		r.mu.Unlock()
		return &worktree.LockedError{
			ID:     id,
			Path:   p,
			Reason: reason,
		}
	}
	id := ent.id
	path := ent.path
	ws := ent.ws
	idx := ent.idx
	partRefs := ent.partRefs
	st := ent.state
	coord := ent.coord
	unfinalizedAdd := ent.unfinalizedAdd
	alreadyRemoving := ent.removing
	r.mu.Unlock()

	reachable, rErr := r.provider.Reachable(ctx, id, path)
	if rErr != nil {
		reachable = false
	}

	_, hasHead, hBroken, hErr := inspectProviderHead(ctx, partRefs)
	if hErr != nil {
		return hErr
	}
	if hBroken {
		return &reference.CorruptError{Location: "HEAD", Detail: "corrupt linked worktree HEAD"}
	}
	if !unfinalizedAdd && !alreadyRemoving && (partRefs == nil || !hasHead) {
		return &reference.CorruptError{Location: "HEAD", Detail: "missing linked worktree HEAD or private reference store"}
	}

	if partRefs != nil || ws != nil || idx != nil || st != nil {
		r.mu.Lock()
		wt, wErr := r.buildSessionLocked(id, path, ws, idx, partRefs, false, st, coord, false, "", reachable)
		r.mu.Unlock()
		if wErr != nil {
			return wErr
		}

		if !opts.Force {
			if lErr := worktree.CheckWouldLoseWork(ctx, wt); lErr != nil {
				return lErr
			}
		} else {
			if _, iErr := wt.Index(ctx); iErr != nil {
				return iErr
			}
			if _, oErr := wt.OperationState(ctx); oErr != nil {
				return oErr
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	// Mark removal in progress and close open part handles before unlinking storage.
	r.mu.Lock()
	cur, ok := r.linked[id]
	if !ok {
		r.mu.Unlock()
		return &worktree.NotRegisteredError{Name: id}
	}
	cur.removing = true
	curWS := cur.ws
	curIdx := cur.idx
	curPrivRefs := cur.privRefs
	curState := cur.state
	cur.ws = nil
	cur.idx = nil
	cur.privRefs = nil
	cur.partRefs = nil
	cur.state = nil
	r.mu.Unlock()

	var (
		seen    []io.Closer
		ignored []error
	)
	closeWorktreeParts(&seen, &ignored, curWS, curIdx, curPrivRefs, curState, true)

	removedPaths, rmErr := r.provider.RemoveLinked(context.WithoutCancel(ctx), id, path)
	if rmErr != nil {
		return &worktree.WorkspaceError{
			Kind:  worktree.ErrStorageFailure,
			Op:    fmt.Sprintf("remove (removed=%v)", removedPaths),
			Path:  path,
			Cause: rmErr,
		}
	}

	r.mu.Lock()
	delete(r.linked, id)
	r.mu.Unlock()
	return nil
}

func closeReplacedWorkspace(oldWS, newWS worktree.Workspace) {
	if oldWS == nil {
		return
	}
	oldCloser, ok := worktree.UnwrapWorkspaceAs[io.Closer](oldWS)
	if !ok || oldCloser == nil {
		return
	}
	if newWS != nil {
		if newCloser, hasNew := worktree.UnwrapWorkspaceAs[io.Closer](newWS); hasNew && newCloser != nil {
			if reflect.ValueOf(oldCloser).Comparable() && reflect.ValueOf(newCloser).Comparable() && oldCloser == newCloser {
				return
			}
		}
	}
	_ = oldCloser.Close()
}

// PruneWorktrees unregisters unlocked unreachable linked registrations whose
// index is absent or dated no later than cutoff, reporting both withdrawn and
// retained registrations.
func (r *ProviderRegistry) PruneWorktrees(ctx context.Context, cutoff time.Time) (worktree.PruneResult, error) {
	if ctx == nil {
		panic("repository: nil context.Context in ProviderRegistry.PruneWorktrees is misuse")
	}
	if err := ctx.Err(); err != nil {
		return worktree.PruneResult{}, err
	}
	cutoff = worktree.NormalizePruneCutoff(cutoff)

	r.opMu.Lock()
	defer r.opMu.Unlock()

	r.mu.Lock()
	if r.closed {
		p := r.mainPath
		r.mu.Unlock()
		return worktree.PruneResult{}, r.closedError("prune", p)
	}
	snap := r.sortedLinkedSnapshotLocked()
	r.mu.Unlock()

	var (
		res          worktree.PruneResult
		firstReadErr error
	)
	for i, ent := range snap {
		if err := ctx.Err(); err != nil {
			for _, rem := range snap[i:] {
				res.Unattempted = append(res.Unattempted, rem.id)
			}
			return res, err
		}
		if ent.locked {
			res.Retained = append(res.Retained, worktree.RetainedWorktreeInfo{
				ID:         ent.id,
				Path:       ent.path,
				Reason:     worktree.PruneKeepLocked,
				LockReason: ent.lockReason,
			})
			continue
		}
		reachable, rErr := r.provider.Reachable(ctx, ent.id, ent.path)
		if rErr != nil {
			res.Retained = append(res.Retained, worktree.RetainedWorktreeInfo{
				ID:     ent.id,
				Path:   ent.path,
				Reason: worktree.PruneKeepUnreadable,
				Err:    rErr,
			})
			if firstReadErr == nil {
				firstReadErr = rErr
			}
			continue
		}
		if reachable {
			res.Retained = append(res.Retained, worktree.RetainedWorktreeInfo{
				ID:     ent.id,
				Path:   ent.path,
				Reason: worktree.PruneKeepReachable,
			})
			continue
		}

		var idxSnap index.Snapshot
		if ent.idx != nil {
			var iErr error
			idxSnap, iErr = ent.idx.ReadIndex(ctx)
			if iErr != nil {
				res.Retained = append(res.Retained, worktree.RetainedWorktreeInfo{
					ID:     ent.id,
					Path:   ent.path,
					Reason: worktree.PruneKeepUnreadable,
					Err:    iErr,
				})
				if firstReadErr == nil {
					firstReadErr = iErr
				}
				continue
			}
			if idxSnap.Present && idxSnap.HasMTime {
				idxModTime := time.Unix(int64(idxSnap.MTimeSec), int64(idxSnap.MTimeNsec)).UTC()
				if idxModTime.After(cutoff) {
					res.Retained = append(res.Retained, worktree.RetainedWorktreeInfo{
						ID:     ent.id,
						Path:   ent.path,
						Reason: worktree.PruneKeepNewerThanCutoff,
					})
					continue
				}
			}
		}

		// Verify remaining roots (HEAD and operation state) decode before pruning.
		_, _, hBroken, hErr := inspectProviderHead(ctx, ent.partRefs)
		rootErr := hErr
		if rootErr == nil && hBroken {
			rootErr = &reference.CorruptError{Location: "HEAD", Detail: "corrupt HEAD"}
		}
		if rootErr == nil && ent.state != nil {
			r.mu.Lock()
			wt, wErr := r.buildSessionLocked(ent.id, ent.path, nil, ent.idx, ent.partRefs, false, ent.state, ent.coord, false, "", false)
			r.mu.Unlock()
			if wErr != nil {
				rootErr = wErr
			} else if _, oErr := wt.OperationState(ctx); oErr != nil {
				rootErr = oErr
			}
		}
		if rootErr != nil {
			res.Retained = append(res.Retained, worktree.RetainedWorktreeInfo{
				ID:     ent.id,
				Path:   ent.path,
				Reason: worktree.PruneKeepUnreadable,
				Err:    rootErr,
			})
			if firstReadErr == nil {
				firstReadErr = rootErr
			}
			continue
		}

		r.mu.Lock()
		cur, ok := r.linked[ent.id]
		if !ok {
			r.mu.Unlock()
			continue
		}
		if cur.locked {
			reason := cur.lockReason
			r.mu.Unlock()
			res.Retained = append(res.Retained, worktree.RetainedWorktreeInfo{
				ID:         ent.id,
				Path:       ent.path,
				Reason:     worktree.PruneKeepLocked,
				LockReason: reason,
			})
			continue
		}
		cur.removing = true
		curWS := cur.ws
		curIdx := cur.idx
		curPrivRefs := cur.privRefs
		curState := cur.state
		cur.ws = nil
		cur.idx = nil
		cur.privRefs = nil
		cur.partRefs = nil
		cur.state = nil
		r.mu.Unlock()

		var (
			seen    []io.Closer
			ignored []error
		)
		closeWorktreeParts(&seen, &ignored, curWS, curIdx, curPrivRefs, curState, true)

		if _, rmErr := r.provider.RemoveLinked(context.WithoutCancel(ctx), ent.id, ent.path); rmErr != nil {
			res.Failed = append(res.Failed, ent.id)
			for _, rem := range snap[i+1:] {
				res.Unattempted = append(res.Unattempted, rem.id)
			}
			return res, &worktree.WorkspaceError{
				Kind:  worktree.ErrStorageFailure,
				Op:    "prune",
				Path:  ent.path,
				Cause: rmErr,
			}
		}

		r.mu.Lock()
		delete(r.linked, ent.id)
		r.mu.Unlock()
		res.Withdrawn = append(res.Withdrawn, worktree.PrunedWorktree{
			ID:   ent.id,
			Path: ent.path,
		})
	}
	return res, firstReadErr
}
