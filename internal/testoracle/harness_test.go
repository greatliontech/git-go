package testoracle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPinGenerationIDSensitivity(t *testing.T) {
	t.Parallel()
	base := DefaultGitPin()
	baseID := base.GenerationID()

	variants := []struct {
		name   string
		mutate func(*GitPinSpec)
	}{
		{"version", func(p *GitPinSpec) { p.Version = p.Version + ".1" }},
		{"commit", func(p *GitPinSpec) { p.Commit = "b" + p.Commit[1:] }},
		{"compressor", func(p *GitPinSpec) { p.Compressor = p.Compressor + "-alt" }},
		{"libc", func(p *GitPinSpec) { p.Libc = p.Libc + "-alt" }},
		{"makeargs", func(p *GitPinSpec) { p.MakeArgs = append(slices.Clone(p.MakeArgs), "NO_ICONV=YesPlease") }},
		{"reqlines", func(p *GitPinSpec) {
			p.RequiredBuildLines = append(slices.Clone(p.RequiredBuildLines), "gettext: enabled")
		}},
	}
	for _, tc := range variants {
		p := DefaultGitPin()
		tc.mutate(&p)
		if got := p.GenerationID(); got == baseID {
			t.Fatalf("%s mutation produced identical GenerationID %q", tc.name, got)
		}
	}

	lfsPin := DefaultLFSPin()
	if lfsPin.Version == "" || lfsPin.VersionPrefix != "git-lfs/"+lfsPin.Version {
		t.Fatalf("invalid DefaultLFSPin: %+v", lfsPin)
	}
}

