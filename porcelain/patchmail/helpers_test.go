package patchmail_test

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
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/patchmail"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

type fixedClock struct {
	now time.Time
}

func (c fixedClock) Now() time.Time      { return c.now }
func (c fixedClock) Step() time.Duration { return time.Nanosecond }

func probeActor() *merge.Actor {
	when := object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0}
	return &merge.Actor{
		Name:  "Probe",
		Email: "probe@example.test",
		When:  &when,
	}
}

func mustPersistBlob(t testing.TB, ctx context.Context, objs object.Store, content string) object.Blob {
	t.Helper()
	b, err := object.NewBlob(ctx, objs.Format(), object.NewStringContent(content))
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, b); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(b, objs).(object.Blob)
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
		b := mustPersistBlob(t, ctx, objs, files[p])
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

func mustPersistCommit(
	t testing.TB,
	ctx context.Context,
	objs object.Store,
	tr object.Tree,
	parents []object.Commit,
	author, committer object.Identity,
	msg string,
) object.Commit {
	t.Helper()
	cm, err := object.NewCommit(ctx, objs.Format(), object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    author,
		Committer: committer,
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

type memStateTree struct {
	mu     sync.RWMutex
	files  map[string][]byte
	dirs   map[string]struct{}
	locks  map[string]struct{}
	refs   reference.Reader
	format object.Format
}

func newMemStateTree(format object.Format, refs reference.Reader) *memStateTree {
	return &memStateTree{
		files:  make(map[string][]byte),
		dirs:   make(map[string]struct{}),
		locks:  make(map[string]struct{}),
		refs:   refs,
		format: format,
	}
}

func cleanStatePath(p string, allowRoot bool) (string, error) {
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

func (s *memStateTree) addParentsLocked(norm string) {
	for cur := norm; ; {
		sl := strings.LastIndexByte(cur, '/')
		if sl <= 0 {
			return
		}
		cur = cur[:sl]
		s.dirs[cur] = struct{}{}
	}
}

func (s *memStateTree) ReadState(ctx context.Context) (worktree.OperationSummary, error) {
	return worktree.ReadNativeSummary(ctx, s, s.refs, s.format)
}

func (s *memStateTree) OpenWritableStateTree(ctx context.Context) (statefiles.WritableStateTree, io.Closer, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return s, io.NopCloser(strings.NewReader("")), nil
}

func (s *memStateTree) Lstat(ctx context.Context, p string) (statefiles.EntryInfo, error) {
	if err := ctx.Err(); err != nil {
		return statefiles.EntryInfo{}, err
	}
	norm, err := cleanStatePath(p, true)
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

func (s *memStateTree) ReadFile(ctx context.Context, p string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := cleanStatePath(p, false)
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

func (s *memStateTree) ReadDir(ctx context.Context, p string) ([]statefiles.EntryInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := cleanStatePath(p, true)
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

func (s *memStateTree) WriteFileAtomic(ctx context.Context, p string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanStatePath(p, false)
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

func (s *memStateTree) MkdirAll(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanStatePath(p, true)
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

func (s *memStateTree) RemoveFile(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanStatePath(p, false)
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

func (s *memStateTree) RemoveDirAll(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanStatePath(p, false)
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

func (s *memStateTree) SyncDir(ctx context.Context, _ string) error {
	return ctx.Err()
}

type memStateLock struct {
	src       *memStateTree
	target    string
	lockPath  string
	buf       bytes.Buffer
	finalized bool
}

func (l *memStateLock) Write(p []byte) (int, error) { return l.buf.Write(p) }

func (l *memStateLock) Commit(ctx context.Context) error {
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

func (l *memStateLock) Rollback() error {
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

func (s *memStateTree) AcquireLock(ctx context.Context, targetPath string, waitBound time.Duration) (statefiles.StateLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := cleanStatePath(targetPath, false)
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
			return &memStateLock{src: s, target: norm, lockPath: lockPath}, nil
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

type patchmailEnv struct {
	objs     *objmem.Store
	refs     *refmem.Store
	idx      *idxmem.Store
	ws       *worktree.TreeWorkspace
	state    *memStateTree
	wt       *worktree.Worktree
	repo     *repository.Repository
	root     object.Commit
	wtTarget patchmail.Target
	rpTarget patchmail.Target
	stTarget patchmail.Target
	cpTarget patchmail.Target
}

func newPatchmailEnv(t testing.TB, ctx context.Context, files map[string]string) *patchmailEnv {
	t.Helper()
	format := object.SHA1
	objs, storeErr := objmem.New(format, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.New(format, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}

	ident := object.Identity{
		Name:  "Probe",
		Email: "probe@example.test",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}
	tr := mustPersistTree(t, ctx, objs, files)
	root := mustPersistCommit(t, ctx, objs, tr, nil, ident, ident, "initial commit\n")

	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(root.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
		},
	}); err != nil {
		t.Fatal(err)
	}

	repo, err := repository.New(objs, refs, repository.DefaultOptions())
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
	state := newMemStateTree(format, refs)
	wtOpts := worktree.DefaultOptions()
	wtOpts.State = state
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, wtOpts)
	if err != nil {
		t.Fatal(err)
	}

	wtTarget, err := patchmail.ForWorktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	rpTarget, err := patchmail.ForRepository(repo)
	if err != nil {
		t.Fatal(err)
	}
	stTarget, err := patchmail.ForStores(objs, refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	cpTarget, err := patchmail.ForComputational(objs)
	if err != nil {
		t.Fatal(err)
	}

	return &patchmailEnv{
		objs:     objs,
		refs:     refs,
		idx:      idxStore,
		ws:       ws,
		state:    state,
		wt:       wt,
		repo:     repo,
		root:     root,
		wtTarget: wtTarget,
		rpTarget: rpTarget,
		stTarget: stTarget,
		cpTarget: cpTarget,
	}
}
