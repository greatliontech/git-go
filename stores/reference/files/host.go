package reffiles

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
)

type hostEntryKind uint8

const (
	hostEntryRegular hostEntryKind = iota + 1
	hostEntryDir
	hostEntrySymlink
	hostEntryOther
)

type hostEntry struct {
	name string
	kind hostEntryKind
	mode os.FileMode
	size int64
}

func (e hostEntry) isDir() bool     { return e.kind == hostEntryDir }
func (e hostEntry) isRegular() bool { return e.kind == hostEntryRegular }
func (e hostEntry) isSymlink() bool { return e.kind == hostEntrySymlink }

func (e hostEntry) modeString() string {
	if e.mode != 0 {
		return e.mode.String()
	}
	switch e.kind {
	case hostEntryRegular:
		return os.FileMode(0o644).String()
	case hostEntryDir:
		return (os.ModeDir | 0o755).String()
	case hostEntrySymlink:
		return (os.ModeSymlink | 0o777).String()
	default:
		return e.mode.String()
	}
}

type looseSymlinkState uint8

const (
	symlinkResolvedRegular looseSymlinkState = iota + 1
	symlinkTargetDir
	symlinkTargetNonRegular
	symlinkDanglingOrLoop
	symlinkDisappeared
)

type forensicSymlinkResult struct {
	resolvedTarget string
	failDetail     string
	failEvidence   []byte
	disappeared    bool
}

type hostLock interface {
	io.Writer
	LockPath() string
	Commit(ctx context.Context) error
	Rollback() error
}

type hostDirKey struct {
	host   filesHost
	relDir string
}

type packedSnapshot struct {
	present   bool
	osID      fsio.FileIdentity
	osSize    int64
	osModTime time.Time
	treeInfo  filetree.EntryInfo
	file      files.PackedFile
	records   map[string]files.PackedRecord
}

var emptyPackedSnapshot = packedSnapshot{present: false}

type packedSnapshotCache struct {
	cur      atomic.Pointer[packedSnapshot]
	reloadMu sync.Mutex
}

func (c *packedSnapshotCache) invalidate() {
	c.reloadMu.Lock()
	c.cur.Store(nil)
	c.reloadMu.Unlock()
}

// filesHost is the single internal storage and lockfile seam shared by
// directory-backed [Open] stores (*osHost) and confined [OpenTree] stores (*treeHost).
// All relative paths are slash-separated paths relative to the store root ("" for root).
type filesHost interface {
	rootDir() string
	repoDir() string
	orderKey() string
	storeIdentity() reference.StoreID
	displayPath(rel string) string
	displayLockPath(targetRel string) string

	lstat(ctx context.Context, rel string) (hostEntry, bool, error)
	statRegularSize(ctx context.Context, rel string) (size int64, exists bool, err error)
	readDir(ctx context.Context, relDir string) ([]hostEntry, bool, error)
	readFile(ctx context.Context, rel string) ([]byte, bool, error)
	readlink(ctx context.Context, rel string) (string, bool, error)

	readRootRegularOrFollowedSymlink(ctx context.Context, baseName string) (data []byte, ok bool, err error)
	resolveLooseSymlink(ctx context.Context, rel, linkText string) (data []byte, state looseSymlinkState, detail string, err error)
	resolveForensicSymlink(ctx context.Context, rel, linkText string) (forensicSymlinkResult, error)
	formatSymlinkVerifyTarget(resolvedTarget string) string

	loadPackedSnapshot(
		ctx context.Context,
		cache *packedSnapshotCache,
		format object.Format,
		ignorePath func(string, bool) bool,
		excludePackedNames func(reference.Name) bool,
	) (*packedSnapshot, error)
	readLockedPackedBytes(ctx context.Context) ([]byte, bool, error)
	replacePackedRefsLocked(ctx context.Context, cache *packedSnapshotCache, encoded []byte) (renamed bool, err error)

	acquireLock(ctx context.Context, targetRel string, waitBound time.Duration) (hostLock, error)
	writeStagedAtomicNoDirSync(ctx context.Context, targetRel string, data []byte) (renamed bool, err error)
	ensureDirStep(ctx context.Context, relDir string) (created bool, err error)
	renameFile(ctx context.Context, srcRel, dstRel string) error
	removeFile(ctx context.Context, rel string) (removed bool, err error)
	removeEmptyDir(ctx context.Context, relDir string) error
	syncDir(relDir string) error
}

func relParent(rel string) string {
	i := strings.LastIndexByte(rel, '/')
	if i < 0 {
		return ""
	}
	return rel[:i]
}

func isStrictRelDescendant(rel, baseRel string) bool {
	if rel == "" || rel == baseRel {
		return false
	}
	if baseRel == "" {
		return true
	}
	return strings.HasPrefix(rel, baseRel+"/")
}

func relTrimBase(rel, baseRel string) string {
	if baseRel == "" {
		return rel
	}
	return strings.TrimPrefix(rel, baseRel+"/")
}

func isIgnoredRelPath(ignorePath func(string, bool) bool, raw string, isDir bool) bool {
	if ignorePath == nil || raw == "" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '/' && ignorePath(raw[:i], true) {
			return true
		}
	}
	return ignorePath(raw, isDir)
}

