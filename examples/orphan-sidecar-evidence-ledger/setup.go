package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

const parallelShardWorkers = 12

type appRepo struct {
	objs              *objmem.Store
	sharedRefs        *refmem.Store
	idx               *idxmem.Store
	wt                *worktree.Worktree
	ws                *worktree.TreeWorkspace
	mainBranch        reference.Name
	appCommitID       object.ID
	appBlobID         object.ID
	initialIndexCount int
}

// seedApplicationRepo creates an in-memory repository with an ordinary checked-out
// application branch on refs/heads/main so we can prove sidecar ledger writes
// never disturb HEAD, the index, or the working tree.
func seedApplicationRepo(ctx context.Context, format object.Format) (*appRepo, error) {
	objs, err := objmem.New(format, objmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	refOpts := refmem.DefaultOptions()
	refOpts.LockTimeout = 5 * time.Second
	sharedRefs, err := refmem.New(format, refOpts)
	if err != nil {
		return nil, err
	}
	privRefs, err := refmem.New(format, refOpts)
	if err != nil {
		return nil, err
	}
	idx, err := idxmem.New(format, idxmem.DefaultOptions())
	if err != nil {
		return nil, err
	}

	mainBranch := reference.MustNewName("refs/heads/main")
	sessOpts := worktree.DefaultTreeSessionOptions()
	sessOpts.Branch = mainBranch
	wt, ws, err := worktree.OpenTreeSession(ctx, objs, sharedRefs, privRefs, idx, sessOpts)
	if err != nil {
		return nil, err
	}

	appCode := "package app\n\nfunc Serve() {}\n"
	if err := ws.WriteFile(ctx, "app/server.go", strings.NewReader(appCode), worktree.WriteOptions{CreateParents: true}); err != nil {
		return nil, err
	}
	addOpts := worktree.DefaultAddOptions()
	addOpts.All = true
	if _, err := wt.Add(ctx, addOpts); err != nil {
		return nil, err
	}
	appActor := merge.ActorFromIdentity(object.Identity{
		Name:  "Developer",
		Email: "dev@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	})
	cOpts := worktree.DefaultCommitOptions()
	cOpts.Prepare.Author = appActor
	cOpts.Prepare.Committer = appActor
	cOpts.Prepare.Message = []byte("initial application source\n")
	appCommitRes, err := wt.Commit(ctx, cOpts)
	if err != nil {
		return nil, err
	}
	appBlob, err := object.NewBlob(ctx, format, object.NewStringContent(appCode))
	if err != nil {
		return nil, err
	}
	idxBefore, err := idx.ReadIndex(ctx)
	if err != nil {
		return nil, err
	}

	return &appRepo{
		objs:              objs,
		sharedRefs:        sharedRefs,
		idx:               idx,
		wt:                wt,
		ws:                ws,
		mainBranch:        mainBranch,
		appCommitID:       appCommitRes.ID(),
		appBlobID:         appBlob.ID(),
		initialIndexCount: len(idxBefore.Index.Entries()),
	}, nil
}

func runConcurrentShardWriters(
	ctx context.Context,
	objs object.Store,
	refs reference.Store,
	ledgerRef reference.Name,
) (int64, error) {
	format := objs.Format()
	var casRetries atomic.Int64
	startGate := make(chan struct{})
	workerErrs := make([]error, parallelShardWorkers)
	var wg sync.WaitGroup
	wg.Add(parallelShardWorkers)

	for w := range parallelShardWorkers {
		go func(workerIdx int) {
			defer wg.Done()
			shardName := fmt.Sprintf("worker-%02d", workerIdx)
			st, err := buildShardTree(ctx, format, packageEvidence{
				Package:    shardName,
				Passed:     10 + workerIdx,
				DurationMs: 50 + workerIdx,
				RunID:      "run-003",
			})
			if err != nil {
				workerErrs[workerIdx] = err
				return
			}
			workerIdent := object.Identity{
				Name:  shardName,
				Email: shardName + "@ci.example.com",
				When:  object.RecordedTime{Seconds: 1700000200 + int64(workerIdx)},
			}
			<-startGate
			_, workerErrs[workerIdx] = appendShardEvidence(
				ctx, objs, refs, ledgerRef, shardName, st, workerIdent, &casRetries,
			)
		}(w)
	}
	close(startGate)
	wg.Wait()
	if err := errors.Join(workerErrs...); err != nil {
		return 0, fmt.Errorf("parallel shard writers: %w", err)
	}
	return casRetries.Load(), nil
}

func verifyZeroWorktreePollution(ctx context.Context, app *appRepo) (bool, error) {
	mainAfter, err := app.sharedRefs.Lookup(ctx, app.mainBranch)
	if err != nil {
		return false, err
	}
	headAfter, err := app.wt.References().Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil {
		return false, err
	}
	idxAfter, err := app.idx.ReadIndex(ctx)
	if err != nil {
		return false, err
	}
	_, packagesLeakedErr := app.ws.Lstat(ctx, "packages")
	return mainAfter.TargetID() == app.appCommitID &&
		headAfter.IsSymbolic() && headAfter.Target() == app.mainBranch &&
		len(idxAfter.Index.Entries()) == app.initialIndexCount &&
		errors.Is(packagesLeakedErr, worktree.ErrNoEntry), nil
}
