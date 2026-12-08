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

	// Each of the 26 sandboxes has 2 tenant-prefixed refs in the shared reftable:
	// shared/refs/heads/main and private/HEAD (26 * 2 = 52).
	for _, want := range []string{
		"sandboxes=26 distinct_commits=26 base_packs=1 base_objects=5",
		"reftable_total_tenant_refs=52 unwrap_escaped=false",
		"first_agent=agent-00 commit=",
		"last_agent=agent-25 commit=",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}
