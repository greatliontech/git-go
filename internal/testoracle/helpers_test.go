package testoracle

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFakeOracleScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write script %s: %v", p, err)
	}
	return p
}

func validBuildOptionsOutput(pin GitPinSpec) string {
	lines := []string{
		"git version " + pin.Version,
		"cpu: x86_64",
		"built from commit: " + pin.Commit,
	}
	lines = append(lines, pin.RequiredBuildLines...)
	lines = append(lines, pin.Compressor)
	return strings.Join(lines, "\n") + "\n"
}

func stubLibc(ver string) LibcProbeFunc {
	return func(_ context.Context, _ string) (string, error) {
		return ver, nil
	}
}
