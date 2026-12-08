package reffiles

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
)

type treeIdentityKey struct {
	tree filetree.Tree
}

// OpenTree opens a files-layout [*Store] (implementing [reference.Store] and
// [reflog.Store]) confined to tree without taking Close ownership of tree.
//
// All file, directory, symlink, and `.lock` operations execute strictly through
// tree's confined [filetree.Tree] operations, preserving [*filetree.OSTree]
// shared-permission rules, root-descriptor symlink confinement, and
// [filetree.Tree.Close] invalidation.
func OpenTree(ctx context.Context, tree filetree.Tree, format object.Format, opts Options) (*Store, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in OpenTree is misuse")
	}
	looseTimeout, packedTimeout, coordTimeout, err := validateOpenCommonOptions("<tree>", format, opts)
	if err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, &reference.StorageFailureError{Path: "<tree>", Op: "open", Err: os.ErrInvalid}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	rootEntries, err := tree.ReadDir(ctx, "")
	if err != nil {
		return nil, mapTreeErrorToReference(err, "<tree>", "readdir")
	}

	hostRoot, hasHostRoot, err := filetree.ResolveHostRoot(ctx, tree)
	if err != nil {
		return nil, err
	}

	var cleanRoot, canonicalRoot, resolvedRepo, boundary string
	if hasHostRoot && hostRoot != "" {
		cleanRoot = filepath.Clean(hostRoot)
		canonicalRoot = cleanRoot
		if abs, absErr := filepath.Abs(cleanRoot); absErr == nil {
			canonicalRoot = abs
		}
		if eval, evErr := filepath.EvalSymlinks(canonicalRoot); evErr == nil {
			canonicalRoot = eval
		}
		resolvedRepo = cleanRoot
		if opts.RepoDir != "" {
			resolvedRepo = filepath.Clean(opts.RepoDir)
		}
		if evalRepo, rErr := filepath.EvalSymlinks(resolvedRepo); rErr == nil {
			resolvedRepo = evalRepo
		}
		if opts.AccessBoundary != "" {
			if resolvedBound, bErr := filepath.EvalSymlinks(opts.AccessBoundary); bErr == nil {
				boundary = resolvedBound
			} else {
				boundary = filepath.Clean(opts.AccessBoundary)
			}
		}
	}

	var caseInsensitive bool
	switch opts.CaseSensitivity {
	case CaseSensitive:
		caseInsensitive = false
	case CaseInsensitive:
		caseInsensitive = true
	default:
		caseInsensitive = probeTreeCaseInsensitive(ctx, tree, rootEntries, cleanRoot, hasHostRoot)
	}

	th := &treeHost{
		tree:           tree,
		cleanRoot:      cleanRoot,
		canonicalRoot:  canonicalRoot,
		resolvedRepo:   resolvedRepo,
		accessBoundary: boundary,
		perm:           opts.Perm,
		companionPID:   opts.CompanionPID,
	}
	return openWithHost(ctx, th, caseInsensitive, format, opts, looseTimeout, packedTimeout, coordTimeout)
}

func probeTreeCaseInsensitive(
	ctx context.Context,
	tree filetree.Tree,
	rootEntries []filetree.EntryInfo,
	cleanHostRoot string,
	hasHostRoot bool,
) bool {
	existing := make(map[string]struct{}, len(rootEntries))
	for _, e := range rootEntries {
		existing[e.Name] = struct{}{}
	}
	for _, e := range rootEntries {
		flipped, ok := flipFirstASCIILetter(e.Name)
		if !ok {
			continue
		}
		if _, collision := existing[flipped]; collision {
			continue
		}
		origInfo, err1 := tree.Lstat(ctx, e.Name)
		flipInfo, err2 := tree.Lstat(ctx, flipped)
		if err1 == nil && err2 == nil && filetree.SameFile(origInfo, flipInfo) {
			return true
		}
		return false
	}
	if hasHostRoot && cleanHostRoot != "" {
		if _, rootID, err := fsio.StatWithIdentity(cleanHostRoot); err == nil {
			return probeCaseInsensitiveReadOnly(cleanHostRoot, rootID, nil)
		}
	}
	return false
}

type treeHost struct {
	tree           filetree.Tree
	cleanRoot      string
	canonicalRoot  string
	resolvedRepo   string
	accessBoundary string
	perm           fsio.SharedPerm
	companionPID   int
	order          string
	fallbackOwner  *sharedState
}

func (h *treeHost) bindShared(sh *sharedState) {
	h.fallbackOwner = sh
	if h.canonicalRoot != "" {
		h.order = h.canonicalRoot
	} else {
		h.order = filetree.CanonicalOrderKey(h.tree, sh)
	}
}

func (h *treeHost) rootDir() string  { return h.cleanRoot }
func (h *treeHost) repoDir() string  { return h.resolvedRepo }
func (h *treeHost) orderKey() string { return h.order }

func (h *treeHost) storeIdentity() reference.StoreID {
	if h.canonicalRoot != "" {
		return reference.StoreIDFrom(storeIdentityKey{root: h.canonicalRoot})
	}
	if reflect.ValueOf(h.tree).Comparable() {
		return reference.StoreIDFrom(treeIdentityKey{tree: h.tree})
	}
	return reference.StoreIDFrom(h.fallbackOwner)
}

func (h *treeHost) displayPath(rel string) string {
	if h.cleanRoot != "" {
		if rel == "" {
			return h.cleanRoot
		}
		return filepath.Join(h.cleanRoot, filepath.FromSlash(rel))
	}
	if rel == "" {
		return "<tree>"
	}
	return rel
}

