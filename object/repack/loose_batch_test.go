package repack_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/repack"
	"pgregory.net/rapid"
)

func TestLooseIntoOneLooseBatchAndLoosenUnreachable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 9, 12, 0, 0, 0, time.UTC)

	// 1. RewriteLooseIntoOne packs uncovered reachable loose objects while leaving unreachable loose objects loose,
	// and KeepRedundant: true preserves the loose copies of packed objects.
	host1 := newMemPackHost(object.SHA1, now)
	b1 := mustBlob("loose-one-1")
	b2 := mustBlob("loose-one-2")
	bUnreach := mustBlob("loose-one-unreach")
	host1.putLoose(b1, now.Add(-2*time.Hour))
	host1.putLoose(b2, now.Add(-time.Hour))
	host1.putLoose(bUnreach, now.Add(-time.Hour))

	keepOpts := repack.DefaultRemovalRoundOptions()
	keepOpts.RootSources = []gc.RootSource{gc.StaticRoots(b1.ID(), b2.ID())}
	keepOpts.Retention = gc.RetentionRetainAll
	keepOpts.Rewrite = repack.RewriteLooseIntoOne
	keepOpts.KeepRedundant = true
	keepRes, err := repack.RunRemovalRound(ctx, host1, keepOpts)
	if err != nil || len(keepRes.WrittenPacks) != 1 || len(host1.looseObjs) != 3 {
		t.Fatalf("RewriteLooseIntoOne(KeepRedundant=true) = (%+v, %v), loose=%d", keepRes, err, len(host1.looseObjs))
	}

	retireOpts := keepOpts
	retireOpts.KeepRedundant = false
	retireRes, err := repack.RunRemovalRound(ctx, host1, retireOpts)
	if err != nil || len(host1.looseObjs) != 1 || !retireRes.Switched {
		t.Fatalf("RewriteLooseIntoOne(KeepRedundant=false) = (%+v, %v), loose=%d, want 1 unreachable remaining", retireRes, err, len(host1.looseObjs))
	}
	if _, ok := host1.looseObjs[bUnreach.ID()]; !ok {
		t.Fatal("expected unreachable loose object to remain loose under RewriteLooseIntoOne")
	}

	// 2. RewriteLoosenUnreachable writes unreachable packed objects >= LoosenCutoff as loose files
	// with preserved KeptAge while removing expired unreachable objects older than GracePeriod.
	loosenHost := newMemPackHost(object.SHA1, now)
	bRoot := mustBlob("loosen-root")
	bYoungUnreach := mustBlob("loosen-young-unreach")
	bOldExpired := mustBlob("loosen-old-expired")
	youngAge := now.Add(-15 * time.Minute)
	loosenHost.addPack([]object.Object{bRoot}, now.Add(-3*time.Hour), repack.PackPublishSpec{})
	loosenHost.addPack([]object.Object{bYoungUnreach}, youngAge, repack.PackPublishSpec{})
	loosenHost.addPack([]object.Object{bOldExpired}, now.Add(-3*time.Hour), repack.PackPublishSpec{})

	gcRes, err := repack.GC(ctx, loosenHost, repack.GCOptions{
		RootSources:       []gc.RootSource{gc.StaticRoots(bRoot.ID())},
		GracePeriod:       time.Hour,
		LoosenUnreachable: true,
		LoosenCutoff:      now.Add(-30 * time.Minute),
	})
	if err != nil {
		t.Fatalf("GC(LoosenUnreachable): %v", err)
	}
	if !slices.Equal(gcRes.LoosenedIDs, []object.ID{bYoungUnreach.ID()}) {
		t.Fatalf("LoosenedIDs = %v, want [%s]", gcRes.LoosenedIDs, bYoungUnreach.ID())
	}
	if !slices.Equal(gcRes.Removed, []object.ID{bOldExpired.ID()}) {
		t.Fatalf("Removed = %v, want [%s]", gcRes.Removed, bOldExpired.ID())
	}
	if gotAge, ok := loosenHost.looseAges[bYoungUnreach.ID()]; !ok || !gotAge.Equal(youngAge) {
		t.Fatalf("loosened object age = (%v, %v), want (%v, true)", gotAge, ok, youngAge)
	}

	// 3. RewritePackLooseUnreachable packs ONLY unreachable loose objects into a new pack without rewriting
	// existing packs or retiring reachable loose files (including when RootSources is empty vs non-empty).
	plHost := newMemPackHost(object.SHA1, now)
	bExistingPacked := mustBlob("pl-existing-pack")
	bReachLoose := mustBlob("pl-reach-loose")
	bUnreachLoose := mustBlob("pl-unreach-loose")
	existingPF := plHost.addPack([]object.Object{bExistingPacked}, now.Add(-2*time.Hour), repack.PackPublishSpec{})
	plHost.putLoose(bReachLoose, now.Add(-time.Hour))
	plHost.putLoose(bUnreachLoose, now.Add(-30*time.Minute))

	plOpts := repack.DefaultRemovalRoundOptions()
	plOpts.RootSources = []gc.RootSource{gc.StaticRoots(bReachLoose.ID())}
	plOpts.Retention = gc.RetentionRetainAll
	plOpts.Rewrite = repack.RewritePackLooseUnreachable
	plRes, err := repack.RunRemovalRound(ctx, plHost, plOpts)
	if err != nil {
		t.Fatalf("RewritePackLooseUnreachable: %v", err)
	}
	if len(plRes.RetiredPacks) != 0 || len(plRes.WrittenPacks) != 1 {
		t.Fatalf("RewritePackLooseUnreachable = %+v, want 0 retired packs and 1 written pack", plRes)
	}
	if !slices.ContainsFunc(plHost.Packs(), func(p repack.HostPack) bool { return p.Name == existingPF.Name }) {
		t.Fatalf("existing pack %s was unexpectedly retired", existingPF.Name)
	}
	if _, ok := plHost.looseObjs[bReachLoose.ID()]; !ok {
		t.Fatal("reachable loose object was unexpectedly retired by RewritePackLooseUnreachable")
	}
	if _, ok := plHost.looseObjs[bUnreachLoose.ID()]; ok {
		t.Fatal("unreachable loose object was not retired after RewritePackLooseUnreachable")
	}
	// With empty RootSources, bReachLoose is now unreachable and gets packed while existing packs stay untouched.
	plOptsEmpty := plOpts
	plOptsEmpty.RootSources = nil
	plEmptyRes, err := repack.RunRemovalRound(ctx, plHost, plOptsEmpty)
	if err != nil || len(plEmptyRes.RetiredPacks) != 0 || len(plEmptyRes.WrittenPacks) != 1 || len(plHost.looseObjs) != 0 {
		t.Fatalf("RewritePackLooseUnreachable(empty RootSources) = (%+v, %v), loose=%d", plEmptyRes, err, len(plHost.looseObjs))
	}
}

func TestRewriteLooseBatchProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 9, 14, 0, 0, 0, time.UTC)

	rapid.Check(t, func(rt *rapid.T) {
		host := newMemPackHost(object.SHA1, now)
		nLoose := rapid.IntRange(0, 6).Draw(rt, "nLoose")
		nAlreadyPacked := rapid.IntRange(0, 2).Draw(rt, "nAlreadyPacked")
		batchBound := rapid.IntRange(0, 5).Draw(rt, "batchBound")
		keepRedundant := rapid.Bool().Draw(rt, "keepRedundant")

		var allIDs []object.ID
		var packedObjs []object.Object
		for i := range nAlreadyPacked {
			b := mustBlob(fmt.Sprintf("lb-packed-%d", i))
			packedObjs = append(packedObjs, b)
			allIDs = append(allIDs, b.ID())
			host.putLoose(b, now.Add(-time.Hour))
		}
		if len(packedObjs) > 0 {
			host.addPack(packedObjs, now.Add(-time.Hour), repack.PackPublishSpec{})
		}
		for i := range nLoose {
			b := mustBlob(fmt.Sprintf("lb-unpacked-%d", i))
			allIDs = append(allIDs, b.ID())
			host.putLoose(b, now.Add(-time.Duration(i+1)*time.Minute))
		}

		opts := repack.DefaultRemovalRoundOptions()
		opts.Retention = gc.RetentionRetainAll
		opts.Rewrite = repack.RewriteLooseBatch
		opts.BatchBound = batchBound
		opts.KeepRedundant = keepRedundant

		res, err := repack.RunRemovalRound(ctx, host, opts)
		if err != nil {
			rt.Fatalf("RewriteLooseBatch: %v", err)
		}

		wantPackedFromLoose := nLoose
		if batchBound > 0 && batchBound < wantPackedFromLoose {
			wantPackedFromLoose = batchBound
		}
		if wantPackedFromLoose == 0 && len(res.WrittenPacks) != 0 {
			rt.Fatalf("expected 0 written packs when unpacked loose=0, got %v", res.WrittenPacks)
		}
		if wantPackedFromLoose > 0 && len(res.WrittenPacks) != 1 {
			rt.Fatalf("expected 1 written batch pack for %d loose objects, got %v", wantPackedFromLoose, res.WrittenPacks)
		}
		wantRemainingLoose := nAlreadyPacked + nLoose
		if !keepRedundant {
			wantRemainingLoose -= wantPackedFromLoose
		}
		if len(host.looseObjs) != wantRemainingLoose {
			rt.Fatalf("remaining loose = %d, want %d", len(host.looseObjs), wantRemainingLoose)
		}
		for _, id := range allIDs {
			if _, err := host.Reader().Object(ctx, id); err != nil {
				rt.Fatalf("object %s missing after RewriteLooseBatch: %v", id, err)
			}
		}
	})
}
