//go:build gitgo_oracle

package bitmap_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/stipulator/stipulate"
)

func loadOracleObjects(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string, format object.Format) *memStore {
	t.Helper()
	store := newMemStore(format)
	batchOut := h.RunTrimmed(ctx, repoDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	if batchOut == "" {
		return store
	}
	for _, line := range strings.Split(batchOut, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("unexpected batch-check line %q", line)
		}
		id, err := object.ParseID(format, fields[0])
		if err != nil {
			t.Fatalf("ParseID(%s): %v", fields[0], err)
		}
		kind, err := object.ParseKind(fields[1])
		if err != nil {
			t.Fatalf("ParseKind(%s): %v", fields[1], err)
		}
		raw := h.Run(ctx, repoDir, "cat-file", fields[1], fields[0])
		store.putRawBytes(t, id, kind, raw)
	}
	return store
}

func collectOracleRefs(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string, format object.Format) []bitmap.ReferenceTip {
	t.Helper()
	out := h.RunTrimmed(ctx, repoDir, "for-each-ref", "--format=%(refname) %(objectname)")
	if out == "" {
		return nil
	}
	var tips []bitmap.ReferenceTip
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		id, err := object.ParseID(format, fields[1])
		if err != nil {
			t.Fatal(err)
		}
		tips = append(tips, bitmap.ReferenceTip{Name: fields[0], TargetID: id})
	}
	return tips
}

func writeRepoFile(t *testing.T, repoDir, rel, content string) {
	t.Helper()
	full := filepath.Join(repoDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func stepIdent(sec int64) *testoracle.StepIdentity {
	return &testoracle.StepIdentity{
		AuthorName:     "Author",
		AuthorEmail:    "author@example.test",
		AuthorDate:     fmt.Sprintf("@%d +0000", sec),
		CommitterName:  "Committer",
		CommitterEmail: "committer@example.test",
		CommitterDate:  fmt.Sprintf("@%d +0000", sec),
	}
}

func runIdent(ctx context.Context, h *testoracle.Harness, repoDir string, sec int64, args ...string) {
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: stepIdent(sec),
		Args:     args,
	})
}

