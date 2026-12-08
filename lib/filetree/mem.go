package filetree

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var nextMemTreeID atomic.Uint64

// MemOptions configures an in-memory confined [MemTree].
// When Now is nil, NewMem uses a deterministic epoch clock (1970-01-01T00:00:00Z).
type MemOptions struct {
	Now                    func() time.Time
	ExcludeTopLevelEntry   string
	CaseInsensitiveExclude bool
}

// DefaultMemOptions returns zero-value [MemOptions].
func DefaultMemOptions() MemOptions { return MemOptions{} }

type memNode struct {
	data                            []byte
	target                          string
	modTime                         time.Time
	ino                             uint64
	children                        map[string]*memNode
	kind                            EntryKind
	executable, readOnly, ownerOnly bool
}

// MemTree implements an in-memory confined [Tree] and [Renamer] suitable for
// hermetic tests and virtual workspaces.
type MemTree struct {
	treeID, nextIno        uint64
	now                    func() time.Time
	excludeTop             string
	caseInsensitiveExclude bool
	mu                     sync.Mutex
	root                   *memNode
}

var (
	_ Opener  = (*MemTree)(nil)
	_ Reader  = (*MemTree)(nil)
	_ Tree    = (*MemTree)(nil)
	_ Renamer = (*MemTree)(nil)
)

func defaultMemClock() time.Time { return time.Unix(0, 0).UTC() }

// NewMem constructs an empty confined in-memory [MemTree] configured by opts.
func NewMem(opts MemOptions) *MemTree {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = defaultMemClock
	}
	t := &MemTree{
		treeID:                 nextMemTreeID.Add(1),
		now:                    nowFn,
		excludeTop:             opts.ExcludeTopLevelEntry,
		caseInsensitiveExclude: opts.CaseInsensitiveExclude,
	}
	t.root = t.newNodeLocked(KindDirectory, t.now())
	return t
}

func (t *MemTree) isExcludedTopLevel(name string) bool {
	return isExcludedTopLevelName(name, t.excludeTop, t.caseInsensitiveExclude)
}

// Close is a no-op on [MemTree] and always returns nil.
func (t *MemTree) Close() error { return nil }

func (t *MemTree) newNodeLocked(kind EntryKind, mod time.Time) *memNode {
	t.nextIno++
	return &memNode{kind: kind, modTime: mod, ino: t.nextIno, children: make(map[string]*memNode)}
}

func (t *MemTree) entryInfoLocked(name, fullPath string, n *memNode) EntryInfo {
	mode, size := os.FileMode(0o600), uint64(0)
	switch n.kind {
	case KindDirectory:
		mode = os.ModeDir | 0o755
	case KindSymlink:
		mode, size = os.ModeSymlink|0o777, uint64(len(n.target))
	case KindRegular:
		mode, size = 0o644, uint64(len(n.data))
		if n.ownerOnly {
			mode = 0o600
		}
		if n.executable {
			if n.ownerOnly {
				mode = 0o700
			} else {
				mode = 0o755
			}
		}
		if n.readOnly {
			mode &^= 0o222
		}
	}
	return EntryInfo{
		Name: name, Path: fullPath, Kind: n.kind, Mode: mode,
		Executable: n.kind == KindRegular && n.executable, ReadOnly: n.kind == KindRegular && n.readOnly,
		Size: size, ModTime: n.modTime, ChangeTime: n.modTime,
		HasModTime: true, HasChangeTime: true,
		LinkCount: 1, DeviceID: t.treeID, Inode: n.ino, HasIdentity: true,
		UID: 0, GID: 0, HasOwner: true,
	}
}

func noopPopMemNode(*memNode) {}

