package repo_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestRuleEnumsAdaptersAndPathResolution(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-user-files",
		"REQ-worktree-rules-user-default-absent",
		"REQ-worktree-rules-system-file",
		"REQ-worktree-rules-isolated",
	)

	if !repo.ProfileIsolated.Valid() || repo.ProfileIsolated.String() != "isolated" ||
		!repo.ProfileGit.Valid() || repo.ProfileGit.String() != "git" ||
		repo.RuleProfile(5).Valid() || repo.RuleProfile(5).String() != "RuleProfile(5)" {
		t.Fatal("unexpected RuleProfile Valid/String")
	}
	if !repo.AttrSelectDefault.Valid() || repo.AttrSelectDefault.String() != "default" ||
		!repo.AttrSelectCheckout.Valid() || repo.AttrSelectCheckout.String() != "checkout" ||
		!repo.AttrSelectCached.Valid() || repo.AttrSelectCached.String() != "cached" ||
		repo.AttrSelectionMode(9).Valid() || repo.AttrSelectionMode(9).String() != "AttrSelectionMode(9)" {
		t.Fatal("unexpected AttrSelectionMode Valid/String")
	}

	// Nil adapter guards and nil context panics.
	var nilTreeFn repo.TreeResolverFunc
	if _, err := nilTreeFn.ResolveTree(context.Background(), "HEAD"); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("nil TreeResolverFunc err = %v, want attr.ErrUnavailable", err)
	}
	var nilHostFn config.HostFileReaderFunc
	if data, found, err := nilHostFn.ReadHostFile(context.Background(), "/etc/gitattributes"); err != nil || found || data != nil {
		t.Fatalf("nil HostFileReaderFunc = (%v, %v, %v), want (nil, false, nil)", data, found, err)
	}
	assertPanicsWithPrefix(t, "config/repo:", func() {
		//nolint:staticcheck // Deliberate nil context check.
		_, _ = nilTreeFn.ResolveTree(nil, "HEAD")
	})
	assertPanicsWithPrefix(t, "config:", func() {
		//nolint:staticcheck // Deliberate nil context check.
		_, _, _ = nilHostFn.ReadHostFile(nil, "/etc/gitattributes")
	})

	ctx := context.Background()
	assertPanicsWithPrefix(t, "config/repo:", func() {
		//nolint:staticcheck // Deliberate nil context check.
		_, _, _ = repo.ResolveUserExcludesPath(nil, nil, config.PathContext{}, host.Environment{}, repo.ProfileGit)
	})
	assertPanicsWithPrefix(t, "config/repo:", func() {
		//nolint:staticcheck // Deliberate nil context check.
		_, _, _ = repo.ResolveUserAttributesPath(nil, nil, config.PathContext{}, host.Environment{}, repo.ProfileGit)
	})

	configuredView := mustParseINIView(t, config.ScopeLocal, "repo.cfg", `
[core]
	excludesFile = ~/my-excludes
	attributesFile = ~/my-attrs
`)
	pctx := config.PathContext{Home: opt.Of("/home/alice")}
	snap := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"XDG_CONFIG_HOME": "/xdg/conf",
		},
		HomeDir:          opt.Of("/home/alice"),
		PrefixDir:        opt.Of("/opt/git"),
		SystemConfigPath: "/etc/gitconfig",
	})

	// Already-cancelled context returns context.Canceled ahead of option translation (REQ-worktree-rules-assembly-cancel),
	// whereas invalid RuleProfile / AttrSelectionMode on live ctx returns config.ErrInvalidConfig (REQ-worktree-rules-assembly-outcomes).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := repo.ResolveUserExcludesPath(cancelledCtx, configuredView, pctx, snap, repo.RuleProfile(99)); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveUserExcludesPath(cancelled) = %v, want context.Canceled", err)
	}
	if _, _, err := repo.ResolveUserAttributesPath(cancelledCtx, configuredView, pctx, snap, repo.RuleProfile(99)); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveUserAttributesPath(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := repo.AssembleAttrRuleSet(cancelledCtx, repo.AttrAssemblyOptions{Profile: repo.RuleProfile(99)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("AssembleAttrRuleSet(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := repo.AssembleIgnoreMatcher(cancelledCtx, repo.IgnoreAssemblyOptions{Profile: repo.RuleProfile(99)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("AssembleIgnoreMatcher(cancelled) = %v, want context.Canceled", err)
	}
	if _, _, err := repo.ResolveUserExcludesPath(ctx, configuredView, pctx, snap, repo.RuleProfile(99)); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveUserExcludesPath(bad profile) = %v, want config.ErrInvalidConfig", err)
	}
	if _, _, err := repo.ResolveUserAttributesPath(ctx, configuredView, pctx, snap, repo.RuleProfile(99)); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveUserAttributesPath(bad profile) = %v, want config.ErrInvalidConfig", err)
	}
	if _, _, err := repo.ResolveSystemAttributesPath(snap, repo.RuleProfile(99)); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveSystemAttributesPath(bad profile) = %v, want config.ErrInvalidConfig", err)
	}
	if _, err := repo.AssembleAttrRuleSet(ctx, repo.AttrAssemblyOptions{Profile: repo.RuleProfile(99)}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("AssembleAttrRuleSet(bad profile) = %v, want config.ErrInvalidConfig", err)
	}
	if _, err := repo.AssembleAttrRuleSet(ctx, repo.AttrAssemblyOptions{Selection: repo.AttrSelectionMode(99)}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("AssembleAttrRuleSet(bad selection) = %v, want config.ErrInvalidConfig", err)
	}
	if _, err := repo.AssembleIgnoreMatcher(ctx, repo.IgnoreAssemblyOptions{Profile: repo.RuleProfile(99)}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("AssembleIgnoreMatcher(bad profile) = %v, want config.ErrInvalidConfig", err)
	}

	// ProfileIsolated suppresses user and system paths EVEN when configured in view or env.
	if p, ok, err := repo.ResolveUserExcludesPath(ctx, configuredView, pctx, snap, repo.ProfileIsolated); err != nil || ok || p != "" {
		t.Fatalf("ResolveUserExcludesPath(ProfileIsolated) = (%q, %v, %v)", p, ok, err)
	}
	if p, ok, err := repo.ResolveUserAttributesPath(ctx, configuredView, pctx, snap, repo.ProfileIsolated); err != nil || ok || p != "" {
		t.Fatalf("ResolveUserAttributesPath(ProfileIsolated) = (%q, %v, %v)", p, ok, err)
	}
	if p, ok, err := repo.ResolveSystemAttributesPath(snap, repo.ProfileIsolated); err != nil || ok || p != "" {
		t.Fatalf("ResolveSystemAttributesPath(ProfileIsolated) = (%q, %v, %v)", p, ok, err)
	}

	// ProfileGit with configured tilde paths.
	if p, ok, err := repo.ResolveUserExcludesPath(ctx, configuredView, pctx, snap, repo.ProfileGit); err != nil || !ok || p != "/home/alice/my-excludes" {
		t.Fatalf("ResolveUserExcludesPath(configured) = (%q, %v, %v)", p, ok, err)
	}
	if p, ok, err := repo.ResolveUserAttributesPath(ctx, configuredView, pctx, snap, repo.ProfileGit); err != nil || !ok || p != "/home/alice/my-attrs" {
		t.Fatalf("ResolveUserAttributesPath(configured) = (%q, %v, %v)", p, ok, err)
	}

	// Empty configured string disables user source rather than falling back to XDG/HOME.
	emptyUserView := mustParseINIView(t, config.ScopeLocal, "empty.cfg", "[core]\n\texcludesFile =\n\tattributesFile =\n")
	if p, ok, err := repo.ResolveUserExcludesPath(ctx, emptyUserView, pctx, snap, repo.ProfileGit); err != nil || ok || p != "" {
		t.Fatalf("ResolveUserExcludesPath(empty string) = (%q, %v, %v)", p, ok, err)
	}
	if p, ok, err := repo.ResolveUserAttributesPath(ctx, emptyUserView, pctx, snap, repo.ProfileGit); err != nil || ok || p != "" {
		t.Fatalf("ResolveUserAttributesPath(empty string) = (%q, %v, %v)", p, ok, err)
	}

	// XDG_CONFIG_HOME fallback when unconfigured in view.
	if p, ok, err := repo.ResolveUserExcludesPath(ctx, nil, pctx, snap, repo.ProfileGit); err != nil || !ok || p != filepath.Join("/xdg/conf", "git", "ignore") {
		t.Fatalf("ResolveUserExcludesPath(XDG) = (%q, %v, %v)", p, ok, err)
	}
	if p, ok, err := repo.ResolveUserAttributesPath(ctx, nil, pctx, snap, repo.ProfileGit); err != nil || !ok || p != filepath.Join("/xdg/conf", "git", "attributes") {
		t.Fatalf("ResolveUserAttributesPath(XDG) = (%q, %v, %v)", p, ok, err)
	}

	// HOME fallback when XDG_CONFIG_HOME is unset or empty.
	homeOnly := host.NewEnvironment(host.EnvironmentOptions{
		Env:     map[string]string{"XDG_CONFIG_HOME": ""},
		HomeDir: opt.Of("/home/bob"),
	})
	if p, ok, err := repo.ResolveUserExcludesPath(ctx, nil, config.PathContext{}, homeOnly, repo.ProfileGit); err != nil || !ok || p != filepath.Join("/home/bob", ".config", "git", "ignore") {
		t.Fatalf("ResolveUserExcludesPath(HOME) = (%q, %v, %v)", p, ok, err)
	}
	if p, ok, err := repo.ResolveUserAttributesPath(ctx, nil, config.PathContext{}, homeOnly, repo.ProfileGit); err != nil || !ok || p != filepath.Join("/home/bob", ".config", "git", "attributes") {
		t.Fatalf("ResolveUserAttributesPath(HOME) = (%q, %v, %v)", p, ok, err)
	}

	// Absent when neither XDG_CONFIG_HOME nor HOME is supplied.
	if p, ok, err := repo.ResolveUserExcludesPath(ctx, nil, config.PathContext{}, host.Environment{}, repo.ProfileGit); err != nil || ok || p != "" {
		t.Fatalf("ResolveUserExcludesPath(empty env) = (%q, %v, %v)", p, ok, err)
	}

	// System attributes resolution: PrefixDir, PrefixDir ending in /etc, SystemConfigPath fallback, and GIT_ATTR_NOSYSTEM.
	if p, ok, err := repo.ResolveSystemAttributesPath(snap, repo.ProfileGit); err != nil || !ok || p != filepath.Join("/opt/git", "etc", "gitattributes") {
		t.Fatalf("ResolveSystemAttributesPath(prefix) = (%q, %v, %v)", p, ok, err)
	}
	etcPrefix := host.NewEnvironment(host.EnvironmentOptions{PrefixDir: opt.Of("/custom/etc")})
	if p, ok, err := repo.ResolveSystemAttributesPath(etcPrefix, repo.ProfileGit); err != nil || !ok || p != filepath.Join("/custom/etc", "gitattributes") {
		t.Fatalf("ResolveSystemAttributesPath(etc prefix) = (%q, %v, %v)", p, ok, err)
	}
	sysCfgFallback := host.NewEnvironment(host.EnvironmentOptions{SystemConfigPath: "/usr/local/etc/gitconfig"})
	if p, ok, err := repo.ResolveSystemAttributesPath(sysCfgFallback, repo.ProfileGit); err != nil || !ok || p != filepath.Join("/usr/local/etc", "gitattributes") {
		t.Fatalf("ResolveSystemAttributesPath(sysCfg fallback) = (%q, %v, %v)", p, ok, err)
	}
	noSys := host.NewEnvironment(host.EnvironmentOptions{
		Env:       map[string]string{"GIT_ATTR_NOSYSTEM": "1"},
		PrefixDir: opt.Of("/opt/git"),
	})
	if p, ok, err := repo.ResolveSystemAttributesPath(noSys, repo.ProfileGit); err != nil || ok || p != "" {
		t.Fatalf("ResolveSystemAttributesPath(GIT_ATTR_NOSYSTEM=1) = (%q, %v, %v)", p, ok, err)
	}
	badNoSys := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_ATTR_NOSYSTEM": "notabool"},
	})
	if _, _, err := repo.ResolveSystemAttributesPath(badNoSys, repo.ProfileGit); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveSystemAttributesPath(bad bool) = %v, want ErrInvalidConfig", err)
	}
}

