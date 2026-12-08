package repository_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestConcurrentBatchesWorktreesGuardedHistoryAndRoots(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-concurrent",
		"REQ-repository-no-memory-safety",
		"REQ-repository-guarded-history-race",
		"REQ-repository-roots",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	initCommit := mustPersistCommit(ctx, objs, object.SHA1, "init")

	mainRefs, mainBrick, _ := newMemRefStoreWithLog(object.SHA1)
	wt1Refs, wt1Brick, _ := newLinkedWorktreeRefStore(object.SHA1, mainRefs)

	head := reference.MustNewName("HEAD")
	mainBranch := reference.MustNewName("refs/heads/main")
	wt1Branch := reference.MustNewName("refs/heads/wt1")
	logBranch := reference.MustNewName("refs/heads/log-race")

	mainBrick.setDirect(mainBranch, initCommit.ID())
	mainBrick.setSymbolic(head, mainBranch)
	mainBrick.setDirect(wt1Branch, initCommit.ID())
	wt1Brick.setSymbolic(head, wt1Branch)
	mainBrick.setDirect(logBranch, initCommit.ID())

	reg := &memWorktreeRegistry{}
	repo, err := repository.New(objs, mainRefs, repository.Options{
		Registry:       reg,
		TargetKindRule: branchCommitKindRule,
		ReferenceValidator: reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error {
			return nil
		}),
		HistoryPolicy: reflog.HistoryPolicyFunc(func(_ context.Context, _ reference.Name, _ bool) (bool, error) {
			return true, nil
		}),
		ImplicitHead: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	wt1Guarded, err := repo.WrapWorktreeReferences(wt1Refs)
	if err != nil {
		t.Fatal(err)
	}
	reg.main = mustOpenWorktree(repo.Objects(), repo.References(), "", "/repo", nil, nil)
	reg.linked = []*worktree.Worktree{mustOpenWorktree(repo.Objects(), wt1Guarded, "wt1", "/repo-wt1", nil, nil)}
	histStore := mustUnwrapReflogStore(t, repo.References())

	const workers = 8
	const iters = 12
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)

	// Group 1: Concurrent Persist + branch creation/updates across distinct worker branches + own updates on wt1.
	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			branchName := reference.MustNewName(fmt.Sprintf("refs/heads/worker-%d", workerID))
			for i := range iters {
				c := mustPersistCommit(ctx, repo.Objects(), object.SHA1, fmt.Sprintf("w%d-%d", workerID, i), initCommit)
				lCtx := repository.WithLogMetadata(ctx, sampleIdent(int64(1000+workerID*100+i)), "worker commit")
				if _, uErr := repo.References().Update(lCtx, reference.Batch{
					Updates: []reference.Update{{
						Name: branchName,
						New:  reference.SetDirect(c.ID()),
					}},
				}); uErr != nil {
					errCh <- fmt.Errorf("worker %d update: %w", workerID, uErr)
					return
				}
				// Verify external attempt on mainBranch is always blocked with ErrCheckedOutBranch!
				if _, extErr := wt1Guarded.Update(lCtx, reference.Batch{
					Updates: []reference.Update{{
						Name: mainBranch,
						New:  reference.SetDirect(c.ID()),
					}},
				}); !errors.Is(extErr, repository.ErrCheckedOutBranch) {
					errCh <- fmt.Errorf("worker %d expected ErrCheckedOutBranch, got %v", workerID, extErr)
					return
				}
			}
		}(w)
	}

	// Group 2: Concurrent AppendHistory racing with guarded predicate DeleteHistory on logBranch.
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range iters * 2 {
			if aErr := histStore.AppendHistory(ctx, reflog.AppendRequest{
				Name:      logBranch,
				OldID:     initCommit.ID(),
				NewID:     initCommit.ID(),
				Committer: sampleIdent(int64(100 + i)),
				Message:   fmt.Sprintf("append-%d", i),
			}); aErr != nil {
				errCh <- fmt.Errorf("AppendHistory: %w", aErr)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := range iters {
			cutoff := int64(100 + i*2)
			_, dErr := histStore.DeleteHistory(ctx, reflog.DeleteRequest{
				Name: logBranch,
				Predicate: func(_ int, e reflog.Entry) bool {
					return e.Committer.When.Seconds < cutoff
				},
			})
			if dErr != nil && !errors.Is(dErr, reflog.ErrHistorySelectionChanged) {
				errCh <- fmt.Errorf("DeleteHistory: %w", dErr)
				return
			}
		}
	}()

	// Group 3: Concurrent ReachabilityRoots reads during active writes.
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			for range iters {
				roots, rErr := repo.ReachabilityRoots(ctx)
				if rErr != nil {
					errCh <- fmt.Errorf("ReachabilityRoots: %w", rErr)
					return
				}
				if len(roots) == 0 {
					errCh <- errors.New("ReachabilityRoots returned empty set despite live mainBranch")
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}
}
