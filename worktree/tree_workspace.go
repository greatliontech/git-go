package worktree

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
)

const maxSymlinkHops = 40

type fileMeta struct {
	readOnly bool
	modTime  time.Time
	ino      uint32
}

type overlayEntry struct {
	name   string
	mode   object.Mode
	id     object.ID
	rawObj object.Object
	subDir *overlayDir
}

type overlayDir struct {
	baseTree     object.Tree
	materialized bool
	entries      map[string]overlayEntry
	dirty        bool
	cachedTree   object.Tree
	hasCached    bool
}

func cloneOverlayDir(d *overlayDir) *overlayDir {
	if d == nil {
		return nil
	}
	cp := &overlayDir{
		baseTree:     d.baseTree,
		materialized: d.materialized,
		dirty:        d.dirty,
		cachedTree:   d.cachedTree,
		hasCached:    d.hasCached,
	}
	if d.materialized {
		cp.entries = make(map[string]overlayEntry, len(d.entries))
		for k, v := range d.entries {
			if v.subDir != nil {
				v.subDir = cloneOverlayDir(v.subDir)
			}
			cp.entries[k] = v
		}
	}
	return cp
}

type dirCursor struct {
	dirPath string
	dir     *overlayDir
	subTree object.Tree
}

type resolvedChild struct {
	canonPath string
	kind      EntryKind
	mode      object.Mode
	id        object.ID
	rawObj    object.Object
	subDir    *overlayDir
	subTree   object.Tree
}

// TreeWorkspace implements [Workspace] as a concurrency-safe, filesystem-free
// lazy copy-on-write directory overlay over an [object.Tree], materializing and
// hashing modified tree nodes on demand when [TreeWorkspace.Tree] is called.
type TreeWorkspace struct {
	mu      sync.RWMutex
	format  object.Format
	objs    object.Reader
	root    *overlayDir
	meta    map[string]fileMeta
	nextIno uint32
}

func (w *TreeWorkspace) allocInoLocked() uint32 {
	w.nextIno++
	if w.nextIno == 0 {
		w.nextIno = 1
	}
	return w.nextIno
}

var (
	_ Workspace        = (*TreeWorkspace)(nil)
	_ WorkspaceRenamer = (*TreeWorkspace)(nil)
	_ object.Formatter = (*TreeWorkspace)(nil)
)

// Format returns the object hash format of w.
func (w *TreeWorkspace) Format() object.Format { return w.format }

// NewTreeWorkspace constructs a [TreeWorkspace] over base (which may be nil for
// an empty tree) using objs to resolve lazy subtrees and blobs when needed.
func NewTreeWorkspace(format object.Format, base object.Tree, objs object.Reader) (*TreeWorkspace, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if base != nil {
		if base.Kind() != object.KindTree {
			return nil, &object.UnexpectedObjectTypeError{
				ID:       base.ID(),
				Expected: object.KindTree,
				Actual:   base.Kind(),
			}
		}
		if base.Format() != format {
			return nil, &object.FormatMismatchError{
				Expected: format,
				Actual:   base.Format(),
				ID:       base.ID(),
			}
		}
	}
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() && f.Format() != format {
			return nil, &object.FormatMismatchError{
				Expected: format,
				Actual:   f.Format(),
			}
		}
	}
	boundBase := bindTree(base, objs)
	return &TreeWorkspace{
		format: format,
		objs:   objs,
		root: &overlayDir{
			baseTree:   boundBase,
			cachedTree: boundBase,
			hasCached:  true,
		},
		meta: make(map[string]fileMeta),
	}, nil
}

func bindTree(t object.Tree, r object.Reader) object.Tree {
	if t == nil || r == nil {
		return t
	}
	return object.BindReader(t, r).(object.Tree)
}

func admitWorkspaceOp(ctx context.Context, op, path string, allowRoot bool) ([]string, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in TreeWorkspace is misuse")
	}
	parts, err := splitValidatedPath(path, allowRoot)
	if err != nil {
		return nil, &WorkspaceError{Kind: ErrOutsideRoot, Op: op, Path: path}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return parts, nil
}

func admitReadWorkspaceOp(ctx context.Context, op, path string, allowRoot bool) error {
	if ctx == nil {
		panic("worktree: nil context.Context in TreeWorkspace is misuse")
	}
	if err := ValidatePath(path, allowRoot); err != nil {
		return &WorkspaceError{Kind: ErrOutsideRoot, Op: op, Path: path}
	}
	return ctx.Err()
}

func wrapTreeErr(ctx context.Context, op, path string, err error) error {
	if err == nil {
		return nil
	}
	if cErr := ctx.Err(); cErr != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return cErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &WorkspaceError{Kind: ErrStorageFailure, Op: op, Path: path, Cause: err}
}

func joinRelPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// Properties returns the capability description of w.
func (w *TreeWorkspace) Properties() WorkspaceProperties {
	return WorkspaceProperties{
		SupportsSymlinks:   true,
		SupportsExecutable: true,
	}
}

func entryKindForMode(mode object.Mode) EntryKind {
	switch mode {
	case object.ModeDir:
		return KindDirectory
	case object.ModeSymlink:
		return KindSymlink
	case object.ModeRegular, object.ModeExecutable, object.ModeDeprecatedGroupWritable:
		return KindRegular
	default:
		return KindOther
	}
}

