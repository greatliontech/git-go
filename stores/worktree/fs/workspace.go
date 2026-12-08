// Package wtfs implements [worktree.Workspace] over a confined [filetree.Tree]
// ([filetree.OSTree] or [filetree.MemTree]).
package wtfs

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

// Workspace realizes [worktree.Workspace] over a confined [filetree.Tree].
type Workspace struct {
	tree                 filetree.Tree
	ownsTree             bool
	props                worktree.WorkspaceProperties
	excludeTopLevelEntry string
	closeOnce            sync.Once
	closeErr             error
}

var (
	_ worktree.Workspace              = (*Workspace)(nil)
	_ worktree.WorkspaceRenamer       = (*Workspace)(nil)
	_ worktree.WorkspaceRenameChecker = (*Workspace)(nil)
)

func propsFromOptions(opts Options) worktree.WorkspaceProperties {
	return worktree.WorkspaceProperties{
		SupportsSymlinks:   opts.SupportsSymlinks,
		SupportsExecutable: opts.SupportsExecutable,
		CaseInsensitive:    opts.CaseInsensitive,
		UnicodePrecomposed: opts.UnicodePrecomposed,
		HasStatIdentity:    opts.HasStatIdentity,
	}
}

func validateExcludeTopLevelEntry(entry string) error {
	if entry == "" {
		return nil
	}
	parts, err := filetree.ValidatePath(entry, false)
	if err != nil || len(parts) != 1 {
		return &filetree.OutsideRootError{
			Path:   entry,
			Reason: "ExcludeTopLevelEntry must be a single path component",
		}
	}
	return nil
}

