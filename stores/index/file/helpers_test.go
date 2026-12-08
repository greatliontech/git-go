package idxfile

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
)

func mustFileTestID(t testing.TB, format object.Format, hexStr string) object.ID {
	t.Helper()
	id, err := object.ParseID(format, hexStr)
	if err != nil {
		t.Fatalf("ParseID(%v, %q): %v", format, hexStr, err)
	}
	return id
}

// noIdentityTree wraps a filetree.Tree + filetree.Opener and clears HasIdentity,
// DeviceID, and Inode on Lstat results to model coarse-clock filesystems without
// stable inode identity.
type noIdentityTree struct {
	*filetree.MemTree
}

func (t noIdentityTree) Lstat(ctx context.Context, path string) (filetree.EntryInfo, error) {
	info, err := t.MemTree.Lstat(ctx, path)
	if err != nil {
		return info, err
	}
	info.HasIdentity = false
	info.DeviceID = 0
	info.Inode = 0
	return info, nil
}

func (t noIdentityTree) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	return t.MemTree.Open(ctx, path)
}

type testObjectStore struct {
	format object.Format
	mu     sync.RWMutex
	objs   map[object.ID]object.Object
}

func newTestObjectStore(format object.Format) *testObjectStore {
	return &testObjectStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *testObjectStore) Format() object.Format {
	return s.format
}

func (s *testObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.objs[id]
	return ok, nil
}

func (s *testObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	obj, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, s), nil
}

func (s *testObjectStore) Persist(ctx context.Context, roots ...object.Object) error {
	batch, err := object.CollectPersistBatch(ctx, s.format, s, nil, roots...)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range batch {
		s.objs[entry.Object.ID()] = object.BindReader(entry.Object, s)
	}
	return nil
}

func buildTestTreeID(t testing.TB, store *testObjectStore, entries []index.Entry) object.ID {
	t.Helper()
	ctx := context.Background()
	idx := index.New(store.Format())
	for _, e := range entries {
		if err := idx.Set(e); err != nil {
			t.Fatalf("idx.Set(%s): %v", e.Path, err)
		}
	}
	rootTree, err := idx.BuildTree(ctx, store)
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	return rootTree.ID()
}

type outcomeUnknownTree struct {
	filetree.Tree
	mu         sync.Mutex
	failTarget string
}

func (t *outcomeUnknownTree) setFailTarget(target string) {
	t.mu.Lock()
	t.failTarget = target
	t.mu.Unlock()
}

func (t *outcomeUnknownTree) PublishFile(ctx context.Context, path string, data []byte, opts filetree.WriteOptions) error {
	if err := t.Tree.PublishFile(ctx, path, data, opts); err != nil {
		return err
	}
	t.mu.Lock()
	fail := t.failTarget != "" && path == t.failTarget
	t.mu.Unlock()
	if fail {
		return &filetree.OutcomeUnknownError{
			Path:            path,
			RenameCompleted: true,
			Err:             errors.New("simulated post-rename directory sync failure"),
		}
	}
	return nil
}

type outcomeUnknownLock struct {
	filetree.FileLock
	parent *outcomeUnknownTree
	target string
}

func (l *outcomeUnknownLock) Commit() error {
	if err := l.FileLock.Commit(); err != nil {
		return err
	}
	l.parent.mu.Lock()
	fail := l.parent.failTarget != "" && l.target == l.parent.failTarget
	l.parent.mu.Unlock()
	if fail {
		return &filetree.OutcomeUnknownError{
			Path:            l.target,
			RenameCompleted: true,
			Err:             errors.New("simulated post-rename directory sync failure"),
		}
	}
	return nil
}

func (t *outcomeUnknownTree) LockFile(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
	fl, err := t.Tree.LockFile(ctx, path, opts)
	if err != nil {
		return nil, err
	}
	return &outcomeUnknownLock{FileLock: fl, parent: t, target: path}, nil
}

type removeFailTree struct {
	filetree.Tree
	mu         sync.Mutex
	removeErr  error
	publishErr error
}

func (t *removeFailTree) setErrors(publishErr, removeErr error) {
	t.mu.Lock()
	t.publishErr = publishErr
	t.removeErr = removeErr
	t.mu.Unlock()
}

func (t *removeFailTree) PublishFile(ctx context.Context, path string, data []byte, opts filetree.WriteOptions) error {
	t.mu.Lock()
	err := t.publishErr
	t.mu.Unlock()
	if err != nil {
		return err
	}
	return t.Tree.PublishFile(ctx, path, data, opts)
}

func (t *removeFailTree) Remove(ctx context.Context, path string) error {
	t.mu.Lock()
	err := t.removeErr
	t.mu.Unlock()
	if err != nil {
		return err
	}
	return t.Tree.Remove(ctx, path)
}

type removeFailLock struct {
	filetree.FileLock
	parent *removeFailTree
}

func (l *removeFailLock) Write(p []byte) (int, error) {
	l.parent.mu.Lock()
	err := l.parent.publishErr
	l.parent.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return l.FileLock.Write(p)
}

func (l *removeFailLock) Rollback() error {
	l.parent.mu.Lock()
	err := l.parent.removeErr
	l.parent.mu.Unlock()
	if err != nil {
		return err
	}
	return l.FileLock.Rollback()
}

func (t *removeFailTree) LockFile(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
	fl, err := t.Tree.LockFile(ctx, path, opts)
	if err != nil {
		return nil, err
	}
	return &removeFailLock{FileLock: fl, parent: t}, nil
}

func listSharedIndexNames(t testing.TB, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), sharedIndexPrefix) {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	return names
}