func (w *TreeWorkspace) resolveSubtreeObj(name string, tid object.ID, obj object.Object) (object.Tree, error) {
	if obj == nil {
		if w.objs == nil {
			return nil, &object.CapabilityUnavailableError{Capability: "object.Tree", Subject: name}
		}
		lazyObj, err := object.NewLazyObject(tid, object.KindTree, nil, w.objs)
		if err != nil {
			return nil, err
		}
		return lazyObj.(object.Tree), nil
	}
	if obj.Kind() != object.KindTree {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       obj.ID(),
			Expected: object.KindTree,
			Actual:   obj.Kind(),
		}
	}
	obj = object.BindReader(obj, w.objs)
	if sub, ok := obj.(object.Tree); ok {
		return sub, nil
	}
	lazyObj, err := object.NewLazyObject(obj.ID(), object.KindTree, obj, w.objs)
	if err != nil {
		return nil, err
	}
	return lazyObj.(object.Tree), nil
}

func (w *TreeWorkspace) resolveBlobObj(name string, tid object.ID, obj object.Object) (object.Blob, error) {
	if obj == nil {
		if w.objs == nil {
			return nil, &object.CapabilityUnavailableError{Capability: "object.Blob", Subject: name}
		}
		lazyObj, err := object.NewLazyObject(tid, object.KindBlob, nil, w.objs)
		if err != nil {
			return nil, err
		}
		return lazyObj.(object.Blob), nil
	}
	if obj.Kind() != object.KindBlob {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       obj.ID(),
			Expected: object.KindBlob,
			Actual:   obj.Kind(),
		}
	}
	obj = object.BindReader(obj, w.objs)
	if b, ok := obj.(object.Blob); ok {
		return b, nil
	}
	lazyObj, err := object.NewLazyObject(obj.ID(), object.KindBlob, obj, w.objs)
	if err != nil {
		return nil, err
	}
	return lazyObj.(object.Blob), nil
}

func (w *TreeWorkspace) ensureMaterializedLocked(ctx context.Context, op, reqPath string, d *overlayDir) error {
	if d.materialized {
		return nil
	}
	if d.baseTree == nil {
		d.entries = make(map[string]overlayEntry)
		d.materialized = true
		return nil
	}
	ents, err := d.baseTree.Entries(ctx)
	if err != nil {
		return wrapTreeErr(ctx, op, reqPath, err)
	}
	m := make(map[string]overlayEntry, len(ents))
	for _, e := range ents {
		rawObj, _ := e.Object()
		m[e.Name()] = overlayEntry{
			name:   e.Name(),
			mode:   e.Mode(),
			id:     e.TargetID(),
			rawObj: rawObj,
		}
	}
	d.entries = m
	d.materialized = true
	return nil
}

func (w *TreeWorkspace) childFromTreeEntry(ctx context.Context, op, reqPath, childPath string, entry object.Entry) (resolvedChild, error) {
	rawObj, _ := entry.Object()
	kind := entryKindForMode(entry.Mode())
	rc := resolvedChild{
		canonPath: childPath,
		kind:      kind,
		mode:      entry.Mode(),
		id:        entry.TargetID(),
		rawObj:    rawObj,
	}
	if kind == KindDirectory {
		sub, err := w.resolveSubtreeObj(entry.Name(), entry.TargetID(), rawObj)
		if err != nil {
			return resolvedChild{}, wrapTreeErr(ctx, op, reqPath, err)
		}
		rc.subTree = sub
	}
	return rc, nil
}

func (w *TreeWorkspace) childFromOverlayEntry(ctx context.Context, op, reqPath, childPath string, oe overlayEntry) (resolvedChild, error) {
	kind := entryKindForMode(oe.mode)
	rc := resolvedChild{
		canonPath: childPath,
		kind:      kind,
		mode:      oe.mode,
		id:        oe.id,
		rawObj:    oe.rawObj,
		subDir:    oe.subDir,
	}
	if kind == KindDirectory && oe.subDir == nil {
		sub, err := w.resolveSubtreeObj(oe.name, oe.id, oe.rawObj)
		if err != nil {
			return resolvedChild{}, wrapTreeErr(ctx, op, reqPath, err)
		}
		rc.subTree = sub
	}
	return rc, nil
}

func (w *TreeWorkspace) lookupChildLocked(ctx context.Context, op, reqPath string, cur dirCursor, name string) (resolvedChild, bool, error) {
	return w.lookupChildWithCanonPathLocked(ctx, op, reqPath, cur, name, joinRelPath(cur.dirPath, name))
}

func (w *TreeWorkspace) lookupChildWithCanonPathLocked(ctx context.Context, op, reqPath string, cur dirCursor, name, childPath string) (resolvedChild, bool, error) {
	if cur.dir != nil && cur.dir.materialized {
		oe, ok := cur.dir.entries[name]
		if !ok {
			return resolvedChild{}, false, nil
		}
		rc, err := w.childFromOverlayEntry(ctx, op, reqPath, childPath, oe)
		if err != nil {
			return resolvedChild{}, false, err
		}
		return rc, true, nil
	}
	sub := cur.subTree
	if cur.dir != nil {
		sub = cur.dir.baseTree
	}
	if sub == nil {
		return resolvedChild{}, false, nil
	}
	entry, err := sub.Entry(ctx, name)
	if err != nil {
		if errors.Is(err, object.ErrMissingField) {
			return resolvedChild{}, false, nil
		}
		return resolvedChild{}, false, wrapTreeErr(ctx, op, reqPath, err)
	}
	rc, err := w.childFromTreeEntry(ctx, op, reqPath, childPath, entry)
	if err != nil {
		return resolvedChild{}, false, err
	}
	return rc, true, nil
}

