// Package testoracle provides the pinned native Git conformance oracle
// admission check, closed execution environment, and reproducible source/build
// provisioning required by docs/specs/contracts/conformance.md.
package testoracle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// EnvOverrideVar names the environment variable that supplies an explicit
// absolute native Git oracle executable path (checked against DefaultGitPin
// with no fallback when set).
const EnvOverrideVar = "GITGO_ORACLE_GIT"

// GitPinSpec holds the single authoritative native Git oracle pin
// (REQ-conformance-pin-one-place): version, full upstream commit, acquisition
// repository, deterministic Makefile build arguments, required runtime
// --build-options lines, compressor, and loaded libc.
type GitPinSpec struct {
	Version            string
	Tag                string
	Commit             string
	AcquisitionRepo    string
	MakeArgs           []string
	Compressor         string
	RequiredBuildLines []string
	Libc               string
}

// DefaultGitPin returns a fresh copy of the repository's single authoritative
// Git oracle pin.
func DefaultGitPin() GitPinSpec {
	return GitPinSpec{
		Version:         "2.56.0",
		Tag:             "v2.56.0",
		Commit:          "a018953688f1b10bddf91bff8747068f5f4746a4",
		AcquisitionRepo: "https://github.com/git/git.git",
		MakeArgs: []string{
			"RUNTIME_PREFIX=YesPlease",
			"NO_CURL=YesPlease",
			"NO_OPENSSL=YesPlease",
			"NO_GETTEXT=YesPlease",
			"NO_TCLTK=YesPlease",
			"NO_PYTHON=YesPlease",
			"NO_PERL=YesPlease",
			"NO_EXPAT=YesPlease",
		},
		Compressor: "zlib: 1.3.2",
		RequiredBuildLines: []string{
			"sizeof-long: 8",
			"sizeof-size_t: 8",
			"shell-path: /bin/sh",
			"SHA-1: SHA1_DC",
			"SHA-256: SHA256_BLK",
			"default-ref-format: files",
			"default-hash: sha1",
		},
		Libc: "glibc 2.44",
	}
}

// LFSPinSpec holds the single authoritative Git LFS oracle pin
// (REQ-conformance-pin-one-place).
type LFSPinSpec struct {
	Version       string
	VersionPrefix string
}

// DefaultLFSPin returns the repository's single authoritative Git LFS oracle
// pin.
func DefaultLFSPin() LFSPinSpec {
	return LFSPinSpec{
		Version:       "3.8.0",
		VersionPrefix: "git-lfs/3.8.0",
	}
}

// GenerationID returns the deterministic cache generation directory name for p.
// Any change to the version, commit, build arguments, compressor, required
// feature lines, or libc produces a distinct generation directory so previously
// published generations remain intact (REQ-conformance-bootstrap).
func (p GitPinSpec) GenerationID() string {
	h := sha256.New()
	writeField := func(k, v string) {
		_, _ = fmt.Fprintf(h, "%s=%s\x00", k, v)
	}
	writeField("version", p.Version)
	writeField("commit", p.Commit)
	writeField("compressor", p.Compressor)
	writeField("libc", p.Libc)
	for _, arg := range p.MakeArgs {
		writeField("make", arg)
	}
	for _, line := range p.RequiredBuildLines {
		writeField("req", line)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	commitPrefix := p.Commit
	if len(commitPrefix) > 12 {
		commitPrefix = commitPrefix[:12]
	}
	return fmt.Sprintf("git-%s-%s-%s", p.Version, commitPrefix, sum[:12])
}

// ManagedGenerationDir returns the directory holding the managed build for pin
// under repoRoot.
func ManagedGenerationDir(repoRoot string, pin GitPinSpec) string {
	return filepath.Join(repoRoot, ".ref", "git-oracle", pin.GenerationID())
}

// ManagedGitBinaryPath returns the executable path inside ManagedGenerationDir.
func ManagedGitBinaryPath(repoRoot string, pin GitPinSpec) string {
	return filepath.Join(ManagedGenerationDir(repoRoot, pin), "bin", "git")
}

// ErrRefused marks a conformance refusal (missing oracle/provider or pin
// mismatch). Refusals fail the test suite non-zero rather than skipping
// (REQ-conformance-outcomes, REQ-conformance-refused-reported).
var ErrRefused = errors.New("conformance oracle refused")

// RefusedError describes why an oracle or required external provider was
// refused, reporting both what was found and the expected pin.
type RefusedError struct {
	Binary string
	Found  string
	Pin    string
	Reason string
	Cause  error
}

func (e *RefusedError) Error() string {
	var b strings.Builder
	b.WriteString("REFUSED: ")
	if e.Reason != "" {
		b.WriteString(e.Reason)
	} else {
		b.WriteString("oracle admission failed")
	}
	if e.Binary != "" {
		_, _ = fmt.Fprintf(&b, " (binary=%q)", e.Binary)
	}
	if e.Found != "" {
		_, _ = fmt.Fprintf(&b, "; found: %s", e.Found)
	}
	if e.Pin != "" {
		_, _ = fmt.Fprintf(&b, "; pin: %s", e.Pin)
	}
	if e.Cause != nil {
		_, _ = fmt.Fprintf(&b, ": %v", e.Cause)
	}
	return b.String()
}

func (e *RefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return errors.Join(ErrRefused, e.Cause)
	}
	return ErrRefused
}

