package gitdir_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCheckHeadSignatureBoundaries(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-head-signature",
		"REQ-repository-directory-ref-head-stub",
		"REQ-repository-directory-error-causes",
	)

	dir := t.TempDir()

	// Missing and directory paths return (false, nil).
	if ok, err := gitdir.CheckHeadSignature(filepath.Join(dir, "absent")); err != nil || ok {
		t.Fatalf("absent HEAD = (%v, %v), want (false, nil)", ok, err)
	}
	subDir := filepath.Join(dir, "head-dir")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if ok, err := gitdir.CheckHeadSignature(subDir); err != nil || ok {
		t.Fatalf("directory HEAD = (%v, %v), want (false, nil)", ok, err)
	}

	// Symlink signatures: "refs/..." passes (even when target does not exist or exceeds 255 bytes),
	// whereas "../refs/heads/main" or "HEAD" fails.
	validSym := filepath.Join(dir, "sym-valid")
	if err := os.Symlink("refs/heads/main", validSym); err != nil {
		t.Fatal(err)
	}
	if ok, err := gitdir.CheckHeadSignature(validSym); err != nil || !ok {
		t.Fatalf("symlink refs/heads/main = (%v, %v), want (true, nil)", ok, err)
	}

	longSym := filepath.Join(dir, "sym-long")
	if err := os.Symlink("refs/heads/"+strings.Repeat("a", 260), longSym); err != nil {
		t.Fatal(err)
	}
	if ok, err := gitdir.CheckHeadSignature(longSym); err != nil || !ok {
		t.Fatalf("long symlink refs/heads/... = (%v, %v), want (true, nil)", ok, err)
	}

	badSym := filepath.Join(dir, "sym-bad")
	if err := os.Symlink("HEAD", badSym); err != nil {
		t.Fatal(err)
	}
	if ok, err := gitdir.CheckHeadSignature(badSym); err != nil || ok {
		t.Fatalf("symlink HEAD = (%v, %v), want (false, nil)", ok, err)
	}

	cases := []struct {
		name string
		data []byte
		want bool
	}{
		{name: "standard_symref", data: []byte("ref: refs/heads/main\n"), want: true},
		{name: "no_space_symref", data: []byte("ref:refs/heads/main\n"), want: true},
		{name: "dummy_invalid_head", data: []byte(gitdir.DummyRecognitionHead), want: true},
		{name: "tabs_crlf_symref", data: []byte("ref: \t\r\nrefs/tags/v1\n"), want: true},
		{name: "vertical_tab_rejected", data: []byte("ref:\vrefs/heads/main\n"), want: false},
		{name: "form_feed_rejected", data: []byte("ref:\frefs/heads/main\n"), want: false},
		{name: "symref_to_root_rejected", data: []byte("ref: HEAD\n"), want: false},
		{name: "exact_255_boundary_pass", data: []byte("ref:" + strings.Repeat(" ", 246) + "refs/"), want: true},
		{name: "past_255_boundary_fail", data: []byte("ref:" + strings.Repeat(" ", 247) + "refs/heads/main"), want: false},
		{name: "hex_40_lower", data: []byte(strings.Repeat("a", 40) + "\n"), want: true},
		{name: "hex_40_upper_mixed", data: []byte(strings.Repeat("0123456789AbCdEf", 2) + "01234567"), want: true},
		{name: "hex_40_all_zero", data: []byte(strings.Repeat("0", 40)), want: true},
		{name: "hex_64_sha256", data: []byte(strings.Repeat("f", 64) + "\n"), want: true},
		{name: "hex_40_with_trailing_garbage", data: []byte(strings.Repeat("b", 40) + " extra garbage\x00"), want: true},
		{name: "hex_39_rejected", data: []byte(strings.Repeat("a", 39) + "\n"), want: false},
		{name: "hex_39_plus_nonhex_rejected", data: []byte(strings.Repeat("a", 39) + "g\n"), want: false},
		{name: "empty_rejected", data: nil, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := filepath.Join(t.TempDir(), "HEAD")
			if err := os.WriteFile(p, tc.data, 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := gitdir.CheckHeadSignature(p)
			if err != nil {
				t.Fatalf("CheckHeadSignature(%s) unexpected error: %v", tc.name, err)
			}
			if got != tc.want {
				t.Fatalf("CheckHeadSignature(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}

	// FIFO at HEAD path returns (false, nil) without blocking.
	fifoPath := filepath.Join(dir, "head-fifo")
	if err := fsio.MakeFIFO(fifoPath, 0o600); err == nil {
		if ok, err := gitdir.CheckHeadSignature(fifoPath); err != nil || ok {
			t.Fatalf("FIFO HEAD = (%v, %v), want (false, nil)", ok, err)
		}
	}

	// Overlong path (ENAMETOOLONG) and unreadable parent directory (EACCES on Lstat)
	// return (false, nil) rather than StorageFailureError.
	overlongPath := filepath.Join(dir, strings.Repeat("x", 4096), "HEAD")
	if ok, err := gitdir.CheckHeadSignature(overlongPath); err != nil || ok {
		t.Fatalf("ENAMETOOLONG HEAD = (%v, %v), want (false, nil)", ok, err)
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		noPermDir := filepath.Join(dir, "unreadable-dotgit")
		if err := os.MkdirAll(noPermDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(noPermDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(noPermDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(noPermDir, 0o755) })
		if ok, err := gitdir.CheckHeadSignature(filepath.Join(noPermDir, "HEAD")); err != nil || ok {
			t.Fatalf("unreadable dir HEAD = (%v, %v), want (false, nil)", ok, err)
		}
	}
}

func TestCheckHeadSignatureProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.SliceOfN(rapid.Byte(), 0, 300).Draw(rt, "raw")
		p := filepath.Join(t.TempDir(), "HEAD")
		if err := os.WriteFile(p, raw, 0o644); err != nil {
			rt.Fatal(err)
		}

		got, err := gitdir.CheckHeadSignature(p)
		if err != nil {
			rt.Fatalf("CheckHeadSignature error: %v", err)
		}

		window := raw
		if len(window) > 255 {
			window = window[:255]
		}
		want := false
		if rest, ok := bytes.CutPrefix(window, []byte("ref:")); ok {
			i := 0
			for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == '\n' || rest[i] == '\r') {
				i++
			}
			if bytes.HasPrefix(rest[i:], []byte("refs/")) {
				want = true
			}
		}
		if !want && len(window) >= 40 {
			allHex := true
			for i := range 40 {
				b := window[i]
				if (b < '0' || b > '9') && (b < 'a' || b > 'f') && (b < 'A' || b > 'F') {
					allHex = false
					break
				}
			}
			want = allHex
		}

		if got != want {
			rt.Fatalf("CheckHeadSignature(%x) = %v, want %v", raw, got, want)
		}
	})
}

func TestIsRecognizedGitDirGitFileAndCommonDir(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-recognise",
		"REQ-repository-directory-common",
		"REQ-repository-directory-gitfile",
		"REQ-repository-directory-gitfile-invalid",
	)

	root := t.TempDir()
	gitDir := filepath.Join(root, "repo.git")
	if err := os.MkdirAll(filepath.Join(gitDir, "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(gitDir, "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if ok, err := gitdir.IsRecognizedGitDir(gitDir, "", ""); err != nil || !ok {
		t.Fatalf("IsRecognizedGitDir(standard) = (%v, %v), want (true, nil)", ok, err)
	}

	// Executable non-directory objects/refs accepted at recognition stage (`REQ-repository-directory-recognise`).
	execGitDir := filepath.Join(root, "exec-files.git")
	if err := os.MkdirAll(execGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execGitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execGitDir, "objects"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execGitDir, "refs"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if ok, err := gitdir.IsRecognizedGitDir(execGitDir, "", ""); err != nil || !ok {
		t.Fatalf("IsRecognizedGitDir(executable regular files) = (%v, %v), want (true, nil)", ok, err)
	}

	// Non-executable regular file at objects fails recognition cleanly.
	if err := os.Chmod(filepath.Join(execGitDir, "objects"), 0o644); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() > 0 {
		if ok, err := gitdir.IsRecognizedGitDir(execGitDir, "", ""); err != nil || ok {
			t.Fatalf("IsRecognizedGitDir(non-executable regular file) = (%v, %v), want (false, nil)", ok, err)
		}
	}

	// ResolveCommonDir: absent vs relative vs absolute vs malformed.
	common, hasFile, err := gitdir.ResolveCommonDir(gitDir)
	if err != nil || hasFile || common != filepath.Clean(gitDir) {
		t.Fatalf("ResolveCommonDir(absent) = (%q, %v, %v)", common, hasFile, err)
	}
	wtGitDir := filepath.Join(gitDir, "worktrees", "wt1")
	if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte("ref: refs/heads/feat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	common, hasFile, err = gitdir.ResolveCommonDir(wtGitDir)
	if err != nil || !hasFile || common != filepath.Clean(gitDir) {
		t.Fatalf("ResolveCommonDir(relative) = (%q, %v, %v), want %q", common, hasFile, err, gitDir)
	}
	if ok, err := gitdir.IsRecognizedGitDir(wtGitDir, "", ""); err != nil || !ok {
		t.Fatalf("IsRecognizedGitDir(linked worktree via commondir) = (%v, %v), want (true, nil)", ok, err)
	}

	// ReadGitFile: absent, directory, valid relative/absolute, max size, invalid syntax, embedded newline/NUL, FIFO.
	if _, _, err := gitdir.ReadGitFile(filepath.Join(root, "no-such-gitfile")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadGitFile(absent) = %v, want os.ErrNotExist", err)
	}
	if target, isDir, err := gitdir.ReadGitFile(gitDir); err != nil || !isDir || target != "" {
		t.Fatalf("ReadGitFile(dir) = (%q, %v, %v), want (\"\", true, nil)", target, isDir, err)
	}

	wtRoot := filepath.Join(root, "wt")
	if err := os.MkdirAll(wtRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	gitFile := filepath.Join(wtRoot, ".git")
	if err := os.WriteFile(gitFile, []byte("gitdir: ../repo.git\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	target, isDir, err := gitdir.ReadGitFile(gitFile)
	if err != nil || isDir || target != filepath.Clean(gitDir) {
		t.Fatalf("ReadGitFile(relative) = (%q, %v, %v), want %q", target, isDir, err, gitDir)
	}

	// Exact MaxGitFileBytes passes; MaxGitFileBytes + 1 fails with ErrCorrupt.
	exactLenTarget := "/" + strings.Repeat("a", gitdir.MaxGitFileBytes-len("gitdir: ")-1-1) + "\n"
	exactContent := []byte("gitdir: " + exactLenTarget)
	if len(exactContent) != gitdir.MaxGitFileBytes {
		t.Fatalf("constructed length = %d, want %d", len(exactContent), gitdir.MaxGitFileBytes)
	}
	exactPath := filepath.Join(root, "exact.gitfile")
	if err := os.WriteFile(exactPath, exactContent, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := gitdir.ReadGitFile(exactPath); err != nil {
		t.Fatalf("ReadGitFile(MaxGitFileBytes) unexpected error: %v", err)
	}

	tooBigPath := filepath.Join(root, "toobig.gitfile")
	if err := os.WriteFile(tooBigPath, append(exactContent, 'x'), 0o644); err != nil {
		t.Fatal(err)
	}
	var cErr *gitdir.CorruptError
	if _, _, err := gitdir.ReadGitFile(tooBigPath); !errors.Is(err, gitdir.ErrCorrupt) || !errors.As(err, &cErr) || cErr.Path != tooBigPath {
		t.Fatalf("ReadGitFile(MaxGitFileBytes+1) = %v, want CorruptError naming %q", err, tooBigPath)
	}

	for _, bad := range []struct {
		name string
		raw  []byte
	}{
		{name: "missing_prefix", raw: []byte("notgitdir: /path\n")},
		{name: "empty_target", raw: []byte("gitdir: \r\n")},
		{name: "embedded_newline", raw: []byte("gitdir: /a\n/b\n")},
		{name: "embedded_nul", raw: []byte("gitdir: /a\x00b\n")},
	} {
		t.Run(bad.name, func(t *testing.T) {
			t.Parallel()
			p := filepath.Join(t.TempDir(), ".git")
			if err := os.WriteFile(p, bad.raw, 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, err := gitdir.ReadGitFile(p)
			var ce *gitdir.CorruptError
			if !errors.Is(err, gitdir.ErrCorrupt) || !errors.As(err, &ce) || ce.Path != p {
				t.Fatalf("ReadGitFile(%s) = %v, want CorruptError naming %q", bad.name, err, p)
			}
		})
	}

	fifoGit := filepath.Join(root, "fifo.gitfile")
	if err := fsio.MakeFIFO(fifoGit, 0o600); err == nil {
		var ce *gitdir.CorruptError
		if _, _, err := gitdir.ReadGitFile(fifoGit); !errors.Is(err, gitdir.ErrCorrupt) || !errors.As(err, &ce) || ce.Path != fifoGit {
			t.Fatalf("ReadGitFile(FIFO) = %v, want CorruptError naming %q", err, fifoGit)
		}
	}
}
