package reffiles_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
)

type countingTree struct {
	filetree.Tree
	packedReads atomic.Int64
}

func (c *countingTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if path == "packed-refs" {
		c.packedReads.Add(1)
	}
	return c.Tree.ReadFile(ctx, path)
}

func TestPackedSnapshotCacheHitFreshnessAndZeroMapCopyLookup(t *testing.T) {
	ctx := context.Background()
	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")

	var recs []files.PackedRecord
	for i := range 200 {
		recs = append(recs, files.PackedRecord{
			Name: reference.MustNewName(fmt.Sprintf("refs/tags/v%04d", i)),
			ID:   c1,
		})
	}
	packedBytes, err := files.FormatPackedRefs(object.SHA1, recs, true, true)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Confined tree: packed-refs is parsed once on OpenTree and served from
	// snapshot on repeated Lookups, including across WithPartitionFilter and
	// WithExcludeNames views, while immediately observing external replacement.
	memTree := filetree.NewMem(filetree.MemOptions{})
	if err := memTree.PublishFile(ctx, "packed-refs", packedBytes, filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	ct := &countingTree{Tree: memTree}
	treeStore, err := reffiles.OpenTree(ctx, ct, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}
	if got := ct.packedReads.Load(); got != 1 {
		t.Fatalf("initial packedReads = %d, want 1", got)
	}

	filteredTree := treeStore.
		WithPartitionFilter(func(n reference.Name) bool { return n.String() == "HEAD" }).
		WithExcludeNames(func(n reference.Name) bool { return n.String() == "refs/tags/v0000" })

	if _, err := filteredTree.Lookup(ctx, reference.MustNewName("refs/tags/v0000")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("Lookup(excluded packed ref) = %v, want ErrNotExist", err)
	}
	targetTag := reference.MustNewName("refs/tags/v0150")
	for range 20 {
		val, err := filteredTree.Lookup(ctx, targetTag)
		if err != nil || val.TargetID() != c1 {
			t.Fatalf("Lookup(v0150) = (%v, %v), want %s", val, err, c1)
		}
	}
	if got := ct.packedReads.Load(); got != 1 {
		t.Fatalf("packedReads after 20 cached Lookups = %d, want 1", got)
	}

	// External replacement inside memTree bumps inode identity and is observed immediately.
	recs[150].ID = c2
	updatedBytes, err := files.FormatPackedRefs(object.SHA1, recs, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := memTree.PublishFile(ctx, "packed-refs", updatedBytes, filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	valAfter, err := filteredTree.Lookup(ctx, targetTag)
	if err != nil || valAfter.TargetID() != c2 {
		t.Fatalf("Lookup(v0150) after external publish = (%v, %v), want %s", valAfter, err, c2)
	}
	if got := ct.packedReads.Load(); got != 2 {
		t.Fatalf("packedReads after external replacement = %d, want 2", got)
	}
	treeStore.InvalidateCache()
	valReloaded, err := filteredTree.Lookup(ctx, targetTag)
	if err != nil || valReloaded.TargetID() != c2 {
		t.Fatalf("Lookup(v0150) after InvalidateCache = (%v, %v), want %s", valReloaded, err, c2)
	}
	if got := ct.packedReads.Load(); got != 3 {
		t.Fatalf("packedReads after InvalidateCache = %d, want 3", got)
	}

	// 2. OS directory: filtered Lookup is O(1) in allocations (identical alloc count
	// for 5 vs 2000 packed records — zero packed-map copy) and observes atomic external replacement.
	smallRecs := recs[:5]
	smallBytes, err := files.FormatPackedRefs(object.SHA1, smallRecs, true, true)
	if err != nil {
		t.Fatal(err)
	}
	smallDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(smallDir, "packed-refs"), smallBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	smallStore, err := reffiles.Open(ctx, smallDir, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	filteredSmall := smallStore.WithPartitionFilter(func(n reference.Name) bool { return n.String() == "HEAD" })
	smallTag := reference.MustNewName("refs/tags/v0002")
	allocsSmall := testing.AllocsPerRun(50, func() {
		v, lErr := filteredSmall.Lookup(ctx, smallTag)
		if lErr != nil || v.TargetID() != c1 {
			t.Fatalf("small OS Lookup = (%v, %v)", v, lErr)
		}
	})

	var largeRecs []files.PackedRecord
	for i := range 2000 {
		largeRecs = append(largeRecs, files.PackedRecord{
			Name: reference.MustNewName(fmt.Sprintf("refs/tags/v%04d", i)),
			ID:   c1,
		})
	}
	largeBytes, err := files.FormatPackedRefs(object.SHA1, largeRecs, true, true)
	if err != nil {
		t.Fatal(err)
	}
	osDir := t.TempDir()
	packedPath := filepath.Join(osDir, "packed-refs")
	if err := os.WriteFile(packedPath, largeBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	osStore, err := reffiles.Open(ctx, osDir, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	filteredOS := osStore.WithPartitionFilter(func(n reference.Name) bool { return n.String() == "HEAD" })

	allocsLarge := testing.AllocsPerRun(50, func() {
		v, lErr := filteredOS.Lookup(ctx, targetTag)
		if lErr != nil || v.TargetID() != c1 {
			t.Fatalf("OS Lookup = (%v, %v)", v, lErr)
		}
	})
	if allocsLarge != allocsSmall {
		t.Fatalf("filtered OS Lookup allocs scaled with packed-refs size: N=5 -> %v, N=2000 -> %v (want identical O(1) allocs)", allocsSmall, allocsLarge)
	}

	largeRecs[150].ID = c2
	largeUpdatedBytes, err := files.FormatPackedRefs(object.SHA1, largeRecs, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(largeUpdatedBytes) != len(largeBytes) {
		t.Fatalf("packed-refs size changed (%d vs %d); test requires identical size to isolate FileIdentity check", len(largeUpdatedBytes), len(largeBytes))
	}
	origFI, err := os.Stat(packedPath)
	if err != nil {
		t.Fatal(err)
	}
	tmpNew := packedPath + ".ext"
	if err := os.WriteFile(tmpNew, largeUpdatedBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	// Preserve exact ModTime and Size so only FileIdentity distinguishes the replacement.
	if err := os.Chtimes(tmpNew, origFI.ModTime(), origFI.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpNew, packedPath); err != nil {
		t.Fatal(err)
	}
	gotOSAfter, err := filteredOS.Lookup(ctx, targetTag)
	if err != nil || gotOSAfter.TargetID() != c2 {
		t.Fatalf("OS Lookup after same-size/same-mtime atomic rename = (%v, %v), want %s", gotOSAfter, err, c2)
	}
}

func TestSortedAndUnsortedPackedPrefixConflictsAndPrefixEach(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")

	for _, sorted := range []bool{true, false} {
		t.Run(fmt.Sprintf("sorted=%v", sorted), func(t *testing.T) {
			t.Parallel()
			memTree := filetree.NewMem(filetree.MemOptions{})
			var raw string
			if sorted {
				// Include ASCII neighbors around '/' (0x2F): '-' (0x2D), '.' (0x2E), and '0' (0x30).
				raw = "# pack-refs with: peeled fully-peeled sorted \n" +
					c1.String() + " refs/heads/a-1\n" +
					c1.String() + " refs/heads/a.1\n" +
					c1.String() + " refs/heads/a/b\n" +
					c1.String() + " refs/heads/a/c\n" +
					c1.String() + " refs/heads/a0\n" +
					c1.String() + " refs/tags/v1\n"
			} else {
				raw = "# pack-refs with: peeled \n" +
					c1.String() + " refs/tags/v1\n" +
					c1.String() + " refs/heads/a0\n" +
					c1.String() + " refs/heads/a/c\n" +
					c1.String() + " refs/heads/a-1\n" +
					c1.String() + " refs/heads/a/b\n" +
					c1.String() + " refs/heads/a.1\n"
			}
			if err := memTree.PublishFile(ctx, "packed-refs", []byte(raw), filetree.WriteOptions{}); err != nil {
				t.Fatal(err)
			}
			st, err := reffiles.OpenTree(ctx, memTree, object.SHA1, reffiles.DefaultOptions())
			if err != nil {
				t.Fatal(err)
			}

			// Descendant conflict for "refs/heads/a" skips '-' and '.' neighbors and chooses "refs/heads/a/b".
			_, err = st.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: reference.MustNewName("refs/heads/a"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(c2),
				}},
			})
			var nce *reference.NameConflictError
			if !errors.As(err, &nce) || nce.Conflicting.String() != "refs/heads/a/b" {
				t.Fatalf("descendant conflict = (%T: %v), want NameConflictError(refs/heads/a/b)", err, err)
			}

			// Ancestor conflict chooses ancestor ("refs/heads/a/b").
			_, err = st.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: reference.MustNewName("refs/heads/a/b/deep"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(c2),
				}},
			})
			if !errors.As(err, &nce) || nce.Conflicting.String() != "refs/heads/a/b" {
				t.Fatalf("ancestor conflict = (%T: %v), want NameConflictError(refs/heads/a/b)", err, err)
			}

			// Sub-prefix Each("refs/heads/a/") visits only strict descendants, excluding a-1, a.1, and a0.
			var subNames []string
			if err := st.Each(ctx, "refs/heads/a/", func(r reference.Ref) error {
				subNames = append(subNames, r.Name)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if len(subNames) != 2 || subNames[0] != "refs/heads/a/b" || subNames[1] != "refs/heads/a/c" {
				t.Fatalf("Each(refs/heads/a/) = %v, want [refs/heads/a/b refs/heads/a/c]", subNames)
			}

			// Prefix Each("refs/heads/") visits all 5 heads in canonical sorted order.
			var names []string
			if err := st.Each(ctx, "refs/heads/", func(r reference.Ref) error {
				names = append(names, r.Name)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			wantHeads := []string{"refs/heads/a-1", "refs/heads/a.1", "refs/heads/a/b", "refs/heads/a/c", "refs/heads/a0"}
			if fmt.Sprint(names) != fmt.Sprint(wantHeads) {
				t.Fatalf("Each(refs/heads/) = %v, want %v", names, wantHeads)
			}

			// Excluded packed records neither appear in prefix Each nor trigger false prefix conflicts,
			// even when surrounded by non-excluded '-', '.', and '0' neighbors.
			exclAllUnderA := st.WithExcludeNames(func(n reference.Name) bool {
				return n.String() == "refs/heads/a/b" || n.String() == "refs/heads/a/c"
			})
			var filteredNames []string
			if err := exclAllUnderA.Each(ctx, "refs/heads/a/", func(r reference.Ref) error {
				filteredNames = append(filteredNames, r.Name)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if len(filteredNames) != 0 {
				t.Fatalf("excluded Each(refs/heads/a/) = %v, want empty", filteredNames)
			}
			if _, err := exclAllUnderA.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: reference.MustNewName("refs/heads/a/b/deep"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(c2),
				}},
			}); err != nil {
				t.Fatalf("Update under excluded packed ancestor failed: %v", err)
			}
			if _, err := exclAllUnderA.Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: reference.MustNewName("refs/heads/a/b/deep"), New: reference.Delete()},
					{Name: reference.MustNewName("refs/heads/a"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)},
				},
			}); err != nil {
				t.Fatalf("Update parent over excluded packed descendants failed: %v", err)
			}
		})
	}
}

type cleanupOnlyFaultTree struct {
	filetree.Tree
	cleanupErr error
}

func (f *cleanupOnlyFaultTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if path == "refs/heads/fault" {
		return nil, &filetree.StorageFailureError{
			Path:       path,
			Op:         "unlink-staging",
			CleanupErr: f.cleanupErr,
		}
	}
	return f.Tree.ReadFile(ctx, path)
}

func TestNilStoreMetadataAndCleanupOnlyTreeErrorTranslation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilStore *reffiles.Store
	var zeroStore reffiles.Store
	for name, st := range map[string]*reffiles.Store{"nil": nilStore, "zero": &zeroStore} {
		st.InvalidateCache()
		if got := st.Format(); got != object.FormatUnset {
			t.Fatalf("%s Format() = %v, want FormatUnset", name, got)
		}
		if got := st.RootDir(); got != "" {
			t.Fatalf("%s RootDir() = %q, want empty", name, got)
		}
		if got := st.StoreIdentity(); got != (reference.StoreID{}) {
			t.Fatalf("%s StoreIdentity() = %v, want zero", name, got)
		}
		if got := st.Validator(); got != nil {
			t.Fatalf("%s Validator() = %v, want nil", name, got)
		}
	}

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = reffiles.ApplyOverlayBatchWithLog(ctx, nil, nil, nil, nil, reflog.Batch{})
	}()
	if !panicked {
		t.Fatal("expected ApplyOverlayBatchWithLog with nil base to panic")
	}

	// Cleanup-only filetree.StorageFailureError preserves Err == nil and CleanupErr != nil
	// without wrapping filetree.ErrStorageFailure inside reference.StorageFailureError.Err.
	memTree := filetree.NewMem(filetree.MemOptions{})
	if err := memTree.PublishFile(ctx, "refs/heads/fault", []byte("1111111111111111111111111111111111111111\n"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	sentinelCleanup := errors.New("injected staging cleanup error")
	st, err := reffiles.OpenTree(ctx, &cleanupOnlyFaultTree{Tree: memTree, cleanupErr: sentinelCleanup}, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	_, lErr := st.Lookup(ctx, reference.MustNewName("refs/heads/fault"))
	var rsfe *reference.StorageFailureError
	if !errors.As(lErr, &rsfe) {
		t.Fatalf("Lookup(fault) = %T (%v), want *reference.StorageFailureError", lErr, lErr)
	}
	if rsfe.Err != nil || !errors.Is(rsfe.CleanupErr, sentinelCleanup) {
		t.Fatalf("StorageFailureError = {Err: %v, CleanupErr: %v}, want Err=nil and CleanupErr=sentinelCleanup", rsfe.Err, rsfe.CleanupErr)
	}
	if errors.Is(lErr, filetree.ErrStorageFailure) {
		t.Fatalf("StorageFailureError leaked raw filetree.ErrStorageFailure: %v", lErr)
	}
}
