package config

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/pattern"
)

// MaxIncludeDepth is the maximum number of nested include edges permitted below
// a top-level configuration source.
const MaxIncludeDepth = 10

// IncludeLoadResult is the outcome returned by an IncludeLoader for a single
// include directive.
type IncludeLoadResult struct {
	// Raw holds the unparsed configuration file bytes when Permitted and Found
	// are both true.
	Raw []byte
	// Entries holds pre-parsed configuration entries when Raw is nil and
	// Permitted and Found are both true.
	Entries []Entry
	// ResolvedPath is the resolved target path when available.
	ResolvedPath string
	// Permitted reports whether the target path is authorized by the active
	// include boundary policy.
	Permitted bool
	// Found reports whether a permitted target file exists.
	Found bool
}

// IncludeLoader resolves, authorizes, and reads included configuration files.
type IncludeLoader interface {
	LoadInclude(ctx context.Context, from Origin, requestedPath, targetPath string) (IncludeLoadResult, error)
}

// IncludeLoaderFunc adapts a function to the IncludeLoader interface.
type IncludeLoaderFunc func(ctx context.Context, from Origin, requestedPath, targetPath string) (IncludeLoadResult, error)

// LoadInclude implements IncludeLoader.
func (f IncludeLoaderFunc) LoadInclude(ctx context.Context, from Origin, requestedPath, targetPath string) (IncludeLoadResult, error) {
	if ctx == nil {
		panic("config: nil context.Context in LoadInclude is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return IncludeLoadResult{}, err
		}
		return IncludeLoadResult{
			ResolvedPath: targetPath,
			Permitted:    false,
			Found:        false,
		}, nil
	}
	return f(ctx, from, requestedPath, targetPath)
}

// ConditionParams supplies per-directive context from ExpandIncludes to a
// ConditionEvaluator.
type ConditionParams struct {
	// Origin is the origin of the includeIf directive being evaluated.
	Origin Origin
	// InRemoteURLScan is true when ExpandIncludes is performing the two-pass URL
	// candidate scan for hasconfig:remote.*.url:.
	InRemoteURLScan bool
	// ProtectedEvaluation is true when evaluating an includeIf condition for
	// protected configuration settings.
	ProtectedEvaluation bool
	// RemoteURLs returns all candidate remote.<name>.url values collected across
	// the configuration sources. Calling RemoteURLs triggers the lazy two-pass
	// URL scan if it has not yet run.
	RemoteURLs func() ([]string, error)
}

// ConditionEvaluator evaluates the <condition> subsection of an
// includeIf.<condition>.path directive.
type ConditionEvaluator interface {
	EvaluateCondition(ctx context.Context, condition string, params ConditionParams) (bool, error)
}

// ConditionEvaluatorFunc adapts a function to the ConditionEvaluator interface.
type ConditionEvaluatorFunc func(ctx context.Context, condition string, params ConditionParams) (bool, error)

// EvaluateCondition implements ConditionEvaluator.
func (f ConditionEvaluatorFunc) EvaluateCondition(ctx context.Context, condition string, params ConditionParams) (bool, error) {
	if ctx == nil {
		panic("config: nil context.Context in EvaluateCondition is misuse")
	}
	if f == nil {
		return false, ctx.Err()
	}
	return f(ctx, condition, params)
}

