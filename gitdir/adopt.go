package gitdir

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/repository"
	objmidx "github.com/greatliontech/git-go/stores/object/midx"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
)

// HardLinkMode controls whether object adoption during [Init] copies object
// files, attempts hard-linking with byte-copy fallback, or requires hard-linking.
type HardLinkMode uint8

const (
	// HardLinkNever always copies object bytes without hard-linking (zero-value default).
	HardLinkNever HardLinkMode = 0
	// HardLinkFallback attempts hard-linking and falls back to byte copy on
	// cross-device, permission, or unsupported-filesystem link errors.
	HardLinkFallback HardLinkMode = 1
	// HardLinkRequire requires hard-linking and fails with [*StorageFailureError]
	// if any link call fails.
	HardLinkRequire HardLinkMode = 2
)

// Valid reports whether m is a defined [HardLinkMode] value.
func (m HardLinkMode) Valid() bool {
	return m <= HardLinkRequire
}

// String returns a human-readable name for m.
func (m HardLinkMode) String() string {
	switch m {
	case HardLinkNever:
		return "never"
	case HardLinkFallback:
		return "fallback"
	case HardLinkRequire:
		return "require"
	default:
		return fmt.Sprintf("HardLinkMode(%d)", uint8(m))
	}
}

// AdoptionOptions configures importing objects from an existing local source
// repository during [Init].
//
// Zero-value scalar fields carry literal zero/empty semantics
// ([HardLinkNever]); when SourceDir is empty, object adoption is inactive.
// Source discovery trust is governed by `InitOptions.Open.Trust`.
type AdoptionOptions struct {
	SourceDir    string
	HardLinkMode HardLinkMode
}

// DefaultAdoptionOptions returns the baseline [AdoptionOptions] with object
// adoption inactive and [HardLinkNever] selected.
func DefaultAdoptionOptions() AdoptionOptions {
	return AdoptionOptions{}
}

type adoptHooks struct {
	afterSourceStat  func(srcPath string)
	forceHardLinkErr error
}

type admittedAdoptionSource struct {
	gitDir     string
	commonDir  string
	objectsDir string
}

func locateSingleLevelRepositoryCandidate(absSource string) (cand Candidate, ok bool, err error) {
	// 1. Try <absSource>/.git as a location file or recognized .git directory.
	dotGit := filepath.Join(absSource, ".git")
	targetDir, isDir, gfErr := ReadGitFile(dotGit)
	switch {
	case gfErr == nil && !isDir:
		commonDir, _, recOK, recErr := recognizeCandidateWithOverrides(targetDir, "", false, "", false)
		if recErr != nil {
			return Candidate{}, false, recErr
		}
		if !recOK {
			return Candidate{}, false, nil
		}
		return Candidate{
			Path:             dotGit,
			GitDir:           fsio.CanonicalizeBestEffort(targetDir),
			CommonDir:        fsio.CanonicalizeBestEffort(commonDir),
			WorktreeRoot:     fsio.CanonicalizeBestEffort(absSource),
			GitFile:          dotGit,
			IsBare:           false,
			InPlaceDiscovery: false,
		}, true, nil

	case gfErr == nil && isDir:
		commonDir, _, recOK, recErr := recognizeCandidateWithOverrides(dotGit, "", false, "", false)
		if recErr != nil {
			return Candidate{}, false, recErr
		}
		if recOK {
			canonGit := fsio.CanonicalizeBestEffort(dotGit)
			return Candidate{
				Path:             canonGit,
				GitDir:           canonGit,
				CommonDir:        fsio.CanonicalizeBestEffort(commonDir),
				WorktreeRoot:     fsio.CanonicalizeBestEffort(absSource),
				IsBare:           false,
				InPlaceDiscovery: false,
			}, true, nil
		}

	case errors.Is(gfErr, os.ErrNotExist):
		// Proceed to check absSource directly.

	default:
		return Candidate{}, false, gfErr
	}

	// 2. Try absSource directly as a .git file or bare/exact repository directory.
	targetDir, isDir, gfErr = ReadGitFile(absSource)
	if gfErr != nil {
		if errors.Is(gfErr, os.ErrNotExist) {
			return Candidate{}, false, nil
		}
		return Candidate{}, false, gfErr
	}
	if !isDir {
		commonDir, _, recOK, recErr := recognizeCandidateWithOverrides(targetDir, "", false, "", false)
		if recErr != nil {
			return Candidate{}, false, recErr
		}
		if !recOK {
			return Candidate{}, false, nil
		}
		gitFile := canonicalizeParentKeepLeaf(absSource)
		return Candidate{
			Path:             gitFile,
			GitDir:           fsio.CanonicalizeBestEffort(targetDir),
			CommonDir:        fsio.CanonicalizeBestEffort(commonDir),
			WorktreeRoot:     fsio.CanonicalizeBestEffort(filepath.Dir(gitFile)),
			GitFile:          gitFile,
			IsBare:           false,
			InPlaceDiscovery: false,
		}, true, nil
	}

	commonDir, _, recOK, recErr := recognizeCandidateWithOverrides(absSource, "", false, "", false)
	if recErr != nil {
		return Candidate{}, false, recErr
	}
	if !recOK {
		return Candidate{}, false, nil
	}
	canonGit := fsio.CanonicalizeBestEffort(absSource)
	return Candidate{
		Path:             canonGit,
		GitDir:           canonGit,
		CommonDir:        fsio.CanonicalizeBestEffort(commonDir),
		IsBare:           true,
		InPlaceDiscovery: true,
	}, true, nil
}

