package revision_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestObjectWalkInputPrecedenceCancelAndProjectionInputs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-projection-inputs",
		"REQ-object-walk-inputs",
		"REQ-object-walk-graph",
		"REQ-object-walk-filter-first",
		"REQ-object-walk-cancel",
		"REQ-object-walk-outcomes",
		"REQ-object-walk-truthful",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	store1 := newMemObjectStore(object.SHA1)
	id1 := mustHexID(t, object.SHA1, 0x11)
	id256 := mustHexID(t, object.SHA256, 0x22)
	nullID, _ := object.SHA1.NullID()

	// 1. Option & filter validation precede nil/format/cancel checks (REQ-object-walk-filter-first).
	if _, _, err := revision.CollectObjects(canceledCtx, nil, revision.ObjectWalkDefinition{
		Options: revision.ObjectWalkOptions{MaxTreeDepth: opt.Of(-1)},
	}); !errors.Is(err, revision.ErrInvalidWalkOptions) {
		t.Fatalf("negative MaxTreeDepth = %v, want ErrInvalidWalkOptions ahead of nil objs/cancel", err)
	}
	if _, _, err := revision.CollectObjects(canceledCtx, nil, revision.ObjectWalkDefinition{
		Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionMode(99)},
	}); !errors.Is(err, revision.ErrInvalidWalkOptions) {
		t.Fatalf("invalid ExclusionMode = %v, want ErrInvalidWalkOptions", err)
	}
	if _, _, err := revision.CollectObjects(canceledCtx, nil, revision.ObjectWalkDefinition{
		Options: revision.ObjectWalkOptions{MissingPolicy: revision.MissingPolicy(99)},
	}); !errors.Is(err, revision.ErrInvalidWalkOptions) {
		t.Fatalf("invalid MissingPolicy = %v, want ErrInvalidWalkOptions", err)
	}
	if _, _, err := revision.CollectObjects(canceledCtx, nil, revision.ObjectWalkDefinition{
		Options: revision.ObjectWalkOptions{PathMode: revision.ObjectPathMode(99)},
	}); !errors.Is(err, revision.ErrInvalidWalkOptions) {
		t.Fatalf("invalid ObjectPathMode = %v, want ErrInvalidWalkOptions", err)
	}

	// 2. Nil objs, null/unset root IDs, and cross-format mismatches fail ahead of cancel.
	if _, _, err := revision.CollectObjects(canceledCtx, nil, revision.ObjectWalkDefinition{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("nil objs = %v, want ErrInvalidLookupArgument ahead of cancel", err)
	}
	if _, _, err := revision.CollectObjects(canceledCtx, store1, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{revision.ExplicitIDRoot(nullID)},
	}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("null ExplicitRoot = %v, want ErrInvalidLookupArgument ahead of cancel", err)
	}
	if _, _, err := revision.CollectObjects(canceledCtx, store1, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{revision.ExplicitIDRoot(id256)},
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("SHA256 ExplicitRoot on SHA1 store = %v, want ErrFormatMismatch ahead of cancel", err)
	}
	sp256, _ := revision.FilterSparseBlob(id256)
	if _, _, err := revision.CollectObjects(canceledCtx, store1, revision.ObjectWalkDefinition{
		Options: revision.ObjectWalkOptions{Filter: sp256},
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("SHA256 sparse filter on SHA1 store = %v, want ErrFormatMismatch ahead of cancel", err)
	}

	// 3. Valid inputs on canceled context fail with context.Canceled before any reads (REQ-object-walk-cancel).
	exploding := &topologyOnlyCommit{
		id:      id1,
		failErr: errors.New("must not read commit on canceled context"),
	}
	if _, _, err := revision.CollectObjects(canceledCtx, store1, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:  []object.Commit{exploding},
			Options: revision.WalkOptions{Order: revision.OrderTopologyOnly},
		},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled walk = %v, want context.Canceled", err)
	}

	// 4. Standalone topology commit lacking tree association fails with ErrCapabilityUnavailable
	// instead of substituting an empty tree (REQ-object-walk-projection-inputs),
	// whereas object:type=commit does not traverse trees and succeeds!
	noTree := &noTreeAssocCommit{
		graphOnlyCommit: graphOnlyCommit{
			topologyOnlyCommit: topologyOnlyCommit{id: id1},
			committer:          testIdent("C", 100),
		},
	}
	if _, _, err := revision.CollectObjects(ctx, store1, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{noTree}},
	}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("standalone commit without tree association = %v, want ErrCapabilityUnavailable", err)
	}

	onlyCommitsFilter, _ := revision.FilterObjectType(object.KindCommit)
	topoOut, _, err := revision.CollectObjects(ctx, store1, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:  []object.Commit{&topologyOnlyCommit{id: id1}},
			Options: revision.WalkOptions{Order: revision.OrderTopologyOnly},
		},
		Options: revision.ObjectWalkOptions{Filter: onlyCommitsFilter},
	})
	if err != nil || len(topoOut) != 1 || topoOut[0].ID != id1 {
		t.Fatalf("OrderTopologyOnly + object:type=commit over topologyOnlyCommit = (%+v, %v)", topoOut, err)
	}

	// 5. Commit phase uses graph data only (Parents + Committer + Tree link; never Author/Message/Open on commits: REQ-object-walk-graph).
	realCommit := makeCommit(t, store1, 100, nil, commitOpts{files: map[string]string{"f": "v"}})
	var mu sync.Mutex
	parentsReads := make(map[object.ID]int)
	committerReads := make(map[object.ID]int)
	openStreams := 0
	cc := &countingCommit{
		Commit:         realCommit,
		mu:             &mu,
		parentsReads:   parentsReads,
		committerReads: committerReads,
		openStreams:    &openStreams,
	}
	out, _, err := revision.CollectObjects(ctx, store1, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{cc}},
	})
	if err != nil || len(out) != 3 {
		t.Fatalf("WalkObjects with countingCommit = (%d, %v), want 3 entries", len(out), err)
	}
	if openStreams != 0 {
		t.Fatalf("openStreams = %d, want 0", openStreams)
	}
}