// StandardConditionContext supplies the explicit repository and host
// path facts needed to evaluate Git's built-in includeIf
// conditions (gitdir:, gitdir/i:, worktree:, worktree/i:, onbranch:, and
// hasconfig:remote.*.url:) without reading ambient state.
type StandardConditionContext struct {
	// PathContext supplies Home, UserHome, and Prefix for expanding ~/ and
	// %(prefix)/ in condition patterns.
	PathContext PathContext
	// RealHomeDir is the symlink-resolved canonical path of PathContext.Home.
	// When non-empty, ~/ in gitdir: and worktree: condition patterns expands
	// using RealHomeDir (canonicalizing the home directory); otherwise
	// PathContext.Home is used.
	RealHomeDir string
	// GitDir is the absolute path to the selected repository directory
	// (never the .git pointer file). Empty when no repository context is supplied.
	GitDir string
	// CanonicalGitDir is the symlink-resolved canonical path of GitDir.
	// When empty and GitDir is non-empty, GitDir is used.
	CanonicalGitDir string
	// WorktreeDir is the absolute path to the selected worktree root, or empty
	// when there is no worktree (e.g., bare repository or protected evaluation).
	WorktreeDir string
	// CanonicalWorktreeDir is the symlink-resolved canonical path of WorktreeDir.
	// When empty and WorktreeDir is non-empty, WorktreeDir is used.
	CanonicalWorktreeDir string
	// ResolveFileRealDir returns the symlink-resolved canonical directory
	// (without trailing slash, except "/" for root) of an including config file
	// path for `./` relative condition patterns. When nil, the directory prefix
	// of Origin.Name is used.
	ResolveFileRealDir func(filePath string) (string, error)
	// HeadBranch returns the short branch name when HEAD is a symbolic
	// reference pointing under refs/heads/ (with "refs/heads/" stripped),
	// including unborn branches, or ("", false) when HEAD is detached,
	// unreadable, or absent.
	HeadBranch func() (string, bool)
	// CompileGlob compiles wildmatch patterns for condition matching.
	CompileGlob pattern.GlobCompiler
	// Custom allows callers to register additional condition keyword evaluators
	// keyed by prefix before ':' (for example, "custom" for "custom:arg").
	Custom map[string]ConditionEvaluator
}

// StandardConditions returns a ConditionEvaluator implementing Git's built-in
// includeIf conditions (gitdir:, gitdir/i:, worktree:, worktree/i:, onbranch:,
// hasconfig:remote.*.url:) plus any custom condition evaluators in
// stdCtx.Custom. Unknown conditions evaluate to false without error.
func StandardConditions(stdCtx StandardConditionContext) ConditionEvaluator {
	return ConditionEvaluatorFunc(func(ctx context.Context, condition string, params ConditionParams) (bool, error) {
		if ctx == nil {
			panic("config: nil context.Context in EvaluateCondition is misuse")
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if rest, ok := strings.CutPrefix(condition, "gitdir:"); ok {
			if params.ProtectedEvaluation {
				return false, nil
			}
			return evalPathCondition(stdCtx, params.Origin, stdCtx.GitDir, stdCtx.CanonicalGitDir, rest, false)
		}
		if rest, ok := strings.CutPrefix(condition, "gitdir/i:"); ok {
			if params.ProtectedEvaluation {
				return false, nil
			}
			return evalPathCondition(stdCtx, params.Origin, stdCtx.GitDir, stdCtx.CanonicalGitDir, rest, true)
		}
		if rest, ok := strings.CutPrefix(condition, "worktree:"); ok {
			if params.ProtectedEvaluation {
				return false, nil
			}
			return evalPathCondition(stdCtx, params.Origin, stdCtx.WorktreeDir, stdCtx.CanonicalWorktreeDir, rest, false)
		}
		if rest, ok := strings.CutPrefix(condition, "worktree/i:"); ok {
			if params.ProtectedEvaluation {
				return false, nil
			}
			return evalPathCondition(stdCtx, params.Origin, stdCtx.WorktreeDir, stdCtx.CanonicalWorktreeDir, rest, true)
		}
		if rest, ok := strings.CutPrefix(condition, "onbranch:"); ok {
			if params.ProtectedEvaluation {
				return false, nil
			}
			return evalBranchCondition(stdCtx, rest)
		}
		if rest, ok := strings.CutPrefix(condition, "hasconfig:remote.*.url:"); ok {
			return evalRemoteURLCondition(stdCtx, rest, params)
		}
		if len(stdCtx.Custom) > 0 {
			if colonIdx := strings.IndexByte(condition, ':'); colonIdx > 0 {
				if customEval, ok := stdCtx.Custom[condition[:colonIdx]]; ok && customEval != nil {
					return customEval.EvaluateCondition(ctx, condition, params)
				}
			}
		}
		return false, nil
	})
}

func isPathSep(c byte) bool {
	return c == '/' || c == '\\'
}

func hasWindowsDrivePrefix(p string) bool {
	return len(p) >= 2 &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) &&
		p[1] == ':'
}

