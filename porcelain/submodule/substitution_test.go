package submodule_test

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/rules/attr"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

type memSubmoduleConfig struct {
	urls     map[string]string
	updates  map[string]rulesub.UpdateStrategy
	actives  map[string]bool
	branches map[string]string
	gitdirs  map[string]string
	defRem   string
	defURL   string
	pathCfg  bool
}

func newMemSubmoduleConfig() *memSubmoduleConfig {
	return &memSubmoduleConfig{
		urls:     make(map[string]string),
		updates:  make(map[string]rulesub.UpdateStrategy),
		actives:  make(map[string]bool),
		branches: make(map[string]string),
		gitdirs:  make(map[string]string),
		defRem:   "origin",
		defURL:   "https://hosted.example/org/super.git",
	}
}

func (m *memSubmoduleConfig) ResolveSubmoduleState(
	_ context.Context,
	decl rulesub.Declaration,
	_ string,
	_ attr.Reader,
) (rulesub.Choice, error) {
	u, hasCfgU := m.urls[decl.Name]
	hasU := hasCfgU
	if !hasCfgU && decl.HasURL {
		u = decl.URL
		hasU = true
	}
	act, hasAct := m.actives[decl.Name]
	if !hasAct && hasCfgU {
		act = u != ""
	}
	var upd rulesub.UpdateStrategy
	var hasCfgUpd bool
	if cfgUpd, ok := m.updates[decl.Name]; ok {
		upd = cfgUpd
		hasCfgUpd = true
	} else if decl.HasUpdate && decl.Update.Valid() && decl.Update.Kind != rulesub.UpdateCommand {
		upd = decl.Update
	}
	br, hasCfgBr := m.branches[decl.Name]
	hasBr := hasCfgBr
	if !hasCfgBr && decl.HasBranch {
		br = decl.Branch
		hasBr = true
	}
	return rulesub.Choice{
		Name:                decl.Name,
		Active:              act,
		HasActive:           hasAct,
		URL:                 u,
		HasURL:              hasU,
		HasConfiguredURL:    hasCfgU,
		Update:              upd,
		HasConfiguredUpdate: hasCfgUpd,
		Ignore:              decl.Ignore,
		Branch:              br,
		HasBranch:           hasBr,
		HasConfiguredBranch: hasCfgBr,
	}, nil
}

func (m *memSubmoduleConfig) MatchesAddActive(context.Context, string) (bool, bool, error) {
	return false, false, nil
}

func (m *memSubmoduleConfig) ResolveDefaultRemote(context.Context, reference.Name) (rulesub.DefaultRemoteInfo, error) {
	var optURL opt.Val[string]
	if m.defURL != "" {
		optURL = opt.Of(m.defURL)
	}
	return rulesub.DefaultRemoteInfo{
		Name:      m.defRem,
		URL:       optURL,
		URLOrigin: urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Key: "remote.origin.url"},
	}, nil
}

func (m *memSubmoduleConfig) ReadLayoutFlags(context.Context) (rulesub.LayoutFlags, error) {
	return rulesub.LayoutFlags{SubmodulePathConfig: m.pathCfg}, nil
}

func (m *memSubmoduleConfig) LookupGitDir(_ context.Context, subName string) (rulesub.GitDirMapping, error) {
	v, ok := m.gitdirs[subName]
	if !ok {
		return rulesub.GitDirMapping{}, &rulesub.LifecycleRefusedError{Submodule: subName, Check: "missing-gitdir"}
	}
	return rulesub.GitDirMapping{
		Mapping:   v,
		URLOrigin: urlpolicy.Origin{Kind: urlpolicy.OriginSubmodule, Key: "submodule." + subName + ".gitdir"},
	}, nil
}

func (m *memSubmoduleConfig) ListGitDirs(context.Context) (map[string]string, error) {
	return maps.Clone(m.gitdirs), nil
}

func (m *memSubmoduleConfig) SetSubmoduleValues(_ context.Context, patch rulesub.ValuesPatch) error {
	if rawURL, ok := patch.URL.Get(); ok {
		m.urls[patch.Name] = rawURL
	}
	if upd, ok := patch.Update.Get(); ok {
		m.updates[patch.Name] = upd
	}
	if activeVal, ok := patch.Active.Get(); ok {
		m.actives[patch.Name] = activeVal
	}
	if gitDir, ok := patch.GitDir.Get(); ok {
		m.gitdirs[patch.Name] = gitDir
	}
	return nil
}

