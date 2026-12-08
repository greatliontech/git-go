package git_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/config"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/clone"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestCloneAndCloneIntoFacade(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-root-facade",
		"REQ-porcelain-clone-compose",
		"REQ-porcelain-clone-populate",
	)

	ctx := context.Background()
	root := t.TempDir()
	srcDir := filepath.Join(root, "origin.git")
	wantTip := seedBareRootRepo(t, srcDir)
	httpSrv := startSmartHTTPRepoServer(t, srcDir)

	// 1. Directory `git.Clone` using unmodified `DefaultCloneOptions()` over both local path and smart-HTTP!
	dstDir := filepath.Join(root, "cloned")
	cRes, err := git.Clone(ctx, srcDir, dstDir, git.DefaultCloneOptions())
	if err != nil {
		t.Fatalf("git.Clone(local): %v", err)
	}
	defer func() { _ = gitdir.Close(cRes.Repository) }()

	gotBytes, err := os.ReadFile(filepath.Join(dstDir, "HELLO.txt"))
	if err != nil || string(gotBytes) != "root clone test\n" {
		t.Fatalf("checked out HELLO.txt = (%q, %v)", gotBytes, err)
	}

	httpDstDir := filepath.Join(root, "cloned-http")
	httpRes, err := git.Clone(ctx, httpSrv.URL, httpDstDir, git.DefaultCloneOptions())
	if err != nil {
		t.Fatalf("git.Clone(http): %v", err)
	}
	defer func() { _ = gitdir.Close(httpRes.Repository) }()

	// 2. Store-agnostic `git.CloneInto` into pure in-memory stores using unmodified `DefaultCloneIntoOptions()` over `file://`!
	memObjs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	memRefs, storeErr2 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	memRepo, err := repository.New(memObjs, memRefs, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}
	memWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, memObjs)
	if err != nil {
		t.Fatal(err)
	}
	memIdx, storeErr3 := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr3 != nil {
		t.Fatalf("idxmem.New: %v", storeErr3)
	}
	memWT, err := worktree.Open(memObjs, memRefs, memWS, memIdx)
	if err != nil {
		t.Fatal(err)
	}
	target, err := clone.ForWorktree(memRepo, memWT)
	if err != nil {
		t.Fatal(err)
	}

	intoRes, err := git.CloneInto(ctx, clone.FromURL("file://"+srcDir), target, git.DefaultCloneIntoOptions())
	if err != nil {
		t.Fatalf("git.CloneInto: %v", err)
	}
	if intoRes.Populate.ProposedConfig.BranchShortName != "main" {
		t.Fatalf("ProposedConfig.BranchShortName = %q, want main", intoRes.Populate.ProposedConfig.BranchShortName)
	}
	resolved, err := reference.Resolve(ctx, memRefs, reference.MustNewName("HEAD"))
	if err != nil || resolved.ID != wantTip {
		t.Fatalf("memRefs HEAD = (%+v, %v), want %s", resolved, err, wantTip)
	}
	rc, err := memWS.Open(ctx, "HELLO.txt")
	if err != nil {
		t.Fatalf("memWS.Open(HELLO.txt): %v", err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(body) != "root clone test\n" {
		t.Fatalf("in-memory checked out HELLO.txt = %q", body)
	}

	// 2b. `git.CloneInto` from `clone.FromDir`, `clone.FromStores`, and `clone.FromRepository` with typed `BranchRef` and `RevisionID`!
	dirObjs, storeErr4 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("objmem.New: %v", storeErr4)
	}
	dirRefs, storeErr5 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr5 != nil {
		t.Fatalf("refmem.New: %v", storeErr5)
	}
	dirRepo, err := repository.New(dirObjs, dirRefs, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}
	dirTarget, _ := clone.ForRepository(dirRepo)
	dirIntoOpts := git.DefaultCloneIntoOptions()
	dirIntoOpts.Bare = true
	dirIntoOpts.BranchRef = reference.MustNewName("refs/heads/main")
	if _, err := git.CloneInto(ctx, clone.FromDir(srcDir), dirTarget, dirIntoOpts); err != nil {
		t.Fatalf("git.CloneInto(FromDir + BranchRef): %v", err)
	}

	revObjs, storeErr6 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr6 != nil {
		t.Fatalf("objmem.New: %v", storeErr6)
	}
	revRefs, storeErr7 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr7 != nil {
		t.Fatalf("refmem.New: %v", storeErr7)
	}
	revRepo, err := repository.New(revObjs, revRefs, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}
	revTarget, _ := clone.ForRepository(revRepo)
	revIntoOpts := git.DefaultCloneIntoOptions()
	revIntoOpts.NoCheckout = true
	revIntoOpts.RevisionID = wantTip
	revIntoRes, err := git.CloneInto(ctx, clone.FromStores(memObjs, memRefs), revTarget, revIntoOpts)
	if err != nil {
		t.Fatalf("git.CloneInto(FromStores + RevisionID): %v", err)
	}
	if !revIntoRes.Populate.HeadDetached || revIntoRes.Populate.HeadRef.TargetID() != wantTip {
		t.Fatalf("git.CloneInto(RevisionID) head = %+v, want detached %s", revIntoRes.Populate.HeadRef, wantTip)
	}

	// 3. `CloneInto` with `RecurseSubmodules: true` fails fast with `clone.ErrInvalidOptions` when `SubmoduleResolver` is omitted.
	recOpts := git.DefaultCloneIntoOptions()
	recOpts.RecurseSubmodules = true
	if _, err := git.CloneInto(ctx, clone.FromURL("file://"+srcDir), target, recOpts); !errors.Is(err, clone.ErrInvalidOptions) {
		t.Fatalf("git.CloneInto(RecurseSubmodules without SubmoduleResolver) = %v, want ErrInvalidOptions", err)
	}

	// 4. Replacing `CloneOptions.Config` on `DefaultCloneOptions()` preserves custom `BaseSources` across staged atomic clone,
	//    and `InitialConfig []config.Entry` + `RefBackend gitdir.RefBackendReftable` work end-to-end.
	baseCfgSrc, err := config.Parse([]byte("[remote \"upstream\"]\n"), config.Origin{Scope: config.ScopeGlobal})
	if err != nil {
		t.Fatal(err)
	}
	baseSrcWithDefault, err := config.Parse([]byte("[clone]\n\tdefaultRemoteName = upstream\n"), config.Origin{Scope: config.ScopeGlobal})
	if err != nil {
		t.Fatal(err)
	}
	customOpts := git.DefaultCloneOptions()
	customOpts.RefBackend = gitdir.RefBackendReftable
	customOpts.InitialConfig = []config.Entry{
		{Key: config.MustParseKey("custom.facade"), Value: "ok"},
	}
	customOpts.Config = cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		BaseSources: []config.Source{baseCfgSrc, baseSrcWithDefault},
	})
	customDstDir := filepath.Join(root, "cloned-custom-cfg")
	customRes, err := git.Clone(ctx, srcDir, customDstDir, customOpts)
	if err != nil {
		t.Fatalf("git.Clone(custom Config): %v", err)
	}
	defer func() { _ = gitdir.Close(customRes.Repository) }()
	if _, err := customRes.Repository.References().Lookup(ctx, reference.MustNewName("refs/remotes/upstream/main")); err != nil {
		t.Fatalf("expected custom BaseSources defaultRemoteName=upstream to survive staged clone, Lookup failed: %v", err)
	}

	// 5. *credential.SourceFailedError and *transport.ProgramRefusedError unwrap intact across git.Clone and git.CloneInto,
	//    mid-flight failure / ctx cancellation rolls back destination directory under ProfileAtomic, and ProfileExactGit retains an openable Repository!
	credCause := &credential.SourceFailedError{Source: "root-cred", Phase: credential.PhaseGet, Reason: "expired"}
	credDial := git.DefaultCloneOptions().Dial
	credDial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name: "https",
		Carrier: transport.CarrierFunc(func(context.Context, transport.ServiceRequest) (transport.Conversation, error) {
			return nil, credCause
		}),
	})
	credCloneOpts := git.DefaultCloneOptions()
	credCloneOpts.Dial = credDial
	failedAtomicDir := filepath.Join(root, "failed-atomic-cred")
	_, err = git.Clone(ctx, "https://git.example/private.git", failedAtomicDir, credCloneOpts)
	var gotCred *credential.SourceFailedError
	if !errors.Is(err, credential.ErrSourceFailed) || !errors.As(err, &gotCred) || gotCred.Source != "root-cred" {
		t.Fatalf("git.Clone(SourceFailedError) = %v, want *credential.SourceFailedError unwrap", err)
	}
	if _, stErr := os.Lstat(failedAtomicDir); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("failed ProfileAtomic git.Clone left directory %s on disk: %v", failedAtomicDir, stErr)
	}

	progCause := &transport.ProgramRefusedError{Program: "git-remote-custom", Reason: "helper blocked"}
	progIntoOpts := git.DefaultCloneIntoOptions()
	progIntoOpts.Bare = true
	progIntoOpts.Dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name: "https",
		Carrier: transport.CarrierFunc(func(context.Context, transport.ServiceRequest) (transport.Conversation, error) {
			return nil, progCause
		}),
	})
	_, err = git.CloneInto(ctx, clone.FromURL("https://git.example/blocked.git"), revTarget, progIntoOpts)
	var gotProg *transport.ProgramRefusedError
	if !errors.Is(err, transport.ErrProgramRefused) || !errors.As(err, &gotProg) || gotProg.Program != "git-remote-custom" {
		t.Fatalf("git.CloneInto(ProgramRefusedError) = %v, want *transport.ProgramRefusedError unwrap", err)
	}

	// Mid-flight ctx cancellation during HTTP fetch rolls back destination cleanly under ProfileAtomic.
	midCtx, cancelMid := context.WithCancel(ctx)
	cancelDial := git.DefaultCloneOptions().Dial
	cancelDial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name: "https",
		Carrier: transport.CarrierFunc(func(cCtx context.Context, _ transport.ServiceRequest) (transport.Conversation, error) {
			cancelMid()
			return nil, cCtx.Err()
		}),
	})
	cancelCloneOpts := git.DefaultCloneOptions()
	cancelCloneOpts.Dial = cancelDial
	canceledDest := filepath.Join(root, "canceled-clone")
	_, err = git.Clone(midCtx, "https://git.example/cancel.git", canceledDest, cancelCloneOpts)
	cancelMid()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("git.Clone(mid-flight cancel) = %v, want context.Canceled", err)
	}
	if _, stErr := os.Lstat(canceledDest); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("canceled git.Clone left %s on disk: %v", canceledDest, stErr)
	}

	// ProfileExactGit checkout failure retains openable Repository that closes and deletes cleanly via os.RemoveAll!
	exactFailDest := filepath.Join(root, "exact-checkout-fail")
	exactOpts := git.DefaultCloneOptions()
	exactOpts.Profile = clone.ProfileExactGit
	filterErr := errors.New("simulated smudge filter checkout failure")
	exactOpts.Filter = worktree.FilterFunc(func(context.Context, worktree.FilterRequest, io.Reader) (io.ReadCloser, error) {
		return nil, filterErr
	})
	_, err = git.Clone(ctx, httpSrv.URL, exactFailDest, exactOpts)
	var compatErr *clone.CompatibleCheckoutError
	if !errors.As(err, &compatErr) || !errors.Is(err, filterErr) || compatErr.Repository == nil {
		t.Fatalf("git.Clone(ProfileExactGit checkout failure) = %v, want *CompatibleCheckoutError", err)
	}
	if err := gitdir.Close(compatErr.Repository); err != nil {
		t.Fatalf("gitdir.Close(CompatibleCheckoutError.Repository): %v", err)
	}
	if err := os.RemoveAll(exactFailDest); err != nil {
		t.Fatalf("os.RemoveAll(exactFailDest): %v", err)
	}
}
