package reffiles

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
)

const maxInspectSymlinkHops = 32

type physicalVisitSink struct {
	visit *files.PhysicalVisitor
}

func (p physicalVisitSink) onStart(format object.Format, verifyRefName func(string, bool) bool) {
	if p.visit != nil && p.visit.OnStart != nil {
		p.visit.OnStart(format, verifyRefName)
	}
}

func (p physicalVisitSink) onExamined(relPath string) {
	if p.visit != nil && p.visit.OnExamined != nil {
		p.visit.OnExamined(relPath)
	}
}

func (p physicalVisitSink) onUnexamined(relPath string) {
	if p.visit != nil && p.visit.OnUnexamined != nil {
		p.visit.OnUnexamined(relPath)
	}
}

func (p physicalVisitSink) onRootRegular(relPath string, data []byte) {
	if p.visit != nil && p.visit.OnRootRegular != nil {
		p.visit.OnRootRegular(relPath, data)
	}
}

func (p physicalVisitSink) onLooseEntry(entry files.LoosePhysicalEntry) {
	if p.visit != nil && p.visit.OnLooseEntry != nil {
		p.visit.OnLooseEntry(entry)
	}
}

func (p physicalVisitSink) onPackedRefs(packed files.PackedPhysicalFile) {
	if p.visit != nil && p.visit.OnPackedRefs != nil {
		p.visit.OnPackedRefs(packed)
	}
}

// WalkPhysical streams s's physical root regular files, loose reference subtree
// entries, symlinks, and packed-refs file to visit without modifying repository
// state or acquiring writer locks, implementing [files.PhysicalInspector].
func (s *Store) WalkPhysical(ctx context.Context, visit *files.PhysicalVisitor) error {
	if ctx == nil {
		panic("reffiles: nil context.Context in WalkPhysical is misuse")
	}
	sink := physicalVisitSink{visit: visit}
	sink.onStart(s.shared.format, s.shared.verifyRefName)

	rootDisp := s.errRootPath()
	if err := checkContext(ctx); err != nil {
		sink.onUnexamined(rootDisp)
		return err
	}

	// 1. Admitted root entries whose followed filesystem type is a regular file,
	// plus admitted root subdirectories.
	rootEntries, _, err := s.shared.host.readDir(ctx, "")
	if err != nil {
		sink.onUnexamined(rootDisp)
		return mapTreeErrorToReference(err, rootDisp, "readdir")
	}
	var rootNames []string
	var rootDirs []string
	for _, de := range rootEntries {
		base := de.name
		if base == "" || base == "packed-refs" || base == "packed-refs.new" || base == "logs" || shouldSkipPhysicalEntry(base) {
			continue
		}
		if de.isDir() {
			if base[0] == '.' || (s.shared.ignorePath != nil && s.shared.ignorePath(base, true)) || (s.memberFilter != nil && !s.memberFilter(base, true)) {
				continue
			}
			rootDirs = append(rootDirs, base)
			continue
		}
		if base[0] == '.' || (s.shared.ignorePath != nil && s.shared.ignorePath(base, false)) || (s.memberFilter != nil && !s.memberFilter(base, false)) || s.isExcludedRaw(base) {
			continue
		}
		rootNames = append(rootNames, base)
	}
	slices.Sort(rootNames)
	slices.Sort(rootDirs)
	for i, name := range rootNames {
		if err := checkContext(ctx); err != nil {
			for _, rem := range rootNames[i:] {
				sink.onUnexamined(rem)
			}
			for _, d := range rootDirs {
				sink.onUnexamined(d + "/")
			}
			if !s.shared.disablePackedRefs {
				sink.onUnexamined("packed-refs")
			}
			return err
		}
		data, ok, rErr := s.shared.host.readRootRegularOrFollowedSymlink(ctx, name)
		if rErr != nil {
			sink.onUnexamined(name)
			return rErr
		}
		if !ok {
			continue
		}
		sink.onExamined(name)
		sink.onRootRegular(name, data)
	}

	// 2. Nondirectory entries recursively under admitted root subdirectories,
	// including dot-names and dot-dirs, skipping only basenames ending in ".lock"
	// that do not start with ".".
	for i, d := range rootDirs {
		if err := s.walkRefsSubtree(ctx, d, sink); err != nil {
			for _, remDir := range rootDirs[i+1:] {
				sink.onUnexamined(remDir + "/")
			}
			if !s.shared.disablePackedRefs {
				sink.onUnexamined("packed-refs")
			}
			return err
		}
	}

	// 3. Root's packed-refs once when EnablePackedRefs is true.
	if !s.shared.disablePackedRefs {
		if err := s.walkPackedRefsFile(ctx, sink); err != nil {
			return err
		}
	}

	return nil
}

