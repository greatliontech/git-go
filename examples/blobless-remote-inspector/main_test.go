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

	for _, want := range []string{
		"pruned_commits=2 hydrated_blobs=2 uninspected_blobs_absent=3",
		`subject="tighten token expiry bound"`,
		`subject="initial platform import"`,
		"patch_has_300_ttl=true",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "refresh architecture documentation") {
		t.Fatalf("expected unrelated docs commit to be pruned:\n%s", got)
	}
}