func TestResolveAndCheckGitBinaryRefusalAndAdmission(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pin := DefaultGitPin()
	tmp := t.TempDir()

	// Seed a valid managed generation (including hardlinked helper + manifest)
	// under repoRoot so we prove explicit GITGO_ORACLE_GIT failures NEVER fall
	// back to the managed build and runtime admission checks manifest integrity.
	genDir := ManagedGenerationDir(tmp, pin)
	managedBin := ManagedGitBinaryPath(tmp, pin)
	libexecDir := filepath.Join(genDir, "libexec", "git-core")
	if err := os.MkdirAll(filepath.Dir(managedBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libexecDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeOracleScript(t, filepath.Dir(managedBin), "git",
		"cat <<'EOF'\n"+validBuildOptionsOutput(pin)+"EOF")
	if err := os.Link(managedBin, filepath.Join(libexecDir, "git-upload-pack")); err != nil {
		t.Fatal(err)
	}
	if err := writeGenerationManifest(genDir); err != nil {
		t.Fatalf("writeGenerationManifest: %v", err)
	}

	// 1. Default resolution admits managedBin and verifies its generation manifest.
	admitted, err := AdmitGitBinary(ctx, func(string) (string, bool) { return "", false }, tmp, pin, stubLibc(pin.Libc))
	if err != nil {
		t.Fatalf("AdmitGitBinary(managed): %v", err)
	}
	if admitted.Binary != managedBin || admitted.LoadedLibc != pin.Libc {
		t.Fatalf("unexpected AdmittedGit: %+v", admitted)
	}

	// 2. Empty GITGO_ORACLE_GIT refuses with "empty path" without falling back.
	_, err = AdmitGitBinary(ctx, func(k string) (string, bool) {
		if k == EnvOverrideVar {
			return "", true
		}
		return "", false
	}, tmp, pin, stubLibc(pin.Libc))
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "empty path") {
		t.Fatalf("empty %s = %v, want ErrRefused mentioning empty path", EnvOverrideVar, err)
	}

	// 3. Bare command name ("git") without path separator refuses as PATH search token.
	writeFakeOracleScript(t, tmp, "git", "cat <<'EOF'\n"+validBuildOptionsOutput(pin)+"EOF")
	_, err = AdmitGitBinary(ctx, func(k string) (string, bool) {
		if k == EnvOverrideVar {
			return "git", true
		}
		return "", false
	}, tmp, pin, stubLibc(pin.Libc))
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not a PATH search token") {
		t.Fatalf("bare %s=git = %v, want ErrRefused mentioning PATH search token", EnvOverrideVar, err)
	}

	// 4. Relative path containing '/' ("./git") refuses so multi-package `go test` runs cannot vary by cwd.
	_, err = AdmitGitBinary(ctx, func(k string) (string, bool) {
		if k == EnvOverrideVar {
			return "./git", true
		}
		return "", false
	}, tmp, pin, stubLibc(pin.Libc))
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "must be an absolute file path") {
		t.Fatalf("relative %s=./git = %v, want ErrRefused mentioning absolute file path", EnvOverrideVar, err)
	}

	// 5. Missing explicit GITGO_ORACLE_GIT refuses without falling back to managedBin.
	missingOverride := filepath.Join(tmp, "does-not-exist", "git")
	_, err = AdmitGitBinary(ctx, func(k string) (string, bool) {
		if k == EnvOverrideVar {
			return missingOverride, true
		}
		return "", false
	}, tmp, pin, stubLibc(pin.Libc))
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "absent") {
		t.Fatalf("missing %s = %v, want ErrRefused mentioning absent", EnvOverrideVar, err)
	}

	// 6. Regular file with mode 0o641 (other-exec set, owner-exec clear) refuses X_OK check when non-root.
	nonOwnerExec := filepath.Join(tmp, "git-mode-0641")
	if err := os.WriteFile(nonOwnerExec, []byte("#!/bin/sh\nexit 0\n"), 0o641); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if _, err := CheckGitBinary(ctx, nonOwnerExec, pin, stubLibc(pin.Libc)); !errors.Is(err, ErrRefused) {
			t.Fatalf("0o641 binary = %v, want ErrRefused", err)
		}
	}

	// 7. Explicit absolute GITGO_ORACLE_GIT succeeds in admitProcessOracle even when RepoRoot() fails.
	explicitValid := filepath.Join(tmp, "git")
	admExplicit, err := admitProcessOracle(
		ctx,
		func(k string) (string, bool) {
			if k == EnvOverrideVar {
				return explicitValid, true
			}
			return "", false
		},
		func() (string, error) {
			return "", errors.New("outside module tree")
		},
		pin,
		stubLibc(pin.Libc),
	)
	if err != nil || admExplicit.Binary != explicitValid {
		t.Fatalf("admitProcessOracle with explicit override and failing RepoRoot = (%+v, %v)", admExplicit, err)
	}
	if _, err := admitProcessOracle(
		ctx,
		func(string) (string, bool) { return "", false },
		func() (string, error) { return "", errors.New("outside module tree") },
		pin,
		stubLibc(pin.Libc),
	); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "cannot locate module root") {
		t.Fatalf("admitProcessOracle without override and failing RepoRoot = %v, want module-root ErrRefused", err)
	}

	// 8. Wrong version, wrong commit, wrong compressor, missing SHA-1_DC, and wrong libc all refuse and report both Found and Pin.
	altVersion := pin.Version + "-wrong"
	altCompressor := "zlib-ng: 2.3.3"
	altLibc := pin.Libc + "-wrong"
	cases := []struct {
		name       string
		output     string
		libc       string
		wantSubstr string
	}{
		{
			name:       "wrong_version",
			output:     strings.Replace(validBuildOptionsOutput(pin), "git version "+pin.Version, "git version "+altVersion, 1),
			libc:       pin.Libc,
			wantSubstr: altVersion,
		},
		{
			name:       "missing_commit",
			output:     strings.Replace(validBuildOptionsOutput(pin), "built from commit: "+pin.Commit, "no commit associated with this build", 1),
			libc:       pin.Libc,
			wantSubstr: "source commit mismatch",
		},
		{
			name:       "wrong_compressor_zlib_ng",
			output:     strings.Replace(validBuildOptionsOutput(pin), pin.Compressor, altCompressor, 1),
			libc:       pin.Libc,
			wantSubstr: altCompressor,
		},
		{
			name:       "missing_sha1_dc",
			output:     strings.Replace(validBuildOptionsOutput(pin), "SHA-1: SHA1_DC", "SHA-1: OpenSSL", 1),
			libc:       pin.Libc,
			wantSubstr: "SHA-1: SHA1_DC",
		},
		{
			name:       "wrong_libc",
			output:     validBuildOptionsOutput(pin),
			libc:       altLibc,
			wantSubstr: altLibc,
		},
	}
	for _, tc := range cases {
		bin := writeFakeOracleScript(t, tmp, "fake-"+tc.name, "cat <<'EOF'\n"+tc.output+"EOF")
		_, err := CheckGitBinary(ctx, bin, pin, stubLibc(tc.libc))
		if !errors.Is(err, ErrRefused) {
			t.Fatalf("%s: got err=%v, want ErrRefused", tc.name, err)
		}
		var refErr *RefusedError
		if !errors.As(err, &refErr) {
			t.Fatalf("%s: expected *RefusedError, got %T", tc.name, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, tc.wantSubstr) || !strings.Contains(msg, pin.Version) {
			t.Fatalf("%s: refusal %q missing %q or pin version", tc.name, msg, tc.wantSubstr)
		}
	}

	// 9. Runtime Admission (`AdmitGitBinary`) refuses managed generation when a helper file is injected or .manifest.sha256 is replaced by a symlink.
	rogueHelper := filepath.Join(libexecDir, "git-rogue")
	if err := os.WriteFile(rogueHelper, []byte("tamper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := AdmitGitBinary(ctx, func(string) (string, bool) { return "", false }, tmp, pin, stubLibc(pin.Libc)); !errors.Is(err, ErrRefused) {
		t.Fatalf("AdmitGitBinary on tampered libexec = %v, want ErrRefused", err)
	}
	_ = os.Remove(rogueHelper)

	manifestPath := filepath.Join(genDir, manifestFileName)
	manifestBackup := filepath.Join(tmp, "manifest.bak")
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestBackup, rawManifest, 0o444); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(manifestPath)
	if err := os.Symlink(manifestBackup, manifestPath); err != nil {
		t.Fatal(err)
	}
	if _, err := AdmitGitBinary(ctx, func(string) (string, bool) { return "", false }, tmp, pin, stubLibc(pin.Libc)); !errors.Is(err, ErrRefused) {
		t.Fatalf("AdmitGitBinary with symlinked %s = %v, want ErrRefused", manifestFileName, err)
	}
}

