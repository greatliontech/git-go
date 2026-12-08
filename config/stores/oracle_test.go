//go:build gitgo_oracle

package stores_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestConfigStoresOracleNativeInteroperation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-directory-sources",
		"REQ-config-global-order",
		"REQ-config-system-selection",
		"REQ-config-native-read",
		"REQ-config-like-git-reads",
		"REQ-config-like-git-includes",
		"REQ-host-like-git-variables",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	root := t.TempDir()
	homeDir := filepath.Join(root, "home")
	xdgDir := filepath.Join(root, "xdg")
	sysPath := writeConfigFile(t, root, "etc/gitconfig", "[tier]\n\torder = system\n\tfromSystem = true\n")
	globalPath := writeConfigFile(t, homeDir, ".gitconfig", "[tier]\n\torder = global\n\tfromGlobal = true\n")

	repoDir := filepath.Join(root, "repo")
	h.Run(ctx, root, "init", repoDir)
	gitDir := filepath.Join(repoDir, ".git")

	incFile := writeConfigFile(t, root, "shared/inc.cfg", "[tier]\n\tfromInclude = included\n")
	h.Run(ctx, repoDir, "config", "--local", "tier.order", "local")
	h.Run(ctx, repoDir, "config", "--local", "include.path", filepath.ToSlash(incFile))

	envVars := map[string]string{
		"HOME":                homeDir,
		"XDG_CONFIG_HOME":     xdgDir,
		"GIT_CONFIG_NOSYSTEM": "0",
		"GIT_CONFIG_SYSTEM":   sysPath,
		"GIT_CONFIG_GLOBAL":   globalPath,
	}

	hostEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env:     envVars,
		HomeDir: opt.Of(homeDir),
	})
	profile := cfgfile.LikeGitProfile(cfgfile.LikeGitOptions{
		Environment: hostEnv,
	})

	view, err := cfgfile.LoadRepositoryView(ctx, profile, cfgfile.RepositorySourceOptions{
		CommonDir:    gitDir,
		GitDir:       gitDir,
		WorktreeRoot: repoDir,
	})
	if err != nil {
		t.Fatalf("LoadRepositoryView: %v", err)
	}

	// Compare with native `git config --get-regexp ^tier\. --show-origin --show-scope --includes`
	// under the same environment.
	gitOut := strings.TrimSpace(string(h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		ExtraEnv: envVars,
		Args: []string{
			"--git-dir", gitDir,
			"config", "--show-origin", "--show-scope", "--includes", "--get-regexp", `^tier\.`,
		},
	})))
	gitLines := strings.Split(gitOut, "\n")

	entries, skips := view.Entries()
	if len(skips) != 0 {
		t.Fatalf("unexpected skips: %+v", skips)
	}
	var tierEntries []string
	for _, e := range entries {
		if e.Key.Section() == "tier" {
			orig := e.Origin.Name
			if e.Origin.Kind != config.OriginKindUnknown {
				orig = e.Origin.Kind.String() + ":" + filepath.ToSlash(e.Origin.Name)
			}
			tierEntries = append(tierEntries, e.Origin.Scope.String()+"\t"+orig+"\t"+e.Key.String()+" "+e.Value)
		}
	}
	if len(tierEntries) != len(gitLines) {
		t.Fatalf("tierEntries len = %d, gitLines len = %d\ngitOut:\n%s", len(tierEntries), len(gitLines), gitOut)
	}
	for i, want := range tierEntries {
		if gitLines[i] != want {
			t.Fatalf("entry[%d] = %q, git line = %q", i, want, gitLines[i])
		}
	}

	// Verify symlinked HOME + symlinked repo + symlinked global config file match
	// native git for gitdir:~/, canonical gitdir:/worktree:, and gitdir:./ conditions.
	realHome := filepath.Join(root, "sym", "real-home")
	linkHome := filepath.Join(root, "sym", "link-home")
	dotfilesDir := filepath.Join(root, "sym", "dotfiles")
	realProj := filepath.Join(realHome, "work", "proj")
	dotSiblingRepo := filepath.Join(dotfilesDir, "subrepo")
	if err := os.MkdirAll(filepath.Dir(realProj), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.MkdirAll(dotfilesDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatalf("Symlink(linkHome): %v", err)
	}
	h.Run(ctx, root, "init", realProj)
	h.Run(ctx, root, "init", dotSiblingRepo)
	linkProj := filepath.Join(root, "sym", "alias-proj")
	if err := os.Symlink(realProj, linkProj); err != nil {
		t.Fatalf("Symlink(linkProj): %v", err)
	}

	canonRealProjGit := filepath.ToSlash(fsio.CanonicalizeBestEffort(filepath.Join(realProj, ".git")))
	canonRealProjWT := filepath.ToSlash(fsio.CanonicalizeBestEffort(realProj))
	incTilde := writeConfigFile(t, root, "sym/inc-tilde.cfg", "[symtier]\n\ttilde = yes\n")
	incCanonGit := writeConfigFile(t, root, "sym/inc-git.cfg", "[symtier]\n\tgitdir = yes\n")
	incCanonWT := writeConfigFile(t, root, "sym/inc-wt.cfg", "[symtier]\n\tworktree = yes\n")
	incRel := writeConfigFile(t, root, "sym/inc-rel.cfg", "[symtier]\n\trel = yes\n")

	realGlobalCfg := writeConfigFile(t, dotfilesDir, "gitconfig",
		"[includeIf \"gitdir:~/work/**\"]\n\tpath = "+filepath.ToSlash(incTilde)+"\n"+
			"[includeIf \"gitdir:"+canonRealProjGit+"\"]\n\tpath = "+filepath.ToSlash(incCanonGit)+"\n"+
			"[includeIf \"worktree:"+canonRealProjWT+"\"]\n\tpath = "+filepath.ToSlash(incCanonWT)+"\n"+
			"[includeIf \"gitdir:./subrepo/\"]\n\tpath = "+filepath.ToSlash(incRel)+"\n",
	)
	linkGlobalCfg := filepath.Join(linkHome, ".gitconfig")
	if err := os.Symlink(realGlobalCfg, linkGlobalCfg); err != nil {
		t.Fatalf("Symlink(linkGlobalCfg): %v", err)
	}

	symEnvVars := map[string]string{
		"HOME":                linkHome,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   linkGlobalCfg,
	}
	symProf := cfgfile.LikeGitProfile(cfgfile.LikeGitOptions{
		Environment: host.NewEnvironment(host.EnvironmentOptions{
			Env:     symEnvVars,
			HomeDir: opt.Of(linkHome),
		}),
	})

	for _, tc := range []struct {
		name string
		wt   string
	}{
		{"symlinked-proj", linkProj},
		{"dotfile-sibling", dotSiblingRepo},
	} {
		gd := filepath.Join(tc.wt, ".git")
		gotView, err := cfgfile.LoadRepositoryView(ctx, symProf, cfgfile.RepositorySourceOptions{
			CommonDir:    gd,
			GitDir:       gd,
			WorktreeRoot: tc.wt,
		})
		if err != nil {
			t.Fatalf("%s LoadRepositoryView: %v", tc.name, err)
		}
		nativeSym := strings.TrimSpace(string(h.RunWith(ctx, testoracle.RunRequest{
			Dir:      tc.wt,
			ExtraEnv: symEnvVars,
			Args:     []string{"config", "--includes", "--get-regexp", `^symtier\.`},
		})))
		var gotSymLines []string
		eList, _ := gotView.Entries()
		for _, e := range eList {
			if e.Key.Section() == "symtier" {
				gotSymLines = append(gotSymLines, e.Key.String()+" "+e.Value)
			}
		}
		gotJoined := strings.Join(gotSymLines, "\n")
		if gotJoined != nativeSym {
			t.Fatalf("%s symtier mismatch:\ngot:\n%s\nwant native:\n%s", tc.name, gotJoined, nativeSym)
		}
	}
}