func (w *TreeWorkspace) walkReadTargetLocked(ctx context.Context, op, path string) (resolvedChild, string, error) {
	if path == "" {
		return resolvedChild{
			canonPath: "",
			kind:      KindDirectory,
			mode:      object.ModeDir,
			subDir:    w.root,
			subTree:   w.root.baseTree,
		}, "", nil
	}
	var stackBuf [8]dirCursor
	stack := stackBuf[:1]
	stack[0] = dirCursor{dirPath: "", dir: w.root, subTree: w.root.baseTree}

	segStart := 0
	for {
		slash := strings.IndexByte(path[segStart:], '/')
		if slash < 0 {
			base := path[segStart:]
			child, found, err := w.lookupChildWithCanonPathLocked(ctx, op, path, stack[len(stack)-1], base, path)
			if err != nil {
				return resolvedChild{}, "", err
			}
			if !found {
				return resolvedChild{}, "", &WorkspaceError{Kind: ErrNoEntry, Op: op, Path: path}
			}
			return child, base, nil
		}
		if err := ctx.Err(); err != nil {
			return resolvedChild{}, "", err
		}
		segEnd := segStart + slash
		comp := path[segStart:segEnd]
		childPath := path[:segEnd]
		child, found, err := w.lookupChildWithCanonPathLocked(ctx, op, path, stack[len(stack)-1], comp, childPath)
		if err != nil {
			return resolvedChild{}, "", err
		}
		if !found {
			return resolvedChild{}, "", &WorkspaceError{Kind: ErrNoEntry, Op: op, Path: path}
		}
		switch child.kind {
		case KindDirectory:
			stack = append(stack, dirCursor{dirPath: childPath, dir: child.subDir, subTree: child.subTree})
			segStart = segEnd + 1
		case KindSymlink:
			return w.walkReadSymlinkFallbackLocked(ctx, op, path, stack, comp, child, path[segEnd+1:])
		default:
			return resolvedChild{}, "", &WorkspaceError{Kind: ErrNoEntry, Op: op, Path: path}
		}
	}
}

func (w *TreeWorkspace) walkReadSymlinkFallbackLocked(
	ctx context.Context,
	op, path string,
	stack []dirCursor,
	symName string,
	symChild resolvedChild,
	rest string,
) (resolvedChild, string, error) {
	restParts := strings.Split(rest, "/")
	base := restParts[len(restParts)-1]
	queue := restParts[:len(restParts)-1]

	expandSymlink := func(comp string, child resolvedChild, hops int) ([]string, int, error) {
		blob, bErr := w.resolveBlobObj(comp, child.id, child.rawObj)
		if bErr != nil {
			return nil, hops, wrapTreeErr(ctx, op, path, bErr)
		}
		rawTarget, rErr := object.ReadAll(ctx, blob)
		if rErr != nil {
			return nil, hops, wrapTreeErr(ctx, op, path, rErr)
		}
		target := string(rawTarget)
		hops++
		if hops > maxSymlinkHops || target == "" {
			return nil, hops, &WorkspaceError{Kind: ErrNoEntry, Op: op, Path: path}
		}
		if strings.HasPrefix(target, "/") || strings.ContainsRune(target, '\x00') {
			return nil, hops, &WorkspaceError{Kind: ErrOutsideRoot, Op: op, Path: path}
		}
		return append(strings.Split(target, "/"), queue...), hops, nil
	}

	var err error
	hops := 0
	queue, hops, err = expandSymlink(symName, symChild, hops)
	if err != nil {
		return resolvedChild{}, "", err
	}

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return resolvedChild{}, "", err
		}
		comp := queue[0]
		queue = queue[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(stack) <= 1 {
				return resolvedChild{}, "", &WorkspaceError{Kind: ErrOutsideRoot, Op: op, Path: path}
			}
			stack = stack[:len(stack)-1]
			continue
		}
		child, found, lErr := w.lookupChildLocked(ctx, op, path, stack[len(stack)-1], comp)
		if lErr != nil {
			return resolvedChild{}, "", lErr
		}
		if !found {
			return resolvedChild{}, "", &WorkspaceError{Kind: ErrNoEntry, Op: op, Path: path}
		}
		switch child.kind {
		case KindDirectory:
			stack = append(stack, dirCursor{dirPath: child.canonPath, dir: child.subDir, subTree: child.subTree})
		case KindSymlink:
			queue, hops, err = expandSymlink(comp, child, hops)
			if err != nil {
				return resolvedChild{}, "", err
			}
		default:
			return resolvedChild{}, "", &WorkspaceError{Kind: ErrNoEntry, Op: op, Path: path}
		}
	}
	child, found, err := w.lookupChildLocked(ctx, op, path, stack[len(stack)-1], base)
	if err != nil {
		return resolvedChild{}, "", err
	}
	if !found {
		return resolvedChild{}, "", &WorkspaceError{Kind: ErrNoEntry, Op: op, Path: path}
	}
	return child, base, nil
}

