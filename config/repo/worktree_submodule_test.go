package repo_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestResolveSubmoduleChoicePrecedenceAndSafety(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-choice",
	)

	ctx := context.Background()

	// 1. Unsafe !command in tracked .gitmodules declaration is NEVER inherited,
	// whereas safe URL/Update/Ignore fields are inherited when absent in view.
	unsafeDecl := submodule.Declaration{
		Name:      "mod-unsafe",
		Path:      "deps/mod-unsafe",
		HasPath:   true,
		URL:       "https://example.test/mod.git",
		HasURL:    true,
		Update:    submodule.UpdateStrategy{Kind: submodule.UpdateCommand, Command: "evil"},
		HasUpdate: true,
		Ignore:    submodule.IgnoreDirty,
		HasIgnore: true,
	}
	cNil, err := repo.ResolveSubmoduleChoice(ctx, nil, unsafeDecl, unsafeDecl.Path, nil)
	if err != nil {
		t.Fatalf("ResolveSubmoduleChoice(nil view): %v", err)
	}
	if cNil.Update.Valid() || cNil.Update.Kind != 0 || cNil.Active || cNil.HasActive {
		t.Fatalf("expected unsafe decl Update to be dropped and Active=false: %+v", cNil)
	}
	if !cNil.HasURL || cNil.HasConfiguredURL || cNil.URL != "https://example.test/mod.git" ||
		cNil.URLOrigin.Kind != urlpolicy.OriginSubmodule || !cNil.Ignore.Valid() || cNil.Ignore != submodule.IgnoreDirty {
		t.Fatalf("expected URL and Ignore inherited from decl: %+v", cNil)
	}

	// 2. Parent configuration view CAN set !command update, override URL/Ignore, and activate via URL presence.
	parentView := mustParseINIView(t, config.ScopeLocal, ".git/config", `
[submodule "mod-unsafe"]
	url = https://override.example.test/mod.git
	update = !custom-sync
	ignore = untracked
	recommendShallow = true
	fetchRecurseSubmodules = on-demand
`)
	cParent, err := repo.ResolveSubmoduleChoice(ctx, parentView, unsafeDecl, unsafeDecl.Path, nil)
	if err != nil {
		t.Fatalf("ResolveSubmoduleChoice(parentView): %v", err)
	}
	if !cParent.Active || cParent.HasActive ||
		!cParent.HasConfiguredURL || cParent.URL != "https://override.example.test/mod.git" ||
		cParent.URLOrigin.Kind != urlpolicy.OriginSubmodule || cParent.URLOrigin.Source != ".git/config" ||
		!cParent.HasConfiguredUpdate || !cParent.Update.Valid() || cParent.Update.Kind != submodule.UpdateCommand || cParent.Update.Command != "custom-sync" ||
		!cParent.Ignore.Valid() || cParent.Ignore != submodule.IgnoreUntracked ||
		!cParent.HasRecommendShallow || !cParent.RecommendShallow ||
		cParent.FetchRecurse != submodule.FetchRecurseOnDemand {
		t.Fatalf("unexpected parent override choice: %+v", cParent)
	}

	// 3. Active precedence: submodule.<name>.active > submodule.active pathspec > submodule.<name>.url.
	attrs, err := attr.NewRuleSet(ctx, attr.Options{
		LocalSources: []attr.Source{
			attr.NewBytesSource(attr.SourceLocal, "info/attributes", []byte("deps/tagged vendor-group\n")),
		},
	})
	if err != nil {
		t.Fatalf("NewRuleSet: %v", err)
	}

	activeView := mustParseINIView(t, config.ScopeLocal, ".git/config", `
[submodule]
	active = deps/*
	active = :(exclude)deps/excluded
	active = :(attr:vendor-group)deps/*
[submodule "explicit-off"]
	active = false
	url = https://example.test/off.git
[submodule "url-only"]
	url = https://example.test/url-only.git
`)

	for _, tc := range []struct {
		name          string
		path          string
		wantActive    bool
		wantHasActive bool
	}{
		// submodule.<name>.active=false overrides both submodule.active match and url presence.
		{"explicit-off", "deps/explicit-off", false, true},
		// Matched by submodule.active positive pattern (even without submodule.<name>.url).
		{"by-pattern", "deps/included", true, false},
		// Excluded by negative pathspec in submodule.active.
		{"excluded", "deps/excluded", false, false},
		// When submodule.active is present, non-matching path is inactive EVEN if submodule.<name>.url is set!
		{"url-only", "other/url-only", false, false},
	} {
		decl := submodule.Declaration{Name: tc.name, Path: tc.path, HasPath: true}
		got, rErr := repo.ResolveSubmoduleChoice(ctx, activeView, decl, tc.path, attrs)
		if rErr != nil {
			t.Fatalf("%s: ResolveSubmoduleChoice: %v", tc.name, rErr)
		}
		if got.Active != tc.wantActive || got.HasActive != tc.wantHasActive {
			t.Fatalf("%s: Active=(%v, has=%v), want (%v, has=%v)", tc.name, got.Active, got.HasActive, tc.wantActive, tc.wantHasActive)
		}
	}

	// 4. Invalid update, ignore, boolean active, or invalid submodule.active pathspec fail with config.ErrInvalidConfig.
	decl := submodule.Declaration{Name: "sub", Path: "deps/sub", HasPath: true}
	for _, tc := range []struct {
		raw           string
		wantPathspecE bool
	}{
		{"[submodule \"sub\"]\n\tupdate = bogus\n", false},
		{"[submodule \"sub\"]\n\tignore = bogus\n", false},
		{"[submodule \"sub\"]\n\tactive = notabool\n", false},
		{"[submodule]\n\tactive\n", false},
		{"[submodule]\n\tactive = :(unknownmagic)deps/*\n", true},
	} {
		v := mustParseINIView(t, config.ScopeLocal, "bad.cfg", tc.raw)
		_, bErr := repo.ResolveSubmoduleChoice(ctx, v, decl, decl.Path, nil)
		if !errors.Is(bErr, config.ErrInvalidConfig) {
			t.Fatalf("ResolveSubmoduleChoice(%q) err = %v, want ErrInvalidConfig", tc.raw, bErr)
		}
		if tc.wantPathspecE && !errors.Is(bErr, pathspec.ErrInvalidPathspec) {
			t.Fatalf("ResolveSubmoduleChoice(%q) err = %v, want wrapped ErrInvalidPathspec", tc.raw, bErr)
		}
	}

	// Multi-scope submodule.active blames the exact offending entry rather than the last entry.
	multiActive := mustMultiScopeView(t,
		struct {
			scope config.Scope
			name  string
			raw   string
		}{scope: config.ScopeGlobal, name: "global.cfg", raw: "[submodule]\n\tactive = :(unknownmagic)deps/*\n"},
		struct {
			scope config.Scope
			name  string
			raw   string
		}{scope: config.ScopeLocal, name: "local.cfg", raw: "[submodule]\n\tactive = valid/*\n"},
	)
	_, maErr := repo.ResolveSubmoduleChoice(ctx, multiActive, decl, decl.Path, nil)
	var convErr *config.ConversionError
	if !errors.As(maErr, &convErr) || convErr.Value != ":(unknownmagic)deps/*" || convErr.Origin.Name != "global.cfg" {
		t.Fatalf("multi-scope submodule.active ConversionError = %+v (err=%v), want global.cfg :(unknownmagic)deps/*", convErr, maErr)
	}
}

