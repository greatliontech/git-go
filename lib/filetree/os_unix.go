//go:build unix

package filetree

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/greatliontech/git-go/lib/fsio"
)

// OSTree implements [Tree], [Renamer], [HostRooter], and [ExternalFileLinker]
// over a descriptor-confined Unix root directory.
type OSTree struct {
	rootPath               string
	mu                     sync.Mutex
	closeCond              *sync.Cond
	rootFD                 int
	activeCalls            int
	closed                 bool
	perm                   fsio.SharedPerm
	excludeTop             string
	caseInsensitiveExclude bool
	onLockContended        func()
	closeOnce              sync.Once
	closeErr               error
}

var (
	_ Opener             = (*OSTree)(nil)
	_ Reader             = (*OSTree)(nil)
	_ Tree               = (*OSTree)(nil)
	_ Renamer            = (*OSTree)(nil)
	_ HostRooter         = (*OSTree)(nil)
	_ ExternalFileLinker = (*OSTree)(nil)
)

// OpenOS opens an OS-backed confined [OSTree] rooted at rootDir.
func OpenOS(rootDir string, opts OSOptions) (*OSTree, error) {
	if err := prepareOSRoot(rootDir, opts); err != nil {
		return nil, err
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, &StorageFailureError{Path: rootDir, Op: "abs-root", Err: err}
	}
	fd, err := unix.Openat(unix.AT_FDCWD, absRoot, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &StorageFailureError{Path: absRoot, Op: "open-root", Err: err}
	}
	tr := &OSTree{
		rootPath:               absRoot,
		rootFD:                 fd,
		perm:                   opts.Perm,
		excludeTop:             opts.ExcludeTopLevelEntry,
		caseInsensitiveExclude: opts.CaseInsensitiveExclude,
	}
	tr.closeCond = sync.NewCond(&tr.mu)
	return tr, nil
}

func (t *OSTree) enterRoot(path, op string) (int, error) {
	if t == nil {
		return -1, &StorageFailureError{Path: path, Op: op, Err: os.ErrClosed}
	}
	t.mu.Lock()
	if t.closed || t.closeCond == nil || t.rootFD < 0 {
		t.mu.Unlock()
		return -1, &StorageFailureError{Path: path, Op: op, Err: os.ErrClosed}
	}
	fd := t.rootFD
	t.activeCalls++
	t.mu.Unlock()
	return fd, nil
}

func (t *OSTree) leaveRoot() {
	t.mu.Lock()
	t.activeCalls--
	if t.activeCalls == 0 && t.closeCond != nil {
		t.closeCond.Broadcast()
	}
	t.mu.Unlock()
}

func (t *OSTree) isExcludedTopLevel(name string) bool {
	if t == nil {
		return false
	}
	return isExcludedTopLevelName(name, t.excludeTop, t.caseInsensitiveExclude)
}

// RootPath returns the cleaned absolute host directory path opened by [OpenOS].
func (t *OSTree) RootPath() string { return t.rootPath }

// Close releases the underlying OS root directory descriptor.
func (t *OSTree) Close() error {
	if t == nil {
		return nil
	}
	t.closeOnce.Do(func() {
		t.mu.Lock()
		if t.closeCond == nil {
			t.closed = true
			t.rootFD = -1
			t.mu.Unlock()
			return
		}
		t.closed = true
		for t.activeCalls > 0 {
			t.closeCond.Wait()
		}
		fd := t.rootFD
		t.rootFD = -1
		t.mu.Unlock()
		if fd >= 0 {
			t.closeErr = unix.Close(fd)
		}
	})
	return t.closeErr
}

func readlinkAt(dirfd int, path string) (string, error) {
	for sz := 256; ; sz *= 2 {
		buf := make([]byte, sz)
		if n, err := unix.Readlinkat(dirfd, path, buf); err != nil || n < sz {
			return string(buf[:max(0, n)]), err
		}
	}
}

func syncParentOrOutcome(parentFD int, path string) error {
	if dErr := fsio.SyncDirFD(parentFD); dErr != nil {
		return &OutcomeUnknownError{Path: path, RenameCompleted: true, Err: dErr}
	}
	return nil
}

func isSymlinkLoopOrNoFollowErr(err error) bool {
	return fsio.IsSymlinkLoop(err) || fsio.IsTooManyLinks(err)
}

func mapEntryErr(path, op string, err error) error {
	if err == nil {
		return nil
	} else if isSymlinkLoopOrNoFollowErr(err) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EISDIR) || errors.Is(err, unix.EINVAL) {
		return &NoEntryError{Path: path, Reason: err.Error()}
	}
	return &StorageFailureError{Path: path, Op: op, Err: err}
}

func fstatatEntry(dirFD int, name, path string) (st unix.Stat_t, err error) {
	return st, mapEntryErr(path, "fstatat", unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW))
}

var errStagingFenceBroken = errors.New("staging file inode identity changed")

func mapStagingFenceErr(err error) error {
	if errors.Is(err, fsio.ErrBrokenFence) {
		return errStagingFenceBroken
	}
	return err
}

func verifyDirEntryIdentity(dirFD int, name string, dev, ino uint64) error {
	return mapStagingFenceErr(fsio.VerifyDirEntryIdentity(dirFD, name, dev, ino))
}

func setStagedFileModTimeAtParent(parentFD int, tmpName string, dev, ino uint64, modTime time.Time) error {
	return mapStagingFenceErr(fsio.SetStagedFileModTimeAtParent(parentFD, tmpName, dev, ino, modTime))
}

func setStagedFileModTime(parentFD int, tmpName string, tmpFile *os.File, dev, ino uint64, modTime time.Time) error {
	return mapStagingFenceErr(fsio.SetStagedFileModTime(parentFD, tmpName, tmpFile, dev, ino, modTime))
}

func (t *OSTree) unlinkOwnedStaging(dirFD int, name, fullPath string, openFile *os.File, dev, ino uint64) error {
	closeErr, uErr := fsio.UnlinkOwnedAt(dirFD, name, openFile, dev, ino)
	if uErr != nil {
		return &StorageFailureError{Path: fullPath, Op: "unlink-staging", CleanupErr: uErr}
	}
	if closeErr != nil {
		return &StorageFailureError{Path: fullPath, Op: "close-staging", CleanupErr: closeErr}
	}
	return nil
}

