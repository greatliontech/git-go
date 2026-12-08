package repack_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
	"pgregory.net/rapid"
)

type fakePromisorEvictor struct {
	called bool
	opts   repack.EvictPromisorOptions
	result repack.RemovalRoundResult
	err    error
}

func (f *fakePromisorEvictor) EvictPromisor(_ context.Context, opts repack.EvictPromisorOptions) (repack.RemovalRoundResult, error) {
	f.called = true
	f.opts = opts
	return f.result, f.err
}

type forbidOpenRepackBlob struct {
	size    uint64
	openErr error
}

func (c *forbidOpenRepackBlob) Size(context.Context) (uint64, error)        { return c.size, nil }
func (c *forbidOpenRepackBlob) Open(context.Context) (io.ReadCloser, error) { return nil, c.openErr }

func TestRewriteSelectionValidAndString(t *testing.T) {
	t.Parallel()
	known := []struct {
		sel  repack.RewriteSelection
		name string
	}{
		{repack.RewriteNone, "none"},
		{repack.RewriteLooseIntoOne, "loose-into-one"},
		{repack.RewriteAllIntoOne, "all-into-one"},
		{repack.RewriteGeometric, "geometric"},
		{repack.RewriteRetireCovered, "retire-covered"},
		{repack.RewriteLoosenUnreachable, "loosen-unreachable"},
		{repack.RewriteKeepUnreachable, "keep-unreachable"},
		{repack.RewritePackLooseUnreachable, "pack-loose-unreachable"},
		{repack.RewriteFilterOut, "filter-out"},
		{repack.RewritePromisorEviction, "promisor-eviction"},
		{repack.RewriteLooseBatch, "loose-batch"},
		{repack.RewriteMIDXBatch, "midx-batch"},
	}
	for _, tc := range known {
		if !tc.sel.Valid() || tc.sel.String() != tc.name {
			t.Fatalf("RewriteSelection(%d) = (valid=%v, str=%q), want (true, %q)", tc.sel, tc.sel.Valid(), tc.sel.String(), tc.name)
		}
	}
	outOfRange := repack.RewriteSelection(250)
	if outOfRange.Valid() || outOfRange.String() != "unknown" {
		t.Fatalf("RewriteSelection(250) = (valid=%v, str=%q), want (false, unknown)", outOfRange.Valid(), outOfRange.String())
	}
}

func TestDefaultOptionsConstructorsAndZeroValuePackDefaults(t *testing.T) {
	t.Parallel()
	dw := pack.DefaultWriteOptions()

	defRound := repack.DefaultRemovalRoundOptions()
	if defRound.Pack.Window != dw.Window || defRound.Pack.Depth != dw.Depth ||
		defRound.Pack.CompressionLevel != dw.CompressionLevel ||
		defRound.Pack.NameHasher != nil ||
		defRound.Pack.Threads != dw.Threads || defRound.KeepRedundant || defRound.BlobSizeLimit != 0 {
		t.Fatalf("DefaultRemovalRoundOptions = %+v", defRound)
	}
	if err := repack.ValidateRemovalRoundOptions(defRound, false); err != nil {
		t.Fatalf("ValidateRemovalRoundOptions(DefaultRemovalRoundOptions) = %v", err)
	}
	// Zero-value RemovalRoundOptions (including typed-nil *Func adapters) resolves Pack to DefaultWriteOptions().
	for _, ro := range []repack.RemovalRoundOptions{
		{},
		{Pack: pack.WriteOptions{NameHasher: pack.NameHasherFunc(nil), IslandClassifier: pack.IslandClassifierFunc(nil)}},
	} {
		zeroResolved := ro.PackWriteOptions()
		if zeroResolved.Window != dw.Window || zeroResolved.Depth != dw.Depth ||
			zeroResolved.CompressionLevel != dw.CompressionLevel || !zeroResolved.ReuseObjects || !zeroResolved.ReuseDeltas {
			t.Fatalf("unset RemovalRoundOptions.PackWriteOptions() = %+v, want %+v", zeroResolved, dw)
		}
	}

	defRepack := repack.DefaultOptions()
	if defRepack.Pack.Window != dw.Window || defRepack.Pack.Depth != dw.Depth ||
		defRepack.Pack.CompressionLevel != dw.CompressionLevel ||
		defRepack.Pack.NameHasher != nil ||
		defRepack.Pack.Threads != dw.Threads || defRepack.KeepRedundant {
		t.Fatalf("DefaultOptions = %+v", defRepack)
	}

	defEvict := repack.DefaultEvictPromisorOptions()
	if defEvict.BlobSizeLimit != 0 || defEvict.Filter != nil || defEvict.EvictedRefName != "" {
		t.Fatalf("DefaultEvictPromisorOptions = %+v", defEvict)
	}

	defPrune := repack.DefaultPruneLooseOptions()
	if defPrune.RetireCoveredOnly || defPrune.GracePeriod != 0 {
		t.Fatalf("DefaultPruneLooseOptions = %+v", defPrune)
	}

	defGC := repack.DefaultGCOptions()
	if defGC.SeparateCruft || defGC.LoosenUnreachable || defGC.GracePeriod != 0 ||
		defGC.Pack.Window != dw.Window || defGC.Pack.CompressionLevel != dw.CompressionLevel {
		t.Fatalf("DefaultGCOptions = %+v", defGC)
	}
}

