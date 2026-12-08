package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestBasicInitCommitLog(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"add app entry point",
		"initial commit",
		`HEAD:README.md => "# Demo\n"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}