func buildPackedBaseMap(
	records []files.PackedRecord,
	ignorePath func(string, bool) bool,
	excludePackedNames func(reference.Name) bool,
) map[string]files.PackedRecord {
	baseMap := make(map[string]files.PackedRecord, len(records))
	for _, r := range records {
		raw := r.Name.String()
		if isIgnoredRelPath(ignorePath, raw, false) || (excludePackedNames != nil && excludePackedNames(r.Name)) {
			continue
		}
		baseMap[raw] = r
	}
	return baseMap
}

func isFiletreeClassifiedError(err error) bool {
	var oue *filetree.OutcomeUnknownError
	var lhe *filetree.LockHeldError
	var sfe *filetree.StorageFailureError
	var ore *filetree.OutsideRootError
	var eee *filetree.EntryExistsError
	var nee *filetree.NoEntryError
	return errors.As(err, &oue) ||
		errors.As(err, &lhe) ||
		errors.As(err, &sfe) ||
		errors.As(err, &ore) ||
		errors.As(err, &eee) ||
		errors.As(err, &nee) ||
		errors.Is(err, filetree.ErrOutcomeUnknown) ||
		errors.Is(err, filetree.ErrLockHeld) ||
		errors.Is(err, filetree.ErrStorageFailure) ||
		errors.Is(err, filetree.ErrOutsideRoot) ||
		errors.Is(err, filetree.ErrEntryExists) ||
		errors.Is(err, filetree.ErrNoEntry)
}

func translateHostLockError(err error, lockDisplayPath, op string, name reference.Name) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, reference.ErrStorageFailure) || errors.Is(err, reference.ErrOutcomeUnknown) || errors.Is(err, reference.ErrLockHeld) {
		return err
	}
	if isFiletreeClassifiedError(err) {
		c := filetree.Classify(err)
		switch c.Kind {
		case filetree.KindOutcomeUnknown:
			return &reference.OutcomeUnknownError{
				Subject:    lockDisplayPath,
				Cause:      c.Cause,
				CleanupErr: c.CleanupErr,
			}
		case filetree.KindLockHeld:
			return &reference.LockHeldError{
				Resource: lockDisplayPath,
				Path:     lockDisplayPath,
				Name:     name,
				Cause:    c.Cause,
			}
		case filetree.KindCanceled:
			return c.Cause
		default:
			return mapClassifiedTreeError(c, lockDisplayPath, op)
		}
	}
	return mapLockfileError(err, lockDisplayPath, op, name)
}

func mapTreeErrorToReference(err error, displayPath, op string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, reference.ErrStorageFailure) || errors.Is(err, reference.ErrOutcomeUnknown) || errors.Is(err, reference.ErrLockHeld) {
		return err
	}
	c := filetree.Classify(err)
	switch c.Kind {
	case filetree.KindNone:
		return nil
	case filetree.KindCanceled:
		return c.Cause
	case filetree.KindOutcomeUnknown:
		return &reference.OutcomeUnknownError{
			Subject:    displayPath,
			Cause:      c.Cause,
			CleanupErr: c.CleanupErr,
		}
	default:
		return mapClassifiedTreeError(c, displayPath, op)
	}
}

func mapClassifiedTreeError(c filetree.Classification, displayPath, op string) error {
	switch c.Kind {
	case filetree.KindOutsideRoot:
		return &reference.StorageFailureError{
			Path: displayPath,
			Op:   "access-boundary",
			Err:  os.ErrPermission,
		}
	case filetree.KindEntryExists:
		return &reference.StorageFailureError{
			Path: displayPath,
			Op:   op,
			Err:  os.ErrExist,
		}
	case filetree.KindNoEntry:
		return &reference.StorageFailureError{
			Path: displayPath,
			Op:   op,
			Err:  os.ErrNotExist,
		}
	default:
		return &reference.StorageFailureError{
			Path:       displayPath,
			Op:         cmp.Or(c.Op, op),
			Err:        c.Cause,
			PriorErr:   c.PriorErr,
			CleanupErr: c.CleanupErr,
		}
	}
}

type osHost struct {
	cleanRoot      string
	canonicalRoot  string
	resolvedRepo   string
	accessBoundary string
	perm           fsio.SharedPerm
	companionPID   int
}

type osHostLock struct {
	lk         *lockfile.FileLock
	targetPath string
}

func (l *osHostLock) LockPath() string            { return l.lk.Path() }
func (l *osHostLock) Write(p []byte) (int, error) { return l.lk.Write(p) }
func (l *osHostLock) Commit(ctx context.Context) error {
	return l.lk.CommitTo(ctx, l.targetPath)
}
func (l *osHostLock) Rollback() error { return l.lk.Rollback() }

