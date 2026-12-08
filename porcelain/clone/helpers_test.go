package clone_test

import (
	"context"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	cfgremote "github.com/greatliontech/git-go/config/remote"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/porcelain/clone"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

type memShallowStore struct {
	*objmem.Store
	mu     sync.RWMutex
	bounds []object.ID
}

func (s *memShallowStore) UnwrapStore() object.Reader { return s.Store }

func (s *memShallowStore) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return object.NormalizeIDSet(s.bounds), nil
}

func (s *memShallowStore) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	if err := ctx.Err(); err != nil {
		return shallow.ChangeResult{}, err
	}
	s.mu.Lock()
	prev := object.NormalizeIDSet(s.bounds)
	s.mu.Unlock()
	exp := object.NormalizeIDSet(opts.Expected)
	if !slices.Equal(prev, exp) {
		return shallow.ChangeResult{}, fmt.Errorf("shallow mismatch: got %v, want %v", prev, exp)
	}
	if opts.Persist != nil {
		if err := opts.Persist(ctx, s.Store); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	if len(opts.Objects) > 0 {
		if err := s.Store.Persist(ctx, opts.Objects...); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	next := object.NormalizeIDSet(opts.Replacement)
	s.mu.Lock()
	s.bounds = slices.Clone(next)
	s.mu.Unlock()
	return shallow.ChangeResult{Previous: prev, Boundary: next}, nil
}

type memRepoFixture struct {
	format    object.Format
	baseObjs  *objmem.Store
	shStore   *memShallowStore
	prStore   *promisor.Store
	objs      object.Store
	refs      *refmem.Store
	repo      *repository.Repository
	ws        *worktree.TreeWorkspace
	idx       *idxmem.Store
	wt        *worktree.Worktree
	committer object.Identity
}

func newMemRepoFixture(t testing.TB, format object.Format) *memRepoFixture {
	t.Helper()
	baseObjs, storeErr := objmem.New(format, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	shStore := &memShallowStore{Store: baseObjs}
	prStore := promisor.WrapStore(shStore)
	refs, storeErr2 := refmem.New(format, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	repo, err := repository.New(prStore, refs, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := worktree.NewTreeWorkspace(format, nil, prStore)
	if err != nil {
		t.Fatal(err)
	}
	idx, storeErr3 := idxmem.New(format, idxmem.Options{})
	if storeErr3 != nil {
		t.Fatalf("idxmem.New: %v", storeErr3)
	}
	wt, err := worktree.Open(prStore, refs, ws, idx)
	if err != nil {
		t.Fatal(err)
	}
	committer := object.Identity{
		Name:  "Clone Tester",
		Email: "clone@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	return &memRepoFixture{
		format:    format,
		baseObjs:  baseObjs,
		shStore:   shStore,
		prStore:   prStore,
		objs:      prStore,
		refs:      refs,
		repo:      repo,
		ws:        ws,
		idx:       idx,
		wt:        wt,
		committer: committer,
	}
}

func buildNestedTree(t testing.TB, ctx context.Context, format object.Format, objs object.Store, files map[string]string) object.Tree {
	t.Helper()
	ws, err := worktree.NewTreeWorkspace(format, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		if err := ws.WriteFile(ctx, rel, strings.NewReader(content), worktree.WriteOptions{CreateParents: true}); err != nil {
			t.Fatal(err)
		}
	}
	tr, err := ws.Tree(ctx, objs)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func (f *memRepoFixture) writeCommit(t testing.TB, ctx context.Context, files map[string]string, parents []object.Commit, msg string) object.Commit {
	t.Helper()
	tr := buildNestedTree(t, ctx, f.format, f.objs, files)
	cm, err := object.NewCommit(ctx, f.format, object.CommitSpec{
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

func (f *memRepoFixture) writeAnnotatedTag(t testing.TB, ctx context.Context, tagName string, target object.Object, msg string) object.Tag {
	t.Helper()
	actor := f.committer
	tg, err := object.NewTag(ctx, f.format, object.TagSpec{
		Target:  target,
		Name:    tagName,
		Tagger:  opt.Of(actor),
		Message: object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.objs.Persist(ctx, tg); err != nil {
		t.Fatal(err)
	}
	return tg
}

func (f *memRepoFixture) setDirectRef(t testing.TB, ctx context.Context, name string, id object.ID) {
	t.Helper()
	if err := reference.Apply(ctx, f.refs, reference.Update{
		Name: reference.MustNewName(name),
		Old:  reference.ExpectAny(),
		New:  reference.SetDirect(id),
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *memRepoFixture) setSymRef(t testing.TB, ctx context.Context, name, target string) {
	t.Helper()
	if err := reference.Apply(ctx, f.refs, reference.Update{
		Name: reference.MustNewName(name),
		Old:  reference.ExpectAny(),
		New:  reference.SetSymbolic(reference.MustNewName(target)),
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *memRepoFixture) wirePeer(t testing.TB) transport.Peer {
	t.Helper()
	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = f.format
	upOpts.Objects = f.objs
	upOpts.References = f.refs
	upOpts.Shallow = f.shStore
	upOpts.Promisor = f.prStore
	upOpts.IDPolicy = transport.IDPolicyAnythingInStore

	rpOpts := transport.DefaultReceivePackOptions()
	rpOpts.Format = f.format
	rpOpts.Objects = f.objs
	rpOpts.Persister = f.objs
	rpOpts.References = f.refs
	rpOpts.AllReferences = f.refs
	rpOpts.Updater = f.refs
	rpOpts.IDPolicy = transport.IDPolicyAnythingInStore

	memOpts := transport.DefaultInMemoryDialerOptions()
	memOpts.Format = f.format
	memOpts.UploadPack = upOpts
	memOpts.ReceivePack = rpOpts

	dial := transport.DefaultDialOptions()
	dial.Carriers = dial.Carriers.WithCarrier("file", transport.NewInMemoryCarrier(memOpts))
	dial.SchemePolicy = transport.AllowAllSchemes()
	peer, err := transport.Dial(context.Background(), "/mem-origin", dial)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	return peer
}

func seedLocalDiskRepo(t *testing.T, repoDir string, bare bool, files map[string]string) (*repository.Repository, object.ID) {
	t.Helper()
	ctx := context.Background()
	initOpts := gitdir.DefaultInitOptions()
	initOpts.Bare = bare
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := gitdir.Init(ctx, repoDir, initOpts)
	if err != nil {
		t.Fatalf("gitdir.Init(%s): %v", repoDir, err)
	}

	actor := object.Identity{
		Name:  "Disk Author",
		Email: "disk@example.com",
		When:  object.RecordedTime{Seconds: 1700000500, OffsetMinutes: 0},
	}

	tr := buildNestedTree(t, ctx, object.SHA1, repo.Objects(), files)
	cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr,
		Author:    actor,
		Committer: actor,
		Message:   object.NewStringContent("seed commit\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, cm); err != nil {
		t.Fatal(err)
	}
	var realWT *worktree.Worktree
	updCtx := ctx
	if !bare {
		var wErr error
		realWT, wErr = repo.Worktree(ctx)
		if wErr != nil {
			t.Fatal(wErr)
		}
		updCtx = worktree.WithOwnUpdate(ctx, realWT)
	}
	if err := reference.Apply(updCtx, repo.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		Old:  reference.ExpectAny(),
		New:  reference.SetDirect(cm.ID()),
	}); err != nil {
		t.Fatal(err)
	}
	if !bare {
		coOpts := worktree.DefaultCheckoutOptions()
		coOpts.Mode = worktree.CheckoutReset
		coOpts.TargetTree = tr
		coOpts.AllowOverwriteAll = true
		if _, cErr := realWT.Checkout(ctx, coOpts); cErr != nil {
			t.Fatal(cErr)
		}
	}
	_ = os.MkdirAll(filepath.Dir(repoDir), 0o755)
	return repo, cm.ID()
}

func newDiskCloneConfigAndSubmoduleHooks() (
	clone.ConfigStore,
	clone.SubmoduleHooks,
	transport.DialOptions,
) {
	cfg := cfgremote.NewRepositoryConfigStore(cfgremote.DefaultRepositoryConfigStoreOptions())
	hooks := clone.SubmoduleHooks{
		ParentConfigOpener: func(commonDir, gitDir string) submodule.ConfigStore {
			return cfgstores.NewSubmoduleConfigStore(cfgstores.SubmoduleConfigStoreOptions{
				CommonDir: commonDir,
				GitDir:    gitDir,
			})
		},
		ChildConfigOpener: submodule.ChildConfigOpenerFunc(func(commonDir, gitDir string) submodule.ConfigReader {
			return cfgstores.NewSubmoduleConfigStore(cfgstores.SubmoduleConfigStoreOptions{
				CommonDir: commonDir,
				GitDir:    gitDir,
			})
		}),
	}
	dial := transport.DefaultDialOptions()
	dial.Carriers = dial.Carriers.WithCarrier("file", gitdir.NewLocalCarrier(gitdir.DefaultLocalCarrierOptions()))
	dial.SchemePolicy = transport.AllowAllSchemes()
	dial.URLPolicy = urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error {
		return nil
	})
	return cfg, hooks, dial
}

type singleMainWTRegistry struct {
	main *worktree.Worktree
}

func (r singleMainWTRegistry) MainWorktree(context.Context) (*worktree.Worktree, error) {
	return r.main, nil
}

func (r singleMainWTRegistry) LinkedWorktrees(context.Context) ([]*worktree.Worktree, error) {
	return nil, nil
}

func superWTCommitOptions(actor object.Identity, msg string) worktree.CommitOptions {
	opts := worktree.DefaultCommitOptions()
	a := merge.ActorFromIdentity(actor)
	opts.Prepare.Author = a
	opts.Prepare.Committer = a
	opts.Prepare.Message = []byte(msg)
	opts.HistoryActor = a
	return opts
}