func (t *MemTree) withReadNode(ctx context.Context, path string, allowRoot bool, want EntryKind, fn func(node *memNode, base string)) error {
	if err := validateExcludeTopLevelEntry(t.excludeTop); err != nil {
		return err
	}
	if err := admitReadPath(ctx, path, allowRoot); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var excludeFn func(string) bool
	if t.excludeTop != "" {
		excludeFn = t.isExcludedTopLevel
	}
	return walkReadParentPath(path, t.root, noopPopMemNode, excludeFn, func(cur *memNode, comp string) (*memNode, string, bool, error) {
		child := cur.children[comp]
		if child == nil {
			return nil, "", false, &NoEntryError{Path: path, Reason: "missing leading directory"}
		} else if child.kind == KindDirectory {
			return child, "", false, nil
		} else if child.kind == KindSymlink {
			return nil, child.target, true, nil
		}
		return nil, "", false, &NoEntryError{Path: path, Reason: "leading component is not a directory"}
	}, func(parent *memNode, base string) error {
		n := parent
		if base != "" {
			n = parent.children[base]
		}
		if n == nil || (want != 0 && n.kind != want) {
			return &NoEntryError{Path: path}
		}
		fn(n, base)
		return nil
	})
}

func (t *MemTree) resolveWriteParentLocked(path string, parts []string, createParents bool) (*memNode, string, error) {
	if err := validateExcludeTopLevelEntry(t.excludeTop); err != nil {
		return nil, "", err
	}
	if len(parts) > 0 && t.isExcludedTopLevel(parts[0]) {
		return nil, "", &OutsideRootError{Path: path, Reason: "top-level entry is excluded"}
	}
	cur := t.root
	for _, comp := range parts[:len(parts)-1] {
		child, exists := cur.children[comp]
		if !exists {
			if !createParents {
				return nil, "", &NoEntryError{Path: path, Reason: "missing parent directory"}
			}
			child = t.newNodeLocked(KindDirectory, t.now())
			cur.children[comp] = child
		} else if child.kind == KindSymlink {
			return nil, "", &OutsideRootError{Path: path, Reason: "leading component is a symbolic link"}
		} else if child.kind != KindDirectory {
			return nil, "", &NoEntryError{Path: path, Reason: "leading component is not a directory"}
		}
		cur = child
	}
	return cur, parts[len(parts)-1], nil
}

func (t *MemTree) withWriteParent(ctx context.Context, path string, allowRoot, createParents bool, fn func(parent *memNode, base string) error) error {
	parts, err := admitTreeOp(ctx, path, allowRoot)
	if err != nil || len(parts) == 0 {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	parent, base, err := t.resolveWriteParentLocked(path, parts, createParents)
	if err != nil {
		return err
	}
	return fn(parent, base)
}

// Lstat inspects the entry at path without following a final symbolic link.
func (t *MemTree) Lstat(ctx context.Context, path string) (info EntryInfo, err error) {
	return info, t.withReadNode(ctx, path, true, 0, func(n *memNode, base string) { info = t.entryInfoLocked(base, path, n) })
}

type memReadCloser struct {
	*bytes.Reader
}

func (*memReadCloser) Close() error        { return nil }
func (*memReadCloser) IsNonBlocking() bool { return true }

// Open opens the regular file at path for reading without following a final symbolic link.
func (t *MemTree) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	data, err := t.ReadFile(ctx, path)
	if err != nil {
		return nil, err
	}
	return &memReadCloser{Reader: bytes.NewReader(data)}, nil
}

// ReadFile reads and returns a copy of the regular file bytes at path.
func (t *MemTree) ReadFile(ctx context.Context, path string) (data []byte, err error) {
	return data, t.withReadNode(ctx, path, false, KindRegular, func(n *memNode, _ string) { data = bytes.Clone(n.data) })
}

// Readlink returns the symbolic-link target string of path without following it.
func (t *MemTree) Readlink(ctx context.Context, path string) (target string, err error) {
	return target, t.withReadNode(ctx, path, false, KindSymlink, func(n *memNode, _ string) { target = n.target })
}

// ReadDir lists the direct children of path sorted in ascending byte order of entry name.
func (t *MemTree) ReadDir(ctx context.Context, path string) (out []EntryInfo, err error) {
	return out, t.withReadNode(ctx, path, true, KindDirectory, func(dir *memNode, _ string) {
		out = make([]EntryInfo, 0, len(dir.children))
		for name, child := range dir.children {
			if dir == t.root && t.isExcludedTopLevel(name) {
				continue
			}
			out = append(out, t.entryInfoLocked(name, joinRelPath(path, name), child))
		}
		slices.SortFunc(out, func(a, b EntryInfo) int { return strings.Compare(a.Name, b.Name) })
	})
}

