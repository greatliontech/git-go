package submodule_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestUpdateStrategiesCreationFetchCommandSafetyAndSync(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-update",
		"REQ-submodule-update-safe",
		"REQ-submodule-guarantee",
		"REQ-submodule-update-create",
		"REQ-submodule-update-fetch",
		"REQ-submodule-update-inactive",
		"REQ-submodule-sync",
		"REQ-submodule-undeclared",
		"REQ-submodule-relative-url",
		"REQ-submodule-recursion",
	)

	ctx := context.Background()
	root := t.TempDir()

	upstream := newOnDiskRepoFixture(t, filepath.Join(root, "upstream"), object.SHA1)
	c1 := writeRepoFileAndCommit(t, upstream, "file.txt", "one\n", "c1")
	c2 := writeRepoFileAndCommit(t, upstream, "file.txt", "two\n", "c2")

	parent := newOnDiskRepoFixture(t, filepath.Join(root, "parent"), object.SHA1)
	writeRepoFileAndCommit(t, parent, "README.md", "parent\n", "p0")

	// Invalid `Mode` strategy values refused (`REQ-submodule-outcomes`).
	for _, badMode := range []rulesub.UpdateStrategy{
		{Kind: rulesub.UpdateKind(99)},
		{Kind: rulesub.UpdateCommand, Command: ""},
	} {
		badModeOpts := submodule.DefaultUpdateOptions()
		badModeOpts.Mode = badMode
		if _, err := submodule.Update(ctx, parent.Target, badModeOpts); !errors.Is(err, rulesub.ErrLifecycleRefused) {
			t.Fatalf("Update(Mode=%v) = %v, want ErrLifecycleRefused", badMode, err)
		}
	}

	// Undeclared gitlink fails `Update` and `Sync` with `ErrUndeclared` (`REQ-submodule-undeclared`).
	if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "ghost", Mode: object.ModeGitlink, ID: c1.ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	if _, err := submodule.Update(ctx, parent.Target, submodule.DefaultUpdateOptions()); !errors.Is(err, rulesub.ErrUndeclared) {
		t.Fatalf("Update(undeclared) = %v, want ErrUndeclared", err)
	}
	if _, err := submodule.Sync(ctx, parent.Target, submodule.DefaultSyncOptions()); !errors.Is(err, rulesub.ErrUndeclared) {
		t.Fatalf("Sync(undeclared) = %v, want ErrUndeclared", err)
	}
	if _, err := parent.Worktree.RemoveEntries(ctx, []string{"ghost"}, time.Second); err != nil {
		t.Fatal(err)
	}

	// Stage declared unpopulated submodule at `c1`:
	//   - Without `Init`, submodule is inactive -> `Update` leaves it unpopulated (`RelationUninitialized`, `REQ-submodule-update-inactive`).
	gm := "[submodule \"sub\"]\n\tpath = sub\n\turl = ../upstream\n\tupdate = none\n"
	stageGitlinkAndGitmodules(t, parent, "sub", c1.ID(), gm)
	commitStagedWorktree(t, parent, "add unpopulated sub at c1")

	inactRes, err := submodule.Update(ctx, parent.Target, submodule.DefaultUpdateOptions())
	if err != nil {
		t.Fatalf("Update(inactive): %v", err)
	}
	if len(inactRes.Records) != 1 || inactRes.Records[0].Active || inactRes.Records[0].Relation != submodule.RelationUninitialized {
		t.Fatalf("expected inactive RelationUninitialized, got %+v", inactRes.Records)
	}

	//   - With `Init: true`, `Update` initializes, clones from `../upstream` resolved against parent path,
	//     and EVEN THOUGH `.gitmodules` says `update = none`, a newly created repository is ALWAYS checked out (`REQ-submodule-update`)!
	createOpts := submodule.DefaultUpdateOptions()
	createOpts.Init = true
	createOpts.Committer = testAuthor()
	updCreate, err := submodule.Update(ctx, parent.Target, createOpts)
	if err != nil {
		t.Fatalf("Update(Init+create): %v", err)
	}
	if len(updCreate.Records) != 1 || !updCreate.Records[0].JustCreated || updCreate.Records[0].NewHeadID != c1.ID() ||
		updCreate.Records[0].Relation != submodule.RelationRecordedMatch {
		t.Fatalf("expected JustCreated checked out at c1, got %+v", updCreate.Records)
	}

	// Advance upstream with an unadvertised commit `cHidden` (not on any branch!) and record `cHidden` in parent index:
	// `Update` fetches `cHidden` directly by ID (`REQ-submodule-update-fetch`) and detaches at `cHidden` when `Checkout: true`!
	c3 := writeRepoFileAndCommit(t, upstream, "file.txt", "three\n", "c3")
	// Rewind upstream main branch back to `c2` so `c3` is reachable ONLY by direct OID want!
	if _, err := upstream.Repo.RawReferences().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("refs/heads/master"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(c2.ID()),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "sub", Mode: object.ModeGitlink, ID: c3.ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}

	// With `Nofetch: true`, missing `c3` fails without network/fetch.
	nofetchOpts := submodule.DefaultUpdateOptions()
	nofetchOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
	nofetchOpts.Nofetch = true
	if _, err := submodule.Update(ctx, parent.Target, nofetchOpts); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Update(Nofetch missing commit) = %v, want object.ErrNotFound", err)
	}

	// Without `Nofetch`, `Update` fetches `c3` by ID and checks it out!
	fetchOpts := submodule.DefaultUpdateOptions()
	fetchOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
	fetchOpts.Committer = testAuthor()
	updFetch, err := submodule.Update(ctx, parent.Target, fetchOpts)
	if err != nil {
		t.Fatalf("Update(fetch by ID): (%T) %v (steps=%+v)", err, err, updFetch.Steps)
	}
	if len(updFetch.Records) != 1 || !updFetch.Records[0].Fetched || updFetch.Records[0].NewHeadID != c3.ID() {
		t.Fatalf("expected Fetched=true and NewHeadID=c3, got %+v", updFetch.Records)
	}

	// Custom `!command` update strategy (`REQ-submodule-update`, `REQ-submodule-update-safe`):
	//   - In `.gitmodules`, `update = !echo` fails safety-first as `ErrUnsafeDeclaration` BEFORE running any command!
	var ranCmd string
	var ranArg string
	targetWithCmd := parent.Target.WithCommandRunner(submodule.CommandRunnerFunc(func(_ context.Context, _, _, _, command, commitHex string) error {
		ranCmd = command
		ranArg = commitHex
		return nil
	}))
	evilGM := "[submodule \"sub\"]\n\tpath = sub\n\turl = ../upstream\n\tupdate = !evil\n"
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), []byte(evilGM), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := submodule.Update(ctx, targetWithCmd, submodule.DefaultUpdateOptions()); !errors.Is(err, rulesub.ErrUnsafeDeclaration) {
		t.Fatalf("Update(.gitmodules !evil) = %v, want ErrUnsafeDeclaration", err)
	}
	if ranCmd != "" {
		t.Fatalf("declaration !command must NEVER execute, got %q", ranCmd)
	}

	//   - Restore safe `.gitmodules` and set `submodule.sub.update = !custom-hook` in parent local config -> executes `CommandRunner`!
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), []byte(gm), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := parent.CfgStore.SetSubmoduleValues(ctx, rulesub.ValuesPatch{
		Name:      "sub",
		Update:    opt.Of(rulesub.UpdateStrategy{Kind: rulesub.UpdateCommand, Command: "custom-hook"}),
		WaitBound: time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	forceOpts := submodule.DefaultUpdateOptions()
	forceOpts.Force = true
	if _, err := submodule.Update(ctx, targetWithCmd, forceOpts); err != nil {
		t.Fatalf("Update(configured !custom-hook): %v", err)
	}
	if ranCmd != "custom-hook" || ranArg != c3.ID().String() {
		t.Fatalf("expected custom-hook(%s), got %q(%q)", c3.ID(), ranCmd, ranArg)
	}

	// Sync updates both parent `submodule.sub.url` and populated child `remote.origin.url` (`REQ-submodule-sync`),
	// including `../` relative-local adjustment when parent's default remote URL is relative!
	if err := parent.CfgStore.SetLocalRemoteURL(ctx, "origin", "../super-origin", time.Second); err != nil {
		t.Fatal(err)
	}
	nestedGM := "[submodule \"nested\"]\n\tpath = deps/nested\n\turl = ../upstream\n"
	addNested, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{
		URL:  "../upstream",
		Path: "deps/nested",
		Name: "nested",
	})
	if err != nil {
		t.Fatalf("Add(deps/nested with relative parent remote): %v", err)
	}
	_ = nestedGM
	nestedRemotes, _, err := parent.CfgStore.OpenChildStore(addNested.GitDir, addNested.GitDir).ReadLocalRemotes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(nestedRemotes["origin"]) != 1 || nestedRemotes["origin"][0] != "../../../upstream" {
		t.Fatalf("expected child remote.origin.url='../../../upstream', got %+v", nestedRemotes)
	}

	syncRes, err := submodule.Sync(ctx, parent.Target, submodule.SyncOptions{Paths: []string{"deps/nested"}})
	if err != nil {
		t.Fatalf("Sync(deps/nested): %v", err)
	}
	if len(syncRes.Records) != 1 || syncRes.Records[0].ParentURL != "../upstream" || syncRes.Records[0].ChildRemoteURL != "../../../upstream" {
		t.Fatalf("unexpected SyncResult for relative-local base: %+v", syncRes.Records)
	}

	// Verify `Update` strategies: `Merge: true`, `Rebase: true`, and `Remote: true` (including `Nofetch: true` via `refs/remotes/origin/HEAD` and `.` branch)!
	stratParent := newOnDiskRepoFixture(t, filepath.Join(root, "strat-parent"), object.SHA1)
	stratHead := writeRepoFileAndCommit(t, stratParent, "README.md", "sp\n", "sp0")
	stratUp := newOnDiskRepoFixture(t, filepath.Join(root, "strat-up"), object.SHA1)
	sc1 := writeRepoFileAndCommit(t, stratUp, "base.txt", "base\n", "sc1")
	if _, err := submodule.Add(ctx, stratParent.Target, submodule.AddOptions{
		URL:  stratUp.Dir,
		Path: "mod",
	}); err != nil {
		t.Fatalf("strat Add: %v", err)
	}
	// Advance stratUp on `master` with non-conflicting `up.txt`, and make a local branch commit in `strat-parent/mod` on `local.txt`!
	sc2 := writeRepoFileAndCommit(t, stratUp, "up.txt", "from-upstream\n", "sc2")
	_ = sc1

	childModGitDir := filepath.Join(stratParent.GitDir, "modules", "mod")
	modOpenOpts := submodule.DefaultDirectoryResolverOptions().Open
	modRepo, mOpenErr := stratParent.Resolver.ResolveSubmodule(ctx, submodule.ResolveRequest{
		Name:           "mod",
		HasDeclaration: true,
		Path:           "mod",
	})
	if mOpenErr != nil {
		t.Fatal(mOpenErr)
	}
	_ = modOpenOpts
	_ = childModGitDir
	cRepoMod, cWTMod, closeMod, err := modRepo.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Create a local commit on child branch `master` modifying `local.txt`.
	if err := os.WriteFile(filepath.Join(stratParent.Dir, "mod", "local.txt"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	modAdd := worktree.DefaultAddOptions()
	modAdd.Items = worktree.LiteralAddItems("local.txt")
	if _, err := cWTMod.Add(ctx, modAdd); err != nil {
		t.Fatal(err)
	}
	modTr, err := cWTMod.WriteTree(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	pObj, _ := cRepoMod.Objects().Object(ctx, sc1.ID())
	localCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      modTr,
		Parents:   []object.Commit{pObj.(object.Commit)},
		Author:    testAuthor(),
		Committer: testAuthor(),
		Message:   object.NewBytesContent([]byte("local child work\n")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cRepoMod.Objects().Persist(ctx, localCommit); err != nil {
		t.Fatal(err)
	}
	if _, err := cRepoMod.References().Update(worktree.WithOwnUpdate(ctx, cWTMod), reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/master"), Old: reference.ExpectAny(), New: reference.SetDirect(localCommit.ID())},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Also test sole non-origin remote while on branch: rename child remote `origin` -> `soleup`!
	modChildGitDir := filepath.Join(stratParent.GitDir, "modules", "mod")
	if err := stratParent.CfgStore.OpenChildStore(modChildGitDir, modChildGitDir).SetLocalRemoteURL(ctx, "soleup", stratUp.Dir, time.Second); err != nil {
		t.Fatal(err)
	}
	modCfgBytes, _ := os.ReadFile(filepath.Join(stratParent.GitDir, "modules", "mod", "config"))
	modCfgEdited := strings.ReplaceAll(string(modCfgBytes), "[remote \"origin\"]", "[remote \"soleup\"]")
	if err := os.WriteFile(filepath.Join(stratParent.GitDir, "modules", "mod", "config"), []byte(modCfgEdited), 0o644); err != nil {
		t.Fatal(err)
	}
	if closeMod != nil {
		_ = closeMod()
	}

	// Stage `sc2` in stratParent index and run `Update{Rebase: true}` -> rebases `localCommit` onto `sc2` via sole remote `soleup`!
	if _, err := stratParent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "mod", Mode: object.ModeGitlink, ID: sc2.ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	rbOpts := submodule.DefaultUpdateOptions()
	rbOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateRebase}
	rbOpts.Committer = testAuthor()
	rbUpd, err := submodule.Update(ctx, stratParent.Target, rbOpts)
	if err != nil {
		t.Fatalf("Update(Rebase): %v", err)
	}
	if len(rbUpd.Records) != 1 || rbUpd.Records[0].Strategy != rulesub.UpdateRebase {
		t.Fatalf("unexpected Rebase UpdateResult: %+v", rbUpd.Records)
	}

	// Advance stratUp again (`sc3`) and run `Update{Remote: true, Mode: UpdateMerge}`!
	sc3 := writeRepoFileAndCommit(t, stratUp, "up2.txt", "from-upstream-2\n", "sc3")
	mgOpts := submodule.DefaultUpdateOptions()
	mgOpts.Remote = true
	mgOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateMerge}
	mgOpts.Committer = testAuthor()
	mgUpd, err := submodule.Update(ctx, stratParent.Target, mgOpts)
	if err != nil {
		t.Fatalf("Update(Remote+Merge): %v", err)
	}
	if len(mgUpd.Records) != 1 || mgUpd.Records[0].TargetID != sc3.ID() || mgUpd.Records[0].Strategy != rulesub.UpdateMerge {
		t.Fatalf("unexpected Remote+Merge UpdateResult: %+v", mgUpd.Records)
	}

	// Set `.` branch on `mod`: succeeds when stratParent HEAD is on `master`, refuses when stratParent HEAD is detached!
	if _, err := submodule.SetBranch(ctx, stratParent.Target, submodule.SetBranchOptions{Path: "mod", Branch: "."}); err != nil {
		t.Fatal(err)
	}
	dotBranchOpts := submodule.DefaultUpdateOptions()
	dotBranchOpts.Remote = true
	dotBranchOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
	dotBranchOpts.Nofetch = true
	dotBranchOpts.Committer = testAuthor()
	if _, err := submodule.Update(ctx, stratParent.Target, dotBranchOpts); err != nil {
		t.Fatalf("Update(Remote+Nofetch with branch='.'): %v", err)
	}
	if _, err := stratParent.Repo.References().Update(worktree.WithOwnUpdate(ctx, stratParent.Worktree), reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetDirect(stratHead.ID()), NoDeref: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	detachedOpts := submodule.DefaultUpdateOptions()
	detachedOpts.Remote = true
	detachedOpts.Nofetch = true
	if _, err := submodule.Update(ctx, stratParent.Target, detachedOpts); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Update(Remote with branch='.' on detached superproject HEAD) = %v, want ErrLifecycleRefused", err)
	}

	// 5. Parallel `Jobs: 2` + `RefStorageReftable` across 2 active submodules, plus preflight & partial-failure step recording!
	parChildA := newOnDiskRepoFixture(t, filepath.Join(root, "par-child-a"), object.SHA1)
	ca := writeRepoFileAndCommit(t, parChildA, "a.txt", "alpha\n", "a1")
	parChildB := newOnDiskRepoFixture(t, filepath.Join(root, "par-child-b"), object.SHA1)
	cb := writeRepoFileAndCommit(t, parChildB, "b.txt", "beta\n", "b1")

	// 5a. Preflight missing-url on first submodule fails BEFORE cloning second submodule onto disk (`Jobs: 2` == `Jobs: 1`).
	preFailParent := newOnDiskRepoFixture(t, filepath.Join(root, "par-prefail"), object.SHA1)
	writeRepoFileAndCommit(t, preFailParent, "README.md", "p\n", "p0")
	badGM := "[submodule \"sub0\"]\n\tpath = sub0\n[submodule \"sub1\"]\n\tpath = sub1\n\turl = " + filepath.ToSlash(parChildB.Dir) + "\n"
	stageGitlinkAndGitmodules(t, preFailParent, "sub0", ca.ID(), badGM)
	stageGitlinkAndGitmodules(t, preFailParent, "sub1", cb.ID(), badGM)
	if err := preFailParent.CfgStore.SetSubmoduleValues(ctx, rulesub.ValuesPatch{
		Name:      "sub0",
		Active:    opt.ToggleTrue,
		WaitBound: time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	if err := preFailParent.CfgStore.SetSubmoduleValues(ctx, rulesub.ValuesPatch{
		Name:      "sub1",
		URL:       opt.Of(parChildB.Dir),
		Active:    opt.ToggleTrue,
		WaitBound: time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	preFailOpts := submodule.DefaultUpdateOptions()
	preFailOpts.Jobs = 2
	preFailOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
	preFailOpts.Committer = testAuthor()
	if _, err := submodule.Update(ctx, preFailParent.Target, preFailOpts); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Update(Jobs=2 missing-url preflight) = %v, want ErrLifecycleRefused", err)
	}
	if _, sErr := os.Stat(filepath.Join(preFailParent.Dir, ".git", "modules", "sub1")); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("expected Jobs=2 preflight failure not to clone sub1, stat err = %v", sErr)
	}

	// 5b. Happy path `Jobs: 2` + `gitdir.RefBackendReftable` populates both submodules with reftable backends.
	parOKParent := newOnDiskRepoFixture(t, filepath.Join(root, "par-ok"), object.SHA1)
	writeRepoFileAndCommit(t, parOKParent, "README.md", "p\n", "p0")
	okGM := "[submodule \"sub0\"]\n\tpath = sub0\n\turl = " + filepath.ToSlash(parChildA.Dir) + "\n\tupdate = checkout\n[submodule \"sub1\"]\n\tpath = sub1\n\turl = " + filepath.ToSlash(parChildB.Dir) + "\n\tupdate = checkout\n"
	stageGitlinkAndGitmodules(t, parOKParent, "sub0", ca.ID(), okGM)
	stageGitlinkAndGitmodules(t, parOKParent, "sub1", cb.ID(), okGM)
	parOpts := submodule.DefaultUpdateOptions()
	parOpts.Init = true
	parOpts.Jobs = 2
	parOpts.RefBackend = gitdir.RefBackendReftable
	parOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
	parOpts.Committer = testAuthor()
	parRes, err := submodule.Update(ctx, parOKParent.Target, parOpts)
	if err != nil {
		t.Fatalf("Update(Jobs=2, RefBackendReftable): %v", err)
	}
	if len(parRes.Records) != 2 {
		t.Fatalf("expected 2 updated submodule records, got %+v", parRes.Records)
	}
	for _, m := range []string{"sub0", "sub1"} {
		if _, sErr := os.Stat(filepath.Join(parOKParent.Dir, ".git", "modules", m, "reftable")); sErr != nil {
			t.Fatalf("expected %s to use reftable backend: %v", m, sErr)
		}
	}

	// Verify `Mode: UpdateNone` overrides `.gitmodules` `update = checkout` on an already populated submodule,
	// and programmatic `Selector` selects only `"sub1"` while rejecting `Paths` + `Selector` mutual exclusion!
	ca2 := writeRepoFileAndCommit(t, parChildA, "a.txt", "alpha-2\n", "a2")
	cb2 := writeRepoFileAndCommit(t, parChildB, "b.txt", "beta-2\n", "b2")
	if _, err := parOKParent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "sub0", Mode: object.ModeGitlink, ID: ca2.ID(), Stage: index.StageMerged},
		{Path: "sub1", Mode: object.ModeGitlink, ID: cb2.ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	onlySub1 := diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{Select: in.Path == "sub1"}, nil
	})
	if _, err := submodule.Status(ctx, parOKParent.Target, submodule.StatusOptions{
		Paths:    []string{"sub0"},
		Selector: onlySub1,
	}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Status(Paths+Selector) = %v, want ErrLifecycleRefused", err)
	}
	if _, err := submodule.Status(ctx, parOKParent.Target, submodule.StatusOptions{
		Selector: diff.SelectorFunc(nil),
	}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Status(typed-nil SelectorFunc) = %v, want ErrLifecycleRefused", err)
	}
	stSub1, err := submodule.Status(ctx, parOKParent.Target, submodule.StatusOptions{Selector: onlySub1})
	if err != nil || len(stSub1) != 1 || stSub1[0].Path != "sub1" {
		t.Fatalf("Status(Selector=sub1) = (%+v, %v), want [sub1]", stSub1, err)
	}
	sumSub1, err := submodule.Summary(ctx, parOKParent.Target, submodule.SummaryOptions{Cached: true, Limit: -1, Selector: onlySub1})
	if err != nil || len(sumSub1) != 1 || sumSub1[0].Path != "sub1" {
		t.Fatalf("Summary(Selector=sub1) = (%+v, %v), want [sub1]", sumSub1, err)
	}

	// `Mode: UpdateNone` overrides `.gitmodules` `update = checkout`: fetches `cb2` into `sub1` without moving `sub1` HEAD!
	noneOpts := submodule.DefaultUpdateOptions()
	noneOpts.Selector = onlySub1
	noneOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateNone}
	noneOpts.Filter = revision.FilterBlobNone()
	noneOpts.Committer = testAuthor()
	noneRes, err := submodule.Update(ctx, parOKParent.Target, noneOpts)
	if err != nil {
		t.Fatalf("Update(Mode=UpdateNone, Selector=sub1): %v", err)
	}
	if len(noneRes.Records) != 1 || noneRes.Records[0].Path != "sub1" || noneRes.Records[0].Strategy != rulesub.UpdateNone || noneRes.Records[0].NewHeadID != cb.ID() {
		t.Fatalf("expected UpdateNone to keep sub1 HEAD at %s, got %+v", cb.ID(), noneRes.Records)
	}

	// Filter + FilterSpec mutual exclusion refused before side effects!
	filterBothOpts := submodule.DefaultUpdateOptions()
	filterBothOpts.Filter = revision.FilterBlobNone()
	filterBothOpts.FilterSpec = "blob:none"
	if _, err := submodule.Update(ctx, parOKParent.Target, filterBothOpts); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Update(Filter+FilterSpec) = %v, want ErrLifecycleRefused", err)
	}

	// 5c. Partial worker failure records `StepApplied` for the succeeded sibling in `UpdateResult.Steps`.
	partFailParent := newOnDiskRepoFixture(t, filepath.Join(root, "par-partfail"), object.SHA1)
	writeRepoFileAndCommit(t, partFailParent, "README.md", "p\n", "p0")
	missingOrigin := filepath.Join(root, "nonexistent-origin.git")
	partGM := "[submodule \"sub0\"]\n\tpath = sub0\n\turl = " + filepath.ToSlash(missingOrigin) + "\n[submodule \"sub1\"]\n\tpath = sub1\n\turl = " + filepath.ToSlash(parChildB.Dir) + "\n"
	stageGitlinkAndGitmodules(t, partFailParent, "sub0", ca.ID(), partGM)
	stageGitlinkAndGitmodules(t, partFailParent, "sub1", cb.ID(), partGM)
	partOpts := submodule.DefaultUpdateOptions()
	partOpts.Init = true
	partOpts.Jobs = 2
	partOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
	partOpts.Committer = testAuthor()
	partRes, partErr := submodule.Update(ctx, partFailParent.Target, partOpts)
	if partErr == nil {
		t.Fatal("expected partial worker failure when sub0 origin is missing")
	}
	sawSub0Failed, sawSub1Applied := false, false
	for _, st := range partRes.Steps {
		if st.Submodule == "sub0" && st.Status == submodule.StepFailed {
			sawSub0Failed = true
		}
		if st.Submodule == "sub1" && st.Status == submodule.StepApplied {
			sawSub1Applied = true
		}
	}
	if !sawSub0Failed || !sawSub1Applied {
		t.Fatalf("expected both sub0 StepFailed and sub1 StepApplied in Steps, got %+v", partRes.Steps)
	}
}

func TestSyncInactivePreservationProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-sync",
		"REQ-submodule-update-inactive",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		root := t.TempDir()
		parent := newOnDiskRepoFixture(t, filepath.Join(root, "parent"), object.SHA1)
		c := writeRepoFileAndCommit(t, parent, "README.md", "p\n", "p0")

		subName := rapid.SampledFrom([]string{"alpha", "beta", "nested/gamma"}).Draw(rt, "subName")
		gm := "[submodule \"" + subName + "\"]\n\tpath = " + subName + "\n\turl = https://example.com/new.git\n"
		stageGitlinkAndGitmodules(t, parent, subName, c.ID(), gm)

		// Explicitly mark inactive in local config with an old URL.
		oldURL := "https://example.com/old.git"
		if err := parent.CfgStore.SetSubmoduleValues(ctx, rulesub.ValuesPatch{
			Name:      subName,
			URL:       opt.Of(oldURL),
			Active:    opt.ToggleFalse,
			WaitBound: time.Second,
		}); err != nil {
			rt.Fatal(err)
		}

		syncRes, err := submodule.Sync(ctx, parent.Target, submodule.DefaultSyncOptions())
		if err != nil {
			rt.Fatalf("Sync(inactive): %v", err)
		}
		if len(syncRes.Records) != 1 || syncRes.Records[0].Active {
			rt.Fatalf("expected inactive sync record, got %+v", syncRes.Records)
		}
		// Local URL must remain unchanged when inactive!
		entries, err := submodule.List(ctx, parent.Target, submodule.DefaultListOptions())
		if err != nil || len(entries) != 1 || entries[0].Choice.URL != oldURL {
			rt.Fatalf("inactive Sync mutated local URL: got %+v, err=%v", entries, err)
		}
	})
}

