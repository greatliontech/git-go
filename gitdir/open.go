package gitdir

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/repository"
	wtfs "github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

// TreeSupplier opens a confined [filetree.Tree] rooted at an admitted external
// filesystem location.
type TreeSupplier interface {
	OpenTree(ctx context.Context, root string) (filetree.Tree, error)
}

// TreeSupplierFunc adapts an ordinary function to [TreeSupplier]. A nil
// function refuses all locations with [filetree.ErrOutsideRoot].
type TreeSupplierFunc func(ctx context.Context, root string) (filetree.Tree, error)

// OpenTree invokes f(ctx, root), or fails with [*filetree.OutsideRootError] if
// f is nil.
func (f TreeSupplierFunc) OpenTree(ctx context.Context, root string) (filetree.Tree, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in TreeSupplierFunc.OpenTree is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, &filetree.OutsideRootError{
			Path:   root,
			Reason: "nil TreeSupplierFunc",
		}
	}
	return f(ctx, root)
}

// OSTreeSupplier returns a [TreeSupplier] that verifies root is an existing,
// symlink-free directory and opens a confined OS [filetree.Tree] without
// creating missing directories.
func OSTreeSupplier(perm fsio.SharedPerm) TreeSupplier {
	return TreeSupplierFunc(func(ctx context.Context, root string) (filetree.Tree, error) {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if root == "" || strings.IndexByte(root, 0) >= 0 {
			return nil, &filetree.OutsideRootError{
				Path:   root,
				Reason: "invalid external tree root path",
			}
		}
		if err := verifyExistingSymlinkFreeDir(ctx, root, "external tree root", func(reason string) error {
			return &filetree.NoEntryError{
				Path:   root,
				Reason: reason,
			}
		}); err != nil {
			return nil, err
		}
		return filetree.OpenOS(filepath.Clean(root), filetree.OSOptions{
			Perm:       perm,
			CreateRoot: false,
		})
	})
}

// OpenOptions configures opening a `.git` directory repository via [Open] or
// [Layout.Open].
//
// Zero-value scalar fields carry literal false/zero semantics;
// [DefaultOpenOptions] supplies standard `.git` object, reference, index,
// workspace, and repository defaults.
type OpenOptions struct {
	Resolve            ResolveOptions
	Trust              TrustFunc
	URLPolicy          urlpolicy.Policy
	TreeSupplier       TreeSupplier
	RefBackend         RefBackend
	RefStoragePayload  opt.Val[string]
	RefStorageOrigin   urlpolicy.Origin
	Objects            ObjectOptions
	References         ReferenceOptions
	Index              IndexOptions
	Workspace          wtfs.Options
	Repository         repository.Options
	EnableReplacements bool
	Ignore             worktree.Ignore
	Filter             worktree.Filter
}

// DefaultOpenOptions returns standard [OpenOptions] over default `.git` store,
// workspace, and repository options.
func DefaultOpenOptions() OpenOptions {
	return OpenOptions{
		Resolve:    DefaultResolveOptions(),
		Objects:    DefaultObjectOptions(),
		References: DefaultReferenceOptions(),
		Index:      DefaultIndexOptions(),
		Workspace:  wtfs.DefaultOptions(),
		Repository: repository.DefaultOptions(),
	}
}

func validateOpenOptions(location string, opts OpenOptions) error {
	hasPayload := opts.RefStoragePayload.IsSet()
	rawPayload := opts.RefStoragePayload.ValueOrZero()
	if opts.RefBackend == RefBackendUnset {
		if hasPayload {
			return &InvalidRepositoryInputError{
				Path:   location,
				Field:  "RefStoragePayload",
				Value:  rawPayload,
				Reason: "RefStoragePayload requires RefBackend to be set",
			}
		}
		if opts.RefStorageOrigin != (urlpolicy.Origin{}) {
			return &InvalidRepositoryInputError{
				Path:   location,
				Field:  "RefStorageOrigin",
				Reason: "RefStorageOrigin requires RefBackend to be set",
			}
		}
	} else if hasPayload && strings.IndexByte(rawPayload, 0) >= 0 {
		return &InvalidRepositoryInputError{
			Path:   location,
			Field:  "RefStoragePayload",
			Value:  rawPayload,
			Reason: "RefStoragePayload contains NUL byte",
		}
	}
	if opts.Objects.CreateDirs {
		return &InvalidRepositoryInputError{
			Path:   location,
			Field:  "Objects.CreateDirs",
			Value:  "true",
			Reason: "Objects.CreateDirs must not be set on OpenOptions; Open is read-only",
		}
	}
	if opts.Objects.SharedDir != "" {
		return &InvalidRepositoryInputError{
			Path:   location,
			Field:  "Objects.SharedDir",
			Value:  opts.Objects.SharedDir,
			Reason: "Objects.SharedDir must not be set on OpenOptions; CommonDir is determined by Layout",
		}
	}
	if opts.References.StorageRoot != "" {
		return &InvalidRepositoryInputError{
			Path:   location,
			Field:  "References.StorageRoot",
			Value:  opts.References.StorageRoot,
			Reason: "References.StorageRoot must not be set on OpenOptions; StorageRoot is determined by Layout",
		}
	}
	if opts.References.WorktreeDir != "" {
		return &InvalidRepositoryInputError{
			Path:   location,
			Field:  "References.WorktreeDir",
			Value:  opts.References.WorktreeDir,
			Reason: "References.WorktreeDir must not be set on OpenOptions; WorktreeDir is determined by Layout",
		}
	}
	if opts.References.WorktreeID != "" {
		return &InvalidRepositoryInputError{
			Path:   location,
			Field:  "References.WorktreeID",
			Value:  opts.References.WorktreeID,
			Reason: "References.WorktreeID must not be set on OpenOptions; WorktreeID is determined by Layout",
		}
	}
	if opts.References.Backend != RefBackendUnset && !opts.References.Backend.Valid() {
		return &InvalidRepositoryInputError{
			Path:   location,
			Field:  "References.Backend",
			Value:  opts.References.Backend.String(),
			Reason: "invalid References.Backend value",
		}
	}
	if opts.References.Backend != RefBackendUnset && opts.References.Backend != RefBackendFiles {
		return &InvalidRepositoryInputError{
			Path:   location,
			Field:  "References.Backend",
			Value:  opts.References.Backend.String(),
			Reason: "References.Backend must not be set on OpenOptions; use RefBackend",
		}
	}
	if opts.Index.WorktreeID != "" {
		return &InvalidRepositoryInputError{
			Path:   location,
			Field:  "Index.WorktreeID",
			Value:  opts.Index.WorktreeID,
			Reason: "Index.WorktreeID must not be set on OpenOptions; WorktreeID is determined by Layout",
		}
	}
	if opts.Repository.Registry != nil {
		return &InvalidRepositoryInputError{
			Path:   location,
			Field:  "Repository.Registry",
			Reason: "Repository.Registry must not be set on OpenOptions; gitdir.Open constructs Registry",
		}
	}
	return opts.Index.Validate()
}

