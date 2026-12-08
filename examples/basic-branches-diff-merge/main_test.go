package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestBasicBranchesDiffMerge(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"Diff main..feature (1 file changed):",
		"+line 2 from feature",
		"clean=true",
		"Branches: feature, main | Tag: refs/tags/v0.1.0 (",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}
