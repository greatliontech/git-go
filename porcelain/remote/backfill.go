package remote

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
)

// BackfillOptions configures [Backfill] using plain scalar fields paired with
// [DefaultBackfillOptions] (`MinBatchSize: 50000`, `IncludeEdges: true`,
// `UseHead: true`).
type BackfillOptions struct {
	Objects             object.Reader
	References          reference.Reader
	HeadRef             reference.Name
	PromisorFetcher     promisor.Fetcher
	Walk                revision.WalkDefinition
	Filter              revision.ObjectFilter
	SparsePatternParser pattern.PathPatternParser
	SparseSelection     revision.SparseSelection
	RestrictSparse      bool
	MinBatchSize        int
	IncludeEdges        bool
	UseHead             bool
	Events              transport.EventSink
}

// DefaultBackfillOptions returns standard [BackfillOptions] (`HeadRef: "HEAD"`,
// `MinBatchSize: 50000`, `IncludeEdges: true`, `UseHead: true`).
func DefaultBackfillOptions() BackfillOptions {
	return BackfillOptions{
		HeadRef:      reference.MustNewName("HEAD"),
		MinBatchSize: 50000,
		IncludeEdges: true,
		UseHead:      true,
	}
}

// BackfillBatchRecord summarizes one sequential promised-blob fetch batch
// executed by [Backfill].
type BackfillBatchRecord struct {
	RequestedIDs []object.ID
	Completed    bool
}

// BackfillResult summarizes all completed and unrequested batches of a
// [Backfill] operation.
type BackfillResult struct {
	Batches          []BackfillBatchRecord
	UnrequestedBatch []object.ID
}

type backfillTreeAdapter struct {
	object.Tree
	parent *backfillBlobSuppressingReader
}

func (t backfillTreeAdapter) Entries(ctx context.Context) ([]object.Entry, error) {
	entries, err := t.Tree.Entries(ctx)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.Mode() != object.ModeDir && e.Mode() != object.ModeGitlink {
			t.parent.knownBlobs[e.TargetID()] = true
		}
	}
	return entries, nil
}

// backfillBlobSuppressingReader wraps `base` so tree and commit lookups preserve
// `ctx` (permitting on-miss tree hydration in `tree:0` clones), while blob
// lookups discovered in tree entries run under `promisor.WithoutFetch(ctx)` and
// synthesize a placeholder `KindBlob` handle when promised-absent so
// [revision.WalkObjects] emits accepted missing blobs with their canonical
// paths without triggering one-by-one blob downloads during traversal.
type backfillBlobSuppressingReader struct {
	base         object.Reader
	knownBlobs   map[object.ID]bool
	missingBlobs map[object.ID]bool
}

func (r *backfillBlobSuppressingReader) UnwrapDecorator() any {
	return r.base
}

