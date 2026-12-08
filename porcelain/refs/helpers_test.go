package refs_test

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/object"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

type memBranchEntry struct {
	remote     string
	merges     []string
	rebase     string
	pushesToUp bool
}

type memRefsConfigStore struct {
	autoMerge          settings.AutoMergePolicy
	autoRebase         settings.AutoRebasePolicy
	branchSort         []settings.SortKey
	tagSort            []settings.SortKey
	versionSuffixes    []string
	deleteMergedOptOut map[string]bool
	branches           map[string]memBranchEntry
	remotePrefixByName map[string]string // e.g. "origin" -> "refs/remotes/origin/"
	failSetTracking    error
}

func newMemRefsConfigStore() *memRefsConfigStore {
	return &memRefsConfigStore{
		autoMerge:          settings.AutoMergeTrue,
		autoRebase:         settings.AutoRebaseNever,
		deleteMergedOptOut: make(map[string]bool),
		branches:           make(map[string]memBranchEntry),
		remotePrefixByName: map[string]string{
			"origin": "refs/remotes/origin/",
		},
	}
}

func (m *memRefsConfigStore) ReadBranchSettings(_ context.Context) (settings.BranchSettings, error) {
	return settings.BranchSettings{
		AutoMerge:           m.autoMerge,
		AutoRebase:          m.autoRebase,
		BranchSort:          slices.Clone(m.branchSort),
		TagSort:             slices.Clone(m.tagSort),
		VersionSortSuffixes: slices.Clone(m.versionSuffixes),
		DeleteMergedOptOut:  maps.Clone(m.deleteMergedOptOut),
	}, nil
}

func (m *memRefsConfigStore) LookupBranchTracking(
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

func (m *memRefsConfigStore) ResolveRemoteTrackingMatches(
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

func (m *memRefsConfigStore) SetBranchTracking(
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

func (m *memRefsConfigStore) UnsetBranchUpstream(_ context.Context, branch string, _ time.Duration) (bool, error) {
	b, ok := m.branches[branch]
	if !ok || (b.remote == "" && len(b.merges) == 0) {
		return false, nil
	}
	b.remote = ""
	b.merges = nil
	m.branches[branch] = b
	return true, nil
}

func (m *memRefsConfigStore) RemoveBranchSection(_ context.Context, branch string, _ time.Duration) (bool, error) {
	if _, ok := m.branches[branch]; !ok {
		return false, nil
	}
	delete(m.branches, branch)
	return true, nil
}

func (m *memRefsConfigStore) RenameBranchSection(_ context.Context, oldBranch, newBranch string, _ time.Duration) (bool, error) {
	b, ok := m.branches[oldBranch]
	if !ok {
		return false, nil
	}
	delete(m.branches, oldBranch)
	m.branches[newBranch] = b
	return true, nil
}

func (m *memRefsConfigStore) CopyBranchSection(_ context.Context, srcBranch, dstBranch string, _ time.Duration) (bool, error) {
	b, ok := m.branches[srcBranch]
	if !ok {
		return false, nil
	}
	cp := b
	cp.merges = slices.Clone(b.merges)
	m.branches[dstBranch] = cp
	return true, nil
}

type refsRig struct {
	ctx      context.Context
	objs     *objmem.Store
	refs     *refmem.Store
	idxStore *idxmem.Store
	ws       *worktree.TreeWorkspace
	cfg      *memRefsConfigStore
	repo     *repository.Repository
	wt       *worktree.Worktree
}

func newRefsRig(t *testing.T) *refsRig {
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
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    reference.MustNewName("HEAD"),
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
	repo, err := repository.New(objs, refs, repository.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	wt, err := worktree.OpenWithOptions(repo.Objects(), repo.References(), ws, idxStore, worktree.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	return &refsRig{
		ctx:      ctx,
		objs:     objs,
		refs:     refs,
		idxStore: idxStore,
		ws:       ws,
		cfg:      newMemRefsConfigStore(),
		repo:     repo,
		wt:       wt,
	}
}

func (r *refsRig) target(t *testing.T) porcrefs.Target {
	t.Helper()
	tgt, err := porcrefs.ForWorktree(r.wt)
	if err != nil {
		t.Fatal(err)
	}
	return tgt.WithConfig(r.cfg)
}

func (r *refsRig) putCommit(t *testing.T, files map[string]string, parents []object.Commit, msg string, sec int64) object.Commit {
	t.Helper()
	entries := make([]object.Entry, 0, len(files))
	for name, content := range files {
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
	tr, err := object.NewTree(r.ctx, object.SHA1, entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.objs.Persist(r.ctx, tr); err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: sec},
	}
	cm, err := object.NewCommit(r.ctx, object.SHA1, object.CommitSpec{
		Tree:      object.BindReader(tr, r.objs).(object.Tree),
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

func (r *refsRig) setRef(t *testing.T, fullName string, id object.ID) {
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
