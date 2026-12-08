package repack_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"pgregory.net/rapid"
)

func TestDeferredPackRetirementAgeBumpsAndLateProtectedWalk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 7, 12, 0, 0, 0, time.UTC)
	dw := pack.DefaultWriteOptions()

	// 1. Pinned pack deferred during repack, then retired on a subsequent round once unpinned.
	pinHost := newMemPackHost(object.SHA1, now)
	b1 := mustBlob("pin-1")
	b2 := mustBlob("pin-2")
	hp1 := pinHost.addPack([]object.Object{b1}, now.Add(-2*time.Hour), repack.PackPublishSpec{})
	pinHost.addPack([]object.Object{b2}, now.Add(-time.Hour), repack.PackPublishSpec{})
	pinHost.pinnedStems[hp1.Name] = true

	r1, err := repack.Repack(ctx, pinHost, repack.DefaultOptions())
	if err != nil {
		t.Fatalf("Repack with pinned pack: %v", err)
	}
	if !slices.Contains(r1.DeferredPacks, hp1.PackIdentifier()) {
		t.Fatalf("expected %s in DeferredPacks, got %v", hp1.PackIdentifier(), r1.DeferredPacks)
	}
	delete(pinHost.pinnedStems, hp1.Name)
	r2Opts := repack.DefaultRemovalRoundOptions()
	r2Opts.Retention = gc.RetentionRetainAll
	r2Opts.Rewrite = repack.RewriteNone
	r2, err := repack.RunRemovalRound(ctx, pinHost, r2Opts)
	if err != nil {
		t.Fatalf("follow-up round to retire unpinned deferred pack: %v", err)
	}
	if !slices.Contains(r2.RetiredPacks, hp1.PackIdentifier()) {
		t.Fatalf("expected %s in RetiredPacks after unpin, got %v", hp1.PackIdentifier(), r2.RetiredPacks)
	}

	// 2. Uncovered deferred pack writes a replacement pack using DefaultRemovalRoundOptions pack-write fields,
	// while pack-mtime and loose-mtime bumps advance older covering copies.
	uncovHost := newMemPackHost(object.SHA1, now)
	bUncov := mustBlob("def-uncov")
	bBumpPack := mustBlob("def-bump-pack")
	bBumpLoose := mustBlob("def-bump-loose")
	newerAge := now.Add(-10 * time.Minute)
	olderAge := now.Add(-2 * time.Hour)
	pCover := uncovHost.addPack([]object.Object{bBumpPack}, olderAge, repack.PackPublishSpec{})
	uncovHost.putLoose(bBumpLoose, olderAge)
	pDef := uncovHost.addPack([]object.Object{bUncov, bBumpPack, bBumpLoose}, newerAge, repack.PackPublishSpec{})
	uncovHost.DeferPack(pDef.Name)
	uncovHost.publishedWriteOpts = nil

	rUncov, err := repack.RunRemovalRound(ctx, uncovHost, r2Opts)
	if err != nil {
		t.Fatalf("retire uncovered deferred pack: %v", err)
	}
	if !slices.Contains(rUncov.RetiredPacks, pDef.PackIdentifier()) || len(rUncov.WrittenPacks) != 1 {
		t.Fatalf("uncovered deferred result = %+v, want pDef retired and 1 written pack", rUncov)
	}
	if len(uncovHost.publishedWriteOpts) != 1 || uncovHost.publishedWriteOpts[0].Window != dw.Window || uncovHost.publishedWriteOpts[0].CompressionLevel != dw.CompressionLevel {
		t.Fatalf("deferred replacement write opts = %+v, want default %+v", uncovHost.publishedWriteOpts, dw)
	}
	if !uncovHost.looseAges[bBumpLoose.ID()].Equal(newerAge) {
		t.Fatalf("loose age = %v, want bumped to %v", uncovHost.looseAges[bBumpLoose.ID()], newerAge)
	}
	for _, pf := range uncovHost.Packs() {
		if pf.Name == pCover.Name && pf.ModTime.Before(newerAge) {
			t.Fatalf("covering pack ModTime = %v, want >= %v", pf.ModTime, newerAge)
		}
	}

	// 3. Deferred promisor pack whose objects are covered in another promisor pack without its PromisorRefs
	// writes an empty promisor anchor pack preserving PromisorRefs before retiring.
	promDefHost := newMemPackHost(object.SHA1, now)
	bProm := mustBlob("def-prom-shared")
	refAnchor := promisor.Ref{ID: bProm.ID(), RefName: "refs/heads/main"}
	promDefHost.addPack([]object.Object{bProm}, now.Add(-time.Minute), repack.PackPublishSpec{Promisor: true})
	pPromDef := promDefHost.addPack([]object.Object{bProm}, now.Add(-time.Hour), repack.PackPublishSpec{
		Promisor:     true,
		PromisorRefs: []promisor.Ref{refAnchor},
	})
	promDefHost.DeferPack(pPromDef.Name)
	rPromDef, err := repack.RunRemovalRound(ctx, promDefHost, r2Opts)
	if err != nil {
		t.Fatalf("retire deferred promisor pack: %v", err)
	}
	if !slices.Contains(rPromDef.RetiredPacks, pPromDef.PackIdentifier()) {
		t.Fatalf("expected %s retired, got %+v", pPromDef.PackIdentifier(), rPromDef)
	}
	hasRefAnchor := slices.ContainsFunc(promDefHost.Packs(), func(pf repack.HostPack) bool {
		return pf.Promisor && slices.Equal(pf.PromisorRefs, []promisor.Ref{refAnchor})
	})
	if !hasRefAnchor {
		t.Fatalf("expected replacement anchor pack preserving %v, got %+v", refAnchor, promDefHost.Packs())
	}

	// 4. Late-pinned pack holding an unreachable tree triggers recomputeKeptUnreachable so its child blob
	// is retained in cruft rather than removed while the tree remains reachable from the pinned pack.
	lateHost := newMemPackHost(object.SHA1, now)
	bRoot := mustBlob("late-root")
	bChild := mustBlob("late-child")
	tUnreach := mustTree("child.txt", bChild)
	lateHost.putLoose(bRoot, now.Add(-3*time.Hour))
	pTree := lateHost.addPack([]object.Object{tUnreach}, now.Add(-3*time.Hour), repack.PackPublishSpec{})
	lateHost.putLoose(bChild, now.Add(-3*time.Hour))
	lateHost.onWritePublish = func(_ repack.HostPack) {
		// Simulate reader pinning pTree after initial reachability decision but before retirement.
		lateHost.pinnedStems[pTree.Name] = true
	}

	lateOpts := repack.DefaultRemovalRoundOptions()
	lateOpts.RootSources = []gc.RootSource{gc.StaticRoots(bRoot.ID())}
	lateOpts.Retention = gc.RetentionRemoveRemovable
	lateOpts.Rewrite = repack.RewriteAllIntoOne
	lateOpts.GracePeriod = time.Hour
	lateRes, err := repack.RunRemovalRound(ctx, lateHost, lateOpts)
	if err != nil {
		t.Fatalf("late-pin round: %v", err)
	}
	if !slices.Contains(lateRes.Retained, tUnreach.ID()) || !slices.Contains(lateRes.Retained, bChild.ID()) {
		t.Fatalf("expected late-pinned tree and child promoted to Retained, got Retained=%v Removed=%v", lateRes.Retained, lateRes.Removed)
	}
	if _, err := lateHost.Reader().Object(ctx, bChild.ID()); err != nil {
		t.Fatalf("child of late-pinned tree must remain readable: %v", err)
	}
}

