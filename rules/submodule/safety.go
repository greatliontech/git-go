package submodule

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/worktree"
)

// CheckName validates a submodule name against empty-name and cross-platform
// ".." path-component traversal rules.
func CheckName(name string) (UnsafeCause, bool) {
	if name == "" {
		return UnsafeEmptyName, false
	}
	for i := 0; i <= len(name); {
		end := i
		for end < len(name) && !isCrossPlatformSep(name[end]) {
			end++
		}
		if end-i == 2 && name[i] == '.' && name[i+1] == '.' {
			return UnsafeDotDotName, false
		}
		i = end + 1
	}
	return 0, true
}

// CheckPath validates that a submodule path cannot be misinterpreted as a
// command-line option.
func CheckPath(relPath string) (UnsafeCause, bool) {
	if strings.HasPrefix(relPath, "-") {
		return UnsafeOptionPath, false
	}
	return 0, true
}

// CheckURL validates a submodule URL against option-prefix injection,
// percent-decoded newline injection, "../" host/root clobbering, and malformed
// HTTP(S)/FTP(S) remote-curl URLs.
func CheckURL(rawURL string) (UnsafeCause, bool) {
	if strings.HasPrefix(rawURL, "-") {
		return UnsafeOptionURL, false
	}
	if isXPlatformRelativeURL(rawURL) || strings.HasPrefix(rawURL, "git://") {
		decoded := percentDecodeURL(rawURL)
		if strings.IndexByte(decoded, '\n') >= 0 {
			return UnsafeURLNewline, false
		}
		dotDots, rem := countLeadingDotDotsXPlatform(rawURL)
		if dotDots > 0 && len(rem) > 0 && (rem[0] == ':' || rem[0] == '/') {
			return UnsafeURLDotDotTarget, false
		}
		return 0, true
	}
	if curlURL, ok := extractCurlTransportURL(rawURL); ok {
		norm, err := config.NormalizeURL(curlURL)
		if err != nil {
			return UnsafeUnnormalizableURL, false
		}
		decoded := percentDecodeURL(norm.CanonicalURL())
		if strings.IndexByte(decoded, '\n') >= 0 {
			return UnsafeURLNewline, false
		}
	}
	return 0, true
}

// ValidateDeclaration checks all pure content-level safety invariants on decl,
// returning nil when decl is safe or [*UnsafeDeclarationError] when any field
// meets an unsafe declaration cause.
func ValidateDeclaration(decl Declaration) *UnsafeDeclarationError {
	if cause, ok := CheckName(decl.Name); !ok {
		return &UnsafeDeclarationError{
			Submodule: decl.Name,
			Path:      decl.Path,
			URL:       decl.URL,
			Cause:     cause,
			Detail:    unsafeCauseDetail(cause),
		}
	}
	if decl.HasPath || decl.Path != "" {
		if cause, ok := CheckPath(decl.Path); !ok {
			return &UnsafeDeclarationError{
				Submodule: decl.Name,
				Path:      decl.Path,
				URL:       decl.URL,
				Cause:     cause,
				Detail:    unsafeCauseDetail(cause),
			}
		}
	}
	if decl.HasURL || decl.URL != "" {
		if cause, ok := CheckURL(decl.URL); !ok {
			return &UnsafeDeclarationError{
				Submodule: decl.Name,
				Path:      decl.Path,
				URL:       decl.URL,
				Cause:     cause,
				Detail:    unsafeCauseDetail(cause),
			}
		}
	}
	if decl.Update.Kind == UpdateCommand {
		return &UnsafeDeclarationError{
			Submodule: decl.Name,
			Path:      decl.Path,
			URL:       decl.URL,
			Cause:     UnsafeCommandUpdate,
			Detail:    unsafeCauseDetail(UnsafeCommandUpdate),
		}
	}
	return nil
}

