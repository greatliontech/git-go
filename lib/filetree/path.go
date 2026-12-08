package filetree

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const maxSymlinkHops = 40

func isEscapingSymlinkTarget(target string) bool {
	if strings.HasPrefix(target, "/") || strings.IndexByte(target, 0) >= 0 || filepath.IsAbs(target) {
		return true
	}
	if runtime.GOOS == "windows" && (strings.HasPrefix(target, `\`) || strings.ContainsRune(target, ':')) {
		return true
	}
	return false
}

// ValidatePath splits a slash-separated relative tree path into non-empty
// components, rejecting NUL bytes, empty segments, ".", "..", and (unless
// allowRoot is true) the empty root string "".
func ValidatePath(path string, allowRoot bool) ([]string, error) {
	if path == "" && allowRoot {
		return nil, nil
	}
	if err := validatePathString(path, allowRoot); err != nil {
		return nil, err
	}
	return strings.Split(path, "/"), nil
}

func validatePathString(path string, allowRoot bool) error {
	if path == "" {
		if allowRoot {
			return nil
		}
		return &OutsideRootError{Path: path, Reason: "invalid tree path"}
	}
	if strings.IndexByte(path, 0) >= 0 {
		return &OutsideRootError{Path: path, Reason: "invalid tree path"}
	}
	rem := path
	for {
		slash := strings.IndexByte(rem, '/')
		seg := rem
		if slash >= 0 {
			seg = rem[:slash]
		}
		if seg == "" || seg == "." || seg == ".." {
			return &OutsideRootError{Path: path, Reason: "invalid tree path"}
		}
		if slash < 0 {
			return nil
		}
		rem = rem[slash+1:]
	}
}

func admitReadPath(ctx context.Context, path string, allowRoot bool) error {
	if ctx == nil {
		panic("filetree: nil context.Context is misuse")
	}
	if err := validatePathString(path, allowRoot); err != nil {
		return err
	}
	return ctx.Err()
}

func admitTreeOp(ctx context.Context, path string, allowRoot bool) ([]string, error) {
	if ctx == nil {
		panic("filetree: nil context.Context is misuse")
	}
	parts, err := ValidatePath(path, allowRoot)
	if err != nil {
		return nil, err
	}
	return parts, ctx.Err()
}

func admitStreamOp(ctx context.Context, path string, r io.Reader) ([]string, error) {
	parts, err := admitTreeOp(ctx, path, false)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, &StorageFailureError{Path: path, Op: "read-stream", Err: os.ErrInvalid}
	}
	return parts, nil
}

func admitSymlinkOp(ctx context.Context, path, target string) ([]string, error) {
	parts, err := admitTreeOp(ctx, path, false)
	if err != nil {
		return nil, err
	}
	if target == "" || strings.ContainsRune(target, '\x00') {
		return nil, &StorageFailureError{Path: path, Op: "symlink", Err: os.ErrInvalid}
	}
	return parts, nil
}

func joinRelPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func validateExcludeTopLevelEntry(name string) error {
	if name == "" {
		return nil
	}
	if name == "." || name == ".." || strings.ContainsRune(name, '/') || strings.ContainsRune(name, '\\') || strings.ContainsRune(name, '\x00') {
		return &OutsideRootError{
			Path:   name,
			Reason: "ExcludeTopLevelEntry must be a single path segment",
		}
	}
	return nil
}

func isExcludedTopLevelName(name, excludeEntry string, caseInsensitive bool) bool {
	if excludeEntry == "" || name == "" {
		return false
	}
	if caseInsensitive {
		return strings.EqualFold(name, excludeEntry)
	}
	return name == excludeEntry
}

func appendSlashSegments(dst []string, s string) []string {
	for {
		slash := strings.IndexByte(s, '/')
		if slash < 0 {
			return append(dst, s)
		}
		dst = append(dst, s[:slash])
		s = s[slash+1:]
	}
}

func walkReadParentPath[T any](
	path string,
	root T,
	pop func(T),
	excludeTop func(string) bool,
	step func(cur T, comp string) (T, string, bool, error),
	fn func(parent T, base string) error,
) error {
	if path == "" {
		return fn(root, "")
	}
	lastSlash := strings.LastIndexByte(path, '/')
	if lastSlash < 0 {
		if excludeTop != nil && excludeTop(path) {
			return &OutsideRootError{Path: path, Reason: "top-level entry is excluded"}
		}
		return fn(root, path)
	}
	var stackBuf [8]T
	stack := stackBuf[:1]
	stack[0] = root
	defer func() {
		for _, item := range stack[1:] {
			pop(item)
		}
	}()

	rem := path[:lastSlash]
	base := path[lastSlash+1:]
	hops := 0
	var qBuf [16]string
	var queue []string
	for len(rem) > 0 {
		comp := rem
		if slash := strings.IndexByte(rem, '/'); slash >= 0 {
			comp, rem = rem[:slash], rem[slash+1:]
		} else {
			rem = ""
		}
		if len(stack) == 1 && excludeTop != nil && excludeTop(comp) {
			return &OutsideRootError{Path: path, Reason: "top-level entry is excluded"}
		}
		next, target, isLink, err := step(stack[len(stack)-1], comp)
		if err != nil {
			return err
		}
		if !isLink {
			stack = append(stack, next)
			continue
		}
		hops++
		if hops > maxSymlinkHops || target == "" {
			return &NoEntryError{Path: path, Reason: "invalid or looping symbolic link"}
		}
		if isEscapingSymlinkTarget(target) {
			return &OutsideRootError{Path: path, Reason: "leading symbolic link leaves root"}
		}
		queue = appendSlashSegments(qBuf[:0], target)
		if len(rem) > 0 {
			queue = appendSlashSegments(queue, rem)
			rem = ""
		}
		break
	}
	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		if comp == "." || comp == "" {
			continue
		}
		if comp == ".." {
			if len(stack) <= 1 {
				return &OutsideRootError{Path: path, Reason: "leading symbolic link escapes root"}
			}
			pop(stack[len(stack)-1])
			stack = stack[:len(stack)-1]
			continue
		}
		if len(stack) == 1 && excludeTop != nil && excludeTop(comp) {
			return &OutsideRootError{Path: path, Reason: "top-level entry is excluded"}
		}
		next, target, isLink, err := step(stack[len(stack)-1], comp)
		if err != nil {
			return err
		} else if !isLink {
			stack = append(stack, next)
			continue
		} else if hops++; hops > maxSymlinkHops || target == "" {
			return &NoEntryError{Path: path, Reason: "invalid or looping symbolic link"}
		} else if isEscapingSymlinkTarget(target) {
			return &OutsideRootError{Path: path, Reason: "leading symbolic link leaves root"}
		}
		queue = append(strings.Split(target, "/"), queue...)
	}
	if len(stack) == 1 && base != "" && excludeTop != nil && excludeTop(base) {
		return &OutsideRootError{Path: path, Reason: "top-level entry is excluded"}
	}
	return fn(stack[len(stack)-1], base)
}

func walkReadParent[T any](
	path string,
	parts []string,
	root T,
	pop func(T),
	excludeTop func(string) bool,
	step func(cur T, comp string) (T, string, bool, error),
	fn func(parent T, base string) error,
) error {
	if len(parts) == 0 {
		return fn(root, "")
	}
	var stackBuf [8]T
	stack := stackBuf[:1]
	stack[0] = root
	var qBuf [16]string
	queue := append(qBuf[:0], parts[:len(parts)-1]...)
	defer func() {
		for _, item := range stack[1:] {
			pop(item)
		}
	}()
	for hops := 0; len(queue) > 0; {
		comp := queue[0]
		queue = queue[1:]
		if comp == "." || comp == "" {
			continue
		}
		if comp == ".." {
			if len(stack) <= 1 {
				return &OutsideRootError{Path: path, Reason: "leading symbolic link escapes root"}
			}
			pop(stack[len(stack)-1])
			stack = stack[:len(stack)-1]
			continue
		}
		if len(stack) == 1 && excludeTop != nil && excludeTop(comp) {
			return &OutsideRootError{Path: path, Reason: "top-level entry is excluded"}
		}
		next, target, isLink, err := step(stack[len(stack)-1], comp)
		if err != nil {
			return err
		} else if !isLink {
			stack = append(stack, next)
			continue
		} else if hops++; hops > maxSymlinkHops || target == "" {
			return &NoEntryError{Path: path, Reason: "invalid or looping symbolic link"}
		} else if isEscapingSymlinkTarget(target) {
			return &OutsideRootError{Path: path, Reason: "leading symbolic link leaves root"}
		}
		queue = append(strings.Split(target, "/"), queue...)
	}
	base := parts[len(parts)-1]
	if len(stack) == 1 && base != "" && excludeTop != nil && excludeTop(base) {
		return &OutsideRootError{Path: path, Reason: "top-level entry is excluded"}
	}
	return fn(stack[len(stack)-1], base)
}

// VerifyExcludedTopLevel validates path and traverses intermediate relative
// symbolic links across r, returning [*OutsideRootError] if either path's top
// component or any resolved root-level symbolic-link hop targets excludeEntry
// (for example, `gitlink/HEAD` when `gitlink -> .git`, or `dirlink/.git` when
// `dirlink -> .`). Missing intermediate components return nil so the caller's
// subsequent tree operation reports its normal missing-entry result.
func VerifyExcludedTopLevel(ctx context.Context, r Reader, path, excludeEntry string, caseInsensitive bool) error {
	if ctx == nil {
		panic("filetree: nil context.Context in VerifyExcludedTopLevel is misuse")
	}
	if err := validateExcludeTopLevelEntry(excludeEntry); err != nil {
		return err
	}
	if err := admitReadPath(ctx, path, true); err != nil || excludeEntry == "" || path == "" {
		return err
	}
	excludeFn := func(name string) bool {
		return isExcludedTopLevelName(name, excludeEntry, caseInsensitive)
	}
	first := path
	slash := strings.IndexByte(path, '/')
	if slash >= 0 {
		first = path[:slash]
	}
	if excludeFn(first) {
		return &OutsideRootError{Path: path, Reason: "top-level entry is excluded"}
	}
	if r == nil || slash < 0 {
		return nil
	}
	vErr := walkReadParentPath(path, "", func(string) {}, excludeFn, func(curRel, comp string) (string, string, bool, error) {
		if cErr := ctx.Err(); cErr != nil {
			return "", "", false, cErr
		}
		entryPath := joinRelPath(curRel, comp)
		info, stErr := r.Lstat(ctx, entryPath)
		if stErr != nil {
			return "", "", false, stErr
		}
		switch info.Kind {
		case KindDirectory:
			return entryPath, "", false, nil
		case KindSymlink:
			target, rlErr := r.Readlink(ctx, entryPath)
			if rlErr != nil {
				return "", "", false, rlErr
			}
			return "", strings.ReplaceAll(target, `\`, "/"), true, nil
		default:
			return "", "", false, &NoEntryError{Path: path, Reason: "leading component is not a directory"}
		}
	}, func(string, string) error {
		return nil
	})
	if errors.Is(vErr, ErrNoEntry) {
		return nil
	}
	return vErr
}