// Open resolves path as an exact `.git` repository directory or `.git` location
// file under `opts.Resolve` and assembles its [*repository.Repository] without
// searching parent directories, applying discovery trust, or mutating storage.
func Open(ctx context.Context, path string, opts OpenOptions) (*repository.Repository, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := validateOpenOptions(path, opts); err != nil {
		return nil, err
	}
	layout, err := Resolve(ctx, path, opts.Resolve)
	if err != nil {
		return nil, err
	}
	return openResolvedLayout(ctx, layout, opts)
}

// Open revalidates l's selected paths, recognition signature, discovery trust
// (when `l.Provenance == ProvenanceWalk`, before reading `<CommonDir>/config`),
// repository format, and reference-payload confinement before assembling its
// [*repository.Repository].
func (l Layout) Open(ctx context.Context, opts OpenOptions) (*repository.Repository, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	loc := cmp.Or(l.GitFile, l.GitDir)
	if opts.Resolve != (ResolveOptions{}) {
		return nil, &InvalidRepositoryInputError{
			Path:   loc,
			Field:  "Resolve",
			Reason: "Resolve must not be set on Layout.Open; layout paths are already resolved",
		}
	}
	if err := validateOpenOptions(loc, opts); err != nil {
		return nil, err
	}
	if l.GitDir == "" || strings.IndexByte(l.GitDir, 0) >= 0 {
		return nil, &repository.NoRepositoryError{Location: loc}
	}

	if l.GitFile != "" {
		targetDir, isDir, gfErr := ReadGitFile(l.GitFile)
		if gfErr != nil {
			if errors.Is(gfErr, os.ErrNotExist) {
				return nil, &repository.NoRepositoryError{Location: l.GitFile}
			}
			return nil, gfErr
		}
		if isDir {
			return nil, &repository.NoRepositoryError{Location: l.GitFile}
		}
		if fsio.CanonicalizeBestEffort(targetDir) != fsio.CanonicalizeBestEffort(l.GitDir) {
			return nil, &repository.NoRepositoryError{Location: l.GitFile}
		}
	}

	commonInput := l.CommonDir
	if commonInput == "" {
		var err error
		commonInput, _, err = ResolveCommonDir(l.GitDir)
		if err != nil {
			return nil, err
		}
	}
	objectsInput := l.ObjectsDir
	if objectsInput == "" {
		objectsInput = filepath.Join(commonInput, "objects")
	}

	ok, recErr := IsRecognizedGitDir(l.GitDir, commonInput, objectsInput)
	if recErr != nil {
		return nil, recErr
	}
	if !ok {
		return nil, &repository.NoRepositoryError{Location: loc}
	}

	canonGitDir := fsio.CanonicalizeBestEffort(l.GitDir)
	canonCommonDir := fsio.CanonicalizeBestEffort(commonInput)
	canonObjectsDir := fsio.CanonicalizeBestEffort(objectsInput)

	if l.Provenance == ProvenanceWalk && opts.Trust != nil {
		cand := Candidate{
			Path:        cmp.Or(l.GitFile, canonGitDir),
			GitDir:      canonGitDir,
			CommonDir:   canonCommonDir,
			GitFile:     l.GitFile,
			StartingDir: l.StartingDir,
		}
		switch {
		case l.GitFile != "":
			cand.WorktreeRoot = fsio.CanonicalizeBestEffort(filepath.Dir(l.GitFile))
			cand.IsBare = false
			cand.InPlaceDiscovery = false
		case l.InPlaceDiscovery:
			cand.WorktreeRoot = ""
			cand.IsBare = true
			cand.InPlaceDiscovery = true
		default:
			discDir := cmp.Or(l.DiscoveredDir, filepath.Dir(l.GitDir))
			cand.WorktreeRoot = fsio.CanonicalizeBestEffort(discDir)
			cand.IsBare = false
			cand.InPlaceDiscovery = false
		}
		if tErr := opts.Trust(ctx, cand); tErr != nil {
			return nil, tErr
		}
	}

	var (
		mode                    layoutResolutionMode
		discoveredContainingDir string
		worktreeOverride        = l.WorktreeOverride
	)
	if l.Provenance == ProvenanceWalk {
		if l.InPlaceDiscovery {
			mode = modeInPlaceBare
		} else {
			mode = modeDiscoveredDotGit
			if l.GitFile != "" {
				discoveredContainingDir = filepath.Dir(l.GitFile)
			} else {
				discoveredContainingDir = cmp.Or(l.DiscoveredDir, filepath.Dir(l.GitDir))
			}
		}
	} else {
		mode = modeExact
	}

	revalidated, err := finalizeRecognizedLayout(
		canonGitDir,
		canonCommonDir,
		canonObjectsDir,
		l.GitFile,
		l.StartingDir,
		discoveredContainingDir,
		worktreeOverride,
		worktreeOverride != "",
		l.NoImplicitWorktree,
		mode,
		l.Provenance,
	)
	if err != nil {
		return nil, err
	}
	if l.WorktreeID != "" {
		revalidated.WorktreeID = l.WorktreeID
	}

	return openResolvedLayout(ctx, revalidated, opts)
}