// ValidateWorkspacePath checks submodule name and path safety ahead of
// cancellation, validates workspace confinement, and verifies that neither
// relPath nor any ancestor component in ws is a symbolic link.
//
// When subName is non-empty, [CheckName](subName) is enforced ahead of path and
// cancellation checks; an empty subName is permitted when validating workspace
// paths for undeclared gitlink entries.
//
// ValidateWorkspacePath panics if ctx or ws is nil.
func ValidateWorkspacePath(ctx context.Context, ws worktree.Workspace, subName, relPath string) error {
	if ctx == nil {
		panic("rules/submodule: nil context.Context in ValidateWorkspacePath is misuse")
	}
	if ws == nil {
		panic("rules/submodule: nil worktree.Workspace in ValidateWorkspacePath is misuse")
	}
	if subName != "" {
		if cause, ok := CheckName(subName); !ok {
			return &UnsafeDeclarationError{
				Submodule: subName,
				Path:      relPath,
				Cause:     cause,
				Detail:    unsafeCauseDetail(cause),
			}
		}
	}
	if cause, ok := CheckPath(relPath); !ok {
		return &UnsafeDeclarationError{
			Submodule: subName,
			Path:      relPath,
			Cause:     cause,
			Detail:    unsafeCauseDetail(cause),
		}
	}
	if err := worktree.ValidatePath(relPath, false); err != nil {
		return &worktree.WorkspaceError{
			Kind:  worktree.ErrOutsideRoot,
			Op:    "submodule",
			Path:  relPath,
			Cause: err,
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	for i := 0; i < len(relPath); i++ {
		if relPath[i] != '/' {
			continue
		}
		prefix := relPath[:i]
		if err := checkComponentNotSymlink(ctx, ws, subName, relPath, prefix); err != nil {
			return err
		}
	}
	return checkComponentNotSymlink(ctx, ws, subName, relPath, relPath)
}

func checkComponentNotSymlink(
	ctx context.Context,
	ws worktree.Workspace,
	subName, fullPath, checkPath string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ent, err := ws.Lstat(ctx, checkPath)
	if err != nil {
		if errors.Is(err, worktree.ErrNoEntry) {
			return nil
		}
		return err
	}
	if ent.Kind == worktree.KindSymlink {
		detail := fmt.Sprintf("submodule path %q must not be a symbolic link", fullPath)
		if checkPath != fullPath {
			detail = fmt.Sprintf("component %q in submodule path %q must not be a symbolic link", checkPath, fullPath)
		}
		return &UnsafeDeclarationError{
			Submodule: subName,
			Path:      fullPath,
			Cause:     UnsafeSymlinkPath,
			Detail:    detail,
		}
	}
	return nil
}

func isCrossPlatformSep(c byte) bool {
	return c == '/' || c == '\\'
}

func hasDotSlashXPlatform(s string) bool {
	return len(s) >= 2 && s[0] == '.' && isCrossPlatformSep(s[1])
}

func hasDotDotSlashXPlatform(s string) bool {
	return len(s) >= 3 && s[0] == '.' && s[1] == '.' && isCrossPlatformSep(s[2])
}

func isXPlatformRelativeURL(s string) bool {
	return hasDotSlashXPlatform(s) || hasDotDotSlashXPlatform(s)
}

func countLeadingDotDotsXPlatform(s string) (int, string) {
	count := 0
	for {
		if hasDotDotSlashXPlatform(s) {
			count++
			s = s[3:]
			continue
		}
		if hasDotSlashXPlatform(s) {
			s = s[2:]
			continue
		}
		return count, s
	}
}

func extractCurlTransportURL(rawURL string) (string, bool) {
	for _, prefix := range []string{"http::", "https::", "ftp::", "ftps::"} {
		if rest, ok := strings.CutPrefix(rawURL, prefix); ok {
			return rest, true
		}
	}
	for _, prefix := range []string{"http://", "https://", "ftp://", "ftps://"} {
		if strings.HasPrefix(rawURL, prefix) {
			return rawURL, true
		}
	}
	return "", false
}

// percentDecodeURL percent-decodes non-zero %XX sequences after any leading
// scheme prefix preceding ':' (when ':' appears before any '/' or '\\'),
// leaving '+' and "%00" literal.
func percentDecodeURL(raw string) string {
	var sb strings.Builder
	sb.Grow(len(raw))
	rest := raw
	if colon := strings.IndexByte(raw, ':'); colon > 0 && !strings.ContainsAny(raw[:colon], `/\`) {
		sb.WriteString(raw[:colon])
		rest = raw[colon:]
	}
	for i := 0; i < len(rest); {
		c := rest[i]
		if c == 0 {
			break
		}
		if c == '%' && i+3 <= len(rest) {
			hi, ok1 := parseHexNibble(rest[i+1])
			lo, ok2 := parseHexNibble(rest[i+2])
			if ok1 && ok2 {
				val := (hi << 4) | lo
				if val > 0 {
					sb.WriteByte(val)
					i += 3
					continue
				}
			}
		}
		sb.WriteByte(c)
		i++
	}
	return sb.String()
}

func parseHexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func unsafeCauseDetail(cause UnsafeCause) string {
	switch cause {
	case UnsafeEmptyName:
		return "submodule name must not be empty"
	case UnsafeDotDotName:
		return "submodule name must not contain '..' path components"
	case UnsafeOptionPath:
		return "submodule path must not start with '-'"
	case UnsafeOptionURL:
		return "submodule URL must not start with '-'"
	case UnsafeURLNewline:
		return "submodule URL must not contain a decoded newline"
	case UnsafeURLDotDotTarget:
		return "relative submodule URL '../' chain must not terminate at ':' or '/'"
	case UnsafeUnnormalizableURL:
		return "submodule HTTP(S)/FTP(S) URL cannot be normalized"
	case UnsafeCommandUpdate:
		return "custom '!command' update strategy is forbidden in .gitmodules declarations"
	case UnsafeSymlinkPath:
		return "submodule workspace path must not traverse or name a symbolic link"
	default:
		return "unsafe submodule declaration"
	}
}
