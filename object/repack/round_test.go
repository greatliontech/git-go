package repack_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"pgregory.net/rapid"
)

func TestRunRemovalRoundOpeningPrecedenceAndGuards(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// 1. Precious repository refuses ahead of invalid options and cancelled context.
	precHost := newMemPackHost(object.SHA1, now)
	precHost.precious = true
	_, err := repack.RunRemovalRound(cancelledCtx, precHost, repack.RemovalRoundOptions{Rewrite: repack.RewriteSelection(99)})
	if !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("precious precedence err = %v, want ErrRemovalRefused", err)
	}

	// 2. Invalid rewrite precedes cancelled context.
	host := newMemPackHost(object.SHA1, now)
	_, err = repack.RunRemovalRound(cancelledCtx, host, repack.RemovalRoundOptions{Rewrite: repack.RewriteSelection(99)})
	if !errors.Is(err, repack.ErrInvalidRewriteSelection) {
		t.Fatalf("invalid rewrite precedence err = %v, want ErrInvalidRewriteSelection", err)
	}

	// 3. Invalid EvictedRefName precedes cancelled context.
	_, err = repack.RunRemovalRound(cancelledCtx, host, repack.RemovalRoundOptions{EvictedRefName: "bad ref"})
	var optErr *gc.InvalidOptionsError
	if !errors.As(err, &optErr) || optErr.Option != "EvictedRefName" {
		t.Fatalf("invalid EvictedRefName precedence err = %v, want *InvalidOptionsError{Option: EvictedRefName}", err)
	}

	// 4. WriteBitmap + WriteMIDX without BitmapGenerator fails with ErrCapabilityUnavailable.
	_, err = repack.RunRemovalRound(cancelledCtx, host, repack.RemovalRoundOptions{WriteMIDX: true, WriteBitmap: true})
	if !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("missing BitmapGenerator precedence err = %v, want ErrCapabilityUnavailable", err)
	}

	// 5. Missing PackExporter with FilterToPrefix / ExpireToPrefix fails ahead of cancelled context.
	minHost := newMinimalPackHost(object.SHA1, now)
	_, err = repack.RunRemovalRound(cancelledCtx, minHost, repack.RemovalRoundOptions{ExpireToPrefix: "expired/out"})
	var capErr *object.CapabilityUnavailableError
	if !errors.Is(err, object.ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != "PackExporter" {
		t.Fatalf("missing PackExporter precedence err = %v, want CapabilityUnavailableError{Capability: PackExporter}", err)
	}

	// 6. Valid options on cancelled context return context.Canceled.
	_, err = repack.RunRemovalRound(cancelledCtx, host, repack.DefaultRemovalRoundOptions())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context err = %v, want context.Canceled", err)
	}
}

