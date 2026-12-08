package submodule

import (
	"fmt"
	"net"
	"strings"

	"github.com/greatliontech/git-go/worktree"
)

// IsRelativeURL reports whether rawURL starts with "./" or "../".
func IsRelativeURL(rawURL string) bool {
	return strings.HasPrefix(rawURL, "./") || strings.HasPrefix(rawURL, "../")
}

// ResolveRelativeURL resolves relURL against baseURL using POSIX '/'
// separators, prepending upPath when baseURL is itself a relative local path
// and upPath is non-empty.
//
// Non-local URLs (containing a ':' before any '/') and absolute '/' paths are
// returned unchanged. Excess "../" segments that traverse above the root of
// baseURL return [*LifecycleRefusedError].
func ResolveRelativeURL(baseURL, relURL, upPath string) (string, error) {
	if hasColonBeforeSlash(relURL) || strings.HasPrefix(relURL, "/") {
		return relURL, nil
	}
	if baseURL == "" {
		return "", &LifecycleRefusedError{
			Check:  "relative-url",
			Value:  relURL,
			Detail: "empty base URL",
		}
	}

	up, tail := peelRelativePrefix(relURL)
	if tail != "" {
		tail = strings.TrimSuffix(tail, "/")
	}
	trimmedBase := strings.TrimSuffix(baseURL, "/")

	// 1. Windows absolute drive path (e.g. C:/repo, C:\Users\name\repo) must be
	// handled before SCP host:path matching so the drive letter is not treated
	// as an SSH host.
	if isWindowsDriveAbsPath(baseURL) {
		return resolveAgainstWindowsDrivePath(baseURL, relURL, up, tail)
	}

	// 2. Scheme URL (e.g. https://host/a/b, file:///tmp/repo, helper:://host/repo).
	if hasColonBeforeSlash(baseURL) {
		if schemeEnd, ok := schemeSeparatorEnd(trimmedBase); ok {
			return resolveAgainstSchemeURL(trimmedBase, baseURL, relURL, schemeEnd, up, tail)
		}
		return resolveAgainstSCPURL(baseURL, relURL, up, tail)
	}

	// 3. Absolute local path (e.g. /, /srv/git/repo, //host/repo).
	if strings.HasPrefix(baseURL, "/") {
		return resolveAgainstAbsPath(trimmedBase, baseURL, relURL, up, tail)
	}

	// 4. Relative local path (e.g. foo, ./foo/bar, ../foo/bar).
	return resolveAgainstRelPath(trimmedBase, baseURL, relURL, upPath, up, tail)
}

func isWindowsDriveAbsPath(s string) bool {
	if len(s) < 3 {
		return false
	}
	c := s[0]
	isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	return isLetter && s[1] == ':' && (s[2] == '/' || s[2] == '\\')
}

