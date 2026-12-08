package objcommitgraph

import (
	"context"
	"fmt"
	"io"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/stores/object/mem"
)

type testFixtureCommitOpts struct {
	files map[string]string
	msg   string
}

func newMemTree() *filetree.MemTree {
	return filetree.NewMem(filetree.MemOptions{})
}

func newTestMemObjectStore(format object.Format) *objmem.Store {
	s, err := objmem.New(format, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	return s
}

func persistTestCommit(
	t testing.TB,
	store *objmem.Store,
	sec int64,
	parents []object.Commit,
	opts testFixtureCommitOpts,
) object.Commit {
	t.Helper()
	ctx := context.Background()
	format := store.Format()

	files := make(map[string]string)
	if len(parents) > 0 {
		pTree, err := parents[0].Tree(ctx)
		if err != nil {
			t.Fatalf("parent Tree: %v", err)
		}
		collectFlatTreeStrings(t, ctx, "", pTree, files)
	}
	maps.Copy(files, opts.files)

	rootTree := buildNestedTree(t, ctx, store, format, files)
	ident := object.Identity{
		Name:  "Graph Author",
		Email: "graph@example.com",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 0},
	}
	msg := opts.msg
	if msg == "" {
		msg = fmt.Sprintf("commit at %d\n", sec)
	}
	c, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      rootTree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	if err := store.Persist(ctx, c); err != nil {
		t.Fatalf("Persist commit: %v", err)
	}
	obj, err := store.Object(ctx, c.ID())
	if err != nil {
		t.Fatalf("store.Object(commit): %v", err)
	}
	return obj.(object.Commit)
}

func collectFlatTreeStrings(t testing.TB, ctx context.Context, prefix string, tr object.Tree, dst map[string]string) {
	t.Helper()
	entries, err := tr.Entries(ctx)
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	for _, e := range entries {
		full := e.Name()
		if prefix != "" {
			full = prefix + "/" + e.Name()
		}
		obj, ok := e.Object()
		if !ok || obj == nil {
			t.Fatalf("missing bound object for %s", full)
		}
		if e.Mode() == object.ModeDir {
			collectFlatTreeStrings(t, ctx, full, obj.(object.Tree), dst)
			continue
		}
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			t.Fatalf("ReadAll(%s): %v", full, err)
		}
		dst[full] = string(raw)
	}
}

func buildNestedTree(
	t testing.TB,
	ctx context.Context,
	store *objmem.Store,
	format object.Format,
	files map[string]string,
) object.Tree {
	t.Helper()
	directBlobs := make(map[string]object.Blob)
	subdirs := make(map[string]map[string]string)

	for relPath, content := range files {
		if content == "" && relPath == "__delete__" {
			continue
		}
		slash := -1
		for i := 0; i < len(relPath); i++ {
			if relPath[i] == '/' {
				slash = i
				break
			}
		}
		if slash < 0 {
			b, err := object.NewBlob(ctx, format, object.NewStringContent(content))
			if err != nil {
				t.Fatalf("NewBlob: %v", err)
			}
			if err := store.Persist(ctx, b); err != nil {
				t.Fatalf("Persist blob: %v", err)
			}
			directBlobs[relPath] = b
		} else {
			dir := relPath[:slash]
			rest := relPath[slash+1:]
			if subdirs[dir] == nil {
				subdirs[dir] = make(map[string]string)
			}
			subdirs[dir][rest] = content
		}
	}

	var entries []object.Entry
	for name, b := range directBlobs {
		e, err := object.NewEntry(name, object.ModeRegular, b)
		if err != nil {
			t.Fatalf("NewEntry(%s): %v", name, err)
		}
		entries = append(entries, e)
	}
	for dirName, subMap := range subdirs {
		subTree := buildNestedTree(t, ctx, store, format, subMap)
		e, err := object.NewEntry(dirName, object.ModeDir, subTree)
		if err != nil {
			t.Fatalf("NewEntry(%s): %v", dirName, err)
		}
		entries = append(entries, e)
	}

	tr, err := object.NewTree(ctx, format, entries)
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	if err := store.Persist(ctx, tr); err != nil {
		t.Fatalf("Persist tree: %v", err)
	}
	return object.BindReader(tr, store).(object.Tree)
}