func isRootedConfigPath(p string) bool {
	if len(p) > 0 && isPathSep(p[0]) {
		return true
	}
	return hasWindowsDrivePrefix(p) && len(p) >= 3 && isPathSep(p[2])
}

func lastPathSepIndex(p string) int {
	return max(strings.LastIndexByte(p, '/'), strings.LastIndexByte(p, '\\'))
}

func evalPathCondition(stdCtx StandardConditionContext, from Origin, targetAbs, targetCanon, rawPat string, icase bool) (bool, error) {
	if (targetAbs == "" && targetCanon == "") || stdCtx.CompileGlob == nil {
		return false, nil
	}
	targetAbs = strings.ReplaceAll(targetAbs, "\\", "/")
	targetCanon = strings.ReplaceAll(targetCanon, "\\", "/")
	if targetCanon == "" {
		targetCanon = targetAbs
	}
	if targetAbs == "" {
		targetAbs = targetCanon
	}

	pat, prefixLen, err := prepareIncludeConditionPattern(stdCtx, from, rawPat)
	if err != nil {
		return false, err
	}

	matcher, err := stdCtx.CompileGlob.CompileGlob(pat[prefixLen:], pattern.GlobOptions{
		Pathname: true,
		CaseFold: icase,
	})
	if err != nil {
		return false, err
	}
	if matcher == nil {
		return false, nil
	}

	if matchPathWithPrefix(matcher, pat[:prefixLen], targetCanon, icase) {
		return true, nil
	}
	if targetAbs != targetCanon && matchPathWithPrefix(matcher, pat[:prefixLen], targetAbs, icase) {
		return true, nil
	}
	return false, nil
}