func (w *TreeWorkspace) preflightWriteParentLocked(ctx context.Context, op, path string, parts []string, createParents bool) (dirCursor, error) {
	cur := dirCursor{dirPath: "", dir: w.root, subTree: w.root.baseTree}
	for _, comp := range parts[:len(parts)-1] {
		child, found, err := w.lookupChildLocked(ctx, op, path, cur, comp)
		if err != nil {
			return dirCursor{}, err
		}
		if !found {
			if !createParents {
				return dirCursor{}, &WorkspaceError{Kind: ErrNoEntry, Op: op, Path: path}
			}
			cur = dirCursor{dirPath: joinRelPath(cur.dirPath, comp)}
			continue
		}
		if child.kind == KindSymlink {
			return dirCursor{}, &WorkspaceError{Kind: ErrOutsideRoot, Op: op, Path: path}
		}
		if child.kind != KindDirectory {
			return dirCursor{}, &WorkspaceError{Kind: ErrNoEntry, Op: op, Path: path}
		}
		cur = dirCursor{dirPath: child.canonPath, dir: child.subDir, subTree: child.subTree}
	}
	return cur, nil
}

func (w *TreeWorkspace) resolveWritableParentLocked(ctx context.Context, op, path string, parts []string, createParents bool) (*overlayDir, []*overlayDir, error) {
	if _, err := w.preflightWriteParentLocked(ctx, op, path, parts, createParents); err != nil {
		return nil, nil, err
	}
	chain := make([]*overlayDir, 0, len(parts))
	cur := w.root
	if err := w.ensureMaterializedLocked(ctx, op, path, cur); err != nil {
		return nil, nil, err
	}
	chain = append(chain, cur)

	for _, comp := range parts[:len(parts)-1] {
		oe, found := cur.entries[comp]
		if !found {
			sub := &overlayDir{
				materialized: true,
				entries:      make(map[string]overlayEntry),
				dirty:        true,
			}
			cur.entries[comp] = overlayEntry{
				name:   comp,
				mode:   object.ModeDir,
				subDir: sub,
			}
			cur.dirty = true
			cur.hasCached = false
			cur = sub
			chain = append(chain, cur)
			continue
		}
		if oe.subDir == nil {
			baseSub, err := w.resolveSubtreeObj(comp, oe.id, oe.rawObj)
			if err != nil {
				return nil, nil, wrapTreeErr(ctx, op, path, err)
			}
			oe.subDir = &overlayDir{
				baseTree:   baseSub,
				cachedTree: baseSub,
				hasCached:  true,
			}
			cur.entries[comp] = oe
		}
		if err := w.ensureMaterializedLocked(ctx, op, path, oe.subDir); err != nil {
			return nil, nil, err
		}
		cur = oe.subDir
		chain = append(chain, cur)
	}
	return cur, chain, nil
}

func markDirtyChain(chain []*overlayDir) {
	for _, d := range chain {
		d.dirty = true
		d.hasCached = false
		d.cachedTree = nil
	}
}

func (w *TreeWorkspace) isDirEmptyLocked(ctx context.Context, op, path string, child resolvedChild) (bool, error) {
	if child.subDir != nil && child.subDir.materialized {
		return len(child.subDir.entries) == 0, nil
	}
	sub := child.subTree
	if child.subDir != nil {
		sub = child.subDir.baseTree
	}
	if sub == nil {
		return true, nil
	}
	entries, err := sub.Entries(ctx)
	if err != nil {
		return false, wrapTreeErr(ctx, op, path, err)
	}
	return len(entries) == 0, nil
}

func (w *TreeWorkspace) buildWorkspaceEntryLocked(ctx context.Context, op, reportPath, name string, child resolvedChild) (WorkspaceEntry, error) {
	out := WorkspaceEntry{
		Name: name,
		Path: reportPath,
		Kind: child.kind,
	}
	switch child.kind {
	case KindDirectory:
		out.Stat.Kind = index.ObservedDirectory
	case KindRegular:
		exec := child.mode == object.ModeExecutable
		blob, err := w.resolveBlobObj(name, child.id, child.rawObj)
		if err != nil {
			return WorkspaceEntry{}, wrapTreeErr(ctx, op, reportPath, err)
		}
		sz, err := blob.Size(ctx)
		if err != nil {
			return WorkspaceEntry{}, wrapTreeErr(ctx, op, reportPath, err)
		}
		fm := w.meta[child.canonPath]
		out.Executable = exec
		out.ReadOnly = fm.readOnly
		out.Size = sz
		out.ContentID = child.id
		out.Stat = index.ObservedStat{
			Kind:       index.ObservedRegular,
			Executable: exec,
			Size:       sz,
			Ino:        fm.ino,
		}
		if !fm.modTime.IsZero() {
			out.HasModTime = true
			out.ModTime = fm.modTime
			sec := uint32(fm.modTime.Unix())
			nsec := uint32(fm.modTime.Nanosecond())
			out.Stat.MTimeSec = sec
			out.Stat.MTimeNsec = nsec
			out.Stat.CTimeSec = sec
			out.Stat.CTimeNsec = nsec
		}
	case KindSymlink:
		blob, err := w.resolveBlobObj(name, child.id, child.rawObj)
		if err != nil {
			return WorkspaceEntry{}, wrapTreeErr(ctx, op, reportPath, err)
		}
		sz, err := blob.Size(ctx)
		if err != nil {
			return WorkspaceEntry{}, wrapTreeErr(ctx, op, reportPath, err)
		}
		fm := w.meta[child.canonPath]
		out.Size = sz
		out.ContentID = child.id
		out.Stat = index.ObservedStat{
			Kind: index.ObservedSymlink,
			Size: sz,
			Ino:  fm.ino,
		}
	default:
		out.ContentID = child.id
		out.Stat.Kind = index.ObservedOther
	}
	return out, nil
}

