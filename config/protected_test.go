package config_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestProtectedConditionContextAndExpandProtectedView(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-protected",
		"REQ-config-protected-includes",
		"REQ-config-protected-context",
	)

	// 1. Nil context panics in ExpandProtectedView.
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		var nilCtx context.Context
		_, _ = config.ExpandProtectedView(nilCtx, nil, nil, config.StandardConditionContext{})
	}()
	if !panicked {
		t.Fatal("ExpandProtectedView did not panic on nil context")
	}

	// 2. ProtectedConditionContext clears all repository-local fields while preserving host fields.
	headCalled := false
	origCtx := config.StandardConditionContext{
		PathContext:          config.PathContext{Home: opt.Of("/home/u"), Prefix: opt.Of("/usr")},
		RealHomeDir:          "/real/home/u",
		GitDir:               "/repo/.git",
		CanonicalGitDir:      "/real/repo/.git",
		WorktreeDir:          "/repo",
		CanonicalWorktreeDir: "/real/repo",
		HeadBranch: func() (string, bool) {
			headCalled = true
			return "main", true
		},
		CompileGlob: testCompileGlob,
		Custom: map[string]config.ConditionEvaluator{
			"custom": config.ConditionEvaluatorFunc(func(_ context.Context, _ string, _ config.ConditionParams) (bool, error) {
				return true, nil
			}),
		},
	}
	protCtx := config.ProtectedConditionContext(origCtx)
	if protCtx.GitDir != "" || protCtx.CanonicalGitDir != "" || protCtx.WorktreeDir != "" || protCtx.CanonicalWorktreeDir != "" || protCtx.HeadBranch != nil {
		t.Fatalf("ProtectedConditionContext did not clear repository fields: %+v", protCtx)
	}
	if protCtx.PathContext.Home.ValueOr("") != "/home/u" || protCtx.RealHomeDir != "/real/home/u" || protCtx.CompileGlob == nil || len(protCtx.Custom) != 1 {
		t.Fatalf("ProtectedConditionContext clobbered non-repository fields: %+v", protCtx)
	}
	if origCtx.GitDir != "/repo/.git" || origCtx.HeadBranch == nil {
		t.Fatal("ProtectedConditionContext mutated caller copy")
	}

	// 3. FilterProtectedSources retains only system and global sources in order.
	sysSrc := mustParseSource(t, config.Origin{Scope: config.ScopeSystem, Kind: config.OriginKindFile, Name: "/etc/gitconfig"}, "[safe]\n\tdirectory = /trusted/system\n")
	globalSrc := mustParseSource(t, config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "/home/u/.gitconfig"}, `[safe]
	directory = /trusted/global
[remote "global-origin"]
	url = https://trusted.example/global.git
[includeIf "gitdir:/repo/.git"]
	path = /global/inc-by-gitdir
[includeIf "gitdir/i:/REPO/.GIT"]
	path = /global/inc-by-gitdir-i
[includeIf "worktree:/repo"]
	path = /global/inc-by-worktree
[includeIf "worktree/i:/REPO"]
	path = /global/inc-by-worktree-i
[includeIf "onbranch:main"]
	path = /global/inc-by-branch
[includeIf "hasconfig:remote.*.url:https://evil.example/repo"]
	path = /global/inc-by-local-url
[includeIf "hasconfig:remote.*.url:https://trusted.example/*"]
	path = ~/inc-by-global-url
`)
	localSrc := mustParseSource(t, config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "/repo/.git/config"}, `[safe]
	directory = /repo
[remote "origin"]
	url = https://evil.example/repo
[include]
	path = /repo/.git/local-inc
`)
	wtSrc := mustParseSource(t, config.Origin{Scope: config.ScopeWorktree, Kind: config.OriginKindFile, Name: "/repo/.git/config.worktree"}, `[safe]
	directory = /wt
[include]
	path = /repo/.git/wt-inc
`)
	unknownSrc := config.Source{Origin: config.Origin{Scope: config.ScopeUnknown, Kind: config.OriginKindValue, Name: "unk"}}

	allSources := []config.Source{localSrc, sysSrc, unknownSrc, globalSrc, wtSrc}
	filtered := config.FilterProtectedSources(allSources)
	if len(filtered) != 2 || filtered[0].Origin.Scope != config.ScopeSystem || filtered[1].Origin.Scope != config.ScopeGlobal {
		t.Fatalf("FilterProtectedSources = %+v, want [system, global]", filtered)
	}

	// 4. ExpandProtectedView never reads local/worktree includes, never reads
	//    gitdir:/worktree:/onbranch: includes, never invokes HeadBranch, and never
	//    admits entries via repository-local hasconfig URL lookahead while honoring
	//    global/system includes (including global hasconfig URL match).
	localOrRepoCondRead := false
	loader := config.IncludeLoaderFunc(func(_ context.Context, from config.Origin, _, targetPath string) (config.IncludeLoadResult, error) {
		if from.Scope == config.ScopeLocal || from.Scope == config.ScopeWorktree {
			localOrRepoCondRead = true
		}
		switch targetPath {
		case "/global/inc-by-gitdir",
			"/global/inc-by-gitdir-i",
			"/global/inc-by-worktree",
			"/global/inc-by-worktree-i",
			"/global/inc-by-branch",
			"/repo/.git/local-inc",
			"/repo/.git/wt-inc":
			localOrRepoCondRead = true
			return config.IncludeLoadResult{
				Raw:          []byte("[safe]\n\tdirectory = /leaked\n"),
				ResolvedPath: targetPath,
				Permitted:    true,
				Found:        true,
			}, nil
		case "/global/inc-by-local-url":
			return config.IncludeLoadResult{
				Raw:          []byte("[safe]\n\tdirectory = /leaked-from-local-url\n"),
				ResolvedPath: targetPath,
				Permitted:    true,
				Found:        true,
			}, nil
		case "/home/u/inc-by-global-url":
			return config.IncludeLoadResult{
				Raw:          []byte("[safe]\n\tdirectory = /trusted/from-global-url\n"),
				ResolvedPath: targetPath,
				Permitted:    true,
				Found:        true,
			}, nil
		default:
			return config.IncludeLoadResult{Permitted: true, Found: false}, nil
		}
	})

	protView, err := config.ExpandProtectedView(context.Background(), allSources[:4], loader, origCtx)
	if err != nil {
		t.Fatalf("ExpandProtectedView: %v", err)
	}
	if localOrRepoCondRead {
		t.Fatal("ExpandProtectedView loaded a local, worktree, or repository-conditioned include")
	}
	if headCalled {
		t.Fatal("ExpandProtectedView invoked HeadBranch callback")
	}

	safeDirKey := config.MustNewKey("safe", "", "directory")
	dirs, skips, err := protView.GetAll(safeDirKey, config.SelectAllValues())
	if err != nil {
		t.Fatalf("protView.GetAll: %v", err)
	}
	if len(skips) != 0 {
		t.Fatalf("protView skips = %+v, want empty", skips)
	}
	wantDirs := []string{"/trusted/system", "/trusted/global", "/trusted/from-global-url"}
	if len(dirs) != len(wantDirs) {
		t.Fatalf("protView safe.directory = %+v, want %v", dirs, wantDirs)
	}
	for i, w := range wantDirs {
		if dirs[i].Value != w {
			t.Fatalf("dirs[%d].Value = %q, want %q", i, dirs[i].Value, w)
		}
	}
}

func TestExpandProtectedViewRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-protected",
		"REQ-config-protected-includes",
		"REQ-config-protected-context",
	)

	scopes := []config.Scope{
		config.ScopeSystem,
		config.ScopeGlobal,
		config.ScopeLocal,
		config.ScopeWorktree,
	}
	safeDirKey := config.MustNewKey("safe", "", "directory")

	rapid.Check(t, func(rt *rapid.T) {
		var sources []config.Source
		var expectedVals []string

		for _, sc := range scopes {
			if !rapid.Bool().Draw(rt, sc.String()+".present") {
				continue
			}
			val := drawConfigValue(rt, sc.String()+".val")
			entries := []config.Entry{
				{Key: safeDirKey, Value: val},
			}
			if sc == config.ScopeGlobal && rapid.Bool().Draw(rt, "global.repoCond") {
				condSub := rapid.SampledFrom([]string{
					"gitdir:/repo/.git",
					"worktree:/repo",
					"onbranch:main",
					"hasconfig:remote.*.url:https://local.example/*",
				}).Draw(rt, "cond")
				target := "/cond/repo-ctx.cfg"
				if condSub == "hasconfig:remote.*.url:https://local.example/*" {
					target = "/cond/hasconfig-local-url.cfg"
				}
				entries = append(entries, config.Entry{
					Key:   config.MustNewKey("includeIf", condSub, "path"),
					Value: target,
				})
			}
			if sc == config.ScopeLocal {
				entries = append(entries,
					config.Entry{Key: config.MustNewKey("remote", "origin", "url"), Value: "https://local.example/repo.git"},
					config.Entry{Key: config.MustNewKey("include", "", "path"), Value: "/repo/.git/local.cfg"},
				)
			}
			sources = append(sources, config.Source{
				Origin:  config.Origin{Scope: sc, Kind: config.OriginKindFile, Name: "/" + sc.String() + "/config"},
				Entries: entries,
			})
			if sc.IsProtectedScope() {
				expectedVals = append(expectedVals, val)
			}
		}

		shuffled := rapid.Permutation(sources).Draw(rt, "perm")
		headInvoked := false
		stdCtx := config.StandardConditionContext{
			GitDir:          "/repo/.git",
			CanonicalGitDir: "/repo/.git",
			WorktreeDir:     "/repo",
			HeadBranch: func() (string, bool) {
				headInvoked = true
				return "main", true
			},
			CompileGlob: testCompileGlob,
		}
		loader := config.IncludeLoaderFunc(func(_ context.Context, from config.Origin, _, targetPath string) (config.IncludeLoadResult, error) {
			if from.Scope == config.ScopeLocal || from.Scope == config.ScopeWorktree {
				rt.Fatalf("local/worktree include read from %+v to %q", from, targetPath)
			}
			if targetPath == "/cond/hasconfig-local-url.cfg" {
				// Global hasconfig URL-cycle scan may inspect this global file for cycle
				// detection, but its entries must NOT be admitted via local remote URLs.
				return config.IncludeLoadResult{
					Raw:          []byte("[safe]\n\tdirectory = /leaked-local-url\n"),
					ResolvedPath: targetPath,
					Permitted:    true,
					Found:        true,
				}, nil
			}
			rt.Fatalf("unexpected include load from %+v to %q during ExpandProtectedView", from, targetPath)
			return config.IncludeLoadResult{}, nil
		})

		protView, err := config.ExpandProtectedView(context.Background(), shuffled, loader, stdCtx)
		if err != nil {
			rt.Fatalf("ExpandProtectedView: %v", err)
		}
		if headInvoked {
			rt.Fatal("HeadBranch invoked during ExpandProtectedView")
		}

		got, _, err := protView.GetAll(safeDirKey, config.SelectAllValues())
		if err != nil {
			rt.Fatalf("GetAll: %v", err)
		}
		if len(got) != len(expectedVals) {
			rt.Fatalf("got %d entries (%+v), want %d (%v)", len(got), got, len(expectedVals), expectedVals)
		}
		for i, w := range expectedVals {
			if got[i].Value != w {
				rt.Fatalf("got[%d].Value = %q, want %q", i, got[i].Value, w)
			}
		}
	})
}
