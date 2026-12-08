// Package repository coordinates an object store, a reference store, and zero
// or more attached worktree sessions under a single hash format. It enforces
// cross-store invariants that individual stores cannot check alone: format
// coherence across parts, referential integrity for committed reference
// targets, cross-worktree checked-out branch protection, and unified
// reachability root collection. Use package git or gitdir to open on-disk .git
// repositories, or assemble a [Repository] directly with [New] over in-memory
// or custom backends from stores/*.
//
// # Start Here
//
//   - [New], [NewContext], and [Repository.Close]: assemble a [Repository]
//     from any object store, reference store, and [Options] (use
//     [DefaultOptions] for standard HEAD defaults) and release attached stores
//     and worktrees when done.
//   - [Repository.Objects] and [Repository.References]: access the validated
//     object and reference stores, with [Repository.RawObjects] and
//     [Repository.RawReferences] for unfiltered inspection.
//   - [Repository.Worktree], [Repository.Worktrees], and
//     [Repository.AddWorktree]: obtain or manage attached worktree sessions
//     backed by a [WorktreeRegistry] or [WorktreeManager].
//   - [Repository.IngestPack] and [Repository.FetchPromised]: ingest incoming
//     pack streams and materialize missing promisor objects.
//   - [Repository.ReachabilityRoots] and [Repository.RootSource]: collect
//     reachability roots across references, reflogs, and attached worktrees for
//     garbage collection or repacking.
package repository

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/worktree"
)

// Options configures a [Repository] assembled by [New] or [NewContext].
//
// Zero-value scalar and function fields carry literal false/absent semantics
// (no ImplicitHead, no TargetKindRule, no HistoryPolicy); [DefaultOptions]
// supplies standard Git defaults (`ImplicitHead: "HEAD"`).
type Options struct {
	Object             ObjectOptions
	ReferenceValidator reference.Validator
	TargetKindRule     reference.TargetKindRule
	HistoryPolicy      reflog.HistoryPolicy
	TransactionHook    reference.TransactionHook
	Registry           WorktreeRegistry
	MappingTable       translate.MappingTable
	ImplicitHead       reference.Name
	ExtraRootSources   []gc.RootSource
}

// DefaultOptions returns standard repository options with ImplicitHead set to
// `"HEAD"`.
func DefaultOptions() Options {
	return Options{
		ImplicitHead: reference.MustNewName("HEAD"),
	}
}

// Repository coordinates an [object.Store], a [reference.Store], an optional
// [WorktreeRegistry], and an optional [translate.MappingTable] under one
// [object.Format].
type Repository struct {
	format          object.Format
	baseObjs        object.Store
	decoratedObjs   *repoObjectStore
	rawObjs         *repoObjectStore
	objValidator    object.Validator
	promisorFetcher promisor.Fetcher

	baseRefs          reference.Store
	baseRefFallbackID reference.StoreID
	decoratedRefs     *repoRefStore
	refValidator      reference.Validator
	targetKindRule    reference.TargetKindRule
	historyPolicy     reflog.HistoryPolicy
	txHook            reference.TransactionHook

	registry     WorktreeRegistry
	mappingTable translate.MappingTable
	implicitHead reference.Name
	extraRoots   []gc.RootSource

	closeMu sync.Mutex
	closed  bool
}

// New assembles a [Repository] from coherent parts without probing `HEAD`,
// scanning references, reading configuration, or mutating any store.
func New(objs object.Store, refs reference.Store, opts Options) (*Repository, error) {
	return NewContext(context.Background(), objs, refs, opts)
}