func prepareIncludeConditionPattern(stdCtx StandardConditionContext, from Origin, rawPat string) (string, int, error) {
	pat := rawPat
	condPathCtx := stdCtx.PathContext
	if stdCtx.RealHomeDir != "" {
		condPathCtx.Home = opt.Of(strings.ReplaceAll(stdCtx.RealHomeDir, "\\", "/"))
	} else if home, ok := condPathCtx.Home.Get(); ok && strings.ContainsRune(home, '\\') {
		condPathCtx.Home = opt.Of(strings.ReplaceAll(home, "\\", "/"))
	}
	if pfx, ok := condPathCtx.Prefix.Get(); ok && strings.ContainsRune(pfx, '\\') {
		condPathCtx.Prefix = opt.Of(strings.ReplaceAll(pfx, "\\", "/"))
	}
	if origUserHome := condPathCtx.UserHome; origUserHome != nil {
		condPathCtx.UserHome = func(user string) (string, bool) {
			h, ok := origUserHome(user)
			if !ok {
				return "", false
			}
			return strings.ReplaceAll(h, "\\", "/"), true
		}
	}
	if expanded, err := ExpandPath(pat, condPathCtx); err == nil {
		pat = expanded
	}
	if (hasWindowsDrivePrefix(pat) && len(pat) >= 3 && pat[2] == '\\') ||
		strings.HasPrefix(pat, `\\`) ||
		(len(pat) >= 2 && pat[0] == '.' && pat[1] == '\\') {
		pat = strings.ReplaceAll(pat, "\\", "/")
	}

	prefixLen := 0
	if len(pat) >= 2 && pat[0] == '.' && pat[1] == '/' {
		if from.Kind != OriginKindFile || from.Name == "" {
			return "", 0, &IncludeError{
				Origin: from,
				Target: rawPat,
				Detail: "relative config include conditionals must come from files",
			}
		}
		var dir string
		if stdCtx.ResolveFileRealDir != nil {
			var err error
			dir, err = stdCtx.ResolveFileRealDir(from.Name)
			if err != nil {
				return "", 0, &StorageFailureError{
					Path:   from.Name,
					Origin: from,
					Op:     "realpath",
					Err:    err,
				}
			}
			dir = strings.ReplaceAll(dir, "\\", "/")
		} else {
			if sep := lastPathSepIndex(from.Name); sep >= 0 {
				if sep == 0 {
					dir = "/"
				} else if sep == 2 && hasWindowsDrivePrefix(from.Name) {
					dir = strings.ReplaceAll(from.Name[:3], "\\", "/")
				} else {
					dir = strings.ReplaceAll(from.Name[:sep], "\\", "/")
				}
			} else {
				dir = "."
			}
		}
		switch {
		case dir == "/":
			pat = "/" + pat[2:]
			prefixLen = 1
		case len(dir) == 3 && hasWindowsDrivePrefix(dir) && dir[2] == '/':
			pat = dir + pat[2:]
			prefixLen = 3
		default:
			dir = strings.TrimRight(dir, "/")
			pat = dir + "/" + pat[2:]
			prefixLen = len(dir) + 1
		}
	} else if !isRootedConfigPath(pat) {
		pat = "**/" + pat
	}

	if strings.HasSuffix(pat, "/") {
		pat += "**"
	}
	return pat, prefixLen, nil
}

func matchPathWithPrefix(matcher pattern.Matcher, literalPrefix, text string, icase bool) bool {
	if len(text) < len(literalPrefix) {
		return false
	}
	if len(literalPrefix) > 0 {
		if icase {
			if !equalFoldASCII(text[:len(literalPrefix)], literalPrefix) {
				return false
			}
		} else if text[:len(literalPrefix)] != literalPrefix {
			return false
		}
	}
	return matcher.Match(text[len(literalPrefix):])
}

func evalBranchCondition(stdCtx StandardConditionContext, rawPat string) (bool, error) {
	if stdCtx.HeadBranch == nil || stdCtx.CompileGlob == nil {
		return false, nil
	}
	branch, ok := stdCtx.HeadBranch()
	if !ok || branch == "" {
		return false, nil
	}
	pat := rawPat
	if strings.HasSuffix(pat, "/") {
		pat += "**"
	}
	matcher, err := stdCtx.CompileGlob.CompileGlob(pat, pattern.GlobOptions{Pathname: true})
	if err != nil {
		return false, err
	}
	if matcher == nil {
		return false, nil
	}
	return matcher.Match(branch), nil
}

func evalRemoteURLCondition(stdCtx StandardConditionContext, rawGlob string, params ConditionParams) (bool, error) {
	if params.InRemoteURLScan {
		return true, nil
	}
	if params.RemoteURLs == nil || stdCtx.CompileGlob == nil {
		return false, nil
	}
	urls, err := params.RemoteURLs()
	if err != nil {
		return false, err
	}
	if len(urls) == 0 {
		return false, nil
	}
	matcher, err := stdCtx.CompileGlob.CompileGlob(rawGlob, pattern.GlobOptions{Pathname: true})
	if err != nil {
		return false, err
	}
	if matcher == nil {
		return false, nil
	}
	for _, u := range urls {
		if matcher.Match(u) {
			return true, nil
		}
	}
	return false, nil
}

