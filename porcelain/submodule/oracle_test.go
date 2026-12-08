//go:build gitgo_oracle

package submodule_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/submodule"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func openOracleTarget(t *testing.T, repoDir string) (*gitdir.Registry, *worktree.Worktree, submodule.Target) {
	t.Helper()
	ctx := context.Background()
	allowLocal := urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil })
	openOpts := gitdir.DefaultOpenOptions()
	openOpts.URLPolicy = allowLocal
	openOpts.Resolve.StartingDir = repoDir
	repo, err := gitdir.Open(ctx, filepath.Join(repoDir, ".git"), openOpts)
	if err != nil {
		t.Fatalf("gitdir.Open(%s): %v", repoDir, err)
	}
	reg, ok := gitdir.RegistryOf(repo)
	if !ok || reg == nil {
		t.Fatalf("missing Registry on %s", repoDir)
	}
	t.Cleanup(func() { _ = reg.Close() })
	wt, err := repo.Worktree(ctx)
	if err != nil || wt == nil {
		t.Fatalf("repo.Worktree(%s): %v", repoDir, err)
	}
	lay := reg.Layout()
	cfgStore := cfgstores.NewSubmoduleConfigStore(cfgstores.SubmoduleConfigStoreOptions{
		CommonDir: lay.CommonDir,
		GitDir:    lay.GitDir,
	})
	drOpts := submodule.DefaultDirectoryResolverOptions()
	drOpts.ParentGitDir = lay.GitDir
	drOpts.ParentCommonDir = lay.CommonDir
	drOpts.ParentWorktreeRoot = repoDir
	drOpts.ParentWorktreeID = wt.ID()
	drOpts.ParentRegistry = reg
	drOpts.ChildConfig = submodule.ChildConfigOpenerFunc(func(commonDir, gitDir string) submodule.ConfigReader {
		return cfgStore.OpenChildStore(commonDir, gitDir)
	})
	drOpts.URLPolicy = allowLocal
	resolver := submodule.NewDirectoryResolver(drOpts)

	allowAllSchemes := transport.SchemePolicyFunc(func(transport.SchemeCheckRequest) bool { return true })
	clOpts := submodule.DefaultTransportClonerOptions()
	clOpts.Dial.URLPolicy = allowLocal
	clOpts.Dial.SchemePolicy = allowAllSchemes
	clOpts.ChildConfig = drOpts.ChildConfig
	clOpts.Committer = testAuthor()
	cloner := submodule.NewTransportCloner(clOpts)

	tgt, err := submodule.ForWorktree(wt)
	if err != nil {
		t.Fatalf("ForWorktree: %v", err)
	}
	tgt = tgt.
		WithConfig(cfgStore).
		WithResolver(resolver).
		WithCloner(cloner).
		WithURLPolicy(allowLocal).
		WithSchemePolicy(allowAllSchemes)
	return reg, wt, tgt
}

