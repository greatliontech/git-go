package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestBasicInMemoryRepo(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"append v2",
		"initial commit",
		"+v2",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}