func collectAllWorktreeRoots(layout Layout) []string {
	var roots []string
	addRoot := func(p string) {
		if p == "" {
			return
		}
		canon := fsio.CanonicalizeBestEffort(p)
		if !slices.Contains(roots, canon) {
			roots = append(roots, canon)
		}
	}

	addRoot(layout.WorktreeRoot)

	if fmtOut, wtCfg, err := readRepositoryFormatAndWorktreeSettings(filepath.Join(layout.CommonDir, "config")); err == nil {
		if fmtOut.WorktreeConfig {
			if ov, oErr := overlayWorktreeConfigFile(filepath.Join(layout.CommonDir, "config.worktree"), wtCfg); oErr == nil {
				wtCfg = ov
			}
		}
		if !(wtCfg.hasBare && wtCfg.bare) {
			switch {
			case wtCfg.hasWorktree && strings.IndexByte(wtCfg.worktreePath, 0) < 0:
				if filepath.IsAbs(wtCfg.worktreePath) {
					addRoot(filepath.Clean(wtCfg.worktreePath))
				} else {
					addRoot(filepath.Join(layout.CommonDir, wtCfg.worktreePath))
				}
			case filepath.Base(layout.CommonDir) == ".git":
				addRoot(filepath.Dir(layout.CommonDir))
			}
		}
	}

	if entries, err := listWorktreeEntryNames(layout.CommonDir); err == nil {
		for _, e := range entries {
			id := e.Name()
			if id == "" || strings.HasPrefix(id, ".") {
				continue
			}
			regDir := filepath.Join(layout.CommonDir, "worktrees", id)
			if _, wtPath, bErr := readBacklinkGitDir(regDir); bErr == nil {
				addRoot(wtPath)
			}
		}
	}
	return roots
}

func isInternalAdminStorageRoot(target, canonGitDir, canonCommonDir string, worktreeRoots []string) bool {
	inAdmin := fsio.IsPathWithinRoot(target, canonGitDir) || fsio.IsPathWithinRoot(target, canonCommonDir)
	if !inAdmin {
		return false
	}
	for _, wtRoot := range worktreeRoots {
		if wtRoot == "" {
			continue
		}
		if fsio.IsPathWithinRoot(target, wtRoot) &&
			!fsio.IsStrictDescendant(canonGitDir, wtRoot) &&
			!fsio.IsStrictDescendant(canonCommonDir, wtRoot) {
			return false
		}
	}
	return true
}

func verifyRelativeNoSymlinkTraversal(ctx context.Context, baseDir, rawRel, displayPath, subject string) error {
	cleanBase := filepath.Clean(baseDir)
	cur := cleanBase
	for _, seg := range strings.Split(filepath.ToSlash(rawRel), "/") {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			parent := filepath.Dir(cur)
			cur = parent
			if !fsio.IsPathWithinRoot(cur, cleanBase) {
				// Stepped outside baseDir; external admission handles consent first.
				return nil
			}
			continue
		}
		next := filepath.Join(cur, seg)
		errPath := cmp.Or(displayPath, next)
		fi, err := os.Lstat(next)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || fsio.IsMissingOrNotDir(err) {
				return nil
			}
			if fsio.IsSymlinkLoop(err) {
				return &filetree.OutsideRootError{
					Path:   errPath,
					Reason: "symlink loop in " + subject,
				}
			}
			return &StorageFailureError{Path: errPath, Op: "lstat", Cause: err}
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return &filetree.OutsideRootError{
				Path:   errPath,
				Reason: subject + " traverses symbolic link",
			}
		}
		cur = next
	}
	return nil
}

func checkNoRelativeSymlinkTraversal(ctx context.Context, baseDir, rawRel string) error {
	return verifyRelativeNoSymlinkTraversal(ctx, baseDir, rawRel, "", "reference storage payload root")
}