func TestResolveDefaultAttrTreeAndAssembleAttrRuleSet(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-default-tree",
		"REQ-worktree-rules-default-tree-invalid",
		"REQ-worktree-rules-native-selection",
		"REQ-worktree-rules-isolated",
		"REQ-worktree-rules-objectmode",
	)

	ctx := context.Background()
	objs := newMemObjectStore(object.SHA1)
	treeExplicitAttr := mustBlob(t, objs, "*.txt tag=explicit\n")
	treeEnvAttr := mustBlob(t, objs, "*.txt tag=env\n")
	treeCfgAttr := mustBlob(t, objs, "*.txt tag=cfg\n")
	idxAttr := mustBlob(t, objs, "*.txt tag=index\n")

	explicitTree := mustTree(t, objs, treeEntrySpec{Name: ".gitattributes", Mode: object.ModeRegular, Object: treeExplicitAttr})
	envTree := mustTree(t, objs, treeEntrySpec{Name: ".gitattributes", Mode: object.ModeRegular, Object: treeEnvAttr})
	cfgTree := mustTree(t, objs, treeEntrySpec{Name: ".gitattributes", Mode: object.ModeRegular, Object: treeCfgAttr})

	trees := map[string]object.Tree{
		"explicit-ref": explicitTree,
		"env-ref":      envTree,
		"cfg-ref":      cfgTree,
	}
	resolver := repo.TreeResolverFunc(func(_ context.Context, spec string) (object.Tree, error) {
		tr, ok := trees[spec]
		if !ok {
			return nil, errors.New("unknown treeish " + spec)
		}
		return tr, nil
	})

	cfgView := mustParseINIView(t, config.ScopeLocal, "attr.cfg", "[attr]\n\ttree = cfg-ref\n")
	envWithSource := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_ATTR_SOURCE": "env-ref"},
	})

	// 1. Precedence: Explicit > GIT_ATTR_SOURCE > attr.tree.
	gotTree, ok, err := repo.ResolveDefaultAttrTree(ctx, opt.Of("explicit-ref"), envWithSource, cfgView, resolver)
	if err != nil || !ok || gotTree.ID() != explicitTree.ID() {
		t.Fatalf("Explicit precedence = (%v, %v, %v)", gotTree, ok, err)
	}
	gotTree, ok, err = repo.ResolveDefaultAttrTree(ctx, opt.Unset[string](), envWithSource, cfgView, resolver)
	if err != nil || !ok || gotTree.ID() != envTree.ID() {
		t.Fatalf("GIT_ATTR_SOURCE precedence = (%v, %v, %v)", gotTree, ok, err)
	}
	gotTree, ok, err = repo.ResolveDefaultAttrTree(ctx, opt.Unset[string](), host.Environment{}, cfgView, resolver)
	if err != nil || !ok || gotTree.ID() != cfgTree.ID() {
		t.Fatalf("attr.tree precedence = (%v, %v, %v)", gotTree, ok, err)
	}

	// 2. Invalid attr.tree is ignored, whereas invalid Explicit or GIT_ATTR_SOURCE (even empty "") fails with *attr.UnavailableError.
	badAttrView := mustParseINIView(t, config.ScopeLocal, "badattr.cfg", "[attr]\n\ttree = nonexistent\n")
	if tr, has, bErr := repo.ResolveDefaultAttrTree(ctx, opt.Unset[string](), host.Environment{}, badAttrView, resolver); bErr != nil || has || tr != nil {
		t.Fatalf("invalid attr.tree = (%v, %v, %v), want (nil, false, nil)", tr, has, bErr)
	}
	if _, _, bErr := repo.ResolveDefaultAttrTree(ctx, opt.Of("missing-spec"), host.Environment{}, cfgView, resolver); !errors.Is(bErr, attr.ErrUnavailable) {
		t.Fatalf("invalid explicit spec err = %v, want attr.ErrUnavailable", bErr)
	}
	emptyEnvSource := host.NewEnvironment(host.EnvironmentOptions{Env: map[string]string{"GIT_ATTR_SOURCE": ""}})
	if _, _, bErr := repo.ResolveDefaultAttrTree(ctx, opt.Unset[string](), emptyEnvSource, cfgView, resolver); !errors.Is(bErr, attr.ErrUnavailable) {
		t.Fatalf("empty GIT_ATTR_SOURCE err = %v, want attr.ErrUnavailable", bErr)
	}

	// 3. AssembleAttrRuleSet selection modes, user/system/local precedence, and ProfileIsolated vs ProfileGit.
	ws := mustWorkspaceWithFiles(t, object.SHA1, map[string]string{
		".gitattributes": "*.txt tag=worktree\n",
		"doc.txt":        "hello\n",
	})
	docBlob := mustBlob(t, objs, "hello\n")
	idx := mustIndexReader(t, object.SHA1,
		index.Entry{Path: ".gitattributes", Mode: object.ModeRegular, ID: idxAttr.ID()},
		index.Entry{Path: "doc.txt", Mode: object.ModeExecutable, ID: docBlob.ID()},
	)
	hostFiles := config.HostFileReaderFunc(func(_ context.Context, path string) ([]byte, bool, error) {
		switch path {
		case filepath.Join("/xdg", "git", "attributes"):
			return []byte("*.txt userattr=from-user tag=user\n"), true, nil
		case filepath.Join("/prefix", "etc", "gitattributes"):
			return []byte("*.txt sysattr=from-sys userattr=from-sys\n"), true, nil
		default:
			return nil, false, nil
		}
	})
	gitEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env:       map[string]string{"XDG_CONFIG_HOME": "/xdg"},
		PrefixDir: opt.Of("/prefix"),
	})
	localSrc := attr.NewBytesSource(attr.SourceLocal, "info/attributes", []byte("*.txt localattr=from-local\n"))

	// Default mode (worktree then index fallback, working-tree builtin_objectmode 100644).
	rsDefault, err := repo.AssembleAttrRuleSet(ctx, repo.AttrAssemblyOptions{
		Profile:      repo.ProfileGit,
		Selection:    repo.AttrSelectDefault,
		Env:          gitEnv,
		Workspace:    ws,
		Index:        idx,
		Objects:      objs,
		LocalSources: []attr.Source{localSrc},
		HostFiles:    hostFiles,
	})
	if err != nil {
		t.Fatalf("AssembleAttrRuleSet(Default): %v", err)
	}
	qDef, err := rsDefault.Query(ctx, "doc.txt", attr.SubjectFile, []string{"tag", "userattr", "sysattr", "localattr", "builtin_objectmode"})
	if err != nil {
		t.Fatalf("Query(Default): %v", err)
	}
	if qDef.Answers[0].State.Value() != "worktree" ||
		qDef.Answers[1].State.Value() != "from-user" ||
		qDef.Answers[2].State.Value() != "from-sys" ||
		qDef.Answers[3].State.Value() != "from-local" ||
		qDef.Answers[4].State.Value() != "100644" {
		t.Fatalf("Query(Default) answers = %+v", qDef.Answers)
	}

	// Checkout mode (index then worktree fallback, index builtin_objectmode 100755).
	rsCheckout, err := repo.AssembleAttrRuleSet(ctx, repo.AttrAssemblyOptions{
		Profile:   repo.ProfileGit,
		Selection: repo.AttrSelectCheckout,
		Env:       gitEnv,
		Workspace: ws,
		Index:     idx,
		Objects:   objs,
		HostFiles: hostFiles,
	})
	if err != nil {
		t.Fatalf("AssembleAttrRuleSet(Checkout): %v", err)
	}
	qCo, err := rsCheckout.Query(ctx, "doc.txt", attr.SubjectFile, []string{"tag", "builtin_objectmode"})
	if err != nil {
		t.Fatalf("Query(Checkout): %v", err)
	}
	if qCo.Answers[0].State.Value() != "index" || qCo.Answers[1].State.Value() != "100755" {
		t.Fatalf("Query(Checkout) answers = %+v", qCo.Answers)
	}

	// Cached mode uses index alone even when attr.tree is configured in view.
	rsCached, err := repo.AssembleAttrRuleSet(ctx, repo.AttrAssemblyOptions{
		Profile:      repo.ProfileGit,
		Selection:    repo.AttrSelectCached,
		View:         cfgView,
		TreeResolver: resolver,
		Workspace:    ws,
		Index:        idx,
		Objects:      objs,
	})
	if err != nil {
		t.Fatalf("AssembleAttrRuleSet(Cached): %v", err)
	}
	qCached, err := rsCached.Query(ctx, "doc.txt", attr.SubjectFile, []string{"tag", "builtin_objectmode"})
	if err != nil {
		t.Fatalf("Query(Cached): %v", err)
	}
	if qCached.Answers[0].State.Value() != "index" || qCached.Answers[1].State.Value() != "100755" {
		t.Fatalf("Query(Cached) answers = %+v", qCached.Answers)
	}

	// ProfileIsolated omits user/system sources and GIT_ATTR_SOURCE.
	rsIso, err := repo.AssembleAttrRuleSet(ctx, repo.AttrAssemblyOptions{
		Profile:   repo.ProfileIsolated,
		Selection: repo.AttrSelectDefault,
		Env:       gitEnv,
		Workspace: ws,
		Index:     idx,
		Objects:   objs,
		HostFiles: hostFiles,
	})
	if err != nil {
		t.Fatalf("AssembleAttrRuleSet(Isolated): %v", err)
	}
	qIso, err := rsIso.Query(ctx, "doc.txt", attr.SubjectFile, []string{"userattr", "sysattr"})
	if err != nil {
		t.Fatalf("Query(Isolated): %v", err)
	}
	if qIso.Answers[0].State.Mode() != attr.Unspecified || qIso.Answers[1].State.Mode() != attr.Unspecified {
		t.Fatalf("Query(Isolated) leaked host sources: %+v", qIso.Answers)
	}
}