func (h *treeHost) displayLockPath(targetRel string) string {
	if h.cleanRoot != "" {
		return lockfile.LockPath(h.displayPath(targetRel))
	}
	return targetRel + ".lock"
}

func (h *treeHost) writeOpts(createParents bool) filetree.WriteOptions {
	ownerOnly := h.perm.Kind == fsio.SharedPermExact && h.perm.Mode&0o077 == 0
	return filetree.WriteOptions{
		OwnerOnly:     ownerOnly,
		CreateParents: createParents,
	}
}

func (h *treeHost) checkResolvedBoundary(origRel, resolvedRel string) error {
	if h.canonicalRoot != "" && h.accessBoundary != "" {
		resolvedAbs := filepath.Join(h.canonicalRoot, filepath.FromSlash(resolvedRel))
		if !fsio.IsPathWithinRoot(resolvedAbs, h.accessBoundary) {
			return &reference.StorageFailureError{
				Path: h.displayPath(origRel),
				Op:   "access-boundary",
				Err:  os.ErrPermission,
			}
		}
	}
	return nil
}

func treeEntryInfoToHostEntry(info filetree.EntryInfo) hostEntry {
	kind := hostEntryOther
	switch info.Kind {
	case filetree.KindRegular:
		kind = hostEntryRegular
	case filetree.KindDirectory:
		kind = hostEntryDir
	case filetree.KindSymlink:
		kind = hostEntrySymlink
	}
	return hostEntry{
		name: info.Name,
		kind: kind,
		mode: info.Mode,
		size: int64(info.Size),
	}
}

func (h *treeHost) lstat(ctx context.Context, rel string) (hostEntry, bool, error) {
	info, err := h.tree.Lstat(ctx, rel)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return hostEntry{}, false, nil
		}
		return hostEntry{}, false, mapTreeErrorToReference(err, h.displayPath(rel), "lstat")
	}
	return treeEntryInfoToHostEntry(info), true, nil
}

func (h *treeHost) statRegularSize(ctx context.Context, rel string) (int64, bool, error) {
	info, err := h.tree.Lstat(ctx, rel)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, mapTreeErrorToReference(err, h.displayPath(rel), "stat")
	}
	if info.Kind == filetree.KindSymlink {
		linkText, rlErr := h.tree.Readlink(ctx, rel)
		if rlErr != nil {
			if errors.Is(rlErr, filetree.ErrNoEntry) || errors.Is(rlErr, os.ErrNotExist) {
				return 0, false, nil
			}
			return 0, false, mapTreeErrorToReference(rlErr, h.displayPath(rel), "stat")
		}
		data, state, _, sErr := h.resolveLooseSymlink(ctx, rel, linkText)
		if sErr != nil {
			return 0, false, sErr
		}
		switch state {
		case symlinkResolvedRegular:
			return int64(len(data)), true, nil
		case symlinkDanglingOrLoop, symlinkDisappeared:
			return 0, false, nil
		default:
			return 0, false, &reference.StorageFailureError{
				Path: h.displayPath(rel),
				Op:   "stat",
				Err:  errors.New(rel + " is not a regular file"),
			}
		}
	}
	if info.Kind != filetree.KindRegular {
		return 0, false, &reference.StorageFailureError{
			Path: h.displayPath(rel),
			Op:   "stat",
			Err:  errors.New(rel + " is not a regular file"),
		}
	}
	return int64(info.Size), true, nil
}

func (h *treeHost) readDir(ctx context.Context, relDir string) ([]hostEntry, bool, error) {
	entries, err := h.tree.ReadDir(ctx, relDir)
	if err != nil {
		if relDir != "" && (errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist)) {
			return nil, false, nil
		}
		return nil, false, mapTreeErrorToReference(err, h.displayPath(relDir), "readdir")
	}
	out := make([]hostEntry, len(entries))
	for i, de := range entries {
		out[i] = treeEntryInfoToHostEntry(de)
	}
	return out, true, nil
}

func (h *treeHost) readFile(ctx context.Context, rel string) ([]byte, bool, error) {
	data, err := h.tree.ReadFile(ctx, rel)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			if info, lErr := h.tree.Lstat(ctx, rel); lErr == nil {
				if info.Kind == filetree.KindDirectory {
					return nil, false, fsio.DirNotEmptyError("read", h.displayPath(rel))
				}
				return nil, false, os.ErrInvalid
			}
			return nil, false, nil
		}
		return nil, false, mapTreeErrorToReference(err, h.displayPath(rel), "read")
	}
	return data, true, nil
}

func (h *treeHost) readlink(ctx context.Context, rel string) (string, bool, error) {
	target, err := h.tree.Readlink(ctx, rel)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, mapTreeErrorToReference(err, h.displayPath(rel), "readlink")
	}
	return target, true, nil
}