func TestValidateRemovalRoundOptionsAndEvictPromisorOptions(t *testing.T) {
	t.Parallel()
	cut := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	rewriteErrCases := []struct {
		name string
		opts repack.RemovalRoundOptions
		prom bool
	}{
		{"unknown-retention", repack.RemovalRoundOptions{Retention: gc.RetentionMode(99)}, false},
		{"unknown-rewrite", repack.RemovalRoundOptions{Rewrite: repack.RewriteSelection(99)}, false},
		{"negative-batch", repack.RemovalRoundOptions{BatchBound: -1}, false},
		{"negative-hold", repack.RemovalRoundOptions{HoldBound: -time.Second}, false},
		{"negative-layout-wait", repack.RemovalRoundOptions{LayoutLockWaitBound: -time.Second}, false},
		{"negative-grace", repack.RemovalRoundOptions{GracePeriod: -time.Second}, false},
		{"negative-blob-limit", repack.RemovalRoundOptions{BlobSizeLimit: -1}, false},
		{"cruft-and-loosen", repack.RemovalRoundOptions{SeparateCruft: true, Rewrite: repack.RewriteLoosenUnreachable}, false},
		{"expire-all-and-grace", repack.RemovalRoundOptions{ExpireAll: true, GracePeriod: time.Minute}, false},
		{"expire-all-and-cutoff", repack.RemovalRoundOptions{ExpireAll: true, ExpiryCutoff: cut}, false},
		{"grace-and-cutoff", repack.RemovalRoundOptions{GracePeriod: time.Minute, ExpiryCutoff: cut}, false},
		{"keep-redundant-remove", repack.RemovalRoundOptions{Retention: gc.RetentionRemoveRemovable, KeepRedundant: true}, false},
		{"evict-retention-wrong-rewrite", repack.RemovalRoundOptions{Retention: gc.RetentionEvictPromisor, Rewrite: repack.RewriteAllIntoOne}, true},
		{"geometric-factor-1", repack.RemovalRoundOptions{Rewrite: repack.RewriteGeometric, GeometricFactor: 1}, false},
		{"retire-covered-remove", repack.RemovalRoundOptions{Retention: gc.RetentionRemoveRemovable, Rewrite: repack.RewriteRetireCovered}, false},
		{"filter-out-bad-underlying", repack.RemovalRoundOptions{Rewrite: repack.RewriteFilterOut, UnderlyingRewrite: repack.RewriteNone, Filter: func(object.ID, object.Kind, uint64) bool { return true }}, false},
		{"filter-out-nil-filter", repack.RemovalRoundOptions{Rewrite: repack.RewriteFilterOut, UnderlyingRewrite: repack.RewriteAllIntoOne}, false},
		{"filter-out-missing-dest", repack.RemovalRoundOptions{Rewrite: repack.RewriteFilterOut, UnderlyingRewrite: repack.RewriteAllIntoOne, Filter: func(object.ID, object.Kind, uint64) bool { return true }, RequireFilterDestination: true}, false},
		{"promisor-unconfigured", repack.RemovalRoundOptions{Retention: gc.RetentionEvictPromisor, Rewrite: repack.RewritePromisorEviction, BlobSizeLimit: 16}, false},
		{"promisor-zero-limit-no-filter", repack.RemovalRoundOptions{Retention: gc.RetentionEvictPromisor, Rewrite: repack.RewritePromisorEviction, BlobSizeLimit: 0}, true},
	}
	for _, tc := range rewriteErrCases {
		err := repack.ValidateRemovalRoundOptions(tc.opts, tc.prom)
		if !errors.Is(err, repack.ErrInvalidRewriteSelection) {
			t.Fatalf("%s: ValidateRemovalRoundOptions err = %v, want ErrInvalidRewriteSelection", tc.name, err)
		}
	}

	// Conflicting flags on GC and PruneLoose also fail with ErrInvalidRewriteSelection.
	host := newMemPackHost(object.SHA1, cut)
	if _, err := repack.GC(context.Background(), host, repack.GCOptions{
		SeparateCruft:     true,
		LoosenUnreachable: true,
	}); !errors.Is(err, repack.ErrInvalidRewriteSelection) {
		t.Fatalf("GC(SeparateCruft && LoosenUnreachable) = %v, want ErrInvalidRewriteSelection", err)
	}
	if _, err := repack.PruneLoose(context.Background(), host, repack.PruneLooseOptions{
		RetireCoveredOnly: true,
		GracePeriod:       time.Minute,
	}); !errors.Is(err, repack.ErrInvalidRewriteSelection) {
		t.Fatalf("PruneLoose(RetireCoveredOnly && GracePeriod) = %v, want ErrInvalidRewriteSelection", err)
	}
	if _, err := repack.PruneLoose(context.Background(), host, repack.PruneLooseOptions{
		RetireCoveredOnly: true,
		ExpireAll:         true,
	}); !errors.Is(err, repack.ErrInvalidRewriteSelection) {
		t.Fatalf("PruneLoose(RetireCoveredOnly && ExpireAll) = %v, want ErrInvalidRewriteSelection", err)
	}

	if err := repack.ValidateRemovalRoundOptions(repack.RemovalRoundOptions{
		Retention:     gc.RetentionRetainAll,
		Rewrite:       repack.RewriteAllIntoOne,
		KeepRedundant: true,
	}, false); err != nil {
		t.Fatalf("KeepRedundant with RetentionRetainAll should be valid: %v", err)
	}
	if err := repack.ValidateRemovalRoundOptions(repack.RemovalRoundOptions{
		Retention:     gc.RetentionEvictPromisor,
		Rewrite:       repack.RewritePromisorEviction,
		BlobSizeLimit: 16,
	}, true); err != nil {
		t.Fatalf("positive BlobSizeLimit under RewritePromisorEviction should be valid: %v", err)
	}

	packErrCases := []struct {
		name      string
		opts      repack.RemovalRoundOptions
		wantField string
	}{
		{"bad-version", repack.RemovalRoundOptions{Pack: pack.WriteOptions{Version: 1}}, "Version"},
		{"allow-thin", repack.RemovalRoundOptions{Pack: pack.WriteOptions{AllowThin: true}}, "AllowThin"},
		{"neg-window", repack.RemovalRoundOptions{Pack: pack.WriteOptions{Window: -1}}, "Window"},
		{"neg-depth", repack.RemovalRoundOptions{Pack: pack.WriteOptions{Depth: -1}}, "Depth"},
		{"low-comp", repack.RemovalRoundOptions{Pack: pack.WriteOptions{CompressionLevel: -2}}, "CompressionLevel"},
		{"high-comp", repack.RemovalRoundOptions{Pack: pack.WriteOptions{CompressionLevel: 10}}, "CompressionLevel"},
		{"neg-threads", repack.RemovalRoundOptions{Pack: pack.WriteOptions{Threads: -1}}, "Threads"},
		{"bitmap-without-midx", repack.RemovalRoundOptions{WriteBitmap: true, WriteMIDX: false}, "WriteBitmap"},
	}
	for _, tc := range packErrCases {
		err := repack.ValidateRemovalRoundOptions(tc.opts, false)
		var pErr *pack.InvalidOptionsError
		if !errors.Is(err, pack.ErrInvalidOptions) || !errors.As(err, &pErr) || pErr.Field != tc.wantField {
			t.Fatalf("%s: ValidateRemovalRoundOptions err = %v, want *InvalidOptionsError{Field: %s}", tc.name, err, tc.wantField)
		}
	}

	if err := repack.ValidateRemovalRoundOptions(repack.RemovalRoundOptions{Pack: pack.WriteOptions{NameHasher: pack.NameHasherFunc(pack.PathNameHash)}}, false); err != nil {
		t.Fatalf("NameHasher should be valid: %v", err)
	}

	for _, badRef := range []string{"refs/promisor/with space", "refs/promisor/line\nbreak", "refs/promisor/tab\there", "refs/promisor/\x00nul", "refs/promisor/\x7fdel"} {
		err := repack.ValidateRemovalRoundOptions(repack.RemovalRoundOptions{EvictedRefName: badRef}, false)
		var optErr *gc.InvalidOptionsError
		if !errors.As(err, &optErr) || optErr.Option != "EvictedRefName" {
			t.Fatalf("EvictedRefName=%q: got %v, want *InvalidOptionsError{Option: EvictedRefName}", badRef, err)
		}
		evErr := (repack.EvictPromisorOptions{BlobSizeLimit: 10, EvictedRefName: badRef}).Validate()
		if !errors.As(evErr, &optErr) || optErr.Option != "EvictedRefName" {
			t.Fatalf("EvictPromisorOptions(%q).Validate() = %v, want *InvalidOptionsError{Option: EvictedRefName}", badRef, evErr)
		}
	}

	negLimErr := (repack.EvictPromisorOptions{BlobSizeLimit: -5}).Validate()
	var evOptErr *repack.InvalidEvictPromisorOptionsError
	if !errors.Is(negLimErr, repack.ErrInvalidEvictPromisorOptions) || !errors.As(negLimErr, &evOptErr) || evOptErr.Field != "BlobSizeLimit" {
		t.Fatalf("negative BlobSizeLimit Validate() = %v, want InvalidEvictPromisorOptionsError{Field: BlobSizeLimit}", negLimErr)
	}

	zeroLimErr := (repack.EvictPromisorOptions{BlobSizeLimit: 0}).Validate()
	evOptErr = nil
	if !errors.Is(zeroLimErr, repack.ErrInvalidEvictPromisorOptions) || !errors.As(zeroLimErr, &evOptErr) || evOptErr.Field != "Filter" {
		t.Fatalf("zero BlobSizeLimit without Filter Validate() = %v, want InvalidEvictPromisorOptionsError{Field: Filter}", zeroLimErr)
	}

	if err := repack.ValidateRemovalRoundOptions(repack.RemovalRoundOptions{EvictedRefName: ""}, false); err != nil {
		t.Fatalf("empty EvictedRefName should be valid: %v", err)
	}
	if err := repack.ValidateRemovalRoundOptions(repack.RemovalRoundOptions{EvictedRefName: "refs/promisor/evicted"}, false); err != nil {
		t.Fatalf("clean EvictedRefName should be valid: %v", err)
	}

	evictor := &fakePromisorEvictor{}
	_, err := repack.EvictPromisor(context.Background(), evictor, repack.EvictPromisorOptions{})
	if !errors.Is(err, repack.ErrInvalidEvictPromisorOptions) || evictor.called {
		t.Fatalf("EvictPromisor empty options = %v (called=%v), want ErrInvalidEvictPromisorOptions without call", err, evictor.called)
	}

	validEvict := repack.EvictPromisorOptions{BlobSizeLimit: 64, EvictedRefName: "refs/promisor/evicted"}
	if _, err := repack.EvictPromisor(context.Background(), evictor, validEvict); err != nil || !evictor.called || evictor.opts.EvictedRefName != "refs/promisor/evicted" {
		t.Fatalf("EvictPromisor valid = %v (called=%v, ref=%q)", err, evictor.called, evictor.opts.EvictedRefName)
	}

	nonPromHost := newMemPackHost(object.SHA1, time.Date(2026, 3, 3, 12, 0, 0, 0, time.UTC))
	if _, err := repack.EvictPromisorOnHost(context.Background(), nonPromHost, validEvict); !errors.Is(err, repack.ErrNotPromisorStore) {
		t.Fatalf("EvictPromisorOnHost on unconfigured promisor host = %v, want ErrNotPromisorStore", err)
	}
}

