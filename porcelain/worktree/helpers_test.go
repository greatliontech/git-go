package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	porcsub "github.com/greatliontech/git-go/porcelain/submodule"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/rules/attr"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

type memWTBranchEntry struct {
	remote     string
	merges     []string
	rebase     string
	pushesToUp bool
}

type memWTConfigStore struct {
	autoMerge          settings.AutoMergePolicy
	autoRebase         settings.AutoRebasePolicy
	branchSort         []settings.SortKey
	tagSort            []settings.SortKey
	versionSuffixes    []string
	deleteMergedOptOut map[string]bool
	branches           map[string]memWTBranchEntry
	remotePrefixByName map[string]string
	checkoutGuess      bool
	defaultRemote      string
	recurseSubmodules  bool
	failSetTracking    error
}

func newMemWTConfigStore() *memWTConfigStore {
	return &memWTConfigStore{
		autoMerge:          settings.AutoMergeTrue,
		autoRebase:         settings.AutoRebaseNever,
		deleteMergedOptOut: make(map[string]bool),
		branches:           make(map[string]memWTBranchEntry),
		remotePrefixByName: map[string]string{
			"origin": "refs/remotes/origin/",
		},
		checkoutGuess: true,
	}
}

func (m *memWTConfigStore) ReadBranchSettings(_ context.Context) (settings.BranchSettings, error) {
	return settings.BranchSettings{
		AutoMerge:           m.autoMerge,
		AutoRebase:          m.autoRebase,
		BranchSort:          slices.Clone(m.branchSort),
		TagSort:             slices.Clone(m.tagSort),
		VersionSortSuffixes: slices.Clone(m.versionSuffixes),
		DeleteMergedOptOut:  maps.Clone(m.deleteMergedOptOut),
	}, nil
}

func (m *memWTConfigStore) LookupBranchTracking(
	_ context.Context,
	branch string,
	_ object.Format,
	_ reference.Reader,
) (settings.BranchTrackingInfo, error) {
	b, ok := m.branches[branch]
	if !ok {
		return settings.BranchTrackingInfo{}, nil
	}
	var merges []reference.Name
	for _, raw := range b.merges {
		if rn, err := reference.NewName(raw); err == nil {
			merges = append(merges, rn)
		}
	}
	hasTrack := b.remote != "" && len(merges) > 0
	var up reference.Name
	if hasTrack {
		if b.remote == "." {
			up = merges[0]
		} else if pfx, pOk := m.remotePrefixByName[b.remote]; pOk {
			if short, sOk := strings.CutPrefix(merges[0].String(), "refs/heads/"); sOk {
				up, _ = reference.NewName(pfx + short)
			}
		}
	}
	var rebMode settings.PullRebaseMode
	var hasReb bool
	if b.rebase != "" {
		rebMode, hasReb = settings.ParsePullRebaseMode(b.rebase, false)
	}
	return settings.BranchTrackingInfo{
		RemoteName:       b.remote,
		MergeRefs:        merges,
		RebaseMode:       rebMode,
		HasRebaseMode:    hasReb,
		UpstreamRef:      up,
		HasTracking:      hasTrack,
		PushesToUpstream: b.pushesToUp,
	}, nil
}

func (m *memWTConfigStore) ResolveRemoteTrackingMatches(
	_ context.Context,
	targetRef reference.Name,
	_ object.Format,
) ([]settings.RemoteTrackingMatch, error) {
	var remKeys []string
	for k := range m.remotePrefixByName {
		remKeys = append(remKeys, k)
	}
	slices.Sort(remKeys)
	var matches []settings.RemoteTrackingMatch
	for _, rName := range remKeys {
		pfx := m.remotePrefixByName[rName]
		if short, ok := strings.CutPrefix(targetRef.String(), pfx); ok && short != "" && short != "HEAD" {
			if srcName, nErr := reference.NewName("refs/heads/" + short); nErr == nil {
				matches = append(matches, settings.RemoteTrackingMatch{
					RemoteName: rName,
					SourceRef:  srcName,
				})
			}
		}
	}
	return matches, nil
}