func (h *treeHost) readRootRegularOrFollowedSymlink(ctx context.Context, baseName string) ([]byte, bool, error) {
	info, stErr := h.tree.Lstat(ctx, baseName)
	if stErr != nil {
		if errors.Is(stErr, filetree.ErrNoEntry) || errors.Is(stErr, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, mapTreeErrorToReference(stErr, h.displayPath(baseName), "lstat-root")
	}
	switch info.Kind {
	case filetree.KindRegular:
		if bErr := h.checkResolvedBoundary(baseName, baseName); bErr != nil {
			return nil, false, bErr
		}
		data, rErr := h.tree.ReadFile(ctx, baseName)
		if rErr != nil {
			if errors.Is(rErr, filetree.ErrNoEntry) || errors.Is(rErr, os.ErrNotExist) {
				return nil, false, nil
			}
			return nil, false, mapTreeErrorToReference(rErr, h.displayPath(baseName), "read-root")
		}
		return data, true, nil
	case filetree.KindSymlink:
		linkText, rlErr := h.tree.Readlink(ctx, baseName)
		if rlErr != nil {
			if errors.Is(rlErr, filetree.ErrNoEntry) || errors.Is(rlErr, os.ErrNotExist) {
				return nil, false, nil
			}
			return nil, false, mapTreeErrorToReference(rlErr, h.displayPath(baseName), "readlink-root")
		}
		data, state, _, sErr := h.resolveLooseSymlink(ctx, baseName, linkText)
		if sErr != nil {
			return nil, false, sErr
		}
		if state != symlinkResolvedRegular {
			return nil, false, nil
		}
		return data, true, nil
	default:
		return nil, false, nil
	}
}

func (h *treeHost) resolveLooseSymlink(ctx context.Context, rel, linkText string) ([]byte, looseSymlinkState, string, error) {
	res, opErr := h.resolveTreeSymlinkForensic(ctx, rel, linkText)
	if opErr != nil {
		if res.disappeared {
			return nil, symlinkDisappeared, "", nil
		}
		return nil, 0, "", opErr
	}
	if res.disappeared {
		return nil, symlinkDisappeared, "", nil
	}
	if res.failDetail != "" {
		return nil, symlinkDanglingOrLoop, res.failDetail, nil
	}
	if res.resolvedTarget == "" {
		return nil, symlinkTargetDir, "", nil
	}
	tfi, stErr := h.tree.Lstat(ctx, res.resolvedTarget)
	if stErr != nil {
		if errors.Is(stErr, filetree.ErrNoEntry) || errors.Is(stErr, os.ErrNotExist) {
			return nil, symlinkDisappeared, "", nil
		}
		return nil, 0, "", mapTreeErrorToReference(stErr, h.displayPath(rel), "stat-symlink")
	}
	if tfi.Kind == filetree.KindDirectory {
		return nil, symlinkTargetDir, "", nil
	}
	if tfi.Kind != filetree.KindRegular {
		return nil, symlinkTargetNonRegular, "loose reference target is not a regular file", nil
	}
	data, rErr := h.tree.ReadFile(ctx, res.resolvedTarget)
	if rErr != nil {
		if errors.Is(rErr, filetree.ErrNoEntry) || errors.Is(rErr, os.ErrNotExist) {
			return nil, symlinkDisappeared, "", nil
		}
		return nil, 0, "", mapTreeErrorToReference(rErr, h.displayPath(rel), "read-symlink")
	}
	return data, symlinkResolvedRegular, "", nil
}

func (h *treeHost) resolveForensicSymlink(ctx context.Context, rel, linkText string) (forensicSymlinkResult, error) {
	return h.resolveTreeSymlinkForensic(ctx, rel, linkText)
}

func (h *treeHost) resolveTreeSymlinkForensic(ctx context.Context, rel, linkText string) (forensicSymlinkResult, error) {
	dispPath := h.displayPath(rel)
	if linkText == "" {
		ev := fmt.Sprintf("link=%q reason=empty symlink target", linkText)
		return forensicSymlinkResult{
			failDetail:   "empty symlink target",
			failEvidence: []byte(ev),
		}, nil
	}
	if strings.HasPrefix(linkText, "/") || strings.IndexByte(linkText, 0) >= 0 {
		return forensicSymlinkResult{}, &reference.StorageFailureError{
			Path: dispPath,
			Op:   "access-boundary",
			Err:  os.ErrPermission,
		}
	}

	var dirParts []string
	if parent := relParent(rel); parent != "" {
		dirParts = strings.Split(parent, "/")
	}
	remaining := linkText
	hops := 0

	for remaining != "" {
		var comp, rest string
		if sep := strings.IndexByte(remaining, '/'); sep >= 0 {
			comp = remaining[:sep]
			rest = strings.TrimLeft(remaining[sep+1:], "/")
		} else {
			comp = remaining
			rest = ""
		}

		if comp == "" || comp == "." {
			remaining = rest
			continue
		}
		if comp == ".." {
			if len(dirParts) == 0 {
				return forensicSymlinkResult{}, &reference.StorageFailureError{
					Path: dispPath,
					Op:   "access-boundary",
					Err:  os.ErrPermission,
				}
			}
			curRel := strings.Join(dirParts, "/")
			fi, stErr := h.tree.Lstat(ctx, curRel)
			if stErr != nil {
				if errors.Is(stErr, filetree.ErrNoEntry) || errors.Is(stErr, os.ErrNotExist) {
					ev := fmt.Sprintf("link=%q component=%q: %v", linkText, curRel, stErr)
					return forensicSymlinkResult{
						failDetail:   fmt.Sprintf("symlink path component %q cannot be traversed: %v", curRel, stErr),
						failEvidence: []byte(ev),
					}, nil
				}
				return forensicSymlinkResult{}, mapTreeErrorToReference(stErr, h.displayPath(curRel), "lstat-symlink-step")
			}
			if fi.Kind != filetree.KindDirectory {
				ev := fmt.Sprintf("link=%q component=%q: not a directory", linkText, curRel)
				return forensicSymlinkResult{
					failDetail:   fmt.Sprintf("symlink path component %q is not a directory", curRel),
					failEvidence: []byte(ev),
				}, nil
			}
			dirParts = dirParts[:len(dirParts)-1]
			remaining = rest
			continue
		}

		nextRel := comp
		if len(dirParts) > 0 {
			nextRel = strings.Join(dirParts, "/") + "/" + comp
		}
		fi, stErr := h.tree.Lstat(ctx, nextRel)
		if stErr != nil {
			if errors.Is(stErr, filetree.ErrNoEntry) || errors.Is(stErr, os.ErrNotExist) {
				curDir := strings.Join(dirParts, "/")
				if curDir != "" {
					if pfi, pErr := h.tree.Lstat(ctx, curDir); pErr == nil && pfi.Kind != filetree.KindDirectory {
						ev := fmt.Sprintf("link=%q notdir=%q", linkText, curDir)
						return forensicSymlinkResult{
							failDetail:   fmt.Sprintf("symlink path component %q is not a directory", curDir),
							failEvidence: []byte(ev),
						}, nil
					}
				}
				ev := fmt.Sprintf("link=%q missing=%q", linkText, nextRel)
				return forensicSymlinkResult{
					failDetail:   fmt.Sprintf("symlink target component %q does not exist", nextRel),
					failEvidence: []byte(ev),
				}, nil
			}
			if _, goneErr := h.tree.Lstat(context.WithoutCancel(ctx), rel); errors.Is(goneErr, filetree.ErrNoEntry) || errors.Is(goneErr, os.ErrNotExist) {
				return forensicSymlinkResult{disappeared: true}, nil
			}
			return forensicSymlinkResult{}, mapTreeErrorToReference(stErr, h.displayPath(nextRel), "lstat-symlink-step")
		}

		if fi.Kind == filetree.KindSymlink {
			hops++
			if hops > maxInspectSymlinkHops {
				ev := fmt.Sprintf("link=%q loop=%q hops=%d", linkText, nextRel, hops)
				return forensicSymlinkResult{
					failDetail:   fmt.Sprintf("symlink loop exceeding %d hops at %q", maxInspectSymlinkHops, nextRel),
					failEvidence: []byte(ev),
				}, nil
			}
			hopText, rlErr := h.tree.Readlink(ctx, nextRel)
			if rlErr != nil {
				if errors.Is(rlErr, filetree.ErrNoEntry) || errors.Is(rlErr, os.ErrNotExist) {
					ev := fmt.Sprintf("link=%q missing=%q", linkText, nextRel)
					return forensicSymlinkResult{
						failDetail:   fmt.Sprintf("symlink target component %q disappeared", nextRel),
						failEvidence: []byte(ev),
					}, nil
				}
				return forensicSymlinkResult{}, mapTreeErrorToReference(rlErr, h.displayPath(nextRel), "readlink-hop")
			}
			if hopText == "" {
				ev := fmt.Sprintf("link=%q empty_hop=%q", linkText, nextRel)
				return forensicSymlinkResult{
					failDetail:   fmt.Sprintf("empty symlink target at %q", nextRel),
					failEvidence: []byte(ev),
				}, nil
			}
			if strings.HasPrefix(hopText, "/") || strings.IndexByte(hopText, 0) >= 0 {
				return forensicSymlinkResult{}, &reference.StorageFailureError{
					Path: dispPath,
					Op:   "access-boundary",
					Err:  os.ErrPermission,
				}
			}
			if rest != "" {
				remaining = hopText + "/" + rest
			} else {
				remaining = hopText
			}
			continue
		}

		if rest != "" && fi.Kind != filetree.KindDirectory {
			ev := fmt.Sprintf("link=%q notdir=%q", linkText, nextRel)
			return forensicSymlinkResult{
				failDetail:   fmt.Sprintf("symlink path component %q is not a directory", nextRel),
				failEvidence: []byte(ev),
			}, nil
		}
		dirParts = append(dirParts, comp)
		remaining = rest
	}

	resolvedRel := strings.Join(dirParts, "/")
	if bErr := h.checkResolvedBoundary(rel, resolvedRel); bErr != nil {
		return forensicSymlinkResult{}, bErr
	}
	return forensicSymlinkResult{resolvedTarget: resolvedRel}, nil
}

func (h *treeHost) formatSymlinkVerifyTarget(resolvedRel string) string {
	if h.canonicalRoot != "" && h.resolvedRepo != "" && h.resolvedRepo != h.canonicalRoot {
		cleanTarget := filepath.Join(h.canonicalRoot, filepath.FromSlash(resolvedRel))
		if fsio.IsStrictDescendant(cleanTarget, h.resolvedRepo) {
			if rel, err := filepath.Rel(h.resolvedRepo, cleanTarget); err == nil {
				return filepath.ToSlash(rel)
			}
		}
	}
	return resolvedRel
}

func matchesTreeEntryIdentity(a, b filetree.EntryInfo) bool {
	if !a.HasIdentity || !b.HasIdentity {
		return false
	}
	if !filetree.SameFile(a, b) || a.Size != b.Size || a.HasModTime != b.HasModTime {
		return false
	}
	if b.HasModTime && !a.ModTime.Equal(b.ModTime) {
		return false
	}
	return true
}

func matchesTreePackedSnapshot(snap *packedSnapshot, info filetree.EntryInfo) bool {
	if snap == nil || !snap.present {
		return false
	}
	return matchesTreeEntryIdentity(snap.treeInfo, info)
}

func (h *treeHost) loadSymlinkPackedSnapshot(
	ctx context.Context,
	dispPath string,
	format object.Format,
	ignorePath func(string, bool) bool,
	excludePackedNames func(reference.Name) bool,
) (*packedSnapshot, error) {
	linkText, rlErr := h.tree.Readlink(ctx, "packed-refs")
	if rlErr != nil {
		if errors.Is(rlErr, filetree.ErrNoEntry) || errors.Is(rlErr, os.ErrNotExist) {
			return &emptyPackedSnapshot, nil
		}
		return nil, mapTreeErrorToReference(rlErr, dispPath, "open")
	}
	data, state, _, sErr := h.resolveLooseSymlink(ctx, "packed-refs", linkText)
	if sErr != nil {
		return nil, sErr
	}
	switch state {
	case symlinkDanglingOrLoop, symlinkDisappeared:
		return &emptyPackedSnapshot, nil
	case symlinkResolvedRegular:
		pf, pErr := files.ParsePackedRefs(ctx, format, data, nil)
		if pErr != nil {
			return nil, pErr
		}
		if err := validatePackedRecordPaths(dispPath, pf.Records); err != nil {
			return nil, err
		}
		return &packedSnapshot{
			present: true,
			file:    pf,
			records: buildPackedBaseMap(pf.Records, ignorePath, excludePackedNames),
		}, nil
	default:
		return nil, &reference.StorageFailureError{Path: dispPath, Op: "stat", Err: errors.New("packed-refs is not a regular file")}
	}
}

func (h *treeHost) loadPackedSnapshot(
	ctx context.Context,
	cache *packedSnapshotCache,
	format object.Format,
	ignorePath func(string, bool) bool,
	excludePackedNames func(reference.Name) bool,
) (*packedSnapshot, error) {
	dispPath := h.displayPath("packed-refs")
	info, stErr := h.tree.Lstat(ctx, "packed-refs")
	if stErr != nil {
		if errors.Is(stErr, filetree.ErrNoEntry) || errors.Is(stErr, os.ErrNotExist) {
			if cur := cache.cur.Load(); cur != nil && !cur.present {
				return cur, nil
			}
			cache.reloadMu.Lock()
			if cur := cache.cur.Load(); cur != nil && !cur.present {
				cache.reloadMu.Unlock()
				return cur, nil
			}
			if _, stErr2 := h.tree.Lstat(ctx, "packed-refs"); errors.Is(stErr2, filetree.ErrNoEntry) || errors.Is(stErr2, os.ErrNotExist) {
				cache.cur.Store(&emptyPackedSnapshot)
				cache.reloadMu.Unlock()
				return &emptyPackedSnapshot, nil
			}
			cache.reloadMu.Unlock()
			return &emptyPackedSnapshot, nil
		}
		return nil, mapTreeErrorToReference(stErr, dispPath, "open")
	}

	if info.Kind == filetree.KindSymlink {
		return h.loadSymlinkPackedSnapshot(ctx, dispPath, format, ignorePath, excludePackedNames)
	}
	if info.Kind != filetree.KindRegular {
		return nil, &reference.StorageFailureError{Path: dispPath, Op: "stat", Err: errors.New("packed-refs is not a regular file")}
	}

	if cur := cache.cur.Load(); matchesTreePackedSnapshot(cur, info) {
		return cur, nil
	}

	cache.reloadMu.Lock()
	defer cache.reloadMu.Unlock()

	infoBefore, bErr := h.tree.Lstat(ctx, "packed-refs")
	if bErr != nil {
		if errors.Is(bErr, filetree.ErrNoEntry) || errors.Is(bErr, os.ErrNotExist) {
			cache.cur.Store(&emptyPackedSnapshot)
			return &emptyPackedSnapshot, nil
		}
		return nil, mapTreeErrorToReference(bErr, dispPath, "open")
	}
	if infoBefore.Kind == filetree.KindSymlink {
		return h.loadSymlinkPackedSnapshot(ctx, dispPath, format, ignorePath, excludePackedNames)
	}
	if infoBefore.Kind != filetree.KindRegular {
		return nil, &reference.StorageFailureError{Path: dispPath, Op: "stat", Err: errors.New("packed-refs is not a regular file")}
	}
	if cur := cache.cur.Load(); matchesTreePackedSnapshot(cur, infoBefore) {
		return cur, nil
	}

	data, rErr := h.tree.ReadFile(ctx, "packed-refs")
	if rErr != nil {
		if errors.Is(rErr, filetree.ErrNoEntry) || errors.Is(rErr, os.ErrNotExist) {
			cache.cur.Store(&emptyPackedSnapshot)
			return &emptyPackedSnapshot, nil
		}
		return nil, mapTreeErrorToReference(rErr, dispPath, "read")
	}
	infoAfter, aErr := h.tree.Lstat(ctx, "packed-refs")

	pf, pErr := files.ParsePackedRefs(ctx, format, data, nil)
	if pErr != nil {
		return nil, pErr
	}
	if err := validatePackedRecordPaths(dispPath, pf.Records); err != nil {
		return nil, err
	}
	snap := &packedSnapshot{
		present:  true,
		treeInfo: infoBefore,
		file:     pf,
		records:  buildPackedBaseMap(pf.Records, ignorePath, excludePackedNames),
	}
	if aErr == nil && infoAfter.Kind == filetree.KindRegular && matchesTreeEntryIdentity(infoBefore, infoAfter) {
		cache.cur.Store(snap)
	}
	return snap, nil
}

func (h *treeHost) readLockedPackedBytes(ctx context.Context) ([]byte, bool, error) {
	dispPath := h.displayPath("packed-refs")
	info, stErr := h.tree.Lstat(ctx, "packed-refs")
	if stErr != nil {
		if errors.Is(stErr, filetree.ErrNoEntry) || errors.Is(stErr, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, mapTreeErrorToReference(stErr, dispPath, "open")
	}
	if info.Kind == filetree.KindSymlink {
		linkText, rlErr := h.tree.Readlink(ctx, "packed-refs")
		if rlErr != nil {
			if errors.Is(rlErr, filetree.ErrNoEntry) || errors.Is(rlErr, os.ErrNotExist) {
				return nil, false, nil
			}
			return nil, false, mapTreeErrorToReference(rlErr, dispPath, "open")
		}
		data, state, _, sErr := h.resolveLooseSymlink(ctx, "packed-refs", linkText)
		if sErr != nil {
			return nil, false, sErr
		}
		if state == symlinkDanglingOrLoop || state == symlinkDisappeared {
			return nil, false, nil
		}
		if state != symlinkResolvedRegular {
			return nil, false, &reference.StorageFailureError{Path: dispPath, Op: "open", Err: errors.New("packed-refs is not a regular file")}
		}
		return data, true, nil
	}
	if info.Kind != filetree.KindRegular {
		return nil, false, &reference.StorageFailureError{Path: dispPath, Op: "open", Err: errors.New("packed-refs is not a regular file")}
	}
	data, rErr := h.tree.ReadFile(ctx, "packed-refs")
	if rErr != nil {
		if errors.Is(rErr, filetree.ErrNoEntry) || errors.Is(rErr, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, mapTreeErrorToReference(rErr, dispPath, "read")
	}
	return data, true, nil
}

func (h *treeHost) replacePackedRefsLocked(ctx context.Context, cache *packedSnapshotCache, encoded []byte) (bool, error) {
	packedDisp := h.displayPath("packed-refs")
	newDisp := h.displayPath("packed-refs.new")
	_, _ = h.removeFile(context.WithoutCancel(ctx), "packed-refs.new")

	if ren, ok := filetree.UnwrapAs[filetree.Renamer](h.tree); ok && ren != nil {
		if aErr := h.tree.AddFile(ctx, "packed-refs.new", encoded, h.writeOpts(false)); aErr != nil {
			return false, mapTreeErrorToReference(aErr, newDisp, "write-packed-new")
		}
		if rErr := ren.Rename(ctx, "packed-refs.new", "packed-refs", true); rErr != nil {
			_, _ = h.removeFile(context.WithoutCancel(ctx), "packed-refs.new")
			var oue *filetree.OutcomeUnknownError
			renamed := errors.As(rErr, &oue) && oue != nil && oue.RenameCompleted
			if renamed {
				cache.invalidate()
			}
			return renamed, mapTreeErrorToReference(rErr, packedDisp, "rename-packed")
		}
		cache.invalidate()
		return true, nil
	}

	if pErr := h.tree.PublishFile(ctx, "packed-refs", encoded, h.writeOpts(false)); pErr != nil {
		var oue *filetree.OutcomeUnknownError
		renamed := errors.As(pErr, &oue) && oue != nil && oue.RenameCompleted
		if renamed {
			cache.invalidate()
		}
		return renamed, mapTreeErrorToReference(pErr, packedDisp, "rename-packed")
	}
	cache.invalidate()
	return true, nil
}

type treeHostLock struct {
	host      *treeHost
	lk        filetree.FileLock
	targetRel string
}

func (l *treeHostLock) LockPath() string {
	return cmp.Or(l.host.displayLockPath(l.targetRel), l.lk.LockPath())
}

func (l *treeHostLock) Write(p []byte) (int, error) {
	return l.lk.Write(p)
}

func (l *treeHostLock) Commit(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		_ = l.lk.Rollback()
		return err
	}
	if err := l.lk.Sync(); err != nil {
		_ = l.lk.Rollback()
		return err
	}
	return l.lk.Commit()
}

func (l *treeHostLock) Rollback() error {
	return l.lk.Rollback()
}

type treeSiblingLock struct {
	host      *treeHost
	targetRel string
	lockRel   string
	lockInfo  filetree.EntryInfo
	opts      filetree.WriteOptions

	mu     sync.Mutex
	buf    bytes.Buffer
	closed bool
}

func (l *treeSiblingLock) LockPath() string {
	return l.host.displayLockPath(l.targetRel)
}

func (l *treeSiblingLock) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, &filetree.StorageFailureError{Path: l.lockRel, Op: "write-lock", Err: os.ErrClosed}
	}
	return l.buf.Write(p)
}