func writePackIndexFixture(
	t testing.TB,
	tree filetree.Tree,
	format object.Format,
	idxName string,
	orderedIDs []object.ID,
) {
	t.Helper()
	entries := make([]pack.IndexEntry, len(orderedIDs))
	for i, id := range orderedIDs {
		entries[i] = pack.IndexEntry{
			ID:     id,
			Offset: uint64(12 + i*64),
			CRC32:  uint32(i + 1),
		}
	}
	rawChecksum := make([]byte, format.RawSize())
	rawChecksum[0] = 0x42
	rawChecksum[len(rawChecksum)-1] = byte(len(orderedIDs) + 1)
	packChecksum, err := object.IDFromRawBytes(format, rawChecksum)
	if err != nil {
		t.Fatalf("IDFromRawBytes: %v", err)
	}
	encoded, err := pack.EncodeIndexV2(format, entries, packChecksum)
	if err != nil {
		t.Fatalf("EncodeIndexV2: %v", err)
	}
	if err := tree.PublishFile(context.Background(), "pack/"+idxName, encoded, filetree.WriteOptions{
		ReadOnly:      true,
		CreateParents: true,
	}); err != nil {
		t.Fatalf("PublishFile(%s): %v", idxName, err)
	}
}

// readerOnlyAdapter strips Scanner, Checker, and PrefixResolver from an object.Reader.
type readerOnlyAdapter struct {
	format object.Format
	inner  object.Reader
}

func (a readerOnlyAdapter) Format() object.Format { return a.format }
func (a readerOnlyAdapter) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return a.inner.Object(ctx, id)
}

// fixedClock implements object.Clock with a controllable wall-clock instant.
type fixedClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFixedClock(initial time.Time) *fixedClock {
	return &fixedClock{now: initial}
}

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixedClock) Step() time.Duration { return time.Nanosecond }

func (c *fixedClock) Set(next time.Time) {
	c.mu.Lock()
	c.now = next
	c.mu.Unlock()
}

// faultTree wraps a filetree.Tree to count mutations and inject targeted storage or
// outcome-unknown errors during tests.
type faultTree struct {
	base filetree.Tree

	mu           sync.Mutex
	mutations    int
	forbidMutate bool
	removeHook   func(path string) error
	publishHook  func(path string) error
	setModHook   func(path string) error
	readHook     func(path string) error
}

func newFaultTree(base filetree.Tree) *faultTree {
	return &faultTree{base: base}
}

func (ft *faultTree) recordMutation() error {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.mutations++
	if ft.forbidMutate {
		return &filetree.StorageFailureError{Op: "forbidden-mutation", Err: io.ErrClosedPipe}
	}
	return nil
}

func (ft *faultTree) mutationCount() int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return ft.mutations
}

func (ft *faultTree) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	return ft.base.Open(ctx, path)
}

func (ft *faultTree) Lstat(ctx context.Context, path string) (filetree.EntryInfo, error) {
	return ft.base.Lstat(ctx, path)
}

func (ft *faultTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	ft.mu.Lock()
	rh := ft.readHook
	ft.mu.Unlock()
	if rh != nil {
		if err := rh(path); err != nil {
			return nil, err
		}
	}
	return ft.base.ReadFile(ctx, path)
}

func (ft *faultTree) Readlink(ctx context.Context, path string) (string, error) {
	return ft.base.Readlink(ctx, path)
}

func (ft *faultTree) ReadDir(ctx context.Context, path string) ([]filetree.EntryInfo, error) {
	return ft.base.ReadDir(ctx, path)
}

func (ft *faultTree) Close() error {
	return ft.base.Close()
}

func (ft *faultTree) SetModTime(ctx context.Context, path string, modTime time.Time) (time.Time, error) {
	if err := ft.recordMutation(); err != nil {
		return time.Time{}, err
	}
	ft.mu.Lock()
	sh := ft.setModHook
	ft.mu.Unlock()
	if sh != nil {
		if err := sh(path); err != nil {
			return time.Time{}, err
		}
	}
	return ft.base.SetModTime(ctx, path, modTime)
}

