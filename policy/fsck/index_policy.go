package fsck

import (
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/objpolicy"
)

// IndexPathOptions configures HFS+ and NTFS path-protection rules for
// [NewIndexEntryValidator]. Zero-value IndexPathOptions disables HFS+ and NTFS
// extra path-protection spellings while still rejecting exact ASCII
// case-insensitive `.git` segments and symbolic-link (`120000`) `.gitmodules`,
// `.gitattributes`, and `.gitignore` segments. Use [DefaultIndexPathOptions]
// for Git's default `core.protectHFS` and `core.protectNTFS` settings.
type IndexPathOptions struct {
	ProtectHFS  bool
	ProtectNTFS bool
}

// DefaultIndexPathOptions returns Git's default index entry policy options with both
// HFS+ and NTFS path protections enabled.
func DefaultIndexPathOptions() IndexPathOptions {
	return IndexPathOptions{
		ProtectHFS:  true,
		ProtectNTFS: true,
	}
}

// IndexEntryValidator is the default stateless Git worktree entry policy
// validator, rejecting ASCII, HFS+, and NTFS `.git` path segments and
// symbolic-link (`120000`) entries for `.gitmodules`, `.gitattributes`, or
// `.gitignore`.
type IndexEntryValidator struct{}

// ValidateEntry implements [index.EntryValidator].
func (IndexEntryValidator) ValidateEntry(path string, mode object.Mode, stage index.Stage) error {
	return ValidateIndexEntryPolicy(path, mode, stage)
}

type configuredIndexEntryValidator struct {
	protectHFS  bool
	protectNTFS bool
}

func (v configuredIndexEntryValidator) ValidateEntry(path string, mode object.Mode, stage index.Stage) error {
	return validateIndexEntryPolicy(path, mode, stage, v.protectHFS, v.protectNTFS)
}

// NewIndexEntryValidator returns an [index.EntryValidator] honoring opts.
func NewIndexEntryValidator(opts IndexPathOptions) index.EntryValidator {
	if opts.ProtectHFS && opts.ProtectNTFS {
		return IndexEntryValidator{}
	}
	return configuredIndexEntryValidator{
		protectHFS:  opts.ProtectHFS,
		protectNTFS: opts.ProtectNTFS,
	}
}

// ValidateIndexEntryPolicy enforces Git's default worktree path policy on an
// index entry (with both HFS+ and NTFS protections enabled): no path segment
// may match a reserved `.git` spelling, and symbolic-link mode (`120000`) is
// forbidden on `.gitmodules`, `.gitattributes`, and `.gitignore` segments.
func ValidateIndexEntryPolicy(path string, mode object.Mode, stage index.Stage) error {
	return validateIndexEntryPolicy(path, mode, stage, true, true)
}

func validateIndexEntryPolicy(path string, mode object.Mode, stage index.Stage, protectHFS, protectNTFS bool) error {
	trimmed := strings.TrimSuffix(path, "/")
	for rest := trimmed; rest != ""; {
		var seg string
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			seg, rest = rest[:idx], rest[idx+1:]
		} else {
			seg, rest = rest, ""
		}
		if isProtectedDotGitSegment(seg, protectHFS, protectNTFS) {
			return &index.InvalidEntryError{
				Path:   path,
				Stage:  stage,
				Reason: "path contains reserved .git segment",
			}
		}
		if mode == object.ModeSymlink && isProtectedSymlinkMetadataSegment(seg, protectHFS, protectNTFS) {
			return &index.InvalidEntryError{
				Path:   path,
				Stage:  stage,
				Reason: fmt.Sprintf("symbolic link mode 120000 not allowed for %s", seg),
			}
		}
	}
	return nil
}

func equalFoldASCII(s, lowerASCII string) bool {
	if len(s) != len(lowerASCII) {
		return false
	}
	for i := range len(lowerASCII) {
		b := s[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != lowerASCII[i] {
			return false
		}
	}
	return true
}

func isProtectedDotGitSegment(seg string, protectHFS, protectNTFS bool) bool {
	if equalFoldASCII(seg, ".git") {
		return true
	}
	if protectHFS && objpolicy.MatchHFSSpelling(seg, ".git") {
		return true
	}
	if protectNTFS && objpolicy.IsProtectedDotGitNTFSName(seg) {
		return true
	}
	return false
}

func isProtectedSymlinkMetadataSegment(seg string, protectHFS, protectNTFS bool) bool {
	return matchMetadataSegment(seg, ".gitmodules", "gitmod", "gi7eba", true, protectHFS, protectNTFS) ||
		matchMetadataSegment(seg, ".gitattributes", "gitatt", "gi7d29", false, protectHFS, protectNTFS) ||
		matchMetadataSegment(seg, ".gitignore", "gitign", "gi250a", false, protectHFS, protectNTFS)
}

func matchMetadataSegment(seg, dotWordLower, first6Lower, stemLower string, afterBackslash, protectHFS, protectNTFS bool) bool {
	if equalFoldASCII(seg, dotWordLower) {
		return true
	}
	if protectHFS && objpolicy.MatchHFSSpelling(seg, dotWordLower) {
		return true
	}
	if protectNTFS && objpolicy.MatchNTFSSpelling(seg, dotWordLower, first6Lower, stemLower, afterBackslash) {
		return true
	}
	return false
}
