// Package filetree provides a confined relative-path filesystem abstraction
// ([Opener], [Reader], and [Tree]) with OS-directory ([OSTree]) and in-memory
// ([MemTree]) realizations, streaming atomic file addition and publication,
// identity-fenced lockfiles ([LockOptions], including companion <path>~pid.lock
// acquisition), top-level entry exclusion across intermediate relative symlink
// hops ([OSOptions.ExcludeTopLevelEntry]), deterministic cross-tree lock
// ordering ([CanonicalOrderKey]), entry-identity comparison, and domain-free
// storage error classification ([Classify]).
//
// On Unix platforms, [OSTree] traverses intermediate relative directory
// components with non-following openat descriptors so symlink escapes cannot
// cross the confined root, falling back to metadata inspection only to classify
// failure causes.
package filetree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"time"
	"unique"

	"github.com/greatliontech/git-go/lib/fsio"
)

const maxTreeUnwrapDepth = 64

type (
	// EntryKind classifies a confined filesystem directory entry.
	EntryKind uint8

	// WriteOptions configures regular-file creation and atomic publication on a [Tree].
	//
	// When ModTime is non-zero (`!ModTime.IsZero()`), the staging file's
	// modification time is set to ModTime before publication. When OwnerOnly is
	// true, group and world permission bits are stripped (`0600` regular, `0700`
	// when Executable, `0400`/`0500` when ReadOnly) regardless of any
	// shared-repository permission rule configured on [OSTree].
	WriteOptions struct {
		Executable, ReadOnly, OwnerOnly, CreateParents bool
		ModTime                                        time.Time
	}

	// LockOptions configures exclusive `<path>.lock` acquisition and commit on a
	// [Tree] via [Tree.LockFile]. Zero WaitBound performs a single non-waiting
	// acquisition attempt. When CompanionPID > 0, LockFile creates a best-effort
	// `<path>~pid.lock` diagnostics file containing `"pid <CompanionPID>\n"` and
	// removes any owned companion file prior to Commit rename or during Rollback.
	// When SentinelOnly is true, LockFile acquires `<path>.lock` purely as an
	// exclusion guard even when `<path>` is an existing directory, and
	// [FileLock.Commit] fails with [os.ErrInvalid] (release via [FileLock.Rollback]).
	LockOptions struct {
		WriteOptions
		WaitBound    time.Duration
		CompanionPID int
		SentinelOnly bool
	}

	// FileLock represents an active `<path>.lock` lease acquired via [Tree.LockFile].
	// Rollback is idempotent after either Commit or Rollback so callers may safely
	// `defer lk.Rollback()`.
	FileLock interface {
		io.Writer
		LockPath() string
		Sync() error
		Commit() error
		Rollback() error
	}

	// EntryInfo describes metadata and optional inode identity for a [Tree] entry.
	EntryInfo struct {
		Name, Path                       string
		Kind                             EntryKind
		Mode                             os.FileMode
		Executable, ReadOnly             bool
		Size, LinkCount, DeviceID, Inode uint64
		UID, GID                         uint32
		ModTime, ChangeTime              time.Time
		HasModTime, HasChangeTime        bool
		HasIdentity, HasOwner            bool
	}
)

const (
	// KindRegular identifies a regular file entry.
	KindRegular EntryKind = iota + 1
	// KindDirectory identifies a directory entry.
	KindDirectory
	// KindSymlink identifies a symbolic-link entry.
	KindSymlink
	// KindOther identifies a special non-regular, non-directory, non-symlink entry.
	KindOther
)

var errLockFenceBroken = errors.New("lock file identity changed")

// DefaultWriteOptions returns zero-value [WriteOptions].
func DefaultWriteOptions() WriteOptions { return WriteOptions{} }

// DefaultLockOptions returns zero-value [LockOptions].
func DefaultLockOptions() LockOptions { return LockOptions{} }

// IsHardlinked reports whether e is a regular file with LinkCount > 1.
func (e EntryInfo) IsHardlinked() bool { return e.Kind == KindRegular && e.LinkCount > 1 }