func TestRunRemovalRoundHasWithAlternatesPropagatesStorageFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 4, 15, 0, 0, 0, time.UTC)

	childBlob := mustBlob("external-child-blob")
	rootTree := mustTree("child.txt", childBlob)

	// 1. AlternatesSource.AlternateReaders I/O failure aborts RunRemovalRound rather than misclassifying as AbsentEdge.
	hostAltErr := newMemPackHost(object.SHA1, now)
	hostAltErr.putLoose(rootTree, now.Add(-2*time.Hour))
	hostAltErr.alternateReadersF = func(context.Context) ([]object.Reader, error) {
		return nil, &object.StorageFailureError{Location: "alt-dir", Cause: errors.New("disk read error")}
	}
	opts1 := repack.DefaultRemovalRoundOptions()
	opts1.RootSources = []gc.RootSource{gc.StaticRoots(rootTree.ID())}
	opts1.Retention = gc.RetentionRemoveRemovable
	opts1.GracePeriod = time.Minute
	res1, err := repack.RunRemovalRound(ctx, hostAltErr, opts1)
	if !errors.Is(err, object.ErrStorageFailure) || len(res1.AbsentEdges) != 0 {
		t.Fatalf("AlternateReaders storage failure = (AbsentEdges=%v, err=%v), want ErrStorageFailure and 0 AbsentEdges", res1.AbsentEdges, err)
	}

	// 2. opts.Alternates Checker.Has I/O failure aborts RunRemovalRound.
	checkerErrHost := newMinimalPackHost(object.SHA1, now)
	checkerErrHost.inner.putLoose(rootTree, now.Add(-2*time.Hour))
	opts2 := opts1
	opts2.Alternates = []object.Reader{
		failingAltChecker{
			format: object.SHA1,
			hasErr: &object.StorageFailureError{Location: "alt-checker", Cause: errors.New("checker I/O")},
		},
	}
	res2, err := repack.RunRemovalRound(ctx, checkerErrHost, opts2)
	if !errors.Is(err, object.ErrStorageFailure) || len(res2.AbsentEdges) != 0 {
		t.Fatalf("opts.Alternates Checker.Has storage failure = (AbsentEdges=%v, err=%v), want ErrStorageFailure and 0 AbsentEdges", res2.AbsentEdges, err)
	}

	// 3. opts.Alternates Reader.Object (without Checker) I/O failure aborts RunRemovalRound.
	readerErrHost := newMinimalPackHost(object.SHA1, now)
	readerErrHost.inner.putLoose(rootTree, now.Add(-2*time.Hour))
	opts3 := opts1
	opts3.Alternates = []object.Reader{
		failingAltReaderOnly{
			format: object.SHA1,
			objErr: &object.StorageFailureError{Location: "alt-reader", Cause: errors.New("reader I/O")},
		},
	}
	res3, err := repack.RunRemovalRound(ctx, readerErrHost, opts3)
	if !errors.Is(err, object.ErrStorageFailure) || len(res3.AbsentEdges) != 0 {
		t.Fatalf("opts.Alternates Reader.Object storage failure = (AbsentEdges=%v, err=%v), want ErrStorageFailure and 0 AbsentEdges", res3.AbsentEdges, err)
	}

	// 4. ErrNotFound / ErrPromised from alternates remain non-fatal and record an AbsentEdge as expected.
	missingHost := newMinimalPackHost(object.SHA1, now)
	missingHost.inner.putLoose(rootTree, now.Add(-2*time.Hour))
	opts4 := opts1
	opts4.Alternates = []object.Reader{
		failingAltChecker{format: object.SHA1, hasErr: &object.MissingObjectError{ID: childBlob.ID()}},
		failingAltReaderOnly{format: object.SHA1, objErr: &promisor.PromisedError{ID: childBlob.ID(), Reason: "promised"}},
	}
	res4, err := repack.RunRemovalRound(ctx, missingHost, opts4)
	if err != nil {
		t.Fatalf("NotFound/Promised in alternates should not abort round: %v", err)
	}
	wantEdge := []gc.AbsentEdge{{From: rootTree.ID(), Target: childBlob.ID()}}
	if !slices.Equal(res4.AbsentEdges, wantEdge) {
		t.Fatalf("AbsentEdges = %v, want %v", res4.AbsentEdges, wantEdge)
	}
}

