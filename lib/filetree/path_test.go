package filetree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

func TestAdmissionPrecedenceConformance(t *testing.T) {
	t.Parallel()

	badPaths := []string{
		"",
		"/abs",
		"../up",
		"a/../b",
		"a/./b",
		"a//b",
		"trailing/",
		"nul\x00byte",
	}

	for _, fac := range bothTreeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			t.Parallel()
			tr := fac.open(t)

			cancelledCtx, cancel := context.WithCancel(context.Background())
			cancel()
			deadlineCtx, cancelDL := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancelDL()

			for _, bad := range badPaths {
				_, err := tr.ReadFile(cancelledCtx, bad)
				if !errors.Is(err, ErrOutsideRoot) {
					t.Fatalf("ReadFile(%q) with cancelled ctx: got %v, want ErrOutsideRoot", bad, err)
				}
				var outErr *OutsideRootError
				if !errors.As(err, &outErr) || outErr.Path != bad {
					t.Fatalf("OutsideRootError path mismatch: got %+v, want %q", outErr, bad)
				}

				// Invalid path beats nil stream reader AND cancelled context.
				if err := tr.WriteStream(cancelledCtx, bad, nil, WriteOptions{}); !errors.Is(err, ErrOutsideRoot) {
					t.Fatalf("WriteStream(%q, nil) with cancelled ctx = %v, want ErrOutsideRoot", bad, err)
				}
				if err := tr.PublishStream(cancelledCtx, bad, nil, WriteOptions{}); !errors.Is(err, ErrOutsideRoot) {
					t.Fatalf("PublishStream(%q, nil) with cancelled ctx = %v, want ErrOutsideRoot", bad, err)
				}
			}

			// Given a valid tree path, cancelled context beats payload/target validation (REQ-filesystem-cancel).
			if err := tr.WriteStream(cancelledCtx, "valid/file.txt", nil, WriteOptions{}); !errors.Is(err, context.Canceled) {
				t.Fatalf("WriteStream(valid, nil) with cancelled ctx = %v, want context.Canceled", err)
			}
			if err := tr.PublishStream(cancelledCtx, "valid/file.txt", nil, WriteOptions{}); !errors.Is(err, context.Canceled) {
				t.Fatalf("PublishStream(valid, nil) with cancelled ctx = %v, want context.Canceled", err)
			}
			for _, badTarget := range []string{"", "bad\x00target"} {
				if err := tr.PutSymlink(cancelledCtx, "valid_link", badTarget, false); !errors.Is(err, context.Canceled) {
					t.Fatalf("PutSymlink(%q) with cancelled ctx = %v, want context.Canceled", badTarget, err)
				}
			}

			// Valid path + live context + invalid stream/symlink payload fails as ErrStorageFailure before mutating storage.
			liveCtx := context.Background()
			if err := tr.WriteStream(liveCtx, "valid/file.txt", nil, WriteOptions{}); !errors.Is(err, ErrStorageFailure) {
				t.Fatalf("WriteStream(valid, nil) with live ctx = %v, want ErrStorageFailure", err)
			}
			if err := tr.PublishStream(liveCtx, "valid/file.txt", nil, WriteOptions{}); !errors.Is(err, ErrStorageFailure) {
				t.Fatalf("PublishStream(valid, nil) with live ctx = %v, want ErrStorageFailure", err)
			}
			for _, badTarget := range []string{"", "bad\x00target"} {
				if err := tr.PutSymlink(liveCtx, "valid_link", badTarget, false); !errors.Is(err, ErrStorageFailure) {
					t.Fatalf("PutSymlink(%q) with live ctx = %v, want ErrStorageFailure", badTarget, err)
				}
			}

			if _, err := tr.ReadFile(cancelledCtx, "valid/file.txt"); !errors.Is(err, context.Canceled) {
				t.Fatalf("ReadFile with cancelled ctx: got %v, want context.Canceled", err)
			}
			if _, err := tr.ReadFile(deadlineCtx, "valid/file.txt"); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("ReadFile with expired deadline: got %v, want context.DeadlineExceeded", err)
			}
		})
	}
}