func admitAdoptionSource(
	ctx context.Context,
	adoptOpts AdoptionOptions,
	targetFormat object.Format,
	trustFn TrustFunc,
) (admittedAdoptionSource, error) {
	if !adoptOpts.HardLinkMode.Valid() {
		return admittedAdoptionSource{}, &InvalidRepositoryInputError{
			Path:   adoptOpts.SourceDir,
			Field:  "Adoption.HardLinkMode",
			Value:  adoptOpts.HardLinkMode.String(),
			Reason: "invalid HardLinkMode",
		}
	}
	if strings.IndexByte(adoptOpts.SourceDir, 0) >= 0 {
		return admittedAdoptionSource{}, &InvalidRepositoryInputError{
			Path:   adoptOpts.SourceDir,
			Field:  "Adoption.SourceDir",
			Value:  adoptOpts.SourceDir,
			Reason: "source path contains NUL byte",
		}
	}
	if err := checkContext(ctx); err != nil {
		return admittedAdoptionSource{}, err
	}
	absSource, err := resolveInputAgainstBase(adoptOpts.SourceDir, "")
	if err != nil {
		return admittedAdoptionSource{}, err
	}

	cand, ok, err := locateSingleLevelRepositoryCandidate(absSource)
	if err != nil {
		return admittedAdoptionSource{}, err
	}
	if !ok {
		return admittedAdoptionSource{}, &repository.NoRepositoryError{Location: absSource}
	}

	if trustFn != nil {
		if tErr := trustFn(ctx, cand); tErr != nil {
			return admittedAdoptionSource{}, tErr
		}
	}

	srcFmt, fErr := ReadRepositoryFormat(filepath.Join(cand.CommonDir, "config"))
	if fErr != nil {
		return admittedAdoptionSource{}, fErr
	}
	if srcFmt.ObjectFormat != targetFormat {
		return admittedAdoptionSource{}, &repository.InconsistentPartsError{
			Part:           "adoption",
			ExpectedFormat: targetFormat,
			ActualFormat:   srcFmt.ObjectFormat,
			Reason:         fmt.Sprintf("adoption source %q declares object format %q, target expects %q", absSource, srcFmt.ObjectFormat, targetFormat),
		}
	}

	srcObjectsDir := filepath.Join(cand.CommonDir, "objects")
	objFI, lErr := os.Lstat(srcObjectsDir)
	if lErr != nil {
		if fsio.IsMissingOrNotDir(lErr) {
			return admittedAdoptionSource{}, &repository.NoRepositoryError{Location: absSource}
		}
		return admittedAdoptionSource{}, &StorageFailureError{
			Path:  srcObjectsDir,
			Op:    "lstat",
			Cause: lErr,
		}
	}
	if !objFI.IsDir() {
		return admittedAdoptionSource{}, &InvalidRepositoryInputError{
			Path:   srcObjectsDir,
			Field:  "Adoption.SourceDir",
			Value:  adoptOpts.SourceDir,
			Reason: "source object path is a symbolic link or non-directory",
		}
	}

	return admittedAdoptionSource{
		gitDir:     cand.GitDir,
		commonDir:  cand.CommonDir,
		objectsDir: srcObjectsDir,
	}, nil
}