// SameFile reports whether a and b both carry valid device/inode identities
// targeting the same underlying file.
func SameFile(a, b EntryInfo) bool {
	return a.HasIdentity && b.HasIdentity && a.DeviceID == b.DeviceID && a.Inode == b.Inode
}

// String returns the human-readable name of k ("regular", "directory",
// "symlink", "other", or "unknown").
func (k EntryKind) String() string {
	if k >= KindRegular && k <= KindOther {
		return [...]string{"", "regular", "directory", "symlink", "other"}[k]
	}
	return "unknown"
}

// Opener opens a confined relative regular-file path for reading.
type Opener interface {
	Open(ctx context.Context, path string) (io.ReadCloser, error)
}

// OpenerFunc adapts an ordinary function to [Opener].
type OpenerFunc func(ctx context.Context, path string) (io.ReadCloser, error)

// Open invokes f(ctx, path), returning a [*StorageFailureError] when f is nil.
func (f OpenerFunc) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	if ctx == nil {
		panic("filetree: nil context.Context in Open is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, &StorageFailureError{
			Path: path,
			Op:   "open",
			Err:  errors.New("nil OpenerFunc"),
		}
	}
	return f(ctx, path)
}

// Reader provides confined read-only inspection of a relative-path tree.
type Reader interface {
	Opener
	Lstat(ctx context.Context, path string) (EntryInfo, error)
	ReadFile(ctx context.Context, path string) ([]byte, error)
	Readlink(ctx context.Context, path string) (string, error)
	ReadDir(ctx context.Context, path string) ([]EntryInfo, error)
}

// Tree is a confined relative-path filesystem tree.
//
// WriteStream is the streaming create-only counterpart to AddFile (failing with
// [ErrEntryExists] if path is already occupied), and PublishStream is the
// streaming atomic-replacement counterpart to PublishFile.
type Tree interface {
	Reader
	Close() error
	SetModTime(ctx context.Context, path string, modTime time.Time) (time.Time, error)
	AddFile(ctx context.Context, path string, data []byte, opts WriteOptions) error
	WriteStream(ctx context.Context, path string, r io.Reader, opts WriteOptions) error
	PublishFile(ctx context.Context, path string, data []byte, opts WriteOptions) error
	PublishStream(ctx context.Context, path string, r io.Reader, opts WriteOptions) error
	LockFile(ctx context.Context, path string, opts LockOptions) (FileLock, error)
	PutSymlink(ctx context.Context, path, target string, replace bool) error
	MkdirAll(ctx context.Context, path string) error
	Remove(ctx context.Context, path string) error
}

// Renamer is an optional single-method capability implemented by [OSTree] and
// [MemTree] for confined atomic file, symbolic-link, and directory renames.
type Renamer interface {
	Rename(ctx context.Context, srcPath, dstPath string, replace bool) error
}

// HostRooter is an optional capability implemented by OS-backed confined trees
// (such as [*OSTree]) that expose their absolute host root directory path.
type HostRooter interface {
	RootPath() string
}

// ExternalFileLinker is an optional capability implemented by OS-backed
// confined trees (such as [*OSTree]) that can atomically verify and hard-link
// an external regular file into the confined tree.
type ExternalFileLinker interface {
	LinkExternalRegularFile(
		ctx context.Context,
		srcHostPath string,
		dstRelPath string,
		createParents bool,
		replace bool,
		verifyFn func(io.Reader) error,
	) (linked bool, err error)
}

// TreeUnwrapper is implemented by [Opener], [Reader], or [Tree] decorators to
// preserve optional capabilities across wrapper chains via [UnwrapAs].
//
// Decorators that remap relative paths, restrict read/write authority, or
// enforce quotas or auditing MUST either omit TreeUnwrapper or implement
// [TreeCapabilityInterceptor] for path- or authority-sensitive capabilities
// ([HostRooter], [ExternalFileLinker], and [Renamer]) so callers discovering
// optional capabilities via [UnwrapAs] never bypass the decorator's policy.
type TreeUnwrapper interface {
	UnwrapTree() any
}

