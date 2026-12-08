package gitdir

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go/lib/fsio"
)

const (
	// MaxGitFileBytes is the maximum permitted byte length (1 MiB) of a `.git`
	// repository-location file.
	MaxGitFileBytes = 1 << 20

	// DummyRecognitionHead is the dummy `HEAD` stub written when real references
	// live in `reftable/` or an alternate payload directory.
	DummyRecognitionHead = "ref: refs/heads/.invalid\n"

	headSignatureMaxReadBytes = 255
	gitFilePrefix             = "gitdir: "
)

func isASCIIHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isGitHeadSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func hasValidHeadSignatureBytes(buf []byte) bool {
	if len(buf) > headSignatureMaxReadBytes {
		buf = buf[:headSignatureMaxReadBytes]
	}
	if rest, ok := bytes.CutPrefix(buf, []byte("ref:")); ok {
		i := 0
		for i < len(rest) && isGitHeadSpace(rest[i]) {
			i++
		}
		if bytes.HasPrefix(rest[i:], []byte("refs/")) {
			return true
		}
	}
	if len(buf) >= 40 {
		allHex := true
		for i := range 40 {
			if !isASCIIHexByte(buf[i]) {
				allHex = false
				break
			}
		}
		if allHex {
			return true
		}
	}
	return false
}

func checkRealUserSearchAccess(path string) (bool, error) {
	ok, err := fsio.CheckSearchAccess(path)
	if err != nil {
		return false, &StorageFailureError{
			Path:  path,
			Op:    "access",
			Cause: err,
		}
	}
	return ok, nil
}

// CheckHeadSignature reports whether path satisfies the repository `HEAD`
// recognition signature:
//   - a symbolic link whose link text starts with `"refs/"`, or
//   - a readable non-symlink non-directory whose first 255 bytes begin with
//     `"ref:"` followed by zero or more `' '`, `'\t'`, `'\n'`, or `'\r'` bytes
//     and `"refs/"`, or begin with at least 40 ASCII hexadecimal digits
//     (including all-zero IDs and trailing bytes).
func CheckHeadSignature(path string) (bool, error) {
	if path == "" || strings.IndexByte(path, 0) >= 0 {
		return false, nil
	}
	fi, err := os.Lstat(path)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) || fsio.IsSymlinkLoop(err) || errors.Is(err, os.ErrPermission) || fsio.IsNameTooLong(err) {
			return false, nil
		}
		return false, &StorageFailureError{
			Path:  path,
			Op:    "lstat",
			Cause: err,
		}
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		target, lErr := os.Readlink(path)
		if lErr != nil {
			if fsio.IsMissingOrNotDir(lErr) || errors.Is(lErr, os.ErrPermission) || errors.Is(lErr, os.ErrInvalid) || fsio.IsNameTooLong(lErr) {
				return false, nil
			}
			return false, &StorageFailureError{
				Path:  path,
				Op:    "readlink",
				Cause: lErr,
			}
		}
		return strings.HasPrefix(filepath.ToSlash(target), "refs/"), nil
	}
	if fi.IsDir() || !fi.Mode().IsRegular() {
		return false, nil
	}

	f, err := fsio.OpenNonBlockRead(path)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) || errors.Is(err, os.ErrPermission) || fsio.IsSymlinkLoop(err) || fsio.IsNameTooLong(err) {
			return false, nil
		}
		return false, &StorageFailureError{
			Path:  path,
			Op:    "open",
			Cause: err,
		}
	}
	defer func() { _ = f.Close() }()

	openInfo, err := f.Stat()
	if err != nil {
		return false, &StorageFailureError{
			Path:  path,
			Op:    "stat",
			Cause: err,
		}
	}
	if openInfo.IsDir() || !openInfo.Mode().IsRegular() {
		return false, nil
	}

	var buf [headSignatureMaxReadBytes]byte
	n, rErr := io.ReadFull(f, buf[:])
	if rErr != nil && !errors.Is(rErr, io.EOF) && !errors.Is(rErr, io.ErrUnexpectedEOF) {
		return false, &StorageFailureError{
			Path:  path,
			Op:    "read",
			Cause: rErr,
		}
	}
	return hasValidHeadSignatureBytes(buf[:n]), nil
}

