// Package fsio provides low-level OS filesystem primitives shared across
// lockfiles, confined directory trees, and repository file stores: Git
// shared-repository permission calculation, directory creation and permission
// updates with setgid preservation, single-FD regular-file reads and opens
// (with or without symlink following), non-blocking read opens, regular-file
// and directory durability sync, delete-shared read opens and sorted directory
// reads ([ReadDir]), atomic replacing,
// exclusive non-overwriting, and empty-directory-replacing renames, no-follow
// hardlinking, single-handle eager-identity stat/lstat inspection
// ([StatWithIdentity], [LstatWithIdentity]), inode identity fencing,
// handle-based and shared-access timestamp updates ([SetOpenFileModTime],
// [SetPathModTime]), identity-fenced read-only entry unlinking
// ([UnlinkOwnedOpenFile]), post-order no-follow directory-tree and children
// removal ([RemoveTreeNoFollow], [RemoveDirChildrenNoFollow]), multi-segment
// missing-tail path canonicalization ([CanonicalizeBestEffort]), non-symlink
// short-path expansion ([ExpandShortPath]), hardlink and
// volume device-ID queries, search-access checks, OS errno classification,
// empty-directory removal, advisory file locking ([LockFileShared],
// [LockFileExclusive], [UnlockFile]), root-aware path boundary checks, and
// bounded symlink-chain resolution.
//
// Centralizing OS file opens, renames, syncs, identity captures, and read-only
// unlinks ensures Windows delete-sharing (FILE_SHARE_DELETE), long-path
// normalization, and single-handle file-ID inspection behave uniformly across
// unix, windows, and js/wasip1 targets. Stateless primitives such as advisory
// file locking, errno predicates, and path confinement live here rather than in
// lib/lockfile (which layers .lock, gc.pid, and tmp_* publication state
// machines over fsio), so callers needing only advisory locking or errno
// classification do not pull in lockfile state machines. [StatStamp] and
// [ReadNonDirStamped] capture comparable [FileStamp] metadata so file-backed
// stores can validate cached parses without reopening unchanged regular files,
// and [ReadAllSized] reads open handles into pre-sized buffers from known file
// metadata.
package fsio

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// SharedPermKind classifies a shared-repository permission rule.
type SharedPermKind uint8

const (
	// SharedPermUmask preserves standard process umask permissions.
	SharedPermUmask SharedPermKind = 0
	// SharedPermGroup grants group read/write (0660 base) and setgid on directories.
	SharedPermGroup SharedPermKind = 1
	// SharedPermEverybody grants group write and world read (0664 base) and setgid on directories.
	SharedPermEverybody SharedPermKind = 2
	// SharedPermExact applies an explicit octal permission mask masked with 0666.
	SharedPermExact SharedPermKind = 3
)

// SharedPerm configures permission adjustments applied to newly created files
// and directories. The zero value uses the process umask.
type SharedPerm struct {
	Kind SharedPermKind
	Mode os.FileMode
}

// IsUmask reports whether p leaves permissions governed solely by process umask.
func (p SharedPerm) IsUmask() bool {
	return p.Kind == SharedPermUmask
}

// CalcSharedPerm computes the target file or directory mode for a shared
// repository permission setting.
func CalcSharedPerm(perm SharedPerm, createdMode os.FileMode, isDir bool) os.FileMode {
	if perm.IsUmask() {
		return createdMode
	}
	orig := createdMode & 0o777
	var m os.FileMode
	switch perm.Kind {
	case SharedPermGroup:
		m = orig | 0o660
	case SharedPermEverybody:
		m = orig | 0o664
	case SharedPermExact:
		m = (perm.Mode & 0o666) | (orig & 0o100)
	default:
		return createdMode
	}
	if (orig & 0o200) == 0 {
		m &^= 0o222
	}
	if (orig&0o100) != 0 || isDir {
		if (m & 0o400) != 0 {
			m |= 0o100
		}
		if (m & 0o040) != 0 {
			m |= 0o010
		}
		if (m & 0o004) != 0 {
			m |= 0o001
		}
	}
	if isDir && (m&0o070) != 0 {
		m |= os.ModeSetgid
	}
	return m
}

// ChmodCreatedDir applies perm via [CalcSharedPerm] to a newly created
// directory at dir, reading its actual post-umask permission bits (and
// preserving any kernel-inherited setgid bit on Unix) without following a
// trailing symlink. When perm.IsUmask() is true, ChmodCreatedDir is a no-op.
func ChmodCreatedDir(dir string, perm SharedPerm) error {
	trimmed := trimTrailingSeparators(dir)
	if trimmed == "" || strings.ContainsRune(dir, '\x00') {
		return &os.PathError{Op: "chmod", Path: dir, Err: os.ErrInvalid}
	}
	if perm.IsUmask() {
		return nil
	}
	return chmodCreatedDir(trimmed, perm)
}

// EnsureDir creates dir and any missing parent directories, applying perm via
// [CalcSharedPerm] to every newly created directory component without following
// symlinks on chmod.
func EnsureDir(dir string, perm SharedPerm) error {
	if dir == "" || strings.ContainsRune(dir, '\x00') {
		return &os.PathError{Op: "mkdir", Path: dir, Err: os.ErrInvalid}
	}
	clean := filepath.Clean(dir)
	if info, err := os.Stat(clean); err == nil {
		if !info.IsDir() {
			return &os.PathError{Op: "mkdir", Path: clean, Err: os.ErrExist}
		}
		return nil
	}
	parent := filepath.Dir(clean)
	if parent != clean && parent != "." && parent != string(filepath.Separator) {
		if err := EnsureDir(parent, perm); err != nil {
			return err
		}
	}
	if err := os.Mkdir(clean, 0o777); err != nil {
		if errors.Is(err, os.ErrExist) {
			if info, stErr := os.Stat(clean); stErr == nil && info.IsDir() {
				return nil
			}
		}
		return err
	}
	return ChmodCreatedDir(clean, perm)
}
