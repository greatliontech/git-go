package clone_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/clone"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

var (
	_ clone.ConfigStore           = (*cfgremote.RepositoryConfigStore)(nil)
	_ clone.DirectoryConfigOpener = (*cfgremote.RepositoryConfigStore)(nil)
)

type memCloneConfigStore struct {
	defaultTemplateDir string
	defaultRemoteName  string
	defaultBranch      string
	subJobs            int
	hasSubJobs         bool
	recordedRemote     string
	recordedURL        string
	recordedBranch     string
}

func (m *memCloneConfigStore) DefaultTemplateDir(context.Context) (string, error) {
	return m.defaultTemplateDir, nil
}

func (m *memCloneConfigStore) ApplyInitialCloneConfig(context.Context, settings.InitialCloneConfigRequest) error {
	return nil
}

func (m *memCloneConfigStore) ReadCloneConfig(
	_ context.Context,
	req settings.ReadCloneConfigRequest,
) (settings.CloneConfigSnapshot, error) {
	var defBr reference.Name
	if m.defaultBranch != "" {
		bFull := m.defaultBranch
		if !strings.HasPrefix(bFull, "refs/heads/") {
			bFull = "refs/heads/" + bFull
		}
		defBr, _ = reference.NewName(bFull)
	}
	return settings.CloneConfigSnapshot{
		DefaultRemoteName:  m.defaultRemoteName,
		DefaultBranch:      defBr,
		SubmoduleJobs:      m.subJobs,
		HasSubmoduleJobs:   m.hasSubJobs,
		EffectiveSourceURL: req.RawSourceURL,
		PromisorAccept:     transport.DefaultPromisorAcceptOptions(),
	}, nil
}

func (m *memCloneConfigStore) ApplyFinalCloneConfig(
	_ context.Context,
	req settings.FinalCloneConfigRequest,
) ([]string, error) {
	m.recordedRemote = req.RemoteName
	m.recordedURL = req.RemoteURL
	m.recordedBranch = strings.TrimPrefix(req.Branch.String(), "refs/heads/")
	return []string{"remote." + req.RemoteName + ".url"}, nil
}

