//go:build gitgo_oracle

package objpack_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/stores/object/pack"
	"github.com/greatliontech/stipulator/stipulate"
)

func parseOracleIDSet(t *testing.T, format object.Format, raw string) []object.ID {
	t.Helper()
	var ids []object.ID
	seen := make(map[object.ID]bool)
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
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

func collectWalkIDSet(entries []revision.ObjectWalkEntry) []object.ID {
	out := make([]object.ID, len(entries))
	for i, e := range entries {
		out[i] = e.ID
	}
	object.SortIDs(out)
	return out
}

func TestOraclePackStoreBitmapInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-name",
		"REQ-bitmap-pack-order",
		"REQ-bitmap-checks",
		"REQ-bitmap-publish",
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
				testoracle.WithConfig("pack.useBitmaps", "true"),
				testoracle.WithConfig("pack.writeBitmapHashCache", "true"),
				testoracle.WithConfig("pack.writeBitmapLookupTable", "true"),
			)
			repoDir := filepath.Join(t.TempDir(), "repo")
			initArgs := []string{"init", "-b", "main"}
			if format == object.SHA256 {
				initArgs = append(initArgs, "--object-format=sha256")
			}
			initArgs = append(initArgs, repoDir)
			h.Run(ctx, "", initArgs...)

			writeFile := func(rel, body string) {
				full := filepath.Join(repoDir, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			commitAt := func(sec int64, msg string) object.ID {
				ident := &testoracle.StepIdentity{
					AuthorName:     "Author",
					AuthorEmail:    "author@example.test",
					AuthorDate:     fmt.Sprintf("@%d +0000", sec),
					CommitterName:  "Committer",
					CommitterEmail: "committer@example.test",
					CommitterDate:  fmt.Sprintf("@%d +0000", sec),
				}
				h.RunWith(ctx, testoracle.RunRequest{Dir: repoDir, Identity: ident, Args: []string{"add", "."}})
				h.RunWith(ctx, testoracle.RunRequest{Dir: repoDir, Identity: ident, Args: []string{"commit", "-m", msg}})
				hexID := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
				id, err := object.ParseID(format, hexID)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}

			var commitIDs []object.ID
			for i := range 12 {
				writeFile(fmt.Sprintf("dir/f%d.txt", i), fmt.Sprintf("payload-%d\n", i))
				cid := commitAt(int64(1_700_000_000+i*120), fmt.Sprintf("c%d", i))
				commitIDs = append(commitIDs, cid)
				if i < 6 {
					h.Run(ctx, repoDir, "update-ref", fmt.Sprintf("refs/remotes/origin/old-%d", i), cid.String())
				}
			}

			// 1. Native Git writes single pack + .bitmap via repack -adb (with lookup table and pseudo-merges).
			h.Run(ctx, repoDir,
				"-c", "bitmapPseudoMerge.old.pattern=refs/remotes/origin/old-",
				"-c", "bitmapPseudoMerge.old.threshold=now",
				"-c", "bitmapPseudoMerge.old.stableThreshold=now",
				"-c", "bitmapPseudoMerge.old.stableSize=2",
				"repack", "-adb", "--no-write-midx",
			)

			packDir := filepath.Join(repoDir, ".git", "objects", "pack")
			ps, err := objpack.Open(context.Background(), packDir, format, objpack.DefaultOptions())
			if err != nil {
				t.Fatalf("objpack.Open: %v", err)
			}
			defer func() { _ = ps.Close() }()

			packs := ps.Packfiles()
			if len(packs) != 1 {
				t.Fatalf("expected 1 packfile after repack -adb, got %d", len(packs))
			}
			pf := packs[0]

			openRes, err := ps.OpenPackBitmap(ctx, pf.Name(), objpack.DefaultBitmapOpenOptions())
			if err != nil || openRes.Family == nil || !openRes.File.HasLookupTable() || !openRes.File.HasHashCache() || !openRes.File.HasPseudoMerges() {
				t.Fatalf("OpenPackBitmap(native) = (%+v, %v)", openRes, err)
			}
			verRep, err := ps.VerifyPackBitmap(ctx, pf.Name(), ps, objpack.DefaultBitmapVerifyOptions())
			if err != nil || !verRep.Clean() {
				t.Fatalf("VerifyPackBitmap(native) = (%+v, %v)", verRep, err)
			}

			// Compare accelerated walk against git rev-list --use-bitmap-index --objects.
			wrapped, err := bitmap.WrapReader(ps, pf, bitmap.DefaultReaderOptions())
			if err != nil {
				t.Fatal(err)
			}
			tipObj, err := wrapped.Object(ctx, commitIDs[len(commitIDs)-1])
			if err != nil {
				t.Fatal(err)
			}
			baseObj, err := wrapped.Object(ctx, commitIDs[2])
			if err != nil {
				t.Fatal(err)
			}
			gotRange, _, err := revision.CollectObjects(ctx, wrapped, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{tipObj.(object.Commit)},
					Excludes: []object.Commit{baseObj.(object.Commit)},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			wantRangeOut := h.RunTrimmed(ctx, repoDir, "rev-list", "--use-bitmap-index", "--objects", commitIDs[len(commitIDs)-1].String(), "^"+commitIDs[2].String())
			if !slices.Equal(collectWalkIDSet(gotRange), parseOracleIDSet(t, format, wantRangeOut)) {
				t.Fatal("accelerated range walk disagreed with native --use-bitmap-index")
			}

			// 2. Remove native .bitmap, publish via Store.WritePackBitmap, and verify with native git fsck + rev-list --test-bitmap!
			if err := os.Remove(pf.BitmapPath()); err != nil {
				t.Fatal(err)
			}
			var refTips []bitmap.ReferenceTip
			for i := range 6 {
				refTips = append(refTips, bitmap.ReferenceTip{
					Name:     fmt.Sprintf("refs/remotes/origin/old-%d", i),
					TargetID: commitIDs[i],
				})
			}
			pmGroup := bitmap.DefaultPseudoMergeGroup("old", "refs/remotes/origin/old-", time.Unix(2_000_000_000, 0))
			pmGroup.StableCutoff = 2_000_000_000
			pmGroup.UnstableCutoff = 2_000_000_000
			pmGroup.StableSize = 2

			wOpts := objpack.DefaultBitmapWriteOptions()
			wOpts.Build.WriteHashCache = true
			wOpts.Build.WriteLookupTable = true
			wOpts.Build.PseudoMergeGroups = []bitmap.PseudoMergeGroup{pmGroup}
			wOpts.Build.References = refTips
			wOpts.Build.RegexCompiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})

			wRes, err := ps.WritePackBitmap(ctx, ps, pf.Name(), wOpts)
			if err != nil {
				t.Fatalf("WritePackBitmap: %v", err)
			}
			if wRes.PseudoMergeCount == 0 {
				t.Fatal("expected non-zero PseudoMergeCount")
			}

			h.Run(ctx, repoDir, "fsck", "--full")
			h.Run(ctx, repoDir, "rev-list", "--test-bitmap", "HEAD")

			nativeUsingOurBM := h.RunTrimmed(ctx, repoDir, "rev-list", "--use-bitmap-index", "--objects", commitIDs[len(commitIDs)-1].String(), "^"+commitIDs[2].String())
			if !slices.Equal(parseOracleIDSet(t, format, wantRangeOut), parseOracleIDSet(t, format, nativeUsingOurBM)) {
				t.Fatal("native --use-bitmap-index over git-go pack .bitmap disagreed with baseline")
			}
		})
	}
}