func TestRequireToolAdmissionAndRefusal(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	goodTool := writeFakeOracleScript(t, tmp, "tool-ok", "exit 0")

	got, err := resolveRequiredTool("tool-ok", "relative/tool", filepath.Join(tmp, "missing"), goodTool)
	if err != nil || got != goodTool {
		t.Fatalf("resolveRequiredTool(valid) = (%q, %v), want %q", got, err, goodTool)
	}
	if _, err := resolveRequiredTool("absent-tool", filepath.Join(tmp, "missing")); !errors.Is(err, ErrRefused) {
		t.Fatalf("resolveRequiredTool(absent) = %v, want ErrRefused", err)
	}
}

func TestClosedOracleEnvironmentInvariants(t *testing.T) {
	t.Setenv("GIT_DIR", "/poison/git-dir")
	t.Setenv("GIT_WORK_TREE", "/poison/work-tree")
	t.Setenv("GIT_INDEX_FILE", "/poison/index")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_NAMESPACE", "poison-ns")
	t.Setenv("UNRELATED_HOST_SECRET", "top-secret")

	pin := DefaultGitPin()
	admitted := &AdmittedGit{
		Binary:     "/opt/pinned-git/bin/git",
		Pin:        pin,
		LoadedLibc: pin.Libc,
	}
	h := newHarnessWithAdmitted(t, admitted,
		WithLocale("C.UTF-8"),
		WithClockNow("1700000999"),
		WithConfig("Core.MultiPackIndex", "true"),
		WithConfig("url.https://Example.COM/.insteadOf", "https://mirror-upper/"),
		WithConfig("url.https://example.com/.insteadOf", "https://mirror-lower/"),
		WithIdentity(StepIdentity{
			AuthorName:     "Alice",
			AuthorEmail:    "alice@example.com",
			AuthorDate:     "1700000123 +0000",
			CommitterName:  "Bob",
			CommitterEmail: "bob@example.com",
			CommitterDate:  "1700000456 +0000",
		}),
	)

	workDir := t.TempDir()
	cmd := h.BuildCommand(context.Background(), RunRequest{
		Dir:  workDir,
		Args: []string{"status"},
		Configs: map[string]string{
			"URL.https://Example.COM/.INSTEADOF": "https://mirror-upper-override/",
		},
	})

	envMap := make(map[string]string, len(cmd.Env))
	for _, kv := range cmd.Env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", kv)
		}
		envMap[k] = v
	}

	for _, forbidden := range []string{
		"GIT_DIR",
		"GIT_WORK_TREE",
		"GIT_INDEX_FILE",
		"GIT_CONFIG_COUNT",
		"GIT_NAMESPACE",
		"UNRELATED_HOST_SECRET",
	} {
		if v, exists := envMap[forbidden]; exists {
			t.Fatalf("closed oracle environment leaked %s=%q", forbidden, v)
		}
	}

	if !strings.HasPrefix(envMap["PATH"], "/opt/pinned-git/bin:") {
		t.Fatalf("PATH = %q, want pinned git bin first", envMap["PATH"])
	}
	if envMap["HOME"] != h.HomeDir() || envMap["LC_ALL"] != "C.UTF-8" || envMap["TZ"] != "UTC" {
		t.Fatalf("unexpected locale/home/tz env: %v", envMap)
	}
	if envMap["GIT_CONFIG_NOSYSTEM"] != "1" || envMap["GIT_ATTR_NOSYSTEM"] != "1" || envMap["GIT_TERMINAL_PROMPT"] != "0" || envMap["GIT_PAGER"] != "cat" {
		t.Fatalf("unexpected noninteractive/config isolation env: %v", envMap)
	}
	if envMap["GIT_TEST_DATE_NOW"] != "1700000999" {
		t.Fatalf("GIT_TEST_DATE_NOW = %q, want 1700000999", envMap["GIT_TEST_DATE_NOW"])
	}
	if envMap["GIT_AUTHOR_NAME"] != "Alice" || envMap["GIT_COMMITTER_NAME"] != "Bob" {
		t.Fatalf("unexpected identity env: %v", envMap)
	}
	if _, err := os.Stat(envMap["GIT_CONFIG_GLOBAL"]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("GIT_CONFIG_GLOBAL should name an absent file, stat=%v", err)
	}
	if _, err := os.Stat(envMap["GIT_CONFIG_SYSTEM"]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("GIT_CONFIG_SYSTEM should name an absent file, stat=%v", err)
	}
	homeEntries, err := os.ReadDir(h.HomeDir())
	if err != nil || len(homeEntries) != 0 {
		t.Fatalf("expected empty HOME dir, got entries=%v err=%v", homeEntries, err)
	}

	// Verify Core.MultiPackIndex=true replaced default core.multiPackIndex=false,
	// and case-sensitive 3-level subsections stay distinct while section/variable fold case.
	joinedArgs := strings.Join(cmd.Args, " ")
	if !strings.Contains(joinedArgs, "-c Core.MultiPackIndex=true") || strings.Contains(joinedArgs, "core.multiPackIndex=false") {
		t.Fatalf("expected overridden Core.MultiPackIndex=true once, args=%v", cmd.Args)
	}
	if !slices.Contains(cmd.Args, "URL.https://Example.COM/.INSTEADOF=https://mirror-upper-override/") {
		t.Fatalf("expected uppercase subsection override in args=%v", cmd.Args)
	}
	if slices.Contains(cmd.Args, "url.https://Example.COM/.insteadOf=https://mirror-upper/") {
		t.Fatalf("stale uppercase subsection config was not replaced in args=%v", cmd.Args)
	}
	if !slices.Contains(cmd.Args, "url.https://example.com/.insteadOf=https://mirror-lower/") {
		t.Fatalf("lowercase subsection config collided with uppercase subsection in args=%v", cmd.Args)
	}
	for _, wantCfg := range []string{
		"core.commitGraph=false",
		"pack.useBitmaps=false",
		"core.useReplaceRefs=false",
		"maintenance.auto=false",
		"gc.auto=0",
		"pack.threads=1",
		"protocol.allow=never",
		"core.hooksPath=" + h.HooksDir(),
	} {
		if !slices.Contains(cmd.Args, wantCfg) {
			t.Fatalf("missing default config %q in args %v", wantCfg, cmd.Args)
		}
	}
}