func parseRevListObjectIDs(t *testing.T, format object.Format, out string) []object.ID {
	t.Helper()
	if strings.TrimSpace(out) == "" {
		return nil
	}
	var ids []object.ID
	seen := make(map[object.ID]bool)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		id, err := object.ParseID(format, fields[0])
		if err != nil {
			t.Fatalf("ParseID(%q): %v", fields[0], err)
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	object.SortIDs(ids)
	return ids
}

func TestOraclePackBitmapBidirectionalInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-write-native",
		"REQ-bitmap-header",
		"REQ-bitmap-flags",
		"REQ-bitmap-sections",
		"REQ-bitmap-type-order",
		"REQ-bitmap-entry",
		"REQ-bitmap-lookup",
		"REQ-bitmap-hash-cache",
		"REQ-bitmap-pseudo-pairs",
		"REQ-bitmap-pseudo-lookup",
		"REQ-bitmap-pseudo-footer",
		"REQ-bitmap-difference",
		"REQ-bitmap-filter",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			h := testoracle.NewHarness(t,
				testoracle.WithConfig("pack.useBitmaps", "true"),
				testoracle.WithConfig("pack.writeBitmapHashCache", "true"),
				testoracle.WithConfig("pack.writeBitmapLookupTable", "true"),
				testoracle.WithConfig("pack.preferBitmapTips", "refs/tags/"),
				testoracle.WithConfig("bitmapPseudoMerge.remotes.pattern", "refs/remotes/([^/]+)/"),
				testoracle.WithConfig("bitmapPseudoMerge.remotes.decay", "1"),
				testoracle.WithConfig("bitmapPseudoMerge.remotes.sampleRate", "1"),
				testoracle.WithConfig("bitmapPseudoMerge.remotes.threshold", "now"),
				testoracle.WithConfig("bitmapPseudoMerge.remotes.stableThreshold", "now"),
				testoracle.WithConfig("bitmapPseudoMerge.remotes.stableSize", "4"),
				testoracle.WithConfig("bitmapPseudoMerge.remotes.maxMerges", "8"),
			)

			repoDir := filepath.Join(t.TempDir(), "repo")
			initArgs := []string{"init", "-b", "main"}
			if format == object.SHA256 {
				initArgs = append(initArgs, "--object-format=sha256")
			}
			initArgs = append(initArgs, repoDir)
			h.Run(ctx, "", initArgs...)

			// Build > 110 commits with distinct strictly increasing timestamps, merges, tags, and remote refs.
			for i := 1; i <= 112; i++ {
				writeRepoFile(t, repoDir, "dir/step.txt", fmt.Sprintf("step-%03d\n", i))
				if i%10 == 0 {
					writeRepoFile(t, repoDir, fmt.Sprintf("blobs/big-%03d.txt", i), strings.Repeat("payload-", 8))
				}
				runIdent(ctx, h, repoDir, int64(10000+i*60), "add", ".")
				runIdent(ctx, h, repoDir, int64(10000+i*60), "commit", "-m", fmt.Sprintf("commit %d", i))

				if i == 30 {
					h.Run(ctx, repoDir, "tag", "v0.3")
				}
				if i >= 40 && i <= 52 {
					headHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
					h.Run(ctx, repoDir, "update-ref", fmt.Sprintf("refs/remotes/origin/pr-%d", i), headHex)
					if i == 40 {
						// Two refs in the same pseudo-merge sub-group pointing to the same commit
						// cause native Git to emit duplicate pair offsets in the extended lookup row.
						h.Run(ctx, repoDir, "update-ref", "refs/remotes/origin/pr-40-alias", headHex)
					}
				}
			}
			// Create a side branch and merge it so window selection sees merge commits too.
			h.Run(ctx, repoDir, "checkout", "-b", "side", "HEAD~8")
			writeRepoFile(t, repoDir, "side/only.txt", "side-data\n")
			runIdent(ctx, h, repoDir, 20000, "add", ".")
			runIdent(ctx, h, repoDir, 20000, "commit", "-m", "side commit")
			h.Run(ctx, repoDir, "checkout", "main")
			runIdent(ctx, h, repoDir, 20100, "merge", "--no-ff", "side", "-m", "merge side")

			// 1. Native Git writes single-pack .bitmap with HASH_CACHE, LOOKUP_TABLE, and PSEUDO_MERGES.
			h.Run(ctx, repoDir, "repack", "-adb")

			packDir := filepath.Join(repoDir, ".git", "objects", "pack")
			bmpMatches, err := filepath.Glob(filepath.Join(packDir, "pack-*.bitmap"))
			if err != nil || len(bmpMatches) != 1 {
				t.Fatalf("expected 1 pack-*.bitmap, got %v (err=%v)", bmpMatches, err)
			}
			bmpPath := bmpMatches[0]
			idxPath := strings.TrimSuffix(bmpPath, ".bitmap") + ".idx"

			idxBytes, err := os.ReadFile(idxPath)
			if err != nil {
				t.Fatal(err)
			}
			nativeBmpBytes, err := os.ReadFile(bmpPath)
			if err != nil {
				t.Fatal(err)
			}

			packIdx, err := pack.DecodeIndex(format, idxBytes)
			if err != nil {
				t.Fatalf("DecodeIndex: %v", err)
			}
			space, err := bitmap.NewPackPositionSpace(packIdx)
			if err != nil {
				t.Fatalf("NewPackPositionSpace: %v", err)
			}

			nativeFile, err := bitmap.OpenFileAt(space, nativeBmpBytes, bmpPath)
			if err != nil {
				t.Fatalf("OpenFileAt(native): %v", err)
			}
			if !nativeFile.HasHashCache() || !nativeFile.HasLookupTable() || !nativeFile.HasPseudoMerges() {
				t.Fatalf("expected native bitmap to carry HASH_CACHE, LOOKUP_TABLE, and PSEUDO_MERGES; flags=0x%04x", nativeFile.Flags())
			}

			store := loadOracleObjects(t, ctx, h, repoDir, format)
			nativeFam, err := bitmap.NewFamily(space, nativeFile)
			if err != nil {
				t.Fatal(err)
			}
			verRep, err := bitmap.VerifySets(ctx, nativeFam, store)
			if err != nil {
				t.Fatalf("VerifySets(native): %v", err)
			}
			if !verRep.Clean() {
				t.Fatalf("VerifySets(native) reported findings: %+v", verRep.Findings)
			}

			// Verify candidate collection & clean-room logarithmic commit selection (REQ-bitmap-write-native).
			v03CommitHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "v0.3^{commit}")
			v03ID, _ := object.ParseID(format, v03CommitHex)
			cands, err := bitmap.CollectTargetCandidates(ctx, store, space, []object.ID{v03ID})
			if err != nil {
				t.Fatal(err)
			}
			ourSelected := bitmap.SelectCommits(cands)
			if len(ourSelected) == 0 || len(ourSelected) > len(cands) {
				t.Fatalf("unexpected SelectCommits count %d for %d candidates", len(ourSelected), len(cands))
			}
			sawPreferred := false
			for _, c := range ourSelected {
				if c.ID == v03ID {
					sawPreferred = true
				}
			}
			if !sawPreferred {
				t.Fatalf("expected preferred commit %s in SelectCommits output", v03ID)
			}

			// Compare accelerated WalkObjects against native `git rev-list --use-bitmap-index --objects`.
			headHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
			baseHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "main~45")
			headID, _ := object.ParseID(format, headHex)
			baseID, _ := object.ParseID(format, baseHex)

			wrapped, err := bitmap.WrapReader(store, nativeFam, bitmap.DefaultReaderOptions())
			if err != nil {
				t.Fatal(err)
			}
			headObj, _ := wrapped.Object(ctx, headID)
			baseObj, _ := wrapped.Object(ctx, baseID)

			for _, q := range []struct {
				name    string
				cliArgs []string
				filter  revision.ObjectFilter
			}{
				{"unfiltered", []string{"rev-list", "--use-bitmap-index", "--objects", headHex, "^" + baseHex}, revision.ObjectFilter{}},
				{"blob:none", []string{"rev-list", "--use-bitmap-index", "--objects", "--filter=blob:none", headHex, "^" + baseHex}, revision.FilterBlobNone()},
				{"tree:0", []string{"rev-list", "--use-bitmap-index", "--objects", "--filter=tree:0", headHex, "^" + baseHex}, mustTreeFilter0()},
			} {
				wantIDs := parseRevListObjectIDs(t, format, h.RunTrimmed(ctx, repoDir, q.cliArgs...))
				gotEntries, gotRep, wErr := collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
					Commits: revision.WalkDefinition{
						Starts:   []object.Commit{headObj.(object.Commit)},
						Excludes: []object.Commit{baseObj.(object.Commit)},
					},
					Options: revision.ObjectWalkOptions{Filter: q.filter},
				})
				if wErr != nil {
					t.Fatalf("%s WalkObjects: %v", q.name, wErr)
				}
				if !gotRep.PathsUnavailable {
					t.Fatalf("%s expected PathsUnavailable=true", q.name)
				}
				if !slices.Equal(entryIDSet(gotEntries), wantIDs) {
					t.Fatalf("%s object set mismatch vs native rev-list", q.name)
				}
			}

			// 2. Write OUR `bitmap.Build` output to disk and verify native `git fsck --full`,
			// `git rev-list --test-bitmap HEAD`, and `git rev-list --use-bitmap-index --objects`!
			compiler := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
			wOpts := bitmap.DefaultWriteOptions()
			wOpts.Candidates = cands
			wOpts.WriteHashCache = true
			wOpts.WriteLookupTable = true
			wOpts.RegexCompiler = compiler
			wOpts.References = collectOracleRefs(t, ctx, h, repoDir, format)
			wOpts.PseudoMergeGroups = []bitmap.PseudoMergeGroup{
				{
					Name:           "remotes",
					Pattern:        "refs/remotes/([^/]+)/",
					Decay:          1,
					SampleRate:     1,
					UnstableCutoff: 1 << 60,
					StableCutoff:   1 << 60,
					MaxMerges:      8,
					StableSize:     4,
				},
			}
			ourBuilt, err := bitmap.Build(ctx, store, space, wOpts)
			if err != nil {
				t.Fatalf("bitmap.Build: %v", err)
			}
			if ourBuilt.PseudoMergeCount == 0 {
				t.Fatal("expected >= 1 pseudo-merge in bitmap.Build")
			}
			ourVerRep, err := bitmap.VerifySets(ctx, ourBuilt.Family, store)
			if err != nil || !ourVerRep.Clean() {
				t.Fatalf("VerifySets(our pack build): rep=%+v err=%v", ourVerRep, err)
			}
			_ = os.Remove(bmpPath)
			if err := os.WriteFile(bmpPath, ourBuilt.Bytes, 0o444); err != nil {
				t.Fatal(err)
			}

			h.Run(ctx, repoDir, "fsck", "--full")
			h.Run(ctx, repoDir, "rev-list", "--test-bitmap", "HEAD")

			afterIDs := parseRevListObjectIDs(t, format, h.RunTrimmed(ctx, repoDir, "rev-list", "--use-bitmap-index", "--objects", headHex, "^"+baseHex))
			wantUnfiltered := parseRevListObjectIDs(t, format, h.RunTrimmed(ctx, repoDir, "rev-list", "--objects", headHex, "^"+baseHex))
			if len(afterIDs) == 0 {
				t.Fatal("expected non-empty rev-list object set over git-go written .bitmap")
			}
			if !slices.Equal(afterIDs, wantUnfiltered) {
				t.Fatalf("native rev-list --use-bitmap-index over git-go .bitmap (%d) disagreed with plain rev-list --objects (%d)", len(afterIDs), len(wantUnfiltered))
			}
			ourWrapped, err := bitmap.WrapReader(store, ourBuilt.Family, bitmap.DefaultReaderOptions())
			if err != nil {
				t.Fatal(err)
			}
			ourHeadObj, err := ourWrapped.Object(ctx, headID)
			if err != nil {
				t.Fatal(err)
			}
			ourBaseObj, err := ourWrapped.Object(ctx, baseID)
			if err != nil {
				t.Fatal(err)
			}
			ourEntries, _, err := collectObjectWalk(ctx, ourWrapped, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{ourHeadObj.(object.Commit)},
					Excludes: []object.Commit{ourBaseObj.(object.Commit)},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(afterIDs, entryIDSet(ourEntries)) {
				t.Fatal("native rev-list over git-go written .bitmap disagreed with git-go WalkObjects")
			}
		})
	}
}

