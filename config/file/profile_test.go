package file_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestProfilesIsolationProgramRunnerAndPIDLock(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-isolated-profile",
		"REQ-config-isolated-reads",
		"REQ-config-like-git-reads",
		"REQ-config-like-git-programs",
		"REQ-config-like-git-includes",
		"REQ-host-nothing-ambient",
		"REQ-host-no-default",
		"REQ-host-core-resolved",
		"REQ-host-immutable",
	)

	ctx := context.Background()
	fixedTime := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)

	// 1. Zero-value Profile{} refuses external programs and has zero PIDLockOptions without probing host state.
	var zeroProf file.Profile
	if zeroProf.Mode() != file.ModeIsolated {
		t.Fatalf("zeroProf.Mode() = %v, want ModeIsolated", zeroProf.Mode())
	}
	if allowed, err := zeroProf.ProgramAuthorizer().AuthorizeProgram(ctx, host.ProgramRequest{
		Program: "sh",
		Role:    host.RoleHook,
	}); err != nil || allowed {
		t.Fatalf("zeroProf ProgramAuthorizer = (%v, %v), want (false, nil)", allowed, err)
	}
	if _, err := zeroProf.ProgramRunner().RunProgram(ctx, host.ProgramRequest{
		Program: "sh",
		Role:    host.RoleHook,
	}); !errors.Is(err, host.ErrProgramRefused) {
		t.Fatalf("zeroProf ProgramRunner err = %v, want program.ErrProgramRefused", err)
	}
	zeroPID := zeroProf.PIDLockOptions()
	if zeroPID.PID != 0 || zeroPID.Hostname != "" || zeroPID.BreakStaleLocalPID || zeroPID.IsProcessAlive != nil || zeroPID.Now != nil {
		t.Fatalf("zeroProf.PIDLockOptions() = %+v, want zero PIDLockOptions", zeroPID)
	}

	// 2. IsolatedProfile consults nothing ambient, denies programs, refuses subprocess execution,
	// returns zero PIDLockOptions, trusts discovered repos, and clones inputs.
	ident := object.Identity{
		Name:  "Hermetic User",
		Email: "hermetic@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	extraSrc, err := config.NewValueSource(config.ScopeLocal, "extra", config.Entry{
		Key:   config.MustParseKey("core.bare"),
		Value: "false",
	})
	if err != nil {
		t.Fatalf("NewValueSource: %v", err)
	}
	iso := file.IsolatedProfile(file.IsolatedOptions{
		Clock:           func() time.Time { return fixedTime },
		DefaultIdentity: opt.Of(ident),
		ExtraSources:    []config.Source{extraSrc},
	})
	ident.Name = "Mutated"
	extraSrc.Entries[0].Value = "true"

	if iso.Mode() != file.ModeIsolated {
		t.Fatalf("iso.Mode() = %v, want ModeIsolated", iso.Mode())
	}
	if gotIdent, ok := iso.DefaultIdentity(); !ok || gotIdent.Name != "Hermetic User" {
		t.Fatalf("iso.DefaultIdentity() = (%+v, %v)", gotIdent, ok)
	}
	if !iso.Clock()().Equal(fixedTime) || !iso.ObjectClock().Now().Equal(fixedTime) {
		t.Fatalf("iso Clock/ObjectClock mismatch")
	}
	if _, hasHome := iso.Environment().HomeDir(); hasHome {
		t.Fatal("IsolatedProfile should have no HomeDir")
	}
	if allowed, err := iso.ProgramAuthorizer().AuthorizeProgram(ctx, host.ProgramRequest{
		Program: "sh",
		Role:    host.RoleHook,
	}); err != nil || allowed {
		t.Fatalf("IsolatedProfile ProgramAuthorizer = (%v, %v), want (false, nil)", allowed, err)
	}
	if _, err := iso.ProgramRunner().RunProgram(ctx, host.ProgramRequest{
		Program: "sh",
		Role:    host.RoleHook,
	}); !errors.Is(err, host.ErrProgramRefused) {
		t.Fatalf("IsolatedProfile ProgramRunner err = %v, want program.ErrProgramRefused", err)
	}
	isoPID := iso.PIDLockOptions()
	if isoPID.PID != 0 || isoPID.Hostname != "" || isoPID.BreakStaleLocalPID || isoPID.IsProcessAlive != nil || isoPID.Now != nil {
		t.Fatalf("iso.PIDLockOptions() = %+v, want zero PIDLockOptions", isoPID)
	}
	if err := iso.TrustChecker(nil).CheckTrust(ctx, host.CandidateRepo{Path: "/any/repo"}); err != nil {
		t.Fatalf("IsolatedProfile TrustChecker failed: %v", err)
	}

	// 3. LikeGitProfile permits programs, wires PIDLockOptions from Environment, and honours overrides.
	aliveProbe := func(pid int) bool { return pid == 4242 }
	hostEnv := host.NewEnvironment(host.EnvironmentOptions{
		PID:      4242,
		Hostname: "builder.local",
		PIDAlive: aliveProbe,
		Clock:    func() time.Time { return fixedTime },
	})
	likeGit := file.LikeGitProfile(file.LikeGitOptions{
		Environment: hostEnv,
	})
	if likeGit.Mode() != file.ModeLikeGit {
		t.Fatalf("likeGit.Mode() = %v, want ModeLikeGit", likeGit.Mode())
	}
	if allowed, err := likeGit.ProgramAuthorizer().AuthorizeProgram(ctx, host.ProgramRequest{
		Program: "gpg",
		Role:    host.RoleSigner,
	}); err != nil || !allowed {
		t.Fatalf("LikeGitProfile ProgramAuthorizer = (%v, %v), want (true, nil)", allowed, err)
	}
	lgPID := likeGit.PIDLockOptions()
	if lgPID.PID != 4242 || lgPID.Hostname != "builder.local" || !lgPID.BreakStaleLocalPID || lgPID.IsProcessAlive == nil || !lgPID.IsProcessAlive(4242) {
		t.Fatalf("likeGit.PIDLockOptions() = %+v", lgPID)
	}

	// Custom refusing runner override on LikeGitProfile is honoured.
	customRunnerCalled := false
	likeGitCustom := file.LikeGitProfile(file.LikeGitOptions{
		Environment:       hostEnv,
		ProgramAuthorizer: host.DenyAllPrograms(),
		ProgramRunner: host.ProgramRunnerFunc(func(context.Context, host.ProgramRequest) (host.ProgramResult, error) {
			customRunnerCalled = true
			return host.ProgramResult{ExitCode: 0}, nil
		}),
	})
	if allowed, err := likeGitCustom.ProgramAuthorizer().AuthorizeProgram(ctx, host.ProgramRequest{
		Program: "gpg",
		Role:    host.RoleSigner,
	}); err != nil || allowed {
		t.Fatalf("likeGitCustom ProgramAuthorizer = (%v, %v), want (false, nil)", allowed, err)
	}
	if _, err := likeGitCustom.ProgramRunner().RunProgram(ctx, host.ProgramRequest{Program: "echo"}); err != nil || !customRunnerCalled {
		t.Fatalf("likeGitCustom ProgramRunner did not use custom runner: err=%v called=%v", err, customRunnerCalled)
	}
}

