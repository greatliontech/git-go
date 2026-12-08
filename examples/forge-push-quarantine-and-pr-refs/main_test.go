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
		"initial_objects=3 after_3_rejections=3 quarantine_sessions=5",
		"cert_nonce=OK cert_signer=alice@acme.example",
		"takeover_dest=refs/pulls/1/head",
		"sideband=Created PR #1 targeting main (refs/pulls/1/head)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}