func formatPinSummary(pin GitPinSpec) string {
	return fmt.Sprintf("git version %s, commit %s, %s, %s, features=%v",
		pin.Version, pin.Commit, pin.Compressor, pin.Libc, pin.RequiredBuildLines)
}

func isExecutableRegular(path string, st fs.FileInfo) bool {
	return st != nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 && unix.Access(path, unix.X_OK) == nil
}

// RepoRoot locates the git-go module root directory containing go.mod.
func RepoRoot() (string, error) {
	if _, file, _, ok := runtime.Caller(0); ok && file != "" {
		directRoot := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
		if st, err := os.Stat(filepath.Join(directRoot, "go.mod")); err == nil && st.Mode().IsRegular() {
			return directRoot, nil
		}
		if root, err := findGoModUpward(filepath.Dir(file)); err == nil {
			return root, nil
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return findGoModUpward(wd)
}

func findGoModUpward(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		st, statErr := os.Stat(filepath.Join(dir, "go.mod"))
		if statErr == nil && st.Mode().IsRegular() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found upward from %s", start)
		}
		dir = parent
	}
}

// ResolveGitBinaryPath selects the explicit oracle binary path without ever
// consulting PATH (REQ-conformance-binary-explicit). When GITGO_ORACLE_GIT is set in
// lookupEnv, that path must be an explicit absolute file path and is used
// exclusively with no fallback to the managed build (REQ-conformance-bootstrap).
func ResolveGitBinaryPath(lookupEnv func(string) (string, bool), repoRoot string, pin GitPinSpec) (path string, explicit bool, err error) {
	if lookupEnv != nil {
		if raw, ok := lookupEnv(EnvOverrideVar); ok {
			if raw == "" {
				return "", true, &RefusedError{
					Pin:    formatPinSummary(pin),
					Reason: EnvOverrideVar + " is set to an empty path",
				}
			}
			if !strings.ContainsRune(raw, filepath.Separator) {
				return "", true, &RefusedError{
					Binary: raw,
					Pin:    formatPinSummary(pin),
					Reason: EnvOverrideVar + " must name an explicit absolute file path, not a PATH search token",
				}
			}
			if !filepath.IsAbs(raw) {
				return "", true, &RefusedError{
					Binary: raw,
					Pin:    formatPinSummary(pin),
					Reason: EnvOverrideVar + " must be an absolute file path",
				}
			}
			return filepath.Clean(raw), true, nil
		}
	}
	if repoRoot == "" {
		return "", false, &RefusedError{
			Pin:    formatPinSummary(pin),
			Reason: "repository root is empty and " + EnvOverrideVar + " is unset",
		}
	}
	return ManagedGitBinaryPath(repoRoot, pin), false, nil
}

// AdmittedGit records the verified oracle binary and runtime metadata read
// during admission.
type AdmittedGit struct {
	Binary       string
	Pin          GitPinSpec
	BuildOptions []string
	LoadedLibc   string
}

// LibcProbeFunc reads the libc version string (for example "glibc 2.44") loaded
// by an executable. Passing nil to AdmitGitBinary or CheckGitBinary uses
// ProbeLoadedLibc.
type LibcProbeFunc func(ctx context.Context, binaryPath string) (string, error)

