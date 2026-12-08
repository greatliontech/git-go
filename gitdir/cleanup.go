package gitdir

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
)

// OwnedEntry records a file or directory created by an initialization attempt
// at an owned final destination.
type OwnedEntry struct {
	Path     string
	Identity fsio.FileIdentity
	IsDir    bool
	Size     int64
	ModTime  time.Time
}

// ResidueSpec describes private staging and owned destination entries eligible
// for explicit residue cleanup via [CleanupResidue].
type ResidueSpec struct {
	StagingDir      string
	StagingIdentity fsio.FileIdentity
	FinalGitDirs    []string
	OwnedEntries    []OwnedEntry
}

// ResidueCleanupReport lists paths removed, preserved, and failed during
// [CleanupResidue].
type ResidueCleanupReport struct {
	Removed   []string
	Preserved []string
	Failed    []string
}

type residueCarrierError struct {
	spec   ResidueSpec
	causes []error
}

func (e *residueCarrierError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var parts []string
	for _, c := range e.causes {
		if c != nil {
			parts = append(parts, c.Error())
		}
	}
	return strings.Join(parts, "; ")
}

func (e *residueCarrierError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return e.causes
}

func cloneResidueSpec(spec ResidueSpec) ResidueSpec {
	return ResidueSpec{
		StagingDir:      spec.StagingDir,
		StagingIdentity: spec.StagingIdentity,
		FinalGitDirs:    slices.Clone(spec.FinalGitDirs),
		OwnedEntries:    slices.Clone(spec.OwnedEntries),
	}
}

// ResidueOf extracts a cloned [*ResidueSpec] from a failed [Init] error when
// staging or owned destination residue could not be completely removed.
func ResidueOf(err error) (*ResidueSpec, bool) {
	if err == nil {
		return nil, false
	}
	var rc *residueCarrierError
	if errors.As(err, &rc) && rc != nil {
		cp := cloneResidueSpec(rc.spec)
		return &cp, true
	}
	return nil, false
}

func isRootOrDotPath(clean string) bool {
	if clean == "" || clean == "." || clean == ".." {
		return true
	}
	return filepath.Dir(clean) == clean
}

func validateResidueSpec(spec ResidueSpec) error {
	if spec.StagingDir != "" {
		if strings.IndexByte(spec.StagingDir, 0) >= 0 {
			return &CreationCleanupRefusedError{
				Path:   spec.StagingDir,
				Check:  "invalid-path",
				Reason: "staging path contains NUL byte",
			}
		}
		clean := filepath.Clean(spec.StagingDir)
		if isRootOrDotPath(clean) {
			return &CreationCleanupRefusedError{
				Path:   spec.StagingDir,
				Check:  "invalid-path",
				Reason: "staging path must not be root or dot directory",
			}
		}
		if !spec.StagingIdentity.Valid() {
			return &CreationCleanupRefusedError{
				Path:   spec.StagingDir,
				Check:  "staging-identity",
				Reason: "missing staging container identity",
			}
		}
	}

	for _, gd := range spec.FinalGitDirs {
		if gd == "" || strings.IndexByte(gd, 0) >= 0 {
			return &CreationCleanupRefusedError{
				Path:   gd,
				Check:  "invalid-path",
				Reason: "final git directory path is empty or contains NUL byte",
			}
		}
		clean := filepath.Clean(gd)
		if clean == "." || clean == ".." {
			return &CreationCleanupRefusedError{
				Path:   gd,
				Check:  "invalid-path",
				Reason: "final git directory path must not be dot directory",
			}
		}
	}

	for _, entry := range spec.OwnedEntries {
		if entry.Path == "" || strings.IndexByte(entry.Path, 0) >= 0 {
			return &CreationCleanupRefusedError{
				Path:   entry.Path,
				Check:  "invalid-path",
				Reason: "owned entry path is empty or contains NUL byte",
			}
		}
		clean := filepath.Clean(entry.Path)
		if isRootOrDotPath(clean) {
			return &CreationCleanupRefusedError{
				Path:   entry.Path,
				Check:  "invalid-path",
				Reason: "owned entry path must not be root or dot directory",
			}
		}
		if !entry.Identity.Valid() {
			return &CreationCleanupRefusedError{
				Path:   entry.Path,
				Check:  "owned-identity",
				Reason: "missing owned entry file identity",
			}
		}
		if !entry.IsDir && entry.Size < 0 {
			return &CreationCleanupRefusedError{
				Path:   entry.Path,
				Check:  "owned-identity",
				Reason: "negative owned entry file size",
			}
		}
	}
	return nil
}

