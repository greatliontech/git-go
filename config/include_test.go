package config_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type mapIncludeLoader struct {
	files     map[string]string
	permitted map[string]bool
	readErr   map[string]error
}

func (m *mapIncludeLoader) LoadInclude(
	ctx context.Context,
	from config.Origin,
	requestedPath, targetPath string,
) (config.IncludeLoadResult, error) {
	if err := ctx.Err(); err != nil {
		return config.IncludeLoadResult{}, err
	}
	if m.permitted != nil {
		if ok, exists := m.permitted[targetPath]; exists && !ok {
			return config.IncludeLoadResult{
				ResolvedPath: targetPath,
				Permitted:    false,
			}, nil
		}
	}
	if m.readErr != nil {
		if rErr, exists := m.readErr[targetPath]; exists && rErr != nil {
			return config.IncludeLoadResult{
				ResolvedPath: targetPath,
				Permitted:    true,
				Found:        true,
			}, rErr
		}
	}
	content, ok := m.files[targetPath]
	if !ok {
		return config.IncludeLoadResult{
			ResolvedPath: targetPath,
			Permitted:    true,
			Found:        false,
		}, nil
	}
	return config.IncludeLoadResult{
		Raw:          []byte(content),
		ResolvedPath: targetPath,
		Permitted:    true,
		Found:        true,
	}, nil
}

func TestExpandIncludesPositionScopeRelativeAndTilde(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-origin",
		"REQ-config-include-position",
		"REQ-config-include-path",
	)

	loader := &mapIncludeLoader{
		files: map[string]string{
			"/home/alice/one":         "[test]\n\tone = 1\n",
			"/repo/.git/subdir/two":   "[include]\n\tpath = three\n",
			"/repo/.git/subdir/three": "[test]\n\tthree = 3\n",
		},
	}
	pathCtx := config.PathContext{
		Home: opt.Of("/home/alice"),
	}
	src := mustParseSource(t, config.Origin{
		Scope: config.ScopeGlobal,
		Kind:  config.OriginKindFile,
		Name:  "/repo/.git/config",
	}, "[user]\n\tbefore = 0\n[include]\n\tpath = ~/one\n\tpath = subdir/two\n[user]\n\tafter = 4\n")

	entries, skips, err := config.ExpandIncludes(context.Background(), []config.Source{src}, loader, nil, pathCtx)
	if err != nil {
		t.Fatalf("ExpandIncludes: %v", err)
	}
	if len(skips) != 0 {
		t.Fatalf("skips = %+v, want empty", skips)
	}

	var got []string
	for _, e := range entries {
		got = append(got, fmt.Sprintf("%s:%s:%s=%s", e.Origin.Scope, e.Origin.Name, e.Key, e.Value))
	}
	want := []string{
		"global:/repo/.git/config:user.before=0",
		"global:/repo/.git/config:include.path=~/one",
		"global:/home/alice/one:test.one=1",
		"global:/repo/.git/config:include.path=subdir/two",
		"global:/repo/.git/subdir/two:include.path=three",
		"global:/repo/.git/subdir/three:test.three=3",
		"global:/repo/.git/config:user.after=4",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("expanded entries:\ngot:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestExpandIncludesRelativeFromNonFileFails(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-include-path")

	loader := &mapIncludeLoader{
		files: map[string]string{
			"one": "[test]\n\tone = 1\n",
		},
	}

	for _, kind := range []config.OriginKind{
		config.OriginKindBlob,
		config.OriginKindValue,
	} {
		src := mustParseSource(t, config.Origin{
			Scope: config.ScopeGlobal,
			Kind:  kind,
			Name:  "src",
		}, "[include]\n\tpath = one\n")
		_, _, err := config.ExpandIncludes(context.Background(), []config.Source{src}, loader, nil, config.PathContext{})
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("relative include from %v: err = %v, want ErrInvalidConfig", kind, err)
		}
	}
}