func TestLoaderAndGlibcBannerParsing(t *testing.T) {
	t.Parallel()
	loaderOut := "\tlinux-vdso.so.1 (0x00007f1220be0000)\n\tlibz.so.1 => /usr/lib/libz.so.1 (0x00007f1220b9a000)\n\tlibc.so.6 => /usr/lib/libc.so.6 (0x00007f1220200000)\n\t/lib64/ld-linux-x86-64.so.2 (0x00007f1220be2000)\n"
	gotPath, err := parseLoaderLibcPath(loaderOut)
	if err != nil || gotPath != "/usr/lib/libc.so.6" {
		t.Fatalf("parseLoaderLibcPath = (%q, %v), want /usr/lib/libc.so.6", gotPath, err)
	}

	// Verify banner scanning skips earlier non-version "GNU C Library " strings
	// and stops cleanly at NUL bytes without bleeding into adjacent .rodata.
	banner := []byte("padding\x00GNU C Library (see manual)\x00GNU C Library (GNU libc) stable release version 2.99.\x00ADJACENT_RODATA")
	gotVer, err := parseGlibcBanner(banner)
	if err != nil || gotVer != "glibc 2.99" {
		t.Fatalf("parseGlibcBanner = (%q, %v), want \"glibc 2.99\"", gotVer, err)
	}
}