func TestRewriteRetireCoveredPacksAndLooseProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC)

	// Covered loose retirement via PruneLoose(RetireCoveredOnly: true) preserves uncovered loose objects
	// and loose objects newer than their covering pack.
	host := newMemPackHost(object.SHA1, now)
	bCovered := mustBlob("covered-loose")
	bNewerLoose := mustBlob("newer-loose")
	bUncovered := mustBlob("uncovered-loose")
	host.addPack([]object.Object{bCovered, bNewerLoose}, now.Add(-time.Hour), repack.PackPublishSpec{})
	host.putLoose(bCovered, now.Add(-2*time.Hour))
	host.putLoose(bNewerLoose, now.Add(-5*time.Minute))
	host.putLoose(bUncovered, now.Add(-2*time.Hour))

	res, err := repack.PruneLoose(ctx, host, repack.PruneLooseOptions{
		RetireCoveredOnly: true,
	})
	if err != nil {
		t.Fatalf("PruneLoose(RetireCoveredOnly): %v", err)
	}
	if !res.Switched {
		t.Fatal("expected Switched=true when covered loose object is unlinked")
	}
	if _, ok := host.looseObjs[bCovered.ID()]; ok {
		t.Fatal("expected covered loose object with older/equal age to be retired")
	}
	if _, ok := host.looseObjs[bUncovered.ID()]; !ok {
		t.Fatal("uncovered loose object must not be retired")
	}

	rapid.Check(t, func(rt *rapid.T) {
		h := newMemPackHost(object.SHA1, now)
		nObjs := rapid.IntRange(2, 5).Draw(rt, "nObjs")
		objs := make([]object.Blob, nObjs)
		for i := range nObjs {
			objs[i] = mustBlob(fmt.Sprintf("ret-cov-%d", i))
		}
		// Add a superset pack and a subset candidate pack with random mtimes.
		superAge := now.Add(-time.Duration(rapid.IntRange(10, 120).Draw(rt, "superMin")) * time.Minute)
		candAge := now.Add(-time.Duration(rapid.IntRange(10, 120).Draw(rt, "candMin")) * time.Minute)
		allObjs := make([]object.Object, nObjs)
		for i := range nObjs {
			allObjs[i] = objs[i]
		}
		h.addPack(allObjs, superAge, repack.PackPublishSpec{})
		pCand := h.addPack(allObjs[:nObjs-1], candAge, repack.PackPublishSpec{
			Keep: rapid.Bool().Draw(rt, "candKeep"),
		})

		opts := repack.DefaultRemovalRoundOptions()
		opts.Retention = gc.RetentionRetainAll
		opts.Rewrite = repack.RewriteRetireCovered
		opts.RetirementCandidates = []string{pCand.Name}
		rRes, err := repack.RunRemovalRound(ctx, h, opts)
		if err != nil {
			rt.Fatalf("RewriteRetireCovered: %v", err)
		}
		if pCand.Keep && len(rRes.RetiredPacks) != 0 {
			rt.Fatalf(".keep candidate retired: %v", rRes.RetiredPacks)
		}
		if !pCand.Keep && len(rRes.RetiredPacks) != 1 {
			rt.Fatalf("covered non-keep candidate not retired: %v", rRes.RetiredPacks)
		}
		for _, b := range objs {
			if _, err := h.Reader().Object(ctx, b.ID()); err != nil {
				rt.Fatalf("object %s lost after RewriteRetireCovered: %v", b.ID(), err)
			}
		}
	})
}

