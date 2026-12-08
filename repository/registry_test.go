package repository_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestCheckedOutBranchSymbolicChainsProtectedRefsAndCrossWorktreeCollision(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-batch-protect",
		"REQ-repository-batch-protect-moment",
		"REQ-repository-view",
		"REQ-repository-registry-authority",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")
	c2 := mustPersistCommit(ctx, objs, object.SHA1, "c2", c1)

	mainRefs, mainBrick, _ := newMemRefStoreWithLog(object.SHA1)
	wt1Refs, wt1Brick, _ := newLinkedWorktreeRefStore(object.SHA1, mainRefs)

	// Custom non-refs/heads/ namespace ("refs/custom/topic") via multi-hop symbolic chain:
	// main HEAD -> refs/aliases/active -> refs/custom/topic (proves zero "refs/heads/" hardcoding!).
	head := reference.MustNewName("HEAD")
	alias := reference.MustNewName("refs/aliases/active")
	topic := reference.MustNewName("refs/custom/topic")
	wt1Branch := reference.MustNewName("refs/heads/wt1-branch")
	rebaseProtected := reference.MustNewName("refs/heads/rebasing")

	mainBrick.setDirect(topic, c1.ID())
	mainBrick.setSymbolic(alias, topic)
	mainBrick.setSymbolic(head, alias)
	mainBrick.setDirect(wt1Branch, c1.ID())
	mainBrick.setDirect(rebaseProtected, c1.ID())

	// wt1 has HEAD detached at c1, plus an active rebase protecting refs/heads/rebasing.
	wt1Brick.setDirect(head, c1.ID())
	wt1State := worktree.NewMemStateSource(worktree.OperationSummary{
		Kinds:         []worktree.OperationKind{"rebase"},
		ProtectedRefs: []reference.Name{rebaseProtected},
	})

	reg := &memWorktreeRegistry{}
	repo, err := repository.New(objs, mainRefs, repository.Options{
		Registry:     reg,
		ImplicitHead: head,
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}
	wt1RepoRefs, err := repo.WrapWorktreeReferences(wt1Refs)
	if err != nil {
		t.Fatalf("WrapWorktreeReferences: %v", err)
	}
	mainWT := mustOpenWorktree(repo.Objects(), repo.References(), "", "/repo", nil, nil)
	wt1 := mustOpenWorktree(repo.Objects(), wt1RepoRefs, "wt1", "/repo-wt1", nil, wt1State)
	reg.main = mainWT
	reg.linked = []*worktree.Worktree{wt1}

	// 1. Mutating leaf topic without own-update fails with CheckedOutBranchError naming main worktree.
	var coErr *repository.CheckedOutBranchError
	_, err = repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: topic,
			New:  reference.SetDirect(c2.ID()),
		}},
	})
	if !errors.Is(err, repository.ErrCheckedOutBranch) || !errors.As(err, &coErr) || coErr.WorktreePath != "/repo" {
		t.Fatalf("expected CheckedOutBranchError for leaf topic, got %v (%+v)", err, coErr)
	}

	// 2. Mutating intermediate symref alias (NoDeref: true) without own-update fails!
	_, err = repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    alias,
			NoDeref: true,
			New:     reference.SetSymbolic(wt1Branch),
		}},
	})
	if !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("expected CheckedOutBranchError for intermediate symref alias, got %v", err)
	}

	// 3. Mutating main HEAD (NoDeref: true) without own-update fails; wt1's own-update token must NOT authorize mainWT!
	_, err = repo.References().Update(worktree.WithOwnUpdate(ctx, wt1), reference.Batch{
		Updates: []reference.Update{{
			Name:    head,
			NoDeref: true,
			New:     reference.SetDirect(c2.ID()),
		}},
	})
	if !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("wt1 own-update falsely authorized main HEAD mutation: %v", err)
	}

	// 4. Mutating wt1's detached HEAD without own-update fails naming wt1, while mainWT's HEAD is distinct!
	coErr = nil
	_, err = wt1RepoRefs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    head,
			NoDeref: true,
			New:     reference.SetDirect(c2.ID()),
		}},
	})
	if !errors.Is(err, repository.ErrCheckedOutBranch) || !errors.As(err, &coErr) || coErr.WorktreeID != "wt1" {
		t.Fatalf("expected CheckedOutBranchError naming wt1, got %v (%+v)", err, coErr)
	}

	// 5. WithOwnUpdate(ctx, wt1) allows wt1 to switch its own HEAD to an unheld-by-others branch (wt1Branch).
	if _, err := wt1RepoRefs.Update(worktree.WithOwnUpdate(ctx, wt1), reference.Batch{
		Updates: []reference.Update{{
			Name:    head,
			NoDeref: true,
			New:     reference.SetSymbolic(wt1Branch),
		}},
	}); err != nil {
		t.Fatalf("wt1 own HEAD switch to wt1Branch failed: %v", err)
	}

	// 6. Cross-worktree symbolic collision: EVEN WITH WithOwnUpdate(ctx, wt1), pointing wt1's HEAD
	// (directly or via alias) at topic (checked out in mainWT) MUST fail naming mainWT!
	for _, targetSym := range []reference.Name{topic, alias} {
		coErr = nil
		_, err = wt1RepoRefs.Update(worktree.WithOwnUpdate(ctx, wt1), reference.Batch{
			Updates: []reference.Update{{
				Name:    head,
				NoDeref: true,
				New:     reference.SetSymbolic(targetSym),
			}},
		})
		if !errors.Is(err, repository.ErrCheckedOutBranch) || !errors.As(err, &coErr) || coErr.WorktreePath != "/repo" {
			t.Fatalf("cross-worktree collision to %q with wt1 own-update = %v (%+v), want CheckedOutBranchError(/repo)", targetSym, err, coErr)
		}
	}

	// 7. Cross-worktree collision against OperationState.ProtectedRefs: mainWT cannot switch its HEAD
	// to rebaseProtected (protected by wt1's active rebase) even with WithOwnUpdate(ctx, mainWT)!
	coErr = nil
	_, err = repo.References().Update(worktree.WithOwnUpdate(ctx, mainWT), reference.Batch{
		Updates: []reference.Update{{
			Name:    head,
			NoDeref: true,
			New:     reference.SetSymbolic(rebaseProtected),
		}},
	})
	if !errors.Is(err, repository.ErrCheckedOutBranch) || !errors.As(err, &coErr) || coErr.WorktreeID != "wt1" {
		t.Fatalf("cross-worktree collision against rebaseProtected = %v (%+v), want CheckedOutBranchError(wt1)", err, coErr)
	}

	// 8. External delete of rebaseProtected fails without override, and WithAllowCheckedOut overrides.
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: rebaseProtected,
			New:  reference.Delete(),
		}},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("delete rebaseProtected without override = %v, want ErrCheckedOutBranch", err)
	}
	if _, err := repo.References().Update(reference.WithAllowCheckedOut(ctx), reference.Batch{
		Updates: []reference.Update{{
			Name: topic,
			New:  reference.SetDirect(c2.ID()),
		}},
	}); err != nil {
		t.Fatalf("WithAllowCheckedOut update failed: %v", err)
	}

	// 9. Verify-only (Unchanged) and identical-value updates do not falsely trigger CheckedOutBranch.
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: topic, Old: reference.ExpectID(c2.ID()), New: reference.Unchanged()},
		},
	}); err != nil {
		t.Fatalf("verify-only update on checked-out branch failed: %v", err)
	}
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: topic, Old: reference.ExpectID(c2.ID()), New: reference.SetDirect(c2.ID())},
		},
	}); err != nil {
		t.Fatalf("no-op update on checked-out branch failed: %v", err)
	}
}

