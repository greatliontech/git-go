package refpolicy

import (
	"strings"

	"github.com/greatliontech/git-go/reference"
)

// ParseName validates raw under Git's strict check-ref-format rules
// ([IsValidRefName]), admitting canonical root reference names and multi-level
// names beneath "refs/".
func ParseName(raw string) (reference.Name, error) {
	if !IsValidRefName(raw) {
		return reference.Name{}, &reference.InvalidNameError{Name: raw, Reason: "fails check-ref-format"}
	}
	return reference.NewName(raw)
}

// MustName is like [ParseName] but panics if raw is not a valid strict Git
// reference name.
func MustName(raw string) reference.Name {
	n, err := ParseName(raw)
	if err != nil {
		panic(err)
	}
	return n
}

// StripWorktreeQualification strips a leading "main-worktree/" or
// "worktrees/<id>/" prefix when present (requiring non-empty <id> other than
// "." or ".." and non-empty inner name), returning the worktree identifier
// ("" for "main-worktree/") and inner reference name string.
func StripWorktreeQualification(raw string) (worktreeID string, inner string, qualified bool) {
	if after, ok := strings.CutPrefix(raw, "main-worktree/"); ok && after != "" {
		return "", after, true
	}
	if after, ok := strings.CutPrefix(raw, "worktrees/"); ok {
		if slash := strings.IndexByte(after, '/'); slash > 0 && slash+1 < len(after) {
			id := after[:slash]
			if id != "." && id != ".." {
				return id, after[slash+1:], true
			}
		}
	}
	return "", raw, false
}

// IsRootName reports whether raw is an admitted Git root reference name
// (HEAD, admitted irregular root names, or uppercase ASCII/hyphen/underscore
// *_HEAD excluding pseudorefs FETCH_HEAD and MERGE_HEAD).
func IsRootName(raw string) bool {
	if raw == "" || raw == "FETCH_HEAD" || raw == "MERGE_HEAD" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c < 'A' || c > 'Z') && c != '-' && c != '_' {
			return false
		}
	}
	switch raw {
	case "HEAD", "AUTO_MERGE", "BISECT_EXPECTED_REV",
		"NOTES_MERGE_PARTIAL", "NOTES_MERGE_REF", "MERGE_AUTOSTASH":
		return true
	default:
		return strings.HasSuffix(raw, "_HEAD")
	}
}

// IsValidRefName reports whether raw is a valid strict Git reference
// name: either an admitted root name ([IsRootName]), or a multi-component name
// beginning with "refs/" that satisfies [IsValidNativeRefSyntax].
func IsValidRefName(raw string) bool {
	if IsRootName(raw) {
		return true
	}
	return strings.HasPrefix(raw, "refs/") && IsValidNativeRefSyntax(raw, false)
}

// IsValidNativeRefSyntax checks Git's check-ref-format component and byte
// rules. When allowOnelevel is false, at least two '/'-separated components
// are required.
func IsValidNativeRefSyntax(raw string, allowOnelevel bool) bool {
	if raw == "" || raw == "@" || raw[0] == '/' || raw[len(raw)-1] == '/' || raw[len(raw)-1] == '.' {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= ' ' || c == 0x7f {
			return false
		}
		switch c {
		case ':', '?', '[', '\\', '^', '~', '*':
			return false
		case '@':
			if i+1 < len(raw) && raw[i+1] == '{' {
				return false
			}
		}
	}
	components := 0
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i == len(raw) || raw[i] == '/' {
			comp := raw[start:i]
			if comp == "" || comp[0] == '.' || strings.HasSuffix(comp, ".lock") || strings.Contains(comp, "..") {
				return false
			}
			components++
			start = i + 1
		}
	}
	if !allowOnelevel && components < 2 {
		return false
	}
	return components >= 1
}

// IsValidPackedRefName reports whether raw satisfies Git's multi-level
// packed-refs reference name syntax.
func IsValidPackedRefName(raw string) bool {
	return IsValidNativeRefSyntax(raw, false)
}

// IsPrivateRaw reports whether raw belongs to Git's strict check-ref-format
// per-worktree private reference namespace: an admitted root reference name
// ([IsRootName]) or a name beneath "refs/worktree/", "refs/bisect/", or
// "refs/rewritten/".
//
// IsPrivateRaw rejects pseudorefs ("FETCH_HEAD", "MERGE_HEAD") and
// non-whitelisted one-level [A-Z_-]+ tokens ("FOO").
func IsPrivateRaw(raw string) bool {
	return IsRootName(raw) ||
		strings.HasPrefix(raw, "refs/worktree/") ||
		strings.HasPrefix(raw, "refs/bisect/") ||
		strings.HasPrefix(raw, "refs/rewritten/")
}

// IsPrivateName reports whether name belongs to Git's strict check-ref-format
// per-worktree private reference namespace ([IsPrivateRaw]).
func IsPrivateName(name reference.Name) bool {
	return IsPrivateRaw(name.String())
}

// IsGitDirMetadataPath reports whether relPath (slash-separated relative to a
// .git or worktree admin directory) names a standard Git structural metadata
// file or directory neighbor rather than a reference.
func IsGitDirMetadataPath(relPath string) bool {
	if relPath == "" {
		return false
	}
	top := relPath
	if slash := strings.IndexByte(relPath, '/'); slash >= 0 {
		top = relPath[:slash]
	}
	if strings.HasPrefix(top, "sharedindex.") {
		return true
	}
	switch top {
	case "objects", "reftable", "worktrees", "logs", "info", "hooks",
		"modules", "branches", "rr-cache", "svn", "rebase-merge",
		"rebase-apply", "sequencer", "lost-found", "remotes",
		"NOTES_MERGE_WORKTREE", "fsmonitor--daemon", "fsmonitor--daemon.ipc",
		"config", "config.worktree", "index", "packed-refs", "shallow",
		"commondir", "gitdir", "description", "locked", "gc.pid", "gc.log",
		"common", "FETCH_HEAD", "MERGE_HEAD", "MERGE_RR", "MERGE_MODE",
		"MERGE_MSG", "SQUASH_MSG", "COMMIT_EDITMSG", "TAG_EDITMSG",
		"NOTES_EDITMSG", "EDIT_DESCRIPTION",
		"BISECT_LOG", "BISECT_START", "BISECT_NAMES", "BISECT_TERMS",
		"BISECT_ANCESTORS_OK", "BISECT_RUN", "BISECT_FIRST_PARENT",
		"BISECT_RESET_WHEN_FOUND":
		return true
	default:
		return false
	}
}

// IsReferenceMember reports whether relPath belongs to Git's enumerable
// reference namespace: an admitted root reference name or a name beginning with
// "refs/".
func IsReferenceMember(relPath string) bool {
	return IsRootName(relPath) || strings.HasPrefix(relPath, "refs/")
}

// IsGitDirMember reports whether relPath (slash-separated relative to a .git
// directory) belongs to Git's physical reference layout: admitted root files,
// the "refs" directory, and paths beneath "refs/".
func IsGitDirMember(relPath string, isDir bool) bool {
	if isDir {
		return relPath == "refs" || strings.HasPrefix(relPath, "refs/")
	}
	return IsRootName(relPath) || strings.HasPrefix(relPath, "refs/")
}

// IsSymlinkRefTarget reports whether target matches Git's legacy
// core.preferSymlinkRefs target form (a valid strict reference name beginning
// with "refs/").
func IsSymlinkRefTarget(target string) bool {
	return strings.HasPrefix(target, "refs/") && IsValidRefName(target)
}