func runDiscoverWithTranslatedOptions(
	t *testing.T,
	ctx context.Context,
	startDir string,
	envVars map[string]string,
	globalCfgPath string,
) (gitdir.Layout, error) {
	t.Helper()
	vars := make(map[string]string, len(envVars)+2)
	for k, v := range envVars {
		vars[k] = v
	}
	vars["GIT_CONFIG_NOSYSTEM"] = "1"
	if globalCfgPath != "" {
		vars["GIT_CONFIG_GLOBAL"] = globalCfgPath
	} else {
		vars["GIT_CONFIG_GLOBAL"] = filepath.Join(t.TempDir(), "absent.gitconfig")
	}

	euid := uint32(os.Geteuid())
	hostEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env:          vars,
		WorkingDir:   startDir,
		EffectiveUID: opt.Of(euid),
		FileOwnerUID: func(p string) (uint32, bool, error) {
			if _, sErr := os.Lstat(p); sErr != nil {
				return 0, false, sErr
			}
			return euid, true, nil
		},
		Lstat: func(_ context.Context, p string) (os.FileInfo, error) {
			return os.Lstat(p)
		},
		Readlink: func(_ context.Context, p string) (string, error) {
			return os.Readlink(p)
		},
		EvalSymlinks: func(_ context.Context, p string) (string, error) {
			return filepath.EvalSymlinks(p)
		},
	})
	prof := cfgfile.LikeGitProfile(cfgfile.LikeGitOptions{Environment: hostEnv})
	protView, err := cfgfile.LoadProtectedView(ctx, prof)
	if err != nil {
		return gitdir.Layout{}, err
	}
	discOpts, err := cfgstores.TranslateDiscoverOptions(ctx, hostEnv, protView)
	if err != nil {
		return gitdir.Layout{}, err
	}
	return gitdir.Discover(ctx, startDir, discOpts)
}