// SetModTime updates the modification time of the regular file at path.
func (t *MemTree) SetModTime(ctx context.Context, path string, modTime time.Time) (out time.Time, err error) {
	return out, t.withWriteParent(ctx, path, false, false, func(parent *memNode, base string) error {
		child := parent.children[base]
		if child == nil || child.kind != KindRegular {
			return &NoEntryError{Path: path}
		}
		child.modTime, out = modTime, modTime
		return nil
	})
}

func (t *MemTree) writeStream(ctx context.Context, path string, r io.Reader, opts WriteOptions, replace bool) error {
	parts, err := admitStreamOp(ctx, path, r)
	if err != nil {
		return err
	}

	t.mu.Lock()
	parent, base, pErr := t.resolveWriteParentLocked(path, parts, opts.CreateParents)
	if pErr != nil {
		t.mu.Unlock()
		return pErr
	}
	if existing, ok := parent.children[base]; ok && (!replace || existing.kind == KindDirectory) {
		t.mu.Unlock()
		return &EntryExistsError{Path: path}
	}
	t.mu.Unlock()

	data, rErr := io.ReadAll(r)
	if rErr != nil {
		return &StorageFailureError{Path: path, Op: "read-stream", Err: rErr}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	parent, base, pErr = t.resolveWriteParentLocked(path, parts, opts.CreateParents)
	if pErr != nil {
		return pErr
	}
	if existing, ok := parent.children[base]; ok && (!replace || existing.kind == KindDirectory) {
		return &EntryExistsError{Path: path}
	}
	mod := opts.ModTime
	if mod.IsZero() {
		mod = t.now()
	}
	n := t.newNodeLocked(KindRegular, mod)
	n.data, n.executable, n.readOnly, n.ownerOnly = data, opts.Executable, opts.ReadOnly, opts.OwnerOnly
	parent.children[base] = n
	return nil
}

// AddFile creates path exclusively and writes data atomically.
func (t *MemTree) AddFile(ctx context.Context, path string, data []byte, opts WriteOptions) error {
	return t.writeStream(ctx, path, bytes.NewReader(data), opts, false)
}

// WriteStream creates path exclusively and streams r atomically.
func (t *MemTree) WriteStream(ctx context.Context, path string, r io.Reader, opts WriteOptions) error {
	return t.writeStream(ctx, path, r, opts, false)
}

// PublishFile writes data and atomically replaces or creates path.
func (t *MemTree) PublishFile(ctx context.Context, path string, data []byte, opts WriteOptions) error {
	return t.writeStream(ctx, path, bytes.NewReader(data), opts, true)
}

// PublishStream streams r and atomically replaces or creates path.
func (t *MemTree) PublishStream(ctx context.Context, path string, r io.Reader, opts WriteOptions) error {
	return t.writeStream(ctx, path, r, opts, true)
}

type memFileLock struct {
	tree         *MemTree
	parent       *memNode
	base         string
	lockBase     string
	compBase     string
	targetPath   string
	lockPath     string
	lockNode     *memNode
	compNode     *memNode
	opts         WriteOptions
	sentinelOnly bool

	mu         sync.Mutex
	buf        bytes.Buffer
	committed  bool
	rolledBack bool
}

func (l *memFileLock) cleanupCompanionLocked() {
	if l.compNode != nil && l.parent.children[l.compBase] == l.compNode {
		delete(l.parent.children, l.compBase)
	}
	l.compNode = nil
}

func (l *memFileLock) LockPath() string { return l.lockPath }

func (l *memFileLock) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed || l.rolledBack {
		return 0, &StorageFailureError{Path: l.lockPath, Op: "write-lock", Err: os.ErrClosed}
	}
	n, _ := l.buf.Write(p)
	l.tree.mu.Lock()
	if l.parent.children[l.lockBase] == l.lockNode {
		l.lockNode.data = bytes.Clone(l.buf.Bytes())
	}
	l.tree.mu.Unlock()
	return n, nil
}