func (t *OSTree) statToEntryInfo(name, fullPath string, st *unix.Stat_t) EntryInfo {
	mode, kind := os.FileMode(st.Mode&0o777), KindOther
	for _, b := range []struct {
		raw  uint32
		mode os.FileMode
	}{{unix.S_ISGID, os.ModeSetgid}, {unix.S_ISUID, os.ModeSetuid}, {unix.S_ISVTX, os.ModeSticky}} {
		if uint32(st.Mode)&b.raw != 0 {
			mode |= b.mode
		}
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		kind = KindRegular
	case unix.S_IFDIR:
		kind, mode = KindDirectory, mode|os.ModeDir
	case unix.S_IFLNK:
		kind, mode = KindSymlink, mode|os.ModeSymlink
	}
	sec, nsec := st.Mtim.Unix()
	csec, cnsec := st.Ctim.Unix()
	return EntryInfo{
		Name: name, Path: fullPath, Kind: kind, Mode: mode,
		Executable: kind == KindRegular && st.Mode&0o100 != 0, ReadOnly: kind == KindRegular && st.Mode&0o222 == 0,
		Size: uint64(max(int64(0), st.Size)), ModTime: time.Unix(sec, nsec), ChangeTime: time.Unix(csec, cnsec),
		HasModTime: true, HasChangeTime: true,
		LinkCount: uint64(st.Nlink), DeviceID: uint64(st.Dev), Inode: uint64(st.Ino), HasIdentity: true,
		UID: st.Uid, GID: st.Gid, HasOwner: true,
	}
}

func closeUnixFD(fd int) { _ = unix.Close(fd) }