func shouldSkipPhysicalEntry(base string) bool {
	return strings.HasSuffix(base, ".lock") && !strings.HasPrefix(base, ".")
}

func (s *Store) walkRefsSubtree(
	ctx context.Context,
	relPrefix string,
	sink physicalVisitSink,
) error {
	if err := checkContext(ctx); err != nil {
		sink.onUnexamined(relPrefix)
		return err
	}
	entries, exists, err := s.shared.host.readDir(ctx, relPrefix)
	if err != nil {
		sink.onUnexamined(relPrefix)
		return mapTreeErrorToReference(err, s.displayPath(relPrefix), "readdir")
	}
	if !exists {
		return nil
	}
	slices.SortFunc(entries, func(a, b hostEntry) int {
		return strings.Compare(a.name, b.name)
	})

	for idx, de := range entries {
		base := de.name
		if shouldSkipPhysicalEntry(base) {
			continue
		}
		childRel := relPrefix + "/" + base
		childDisp := s.displayPath(childRel)

		if err := checkContext(ctx); err != nil {
			for _, rem := range entries[idx:] {
				if !shouldSkipPhysicalEntry(rem.name) {
					sink.onUnexamined(relPrefix + "/" + rem.name)
				}
			}
			return err
		}

		lfi, stExists, stErr := s.shared.host.lstat(ctx, childRel)
		if stErr != nil {
			sink.onUnexamined(childRel)
			return mapTreeErrorToReference(stErr, childDisp, "lstat")
		}
		if !stExists {
			continue
		}

		if lfi.isDir() {
			if (s.shared.ignorePath != nil && s.shared.ignorePath(childRel, true)) || (s.memberFilter != nil && !s.memberFilter(childRel, true)) {
				continue
			}
			if err := s.walkRefsSubtree(ctx, childRel, sink); err != nil {
				for _, rem := range entries[idx+1:] {
					if !shouldSkipPhysicalEntry(rem.name) {
						sink.onUnexamined(relPrefix + "/" + rem.name)
					}
				}
				return err
			}
			continue
		}
		if (s.shared.ignorePath != nil && s.shared.ignorePath(childRel, false)) || (s.memberFilter != nil && !s.memberFilter(childRel, false)) || s.isExcludedRaw(childRel) {
			continue
		}

		modeStr := lfi.modeString()
		if !lfi.isRegular() && !lfi.isSymlink() {
			sink.onExamined(childRel)
			sink.onLooseEntry(files.LoosePhysicalEntry{
				RelPath:    childRel,
				Kind:       files.PhysicalEntryOther,
				ModeString: modeStr,
			})
			continue
		}

		if lfi.isRegular() {
			data, rExists, rErr := s.shared.host.readFile(ctx, childRel)
			if rErr != nil {
				sink.onUnexamined(childRel)
				return mapTreeErrorToReference(rErr, childDisp, "read")
			}
			if !rExists {
				continue
			}
			sink.onExamined(childRel)
			sink.onLooseEntry(files.LoosePhysicalEntry{
				RelPath:    childRel,
				Kind:       files.PhysicalEntryRegular,
				ModeString: modeStr,
				Data:       data,
			})
			continue
		}

		// Filesystem symlink below admitted root subdirectories.
		linkText, rlExists, rlErr := s.shared.host.readlink(ctx, childRel)
		if rlErr != nil {
			sink.onUnexamined(childRel)
			return mapTreeErrorToReference(rlErr, childDisp, "readlink")
		}
		if !rlExists {
			continue
		}

		fRes, opErr := s.shared.host.resolveForensicSymlink(ctx, childRel, linkText)
		if opErr != nil {
			if fRes.disappeared {
				continue
			}
			sink.onExamined(childRel)
			sink.onLooseEntry(files.LoosePhysicalEntry{
				RelPath:    childRel,
				Kind:       files.PhysicalEntrySymlink,
				ModeString: modeStr,
				LinkText:   linkText,
			})
			sink.onUnexamined(childRel + ":target")
			return opErr
		}
		if fRes.disappeared {
			continue
		}
		if fRes.failDetail != "" {
			sink.onExamined(childRel)
			sink.onLooseEntry(files.LoosePhysicalEntry{
				RelPath:              childRel,
				Kind:                 files.PhysicalEntrySymlink,
				ModeString:           modeStr,
				LinkText:             linkText,
				UnresolvableDetail:   fRes.failDetail,
				UnresolvableEvidence: fRes.failEvidence,
			})
			sink.onUnexamined(childRel + ":target")
			continue
		}

		symCheckTarget := s.shared.host.formatSymlinkVerifyTarget(fRes.resolvedTarget)
		sink.onExamined(childRel)
		sink.onLooseEntry(files.LoosePhysicalEntry{
			RelPath:       childRel,
			Kind:          files.PhysicalEntrySymlink,
			ModeString:    modeStr,
			LinkText:      linkText,
			SymlinkTarget: symCheckTarget,
		})
	}
	return nil
}