// CheckGitBinary verifies binaryPath against pin by running
// `git version --build-options` in a closed environment and reading the libc
// loaded by binaryPath.
func CheckGitBinary(ctx context.Context, binaryPath string, pin GitPinSpec, probeLibc LibcProbeFunc) (*AdmittedGit, error) {
	pinSummary := formatPinSummary(pin)
	if binaryPath == "" || !strings.ContainsRune(binaryPath, filepath.Separator) {
		return nil, &RefusedError{
			Binary: binaryPath,
			Pin:    pinSummary,
			Reason: "oracle binary must be an explicit file path",
		}
	}
	absBin, err := filepath.Abs(binaryPath)
	if err != nil {
		return nil, &RefusedError{
			Binary: binaryPath,
			Pin:    pinSummary,
			Reason: "cannot resolve oracle binary path",
			Cause:  err,
		}
	}
	st, err := os.Stat(absBin)
	if err != nil {
		reason := "oracle binary is absent; run `task ref:git:build` to provision the pinned Git oracle"
		if !errors.Is(err, fs.ErrNotExist) {
			reason = "cannot stat oracle binary"
		}
		return nil, &RefusedError{
			Binary: absBin,
			Pin:    pinSummary,
			Reason: reason,
			Cause:  err,
		}
	}
	if !isExecutableRegular(absBin, st) {
		return nil, &RefusedError{
			Binary: absBin,
			Found:  st.Mode().String(),
			Pin:    pinSummary,
			Reason: "oracle binary is not an executable regular file",
		}
	}

	tmpDir, err := os.MkdirTemp("", "gitgo-oracle-pincheck-*")
	if err != nil {
		return nil, fmt.Errorf("create pin-check temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	homeDir := filepath.Join(tmpDir, "home")
	xdgDir := filepath.Join(tmpDir, "xdg")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(xdgDir, 0o755); err != nil {
		return nil, err
	}

	var out []byte
	err = runRetryingETXTBSY(ctx, func() error {
		cmd := exec.CommandContext(ctx, absBin, "version", "--build-options")
		cmd.Dir = tmpDir
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + homeDir,
			"XDG_CONFIG_HOME=" + xdgDir,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=" + filepath.Join(tmpDir, "absent-global"),
			"GIT_CONFIG_SYSTEM=" + filepath.Join(tmpDir, "absent-system"),
			"GIT_ATTR_NOSYSTEM=1",
			"LC_ALL=C",
			"TZ=UTC",
			"GIT_TERMINAL_PROMPT=0",
		}
		var runErr error
		out, runErr = cmd.CombinedOutput()
		return runErr
	})
	trimmedOut := strings.TrimSpace(string(out))
	if err != nil {
		return nil, &RefusedError{
			Binary: absBin,
			Found:  trimmedOut,
			Pin:    pinSummary,
			Reason: "running `version --build-options` failed",
			Cause:  err,
		}
	}

	lines := splitLines(string(out))
	foundSummary := strings.Join(lines, " | ")
	wantVersionLine := "git version " + pin.Version
	if len(lines) == 0 || lines[0] != wantVersionLine {
		gotFirst := "<empty>"
		if len(lines) > 0 {
			gotFirst = lines[0]
		}
		return nil, &RefusedError{
			Binary: absBin,
			Found:  gotFirst + " (" + foundSummary + ")",
			Pin:    pinSummary,
			Reason: "oracle version mismatch",
		}
	}

	wantCommitLine := "built from commit: " + pin.Commit
	if !slices.Contains(lines, wantCommitLine) {
		return nil, &RefusedError{
			Binary: absBin,
			Found:  foundSummary,
			Pin:    pinSummary,
			Reason: "oracle source commit mismatch",
		}
	}
	if pin.Compressor != "" && !slices.Contains(lines, pin.Compressor) {
		return nil, &RefusedError{
			Binary: absBin,
			Found:  foundSummary,
			Pin:    pinSummary,
			Reason: "oracle compressor mismatch",
		}
	}
	for _, reqLine := range pin.RequiredBuildLines {
		if !slices.Contains(lines, reqLine) {
			return nil, &RefusedError{
				Binary: absBin,
				Found:  foundSummary,
				Pin:    pinSummary,
				Reason: fmt.Sprintf("oracle missing required build option %q", reqLine),
			}
		}
	}

	if probeLibc == nil {
		probeLibc = ProbeLoadedLibc
	}
	loadedLibc, err := probeLibc(ctx, absBin)
	if err != nil {
		return nil, &RefusedError{
			Binary: absBin,
			Found:  foundSummary,
			Pin:    pinSummary,
			Reason: "cannot inspect loaded libc of oracle binary",
			Cause:  err,
		}
	}
	if pin.Libc != "" && loadedLibc != pin.Libc {
		return nil, &RefusedError{
			Binary: absBin,
			Found:  fmt.Sprintf("libc=%q (%s)", loadedLibc, foundSummary),
			Pin:    pinSummary,
			Reason: "oracle loaded libc mismatch",
		}
	}

	return &AdmittedGit{
		Binary:       absBin,
		Pin:          pin,
		BuildOptions: lines,
		LoadedLibc:   loadedLibc,
	}, nil
}

// AdmitGitBinary resolves and validates the Git oracle binary under lookupEnv
// and repoRoot without fallbacks, including SHA-256 manifest verification when
// admitting a managed generation under .ref/git-oracle/.
func AdmitGitBinary(ctx context.Context, lookupEnv func(string) (string, bool), repoRoot string, pin GitPinSpec, probeLibc LibcProbeFunc) (*AdmittedGit, error) {
	binPath, explicit, err := ResolveGitBinaryPath(lookupEnv, repoRoot, pin)
	if err != nil {
		return nil, err
	}
	if !explicit {
		genDir := ManagedGenerationDir(repoRoot, pin)
		st, statErr := os.Lstat(genDir)
		if statErr == nil {
			if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
				return nil, &RefusedError{
					Binary: binPath,
					Found:  st.Mode().String(),
					Pin:    formatPinSummary(pin),
					Reason: "cached oracle generation path is not a plain directory",
				}
			}
			if mErr := verifyGenerationManifest(genDir); mErr != nil {
				return nil, &RefusedError{
					Binary: binPath,
					Found:  mErr.Error(),
					Pin:    formatPinSummary(pin),
					Reason: "cached oracle generation failed integrity check (remove generation directory explicitly to rebuild)",
					Cause:  mErr,
				}
			}
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return nil, &RefusedError{
				Binary: binPath,
				Pin:    formatPinSummary(pin),
				Reason: "cannot stat cached oracle generation",
				Cause:  statErr,
			}
		}
	}
	return CheckGitBinary(ctx, binPath, pin, probeLibc)
}