func TestConfinementAndSymlinksConformance(t *testing.T) {
	t.Parallel()

	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("outside-secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, fac := range bothTreeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			tr := fac.open(t)

			if err := tr.MkdirAll(ctx, "real/sub"); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := tr.AddFile(ctx, "real/sub/hello.txt", []byte("in-root"), WriteOptions{}); err != nil {
				t.Fatalf("AddFile: %v", err)
			}

			if err := tr.PutSymlink(ctx, "esc_rel", "../outside", false); err != nil {
				t.Fatalf("PutSymlink esc_rel: %v", err)
			}
			if err := tr.PutSymlink(ctx, "esc_nested", "real/../../outside", false); err != nil {
				t.Fatalf("PutSymlink esc_nested: %v", err)
			}
			if err := tr.PutSymlink(ctx, "esc_abs", outsideDir, false); err != nil {
				t.Fatalf("PutSymlink esc_abs: %v", err)
			}
			if err := tr.PutSymlink(ctx, "final_out", outsideSecret, false); err != nil {
				t.Fatalf("PutSymlink final_out: %v", err)
			}
			if err := tr.PutSymlink(ctx, "in_link", "real/sub", false); err != nil {
				t.Fatalf("PutSymlink in_link: %v", err)
			}
			if err := tr.PutSymlink(ctx, "loop_a", "loop_b", false); err != nil {
				t.Fatalf("PutSymlink loop_a: %v", err)
			}
			if err := tr.PutSymlink(ctx, "loop_b", "loop_a", false); err != nil {
				t.Fatalf("PutSymlink loop_b: %v", err)
			}

			for _, p := range []string{
				"esc_rel/secret.txt",
				"esc_nested/secret.txt",
				"esc_abs/secret.txt",
			} {
				if _, err := tr.Lstat(ctx, p); !errors.Is(err, ErrOutsideRoot) {
					t.Fatalf("Lstat(%q) = %v, want ErrOutsideRoot", p, err)
				}
				if _, err := tr.ReadFile(ctx, p); !errors.Is(err, ErrOutsideRoot) {
					t.Fatalf("ReadFile(%q) = %v, want ErrOutsideRoot", p, err)
				}
				if _, err := tr.ReadDir(ctx, p); !errors.Is(err, ErrOutsideRoot) {
					t.Fatalf("ReadDir(%q) = %v, want ErrOutsideRoot", p, err)
				}
			}

			got, err := tr.ReadFile(ctx, "in_link/hello.txt")
			if err != nil || string(got) != "in-root" {
				t.Fatalf("ReadFile through in-root symlink = (%q, %v), want in-root", got, err)
			}

			if err := tr.AddFile(ctx, "in_link/new.txt", []byte("no"), WriteOptions{}); !errors.Is(err, ErrOutsideRoot) {
				t.Fatalf("AddFile through leading symlink = %v, want ErrOutsideRoot", err)
			}
			if err := tr.WriteStream(ctx, "in_link/new2.txt", strings.NewReader("no"), WriteOptions{}); !errors.Is(err, ErrOutsideRoot) {
				t.Fatalf("WriteStream through leading symlink = %v, want ErrOutsideRoot", err)
			}
			if err := tr.PublishFile(ctx, "in_link/hello.txt", []byte("no"), WriteOptions{}); !errors.Is(err, ErrOutsideRoot) {
				t.Fatalf("PublishFile through leading symlink = %v, want ErrOutsideRoot", err)
			}
			if err := tr.PublishStream(ctx, "in_link/hello.txt", strings.NewReader("no"), WriteOptions{}); !errors.Is(err, ErrOutsideRoot) {
				t.Fatalf("PublishStream through leading symlink = %v, want ErrOutsideRoot", err)
			}
			if err := tr.MkdirAll(ctx, "in_link/childdir"); !errors.Is(err, ErrOutsideRoot) {
				t.Fatalf("MkdirAll through leading symlink = %v, want ErrOutsideRoot", err)
			}
			if err := tr.Remove(ctx, "in_link/hello.txt"); !errors.Is(err, ErrOutsideRoot) {
				t.Fatalf("Remove through leading symlink = %v, want ErrOutsideRoot", err)
			}
			if _, err := tr.SetModTime(ctx, "in_link/hello.txt", time.Unix(1700000000, 0)); !errors.Is(err, ErrOutsideRoot) {
				t.Fatalf("SetModTime through leading symlink = %v, want ErrOutsideRoot", err)
			}

			info, err := tr.Lstat(ctx, "final_out")
			if err != nil || info.Kind != KindSymlink {
				t.Fatalf("Lstat(final_out) = (%+v, %v), want KindSymlink", info, err)
			}
			target, err := tr.Readlink(ctx, "final_out")
			if err != nil || target != outsideSecret {
				t.Fatalf("Readlink(final_out) = (%q, %v), want %q", target, err, outsideSecret)
			}
			if _, err := tr.Open(ctx, "final_out"); !errors.Is(err, ErrNoEntry) {
				t.Fatalf("Open(final_out) = %v, want ErrNoEntry", err)
			}
			if _, err := tr.ReadDir(ctx, "in_link"); !errors.Is(err, ErrNoEntry) {
				t.Fatalf("ReadDir(final symlink) = %v, want ErrNoEntry", err)
			}
			if err := tr.MkdirAll(ctx, "in_link"); !errors.Is(err, ErrEntryExists) {
				t.Fatalf("MkdirAll(final symlink) = %v, want ErrEntryExists", err)
			}
			if err := tr.PublishFile(ctx, "final_out", []byte("local-replacement"), WriteOptions{}); err != nil {
				t.Fatalf("PublishFile over final symlink: %v", err)
			}
			outsideBytes, err := os.ReadFile(outsideSecret)
			if err != nil || string(outsideBytes) != "outside-secret" {
				t.Fatalf("outsideSecret modified: %q (%v)", outsideBytes, err)
			}
			localBytes, err := tr.ReadFile(ctx, "final_out")
			if err != nil || string(localBytes) != "local-replacement" {
				t.Fatalf("local final_out = %q (%v)", localBytes, err)
			}

			if _, err := tr.ReadFile(ctx, "loop_a/x"); !errors.Is(err, ErrNoEntry) {
				t.Fatalf("ReadFile(loop_a/x) = %v, want ErrNoEntry", err)
			}
		})
	}
}