func openOSHost(rootDir string, opts Options) (*osHost, bool, error) {
	cleanRoot := filepath.Clean(rootDir)
	fi, rootID, err := fsio.StatWithIdentity(cleanRoot)
	if err != nil {
		return nil, false, &reference.StorageFailureError{Path: cleanRoot, Op: "stat", Err: err}
	}
	if !fi.IsDir() {
		return nil, false, &reference.StorageFailureError{Path: cleanRoot, Op: "stat", Err: fsio.NotDirError("stat", cleanRoot)}
	}
	dirHandle, err := fsio.OpenSharedRead(cleanRoot)
	if err != nil {
		return nil, false, &reference.StorageFailureError{Path: cleanRoot, Op: "open-dir", Err: err}
	}
	rootEntries, readErr := dirHandle.Readdirnames(-1)
	_ = dirHandle.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, false, &reference.StorageFailureError{Path: cleanRoot, Op: "readdir", Err: readErr}
	}

	var caseInsensitive bool
	switch opts.CaseSensitivity {
	case CaseSensitive:
		caseInsensitive = false
	case CaseInsensitive:
		caseInsensitive = true
	default:
		caseInsensitive = probeCaseInsensitiveReadOnly(cleanRoot, rootID, rootEntries)
	}

	var boundary string
	if opts.AccessBoundary != "" {
		if resolvedBoundary, bErr := filepath.EvalSymlinks(opts.AccessBoundary); bErr == nil {
			boundary = resolvedBoundary
		} else {
			boundary = filepath.Clean(opts.AccessBoundary)
		}
	}

	repoDir := cleanRoot
	if opts.RepoDir != "" {
		repoDir = filepath.Clean(opts.RepoDir)
	}
	if resolvedRepo, rErr := filepath.EvalSymlinks(repoDir); rErr == nil {
		repoDir = resolvedRepo
	}

	canonicalRoot := cleanRoot
	if abs, absErr := filepath.Abs(cleanRoot); absErr == nil {
		canonicalRoot = abs
	}
	if eval, evErr := filepath.EvalSymlinks(canonicalRoot); evErr == nil {
		canonicalRoot = eval
	}

	return &osHost{
		cleanRoot:      cleanRoot,
		canonicalRoot:  canonicalRoot,
		resolvedRepo:   repoDir,
		accessBoundary: boundary,
		perm:           opts.Perm,
		companionPID:   opts.CompanionPID,
	}, caseInsensitive, nil
}

func (h *osHost) rootDir() string  { return h.cleanRoot }
func (h *osHost) repoDir() string  { return h.resolvedRepo }
func (h *osHost) orderKey() string { return h.canonicalRoot }
func (h *osHost) storeIdentity() reference.StoreID {
	return reference.StoreIDFrom(storeIdentityKey{root: h.canonicalRoot})
}

func (h *osHost) displayPath(rel string) string {
	if rel == "" {
		return h.cleanRoot
	}
	return filepath.Join(h.cleanRoot, filepath.FromSlash(rel))
}

func (h *osHost) displayLockPath(targetRel string) string {
	return lockfile.LockPath(h.displayPath(targetRel))
}

func (h *osHost) checkAccessBoundary(origPath, resolvedPath string) error {
	if h.accessBoundary == "" {
		return nil
	}
	if !fsio.IsPathWithinRoot(resolvedPath, h.accessBoundary) {
		return &reference.StorageFailureError{
			Path: origPath,
			Op:   "access-boundary",
			Err:  os.ErrPermission,
		}
	}
	return nil
}

func osFileInfoToHostEntry(name string, fi os.FileInfo) hostEntry {
	mode := fi.Mode()
	kind := hostEntryOther
	switch {
	case mode.IsDir():
		kind = hostEntryDir
	case mode&os.ModeSymlink != 0:
		kind = hostEntrySymlink
	case mode.IsRegular():
		kind = hostEntryRegular
	}
	return hostEntry{
		name: name,
		kind: kind,
		mode: mode,
		size: fi.Size(),
	}
}

func osDirEntryToHostEntry(de os.DirEntry) hostEntry {
	typ := de.Type()
	kind := hostEntryOther
	switch {
	case typ.IsDir():
		kind = hostEntryDir
	case typ&os.ModeSymlink != 0:
		kind = hostEntrySymlink
	case typ.IsRegular():
		kind = hostEntryRegular
	}
	return hostEntry{
		name: de.Name(),
		kind: kind,
	}
}

func (h *osHost) lstat(_ context.Context, rel string) (hostEntry, bool, error) {
	fullPath := h.displayPath(rel)
	fi, err := os.Lstat(fullPath)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return hostEntry{}, false, nil
		}
		return hostEntry{}, false, err
	}
	return osFileInfoToHostEntry(filepath.Base(fullPath), fi), true, nil
}

func (h *osHost) statRegularSize(_ context.Context, rel string) (int64, bool, error) {
	fullPath := h.displayPath(rel)
	fi, err := os.Stat(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, &reference.StorageFailureError{Path: fullPath, Op: "stat", Err: err}
	}
	if !fi.Mode().IsRegular() {
		return 0, false, &reference.StorageFailureError{Path: fullPath, Op: "stat", Err: errors.New(rel + " is not a regular file")}
	}
	return fi.Size(), true, nil
}

