package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestShowcase(t *testing.T) {
	ctx := context.Background()
	var out bytes.Buffer
	if err := run(ctx, &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	got := out.String()
	if got == "" {
		t.Fatal("expected non-empty showcase output")
	}

	// 1 orphan root + 1 single-shard update + 12 parallel worker commits = 14 commits;
	// 3 initial shards + 12 parallel worker shards = 15 shards;
	// 2 new blobs + 3 modified spine trees + 1 commit = 6 objects persisted in single-shard update,
	// with 3 already-held links pruned (parent commit + 2 untouched sibling shard trees).
	for _, want := range []string{
		"orphan_root_parents=0 ledger_commits=14 total_shards=15",
		"single_shard_batch_objects=6 pruned_held_links=3 siblings_deduplicated=true",
		"zero_worktree_pollution=true audit_refs=refs/evidence/ci-runs app_blob_in_audit=false",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}