func (r *backfillBlobSuppressingReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if !r.knownBlobs[id] {
		obj, err := r.base.Object(ctx, id)
		if err != nil {
			return nil, err
		}
		if tr, ok := obj.(object.Tree); ok {
			return backfillTreeAdapter{Tree: tr, parent: r}, nil
		}
		return obj, nil
	}

	noFetchCtx := promisor.WithoutFetch(ctx)
	obj, err := r.base.Object(noFetchCtx, id)
	if err == nil {
		if _, szErr := obj.Size(noFetchCtx); szErr == nil {
			return obj, nil
		} else {
			err = szErr
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	if errors.Is(err, promisor.ErrPromised) {
		r.missingBlobs[id] = true
		return object.NewLazyObject(id, object.KindBlob, nil, r.base)
	}
	if errors.Is(err, object.ErrNotFound) {
		_, isProm, pErr := promisor.IsPromised(noFetchCtx, r.base, id)
		if pErr != nil {
			return nil, pErr
		}
		if !isProm {
			return nil, err
		}
		r.missingBlobs[id] = true
		return object.NewLazyObject(id, object.KindBlob, nil, r.base)
	}
	return nil, err
}

// Backfill walks the selected commits' trees by path, groups missing promised
// blob IDs in canonical path order, and fetches them sequentially in batches of
// at least `MinBatchSize` (plus any final remainder) without mutating
// references, index, or worktree.
func Backfill(ctx context.Context, opts BackfillOptions) (BackfillResult, error) {
	if ctx == nil {
		panic("remote: nil context.Context in Backfill is misuse")
	}
	// 1. Validate options BEFORE any repository read!
	if opts.MinBatchSize < 0 {
		return BackfillResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("negative MinBatchSize %d", opts.MinBatchSize), nil)
	}
	if opts.Walk.Options.Follow != nil {
		return BackfillResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", "single-file rename following cannot be used with backfill", nil)
	}
	if fn, ok := opts.Walk.Options.Predicate.(revision.SelectionPredicateFunc); opts.Walk.Options.Predicate != nil && (!ok || fn != nil) {
		return BackfillResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", "commit diff/content selection predicates cannot be used with backfill", nil)
	}
	if !opts.Filter.IsZero() && isUnsupportedBackfillFilter(opts.Filter) {
		return BackfillResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", "blob size limits and non-path-compatible filters cannot be used with backfill", nil)
	}
	if opts.Objects == nil {
		return BackfillResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", "Backfill requires a non-nil object.Reader", nil)
	}
	if opts.PromisorFetcher == nil {
		return BackfillResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", "Backfill requires a non-nil promisor.Fetcher", nil)
	}
	if fn, ok := opts.PromisorFetcher.(promisor.FetcherFunc); ok && fn == nil {
		return BackfillResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", "typed-nil promisor.FetcherFunc", nil)
	}
	if fn, ok := opts.SparsePatternParser.(pattern.PathPatternParserFunc); ok && fn == nil {
		return BackfillResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", "typed-nil pattern.PathPatternParserFunc", nil)
	}
	walkDef := opts.Walk
	if opts.IncludeEdges {
		walkDef.Options.Boundary = true
	}
	if err := revision.ValidateWalkDefinition(walkDef); err != nil {
		return BackfillResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", err.Error(), err)
	}
	var activeFilter revision.ObjectFilter
	if opts.RestrictSparse && opts.SparseSelection != nil {
		sf, sfErr := revision.FilterSparseSelection(opts.SparseSelection)
		if sfErr != nil {
			return BackfillResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", sfErr.Error(), sfErr)
		}
		activeFilter = sf
	}
	if !opts.Filter.IsZero() {
		if activeFilter.IsZero() {
			activeFilter = opts.Filter
		} else {
			comb, cErr := revision.FilterCombine(activeFilter, opts.Filter)
			if cErr != nil {
				return BackfillResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", cErr.Error(), cErr)
			}
			activeFilter = comb
		}
	}
	if err := ctx.Err(); err != nil {
		return BackfillResult{}, err
	}

	if opts.UseHead && len(walkDef.Starts) == 0 && walkDef.Symmetric == nil && walkDef.Reflog == nil && opts.References != nil {
		headRes, hErr := reference.ResolveWithOptions(ctx, opts.References, effectiveHeadRef(opts.HeadRef), reference.ResolveOptions{MaxSymrefDepth: 16})
		if hErr != nil {
			if !errors.Is(hErr, reference.ErrNotExist) {
				return BackfillResult{}, hErr
			}
		} else if !headRes.Unborn && headRes.ID.IsSet() {
			hObj, oErr := opts.Objects.Object(ctx, headRes.ID)
			if oErr != nil {
				return BackfillResult{}, oErr
			}
			cm, cErr := peelObjectToCommit(ctx, hObj, opts.Objects)
			if cErr != nil {
				return BackfillResult{}, cErr
			}
			if cm != nil {
				walkDef.Starts = []object.Commit{cm}
			}
		}
	}

	var res BackfillResult
	if len(walkDef.Starts) == 0 && walkDef.Symmetric == nil && walkDef.Reflog == nil {
		return res, nil
	}

	var walkCommits []object.Commit
	_, wErr := revision.Walk(ctx, walkDef, func(we revision.WalkEntry) error {
		walkCommits = append(walkCommits, we.Commit)
		return nil
	})
	if wErr != nil {
		return res, wErr
	}
	if len(walkCommits) == 0 {
		return res, nil
	}

	walkReader := &backfillBlobSuppressingReader{
		base:         opts.Objects,
		knownBlobs:   make(map[object.ID]bool),
		missingBlobs: make(map[object.ID]bool),
	}
	var treeRoots []revision.ExplicitRoot
	seenRootTree := make(map[object.ID]bool, len(walkCommits))
	for _, cm := range walkCommits {
		tr, tErr := cm.Tree(ctx)
		if tErr != nil {
			return res, tErr
		}
		if tr == nil || !tr.ID().IsSet() || tr.ID().IsNull() {
			continue
		}
		if !seenRootTree[tr.ID()] {
			seenRootTree[tr.ID()] = true
			treeRoots = append(treeRoots, revision.ExplicitTreePathRoot(tr.ID(), ""))
		}
	}
	if len(treeRoots) == 0 {
		return res, nil
	}

	var pathOrder []string
	byPath := make(map[string][]object.ID)
	seenPathBlob := make(map[string]map[object.ID]bool)
	recordMissingBlob := func(p string, id object.ID) {
		if _, ok := byPath[p]; !ok {
			pathOrder = append(pathOrder, p)
			seenPathBlob[p] = make(map[object.ID]bool)
		}
		if !seenPathBlob[p][id] {
			seenPathBlob[p][id] = true
			byPath[p] = append(byPath[p], id)
		}
	}

	objDef := revision.ObjectWalkDefinition{
		Roots: treeRoots,
		Commits: revision.WalkDefinition{
			Options: revision.WalkOptions{
				PathSelector: opts.Walk.Options.PathSelector,
			},
		},
		Options: revision.ObjectWalkOptions{
			Filter:                activeFilter,
			SparsePatternParser:   opts.SparsePatternParser,
			FilterProvidedObjects: true,
			MissingPolicy:         revision.MissingFail,
			PathMode:              revision.ObjectPathsRequired,
			ReportOmitted:         true,
		},
	}
	rep, oErr := revision.WalkObjects(ctx, walkReader, objDef, func(entry revision.ObjectWalkEntry) error {
		if entry.Kind == object.KindBlob && walkReader.missingBlobs[entry.ID] {
			recordMissingBlob(entry.Path, entry.ID)
		}
		return nil
	})
	if oErr != nil {
		return res, oErr
	}
	_ = rep

	// Sort paths in canonical lexicographic order across the commit range!
	slices.Sort(pathOrder)

	noFetchCtx := promisor.WithoutFetch(ctx)
	var currentBatch []object.ID
	downloadCurrentBatch := func() error {
		if len(currentBatch) == 0 {
			return nil
		}
		batchCopy := slices.Clone(currentBatch)
		if fErr := opts.PromisorFetcher.Fetch(ctx, batchCopy...); fErr != nil {
			res.UnrequestedBatch = batchCopy
			return fErr
		}
		res.Batches = append(res.Batches, BackfillBatchRecord{
			RequestedIDs: batchCopy,
			Completed:    true,
		})
		currentBatch = nil
		return nil
	}

	for _, p := range pathOrder {
		if err := ctx.Err(); err != nil {
			res.UnrequestedBatch = slices.Clone(currentBatch)
			return res, err
		}
		for _, id := range byPath[p] {
			held, hErr := hasInReader(noFetchCtx, opts.Objects, id)
			if hErr != nil {
				res.UnrequestedBatch = slices.Clone(currentBatch)
				return res, hErr
			}
			if !held && !slices.Contains(currentBatch, id) {
				currentBatch = append(currentBatch, id)
			}
		}
		if len(currentBatch) > 0 && len(currentBatch) >= opts.MinBatchSize {
			if err := downloadCurrentBatch(); err != nil {
				return res, err
			}
		}
	}
	if len(currentBatch) > 0 {
		if err := downloadCurrentBatch(); err != nil {
			return res, err
		}
	}
	return res, nil
}

func isUnsupportedBackfillFilter(f revision.ObjectFilter) bool {
	switch f.Kind() {
	case revision.FilterKindBlobLimit, revision.FilterKindCustom:
		return true
	case revision.FilterKindTreeDepth:
		depth, ok := f.TreeDepth()
		return ok && depth > 0
	case revision.FilterKindCombine:
		for _, sub := range f.Subfilters() {
			if isUnsupportedBackfillFilter(sub) {
				return true
			}
		}
	}
	return false
}