func (l *treeSiblingLock) verifyOwnedFenceLocked() bool {
	curInfo, stErr := l.host.tree.Lstat(context.Background(), l.lockRel)
	if stErr != nil || curInfo.Kind != filetree.KindRegular {
		return false
	}
	if l.lockInfo.HasIdentity && curInfo.HasIdentity && !filetree.SameFile(l.lockInfo, curInfo) {
		return false
	}
	return true
}

func (l *treeSiblingLock) unlinkOwnedLocked() {
	if l.verifyOwnedFenceLocked() {
		_ = l.host.tree.Remove(context.Background(), l.lockRel)
	}
}

func (l *treeSiblingLock) Commit(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return &filetree.StorageFailureError{Path: l.targetRel, Op: "commit-lock", Err: os.ErrClosed}
	}
	if err := checkContext(ctx); err != nil {
		l.unlinkOwnedLocked()
		l.closed = true
		return err
	}
	if !l.verifyOwnedFenceLocked() {
		l.closed = true
		return &filetree.StorageFailureError{Path: l.lockRel, Op: "verify-lock-fence", Err: errors.New("lock file replaced or removed")}
	}
	if tInfo, tErr := l.host.tree.Lstat(ctx, l.targetRel); tErr == nil && tInfo.Kind == filetree.KindDirectory {
		l.unlinkOwnedLocked()
		l.closed = true
		return &filetree.EntryExistsError{Path: l.targetRel}
	}
	payload := bytes.Clone(l.buf.Bytes())
	if ren, ok := filetree.UnwrapAs[filetree.Renamer](l.host.tree); ok && ren != nil {
		if pErr := l.host.tree.PublishFile(ctx, l.lockRel, payload, l.opts); pErr != nil {
			if filetree.Classify(pErr).RenameCompleted {
				if b, rErr := l.host.tree.ReadFile(context.Background(), l.lockRel); rErr == nil && bytes.Equal(b, payload) {
					_ = l.host.tree.Remove(context.Background(), l.lockRel)
				}
			} else {
				l.unlinkOwnedLocked()
			}
			l.closed = true
			return pErr
		}
		if newInfo, stErr := l.host.tree.Lstat(context.Background(), l.lockRel); stErr == nil {
			l.lockInfo = newInfo
		}
		if rErr := ren.Rename(ctx, l.lockRel, l.targetRel, true); rErr != nil {
			if !filetree.Classify(rErr).RenameCompleted {
				l.unlinkOwnedLocked()
			}
			l.closed = true
			return rErr
		}
		l.closed = true
		return nil
	}
	if pErr := l.host.tree.PublishFile(ctx, l.targetRel, payload, l.opts); pErr != nil {
		l.unlinkOwnedLocked()
		l.closed = true
		return pErr
	}
	l.unlinkOwnedLocked()
	l.closed = true
	return nil
}