// Lstat inspects the metadata of path (or the root directory when path is "")
// without following a final symbolic link.
func (w *TreeWorkspace) Lstat(ctx context.Context, path string) (WorkspaceEntry, error) {
	if err := admitReadWorkspaceOp(ctx, "lstat", path, true); err != nil {
		return WorkspaceEntry{}, err
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	child, base, err := w.walkReadTargetLocked(ctx, "lstat", path)
	if err != nil {
		return WorkspaceEntry{}, err
	}
	return w.buildWorkspaceEntryLocked(ctx, "lstat", path, base, child)
}

// Open opens a regular file at path for streaming reads.
func (w *TreeWorkspace) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	if err := admitReadWorkspaceOp(ctx, "open", path, false); err != nil {
		return nil, err
	}
	w.mu.RLock()
	child, base, err := w.walkReadTargetLocked(ctx, "open", path)
	if err != nil {
		w.mu.RUnlock()
		return nil, err
	}
	if child.kind != KindRegular {
		w.mu.RUnlock()
		return nil, &WorkspaceError{Kind: ErrNoEntry, Op: "open", Path: path}
	}
	blob, err := w.resolveBlobObj(base, child.id, child.rawObj)
	w.mu.RUnlock()
	if err != nil {
		return nil, wrapTreeErr(ctx, "open", path, err)
	}
	rc, err := blob.Open(ctx)
	if err != nil {
		return nil, wrapTreeErr(ctx, "open", path, err)
	}
	return rc, nil
}

// ReadFile reads and returns the complete byte content of the regular file at path.
func (w *TreeWorkspace) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if err := admitReadWorkspaceOp(ctx, "read", path, false); err != nil {
		return nil, err
	}
	w.mu.RLock()
	child, base, err := w.walkReadTargetLocked(ctx, "read", path)
	if err != nil {
		w.mu.RUnlock()
		return nil, err
	}
	if child.kind != KindRegular {
		w.mu.RUnlock()
		return nil, &WorkspaceError{Kind: ErrNoEntry, Op: "read", Path: path}
	}
	blob, err := w.resolveBlobObj(base, child.id, child.rawObj)
	w.mu.RUnlock()
	if err != nil {
		return nil, wrapTreeErr(ctx, "read", path, err)
	}
	data, err := object.ReadAll(ctx, blob)
	if err != nil {
		return nil, wrapTreeErr(ctx, "read", path, err)
	}
	return data, nil
}

// Readlink reads and returns the target string of the symbolic link at path.
func (w *TreeWorkspace) Readlink(ctx context.Context, path string) (string, error) {
	if err := admitReadWorkspaceOp(ctx, "readlink", path, false); err != nil {
		return "", err
	}
	w.mu.RLock()
	child, base, err := w.walkReadTargetLocked(ctx, "readlink", path)
	if err != nil {
		w.mu.RUnlock()
		return "", err
	}
	if child.kind != KindSymlink {
		w.mu.RUnlock()
		return "", &WorkspaceError{Kind: ErrNoEntry, Op: "readlink", Path: path}
	}
	blob, err := w.resolveBlobObj(base, child.id, child.rawObj)
	w.mu.RUnlock()
	if err != nil {
		return "", wrapTreeErr(ctx, "readlink", path, err)
	}
	data, err := object.ReadAll(ctx, blob)
	if err != nil {
		return "", wrapTreeErr(ctx, "readlink", path, err)
	}
	return string(data), nil
}