func (m *memWTConfigStore) GuessCheckoutRemoteBranches(
	_ context.Context,
	shortBranch string,
	_ object.Format,
) (settings.CheckoutRemoteGuess, error) {
	out := settings.CheckoutRemoteGuess{
		Guess:             m.checkoutGuess,
		DefaultRemote:     m.defaultRemote,
		RecurseSubmodules: m.recurseSubmodules,
	}
	if shortBranch == "" {
		return out, nil
	}
	var remKeys []string
	for k := range m.remotePrefixByName {
		remKeys = append(remKeys, k)
	}
	slices.Sort(remKeys)
	for _, rName := range remKeys {
		pfx := m.remotePrefixByName[rName]
		if tr, err := reference.NewName(pfx + shortBranch); err == nil {
			out.Candidates = append(out.Candidates, settings.CheckoutRemoteCandidate{
				RemoteName:  rName,
				TrackingRef: tr,
			})
		}
	}
	return out, nil
}

func (m *memWTConfigStore) SetBranchTracking(
	_ context.Context,
	req settings.SetBranchTrackingRequest,
) error {
	if m.failSetTracking != nil {
		err := m.failSetTracking
		m.failSetTracking = nil
		return err
	}
	b := m.branches[req.Branch]
	b.remote = req.RemoteName
	b.merges = make([]string, len(req.MergeRefs))
	for i, mr := range req.MergeRefs {
		b.merges[i] = mr.String()
	}
	if req.SetRebase {
		b.rebase = "true"
	}
	m.branches[req.Branch] = b
	return nil
}

func (m *memWTConfigStore) UnsetBranchUpstream(_ context.Context, branch string, _ time.Duration) (bool, error) {
	b, ok := m.branches[branch]
	if !ok || (b.remote == "" && len(b.merges) == 0) {
		return false, nil
	}
	b.remote = ""
	b.merges = nil
	m.branches[branch] = b
	return true, nil
}

func (m *memWTConfigStore) RemoveBranchSection(_ context.Context, branch string, _ time.Duration) (bool, error) {
	if _, ok := m.branches[branch]; !ok {
		return false, nil
	}
	delete(m.branches, branch)
	return true, nil
}

func (m *memWTConfigStore) RenameBranchSection(_ context.Context, oldBranch, newBranch string, _ time.Duration) (bool, error) {
	b, ok := m.branches[oldBranch]
	if !ok {
		return false, nil
	}
	delete(m.branches, oldBranch)
	m.branches[newBranch] = b
	return true, nil
}

func (m *memWTConfigStore) CopyBranchSection(_ context.Context, srcBranch, dstBranch string, _ time.Duration) (bool, error) {
	b, ok := m.branches[srcBranch]
	if !ok {
		return false, nil
	}
	cp := b
	cp.merges = slices.Clone(b.merges)
	m.branches[dstBranch] = cp
	return true, nil
}

type wtRig struct {
	ctx         context.Context
	objs        *objmem.Store
	refs        *refmem.Store
	idxStore    *idxmem.Store
	ws          *worktree.TreeWorkspace
	cfg         *memWTConfigStore
	attachments []porcrefs.WorktreeAttachment
	repo        *repository.Repository
	wt          *worktree.Worktree
}

