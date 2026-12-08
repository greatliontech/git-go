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
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/object/shallow"
	"pgregory.net/rapid"
)

func TestHostPackIdentifiersEntryAgeAndLookup(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	nilIdx := repack.HostPack{Name: "pack-alpha", ModTime: base}
	if got := nilIdx.PackIdentifier(); got != "pack-alpha" {
		t.Fatalf("PackIdentifier fallback = %q, want pack-alpha", got)
	}
	if got := nilIdx.IndexIdentifier(); got != "pack-alpha" {
		t.Fatalf("IndexIdentifier fallback = %q, want pack-alpha", got)
	}
	if _, _, ok := nilIdx.Lookup(object.ID{}); ok {
		t.Fatal("expected nil Index Lookup to report false")
	}

	b1 := mustBlob("one")
	b2 := mustBlob("two")
	idx := buildMemPackIndex(object.SHA1, "pack-beta", []object.ID{b1.ID(), b2.ID()})
	if len(idx.Entries) != 0 || idx.Count() != 2 {
		t.Fatalf("expected OpenIndexView flat index with Count()=2 and len(Entries)=0, got Count=%d len=%d", idx.Count(), len(idx.Entries))
	}
	hp := repack.HostPack{
		Name:    "pack-beta",
		ID:      "pack-beta.pack",
		IdxID:   "pack-beta.idx",
		ModTime: base,
		Index:   idx,
		Mtimes:  []uint32{1000, 2000},
	}
	if got := hp.PackIdentifier(); got != "pack-beta.pack" {
		t.Fatalf("PackIdentifier = %q, want pack-beta.pack", got)
	}
	if got := hp.IndexIdentifier(); got != "pack-beta.idx" {
		t.Fatalf("IndexIdentifier = %q, want pack-beta.idx", got)
	}
	pos, entry, ok := hp.Lookup(b1.ID())
	if !ok || entry.ID != b1.ID() {
		t.Fatalf("Lookup(b1) = (%d, %v, %v), want found", pos, entry, ok)
	}
	if got, want := hp.EntryAge(int(pos)), time.Unix(int64(hp.Mtimes[pos]), 0).UTC(); !got.Equal(want) {
		t.Fatalf("EntryAge(%d) = %v, want %v", pos, got, want)
	}
	if got := hp.EntryAge(-1); !got.Equal(base) {
		t.Fatalf("EntryAge(-1) = %v, want %v", got, base)
	}
	if got := hp.EntryAge(len(hp.Mtimes)); !got.Equal(base) {
		t.Fatalf("EntryAge(out-of-bounds) = %v, want %v", got, base)
	}
}

