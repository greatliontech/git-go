//go:build gitgo_oracle

package dirc_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func writeWorkFile(t *testing.T, repo, rel string, content []byte, mode os.FileMode) {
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

func TestIndexCodecAndStagingOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-xor",
		"REQ-bitmap-ewah-envelope",
		"REQ-bitmap-ewah-rlw",
		"REQ-bitmap-ewah-bits",
		"REQ-bitmap-ewah-bounds",
		"REQ-bitmap-write-ewah-runs",
		"REQ-bitmap-write-ewah-literals",
		"REQ-index-order",
		"REQ-index-one-or-stages",
		"REQ-index-paths",
		"REQ-index-mode",
		"REQ-index-fingerprint-none",
		"REQ-index-refresh",
		"REQ-index-tree",
		"REQ-index-tree-unmerged",
		"REQ-index-outcomes",
		"REQ-index-truthful",
		"REQ-index-kinds",
		"REQ-index-cancel",
		"REQ-index-live",
		"REQ-index-change-set",
		"REQ-index-change-set-directory-file",
		"REQ-index-change-set-no-store",
		"REQ-index-change-set-valid",
		"REQ-index-change-remove",
		"REQ-index-change-flags",
		"REQ-index-change-resolve",
		"REQ-index-change-reset",
		"REQ-index-change-write-tree",
		"REQ-index-change-result",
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
		"REQ-index-file-varint",
		"REQ-index-file-saturated-name",
		"REQ-index-file-checksum-write",
		"REQ-index-file-checksum-read",
		"REQ-index-file-damage",
		"REQ-index-file-extension-envelope",
		"REQ-index-file-optional",
		"REQ-index-file-required",
		"REQ-index-file-unknown-write",
		"REQ-index-file-derived",
		"REQ-index-file-derived-read",
		"REQ-index-file-reuc-format",
		"REQ-index-file-reuc-retain",
		"REQ-index-file-reuc-save",
		"REQ-index-file-reuc-damage",
		"REQ-index-file-split-read",
		"REQ-index-file-split-zero",
		"REQ-index-file-split-check",
		"REQ-index-file-split-bitmaps",
		"REQ-index-file-split-write",
		"REQ-index-file-split-default",
		"REQ-index-file-sparse-read",
		"REQ-index-file-sparse-errors",
		"REQ-index-file-sparse-write",
		"REQ-index-file-stat-form",
		"REQ-index-file-stat-size",
		"REQ-index-file-stat-absent",
		"REQ-index-file-no-private-sidecars",
		"REQ-index-file-entry-digest",
		"REQ-index-file-native-read",
		"REQ-index-file-native-write",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repo := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, filepath.Dir(repo), "init", repo)
	h.Run(ctx, repo, "config", "user.name", "Oracle Tester")
	h.Run(ctx, repo, "config", "user.email", "oracle@example.com")

	writeWorkFile(t, repo, "a/first.txt", []byte("first\n"), 0o644)
	writeWorkFile(t, repo, "a/script.sh", []byte("#!/bin/sh\necho hi\n"), 0o755)
	writeWorkFile(t, repo, "b/second.txt", []byte("second\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "initial")

	indexPath := filepath.Join(repo, ".git", "index")

	// 1. Read native v2 index with TREE and verify against git write-tree.
	rawV2, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("ReadFile v2 index: %v", err)
	}
	idxV2, err := dirc.Decode(rawV2, dirc.DecodeOptions{
		Format:    object.SHA1,
		Validator: testEntryValidator,
	})
	if err != nil {
		t.Fatalf("Decode native v2 index: %v", err)
	}
	if idxV2.EntryCount() != 3 {
		t.Fatalf("EntryCount = %d, want 3", idxV2.EntryCount())
	}
	memObj := newMemObjectStore(object.SHA1)
	builtRoot, err := idxV2.BuildTree(ctx, memObj)
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	nativeTreeHex := h.RunTrimmed(ctx, repo, "write-tree")
	if builtRoot.ID().String() != nativeTreeHex {
		t.Fatalf("BuildTree = %s, native write-tree = %s", builtRoot.ID(), nativeTreeHex)
	}

	// 2. Native v4 + skipHash + untracked cache.
	h.Run(ctx, repo, "config", "index.version", "4")
	h.Run(ctx, repo, "config", "index.skipHash", "true")
	h.Run(ctx, repo, "update-index", "--index-version", "4")
	h.Run(ctx, repo, "update-index", "--untracked-cache")
	h.Run(ctx, repo, "status")
	rawV4, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("ReadFile v4 index: %v", err)
	}
	detailedV4, err := dirc.DecodeDetailed(rawV4, dirc.DecodeOptions{
		Format:    object.SHA1,
		Validator: testEntryValidator,
	})
	if err != nil {
		t.Fatalf("DecodeDetailed native v4 index: %v", err)
	}
	idxV4 := detailedV4.Index
	if idxV4 == nil || !idxV4.SkipHash() || !idxV4.EqualLogical(idxV2) {
		t.Fatalf("idxV4 = %v, skipHash=%v", idxV4, idxV4 != nil && idxV4.SkipHash())
	}

	// 3. Write our v2 and v4 indexes and verify native git accepts them (REQ-index-file-native-read).
	h.Run(ctx, repo, "config", "index.skipHash", "false")
	for _, ver := range []uint32{2, 4} {
		encoded, err := dirc.Encode(idxV2, dirc.EncodeOptions{Version: ver, WriteCacheTree: true})
		if err != nil {
			t.Fatalf("Encode v%d: %v", ver, err)
		}
		if err := os.WriteFile(indexPath, encoded, 0o644); err != nil {
			t.Fatalf("WriteFile v%d: %v", ver, err)
		}
		h.Run(ctx, repo, "fsck", "--cache")
		stageOut := h.RunTrimmed(ctx, repo, "ls-files", "--stage")
		if !strings.Contains(stageOut, "a/first.txt") || !strings.Contains(stageOut, "100755") {
			t.Fatalf("ls-files --stage output = %q", stageOut)
		}
		if gotTree := h.RunTrimmed(ctx, repo, "write-tree"); gotTree != nativeTreeHex {
			t.Fatalf("write-tree after Encode v%d = %s, want %s", ver, gotTree, nativeTreeHex)
		}
	}

	// 4. Native split-index interop (`git update-index --split-index` + modification).
	h.Run(ctx, repo, "update-index", "--split-index")
	writeWorkFile(t, repo, "a/first.txt", []byte("first modified\n"), 0o644)
	writeWorkFile(t, repo, "c/added.txt", []byte("added in split\n"), 0o644)
	h.Run(ctx, repo, "add", "a/first.txt", "c/added.txt")

	rawSplitLocal, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("ReadFile split index: %v", err)
	}
	standaloneSplit, splitDelta, err := dirc.DecodeSplit(rawSplitLocal, dirc.DecodeOptions{
		Format:    object.SHA1,
		Validator: testEntryValidator,
	})
	if err != nil {
		t.Fatalf("DecodeSplit native split local: %v", err)
	}
	if standaloneSplit != nil || splitDelta == nil || isZeroID(splitDelta.Link.SharedID) {
		t.Fatalf("expected non-zero SplitDelta on native split index, got standalone=%v delta=%+v", standaloneSplit, splitDelta)
	}
	sharedPath := filepath.Join(repo, ".git", "sharedindex."+splitDelta.Link.SharedID.String())
	rawShared, err := os.ReadFile(sharedPath)
	if err != nil {
		t.Fatalf("ReadFile sharedindex: %v", err)
	}
	sharedIdx, err := dirc.Decode(rawShared, dirc.DecodeOptions{
		Format:    object.SHA1,
		Validator: testEntryValidator,
	})
	if err != nil {
		t.Fatalf("Decode sharedindex: %v", err)
	}
	mergedSplit, err := dirc.MergeSplit(sharedIdx, splitDelta, testEntryValidator)
	if err != nil {
		t.Fatalf("MergeSplit native: %v", err)
	}
	if mergedSplit.EntryCount() != 4 {
		t.Fatalf("mergedSplit EntryCount = %d, want 4", mergedSplit.EntryCount())
	}

	// 5. Write split index via dirc.Split and incremental delta via dirc.EncodeSplitDelta,
	// verifying native git accepts sharedindex.<hex> + index.
	outSharedID, outSharedBytes, outLocalBytes, err := dirc.Split(mergedSplit, dirc.EncodeOptions{WriteCacheTree: true})
	if err != nil {
		t.Fatalf("dirc.Split: %v", err)
	}
	outSharedPath := filepath.Join(repo, ".git", "sharedindex."+outSharedID.String())
	if err := os.WriteFile(outSharedPath, outSharedBytes, 0o644); err != nil {
		t.Fatalf("WriteFile outSharedPath: %v", err)
	}
	if err := os.WriteFile(indexPath, outLocalBytes, 0o644); err != nil {
		t.Fatalf("WriteFile indexPath: %v", err)
	}
	h.Run(ctx, repo, "fsck", "--cache")
	afterSplitOut := h.RunTrimmed(ctx, repo, "ls-files", "--stage")
	if !strings.Contains(afterSplitOut, "c/added.txt") {
		t.Fatalf("ls-files --stage after dirc.Split missing c/added.txt: %q", afterSplitOut)
	}

	outSharedIdx, err := dirc.Decode(outSharedBytes, dirc.DecodeOptions{
		Format:    object.SHA1,
		Validator: testEntryValidator,
	})
	if err != nil {
		t.Fatalf("Decode outSharedBytes: %v", err)
	}
	writeWorkFile(t, repo, "d/incremental.txt", []byte("incremental delta\n"), 0o644)
	incBlobHex := h.RunTrimmed(ctx, repo, "hash-object", "-w", filepath.Join(repo, "d", "incremental.txt"))
	incBlobID, err := object.ParseID(object.SHA1, incBlobHex)
	if err != nil {
		t.Fatalf("ParseID incBlobHex: %v", err)
	}
	incFull := mergedSplit.Clone()
	_, _ = incFull.Remove("b/second.txt")
	_ = incFull.Set(index.Entry{
		Path:  "a/first.txt",
		Mode:  object.ModeExecutable,
		ID:    incBlobID,
		Stage: index.StageMerged,
	})
	_ = incFull.Set(index.Entry{
		Path:  "d/incremental.txt",
		Mode:  object.ModeRegular,
		ID:    incBlobID,
		Stage: index.StageMerged,
	})
	incLocalBytes, err := dirc.EncodeSplitDelta(outSharedIdx, incFull, outSharedID, dirc.EncodeOptions{WriteCacheTree: true})
	if err != nil {
		t.Fatalf("EncodeSplitDelta: %v", err)
	}
	if err := os.WriteFile(indexPath, incLocalBytes, 0o644); err != nil {
		t.Fatalf("WriteFile incLocalBytes: %v", err)
	}
	h.Run(ctx, repo, "fsck", "--cache")
	incStageOut := h.RunTrimmed(ctx, repo, "ls-files", "--stage")
	if !strings.Contains(incStageOut, "d/incremental.txt") || strings.Contains(incStageOut, "b/second.txt") || !strings.Contains(incStageOut, "100755 "+incBlobHex) {
		t.Fatalf("ls-files --stage after EncodeSplitDelta = %q", incStageOut)
	}

	// 6. Partially invalidated CacheTree (`-1` root retaining valid `"b"` subtree) passes native `git fsck --cache`.
	h.Run(ctx, repo, "update-index", "--no-split-index")
	partialCTIdx := idxV2.Clone()
	_ = partialCTIdx.Set(index.Entry{
		Path:  "a/first.txt",
		Mode:  object.ModeRegular,
		ID:    idxV2.Entries()[2].ID,
		Stage: index.StageMerged,
	})
	partialWire, err := dirc.Encode(partialCTIdx, dirc.EncodeOptions{Version: 2, WriteCacheTree: true})
	if err != nil {
		t.Fatalf("Encode partialCTIdx: %v", err)
	}
	if err := os.WriteFile(indexPath, partialWire, 0o644); err != nil {
		t.Fatalf("WriteFile partialWire: %v", err)
	}
	h.Run(ctx, repo, "fsck", "--cache")

	// 7. Sparse index BuildTree + ExpandSparse + Encode(WriteCacheTree: true) passes native `git fsck --cache` and `git write-tree`.
	subTreeHex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD:a")
	subTreeID, err := object.ParseID(object.SHA1, subTreeHex)
	if err != nil {
		t.Fatalf("ParseID subTreeHex: %v", err)
	}
	// Populate memObj with real blobs from idxV2 so BuildTree and ExpandSparse match repo's ODB!
	realObj := newMemObjectStore(object.SHA1)
	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("first\n"))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("#!/bin/sh\necho hi\n"))
	if err != nil {
		t.Fatal(err)
	}
	b3, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("second\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := realObj.Persist(ctx, b1, b2, b3); err != nil {
		t.Fatal(err)
	}
	subAIdx := index.New(object.SHA1)
	_ = subAIdx.Set(index.Entry{Path: "first.txt", Mode: object.ModeRegular, ID: b1.ID(), Stage: index.StageMerged})
	_ = subAIdx.Set(index.Entry{Path: "script.sh", Mode: object.ModeExecutable, ID: b2.ID(), Stage: index.StageMerged})
	subATree, err := subAIdx.BuildTree(ctx, realObj)
	if err != nil {
		t.Fatalf("subAIdx.BuildTree: %v", err)
	}
	if subATree.ID() != subTreeID {
		t.Fatalf("subATree.ID() = %s, want %s", subATree.ID(), subTreeID)
	}
	sparseIdx, err := index.NewFromOrderedEntries(object.SHA1, 3, []index.Entry{
		{Path: "a/", Mode: object.ModeDir, ID: subTreeID, Stage: index.StageMerged, Flags: index.Flags{SkipWorktree: true}},
		{Path: "b/second.txt", Mode: object.ModeRegular, ID: b3.ID(), Stage: index.StageMerged},
	}, true, testEntryValidator)
	if err != nil {
		t.Fatalf("NewFromOrderedEntries sparseIdx: %v", err)
	}
	if _, err := sparseIdx.BuildTree(ctx, realObj); err != nil {
		t.Fatalf("sparseIdx.BuildTree: %v", err)
	}
	if err := index.ExpandSparse(ctx, sparseIdx, realObj); err != nil {
		t.Fatalf("ExpandSparse: %v", err)
	}
	expandedWire, err := dirc.Encode(sparseIdx, dirc.EncodeOptions{Version: 3, WriteCacheTree: true})
	if err != nil {
		t.Fatalf("Encode expandedWire: %v", err)
	}
	if err := os.WriteFile(indexPath, expandedWire, 0o644); err != nil {
		t.Fatalf("WriteFile expandedWire: %v", err)
	}
	h.Run(ctx, repo, "fsck", "--cache")
	if gotTree := h.RunTrimmed(ctx, repo, "write-tree"); gotTree != nativeTreeHex {
		t.Fatalf("write-tree after ExpandSparse = %s, want %s", gotTree, nativeTreeHex)
	}
}
