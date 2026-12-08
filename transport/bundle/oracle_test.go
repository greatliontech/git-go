//go:build gitgo_oracle

package bundle_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleBundleV2V3AndListInteropWithNativeGit(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-bundle-signature",
		"REQ-carrier-bundle-v2",
		"REQ-carrier-bundle-v3",
		"REQ-carrier-bundle-format",
		"REQ-carrier-bundle-filter",
		"REQ-carrier-bundle-prerequisites",
		"REQ-carrier-bundle-refs",
		"REQ-carrier-bundle-pack",
		"REQ-carrier-bundle-list",
		"REQ-carrier-bundle-fetch",
		"REQ-carrier-bundle-write",
		"REQ-carrier-native",
		"REQ-transport-client-bundle-list",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	for _, tc := range []struct {
		name string
		fmt  object.Format
		ver  string
	}{
		{"sha1-v2", object.SHA1, "2"},
		{"sha1-v3", object.SHA1, "3"},
		{"sha256-v3", object.SHA256, "3"},
	} {
		repoDir := filepath.Join(t.TempDir(), "repo-"+tc.name)
		h.Run(ctx, "", "init", "--object-format="+tc.fmt.String(), "--initial-branch=main", repoDir)

		if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("commit 1\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		h.Run(ctx, repoDir, "add", "a.txt")
		h.Run(ctx, repoDir, "commit", "-m", "c1")
		c1Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
		c1ID, _ := object.ParseID(tc.fmt, c1Hex)
		h.Run(ctx, repoDir, "branch", "base", "HEAD")

		if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("commit 2\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		h.Run(ctx, repoDir, "add", "a.txt")
		h.Run(ctx, repoDir, "commit", "-m", "c2")
		c2Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
		c2ID, _ := object.ParseID(tc.fmt, c2Hex)

		// 1. Native `git bundle create` (full + incremental) -> `bundle.Unbundle` in git-go!
		baseBundlePath := filepath.Join(t.TempDir(), "base.bundle")
		incBundlePath := filepath.Join(t.TempDir(), "inc.bundle")
		h.Run(ctx, repoDir, "bundle", "create", "--version="+tc.ver, baseBundlePath, "refs/heads/base")
		h.Run(ctx, repoDir, "bundle", "create", "--version="+tc.ver, incBundlePath, "refs/heads/base..refs/heads/main")

		baseBytes, err := os.ReadFile(baseBundlePath)
		if err != nil {
			t.Fatalf("ReadFile(base): %v", err)
		}
		incBytes, err := os.ReadFile(incBundlePath)
		if err != nil {
			t.Fatalf("ReadFile(inc): %v", err)
		}

		dst := newBundleMemStore(tc.fmt)
		uOpts := bundle.DefaultUnbundleOptions()
		uOpts.Format = tc.fmt
		uOpts.Objects = dst
		uOpts.Store = dst

		if _, err := bundle.Unbundle(ctx, bytes.NewReader(baseBytes), uOpts); err != nil {
			t.Fatalf("[%s] Unbundle(native base.bundle): %v", tc.name, err)
		}
		incRes, err := bundle.Unbundle(ctx, bytes.NewReader(incBytes), uOpts)
		if err != nil {
			t.Fatalf("[%s] Unbundle(native inc.bundle): %v", tc.name, err)
		}
		if len(incRes.Header.Prerequisites) != 1 || incRes.Header.Prerequisites[0].ID != c1ID {
			t.Fatalf("[%s] unexpected incremental prerequisites: %+v", tc.name, incRes.Header.Prerequisites)
		}
		if ok, _ := dst.Has(ctx, c2ID); !ok {
			t.Fatalf("[%s] missing head commit %s after unbundling native bundles", tc.name, c2ID)
		}

		// 2. git-go `bundle.WriteBundle` (incremental with prerequisite c1) -> native `git bundle verify` & `git bundle list-heads`!
		wOpts := bundle.DefaultWriteOptions()
		wOpts.Objects = dst
		ver := bundle.Version2
		if tc.ver == "3" {
			ver = bundle.Version3
		}
		wOpts.Header = bundle.Header{
			Version:       ver,
			Format:        tc.fmt,
			Prerequisites: []bundle.Prerequisite{{ID: c1ID, Comment: "c1"}},
			Heads:         []bundle.Head{{ID: c2ID, Name: "refs/heads/main"}},
		}
		var outBuf bytes.Buffer
		if _, err := bundle.WriteBundle(ctx, &outBuf, wOpts); err != nil {
			t.Fatalf("[%s] WriteBundle: %v", tc.name, err)
		}
		gitgoBundlePath := filepath.Join(t.TempDir(), "from-gitgo.bundle")
		if err := os.WriteFile(gitgoBundlePath, outBuf.Bytes(), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		// Verify in a repo that holds c1!
		verifyRepo := filepath.Join(t.TempDir(), "verify-"+tc.name)
		h.Run(ctx, "", "init", "--object-format="+tc.fmt.String(), "--initial-branch=main", verifyRepo)
		h.Run(ctx, verifyRepo, "bundle", "unbundle", baseBundlePath)
		h.Run(ctx, verifyRepo, "update-ref", "refs/heads/base", c1Hex)
		h.Run(ctx, verifyRepo, "bundle", "verify", gitgoBundlePath)
		headsOut := h.RunTrimmed(ctx, verifyRepo, "bundle", "list-heads", gitgoBundlePath)
		if !strings.Contains(headsOut, c2Hex+" refs/heads/main") {
			t.Fatalf("[%s] native git bundle list-heads = %q, want %s refs/heads/main", tc.name, headsOut, c2Hex)
		}
		h.Run(ctx, verifyRepo, "bundle", "unbundle", gitgoBundlePath)
		h.Run(ctx, verifyRepo, "fsck", "--full")
	}

	// 3. Filtered v3 bundle (`--filter=blob:none`) created by native Git is parsed with FilterSpec=="blob:none"!
	filtRepo := filepath.Join(t.TempDir(), "filt-repo")
	h.Run(ctx, "", "init", "--initial-branch=main", filtRepo)
	_ = os.WriteFile(filepath.Join(filtRepo, "f.txt"), []byte("filtered blob\n"), 0o600)
	h.Run(ctx, filtRepo, "add", "f.txt")
	h.Run(ctx, filtRepo, "commit", "-m", "filtered")
	filtBundle := filepath.Join(t.TempDir(), "filtered.bundle")
	h.Run(ctx, filtRepo, "bundle", "create", "--version=3", filtBundle, "--filter=blob:none", "refs/heads/main")
	filtBytes, err := os.ReadFile(filtBundle)
	if err != nil {
		t.Fatalf("ReadFile(filtered): %v", err)
	}
	filtDst := newBundleMemStore(object.SHA1)
	filtOpts := bundle.DefaultUnbundleOptions()
	filtOpts.Format = object.SHA1
	filtOpts.Objects = filtDst
	filtOpts.Store = filtDst
	filtRes, err := bundle.Unbundle(ctx, bytes.NewReader(filtBytes), filtOpts)
	if err != nil {
		t.Fatalf("Unbundle(filtered): %v", err)
	}
	if !filtRes.MarkPromisor || filtRes.FilterSpec != "blob:none" {
		t.Fatalf("expected MarkPromisor=true FilterSpec=blob:none, got %+v", filtRes)
	}
}