func TestOracleDiscoverTrustAndCeilingConformance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-ceiling-environment",
		"REQ-repository-directory-ownership",
		"REQ-repository-directory-safe-directory",
		"REQ-repository-directory-safe-bare",
		"REQ-repository-directory-safe-bare-invalid",
		"REQ-repository-directory-path-inputs",
		"REQ-repository-directory-filesystem-stop",
		"REQ-repository-directory-implicit-worktree",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	rawRoot := t.TempDir()
	root, err := filepath.EvalSymlinks(rawRoot)
	if err != nil {
		t.Fatal(err)
	}

	realRepo := filepath.Join(root, "real", "repo")
	h.Run(ctx, root, "init", realRepo)
	realSub := filepath.Join(realRepo, "sub", "leaf")
	if err := os.MkdirAll(realSub, 0o755); err != nil {
		t.Fatal(err)
	}
	linkRepo := filepath.Join(root, "link-repo")
	if err := os.Symlink(realRepo, linkRepo); err != nil {
		t.Fatal(err)
	}

	// 1. GIT_CEILING_DIRECTORIES: canonicalized before empty item, literal after empty item.
	for _, tc := range []struct {
		name      string
		ceilValue string
		wantFound bool
	}{
		{
			name:      "canonicalized_symlink_before_empty_stops_walk",
			ceilValue: linkRepo,
			wantFound: false,
		},
		{
			name:      "literal_symlink_after_empty_does_not_match_canonical_cwd",
			ceilValue: string(os.PathListSeparator) + linkRepo,
			wantFound: true,
		},
		{
			name:      "literal_canonical_path_after_empty_stops_walk",
			ceilValue: string(os.PathListSeparator) + realRepo,
			wantFound: false,
		},
		{
			name:      "literal_dotdot_after_empty_is_not_collapsed_and_does_not_stop_walk",
			ceilValue: string(os.PathListSeparator) + filepath.Join(realRepo, "nonexistent_or_symlink") + string(filepath.Separator) + "..",
			wantFound: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extra := map[string]string{"GIT_CEILING_DIRECTORIES": tc.ceilValue}
			_, _, gitErr := h.Execute(ctx, testoracle.RunRequest{
				Dir:      realSub,
				ExtraEnv: extra,
				Args:     []string{"rev-parse", "--git-dir"},
			})
			layout, libErr := runDiscoverWithTranslatedOptions(t, ctx, realSub, extra, "")
			if tc.wantFound {
				if gitErr != nil || libErr != nil {
					t.Fatalf("expected discovery success, got gitErr=%v libErr=%v", gitErr, libErr)
				}
				if layout.WorktreeRoot != realRepo {
					t.Fatalf("WorktreeRoot = %q, want %q", layout.WorktreeRoot, realRepo)
				}
			} else {
				if gitErr == nil || !errors.Is(libErr, repository.ErrNoRepository) {
					t.Fatalf("expected ceiling stop, got gitErr=%v libErr=%v", gitErr, libErr)
				}
			}
		})
	}

	// 1b. Explicit-empty GIT_DIR="" and GIT_OBJECT_DIRECTORY="" fail discovery inside realSub matching native git!
	for _, envKey := range []string{"GIT_DIR", "GIT_OBJECT_DIRECTORY"} {
		t.Run("explicit_empty_"+envKey, func(t *testing.T) {
			extra := map[string]string{envKey: ""}
			_, _, gitErr := h.Execute(ctx, testoracle.RunRequest{
				Dir:      realSub,
				ExtraEnv: extra,
				Args:     []string{"rev-parse", "--git-dir"},
			})
			_, libErr := runDiscoverWithTranslatedOptions(t, ctx, realSub, extra, "")
			if gitErr == nil || !errors.Is(libErr, repository.ErrNoRepository) {
				t.Fatalf("explicit empty %s: gitErr=%v libErr=%v, want both failing (ErrNoRepository)", envKey, gitErr, libErr)
			}
		})
	}

	// 2. Ownership refusal (GIT_TEST_ASSUME_DIFFERENT_OWNER=1) + safe.directory (*, reset "", ., <dir>/*).
	parentAllow := filepath.ToSlash(filepath.Join(root, "real")) + "/*"
	for _, tc := range []struct {
		name      string
		startDir  string
		cfgBody   string
		wantAllow bool
	}{
		{
			name:      "untrusted_without_safe_directory",
			startDir:  realSub,
			cfgBody:   "",
			wantAllow: false,
		},
		{
			name:      "wildcard_allows_all",
			startDir:  realSub,
			cfgBody:   "[safe]\n\tdirectory = *\n",
			wantAllow: true,
		},
		{
			name:      "empty_entry_resets_prior_wildcard",
			startDir:  realSub,
			cfgBody:   "[safe]\n\tdirectory = *\n\tdirectory =\n",
			wantAllow: false,
		},
		{
			name:      "dot_allows_starting_at_repo_root",
			startDir:  realRepo,
			cfgBody:   "[safe]\n\tdirectory = .\n",
			wantAllow: true,
		},
		{
			name:      "dot_rejects_nested_subdirectory_start",
			startDir:  realSub,
			cfgBody:   "[safe]\n\tdirectory = .\n",
			wantAllow: false,
		},
		{
			name:      "prefix_glob_allows_descendant_repo",
			startDir:  realSub,
			cfgBody:   "[safe]\n\tdirectory = " + parentAllow + "\n",
			wantAllow: true,
		},
	} {
		t.Run("ownership_"+tc.name, func(t *testing.T) {
			cfgPath := writeConfigFile(t, t.TempDir(), "global.cfg", tc.cfgBody)
			extra := map[string]string{
				"GIT_TEST_ASSUME_DIFFERENT_OWNER": "1",
				"GIT_CONFIG_GLOBAL":               cfgPath,
			}
			_, stderr, gitErr := h.Execute(ctx, testoracle.RunRequest{
				Dir:      tc.startDir,
				ExtraEnv: extra,
				Args:     []string{"rev-parse", "--git-dir"},
			})
			_, libErr := runDiscoverWithTranslatedOptions(t, ctx, tc.startDir, extra, cfgPath)
			if tc.wantAllow {
				if gitErr != nil || libErr != nil {
					t.Fatalf("expected ownership allow: gitErr=%v (stderr=%q) libErr=%v", gitErr, stderr, libErr)
				}
			} else {
				if gitErr == nil || !errors.Is(libErr, host.ErrUntrusted) {
					t.Fatalf("expected untrusted refusal: gitErr=%v (stderr=%q) libErr=%v", gitErr, stderr, libErr)
				}
			}
		})
	}

	// 3. safe.bareRepository = explicit vs all vs invalid.
	bareRepo := filepath.Join(root, "standalone.git")
	h.Run(ctx, root, "init", "--bare", bareRepo)

	explicitCfg := writeConfigFile(t, root, "cfg/explicit.cfg", "[safe]\n\tbareRepository = explicit\n")
	allCfg := writeConfigFile(t, root, "cfg/all.cfg", "[safe]\n\tbareRepository = all\n")
	invalidCfg := writeConfigFile(t, root, "cfg/invalid.cfg", "[safe]\n\tbareRepository = bogus\n")

	// In-place inside bareRepo under explicit -> refused in both.
	if _, _, gitErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:      bareRepo,
		ExtraEnv: map[string]string{"GIT_CONFIG_GLOBAL": explicitCfg},
		Args:     []string{"rev-parse", "--git-dir"},
	}); gitErr == nil {
		t.Fatal("expected native git to refuse in-place bare repo under safe.bareRepository=explicit")
	}
	if _, libErr := runDiscoverWithTranslatedOptions(t, ctx, bareRepo, nil, explicitCfg); !errors.Is(libErr, host.ErrUntrusted) {
		t.Fatalf("Discover(bare, explicit) = %v, want ErrUntrusted", libErr)
	}

	// Explicit GIT_DIR=bareRepo under explicit -> allowed in both.
	if _, _, gitErr := h.Execute(ctx, testoracle.RunRequest{
		Dir: bareRepo,
		ExtraEnv: map[string]string{
			"GIT_CONFIG_GLOBAL": explicitCfg,
			"GIT_DIR":           bareRepo,
		},
		Args: []string{"rev-parse", "--git-dir"},
	}); gitErr != nil {
		t.Fatalf("expected explicit GIT_DIR to succeed under safe.bareRepository=explicit: %v", gitErr)
	}
	if _, libErr := runDiscoverWithTranslatedOptions(t, ctx, bareRepo, map[string]string{"GIT_DIR": bareRepo}, explicitCfg); libErr != nil {
		t.Fatalf("Discover(GIT_DIR, explicit) = %v, want nil", libErr)
	}

	// In-place inside realRepo/.git (last component `.git`) under explicit -> allowed in both.
	dotGitDir := filepath.Join(realRepo, ".git")
	if _, _, gitErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:      dotGitDir,
		ExtraEnv: map[string]string{"GIT_CONFIG_GLOBAL": explicitCfg},
		Args:     []string{"rev-parse", "--git-dir"},
	}); gitErr != nil {
		t.Fatalf("expected .git dir to succeed under safe.bareRepository=explicit: %v", gitErr)
	}
	if _, libErr := runDiscoverWithTranslatedOptions(t, ctx, dotGitDir, nil, explicitCfg); libErr != nil {
		t.Fatalf("Discover(.git, explicit) = %v, want nil", libErr)
	}

	// In-place inside bareRepo under all -> allowed in both.
	if _, _, gitErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:      bareRepo,
		ExtraEnv: map[string]string{"GIT_CONFIG_GLOBAL": allCfg},
		Args:     []string{"rev-parse", "--git-dir"},
	}); gitErr != nil {
		t.Fatalf("expected safe.bareRepository=all to allow bareRepo: %v", gitErr)
	}
	if _, libErr := runDiscoverWithTranslatedOptions(t, ctx, bareRepo, nil, allCfg); libErr != nil {
		t.Fatalf("Discover(bare, all) = %v, want nil", libErr)
	}

	// Invalid safe.bareRepository fails on in-place bare candidate, but not on normal worktree discovery!
	if _, _, gitErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:      bareRepo,
		ExtraEnv: map[string]string{"GIT_CONFIG_GLOBAL": invalidCfg},
		Args:     []string{"rev-parse", "--git-dir"},
	}); gitErr == nil {
		t.Fatal("expected invalid safe.bareRepository to fail native git on bare repo")
	}
	if _, libErr := runDiscoverWithTranslatedOptions(t, ctx, bareRepo, nil, invalidCfg); !errors.Is(libErr, config.ErrInvalidConfig) {
		t.Fatalf("Discover(bare, invalidCfg) = %v, want ErrInvalidConfig", libErr)
	}
	if _, libErr := runDiscoverWithTranslatedOptions(t, ctx, realRepo, nil, invalidCfg); libErr != nil {
		t.Fatalf("Discover(worktree, invalidCfg) = %v, want nil when not bare", libErr)
	}
}