func TestUnbornBranchAndRegistryErrorPropagation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")

	refs, brick, _ := newMemRefStoreWithLog(object.SHA1)
	head := reference.MustNewName("HEAD")
	unborn := reference.MustNewName("refs/heads/unborn")
	brick.setSymbolic(head, unborn)

	reg := &memWorktreeRegistry{}
	repo, err := repository.New(objs, refs, repository.Options{Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	wt := mustOpenWorktree(repo.Objects(), repo.References(), "", "/repo", nil, nil)
	reg.main = wt

	// Unborn branch named by HEAD is still checked out!
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: unborn, New: reference.SetDirect(c1.ID())}},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("creating unborn checked-out branch externally = %v, want ErrCheckedOutBranch", err)
	}
	if _, err := repo.References().Update(worktree.WithOwnUpdate(ctx, wt), reference.Batch{
		Updates: []reference.Update{{Name: unborn, New: reference.SetDirect(c1.ID())}},
	}); err != nil {
		t.Fatalf("own update creating unborn branch failed: %v", err)
	}

	// Registry errors propagate cleanly instead of silently bypassing protection.
	sentinelErr := errors.New("registry read failure")
	reg.mu.Lock()
	reg.linkedErr = sentinelErr
	reg.mu.Unlock()
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("refs/tags/v1"), New: reference.SetDirect(c1.ID())}},
	}); !errors.Is(err, sentinelErr) {
		t.Fatalf("expected registry error propagation, got %v", err)
	}
}

type statelessWorktreeRegistry struct {
	buildMain   func() (*worktree.Worktree, error)
	buildLinked func() ([]*worktree.Worktree, error)
}

func (r statelessWorktreeRegistry) MainWorktree(ctx context.Context) (*worktree.Worktree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.buildMain == nil {
		return nil, nil
	}
	return r.buildMain()
}

func (r statelessWorktreeRegistry) LinkedWorktrees(ctx context.Context) ([]*worktree.Worktree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.buildLinked == nil {
		return nil, nil
	}
	return r.buildLinked()
}