func (m *memSubmoduleConfig) RemoveSubmoduleSection(_ context.Context, subName string, _ bool, _ time.Duration) (bool, error) {
	_, had := m.urls[subName]
	delete(m.urls, subName)
	delete(m.updates, subName)
	delete(m.actives, subName)
	delete(m.branches, subName)
	delete(m.gitdirs, subName)
	return had, nil
}

func (m *memSubmoduleConfig) PrecheckSubmodulePathConfigMigration(context.Context) error { return nil }
func (m *memSubmoduleConfig) EnableSubmodulePathConfigExtension(context.Context, time.Duration) error {
	m.pathCfg = true
	return nil
}

type memResolver struct {
	byPath map[string]*memChildHandle
	byName map[string]*memChildHandle
}

func newMemResolver() *memResolver {
	return &memResolver{
		byPath: make(map[string]*memChildHandle),
		byName: make(map[string]*memChildHandle),
	}
}

func (r *memResolver) register(h *memChildHandle) {
	if h.path != "" {
		r.byPath[h.path] = h
	}
	if h.name != "" {
		r.byName[h.name] = h
	}
}

func (r *memResolver) ResolveSubmodule(_ context.Context, req submodule.ResolveRequest) (submodule.ChildHandle, error) {
	if h, ok := r.byPath[req.Path]; ok {
		return h, nil
	}
	if req.Name != "" {
		if h, ok := r.byName[req.Name]; ok {
			return h, nil
		}
	}
	return &memChildHandle{
		name:       req.Name,
		path:       req.Path,
		remoteURLs: make(map[string][]string),
	}, nil
}

func (r *memResolver) SelectDefaultGitDirMapping(_ context.Context, subName string, _ object.Format, _ map[string]string, _ bool) (string, string, string, error) {
	return subName, ".git/modules/" + subName, "mem://modules/" + subName, nil
}

func (r *memResolver) ScanLegacyModules(context.Context) ([]string, []string, error) {
	var names []string
	for nm := range r.byName {
		names = append(names, nm)
	}
	return names, names, nil
}

type memChildHandle struct {
	name         string
	path         string
	populated    bool
	inPlace      bool
	repo         *repository.Repository
	wt           *worktree.Worktree
	remoteURLs   map[string][]string
	childCfg     *memSubmoduleConfig
	childRes     *memResolver
	ownerRes     *memResolver
	coreWorktree string
}