func newWTRig(t *testing.T) *wtRig {
	t.Helper()
	ctx := context.Background()
	objs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	headRef := reference.MustNewName("HEAD")
	refOpts := refmem.DefaultOptions()
	refOpts.TrackedSymref = headRef
	refOpts.RetargetSymref = headRef
	refs, storeErr2 := refmem.New(object.SHA1, refOpts)
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    headRef,
			New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
			NoDeref: true,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	idxStore, storeErr3 := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr3 != nil {
		t.Fatalf("idxmem.New: %v", storeErr3)
	}
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	repoOpts := repository.DefaultOptions()
	repoOpts.HistoryPolicy = reflog.HistoryPolicyFunc(func(_ context.Context, _ reference.Name, _ bool) (bool, error) {
		return true, nil
	})
	repo, err := repository.New(objs, refs, repoOpts)
	if err != nil {
		t.Fatal(err)
	}
	wtOpts := worktree.DefaultOptions()
	wtOpts.ID = "main"
	wt, err := worktree.OpenWithOptions(repo.Objects(), repo.References(), ws, idxStore, wtOpts)
	if err != nil {
		t.Fatal(err)
	}
	return &wtRig{
		ctx:      ctx,
		objs:     objs,
		refs:     refs,
		idxStore: idxStore,
		ws:       ws,
		cfg:      newMemWTConfigStore(),
		repo:     repo,
		wt:       wt,
	}
}

func (r *wtRig) target(t *testing.T) porcwt.Target {
	t.Helper()
	tgt, err := porcwt.ForWorktree(r.wt)
	if err != nil {
		t.Fatal(err)
	}
	tgt = tgt.WithConfig(r.cfg)
	if len(r.attachments) > 0 {
		atts := slices.Clone(r.attachments)
		tgt = tgt.WithWorktrees(porcrefs.WorktreeSourceFunc(func(_ context.Context) ([]porcrefs.WorktreeAttachment, error) {
			return slices.Clone(atts), nil
		}))
	}
	return tgt
}

func (r *wtRig) buildNestedTree(t *testing.T, files map[string]string) object.Tree {
	t.Helper()
	type dirNode struct {
		files map[string]string
		dirs  map[string]*dirNode
	}
	root := &dirNode{
		files: make(map[string]string),
		dirs:  make(map[string]*dirNode),
	}
	for fullPath, content := range files {
		parts := strings.Split(fullPath, "/")
		cur := root
		for _, part := range parts[:len(parts)-1] {
			sub, ok := cur.dirs[part]
			if !ok {
				sub = &dirNode{
					files: make(map[string]string),
					dirs:  make(map[string]*dirNode),
				}
				cur.dirs[part] = sub
			}
			cur = sub
		}
		cur.files[parts[len(parts)-1]] = content
	}

	var persistNode func(n *dirNode) object.Tree
	persistNode = func(n *dirNode) object.Tree {
		var entries []object.Entry
		for name, content := range n.files {
			b, err := object.NewBlob(r.ctx, object.SHA1, object.NewStringContent(content))
			if err != nil {
				t.Fatal(err)
			}
			if err := r.objs.Persist(r.ctx, b); err != nil {
				t.Fatal(err)
			}
			ent, err := object.NewEntry(name, object.ModeRegular, object.BindReader(b, r.objs))
			if err != nil {
				t.Fatal(err)
			}
			entries = append(entries, ent)
		}
		for dirName, sub := range n.dirs {
			subTree := persistNode(sub)
			ent, err := object.NewEntry(dirName, object.ModeDir, subTree)
			if err != nil {
				t.Fatal(err)
			}
			entries = append(entries, ent)
		}
		tr, err := object.NewTree(r.ctx, object.SHA1, entries)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.objs.Persist(r.ctx, tr); err != nil {
			t.Fatal(err)
		}
		return object.BindReader(tr, r.objs).(object.Tree)
	}
	return persistNode(root)
}

func (r *wtRig) putCommit(t *testing.T, files map[string]string, parents []object.Commit, msg string, sec int64) object.Commit {
	t.Helper()
	tr := r.buildNestedTree(t, files)
	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: sec},
	}
	cm, err := object.NewCommit(r.ctx, object.SHA1, object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.objs.Persist(r.ctx, cm); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(cm, r.objs).(object.Commit)
}