// ExpandIncludes expands include.path and includeIf.<condition>.path directives
// across sources in scope order, returning the expanded entries and any skip
// records encountered.
func ExpandIncludes(
	ctx context.Context,
	sources []Source,
	loader IncludeLoader,
	cond ConditionEvaluator,
	pathCtx PathContext,
) ([]Entry, []SkipRecord, error) {
	if ctx == nil {
		panic("config: nil context.Context in ExpandIncludes is misuse")
	}
	res, err := expandIncludesWithProtected(ctx, sources, loader, cond, pathCtx)
	return res.entries, res.skips, err
}

// ExpandView constructs a View by ordering sources by scope and expanding
// include.path and includeIf.<condition>.path directives while also computing
// the isolated protected-evaluation slice for ProtectedView.
func ExpandView(
	ctx context.Context,
	sources []Source,
	loader IncludeLoader,
	cond ConditionEvaluator,
	pathCtx PathContext,
) (View, error) {
	if ctx == nil {
		panic("config: nil context.Context in ExpandView is misuse")
	}
	res, err := expandIncludesWithProtected(ctx, sources, loader, cond, pathCtx)
	if err != nil {
		return NewExpandedView(nil, res.skips, nil, res.protectedSkips, true), err
	}
	return NewExpandedView(res.entries, res.skips, res.protectedEntries, res.protectedSkips, true), nil
}

type expandIncludesResult struct {
	entries          []Entry
	skips            []SkipRecord
	protectedEntries []Entry
	protectedSkips   []SkipRecord
}

func expandIncludesWithProtected(
	ctx context.Context,
	sources []Source,
	loader IncludeLoader,
	cond ConditionEvaluator,
	pathCtx PathContext,
) (expandIncludesResult, error) {
	if err := ctx.Err(); err != nil {
		return expandIncludesResult{}, err
	}

	ordered := orderSourcesByScope(sources)

	parsedTop := make([][]Entry, len(ordered))
	var parsedProtectedTop [][]Entry
	for i, src := range ordered {
		if err := ctx.Err(); err != nil {
			return expandIncludesResult{}, err
		}
		entries, err := resolveSourceEntries(src)
		if err != nil {
			return expandIncludesResult{}, err
		}
		parsedTop[i] = entries
		if src.Origin.Scope.IsProtectedScope() {
			parsedProtectedTop = append(parsedProtectedTop, entries)
		}
	}

	var (
		remoteURLsDone     bool
		remoteURLs         []string
		remoteURLsErr      error
		protRemoteURLsDone bool
		protRemoteURLs     []string
		protRemoteURLsErr  error
	)

	getRemoteURLs := func() ([]string, error) {
		if remoteURLsDone {
			return remoteURLs, remoteURLsErr
		}
		remoteURLsDone = true
		remoteURLs, remoteURLsErr = scanRemoteURLCandidates(ctx, parsedTop, loader, cond, pathCtx, false)
		return remoteURLs, remoteURLsErr
	}

	getProtectedRemoteURLs := func() ([]string, error) {
		if protRemoteURLsDone {
			return protRemoteURLs, protRemoteURLsErr
		}
		protRemoteURLsDone = true
		protRemoteURLs, protRemoteURLsErr = scanRemoteURLCandidates(ctx, parsedProtectedTop, loader, cond, pathCtx, true)
		return protRemoteURLs, protRemoteURLsErr
	}

	var res expandIncludesResult

	var expandEntryList func(entries []Entry, depth int, inFull, inProtected bool) error
	expandEntryList = func(entries []Entry, depth int, inFull, inProtected bool) error {
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if inFull {
				res.entries = append(res.entries, entry)
			}
			if inProtected {
				res.protectedEntries = append(res.protectedEntries, entry)
			}

			var fullActive, protActive bool
			var isInclude bool
			if inFull {
				var err error
				isInclude, fullActive, err = classifyIncludeDirective(ctx, entry, cond, ConditionParams{
					Origin:              entry.Origin,
					InRemoteURLScan:     false,
					ProtectedEvaluation: false,
					RemoteURLs:          getRemoteURLs,
				})
				if err != nil {
					return err
				}
			}
			if inProtected {
				inc, active, err := classifyIncludeDirective(ctx, entry, cond, ConditionParams{
					Origin:              entry.Origin,
					InRemoteURLScan:     false,
					ProtectedEvaluation: true,
					RemoteURLs:          getProtectedRemoteURLs,
				})
				if err != nil {
					return err
				}
				isInclude = isInclude || inc
				protActive = active
			}
			if !isInclude || (!fullActive && !protActive) {
				continue
			}

			incEntries, skip, hasSkip, err := loadAndParseInclude(ctx, entry, depth, loader, pathCtx)
			if err != nil {
				return err
			}
			if hasSkip {
				if fullActive {
					res.skips = append(res.skips, skip)
				}
				if protActive {
					res.protectedSkips = append(res.protectedSkips, skip)
				}
				continue
			}
			if err := expandEntryList(incEntries, depth+1, fullActive, protActive); err != nil {
				return err
			}
		}
		return nil
	}

	for i, entries := range parsedTop {
		isProt := ordered[i].Origin.Scope.IsProtectedScope()
		if err := expandEntryList(entries, 0, true, isProt); err != nil {
			return res, err
		}
	}

	return res, nil
}