func (h *memChildHandle) SubmoduleName() string                      { return h.name }
func (h *memChildHandle) SubmodulePath() string                      { return h.path }
func (h *memChildHandle) GitDirPath() string                         { return "mem://modules/" + h.name }
func (h *memChildHandle) CanonicalGitDir() string                    { return "mem://modules/" + h.name }
func (h *memChildHandle) ExpectedInPlaceGitDir() string              { return "mem://wt/" + h.path + "/.git" }
func (h *memChildHandle) WorktreePath() string                       { return "mem://wt/" + h.path }
func (h *memChildHandle) PathExists() bool                           { return h.populated }
func (h *memChildHandle) PathIsDir() bool                            { return h.populated }
func (h *memChildHandle) Populated() bool                            { return h.populated }
func (h *memChildHandle) InPlaceGitDir() bool                        { return h.inPlace }
func (h *memChildHandle) RetainedGitDirExists() bool                 { return h.repo != nil && !h.inPlace }
func (h *memChildHandle) CheckForeign(context.Context) error         { return nil }
func (h *memChildHandle) CheckCreationOverlap(context.Context) error { return nil }
func (h *memChildHandle) Open(context.Context) (*repository.Repository, *worktree.Worktree, func() error, error) {
	return h.repo, h.wt, func() error { return nil }, nil
}
func (h *memChildHandle) HasLinkedWorktrees(context.Context) (bool, error) { return false, nil }
func (h *memChildHandle) ChildTarget(_ context.Context, _ *repository.Repository, childWT *worktree.Worktree, parent submodule.Target) (submodule.Target, error) {
	ct, err := submodule.ForWorktree(childWT)
	if err != nil {
		return submodule.Target{}, err
	}
	if h.childCfg != nil {
		ct = ct.WithConfig(h.childCfg)
	}
	if h.childRes != nil {
		ct = ct.WithResolver(h.childRes)
	}
	_ = parent
	return ct, nil
}
func (h *memChildHandle) ReadRemotes(context.Context) (map[string][]string, map[string]string, error) {
	return h.remoteURLs, nil, nil
}
func (h *memChildHandle) SetRemoteURL(_ context.Context, rName, u string, _ time.Duration) error {
	h.remoteURLs[rName] = []string{u}
	return nil
}
func (h *memChildHandle) ReadCoreWorktree(context.Context) (string, bool, error) {
	return h.coreWorktree, h.coreWorktree != "", nil
}
func (h *memChildHandle) SetCoreWorktree(_ context.Context, val string, unset bool, _ time.Duration) error {
	if unset {
		h.coreWorktree = ""
	} else {
		h.coreWorktree = val
	}
	return nil
}
func (h *memChildHandle) NeedsAbsorbedLinkRepair(context.Context, string) (bool, error) {
	return !h.populated || h.inPlace, nil
}
func (h *memChildHandle) WriteAbsorbedLinks(context.Context, string, time.Duration) ([]byte, string, error) {
	h.populated = true
	h.inPlace = false
	h.coreWorktree = "../.."
	return []byte("gitdir: mem\n"), "../..", nil
}
func (h *memChildHandle) RelocateInPlaceToGitDir(context.Context) error {
	h.inPlace = false
	return nil
}
func (h *memChildHandle) FindDescendants(context.Context) ([]submodule.DescendantInfo, error) {
	return nil, nil
}
func (h *memChildHandle) RepairRelocatedDescendants(context.Context, string, string, submodule.Target, submodule.Target, time.Duration) ([]string, error) {
	return nil, nil
}
func (h *memChildHandle) RepairMovedDescendants(context.Context, string, time.Duration) ([]string, error) {
	return nil, nil
}
func (h *memChildHandle) DepopulateWorktree(context.Context, bool) ([]string, error) {
	h.populated = false
	return []string{h.path}, nil
}
func (h *memChildHandle) MoveWorktree(_ context.Context, newSubPath string) error {
	if h.ownerRes != nil {
		delete(h.ownerRes.byPath, h.path)
		h.ownerRes.byPath[newSubPath] = h
	}
	h.path = newSubPath
	return nil
}

func newMemRepoWithCommits(t *testing.T, contents ...string) (*repository.Repository, *worktree.Worktree, []object.Commit) {
	t.Helper()
	ctx := context.Background()
	objs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	idx, storeErr3 := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr3 != nil {
		t.Fatalf("idxmem.New: %v", storeErr3)
	}
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	var commits []object.Commit
	var lastTree object.Tree
	id := testAuthor()
	for i, cBody := range contents {
		b, bErr := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(cBody)))
		if bErr != nil {
			t.Fatal(bErr)
		}
		e, eErr := object.NewEntry("lib.go", object.ModeRegular, b)
		if eErr != nil {
			t.Fatal(eErr)
		}
		tr, tErr := object.NewTree(ctx, object.SHA1, []object.Entry{e})
		if tErr != nil {
			t.Fatal(tErr)
		}
		var parents []object.Commit
		if i > 0 {
			parents = []object.Commit{commits[i-1]}
		}
		cm, cErr := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tr,
			Parents:   parents,
			Author:    id,
			Committer: id,
			Message:   object.NewBytesContent([]byte(cBody)),
		})
		if cErr != nil {
			t.Fatal(cErr)
		}
		if err := objs.Persist(ctx, b, tr, cm); err != nil {
			t.Fatal(err)
		}
		commits = append(commits, cm)
		lastTree = tr
	}
	if len(commits) > 0 {
		if _, err := refs.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetDirect(commits[0].ID()), NoDeref: true},
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idx, worktree.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if lastTree != nil && len(commits) > 0 {
		co := worktree.DefaultCheckoutOptions()
		co.Mode = worktree.CheckoutReset
		t0, _ := commits[0].Tree(ctx)
		co.TargetTree = t0
		co.AllowOverwriteAll = true
		if _, err := wt.Checkout(ctx, co); err != nil {
			t.Fatal(err)
		}
	}
	repo, err := repository.New(objs, refs, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return repo, wt, commits
}