func streamValidatedSourceAlternates(
	ctx context.Context,
	srcPath, srcObjectsDir string,
	afterSourceStat func(string),
) ([]string, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	preFI, preID, err := fsio.LstatWithIdentity(srcPath)
	if err != nil {
		return nil, &StorageFailureError{Path: srcPath, Op: "lstat", Cause: err}
	}
	if !preFI.Mode().IsRegular() {
		return nil, &InvalidRepositoryInputError{
			Path:   srcPath,
			Field:  "Adoption.SourceDir",
			Reason: "symbolic link or non-regular entry in source object directory",
		}
	}
	preSize := preFI.Size()
	preMod := preFI.ModTime()

	if afterSourceStat != nil {
		afterSourceStat(srcPath)
	}

	f, oErr := fsio.OpenRegularNoFollow(srcPath)
	if oErr != nil {
		return nil, &StorageFailureError{Path: srcPath, Op: "open", Cause: oErr}
	}
	defer func() { _ = f.Close() }()

	openFI, openID, stErr := fsio.StatFileWithIdentity(f)
	if stErr != nil {
		return nil, &StorageFailureError{Path: srcPath, Op: "stat", Cause: stErr}
	}
	if !openFI.Mode().IsRegular() || !openID.SameAs(preID) || openFI.Size() != preSize {
		return nil, &StorageFailureError{
			Path:  srcPath,
			Op:    "adopt-revalidate",
			Cause: fmt.Errorf("source file %q changed before read", srcPath),
		}
	}

	lr := io.LimitReader(f, preSize+1)
	var (
		chunk      [32 * 1024]byte
		carry      []byte
		rawEntries []string
		totalRead  int64
	)
	for {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		n, rErr := lr.Read(chunk[:])
		if n > 0 {
			totalRead += int64(n)
			carry = append(carry, chunk[:n]...)
			if idx := bytes.LastIndexByte(carry, '\n'); idx >= 0 {
				rawEntries = append(rawEntries, multi.ParseAlternates(carry[:idx+1])...)
				carry = append(carry[:0], carry[idx+1:]...)
			}
			if len(carry) > 1 && carry[0] == '#' {
				carry = carry[:1]
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			return nil, &StorageFailureError{Path: srcPath, Op: "read", Cause: rErr}
		}
	}
	if len(carry) > 0 {
		rawEntries = append(rawEntries, multi.ParseAlternates(carry)...)
	}
	if totalRead != preSize {
		return nil, &StorageFailureError{
			Path:  srcPath,
			Op:    "adopt-revalidate",
			Cause: fmt.Errorf("source file %q byte count changed during read (expected %d, got %d)", srcPath, preSize, totalRead),
		}
	}

	postOpenFI, postErr := f.Stat()
	if postErr != nil {
		return nil, &StorageFailureError{Path: srcPath, Op: "stat", Cause: postErr}
	}
	postPathFI, postPathID, postPathErr := fsio.LstatWithIdentity(srcPath)
	if postPathErr != nil {
		return nil, &StorageFailureError{Path: srcPath, Op: "lstat", Cause: postPathErr}
	}
	if !postOpenFI.Mode().IsRegular() ||
		postOpenFI.Size() != preSize ||
		!postOpenFI.ModTime().Equal(preMod) ||
		postPathFI.Mode()&os.ModeSymlink != 0 ||
		!postPathFI.Mode().IsRegular() ||
		!postPathID.SameAs(preID) ||
		postPathFI.Size() != preSize ||
		!postPathFI.ModTime().Equal(preMod) {
		return nil, &StorageFailureError{
			Path:  srcPath,
			Op:    "adopt-revalidate",
			Cause: fmt.Errorf("source file %q changed during read", srcPath),
		}
	}

	resolved := make([]string, 0, len(rawEntries))
	for _, rawEntry := range rawEntries {
		if strings.IndexByte(rawEntry, 0) >= 0 {
			return nil, &CorruptError{
				Path:   srcPath,
				Field:  "alternates",
				Reason: "source objects/info/alternates entry contains NUL byte",
			}
		}
		resolved = append(resolved, resolveAlternatePath(srcObjectsDir, rawEntry))
	}
	return resolved, nil
}

func importAdoptedRegularFile(
	ctx context.Context,
	srcPath, dstPath string,
	adoptOpts AdoptionOptions,
	hooks adoptHooks,
	perm fsio.SharedPerm,
) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	preFI, preID, err := fsio.LstatWithIdentity(srcPath)
	if err != nil {
		return &StorageFailureError{Path: srcPath, Op: "lstat", Cause: err}
	}
	if !preFI.Mode().IsRegular() {
		return &InvalidRepositoryInputError{
			Path:   srcPath,
			Field:  "Adoption.SourceDir",
			Reason: "symbolic link or non-regular entry in source object directory",
		}
	}

	preSize := preFI.Size()
	preModTime := preFI.ModTime()
	prePerm := preFI.Mode().Perm()

	if hooks.afterSourceStat != nil {
		hooks.afterSourceStat(srcPath)
	}

	if err := fsio.EnsureDir(filepath.Dir(dstPath), perm); err != nil {
		return &StorageFailureError{Path: filepath.Dir(dstPath), Op: "mkdir", Cause: err}
	}

	if adoptOpts.HardLinkMode != HardLinkNever {
		var linkErr error
		if hooks.forceHardLinkErr != nil {
			linkErr = hooks.forceHardLinkErr
		} else {
			linkErr = fsio.LinkNoFollow(srcPath, dstPath)
		}
		if linkErr == nil {
			postSrcFI, postSrcID, sErr := fsio.LstatWithIdentity(srcPath)
			if sErr != nil {
				_ = fsio.UnlinkOwnedOpenFile(dstPath, nil, preID)
				return &StorageFailureError{Path: srcPath, Op: "lstat", Cause: sErr}
			}
			dstFI, dstID, dErr := fsio.LstatWithIdentity(dstPath)
			if dErr != nil {
				_ = fsio.UnlinkOwnedOpenFile(dstPath, nil, preID)
				return &StorageFailureError{Path: dstPath, Op: "lstat", Cause: dErr}
			}
			if postSrcFI.Mode()&os.ModeSymlink != 0 ||
				!postSrcFI.Mode().IsRegular() ||
				!postSrcID.SameAs(preID) ||
				postSrcFI.Size() != preSize ||
				!postSrcFI.ModTime().Equal(preModTime) ||
				!dstFI.Mode().IsRegular() ||
				!dstID.SameAs(preID) ||
				dstFI.Size() != preSize {
				_ = fsio.UnlinkOwnedOpenFile(dstPath, nil, dstID)
				return &StorageFailureError{
					Path:  srcPath,
					Op:    "adopt-revalidate",
					Cause: fmt.Errorf("source file %q changed during hard-link adoption", srcPath),
				}
			}
			return nil
		}
		if adoptOpts.HardLinkMode == HardLinkRequire || !fsio.IsHardLinkFallback(linkErr) {
			return &StorageFailureError{Path: srcPath, Op: "link", Cause: linkErr}
		}
	}

	srcFile, oErr := fsio.OpenRegularNoFollow(srcPath)
	if oErr != nil {
		return &StorageFailureError{Path: srcPath, Op: "open", Cause: oErr}
	}
	defer func() { _ = srcFile.Close() }()

	openFI, openID, stErr := fsio.StatFileWithIdentity(srcFile)
	if stErr != nil {
		return &StorageFailureError{Path: srcPath, Op: "stat", Cause: stErr}
	}
	if !openFI.Mode().IsRegular() || !openID.SameAs(preID) || openFI.Size() != preSize || !openFI.ModTime().Equal(preModTime) {
		return &StorageFailureError{
			Path:  srcPath,
			Op:    "adopt-revalidate",
			Cause: fmt.Errorf("source file %q changed before copy", srcPath),
		}
	}

	dstFile, cErr := fsio.OpenExclNoFollow(dstPath, 0o600)
	if cErr != nil {
		return &StorageFailureError{Path: dstPath, Op: "create", Cause: cErr}
	}
	dstID, _, _ := fsio.IdentityAndModeOfFile(dstFile)
	cleanupDst := func() {
		_ = fsio.UnlinkOwnedOpenFile(dstPath, dstFile, dstID)
	}

	var buf [32 * 1024]byte
	var written int64
	limited := io.LimitReader(srcFile, preSize+1)
	for {
		if err := ctx.Err(); err != nil {
			cleanupDst()
			return err
		}
		n, rErr := limited.Read(buf[:])
		if n > 0 {
			nw, wErr := dstFile.Write(buf[:n])
			written += int64(nw)
			if wErr != nil {
				cleanupDst()
				return &StorageFailureError{Path: dstPath, Op: "write", Cause: wErr}
			}
			if nw != n {
				cleanupDst()
				return &StorageFailureError{Path: dstPath, Op: "write", Cause: io.ErrShortWrite}
			}
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			cleanupDst()
			return &StorageFailureError{Path: srcPath, Op: "read", Cause: rErr}
		}
	}

	if written != preSize {
		cleanupDst()
		return &StorageFailureError{
			Path:  srcPath,
			Op:    "adopt-revalidate",
			Cause: fmt.Errorf("source file %q byte count changed during copy (expected %d, got %d)", srcPath, preSize, written),
		}
	}

	postOpenFI, postOpenErr := srcFile.Stat()
	if postOpenErr != nil {
		cleanupDst()
		return &StorageFailureError{Path: srcPath, Op: "stat", Cause: postOpenErr}
	}
	postPathFI, postPathID, postPathErr := fsio.LstatWithIdentity(srcPath)
	if postPathErr != nil {
		cleanupDst()
		return &StorageFailureError{Path: srcPath, Op: "lstat", Cause: postPathErr}
	}
	if !postOpenFI.Mode().IsRegular() ||
		postOpenFI.Size() != preSize ||
		!postOpenFI.ModTime().Equal(preModTime) ||
		postPathFI.Mode()&os.ModeSymlink != 0 ||
		!postPathFI.Mode().IsRegular() ||
		!postPathID.SameAs(preID) ||
		postPathFI.Size() != preSize ||
		!postPathFI.ModTime().Equal(preModTime) {
		cleanupDst()
		return &StorageFailureError{
			Path:  srcPath,
			Op:    "adopt-revalidate",
			Cause: fmt.Errorf("source file %q changed during adoption copy", srcPath),
		}
	}

	if mErr := fsio.SetOpenFileModTime(dstFile, preModTime); mErr != nil {
		cleanupDst()
		return &StorageFailureError{Path: dstPath, Op: "utimes", Cause: mErr}
	}
	targetMode := fsio.CalcSharedPerm(perm, prePerm, false)
	if chErr := dstFile.Chmod(targetMode & 0o777); chErr != nil {
		cleanupDst()
		return &StorageFailureError{Path: dstPath, Op: "chmod", Cause: chErr}
	}
	if sErr := fsio.SyncFile(dstFile); sErr != nil {
		cleanupDst()
		return &StorageFailureError{Path: dstPath, Op: "fsync", Cause: sErr}
	}
	if clErr := dstFile.Close(); clErr != nil {
		_ = fsio.UnlinkOwnedOpenFile(dstPath, nil, dstID)
		return &StorageFailureError{Path: dstPath, Op: "close", Cause: clErr}
	}
	return nil
}

