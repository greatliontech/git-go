//go:build gitgo_oracle

package blame_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	pblame "github.com/greatliontech/git-go/porcelain/blame"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleBlameWorktreeUncommittedAndCleanFilterParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-blame-uncommitted", "REQ-blame-native")
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	repoDir := t.TempDir()
	h.Run(ctx, repoDir, "init", "--initial-branch=main")
	h.Run(ctx, repoDir, "config", "user.name", "Oracle User")
	h.Run(ctx, repoDir, "config", "user.email", "oracle@example.com")
	h.Run(ctx, repoDir, "config", "core.autocrlf", "true")

	if err := os.WriteFile(filepath.Join(repoDir, "f.txt"), []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repoDir, "add", "f.txt")
	h.Run(ctx, repoDir, "commit", "-m", "c1")
	c1Hex := strings.TrimSpace(string(h.Run(ctx, repoDir, "rev-parse", "HEAD")))

	// Write CRLF working-tree file where line 1 ("alpha\r\n") normalizes to c1's "alpha\n" and line 2 ("gamma\r\n") is uncommitted!
	if err := os.WriteFile(filepath.Join(repoDir, "f.txt"), []byte("alpha\r\ngamma\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	oracleOut := string(h.Run(ctx, repoDir, "blame", "--porcelain", "f.txt"))
	if !strings.Contains(oracleOut, c1Hex+" 1 1 1\n") || !strings.Contains(oracleOut, strings.Repeat("0", 40)+" 2 2 1\n") {
		t.Fatalf("unexpected oracle blame --porcelain:\n%s", oracleOut)
	}

	cleanCRLF := worktree.FilterFunc(func(_ context.Context, _ worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		raw, rErr := io.ReadAll(src)
		if rErr != nil {
			return nil, rErr
		}
		return io.NopCloser(bytes.NewReader(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")))), nil
	})
	openOpts := gitdir.DefaultOpenOptions()
	openOpts.Filter = cleanCRLF
	repo, err := gitdir.Open(ctx, filepath.Join(repoDir, ".git"), openOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repo) }()
	wt, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}

	target, err := pblame.ForWorktree(wt)
	if err != nil {
		t.Fatal(err)
	}

	res, err := pblame.Worktree(ctx, target, pblame.WorktreeRequest{
		Path:    "f.txt",
		Options: pblame.DefaultWorktreeOptions(),
	})
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	if len(res.Ranges) != 2 || res.Ranges[0].CommitID.String() != c1Hex || !res.Ranges[1].Uncommitted || res.Ranges[1].CommitID.IsSet() {
		t.Fatalf("git-go Worktree = %+v, want [c1, uncommitted]", res.Ranges)
	}
}