func TestOracleTranslateInitOptionsAndRefTransactionHookConformance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-defaults",
		"REQ-repository-directory-create-default-config",
		"REQ-repository-directory-create-default-invalid",
		"REQ-repository-directory-create-submodule-config",
		"REQ-repository-durability-translation",
		"REQ-repository-ref-hook",
		"REQ-repository-ref-hook-refusal",
		"REQ-repository-ref-hook-once",
		"REQ-repository-ref-hook-native-units",
		"REQ-repository-ref-hook-permission",
		"REQ-repository-admission-translation",
		"REQ-repository-admission-native",
		"REQ-repository-admission-evidence",
		"REQ-repository-no-memory-safety",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	rawRoot := t.TempDir()
	root, err := filepath.EvalSymlinks(rawRoot)
	if err != nil {
		t.Fatal(err)
	}

	// 1. TranslateInitOptions + gitdir.Init vs native `git init`.
	t.Run("init_defaults_and_submodule_path_config", func(t *testing.T) {
		cfgPath := writeConfigFile(t, root, "init1/global.cfg",
			"[init]\n\tdefaultObjectFormat = sha256\n\tdefaultRefFormat = reftable\n\tdefaultBranch = trunk\n\tdefaultSubmodulePathConfig = true\n"+
				"[core]\n\tfsync = commit,reference\n\tfsyncMethod = fsync\n",
		)
		envMap := map[string]string{
			"GIT_CONFIG_NOSYSTEM": "1",
			"GIT_CONFIG_GLOBAL":   cfgPath,
		}
		gitTarget := filepath.Join(root, "init1", "git-repo")
		libTarget := filepath.Join(root, "init1", "lib-repo")

		h.RunWith(ctx, testoracle.RunRequest{
			Dir:      root,
			ExtraEnv: envMap,
			Args:     []string{"init", gitTarget},
		})

		hostEnv := host.NewEnvironment(host.EnvironmentOptions{Env: envMap})
		prof := cfgfile.LikeGitProfile(cfgfile.LikeGitOptions{Environment: hostEnv})
		protView, err := cfgfile.LoadProtectedView(ctx, prof)
		if err != nil {
			t.Fatal(err)
		}
		initOpts, warnings, err := cfgstores.TranslateInitOptions(ctx, protView, hostEnv, lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{})
		if err != nil || len(warnings) != 0 {
			t.Fatalf("TranslateInitOptions = (warnings=%v, err=%v)", warnings, err)
		}
		repo, err := gitdir.Init(ctx, libTarget, initOpts)
		if err != nil {
			t.Fatalf("gitdir.Init: %v", err)
		}
		_ = gitdir.Close(repo)

		for _, query := range [][]string{
			{"rev-parse", "--show-object-format"},
			{"rev-parse", "--show-ref-format"},
			{"symbolic-ref", "HEAD"},
			{"config", "--get", "extensions.submodulePathConfig"},
		} {
			want := strings.TrimSpace(string(h.Run(ctx, gitTarget, query...)))
			got := strings.TrimSpace(string(h.Run(ctx, libTarget, query...)))
			if got != want {
				t.Fatalf("git %v: got %q, want %q", query, got, want)
			}
		}
		h.Run(ctx, libTarget, "fsck", "--full")
	})

	t.Run("init_unknown_config_warns_and_falls_back_and_experimental_reftable", func(t *testing.T) {
		warnCfg := writeConfigFile(t, root, "init2/warn.cfg",
			"[init]\n\tdefaultObjectFormat = unknown-hash\n\tdefaultRefFormat = unknown-ref\n",
		)
		warnEnv := map[string]string{
			"GIT_CONFIG_NOSYSTEM": "1",
			"GIT_CONFIG_GLOBAL":   warnCfg,
		}
		gitWarnDir := filepath.Join(root, "init2", "git-warn")
		libWarnDir := filepath.Join(root, "init2", "lib-warn")
		_, stderr, gitErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:      root,
			ExtraEnv: warnEnv,
			Args:     []string{"init", gitWarnDir},
		})
		if gitErr != nil || !strings.Contains(string(stderr), "warning:") {
			t.Fatalf("expected native git init warning fallback, got err=%v stderr=%q", gitErr, stderr)
		}

		hostEnv := host.NewEnvironment(host.EnvironmentOptions{Env: warnEnv})
		prof := cfgfile.LikeGitProfile(cfgfile.LikeGitOptions{Environment: hostEnv})
		protView, err := cfgfile.LoadProtectedView(ctx, prof)
		if err != nil {
			t.Fatal(err)
		}
		initOpts, warnings, err := cfgstores.TranslateInitOptions(ctx, protView, hostEnv, lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{})
		if err != nil || len(warnings) != 2 {
			t.Fatalf("TranslateInitOptions(warn) = (warnings=%+v, err=%v), want 2 warnings", warnings, err)
		}
		repo, err := gitdir.Init(ctx, libWarnDir, initOpts)
		if err != nil {
			t.Fatal(err)
		}
		_ = gitdir.Close(repo)

		if got, want := h.RunTrimmed(ctx, libWarnDir, "rev-parse", "--show-object-format"), h.RunTrimmed(ctx, gitWarnDir, "rev-parse", "--show-object-format"); got != want {
			t.Fatalf("object-format = %q, want %q", got, want)
		}
		if got, want := h.RunTrimmed(ctx, libWarnDir, "rev-parse", "--show-ref-format"), h.RunTrimmed(ctx, gitWarnDir, "rev-parse", "--show-ref-format"); got != want {
			t.Fatalf("ref-format = %q, want %q", got, want)
		}

		// feature.experimental=true selects reftable when no init.defaultRefFormat is set.
		expCfg := writeConfigFile(t, root, "init2/exp.cfg", "[feature]\n\texperimental = true\n")
		expEnv := map[string]string{"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": expCfg}
		gitExpDir := filepath.Join(root, "init2", "git-exp")
		h.RunWith(ctx, testoracle.RunRequest{Dir: root, ExtraEnv: expEnv, Args: []string{"init", gitExpDir}})

		expHostEnv := host.NewEnvironment(host.EnvironmentOptions{Env: expEnv})
		expView, err := cfgfile.LoadProtectedView(ctx, cfgfile.LikeGitProfile(cfgfile.LikeGitOptions{Environment: expHostEnv}))
		if err != nil {
			t.Fatal(err)
		}
		expOpts, _, err := cfgstores.TranslateInitOptions(ctx, expView, expHostEnv, lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{})
		if err != nil {
			t.Fatal(err)
		}
		if expOpts.RefBackend.String() != h.RunTrimmed(ctx, gitExpDir, "rev-parse", "--show-ref-format") {
			t.Fatalf("feature.experimental RefBackend = %q, want reftable", expOpts.RefBackend)
		}

		// GIT_DEFAULT_REF_FORMAT validated BEFORE GIT_REFERENCE_BACKEND!
		badEnv := map[string]string{
			"GIT_CONFIG_NOSYSTEM":    "1",
			"GIT_CONFIG_GLOBAL":      expCfg,
			"GIT_DEFAULT_REF_FORMAT": "bogus",
			"GIT_REFERENCE_BACKEND":  "files",
		}
		if _, _, bErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:      root,
			ExtraEnv: badEnv,
			Args:     []string{"init", filepath.Join(root, "init2", "git-bad")},
		}); bErr == nil {
			t.Fatal("expected native git init to reject invalid GIT_DEFAULT_REF_FORMAT even when GIT_REFERENCE_BACKEND=files")
		}
		_, _, libBadErr := cfgstores.TranslateInitOptions(ctx, expView, host.NewEnvironment(host.EnvironmentOptions{Env: badEnv}), lockfile.PIDLockOptions{}, cfgstores.InitFormatOverrides{})
		var unsup *repository.UnsupportedFormatError
		if !errors.As(libBadErr, &unsup) || unsup.Declaration != "GIT_DEFAULT_REF_FORMAT" {
			t.Fatalf("TranslateInitOptions(bad GIT_DEFAULT_REF_FORMAT) = %v, want UnsupportedFormatError(GIT_DEFAULT_REF_FORMAT)", libBadErr)
		}
	})

	// 2. NewRefTransactionHook + policy/{objpolicy,refpolicy} conformance with native `git update-ref`.
	t.Run("reference_transaction_hook_and_admission_policies", func(t *testing.T) {
		sh := testoracle.NewHarness(t)
		gitHookRepo := filepath.Join(root, "hook", "git-repo")
		libHookRepo := filepath.Join(root, "hook", "lib-repo")
		for _, rDir := range []string{gitHookRepo, libHookRepo} {
			sh.Run(ctx, root, "init", "--initial-branch=main", rDir)
			if err := os.WriteFile(filepath.Join(rDir, "f.txt"), []byte("hook-test\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			sh.Run(ctx, rDir, "add", "f.txt")
			sh.Run(ctx, rDir, "commit", "-m", "initial")
		}
		headHex := sh.RunTrimmed(ctx, gitHookRepo, "rev-parse", "HEAD")
		headID, err := object.ParseID(object.SHA1, headHex)
		if err != nil {
			t.Fatal(err)
		}

		hooksDir := filepath.Join(root, "hook", "custom-hooks")
		if err := os.MkdirAll(hooksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		hookScript := filepath.Join(hooksDir, "reference-transaction")
		scriptBody := "#!/bin/sh\n" +
			"printf '=== %s ===\\n' \"$1\" >> \"$HOOK_LOG\"\n" +
			"cat >> \"$HOOK_LOG\"\n" +
			"if [ \"$REJECT_PHASE\" = \"$1\" ]; then\n" +
			"  echo \"rejected at $1\" >&2\n" +
			"  exit 42\n" +
			"fi\n" +
			"if [ -n \"$EXIT_POST\" ] && { [ \"$1\" = \"committed\" ] || [ \"$1\" = \"aborted\" ]; }; then\n" +
			"  exit 7\n" +
			"fi\n" +
			"exit 0\n"
		if err := os.WriteFile(hookScript, []byte(scriptBody), 0o755); err != nil {
			t.Fatal(err)
		}

		gitLogFile := filepath.Join(root, "hook", "git-hook.log")
		libLogFile := filepath.Join(root, "hook", "lib-hook.log")

		// Run native `git update-ref` with EXIT_POST=1 (non-zero exit on `committed` ignored).
		sh.RunWith(ctx, testoracle.RunRequest{
			Dir:     gitHookRepo,
			Configs: map[string]string{"core.hooksPath": hooksDir},
			ExtraEnv: map[string]string{
				"HOOK_LOG":  gitLogFile,
				"EXIT_POST": "1",
			},
			Args: []string{"update-ref", "refs/heads/hooked", headHex},
		})

		// Open libHookRepo using TranslateOpenOptions + ResolveHooksDir + NewRefTransactionHook + objpolicy + refpolicy.
		cfgPath := writeConfigFile(t, root, "hook/local-view.cfg", "[core]\n\thooksPath = "+filepath.ToSlash(hooksDir)+"\n")
		hostEnv := host.NewEnvironment(host.EnvironmentOptions{
			Env: map[string]string{
				"GIT_CONFIG_NOSYSTEM": "1",
				"GIT_CONFIG_GLOBAL":   cfgPath,
			},
			WorkingDir: libHookRepo,
		})
		prof := cfgfile.LikeGitProfile(cfgfile.LikeGitOptions{Environment: hostEnv})
		repoView, err := cfgfile.LoadRepositoryView(ctx, prof, cfgfile.RepositorySourceOptions{
			CommonDir:    filepath.Join(libHookRepo, ".git"),
			GitDir:       filepath.Join(libHookRepo, ".git"),
			WorktreeRoot: libHookRepo,
		})
		if err != nil {
			t.Fatal(err)
		}
		resolvedHooks, err := cfgstores.ResolveHooksDir(ctx, repoView, hostEnv, filepath.Join(libHookRepo, ".git"))
		if err != nil || resolvedHooks != hooksDir {
			t.Fatalf("ResolveHooksDir = (%q, %v), want %q", resolvedHooks, err, hooksDir)
		}

		openWithHookEnv := func(auth host.ProgramAuthorizer, hookEnv []string) *repository.Repository {
			t.Helper()
			openOpts, oErr := cfgstores.TranslateOpenOptions(ctx, repoView, hostEnv, lockfile.PIDLockOptions{})
			if oErr != nil {
				t.Fatal(oErr)
			}
			openOpts.Repository.Object.Validator = objpolicy.GitDefaultOptions()
			refVal := refpolicy.NewValidator(refpolicy.DefaultOptions())
			openOpts.References.Files.Validator = refVal
			openOpts.References.Reftable.Validator = refVal
			openOpts.Repository.TransactionHook = cfgstores.NewRefTransactionHook(
				auth,
				host.ExecProgramRunner(),
				cfgstores.RefTransactionHookOptions{
					Format:     object.SHA1,
					HooksDir:   resolvedHooks,
					WorkingDir: libHookRepo,
					Env:        hookEnv,
				},
			)
			r, oErr := gitdir.Open(ctx, filepath.Join(libHookRepo, ".git"), openOpts)
			if oErr != nil {
				t.Fatalf("gitdir.Open(libHookRepo): %v", oErr)
			}
			return r
		}

		// Denied external program permission fails BEFORE `preparing` without invoking hook!
		deniedRepo := openWithHookEnv(host.DenyAllPrograms(), []string{"PATH=/usr/bin:/bin", "HOOK_LOG=" + libLogFile})
		_, denyErr := deniedRepo.References().Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{
					Name: reference.MustNewName("refs/heads/hooked"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(headID),
				},
			},
		})
		_ = gitdir.Close(deniedRepo)
		if !errors.Is(denyErr, host.ErrProgramRefused) {
			t.Fatalf("Update with DenyAllPrograms = %v, want ErrProgramRefused", denyErr)
		}
		if _, sErr := os.Stat(libLogFile); !errors.Is(sErr, os.ErrNotExist) {
			t.Fatalf("hook should not have executed when ProgramAuthorizer denied permission")
		}

		// Authorized hook run with EXIT_POST=1 matches native `git update-ref` byte-for-byte!
		allowedRepo := openWithHookEnv(
			host.AllowProgramRoles(host.RoleHook),
			[]string{"PATH=/usr/bin:/bin", "HOOK_LOG=" + libLogFile, "EXIT_POST=1"},
		)
		if _, err := allowedRepo.References().Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{
					Name: reference.MustNewName("refs/heads/hooked"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(headID),
				},
			},
		}); err != nil {
			_ = gitdir.Close(allowedRepo)
			t.Fatalf("authorized Update: %v", err)
		}
		_ = gitdir.Close(allowedRepo)

		wantHookLog, err := os.ReadFile(gitLogFile)
		if err != nil {
			t.Fatal(err)
		}
		gotHookLog, err := os.ReadFile(libLogFile)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotHookLog, wantHookLog) {
			t.Fatalf("reference-transaction hook log mismatch:\ngot:\n%s\nwant:\n%s", gotHookLog, wantHookLog)
		}

		// Non-zero exit in `prepared` aborts transaction, runs `aborted`, and leaves ref unchanged in both!
		gitAbortLog := filepath.Join(root, "hook", "git-abort.log")
		libAbortLog := filepath.Join(root, "hook", "lib-abort.log")
		if _, _, gErr := sh.Execute(ctx, testoracle.RunRequest{
			Dir:     gitHookRepo,
			Configs: map[string]string{"core.hooksPath": hooksDir},
			ExtraEnv: map[string]string{
				"HOOK_LOG":     gitAbortLog,
				"REJECT_PHASE": "prepared",
				"EXIT_POST":    "1",
			},
			Args: []string{"update-ref", "refs/heads/rejected", headHex},
		}); gErr == nil {
			t.Fatal("expected native git update-ref to fail when hook exits non-zero in prepared")
		}

		abortRepo := openWithHookEnv(
			host.AllowProgramRoles(host.RoleHook),
			[]string{"PATH=/usr/bin:/bin", "HOOK_LOG=" + libAbortLog, "REJECT_PHASE=prepared", "EXIT_POST=1"},
		)
		_, abortErr := abortRepo.References().Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{
					Name: reference.MustNewName("refs/heads/rejected"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(headID),
				},
			},
		})
		if !errors.Is(abortErr, reference.ErrHookRefused) {
			_ = gitdir.Close(abortRepo)
			t.Fatalf("Update(REJECT_PHASE=prepared) = %v, want ErrHookRefused", abortErr)
		}
		if _, lErr := abortRepo.References().Lookup(ctx, reference.MustNewName("refs/heads/rejected")); !errors.Is(lErr, reference.ErrNotExist) {
			_ = gitdir.Close(abortRepo)
			t.Fatalf("Lookup(refs/heads/rejected) = %v, want ErrNotExist", lErr)
		}
		_ = gitdir.Close(abortRepo)

		wantAbortBytes, err := os.ReadFile(gitAbortLog)
		if err != nil {
			t.Fatal(err)
		}
		gotAbortBytes, err := os.ReadFile(libAbortLog)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotAbortBytes, wantAbortBytes) {
			t.Fatalf("aborted hook log mismatch:\ngot:\n%s\nwant:\n%s", gotAbortBytes, wantAbortBytes)
		}

		// Exercise objpolicy + refpolicy across local commit, pack ingest, and reflog append (`REQ-repository-admission-evidence`).
		admRepo := openWithHookEnv(
			host.AllowProgramRoles(host.RoleHook),
			[]string{"PATH=/usr/bin:/bin", "HOOK_LOG=" + filepath.Join(root, "hook", "adm.log")},
		)
		defer func() { _ = gitdir.Close(admRepo) }()

		// Rejected object (`hasDotgit` tree entry `.git`) fails before persistence and leaves refs untouched.
		goodBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("good\n"))
		if err != nil {
			t.Fatal(err)
		}
		dotGitEntry, err := object.NewEntry(".git", object.ModeRegular, goodBlob)
		if err != nil {
			t.Fatal(err)
		}
		badTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{dotGitEntry})
		if err != nil {
			t.Fatal(err)
		}
		if pErr := admRepo.Objects().Persist(ctx, goodBlob, badTree); !errors.Is(pErr, object.ErrInvalidObject) {
			t.Fatalf("Persist(.git tree) = %v, want ErrInvalidObject", pErr)
		}

		// Valid pack ingestion (from native git pack-objects --stdout) + ref publication + reflog append succeed!
		extraBlobHex := strings.TrimSpace(string(sh.RunStdin(ctx, gitHookRepo, []byte("fetched-pack-payload\n"), "hash-object", "-w", "--stdin")))
		extraBlobID, err := object.ParseID(object.SHA1, extraBlobHex)
		if err != nil {
			t.Fatal(err)
		}
		packBytes := sh.RunStdin(ctx, gitHookRepo, []byte(extraBlobHex+"\n"), "pack-objects", "--stdout")
		if _, err := admRepo.IngestPack(ctx, bytes.NewReader(packBytes), repository.PackIngestOptions{}); err != nil {
			t.Fatalf("IngestPack: %v", err)
		}
		if _, err := admRepo.References().Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{
					Name: reference.MustNewName("refs/tags/fetched-blob"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(extraBlobID),
				},
			},
		}); err != nil {
			t.Fatalf("Update(refs/tags/fetched-blob): %v", err)
		}

		// Rejected reference name (`FOO_UNLISTED_ROOT` rejected by ProfileStrict) leaves existing refs unchanged.
		if _, rErr := admRepo.References().Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{
					Name: reference.MustNewName("UNLISTED_ROOT"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(headID),
				},
				{
					Name: reference.MustNewName("refs/heads/hooked"),
					Old:  reference.ExpectID(headID),
					New:  reference.Delete(),
				},
			},
		}); !errors.Is(rErr, reference.ErrInvalidName) {
			t.Fatalf("Update(UNLISTED_ROOT) = %v, want ErrInvalidName", rErr)
		}
		if val, lErr := admRepo.References().Lookup(ctx, reference.MustNewName("refs/heads/hooked")); lErr != nil || val.TargetID() != headID {
			t.Fatalf("refs/heads/hooked mutated on rejected batch: (%v, %v)", val, lErr)
		}

		// Valid reflog append on refs/heads/hooked + verify native `git fsck --full`.
		sig := object.Identity{
			Name:  "Oracle Tester",
			Email: "tester@example.com",
			When:  object.RecordedTime{Seconds: 1_700_000_200},
		}
		appender, ok := reference.UnwrapAs[reflog.Appender](admRepo.References())
		if !ok {
			t.Fatal("expected reflog.Appender on repository References()")
		}
		if err := appender.AppendHistory(ctx, reflog.AppendRequest{
			Name:      reference.MustNewName("refs/heads/hooked"),
			NewID:     headID,
			Committer: sig,
			Message:   "manual history note",
		}); err != nil {
			t.Fatalf("AppendHistory: %v", err)
		}

		sh.Run(ctx, libHookRepo, "fsck", "--full")
	})
}