func scanRemoteURLCandidates(
	ctx context.Context,
	parsedTop [][]Entry,
	loader IncludeLoader,
	cond ConditionEvaluator,
	pathCtx PathContext,
	protectedEvaluation bool,
) ([]string, error) {
	var urls []string

	var scanEntries func(entries []Entry, depth int, insideIncludeIf bool) error
	scanEntries = func(entries []Entry, depth int, insideIncludeIf bool) error {
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.Key.Section() == "remote" && entry.Key.HasSubsection() && entry.Key.Subsection() != "" && entry.Key.Name() == "url" {
				if insideIncludeIf {
					return &IncludeError{
						Origin: entry.Origin,
						Target: entry.Origin.Name,
						Detail: "remote URLs cannot be configured in file directly or indirectly included by includeIf.hasconfig:remote.*.url",
					}
				}
				if !entry.Valueless {
					urls = append(urls, entry.Value)
				}
			}

			isInclude, active, err := classifyIncludeDirective(ctx, entry, cond, ConditionParams{
				Origin:              entry.Origin,
				InRemoteURLScan:     true,
				ProtectedEvaluation: protectedEvaluation,
			})
			if err != nil {
				return err
			}
			if !isInclude || !active {
				continue
			}

			nextInsideIncludeIf := insideIncludeIf || (entry.Key.Section() == "includeif")
			incEntries, _, hasSkip, err := loadAndParseInclude(ctx, entry, depth, loader, pathCtx)
			if err != nil {
				return err
			}
			if hasSkip {
				continue
			}
			if err := scanEntries(incEntries, depth+1, nextInsideIncludeIf); err != nil {
				return err
			}
		}
		return nil
	}

	for _, entries := range parsedTop {
		if err := scanEntries(entries, 0, false); err != nil {
			return nil, err
		}
	}
	return urls, nil
}

func classifyIncludeDirective(
	ctx context.Context,
	entry Entry,
	cond ConditionEvaluator,
	params ConditionParams,
) (isInclude bool, active bool, err error) {
	if entry.Key.Section() == "include" && !entry.Key.HasSubsection() && entry.Key.Name() == "path" {
		return true, true, nil
	}
	if entry.Key.Section() == "includeif" && entry.Key.HasSubsection() && entry.Key.Subsection() != "" && entry.Key.Name() == "path" {
		if cond == nil {
			return true, false, nil
		}
		matched, err := cond.EvaluateCondition(ctx, entry.Key.Subsection(), params)
		if err != nil {
			return true, false, err
		}
		return true, matched, nil
	}
	return false, false, nil
}

