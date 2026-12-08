package remotesync_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/porcelain/remotesync"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

type memRepoFixture struct {
	objs      *objmem.Store
	refs      *refmem.Store
	repo      *repository.Repository
	ws        *worktree.TreeWorkspace
	idx       *idxmem.Store
	wt        *worktree.Worktree
	cfgDir    string
	cfg       *cfgremote.RepositoryConfigStore
	committer object.Identity
}

func newMemRepoFixture(t *testing.T) *memRepoFixture {
	t.Helper()
	objs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	repo, err := repository.New(objs, refs, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	idx, storeErr3 := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr3 != nil {
		t.Fatalf("idxmem.New: %v", storeErr3)
	}
	wt, err := worktree.Open(objs, refs, ws, idx)
	if err != nil {
		t.Fatal(err)
	}
	cfgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgDir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgOpts := cfgremote.DefaultRepositoryConfigStoreOptions()
	cfgOpts.CommonDir = cfgDir
	cfgOpts.GitDir = cfgDir
	cfg := cfgremote.NewRepositoryConfigStore(cfgOpts)

	committer := object.Identity{
		Name:  "Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	_ = time.Second

	return &memRepoFixture{
		objs:      objs,
		refs:      refs,
		repo:      repo,
		ws:        ws,
		idx:       idx,
		wt:        wt,
		cfgDir:    cfgDir,
		cfg:       cfg,
		committer: committer,
	}
}

func (f *memRepoFixture) repoTarget(t *testing.T) remotesync.Target {
	t.Helper()
	tgt, err := remotesync.ForRepository(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	return tgt
}

func (f *memRepoFixture) worktreeTarget(t *testing.T) remotesync.Target {
	t.Helper()
	tgt, err := remotesync.ForWorktree(f.wt)
	if err != nil {
		t.Fatal(err)
	}
	return tgt.WithRepository(f.repo)
}

func (f *memRepoFixture) writeCommit(t *testing.T, ctx context.Context, files map[string]string, parents []object.Commit, msg string) object.Commit {
	t.Helper()
	var entries []object.Entry
	for name, body := range files {
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(body))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.objs.Persist(ctx, blob); err != nil {
			t.Fatal(err)
		}
		ent, err := object.NewEntry(name, object.ModeRegular, blob)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, ent)
	}
	tr, err := object.NewTree(ctx, object.SHA1, entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.objs.Persist(ctx, tr); err != nil {
		t.Fatal(err)
	}
	cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    f.committer,
		Committer: f.committer,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.objs.Persist(ctx, cm); err != nil {
		t.Fatal(err)
	}
	return cm
}

func (f *memRepoFixture) setRef(t *testing.T, ctx context.Context, name string, id object.ID) {
	t.Helper()
	if err := reference.Apply(ctx, f.refs, reference.Update{
		Name: reference.MustNewName(name),
		Old:  reference.ExpectAny(),
		New:  reference.SetDirect(id),
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *memRepoFixture) setSymRef(t *testing.T, ctx context.Context, name, target string) {
	t.Helper()
	if err := reference.Apply(ctx, f.refs, reference.Update{
		Name:    reference.MustNewName(name),
		Old:     reference.ExpectAny(),
		New:     reference.SetSymbolic(reference.MustNewName(target)),
		NoDeref: true,
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *memRepoFixture) localPeer(t *testing.T) transport.Peer {
	t.Helper()
	lpOpts := transport.DefaultLocalPeerOptions()
	lpOpts.Format = object.SHA1
	lpOpts.Objects = f.objs
	lpOpts.References = f.refs
	lpOpts.AllReferences = f.refs
	lpOpts.Persister = f.objs
	lpOpts.Updater = f.refs
	peer, err := transport.Local(lpOpts)
	if err != nil {
		t.Fatal(err)
	}
	return peer
}

func mustSpec(t *testing.T, raw string, mode refspec.Mode) refspec.Spec {
	t.Helper()
	sp, err := refspec.Parse(raw, mode, object.SHA1)
	if err != nil {
		t.Fatalf("Parse(%q): %v", raw, err)
	}
	return sp
}

func wildmatchGlobCompiler() pattern.GlobCompiler {
	return wildmatch.Compiler()
}

func appendRawConfig(t *testing.T, cfgDir, block string) {
	t.Helper()
	p := filepath.Join(cfgDir, "config")
	cur, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(fmt.Sprintf("%s\n%s\n", string(cur), block)), 0o644); err != nil {
		t.Fatal(err)
	}
}