func TestRunRemovalRoundRewriteStrategiesAndArtifacts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 5, 12, 0, 0, 0, time.UTC)

	// Geometric repack + stale temporary/orphan cleanup.
	host := newMemPackHost(object.SHA1, now)
	b1 := mustBlob("g1")
	b2 := mustBlob("g2")
	b3 := mustBlob("g3")
	b4 := mustBlob("g4")
	host.addPack([]object.Object{b1, b2}, now.Add(-3*time.Hour), repack.PackPublishSpec{})
	host.addPack([]object.Object{b3, b4}, now.Add(-2*time.Hour), repack.PackPublishSpec{})
	host.tempArtifacts["tmp_pack_old"] = now.Add(-2 * time.Hour)
	host.tempArtifacts["tmp_pack_young"] = now
	host.orphanArtifacts["pack-orphan.idx"] = now.Add(-2 * time.Hour)

	geoOpts := repack.DefaultRemovalRoundOptions()
	geoOpts.Retention = gc.RetentionRetainAll
	geoOpts.Rewrite = repack.RewriteGeometric
	geoOpts.GeometricFactor = 2
	geoOpts.GracePeriod = time.Minute
	geoOpts.WriteMIDX = true
	geoRes, err := repack.RunRemovalRound(ctx, host, geoOpts)
	if err != nil {
		t.Fatalf("geometric round: %v", err)
	}
	if len(geoRes.WrittenPacks) != 1 || len(geoRes.RetiredPacks) != 2 {
		t.Fatalf("geometric packs written=%v retired=%v", geoRes.WrittenPacks, geoRes.RetiredPacks)
	}
	if !slices.Equal(geoRes.ReclaimedTemporaries, []string{"tmp_pack_old"}) {
		t.Fatalf("ReclaimedTemporaries = %v, want [tmp_pack_old]", geoRes.ReclaimedTemporaries)
	}
	if !slices.Equal(geoRes.ReclaimedOrphans, []string{"pack-orphan.idx"}) {
		t.Fatalf("ReclaimedOrphans = %v, want [pack-orphan.idx]", geoRes.ReclaimedOrphans)
	}
	if geoRes.MIDXResult == nil || !geoRes.MIDXResult.Checksum.IsSet() || geoRes.MIDXResult.ObjectCount != 4 || len(geoRes.MIDXResult.WrittenPaths) == 0 {
		t.Fatalf("geoRes.MIDXResult = %+v, want non-nil with Checksum set, ObjectCount=4, and WrittenPaths", geoRes.MIDXResult)
	}

	// Separate cruft pack + ExpireToPrefix export.
	cruftHost := newMemPackHost(object.SHA1, now)
	bRoot := mustBlob("root")
	bYoungCruft := mustBlob("young-cruft")
	bOldDrop := mustBlob("old-drop")
	cruftHost.putLoose(bRoot, now.Add(-4*time.Hour))
	cruftHost.putLoose(bYoungCruft, now.Add(-5*time.Minute))
	cruftHost.putLoose(bOldDrop, now.Add(-4*time.Hour))

	cruftOpts := repack.DefaultRemovalRoundOptions()
	cruftOpts.RootSources = []gc.RootSource{gc.StaticRoots(bRoot.ID())}
	cruftOpts.Retention = gc.RetentionRemoveRemovable
	cruftOpts.Rewrite = repack.RewriteAllIntoOne
	cruftOpts.SeparateCruft = true
	cruftOpts.GracePeriod = time.Hour
	cruftOpts.ExpireToPrefix = "expired/pack"
	cruftRes, err := repack.RunRemovalRound(ctx, cruftHost, cruftOpts)
	if err != nil {
		t.Fatalf("separate-cruft round: %v", err)
	}
	if !slices.Equal(cruftRes.Removed, []object.ID{bOldDrop.ID()}) || len(cruftRes.ExportedPacks) != 1 {
		t.Fatalf("cruft Removed=%v Exported=%v", cruftRes.Removed, cruftRes.ExportedPacks)
	}
	hasCruftPack := slices.ContainsFunc(cruftHost.Packs(), func(p repack.HostPack) bool { return p.Cruft })
	if !hasCruftPack {
		t.Fatal("expected cruft pack with mtimes sidecar to be written for grace-protected unreachable object")
	}

	// Filter-out round exporting filtered blobs to FilterToPrefix.
	filterHost := newMemPackHost(object.SHA1, now)
	bSmall := mustBlob("sm")
	bBig := mustBlob("large-filtered-payload")
	filterHost.addPack([]object.Object{bSmall, bBig}, now.Add(-time.Hour), repack.PackPublishSpec{})
	filterOpts := repack.DefaultRemovalRoundOptions()
	filterOpts.Retention = gc.RetentionRetainAll
	filterOpts.Rewrite = repack.RewriteFilterOut
	filterOpts.UnderlyingRewrite = repack.RewriteAllIntoOne
	filterOpts.Filter = func(_ object.ID, _ object.Kind, sz uint64) bool { return sz < 10 }
	filterOpts.FilterToPrefix = "filtered/out"
	filterRes, err := repack.RunRemovalRound(ctx, filterHost, filterOpts)
	if err != nil {
		t.Fatalf("filter-out round: %v", err)
	}
	if len(filterRes.ExportedPacks) != 1 || len(filterRes.WrittenPacks) != 2 || len(filterHost.Packs()) != 2 {
		t.Fatalf("filter-out ExportedPacks=%v WrittenPacks=%v activePacks=%d", filterRes.ExportedPacks, filterRes.WrittenPacks, len(filterHost.Packs()))
	}
}

