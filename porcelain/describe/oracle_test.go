//go:build gitgo_oracle

package describe_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	pdescribe "github.com/greatliontech/git-go/porcelain/describe"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleDescribeWorktreeDirtyAndReadOnlyIndex(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-describe-worktree", "REQ-describe-worktree-read-only")
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	repoDir := t.TempDir()
	h.Run(ctx, repoDir, "init", "--initial-branch=main")
	h.Run(ctx, repoDir, "config", "user.name", "Oracle User")
	h.Run(ctx, repoDir, "config", "user.email", "oracle@example.com")

	filePath := filepath.Join(repoDir, "tracked.txt")
	if err := os.WriteFile(filePath, []byte("clean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repoDir, "add", "tracked.txt")
	h.Run(ctx, repoDir, "commit", "-m", "initial")
	h.Run(ctx, repoDir, "tag", "-a", "-m", "release", "v2.0.0")

	// Touch tracked.txt's mtime WITHOUT changing its content so `.git/index` stat cache is stale!
	future := time.Now().Add(10 * time.Minute)
	if err := os.Chtimes(filePath, future, future); err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(repoDir, ".git", "index")
	indexBytesBefore, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}

	repo, err := gitdir.Open(ctx, filepath.Join(repoDir, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repo) }()
	wt, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}

	dOpts := pdescribe.DefaultWorktreeOptions()
	dOpts.CheckDirty = true
	cleanRes, err := pdescribe.Worktree(ctx, wt, dOpts)
	if err != nil || cleanRes.Identifier != "v2.0.0" {
		t.Fatalf("DescribeWorktree(stat-dirty, content-clean) = (%+v, %v), want v2.0.0", cleanRes, err)
	}
	indexBytesAfter, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(indexBytesBefore, indexBytesAfter) {
		t.Fatalf(".git/index bytes were mutated by read-only DescribeWorktree")
	}

	// Now modify tracked.txt and verify exact parity with `git describe --dirty`!
	if err := os.WriteFile(filePath, []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirtyRes, err := pdescribe.Worktree(ctx, wt, dOpts)
	if err != nil {
		t.Fatalf("DescribeWorktree(dirty): %v", err)
	}
	oracleDirty := strings.TrimSpace(string(h.Run(ctx, repoDir, "describe", "--dirty")))
	if dirtyRes.Identifier != oracleDirty || oracleDirty != "v2.0.0-dirty" {
		t.Fatalf("git-go=%q oracle=%q", dirtyRes.Identifier, oracleDirty)
	}
}