func (l *memFileLock) Sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed || l.rolledBack {
		return &StorageFailureError{Path: l.lockPath, Op: "sync-lock", Err: os.ErrClosed}
	}
	return nil
}

func (l *memFileLock) Commit() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed || l.rolledBack {
		return &StorageFailureError{Path: l.targetPath, Op: "commit-lock", Err: os.ErrClosed}
	}
	l.tree.mu.Lock()
	defer l.tree.mu.Unlock()
	if l.sentinelOnly {
		l.cleanupCompanionLocked()
		if l.parent.children[l.lockBase] == l.lockNode {
			delete(l.parent.children, l.lockBase)
		}
		l.rolledBack = true
		return &StorageFailureError{Path: l.targetPath, Op: "commit-lock", Err: os.ErrInvalid}
	}
	if l.parent.children[l.lockBase] != l.lockNode {
		l.cleanupCompanionLocked()
		l.rolledBack = true
		return &StorageFailureError{Path: l.lockPath, Op: "verify-lock-fence", Err: errLockFenceBroken}
	}
	l.cleanupCompanionLocked()
	if exist, ok := l.parent.children[l.base]; ok && exist.kind == KindDirectory {
		delete(l.parent.children, l.lockBase)
		l.rolledBack = true
		return &EntryExistsError{Path: l.targetPath}
	}
	mod := l.opts.ModTime
	if mod.IsZero() {
		mod = l.tree.now()
	}
	pub := l.tree.newNodeLocked(KindRegular, mod)
	pub.data = bytes.Clone(l.buf.Bytes())
	pub.executable = l.opts.Executable
	pub.readOnly = l.opts.ReadOnly
	pub.ownerOnly = l.opts.OwnerOnly
	l.parent.children[l.base] = pub
	delete(l.parent.children, l.lockBase)
	l.committed = true
	return nil
}

func (l *memFileLock) Rollback() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed || l.rolledBack {
		return nil
	}
	l.tree.mu.Lock()
	l.cleanupCompanionLocked()
	if l.parent.children[l.lockBase] == l.lockNode {
		delete(l.parent.children, l.lockBase)
	}
	l.tree.mu.Unlock()
	l.rolledBack = true
	return nil
}

// LockFile acquires an exclusive `<path>.lock` lease confined to t.
func (t *MemTree) LockFile(ctx context.Context, path string, opts LockOptions) (FileLock, error) {
	if ctx == nil {
		panic("filetree: nil context.Context is misuse")
	}
	parts, err := ValidatePath(path, false)
	if err != nil {
		return nil, err
	}
	if opts.WaitBound < 0 {
		return nil, &StorageFailureError{Path: path, Op: "lock", Err: os.ErrInvalid}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lockPath := path + ".lock"
	start := time.Now()
	backoff := time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		t.mu.Lock()
		parent, base, pErr := t.resolveWriteParentLocked(path, parts, opts.CreateParents)
		if pErr != nil {
			t.mu.Unlock()
			return nil, pErr
		}
		if !opts.SentinelOnly {
			if existing, ok := parent.children[base]; ok && existing.kind == KindDirectory {
				t.mu.Unlock()
				return nil, &EntryExistsError{Path: path}
			}
		}
		lockBase := base + ".lock"
		if existLock, ok := parent.children[lockBase]; !ok {
			lockNode := t.newNodeLocked(KindRegular, t.now())
			lockNode.ownerOnly = true
			parent.children[lockBase] = lockNode
			var (
				compBase string
				compNode *memNode
			)
			if opts.CompanionPID > 0 {
				compBase = base + "~pid.lock"
				if _, hasComp := parent.children[compBase]; !hasComp {
					compNode = t.newNodeLocked(KindRegular, t.now())
					compNode.ownerOnly = opts.OwnerOnly
					compNode.data = fmt.Appendf(nil, "pid %d\n", opts.CompanionPID)
					parent.children[compBase] = compNode
				}
			}
			t.mu.Unlock()
			return &memFileLock{
				tree:         t,
				parent:       parent,
				base:         base,
				lockBase:     lockBase,
				compBase:     compBase,
				targetPath:   path,
				lockPath:     lockPath,
				lockNode:     lockNode,
				compNode:     compNode,
				opts:         opts.WriteOptions,
				sentinelOnly: opts.SentinelOnly,
			}, nil
		} else if existLock.kind == KindSymlink {
			t.mu.Unlock()
			return nil, &OutsideRootError{Path: lockPath, Reason: "lock path is a symbolic link"}
		} else if existLock.kind == KindDirectory {
			t.mu.Unlock()
			return nil, &EntryExistsError{Path: lockPath}
		}
		t.mu.Unlock()

		ok, wErr := waitLockStep(ctx, start, opts.WaitBound, &backoff)
		if wErr != nil {
			return nil, wErr
		}
		if !ok {
			return nil, &LockHeldError{Path: lockPath}
		}
	}
}