func TestPackOnlyHostWithoutLoosePinOrBumpCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	host := newPackOnlyHost(object.SHA1, now)

	var asPackHost repack.PackHost = host
	if asPackHost.MIDX() != nil {
		t.Fatal("expected packOnlyHost.MIDX() == nil")
	}
	if _, ok := asPackHost.(repack.LooseHost); ok {
		t.Fatal("packOnlyHost must not implement LooseHost")
	}
	if _, ok := asPackHost.(repack.PinDeferrer); ok {
		t.Fatal("packOnlyHost must not implement PinDeferrer")
	}
	if _, ok := asPackHost.(repack.ModTimeBumper); ok {
		t.Fatal("packOnlyHost must not implement ModTimeBumper")
	}
	if _, ok := asPackHost.(repack.PackExporter); ok {
		t.Fatal("packOnlyHost must not implement PackExporter")
	}
	if _, ok := asPackHost.(repack.AlternatesSource); ok {
		t.Fatal("packOnlyHost must not implement AlternatesSource")
	}
	if _, ok := asPackHost.(shallow.Source); ok {
		t.Fatal("packOnlyHost must not implement shallow.Source")
	}
	if _, ok := asPackHost.(repack.PromisorHost); ok {
		t.Fatal("packOnlyHost must not implement PromisorHost")
	}
	if _, ok := asPackHost.(repack.DurabilitySyncer); ok {
		t.Fatal("packOnlyHost must not implement DurabilitySyncer")
	}
	if _, ok := asPackHost.(repack.InfoPacksSyncer); ok {
		t.Fatal("packOnlyHost must not implement InfoPacksSyncer")
	}
	if _, ok := asPackHost.(repack.StaleArtifactReclaimer); ok {
		t.Fatal("packOnlyHost must not implement StaleArtifactReclaimer")
	}

	b1 := mustBlob("pack-only-1")
	b2 := mustBlob("pack-only-2")
	b3 := mustBlob("pack-only-3")
	host.inner.addPack([]object.Object{b1}, now.Add(-3*time.Hour), repack.PackPublishSpec{})
	host.inner.addPack([]object.Object{b2, b3}, now.Add(-2*time.Hour), repack.PackPublishSpec{})

	// 1. Repack compacts packs on a pure PackHost without LooseHost/PinDeferrer/ModTimeBumper.
	repRes, err := repack.Repack(ctx, host, repack.DefaultOptions())
	if err != nil || len(repRes.WrittenPacks) != 1 || len(repRes.RetiredPacks) != 2 || len(host.Packs()) != 1 {
		t.Fatalf("Repack on packOnlyHost = (%+v, %v), active=%d", repRes, err, len(host.Packs()))
	}

	// 2. DeleteObjects rewrites surviving pack objects and removes target on PackHost.
	if err := repack.DeleteObjects(ctx, host, b3.ID()); err != nil {
		t.Fatalf("DeleteObjects on packOnlyHost: %v", err)
	}
	if _, err := host.Reader().Object(ctx, b3.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("deleted object b3 lookup = %v, want ErrNotFound", err)
	}
	for _, keepID := range []object.ID{b1.ID(), b2.ID()} {
		if _, err := host.Reader().Object(ctx, keepID); err != nil {
			t.Fatalf("surviving object %s missing after DeleteObjects: %v", keepID, err)
		}
	}

	// 3. GC removes expired unreachable packed objects on PackHost.
	bExpired := mustBlob("pack-only-expired")
	host.inner.addPack([]object.Object{bExpired}, now.Add(-4*time.Hour), repack.PackPublishSpec{})
	gcRes, err := repack.GC(ctx, host, repack.GCOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(b1.ID(), b2.ID())},
		GracePeriod: time.Hour,
	})
	if err != nil || !slices.Equal(gcRes.Removed, []object.ID{bExpired.ID()}) {
		t.Fatalf("GC on packOnlyHost = (%+v, %v), want Removed=[%s]", gcRes, err, bExpired.ID())
	}

	// 4. RewriteLoosenUnreachable fails with CapabilityUnavailableError{Capability: "LooseHost"}
	// when unreachable objects qualify for loosening on a host without LooseHost, leaving packs intact.
	bToLoosen := mustBlob("pack-only-needs-loosen")
	pLoosen := host.inner.addPack([]object.Object{bToLoosen}, now.Add(-10*time.Minute), repack.PackPublishSpec{})
	rOpts := repack.DefaultRemovalRoundOptions()
	rOpts.RootSources = []gc.RootSource{gc.StaticRoots(b1.ID(), b2.ID())}
	rOpts.Retention = gc.RetentionRemoveRemovable
	rOpts.Rewrite = repack.RewriteLoosenUnreachable
	rOpts.GracePeriod = time.Hour
	_, loosenErr := repack.RunRemovalRound(ctx, host, rOpts)
	var capErr *object.CapabilityUnavailableError
	if !errors.Is(loosenErr, object.ErrCapabilityUnavailable) || !errors.As(loosenErr, &capErr) || capErr.Capability != "LooseHost" {
		t.Fatalf("RewriteLoosenUnreachable on packOnlyHost = %v, want CapabilityUnavailableError{Capability: LooseHost}", loosenErr)
	}
	if _, err := host.Reader().Object(ctx, bToLoosen.ID()); err != nil {
		t.Fatalf("bToLoosen should remain readable after refused loosening: %v", err)
	}
	_, _ = host.RetirePack(ctx, pLoosen.Name)

	// 5. RewriteRetireCovered on PackHost without ModTimeBumper never assumes BumpPackModTime:
	// an older covering pack does NOT cover a newer candidate pack, whereas an equal/newer covering pack DOES.
	covHost := newPackOnlyHost(object.SHA1, now)
	pOlderCover := covHost.inner.addPack([]object.Object{b1}, now.Add(-3*time.Hour), repack.PackPublishSpec{})
	pNewerCand := covHost.inner.addPack([]object.Object{b1}, now.Add(-time.Hour), repack.PackPublishSpec{})
	retOpts := repack.DefaultRemovalRoundOptions()
	retOpts.Retention = gc.RetentionRetainAll
	retOpts.Rewrite = repack.RewriteRetireCovered
	retOpts.RetirementCandidates = []string{pNewerCand.Name}
	noRetRes, err := repack.RunRemovalRound(ctx, covHost, retOpts)
	if err != nil || len(noRetRes.RetiredPacks) != 0 {
		t.Fatalf("RewriteRetireCovered without ModTimeBumper retired %v (err=%v), want 0 retired when cover is older", noRetRes.RetiredPacks, err)
	}
	// Retiring the older pack when covered by the newer pack succeeds without needing ModTimeBumper.
	retOpts.RetirementCandidates = []string{pOlderCover.Name}
	okRetRes, err := repack.RunRemovalRound(ctx, covHost, retOpts)
	if err != nil || !slices.Equal(okRetRes.RetiredPacks, []string{pOlderCover.PackIdentifier()}) {
		t.Fatalf("RewriteRetireCovered older candidate = (%+v, %v), want [%s]", okRetRes, err, pOlderCover.PackIdentifier())
	}

	// 6. PackHost without LooseHost refuses PruneLoose, Repack(IncludeLoose=true), and all loose-requiring
	// RewriteSelections upfront with CapabilityUnavailableError{Capability: "LooseHost"} (even on cancelled ctx!).
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	assertCapUnavail := func(label string, err error, wantCap string) {
		t.Helper()
		var capErr *object.CapabilityUnavailableError
		if !errors.Is(err, object.ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != wantCap {
			t.Fatalf("%s = %v, want CapabilityUnavailableError{Capability: %q}", label, err, wantCap)
		}
	}
	_, err = repack.PruneLoose(cancelledCtx, covHost, repack.PruneLooseOptions{})
	assertCapUnavail("PruneLoose(no LooseHost)", err, "LooseHost")
	_, err = repack.PruneLoose(cancelledCtx, covHost, repack.PruneLooseOptions{RetireCoveredOnly: true})
	assertCapUnavail("PruneLoose(RetireCoveredOnly, no LooseHost)", err, "LooseHost")
	_, err = repack.Repack(cancelledCtx, covHost, repack.Options{IncludeLoose: true})
	assertCapUnavail("Repack(IncludeLoose=true, no LooseHost)", err, "LooseHost")
	for _, rw := range []repack.RewriteSelection{
		repack.RewriteLooseIntoOne,
		repack.RewriteLooseBatch,
		repack.RewriteLoosenUnreachable,
		repack.RewritePackLooseUnreachable,
	} {
		_, err = repack.RunRemovalRound(cancelledCtx, covHost, repack.RemovalRoundOptions{
			Retention: gc.RetentionRetainAll,
			Rewrite:   rw,
		})
		assertCapUnavail(rw.String(), err, "LooseHost")
	}
	_, err = repack.RunRemovalRound(cancelledCtx, covHost, repack.RemovalRoundOptions{
		Retention:         gc.RetentionRetainAll,
		Rewrite:           repack.RewriteFilterOut,
		UnderlyingRewrite: repack.RewriteLooseIntoOne,
		Filter:            func(object.ID, object.Kind, uint64) bool { return true },
	})
	assertCapUnavail("RewriteFilterOut+RewriteLooseIntoOne", err, "LooseHost")

	// 7. PackHost with MIDX() == nil refuses WriteMIDX, RewriteMIDXBatch, ExpireMIDX, and RepackMIDXBatch
	// upfront with CapabilityUnavailableError{Capability: "MIDXHost"}.
	_, err = repack.RunRemovalRound(cancelledCtx, covHost, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		WriteMIDX: true,
	})
	assertCapUnavail("RunRemovalRound(WriteMIDX=true, nil MIDX)", err, "MIDXHost")
	_, err = repack.RunRemovalRound(cancelledCtx, covHost, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteMIDXBatch,
	})
	assertCapUnavail("RunRemovalRound(RewriteMIDXBatch, nil MIDX)", err, "MIDXHost")
	_, err = repack.ExpireMIDX(cancelledCtx, covHost, repack.RemovalRoundOptions{})
	assertCapUnavail("ExpireMIDX(nil MIDX)", err, "MIDXHost")
	_, err = repack.MIDXBatch(cancelledCtx, covHost, 1<<20, repack.RemovalRoundOptions{})
	assertCapUnavail("MIDXBatch(nil MIDX)", err, "MIDXHost")
}

