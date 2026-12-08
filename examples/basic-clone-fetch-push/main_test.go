package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestBasicCloneFetchPush(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"Alice pushed ",
		"Bob fetched refs/remotes/origin/main = ",
		"match=true",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}