// resolveSymlinkPathForensic resolves symlinkPath (whose readlink text is linkText)
// component by component on the host OS, distinguishing missing components,
// non-directory components, and symlink loops from operational I/O errors.
func resolveSymlinkPathForensic(symlinkPath, linkText string) (resolved string, failDetail string, evidence []byte, opErr error) {
	if linkText == "" {
		ev := fmt.Sprintf("link=%q reason=empty symlink target", linkText)
		return "", "empty symlink target", []byte(ev), nil
	}

	baseDir := filepath.Dir(symlinkPath)
	realBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) || fsio.IsSymlinkLoop(err) {
			ev := fmt.Sprintf("link=%q component=%q: %v", linkText, baseDir, err)
			return "", fmt.Sprintf("unresolvable symlink parent %q: %v", baseDir, err), []byte(ev), nil
		}
		return "", "", nil, &reference.StorageFailureError{Path: symlinkPath, Op: "eval-parent", Err: err}
	}

	cur := realBase
	remaining := linkText
	if absRoot, absRem, isAbs := splitForensicAbsRoot(linkText, cur); isAbs {
		cur = absRoot
		remaining = absRem
	}

	hops := 0
	for remaining != "" {
		var comp, rest string
		if sep := indexForensicSep(remaining); sep >= 0 {
			comp = remaining[:sep]
			rest = trimLeadingForensicSeps(remaining[sep+1:])
		} else {
			comp = remaining
			rest = ""
		}

		if comp == "" || comp == "." {
			remaining = rest
			continue
		}
		if comp == ".." {
			fi, stErr := os.Lstat(cur)
			if stErr != nil {
				if fsio.IsMissingOrNotDir(stErr) {
					ev := fmt.Sprintf("link=%q component=%q: %v", linkText, cur, stErr)
					return "", fmt.Sprintf("symlink path component %q cannot be traversed: %v", cur, stErr), []byte(ev), nil
				}
				return "", "", nil, &reference.StorageFailureError{Path: cur, Op: "lstat-symlink-step", Err: stErr}
			}
			if !fi.IsDir() {
				ev := fmt.Sprintf("link=%q component=%q: not a directory", linkText, cur)
				return "", fmt.Sprintf("symlink path component %q is not a directory", cur), []byte(ev), nil
			}
			cur = filepath.Dir(cur)
			remaining = rest
			continue
		}

		nextPath := filepath.Join(cur, comp)
		fi, stErr := os.Lstat(nextPath)
		if stErr != nil {
			if errors.Is(stErr, os.ErrNotExist) {
				ev := fmt.Sprintf("link=%q missing=%q", linkText, nextPath)
				return "", fmt.Sprintf("symlink target component %q does not exist", nextPath), []byte(ev), nil
			}
			if fsio.IsNotDir(stErr) {
				ev := fmt.Sprintf("link=%q notdir=%q", linkText, cur)
				return "", fmt.Sprintf("symlink path component %q is not a directory", cur), []byte(ev), nil
			}
			return "", "", nil, &reference.StorageFailureError{Path: nextPath, Op: "lstat-symlink-step", Err: stErr}
		}

		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxInspectSymlinkHops {
				ev := fmt.Sprintf("link=%q loop=%q hops=%d", linkText, nextPath, hops)
				return "", fmt.Sprintf("symlink loop exceeding %d hops at %q", maxInspectSymlinkHops, nextPath), []byte(ev), nil
			}
			hopText, rlErr := os.Readlink(nextPath)
			if rlErr != nil {
				if errors.Is(rlErr, os.ErrNotExist) {
					ev := fmt.Sprintf("link=%q missing=%q", linkText, nextPath)
					return "", fmt.Sprintf("symlink target component %q disappeared", nextPath), []byte(ev), nil
				}
				return "", "", nil, &reference.StorageFailureError{Path: nextPath, Op: "readlink-hop", Err: rlErr}
			}
			if hopText == "" {
				ev := fmt.Sprintf("link=%q empty_hop=%q", linkText, nextPath)
				return "", fmt.Sprintf("empty symlink target at %q", nextPath), []byte(ev), nil
			}
			if absRoot, absRem, isAbs := splitForensicAbsRoot(hopText, cur); isAbs {
				cur = absRoot
				if rest != "" {
					if absRem != "" {
						remaining = absRem + string(filepath.Separator) + rest
					} else {
						remaining = rest
					}
				} else {
					remaining = absRem
				}
			} else {
				if rest != "" {
					remaining = hopText + string(filepath.Separator) + rest
				} else {
					remaining = hopText
				}
			}
			continue
		}

		if rest != "" && !fi.IsDir() {
			ev := fmt.Sprintf("link=%q notdir=%q", linkText, nextPath)
			return "", fmt.Sprintf("symlink path component %q is not a directory", nextPath), []byte(ev), nil
		}
		cur = nextPath
		remaining = rest
	}
	return fsio.ExpandShortPath(cur), "", nil, nil
}