func sameResolvedPath(resolved, raw string) bool {
	resolvedClean := filepath.Clean(resolved)
	expandedRaw := fsio.ExpandShortPath(filepath.Clean(raw))
	if resolvedClean == expandedRaw {
		return true
	}
	if runtime.GOOS == "windows" {
		resVol := filepath.VolumeName(resolvedClean)
		expVol := filepath.VolumeName(expandedRaw)
		return strings.EqualFold(resVol, expVol) && resolvedClean[len(resVol):] == expandedRaw[len(expVol):]
	}
	return false
}

func inspectSymlinkFreeTarget(ctx context.Context, rawPath, subject string) (os.FileInfo, error, error) {
	clean := filepath.Clean(rawPath)
	resolved, ok, err := fsio.ResolveAncestorSymlinks(ctx, clean, fsio.MissingAnySuffix, fsio.OSSymlinkResolver())
	if err != nil {
		if isContextErr(err) {
			return nil, nil, err
		}
		if fsio.IsSymlinkLoop(err) {
			return nil, nil, &filetree.OutsideRootError{
				Path:   rawPath,
				Reason: "symlink loop in " + subject,
			}
		}
		if !fsio.IsMissingOrNotDir(err) {
			return nil, nil, &StorageFailureError{Path: rawPath, Op: "realpath", Cause: err}
		}
	} else if !ok {
		return nil, nil, &filetree.OutsideRootError{
			Path:   rawPath,
			Reason: "symlink loop in " + subject,
		}
	}
	if ok && !sameResolvedPath(resolved, clean) {
		return nil, nil, &filetree.OutsideRootError{
			Path:   rawPath,
			Reason: subject + " traverses symbolic link",
		}
	}
	fi, lErr := os.Lstat(clean)
	if lErr != nil {
		if fsio.IsSymlinkLoop(lErr) {
			return nil, nil, &filetree.OutsideRootError{
				Path:   rawPath,
				Reason: "symlink loop in " + subject,
			}
		}
		return nil, lErr, nil
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, nil, &filetree.OutsideRootError{
			Path:   rawPath,
			Reason: "symlinked " + subject,
		}
	}
	return fi, nil, nil
}

func verifyExistingSymlinkFreeDir(
	ctx context.Context,
	rootPath string,
	subject string,
	onMissingOrNotDir func(reason string) error,
) error {
	fi, lErr, err := inspectSymlinkFreeTarget(ctx, rootPath, subject)
	if err != nil {
		return err
	}
	if lErr != nil {
		if fsio.IsMissingOrNotDir(lErr) {
			return onMissingOrNotDir(lErr.Error())
		}
		return &StorageFailureError{Path: rootPath, Op: "lstat", Cause: lErr}
	}
	if !fi.IsDir() {
		return onMissingOrNotDir(subject + " is not a directory")
	}
	cleanRoot := filepath.Clean(rootPath)
	eval, evalErr := filepath.EvalSymlinks(cleanRoot)
	if evalErr != nil {
		if fsio.IsMissingOrNotDir(evalErr) {
			return onMissingOrNotDir(evalErr.Error())
		}
		if fsio.IsSymlinkLoop(evalErr) {
			return &filetree.OutsideRootError{
				Path:   rootPath,
				Reason: "symlink loop in " + subject,
			}
		}
		return &StorageFailureError{Path: rootPath, Op: "realpath", Cause: evalErr}
	}
	if !sameResolvedPath(eval, cleanRoot) {
		return &filetree.OutsideRootError{
			Path:   rootPath,
			Reason: subject + " traverses symbolic link",
		}
	}
	return nil
}

func verifySymlinkFreeDirectory(ctx context.Context, rootPath, repoLoc string) error {
	return verifyExistingSymlinkFreeDir(ctx, rootPath, "reference storage payload root", func(string) error {
		return &repository.NoRepositoryError{Location: repoLoc}
	})
}

func checkPayloadWithinAccessBoundary(payloadRoot, startingDir, rawBoundary string) error {
	if rawBoundary == "" {
		return nil
	}
	absBound, err := resolveInputAgainstBase(rawBoundary, startingDir)
	if err != nil {
		return err
	}
	cleanBound := filepath.Clean(absBound)
	canonBound := fsio.CanonicalizeBestEffort(cleanBound)
	_, within, rErr := fsio.ResolveWithinRoots(payloadRoot, []string{cleanBound}, []string{canonBound})
	if rErr != nil || !within {
		return &filetree.OutsideRootError{
			Path:   payloadRoot,
			Reason: fmt.Sprintf("reference storage payload root is outside Files.AccessBoundary %q", rawBoundary),
		}
	}
	return nil
}