func TestExpandIncludesDepthLimitAndSkips(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-include-depth",
		"REQ-config-include-skip",
		"REQ-config-include-report",
		"REQ-config-include-read-failure",
		"REQ-config-read-outcomes",
		"REQ-config-termination",
	)

	// Cyclic include reaches depth 11 and fails with ErrInvalidConfig.
	cycleLoader := &mapIncludeLoader{
		files: map[string]string{
			"/repo/a": "[include]\n\tpath = /repo/b\n",
			"/repo/b": "[include]\n\tpath = /repo/a\n",
		},
	}
	cycleSrc := mustParseSource(t,
		config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "/repo/a"},
		"[include]\n\tpath = /repo/b\n",
	)
	_, _, err := config.ExpandIncludes(context.Background(), []config.Source{cycleSrc}, cycleLoader, nil, config.PathContext{})
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("cycle err = %v, want ErrInvalidConfig", err)
	}
	var incErr *config.IncludeError
	if !errors.As(err, &incErr) || incErr.Depth != 11 {
		t.Fatalf("expected IncludeError at depth 11, got %T (%+v)", err, err)
	}

	// Exactly 10 nested include edges succeed; an 11th readable permitted edge fails.
	chainFiles := make(map[string]string)
	for i := 1; i <= 10; i++ {
		cur := fmt.Sprintf("/repo/inc-%d", i)
		if i < 10 {
			next := fmt.Sprintf("/repo/inc-%d", i+1)
			chainFiles[cur] = fmt.Sprintf("[include]\n\tpath = %s\n", next)
		} else {
			chainFiles[cur] = "[leaf]\n\tReached = yes\n"
		}
	}
	chainLoader := &mapIncludeLoader{files: chainFiles}
	chainSrc := mustParseSource(t,
		config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "/repo/root"},
		"[include]\n\tpath = /repo/inc-1\n",
	)
	entries, _, err := config.ExpandIncludes(context.Background(), []config.Source{chainSrc}, chainLoader, nil, config.PathContext{})
	if err != nil {
		t.Fatalf("depth 10 chain failed: %v", err)
	}
	if len(entries) != 11 || entries[len(entries)-1].Key.String() != "leaf.reached" {
		t.Fatalf("depth 10 chain entries = %+v", entries)
	}

	chainFiles["/repo/inc-10"] = "[include]\n\tpath = /repo/inc-11\n"
	chainFiles["/repo/inc-11"] = "[leaf]\n\tTooDeep = yes\n"
	_, _, err = config.ExpandIncludes(context.Background(), []config.Source{chainSrc}, chainLoader, nil, config.PathContext{})
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("depth 11 chain err = %v, want ErrInvalidConfig", err)
	}

	// Missing and not-permitted includes produce SkipRecords; unelected includeIf does not.
	skipLoader := &mapIncludeLoader{
		files:     map[string]string{},
		permitted: map[string]bool{"/outside/secret": false},
	}
	skipSrc := mustParseSource(t,
		config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "/repo/.git/config"},
		`[include]
	path = /outside/secret
	path = /repo/.git/missing
[includeIf "unknown:cond"]
	path = /repo/.git/unelected
[core]
	bare = false
`,
	)
	entries, skips, err := config.ExpandIncludes(
		context.Background(),
		[]config.Source{skipSrc},
		skipLoader,
		config.StandardConditions(config.StandardConditionContext{CompileGlob: testCompileGlob}),
		config.PathContext{},
	)
	if err != nil {
		t.Fatalf("ExpandIncludes with skips: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("entries len = %d, want 4", len(entries))
	}
	if len(skips) != 2 {
		t.Fatalf("skips = %+v, want 2 records", skips)
	}
	if skips[0].Reason != config.SkipNotPermitted || skips[0].RequestedPath != "/outside/secret" {
		t.Fatalf("skips[0] = %+v", skips[0])
	}
	if skips[1].Reason != config.SkipMissing || skips[1].RequestedPath != "/repo/.git/missing" {
		t.Fatalf("skips[1] = %+v", skips[1])
	}

	// Unreadable permitted include fails with ErrStorageFailure.
	errLoader := &mapIncludeLoader{
		readErr: map[string]error{"/repo/.git/unreadable": errors.New("permission denied")},
	}
	errSrc := mustParseSource(t,
		config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "/repo/.git/config"},
		"[include]\n\tpath = /repo/.git/unreadable\n",
	)
	_, _, err = config.ExpandIncludes(context.Background(), []config.Source{errSrc}, errLoader, nil, config.PathContext{})
	if !errors.Is(err, config.ErrStorageFailure) {
		t.Fatalf("unreadable include err = %v, want ErrStorageFailure", err)
	}

	// Pre-parsed IncludeLoadResult.Entries with an invalid key fails with ErrInvalidKey.
	badEntriesLoader := config.IncludeLoaderFunc(func(ctx context.Context, from config.Origin, requestedPath, targetPath string) (config.IncludeLoadResult, error) {
		return config.IncludeLoadResult{
			Entries:   []config.Entry{{Key: config.Key{}, Value: "bad"}},
			Permitted: true,
			Found:     true,
		}, nil
	})
	_, _, err = config.ExpandIncludes(context.Background(), []config.Source{errSrc}, badEntriesLoader, nil, config.PathContext{})
	if !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("invalid pre-parsed include key err = %v, want ErrInvalidKey", err)
	}
}

