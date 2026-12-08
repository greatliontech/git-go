//go:build windows

package host_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/host"
)

func TestWindowsOwnershipTrustSnapshotAndHomeEquality(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	snap := host.SnapshotHostEnvironment()
	tmpDir := t.TempDir()

	checker := host.LikeGitOwnershipTrust(host.OwnershipTrustOptions{Environment: snap})
	if err := checker.CheckTrust(ctx, host.CandidateRepo{
		Path:         tmpDir,
		GitDir:       filepath.Join(tmpDir, ".git"),
		WorktreeRoot: tmpDir,
	}); err != nil {
		t.Fatalf("LikeGitOwnershipTrust on current-user TempDir failed: %v", err)
	}
}
