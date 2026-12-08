package gitdir

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/repository"
)

// SubmodulePathInspection describes the filesystem state observed at a relative
// child path within a parent worktree root.
type SubmodulePathInspection struct {
	HostPath            string
	Exists              bool
	IsDir               bool
	IsEmptyDir          bool
	HasSymlinkComponent bool
	SymlinkComponent    string
	HasDotGit           bool
	InPlaceGitDir       bool
	GitFile             bool
	DanglingGitFile     bool
	GitFileRawTarget    string
	ResolvedGitDir      string
	Populated           bool
}

// InspectSubmoduleWorktreePath inspects relSubPath beneath worktreeRoot without
// modifying storage, checking every relative path component for symbolic links
// via `os.Lstat` and classifying any `.git` directory or location file.
func InspectSubmoduleWorktreePath(ctx context.Context, worktreeRoot, relSubPath string) (SubmodulePathInspection, error) {
	if err := checkContext(ctx); err != nil {
		return SubmodulePathInspection{}, err
	}
	cleanRel, err := cleanSafeRelSlashPath(relSubPath, "SubmodulePath", worktreeRoot)
	if err != nil {
		return SubmodulePathInspection{}, err
	}
	if worktreeRoot == "" || strings.IndexByte(worktreeRoot, 0) >= 0 {
		return SubmodulePathInspection{}, &InvalidRepositoryInputError{
			Path:   worktreeRoot,
			Field:  "WorktreeRoot",
			Value:  worktreeRoot,
			Reason: "worktree root path must not be empty",
		}
	}
	cleanRoot := filepath.Clean(worktreeRoot)
	hostPath := filepath.Join(cleanRoot, filepath.FromSlash(cleanRel))
	out := SubmodulePathInspection{HostPath: hostPath}

	// Check each component of cleanRel beneath cleanRoot for symbolic links.
	cur := cleanRoot
	var walked []string
	for seg := range strings.SplitSeq(cleanRel, "/") {
		walked = append(walked, seg)
		cur = filepath.Join(cur, seg)
		fi, stErr := os.Lstat(cur)
		if stErr != nil {
			if fsio.IsMissingOrNotDir(stErr) {
				return out, nil
			}
			return SubmodulePathInspection{}, &StorageFailureError{
				Path:  cur,
				Op:    "lstat",
				Cause: stErr,
			}
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			out.HasSymlinkComponent = true
			out.SymlinkComponent = strings.Join(walked, "/")
			return out, nil
		}
		if len(walked) < strings.Count(cleanRel, "/")+1 && !fi.IsDir() {
			return out, nil
		}
	}

	fi, stErr := os.Lstat(hostPath)
	if stErr != nil {
		if fsio.IsMissingOrNotDir(stErr) {
			return out, nil
		}
		return SubmodulePathInspection{}, &StorageFailureError{
			Path:  hostPath,
			Op:    "lstat",
			Cause: stErr,
		}
	}
	out.Exists = true
	if !fi.IsDir() {
		return out, nil
	}
	out.IsDir = true

	entries, rdErr := os.ReadDir(hostPath)
	if rdErr != nil {
		return SubmodulePathInspection{}, &StorageFailureError{
			Path:  hostPath,
			Op:    "readdir",
			Cause: rdErr,
		}
	}
	out.IsEmptyDir = len(entries) == 0

	dotGitPath := filepath.Join(hostPath, ".git")
	dgInfo, dgErr := os.Lstat(dotGitPath)
	if dgErr != nil {
		if fsio.IsMissingOrNotDir(dgErr) {
			return out, nil
		}
		return SubmodulePathInspection{}, &StorageFailureError{
			Path:  dotGitPath,
			Op:    "lstat",
			Cause: dgErr,
		}
	}
	if dgInfo.Mode()&os.ModeSymlink != 0 {
		return SubmodulePathInspection{}, &CorruptError{
			Path:   dotGitPath,
			Field:  "mode",
			Reason: "submodule .git entry must not be a symbolic link",
		}
	}
	out.HasDotGit = true

	targetDir, isDir, gfErr := ReadGitFile(dotGitPath)
	if gfErr != nil {
		return SubmodulePathInspection{}, gfErr
	}
	if isDir {
		out.InPlaceGitDir = true
		recOK, recErr := IsRecognizedGitDir(dotGitPath, "", "")
		if recErr != nil {
			return SubmodulePathInspection{}, recErr
		}
		if recOK {
			out.Populated = true
			out.ResolvedGitDir = fsio.CanonicalizeBestEffort(dotGitPath)
		}
		return out, nil
	}

	out.GitFile = true
	out.GitFileRawTarget = targetDir
	recOK, recErr := IsRecognizedGitDir(targetDir, "", "")
	if recErr != nil {
		return SubmodulePathInspection{}, recErr
	}
	if recOK {
		out.Populated = true
		out.ResolvedGitDir = fsio.CanonicalizeBestEffort(targetDir)
	} else {
		out.DanglingGitFile = true
	}
	return out, nil
}

