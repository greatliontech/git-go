package fsio

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// MaxSymlinkHops bounds iterative symbolic-link expansion in [ResolveAncestorSymlinks]
// and [ResolveWithinRoots] to match POSIX SYMLOOP_MAX / confined-tree bounds.
const MaxSymlinkHops = 40

// MissingPathPolicy controls how [ResolveAncestorSymlinks] handles non-existent
// trailing path components after resolving existing ancestor symlinks.
type MissingPathPolicy uint8

const (
	// MissingDisallowed requires every path component, including the leaf, to exist.
	MissingDisallowed MissingPathPolicy = iota
	// MissingLeafAllowed allows the final path component to be absent while
	// requiring all ancestor directories to exist.
	MissingLeafAllowed
	// MissingAnySuffix preserves any non-existent trailing path suffix beneath
	// the deepest resolvable ancestor.
	MissingAnySuffix
)

// SymlinkResolver supplies filesystem callbacks for [ResolveAncestorSymlinks].
type SymlinkResolver struct {
	EvalSymlinks func(ctx context.Context, path string) (string, error)
	Lstat        func(ctx context.Context, path string) (fs.FileInfo, error)
	Readlink     func(ctx context.Context, path string) (string, error)
}

// OSSymlinkResolver returns a [SymlinkResolver] backed by [os.Lstat] and
// [os.Readlink] (plus [filepath.EvalSymlinks] on Windows for DOS 8.3 short-name
// and junction normalization) so [ResolveAncestorSymlinks] and
// [CanonicalizeBestEffort] enforce [MaxSymlinkHops] deterministically across
// platforms.
func OSSymlinkResolver() SymlinkResolver {
	r := SymlinkResolver{
		Lstat: func(_ context.Context, p string) (fs.FileInfo, error) {
			return os.Lstat(p)
		},
		Readlink: func(_ context.Context, p string) (string, error) {
			return os.Readlink(p)
		},
	}
	if runtime.GOOS == "windows" {
		r.EvalSymlinks = func(_ context.Context, p string) (string, error) {
			return filepath.EvalSymlinks(p)
		}
	}
	return r
}

// IsStrictDescendant reports whether cleaned candidate lies strictly beneath
// cleaned root on the same volume, handling filesystem roots ("/" on Unix and
// volume/UNC roots ending in [filepath.Separator] on Windows) and relative "."
// without producing double separators or admitting mismatched UNC/volume roots.
func IsStrictDescendant(candidate, root string) bool {
	if candidate == "" || root == "" {
		return false
	}
	candClean := filepath.Clean(candidate)
	rootClean := filepath.Clean(root)
	if candClean == rootClean || filepath.VolumeName(candClean) != filepath.VolumeName(rootClean) {
		return false
	}
	if rootClean == "." {
		return !isAbsOrSlashRooted(candClean) &&
			candClean != ".." &&
			!strings.HasPrefix(candClean, ".."+string(filepath.Separator))
	}
	if strings.HasSuffix(rootClean, string(filepath.Separator)) {
		return strings.HasPrefix(candClean, rootClean)
	}
	return strings.HasPrefix(candClean, rootClean+string(filepath.Separator))
}

// IsPathWithinRoot reports whether cleaned candidate equals cleaned root or is
// a strict descendant of cleaned root under [IsStrictDescendant].
func IsPathWithinRoot(candidate, root string) bool {
	if candidate == "" || root == "" {
		return false
	}
	candClean := filepath.Clean(candidate)
	rootClean := filepath.Clean(root)
	if filepath.VolumeName(candClean) != filepath.VolumeName(rootClean) {
		return false
	}
	if rootClean == "." && isAbsOrSlashRooted(candClean) {
		return false
	}
	return candClean == rootClean || IsStrictDescendant(candClean, rootClean)
}

// IsStrictSlashDescendant reports whether slash-normalized candidateSlash lies
// strictly beneath slash-normalized rootSlash, handling "/", Windows drive
// roots ("C:/"), UNC share roots ("//server/share"), and "." without
// double-slash or cross-volume false positives.
func IsStrictSlashDescendant(candidateSlash, rootSlash string) bool {
	if candidateSlash == "" || rootSlash == "" {
		return false
	}
	candClean, candVol, ok := cleanSlashWithVolume(candidateSlash)
	if !ok {
		return false
	}
	rootClean, rootVol, ok := cleanSlashWithVolume(rootSlash)
	if !ok || candVol != rootVol || candClean == rootClean {
		return false
	}
	if rootClean == "." {
		return !strings.HasPrefix(candClean, "/") &&
			candClean != ".." &&
			!strings.HasPrefix(candClean, "../")
	}
	if strings.HasSuffix(rootClean, "/") {
		return strings.HasPrefix(candClean, rootClean)
	}
	return strings.HasPrefix(candClean, rootClean+"/")
}