// ProbeLoadedLibc inspects the ELF dynamic loader of binaryPath and reads the
// version banner from the libc shared library it loads (for example
// "glibc 2.44").
func ProbeLoadedLibc(ctx context.Context, binaryPath string) (string, error) {
	if binaryPath == "" {
		return "", errors.New("empty binary path")
	}
	absBin, err := filepath.Abs(binaryPath)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", binaryPath, err)
	}
	interp, err := readELFInterpreter(absBin)
	if err != nil {
		return "", err
	}
	var out []byte
	err = runRetryingETXTBSY(ctx, func() error {
		cmd := exec.CommandContext(ctx, interp, "--list", absBin)
		cmd.Env = []string{"LC_ALL=C", "TZ=UTC"}
		var runErr error
		out, runErr = cmd.CombinedOutput()
		return runErr
	})
	if err != nil {
		return "", fmt.Errorf("%s --list %s: %w (%s)", interp, absBin, err, bytes.TrimSpace(out))
	}
	libcPath, err := parseLoaderLibcPath(string(out))
	if err != nil {
		return "", err
	}
	libcBytes, err := os.ReadFile(libcPath)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", libcPath, err)
	}
	return parseGlibcBanner(libcBytes)
}

func readELFInterpreter(binaryPath string) (string, error) {
	f, err := elf.Open(binaryPath)
	if err != nil {
		return "", fmt.Errorf("open ELF %s: %w", binaryPath, err)
	}
	defer func() { _ = f.Close() }()

	for _, prog := range f.Progs {
		if prog.Type != elf.PT_INTERP {
			continue
		}
		const maxInterpBytes = 4096
		raw, err := io.ReadAll(io.LimitReader(prog.Open(), maxInterpBytes+1))
		if err != nil {
			return "", fmt.Errorf("read PT_INTERP of %s: %w", binaryPath, err)
		}
		if len(raw) > maxInterpBytes {
			return "", fmt.Errorf("oversized PT_INTERP segment in %s", binaryPath)
		}
		if nul := bytes.IndexByte(raw, 0); nul >= 0 {
			raw = raw[:nul]
		}
		interp := string(raw)
		if interp == "" || !filepath.IsAbs(interp) || strings.ContainsAny(interp, "\r\n") {
			return "", fmt.Errorf("invalid PT_INTERP %q in %s", interp, binaryPath)
		}
		return interp, nil
	}
	return "", fmt.Errorf("no PT_INTERP dynamic loader segment in %s", binaryPath)
}