func TestMinimalPackHostWithoutOptionalFilesystemCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	minHost := newMinimalPackHost(object.SHA1, now)

	bKeep := mustBlob("min-keep")
	bDrop := mustBlob("min-drop")
	minHost.inner.putLoose(bKeep, now.Add(-2*time.Hour))
	minHost.inner.putLoose(bDrop, now.Add(-2*time.Hour))

	pruneRes, err := repack.PruneLoose(ctx, minHost, repack.PruneLooseOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(bKeep.ID())},
		GracePeriod: time.Minute,
	})
	if err != nil || !slices.Equal(pruneRes.Removed, []object.ID{bDrop.ID()}) {
		t.Fatalf("PruneLoose on minimalPackHost = (%+v, %v), want Removed=[%s]", pruneRes, err, bDrop.ID())
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		opts repack.RemovalRoundOptions
	}{
		{
			name: "FilterToPrefix",
			opts: repack.RemovalRoundOptions{
				Retention:         gc.RetentionRetainAll,
				Rewrite:           repack.RewriteFilterOut,
				UnderlyingRewrite: repack.RewriteAllIntoOne,
				Filter:            func(object.ID, object.Kind, uint64) bool { return false },
				FilterToPrefix:    "export/filtered",
			},
		},
		{
			name: "ExpireToPrefix",
			opts: repack.RemovalRoundOptions{
				Retention:      gc.RetentionRemoveRemovable,
				ExpireToPrefix: "export/expired",
			},
		},
	} {
		_, expErr := repack.RunRemovalRound(cancelledCtx, minHost, tc.opts)
		var capErr *object.CapabilityUnavailableError
		if !errors.Is(expErr, object.ErrCapabilityUnavailable) || !errors.As(expErr, &capErr) || capErr.Capability != "PackExporter" {
			t.Fatalf("%s on minimalPackHost = %v, want CapabilityUnavailableError{Capability: PackExporter}", tc.name, expErr)
		}
	}

	_, evErr := repack.EvictPromisorOnHost(ctx, minHost, repack.EvictPromisorOptions{
		PromisorIdentities: []string{"origin"},
		BlobSizeLimit:      8,
	})
	if !errors.Is(evErr, repack.ErrNotPromisorStore) {
		t.Fatalf("EvictPromisorOnHost on minimalPackHost = %v, want ErrNotPromisorStore", evErr)
	}
}

func TestMemPackHostAndPackOnlyHostProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	host := newMemPackHost(object.SHA1, now)

	if host.MaintenanceHeldInContext(ctx) {
		t.Fatal("expected maintenance lock not held outside HoldMaintenance")
	}
	if err := host.HoldMaintenance(ctx, gc.LockExclusive, time.Second, func(holdCtx context.Context, hold gc.MaintenanceHold) error {
		if !host.MaintenanceHeldInContext(holdCtx) {
			t.Fatal("expected MaintenanceHeldInContext inside HoldMaintenance")
		}
		if err := gc.ValidateMaintenanceHold(hold, host.Owner()); err != nil {
			t.Fatalf("ValidateMaintenanceHold: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("HoldMaintenance: %v", err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		pHost := newPackOnlyHost(object.SHA1, now)
		nPacks := rapid.IntRange(1, 4).Draw(rt, "nPacks")
		var allBlobs []object.Blob
		for p := range nPacks {
			b := mustBlob(fmt.Sprintf("poh-%d", p))
			allBlobs = append(allBlobs, b)
			pHost.inner.addPack([]object.Object{b}, now.Add(-time.Duration(p+1)*time.Hour), repack.PackPublishSpec{})
		}
		if _, err := repack.Repack(ctx, pHost, repack.DefaultOptions()); err != nil {
			rt.Fatalf("Repack on packOnlyHost: %v", err)
		}
		dropIdx := rapid.IntRange(0, len(allBlobs)-1).Draw(rt, "dropIdx")
		if err := repack.DeleteObjects(ctx, pHost, allBlobs[dropIdx].ID()); err != nil {
			rt.Fatalf("DeleteObjects on packOnlyHost: %v", err)
		}
		for i, b := range allBlobs {
			_, err := pHost.Reader().Object(ctx, b.ID())
			if i == dropIdx && !errors.Is(err, object.ErrNotFound) {
				rt.Fatalf("dropped blob %d lookup = %v, want ErrNotFound", i, err)
			}
			if i != dropIdx && err != nil {
				rt.Fatalf("kept blob %d lookup = %v, want nil", i, err)
			}
		}
	})
}