// ModulesAreaSnapshot records the immediate directory entries and recognized
// submodule repositories inside a parent Git directory's `modules/` area.
type ModulesAreaSnapshot struct {
	Exists             bool
	ImmediateEntries   []string
	RecognizedRepoRels []string
}

// ScanModulesArea inspects areaDir (`<gitDir>/modules`), returning its sorted
// immediate entry names and the slash-separated relative paths of recognized
// repositories directly owned by areaDir without descending into nested
// repositories' own `objects/`, `refs/`, or `modules/` directories.
func ScanModulesArea(ctx context.Context, areaDir string) (ModulesAreaSnapshot, error) {
	if err := checkContext(ctx); err != nil {
		return ModulesAreaSnapshot{}, err
	}
	if areaDir == "" || strings.IndexByte(areaDir, 0) >= 0 {
		return ModulesAreaSnapshot{}, &InvalidRepositoryInputError{
			Path:   areaDir,
			Field:  "AreaDir",
			Value:  areaDir,
			Reason: "modules area directory must not be empty",
		}
	}
	cleanArea := filepath.Clean(areaDir)
	topEntries, err := os.ReadDir(cleanArea)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return ModulesAreaSnapshot{}, nil
		}
		return ModulesAreaSnapshot{}, &StorageFailureError{
			Path:  cleanArea,
			Op:    "readdir",
			Cause: err,
		}
	}

	out := ModulesAreaSnapshot{
		Exists:           true,
		ImmediateEntries: make([]string, 0, len(topEntries)),
	}
	for _, de := range topEntries {
		out.ImmediateEntries = append(out.ImmediateEntries, de.Name())
	}
	slices.Sort(out.ImmediateEntries)

	var walk func(relSlash, hostDir string) error
	walk = func(relSlash, hostDir string) error {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		if relSlash != "" {
			recOK, recErr := IsRecognizedGitDir(hostDir, "", "")
			if recErr != nil {
				return recErr
			}
			if recOK {
				out.RecognizedRepoRels = append(out.RecognizedRepoRels, relSlash)
				// Do not descend into a recognized submodule repository's own
				// internal directories (`modules/` inside a child belongs to
				// that child, not the parent's module area).
				return nil
			}
		}
		entries, rErr := os.ReadDir(hostDir)
		if rErr != nil {
			if fsio.IsMissingOrNotDir(rErr) {
				return nil
			}
			return &StorageFailureError{Path: hostDir, Op: "readdir", Cause: rErr}
		}
		for _, de := range entries {
			if !de.IsDir() || de.Type()&fs.ModeSymlink != 0 {
				continue
			}
			name := de.Name()
			if name == "." || name == ".." {
				continue
			}
			childRel := name
			if relSlash != "" {
				childRel = relSlash + "/" + name
			}
			if err := walk(childRel, filepath.Join(hostDir, name)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk("", cleanArea); err != nil {
		return ModulesAreaSnapshot{}, err
	}
	slices.Sort(out.RecognizedRepoRels)
	return out, nil
}

// ForeignSubmoduleReport describes whether a candidate submodule repository
// directory belongs to another registered worktree view of the parent
// repository.
type ForeignSubmoduleReport struct {
	Foreign            bool
	OwnerWorktreeID    string
	OwnerWorktreeRoot  string
	OwnerChildPath     string
	ConfiguredWorktree string
}

// CheckForeignSubmoduleRepo reports whether candidateGitDir is claimed by
// another registered worktree view of parentReg — either because
// `<candidateGitDir>/config` sets `core.worktree` to a child inside another
// view's worktree root, or because another registered view's child at
// relSubPath holds a `.git` file resolving to candidateGitDir.
func CheckForeignSubmoduleRepo(
	ctx context.Context,
	parentReg repository.WorktreeRegistry,
	currentWorktreeID string,
	currentWorktreeRoot string,
	relSubPath string,
	candidateGitDir string,
) (ForeignSubmoduleReport, error) {
	if err := checkContext(ctx); err != nil {
		return ForeignSubmoduleReport{}, err
	}
	if candidateGitDir == "" || strings.IndexByte(candidateGitDir, 0) >= 0 {
		return ForeignSubmoduleReport{}, nil
	}
	canonCand := CanonicalizeSubmodulePath(candidateGitDir)
	canonCurrentWT := ""
	if currentWorktreeRoot != "" {
		canonCurrentWT = CanonicalizeSubmodulePath(currentWorktreeRoot)
	}

	type regView struct {
		ID           string
		WorktreePath string
	}
	var regs []regView
	if parentReg != nil {
		switch r := parentReg.(type) {
		case *Registry:
			if r != nil {
				rawRegs, lErr := r.ListRegistrations(ctx)
				if lErr != nil {
					return ForeignSubmoduleReport{}, lErr
				}
				for _, gr := range rawRegs {
					regs = append(regs, regView{ID: gr.ID, WorktreePath: gr.WorktreePath})
				}
			}
		case repository.WorktreeManager:
			infoRegs, lErr := r.ListWorktreeRegistrations(ctx)
			if lErr != nil {
				return ForeignSubmoduleReport{}, lErr
			}
			for _, ir := range infoRegs {
				regs = append(regs, regView{ID: ir.ID, WorktreePath: ir.Path})
			}
		default:
			mainWT, mErr := parentReg.MainWorktree(ctx)
			if mErr != nil {
				return ForeignSubmoduleReport{}, mErr
			}
			if mainWT != nil {
				regs = append(regs, regView{ID: mainWT.ID(), WorktreePath: mainWT.Path()})
			}
			linkedWTs, lErr := parentReg.LinkedWorktrees(ctx)
			if lErr != nil {
				return ForeignSubmoduleReport{}, lErr
			}
			for _, lwt := range linkedWTs {
				if lwt != nil {
					regs = append(regs, regView{ID: lwt.ID(), WorktreePath: lwt.Path()})
				}
			}
		}
	}

	// Check 1: `<candidateGitDir>/config`'s `core.worktree` resolved against
	// candidateGitDir naming a child of another parent view (or naming a
	// worktree outside currentWorktreeRoot when another view owns it).
	cfgWT, hasCfgWT, cfgErr := ReadRepoCoreWorktree(ctx, candidateGitDir)
	if cfgErr != nil {
		return ForeignSubmoduleReport{}, cfgErr
	}
	if hasCfgWT && cfgWT != "" {
		resolvedWT := cfgWT
		if !filepath.IsAbs(resolvedWT) {
			resolvedWT = filepath.Join(filepath.Clean(candidateGitDir), filepath.FromSlash(cfgWT))
		}
		canonCfgWT := CanonicalizeSubmodulePath(resolvedWT)
		expectedChild := ""
		if canonCurrentWT != "" && relSubPath != "" {
			expectedChild = CanonicalizeSubmodulePath(filepath.Join(canonCurrentWT, filepath.FromSlash(relSubPath)))
		}
		for _, reg := range regs {
			if reg.WorktreePath == "" {
				continue
			}
			canonOtherRoot := CanonicalizeSubmodulePath(reg.WorktreePath)
			isSameView := (currentWorktreeID != "" && reg.ID == currentWorktreeID) ||
				(canonCurrentWT != "" && canonOtherRoot == canonCurrentWT)
			if isSameView {
				continue
			}
			if fsio.IsPathWithinRoot(canonCfgWT, canonOtherRoot) && canonCfgWT != canonOtherRoot {
				return ForeignSubmoduleReport{
					Foreign:            true,
					OwnerWorktreeID:    reg.ID,
					OwnerWorktreeRoot:  canonOtherRoot,
					OwnerChildPath:     canonCfgWT,
					ConfiguredWorktree: cfgWT,
				}, nil
			}
		}
		// Even when parentReg was not supplied or another view's registration
		// was not matched above, if currentWorktreeRoot is known and
		// canonCfgWT points outside currentWorktreeRoot's expected child into
		// a distinct parent directory when parentReg has other views, check
		// strict inequality only when another registered view claims it above.
		_ = expectedChild
	}

	// Check 2: any other registered view's child at relSubPath holding a
	// `.git` file resolving to candidateGitDir.
	if relSubPath != "" {
		for _, reg := range regs {
			if reg.WorktreePath == "" {
				continue
			}
			canonOtherRoot := CanonicalizeSubmodulePath(reg.WorktreePath)
			isSameView := (currentWorktreeID != "" && reg.ID == currentWorktreeID) ||
				(canonCurrentWT != "" && canonOtherRoot == canonCurrentWT)
			if isSameView {
				continue
			}
			otherChild := filepath.Join(canonOtherRoot, filepath.FromSlash(relSubPath))
			otherDotGit := filepath.Join(otherChild, ".git")
			targetDir, isDir, gfErr := ReadGitFile(otherDotGit)
			if gfErr != nil || isDir || targetDir == "" {
				continue
			}
			if CanonicalizeSubmodulePath(targetDir) == canonCand {
				return ForeignSubmoduleReport{
					Foreign:           true,
					OwnerWorktreeID:   reg.ID,
					OwnerWorktreeRoot: canonOtherRoot,
					OwnerChildPath:    otherChild,
				}, nil
			}
		}
	}

	return ForeignSubmoduleReport{}, nil
}

// CanonicalizeSubmodulePath canonicalizes existing ancestor symlinks of p while
// preserving non-existent trailing path components so path-alias comparisons
// work both before and after directory creation.
func CanonicalizeSubmodulePath(p string) string {
	if p == "" {
		return ""
	}
	return fsio.CanonicalizeBestEffort(p)
}

// ToPOSIXAbsPath converts a host filesystem path to an absolute `/`-separated
// POSIX path suitable for `rules/submodule` view calculations.
func ToPOSIXAbsPath(hostPath string) (string, error) {
	if hostPath == "" || strings.IndexByte(hostPath, 0) >= 0 {
		return "", &InvalidRepositoryInputError{
			Path:   hostPath,
			Field:  "Path",
			Value:  hostPath,
			Reason: "path must not be empty or contain NUL",
		}
	}
	abs, err := filepath.Abs(hostPath)
	if err != nil {
		return "", &StorageFailureError{Path: hostPath, Op: "abs", Cause: err}
	}
	slashed := filepath.ToSlash(filepath.Clean(abs))
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return path.Clean(slashed), nil
}

// FromPOSIXAbsPath converts a `/`-separated POSIX path produced by
// [ToPOSIXAbsPath] or `rules/submodule` view calculations back to a host
// filesystem path. On Windows it removes the leading `/` prefix from encoded
// drive-letter paths (`/C:/...` -> `C:\...`); on non-Windows platforms it
// converts separators with [filepath.FromSlash].
func FromPOSIXAbsPath(posixPath string) string {
	if posixPath == "" {
		return ""
	}
	if runtime.GOOS == "windows" && len(posixPath) >= 3 && posixPath[0] == '/' &&
		((posixPath[1] >= 'a' && posixPath[1] <= 'z') || (posixPath[1] >= 'A' && posixPath[1] <= 'Z')) &&
		posixPath[2] == ':' && (len(posixPath) == 3 || posixPath[3] == '/') {
		if len(posixPath) == 3 {
			return posixPath[1:] + `\`
		}
		return filepath.FromSlash(posixPath[1:])
	}
	return filepath.FromSlash(posixPath)
}

// JoinSubmoduleHostPath joins a host root path with a slash-separated relative
// path after validating that relSlash contains no empty, `.`, or `..` segments.
func JoinSubmoduleHostPath(rootPath, relSlash string) (string, error) {
	if rootPath == "" || strings.IndexByte(rootPath, 0) >= 0 {
		return "", &InvalidRepositoryInputError{
			Path:   rootPath,
			Field:  "RootPath",
			Value:  rootPath,
			Reason: "root path must not be empty or contain NUL",
		}
	}
	if relSlash == "" {
		return filepath.Clean(rootPath), nil
	}
	cleanRel, err := cleanSafeRelSlashPath(relSlash, "RelPath", rootPath)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Clean(rootPath), filepath.FromSlash(cleanRel)), nil
}

// ResolveRelativeHostPath returns targetPath unchanged when empty or already
// host-absolute, or joins slash/host-separated targetPath onto baseDir when
// baseDir is non-empty.
func ResolveRelativeHostPath(baseDir, targetPath string) string {
	if targetPath == "" || baseDir == "" || filepath.IsAbs(targetPath) {
		return targetPath
	}
	return filepath.Join(filepath.Clean(baseDir), filepath.FromSlash(targetPath))
}

// ReadRepoCoreWorktree reads `core.worktree` from `<gitDir>/config` when that
// file exists.
func ReadRepoCoreWorktree(ctx context.Context, gitDir string) (value string, hasValue bool, err error) {
	if err := checkContext(ctx); err != nil {
		return "", false, err
	}
	cfgPath := filepath.Join(filepath.Clean(gitDir), "config")
	_, raw, rErr := fsio.ReadNonDir(cfgPath)
	if rErr != nil {
		if fsio.IsMissingOrNotDir(rErr) {
			return "", false, nil
		}
		return "", false, &StorageFailureError{Path: cfgPath, Op: "read", Cause: rErr}
	}
	origin := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: cfgPath}
	src, pErr := config.Parse(raw, origin)
	if pErr != nil {
		return "", false, pErr
	}
	view, vErr := config.NewView(src)
	if vErr != nil {
		return "", false, vErr
	}
	entry, ok, _, lErr := config.LookupEffectiveContext(ctx, view, config.MustNewKey("core", "", "worktree"), config.SelectAllValues())
	if lErr != nil || !ok {
		return "", false, lErr
	}
	strVal, sErr := entry.StringValue()
	if sErr != nil {
		return "", false, sErr
	}
	return strVal, true, nil
}

// SetRepoCoreWorktree sets or unsets `core.worktree` in `<gitDir>/config`
// atomically under `<gitDir>/config.lock`.
func SetRepoCoreWorktree(
	ctx context.Context,
	gitDir string,
	value string,
	unset bool,
	waitBound time.Duration,
	perm fsio.SharedPerm,
) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	cfgPath := filepath.Join(filepath.Clean(gitDir), "config")
	key := config.MustNewKey("core", "", "worktree")
	if !unset {
		return editConfigFileWithLock(ctx, cfgPath, config.ScopeLocal, waitBound, perm, 0, fsio.SyncDir, nil, config.EditOp{
			Kind:  config.EditSet,
			Key:   key,
			Value: value,
		})
	}
	return editConfigFilePlanWithLock(
		ctx,
		cfgPath,
		config.ScopeLocal,
		waitBound,
		perm,
		0,
		fsio.SyncDir,
		func(current []byte, existed bool, origin config.Origin) ([]byte, error) {
			if !existed || len(current) == 0 {
				return current, nil
			}
			edited, eErr := config.EditBytesContext(ctx, current, origin, config.EditOp{
				Kind: config.EditUnsetAll,
				Key:  key,
			})
			if eErr != nil {
				var ce *config.ConflictError
				if errors.As(eErr, &ce) && ce.Matches == 0 {
					return current, nil
				}
				return nil, eErr
			}
			return edited, nil
		},
	)
}

// MissingLayoutConfigKeyError reports that a required configuration key was
// absent from the searched repository configuration files.
type MissingLayoutConfigKeyError struct {
	Key      string
	Searched []string
}

// Error formats the missing layout configuration key diagnostic.
func (e *MissingLayoutConfigKeyError) Error() string {
	if e == nil {
		return ""
	}
	if len(e.Searched) > 0 {
		return fmt.Sprintf("gitdir: missing required configuration key %q (searched: %s)", e.Key, strings.Join(e.Searched, ", "))
	}
	return fmt.Sprintf("gitdir: missing required configuration key %q", e.Key)
}

// Is reports whether target matches [config.ErrInvalidConfig].
func (e *MissingLayoutConfigKeyError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == config.ErrInvalidConfig
}

// WriteSubmoduleGitFile atomically writes `<worktreeRoot>/<relSubPath>/.git`
// via `lib/lockfile` and syncs the containing directory.
func WriteSubmoduleGitFile(
	ctx context.Context,
	worktreeRoot string,
	relSubPath string,
	content []byte,
	waitBound time.Duration,
	perm fsio.SharedPerm,
) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	childDir, err := JoinSubmoduleHostPath(worktreeRoot, relSubPath)
	if err != nil {
		return err
	}
	target := filepath.Join(childDir, ".git")
	lk, acqErr := lockfile.Acquire(ctx, target, lockfile.AcquireOptions{
		WaitBound:     waitBound,
		Perm:          perm,
		BaseMode:      0o666,
		CreateParents: false,
	})
	if acqErr != nil {
		return mapLockError("gitfile", target, acqErr)
	}
	committed := false
	defer func() {
		if !committed {
			_ = lk.Rollback()
		}
	}()
	if _, wErr := lk.Write(content); wErr != nil {
		return mapLockError("gitfile", target, wErr)
	}
	committed = true
	if cErr := lk.Commit(ctx); cErr != nil {
		return mapLockError("gitfile", target, cErr)
	}
	return nil
}

// RelocateSubmoduleGitDir durably renames an in-place submodule Git directory
// (`srcInPlaceGitDir`) to its absorbed destination (`dstGitDir`), verifying
// before mutation that `dstGitDir` does not already exist and that the parent
// directory supports atomic rename.
func RelocateSubmoduleGitDir(
	ctx context.Context,
	srcInPlaceGitDir string,
	dstGitDir string,
	perm fsio.SharedPerm,
) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	cleanSrc := filepath.Clean(srcInPlaceGitDir)
	cleanDst := filepath.Clean(dstGitDir)
	if _, err := os.Lstat(cleanDst); err == nil {
		return &StorageFailureError{
			Path:  cleanDst,
			Op:    "rename",
			Cause: os.ErrExist,
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return &StorageFailureError{Path: cleanDst, Op: "lstat", Cause: err}
	}

	dstParent := filepath.Dir(cleanDst)
	if err := verifySymlinkFreeAncestorsForCreate(ctx, cleanDst, "submodule git directory"); err != nil {
		return err
	}
	if err := fsio.EnsureDir(dstParent, perm); err != nil {
		return &StorageFailureError{Path: dstParent, Op: "mkdir", Cause: err}
	}
	if err := fsio.RenameExclusive(cleanSrc, cleanDst); err != nil {
		return &StorageFailureError{
			Path:  cleanDst,
			Op:    "rename",
			Cause: err,
		}
	}
	srcParent := filepath.Dir(cleanSrc)
	if sErr := fsio.SyncDir(dstParent); sErr != nil {
		return &OutcomeUnknownError{
			Path:      cleanDst,
			Op:        "sync-dir",
			Completed: []string{"rename"},
			Uncertain: []string{"sync-dst-parent"},
			Cause:     sErr,
		}
	}
	if CanonicalizeSubmodulePath(srcParent) != CanonicalizeSubmodulePath(dstParent) {
		if sErr := fsio.SyncDir(srcParent); sErr != nil {
			return &OutcomeUnknownError{
				Path:      cleanSrc,
				Op:        "sync-dir",
				Completed: []string{"rename", "sync-dst-parent"},
				Uncertain: []string{"sync-src-parent"},
				Cause:     sErr,
			}
		}
	}
	return nil
}

// DepopulateSubmoduleWorktree removes the contents of
// `<worktreeRoot>/<relSubPath>`. When keepEmptyDir is true (as required by
// `deinit`), an empty directory is left or created at
// `<worktreeRoot>/<relSubPath>`. When keepEmptyDir is false (as required by
// noncached `remove`), `<worktreeRoot>/<relSubPath>` itself is removed and any
// resulting empty ancestor directories strictly beneath `worktreeRoot` are
// pruned.
func DepopulateSubmoduleWorktree(
	ctx context.Context,
	worktreeRoot string,
	relSubPath string,
	keepEmptyDir bool,
	perm fsio.SharedPerm,
) ([]string, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	insp, err := InspectSubmoduleWorktreePath(ctx, worktreeRoot, relSubPath)
	if err != nil {
		return nil, err
	}
	if insp.HasSymlinkComponent {
		return nil, &InvalidRepositoryInputError{
			Path:   insp.HostPath,
			Field:  "SubmodulePath",
			Value:  relSubPath,
			Reason: fmt.Sprintf("symbolic link at %q", insp.SymlinkComponent),
		}
	}
	targetDir := insp.HostPath
	if !insp.Exists {
		if keepEmptyDir {
			if mkErr := fsio.EnsureDir(targetDir, perm); mkErr != nil {
				return nil, &StorageFailureError{Path: targetDir, Op: "mkdir", Cause: mkErr}
			}
			_ = fsio.SyncDir(filepath.Dir(targetDir))
		}
		return nil, nil
	}
	if !insp.IsDir {
		return nil, &InvalidRepositoryInputError{
			Path:   targetDir,
			Field:  "SubmodulePath",
			Value:  relSubPath,
			Reason: "submodule worktree path is not a directory",
		}
	}

	var removed []string
	entries, rdErr := os.ReadDir(targetDir)
	if rdErr != nil {
		return nil, &StorageFailureError{Path: targetDir, Op: "readdir", Cause: rdErr}
	}
	cleanRel, _ := cleanSafeRelSlashPath(relSubPath, "SubmodulePath", worktreeRoot)
	for _, de := range entries {
		if cErr := ctx.Err(); cErr != nil {
			return removed, cErr
		}
		entryHost := filepath.Join(targetDir, de.Name())
		entryRel := cleanRel + "/" + de.Name()
		if rmErr := fsio.RemoveTreeNoFollow(ctx, entryHost, nil); rmErr != nil {
			if isContextErr(rmErr) {
				return removed, rmErr
			}
			return removed, &StorageFailureError{Path: entryHost, Op: "remove", Cause: rmErr}
		}
		removed = append(removed, entryRel)
	}
	if keepEmptyDir {
		if sErr := fsio.SyncDir(targetDir); sErr != nil {
			return removed, &OutcomeUnknownError{
				Path:      targetDir,
				Op:        "sync-dir",
				Completed: removed,
				Uncertain: []string{"sync-dir"},
				Cause:     sErr,
			}
		}
		return removed, nil
	}

	if rmErr := fsio.RemoveEmptyDir(targetDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return removed, &StorageFailureError{Path: targetDir, Op: "rmdir", Cause: rmErr}
	}
	removed = append(removed, cleanRel)

	// Prune now-empty ancestor directories strictly below worktreeRoot.
	cleanRoot := filepath.Clean(worktreeRoot)
	fsio.PruneEmptyParentsUpTo(filepath.Dir(targetDir), cleanRoot)
	_ = fsio.SyncDir(cleanRoot)
	return removed, nil
}

// MoveSubmoduleWorktree renames `<worktreeRoot>/<oldRelPath>` to
// `<worktreeRoot>/<newRelPath>` durably, verifying symlink-free paths, existing
// destination parent directory, and absent destination.
func MoveSubmoduleWorktree(
	ctx context.Context,
	worktreeRoot string,
	oldRelPath string,
	newRelPath string,
) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	srcInsp, err := InspectSubmoduleWorktreePath(ctx, worktreeRoot, oldRelPath)
	if err != nil {
		return err
	}
	if srcInsp.HasSymlinkComponent {
		return &InvalidRepositoryInputError{
			Path:   srcInsp.HostPath,
			Field:  "OldPath",
			Value:  oldRelPath,
			Reason: fmt.Sprintf("symbolic link at %q", srcInsp.SymlinkComponent),
		}
	}
	dstInsp, err := InspectSubmoduleWorktreePath(ctx, worktreeRoot, newRelPath)
	if err != nil {
		return err
	}
	if dstInsp.HasSymlinkComponent {
		return &InvalidRepositoryInputError{
			Path:   dstInsp.HostPath,
			Field:  "NewPath",
			Value:  newRelPath,
			Reason: fmt.Sprintf("symbolic link at %q", dstInsp.SymlinkComponent),
		}
	}
	if dstInsp.Exists {
		return &StorageFailureError{Path: dstInsp.HostPath, Op: "rename", Cause: os.ErrExist}
	}
	dstParent := filepath.Dir(dstInsp.HostPath)
	pInfo, pErr := os.Stat(dstParent)
	if pErr != nil || !pInfo.IsDir() {
		return &StorageFailureError{Path: dstParent, Op: "stat-parent", Cause: cmp.Or(pErr, os.ErrNotExist)}
	}
	if err := fsio.RenameExclusive(srcInsp.HostPath, dstInsp.HostPath); err != nil {
		return &StorageFailureError{Path: dstInsp.HostPath, Op: "rename", Cause: err}
	}
	srcParent := filepath.Dir(srcInsp.HostPath)
	if sErr := fsio.SyncDir(dstParent); sErr != nil {
		return &OutcomeUnknownError{
			Path:      dstInsp.HostPath,
			Op:        "sync-dir",
			Completed: []string{"rename"},
			Uncertain: []string{"sync-dst-parent"},
			Cause:     sErr,
		}
	}
	if CanonicalizeSubmodulePath(srcParent) != CanonicalizeSubmodulePath(dstParent) {
		if sErr := fsio.SyncDir(srcParent); sErr != nil {
			return &OutcomeUnknownError{
				Path:      srcInsp.HostPath,
				Op:        "sync-dir",
				Completed: []string{"rename", "sync-dst-parent"},
				Uncertain: []string{"sync-src-parent"},
				Cause:     sErr,
			}
		}
	}
	return nil
}

// DescendantGitEntry describes a nested `.git` directory or `.git` location
// file discovered strictly inside a populated submodule worktree.
type DescendantGitEntry struct {
	// RelPath is the slash-separated path relative to the inspected child
	// worktree root (for example `"nested/sub"`).
	RelPath          string
	HostWorktreePath string
	InPlaceGitDir    bool
	GitFile          bool
	DanglingGitFile  bool
	GitFileRawTarget string
	ResolvedGitDir   string
}

// FindDescendantGitEntries walks `<worktreeRoot>/<relSubPath>` and returns all
// nested directories strictly below `<worktreeRoot>/<relSubPath>` that contain
// a `.git` directory or `.git` location file, sorted in parent-before-child
// bytewise order.
func FindDescendantGitEntries(
	ctx context.Context,
	worktreeRoot string,
	relSubPath string,
) ([]DescendantGitEntry, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	rootInsp, err := InspectSubmoduleWorktreePath(ctx, worktreeRoot, relSubPath)
	if err != nil {
		return nil, err
	}
	if !rootInsp.Exists || !rootInsp.IsDir || rootInsp.HasSymlinkComponent {
		return nil, nil
	}

	var out []DescendantGitEntry
	var walk func(relSlash, hostDir string) error
	walk = func(relSlash, hostDir string) error {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		entries, rdErr := os.ReadDir(hostDir)
		if rdErr != nil {
			if fsio.IsMissingOrNotDir(rdErr) {
				return nil
			}
			return &StorageFailureError{Path: hostDir, Op: "readdir", Cause: rdErr}
		}
		for _, de := range entries {
			name := de.Name()
			if name == ".git" || name == "." || name == ".." {
				continue
			}
			if !de.IsDir() || de.Type()&fs.ModeSymlink != 0 {
				continue
			}
			childRel := name
			if relSlash != "" {
				childRel = relSlash + "/" + name
			}
			childHost := filepath.Join(hostDir, name)
			dotGit := filepath.Join(childHost, ".git")
			if dgInfo, dgErr := os.Lstat(dotGit); dgErr == nil && dgInfo.Mode()&os.ModeSymlink == 0 {
				targetDir, isDir, gfErr := ReadGitFile(dotGit)
				if gfErr != nil {
					return gfErr
				}
				rec := DescendantGitEntry{
					RelPath:          childRel,
					HostWorktreePath: childHost,
				}
				if isDir {
					rec.InPlaceGitDir = true
					rec.ResolvedGitDir = fsio.CanonicalizeBestEffort(dotGit)
				} else {
					rec.GitFile = true
					rec.GitFileRawTarget = targetDir
					recOK, recErr := IsRecognizedGitDir(targetDir, "", "")
					if recErr != nil {
						return recErr
					}
					if recOK {
						rec.ResolvedGitDir = fsio.CanonicalizeBestEffort(targetDir)
					} else {
						rec.DanglingGitFile = true
					}
				}
				out = append(out, rec)
			}
			if err := walk(childRel, childHost); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk("", rootInsp.HostPath); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b DescendantGitEntry) int {
		return strings.Compare(a.RelPath, b.RelPath)
	})
	return out, nil
}

func mapUnknownExtensionToUnsupported(configPath string, err error) error {
	if err == nil {
		return nil
	}
	var unkErr *UnknownExtensionError
	if errors.As(err, &unkErr) {
		decl := "extensions"
		if len(unkErr.Extensions) > 0 {
			decl = "extensions." + unkErr.Extensions[0]
		}
		return &repository.UnsupportedFormatError{
			Location:    configPath,
			Declaration: decl,
			Version:     unkErr.Version,
			HasVersion:  true,
			Reason:      unkErr.Error(),
		}
	}
	return err
}

func upgradeFormatWithExtension(
	ctx context.Context,
	current []byte,
	origin config.Origin,
	configPath string,
	extName string,
	alreadyEnabled func(RepositoryFormat) bool,
) ([]byte, RepositoryFormat, bool, error) {
	curFmt, _, pErr := parseRepositoryFormatAndWorktreeSettings(current, configPath)
	if pErr != nil {
		return nil, RepositoryFormat{}, false, mapUnknownExtensionToUnsupported(configPath, pErr)
	}
	if alreadyEnabled != nil && curFmt.Version >= 1 && alreadyEnabled(curFmt) {
		return current, curFmt, false, nil
	}
	updated := current
	if curFmt.Version < 1 {
		var eErr error
		updated, eErr = config.EditBytesContext(ctx, updated, origin, config.EditOp{
			Kind:     config.EditReplaceAll,
			Key:      config.MustNewKey("core", "", "repositoryformatversion"),
			Value:    "1",
			Selector: config.SelectAllValues(),
		})
		if eErr != nil {
			return nil, RepositoryFormat{}, false, eErr
		}
	}
	var eErr error
	updated, eErr = config.EditBytesContext(ctx, updated, origin, config.EditOp{
		Kind:     config.EditReplaceAll,
		Key:      config.MustNewKey("extensions", "", extName),
		Value:    "true",
		Selector: config.SelectAllValues(),
	})
	if eErr != nil {
		return nil, RepositoryFormat{}, false, eErr
	}
	nextFmt, _, pErr2 := parseRepositoryFormatAndWorktreeSettings(updated, configPath)
	if pErr2 != nil {
		return nil, RepositoryFormat{}, false, mapUnknownExtensionToUnsupported(configPath, pErr2)
	}
	return updated, nextFmt, true, nil
}

// PrecheckSubmodulePathConfig validates that enabling
// `core.repositoryformatversion=1` and `extensions.submodulePathConfig=true` in
// `<commonDir>/config` produces a valid [RepositoryFormat] without mutating
// storage, failing with [*repository.UnsupportedFormatError] when an unknown or
// malformed extension (including one previously ignored under version 0) is
// present.
func PrecheckSubmodulePathConfig(ctx context.Context, commonDir string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if commonDir == "" || strings.IndexByte(commonDir, 0) >= 0 {
		return &InvalidRepositoryInputError{
			Path:   commonDir,
			Field:  "CommonDir",
			Value:  commonDir,
			Reason: "commonDir must not be empty or contain NUL",
		}
	}
	commonConfig := filepath.Join(filepath.Clean(commonDir), "config")
	_, raw, rErr := fsio.ReadNonDir(commonConfig)
	if rErr != nil {
		return &StorageFailureError{Path: commonConfig, Op: "read", Cause: rErr}
	}
	origin := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: commonConfig}
	_, _, _, err := upgradeFormatWithExtension(ctx, raw, origin, commonConfig, "submodulePathConfig", nil)
	return err
}

// EnableSubmodulePathConfig atomically sets `core.repositoryformatversion=1`
// (when less than 1) and `extensions.submodulePathConfig=true` in
// `<commonDir>/config` under lock and updates any live [*Registry] instances
// sharing commonDir.
func EnableSubmodulePathConfig(ctx context.Context, commonDir string, opts ConfigWriteOptions) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if opts.WaitBound < 0 {
		return &InvalidWorktreeInputError{
			Path:   commonDir,
			Field:  "WaitBound",
			Value:  opts.WaitBound.String(),
			Reason: "negative WaitBound",
		}
	}
	if commonDir == "" || strings.IndexByte(commonDir, 0) >= 0 {
		return &InvalidRepositoryInputError{
			Path:   commonDir,
			Field:  "CommonDir",
			Value:  commonDir,
			Reason: "commonDir must not be empty or contain NUL",
		}
	}
	cleanCommon := filepath.Clean(commonDir)
	commonConfig := filepath.Join(cleanCommon, "config")
	var validatedFmt RepositoryFormat
	var changed bool
	if err := editConfigFilePlanWithLock(
		ctx,
		commonConfig,
		config.ScopeLocal,
		opts.WaitBound,
		opts.Perm,
		opts.CompanionPID,
		opts.syncDir,
		func(current []byte, existed bool, origin config.Origin) ([]byte, error) {
			if !existed {
				return nil, &StorageFailureError{Path: commonConfig, Op: "read", Cause: os.ErrNotExist}
			}
			updated, f, didChange, uErr := upgradeFormatWithExtension(
				ctx,
				current,
				origin,
				commonConfig,
				"submodulePathConfig",
				func(rf RepositoryFormat) bool { return rf.SubmodulePathConfig },
			)
			if uErr != nil {
				return nil, uErr
			}
			validatedFmt = f
			changed = didChange
			return updated, nil
		},
	); err != nil {
		return err
	}
	if changed {
		coord := getCommonDirCoord(cleanCommon)
		for _, liveReg := range coord.liveRegistries() {
			liveReg.setMigratedFormat(validatedFmt)
		}
	}
	return nil
}