// NewContext assembles a [Repository] under ctx, failing immediately with
// ctx.Err before reading any part when ctx is already cancelled.
func NewContext(ctx context.Context, objs object.Store, refs reference.Store, opts Options) (*Repository, error) {
	if ctx == nil {
		panic("repository: nil context.Context in NewContext is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fn, ok := opts.Object.PromisorFetcher.(promisor.FetcherFunc); ok && fn == nil {
		opts.Object.PromisorFetcher = nil
	}
	if fn, ok := opts.Object.PromisorSizeFetcher.(promisor.SizeFetcherFunc); ok && fn == nil {
		opts.Object.PromisorSizeFetcher = nil
	}
	opts.ReferenceValidator = reference.NormalizeValidator(opts.ReferenceValidator)
	if fn, ok := opts.HistoryPolicy.(reflog.HistoryPolicyFunc); ok && fn == nil {
		opts.HistoryPolicy = nil
	}
	if fn, ok := opts.TransactionHook.(reference.TransactionHookFunc); ok && fn == nil {
		opts.TransactionHook = nil
	}

	if objs == nil {
		return nil, &InconsistentPartsError{
			Part:   "objects",
			Reason: "nil object.Store",
		}
	}
	if refs == nil {
		return nil, &InconsistentPartsError{
			Part:   "references",
			Reason: "nil reference.Store",
		}
	}
	format := objs.Format()
	if !format.Valid() {
		return nil, &InconsistentPartsError{
			Part:         "objects",
			ActualFormat: format,
			Reason:       "object.Store has unset or invalid hash format",
		}
	}
	refFormat := refs.Format()
	if !refFormat.Valid() || refFormat != format {
		return nil, &InconsistentPartsError{
			Part:           "references",
			ExpectedFormat: format,
			ActualFormat:   refFormat,
			Reason:         fmt.Sprintf("reference.Store hash format %q disagrees with object.Store format %q", refFormat, format),
		}
	}
	var wrappedReader object.Reader
	if opts.Object.WrapReader != nil {
		wrappedReader = opts.Object.WrapReader(objs)
		if wrappedReader == nil {
			return nil, &InconsistentPartsError{
				Part:           "read-objects",
				ExpectedFormat: format,
				Reason:         "WrapReader returned nil object.Reader",
			}
		}
		if fmtGetter, ok := object.UnwrapAs[object.Formatter](wrappedReader); ok {
			roFormat := fmtGetter.Format()
			if !roFormat.Valid() || roFormat != format {
				return nil, &InconsistentPartsError{
					Part:           "read-objects",
					ExpectedFormat: format,
					ActualFormat:   roFormat,
					Reason:         fmt.Sprintf("WrapReader hash format %q disagrees with object.Store format %q", roFormat, format),
				}
			}
		}
	}
	if opts.MappingTable != nil {
		stFmt := opts.MappingTable.StorageFormat()
		if !stFmt.Valid() || stFmt != format {
			return nil, &InconsistentPartsError{
				Part:           "mapping-table",
				ExpectedFormat: format,
				ActualFormat:   stFmt,
				Reason:         fmt.Sprintf("MappingTable storage format %q disagrees with object.Store format %q", stFmt, format),
			}
		}
		compatFmt := opts.MappingTable.CompatFormat()
		if !compatFmt.Valid() || compatFmt == format {
			return nil, &InconsistentPartsError{
				Part:           "mapping-table",
				ExpectedFormat: format,
				ActualFormat:   compatFmt,
				Reason:         fmt.Sprintf("MappingTable compatibility format %q must be valid and distinct from storage format %q", compatFmt, format),
			}
		}
	}
	if !opts.ImplicitHead.IsZero() {
		if _, err := reference.NewName(opts.ImplicitHead.String()); err != nil {
			return nil, err
		}
	}
	if opts.Registry == nil {
		if wsr, ok := reference.UnwrapAs[WorktreeStorageReporter](refs); ok {
			hasWT, err := wsr.HasDeclaredWorktrees()
			if err != nil {
				return nil, err
			}
			if hasWT {
				return nil, &InconsistentPartsError{
					Part:           "worktree-registry",
					ExpectedFormat: format,
					ActualFormat:   format,
					Reason:         "storage declares associated worktrees but Registry was omitted",
				}
			}
		}
	}

	var extraRoots []gc.RootSource
	if len(opts.ExtraRootSources) > 0 {
		extraRoots = make([]gc.RootSource, 0, len(opts.ExtraRootSources))
		for _, src := range opts.ExtraRootSources {
			if src == nil {
				continue
			}
			if fn, ok := src.(gc.RootSourceFunc); ok && fn == nil {
				continue
			}
			if fn, ok := src.(reference.RootSourceFunc); ok && fn == nil {
				continue
			}
			extraRoots = append(extraRoots, src)
		}
	}

	baseRefFallbackID := reference.NewStoreID()
	repo := &Repository{
		format:            format,
		baseObjs:          objs,
		objValidator:      opts.Object.Validator,
		promisorFetcher:   opts.Object.PromisorFetcher,
		baseRefs:          refs,
		baseRefFallbackID: baseRefFallbackID,
		refValidator:      opts.ReferenceValidator,
		targetKindRule:    opts.TargetKindRule,
		historyPolicy:     opts.HistoryPolicy,
		txHook:            opts.TransactionHook,
		registry:          opts.Registry,
		mappingTable:      opts.MappingTable,
		implicitHead:      opts.ImplicitHead,
		extraRoots:        extraRoots,
	}
	repo.decoratedObjs, repo.rawObjs = buildObjectStores(repo, wrappedReader, opts.Object)
	repo.decoratedRefs = &repoRefStore{
		repo:       repo,
		base:       refs,
		fallbackID: baseRefFallbackID,
	}
	if binder, ok := opts.Registry.(Binder); ok && binder != nil {
		if err := binder.BindRepository(repo); err != nil {
			return nil, err
		}
	}
	return repo, nil
}

var _ io.Closer = (*Repository)(nil)

func closeOnce(seen *[]io.Closer, errs *[]error, c io.Closer) {
	if c == nil {
		return
	}
	if reflect.ValueOf(c).Comparable() {
		for _, prev := range *seen {
			if reflect.ValueOf(prev).Comparable() && reflect.ValueOf(c).Comparable() && prev == c {
				return
			}
		}
		*seen = append(*seen, c)
	}
	if err := c.Close(); err != nil {
		*errs = append(*errs, err)
	}
}

func closeRefStoreOnce(seen *[]io.Closer, errs *[]error, refs reference.Store) {
	if refs == nil {
		return
	}
	if c, ok := reference.UnwrapAs[io.Closer](refs); ok {
		closeOnce(seen, errs, c)
		return
	}
	if pp, ok := reference.UnwrapAs[partition.Provider](refs); ok && pp != nil {
		priv, shared := pp.Partitions()
		if priv != nil && !sameRefStoreToken(priv, refs) {
			closeRefStoreOnce(seen, errs, priv)
		}
		if shared != nil && !sameRefStoreToken(shared, refs) {
			closeRefStoreOnce(seen, errs, shared)
		}
	}
}

func closeLinkedWorktreeRefs(r *Repository, seen *[]io.Closer, errs *[]error, refs reference.Store) {
	if refs == nil || sameRefStoreToken(refs, r.decoratedRefs) || sameRefStoreToken(refs, r.baseRefs) {
		return
	}
	refs = stripRepoRefStore(refs, r, 0)
	if refs == nil || sameRefStoreToken(refs, r.baseRefs) {
		return
	}
	if c, ok := reference.UnwrapAs[io.Closer](refs); ok {
		closeOnce(seen, errs, c)
		return
	}
	if pp, ok := reference.UnwrapAs[partition.Provider](refs); ok && pp != nil {
		priv, _ := pp.Partitions()
		if priv != nil && !sameRefStoreToken(priv, refs) {
			closeRefStoreOnce(seen, errs, priv)
		}
		return
	}
	closeRefStoreOnce(seen, errs, refs)
}

func collectReaderUnwrapChain(start object.Reader) []object.Reader {
	if start == nil {
		return nil
	}
	nodes := make([]object.Reader, 0, 4)
	for cur, hops := start, 0; cur != nil && hops < maxReaderCapabilityHops; cur, hops = object.UnwrapStore(cur), hops+1 {
		nodes = append(nodes, cur)
	}
	return nodes
}

func readerNodesAboveBase(wrapped, base object.Reader) []object.Reader {
	nodes := collectReaderUnwrapChain(wrapped)
	if len(nodes) == 0 || base == nil {
		return nodes
	}
	for i, cur := range nodes {
		if object.SameReader(cur, base) {
			return nodes[:i]
		}
	}
	if !reflect.ValueOf(base).Comparable() {
		baseNodes := collectReaderUnwrapChain(base)
		if len(baseNodes) > 0 && len(nodes) > len(baseNodes) {
			return nodes[:len(nodes)-len(baseNodes)]
		}
	}
	return nodes
}

func closeWorktreeParts(
	seen *[]io.Closer,
	errs *[]error,
	ws worktree.Workspace,
	idx index.Store,
	refs reference.Store,
	state worktree.StateSource,
	closeRefs bool,
) {
	if ws != nil {
		if c, ok := worktree.UnwrapWorkspaceAs[io.Closer](ws); ok {
			closeOnce(seen, errs, c)
		}
	}
	if idx != nil {
		if c, ok := index.UnwrapAs[io.Closer](idx); ok {
			closeOnce(seen, errs, c)
		}
	}
	if closeRefs && refs != nil {
		closeRefStoreOnce(seen, errs, refs)
	}
	if state != nil {
		if c, ok := state.(io.Closer); ok {
			closeOnce(seen, errs, c)
		}
	}
}

// Close closes any closable [WorktreeRegistry], worktree session parts,
// [object.Store], [reference.Store], and [translate.MappingTable] resources
// attached to r, deduplicating shared [io.Closer] instances and joining any
// close errors. Close is idempotent and safe to call on a nil receiver.
func (r *Repository) Close() error {
	if r == nil {
		return nil
	}
	r.closeMu.Lock()
	defer r.closeMu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true

	var (
		seen []io.Closer
		errs []error
	)
	if r.registry != nil {
		if c, ok := r.registry.(io.Closer); ok && c != nil {
			closeOnce(&seen, &errs, c)
		} else {
			bg := context.Background()
			if mainWT, err := r.registry.MainWorktree(bg); err == nil && mainWT != nil {
				closeWorktreeParts(&seen, &errs, mainWT.Workspace(), mainWT.IndexStore(), nil, mainWT.StateSource(), false)
			}
			if linkedWTs, err := r.registry.LinkedWorktrees(bg); err == nil {
				for _, wt := range linkedWTs {
					if wt != nil {
						closeWorktreeParts(&seen, &errs, wt.Workspace(), wt.IndexStore(), nil, wt.StateSource(), false)
						closeLinkedWorktreeRefs(r, &seen, &errs, wt.References())
					}
				}
			}
		}
	}
	if r.decoratedObjs != nil && r.decoratedObjs.hasReaderChain {
		for _, cur := range readerNodesAboveBase(r.decoratedObjs.reader, r.baseObjs) {
			if c, ok := cur.(io.Closer); ok {
				closeOnce(&seen, &errs, c)
			}
		}
	}
	if r.baseObjs != nil {
		if c, ok := object.UnwrapAs[io.Closer](r.baseObjs); ok {
			closeOnce(&seen, &errs, c)
		}
	}
	closeRefStoreOnce(&seen, &errs, r.baseRefs)
	if r.mappingTable != nil {
		if c, ok := r.mappingTable.(io.Closer); ok {
			closeOnce(&seen, &errs, c)
		}
	}
	return errors.Join(errs...)
}

// Format returns the hash algorithm shared by the repository's parts.
func (r *Repository) Format() object.Format {
	if r == nil {
		return 0
	}
	return r.format
}

// ImplicitHead returns the configured [Options.ImplicitHead] reference name (or
// the zero [reference.Name] when unset).
func (r *Repository) ImplicitHead() reference.Name {
	if r == nil {
		return reference.Name{}
	}
	return r.implicitHead
}

// Objects returns the repository's decorated [object.Store], applying any
// configured [ObjectOptions.WrapReader], [promisor.Fetcher], and
// [ObjectOptions.Validator] while preserving optional capabilities via
// [object.UnwrapAs].
func (r *Repository) Objects() object.Store {
	if r == nil || r.decoratedObjs == nil {
		return nil
	}
	return r.decoratedObjs
}

// RawObjects returns a local-first [object.Store] reading directly from the
// underlying store without [ObjectOptions.WrapReader] replacement or on-demand
// promisor fetching, while still enforcing [ObjectOptions.Validator] on writes.
func (r *Repository) RawObjects() object.Store {
	if r == nil || r.rawObjs == nil {
		return nil
	}
	return r.rawObjs
}

// References returns the repository's guarded [reference.Store] enforcing
// framing, cancellation, [Options.ReferenceValidator], held-target,
// [Options.TargetKindRule], checked-out-branch, [Options.HistoryPolicy], and
// [Options.TransactionHook] invariants.
func (r *Repository) References() reference.Store {
	if r == nil || r.decoratedRefs == nil {
		return nil
	}
	return r.decoratedRefs
}

// RawReferences returns the underlying [reference.Store] supplied at assembly.
func (r *Repository) RawReferences() reference.Store {
	if r == nil {
		return nil
	}
	return r.baseRefs
}

// MappingTable returns the cross-hash [translate.MappingTable] configured on r,
// or nil when hash translation is disabled.
func (r *Repository) MappingTable() translate.MappingTable {
	if r == nil {
		return nil
	}
	return r.mappingTable
}

// Worktree returns the attached main [*worktree.Worktree], or `(nil, nil)` when
// no [WorktreeRegistry] is configured or the repository is bare.
func (r *Repository) Worktree(ctx context.Context) (*worktree.Worktree, error) {
	if ctx == nil {
		panic("repository: nil context.Context in Worktree is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.registry == nil {
		return nil, nil
	}
	wt, err := r.registry.MainWorktree(ctx)
	if err != nil || wt == nil {
		return nil, err
	}
	if wt.Format() != r.format {
		return nil, &InconsistentPartsError{
			Part:           "worktree",
			ExpectedFormat: r.format,
			ActualFormat:   wt.Format(),
			Reason:         "main worktree hash format disagrees with repository",
		}
	}
	return wt, nil
}

// Worktrees returns the attached linked worktrees, or `(nil, nil)` when no
// [WorktreeRegistry] is configured.
func (r *Repository) Worktrees(ctx context.Context) ([]*worktree.Worktree, error) {
	if ctx == nil {
		panic("repository: nil context.Context in Worktrees is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.registry == nil {
		return nil, nil
	}
	wts, err := r.registry.LinkedWorktrees(ctx)
	if err != nil {
		return nil, err
	}
	for _, wt := range wts {
		if wt != nil && wt.Format() != r.format {
			return nil, &InconsistentPartsError{
				Part:           "worktree",
				ExpectedFormat: r.format,
				ActualFormat:   wt.Format(),
				Reason:         fmt.Sprintf("linked worktree %q hash format disagrees with repository", wt.ID()),
			}
		}
	}
	return slices.Clone(wts), nil
}

// RequireRegistry returns the repository's [WorktreeRegistry], or fails with
// [*object.CapabilityUnavailableError] when none is attached.
func (r *Repository) RequireRegistry(op string) (WorktreeRegistry, error) {
	if r.registry == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "worktree-registry",
			Subject:    op,
		}
	}
	return r.registry, nil
}

// RequireWorktree returns the repository's main [*worktree.Worktree], failing
// with [*object.CapabilityUnavailableError] when no [WorktreeRegistry] is
// attached or [*MissingContextError] when the repository has no main worktree.
func (r *Repository) RequireWorktree(ctx context.Context, op string) (*worktree.Worktree, error) {
	if ctx == nil {
		panic("repository: nil context.Context in RequireWorktree is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reg, err := r.RequireRegistry(op)
	if err != nil {
		return nil, err
	}
	wt, err := reg.MainWorktree(ctx)
	if err != nil {
		return nil, err
	}
	if wt == nil {
		return nil, &MissingContextError{
			Operation: op,
			Missing:   "worktree",
		}
	}
	if wt.Format() != r.format {
		return nil, &InconsistentPartsError{
			Part:           "worktree",
			ExpectedFormat: r.format,
			ActualFormat:   wt.Format(),
			Reason:         "main worktree hash format disagrees with repository",
		}
	}
	return wt, nil
}

// ResolveImplicitHead looks up [Options.ImplicitHead] on
// [Repository.References], reporting [*MissingContextError] when ImplicitHead
// is unset or absent in the reference store without inventing `HEAD`.
func (r *Repository) ResolveImplicitHead(ctx context.Context, op string) (reference.Value, error) {
	if ctx == nil {
		panic("repository: nil context.Context in ResolveImplicitHead is misuse")
	}
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	if r.implicitHead.IsZero() {
		return reference.Value{}, &MissingContextError{
			Operation: op,
			Missing:   "HEAD",
		}
	}
	val, err := r.References().Lookup(ctx, r.implicitHead)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return reference.Value{}, &MissingContextError{
				Operation: op,
				Missing:   r.implicitHead.String(),
			}
		}
		return reference.Value{}, err
	}
	return val, nil
}

// FetchPromised explicitly fetches ids through the configured
// [ObjectOptions.PromisorFetcher], failing with
// [*object.CapabilityUnavailableError] when no fetcher is configured.
func (r *Repository) FetchPromised(ctx context.Context, ids ...object.ID) error {
	if ctx == nil {
		panic("repository: nil context.Context in FetchPromised is misuse")
	}
	seen := make(map[object.ID]struct{}, len(ids))
	unique := make([]object.ID, 0, len(ids))
	for _, id := range ids {
		if err := object.ValidateLookupID(r.format, id); err != nil {
			return err
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.promisorFetcher == nil {
		return &object.CapabilityUnavailableError{
			Capability: "promisor-fetcher",
			Subject:    "fetch-promised",
		}
	}
	if len(unique) == 0 {
		return nil
	}
	return r.promisorFetcher.Fetch(ctx, unique...)
}

// IngestPack streams packStream through [pack.Ingest], wiring the repository's
// hash format, underlying raw object store, local-first [Repository.RawObjects]
// base source, and [ObjectOptions.Validator] admission policy.
func (r *Repository) IngestPack(ctx context.Context, packStream io.Reader, opts PackIngestOptions) (pack.IngestResult, error) {
	if ctx == nil {
		panic("repository: nil context.Context in IngestPack is misuse")
	}
	if packStream == nil {
		panic("repository: nil io.Reader in IngestPack is misuse")
	}
	if err := ctx.Err(); err != nil {
		return pack.IngestResult{}, err
	}
	ingOpts := pack.IngestOptions{
		Store:                 r.baseObjs,
		BaseSource:            r.RawObjects(),
		AllowThin:             opts.AllowThin,
		RecordEntries:         opts.RecordEntries,
		FixThin:               opts.FixThin,
		ExternalBaseAdmission: opts.ExternalBaseAdmission,
		Policy:                object.ChainValidators(r.objValidator, opts.Policy),
		MaxInputBytes:         opts.MaxInputBytes,
		MaxWholeObjectBytes:   opts.MaxWholeObjectBytes,
		MaxDeltaResultBytes:   opts.MaxDeltaResultBytes,
		MaxDeltaChainDepth:    opts.MaxDeltaChainDepth,
		MaxWorkspaceBytes:     opts.MaxWorkspaceBytes,
		Backing:               opts.Backing,
		FixedThinDest:         opts.FixedThinDest,
	}
	res, err := pack.Ingest(ctx, r.format, packStream, ingOpts)
	if err != nil {
		return pack.IngestResult{}, err
	}
	return *res, nil
}

// WrapWorktreeReferences decorates a worktree's [reference.Store] view with r's
// admission, held-target, target-kind, checked-out-branch, history-policy, and
// transaction-hook guards while preserving [reference.UnwrapAs] capabilities.
func (r *Repository) WrapWorktreeReferences(view reference.Store) (reference.Store, error) {
	if view == nil {
		return nil, &InconsistentPartsError{
			Part:           "worktree-references",
			ExpectedFormat: r.format,
			Reason:         "nil worktree reference.Store",
		}
	}
	vFmt := view.Format()
	if !vFmt.Valid() || vFmt != r.format {
		return nil, &InconsistentPartsError{
			Part:           "worktree-references",
			ExpectedFormat: r.format,
			ActualFormat:   vFmt,
			Reason:         fmt.Sprintf("worktree reference.Store hash format %q disagrees with repository format %q", vFmt, r.format),
		}
	}
	if rs, ok := view.(*repoRefStore); ok && rs.repo == r {
		return view, nil
	}
	fbID := reference.NewStoreID()
	if sameRefStoreToken(reference.RawView(view), reference.RawView(r.baseRefs)) {
		fbID = r.baseRefFallbackID
	}
	return &repoRefStore{
		repo:       r,
		base:       view,
		fallbackID: fbID,
	}, nil
}
