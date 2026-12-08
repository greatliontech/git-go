package testoracle

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// SourceRepoEnvOverride allows developer provisioning to acquire the pinned
	// commit from a local mirror or alternate upstream URL without relaxing the
	// commit or runtime pin (REQ-conformance-bootstrap).
	SourceRepoEnvOverride = "GIT_REF_REPO"

	manifestFileName = ".manifest.sha256"
)

// ProvisionOptions configures developer-time source and oracle build
// provisioning under .ref/.
type ProvisionOptions struct {
	Pin              *GitPinSpec
	LookupEnv        func(string) (string, bool)
	BootstrapGitPath string
	MakePath         string
	ProbeLibc        LibcProbeFunc
	Jobs             int
}

func (o ProvisionOptions) normalized() (GitPinSpec, func(string) (string, bool), LibcProbeFunc, int) {
	pin := DefaultGitPin()
	if o.Pin != nil {
		pin = *o.Pin
	}
	lookup := o.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	probe := o.ProbeLibc
	if probe == nil {
		probe = ProbeLoadedLibc
	}
	jobs := o.Jobs
	if jobs <= 0 {
		jobs = max(runtime.NumCPU(), 1)
	}
	return pin, lookup, probe, jobs
}

// ProvisionSource ensures `<repoRoot>/.ref/git` holds an unmodified SHA-1
// checkout at pin.Commit. Existing clean checkouts are validated and reused
// without fetching; modified or mismatched checkouts are refused rather than
// reset in place (REQ-conformance-bootstrap).
func ProvisionSource(ctx context.Context, repoRoot string, opts ProvisionOptions) (string, error) {
	pin, lookup, _, _ := opts.normalized()
	if repoRoot == "" {
		return "", &RefusedError{
			Pin:    formatPinSummary(pin),
			Reason: "repository root is required for source provisioning",
		}
	}
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", err
	}
	unlock, err := acquireProvisionLock(ctx, absRoot)
	if err != nil {
		return "", err
	}
	defer unlock()

	return provisionSourceLocked(ctx, absRoot, pin, lookup, opts.BootstrapGitPath)
}

