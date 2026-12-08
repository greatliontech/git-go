package bisect_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	pbisect "github.com/greatliontech/git-go/porcelain/bisect"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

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

func mustPersistCommitAt(t testing.TB, ctx context.Context, objs object.Store, tr object.Tree, parents []object.Commit, ts int64, msg string) object.Commit {
	t.Helper()
	ident := object.Identity{
		Name:  "Test User",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: ts, OffsetMinutes: 0},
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

type memWritableStateSource struct {
	mu     sync.RWMutex
	files  map[string][]byte
	dirs   map[string]struct{}
	locks  map[string]struct{}
	refs   reference.Reader
	format object.Format
}

func newMemWritableStateSource(format object.Format, refs reference.Reader) *memWritableStateSource {
	return &memWritableStateSource{
		files:  make(map[string][]byte),
		dirs:   make(map[string]struct{}),
		locks:  make(map[string]struct{}),
		refs:   refs,
		format: format,
	}
}

func cleanMemStatePath(p string, allowRoot bool) (string, error) {
	if p == "" || p == "." {
		if allowRoot {
			return "", nil
		}
		return "", &statefiles.OutsideRootError{Path: p, Op: "clean"}
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.IndexByte(p, 0) >= 0 {
		return "", &statefiles.OutsideRootError{Path: p, Op: "clean"}
	}
	c := path.Clean(p)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") {
		return "", &statefiles.OutsideRootError{Path: p, Op: "clean"}
	}
	return c, nil
}

func (s *memWritableStateSource) addParentsLocked(norm string) {
	for cur := norm; ; {
		sl := strings.LastIndexByte(cur, '/')
		if sl <= 0 {
			return
		}
		cur = cur[:sl]
		s.dirs[cur] = struct{}{}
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

func (s *memWritableStateSource) Lstat(ctx context.Context, p string) (statefiles.EntryInfo, error) {
	if err := ctx.Err(); err != nil {
		return statefiles.EntryInfo{}, err
	}
	norm, err := cleanMemStatePath(p, true)
	if err != nil {
		return statefiles.EntryInfo{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if norm == "" {
		return statefiles.EntryInfo{Name: "", Kind: statefiles.EntryDir}, nil
	}
	base := path.Base(norm)
	if data, ok := s.files[norm]; ok {
		return statefiles.EntryInfo{Name: base, Kind: statefiles.EntryRegular, Size: int64(len(data))}, nil
	}
	if _, ok := s.dirs[norm]; ok {
		return statefiles.EntryInfo{Name: base, Kind: statefiles.EntryDir}, nil
	}
	pfx := norm + "/"
	for k := range s.files {
		if strings.HasPrefix(k, pfx) {
			return statefiles.EntryInfo{Name: base, Kind: statefiles.EntryDir}, nil
		}
	}
	return statefiles.EntryInfo{}, fmt.Errorf("%w: %s", statefiles.ErrNoEntry, p)
}

func (s *memWritableStateSource) ReadFile(ctx context.Context, p string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := cleanMemStatePath(p, false)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	data, ok := s.files[norm]
	s.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", statefiles.ErrNoEntry, p)
	}
	return bytes.Clone(data), nil
}

func (s *memWritableStateSource) ReadDir(ctx context.Context, p string) ([]statefiles.EntryInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := cleanMemStatePath(p, true)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	pfx := ""
	if norm != "" {
		pfx = norm + "/"
		_, isDir := s.dirs[norm]
		hasChild := false
		for k := range s.files {
			if strings.HasPrefix(k, pfx) {
				hasChild = true
				break
			}
		}
		if !isDir && !hasChild {
			return nil, fmt.Errorf("%w: %s", statefiles.ErrNoEntry, p)
		}
	}
	children := make(map[string]statefiles.EntryInfo)
	for k, v := range s.files {
		rest, ok := strings.CutPrefix(k, pfx)
		if !ok || rest == "" {
			continue
		}
		if sl := strings.IndexByte(rest, '/'); sl >= 0 {
			children[rest[:sl]] = statefiles.EntryInfo{Name: rest[:sl], Kind: statefiles.EntryDir}
		} else {
			children[rest] = statefiles.EntryInfo{Name: rest, Kind: statefiles.EntryRegular, Size: int64(len(v))}
		}
	}
	for d := range s.dirs {
		rest, ok := strings.CutPrefix(d, pfx)
		if !ok || rest == "" {
			continue
		}
		name := rest
		if sl := strings.IndexByte(rest, '/'); sl >= 0 {
			name = rest[:sl]
		}
		if _, exists := children[name]; !exists {
			children[name] = statefiles.EntryInfo{Name: name, Kind: statefiles.EntryDir}
		}
	}
	out := make([]statefiles.EntryInfo, 0, len(children))
	for _, info := range children {
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b statefiles.EntryInfo) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (s *memWritableStateSource) WriteFileAtomic(ctx context.Context, p string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanMemStatePath(p, false)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.addParentsLocked(norm)
	delete(s.dirs, norm)
	s.files[norm] = bytes.Clone(data)
	s.mu.Unlock()
	return nil
}

func (s *memWritableStateSource) MkdirAll(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanMemStatePath(p, true)
	if err != nil {
		return err
	}
	if norm == "" {
		return nil
	}
	s.mu.Lock()
	s.addParentsLocked(norm)
	s.dirs[norm] = struct{}{}
	s.mu.Unlock()
	return nil
}

func (s *memWritableStateSource) RemoveFile(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanMemStatePath(p, false)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.files[norm]; !ok {
		return fmt.Errorf("%w: %s", statefiles.ErrNoEntry, p)
	}
	delete(s.files, norm)
	return nil
}

func (s *memWritableStateSource) RemoveDirAll(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanMemStatePath(p, false)
	if err != nil {
		return err
	}
	pfx := norm + "/"
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.files, norm)
	delete(s.dirs, norm)
	for k := range s.files {
		if strings.HasPrefix(k, pfx) {
			delete(s.files, k)
		}
	}
	for d := range s.dirs {
		if strings.HasPrefix(d, pfx) {
			delete(s.dirs, d)
		}
	}
	return nil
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

func (l *memStateFileLock) Write(p []byte) (int, error) { return l.buf.Write(p) }

func (l *memStateFileLock) Commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.src.mu.Lock()
	defer l.src.mu.Unlock()
	if l.finalized {
		return errors.New("lock already finalized")
	}
	l.finalized = true
	delete(l.src.locks, l.lockPath)
	delete(l.src.files, l.lockPath)
	l.src.addParentsLocked(l.target)
	delete(l.src.dirs, l.target)
	l.src.files[l.target] = bytes.Clone(l.buf.Bytes())
	return nil
}

func (l *memStateFileLock) Rollback() error {
	l.src.mu.Lock()
	defer l.src.mu.Unlock()
	if l.finalized {
		return nil
	}
	l.finalized = true
	delete(l.src.locks, l.lockPath)
	delete(l.src.files, l.lockPath)
	return nil
}

func (s *memWritableStateSource) AcquireLock(ctx context.Context, targetPath string, waitBound time.Duration) (statefiles.StateLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := cleanMemStatePath(targetPath, false)
	if err != nil {
		return nil, err
	}
	lockPath := norm + ".lock"
	deadline := time.Now().Add(waitBound)
	for {
		s.mu.Lock()
		_, held := s.locks[lockPath]
		if !held {
			s.locks[lockPath] = struct{}{}
			s.addParentsLocked(lockPath)
			s.files[lockPath] = nil
			s.mu.Unlock()
			return &memStateFileLock{src: s, target: norm, lockPath: lockPath}, nil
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

type linearBisectEnv struct {
	objs    *objmem.Store
	refs    *refmem.PureStore
	idx     *idxmem.Store
	ws      *worktree.TreeWorkspace
	state   *memWritableStateSource
	wt      *worktree.Worktree
	commits []object.Commit
	target  pbisect.Target
}

func newLinearBisectEnv(t testing.TB, ctx context.Context, format object.Format, n int) *linearBisectEnv {
	t.Helper()
	objs, storeErr := objmem.New(format, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.NewPure(format, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr2)
	}
	commits := make([]object.Commit, n)
	var parents []object.Commit
	for i := range n {
		tr := mustPersistTree(t, ctx, objs, map[string]string{
			"val.txt": fmt.Sprintf("v%d\n", i),
			"aux.txt": "const\n",
		})
		cm := mustPersistCommitAt(t, ctx, objs, tr, parents, 1_700_000_000+int64(i*60), fmt.Sprintf("commit %d\n", i))
		commits[i] = cm
		parents = []object.Commit{cm}
	}

	tip := commits[len(commits)-1]
	tipTree, err := tip.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mainBranch := reference.MustNewName("refs/heads/main")
	_, err = refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainBranch, New: reference.SetDirect(tip.ID())},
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
	if err := initIdx.LoadTree(ctx, tipTree); err != nil {
		t.Fatal(err)
	}
	snap, err := idxStore.ReadIndex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idxStore.ReplaceIndex(ctx, snap, initIdx); err != nil {
		t.Fatal(err)
	}

	ws, err := worktree.NewTreeWorkspace(format, tipTree, objs)
	if err != nil {
		t.Fatal(err)
	}
	stSrc := newMemWritableStateSource(format, refs)
	wt, err := worktree.Open(objs, refs, ws, idxStore)
	if err != nil {
		t.Fatal(err)
	}
	target, err := pbisect.ForWorktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	return &linearBisectEnv{
		objs:    objs,
		refs:    refs,
		idx:     idxStore,
		ws:      ws,
		state:   stSrc,
		wt:      wt,
		commits: commits,
		target:  target,
	}
}