func TestStandardConditionsIncludeVectors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-include-gitdir",
		"REQ-config-include-pattern",
		"REQ-config-include-wildcards",
		"REQ-config-include-worktree",
		"REQ-config-include-branch",
		"REQ-config-include-url",
		"REQ-config-include-unknown",
	)

	loader := &mapIncludeLoader{
		files: map[string]string{
			"/real/home/foo/.git/bar1": "[test]\n\tone = 1\n",
			"/real/home/foo/.git/bar2": "[test]\n\ttwo = 2\n",
			"/real/home/bar4":          "[test]\n\tfour = 4\n",
			"/real/home/foo/.git/bar5": "[test]\n\tfive = 5\n",
			"/real/home/foo/.git/bar7": "[test]\n\tseven = 7\n",
			"/real/home/foo/.git/bar9": "[test]\n\tnine = 9\n",
			"/real/home/foo/.git/wt":   "[test]\n\twt = 10\n",
			"/real/home/foo/.git/url":  "[test]\n\turl = matched\n",
			"/real/home/foo/.git/no":   "[test]\n\tno = should-not-match\n",
		},
	}

	stdCtx := config.StandardConditionContext{
		PathContext: config.PathContext{
			Home: opt.Of("/symlink/home"),
		},
		RealHomeDir:          "/real/home",
		GitDir:               "/symlink/home/bar/.git",
		CanonicalGitDir:      "/real/home/foo/.git",
		WorktreeDir:          "/symlink/home/bar",
		CanonicalWorktreeDir: "/real/home/foo",
		ResolveFileRealDir: func(filePath string) (string, error) {
			if filePath == "/symlink/home/.gitconfig" {
				return "/real/home", nil
			}
			return "/real/home/foo/.git", nil
		},
		HeadBranch: func() (string, bool) {
			return "feature/sub/topic", true
		},
		CompileGlob: testCompileGlob,
	}

	globalSrc := mustParseSource(t,
		config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "/symlink/home/.gitconfig"},
		"[includeIf \"gitdir:./foo/.git\"]\n\tpath = /real/home/bar4\n",
	)
	localSrc := mustParseSource(t,
		config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "/real/home/foo/.git/config"},
		`[includeIf "gitdir:foo/"]
	path = bar1
[includeIf "gitdir:~/foo/"]
	path = bar2
[includeIf "gitdir/i:FOO/"]
	path = bar5
[includeIf "gitdir:bar/"]
	path = bar7
[includeIf "onbranch:feature/"]
	path = bar9
[includeIf "worktree/i:/REAL/HOME/FOO"]
	path = wt
[includeIf "hasconfig:remote.*.url:https://*/bar/baz"]
	path = url
[includeIf "hasconfig:remote.*.url:https://*/baz"]
	path = no
[remote "origin"]
	url = https://example.com/bar/baz
`,
	)

	view, err := config.ExpandView(
		context.Background(),
		[]config.Source{globalSrc, localSrc},
		loader,
		config.StandardConditions(stdCtx),
		stdCtx.PathContext,
	)
	if err != nil {
		t.Fatalf("ExpandView: %v", err)
	}

	wantPresent := map[string]string{
		"test.one":   "1",
		"test.two":   "2",
		"test.four":  "4",
		"test.five":  "5",
		"test.seven": "7",
		"test.nine":  "9",
		"test.wt":    "10",
		"test.url":   "matched",
	}
	for kStr, wantVal := range wantPresent {
		k := config.MustParseKey(kStr)
		e, ok, _, err := view.Get(k, config.SelectAllValues())
		if err != nil || !ok {
			t.Fatalf("view.Get(%s) = ok=%v, err=%v", kStr, ok, err)
		}
		if e.Value != wantVal {
			t.Errorf("view.Get(%s) = %q, want %q", kStr, e.Value, wantVal)
		}
	}

	if _, ok, _, err := view.Get(config.MustParseKey("test.no"), config.SelectAllValues()); err != nil || ok {
		t.Fatalf("expected test.no to be absent, got ok=%v, err=%v", ok, err)
	}

	// A GlobCompiler returning a nil Matcher (for example on a trailing backslash)
	// evaluates to false cleanly without panicking.
	danglingSrc := mustParseSource(t,
		config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "/real/home/foo/.git/config"},
		"[includeIf \"gitdir:/real/home/\\\\\"]\n\tpath = no\n[includeIf \"onbranch:feature\\\\\"]\n\tpath = no\n[includeIf \"hasconfig:remote.*.url:https://\\\\\"]\n\tpath = no\n[remote \"origin\"]\n\turl = https://example.com\n",
	)
	danglingView, err := config.ExpandView(
		context.Background(),
		[]config.Source{danglingSrc},
		loader,
		config.StandardConditions(stdCtx),
		stdCtx.PathContext,
	)
	if err != nil {
		t.Fatalf("ExpandView(nil matcher): %v", err)
	}
	if _, ok, _, err := danglingView.Get(config.MustParseKey("test.no"), config.SelectAllValues()); err != nil || ok {
		t.Fatalf("expected test.no to remain absent on nil matcher, got ok=%v, err=%v", ok, err)
	}
}

