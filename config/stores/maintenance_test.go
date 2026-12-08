package stores_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/stipulator/stipulate"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfgrepo "github.com/greatliontech/git-go/config/repo"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/object"
)

func TestPreAutoGCHookAndRecentObjectsHook(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-hook-programs",
		"REQ-maintenance-recent-hook",
	)
	ctx := context.Background()

	hooksDir := t.TempDir()

	// 1. Absent `pre-auto-gc` hook allows execution without requiring program permission (`REQ-maintenance-hook-programs`).
	absentHook := cfgstores.NewPreAutoGCHook(nil, nil, cfgstores.PreAutoGCHookOptions{
		HooksDir: hooksDir,
	})
	allowed, code, _, _, err := absentHook.RunPreAutoGC(ctx)
	if err != nil || !allowed || code != 0 {
		t.Fatalf("absent pre-auto-gc = (%v, %d, %v), want (true, 0, nil)", allowed, code, err)
	}

	// 2. Installed executable `pre-auto-gc` requires ProgramAuthorizer + ProgramRunner, forwards output,
	// and maps nonzero exit status to `allowed == false, err == nil`!
	hookScript := filepath.Join(hooksDir, "pre-auto-gc")
	if err := os.WriteFile(hookScript, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(pre-auto-gc): %v", err)
	}

	deniedHook := cfgstores.NewPreAutoGCHook(host.DenyAllPrograms(), host.RefuseProgramRunner(), cfgstores.PreAutoGCHookOptions{
		HooksDir: hooksDir,
	})
	if _, _, _, _, rErr := deniedHook.RunPreAutoGC(ctx); !errors.Is(rErr, host.ErrProgramRefused) {
		t.Fatalf("denied pre-auto-gc err = %v, want ErrProgramRefused", rErr)
	}

	var outBuf, errBuf bytes.Buffer
	refusingRunner := host.ProgramRunnerFunc(func(_ context.Context, _ host.ProgramRequest) (host.ProgramResult, error) {
		return host.ProgramResult{
			Stdout:   []byte("info\n"),
			Stderr:   []byte("deferring auto gc\n"),
			ExitCode: 1,
		}, errors.New("exit status 1")
	})
	refusingHook := cfgstores.NewPreAutoGCHook(host.AllowProgramRoles(host.RoleHook), refusingRunner, cfgstores.PreAutoGCHookOptions{
		HooksDir: hooksDir,
		Stdout:   &outBuf,
		Stderr:   &errBuf,
	})
	allowed, code, stdout, stderr, err := refusingHook.RunPreAutoGC(ctx)
	if err != nil || allowed || code != 1 || string(stdout) != "info\n" || string(stderr) != "deferring auto gc\n" {
		t.Fatalf("refusing pre-auto-gc = (%v, %d, %q, %q, %v)", allowed, code, stdout, stderr, err)
	}
	if outBuf.String() != "info\n" || errBuf.String() != "deferring auto gc\n" {
		t.Fatalf("output destinations not populated: out=%q err=%q", outBuf.String(), errBuf.String())
	}

	// 3. `RecentObjectsHook` dispatches via `program.PrepareShellCommand`: plain executables run directly
	// without `/bin/sh -c`, while shell-metacharacter commands use `/bin/sh -c` (`REQ-maintenance-recent-hook`).
	_ = cfgstores.DefaultPreAutoGCHookOptions()
	recentOpts := cfgstores.DefaultRecentObjectsHookOptions()
	recentOpts.Format = object.SHA1

	idA, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	idB, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")

	var sawPlainDirect, sawShellDashC bool
	goodRunner := host.ProgramRunnerFunc(func(_ context.Context, req host.ProgramRequest) (host.ProgramResult, error) {
		if req.Program == "/usr/bin/recent-helper" && len(req.Args) == 0 {
			sawPlainDirect = true
			return host.ProgramResult{Stdout: []byte(idB.String() + "\n")}, nil
		}
		if len(req.Args) >= 2 && req.Args[0] == "-c" && req.Args[1] == "echo "+idA.String()+" | cat" {
			sawShellDashC = true
			return host.ProgramResult{Stdout: []byte(idA.String() + "\r\n")}, nil
		}
		t.Fatalf("unexpected ProgramRequest: %+v", req)
		return host.ProgramResult{}, nil
	})
	recentOpts.Commands = []cfgrepo.HookCommand{
		{Command: "/usr/bin/recent-helper"},
		{Command: "echo " + idA.String() + " | cat"},
	}
	recentHook := cfgstores.NewRecentObjectsHook(host.AllowProgramRoles(host.RoleHook), goodRunner, recentOpts)
	gotIDs, err := recentHook.RecentObjects(ctx)
	if err != nil || !sawPlainDirect || !sawShellDashC || !slices.Equal(gotIDs, []object.ID{idA, idB}) {
		t.Fatalf("RecentObjects = (%v, plain=%v, shell=%v, err=%v), want [%s, %s]", gotIDs, sawPlainDirect, sawShellDashC, err, idA, idB)
	}

	badLineRunner := host.ProgramRunnerFunc(func(_ context.Context, _ host.ProgramRequest) (host.ProgramResult, error) {
		return host.ProgramResult{Stdout: []byte(idA.String() + " extra\n")}, nil
	})
	badLineHook := cfgstores.NewRecentObjectsHook(host.AllowProgramRoles(host.RoleHook), badLineRunner, cfgstores.RecentObjectsHookOptions{
		Format:   object.SHA1,
		Commands: []cfgrepo.HookCommand{{Command: "bad"}},
	})
	var hookFail *cfgstores.RecentObjectsHookFailureError
	if _, bErr := badLineHook.RecentObjects(ctx); !errors.As(bErr, &hookFail) || hookFail.Line != 1 {
		t.Fatalf("RecentObjects(malformed line) err = %v, want *RecentObjectsHookFailureError at line 1", bErr)
	}
}