func cleanSlashWithVolume(s string) (cleaned, vol string, ok bool) {
	if strings.HasPrefix(s, "//") && !strings.HasPrefix(s, "///") {
		trimmed := s[2:]
		server, rest, hasSep := strings.Cut(trimmed, "/")
		if !hasSep || server == "" {
			return "", "", false
		}
		share, _, _ := strings.Cut(rest, "/")
		if share == "" || server == "." || server == ".." || share == "." || share == ".." {
			return "", "", false
		}
		vol = "//" + server + "/" + share
		cleaned = "//" + strings.TrimPrefix(path.Clean(s), "/")
		if cleaned != vol && !strings.HasPrefix(cleaned, vol+"/") {
			return "", "", false
		}
		return cleaned, vol, true
	}
	if len(s) >= 2 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) && s[1] == ':' {
		if len(s) >= 3 && s[2] == '/' {
			vol = s[:3]
			rel := path.Clean(s[2:])
			if rel == "/" {
				return vol, vol, true
			}
			return s[:2] + rel, vol, true
		}
		vol = s[:2]
		return path.Clean(s), vol, true
	}
	return path.Clean(s), "", true
}

func isContextTermination(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func isAbsOrSlashRooted(p string) bool {
	return filepath.IsAbs(p) || strings.HasPrefix(filepath.ToSlash(p), "/")
}

// ResolveAncestorSymlinks resolves symbolic links along p up to [MaxSymlinkHops]
// hops using resolver and missingPolicy without collapsing ".." across
// unexpanded symbolic links. Context cancellation errors returned by resolver
// callbacks are propagated immediately.
func ResolveAncestorSymlinks(
	ctx context.Context,
	p string,
	missingPolicy MissingPathPolicy,
	resolver SymlinkResolver,
) (string, bool, error) {
	if p == "" {
		return "", false, nil
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	anchor, segs := splitAnchorAndRawSegments(p)
	if resolver.Lstat == nil || resolver.Readlink == nil {
		if resolver.EvalSymlinks == nil {
			if missingPolicy == MissingAnySuffix {
				return filepath.Clean(p), true, nil
			}
			return "", false, nil
		}
		return resolveWithEvalSymlinksOnly(ctx, anchor, segs, missingPolicy, resolver.EvalSymlinks)
	}

	sep := string(filepath.Separator)
	cur := anchor
	if len(segs) == 0 {
		if _, lerr := resolver.Lstat(ctx, cur); lerr != nil {
			if isContextTermination(lerr) {
				return "", false, lerr
			}
			if missingPolicy == MissingDisallowed || (!errors.Is(lerr, fs.ErrNotExist) && missingPolicy != MissingAnySuffix) {
				return "", false, nil
			}
		}
		return filepath.Clean(cur), true, nil
	}

	hops := 0
	for len(segs) > 0 {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		comp := segs[0]
		segs = segs[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if !filepath.IsAbs(cur) && (cur == "." || cur == ".." || strings.HasPrefix(cur, ".."+sep)) {
				if cur == "." {
					cur = ".."
				} else {
					cur = cur + sep + ".."
				}
				continue
			}
			fi, lerr := resolver.Lstat(ctx, cur)
			if lerr != nil {
				if isContextTermination(lerr) {
					return "", false, lerr
				}
				if missingPolicy == MissingAnySuffix {
					return joinRawSegments(cur, append([]string{".."}, segs...)), true, nil
				}
				return "", false, nil
			}
			if fi != nil && !fi.IsDir() {
				if missingPolicy == MissingAnySuffix {
					return joinRawSegments(cur, append([]string{".."}, segs...)), true, nil
				}
				return "", false, nil
			}
			cur = filepath.Dir(cur)
			if resolver.EvalSymlinks != nil && cur != "." {
				if ep, err := resolver.EvalSymlinks(ctx, cur); err != nil {
					if isContextTermination(err) {
						return "", false, err
					}
				} else if ep != "" {
					cur = filepath.Clean(ep)
				}
			}
			continue
		}

		next := joinSingleSegment(cur, comp)
		fi, lerr := resolver.Lstat(ctx, next)
		if lerr != nil {
			if isContextTermination(lerr) {
				return "", false, lerr
			}
			switch missingPolicy {
			case MissingDisallowed:
				return "", false, nil
			case MissingLeafAllowed:
				if !errors.Is(lerr, fs.ErrNotExist) || len(segs) > 0 {
					return "", false, nil
				}
				return filepath.Clean(next), true, nil
			case MissingAnySuffix:
				return joinRawSegments(next, segs), true, nil
			}
		}
		if fi != nil && fi.Mode()&fs.ModeSymlink != 0 {
			hops++
			if hops > MaxSymlinkHops {
				return next, false, nil
			}
			linkTarget, rerr := resolver.Readlink(ctx, next)
			if rerr != nil {
				if isContextTermination(rerr) {
					return "", false, rerr
				}
				if missingPolicy == MissingAnySuffix {
					return joinRawSegments(next, segs), true, nil
				}
				return "", false, nil
			}
			if linkTarget == "" {
				if missingPolicy == MissingAnySuffix {
					return joinRawSegments(next, segs), true, nil
				}
				return "", false, nil
			}
			if filepath.IsAbs(linkTarget) {
				var linkSegs []string
				cur, linkSegs = splitAnchorAndRawSegments(linkTarget)
				segs = append(linkSegs, segs...)
				continue
			}
			if strings.HasPrefix(filepath.ToSlash(linkTarget), "/") {
				anchored := filepath.VolumeName(cur) + filepath.FromSlash(linkTarget)
				var linkSegs []string
				cur, linkSegs = splitAnchorAndRawSegments(anchored)
				segs = append(linkSegs, segs...)
				continue
			}
			segs = append(splitRawSegments(linkTarget), segs...)
			continue
		}
		if fi != nil && !fi.IsDir() && len(segs) > 0 {
			if missingPolicy == MissingAnySuffix {
				return joinRawSegments(next, segs), true, nil
			}
			return "", false, nil
		}
		cur = next
		if resolver.EvalSymlinks != nil && fi != nil && fi.IsDir() {
			if ep, err := resolver.EvalSymlinks(ctx, cur); err != nil {
				if isContextTermination(err) {
					return "", false, err
				}
				if fi.Mode()&fs.ModeIrregular != 0 {
					switch missingPolicy {
					case MissingDisallowed:
						return "", false, nil
					case MissingLeafAllowed:
						if !errors.Is(err, fs.ErrNotExist) || len(segs) > 0 {
							return "", false, nil
						}
						return filepath.Clean(cur), true, nil
					case MissingAnySuffix:
						return joinRawSegments(cur, segs), true, nil
					}
				}
			} else if ep != "" {
				cur = filepath.Clean(ep)
			}
		}
	}
	return filepath.Clean(cur), true, nil
}

func verifyEvalDir(
	ctx context.Context,
	cur string,
	evalFn func(context.Context, string) (string, error),
) (string, bool, error) {
	ep, err := evalFn(ctx, cur)
	if err != nil {
		if isContextTermination(err) {
			return "", false, err
		}
		return "", false, nil
	}
	resolved := cur
	if ep != "" {
		resolved = filepath.Clean(ep)
	}
	if _, dErr := evalFn(ctx, resolved+string(filepath.Separator)+"."); dErr != nil {
		if isContextTermination(dErr) {
			return "", false, dErr
		}
		return "", false, nil
	}
	return resolved, true, nil
}

func resolveWithEvalSymlinksOnly(
	ctx context.Context,
	anchor string,
	segs []string,
	missingPolicy MissingPathPolicy,
	evalFn func(context.Context, string) (string, error),
) (string, bool, error) {
	sep := string(filepath.Separator)
	cur := anchor
	if len(segs) == 0 {
		ep, err := evalFn(ctx, cur)
		if err != nil {
			if isContextTermination(err) {
				return "", false, err
			}
			if missingPolicy == MissingDisallowed || (!errors.Is(err, fs.ErrNotExist) && missingPolicy != MissingAnySuffix) {
				return "", false, nil
			}
			return filepath.Clean(cur), true, nil
		}
		if ep != "" {
			return filepath.Clean(ep), true, nil
		}
		return filepath.Clean(cur), true, nil
	}

	for len(segs) > 0 {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		comp := segs[0]
		segs = segs[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if !filepath.IsAbs(cur) && (cur == "." || cur == ".." || strings.HasPrefix(cur, ".."+sep)) {
				if cur == "." {
					cur = ".."
				} else {
					cur = cur + sep + ".."
				}
				continue
			}
			cur = filepath.Dir(cur)
			continue
		}

		next := joinSingleSegment(cur, comp)
		ep, err := evalFn(ctx, next)
		if err != nil {
			if isContextTermination(err) {
				return "", false, err
			}
			switch missingPolicy {
			case MissingDisallowed:
				return "", false, nil
			case MissingLeafAllowed:
				if !errors.Is(err, fs.ErrNotExist) || len(segs) > 0 {
					return "", false, nil
				}
				return filepath.Clean(next), true, nil
			case MissingAnySuffix:
				return joinRawSegments(next, segs), true, nil
			}
		}
		if len(segs) > 0 {
			dirNext, isDir, dErr := verifyEvalDir(ctx, next, evalFn)
			if dErr != nil {
				return "", false, dErr
			}
			if !isDir {
				if missingPolicy == MissingAnySuffix {
					return joinRawSegments(next, segs), true, nil
				}
				return "", false, nil
			}
			cur = dirNext
			continue
		}
		if ep != "" {
			cur = filepath.Clean(ep)
		} else {
			cur = next
		}
	}
	return filepath.Clean(cur), true, nil
}

func splitAnchorAndRawSegments(p string) (string, []string) {
	norm := filepath.FromSlash(p)
	vol := filepath.VolumeName(norm)
	rest := norm[len(vol):]
	if len(rest) > 0 && rest[0] == filepath.Separator {
		return vol + string(filepath.Separator), splitRawSegments(rest[1:])
	}
	if vol != "" {
		return vol, splitRawSegments(rest)
	}
	return ".", splitRawSegments(rest)
}

func joinSingleSegment(cur, comp string) string {
	if cur == "." {
		return comp
	}
	return filepath.Join(cur, comp)
}

// CanonicalizeBestEffort resolves existing symlinks along p up to [MaxSymlinkHops]
// hops and expands platform short-name aliases on existing components, preserving
// any non-existent trailing path components when p itself does not yet exist.
func CanonicalizeBestEffort(p string) string {
	resolved, ok, _ := ResolveAncestorSymlinks(context.Background(), p, MissingAnySuffix, OSSymlinkResolver())
	if ok && resolved != "" {
		return ExpandShortPath(resolved)
	}
	if p == "" {
		return filepath.Clean(p)
	}
	return ExpandShortPath(p)
}

// ResolveWithinRoots resolves targetPath step-by-step within the paired
// rawRoots and canonRoots boundary sets without pre-collapsing ".." across
// unexpanded symbolic links, enforcing at every hop that the intermediate path
// remains within canonRoots (or rawRoots -> canonRoots) and bounding
// symbolic-link expansions to [MaxSymlinkHops] (failing with [SymlinkLoopError]
// when exceeded).
func ResolveWithinRoots(targetPath string, rawRoots, canonRoots []string) (resolved string, within bool, err error) {
	if targetPath == "" || len(rawRoots) != len(canonRoots) || len(canonRoots) == 0 {
		return targetPath, false, nil
	}
	cur, parts, ok := matchAllowedRootSegments(targetPath, rawRoots, canonRoots)
	if !ok {
		return filepath.Clean(targetPath), false, nil
	}
	hops := 0
	for len(parts) > 0 {
		comp := parts[0]
		parts = parts[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			fi, lerr := os.Lstat(cur)
			if lerr != nil {
				if IsMissingOrNotDir(lerr) {
					return resolveVirtualTail(cur, append([]string{".."}, parts...), canonRoots)
				}
				return "", false, lerr
			}
			if !fi.IsDir() {
				return resolveVirtualTail(cur, append([]string{".."}, parts...), canonRoots)
			}
			if cur == "." {
				return joinRawSegments("..", parts), false, nil
			}
			parent := filepath.Dir(cur)
			if parent == cur || !isWithinAnyRoot(parent, canonRoots) {
				return joinRawSegments(parent, parts), false, nil
			}
			cur = parent
			continue
		}

		next := filepath.Join(cur, comp)
		if !isWithinAnyRoot(next, canonRoots) {
			return joinRawSegments(next, parts), false, nil
		}
		fi, lerr := os.Lstat(next)
		if lerr != nil {
			if IsMissingOrNotDir(lerr) {
				return resolveVirtualTail(next, parts, canonRoots)
			}
			return "", false, lerr
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			if !fi.IsDir() && len(parts) > 0 {
				return resolveVirtualTail(next, parts, canonRoots)
			}
			cur = next
			continue
		}

		hops++
		if hops > MaxSymlinkHops {
			return "", false, SymlinkLoopError("readlink", next)
		}
		linkTarget, rerr := os.Readlink(next)
		if rerr != nil {
			return "", false, rerr
		}
		if linkTarget == "" {
			return "", false, &os.PathError{Op: "readlink", Path: next, Err: fs.ErrInvalid}
		}
		if filepath.IsAbs(linkTarget) {
			newRoot, newRel, ok := matchAllowedRootSegments(linkTarget, rawRoots, canonRoots)
			if !ok {
				return joinRawSegments(filepath.Clean(linkTarget), parts), false, nil
			}
			cur = newRoot
			parts = append(newRel, parts...)
			continue
		}
		if strings.HasPrefix(filepath.ToSlash(linkTarget), "/") {
			anchored := filepath.VolumeName(cur) + filepath.FromSlash(linkTarget)
			newRoot, newRel, ok := matchAllowedRootSegments(anchored, rawRoots, canonRoots)
			if !ok {
				return joinRawSegments(filepath.Clean(anchored), parts), false, nil
			}
			cur = newRoot
			parts = append(newRel, parts...)
			continue
		}
		parts = append(splitRawSegments(linkTarget), parts...)
	}
	return cur, true, nil
}

func matchAllowedRootSegments(targetPath string, rawRoots, canonRoots []string) (canonRoot string, rem []string, ok bool) {
	tAnchor, tSegs := splitAnchorAndRawSegments(targetPath)
	bestDepth := -1
	for i := range canonRoots {
		if rSegs, depth, matched := trimRootPrefixSegments(tAnchor, tSegs, canonRoots[i]); matched && depth > bestDepth {
			bestDepth = depth
			canonRoot = filepath.Clean(canonRoots[i])
			rem = rSegs
			ok = true
		}
		if rSegs, depth, matched := trimRootPrefixSegments(tAnchor, tSegs, rawRoots[i]); matched && depth > bestDepth {
			bestDepth = depth
			canonRoot = filepath.Clean(canonRoots[i])
			rem = rSegs
			ok = true
		}
	}
	return canonRoot, rem, ok
}

func trimRootPrefixSegments(tAnchor string, tSegs []string, root string) (rem []string, depth int, ok bool) {
	if root == "" {
		return nil, 0, false
	}
	rAnchor, rSegs := splitAnchorAndRawSegments(filepath.Clean(root))
	if tAnchor != rAnchor || len(tSegs) < len(rSegs) {
		return nil, 0, false
	}
	if !slices.Equal(tSegs[:len(rSegs)], rSegs) {
		return nil, 0, false
	}
	return slices.Clone(tSegs[len(rSegs):]), len(rSegs), true
}

func splitRawSegments(rel string) []string {
	if rel == "" || rel == "." {
		return nil
	}
	raw := strings.Split(filepath.ToSlash(rel), "/")
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if s == "" || s == "." {
			continue
		}
		out = append(out, s)
	}
	return out
}

func resolveVirtualTail(missingOrFileBase string, parts []string, canonRoots []string) (string, bool, error) {
	vcur := missingOrFileBase
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			parent := filepath.Dir(vcur)
			if parent == vcur || !isWithinAnyRoot(parent, canonRoots) {
				return joinRawSegments(missingOrFileBase, parts), false, nil
			}
			vcur = parent
			continue
		}
		vcur = filepath.Join(vcur, p)
		if !isWithinAnyRoot(vcur, canonRoots) {
			return joinRawSegments(missingOrFileBase, parts), false, nil
		}
	}
	return joinRawSegments(missingOrFileBase, parts), true, nil
}

func joinRawSegments(base string, parts []string) string {
	sep := string(filepath.Separator)
	var b strings.Builder
	b.WriteString(base)
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if !strings.HasSuffix(b.String(), sep) {
			b.WriteString(sep)
		}
		b.WriteString(p)
	}
	return b.String()
}

func isWithinAnyRoot(candidate string, roots []string) bool {
	for _, root := range roots {
		if IsPathWithinRoot(candidate, root) {
			return true
		}
	}
	return false
}
