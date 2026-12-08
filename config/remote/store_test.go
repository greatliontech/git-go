package remote_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

func mustFetchSpec(t *testing.T, raw string) refspec.Spec {
	t.Helper()
	sp, err := refspec.Parse(raw, refspec.ModeFetch, object.SHA1)
	if err != nil {
		t.Fatalf("refspec.Parse(%q): %v", raw, err)
	}
	return sp
}

func TestRepositoryConfigStoreRemoteLifecycleAndQueries(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-config",
		"REQ-porcelain-remote-list",
		"REQ-porcelain-remote-add",
		"REQ-porcelain-remote-rename",
		"REQ-porcelain-remote-remove",
		"REQ-porcelain-remote-set-head",
		"REQ-porcelain-remote-set-branches",
		"REQ-porcelain-remote-get-url",
		"REQ-porcelain-remote-set-url",
		"REQ-porcelain-fetch-groups",
		"REQ-porcelain-pull-config",
	)

	ctx := context.Background()

	// Nil context panics; nil store returns CapabilityUnavailableError.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected nil context panic")
			}
		}()
		var nilCtx context.Context
		var nilStore *cfgremote.RepositoryConfigStore
		_, _ = nilStore.ListRemotes(nilCtx, object.SHA1)
	}()

	var nilStore *cfgremote.RepositoryConfigStore
	if _, err := nilStore.ListRemotes(ctx, object.SHA1); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil store ListRemotes = %v, want ErrCapabilityUnavailable", err)
	}

	commonDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(commonDir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n[remotes]\n\tci = origin mirror\n[pull]\n\trebase = false\n\tff = only\n\ttwohead = ort\n\toctopus = octopus\n[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n\trebase = merges\n[branch \"feat\"]\n\tmergeOptions = --no-ff -s ort -X \"find-renames=60%\" --log=5 --signoff\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(commonDir, "remotes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(commonDir, "remotes", "legacy"), []byte("URL: https://example.com/legacy.git\nPull: refs/heads/main:refs/remotes/legacy/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	globalSrc, err := config.Parse([]byte("[remote]\n\tpushDefault = origin\n[url \"https://rewritten.example/\"]\n\tinsteadOf = gh:\n"), config.Origin{
		Scope: config.ScopeGlobal,
		Kind:  config.OriginKindFile,
		Name:  "global-gitconfig",
	})
	if err != nil {
		t.Fatal(err)
	}

	opts := cfgremote.DefaultRepositoryConfigStoreOptions()
	opts.CommonDir = commonDir
	opts.GitDir = commonDir
	opts.BaseSources = []config.Source{globalSrc}
	st := cfgremote.NewRepositoryConfigStore(opts)

	if err := st.AddRemoteConfig(ctx, settings.AddRemoteConfigRequest{
		Name:       "origin",
		URL:        "gh:org/repo.git",
		FetchSpecs: []refspec.Spec{mustFetchSpec(t, "+refs/heads/*:refs/remotes/origin/*")},
		TagMode:    opt.Of(settings.TagsNone),
		WaitBound:  time.Second,
	}); err != nil {
		t.Fatalf("AddRemoteConfig: %v", err)
	}

	rems, err := st.ListRemotes(ctx, object.SHA1)
	if err != nil {
		t.Fatalf("ListRemotes: %v", err)
	}
	if len(rems) != 2 || rems[0].Name != "legacy" || rems[1].Name != "origin" {
		t.Fatalf("ListRemotes = %+v, want [legacy origin]", rems)
	}
	if !slices.Equal(rems[1].FetchURLs, []string{"https://rewritten.example/org/repo.git"}) ||
		!slices.Equal(rems[1].PushURLs, []string{"https://rewritten.example/org/repo.git"}) {
		t.Fatalf("unexpected rewritten URLs: %+v", rems[1])
	}

	exists, isLegacy, err := st.HasConfiguredRemote(ctx, "legacy", object.SHA1)
	if err != nil || !exists || !isLegacy {
		t.Fatalf("HasConfiguredRemote(legacy) = (%v, %v, %v), want (true, true, nil)", exists, isLegacy, err)
	}

	// Self-rename of legacy file migrates to config and removes `.git/remotes/legacy`.
	if err := st.RenameRemoteConfig(ctx, settings.RenameRemoteConfigRequest{
		OldName:          "legacy",
		NewName:          "legacy",
		IsLegacySelf:     true,
		LegacyURLs:       []string{"https://example.com/legacy.git"},
		LegacyFetchSpecs: []refspec.Spec{mustFetchSpec(t, "+refs/heads/main:refs/remotes/legacy/main")},
		WaitBound:        time.Second,
	}); err != nil {
		t.Fatalf("RenameRemoteConfig(legacy self): %v", err)
	}
	if _, stErr := os.Stat(filepath.Join(commonDir, "remotes", "legacy")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected legacy file removed after self-rename, got %v", stErr)
	}

	grpMembers, grpOK, err := st.LookupRemoteGroup(ctx, "ci")
	if err != nil || !grpOK || !slices.Equal(grpMembers, []string{"origin", "mirror"}) {
		t.Fatalf("LookupRemoteGroup(ci) = (%v, %v, %v)", grpMembers, grpOK, err)
	}

	defRem, err := st.SelectDefaultRemote(ctx, "refs/heads/main", false)
	if err != nil || defRem != "origin" {
		t.Fatalf("SelectDefaultRemote = (%q, %v), want origin", defRem, err)
	}

	pullMain, err := st.ResolvePullConfig(ctx, "main")
	if err != nil || !pullMain.HasRebaseMode || pullMain.RebaseMode != settings.PullRebaseMerges ||
		!pullMain.HasPullFastForward || pullMain.PullFastForward != settings.FFOnly ||
		pullMain.HasMergeFastForward || !slices.Equal(pullMain.TwoheadStrategies, []string{"ort"}) ||
		pullMain.SequenceTwoheadStrategy != "ort" || !slices.Equal(pullMain.OctopusStrategies, []string{"octopus"}) {
		t.Fatalf("ResolvePullConfig(main) = (%+v, err=%v)", pullMain, err)
	}
	pullFeat, err := st.ResolvePullConfig(ctx, "feat")
	if err != nil || !pullFeat.HasPullFastForward || pullFeat.PullFastForward != settings.FFOnly ||
		!pullFeat.HasMergeFastForward || pullFeat.MergeFastForward != settings.FFNo ||
		!slices.Equal(pullFeat.BranchStrategies, []string{"ort"}) ||
		!slices.Equal(pullFeat.BranchStrategyOptions, []string{"find-renames=60%"}) ||
		!pullFeat.HasSignoff || !pullFeat.Signoff || pullFeat.LogCount != 5 {
		t.Fatalf("ResolvePullConfig(feat) = (%+v, err=%v)", pullFeat, err)
	}
	// Multi-valued `branch.feat.mergeOptions` resets prior booleans cleanly, and multi-valued `pull.twohead` uses first entry for sequence and last entry for merge.
	noPullFFDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(noPullFFDir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n[pull]\n\ttwohead = ours recursive\n\ttwohead = ort\n[merge]\n\tff = only\n[branch \"feat\"]\n\tmergeOptions = --squash --commit --signoff --no-verify\n\tmergeOptions = --no-ff --strategy-option='subtree=sub dir'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noPullFFStore := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		CommonDir: noPullFFDir,
		GitDir:    noPullFFDir,
	})
	multiPull, err := noPullFFStore.ResolvePullConfig(ctx, "feat")
	if err != nil || multiPull.HasPullFastForward || !multiPull.HasMergeFastForward || multiPull.MergeFastForward != settings.FFNo ||
		!slices.Equal(multiPull.BranchStrategyOptions, []string{"subtree=sub dir"}) ||
		multiPull.SequenceTwoheadStrategy != "ours" || !slices.Equal(multiPull.TwoheadStrategies, []string{"ort"}) ||
		multiPull.Squash || multiPull.HasSquash || multiPull.Commit || multiPull.HasCommit ||
		multiPull.Signoff || multiPull.HasSignoff || multiPull.NoVerify || multiPull.HasNoVerify {
		t.Fatalf("ResolvePullConfig(multi-entry reset) = (%+v, err=%v)", multiPull, err)
	}

	rawURLs, err := st.ReadRawRemoteURLs(ctx, "origin", false)
	if err != nil || !slices.Equal(rawURLs, []string{"gh:org/repo.git"}) {
		t.Fatalf("ReadRawRemoteURLs = (%v, %v)", rawURLs, err)
	}
	if err := st.WriteRawRemoteURLs(ctx, settings.WriteRemoteURLsRequest{
		RemoteName: "origin",
		ReplaceAll: true,
		URLs:       []string{"https://example.com/new.git"},
		WaitBound:  time.Second,
	}); err != nil {
		t.Fatalf("WriteRawRemoteURLs: %v", err)
	}
	if err := st.SetRemoteBranchesConfig(ctx, settings.SetRemoteBranchesRequest{
		RemoteName: "origin",
		Specs:      []refspec.Spec{mustFetchSpec(t, "+refs/heads/dev:refs/remotes/origin/dev")},
		WaitBound:  time.Second,
	}); err != nil {
		t.Fatalf("SetRemoteBranchesConfig: %v", err)
	}
	if err := st.SetBranchUpstreamConfig(ctx, settings.SetBranchUpstreamRequest{
		Branch:     "dev",
		RemoteName: "origin",
		MergeRef:   reference.MustNewName("refs/heads/dev"),
		WaitBound:  time.Second,
	}); err != nil {
		t.Fatalf("SetBranchUpstreamConfig: %v", err)
	}

	trkMap, err := st.ResolveBranchTracking(ctx)
	if err != nil || trkMap.BranchRemote["dev"] != "origin" ||
		!slices.Equal(trkMap.BranchMerge["dev"], []reference.Name{reference.MustNewName("refs/heads/dev")}) ||
		trkMap.BranchRebase["main"] != settings.PullRebaseMerges ||
		trkMap.PushDefaultRemote != "origin" || trkMap.PushDefaultScope != config.ScopeGlobal {
		t.Fatalf("ResolveBranchTracking = (%+v, err=%v)", trkMap, err)
	}

	// Rename origin -> upstream and then remove legacy.
	if err := st.RenameRemoteConfig(ctx, settings.RenameRemoteConfigRequest{
		OldName:              "origin",
		NewName:              "upstream",
		RewrittenFetchSpecs:  []refspec.Spec{mustFetchSpec(t, "+refs/heads/dev:refs/remotes/upstream/dev")},
		ReplaceFetch:         true,
		UpdatedBranchRemotes: []string{"main", "dev"},
		WaitBound:            time.Second,
	}); err != nil {
		t.Fatalf("RenameRemoteConfig(origin->upstream): %v", err)
	}
	if err := st.RemoveRemoteConfig(ctx, settings.RemoveRemoteConfigRequest{
		Name:      "legacy",
		WaitBound: time.Second,
	}); err != nil {
		t.Fatalf("RemoveRemoteConfig(legacy): %v", err)
	}
	remsAfter, err := st.ListRemotes(ctx, object.SHA1)
	if err != nil || len(remsAfter) != 1 || remsAfter[0].Name != "upstream" {
		t.Fatalf("ListRemotes after rename+remove = (%+v, %v), want [upstream]", remsAfter, err)
	}
}

func TestRepositoryConfigStoreCloneTemplatesPromisorAndSparse(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-clone-template",
		"REQ-porcelain-clone-initial-config",
		"REQ-porcelain-clone-config",
		"REQ-porcelain-clone-sparse",
		"REQ-porcelain-clone-bundles",
		"REQ-porcelain-fetch-promisor",
	)

	ctx := context.Background()
	tmplDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmplDir, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmplDir, "hooks", "pre-commit.sample"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmplDir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tbare = false\n[extensions]\n\tobjectformat = sha1\n[clone]\n\tdefaultRemoteName = upstream\n[fetch]\n\tnegotiationAlgorithm = skipping\n\tunpackLimit = 123\n\tshowForcedUpdates = true\n\tfsckObjects = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "config"), []byte("[core]\n\trepositoryformatversion = 1\n\tbare = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := cfgremote.DefaultRepositoryConfigStoreOptions()
	opts.DefaultTemplateDir = tmplDir
	preStage := cfgremote.NewRepositoryConfigStore(opts)
	st := preStage.WithDirectories(repoDir, repoDir)

	usedDir, err := preStage.DefaultTemplateDir(ctx)
	if err != nil || usedDir != tmplDir {
		t.Fatalf("DefaultTemplateDir = (%q, %v), want %q", usedDir, err, tmplDir)
	}
	extraFiles, tmplCfgBytes, err := gitdir.LoadTemplateDir(ctx, usedDir)
	if err != nil {
		t.Fatalf("gitdir.LoadTemplateDir: %v", err)
	}
	if len(extraFiles) != 1 || extraFiles[0].Path != "hooks/pre-commit.sample" || len(tmplCfgBytes) == 0 {
		t.Fatalf("unexpected template load result: files=%+v cfgLen=%d", extraFiles, len(tmplCfgBytes))
	}

	if err := st.ApplyInitialCloneConfig(ctx, settings.InitialCloneConfigRequest{
		TemplateConfig: tmplCfgBytes,
		InitialEntries: []config.Entry{
			{Key: config.MustParseKey("submodule.fetchJobs"), Value: "4"},
			{Key: config.MustParseKey("transfer.bundleURI"), Value: "true"},
		},
		WaitBound: time.Second,
	}); err != nil {
		t.Fatalf("ApplyInitialCloneConfig: %v", err)
	}

	// Verify template [core] bare = false / repositoryformatversion = 0 and [extensions] were NOT appended!
	rawAfterInitCfg, err := os.ReadFile(filepath.Join(repoDir, "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawAfterInitCfg), "bare = false") || strings.Contains(string(rawAfterInitCfg), "objectformat = sha1") {
		t.Fatalf("ApplyInitialCloneConfig leaked template layout header keys into repo config:\n%s", string(rawAfterInitCfg))
	}

	ftSnap, err := st.ResolveFetchTransferConfig(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatalf("ResolveFetchTransferConfig: %v", err)
	}
	if ftSnap.Negotiation != transport.NegotiationSkipping || ftSnap.UnpackLimit != 123 || !ftSnap.ShowForcedUpdates || !ftSnap.EnableObjectCheck {
		t.Fatalf("unexpected ResolveFetchTransferConfig: %+v", ftSnap)
	}

	cloneSnap, err := st.ReadCloneConfig(ctx, settings.ReadCloneConfigRequest{
		RawSourceURL: "https://example.com/repo.git",
		Format:       object.SHA1,
	})
	if err != nil {
		t.Fatalf("ReadCloneConfig: %v", err)
	}
	if cloneSnap.DefaultRemoteName != "upstream" || !cloneSnap.HasSubmoduleJobs || cloneSnap.SubmoduleJobs != 4 || !cloneSnap.BundleURIEnabled {
		t.Fatalf("unexpected ReadCloneConfig: %+v", cloneSnap)
	}

	// Pre-stage ReadCloneConfig on unbound store (`preStage`) merges TemplateConfig + `-c` InitialEntries using full longest-prefix `insteadOf`!
	preSnap, err := preStage.ReadCloneConfig(ctx, settings.ReadCloneConfigRequest{
		TemplateConfig: []byte("[url \"https://corp.example/\"]\n\tinsteadOf = gh:\n"),
		InitialEntries: []config.Entry{
			{Key: config.MustParseKey("url./var/local/mirrors/team/.insteadOf"), Value: "gh:team/"},
			{Key: config.MustParseKey("clone.rejectShallow"), Value: "true"},
		},
		RawSourceURL: "gh:team/repo",
		Format:       object.SHA1,
	})
	if err != nil {
		t.Fatalf("pre-stage ReadCloneConfig: %v", err)
	}
	if !preSnap.HasRejectShallow || !preSnap.RejectShallow || preSnap.EffectiveSourceURL != "/var/local/mirrors/team/repo" || preSnap.SourceURLOrigin.Kind == "" {
		t.Fatalf("unexpected pre-stage ReadCloneConfig: %+v", preSnap)
	}
	emptyPreSnap, err := st.WithDirectories("", "").ReadCloneConfig(ctx, settings.ReadCloneConfigRequest{
		RawSourceURL: "https://example.com/repo.git",
		Format:       object.SHA1,
	})
	if err != nil || emptyPreSnap.DefaultRemoteName != "origin" || emptyPreSnap.HasSubmoduleJobs {
		t.Fatalf("expected unbound WithDirectories(\"\",\"\") not to read repoDir/config, got %+v err=%v", emptyPreSnap, err)
	}

	edited, err := st.ApplyFinalCloneConfig(ctx, settings.FinalCloneConfigRequest{
		EnableSparseCone: true,
		RemoteName:       cloneSnap.DefaultRemoteName,
		RemoteURL:        "https://example.com/repo.git",
		FetchSpecs:       []refspec.Spec{mustFetchSpec(t, "+refs/heads/*:refs/remotes/upstream/*")},
		Promisor:         true,
		PartialFilter:    "blob:none",
		PromisorEdits: []transport.ProposedPromisorEdit{
			{RemoteName: cloneSnap.DefaultRemoteName, Field: transport.PromisorConfigToken, Value: "tok1"},
		},
		BundleURI:           "https://bundles.example/list",
		BundleCreationToken: opt.Of[uint64](42),
		Branch:              reference.MustNewName("refs/heads/main"),
		BranchRemote:        cloneSnap.DefaultRemoteName,
		BranchMerge:         reference.MustNewName("refs/heads/main"),
		SubmoduleActive:     []string{"."},
		SubmoduleRecurse:    true,
		WaitBound:           time.Second,
	})
	if err != nil {
		t.Fatalf("ApplyFinalCloneConfig: %v", err)
	}
	if len(edited) == 0 {
		t.Fatalf("expected non-empty edited keys from ApplyFinalCloneConfig")
	}
	finalFetchCfg, err := st.ResolveFetchConfig(ctx, object.SHA1, nil)
	if err != nil || finalFetchCfg.ConfiguredBundleURI != "https://bundles.example/list" || !finalFetchCfg.HasSavedBundleToken || finalFetchCfg.SavedBundleToken != 42 {
		t.Fatalf("ResolveFetchConfig after ApplyFinalCloneConfig = (%+v, %v), want SavedBundleToken=42", finalFetchCfg, err)
	}
	// ApplyPromisorAndBundleEdits formats uint64 BundleCreationToken (including 0 when set).
	if _, err := st.ApplyPromisorAndBundleEdits(ctx, settings.PromisorAndBundleEditRequest{
		BundleCreationToken: opt.Of[uint64](0),
		WaitBound:           time.Second,
	}); err != nil {
		t.Fatalf("ApplyPromisorAndBundleEdits(token=0): %v", err)
	}
	zeroTokCfg, err := st.ResolveFetchConfig(ctx, object.SHA1, nil)
	if err != nil || !zeroTokCfg.HasSavedBundleToken || zeroTokCfg.SavedBundleToken != 0 {
		t.Fatalf("ResolveFetchConfig after token=0 edit = (%+v, %v), want SavedBundleToken=0", zeroTokCfg, err)
	}
	// OpenCloneSession preserves BaseSources when rebinding directories and preserves custom SourceLoader/Editor backends.
	baseTrunkSrc, err := config.Parse([]byte("[init]\n\tdefaultBranch = trunk\n"), config.Origin{
		Scope: config.ScopeGlobal,
		Kind:  config.OriginKindValue,
		Name:  "mem:base-trunk",
	})
	if err != nil {
		t.Fatal(err)
	}
	baseCfg := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		BaseSources: []config.Source{baseTrunkSrc},
	})
	sessionDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sessionDir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirSess := baseCfg.OpenCloneSession(sessionDir, sessionDir)
	sessSnap, err := dirSess.ReadCloneConfig(ctx, settings.ReadCloneConfigRequest{Format: object.SHA1})
	if err != nil || sessSnap.DefaultBranch.String() != "refs/heads/trunk" {
		t.Fatalf("OpenCloneSession(BaseSources).ReadCloneConfig = (%+v, %v), want DefaultBranch=refs/heads/trunk", sessSnap, err)
	}
	memBackend, err := config.NewMemStore()
	if err != nil {
		t.Fatal(err)
	}
	backendCfg := baseCfg.WithBackend(memBackend, memBackend)
	backendSess := backendCfg.OpenCloneSession(sessionDir, sessionDir)
	if _, err := backendSess.ApplyFinalCloneConfig(ctx, settings.FinalCloneConfigRequest{
		RemoteName: "origin",
		RemoteURL:  "https://example.com/mem.git",
		WaitBound:  time.Second,
	}); err != nil {
		t.Fatalf("OpenCloneSession(WithBackend).ApplyFinalCloneConfig: %v", err)
	}
	backendRems, err := backendCfg.ListRemotes(ctx, object.SHA1)
	if err != nil || len(backendRems) != 1 || backendRems[0].Name != "origin" {
		t.Fatalf("expected OpenCloneSession(WithBackend) to write to memBackend, got (%+v, %v)", backendRems, err)
	}
	// ApplyFinalCloneConfig writes ScopeLocal + ScopeWorktree config only; physical info/sparse-checkout is owned by clone layout execution.
	if _, stErr := os.Stat(filepath.Join(repoDir, "config.worktree")); stErr != nil {
		t.Fatalf("expected config.worktree written by ApplyFinalCloneConfig, got %v", stErr)
	}
	if _, stErr := os.Stat(filepath.Join(repoDir, "info", "sparse-checkout")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("ApplyFinalCloneConfig must not write physical info/sparse-checkout directly, got %v", stErr)
	}
}