func loadAndParseInclude(
	ctx context.Context,
	entry Entry,
	depth int,
	loader IncludeLoader,
	pathCtx PathContext,
) ([]Entry, SkipRecord, bool, error) {
	if entry.Valueless {
		return nil, SkipRecord{}, false, &IncludeError{
			Origin: entry.Origin,
			Detail: fmt.Sprintf("%s requires a value", entry.Key.String()),
		}
	}

	expanded, err := ExpandPath(entry.Value, pathCtx)
	if err != nil {
		return nil, SkipRecord{}, false, &IncludeError{
			Origin: entry.Origin,
			Target: entry.Value,
			Detail: err.Error(),
			Err:    err,
		}
	}

	targetPath := expanded
	if !isRootedConfigPath(expanded) {
		if entry.Origin.Kind != OriginKindFile || entry.Origin.Name == "" {
			return nil, SkipRecord{}, false, &IncludeError{
				Origin: entry.Origin,
				Target: entry.Value,
				Detail: "relative config includes must come from files",
			}
		}
		if sep := lastPathSepIndex(entry.Origin.Name); sep >= 0 {
			targetPath = entry.Origin.Name[:sep+1] + expanded
		}
	}

	if loader == nil {
		return nil, SkipRecord{
			Origin:        entry.Origin,
			RequestedPath: entry.Value,
			ResolvedPath:  targetPath,
			Reason:        SkipNotPermitted,
		}, true, nil
	}

	res, err := loader.LoadInclude(ctx, entry.Origin, entry.Value, targetPath)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, ErrInvalidConfig) || errors.Is(err, ErrStorageFailure) {
			return nil, SkipRecord{}, false, err
		}
		return nil, SkipRecord{}, false, &StorageFailureError{
			Path:   targetPath,
			Origin: entry.Origin,
			Op:     "read include",
			Err:    err,
		}
	}

	resolvedPath := res.ResolvedPath
	if resolvedPath == "" {
		resolvedPath = targetPath
	}
	if !res.Permitted {
		return nil, SkipRecord{
			Origin:        entry.Origin,
			RequestedPath: entry.Value,
			ResolvedPath:  resolvedPath,
			Reason:        SkipNotPermitted,
		}, true, nil
	}
	if !res.Found {
		return nil, SkipRecord{
			Origin:        entry.Origin,
			RequestedPath: entry.Value,
			ResolvedPath:  resolvedPath,
			Reason:        SkipMissing,
		}, true, nil
	}

	if depth+1 > MaxIncludeDepth {
		return nil, SkipRecord{}, false, &IncludeError{
			Origin: entry.Origin,
			Target: targetPath,
			Depth:  depth + 1,
			Detail: fmt.Sprintf("exceeded maximum include depth (%d) while including %s from %s",
				MaxIncludeDepth, targetPath, entry.Origin.Name),
		}
	}

	incOrigin := Origin{
		Scope: entry.Origin.Scope,
		Kind:  OriginKindFile,
		Name:  targetPath,
	}
	if res.Raw != nil {
		parsed, err := Parse(res.Raw, incOrigin)
		if err != nil {
			return nil, SkipRecord{}, false, err
		}
		return parsed.Entries, SkipRecord{}, false, nil
	}
	entries := slices.Clone(res.Entries)
	for i := range entries {
		k, err := entries[i].Key.Validate()
		if err != nil {
			return nil, SkipRecord{}, false, err
		}
		if !entries[i].Valueless && strings.IndexByte(entries[i].Value, 0) >= 0 {
			return nil, SkipRecord{}, false, &InvalidEditError{Reason: "included entry value contains NUL byte"}
		}
		entries[i].Key = k
		entries[i].Origin.Scope = entry.Origin.Scope
		if entries[i].Origin.Kind == OriginKindUnknown {
			entries[i].Origin.Kind = OriginKindFile
		}
		if entries[i].Origin.Name == "" {
			entries[i].Origin.Name = targetPath
		}
	}
	return entries, SkipRecord{}, false, nil
}
