package host

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/fsio"
)

// CandidateRepo describes a repository candidate found during directory discovery
// or opened on behalf of a caller who did not choose its exact location.
type CandidateRepo struct {
	// Path is the candidate path reported in [*UntrustedError] when refused.
	Path string
	// GitDir is the discovered repository directory (such as /repo/.git or /bare.git).
	GitDir string
	// WorktreeRoot is the discovered worktree root directory (empty for bare repositories).
	WorktreeRoot string
	// GitFile is the path of the .git pointer file when GitDir was reached via a gitfile.
	GitFile string
	// StartingDir is the directory from which discovery started (used to resolve safe.directory = ".").
	StartingDir string
	// IsBare reports whether the candidate is a bare repository (no worktree).
	IsBare bool
	// InPlaceDiscovery reports whether the candidate was discovered in-place
	// without an explicit GIT_DIR override (subject to safe.bareRepository).
	InPlaceDiscovery bool
}

// TrustChecker decides whether a discovered [CandidateRepo] may be opened and
// have its local configuration honoured.
type TrustChecker interface {
	CheckTrust(ctx context.Context, cand CandidateRepo) error
}

// TrustCheckerFunc adapts a function to [TrustChecker].
type TrustCheckerFunc func(ctx context.Context, cand CandidateRepo) error

// CheckTrust implements [TrustChecker].
func (f TrustCheckerFunc) CheckTrust(ctx context.Context, cand CandidateRepo) error {
	if ctx == nil {
		panic("host: nil context.Context in CheckTrust is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return &UntrustedError{
			Path:   candidateDisplayPath(cand),
			Reason: "no repository trust checker configured",
		}
	}
	return f(ctx, cand)
}

// TrustAll returns a [TrustChecker] that accepts all repository candidates.
func TrustAll() TrustChecker {
	return TrustCheckerFunc(func(ctx context.Context, _ CandidateRepo) error {
		if ctx == nil {
			panic("host: nil context.Context in CheckTrust is misuse")
		}
		return ctx.Err()
	})
}

