package submodule

import (
	"context"
	"errors"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

// ValidateConfiguredGitDir enforces the lexical module-leaf rule on a
// configured submodule.<name>.gitdir value: gitDir must contain "/modules/" and
// the suffix after the final "/modules/" occurrence must be a non-empty single
// path component other than "." or ".." containing no '/', '\', or NUL bytes.
func ValidateConfiguredGitDir(subName, key, gitDir string) error {
	if strings.IndexByte(gitDir, 0) >= 0 {
		return &LifecycleRefusedError{
			Submodule: subName,
			Check:     "gitdir-validation",
			Key:       key,
			Value:     gitDir,
			Detail:    "configured gitdir contains NUL byte",
		}
	}
	idx := strings.LastIndex(gitDir, "/modules/")
	if idx < 0 {
		return &LifecycleRefusedError{
			Submodule: subName,
			Check:     "gitdir-validation",
			Key:       key,
			Value:     gitDir,
			Detail:    "configured gitdir must contain '/modules/'",
		}
	}
	leaf := gitDir[idx+len("/modules/"):]
	if leaf == "" || leaf == "." || leaf == ".." || strings.ContainsAny(leaf, `/\`) {
		return &LifecycleRefusedError{
			Submodule: subName,
			Check:     "gitdir-validation",
			Key:       key,
			Value:     gitDir,
			Detail:    "configured gitdir suffix after '/modules/' must be a single non-dot component",
		}
	}
	return nil
}

// ViewPaths supplies the parent view's lexical filesystem roots for
// [ResolveGitDirMapping]. A non-empty WorktreeRoot selects worktree-view
// resolution; an empty WorktreeRoot selects bare-view resolution relative to
// StartDir.
type ViewPaths struct {
	WorktreeRoot string
	GitDir       string
	StartDir     string
}

// ResolveGitDirMapping interprets mapping literally (with zero percent-decoding
// or tilde/environment expansion) against view.
func ResolveGitDirMapping(mapping string, view ViewPaths) (string, error) {
	if mapping == "" {
		return "", &LifecycleRefusedError{
			Check:  "gitdir-path",
			Value:  mapping,
			Detail: "empty gitdir mapping",
		}
	}
	if strings.IndexByte(mapping, 0) >= 0 {
		return "", &LifecycleRefusedError{
			Check:  "gitdir-path",
			Value:  mapping,
			Detail: "gitdir mapping contains NUL byte",
		}
	}
	if strings.HasPrefix(mapping, "/") {
		return path.Clean(mapping), nil
	}
	if isWindowsDriveAbsPath(mapping) {
		norm := strings.ReplaceAll(mapping, `\`, "/")
		return "/" + norm[:2] + path.Clean(norm[2:]), nil
	}

	if view.WorktreeRoot != "" {
		if !isValidAbsPOSIXPath(view.WorktreeRoot) {
			return "", &LifecycleRefusedError{
				Check:  "gitdir-path",
				Value:  mapping,
				Detail: "worktree view requires an absolute WorktreeRoot",
			}
		}
		if !isValidAbsPOSIXPath(view.GitDir) {
			return "", &LifecycleRefusedError{
				Check:  "gitdir-path",
				Value:  mapping,
				Detail: "worktree view requires an absolute GitDir",
			}
		}
		if mapping == ".git" {
			return path.Clean(view.GitDir), nil
		}
		if rest, ok := strings.CutPrefix(mapping, ".git/"); ok {
			return path.Clean(view.GitDir + "/" + rest), nil
		}
		return path.Clean(view.WorktreeRoot + "/" + mapping), nil
	}

	if !isValidAbsPOSIXPath(view.StartDir) {
		return "", &LifecycleRefusedError{
			Check:  "gitdir-path",
			Value:  mapping,
			Detail: "bare view requires an absolute StartDir",
		}
	}
	return path.Clean(view.StartDir + "/" + mapping), nil
}

// GitDirNamer generates ordered candidate leaf names `<x>` probed when
// selecting a `.git/modules/<x>` submodule gitdir mapping.
type GitDirNamer interface {
	Candidates(name string, format object.Format) ([]string, error)
}

// GitDirNamerFunc adapts an ordinary function to [GitDirNamer]. A nil
// GitDirNamerFunc produces no candidates.
type GitDirNamerFunc func(name string, format object.Format) ([]string, error)

// Candidates calls f(name, format), or returns nil, nil if f is nil.
func (f GitDirNamerFunc) Candidates(name string, format object.Format) ([]string, error) {
	if f == nil {
		return nil, nil
	}
	return f(name, format)
}

// DefaultGitDirNamer returns the default [GitDirNamer] backed by
// [DefaultGitDirCandidates].
func DefaultGitDirNamer() GitDirNamer {
	return GitDirNamerFunc(DefaultGitDirCandidates)
}

const defaultNumberedLeafLimit = 16

// DefaultGitDirCandidates returns deterministic, deduplicated single-component
// leaf candidates `<x>` probed when creating a default `.git/modules/<x>`
// submodule gitdir mapping:
//  1. plain name (when it is already a valid single non-dot component)
//  2. lowercase percent-encoded leaf preserving [A-Za-z0-9._~-]
//  3. case-safe percent-encoded leaf also escaping [A-Z] as lowercase %02x
//  4. numbered disambiguation suffixes ("-1".."-16") on the encoded forms
//  5. lowercase hex blob digest of name under format
func DefaultGitDirCandidates(name string, format object.Format) ([]string, error) {
	if err := validateGitDirCandidateInputs(name, format); err != nil {
		return nil, err
	}

	encStd := encodeModuleLeafRFC3986(name, false)
	encFold := encodeModuleLeafRFC3986(name, true)

	blobID, err := object.HashObject(
		context.Background(),
		format,
		object.KindBlob,
		int64(len(name)),
		strings.NewReader(name),
	)
	if err != nil {
		return nil, err
	}

	cands := make([]string, 0, 4+2*defaultNumberedLeafLimit)
	seen := make(map[string]struct{}, 4+2*defaultNumberedLeafLimit)
	addCandidate := func(leaf string) {
		if !isValidSingleModuleLeaf(leaf) {
			return
		}
		if _, dup := seen[leaf]; dup {
			return
		}
		seen[leaf] = struct{}{}
		cands = append(cands, leaf)
	}

	addCandidate(name)
	addCandidate(encStd)
	addCandidate(encFold)
	for i := 1; i <= defaultNumberedLeafLimit; i++ {
		suffix := "-" + strconv.Itoa(i)
		addCandidate(encStd + suffix)
		addCandidate(encFold + suffix)
	}
	addCandidate(blobID.String())
	return cands, nil
}

func validateGitDirCandidateInputs(name string, format object.Format) error {
	if cause, ok := CheckName(name); !ok {
		return &UnsafeDeclarationError{
			Submodule: name,
			Cause:     cause,
			Detail:    unsafeCauseDetail(cause),
		}
	}
	if _, err := config.NewKey("submodule", name, "gitdir"); err != nil {
		return &LifecycleRefusedError{
			Submodule: name,
			Check:     "gitdir-key",
			Value:     name,
			Detail:    "submodule name cannot form a valid configuration key",
			Err:       err,
		}
	}
	if !format.Valid() {
		return &LifecycleRefusedError{
			Submodule: name,
			Check:     "hash-format",
			Detail:    "invalid object format",
		}
	}
	return nil
}

// CandidateState describes the existing module-directory state inspected while
// selecting a default `.git/modules/<leaf>` mapping.
//
// When View is non-zero, it must describe a worktree view (View.WorktreeRoot !=
// ""); both each candidate `.git/modules/<leaf>` mapping and any relative
// entries in ExistingMappings are resolved via [ResolveGitDirMapping] before
// collision comparison so relative, `.git/...`, and absolute aliases are
// compared in one canonical path space.
type CandidateState struct {
	View                 ViewPaths
	SiblingModuleEntries []string
	ExistingMappings     map[string]string
	ExistingModuleRepos  []string
	CaseFold             bool
}

// CandidateCheck validates whether a candidate leaf and `.git/modules/<leaf>`
// mapping can be used for a submodule. Returning [*LifecycleRefusedError] or
// [*OverlapError] advances candidate selection to the next candidate; any other
// non-nil error aborts selection immediately.
type CandidateCheck interface {
	CheckCandidate(leaf string, mapping string) error
}

// CandidateCheckFunc adapts an ordinary function to [CandidateCheck]. A nil
// CandidateCheckFunc is a no-op that admits every candidate.
type CandidateCheckFunc func(leaf string, mapping string) error

// CheckCandidate calls f(leaf, mapping), or returns nil if f is nil.
func (f CandidateCheckFunc) CheckCandidate(leaf string, mapping string) error {
	if f == nil {
		return nil
	}
	return f(leaf, mapping)
}

// SelectDefaultGitDir iterates [DefaultGitDirCandidates] in order and returns
// the first `(leaf, ".git/modules/" + leaf)` candidate that passes lexical
// validation, mapping collision checks, module-area overlap checks,
// case-folding sibling checks, and extra (when non-nil).
func SelectDefaultGitDir(
	name string,
	format object.Format,
	state CandidateState,
	extra CandidateCheck,
) (leaf string, mapping string, err error) {
	return SelectGitDir(name, format, state, DefaultGitDirNamer(), extra)
}

// SelectGitDir probes candidates produced by namer (defaulting to
// [DefaultGitDirNamer] when namer is nil) and returns the first
// `(leaf, ".git/modules/" + leaf)` candidate that passes lexical validation,
// mapping collision checks, module-area overlap checks, case-folding sibling
// checks, and extra (when non-nil).
func SelectGitDir(
	name string,
	format object.Format,
	state CandidateState,
	namer GitDirNamer,
	extra CandidateCheck,
) (leaf string, mapping string, err error) {
	if err := validateGitDirCandidateInputs(name, format); err != nil {
		return "", "", err
	}
	if namer == nil {
		namer = DefaultGitDirNamer()
	}
	cands, err := namer.Candidates(name, format)
	if err != nil {
		return "", "", err
	}

	hasView := state.View != (ViewPaths{})
	existingTargets := state.ExistingMappings
	if hasView {
		if state.View.WorktreeRoot == "" {
			return "", "", &LifecycleRefusedError{
				Submodule: name,
				Check:     "gitdir-default",
				Detail:    "default .git/modules/<leaf> mapping requires a worktree view",
			}
		}
		if _, err := ResolveGitDirMapping(".git/modules/probe", state.View); err != nil {
			return "", "", err
		}
		if len(state.ExistingMappings) > 0 {
			existingTargets = make(map[string]string, len(state.ExistingMappings))
			for otherName, otherMapping := range state.ExistingMappings {
				if otherMapping == "" {
					continue
				}
				if resolved, rErr := ResolveGitDirMapping(otherMapping, state.View); rErr == nil {
					existingTargets[otherName] = resolved
				} else {
					existingTargets[otherName] = otherMapping
				}
			}
		}
	}

	key := "submodule." + name + ".gitdir"
	seenCands := make(map[string]struct{}, len(cands))
	for _, cand := range cands {
		if !isValidSingleModuleLeaf(cand) {
			continue
		}
		if _, dup := seenCands[cand]; dup {
			continue
		}
		seenCands[cand] = struct{}{}
		candMapping := ".git/modules/" + cand
		if err := ValidateConfiguredGitDir(name, key, candMapping); err != nil {
			continue
		}
		candTarget := candMapping
		if hasView {
			resolved, rErr := ResolveGitDirMapping(candMapping, state.View)
			if rErr != nil {
				continue
			}
			candTarget = resolved
		}
		if err := CheckMappingCollision(name, candTarget, existingTargets, state.CaseFold); err != nil {
			continue
		}
		if err := CheckModuleAreaOverlap(name, cand, state.ExistingModuleRepos, state.CaseFold); err != nil {
			continue
		}
		if state.CaseFold && hasDifferentlyCasedSibling(cand, state.SiblingModuleEntries) {
			continue
		}
		if extra != nil {
			if cErr := extra.CheckCandidate(cand, candMapping); cErr != nil {
				if errors.Is(cErr, ErrLifecycleRefused) || errors.Is(cErr, ErrOverlap) {
					continue
				}
				return "", "", cErr
			}
		}
		return cand, candMapping, nil
	}

	return "", "", &LifecycleRefusedError{
		Submodule: name,
		Check:     "gitdir-default",
		Key:       key,
		Detail:    "no non-conflicting default gitdir candidate available",
	}
}

// CheckModuleAreaOverlap verifies that candidateRel (relative to the parent's
// `modules/` directory) is neither a strict component prefix of nor strictly
// nested beneath any repository relative path in existingRepoRels.
func CheckModuleAreaOverlap(subName, candidateRel string, existingRepoRels []string, caseFold bool) error {
	cand, ok := normalizeModuleRelPath(candidateRel)
	if !ok {
		return &LifecycleRefusedError{
			Submodule: subName,
			Check:     "module-area-path",
			Value:     candidateRel,
			Detail:    "invalid module-area relative path",
		}
	}
	for _, existingRaw := range existingRepoRels {
		existing, exOK := normalizeModuleRelPath(existingRaw)
		if !exOK {
			continue
		}
		if isStrictComponentAncestor(existing, cand, caseFold) {
			return &OverlapError{
				Submodule:       subName,
				Candidate:       candidateRel,
				ConflictingPath: existingRaw,
				Reason:          "candidate module path lies inside an existing submodule repository",
			}
		}
		if isStrictComponentAncestor(cand, existing, caseFold) {
			return &OverlapError{
				Submodule:       subName,
				Candidate:       candidateRel,
				ConflictingPath: existingRaw,
				Reason:          "candidate module path contains an existing nested submodule repository",
			}
		}
	}
	return nil
}

// CheckMappingCollision verifies that resolvedTarget is not already assigned by
// another submodule in otherResolvedMappings (keyed by submodule name).
func CheckMappingCollision(
	subName, resolvedTarget string,
	otherResolvedMappings map[string]string,
	caseFold bool,
) error {
	if len(otherResolvedMappings) == 0 {
		return nil
	}
	cleanTarget := path.Clean(resolvedTarget)

	names := make([]string, 0, len(otherResolvedMappings))
	for otherName := range otherResolvedMappings {
		if otherName != subName {
			names = append(names, otherName)
		}
	}
	slices.Sort(names)

	for _, otherName := range names {
		otherPath := otherResolvedMappings[otherName]
		if otherPath == "" {
			continue
		}
		cleanOther := path.Clean(otherPath)
		if cleanTarget == cleanOther || (caseFold && equalFoldASCII(cleanTarget, cleanOther)) {
			return &OverlapError{
				Submodule:            subName,
				Candidate:            resolvedTarget,
				ConflictingSubmodule: otherName,
				ConflictingPath:      otherPath,
				Reason:               "gitdir mapping already assigned to another submodule",
			}
		}
	}
	return nil
}

// FormatAbsorbedLinks formats the absorbed `.git` gitfile bytes (`"gitdir:
// <rel>\n"`) placed at `<worktreeRoot>/<subPath>/.git` and the symmetric
// `core.worktree` value written into `<subGitDir>/config`.
func FormatAbsorbedLinks(
	worktreeRoot, subPath, subGitDir string,
) (gitfile []byte, coreWorktree string, err error) {
	if cause, ok := CheckPath(subPath); !ok {
		return nil, "", &UnsafeDeclarationError{
			Path:   subPath,
			Cause:  cause,
			Detail: unsafeCauseDetail(cause),
		}
	}
	if err := worktree.ValidatePath(subPath, false); err != nil {
		return nil, "", &LifecycleRefusedError{
			Check:  "submodule-path",
			Path:   subPath,
			Detail: "invalid submodule path",
			Err:    err,
		}
	}
	if !isValidAbsPOSIXPath(worktreeRoot) {
		return nil, "", &LifecycleRefusedError{
			Check:  "absorb-links",
			Path:   subPath,
			Detail: "worktreeRoot must be an absolute POSIX path",
		}
	}
	if !isValidAbsPOSIXPath(subGitDir) {
		return nil, "", &LifecycleRefusedError{
			Check:          "absorb-links",
			Path:           subPath,
			RepositoryPath: subGitDir,
			Detail:         "subGitDir must be an absolute POSIX path",
		}
	}

	childWorktree := path.Clean(worktreeRoot + "/" + subPath)
	cleanGitDir := path.Clean(subGitDir)
	if childWorktree == cleanGitDir {
		return nil, "", &LifecycleRefusedError{
			Check:          "absorb-links",
			Path:           subPath,
			RepositoryPath: subGitDir,
			Detail:         "submodule worktree and gitdir must not be identical",
		}
	}

	relToGitDir := relativeAbsPOSIXPath(cleanGitDir, childWorktree)
	relToWorktree := relativeAbsPOSIXPath(childWorktree, cleanGitDir)
	return []byte("gitdir: " + relToGitDir + "\n"), relToWorktree, nil
}

func encodeModuleLeafRFC3986(s string, escapeUpper bool) string {
	const hexDigits = "0123456789abcdef"
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		unreserved := (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~' ||
			(!escapeUpper && c >= 'A' && c <= 'Z')
		if unreserved {
			sb.WriteByte(c)
			continue
		}
		sb.WriteByte('%')
		sb.WriteByte(hexDigits[c>>4])
		sb.WriteByte(hexDigits[c&0x0f])
	}
	return sb.String()
}

func normalizeModuleRelPath(p string) (string, bool) {
	if p == "" || strings.IndexByte(p, 0) >= 0 || strings.HasPrefix(p, "/") {
		return "", false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return p, true
}

func isStrictComponentAncestor(ancestor, descendant string, caseFold bool) bool {
	if len(descendant) <= len(ancestor)+1 {
		return false
	}
	if descendant[len(ancestor)] != '/' {
		return false
	}
	prefix := descendant[:len(ancestor)]
	if caseFold {
		return equalFoldASCII(prefix, ancestor)
	}
	return prefix == ancestor
}

func isValidSingleModuleLeaf(leaf string) bool {
	return leaf != "" &&
		leaf != "." &&
		leaf != ".." &&
		strings.IndexByte(leaf, '/') < 0 &&
		strings.IndexByte(leaf, 0) < 0
}

func hasDifferentlyCasedSibling(cand string, siblings []string) bool {
	for _, sib := range siblings {
		if sib != cand && equalFoldASCII(sib, cand) {
			return true
		}
	}
	return false
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca := a[i]
		cb := b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func isValidAbsPOSIXPath(p string) bool {
	return strings.HasPrefix(p, "/") && strings.IndexByte(p, 0) < 0
}

func splitCleanAbsPOSIX(cleanPath string) []string {
	if cleanPath == "/" {
		return nil
	}
	return strings.Split(cleanPath[1:], "/")
}

func relativeAbsPOSIXPath(target, base string) string {
	targetSegs := splitCleanAbsPOSIX(target)
	baseSegs := splitCleanAbsPOSIX(base)

	common := 0
	for common < len(targetSegs) && common < len(baseSegs) && targetSegs[common] == baseSegs[common] {
		common++
	}

	upCount := len(baseSegs) - common
	downSegs := targetSegs[common:]
	if upCount == 0 && len(downSegs) == 0 {
		return "./"
	}
	prefix := strings.Repeat("../", upCount)
	if len(downSegs) == 0 {
		return prefix
	}
	return prefix + strings.Join(downSegs, "/")
}