// ProvisionGit prepares or validates the native Git oracle for repoRoot:
//   - When GITGO_ORACLE_GIT is set in LookupEnv, it checks that explicit binary
//     against pin and returns or refuses with no fallback and without fetching
//     or building under .ref/ (REQ-conformance-bootstrap).
//   - Otherwise, under an exclusive .ref/.provision.lock, it validates and
//     reuses an existing complete `.ref/git-oracle/<generation>` directory
//     (refusing tampered generations rather than rebuilding in place), or builds
//     out-of-tree from `.ref/git` and publishes the generation atomically.
func ProvisionGit(ctx context.Context, repoRoot string, opts ProvisionOptions) (*AdmittedGit, error) {
	pin, lookup, probe, jobs := opts.normalized()
	if _, hasOverride := lookup(EnvOverrideVar); hasOverride {
		return AdmitGitBinary(ctx, lookup, repoRoot, pin, probe)
	}
	if repoRoot == "" {
		return nil, &RefusedError{
			Pin:    formatPinSummary(pin),
			Reason: "repository root is required for managed oracle provisioning",
		}
	}
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, err
	}
	unlock, err := acquireProvisionLock(ctx, absRoot)
	if err != nil {
		return nil, err
	}
	defer unlock()

	genDir := ManagedGenerationDir(absRoot, pin)
	gitBin := ManagedGitBinaryPath(absRoot, pin)

	st, statErr := os.Lstat(genDir)
	if statErr == nil {
		if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
			return nil, &RefusedError{
				Binary: gitBin,
				Found:  st.Mode().String(),
				Pin:    formatPinSummary(pin),
				Reason: "cached oracle generation path is not a plain directory",
			}
		}
		if err := verifyGenerationManifest(genDir); err != nil {
			return nil, &RefusedError{
				Binary: gitBin,
				Found:  err.Error(),
				Pin:    formatPinSummary(pin),
				Reason: "cached oracle generation failed integrity check (remove generation directory explicitly to rebuild)",
				Cause:  err,
			}
		}
		return CheckGitBinary(ctx, gitBin, pin, probe)
	}
	if !errors.Is(statErr, fs.ErrNotExist) {
		return nil, statErr
	}

	gitSrcDir, err := provisionSourceLocked(ctx, absRoot, pin, lookup, opts.BootstrapGitPath)
	if err != nil {
		return nil, err
	}
	hostGit, err := resolveBuildTool(opts.BootstrapGitPath, "git", "/usr/bin/git", "/bin/git")
	if err != nil {
		return nil, &RefusedError{
			Pin:    formatPinSummary(pin),
			Reason: "bootstrap git tool unavailable for source archive extraction",
			Cause:  err,
		}
	}
	makeBin, err := resolveBuildTool(opts.MakePath, "make", "/usr/bin/make", "/bin/make")
	if err != nil {
		return nil, &RefusedError{
			Pin:    formatPinSummary(pin),
			Reason: "make build tool unavailable for oracle compilation",
			Cause:  err,
		}
	}

	oracleParent := filepath.Join(absRoot, ".ref", "git-oracle")
	if err := os.MkdirAll(oracleParent, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", oracleParent, err)
	}

	buildDir, err := os.MkdirTemp("", "gitgo-oracle-srcbuild-*")
	if err != nil {
		return nil, fmt.Errorf("create temp build dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(buildDir) }()

	stageParent, err := os.MkdirTemp(oracleParent, ".stage-*")
	if err != nil {
		return nil, fmt.Errorf("create staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageParent) }()

	if err := extractGitArchive(ctx, hostGit, gitSrcDir, pin.Commit, buildDir); err != nil {
		return nil, fmt.Errorf("extract pinned source archive: %w", err)
	}

	makeArgs := make([]string, 0, 7+len(pin.MakeArgs))
	makeArgs = append(makeArgs,
		"-C", buildDir,
		fmt.Sprintf("-j%d", jobs),
		"prefix=/git-oracle",
		"DESTDIR="+stageParent,
		"GIT_VERSION="+pin.Version,
		"GIT_BUILT_FROM_COMMIT="+pin.Commit,
	)
	makeArgs = append(makeArgs, pin.MakeArgs...)
	makeArgs = append(makeArgs, "install")

	makeCmd := exec.CommandContext(ctx, makeBin, makeArgs...)
	makeCmd.Dir = buildDir
	makeCmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + buildDir,
		"LC_ALL=C",
		"TZ=UTC",
	}
	if out, err := makeCmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("build pinned Git %s (%s): %w\n%s",
			pin.Version, pin.Commit, err, bytes.TrimSpace(out))
	}

	stageInstall := filepath.Join(stageParent, "git-oracle")
	stageBin := filepath.Join(stageInstall, "bin", "git")
	if _, err := CheckGitBinary(ctx, stageBin, pin, probe); err != nil {
		return nil, err
	}
	if err := writeGenerationManifest(stageInstall); err != nil {
		return nil, fmt.Errorf("write generation manifest: %w", err)
	}
	if err := verifyGenerationManifest(stageInstall); err != nil {
		return nil, fmt.Errorf("verify staged generation manifest: %w", err)
	}
	if err := os.Rename(stageInstall, genDir); err != nil {
		return nil, fmt.Errorf("publish oracle generation %s: %w", genDir, err)
	}
	return CheckGitBinary(ctx, gitBin, pin, probe)
}

func tryFlockExclusive(rawConn syscall.RawConn) (bool, error) {
	var flockErr error
	if ctrlErr := rawConn.Control(func(fd uintptr) {
		flockErr = unix.Flock(int(fd), unix.LOCK_EX|unix.LOCK_NB)
	}); ctrlErr != nil {
		return false, ctrlErr
	}
	if flockErr == nil {
		return true, nil
	}
	if errors.Is(flockErr, unix.EWOULDBLOCK) || errors.Is(flockErr, unix.EAGAIN) || errors.Is(flockErr, unix.EINTR) {
		return false, nil
	}
	return false, flockErr
}

func acquireProvisionLock(ctx context.Context, repoRoot string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	refDir := filepath.Join(repoRoot, ".ref")
	if st, err := os.Lstat(refDir); err == nil {
		if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
			return nil, &RefusedError{
				Binary: refDir,
				Found:  st.Mode().String(),
				Reason: ".ref must be a plain directory, not a symlink or file",
			}
		}
	}
	if err := os.MkdirAll(refDir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", refDir, err)
	}
	lockPath := filepath.Join(refDir, ".provision.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, &RefusedError{
				Binary: lockPath,
				Reason: ".ref/.provision.lock must not be a symlink",
				Cause:  err,
			}
		}
		return nil, fmt.Errorf("open provision lock %s: %w", lockPath, err)
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("syscall conn for %s: %w", lockPath, err)
	}

	backoff := time.Millisecond
	const maxBackoff = 50 * time.Millisecond
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		locked, flockErr := tryFlockExclusive(rawConn)
		if flockErr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("flock %s: %w", lockPath, flockErr)
		}
		if locked {
			break
		}
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return nil, err
		}
		if timer == nil {
			timer = time.NewTimer(backoff)
		} else {
			timer.Reset(backoff)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
		if backoff < maxBackoff {
			backoff = min(backoff*2, maxBackoff)
		}
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			_ = rawConn.Control(func(fd uintptr) {
				_ = unix.Flock(int(fd), unix.LOCK_UN)
			})
			_ = f.Close()
		})
	}, nil
}