func TestRunRemovalRoundCruftPackMaxSizeAndUint64Clamp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 5, 16, 0, 0, 0, time.UTC)

	makeIncompressibleBlob := func(seed int, size int) object.Blob {
		buf := make([]byte, size)
		x := uint32(seed*7919 + 104729)
		for i := range buf {
			x = x*1664525 + 1013904223
			buf[i] = byte(x >> 24)
		}
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(buf))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	r1 := makeIncompressibleBlob(1, 1024)
	r2 := makeIncompressibleBlob(2, 1024)
	c1 := makeIncompressibleBlob(3, 1024)
	c2 := makeIncompressibleBlob(4, 1024)
	c3 := makeIncompressibleBlob(5, 1024)
	oldDrop := makeIncompressibleBlob(6, 1024)

	countPackKinds := func(packs []repack.HostPack) (ordinary int, cruft int) {
		for _, pf := range packs {
			if pf.Cruft {
				if len(pf.Mtimes) == 0 {
					t.Fatalf("cruft pack %s missing mtimes entries", pf.Name)
				}
				cruft++
			} else {
				ordinary++
			}
		}
		return ordinary, cruft
	}

	for _, withRemoved := range []bool{false, true} {
		for _, ordinaryLimit := range []int64{0, 1 << 20} {
			host := newMemPackHost(object.SHA1, now)
			host.putLoose(r1, now.Add(-3*time.Hour))
			host.putLoose(r2, now.Add(-3*time.Hour))
			host.putLoose(c1, now.Add(-5*time.Minute))
			host.putLoose(c2, now.Add(-4*time.Minute))
			host.putLoose(c3, now.Add(-3*time.Minute))
			if withRemoved {
				host.putLoose(oldDrop, now.Add(-4*time.Hour))
			}

			rOpts := repack.DefaultRemovalRoundOptions()
			rOpts.RootSources = []gc.RootSource{gc.StaticRoots(r1.ID(), r2.ID())}
			rOpts.Retention = gc.RetentionRemoveRemovable
			rOpts.Rewrite = repack.RewriteAllIntoOne
			rOpts.SeparateCruft = true
			rOpts.GracePeriod = time.Hour
			rOpts.Pack.MaxPackSize = ordinaryLimit
			rOpts.MaxCruftPackSize = 1500
			res, err := repack.RunRemovalRound(ctx, host, rOpts)
			if err != nil {
				t.Fatalf("withRemoved=%v ordinaryLimit=%d: RunRemovalRound failed: %v", withRemoved, ordinaryLimit, err)
			}
			if withRemoved && !slices.Equal(res.Removed, []object.ID{oldDrop.ID()}) {
				t.Fatalf("withRemoved=true: Removed = %v, want [%v]", res.Removed, oldDrop.ID())
			}
			if !withRemoved && len(res.Removed) != 0 {
				t.Fatalf("withRemoved=false: Removed = %v, want empty", res.Removed)
			}
			ordPacks, cruftPacks := countPackKinds(host.Packs())
			if ordPacks != 1 || cruftPacks != 3 {
				t.Fatalf("withRemoved=%v ordinaryLimit=%d: packs = (ordinary=%d, cruft=%d), want (1, 3)", withRemoved, ordinaryLimit, ordPacks, cruftPacks)
			}
			if len(res.WrittenPacks) != 4 {
				t.Fatalf("withRemoved=%v ordinaryLimit=%d: WrittenPacks = %v, want 4 packs", withRemoved, ordinaryLimit, res.WrittenPacks)
			}
		}
	}

	for _, withRemoved := range []bool{false, true} {
		host := newMemPackHost(object.SHA1, now)
		host.putLoose(r1, now.Add(-3*time.Hour))
		host.putLoose(r2, now.Add(-3*time.Hour))
		host.putLoose(c1, now.Add(-5*time.Minute))
		host.putLoose(c2, now.Add(-4*time.Minute))
		if withRemoved {
			host.putLoose(oldDrop, now.Add(-4*time.Hour))
		}

		rOpts := repack.DefaultRemovalRoundOptions()
		rOpts.RootSources = []gc.RootSource{gc.StaticRoots(r1.ID(), r2.ID())}
		rOpts.Retention = gc.RetentionRemoveRemovable
		rOpts.Rewrite = repack.RewriteAllIntoOne
		rOpts.SeparateCruft = true
		rOpts.GracePeriod = time.Hour
		rOpts.Pack.MaxPackSize = 1500
		rOpts.MaxCruftPackSize = 0
		res, err := repack.RunRemovalRound(ctx, host, rOpts)
		if err != nil {
			t.Fatalf("inherit PackMaxSize (withRemoved=%v): %v", withRemoved, err)
		}
		ordPacks, cruftPacks := countPackKinds(host.Packs())
		if ordPacks != 2 || cruftPacks != 2 || len(res.WrittenPacks) != 4 {
			t.Fatalf("inherit PackMaxSize (withRemoved=%v): ordinary=%d cruft=%d written=%v, want 2, 2, 4", withRemoved, ordPacks, cruftPacks, res.WrittenPacks)
		}
	}

	for _, withRemoved := range []bool{false, true} {
		host := newMemPackHost(object.SHA1, now)
		host.putLoose(r1, now.Add(-3*time.Hour))
		host.putLoose(c1, now.Add(-5*time.Minute))
		if withRemoved {
			host.putLoose(oldDrop, now.Add(-4*time.Hour))
		}
		rOpts := repack.DefaultRemovalRoundOptions()
		rOpts.RootSources = []gc.RootSource{gc.StaticRoots(r1.ID())}
		rOpts.Retention = gc.RetentionRemoveRemovable
		rOpts.Rewrite = repack.RewriteAllIntoOne
		rOpts.SeparateCruft = true
		rOpts.GracePeriod = time.Hour
		rOpts.Pack.MaxPackSize = math.MaxInt64
		rOpts.MaxCruftPackSize = math.MaxUint64
		res, err := repack.RunRemovalRound(ctx, host, rOpts)
		if err != nil {
			t.Fatalf("MaxUint64 limits (withRemoved=%v) failed: %v", withRemoved, err)
		}
		ordPacks, cruftPacks := countPackKinds(host.Packs())
		if ordPacks != 1 || cruftPacks != 1 || len(res.WrittenPacks) != 2 {
			t.Fatalf("MaxUint64 limits (withRemoved=%v): ordinary=%d cruft=%d written=%v, want 1, 1, 2", withRemoved, ordPacks, cruftPacks, res.WrittenPacks)
		}
	}
}

