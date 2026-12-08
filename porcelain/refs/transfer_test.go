package refs_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/merge"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestRenameAndCopyBranchIncludingUnbornHead(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-branch-rename-selection",
		"REQ-porcelain-branch-transfer",
		"REQ-porcelain-branch-rename-unborn",
		"REQ-porcelain-branch-rename-unborn-occupied",
		"REQ-porcelain-branch-transfer-guarantee",
		"REQ-porcelain-branch-transfer-outcomes",
		"REQ-porcelain-branch-history",
	)

	rig := newRefsRig(t)
	tgt := rig.target(t)

	// 1. Unborn copy is refused (`REQ-porcelain-branch-rename-selection`).
	if _, err := porcrefs.CopyBranch(rig.ctx, tgt, porcrefs.TransferBranchOptions{
		Destination: "copied-unborn",
	}); !errors.Is(err, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("CopyBranch(unborn) = %v, want ErrPreconditionFailed", err)
	}

	// 2. Unborn rename retargets HEAD symbolically and renames config section (`REQ-porcelain-branch-rename-unborn`).
	rig.cfg.branches["main"] = memBranchEntry{remote: "origin", merges: []string{"refs/heads/main"}}
	unbornRes, err := porcrefs.RenameBranch(rig.ctx, tgt, porcrefs.TransferBranchOptions{
		Destination: "trunk",
	})
	if err != nil || !unbornRes.Unborn || !unbornRes.HeadRetargeted || !unbornRes.ConfigSectionUpdated {
		t.Fatalf("RenameBranch(unborn) = (%+v, %v)", unbornRes, err)
	}
	headVal, err := rig.refs.Lookup(rig.ctx, reference.MustNewName("HEAD"))
	if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/trunk" {
		t.Fatalf("HEAD after unborn rename = (%+v, %v)", headVal, err)
	}

	// 3. Unborn rename onto occupied branch refused without Force, retargets HEAD without altering commit with Force (`REQ-porcelain-branch-rename-unborn-occupied`).
	cExisting := rig.putCommit(t, map[string]string{"f.txt": "existing\n"}, nil, "existing\n", 1700000100)
	rig.setRef(t, "refs/heads/occupied", cExisting.ID())
	if _, err := porcrefs.RenameBranch(rig.ctx, tgt, porcrefs.TransferBranchOptions{
		Destination: "occupied",
	}); !errors.Is(err, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("RenameBranch(unborn -> occupied without Force) = %v, want ErrPreconditionFailed", err)
	}
	occRes, err := porcrefs.RenameBranch(rig.ctx, tgt, porcrefs.TransferBranchOptions{
		Destination: "occupied",
		Force:       true,
	})
	if err != nil || !occRes.Unborn || occRes.CommitID != cExisting.ID() {
		t.Fatalf("RenameBranch(unborn -> occupied with Force) = (%+v, %v)", occRes, err)
	}

	// 4. Existing branch rename & copy transfer reflog history + config section (`REQ-porcelain-branch-transfer`).
	_, err = porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
		Name:         "src",
		StartPoint:   "occupied",
		CreateReflog: true,
	})
	if err != nil {
		t.Fatalf("CreateBranch(src): %v", err)
	}
	rig.cfg.branches["src"] = memBranchEntry{remote: "origin", merges: []string{"refs/heads/src"}}

	cpRes, err := porcrefs.CopyBranch(rig.ctx, tgt, porcrefs.TransferBranchOptions{
		Source:      "src",
		Destination: "copied",
	})
	if err != nil || !cpRes.Copy || !cpRes.ConfigSectionUpdated {
		t.Fatalf("CopyBranch = (%+v, %v)", cpRes, err)
	}
	cpLog, err := rig.refs.History(rig.ctx, reference.MustNewName("refs/heads/copied"))
	if err != nil || len(cpLog) < 2 || cpLog[0].Message != "Branch: copied refs/heads/src to refs/heads/copied" {
		t.Fatalf("copied reflog = (%+v, %v)", cpLog, err)
	}

	// Own checked-out branch (`occupied`) rename updates HEAD + reflog + config section.
	renRes, err := porcrefs.RenameBranch(rig.ctx, tgt, porcrefs.TransferBranchOptions{
		Source:      "occupied",
		Destination: "primary",
	})
	if err != nil || !renRes.HeadRetargeted {
		t.Fatalf("RenameBranch(own occupied -> primary) = (%+v, %v)", renRes, err)
	}
	headVal, _ = rig.refs.Lookup(rig.ctx, reference.MustNewName("HEAD"))
	if !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/primary" {
		t.Fatalf("HEAD after own rename = %+v", headVal)
	}

	// Typed SourceRef + DestinationRef and mutual exclusion.
	if _, err := porcrefs.CopyBranch(rig.ctx, tgt, porcrefs.TransferBranchOptions{
		Source:      "src",
		SourceRef:   reference.MustNewName("refs/heads/src"),
		Destination: "dup",
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("CopyBranch(Source + SourceRef) = %v, want ErrInvalidOptions", err)
	}
	typedCp, err := porcrefs.CopyBranch(rig.ctx, tgt, porcrefs.TransferBranchOptions{
		SourceRef:      reference.MustNewName("refs/heads/src"),
		DestinationRef: reference.MustNewName("refs/heads/typed-copied"),
	})
	if err != nil || typedCp.Source != "src" || typedCp.Destination != "typed-copied" {
		t.Fatalf("CopyBranch(SourceRef + DestinationRef) = (%+v, %v)", typedCp, err)
	}
	typedLog, err := rig.refs.History(rig.ctx, reference.MustNewName("refs/heads/typed-copied"))
	if err != nil || len(typedLog) == 0 || typedLog[0].Committer.When.Seconds != 1 {
		t.Fatalf("typed-copied clockless reflog = (%+v, %v)", typedLog, err)
	}

	// Static option validation runs BEFORE canceled ctx and BEFORE IdentityResolver.
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	spyCalls := 0
	spyResolver := merge.IdentityResolverFunc(func(_ context.Context, _ merge.IdentityRole) (merge.Actor, error) {
		spyCalls++
		return merge.Actor{Name: "Spy", Email: "spy@example.com"}, nil
	})
	if _, err := porcrefs.RenameBranch(canceledCtx, tgt, porcrefs.TransferBranchOptions{
		Destination:      "-bad",
		IdentityResolver: spyResolver,
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("RenameBranch(canceled, -bad) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.CopyBranch(canceledCtx, tgt, porcrefs.TransferBranchOptions{
		Destination:      "HEAD",
		IdentityResolver: spyResolver,
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("CopyBranch(canceled, HEAD) = %v, want ErrInvalidOptions", err)
	}
	if spyCalls != 0 {
		t.Fatalf("IdentityResolver called %d times on static invalid options, want 0", spyCalls)
	}
}