func TestAssembleIgnoreMatcherSkipWorktreeFallbackAndIsolation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-ignore-fallback",
		"REQ-worktree-rules-isolated",
		"REQ-worktree-rules-user-files",
	)

	ctx := context.Background()
	objs := newMemObjectStore(object.SHA1)
	skipIgnoreBlob := mustBlob(t, objs, "*.gen\n")
	normalIgnoreBlob := mustBlob(t, objs, "*.non-skip\n")

	// Workspace has no .gitignore at root or sub/; index has skip-worktree .gitignore at root
	// and non-skip-worktree sub/.gitignore. Only the skip-worktree entry may act as fallback!
	ws := mustWorkspaceWithFiles(t, object.SHA1, map[string]string{
		"sub/keep.txt": "ok\n",
	})
	idx := mustIndexReader(t, object.SHA1,
		index.Entry{
			Path:  ".gitignore",
			Mode:  object.ModeRegular,
			ID:    skipIgnoreBlob.ID(),
			Flags: index.Flags{SkipWorktree: true},
		},
		index.Entry{
			Path:  "sub/.gitignore",
			Mode:  object.ModeRegular,
			ID:    normalIgnoreBlob.ID(),
			Flags: index.Flags{SkipWorktree: false},
		},
	)
	hostFiles := config.HostFileReaderFunc(func(_ context.Context, path string) ([]byte, bool, error) {
		if path == filepath.Join("/xdg", "git", "ignore") {
			return []byte("*.user-ign\n"), true, nil
		}
		return nil, false, nil
	})
	gitEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"XDG_CONFIG_HOME": "/xdg"},
	})
	localSrc := gitignore.NewBytesSource(gitignore.SourceLocal, "info/exclude", []byte("*.local-ign\n"))

	mGit, err := repo.AssembleIgnoreMatcher(ctx, repo.IgnoreAssemblyOptions{
		Profile:     repo.ProfileGit,
		Env:         gitEnv,
		Workspace:   ws,
		Index:       idx,
		Objects:     objs,
		HostFiles:   hostFiles,
		LocalSource: localSrc,
	})
	if err != nil {
		t.Fatalf("AssembleIgnoreMatcher(ProfileGit): %v", err)
	}

	for _, tc := range []struct {
		path string
		want bool
	}{
		{"artifact.gen", true},
		{"sub/file.non-skip", false},
		{"temp.user-ign", true},
		{"temp.local-ign", true},
	} {
		got, iErr := mGit.IsIgnored(ctx, tc.path, false)
		if iErr != nil || got != tc.want {
			t.Fatalf("mGit.IsIgnored(%q) = (%v, %v), want (%v, nil)", tc.path, got, iErr, tc.want)
		}
	}

	// ProfileIsolated omits user excludes even if core.excludesFile is set in view.
	userCfgView := mustParseINIView(t, config.ScopeLocal, "ign.cfg", "[core]\n\texcludesFile = /xdg/git/ignore\n")
	mIso, err := repo.AssembleIgnoreMatcher(ctx, repo.IgnoreAssemblyOptions{
		Profile:     repo.ProfileIsolated,
		View:        userCfgView,
		Env:         gitEnv,
		Workspace:   ws,
		Index:       idx,
		Objects:     objs,
		HostFiles:   hostFiles,
		LocalSource: localSrc,
	})
	if err != nil {
		t.Fatalf("AssembleIgnoreMatcher(ProfileIsolated): %v", err)
	}
	if ign, iErr := mIso.IsIgnored(ctx, "temp.user-ign", false); iErr != nil || ign {
		t.Fatalf("mIso.IsIgnored(temp.user-ign) = (%v, %v), want (false, nil)", ign, iErr)
	}
	if ign, iErr := mIso.IsIgnored(ctx, "temp.local-ign", false); iErr != nil || !ign {
		t.Fatalf("mIso.IsIgnored(temp.local-ign) = (%v, %v), want (true, nil)", ign, iErr)
	}
}