// isRecognizableRepositoryAt reports whether path is an in-place recognized Git
// directory, a `.git` location file whose target is a recognized Git directory,
// or a directory containing such a `.git` entry. Malformed `.git` files or
// `commondir` files report `(false, nil)` rather than failing cleanup checks.
func isRecognizableRepositoryAt(path string) (bool, error) {
	if path == "" || strings.IndexByte(path, 0) >= 0 {
		return false, nil
	}
	clean := filepath.Clean(path)

	fi, err := os.Lstat(clean)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) || fsio.IsSymlinkLoop(err) || errors.Is(err, os.ErrPermission) || fsio.IsNameTooLong(err) {
			return false, nil
		}
		return false, &StorageFailureError{Path: clean, Op: "lstat", Cause: err}
	}

	checkGitDir := func(cand string) (bool, error) {
		ok, gErr := IsRecognizedGitDir(cand, "", "")
		if gErr != nil {
			if errors.Is(gErr, ErrCorrupt) {
				return false, nil
			}
			return false, gErr
		}
		return ok, nil
	}

	checkGitFileOrDir := func(cand string) (bool, error) {
		targetDir, isDir, gfErr := ReadGitFile(cand)
		if gfErr != nil {
			if errors.Is(gfErr, os.ErrNotExist) || errors.Is(gfErr, ErrCorrupt) {
				return false, nil
			}
			return false, gfErr
		}
		if isDir {
			return checkGitDir(cand)
		}
		return checkGitDir(targetDir)
	}

	if fi.Mode()&os.ModeSymlink != 0 {
		// Follow only via Stat/ReadGitFile if it points to an existing repository,
		// without modifying anything.
		if ok, cErr := checkGitFileOrDir(clean); cErr != nil || ok {
			return ok, cErr
		}
		if ok, cErr := checkGitDir(filepath.Join(clean, ".git")); cErr != nil || ok {
			return ok, cErr
		}
		return false, nil
	}

	if !fi.IsDir() {
		return checkGitFileOrDir(clean)
	}

	if ok, cErr := checkGitDir(clean); cErr != nil || ok {
		return ok, cErr
	}
	return checkGitFileOrDir(filepath.Join(clean, ".git"))
}

func pathDepth(clean string) int {
	if clean == "" {
		return 0
	}
	return strings.Count(filepath.ToSlash(clean), "/")
}

func sortAndDedupeOwnedEntries(entries []OwnedEntry) []OwnedEntry {
	if len(entries) == 0 {
		return nil
	}
	seen := make(map[string]int, len(entries))
	deduped := make([]OwnedEntry, 0, len(entries))
	for _, e := range entries {
		clean := filepath.Clean(e.Path)
		norm := OwnedEntry{
			Path:     clean,
			Identity: e.Identity,
			IsDir:    e.IsDir,
			Size:     e.Size,
			ModTime:  e.ModTime,
		}
		if idx, ok := seen[clean]; ok {
			// Retain the latest captured identity for the path.
			deduped[idx] = norm
			continue
		}
		seen[clean] = len(deduped)
		deduped = append(deduped, norm)
	}
	slices.SortStableFunc(deduped, func(a, b OwnedEntry) int {
		// Files before directories so parent directories empty before rmdir.
		if a.IsDir != b.IsDir {
			if !a.IsDir {
				return -1
			}
			return 1
		}
		// Deeper paths before shallower paths.
		if c := cmp.Compare(pathDepth(b.Path), pathDepth(a.Path)); c != 0 {
			return c
		}
		if c := cmp.Compare(len(b.Path), len(a.Path)); c != 0 {
			return c
		}
		return cmp.Compare(b.Path, a.Path)
	})
	return deduped
}

type stagingItem struct {
	path  string
	isDir bool
}