func (l *treeSiblingLock) Rollback() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.unlinkOwnedLocked()
	l.closed = true
	return nil
}

func (h *treeHost) acquireDirSiblingLock(ctx context.Context, targetRel string, deadline time.Time) (hostLock, error) {
	lockRel := targetRel + ".lock"
	backoff := time.Millisecond
	for {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		aErr := h.tree.AddFile(ctx, lockRel, nil, filetree.WriteOptions{OwnerOnly: true})
		if aErr == nil {
			lockInfo, _ := h.tree.Lstat(context.WithoutCancel(ctx), lockRel)
			return &treeSiblingLock{
				host:      h,
				targetRel: targetRel,
				lockRel:   lockRel,
				lockInfo:  lockInfo,
				opts:      h.writeOpts(false),
			}, nil
		}
		var oue *filetree.OutcomeUnknownError
		if errors.As(aErr, &oue) && oue != nil && oue.RenameCompleted {
			_ = h.tree.Remove(context.WithoutCancel(ctx), lockRel)
			return nil, aErr
		}
		var sfe *filetree.StorageFailureError
		if errors.As(aErr, &sfe) && sfe != nil && sfe.Err == nil && sfe.CleanupErr != nil {
			_ = h.tree.Remove(context.WithoutCancel(ctx), lockRel)
			return nil, aErr
		}
		if !errors.Is(aErr, filetree.ErrEntryExists) {
			return nil, aErr
		}
		if lInfo, stErr := h.tree.Lstat(ctx, lockRel); stErr == nil {
			if lInfo.Kind == filetree.KindSymlink {
				return nil, &filetree.OutsideRootError{Path: lockRel, Reason: "lock path is a symbolic link"}
			}
			if lInfo.Kind == filetree.KindDirectory {
				return nil, &filetree.EntryExistsError{Path: lockRel}
			}
		}
		waited, wErr := lockfile.WaitBackoff(ctx, deadline, &backoff)
		if wErr != nil {
			return nil, wErr
		}
		if !waited {
			return nil, &filetree.LockHeldError{Path: lockRel}
		}
	}
}

