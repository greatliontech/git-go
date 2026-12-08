package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/syntax/refspec"
)

type packageEvidence struct {
	Package    string `json:"package"`
	Passed     int    `json:"passed"`
	DurationMs int    `json:"duration_ms"`
	RunID      string `json:"run_id"`
}

func buildShardTree(ctx context.Context, format object.Format, ev packageEvidence) (object.Tree, error) {
	rawJSON, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		return nil, err
	}
	rawJSON = append(rawJSON, '\n')
	jsonBlob, err := object.NewBlob(ctx, format, object.NewBytesContent(rawJSON))
	if err != nil {
		return nil, err
	}
	summary := fmt.Sprintf("pkg=%s run=%s passed=%d\n", ev.Package, ev.RunID, ev.Passed)
	sumBlob, err := object.NewBlob(ctx, format, object.NewStringContent(summary))
	if err != nil {
		return nil, err
	}
	e1, err := object.NewEntry("report.json", object.ModeRegular, jsonBlob)
	if err != nil {
		return nil, err
	}
	e2, err := object.NewEntry("summary.txt", object.ModeRegular, sumBlob)
	if err != nil {
		return nil, err
	}
	return object.NewTree(ctx, format, []object.Entry{e1, e2})
}

// initOrphanLedger creates a parentless root commit under ledgerRef without
// touching HEAD, the index, or any checked-out working tree.
func initOrphanLedger(
	ctx context.Context,
	objs object.Store,
	refs reference.Store,
	ledgerRef reference.Name,
	author object.Identity,
	packages []string,
) (object.Commit, object.Tree, error) {
	format := objs.Format()
	edits := make([]object.TreeEdit, 0, len(packages))
	for _, pkg := range packages {
		st, err := buildShardTree(ctx, format, packageEvidence{
			Package:    pkg,
			Passed:     42,
			DurationMs: 120,
			RunID:      "run-001",
		})
		if err != nil {
			return nil, nil, err
		}
		edit, err := object.NewSubtreeEdit("packages/"+pkg, st)
		if err != nil {
			return nil, nil, err
		}
		edits = append(edits, edit)
	}

	// Passing nil as the base tree builds a fresh Merkle hierarchy from scratch.
	orphanTree, err := object.ModifyTree(ctx, format, nil, edits...)
	if err != nil {
		return nil, nil, err
	}
	orphanRoot, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      orphanTree,
		Parents:   nil, // Headless orphan root commit disconnected from application history.
		Author:    author,
		Committer: author,
		Message:   object.NewStringContent("evidence: initialize ledger (run-001)\n"),
	})
	if err != nil {
		return nil, nil, err
	}
	if err := objs.Persist(ctx, orphanRoot); err != nil {
		return nil, nil, err
	}
	if err := reference.Apply(ctx, refs, reference.Update{
		Name:    ledgerRef,
		Old:     reference.ExpectNoRef(),
		New:     reference.SetDirect(orphanRoot.ID()),
		NoDeref: true,
	}); err != nil {
		return nil, nil, err
	}
	return orphanRoot, orphanTree, nil
}

type singleShardResult struct {
	tree            object.Tree
	batchObjects    int
	prunedHeldLinks int
}

