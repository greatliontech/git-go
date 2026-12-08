package objpolicy

import (
	"strings"
	"unicode/utf8"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
)

func isHFSIgnoredRune(r rune) bool {
	return (r >= 0x200C && r <= 0x200F) || (r >= 0x202A && r <= 0x202E) || (r >= 0x206A && r <= 0x206F) || r == 0xFEFF
}

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// MatchHFSSpelling reports whether name matches targetLower under Git's HFS+ ignored-codepoint rule.
func MatchHFSSpelling(name, targetLower string) bool {
	s, matched := name, 0
	for s != "" {
		r, width := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && width == 1 {
			return matched == len(targetLower)
		}
		s = s[width:]
		if isHFSIgnoredRune(r) {
			continue
		}
		if matched == len(targetLower) {
			return r == '/'
		}
		if r > 0x7F || asciiLowerByte(byte(r)) != targetLower[matched] {
			return false
		}
		matched++
	}
	return matched == len(targetLower)
}

func hasPrefixCaseInsensitiveASCII(s, prefixLower string) bool {
	if len(s) < len(prefixLower) {
		return false
	}
	for i := 0; i < len(prefixLower); i++ {
		if asciiLowerByte(s[i]) != prefixLower[i] {
			return false
		}
	}
	return true
}

func matchAnyBackslashSegment(name string, allowBackslash bool, fn func(string) bool) bool {
	if fn(name) {
		return true
	}
	for i := 0; allowBackslash && i < len(name); i++ {
		if name[i] == '\\' && fn(name[i+1:]) {
			return true
		}
	}
	return false
}

// IsProtectedDotGitNTFSName reports whether name matches any NTFS protected .git spelling.
func IsProtectedDotGitNTFSName(name string) bool {
	return matchAnyBackslashSegment(name, true, func(s string) bool {
		switch {
		case hasPrefixCaseInsensitiveASCII(s, ".git"):
			s = s[4:]
		case hasPrefixCaseInsensitiveASCII(s, "git~1"):
			s = s[5:]
		default:
			return false
		}
		s = strings.TrimLeft(s, ". ")
		return s == "" || s[0] == ':' || s[0] == '/' || s[0] == '\\'
	})
}

// IsProtectedDotGitName reports whether name matches any NTFS or HFS protected .git spelling.
func IsProtectedDotGitName(name string) bool {
	return MatchHFSSpelling(name, ".git") || IsProtectedDotGitNTFSName(name)
}

func matchNTFSShortStem(s, stemLower string) bool {
	if len(s) < 8 || len(stemLower) < 6 {
		return false
	}
	tp := strings.IndexByte(s[:7], '~')
	if tp < 0 || !hasPrefixCaseInsensitiveASCII(s[:tp], stemLower[:tp]) || s[tp+1] < '1' || s[tp+1] > '9' {
		return false
	}
	for i := tp + 2; i < 8; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// MatchNTFSSpelling reports whether name matches a protected metadata filename
// under Git's NTFS path-protection rules (ASCII case-folded dotWordLower, 8.3
// short names first6Lower~1..4 and stemLower fallback short names, trailing
// dots or spaces, alternate data streams, and optional backslash-separated
// trailing segments).
func MatchNTFSSpelling(name, dotWordLower, first6Lower, stemLower string, afterBackslash bool) bool {
	return matchAnyBackslashSegment(name, afterBackslash, func(s string) bool {
		switch {
		case dotWordLower != "" && hasPrefixCaseInsensitiveASCII(s, dotWordLower):
			s = s[len(dotWordLower):]
		case len(first6Lower) == 6 && len(s) >= 8 && hasPrefixCaseInsensitiveASCII(s[:6], first6Lower) && s[6] == '~' && s[7] >= '1' && s[7] <= '4':
			s = s[8:]
		case matchNTFSShortStem(s, stemLower):
			s = s[8:]
		default:
			return false
		}
		s = strings.TrimLeft(s, ". ")
		return s == "" || s[0] == ':'
	})
}

func matchProtectedMetadataName(name, dotWordLower, first6Lower, stemLower string, afterBackslash bool) bool {
	return MatchHFSSpelling(name, dotWordLower) || MatchNTFSSpelling(name, dotWordLower, first6Lower, stemLower, afterBackslash)
}

// IsProtectedGitmodulesName reports whether name matches any HFS+ or NTFS protected .gitmodules spelling.
func IsProtectedGitmodulesName(name string) bool {
	return matchProtectedMetadataName(name, ".gitmodules", "gitmod", "gi7eba", true)
}

// IsProtectedGitattributesName reports whether name matches any HFS+ or NTFS protected .gitattributes spelling.
func IsProtectedGitattributesName(name string) bool {
	return matchProtectedMetadataName(name, ".gitattributes", "gitatt", "gi7d29", false)
}

// IsProtectedGitignoreName reports whether name matches any HFS+ or NTFS protected .gitignore spelling.
func IsProtectedGitignoreName(name string) bool {
	return matchProtectedMetadataName(name, ".gitignore", "gitign", "gi250a", false)
}

// IsProtectedMailmapName reports whether name matches any HFS+ or NTFS protected .mailmap spelling.
func IsProtectedMailmapName(name string) bool {
	return matchProtectedMetadataName(name, ".mailmap", "mailma", "maba30", false)
}

// CheckAdmittedTreePath checks whether path is an admitted tree path for mode.
func CheckAdmittedTreePath(path string, mode object.Mode) (check.ID, string, bool) {
	parts := strings.Split(path, "/")
	for i, comp := range parts {
		if comp == "" {
			return CheckEmptyName, comp, false
		}
		if strings.IndexByte(comp, 0) >= 0 {
			return CheckBadTree, comp, false
		}
		if comp == "." {
			return CheckHasDot, comp, false
		}
		if comp == ".." {
			return CheckHasDotdot, comp, false
		}
		if IsProtectedDotGitName(comp) {
			return CheckHasDotgit, comp, false
		}
		if int64(len(comp)) > DefaultLargePathnameLimit {
			return CheckLargePathname, comp, false
		}
		if i == len(parts)-1 && mode == object.ModeSymlink && IsProtectedGitmodulesName(comp) {
			return CheckGitmodulesSymlink, comp, false
		}
	}
	return "", "", true
}

// IsAdmittedTreePath reports whether path is an admitted tree path for mode.
func IsAdmittedTreePath(path string, mode object.Mode) bool {
	_, _, ok := CheckAdmittedTreePath(path, mode)
	return ok
}

// IsValidTagRefName reports whether "refs/tags/" + name satisfies Git's reference-name format rules.
func IsValidTagRefName(name string) bool {
	return name != "" && refpolicy.IsValidRefName("refs/tags/"+name)
}