func TestRunRemovalRoundConcurrencyAbandonmentAndBrokenFence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 7, 12, 0, 0, 0, time.UTC)

	// 1. Concurrent round bump between pre-hold snapshot and exclusive lock acquisition abandons round.
	abandonHost := newMemPackHost(object.SHA1, now)
	bA := mustBlob("a")
	abandonHost.putLoose(bA, now.Add(-time.Hour))
	mutatingRoots := gc.RootSourceFunc(func(context.Context) ([]object.ID, error) {
		abandonHost.BumpRoundGen()
		return []object.ID{bA.ID()}, nil
	})
	_, err := repack.RunRemovalRound(ctx, abandonHost, repack.RemovalRoundOptions{
		RootSources: []gc.RootSource{mutatingRoots},
		Retention:   gc.RetentionRemoveRemovable,
		Rewrite:     repack.RewriteNone,
	})
	if !errors.Is(err, repack.ErrRoundAbandoned) {
		t.Fatalf("concurrent round bump err = %v, want ErrRoundAbandoned", err)
	}

	// 2. Broken maintenance fence mid-round refuses switching with ErrLockHeld.
	fenceHost := newMemPackHost(object.SHA1, now)
	fenceHost.putLoose(bA, now.Add(-time.Hour))
	fenceHost.invalidateOnScan = true
	_, err = repack.RunRemovalRound(ctx, fenceHost, repack.RemovalRoundOptions{
		Retention: gc.RetentionRetainAll,
		Rewrite:   repack.RewriteLooseIntoOne,
	})
	if !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("broken fence err = %v, want ErrLockHeld", err)
	}
}

func TestRunRemovalRoundRetentionProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		now := time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC)
		host := newMemPackHost(object.SHA1, now)

		nBlobs := rapid.IntRange(2, 6).Draw(rt, "nBlobs")
		blobs := make([]object.Blob, nBlobs)
		isRoot := make([]bool, nBlobs)
		isYoung := make([]bool, nBlobs)
		inPack := make([]bool, nBlobs)
		var roots []object.ID
		var packedObjs []object.Object

		for i := range nBlobs {
			b := mustBlob(fmt.Sprintf("prop-blob-%d", i))
			blobs[i] = b
			isRoot[i] = rapid.Bool().Draw(rt, fmt.Sprintf("root-%d", i))
			isYoung[i] = rapid.Bool().Draw(rt, fmt.Sprintf("young-%d", i))
			inPack[i] = rapid.Bool().Draw(rt, fmt.Sprintf("pack-%d", i))
			if isRoot[i] {
				roots = append(roots, b.ID())
			}
			age := now.Add(-2 * time.Hour)
			if isYoung[i] {
				age = now.Add(-10 * time.Second)
			}
			if inPack[i] {
				packedObjs = append(packedObjs, b)
			} else {
				host.putLoose(b, age)
			}
		}
		if len(packedObjs) > 0 {
			host.addPack(packedObjs, now.Add(-2*time.Hour), repack.PackPublishSpec{})
		}

		rOpts := repack.DefaultRemovalRoundOptions()
		rOpts.RootSources = []gc.RootSource{gc.StaticRoots(roots...)}
		rOpts.Retention = gc.RetentionRemoveRemovable
		rOpts.Rewrite = repack.RewriteAllIntoOne
		rOpts.GracePeriod = time.Minute
		res, err := repack.RunRemovalRound(ctx, host, rOpts)
		if err != nil {
			rt.Fatalf("RunRemovalRound: %v", err)
		}

		for i, b := range blobs {
			mustKeep := isRoot[i] || (!inPack[i] && isYoung[i])
			gotRetained := slices.Contains(res.Retained, b.ID())
			gotRemoved := slices.Contains(res.Removed, b.ID())
			if gotRetained == gotRemoved {
				rt.Fatalf("blob %d (%v) partitioned inconsistently: retained=%v removed=%v", i, b.ID(), gotRetained, gotRemoved)
			}
			if mustKeep && !gotRetained {
				rt.Fatalf("blob %d (%v) must be retained (root=%v, youngLoose=%v) but was removed", i, b.ID(), isRoot[i], !inPack[i] && isYoung[i])
			}
			if !mustKeep && !gotRemoved {
				rt.Fatalf("blob %d (%v) had no root and old age, expected removal", i, b.ID())
			}
			_, readErr := host.Reader().Object(ctx, b.ID())
			if mustKeep && readErr != nil {
				rt.Fatalf("retained blob %d unreadable after round: %v", i, readErr)
			}
			if !mustKeep && !errors.Is(readErr, object.ErrNotFound) {
				rt.Fatalf("removed blob %d still readable or unexpected error: %v", i, readErr)
			}
		}
	})
}

type dynRoundAltReader struct {
	v any
}

func (dynRoundAltReader) Format() object.Format { return object.SHA1 }

func (dynRoundAltReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	return nil, &object.MissingObjectError{ID: id}
}

func TestRunRemovalRoundMixedComparableAlternateReaders(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 9, 12, 0, 0, 0, time.UTC)
	host := newMemPackHost(object.SHA1, now)
	b := mustBlob("alt-dyn-blob")
	host.putLoose(b, now.Add(-2*time.Hour))

	rComp := dynRoundAltReader{v: "ok"}
	rUncomp := dynRoundAltReader{v: []string{"uncomp"}}
	rUncomp2 := dynRoundAltReader{v: []string{"other-uncomp"}}
	for _, alts := range [][]object.Reader{
		{rComp, rUncomp},
		{rUncomp, rComp},
		{rUncomp, rUncomp2},
		{rComp, rComp},
	} {
		opts := repack.DefaultRemovalRoundOptions()
		opts.RootSources = []gc.RootSource{gc.StaticRoots(b.ID())}
		opts.Alternates = alts
		if _, err := repack.RunRemovalRound(ctx, host, opts); err != nil {
			t.Fatalf("RunRemovalRound(Alternates=%v): %v", alts, err)
		}
	}
}