// updateSingleShard splices one updated shard subtree onto prevTree and inspects
// CollectPersistBatch before persisting to verify unchanged siblings are pruned.
func updateSingleShard(
	ctx context.Context,
	objs object.Store,
	refs reference.Store,
	ledgerRef reference.Name,
	prevCommit object.Commit,
	prevTree object.Tree,
	author object.Identity,
	ev packageEvidence,
) (singleShardResult, error) {
	format := objs.Format()
	shardTree, err := buildShardTree(ctx, format, ev)
	if err != nil {
		return singleShardResult{}, err
	}
	edit, err := object.NewSubtreeEdit("packages/"+ev.Package, shardTree)
	if err != nil {
		return singleShardResult{}, err
	}

	boundPrevCommit := object.BindReader(prevCommit, objs).(object.Commit)
	boundPrevTree := object.BindReader(prevTree, objs).(object.Tree)
	splicedTree, err := object.ModifyTree(ctx, format, boundPrevTree, edit)
	if err != nil {
		return singleShardResult{}, err
	}
	nextCommit, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      splicedTree,
		Parents:   []object.Commit{boundPrevCommit},
		Author:    author,
		Committer: author,
		Message:   object.NewStringContent(fmt.Sprintf("evidence: update %s shard (%s)\n", ev.Package, ev.RunID)),
	})
	if err != nil {
		return singleShardResult{}, err
	}

	// CollectPersistBatch walks from nextCommit and invokes our prune callback
	// whenever it encounters an object ID already stored in objs (here: the parent
	// commit plus the two untouched sibling shard subtrees).
	var prunedAlreadyHeld int
	persistPlan, err := object.CollectPersistBatch(ctx, format, objs, func(_ context.Context, _ object.Object) error {
		prunedAlreadyHeld++
		return nil
	}, nextCommit)
	if err != nil {
		return singleShardResult{}, err
	}

	if err := objs.Persist(ctx, nextCommit); err != nil {
		return singleShardResult{}, err
	}
	if err := reference.Apply(ctx, refs, reference.Update{
		Name:    ledgerRef,
		Old:     reference.ExpectID(prevCommit.ID()),
		New:     reference.SetDirect(nextCommit.ID()),
		NoDeref: true,
	}); err != nil {
		return singleShardResult{}, err
	}
	return singleShardResult{
		tree:            splicedTree,
		batchObjects:    len(persistPlan),
		prunedHeldLinks: prunedAlreadyHeld,
	}, nil
}

func loadTipState(
	ctx context.Context,
	objs object.Reader,
	refs reference.Reader,
	refName reference.Name,
) (object.Commit, object.Tree, reference.Expectation, error) {
	val, err := refs.Lookup(ctx, refName)
	if errors.Is(err, reference.ErrNotExist) {
		return nil, nil, reference.ExpectNoRef(), nil
	}
	if err != nil {
		return nil, nil, reference.Expectation{}, err
	}
	rawObj, err := objs.Object(ctx, val.TargetID())
	if err != nil {
		return nil, nil, reference.Expectation{}, err
	}
	commit, ok := rawObj.(object.Commit)
	if !ok {
		return nil, nil, reference.Expectation{}, fmt.Errorf("expected commit at %s, got %s", refName, rawObj.Kind())
	}
	tree, err := commit.Tree(ctx)
	if err != nil {
		return nil, nil, reference.Expectation{}, err
	}
	return object.BindReader(commit, objs).(object.Commit), object.BindReader(tree, objs).(object.Tree), reference.ExpectID(commit.ID()), nil
}

// appendShardEvidence splices shardTree at "packages/"+shardName under ledgerRef
// and converges lock-free with concurrent shard writers via 3-way merge.Trees + CAS.
func appendShardEvidence(
	ctx context.Context,
	objs object.Store,
	refs reference.Store,
	ledgerRef reference.Name,
	shardName string,
	shardTree object.Tree,
	author object.Identity,
	retries *atomic.Int64,
) (object.ID, error) {
	format := objs.Format()
	edit, err := object.NewSubtreeEdit("packages/"+shardName, shardTree)
	if err != nil {
		return object.ID{}, err
	}

	baseCommit, baseTree, expected, err := loadTipState(ctx, objs, refs, ledgerRef)
	if err != nil {
		return object.ID{}, err
	}
	ourTree, err := object.ModifyTree(ctx, format, baseTree, edit)
	if err != nil {
		return object.ID{}, err
	}

	candidateTree := ourTree
	tipCommit := baseCommit
	casExpect := expected

	for attempt := range 64 {
		var parents []object.Commit
		if tipCommit != nil {
			parents = []object.Commit{tipCommit}
		}
		commit, err := object.NewCommit(ctx, format, object.CommitSpec{
			Tree:      candidateTree,
			Parents:   parents,
			Author:    author,
			Committer: author,
			Message:   object.NewStringContent(fmt.Sprintf("evidence: %s (attempt %d)\n", shardName, attempt+1)),
		})
		if err != nil {
			return object.ID{}, err
		}
		if err := objs.Persist(ctx, commit); err != nil {
			return object.ID{}, err
		}

		// Optimistic CAS: advance ledgerRef only if nobody moved it since tipCommit.
		err = reference.Apply(ctx, refs, reference.Update{
			Name:    ledgerRef,
			Old:     casExpect,
			New:     reference.SetDirect(commit.ID()),
			NoDeref: true,
		})
		if err == nil {
			return commit.ID(), nil
		}
		if !errors.Is(err, reference.ErrWrongOldValue) && !errors.Is(err, reference.ErrAlreadyExists) {
			return object.ID{}, err
		}
		if retries != nil {
			retries.Add(1)
		}

		// Another worker advanced ledgerRef: 3-way merge our disjoint shard tree
		// onto the latest tip and retry CAS as a clean linear append commit.
		theirCommit, theirTree, nextExpect, lErr := loadTipState(ctx, objs, refs, ledgerRef)
		if lErr != nil {
			return object.ID{}, lErr
		}
		merged, mErr := merge.Trees(ctx, objs, baseTree, ourTree, theirTree, merge.DefaultTreeOptions())
		if mErr != nil {
			return object.ID{}, mErr
		}
		if !merged.Clean() {
			return object.ID{}, fmt.Errorf("unexpected merge conflict on %s", shardName)
		}
		candidateTree = merged.Tree
		tipCommit = theirCommit
		casExpect = nextExpect
	}
	return object.ID{}, fmt.Errorf("exceeded CAS retry budget for shard %s", shardName)
}