func TestOracleMIDXSingleAndIncrementalBitmapInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-midx-order",
		"REQ-bitmap-midx-layer-order",
		"REQ-bitmap-btmp",
		"REQ-bitmap-write-native",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			h := testoracle.NewHarness(t,
				testoracle.WithConfig("core.multiPackIndex", "true"),
				testoracle.WithConfig("pack.useBitmaps", "true"),
				testoracle.WithConfig("pack.writeBitmapHashCache", "true"),
				testoracle.WithConfig("pack.writeBitmapLookupTable", "true"),
			)

			repoDir := filepath.Join(t.TempDir(), "midx-repo")
			initArgs := []string{"init", "-b", "main"}
			if format == object.SHA256 {
				initArgs = append(initArgs, "--object-format=sha256")
			}
			initArgs = append(initArgs, repoDir)
			h.Run(ctx, "", initArgs...)

			// Pack 1: 4 commits.
			for i := 1; i <= 4; i++ {
				writeRepoFile(t, repoDir, fmt.Sprintf("p1/f%d.txt", i), fmt.Sprintf("p1-%d\n", i))
				runIdent(ctx, h, repoDir, int64(1000+i*10), "add", ".")
				runIdent(ctx, h, repoDir, int64(1000+i*10), "commit", "-m", fmt.Sprintf("p1-%d", i))
			}
			h.Run(ctx, repoDir, "repack", "-d")

			// Pack 2: 4 more commits (keep both packs).
			for i := 1; i <= 4; i++ {
				writeRepoFile(t, repoDir, fmt.Sprintf("p2/f%d.txt", i), fmt.Sprintf("p2-%d\n", i))
				runIdent(ctx, h, repoDir, int64(2000+i*10), "add", ".")
				runIdent(ctx, h, repoDir, int64(2000+i*10), "commit", "-m", fmt.Sprintf("p2-%d", i))
			}
			h.Run(ctx, repoDir, "repack") // pack loose objects without -a so 2 packs remain
			h.Run(ctx, repoDir, "prune-packed")

			// 1. Non-incremental MIDX + bitmap written by native Git.
			h.Run(ctx, repoDir, "multi-pack-index", "write", "--bitmap")

			packDir := filepath.Join(repoDir, ".git", "objects", "pack")
			midxPath := filepath.Join(packDir, "multi-pack-index")
			midxBytes, err := os.ReadFile(midxPath)
			if err != nil {
				t.Fatal(err)
			}
			decMIDX, err := midx.Decode(format, midxBytes)
			if err != nil {
				t.Fatalf("DecodeMIDX: %v", err)
			}
			if !decMIDX.HasRIDX || !decMIDX.HasBTMP {
				t.Fatalf("expected native --bitmap MIDX to carry RIDX and BTMP chunks: HasRIDX=%v HasBTMP=%v", decMIDX.HasRIDX, decMIDX.HasBTMP)
			}
			revOrder, err := decMIDX.EmbeddedReverseOrder(0)
			if err != nil {
				t.Fatalf("EmbeddedReverseOrder: %v", err)
			}
			if err := midx.ValidateBitmappedPacks(decMIDX, 0, revOrder); err != nil {
				t.Fatalf("ValidateBitmappedPacks: %v", err)
			}

			midxSpace, err := bitmap.NewMIDXPositionSpace(decMIDX, nil)
			if err != nil {
				t.Fatalf("NewMIDXPositionSpace: %v", err)
			}
			midxBmpPath := filepath.Join(packDir, fmt.Sprintf("multi-pack-index-%s.bitmap", decMIDX.Checksum))
			midxBmpBytes, err := os.ReadFile(midxBmpPath)
			if err != nil {
				t.Fatal(err)
			}

			store := loadOracleObjects(t, ctx, h, repoDir, format)
			midxFile, err := bitmap.OpenFileAt(midxSpace, midxBmpBytes, midxBmpPath)
			if err != nil {
				t.Fatalf("OpenFileAt(MIDX): %v", err)
			}
			midxFam, err := bitmap.NewFamily(midxSpace, midxFile)
			if err != nil {
				t.Fatal(err)
			}
			verRep, err := bitmap.VerifySets(ctx, midxFam, store)
			if err != nil || !verRep.Clean() {
				t.Fatalf("VerifySets(MIDX): rep=%+v err=%v", verRep, err)
			}

			// Overwrite MIDX .bitmap with git-go Build output and verify native Git accepts it!
			cands, err := bitmap.CollectTargetCandidates(ctx, store, midxSpace, nil)
			if err != nil {
				t.Fatal(err)
			}
			wOpts := bitmap.DefaultWriteOptions()
			wOpts.Candidates = cands
			wOpts.WriteLookupTable = true
			ourMIDXBuilt, err := bitmap.Build(ctx, store, midxSpace, wOpts)
			if err != nil {
				t.Fatalf("Build(MIDX): %v", err)
			}
			ourMIDXVer, err := bitmap.VerifySets(ctx, ourMIDXBuilt.Family, store)
			if err != nil || !ourMIDXVer.Clean() {
				t.Fatalf("VerifySets(our single-MIDX build): rep=%+v err=%v", ourMIDXVer, err)
			}
			_ = os.Remove(midxBmpPath)
			if err := os.WriteFile(midxBmpPath, ourMIDXBuilt.Bytes, 0o444); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, repoDir, "fsck", "--full")
			h.Run(ctx, repoDir, "rev-list", "--test-bitmap", "HEAD")
			midxBmpIDs := parseRevListObjectIDs(t, format, h.RunTrimmed(ctx, repoDir, "rev-list", "--use-bitmap-index", "--objects", "HEAD"))
			midxPlainIDs := parseRevListObjectIDs(t, format, h.RunTrimmed(ctx, repoDir, "rev-list", "--objects", "HEAD"))
			if len(midxBmpIDs) == 0 || !slices.Equal(midxBmpIDs, midxPlainIDs) {
				t.Fatalf("single-MIDX rev-list --use-bitmap-index (%d) disagreed with plain rev-list --objects (%d)", len(midxBmpIDs), len(midxPlainIDs))
			}

			// 2. Incremental MIDX chain (`multi-pack-index write --bitmap --incremental`).
			for i := 1; i <= 3; i++ {
				writeRepoFile(t, repoDir, fmt.Sprintf("p3/f%d.txt", i), fmt.Sprintf("p3-%d\n", i))
				runIdent(ctx, h, repoDir, int64(3000+i*10), "add", ".")
				runIdent(ctx, h, repoDir, int64(3000+i*10), "commit", "-m", fmt.Sprintf("p3-%d", i))
			}
			h.Run(ctx, repoDir, "repack")
			h.Run(ctx, repoDir, "prune-packed")
			h.Run(ctx, repoDir, "multi-pack-index", "write", "--bitmap", "--incremental")

			chainDir := filepath.Join(packDir, "multi-pack-index.d")
			chainListRaw, err := os.ReadFile(filepath.Join(chainDir, "multi-pack-index-chain"))
			if err != nil {
				t.Fatal(err)
			}
			hashes, err := midx.ParseChain(format, chainListRaw)
			if err != nil || len(hashes) < 2 {
				t.Fatalf("ParseMIDXChainFile: hashes=%v err=%v", hashes, err)
			}

			var layerInputs []bitmap.MIDXLayerInput
			var rawBmpLayers [][]byte
			var locations []string
			var preceding uint32
			for _, hID := range hashes {
				lMidxPath := filepath.Join(chainDir, fmt.Sprintf("multi-pack-index-%s.midx", hID))
				lBmpPath := filepath.Join(chainDir, fmt.Sprintf("multi-pack-index-%s.bitmap", hID))
				lMidxRaw, rErr := os.ReadFile(lMidxPath)
				if rErr != nil {
					t.Fatal(rErr)
				}
				lDec, dErr := midx.Decode(format, lMidxRaw)
				if dErr != nil {
					t.Fatal(dErr)
				}
				lRev, revErr := lDec.EmbeddedReverseOrder(preceding)
				if revErr != nil {
					t.Fatalf("EmbeddedReverseOrder(%s): %v", lMidxPath, revErr)
				}
				if btmpErr := midx.ValidateBitmappedPacks(lDec, preceding, lRev); btmpErr != nil {
					t.Fatalf("ValidateBitmappedPacks(%s): %v", lMidxPath, btmpErr)
				}
				preceding += uint32(lDec.Count())
				lBmpRaw, bErr := os.ReadFile(lBmpPath)
				if bErr != nil {
					t.Fatal(bErr)
				}
				layerInputs = append(layerInputs, bitmap.MIDXLayerInput{MIDX: lDec, Location: lMidxPath})
				rawBmpLayers = append(rawBmpLayers, lBmpRaw)
				locations = append(locations, lBmpPath)
			}

			incStore := loadOracleObjects(t, ctx, h, repoDir, format)
			incSpace, err := bitmap.NewMIDXChainPositionSpace(layerInputs)
			if err != nil {
				t.Fatalf("NewMIDXChainPositionSpace: %v", err)
			}
			incFam, err := bitmap.OpenChain(incSpace, rawBmpLayers, locations)
			if err != nil {
				t.Fatalf("OpenChain: %v", err)
			}
			incVer, err := bitmap.VerifySets(ctx, incFam, incStore)
			if err != nil || !incVer.Clean() {
				t.Fatalf("VerifySets(incremental MIDX chain): rep=%+v err=%v", incVer, err)
			}

			// Also rebuild the tip incremental layer via bitmap.Build and verify native Git accepts it!
			baseLayers := incFam.Layers()[:len(incFam.Layers())-1]
			baseSpace, err := bitmap.NewMIDXChainPositionSpace(layerInputs[:len(layerInputs)-1])
			if err != nil {
				t.Fatal(err)
			}
			baseFam, err := bitmap.NewFamily(baseSpace, baseLayers...)
			if err != nil {
				t.Fatal(err)
			}
			tipCands, err := bitmap.CollectTargetCandidates(ctx, incStore, incSpace, nil)
			if err != nil {
				t.Fatal(err)
			}
			incWriteOpts := bitmap.DefaultWriteOptions()
			incWriteOpts.Candidates = tipCands
			incWriteOpts.BaseFamily = baseFam
			incWriteOpts.WriteLookupTable = true
			ourTipBuilt, err := bitmap.Build(ctx, incStore, incSpace, incWriteOpts)
			if err != nil {
				t.Fatalf("Build(incremental tip): %v", err)
			}
			ourTipVer, err := bitmap.VerifySets(ctx, ourTipBuilt.Family, incStore)
			if err != nil || !ourTipVer.Clean() {
				t.Fatalf("VerifySets(our incremental-MIDX build): rep=%+v err=%v", ourTipVer, err)
			}
			tipBmpPath := locations[len(locations)-1]
			_ = os.Remove(tipBmpPath)
			if err := os.WriteFile(tipBmpPath, ourTipBuilt.Bytes, 0o444); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, repoDir, "fsck", "--full")
			h.Run(ctx, repoDir, "rev-list", "--test-bitmap", "HEAD")
			incBmpIDs := parseRevListObjectIDs(t, format, h.RunTrimmed(ctx, repoDir, "rev-list", "--use-bitmap-index", "--objects", "HEAD"))
			incPlainIDs := parseRevListObjectIDs(t, format, h.RunTrimmed(ctx, repoDir, "rev-list", "--objects", "HEAD"))
			if len(incBmpIDs) == 0 || !slices.Equal(incBmpIDs, incPlainIDs) {
				t.Fatalf("incremental-MIDX rev-list --use-bitmap-index (%d) disagreed with plain rev-list --objects (%d)", len(incBmpIDs), len(incPlainIDs))
			}
		})
	}
}

func mustTreeFilter0() revision.ObjectFilter {
	f, err := revision.FilterTreeDepth(0)
	if err != nil {
		panic(err)
	}
	return f
}