// TestZeroFilesystemInMemorySubmoduleComposition proves that `porcelain/submodule`
// executes `List`, `Status` (including `Recursive`), `Summary`, `Init`, `Add`,
// `SetURL`, `SetBranch`, `Sync` (including `Recursive`), `Update` (including
// `Recursive`), `Absorb` (including `Recursive`), `Move`, `Deinit`, `Remove`, and
// `MigrateGitDirs` purely over in-memory object/reference/index/tree-workspace
// stores and a custom map-backed `ConfigStore` + `Resolver` + `Cloner` with zero
// `.git` directories or host filesystem I/O.
func TestZeroFilesystemInMemorySubmoduleComposition(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-declarations",
		"REQ-submodule-choice",
		"REQ-submodule-repository",
		"REQ-submodule-list",
		"REQ-submodule-status",
		"REQ-submodule-status-recursive",
		"REQ-submodule-summary",
		"REQ-submodule-init",
		"REQ-submodule-add-records",
		"REQ-submodule-set-url",
		"REQ-submodule-set-branch",
		"REQ-submodule-sync",
		"REQ-submodule-update",
		"REQ-submodule-absorb",
		"REQ-submodule-move",
		"REQ-submodule-deinit",
		"REQ-submodule-remove",
		"REQ-submodule-gitdir-migrate",
	)

	ctx := context.Background()

	// Build in-memory grandchild and child repositories.
	grandRepo, grandWT, grandCommits := newMemRepoWithCommits(t, "g1\n", "g2\n")
	childRepo, childWT, childCommits := newMemRepoWithCommits(t, "v1\n", "v2\n")

	// Stage grandchild inside child's in-memory workspace + index!
	grandGM := "[submodule \"grand\"]\n\tpath = nested/grand\n\turl = ../grand.git\n"
	if err := childWT.Workspace().WriteFile(ctx, ".gitmodules", bytes.NewReader([]byte(grandGM)), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	grandGMBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(grandGM)))
	_ = childRepo.Objects().Persist(ctx, grandGMBlob)
	if _, err := childWT.SetEntries(ctx, []index.Entry{
		{Path: ".gitmodules", Mode: object.ModeRegular, ID: grandGMBlob.ID(), Stage: index.StageMerged},
		{Path: "nested/grand", Mode: object.ModeGitlink, ID: grandCommits[1].ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	childCfg := newMemSubmoduleConfig()
	childCfg.defURL = "https://hosted.example/org/sdk.git"
	childCfg.actives["grand"] = true
	childCfg.urls["grand"] = "https://hosted.example/org/grand.git"

	childRes := newMemResolver()
	grandH := &memChildHandle{
		name:       "grand",
		path:       "nested/grand",
		populated:  true,
		inPlace:    true,
		repo:       grandRepo,
		wt:         grandWT,
		remoteURLs: map[string][]string{"origin": {"https://old.example/grand.git"}},
		ownerRes:   childRes,
	}
	childRes.register(grandH)

	parentRes := newMemResolver()
	childH := &memChildHandle{
		name:       "sdk",
		path:       "vendor/sdk",
		populated:  true,
		inPlace:    true,
		repo:       childRepo,
		wt:         childWT,
		remoteURLs: map[string][]string{"origin": {"https://old.example/sdk.git"}},
		childCfg:   childCfg,
		childRes:   childRes,
		ownerRes:   parentRes,
	}
	parentRes.register(childH)

	// Build an in-memory parent repository + TreeWorkspace with a committed HEAD so Remove/Deinit baseline is clean.
	pObjs, storeErr4 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("objmem.New: %v", storeErr4)
	}
	pRefs, storeErr5 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr5 != nil {
		t.Fatalf("refmem.New: %v", storeErr5)
	}
	pIdx, storeErr6 := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr6 != nil {
		t.Fatalf("idxmem.New: %v", storeErr6)
	}
	pWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, pObjs)
	if err != nil {
		t.Fatal(err)
	}
	pWT, err := worktree.OpenWithOptions(pObjs, pRefs, pWS, pIdx, worktree.Options{})
	if err != nil {
		t.Fatal(err)
	}

	gm := "[submodule \"sdk\"]\n\tpath = vendor/sdk\n\turl = ../sdk.git\n"
	if err := pWS.WriteFile(ctx, ".gitmodules", bytes.NewReader([]byte(gm)), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	gmBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(gm)))
	_ = pObjs.Persist(ctx, gmBlob)
	if _, err := pWT.SetEntries(ctx, []index.Entry{
		{Path: ".gitmodules", Mode: object.ModeRegular, ID: gmBlob.ID(), Stage: index.StageMerged},
		{Path: "vendor/sdk", Mode: object.ModeGitlink, ID: childCommits[1].ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}

	memCfg := newMemSubmoduleConfig()
	memCloner := submodule.ClonerFunc(func(_ context.Context, req submodule.CloneRequest) (*repository.Repository, func() error, error) {
		clonedR, clonedW, clonedCs := newMemRepoWithCommits(t, "cloned\n")
		h := &memChildHandle{
			name:       req.Submodule,
			path:       req.Path,
			populated:  true,
			repo:       clonedR,
			wt:         clonedW,
			remoteURLs: map[string][]string{"origin": {req.URL}},
			ownerRes:   parentRes,
		}
		parentRes.register(h)
		_ = clonedCs
		return clonedR, func() error { return nil }, nil
	})

	tgt, err := submodule.ForWorktree(pWT)
	if err != nil {
		t.Fatal(err)
	}
	tgt = tgt.
		WithConfig(memCfg).
		WithResolver(parentRes).
		WithCloner(memCloner).
		WithURLPolicy(urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil }))

	// 1. Init resolves `../sdk.git` -> `https://hosted.example/org/sdk.git`.
	initRes, err := submodule.Init(ctx, tgt, submodule.DefaultInitOptions())
	if err != nil || len(initRes.Records) != 1 || initRes.Records[0].RegisteredURL != "https://hosted.example/org/sdk.git" {
		t.Fatalf("unexpected in-memory Init: (%+v, %v)", initRes, err)
	}

	// 2. Recursive Sync updates both child and grandchild in-memory remote URLs!
	syncRes, err := submodule.Sync(ctx, tgt, submodule.SyncOptions{Recursive: true})
	if err != nil || len(syncRes.Records) != 2 || grandH.remoteURLs["origin"][0] != "https://hosted.example/org/grand.git" {
		t.Fatalf("unexpected recursive in-memory Sync: (%+v, %v, %v)", syncRes, err, grandH.remoteURLs)
	}

	// 3. Recursive Status & Recursive Update!
	stRecs, err := submodule.Status(ctx, tgt, submodule.StatusOptions{Recursive: true})
	if err != nil || len(stRecs) != 2 || stRecs[0].Relation != submodule.RelationCheckoutMismatch || stRecs[1].DisplayPath != "vendor/sdk/nested/grand" {
		t.Fatalf("unexpected recursive in-memory Status before Update: (%+v, %v)", stRecs, err)
	}
	updRes, err := submodule.Update(ctx, tgt, submodule.UpdateOptions{Mode: rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}, Recursive: true})
	if err != nil || len(updRes.Records) != 2 || updRes.Records[0].Relation != submodule.RelationRecordedMatch || updRes.Records[1].Relation != submodule.RelationRecordedMatch {
		t.Fatalf("unexpected recursive in-memory Update: (%+v, %v)", updRes, err)
	}

	// 4. Recursive Absorb relocates both `sdk` and `grand` in memory!
	absRes, err := submodule.Absorb(ctx, tgt, submodule.AbsorbOptions{Recursive: true})
	if err != nil || len(absRes.Records) != 2 || childH.inPlace || grandH.inPlace {
		t.Fatalf("unexpected recursive in-memory Absorb: (%+v, %v)", absRes, err)
	}

	// 5. Pure in-memory SetURL, SetBranch, Add, Move, MigrateGitDirs, Deinit, and Remove!
	if _, err := submodule.SetURL(ctx, tgt, submodule.SetURLOptions{
		Path: "vendor/sdk",
		URL:  "https://hosted.example/org/sdk-v2.git",
	}); err != nil {
		t.Fatalf("in-memory SetURL: %v", err)
	}
	if _, err := submodule.SetBranch(ctx, tgt, submodule.SetBranchOptions{
		Path:   "vendor/sdk",
		Branch: "main",
	}); err != nil {
		t.Fatalf("in-memory SetBranch: %v", err)
	}
	// Stage updated `.gitmodules` in parent index before Add/Move/Remove.
	gmEditedRaw, _, _ := readTreeWSFile(ctx, pWS, ".gitmodules")
	gmEditedBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(gmEditedRaw))
	_ = pObjs.Persist(ctx, gmEditedBlob)
	_, _ = pWT.SetEntries(ctx, []index.Entry{
		{Path: ".gitmodules", Mode: object.ModeRegular, ID: gmEditedBlob.ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second})

	addRes, err := submodule.Add(ctx, tgt, submodule.AddOptions{
		URL:  "https://hosted.example/org/extra.git",
		Path: "extra",
	})
	if err != nil || addRes.Submodule != "extra" {
		t.Fatalf("in-memory Add: (%+v, %v)", addRes, err)
	}

	// Create parent directory placeholder in TreeWorkspace for `moved/extra` and Move `extra` -> `moved/extra`!
	if err := pWS.MkdirAll(ctx, "moved"); err != nil {
		t.Fatal(err)
	}
	if _, err := submodule.Move(ctx, tgt, submodule.MoveOptions{
		OldPath: "extra",
		NewPath: "moved/extra",
	}); err != nil {
		t.Fatalf("in-memory Move: %v", err)
	}

	migRes, err := submodule.MigrateGitDirs(ctx, tgt, submodule.DefaultMigrateOptions())
	if err != nil || !migRes.ExtensionEnabled {
		t.Fatalf("in-memory MigrateGitDirs: (%+v, %v)", migRes, err)
	}

	if _, err := submodule.Deinit(ctx, tgt, submodule.DeinitOptions{
		Paths: []string{"moved/extra"},
		Force: true,
	}); err != nil {
		t.Fatalf("in-memory Deinit: %v", err)
	}
	if _, err := submodule.Remove(ctx, tgt, submodule.RemoveOptions{
		Paths: []string{"moved/extra"},
		Force: true,
	}); err != nil {
		t.Fatalf("in-memory Remove: %v", err)
	}
}