// Open opens a confined [filetree.OSTree] at dir with opts and returns a
// [Workspace] whose [Workspace.Close] method closes the owned tree.
func Open(ctx context.Context, dir string, opts Options) (*Workspace, error) {
	if ctx == nil {
		panic("wtfs: nil context.Context in Open is misuse")
	}
	if err := validateExcludeTopLevelEntry(opts.ExcludeTopLevelEntry); err != nil {
		return nil, translateError("open-root", opts.ExcludeTopLevelEntry, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tree, err := filetree.OpenOS(dir, filetree.OSOptions{
		Perm:                   opts.Perm,
		ExcludeTopLevelEntry:   opts.ExcludeTopLevelEntry,
		CaseInsensitiveExclude: opts.CaseInsensitive,
	})
	if err != nil {
		return nil, translateError("open-root", dir, err)
	}
	return &Workspace{
		tree:                 tree,
		ownsTree:             true,
		props:                propsFromOptions(opts),
		excludeTopLevelEntry: opts.ExcludeTopLevelEntry,
	}, nil
}

// OpenTree wraps an existing non-nil [filetree.Tree] without taking Close
// ownership.
func OpenTree(ctx context.Context, tree filetree.Tree, opts Options) (*Workspace, error) {
	if ctx == nil {
		panic("wtfs: nil context.Context in OpenTree is misuse")
	}
	if tree == nil {
		return nil, &worktree.WorkspaceError{
			Kind:  worktree.ErrStorageFailure,
			Op:    "open-root",
			Cause: errors.New("wtfs: nil filetree.Tree"),
		}
	}
	if err := validateExcludeTopLevelEntry(opts.ExcludeTopLevelEntry); err != nil {
		return nil, translateError("open-root", opts.ExcludeTopLevelEntry, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &Workspace{
		tree:                 tree,
		props:                propsFromOptions(opts),
		excludeTopLevelEntry: opts.ExcludeTopLevelEntry,
	}, nil
}

func (w *Workspace) matchesExcludedTopLevel(name string) bool {
	if w.excludeTopLevelEntry == "" {
		return false
	}
	if w.props.CaseInsensitive {
		return strings.EqualFold(name, w.excludeTopLevelEntry)
	}
	return name == w.excludeTopLevelEntry
}

func (w *Workspace) checkExcluded(ctx context.Context, op, path string) error {
	if ctx == nil {
		panic("wtfs: nil context.Context in Workspace." + op + " is misuse")
	}
	if w.excludeTopLevelEntry == "" || path == "" {
		return nil
	}
	first := path
	if slash := strings.IndexByte(path, '/'); slash >= 0 {
		first = path[:slash]
	}
	if w.matchesExcludedTopLevel(first) {
		return &worktree.WorkspaceError{
			Kind: worktree.ErrOutsideRoot,
			Op:   op,
			Path: path,
		}
	}
	if !w.ownsTree {
		if err := filetree.VerifyExcludedTopLevel(ctx, w.tree, path, w.excludeTopLevelEntry, w.props.CaseInsensitive); err != nil {
			return translateError(op, path, err)
		}
	}
	return nil
}

// Close closes the underlying [filetree.Tree] if [Open] created it; otherwise
// Close is a no-op.
func (w *Workspace) Close() error {
	if w == nil || !w.ownsTree || w.tree == nil {
		return nil
	}
	w.closeOnce.Do(func() {
		w.closeErr = w.tree.Close()
	})
	return w.closeErr
}

// Tree returns the underlying confined [filetree.Tree].
func (w *Workspace) Tree() filetree.Tree {
	if w == nil {
		return nil
	}
	return w.tree
}

// Properties returns the configured workspace capabilities.
func (w *Workspace) Properties() worktree.WorkspaceProperties {
	return w.props
}

// Lstat inspects the metadata of path without following a final symbolic link.
func (w *Workspace) Lstat(ctx context.Context, path string) (worktree.WorkspaceEntry, error) {
	if err := w.checkExcluded(ctx, "lstat", path); err != nil {
		return worktree.WorkspaceEntry{}, err
	}
	info, err := w.tree.Lstat(ctx, path)
	if err != nil {
		return worktree.WorkspaceEntry{}, translateError("lstat", path, err)
	}
	return mapEntryInfo(info), nil
}

// Open opens a regular file at path for streaming reads.
func (w *Workspace) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	if err := w.checkExcluded(ctx, "open", path); err != nil {
		return nil, err
	}
	rc, err := w.tree.Open(ctx, path)
	if err != nil {
		return nil, translateError("open", path, err)
	}
	return rc, nil
}

// ReadFile reads and returns the complete byte content of the regular file at path.
func (w *Workspace) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if err := w.checkExcluded(ctx, "read", path); err != nil {
		return nil, err
	}
	data, err := w.tree.ReadFile(ctx, path)
	if err != nil {
		return nil, translateError("read", path, err)
	}
	return data, nil
}

// Readlink reads and returns the target string of the symbolic link at path.
func (w *Workspace) Readlink(ctx context.Context, path string) (string, error) {
	if err := w.checkExcluded(ctx, "readlink", path); err != nil {
		return "", err
	}
	target, err := w.tree.Readlink(ctx, path)
	if err != nil {
		return "", translateError("readlink", path, err)
	}
	return target, nil
}

// ReadDir lists the direct children of the directory at path in ascending byte
// order of entry name.
func (w *Workspace) ReadDir(ctx context.Context, path string) ([]worktree.WorkspaceEntry, error) {
	if err := w.checkExcluded(ctx, "readdir", path); err != nil {
		return nil, err
	}
	infos, err := w.tree.ReadDir(ctx, path)
	if err != nil {
		return nil, translateError("readdir", path, err)
	}
	out := make([]worktree.WorkspaceEntry, 0, len(infos))
	for _, info := range infos {
		if path == "" && w.matchesExcludedTopLevel(info.Name) {
			continue
		}
		out = append(out, mapEntryInfo(info))
	}
	return out, nil
}

// WriteFile writes r to path using [filetree.Tree.WriteStream] when
// opts.CreateOnly is true and [filetree.Tree.PublishStream] when
// opts.CreateOnly is false.
func (w *Workspace) WriteFile(ctx context.Context, path string, r io.Reader, opts worktree.WriteOptions) error {
	if err := w.checkExcluded(ctx, "write", path); err != nil {
		return err
	}
	ftOpts := filetree.WriteOptions{
		Executable:    opts.Executable,
		ReadOnly:      opts.ReadOnly,
		CreateParents: opts.CreateParents,
		ModTime:       opts.ModTime,
	}
	var err error
	if opts.CreateOnly {
		err = w.tree.WriteStream(ctx, path, r, ftOpts)
	} else {
		err = w.tree.PublishStream(ctx, path, r, ftOpts)
	}
	return translateError("write", path, err)
}

// PutSymlink creates or replaces a symbolic link at path pointing to target.
func (w *Workspace) PutSymlink(ctx context.Context, path, target string, replace bool) error {
	if err := w.checkExcluded(ctx, "symlink", path); err != nil {
		return err
	}
	return translateError("symlink", path, w.tree.PutSymlink(ctx, path, target, replace))
}

// MkdirAll creates path and any missing ancestor directories inside the
// workspace root.
func (w *Workspace) MkdirAll(ctx context.Context, path string) error {
	if err := w.checkExcluded(ctx, "mkdir", path); err != nil {
		return err
	}
	return translateError("mkdir", path, w.tree.MkdirAll(ctx, path))
}

// Remove unlinks a regular file, symbolic link, or empty directory at path.
func (w *Workspace) Remove(ctx context.Context, path string) error {
	if err := w.checkExcluded(ctx, "remove", path); err != nil {
		return err
	}
	return translateError("remove", path, w.tree.Remove(ctx, path))
}

// CanRename reports whether the underlying [filetree.Tree] implements
// [filetree.Renamer].
func (w *Workspace) CanRename() bool {
	if w == nil || w.tree == nil {
		return false
	}
	_, ok := filetree.UnwrapAs[filetree.Renamer](w.tree)
	return ok
}

// Rename atomically renames a confined entry from srcPath to dstPath through
// the underlying [filetree.Renamer].
func (w *Workspace) Rename(ctx context.Context, srcPath, dstPath string, replace bool) error {
	if err := w.checkExcluded(ctx, "rename", srcPath); err != nil {
		return err
	}
	if err := w.checkExcluded(ctx, "rename", dstPath); err != nil {
		return err
	}
	ren, ok := filetree.UnwrapAs[filetree.Renamer](w.tree)
	if !ok {
		return &object.CapabilityUnavailableError{
			Capability: "filetree.Renamer",
			Subject:    dstPath,
		}
	}
	err := ren.Rename(ctx, srcPath, dstPath, replace)
	if err == nil {
		return nil
	}
	errPath := dstPath
	var ne *filetree.NoEntryError
	var oe *filetree.OutsideRootError
	var ee *filetree.EntryExistsError
	switch {
	case errors.As(err, &ne) && ne.Path != "":
		errPath = ne.Path
	case errors.As(err, &oe) && oe.Path != "":
		errPath = oe.Path
	case errors.As(err, &ee) && ee.Path != "":
		errPath = ee.Path
	}
	return translateError("rename", errPath, err)
}

func mapEntryInfo(info filetree.EntryInfo) worktree.WorkspaceEntry {
	var kind worktree.EntryKind
	var obsKind index.ObservedKind
	switch info.Kind {
	case filetree.KindRegular:
		kind = worktree.KindRegular
		obsKind = index.ObservedRegular
	case filetree.KindDirectory:
		kind = worktree.KindDirectory
		obsKind = index.ObservedDirectory
	case filetree.KindSymlink:
		kind = worktree.KindSymlink
		obsKind = index.ObservedSymlink
	default:
		kind = worktree.KindOther
		obsKind = index.ObservedOther
	}

	in := index.ObservedStatInput{
		Kind:        obsKind,
		Executable:  info.Executable,
		Size:        info.Size,
		HasIdentity: info.HasIdentity,
		DeviceID:    info.DeviceID,
		Inode:       info.Inode,
		HasOwner:    info.HasOwner,
		UID:         info.UID,
		GID:         info.GID,
	}
	if info.HasModTime {
		in.ModTime = opt.Of(info.ModTime)
	}
	if info.HasChangeTime {
		in.ChangeTime = opt.Of(info.ChangeTime)
	}
	obs := index.NewObservedStat(in)

	return worktree.WorkspaceEntry{
		Name:       info.Name,
		Path:       info.Path,
		Kind:       kind,
		Executable: info.Executable,
		ReadOnly:   info.ReadOnly,
		Size:       info.Size,
		ModTime:    info.ModTime,
		HasModTime: info.HasModTime,
		Stat:       obs,
	}
}

func translateError(op, path string, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, filetree.ErrOutsideRoot):
		return &worktree.WorkspaceError{Kind: worktree.ErrOutsideRoot, Op: op, Path: path, Cause: err}
	case errors.Is(err, filetree.ErrNoEntry):
		return &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Op: op, Path: path, Cause: err}
	case errors.Is(err, filetree.ErrEntryExists):
		return &worktree.WorkspaceError{Kind: worktree.ErrEntryExists, Op: op, Path: path, Cause: err}
	case errors.Is(err, filetree.ErrOutcomeUnknown):
		return &worktree.WorkspaceError{Kind: worktree.ErrOutcomeUnknown, Op: op, Path: path, Cause: err}
	case errors.Is(err, filetree.ErrStorageFailure), errors.Is(err, fsio.ErrBrokenFence):
		return &worktree.WorkspaceError{Kind: worktree.ErrStorageFailure, Op: op, Path: path, Cause: err}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return &worktree.WorkspaceError{Kind: worktree.ErrStorageFailure, Op: op, Path: path, Cause: err}
	}
}
