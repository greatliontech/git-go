package main

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
)

func TestShowcase(t *testing.T) {
	ctx := context.Background()

	var runBuf bytes.Buffer
	if err := run(ctx, &runBuf); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if runBuf.Len() == 0 {
		t.Fatal("expected non-empty showcase output")
	}

	var detailBuf bytes.Buffer
	got, err := runStackedShowcase(ctx, &detailBuf)
	if err != nil {
		t.Fatalf("runStackedShowcase failed: %v", err)
	}
	if !slices.Equal(got.RerereAutoUpdated, []string{"config.txt"}) {
		t.Fatalf("RerereAutoUpdated = %v, want [config.txt]", got.RerereAutoUpdated)
	}
	if got.RestackedAuthParent != got.MainTipID {
		t.Fatalf("RestackedAuthParent = %s, want MainTipID %s", got.RestackedAuthParent, got.MainTipID)
	}
	if !strings.Contains(got.StackUIFiles["config.txt"], "timeout=30 // merged with auth stack") {
		t.Fatalf("unexpected replayed config.txt: %q", got.StackUIFiles["config.txt"])
	}
	for _, wantFile := range []string{"auth/token.go", "ui/login.go", "security/headers.go"} {
		if got.StackUIFiles[wantFile] == "" {
			t.Fatalf("missing expected file %q on restacked stack/ui", wantFile)
		}
	}
	if got.DirtyHeadBranch.String() != "refs/heads/main" {
		t.Fatalf("DirtyHeadBranch = %s, want refs/heads/main", got.DirtyHeadBranch)
	}
	if !got.DirtyStagedPresent {
		t.Fatal("expected staged_wip.txt to remain staged in untouched on-disk worktree")
	}
	if !strings.Contains(got.DirtyWorktreeAppBody, "Version = 99 // local WIP edit") {
		t.Fatalf("on-disk dirty app.go was disturbed: %q", got.DirtyWorktreeAppBody)
	}
}