func TestLoadAmbientSources(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-global-order",
		"REQ-config-system-selection",
		"REQ-config-optional-sources",
		"REQ-config-like-git-reads",
		"REQ-host-like-git-variables",
	)

	ctx := context.Background()
	root := t.TempDir()
	homeDir := filepath.Join(root, "home")
	sysFile := writeTempConfigFile(t, root, "etc/gitconfig", "[tier]\n\torder = system\n")
	_ = writeTempConfigFile(t, homeDir, ".config/git/config", "[tier]\n\torder = xdg\n")
	_ = writeTempConfigFile(t, homeDir, ".gitconfig", "[tier]\n\torder = home\n")

	// 1. System + XDG + ~/.gitconfig in Git precedence order; missing optional files do not fail.
	e := host.NewEnvironment(host.EnvironmentOptions{
		Env:     map[string]string{"GIT_CONFIG_SYSTEM": sysFile},
		HomeDir: opt.Of(homeDir),
	})
	srcs, err := file.LoadAmbientSources(ctx, e, "")
	if err != nil || len(srcs) != 3 {
		t.Fatalf("LoadAmbientSources = (len=%d, %v), want 3 sources", len(srcs), err)
	}
	if srcs[0].Origin.Scope != config.ScopeSystem || srcs[1].Origin.Scope != config.ScopeGlobal || srcs[2].Origin.Scope != config.ScopeGlobal {
		t.Fatalf("unexpected source scopes: %+v %+v %+v", srcs[0].Origin, srcs[1].Origin, srcs[2].Origin)
	}
	if srcs[0].Entries[0].Value != "system" || srcs[1].Entries[0].Value != "xdg" || srcs[2].Entries[0].Value != "home" {
		t.Fatalf("unexpected entry order: %q %q %q", srcs[0].Entries[0].Value, srcs[1].Entries[0].Value, srcs[2].Entries[0].Value)
	}

	// 2. Unset prefix without system path reads nothing when HomeDir is unset (REQ-host-like-git-variables).
	emptySources, err := file.LoadAmbientSources(ctx, host.NewEnvironment(host.EnvironmentOptions{}), "")
	if err != nil || len(emptySources) != 0 {
		t.Fatalf("LoadAmbientSources(empty env) = (%+v, %v), want empty", emptySources, err)
	}

	// 3. GIT_CONFIG_NOSYSTEM disables system source; invalid boolean fails with ErrInvalidConfig.
	noSysEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"GIT_CONFIG_NOSYSTEM": "1",
			"GIT_CONFIG_SYSTEM":   sysFile,
		},
	})
	noSysSrcs, err := file.LoadAmbientSources(ctx, noSysEnv, sysFile)
	if err != nil || len(noSysSrcs) != 0 {
		t.Fatalf("LoadAmbientSources(NOSYSTEM=1) = (%+v, %v), want empty", noSysSrcs, err)
	}
	badNoSysEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_CONFIG_NOSYSTEM": "not-a-bool"},
	})
	if _, err := file.LoadAmbientSources(ctx, badNoSysEnv, ""); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("LoadAmbientSources(invalid NOSYSTEM) err = %v, want ErrInvalidConfig", err)
	}
}