func TestUpdateSchemePolicyCancellationAndCredentialProgramUnwrap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()

	childOrigin := newOnDiskRepoFixture(t, filepath.Join(root, "child-origin"), object.SHA1)
	c1 := writeRepoFileAndCommit(t, childOrigin, "f.txt", "v1\n", "c1\n")

	parent := newOnDiskRepoFixture(t, filepath.Join(root, "parent"), object.SHA1)
	writeRepoFileAndCommit(t, parent, "README.md", "p\n", "p0\n")
	childOriginURL := filepath.ToSlash(childOrigin.Dir)
	gm := "[submodule \"subA\"]\n\tpath = subA\n\turl = " + childOriginURL + "\n[submodule \"subB\"]\n\tpath = subB\n\turl = " + childOriginURL + "\n"
	stageGitlinkAndGitmodules(t, parent, "subA", c1.ID(), gm)
	stageGitlinkAndGitmodules(t, parent, "subB", c1.ID(), gm)

	// 1. Update with Init=true clones both submodules at c1; then creating c2 in childOrigin and advancing gitlink to c2
	//    while overriding UpdateOptions.Dial.SchemePolicy to deny "file" blocks the fetch into the existing child!
	initUpdOpts := submodule.DefaultUpdateOptions()
	initUpdOpts.Init = true
	initUpdOpts.Jobs = 2
	initUpdOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
	initUpdOpts.Committer = testAuthor()
	if _, err := submodule.Update(ctx, parent.Target, initUpdOpts); err != nil {
		t.Fatalf("initial Update: %v", err)
	}
	c2 := writeRepoFileAndCommit(t, childOrigin, "f.txt", "v2\n", "c2\n")
	_ = gitdir.Close(childOrigin.Repo)
	stageGitlinkAndGitmodules(t, parent, "subA", c2.ID(), gm)
	denyDial := transport.DefaultDialOptions()
	denyDial.URLPolicy = urlpolicy.AllowAll()
	denyDial.SchemePolicy = transport.SchemePolicyFunc(func(transport.SchemeCheckRequest) bool { return false })
	denyUpdOpts := submodule.DefaultUpdateOptions()
	denyUpdOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
	denyUpdOpts.Dial = denyDial
	denyUpdOpts.Committer = testAuthor()
	if _, err := submodule.Update(ctx, parent.Target, denyUpdOpts); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("Update(fetch into existing child with denying SchemePolicy) = %v, want ErrCarrierFailure", err)
	}

	// 2. Mid-workflow ctx cancellation across Jobs == 1 and Jobs == 2 joins workers cleanly and returns context.Canceled!
	for _, jobs := range []int{1, 2} {
		cParent := newOnDiskRepoFixture(t, filepath.Join(root, "cancel-parent-"+string(rune('0'+jobs))), object.SHA1)
		writeRepoFileAndCommit(t, cParent, "README.md", "p\n", "p0\n")
		stageGitlinkAndGitmodules(t, cParent, "subA", c1.ID(), gm)
		stageGitlinkAndGitmodules(t, cParent, "subB", c1.ID(), gm)
		runCtx, cancelRun := context.WithCancel(ctx)
		cancelTgt := cParent.Target.WithCloner(submodule.ClonerFunc(func(clCtx context.Context, _ submodule.CloneRequest) (*repository.Repository, func() error, error) {
			cancelRun()
			return nil, nil, clCtx.Err()
		}))
		cancelUpdOpts := submodule.DefaultUpdateOptions()
		cancelUpdOpts.Init = true
		cancelUpdOpts.Jobs = jobs
		cancelUpdOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
		cancelUpdOpts.Committer = testAuthor()
		_, cErr := submodule.Update(runCtx, cancelTgt, cancelUpdOpts)
		cancelRun()
		if !errors.Is(cErr, context.Canceled) {
			t.Fatalf("Update(mid-flight cancel, Jobs=%d) = %v, want context.Canceled", jobs, cErr)
		}
		_ = gitdir.Close(cParent.Repo)
	}

	// 3. *credential.SourceFailedError and *transport.ProgramRefusedError unwrap intact through submodule.Update!
	credParent := newOnDiskRepoFixture(t, filepath.Join(root, "cred-parent"), object.SHA1)
	writeRepoFileAndCommit(t, credParent, "README.md", "p\n", "p0\n")
	httpsGM := "[submodule \"net\"]\n\tpath = net\n\turl = https://git.example/sub.git\n"
	stageGitlinkAndGitmodules(t, credParent, "net", c1.ID(), httpsGM)

	credCause := &credential.SourceFailedError{Source: "sub-cred", Phase: credential.PhaseGet, Reason: "locked"}
	credClOpts := submodule.DefaultTransportClonerOptions()
	credClOpts.Dial.URLPolicy = urlpolicy.AllowAll()
	credClOpts.Dial.SchemePolicy = transport.SchemePolicyFunc(func(transport.SchemeCheckRequest) bool { return true })
	credClOpts.Dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name: "https",
		Carrier: transport.CarrierFunc(func(context.Context, transport.ServiceRequest) (transport.Conversation, error) {
			return nil, credCause
		}),
	})
	credClOpts.ChildConfig = submodule.ChildConfigOpenerFunc(func(commonDir, gitDir string) submodule.ConfigReader {
		return credParent.CfgStore.OpenChildStore(commonDir, gitDir)
	})
	credTgt := credParent.Target.WithCloner(submodule.NewTransportCloner(credClOpts))
	clonerUpdOpts := submodule.DefaultUpdateOptions()
	clonerUpdOpts.Init = true
	clonerUpdOpts.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
	clonerUpdOpts.Committer = testAuthor()
	_, err := submodule.Update(ctx, credTgt, clonerUpdOpts)
	var gotCred *credential.SourceFailedError
	if !errors.Is(err, credential.ErrSourceFailed) || !errors.As(err, &gotCred) || gotCred.Source != "sub-cred" {
		t.Fatalf("submodule.Update(SourceFailedError) = %v, want unwrap *credential.SourceFailedError", err)
	}

	progCause := &transport.ProgramRefusedError{Program: "ssh", Reason: "disabled"}
	progClOpts := credClOpts
	progClOpts.Dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name: "https",
		Carrier: transport.CarrierFunc(func(context.Context, transport.ServiceRequest) (transport.Conversation, error) {
			return nil, progCause
		}),
	})
	progTgt := credParent.Target.WithCloner(submodule.NewTransportCloner(progClOpts))
	_, err = submodule.Update(ctx, progTgt, clonerUpdOpts)
	var gotProg *transport.ProgramRefusedError
	if !errors.Is(err, transport.ErrProgramRefused) || !errors.As(err, &gotProg) || gotProg.Program != "ssh" {
		t.Fatalf("submodule.Update(ProgramRefusedError) = %v, want unwrap *transport.ProgramRefusedError", err)
	}
	_ = gitdir.Close(credParent.Repo)
	_ = gitdir.Close(parent.Repo)
}