func admitAndConfinePayloadRoot(
	ctx context.Context,
	layout Layout,
	opts OpenOptions,
) (storageRoot string, payloadTree filetree.Tree, err error) {
	if !layout.Format.HasRefStoragePayload {
		return layout.CommonDir, nil, nil
	}
	rawPayload := layout.Format.RefStoragePayload
	if strings.IndexByte(rawPayload, 0) >= 0 {
		return "", nil, &InvalidRepositoryInputError{
			Path:   layout.CommonDir,
			Field:  "RefStoragePayload",
			Value:  rawPayload,
			Reason: "reference storage payload contains NUL byte",
		}
	}

	if rawPayload != "" && !filepath.IsAbs(rawPayload) {
		if err := checkNoRelativeSymlinkTraversal(ctx, layout.CommonDir, rawPayload); err != nil {
			return "", nil, err
		}
	}

	lexicalRoot := layout.ReferenceStorageRoot()
	if rawPayload != "" {
		for _, adminDir := range []string{layout.CommonDir, layout.GitDir} {
			if adminDir == "" {
				continue
			}
			cleanAdmin := filepath.Clean(adminDir)
			if fsio.IsPathWithinRoot(lexicalRoot, cleanAdmin) {
				if rel, relErr := filepath.Rel(cleanAdmin, lexicalRoot); relErr == nil && rel != "." {
					if err := checkNoRelativeSymlinkTraversal(ctx, cleanAdmin, rel); err != nil {
						return "", nil, err
					}
				}
			}
		}
	}

	worktreeRoots := collectAllWorktreeRoots(layout)
	inAdmin := isInternalAdminStorageRoot(lexicalRoot, layout.GitDir, layout.CommonDir, worktreeRoots)

	if !inAdmin {
		origin := urlpolicy.Origin{
			Kind:   urlpolicy.OriginRemoteConfig,
			Source: layout.LocalConfigPath(),
			Key:    "extensions.refStorage",
			Base:   layout.CommonDir,
		}
		if opts.RefBackend != RefBackendUnset {
			origin = opts.RefStorageOrigin
			if origin == (urlpolicy.Origin{}) {
				origin = urlpolicy.Origin{Key: "RefBackend"}
			}
			if origin.Base == "" {
				origin.Base = layout.CommonDir
			}
		}
		if err := urlpolicy.Check(ctx, opts.URLPolicy, urlpolicy.URLCheckRequest{
			Target: lexicalRoot,
			Origin: origin,
		}); err != nil {
			return "", nil, err
		}
		if opts.TreeSupplier == nil {
			return "", nil, &filetree.OutsideRootError{
				Path:   lexicalRoot,
				Reason: "external reference storage payload requires TreeSupplier",
			}
		}

		suppliedTree, tErr := opts.TreeSupplier.OpenTree(ctx, lexicalRoot)
		if tErr != nil {
			if errors.Is(tErr, filetree.ErrNoEntry) || errors.Is(tErr, os.ErrNotExist) {
				if bErr := checkPayloadWithinAccessBoundary(lexicalRoot, layout.StartingDir, opts.References.Files.AccessBoundary); bErr != nil {
					return "", nil, bErr
				}
				if vErr := verifySymlinkFreeDirectory(ctx, lexicalRoot, layout.GitDir); vErr != nil {
					return "", nil, vErr
				}
				return "", nil, &repository.NoRepositoryError{Location: layout.GitDir}
			}
			return "", nil, tErr
		}
		if suppliedTree == nil {
			return "", nil, &filetree.OutsideRootError{
				Path:   lexicalRoot,
				Reason: "TreeSupplier returned nil Tree",
			}
		}

		if err := checkPayloadWithinAccessBoundary(lexicalRoot, layout.StartingDir, opts.References.Files.AccessBoundary); err != nil {
			_ = suppliedTree.Close()
			return "", nil, err
		}
		if vErr := verifySymlinkFreeDirectory(ctx, lexicalRoot, layout.GitDir); vErr != nil {
			_ = suppliedTree.Close()
			return "", nil, vErr
		}
		return lexicalRoot, suppliedTree, nil
	}

	if err := checkPayloadWithinAccessBoundary(lexicalRoot, layout.StartingDir, opts.References.Files.AccessBoundary); err != nil {
		return "", nil, err
	}
	if rawPayload != "" {
		if vErr := verifySymlinkFreeDirectory(ctx, lexicalRoot, layout.GitDir); vErr != nil {
			return "", nil, vErr
		}
	}
	osTree, oErr := filetree.OpenOS(lexicalRoot, filetree.OSOptions{CreateRoot: false})
	if oErr != nil {
		if fsio.IsMissingOrNotDir(oErr) {
			return "", nil, &repository.NoRepositoryError{Location: layout.GitDir}
		}
		return "", nil, oErr
	}
	return lexicalRoot, osTree, nil
}

func oppositeFormat(f object.Format) object.Format {
	switch f {
	case object.SHA1:
		return object.SHA256
	case object.SHA256:
		return object.SHA1
	default:
		return object.FormatUnset
	}
}

func classifyObjectOpenError(
	ctx context.Context,
	objectsDir string,
	expected object.Format,
	objOpts ObjectOptions,
	err error,
) error {
	var fme *object.FormatMismatchError
	if errors.As(err, &fme) && fme != nil {
		return &repository.InconsistentPartsError{
			Part:           "objects",
			ExpectedFormat: expected,
			ActualFormat:   fme.Actual,
			Reason:         err.Error(),
		}
	}
	if errors.Is(err, object.ErrCorrupt) || errors.Is(err, pack.ErrInvalid) {
		other := oppositeFormat(expected)
		if other.Valid() {
			probeOpts := objOpts
			if probeOpts.MinPrefixHexLen > other.HexSize() {
				probeOpts.MinPrefixHexLen = 0
			}
			if probeStore, pErr := OpenObjects(ctx, objectsDir, other, probeOpts); pErr == nil {
				_ = probeStore.Close()
				return &repository.InconsistentPartsError{
					Part:           "objects",
					ExpectedFormat: expected,
					ActualFormat:   other,
					Reason:         fmt.Sprintf("object directory records use %q, repository format expects %q: %v", other, expected, err),
				}
			}
		}
	}
	return err
}