func validateAdoptedObjectMetadata(
	ctx context.Context,
	stagedObjectsDir string,
	targetFormat object.Format,
	objOpts ObjectOptions,
) error {
	packDir := filepath.Join(stagedObjectsDir, "pack")
	packBrick, pErr := objpack.Open(ctx, packDir, targetFormat, objpack.Options{
		RequirePackForIdx: true,
		IgnoreCorruptRev:  false,
		LexicalOrder:      true,
		MinPrefixHexLen:   objOpts.MinPrefixHexLen,
		ReadReverseIndex:  true,
		SharedPerm:        objOpts.SharedPerm,
	})
	if pErr != nil {
		return classifyObjectOpenError(ctx, stagedObjectsDir, targetFormat, objOpts, pErr)
	}
	defer func() { _ = packBrick.Close() }()

	midxBrick, mErr := objmidx.Open(ctx, packDir, targetFormat, packBrick, objmidx.Options{
		SharedPerm:      objOpts.SharedPerm,
		CompanionPID:    objOpts.CompanionPID,
		MinPrefixHexLen: objOpts.MinPrefixHexLen,
	})
	if mErr != nil {
		return classifyObjectOpenError(ctx, stagedObjectsDir, targetFormat, objOpts, mErr)
	}
	defer midxBrick.InvalidateCache()

	midxRep, vErr := midxBrick.VerifyPhysical(ctx)
	if vErr != nil {
		return vErr
	}
	for _, f := range midxRep.Findings {
		if f.Status == object.StatusDamaged {
			detail := f.Observed
			if f.Check != "" {
				detail = f.Check + ": " + detail
			}
			return &object.CorruptError{
				Location: cmp.Or(f.Path, filepath.Join(packDir, "multi-pack-index")),
				Detail:   detail,
			}
		}
	}
	return nil
}