func TestExclusionModesRestoreSparseAndPromisedCut(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-lower-bound",
		"REQ-object-walk-plain-exclusion",
		"REQ-object-walk-exact",
		"REQ-object-walk-sparse-marking",
		"REQ-object-walk-shallow",
		"REQ-object-walk-once",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Restore history (REQ-object-walk-plain-exclusion, REQ-object-walk-exact):
	// C0 holds blob "orig", C1 replaces it with "replaced", C2 restores "orig" (exact same root tree & blob as C0!).
	c0 := makeCommit(t, store, 100, nil, commitOpts{files: map[string]string{"f": "orig"}})
	c1 := makeCommit(t, store, 200, []object.Commit{c0}, commitOpts{files: map[string]string{"f": "replaced"}})
	c2 := makeCommit(t, store, 300, []object.Commit{c1}, commitOpts{files: map[string]string{"f": "orig"}})

	// Plain exclusion (C1..C2) marks only nearest excluded commit C1's tree uninteresting -> emits C2 + restored tree + blob!
	plainOut, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   []object.Commit{c2},
			Excludes: []object.Commit{c1},
			// Boundary decoration must NEVER turn C1 into a positive object root (REQ-object-walk-lower-bound).
			Options: revision.WalkOptions{Boundary: true},
		},
		Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionPlain},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plainOut) != 3 || containsObjectID(plainOut, c1.ID()) {
		t.Fatalf("ExclusionPlain on C1..C2 restore = %+v, want [C2, tree(C0), blob(orig)] without C1", plainOut)
	}

	// Exact exclusion (C1..C2) subtracts full excluded closure (including C0's tree & blob) -> returns C2 alone!
	exactOut, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   []object.Commit{c2},
			Excludes: []object.Commit{c1},
		},
		Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionExact},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(exactOut) != 1 || exactOut[0].ID != c2.ID() {
		t.Fatalf("ExclusionExact on C1..C2 restore = %+v, want [C2] alone", exactOut)
	}

	// Sparse marking vs Plain marking differential (REQ-object-walk-sparse-marking):
	// Base commit B1 has unchanged directory "unchanged/nested/blob" = "moved-content" AND "changed/x" = "v1".
	// Child commit B2 keeps "unchanged/" untouched (same subtree OID!), modifies "changed/x" = "v2",
	// AND copies "moved-content" into "changed/copied".
	// - Plain marking visits B1's entire tree including "unchanged/nested/blob", marking "moved-content" uninteresting -> omits it!
	// - Sparse marking sees that at path "unchanged", B1 and B2 hold the SAME subtree OID (which B1 marked uninteresting),
	//   so "unchanged" has NO interesting tree -> sparse marking skips descending "unchanged" -> "moved-content" stays interesting and IS emitted at "changed/copied"!
	b1 := makeCommit(t, store, 400, nil, commitOpts{
		files: map[string]string{
			"unchanged/nested/blob": "moved-content",
			"changed/x":             "v1",
		},
	})
	b2 := makeCommit(t, store, 500, []object.Commit{b1}, commitOpts{
		files: map[string]string{
			"unchanged/nested/blob": "moved-content",
			"changed/x":             "v2",
			"changed/copied":        "moved-content",
		},
	})
	movedBlob, err := revision.LookupTreePath(ctx, mustCommitTree(t, b2), "changed/copied")
	if err != nil {
		t.Fatal(err)
	}

	plainB, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{b2}, Excludes: []object.Commit{b1}},
		Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionPlain},
	})
	if err != nil {
		t.Fatal(err)
	}
	sparseB, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{b2}, Excludes: []object.Commit{b1}},
		Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionSparse},
	})
	if err != nil {
		t.Fatal(err)
	}
	if containsObjectID(plainB, movedBlob.ID) {
		t.Fatalf("ExclusionPlain unexpectedly kept movedBlob")
	}
	if !containsObjectID(sparseB, movedBlob.ID) {
		t.Fatalf("ExclusionSparse failed to retain movedBlob from unvisited unchanged directory")
	}

	// Exact exclusion bounded by promised cuts on the excluded side (REQ-object-walk-exact):
	// Suppose E0 holds blob "pos-and-hidden", E1 (child of E0) replaces it, and E0 is an absent promised commit!
	// Positive commit P holds "pos-and-hidden". Because E0 is cut as promised on the excluded side,
	// E0's unseen descendants must NOT exclude "pos-and-hidden" from P!
	pStore := newMemObjectStore(object.SHA1)
	e0 := makeCommit(t, pStore, 100, nil, commitOpts{files: map[string]string{"secret": "pos-and-hidden"}})
	e1 := makeCommit(t, pStore, 200, []object.Commit{e0}, commitOpts{files: map[string]string{"other": "other"}})
	posCommit := makeCommit(t, pStore, 300, nil, commitOpts{files: map[string]string{"secret": "pos-and-hidden"}})
	secretBlob, _ := revision.LookupTreePath(ctx, mustCommitTree(t, posCommit), "secret")
	pStore.markPromised(e0.ID(), "origin")

	cutExactOut, cutExactRep, err := revision.CollectObjects(ctx, pStore, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   []object.Commit{pStore.commit(t, posCommit.ID())},
			Excludes: []object.Commit{pStore.commit(t, e1.ID())},
		},
		Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionExact},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !containsObjectID(cutExactOut, secretBlob.ID) {
		t.Fatalf("promised cut on excluded side must not exclude positive-only blob %s", secretBlob.ID)
	}
	if len(cutExactRep.PromisedCuts) != 1 || cutExactRep.PromisedCuts[0].ID != e0.ID() || !cutExactRep.PromisedCuts[0].Excluded || cutExactRep.PromisedCuts[0].Started {
		t.Fatalf("PromisedCuts = %+v, want [{ID:%s Started:false Excluded:true}]", cutExactRep.PromisedCuts, e0.ID())
	}

	// Shallow boundary: follows no parents of shallow boundary commit while still traversing its tree (REQ-object-walk-shallow).
	shReader := shallow.WithBoundaries(store, []object.ID{c2.ID()})
	c2Shallow := object.BindReader(c2, shReader).(object.Commit)
	shOut, shRep, err := revision.CollectObjects(ctx, shReader, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c2Shallow}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !shRep.Shallow || containsObjectID(shOut, c1.ID()) || len(shOut) != 3 {
		t.Fatalf("shallow walk = (%+v, Shallow=%v), want [c2, tree, blob] with Shallow=true", shOut, shRep.Shallow)
	}

	// Positive PruneMinTime cutoff must NOT mark pruned ancestor trees as excluded!
	// C0@100 ("f":"hello") <- C1@200 ("f":"hello", "g":"world") with MinTime=150, PruneMinTime=true
	// must retain "f":"hello" both with and without an unrelated negative commit exclusion.
	pmStore := newMemObjectStore(object.SHA1)
	pm0 := makeCommit(t, pmStore, 100, nil, commitOpts{files: map[string]string{"f": "hello"}})
	pm1 := makeCommit(t, pmStore, 200, []object.Commit{pm0}, commitOpts{files: map[string]string{"f": "hello", "g": "world"}})
	pmUnrelated := makeCommit(t, pmStore, 250, nil, commitOpts{files: map[string]string{"other": "z"}})
	fHelloLookup, _ := revision.LookupTreePath(ctx, mustCommitTree(t, pm1), "f")
	gWorldLookup, _ := revision.LookupTreePath(ctx, mustCommitTree(t, pm1), "g")

	for _, excludes := range [][]object.Commit{nil, {pmUnrelated}} {
		pmOut, _, pmErr := revision.CollectObjects(ctx, pmStore, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Starts:   []object.Commit{pm1},
				Excludes: excludes,
				Options: revision.WalkOptions{
					MinTime:      opt.Of(int64(150)),
					PruneMinTime: true,
				},
			},
		})
		if pmErr != nil {
			t.Fatalf("PruneMinTime walk (excludes=%d): %v", len(excludes), pmErr)
		}
		if containsObjectID(pmOut, pm0.ID()) {
			t.Fatalf("PruneMinTime walk emitted pruned commit pm0")
		}
		if !containsObjectID(pmOut, fHelloLookup.ID) || !containsObjectID(pmOut, gWorldLookup.ID) {
			t.Fatalf("PruneMinTime walk dropped positive tree entries (excludes=%d): %+v", len(excludes), pmOut)
		}
	}
}

func TestOrderPathsExplicitRootsAndHistoryRoots(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-history-roots",
		"REQ-object-walk-links",
		"REQ-object-walk-order",
		"REQ-object-walk-path",
		"REQ-object-walk-root-path",
		"REQ-object-walk-depth",
		"REQ-object-walk-terminal",
		"REQ-object-walk-release",
		"REQ-object-walk-live",
		"REQ-object-walk-finite",
		"REQ-object-walk-complete",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Build tree containing a submodule gitlink (must NOT be traversed!) and a special-byte path.
	bFile, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("payload"))
	if err != nil {
		t.Fatal(err)
	}
	store.put(bFile)
	eSubBlob, _ := object.NewEntry("quote\" space.txt", object.ModeRegular, bFile)
	subTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eSubBlob})
	store.put(subTree)

	eDir, _ := object.NewEntry("d", object.ModeDir, subTree)
	eGitlink, _ := object.NewGitlink(object.SHA1, "submod", mustHexID(t, object.SHA1, 0xaa))
	rootTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eDir, eGitlink})
	store.put(rootTree)

	c1, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      rootTree,
		Author:    testIdent("A", 100),
		Committer: testIdent("A", 100),
		Message:   object.NewStringContent("msg\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store.put(c1)
	boundC1 := store.commit(t, c1.ID())

	// Annotated tag -> nested annotated tag -> c1, checking REQ-object-walk-root-path ("vt" on outer tag).
	innerTag, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  c1,
		Name:    "inner-v1",
		Message: object.NewStringContent("inner\n"),
	})
	store.put(innerTag)
	outerTag, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  innerTag,
		Name:    "internal-header-name",
		Message: object.NewStringContent("outer\n"),
	})
	store.put(outerTag)

	// Walk with ExplicitNamedTagRoot(outerTag, "vt") and ExplicitTreePathRoot(subTree, "d"):
	// Order: commits first (c1, HasPath=false), then explicit pending (outerTag "vt", innerTag "inner-v1", subTree "d" -> blob "d/quote\" space.txt"), then rootTree "" (subTree & blob already emitted, gitlink ignored!).
	track := newTrackingObjectReader(store)
	entries, _, err := revision.CollectObjects(ctx, track, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{
			revision.ExplicitNamedTagRoot(outerTag.ID(), "vt"),
			revision.ExplicitTreePathRoot(subTree.ID(), "d"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if track.openStreams != 0 {
		t.Fatalf("openStreams after completion = %d, want 0", track.openStreams)
	}

	want := []revision.ObjectWalkEntry{
		{ID: c1.ID(), Kind: object.KindCommit, Path: "", HasPath: false},
		{ID: outerTag.ID(), Kind: object.KindTag, Path: "vt", HasPath: true},
		{ID: innerTag.ID(), Kind: object.KindTag, Path: "inner-v1", HasPath: true},
		{ID: subTree.ID(), Kind: object.KindTree, Path: "d", HasPath: true},
		{ID: bFile.ID(), Kind: object.KindBlob, Path: "d/quote\" space.txt", HasPath: true},
		{ID: rootTree.ID(), Kind: object.KindTree, Path: "", HasPath: true},
	}
	if !slices.Equal(entries, want) {
		t.Fatalf("entries =\n%+v\nwant:\n%+v", entries, want)
	}

	// Explicit tree without path (HEAD^{tree}) gets Path="" HasPath=true, whereas unnamed blob gets HasPath=false.
	rootNoPathEntries, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{
			revision.ExplicitObjectRoot(rootTree),
			revision.ExplicitIDRoot(bFile.ID()),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rootNoPathEntries[0] != (revision.ObjectWalkEntry{ID: rootTree.ID(), Kind: object.KindTree, Path: "", HasPath: true}) {
		t.Fatalf("rootTree entry = %+v, want Path=\"\" HasPath=true", rootNoPathEntries[0])
	}
	standaloneBlobEntries, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{revision.ExplicitIDRoot(bFile.ID())},
	})
	if err != nil || standaloneBlobEntries[0] != (revision.ObjectWalkEntry{ID: bFile.ID(), Kind: object.KindBlob, Path: "", HasPath: false}) {
		t.Fatalf("unnamed blob entry = (%+v, %v), want HasPath=false", standaloneBlobEntries, err)
	}

	// MaxTreeDepth=0 permits rootTree (depth 0) and fails on subTree (depth 1) with *TreeTooDeepError naming subTree!
	_, _, err = revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{boundC1}},
		Options: revision.ObjectWalkOptions{MaxTreeDepth: opt.Of(0)},
	})
	var tooDeep *revision.TreeTooDeepError
	if !errors.As(err, &tooDeep) || !errors.Is(err, revision.ErrTreeTooDeep) || tooDeep.ID != subTree.ID() || tooDeep.Depth != 1 || tooDeep.Limit != 0 {
		t.Fatalf("MaxTreeDepth=0 err = %#v, want TreeTooDeepError{ID:%s, Depth:1, Limit:0}", err, subTree.ID())
	}

	// Terminal callback error yields no later object and closes all streams (REQ-object-walk-terminal, REQ-object-walk-release).
	stopErr := errors.New("caller stop")
	yieldedCount := 0
	_, cbErr := revision.WalkObjects(ctx, track, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{boundC1}},
	}, func(_ revision.ObjectWalkEntry) error {
		yieldedCount++
		if yieldedCount == 2 {
			return stopErr
		}
		if yieldedCount > 2 {
			t.Errorf("callback invoked after returning error")
		}
		return nil
	})
	if !errors.Is(cbErr, stopErr) || yieldedCount != 2 || track.openStreams != 0 {
		t.Fatalf("callback stop = (err=%v, count=%d, openStreams=%d)", cbErr, yieldedCount, track.openStreams)
	}

	// WalkObjectsSeq early break and full completion report.
	seqCount := 0
	objSeq, objRepFn := revision.WalkObjectsSeq(ctx, track, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{boundC1}},
	})
	for _, sErr := range objSeq {
		if sErr != nil {
			t.Fatal(sErr)
		}
		seqCount++
		break
	}
	if seqCount != 1 || track.openStreams != 0 {
		t.Fatalf("WalkObjectsSeq break = (count=%d, openStreams=%d)", seqCount, track.openStreams)
	}
	_ = objRepFn()

	fBlobNone := revision.FilterBlobNone()
	fullObjSeq, fullObjRepFn := revision.WalkObjectsSeq(ctx, track, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{boundC1}},
		Options: revision.ObjectWalkOptions{Filter: fBlobNone, ReportOmitted: true},
	})
	for _, sErr := range fullObjSeq {
		if sErr != nil {
			t.Fatal(sErr)
		}
	}
	if len(fullObjRepFn().Omitted) != 1 || fullObjRepFn().Omitted[0] != bFile.ID() {
		t.Fatalf("WalkObjectsSeq full report Omitted = %v, want [%s]", fullObjRepFn().Omitted, bFile.ID())
	}

	// CollectHistoryRoots across main + linked-worktree HistorySources, skipping pruned IDs with notices (REQ-object-walk-history-roots).
	prunedID := mustHexID(t, object.SHA1, 0xcc)
	nullSHA1, _ := object.SHA1.NullID()
	refMain, _ := reference.NewName("refs/heads/main")
	refWT, _ := reference.NewName("HEAD")
	mainLogs := &memReflogReader{
		histories: map[reference.Name][]reflog.Entry{
			refMain: {
				{OldID: prunedID, NewID: c1.ID(), Committer: testIdent("U", 200), Message: "reset"},
				{OldID: nullSHA1, NewID: prunedID, Committer: testIdent("U", 100), Message: "initial"},
			},
		},
	}
	wtLogs := &memReflogReader{
		histories: map[reference.Name][]reflog.Entry{
			refWT: {
				{OldID: c1.ID(), NewID: bFile.ID(), Committer: testIdent("U", 300), Message: "wt"},
			},
		},
	}
	histRoots, notices, err := revision.CollectHistoryRoots(ctx, store, mainLogs, wtLogs)
	if err != nil {
		t.Fatalf("CollectHistoryRoots: %v", err)
	}
	if len(histRoots) != 2 || histRoots[0].ID() != c1.ID() || histRoots[1].ID() != bFile.ID() {
		t.Fatalf("histRoots = %+v, want [c1, bFile]", histRoots)
	}
	if len(notices) != 2 || notices[0].ID != prunedID || notices[0].SourceIndex != 0 || notices[0].Reference != refMain {
		t.Fatalf("notices = %+v, want 2 notices for prunedID", notices)
	}
}