// IsRecognizedGitDir reports whether gitDir, commonDir, and objectsDir satisfy
// the `.git` directory recognition signature: `<gitDir>/HEAD` passes
// [CheckHeadSignature], `objectsDir` has real-user execute (`X_OK`) access, and
// `<commonDir>/refs` has real-user execute (`X_OK`) access. When commonDir is
// empty, [ResolveCommonDir] resolves it from gitDir; when objectsDir is empty,
// `<commonDir>/objects` is used.
func IsRecognizedGitDir(gitDir, commonDir, objectsDir string) (bool, error) {
	if gitDir == "" || strings.IndexByte(gitDir, 0) >= 0 {
		return false, nil
	}
	if strings.IndexByte(commonDir, 0) >= 0 || strings.IndexByte(objectsDir, 0) >= 0 {
		return false, nil
	}
	headOK, err := CheckHeadSignature(filepath.Join(gitDir, "HEAD"))
	if err != nil || !headOK {
		return false, err
	}
	effCommon := commonDir
	if effCommon == "" {
		effCommon, _, err = ResolveCommonDir(gitDir)
		if err != nil {
			return false, err
		}
	}
	effObjects := objectsDir
	if effObjects == "" {
		effObjects = filepath.Join(effCommon, "objects")
	}
	objOK, err := checkRealUserSearchAccess(effObjects)
	if err != nil || !objOK {
		return false, err
	}
	refsOK, err := checkRealUserSearchAccess(filepath.Join(effCommon, "refs"))
	if err != nil || !refsOK {
		return false, err
	}
	return true, nil
}

// ReadGitFile inspects path as a `.git` repository-location file or directory.
//
//   - If path does not exist (or traverses a non-directory component), it returns
//     `("", false, os.ErrNotExist)`.
//   - If path is a directory, it returns `("", true, nil)`.
//   - If path is neither a regular file nor a directory, exceeds [MaxGitFileBytes],
//     lacks `"gitdir: "`, has an empty target after stripping trailing `\r`/`\n`,
//     or contains embedded NUL/newline bytes, it fails with [*CorruptError] naming path.
func ReadGitFile(path string) (targetDir string, isDir bool, err error) {
	if path == "" || strings.IndexByte(path, 0) >= 0 {
		return "", false, os.ErrNotExist
	}
	fi, stErr := os.Stat(path)
	if stErr != nil {
		if fsio.IsMissingOrNotDir(stErr) {
			return "", false, os.ErrNotExist
		}
		return "", false, &StorageFailureError{
			Path:  path,
			Op:    "stat",
			Cause: stErr,
		}
	}
	if fi.IsDir() {
		return "", true, nil
	}
	if !fi.Mode().IsRegular() {
		return "", false, &CorruptError{
			Path:   path,
			Field:  "mode",
			Reason: "location file is neither a regular file nor a directory",
		}
	}
	if fi.Size() > MaxGitFileBytes {
		return "", false, &CorruptError{
			Path:   path,
			Offset: fi.Size(),
			Field:  "size",
			Reason: fmt.Sprintf("location file size %d exceeds maximum %d bytes", fi.Size(), MaxGitFileBytes),
		}
	}

	f, oErr := fsio.OpenNonBlockRead(path)
	if oErr != nil {
		if fsio.IsMissingOrNotDir(oErr) {
			return "", false, os.ErrNotExist
		}
		return "", false, &StorageFailureError{
			Path:  path,
			Op:    "open",
			Cause: oErr,
		}
	}
	defer func() { _ = f.Close() }()

	openInfo, fErr := f.Stat()
	if fErr != nil {
		return "", false, &StorageFailureError{
			Path:  path,
			Op:    "stat",
			Cause: fErr,
		}
	}
	if openInfo.IsDir() {
		return "", true, nil
	}
	if !openInfo.Mode().IsRegular() {
		return "", false, &CorruptError{
			Path:   path,
			Field:  "mode",
			Reason: "location file is neither a regular file nor a directory",
		}
	}
	if openInfo.Size() > MaxGitFileBytes {
		return "", false, &CorruptError{
			Path:   path,
			Offset: openInfo.Size(),
			Field:  "size",
			Reason: fmt.Sprintf("location file size %d exceeds maximum %d bytes", openInfo.Size(), MaxGitFileBytes),
		}
	}

	data, rErr := io.ReadAll(io.LimitReader(f, MaxGitFileBytes+1))
	if rErr != nil {
		return "", false, &StorageFailureError{
			Path:  path,
			Op:    "read",
			Cause: rErr,
		}
	}
	if int64(len(data)) > MaxGitFileBytes {
		return "", false, &CorruptError{
			Path:   path,
			Offset: int64(len(data)),
			Field:  "size",
			Reason: fmt.Sprintf("location file exceeds maximum %d bytes", MaxGitFileBytes),
		}
	}
	if !bytes.HasPrefix(data, []byte(gitFilePrefix)) {
		return "", false, &CorruptError{
			Path:   path,
			Offset: 0,
			Field:  "gitdir",
			Reason: `invalid gitfile format: missing "gitdir: " prefix`,
		}
	}
	rawTarget := bytes.TrimRight(data[len(gitFilePrefix):], "\r\n")
	if len(rawTarget) == 0 {
		return "", false, &CorruptError{
			Path:   path,
			Offset: int64(len(gitFilePrefix)),
			Field:  "gitdir",
			Reason: "empty path in location file",
		}
	}
	if idx := bytes.IndexAny(rawTarget, "\x00\r\n"); idx >= 0 {
		return "", false, &CorruptError{
			Path:   path,
			Offset: int64(len(gitFilePrefix) + idx),
			Field:  "gitdir",
			Reason: "embedded NUL or newline in location file path",
		}
	}

	target := string(rawTarget)
	if filepath.IsAbs(target) {
		return filepath.Clean(target), false, nil
	}
	return filepath.Clean(filepath.Join(filepath.Dir(path), target)), false, nil
}

