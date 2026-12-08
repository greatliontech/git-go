package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
)

func TestShowcase(t *testing.T) {
	ctx := context.Background()

	var out bytes.Buffer
	if err := run(ctx, &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	rendered := out.String()
	if strings.TrimSpace(rendered) == "" {
		t.Fatal("expected non-empty output")
	}
	for _, want := range []string{
		"1. SHA-1 -> SHA-256 sync:",
		"2. SHA-256 -> SHA-1 sync:",
		"parent_matches_c2=true subtree_preserved=true blob_preserved=true",
		"dual_store_exact=true",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("output missing %q:\n%s", want, rendered)
		}
	}

	rep, err := executeBidirectionalSync(ctx)
	if err != nil {
		t.Fatalf("executeBidirectionalSync: %v", err)
	}
	if rep.SHA1Commit2.Format() != object.SHA1 || rep.SHA1Commit3.Format() != object.SHA1 {
		t.Fatalf("expected SHA-1 commit formats, got %s and %s", rep.SHA1Commit2.Format(), rep.SHA1Commit3.Format())
	}
	if rep.SHA256Commit2.Format() != object.SHA256 || rep.SHA256Commit3.Format() != object.SHA256 {
		t.Fatalf("expected SHA-256 commit formats, got %s and %s", rep.SHA256Commit2.Format(), rep.SHA256Commit3.Format())
	}
	if rep.SHA1Commit3Parent != rep.SHA1Commit2 {
		t.Fatalf("expected synced SHA-1 commit parent %s to equal original SHA-1 commit %s",
			rep.SHA1Commit3Parent, rep.SHA1Commit2)
	}
	if rep.SyncedSubtreeID != rep.OriginalSubtreeID {
		t.Fatalf("untouched subtree ID drifted across round-trip: got %s, want %s",
			rep.SyncedSubtreeID, rep.OriginalSubtreeID)
	}
	if rep.SyncedBlobID != rep.OriginalBlobID {
		t.Fatalf("untouched blob ID drifted across round-trip: got %s, want %s",
			rep.SyncedBlobID, rep.OriginalBlobID)
	}
	if rep.PersistedPairs < 8 {
		t.Fatalf("expected persisted loose-object-idx pairs >= 8, got %d", rep.PersistedPairs)
	}
	if !rep.DualViewMatches {
		t.Fatal("expected TranslatingStore compatibility view bytes to match native SHA-1 commit bytes")
	}
}