func splitForensicAbsRoot(p, curBase string) (root, rem string, isAbs bool) {
	sep := string(filepath.Separator)
	if !filepath.IsAbs(p) {
		if runtime.GOOS == "windows" && (strings.HasPrefix(p, `\`) || strings.HasPrefix(p, "/")) {
			if vol := filepath.VolumeName(curBase); vol != "" {
				return vol + sep, trimLeadingForensicSeps(p), true
			}
		}
		return "", p, false
	}
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	if vol != "" {
		return vol + sep, trimLeadingForensicSeps(rest), true
	}
	return sep, trimLeadingForensicSeps(rest), true
}

func indexForensicSep(s string) int {
	if runtime.GOOS == "windows" {
		return strings.IndexAny(s, `/\`)
	}
	return strings.IndexByte(s, filepath.Separator)
}

func trimLeadingForensicSeps(s string) string {
	if runtime.GOOS == "windows" {
		return strings.TrimLeft(s, `/\`)
	}
	return strings.TrimLeft(s, string(filepath.Separator))
}

func (s *Store) walkPackedRefsFile(ctx context.Context, sink physicalVisitSink) error {
	if err := checkContext(ctx); err != nil {
		sink.onUnexamined("packed-refs")
		return err
	}
	packedDisp := s.displayPath("packed-refs")
	lfi, exists, err := s.shared.host.lstat(ctx, "packed-refs")
	if err != nil {
		sink.onUnexamined("packed-refs")
		return mapTreeErrorToReference(err, packedDisp, "lstat")
	}
	if !exists {
		return nil
	}
	if !lfi.isRegular() {
		sink.onExamined("packed-refs")
		sink.onPackedRefs(files.PackedPhysicalFile{
			Regular:    false,
			ModeString: lfi.modeString(),
		})
		return nil
	}
	data, rExists, rErr := s.shared.host.readFile(ctx, "packed-refs")
	if rErr != nil {
		sink.onUnexamined("packed-refs")
		return mapTreeErrorToReference(rErr, packedDisp, "read")
	}
	if !rExists {
		return nil
	}
	sink.onExamined("packed-refs")
	sink.onPackedRefs(files.PackedPhysicalFile{
		Regular:    true,
		ModeString: lfi.modeString(),
		Data:       data,
	})
	return nil
}
