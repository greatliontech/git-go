package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
)

const unstagedWIP = "package app\n\nconst Version = 99 // local WIP edit\n"

type stackedFixture struct {
	repo         *repository.Repository
	dirtyWT      *worktree.Worktree
	mainBranch   reference.Name
	stackAuth    reference.Name
	stackUI      reference.Name
	hotfixBranch reference.Name
	mainTipID    object.ID
	s1Commit     object.Commit
	s1FixCommit  object.Commit
	s2Commit     object.Commit
	hotfixCommit object.Commit
	fixedClock   object.Clock
}

func makeActor(sec int64) *merge.Actor {
	return merge.ActorFromIdentity(object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: sec},
	})
}

func commitInSession(
	ctx context.Context,
	repo *repository.Repository,
	wt *worktree.Worktree,
	ws *worktree.TreeWorkspace,
	sec int64,
	msg string,
	edits map[string]string,
) (object.Commit, error) {
	for path, content := range edits {
		if err := ws.WriteFile(ctx, path, strings.NewReader(content), worktree.WriteOptions{CreateParents: true}); err != nil {
			return nil, err
		}
	}
	addAll := worktree.DefaultAddOptions()
	addAll.All = true
	if _, err := wt.Add(ctx, addAll); err != nil {
		return nil, err
	}
	cOpts := worktree.DefaultCommitOptions()
	cOpts.Prepare.Author = makeActor(sec)
	cOpts.Prepare.Committer = makeActor(sec)
	cOpts.Prepare.Message = []byte(msg)
	res, err := wt.Commit(ctx, cOpts)
	if err != nil {
		return nil, err
	}
	obj, err := repo.Objects().Object(ctx, res.ID())
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj.(object.Commit), repo.Objects()).(object.Commit), nil
}

// seedStackedRepo initializes a SHA-256 repository at repoDir with base commit C0,
// stacked feature branches (stack/auth -> stack/ui), a hotfix branch, a conflicting
// main commit, and uncommitted staged + unstaged edits in the on-disk worktree.
func seedStackedRepo(ctx context.Context, repoDir string) (*stackedFixture, error) {
	mainBranch := reference.MustNewName("refs/heads/main")
	stackAuth := reference.MustNewName("refs/heads/stack/auth")
	stackUI := reference.MustNewName("refs/heads/stack/ui")
	hotfixBranch := reference.MustNewName("refs/heads/hotfix")

	initOpts := git.DefaultInitOptions()
	initOpts.Format = object.SHA256
	initOpts.InitialBranch = mainBranch
	repo, err := git.Init(ctx, repoDir, initOpts)
	if err != nil {
		return nil, err
	}
	closeOnErr := true
	defer func() {
		if closeOnErr {
			_ = repo.Close()
		}
	}()

	dirtyWT, err := repo.RequireWorktree(ctx, "dirty-main")
	if err != nil {
		return nil, err
	}
	addAll := worktree.DefaultAddOptions()
	addAll.All = true

	// Seed base commit C0 on main in the primary working tree.
	if err := dirtyWT.Workspace().WriteFile(ctx, "config.txt", strings.NewReader("header=v1\ntimeout=10\nretries=3\n"), worktree.DefaultWriteOptions()); err != nil {
		return nil, err
	}
	if err := dirtyWT.Workspace().WriteFile(ctx, "app.go", strings.NewReader("package app\n\nconst Version = 1\n"), worktree.DefaultWriteOptions()); err != nil {
		return nil, err
	}
	if _, err := dirtyWT.Add(ctx, addAll); err != nil {
		return nil, err
	}
	c0Opts := worktree.DefaultCommitOptions()
	c0Opts.Prepare.Author = makeActor(1_700_000_100)
	c0Opts.Prepare.Committer = makeActor(1_700_000_100)
	c0Opts.Prepare.Message = []byte("chore: initial base\n")
	c0Res, err := dirtyWT.Commit(ctx, c0Opts)
	if err != nil {
		return nil, err
	}

	// Build stacked branches (stack/auth -> stack/ui) and a hotfix branch in memory.
	for _, br := range []reference.Name{stackAuth, hotfixBranch} {
		if err := reference.Apply(ctx, repo.References(), reference.Update{
			Name: br,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c0Res.ID()),
		}); err != nil {
			return nil, err
		}
	}

	authSessWT, authSessWS, err := openMemSession(ctx, repo, stackAuth, object.ID{})
	if err != nil {
		return nil, err
	}
	s1Commit, err := commitInSession(ctx, repo, authSessWT, authSessWS, 1_700_000_200, "feat(auth): raise timeout to 20s\n", map[string]string{
		"config.txt": "header=v1\ntimeout=20\nretries=3\n",
	})
	if err != nil {
		return nil, err
	}
	s1FixCommit, err := commitInSession(ctx, repo, authSessWT, authSessWS, 1_700_000_250, "fixup! feat(auth): raise timeout to 20s\n", map[string]string{
		"auth/token.go": "package auth\n\nfunc Verify() bool { return true }\n",
	})
	if err != nil {
		return nil, err
	}

	if err := reference.Apply(ctx, repo.References(), reference.Update{
		Name: stackUI,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(s1FixCommit.ID()),
	}); err != nil {
		return nil, err
	}
	uiSessWT, uiSessWS, err := openMemSession(ctx, repo, stackUI, object.ID{})
	if err != nil {
		return nil, err
	}
	s2Commit, err := commitInSession(ctx, repo, uiSessWT, uiSessWS, 1_700_000_300, "feat(ui): add login screen\n", map[string]string{
		"ui/login.go": "package ui\n\nconst Title = \"Sign In\"\n",
	})
	if err != nil {
		return nil, err
	}

	hotfixSessWT, hotfixSessWS, err := openMemSession(ctx, repo, hotfixBranch, object.ID{})
	if err != nil {
		return nil, err
	}
	hotfixCommit, err := commitInSession(ctx, repo, hotfixSessWT, hotfixSessWS, 1_700_000_350, "fix(security): enforce strict header check\n", map[string]string{
		"security/headers.go": "package security\n\nconst Strict = true\n",
	})
	if err != nil {
		return nil, err
	}

	// Advance main on disk with a conflicting edit to config.txt.
	if err := dirtyWT.Workspace().WriteFile(ctx, "config.txt", strings.NewReader("header=v1\ntimeout=30\nretries=3\n"), worktree.DefaultWriteOptions()); err != nil {
		return nil, err
	}
	if _, err := dirtyWT.Add(ctx, addAll); err != nil {
		return nil, err
	}
	m1Opts := worktree.DefaultCommitOptions()
	m1Opts.Prepare.Author = makeActor(1_700_000_400)
	m1Opts.Prepare.Committer = makeActor(1_700_000_400)
	m1Opts.Prepare.Message = []byte("ops: bump baseline timeout to 30s\n")
	m1Res, err := dirtyWT.Commit(ctx, m1Opts)
	if err != nil {
		return nil, err
	}

	// Leave dirtyWT with uncommitted staged + unstaged edits that must stay untouched.
	if err := dirtyWT.Workspace().WriteFile(ctx, "staged_wip.txt", strings.NewReader("staged draft\n"), worktree.DefaultWriteOptions()); err != nil {
		return nil, err
	}
	if _, err := dirtyWT.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("staged_wip.txt")}); err != nil {
		return nil, err
	}
	if err := dirtyWT.Workspace().WriteFile(ctx, "app.go", strings.NewReader(unstagedWIP), worktree.DefaultWriteOptions()); err != nil {
		return nil, err
	}

	closeOnErr = false
	return &stackedFixture{
		repo:         repo,
		dirtyWT:      dirtyWT,
		mainBranch:   mainBranch,
		stackAuth:    stackAuth,
		stackUI:      stackUI,
		hotfixBranch: hotfixBranch,
		mainTipID:    m1Res.ID(),
		s1Commit:     s1Commit,
		s1FixCommit:  s1FixCommit,
		s2Commit:     s2Commit,
		hotfixCommit: hotfixCommit,
		fixedClock: object.ClockFunc(func() time.Time {
			return time.Unix(1_700_000_900, 0).UTC()
		}),
	}, nil
}