func parseLoaderLibcPath(listOutput string) (string, error) {
	for _, rawLine := range splitLines(listOutput) {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "libc.so.") && !strings.HasPrefix(line, "libc.musl-") {
			continue
		}
		arrow := strings.Index(line, "=>")
		if arrow < 0 {
			continue
		}
		rest := strings.TrimSpace(line[arrow+2:])
		if paren := strings.LastIndex(rest, " (0x"); paren > 0 {
			rest = strings.TrimSpace(rest[:paren])
		}
		if rest != "" && filepath.IsAbs(rest) {
			return rest, nil
		}
	}
	return "", fmt.Errorf("libc entry not found in loader output: %q", strings.TrimSpace(listOutput))
}

func parseGlibcBanner(libcBytes []byte) (string, error) {
	const prefix = "GNU C Library "
	const marker = " release version "
	search := libcBytes
	foundPrefix := false
	for {
		idx := bytes.Index(search, []byte(prefix))
		if idx < 0 {
			break
		}
		foundPrefix = true
		cand := search[idx:]
		if len(cand) > 256 {
			cand = cand[:256]
		}
		if nul := bytes.IndexByte(cand, 0); nul >= 0 {
			cand = cand[:nul]
		}
		if nl := bytes.IndexByte(cand, '\n'); nl >= 0 {
			cand = cand[:nl]
		}
		banner := string(cand)
		if m := strings.Index(banner, marker); m >= 0 {
			ver := banner[m+len(marker):]
			ver = strings.TrimRight(ver, ".\r\n\x00 ")
			if comma := strings.IndexByte(ver, ','); comma >= 0 {
				ver = strings.TrimSpace(ver[:comma])
			}
			if ver != "" {
				return "glibc " + ver, nil
			}
		}
		search = search[idx+len(prefix):]
	}
	if foundPrefix {
		return "", errors.New("GNU C Library release version marker not found in libc image")
	}
	return "", errors.New("GNU C Library version banner not found in libc image")
}

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func admitProcessOracle(
	ctx context.Context,
	lookupEnv func(string) (string, bool),
	rootFn func() (string, error),
	pin GitPinSpec,
	probeLibc LibcProbeFunc,
) (*AdmittedGit, error) {
	if lookupEnv != nil {
		if _, hasOverride := lookupEnv(EnvOverrideVar); hasOverride {
			return AdmitGitBinary(ctx, lookupEnv, "", pin, probeLibc)
		}
	}
	root, err := rootFn()
	if err != nil {
		return nil, &RefusedError{
			Pin:    formatPinSummary(pin),
			Reason: "cannot locate module root for managed Git oracle",
			Cause:  err,
		}
	}
	return AdmitGitBinary(ctx, lookupEnv, root, pin, probeLibc)
}

var (
	processOracleOnce     sync.Once
	processOracleAdmitted *AdmittedGit
	processOracleErr      error
)

// RequireGit admits the pinned Git oracle once per test process and fails tb
// with a REFUSED report (never skipping) when the oracle is absent or does not
// match DefaultGitPin (REQ-conformance-pin-check, REQ-conformance-outcomes,
// REQ-conformance-refused-reported).
func RequireGit(tb testing.TB) *AdmittedGit {
	tb.Helper()
	processOracleOnce.Do(func() {
		processOracleAdmitted, processOracleErr = admitProcessOracle(
			context.Background(),
			os.LookupEnv,
			RepoRoot,
			DefaultGitPin(),
			ProbeLoadedLibc,
		)
	})
	if processOracleErr != nil {
		tb.Fatalf("%v", processOracleErr)
	}
	return processOracleAdmitted
}

// RequireTool resolves an explicit external tool from fixed absolute candidate
// paths (never searching the caller's PATH) and fails tb as REFUSED if absent
// (REQ-conformance-provider-suite, REQ-conformance-refused-reported).
func RequireTool(tb testing.TB, name string, absCandidates ...string) string {
	tb.Helper()
	if path, err := resolveRequiredTool(name, absCandidates...); err == nil {
		return path
	} else {
		tb.Fatalf("%v", err)
		return ""
	}
}

func resolveRequiredTool(name string, absCandidates ...string) (string, error) {
	for _, cand := range absCandidates {
		if !filepath.IsAbs(cand) {
			continue
		}
		st, err := os.Stat(cand)
		if err == nil && isExecutableRegular(cand, st) {
			return cand, nil
		}
	}
	return "", &RefusedError{
		Reason: fmt.Sprintf("required external tool %q not found at explicit paths %v", name, absCandidates),
	}
}

// StepIdentity holds deterministic author and committer environment values for
// an oracle run (REQ-conformance-env-identity).
type StepIdentity struct {
	AuthorName     string
	AuthorEmail    string
	AuthorDate     string
	CommitterName  string
	CommitterEmail string
	CommitterDate  string
}

