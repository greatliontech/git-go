package object

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"slices"
	"sync"
	"time"
)

var (
	_ fs.FS         = (*TreeFS)(nil)
	_ fs.ReadDirFS  = (*TreeFS)(nil)
	_ fs.ReadFileFS = (*TreeFS)(nil)
	_ fs.StatFS     = (*TreeFS)(nil)
)

// TreeFS adapts a [Tree] into a read-only [io/fs.FS] supporting [fs.ReadDirFS],
// [fs.ReadFileFS], and [fs.StatFS]. Submodule gitlink entries ([ModeGitlink])
// are omitted from directory listings and treated as non-existent paths.
type TreeFS struct {
	ctx  context.Context
	root Tree
}

// NewTreeFS constructs a read-only [TreeFS] rooted at root using ctx for lazy
// object resolution and blob streaming.
func NewTreeFS(ctx context.Context, root Tree) *TreeFS {
	if ctx == nil {
		panic("object: nil context.Context in NewTreeFS is misuse")
	}
	if root == nil {
		panic("object: nil Tree in NewTreeFS is misuse")
	}
	return &TreeFS{ctx: ctx, root: root}
}

// Open opens the named file or directory within the tree.
func (f *TreeFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if err := f.checkRoot("open", name); err != nil {
		return nil, err
	}
	if name == "." {
		entries, err := f.readTreeDir("open", ".", f.root)
		if err != nil {
			return nil, err
		}
		return &treeDirFile{path: ".", name: ".", entries: entries}, nil
	}
	parent, entry, err := f.lookup("open", name)
	if err != nil {
		return nil, err
	}
	if entry.Mode() == ModeDir {
		subTree, err := resolveEntrySubtree(parent, entry)
		if err != nil {
			return nil, &fs.PathError{Op: "open", Path: name, Err: err}
		}
		entries, err := f.readTreeDir("open", name, subTree)
		if err != nil {
			return nil, err
		}
		return &treeDirFile{path: name, name: entry.Name(), entries: entries}, nil
	}
	blob, fsMode, err := f.resolveBlobAndMode("open", name, parent, entry)
	if err != nil {
		return nil, err
	}
	return &treeBlobFile{
		ctx:  f.ctx,
		path: name,
		name: entry.Name(),
		mode: fsMode,
		blob: blob,
	}, nil
}

// Stat returns a [fs.FileInfo] describing the named file or directory.
func (f *TreeFS) Stat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrInvalid}
	}
	if err := f.checkRoot("stat", name); err != nil {
		return nil, err
	}
	if name == "." {
		if _, err := f.root.Entries(f.ctx); err != nil {
			return nil, &fs.PathError{Op: "stat", Path: ".", Err: err}
		}
		return treeFileInfo{name: ".", mode: fs.ModeDir | 0o555}, nil
	}
	parent, entry, err := f.lookup("stat", name)
	if err != nil {
		return nil, err
	}
	if entry.Mode() == ModeDir {
		if _, err := resolveEntrySubtree(parent, entry); err != nil {
			return nil, &fs.PathError{Op: "stat", Path: name, Err: err}
		}
		return treeFileInfo{name: entry.Name(), mode: fs.ModeDir | 0o555}, nil
	}
	blob, fsMode, err := f.resolveBlobAndMode("stat", name, parent, entry)
	if err != nil {
		return nil, err
	}
	sz, err := blobInt64Size(f.ctx, blob)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: err}
	}
	return treeFileInfo{name: entry.Name(), size: sz, mode: fsMode}, nil
}

// ReadDir reads the named directory and returns its non-gitlink entries sorted by filename.
func (f *TreeFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	if err := f.checkRoot("readdir", name); err != nil {
		return nil, err
	}
	if name == "." {
		return f.readTreeDir("readdir", ".", f.root)
	}
	parent, entry, err := f.lookup("readdir", name)
	if err != nil {
		return nil, err
	}
	if entry.Mode() != ModeDir {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	subTree, err := resolveEntrySubtree(parent, entry)
	if err != nil {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: err}
	}
	return f.readTreeDir("readdir", name, subTree)
}

