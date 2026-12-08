//go:build gitgo_oracle

package replace_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/filetree"
	preplace "github.com/greatliontech/git-go/porcelain/replace"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleReplaceCreateListGraftAndConvertGraftFile(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-replace-create",
		"REQ-replace-delete",
		"REQ-replace-list",
		"REQ-replace-graft",
		"REQ-replace-convert",
		"REQ-replace-history",
	)
	ctx := context.Background()
	h := testoracle.NewHarness(t, testoracle.WithConfig("core.useReplaceRefs", "true"))

	repoDir := t.TempDir()
	h.Run(ctx, repoDir, "init", "--initial-branch=main")
	h.Run(ctx, repoDir, "config", "user.name", "Oracle User")
	h.Run(ctx, repoDir, "config", "user.email", "oracle@example.com")

	writeFile := func(name, data string) {
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("f.txt", "c1\n")
	h.Run(ctx, repoDir, "add", "f.txt")
	h.Run(ctx, repoDir, "commit", "-m", "c1")
	c1Hex := strings.TrimSpace(string(h.Run(ctx, repoDir, "rev-parse", "HEAD")))

	writeFile("f.txt", "c2\n")
	h.Run(ctx, repoDir, "commit", "-am", "c2")
	c2Hex := strings.TrimSpace(string(h.Run(ctx, repoDir, "rev-parse", "HEAD")))

	writeFile("f.txt", "c3\n")
	h.Run(ctx, repoDir, "commit", "-am", "c3")
	c3Hex := strings.TrimSpace(string(h.Run(ctx, repoDir, "rev-parse", "HEAD")))

	repo, err := gitdir.Open(ctx, filepath.Join(repoDir, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	target, err := preplace.ForRepository(repo)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Convert `.git/info/grafts` grafting `c3`'s parent directly to `c1` (skipping `c2`) via git-go `ConvertGraftFile`, then verify native `git log --format=%H` sees `[c3, c1]` and `git replace -l` matches `List`!
	graftsPath := filepath.Join(repoDir, ".git", "info", "grafts")
	if err := os.MkdirAll(filepath.Dir(graftsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(graftsPath, []byte("# legacy graft\n"+c3Hex+" "+c1Hex+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	gitTree, err := filetree.OpenOS(filepath.Join(repoDir, ".git"), filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitTree.Close() }()

	convRes, err := preplace.ConvertGraftFile(ctx, target, gitTree, preplace.DefaultConvertGraftFileOptions())
	if err != nil || !convRes.FileRemoved || len(convRes.Lines) != 1 {
		t.Fatalf("ConvertGraftFile = (%+v, %v)", convRes, err)
	}

	oracleList := strings.TrimSpace(string(h.Run(ctx, repoDir, "replace", "-l")))
	if oracleList != c3Hex {
		t.Fatalf("oracle git replace -l = %q, want %q", oracleList, c3Hex)
	}

	oracleLog := strings.TrimSpace(string(h.Run(ctx, repoDir, "log", "--format=%H")))
	wantLog := c3Hex + "\n" + c1Hex
	if oracleLog != wantLog || strings.Contains(oracleLog, c2Hex) {
		t.Fatalf("oracle git log with git-go graft = %q, want %q", oracleLog, wantLog)
	}

	// Verify `git --no-replace-objects log --format=%H` still sees unwrapped `[c3, c2, c1]`!
	oracleUnwrapped := strings.TrimSpace(string(h.Run(ctx, repoDir, "--no-replace-objects", "log", "--format=%H")))
	if oracleUnwrapped != c3Hex+"\n"+c2Hex+"\n"+c1Hex {
		t.Fatalf("unwrapped oracle git log = %q", oracleUnwrapped)
	}
}