func readPackagesSubtreeEntries(ctx context.Context, objs object.Reader, rootTree object.Tree) (map[string]object.ID, error) {
	boundRoot := object.BindReader(rootTree, objs).(object.Tree)
	entries, err := boundRoot.Entries(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]object.ID)
	for _, e := range entries {
		if e.Name() != "packages" {
			continue
		}
		pkgObj, err := objs.Object(ctx, e.TargetID())
		if err != nil {
			return nil, err
		}
		pkgEntries, err := object.BindReader(pkgObj, objs).(object.Tree).Entries(ctx)
		if err != nil {
			return nil, err
		}
		for _, pe := range pkgEntries {
			out[pe.Name()] = pe.TargetID()
		}
	}
	return out, nil
}

func countLinearLedgerDepth(ctx context.Context, objs object.Reader, tip object.Commit) (depth int, rootParents int, err error) {
	cur := tip
	for {
		depth++
		parents, err := cur.Parents(ctx)
		if err != nil {
			return 0, 0, err
		}
		if len(parents) == 0 {
			return depth, 0, nil
		}
		if len(parents) != 1 {
			return 0, 0, fmt.Errorf("expected linear append-only ledger, got %d parents", len(parents))
		}
		cur = object.BindReader(parents[0], objs).(object.Commit)
	}
}

// replicateEvidenceOnly copies only refs/evidence/* into an isolated audit store.
// Leaving CopyHEAD unset prevents HEAD and application commits from leaking across.
func replicateEvidenceOnly(
	ctx context.Context,
	objs object.Store,
	refs reference.Store,
	appBlobID object.ID,
) (replicatedRefs []string, hasAppBlob bool, err error) {
	format := objs.Format()
	auditObjs, err := objmem.New(format, objmem.DefaultOptions())
	if err != nil {
		return nil, false, err
	}
	auditRefs, err := refmem.New(format, refmem.DefaultOptions())
	if err != nil {
		return nil, false, err
	}
	spec, err := refspec.Parse("refs/evidence/*:refs/evidence/*", refspec.ModePush, format)
	if err != nil {
		return nil, false, err
	}
	copyOpts := git.DefaultCopyOptions()
	copyOpts.Specs = []refspec.Spec{spec}
	copyOpts.CopyHEAD = opt.ToggleUnset
	if _, err := git.Copy(ctx, remote.FromStores(objs, refs), remote.ToStores(auditObjs, auditRefs), copyOpts); err != nil {
		return nil, false, fmt.Errorf("selective git.Copy: %w", err)
	}

	if err := auditRefs.Each(ctx, "", func(r reference.Ref) error {
		replicatedRefs = append(replicatedRefs, r.Name)
		return nil
	}); err != nil {
		return nil, false, err
	}
	hasAppBlob, err = auditObjs.Has(ctx, appBlobID)
	if err != nil {
		return nil, false, err
	}
	return replicatedRefs, hasAppBlob, nil
}