// TreeCapabilityInterceptor is optionally implemented alongside [TreeUnwrapper]
// by a decorator to supply decorated adapters for optional capabilities before
// [UnwrapAs] delegates to [TreeUnwrapper].
type TreeCapabilityInterceptor interface {
	InterceptedTreeCapabilities() []any
}

// ResolveHostRoot resolves the root of `r` to an absolute host directory path
// only when `r` unwraps to a [HostRooter] with an absolute `RootPath()` AND
// `r.Lstat(ctx, "")` reports a directory with inode identity (`HasIdentity`)
// matching a non-following host `Lstat` of `RootPath()` ([SameFile]).
//
// When `r` has no [HostRooter], lacks inode identity, returns a relative
// `RootPath()`, or is wrapped by a path-remapping decorator whose root entry
// differs from `RootPath()`, ResolveHostRoot returns `("", false, nil)`.
func ResolveHostRoot(ctx context.Context, r Reader) (string, bool, error) {
	if ctx == nil {
		panic("filetree: nil context.Context in ResolveHostRoot is misuse")
	}
	if r == nil {
		return "", false, nil
	}
	rooter, hasRoot := UnwrapAs[HostRooter](r)
	if !hasRoot || rooter == nil {
		return "", false, nil
	}
	root := rooter.RootPath()
	if root == "" || !filepath.IsAbs(root) {
		return "", false, nil
	}
	treeRoot, err := r.Lstat(ctx, "")
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", false, err
		}
		return "", false, nil
	}
	if treeRoot.Kind != KindDirectory || !treeRoot.HasIdentity {
		return "", false, nil
	}
	hostRoot, ok := lstatHostEntryIdentity(root)
	if !ok || hostRoot.Kind != KindDirectory || !SameFile(treeRoot, hostRoot) {
		return "", false, nil
	}
	return root, true, nil
}

// ResolveHostRegularFile resolves `relPath` inside `r` to an absolute host
// regular-file path only when `relPath` is a valid confined relative path, `r`
// unwraps to a [HostRooter] with an absolute `RootPath()`, AND
// `r.Lstat(ctx, relPath)` reports a regular file with inode identity
// (`HasIdentity`) matching a non-following host `Lstat` of
// `<RootPath()>/<relPath>` ([SameFile] and equal byte `Size`).
//
// When `r` has no [HostRooter], lacks inode identity (such as [*MemTree]), or
// is wrapped by a path-remapping decorator whose `Lstat` resolves to a
// different entry than `<RootPath()>/<relPath>`, ResolveHostRegularFile returns
// `("", false, nil)` so callers fall back to confined streaming I/O.
func ResolveHostRegularFile(ctx context.Context, r Reader, relPath string) (string, bool, error) {
	if ctx == nil {
		panic("filetree: nil context.Context in ResolveHostRegularFile is misuse")
	}
	if _, err := ValidatePath(relPath, false); err != nil {
		return "", false, err
	}
	if r == nil {
		return "", false, nil
	}
	rooter, hasRoot := UnwrapAs[HostRooter](r)
	if !hasRoot || rooter == nil {
		return "", false, nil
	}
	root := rooter.RootPath()
	if root == "" || !filepath.IsAbs(root) {
		return "", false, nil
	}
	treeInfo, err := r.Lstat(ctx, relPath)
	if err != nil {
		return "", false, err
	}
	if treeInfo.Kind != KindRegular || !treeInfo.HasIdentity {
		return "", false, nil
	}
	absPath := filepath.Join(root, filepath.FromSlash(relPath))
	hostInfo, ok := lstatHostEntryIdentity(absPath)
	if !ok || hostInfo.Kind != KindRegular || hostInfo.Size != treeInfo.Size || !SameFile(treeInfo, hostInfo) {
		return "", false, nil
	}
	return absPath, true, nil
}