func resolveAgainstWindowsDrivePath(origBase, origRel string, up int, tail string) (string, error) {
	norm := strings.TrimRight(strings.ReplaceAll(origBase, `\`, "/"), "/")
	drive := norm[:2]
	rest := strings.TrimLeft(norm[2:], "/")
	var segs []string
	if rest != "" {
		segs = strings.Split(rest, "/")
	}
	if up > len(segs) {
		return "", &LifecycleRefusedError{
			Check:  "relative-url",
			Value:  origRel,
			Detail: fmt.Sprintf("relative URL traverses above root of %q", origBase),
		}
	}
	segs = segs[:len(segs)-up]
	if len(segs) == 0 {
		if tail == "" {
			return drive + "/", nil
		}
		return drive + "/" + tail, nil
	}
	if tail == "" {
		return drive + "/" + strings.Join(segs, "/"), nil
	}
	return drive + "/" + strings.Join(segs, "/") + "/" + tail, nil
}

func resolveAgainstSchemeURL(trimmedBase, origBase, origRel string, schemeEnd, up int, tail string) (string, error) {
	afterScheme := trimmedBase[schemeEnd:]
	firstSlash := strings.IndexByte(afterScheme, '/')

	var authority string
	var segs []string
	if firstSlash < 0 {
		authority = trimmedBase
	} else {
		authority = trimmedBase[:schemeEnd+firstSlash]
		if pathRest := afterScheme[firstSlash+1:]; pathRest != "" {
			segs = strings.Split(pathRest, "/")
		}
	}

	if up > len(segs) {
		return "", &LifecycleRefusedError{
			Check:  "relative-url",
			Value:  origRel,
			Detail: fmt.Sprintf("relative URL traverses above root of %q", origBase),
		}
	}
	segs = segs[:len(segs)-up]
	if len(segs) == 0 {
		return authority + "/" + tail, nil
	}
	return authority + "/" + strings.Join(segs, "/") + "/" + tail, nil
}

func resolveAgainstSCPURL(origBase, origRel string, up int, tail string) (string, error) {
	host, hostPath, _ := strings.Cut(origBase, ":")
	var segs []string
	if hostPath == "/" {
		// Preserve root-anchored remote path ("user@host:/") as a single
		// leading-slash segment so "./sub" -> "user@host:/sub" and
		// "../sub" -> "user@host:sub".
		segs = []string{""}
	} else {
		hostPath = strings.TrimSuffix(hostPath, "/")
		if hostPath != "" {
			segs = strings.Split(hostPath, "/")
		}
	}
	if up > len(segs) {
		return "", &LifecycleRefusedError{
			Check:  "relative-url",
			Value:  origRel,
			Detail: fmt.Sprintf("relative URL traverses above root of %q", origBase),
		}
	}
	segs = segs[:len(segs)-up]
	if len(segs) == 0 {
		return host + ":" + tail, nil
	}
	return host + ":" + strings.Join(segs, "/") + "/" + tail, nil
}

func resolveAgainstAbsPath(trimmedBase, origBase, origRel string, up int, tail string) (string, error) {
	segs := strings.Split(trimmedBase, "/")
	if up > len(segs) {
		return "", &LifecycleRefusedError{
			Check:  "relative-url",
			Value:  origRel,
			Detail: fmt.Sprintf("relative URL traverses above root of %q", origBase),
		}
	}
	segs = segs[:len(segs)-up]
	if len(segs) == 0 {
		return tail, nil
	}
	return strings.Join(segs, "/") + "/" + tail, nil
}

func resolveAgainstRelPath(trimmedBase, origBase, origRel, upPath string, up int, tail string) (string, error) {
	normBase := trimmedBase
	if normBase != "." && normBase != ".." &&
		!strings.HasPrefix(normBase, "./") && !strings.HasPrefix(normBase, "../") {
		normBase = "./" + normBase
	}
	segs := strings.Split(normBase, "/")
	// Keep the anchor segment ("." or "..") intact; traversing past it escapes root.
	if up >= len(segs) {
		return "", &LifecycleRefusedError{
			Check:  "relative-url",
			Value:  origRel,
			Detail: fmt.Sprintf("relative URL traverses above root of %q", origBase),
		}
	}
	segs = segs[:len(segs)-up]
	out := strings.TrimPrefix(strings.Join(segs, "/")+"/"+tail, "./")
	if upPath == "" {
		return out, nil
	}
	return upPath + out, nil
}

// UpPath computes the "../" traversal prefix from a confined worktree-relative
// submodule path back to the parent worktree root.
func UpPath(subPath string) (string, error) {
	if err := worktree.ValidatePath(subPath, false); err != nil {
		return "", &LifecycleRefusedError{
			Check:  "submodule-path",
			Path:   subPath,
			Detail: "invalid submodule path",
			Err:    err,
		}
	}
	return strings.Repeat("../", strings.Count(subPath, "/")+1), nil
}

// DefaultPathFromURL derives the default submodule worktree path from rawURL by
// extracting its repository basename with trailing slashes and any ".git"
// suffix removed, normalizing runs of ASCII control/space bytes into single
// spaces, and refusing empty, ".", or ".." results with [*LifecycleRefusedError].
func DefaultPathFromURL(rawURL string) (string, error) {
	if strings.IndexByte(rawURL, 0) >= 0 {
		return "", &LifecycleRefusedError{
			Check:  "url-basename",
			Value:  rawURL,
			Detail: "URL contains NUL byte",
		}
	}

	s := strings.TrimRight(rawURL, " \t\n\r\v\f")
	seg := extractURLBasenameCandidate(s)
	seg = strings.TrimSuffix(seg, ".git")

	normalized := normalizeControlWhitespace(seg)
	if normalized == "" || normalized == "." || normalized == ".." {
		return "", &LifecycleRefusedError{
			Check:  "url-basename",
			Value:  rawURL,
			Detail: "cannot derive valid submodule path from URL",
		}
	}
	return normalized, nil
}

func extractURLBasenameCandidate(s string) string {
	// Strip a remote-helper prefix ("helper::<address>") only when the first ':'
	// is non-initial, precedes any '/', forms "::", and is not followed by "://".
	if colon := strings.IndexByte(s, ':'); colon > 0 {
		slash := strings.IndexByte(s, '/')
		if (slash < 0 || colon < slash) &&
			strings.HasPrefix(s[colon:], "::") &&
			!strings.HasPrefix(s[colon+1:], "://") {
			s = s[colon+2:]
		}
	}

	// 1. Scheme URL (`scheme://authority[/path]`).
	if schemeEnd, ok := schemeSeparatorEnd(s); ok {
		rest := s[schemeEnd:]
		authority, rawPath, hasPath := strings.Cut(rest, "/")
		if hasPath {
			cleaned := trimTrailingGitPath(rawPath)
			if cleaned != "" {
				return lastPathComponent(cleaned)
			}
		}
		return stripHostUserAndPort(authority)
	}

	// 2. SCP-like `host:path` (colon before any slash).
	if hasColonBeforeSlash(s) {
		host, hostPath, _ := strings.Cut(s, ":")
		cleaned := trimTrailingGitPath(hostPath)
		if cleaned != "" {
			return lastPathComponent(cleaned)
		}
		return stripHostUserAndPort(host)
	}

	// 3. Local filesystem path.
	cleaned := trimTrailingGitPath(s)
	if cleaned == "" {
		return ""
	}
	return lastPathComponent(cleaned)
}

func trimTrailingGitPath(p string) string {
	p = strings.TrimRight(p, "/ \t\n\r\v\f")
	if p == ".git" {
		return ""
	}
	if strings.HasSuffix(p, "/.git") {
		p = strings.TrimRight(strings.TrimSuffix(p, "/.git"), "/")
	}
	return p
}

func lastPathComponent(p string) string {
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		return p[idx+1:]
	}
	return p
}

func stripHostUserAndPort(authority string) string {
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	if host, port, err := net.SplitHostPort(authority); err == nil && isAllASCIIDigits(port) {
		return host
	}
	if strings.HasPrefix(authority, "[") && strings.HasSuffix(authority, "]") {
		return authority[1 : len(authority)-1]
	}
	return authority
}

func peelRelativePrefix(relURL string) (up int, tail string) {
	rem := relURL
	for rem != "" {
		if after, ok := strings.CutPrefix(rem, "../"); ok {
			up++
			rem = after
			continue
		}
		if after, ok := strings.CutPrefix(rem, "./"); ok {
			rem = after
			continue
		}
		break
	}
	return up, rem
}

func hasColonBeforeSlash(u string) bool {
	colon := strings.IndexByte(u, ':')
	if colon < 0 {
		return false
	}
	slash := strings.IndexByte(u, '/')
	return slash < 0 || colon < slash
}

func schemeSeparatorEnd(u string) (int, bool) {
	idx := strings.Index(u, "://")
	if idx < 0 {
		return 0, false
	}
	// Ensure no '/' appeared before "://".
	if slash := strings.IndexByte(u, '/'); slash >= 0 && slash < idx {
		return 0, false
	}
	return idx + len("://"), true
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func normalizeControlWhitespace(s string) string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r < 0x20 || r == ' '
	})
	return strings.Join(fields, " ")
}
