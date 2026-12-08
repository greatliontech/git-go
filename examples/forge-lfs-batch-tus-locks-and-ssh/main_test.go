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
		"range_status=206 range_bytes=32",
		"corrupt_abort_repanics=1 tus_resumed_from=4096 tus_adapter=tus",
		"http_lock_path=assets/hero.psd",
		"ssh_lock_path=models/character.blend",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}