func TestMatchesAddActivePatternsAndLookupSubmoduleGitDir(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-gitdir-source",
		"REQ-submodule-gitdir-validation",
	)

	// 1. MatchesAddActivePatterns uses wildmatch WITHOUT Pathname flag (so '*' matches across '/').
	if cfg, matched, err := repo.MatchesAddActivePatterns(nil, "deps/lib"); err != nil || cfg || matched {
		t.Fatalf("MatchesAddActivePatterns(nil) = (%v, %v, %v)", cfg, matched, err)
	}
	starView := mustParseINIView(t, config.ScopeLocal, ".git/config", "[submodule]\n\tactive = deps*\n")
	if cfg, matched, err := repo.MatchesAddActivePatterns(starView, "deps/nested/lib"); err != nil || !cfg || !matched {
		t.Fatalf("MatchesAddActivePatterns(deps* on deps/nested/lib) = (%v, %v, %v), want (true, true, nil)", cfg, matched, err)
	}
	if cfg, matched, err := repo.MatchesAddActivePatterns(starView, "other/lib"); err != nil || !cfg || matched {
		t.Fatalf("MatchesAddActivePatterns(deps* on other/lib) = (%v, %v, %v), want (true, false, nil)", cfg, matched, err)
	}

	// 2. LookupSubmoduleGitDir safety, missing key with searched origins, valueless, invalid module leaf, and valid lookup.
	var nilMissing *repo.MissingSubmoduleKeyError
	if nilMissing.Error() != "<nil>" || errors.Is(nilMissing, config.ErrInvalidConfig) {
		t.Fatal("typed-nil MissingKeyError safety failed")
	}

	if _, _, err := repo.LookupSubmoduleGitDir(starView, "../escape"); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("LookupSubmoduleGitDir(../escape) = %v, want ErrUnsafeDeclaration", err)
	}

	multiView := mustMultiScopeView(t,
		struct {
			scope config.Scope
			name  string
			raw   string
		}{scope: config.ScopeGlobal, name: "/home/u/.gitconfig", raw: "[core]\n\tautocrlf = false\n"},
		struct {
			scope config.Scope
			name  string
			raw   string
		}{scope: config.ScopeLocal, name: ".git/config", raw: "[submodule \"present\"]\n\tgitdir = .git/modules/present\n[submodule \"valueless\"]\n\tgitdir\n[submodule \"badleaf\"]\n\tgitdir = /tmp/not-modules\n"},
	)

	_, _, missErr := repo.LookupSubmoduleGitDir(multiView, "absent")
	if !errors.Is(missErr, config.ErrInvalidConfig) {
		t.Fatalf("missing gitdir err = %v, want config.ErrInvalidConfig", missErr)
	}
	var mke *repo.MissingSubmoduleKeyError
	if !errors.As(missErr, &mke) || mke.Key.String() != "submodule.absent.gitdir" || len(mke.Searched) != 2 {
		t.Fatalf("MissingKeyError = %+v", mke)
	}

	if _, _, vErr := repo.LookupSubmoduleGitDir(multiView, "valueless"); !errors.Is(vErr, config.ErrInvalidConfig) {
		t.Fatalf("valueless gitdir err = %v, want config.ErrInvalidConfig", vErr)
	}
	if _, _, lErr := repo.LookupSubmoduleGitDir(multiView, "badleaf"); !errors.Is(lErr, submodule.ErrLifecycleRefused) {
		t.Fatalf("badleaf gitdir err = %v, want submodule.ErrLifecycleRefused", lErr)
	}

	gitDir, orig, err := repo.LookupSubmoduleGitDir(multiView, "present")
	if err != nil || gitDir != ".git/modules/present" || orig.Name != ".git/config" {
		t.Fatalf("valid gitdir = (%q, %+v, %v)", gitDir, orig, err)
	}

	// Property check over active precedence order.
	rapid.Check(t, func(rt *rapid.T) {
		hasPerSubActive := rapid.Bool().Draw(rt, "hasPerSubActive")
		perSubActive := rapid.Bool().Draw(rt, "perSubActive")
		hasGlobalPattern := rapid.Bool().Draw(rt, "hasGlobalPattern")
		patternMatches := rapid.Bool().Draw(rt, "patternMatches")
		hasURL := rapid.Bool().Draw(rt, "hasURL")

		var raw string
		if hasGlobalPattern {
			if patternMatches {
				raw += "[submodule]\n\tactive = libs/*\n"
			} else {
				raw += "[submodule]\n\tactive = other/*\n"
			}
		}
		raw += "[submodule \"demo\"]\n"
		if hasPerSubActive {
			if perSubActive {
				raw += "\tactive = true\n"
			} else {
				raw += "\tactive = false\n"
			}
		}
		if hasURL {
			raw += "\turl = https://example.test/demo.git\n"
		}
		v := mustParseINIView(rt, config.ScopeLocal, "prop.cfg", raw)
		ch, cErr := repo.ResolveSubmoduleChoice(
			context.Background(),
			v,
			submodule.Declaration{Name: "demo", Path: "libs/demo", HasPath: true},
			"libs/demo",
			nil,
		)
		if cErr != nil {
			rt.Fatalf("ResolveSubmoduleChoice: %v", cErr)
		}
		var want bool
		switch {
		case hasPerSubActive:
			want = perSubActive
		case hasGlobalPattern:
			want = patternMatches
		default:
			want = hasURL
		}
		if ch.Active != want || ch.HasActive != hasPerSubActive {
			rt.Fatalf("choice = %+v, want Active=%v HasActive=%v (raw=%q)", ch, want, hasPerSubActive, raw)
		}
	})
}