func TestFocusedMaintenanceFunctionsOnHost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 3, 12, 0, 0, 0, time.UTC)
	host := newMemPackHost(object.SHA1, now)
	dw := pack.DefaultWriteOptions()

	bKeep := mustBlob("keep-blob")
	bDrop := mustBlob("drop-blob")
	host.putLoose(bKeep, now.Add(-2*time.Hour))
	host.putLoose(bDrop, now.Add(-2*time.Hour))

	pruneRes, err := repack.PruneLoose(ctx, host, repack.PruneLooseOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(bKeep.ID())},
		GracePeriod: time.Minute,
	})
	if err != nil {
		t.Fatalf("PruneLoose: %v", err)
	}
	if !slices.Equal(pruneRes.Removed, []object.ID{bDrop.ID()}) {
		t.Fatalf("PruneLoose Removed = %v, want [%v]", pruneRes.Removed, bDrop.ID())
	}

	// Repack with zero-value Options{} resolves Pack to DefaultWriteOptions().
	host.publishedWriteOpts = nil
	keepRes, err := repack.Repack(ctx, host, repack.Options{
		IncludeLoose:  true,
		KeepRedundant: true,
	})
	if err != nil || len(keepRes.WrittenPacks) != 1 || len(host.looseObjs) != 1 {
		t.Fatalf("Repack(KeepRedundant=true) written=%v remainingLoose=%d err=%v", keepRes.WrittenPacks, len(host.looseObjs), err)
	}
	if len(host.publishedWriteOpts) != 1 || host.publishedWriteOpts[0].Window != dw.Window || host.publishedWriteOpts[0].CompressionLevel != dw.CompressionLevel {
		t.Fatalf("zero-value Options{} Pack = %+v, want %+v", host.publishedWriteOpts, dw)
	}

	// Repack with KeepRedundant: false retires redundant loose copy and old pack.
	repOpts := repack.DefaultOptions()
	repOpts.IncludeLoose = true
	repOpts.WriteMIDX = true
	repackRes, err := repack.Repack(ctx, host, repOpts)
	if err != nil {
		t.Fatalf("Repack: %v", err)
	}
	if len(repackRes.WrittenPacks) != 1 || len(host.looseObjs) != 0 {
		t.Fatalf("Repack written=%v, remaining loose=%d", repackRes.WrittenPacks, len(host.looseObjs))
	}

	host.publishedWriteOpts = nil
	bOldUnreach := mustBlob("old-unreach")
	host.addPack([]object.Object{bOldUnreach}, now.Add(-3*time.Hour), repack.PackPublishSpec{})
	gcRes, err := repack.GC(ctx, host, repack.GCOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(bKeep.ID())},
		GracePeriod: time.Hour,
	})
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if !slices.Contains(gcRes.Removed, bOldUnreach.ID()) || !slices.Contains(gcRes.Retained, bKeep.ID()) {
		t.Fatalf("GC result Retained=%v Removed=%v", gcRes.Retained, gcRes.Removed)
	}
	for _, wo := range host.publishedWriteOpts {
		if wo.Window != dw.Window || wo.Depth != dw.Depth || wo.CompressionLevel != dw.CompressionLevel || wo.NameHasher != nil || wo.Threads != dw.Threads {
			t.Fatalf("GC pack WriteOptions = %+v, want default pack write fields %+v", wo, dw)
		}
	}

	// Verify GCOptions forwards MaxCruftPackSize when SeparateCruft is enabled.
	cruftHost := newMemPackHost(object.SHA1, now)
	cruftHost.putLoose(bKeep, now.Add(-2*time.Hour))
	for i := range 2 {
		buf := make([]byte, 1024)
		x := uint32((i+1)*9973 + 31337)
		for j := range buf {
			x = x*1664525 + 1013904223
			buf[j] = byte(x >> 24)
		}
		cb, cErr := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(buf))
		if cErr != nil {
			t.Fatal(cErr)
		}
		cruftHost.putLoose(cb, now.Add(-5*time.Minute))
	}
	gcCruftRes, err := repack.GC(ctx, cruftHost, repack.GCOptions{
		RootSources:            []gc.RootSource{gc.StaticRoots(bKeep.ID())},
		GracePeriod:            time.Hour,
		SeparateCruft:          true,
		MaxCruftPackSize:       1500,
		CruftCombineBelowBytes: 4096,
	})
	if err != nil {
		t.Fatalf("GC with SeparateCruft and MaxCruftPackSize: %v", err)
	}
	if len(gcCruftRes.WrittenPacks) != 3 {
		t.Fatalf("GC WrittenPacks = %v, want 3 (1 ordinary + 2 split cruft packs)", gcCruftRes.WrittenPacks)
	}

	// Verify RunRemovalRound reachability + filter evaluation never opens/inflates KindBlob content!
	noOpenHost := newMemPackHost(object.SHA1, now)
	lazyNoOpen, err := object.NewLazyObject(
		bKeep.ID(),
		object.KindBlob,
		&forbidOpenRepackBlob{size: 9, openErr: errors.New("unexpected Open() on KindBlob during repack round")},
		noOpenHost.Reader(),
	)
	if err != nil {
		t.Fatal(err)
	}
	ent, _ := object.NewEntry("keep.txt", object.ModeRegular, lazyNoOpen)
	tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	noOpenHost.putLoose(lazyNoOpen, now.Add(-2*time.Hour))
	noOpenHost.putLoose(tr, now.Add(-2*time.Hour))
	roundNoOpenOpts := repack.DefaultRemovalRoundOptions()
	roundNoOpenOpts.RootSources = []gc.RootSource{gc.StaticRoots(tr.ID())}
	roundNoOpenOpts.Retention = gc.RetentionRemoveRemovable
	roundNoOpenOpts.Rewrite = repack.RewriteNone
	if _, err := repack.RunRemovalRound(ctx, noOpenHost, roundNoOpenOpts); err != nil {
		t.Fatalf("RunRemovalRound(RewriteNone) opened KindBlob payload: %v", err)
	}
}

func TestOptionValidationProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.SliceOfN(rapid.Byte(), 0, 16).Draw(rt, "bytes")
		s := string(raw)
		hasForbidden := false
		for i := 0; i < len(s); i++ {
			if s[i] <= 0x20 || s[i] == 0x7f {
				hasForbidden = true
				break
			}
		}
		win := rapid.IntRange(-2, 16).Draw(rt, "win")
		depth := rapid.IntRange(-2, 32).Draw(rt, "depth")
		comp := rapid.IntRange(-3, 11).Draw(rt, "comp")
		threads := rapid.IntRange(-2, 4).Draw(rt, "threads")
		blobLim := rapid.Int64Range(-4, 64).Draw(rt, "blobLim")

		opts := repack.RemovalRoundOptions{
			Retention:      gc.RetentionRetainAll,
			EvictedRefName: s,
			BlobSizeLimit:  blobLim,
			Pack: pack.WriteOptions{
				Window:           win,
				Depth:            depth,
				CompressionLevel: comp,
				Threads:          threads,
			},
		}
		err := repack.ValidateRemovalRoundOptions(opts, false)
		switch {
		case blobLim < 0:
			if !errors.Is(err, repack.ErrInvalidRewriteSelection) {
				rt.Fatalf("expected ErrInvalidRewriteSelection for blobLim=%d, got %v", blobLim, err)
			}
		case hasForbidden:
			var optErr *gc.InvalidOptionsError
			if !errors.As(err, &optErr) || optErr.Option != "EvictedRefName" {
				rt.Fatalf("expected *InvalidOptionsError{Option: EvictedRefName} for %q, got %v", s, err)
			}
		case win < 0 || depth < 0 || comp < -1 || comp > 9 || threads < 0:
			if !errors.Is(err, pack.ErrInvalidOptions) {
				rt.Fatalf("expected ErrInvalidOptions for %+v, got %v", opts, err)
			}
		default:
			if err != nil {
				rt.Fatalf("expected nil validation error for %+v, got %v", opts, err)
			}
		}
	})
}