func (h *treeHost) acquireLock(ctx context.Context, targetRel string, waitBound time.Duration) (hostLock, error) {
	deadline := time.Now().Add(waitBound)
	lockRel := targetRel + ".lock"
	backoff := time.Millisecond
	for {
		rem := time.Duration(0)
		if waitBound > 0 {
			rem = max(0, time.Until(deadline))
		}
		opts := filetree.LockOptions{
			WriteOptions: h.writeOpts(false),
			WaitBound:    rem,
			CompanionPID: h.companionPID,
		}
		lk, err := h.tree.LockFile(ctx, targetRel, opts)
		if err == nil {
			return &treeHostLock{host: h, lk: lk, targetRel: targetRel}, nil
		}
		if !errors.Is(err, filetree.ErrEntryExists) {
			return nil, err
		}
		if lInfo, lErr := h.tree.Lstat(ctx, lockRel); lErr == nil && lInfo.Kind == filetree.KindDirectory {
			return nil, err
		}
		_ = removeEmptyDirTreeHost(h, targetRel, nil)
		tInfo, tErr := h.tree.Lstat(ctx, targetRel)
		if tErr == nil && tInfo.Kind == filetree.KindDirectory {
			return h.acquireDirSiblingLock(ctx, targetRel, deadline)
		}
		if tErr != nil && !errors.Is(tErr, filetree.ErrNoEntry) && !errors.Is(tErr, os.ErrNotExist) {
			return nil, tErr
		}

		// targetRel disappeared or transitioned to a non-directory entry between
		// LockFile and Lstat; retry LockFile immediately, bounding any repeated
		// directory race with WaitBackoff / deadline.
		rem = 0
		if waitBound > 0 {
			rem = max(0, time.Until(deadline))
		}
		opts.WaitBound = rem
		lk2, err2 := h.tree.LockFile(ctx, targetRel, opts)
		if err2 == nil {
			return &treeHostLock{host: h, lk: lk2, targetRel: targetRel}, nil
		}
		if !errors.Is(err2, filetree.ErrEntryExists) {
			return nil, err2
		}
		if tInfo2, tErr2 := h.tree.Lstat(ctx, targetRel); tErr2 != nil || tInfo2.Kind != filetree.KindDirectory {
			return nil, err2
		}
		waited, wErr := lockfile.WaitBackoff(ctx, deadline, &backoff)
		if wErr != nil {
			return nil, wErr
		}
		if !waited {
			return h.acquireDirSiblingLock(ctx, targetRel, deadline)
		}
	}
}

