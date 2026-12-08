package merge_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestSubmoduleFastForwardCandidatesAndInnerMerge(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-submodules",
		"REQ-merge-tree-inner-context",
		"REQ-merge-tree-conflict-kinds",
		"REQ-merge-tree-message-types",
	)

	ctx := context.Background()
	superObjs := newMemObjStore(object.SHA1)
	subObjs := newMemObjStore(object.SHA1)
	subRefs, subBrick, _ := newMemRefStore(object.SHA1)

	// Build submodule commit DAG:
	//   sBase -> sOurs
	//   sBase -> sTheirs (and sFF child of sOurs + sTheirs)
	tBase := mustTreeFromFiles(ctx, subObjs, map[string]fileSpec{"sub.txt": regFile("base\n")})
	sBase := mustCommit(ctx, subObjs, tBase, nil, "sub base\n", 100)

	tOurs := mustTreeFromFiles(ctx, subObjs, map[string]fileSpec{"sub.txt": regFile("ours\n")})
	sOurs := mustCommit(ctx, subObjs, tOurs, []object.Commit{sBase}, "sub ours\n", 200)

	tTheirs := mustTreeFromFiles(ctx, subObjs, map[string]fileSpec{"sub.txt": regFile("theirs\n")})
	sTheirs := mustCommit(ctx, subObjs, tTheirs, []object.Commit{sBase}, "sub theirs\n", 300)

	// Fast-forward child of sBase -> sOurs -> sDescendant
	tDesc := mustTreeFromFiles(ctx, subObjs, map[string]fileSpec{"sub.txt": regFile("descendant\n")})
	sDesc := mustCommit(ctx, subObjs, tDesc, []object.Commit{sOurs}, "sub descendant\n", 400)

	var nilSub merge.SubmoduleResolverFunc
	if _, _, err := nilSub.ResolveSubmodule(ctx, "sub"); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("nil SubmoduleResolverFunc = %v, want ErrInvalidMergeOptions", err)
	}

	// 1. Uninitialized submodule source -> ConflictBothModified + NoticeSubmoduleNotInitialized.
	baseSuper := mustTreeFromFiles(ctx, superObjs, map[string]fileSpec{"sub": gitlinkSpec(sBase.ID())})
	oursSuper := mustTreeFromFiles(ctx, superObjs, map[string]fileSpec{"sub": gitlinkSpec(sOurs.ID())})
	descSuper := mustTreeFromFiles(ctx, superObjs, map[string]fileSpec{"sub": gitlinkSpec(sDesc.ID())})
	theirsSuper := mustTreeFromFiles(ctx, superObjs, map[string]fileSpec{"sub": gitlinkSpec(sTheirs.ID())})

	opts := merge.DefaultTreeOptions()
	resNoSrc, err := merge.Trees(ctx, superObjs, baseSuper, oursSuper, descSuper, opts)
	if err != nil {
		t.Fatalf("Trees(uninitialized submodule): %v", err)
	}
	if resNoSrc.Clean() || len(resNoSrc.Conflicts) != 1 || resNoSrc.Conflicts[0].Kind != merge.ConflictBothModified {
		t.Fatalf("expected ConflictBothModified on uninitialized submodule, got %+v", resNoSrc.Conflicts)
	}
	if !slices.ContainsFunc(resNoSrc.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeConflictSubmoduleNotInitialized
	}) {
		t.Fatalf("expected NoticeConflictSubmoduleNotInitialized, got %+v", resNoSrc.Notices)
	}

	// 2. Fast-forward submodule merge when Submodules resolver supplies commit history.
	opts.Submodules = merge.SubmoduleResolverFunc(func(_ context.Context, path string) (merge.SubmoduleSource, bool, error) {
		if path == "sub" {
			return merge.SubmoduleSource{Objects: subObjs, References: subRefs}, true, nil
		}
		return merge.SubmoduleSource{}, false, nil
	})
	resFF, err := merge.Trees(ctx, superObjs, baseSuper, oursSuper, descSuper, opts)
	if err != nil {
		t.Fatalf("Trees(submodule FF): %v", err)
	}
	if !resFF.Clean() {
		t.Fatalf("expected clean submodule FF, got conflicts %+v", resFF.Conflicts)
	}
	flatFF, err := readTreeFlat(ctx, resFF.Tree)
	if err != nil || flatFF["sub"].gitlink != sDesc.ID() {
		t.Fatalf("submodule FF gitlink = %+v (err=%v), want %s", flatFF["sub"], err, sDesc.ID())
	}
	if !slices.ContainsFunc(resFF.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeFastForwardingSubmodule
	}) {
		t.Fatalf("expected NoticeFastForwardingSubmodule, got %+v", resFF.Notices)
	}

	// 3. Rewound submodule history (base is NOT an ancestor of ours) -> NoticeConflictSubmoduleMayHaveRewinds.
	resRewind, err := merge.Trees(ctx, superObjs, descSuper, baseSuper, theirsSuper, opts)
	if err != nil {
		t.Fatalf("Trees(submodule rewind): %v", err)
	}
	if resRewind.Clean() || !slices.ContainsFunc(resRewind.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeConflictSubmoduleMayHaveRewinds
	}) {
		t.Fatalf("expected NoticeConflictSubmoduleMayHaveRewinds, got clean=%v notices=%+v", resRewind.Clean(), resRewind.Notices)
	}

	// 4. Non-FF divergent submodule with 0 candidates -> NoticeConflictSubmodule + ConflictBothModified.
	resNoCand, err := merge.Trees(ctx, superObjs, baseSuper, oursSuper, theirsSuper, opts)
	if err != nil {
		t.Fatalf("Trees(divergent submodule 0 candidates): %v", err)
	}
	if resNoCand.Clean() || !slices.ContainsFunc(resNoCand.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeConflictSubmodule
	}) {
		t.Fatalf("expected NoticeConflictSubmodule, got %+v", resNoCand.Notices)
	}

	// 5. Single merge commit candidate in submodule references -> outer merge still conflicts with
	// NoticeConflictSubmodulePossibleResolve + SubmoduleMergeCommits populated; inner merge resolves to candidate!
	tMerged := mustTreeFromFiles(ctx, subObjs, map[string]fileSpec{"sub.txt": regFile("merged\n")})
	sCand1 := mustCommit(ctx, subObjs, tMerged, []object.Commit{sOurs, sTheirs}, "merge sub 1\n", 500)
	subBrick.setDirect("refs/heads/main", sCand1.ID())

	resOneCand, err := merge.Trees(ctx, superObjs, baseSuper, oursSuper, theirsSuper, opts)
	if err != nil {
		t.Fatalf("Trees(1 candidate outer): %v", err)
	}
	if resOneCand.Clean() || len(resOneCand.Conflicts) != 1 ||
		len(resOneCand.Conflicts[0].SubmoduleMergeCommits) != 1 ||
		resOneCand.Conflicts[0].SubmoduleMergeCommits[0] != sCand1.ID() {
		t.Fatalf("expected 1 SubmoduleMergeCommit %s, got %+v", sCand1.ID(), resOneCand.Conflicts)
	}
	if !slices.ContainsFunc(resOneCand.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeConflictSubmodulePossibleResolve
	}) {
		t.Fatalf("expected NoticeConflictSubmodulePossibleResolve, got %+v", resOneCand.Notices)
	}

	optsInner := opts
	optsInner.Inner = true
	optsInner.Depth = 1
	resInnerOne, err := merge.Trees(ctx, superObjs, baseSuper, oursSuper, theirsSuper, optsInner)
	if err != nil {
		t.Fatalf("Trees(1 candidate inner): %v", err)
	}
	flatInner, err := readTreeFlat(ctx, resInnerOne.Tree)
	if err != nil || flatInner["sub"].gitlink != sBase.ID() {
		t.Fatalf("inner non-FF submodule fallback gitlink = %+v (err=%v), want base %s", flatInner["sub"], err, sBase.ID())
	}

	// 6. Multiple independent merge commit candidates -> NoticeConflictSubmodulePossibleResolve (outer)
	// with both candidate IDs recorded, and inner merge retains base gitlink.
	sCand2 := mustCommit(ctx, subObjs, tMerged, []object.Commit{sTheirs, sOurs}, "merge sub 2\n", 600)
	subBrick.setDirect("refs/heads/alt", sCand2.ID())

	resTwoCand, err := merge.Trees(ctx, superObjs, baseSuper, oursSuper, theirsSuper, opts)
	if err != nil {
		t.Fatalf("Trees(2 candidates outer): %v", err)
	}
	if len(resTwoCand.Conflicts) != 1 || len(resTwoCand.Conflicts[0].SubmoduleMergeCommits) != 2 {
		t.Fatalf("expected 2 SubmoduleMergeCommits, got %+v", resTwoCand.Conflicts)
	}
	if !slices.ContainsFunc(resTwoCand.Notices, func(n merge.Notice) bool {
		return n.Type == merge.NoticeConflictSubmodulePossibleResolve
	}) {
		t.Fatalf("expected NoticeConflictSubmodulePossibleResolve, got %+v", resTwoCand.Notices)
	}

	resInnerTwo, err := merge.Trees(ctx, superObjs, baseSuper, oursSuper, theirsSuper, optsInner)
	if err != nil {
		t.Fatalf("Trees(2 candidates inner): %v", err)
	}
	flatInnerTwo, err := readTreeFlat(ctx, resInnerTwo.Tree)
	if err != nil || flatInnerTwo["sub"].gitlink != sBase.ID() {
		t.Fatalf("inner multi-candidate gitlink = %+v, want base %s", flatInnerTwo["sub"], sBase.ID())
	}
}
