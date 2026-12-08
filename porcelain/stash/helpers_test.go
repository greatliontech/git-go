package stash_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcstash "github.com/greatliontech/git-go/porcelain/stash"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

type stashRig struct {
	ctx      context.Context
	objs     *objmem.Store
	refs     *refmem.Store
	idxStore *idxmem.Store
	ws       *worktree.TreeWorkspace
	repo     *repository.Repository
	wt       *worktree.Worktree
}

func newStashRig(t *testing.T) *stashRig {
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
	return &stashRig{
		ctx:      ctx,
		objs:     objs,
		refs:     refs,
		idxStore: idxStore,
		ws:       ws,
		repo:     repo,
		wt:       wt,
	}
}

func (r *stashRig) target(t *testing.T) porcstash.Target {
	t.Helper()
	tgt, err := porcstash.ForWorktree(r.wt)
	if err != nil {
		t.Fatal(err)
	}
	return tgt
}

func (r *stashRig) storeTarget(t *testing.T) porcstash.Target {
	t.Helper()
	tgt, err := porcstash.ForRepository(r.repo)
	if err != nil {
		t.Fatal(err)
	}
	return tgt
}

func (r *stashRig) actor(sec int64) *merge.Actor {
	return merge.ActorFromIdentity(object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: sec},
	})
}

func (r *stashRig) buildNestedTree(t *testing.T, files map[string]string) object.Tree {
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

func (r *stashRig) seedMainAt(t *testing.T, files map[string]string, msg string, sec int64) object.Commit {
	t.Helper()
	var parents []object.Commit
	if res, err := reference.Resolve(r.ctx, r.refs, reference.MustNewName("HEAD")); err == nil && !res.Unborn && res.ID.IsSet() {
		raw, oErr := r.objs.Object(r.ctx, res.ID)
		if oErr != nil {
			t.Fatal(oErr)
		}
		parents = []object.Commit{object.BindReader(raw, r.objs).(object.Commit)}
	}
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
	if _, err := r.wt.Checkout(r.ctx, worktree.CheckoutOptions{
		Mode:       worktree.CheckoutReset,
		TargetTree: tr,
	}); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(cm, r.objs).(object.Commit)
}

func (r *stashRig) writeFile(t *testing.T, relPath, content string) {
	t.Helper()
	if err := r.ws.WriteFile(r.ctx, relPath, bytes.NewReader([]byte(content)), worktree.WriteOptions{
		CreateParents: true,
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *stashRig) readFile(t *testing.T, relPath string) string {
	t.Helper()
	raw, err := r.ws.ReadFile(r.ctx, relPath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", relPath, err)
	}
	return string(raw)
}

func (r *stashRig) fileExists(t *testing.T, relPath string) bool {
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