func TestSlotIdentityNamespacePartitionStatelessRegistryAbsentHeadAndLeafCollision(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")
	c2 := mustPersistCommit(ctx, objs, object.SHA1, "c2", c1)

	// Compose multi-tenant namespace.Wrap with partition.Store AND a stateless WorktreeRegistry
	// returning fresh *worktree.Worktree instances on every call!
	hostShared, _, _ := newMemRefStoreWithLog(object.SHA1)
	tenantShared := namespace.Wrap(hostShared, namespace.MustNewPrefix("tenants/acme"))

	privRaw1, _, _ := newMemRefStoreWithLog(object.SHA1)
	wt1Part := partition.New(tenantShared, partition.Options{
		Private:      privRaw1,
		PrivateNames: privateRefMatcher(),
	})

	head := reference.MustNewName("HEAD")
	mainBranch := reference.MustNewName("refs/heads/main")
	wt1Branch := reference.MustNewName("refs/heads/wt1")
	freeBranch := reference.MustNewName("refs/heads/free")

	// Seed shared branches via tenantShared; leave wt1's HEAD initially ABSENT!
	if _, err := tenantShared.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainBranch, New: reference.SetDirect(c1.ID())},
			{Name: wt1Branch, New: reference.SetDirect(c1.ID())},
			{Name: freeBranch, New: reference.SetDirect(c2.ID())},
			{Name: head, NoDeref: true, New: reference.SetSymbolic(mainBranch)},
		},
	}); err != nil {
		t.Fatalf("seed tenantShared: %v", err)
	}

	var repo *repository.Repository
	var wt1Guarded reference.Store
	statelessReg := statelessWorktreeRegistry{
		buildMain: func() (*worktree.Worktree, error) {
			return mustOpenWorktree(repo.Objects(), repo.References(), "", "/acme-main", nil, nil), nil
		},
		buildLinked: func() ([]*worktree.Worktree, error) {
			return []*worktree.Worktree{
				mustOpenWorktree(repo.Objects(), wt1Guarded, "wt1", "/acme-wt1", nil, nil),
			}, nil
		},
	}

	var err error
	repo, err = repository.New(objs, tenantShared, repository.Options{
		Registry:     statelessReg,
		ImplicitHead: head,
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}
	wt1Guarded, err = repo.WrapWorktreeReferences(wt1Part)
	if err != nil {
		t.Fatalf("WrapWorktreeReferences: %v", err)
	}

	// 1. Absent HEAD protection: wt1's HEAD does not exist yet, and external creation without WithOwnUpdate MUST fail!
	if _, err := wt1Guarded.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(wt1Branch)}},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("external creation of absent wt1 HEAD = %v, want ErrCheckedOutBranch", err)
	}

	// 2. Stateless WorktreeRegistry own-update: caller holds a separately opened *worktree.Worktree pointer
	//    distinct from the fresh pointers statelessReg constructs on each call!
	callerWT1 := mustOpenWorktree(repo.Objects(), wt1Guarded, "wt1", "/acme-wt1", nil, nil)
	callerMain := mustOpenWorktree(repo.Objects(), repo.References(), "", "/acme-main", nil, nil)

	// Pointing absent wt1 HEAD at mainBranch (checked out in main) MUST still fail cross-worktree collision!
	if _, err := wt1Guarded.Update(worktree.WithOwnUpdate(ctx, callerWT1), reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(mainBranch)}},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("creating absent wt1 HEAD onto mainBranch = %v, want ErrCheckedOutBranch", err)
	}

	// Creating wt1 HEAD -> wt1Branch under WithOwnUpdate(ctx, callerWT1) succeeds!
	if _, err := wt1Guarded.Update(worktree.WithOwnUpdate(ctx, callerWT1), reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(wt1Branch)}},
	}); err != nil {
		t.Fatalf("stateless own creation of wt1 HEAD failed: %v", err)
	}

	// External update of shared mainBranch or wt1Branch fails across namespace+partition slots,
	// while callerMain's own update of mainBranch succeeds!
	if _, err := wt1Guarded.Update(worktree.WithOwnUpdate(ctx, callerWT1), reference.Batch{
		Updates: []reference.Update{{Name: mainBranch, New: reference.SetDirect(c2.ID())}},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("wt1 own-update mutating mainBranch = %v, want ErrCheckedOutBranch", err)
	}
	if _, err := repo.References().Update(worktree.WithOwnUpdate(ctx, callerMain), reference.Batch{
		Updates: []reference.Update{{Name: mainBranch, New: reference.SetDirect(c2.ID())}},
	}); err != nil {
		t.Fatalf("stateless callerMain own update of mainBranch failed: %v", err)
	}

	// 3. Leaf-to-symbolic collision: converting wt1's checked-out terminal leaf (wt1Branch)
	//    into a symbolic ref pointing at mainBranch (checked out in main) MUST fail even under WithOwnUpdate(callerWT1)!
	if _, err := wt1Guarded.Update(worktree.WithOwnUpdate(ctx, callerWT1), reference.Batch{
		Updates: []reference.Update{{
			Name:    wt1Branch,
			NoDeref: true,
			New:     reference.SetSymbolic(mainBranch),
		}},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("converting checked-out leaf wt1Branch into symref -> mainBranch = %v, want ErrCheckedOutBranch", err)
	}

	// Converting wt1Branch into a symref -> freeBranch (not checked out elsewhere) under WithOwnUpdate(callerWT1) succeeds!
	if _, err := wt1Guarded.Update(worktree.WithOwnUpdate(ctx, callerWT1), reference.Batch{
		Updates: []reference.Update{{
			Name:    wt1Branch,
			NoDeref: true,
			New:     reference.SetSymbolic(freeBranch),
		}},
	}); err != nil {
		t.Fatalf("converting leaf wt1Branch into symref -> freeBranch failed: %v", err)
	}

	// 4. Worktree backed by a dynamically uncomparable value reference.Store (struct{ v any }{v: []int{1}})
	//    without StoreIdentityReporter never panics and never collides across unrelated uncomparable stores.
	dynWTStore := dynUncomparableWTRefStore{base: newMemRefBrick(object.SHA1), v: []int{1}}
	_, _ = dynWTStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: freeBranch, New: reference.SetDirect(c1.ID())},
			{Name: head, NoDeref: true, New: reference.SetSymbolic(freeBranch)},
		},
	})
	dynRepoBacking := dynUncomparableWTRefStore{base: newMemRefBrick(object.SHA1), v: []int{2}}
	_, _ = dynRepoBacking.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: freeBranch, New: reference.SetDirect(c1.ID())}},
	})
	dynReg := statelessWorktreeRegistry{
		buildMain: func() (*worktree.Worktree, error) {
			return mustOpenWorktree(objs, dynWTStore, "", "/dyn-main", nil, nil), nil
		},
		buildLinked: func() ([]*worktree.Worktree, error) { return nil, nil },
	}
	dynRepo, err := repository.New(objs, dynRepoBacking, repository.Options{
		Registry:     dynReg,
		ImplicitHead: head,
	})
	if err != nil {
		t.Fatalf("repository.New(dynReg): %v", err)
	}
	// Updating freeBranch on dynRepo (v: []int{2}) must NOT falsely collide with unrelated dynWTStore (v: []int{1})!
	if _, err := dynRepo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: freeBranch, New: reference.SetDirect(c2.ID())}},
	}); err != nil {
		t.Fatalf("Update on unrelated uncomparable repo store falsely collided with dynWTStore: %v", err)
	}

	// Spoofing WithOwnUpdate with an unrelated uncomparable store sharing ID="" and HeadRef="HEAD"
	// must NOT authorize mutating a worktree whose HEAD lives in a different uncomparable store!
	var dynProtectedRepo *repository.Repository
	dynProtectedBacking := dynUncomparableWTRefStore{base: newMemRefBrick(object.SHA1), v: []int{3}}
	_, _ = dynProtectedBacking.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: freeBranch, New: reference.SetDirect(c1.ID())},
			{Name: head, NoDeref: true, New: reference.SetSymbolic(freeBranch)},
		},
	})
	dynProtectedReg := statelessWorktreeRegistry{
		buildMain: func() (*worktree.Worktree, error) {
			return mustOpenWorktree(dynProtectedRepo.Objects(), dynProtectedRepo.References(), "", "/dyn-prot-main", nil, nil), nil
		},
		buildLinked: func() ([]*worktree.Worktree, error) { return nil, nil },
	}
	dynProtectedRepo, err = repository.New(objs, dynProtectedBacking, repository.Options{
		Registry:     dynProtectedReg,
		ImplicitHead: head,
	})
	if err != nil {
		t.Fatalf("repository.New(dynProtectedReg): %v", err)
	}
	spoofWT := mustOpenWorktree(objs, dynUncomparableWTRefStore{base: newMemRefBrick(object.SHA1), v: []int{99}}, "", "/spoof-main", nil, nil)
	if _, err := dynProtectedRepo.References().Update(worktree.WithOwnUpdate(ctx, spoofWT), reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(mainBranch)}},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("spoofed WithOwnUpdate on unrelated uncomparable store = %v, want ErrCheckedOutBranch", err)
	}
	realDynCaller := mustOpenWorktree(dynProtectedRepo.Objects(), dynProtectedRepo.References(), "", "/dyn-prot-main", nil, nil)
	if _, err := dynProtectedRepo.References().Update(worktree.WithOwnUpdate(ctx, realDynCaller), reference.Batch{
		Updates: []reference.Update{{Name: freeBranch, New: reference.SetDirect(c2.ID())}},
	}); err != nil {
		t.Fatalf("legitimate WithOwnUpdate on dynProtectedRepo.References() failed: %v", err)
	}

	// 5. Two worktrees sharing sharedRefs with two distinct uncomparable private stores via partition.New:
	//    WithOwnUpdate(ctx, uCaller1) updating uWT1's HEAD succeeds without blaming uWT2.
	uShared := newMemRefBrick(object.SHA1)
	_, _ = uShared.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainBranch, New: reference.SetDirect(c1.ID())},
			{Name: wt1Branch, New: reference.SetDirect(c1.ID())},
			{Name: freeBranch, New: reference.SetDirect(c2.ID())},
		},
	})
	uPart1 := partition.New(uShared, partition.Options{
		Private:      dynUncomparableWTRefStore{base: newMemRefBrick(object.SHA1), v: []int{10}},
		PrivateNames: privateRefMatcher(),
	})
	uPart2 := partition.New(uShared, partition.Options{
		Private:      dynUncomparableWTRefStore{base: newMemRefBrick(object.SHA1), v: []int{20}},
		PrivateNames: privateRefMatcher(),
	})
	_, _ = uPart1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(wt1Branch)}},
	})
	_, _ = uPart2.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(freeBranch)}},
	})
	var uRepo *repository.Repository
	var uWT1Guarded, uWT2Guarded reference.Store
	uReg := statelessWorktreeRegistry{
		buildMain: func() (*worktree.Worktree, error) { return nil, nil },
		buildLinked: func() ([]*worktree.Worktree, error) {
			return []*worktree.Worktree{
				mustOpenWorktree(uRepo.Objects(), uWT1Guarded, "uwt1", "/u-wt1", nil, nil),
				mustOpenWorktree(uRepo.Objects(), uWT2Guarded, "uwt2", "/u-wt2", nil, nil),
			}, nil
		},
	}
	uRepo, err = repository.New(objs, uShared, repository.Options{
		Registry: uReg,
	})
	if err != nil {
		t.Fatalf("repository.New(uReg): %v", err)
	}
	uWT1Guarded, err = uRepo.WrapWorktreeReferences(uPart1)
	if err != nil {
		t.Fatalf("WrapWorktreeReferences(uPart1): %v", err)
	}
	uWT2Guarded, err = uRepo.WrapWorktreeReferences(uPart2)
	if err != nil {
		t.Fatalf("WrapWorktreeReferences(uPart2): %v", err)
	}
	uCaller1 := mustOpenWorktree(uRepo.Objects(), uWT1Guarded, "uwt1", "/u-wt1", nil, nil)
	if _, err := uWT1Guarded.Update(worktree.WithOwnUpdate(ctx, uCaller1), reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(mainBranch)}},
	}); err != nil {
		t.Fatalf("WithOwnUpdate(uCaller1) updating uWT1 HEAD failed (blamed uWT2?): %v", err)
	}
}

