package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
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
	got, err := runCompatibilityStack(ctx, &detailBuf)
	if err != nil {
		t.Fatalf("runCompatibilityStack failed: %v", err)
	}
	if got.ConditionalTag != "production" {
		t.Fatalf("ConditionalTag = %q, want %q", got.ConditionalTag, "production")
	}
	if !got.EditedConfigComment {
		t.Fatal("expected lossless config edit to preserve leading comment")
	}
	if !got.IgnoredArtifact || !got.UserIgnoreOrigin || !got.UnignoredException {
		t.Fatalf("ignore invariants failed: IgnoredArtifact=%v UserIgnoreOrigin=%v UnignoredException=%v",
			got.IgnoredArtifact, got.UserIgnoreOrigin, got.UnignoredException)
	}
	if got.ResolvedAttrCount < 3 {
		t.Fatalf("ResolvedAttrCount = %d, want >= 3 (.gitattributes text, eol, ident)", got.ResolvedAttrCount)
	}
	if strings.Contains(got.CleanedBlob, "\r") || !strings.Contains(got.CleanedBlob, "$Id$") {
		t.Fatalf("unexpected cleaned blob %q", got.CleanedBlob)
	}
	if !strings.Contains(got.SmudgedWorkspace, "$Id: ") {
		t.Fatalf("expected smudged stream to expand $Id$, got %q", got.SmudgedWorkspace)
	}
	if !got.InvalidRefRejected || !got.UnsafeIndexRejected {
		t.Fatalf("expected policy validators to reject invalid ref (%v) and unsafe index path (%v)", got.InvalidRefRejected, got.UnsafeIndexRejected)
	}
	if !got.FsckClean || got.CheckedObjects == 0 {
		t.Fatalf("fsck = (clean=%v, checked=%d, findings=%+v), want clean with non-zero checked objects",
			got.FsckClean, got.CheckedObjects, got.FsckFindings)
	}
	if got.ParentViaTildeID != got.CommitOneID {
		t.Fatalf("HEAD~1 = %s, want %s", got.ParentViaTildeID, got.CommitOneID)
	}
	if got.ReflogZeroID != got.CommitTwoID {
		t.Fatalf("HEAD@{0} = %s, want %s", got.ReflogZeroID, got.CommitTwoID)
	}
	if got.ReflogOneID != got.CommitOneID {
		t.Fatalf("HEAD@{1} = %s, want %s", got.ReflogOneID, got.CommitOneID)
	}
	if got.ReflogDateID != got.CommitOneID {
		t.Fatalf("HEAD@{date} = %s, want %s", got.ReflogDateID, got.CommitOneID)
	}
	if got.CanonicalAuthor.Name != "Ada Lovelace" || got.CanonicalAuthor.Email != "ada@example.com" {
		t.Fatalf("mailmap canonical author = %+v, want Ada Lovelace <ada@example.com>", got.CanonicalAuthor)
	}
}

func TestSymlinkedTempDirTrust(t *testing.T) {
	base := t.TempDir()
	realTmp := filepath.Join(base, "real-tmp")
	if err := os.MkdirAll(realTmp, 0o755); err != nil {
		t.Fatal(err)
	}
	linkTmp := filepath.Join(base, "link-tmp")
	if err := os.Symlink(realTmp, linkTmp); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", linkTmp)
	if runtime.GOOS == "windows" {
		t.Setenv("TMP", linkTmp)
		t.Setenv("TEMP", linkTmp)
	}

	var out bytes.Buffer
	if err := run(context.Background(), &out); err != nil {
		t.Fatalf("run under symlinked TMPDIR failed: %v", err)
	}
}