func TestCloneOptionsValidationEnumsProfilesTemplatesAndSparse(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-clone-options",
		"REQ-porcelain-clone-excluded-options",
		"REQ-porcelain-clone-compose",
		"REQ-porcelain-clone-guarantee",
		"REQ-porcelain-clone-compatible",
		"REQ-porcelain-clone-compatible-failure",
		"REQ-porcelain-clone-compatible-guarantee",
		"REQ-porcelain-clone-compatible-mechanism",
		"REQ-porcelain-clone-initial-config",
		"REQ-porcelain-clone-template",
		"REQ-porcelain-clone-sparse",
		"REQ-porcelain-clone-jobs",
		"REQ-porcelain-clone-submodule-inputs",
		"REQ-porcelain-compatible-selection",
	)

	ctx := context.Background()

	// 1. Enum Valid() and String() checks.
	if !clone.ProfileAtomic.Valid() || clone.ProfileAtomic.String() != "atomic" ||
		!clone.ProfileExactGit.Valid() || clone.ProfileExactGit.String() != "exact-git" ||
		clone.Profile(99).Valid() {
		t.Fatal("CloneProfile enum check failed")
	}
	if !clone.LocalAuto.Valid() || clone.LocalAuto.String() != "auto" ||
		clone.LocalExplicit.String() != "local" ||
		clone.LocalNoHardlinks.String() != "no-hardlinks" ||
		clone.LocalShared.String() != "shared" ||
		clone.LocalTransport.String() != "transport" ||
		clone.LocalCloneMode(99).Valid() {
		t.Fatal("LocalCloneMode enum check failed")
	}
	if !clone.BranchScopeDefault.Valid() || clone.BranchScopeDefault.String() != "default" ||
		!clone.BranchScopeSingle.Valid() || clone.BranchScopeSingle.String() != "single" ||
		!clone.BranchScopeAll.Valid() || clone.BranchScopeAll.String() != "all" ||
		clone.BranchScope(99).Valid() {
		t.Fatal("BranchScope enum check failed")
	}
	if !clone.ShallowSourceDefault.Valid() || clone.ShallowSourceDefault.String() != "default" ||
		!clone.ShallowSourceAllow.Valid() || clone.ShallowSourceAllow.String() != "allow" ||
		!clone.ShallowSourceReject.Valid() || clone.ShallowSourceReject.String() != "reject" ||
		clone.ShallowSourcePolicy(99).Valid() {
		t.Fatal("ShallowSourcePolicy enum check failed")
	}
	if !clone.SubmoduleFilterDefault.Valid() || clone.SubmoduleFilterDefault.String() != "default" ||
		!clone.SubmoduleFilterDisabled.Valid() || clone.SubmoduleFilterDisabled.String() != "disabled" ||
		!clone.SubmoduleFilterInherit.Valid() || clone.SubmoduleFilterInherit.String() != "inherit" ||
		clone.SubmoduleFilterPolicy(99).Valid() {
		t.Fatal("SubmoduleFilterPolicy enum check failed")
	}
	if clone.StepStatus(0).Valid() || clone.StepStatus(0).String() != "unset" ||
		!clone.StepCompleted.Valid() || clone.StepCompleted.String() != "completed" ||
		clone.StepSkipped.String() != "skipped" ||
		clone.StepFailed.String() != "failed" {
		t.Fatal("StepStatus enum check failed")
	}

	root := t.TempDir()
	srcDir := filepath.Join(root, "upstream.git")
	srcRepo, srcHeadID := seedLocalDiskRepo(t, srcDir, true, map[string]string{
		"README.md":      "root file\n",
		"sub/nested.txt": "nested file\n",
	})
	_ = gitdir.Close(srcRepo)

	cfg, hooks, dial := newDiskCloneConfigAndSubmoduleHooks()

	// 2. Option preflight rejection matrix.
	for _, bad := range []clone.Options{
		{Profile: clone.Profile(99), Source: srcDir, Destination: filepath.Join(root, "b1")},
		{LocalMode: clone.LocalCloneMode(99), Source: srcDir, Destination: filepath.Join(root, "b2")},
		{RefBackend: gitdir.RefBackend(99), Source: srcDir, Destination: filepath.Join(root, "b3")},
		{BranchScope: clone.BranchScope(99), Source: srcDir, Destination: filepath.Join(root, "b3a")},
		{ShallowSource: clone.ShallowSourcePolicy(99), Source: srcDir, Destination: filepath.Join(root, "b3b")},
		{SubmoduleFilter: clone.SubmoduleFilterPolicy(99), Source: srcDir, Destination: filepath.Join(root, "b3c")},
		{Source: srcDir},                         // missing Destination
		{Destination: filepath.Join(root, "b4")}, // missing Source
		{Source: srcDir, Destination: filepath.Join(root, "b5"), Transfer: remote.FetchTransferOptions{Depth: transport.DepthSpec{Deepen: -1}}},
		{Source: srcDir, Destination: filepath.Join(root, "b6"), LockWaitBound: -1},
		{Source: srcDir, Destination: filepath.Join(root, "b7"), Bare: true, SeparateGitDir: filepath.Join(root, "sep")},
		{Source: srcDir, Destination: filepath.Join(root, "b8"), Bare: true, NoCheckout: true},
		{Source: srcDir, Destination: filepath.Join(root, "b8t"), TemplateDir: root, NoTemplate: true},
		{Source: srcDir, Destination: filepath.Join(root, "b8c"), InitialConfig: []config.Entry{{Value: "v"}}},
		{Source: srcDir, Destination: filepath.Join(root, "b9"), Revision: "HEAD", Branch: "main"},
		{Source: srcDir, Destination: filepath.Join(root, "b9b"), BranchRef: reference.MustNewName("refs/remotes/origin/main")},
		{Source: srcDir, Destination: filepath.Join(root, "b10"), Revision: "HEAD", Mirror: true},
		{Source: srcDir, Destination: filepath.Join(root, "b10b"), RevisionID: srcHeadID, Mirror: true},
		{Source: srcDir, Destination: filepath.Join(root, "b11"), SubmoduleFilter: clone.SubmoduleFilterInherit},
		{Source: srcDir, Destination: filepath.Join(root, "b12"), RecurseSubmodules: true, SubmoduleFilter: clone.SubmoduleFilterInherit},
		{Source: srcDir, Destination: filepath.Join(root, "b13"), SubmoduleJobs: -1},
		{Source: srcDir, Destination: filepath.Join(root, "b14"), SubmoduleJobs: 2, SubmoduleJobsHostCPUs: true},
	} {
		if _, err := clone.Clone(ctx, bad); !errors.Is(err, clone.ErrInvalidOptions) {
			t.Fatalf("Clone(%+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}

	// 3. Template directory (`config` + non-part `hooks/custom-hook`) + `-c` InitialConfig + Cone Sparse (`/*` + `!/*/`).
	tmplDir := filepath.Join(root, "tmpl")
	if err := os.MkdirAll(filepath.Join(tmplDir, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmplDir, "config"), []byte("[clone]\n\tdefaultRemoteName = tmplremote\n[custom]\n\tfromTemplate = yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmplDir, "hooks", "custom-hook"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	sparseDest := filepath.Join(root, "sparse-clone")
	cOpts := clone.DefaultOptions()
	cOpts.Source = srcDir
	cOpts.Destination = sparseDest
	cOpts.Config = cfg
	cOpts.Submodule = hooks
	cOpts.Dial = dial
	cOpts.TemplateDir = tmplDir
	cOpts.InitialConfig = []config.Entry{
		{Key: config.MustParseKey("clone.defaultRemoteName"), Value: "origin-override"},
		{Key: config.MustParseKey("custom.flag"), Valueless: true},
	}
	cOpts.Sparse = true
	cRes, err := clone.Clone(ctx, cOpts)
	if err != nil {
		t.Fatalf("Clone(template + InitialConfig + Sparse): %v", err)
	}
	defer func() { _ = gitdir.Close(cRes.Repository) }()

	// NoTemplate: true suppresses DefaultTemplateDir from ConfigStore.
	noTmplDest := filepath.Join(root, "no-tmpl-clone")
	noTmplOpts := clone.DefaultOptions()
	noTmplOpts.Source = srcDir
	noTmplOpts.Destination = noTmplDest
	noTmplOpts.NoTemplate = true
	noTmplOpts.Config = &memCloneConfigStore{defaultTemplateDir: tmplDir}
	noTmplOpts.Dial = dial
	noTmplRes, err := clone.Clone(ctx, noTmplOpts)
	if err != nil {
		t.Fatalf("Clone(NoTemplate): %v", err)
	}
	_ = gitdir.Close(noTmplRes.Repository)
	if noTmplRes.TemplateDirUsed != "" {
		t.Fatalf("TemplateDirUsed = %q, want empty under NoTemplate", noTmplRes.TemplateDirUsed)
	}
	if _, sErr := os.Stat(filepath.Join(noTmplDest, ".git", "hooks", "custom-hook")); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("did not expect hooks/custom-hook under NoTemplate, stat err = %v", sErr)
	}

	// `-c clone.defaultRemoteName=origin-override` overrode template `tmplremote`!
	if cRes.Populate.RemoteName != "origin-override" {
		t.Fatalf("RemoteName = %q, want %q", cRes.Populate.RemoteName, "origin-override")
	}
	// Non-part template file `hooks/custom-hook` was copied!
	if _, sErr := os.Stat(filepath.Join(sparseDest, ".git", "hooks", "custom-hook")); sErr != nil {
		t.Fatalf("expected hooks/custom-hook from template: %v", sErr)
	}
	// Cone sparse-checkout materialized `README.md` at root and excluded `sub/nested.txt`!
	if _, sErr := os.Stat(filepath.Join(sparseDest, "README.md")); sErr != nil {
		t.Fatalf("expected root README.md in cone sparse checkout: %v", sErr)
	}
	if _, sErr := os.Stat(filepath.Join(sparseDest, "sub", "nested.txt")); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("expected sub/nested.txt excluded by cone sparse checkout, stat err = %v", sErr)
	}
	rawCfg, err := os.ReadFile(filepath.Join(sparseDest, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	lowerCfg := strings.ToLower(string(rawCfg))
	if !strings.Contains(lowerCfg, "worktreeconfig = true") || !strings.Contains(lowerCfg, "fromtemplate = yes") {
		t.Fatalf("unexpected .git/config contents:\n%s", rawCfg)
	}
	rawSparse, err := os.ReadFile(filepath.Join(sparseDest, ".git", "info", "sparse-checkout"))
	if err != nil || string(rawSparse) != "/*\n!/*/\n" {
		t.Fatalf("unexpected .git/info/sparse-checkout = (%q, %v)", rawSparse, err)
	}

	// 4. ProfileAtomic cleans up newly created destination when fetch/validation fails (`REQ-porcelain-clone-guarantee`),
	// whereas ProfileExactGit retains the openable repository and returns *CompatibleCheckoutError when post-publication checkout fails!
	atomicFailDest := filepath.Join(root, "atomic-fail")
	atomicOpts := clone.DefaultOptions()
	atomicOpts.Profile = clone.ProfileAtomic
	atomicOpts.Source = srcDir
	atomicOpts.Destination = atomicFailDest
	atomicOpts.Branch = "nonexistent-branch"
	atomicOpts.Dial = dial
	if _, aErr := clone.Clone(ctx, atomicOpts); aErr == nil {
		t.Fatal("expected ProfileAtomic clone of nonexistent branch to fail")
	}
	if _, sErr := os.Stat(atomicFailDest); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("expected ProfileAtomic to clean up %s, stat err = %v", atomicFailDest, sErr)
	}

	// Construct a bare local source repo whose `refs/heads/main` commit references a missing tree object:
	// local adoption (`LocalNoHardlinks`) copies the commit object and publishes the repository under ProfileExactGit,
	// and then initial checkout fails with *CompatibleCheckoutError while retaining the openable repository!
	badLocalDir := filepath.Join(root, "bad-local-src.git")
	badInitOpts := gitdir.DefaultInitOptions()
	badInitOpts.Bare = true
	badInitOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	badLocalRepo, err := gitdir.Init(ctx, badLocalDir, badInitOpts)
	if err != nil {
		t.Fatal(err)
	}
	missingTreeID, _ := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	lazyTree, _ := object.NewLazyObject(missingTreeID, object.KindTree, nil, badLocalRepo.Objects())
	actor := object.Identity{Name: "A", Email: "a@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	badCommit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      lazyTree.(object.Tree),
		Author:    actor,
		Committer: actor,
		Message:   object.NewStringContent("dangling tree commit\n"),
	})
	if err := badLocalRepo.Objects().Persist(ctx, badCommit); err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, badLocalRepo.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		Old:  reference.ExpectAny(),
		New:  reference.SetDirect(badCommit.ID()),
	}); err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(badLocalRepo)

	exactDest := filepath.Join(root, "exact-git-retained")
	exactOpts := clone.DefaultOptions()
	exactOpts.Profile = clone.ProfileExactGit
	exactOpts.Source = badLocalDir
	exactOpts.LocalMode = clone.LocalNoHardlinks
	exactOpts.Destination = exactDest
	exactOpts.Config = cfg
	exactOpts.Dial = dial
	_, exactErr := clone.Clone(ctx, exactOpts)
	var compatErr *clone.CompatibleCheckoutError
	if !errors.As(exactErr, &compatErr) {
		t.Fatalf("Clone(ProfileExactGit checkout failure) = %v, want *CompatibleCheckoutError", exactErr)
	}
	if compatErr.Repository == nil {
		t.Fatal("expected CompatibleCheckoutError.Repository != nil")
	}
	_ = gitdir.Close(compatErr.Repository)
	// Verify the retained repository on disk is genuinely openable and has HEAD pointing at refs/heads/main!
	reopened, oErr := gitdir.Open(ctx, filepath.Join(exactDest, ".git"), gitdir.DefaultOpenOptions())
	if oErr != nil {
		t.Fatalf("retained ProfileExactGit repository failed to open: %v", oErr)
	}
	defer func() { _ = gitdir.Close(reopened) }()
	headVal, lErr := reopened.References().Lookup(ctx, reference.MustNewName("HEAD"))
	if lErr != nil || !headVal.IsSymbolic() {
		t.Fatalf("retained ProfileExactGit HEAD = (%+v, %v)", headVal, lErr)
	}

	// 5. Non-bare directory Clone with explicit `Revision` and `RevisionID` and non-bare Clone of empty remote with non-"master" branch succeed without ErrCheckedOutBranch!
	revCloneDest := filepath.Join(root, "rev-clone")
	revCloneOpts := clone.DefaultOptions()
	revCloneOpts.Source = srcDir
	revCloneOpts.Destination = revCloneDest
	revCloneOpts.RevisionID = srcHeadID
	revCloneRes, err := clone.Clone(ctx, revCloneOpts)
	if err != nil {
		t.Fatalf("Clone(non-bare RevisionID): %v", err)
	}
	_ = gitdir.Close(revCloneRes.Repository)
	if !revCloneRes.Populate.HeadDetached || revCloneRes.Populate.HeadRef.TargetID() != srcHeadID {
		t.Fatalf("Clone(non-bare RevisionID) HEAD = %+v, want detached %s", revCloneRes.Populate.HeadRef, srcHeadID)
	}

	emptyBareDir := filepath.Join(root, "empty-upstream.git")
	emptyInit := gitdir.DefaultInitOptions()
	emptyInit.Bare = true
	emptyInit.InitialBranch = reference.MustNewName("refs/heads/main")
	emptyRepo, err := gitdir.Init(ctx, emptyBareDir, emptyInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(emptyRepo)

	emptyCloneDest := filepath.Join(root, "empty-nonbare")
	emptyCloneOpts := clone.DefaultOptions()
	emptyCloneOpts.Source = emptyBareDir
	emptyCloneOpts.Destination = emptyCloneDest
	emptyCloneRes, err := clone.Clone(ctx, emptyCloneOpts)
	if err != nil {
		t.Fatalf("Clone(non-bare empty remote with main branch): %v", err)
	}
	_ = gitdir.Close(emptyCloneRes.Repository)
	if !emptyCloneRes.Populate.EmptyRemote || emptyCloneRes.Populate.HeadRef.Target().String() != "refs/heads/main" {
		t.Fatalf("Clone(empty remote) HEAD = %+v, want unborn refs/heads/main", emptyCloneRes.Populate.HeadRef)
	}

	// 6. Custom non-`.gitconfig` ConfigStore substitution (`REQ-architecture-substitution-evidence`) & negative `submodule.fetchJobs` rejection!
	memCfg := &memCloneConfigStore{
		defaultRemoteName: "mem-origin",
		defaultBranch:     "trunk",
	}
	memCfgDest := filepath.Join(root, "mem-cfg-clone")
	memCfgOpts := clone.DefaultOptions()
	memCfgOpts.Source = srcDir
	memCfgOpts.Destination = memCfgDest
	memCfgOpts.Config = memCfg
	memCfgRes, err := clone.Clone(ctx, memCfgOpts)
	if err != nil {
		t.Fatalf("Clone(custom in-memory ConfigStore): %v", err)
	}
	_ = gitdir.Close(memCfgRes.Repository)
	if memCfg.recordedRemote != "mem-origin" || memCfg.recordedURL != srcDir || memCfg.recordedBranch != "main" {
		t.Fatalf("unexpected custom ConfigStore recorded state: %+v", memCfg)
	}

	badJobsCfg := &memCloneConfigStore{subJobs: -2, hasSubJobs: true}
	badJobsOpts := clone.DefaultOptions()
	badJobsOpts.Source = srcDir
	badJobsOpts.Destination = filepath.Join(root, "bad-jobs-clone")
	badJobsOpts.Config = badJobsCfg
	if _, err := clone.Clone(ctx, badJobsOpts); !errors.Is(err, clone.ErrInvalidOptions) {
		t.Fatalf("Clone(negative cfg submodule.fetchJobs) = %v, want ErrInvalidOptions", err)
	}

	// 7. `Config == nil` with `InitialConfig` or `Sparse` fails preflight with `*object.CapabilityUnavailableError` instead of silently dropping config!
	noCfgInit := clone.DefaultOptions()
	noCfgInit.Source = srcDir
	noCfgInit.Destination = filepath.Join(root, "no-cfg-init")
	noCfgInit.InitialConfig = []config.Entry{{Key: config.MustParseKey("custom.k"), Value: "v"}}
	if _, err := clone.Clone(ctx, noCfgInit); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Clone(Config==nil + InitialConfig) = %v, want ErrCapabilityUnavailable", err)
	}
	noCfgSparse := clone.DefaultOptions()
	noCfgSparse.Source = srcDir
	noCfgSparse.Destination = filepath.Join(root, "no-cfg-sparse")
	noCfgSparse.Sparse = true
	if _, err := clone.Clone(ctx, noCfgSparse); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Clone(Config==nil + Sparse) = %v, want ErrCapabilityUnavailable", err)
	}

	// 8. ProfileAtomic Clone with *RepositoryConfigStore carrying BaseSources (`init.defaultBranch = trunk`)
	//    and *RepositoryConfigStore using WithBackend(memStore, memStore) preserves opts.Config across staged init!
	ambigHeadDir := filepath.Join(root, "ambig-head-upstream.git")
	ambigInit := gitdir.DefaultInitOptions()
	ambigInit.Bare = true
	ambigInit.InitialBranch = reference.MustNewName("refs/heads/other")
	ambigRepo, err := gitdir.Init(ctx, ambigHeadDir, ambigInit)
	if err != nil {
		t.Fatal(err)
	}
	ambigTree := buildNestedTree(t, ctx, object.SHA1, ambigRepo.Objects(), map[string]string{"f.txt": "trunk\n"})
	ambigCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      ambigTree,
		Author:    actor,
		Committer: actor,
		Message:   object.NewStringContent("shared commit\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ambigRepo.Objects().Persist(ctx, ambigCommit); err != nil {
		t.Fatal(err)
	}
	for _, br := range []string{"refs/heads/other", "refs/heads/trunk"} {
		if err := reference.Apply(ctx, ambigRepo.References(), reference.Update{
			Name: reference.MustNewName(br),
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(ambigCommit.ID()),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Detach upstream HEAD at ambigCommit so branch selection relies on init.defaultBranch!
	if err := reference.Apply(ctx, ambigRepo.References(), reference.Update{
		Name:    reference.MustNewName("HEAD"),
		Old:     reference.ExpectAny(),
		New:     reference.SetDirect(ambigCommit.ID()),
		NoDeref: true,
	}); err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(ambigRepo)

	baseTrunkSrc, err := config.Parse([]byte("[init]\n\tdefaultBranch = trunk\n[clone]\n\tdefaultRemoteName = base-origin\n"), config.Origin{
		Scope: config.ScopeGlobal,
		Kind:  config.OriginKindValue,
		Name:  "mem:base-sources",
	})
	if err != nil {
		t.Fatal(err)
	}
	baseSourcesCfg := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		BaseSources: []config.Source{baseTrunkSrc},
	})
	baseCloneDest := filepath.Join(root, "base-sources-clone")
	baseCloneOpts := clone.DefaultOptions()
	baseCloneOpts.Profile = clone.ProfileAtomic
	baseCloneOpts.Source = ambigHeadDir
	baseCloneOpts.Destination = baseCloneDest
	baseCloneOpts.Config = baseSourcesCfg
	baseCloneOpts.Dial = dial
	baseCloneRes, err := clone.Clone(ctx, baseCloneOpts)
	if err != nil {
		t.Fatalf("Clone(ProfileAtomic + BaseSources): %v", err)
	}
	_ = gitdir.Close(baseCloneRes.Repository)
	if baseCloneRes.Populate.RemoteName != "base-origin" || baseCloneRes.Populate.HeadRef.Target().String() != "refs/heads/trunk" {
		t.Fatalf("Clone(BaseSources) = (remote=%q, head=%+v), want (base-origin, refs/heads/trunk)", baseCloneRes.Populate.RemoteName, baseCloneRes.Populate.HeadRef)
	}
	baseClonedRawCfg, err := os.ReadFile(filepath.Join(baseCloneDest, ".git", "config"))
	if err != nil || !strings.Contains(string(baseClonedRawCfg), `[remote "base-origin"]`) {
		t.Fatalf("expected [remote \"base-origin\"] in cloned .git/config, got (%q, %v)", baseClonedRawCfg, err)
	}

	memLocalSrc, err := config.Parse([]byte("[init]\n\tdefaultBranch = trunk\n[clone]\n\tdefaultRemoteName = backend-origin\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindValue,
		Name:  "mem:local-backend",
	})
	if err != nil {
		t.Fatal(err)
	}
	memBackend, err := config.NewMemStore(memLocalSrc)
	if err != nil {
		t.Fatal(err)
	}
	backendCfg := cfgremote.NewRepositoryConfigStore(cfgremote.DefaultRepositoryConfigStoreOptions()).WithBackend(memBackend, memBackend)
	backendCloneDest := filepath.Join(root, "with-backend-clone")
	backendCloneOpts := clone.DefaultOptions()
	backendCloneOpts.Profile = clone.ProfileAtomic
	backendCloneOpts.Source = ambigHeadDir
	backendCloneOpts.Destination = backendCloneDest
	backendCloneOpts.Config = backendCfg
	backendCloneOpts.Dial = dial
	backendCloneRes, err := clone.Clone(ctx, backendCloneOpts)
	if err != nil {
		t.Fatalf("Clone(ProfileAtomic + WithBackend): %v", err)
	}
	_ = gitdir.Close(backendCloneRes.Repository)
	if backendCloneRes.Populate.RemoteName != "backend-origin" || backendCloneRes.Populate.HeadRef.Target().String() != "refs/heads/trunk" {
		t.Fatalf("Clone(WithBackend) = (remote=%q, head=%+v), want (backend-origin, refs/heads/trunk)", backendCloneRes.Populate.RemoteName, backendCloneRes.Populate.HeadRef)
	}
	remsInBackend, err := backendCfg.ListRemotes(ctx, object.SHA1)
	if err != nil || len(remsInBackend) != 1 || remsInBackend[0].Name != "backend-origin" {
		t.Fatalf("expected final clone config persisted in memBackend, got (%+v, %v)", remsInBackend, err)
	}

	// 9. Bare and NoCheckout Clone with RecurseSubmodules: true succeed without SubmoduleHooks and record SubmoduleActive!
	bareSubDest := filepath.Join(root, "bare-recurse-sub.git")
	bareSubOpts := clone.DefaultOptions()
	bareSubOpts.Source = srcDir
	bareSubOpts.Destination = bareSubDest
	bareSubOpts.Bare = true
	bareSubOpts.RecurseSubmodules = true
	bareSubOpts.Config = cfg
	bareSubOpts.Dial = dial
	bareSubRes, err := clone.Clone(ctx, bareSubOpts)
	if err != nil {
		t.Fatalf("Clone(Bare + RecurseSubmodules without hooks): %v", err)
	}
	_ = gitdir.Close(bareSubRes.Repository)
	if !slices.Equal(bareSubRes.Populate.ProposedConfig.SubmoduleActive, []string{"."}) {
		t.Fatalf("Clone(Bare + RecurseSubmodules) SubmoduleActive = %v, want [\".\"]", bareSubRes.Populate.ProposedConfig.SubmoduleActive)
	}

	noCoSubDest := filepath.Join(root, "nocheckout-recurse-sub")
	noCoSubOpts := clone.DefaultOptions()
	noCoSubOpts.Source = srcDir
	noCoSubOpts.Destination = noCoSubDest
	noCoSubOpts.NoCheckout = true
	noCoSubOpts.RecurseSubmodules = true
	noCoSubOpts.Config = cfg
	noCoSubOpts.Dial = dial
	noCoSubRes, err := clone.Clone(ctx, noCoSubOpts)
	if err != nil {
		t.Fatalf("Clone(NoCheckout + RecurseSubmodules without hooks): %v", err)
	}
	_ = gitdir.Close(noCoSubRes.Repository)
	if !slices.Equal(noCoSubRes.Populate.ProposedConfig.SubmoduleActive, []string{"."}) {
		t.Fatalf("Clone(NoCheckout + RecurseSubmodules) SubmoduleActive = %v, want [\".\"]", noCoSubRes.Populate.ProposedConfig.SubmoduleActive)
	}
}