// ResolveCommonDir resolves `<gitDir>/commondir` when present, stripping
// trailing `\r` and `\n` and resolving a relative path against gitDir, or
// returns `(filepath.Clean(gitDir), false, nil)` when `commondir` is absent.
func ResolveCommonDir(gitDir string) (commonDir string, hasCommonFile bool, err error) {
	if gitDir == "" || strings.IndexByte(gitDir, 0) >= 0 {
		return "", false, &StorageFailureError{
			Path:  gitDir,
			Op:    "commondir",
			Cause: os.ErrInvalid,
		}
	}
	commondirPath := filepath.Join(gitDir, "commondir")
	fi, stErr := os.Stat(commondirPath)
	if stErr != nil {
		if fsio.IsMissingOrNotDir(stErr) {
			return filepath.Clean(gitDir), false, nil
		}
		return "", false, &StorageFailureError{
			Path:  commondirPath,
			Op:    "stat",
			Cause: stErr,
		}
	}
	if !fi.Mode().IsRegular() {
		return "", false, &CorruptError{
			Path:   commondirPath,
			Field:  "commondir",
			Reason: "commondir is not a regular file",
		}
	}
	if fi.Size() > MaxGitFileBytes {
		return "", false, &CorruptError{
			Path:   commondirPath,
			Offset: fi.Size(),
			Field:  "commondir",
			Reason: fmt.Sprintf("commondir size %d exceeds maximum %d bytes", fi.Size(), MaxGitFileBytes),
		}
	}

	f, oErr := fsio.OpenNonBlockRead(commondirPath)
	if oErr != nil {
		if fsio.IsMissingOrNotDir(oErr) {
			return filepath.Clean(gitDir), false, nil
		}
		return "", false, &StorageFailureError{
			Path:  commondirPath,
			Op:    "open",
			Cause: oErr,
		}
	}
	defer func() { _ = f.Close() }()

	openInfo, fErr := f.Stat()
	if fErr != nil {
		return "", false, &StorageFailureError{
			Path:  commondirPath,
			Op:    "stat",
			Cause: fErr,
		}
	}
	if !openInfo.Mode().IsRegular() {
		return "", false, &CorruptError{
			Path:   commondirPath,
			Field:  "commondir",
			Reason: "commondir is not a regular file",
		}
	}
	if openInfo.Size() > MaxGitFileBytes {
		return "", false, &CorruptError{
			Path:   commondirPath,
			Offset: openInfo.Size(),
			Field:  "commondir",
			Reason: fmt.Sprintf("commondir size %d exceeds maximum %d bytes", openInfo.Size(), MaxGitFileBytes),
		}
	}

	data, rErr := io.ReadAll(io.LimitReader(f, MaxGitFileBytes+1))
	if rErr != nil {
		return "", false, &StorageFailureError{
			Path:  commondirPath,
			Op:    "read",
			Cause: rErr,
		}
	}
	if int64(len(data)) > MaxGitFileBytes {
		return "", false, &CorruptError{
			Path:   commondirPath,
			Offset: int64(len(data)),
			Field:  "commondir",
			Reason: fmt.Sprintf("commondir exceeds maximum %d bytes", MaxGitFileBytes),
		}
	}
	trimmed := bytes.TrimRight(data, "\r\n")
	if len(trimmed) == 0 {
		return "", false, &CorruptError{
			Path:   commondirPath,
			Offset: 0,
			Field:  "commondir",
			Reason: "empty commondir file",
		}
	}
	if idx := bytes.IndexAny(trimmed, "\x00\r\n"); idx >= 0 {
		return "", false, &CorruptError{
			Path:   commondirPath,
			Offset: int64(idx),
			Field:  "commondir",
			Reason: "embedded NUL or newline in commondir",
		}
	}
	raw := string(trimmed)
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw), true, nil
	}
	return filepath.Clean(filepath.Join(gitDir, raw)), true, nil
}