// CheckDiscoveryTrust consults checker only when exactLocationChosenByCaller is
// false. When exactLocationChosenByCaller is true, discovery trust checking is
// skipped.
func CheckDiscoveryTrust(
	ctx context.Context,
	exactLocationChosenByCaller bool,
	cand CandidateRepo,
	checker TrustChecker,
) error {
	if ctx == nil {
		panic("host: nil context.Context in CheckDiscoveryTrust is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if exactLocationChosenByCaller {
		return nil
	}
	if checker == nil {
		return &UntrustedError{
			Path:   candidateDisplayPath(cand),
			Reason: "no repository trust checker configured",
		}
	}
	return checker.CheckTrust(ctx, cand)
}

// OwnershipTrustOptions configures [LikeGitOwnershipTrust].
type OwnershipTrustOptions struct {
	Environment   Environment
	ProtectedView *config.View
}

// DefaultOwnershipTrustOptions returns zero-value [OwnershipTrustOptions].
func DefaultOwnershipTrustOptions() OwnershipTrustOptions {
	return OwnershipTrustOptions{}
}

// LikeGitOwnershipTrust returns a [TrustChecker] implementing Git's
// protected `safe.bareRepository` (`all` / `explicit`), directory ownership
// (`EffectiveUID`, root `SUDO_UID`, `GIT_TEST_ASSUME_DIFFERENT_OWNER`), and
// protected `safe.directory` exception list rules.
func LikeGitOwnershipTrust(opts OwnershipTrustOptions) TrustChecker {
	var protView *config.View
	if opts.ProtectedView != nil {
		pv := opts.ProtectedView.ProtectedView()
		protView = &pv
	}
	return TrustCheckerFunc(func(ctx context.Context, cand CandidateRepo) error {
		if ctx == nil {
			panic("host: nil context.Context in CheckTrust is misuse")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		displayPath := candidateDisplayPath(cand)

		// 1. Apply protected safe.bareRepository to an in-place bare discovery before
		// ownership checking.
		if cand.IsBare && cand.InPlaceDiscovery {
			barePolicy, err := resolveSafeBareRepository(protView)
			if err != nil {
				return err
			}
			if barePolicy == "explicit" && !isImplicitBareRepoAllowed(cand.GitDir) {
				return &UntrustedError{
					Path:   displayPath,
					Reason: "bare repository disallowed by safe.bareRepository=explicit",
				}
			}
		}

		// 2. Check ownership of WorktreeRoot, GitDir, and GitFile.
		if owned, err := isCandidateOwnedByUser(opts.Environment, cand); err != nil {
			return err
		} else if owned {
			return nil
		}

		// 3. Evaluate protected safe.directory exception list in source order.
		repoIdentityPath := cand.WorktreeRoot
		if repoIdentityPath == "" {
			repoIdentityPath = cand.GitDir
		}
		canonRepoPath, ok, err := canonicalizeExistingOrCleanPath(ctx, opts.Environment, repoIdentityPath, true)
		if err != nil {
			return err
		}
		if !ok {
			return &UntrustedError{
				Path:   displayPath,
				Reason: "dubious ownership and repository path could not be canonicalized",
			}
		}
		startDir := cand.StartingDir
		if startDir == "" {
			startDir = opts.Environment.WorkingDir()
		}
		allowed, err := matchSafeDirectoryExceptions(ctx, protView, opts.Environment, canonRepoPath, startDir)
		if err != nil {
			return err
		}
		if !allowed {
			return &UntrustedError{
				Path:   displayPath,
				Reason: "detected dubious ownership in repository",
			}
		}
		return nil
	})
}

func candidateDisplayPath(cand CandidateRepo) string {
	if cand.Path != "" {
		return cand.Path
	}
	if cand.WorktreeRoot != "" {
		return cand.WorktreeRoot
	}
	if cand.GitFile != "" {
		return cand.GitFile
	}
	return cand.GitDir
}

func resolveSafeBareRepository(protView *config.View) (string, error) {
	if protView == nil {
		return "all", nil
	}
	key := config.MustNewKey("safe", "", "bareRepository")
	entries, _, err := config.LookupAllEffective(*protView, key, config.SelectAllValues())
	if err != nil {
		return "", err
	}
	policy := "all"
	for _, entry := range entries {
		if entry.Valueless {
			return "", &config.ConversionError{
				Key:       entry.Key,
				Type:      "safe.bareRepository",
				Valueless: true,
				Origin:    entry.Origin,
				Detail:    "safe.bareRepository is a valueless boolean; expected 'all' or 'explicit'",
			}
		}
		switch entry.Value {
		case "all", "explicit":
			policy = entry.Value
		default:
			return "", &config.ConversionError{
				Key:    entry.Key,
				Type:   "safe.bareRepository",
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("invalid safe.bareRepository value %q (want 'all' or 'explicit')", entry.Value),
			}
		}
	}
	return policy, nil
}

func isImplicitBareRepoAllowed(gitDir string) bool {
	slashPath := filepath.ToSlash(filepath.Clean(gitDir))
	if slashPath == ".git" || strings.HasSuffix(slashPath, "/.git") {
		return true
	}
	if strings.Contains(slashPath, "/.git/worktrees/") || strings.Contains(slashPath, "/.git/modules/") {
		return true
	}
	return false
}

func isCandidateOwnedByUser(env Environment, cand CandidateRepo) (bool, error) {
	if rawAssume, ok := env.LookupEnv("GIT_TEST_ASSUME_DIFFERENT_OWNER"); ok {
		b, err := parseEnvBool("GIT_TEST_ASSUME_DIFFERENT_OWNER", rawAssume)
		if err != nil {
			return false, err
		}
		if b {
			return false, nil
		}
	}
	euid, hasUID := env.EffectiveUID()
	if !hasUID {
		if env.pathOwnedByUser == nil {
			return false, nil
		}
		for _, p := range []string{cand.GitFile, cand.WorktreeRoot, cand.GitDir} {
			if p == "" {
				continue
			}
			ok, err := env.pathOwnedByUser(env, p)
			if err != nil || !ok {
				return false, err
			}
		}
		return true, nil
	}
	sudoUID, hasSudoUID := env.SudoUID()

	checkPath := func(p string) (bool, error) {
		if p == "" {
			return true, nil
		}
		if env.fileOwnerUID == nil {
			return false, nil
		}
		uid, ok, err := env.fileOwnerUID(p)
		if err != nil || !ok {
			return false, err
		}
		if uid == euid {
			return true, nil
		}
		if euid == 0 && hasSudoUID && uid == sudoUID {
			return true, nil
		}
		return false, nil
	}

	for _, p := range []string{cand.GitFile, cand.WorktreeRoot, cand.GitDir} {
		ok, err := checkPath(p)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

func matchSafeDirectoryExceptions(
	ctx context.Context,
	protView *config.View,
	env Environment,
	canonRepoPath string,
	startingDir string,
) (bool, error) {
	if protView == nil {
		return false, nil
	}
	key := config.MustNewKey("safe", "", "directory")
	entries, _, err := config.LookupAllEffective(*protView, key, config.SelectAllValues())
	if err != nil {
		return false, err
	}
	pathCtx := env.PathContext()
	isSafe := false
	for _, entry := range entries {
		if entry.Valueless || entry.Value == "" {
			isSafe = false
			continue
		}
		if entry.Value == "*" {
			isSafe = true
			continue
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		expanded, ok, pErr := entry.Path(ctx, pathCtx)
		if pErr != nil {
			return false, pErr
		}
		if !ok || expanded == "" {
			continue
		}
		if expanded == "." {
			if startingDir == "" {
				continue
			}
			canonStart, cOK, cErr := canonicalizeExistingOrCleanPath(ctx, env, startingDir, true)
			if cErr != nil {
				return false, cErr
			}
			if cOK && canonStart == canonRepoPath {
				isSafe = true
			}
			continue
		}
		slashExpanded := filepath.ToSlash(expanded)
		if !filepath.IsAbs(expanded) && !strings.HasPrefix(slashExpanded, "/") {
			// Other relative paths add no exception.
			continue
		}
		if strings.HasSuffix(slashExpanded, "/*") {
			prefixRaw := strings.TrimSuffix(expanded, "/*")
			prefixRaw = strings.TrimSuffix(prefixRaw, `\*`)
			if prefixRaw == "" {
				prefixRaw = "/"
			} else if len(prefixRaw) == 2 && prefixRaw[1] == ':' {
				prefixRaw += `\`
			}
			canonPrefix, cOK, cErr := canonicalizeSafeDirPrefix(ctx, env, prefixRaw)
			if cErr != nil {
				return false, cErr
			}
			if !cOK {
				continue
			}
			if fsio.IsStrictSlashDescendant(canonRepoPath, canonPrefix) ||
				(strings.HasSuffix(canonPrefix, "/") && canonRepoPath == canonPrefix) {
				isSafe = true
			}
			continue
		}
		canonAllowed, cOK, cErr := canonicalizeExistingOrCleanPath(ctx, env, expanded, true)
		if cErr != nil {
			return false, cErr
		}
		if !cOK {
			continue
		}
		if canonAllowed == canonRepoPath {
			isSafe = true
		}
	}
	return isSafe, nil
}

func isPathAbsOrSlashRooted(p string) bool {
	return filepath.IsAbs(p) || strings.HasPrefix(filepath.ToSlash(p), "/")
}

func cleanAbsSlash(env Environment, p string) (string, bool) {
	if isPathAbsOrSlashRooted(p) {
		return filepath.ToSlash(filepath.Clean(p)), true
	}
	if wd := env.WorkingDir(); wd != "" && isPathAbsOrSlashRooted(wd) {
		return filepath.ToSlash(filepath.Clean(filepath.Join(wd, p))), true
	}
	return "", false
}

func isContextTermination(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func canonicalizeExistingOrCleanPath(ctx context.Context, env Environment, p string, allowMissingLeaf bool) (string, bool, error) {
	if strings.TrimSpace(p) == "" {
		return "", false, nil
	}
	if env.evalSymlinks != nil {
		real, err := env.evalSymlinks(ctx, p)
		if err != nil {
			if isContextTermination(err) {
				return "", false, err
			}
		} else if real != "" {
			if abs, ok := cleanAbsSlash(env, real); ok {
				return abs, true, nil
			}
			return filepath.ToSlash(filepath.Clean(real)), true, nil
		}
	}
	if isPathAbsOrSlashRooted(p) {
		if env.evalSymlinks == nil && (env.lstat == nil || env.readlink == nil) {
			return filepath.ToSlash(filepath.Clean(p)), true, nil
		}
		resolved, ok, err := resolveAncestorSymlinksSlash(ctx, env, p, allowMissingLeaf)
		if err != nil {
			return "", false, err
		}
		return resolved, ok, nil
	}
	return "", false, nil
}

func canonicalizeSafeDirPrefix(ctx context.Context, env Environment, p string) (string, bool, error) {
	return canonicalizeExistingOrCleanPath(ctx, env, p, false)
}

func resolveAncestorSymlinksSlash(ctx context.Context, env Environment, p string, allowMissingLeaf bool) (string, bool, error) {
	policy := fsio.MissingDisallowed
	if allowMissingLeaf {
		policy = fsio.MissingLeafAllowed
	}
	var evalFn func(context.Context, string) (string, error)
	if env.evalSymlinks != nil {
		evalFn = func(c context.Context, target string) (string, error) {
			ep, err := env.evalSymlinks(c, target)
			if err != nil || ep == "" {
				return ep, err
			}
			if abs, ok := cleanAbsSlash(env, ep); ok {
				return filepath.FromSlash(abs), nil
			}
			return filepath.Clean(ep), nil
		}
	}
	resolved, ok, err := fsio.ResolveAncestorSymlinks(ctx, p, policy, fsio.SymlinkResolver{
		EvalSymlinks: evalFn,
		Lstat:        env.lstat,
		Readlink:     env.readlink,
	})
	if err != nil || !ok {
		return "", false, err
	}
	return filepath.ToSlash(resolved), true, nil
}
