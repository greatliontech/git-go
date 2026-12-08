package rerere_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/worktree"
)

func testActor() *merge.Actor {
	when := object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0}
	return &merge.Actor{
		Name:  "Test User",
		Email: "test@example.com",
		When:  &when,
	}
}

func mustLiteralPathspec(t testing.TB, paths ...string) pathspec.Pathspec {
	t.Helper()
	items := make([]pathspec.ItemSpec, len(paths))
	for i, p := range paths {
		items[i] = pathspec.ItemSpec{Path: p, Mode: pathspec.PatternLiteral}
	}
	ps, err := pathspec.New(pathspec.Spec{Items: items})
	if err != nil {
		t.Fatalf("pathspec.New: %v", err)
	}
	return ps
}

func makeConflictID(t testing.TB, format object.Format, seed byte) rerere.ConflictIdentity {
	t.Helper()
	raw := bytes.Repeat([]byte{seed}, format.RawSize())
	id, err := rerere.ConflictIdentityFromRaw(format, raw)
	if err != nil {
		t.Fatalf("ConflictIdentityFromRaw: %v", err)
	}
	return id
}

func mustPersistTree(t testing.TB, ctx context.Context, objs object.Store, files map[string]string) object.Tree {
	t.Helper()
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	idx := index.New(objs.Format())
	for _, p := range keys {
		b, err := object.NewBlob(ctx, objs.Format(), object.NewStringContent(files[p]))
		if err != nil {
			t.Fatal(err)
		}
		if err := objs.Persist(ctx, b); err != nil {
			t.Fatal(err)
		}
		if err := idx.Set(index.Entry{
			Path:  p,
			Mode:  object.ModeRegular,
			ID:    b.ID(),
			Stage: index.StageMerged,
		}); err != nil {
			t.Fatal(err)
		}
	}
	tr, err := idx.BuildTree(ctx, objs)
	if err != nil {
		t.Fatal(err)
	}
	return object.BindReader(tr, objs).(object.Tree)
}

func mustPersistCommit(t testing.TB, ctx context.Context, objs object.Store, tr object.Tree, parents []object.Commit, msg string) object.Commit {
	t.Helper()
	ident := object.Identity{
		Name:  "Test User",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}
	cm, err := object.NewCommit(ctx, objs.Format(), object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, cm); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(cm, objs).(object.Commit)
}

// memWritableStateSource adapts a filetree.MemTree to worktree.StateSource +
// statefiles.WritableStateTreeOpener for pure in-memory worktree tests.
type memWritableStateSource struct {
	tree   *filetree.MemTree
	refs   reference.Reader
	format object.Format
	mu     sync.Mutex
	locks  map[string]struct{}
}

func newMemWritableStateSource(format object.Format, refs reference.Reader) *memWritableStateSource {
	return &memWritableStateSource{
		tree:   filetree.NewMem(filetree.MemOptions{}),
		refs:   refs,
		format: format,
		locks:  make(map[string]struct{}),
	}
}

func (s *memWritableStateSource) ReadState(ctx context.Context) (worktree.OperationSummary, error) {
	return worktree.ReadNativeSummary(ctx, s, s.refs, s.format)
}

func (s *memWritableStateSource) OpenWritableStateTree(ctx context.Context) (statefiles.WritableStateTree, io.Closer, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return s, io.NopCloser(strings.NewReader("")), nil
}

func (s *memWritableStateSource) Lstat(ctx context.Context, path string) (statefiles.EntryInfo, error) {
	fi, err := s.tree.Lstat(ctx, path)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return statefiles.EntryInfo{}, fmt.Errorf("%w: %w", statefiles.ErrNoEntry, err)
		}
		return statefiles.EntryInfo{}, err
	}
	kind := statefiles.EntryRegular
	if fi.Kind == filetree.KindDirectory {
		kind = statefiles.EntryDir
	}
	return statefiles.EntryInfo{Name: fi.Name, Kind: kind, Size: int64(fi.Size)}, nil
}

func (s *memWritableStateSource) ReadFile(ctx context.Context, path string) ([]byte, error) {
	b, err := s.tree.ReadFile(ctx, path)
	if errors.Is(err, filetree.ErrNoEntry) {
		return nil, fmt.Errorf("%w: %w", statefiles.ErrNoEntry, err)
	}
	return b, err
}

func (s *memWritableStateSource) ReadDir(ctx context.Context, path string) ([]statefiles.EntryInfo, error) {
	ents, err := s.tree.ReadDir(ctx, path)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return nil, fmt.Errorf("%w: %w", statefiles.ErrNoEntry, err)
		}
		return nil, err
	}
	out := make([]statefiles.EntryInfo, len(ents))
	for i, e := range ents {
		k := statefiles.EntryRegular
		if e.Kind == filetree.KindDirectory {
			k = statefiles.EntryDir
		}
		out[i] = statefiles.EntryInfo{Name: e.Name, Kind: k, Size: int64(e.Size)}
	}
	return out, nil
}