func (h *osHost) readDir(_ context.Context, relDir string) ([]hostEntry, bool, error) {
	dirPath := h.displayPath(relDir)
	entries, err := fsio.ReadDir(dirPath)
	if err != nil {
		if relDir != "" && fsio.IsMissingOrNotDir(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	out := make([]hostEntry, len(entries))
	for i, de := range entries {
		out[i] = osDirEntryToHostEntry(de)
	}
	return out, true, nil
}

func (h *osHost) readFile(_ context.Context, rel string) ([]byte, bool, error) {
	fullPath := h.displayPath(rel)
	_, data, err := fsio.ReadNonDir(fullPath)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return data, true, nil
}

func (h *osHost) readlink(_ context.Context, rel string) (string, bool, error) {
	fullPath := h.displayPath(rel)
	linkText, err := os.Readlink(fullPath)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return linkText, true, nil
}

func (h *osHost) readRootRegularOrFollowedSymlink(_ context.Context, baseName string) ([]byte, bool, error) {
	fullPath := h.displayPath(baseName)
	resolvedRootPath, evErr := filepath.EvalSymlinks(fullPath)
	if evErr != nil {
		if fsio.IsMissingOrNotDir(evErr) || fsio.IsSymlinkLoop(evErr) {
			return nil, false, nil
		}
		return nil, false, &reference.StorageFailureError{Path: fullPath, Op: "eval-root", Err: evErr}
	}
	if bErr := h.checkAccessBoundary(fullPath, resolvedRootPath); bErr != nil {
		return nil, false, bErr
	}
	fi, stErr := os.Stat(resolvedRootPath)
	if stErr != nil {
		if errors.Is(stErr, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, &reference.StorageFailureError{Path: fullPath, Op: "stat-root", Err: stErr}
	}
	if !fi.Mode().IsRegular() {
		return nil, false, nil
	}
	_, data, rErr := fsio.ReadRegular(resolvedRootPath)
	if rErr != nil {
		if errors.Is(rErr, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, &reference.StorageFailureError{Path: fullPath, Op: "read-root", Err: rErr}
	}
	return data, true, nil
}

func (h *osHost) resolveLooseSymlink(_ context.Context, rel, _ string) ([]byte, looseSymlinkState, string, error) {
	fullPath := h.displayPath(rel)
	resolvedTarget, evErr := filepath.EvalSymlinks(fullPath)
	if evErr != nil {
		if _, stillErr := os.Lstat(fullPath); errors.Is(stillErr, os.ErrNotExist) {
			return nil, symlinkDisappeared, "", nil
		}
		if fsio.IsMissingOrNotDir(evErr) || fsio.IsSymlinkLoop(evErr) {
			return nil, symlinkDanglingOrLoop, evErr.Error(), nil
		}
		return nil, 0, "", &reference.StorageFailureError{Path: fullPath, Op: "eval-symlink", Err: evErr}
	}
	if err := h.checkAccessBoundary(fullPath, resolvedTarget); err != nil {
		return nil, 0, "", err
	}
	tfi, stErr := os.Stat(resolvedTarget)
	if stErr != nil {
		if errors.Is(stErr, os.ErrNotExist) {
			return nil, symlinkDisappeared, "", nil
		}
		return nil, 0, "", &reference.StorageFailureError{Path: fullPath, Op: "stat-symlink", Err: stErr}
	}
	if tfi.IsDir() {
		return nil, symlinkTargetDir, "", nil
	}
	if !tfi.Mode().IsRegular() {
		return nil, symlinkTargetNonRegular, "loose reference target is not a regular file", nil
	}
	_, data, rErr := fsio.ReadRegular(resolvedTarget)
	if rErr != nil {
		if errors.Is(rErr, os.ErrNotExist) {
			return nil, symlinkDisappeared, "", nil
		}
		return nil, 0, "", &reference.StorageFailureError{Path: fullPath, Op: "read-symlink", Err: rErr}
	}
	return data, symlinkResolvedRegular, "", nil
}

func (h *osHost) resolveForensicSymlink(_ context.Context, rel, linkText string) (forensicSymlinkResult, error) {
	childFull := h.displayPath(rel)
	resolvedTarget, failDetail, failEvidence, opErr := resolveSymlinkPathForensic(childFull, linkText)
	if opErr != nil {
		if _, goneErr := os.Lstat(childFull); errors.Is(goneErr, os.ErrNotExist) {
			return forensicSymlinkResult{disappeared: true}, nil
		}
		return forensicSymlinkResult{}, opErr
	}
	if failDetail != "" {
		return forensicSymlinkResult{
			failDetail:   failDetail,
			failEvidence: failEvidence,
		}, nil
	}
	if bErr := h.checkAccessBoundary(childFull, resolvedTarget); bErr != nil {
		return forensicSymlinkResult{}, bErr
	}
	return forensicSymlinkResult{resolvedTarget: resolvedTarget}, nil
}

func (h *osHost) formatSymlinkVerifyTarget(resolvedTarget string) string {
	cleanTarget := filepath.Clean(resolvedTarget)
	if fsio.IsStrictDescendant(cleanTarget, h.resolvedRepo) {
		if rel, err := filepath.Rel(h.resolvedRepo, cleanTarget); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	return cleanTarget
}

func matchesOSPackedSnapshot(snap *packedSnapshot, fi os.FileInfo, id fsio.FileIdentity) bool {
	if snap == nil || !snap.present {
		return false
	}
	return snap.osID.SameAs(id) &&
		snap.osSize == fi.Size() &&
		snap.osModTime.Equal(fi.ModTime())
}

func (h *osHost) loadPackedSnapshot(
	ctx context.Context,
	cache *packedSnapshotCache,
	format object.Format,
	ignorePath func(string, bool) bool,
	excludePackedNames func(reference.Name) bool,
) (*packedSnapshot, error) {
	packedPath := h.displayPath("packed-refs")
	fi, id, stErr := fsio.StatWithIdentity(packedPath)
	if stErr != nil {
		if errors.Is(stErr, os.ErrNotExist) {
			if cur := cache.cur.Load(); cur != nil && !cur.present {
				return cur, nil
			}
			cache.reloadMu.Lock()
			if cur := cache.cur.Load(); cur != nil && !cur.present {
				cache.reloadMu.Unlock()
				return cur, nil
			}
			if _, stErr2 := os.Stat(packedPath); errors.Is(stErr2, os.ErrNotExist) {
				cache.cur.Store(&emptyPackedSnapshot)
				cache.reloadMu.Unlock()
				return &emptyPackedSnapshot, nil
			}
			cache.reloadMu.Unlock()
			return &emptyPackedSnapshot, nil
		}
		return nil, &reference.StorageFailureError{Path: packedPath, Op: "open", Err: stErr}
	}
	if !fi.Mode().IsRegular() {
		return nil, &reference.StorageFailureError{Path: packedPath, Op: "stat", Err: errors.New("packed-refs is not a regular file")}
	}
	if cur := cache.cur.Load(); matchesOSPackedSnapshot(cur, fi, id) {
		return cur, nil
	}

	cache.reloadMu.Lock()
	defer cache.reloadMu.Unlock()

	f, err := fsio.OpenSharedRead(packedPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cache.cur.Store(&emptyPackedSnapshot)
			return &emptyPackedSnapshot, nil
		}
		return nil, &reference.StorageFailureError{Path: packedPath, Op: "open", Err: err}
	}
	defer func() { _ = f.Close() }()

	fiBefore, idBefore, oStErr := fsio.StatFileWithIdentity(f)
	if oStErr != nil {
		return nil, &reference.StorageFailureError{Path: packedPath, Op: "stat", Err: oStErr}
	}
	if !fiBefore.Mode().IsRegular() {
		return nil, &reference.StorageFailureError{Path: packedPath, Op: "stat", Err: errors.New("packed-refs is not a regular file")}
	}
	if cur := cache.cur.Load(); matchesOSPackedSnapshot(cur, fiBefore, idBefore) {
		return cur, nil
	}

	data, rErr := fsio.ReadAllSized(f, fiBefore.Size())
	if rErr != nil {
		return nil, &reference.StorageFailureError{Path: packedPath, Op: "read", Err: rErr}
	}
	fiAfter, idAfter, stErr2 := fsio.StatFileWithIdentity(f)

	pf, pErr := files.ParsePackedRefs(ctx, format, data, nil)
	if pErr != nil {
		return nil, pErr
	}
	if err := validatePackedRecordPaths(packedPath, pf.Records); err != nil {
		return nil, err
	}
	snap := &packedSnapshot{
		present:   true,
		osID:      idBefore,
		osSize:    fiBefore.Size(),
		osModTime: fiBefore.ModTime(),
		file:      pf,
		records:   buildPackedBaseMap(pf.Records, ignorePath, excludePackedNames),
	}
	if stErr2 == nil && idBefore.SameAs(idAfter) && fiBefore.Size() == fiAfter.Size() && fiBefore.ModTime().Equal(fiAfter.ModTime()) {
		cache.cur.Store(snap)
	}
	return snap, nil
}

func (h *osHost) readLockedPackedBytes(_ context.Context) ([]byte, bool, error) {
	packedPath := h.displayPath("packed-refs")
	f, err := fsio.OpenSharedRead(packedPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, &reference.StorageFailureError{Path: packedPath, Op: "open", Err: err}
	}
	defer func() { _ = f.Close() }()
	var sizeHint int64
	if fi, stErr := f.Stat(); stErr == nil && fi.Mode().IsRegular() {
		sizeHint = fi.Size()
	}
	data, rErr := fsio.ReadAllSized(f, sizeHint)
	if rErr != nil {
		return nil, false, &reference.StorageFailureError{Path: packedPath, Op: "read", Err: rErr}
	}
	return data, true, nil
}

func (h *osHost) replacePackedRefsLocked(ctx context.Context, cache *packedSnapshotCache, encoded []byte) (bool, error) {
	packedPath := h.displayPath("packed-refs")
	newPath := packedPath + ".new"
	_ = os.Remove(newPath)

	tmp, oErr := lockfile.CreateTempPath(ctx, newPath, lockfile.TempOptions{
		Perm:      h.perm,
		BaseMode:  0o666,
		NoSyncDir: true,
	})
	if oErr != nil {
		return false, mapLockfileError(oErr, newPath, "open-packed-new", reference.Name{})
	}
	defer func() { _ = tmp.Close() }()
	if _, wErr := tmp.Write(encoded); wErr != nil {
		if cErr := tmp.Cleanup(); cErr != nil {
			cw := lockfile.Classify(wErr)
			cc := lockfile.Classify(cErr)
			return false, &reference.StorageFailureError{
				Path:       newPath,
				Op:         "write-packed-new",
				Err:        cw.Cause,
				PriorErr:   cw.Cause,
				CleanupErr: cmp.Or(cc.CleanupErr, cc.Cause),
			}
		}
		return false, mapLockfileError(wErr, newPath, "write-packed-new", reference.Name{})
	}
	if pubErr := tmp.Publish(ctx, packedPath); pubErr != nil {
		return false, mapLockfileError(pubErr, packedPath, "rename-packed", reference.Name{})
	}
	cache.invalidate()
	if syncErr := fsio.SyncDir(h.cleanRoot); syncErr != nil {
		return true, &reference.OutcomeUnknownError{Subject: packedPath, Cause: syncErr}
	}
	return true, nil
}

func (h *osHost) acquireLock(ctx context.Context, targetRel string, waitBound time.Duration) (hostLock, error) {
	targetPath := h.displayPath(targetRel)
	lk, err := lockfile.AcquirePath(ctx, lockfile.LockPath(targetPath), lockfile.AcquireOptions{
		WaitBound:    waitBound,
		Perm:         h.perm,
		BaseMode:     0o666,
		CompanionPID: h.companionPID,
	})
	if err != nil {
		return nil, err
	}
	return &osHostLock{lk: lk, targetPath: targetPath}, nil
}

func (h *osHost) writeStagedAtomicNoDirSync(ctx context.Context, targetRel string, data []byte) (bool, error) {
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	targetPath := h.displayPath(targetRel)
	if err := lockfile.WriteAtomic(ctx, targetPath, data, lockfile.TempOptions{
		Perm:      h.perm,
		Suffix:    ".lock",
		NoSyncDir: true,
	}); err != nil {
		return false, mapLockfileError(err, targetPath, "write-atomic", reference.Name{})
	}
	return true, nil
}

func (h *osHost) ensureDirStep(_ context.Context, relDir string) (bool, error) {
	fullDir := h.displayPath(relDir)
	if info, err := os.Lstat(fullDir); err == nil {
		if !info.IsDir() {
			return false, &reference.StorageFailureError{Path: fullDir, Op: "mkdir", Err: fsio.NotDirError("mkdir", fullDir)}
		}
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, &reference.StorageFailureError{Path: fullDir, Op: "stat-dir", Err: err}
	}

	if err := os.Mkdir(fullDir, 0o777); err != nil {
		if errors.Is(err, os.ErrExist) {
			if info, stErr := os.Stat(fullDir); stErr == nil && info.IsDir() {
				return false, nil
			}
		}
		return false, &reference.StorageFailureError{Path: fullDir, Op: "mkdir", Err: err}
	}
	if !h.perm.IsUmask() {
		if chErr := fsio.ChmodCreatedDir(fullDir, h.perm); chErr != nil {
			return true, &reference.StorageFailureError{Path: fullDir, Op: "chmod-dir", Err: chErr}
		}
	}
	return true, nil
}

func (h *osHost) renameFile(_ context.Context, srcRel, dstRel string) error {
	return fsio.RenameReplace(h.displayPath(srcRel), h.displayPath(dstRel))
}

func (h *osHost) removeFile(_ context.Context, rel string) (bool, error) {
	err := os.Remove(h.displayPath(rel))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (h *osHost) removeEmptyDir(_ context.Context, relDir string) error {
	if relDir == "" {
		return fsio.DirNotEmptyError("rmdir", h.cleanRoot)
	}
	return fsio.RemoveEmptyDir(h.displayPath(relDir))
}

func (h *osHost) syncDir(relDir string) error {
	d := h.displayPath(relDir)
	if info, err := os.Stat(d); err != nil || !info.IsDir() {
		return nil
	}
	if err := fsio.SyncDir(d); err != nil {
		return mapLockfileError(err, d, "sync-dir", reference.Name{})
	}
	return nil
}

// ensureDirTrackingHost creates relDir and any missing ancestor directories
// within host, recording every directory whose entries changed in syncSet for
// crash-durable directory synchronization.
func ensureDirTrackingHost(
	ctx context.Context,
	host filesHost,
	relDir string,
	syncSet map[hostDirKey]struct{},
	created *[]hostDirKey,
) error {
	if relDir == "" {
		return nil
	}
	bg := context.WithoutCancel(ctx)
	if ent, exists, err := host.lstat(bg, relDir); err == nil && exists {
		if !ent.isDir() {
			return &reference.StorageFailureError{Path: host.displayPath(relDir), Op: "mkdir", Err: os.ErrExist}
		}
		return nil
	}

	parts := strings.Split(relDir, "/")
	curRel := ""
	recordedParent := false
	for _, p := range parts {
		parentRel := curRel
		if curRel == "" {
			curRel = p
		} else {
			curRel = curRel + "/" + p
		}
		didCreate, err := host.ensureDirStep(bg, curRel)
		if didCreate {
			if !recordedParent && syncSet != nil {
				syncSet[hostDirKey{host: host, relDir: parentRel}] = struct{}{}
				recordedParent = true
			}
			if created != nil {
				*created = append(*created, hostDirKey{host: host, relDir: curRel})
			}
			if syncSet != nil {
				syncSet[hostDirKey{host: host, relDir: curRel}] = struct{}{}
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// removeEmptyCreatedDirs removes still-empty directories from created in
// deepest-first order, dropping removed entries from syncSet (when non-nil)
// and recording their surviving parent directories for sync. It returns any
// entries from created that could not be removed (for example because they
// still hold an active lock file).
func removeEmptyCreatedDirs(created []hostDirKey, syncSet map[hostDirKey]struct{}) []hostDirKey {
	if len(created) == 0 {
		return nil
	}
	dirs := slices.Clone(created)
	slices.SortFunc(dirs, func(a, b hostDirKey) int {
		if len(a.relDir) != len(b.relDir) {
			return len(b.relDir) - len(a.relDir)
		}
		if c := strings.Compare(a.relDir, b.relDir); c != 0 {
			return c
		}
		return strings.Compare(a.host.orderKey(), b.host.orderKey())
	})
	bg := context.Background()
	seen := make(map[hostDirKey]struct{}, len(dirs))
	var remaining []hostDirKey
	for _, d := range dirs {
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		err := d.host.removeEmptyDir(bg, d.relDir)
		if err == nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, filetree.ErrNoEntry) {
			if syncSet != nil {
				delete(syncSet, d)
				if err == nil {
					syncSet[hostDirKey{host: d.host, relDir: relParent(d.relDir)}] = struct{}{}
				}
			}
			continue
		}
		remaining = append(remaining, d)
	}
	return remaining
}

func syncTrackedDirs(syncSet map[hostDirKey]struct{}) (string, error) {
	if len(syncSet) == 0 {
		return "", nil
	}
	dirs := make([]hostDirKey, 0, len(syncSet))
	for d := range syncSet {
		dirs = append(dirs, d)
	}
	slices.SortFunc(dirs, func(a, b hostDirKey) int {
		if len(a.relDir) != len(b.relDir) {
			return len(b.relDir) - len(a.relDir)
		}
		if c := strings.Compare(a.relDir, b.relDir); c != 0 {
			return c
		}
		return strings.Compare(a.host.orderKey(), b.host.orderKey())
	})
	for _, d := range dirs {
		if err := d.host.syncDir(d.relDir); err != nil {
			return d.host.displayPath(d.relDir), err
		}
	}
	return "", nil
}

// hasExactCasePath reports whether relPath exists under host with every
// '/'-separated path component matching exact bytewise casing in its parent
// directory listing. This prevents case-insensitive filesystems from aliasing
// differently-cased siblings when inspecting case-conflicting rename paths.
func hasExactCasePath(ctx context.Context, host filesHost, relPath string) (bool, error) {
	if relPath == "" {
		return true, nil
	}
	parts := strings.Split(relPath, "/")
	parent := ""
	for i, comp := range parts {
		entries, exists, err := host.readDir(ctx, parent)
		if err != nil {
			if fsio.IsNotDir(err) {
				return false, nil
			}
			return false, err
		}
		if !exists {
			return false, nil
		}
		needDir := i < len(parts)-1
		found := false
		for _, de := range entries {
			if de.name == comp {
				if needDir && !de.isDir() && !de.isSymlink() {
					return false, nil
				}
				found = true
				break
			}
		}
		if !found {
			return false, nil
		}
		if parent == "" {
			parent = comp
		} else {
			parent = parent + "/" + comp
		}
	}
	return true, nil
}

// commonExactRelDirPrefix returns the longest component-aligned exact-case
// directory prefix shared by a and b ("" if the first component differs).
func commonExactRelDirPrefix(a, b string) string {
	if a == "" || b == "" {
		return ""
	}
	pa := strings.Split(a, "/")
	pb := strings.Split(b, "/")
	n := min(len(pa), len(pb))
	matched := 0
	for matched < n && pa[matched] == pb[matched] {
		matched++
	}
	if matched == 0 {
		return ""
	}
	return strings.Join(pa[:matched], "/")
}

func firstPathComp(rel string) string {
	if i := strings.IndexByte(rel, '/'); i >= 0 {
		return rel[:i]
	}
	return rel
}

// childDirUnder returns the immediate child directory of parent along descendant
// (assuming isStrictRelDescendant(descendant, parent) is true).
func childDirUnder(parent, descendant string) string {
	if parent == "" {
		return firstPathComp(descendant)
	}
	rest := strings.TrimPrefix(descendant, parent+"/")
	return parent + "/" + firstPathComp(rest)
}

// lockAliasesHeldLock reports whether targetRel+".lock" resolves via OS
// case-folding to an already-held lock at heldRel+".lock" on the same host,
// distinguishing true case-aliasing on APFS/NTFS from an independent exact-case
// lock held by another writer on a case-sensitive filesystem.
func lockAliasesHeldLock(ctx context.Context, host filesHost, heldRel, targetRel string) (bool, error) {
	if heldRel == targetRel {
		return true, nil
	}
	if !strings.EqualFold(heldRel, targetRel) {
		return false, nil
	}
	targetLockRel := targetRel + ".lock"
	_, exists, stErr := host.lstat(ctx, targetLockRel)
	if stErr != nil || !exists {
		return false, stErr
	}
	exact, exactErr := hasExactCasePath(ctx, host, targetLockRel)
	if exactErr != nil {
		return false, exactErr
	}
	// If lstat found targetLockRel yet exact-case directory lookup did not,
	// the filesystem case-folded targetLockRel onto our differently-cased heldRel+".lock".
	return !exact, nil
}

// firstNonSourceEntryInDir reports the lexicographically first non-directory
// entry inside dirRel (verified at exact casing) whose relative path is not in
// allowedRels. When foldAllowed is true, allowedRels entries are matched
// case-insensitively (used when a case-insensitive filesystem placed a newly
// acquired destination lock inside an existing differently-cased directory).
// It returns "" when dirRel does not exist at exact casing or contains only
// allowed entries and directories.
func firstNonSourceEntryInDir(ctx context.Context, host filesHost, dirRel string, foldAllowed bool, allowedRels ...string) (string, error) {
	if dirRel == "" {
		return "", nil
	}
	exact, err := hasExactCasePath(ctx, host, dirRel)
	if err != nil || !exact {
		return "", err
	}
	isAllowed := func(childRel string) bool {
		for _, a := range allowedRels {
			if childRel == a || (foldAllowed && strings.EqualFold(childRel, a)) {
				return true
			}
		}
		return false
	}
	var walk func(rel string) (string, error)
	walk = func(rel string) (string, error) {
		entries, exists, rErr := host.readDir(ctx, rel)
		if rErr != nil {
			if fsio.IsNotDir(rErr) {
				return "", nil
			}
			return "", rErr
		}
		if !exists {
			return "", nil
		}
		slices.SortFunc(entries, func(a, b hostEntry) int {
			return strings.Compare(a.name, b.name)
		})
		for _, de := range entries {
			childRel := rel + "/" + de.name
			if de.isDir() {
				found, wErr := walk(childRel)
				if wErr != nil || found != "" {
					return found, wErr
				}
				continue
			}
			if isAllowed(childRel) {
				continue
			}
			return childRel, nil
		}
		return "", nil
	}
	return walk(dirRel)
}

// hasNonDirAncestorBelowHost reports whether any path component strictly between
// the store root ("") and relDir is currently a non-directory entry.
func hasNonDirAncestorBelowHost(host filesHost, relDir string) (string, bool) {
	if relDir == "" {
		return "", false
	}
	bg := context.Background()
	cur := relDir
	for cur != "" {
		if ent, exists, err := host.lstat(bg, cur); err == nil && exists && !ent.isDir() {
			return cur, true
		}
		cur = relParent(cur)
	}
	return "", false
}

// pruneEmptySubdirsBelowHost removes empty directories strictly below stopRelDir
// up to leafParentRelDir, updating syncSet for modified parent directories.
func pruneEmptySubdirsBelowHost(host filesHost, stopRelDir, leafParentRelDir string, syncSet map[hostDirKey]struct{}) {
	bg := context.Background()
	cur := leafParentRelDir
	for isStrictRelDescendant(cur, stopRelDir) {
		parent := relParent(cur)
		if rmErr := host.removeEmptyDir(bg, cur); rmErr != nil {
			if errors.Is(rmErr, os.ErrNotExist) || errors.Is(rmErr, filetree.ErrNoEntry) {
				delete(syncSet, hostDirKey{host: host, relDir: cur})
				cur = parent
				continue
			}
			return
		}
		delete(syncSet, hostDirKey{host: host, relDir: cur})
		if syncSet != nil {
			syncSet[hostDirKey{host: host, relDir: parent}] = struct{}{}
		}
		cur = parent
	}
}

func removeEmptyDirTreeHost(host filesHost, rootRel string, stepSync map[hostDirKey]struct{}) error {
	if rootRel == "" {
		return fsio.DirNotEmptyError("rmdir", host.displayPath(""))
	}
	bg := context.Background()
	entries, exists, err := host.readDir(bg, rootRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, filetree.ErrNoEntry) {
			return nil
		}
		return err
	}
	if !exists {
		return nil
	}
	for _, de := range entries {
		childRel := rootRel + "/" + de.name
		if !de.isDir() {
			return fsio.DirNotEmptyError("rmdir", host.displayPath(rootRel))
		}
		if err := removeEmptyDirTreeHost(host, childRel, stepSync); err != nil {
			return err
		}
	}
	if err := host.removeEmptyDir(bg, rootRel); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, filetree.ErrNoEntry) {
		return err
	}
	delete(stepSync, hostDirKey{host: host, relDir: rootRel})
	if stepSync != nil {
		stepSync[hostDirKey{host: host, relDir: relParent(rootRel)}] = struct{}{}
	}
	return nil
}