func TestAssembleAttrRuleSetWithDirectDefaultTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	objs := newMemObjectStore(object.SHA1)
	attrBlob := mustBlob(t, objs, "*.bin binary\n")
	defTree := mustTree(t, objs, treeEntrySpec{
		Name:   ".gitattributes",
		Mode:   object.ModeRegular,
		Object: attrBlob,
	})

	// DefaultTree supplies in-tree attributes directly without a TreeResolver!
	rs, err := repo.AssembleAttrRuleSet(ctx, repo.AttrAssemblyOptions{
		DefaultTree: defTree,
		Objects:     objs,
	})
	if err != nil {
		t.Fatalf("AssembleAttrRuleSet(DefaultTree): %v", err)
	}
	ans, err := rs.Query(ctx, "payload.bin", attr.SubjectFile, []string{"binary"})
	if err != nil || len(ans.Answers) != 1 || ans.Answers[0].State.Mode() != attr.Set {
		t.Fatalf("Query(DefaultTree) = (%+v, %v), want binary Set", ans, err)
	}

	// `:(optional)` user rule paths in ProfileGit resolve via HostFiles when PathContext.PathExists is nil!
	vFiles := map[string][]byte{
		"/virtual/present.attrs":  []byte("*.opt text\n"),
		"/virtual/present.ignore": []byte("*.opt-ign\n"),
	}
	vReader := config.HostFileReaderFunc(func(_ context.Context, p string) ([]byte, bool, error) {
		raw, ok := vFiles[p]
		return raw, ok, nil
	})

	optMissingView := mustParseINIView(t, config.ScopeGlobal, "g.cfg", "[core]\n\tattributesFile = :(optional)/virtual/absent.attrs\n\texcludesFile = :(optional)/virtual/absent.ignore\n")
	if _, err := repo.AssembleAttrRuleSet(ctx, repo.AttrAssemblyOptions{
		Profile:   repo.ProfileGit,
		View:      optMissingView,
		HostFiles: vReader,
	}); err != nil {
		t.Fatalf("AssembleAttrRuleSet(:(optional) missing via HostFiles): %v", err)
	}
	if _, err := repo.AssembleIgnoreMatcher(ctx, repo.IgnoreAssemblyOptions{
		Profile:   repo.ProfileGit,
		View:      optMissingView,
		HostFiles: vReader,
	}); err != nil {
		t.Fatalf("AssembleIgnoreMatcher(:(optional) missing via HostFiles): %v", err)
	}

	optPresentView := mustParseINIView(t, config.ScopeGlobal, "g.cfg", "[core]\n\tattributesFile = :(optional)/virtual/present.attrs\n\texcludesFile = :(optional)/virtual/present.ignore\n")
	rsOpt, err := repo.AssembleAttrRuleSet(ctx, repo.AttrAssemblyOptions{
		Profile:   repo.ProfileGit,
		View:      optPresentView,
		HostFiles: vReader,
	})
	if err != nil {
		t.Fatalf("AssembleAttrRuleSet(:(optional) present via HostFiles): %v", err)
	}
	ansOpt, err := rsOpt.Query(ctx, "readme.opt", attr.SubjectFile, []string{"text"})
	if err != nil || len(ansOpt.Answers) != 1 || ansOpt.Answers[0].State.Mode() != attr.Set {
		t.Fatalf("Query(:(optional) present attrs) = (%+v, %v), want text Set", ansOpt, err)
	}
	ignOpt, err := repo.AssembleIgnoreMatcher(ctx, repo.IgnoreAssemblyOptions{
		Profile:   repo.ProfileGit,
		View:      optPresentView,
		HostFiles: vReader,
	})
	if err != nil {
		t.Fatalf("AssembleIgnoreMatcher(:(optional) present via HostFiles): %v", err)
	}
	if ignored, iErr := ignOpt.IsIgnored(ctx, "tmp.opt-ign", false); iErr != nil || !ignored {
		t.Fatalf("IsIgnored(:(optional) present ignore) = (%v, %v), want (true, nil)", ignored, iErr)
	}
}