func TestPromisedLeavesMissingPoliciesAndReadErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-promised",
		"REQ-object-walk-promised-report",
		"REQ-object-walk-promised-unknown",
		"REQ-object-walk-missing-policy",
		"REQ-object-walk-missing-omit",
		"REQ-object-walk-missing-commit",
		"REQ-object-walk-missing-report",
		"REQ-object-walk-commit-error",
		"REQ-object-walk-commit-promised",
		"REQ-object-walk-read-errors",
	)

	ctx := context.Background()

	// 1. Promised leaves: blob:none decides without size (Unclassified=false),
	// blob:limit=100 without SizeFetcher reports Unclassified=true,
	// blob:limit=100 WITH SizeFetcher decides without fetching payload (Unclassified=false)!
	pStore := newMemObjectStore(object.SHA1)
	c1 := makeCommit(t, pStore, 100, nil, commitOpts{
		files: map[string]string{
			"dir/sub": "promised-sub-blob",
			"top":     "promised-top-blob",
		},
	})
	dirLookup, _ := revision.LookupTreePath(ctx, mustCommitTree(t, c1), "dir")
	topLookup, _ := revision.LookupTreePath(ctx, mustCommitTree(t, c1), "top")
	pStore.markPromised(dirLookup.ID, "origin")
	pStore.markPromised(topLookup.ID, "origin")

	// FilterBlobNone() reports absent promised blob via PromisorChecker without reading or fetching blobs!
	explodingPromReader := promisor.NewReader(pStore, promisor.FetcherFunc(func(_ context.Context, ids ...object.ID) error {
		return fmt.Errorf("unexpected promisor fetch for %v", ids)
	}))
	bnOut, bnPromRep, err := revision.CollectObjects(ctx, pStore, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{pStore.commit(t, c1.ID())}},
		Options: revision.ObjectWalkOptions{
			Filter:        revision.FilterBlobNone(),
			ReportOmitted: true,
		},
	})
	if err != nil {
		t.Fatalf("FilterBlobNone over promised store: %v", err)
	}
	if containsObjectID(bnOut, topLookup.ID) || !slices.Contains(bnPromRep.Omitted, topLookup.ID) {
		t.Fatalf("FilterBlobNone promised blob: out=%+v omitted=%v", bnOut, bnPromRep.Omitted)
	}
	foundTopPromised := false
	for _, pl := range bnPromRep.PromisedLeaves {
		if pl.ID == topLookup.ID {
			foundTopPromised = true
			if pl.Unclassified || pl.ExpectedKind != object.KindBlob || !pl.HasPath || pl.Path != "top" {
				t.Fatalf("FilterBlobNone promised blob leaf = %+v", pl)
			}
		}
	}
	if !foundTopPromised {
		t.Fatalf("FilterBlobNone did not report promised blob leaf via PromisorChecker: %+v", bnPromRep.PromisedLeaves)
	}

	// Lazy typed ExplicitRoot under blob:none + FilterProvidedObjects=true never triggers promisor Fetcher!
	_, lazyRootRep, err := revision.CollectObjects(ctx, explodingPromReader, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{
			revision.ExplicitPathRoot(topLookup.ID, object.KindBlob, "top"),
		},
		Options: revision.ObjectWalkOptions{
			Filter:                revision.FilterBlobNone(),
			FilterProvidedObjects: true,
			ReportOmitted:         true,
		},
	})
	if err != nil {
		t.Fatalf("lazy ExplicitPathRoot under blob:none + FilterProvidedObjects: %v", err)
	}
	if !slices.Contains(lazyRootRep.Omitted, topLookup.ID) || len(lazyRootRep.PromisedLeaves) != 1 || lazyRootRep.PromisedLeaves[0].Unclassified {
		t.Fatalf("lazy ExplicitPathRoot report = %+v", lazyRootRep)
	}

	lim100, _ := revision.FilterBlobLimit(100)
	// Excluded promised roots ALWAYS report Unclassified=false!
	_, excPromRep, err := revision.CollectObjects(ctx, pStore, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{
			revision.ExplicitPathRoot(topLookup.ID, object.KindBlob, "top").WithExcluded(true),
			revision.ExplicitIDRoot(dirLookup.ID).WithExcluded(true),
		},
		Options: revision.ObjectWalkOptions{
			Filter:                lim100,
			FilterProvidedObjects: true,
		},
	})
	if err != nil {
		t.Fatalf("excluded promised roots: %v", err)
	}
	for _, pl := range excPromRep.PromisedLeaves {
		if pl.Unclassified || pl.HasPath {
			t.Fatalf("excluded promised root = %+v, want Unclassified=false HasPath=false", pl)
		}
	}

	// Positive tag pointing to promised pathless blob under sparse filter + FilterProvidedObjects=true
	// reports Unclassified=true, HasPath=false, and does NOT invent omission membership!
	tagToPromBlob, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  topLookup.Object,
		Name:    "v-blob",
		Message: object.NewStringContent("tag to blob\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	pStore.put(tagToPromBlob)
	spFilter, _ := revision.FilterSparseSelection(revision.NewSparsePatternSelection(
		wildmatch.ParsePathPatterns([]byte("*.txt\n"), wildmatch.PathPatternOptions{}),
	))
	_, spTagRep, err := revision.CollectObjects(ctx, pStore, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{revision.ExplicitNamedTagRoot(tagToPromBlob.ID(), "v-blob")},
		Options: revision.ObjectWalkOptions{
			Filter:                spFilter,
			FilterProvidedObjects: true,
			ReportOmitted:         true,
		},
	})
	if err != nil {
		t.Fatalf("tag to promised blob under sparse filter: %v", err)
	}
	if len(spTagRep.PromisedLeaves) != 1 ||
		spTagRep.PromisedLeaves[0].ID != topLookup.ID ||
		!spTagRep.PromisedLeaves[0].Unclassified ||
		spTagRep.PromisedLeaves[0].HasPath {
		t.Fatalf("promised pathless tag-target blob under sparse = %+v, want Unclassified=true HasPath=false", spTagRep.PromisedLeaves)
	}
	if slices.Contains(spTagRep.Omitted, topLookup.ID) {
		t.Fatalf("sparse filter invented Omitted membership for pathless promised blob: %v", spTagRep.Omitted)
	}

	// Pathless promised blob root revisited at a path-bearing commit tree entry:
	// (a) Included sparse path with live promisor Fetcher -> hydrated, emitted at path, and NOT in PromisedLeaves!
	// (b) Excluded sparse path without Fetcher + ReportOmitted=true -> in Omitted, and in PromisedLeaves with Unclassified=false & Path!
	// (c) Non-promisor object.Reader with pathless blob root under sparse filter -> zero Object/Size/Open reads on rejected blob!
	revisitStore := newMemObjectStore(object.SHA1)
	revCommit := makeCommit(t, revisitStore, 100, nil, commitOpts{
		files: map[string]string{
			"keep/file.txt": "hydrated-keep-blob",
			"drop/file.txt": "excluded-drop-blob",
		},
	})
	keepBlobRes, _ := revision.LookupTreePath(ctx, mustCommitTree(t, revCommit), "keep/file.txt")
	dropBlobRes, _ := revision.LookupTreePath(ctx, mustCommitTree(t, revCommit), "drop/file.txt")
	keepBlobObj := keepBlobRes.Object
	revisitStore.markPromised(keepBlobRes.ID, "origin")

	keepOnlyFilter, _ := revision.FilterSparseSelection(revision.NewSparsePatternSelection(
		wildmatch.ParsePathPatterns([]byte("/keep/\n"), wildmatch.PathPatternOptions{}),
	))
	hydratingReader := promisor.NewReader(revisitStore, promisor.FetcherFunc(func(_ context.Context, ids ...object.ID) error {
		for _, id := range ids {
			if id == keepBlobRes.ID {
				revisitStore.mu.Lock()
				delete(revisitStore.promised, id)
				revisitStore.objects[id] = keepBlobObj
				revisitStore.mu.Unlock()
			}
		}
		return nil
	}))
	hydOut, hydRep, err := revision.CollectObjects(ctx, hydratingReader, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(revCommit, hydratingReader).(object.Commit)}},
		Roots:   []revision.ExplicitRoot{revision.ExplicitPathRoot(keepBlobRes.ID, object.KindBlob, "")},
		Options: revision.ObjectWalkOptions{
			Filter:                keepOnlyFilter,
			FilterProvidedObjects: true,
			ReportOmitted:         true,
		},
	})
	if err != nil {
		t.Fatalf("pathless promised blob + included path revisit with Fetcher: %v", err)
	}
	foundHydrated := false
	for _, e := range hydOut {
		if e.ID == keepBlobRes.ID {
			foundHydrated = true
			if !e.HasPath || e.Path != "keep/file.txt" {
				t.Fatalf("hydrated blob entry = %+v, want Path=keep/file.txt", e)
			}
		}
	}
	if !foundHydrated {
		t.Fatalf("pathless promised blob suppressed included tree revisit: %+v", hydOut)
	}
	for _, pl := range hydRep.PromisedLeaves {
		if pl.ID == keepBlobRes.ID {
			t.Fatalf("emitted hydrated blob remained in PromisedLeaves: %+v", hydRep.PromisedLeaves)
		}
	}

	// (b) Excluded sparse path revisit upgrades PromisedLeaf to Unclassified=false + Path="drop/file.txt" and records Omitted!
	revisitStore2 := newMemObjectStore(object.SHA1)
	revCommit2 := makeCommit(t, revisitStore2, 100, nil, commitOpts{
		files: map[string]string{
			"drop/file.txt": "excluded-drop-blob",
		},
	})
	dropBlob2, _ := revision.LookupTreePath(ctx, mustCommitTree(t, revCommit2), "drop/file.txt")
	revisitStore2.markPromised(dropBlob2.ID, "origin")

	_, dropRevRep, err := revision.CollectObjects(ctx, revisitStore2, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{revisitStore2.commit(t, revCommit2.ID())}},
		Roots:   []revision.ExplicitRoot{revision.ExplicitPathRoot(dropBlob2.ID, object.KindBlob, "")},
		Options: revision.ObjectWalkOptions{
			Filter:                keepOnlyFilter,
			FilterProvidedObjects: true,
			ReportOmitted:         true,
		},
	})
	if err != nil {
		t.Fatalf("pathless promised blob + excluded path revisit: %v", err)
	}
	if !slices.Contains(dropRevRep.Omitted, dropBlob2.ID) {
		t.Fatalf("excluded path revisit missing %s from Omitted: %v", dropBlob2.ID, dropRevRep.Omitted)
	}
	if len(dropRevRep.PromisedLeaves) != 1 ||
		dropRevRep.PromisedLeaves[0].ID != dropBlob2.ID ||
		dropRevRep.PromisedLeaves[0].Unclassified ||
		!dropRevRep.PromisedLeaves[0].HasPath ||
		dropRevRep.PromisedLeaves[0].Path != "drop/file.txt" {
		t.Fatalf("excluded path revisit PromisedLeaves = %+v, want Unclassified=false Path=drop/file.txt", dropRevRep.PromisedLeaves)
	}

	// (c) Plain non-promisor object.Reader performs zero reads on a sparse-rejected pathless blob root!
	trackPlain := newTrackingObjectReader(plainObjectReader{base: revisitStore})
	_, _, err = revision.CollectObjects(ctx, trackPlain, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{revision.ExplicitPathRoot(dropBlobRes.ID, object.KindBlob, "")},
		Options: revision.ObjectWalkOptions{
			Filter:                keepOnlyFilter,
			FilterProvidedObjects: true,
			ReportOmitted:         true,
		},
	})
	if err != nil {
		t.Fatalf("non-promisor pathless sparse walk: %v", err)
	}
	if trackPlain.lookups[dropBlobRes.ID] != 0 || trackPlain.sizeReads[dropBlobRes.ID] != 0 || trackPlain.openReads[dropBlobRes.ID] != 0 {
		t.Fatalf("non-promisor sparse walk probed rejected pathless blob (lookups=%d size=%d open=%d)", trackPlain.lookups[dropBlobRes.ID], trackPlain.sizeReads[dropBlobRes.ID], trackPlain.openReads[dropBlobRes.ID])
	}

	// ExplicitObjectRoot(lazyTag) where tag payload is promised or policy-admitted missing!
	promTagID := mustHexID(t, object.SHA1, 0xd1)
	pStore.markPromised(promTagID, "origin")
	lazyPromTag, _ := object.NewLazyObject(promTagID, object.KindTag, nil, pStore)
	_, lazyTagPromRep, err := revision.CollectObjects(ctx, pStore, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{revision.ExplicitObjectRoot(lazyPromTag)},
	})
	if err != nil || len(lazyTagPromRep.PromisedLeaves) != 1 || lazyTagPromRep.PromisedLeaves[0].ID != promTagID || lazyTagPromRep.PromisedLeaves[0].ExpectedKind != object.KindTag {
		t.Fatalf("lazy promised tag root = (%+v, %v)", lazyTagPromRep.PromisedLeaves, err)
	}
	missTagID := mustHexID(t, object.SHA1, 0xd2)
	lazyMissTag, _ := object.NewLazyObject(missTagID, object.KindTag, nil, pStore)
	_, lazyTagMissRep, err := revision.CollectObjects(ctx, pStore, revision.ObjectWalkDefinition{
		Roots:   []revision.ExplicitRoot{revision.ExplicitObjectRoot(lazyMissTag)},
		Options: revision.ObjectWalkOptions{MissingPolicy: revision.MissingReport},
	})
	if err != nil || len(lazyTagMissRep.MissingObjects) != 1 || lazyTagMissRep.MissingObjects[0].ID != missTagID || lazyTagMissRep.MissingObjects[0].ExpectedKind != object.KindTag {
		t.Fatalf("lazy missing tag root = (%+v, %v)", lazyTagMissRep.MissingObjects, err)
	}

	// Pathless blob under blob:limit=100 + FilterProvidedObjects=true preserves HasPath=false
	// in both FilterEvent and PromisedLeaves / MissingObjects reports!
	var recordedEvents []revision.FilterEvent
	customSpy, _ := revision.FilterCustom(revision.FilterProviderFunc(func(_ context.Context, _ object.Reader, _ bool) (revision.FilterSession, error) {
		return revision.FilterSessionFunc(func(_ context.Context, ev revision.FilterEvent) (revision.FilterDecision, error) {
			recordedEvents = append(recordedEvents, ev)
			return revision.FilterDecision{Emit: true, MarkSeen: true}, nil
		}), nil
	}))
	_, _, err = revision.CollectObjects(ctx, pStore, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{
			revision.ExplicitNamedTagRoot(tagToPromBlob.ID(), "v-blob"),
		},
		Options: revision.ObjectWalkOptions{
			Filter:                customSpy,
			FilterProvidedObjects: true,
		},
	})
	if err != nil {
		t.Fatalf("customSpy walk: %v", err)
	}
	if len(recordedEvents) != 2 || !recordedEvents[0].HasPath || recordedEvents[1].HasPath {
		t.Fatalf("FilterEvent.HasPath = [%v, %v], want [true (tag), false (pathless blob)]", recordedEvents[0].HasPath, recordedEvents[1].HasPath)
	}

	_, pathlessLimPromRep, err := revision.CollectObjects(ctx, pStore, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{revision.ExplicitNamedTagRoot(tagToPromBlob.ID(), "v-blob")},
		Options: revision.ObjectWalkOptions{
			Filter:                lim100,
			FilterProvidedObjects: true,
		},
	})
	if err != nil || len(pathlessLimPromRep.PromisedLeaves) != 1 || pathlessLimPromRep.PromisedLeaves[0].HasPath {
		t.Fatalf("pathless promised blob under blob:limit=100 leaked HasPath=true: (%+v, %v)", pathlessLimPromRep.PromisedLeaves, err)
	}
	unclassOut, unclassRep, err := revision.CollectObjects(ctx, pStore, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{pStore.commit(t, c1.ID())}},
		Options: revision.ObjectWalkOptions{
			Filter:        lim100,
			ReportOmitted: true,
		},
	})
	if err != nil {
		t.Fatalf("promised walk under blob:limit=100: %v", err)
	}
	if containsObjectID(unclassOut, dirLookup.ID) || containsObjectID(unclassOut, topLookup.ID) {
		t.Fatalf("absent promised leaves must not be yielded: %+v", unclassOut)
	}
	if len(unclassRep.PromisedLeaves) != 2 {
		t.Fatalf("PromisedLeaves = %+v, want 2 leaves", unclassRep.PromisedLeaves)
	}
	for _, pl := range unclassRep.PromisedLeaves {
		switch pl.ID {
		case dirLookup.ID:
			if pl.Unclassified || pl.ExpectedKind != object.KindTree || pl.Path != "dir" {
				t.Fatalf("promised tree leaf = %+v, want Unclassified=false Path=dir", pl)
			}
		case topLookup.ID:
			if !pl.Unclassified || pl.ExpectedKind != object.KindBlob || pl.Path != "top" {
				t.Fatalf("promised blob leaf under blob:limit=100 = %+v, want Unclassified=true Path=top", pl)
			}
		default:
			t.Fatalf("unexpected promised leaf %+v", pl)
		}
	}
	// Must NOT invent omission membership for unclassified promised blob!
	if slices.Contains(unclassRep.Omitted, topLookup.ID) {
		t.Fatalf("Omitted invented size decision for unclassified promised blob: %v", unclassRep.Omitted)
	}

	// Attach SizeFetcher reporting topLookup size = 250 (>= 100) -> classified & omitted!
	withSF := promisor.WithSizeFetcher(pStore, promisor.SizeFetcherFunc(func(_ context.Context, ids ...object.ID) (map[object.ID]uint64, error) {
		res := make(map[object.ID]uint64, len(ids))
		for _, id := range ids {
			if id == topLookup.ID {
				res[id] = 250
			}
		}
		return res, nil
	}))
	_, sfRep, err := revision.CollectObjects(ctx, withSF, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c1, withSF).(object.Commit)}},
		Options: revision.ObjectWalkOptions{
			Filter:        lim100,
			ReportOmitted: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, pl := range sfRep.PromisedLeaves {
		if pl.ID == topLookup.ID && pl.Unclassified {
			t.Fatalf("SizeFetcher should classify promised blob: %+v", pl)
		}
	}
	if !slices.Contains(sfRep.Omitted, topLookup.ID) {
		t.Fatalf("SizeFetcher size=250 >= 100 should omit %s, got %v", topLookup.ID, sfRep.Omitted)
	}

	// Provisional subfilter omission withdrawn on a shallower or included second visit
	// in combine:(blob:limit=100 + tree:<d>) and combine:(blob:limit=100 + sparse):
	// when ReportOmitted=true and no other subfilter keeps the promised blob in Omitted,
	// its omission membership depends on its unknown size (Unclassified=true, Omitted=nil);
	// when a third subfilter (blob:none) keeps it in Omitted, Unclassified=false and Omitted=[B];
	// when ReportOmitted=false, emission is deterministically suppressed so Unclassified=false.
	provStore := newMemObjectStore(object.SHA1)
	provTree1Commit := makeCommit(t, provStore, 90, nil, commitOpts{
		files: map[string]string{
			"a_drop": "shared-promised-blob",
		},
	})
	provCommit := makeCommit(t, provStore, 100, nil, commitOpts{
		files: map[string]string{
			"a_drop/f": "shared-promised-blob",
			"z_keep":   "shared-promised-blob",
		},
	})
	sharedLookup, err := revision.LookupTreePath(ctx, mustCommitTree(t, provCommit), "z_keep")
	if err != nil {
		t.Fatal(err)
	}
	provStore.markPromised(sharedLookup.ID, "origin")

	tree1Filter, _ := revision.FilterTreeDepth(1)
	tree2Filter, _ := revision.FilterTreeDepth(2)
	sparseKeepZ, _ := revision.FilterSparseSelection(revision.NewSparsePatternSelection(
		wildmatch.ParsePathPatterns([]byte("/z_keep\n"), wildmatch.PathPatternOptions{}),
	))
	combTree1, _ := revision.FilterCombine(lim100, tree1Filter)
	combTree1WithBN, _ := revision.FilterCombine(lim100, tree1Filter, revision.FilterBlobNone())
	combTree2, _ := revision.FilterCombine(lim100, tree2Filter)
	combTree2WithBN, _ := revision.FilterCombine(lim100, tree2Filter, revision.FilterBlobNone())
	combSparse, _ := revision.FilterCombine(lim100, sparseKeepZ)
	combSparseWithBN, _ := revision.FilterCombine(lim100, sparseKeepZ, revision.FilterBlobNone())

	type provCase struct {
		name        string
		def         revision.ObjectWalkDefinition
		withTwoSubs revision.ObjectFilter
		withBlobNon revision.ObjectFilter
	}
	provTree1Root := mustCommitTree(t, provTree1Commit).ID()
	for _, tc := range []provCase{
		{
			name: "tree-depth-1-explicit-revisit",
			def: revision.ObjectWalkDefinition{
				Roots: []revision.ExplicitRoot{
					revision.ExplicitTreePathRoot(provTree1Root, ""),
					revision.ExplicitPathRoot(sharedLookup.ID, object.KindBlob, "z_keep"),
				},
				Options: revision.ObjectWalkOptions{FilterProvidedObjects: true},
			},
			withTwoSubs: combTree1,
			withBlobNon: combTree1WithBN,
		},
		{
			name: "tree-depth-2-commit-revisit",
			def: revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{Starts: []object.Commit{provStore.commit(t, provCommit.ID())}},
			},
			withTwoSubs: combTree2,
			withBlobNon: combTree2WithBN,
		},
		{
			name: "sparse-commit-revisit",
			def: revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{Starts: []object.Commit{provStore.commit(t, provCommit.ID())}},
			},
			withTwoSubs: combSparse,
			withBlobNon: combSparseWithBN,
		},
	} {
		// (a) ReportOmitted=true, provisional omit withdrawn -> Omitted=nil, Unclassified=true!
		defOmit := tc.def
		defOmit.Options.Filter = tc.withTwoSubs
		defOmit.Options.ReportOmitted = true
		outOmit, repOmit, wErr := revision.CollectObjects(ctx, provStore, defOmit)
		if wErr != nil {
			t.Fatalf("%s ReportOmitted=true: %v", tc.name, wErr)
		}
		if containsObjectID(outOmit, sharedLookup.ID) {
			t.Fatalf("%s yielded absent promised blob: %+v", tc.name, outOmit)
		}
		if repOmit.Omitted != nil {
			t.Fatalf("%s ReportOmitted=true Omitted = %v, want nil", tc.name, repOmit.Omitted)
		}
		if len(repOmit.PromisedLeaves) != 1 || repOmit.PromisedLeaves[0].ID != sharedLookup.ID || !repOmit.PromisedLeaves[0].Unclassified {
			t.Fatalf("%s ReportOmitted=true PromisedLeaves = %+v, want [{ID:%s Unclassified:true}]", tc.name, repOmit.PromisedLeaves, sharedLookup.ID)
		}

		// (b) ReportOmitted=true with third subfilter blob:none -> Omitted=[B], Unclassified=false!
		defBN := tc.def
		defBN.Options.Filter = tc.withBlobNon
		defBN.Options.ReportOmitted = true
		_, repBN, wErr := revision.CollectObjects(ctx, provStore, defBN)
		if wErr != nil {
			t.Fatalf("%s +blob:none ReportOmitted=true: %v", tc.name, wErr)
		}
		if !slices.Equal(repBN.Omitted, []object.ID{sharedLookup.ID}) {
			t.Fatalf("%s +blob:none Omitted = %v, want [%s]", tc.name, repBN.Omitted, sharedLookup.ID)
		}
		if len(repBN.PromisedLeaves) != 1 || repBN.PromisedLeaves[0].ID != sharedLookup.ID || repBN.PromisedLeaves[0].Unclassified {
			t.Fatalf("%s +blob:none PromisedLeaves = %+v, want [{ID:%s Unclassified:false}]", tc.name, repBN.PromisedLeaves, sharedLookup.ID)
		}

		// (c) ReportOmitted=false -> Omitted=nil, Unclassified=false!
		defNoOmit := tc.def
		defNoOmit.Options.Filter = tc.withTwoSubs
		defNoOmit.Options.ReportOmitted = false
		_, repNoOmit, wErr := revision.CollectObjects(ctx, provStore, defNoOmit)
		if wErr != nil {
			t.Fatalf("%s ReportOmitted=false: %v", tc.name, wErr)
		}
		if repNoOmit.Omitted != nil {
			t.Fatalf("%s ReportOmitted=false Omitted = %v, want nil", tc.name, repNoOmit.Omitted)
		}
		if len(repNoOmit.PromisedLeaves) != 1 || repNoOmit.PromisedLeaves[0].ID != sharedLookup.ID || repNoOmit.PromisedLeaves[0].Unclassified {
			t.Fatalf("%s ReportOmitted=false PromisedLeaves = %+v, want [{ID:%s Unclassified:false}]", tc.name, repNoOmit.PromisedLeaves, sharedLookup.ID)
		}
	}

	// 2. Missing policies: MissingFail (default), MissingOmit, MissingReport across commit parent, tree, blob, and untyped root.
	mStore := newMemObjectStore(object.SHA1)
	mc1 := makeCommit(t, mStore, 100, nil, commitOpts{files: map[string]string{"old": "old"}})
	mc2 := makeCommit(t, mStore, 200, []object.Commit{mc1}, commitOpts{
		files: map[string]string{
			"sub/a":   "va",
			"missing": "vm",
			"kept":    "vk",
		},
	})
	subTreeRes, _ := revision.LookupTreePath(ctx, mustCommitTree(t, mc2), "sub")
	missBlobRes, _ := revision.LookupTreePath(ctx, mustCommitTree(t, mc2), "missing")
	keptBlobRes, _ := revision.LookupTreePath(ctx, mustCommitTree(t, mc2), "kept")
	untypedRootID := mustHexID(t, object.SHA1, 0xdd)

	// Delete mc1 (parent commit), subTree, and missBlob from mStore (non-promised absence!).
	delete(mStore.objects, mc1.ID())
	delete(mStore.objects, subTreeRes.ID)
	delete(mStore.objects, missBlobRes.ID)

	// MissingFail fails on missing parent commit mc1 with ErrNotFound and mc1.ID() (REQ-object-walk-commit-error).
	_, _, err = revision.CollectObjects(ctx, mStore, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{mStore.commit(t, mc2.ID())}},
		Options: revision.ObjectWalkOptions{MissingPolicy: revision.MissingFail},
	})
	var missingErr *object.MissingObjectError
	if !errors.As(err, &missingErr) || missingErr.ID != mc1.ID() {
		t.Fatalf("MissingFail on missing parent = %#v, want MissingObjectError{ID:%s}", err, mc1.ID())
	}

	// Attach an exploding promisor Fetcher to verify MissingOmit/MissingReport disables fetch-on-miss!
	explodingFetchReader := promisor.NewReader(mStore, promisor.FetcherFunc(func(_ context.Context, _ ...object.ID) error {
		return errors.New("fetcher must not be called when MissingPolicy != MissingFail")
	}))
	repOut, repInfo, err := revision.CollectObjects(ctx, explodingFetchReader, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(mc2, explodingFetchReader).(object.Commit)}},
		Roots:   []revision.ExplicitRoot{revision.ExplicitIDRoot(untypedRootID)},
		Options: revision.ObjectWalkOptions{MissingPolicy: revision.MissingReport},
	})
	if err != nil {
		t.Fatalf("MissingReport walk: %v", err)
	}
	if !containsObjectID(repOut, mc2.ID()) || !containsObjectID(repOut, keptBlobRes.ID) {
		t.Fatalf("MissingReport omitted held objects: %+v", repOut)
	}
	if len(repInfo.MissingCommitCuts) != 1 || repInfo.MissingCommitCuts[0].ID != mc1.ID() || !repInfo.MissingCommitCuts[0].Started {
		t.Fatalf("MissingCommitCuts = %+v, want [{ID:%s Started:true}]", repInfo.MissingCommitCuts, mc1.ID())
	}
	foundByID := make(map[object.ID]revision.MissingObjectRecord, len(repInfo.MissingObjects))
	for _, mr := range repInfo.MissingObjects {
		foundByID[mr.ID] = mr
	}
	if len(foundByID) != 4 {
		t.Fatalf("MissingObjects = %+v, want 4 records", repInfo.MissingObjects)
	}
	if r := foundByID[untypedRootID]; r.HasExpectedKind || r.HasPath {
		t.Fatalf("untyped missing root = %+v, want HasExpectedKind=false HasPath=false", r)
	}
	if r := foundByID[mc1.ID()]; !r.HasExpectedKind || r.ExpectedKind != object.KindCommit || r.HasPath {
		t.Fatalf("missing commit record = %+v, want KindCommit HasPath=false", r)
	}
	if r := foundByID[subTreeRes.ID]; !r.HasExpectedKind || r.ExpectedKind != object.KindTree || !r.HasPath || r.Path != "sub" {
		t.Fatalf("missing tree record = %+v, want KindTree Path=sub", r)
	}
	if r := foundByID[missBlobRes.ID]; !r.HasExpectedKind || r.ExpectedKind != object.KindBlob || !r.HasPath || r.Path != "missing" {
		t.Fatalf("missing blob record = %+v, want KindBlob Path=missing", r)
	}

	// 3. Malformed tree entries fail with ErrMalformedObject and yield ZERO rows derived from that tree (REQ-object-walk-read-errors).
	badStore := newMemObjectStore(object.SHA1)
	goodBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("good"))
	badStore.put(goodBlob)
	// Build a syntactically malformed raw tree payload where entry 1 looks like goodBlob and entry 2 is truncated!
	var malformedTreeRaw []byte
	malformedTreeRaw = append(malformedTreeRaw, []byte("100644 first\x00")...)
	malformedTreeRaw = append(malformedTreeRaw, goodBlob.ID().RawBytes()...)
	malformedTreeRaw = append(malformedTreeRaw, []byte("100644 truncated")...) // missing NUL + OID!
	badTreeID := mustHexID(t, object.SHA1, 0xef)
	badTreeObj, err := object.NewLazyObject(badTreeID, object.KindTree, object.NewBytesContent(malformedTreeRaw), badStore)
	if err != nil {
		t.Fatal(err)
	}
	badStore.put(badTreeObj)

	var yieldedFromBad []revision.ObjectWalkEntry
	_, badErr := revision.WalkObjects(ctx, badStore, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{revision.ExplicitTreePathRoot(badTreeID, "")},
	}, func(e revision.ObjectWalkEntry) error {
		yieldedFromBad = append(yieldedFromBad, e)
		return nil
	})
	if !errors.Is(badErr, object.ErrMalformedObject) || len(yieldedFromBad) != 0 {
		t.Fatalf("malformed tree = (yielded=%+v, err=%v), want 0 rows and ErrMalformedObject", yieldedFromBad, badErr)
	}

	// Unexpected object type (tree entry mode 040000 pointing to a blob ID) fails with ErrUnexpectedObjectType.
	wrongTypeRaw := append([]byte("40000 sub\x00"), goodBlob.ID().RawBytes()...)
	wrongTreeID := mustHexID(t, object.SHA1, 0xf0)
	wrongTreeObj, _ := object.NewLazyObject(wrongTreeID, object.KindTree, object.NewBytesContent(wrongTypeRaw), badStore)
	badStore.put(wrongTreeObj)
	_, _, uotErr := revision.CollectObjects(ctx, badStore, revision.ObjectWalkDefinition{
		Roots: []revision.ExplicitRoot{revision.ExplicitTreePathRoot(wrongTreeID, "")},
	})
	var uot *object.UnexpectedObjectTypeError
	if !errors.As(uotErr, &uot) || uot.ID != goodBlob.ID() || uot.Expected != object.KindTree || uot.Actual != object.KindBlob {
		t.Fatalf("wrong entry type = %#v, want UnexpectedObjectTypeError{ID:%s, Expected:tree, Actual:blob}", uotErr, goodBlob.ID())
	}
}

func TestObjectReachabilityAcceleratorContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-accelerator",
		"REQ-object-walk-accelerator-paths",
		"REQ-object-walk-accelerator-graph",
		"REQ-object-walk-accelerator-correspondence",
		"REQ-object-walk-accelerator-damage",
		"REQ-object-walk-paths-required",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	c1 := makeCommit(t, store, 100, nil, commitOpts{files: map[string]string{"dir/f": "v1"}})
	c2 := makeCommit(t, store, 200, []object.Commit{c1}, commitOpts{files: map[string]string{"dir/f": "v2"}})
	f2Res, _ := revision.LookupTreePath(ctx, mustCommitTree(t, c2), "dir/f")
	d2Res, _ := revision.LookupTreePath(ctx, mustCommitTree(t, c2), "dir")

	// 1. Pathless accelerator sets PathsUnavailable=true and strips any invented paths when PathMode=ObjectPathsOptional,
	// AND is bypassed automatically when PathMode=ObjectPathsRequired!
	accelCalled := 0
	accelRunCalled := 0
	pathlessAccel := revision.ObjectReachabilityAcceleratorFunc(func(_ context.Context, req revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
		accelCalled++
		return revision.ObjectAccelerationPlan{
			PathsAvailable: false,
			Run: func(_ context.Context, emit func(revision.ObjectWalkEntry) error) (revision.ObjectAccelerationReport, error) {
				accelRunCalled++
				for _, sc := range req.SelectedCommits {
					if err := emit(revision.ObjectWalkEntry{ID: sc.ID(), Kind: object.KindCommit}); err != nil {
						return revision.ObjectAccelerationReport{}, err
					}
				}
				// Even if an accelerator tries to pass a fake path when PathsAvailable=false, WalkObjects strips it!
				if err := emit(revision.ObjectWalkEntry{ID: mustCommitTree(t, c2).ID(), Kind: object.KindTree, Path: "invented", HasPath: true}); err != nil {
					return revision.ObjectAccelerationReport{}, err
				}
				if err := emit(revision.ObjectWalkEntry{ID: d2Res.ID, Kind: object.KindTree}); err != nil {
					return revision.ObjectAccelerationReport{}, err
				}
				if err := emit(revision.ObjectWalkEntry{ID: f2Res.ID, Kind: object.KindBlob}); err != nil {
					return revision.ObjectAccelerationReport{}, err
				}
				return revision.ObjectAccelerationReport{}, nil
			},
		}, true, nil
	})

	optOut, optRep, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c2}, Excludes: []object.Commit{c1}},
		Options: revision.ObjectWalkOptions{
			PathMode:    revision.ObjectPathsOptional,
			Accelerator: pathlessAccel,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !optRep.PathsUnavailable || accelRunCalled != 1 {
		t.Fatalf("optional pathless accel: PathsUnavailable=%v, runCalled=%d", optRep.PathsUnavailable, accelRunCalled)
	}
	for _, e := range optOut {
		if e.HasPath || e.Path != "" {
			t.Fatalf("pathless accelerator leaked invented path: %+v", e)
		}
	}

	// With ObjectPathsRequired, plan.Run is NOT called and path-bearing traversal supplies first accepted paths!
	reqOut, reqRep, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c2}, Excludes: []object.Commit{c1}},
		Options: revision.ObjectWalkOptions{
			PathMode:    revision.ObjectPathsRequired,
			Accelerator: pathlessAccel,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if reqRep.PathsUnavailable || accelRunCalled != 1 {
		t.Fatalf("ObjectPathsRequired failed to bypass pathless accelerator: PathsUnavailable=%v, runCalled=%d", reqRep.PathsUnavailable, accelRunCalled)
	}
	foundBlobPath := false
	for _, e := range reqOut {
		if e.ID == f2Res.ID && e.HasPath && e.Path == "dir/f" {
			foundBlobPath = true
		}
	}
	if !foundBlobPath {
		t.Fatalf("fallback path-bearing walk missing dir/f path: %+v", reqOut)
	}

	// 2. Active replace.Source bypasses accelerator completely (REQ-object-walk-accelerator-correspondence).
	repMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: mustHexID(t, object.SHA1, 0x91),
		TargetID:   mustHexID(t, object.SHA1, 0x92),
	})
	if err != nil {
		t.Fatal(err)
	}
	repReader := replace.MustNewReader(store, repMap)
	prevCalled := accelCalled
	if _, _, err := revision.CollectObjects(ctx, repReader, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c2, repReader).(object.Commit)}, Excludes: []object.Commit{object.BindReader(c1, repReader).(object.Commit)}},
		Options: revision.ObjectWalkOptions{Accelerator: pathlessAccel},
	}); err != nil {
		t.Fatal(err)
	}
	if accelCalled != prevCalled {
		t.Fatalf("active replace.Source must bypass ObjectReachabilityAccelerator")
	}

	// Uncomparable object.Reader wrapping active replace.Source OR shallow.WithParentOverrides
	// on commit handles (while objs itself is plain store) must STILL block Accelerator!
	uncompReplace := uncomparableReader{base: repReader, extra: map[string]int{"k": 1}}
	if _, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c2, uncompReplace).(object.Commit)}},
		Options: revision.ObjectWalkOptions{Accelerator: pathlessAccel},
	}); err != nil {
		t.Fatal(err)
	}
	if accelCalled != prevCalled {
		t.Fatalf("uncomparable replace.Source commit reader must bypass ObjectReachabilityAccelerator")
	}

	overrideReader := shallow.WithParentOverrides(store, map[object.ID][]object.ID{c2.ID(): nil})
	uncompOverride := uncomparableReader{base: overrideReader, extra: map[string]int{"k": 2}}
	if _, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c2, uncompOverride).(object.Commit)}},
		Options: revision.ObjectWalkOptions{Accelerator: pathlessAccel},
	}); err != nil {
		t.Fatal(err)
	}
	if accelCalled != prevCalled {
		t.Fatalf("uncomparable ParentOverrideSource commit reader must bypass ObjectReachabilityAccelerator")
	}

	// Accelerator Commits WalkDefinition propagation and ReportOmitted filtering/suppression!
	omittedOnlyA := mustHexID(t, object.SHA1, 0xe1)
	omittedOnlyB := mustHexID(t, object.SHA1, 0xe2)
	var observedFirstParent bool
	var observedMaxCount opt.Val[int]
	omittedAccel := revision.ObjectReachabilityAcceleratorFunc(func(_ context.Context, req revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
		observedFirstParent = req.Commits.Options.FirstParent
		observedMaxCount = req.Commits.Options.MaxCount
		return revision.ObjectAccelerationPlan{
			PathsAvailable: true,
			Run: func(_ context.Context, emit func(revision.ObjectWalkEntry) error) (revision.ObjectAccelerationReport, error) {
				if err := emit(revision.ObjectWalkEntry{ID: c2.ID(), Kind: object.KindCommit}); err != nil {
					return revision.ObjectAccelerationReport{}, err
				}
				return revision.ObjectAccelerationReport{
					// Include c2.ID() (which WAS emitted!), duplicates, and unsorted IDs.
					Omitted: []object.ID{omittedOnlyB, c2.ID(), omittedOnlyA, omittedOnlyB},
				}, nil
			},
		}, true, nil
	})
	_, noOmitRep, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:  []object.Commit{c2},
			Options: revision.WalkOptions{FirstParent: true, MaxCount: opt.Of(7)},
		},
		Options: revision.ObjectWalkOptions{
			ReportOmitted: false,
			Accelerator:   omittedAccel,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !observedFirstParent || observedMaxCount != opt.Of(7) {
		t.Fatalf("ObjectAccelerationRequest.Commits options not propagated: FirstParent=%v MaxCount=%v", observedFirstParent, observedMaxCount)
	}
	if noOmitRep.Omitted != nil {
		t.Fatalf("ReportOmitted=false leaked Omitted=%v, want nil", noOmitRep.Omitted)
	}

	_, withOmitRep, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c2}},
		Options: revision.ObjectWalkOptions{
			ReportOmitted: true,
			Accelerator:   omittedAccel,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantOmitted := []object.ID{omittedOnlyA, omittedOnlyB}
	object.SortIDs(wantOmitted)
	if !slices.Equal(withOmitRep.Omitted, wantOmitted) {
		t.Fatalf("ReportOmitted=true accelerator Omitted = %v, want %v (sorted, compacted, minus emitted)", withOmitRep.Omitted, wantOmitted)
	}

	// 3. Absent accelerator data (ok=false, err=nil) falls back cleanly; corrupt data propagates ErrCorruptObject (REQ-object-walk-accelerator-damage).
	absentAccel := revision.ObjectReachabilityAcceleratorFunc(func(_ context.Context, _ revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
		return revision.ObjectAccelerationPlan{}, false, nil
	})
	fbOut, fbRep, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c2}, Excludes: []object.Commit{c1}},
		Options: revision.ObjectWalkOptions{Accelerator: absentAccel},
	})
	if err != nil || fbRep.PathsUnavailable || !slices.Equal(fbOut, reqOut) {
		t.Fatalf("absent accelerator fallback mismatch: (%+v, %+v, %v)", fbOut, fbRep, err)
	}

	corruptAccel := revision.ObjectReachabilityAcceleratorFunc(func(_ context.Context, _ revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
		return revision.ObjectAccelerationPlan{}, false, &object.CorruptError{Detail: "corrupt bitmap header"}
	})
	if _, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c2}},
		Options: revision.ObjectWalkOptions{Accelerator: corruptAccel},
	}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("corrupt accelerator = %v, want ErrCorrupt", err)
	}
}

func TestExclusionAlgebraInclusionRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-once",
		"REQ-object-walk-lower-bound",
		"REQ-object-walk-plain-exclusion",
		"REQ-object-walk-sparse-marking",
		"REQ-object-walk-exact",
	)

	ctx := context.Background()
	dirs := []string{"a", "b", "a/sub", "b/sub"}
	names := []string{"x", "y"}
	blobs := []string{"v0", "v1", "v2"}

	rapid.Check(t, func(rt *rapid.T) {
		store := newMemObjectStore(object.SHA1)
		nCommits := rapid.IntRange(2, 7).Draw(rt, "nCommits")
		commits := make([]object.Commit, nCommits)
		for i := range nCommits {
			var parents []object.Commit
			if i > 0 {
				p1 := rapid.IntRange(0, i-1).Draw(rt, fmt.Sprintf("p1_%d", i))
				parents = append(parents, commits[p1])
				if i > 1 && rapid.Bool().Draw(rt, fmt.Sprintf("merge_%d", i)) {
					p2 := rapid.IntRange(0, i-1).Draw(rt, fmt.Sprintf("p2_%d", i))
					if p2 != p1 {
						parents = append(parents, commits[p2])
					}
				}
			}
			files := make(map[string]string)
			for _, d := range dirs {
				for _, nm := range names {
					if rapid.Bool().Draw(rt, fmt.Sprintf("present_%d_%s_%s", i, d, nm)) {
						files[d+"/"+nm] = blobs[rapid.IntRange(0, len(blobs)-1).Draw(rt, fmt.Sprintf("val_%d_%s_%s", i, d, nm))]
					}
				}
			}
			commits[i] = makeCommit(t, store, int64(100+i*10), parents, commitOpts{files: files})
		}

		startIdx := rapid.IntRange(0, nCommits-1).Draw(rt, "start")
		excIdx := rapid.IntRange(0, nCommits-1).Draw(rt, "exc")

		posAll, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{Starts: []object.Commit{commits[startIdx]}},
		})
		if err != nil {
			rt.Fatal(err)
		}
		negAll, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{Starts: []object.Commit{commits[excIdx]}},
		})
		if err != nil {
			rt.Fatal(err)
		}

		collectSet := func(mode revision.ExclusionMode) (map[object.ID]object.Kind, []revision.ObjectWalkEntry) {
			out, _, wErr := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{commits[startIdx]},
					Excludes: []object.Commit{commits[excIdx]},
				},
				Options: revision.ObjectWalkOptions{Exclusion: mode},
			})
			if wErr != nil {
				rt.Fatal(wErr)
			}
			m := make(map[object.ID]object.Kind, len(out))
			for _, e := range out {
				if _, dup := m[e.ID]; dup {
					rt.Fatalf("duplicate ID %s in mode %s", e.ID, mode)
				}
				m[e.ID] = e.Kind
			}
			return m, out
		}

		posSet := make(map[object.ID]object.Kind, len(posAll))
		for _, e := range posAll {
			posSet[e.ID] = e.Kind
		}
		negSet := make(map[object.ID]object.Kind, len(negAll))
		for _, e := range negAll {
			negSet[e.ID] = e.Kind
		}

		exactSet, _ := collectSet(revision.ExclusionExact)
		plainSet, _ := collectSet(revision.ExclusionPlain)
		sparseSet, _ := collectSet(revision.ExclusionSparse)

		// 1. Exact == Pos \ Neg!
		wantExact := make(map[object.ID]object.Kind)
		for id, k := range posSet {
			if _, inNeg := negSet[id]; !inNeg {
				wantExact[id] = k
			}
		}
		if len(exactSet) != len(wantExact) {
			rt.Fatalf("Exact cardinality %d != |Pos \\ Neg| %d", len(exactSet), len(wantExact))
		}
		for id := range wantExact {
			if _, ok := exactSet[id]; !ok {
				rt.Fatalf("Exact missing %s from Pos \\ Neg", id)
			}
		}

		// 2. Exact ⊆ Plain ⊆ Sparse ⊆ Pos, and NO excluded commits appear in Plain or Sparse!
		for id := range exactSet {
			if _, ok := plainSet[id]; !ok {
				rt.Fatalf("Plain missing %s from Exact", id)
			}
		}
		for id := range plainSet {
			if _, ok := sparseSet[id]; !ok {
				rt.Fatalf("Sparse missing %s from Plain", id)
			}
		}
		for id, k := range sparseSet {
			if _, ok := posSet[id]; !ok {
				rt.Fatalf("Sparse emitted unrelated object %s outside Pos", id)
			}
			if k == object.KindCommit {
				if _, inNeg := negSet[id]; inNeg {
					rt.Fatalf("Sparse emitted excluded commit %s", id)
				}
			}
		}
	})
}

