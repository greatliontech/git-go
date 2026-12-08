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
		"seed_commit=6cda1a5ab1c148e1be889f19d29559f89b207ac6",
		"http_commit=0a7a6d954ff20db874e8732736bb2a8ad0cd5357",
		"ssh_banner=Hi alice (user-alice)! You have successfully authenticated, but Forge does not provide shell access.",
		"ssh_commit=1352c83c00ec0908108328ce0559efd5dc017db9",
		"lfs_hybrid_endpoint=http://127.0.0.1:",
		"/acme/engine.git/info/lfs",
		"lfs_ssh_oid=72aa5a3e156cec86247968e86f4f3312bfb5fb1c0aef31d3a7ed99dbfb41bb9f lfs_ssh_size=51",
		"git_daemon_tip=1352c83c00ec0908108328ce0559efd5dc017db9 match=true",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}