func TestLoadRepositoryViewAndProtectedView(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-repository-sources",
		"REQ-config-directory-sources",
		"REQ-config-isolated",
		"REQ-config-optional-sources",
		"REQ-config-include-boundary",
		"REQ-config-like-git-reads",
		"REQ-config-like-git-includes",
		"REQ-config-isolated-profile",
		"REQ-config-isolated-reads",
		"REQ-host-core-resolved",
	)

	ctx := context.Background()
	root := t.TempDir()
	homeDir := filepath.Join(root, "home")
	repoDir := filepath.Join(root, "repo")
	gitDir := filepath.Join(repoDir, ".git")
	outsideInc := writeTempConfigFile(t, root, "outside/ext.cfg", "[ext]\n\tfromOutside = yes\n")
	insideInc := writeTempConfigFile(t, gitDir, "inside.cfg", "[ext]\n\tfromInside = yes\n")

	sysFile := writeTempConfigFile(t, root, "etc/gitconfig", "[tier]\n\tval = system\n\tsysOnly = 1\n")
	_ = writeTempConfigFile(t, homeDir, ".config/git/config", "[tier]\n\tval = xdg\n\txdgOnly = 1\n")
	_ = writeTempConfigFile(t, homeDir, ".gitconfig", "[tier]\n\tval = home\n")
	_ = writeTempConfigFile(t, gitDir, "config",
		"[core]\n\trepositoryformatversion = 1\n"+
			"[extensions]\n\tworktreeConfig = true\n"+
			"[tier]\n\tval = local\n"+
			"[include]\n\tpath = "+filepath.ToSlash(outsideInc)+"\n"+
			"[include]\n\tpath = "+filepath.ToSlash(insideInc)+"\n"+
			"[includeIf \"onbranch:feature/**\"]\n\tpath = branch.cfg\n",
	)
	_ = writeTempConfigFile(t, gitDir, "branch.cfg", "[branchcfg]\n\tactive = true\n")
	_ = writeTempConfigFile(t, gitDir, "config.worktree", "[tier]\n\tval = worktree\n\twtOnly = 1\n")

	hostEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"GIT_CONFIG_SYSTEM": sysFile,
		},
		HomeDir: opt.Of(homeDir),
	})

	// 1. LikeGitProfile combines system, global (XDG then ~/.gitconfig), local, and enabled worktree,
	// and allows following includes outside the repository (REQ-config-directory-sources, REQ-config-like-git-includes).
	likeGit := file.LikeGitProfile(file.LikeGitOptions{
		Environment: hostEnv,
	})
	lgView, err := file.LoadRepositoryView(ctx, likeGit, file.RepositorySourceOptions{
		CommonDir:    gitDir,
		GitDir:       gitDir,
		WorktreeRoot: repoDir,
		HeadBranch:   func() (string, bool) { return "feature/login", true },
	})
	if err != nil {
		t.Fatalf("LoadRepositoryView(LikeGit): %v", err)
	}
	if entry, ok, skips, err := lgView.Get(config.MustNewKey("tier", "", "val"), config.SelectAllValues()); err != nil || !ok || entry.Value != "worktree" || len(skips) != 0 {
		t.Fatalf("lgView tier.val = (%+v, %v, skips=%+v, err=%v)", entry, ok, skips, err)
	}
	for _, wantKey := range []string{"tier.sysOnly", "tier.xdgOnly", "tier.wtOnly", "ext.fromOutside", "ext.fromInside", "branchcfg.active"} {
		k, _ := config.ParseKey(wantKey)
		if _, ok, _, err := lgView.Get(k, config.SelectAllValues()); err != nil || !ok {
			t.Fatalf("lgView missing expected key %s (ok=%v, err=%v)", wantKey, ok, err)
		}
	}

	// 2. IsolatedProfile reads ONLY repository sources (local + enabled worktree) and confines includes
	// to repository directories, recording SkipNotPermitted for outsideInc (REQ-config-isolated, REQ-config-isolated-profile).
	iso := file.IsolatedProfile(file.IsolatedOptions{})
	isoView, err := file.LoadRepositoryView(ctx, iso, file.RepositorySourceOptions{
		CommonDir:    gitDir,
		GitDir:       gitDir,
		WorktreeRoot: repoDir,
		HeadBranch:   func() (string, bool) { return "feature/login", true },
	})
	if err != nil {
		t.Fatalf("LoadRepositoryView(Isolated): %v", err)
	}
	if entry, ok, skips, err := isoView.Get(config.MustNewKey("tier", "", "val"), config.SelectAllValues()); err != nil || !ok || entry.Value != "worktree" || len(skips) != 1 || skips[0].Reason != config.SkipNotPermitted {
		t.Fatalf("isoView tier.val = (%+v, %v, skips=%+v, err=%v)", entry, ok, skips, err)
	}
	for _, forbiddenKey := range []string{"tier.sysOnly", "tier.xdgOnly", "ext.fromOutside"} {
		k, _ := config.ParseKey(forbiddenKey)
		if _, ok, _, err := isoView.Get(k, config.SelectAllValues()); err != nil || ok {
			t.Fatalf("isoView unexpectedly contained ambient/outside key %s", forbiddenKey)
		}
	}
	for _, allowedKey := range []string{"ext.fromInside", "branchcfg.active", "tier.wtOnly"} {
		k, _ := config.ParseKey(allowedKey)
		if _, ok, _, err := isoView.Get(k, config.SelectAllValues()); err != nil || !ok {
			t.Fatalf("isoView missing repository key %s (ok=%v, err=%v)", allowedKey, ok, err)
		}
	}

	// 3. Explicit WorktreeConfigDisabled skips config.worktree even if local has extensions.worktreeConfig = true,
	//    and DefaultRepositorySourceOptions defaults to WorktreeConfigAuto.
	if defOpts := file.DefaultRepositorySourceOptions(); defOpts.WorktreeConfig != file.WorktreeConfigAuto {
		t.Fatalf("DefaultRepositorySourceOptions() = %+v, want WorktreeConfigAuto", defOpts)
	}
	noWTView, err := file.LoadRepositoryView(ctx, iso, file.RepositorySourceOptions{
		CommonDir:      gitDir,
		GitDir:         gitDir,
		WorktreeConfig: file.WorktreeConfigDisabled,
	})
	if err != nil {
		t.Fatalf("LoadRepositoryView(WorktreeConfigDisabled): %v", err)
	}
	if entry, ok, _, err := noWTView.Get(config.MustNewKey("tier", "", "val"), config.SelectAllValues()); err != nil || !ok || entry.Value != "local" {
		t.Fatalf("noWTView tier.val = (%+v, %v, %v), want local", entry, ok, err)
	}

	// 3b. Symlinked GitDir, WorktreeRoot, HOME, and symlinked including config file resolve canonical
	//     paths for includeIf gitdir:, worktree:, ~/, and ./ conditions (REQ-config-include-gitdir,
	//     REQ-config-include-pattern, REQ-config-include-worktree).
	symRoot := t.TempDir()
	realHome := filepath.Join(symRoot, "real-home")
	realDotfiles := filepath.Join(symRoot, "dotfiles", "git")
	realRepoParent := filepath.Join(realHome, "projects")
	realRepo := filepath.Join(realRepoParent, "app")
	realGitDir := filepath.Join(realRepo, ".git")
	if err := os.MkdirAll(realGitDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(realGitDir): %v", err)
	}
	if err := os.MkdirAll(realDotfiles, 0o755); err != nil {
		t.Fatalf("MkdirAll(realDotfiles): %v", err)
	}
	linkHome := filepath.Join(symRoot, "link-home")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatalf("Symlink(linkHome): %v", err)
	}
	linkRepo := filepath.Join(symRoot, "alias-app")
	if err := os.Symlink(realRepo, linkRepo); err != nil {
		t.Fatalf("Symlink(linkRepo): %v", err)
	}
	linkGitDir := filepath.Join(linkRepo, ".git")

	canonGitSlash := filepath.ToSlash(fsio.CanonicalizeBestEffort(realGitDir))
	canonWtSlash := filepath.ToSlash(fsio.CanonicalizeBestEffort(realRepo))

	dotRepo := filepath.Join(realDotfiles, "rel-repo")
	dotRepoGit := filepath.Join(dotRepo, ".git")
	if err := os.MkdirAll(dotRepoGit, 0o755); err != nil {
		t.Fatalf("MkdirAll(dotRepoGit): %v", err)
	}
	_ = writeTempConfigFile(t, symRoot, "inc/canon-gitdir.cfg", "[syminc]\n\tcanonGitdir = 1\n")
	_ = writeTempConfigFile(t, symRoot, "inc/canon-wt.cfg", "[syminc]\n\tcanonWorktree = 1\n")
	_ = writeTempConfigFile(t, symRoot, "inc/tilde-home.cfg", "[syminc]\n\ttildeHome = 1\n")
	relMatchedCfg := writeTempConfigFile(t, symRoot, "inc/rel-matched.cfg", "[syminc]\n\trelFileRealDir = 1\n")

	realDotCfg := writeTempConfigFile(t, realDotfiles, "config",
		"[includeIf \"gitdir:"+canonGitSlash+"\"]\n\tpath = "+filepath.ToSlash(filepath.Join(symRoot, "inc/canon-gitdir.cfg"))+"\n"+
			"[includeIf \"worktree:"+canonWtSlash+"\"]\n\tpath = "+filepath.ToSlash(filepath.Join(symRoot, "inc/canon-wt.cfg"))+"\n"+
			"[includeIf \"gitdir:~/projects/**\"]\n\tpath = "+filepath.ToSlash(filepath.Join(symRoot, "inc/tilde-home.cfg"))+"\n"+
			"[includeIf \"gitdir:./rel-repo/\"]\n\tpath = "+filepath.ToSlash(relMatchedCfg)+"\n",
	)
	xdgGitDir := filepath.Join(realHome, ".config", "git")
	if err := os.MkdirAll(xdgGitDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(xdgGitDir): %v", err)
	}
	if err := os.Symlink(realDotCfg, filepath.Join(xdgGitDir, "config")); err != nil {
		t.Fatalf("Symlink(xdg config): %v", err)
	}
	_ = writeTempConfigFile(t, realGitDir, "config", "[core]\n\trepositoryformatversion = 0\n")
	_ = writeTempConfigFile(t, dotRepoGit, "config", "[core]\n\trepositoryformatversion = 0\n")

	symEnv := host.NewEnvironment(host.EnvironmentOptions{
		HomeDir: opt.Of(linkHome),
	})
	symProf := file.LikeGitProfile(file.LikeGitOptions{Environment: symEnv})

	symView, err := file.LoadRepositoryView(ctx, symProf, file.RepositorySourceOptions{
		CommonDir:    linkGitDir,
		GitDir:       linkGitDir,
		WorktreeRoot: linkRepo,
	})
	if err != nil {
		t.Fatalf("LoadRepositoryView(symlinked paths): %v", err)
	}
	for _, wantKey := range []string{"syminc.canonGitdir", "syminc.canonWorktree", "syminc.tildeHome"} {
		k, _ := config.ParseKey(wantKey)
		if _, ok, _, err := symView.Get(k, config.SelectAllValues()); err != nil || !ok {
			t.Fatalf("symView missing %s (ok=%v, err=%v)", wantKey, ok, err)
		}
	}

	linkDotRepo := filepath.Join(symRoot, "alias-dot-repo")
	if err := os.Symlink(dotRepo, linkDotRepo); err != nil {
		t.Fatalf("Symlink(linkDotRepo): %v", err)
	}
	dotView, err := file.LoadRepositoryView(ctx, symProf, file.RepositorySourceOptions{
		CommonDir:    filepath.Join(linkDotRepo, ".git"),
		GitDir:       filepath.Join(linkDotRepo, ".git"),
		WorktreeRoot: linkDotRepo,
	})
	if err != nil {
		t.Fatalf("LoadRepositoryView(dotRepo): %v", err)
	}
	if _, ok, _, err := dotView.Get(config.MustNewKey("syminc", "", "relFileRealDir"), config.SelectAllValues()); err != nil || !ok {
		t.Fatalf("dotView missing syminc.relFileRealDir from symlinked including config (ok=%v, err=%v)", ok, err)
	}

	// 4. LoadProtectedView includes protected ExtraSources (and ignores local ExtraSources) in both LikeGit and Isolated modes.
	protExtra, err := config.Parse(
		[]byte("[safe]\n\tdirectory = /srv/repo\n"),
		config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindValue, Name: "extra-global"},
	)
	if err != nil {
		t.Fatalf("config.Parse(protExtra): %v", err)
	}
	unprotExtra, err := config.Parse(
		[]byte("[safe]\n\tdirectory = *\n"),
		config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: filepath.Join(gitDir, "config")},
	)
	if err != nil {
		t.Fatalf("config.Parse(unprotExtra): %v", err)
	}
	lgWithExtra := file.LikeGitProfile(file.LikeGitOptions{
		Environment:  hostEnv,
		ExtraSources: []config.Source{protExtra, unprotExtra},
	})
	lgProtView, err := file.LoadProtectedView(ctx, lgWithExtra)
	if err != nil {
		t.Fatalf("LoadProtectedView(LikeGit): %v", err)
	}
	if entry, ok, _, err := lgProtView.Get(config.MustNewKey("safe", "", "directory"), config.SelectAllValues()); err != nil || !ok || entry.Value != "/srv/repo" {
		t.Fatalf("lgProtView safe.directory = (%+v, %v, %v), want /srv/repo", entry, ok, err)
	}

	isoWithExtra := file.IsolatedProfile(file.IsolatedOptions{
		ExtraSources: []config.Source{protExtra, unprotExtra},
	})
	isoProtView, err := file.LoadProtectedView(ctx, isoWithExtra)
	if err != nil {
		t.Fatalf("LoadProtectedView(Isolated): %v", err)
	}
	if entry, ok, _, err := isoProtView.Get(config.MustNewKey("safe", "", "directory"), config.SelectAllValues()); err != nil || !ok || entry.Value != "/srv/repo" {
		t.Fatalf("isoProtView safe.directory = (%+v, %v, %v), want /srv/repo", entry, ok, err)
	}

	// 5. Nil context panics with config/file: prefix across LoadAmbientSources, LoadProtectedView, LoadRepositoryView.
	for _, fn := range []func(){
		func() { var nilCtx context.Context; _, _ = file.LoadAmbientSources(nilCtx, hostEnv, "") },
		func() { var nilCtx context.Context; _, _ = file.LoadProtectedView(nilCtx, iso) },
		func() {
			var nilCtx context.Context
			_, _ = file.LoadRepositoryView(nilCtx, iso, file.RepositorySourceOptions{})
		},
	} {
		var msg string
		func() {
			defer func() {
				if r := recover(); r != nil {
					msg = fmt.Sprint(r)
				}
			}()
			fn()
		}()
		if !strings.HasPrefix(msg, "config/file:") {
			t.Fatalf("nil context panic = %q, want config/file: prefix", msg)
		}
	}
}