func (s *memWritableStateSource) WriteFileAtomic(ctx context.Context, path string, data []byte) error {
	return s.tree.PublishFile(ctx, path, data, filetree.WriteOptions{CreateParents: true})
}

func (s *memWritableStateSource) MkdirAll(ctx context.Context, path string) error {
	return s.tree.MkdirAll(ctx, path)
}

func (s *memWritableStateSource) RemoveFile(ctx context.Context, path string) error {
	err := s.tree.Remove(ctx, path)
	if errors.Is(err, filetree.ErrNoEntry) {
		return fmt.Errorf("%w: %w", statefiles.ErrNoEntry, err)
	}
	return err
}

func (s *memWritableStateSource) RemoveDirAll(ctx context.Context, path string) error {
	ents, err := s.tree.ReadDir(ctx, path)
	if err == nil {
		for _, e := range ents {
			child := path + "/" + e.Name
			if e.Kind == filetree.KindDirectory {
				_ = s.RemoveDirAll(ctx, child)
			} else {
				_ = s.tree.Remove(ctx, child)
			}
		}
	}
	rErr := s.tree.Remove(ctx, path)
	if errors.Is(rErr, filetree.ErrNoEntry) {
		return nil
	}
	return rErr
}

func (s *memWritableStateSource) SyncDir(ctx context.Context, _ string) error {
	return ctx.Err()
}

type memStateFileLock struct {
	src       *memWritableStateSource
	target    string
	lockPath  string
	buf       bytes.Buffer
	finalized bool
}

func (l *memStateFileLock) Write(p []byte) (int, error) {
	return l.buf.Write(p)
}

func (l *memStateFileLock) Commit(ctx context.Context) error {
	l.src.mu.Lock()
	if l.finalized {
		l.src.mu.Unlock()
		return errors.New("lock already finalized")
	}
	l.finalized = true
	delete(l.src.locks, l.lockPath)
	l.src.mu.Unlock()
	_ = l.src.tree.Remove(context.WithoutCancel(ctx), l.lockPath)
	return l.src.tree.PublishFile(ctx, l.target, l.buf.Bytes(), filetree.WriteOptions{CreateParents: true})
}

func (l *memStateFileLock) Rollback() error {
	l.src.mu.Lock()
	if l.finalized {
		l.src.mu.Unlock()
		return nil
	}
	l.finalized = true
	delete(l.src.locks, l.lockPath)
	l.src.mu.Unlock()
	_ = l.src.tree.Remove(context.Background(), l.lockPath)
	return nil
}

func (s *memWritableStateSource) AcquireLock(ctx context.Context, targetPath string, waitBound time.Duration) (statefiles.StateLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lockPath := targetPath + ".lock"
	deadline := time.Now().Add(waitBound)
	for {
		s.mu.Lock()
		_, held := s.locks[lockPath]
		if !held {
			s.locks[lockPath] = struct{}{}
			s.mu.Unlock()
			_ = s.tree.AddFile(ctx, lockPath, nil, filetree.WriteOptions{CreateParents: true})
			return &memStateFileLock{src: s, target: targetPath, lockPath: lockPath}, nil
		}
		s.mu.Unlock()
		if waitBound <= 0 || !time.Now().Before(deadline) {
			return nil, &statefiles.LockHeldError{Path: lockPath}
		}
		timer := time.NewTimer(min(5*time.Millisecond, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

type testWorktreeEnv struct {
	objs  *objmem.Store
	refs  *refmem.PureStore
	idx   *idxmem.Store
	ws    *worktree.TreeWorkspace
	state *memWritableStateSource
	wt    *worktree.Worktree
}

func newTestWorktreeEnv(t testing.TB, ctx context.Context, format object.Format, initialFiles map[string]string) *testWorktreeEnv {
	t.Helper()
	objs, storeErr := objmem.New(format, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.NewPure(format, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr2)
	}
	tr := mustPersistTree(t, ctx, objs, initialFiles)
	cm := mustPersistCommit(t, ctx, objs, tr, nil, "initial\n")
	mainBranch := reference.MustNewName("refs/heads/main")
	_, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainBranch, New: reference.SetDirect(cm.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainBranch)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	idxStore, storeErr3 := idxmem.New(format, idxmem.Options{})
	if storeErr3 != nil {
		t.Fatalf("idxmem.New: %v", storeErr3)
	}
	initIdx := index.New(format)
	if err := initIdx.LoadTree(ctx, tr); err != nil {
		t.Fatal(err)
	}
	snap, err := idxStore.ReadIndex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idxStore.ReplaceIndex(ctx, snap, initIdx); err != nil {
		t.Fatal(err)
	}

	ws, err := worktree.NewTreeWorkspace(format, tr, objs)
	if err != nil {
		t.Fatal(err)
	}
	stSrc := newMemWritableStateSource(format, refs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   stSrc,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &testWorktreeEnv{
		objs:  objs,
		refs:  refs,
		idx:   idxStore,
		ws:    ws,
		state: stSrc,
		wt:    wt,
	}
}