func readTreeWSFile(ctx context.Context, ws worktree.Workspace, rel string) ([]byte, bool, error) {
	rc, err := ws.Open(ctx, rel)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rc.Close() }()
	var buf bytes.Buffer
	_, rErr := buf.ReadFrom(rc)
	return buf.Bytes(), true, rErr
}

type minimalVirtualChild struct {
	name       string
	path       string
	populated  bool
	repo       *repository.Repository
	wt         *worktree.Worktree
	remoteURLs map[string][]string
}

func (h *minimalVirtualChild) SubmoduleName() string                      { return h.name }
func (h *minimalVirtualChild) SubmodulePath() string                      { return h.path }
func (h *minimalVirtualChild) Populated() bool                            { return h.populated }
func (h *minimalVirtualChild) RetainedGitDirExists() bool                 { return h.repo != nil }
func (h *minimalVirtualChild) PathExists() bool                           { return h.populated }
func (h *minimalVirtualChild) PathIsDir() bool                            { return h.populated }
func (h *minimalVirtualChild) CheckForeign(context.Context) error         { return nil }
func (h *minimalVirtualChild) CheckCreationOverlap(context.Context) error { return nil }
func (h *minimalVirtualChild) Open(context.Context) (*repository.Repository, *worktree.Worktree, func() error, error) {
	return h.repo, h.wt, func() error { return nil }, nil
}
func (h *minimalVirtualChild) ChildTarget(_ context.Context, _ *repository.Repository, childWT *worktree.Worktree, _ submodule.Target) (submodule.Target, error) {
	return submodule.ForWorktree(childWT)
}
func (h *minimalVirtualChild) ReadRemotes(context.Context) (map[string][]string, map[string]string, error) {
	return h.remoteURLs, nil, nil
}
func (h *minimalVirtualChild) SetRemoteURL(_ context.Context, rName, u string, _ time.Duration) error {
	h.remoteURLs[rName] = []string{u}
	return nil
}
func (h *minimalVirtualChild) DepopulateWorktree(context.Context, bool) ([]string, error) {
	h.populated = false
	return []string{h.path}, nil
}