func TestBrokenHeadAndCorruptChainLeafProtectionAndOverlay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")

	mainRefs, mainBrick, _ := newMemRefStoreWithLog(object.SHA1)
	wt1Refs, wt1Brick, _ := newLinkedWorktreeRefStore(object.SHA1, mainRefs)

	head := reference.MustNewName("HEAD")
	brokenCheckedOut := reference.MustNewName("refs/heads/broken-checked-out")
	brokenFree := reference.MustNewName("refs/heads/broken-free")
	unrelated := reference.MustNewName("refs/heads/unrelated")

	// 1. Main worktree has corrupt HEAD directly (`inspectWorktreeProtection`),
	// and wt1 has HEAD -> refs/heads/broken-checked-out where the leaf is corrupt (`inspectWorktreeProtection`).
	mainBrick.setBroken("HEAD", "corrupt main HEAD")
	mainBrick.setBroken(brokenCheckedOut.String(), "corrupt checked-out leaf")
	mainBrick.setBroken(brokenFree.String(), "corrupt free leaf")
	wt1Brick.setSymbolic(head, brokenCheckedOut)

	reg := &memWorktreeRegistry{}
	repo, err := repository.New(objs, mainRefs, repository.Options{
		Registry:     reg,
		ImplicitHead: head,
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}
	wt1RepoRefs, err := repo.WrapWorktreeReferences(wt1Refs)
	if err != nil {
		t.Fatalf("WrapWorktreeReferences: %v", err)
	}
	mainWT := mustOpenWorktree(repo.Objects(), repo.References(), "", "/repo", nil, nil)
	wt1 := mustOpenWorktree(repo.Objects(), wt1RepoRefs, "wt1", "/repo-wt1", nil, nil)
	reg.main = mainWT
	reg.linked = []*worktree.Worktree{wt1}

	// Updating an unrelated ref succeeds cleanly without failing on ErrCorrupt during snapshotCheckedOut.
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: unrelated, New: reference.SetDirect(c1.ID())}},
	}); err != nil {
		t.Fatalf("update unrelated ref with broken HEADs: %v", err)
	}

	// Deleting mainWT's corrupt HEAD without own-update is refused with ErrCheckedOutBranch!
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.Delete()}},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("delete corrupt main HEAD = %v, want ErrCheckedOutBranch", err)
	}

	// Deleting wt1's corrupt checked-out leaf without own-update is refused with ErrCheckedOutBranch!
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: brokenCheckedOut, NoDeref: true, New: reference.Delete()}},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("delete corrupt checked-out leaf = %v, want ErrCheckedOutBranch", err)
	}

	// 2. Exercise resolveHeadLeafWithOverlay (`checkBatchCheckedOut`):
	// (a) Repointing mainWT's HEAD (with own-update) onto an unmutated corrupt free branch (`brokenFree`)
	// hits rawWT.Lookup(brokenFree) -> ErrCorrupt in resolveHeadLeafWithOverlay, treats brokenFree as leaf, and succeeds!
	if _, err := repo.References().Update(worktree.WithOwnUpdate(ctx, mainWT), reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(brokenFree)}},
	}); err != nil {
		t.Fatalf("repoint main HEAD onto unmutated corrupt free branch: %v", err)
	}

	// (b) Repointing mainWT's HEAD (even with own-update!) onto wt1's corrupt checked-out leaf (`brokenCheckedOut`)
	// resolves leafKey == brokenCheckedOut in resolveHeadLeafWithOverlay and refuses cross-worktree collision with ErrCheckedOutBranch!
	var coErr *repository.CheckedOutBranchError
	_, err = repo.References().Update(worktree.WithOwnUpdate(ctx, mainWT), reference.Batch{
		Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(brokenCheckedOut)}},
	})
	if !errors.Is(err, repository.ErrCheckedOutBranch) || !errors.As(err, &coErr) || coErr.WorktreeID != "wt1" {
		t.Fatalf("repoint main HEAD onto wt1's corrupt checked-out leaf = %v (%+v), want ErrCheckedOutBranch naming wt1", err, coErr)
	}
}