// UnwrapAs traverses [TreeCapabilityInterceptor] and [TreeUnwrapper] chains up
// to a bounded depth and returns the first layer implementing T.
func UnwrapAs[T any](t any) (T, bool) {
	var zero T
	cur := t
	for depth := 0; cur != nil && depth <= maxTreeUnwrapDepth; depth++ {
		if matched, ok := cur.(T); ok {
			return matched, true
		}
		if ic, ok := cur.(TreeCapabilityInterceptor); ok {
			for _, capVal := range ic.InterceptedTreeCapabilities() {
				if capVal == nil {
					continue
				}
				if matched, ok := capVal.(T); ok {
					return matched, true
				}
			}
		}
		u, ok := cur.(TreeUnwrapper)
		if !ok {
			return zero, false
		}
		next := u.UnwrapTree()
		if next == nil {
			return zero, false
		}
		if reflect.ValueOf(cur).Comparable() && reflect.ValueOf(next).Comparable() && cur == next {
			return zero, false
		}
		cur = next
	}
	return zero, false
}

func waitLockStep(ctx context.Context, start time.Time, waitBound time.Duration, backoff *time.Duration) (bool, error) {
	if waitBound <= 0 {
		return false, nil
	}
	cur := time.Duration(0)
	if backoff != nil {
		cur = *backoff
	}
	next, ok, err := fsio.WaitBackoffStep(ctx, start.Add(waitBound), cur, 25*time.Millisecond)
	if backoff != nil && ok {
		*backoff = next
	}
	return ok, err
}

type (
	treeOrderIdentityKey struct {
		tree Tree
	}

	comparableTreeOrderEntry struct {
		id   uint64
		refs int64
	}
)

var (
	comparableTreeOrderMu   sync.Mutex
	nextComparableTreeOrder uint64
	comparableTreeOrderKeys = make(map[unique.Handle[treeOrderIdentityKey]]*comparableTreeOrderEntry)
)

func acquireComparableTreeOrderKey(h unique.Handle[treeOrderIdentityKey]) uint64 {
	comparableTreeOrderMu.Lock()
	defer comparableTreeOrderMu.Unlock()
	if ent, ok := comparableTreeOrderKeys[h]; ok {
		ent.refs++
		return ent.id
	}
	nextComparableTreeOrder++
	id := nextComparableTreeOrder
	comparableTreeOrderKeys[h] = &comparableTreeOrderEntry{id: id, refs: 1}
	return id
}

func releaseComparableTreeOrderKey(h unique.Handle[treeOrderIdentityKey]) {
	comparableTreeOrderMu.Lock()
	defer comparableTreeOrderMu.Unlock()
	ent, ok := comparableTreeOrderKeys[h]
	if !ok {
		return
	}
	ent.refs--
	if ent.refs <= 0 {
		delete(comparableTreeOrderKeys, h)
	}
}

// CanonicalOrderKey derives a deterministic, process-stable lock-ordering key
// for tree scoped to the lifetime of owner. Equal pointer-backed or comparable
// value-backed [Tree] handles yield identical keys without leaking global
// registry entries after owner becomes unreachable. Passing a nil owner or a
// pointer to a zero-sized struct panics as caller misuse.
func CanonicalOrderKey[Owner any](tree Tree, owner *Owner) string {
	if owner == nil || reflect.TypeFor[Owner]().Size() == 0 {
		panic("filetree: CanonicalOrderKey requires a non-nil pointer to a non-zero-sized owner")
	}
	if tree == nil {
		return fmt.Sprintf("tree-nil:%p", owner)
	}
	rv := reflect.ValueOf(tree)
	if rv.Kind() == reflect.Pointer && !rv.IsNil() && rv.Elem().Type().Size() > 0 {
		return fmt.Sprintf("tree-ptr:%#x", rv.Pointer())
	}
	if rv.Comparable() {
		h := unique.Make(treeOrderIdentityKey{tree: tree})
		id := acquireComparableTreeOrderKey(h)
		runtime.AddCleanup(owner, releaseComparableTreeOrderKey, h)
		return fmt.Sprintf("tree-val:%016x", id)
	}
	return fmt.Sprintf("tree-sh:%p", owner)
}
