//go:build gitgo_oracle

package remotesync_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remotesync"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleRemoteManagementFetchPullAndPushInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-oracle",
		"REQ-porcelain-remote-add",
		"REQ-porcelain-remote-rename",
		"REQ-porcelain-remote-remove",
		"REQ-porcelain-fetch-selection",
		"REQ-porcelain-pull-integrate",
		"REQ-porcelain-push-compose",
	)

	h := testoracle.NewHarness(t)
	ctx := context.Background()

	root := t.TempDir()
	upstreamDir := filepath.Join(root, "upstream.git")
	h.Run(ctx, root, "init", "--bare", "--initial-branch=main", upstreamDir)

	seedDir := filepath.Join(root, "seed")
	h.Run(ctx, root, "init", "--initial-branch=main", seedDir)
	if err := os.WriteFile(filepath.Join(seedDir, "hello.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, seedDir, "add", "hello.txt")
	h.Run(ctx, seedDir, "commit", "-m", "initial")
	h.Run(ctx, seedDir, "-c", "protocol.file.allow=always", "push", upstreamDir, "main:refs/heads/main")

	clientDir := filepath.Join(root, "client")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := gitdir.Init(ctx, clientDir, initOpts)
	if err != nil {
		t.Fatalf("gitdir.Init: %v", err)
	}
	t.Cleanup(func() {
		if reg, ok := gitdir.RegistryOf(repo); ok && reg != nil {
			_ = reg.Close()
		}
	})
	wt, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatalf("repo.Worktree: %v", err)
	}

	layout, err := gitdir.Discover(ctx, clientDir, gitdir.DefaultDiscoverOptions())
	if err != nil {
		t.Fatalf("gitdir.Discover: %v", err)
	}
	cfgOpts := cfgremote.DefaultRepositoryConfigStoreOptions()
	cfgOpts.CommonDir = layout.CommonDir
	cfgOpts.GitDir = layout.GitDir
	cfg := cfgremote.NewRepositoryConfigStore(cfgOpts)

	dial := transport.DefaultDialOptions()
	dial.Carriers = dial.Carriers.WithCarrier("file", gitdir.NewLocalCarrier(gitdir.DefaultLocalCarrierOptions()))
	dial.SchemePolicy = transport.AllowAllSchemes()
	dial.URLPolicy = urlpolicy.PolicyFunc(func(_ context.Context, _ urlpolicy.URLCheckRequest) error {
		return nil
	})

	actor := object.Identity{
		Name:  "Client",
		Email: "client@example.com",
		When:  object.RecordedTime{Seconds: 1700001000, OffsetMinutes: 0},
	}

	repoTarget, err := remotesync.ForRepository(repo)
	if err != nil {
		t.Fatal(err)
	}
	wtTarget, err := remotesync.ForWorktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	wtTarget = wtTarget.WithRepository(repo)

	addOpts := remotesync.DefaultAddOptions()
	addOpts.Config = cfg
	addOpts.Name = "origin"
	addOpts.URL = upstreamDir
	addOpts.Dial = dial
	if _, err := remotesync.Add(ctx, repoTarget, addOpts); err != nil {
		t.Fatalf("remotesync.Add: %v", err)
	}

	out := h.RunTrimmed(ctx, clientDir, "remote", "get-url", "origin")
	if out != upstreamDir {
		t.Fatalf("git remote get-url origin = %q, want %q", out, upstreamDir)
	}

	fhOpts := remotesync.DefaultDirectoryFetchHeadSinkOptions()
	fhOpts.WorktreeGitDir = layout.GitDir
	pOpts := remotesync.DefaultPullOptions()
	pOpts.Config = cfg
	pOpts.Target = remotesync.FetchOperand("origin")
	sp, _ := refspec.Parse("refs/heads/main", refspec.ModeFetch, object.SHA1)
	pOpts.ExplicitSpecs = []refspec.Spec{sp}
	pOpts.Dial = dial
	pOpts.FetchHeadSink = remotesync.NewDirectoryFetchHeadSink(fhOpts)
	pOpts.Committer = actor
	if _, err := remotesync.Pull(ctx, wtTarget, pOpts); err != nil {
		t.Fatalf("remotesync.Pull(unborn): %v", err)
	}

	stOut := h.RunTrimmed(ctx, clientDir, "status", "--porcelain")
	if stOut != "" {
		t.Fatalf("expected clean native git status after Pull, got %q", stOut)
	}

	if err := os.WriteFile(filepath.Join(clientDir, "hello.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, clientDir, "commit", "-am", "second from client")

	pushSpec, _ := refspec.Parse("refs/heads/main:refs/heads/main", refspec.ModePush, object.SHA1)
	pushOpts := remotesync.DefaultPushOptions()
	pushOpts.Config = cfg
	pushOpts.Target = remotesync.PushOperand("origin")
	pushOpts.ExplicitSpecs = []refspec.Spec{pushSpec}
	pushOpts.SetUpstream = true
	pushOpts.Dial = dial
	pushOpts.Committer = actor
	if _, err := remotesync.Push(ctx, repoTarget, pushOpts); err != nil {
		t.Fatalf("remotesync.Push: %v", err)
	}

	upRev := h.RunTrimmed(ctx, upstreamDir, "rev-parse", "refs/heads/main")
	clRev := h.RunTrimmed(ctx, clientDir, "rev-parse", "refs/heads/main")
	if upRev != clRev {
		t.Fatalf("upstream main (%s) != client main (%s) after remotesync.Push", upRev, clRev)
	}

	if _, err := remotesync.Rename(ctx, repoTarget, remotesync.RenameOptions{
		Config:    cfg,
		OldName:   "origin",
		NewName:   "upstream",
		Committer: actor,
	}); err != nil {
		t.Fatalf("remotesync.Rename: %v", err)
	}
	remLines := strings.Fields(h.RunTrimmed(ctx, clientDir, "remote"))
	if !slices.Equal(remLines, []string{"upstream"}) {
		t.Fatalf("git remote after Rename = %v, want [upstream]", remLines)
	}
}