// ReadFile reads and returns the full contents of the named non-directory entry.
func (f *TreeFS) ReadFile(name string) ([]byte, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	if err := f.checkRoot("read", name); err != nil {
		return nil, err
	}
	if name == "." {
		return nil, &fs.PathError{Op: "read", Path: ".", Err: fs.ErrInvalid}
	}
	parent, entry, err := f.lookup("read", name)
	if err != nil {
		return nil, err
	}
	if entry.Mode() == ModeDir {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	blob, _, err := f.resolveBlobAndMode("read", name, parent, entry)
	if err != nil {
		return nil, err
	}
	data, err := ReadAll(f.ctx, blob)
	if err != nil {
		return nil, &fs.PathError{Op: "read", Path: name, Err: err}
	}
	return data, nil
}

func (f *TreeFS) checkRoot(op, path string) error {
	if _, err := asTree(f.root); err != nil {
		return &fs.PathError{Op: op, Path: path, Err: err}
	}
	if err := checkContext(f.ctx); err != nil {
		return &fs.PathError{Op: op, Path: path, Err: err}
	}
	return nil
}

func (f *TreeFS) lookup(op, name string) (Tree, Entry, error) {
	parent, entry, err := lookupPathWithParent(f.ctx, f.root, name)
	if err != nil {
		if errors.Is(err, ErrMissingField) {
			return nil, nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
		}
		if errors.Is(err, ErrOutsideRoot) {
			return nil, nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
		}
		return nil, nil, &fs.PathError{Op: op, Path: name, Err: err}
	}
	if entry.Mode() == ModeGitlink {
		return nil, nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}
	return parent, entry, nil
}

func (f *TreeFS) resolveBlobAndMode(op, name string, parent Tree, entry Entry) (Blob, fs.FileMode, error) {
	fsMode, ok := treeModeToFSMode(entry.Mode())
	if !ok {
		return nil, 0, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}
	blob, err := resolveEntryBlob(parent, entry)
	if err != nil {
		return nil, 0, &fs.PathError{Op: op, Path: name, Err: err}
	}
	return blob, fsMode, nil
}

func (f *TreeFS) readTreeDir(op, dirPath string, tr Tree) ([]fs.DirEntry, error) {
	rawEntries, err := tr.Entries(f.ctx)
	if err != nil {
		return nil, &fs.PathError{Op: op, Path: dirPath, Err: err}
	}
	out := make([]fs.DirEntry, 0, len(rawEntries))
	for _, e := range rawEntries {
		if e.Mode() == ModeGitlink {
			continue
		}
		fsMode, ok := treeModeToFSMode(e.Mode())
		if !ok {
			continue
		}
		de := &treeDirEntry{
			ctx:    f.ctx,
			parent: tr,
			path:   joinFSPath(dirPath, e.Name()),
			entry:  e,
			mode:   fsMode,
		}
		out = append(out, de)
	}
	slices.SortFunc(out, func(a, b fs.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})
	return out, nil
}

func joinFSPath(dir, elem string) string {
	if dir == "." {
		return elem
	}
	return dir + "/" + elem
}

func treeModeToFSMode(m Mode) (fs.FileMode, bool) {
	switch m {
	case ModeRegular:
		return 0o444, true
	case ModeExecutable:
		return 0o555, true
	case ModeSymlink:
		return fs.ModeSymlink | 0o777, true
	case ModeDir:
		return fs.ModeDir | 0o555, true
	default:
		return 0, false
	}
}

func resolveEntryBlob(parent Tree, entry Entry) (Blob, error) {
	obj, ok := entry.Object()
	if !ok || obj == nil {
		return nil, &CapabilityUnavailableError{Capability: "object.Blob"}
	}
	if obj.Kind() != KindBlob {
		return nil, &UnexpectedObjectTypeError{ID: obj.ID(), Expected: KindBlob, Actual: obj.Kind()}
	}
	if b, ok := obj.(Blob); ok {
		return b, nil
	}
	r := BoundReader(parent)
	lazyObj, err := NewLazyObject(obj.ID(), KindBlob, obj, r)
	if err != nil {
		return nil, err
	}
	return lazyObj.(Blob), nil
}

func blobInt64Size(ctx context.Context, blob Blob) (int64, error) {
	sz, err := blob.Size(ctx)
	if err != nil {
		return 0, err
	}
	if sz > uint64(math.MaxInt64) {
		return 0, &LengthOutOfRangeError{ID: blob.ID(), Kind: KindBlob, Length: math.MaxInt64}
	}
	return int64(sz), nil
}

type treeFileInfo struct {
	name string
	size int64
	mode fs.FileMode
}

func (fi treeFileInfo) Name() string       { return fi.name }
func (fi treeFileInfo) Size() int64        { return fi.size }
func (fi treeFileInfo) Mode() fs.FileMode  { return fi.mode }
func (fi treeFileInfo) ModTime() time.Time { return time.Time{} }
func (fi treeFileInfo) IsDir() bool        { return fi.mode.IsDir() }
func (fi treeFileInfo) Sys() any           { return nil }

type treeDirEntry struct {
	ctx    context.Context
	parent Tree
	path   string
	entry  Entry
	mode   fs.FileMode
}

func (de *treeDirEntry) Name() string      { return de.entry.Name() }
func (de *treeDirEntry) IsDir() bool       { return de.mode.IsDir() }
func (de *treeDirEntry) Type() fs.FileMode { return de.mode.Type() }
func (de *treeDirEntry) Info() (fs.FileInfo, error) {
	if de.mode.IsDir() {
		if _, err := resolveEntrySubtree(de.parent, de.entry); err != nil {
			return nil, &fs.PathError{Op: "stat", Path: de.path, Err: err}
		}
		return treeFileInfo{name: de.entry.Name(), mode: de.mode}, nil
	}
	blob, err := resolveEntryBlob(de.parent, de.entry)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: de.path, Err: err}
	}
	sz, err := blobInt64Size(de.ctx, blob)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: de.path, Err: err}
	}
	return treeFileInfo{name: de.entry.Name(), size: sz, mode: de.mode}, nil
}