func (h *treeHost) writeStagedAtomicNoDirSync(ctx context.Context, targetRel string, data []byte) (bool, error) {
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	if pErr := h.tree.PublishFile(ctx, targetRel, data, h.writeOpts(false)); pErr != nil {
		var oue *filetree.OutcomeUnknownError
		renamed := errors.As(pErr, &oue) && oue != nil && oue.RenameCompleted
		return renamed, mapTreeErrorToReference(pErr, h.displayPath(targetRel), "write-atomic")
	}
	return true, nil
}

func (h *treeHost) ensureDirStep(ctx context.Context, relDir string) (bool, error) {
	dispDir := h.displayPath(relDir)
	if info, err := h.tree.Lstat(ctx, relDir); err == nil {
		if info.Kind != filetree.KindDirectory {
			return false, &reference.StorageFailureError{Path: dispDir, Op: "mkdir", Err: fsio.NotDirError("mkdir", dispDir)}
		}
		return false, nil
	} else if !errors.Is(err, filetree.ErrNoEntry) && !errors.Is(err, os.ErrNotExist) {
		return false, mapTreeErrorToReference(err, dispDir, "stat-dir")
	}

	if mErr := h.tree.MkdirAll(ctx, relDir); mErr != nil {
		if errors.Is(mErr, filetree.ErrEntryExists) {
			if info, stErr := h.tree.Lstat(ctx, relDir); stErr == nil && info.Kind == filetree.KindDirectory {
				return false, nil
			}
		}
		return false, mapTreeErrorToReference(mErr, dispDir, "mkdir")
	}
	return true, nil
}