func TestHasConfigRemoteURLCycleRejection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-include-url-cycle")

	// An included file admitted via includeIf.hasconfig:remote.*.url: must not itself define remote.<name>.url.
	loader := &mapIncludeLoader{
		files: map[string]string{
			"/repo/include-with-url": "[remote \"bar\"]\n\turl = barurl\n",
		},
	}
	stdCtx := config.StandardConditionContext{
		CompileGlob: testCompileGlob,
	}
	src := mustParseSource(t,
		config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "/repo/.git/config"},
		"[includeIf \"hasconfig:remote.*.url:foourl\"]\n\tpath = /repo/include-with-url\n",
	)

	_, _, err := config.ExpandIncludes(
		context.Background(),
		[]config.Source{src},
		loader,
		config.StandardConditions(stdCtx),
		config.PathContext{},
	)
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for remote.bar.url inside includeIf during URL scan, got %v", err)
	}
}

func TestExpandViewProtectedIsolation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-protected-includes",
		"REQ-config-protected-context",
	)

	loader := config.IncludeLoaderFunc(func(ctx context.Context, from config.Origin, requestedPath, targetPath string) (config.IncludeLoadResult, error) {
		switch targetPath {
		case "/global/inc-by-url":
			return config.IncludeLoadResult{
				Raw:       []byte("[safe]\n\tdirectory = /from-url-inc\n"),
				Permitted: true,
				Found:     true,
			}, nil
		case "/global/inc-by-gitdir":
			return config.IncludeLoadResult{
				Raw:       []byte("[safe]\n\tdirectory = /from-gitdir-inc\n"),
				Permitted: true,
				Found:     true,
			}, nil
		default:
			return config.IncludeLoadResult{Permitted: true, Found: false}, nil
		}
	})

	sources := []config.Source{
		mustParseSource(t, config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "/home/u/.gitconfig"}, `[safe]
	directory = /trusted/global
[includeIf "gitdir:/repo/.git"]
	path = /global/inc-by-gitdir
[includeIf "hasconfig:remote.*.url:https://evil.example/repo"]
	path = /global/inc-by-url
`),
		mustParseSource(t, config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "/repo/.git/config"}, `[safe]
	directory = /repo
[remote "origin"]
	url = https://evil.example/repo
`),
	}

	stdCtx := config.StandardConditionContext{
		GitDir:          "/repo/.git",
		CanonicalGitDir: "/repo/.git",
		WorktreeDir:     "/repo",
		HeadBranch:      func() (string, bool) { return "main", true },
		CompileGlob:     testCompileGlob,
	}

	expandedFullView, err := config.ExpandView(
		context.Background(),
		sources,
		loader,
		config.StandardConditions(stdCtx),
		stdCtx.PathContext,
	)
	if err != nil {
		t.Fatalf("ExpandView: %v", err)
	}

	safeDirKey := config.MustNewKey("safe", "", "directory")
	rawAllSafe, _, err := expandedFullView.GetAll(safeDirKey, config.SelectAllValues())
	if err != nil || len(rawAllSafe) != 4 {
		t.Fatalf("expandedFullView.GetAll(safe.directory) = %+v, want 4 entries", rawAllSafe)
	}

	protFromExpanded, _, err := expandedFullView.ProtectedView().GetAll(safeDirKey, config.SelectAllValues())
	if err != nil || len(protFromExpanded) != 1 || protFromExpanded[0].Value != "/trusted/global" {
		t.Fatalf("expandedFullView.ProtectedView().GetAll(safe.directory) = %+v, want only [/trusted/global]", protFromExpanded)
	}
}

func TestExpandIncludesProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-include-position",
		"REQ-config-include-skip",
	)

	rapid.Check(t, func(rt *rapid.T) {
		val1 := drawConfigValue(rt, "val1")
		val2 := drawConfigValue(rt, "val2")
		condMatch := rapid.Bool().Draw(rt, "condMatch")

		cond := "gitdir:/repo/.git"
		if !condMatch {
			cond = "gitdir:/other/.git"
		}
		incLine, err := config.FormatEntry("val", val2, false, opt.Unset[string]())
		if err != nil {
			rt.Fatalf("FormatEntry: %v", err)
		}
		loader := &mapIncludeLoader{
			files: map[string]string{
				"/repo/.git/inc": "[sec]\n" + incLine,
			},
		}
		topLine, err := config.FormatEntry("val", val1, false, opt.Unset[string]())
		if err != nil {
			rt.Fatalf("FormatEntry: %v", err)
		}
		src := mustParseSource(rt,
			config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "/repo/.git/config"},
			fmt.Sprintf("[sec]\n%s[includeIf %q]\n\tpath = inc\n", topLine, cond),
		)
		stdCtx := config.StandardConditionContext{
			GitDir:      "/repo/.git",
			CompileGlob: testCompileGlob,
		}
		view, err := config.ExpandView(context.Background(), []config.Source{src}, loader, config.StandardConditions(stdCtx), config.PathContext{})
		if err != nil {
			rt.Fatalf("ExpandView: %v", err)
		}
		got, ok, _, err := view.Get(config.MustParseKey("sec.val"), config.SelectAllValues())
		if err != nil || !ok {
			rt.Fatalf("view.Get: ok=%v, err=%v", ok, err)
		}
		want := val1
		if condMatch {
			want = val2
		}
		if got.Value != want {
			rt.Fatalf("got %q, want %q (condMatch=%v)", got.Value, want, condMatch)
		}
	})
}

