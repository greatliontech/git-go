package fsio

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

// RemoveTreeNoFollow removes rootPath and, when rootPath is a real directory,
// recursively unlinks its descendants in post-order without following symbolic
// links, removing read-only (`0o444`) files and directories cleanly across Unix
// and Windows. Missing targets return nil. When syncDir is non-nil, each
// modified parent directory is flushed via syncDir.
func RemoveTreeNoFollow(ctx context.Context, rootPath string, syncDir func(string) error) error {
	if ctx == nil {
		panic("fsio: nil context.Context in RemoveTreeNoFollow is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	trimmed := trimTrailingSeparators(rootPath)
	if trimmed == "" {
		return nil
	}
	removed, err := removeTreeNodeNoFollow(ctx, trimmed, syncDir)
	if err != nil {
		return err
	}
	if removed && syncDir != nil {
		parent := filepath.Dir(trimmed)
		if parent != "" && parent != trimmed {
			if sErr := syncDir(parent); sErr != nil && !errors.Is(sErr, os.ErrNotExist) {
				return sErr
			}
		}
	}
	return nil
}

// RemoveDirChildrenNoFollow removes all direct children of dirPath (recursively
// unlinking directory descendants in post-order without following symbolic
// links) while keeping dirPath itself intact with its original inode and
// permissions. Missing targets or non-directory targets return nil.
func RemoveDirChildrenNoFollow(ctx context.Context, dirPath string, syncDir func(string) error) error {
	if ctx == nil {
		panic("fsio: nil context.Context in RemoveDirChildrenNoFollow is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	trimmed := trimTrailingSeparators(dirPath)
	if trimmed == "" {
		return nil
	}
	for range 8 {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, id, err := LstatWithIdentity(trimmed)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil
		}
		names, rErr := readDirNamesNoFollow(trimmed, id)
		if rErr != nil {
			if errors.Is(rErr, os.ErrNotExist) || IsNotDir(rErr) {
				return nil
			}
			if errors.Is(rErr, ErrBrokenFence) || IsSymlinkLoop(rErr) {
				continue
			}
			return rErr
		}
		childRemoved := false
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			ok, cErr := removeTreeNodeNoFollow(ctx, filepath.Join(trimmed, name), syncDir)
			if ok {
				childRemoved = true
			}
			if cErr != nil {
				return cErr
			}
		}
		if childRemoved && syncDir != nil {
			if sErr := syncDir(trimmed); sErr != nil && !errors.Is(sErr, os.ErrNotExist) {
				return sErr
			}
		}
		return nil
	}
	return ErrBrokenFence
}

func removeTreeNodeNoFollow(ctx context.Context, target string, syncDir func(string) error) (bool, error) {
	removedAny := false
	for range 8 {
		if err := ctx.Err(); err != nil {
			return removedAny, err
		}
		info, id, err := LstatWithIdentity(target)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return removedAny, nil
			}
			return removedAny, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			if rmErr := UnlinkOwnedOpenFile(target, nil, id); rmErr != nil &&
				!errors.Is(rmErr, os.ErrNotExist) &&
				!errors.Is(rmErr, ErrBrokenFence) {
				return removedAny, rmErr
			}
			removedAny = true
			if _, _, postErr := LstatWithIdentity(target); errors.Is(postErr, os.ErrNotExist) {
				return true, nil
			}
			continue
		}

		// Clear read-only bit on real directories before enumerating/unlinking children
		// so child unlinks and final rmdir succeed across strict POSIX and Windows mounts.
		if info.Mode()&0o200 == 0 || info.Mode()&0o700 != 0o700 {
			_ = ChmodDir(target, 0o700)
		}
		names, rErr := readDirNamesNoFollow(target, id)
		if rErr != nil {
			if errors.Is(rErr, os.ErrNotExist) {
				return removedAny, nil
			}
			if errors.Is(rErr, ErrBrokenFence) || IsSymlinkLoop(rErr) || IsNotDir(rErr) {
				continue
			}
			return removedAny, rErr
		}
		childRemoved := false
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return removedAny || childRemoved, err
			}
			ok, cErr := removeTreeNodeNoFollow(ctx, filepath.Join(target, name), syncDir)
			if ok {
				childRemoved = true
			}
			if cErr != nil {
				return removedAny || childRemoved, cErr
			}
		}
		if childRemoved && syncDir != nil {
			if sErr := syncDir(target); sErr != nil && !errors.Is(sErr, os.ErrNotExist) {
				return true, sErr
			}
		}
		rmErr := RemoveEmptyDir(target)
		if rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
			return true, nil
		}
		if IsDirNotEmpty(rmErr) || IsNotDir(rmErr) || IsSymlinkLoop(rmErr) {
			removedAny = removedAny || childRemoved
			continue
		}
		return removedAny || childRemoved, rmErr
	}
	return removedAny, ErrBrokenFence
}

// PruneEmptyParentsUpTo walks upward from leafDir toward stopAtDir, removing
// empty ancestor directories strictly inside stopAtDir and stopping cleanly as
// soon as a non-empty directory, missing directory, or stopAtDir itself is
// reached.
func PruneEmptyParentsUpTo(leafDir, stopAtDir string) {
	if leafDir == "" || stopAtDir == "" {
		return
	}
	stopCanon := CanonicalizeBestEffort(stopAtDir)
	for cur := filepath.Clean(leafDir); cur != "" && cur != "." && cur != filepath.Dir(cur); cur = filepath.Dir(cur) {
		if !IsStrictDescendant(CanonicalizeBestEffort(cur), stopCanon) {
			return
		}
		if err := RemoveEmptyDir(cur); err != nil {
			return
		}
	}
}