type treeDirFile struct {
	mu      sync.Mutex
	path    string
	name    string
	entries []fs.DirEntry
	offset  int
	closed  bool
}

func (d *treeDirFile) Stat() (fs.FileInfo, error) {
	d.mu.Lock()
	closed := d.closed
	d.mu.Unlock()
	if closed {
		return nil, &fs.PathError{Op: "stat", Path: d.path, Err: fs.ErrClosed}
	}
	return treeFileInfo{name: d.name, mode: fs.ModeDir | 0o555}, nil
}

func (d *treeDirFile) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.path, Err: fs.ErrInvalid}
}

func (d *treeDirFile) ReadDir(n int) ([]fs.DirEntry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, &fs.PathError{Op: "readdir", Path: d.path, Err: fs.ErrClosed}
	}
	if n <= 0 {
		out := slices.Clone(d.entries[d.offset:])
		d.offset = len(d.entries)
		return out, nil
	}
	if d.offset >= len(d.entries) {
		return nil, io.EOF
	}
	end := min(d.offset+n, len(d.entries))
	out := slices.Clone(d.entries[d.offset:end])
	d.offset = end
	return out, nil
}

func (d *treeDirFile) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	return nil
}

type treeBlobFile struct {
	mu     sync.Mutex
	ctx    context.Context
	path   string
	name   string
	mode   fs.FileMode
	blob   Blob
	rc     io.ReadCloser
	closed bool
}

func (bf *treeBlobFile) Stat() (fs.FileInfo, error) {
	bf.mu.Lock()
	closed := bf.closed
	bf.mu.Unlock()
	if closed {
		return nil, &fs.PathError{Op: "stat", Path: bf.path, Err: fs.ErrClosed}
	}
	sz, err := blobInt64Size(bf.ctx, bf.blob)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: bf.path, Err: err}
	}
	return treeFileInfo{name: bf.name, size: sz, mode: bf.mode}, nil
}

func (bf *treeBlobFile) Read(p []byte) (int, error) {
	bf.mu.Lock()
	defer bf.mu.Unlock()
	if bf.closed {
		return 0, &fs.PathError{Op: "read", Path: bf.path, Err: fs.ErrClosed}
	}
	if bf.rc == nil {
		rc, err := bf.blob.Open(bf.ctx)
		if err != nil {
			return 0, &fs.PathError{Op: "read", Path: bf.path, Err: err}
		}
		bf.rc = rc
	}
	n, err := bf.rc.Read(p)
	if err != nil && err != io.EOF {
		return n, &fs.PathError{Op: "read", Path: bf.path, Err: err}
	}
	return n, err
}

func (bf *treeBlobFile) Close() error {
	bf.mu.Lock()
	defer bf.mu.Unlock()
	if bf.closed {
		return nil
	}
	bf.closed = true
	if bf.rc != nil {
		if err := bf.rc.Close(); err != nil {
			return &fs.PathError{Op: "close", Path: bf.path, Err: err}
		}
	}
	return nil
}