// collectOutcome gathers the restacked branch tips, materialized in-memory files,
// and the untouched on-disk dirty worktree state into a stackedOutcome snapshot.
func collectOutcome(
	ctx context.Context,
	f *stackedFixture,
	rebaseWS *worktree.TreeWorkspace,
	autoUpdated []string,
) (stackedOutcome, error) {
	authResolved, err := reference.Resolve(ctx, f.repo.References(), f.stackAuth)
	if err != nil {
		return stackedOutcome{}, err
	}
	authObj, err := f.repo.Objects().Object(ctx, authResolved.ID)
	if err != nil {
		return stackedOutcome{}, err
	}
	authParents, err := object.BindReader(authObj.(object.Commit), f.repo.Objects()).(object.Commit).Parents(ctx)
	if err != nil || len(authParents) != 1 {
		return stackedOutcome{}, fmt.Errorf("unexpected parents on restacked stack/auth: %v %v", authParents, err)
	}

	uiResolved, err := reference.Resolve(ctx, f.repo.References(), f.stackUI)
	if err != nil {
		return stackedOutcome{}, err
	}

	stackFiles := make(map[string]string)
	for _, p := range []string{"config.txt", "auth/token.go", "ui/login.go", "security/headers.go"} {
		b, err := rebaseWS.ReadFile(ctx, p)
		if err != nil {
			return stackedOutcome{}, err
		}
		stackFiles[p] = string(b)
	}

	appDiskBytes, err := f.dirtyWT.Workspace().ReadFile(ctx, "app.go")
	if err != nil {
		return stackedOutcome{}, err
	}
	dirtyIdx, err := f.dirtyWT.Index(ctx)
	if err != nil {
		return stackedOutcome{}, err
	}
	_, stagedPresent := dirtyIdx.EntryStage("staged_wip.txt", 0)
	headVal, err := f.dirtyWT.References().Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil {
		return stackedOutcome{}, err
	}

	return stackedOutcome{
		MainTipID:            f.mainTipID,
		RestackedAuthID:      authResolved.ID,
		RestackedAuthParent:  authParents[0].ID(),
		FinalStackUITipID:    uiResolved.ID,
		RerereAutoUpdated:    autoUpdated,
		StackUIFiles:         stackFiles,
		DirtyWorktreeAppBody: string(appDiskBytes),
		DirtyStagedPresent:   stagedPresent,
		DirtyHeadBranch:      headVal.Target(),
	}, nil
}