func TestRepositoryConfigStoreOverPureMemStoreAndPromisorEdits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	localSrc, err := config.Parse([]byte("[include]\n\tpath = /virtual/remotes.cfg\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindValue,
		Name:  "mem:local",
	})
	if err != nil {
		t.Fatal(err)
	}
	incSrc, err := config.Parse([]byte("[remote \"upstream\"]\n\turl = https://upstream.example/repo.git\n\tfetch = +refs/heads/*:refs/remotes/upstream/*\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindValue,
		Name:  "mem:remotes",
	})
	if err != nil {
		t.Fatal(err)
	}
	mem, err := config.NewMemStore(localSrc)
	if err != nil {
		t.Fatal(err)
	}
	store := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		IncludeLoader: config.IncludeLoaderFunc(func(_ context.Context, _ config.Origin, _, targetPath string) (config.IncludeLoadResult, error) {
			if targetPath == "/virtual/remotes.cfg" {
				return config.IncludeLoadResult{Entries: incSrc.Entries, Permitted: true, Found: true}, nil
			}
			return config.IncludeLoadResult{Permitted: true, Found: false}, nil
		}),
	}).WithBackend(mem, mem)

	// ListRemotes expands [include] on reload over pure MemStore (CommonDir == "").
	rems, err := store.ListRemotes(ctx, object.SHA1)
	if err != nil || len(rems) != 1 || rems[0].Name != "upstream" {
		t.Fatalf("ListRemotes(MemStore + include) = (%+v, %v), want [upstream]", rems, err)
	}

	// AddRemoteConfig + SetBranchUpstreamConfig mutate MemStore directly without disk files!
	if err := store.AddRemoteConfig(ctx, settings.AddRemoteConfigRequest{
		Name:       "origin",
		URL:        "https://origin.example/repo.git",
		FetchSpecs: []refspec.Spec{mustFetchSpec(t, "+refs/heads/*:refs/remotes/origin/*")},
		WaitBound:  time.Second,
	}); err != nil {
		t.Fatalf("AddRemoteConfig(MemStore): %v", err)
	}
	if err := store.SetBranchUpstreamConfig(ctx, settings.SetBranchUpstreamRequest{
		Branch:     "main",
		RemoteName: "origin",
		MergeRef:   reference.MustNewName("refs/heads/main"),
		WaitBound:  time.Second,
	}); err != nil {
		t.Fatalf("SetBranchUpstreamConfig(MemStore): %v", err)
	}
	remsAfter, err := store.ListRemotes(ctx, object.SHA1)
	if err != nil || len(remsAfter) != 2 || remsAfter[0].Name != "origin" || remsAfter[1].Name != "upstream" {
		t.Fatalf("ListRemotes after AddRemoteConfig = (%+v, %v)", remsAfter, err)
	}

	// ProposePromisorEdits and ProposePartialCloneRegistration populate Edits cleanly.
	edits, err := cfgremote.ProposePromisorEdits([]transport.ProposedPromisorEdit{
		{RemoteName: "origin", Field: transport.PromisorConfigPromisor, Value: "true"},
		{RemoteName: "origin", Field: transport.PromisorConfigPartialCloneFilter, Value: "blob:none"},
	})
	if err != nil || len(edits) != 2 {
		t.Fatalf("ProposePromisorEdits = (%+v, %v), want 2 edits", edits, err)
	}
	reg := cfgremote.ProposePartialCloneRegistration(cfgremote.Config{Name: "origin"}, "blob:none")
	if len(reg.Edits) != 4 {
		t.Fatalf("ProposePartialCloneRegistration = %+v, want 4 edits", reg)
	}

	// Split-backend (`CommonDir != ""` + `SourceLoader`/`Editor`) routes ApplyFinalCloneConfig to `Editor`
	// and evaluates `[includeIf "onbranch:..."]` by default!
	splitGitDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(splitGitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(splitGitDir, "onmain.inc"), []byte("[remote \"condrem\"]\n\turl = https://cond.example/repo.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	splitInitSrc, err := config.Parse([]byte("[includeIf \"onbranch:main\"]\n\tpath = onmain.inc\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  filepath.Join(splitGitDir, "config"),
	})
	if err != nil {
		t.Fatal(err)
	}
	splitMem, err := config.NewMemStore(splitInitSrc)
	if err != nil {
		t.Fatal(err)
	}
	splitStore := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		CommonDir:    splitGitDir,
		GitDir:       splitGitDir,
		SourceLoader: splitMem,
		Editor:       splitMem,
	})
	condRems, err := splitStore.ListRemotes(ctx, object.SHA1)
	if err != nil || len(condRems) != 1 || condRems[0].Name != "condrem" {
		t.Fatalf("splitStore.ListRemotes([includeIf onbranch:main]) = (%+v, %v), want [condrem]", condRems, err)
	}
	if _, err := splitStore.ApplyFinalCloneConfig(ctx, settings.FinalCloneConfigRequest{
		EnableSparseCone: true,
		RemoteName:       "origin",
		RemoteURL:        "https://origin.example/cloned.git",
		FetchSpecs:       []refspec.Spec{mustFetchSpec(t, "+refs/heads/*:refs/remotes/origin/*")},
		Promisor:         true,
		PartialFilter:    "blob:none",
		Branch:           reference.MustNewName("refs/heads/main"),
		BranchRemote:     "origin",
		BranchMerge:      reference.MustNewName("refs/heads/main"),
		WaitBound:        time.Second,
	}); err != nil {
		t.Fatalf("splitStore.ApplyFinalCloneConfig: %v", err)
	}
	// Config edits went to `splitMem`, NOT `<splitGitDir>/config` or `<splitGitDir>/info/sparse-checkout`!
	if _, stErr := os.Stat(filepath.Join(splitGitDir, "config")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("splitStore.ApplyFinalCloneConfig unexpectedly wrote <CommonDir>/config: %v", stErr)
	}
	if _, stErr := os.Stat(filepath.Join(splitGitDir, "info", "sparse-checkout")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("splitStore.ApplyFinalCloneConfig unexpectedly wrote <GitDir>/info/sparse-checkout: %v", stErr)
	}
	afterSplitRems, err := splitStore.ListRemotes(ctx, object.SHA1)
	if err != nil || len(afterSplitRems) != 2 || afterSplitRems[0].Name != "condrem" || afterSplitRems[1].Name != "origin" {
		t.Fatalf("splitStore.ListRemotes after ApplyFinalCloneConfig = (%+v, %v), want [condrem origin]", afterSplitRems, err)
	}

	// ResolveFetchTransferConfig and ResolveFetchConfig forward `PathContext` (`~/...`) and `HostFiles`!
	skipID, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	tildeSrc, err := config.Parse([]byte("[transfer]\n\tfsckObjects = true\n[fetch \"fsck\"]\n\tskipList = ~/skip.txt\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindValue,
		Name:  "mem:tilde",
	})
	if err != nil {
		t.Fatal(err)
	}
	tildeMem, err := config.NewMemStore(tildeSrc)
	if err != nil {
		t.Fatal(err)
	}
	tildeStore := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		SourceLoader: tildeMem,
		PathContext:  config.PathContext{Home: opt.Of("/virtual/home")},
		HostFiles: config.HostFileReaderFunc(func(_ context.Context, p string) ([]byte, bool, error) {
			if p == "/virtual/home/skip.txt" {
				return []byte(skipID.String() + "\n"), true, nil
			}
			return nil, false, nil
		}),
	})
	tildeFT, err := tildeStore.ResolveFetchTransferConfig(ctx, object.SHA1, nil)
	if err != nil || !tildeFT.EnableObjectCheck || !tildeFT.ObjectCheck.SkipIDs[skipID] {
		t.Fatalf("ResolveFetchTransferConfig(~/skip.txt via PathContext+HostFiles) = (%+v, err=%v)", tildeFT, err)
	}
	if _, err := tildeStore.ResolveFetchConfig(ctx, object.SHA1, nil); err != nil {
		t.Fatalf("ResolveFetchConfig(~/skip.txt via PathContext+HostFiles): %v", err)
	}

	// ResolveBranchTracking clears lower-scope BranchRebase when overridden by an invalid local branch.<name>.rebase value.
	globalRebaseSrc, err := config.Parse([]byte("[branch \"main\"]\n\trebase = true\n"), config.Origin{Scope: config.ScopeGlobal})
	if err != nil {
		t.Fatal(err)
	}
	localBadRebaseSrc, err := config.Parse([]byte("[branch \"main\"]\n\trebase = not-a-valid-mode\n"), config.Origin{Scope: config.ScopeLocal})
	if err != nil {
		t.Fatal(err)
	}
	badRebaseMem, err := config.NewMemStore(localBadRebaseSrc)
	if err != nil {
		t.Fatal(err)
	}
	badRebaseStore := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		BaseSources:  []config.Source{globalRebaseSrc},
		SourceLoader: badRebaseMem,
	})
	trMap, err := badRebaseStore.ResolveBranchTracking(ctx)
	if err != nil {
		t.Fatalf("ResolveBranchTracking: %v", err)
	}
	if _, exists := trMap.BranchRebase["main"]; exists {
		t.Fatalf("expected invalid local branch.main.rebase to clear inherited global rebase, got %v", trMap.BranchRebase["main"])
	}
}