func collectStagingRemovalOrder(rootDir string) ([]stagingItem, string, error) {
	var items []stagingItem
	var walk func(dir string) (string, error)
	walk = func(dir string) (string, error) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if fsio.IsMissingOrNotDir(err) {
				return "", nil
			}
			return dir, err
		}
		for _, ent := range entries {
			child := filepath.Join(dir, ent.Name())
			fi, lErr := os.Lstat(child)
			if lErr != nil {
				if fsio.IsMissingOrNotDir(lErr) {
					continue
				}
				return child, lErr
			}
			if fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
				if fi.Mode()&0o200 == 0 || fi.Mode()&0o700 != 0o700 {
					_ = fsio.ChmodDir(child, 0o700)
				}
				if failPath, wErr := walk(child); wErr != nil {
					return failPath, wErr
				}
				items = append(items, stagingItem{path: child, isDir: true})
			} else {
				items = append(items, stagingItem{path: child, isDir: false})
			}
		}
		return "", nil
	}
	if failPath, err := walk(rootDir); err != nil {
		return nil, failPath, err
	}
	items = append(items, stagingItem{path: rootDir, isDir: true})
	return items, "", nil
}

func ownedFileMatches(fi os.FileInfo, id fsio.FileIdentity, entry OwnedEntry) bool {
	return !fi.IsDir() &&
		id.SameAs(entry.Identity) &&
		fi.Size() == entry.Size &&
		(entry.ModTime.IsZero() || fi.ModTime().Equal(entry.ModTime))
}

func hasFailedDescendant(failed []string, dirPath string) bool {
	for _, f := range failed {
		if fsio.IsStrictDescendant(f, dirPath) {
			return true
		}
	}
	return false
}

type cleanupHooks struct {
	syncDir              func(string) error
	afterOwnedEntryLstat func(path string)
}

// CleanupResidue removes abandoned private staging contents and owned
// pre-recognition destination entries in reverse depth order without following
// symbolic links.
func CleanupResidue(ctx context.Context, spec ResidueSpec) (ResidueCleanupReport, error) {
	return cleanupResidueWithHooks(ctx, spec, cleanupHooks{}, false)
}

func cleanupResidueWithSync(
	ctx context.Context,
	spec ResidueSpec,
	syncDirFn func(string) error,
	preFinalMoveRollback bool,
) (ResidueCleanupReport, error) {
	return cleanupResidueWithHooks(ctx, spec, cleanupHooks{syncDir: syncDirFn}, preFinalMoveRollback)
}

