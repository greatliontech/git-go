package main

import (
	"bytes"
	"context"
	"slices"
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
	got, err := runGlobShowcase(ctx, &detailBuf)
	if err != nil {
		t.Fatalf("runGlobShowcase failed: %v", err)
	}
	if got.PrunedTreeReads >= got.UnprunedTreeReads {
		t.Fatalf("expected SubtreeMatcher to prune child tree loads: pruned=%d unpruned=%d", got.PrunedTreeReads, got.UnprunedTreeReads)
	}
	wantPruned := []string{
		"services/auth/handler.go",
		"services/auth/handler_test.go",
		"services/billing/api.pb.go",
		"services/billing/api.proto",
	}
	if !slices.Equal(got.PrunedDiffPaths, wantPruned) {
		t.Fatalf("PrunedDiffPaths = %v, want %v", got.PrunedDiffPaths, wantPruned)
	}
	wantPathspec := []string{
		"services/auth/handler.go",
		"services/billing/api.proto",
	}
	if !slices.Equal(got.PathspecDiffPaths, wantPathspec) {
		t.Fatalf("PathspecDiffPaths = %v, want %v", got.PathspecDiffPaths, wantPathspec)
	}
	if !got.CaseFoldMatched {
		t.Fatal("expected :(glob,icase) custom GlobCompiler match")
	}
	wantRefs := []string{
		"refs/remotes/origin/main",
		"refs/remotes/origin/release/v2",
	}
	if !slices.Equal(got.MappedTrackingRefs, wantRefs) {
		t.Fatalf("MappedTrackingRefs = %v, want %v", got.MappedTrackingRefs, wantRefs)
	}
	if got.ReverseMappedRef != "refs/heads/release/v2" {
		t.Fatalf("ReverseMappedRef = %q, want %q", got.ReverseMappedRef, "refs/heads/release/v2")
	}
}