func normalizeRepoSource(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("empty repository source")
	}
	if strings.Contains(s, "://") {
		return s, nil
	}
	if colon := strings.IndexByte(s, ':'); colon > 0 {
		slash := strings.IndexByte(s, '/')
		if slash < 0 || colon < slash {
			return s, nil
		}
	}
	return filepath.Abs(s)
}

func provisionSourceLocked(ctx context.Context, repoRoot string, pin GitPinSpec, lookup func(string) (string, bool), bootstrapGit string) (string, error) {
	gitSrcDir := filepath.Join(repoRoot, ".ref", "git")
	hostGit, err := resolveBuildTool(bootstrapGit, "git", "/usr/bin/git", "/bin/git")
	if err != nil {
		return "", &RefusedError{
			Pin:    formatPinSummary(pin),
			Reason: "bootstrap git tool unavailable for .ref/git source checkout",
			Cause:  err,
		}
	}

	_, statErr := os.Lstat(gitSrcDir)
	if statErr == nil {
		if err := validateSourceCheckout(ctx, hostGit, gitSrcDir, pin); err != nil {
			return "", err
		}
		return gitSrcDir, nil
	}
	if !errors.Is(statErr, fs.ErrNotExist) {
		return "", statErr
	}

	repoURL := pin.AcquisitionRepo
	if lookup != nil {
		if overrideURL, ok := lookup(SourceRepoEnvOverride); ok && strings.TrimSpace(overrideURL) != "" {
			normalized, normErr := normalizeRepoSource(overrideURL)
			if normErr != nil {
				return "", normErr
			}
			repoURL = normalized
		}
	}

	refParent := filepath.Join(repoRoot, ".ref")
	stageDir, err := os.MkdirTemp(refParent, ".git-src-stage-*")
	if err != nil {
		return "", fmt.Errorf("create source staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	tmpEnvDir, err := os.MkdirTemp("", "gitgo-bootstrap-env-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmpEnvDir) }()

	runBootstrap := func(args ...string) error {
		cmd := exec.CommandContext(ctx, hostGit, args...)
		cmd.Dir = tmpEnvDir
		cmd.Env = bootstrapGitEnv(tmpEnvDir)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			return fmt.Errorf("git %v: %w (%s)", args, runErr, bytes.TrimSpace(out))
		}
		return nil
	}

	if err := runBootstrap("init", "-q", "--template=", "--object-format=sha1", "--", stageDir); err != nil {
		return "", err
	}
	stageGitDir := filepath.Join(stageDir, ".git")
	if err := runBootstrap(
		"--git-dir="+stageGitDir,
		"-c", "core.hooksPath=/dev/null",
		"-c", "submodule.recurse=false",
		"fetch", "-q", "--depth", "1", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head",
		"--", repoURL, pin.Commit,
	); err != nil {
		return "", err
	}
	if err := runBootstrap(
		"--git-dir="+stageGitDir,
		"--work-tree="+stageDir,
		"-c", "core.autocrlf=false",
		"-c", "core.eol=lf",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.attributesFile=/dev/null",
		"-c", "core.excludesFile=/dev/null",
		"-c", "submodule.recurse=false",
		"checkout", "-q", "--force", "--detach", pin.Commit, "--",
	); err != nil {
		return "", err
	}
	if err := validateSourceCheckout(ctx, hostGit, stageDir, pin); err != nil {
		return "", err
	}
	if err := os.Rename(stageDir, gitSrcDir); err != nil {
		return "", fmt.Errorf("publish .ref/git checkout: %w", err)
	}
	return gitSrcDir, nil
}

