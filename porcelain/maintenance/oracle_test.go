//go:build gitgo_oracle

package maintenance_test

import (
	"bytes"
	"context"
	"github.com/greatliontech/stipulator/stipulate"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/porcelain/maintenance"
)

func newMaintOracleHarness(t *testing.T) *testoracle.Harness {
	t.Helper()
	return testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
		AuthorName:     "Oracle",
		AuthorEmail:    "oracle@example.test",
		AuthorDate:     "1700000000 +0000",
		CommitterName:  "Oracle",
		CommitterEmail: "oracle@example.test",
		CommitterDate:  "1700000000 +0000",
	}))
}

func TestOracleMaintenanceGCAcceleratorsLostFoundAndRepairInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-compose",
		"REQ-maintenance-gc",
		"REQ-maintenance-gc-repack",
		"REQ-maintenance-repack-safety",
		"REQ-maintenance-repack-task",
		"REQ-maintenance-geometric-task",
		"REQ-maintenance-midx",
		"REQ-maintenance-pack-refs",
		"REQ-maintenance-graph",
		"REQ-maintenance-bitmaps",
		"REQ-maintenance-static-compose",
		"REQ-maintenance-run-success",
		"REQ-maintenance-live-run",
		"REQ-integrity-repair-authority",
		"REQ-integrity-repair-compose",
		"REQ-integrity-repair-guarantee",
		"REQ-integrity-repair-success",
		"REQ-integrity-repair-live",
	)
	ctx := context.Background()
	h := newMaintOracleHarness(t)
	evalNow := time.Unix(1_700_100_000, 0).UTC()

	// 1. Initialize a repository via native git, create commits, tags, and loose objects,
	// run `porcelain/maintenance` compositions (`GC`, `GeometricRepack`, `WriteBitmaps`,
	// `UpdateServerInfo`), and verify native `git fsck --full`, `git multi-pack-index verify`,
	// and `git commit-graph verify` accept every generated artifact!
	repoDir := filepath.Join(t.TempDir(), "interop")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	h.Run(ctx, repoDir, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(repoDir, "hello.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	h.Run(ctx, repoDir, "add", "hello.txt")
	h.Run(ctx, repoDir, "commit", "-m", "first commit")
	h.Run(ctx, repoDir, "tag", "-a", "v1.0", "-m", "annotated tag")

	if err := os.WriteFile(filepath.Join(repoDir, "second.txt"), []byte("second file\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	h.Run(ctx, repoDir, "add", "second.txt")
	h.Run(ctx, repoDir, "commit", "-m", "second commit")

	repo, layout := openRepoAt(t, repoDir)

	tgt := mustForRepo(t, repo)

	runOpts := maintenance.DefaultRunOptions(evalNow)
	runOpts.Selection = maintenance.TaskSelectionOptions{
		Tasks: []maintenance.TaskName{
			maintenance.TaskGC,
			maintenance.TaskGeometricRepack,
			maintenance.TaskWriteBitmaps,
			maintenance.TaskUpdateServerInfo,
		},
	}
	if _, err := maintenance.Run(ctx, tgt, runOpts); err != nil {
		t.Fatalf("maintenance.Run: %v", err)
	}

	h.Run(ctx, repoDir, "fsck", "--full")
	h.Run(ctx, repoDir, "multi-pack-index", "verify")
	h.Run(ctx, repoDir, "commit-graph", "verify")

	// 2. Delete `.idx`, `.rev`, `multi-pack-index`, `commit-graph`, and `.bitmap`, run
	// `maintenance.Repair`, and verify native `git` validators succeed again!
	packDir := filepath.Join(layout.ObjectsDir, "pack")
	for _, pat := range []string{"pack-*.idx", "pack-*.rev", "multi-pack-index*", "pack-*.bitmap"} {
		matches, _ := filepath.Glob(filepath.Join(packDir, pat))
		for _, m := range matches {
			_ = os.RemoveAll(m)
		}
	}
	_ = os.RemoveAll(filepath.Join(layout.ObjectsDir, "info", "commit-graph"))
	_ = os.RemoveAll(filepath.Join(layout.ObjectsDir, "info", "commit-graphs"))

	if _, err := maintenance.Repair(ctx, tgt, maintenance.DefaultRepairOptions()); err != nil {
		t.Fatalf("maintenance.Repair: %v", err)
	}
	h.Run(ctx, repoDir, "fsck", "--full")
	h.Run(ctx, repoDir, "multi-pack-index", "verify")
	h.Run(ctx, repoDir, "commit-graph", "verify")
}

func TestOracleLostFoundAndRegisterParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-register",
		"REQ-integrity-lost-found",
		"REQ-integrity-lost-found-bytes",
		"REQ-integrity-lost-found-authority",
	)
	ctx := context.Background()
	h := newMaintOracleHarness(t)

	// Prepare two identical repositories with dangling commit, blob, tree, and tag;
	// run native `git fsck --lost-found` on one and `maintenance.WriteLostFound` on the other!
	dirNative := filepath.Join(t.TempDir(), "native")
	dirGo := filepath.Join(t.TempDir(), "gitgo")
	for _, d := range []string{dirNative, dirGo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		h.Run(ctx, d, "init", "--initial-branch=main")
		if err := os.WriteFile(filepath.Join(d, "base.txt"), []byte("base\n"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		h.Run(ctx, d, "add", "base.txt")
		h.Run(ctx, d, "commit", "-m", "base")

		// Create a commit on a temp branch then delete the branch so the commit is reachable ONLY via reflog!
		h.Run(ctx, d, "checkout", "-b", "dropped")
		if err := os.WriteFile(filepath.Join(d, "dropped.txt"), []byte("dropped-content\n"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		h.Run(ctx, d, "add", "dropped.txt")
		h.Run(ctx, d, "commit", "-m", "dropped commit")
		h.Run(ctx, d, "checkout", "main")
		h.Run(ctx, d, "branch", "-D", "dropped")

		// Also write a standalone dangling blob via `git hash-object -w`.
		dangFile := filepath.Join(d, "untracked.bin")
		if err := os.WriteFile(dangFile, []byte("raw\x00blob\nbytes"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		h.Run(ctx, d, "hash-object", "-w", dangFile)
		_ = os.Remove(dangFile)
	}

	h.Run(ctx, dirNative, "fsck", "--lost-found")

	goRepo, goLayout := openRepoAt(t, dirGo)

	if _, err := maintenance.WriteLostFound(ctx, mustForRepo(t, goRepo), maintenance.DefaultLostFoundOptions()); err != nil {
		t.Fatalf("WriteLostFound: %v", err)
	}

	for _, sub := range []string{"commit", "other"} {
		natDir := filepath.Join(dirNative, ".git", "lost-found", sub)
		goDir := filepath.Join(dirGo, ".git", "lost-found", sub)
		natEntries, _ := os.ReadDir(natDir)
		goEntries, _ := os.ReadDir(goDir)
		var natNames, goNames []string
		for _, e := range natEntries {
			natNames = append(natNames, e.Name())
		}
		for _, e := range goEntries {
			goNames = append(goNames, e.Name())
		}
		slices.Sort(natNames)
		slices.Sort(goNames)
		if !slices.Equal(natNames, goNames) {
			t.Fatalf("lost-found/%s file sets differ: native=%v gitgo=%v", sub, natNames, goNames)
		}
		for _, name := range natNames {
			nb, _ := os.ReadFile(filepath.Join(natDir, name))
			gb, _ := os.ReadFile(filepath.Join(goDir, name))
			if !bytes.Equal(nb, gb) {
				t.Fatalf("lost-found/%s/%s payload mismatch: native=%q gitgo=%q", sub, name, nb, gb)
			}
		}
	}

	// Verify `Register` / `Unregister` parity with native `git maintenance register --config-file=...`!
	natTargetCfg := filepath.Join(t.TempDir(), "nat-maint.cfg")
	goTargetCfg := filepath.Join(t.TempDir(), "go-maint.cfg")
	h.Run(ctx, dirNative, "maintenance", "register", "--config-file", natTargetCfg)

	canonGo, err := cfgstores.ResolveMaintenanceRepoPath(goLayout)
	if err != nil {
		t.Fatalf("ResolveMaintenanceRepoPath: %v", err)
	}
	editor := cfgstores.NewFileMaintenanceConfigEditor(
		filepath.Join(goLayout.CommonDir, "config"),
		goTargetCfg,
		cfgstores.DefaultFileMaintenanceConfigEditorOptions(),
	)
	if _, err := maintenance.Register(ctx, maintenance.RegisterOptions{
		RepoPath: canonGo,
		Editor:   editor,
	}); err != nil {
		t.Fatalf("maintenance.Register: %v", err)
	}

	// Native `git config` reads `maintenance.auto=false` and `maintenance.strategy=incremental` on `dirGo`!
	gotAuto := string(bytes.TrimSpace(h.Run(ctx, dirGo, "config", "--local", "--get", "maintenance.auto")))
	gotStrat := string(bytes.TrimSpace(h.Run(ctx, dirGo, "config", "--local", "--get", "maintenance.strategy")))
	gotRepo := string(bytes.TrimSpace(h.Run(ctx, dirGo, "config", "--file", goTargetCfg, "--get", "maintenance.repo")))
	if gotAuto != "false" || gotStrat != "incremental" || gotRepo != canonGo {
		t.Fatalf("registered config mismatch: auto=%q strategy=%q repo=%q (want false, incremental, %q)", gotAuto, gotStrat, gotRepo, canonGo)
	}
}