func TestLatePinDuringRetirePackDefersWithoutRecordingRetired(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 7, 12, 0, 0, 0, time.UTC)

	// 1. Repack round defers a pack when RetirePack returns ErrPackPinned (concurrent
	// pin acquired between HasActivePins and RetirePack) without listing it in RetiredPacks.
	h := newMemPackHost(object.SHA1, now)
	b1 := mustBlob("late-pin-1")
	b2 := mustBlob("late-pin-2")
	hp1 := h.addPack([]object.Object{b1}, now.Add(-2*time.Hour), repack.PackPublishSpec{})
	h.addPack([]object.Object{b2}, now.Add(-time.Hour), repack.PackPublishSpec{})
	h.retirePinStems[hp1.Name] = true

	res, err := repack.Repack(ctx, h, repack.DefaultOptions())
	if err != nil {
		t.Fatalf("Repack with late pin on RetirePack: %v", err)
	}
	if slices.Contains(res.RetiredPacks, hp1.PackIdentifier()) {
		t.Fatalf("pinned pack %s must not appear in RetiredPacks: %v", hp1.PackIdentifier(), res.RetiredPacks)
	}
	if !slices.Contains(res.DeferredPacks, hp1.PackIdentifier()) {
		t.Fatalf("expected %s in DeferredPacks, got %v", hp1.PackIdentifier(), res.DeferredPacks)
	}
	// Once unpinned, a follow-up round retires hp1 synchronously.
	delete(h.retirePinStems, hp1.Name)
	followOpts := repack.DefaultRemovalRoundOptions()
	followOpts.Retention = gc.RetentionRetainAll
	followOpts.Rewrite = repack.RewriteNone
	res2, err := repack.RunRemovalRound(ctx, h, followOpts)
	if err != nil {
		t.Fatalf("follow-up round after late pin cleared: %v", err)
	}
	if !slices.Contains(res2.RetiredPacks, hp1.PackIdentifier()) {
		t.Fatalf("expected %s retired in follow-up round, got %v", hp1.PackIdentifier(), res2.RetiredPacks)
	}

	// 2. DeleteObjects refuses with ErrRemovalRefused when RetirePack returns ErrPackPinned.
	delHost := newMemPackHost(object.SHA1, now)
	bDel := mustBlob("late-pin-del")
	hpDel := delHost.addPack([]object.Object{bDel}, now.Add(-time.Hour), repack.PackPublishSpec{})
	delHost.retirePinStems[hpDel.Name] = true
	if err := repack.DeleteObjects(ctx, delHost, bDel.ID()); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("DeleteObjects with late pin on RetirePack = %v, want gc.ErrRemovalRefused", err)
	}
}