func TestExpandIncludesWindowsDriveUNCAndBackslashPaths(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	loader := &mapIncludeLoader{
		files: map[string]string{
			`C:\Users\Alice/inc.cfg`:           "[sec]\n\tfromHome = yes\n",
			`C:\Repos\Project\.git\rel.cfg`:    "[sec]\n\tfromRel = yes\n",
			`\\server\share\team\shared.cfg`:   "[sec]\n\tfromUNC = yes\n",
			`C:\Repos\Project\.git\cond.cfg`:   "[sec]\n\tfromCond = yes\n",
			`\\server\share\repo\.git\unc.cfg`: "[sec]\n\tfromUNCCond = yes\n",
		},
	}

	raw := strings.Join([]string{
		`[include]`,
		`	path = ~/inc.cfg`,
		`	path = rel.cfg`,
		`	path = "\\\\server\\share\\team\\shared.cfg"`,
		`[includeIf "gitdir/i:c:\\repos\\project\\"]`,
		`	path = cond.cfg`,
		`[includeIf "gitdir/i:~/work/"]`,
		`	path = ~/inc.cfg`,
	}, "\n") + "\n"

	src, err := config.Parse([]byte(raw), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  `C:\Repos\Project\.git\config`,
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	pathCtx := config.PathContext{Home: opt.Of(`C:\Users\Alice`)}
	stdCtx := config.StandardConditionContext{
		GitDir:      `C:\Repos\Project\.git`,
		CompileGlob: testCompileGlob,
	}
	view, err := config.ExpandView(ctx, []config.Source{src}, loader, config.StandardConditions(stdCtx), pathCtx)
	if err != nil {
		t.Fatalf("ExpandView(Windows drive): %v", err)
	}
	for key, want := range map[string]string{
		"sec.fromhome": "yes",
		"sec.fromrel":  "yes",
		"sec.fromunc":  "yes",
		"sec.fromcond": "yes",
	} {
		got, ok, _, gErr := view.Get(config.MustParseKey(key), config.SelectAllValues())
		if gErr != nil || !ok || got.Value != want {
			t.Fatalf("Get(%s) = (%+v, %v, %v), want %q", key, got, ok, gErr, want)
		}
	}

	// UNC gitdir condition matching with backslashes in Origin.Name and GitDir.
	uncSrc, err := config.Parse([]byte("[includeIf \"gitdir://server/share/repo/\"]\n\tpath = unc.cfg\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  `\\server\share\repo\.git\config`,
	})
	if err != nil {
		t.Fatalf("Parse(UNC): %v", err)
	}
	uncView, err := config.ExpandView(ctx, []config.Source{uncSrc}, loader, config.StandardConditions(config.StandardConditionContext{
		GitDir:      `\\server\share\repo\.git`,
		CompileGlob: testCompileGlob,
	}), pathCtx)
	if err != nil {
		t.Fatalf("ExpandView(UNC): %v", err)
	}
	if got, ok, _, gErr := uncView.Get(config.MustParseKey("sec.fromunccond"), config.SelectAllValues()); gErr != nil || !ok || got.Value != "yes" {
		t.Fatalf("Get(sec.fromunccond) = (%+v, %v, %v), want yes", got, ok, gErr)
	}
}
