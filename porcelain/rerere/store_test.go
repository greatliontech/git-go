package rerere_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestStoreSymmetryVariantSelectionLocksSampleAndExpire(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rerere-seam",
		"REQ-rerere-layout",
		"REQ-rerere-variant-state",
		"REQ-rerere-variant-select",
		"REQ-rerere-read-consistency",
		"REQ-rerere-record-guarantee",
		"REQ-rerere-no-new-lock",
		"REQ-rerere-image-time",
		"REQ-rerere-stale",
		"REQ-rerere-expiry-stat",
		"REQ-rerere-expire",
		"REQ-rerere-expire-tracking",
		"REQ-rerere-expire-guarantee",
		"REQ-rerere-sample",
		"REQ-rerere-sample-stop",
		"REQ-rerere-sample-absence",
		"REQ-rerere-maintenance",
	)
	ctx := context.Background()

	memStore, err := rerere.NewMemStore(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	memTree := filetree.NewMem(filetree.MemOptions{})
	treeStore, err := rerere.NewTreeStore(memTree, rerere.DefaultTreeStoreOptions(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Absent rr-cache on CountStale yields zero count without creating rr-cache (`REQ-rerere-sample-absence`, `REQ-rerere-read-only`)!
	now := time.Unix(1_700_000_000, 0).UTC()
	cutoffs := rerere.DefaultCutoffs(now)
	sEmpty, err := treeStore.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: cutoffs, Threshold: 2})
	if err != nil || sEmpty.Count != 0 || sEmpty.Due || sEmpty.LowerBound {
		t.Fatalf("absent CountStale = (%+v, %v)", sEmpty, err)
	}
	if _, lErr := memTree.Lstat(ctx, "rr-cache"); !errors.Is(lErr, filetree.ErrNoEntry) {
		t.Fatalf("expected rr-cache not created by CountStale, got %v", lErr)
	}

	// 2. Verify identical variant state, `thisimage`-only non-reservation, postimage-first invalidation, and timestamps across MemStore and TreeStore!
	id17a, err := rerere.NewConflictIdentity(object.SHA1, "17"+strings.Repeat("0", 38))
	if err != nil {
		t.Fatal(err)
	}
	id17b, err := rerere.NewConflictIdentity(object.SHA1, "17"+strings.Repeat("1", 38))
	if err != nil {
		t.Fatal(err)
	}
	id18, err := rerere.NewConflictIdentity(object.SHA1, "18"+strings.Repeat("0", 38))
	if err != nil {
		t.Fatal(err)
	}

	// Seed a stray `thisimage` on variant 0 in both stores -> must NOT reserve variant 0 (`REQ-rerere-variant-state`)!
	_ = memStore.PutThisimage(id17a, 0, []byte("stray-this"), now)
	_ = memTree.PublishFile(ctx, "rr-cache/"+id17a.Hex()+"/thisimage", []byte("stray-this"), filetree.WriteOptions{CreateParents: true})
	// Also seed a stray `postimage.1` (incomplete variant 1) so variant 0 is claimed first, then variant 1 is skipped as occupied (`REQ-rerere-variant-select`), claiming variant 2!
	tStale := now.Add(-70 * 24 * time.Hour)
	tFresh := now.Add(-2 * 24 * time.Hour)
	_, _ = memStore.PublishPostimage(ctx, id17a, 1, []byte("incomplete-post"), tStale, 0)
	_, _ = treeStore.PublishPostimage(ctx, id17a, 1, []byte("incomplete-post"), tStale, 0)

	for _, entry := range []struct {
		name string
		st   rerere.Store
	}{
		{"mem", memStore},
		{"tree", treeStore},
	} {
		name, st := entry.name, entry.st
		v0, steps0, cErr := st.ClaimPreimage(ctx, id17a, 0, false, []byte("pre-0"), tStale, 10*time.Millisecond)
		if cErr != nil || v0 != 0 || len(steps0) == 0 {
			t.Fatalf("%s ClaimPreimage #1 = (v=%d, steps=%+v, err=%v), want v=0", name, v0, steps0, cErr)
		}
		v2, _, cErr := st.ClaimPreimage(ctx, id17a, 0, false, []byte("pre-2"), tStale, 10*time.Millisecond)
		if cErr != nil || v2 != 2 {
			t.Fatalf("%s ClaimPreimage #2 = (v=%d, err=%v), want v=2 (skipping incomplete v=1)", name, v2, cErr)
		}
		// Replacing variant 1 with hasPreferred=true MUST remove stray postimage FIRST (`REQ-rerere-record-guarantee`)!
		v1, steps1, cErr := st.ClaimPreimage(ctx, id17a, 1, true, []byte("pre-1"), tFresh, 10*time.Millisecond)
		if cErr != nil || v1 != 1 || len(steps1) != 2 || steps1[0].Kind != rerere.StepRemovePostimage {
			t.Fatalf("%s preferred ClaimPreimage(v=1) = (v=%d, steps=%+v, err=%v), want postimage removed first", name, v1, steps1, cErr)
		}
		preImg1, rErr := st.ReadPreimage(ctx, id17a, 1)
		if rErr != nil || string(preImg1.Bytes) != "pre-1" || !preImg1.ModTime.Equal(tFresh) {
			t.Fatalf("%s ReadPreimage(v=1) = (%+v, %v)", name, preImg1, rErr)
		}

		// Publish stale postimage on v=0 and another stale unresolved preimage on id17b and id18!
		if _, pErr := st.PublishPostimage(ctx, id17a, 0, []byte("post-0"), tStale, 10*time.Millisecond); pErr != nil {
			t.Fatal(pErr)
		}
		if _, _, pErr := st.ClaimPreimage(ctx, id17b, 0, false, []byte("pre-17b"), tStale, 10*time.Millisecond); pErr != nil {
			t.Fatal(pErr)
		}
		if _, _, pErr := st.ClaimPreimage(ctx, id18, 0, false, []byte("pre-18"), tStale, 10*time.Millisecond); pErr != nil {
			t.Fatal(pErr)
		}

		// CountStale counts stale variants across ALL valid identities (`id17a` v=0, v=2 + `id17b` v=0 + `id18` v=0 = 4 stale)!
		// With Threshold=2, stops early after 2nd stale variant (`Count=2`, `Due=true`, `LowerBound=true`) (`REQ-rerere-sample`, `REQ-rerere-sample-stop`)!
		sampEarly, sErr := st.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: cutoffs, Threshold: 2})
		if sErr != nil || sampEarly.Count != 2 || !sampEarly.Due || !sampEarly.LowerBound {
			t.Fatalf("%s CountStale(2) = (%+v, %v), want Count=2 Due=true LowerBound=true", name, sampEarly, sErr)
		}
		// Exact threshold match on the final variant (`Threshold=4`) reports `Due=true`, `LowerBound=false`.
		sampExact, sErr := st.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: cutoffs, Threshold: 4})
		if sErr != nil || sampExact.Count != 4 || !sampExact.Due || sampExact.LowerBound {
			t.Fatalf("%s CountStale(4) = (%+v, %v), want Count=4 Due=true LowerBound=false", name, sampExact, sErr)
		}
		sampFull, sErr := st.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: cutoffs, Threshold: 5})
		if sErr != nil || sampFull.Count != 4 || sampFull.Due || sampFull.LowerBound {
			t.Fatalf("%s CountStale(5) = (%+v, %v), want Count=4 Due=false LowerBound=false", name, sampFull, sErr)
		}

		// Exact cutoff boundary is RETAINED (`REQ-rerere-stale`)!
		exactCutoff := rerere.Cutoffs{
			Resolved:   gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: tStale.Unix()},
			Unresolved: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: tStale.Unix()},
		}
		sampBoundary, sErr := st.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: exactCutoff, Threshold: 1})
		if sErr != nil || sampBoundary.Count != 0 || sampBoundary.Due {
			t.Fatalf("%s CountStale at exact equality = (%+v, %v), want 0 stale", name, sampBoundary, sErr)
		}

		// Expire removes stale variants across BOTH `17*` AND `18*`, removes empty `id17b` & `id18` dirs, and retains `id17a` v=1 (`tFresh`)!
		expRes, eErr := st.Expire(ctx, rerere.ExpireOptions{Cutoffs: cutoffs, LockWaitBound: 10 * time.Millisecond})
		if eErr != nil || len(expRes.RemovedVariants) != 4 || len(expRes.RemovedDirs) != 2 || len(expRes.RetainedVariants) != 1 {
			t.Fatalf("%s Expire = (%+v, %v)", name, expRes, eErr)
		}
	}

	// 3. TreeStore per-identity lock contention (`rr-cache/<hex>.lock`, `REQ-rerere-no-new-lock`)
	//    AND Expire Unattempted population across remaining identities (`REQ-rerere-expire-guarantee`):
	defCount := rerere.DefaultCountStaleOptions(now)
	if defCount.Threshold != rerere.DefaultStaleThreshold {
		t.Fatalf("DefaultCountStaleOptions.Threshold = %d, want %d", defCount.Threshold, rerere.DefaultStaleThreshold)
	}
	defExp := rerere.DefaultExpireOptions(now)
	if defExp.Cutoffs != rerere.DefaultCutoffs(now) {
		t.Fatalf("DefaultExpireOptions.Cutoffs = %+v, want %+v", defExp.Cutoffs, rerere.DefaultCutoffs(now))
	}

	_, _, _ = treeStore.ClaimPreimage(ctx, id17b, 0, false, []byte("pre-17b-again"), tStale, 10*time.Millisecond)
	_, _, _ = treeStore.ClaimPreimage(ctx, id18, 0, false, []byte("pre-18-again"), tStale, 10*time.Millisecond)
	_ = memTree.AddFile(ctx, "rr-cache/"+id17b.Hex()+".lock", nil, filetree.WriteOptions{CreateParents: true})
	expLockedRes, expLockedErr := treeStore.Expire(ctx, rerere.ExpireOptions{Cutoffs: cutoffs, LockWaitBound: 0})
	if !errors.Is(expLockedErr, statefiles.ErrLockHeld) {
		t.Fatalf("expected Expire lock failure, got %v", expLockedErr)
	}
	// Both id17b v=0 AND id18 v=0 MUST be reported in Unattempted!
	if len(expLockedRes.Unattempted) < 2 {
		t.Fatalf("Expire Unattempted on lock contention = %+v, want >= 2 variants (id17b & id18)", expLockedRes.Unattempted)
	}
	_ = memTree.Remove(ctx, "rr-cache/"+id17b.Hex()+".lock")

	_ = memTree.AddFile(ctx, "rr-cache/"+id18.Hex()+".lock", nil, filetree.WriteOptions{CreateParents: true})
	_, _, lockErr := treeStore.ClaimPreimage(ctx, id18, 0, false, []byte("blocked"), now, 0)
	if !errors.Is(lockErr, statefiles.ErrLockHeld) {
		t.Fatalf("expected statefiles.ErrLockHeld on held <hex>.lock, got %v", lockErr)
	}
	_ = memTree.Remove(ctx, "rr-cache/"+id18.Hex()+".lock")

	// Also verify TreeStore over real OSTree acquires and releases <hex>.lock cleanly when <hex>/ already exists as a directory.
	osTree, osErr := filetree.OpenOS(t.TempDir(), filetree.OSOptions{})
	if osErr == nil {
		defer func() { _ = osTree.Close() }()
		osStore, sErr := rerere.NewTreeStore(osTree, rerere.DefaultTreeStoreOptions(object.SHA1))
		if sErr != nil {
			t.Fatal(sErr)
		}
		if v, _, cErr := osStore.ClaimPreimage(ctx, id18, 0, false, []byte("os-pre"), now, 25*time.Millisecond); cErr != nil || v != 0 {
			t.Fatalf("OSTree ClaimPreimage #1 = (%d, %v), want (0, nil)", v, cErr)
		}
		if _, pErr := osStore.PublishPostimage(ctx, id18, 0, []byte("os-post"), now, 25*time.Millisecond); pErr != nil {
			t.Fatalf("OSTree PublishPostimage alongside existing <hex>/ dir: %v", pErr)
		}
	}
}

func TestMemAndTreeStoreDifferentialRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-rerere-seam", "REQ-rerere-variant-select", "REQ-rerere-stale", "REQ-rerere-expire")
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		memS, _ := rerere.NewMemStore(object.SHA1)
		tr := filetree.NewMem(filetree.MemOptions{})
		treeS, _ := rerere.NewTreeStore(tr, rerere.DefaultTreeStoreOptions(object.SHA1))

		idA, _ := rerere.NewConflictIdentity(object.SHA1, "17"+strings.Repeat("a", 38))
		idB, _ := rerere.NewConflictIdentity(object.SHA1, "29"+strings.Repeat("b", 38))
		ids := []rerere.ConflictIdentity{idA, idB}

		steps := rapid.IntRange(1, 10).Draw(rt, "steps")
		for i := 0; i < steps; i++ {
			id := ids[rapid.IntRange(0, 1).Draw(rt, "idIdx")]
			ts := time.Unix(rapid.Int64Range(1_000_000, 2_000_000).Draw(rt, "ts"), 0).UTC()
			op := rapid.IntRange(0, 3).Draw(rt, "op")
			switch op {
			case 0:
				vM, _, e1 := memS.ClaimPreimage(ctx, id, 0, false, []byte("pre"), ts, 0)
				vT, _, e2 := treeS.ClaimPreimage(ctx, id, 0, false, []byte("pre"), ts, 0)
				if (e1 != nil) != (e2 != nil) || vM != vT {
					rt.Fatalf("ClaimPreimage mismatch: mem=(%d,%v) tree=(%d,%v)", vM, e1, vT, e2)
				}
			case 1:
				v := rapid.IntRange(0, 2).Draw(rt, "v")
				_, e1 := memS.PublishPostimage(ctx, id, v, []byte("post"), ts, 0)
				_, e2 := treeS.PublishPostimage(ctx, id, v, []byte("post"), ts, 0)
				if (e1 != nil) != (e2 != nil) {
					rt.Fatalf("PublishPostimage mismatch: %v vs %v", e1, e2)
				}
			case 2:
				v := rapid.IntRange(0, 2).Draw(rt, "v")
				_, e1 := memS.ClearUnresolvedVariant(ctx, id, v, 0)
				_, e2 := treeS.ClearUnresolvedVariant(ctx, id, v, 0)
				if (e1 != nil) != (e2 != nil) {
					rt.Fatalf("ClearUnresolvedVariant mismatch: %v vs %v", e1, e2)
				}
			case 3:
				cut := rerere.Cutoffs{
					Resolved:   gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: 1_500_000},
					Unresolved: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: 1_500_000},
				}
				s1, e1 := memS.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: cut})
				s2, e2 := treeS.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: cut})
				if e1 != nil || e2 != nil {
					rt.Fatalf("CountStale(0) errors: mem=%v tree=%v", e1, e2)
				}
				if s1.Count != s2.Count || s1.Due || s2.Due || s1.LowerBound || s2.LowerBound {
					rt.Fatalf("CountStale(0) mismatch: mem=%+v tree=%+v", s1, s2)
				}
				thr := rapid.IntRange(1, 4).Draw(rt, "threshold")
				b1, be1 := memS.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: cut, Threshold: thr})
				b2, be2 := treeS.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: cut, Threshold: thr})
				if be1 != nil || be2 != nil {
					rt.Fatalf("CountStale(%d) errors: mem=%v tree=%v", thr, be1, be2)
				}
				if b1.Count != b2.Count || b1.Due != b2.Due || b1.LowerBound != b2.LowerBound {
					rt.Fatalf("CountStale(%d) mismatch: mem=%+v tree=%+v", thr, b1, b2)
				}
				r1, _ := memS.Expire(ctx, rerere.ExpireOptions{Cutoffs: cut})
				r2, _ := treeS.Expire(ctx, rerere.ExpireOptions{Cutoffs: cut})
				if len(r1.RemovedVariants) != len(r2.RemovedVariants) {
					rt.Fatalf("Expire RemovedVariants mismatch: %d vs %d", len(r1.RemovedVariants), len(r2.RemovedVariants))
				}
			}
		}
	})
}

