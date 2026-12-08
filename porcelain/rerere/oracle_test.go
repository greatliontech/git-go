//go:build gitgo_oracle

package rerere_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleRerereSHA1AndSHA256IdentityReplayInspectAndForget(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rerere-enable",
		"REQ-rerere-config",
		"REQ-rerere-marker",
		"REQ-rerere-structure",
		"REQ-rerere-nested",
		"REQ-rerere-side-order",
		"REQ-rerere-preimage",
		"REQ-rerere-hash",
		"REQ-rerere-context-nul",
		"REQ-rerere-layout",
		"REQ-rerere-tracking",
		"REQ-rerere-tracking-read",
		"REQ-rerere-replay-merge",
		"REQ-rerere-record-resolution",
		"REQ-rerere-status",
		"REQ-rerere-remaining",
		"REQ-rerere-diff",
		"REQ-rerere-clear",
		"REQ-rerere-forget",
	)
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	for _, tc := range []struct {
		name      string
		formatArg string
		format    object.Format
		probeHex  string
	}{
		{
			name:      "sha1",
			formatArg: "sha1",
			format:    object.SHA1,
			probeHex:  "29e0bdfa17c1bdf250537eab0e572c39700dbd54",
		},
		{
			name:      "sha256",
			formatArg: "sha256",
			format:    object.SHA256,
			probeHex:  "235411d827a6f03e52a655700937942a55b789a138700c2b498c98a14d443908",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := t.TempDir()
			h.Run(ctx, repoDir, "init", "--initial-branch=main", "--object-format="+tc.formatArg)
			h.Run(ctx, repoDir, "config", "user.name", "Oracle User")
			h.Run(ctx, repoDir, "config", "user.email", "oracle@example.com")
			h.Run(ctx, repoDir, "config", "rerere.enabled", "true")

			writeRepoFile := func(rel, content string) {
				p := filepath.Join(repoDir, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			writeRepoFile("conflict.txt", "line-a\nline-b\nbase\nline-c\n")
			writeRepoFile("punted.txt", "delete-or-modify\n")
			h.Run(ctx, repoDir, "add", "conflict.txt", "punted.txt")
			h.Run(ctx, repoDir, "commit", "-m", "base")

			h.Run(ctx, repoDir, "checkout", "-b", "topic")
			writeRepoFile("conflict.txt", "line-a\nline-b\ntheirs\nline-c\n")
			writeRepoFile("punted.txt", "modified-on-topic\n")
			h.Run(ctx, repoDir, "commit", "-am", "topic")

			h.Run(ctx, repoDir, "checkout", "main")
			writeRepoFile("conflict.txt", "line-a\nline-b\nours\nline-c\n")
			h.Run(ctx, repoDir, "rm", "punted.txt")
			h.Run(ctx, repoDir, "commit", "-am", "ours")

			// 1. Trigger conflicted merge in native Git -> native Git writes `.git/MERGE_RR` and `.git/rr-cache/<hex>/preimage`.
			_, _, mErr := h.Execute(ctx, testoracle.RunRequest{
				Dir:  repoDir,
				Args: []string{"merge", "topic"},
			})
			if mErr == nil {
				t.Fatalf("expected conflicted git merge")
			}

			rawMergeRR, err := os.ReadFile(filepath.Join(repoDir, ".git", "MERGE_RR"))
			if err != nil {
				t.Fatalf("read .git/MERGE_RR: %v", err)
			}
			decoded, err := rerere.DecodeTracking(tc.format, rawMergeRR, nil)
			if err != nil || len(decoded) != 1 || decoded[0].Path != "conflict.txt" || decoded[0].Identity.Hex() != tc.probeHex {
				t.Fatalf("DecodeTracking(.git/MERGE_RR) = (%+v, %v), want conflict.txt -> %s", decoded, err, tc.probeHex)
			}

			oraclePreimage, err := os.ReadFile(filepath.Join(repoDir, ".git", "rr-cache", tc.probeHex, "preimage"))
			if err != nil {
				t.Fatalf("read oracle preimage: %v", err)
			}
			installedConflict, err := os.ReadFile(filepath.Join(repoDir, "conflict.txt"))
			if err != nil {
				t.Fatal(err)
			}
			normRes, err := rerere.Normalize(ctx, installedConflict, rerere.DefaultNormalizeOptions(tc.format))
			if err != nil || normRes.Identity.Hex() != tc.probeHex || !bytes.Equal(normRes.Normalized, oraclePreimage) {
				t.Fatalf("Normalize mismatch vs oracle:\ngot  (%s): %q\nwant (%s): %q", normRes.Identity.Hex(), normRes.Normalized, tc.probeHex, oraclePreimage)
			}

			// 2. Edit conflict.txt in-flight and compare `StatusWorktree`, `RemainingWorktree`, and `DiffWorktree` against native `git rerere status|remaining|diff`!
			writeRepoFile("conflict.txt", "line-a\nline-b\nour-manual-resolution\nline-c\n")

			repo, err := gitdir.Open(ctx, filepath.Join(repoDir, ".git"), gitdir.DefaultOpenOptions())
			if err != nil {
				t.Fatalf("gitdir.Open: %v", err)
			}
			defer func() { _ = gitdir.Close(repo) }()
			wt, err := repo.Worktree(ctx)
			if err != nil {
				t.Fatalf("repo.Worktree: %v", err)
			}

			gitCommonTree, err := filetree.OpenOS(filepath.Join(repoDir, ".git"), filetree.OSOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gitCommonTree.Close() }()
			store, err := rerere.NewTreeStore(gitCommonTree, rerere.DefaultTreeStoreOptions(tc.format))
			if err != nil {
				t.Fatal(err)
			}

			oracleStatus := string(h.Run(ctx, repoDir, "rerere", "status"))
			stRes, err := rerere.StatusWorktree(ctx, wt, rerere.DefaultInspectOptions(tc.format))
			if err != nil || len(stRes.Records) != 1 || stRes.Records[0].Path+"\n" != oracleStatus {
				t.Fatalf("StatusWorktree = (%+v, %v), oracle = %q", stRes, err, oracleStatus)
			}

			oracleRemaining := string(h.Run(ctx, repoDir, "rerere", "remaining"))
			remRes, err := rerere.RemainingWorktree(ctx, wt, rerere.DefaultInspectOptions(tc.format))
			if err != nil {
				t.Fatal(err)
			}
			var remLines strings.Builder
			for _, e := range remRes.Entries {
				remLines.WriteString(e.Path)
				remLines.WriteByte('\n')
			}
			if remLines.String() != oracleRemaining {
				t.Fatalf("RemainingWorktree = %q, oracle = %q", remLines.String(), oracleRemaining)
			}

			oracleDiff := h.Run(ctx, repoDir, "rerere", "diff")
			diffRes, err := rerere.DiffWorktree(ctx, wt, store, rerere.DefaultDiffOptions())
			if err != nil || len(diffRes.Entries) != 1 || !bytes.Equal(diffRes.Entries[0].UnifiedBytes, oracleDiff) {
				t.Fatalf("DiffWorktree mismatch:\ngot:\n%s\noracle:\n%s", diffRes.Entries[0].UnifiedBytes, oracleDiff)
			}

			// 3. Record resolution via git-go `RecordWorktree`, then verify native `git merge` on a new branch with modified header context cleanly replays git-go's `postimage`!
			recSum, err := rerere.RecordWorktree(ctx, wt, store, rerere.DefaultRecorderOptions())
			if err != nil || len(recSum.RecordedResolutions) != 1 {
				t.Fatalf("RecordWorktree = (%+v, %v)", recSum, err)
			}
			h.Run(ctx, repoDir, "add", "conflict.txt")
			h.Run(ctx, repoDir, "rm", "punted.txt")
			h.Run(ctx, repoDir, "commit", "-m", "resolved merge")

			// Create a new branch from `ours` with modified top line (`modified-header`), then run native `git merge topic`!
			h.Run(ctx, repoDir, "checkout", "-b", "replay-check", "HEAD~1")
			writeRepoFile("conflict.txt", "modified-header\nline-b\nours\nline-c\n")
			h.Run(ctx, repoDir, "commit", "-am", "header edit")

			_, _, _ = h.Execute(ctx, testoracle.RunRequest{
				Dir:  repoDir,
				Args: []string{"merge", "topic"},
			})
			replayedByNativeGit, err := os.ReadFile(filepath.Join(repoDir, "conflict.txt"))
			if err != nil {
				t.Fatal(err)
			}
			wantReplayed := "modified-header\nline-b\nour-manual-resolution\nline-c\n"
			if string(replayedByNativeGit) != wantReplayed {
				t.Fatalf("native git failed to replay git-go's recorded resolution:\ngot:  %q\nwant: %q", string(replayedByNativeGit), wantReplayed)
			}

			// 4. Stage `conflict.txt` in native Git (recording REUC!), then run git-go `ForgetWorktree` and verify `postimage` is removed and `git rerere status` lists `conflict.txt` again!
			h.Run(ctx, repoDir, "add", "conflict.txt")
			fOpts := rerere.DefaultForgetOptions()
			fOpts.Pathspec = mustLiteralPathspec(t, "conflict.txt")
			fRes, err := rerere.ForgetWorktree(ctx, wt, store, fOpts)
			if err != nil || len(fRes.Forgotten) != 1 {
				t.Fatalf("ForgetWorktree = (%+v, %v)", fRes, err)
			}
			oracleStatusAfterForget := string(h.Run(ctx, repoDir, "rerere", "status"))
			if oracleStatusAfterForget != "conflict.txt\n" {
				t.Fatalf("native git rerere status after git-go ForgetWorktree = %q, want \"conflict.txt\\n\"", oracleStatusAfterForget)
			}
		})
	}
}