func TestLoadRepositoryViewWorktreeConfigModeAcrossNonDiskSources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	localNoWT, err := config.Parse([]byte("[core]\n\tbare = false\n[user]\n\tname = Local\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindValue,
		Name:  "mem:local",
	})
	if err != nil {
		t.Fatal(err)
	}
	localWithWT, err := config.Parse([]byte("[extensions]\n\tworktreeConfig = true\n[user]\n\tname = Local\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindValue,
		Name:  "mem:local",
	})
	if err != nil {
		t.Fatal(err)
	}
	wtSrc, err := config.Parse([]byte("[user]\n\tname = WorktreeOverride\n"), config.Origin{
		Scope: config.ScopeWorktree,
		Kind:  config.OriginKindValue,
		Name:  "mem:worktree",
	})
	if err != nil {
		t.Fatal(err)
	}

	prof := file.IsolatedProfile(file.IsolatedOptions{
		Clock: func() time.Time { return time.Unix(1700000000, 0).UTC() },
	})
	userNameKey := config.MustNewKey("user", "", "name")

	// 1. WorktreeConfigAuto with extensions.worktreeConfig unset excludes ScopeWorktree ExtraSources.
	vAutoOff, err := file.LoadRepositoryView(ctx, prof, file.RepositorySourceOptions{
		WorktreeConfig: file.WorktreeConfigAuto,
		ExtraSources:   []config.Source{localNoWT, wtSrc},
	})
	if err != nil {
		t.Fatalf("LoadRepositoryView(Auto off): %v", err)
	}
	if ent, ok, _, _ := config.LookupEffective(*vAutoOff, userNameKey, config.SelectAllValues()); !ok || ent.Value != "Local" {
		t.Fatalf("Auto off user.name = (%+v, %v), want Local", ent, ok)
	}

	// 2. WorktreeConfigAuto with extensions.worktreeConfig=true in MemStore includes ScopeWorktree.
	mem, err := config.NewMemStore(localWithWT, wtSrc)
	if err != nil {
		t.Fatal(err)
	}
	vAutoOn, err := file.LoadRepositoryView(ctx, prof, file.RepositorySourceOptions{
		SourceLoader:   mem,
		WorktreeConfig: file.WorktreeConfigAuto,
	})
	if err != nil {
		t.Fatalf("LoadRepositoryView(Auto on via MemStore): %v", err)
	}
	if ent, ok, _, _ := config.LookupEffective(*vAutoOn, userNameKey, config.SelectAllValues()); !ok || ent.Value != "WorktreeOverride" {
		t.Fatalf("Auto on user.name = (%+v, %v), want WorktreeOverride", ent, ok)
	}

	// 3. WorktreeConfigDisabled excludes ScopeWorktree even when extensions.worktreeConfig=true.
	vDisabled, err := file.LoadRepositoryView(ctx, prof, file.RepositorySourceOptions{
		SourceLoader:   mem,
		WorktreeConfig: file.WorktreeConfigDisabled,
	})
	if err != nil {
		t.Fatalf("LoadRepositoryView(Disabled): %v", err)
	}
	if ent, ok, _, _ := config.LookupEffective(*vDisabled, userNameKey, config.SelectAllValues()); !ok || ent.Value != "Local" {
		t.Fatalf("Disabled user.name = (%+v, %v), want Local", ent, ok)
	}

	// 4. Isolated HostFileReaderForRepo refuses paths outside repo roots.
	hfr := prof.HostFileReaderForRepo(t.TempDir(), "")
	if _, _, hErr := hfr.ReadHostFile(ctx, "/etc/passwd"); !errors.Is(hErr, filetree.ErrOutsideRoot) {
		t.Fatalf("Isolated HostFileReaderForRepo(/etc/passwd) = %v, want ErrOutsideRoot", hErr)
	}
}

func TestProfileImmutabilityAndIsolationProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-isolated-profile",
		"REQ-config-isolated-reads",
		"REQ-host-immutable",
	)

	rapid.Check(t, func(rt *rapid.T) {
		userName := rapid.StringMatching(`[A-Za-z][A-Za-z ]{0,15}`).Draw(rt, "userName")
		email := rapid.StringMatching(`[a-z]{1,8}@example\.com`).Draw(rt, "email")
		cfgVal := rapid.StringMatching(`[a-z0-9_-]{1,12}`).Draw(rt, "cfgVal")

		ident := object.Identity{Name: userName, Email: email}
		src, err := config.NewValueSource(config.ScopeLocal, "prop", config.Entry{
			Key:   config.MustNewKey("tier", "", "val"),
			Value: cfgVal,
		})
		if err != nil {
			rt.Fatalf("NewValueSource: %v", err)
		}
		extra := []config.Source{src}

		iso := file.IsolatedProfile(file.IsolatedOptions{
			DefaultIdentity: opt.Of(ident),
			ExtraSources:    extra,
		})

		// Mutate caller-owned inputs after construction.
		ident.Name = "mutated-name"
		ident.Email = "mutated@example.com"
		extra[0].Entries[0].Value = "mutated-val"

		gotIdent, ok := iso.DefaultIdentity()
		if !ok || gotIdent.Name != userName || gotIdent.Email != email {
			rt.Fatalf("DefaultIdentity mutated: got (%+v, %v), want (%q, %q)", gotIdent, ok, userName, email)
		}
		if _, err := iso.ProgramRunner().RunProgram(context.Background(), host.ProgramRequest{
			Program: "git",
			Role:    host.RoleHook,
		}); !errors.Is(err, host.ErrProgramRefused) {
			rt.Fatalf("IsolatedProfile ProgramRunner err = %v, want ErrProgramRefused", err)
		}
		pidOpts := iso.PIDLockOptions()
		if pidOpts.PID != 0 || pidOpts.IsProcessAlive != nil {
			rt.Fatalf("IsolatedProfile PIDLockOptions = %+v, want zero", pidOpts)
		}

		view, err := file.LoadRepositoryView(context.Background(), iso, file.RepositorySourceOptions{})
		if err != nil {
			rt.Fatalf("LoadRepositoryView: %v", err)
		}
		entry, found, _, err := view.Get(config.MustNewKey("tier", "", "val"), config.SelectAllValues())
		if err != nil || !found || entry.Value != cfgVal {
			rt.Fatalf("view tier.val = (%+v, %v, %v), want %q", entry, found, err, cfgVal)
		}
	})
}