type mockObjAccelReader struct {
	object.Reader
	accel revision.ObjectReachabilityAccelerator
}

func (r *mockObjAccelReader) Format() object.Format {
	if f, ok := object.UnwrapAs[object.Formatter](r.Reader); ok {
		return f.Format()
	}
	return object.FormatUnset
}

func (r *mockObjAccelReader) UnwrapStore() object.Reader { return r.Reader }

func (r *mockObjAccelReader) AccelerateObjectWalk(ctx context.Context, req revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
	if r.accel == nil {
		return revision.ObjectAccelerationPlan{}, false, nil
	}
	return r.accel.AccelerateObjectWalk(ctx, req)
}

type mockInterceptObjAccelReader struct {
	object.Reader
	caps []any
}

func (r *mockInterceptObjAccelReader) Format() object.Format {
	if f, ok := object.UnwrapAs[object.Formatter](r.Reader); ok {
		return f.Format()
	}
	return object.FormatUnset
}

func (r *mockInterceptObjAccelReader) UnwrapStore() object.Reader { return r.Reader }
func (r *mockInterceptObjAccelReader) InterceptedCapabilities() []any {
	return r.caps
}

type mockShallowDecorator struct {
	object.Reader
	boundary []object.ID
}

func (r *mockShallowDecorator) Format() object.Format {
	if f, ok := object.UnwrapAs[object.Formatter](r.Reader); ok {
		return f.Format()
	}
	return object.FormatUnset
}

