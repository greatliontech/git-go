package maintenance_test

import (
	"context"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
)

func mustForRepo(t testing.TB, repo *repository.Repository) maintenance.Target {
	t.Helper()
	tgt, err := maintenance.ForRepository(repo)
	if err != nil {
		t.Fatalf("ForRepository: %v", err)
	}
	return tgt
}

func mustForStores(t testing.TB, objs object.Reader, refs reference.Reader, format object.Format) maintenance.Target {
	t.Helper()
	tgt, err := maintenance.ForStores(objs, refs, format)
	if err != nil {
		t.Fatalf("ForStores: %v", err)
	}
	return tgt
}

type treeEntrySpec struct {
	Name   string
	Mode   object.Mode
	Target object.Object
}

func openTestRepo(t *testing.T, format object.Format, refBackend gitdir.RefBackend, bare bool) (*repository.Repository, gitdir.Layout) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	initOpts := gitdir.DefaultInitOptions()
	initOpts.Format = format
	initOpts.Bare = bare
	initOpts.RefBackend = refBackend
	initRepo, err := gitdir.Init(ctx, root, initOpts)
	if err != nil {
		t.Fatalf("gitdir.Init: %v", err)
	}
	closeRepoStores(initRepo)
	return openRepoAt(t, root)
}

func openRepoAt(t *testing.T, dir string) (*repository.Repository, gitdir.Layout) {
	t.Helper()
	ctx := context.Background()
	layout, err := gitdir.Discover(ctx, dir, gitdir.DefaultDiscoverOptions())
	if err != nil {
		t.Fatalf("gitdir.Discover(%s): %v", dir, err)
	}
	openOpts := gitdir.DefaultOpenOptions()
	openOpts.Resolve = gitdir.ResolveOptions{}
	openOpts.Objects.PIDLock = lockfile.PIDLockOptions{PID: os.Getpid()}
	openOpts.References.Files.CompanionPID = os.Getpid()
	openOpts.References.Reftable.CompanionPID = os.Getpid()
	repo, err := layout.Open(ctx, openOpts)
	if err != nil {
		t.Fatalf("layout.Open(%s): %v", dir, err)
	}
	t.Cleanup(func() { closeRepoStores(repo) })
	reg, _ := gitdir.RegistryOf(repo)
	return repo, reg.Layout()
}

func closeRepoStores(repo *repository.Repository) {
	if repo == nil {
		return
	}
	_ = gitdir.Close(repo)
}

func closeWorktreeWorkspace(wt *worktree.Worktree) {
	if wt == nil {
		return
	}
	if c, ok := wt.Workspace().(interface{ Close() error }); ok {
		_ = c.Close()
	}
}

func mustPersistBlob(t *testing.T, objs object.Store, data []byte) object.Blob {
	t.Helper()
	ctx := context.Background()
	b, err := object.NewBlob(ctx, objs.Format(), object.NewBytesContent(data))
	if err != nil {
		t.Fatalf("object.NewBlob: %v", err)
	}
	if err := objs.Persist(ctx, b); err != nil {
		t.Fatalf("Persist(blob): %v", err)
	}
	return b
}

func mustPersistTree(t *testing.T, objs object.Store, specs ...treeEntrySpec) object.Tree {
	t.Helper()
	ctx := context.Background()
	entries := make([]object.Entry, 0, len(specs))
	for _, sp := range specs {
		ent, err := object.NewEntry(sp.Name, sp.Mode, sp.Target)
		if err != nil {
			t.Fatalf("object.NewEntry(%s): %v", sp.Name, err)
		}
		entries = append(entries, ent)
	}
	tr, err := object.NewTree(ctx, objs.Format(), entries)
	if err != nil {
		t.Fatalf("object.NewTree: %v", err)
	}
	if err := objs.Persist(ctx, tr); err != nil {
		t.Fatalf("Persist(tree): %v", err)
	}
	return tr
}

func mustPersistCommit(t *testing.T, objs object.Store, tree object.Tree, parents []object.Commit, msg string, when time.Time) object.Commit {
	t.Helper()
	ctx := context.Background()
	ident := object.Identity{
		Name:  "Maintainer",
		Email: "maint@example.com",
		When:  object.RecordedTime{Seconds: when.Unix(), OffsetMinutes: 0},
	}
	c, err := object.NewCommit(ctx, objs.Format(), object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatalf("object.NewCommit: %v", err)
	}
	if err := objs.Persist(ctx, c); err != nil {
		t.Fatalf("Persist(commit): %v", err)
	}
	return c
}

func mustPersistTag(t *testing.T, objs object.Store, target object.Object, name, msg string, when time.Time) object.Tag {
	t.Helper()
	ctx := context.Background()
	ident := object.Identity{
		Name:  "Tagger",
		Email: "tagger@example.com",
		When:  object.RecordedTime{Seconds: when.Unix(), OffsetMinutes: 0},
	}
	tg, err := object.NewTag(ctx, objs.Format(), object.TagSpec{
		Target:  target,
		Name:    name,
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatalf("object.NewTag: %v", err)
	}
	if err := objs.Persist(ctx, tg); err != nil {
		t.Fatalf("Persist(tag): %v", err)
	}
	return tg
}

var looseProbeSeq atomic.Uint64

func mustSetDirectRef(t *testing.T, refs reference.Updater, name string, id object.ID) {
	t.Helper()
	ctx := context.Background()
	rn := reference.MustNewName(name)
	_, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    rn,
			Old:     reference.ExpectAny(),
			New:     reference.SetValue(reference.MustDirect(id)),
			NoDeref: name == "HEAD",
		}},
	})
	if err != nil {
		t.Fatalf("Update(%s -> %s): %v", name, id, err)
	}
}

func mustSetDirectRefWithLog(t *testing.T, refs reference.Store, name string, oldID, newID object.ID, when time.Time, msg string) {
	t.Helper()
	ctx := context.Background()
	rn := reference.MustNewName(name)
	ident := object.Identity{
		Name:  "Logger",
		Email: "log@example.com",
		When:  object.RecordedTime{Seconds: when.Unix(), OffsetMinutes: 0},
	}
	expect := reference.ExpectAny()
	if oldID.IsSet() && !oldID.IsNull() {
		expect = reference.ExpectID(oldID)
	}
	lw, ok := reference.UnwrapAs[reflog.BatchUpdater](refs)
	if !ok || lw == nil {
		t.Fatalf("reference store does not implement reflog.BatchUpdater")
	}
	if _, err := lw.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name:    rn,
			Old:     expect,
			New:     reference.SetValue(reference.MustDirect(newID)),
			NoDeref: name == "HEAD",
			Log:     opt.Of(reflog.Input{Committer: ident, Message: msg}),
		}},
	}); err != nil {
		t.Fatalf("UpdateWithLog(%s): %v", name, err)
	}
}

func populateLooseBlobs(t *testing.T, objs object.Store, wantCount int) []object.ID {
	t.Helper()
	ctx := context.Background()
	ids := make([]object.ID, 0, wantCount)
	for len(ids) < wantCount {
		seq := looseProbeSeq.Add(1)
		payload := fmt.Sprintf("loose-probe-%d", seq)
		b, err := object.NewBlob(ctx, objs.Format(), object.NewStringContent(payload))
		if err != nil {
			t.Fatalf("NewBlob: %v", err)
		}
		if err := objs.Persist(ctx, b); err != nil {
			t.Fatalf("Persist(loose blob): %v", err)
		}
		ids = append(ids, b.ID())
	}
	return ids
}
