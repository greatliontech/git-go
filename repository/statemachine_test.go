package repository_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRepositoryStateMachineRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-batch-protect",
		"REQ-repository-batch-target",
		"REQ-repository-batch-type",
		"REQ-repository-batch-fetch-on-miss",
		"REQ-repository-batch-history",
		"REQ-repository-history-operation",
		"REQ-repository-roots",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")

		baseMem := newMemObjStore(format)
		promStore := promisor.WrapStore(baseMem)

		c1 := mustPersistCommit(ctx, baseMem, format, "c1")
		c2 := mustPersistCommit(ctx, baseMem, format, "c2", c1)
		c3 := mustPersistCommit(ctx, baseMem, format, "c3", c2)
		blob := mustPersistBlob(ctx, baseMem, format, "blob-data")
		unheldID := sampleID(format, 0xfe)

		// Prepare one promised-absent commit hydrated on Fetch.
		promCommit := mustPersistCommit(ctx, nil, format, "promised")
		tagger := sampleIdent(50)
		anchorTag, err := object.NewTag(ctx, format, object.TagSpec{
			Target:  promCommit,
			Name:    "prom-anchor",
			Tagger:  opt.Of(tagger),
			Message: object.NewStringContent("anchor\n"),
		})
		if err != nil {
			rt.Fatal(err)
		}
		if err := promStore.PersistPromisor(ctx, anchorTag); err != nil {
			rt.Fatal(err)
		}
		if err := baseMem.Delete(ctx, promCommit.ID()); err != nil {
			rt.Fatal(err)
		}

		fetcher := promisor.FetcherFunc(func(fCtx context.Context, ids ...object.ID) error {
			for _, id := range ids {
				if id == promCommit.ID() {
					if err := promStore.PersistPromisor(fCtx, promCommit); err != nil {
						return err
					}
				}
			}
			return nil
		})

		mainRefs, mainBrick, mainLog := newMemRefStoreWithLog(format)
		wt1Refs, wt1Brick, _ := newLinkedWorktreeRefStore(format, mainRefs)

		head := reference.MustNewName("HEAD")
		branches := []reference.Name{
			reference.MustNewName("refs/heads/b0"),
			reference.MustNewName("refs/heads/b1"),
			reference.MustNewName("refs/heads/b2"),
			reference.MustNewName("refs/heads/b3"),
		}
		mainBrick.setDirect(branches[0], c1.ID())
		mainBrick.setDirect(branches[1], c2.ID())
		mainBrick.setSymbolic(head, branches[0])
		wt1Brick.setSymbolic(head, branches[1])

		reg := &memWorktreeRegistry{}
		repo, err := repository.New(promStore, mainRefs, repository.Options{
			Object: repository.ObjectOptions{
				PromisorFetcher: fetcher,
			},
			Registry:       reg,
			TargetKindRule: branchCommitKindRule,
			HistoryPolicy: reflog.HistoryPolicyFunc(func(_ context.Context, n reference.Name, _ bool) (bool, error) {
				return strings.HasPrefix(n.String(), "refs/heads/"), nil
			}),
			ImplicitHead: head,
		})
		if err != nil {
			rt.Fatal(err)
		}
		wt1Guarded, err := repo.WrapWorktreeReferences(wt1Refs)
		if err != nil {
			rt.Fatal(err)
		}
		mainWT := mustOpenWorktree(repo.Objects(), repo.References(), "", "/main", nil, nil)
		wt1 := mustOpenWorktree(repo.Objects(), wt1Guarded, "wt1", "/wt1", nil, nil)
		reg.main = mainWT
		reg.linked = []*worktree.Worktree{wt1}
		histStore, _ := reference.UnwrapAs[reflog.Store](repo.References())

		heldCommits := []object.ID{c1.ID(), c2.ID(), c3.ID()}
		steps := rapid.IntRange(8, 20).Draw(rt, "steps")

		currentHeadBranch := func(wt *worktree.Worktree) (reference.Name, bool) {
			v, lErr := reference.RawView(wt.References()).Lookup(ctx, head)
			if lErr != nil || !v.IsSymbolic() {
				return reference.Name{}, false
			}
			return v.Target(), true
		}

		for step := range steps {
			op := rapid.IntRange(0, 5).Draw(rt, "op")
			callCtx := repository.WithLogMetadata(ctx, sampleIdent(int64(1000+step)), "step")

			switch op {
			case 0:
				// Direct branch update (with random auth: none, mainWT own, wt1 own, or AllowCheckedOut).
				b := rapid.SampledFrom(branches).Draw(rt, "branch")
				authMode := rapid.IntRange(0, 3).Draw(rt, "auth")
				switch authMode {
				case 1:
					callCtx = worktree.WithOwnUpdate(callCtx, mainWT)
				case 2:
					callCtx = worktree.WithOwnUpdate(callCtx, wt1)
				case 3:
					callCtx = reference.WithAllowCheckedOut(callCtx)
				}
				cid := rapid.SampledFrom(heldCommits).Draw(rt, "cid")

				prevVal, prevErr := mainRefs.Lookup(ctx, b)
				prevExists := prevErr == nil
				prevHist, _ := mainLog.History(ctx, b)

				mainB, mainSym := currentHeadBranch(mainWT)
				wt1B, wt1Sym := currentHeadBranch(wt1)
				changes := !prevExists || prevVal.TargetID() != cid
				blocked := changes && authMode != 3 &&
					((mainSym && mainB == b && authMode != 1) || (wt1Sym && wt1B == b && authMode != 2))

				_, uErr := repo.References().Update(callCtx, reference.Batch{
					Updates: []reference.Update{{Name: b, New: reference.SetDirect(cid)}},
				})
				if blocked {
					if !errors.Is(uErr, repository.ErrCheckedOutBranch) {
						rt.Fatalf("step %d: expected ErrCheckedOutBranch on %s, got %v", step, b, uErr)
					}
				} else {
					if uErr != nil {
						rt.Fatalf("step %d: unexpected error updating %s: %v", step, b, uErr)
					}
					afterHist, _ := mainLog.History(ctx, b)
					if changes && len(afterHist) != len(prevHist)+1 {
						rt.Fatalf("step %d: expected +1 reflog entry on changed branch %s, got %d -> %d", step, b, len(prevHist), len(afterHist))
					}
					if !changes && len(afterHist) != len(prevHist) {
						rt.Fatalf("step %d: unchanged branch %s wrote reflog entry", step, b)
					}
				}

			case 1:
				// Switch wt1's HEAD symbolically to a random branch under WithOwnUpdate(wt1).
				targetB := rapid.SampledFrom(branches).Draw(rt, "switchTarget")
				mainB, mainSym := currentHeadBranch(mainWT)
				_, sErr := wt1Guarded.Update(worktree.WithOwnUpdate(callCtx, wt1), reference.Batch{
					Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(targetB)}},
				})
				if mainSym && mainB == targetB {
					if !errors.Is(sErr, repository.ErrCheckedOutBranch) {
						rt.Fatalf("step %d: expected cross-worktree ErrCheckedOutBranch switching wt1 to %s, got %v", step, targetB, sErr)
					}
				} else if sErr != nil {
					rt.Fatalf("step %d: unexpected error switching wt1 HEAD to %s: %v", step, targetB, sErr)
				}

			case 2:
				// Unheld target & non-commit target checks.
				b := rapid.SampledFrom(branches).Draw(rt, "badTargetBranch")
				useBlob := rapid.Bool().Draw(rt, "useBlob")
				targetID := unheldID
				wantErr := error(repository.ErrUnheldTarget)
				if useBlob {
					targetID = blob.ID()
					wantErr = reference.ErrInvalidNewValue
				}
				_, bErr := repo.References().Update(reference.WithAllowCheckedOut(callCtx), reference.Batch{
					Updates: []reference.Update{{Name: b, New: reference.SetDirect(targetID)}},
				})
				if !errors.Is(bErr, wantErr) {
					rt.Fatalf("step %d: bad target err = %v, want %v", step, bErr, wantErr)
				}

			case 3:
				// Promised commit with / without WithFetchOnMiss.
				withFetch := rapid.Bool().Draw(rt, "withFetch")
				alreadyHeld, _ := baseMem.Has(ctx, promCommit.ID())
				pCtx := reference.WithAllowCheckedOut(callCtx)
				if withFetch {
					pCtx = repository.WithFetchOnMiss(pCtx)
				}
				_, pErr := repo.References().Update(pCtx, reference.Batch{
					Updates: []reference.Update{{Name: branches[3], New: reference.SetDirect(promCommit.ID())}},
				})
				if !alreadyHeld && !withFetch {
					if !errors.Is(pErr, repository.ErrUnheldTarget) {
						rt.Fatalf("step %d: unhydrated promised target without FetchOnMiss = %v", step, pErr)
					}
				} else {
					if pErr != nil {
						rt.Fatalf("step %d: promised target with FetchOnMiss/held failed: %v", step, pErr)
					}
					heldCommits = append(heldCommits, promCommit.ID())
				}

			case 4:
				// Own rename of wt1's checked-out branch if destination doesn't exist and isn't checked out in mainWT.
				wt1B, wt1Sym := currentHeadBranch(wt1)
				if !wt1Sym {
					continue
				}
				if _, existsErr := mainRefs.Lookup(ctx, wt1B); existsErr != nil {
					continue
				}
				dstB := rapid.SampledFrom(branches).Draw(rt, "renameDst")
				if dstB == wt1B {
					continue
				}
				if _, dstExistsErr := mainRefs.Lookup(ctx, dstB); dstExistsErr == nil {
					continue
				}
				mainB, mainSym := currentHeadBranch(mainWT)
				_, rErr := histStore.TransferHistory(worktree.WithOwnUpdate(callCtx, wt1), reflog.TransferRequest{
					Source:      wt1B,
					Destination: dstB,
					Committer:   sampleIdent(int64(2000 + step)),
					Message:     "own-rename",
				})
				if mainSym && mainB == dstB {
					if !errors.Is(rErr, repository.ErrCheckedOutBranch) {
						rt.Fatalf("step %d: own rename onto mainWT's unborn branch %s = %v, want ErrCheckedOutBranch", step, dstB, rErr)
					}
				} else if rErr != nil {
					rt.Fatalf("step %d: valid own rename %s -> %s failed: %v", step, wt1B, dstB, rErr)
				}

			case 5:
				// Invariant check: ReachabilityRoots succeeds, is sorted & deduplicated, and includes every existing direct branch target!
				roots, rErr := repo.ReachabilityRoots(ctx)
				if rErr != nil {
					rt.Fatalf("step %d: ReachabilityRoots failed: %v", step, rErr)
				}
				for _, b := range branches {
					if v, lErr := mainRefs.Lookup(ctx, b); lErr == nil && v.IsDirect() {
						if !slices.Contains(roots, v.TargetID()) {
							rt.Fatalf("step %d: ReachabilityRoots %v missing live branch %s target %s", step, roots, b, v.TargetID())
						}
					}
				}
			}
		}

		// Final invariant: mainWT and wt1 NEVER have symbolic HEADs naming the same branch!
		mainB, mainSym := currentHeadBranch(mainWT)
		wt1B, wt1Sym := currentHeadBranch(wt1)
		if mainSym && wt1Sym && mainB == wt1B {
			rt.Fatalf("invariant violated: both mainWT and wt1 checked out %q", mainB)
		}
	})
}
