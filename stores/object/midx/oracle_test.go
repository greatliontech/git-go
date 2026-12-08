//go:build gitgo_oracle

package objmidx_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/stores/object/midx"
	"github.com/greatliontech/stipulator/stipulate"
)

type oracleDirPackHandle struct {
	name     string
	packPath string
	idx      *pack.Index
	indexed  *pack.IndexedPack
}

func (h *oracleDirPackHandle) Name() string     { return h.name }
func (h *oracleDirPackHandle) PackPath() string { return h.packPath }
func (h *oracleDirPackHandle) LookupByOffset(offset uint64) (uint32, pack.IndexEntry, bool) {
	e, pos, ok := h.idx.LookupByOffset(offset)
	if !ok {
		return 0, pack.IndexEntry{}, false
	}
	return uint32(pos), e, true
}
func (h *oracleDirPackHandle) HeaderAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, error) {
	return h.indexed.HeaderAtOffsetForID(ctx, id, offset)
}
func (h *oracleDirPackHandle) OpenAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	kind, sz, err := h.indexed.HeaderAtOffsetForID(ctx, id, offset)
	if err != nil {
		return object.KindInvalid, 0, nil, err
	}
	rc, err := h.indexed.OpenAtOffsetForID(ctx, id, offset, kind, sz)
	if err != nil {
		return object.KindInvalid, 0, nil, err
	}
	return kind, sz, rc, nil
}

type oracleDirPackSource struct {
	packDir string
	format  object.Format
	handles []*oracleDirPackHandle
}

func openOracleDirPackSource(t *testing.T, packDir string, format object.Format) *oracleDirPackSource {
	t.Helper()
	src := &oracleDirPackSource{packDir: packDir, format: format}
	if err := src.Rescan(context.Background()); err != nil {
		t.Fatal(err)
	}
	return src
}

func (s *oracleDirPackSource) Close() {
	for _, h := range s.handles {
		_ = h.indexed.Close()
	}
	s.handles = nil
}

func (s *oracleDirPackSource) Rescan(_ context.Context) error {
	s.Close()
	entries, err := os.ReadDir(s.packDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".idx") {
			continue
		}
		stem := strings.TrimSuffix(e.Name(), ".idx")
		idxPath := filepath.Join(s.packDir, e.Name())
		packPath := filepath.Join(s.packDir, stem+".pack")
		idxBytes, err := os.ReadFile(idxPath)
		if err != nil {
			return err
		}
		idx, err := pack.DecodeIndex(s.format, idxBytes)
		if err != nil {
			return err
		}
		f, err := os.Open(packPath)
		if err != nil {
			return err
		}
		fi, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return err
		}
		ipOpts := pack.DefaultIndexedPackOptions()
		ipOpts.Closer = f
		ipOpts.PackName = stem
		indexed, err := pack.OpenIndexedPack(f, fi.Size(), idx, ipOpts)
		if err != nil {
			_ = f.Close()
			return err
		}
		s.handles = append(s.handles, &oracleDirPackHandle{
			name:     stem,
			packPath: packPath,
			idx:      idx,
			indexed:  indexed,
		})
	}
	return nil
}

func (s *oracleDirPackSource) MIDXPacks() []midx.PackHandle {
	out := make([]midx.PackHandle, len(s.handles))
	for i, h := range s.handles {
		out[i] = h
	}
	return out
}