func (r *wtRig) seedMainAt(t *testing.T, files map[string]string, msg string, sec int64) object.Commit {
	t.Helper()
	var parents []object.Commit
	if res, err := reference.Resolve(r.ctx, r.refs, reference.MustNewName("HEAD")); err == nil && !res.Unborn && res.ID.IsSet() {
		raw, oErr := r.objs.Object(r.ctx, res.ID)
		if oErr != nil {
			t.Fatal(oErr)
		}
		parents = []object.Commit{object.BindReader(raw, r.objs).(object.Commit)}
	}
	cm := r.putCommit(t, files, parents, msg, sec)
	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: sec},
	}
	if _, err := reflog.Update(worktree.WithOwnUpdate(r.ctx, r.wt), r.repo.References(), reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: reference.MustNewName("HEAD"),
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(cm.ID()),
			Log: opt.Of(reflog.Input{
				Committer: ident,
				Message:   "commit: " + strings.TrimSpace(msg),
			}),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	tr, err := cm.Tree(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.wt.Checkout(r.ctx, worktree.CheckoutOptions{
		Mode:       worktree.CheckoutReset,
		TargetTree: object.BindReader(tr, r.objs).(object.Tree),
	}); err != nil {
		t.Fatal(err)
	}
	return cm
}

func (r *wtRig) setRef(t *testing.T, fullName string, id object.ID) {
	t.Helper()
	if _, err := r.refs.Update(r.ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    reference.MustNewName(fullName),
			New:     reference.SetDirect(id),
			NoDeref: true,
		}},
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *wtRig) writeFile(t *testing.T, relPath, content string) {
	t.Helper()
	if err := r.ws.WriteFile(r.ctx, relPath, bytes.NewReader([]byte(content)), worktree.WriteOptions{
		CreateParents: true,
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *wtRig) readFile(t *testing.T, relPath string) string {
	t.Helper()
	raw, err := r.ws.ReadFile(r.ctx, relPath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", relPath, err)
	}
	return string(raw)
}

func (r *wtRig) fileExists(t *testing.T, relPath string) bool {
	t.Helper()
	_, err := r.ws.Lstat(r.ctx, relPath)
	if errors.Is(err, worktree.ErrNoEntry) {
		return false
	}
	if err != nil {
		t.Fatalf("Lstat(%q): %v", relPath, err)
	}
	return true
}

func (r *wtRig) setUnmergedConflict(t *testing.T, path, baseTxt, oursTxt, theirsTxt string) {
	t.Helper()
	lease, err := r.idxStore.LockIndex(r.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Rollback() }()
	workIdx := index.New(object.SHA1)
	if snap := lease.Snapshot(); snap.Index != nil {
		workIdx = snap.Index.Clone()
	}
	_, _ = workIdx.Remove(path)
	putStage := func(stage index.Stage, txt string) {
		if txt == "" {
			return
		}
		b, bErr := object.NewBlob(r.ctx, object.SHA1, object.NewStringContent(txt))
		if bErr != nil {
			t.Fatal(bErr)
		}
		if pErr := r.objs.Persist(r.ctx, b); pErr != nil {
			t.Fatal(pErr)
		}
		if sErr := workIdx.Set(index.Entry{
			Path:  path,
			Mode:  object.ModeRegular,
			ID:    b.ID(),
			Stage: stage,
		}); sErr != nil {
			t.Fatal(sErr)
		}
	}
	putStage(index.StageBase, baseTxt)
	putStage(index.StageOurs, oursTxt)
	putStage(index.StageTheirs, theirsTxt)
	if _, err := lease.Commit(r.ctx, workIdx); err != nil {
		t.Fatal(err)
	}
}

type memSubmoduleConfig struct {
	urls    map[string]string
	actives map[string]bool
	gitdirs map[string]string
}

func newMemSubmoduleConfig() *memSubmoduleConfig {
	return &memSubmoduleConfig{
		urls:    make(map[string]string),
		actives: make(map[string]bool),
		gitdirs: make(map[string]string),
	}
}

func (m *memSubmoduleConfig) ResolveSubmoduleState(_ context.Context, decl rulesub.Declaration, _ string, _ attr.Reader) (rulesub.Choice, error) {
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
	return rulesub.Choice{
		Name:             decl.Name,
		Active:           act,
		HasActive:        hasAct,
		URL:              u,
		HasURL:           hasU,
		HasConfiguredURL: hasCfgU,
		Update:           decl.Update,
		Ignore:           decl.Ignore,
		Branch:           decl.Branch,
		HasBranch:        decl.HasBranch,
	}, nil
}
func (m *memSubmoduleConfig) MatchesAddActive(context.Context, string) (bool, bool, error) {
	return false, false, nil
}
func (m *memSubmoduleConfig) ResolveDefaultRemote(context.Context, reference.Name) (rulesub.DefaultRemoteInfo, error) {
	return rulesub.DefaultRemoteInfo{
		Name:      "origin",
		URL:       opt.Of("https://hosted.example/super.git"),
		URLOrigin: urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Key: "remote.origin.url"},
	}, nil
}
func (m *memSubmoduleConfig) ReadLayoutFlags(context.Context) (rulesub.LayoutFlags, error) {
	return rulesub.LayoutFlags{}, nil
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
	delete(m.actives, subName)
	delete(m.gitdirs, subName)
	return had, nil
}
func (m *memSubmoduleConfig) PrecheckSubmodulePathConfigMigration(context.Context) error { return nil }
func (m *memSubmoduleConfig) EnableSubmodulePathConfigExtension(context.Context, time.Duration) error {
	return nil
}

type memSubResolver struct {
	byPath map[string]*memSubChildHandle
	byName map[string]*memSubChildHandle
}

func (r *memSubResolver) ResolveSubmodule(_ context.Context, req porcsub.ResolveRequest) (porcsub.ChildHandle, error) {
	if h, ok := r.byPath[req.Path]; ok {
		return h, nil
	}
	if req.Name != "" {
		if h, ok := r.byName[req.Name]; ok {
			return h, nil
		}
	}
	return &memSubChildHandle{name: req.Name, path: req.Path, remoteURLs: make(map[string][]string)}, nil
}
func (r *memSubResolver) SelectDefaultGitDirMapping(_ context.Context, subName string, _ object.Format, _ map[string]string, _ bool) (string, string, string, error) {
	return subName, ".git/modules/" + subName, "mem://modules/" + subName, nil
}
func (r *memSubResolver) ScanLegacyModules(context.Context) ([]string, []string, error) {
	return nil, nil, nil
}

type memSubChildHandle struct {
	name         string
	path         string
	populated    bool
	repo         *repository.Repository
	wt           *worktree.Worktree
	remoteURLs   map[string][]string
	ownerRes     *memSubResolver
	coreWorktree string
}

func (h *memSubChildHandle) SubmoduleName() string                      { return h.name }
func (h *memSubChildHandle) SubmodulePath() string                      { return h.path }
func (h *memSubChildHandle) ModuleArea() string                         { return "mem://modules" }
func (h *memSubChildHandle) NamePart() string                           { return h.name }
func (h *memSubChildHandle) GitDirPath() string                         { return "mem://modules/" + h.name }
func (h *memSubChildHandle) CanonicalGitDir() string                    { return "mem://modules/" + h.name }
func (h *memSubChildHandle) ExpectedInPlaceGitDir() string              { return "mem://wt/" + h.path + "/.git" }
func (h *memSubChildHandle) WorktreePath() string                       { return "mem://wt/" + h.path }
func (h *memSubChildHandle) PathExists() bool                           { return h.populated }
func (h *memSubChildHandle) PathIsDir() bool                            { return h.populated }
func (h *memSubChildHandle) PathIsEmptyDir() bool                       { return false }
func (h *memSubChildHandle) Populated() bool                            { return h.populated }
func (h *memSubChildHandle) InPlaceGitDir() bool                        { return false }
func (h *memSubChildHandle) GitFile() bool                              { return h.populated }
func (h *memSubChildHandle) DanglingGitFile() bool                      { return false }
func (h *memSubChildHandle) RetainedGitDirExists() bool                 { return h.repo != nil }
func (h *memSubChildHandle) CaseFold() bool                             { return false }
func (h *memSubChildHandle) CheckForeign(context.Context) error         { return nil }
func (h *memSubChildHandle) CheckCreationOverlap(context.Context) error { return nil }
func (h *memSubChildHandle) Open(context.Context) (*repository.Repository, *worktree.Worktree, func() error, error) {
	return h.repo, h.wt, func() error { return nil }, nil
}
func (h *memSubChildHandle) HasLinkedWorktrees(context.Context) (bool, error) { return false, nil }
func (h *memSubChildHandle) ChildTarget(_ context.Context, _ *repository.Repository, childWT *worktree.Worktree, _ porcsub.Target) (porcsub.Target, error) {
	return porcsub.ForWorktree(childWT)
}
func (h *memSubChildHandle) ReadRemotes(context.Context) (map[string][]string, map[string]string, error) {
	return h.remoteURLs, nil, nil
}
func (h *memSubChildHandle) SetRemoteURL(_ context.Context, rName, u string, _ time.Duration) error {
	h.remoteURLs[rName] = []string{u}
	return nil
}
func (h *memSubChildHandle) ReadCoreWorktree(context.Context) (string, bool, error) {
	return h.coreWorktree, h.coreWorktree != "", nil
}
func (h *memSubChildHandle) SetCoreWorktree(_ context.Context, val string, unset bool, _ time.Duration) error {
	if unset {
		h.coreWorktree = ""
	} else {
		h.coreWorktree = val
	}
	return nil
}
func (h *memSubChildHandle) NeedsAbsorbedLinkRepair(context.Context, string) (bool, error) {
	return !h.populated, nil
}
func (h *memSubChildHandle) WriteAbsorbedLinks(context.Context, string, time.Duration) ([]byte, string, error) {
	h.populated = true
	h.coreWorktree = "../.."
	return []byte("gitdir: mem\n"), "../..", nil
}
func (h *memSubChildHandle) RelocateInPlaceToGitDir(context.Context) error { return nil }
func (h *memSubChildHandle) FindDescendants(context.Context) ([]porcsub.DescendantInfo, error) {
	return nil, nil
}
func (h *memSubChildHandle) RepairRelocatedDescendants(context.Context, string, string, porcsub.Target, porcsub.Target, time.Duration) ([]string, error) {
	return nil, nil
}
func (h *memSubChildHandle) RepairMovedDescendants(context.Context, string, time.Duration) ([]string, error) {
	return nil, nil
}
func (h *memSubChildHandle) DepopulateWorktree(_ context.Context, _ bool) ([]string, error) {
	h.populated = false
	_ = rRemoveSubtree(h.wt, "")
	return []string{h.path}, nil
}
func (h *memSubChildHandle) MoveWorktree(_ context.Context, newSubPath string) error {
	if h.ownerRes != nil {
		delete(h.ownerRes.byPath, h.path)
		h.ownerRes.byPath[newSubPath] = h
	}
	h.path = newSubPath
	return nil
}

func rRemoveSubtree(_ *worktree.Worktree, _ string) error { return nil }

func (r *wtRig) seedPopulatedSubmodule(t *testing.T, subName, subPath string) (porcwt.Target, *memSubChildHandle, object.ID) {
	t.Helper()
	childObjs, storeErr4 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("objmem.New: %v", storeErr4)
	}
	childRefs, storeErr5 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr5 != nil {
		t.Fatalf("refmem.New: %v", storeErr5)
	}
	childIdx, storeErr6 := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr6 != nil {
		t.Fatalf("idxmem.New: %v", storeErr6)
	}
	childWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, childObjs)
	if err != nil {
		t.Fatal(err)
	}
	b, err := object.NewBlob(r.ctx, object.SHA1, object.NewStringContent("sub-v1\n"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := object.NewEntry("lib.txt", object.ModeRegular, b)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := object.NewTree(r.ctx, object.SHA1, []object.Entry{e})
	if err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{Name: "Sub", Email: "sub@example.com", When: object.RecordedTime{Seconds: 1700000100}}
	cm, err := object.NewCommit(r.ctx, object.SHA1, object.CommitSpec{
		Tree:      tr,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("sub init\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := childObjs.Persist(r.ctx, b, tr, cm); err != nil {
		t.Fatal(err)
	}
	_, _ = childRefs.Update(r.ctx, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetDirect(cm.ID()), NoDeref: true}},
	})
	childWT, err := worktree.OpenWithOptions(childObjs, childRefs, childWS, childIdx, worktree.Options{})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = childWT.Checkout(r.ctx, worktree.CheckoutOptions{Mode: worktree.CheckoutReset, TargetTree: tr, AllowOverwriteAll: true})
	childRepo, err := repository.New(childObjs, childRefs, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}

	gm := "[submodule \"" + subName + "\"]\n\tpath = " + subPath + "\n\turl = https://hosted.example/" + subName + ".git\n"
	r.writeFile(t, ".gitmodules", gm)
	_, err = r.wt.Add(r.ctx, worktree.AddOptions{Items: worktree.LiteralAddItems(".gitmodules")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.wt.SetEntries(r.ctx, []index.Entry{{
		Path:  subPath,
		Mode:  object.ModeGitlink,
		ID:    cm.ID(),
		Stage: index.StageMerged,
	}}, worktree.DirectSetOptions{}); err != nil {
		t.Fatal(err)
	}
	// Commit superproject HEAD with `.gitmodules` and `160000` gitlink!
	headTree, err := r.wt.WriteTree(r.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var parents []object.Commit
	if headRes, hErr := reference.Resolve(r.ctx, r.refs, reference.MustNewName("HEAD")); hErr == nil && !headRes.Unborn && headRes.ID.IsSet() {
		pRaw, _ := r.objs.Object(r.ctx, headRes.ID)
		parents = []object.Commit{object.BindReader(pRaw, r.objs).(object.Commit)}
	}
	supCm, err := object.NewCommit(r.ctx, object.SHA1, object.CommitSpec{
		Tree:      headTree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("add submodule\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.objs.Persist(r.ctx, supCm); err != nil {
		t.Fatal(err)
	}
	_, _ = reflog.Update(worktree.WithOwnUpdate(r.ctx, r.wt), r.repo.References(), reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: reference.MustNewName("HEAD"),
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(supCm.ID()),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: "commit: add submodule"}),
		}},
	})
	_ = r.ws.MkdirAll(r.ctx, subPath)

	subCfg := newMemSubmoduleConfig()
	subCfg.urls[subName] = "https://hosted.example/" + subName + ".git"
	subCfg.actives[subName] = true
	res := &memSubResolver{
		byPath: make(map[string]*memSubChildHandle),
		byName: make(map[string]*memSubChildHandle),
	}
	handle := &memSubChildHandle{
		name:         subName,
		path:         subPath,
		populated:    true,
		repo:         childRepo,
		wt:           childWT,
		remoteURLs:   map[string][]string{"origin": {"https://hosted.example/" + subName + ".git"}},
		ownerRes:     res,
		coreWorktree: "../..",
	}
	res.byPath[subPath] = handle
	res.byName[subName] = handle

	subTgt, err := porcsub.ForWorktree(r.wt)
	if err != nil {
		t.Fatal(err)
	}
	subTgt = subTgt.WithConfig(subCfg).WithResolver(res).WithURLPolicy(urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error {
		return nil
	}))
	return r.target(t).WithSubmodules(&subTgt), handle, cm.ID()
}