func TestLikeGitLoadRepositoryViewAmbientFallbackWithLocalSourceLoader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmpDir := t.TempDir()
	sysPath := filepath.Join(tmpDir, "sys.cfg")
	glbPath := filepath.Join(tmpDir, "home", ".gitconfig")
	if err := os.MkdirAll(filepath.Dir(glbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sysPath, []byte("[user]\n\tname = SysUser\n[app]\n\tsys = yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(glbPath, []byte("[user]\n\temail = global@example.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_ = file.DefaultIsolatedOptions()
	lgOpts := file.DefaultLikeGitOptions()
	lgOpts.Environment = host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"HOME": filepath.Join(tmpDir, "home")},
	})
	lgOpts.SystemConfigPath = sysPath
	lgProf := file.LikeGitProfile(lgOpts)

	// Local-only MemStore (`ScopeSystem` and `ScopeGlobal` absent) falls back to ambient system + global sources!
	mem, err := config.NewMemStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Edit(ctx, config.ScopeLocal, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustNewKey("core", "", "bare"),
		Value: "true",
	}); err != nil {
		t.Fatal(err)
	}
	view, err := file.LoadRepositoryView(ctx, lgProf, file.RepositorySourceOptions{
		SourceLoader: mem,
	})
	if err != nil {
		t.Fatalf("LoadRepositoryView(LikeGit + local MemStore): %v", err)
	}
	sysEnt, hasSys, _, _ := view.Get(config.MustNewKey("app", "", "sys"), config.SelectAllValues())
	glbEnt, hasGlb, _, _ := view.Get(config.MustNewKey("user", "", "email"), config.SelectAllValues())
	locEnt, hasLoc, _, _ := view.Get(config.MustNewKey("core", "", "bare"), config.SelectAllValues())
	if !hasSys || sysEnt.Value != "yes" || !hasGlb || glbEnt.Value != "global@example.com" || !hasLoc || locEnt.Value != "true" {
		t.Fatalf("LikeGit + local MemStore view = (sys=%v:%q, glb=%v:%q, loc=%v:%q)", hasSys, sysEnt.Value, hasGlb, glbEnt.Value, hasLoc, locEnt.Value)
	}

	if file.GitDirHEADBranch("") != nil {
		t.Fatal("GitDirHEADBranch(\"\") must return nil")
	}
	headDir := filepath.Join(tmpDir, "head-probe")
	if err := os.MkdirAll(headDir, 0o755); err != nil {
		t.Fatal(err)
	}
	readBranch := file.GitDirHEADBranch(headDir)
	if br, ok := readBranch(); ok || br != "" {
		t.Fatalf("missing HEAD = (%q, %v), want (\"\", false)", br, ok)
	}
	if err := os.WriteFile(filepath.Join(headDir, "HEAD"), []byte("ref: refs/heads/topic/sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if br, ok := readBranch(); !ok || br != "topic/sub" {
		t.Fatalf("symbolic HEAD = (%q, %v), want (\"topic/sub\", true)", br, ok)
	}
	if err := os.WriteFile(filepath.Join(headDir, "HEAD"), []byte("0123456789012345678901234567890123456789\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if br, ok := readBranch(); ok || br != "" {
		t.Fatalf("detached HEAD = (%q, %v), want (\"\", false)", br, ok)
	}
}
