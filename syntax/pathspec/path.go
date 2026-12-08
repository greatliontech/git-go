package pathspec

import (
	"strings"

	"github.com/greatliontech/git-go/diff"
)

// ValidateTreePath checks that path is a valid slash-separated relative tree
// path within a confined tree (or "" when allowRoot is true), failing with
// [*diff.OutsideRootError] when invalid.
func ValidateTreePath(path string, allowRoot bool) error {
	return diff.ValidateTreePath(path, allowRoot)
}

// NormalizePrefix validates and normalizes a tree-relative command prefix,
// returning "" at the tree root or a '/'-terminated normalized prefix such as
// "sub/dir/", or failing with [*InvalidPathspecError] if rawPrefix contains a
// NUL byte, starts with '/', or escapes the tree root.
func NormalizePrefix(rawPrefix string) (string, error) {
	if rawPrefix == "" {
		return "", nil
	}
	if strings.IndexByte(rawPrefix, 0) >= 0 {
		return "", &InvalidPathspecError{
			Item:   rawPrefix,
			Value:  "\x00",
			Detail: "command prefix contains NUL byte",
		}
	}
	if strings.HasPrefix(rawPrefix, "/") {
		return "", &InvalidPathspecError{
			Item:   rawPrefix,
			Value:  rawPrefix,
			Detail: "command prefix must not be an absolute path",
		}
	}
	norm, _, ok := normalizeRelativePath("", rawPrefix)
	if !ok {
		return "", &InvalidPathspecError{
			Item:   rawPrefix,
			Value:  rawPrefix,
			Detail: "command prefix escapes tree root",
		}
	}
	if norm != "" && !strings.HasSuffix(norm, "/") {
		norm += "/"
	}
	return norm, nil
}

// normalizeRelativePath resolves rel against an already-normalized command
// prefix ("" or slash-terminated "a/b/"), collapsing '.' and '..' path
// segments without escaping above the tree root. It returns the normalized
// root-relative path, the byte length still contributed by prefix (ending at a
// '/' boundary when non-zero), and ok=false if '..' escapes the tree root.
func normalizeRelativePath(prefix, rel string) (match string, prefixLen int, ok bool) {
	var segs []string
	if prefix != "" {
		segs = strings.Split(strings.TrimSuffix(prefix, "/"), "/")
	}
	prefixSegCount := len(segs)

	lastNonEmpty := ""
	rest := rel
	for rest != "" {
		seg, after, hasSlash := strings.Cut(rest, "/")
		if hasSlash {
			rest = after
		} else {
			rest = ""
		}
		if seg == "" {
			continue
		}
		lastNonEmpty = seg
		switch seg {
		case ".":
			continue
		case "..":
			if len(segs) == 0 {
				return "", 0, false
			}
			segs = segs[:len(segs)-1]
			if len(segs) < prefixSegCount {
				prefixSegCount = len(segs)
			}
		default:
			segs = append(segs, seg)
		}
	}

	if len(segs) == 0 {
		return "", 0, true
	}

	trailingSlash := rel == "" ||
		strings.HasSuffix(rel, "/") ||
		lastNonEmpty == "" ||
		lastNonEmpty == "." ||
		lastNonEmpty == ".."

	var b strings.Builder
	totalLen := len(segs) - 1
	if trailingSlash {
		totalLen++
	}
	for _, s := range segs {
		totalLen += len(s)
	}
	b.Grow(totalLen)
	for i, s := range segs {
		if i > 0 {
			b.WriteByte('/')
		}
		b.WriteString(s)
	}
	if trailingSlash {
		b.WriteByte('/')
	}

	for i := range prefixSegCount {
		prefixLen += len(segs[i]) + 1
	}
	return b.String(), prefixLen, true
}

func equalBytes(caseFold bool, a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	if !caseFold {
		return a == b
	}
	for i := 0; i < len(a); i++ {
		if asciiLower(a[i]) != asciiLower(b[i]) {
			return false
		}
	}
	return true
}

func asciiLower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}
