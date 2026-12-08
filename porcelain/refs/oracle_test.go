//go:build gitgo_oracle

package refs_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleBranchTagAndListReferencesParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-oracle",
		"REQ-porcelain-branch-create",
		"REQ-porcelain-branch-track",
		"REQ-porcelain-branch-upstream",
		"REQ-porcelain-branch-delete-merged",
		"REQ-porcelain-branch-delete-stacked",
		"REQ-porcelain-branch-transfer",
		"REQ-porcelain-tag-compose",
		"REQ-porcelain-ref-list",
	)

	h := testoracle.NewHarness(t)
	ctx := context.Background()

	setupRepo := func(name string) string {
		dir := filepath.Join(t.TempDir(), name)
		h.Run(ctx, filepath.Dir(dir), "init", "--initial-branch=main", dir)
		h.Run(ctx, dir, "config", "user.name", "Oracle Author")
		h.Run(ctx, dir, "config", "user.email", "oracle@example.com")
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, dir, "add", "file.txt")
		h.Run(ctx, dir, "commit", "-m", "c1")
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, dir, "add", "file.txt")
		h.Run(ctx, dir, "commit", "-m", "c2")
		h.Run(ctx, dir, "config", "remote.origin.url", "https://example.com/repo.git")
		h.Run(ctx, dir, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
		headID := h.RunTrimmed(ctx, dir, "rev-parse", "HEAD")
		h.Run(ctx, dir, "update-ref", "refs/remotes/origin/main", headID)
		return dir
	}

	oracleDir := setupRepo("oracle")
	oursDir := setupRepo("ours")

	// Execute identical branch + tag sequence in oracle vs git-go:
	h.Run(ctx, oracleDir, "branch", "--track", "feat", "origin/main")
	h.Run(ctx, oracleDir, "branch", "-c", "feat", "feat-copy")
	h.Run(ctx, oracleDir, "branch", "-m", "feat-copy", "feat-renamed")
	h.Run(ctx, oracleDir, "branch", "--set-upstream-to=main", "feat-renamed")
	h.Run(ctx, oracleDir, "branch", "--unset-upstream", "feat-renamed")
	h.Run(ctx, oracleDir, "branch", "-d", "feat-renamed")
	h.Run(ctx, oracleDir, "tag", "v0.1", "HEAD~1")
	h.Run(ctx, oracleDir, "-c", "versionsort.suffix=-rc", "tag", "v1.0-rc1", "HEAD~1")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:  oracleDir,
		Args: []string{"tag", "-a", "-m", "Release 1.0\n", "v1.0", "HEAD"},
		Identity: &testoracle.StepIdentity{
			CommitterName:  "Tagger",
			CommitterEmail: "tagger@example.com",
			CommitterDate:  "1700000900 +0000",
		},
	})

	// Open oursDir via gitdir and execute via porcelain/refs:
	repo, err := gitdir.Open(ctx, filepath.Join(oursDir, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("gitdir.Open: %v", err)
	}
	defer func() { _ = gitdir.Close(repo) }()
	reg, err := repo.RequireRegistry("oracle-test")
	if err != nil {
		t.Fatalf("RequireRegistry: %v", err)
	}
	mainWT, err := reg.MainWorktree(ctx)
	if err != nil {
		t.Fatalf("MainWorktree: %v", err)
	}
	gitDir := filepath.Join(oursDir, ".git")
	cfgStore := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		CommonDir: gitDir,
		GitDir:    gitDir,
	})
	tgt, err := porcrefs.ForWorktree(mainWT)
	if err != nil {
		t.Fatalf("ForWorktree: %v", err)
	}
	tgt = tgt.WithConfig(cfgStore)

	committer := merge.ActorFromIdentity(object.Identity{
		Name:  "Oracle Author",
		Email: "oracle@example.com",
		When:  object.RecordedTime{Seconds: 1700000900},
	})
	if _, err := porcrefs.CreateBranch(ctx, tgt, porcrefs.CreateBranchOptions{
		Name:         "feat",
		StartPoint:   "origin/main",
		Track:        porcrefs.TrackDirect,
		CreateReflog: true,
		Committer:    committer,
	}); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	if _, err := porcrefs.CopyBranch(ctx, tgt, porcrefs.TransferBranchOptions{
		Source:      "feat",
		Destination: "feat-copy",
		Committer:   committer,
	}); err != nil {
		t.Fatalf("CopyBranch: %v", err)
	}
	if _, err := porcrefs.RenameBranch(ctx, tgt, porcrefs.TransferBranchOptions{
		Source:      "feat-copy",
		Destination: "feat-renamed",
		Committer:   committer,
	}); err != nil {
		t.Fatalf("RenameBranch: %v", err)
	}
	if _, err := porcrefs.SetBranchUpstream(ctx, tgt, porcrefs.SetBranchUpstreamOptions{
		Branch:   "feat-renamed",
		Upstream: "main",
	}); err != nil {
		t.Fatalf("SetBranchUpstream: %v", err)
	}
	if _, err := porcrefs.UnsetBranchUpstream(ctx, tgt, porcrefs.UnsetBranchUpstreamOptions{
		Branch: "feat-renamed",
	}); err != nil {
		t.Fatalf("UnsetBranchUpstream: %v", err)
	}
	if _, err := porcrefs.DeleteBranch(ctx, tgt, porcrefs.DeleteBranchOptions{
		Name:      "feat-renamed",
		Committer: committer,
	}); err != nil {
		t.Fatalf("DeleteBranch: %v", err)
	}

	t1 := porcrefs.DefaultCreateTagOptions()
	t1.Name = "v0.1"
	t1.Target = "HEAD~1"
	if _, err := porcrefs.CreateTag(ctx, tgt, t1); err != nil {
		t.Fatalf("CreateTag(v0.1): %v", err)
	}
	t2 := porcrefs.DefaultCreateTagOptions()
	t2.Name = "v1.0-rc1"
	t2.Target = "HEAD~1"
	if _, err := porcrefs.CreateTag(ctx, tgt, t2); err != nil {
		t.Fatalf("CreateTag(v1.0-rc1): %v", err)
	}
	tagger := merge.ActorFromIdentity(object.Identity{
		Name:  "Tagger",
		Email: "tagger@example.com",
		When:  object.RecordedTime{Seconds: 1700000900},
	})
	t3 := porcrefs.DefaultCreateTagOptions()
	t3.Name = "v1.0"
	t3.Target = "HEAD"
	t3.Annotated = true
	t3.Tagger = tagger
	t3.Message = []byte("Release 1.0\n")
	if _, err := porcrefs.CreateTag(ctx, tgt, t3); err != nil {
		t.Fatalf("CreateTag(v1.0): %v", err)
	}

	// Compare exact refs and object IDs (including annotated tag byte-for-byte hash!) against oracle!
	oracleRefs := h.RunTrimmed(ctx, oracleDir, "show-ref")
	oursRefs := h.RunTrimmed(ctx, oursDir, "show-ref")
	if oracleRefs != oursRefs {
		t.Fatalf("show-ref mismatch:\noracle:\n%s\nours:\n%s", oracleRefs, oursRefs)
	}

	// Compare natural version sort with versionsort.suffix=-rc against oracle!
	oracleSorted := strings.Fields(h.RunTrimmed(ctx, oracleDir, "-c", "versionsort.suffix=-rc", "tag", "-l", "--sort=version:refname"))
	listRes, err := porcrefs.ListReferences(ctx, tgt, porcrefs.ListReferencesOptions{
		Namespace:           porcrefs.ListNamespaceTags,
		SortBy:              []settings.SortKey{{Field: settings.SortFieldVersionRefName}},
		VersionSortSuffixes: []string{"-rc"},
	})
	if err != nil {
		t.Fatalf("ListReferences: %v", err)
	}
	var oursSorted []string
	for _, r := range listRes.Records {
		oursSorted = append(oursSorted, r.ShortName)
	}
	if !slices.Equal(oracleSorted, oursSorted) {
		t.Fatalf("version:refname sort mismatch: oracle=%v ours=%v", oracleSorted, oursSorted)
	}

	// Verify DeleteMergedBranches vs `git branch --delete-merged` over a 3-branch
	// stack, triangular pushDefault, and deleteMerged=false opt-out!
	setupStack := func(dir string) {
		h.Run(ctx, dir, "config", "remote.fork.url", "https://example.com/fork.git")
		h.Run(ctx, dir, "config", "remote.fork.fetch", "+refs/heads/*:refs/remotes/fork/*")
		h.Run(ctx, dir, "config", "remote.pushDefault", "fork")
		h.Run(ctx, dir, "branch", "--set-upstream-to=origin/main", "main")
		h.Run(ctx, dir, "branch", "--track", "stack-a", "origin/main")
		h.Run(ctx, dir, "branch", "--track", "stack-b", "stack-a")
		h.Run(ctx, dir, "checkout", "-b", "stack-c", "--track", "stack-b")
		if err := os.WriteFile(filepath.Join(dir, "unmerged.txt"), []byte("wip\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, dir, "add", "unmerged.txt")
		h.Run(ctx, dir, "commit", "-m", "unmerged tip")
		h.Run(ctx, dir, "branch", "--track", "opt-out", "origin/main")
		h.Run(ctx, dir, "config", "branch.opt-out.deleteMerged", "false")
	}
	setupStack(oracleDir)
	setupStack(oursDir)

	h.Run(ctx, oracleDir, "branch", "--delete-merged=origin/*", "--delete-merged=stack-*")
	dmRes, err := porcrefs.DeleteMergedBranches(ctx, tgt, porcrefs.DeleteMergedBranchesOptions{
		UpstreamPatterns: []string{"origin/*", "stack-*"},
		Committer:        committer,
	})
	if err != nil {
		t.Fatalf("DeleteMergedBranches: %v", err)
	}
	if !slices.Equal(dmRes.Selected, []string{"feat", "stack-a"}) || !slices.Equal(dmRes.ProtectedBases, []string{"stack-b"}) || !slices.Equal(dmRes.ClearedUpstream, []string{"stack-b"}) {
		t.Fatalf("DeleteMergedBranches result = %+v", dmRes)
	}
	oracleAfterDM := h.RunTrimmed(ctx, oracleDir, "show-ref")
	oursAfterDM := h.RunTrimmed(ctx, oursDir, "show-ref")
	if oracleAfterDM != oursAfterDM {
		t.Fatalf("show-ref after DeleteMergedBranches mismatch:\noracle:\n%s\nours:\n%s", oracleAfterDM, oursAfterDM)
	}
	oracleLocalCfg := h.RunTrimmed(ctx, oracleDir, "config", "--local", "-l")
	oursLocalCfg := h.RunTrimmed(ctx, oursDir, "config", "--local", "-l")
	if oracleLocalCfg != oursLocalCfg {
		t.Fatalf("local config after DeleteMergedBranches mismatch:\noracle:\n%s\nours:\n%s", oracleLocalCfg, oursLocalCfg)
	}
}
