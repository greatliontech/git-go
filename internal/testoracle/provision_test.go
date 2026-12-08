package testoracle

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestExtractTarStreamConfinementAndPipeCancellation(t *testing.T) {
	t.Parallel()

	// 1. Chained-symlink directory escape (`sub/link -> ..`, `sub/link/escape -> ..`, `escape/victim`) is rejected without touching outside files.
	outer := t.TempDir()
	outsideVictim := filepath.Join(outer, "victim")
	if err := os.WriteFile(outsideVictim, []byte("intact"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest1 := filepath.Join(outer, "dest1")
	if err := os.MkdirAll(dest1, 0o755); err != nil {
		t.Fatal(err)
	}

	var attack1 bytes.Buffer
	tw1 := tar.NewWriter(&attack1)
	if err := tw1.WriteHeader(&tar.Header{Name: "sub/link", Linkname: "..", Typeflag: tar.TypeSymlink}); err != nil {
		t.Fatal(err)
	}
	if err := tw1.WriteHeader(&tar.Header{Name: "sub/link/escape", Linkname: "..", Typeflag: tar.TypeSymlink}); err != nil {
		t.Fatal(err)
	}
	evilPayload := []byte("overwritten")
	if err := tw1.WriteHeader(&tar.Header{Name: "escape/victim", Mode: 0o644, Size: int64(len(evilPayload)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw1.Write(evilPayload); err != nil {
		t.Fatal(err)
	}
	if err := tw1.Close(); err != nil {
		t.Fatal(err)
	}
	if err := extractTarStream(&attack1, dest1); err == nil {
		t.Fatalf("expected chained-symlink traversal tar to be rejected")
	}
	victimBytes, err := os.ReadFile(outsideVictim)
	if err != nil || string(victimBytes) != "intact" {
		t.Fatalf("outside victim file was modified: (%q, %v)", string(victimBytes), err)
	}

	// 2. Indirect symlink hop escape (`sub/link -> ..` and `hop -> sub/link/..`) is rejected before creating symlinks.
	dest2 := filepath.Join(outer, "dest2")
	if err := os.MkdirAll(dest2, 0o755); err != nil {
		t.Fatal(err)
	}
	var attack2 bytes.Buffer
	tw2 := tar.NewWriter(&attack2)
	if err := tw2.WriteHeader(&tar.Header{Name: "sub/", Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
		t.Fatal(err)
	}
	if err := tw2.WriteHeader(&tar.Header{Name: "sub/link", Linkname: "..", Typeflag: tar.TypeSymlink}); err != nil {
		t.Fatal(err)
	}
	if err := tw2.WriteHeader(&tar.Header{Name: "hop", Linkname: "sub/link/..", Typeflag: tar.TypeSymlink}); err != nil {
		t.Fatal(err)
	}
	if err := tw2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := extractTarStream(&attack2, dest2); err == nil || !strings.Contains(err.Error(), "escapes archive root") {
		t.Fatalf("indirect symlink escape = %v, want escapes archive root", err)
	}
	if _, lerr := os.Lstat(filepath.Join(dest2, "sub", "link")); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("rejected symlink batch created symlink on disk: %v", lerr)
	}

	// 3. Valid internal relative symlink within the extracted archive root succeeds.
	dest3 := filepath.Join(outer, "dest3")
	if err := os.MkdirAll(dest3, 0o755); err != nil {
		t.Fatal(err)
	}
	var validTar bytes.Buffer
	tw3 := tar.NewWriter(&validTar)
	docBody := []byte("release notes\n")
	if err := tw3.WriteHeader(&tar.Header{Name: "RelNotes", Linkname: "Documentation/RelNotes/v1.adoc", Typeflag: tar.TypeSymlink}); err != nil {
		t.Fatal(err)
	}
	if err := tw3.WriteHeader(&tar.Header{Name: "Documentation/RelNotes/v1.adoc", Mode: 0o644, Size: int64(len(docBody)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw3.Write(docBody); err != nil {
		t.Fatal(err)
	}
	if err := tw3.Close(); err != nil {
		t.Fatal(err)
	}
	if err := extractTarStream(&validTar, dest3); err != nil {
		t.Fatalf("extractTarStream(valid): %v", err)
	}
	gotDoc, err := os.ReadFile(filepath.Join(dest3, "RelNotes"))
	if err != nil || !bytes.Equal(gotDoc, docBody) {
		t.Fatalf("read extracted internal symlink = (%q, %v)", gotDoc, err)
	}

	// 4. Early extraction failure on a large streaming `git archive` producer does NOT deadlock `cmd.Wait()`.
	var badStreamTar bytes.Buffer
	twBad := tar.NewWriter(&badStreamTar)
	if err := twBad.WriteHeader(&tar.Header{Name: "../escape", Mode: 0o644, Size: 0, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_ = twBad.Close()
	badHeaderFile := filepath.Join(outer, "bad.tar")
	if err := os.WriteFile(badHeaderFile, badStreamTar.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	streamingGit := writeFakeOracleScript(t, outer, "streaming-git", fmt.Sprintf(`
cat %q
dd if=/dev/zero bs=65536 count=64 2>/dev/null
`, badHeaderFile))
	srcDir := filepath.Join(outer, "src")
	if err := os.MkdirAll(filepath.Join(srcDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	dest4 := filepath.Join(outer, "dest4")
	if err := os.MkdirAll(dest4, 0o755); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- extractGitArchive(context.Background(), streamingGit, srcDir, "deadbeef", dest4)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected extractGitArchive error on unsafe tar entry")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("extractGitArchive deadlocked waiting for streaming child process")
	}
}

func TestProvisionLockCancellationAndNoFollow(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	// 1. Pre-cancelled context fails immediately even when lock is uncontended.
	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := acquireProvisionLock(cancelledCtx, root); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquireProvisionLock(cancelled) = %v, want context.Canceled", err)
	}

	// 2. Contended lock cancels cleanly without racing on file descriptors, and subsequent callers still acquire it.
	unlock1, err := acquireProvisionLock(context.Background(), root)
	if err != nil {
		t.Fatalf("acquireProvisionLock(1): %v", err)
	}
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancelShort()
	if _, err := acquireProvisionLock(shortCtx, root); !errors.Is(err, context.DeadlineExceeded) {
		unlock1()
		t.Fatalf("contended acquireProvisionLock = %v, want context.DeadlineExceeded", err)
	}
	unlock1()

	unlock2, err := acquireProvisionLock(context.Background(), root)
	if err != nil {
		t.Fatalf("acquireProvisionLock(after release): %v", err)
	}
	unlock2()

	// 3. Symlinked .ref/.provision.lock is refused via O_NOFOLLOW.
	symlinkRoot := t.TempDir()
	refDir := filepath.Join(symlinkRoot, ".ref")
	if err := os.MkdirAll(refDir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(symlinkRoot, "elsewhere")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(refDir, ".provision.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireProvisionLock(context.Background(), symlinkRoot); !errors.Is(err, ErrRefused) {
		t.Fatalf("symlinked .provision.lock = %v, want ErrRefused", err)
	}
}

func TestNormalizeRepoSource(t *testing.T) {
	t.Parallel()
	absLocal, err := normalizeRepoSource("relative/local-mirror")
	if err != nil || !filepath.IsAbs(absLocal) {
		t.Fatalf("normalizeRepoSource(relative) = (%q, %v), want absolute path", absLocal, err)
	}
	for _, remote := range []string{
		"https://github.com/git/git.git",
		"ssh://git@example.com/git.git",
		"git@github.com:git/git.git",
	} {
		got, err := normalizeRepoSource(remote)
		if err != nil || got != remote {
			t.Fatalf("normalizeRepoSource(%q) = (%q, %v), want unchanged", remote, got, err)
		}
	}
}

func TestProvisionGitReuseTamperRefusalAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pin := DefaultGitPin()
	repoRoot := t.TempDir()
	toolsDir := t.TempDir()

	// Pre-create a minimal tar archive payload that fake bootstrap git emits on `archive`.
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	makefileBytes := []byte("all:\n")
	if err := tw.WriteHeader(&tar.Header{Name: "Makefile", Mode: 0o644, Size: int64(len(makefileBytes)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(makefileBytes); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	tarFile := filepath.Join(toolsDir, "src.tar")
	if err := os.WriteFile(tarFile, tarBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	makeCounterFile := filepath.Join(toolsDir, "make.count")
	fakeGit := writeFakeOracleScript(t, toolsDir, "fake-bootstrap-git", fmt.Sprintf(`
for arg in "$@"; do
  case "$arg" in
    init)
      last=""
      for a in "$@"; do last="$a"; done
      mkdir -p "$last/.git"
      printf '%%s\n' %q > "$last/.git/HEAD_COMMIT"
      exit 0
      ;;
    --is-bare-repository)
      echo "false"
      exit 0
      ;;
    --show-object-format)
      echo "sha1"
      exit 0
      ;;
    HEAD)
      for a in "$@"; do
        case "$a" in
          --git-dir=*) cat "${a#--git-dir=}/HEAD_COMMIT"; exit 0 ;;
        esac
      done
      ;;
    status)
      for a in "$@"; do
        case "$a" in
          --work-tree=*)
            if [ -e "${a#--work-tree=}/DIRTY" ]; then
              echo "?? DIRTY"
            fi
            exit 0
            ;;
        esac
      done
      ;;
    archive)
      cat %q
      exit 0
      ;;
  esac
done
exit 0
`, pin.Commit, tarFile))

	fakeMake := writeFakeOracleScript(t, toolsDir, "fake-make", fmt.Sprintf(`
echo 1 >> %q
destdir=""
ver=""
commit=""
for arg in "$@"; do
  case "$arg" in
    DESTDIR=*) destdir="${arg#DESTDIR=}" ;;
    GIT_VERSION=*) ver="${arg#GIT_VERSION=}" ;;
    GIT_BUILT_FROM_COMMIT=*) commit="${arg#GIT_BUILT_FROM_COMMIT=}" ;;
  esac
done
if [ -e %q ]; then
  echo "simulated build failure" >&2
  exit 1
fi
mkdir -p "$destdir/git-oracle/bin"
cat > "$destdir/git-oracle/bin/git" <<EOF
#!/bin/sh
printf 'git version %%s\ncpu: x86_64\nbuilt from commit: %%s\nsizeof-long: 8\nsizeof-size_t: 8\nshell-path: /bin/sh\nSHA-1: SHA1_DC\nSHA-256: SHA256_BLK\ndefault-ref-format: files\ndefault-hash: sha1\n%s\n' "$ver" "$commit"
EOF
chmod 0755 "$destdir/git-oracle/bin/git"
`, makeCounterFile, filepath.Join(toolsDir, "FAIL_MAKE"), pin.Compressor))

	noEnv := func(string) (string, bool) { return "", false }
	opts := ProvisionOptions{
		Pin:              &pin,
		LookupEnv:        noEnv,
		BootstrapGitPath: fakeGit,
		MakePath:         fakeMake,
		ProbeLibc:        stubLibc(pin.Libc),
		Jobs:             2,
	}

	// 0. Explicit GITGO_ORACLE_GIT override in ProvisionGit is checked directly with NO fallback and without creating .ref/.
	overrideRoot := t.TempDir()
	overrideOpts := opts
	overrideOpts.LookupEnv = func(k string) (string, bool) {
		if k == EnvOverrideVar {
			return filepath.Join(overrideRoot, "missing-git"), true
		}
		return "", false
	}
	if _, err := ProvisionGit(ctx, overrideRoot, overrideOpts); !errors.Is(err, ErrRefused) {
		t.Fatalf("ProvisionGit with missing explicit override = %v, want ErrRefused", err)
	}
	if _, err := os.Stat(filepath.Join(overrideRoot, ".ref")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ProvisionGit with explicit override unexpectedly touched .ref: %v", err)
	}

	// 1. Failed build publishes NO partial generation directory.
	failSentinel := filepath.Join(toolsDir, "FAIL_MAKE")
	if err := os.WriteFile(failSentinel, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ProvisionGit(ctx, repoRoot, opts); err == nil {
		t.Fatalf("expected simulated make failure")
	}
	if _, err := os.Stat(ManagedGenerationDir(repoRoot, pin)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed build published partial generation: %v", err)
	}
	_ = os.Remove(failSentinel)
	_ = os.Remove(makeCounterFile)

	// 2. Concurrent ProvisionGit calls serialize and run make only once.
	var wg sync.WaitGroup
	var successCount atomic.Int32
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			adm, pErr := ProvisionGit(ctx, repoRoot, opts)
			if pErr != nil {
				t.Errorf("concurrent ProvisionGit: %v", pErr)
				return
			}
			if adm.Binary == ManagedGitBinaryPath(repoRoot, pin) {
				successCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if successCount.Load() != 4 {
		t.Fatalf("expected 4 concurrent admissions, got %d", successCount.Load())
	}
	cntBytes, err := os.ReadFile(makeCounterFile)
	if err != nil {
		t.Fatal(err)
	}
	if runs := len(splitLines(string(cntBytes))); runs != 1 {
		t.Fatalf("expected serialized make to execute once, ran %d times", runs)
	}

	// 3. Subsequent ProvisionGit reuses the cached generation without invoking bootstrapGit or make!
	brokenOpts := opts
	brokenOpts.BootstrapGitPath = filepath.Join(toolsDir, "absent-git")
	brokenOpts.MakePath = filepath.Join(toolsDir, "absent-make")
	if _, err := ProvisionGit(ctx, repoRoot, brokenOpts); err != nil {
		t.Fatalf("cached generation reuse unexpectedly required build tools: %v", err)
	}

	// 4. Changing the recipe publishes a distinct generation while leaving the first intact.
	pin2 := DefaultGitPin()
	pin2.MakeArgs = append(slices.Clone(pin2.MakeArgs), "NO_ICONV=YesPlease")
	opts2 := opts
	opts2.Pin = &pin2
	adm2, err := ProvisionGit(ctx, repoRoot, opts2)
	if err != nil {
		t.Fatalf("ProvisionGit(pin2): %v", err)
	}
	if adm2.Binary == ManagedGitBinaryPath(repoRoot, pin) {
		t.Fatalf("expected distinct generation path for modified recipe")
	}
	if _, err := os.Stat(ManagedGitBinaryPath(repoRoot, pin)); err != nil {
		t.Fatalf("previous generation was removed when recipe changed: %v", err)
	}

	// 5. Tampering with a cached generation or dirtying .ref/git is REFUSED rather than reset/rebuilt in place.
	extraFile := filepath.Join(ManagedGenerationDir(repoRoot, pin), "unexpected-file")
	if err := os.WriteFile(extraFile, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ProvisionGit(ctx, repoRoot, opts); !errors.Is(err, ErrRefused) {
		t.Fatalf("tampered generation = %v, want ErrRefused", err)
	}
	if _, err := AdmitGitBinary(ctx, noEnv, repoRoot, pin, stubLibc(pin.Libc)); !errors.Is(err, ErrRefused) {
		t.Fatalf("runtime AdmitGitBinary on tampered generation = %v, want ErrRefused", err)
	}

	if err := os.WriteFile(filepath.Join(repoRoot, ".ref", "git", "DIRTY"), []byte("dirty"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ProvisionSource(ctx, repoRoot, opts); !errors.Is(err, ErrRefused) {
		t.Fatalf("dirty .ref/git = %v, want ErrRefused", err)
	}
}