func referenceValidPath(path string, allowRoot bool) bool {
	if path == "" {
		return allowRoot
	}
	if strings.IndexByte(path, 0) >= 0 {
		return false
	}
	if path[0] == '/' || path[len(path)-1] == '/' {
		return false
	}
	for seg := range strings.SplitSeq(path, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func TestRapidValidatePathProperties(t *testing.T) {
	t.Parallel()

	segGen := rapid.SampledFrom([]string{
		"", ".", "..", "a", "b", ".git", "..hidden", "sub", "bad\x00seg",
	})

	rapid.Check(t, func(t *rapid.T) {
		allowRoot := rapid.Bool().Draw(t, "allowRoot")
		parts := rapid.SliceOfN(segGen, 0, 5).Draw(t, "parts")
		leadSlash := rapid.Bool().Draw(t, "leadSlash")
		trailSlash := rapid.Bool().Draw(t, "trailSlash")

		p := strings.Join(parts, "/")
		if leadSlash {
			p = "/" + p
		}
		if trailSlash {
			p = p + "/"
		}

		segs, err := ValidatePath(p, allowRoot)
		wantOK := referenceValidPath(p, allowRoot)
		if wantOK {
			if err != nil {
				t.Fatalf("ValidatePath(%q, allowRoot=%v) = %v, want nil", p, allowRoot, err)
			}
			if p == "" && len(segs) != 0 {
				t.Fatalf("ValidatePath(\"\") segs = %v, want empty", segs)
			}
			if p != "" && !slices.Equal(segs, strings.Split(p, "/")) {
				t.Fatalf("ValidatePath(%q) segs = %v, want %v", p, segs, strings.Split(p, "/"))
			}
		}
		if !wantOK {
			var outErr *OutsideRootError
			if !errors.Is(err, ErrOutsideRoot) || !errors.As(err, &outErr) || outErr.Path != p {
				t.Fatalf("ValidatePath(%q, allowRoot=%v) = %v, want *OutsideRootError{Path:%q}", p, allowRoot, err, p)
			}
		}
	})
}

func TestExcludeTopLevelEntryAcrossSymlinkHops(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if _, err := OpenOS(t.TempDir(), OSOptions{ExcludeTopLevelEntry: "a/b"}); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("OpenOS(invalid ExcludeTopLevelEntry) = %v, want ErrOutsideRoot", err)
	}

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git", "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	osTree, err := OpenOS(dir, OSOptions{
		ExcludeTopLevelEntry:   ".git",
		CaseInsensitiveExclude: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = osTree.Close() })

	memRaw := NewMem(MemOptions{})
	if err := memRaw.AddFile(ctx, ".git/HEAD", []byte("ref: refs/heads/main\n"), WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	memConfigured := NewMem(MemOptions{
		ExcludeTopLevelEntry:   ".git",
		CaseInsensitiveExclude: true,
	})
	// Seed simulated admin dir directly via internal map on memConfigured before testing public operations.
	memConfigured.mu.Lock()
	gitDirNode := memConfigured.newNodeLocked(KindDirectory, memConfigured.now())
	headNode := memConfigured.newNodeLocked(KindRegular, memConfigured.now())
	headNode.data = []byte("ref: refs/heads/main\n")
	gitDirNode.children["HEAD"] = headNode
	memConfigured.root.children[".git"] = gitDirNode
	memConfigured.mu.Unlock()

	for _, tc := range []struct {
		name string
		tr   Tree
	}{
		{"os", osTree},
		{"mem", memConfigured},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := tc.tr
			if err := tr.AddFile(ctx, "sub/.git/HEAD", []byte("nested\n"), WriteOptions{CreateParents: true}); err != nil {
				t.Fatalf("nested sub/.git AddFile: %v", err)
			}
			if err := tr.PutSymlink(ctx, "gitlink", ".git", false); err != nil {
				t.Fatalf("PutSymlink(gitlink -> .git): %v", err)
			}
			if err := tr.PutSymlink(ctx, "gitlink_ci", ".GiT", false); err != nil {
				t.Fatalf("PutSymlink(gitlink_ci -> .GiT): %v", err)
			}
			if err := tr.PutSymlink(ctx, "dirlink", ".", false); err != nil {
				t.Fatalf("PutSymlink(dirlink -> .): %v", err)
			}
			if err := tr.PutSymlink(ctx, "sub/back", "..", false); err != nil {
				t.Fatalf("PutSymlink(sub/back -> ..): %v", err)
			}

			// Tracked symlinks themselves remain inspectable via non-following Lstat/Readlink.
			if _, err := tr.Lstat(ctx, "gitlink"); err != nil {
				t.Fatalf("Lstat(gitlink): %v", err)
			}
			if tgt, err := tr.Readlink(ctx, "gitlink"); err != nil || tgt != ".git" {
				t.Fatalf("Readlink(gitlink) = (%q, %v)", tgt, err)
			}
			// Nested sub/.git remains accessible.
			if got, err := tr.ReadFile(ctx, "sub/.git/HEAD"); err != nil || string(got) != "nested\n" {
				t.Fatalf("ReadFile(sub/.git/HEAD) = (%q, %v)", got, err)
			}
			// Root ReadDir hides .git.
			rootEnts, err := tr.ReadDir(ctx, "")
			if err != nil {
				t.Fatalf("ReadDir(root): %v", err)
			}
			for _, e := range rootEnts {
				if strings.EqualFold(e.Name, ".git") {
					t.Fatalf("root ReadDir exposed %q", e.Name)
				}
			}

			// Direct and symlink-hop paths targeting top-level .git fail with ErrOutsideRoot.
			for _, blocked := range []string{
				".git",
				".git/HEAD",
				".GIT/HEAD",
				"gitlink/HEAD",
				"gitlink_ci/HEAD",
				"dirlink/.git",
				"dirlink/.git/HEAD",
				"dirlink/.GiT/HEAD",
				"sub/back/.git",
				"sub/back/.git/HEAD",
			} {
				if _, err := tr.Lstat(ctx, blocked); !errors.Is(err, ErrOutsideRoot) {
					t.Fatalf("Lstat(%q) = %v, want ErrOutsideRoot", blocked, err)
				}
				if _, err := tr.ReadFile(ctx, blocked); !errors.Is(err, ErrOutsideRoot) {
					t.Fatalf("ReadFile(%q) = %v, want ErrOutsideRoot", blocked, err)
				}
			}
			if err := tr.PublishFile(ctx, ".git/HEAD", []byte("x"), WriteOptions{}); !errors.Is(err, ErrOutsideRoot) {
				t.Fatalf("PublishFile(.git/HEAD) = %v, want ErrOutsideRoot", err)
			}
		})
	}

	// VerifyExcludedTopLevel enforces identical hop-by-hop exclusion on an unconfigured Reader (for OpenTree callers).
	_ = memRaw.PutSymlink(ctx, "gitlink", ".git", false)
	_ = memRaw.PutSymlink(ctx, "dirlink", ".", false)
	for _, blocked := range []string{".git", ".GIT/HEAD", "gitlink/HEAD", "dirlink/.git", "dirlink/.GiT/HEAD"} {
		if err := VerifyExcludedTopLevel(ctx, memRaw, blocked, ".git", true); !errors.Is(err, ErrOutsideRoot) {
			t.Fatalf("VerifyExcludedTopLevel(%q) = %v, want ErrOutsideRoot", blocked, err)
		}
	}
	for _, allowed := range []string{"", "gitlink", "sub/.git/HEAD", "missing/leaf.txt"} {
		if err := VerifyExcludedTopLevel(ctx, memRaw, allowed, ".git", true); err != nil {
			t.Fatalf("VerifyExcludedTopLevel(%q) = %v, want nil", allowed, err)
		}
	}
}
