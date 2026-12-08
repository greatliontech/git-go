//go:build windows

package host_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/host"
)

func TestWindowsOwnershipTrustSnapshotAndHomeEquality(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	snap := host.SnapshotHostEnvironment()
	tmpDir := t.TempDir()
	gitDir := filepath.Join(tmpDir, ".git")
	if err := os.Mkdir(gitDir, 0o755); err != nil {
		t.Fatalf("Mkdir(%q): %v", gitDir, err)
	}

	checker := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{Environment: snap})
	if err := checker.CheckTrust(ctx, host.CandidateRepo{
		Path:         tmpDir,
		GitDir:       gitDir,
		WorktreeRoot: tmpDir,
	}); err != nil {
		t.Fatalf("LikeGitOwnershipTrust on current-user TempDir failed: %v", err)
	}

	// Missing GitDir fails ownership probing with ErrUntrusted.
	if err := checker.CheckTrust(ctx, host.CandidateRepo{
		Path:         tmpDir,
		GitDir:       filepath.Join(tmpDir, "missing.git"),
		WorktreeRoot: tmpDir,
	}); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("LikeGitOwnershipTrust with missing GitDir = %v, want ErrUntrusted", err)
	}

	// HomeDir / RealHomeDir equality succeeds case-insensitively.
	if home, ok := snap.HomeDir(); ok && home != "" {
		for _, candidate := range []string{home, strings.ToUpper(home)} {
			if err := checker.CheckTrust(ctx, host.CandidateRepo{
				Path:         candidate,
				GitDir:       candidate,
				WorktreeRoot: candidate,
			}); err != nil {
				t.Fatalf("LikeGitOwnershipTrust on current-user HomeDir %q failed: %v", candidate, err)
			}
		}
	}
	if realHome, ok := snap.RealHomeDir(); ok && realHome != "" {
		if err := checker.CheckTrust(ctx, host.CandidateRepo{
			Path:         realHome,
			GitDir:       realHome,
			WorktreeRoot: realHome,
		}); err != nil {
			t.Fatalf("LikeGitOwnershipTrust on current-user RealHomeDir %q failed: %v", realHome, err)
		}
	}

	// GIT_TEST_ASSUME_DIFFERENT_OWNER forces untrusted rejection.
	foreignEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_TEST_ASSUME_DIFFERENT_OWNER": "1"},
	})
	foreignChecker := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{Environment: foreignEnv})
	if err := foreignChecker.CheckTrust(ctx, host.CandidateRepo{
		Path:         tmpDir,
		GitDir:       gitDir,
		WorktreeRoot: tmpDir,
	}); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("LikeGitOwnershipTrust with GIT_TEST_ASSUME_DIFFERENT_OWNER=1 = %v, want ErrUntrusted", err)
	}
}