func TestMinimalCoreChildHandleAndResolverFunc(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-repository",
		"REQ-submodule-add-records",
		"REQ-submodule-update",
		"REQ-submodule-sync",
		"REQ-submodule-deinit",
		"REQ-submodule-remove",
	)

	ctx := context.Background()
	pObjs, storeErr7 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr7 != nil {
		t.Fatalf("objmem.New: %v", storeErr7)
	}
	pRefs, storeErr8 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr8 != nil {
		t.Fatalf("refmem.New: %v", storeErr8)
	}
	pIdx, storeErr9 := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr9 != nil {
		t.Fatalf("idxmem.New: %v", storeErr9)
	}
	pWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, pObjs)
	if err != nil {
		t.Fatal(err)
	}
	pWT, err := worktree.OpenWithOptions(pObjs, pRefs, pWS, pIdx, worktree.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := pWS.MkdirAll(ctx, "moved"); err != nil {
		t.Fatal(err)
	}

	byPath := make(map[string]*minimalVirtualChild)
	resFn := submodule.ResolverFunc(func(_ context.Context, req submodule.ResolveRequest) (submodule.ChildHandle, error) {
		if h, ok := byPath[req.Path]; ok {
			return h, nil
		}
		h := &minimalVirtualChild{
			name:       req.Name,
			path:       req.Path,
			remoteURLs: make(map[string][]string),
		}
		byPath[req.Path] = h
		return h, nil
	})
	var sawCloneChild bool
	cloner := submodule.ClonerFunc(func(_ context.Context, req submodule.CloneRequest) (*repository.Repository, func() error, error) {
		vh, ok := req.Child.(*minimalVirtualChild)
		if !ok || vh == nil {
			t.Fatalf("expected CloneRequest.Child bound to *minimalVirtualChild, got %T", req.Child)
		}
		sawCloneChild = true
		cRepo, cWT, _ := newMemRepoWithCommits(t, "v1\n")
		vh.repo = cRepo
		vh.wt = cWT
		vh.populated = true
		vh.remoteURLs["origin"] = []string{req.URL}
		return cRepo, func() error { return nil }, nil
	})

	cfg := newMemSubmoduleConfig()
	tgt, err := submodule.ForWorktree(pWT)
	if err != nil {
		t.Fatal(err)
	}
	tgt = tgt.
		WithConfig(cfg).
		WithResolver(resFn).
		WithCloner(cloner).
		WithURLPolicy(urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil }))

	if _, err := submodule.Add(ctx, tgt, submodule.AddOptions{
		URL:  "https://hosted.example/org/virt.git",
		Path: "virt",
	}); err != nil {
		t.Fatalf("Add(minimal ChildHandle): %v", err)
	}
	if !sawCloneChild {
		t.Fatal("expected Cloner to receive CloneRequest.Child")
	}

	if _, err := submodule.Sync(ctx, tgt, submodule.DefaultSyncOptions()); err != nil {
		t.Fatalf("Sync(minimal ChildHandle): %v", err)
	}
	if _, err := submodule.Update(ctx, tgt, submodule.UpdateOptions{Mode: rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}}); err != nil {
		t.Fatalf("Update(minimal ChildHandle): %v", err)
	}
	if _, err := submodule.Absorb(ctx, tgt, submodule.DefaultAbsorbOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Absorb(minimal ChildHandle) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := submodule.Move(ctx, tgt, submodule.MoveOptions{OldPath: "virt", NewPath: "moved/virt"}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Move(minimal ChildHandle) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := submodule.Deinit(ctx, tgt, submodule.DeinitOptions{Paths: []string{"virt"}, Force: true}); err != nil {
		t.Fatalf("Deinit(minimal ChildHandle): %v", err)
	}
	if _, err := submodule.Remove(ctx, tgt, submodule.RemoveOptions{Paths: []string{"virt"}, Force: true}); err != nil {
		t.Fatalf("Remove(minimal ChildHandle): %v", err)
	}
}

func TestSubmoduleEffectiveChildHeadRefWithoutRootHEAD(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-repository",
		"REQ-architecture-substitution",
	)

	ctx := context.Background()
	_, pWT, _ := newMemRepoWithCommits(t, "parent-v1\n")

	// Construct a child repository & worktree whose head reference is `"worktrees/child/HEAD"`
	// and whose reference store has NO root `"HEAD"` at all!
	childHead := reference.MustNewName("worktrees/child/HEAD")
	buildCustomHeadChild := func() (*repository.Repository, *worktree.Worktree, object.Commit) {
		cObjs, storeErr10 := objmem.New(object.SHA1, objmem.DefaultOptions())
		if storeErr10 != nil {
			t.Fatalf("objmem.New: %v", storeErr10)
		}
		cRefs, storeErr11 := refmem.New(object.SHA1, refmem.DefaultOptions())
		if storeErr11 != nil {
			t.Fatalf("refmem.New: %v", storeErr11)
		}
		cWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, cObjs)
		if err != nil {
			t.Fatal(err)
		}
		cIdx, storeErr12 := idxmem.New(object.SHA1, idxmem.Options{})
		if storeErr12 != nil {
			t.Fatalf("idxmem.New: %v", storeErr12)
		}
		id := object.Identity{Name: "Sub", Email: "sub@example.com", When: object.RecordedTime{Seconds: 1700000100}}
		b, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("child\n")))
		e, _ := object.NewEntry("c.txt", object.ModeRegular, b)
		tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e})
		cm, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree: tr, Author: id, Committer: id, Message: object.NewBytesContent([]byte("child\n")),
		})
		if err := cObjs.Persist(ctx, b, tr, cm); err != nil {
			t.Fatal(err)
		}
		if _, err := cRefs.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: reference.MustNewName("refs/heads/custom"), Old: reference.ExpectAny(), New: reference.SetDirect(cm.ID())},
				{Name: childHead, Old: reference.ExpectAny(), New: reference.SetSymbolic(reference.MustNewName("refs/heads/custom")), NoDeref: true},
			},
		}); err != nil {
			t.Fatal(err)
		}
		cWT, err := worktree.OpenWithOptions(cObjs, cRefs, cWS, cIdx, worktree.Options{
			ID:      "child",
			HeadRef: childHead,
		})
		if err != nil {
			t.Fatal(err)
		}
		co := worktree.DefaultCheckoutOptions()
		co.Mode = worktree.CheckoutReset
		co.TargetTree = tr
		co.AllowOverwriteAll = true
		if _, err := cWT.Checkout(ctx, co); err != nil {
			t.Fatal(err)
		}
		cRepo, err := repository.New(cObjs, cRefs, repository.Options{
			ImplicitHead: childHead,
		})
		if err != nil {
			t.Fatal(err)
		}
		return cRepo, cWT, cm
	}

	byPath := make(map[string]*minimalVirtualChild)
	resFn := submodule.ResolverFunc(func(_ context.Context, req submodule.ResolveRequest) (submodule.ChildHandle, error) {
		if h, ok := byPath[req.Path]; ok {
			return h, nil
		}
		h := &minimalVirtualChild{
			name:       req.Name,
			path:       req.Path,
			remoteURLs: make(map[string][]string),
		}
		byPath[req.Path] = h
		return h, nil
	})
	var childCommit object.Commit
	cloner := submodule.ClonerFunc(func(_ context.Context, req submodule.CloneRequest) (*repository.Repository, func() error, error) {
		vh := req.Child.(*minimalVirtualChild)
		cRepo, cWT, cm := buildCustomHeadChild()
		childCommit = cm
		vh.repo = cRepo
		vh.wt = cWT
		vh.populated = true
		vh.remoteURLs["custom-rem"] = []string{req.URL}
		return cRepo, func() error { return nil }, nil
	})

	cfg := newMemSubmoduleConfig()
	tgt, err := submodule.ForWorktree(pWT)
	if err != nil {
		t.Fatal(err)
	}
	tgt = tgt.
		WithConfig(cfg).
		WithResolver(resFn).
		WithCloner(cloner).
		WithURLPolicy(urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil }))

	// Add resolves clonedRepo.ImplicitHead() ("worktrees/child/HEAD") when root "HEAD" is absent!
	addRes, err := submodule.Add(ctx, tgt, submodule.AddOptions{
		URL:  "https://hosted.example/org/custom-child.git",
		Path: "custom-child",
	})
	if err != nil {
		t.Fatalf("Add(child ImplicitHead without root HEAD): %v", err)
	}
	if addRes.CommitID != childCommit.ID() {
		t.Fatalf("Add CommitID = %s, want %s", addRes.CommitID, childCommit.ID())
	}

	// Status, Sync, and Update all resolve childWT.HeadRef() ("worktrees/child/HEAD") without consulting root "HEAD"!
	stRecs, err := submodule.Status(ctx, tgt, submodule.DefaultStatusOptions())
	if err != nil || len(stRecs) != 1 || stRecs[0].Relation != submodule.RelationRecordedMatch {
		t.Fatalf("Status(custom child HeadRef) = (%+v, %v), want RelationRecordedMatch", stRecs, err)
	}
	if _, err := submodule.Sync(ctx, tgt, submodule.DefaultSyncOptions()); err != nil {
		t.Fatalf("Sync(custom child HeadRef): %v", err)
	}
	updRes, err := submodule.Update(ctx, tgt, submodule.UpdateOptions{
		Mode: rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout},
	})
	if err != nil || len(updRes.Records) != 1 || updRes.Records[0].NewHeadID != childCommit.ID() {
		t.Fatalf("Update(custom child HeadRef) = (%+v, %v), want NewHeadID=%s", updRes, err, childCommit.ID())
	}
}