func validateSourceCheckout(ctx context.Context, hostGit, gitSrcDir string, pin GitPinSpec) error {
	pinSummary := formatPinSummary(pin)
	st, err := os.Lstat(gitSrcDir)
	if err != nil {
		return err
	}
	if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
		return &RefusedError{
			Binary: gitSrcDir,
			Found:  st.Mode().String(),
			Pin:    pinSummary,
			Reason: ".ref/git is not a plain directory",
		}
	}
	dotGit := filepath.Join(gitSrcDir, ".git")
	gitSt, err := os.Lstat(dotGit)
	if err != nil || gitSt.Mode()&fs.ModeSymlink != 0 || !gitSt.IsDir() {
		found := "missing or non-directory .git"
		if err == nil {
			found = gitSt.Mode().String()
		}
		return &RefusedError{
			Binary: gitSrcDir,
			Found:  found,
			Pin:    pinSummary,
			Reason: ".ref/git/.git is missing or not a plain directory (remove .ref/git explicitly to reprovision)",
			Cause:  err,
		}
	}

	tmpEnvDir, err := os.MkdirTemp("", "gitgo-srcvalidate-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpEnvDir) }()

	query := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, hostGit, args...)
		cmd.Dir = tmpEnvDir
		cmd.Env = bootstrapGitEnv(tmpEnvDir)
		out, qErr := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), qErr
	}

	if isBare, err := query("--git-dir="+dotGit, "rev-parse", "--is-bare-repository"); err != nil || isBare != "false" {
		return &RefusedError{
			Binary: gitSrcDir,
			Found:  fmt.Sprintf("is-bare=%q", isBare),
			Pin:    pinSummary,
			Reason: ".ref/git is corrupted or bare (remove .ref/git explicitly to reprovision)",
			Cause:  err,
		}
	}
	if objFmt, err := query("--git-dir="+dotGit, "rev-parse", "--show-object-format"); err != nil || objFmt != "sha1" {
		return &RefusedError{
			Binary: gitSrcDir,
			Found:  fmt.Sprintf("object-format=%q", objFmt),
			Pin:    pinSummary,
			Reason: ".ref/git has unexpected object format (remove .ref/git explicitly to reprovision)",
			Cause:  err,
		}
	}
	headCommit, err := query("--git-dir="+dotGit, "rev-parse", "--verify", "HEAD")
	if err != nil || headCommit != pin.Commit {
		return &RefusedError{
			Binary: gitSrcDir,
			Found:  fmt.Sprintf("HEAD=%q", headCommit),
			Pin:    pinSummary,
			Reason: ".ref/git HEAD does not match pinned commit (refusing to reset in place)",
			Cause:  err,
		}
	}
	statusOut, err := query(
		"--git-dir="+dotGit,
		"--work-tree="+gitSrcDir,
		"-c", "core.autocrlf=false",
		"-c", "core.eol=lf",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.attributesFile=/dev/null",
		"-c", "core.excludesFile=/dev/null",
		"-c", "submodule.recurse=false",
		"status", "--porcelain", "--ignored",
	)
	if err != nil || statusOut != "" {
		return &RefusedError{
			Binary: gitSrcDir,
			Found:  statusOut,
			Pin:    pinSummary,
			Reason: ".ref/git working tree has local modifications or untracked files (refusing to reset in place)",
			Cause:  err,
		}
	}
	return nil
}