func TestResolveMaintenanceRepoPathAndConfigEditor(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-register",
		"REQ-maintenance-unregister",
	)
	ctx := context.Background()

	tmp := realTempDir(t)
	wtRoot := filepath.Join(tmp, "worktree")
	gitDir := filepath.Join(tmp, "bare.git")
	if err := os.MkdirAll(wtRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	gotNonBare, err := cfgstores.ResolveMaintenanceRepoPath(gitdir.Layout{
		WorktreeRoot: wtRoot,
		GitDir:       filepath.Join(wtRoot, ".git"),
	})
	if err != nil || gotNonBare != filepath.Clean(wtRoot) {
		t.Fatalf("ResolveMaintenanceRepoPath(non-bare) = (%q, %v)", gotNonBare, err)
	}
	gotBare, err := cfgstores.ResolveMaintenanceRepoPath(gitdir.Layout{
		GitDir: gitDir,
	})
	if err != nil || gotBare != filepath.Clean(gitDir) {
		t.Fatalf("ResolveMaintenanceRepoPath(bare) = (%q, %v)", gotBare, err)
	}

	// Verify cross-scope `maintenance.repo` inspection in `MaintenanceConfigEditor.ReadState`.
	sysSrc, err := config.Parse([]byte("[maintenance]\n\trepo = /already/in/system\n"), config.Origin{
		Scope: config.ScopeSystem,
		Kind:  config.OriginKindFile,
		Name:  "/etc/gitconfig",
	})
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}

	localCfg := filepath.Join(tmp, "local.cfg")
	targetCfg := filepath.Join(tmp, "global.cfg")
	ed := cfgstores.NewFileMaintenanceConfigEditor(localCfg, targetCfg, cfgstores.FileMaintenanceConfigEditorOptions{
		BaseSources: []config.Source{sysSrc},
		TargetScope: config.ScopeGlobal,
	})

	hasStrat, allRepos, tgtRepos, err := ed.ReadState(ctx)
	if err != nil || hasStrat || !slices.Contains(allRepos, "/already/in/system") || len(tgtRepos) != 0 {
		t.Fatalf("ReadState initial = (%v, %v, %v, %v)", hasStrat, allRepos, tgtRepos, err)
	}

	if err := ed.EditLocal(ctx, true); err != nil {
		t.Fatalf("EditLocal: %v", err)
	}
	if err := ed.AddTargetRepo(ctx, gotBare); err != nil {
		t.Fatalf("AddTargetRepo: %v", err)
	}
	hasStrat2, _, tgtRepos2, err := ed.ReadState(ctx)
	if err != nil || !hasStrat2 || !slices.Equal(tgtRepos2, []string{gotBare}) {
		t.Fatalf("ReadState after edits = (%v, %v, %v)", hasStrat2, tgtRepos2, err)
	}
	removed, err := ed.RemoveTargetRepo(ctx, gotBare)
	if err != nil || !removed {
		t.Fatalf("RemoveTargetRepo = (%v, %v)", removed, err)
	}

	// Verify pure in-memory MemStore backing (`NewMaintenanceConfigEditor` without OS files) AND `[include]` expansion!
	mem, err := config.NewMemStore(sysSrc)
	if err != nil {
		t.Fatalf("NewMemStore: %v", err)
	}
	memEd := cfgstores.NewMaintenanceConfigEditor(cfgstores.MaintenanceConfigEditorOptions{
		SourceLoader: mem,
		Editor:       mem,
		BaseSources:  []config.Source{sysSrc},
		TargetScope:  config.ScopeGlobal,
	})
	if err := memEd.EditLocal(ctx, true); err != nil {
		t.Fatalf("memEd.EditLocal: %v", err)
	}
	if err := memEd.AddTargetRepo(ctx, "/virtual/repo"); err != nil {
		t.Fatalf("memEd.AddTargetRepo: %v", err)
	}
	memHasStrat, memAll, memTgt, err := memEd.ReadState(ctx)
	if err != nil || !memHasStrat || !slices.Contains(memAll, "/already/in/system") || !slices.Equal(memTgt, []string{"/virtual/repo"}) {
		t.Fatalf("memEd.ReadState = (%v, %v, %v, %v)", memHasStrat, memAll, memTgt, err)
	}

	// Valueless `[maintenance]\n\trepo\n` in `LocalConfigPath` must fail validation with `config.ErrInvalidConfig`!
	badLocalCfg := filepath.Join(tmp, "bad-local.cfg")
	if err := os.WriteFile(badLocalCfg, []byte("[maintenance]\n\trepo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	badEd := cfgstores.NewFileMaintenanceConfigEditor(badLocalCfg, targetCfg, cfgstores.DefaultFileMaintenanceConfigEditorOptions())
	if _, _, _, bErr := badEd.ReadState(ctx); !errors.Is(bErr, config.ErrInvalidConfig) {
		t.Fatalf("ReadState(valueless local maintenance.repo) = %v, want config.ErrInvalidConfig", bErr)
	}

	// NewFileMaintenanceConfigEditor evaluates `[includeIf "onbranch:..."]` by default and honors `Edit.CreateParents == false`.
	incGitDir := filepath.Join(tmp, "inc-repo")
	if err := os.MkdirAll(incGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(incGitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(incGitDir, "maint.inc"), []byte("[maintenance]\n\tstrategy = incremental\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	incLocalCfg := filepath.Join(incGitDir, "config")
	if err := os.WriteFile(incLocalCfg, []byte("[includeIf \"onbranch:main\"]\n\tpath = maint.inc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noParentTarget := filepath.Join(tmp, "missing-parent", "global.cfg")
	incEd := cfgstores.NewFileMaintenanceConfigEditor(incLocalCfg, noParentTarget, cfgstores.FileMaintenanceConfigEditorOptions{
		TargetScope: config.ScopeGlobal,
		Edit:        cfgfile.EditOptions{CreateParents: false},
	})
	incHasStrat, _, _, err := incEd.ReadState(ctx)
	if err != nil || !incHasStrat {
		t.Fatalf("NewFileMaintenanceConfigEditor([includeIf onbranch:main]) = (hasStrat=%v, err=%v)", incHasStrat, err)
	}
	if err := incEd.AddTargetRepo(ctx, incGitDir); !errors.Is(err, config.ErrStorageFailure) {
		t.Fatalf("AddTargetRepo(CreateParents=false) err = %v, want config.ErrStorageFailure", err)
	}
}