func classifyRefOpenError(
	ctx context.Context,
	commonDir string,
	expected object.Format,
	refOpts ReferenceOptions,
	err error,
) error {
	var fme *object.FormatMismatchError
	if errors.As(err, &fme) && fme != nil {
		return &repository.InconsistentPartsError{
			Part:           "references",
			ExpectedFormat: expected,
			ActualFormat:   fme.Actual,
			Reason:         err.Error(),
		}
	}
	var rc *reference.CorruptError
	if errors.As(err, &rc) && rc != nil {
		switch {
		case strings.Contains(rc.Detail, "version 1 table requires sha1 repository format"),
			strings.Contains(rc.Detail, "table hash sha1 disagrees with repository format"):
			return &repository.InconsistentPartsError{
				Part:           "references",
				ExpectedFormat: expected,
				ActualFormat:   object.SHA1,
				Reason:         rc.Error(),
			}
		case strings.Contains(rc.Detail, "table hash s256 disagrees with repository format"):
			return &repository.InconsistentPartsError{
				Part:           "references",
				ExpectedFormat: expected,
				ActualFormat:   object.SHA256,
				Reason:         rc.Error(),
			}
		}
	}
	if errors.Is(err, reference.ErrCorrupt) {
		other := oppositeFormat(expected)
		if other.Valid() {
			if probeRefs, pErr := OpenReferences(ctx, commonDir, other, refOpts); pErr == nil {
				_ = probeRefs.Close()
				return &repository.InconsistentPartsError{
					Part:           "references",
					ExpectedFormat: expected,
					ActualFormat:   other,
					Reason:         fmt.Sprintf("reference store records use %q, repository format expects %q: %v", other, expected, err),
				}
			}
		}
	}
	return err
}

func verifyRealReferenceStoreDirectory(ctx context.Context, dirPath, repoLoc string, enforceSymlinkFree bool) error {
	if enforceSymlinkFree {
		return verifySymlinkFreeDirectory(ctx, dirPath, repoLoc)
	}
	fi, err := os.Stat(dirPath)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return &repository.NoRepositoryError{Location: repoLoc}
		}
		return &StorageFailureError{Path: dirPath, Op: "stat", Cause: err}
	}
	if !fi.IsDir() {
		return &repository.NoRepositoryError{Location: repoLoc}
	}
	return nil
}

func verifyReftableHeadSignature(
	ctx context.Context,
	selectedRefs *ReferenceStore,
	privateNames func(reference.Name) bool,
	repoLoc string,
) error {
	privRT, sharedRT := selectedRefs.ReftableStores()
	isHeadPrivate := true
	if privateNames != nil {
		isHeadPrivate = privateNames(reference.MustNewName("HEAD"))
	}
	activeRT := sharedRT
	if privRT != nil && isHeadPrivate {
		activeRT = privRT
	}
	if activeRT == nil {
		return &repository.NoRepositoryError{Location: repoLoc}
	}
	snap, err := activeRT.OpenPhysicalStack(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = snap.Close() }()
	if snap.FailedCorruptErr != nil {
		return snap.FailedCorruptErr
	}
	for i := len(snap.Tables) - 1; i >= 0; i-- {
		rec, ok, lErr := snap.Tables[i].Reader.LookupRefRecord(ctx, "HEAD")
		if lErr != nil {
			return lErr
		}
		if !ok {
			continue
		}
		switch rec.Type {
		case reftable.RefTypeDelete:
			return &repository.NoRepositoryError{Location: repoLoc}
		case reftable.RefTypeSymbolic:
			if !strings.HasPrefix(rec.Target, "refs/") {
				return &repository.NoRepositoryError{Location: repoLoc}
			}
			return nil
		case reftable.RefTypeDirect, reftable.RefTypePeeled:
			return nil
		default:
			return &repository.NoRepositoryError{Location: repoLoc}
		}
	}
	return &repository.NoRepositoryError{Location: repoLoc}
}