func TestDefaultTemplateDirHonorsProtectedViewAndExpandsTilde(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	globalSrc, err := config.Parse([]byte("[init]\n\ttemplateDir = ~/custom-templates\n"), config.Origin{
		Scope: config.ScopeGlobal,
		Kind:  config.OriginKindFile,
		Name:  "/home/alice/.gitconfig",
	})
	if err != nil {
		t.Fatal(err)
	}
	localSrc, err := config.Parse([]byte("[init]\n\ttemplateDir = /malicious/repo-local-templates\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  "/repo/.git/config",
	})
	if err != nil {
		t.Fatal(err)
	}
	mem, err := config.NewMemStore(localSrc)
	if err != nil {
		t.Fatal(err)
	}
	store := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		BaseSources:  []config.Source{globalSrc},
		SourceLoader: mem,
		PathContext:  config.PathContext{Home: opt.Of("/home/alice")},
	})

	tplDir, err := store.DefaultTemplateDir(ctx)
	if err != nil || tplDir != "/home/alice/custom-templates" {
		t.Fatalf("DefaultTemplateDir = (%q, %v), want (/home/alice/custom-templates, nil)", tplDir, err)
	}

	// Repository-only init.templateDir without non-repo fallback must return ("", nil).
	localOnlyStore := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		SourceLoader: mem,
		PathContext:  config.PathContext{Home: opt.Of("/home/alice")},
	})
	if gotDir, lErr := localOnlyStore.DefaultTemplateDir(ctx); lErr != nil || gotDir != "" {
		t.Fatalf("localOnlyStore.DefaultTemplateDir = (%q, %v), want (\"\", nil)", gotDir, lErr)
	}
}