type dynUncomparableWTRefStore struct {
	base reference.Store
	v    any
}

func (s dynUncomparableWTRefStore) Format() object.Format { return s.base.Format() }
func (s dynUncomparableWTRefStore) Lookup(ctx context.Context, n reference.Name) (reference.Value, error) {
	return s.base.Lookup(ctx, n)
}
func (s dynUncomparableWTRefStore) Each(ctx context.Context, p string, fn func(reference.Ref) error) error {
	return s.base.Each(ctx, p, fn)
}
func (s dynUncomparableWTRefStore) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	return s.base.Update(ctx, b)
}

func TestWithAllowCheckedOutRefsScopesExemptionPerReference(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")
	c2 := mustPersistCommit(ctx, objs, object.SHA1, "c2", c1)

	mainRefs, mainBrick, _ := newMemRefStoreWithLog(object.SHA1)
	wt1Refs, wt1Brick, _ := newLinkedWorktreeRefStore(object.SHA1, mainRefs)

	head := reference.MustNewName("HEAD")
	mainBranch := reference.MustNewName("refs/heads/main")
	wt1Branch := reference.MustNewName("refs/heads/wt1-branch")

	mainBrick.setDirect(mainBranch, c1.ID())
	mainBrick.setDirect(wt1Branch, c1.ID())
	mainBrick.setSymbolic(head, mainBranch)
	wt1Brick.setSymbolic(head, wt1Branch)

	reg := &memWorktreeRegistry{}
	repo, err := repository.New(objs, mainRefs, repository.Options{
		Registry:     reg,
		ImplicitHead: head,
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}
	wt1RepoRefs, err := repo.WrapWorktreeReferences(wt1Refs)
	if err != nil {
		t.Fatalf("WrapWorktreeReferences: %v", err)
	}
	reg.main = mustOpenWorktree(repo.Objects(), repo.References(), "", "/repo", nil, nil)
	reg.linked = []*worktree.Worktree{
		mustOpenWorktree(repo.Objects(), wt1RepoRefs, "wt1", "/repo-wt1", nil, nil),
	}

	scopedCtx := reference.WithAllowCheckedOutRefs(ctx, mainBranch)
	if !reference.AllowCheckedOutRef(scopedCtx, mainBranch) || reference.AllowCheckedOutRef(scopedCtx, wt1Branch) {
		t.Fatalf("unexpected AllowCheckedOutRef state on scopedCtx")
	}

	// Atomic batch updating approved mainBranch + unapproved wt1Branch MUST still refuse wt1Branch!
	var coErr *repository.CheckedOutBranchError
	_, err = repo.References().Update(scopedCtx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainBranch, NoDeref: true, New: reference.SetDirect(c2.ID())},
			{Name: wt1Branch, NoDeref: true, New: reference.SetDirect(c2.ID())},
		},
	})
	if !errors.Is(err, repository.ErrCheckedOutBranch) || !errors.As(err, &coErr) || coErr.Update.Name != wt1Branch {
		t.Fatalf("expected ErrCheckedOutBranch for wt1Branch, got %v (%+v)", err, coErr)
	}

	// Updating only the approved mainBranch succeeds!
	if _, err := repo.References().Update(scopedCtx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainBranch, NoDeref: true, New: reference.SetDirect(c2.ID())},
		},
	}); err != nil {
		t.Fatalf("update approved mainBranch failed: %v", err)
	}

	// Scoped WithAllowCheckedOutRefs(mainBranch) also permits reattaching wt1's HEAD
	// symbolically to mainBranch while still rejecting wt1's HEAD -> unapproved branch (`REQ-bisect-reset-sharing`).
	wt1OwnScoped := worktree.WithOwnUpdate(scopedCtx, reg.linked[0])
	if _, err := wt1RepoRefs.Update(wt1OwnScoped, reference.Batch{
		Updates: []reference.Update{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(mainBranch)},
		},
	}); err != nil {
		t.Fatalf("scoped symbolic HEAD reattachment to mainBranch failed: %v", err)
	}
	_, _ = wt1RepoRefs.Update(worktree.WithOwnUpdate(ctx, reg.linked[0]), reference.Batch{
		Updates: []reference.Update{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(wt1Branch)},
		},
	})

	// Intermediate symbolic alias (`refs/heads/alias -> refs/heads/main`):
	// Authorizing ONLY the intermediate alias MUST NOT bypass protection of the
	// resolved leaf (`mainBranch`), whereas authorizing `mainBranch` permits it —
	// including through `namespace.Wrap` where physical slot names carry a tenant prefix.
	aliasBranch := reference.MustNewName("refs/heads/alias")
	mainBrick.setSymbolic(aliasBranch, mainBranch)
	aliasOnlyCtx := reference.WithAllowCheckedOutRefs(ctx, aliasBranch)
	if err := repo.CheckBranchNotCheckedOut(aliasOnlyCtx, aliasBranch, false); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("CheckBranchNotCheckedOut with intermediate alias authorization = %v, want ErrCheckedOutBranch", err)
	}
	if _, err := wt1RepoRefs.Update(worktree.WithOwnUpdate(aliasOnlyCtx, reg.linked[0]), reference.Batch{
		Updates: []reference.Update{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(aliasBranch)},
		},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("HEAD -> alias with intermediate alias authorization = %v, want ErrCheckedOutBranch", err)
	}
	if err := repo.CheckBranchNotCheckedOut(scopedCtx, aliasBranch, false); err != nil {
		t.Fatalf("CheckBranchNotCheckedOut with leaf authorization = %v, want nil", err)
	}

	// Verify under namespace.Wrap + partition.New as well:
	hostShared, _, _ := newMemRefStoreWithLog(object.SHA1)
	nsShared := namespace.Wrap(hostShared, namespace.MustNewPrefix("tenants/acme"))
	privWT, _, _ := newMemRefStoreWithLog(object.SHA1)
	nsWTPart := partition.New(nsShared, partition.Options{
		Private:      privWT,
		PrivateNames: privateRefMatcher(),
	})
	if _, err := nsShared.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainBranch, New: reference.SetDirect(c1.ID())},
			{Name: wt1Branch, New: reference.SetDirect(c1.ID())},
			{Name: aliasBranch, NoDeref: true, New: reference.SetSymbolic(mainBranch)},
			{Name: head, NoDeref: true, New: reference.SetSymbolic(mainBranch)},
		},
	}); err != nil {
		t.Fatalf("seed nsShared: %v", err)
	}
	if _, err := nsWTPart.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(wt1Branch)},
		},
	}); err != nil {
		t.Fatalf("seed nsWTPart HEAD: %v", err)
	}
	nsReg := &memWorktreeRegistry{}
	nsRepo, err := repository.New(objs, nsShared, repository.Options{
		Registry:     nsReg,
		ImplicitHead: head,
	})
	if err != nil {
		t.Fatalf("nsRepo New: %v", err)
	}
	nsWTGuarded, err := nsRepo.WrapWorktreeReferences(nsWTPart)
	if err != nil {
		t.Fatalf("nsRepo WrapWorktreeReferences: %v", err)
	}
	nsReg.main = mustOpenWorktree(nsRepo.Objects(), nsRepo.References(), "", "/ns-main", nil, nil)
	nsLinkedWT := mustOpenWorktree(nsRepo.Objects(), nsWTGuarded, "wt1", "/ns-wt1", nil, nil)
	nsReg.linked = []*worktree.Worktree{nsLinkedWT}

	if err := nsRepo.CheckBranchNotCheckedOut(aliasOnlyCtx, aliasBranch, false); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("namespaced CheckBranchNotCheckedOut(aliasOnlyCtx, alias) = %v, want ErrCheckedOutBranch", err)
	}
	if err := nsRepo.CheckBranchNotCheckedOut(scopedCtx, aliasBranch, false); err != nil {
		t.Fatalf("namespaced CheckBranchNotCheckedOut(leafScopedCtx, alias) = %v, want nil", err)
	}
	if _, err := nsWTGuarded.Update(worktree.WithOwnUpdate(aliasOnlyCtx, nsLinkedWT), reference.Batch{
		Updates: []reference.Update{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(aliasBranch)},
		},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("namespaced HEAD -> alias with aliasOnlyCtx = %v, want ErrCheckedOutBranch", err)
	}
	if _, err := nsWTGuarded.Update(worktree.WithOwnUpdate(scopedCtx, nsLinkedWT), reference.Batch{
		Updates: []reference.Update{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(aliasBranch)},
		},
	}); err != nil {
		t.Fatalf("namespaced HEAD -> alias with leafScopedCtx = %v, want nil", err)
	}
}

