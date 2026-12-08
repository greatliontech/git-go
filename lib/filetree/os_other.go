//go:build !unix && !windows

package filetree

import (
	"context"
	"errors"
	"io"
	"os"
	"time"
)

// OSTree implements [Tree], [Renamer], [HostRooter], and [ExternalFileLinker]
// on platforms with confined OS root-directory support.
type OSTree struct {
	rootPath        string
	onLockContended func()
}

var (
	_                      Opener             = (*OSTree)(nil)
	_                      Reader             = (*OSTree)(nil)
	_                      Tree               = (*OSTree)(nil)
	_                      Renamer            = (*OSTree)(nil)
	_                      HostRooter         = (*OSTree)(nil)
	_                      ExternalFileLinker = (*OSTree)(nil)
	errUnsupportedPlatform                    = errors.New("filetree: OSTree requires unix or windows confined root support on this build")
)

// OpenOS opens an OS-backed confined [OSTree] rooted at rootDir.
func OpenOS(rootDir string, opts OSOptions) (*OSTree, error) {
	if err := prepareOSRoot(rootDir, opts); err != nil {
		return nil, err
	}
	return nil, &StorageFailureError{Path: rootDir, Op: "open-root", Err: errUnsupportedPlatform}
}

func (t *OSTree) err(ctx context.Context, path string, allowRoot bool) error {
	if _, err := admitTreeOp(ctx, path, allowRoot); err != nil {
		return err
	}
	if t == nil || t.rootPath == "" {
		return &StorageFailureError{Path: path, Op: "os-tree", Err: os.ErrClosed}
	}
	return &StorageFailureError{Path: path, Op: "os-tree", Err: errUnsupportedPlatform}
}

func (t *OSTree) streamErr(ctx context.Context, path string, r io.Reader) error {
	if _, err := admitStreamOp(ctx, path, r); err != nil {
		return err
	}
	return &StorageFailureError{Path: path, Op: "os-tree", Err: errUnsupportedPlatform}
}

// RootPath returns the cleaned absolute host directory path opened by [OpenOS].
func (t *OSTree) RootPath() string { return t.rootPath }

// Close releases the underlying OS root directory handle.
func (t *OSTree) Close() error { return nil }

// Lstat inspects the entry at p without following a final symbolic link.
func (t *OSTree) Lstat(c context.Context, p string) (EntryInfo, error) {
	return EntryInfo{}, t.err(c, p, true)
}

// Open opens the regular file at p for reading without following a final symbolic link.
func (t *OSTree) Open(c context.Context, p string) (io.ReadCloser, error) {
	return nil, t.err(c, p, false)
}

// ReadFile reads and returns the complete byte content of the regular file at p.
func (t *OSTree) ReadFile(c context.Context, p string) ([]byte, error) {
	return nil, t.err(c, p, false)
}

// Readlink returns the symbolic-link target string of p without following it.
func (t *OSTree) Readlink(c context.Context, p string) (string, error) {
	return "", t.err(c, p, false)
}

// ReadDir lists the direct children of p sorted in ascending byte order of entry name.
func (t *OSTree) ReadDir(c context.Context, p string) ([]EntryInfo, error) {
	return nil, t.err(c, p, true)
}

// SetModTime updates the modification time of the regular file at p.
func (t *OSTree) SetModTime(c context.Context, p string, _ time.Time) (time.Time, error) {
	return time.Time{}, t.err(c, p, false)
}

// AddFile creates p exclusively and writes data atomically.
func (t *OSTree) AddFile(c context.Context, p string, _ []byte, _ WriteOptions) error {
	return t.err(c, p, false)
}

// WriteStream creates p exclusively and streams r atomically.
func (t *OSTree) WriteStream(c context.Context, p string, r io.Reader, _ WriteOptions) error {
	return t.streamErr(c, p, r)
}

// PublishFile writes data and atomically replaces or creates p.
func (t *OSTree) PublishFile(c context.Context, p string, _ []byte, _ WriteOptions) error {
	return t.err(c, p, false)
}

// PublishStream streams r and atomically replaces or creates p.
func (t *OSTree) PublishStream(c context.Context, p string, r io.Reader, _ WriteOptions) error {
	return t.streamErr(c, p, r)
}

// LockFile acquires an exclusive `<p>.lock` lease confined to t.
func (t *OSTree) LockFile(c context.Context, p string, opts LockOptions) (FileLock, error) {
	if c == nil {
		panic("filetree: nil context.Context is misuse")
	}
	if _, err := ValidatePath(p, false); err != nil {
		return nil, err
	}
	if opts.WaitBound < 0 {
		return nil, &StorageFailureError{Path: p, Op: "lock", Err: os.ErrInvalid}
	}
	if err := c.Err(); err != nil {
		return nil, err
	}
	return nil, &StorageFailureError{Path: p, Op: "lock", Err: errUnsupportedPlatform}
}

// MkdirAll creates p and any missing ancestor directories inside t.
func (t *OSTree) MkdirAll(c context.Context, p string) error { return t.err(c, p, true) }

// Remove unlinks a regular file, symbolic link, or empty directory at p without following links.
func (t *OSTree) Remove(c context.Context, p string) error { return t.err(c, p, false) }

// PutSymlink creates or atomically replaces a symbolic link at path pointing to target.
func (t *OSTree) PutSymlink(ctx context.Context, path, target string, _ bool) error {
	if _, err := admitSymlinkOp(ctx, path, target); err != nil {
		return err
	}
	return &StorageFailureError{Path: path, Op: "symlink", Err: errUnsupportedPlatform}
}

func lstatHostEntryIdentity(_ string) (EntryInfo, bool) {
	return EntryInfo{}, false
}

// LinkExternalRegularFile reports hard-linking as unavailable on unsupported build targets.
func (t *OSTree) LinkExternalRegularFile(
	ctx context.Context,
	_ string,
	dstRelPath string,
	_ bool, // createParents
	_ bool, // replace
	_ func(r io.Reader) error,
) (bool, error) {
	if _, err := admitTreeOp(ctx, dstRelPath, false); err != nil {
		return false, err
	}
	return false, nil
}

// Rename atomically moves an entry from srcPath to dstPath within t.
func (t *OSTree) Rename(ctx context.Context, srcPath, dstPath string, _ bool) error {
	if _, err := admitTreeOp(ctx, srcPath, false); err != nil {
		return err
	}
	if _, err := admitTreeOp(ctx, dstPath, false); err != nil {
		return err
	}
	return &StorageFailureError{Path: dstPath, Op: "renameat", Err: errUnsupportedPlatform}
}