type faultInjectingTree struct {
	filetree.Tree
	readDirErr map[string]error
	lstatErr   map[string]error
	onReadDir  func(rel string)
}

func (f *faultInjectingTree) ReadDir(ctx context.Context, rel string) ([]filetree.EntryInfo, error) {
	if f.onReadDir != nil {
		f.onReadDir(rel)
	}
	if err, ok := f.readDirErr[rel]; ok {
		return nil, err
	}
	return f.Tree.ReadDir(ctx, rel)
}

func (f *faultInjectingTree) Lstat(ctx context.Context, rel string) (filetree.EntryInfo, error) {
	if err, ok := f.lstatErr[rel]; ok {
		return filetree.EntryInfo{}, err
	}
	return f.Tree.Lstat(ctx, rel)
}

func TestCountStaleValidationBoundariesUnreadableStorageAndCancel(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rerere-sample",
		"REQ-rerere-sample-stop",
		"REQ-rerere-sample-absence",
	)
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	tStale := now.Add(-70 * 24 * time.Hour)
	cutoffs := rerere.DefaultCutoffs(now)

	memStore, err := rerere.NewMemStore(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	memTree := filetree.NewMem(filetree.MemOptions{})
	treeStore, err := rerere.NewTreeStore(memTree, rerere.DefaultTreeStoreOptions(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}

	idA, err := rerere.NewConflictIdentity(object.SHA1, "18"+strings.Repeat("a", 38))
	if err != nil {
		t.Fatal(err)
	}
	idB, err := rerere.NewConflictIdentity(object.SHA1, "29"+strings.Repeat("b", 38))
	if err != nil {
		t.Fatal(err)
	}

	for _, st := range []rerere.Store{memStore, treeStore} {
		if _, _, cErr := st.ClaimPreimage(ctx, idA, 0, false, []byte("pre-a"), tStale, 0); cErr != nil {
			t.Fatal(cErr)
		}
		if _, _, cErr := st.ClaimPreimage(ctx, idB, 0, false, []byte("pre-b"), tStale, 0); cErr != nil {
			t.Fatal(cErr)
		}
	}
	// Seed non-hex directory and stray regular file under rr-cache: both must be ignored cleanly.
	if err := memTree.PublishFile(ctx, "rr-cache/not-a-hex-id/preimage", []byte("ignored"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	if err := memTree.PublishFile(ctx, "rr-cache/stray-file", []byte("ignored"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}

	badCutoffs := []rerere.Cutoffs{
		{Resolved: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryKind(99), Unix: 2_000_000_000}},
		{Unresolved: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryKind(99), Unix: 2_000_000_000}},
		{Resolved: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryUnset, Unix: 12345}},
		{Unresolved: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryUnset, Unix: 12345}},
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	for _, entry := range []struct {
		name string
		st   rerere.Store
	}{
		{"mem", memStore},
		{"tree", treeStore},
	} {
		// Negative threshold fails with ErrInvalidOptions ahead of ctx.Err().
		if _, cErr := entry.st.CountStale(canceledCtx, rerere.CountStaleOptions{Cutoffs: cutoffs, Threshold: -1}); !errors.Is(cErr, rerere.ErrInvalidOptions) {
			t.Fatalf("%s CountStale(Threshold=-1, canceled) = %v, want ErrInvalidOptions", entry.name, cErr)
		}
		// Invalid cutoffs fail with ErrInvalidOptions ahead of ctx.Err() on both CountStale and Expire.
		for _, bc := range badCutoffs {
			if _, cErr := entry.st.CountStale(canceledCtx, rerere.CountStaleOptions{Cutoffs: bc}); !errors.Is(cErr, rerere.ErrInvalidOptions) {
				t.Fatalf("%s CountStale(badCutoffs=%+v, canceled) = %v, want ErrInvalidOptions", entry.name, bc, cErr)
			}
			if _, eErr := entry.st.Expire(canceledCtx, rerere.ExpireOptions{Cutoffs: bc}); !errors.Is(eErr, rerere.ErrInvalidOptions) {
				t.Fatalf("%s Expire(badCutoffs=%+v, canceled) = %v, want ErrInvalidOptions", entry.name, bc, eErr)
			}
		}
		// Threshold == 0 counts all stale variants with Due=false, LowerBound=false.
		zeroRes, zErr := entry.st.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: cutoffs, Threshold: 0})
		if zErr != nil || zeroRes.Count != 2 || zeroRes.Due || zeroRes.LowerBound {
			t.Fatalf("%s CountStale(Threshold=0) = (%+v, %v), want Count=2 Due=false LowerBound=false", entry.name, zeroRes, zErr)
		}
	}

	// Unreadable rr-cache, unreadable identity dir, and image Lstat error MUST fail inquiry rather than yield zero (`REQ-rerere-sample-absence`).
	ioBoom := errors.New("simulated storage read failure")

	unreadableCache, err := rerere.NewTreeStore(&faultInjectingTree{
		Tree:       memTree,
		readDirErr: map[string]error{"rr-cache": ioBoom},
	}, rerere.DefaultTreeStoreOptions(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	if _, cErr := unreadableCache.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: cutoffs}); !errors.Is(cErr, ioBoom) {
		t.Fatalf("CountStale(unreadable rr-cache) = %v, want ioBoom", cErr)
	}

	unreadableID, err := rerere.NewTreeStore(&faultInjectingTree{
		Tree:       memTree,
		readDirErr: map[string]error{"rr-cache/" + idA.Hex(): ioBoom},
	}, rerere.DefaultTreeStoreOptions(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	if _, cErr := unreadableID.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: cutoffs}); !errors.Is(cErr, ioBoom) {
		t.Fatalf("CountStale(unreadable identity dir) = %v, want ioBoom", cErr)
	}

	unreadableStat, err := rerere.NewTreeStore(&faultInjectingTree{
		Tree:     memTree,
		lstatErr: map[string]error{"rr-cache/" + idA.Hex() + "/preimage": ioBoom},
	}, rerere.DefaultTreeStoreOptions(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	if _, cErr := unreadableStat.CountStale(ctx, rerere.CountStaleOptions{Cutoffs: cutoffs}); !errors.Is(cErr, ioBoom) {
		t.Fatalf("CountStale(image Lstat error) = %v, want ioBoom", cErr)
	}

	// Mid-loop cancellation after visiting the first identity stops cleanly with context.Canceled.
	midCtx, midCancel := context.WithCancel(ctx)
	cancelAfterFirst, err := rerere.NewTreeStore(&faultInjectingTree{
		Tree: memTree,
		onReadDir: func(rel string) {
			if rel == "rr-cache/"+idA.Hex() {
				midCancel()
			}
		},
	}, rerere.DefaultTreeStoreOptions(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	if _, cErr := cancelAfterFirst.CountStale(midCtx, rerere.CountStaleOptions{Cutoffs: cutoffs}); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("CountStale(mid-loop cancel) = %v, want context.Canceled", cErr)
	}
}