func TestOracleReplacementsAndAcceleratorStoreOptionsConformance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-replace-disable",
		"REQ-commit-graph-config",
		"REQ-bitmap-boundary-traversal",
		"REQ-conformance-graph-native-profile",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	rawRoot := t.TempDir()
	root, err := filepath.EvalSymlinks(rawRoot)
	if err != nil {
		t.Fatal(err)
	}

	repoDir := filepath.Join(root, "accel-repl")
	h.Run(ctx, root, "init", "--initial-branch=main", repoDir)
	if err := os.WriteFile(filepath.Join(repoDir, "f.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repoDir, "add", "f.txt")
	h.Run(ctx, repoDir, "commit", "-m", "c1")
	c1Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
	c1ID, _ := object.ParseID(object.SHA1, c1Hex)

	if err := os.WriteFile(filepath.Join(repoDir, "f.txt"), []byte("v2-orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repoDir, "add", "f.txt")
	h.Run(ctx, repoDir, "commit", "-m", "c2-orig")
	c2Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
	c2ID, _ := object.ParseID(object.SHA1, c2Hex)

	if err := os.WriteFile(filepath.Join(repoDir, "f.txt"), []byte("v3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repoDir, "add", "f.txt")
	h.Run(ctx, repoDir, "commit", "-m", "c3")
	c3Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
	c3ID, _ := object.ParseID(object.SHA1, c3Hex)

	// Repack with both pack .bitmap and MIDX .bitmap + commit-graph before creating replacement ref.
	h.Run(ctx, repoDir, "repack", "-adb")
	h.Run(ctx, repoDir, "multi-pack-index", "write", "--bitmap")
	h.Run(ctx, repoDir, "-c", "commitGraph.generationVersion=2", "commit-graph", "write", "--reachable", "--changed-paths")

	// Create replacement commit for c2 with different message and parent (root commit).
	h.Run(ctx, repoDir, "checkout", "--orphan", "repl-orphan")
	if err := os.WriteFile(filepath.Join(repoDir, "f.txt"), []byte("v2-replaced\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repoDir, "add", "f.txt")
	h.Run(ctx, repoDir, "commit", "-m", "c2-replaced")
	cReplHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
	h.Run(ctx, repoDir, "checkout", "-q", "main")
	h.Run(ctx, repoDir, "branch", "-D", "repl-orphan")
	h.Run(ctx, repoDir, "replace", c2Hex, cReplHex)

	gitDir := filepath.Join(repoDir, ".git")
	emptyGlobal := filepath.Join(root, "absent.gitconfig")

	// 1. Replacement disablement parity: GIT_NO_REPLACE_OBJECTS ("1", "0", ""), core.useReplaceRefs=false/true, and explicit disable!
	for _, tc := range []struct {
		name        string
		cfgUseRepl  string
		envNoRepl   *string
		explicitOff bool
	}{
		{name: "replacements_enabled_useReplaceRefs_true", cfgUseRepl: "true"},
		{name: "replacements_disabled_useReplaceRefs_false", cfgUseRepl: "false"},
		{name: "replacements_disabled_env_1", cfgUseRepl: "true", envNoRepl: ptrString("1")},
		{name: "replacements_disabled_env_0", cfgUseRepl: "true", envNoRepl: ptrString("0")},
		{name: "replacements_disabled_env_empty", cfgUseRepl: "true", envNoRepl: ptrString("")},
		{name: "replacements_disabled_explicit_flag", cfgUseRepl: "true", explicitOff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extraEnv := map[string]string{
				"GIT_CONFIG_NOSYSTEM": "1",
				"GIT_CONFIG_GLOBAL":   emptyGlobal,
			}
			if tc.envNoRepl != nil {
				extraEnv["GIT_NO_REPLACE_OBJECTS"] = *tc.envNoRepl
			}
			var gitArgs []string
			if tc.explicitOff {
				gitArgs = append(gitArgs, "--no-replace-objects")
			}
			gitArgs = append(gitArgs, "rev-list", c3Hex)
			nativeLines := strings.Fields(strings.TrimSpace(string(h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Configs:  map[string]string{"core.useReplaceRefs": tc.cfgUseRepl},
				ExtraEnv: extraEnv,
				Args:     gitArgs,
			}))))

			cfgFile := writeConfigFile(t, t.TempDir(), "local.cfg", "[core]\n\tuseReplaceRefs = "+tc.cfgUseRepl+"\n")
			libEnvMap := map[string]string{
				"GIT_CONFIG_NOSYSTEM": "1",
				"GIT_CONFIG_GLOBAL":   cfgFile,
			}
			if tc.envNoRepl != nil {
				libEnvMap["GIT_NO_REPLACE_OBJECTS"] = *tc.envNoRepl
			}
			hostEnv := host.NewEnvironment(host.EnvironmentOptions{Env: libEnvMap, WorkingDir: repoDir})
			prof := cfgfile.LikeGitProfile(cfgfile.LikeGitOptions{Environment: hostEnv})
			view, err := cfgfile.LoadProtectedView(ctx, prof)
			if err != nil {
				t.Fatal(err)
			}
			openOpts, err := cfgstores.TranslateOpenOptions(ctx, view, hostEnv, lockfile.PIDLockOptions{})
			if err != nil {
				t.Fatal(err)
			}
			openOpts, err = cfgstores.ApplyReplacementConfig(openOpts, view, hostEnv, tc.explicitOff)
			if err != nil {
				t.Fatal(err)
			}
			repo, err := gitdir.Open(ctx, gitDir, openOpts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gitdir.Close(repo) }()

			tipObj, err := repo.Objects().Object(ctx, c3ID)
			if err != nil {
				t.Fatal(err)
			}
			var gotHex []string
			if _, err := revision.Walk(ctx, revision.WalkDefinition{
				Starts: []object.Commit{tipObj.(object.Commit)},
			}, func(e revision.WalkEntry) error {
				gotHex = append(gotHex, e.Commit.ID().String())
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(gotHex, nativeLines) {
				t.Fatalf("rev-list mismatch: got %v, want %v", gotHex, nativeLines)
			}
			var catArgs []string
			if tc.explicitOff {
				catArgs = append(catArgs, "--no-replace-objects")
			}
			catArgs = append(catArgs, "cat-file", "-p", c2Hex)
			wantCat := h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Configs:  map[string]string{"core.useReplaceRefs": tc.cfgUseRepl},
				ExtraEnv: extraEnv,
				Args:     catArgs,
			})
			c2Obj, err := repo.Objects().Object(ctx, c2ID)
			if err != nil {
				t.Fatal(err)
			}
			gotCat, err := object.ReadAll(ctx, c2Obj)
			if err != nil || !bytes.Equal(gotCat, wantCat) {
				t.Fatalf("cat-file %s mismatch:\ngot:\n%s\nwant:\n%s", c2Hex, gotCat, wantCat)
			}
			// Verify stored refs/replace/<c2> was not altered.
			if gotRef := h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/replace/"+c2Hex); gotRef != cReplHex {
				t.Fatalf("refs/replace/%s = %q, want %q", c2Hex, gotRef, cReplHex)
			}
		})
	}

	// 2. TranslateObjectStoreOptions (`core.commitGraph`, `pack.useBitmaps`, `core.multiPackIndex`,
	//    `pack.useBitmapBoundaryTraversal` / `feature.experimental`) against pinned native git!
	objsDir := filepath.Join(gitDir, "objects")
	for _, tc := range []struct {
		name          string
		cfgRaw        string
		configs       map[string]string
		wantCG        bool
		wantBM        bool
		wantTargetKnd bitmap.TargetKind
		wantBoundary  bool
	}{
		{
			name:   "all_enabled_midx_and_boundary",
			cfgRaw: "[core]\n\tcommitGraph = true\n\tmultiPackIndex = true\n[feature]\n\texperimental = true\n[pack]\n\tuseBitmaps = true\n",
			configs: map[string]string{
				"core.commitGraph":                "true",
				"core.multiPackIndex":             "true",
				"pack.useBitmaps":                 "true",
				"pack.useBitmapBoundaryTraversal": "true",
			},
			wantCG:        true,
			wantBM:        true,
			wantTargetKnd: bitmap.TargetMIDX,
			wantBoundary:  true,
		},
		{
			name:   "midx_disabled_uses_pack_bitmap",
			cfgRaw: "[core]\n\tcommitGraph = false\n\tmultiPackIndex = false\n[pack]\n\tuseBitmaps = true\n\tuseBitmapBoundaryTraversal = false\n",
			configs: map[string]string{
				"core.commitGraph":                "false",
				"core.multiPackIndex":             "false",
				"pack.useBitmaps":                 "true",
				"pack.useBitmapBoundaryTraversal": "false",
			},
			wantCG:        false,
			wantBM:        true,
			wantTargetKnd: bitmap.TargetPack,
			wantBoundary:  false,
		},
		{
			name:   "bitmaps_disabled",
			cfgRaw: "[core]\n\tcommitGraph = true\n\tmultiPackIndex = true\n[pack]\n\tuseBitmaps = false\n",
			configs: map[string]string{
				"core.commitGraph":    "true",
				"core.multiPackIndex": "true",
				"pack.useBitmaps":     "false",
			},
			wantCG: true,
			wantBM: false,
		},
	} {
		t.Run("accel_"+tc.name, func(t *testing.T) {
			cfgFile := writeConfigFile(t, t.TempDir(), "accel.cfg", tc.cfgRaw)
			hostEnv := host.NewEnvironment(host.EnvironmentOptions{
				Env: map[string]string{
					"GIT_CONFIG_NOSYSTEM": "1",
					"GIT_CONFIG_GLOBAL":   cfgFile,
				},
			})
			view, err := cfgfile.LoadProtectedView(ctx, cfgfile.LikeGitProfile(cfgfile.LikeGitOptions{Environment: hostEnv}))
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := cfgstores.TranslateObjectStoreOptions(view, hostEnv.ObjectClock(), lockfile.PIDLockOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if bundle.GitDir.Bitmap.BoundaryTraversal != tc.wantBoundary {
				t.Fatalf("BoundaryTraversal = %v, want %v", bundle.GitDir.Bitmap.BoundaryTraversal, tc.wantBoundary)
			}
			objStore, err := gitdir.OpenObjects(ctx, objsDir, object.SHA1, bundle.GitDir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = objStore.Close() }()

			_, hasCG := object.UnwrapAs[commitgraph.Source](objStore)
			if hasCG != tc.wantCG {
				t.Fatalf("has commitgraph.Source = %v, want %v", hasCG, tc.wantCG)
			}
			bmSrc, hasBM := object.UnwrapAs[bitmap.Source](objStore)
			if hasBM != tc.wantBM {
				t.Fatalf("has bitmap.Source = %v, want %v", hasBM, tc.wantBM)
			}
			if hasBM {
				fam, fErr := bmSrc.BitmapFamily(ctx)
				if fErr != nil || fam == nil || fam.Space().Kind() != tc.wantTargetKnd {
					t.Fatalf("BitmapFamily = (%v, %v), want kind %v", fam, fErr, tc.wantTargetKnd)
				}
			}

			sC3, _ := objStore.Object(ctx, c3ID)
			sC1, _ := objStore.Object(ctx, c1ID)
			var gotObjs []string
			rep, err := revision.WalkObjects(ctx, objStore, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{sC3.(object.Commit)},
					Excludes: []object.Commit{sC1.(object.Commit)},
				},
			}, func(e revision.ObjectWalkEntry) error {
				gotObjs = append(gotObjs, e.ID.String())
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if rep.PathsUnavailable != tc.wantBM {
				t.Fatalf("PathsUnavailable = %v, want %v", rep.PathsUnavailable, tc.wantBM)
			}
			slices.Sort(gotObjs)

			var gitRevArgs []string
			if tc.wantBM {
				gitRevArgs = append(gitRevArgs, "--use-bitmap-index")
			}
			gitRevArgs = append(gitRevArgs, "--objects", c3Hex, "^"+c1Hex)
			rawGitOut := string(h.RunWith(ctx, testoracle.RunRequest{
				Dir:     repoDir,
				Configs: tc.configs,
				Args:    append([]string{"--no-replace-objects", "rev-list"}, gitRevArgs...),
			}))
			var wantObjs []string
			for _, line := range strings.Split(strings.TrimSpace(rawGitOut), "\n") {
				if fields := strings.Fields(line); len(fields) > 0 {
					wantObjs = append(wantObjs, fields[0])
				}
			}
			slices.Sort(wantObjs)
			wantObjs = slices.Compact(wantObjs)
			if !slices.Equal(gotObjs, wantObjs) {
				t.Fatalf("object set mismatch:\ngot:  %v\nwant: %v", gotObjs, wantObjs)
			}
		})
	}
}

func ptrString(s string) *string { return &s }

func TestInitConeSparseCheckoutGitOracleParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-directory-sparse-init",
	)
	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	root := realTempDir(t)
	srcDir := filepath.Join(root, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, srcDir, "init", "--initial-branch=main")
	writeConfigFile(t, srcDir, "README.md", "top-level\n")
	writeConfigFile(t, srcDir, "nested/file.txt", "nested\n")
	h.Run(ctx, srcDir, "add", ".")
	h.Run(ctx, srcDir, "commit", "-m", "initial")

	// Reference: native `git clone --sparse`.
	nativeClone := filepath.Join(root, "native-sparse")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      root,
		ExtraEnv: map[string]string{"GIT_ALLOW_PROTOCOL": "file"},
		Args:     []string{"clone", "--sparse", srcDir, nativeClone},
	})
	wantPatterns, err := os.ReadFile(filepath.Join(nativeClone, ".git", "info", "sparse-checkout"))
	if err != nil {
		t.Fatal(err)
	}

	// Subject: gitdir.Init + stores.InitConeSparseCheckout inspected by pinned Git CLI!
	ourRepoDir := filepath.Join(root, "our-sparse")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := gitdir.Init(ctx, ourRepoDir, initOpts)
	if err != nil {
		t.Fatal(err)
	}
	layout, _ := gitdir.LayoutOf(repo)
	_ = gitdir.Close(repo)

	if err := cfgstores.InitConeSparseCheckout(ctx, layout.CommonDir, layout.GitDir, cfgfile.EditOptions{
		WaitBound: time.Second,
	}); err != nil {
		t.Fatalf("InitConeSparseCheckout: %v", err)
	}

	gotPatterns, err := os.ReadFile(filepath.Join(ourRepoDir, ".git", "info", "sparse-checkout"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotPatterns, wantPatterns) {
		t.Fatalf("info/sparse-checkout mismatch:\ngot:  %q\nwant: %q", gotPatterns, wantPatterns)
	}

	if got := h.RunTrimmed(ctx, ourRepoDir, "config", "--local", "--bool", "extensions.worktreeConfig"); got != "true" {
		t.Fatalf("extensions.worktreeConfig = %q, want true", got)
	}
	if got := h.RunTrimmed(ctx, ourRepoDir, "config", "--worktree", "--bool", "core.sparseCheckout"); got != "true" {
		t.Fatalf("core.sparseCheckout = %q, want true", got)
	}
	if got := h.RunTrimmed(ctx, ourRepoDir, "config", "--worktree", "--bool", "core.sparseCheckoutCone"); got != "true" {
		t.Fatalf("core.sparseCheckoutCone = %q, want true", got)
	}
	wantList := h.RunTrimmed(ctx, nativeClone, "sparse-checkout", "list")
	gotList := h.RunTrimmed(ctx, ourRepoDir, "sparse-checkout", "list")
	if gotList != wantList {
		t.Fatalf("git sparse-checkout list = %q, want %q", gotList, wantList)
	}
}