// PutSymlink creates or atomically replaces a symbolic link at path pointing to target.
func (t *MemTree) PutSymlink(ctx context.Context, path, target string, replace bool) error {
	parts, err := admitSymlinkOp(ctx, path, target)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	parent, base, pErr := t.resolveWriteParentLocked(path, parts, false)
	if pErr != nil {
		return pErr
	}
	if existing, ok := parent.children[base]; ok && (!replace || existing.kind == KindDirectory) {
		return &EntryExistsError{Path: path}
	}
	n := t.newNodeLocked(KindSymlink, t.now())
	n.target = target
	parent.children[base] = n
	return nil
}

// MkdirAll creates path and any missing ancestor directories inside t.
func (t *MemTree) MkdirAll(ctx context.Context, path string) error {
	return t.withWriteParent(ctx, path, true, true, func(parent *memNode, base string) error {
		if child, ok := parent.children[base]; !ok {
			parent.children[base] = t.newNodeLocked(KindDirectory, t.now())
		} else if child.kind != KindDirectory {
			return &EntryExistsError{Path: path}
		}
		return nil
	})
}

// Remove unlinks a regular file, symbolic link, or empty directory at path without following links.
func (t *MemTree) Remove(ctx context.Context, path string) error {
	return t.withWriteParent(ctx, path, false, false, func(parent *memNode, base string) error {
		child, ok := parent.children[base]
		if !ok {
			return &NoEntryError{Path: path}
		} else if child.kind == KindDirectory && len(child.children) > 0 {
			return &EntryExistsError{Path: path}
		}
		delete(parent.children, base)
		return nil
	})
}

// Rename atomically moves a regular file, symbolic link, or directory from
// srcPath to dstPath within t without traversing leading symbolic links.
func (t *MemTree) Rename(ctx context.Context, srcPath, dstPath string, replace bool) error {
	srcParts, err := admitTreeOp(ctx, srcPath, false)
	if err != nil {
		return err
	}
	dstParts, err := admitTreeOp(ctx, dstPath, false)
	if err != nil {
		return err
	}
	if strings.HasPrefix(dstPath, srcPath+"/") {
		return &EntryExistsError{Path: dstPath}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	srcParent, srcBase, sErr := t.resolveWriteParentLocked(srcPath, srcParts, false)
	if sErr != nil {
		return sErr
	}
	srcChild, ok := srcParent.children[srcBase]
	if !ok {
		return &NoEntryError{Path: srcPath}
	}
	dstParent, dstBase, dErr := t.resolveWriteParentLocked(dstPath, dstParts, false)
	if dErr != nil {
		return dErr
	}
	if srcPath == dstPath {
		if !replace {
			return &EntryExistsError{Path: dstPath}
		}
		return nil
	}
	if dstChild, exists := dstParent.children[dstBase]; exists {
		if !replace || srcChild.kind == KindDirectory || dstChild.kind == KindDirectory {
			return &EntryExistsError{Path: dstPath}
		}
	}
	dstParent.children[dstBase] = srcChild
	delete(srcParent.children, srcBase)
	return nil
}