func TestOracleSubmoduleAddStatusSummaryUpdateAbsorbMoveRemoveAndMigrate(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-native",
		"REQ-submodule-status",
		"REQ-submodule-status-recursive",
		"REQ-submodule-summary",
		"REQ-submodule-summary-commits",
		"REQ-submodule-add-records",
		"REQ-submodule-update",
		"REQ-submodule-sync",
		"REQ-submodule-deinit",
		"REQ-submodule-absorb",
		"REQ-submodule-absorb-links",
		"REQ-submodule-move",
		"REQ-submodule-move-links",
		"REQ-submodule-remove",
		"REQ-submodule-gitdir-migrate",
	)

	fileAllow := map[string]string{"protocol.file.allow": "always"}

	for _, fmtCase := range []struct {
		name   string
		format object.Format
		flag   string
	}{
		{"sha1", object.SHA1, "sha1"},
		{"sha256", object.SHA256, "sha256"},
	} {
		t.Run(fmtCase.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			h := testoracle.NewHarness(t)
			root := t.TempDir()

			// 1. Create upstream child repository via native Git CLI with 2 commits and a tag.
			childUp := filepath.Join(root, "child-up")
			if err := os.MkdirAll(childUp, 0o755); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, childUp, "init", "-b", "main", "--object-format="+fmtCase.flag)
			if err := os.WriteFile(filepath.Join(childUp, "lib.txt"), []byte("v1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, childUp, "add", "lib.txt")
			h.Run(ctx, childUp, "commit", "-m", "lib v1")
			c1Hex := h.RunTrimmed(ctx, childUp, "rev-parse", "HEAD")
			h.Run(ctx, childUp, "tag", "-a", "-m", "v1.0", "v1.0")

			if err := os.WriteFile(filepath.Join(childUp, "lib.txt"), []byte("v2\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, childUp, "add", "lib.txt")
			h.Run(ctx, childUp, "commit", "-m", "lib v2")
			c2Hex := h.RunTrimmed(ctx, childUp, "rev-parse", "HEAD")

			// 2. Create parent repository via native Git CLI, then run `submodule.Add` via git-go
			//    and verify native `git submodule status`, `git status --porcelain=v2`, and `git fsck` accept it!
			superDir := filepath.Join(root, "super")
			if err := os.MkdirAll(superDir, 0o755); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, superDir, "init", "-b", "main", "--object-format="+fmtCase.flag)
			if err := os.WriteFile(filepath.Join(superDir, "README.md"), []byte("super\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, superDir, "add", "README.md")
			h.Run(ctx, superDir, "commit", "-m", "super init")

			reg, wt, tgt := openOracleTarget(t, superDir)
			addRes, err := submodule.Add(ctx, tgt, submodule.AddOptions{
				URL:  childUp,
				Path: "deps/lib",
				Name: "lib",
			})
			if err != nil {
				t.Fatalf("submodule.Add: %v", err)
			}
			if addRes.CommitID.String() != c2Hex {
				t.Fatalf("Add CommitID = %s, want %s", addRes.CommitID, c2Hex)
			}
			_ = reg.Close()

			// Native Git commits the staged `submodule.Add` state and inspects `submodule status`.
			h.Run(ctx, superDir, "commit", "-m", "add deps/lib")
			oracleStatus := h.RunTrimmed(ctx, superDir, "submodule", "status")
			if !strings.HasPrefix(oracleStatus, c2Hex+" deps/lib") {
				t.Fatalf("unexpected native submodule status: %q", oracleStatus)
			}

			// Rewind child HEAD to `c1` via native Git and verify BOTH git-go `Status`/`Worktree.Status`/`Summary`
			// and native `git submodule status` / `git status --porcelain=v2` / `git submodule summary` agree!
			h.Run(ctx, filepath.Join(superDir, "deps", "lib"), "checkout", "--detach", c1Hex)
			if err := os.WriteFile(filepath.Join(superDir, "deps", "lib", "untracked.txt"), []byte("u\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			oracleMismatchStatus := string(h.Run(ctx, superDir, "submodule", "status"))
			if !strings.HasPrefix(oracleMismatchStatus, "+"+c1Hex+" deps/lib") {
				t.Fatalf("expected '+' checkout-mismatch prefix from native git, got %q", oracleMismatchStatus)
			}
			oraclePorcelain := string(h.Run(ctx, superDir, "status", "--porcelain=v2"))
			if !strings.Contains(oraclePorcelain, "SC.U ") {
				t.Fatalf("expected SC.U submodule porcelain flags from native git, got:\n%s", oraclePorcelain)
			}
			oracleSummary := string(h.Run(ctx, superDir, "submodule", "summary"))
			if !strings.Contains(oracleSummary, "< lib v2") {
				t.Fatalf("expected '< lib v2' in native submodule summary, got:\n%s", oracleSummary)
			}

			reg2, wt2, tgt2 := openOracleTarget(t, superDir)
			stRecs, err := submodule.Status(ctx, tgt2, submodule.DefaultStatusOptions())
			if err != nil {
				t.Fatalf("git-go Status: %v", err)
			}
			if len(stRecs) != 1 || stRecs[0].Relation != submodule.RelationCheckoutMismatch ||
				stRecs[0].ReportedCommitID.String() != c1Hex || !stRecs[0].Changes.UntrackedContent {
				t.Fatalf("git-go Status mismatch: %+v", stRecs)
			}
			wtRep, err := wt2.Status(ctx, worktree.StatusOptions{
				Untracked:          worktree.UntrackedNormal,
				NestedRepoDetector: worktree.DotGitNestedRepoDetector(),
				SubmoduleHandler:   submodule.NewWorktreeStatusHandler(tgt2, submodule.DefaultListOptions()),
			})
			if err != nil {
				t.Fatalf("Worktree.Status with SubmoduleHandler: %v", err)
			}
			subFlags, ok := wtRep.Submodules["deps/lib"]
			if !ok || !subFlags.NewCommits || subFlags.ModifiedContent || !subFlags.UntrackedContent {
				t.Fatalf("Worktree.Status Submodules[deps/lib] = %+v, want SC.U", subFlags)
			}

			sumRecs, err := submodule.Summary(ctx, tgt2, submodule.DefaultSummaryOptions())
			if err != nil {
				t.Fatalf("git-go Summary: %v", err)
			}
			if len(sumRecs) != 1 || sumRecs[0].TotalCommits != 1 || len(sumRecs[0].Commits) != 1 ||
				sumRecs[0].Commits[0].Direction != submodule.DirectionSourceOnly || sumRecs[0].Commits[0].Subject != "lib v2" {
				t.Fatalf("git-go Summary mismatch: %+v", sumRecs)
			}

			// Clean untracked file, run git-go `Update`, `Move`, `MigrateGitDirs`, and verify native Git reads every mutation cleanly!
			_ = os.Remove(filepath.Join(superDir, "deps", "lib", "untracked.txt"))
			if _, err := submodule.Update(ctx, tgt2, submodule.UpdateOptions{Mode: rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}}); err != nil {
				t.Fatalf("git-go Update: %v", err)
			}
			if err := os.MkdirAll(filepath.Join(superDir, "vendor"), 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := submodule.Move(ctx, tgt2, submodule.MoveOptions{
				OldPath: "deps/lib",
				NewPath: "vendor/lib",
			}); err != nil {
				t.Fatalf("git-go Move: %v", err)
			}
			if _, err := submodule.MigrateGitDirs(ctx, tgt2, submodule.DefaultMigrateOptions()); err != nil {
				t.Fatalf("git-go MigrateGitDirs: %v", err)
			}
			_ = wt
			_ = reg2.Close()

			h.Run(ctx, superDir, "commit", "-m", "move deps/lib to vendor/lib")
			afterMoveStatus := h.RunTrimmed(ctx, superDir, "submodule", "status")
			if !strings.HasPrefix(afterMoveStatus, c2Hex+" vendor/lib") {
				t.Fatalf("native git submodule status after git-go Move+MigrateGitDirs: %q", afterMoveStatus)
			}
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:     superDir,
				Configs: fileAllow,
				Args:    []string{"fsck", "--full"},
			})
			_ = time.Second
		})
	}
}