func parseMIDXOracleIDs(t *testing.T, format object.Format, out string) []object.ID {
	t.Helper()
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

func walkEntriesToIDSet(entries []revision.ObjectWalkEntry) []object.ID {
	out := make([]object.ID, len(entries))
	for i, e := range entries {
		out[i] = e.ID
	}
	object.SortIDs(out)
	return out
}

func TestOracleMIDXStoreBitmapSingleAndIncrementalInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-name",
		"REQ-bitmap-midx-order",
		"REQ-bitmap-midx-layer-order",
		"REQ-bitmap-btmp",
		"REQ-bitmap-publish",
		"REQ-bitmap-publish-midx",
		"REQ-bitmap-write-native",
		"REQ-bitmap-verify",
		"REQ-bitmap-verify-sets",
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

			// --- Part 1: Non-incremental MIDX bitmap bidirectional interop ---
			repoSingle := filepath.Join(t.TempDir(), "single")
			initArgs := []string{"init", "-b", "main"}
			if format == object.SHA256 {
				initArgs = append(initArgs, "--object-format=sha256")
			}
			h.Run(ctx, "", append(slices.Clone(initArgs), repoSingle)...)

			commitBatch := func(repoDir string, startIdx, count int) []object.ID {
				var out []object.ID
				for i := startIdx; i < startIdx+count; i++ {
					full := filepath.Join(repoDir, "src", fmt.Sprintf("f%d.txt", i))
					if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(full, []byte(fmt.Sprintf("content-%d\n", i)), 0o644); err != nil {
						t.Fatal(err)
					}
					sec := int64(1_700_000_000 + i*120)
					ident := &testoracle.StepIdentity{
						AuthorName:     "Author",
						AuthorEmail:    "author@example.test",
						AuthorDate:     fmt.Sprintf("@%d +0000", sec),
						CommitterName:  "Committer",
						CommitterEmail: "committer@example.test",
						CommitterDate:  fmt.Sprintf("@%d +0000", sec),
					}
					h.RunWith(ctx, testoracle.RunRequest{Dir: repoDir, Identity: ident, Args: []string{"add", "."}})
					h.RunWith(ctx, testoracle.RunRequest{Dir: repoDir, Identity: ident, Args: []string{"commit", "-m", fmt.Sprintf("c%d", i)}})
					id, err := object.ParseID(format, h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD"))
					if err != nil {
						t.Fatal(err)
					}
					out = append(out, id)
				}
				return out
			}

			cBatch1 := commitBatch(repoSingle, 0, 4)
			h.Run(ctx, repoSingle, "repack", "-d", "--no-write-midx")
			cBatch2 := commitBatch(repoSingle, 4, 4)
			h.Run(ctx, repoSingle, "repack", "--no-write-midx")
			h.Run(ctx, repoSingle, "prune-packed")
			h.Run(ctx, repoSingle, "multi-pack-index", "write", "--bitmap")

			packDirSingle := filepath.Join(repoSingle, ".git", "objects", "pack")
			packSrcSingle := openOracleDirPackSource(t, packDirSingle, format)
			defer packSrcSingle.Close()

			msSingle, err := objmidx.Open(context.Background(), packDirSingle, format, packSrcSingle, objmidx.DefaultOptions())
			if err != nil {
				t.Fatal(err)
			}

			openSingle, err := msSingle.OpenActiveBitmap(ctx, objmidx.DefaultBitmapOpenOptions())
			if err != nil || openSingle.Family == nil || openSingle.Incremental {
				t.Fatalf("OpenActiveBitmap(native single) = (%+v, %v)", openSingle, err)
			}
			verSingle, err := msSingle.VerifyActiveBitmap(ctx, msSingle, objmidx.DefaultBitmapVerifyOptions())
			if err != nil || !verSingle.Clean() {
				t.Fatalf("VerifyActiveBitmap(native single) = (%+v, %v)", verSingle, err)
			}

			wrappedSingle, err := bitmap.WrapReader(msSingle, msSingle, bitmap.DefaultReaderOptions())
			if err != nil {
				t.Fatal(err)
			}
			tipSingleObj, _ := wrappedSingle.Object(ctx, cBatch2[len(cBatch2)-1])
			baseSingleObj, _ := wrappedSingle.Object(ctx, cBatch1[1])
			gotSingleWalk, _, err := revision.CollectObjects(ctx, wrappedSingle, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{tipSingleObj.(object.Commit)},
					Excludes: []object.Commit{baseSingleObj.(object.Commit)},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			wantSingleOut := h.RunTrimmed(ctx, repoSingle, "rev-list", "--use-bitmap-index", "--objects", cBatch2[len(cBatch2)-1].String(), "^"+cBatch1[1].String())
			if !slices.Equal(walkEntriesToIDSet(gotSingleWalk), parseMIDXOracleIDs(t, format, wantSingleOut)) {
				t.Fatal("accelerated single MIDX range walk disagreed with native --use-bitmap-index")
			}

			// Remove native .bitmap, record multi-pack-index bytes, write via Store.WriteActiveBitmap,
			// verify multi-pack-index bytes are untouched, and run native fsck & --test-bitmap!
			midxFileSingle := filepath.Join(packDirSingle, "multi-pack-index")
			origMIDXBytes, err := os.ReadFile(midxFileSingle)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(openSingle.Paths[0]); err != nil {
				t.Fatal(err)
			}

			wOpts := objmidx.DefaultBitmapWriteOptions()
			wOpts.Build.WriteLookupTable = true
			wOpts.Build.WriteHashCache = true
			wResSingle, err := msSingle.WriteActiveBitmap(ctx, msSingle, wOpts)
			if err != nil {
				t.Fatalf("WriteActiveBitmap(single): %v", err)
			}
			afterMIDXBytes, err := os.ReadFile(midxFileSingle)
			if err != nil || !bytes.Equal(origMIDXBytes, afterMIDXBytes) {
				t.Fatal("WriteActiveBitmap modified existing multi-pack-index bytes")
			}
			if wResSingle.Path != openSingle.Paths[0] {
				t.Fatalf("written path = %q, want %q", wResSingle.Path, openSingle.Paths[0])
			}

			h.Run(ctx, repoSingle, "fsck", "--full")
			h.Run(ctx, repoSingle, "rev-list", "--test-bitmap", "HEAD")

			// --- Part 2: Incremental MIDX chain bitmap bidirectional interop ---
			repoInc := filepath.Join(t.TempDir(), "incremental")
			h.Run(ctx, "", append(slices.Clone(initArgs), repoInc)...)

			incBatch1 := commitBatch(repoInc, 0, 4)
			h.Run(ctx, repoInc, "repack", "-d", "--no-write-midx")
			h.Run(ctx, repoInc, "multi-pack-index", "write", "--bitmap", "--incremental")

			incBatch2 := commitBatch(repoInc, 4, 4)
			h.Run(ctx, repoInc, "repack", "--no-write-midx")
			h.Run(ctx, repoInc, "prune-packed")
			h.Run(ctx, repoInc, "multi-pack-index", "write", "--bitmap", "--incremental")

			packDirInc := filepath.Join(repoInc, ".git", "objects", "pack")
			packSrcInc := openOracleDirPackSource(t, packDirInc, format)
			defer packSrcInc.Close()

			msInc, err := objmidx.Open(context.Background(), packDirInc, format, packSrcInc, objmidx.DefaultOptions())
			if err != nil {
				t.Fatal(err)
			}

			openInc, err := msInc.OpenActiveBitmap(ctx, objmidx.DefaultBitmapOpenOptions())
			if err != nil || !openInc.Incremental || openInc.Family == nil || len(openInc.Family.Layers()) != 2 {
				t.Fatalf("OpenActiveBitmap(native incremental) = (%+v, %v)", openInc, err)
			}
			verInc, err := msInc.VerifyActiveBitmap(ctx, msInc, objmidx.DefaultBitmapVerifyOptions())
			if err != nil || !verInc.Clean() {
				t.Fatalf("VerifyActiveBitmap(native incremental) = (%+v, %v)", verInc, err)
			}

			// Remove tip layer's .bitmap, verify chain & .midx bytes remain untouched on WriteActiveBitmap,
			// and verify native Git accepts our incremental tip .bitmap!
			chainPath := filepath.Join(packDirInc, "multi-pack-index.d", "multi-pack-index-chain")
			origChainBytes, err := os.ReadFile(chainPath)
			if err != nil {
				t.Fatal(err)
			}
			tipBMPath := openInc.Paths[len(openInc.Paths)-1]
			tipMIDXPath := strings.TrimSuffix(tipBMPath, ".bitmap") + ".midx"
			origTipMIDXBytes, err := os.ReadFile(tipMIDXPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(tipBMPath); err != nil {
				t.Fatal(err)
			}

			wResInc, err := msInc.WriteActiveBitmap(ctx, msInc, wOpts)
			if err != nil {
				t.Fatalf("WriteActiveBitmap(incremental tip): %v", err)
			}
			if !wResInc.Incremental || wResInc.Path != tipBMPath {
				t.Fatalf("unexpected incremental WriteActiveBitmap result: %+v", wResInc)
			}
			afterChainBytes, _ := os.ReadFile(chainPath)
			afterTipMIDXBytes, _ := os.ReadFile(tipMIDXPath)
			if !bytes.Equal(origChainBytes, afterChainBytes) || !bytes.Equal(origTipMIDXBytes, afterTipMIDXBytes) {
				t.Fatal("WriteActiveBitmap(incremental) modified chain or .midx bytes")
			}

			h.Run(ctx, repoInc, "rev-list", "--test-bitmap", "HEAD")
			wantIncOut := h.RunTrimmed(ctx, repoInc, "rev-list", "--use-bitmap-index", "--objects", incBatch2[len(incBatch2)-1].String(), "^"+incBatch1[1].String())

			wrappedInc, err := bitmap.WrapReader(msInc, msInc, bitmap.DefaultReaderOptions())
			if err != nil {
				t.Fatal(err)
			}
			tipIncObj, _ := wrappedInc.Object(ctx, incBatch2[len(incBatch2)-1])
			baseIncObj, _ := wrappedInc.Object(ctx, incBatch1[1])
			gotIncWalk, _, err := revision.CollectObjects(ctx, wrappedInc, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{tipIncObj.(object.Commit)},
					Excludes: []object.Commit{baseIncObj.(object.Commit)},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(walkEntriesToIDSet(gotIncWalk), parseMIDXOracleIDs(t, format, wantIncOut)) {
				t.Fatal("accelerated incremental MIDX walk disagreed with native --use-bitmap-index")
			}
		})
	}
}
