//go:build gitgo_oracle

package idxfile_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/stores/index/file"
	"github.com/greatliontech/stipulator/stipulate"
)

func writeOracleWorkFile(t *testing.T, repo, rel string, content []byte, mode os.FileMode) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(full, mode); err != nil {
		t.Fatal(err)
	}
}

func listOracleSharedIndexes(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "sharedindex.") {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	return names
}

func TestIndexFileStoreNativeGitOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-file-inputs",
		"REQ-index-file-config-version",
		"REQ-index-file-version-write",
		"REQ-index-file-header",
		"REQ-index-file-byte-order",
		"REQ-index-file-versions-read",
		"REQ-index-file-entry-fields",
		"REQ-index-file-mode",
		"REQ-index-file-flags",
		"REQ-index-file-extended-flags",
		"REQ-index-file-extended-version",
		"REQ-index-file-path-padding",
		"REQ-index-file-path-v4",
		"REQ-index-file-checksum-write",
		"REQ-index-file-checksum-read",
		"REQ-index-file-split-read",
		"REQ-index-file-split-zero",
		"REQ-index-file-split-check",
		"REQ-index-file-split-bitmaps",
		"REQ-index-file-split-write",
		"REQ-index-file-shared-publication",
		"REQ-index-file-split-default",
		"REQ-index-file-index-exclusion",
		"REQ-index-file-index-publish",
		"REQ-index-file-index-name-durable",
		"REQ-index-file-record-read",
		"REQ-index-file-no-index",
		"REQ-index-file-native-read",
		"REQ-index-file-native-write",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	baseDir := t.TempDir()
	repo := filepath.Join(baseDir, "repo")
	h.Run(ctx, baseDir, "init", repo)
	h.Run(ctx, repo, "config", "user.name", "Oracle Tester")
	h.Run(ctx, repo, "config", "user.email", "oracle@example.com")

	writeOracleWorkFile(t, repo, "cone/app.go", []byte("package main\n"), 0o644)
	writeOracleWorkFile(t, repo, "outside/lib.go", []byte("package outside\n"), 0o644)
	writeOracleWorkFile(t, repo, "scripts/build.sh", []byte("#!/bin/sh\nexit 0\n"), 0o755)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "initial")

	gitDir := filepath.Join(repo, ".git")

	// 1. Round-trip DIRC v2, v3, and v4 single-file index writes verified by native git.
	blobOut := h.RunTrimmed(ctx, repo, "hash-object", "-w", "--stdin")
	emptyBlobID, err := object.ParseID(object.SHA1, blobOut)
	if err != nil {
		t.Fatalf("ParseID emptyBlob: %v", err)
	}

	for _, ver := range []uint32{2, 3, 4} {
		store, err := idxfile.Open(ctx, gitDir, object.SHA1, idxfile.Options{
			Version:        ver,
			WriteCacheTree: true,
			WaitBound:      100 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("Open v%d: %v", ver, err)
		}

		snap, err := store.ReadIndex(ctx)
		if err != nil {
			_ = store.Close()
			t.Fatalf("ReadIndex v%d: %v", ver, err)
		}
		next := snap.Index.Clone()
		flags := index.Flags{}
		if ver >= 3 {
			flags.SkipWorktree = true
		}
		if err := next.Set(index.Entry{
			Path:  "cone/generated.txt",
			Mode:  object.ModeRegular,
			ID:    emptyBlobID,
			Stage: index.StageMerged,
			Flags: flags,
		}); err != nil {
			_ = store.Close()
			t.Fatalf("next.Set v%d: %v", ver, err)
		}
		if _, err := store.ReplaceIndex(ctx, snap, next); err != nil {
			_ = store.Close()
			t.Fatalf("ReplaceIndex v%d: %v", ver, err)
		}
		_ = store.Close()

		h.Run(ctx, repo, "fsck", "--cache")
		stageOut := h.RunTrimmed(ctx, repo, "ls-files", "--stage", "--debug")
		if !strings.Contains(stageOut, "cone/generated.txt") {
			t.Fatalf("v%d: expected ls-files to include cone/generated.txt:\n%s", ver, stageOut)
		}
	}

	// 2. Native sparse-index (`sdir` + `040000` entries) preservation across unwrapped ReadIndex/ReplaceIndex.
	h.Run(ctx, repo, "reset", "--hard", "HEAD")
	h.Run(ctx, repo, "sparse-checkout", "init", "--cone", "--sparse-index")
	h.Run(ctx, repo, "sparse-checkout", "set", "cone")

	sparseBefore := h.RunTrimmed(ctx, repo, "ls-files", "--stage", "--sparse")
	if !strings.Contains(sparseBefore, "040000 ") || !strings.Contains(sparseBefore, "outside/") {
		t.Fatalf("expected native sparse-index to contain 040000 outside/, got:\n%s", sparseBefore)
	}

	sparseStore, err := idxfile.Open(ctx, gitDir, object.SHA1, idxfile.Options{
		WriteCacheTree: true,
	})
	if err != nil {
		t.Fatalf("Open sparseStore: %v", err)
	}
	defer func() { _ = sparseStore.Close() }()

	snapSparse, err := sparseStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex sparseStore: %v", err)
	}
	if !snapSparse.Index.HasSparseDirs() {
		t.Fatalf("expected unwrapped ReadIndex to preserve sdir entries")
	}

	unchangedSnap, err := sparseStore.ReplaceIndex(ctx, snapSparse, snapSparse.Index)
	if err != nil {
		t.Fatalf("ReplaceIndex unchanged sparseStore: %v", err)
	}
	h.Run(ctx, repo, "fsck", "--cache")

	nextSparse := unchangedSnap.Index.Clone()
	if err := nextSparse.Set(index.Entry{
		Path:  "cone/in-cone-new.txt",
		Mode:  object.ModeRegular,
		ID:    emptyBlobID,
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatalf("nextSparse.Set: %v", err)
	}
	if _, err := sparseStore.ReplaceIndex(ctx, unchangedSnap, nextSparse); err != nil {
		t.Fatalf("ReplaceIndex sparseStore: %v", err)
	}

	sparseAfter := h.RunTrimmed(ctx, repo, "ls-files", "--stage", "--sparse")
	if !strings.Contains(sparseAfter, "040000 ") || !strings.Contains(sparseAfter, "outside/") || !strings.Contains(sparseAfter, "cone/in-cone-new.txt") {
		t.Fatalf("expected preserved 040000 outside/ and new cone/in-cone-new.txt after single-file sparse round-trip, got:\n%s", sparseAfter)
	}
	h.Run(ctx, repo, "write-tree")
	h.Run(ctx, repo, "fsck", "--cache")

	// 3. Split-index fresh publication, incremental delta write, and external SharedDir interop with native git.
	splitRepo := filepath.Join(baseDir, "split-repo")
	h.Run(ctx, baseDir, "init", splitRepo)
	h.Run(ctx, splitRepo, "config", "user.name", "Oracle Tester")
	h.Run(ctx, splitRepo, "config", "user.email", "oracle@example.com")
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt"} {
		writeOracleWorkFile(t, splitRepo, name, []byte(name+"\n"), 0o644)
	}
	writeOracleWorkFile(t, splitRepo, "scripts/build.sh", []byte("#!/bin/sh\nexit 0\n"), 0o755)
	h.Run(ctx, splitRepo, "add", ".")
	h.Run(ctx, splitRepo, "commit", "-m", "initial")

	splitGitDir := filepath.Join(splitRepo, ".git")
	splitEmptyHex := h.RunTrimmed(ctx, splitRepo, "hash-object", "-w", "--stdin")
	splitEmptyID, err := object.ParseID(object.SHA1, splitEmptyHex)
	if err != nil {
		t.Fatalf("ParseID splitEmptyID: %v", err)
	}

	splitOpts := idxfile.DefaultOptions()
	splitOpts.SplitIndex = true
	splitOpts.MaxSplitPercent = 20
	splitOpts.WaitBound = 100 * time.Millisecond

	splitStore, err := idxfile.Open(ctx, splitGitDir, object.SHA1, splitOpts)
	if err != nil {
		t.Fatalf("Open splitStore: %v", err)
	}
	defer func() { _ = splitStore.Close() }()

	snapSplit0, err := splitStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex splitStore: %v", err)
	}
	snapSplit1, err := splitStore.ReplaceIndex(ctx, snapSplit0, snapSplit0.Index)
	if err != nil {
		t.Fatalf("fresh split ReplaceIndex: %v", err)
	}
	sharedAfterFresh := listOracleSharedIndexes(t, splitGitDir)
	if len(sharedAfterFresh) != 1 {
		t.Fatalf("expected 1 sharedindex after fresh split write, got %v", sharedAfterFresh)
	}
	h.Run(ctx, splitRepo, "fsck", "--cache")

	// Incremental split-index delta write (1 of 6 entries = 16.6% <= 20%).
	nextSplit := snapSplit1.Index.Clone()
	if err := nextSplit.Set(index.Entry{
		Path:  "c.txt",
		Mode:  object.ModeRegular,
		ID:    splitEmptyID,
		Stage: index.StageMerged,
		Flags: index.Flags{SkipWorktree: true},
	}); err != nil {
		t.Fatalf("nextSplit.Set(c.txt): %v", err)
	}
	if _, err := splitStore.ReplaceIndex(ctx, snapSplit1, nextSplit); err != nil {
		t.Fatalf("incremental split ReplaceIndex: %v", err)
	}
	if gotShared := listOracleSharedIndexes(t, splitGitDir); !slices.Equal(gotShared, sharedAfterFresh) {
		t.Fatalf("expected incremental split write to reuse %v, got %v", sharedAfterFresh, gotShared)
	}
	rawIndexBytes, err := os.ReadFile(filepath.Join(splitGitDir, "index"))
	if err != nil {
		t.Fatalf("ReadFile(index): %v", err)
	}
	_, decSplit, err := dirc.DecodeSplit(rawIndexBytes, dirc.DecodeOptions{
		Format: object.SHA1,
		File:   "index",
	})
	if err != nil {
		t.Fatalf("DecodeSplit: %v", err)
	}
	if decSplit == nil || len(decSplit.Replacements) != 1 {
		t.Fatalf("expected 1 replacement in incremental split delta, got %+v", decSplit)
	}
	h.Run(ctx, splitRepo, "fsck", "--cache")
	splitStageOut := h.RunTrimmed(ctx, splitRepo, "ls-files", "--stage", "--debug")
	if !strings.Contains(splitStageOut, splitEmptyID.String()+" 0\tc.txt") {
		t.Fatalf("expected native git ls-files to report replaced c.txt digest, got:\n%s", splitStageOut)
	}

	// External index file (`GIT_INDEX_FILE` outside `.git` with `SharedDir: splitGitDir`).
	extDir := filepath.Join(baseDir, "ext-idx")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extIndexPath := filepath.Join(extDir, "external.index")
	extEnv := map[string]string{"GIT_INDEX_FILE": extIndexPath}
	h.RunWith(ctx, testoracle.RunRequest{Dir: splitRepo, ExtraEnv: extEnv, Args: []string{"read-tree", "HEAD"}})
	h.RunWith(ctx, testoracle.RunRequest{Dir: splitRepo, ExtraEnv: extEnv, Args: []string{"update-index", "--split-index"}})

	splitGitTree, err := filetree.OpenOS(splitGitDir, filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = splitGitTree.Close() }()

	extOpts := idxfile.DefaultOptions()
	extOpts.FileName = "external.index"
	extOpts.SharedTree = splitGitTree
	extOpts.SplitIndex = true
	extOpts.MaxSplitPercent = 20

	extStore, err := idxfile.Open(ctx, extDir, object.SHA1, extOpts)
	if err != nil {
		t.Fatalf("Open extStore: %v", err)
	}
	defer func() { _ = extStore.Close() }()

	snapExt, err := extStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("extStore.ReadIndex: %v", err)
	}
	if snapExt.Index.EntryCount() != 6 {
		t.Fatalf("expected 6 entries in external split index, got %d", snapExt.Index.EntryCount())
	}
	nextExt := snapExt.Index.Clone()
	if err := nextExt.Set(index.Entry{
		Path:  "only-in-external.txt",
		Mode:  object.ModeRegular,
		ID:    splitEmptyID,
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatalf("nextExt.Set: %v", err)
	}
	if _, err := extStore.ReplaceIndex(ctx, snapExt, nextExt); err != nil {
		t.Fatalf("extStore.ReplaceIndex: %v", err)
	}
	extStageOut := string(h.RunWith(ctx, testoracle.RunRequest{
		Dir:      splitRepo,
		ExtraEnv: extEnv,
		Args:     []string{"ls-files", "--stage", "--debug"},
	}))
	if !strings.Contains(extStageOut, "only-in-external.txt") {
		t.Fatalf("expected native git with GIT_INDEX_FILE to see only-in-external.txt, got:\n%s", extStageOut)
	}
}