func (h *treeHost) renameFile(ctx context.Context, srcRel, dstRel string) error {
	if ren, ok := filetree.UnwrapAs[filetree.Renamer](h.tree); ok && ren != nil {
		if err := ren.Rename(ctx, srcRel, dstRel, true); err != nil {
			return mapTreeErrorToReference(err, h.displayPath(dstRel), "rename")
		}
		return nil
	}
	data, exists, rErr := h.readFile(ctx, srcRel)
	if rErr != nil {
		return mapTreeErrorToReference(rErr, h.displayPath(srcRel), "read")
	}
	if !exists {
		return os.ErrNotExist
	}
	if _, wErr := h.writeStagedAtomicNoDirSync(ctx, dstRel, data); wErr != nil {
		return wErr
	}
	_, _ = h.removeFile(context.WithoutCancel(ctx), srcRel)
	return nil
}

func (h *treeHost) removeFile(ctx context.Context, rel string) (bool, error) {
	info, lErr := h.tree.Lstat(ctx, rel)
	if lErr != nil {
		if errors.Is(lErr, filetree.ErrNoEntry) || errors.Is(lErr, os.ErrNotExist) {
			return false, nil
		}
		return false, mapTreeErrorToReference(lErr, h.displayPath(rel), "lstat")
	}
	if info.Kind == filetree.KindDirectory {
		return false, fsio.DirNotEmptyError("unlink", h.displayPath(rel))
	}
	if rmErr := h.tree.Remove(ctx, rel); rmErr != nil {
		if errors.Is(rmErr, filetree.ErrNoEntry) || errors.Is(rmErr, os.ErrNotExist) {
			return false, nil
		}
		return false, mapTreeErrorToReference(rmErr, h.displayPath(rel), "unlink")
	}
	return true, nil
}

func (h *treeHost) removeEmptyDir(ctx context.Context, relDir string) error {
	if relDir == "" {
		return fsio.DirNotEmptyError("rmdir", h.displayPath(""))
	}
	info, lErr := h.tree.Lstat(ctx, relDir)
	if lErr != nil {
		if errors.Is(lErr, filetree.ErrNoEntry) || errors.Is(lErr, os.ErrNotExist) {
			return os.ErrNotExist
		}
		return mapTreeErrorToReference(lErr, h.displayPath(relDir), "lstat")
	}
	if info.Kind != filetree.KindDirectory {
		return fsio.NotDirError("rmdir", h.displayPath(relDir))
	}
	if rmErr := h.tree.Remove(ctx, relDir); rmErr != nil {
		if errors.Is(rmErr, filetree.ErrNoEntry) || errors.Is(rmErr, os.ErrNotExist) {
			return os.ErrNotExist
		}
		if errors.Is(rmErr, filetree.ErrEntryExists) {
			return fsio.DirNotEmptyError("rmdir", h.displayPath(relDir))
		}
		return mapTreeErrorToReference(rmErr, h.displayPath(relDir), "rmdir")
	}
	return nil
}

func (h *treeHost) syncDir(_ string) error {
	return nil
}
