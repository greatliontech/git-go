//go:build unix

package host_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestSnapshotHostEnvironmentUnixOwnershipAndSymlinks(t *testing.T) {
	stipulate.Covers(t,
		"REQ-host-like-git-trust",
		"REQ-host-trust-refused",
	)

	ctx := context.Background()
	root := t.TempDir()
	safeDirKey := config.MustNewKey("safe", "", "directory")

	realProjects := filepath.Join(root, "real-projects")
	realRepo := filepath.Join(realProjects, "app")
	realGitDir := filepath.Join(realRepo, ".git")
	if err := os.MkdirAll(realGitDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", realGitDir, err)
	}

	linkProjects := filepath.Join(root, "link-projects")
	if err := os.Symlink(realProjects, linkProjects); err != nil {
		t.Fatalf("Symlink(%s -> %s): %v", linkProjects, realProjects, err)
	}
	symlinkRepo := filepath.Join(linkProjects, "app")

	// 1. SnapshotHostEnvironment trusts a repository on t.TempDir() owned by the current process UID.
	hostEnv := host.SnapshotHostEnvironment()
	ownedChecker := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment: hostEnv,
	})
	ownedCand := host.CandidateRepo{
		Path:         symlinkRepo,
		GitDir:       filepath.Join(symlinkRepo, ".git"),
		WorktreeRoot: symlinkRepo,
	}
	if err := ownedChecker.CheckTrust(ctx, ownedCand); err != nil {
		t.Fatalf("SnapshotHostEnvironment CheckTrust on owned temp repo failed: %v", err)
	}

	// 2. With GIT_TEST_ASSUME_DIFFERENT_OWNER=1, SnapshotHostEnvironment refuses the symlinked repo
	// until whitelisted via canonical real-projects/* (exercising hostEvalSymlinks) AND also resolves
	// non-existent child paths beneath symlinked ancestors (exercising hostLstat and hostReadlink).
	t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
	assumedForeignEnv := host.SnapshotHostEnvironment()

	noExceptionChecker := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment: assumedForeignEnv,
	})
	if err := noExceptionChecker.CheckTrust(ctx, ownedCand); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("CheckTrust under GIT_TEST_ASSUME_DIFFERENT_OWNER=1 = %v, want ErrUntrusted", err)
	}

	realAllowView := mustBuildConfigView(t, config.ScopeGlobal,
		config.Entry{Key: safeDirKey, Value: filepath.ToSlash(realProjects) + "/*"},
	)
	realAllowChecker := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{
		Environment:   assumedForeignEnv,
		ProtectedView: realAllowView,
	})
	if err := realAllowChecker.CheckTrust(ctx, ownedCand); err != nil {
		t.Fatalf("CheckTrust on symlinked repo with real-projects/* safe.directory failed: %v", err)
	}

	// Non-existent child under symlinked directory resolves ancestor symlink via hostLstat/hostReadlink.
	uncreatedViaLink := filepath.Join(linkProjects, "not-yet-created")
	uncreatedCand := host.CandidateRepo{
		Path:         uncreatedViaLink,
		GitDir:       filepath.Join(uncreatedViaLink, ".git"),
		WorktreeRoot: uncreatedViaLink,
	}
	if err := realAllowChecker.CheckTrust(ctx, uncreatedCand); err != nil {
		t.Fatalf("CheckTrust on uncreated child under symlinked parent failed: %v", err)
	}
}