func bootstrapGitEnv(tmpDir string) []string {
	return []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + tmpDir,
		"XDG_CONFIG_HOME=" + tmpDir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_DEFAULT_HASH=sha1",
		"GIT_DEFAULT_REF_FORMAT=files",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
		"TZ=UTC",
	}
}

func resolveBuildTool(override, lookupName string, candidates ...string) (string, error) {
	if override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", err
		}
		st, err := os.Stat(abs)
		if err != nil {
			return "", err
		}
		if !isExecutableRegular(abs, st) {
			return "", fmt.Errorf("%s is not an executable regular file", abs)
		}
		return abs, nil
	}
	for _, cand := range candidates {
		st, err := os.Stat(cand)
		if err == nil && isExecutableRegular(cand, st) {
			return cand, nil
		}
	}
	found, err := exec.LookPath(lookupName)
	if err != nil {
		return "", err
	}
	absFound, err := filepath.Abs(found)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(absFound)
	if err != nil || !isExecutableRegular(absFound, st) {
		return "", fmt.Errorf("%s is not an executable regular file", absFound)
	}
	return absFound, nil
}

func extractGitArchive(ctx context.Context, hostGit, gitSrcDir, commit, destDir string) error {
	tmpEnvDir, err := os.MkdirTemp("", "gitgo-archive-env-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpEnvDir) }()

	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, hostGit,
		"--git-dir="+filepath.Join(gitSrcDir, ".git"),
		"archive", "--format=tar", commit,
	)
	cmd.Dir = tmpEnvDir
	cmd.Env = bootstrapGitEnv(tmpEnvDir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	extractErr := extractTarStream(stdout, destDir)
	if extractErr != nil {
		cancel()
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if extractErr != nil {
		return extractErr
	}
	if waitErr != nil {
		return fmt.Errorf("git archive %s: %w (%s)", commit, waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

type tarEntryKind uint8

const (
	tarEntryDir tarEntryKind = iota + 1
	tarEntryReg
	tarEntrySymlink
)

type pendingSymlink struct {
	relSlash  string
	linkSlash string
}

func extractTarStream(r io.Reader, destDir string) error {
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(absDest)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	seen := make(map[string]tarEntryKind)
	var symlinks []pendingSymlink

	recordAncestorsAsDirs := func(relSlash string) error {
		for dir := path.Dir(relSlash); dir != "." && dir != ""; dir = path.Dir(dir) {
			if prev, exists := seen[dir]; exists && prev != tarEntryDir {
				return fmt.Errorf("tar entry %q traverses non-directory %q", relSlash, dir)
			}
			seen[dir] = tarEntryDir
		}
		return nil
	}

	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeXGlobalHeader, tar.TypeXHeader:
			continue
		}
		if strings.IndexByte(hdr.Name, 0) >= 0 {
			return fmt.Errorf("unsafe NUL byte in tar entry %q", hdr.Name)
		}
		trimmed := strings.TrimPrefix(hdr.Name, "./")
		if strings.HasPrefix(trimmed, "/") {
			return fmt.Errorf("unsafe absolute tar entry path %q", hdr.Name)
		}
		cleanRel := path.Clean(trimmed)
		if cleanRel == "." || cleanRel == "" {
			if hdr.Typeflag == tar.TypeDir {
				continue
			}
			return fmt.Errorf("invalid root tar entry %q", hdr.Name)
		}
		if strings.HasPrefix(cleanRel, "/") || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") {
			return fmt.Errorf("unsafe tar entry path %q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if prev, exists := seen[cleanRel]; exists && prev != tarEntryDir {
				return fmt.Errorf("conflicting tar directory entry %q", hdr.Name)
			}
			if err := recordAncestorsAsDirs(cleanRel); err != nil {
				return err
			}
			seen[cleanRel] = tarEntryDir
			if err := root.MkdirAll(filepath.FromSlash(cleanRel), 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if _, exists := seen[cleanRel]; exists {
				return fmt.Errorf("duplicate tar entry %q", hdr.Name)
			}
			if err := recordAncestorsAsDirs(cleanRel); err != nil {
				return err
			}
			seen[cleanRel] = tarEntryReg
			if parent := path.Dir(cleanRel); parent != "." && parent != "" {
				if err := root.MkdirAll(filepath.FromSlash(parent), 0o755); err != nil {
					return err
				}
			}
			perm := fs.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				perm = 0o755
			}
			f, err := root.OpenFile(filepath.FromSlash(cleanRel), os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if hdr.Linkname == "" || strings.IndexByte(hdr.Linkname, 0) >= 0 {
				return fmt.Errorf("invalid symlink target %q in %q", hdr.Linkname, hdr.Name)
			}
			if strings.HasPrefix(hdr.Linkname, "/") || filepath.IsAbs(hdr.Linkname) {
				return fmt.Errorf("unsafe absolute symlink target %q in %q", hdr.Linkname, hdr.Name)
			}
			if _, exists := seen[cleanRel]; exists {
				return fmt.Errorf("duplicate tar symlink entry %q", hdr.Name)
			}
			if err := recordAncestorsAsDirs(cleanRel); err != nil {
				return err
			}
			seen[cleanRel] = tarEntrySymlink
			symlinks = append(symlinks, pendingSymlink{
				relSlash:  cleanRel,
				linkSlash: filepath.ToSlash(hdr.Linkname),
			})
		default:
			return fmt.Errorf("unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
	}

	// Verify that no entry's ancestor path was later declared as a non-directory,
	// and that every symlink (including chained symlinks) stays confined within
	// the archive root before creating any symlinks on disk.
	for entryPath := range seen {
		for dir := path.Dir(entryPath); dir != "." && dir != ""; dir = path.Dir(dir) {
			if seen[dir] != tarEntryDir {
				return fmt.Errorf("tar entry %q has non-directory ancestor %q", entryPath, dir)
			}
		}
	}
	symlinkMap := make(map[string]string, len(symlinks))
	for _, s := range symlinks {
		symlinkMap[s.relSlash] = s.linkSlash
	}
	for _, s := range symlinks {
		if err := verifyArchiveSymlinkTarget(s.relSlash, s.linkSlash, symlinkMap); err != nil {
			return err
		}
	}
	for _, s := range symlinks {
		if parent := path.Dir(s.relSlash); parent != "." && parent != "" {
			if err := root.MkdirAll(filepath.FromSlash(parent), 0o755); err != nil {
				return err
			}
		}
		if err := root.Symlink(filepath.FromSlash(s.linkSlash), filepath.FromSlash(s.relSlash)); err != nil {
			return err
		}
	}
	return nil
}

func verifyArchiveSymlinkTarget(srcRelSlash, linkSlash string, symlinks map[string]string) error {
	const maxSymlinkHops = 40
	var queue []string
	if parent := path.Dir(srcRelSlash); parent != "." && parent != "" {
		queue = append(queue, strings.Split(parent, "/")...)
	}
	queue = append(queue, strings.Split(linkSlash, "/")...)

	var stack []string
	hops := 0
	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return fmt.Errorf("symlink %q -> %q escapes archive root", srcRelSlash, linkSlash)
			}
			stack = stack[:len(stack)-1]
		default:
			stack = append(stack, comp)
			cand := strings.Join(stack, "/")
			if nextTarget, isSym := symlinks[cand]; isSym {
				hops++
				if hops > maxSymlinkHops {
					return fmt.Errorf("symlink %q -> %q exceeds maximum symlink depth", srcRelSlash, linkSlash)
				}
				if strings.HasPrefix(nextTarget, "/") || filepath.IsAbs(nextTarget) {
					return fmt.Errorf("chained symlink %q -> %q has absolute target", cand, nextTarget)
				}
				stack = stack[:len(stack)-1]
				nextParts := strings.Split(nextTarget, "/")
				expanded := make([]string, 0, len(nextParts)+len(queue))
				expanded = append(expanded, nextParts...)
				expanded = append(expanded, queue...)
				queue = expanded
			}
		}
	}
	return nil
}

type inodeKey struct {
	dev uint64
	ino uint64
}

func computeGenerationManifest(genDir string) ([]byte, error) {
	var records []string
	inodeHashes := make(map[inodeKey]string)
	err := filepath.WalkDir(genDir, func(cur string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if cur == genDir {
			return nil
		}
		rel, err := filepath.Rel(genDir, cur)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == manifestFileName {
			return nil
		}
		info, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		mode := info.Mode()
		switch {
		case mode.IsDir():
			records = append(records, fmt.Sprintf("D %s", relSlash))
		case mode&fs.ModeSymlink != 0:
			target, err := os.Readlink(cur)
			if err != nil {
				return err
			}
			sum := sha256.Sum256([]byte(target))
			records = append(records, fmt.Sprintf("L %s %s", hex.EncodeToString(sum[:]), relSlash))
		case mode.IsRegular():
			var sumHex string
			var cacheKey inodeKey
			var cacheable bool
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
				cacheKey = inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
				cacheable = true
				sumHex = inodeHashes[cacheKey]
			}
			if sumHex == "" {
				f, err := os.Open(cur)
				if err != nil {
					return err
				}
				h := sha256.New()
				_, copyErr := io.Copy(h, f)
				_ = f.Close()
				if copyErr != nil {
					return copyErr
				}
				sumHex = hex.EncodeToString(h.Sum(nil))
				if cacheable {
					inodeHashes[cacheKey] = sumHex
				}
			}
			perm := strconv.FormatUint(uint64(mode.Perm()&0o111), 8)
			records = append(records, fmt.Sprintf("F %s %s %s", sumHex, perm, relSlash))
		default:
			return fmt.Errorf("unexpected file mode %s at %s", mode, relSlash)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(records)
	var buf bytes.Buffer
	for _, rec := range records {
		buf.WriteString(rec)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func writeGenerationManifest(genDir string) error {
	manifestBytes, err := computeGenerationManifest(genDir)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(genDir, manifestFileName), manifestBytes, 0o444)
}

func verifyGenerationManifest(genDir string) error {
	manifestPath := filepath.Join(genDir, manifestFileName)
	st, err := os.Lstat(manifestPath)
	if err != nil {
		return fmt.Errorf("stat %s: %w", manifestFileName, err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file (%s)", manifestFileName, st.Mode())
	}
	recorded, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", manifestFileName, err)
	}
	actual, err := computeGenerationManifest(genDir)
	if err != nil {
		return err
	}
	if !bytes.Equal(recorded, actual) {
		return errors.New("generation contents differ from recorded SHA-256 manifest")
	}
	return nil
}