func TestPackWriteOptionsAndExtendedValidationBounds(t *testing.T) {
	t.Parallel()

	rOpts := repack.DefaultRemovalRoundOptions()
	customHasher := pack.NameHasherFunc(pack.PathNameHash)
	rOpts.Pack = pack.WriteOptions{
		Window:           18,
		Depth:            36,
		CompressionLevel: 0,
		NameHasher:       customHasher,
		Threads:          3,
		SearchSize:       2048,
		WindowMemory:     4 << 20,
		MaxPackSize:      8 << 20,
		ReuseObjects:     true,
		ReuseDeltas:      false,
		AllowOFSDelta:    false,
		PathWalk:         true,
		CoreIsland:       opt.Of("core"),
	}

	wOpts := rOpts.PackWriteOptions()
	coreIsl, hasCoreIsl := wOpts.CoreIsland.Get()
	if wOpts.Window != 18 || wOpts.Depth != 36 || wOpts.CompressionLevel != 0 ||
		wOpts.NameHasher == nil || wOpts.NameHasher.HashName("dir/file.go") != pack.PathNameHash("dir/file.go") ||
		wOpts.Threads != 3 || wOpts.SearchSize != 2048 ||
		wOpts.WindowMemory != 4<<20 || wOpts.MaxPackSize != 8<<20 || wOpts.ReuseDeltas ||
		!wOpts.ReuseObjects || wOpts.AllowOFSDelta || !wOpts.PathWalk ||
		!hasCoreIsl || coreIsl != "core" {
		t.Fatalf("PackWriteOptions mismatch: %+v", wOpts)
	}

	rOpts.Pack.ReuseObjects = false
	rOpts.Pack.ReuseDeltas = true
	wOptsNoReuse := rOpts.PackWriteOptions()
	if wOptsNoReuse.ReuseObjects || wOptsNoReuse.ReuseDeltas {
		t.Fatalf("expected ReuseObjects=false to disable both object and delta reuse: %+v", wOptsNoReuse)
	}

	for _, modFn := range []func(*repack.RemovalRoundOptions){
		func(o *repack.RemovalRoundOptions) { o.Pack.SearchSize = -1 },
		func(o *repack.RemovalRoundOptions) { o.Pack.WindowMemory = -1 },
		func(o *repack.RemovalRoundOptions) { o.Pack.MaxPackSize = -1 },
		func(o *repack.RemovalRoundOptions) { o.CruftWindow = -1 },
		func(o *repack.RemovalRoundOptions) { o.CruftDepth = -1 },
		func(o *repack.RemovalRoundOptions) { o.CruftThreads = -1 },
		func(o *repack.RemovalRoundOptions) { o.CruftWindowMemory = -1 },
	} {
		bad := repack.DefaultRemovalRoundOptions()
		modFn(&bad)
		if err := repack.ValidateRemovalRoundOptions(bad, false); !errors.Is(err, pack.ErrInvalidOptions) {
			t.Fatalf("ValidateRemovalRoundOptions(%+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}
}