func TestRepositoryCheckBranchNotCheckedOutAndManagerRequirement(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-worktree-ops",
		"REQ-repository-optional-parts",
		"REQ-worktree-add-checked-out",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")

	mainRefs, mainBrick, _ := newMemRefStoreWithLog(object.SHA1)
	head := reference.MustNewName("HEAD")
	mainBranch := reference.MustNewName("refs/heads/main")
	freeBranch := reference.MustNewName("refs/heads/free")
	protectedBranch := reference.MustNewName("refs/heads/rebasing")
	mainBrick.setDirect(mainBranch, c1.ID())
	mainBrick.setDirect(freeBranch, c1.ID())
	mainBrick.setDirect(protectedBranch, c1.ID())
	mainBrick.setSymbolic(head, mainBranch)

	// 1. Repository with nil registry: RequireWorktreeManager and all mutating/listing
	// registry operations fail with object.ErrCapabilityUnavailable.
	bareRepo, err := repository.New(objs, mainRefs, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bareRepo.RequireWorktreeManager("test"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("bare RequireWorktreeManager = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := bareRepo.ListWorktrees(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("bare ListWorktrees = %v, want ErrCapabilityUnavailable", err)
	}
	if _, _, err := bareRepo.AddWorktree(ctx, worktree.AddWorktreeOptions{Path: "/wt", Branch: freeBranch}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("bare AddWorktree = %v, want ErrCapabilityUnavailable", err)
	}
	if err := bareRepo.LockWorktree(ctx, worktree.TargetID("wt"), "r"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("bare LockWorktree = %v, want ErrCapabilityUnavailable", err)
	}
	if err := bareRepo.UnlockWorktree(ctx, worktree.TargetID("wt")); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("bare UnlockWorktree = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := bareRepo.MoveWorktree(ctx, worktree.TargetID("wt"), "/wt2"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("bare MoveWorktree = %v, want ErrCapabilityUnavailable", err)
	}
	if err := bareRepo.RemoveWorktree(ctx, worktree.TargetID("wt"), worktree.RemoveWorktreeOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("bare RemoveWorktree = %v, want ErrCapabilityUnavailable", err)
	}
	c1Comm, err := c1.Committer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bareRepo.PruneWorktrees(ctx, c1Comm.When.Time()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("bare PruneWorktrees = %v, want ErrCapabilityUnavailable", err)
	}

	// 2. Read-only WorktreeRegistry also refuses RequireWorktreeManager cleanly,
	// while CheckBranchNotCheckedOut works over read-only WorktreeRegistry!
	roReg := &memWorktreeRegistry{}
	roRepo, err := repository.New(objs, mainRefs, repository.Options{
		Registry:     roReg,
		ImplicitHead: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	wtState := worktree.NewMemStateSource(worktree.OperationSummary{
		Kinds:         []worktree.OperationKind{"rebase"},
		ProtectedRefs: []reference.Name{protectedBranch},
	})
	roReg.main = mustOpenWorktree(roRepo.Objects(), roRepo.References(), "", "/repo", nil, wtState)

	if _, err := roRepo.RequireWorktreeManager("test"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("read-only RequireWorktreeManager = %v, want ErrCapabilityUnavailable", err)
	}
	if err := roRepo.CheckBranchNotCheckedOut(ctx, freeBranch, false); err != nil {
		t.Fatalf("CheckBranchNotCheckedOut(freeBranch) = %v, want nil", err)
	}
	if err := roRepo.CheckBranchNotCheckedOut(ctx, mainBranch, false); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("CheckBranchNotCheckedOut(mainBranch) = %v, want ErrCheckedOutBranch", err)
	}
	if err := roRepo.CheckBranchNotCheckedOut(ctx, protectedBranch, false); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("CheckBranchNotCheckedOut(protectedBranch) = %v, want ErrCheckedOutBranch", err)
	}
	if err := roRepo.CheckBranchNotCheckedOut(ctx, mainBranch, true); err != nil {
		t.Fatalf("CheckBranchNotCheckedOut(mainBranch, allow=true) = %v, want nil", err)
	}
	if err := roRepo.CheckBranchNotCheckedOut(reference.WithAllowCheckedOut(ctx), mainBranch, false); err != nil {
		t.Fatalf("WithAllowCheckedOut CheckBranchNotCheckedOut = %v, want nil", err)
	}
	if err := roRepo.CheckBranchNotCheckedOut(reference.WithAllowCheckedOutRefs(ctx, mainBranch), mainBranch, false); err != nil {
		t.Fatalf("WithAllowCheckedOutRefs CheckBranchNotCheckedOut = %v, want nil", err)
	}
}
