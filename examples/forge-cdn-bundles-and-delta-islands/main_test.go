package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestShowcase(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	got := out.String()
	if strings.TrimSpace(got) == "" {
		t.Fatal("expected non-empty showcase output")
	}
	for _, want := range []string{
		"pool_objects=16 upstream_objects=8 blobless_objects=6 core_island_spans=1",
		"object_info_items=2 blob_kind=blob",
		"cdn_bundle_downloads=1 incremental_common=1 partial_blob_omitted=true",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}