func cleanupResidueWithHooks(
	ctx context.Context,
	spec ResidueSpec,
	hooks cleanupHooks,
	preFinalMoveRollback bool,
) (ResidueCleanupReport, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in CleanupResidue is misuse")
	}
	if err := validateResidueSpec(spec); err != nil {
		return ResidueCleanupReport{}, err
	}
	if err := ctx.Err(); err != nil {
		return ResidueCleanupReport{}, err
	}

	syncDirFn := hooks.syncDir
	if syncDirFn == nil {
		syncDirFn = fsio.SyncDir
	}

	// Admission Phase: verify staging container identity and verify no final
	// destination is already a recognizable Git repository before any deletion.
	var (
		cleanStaging  string
		stagingExists bool
	)
	if spec.StagingDir != "" {
		cleanStaging = filepath.Clean(spec.StagingDir)
		fi, id, err := fsio.LstatWithIdentity(cleanStaging)
		if err != nil {
			if !fsio.IsMissingOrNotDir(err) {
				return ResidueCleanupReport{}, &StorageFailureError{
					Path:  cleanStaging,
					Op:    "lstat",
					Cause: err,
				}
			}
		} else {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || !id.SameAs(spec.StagingIdentity) {
				return ResidueCleanupReport{}, &CreationCleanupRefusedError{
					Path:   spec.StagingDir,
					Check:  "staging-identity",
					Reason: "staging container identity or type does not match",
				}
			}
			stagingExists = true
		}
	}

	if !preFinalMoveRollback && (len(spec.FinalGitDirs) > 0 || len(spec.OwnedEntries) > 0) {
		for _, gd := range spec.FinalGitDirs {
			ok, err := isRecognizableRepositoryAt(gd)
			if err != nil {
				return ResidueCleanupReport{}, err
			}
			if ok {
				return ResidueCleanupReport{}, &CreationCleanupRefusedError{
					Path:   gd,
					Check:  "recognizable-repository",
					Reason: "refusing cleanup of recognizable Git repository",
				}
			}
		}
		for _, entry := range spec.OwnedEntries {
			cleanEntry := filepath.Clean(entry.Path)
			base := filepath.Base(cleanEntry)
			if entry.IsDir || base == ".git" {
				ok, err := isRecognizableRepositoryAt(cleanEntry)
				if err != nil {
					return ResidueCleanupReport{}, err
				}
				if ok {
					return ResidueCleanupReport{}, &CreationCleanupRefusedError{
						Path:   entry.Path,
						Check:  "recognizable-repository",
						Reason: "refusing cleanup of recognizable Git repository",
					}
				}
			}
			if base == "HEAD" {
				parentDir := filepath.Dir(cleanEntry)
				ok, err := IsRecognizedGitDir(parentDir, "", "")
				if err != nil && !errors.Is(err, ErrCorrupt) {
					return ResidueCleanupReport{}, err
				}
				if ok {
					return ResidueCleanupReport{}, &CreationCleanupRefusedError{
						Path:   parentDir,
						Check:  "recognizable-repository",
						Reason: "refusing cleanup of HEAD inside recognizable Git repository",
					}
				}
			}
		}
	}

	var (
		report          ResidueCleanupReport
		firstStorageErr error
	)
	recordFailure := func(p string, cause error) {
		if !slices.Contains(report.Failed, p) {
			report.Failed = append(report.Failed, p)
		}
		if firstStorageErr == nil {
			firstStorageErr = cause
		}
	}

	// Phase 1: Remove owned final-destination entries in reverse depth order,
	// verifying FileIdentity on each entry without following symlinks.
	owned := sortAndDedupeOwnedEntries(spec.OwnedEntries)
	// Map of owned directory identities so we also refuse traversing a parent
	// owned directory that was replaced by a symlink.
	ownedDirIDs := make(map[string]fsio.FileIdentity)
	for _, e := range owned {
		if e.IsDir {
			ownedDirIDs[e.Path] = e.Identity
		}
	}

	hasReplacedOwnedAncestor := func(p string) bool {
		for anc, wantID := range ownedDirIDs {
			if !fsio.IsStrictDescendant(p, anc) {
				continue
			}
			fi, id, err := fsio.LstatWithIdentity(anc)
			if err != nil {
				return true
			}
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || !id.SameAs(wantID) {
				return true
			}
		}
		return false
	}

	for _, entry := range owned {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		cleanPath := entry.Path
		if hasReplacedOwnedAncestor(cleanPath) {
			report.Preserved = append(report.Preserved, cleanPath)
			continue
		}

		fi, curID, lErr := fsio.LstatWithIdentity(cleanPath)
		if lErr != nil {
			if fsio.IsMissingOrNotDir(lErr) {
				continue
			}
			recordFailure(cleanPath, lErr)
			continue
		}
		if hooks.afterOwnedEntryLstat != nil {
			hooks.afterOwnedEntryLstat(cleanPath)
		}

		if entry.IsDir {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || !curID.SameAs(entry.Identity) {
				report.Preserved = append(report.Preserved, cleanPath)
				continue
			}
			rmErr := fsio.RemoveEmptyDir(cleanPath)
			if rmErr != nil {
				if fsio.IsMissingOrNotDir(rmErr) {
					continue
				}
				if fsio.IsDirNotEmpty(rmErr) {
					if hasFailedDescendant(report.Failed, cleanPath) {
						recordFailure(cleanPath, rmErr)
					} else {
						report.Preserved = append(report.Preserved, cleanPath)
					}
					continue
				}
				recordFailure(cleanPath, rmErr)
				continue
			}
			if syncErr := syncDirFn(filepath.Dir(cleanPath)); syncErr != nil {
				return report, &OutcomeUnknownError{
					Path:      cleanPath,
					Op:        "sync-dir",
					Completed: slices.Clone(report.Removed),
					Uncertain: []string{cleanPath},
					Cause:     syncErr,
				}
			}
			report.Removed = append(report.Removed, cleanPath)
			continue
		}

		// Non-directory owned entry.
		if !ownedFileMatches(fi, curID, entry) {
			report.Preserved = append(report.Preserved, cleanPath)
			continue
		}
		var openFile *os.File
		if fi.Mode().IsRegular() {
			f, oErr := fsio.OpenRegularNoFollow(cleanPath)
			if oErr != nil {
				if fsio.IsMissingOrNotDir(oErr) {
					continue
				}
				if !errors.Is(oErr, os.ErrPermission) {
					fi2, id2, lErr2 := fsio.LstatWithIdentity(cleanPath)
					if fsio.IsMissingOrNotDir(lErr2) {
						continue
					}
					if lErr2 == nil && (!fi2.Mode().IsRegular() || !ownedFileMatches(fi2, id2, entry)) {
						report.Preserved = append(report.Preserved, cleanPath)
						continue
					}
					recordFailure(cleanPath, oErr)
					continue
				}
			} else {
				openFI, openID, stErr := fsio.StatFileWithIdentity(f)
				if stErr != nil {
					_ = f.Close()
					recordFailure(cleanPath, stErr)
					continue
				}
				if !openFI.Mode().IsRegular() || !ownedFileMatches(openFI, openID, entry) {
					_ = f.Close()
					report.Preserved = append(report.Preserved, cleanPath)
					continue
				}
				openFile = f
			}
		}
		uErr := fsio.UnlinkOwnedOpenFile(cleanPath, openFile, entry.Identity)
		if uErr != nil {
			recordFailure(cleanPath, uErr)
			continue
		}
		if _, postErr := os.Lstat(cleanPath); postErr == nil {
			// Replaced concurrently right before unlinkat; UnlinkOwnedOpenFile left it intact.
			report.Preserved = append(report.Preserved, cleanPath)
			continue
		} else if !fsio.IsMissingOrNotDir(postErr) {
			recordFailure(cleanPath, postErr)
			continue
		}
		if syncErr := syncDirFn(filepath.Dir(cleanPath)); syncErr != nil {
			return report, &OutcomeUnknownError{
				Path:      cleanPath,
				Op:        "sync-dir",
				Completed: slices.Clone(report.Removed),
				Uncertain: []string{cleanPath},
				Cause:     syncErr,
			}
		}
		report.Removed = append(report.Removed, cleanPath)
	}

	// Phase 2: Remove private staging container contents bottom-up without
	// following symlinks.
	if stagingExists {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		fi, id, lErr := fsio.LstatWithIdentity(cleanStaging)
		if lErr != nil {
			if !fsio.IsMissingOrNotDir(lErr) {
				recordFailure(cleanStaging, lErr)
			}
		} else if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || !id.SameAs(spec.StagingIdentity) {
			return report, &CreationCleanupRefusedError{
				Path:   spec.StagingDir,
				Check:  "staging-identity",
				Reason: "staging container identity changed before removal",
			}
		} else {
			items, walkFailPath, walkErr := collectStagingRemovalOrder(cleanStaging)
			if walkErr != nil {
				recordFailure(cmp.Or(walkFailPath, cleanStaging), walkErr)
				if !slices.Contains(report.Failed, cleanStaging) {
					report.Failed = append(report.Failed, cleanStaging)
				}
			} else {
				for _, item := range items {
					if err := ctx.Err(); err != nil {
						return report, err
					}
					itemFI, itemID, stErr := fsio.LstatWithIdentity(item.path)
					if stErr != nil {
						if fsio.IsMissingOrNotDir(stErr) || errors.Is(stErr, fs.ErrNotExist) {
							continue
						}
						recordFailure(item.path, stErr)
						continue
					}
					var rmErr error
					if item.isDir {
						if itemFI.Mode()&os.ModeSymlink != 0 || !itemFI.IsDir() {
							recordFailure(item.path, fsio.NotDirError("rmdir", item.path))
							continue
						}
						rmErr = fsio.RemoveEmptyDir(item.path)
					} else {
						if itemFI.IsDir() {
							recordFailure(item.path, &os.PathError{Op: "unlink", Path: item.path, Err: os.ErrInvalid})
							continue
						}
						rmErr = fsio.UnlinkOwnedOpenFile(item.path, nil, itemID)
					}
					if rmErr != nil {
						if fsio.IsMissingOrNotDir(rmErr) {
							continue
						}
						recordFailure(item.path, rmErr)
						continue
					}
					if syncErr := syncDirFn(filepath.Dir(item.path)); syncErr != nil {
						return report, &OutcomeUnknownError{
							Path:      item.path,
							Op:        "sync-dir",
							Completed: slices.Clone(report.Removed),
							Uncertain: []string{item.path},
							Cause:     syncErr,
						}
					}
					report.Removed = append(report.Removed, item.path)
				}
			}
		}
	}

	if len(report.Failed) > 0 {
		return report, &StorageFailureError{
			Path:          report.Failed[0],
			Op:            "cleanup",
			RetainedPaths: slices.Clone(report.Failed),
			Cause:         firstStorageErr,
		}
	}
	return report, nil
}