// DefaultStepIdentity returns deterministic default identities and timestamps
// for oracle steps that do not specify custom values.
func DefaultStepIdentity() StepIdentity {
	return StepIdentity{
		AuthorName:     "GitGo Oracle",
		AuthorEmail:    "oracle@example.com",
		AuthorDate:     "1700000000 +0000",
		CommitterName:  "GitGo Oracle",
		CommitterEmail: "oracle@example.com",
		CommitterDate:  "1700000000 +0000",
	}
}

// Harness executes the admitted Git oracle inside a closed, deterministic
// environment built from empty (REQ-conformance-env-closed through REQ-conformance-env-hooks).
type Harness struct {
	tb       testing.TB
	admitted *AdmittedGit
	homeDir  string
	xdgDir   string
	hooksDir string
	noGlobal string
	noSystem string
	editor   string
	locale   string
	clockNow string
	identity StepIdentity
	configs  []configKV
	extraEnv map[string]string
}

type configKV struct {
	key   string
	value string
}

// canonicalGitConfigKey normalizes a Git configuration key per Git's
// section/subsection/variable case-sensitivity rules: section (before the first
// '.') and variable name (after the last '.') are ASCII-lowercased, while any
// middle subsection between the first and last '.' remains case-sensitive.
func canonicalGitConfigKey(k string) string {
	first := strings.IndexByte(k, '.')
	if first < 0 {
		return strings.ToLower(k)
	}
	last := strings.LastIndexByte(k, '.')
	if first == last {
		return strings.ToLower(k[:first]) + "." + strings.ToLower(k[first+1:])
	}
	return strings.ToLower(k[:first]) + k[first:last+1] + strings.ToLower(k[last+1:])
}

// HarnessOption customizes a Harness while keeping its environment closed.
type HarnessOption func(*Harness)

// WithIdentity sets the default author and committer identity and timestamps
// for oracle runs on the harness.
func WithIdentity(id StepIdentity) HarnessOption {
	return func(h *Harness) {
		if id.AuthorName != "" {
			h.identity.AuthorName = id.AuthorName
		}
		if id.AuthorEmail != "" {
			h.identity.AuthorEmail = id.AuthorEmail
		}
		if id.AuthorDate != "" {
			h.identity.AuthorDate = id.AuthorDate
		}
		if id.CommitterName != "" {
			h.identity.CommitterName = id.CommitterName
		}
		if id.CommitterEmail != "" {
			h.identity.CommitterEmail = id.CommitterEmail
		}
		if id.CommitterDate != "" {
			h.identity.CommitterDate = id.CommitterDate
		}
	}
}

// WithLocale overrides LC_ALL (default "C", e.g. "C.UTF-8" for locale tests per
// REQ-conformance-env-locale).
func WithLocale(locale string) HarnessOption {
	return func(h *Harness) {
		if locale != "" {
			h.locale = locale
		}
	}
}

// WithClockNow sets GIT_TEST_DATE_NOW for clock-sensitive oracle tests
// (REQ-conformance-env-clock).
func WithClockNow(now string) HarnessOption {
	return func(h *Harness) {
		h.clockNow = now
	}
}

// WithConfig sets or overrides a `-c key=value` flag passed to every oracle
// invocation on the harness (for example enabling `core.multiPackIndex=true`
// when testing MIDX behavior per REQ-conformance-env-accelerators).
func WithConfig(key, value string) HarnessOption {
	return func(h *Harness) {
		h.setConfig(key, value)
	}
}

// WithEnv adds an explicit test-specific environment variable to the closed
// oracle environment (REQ-conformance-env-closed).
func WithEnv(key, value string) HarnessOption {
	return func(h *Harness) {
		if h.extraEnv == nil {
			h.extraEnv = make(map[string]string)
		}
		h.extraEnv[key] = value
	}
}

// NewHarness admits the pinned Git oracle and constructs an isolated closed
// oracle environment under tb.TempDir().
func NewHarness(tb testing.TB, opts ...HarnessOption) *Harness {
	tb.Helper()
	admitted := RequireGit(tb)
	return newHarnessWithAdmitted(tb, admitted, opts...)
}

