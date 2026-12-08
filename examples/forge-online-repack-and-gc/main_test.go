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
		"gc_written_packs=2 cruft_packs=1 immediate_retired=1 deferred_while_pinned=1",
		"concurrent_stream_bytes=16384 post_unpin_swept=1 active_packs_final=2",
		"midx_bitmap_live=true",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}