func (t *OSTree) withReadParent(ctx context.Context, path string, allowRoot bool, fn func(parentFD int, base string) error) error {
	if err := admitReadPath(ctx, path, allowRoot); err != nil {
		return err
	}
	rootFD, err := t.enterRoot(path, "read")
	if err != nil {
		return err
	}
	defer t.leaveRoot()
	var excludeFn func(string) bool
	if t.excludeTop != "" {
		excludeFn = t.isExcludedTopLevel
	}
	return walkReadParentPath(path, rootFD, closeUnixFD, excludeFn, func(curFD int, comp string) (int, string, bool, error) {
		nextFD, oErr := unix.Openat(curFD, comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if oErr == nil {
			return nextFD, "", false, nil
		}
		st, stErr := fstatatEntry(curFD, comp, path)
		if stErr != nil {
			return -1, "", false, stErr
		} else if (st.Mode & unix.S_IFMT) == unix.S_IFLNK {
			target, rErr := readlinkAt(curFD, comp)
			return -1, target, true, mapEntryErr(path, "readlinkat", rErr)
		} else if (st.Mode & unix.S_IFMT) == unix.S_IFDIR {
			if isSymlinkLoopOrNoFollowErr(oErr) {
				return -1, "", false, &OutsideRootError{Path: path, Reason: "concurrent symlink replacement"}
			}
			return -1, "", false, mapEntryErr(path, "openat-dir", oErr)
		}
		return -1, "", false, &NoEntryError{Path: path, Reason: "leading component is not a directory"}
	}, fn)
}

func (t *OSTree) openOrCreateDir(parentFD int, comp, origPath string, create, isFinal bool) (int, bool, error) {
	created := false
	if create {
		if err := unix.Mkdirat(parentFD, comp, 0o777); err == nil {
			created = true
		} else if !errors.Is(err, unix.EEXIST) {
			return -1, false, &StorageFailureError{Path: origPath, Op: "mkdirat", Err: err}
		}
	}
	dirFD, oErr := unix.Openat(parentFD, comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if oErr != nil {
		if errors.Is(oErr, unix.ENOENT) {
			return -1, false, &NoEntryError{Path: origPath, Reason: "missing parent directory"}
		}
		var st unix.Stat_t
		isLink := isSymlinkLoopOrNoFollowErr(oErr) || (unix.Fstatat(parentFD, comp, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && (st.Mode&unix.S_IFMT) == unix.S_IFLNK)
		if !isFinal && isLink {
			return -1, false, &OutsideRootError{Path: origPath, Reason: "leading component is a symbolic link"}
		} else if isLink || errors.Is(oErr, unix.ENOTDIR) {
			if isFinal {
				return -1, false, &EntryExistsError{Path: origPath}
			}
			return -1, false, &NoEntryError{Path: origPath, Reason: "leading component is not a directory"}
		}
		return -1, false, &StorageFailureError{Path: origPath, Op: "openat-dir", Err: oErr}
	}
	if created && !t.perm.IsUmask() {
		if err := fsio.ChmodCreatedDirFD(dirFD, t.perm); err != nil {
			_ = unix.Close(dirFD)
			return -1, false, &StorageFailureError{Path: origPath, Op: "fchmod-dir", Err: err}
		}
	}
	if isFinal {
		_ = unix.Close(dirFD)
		return -1, created, nil
	}
	return dirFD, created, nil
}

func (t *OSTree) withWriteParent(ctx context.Context, path string, allowRoot, createParents bool, fn func(parentFD int, base string) error) error {
	parts, err := admitTreeOp(ctx, path, allowRoot)
	if err != nil || len(parts) == 0 {
		return err
	}
	return t.withWriteParentParts(path, parts, createParents, fn)
}

func (t *OSTree) withWriteParentParts(path string, parts []string, createParents bool, fn func(parentFD int, base string) error) error {
	if len(parts) > 0 && t.isExcludedTopLevel(parts[0]) {
		return &OutsideRootError{Path: path, Reason: "top-level entry is excluded"}
	}
	rootFD, err := t.enterRoot(path, "write")
	if err != nil {
		return err
	}
	defer t.leaveRoot()
	curFD := rootFD
	defer func() {
		if curFD != rootFD {
			_ = unix.Close(curFD)
		}
	}()
	for _, comp := range parts[:len(parts)-1] {
		nextFD, created, oErr := t.openOrCreateDir(curFD, comp, path, createParents, false)
		if oErr != nil {
			return oErr
		}
		if created {
			if sErr := fsio.SyncDirFD(curFD); sErr != nil {
				_ = unix.Close(nextFD)
				return &StorageFailureError{Path: path, Op: "fsync-parent-dir", Err: sErr}
			}
		}
		if curFD != rootFD {
			_ = unix.Close(curFD)
		}
		curFD = nextFD
	}
	return fn(curFD, parts[len(parts)-1])
}

// Lstat inspects the entry at path without following a final symbolic link.
func (t *OSTree) Lstat(ctx context.Context, path string) (info EntryInfo, err error) {
	return info, t.withReadParent(ctx, path, true, func(parentFD int, base string) error {
		st, stErr := fstatatEntry(parentFD, cmp.Or(base, "."), path)
		info = t.statToEntryInfo(base, path, &st)
		return stErr
	})
}

func (t *OSTree) openRegularWithSize(ctx context.Context, path string) (f *os.File, size int64, err error) {
	return f, size, t.withReadParent(ctx, path, false, func(parentFD int, base string) error {
		fd, oErr := unix.Openat(parentFD, base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if oErr != nil {
			return mapEntryErr(path, "openat", oErr)
		}
		var st unix.Stat_t
		if stErr := unix.Fstat(fd, &st); stErr != nil {
			_ = unix.Close(fd)
			return &StorageFailureError{Path: path, Op: "fstat", Err: stErr}
		} else if (st.Mode & unix.S_IFMT) != unix.S_IFREG {
			_ = unix.Close(fd)
			return &NoEntryError{Path: path, Reason: "entry is not a regular file"}
		}
		f = os.NewFile(uintptr(fd), path)
		size = max(int64(0), st.Size)
		return nil
	})
}

// Open opens the regular file at path for reading without following a final symbolic link.
func (t *OSTree) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	f, _, err := t.openRegularWithSize(ctx, path)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// ReadFile reads and returns the complete byte content of the regular file at path.
func (t *OSTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	f, size, err := t.openRegularWithSize(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := fsio.ReadAllSized(f, size)
	return data, mapEntryErr(path, "read", err)
}

// Readlink returns the symbolic-link target string of path without following it.
func (t *OSTree) Readlink(ctx context.Context, path string) (target string, err error) {
	return target, t.withReadParent(ctx, path, false, func(parentFD int, base string) (rErr error) {
		target, rErr = readlinkAt(parentFD, base)
		return mapEntryErr(path, "readlinkat", rErr)
	})
}

// ReadDir lists the direct children of path sorted in ascending byte order of entry name.
func (t *OSTree) ReadDir(ctx context.Context, path string) (out []EntryInfo, err error) {
	return out, t.withReadParent(ctx, path, true, func(parentFD int, base string) error {
		name, flags := base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC
		if base == "" {
			name, flags = ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC
		}
		dirFD, oErr := unix.Openat(parentFD, name, flags, 0)
		if oErr != nil {
			return mapEntryErr(path, "openat-readdir", oErr)
		}
		dirFile := os.NewFile(uintptr(dirFD), path)
		defer func() { _ = dirFile.Close() }()
		names, rErr := dirFile.Readdirnames(-1)
		if rErr != nil {
			return &StorageFailureError{Path: path, Op: "readdirnames", Err: rErr}
		}
		slices.Sort(names)
		isRootDir := base == "" || sameDirFDUnix(dirFD, t.rootFD)
		out = make([]EntryInfo, 0, len(names))
		for _, n := range names {
			if isRootDir && t.isExcludedTopLevel(n) {
				continue
			}
			var st unix.Stat_t
			if stErr := unix.Fstatat(dirFD, n, &st, unix.AT_SYMLINK_NOFOLLOW); stErr == nil {
				out = append(out, t.statToEntryInfo(n, joinRelPath(path, n), &st))
			} else if !errors.Is(stErr, unix.ENOENT) {
				return &StorageFailureError{Path: path, Op: "fstatat-entry", Err: stErr}
			}
		}
		return nil
	})
}

func mapSetModTimeErr(path string, err error) error {
	if err == nil {
		return nil
	}
	if isSymlinkLoopOrNoFollowErr(err) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EISDIR) {
		return &NoEntryError{Path: path, Reason: err.Error()}
	}
	return &StorageFailureError{Path: path, Op: "utimensat", Err: err}
}

// SetModTime updates the modification time of the regular file at path (including read-only files).
func (t *OSTree) SetModTime(ctx context.Context, path string, modTime time.Time) (out time.Time, err error) {
	return out, t.withWriteParent(ctx, path, false, false, func(parentFD int, base string) error {
		if st, stErr := fstatatEntry(parentFD, base, path); stErr != nil {
			return stErr
		} else if (st.Mode & unix.S_IFMT) != unix.S_IFREG {
			return &NoEntryError{Path: path, Reason: "entry is not a regular file"}
		}
		ts := unix.Timespec{Sec: modTime.Unix(), Nsec: int64(modTime.Nanosecond())}
		if uErr := unix.UtimesNanoAt(parentFD, base, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW); uErr != nil {
			return mapSetModTimeErr(path, uErr)
		}
		fd, oErr := unix.Openat(parentFD, base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if oErr != nil {
			return &OutcomeUnknownError{Path: path, RenameCompleted: true, Err: oErr}
		}
		f := os.NewFile(uintptr(fd), path)
		if sErr := errors.Join(fsio.SyncReadOnlyFile(f), f.Close()); sErr != nil {
			return &OutcomeUnknownError{Path: path, RenameCompleted: true, Err: sErr}
		}
		out = modTime
		return nil
	})
}

func (t *OSTree) stageAndCommit(ctx context.Context, path string, parts []string, symlinkTarget string, r io.Reader, opts WriteOptions, replace bool) error {
	return t.withWriteParentParts(path, parts, opts.CreateParents, func(parentFD int, base string) error {
		var existSt unix.Stat_t
		if unix.Fstatat(parentFD, base, &existSt, unix.AT_SYMLINK_NOFOLLOW) == nil && (!replace || (existSt.Mode&unix.S_IFMT) == unix.S_IFDIR) {
			return &EntryExistsError{Path: path}
		}
		if symlinkTarget != "" && !replace {
			if sErr := unix.Symlinkat(symlinkTarget, parentFD, base); errors.Is(sErr, unix.EEXIST) {
				return &EntryExistsError{Path: path}
			} else if sErr != nil {
				return &StorageFailureError{Path: path, Op: "symlinkat", Err: sErr}
			}
			return syncParentOrOutcome(parentFD, path)
		}
		prefix, renameOp := ".tmp_ft", "renameat"
		if symlinkTarget != "" {
			prefix, renameOp = ".tmp_sym", "renameat-symlink"
		}
		for range 64 {
			var rnd [8]byte
			if _, rErr := rand.Read(rnd[:]); rErr != nil {
				return &StorageFailureError{Path: path, Op: "rand-temp", Err: rErr}
			}
			tmpName := prefix + "_" + hex.EncodeToString(rnd[:])
			var tmpFile *os.File
			var openPerm uint32
			if symlinkTarget != "" {
				if sErr := unix.Symlinkat(symlinkTarget, parentFD, tmpName); errors.Is(sErr, unix.EEXIST) {
					continue
				} else if sErr != nil {
					return &StorageFailureError{Path: path, Op: "symlinkat-staging", Err: sErr}
				}
			} else {
				openPerm = 0o666
				if opts.OwnerOnly {
					openPerm = 0o600
				}
				if opts.Executable {
					if opts.OwnerOnly {
						openPerm = 0o700
					} else {
						openPerm = 0o777
					}
				}
				if opts.ReadOnly {
					openPerm &^= 0o222
				}
				fd, oErr := unix.Openat(parentFD, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, openPerm)
				if errors.Is(oErr, unix.EEXIST) {
					continue
				} else if oErr != nil {
					return &StorageFailureError{Path: path, Op: "openat-staging", Err: oErr}
				}
				tmpFile = os.NewFile(uintptr(fd), tmpName)
			}
			var st unix.Stat_t
			if stErr := unix.Fstatat(parentFD, tmpName, &st, unix.AT_SYMLINK_NOFOLLOW); stErr != nil {
				if tmpFile != nil {
					_ = tmpFile.Close()
				}
				_ = unix.Unlinkat(parentFD, tmpName, 0)
				return &StorageFailureError{Path: path, Op: "fstatat-staging", Err: stErr}
			}
			dev, ino := uint64(st.Dev), uint64(st.Ino)
			cleanup := func() error { return t.unlinkOwnedStaging(parentFD, tmpName, path, tmpFile, dev, ino) }
			fail := func(op string, err error) error {
				return combinePriorAndCleanup(path, &StorageFailureError{Path: path, Op: op, Err: err}, cleanup())
			}
			if tmpFile != nil {
				if _, wErr := copyStagingStream(tmpFile, r); wErr != nil {
					return fail("write-staging", wErr)
				}
				if opts.OwnerOnly {
					m := os.FileMode(openPerm)
					if m != os.FileMode(st.Mode&0o777) {
						if chErr := tmpFile.Chmod(m); chErr != nil {
							return fail("chmod-staging", chErr)
						}
					}
				} else if !t.perm.IsUmask() {
					m := fsio.CalcSharedPerm(t.perm, os.FileMode(st.Mode&0o777), false).Perm()
					if opts.ReadOnly {
						m &^= 0o222
					}
					if m != os.FileMode(st.Mode&0o777) {
						if chErr := tmpFile.Chmod(m); chErr != nil {
							return fail("chmod-staging", chErr)
						}
					}
				}
				if !opts.ModTime.IsZero() {
					if mErr := setStagedFileModTime(parentFD, tmpName, tmpFile, dev, ino, opts.ModTime); mErr != nil {
						return fail("utimes-staging", mErr)
					}
				}
				if sErr := tmpFile.Sync(); sErr != nil {
					return fail("fsync-staging", sErr)
				}
			}
			if err := ctx.Err(); err != nil {
				return combinePriorAndCleanup(path, err, cleanup())
			}
			if fErr := verifyDirEntryIdentity(parentFD, tmpName, dev, ino); fErr != nil {
				return fail("verify-staging-fence", fErr)
			}
			var pubErr error
			if !replace {
				pubErr, renameOp = unix.Linkat(parentFD, tmpName, parentFD, base, 0), "linkat"
			} else {
				pubErr = unix.Renameat(parentFD, tmpName, parentFD, base)
			}
			if pubErr != nil {
				if errors.Is(pubErr, unix.EEXIST) || errors.Is(pubErr, os.ErrExist) || errors.Is(pubErr, unix.EISDIR) || errors.Is(pubErr, unix.ENOTEMPTY) {
					return combinePriorAndCleanup(path, &EntryExistsError{Path: path}, cleanup())
				}
				return fail(renameOp, pubErr)
			}
			var cErr error
			if !replace {
				cErr = cleanup()
			} else if tmpFile != nil {
				_ = tmpFile.Close()
			}
			dErr := fsio.SyncDirFD(parentFD)
			if dErr != nil || cErr != nil {
				var cUnderlying error
				if sf, ok := cErr.(*StorageFailureError); ok {
					cUnderlying = cmp.Or(sf.CleanupErr, sf.Err)
				} else {
					cUnderlying = cErr
				}
				return &OutcomeUnknownError{Path: path, RenameCompleted: true, Err: dErr, CleanupErr: cUnderlying}
			}
			return nil
		}
		return &StorageFailureError{Path: path, Op: renameOp, Err: os.ErrExist}
	})
}

func (t *OSTree) writeFileStream(ctx context.Context, path string, r io.Reader, opts WriteOptions, replace bool) error {
	parts, err := admitStreamOp(ctx, path, r)
	if err != nil {
		return err
	}
	return t.stageAndCommit(ctx, path, parts, "", r, opts, replace)
}

// AddFile creates path exclusively and writes data atomically.
func (t *OSTree) AddFile(ctx context.Context, path string, data []byte, opts WriteOptions) error {
	return t.writeFileStream(ctx, path, bytes.NewReader(data), opts, false)
}

// WriteStream creates path exclusively and streams r atomically.
func (t *OSTree) WriteStream(ctx context.Context, path string, r io.Reader, opts WriteOptions) error {
	return t.writeFileStream(ctx, path, r, opts, false)
}

// PublishFile writes data and atomically replaces or creates path.
func (t *OSTree) PublishFile(ctx context.Context, path string, data []byte, opts WriteOptions) error {
	return t.writeFileStream(ctx, path, bytes.NewReader(data), opts, true)
}

// PublishStream streams r and atomically replaces or creates path.
func (t *OSTree) PublishStream(ctx context.Context, path string, r io.Reader, opts WriteOptions) error {
	return t.writeFileStream(ctx, path, r, opts, true)
}

type osFileLock struct {
	tree             *OSTree
	parentFD         int
	base             string
	lockBase         string
	compBase         string
	targetPath       string
	lockPath         string
	file             *os.File
	dev, ino         uint64
	compDev, compIno uint64
	hasComp          bool
	initMode         uint32
	opts             WriteOptions
	sentinelOnly     bool

	mu         sync.Mutex
	committed  bool
	rolledBack bool
}

func (l *osFileLock) LockPath() string { return l.lockPath }

func (l *osFileLock) closeParentLocked() {
	if l.parentFD >= 0 {
		_ = unix.Close(l.parentFD)
		l.parentFD = -1
	}
}

func (l *osFileLock) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed || l.rolledBack || l.file == nil {
		return 0, &StorageFailureError{Path: l.lockPath, Op: "write-lock", Err: os.ErrClosed}
	}
	n, err := l.file.Write(p)
	if err != nil {
		return n, &StorageFailureError{Path: l.lockPath, Op: "write-lock", Err: err}
	}
	return n, nil
}

func (l *osFileLock) Sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed || l.rolledBack || l.file == nil {
		return &StorageFailureError{Path: l.lockPath, Op: "sync-lock", Err: os.ErrClosed}
	}
	if err := l.file.Sync(); err != nil {
		return &StorageFailureError{Path: l.lockPath, Op: "fsync-lock", Err: err}
	}
	return nil
}

func (l *osFileLock) cleanupCompanionLocked() error {
	if !l.hasComp || l.parentFD < 0 {
		l.hasComp = false
		return nil
	}
	compBase, dev, ino := l.compBase, l.compDev, l.compIno
	l.hasComp = false
	_, uErr := fsio.UnlinkOwnedAt(l.parentFD, compBase, nil, dev, ino)
	return uErr
}

func (l *osFileLock) cleanupOwnedLockLocked() error {
	var cErr error
	if l.file != nil {
		cErr = l.file.Close()
		l.file = nil
	}
	if l.parentFD >= 0 {
		if compErr := l.cleanupCompanionLocked(); compErr != nil {
			cErr = errors.Join(cErr, compErr)
		}
		if fErr := verifyDirEntryIdentity(l.parentFD, l.lockBase, l.dev, l.ino); fErr == nil {
			if uErr := unix.Unlinkat(l.parentFD, l.lockBase, 0); uErr != nil && !errors.Is(uErr, unix.ENOENT) {
				cErr = errors.Join(cErr, uErr)
			}
		} else if !errors.Is(fErr, unix.ENOENT) && !errors.Is(fErr, errStagingFenceBroken) {
			cErr = errors.Join(cErr, fErr)
		}
		l.closeParentLocked()
	}
	return cErr
}

func (l *osFileLock) Commit() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed || l.rolledBack || l.file == nil {
		return &StorageFailureError{Path: l.targetPath, Op: "commit-lock", Err: os.ErrClosed}
	}
	fail := func(op string, err error) error {
		cErr := l.cleanupOwnedLockLocked()
		l.rolledBack = true
		return combinePriorAndCleanup(l.targetPath, &StorageFailureError{Path: l.targetPath, Op: op, Err: err}, cErr)
	}
	if l.sentinelOnly {
		return fail("commit-lock", os.ErrInvalid)
	}

	targetMode := os.FileMode(l.initMode & 0o777)
	if l.opts.OwnerOnly {
		targetMode = 0o600
		if l.opts.Executable {
			targetMode = 0o700
		}
		if l.opts.ReadOnly {
			targetMode &^= 0o222
		}
	} else if !l.tree.perm.IsUmask() {
		targetMode = fsio.CalcSharedPerm(l.tree.perm, targetMode, false).Perm()
		if l.opts.ReadOnly {
			targetMode &^= 0o222
		}
	} else if l.opts.ReadOnly {
		targetMode &^= 0o222
	}
	if targetMode != os.FileMode(l.initMode&0o777) {
		if chErr := l.file.Chmod(targetMode); chErr != nil {
			return fail("chmod-lock", chErr)
		}
	}
	if !l.opts.ModTime.IsZero() {
		if mErr := setStagedFileModTime(l.parentFD, l.lockBase, l.file, l.dev, l.ino, l.opts.ModTime); mErr != nil {
			return fail("utimes-lock", mErr)
		}
	}
	if sErr := l.file.Sync(); sErr != nil {
		return fail("fsync-lock", sErr)
	}
	if cErr := l.file.Close(); cErr != nil {
		l.file = nil
		return fail("close-lock", cErr)
	}
	l.file = nil
	if fErr := verifyDirEntryIdentity(l.parentFD, l.lockBase, l.dev, l.ino); fErr != nil {
		compErr := l.cleanupCompanionLocked()
		l.closeParentLocked()
		l.rolledBack = true
		return combinePriorAndCleanup(l.lockPath, &StorageFailureError{Path: l.lockPath, Op: "verify-lock-fence", Err: fErr}, compErr)
	}
	if compErr := l.cleanupCompanionLocked(); compErr != nil {
		return fail("cleanup-companion", compErr)
	}
	if rErr := unix.Renameat(l.parentFD, l.lockBase, l.parentFD, l.base); rErr != nil {
		cErr := l.cleanupOwnedLockLocked()
		l.rolledBack = true
		if errors.Is(rErr, unix.EEXIST) || errors.Is(rErr, os.ErrExist) || errors.Is(rErr, unix.EISDIR) || errors.Is(rErr, unix.ENOTEMPTY) {
			return combinePriorAndCleanup(l.targetPath, &EntryExistsError{Path: l.targetPath}, cErr)
		}
		return combinePriorAndCleanup(l.targetPath, &StorageFailureError{Path: l.targetPath, Op: "renameat-lock", Err: rErr}, cErr)
	}
	dErr := fsio.SyncDirFD(l.parentFD)
	l.closeParentLocked()
	l.committed = true
	if dErr != nil {
		return &OutcomeUnknownError{Path: l.targetPath, RenameCompleted: true, Err: dErr}
	}
	return nil
}

func createCompanionPIDUnix(parentFD int, compBase string, openPerm uint32, perm fsio.SharedPerm, pid int) (dev, ino uint64, ok bool) {
	cfd, err := unix.Openat(parentFD, compBase, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, openPerm)
	if err != nil {
		return 0, 0, false
	}
	cf := os.NewFile(uintptr(cfd), compBase)
	if !perm.IsUmask() {
		targetMode := fsio.CalcSharedPerm(perm, os.FileMode(openPerm&0o777), false).Perm()
		_ = cf.Chmod(targetMode)
	}
	_, wErr := fmt.Fprintf(cf, "pid %d\n", pid)
	var cst unix.Stat_t
	stErr := unix.Fstat(int(cf.Fd()), &cst)
	cErr := cf.Close()
	if wErr != nil || stErr != nil || cErr != nil {
		if stErr == nil {
			_, _ = fsio.UnlinkOwnedAt(parentFD, compBase, nil, uint64(cst.Dev), uint64(cst.Ino))
		}
		return 0, 0, false
	}
	return uint64(cst.Dev), uint64(cst.Ino), true
}

func (l *osFileLock) Rollback() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed || l.rolledBack {
		return nil
	}
	cErr := l.cleanupOwnedLockLocked()
	l.rolledBack = true
	if cErr != nil {
		return &StorageFailureError{Path: l.lockPath, Op: "rollback-lock", Err: cErr}
	}
	return nil
}

// LockFile acquires an exclusive `<path>.lock` lease confined to t.
func (t *OSTree) LockFile(ctx context.Context, path string, opts LockOptions) (FileLock, error) {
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
	if t == nil {
		return nil, &StorageFailureError{Path: path, Op: "lock", Err: os.ErrClosed}
	}

	var (
		dupParentFD = -1
		targetBase  string
	)
	resolveParent := func() error {
		if dupParentFD >= 0 {
			_ = unix.Close(dupParentFD)
			dupParentFD = -1
		}
		return t.withWriteParentParts(path, parts, opts.CreateParents, func(parentFD int, base string) error {
			if !opts.SentinelOnly {
				var existSt unix.Stat_t
				if unix.Fstatat(parentFD, base, &existSt, unix.AT_SYMLINK_NOFOLLOW) == nil && (existSt.Mode&unix.S_IFMT) == unix.S_IFDIR {
					return &EntryExistsError{Path: path}
				}
			}
			dfd, dErr := unix.FcntlInt(uintptr(parentFD), unix.F_DUPFD_CLOEXEC, 0)
			if dErr != nil {
				return &StorageFailureError{Path: path, Op: "dup-parent-fd", Err: dErr}
			}
			dupParentFD = dfd
			targetBase = base
			return nil
		})
	}
	if wErr := resolveParent(); wErr != nil {
		return nil, wErr
	}

	lockBase := targetBase + ".lock"
	lockPath := path + ".lock"
	openPerm := uint32(0o666)
	if opts.OwnerOnly {
		openPerm = 0o600
	}
	if opts.Executable {
		if opts.OwnerOnly {
			openPerm = 0o700
		} else {
			openPerm = 0o777
		}
	}

	start := time.Now()
	backoff := time.Millisecond
	for {
		if cErr := ctx.Err(); cErr != nil {
			_ = unix.Close(dupParentFD)
			return nil, cErr
		}
		fl, retry, aErr := func() (FileLock, bool, error) {
			if _, clsErr := t.enterRoot(lockPath, "openat-lock"); clsErr != nil {
				return nil, false, clsErr
			}
			defer t.leaveRoot()

			fd, oErr := unix.Openat(dupParentFD, lockBase, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, openPerm)
			if errors.Is(oErr, unix.ENOENT) && opts.CreateParents {
				if rErr := resolveParent(); rErr != nil {
					return nil, false, rErr
				}
				fd, oErr = unix.Openat(dupParentFD, lockBase, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, openPerm)
			}
			if oErr == nil {
				var st unix.Stat_t
				if stErr := unix.Fstat(fd, &st); stErr != nil {
					_ = unix.Close(fd)
					_ = unix.Unlinkat(dupParentFD, lockBase, 0)
					return nil, false, &StorageFailureError{Path: lockPath, Op: "fstat-lock", Err: stErr}
				}
				var (
					compBase         string
					compDev, compIno uint64
					hasComp          bool
				)
				if opts.CompanionPID > 0 {
					compBase = targetBase + "~pid.lock"
					compDev, compIno, hasComp = createCompanionPIDUnix(dupParentFD, compBase, openPerm, t.perm, opts.CompanionPID)
				}
				return &osFileLock{
					tree:         t,
					parentFD:     dupParentFD,
					base:         targetBase,
					lockBase:     lockBase,
					compBase:     compBase,
					targetPath:   path,
					lockPath:     lockPath,
					file:         os.NewFile(uintptr(fd), lockPath),
					dev:          uint64(st.Dev),
					ino:          uint64(st.Ino),
					compDev:      compDev,
					compIno:      compIno,
					hasComp:      hasComp,
					initMode:     uint32(st.Mode),
					opts:         opts.WriteOptions,
					sentinelOnly: opts.SentinelOnly,
				}, false, nil
			}
			if isSymlinkLoopOrNoFollowErr(oErr) {
				return nil, false, &OutsideRootError{Path: lockPath, Reason: "lock path is a symbolic link"}
			}
			if !errors.Is(oErr, unix.EEXIST) {
				return nil, false, mapEntryErr(lockPath, "openat-lock", oErr)
			}
			var lSt unix.Stat_t
			if unix.Fstatat(dupParentFD, lockBase, &lSt, unix.AT_SYMLINK_NOFOLLOW) == nil {
				switch lSt.Mode & unix.S_IFMT {
				case unix.S_IFLNK:
					return nil, false, &OutsideRootError{Path: lockPath, Reason: "lock path is a symbolic link"}
				case unix.S_IFDIR:
					return nil, false, &EntryExistsError{Path: lockPath}
				}
			}
			return nil, true, nil
		}()
		if !retry {
			if aErr != nil {
				_ = unix.Close(dupParentFD)
				return nil, aErr
			}
			return fl, nil
		}
		if t.onLockContended != nil {
			t.onLockContended()
		}

		ok, wErr := waitLockStep(ctx, start, opts.WaitBound, &backoff)
		if wErr != nil {
			_ = unix.Close(dupParentFD)
			return nil, wErr
		}
		if !ok {
			_ = unix.Close(dupParentFD)
			return nil, &LockHeldError{Path: lockPath}
		}
	}
}

// PutSymlink creates or atomically replaces a symbolic link at path pointing to target.
func (t *OSTree) PutSymlink(ctx context.Context, path, target string, replace bool) error {
	parts, err := admitSymlinkOp(ctx, path, target)
	if err != nil {
		return err
	}
	return t.stageAndCommit(ctx, path, parts, target, nil, WriteOptions{}, replace)
}

// MkdirAll creates path and any missing ancestor directories inside t.
func (t *OSTree) MkdirAll(ctx context.Context, path string) error {
	return t.withWriteParent(ctx, path, true, true, func(parentFD int, base string) error {
		if _, created, mErr := t.openOrCreateDir(parentFD, base, path, true, true); mErr != nil || !created {
			return mErr
		}
		return syncParentOrOutcome(parentFD, path)
	})
}

// Remove unlinks a regular file, symbolic link, or empty directory at path without following links.
func (t *OSTree) Remove(ctx context.Context, path string) error {
	return t.withWriteParent(ctx, path, false, false, func(parentFD int, base string) error {
		st, stErr := fstatatEntry(parentFD, base, path)
		if stErr != nil {
			return stErr
		}
		flags := 0
		if (st.Mode & unix.S_IFMT) == unix.S_IFDIR {
			flags = unix.AT_REMOVEDIR
		}
		if uErr := unix.Unlinkat(parentFD, base, flags); errors.Is(uErr, unix.ENOTEMPTY) || errors.Is(uErr, unix.EEXIST) {
			return &EntryExistsError{Path: path}
		} else if uErr != nil {
			return mapEntryErr(path, "unlinkat", uErr)
		}
		return syncParentOrOutcome(parentFD, path)
	})
}

var errHardLinkFallback = errors.New("hard link unavailable")

func isHardLinkFallbackErr(err error) bool {
	return fsio.IsHardLinkFallback(err) ||
		errors.Is(err, unix.ENOENT) ||
		errors.Is(err, unix.ENOTDIR) ||
		isSymlinkLoopOrNoFollowErr(err)
}

func lstatHostEntryIdentity(absPath string) (EntryInfo, bool) {
	var st unix.Stat_t
	if err := unix.Fstatat(unix.AT_FDCWD, absPath, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return EntryInfo{}, false
	}
	return (*OSTree)(nil).statToEntryInfo("", absPath, &st), true
}

// LinkExternalRegularFile opens srcHostPath without following a final symbolic
// link, optionally invokes verify on the open regular file descriptor, and
// atomically stages and publishes a hard link at confined tree-relative path
// dstRelPath (verifying device, inode, and byte-size identity before committing
// and syncing the destination parent directory).
//
// When hard-linking is unavailable or denied by the filesystem (such as EXDEV,
// EPERM, EACCES, EMLINK, or non-regular source entries), LinkExternalRegularFile
// returns (false, nil) so callers can fall back to streaming copy while still
// propagating confinement, validation, cancellation, and verify errors.
func (t *OSTree) LinkExternalRegularFile(
	ctx context.Context,
	srcHostPath string,
	dstRelPath string,
	createParents bool,
	replace bool,
	verify func(r io.Reader) error,
) (bool, error) {
	parts, err := admitTreeOp(ctx, dstRelPath, false)
	if err != nil {
		return false, err
	}
	if _, err := t.enterRoot(dstRelPath, "linkat"); err != nil {
		return false, err
	}
	defer t.leaveRoot()
	if srcHostPath == "" {
		return false, nil
	}
	srcFD, oErr := unix.Openat(unix.AT_FDCWD, srcHostPath, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if oErr != nil {
		return false, nil
	}
	srcFile := os.NewFile(uintptr(srcFD), srcHostPath)
	defer func() { _ = srcFile.Close() }()

	var srcSt unix.Stat_t
	if stErr := unix.Fstat(int(srcFile.Fd()), &srcSt); stErr != nil || (srcSt.Mode&unix.S_IFMT) != unix.S_IFREG {
		return false, nil
	}
	dev, ino, size := uint64(srcSt.Dev), uint64(srcSt.Ino), srcSt.Size

	if verify != nil {
		if vErr := verify(srcFile); vErr != nil {
			return false, vErr
		}
		var afterSt unix.Stat_t
		if stErr := unix.Fstat(int(srcFile.Fd()), &afterSt); stErr != nil ||
			afterSt.Size != size ||
			afterSt.Mtim != srcSt.Mtim ||
			afterSt.Ctim != srcSt.Ctim {
			return false, nil
		}
	}

	wErr := t.withWriteParentParts(dstRelPath, parts, createParents, func(parentFD int, base string) error {
		var existSt unix.Stat_t
		if unix.Fstatat(parentFD, base, &existSt, unix.AT_SYMLINK_NOFOLLOW) == nil && (!replace || (existSt.Mode&unix.S_IFMT) == unix.S_IFDIR) {
			return &EntryExistsError{Path: dstRelPath}
		}
		for range 64 {
			var rnd [8]byte
			if _, rErr := rand.Read(rnd[:]); rErr != nil {
				return &StorageFailureError{Path: dstRelPath, Op: "rand-temp", Err: rErr}
			}
			tmpName := ".tmp_lnk_" + hex.EncodeToString(rnd[:])
			lErr := unix.Linkat(unix.AT_FDCWD, srcHostPath, parentFD, tmpName, 0)
			if errors.Is(lErr, unix.EEXIST) {
				continue
			}
			if lErr != nil {
				if isHardLinkFallbackErr(lErr) {
					return errHardLinkFallback
				}
				return &StorageFailureError{Path: dstRelPath, Op: "linkat-staging", Err: lErr}
			}
			var tmpSt unix.Stat_t
			if stErr := unix.Fstatat(parentFD, tmpName, &tmpSt, unix.AT_SYMLINK_NOFOLLOW); stErr != nil ||
				uint64(tmpSt.Dev) != dev ||
				uint64(tmpSt.Ino) != ino {
				return errHardLinkFallback
			}
			if (tmpSt.Mode&unix.S_IFMT) != unix.S_IFREG || tmpSt.Size != size {
				if cErr := t.unlinkOwnedStaging(parentFD, tmpName, dstRelPath, nil, dev, ino); cErr != nil {
					return cErr
				}
				return errHardLinkFallback
			}
			if err := ctx.Err(); err != nil {
				cErr := t.unlinkOwnedStaging(parentFD, tmpName, dstRelPath, nil, dev, ino)
				return combinePriorAndCleanup(dstRelPath, err, cErr)
			}
			if fErr := verifyDirEntryIdentity(parentFD, tmpName, dev, ino); fErr != nil {
				if cErr := t.unlinkOwnedStaging(parentFD, tmpName, dstRelPath, nil, dev, ino); cErr != nil {
					return cErr
				}
				return errHardLinkFallback
			}
			if !replace {
				pubErr := unix.Linkat(parentFD, tmpName, parentFD, base, 0)
				cErr := t.unlinkOwnedStaging(parentFD, tmpName, dstRelPath, nil, dev, ino)
				if pubErr != nil {
					if errors.Is(pubErr, unix.EEXIST) || errors.Is(pubErr, os.ErrExist) || errors.Is(pubErr, unix.EISDIR) || errors.Is(pubErr, unix.ENOTEMPTY) {
						return combinePriorAndCleanup(dstRelPath, &EntryExistsError{Path: dstRelPath}, cErr)
					}
					if isHardLinkFallbackErr(pubErr) {
						if cErr != nil {
							return cErr
						}
						return errHardLinkFallback
					}
					return combinePriorAndCleanup(dstRelPath, &StorageFailureError{Path: dstRelPath, Op: "linkat", Err: pubErr}, cErr)
				}
				dErr := fsio.SyncDirFD(parentFD)
				if dErr != nil || cErr != nil {
					var cUnderlying error
					if sf, ok := cErr.(*StorageFailureError); ok {
						cUnderlying = cmp.Or(sf.CleanupErr, sf.Err)
					} else {
						cUnderlying = cErr
					}
					return &OutcomeUnknownError{Path: dstRelPath, RenameCompleted: true, Err: dErr, CleanupErr: cUnderlying}
				}
				return nil
			}
			if rErr := unix.Renameat(parentFD, tmpName, parentFD, base); rErr != nil {
				cErr := t.unlinkOwnedStaging(parentFD, tmpName, dstRelPath, nil, dev, ino)
				if errors.Is(rErr, unix.EEXIST) || errors.Is(rErr, unix.EISDIR) || errors.Is(rErr, unix.ENOTEMPTY) {
					return combinePriorAndCleanup(dstRelPath, &EntryExistsError{Path: dstRelPath}, cErr)
				}
				return combinePriorAndCleanup(dstRelPath, &StorageFailureError{Path: dstRelPath, Op: "renameat", Err: rErr}, cErr)
			}
			return syncParentOrOutcome(parentFD, dstRelPath)
		}
		return &StorageFailureError{Path: dstRelPath, Op: "linkat-staging", Err: os.ErrExist}
	})
	if errors.Is(wErr, errHardLinkFallback) {
		return false, nil
	}
	if wErr != nil {
		return false, wErr
	}
	return true, nil
}

func sameDirFDUnix(fdA, fdB int) bool {
	if fdA == fdB {
		return true
	}
	var stA, stB unix.Stat_t
	if unix.Fstat(fdA, &stA) != nil || unix.Fstat(fdB, &stB) != nil {
		return false
	}
	return stA.Dev == stB.Dev && stA.Ino == stB.Ino
}

func dirFDHasExactNameUnix(dirFD int, want string) bool {
	dupFD, err := unix.FcntlInt(uintptr(dirFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return true
	}
	f := os.NewFile(uintptr(dupFD), "")
	defer func() { _ = f.Close() }()
	names, rErr := f.Readdirnames(-1)
	if rErr != nil {
		return true
	}
	return slices.Contains(names, want)
}

func isCaseOnlyUnixRename(srcParentFD int, srcBase string, srcSt unix.Stat_t, dstParentFD int, dstBase string, dstSt unix.Stat_t, srcIsDir bool) bool {
	if srcBase == dstBase || srcSt.Dev != dstSt.Dev || srcSt.Ino != dstSt.Ino {
		return false
	}
	if !sameDirFDUnix(srcParentFD, dstParentFD) {
		return false
	}
	if srcIsDir || srcSt.Nlink <= 1 {
		return true
	}
	return !dirFDHasExactNameUnix(dstParentFD, dstBase)
}

func hasAncestorSameInoUnix(rootFD int, parentParts []string, dev uint64, ino uint64) bool {
	curFD := rootFD
	for _, comp := range parentParts {
		nextFD, err := unix.Openat(curFD, comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if curFD != rootFD {
			_ = unix.Close(curFD)
		}
		if err != nil {
			return false
		}
		var st unix.Stat_t
		if unix.Fstat(nextFD, &st) == nil && uint64(st.Dev) == dev && uint64(st.Ino) == ino {
			_ = unix.Close(nextFD)
			return true
		}
		curFD = nextFD
	}
	if curFD != rootFD {
		_ = unix.Close(curFD)
	}
	return false
}

// Rename atomically renames a confined entry (regular file, symbolic link, or
// directory) from srcPath to dstPath within t without traversing leading
// symbolic links, refusing moving a directory into itself or onto an existing
// directory, refusing an occupied destination unless replace authorizes
// replacing a non-directory with a non-directory, and syncing affected parent
// directories.
func (t *OSTree) Rename(ctx context.Context, srcPath, dstPath string, replace bool) error {
	srcParts, err := admitTreeOp(ctx, srcPath, false)
	if err != nil {
		return err
	}
	dstParts, err := admitTreeOp(ctx, dstPath, false)
	if err != nil {
		return err
	}
	rootFD, err := t.enterRoot(dstPath, "renameat")
	if err != nil {
		return err
	}
	defer t.leaveRoot()
	if strings.HasPrefix(dstPath, srcPath+"/") {
		return &EntryExistsError{Path: dstPath}
	}
	return t.withWriteParentParts(srcPath, srcParts, false, func(srcParentFD int, srcBase string) error {
		srcSt, stErr := fstatatEntry(srcParentFD, srcBase, srcPath)
		if stErr != nil {
			return stErr
		}
		srcIsDir := (srcSt.Mode & unix.S_IFMT) == unix.S_IFDIR
		if srcIsDir && hasAncestorSameInoUnix(rootFD, dstParts[:len(dstParts)-1], uint64(srcSt.Dev), uint64(srcSt.Ino)) {
			return &EntryExistsError{Path: dstPath}
		}
		return t.withWriteParentParts(dstPath, dstParts, false, func(dstParentFD int, dstBase string) error {
			if srcPath == dstPath {
				if !replace {
					return &EntryExistsError{Path: dstPath}
				}
				return nil
			}
			var existSt unix.Stat_t
			if unix.Fstatat(dstParentFD, dstBase, &existSt, unix.AT_SYMLINK_NOFOLLOW) == nil {
				if !isCaseOnlyUnixRename(srcParentFD, srcBase, srcSt, dstParentFD, dstBase, existSt, srcIsDir) {
					dstIsDir := (existSt.Mode & unix.S_IFMT) == unix.S_IFDIR
					if !replace || srcIsDir || dstIsDir {
						return &EntryExistsError{Path: dstPath}
					}
				}
			}
			if rErr := unix.Renameat(srcParentFD, srcBase, dstParentFD, dstBase); rErr != nil {
				if errors.Is(rErr, unix.EEXIST) || errors.Is(rErr, unix.EISDIR) || errors.Is(rErr, unix.ENOTEMPTY) || errors.Is(rErr, unix.EINVAL) {
					return &EntryExistsError{Path: dstPath}
				}
				return mapEntryErr(dstPath, "renameat", rErr)
			}
			if err := syncParentOrOutcome(dstParentFD, dstPath); err != nil {
				return err
			}
			if srcParentFD != dstParentFD {
				if err := syncParentOrOutcome(srcParentFD, srcPath); err != nil {
					return err
				}
			}
			return nil
		})
	})
}
