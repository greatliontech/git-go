package log_test

import (
	"context"
	"github.com/greatliontech/git-go/lib/opt"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

type logRig struct {
	ctx      context.Context
	objs     *objmem.Store
	refs     *refmem.Store
	idxStore *idxmem.Store
	ws       *worktree.TreeWorkspace
	state    *worktree.MemStateSource
	repo     *repository.Repository
	wt       *worktree.Worktree
}

func newLogRig(t *testing.T) *logRig {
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
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("HEAD"),
				New:  reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
			},
		},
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
	stSrc := worktree.NewMemStateSource(worktree.OperationSummary{})
	repo, err := repository.New(objs, refs, repository.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	wtOpts := worktree.DefaultOptions()
	wtOpts.State = stSrc
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, wtOpts)
	if err != nil {
		t.Fatal(err)
	}
	return &logRig{
		ctx:      ctx,
		objs:     objs,
		refs:     refs,
		idxStore: idxStore,
		ws:       ws,
		state:    stSrc,
		repo:     repo,
		wt:       wt,
	}
}

func (r *logRig) putBlob(t *testing.T, content string) object.Blob {
	t.Helper()
	b, err := object.NewBlob(r.ctx, object.SHA1, object.NewStringContent(content))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.objs.Persist(r.ctx, b); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(b, r.objs).(object.Blob)
}

func (r *logRig) putTree(t *testing.T, files map[string]string) object.Tree {
	t.Helper()
	return r.buildSubtree(t, files, "")
}

func (r *logRig) buildSubtree(t *testing.T, files map[string]string, prefix string) object.Tree {
	t.Helper()
	direct := make(map[string]object.Entry)
	childGroups := make(map[string]map[string]string)

	for fullPath, content := range files {
		rel := fullPath
		if prefix != "" {
			rel = fullPath[len(prefix)+1:]
		}
		var seg string
		for i := 0; i < len(rel); i++ {
			if rel[i] == '/' {
				seg = rel[:i]
				break
			}
		}
		if seg == "" {
			blob := r.putBlob(t, content)
			ent, err := object.NewEntry(rel, object.ModeRegular, blob)
			if err != nil {
				t.Fatal(err)
			}
			direct[rel] = ent
			continue
		}
		subPrefix := seg
		if prefix != "" {
			subPrefix = prefix + "/" + seg
		}
		if childGroups[subPrefix] == nil {
			childGroups[subPrefix] = make(map[string]string)
		}
		childGroups[subPrefix][fullPath] = content
	}

	entries := make([]object.Entry, 0, len(direct)+len(childGroups))
	for _, ent := range direct {
		entries = append(entries, ent)
	}
	for subPrefix, grp := range childGroups {
		subTree := r.buildSubtree(t, grp, subPrefix)
		name := subPrefix
		if prefix != "" {
			name = subPrefix[len(prefix)+1:]
		}
		ent, err := object.NewEntry(name, object.ModeDir, subTree)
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

func (r *logRig) putCommitWithIdentities(
	t *testing.T,
	tr object.Tree,
	parents []object.Commit,
	authorName, committerName, msg string,
	sec int64,
	extra []object.Header,
) object.Commit {
	t.Helper()
	author := object.Identity{
		Name:  authorName,
		Email: authorName + "@example.com",
		When:  object.RecordedTime{Seconds: sec},
	}
	committer := object.Identity{
		Name:  committerName,
		Email: committerName + "@example.com",
		When:  object.RecordedTime{Seconds: sec},
	}
	cm, err := object.NewCommit(r.ctx, object.SHA1, object.CommitSpec{
		Tree:         tr,
		Parents:      parents,
		Author:       author,
		Committer:    committer,
		ExtraHeaders: extra,
		Message:      object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.objs.Persist(r.ctx, cm); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(cm, r.objs).(object.Commit)
}

func (r *logRig) putCommit(t *testing.T, tr object.Tree, parents []object.Commit, msg string, sec int64) object.Commit {
	t.Helper()
	return r.putCommitWithIdentities(t, tr, parents, "alice", "alice", msg, sec, nil)
}

func (r *logRig) putTag(t *testing.T, name string, target object.Object, msg string, sec int64) object.Tag {
	t.Helper()
	tagger := object.Identity{
		Name:  "Tagger",
		Email: "tagger@example.com",
		When:  object.RecordedTime{Seconds: sec},
	}
	tg, err := object.NewTag(r.ctx, object.SHA1, object.TagSpec{
		Target:  target,
		Name:    name,
		Tagger:  opt.Of(tagger),
		Message: object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.objs.Persist(r.ctx, tg); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(tg, r.objs).(object.Tag)
}

func (r *logRig) setRef(t *testing.T, name string, id object.ID) {
	t.Helper()
	if _, err := r.refs.Update(r.ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName(name), New: reference.SetDirect(id)},
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *logRig) setSymbolicRef(t *testing.T, name, target string) {
	t.Helper()
	if _, err := r.refs.Update(r.ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName(name), New: reference.SetSymbolic(reference.MustNewName(target)), NoDeref: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *logRig) replaceIndex(t *testing.T, idx *index.Index) {
	t.Helper()
	snap, err := r.idxStore.ReadIndex(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.idxStore.ReplaceIndex(r.ctx, snap, idx); err != nil {
		t.Fatal(err)
	}
}

type memReflogReader struct {
	entries map[reference.Name][]reflog.Entry
}

func (m *memReflogReader) History(_ context.Context, name reference.Name) ([]reflog.Entry, error) {
	return m.entries[name], nil
}

func (m *memReflogReader) HistoryNames(_ context.Context) ([]reference.Name, error) {
	out := make([]reference.Name, 0, len(m.entries))
	for name := range m.entries {
		out = append(out, name)
	}
	return out, nil
}

type sizedReaderWrapper struct {
	object.Reader
	sizes map[object.ID]uint64
}

func (s sizedReaderWrapper) StoredSize(_ context.Context, id object.ID) (uint64, error) {
	return s.sizes[id], nil
}