// ReadDir lists the direct children of the directory at path (or the workspace
// root when path is "") in ascending byte order of entry name.
func (w *TreeWorkspace) ReadDir(ctx context.Context, path string) ([]WorkspaceEntry, error) {
	if err := admitReadWorkspaceOp(ctx, "readdir", path, true); err != nil {
		return nil, err
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	dirChild, _, err := w.walkReadTargetLocked(ctx, "readdir", path)
	if err != nil {
		return nil, err
	}
	if dirChild.kind != KindDirectory {
		return nil, &WorkspaceError{Kind: ErrNoEntry, Op: "readdir", Path: path}
	}

	if dirChild.subDir != nil && dirChild.subDir.materialized {
		names := make([]string, 0, len(dirChild.subDir.entries))
		for name := range dirChild.subDir.entries {
			names = append(names, name)
		}
		slices.Sort(names)
		out := make([]WorkspaceEntry, 0, len(names))
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			oe := dirChild.subDir.entries[name]
			rc := resolvedChild{
				canonPath: joinRelPath(dirChild.canonPath, name),
				kind:      entryKindForMode(oe.mode),
				mode:      oe.mode,
				id:        oe.id,
				rawObj:    oe.rawObj,
				subDir:    oe.subDir,
			}
			we, bErr := w.buildWorkspaceEntryLocked(ctx, "readdir", joinRelPath(path, name), name, rc)
			if bErr != nil {
				return nil, bErr
			}
			out = append(out, we)
		}
		return out, nil
	}

	sub := dirChild.subTree
	if dirChild.subDir != nil {
		sub = dirChild.subDir.baseTree
	}
	if sub == nil {
		return nil, nil
	}
	entries, eErr := sub.Entries(ctx)
	if eErr != nil {
		return nil, wrapTreeErr(ctx, "readdir", path, eErr)
	}
	out := make([]WorkspaceEntry, 0, len(entries))
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := e.Name()
		rawObj, _ := e.Object()
		rc := resolvedChild{
			canonPath: joinRelPath(dirChild.canonPath, name),
			kind:      entryKindForMode(e.Mode()),
			mode:      e.Mode(),
			id:        e.TargetID(),
			rawObj:    rawObj,
		}
		we, bErr := w.buildWorkspaceEntryLocked(ctx, "readdir", joinRelPath(path, name), name, rc)
		if bErr != nil {
			return nil, bErr
		}
		out = append(out, we)
	}
	slices.SortFunc(out, func(a, b WorkspaceEntry) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// WriteFile writes r to path according to opts without traversing any leading
// symbolic links.
func (w *TreeWorkspace) WriteFile(ctx context.Context, path string, r io.Reader, opts WriteOptions) error {
	parts, err := admitWorkspaceOp(ctx, "write", path, false)
	if err != nil {
		return err
	}
	if r == nil {
		return &WorkspaceError{Kind: ErrStorageFailure, Op: "write", Path: path, Cause: errors.New("nil reader")}
	}
	base := parts[len(parts)-1]

	w.mu.RLock()
	parentCur, err := w.preflightWriteParentLocked(ctx, "write", path, parts, opts.CreateParents)
	if err == nil && (parentCur.dir != nil || parentCur.subTree != nil) {
		var existing resolvedChild
		var found bool
		existing, found, err = w.lookupChildLocked(ctx, "write", path, parentCur, base)
		if err == nil && found && (opts.CreateOnly || existing.kind == KindDirectory) {
			err = &WorkspaceError{Kind: ErrEntryExists, Op: "write", Path: path}
		}
	}
	w.mu.RUnlock()
	if err != nil {
		return err
	}

	data, rErr := io.ReadAll(r)
	if rErr != nil {
		return &WorkspaceError{Kind: ErrStorageFailure, Op: "write", Path: path, Cause: rErr}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	blob, err := object.NewBlob(ctx, w.format, object.NewBytesContent(data))
	if err != nil {
		return wrapTreeErr(ctx, "write", path, err)
	}
	mode := object.ModeRegular
	if opts.Executable {
		mode = object.ModeExecutable
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	parentDir, chain, err := w.resolveWritableParentLocked(ctx, "write", path, parts, opts.CreateParents)
	if err != nil {
		return err
	}
	if existing, found := parentDir.entries[base]; found {
		if opts.CreateOnly || entryKindForMode(existing.mode) == KindDirectory {
			return &WorkspaceError{Kind: ErrEntryExists, Op: "write", Path: path}
		}
	}
	parentDir.entries[base] = overlayEntry{
		name:   base,
		mode:   mode,
		id:     blob.ID(),
		rawObj: blob,
	}
	markDirtyChain(chain)
	w.meta[path] = fileMeta{
		readOnly: opts.ReadOnly,
		modTime:  opts.ModTime,
		ino:      w.allocInoLocked(),
	}
	return nil
}

// PutSymlink creates or replaces a symbolic link at path pointing to target
// without traversing any leading symbolic links.
func (w *TreeWorkspace) PutSymlink(ctx context.Context, path, target string, replace bool) error {
	parts, err := admitWorkspaceOp(ctx, "symlink", path, false)
	if err != nil {
		return err
	}
	if target == "" || strings.ContainsRune(target, '\x00') {
		return &WorkspaceError{Kind: ErrStorageFailure, Op: "symlink", Path: path, Cause: errors.New("invalid symlink target")}
	}
	blob, err := object.NewBlob(ctx, w.format, object.NewStringContent(target))
	if err != nil {
		return wrapTreeErr(ctx, "symlink", path, err)
	}
	base := parts[len(parts)-1]

	w.mu.Lock()
	defer w.mu.Unlock()
	parentDir, chain, err := w.resolveWritableParentLocked(ctx, "symlink", path, parts, false)
	if err != nil {
		return err
	}
	if existing, found := parentDir.entries[base]; found {
		if !replace || entryKindForMode(existing.mode) == KindDirectory {
			return &WorkspaceError{Kind: ErrEntryExists, Op: "symlink", Path: path}
		}
	}
	parentDir.entries[base] = overlayEntry{
		name:   base,
		mode:   object.ModeSymlink,
		id:     blob.ID(),
		rawObj: blob,
	}
	markDirtyChain(chain)
	w.meta[path] = fileMeta{ino: w.allocInoLocked()}
	return nil
}

// MkdirAll creates path and any missing ancestor directories inside the
// workspace root without traversing any leading symbolic links.
func (w *TreeWorkspace) MkdirAll(ctx context.Context, path string) error {
	parts, err := admitWorkspaceOp(ctx, "mkdir", path, true)
	if err != nil || len(parts) == 0 {
		return err
	}
	base := parts[len(parts)-1]

	w.mu.Lock()
	defer w.mu.Unlock()
	parentDir, chain, err := w.resolveWritableParentLocked(ctx, "mkdir", path, parts, true)
	if err != nil {
		return err
	}
	if existing, found := parentDir.entries[base]; found {
		if entryKindForMode(existing.mode) != KindDirectory {
			return &WorkspaceError{Kind: ErrEntryExists, Op: "mkdir", Path: path}
		}
		return nil
	}
	parentDir.entries[base] = overlayEntry{
		name: base,
		mode: object.ModeDir,
		subDir: &overlayDir{
			materialized: true,
			entries:      make(map[string]overlayEntry),
			dirty:        true,
		},
	}
	markDirtyChain(chain)
	return nil
}

// Remove unlinks a regular file, symbolic link, or empty directory at path
// without following symbolic links.
func (w *TreeWorkspace) Remove(ctx context.Context, path string) error {
	parts, err := admitWorkspaceOp(ctx, "remove", path, false)
	if err != nil {
		return err
	}
	base := parts[len(parts)-1]

	w.mu.Lock()
	defer w.mu.Unlock()
	parentDir, chain, err := w.resolveWritableParentLocked(ctx, "remove", path, parts, false)
	if err != nil {
		return err
	}
	oe, found := parentDir.entries[base]
	if !found {
		return &WorkspaceError{Kind: ErrNoEntry, Op: "remove", Path: path}
	}
	rc, err := w.childFromOverlayEntry(ctx, "remove", path, path, oe)
	if err != nil {
		return err
	}
	if rc.kind == KindDirectory {
		empty, eErr := w.isDirEmptyLocked(ctx, "remove", path, rc)
		if eErr != nil {
			return eErr
		}
		if !empty {
			return &WorkspaceError{Kind: ErrEntryExists, Op: "remove", Path: path}
		}
	}
	delete(parentDir.entries, base)
	markDirtyChain(chain)
	delete(w.meta, path)
	return nil
}

type missingObjectReader struct {
	format object.Format
}

func (r missingObjectReader) Format() object.Format {
	return r.format
}

func (r missingObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if ctx == nil {
		panic("worktree: nil context.Context is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, &object.CapabilityUnavailableError{Capability: "object.Reader", Subject: id.String()}
}

// Rename atomically renames a confined entry (regular file, symbolic link, or
// directory) from srcPath to dstPath within w without traversing leading
// symbolic links.
func (w *TreeWorkspace) Rename(ctx context.Context, srcPath, dstPath string, replace bool) error {
	srcParts, err := admitWorkspaceOp(ctx, "rename", srcPath, false)
	if err != nil {
		return err
	}
	dstParts, err := admitWorkspaceOp(ctx, "rename", dstPath, false)
	if err != nil {
		return err
	}
	if strings.HasPrefix(dstPath, srcPath+"/") {
		return &WorkspaceError{Kind: ErrEntryExists, Op: "rename", Path: dstPath}
	}
	srcBase := srcParts[len(srcParts)-1]
	dstBase := dstParts[len(dstParts)-1]

	w.mu.Lock()
	defer w.mu.Unlock()
	srcParentCur, err := w.preflightWriteParentLocked(ctx, "rename", srcPath, srcParts, false)
	if err != nil {
		return err
	}
	srcFound, ok, err := w.lookupChildLocked(ctx, "rename", srcPath, srcParentCur, srcBase)
	if err != nil {
		return err
	}
	if !ok {
		return &WorkspaceError{Kind: ErrNoEntry, Op: "rename", Path: srcPath}
	}
	dstParentCur, err := w.preflightWriteParentLocked(ctx, "rename", dstPath, dstParts, false)
	if err != nil {
		return err
	}
	if srcPath == dstPath {
		if !replace {
			return &WorkspaceError{Kind: ErrEntryExists, Op: "rename", Path: dstPath}
		}
		return nil
	}
	dstFound, dstExists, err := w.lookupChildLocked(ctx, "rename", dstPath, dstParentCur, dstBase)
	if err != nil {
		return err
	}
	if dstExists && (!replace || srcFound.kind == KindDirectory || dstFound.kind == KindDirectory) {
		return &WorkspaceError{Kind: ErrEntryExists, Op: "rename", Path: dstPath}
	}

	srcParentDir, srcChain, err := w.resolveWritableParentLocked(ctx, "rename", srcPath, srcParts, false)
	if err != nil {
		return err
	}
	dstParentDir, dstChain, err := w.resolveWritableParentLocked(ctx, "rename", dstPath, dstParts, false)
	if err != nil {
		return err
	}

	moved := srcParentDir.entries[srcBase]
	delete(srcParentDir.entries, srcBase)
	moved.name = dstBase
	dstParentDir.entries[dstBase] = moved
	markDirtyChain(srcChain)
	markDirtyChain(dstChain)

	if srcFound.kind == KindDirectory {
		srcPrefix := srcPath + "/"
		if len(w.meta) > 0 {
			newMeta := make(map[string]fileMeta, len(w.meta))
			for k, v := range w.meta {
				if rest, ok := strings.CutPrefix(k, srcPrefix); ok {
					newMeta[dstPath+"/"+rest] = v
				} else {
					newMeta[k] = v
				}
			}
			w.meta = newMeta
		}
		return nil
	}

	m := w.meta[srcPath]
	m.ino = w.allocInoLocked()
	w.meta[dstPath] = m
	delete(w.meta, srcPath)
	return nil
}

func (w *TreeWorkspace) buildOverlayTreeLocked(ctx context.Context, d *overlayDir) (object.Tree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d == nil {
		return nil, nil
	}
	if d.hasCached && !d.dirty {
		return d.cachedTree, nil
	}
	if !d.materialized {
		d.cachedTree = d.baseTree
		d.hasCached = true
		d.dirty = false
		return d.baseTree, nil
	}

	r := w.objs
	if r == nil {
		r = missingObjectReader{format: w.format}
	}

	names := make([]string, 0, len(d.entries))
	for name := range d.entries {
		names = append(names, name)
	}
	slices.Sort(names)

	emptyTree, eErr := object.NewTree(ctx, w.format, nil)
	if eErr != nil {
		return nil, eErr
	}
	emptyTreeID := emptyTree.ID()

	treeEntries := make([]object.Entry, 0, len(names))
	for _, name := range names {
		oe := d.entries[name]
		if oe.mode == object.ModeDir {
			var subTree object.Tree
			if oe.subDir != nil {
				builtSub, bErr := w.buildOverlayTreeLocked(ctx, oe.subDir)
				if bErr != nil {
					return nil, bErr
				}
				subTree = builtSub
			} else if oe.id.IsSet() && oe.id == emptyTreeID {
				subTree = nil
			} else {
				resolved, rErr := w.resolveSubtreeObj(name, oe.id, oe.rawObj)
				if rErr != nil {
					return nil, rErr
				}
				if !oe.id.IsSet() {
					if ents, entsErr := resolved.Entries(ctx); entsErr == nil && len(ents) == 0 {
						subTree = nil
					} else {
						subTree = resolved
					}
				} else {
					subTree = resolved
				}
			}
			if subTree == nil {
				continue
			}
			te, nErr := object.NewEntry(name, object.ModeDir, subTree)
			if nErr != nil {
				return nil, nErr
			}
			treeEntries = append(treeEntries, te)
			continue
		}

		if oe.mode == object.ModeGitlink {
			te, gErr := object.NewGitlink(w.format, name, oe.id)
			if gErr != nil {
				return nil, gErr
			}
			treeEntries = append(treeEntries, te)
			continue
		}

		tgt := oe.rawObj
		if tgt != nil {
			tgt = object.BindReader(tgt, r)
		} else {
			lazyObj, lErr := object.NewLazyObject(oe.id, object.KindBlob, nil, r)
			if lErr != nil {
				return nil, lErr
			}
			tgt = lazyObj
		}
		te, nErr := object.NewEntry(name, oe.mode, tgt)
		if nErr != nil {
			return nil, nErr
		}
		treeEntries = append(treeEntries, te)
	}

	if len(treeEntries) == 0 {
		d.cachedTree = nil
		d.hasCached = true
		d.dirty = false
		return nil, nil
	}
	built, err := object.NewTree(ctx, w.format, treeEntries)
	if err != nil {
		return nil, err
	}
	bound := bindTree(built, w.objs)
	d.cachedTree = bound
	d.hasCached = true
	d.dirty = false
	return bound, nil
}

// Tree builds the resulting [object.Tree] (omitting empty directories, as Git
// trees represent only non-empty directory hierarchies) and, when p is non-nil,
// persists all unpersisted blobs and trees to p.
func (w *TreeWorkspace) Tree(ctx context.Context, p object.Persister) (object.Tree, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in TreeWorkspace.Tree is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p != nil {
		if f, ok := object.UnwrapAs[object.Formatter](p); ok && f.Format().Valid() && f.Format() != w.format {
			return nil, &object.FormatMismatchError{
				Expected: w.format,
				Actual:   f.Format(),
			}
		}
	}

	w.mu.Lock()
	tree, err := w.buildOverlayTreeLocked(ctx, w.root)
	w.mu.Unlock()
	if err != nil {
		return nil, err
	}

	if tree == nil {
		tree, err = object.NewTree(ctx, w.format, nil)
		if err != nil {
			return nil, err
		}
	}
	if p != nil {
		if err := p.Persist(ctx, tree); err != nil {
			return nil, err
		}
		if r, ok := object.UnwrapAs[object.Reader](p); ok {
			return bindTree(tree, r), nil
		}
	}
	return bindTree(tree, w.objs), nil
}

// Clone returns an independent copy-on-write snapshot of w sharing immutable
// unmaterialized tree nodes and independent materialized directory/metadata maps.
func (w *TreeWorkspace) Clone() *TreeWorkspace {
	if w == nil {
		return nil
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return &TreeWorkspace{
		format:  w.format,
		objs:    w.objs,
		root:    cloneOverlayDir(w.root),
		meta:    maps.Clone(w.meta),
		nextIno: w.nextIno,
	}
}

func (w *TreeWorkspace) replaceStateFrom(other *TreeWorkspace) {
	if w == nil || other == nil {
		return
	}
	other.mu.RLock()
	nextRoot := cloneOverlayDir(other.root)
	nextMeta := maps.Clone(other.meta)
	nextIno := other.nextIno
	other.mu.RUnlock()

	w.mu.Lock()
	w.root = nextRoot
	w.meta = nextMeta
	if nextIno > w.nextIno {
		w.nextIno = nextIno
	}
	w.mu.Unlock()
}