func (ft *faultTree) AddFile(ctx context.Context, path string, data []byte, opts filetree.WriteOptions) error {
	if err := ft.recordMutation(); err != nil {
		return err
	}
	return ft.base.AddFile(ctx, path, data, opts)
}

func (ft *faultTree) WriteStream(ctx context.Context, path string, r io.Reader, opts filetree.WriteOptions) error {
	if err := ft.recordMutation(); err != nil {
		return err
	}
	return ft.base.WriteStream(ctx, path, r, opts)
}

func (ft *faultTree) PublishFile(ctx context.Context, path string, data []byte, opts filetree.WriteOptions) error {
	if err := ft.recordMutation(); err != nil {
		return err
	}
	ft.mu.Lock()
	ph := ft.publishHook
	ft.mu.Unlock()
	if ph != nil {
		if err := ph(path); err != nil {
			return err
		}
	}
	return ft.base.PublishFile(ctx, path, data, opts)
}

func (ft *faultTree) PublishStream(ctx context.Context, path string, r io.Reader, opts filetree.WriteOptions) error {
	if err := ft.recordMutation(); err != nil {
		return err
	}
	return ft.base.PublishStream(ctx, path, r, opts)
}

type faultFileLock struct {
	ft         *faultTree
	inner      filetree.FileLock
	targetPath string
}

func (l *faultFileLock) LockPath() string            { return l.inner.LockPath() }
func (l *faultFileLock) Write(p []byte) (int, error) { return l.inner.Write(p) }
func (l *faultFileLock) Sync() error                 { return l.inner.Sync() }

func (l *faultFileLock) Commit() error {
	l.ft.mu.Lock()
	ph := l.ft.publishHook
	l.ft.mu.Unlock()
	if ph != nil {
		if err := ph(l.targetPath); err != nil {
			_ = l.inner.Rollback()
			return err
		}
	}
	return l.inner.Commit()
}

func (l *faultFileLock) Rollback() error {
	l.ft.mu.Lock()
	rh := l.ft.removeHook
	l.ft.mu.Unlock()
	if rh != nil {
		if err := rh(l.inner.LockPath()); err != nil {
			return err
		}
	}
	return l.inner.Rollback()
}

func (ft *faultTree) LockFile(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
	if err := ft.recordMutation(); err != nil {
		return nil, err
	}
	lk, err := ft.base.LockFile(ctx, path, opts)
	if err != nil {
		return nil, err
	}
	return &faultFileLock{ft: ft, inner: lk, targetPath: path}, nil
}

func (ft *faultTree) PutSymlink(ctx context.Context, path, target string, replace bool) error {
	if err := ft.recordMutation(); err != nil {
		return err
	}
	return ft.base.PutSymlink(ctx, path, target, replace)
}

func (ft *faultTree) MkdirAll(ctx context.Context, path string) error {
	if err := ft.recordMutation(); err != nil {
		return err
	}
	return ft.base.MkdirAll(ctx, path)
}

func (ft *faultTree) Remove(ctx context.Context, path string) error {
	if err := ft.recordMutation(); err != nil {
		return err
	}
	ft.mu.Lock()
	rh := ft.removeHook
	ft.mu.Unlock()
	if rh != nil {
		if err := rh(path); err != nil {
			return err
		}
	}
	return ft.base.Remove(ctx, path)
}

func copyObjectClosureWithoutID(
	t testing.TB,
	ctx context.Context,
	src *objmem.Store,
	dst *objmem.Store,
	_ object.ID,
	excludeID object.ID,
) {
	t.Helper()
	var all []object.Object
	if err := src.Each(ctx, func(id object.ID) error {
		obj, oErr := src.Object(ctx, id)
		if oErr != nil {
			return oErr
		}
		all = append(all, obj)
		return nil
	}); err != nil {
		t.Fatalf("src.Each: %v", err)
	}
	if err := dst.Persist(ctx, all...); err != nil {
		t.Fatalf("dst.Persist: %v", err)
	}
	if err := dst.Delete(ctx, excludeID); err != nil {
		t.Fatalf("dst.Delete(%s): %v", excludeID, err)
	}
}