func newHarnessWithAdmitted(tb testing.TB, admitted *AdmittedGit, opts ...HarnessOption) *Harness {
	tb.Helper()
	ctrlDir := tb.TempDir()
	homeDir := filepath.Join(ctrlDir, "home")
	xdgDir := filepath.Join(ctrlDir, "xdg")
	hooksDir := filepath.Join(ctrlDir, "hooks")
	for _, dir := range []string{homeDir, xdgDir, hooksDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			tb.Fatalf("create oracle dir %s: %v", dir, err)
		}
	}
	editorPath := filepath.Join(ctrlDir, "noninteractive-editor.sh")
	if err := os.WriteFile(editorPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		tb.Fatalf("write oracle editor script: %v", err)
	}

	h := &Harness{
		tb:       tb,
		admitted: admitted,
		homeDir:  homeDir,
		xdgDir:   xdgDir,
		hooksDir: hooksDir,
		noGlobal: filepath.Join(ctrlDir, "absent-global.gitconfig"),
		noSystem: filepath.Join(ctrlDir, "absent-system.gitconfig"),
		editor:   editorPath,
		locale:   "C",
		identity: DefaultStepIdentity(),
	}
	// REQ-conformance-env-accelerators, REQ-conformance-env-hooks, REQ-conformance-env-no-network defaults:
	h.setConfig("core.hooksPath", hooksDir)
	h.setConfig("core.commitGraph", "false")
	h.setConfig("fetch.writeCommitGraph", "false")
	h.setConfig("gc.writeCommitGraph", "false")
	h.setConfig("pack.useBitmaps", "false")
	h.setConfig("core.multiPackIndex", "false")
	h.setConfig("core.useReplaceRefs", "false")
	h.setConfig("maintenance.auto", "false")
	h.setConfig("gc.auto", "0")
	h.setConfig("pack.threads", "1")
	h.setConfig("protocol.allow", "never")

	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

func (h *Harness) setConfig(key, value string) {
	canon := canonicalGitConfigKey(key)
	for i := range h.configs {
		if canonicalGitConfigKey(h.configs[i].key) == canon {
			h.configs[i] = configKV{key: key, value: value}
			return
		}
	}
	h.configs = append(h.configs, configKV{key: key, value: value})
}

// Binary returns the admitted Git executable path.
func (h *Harness) Binary() string { return h.admitted.Binary }

// HomeDir returns the empty HOME directory owned by this harness.
func (h *Harness) HomeDir() string { return h.homeDir }

// HooksDir returns the hooks directory owned by this harness.
func (h *Harness) HooksDir() string { return h.hooksDir }

// RunRequest describes a single oracle command execution.
type RunRequest struct {
	Dir      string
	Args     []string
	Stdin    []byte
	Identity *StepIdentity
	Configs  map[string]string
	ExtraEnv map[string]string
}

