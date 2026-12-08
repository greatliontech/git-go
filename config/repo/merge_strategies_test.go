package repo_test

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestExternalStrategyArgvScratchIsolationAndExitCodes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-custom-program",
		"REQ-merge-tree-custom-context",
		"REQ-merge-tree-custom-status",
	)

	ctx := context.Background()
	store := newTestObjStore(object.SHA1)
	base := buildTestCommit(t, ctx, store, map[string]string{"a.txt": "base\n"}, nil, "base\n")
	ours := buildTestCommit(t, ctx, store, map[string]string{"a.txt": "ours\n"}, []object.Commit{base}, "ours\n")
	theirs := buildTestCommit(t, ctx, store, map[string]string{"a.txt": "theirs\n"}, []object.Commit{base}, "theirs\n")

	// 1. Subprocess argv formatting.
	args, err := repo.BuildExternalStrategyArgs(
		object.SHA1,
		[]string{"ours", "--patience"},
		[]object.Commit{base},
		"HEAD",
		[]object.Commit{theirs},
	)
	if err != nil {
		t.Fatalf("BuildExternalStrategyArgs: %v", err)
	}
	wantArgs := []string{"--ours", "--patience", base.ID().String(), "--", "HEAD", theirs.ID().String()}
	if !slices.Equal(args, wantArgs) {
		t.Fatalf("args = %v, want %v", args, wantArgs)
	}

	// 2. Denied program permission fails before scratch creation.
	scratchRoot := t.TempDir()
	deniedStrat := repo.NewExternalStrategy(repo.ExternalStrategyOptions{
		Name:        "custom",
		Authorizer:  host.DenyAllPrograms(),
		Runner:      host.ExecProgramRunner(),
		ScratchRoot: scratchRoot,
	})
	if _, err := deniedStrat.Merge(ctx, store, merge.StrategyRequest{
		Ours:  ours,
		Heads: []object.Commit{theirs},
	}); !errors.Is(err, merge.ErrProgramRefused) {
		t.Fatalf("expected ErrProgramRefused, got %v", err)
	}
	if entries, _ := os.ReadDir(scratchRoot); len(entries) != 0 {
		t.Fatalf("expected empty scratchRoot when denied, got %v", entries)
	}

	// 3. Exit >= 2 returns StrategyNotHandled; exit 0 imports updated scratch index & worktree cleanly; scratch cleaned up.
	declinedStrat := repo.NewExternalStrategy(repo.ExternalStrategyOptions{
		Name:        "decline",
		Authorizer:  host.AllowProgramRoles(host.RoleMergeStrategy),
		ScratchRoot: scratchRoot,
		Runner: host.ProgramRunnerFunc(func(_ context.Context, _ host.ProgramRequest) (host.ProgramResult, error) {
			return host.ProgramResult{ExitCode: 2, Stderr: []byte("declined\n")}, nil
		}),
	})
	decRes, err := declinedStrat.Merge(ctx, store, merge.StrategyRequest{
		Ours:  ours,
		Heads: []object.Commit{theirs},
	})
	if err != nil || decRes.Status != merge.StrategyNotHandled {
		t.Fatalf("exit 2 = (%+v, %v), want StrategyNotHandled", decRes, err)
	}

	mergedBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("custom-merged\n"))
	if err != nil {
		t.Fatal(err)
	}
	cleanStrat := repo.NewExternalStrategy(repo.ExternalStrategyOptions{
		Name:            "customclean",
		StrategyOptions: []string{"ours"},
		Authorizer:      host.AllowProgramRoles(host.RoleMergeStrategy),
		ScratchRoot:     scratchRoot,
		Runner: host.ProgramRunnerFunc(func(_ context.Context, pReq host.ProgramRequest) (host.ProgramResult, error) {
			if len(pReq.Args) == 0 || pReq.Args[0] != "--ours" {
				return host.ProgramResult{ExitCode: -1}, errors.New("missing --ours strategy option in external strategy args")
			}
			var idxPath, wtPath string
			for _, kv := range pReq.Env {
				if v, ok := cutEnvPrefix(kv, "GIT_INDEX_FILE="); ok {
					idxPath = v
				}
				if v, ok := cutEnvPrefix(kv, "GIT_WORK_TREE="); ok {
					wtPath = v
				}
			}
			if wErr := os.WriteFile(wtPath+"/a.txt", []byte("custom-merged\n"), 0o644); wErr != nil {
				return host.ProgramResult{ExitCode: -1}, wErr
			}
			idx := index.New(object.SHA1)
			if sErr := idx.Set(index.Entry{
				Path:  "a.txt",
				Mode:  object.ModeRegular,
				ID:    mergedBlob.ID(),
				Stage: index.StageMerged,
			}); sErr != nil {
				return host.ProgramResult{ExitCode: -1}, sErr
			}
			raw, eErr := dirc.Encode(idx, dirc.EncodeOptions{})
			if eErr != nil {
				return host.ProgramResult{ExitCode: -1}, eErr
			}
			if wErr := os.WriteFile(idxPath, raw, 0o644); wErr != nil {
				return host.ProgramResult{ExitCode: -1}, wErr
			}
			return host.ProgramResult{ExitCode: 0}, nil
		}),
	})
	cleanRes, err := cleanStrat.Merge(ctx, store, merge.StrategyRequest{
		Ours:  ours,
		Heads: []object.Commit{theirs},
	})
	if err != nil || cleanRes.Status != merge.StrategyClean || !cleanRes.Clean() {
		t.Fatalf("clean custom strategy = (%+v, %v)", cleanRes, err)
	}
	// Verify store was NOT mutated (`REQ-merge-tree-custom-context`).
	if has, _ := store.Has(ctx, mergedBlob.ID()); has {
		t.Fatal("expected caller object store to remain unmutated before explicit Persist")
	}
	if entries, _ := os.ReadDir(scratchRoot); len(entries) != 0 {
		t.Fatalf("expected scratch directory removed, found %v", entries)
	}

	// 4. Exit 1 with clean index (0 conflicted entries) MUST fail with InvalidSeamAnswerError (`REQ-merge-tree-custom-status`).
	exit1CleanStrat := repo.NewExternalStrategy(repo.ExternalStrategyOptions{
		Name:        "exit1clean",
		Authorizer:  host.AllowProgramRoles(host.RoleMergeStrategy),
		ScratchRoot: scratchRoot,
		Runner: host.ProgramRunnerFunc(func(_ context.Context, _ host.ProgramRequest) (host.ProgramResult, error) {
			return host.ProgramResult{ExitCode: 1}, nil
		}),
	})
	if _, err := exit1CleanStrat.Merge(ctx, store, merge.StrategyRequest{
		Ours:  ours,
		Heads: []object.Commit{theirs},
	}); !errors.Is(err, merge.ErrInvalidSeamAnswer) {
		t.Fatalf("exit 1 with clean index = %v, want ErrInvalidSeamAnswer", err)
	}

	// 5. Symlink escape outside scratch worktree MUST be refused (`REQ-merge-tree-custom-context`).
	secretPath := scratchRoot + "/outside-secret.txt"
	if err := os.WriteFile(secretPath, []byte("top-secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	missingBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("unpersisted-id\n"))
	if err != nil {
		t.Fatal(err)
	}
	escapeStrat := repo.NewExternalStrategy(repo.ExternalStrategyOptions{
		Name:        "symlinkescape",
		Authorizer:  host.AllowProgramRoles(host.RoleMergeStrategy),
		ScratchRoot: scratchRoot,
		Runner: host.ProgramRunnerFunc(func(_ context.Context, pReq host.ProgramRequest) (host.ProgramResult, error) {
			var idxPath, wtPath string
			for _, kv := range pReq.Env {
				if v, ok := cutEnvPrefix(kv, "GIT_INDEX_FILE="); ok {
					idxPath = v
				}
				if v, ok := cutEnvPrefix(kv, "GIT_WORK_TREE="); ok {
					wtPath = v
				}
			}
			_ = os.Remove(wtPath + "/a.txt")
			if sErr := os.Symlink(secretPath, wtPath+"/a.txt"); sErr != nil {
				return host.ProgramResult{ExitCode: -1}, sErr
			}
			idx := index.New(object.SHA1)
			if sErr := idx.Set(index.Entry{
				Path:  "a.txt",
				Mode:  object.ModeRegular,
				ID:    missingBlob.ID(),
				Stage: index.StageMerged,
			}); sErr != nil {
				return host.ProgramResult{ExitCode: -1}, sErr
			}
			raw, eErr := dirc.Encode(idx, dirc.EncodeOptions{})
			if eErr != nil {
				return host.ProgramResult{ExitCode: -1}, eErr
			}
			if wErr := os.WriteFile(idxPath, raw, 0o644); wErr != nil {
				return host.ProgramResult{ExitCode: -1}, wErr
			}
			return host.ProgramResult{ExitCode: 0}, nil
		}),
	})
	if _, err := escapeStrat.Merge(ctx, store, merge.StrategyRequest{
		Ours:  ours,
		Heads: []object.Commit{theirs},
	}); !errors.Is(err, merge.ErrInvalidSeamAnswer) {
		t.Fatalf("symlink escape for ModeRegular = %v, want ErrInvalidSeamAnswer", err)
	}

	// 6. Symlink/mode higher-stage conflict classified as ConflictMetadata (`REQ-merge-tree-conflict-descriptors`).
	persistedConflictBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("conflict-side\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, persistedConflictBlob); err != nil {
		t.Fatal(err)
	}
	metaConflictStrat := repo.NewExternalStrategy(repo.ExternalStrategyOptions{
		Name:        "metaconflict",
		Authorizer:  host.AllowProgramRoles(host.RoleMergeStrategy),
		ScratchRoot: scratchRoot,
		Runner: host.ProgramRunnerFunc(func(_ context.Context, pReq host.ProgramRequest) (host.ProgramResult, error) {
			var idxPath string
			for _, kv := range pReq.Env {
				if v, ok := cutEnvPrefix(kv, "GIT_INDEX_FILE="); ok {
					idxPath = v
				}
			}
			idx := index.New(object.SHA1)
			_ = idx.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: persistedConflictBlob.ID(), Stage: index.StageOurs})
			_ = idx.Set(index.Entry{Path: "a.txt", Mode: object.ModeSymlink, ID: persistedConflictBlob.ID(), Stage: index.StageTheirs})
			raw, _ := dirc.Encode(idx, dirc.EncodeOptions{})
			_ = os.WriteFile(idxPath, raw, 0o644)
			return host.ProgramResult{ExitCode: 1}, nil
		}),
	})
	metaRes, err := metaConflictStrat.Merge(ctx, store, merge.StrategyRequest{
		Ours:  ours,
		Heads: []object.Commit{theirs},
	})
	if err != nil || metaRes.Status != merge.StrategyConflicted || len(metaRes.Conflicts) != 1 || metaRes.Conflicts[0].Kind != merge.ConflictMetadata {
		t.Fatalf("metadata conflict = (%+v, %v), want StrategyConflicted with ConflictMetadata", metaRes, err)
	}

	// 7. Standalone in-memory object.Reader (GitDir == "" and ObjectDirs == nil) materializes a self-contained
	//    scratch .git skeleton populated with reachable base/ours/theirs commits, trees, blobs, detached HEAD = ours.ID(),
	//    argv `<head>` = "HEAD" (even when OursLabel is customized), and binds link-only Commit roots!
	var sawGitDir string
	var sawHeadBytes []byte
	var sawArgs []string
	memStrat := repo.NewExternalStrategy(repo.ExternalStrategyOptions{
		Name:        "inmem",
		Authorizer:  host.AllowProgramRoles(host.RoleMergeStrategy),
		ScratchRoot: scratchRoot,
		Runner: host.ProgramRunnerFunc(func(_ context.Context, pReq host.ProgramRequest) (host.ProgramResult, error) {
			sawArgs = append([]string(nil), pReq.Args...)
			for _, kv := range pReq.Env {
				if v, ok := cutEnvPrefix(kv, "GIT_DIR="); ok {
					sawGitDir = v
				}
			}
			headRaw, hErr := os.ReadFile(sawGitDir + "/HEAD")
			if hErr != nil {
				return host.ProgramResult{ExitCode: -1}, hErr
			}
			sawHeadBytes = headRaw
			// Verify reachable loose objects exist in the temporary GIT_DIR/objects!
			oursHex := ours.ID().String()
			loosePath := sawGitDir + "/objects/" + oursHex[:2] + "/" + oursHex[2:]
			if _, stErr := os.Stat(loosePath); stErr != nil {
				return host.ProgramResult{ExitCode: -1}, stErr
			}
			return host.ProgramResult{ExitCode: 0}, nil
		}),
	})
	oursRC, err := ours.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	oursRaw, err := io.ReadAll(oursRC)
	_ = oursRC.Close()
	if err != nil {
		t.Fatal(err)
	}
	oursUnboundObj, err := object.NewLazyObject(ours.ID(), object.KindCommit, object.NewBytesContent(oursRaw), nil)
	if err != nil {
		t.Fatal(err)
	}
	lazyLinks, err := merge.LazyCommits(store, theirs.ID())
	if err != nil {
		t.Fatal(err)
	}
	oursLink, theirsLink := oursUnboundObj.(object.Commit), lazyLinks[0]
	customLabelOpts := merge.DefaultCommitMergeOptions()
	customLabelOpts.Tree.OursLabel = "ours-human-display"
	memRes, err := memStrat.Merge(ctx, store, merge.StrategyRequest{
		Ours:    oursLink,
		Heads:   []object.Commit{theirsLink},
		Options: customLabelOpts,
	})
	if err != nil || !memRes.Clean() || sawGitDir == "" {
		t.Fatalf("in-memory GitDir==\"\" external strategy = (%+v, sawGitDir=%q, err=%v)", memRes, sawGitDir, err)
	}
	if string(sawHeadBytes) != ours.ID().String()+"\n" {
		t.Fatalf("scratch HEAD = %q, want %q", sawHeadBytes, ours.ID().String()+"\n")
	}
	// Args must pass "HEAD" rather than human OursLabel when GitDir == ""!
	if len(sawArgs) < 3 || sawArgs[len(sawArgs)-2] != "HEAD" {
		t.Fatalf("external strategy args = %v, want <head> == \"HEAD\"", sawArgs)
	}
}

func cutEnvPrefix(kv, prefix string) (string, bool) {
	if len(kv) >= len(prefix) && kv[:len(prefix)] == prefix {
		return kv[len(prefix):], true
	}
	return "", false
}