func (r *mockShallowDecorator) UnwrapStore() object.Reader { return r.Reader }
func (r *mockShallowDecorator) ShallowBoundary(_ context.Context) ([]object.ID, error) {
	return slices.Clone(r.boundary), nil
}

func TestObjectReachabilityAcceleratorReaderDiscovery(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-accelerator",
		"REQ-object-walk-accelerator-correspondence",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	c1 := makeCommit(t, store, 100, nil, commitOpts{files: map[string]string{"f.txt": "v1"}})
	c2 := makeCommit(t, store, 200, []object.Commit{c1}, commitOpts{files: map[string]string{"f.txt": "v2"}})

	readerCalls := 0
	readerAccel := revision.ObjectReachabilityAcceleratorFunc(func(_ context.Context, req revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
		readerCalls++
		return revision.ObjectAccelerationPlan{
			PathsAvailable: false,
			Run: func(_ context.Context, emit func(revision.ObjectWalkEntry) error) (revision.ObjectAccelerationReport, error) {
				for _, sc := range req.SelectedCommits {
					if err := emit(revision.ObjectWalkEntry{ID: sc.ID(), Kind: object.KindCommit}); err != nil {
						return revision.ObjectAccelerationReport{}, err
					}
				}
				return revision.ObjectAccelerationReport{}, nil
			},
		}, true, nil
	})

	// 1. Direct ObjectReachabilityAccelerator on objs when opts.Accelerator == nil.
	accelStore := &mockObjAccelReader{Reader: store, accel: readerAccel}
	_, rep1, err := revision.CollectObjects(ctx, accelStore, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c2, accelStore).(object.Commit)}},
	})
	if err != nil || !rep1.PathsUnavailable || readerCalls != 1 {
		t.Fatalf("direct reader accelerator: err=%v PathsUnavailable=%v calls=%d", err, rep1.PathsUnavailable, readerCalls)
	}

	// 2. InterceptedCapabilities discovery on objs.
	interceptStore := &mockInterceptObjAccelReader{Reader: store, caps: []any{readerAccel}}
	_, rep2, err := revision.CollectObjects(ctx, interceptStore, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c2, interceptStore).(object.Commit)}},
	})
	if err != nil || !rep2.PathsUnavailable || readerCalls != 2 {
		t.Fatalf("intercepted reader accelerator: err=%v PathsUnavailable=%v calls=%d", err, rep2.PathsUnavailable, readerCalls)
	}

	// 3. Ordinary StoreUnwrapper decorator preserves inner ObjectReachabilityAccelerator.
	wrappedPlain := &mockInterceptObjAccelReader{Reader: accelStore}
	_, rep3, err := revision.CollectObjects(ctx, wrappedPlain, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c2, wrappedPlain).(object.Commit)}},
	})
	if err != nil || !rep3.PathsUnavailable || readerCalls != 3 {
		t.Fatalf("decorator unwrap accelerator: err=%v PathsUnavailable=%v calls=%d", err, rep3.PathsUnavailable, readerCalls)
	}

	// 4. Explicit opts.Accelerator takes precedence over objs's ObjectReachabilityAccelerator.
	explicitCalls := 0
	explicitAccel := revision.ObjectReachabilityAcceleratorFunc(func(_ context.Context, req revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
		explicitCalls++
		return revision.ObjectAccelerationPlan{
			PathsAvailable: true,
			Run: func(_ context.Context, emit func(revision.ObjectWalkEntry) error) (revision.ObjectAccelerationReport, error) {
				for _, sc := range req.SelectedCommits {
					if err := emit(revision.ObjectWalkEntry{ID: sc.ID(), Kind: object.KindCommit}); err != nil {
						return revision.ObjectAccelerationReport{}, err
					}
				}
				return revision.ObjectAccelerationReport{}, nil
			},
		}, true, nil
	})
	_, rep4, err := revision.CollectObjects(ctx, accelStore, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c2, accelStore).(object.Commit)}},
		Options: revision.ObjectWalkOptions{Accelerator: explicitAccel},
	})
	if err != nil || rep4.PathsUnavailable || explicitCalls != 1 || readerCalls != 3 {
		t.Fatalf("explicit precedence failed: err=%v PathsUnavailable=%v explicitCalls=%d readerCalls=%d", err, rep4.PathsUnavailable, explicitCalls, readerCalls)
	}

	// 5. Outer active ShallowSource, ParentOverrideSource, and replace.Source block tunneling to inner ObjectReachabilityAccelerator
	// AND block explicit opts.Accelerator when shallow boundaries are active.
	outerShallow := &mockShallowDecorator{Reader: accelStore, boundary: []object.ID{c1.ID()}}
	if _, _, err := revision.CollectObjects(ctx, outerShallow, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c2, outerShallow).(object.Commit)}},
		Options: revision.ObjectWalkOptions{Accelerator: explicitAccel},
	}); err != nil {
		t.Fatal(err)
	}
	if explicitCalls != 1 {
		t.Fatalf("explicit Accelerator invoked despite active ShallowSource (explicitCalls=%d)", explicitCalls)
	}
	if _, _, err := revision.CollectObjects(ctx, outerShallow, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c2, outerShallow).(object.Commit)}},
	}); err != nil {
		t.Fatal(err)
	}
	if readerCalls != 3 {
		t.Fatalf("outer active ShallowSource tunneled to inner accelerator (calls=%d)", readerCalls)
	}

	outerOverride := shallow.WithParentOverrides(accelStore, map[object.ID][]object.ID{c2.ID(): nil})
	if _, _, err := revision.CollectObjects(ctx, outerOverride, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c2, outerOverride).(object.Commit)}},
	}); err != nil {
		t.Fatal(err)
	}
	if readerCalls != 3 {
		t.Fatalf("outer ParentOverrideSource tunneled to inner accelerator (calls=%d)", readerCalls)
	}

	repMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: mustHexID(t, object.SHA1, 0x71),
		TargetID:   mustHexID(t, object.SHA1, 0x72),
	})
	if err != nil {
		t.Fatal(err)
	}
	outerReplace := replace.MustNewReader(accelStore, repMap)
	if _, _, err := revision.CollectObjects(ctx, outerReplace, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c2, outerReplace).(object.Commit)}},
	}); err != nil {
		t.Fatal(err)
	}
	if readerCalls != 3 {
		t.Fatalf("outer replace.Source tunneled to inner accelerator (calls=%d)", readerCalls)
	}

	// 6. Outer ObjectReachabilityAccelerator wrapping inner active ShallowSource, ParentOverrideSource, or replace.Source also suppresses acceleration.
	for _, inner := range []object.Reader{
		&mockShallowDecorator{Reader: store, boundary: []object.ID{c2.ID()}},
		shallow.WithParentOverrides(store, map[object.ID][]object.ID{c2.ID(): nil}),
		replace.MustNewReader(store, repMap),
	} {
		accelOverInner := &mockObjAccelReader{Reader: inner, accel: readerAccel}
		if _, repInner, err := revision.CollectObjects(ctx, accelOverInner, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c2, accelOverInner).(object.Commit)}},
		}); err != nil || repInner.PathsUnavailable {
			t.Fatalf("outer accelerator over inner overlay/shallow must not accelerate: rep=%+v err=%v", repInner, err)
		}
		if readerCalls != 3 {
			t.Fatalf("outer accelerator invoked despite inner overlay/shallow (calls=%d)", readerCalls)
		}
	}
}
