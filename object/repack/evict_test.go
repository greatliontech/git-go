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

func TestEvictPromisorOnHostRefNamesProtectionsAndDefaultWriteOpts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 6, 12, 0, 0, 0, time.UTC)
	dw := pack.DefaultWriteOptions()

	// 1. Precious repository refuses EvictPromisorOnHost ahead of option checks.
	precHost := newMemPackHost(object.SHA1, now)
	precHost.precious = true
	if _, err := repack.EvictPromisorOnHost(ctx, precHost, repack.EvictPromisorOptions{}); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("precious EvictPromisorOnHost = %v, want ErrRemovalRefused", err)
	}

	// 2. Default EvictedRefName == "" preserves existing PromisorRefs without synthesizing refs/promisor/evicted,
	// removes duplicate loose copies of evicted blobs, and forwards DefaultRemovalRoundOptions pack-write fields.
	defaultHost := newMemPackHost(object.SHA1, now)
	defaultHost.promisorConfigured = true
	bKeepSmall := mustBlob("keep")
	bEvictBig := mustBlob("evict-this-large-promisor-blob")
	existingRef := promisor.Ref{ID: bKeepSmall.ID(), RefName: "refs/heads/main"}
	defaultHost.addPack([]object.Object{bKeepSmall, bEvictBig}, now.Add(-time.Hour), repack.PackPublishSpec{
		Promisor:     true,
		PromisorRefs: []promisor.Ref{existingRef},
	})
	defaultHost.putLoose(bEvictBig, now.Add(-time.Hour))

	defRes, err := repack.EvictPromisorOnHost(ctx, defaultHost, repack.EvictPromisorOptions{
		BlobSizeLimit: 8,
	})
	if err != nil {
		t.Fatalf("default EvictPromisorOnHost: %v", err)
	}
	if !slices.Equal(defRes.Evicted, []object.ID{bEvictBig.ID()}) {
		t.Fatalf("default Evicted = %v, want [%v]", defRes.Evicted, bEvictBig.ID())
	}
	if _, stillLoose := defaultHost.looseObjs[bEvictBig.ID()]; stillLoose {
		t.Fatal("expected duplicate loose copy of evicted blob to be deleted")
	}
	if len(defaultHost.publishedSpecs) != 1 || !slices.Equal(defaultHost.publishedSpecs[0].PromisorRefs, []promisor.Ref{existingRef}) {
		t.Fatalf("default PromisorRefs = %+v, want [%v]", defaultHost.publishedSpecs, existingRef)
	}
	if len(defaultHost.publishedWriteOpts) != 1 || defaultHost.publishedWriteOpts[0].Window != dw.Window || defaultHost.publishedWriteOpts[0].CompressionLevel != dw.CompressionLevel {
		t.Fatalf("EvictPromisorOnHost pack write opts = %+v, want default %+v", defaultHost.publishedWriteOpts, dw)
	}

	// 3. Zero initial PromisorRefs + default EvictedRefName == "" yields empty PromisorRefs on anchor pack.
	emptyRefHost := newMemPackHost(object.SHA1, now)
	emptyRefHost.promisorConfigured = true
	emptyRefHost.addPack([]object.Object{bEvictBig}, now.Add(-time.Hour), repack.PackPublishSpec{Promisor: true})
	if _, err := repack.EvictPromisorOnHost(ctx, emptyRefHost, repack.EvictPromisorOptions{
		BlobSizeLimit: 8,
	}); err != nil {
		t.Fatalf("empty-ref EvictPromisorOnHost: %v", err)
	}
	if len(emptyRefHost.publishedSpecs) != 1 || len(emptyRefHost.publishedSpecs[0].PromisorRefs) != 0 {
		t.Fatalf("expected empty PromisorRefs when EvictedRefName is unset and inputs had none, got %v", emptyRefHost.publishedSpecs)
	}

	// 4. Explicit opt-in EvictedRefName records each evicted ID and unions with existing PromisorRefs.
	optInHost := newMemPackHost(object.SHA1, now)
	optInHost.promisorConfigured = true
	optInHost.addPack([]object.Object{bKeepSmall, bEvictBig}, now.Add(-time.Hour), repack.PackPublishSpec{
		Promisor:     true,
		PromisorRefs: []promisor.Ref{existingRef},
	})
	optRes, err := repack.EvictPromisorOnHost(ctx, optInHost, repack.EvictPromisorOptions{
		BlobSizeLimit:  8,
		EvictedRefName: "refs/promisor/evicted",
	})
	if err != nil {
		t.Fatalf("opt-in EvictPromisorOnHost: %v", err)
	}
	if !slices.Equal(optRes.Evicted, []object.ID{bEvictBig.ID()}) {
		t.Fatalf("opt-in Evicted = %v, want [%v]", optRes.Evicted, bEvictBig.ID())
	}
	wantRefs := promisor.UnionRefs(
		[]promisor.Ref{existingRef},
		[]promisor.Ref{{ID: bEvictBig.ID(), RefName: "refs/promisor/evicted"}},
	)
	if got := optInHost.publishedSpecs[0].PromisorRefs; !slices.Equal(got, wantRefs) {
		t.Fatalf("opt-in PromisorRefs = %v, want %v", got, wantRefs)
	}
	promisedAfter, err := optInHost.PromisedIDMap(ctx)
	if err != nil {
		t.Fatalf("PromisedIDMap: %v", err)
	}
	if _, ok := promisedAfter[bEvictBig.ID()]; !ok {
		t.Fatalf("expected evicted blob %v to remain promised via opt-in EvictedRefName", bEvictBig.ID())
	}

	// 5. Pinned promisor pack protects candidate blob from immediate eviction and defers the pack.
	pinHost := newMemPackHost(object.SHA1, now)
	pinHost.promisorConfigured = true
	hpPin := pinHost.addPack([]object.Object{bEvictBig}, now.Add(-time.Hour), repack.PackPublishSpec{Promisor: true})
	pinHost.pinnedStems[hpPin.Name] = true
	pinRes, err := repack.EvictPromisorOnHost(ctx, pinHost, repack.EvictPromisorOptions{
		BlobSizeLimit: 8,
	})
	if err != nil {
		t.Fatalf("pinned EvictPromisorOnHost: %v", err)
	}
	if len(pinRes.Evicted) != 0 || !slices.Equal(pinRes.Protected, []object.ID{bEvictBig.ID()}) || !slices.Contains(pinRes.DeferredPacks, hpPin.PackIdentifier()) {
		t.Fatalf("pinned EvictPromisorOnHost = %+v, want 0 evicted, bEvictBig protected, hpPin deferred", pinRes)
	}
}

func TestPromisorEvictionBoundaryProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 6, 15, 0, 0, 0, time.UTC)

	rapid.Check(t, func(rt *rapid.T) {
		host := newMemPackHost(object.SHA1, now)
		host.promisorConfigured = true

		limit := rapid.Int64Range(8, 24).Draw(rt, "limit")
		nBlobs := rapid.IntRange(1, 5).Draw(rt, "nBlobs")
		type item struct {
			id       object.ID
			size     int
			promisor bool
			keepPack bool
			isTree   bool
		}
		var items []item

		// Non-blob promisor tree must never be evicted by BlobSizeLimit.
		treeTarget := mustBlob("t")
		promTree := mustTree("entry-with-long-name-over-limit.txt", treeTarget)
		host.addPack([]object.Object{promTree}, now.Add(-time.Hour), repack.PackPublishSpec{Promisor: true})
		items = append(items, item{id: promTree.ID(), promisor: true, isTree: true})

		for i := range nBlobs {
			sz := rapid.IntRange(2, 32).Draw(rt, fmt.Sprintf("sz-%d", i))
			prom := rapid.Bool().Draw(rt, fmt.Sprintf("prom-%d", i))
			keep := rapid.Bool().Draw(rt, fmt.Sprintf("keep-%d", i))
			payload := fmt.Sprintf("%0*d-%d", sz, i, sz)[:sz]
			b := mustBlob(payload)
			host.addPack([]object.Object{b}, now.Add(-time.Hour), repack.PackPublishSpec{
				Promisor: prom,
				Keep:     keep,
			})
			items = append(items, item{id: b.ID(), size: sz, promisor: prom, keepPack: keep})
		}

		res, err := repack.EvictPromisorOnHost(ctx, host, repack.EvictPromisorOptions{
			BlobSizeLimit:  limit,
			EvictedRefName: "refs/promisor/evicted",
		})
		if err != nil {
			rt.Fatalf("EvictPromisorOnHost: %v", err)
		}

		for _, it := range items {
			shouldEvict := it.promisor && !it.isTree && !it.keepPack && int64(it.size) >= limit
			gotEvicted := slices.Contains(res.Evicted, it.id)
			if gotEvicted != shouldEvict {
				rt.Fatalf("item %+v evicted=%v, want %v (limit=%d)", it, gotEvicted, shouldEvict, limit)
			}
			_, readErr := host.Reader().Object(ctx, it.id)
			if shouldEvict && !errors.Is(readErr, object.ErrNotFound) {
				rt.Fatalf("evicted item %+v still readable: %v", it, readErr)
			}
			if !shouldEvict && readErr != nil {
				rt.Fatalf("retained item %+v unreadable: %v", it, readErr)
			}
		}
	})
}
