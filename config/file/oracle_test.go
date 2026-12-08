//go:build gitgo_oracle

package file_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestFileStoreOracleNativeInteroperation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-native-write", "REQ-config-native-read")

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, t.TempDir(), "init", repoDir)

	gitDir := filepath.Join(repoDir, ".git")
	targetPath := filepath.Join(gitDir, "config")

	_, err := cfgfile.EditFile(ctx, targetPath, cfgfile.EditOptions{
		LockfilePID: true,
		PID:         os.Getpid(),
	},
		config.EditOp{
			Kind:    config.EditSet,
			Key:     config.MustNewKey("user", "", "name"),
			Value:   "Grace Hopper",
			Comment: opt.Of("configured by git-go"),
		},
		config.EditOp{
			Kind:  config.EditSet,
			Key:   config.MustNewKey("remote", "origin", "url"),
			Value: "https://example.com/repo.git",
		},
	)
	if err != nil {
		t.Fatalf("EditFile: %v", err)
	}

	// Verify native git config reads the written file with identical values.
	gotUser := strings.TrimSpace(string(h.Run(ctx, repoDir, "config", "--local", "--get", "user.name")))
	if gotUser != "Grace Hopper" {
		t.Fatalf("git config user.name = %q, want %q", gotUser, "Grace Hopper")
	}
	gotURL := strings.TrimSpace(string(h.Run(ctx, repoDir, "config", "--local", "--get", "remote.origin.url")))
	if gotURL != "https://example.com/repo.git" {
		t.Fatalf("git config remote.origin.url = %q, want %q", gotURL, "https://example.com/repo.git")
	}

	// Now mutate via native git config and read back via LoadFile + ExpandView.
	incPath := filepath.Join(gitDir, "extra.cfg")
	h.Run(ctx, repoDir, "config", "--file", incPath, "extra.setting", "from-include")
	h.Run(ctx, repoDir, "config", "--local", "include.path", "extra.cfg")

	localSrc, found, err := cfgfile.Load(ctx, targetPath, config.ScopeLocal, false)
	if err != nil || !found {
		t.Fatalf("Load: found=%v err=%v", found, err)
	}
	view, err := config.ExpandView(
		ctx,
		[]config.Source{localSrc},
		cfgfile.NewIncludeLoader(cfgfile.AllowRoots(gitDir)),
		config.StandardConditions(config.StandardConditionContext{
			GitDir:      filepath.ToSlash(gitDir),
			WorktreeDir: filepath.ToSlash(repoDir),
			CompileGlob: wildmatch.Compiler(),
		}),
		config.PathContext{},
	)
	if err != nil {
		t.Fatalf("ExpandView: %v", err)
	}

	extraEntry, ok, skips, err := view.Get(config.MustNewKey("extra", "", "setting"), config.SelectAllValues())
	if err != nil || !ok || extraEntry.Value != "from-include" || len(skips) != 0 {
		t.Fatalf("view.Get(extra.setting) = (%+v, %v, skips=%+v, err=%v)", extraEntry, ok, skips, err)
	}
}
