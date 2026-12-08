package repository_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

type refsOnlyScanFilter struct{}

func (refsOnlyScanFilter) Validate(context.Context, reference.ValidationRequest) error {
	return nil
}

func (refsOnlyScanFilter) IncludeInScan(raw string) bool {
	return strings.HasPrefix(raw, "refs/")
}

func TestRepositoryReachabilityRootsAndErrorPropagation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-roots",
		"REQ-repository-round-barrier",
		"REQ-repository-native-roots",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)

	mainCommit := sampleID(object.SHA1, 0x01)
	tagID := sampleID(object.SHA1, 0x02)
	peeledID := sampleID(object.SHA1, 0x03)
	pseudoRootRef := sampleID(object.SHA1, 0x04)
	symLeafCommit := sampleID(object.SHA1, 0x05)
	reflogOld := sampleID(object.SHA1, 0x06)
	reflogNew := sampleID(object.SHA1, 0x07)
	extraTransferLogRoot := sampleID(object.SHA1, 0x08)
	mainIdxBlob := sampleID(object.SHA1, 0x09)
	wt1DetachedHead := sampleID(object.SHA1, 0x0a)
	wt1IdxBlob := sampleID(object.SHA1, 0x0b)
	wt1OpStateRoot := sampleID(object.SHA1, 0x0c)
	callerExtraRoot := sampleID(object.SHA1, 0x0d)
	gitlinkExcluded := sampleID(object.SHA1, 0xe1)

	baseRefs, mainBrick, mainLog := newMemRefStoreWithLog(object.SHA1)
	mainBrick.setDirect(reference.MustNewName("refs/heads/main"), mainCommit)
	mainBrick.setSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
	peeledVal, _ := reference.NewDirectPeeled(tagID, peeledID)
	mainBrick.shared.refs["refs/tags/v1.0"] = peeledVal
	mainBrick.setDirect(reference.MustNewName("ORIG_HEAD"), pseudoRootRef)
	mainBrick.setDirect(reference.MustNewName("HIDDEN_SYM_TARGET"), symLeafCommit)
	mainBrick.setSymbolic(reference.MustNewName("refs/heads/sym"), reference.MustNewName("HIDDEN_SYM_TARGET"))
	mainBrick.setSymbolic(reference.MustNewName("refs/heads/unborn-sym"), reference.MustNewName("refs/heads/absent"))
	mainBrick.shared.extraRoots = []object.ID{extraTransferLogRoot}
	_ = mainLog.SetHistory(ctx, reference.MustNewName("refs/heads/main"), []reflog.Entry{{
		OldID:     reflogOld,
		NewID:     reflogNew,
		Committer: sampleIdent(100),
		Message:   "log",
	}}, true)

	// Wrap baseRefs with a validator hiding root refs from Each() so ReachabilityRoots proves RawView usage!
	filteredMainRefs := baseRefs.(reference.ValidatorBindable).WithValidator(refsOnlyScanFilter{})

	mainIdx := index.New(object.SHA1)
	_ = mainIdx.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: mainIdxBlob})
	_ = mainIdx.Set(index.Entry{Path: "sub", Mode: object.ModeGitlink, ID: gitlinkExcluded})
	mainWT := mustOpenWorktree(objs, filteredMainRefs, "", "/repo", mainIdx, nil)

	wt1Refs, wt1Brick, _ := newLinkedWorktreeRefStore(object.SHA1, filteredMainRefs)
	wt1Brick.setDirect(reference.MustNewName("HEAD"), wt1DetachedHead)
	wt1Idx := index.New(object.SHA1)
	_ = wt1Idx.Set(index.Entry{Path: "b.txt", Mode: object.ModeRegular, ID: wt1IdxBlob})
	wt1State := worktree.NewMemStateSource(worktree.OperationSummary{
		Kinds:             []worktree.OperationKind{"merge"},
		ReachabilityRoots: []object.ID{wt1OpStateRoot},
	})
	wt1 := mustOpenWorktree(objs, wt1Refs, "wt1", "/repo-wt1", wt1Idx, wt1State)

	repo, err := repository.New(objs, filteredMainRefs, repository.Options{
		Registry:         &memWorktreeRegistry{main: mainWT, linked: []*worktree.Worktree{wt1}},
		ImplicitHead:     reference.MustNewName("HEAD"),
		ExtraRootSources: []gc.RootSource{gc.StaticRoots(callerExtraRoot)},
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}

	got, err := repo.RootSource().Roots(ctx)
	if err != nil {
		t.Fatalf("RootSource().Roots: %v", err)
	}
	want := object.NormalizeIDSet([]object.ID{
		mainCommit,
		tagID,
		peeledID,
		pseudoRootRef,
		symLeafCommit,
		reflogOld,
		reflogNew,
		extraTransferLogRoot,
		mainIdxBlob,
		wt1DetachedHead,
		wt1IdxBlob,
		wt1OpStateRoot,
		callerExtraRoot,
	})
	if !slices.Equal(got, want) {
		t.Fatalf("ReachabilityRoots mismatch:\n got: %v\nwant: %v", got, want)
	}
	if slices.Contains(got, gitlinkExcluded) {
		t.Fatalf("ReachabilityRoots retained submodule gitlink %s", gitlinkExcluded)
	}

	// Wrong-format extra root fails with FormatMismatchError.
	badFmtRepo, err := repository.New(objs, filteredMainRefs, repository.Options{
		ExtraRootSources: []gc.RootSource{gc.StaticRoots(sampleID(object.SHA256, 0x99))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badFmtRepo.ReachabilityRoots(ctx); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("wrong-format extra root = %v, want ErrFormatMismatch", err)
	}

	// Broken reference aborts ReachabilityRoots with reference.ErrCorrupt rather than silently omitting roots.
	mainBrick.setBroken("refs/heads/corrupt", "bad oid")
	if _, err := repo.ReachabilityRoots(ctx); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("corrupt ref in ReachabilityRoots = %v, want reference.ErrCorrupt", err)
	}
	delete(mainBrick.shared.broken, "refs/heads/corrupt")

	// Storage error during reference scan aborts ReachabilityRoots.
	scanBoom := &reference.StorageFailureError{Path: "packed-refs", Op: "read", Err: errors.New("io")}
	mainBrick.shared.eachErr = scanBoom
	if _, err := repo.ReachabilityRoots(ctx); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("storage scan failure in ReachabilityRoots = %v, want reference.ErrStorageFailure", err)
	}
}