// BuildCommand constructs an *exec.Cmd with a closed environment built from
// empty (never inheriting os.Environ()).
func (h *Harness) BuildCommand(ctx context.Context, req RunRequest) *exec.Cmd {
	ident := h.identity
	if req.Identity != nil {
		if req.Identity.AuthorName != "" {
			ident.AuthorName = req.Identity.AuthorName
		}
		if req.Identity.AuthorEmail != "" {
			ident.AuthorEmail = req.Identity.AuthorEmail
		}
		if req.Identity.AuthorDate != "" {
			ident.AuthorDate = req.Identity.AuthorDate
		}
		if req.Identity.CommitterName != "" {
			ident.CommitterName = req.Identity.CommitterName
		}
		if req.Identity.CommitterEmail != "" {
			ident.CommitterEmail = req.Identity.CommitterEmail
		}
		if req.Identity.CommitterDate != "" {
			ident.CommitterDate = req.Identity.CommitterDate
		}
	}

	binDir := filepath.Dir(h.admitted.Binary)
	envMap := map[string]string{
		"PATH":                binDir + ":/usr/bin:/bin",
		"HOME":                h.homeDir,
		"XDG_CONFIG_HOME":     h.xdgDir,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   h.noGlobal,
		"GIT_CONFIG_SYSTEM":   h.noSystem,
		"GIT_ATTR_NOSYSTEM":   "1",
		"LC_ALL":              h.locale,
		"TZ":                  "UTC",
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_PAGER":           "cat",
		"GIT_EDITOR":          h.editor,
		"GIT_SEQUENCE_EDITOR": h.editor,
		"GIT_AUTHOR_NAME":     ident.AuthorName,
		"GIT_AUTHOR_EMAIL":    ident.AuthorEmail,
		"GIT_AUTHOR_DATE":     ident.AuthorDate,
		"GIT_COMMITTER_NAME":  ident.CommitterName,
		"GIT_COMMITTER_EMAIL": ident.CommitterEmail,
		"GIT_COMMITTER_DATE":  ident.CommitterDate,
	}
	if h.clockNow != "" {
		envMap["GIT_TEST_DATE_NOW"] = h.clockNow
	}
	for k, v := range h.extraEnv {
		envMap[k] = v
	}
	for k, v := range req.ExtraEnv {
		envMap[k] = v
	}

	envKeys := make([]string, 0, len(envMap))
	for k := range envMap {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	env := make([]string, 0, len(envKeys))
	for _, k := range envKeys {
		env = append(env, k+"="+envMap[k])
	}

	cfgs := slices.Clone(h.configs)
	if len(req.Configs) > 0 {
		cfgKeys := make([]string, 0, len(req.Configs))
		for k := range req.Configs {
			cfgKeys = append(cfgKeys, k)
		}
		sort.Strings(cfgKeys)
		for _, k := range cfgKeys {
			v := req.Configs[k]
			canon := canonicalGitConfigKey(k)
			replaced := false
			for i := range cfgs {
				if canonicalGitConfigKey(cfgs[i].key) == canon {
					cfgs[i] = configKV{key: k, value: v}
					replaced = true
					break
				}
			}
			if !replaced {
				cfgs = append(cfgs, configKV{key: k, value: v})
			}
		}
	}

	fullArgs := make([]string, 0, 2*len(cfgs)+len(req.Args))
	for _, kv := range cfgs {
		fullArgs = append(fullArgs, "-c", kv.key+"="+kv.value)
	}
	fullArgs = append(fullArgs, req.Args...)

	cmd := exec.CommandContext(ctx, h.admitted.Binary, fullArgs...)
	if req.Dir != "" {
		cmd.Dir = req.Dir
	} else {
		cmd.Dir = h.homeDir
	}
	cmd.Env = env
	if req.Stdin != nil {
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}
	return cmd
}

// Execute runs req and returns stdout, stderr, and any command error without
// failing tb (useful when asserting that git refuses an operation).
func (h *Harness) Execute(ctx context.Context, req RunRequest) (stdout, stderr []byte, err error) {
	var outBuf, errBuf bytes.Buffer
	err = runRetryingETXTBSY(ctx, func() error {
		outBuf.Reset()
		errBuf.Reset()
		cmd := h.BuildCommand(ctx, req)
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		return cmd.Run()
	})
	return outBuf.Bytes(), errBuf.Bytes(), err
}

// runRetryingETXTBSY retries transient Linux ETXTBSY fork/exec races caused by
// a sibling goroutine forking while another goroutine briefly holds a writable
// descriptor to a newly written script before execve closes O_CLOEXEC handles.
func runRetryingETXTBSY(ctx context.Context, attempt func() error) error {
	delay := time.Millisecond
	for tries := 0; ; tries++ {
		err := attempt()
		if err == nil || !errors.Is(err, unix.ETXTBSY) || tries >= 12 || (ctx != nil && ctx.Err() != nil) {
			return err
		}
		runtime.Gosched()
		waitCtx := ctx
		if waitCtx == nil {
			waitCtx = context.Background()
		}
		timer := time.NewTimer(delay)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
		if delay < 32*time.Millisecond {
			delay *= 2
		}
	}
}

// Run executes args in dir and fails tb if git exits non-zero, returning raw
// stdout bytes.
func (h *Harness) Run(ctx context.Context, dir string, args ...string) []byte {
	h.tb.Helper()
	return h.RunWith(ctx, RunRequest{Dir: dir, Args: args})
}

// RunTrimmed executes args in dir and returns trimmed stdout text.
func (h *Harness) RunTrimmed(ctx context.Context, dir string, args ...string) string {
	h.tb.Helper()
	return strings.TrimSpace(string(h.Run(ctx, dir, args...)))
}

// RunStdin executes args in dir with stdin bytes and returns raw stdout bytes.
func (h *Harness) RunStdin(ctx context.Context, dir string, stdin []byte, args ...string) []byte {
	h.tb.Helper()
	return h.RunWith(ctx, RunRequest{Dir: dir, Stdin: stdin, Args: args})
}

// RunWith executes req and fails tb if git exits non-zero, returning raw stdout
// bytes.
func (h *Harness) RunWith(ctx context.Context, req RunRequest) []byte {
	h.tb.Helper()
	stdout, stderr, err := h.Execute(ctx, req)
	if err != nil {
		h.tb.Fatalf("oracle git %v in %s failed: %v\nstdout:\n%s\nstderr:\n%s",
			req.Args, req.Dir, err, string(stdout), string(stderr))
	}
	return stdout
}