func TestRunRemovalRoundLocalOnlyCruftWriterExtraExportAndExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

	// 1. LocalOnly under RetentionRetainAll treats alternate-only links as boundaries
	// without consulting host AlternateReaders, whereas RetentionRemoveRemovable still
	// walks host AlternateReaders so local objects reachable through alternate trees are protected!
	lender := newMemPackHost(object.SHA1, now)
	borrower := newMemPackHost(object.SHA1, now)
	localBlob := mustBlob("local-child-via-alt-tree")
	altBlob := mustBlob("alt-only-sibling")
	eLoc, _ := object.NewEntry("loc.txt", object.ModeRegular, localBlob)
	eAlt, _ := object.NewEntry("alt.txt", object.ModeRegular, altBlob)
	altTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{eLoc, eAlt})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	lender.putLoose(altBlob, now.Add(-2*time.Hour))
	lender.putLoose(altTree, now.Add(-2*time.Hour))
	borrower.putLoose(localBlob, now.Add(-2*time.Hour))
	altQueried := false
	borrower.alternateReadersF = func(context.Context) ([]object.Reader, error) {
		altQueried = true
		return []object.Reader{lender.Reader()}, nil
	}

	retainOpts := repack.DefaultRemovalRoundOptions()
	retainOpts.RootSources = []gc.RootSource{gc.StaticRoots(altTree.ID())}
	retainOpts.Retention = gc.RetentionRetainAll
	retainOpts.Rewrite = repack.RewriteLooseIntoOne
	retainOpts.LocalOnly = true
	if _, err := repack.RunRemovalRound(ctx, borrower, retainOpts); err != nil {
		t.Fatalf("RunRemovalRound(RetainAll, LocalOnly): %v", err)
	}
	if altQueried {
		t.Fatal("expected AlternateReaders NOT to be queried under RetentionRetainAll + LocalOnly")
	}

	removeOpts := repack.DefaultRemovalRoundOptions()
	removeOpts.RootSources = []gc.RootSource{gc.StaticRoots(altTree.ID())}
	removeOpts.Retention = gc.RetentionRemoveRemovable
	removeOpts.Rewrite = repack.RewriteAllIntoOne
	removeOpts.LocalOnly = true
	removeOpts.ExpireAll = true
	remRes, err := repack.RunRemovalRound(ctx, borrower, removeOpts)
	if err != nil {
		t.Fatalf("RunRemovalRound(RemoveRemovable, LocalOnly): %v", err)
	}
	if !altQueried || !slices.Contains(remRes.Retained, localBlob.ID()) {
		t.Fatalf("expected AlternateReaders queried and localBlob retained via alternate tree; queried=%v res=%+v", altQueried, remRes)
	}

	// 2. Cruft writer overrides (`CruftWindow`, `CruftDepth`, `CruftThreads`, `CruftWindowMemory`)
	// flow to cruft pack writes independently of main pack writer options!
	cruftHost := newMemPackHost(object.SHA1, now)
	bReach := mustBlob("cruft-reach")
	bCruft := mustBlob("cruft-unreach")
	cruftHost.putLoose(bReach, now.Add(-2*time.Hour))
	cruftHost.putLoose(bCruft, now.Add(-10*time.Minute))
	cruftOpts := repack.DefaultRemovalRoundOptions()
	cruftOpts.RootSources = []gc.RootSource{gc.StaticRoots(bReach.ID())}
	cruftOpts.Retention = gc.RetentionRetainAll
	cruftOpts.Rewrite = repack.RewriteAllIntoOne
	cruftOpts.SeparateCruft = true
	cruftOpts.Pack.Window = 7
	cruftOpts.Pack.Depth = 11
	cruftOpts.CruftWindow = 19
	cruftOpts.CruftDepth = 23
	cruftOpts.CruftThreads = 2
	cruftOpts.CruftWindowMemory = 65536
	if _, err := repack.RunRemovalRound(ctx, cruftHost, cruftOpts); err != nil {
		t.Fatalf("RunRemovalRound(Cruft* writer overrides): %v", err)
	}
	if len(cruftHost.publishedWriteOpts) != 2 {
		t.Fatalf("expected 2 published packs (ordinary + cruft), got %d", len(cruftHost.publishedWriteOpts))
	}
	cw := cruftHost.publishedWriteOpts[1]
	if cw.Window != 19 || cw.Depth != 23 || cw.Threads != 2 || cw.WindowMemory != 65536 {
		t.Fatalf("cruft pack WriteOptions = %+v, want Window=19 Depth=23 Threads=2 WindowMemory=65536", cw)
	}

	// 3. `ExtraFilterExportIDs` merges alternate-only filtered-out objects into `FilterToPrefix` export!
	filtHost := newMemPackHost(object.SHA1, now)
	filtHost.alternates = []object.Reader{lender.Reader()}
	filtBlobLocal := mustBlob("local-filtered-blob")
	filtHost.putLoose(filtBlobLocal, now.Add(-time.Hour))
	filtOpts := repack.DefaultRemovalRoundOptions()
	filtOpts.RootSources = []gc.RootSource{gc.StaticRoots(filtBlobLocal.ID())}
	filtOpts.Retention = gc.RetentionRetainAll
	filtOpts.Rewrite = repack.RewriteFilterOut
	filtOpts.UnderlyingRewrite = repack.RewriteAllIntoOne
	filtOpts.Filter = func(_ object.ID, kind object.Kind, _ uint64) bool { return kind != object.KindBlob }
	filtOpts.FilterToPrefix = "ext/filtered"
	filtOpts.ExtraFilterExportIDs = []object.ID{altBlob.ID()}
	if _, err := repack.RunRemovalRound(ctx, filtHost, filtOpts); err != nil {
		t.Fatalf("RunRemovalRound(ExtraFilterExportIDs): %v", err)
	}
	if len(filtHost.exportedSpecs) != 1 || !slices.Contains(filtHost.exportedSpecs[0].IDs, altBlob.ID()) || !slices.Contains(filtHost.exportedSpecs[0].IDs, filtBlobLocal.ID()) {
		t.Fatalf("expected exported spec to contain both local and extra alternate blob IDs, got %+v", filtHost.exportedSpecs)
	}

	// 4. `ExpiryCutoff` uses exact cutoff instant independent of host clock, and `ExpireAll` expires future-dated unreachable objects!
	expHost := newMemPackHost(object.SHA1, now)
	bOld := mustBlob("old-by-cutoff")
	bYoung := mustBlob("young-by-cutoff")
	bFuture := mustBlob("future-mtime")
	cut := time.Date(2020, 1, 10, 0, 0, 0, 0, time.UTC)
	expHost.putLoose(bOld, cut.Add(-time.Hour))
	expHost.putLoose(bYoung, cut.Add(time.Hour))
	expHost.putLoose(bFuture, now.Add(24*time.Hour))

	cutOpts := repack.DefaultRemovalRoundOptions()
	cutOpts.Retention = gc.RetentionRemoveRemovable
	cutOpts.Rewrite = repack.RewriteNone
	cutOpts.ExpiryCutoff = cut
	cutRes, err := repack.RunRemovalRound(ctx, expHost, cutOpts)
	if err != nil {
		t.Fatalf("RunRemovalRound(ExpiryCutoff): %v", err)
	}
	if !slices.Contains(cutRes.Removed, bOld.ID()) || !slices.Contains(cutRes.Retained, bYoung.ID()) || !slices.Contains(cutRes.Retained, bFuture.ID()) {
		t.Fatalf("ExpiryCutoff partitioning wrong: %+v", cutRes)
	}

	allOpts := repack.DefaultRemovalRoundOptions()
	allOpts.Retention = gc.RetentionRemoveRemovable
	allOpts.Rewrite = repack.RewriteNone
	allOpts.ExpireAll = true
	allRes, err := repack.RunRemovalRound(ctx, expHost, allOpts)
	if err != nil {
		t.Fatalf("RunRemovalRound(ExpireAll): %v", err)
	}
	if !slices.Contains(allRes.Removed, bYoung.ID()) || !slices.Contains(allRes.Removed, bFuture.ID()) {
		t.Fatalf("ExpireAll failed to expire young/future unreachable objects: %+v", allRes)
	}

	// 5. Content-addressed identical-stem consolidated pack (`s.res.WrittenPacks` matching an
	// existing superset pack stem) counts as active coverage so redundant subset packs are retired!
	caHost := newMemPackHost(object.SHA1, now)
	caHost.contentAddressedNames = true
	caB1 := mustBlob("ca-subset-1")
	caB2 := mustBlob("ca-superset-2")
	subPack := caHost.addPack([]object.Object{caB1}, now.Add(-time.Hour), repack.PackPublishSpec{})
	supPack := caHost.addPack([]object.Object{caB1, caB2}, now.Add(-time.Minute), repack.PackPublishSpec{})
	caOpts := repack.DefaultRemovalRoundOptions()
	caOpts.RootSources = []gc.RootSource{gc.StaticRoots(caB1.ID(), caB2.ID())}
	caOpts.Retention = gc.RetentionRetainAll
	caOpts.Rewrite = repack.RewriteAllIntoOne
	caOpts.KeepRedundant = false
	caRes, err := repack.RunRemovalRound(ctx, caHost, caOpts)
	if err != nil {
		t.Fatalf("RunRemovalRound(content-addressed identical superset stem): %v", err)
	}
	remPacks := caHost.Packs()
	if len(remPacks) != 1 || remPacks[0].Name != supPack.Name || !slices.Contains(caRes.RetiredPacks, subPack.PackIdentifier()) {
		t.Fatalf("expected subset pack %s retired and superset pack %s retained; packs=%+v res=%+v",
			subPack.Name, supPack.Name, remPacks, caRes)
	}
}