func adoptObjectsIntoStaging(
	ctx context.Context,
	stagedObjectsDir string,
	targetFormat object.Format,
	adoptOpts AdoptionOptions,
	hooks adoptHooks,
	openOpts OpenOptions,
) (inheritedAlternates []string, err error) {
	if adoptOpts.SourceDir == "" {
		return nil, nil
	}
	src, err := admitAdoptionSource(ctx, adoptOpts, targetFormat, openOpts.Trust)
	if err != nil {
		return nil, err
	}

	perm := openOpts.Objects.SharedPerm
	var walkDir func(relSlash string) error
	walkDir = func(relSlash string) error {
		if err := checkContext(ctx); err != nil {
			return err
		}
		curSrc := src.objectsDir
		curDst := stagedObjectsDir
		if relSlash != "" {
			relOS := filepath.FromSlash(relSlash)
			curSrc = filepath.Join(src.objectsDir, relOS)
			curDst = filepath.Join(stagedObjectsDir, relOS)
		}
		if err := fsio.EnsureDir(curDst, perm); err != nil {
			return &StorageFailureError{Path: curDst, Op: "mkdir", Cause: err}
		}

		entries, rErr := os.ReadDir(curSrc)
		if rErr != nil {
			return &StorageFailureError{Path: curSrc, Op: "readdir", Cause: rErr}
		}
		for _, ent := range entries {
			if err := checkContext(ctx); err != nil {
				return err
			}
			name := ent.Name()
			childRelSlash := name
			if relSlash != "" {
				childRelSlash = relSlash + "/" + name
			}
			childSrc := filepath.Join(curSrc, name)

			fi, lErr := os.Lstat(childSrc)
			if lErr != nil {
				if errors.Is(lErr, os.ErrNotExist) {
					return &StorageFailureError{
						Path:  childSrc,
						Op:    "adopt-revalidate",
						Cause: fmt.Errorf("source entry %q disappeared during adoption", childSrc),
					}
				}
				return &StorageFailureError{Path: childSrc, Op: "lstat", Cause: lErr}
			}
			if fi.IsDir() {
				if wErr := walkDir(childRelSlash); wErr != nil {
					return wErr
				}
				continue
			}
			if !fi.Mode().IsRegular() {
				return &InvalidRepositoryInputError{
					Path:   childSrc,
					Field:  "Adoption.SourceDir",
					Value:  childRelSlash,
					Reason: "symbolic link or non-regular entry inside source object directory",
				}
			}

			if childRelSlash == "info/alternates" {
				altEntries, aErr := streamValidatedSourceAlternates(ctx, childSrc, src.objectsDir, hooks.afterSourceStat)
				if aErr != nil {
					return aErr
				}
				inheritedAlternates = append(inheritedAlternates, altEntries...)
				continue
			}

			childDst := filepath.Join(curDst, name)
			if iErr := importAdoptedRegularFile(ctx, childSrc, childDst, adoptOpts, hooks, perm); iErr != nil {
				return iErr
			}
		}
		return nil
	}

	if err := walkDir(""); err != nil {
		return nil, err
	}
	if err := validateAdoptedObjectMetadata(ctx, stagedObjectsDir, targetFormat, openOpts.Objects); err != nil {
		return nil, err
	}
	return inheritedAlternates, nil
}