func TestRunRetryingETXTBSYAndConcurrentScriptExec(t *testing.T) {
	t.Parallel()

	calls := 0
	if err := runRetryingETXTBSY(context.Background(), func() error {
		calls++
		if calls < 3 {
			return fmt.Errorf("fork/exec fake: %w", unix.ETXTBSY)
		}
		return nil
	}); err != nil || calls != 3 {
		t.Fatalf("transient ETXTBSY recovery: calls=%d err=%v, want calls=3 err=nil", calls, err)
	}

	nonBusyCalls := 0
	if err := runRetryingETXTBSY(context.Background(), func() error {
		nonBusyCalls++
		return unix.ENOENT
	}); !errors.Is(err, unix.ENOENT) || nonBusyCalls != 1 {
		t.Fatalf("non-ETXTBSY error retried: calls=%d err=%v", nonBusyCalls, err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceledCalls := 0
	if err := runRetryingETXTBSY(canceledCtx, func() error {
		canceledCalls++
		return unix.ETXTBSY
	}); !errors.Is(err, unix.ETXTBSY) || canceledCalls != 1 {
		t.Fatalf("canceled ctx retried ETXTBSY: calls=%d err=%v", canceledCalls, err)
	}

	pin := DefaultGitPin()
	tmp := t.TempDir()
	outBody := "cat <<'EOF'\n" + validBuildOptionsOutput(pin) + "EOF"

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			bin := filepath.Join(tmp, fmt.Sprintf("fake-concurrent-%d", id))
			if err := os.WriteFile(bin, []byte("#!/bin/sh\nset -eu\n"+outBody+"\n"), 0o755); err != nil {
				errCh <- err
				return
			}
			if _, err := CheckGitBinary(context.Background(), bin, pin, stubLibc(pin.Libc)); err != nil {
				errCh <- err
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent script write + CheckGitBinary failed: %v", err)
	}
}
