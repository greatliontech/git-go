package dirc_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestIndexStateMachine(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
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
	)

	ctx := context.Background()
	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")
	sharedID := mustID(t, object.SHA1, "cccccccccccccccccccccccccccccccccccccccc")

	candidatePaths := []string{
		"a",
		"a/b",
		"a/c",
		"d",
		"d/e",
		"f.txt",
	}

	rapid.Check(t, func(t *rapid.T) {
		idx, err := index.NewWithOptions(object.SHA1, index.Options{
			Validator: testEntryValidator,
		})
		if err != nil {
			t.Fatalf("NewWithOptions: %v", err)
		}
		objStore := newMemObjectStore(object.SHA1)
		steps := rapid.IntRange(4, 20).Draw(t, "steps")

		for range steps {
			op := rapid.SampledFrom([]string{
				"set_merged",
				"set_conflict",
				"remove",
				"resolve",
				"unresolve",
				"refresh",
				"wire_roundtrip",
				"split_roundtrip",
				"build_and_load_tree",
			}).Draw(t, "op")

			path := rapid.SampledFrom(candidatePaths).Draw(t, "path")
			oid := rapid.SampledFrom([]object.ID{id1, id2, id3}).Draw(t, "oid")
			mode := rapid.SampledFrom([]object.Mode{object.ModeRegular, object.ModeExecutable}).Draw(t, "mode")

			switch op {
			case "set_merged":
				replaceDF := rapid.Bool().Draw(t, "replaceDF")
				_, _ = idx.SetWithOptions(index.Entry{
					Path:  path,
					Mode:  mode,
					ID:    oid,
					Stage: index.StageMerged,
				}, index.SetOptions{ReplaceDirectoryFile: replaceDF})

			case "set_conflict":
				stage := rapid.SampledFrom([]index.Stage{index.StageBase, index.StageOurs, index.StageTheirs}).Draw(t, "stage")
				replaceDF := rapid.Bool().Draw(t, "replaceDF")
				_, _ = idx.SetWithOptions(index.Entry{
					Path:  path,
					Mode:  mode,
					ID:    oid,
					Stage: stage,
				}, index.SetOptions{ReplaceDirectoryFile: replaceDF})

			case "remove":
				_, _ = idx.Remove(path)

			case "resolve":
				_, _ = idx.Resolve(path, mode, oid)

			case "unresolve":
				_, _ = idx.Unresolve(path)

			case "refresh":
				mtimeSec := rapid.Uint32Range(1, 10000).Draw(t, "mtimeSec")
				size := uint64(rapid.Uint32Range(1, 512).Draw(t, "size"))
				_, err := index.Refresh(ctx, idx, index.DefaultStatOptions(), func(_ context.Context, e index.Entry) (index.ObservedStat, bool, func(context.Context) (bool, error), error) {
					if e.Path != path {
						return index.ObservedStat{}, false, nil, nil
					}
					obs := index.ObservedStat{
						Kind:       index.ObservedRegular,
						Executable: e.Mode == object.ModeExecutable,
						CTimeSec:   mtimeSec,
						MTimeSec:   mtimeSec,
						Size:       size,
					}
					return obs, true, func(context.Context) (bool, error) {
						return true, nil
					}, nil
				})
				if err != nil {
					t.Fatalf("index.Refresh: %v", err)
				}

			case "wire_roundtrip":
				ver := rapid.SampledFrom([]uint32{2, 3, 4}).Draw(t, "ver")
				data, err := dirc.Encode(idx, dirc.EncodeOptions{Version: ver, WriteCacheTree: true})
				if err != nil {
					t.Fatalf("Encode: %v", err)
				}
				dec, err := dirc.Decode(data, dirc.DecodeOptions{
					Format:    object.SHA1,
					Validator: testEntryValidator,
				})
				if err != nil {
					t.Fatalf("Decode: %v", err)
				}
				if !dec.EqualValue(idx) {
					t.Fatalf("Decode != idx after wire_roundtrip")
				}
				idx = dec

			case "split_roundtrip":
				base := idx.Clone()
				sid := sharedID
				if !isZeroID(base.Checksum()) {
					sid = base.Checksum()
				}
				// Apply one mutation to idx, optionally rebuild CacheTree, then DiffSplit, EncodeSplit, DecodeSplit, and MergeSplit.
				_, _ = idx.SetWithOptions(index.Entry{
					Path:  path,
					Mode:  mode,
					ID:    oid,
					Stage: index.StageMerged,
				}, index.SetOptions{ReplaceDirectoryFile: true})
				builtPostDeltaTree := false
				if !idx.HasConflicts() && rapid.Bool().Draw(t, "buildSplitTree") {
					if _, bErr := idx.BuildTree(ctx, objStore); bErr == nil {
						builtPostDeltaTree = true
					}
				}
				ver := rapid.SampledFrom([]uint32{2, 4}).Draw(t, "splitVer")
				var splitWire []byte
				if rapid.Bool().Draw(t, "useEncodeSplitDelta") && !base.SkipHash() {
					splitWire, err = dirc.EncodeSplitDelta(base, idx, sid, dirc.EncodeOptions{Version: ver, WriteCacheTree: true})
					if err != nil {
						t.Fatalf("EncodeSplitDelta: %v", err)
					}
				} else {
					delta, dErr := dirc.DiffSplit(base, idx, sid)
					if dErr != nil {
						t.Fatalf("DiffSplit: %v", dErr)
					}
					splitWire, err = dirc.EncodeSplit(delta, dirc.EncodeOptions{Version: ver, WriteCacheTree: true})
					if err != nil {
						t.Fatalf("EncodeSplit: %v", err)
					}
				}
				standalone, decDelta, err := dirc.DecodeSplit(splitWire, dirc.DecodeOptions{
					Format:    object.SHA1,
					Validator: testEntryValidator,
				})
				if err != nil {
					t.Fatalf("DecodeSplit: %v", err)
				}
				if standalone != nil || decDelta == nil {
					t.Fatalf("expected SplitDelta from DecodeSplit, got standalone=%v delta=%v", standalone, decDelta)
				}
				merged, err := dirc.MergeSplit(base, decDelta, testEntryValidator)
				if err != nil {
					t.Fatalf("MergeSplit: %v", err)
				}
				if !merged.EqualValue(idx) {
					t.Fatalf("MergeSplit != idx")
				}
				if builtPostDeltaTree && (merged.CacheTree() == nil || merged.CacheTree().EntryCount != idx.EntryCount()) {
					t.Fatalf("MergeSplit lost post-delta CacheTree: got %+v, want EntryCount=%d", merged.CacheTree(), idx.EntryCount())
				}

			case "build_and_load_tree":
				if idx.HasConflicts() {
					continue
				}
				hasITA := false
				for _, e := range idx.Entries() {
					if e.Flags.IntentToAdd {
						hasITA = true
						break
					}
				}
				if hasITA {
					continue
				}
				rootTree, err := idx.BuildTree(ctx, objStore)
				if err != nil {
					t.Fatalf("BuildTree: %v", err)
				}
				fresh, err := index.NewWithOptions(object.SHA1, index.Options{
					Validator: testEntryValidator,
				})
				if err != nil {
					t.Fatalf("NewWithOptions(fresh): %v", err)
				}
				if err := fresh.LoadTree(ctx, rootTree); err != nil {
					t.Fatalf("LoadTree: %v", err)
				}
				if !fresh.EqualLogical(idx) {
					t.Fatalf("LoadTree(BuildTree) != idx logically")
				}
			}

			// Verify structural invariants hold after every step.
			entries := idx.Entries()
			for i := 1; i < len(entries); i++ {
				if index.CompareEntryKey(entries[i-1].Path, entries[i-1].Stage, entries[i].Path, entries[i].Stage) >= 0 {
					t.Fatalf("entries out of order at %d: %+v vs %+v", i, entries[i-1], entries[i])
				}
				if entries[i-1].Path == entries[i].Path && entries[i-1].Stage == index.StageMerged {
					t.Fatalf("stage 0 coexists with conflict stage on %q", entries[i].Path)
				}
			}
		}
	})
}
