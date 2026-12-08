package main

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
)

func TestShowcase(t *testing.T) {
	ctx := context.Background()

	var runBuf bytes.Buffer
	if err := run(ctx, &runBuf); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if runBuf.Len() == 0 {
		t.Fatal("expected non-empty showcase output")
	}

	var detailBuf bytes.Buffer
	got, err := runPatchMailShowcase(ctx, &detailBuf)
	if err != nil {
		t.Fatalf("runPatchMailShowcase failed: %v", err)
	}

	wantSubjects := []string{
		"server: drain active connections on shutdown",
		"metrics: add connection drain counter",
	}
	if !slices.Equal(got.DecodedSubjects, wantSubjects) {
		t.Fatalf("DecodedSubjects = %v, want %v", got.DecodedSubjects, wantSubjects)
	}
	if len(got.GeneratedFilenames) != 2 || !got.SignedOffPresent || got.ParsedPatchFiles != 2 {
		t.Fatalf("mailinfo/patch invariants failed: filenames=%v signedOff=%v parsedFiles=%d",
			got.GeneratedFilenames, got.SignedOffPresent, got.ParsedPatchFiles)
	}
	if !strings.Contains(got.DirectPreviewServer, "drainConnections()") {
		t.Fatalf("unexpected diff/patch ApplyWireBytes preview: %q", got.DirectPreviewServer)
	}
	if !got.DirtyWhitespaceFlagged || !got.SeriesWhitespaceClean {
		t.Fatalf("whitespace check invariants failed: dirtyFlagged=%v seriesClean=%v",
			got.DirtyWhitespaceFlagged, got.SeriesWhitespaceClean)
	}
	if got.AppliedCommitCount != 2 {
		t.Fatalf("AppliedCommitCount = %d, want 2", got.AppliedCommitCount)
	}
	if !strings.Contains(got.MergedServerContent, "initTracing()") ||
		!strings.Contains(got.MergedServerContent, "drainConnections()") {
		t.Fatalf("expected 3-way merged server.go to retain both diverged header and patch change:\n%s", got.MergedServerContent)
	}
	if !strings.Contains(got.MetricsFileContent, "ExportMetrics()") {
		t.Fatalf("unexpected metrics.go after AM: %q", got.MetricsFileContent)
	}
}
