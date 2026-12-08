package main

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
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
	got, err := runPCREShowcase(ctx, &detailBuf)
	if err != nil {
		t.Fatalf("runPCREShowcase failed: %v", err)
	}
	if got.DirectMatchText != "prod:prod" {
		t.Fatalf("DirectMatchText = %q, want %q", got.DirectMatchText, "prod:prod")
	}
	if got.GrepMatchedPath != "config/auth.yaml" || got.GrepExtractedToken != "live_k9x2m7" {
		t.Fatalf("grep outcome = (%q, %q), want (config/auth.yaml, live_k9x2m7)", got.GrepMatchedPath, got.GrepExtractedToken)
	}
	if !slices.Equal(got.FilteredCommitIDs, []object.ID{got.AuthCommitID}) {
		t.Fatalf("FilteredCommitIDs = %v, want [%s]", got.FilteredCommitIDs, got.AuthCommitID)
	}
	if !slices.Equal(got.PickaxeCommitIDs, []object.ID{got.RotateCommitID}) {
		t.Fatalf("PickaxeCommitIDs = %v, want [%s]", got.PickaxeCommitIDs, got.RotateCommitID)
	}
	if !slices.Equal(got.DiffPickaxePaths, []string{"internal/vault.go"}) {
		t.Fatalf("DiffPickaxePaths = %v, want [internal/vault.go]", got.DiffPickaxePaths)
	}
}
