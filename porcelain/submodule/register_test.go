package submodule_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/submodule"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestInitAddDeinitSetURLSetBranchAndMigrate(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-add-inputs",
		"REQ-submodule-add-check",
		"REQ-submodule-add-name",
		"REQ-submodule-add-url",
		"REQ-submodule-add-repository",
		"REQ-submodule-add-retained",
		"REQ-submodule-add-records",
		"REQ-submodule-add-active",
		"REQ-submodule-init",
		"REQ-submodule-init-selection",
		"REQ-submodule-deinit-input",
		"REQ-submodule-deinit-check",
		"REQ-submodule-deinit",
		"REQ-submodule-set-url",
		"REQ-submodule-set-branch",
		"REQ-submodule-command-declaration",
		"REQ-submodule-command-exclusion",
		"REQ-submodule-command-guarantee",
		"REQ-submodule-gitdir-initialise",
		"REQ-submodule-gitdir-edit-guarantee",
		"REQ-submodule-gitdir-config-file",
		"REQ-submodule-gitdir-migrate",
		"REQ-submodule-gitdir-migrate-guarantee",
		"REQ-submodule-gitdir-remove-choice",
		"REQ-submodule-safety-first",
		"REQ-submodule-cancel",
		"REQ-submodule-live",
		"REQ-submodule-command-endings",
	)

	ctx := context.Background()
	root := t.TempDir()

	upA := newOnDiskRepoFixture(t, filepath.Join(root, "up-a"), object.SHA1)
	cA := writeRepoFileAndCommit(t, upA, "a.txt", "alpha\n", "init a")
	upB := newOnDiskRepoFixture(t, filepath.Join(root, "up-b"), object.SHA1)
	_ = writeRepoFileAndCommit(t, upB, "b.txt", "beta\n", "init b")

	parent := newOnDiskRepoFixture(t, filepath.Join(root, "parent"), object.SHA1)
	parentHead := writeRepoFileAndCommit(t, parent, "README.md", "parent\n", "init parent")

	// 1. Safety-first beats already-cancelled context (`REQ-submodule-safety-first`).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := submodule.Add(cancelledCtx, parent.Target, submodule.AddOptions{
		URL:  "-evil",
		Path: "sub",
	}); !errors.Is(err, rulesub.ErrUnsafeDeclaration) {
		t.Fatalf("Add(-evil, cancelledCtx) = %v, want ErrUnsafeDeclaration", err)
	}
	if _, err := submodule.Add(cancelledCtx, parent.Target, submodule.AddOptions{
		URL:  upA.Dir,
		Path: "sub",
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Add(safe, cancelledCtx) = %v, want context.Canceled", err)
	}

	// 2. Non-`./`/`../` relative URL refused (`REQ-submodule-add-url`).
	if _, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{
		URL:  "bare-relative-repo",
		Path: "sub",
	}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Add(bare-relative-repo) = %v, want ErrLifecycleRefused", err)
	}

	// 2b. Negative Depth refused, bare repo at path refused, and `./mods//a/` normalized to `mods/a`.
	if _, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{
		URL:   upA.Dir,
		Path:  "sub",
		Depth: -1,
	}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Add(Depth=-1) = %v, want ErrLifecycleRefused", err)
	}
	bareChildDir := filepath.Join(parent.Dir, "bare-existing")
	bareInit := gitdir.DefaultInitOptions()
	bareInit.Bare = true
	bareRepo, err := gitdir.Init(ctx, filepath.Join(bareChildDir, ".git"), bareInit)
	if err != nil {
		t.Fatal(err)
	}
	if reg, ok := gitdir.RegistryOf(bareRepo); ok && reg != nil {
		_ = reg.Close()
	}
	if _, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{
		URL:  upA.Dir,
		Path: "bare-existing",
	}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Add(existing bare repo) = %v, want ErrLifecycleRefused", err)
	}
	_ = os.RemoveAll(bareChildDir)

	// 3. Add clones `upA` into `.git/modules/sharedname`, normalizes `./mods//a/` -> `mods/a`, writes `.gitmodules`, sets local URL/active, and stages gitlink + `.gitmodules` without moving parent HEAD (`REQ-submodule-add-records`).
	addRes, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{
		URL:  upA.Dir,
		Path: "./mods//a/",
		Name: "sharedname",
	})
	if err != nil {
		t.Fatalf("Add(./mods//a/): %v", err)
	}
	if addRes.Path != "mods/a" || addRes.CommitID != cA.ID() || !addRes.WroteActive {
		t.Fatalf("unexpected AddResult: %+v", addRes)
	}

	// 4. Duplicate name without Force is refused; with Force appends `1` (`REQ-submodule-add-name`).
	if _, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{
		URL:  upB.Dir,
		Path: "mods/b",
		Name: "sharedname",
	}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Add(duplicate name without Force) = %v, want ErrLifecycleRefused", err)
	}
	addB, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{
		URL:   upB.Dir,
		Path:  "mods/b",
		Name:  "sharedname",
		Force: true,
	})
	if err != nil {
		t.Fatalf("Add(duplicate name with Force): %v", err)
	}
	if addB.Submodule != "sharedname1" {
		t.Fatalf("expected disambiguated name 'sharedname1', got %q", addB.Submodule)
	}

	// Commit added submodules so staged state matches HEAD before Deinit.
	commitStagedWorktree(t, parent, "commit submodules")
	_ = parentHead

	// 5. SetURL edits `.gitmodules` and synchronizes local + child remote without staging (`REQ-submodule-set-url`).
	setURLRes, err := submodule.SetURL(ctx, parent.Target, submodule.SetURLOptions{
		Path: "mods/a",
		URL:  upB.Dir,
	})
	if err != nil {
		t.Fatalf("SetURL: %v", err)
	}
	if setURLRes.OldURL != upA.Dir || setURLRes.NewURL != upB.Dir || len(setURLRes.Sync.Records) != 1 || !setURLRes.Sync.Records[0].UpdatedChild {
		t.Fatalf("unexpected SetURLResult: %+v", setURLRes)
	}

	// 6. SetBranch sets and clears `submodule.<name>.branch` in `.gitmodules` (`REQ-submodule-set-branch`).
	if _, err := submodule.SetBranch(ctx, parent.Target, submodule.SetBranchOptions{
		Path:    "mods/a",
		Branch:  "main",
		Default: true,
	}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("SetBranch(contradictory) = %v, want ErrLifecycleRefused", err)
	}
	sbRes, err := submodule.SetBranch(ctx, parent.Target, submodule.SetBranchOptions{
		Path:   "mods/a",
		Branch: ".",
	})
	if err != nil || sbRes.NewBranch != "." {
		t.Fatalf("SetBranch('.'): (%+v, %v)", sbRes, err)
	}
	sbDef, err := submodule.SetBranch(ctx, parent.Target, submodule.SetBranchOptions{
		Path:    "mods/a",
		Default: true,
	})
	if err != nil || !sbDef.Default {
		t.Fatalf("SetBranch(Default): (%+v, %v)", sbDef, err)
	}
	// Commit `.gitmodules` edits so parent workspace is clean.
	writeRepoFileAndCommit(t, parent, "README.md", "parent v2\n", "clean")
	commitGM := func() {
		gmContent, rErr := os.ReadFile(filepath.Join(parent.Dir, ".gitmodules"))
		if rErr != nil {
			t.Fatal(rErr)
		}
		writeRepoFileAndCommit(t, parent, ".gitmodules", string(gmContent), "sync gitmodules")
	}
	commitGM()

	// 7. Deinit input validation, dirty refusal, depopulation leaving empty dir, and retained-gitdir Add refusal without Force (`REQ-submodule-deinit*`, `REQ-submodule-add-retained`).
	if _, err := submodule.Deinit(ctx, parent.Target, submodule.DeinitOptions{}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Deinit(neither) = %v, want ErrLifecycleRefused", err)
	}
	if _, err := submodule.Deinit(ctx, parent.Target, submodule.DeinitOptions{Paths: []string{"mods/a"}, All: true}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Deinit(both) = %v, want ErrLifecycleRefused", err)
	}

	dirtyFile := filepath.Join(parent.Dir, "mods", "a", "dirty.txt")
	if err := os.WriteFile(dirtyFile, []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := submodule.Deinit(ctx, parent.Target, submodule.DeinitOptions{Paths: []string{"mods/a"}}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Deinit(dirty without Force) = %v, want ErrLifecycleRefused", err)
	}
	deinitRes, err := submodule.Deinit(ctx, parent.Target, submodule.DeinitOptions{
		Paths: []string{"mods/a"},
		Force: true,
	})
	if err != nil {
		t.Fatalf("Deinit(Force): %v", err)
	}
	if len(deinitRes.Records) != 1 || !deinitRes.Records[0].RemovedConfig {
		t.Fatalf("unexpected DeinitResult: %+v", deinitRes)
	}
	// Empty directory remains at `mods/a`.
	ents, err := os.ReadDir(filepath.Join(parent.Dir, "mods", "a"))
	if err != nil || len(ents) != 0 {
		t.Fatalf("expected empty dir at mods/a after Deinit, got (%d entries, %v)", len(ents), err)
	}

	// Re-Init registers local config again without cloning/checking out (`REQ-submodule-init`).
	initRes, err := submodule.Init(ctx, parent.Target, submodule.InitOptions{Paths: []string{"mods/a"}})
	if err != nil {
		t.Fatalf("Init(mods/a): %v", err)
	}
	if len(initRes.Records) != 1 || !initRes.Records[0].WroteURL || !initRes.Records[0].WroteActive {
		t.Fatalf("unexpected InitResult: %+v", initRes)
	}

	// 8. Incomplete MigrateGitDirs selection omitting an uncloned declared submodule is refused.
	gmBeforeMig, err := os.ReadFile(filepath.Join(parent.Dir, ".gitmodules"))
	if err != nil {
		t.Fatal(err)
	}
	gmWithUncloned := string(gmBeforeMig) + "\n[submodule \"uncloned\"]\n\tpath = mods/uncloned\n\turl = https://example.com/uncloned.git\n"
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), []byte(gmWithUncloned), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := submodule.MigrateGitDirs(ctx, parent.Target, submodule.MigrateOptions{
		Names: []string{"sharedname", "sharedname1"},
	}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("MigrateGitDirs(omitting uncloned declared submodule) = %v, want ErrLifecycleRefused", err)
	}
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), gmBeforeMig, 0o644); err != nil {
		t.Fatal(err)
	}

	// MigrateGitDirs enables version 1 + `extensions.submodulePathConfig` and writes `.git/modules/<name>` (`REQ-submodule-gitdir-migrate`).
	migRes, err := submodule.MigrateGitDirs(ctx, parent.Target, submodule.DefaultMigrateOptions())
	if err != nil {
		t.Fatalf("MigrateGitDirs: %v", err)
	}
	if !migRes.ExtensionEnabled || migRes.Mappings["sharedname"] != ".git/modules/sharedname" || migRes.Mappings["sharedname1"] != ".git/modules/sharedname1" {
		t.Fatalf("unexpected MigrateResult: %+v", migRes)
	}
	cfgRaw, err := os.ReadFile(filepath.Join(parent.Common, "config"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(string(cfgRaw)), "submodulepathconfig = true") {
		t.Fatalf("expected submodulePathConfig in common config, got:\n%s", string(cfgRaw))
	}
	flags, err := parent.CfgStore.ReadLayoutFlags(ctx)
	if err != nil || !flags.SubmodulePathConfig {
		t.Fatalf("expected ReadLayoutFlags submodulePathConfig=true, got (%+v, %v)", flags, err)
	}

	// 9. Under `submodulePathConfig`, `Add` without `Force` encountering a retained gitdir at `.git/modules/retainedonly`
	//    refuses BEFORE writing `submodule.retainedonly.gitdir` into config.
	retGitDir := filepath.Join(parent.GitDir, "modules", "retainedonly")
	retInit := gitdir.DefaultInitOptions()
	retInit.Bare = true
	retRepo, err := gitdir.Init(ctx, retGitDir, retInit)
	if err != nil {
		t.Fatal(err)
	}
	if reg, ok := gitdir.RegistryOf(retRepo); ok && reg != nil {
		_ = reg.Close()
	}
	if err := parent.CfgStore.OpenChildStore(retGitDir, retGitDir).SetLocalRemoteURL(ctx, "origin", "https://old.example/retained.git", time.Second); err != nil {
		t.Fatal(err)
	}
	retAddRes, retAddErr := submodule.Add(ctx, parent.Target, submodule.AddOptions{
		URL:  upA.Dir,
		Path: "mods/retainedonly",
		Name: "retainedonly",
	})
	if !errors.Is(retAddErr, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Add(retained gitdir under submodulePathConfig) = %v, want ErrLifecycleRefused", retAddErr)
	}
	if len(retAddRes.RecordedURLs) != 1 || retAddRes.RecordedURLs[0] != "https://old.example/retained.git" {
		t.Fatalf("expected RecordedURLs populated on retained-gitdir refusal, got %+v", retAddRes.RecordedURLs)
	}
	afterRetMaps, err := parent.CfgStore.ListGitDirs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := afterRetMaps["retainedonly"]; leaked {
		t.Fatalf("Add wrote submodule.retainedonly.gitdir before refusing retained gitdir: %+v", afterRetMaps)
	}

	// 10. `SetURL` and `SetBranch` refuse symlink components BEFORE editing `.gitmodules`,
	//     and concurrent `SetURL`/`SetBranch` serialize via parent operation exclusion.
	symParent := filepath.Join(parent.Dir, "symdir")
	if err := os.Symlink(filepath.Join(parent.Dir, "mods"), symParent); err != nil {
		t.Fatal(err)
	}
	gmWithSym := string(gmBeforeMig) + "\n[submodule \"symmod\"]\n\tpath = symdir/x\n\turl = https://example.com/x.git\n"
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), []byte(gmWithSym), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := submodule.SetURL(ctx, parent.Target, submodule.SetURLOptions{
		Path: "symdir/x",
		URL:  "https://example.com/new.git",
	}); !errors.Is(err, rulesub.ErrUnsafeDeclaration) {
		t.Fatalf("SetURL(symlink path) = %v, want ErrUnsafeDeclaration", err)
	}
	if _, err := submodule.SetBranch(ctx, parent.Target, submodule.SetBranchOptions{
		Path:   "symdir/x",
		Branch: "dev",
	}); !errors.Is(err, rulesub.ErrUnsafeDeclaration) {
		t.Fatalf("SetBranch(symlink path) = %v, want ErrUnsafeDeclaration", err)
	}
	gmAfterSymRefusal, _ := os.ReadFile(filepath.Join(parent.Dir, ".gitmodules"))
	if string(gmAfterSymRefusal) != gmWithSym {
		t.Fatalf("SetURL/SetBranch modified .gitmodules before refusing symlink path:\n%s", string(gmAfterSymRefusal))
	}
	_ = os.Remove(symParent)
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), gmBeforeMig, 0o644); err != nil {
		t.Fatal(err)
	}

	concTarget := parent.Target.WithLockWaitBound(10 * time.Second)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, e := submodule.SetURL(ctx, concTarget, submodule.SetURLOptions{Path: "mods/b", URL: upB.Dir})
		errs <- e
	}()
	go func() {
		defer wg.Done()
		_, e := submodule.SetBranch(ctx, concTarget, submodule.SetBranchOptions{Path: "mods/b", Branch: "main"})
		errs <- e
	}()
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("concurrent SetURL/SetBranch failed: %v", e)
		}
	}
	finalGM, err := os.ReadFile(filepath.Join(parent.Dir, ".gitmodules"))
	if err != nil {
		t.Fatal(err)
	}
	parsedGM, err := rulesub.ParseDeclarations(finalGM, rulesub.ParseOptions{})
	if err != nil {
		t.Fatalf("ParseDeclarations(finalGM): %v\n%s", err, string(finalGM))
	}
	modBDecl, ok := parsedGM.ByPath("mods/b")
	if !ok || modBDecl.Branch != "main" || modBDecl.URL != upB.Dir {
		t.Fatalf("concurrent SetURL/SetBranch lost edit in .gitmodules (found=%v, decl=%+v, want branch=%q url=%q):\n%s", ok, modBDecl, "main", upB.Dir, string(finalGM))
	}

	// 11. `Init` with `submodule.active` configured skips unselected inactive undeclared/unsafe gitlinks,
	//     and `Add` with `Branch: "."` resolves the superproject's current branch for cloning while recording `branch = .` in `.gitmodules`.
	activeParent := newOnDiskRepoFixture(t, filepath.Join(root, "active-parent"), object.SHA1)
	writeRepoFileAndCommit(t, activeParent, "README.md", "ap\n", "init")
	cfgActiveRaw, _ := os.ReadFile(filepath.Join(activeParent.Common, "config"))
	cfgActiveRaw = append(cfgActiveRaw, []byte("[submodule]\n\tactive = safe/*\n")...)
	if err := os.WriteFile(filepath.Join(activeParent.Common, "config"), cfgActiveRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	gmMixed := "[submodule \"safe\"]\n\tpath = safe/mod\n\turl = https://example.com/safe.git\n[submodule \"../bad\"]\n\tpath = other/evil\n\turl = https://example.com/evil.git\n"
	stageGitlinkAndGitmodules(t, activeParent, "safe/mod", cA.ID(), gmMixed)
	if _, err := activeParent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "other/undeclared", Mode: object.ModeGitlink, ID: cA.ID(), Stage: index.StageMerged},
		{Path: "other/evil", Mode: object.ModeGitlink, ID: cA.ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	actInitRes, err := submodule.Init(ctx, activeParent.Target, submodule.DefaultInitOptions())
	if err != nil {
		t.Fatalf("Init(with submodule.active=safe/*): %v", err)
	}
	if len(actInitRes.Records) != 1 || actInitRes.Records[0].Submodule != "safe" {
		t.Fatalf("expected only 'safe' initialized, got %+v", actInitRes.Records)
	}

	dotParent := newOnDiskRepoFixture(t, filepath.Join(root, "dot-parent"), object.SHA1)
	writeRepoFileAndCommit(t, dotParent, "README.md", "dp\n", "init")
	dotAddRes, err := submodule.Add(ctx, dotParent.Target, submodule.AddOptions{
		URL:    upA.Dir,
		Path:   "dotsub",
		Branch: ".",
	})
	if err != nil {
		t.Fatalf("Add(Branch='.'): %v", err)
	}
	if dotAddRes.Branch != "." || dotAddRes.CommitID != cA.ID() {
		t.Fatalf("unexpected Add(Branch='.') result: %+v", dotAddRes)
	}
	dotGM, err := os.ReadFile(filepath.Join(dotParent.Dir, ".gitmodules"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dotGM), "branch = .") {
		t.Fatalf("expected 'branch = .' in .gitmodules, got:\n%s", string(dotGM))
	}

	// 12. Worktree-free `Init` succeeds over `ForIndex` and `ForTree` with narrow `object.Reader` + `reference.Reader`!
	wfGM := "[submodule \"wf\"]\n\tpath = libs/wf\n\turl = ../wf.git\n\tupdate = merge\n"
	wfGMBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(wfGM)))
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Repo.Objects().Persist(ctx, wfGMBlob); err != nil {
		t.Fatal(err)
	}
	wfIdx := index.New(object.SHA1)
	if err := wfIdx.Set(index.Entry{Path: ".gitmodules", Mode: object.ModeRegular, ID: wfGMBlob.ID(), Stage: index.StageMerged}); err != nil {
		t.Fatal(err)
	}
	if err := wfIdx.Set(index.Entry{Path: "libs/wf", Mode: object.ModeGitlink, ID: cA.ID(), Stage: index.StageMerged}); err != nil {
		t.Fatal(err)
	}
	wfIdxCfg := newMemSubmoduleConfig()
	wfIdxTarget, err := submodule.ForIndex(
		narrowObjReader{base: parent.Repo.Objects()},
		narrowRefReader{base: parent.Repo.References()},
		index.NewReader(wfIdx),
	)
	if err != nil {
		t.Fatalf("ForIndex(worktree-free Init): %v", err)
	}
	wfIdxInit, err := submodule.Init(ctx, wfIdxTarget.WithConfig(wfIdxCfg), submodule.DefaultInitOptions())
	if err != nil {
		t.Fatalf("Init(ForIndex): %v", err)
	}
	if len(wfIdxInit.Records) != 1 || wfIdxInit.Records[0].RegisteredURL != "https://hosted.example/org/wf.git" || wfIdxInit.Records[0].Update != "merge" || !wfIdxCfg.actives["wf"] {
		t.Fatalf("unexpected Init(ForIndex) result: %+v (cfg=%+v)", wfIdxInit, wfIdxCfg)
	}

	gmEntry, err := object.NewEntry(".gitmodules", object.ModeRegular, wfGMBlob)
	if err != nil {
		t.Fatal(err)
	}
	subDirEntry, err := object.NewGitlink(object.SHA1, "wf", cA.ID())
	if err != nil {
		t.Fatal(err)
	}
	libsTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{subDirEntry})
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Repo.Objects().Persist(ctx, libsTree); err != nil {
		t.Fatal(err)
	}
	libsDirEntry, err := object.NewEntry("libs", object.ModeDir, libsTree)
	if err != nil {
		t.Fatal(err)
	}
	wfRootTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{gmEntry, libsDirEntry})
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Repo.Objects().Persist(ctx, wfRootTree); err != nil {
		t.Fatal(err)
	}
	wfTreeCfg := newMemSubmoduleConfig()
	wfTreeTarget, err := submodule.ForTree(
		narrowObjReader{base: parent.Repo.Objects()},
		narrowRefReader{base: parent.Repo.References()},
		wfRootTree,
	)
	if err != nil {
		t.Fatalf("ForTree(worktree-free Init): %v", err)
	}
	wfTreeInit, err := submodule.Init(ctx, wfTreeTarget.WithConfig(wfTreeCfg), submodule.DefaultInitOptions())
	if err != nil {
		t.Fatalf("Init(ForTree): %v", err)
	}
	if len(wfTreeInit.Records) != 1 || wfTreeInit.Records[0].RegisteredURL != "https://hosted.example/org/wf.git" || wfTreeInit.Records[0].Update != "merge" || !wfTreeCfg.actives["wf"] {
		t.Fatalf("unexpected Init(ForTree) result: %+v (cfg=%+v)", wfTreeInit, wfTreeCfg)
	}
}

func TestAddDuplicateNameDisambiguationProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-add-name",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		root := t.TempDir()
		up := newOnDiskRepoFixture(t, filepath.Join(root, "up"), object.SHA1)
		writeRepoFileAndCommit(t, up, "f.txt", "v\n", "init")

		parent := newOnDiskRepoFixture(t, filepath.Join(root, "parent"), object.SHA1)
		writeRepoFileAndCommit(t, parent, "README.md", "p\n", "init")

		baseName := rapid.SampledFrom([]string{"lib", "core", "mod"}).Draw(rt, "baseName")
		n := rapid.IntRange(2, 3).Draw(rt, "copies")
		seen := make(map[string]bool)
		for i := range n {
			res, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{
				URL:   up.Dir,
				Path:  "sub" + string(rune('a'+i)),
				Name:  baseName,
				Force: i > 0,
			})
			if err != nil {
				rt.Fatalf("Add #%d: %v", i, err)
			}
			if seen[res.Submodule] {
				rt.Fatalf("duplicate assigned submodule name %q", res.Submodule)
			}
			seen[res.Submodule] = true
		}
	})
}