func TestLookupConfiguredSubmoduleSettingsGitDirsAndCommandRunner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	v := mustParseINIView(t, config.ScopeLocal, ".git/config", `
[submodule "alpha"]
	url = https://example.invalid/alpha.git
	update = !run-alpha --fast
	active = true
	branch = release
	gitdir = .git/modules/alpha
[submodule "beta"]
	gitdir = .git/modules/beta
`)
	cfgAlpha, err := repo.LookupConfiguredSubmoduleSettings(ctx, v, "alpha")
	if err != nil {
		t.Fatalf("LookupConfiguredSubmoduleSettings: %v", err)
	}
	if !cfgAlpha.HasURL || cfgAlpha.URL != "https://example.invalid/alpha.git" ||
		!cfgAlpha.HasUpdate || cfgAlpha.Update.Kind != submodule.UpdateCommand || cfgAlpha.Update.Command != "run-alpha --fast" ||
		!cfgAlpha.HasActive || !cfgAlpha.Active || !cfgAlpha.HasBranch || cfgAlpha.Branch != "release" {
		t.Fatalf("unexpected ConfiguredSubmoduleSettings: %+v", cfgAlpha)
	}
	if defRunnerOpts := repo.DefaultSubmoduleCommandRunnerOptions(); defRunnerOpts.ShellProgram != "sh" {
		t.Fatalf("unexpected DefaultSubmoduleCommandRunnerOptions: %+v", defRunnerOpts)
	}

	gitDirs, err := repo.ListSubmoduleGitDirs(v)
	if err != nil {
		t.Fatalf("ListSubmoduleGitDirs: %v", err)
	}
	if len(gitDirs) != 2 || gitDirs["alpha"] != ".git/modules/alpha" || gitDirs["beta"] != ".git/modules/beta" {
		t.Fatalf("unexpected gitDirs: %v", gitDirs)
	}

	// Command runner: denied when Authorizer is nil or denies.
	deniedRunner := repo.NewSubmoduleCommandRunner(repo.SubmoduleCommandRunnerOptions{
		Authorizer: host.DenyAllPrograms(),
	})
	if rErr := deniedRunner.RunUpdateCommand(ctx, "alpha", "deps/alpha", "/work/deps/alpha", "run-alpha", "deadbeef"); !errors.Is(rErr, host.ErrProgramRefused) {
		t.Fatalf("expected ErrProgramRefused, got %v", rErr)
	}

	// Command runner: non-zero exit maps to submodule.ErrProgramFailed with Started=true.
	var gotArgs []string
	failRunner := repo.NewSubmoduleCommandRunner(repo.SubmoduleCommandRunnerOptions{
		Authorizer: host.AllowAllPrograms(),
		Runner: host.ProgramRunnerFunc(func(_ context.Context, req host.ProgramRequest) (host.ProgramResult, error) {
			gotArgs = req.Args
			return host.ProgramResult{ExitCode: 7}, errors.New("exit status 7")
		}),
	})
	fErr := failRunner.RunUpdateCommand(ctx, "alpha", "deps/alpha", "/work/deps/alpha", "run-alpha --fast", "01234567")
	var pfErr *submodule.ProgramFailedError
	if !errors.Is(fErr, submodule.ErrProgramFailed) || !errors.As(fErr, &pfErr) || !pfErr.Started || pfErr.ExitCode != 7 {
		t.Fatalf("expected ProgramFailedError(Started=true, ExitCode=7), got %v", fErr)
	}
	if len(gotArgs) != 4 || gotArgs[0] != "-c" || gotArgs[1] != `run-alpha --fast "$@"` || gotArgs[2] != "run-alpha --fast" || gotArgs[3] != "01234567" {
		t.Fatalf("unexpected shell args: %v", gotArgs)
	}

	// Command runner: start error maps to Started=false.
	startFail := repo.NewSubmoduleCommandRunner(repo.SubmoduleCommandRunnerOptions{
		Authorizer: host.AllowAllPrograms(),
		Runner: host.ProgramRunnerFunc(func(_ context.Context, _ host.ProgramRequest) (host.ProgramResult, error) {
			return host.ProgramResult{ExitCode: -1}, errors.New("enoent")
		}),
	})
	sfErr := startFail.RunUpdateCommand(ctx, "alpha", "deps/alpha", "/work/deps/alpha", "missing-bin", "01234567")
	if !errors.As(sfErr, &pfErr) || pfErr.Started {
		t.Fatalf("expected ProgramFailedError(Started=false), got %v", sfErr)
	}

	// ResolveDefaultRemoteURL rejects valueless insteadOf and preserves urlpolicy.Origin; RewriteSubmoduleURL rewrites standalone URLs.
	badRewriteView := mustParseINIView(t, config.ScopeLocal, ".git/config", "[remote \"origin\"]\n\turl = git://host/super.git\n[url \"https://mirror/\"]\n\tinsteadOf\n")
	if _, _, _, _, _, rErr := repo.ResolveDefaultRemoteURL(badRewriteView, ""); !errors.Is(rErr, config.ErrInvalidConfig) {
		t.Fatalf("ResolveDefaultRemoteURL(valueless insteadOf) = %v, want ErrInvalidConfig", rErr)
	}
	goodRewriteView := mustParseINIView(t, config.ScopeLocal, ".git/config", "[remote \"origin\"]\n\turl = git://host/super.git\n[url \"https://mirror/\"]\n\tinsteadOf = git://host/\n")
	remName, remURL, _, remOrig, foundRem, err := repo.ResolveDefaultRemoteURL(goodRewriteView, "")
	if err != nil || !foundRem || remName != "origin" || remURL != "https://mirror/super.git" || remOrig.Base != "git://host/super.git" {
		t.Fatalf("ResolveDefaultRemoteURL(rewritten) = (%q, %q, %+v, %v, %v)", remName, remURL, remOrig, foundRem, err)
	}
	subURL, subOrig, err := repo.RewriteSubmoduleURL(goodRewriteView, "git://host/sub.git", remOrig)
	if err != nil || subURL != "https://mirror/sub.git" || subOrig.Base != "git://host/super.git" {
		t.Fatalf("RewriteSubmoduleURL = (%q, %+v, %v)", subURL, subOrig, err)
	}
}