func openResolvedLayout(ctx context.Context, layout Layout, opts OpenOptions) (*repository.Repository, error) {
	if layout.Format.CompatObjectFormat.Valid() && opts.Repository.MappingTable == nil {
		return nil, &repository.UnsupportedFormatError{
			Location:    layout.LocalConfigPath(),
			Declaration: "extensions.compatObjectFormat",
			Value:       layout.Format.CompatObjectFormat.String(),
			Version:     layout.Format.Version,
			HasVersion:  layout.Format.HasVersion,
			Reason:      "extensions.compatObjectFormat requires hash translation support (Repository.MappingTable)",
		}
	}

	effLayout := layout
	if opts.RefBackend != RefBackendUnset {
		if !opts.RefBackend.Valid() {
			return nil, &repository.UnsupportedFormatError{
				Declaration: cmp.Or(opts.RefStorageOrigin.Key, "RefBackend"),
				Value:       opts.RefBackend.String(),
				Version:     effLayout.Format.Version,
				HasVersion:  effLayout.Format.HasVersion,
				Reason:      fmt.Sprintf("unsupported reference backend %q (expected files or reftable)", opts.RefBackend),
			}
		}
		hasOvPayload := opts.RefStoragePayload.IsSet()
		rawOvPayload := opts.RefStoragePayload.ValueOrZero()
		if hasOvPayload && opts.RefBackend == RefBackendFiles &&
			(rawOvPayload == "" || filepath.Clean(rawOvPayload) == ".") {
			return nil, &repository.UnsupportedFormatError{
				Declaration: cmp.Or(opts.RefStorageOrigin.Key, "RefBackend"),
				Value:       "files://" + rawOvPayload,
				Version:     effLayout.Format.Version,
				HasVersion:  effLayout.Format.HasVersion,
				Reason:      "files reference storage payload collides with common directory recognition stubs",
			}
		}
		effLayout.Format.RefBackend = opts.RefBackend
		effLayout.Format.RefStoragePayload = rawOvPayload
		effLayout.Format.HasRefStoragePayload = hasOvPayload
	}

	storageRoot, payloadTree, err := admitAndConfinePayloadRoot(ctx, effLayout, opts)
	if err != nil {
		return nil, err
	}
	cleanupPayloadTree := func() {
		if payloadTree != nil {
			_ = payloadTree.Close()
		}
	}

	hasPayload := effLayout.Format.HasRefStoragePayload

	// Ensure real shared reference storage directory exists before opening store
	// bricks so missing payload roots or missing reftable/ stacks report
	// NoRepositoryError without creating directories.
	switch effLayout.Format.RefBackend {
	case RefBackendFiles:
		if vErr := verifyRealReferenceStoreDirectory(ctx, storageRoot, effLayout.GitDir, hasPayload); vErr != nil {
			cleanupPayloadTree()
			return nil, vErr
		}
	case RefBackendReftable:
		if payloadTree != nil {
			if _, lErr := payloadTree.Lstat(ctx, "reftable"); lErr != nil {
				cleanupPayloadTree()
				if errors.Is(lErr, filetree.ErrNoEntry) {
					return nil, &repository.NoRepositoryError{Location: effLayout.GitDir}
				}
				return nil, lErr
			}
		}
		if vErr := verifyRealReferenceStoreDirectory(ctx, filepath.Join(storageRoot, "reftable"), effLayout.GitDir, hasPayload); vErr != nil {
			cleanupPayloadTree()
			return nil, vErr
		}
	}

	var linkedRefDir string
	if effLayout.IsLinkedWorktree() {
		if hasPayload {
			if sErr := checkNoRelativeSymlinkTraversal(ctx, storageRoot, filepath.Join("worktrees", effLayout.WorktreeID)); sErr != nil {
				cleanupPayloadTree()
				return nil, sErr
			}
			linkedRefDir = filepath.Join(storageRoot, "worktrees", effLayout.WorktreeID)
		} else {
			linkedRefDir = effLayout.GitDir
		}
		checkLinked := linkedRefDir
		if effLayout.Format.RefBackend == RefBackendReftable {
			checkLinked = filepath.Join(linkedRefDir, "reftable")
		}
		if vErr := verifyRealReferenceStoreDirectory(ctx, checkLinked, effLayout.GitDir, hasPayload); vErr != nil {
			cleanupPayloadTree()
			return nil, vErr
		}
	}

	objOpts := opts.Objects
	objOpts.SharedDir = effLayout.CommonDir
	if effLayout.Format.PreciousObjects {
		objOpts.Precious = true
	}
	if effLayout.Format.HasPartialClone {
		objOpts.PromisorConfigured = true
	}
	objs, objErr := OpenObjects(ctx, effLayout.ObjectsDir, effLayout.Format.ObjectFormat, objOpts)
	if objErr != nil {
		cleanupPayloadTree()
		return nil, classifyObjectOpenError(ctx, effLayout.ObjectsDir, effLayout.Format.ObjectFormat, objOpts, objErr)
	}

	refOpts := opts.References
	refOpts.StorageRoot = storageRoot
	refOpts.WorktreeDir = ""
	refOpts.WorktreeID = ""
	refOpts.Backend = effLayout.Format.RefBackend
	if hasPayload {
		refOpts.Files.AccessBoundary = storageRoot
	}

	mainRefs, refErr := OpenReferences(ctx, effLayout.CommonDir, effLayout.Format.ObjectFormat, refOpts)
	if refErr != nil {
		_ = objs.Close()
		cleanupPayloadTree()
		return nil, classifyRefOpenError(ctx, effLayout.CommonDir, effLayout.Format.ObjectFormat, refOpts, refErr)
	}

	selectedRefs := mainRefs
	selectedFilesHeadDir := storageRoot
	closeOpenedRefs := func() {
		if selectedRefs != nil && selectedRefs != mainRefs {
			_ = selectedRefs.Close()
		}
		if mainRefs != nil {
			_ = mainRefs.Close()
		}
	}
	if effLayout.IsLinkedWorktree() {
		wtRefs, wtErr := mainRefs.OpenWorktree(ctx, linkedRefDir, effLayout.WorktreeID)
		if wtErr != nil {
			closeOpenedRefs()
			_ = objs.Close()
			cleanupPayloadTree()
			wtProbeOpts := refOpts
			wtProbeOpts.WorktreeDir = linkedRefDir
			wtProbeOpts.WorktreeID = effLayout.WorktreeID
			return nil, classifyRefOpenError(ctx, effLayout.CommonDir, effLayout.Format.ObjectFormat, wtProbeOpts, wtErr)
		}
		selectedRefs = wtRefs
		selectedFilesHeadDir = linkedRefDir
	}

	// Verify real reference-store HEAD exists without validating its reference
	// target.
	switch effLayout.Format.RefBackend {
	case RefBackendFiles:
		if payloadTree != nil {
			headRel := "HEAD"
			if effLayout.IsLinkedWorktree() && hasPayload {
				headRel = filepath.ToSlash(filepath.Join("worktrees", effLayout.WorktreeID, "HEAD"))
			}
			if !effLayout.IsLinkedWorktree() || hasPayload {
				fi, lErr := payloadTree.Lstat(ctx, headRel)
				if lErr != nil {
					closeOpenedRefs()
					_ = objs.Close()
					cleanupPayloadTree()
					if errors.Is(lErr, filetree.ErrNoEntry) {
						return nil, &repository.NoRepositoryError{Location: effLayout.GitDir}
					}
					return nil, lErr
				}
				if fi.Kind == filetree.KindSymlink {
					linkText, rlErr := payloadTree.Readlink(ctx, headRel)
					if rlErr != nil {
						closeOpenedRefs()
						_ = objs.Close()
						cleanupPayloadTree()
						return nil, rlErr
					}
					if !strings.HasPrefix(filepath.ToSlash(linkText), "refs/") {
						closeOpenedRefs()
						_ = objs.Close()
						cleanupPayloadTree()
						return nil, &repository.NoRepositoryError{Location: effLayout.GitDir}
					}
				}
			}
		}
		headOK, hErr := CheckHeadSignature(filepath.Join(selectedFilesHeadDir, "HEAD"))
		if hErr != nil {
			closeOpenedRefs()
			_ = objs.Close()
			cleanupPayloadTree()
			return nil, hErr
		}
		if !headOK {
			closeOpenedRefs()
			_ = objs.Close()
			cleanupPayloadTree()
			return nil, &repository.NoRepositoryError{Location: effLayout.GitDir}
		}

	case RefBackendReftable:
		if hErr := verifyReftableHeadSignature(ctx, selectedRefs, opts.References.PrivateNames, effLayout.GitDir); hErr != nil {
			closeOpenedRefs()
			_ = objs.Close()
			cleanupPayloadTree()
			return nil, hErr
		}
	}

	repoOpts := opts.Repository
	if repoOpts.ImplicitHead.IsZero() {
		repoOpts.ImplicitHead = reference.MustNewName("HEAD")
	}
	if opts.EnableReplacements {
		replMap, replErr := replace.LoadFromRefs(ctx, effLayout.Format.ObjectFormat, reference.RawView(selectedRefs))
		if replErr != nil {
			closeOpenedRefs()
			_ = objs.Close()
			cleanupPayloadTree()
			return nil, replErr
		}
		prevWrap := repoOpts.Object.WrapReader
		repoOpts.Object.WrapReader = func(base object.Reader) object.Reader {
			wrapped := base
			if prevWrap != nil {
				wrapped = prevWrap(wrapped)
			}
			return replace.MustNewReader(wrapped, replMap)
		}
	}

	reg, regErr := NewRegistry(effLayout, objs, selectedRefs, RegistryOptions{
		Index:        opts.Index,
		Workspace:    opts.Workspace,
		Ignore:       opts.Ignore,
		Filter:       opts.Filter,
		URLPolicy:    opts.URLPolicy,
		TreeSupplier: opts.TreeSupplier,
		Trust:        opts.Trust,
	})
	if regErr != nil {
		closeOpenedRefs()
		_ = objs.Close()
		cleanupPayloadTree()
		return nil, regErr
	}
	reg.attachCloser(objs)
	reg.attachCloser(mainRefs)
	if selectedRefs != mainRefs {
		reg.attachCloser(selectedRefs)
	}
	if payloadTree != nil {
		reg.attachCloser(payloadTree)
	}

	repoOpts.Registry = reg
	repo, newErr := repository.NewContext(ctx, objs, selectedRefs, repoOpts)
	if newErr != nil {
		_ = reg.Close()
		return nil, newErr
	}
	return repo, nil
}

// RegistryOf returns the [*Registry] attached to repo when repo was opened via
// [Open] or assembled with a [*Registry].
func RegistryOf(repo *repository.Repository) (*Registry, bool) {
	if repo == nil {
		return nil, false
	}
	reg, err := repo.RequireRegistry("gitdir.RegistryOf")
	if err != nil {
		return nil, false
	}
	gdReg, ok := reg.(*Registry)
	return gdReg, ok && gdReg != nil
}

// LayoutOf returns the [Layout] of repo when repo carries a [*Registry].
func LayoutOf(repo *repository.Repository) (Layout, bool) {
	reg, ok := RegistryOf(repo)
	if !ok {
		return Layout{}, false
	}
	return reg.Layout(), true
}

// Close closes all closable resources attached to repo by delegating to
// [repository.Repository.Close]. It is a no-op when repo is nil.
func Close(repo *repository.Repository) error {
	if repo == nil {
		return nil
	}
	return repo.Close()
}
