package repack_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/object/shallow"
	"pgregory.net/rapid"
)

// packOnlyBrick adapts memPackHost's pack operations into a standalone
// repack.PackBrick + object.Reader + object.Checker + object.PrefixResolver +
// object.Scanner + PinDeferrer + ModTimeBumper + PackExporter without LooseHost.
type packOnlyBrick struct {
	base *memPackHost
}

func newPackOnlyBrick(format object.Format, now time.Time) *packOnlyBrick {
	return &packOnlyBrick{base: newMemPackHost(format, now)}
}

func (b *packOnlyBrick) Format() object.Format                 { return b.base.Format() }
func (b *packOnlyBrick) RescanPacks(ctx context.Context) error { return b.base.RescanPacks(ctx) }
func (b *packOnlyBrick) Packs() []repack.HostPack              { return b.base.Packs() }
func (b *packOnlyBrick) DeferredPacks() []repack.HostPack      { return b.base.DeferredPacks() }
func (b *packOnlyBrick) HasActivePins(stem string) bool        { return b.base.HasActivePins(stem) }
func (b *packOnlyBrick) DeferPack(stem string)                 { b.base.DeferPack(stem) }
func (b *packOnlyBrick) ClearDeferredPack(stem string)         { b.base.ClearDeferredPack(stem) }
func (b *packOnlyBrick) RetirePack(ctx context.Context, stem string) (string, error) {
	return b.base.RetirePack(ctx, stem)
}
func (b *packOnlyBrick) WriteAndPublishPack(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec repack.PackPublishSpec) (repack.HostPack, error) {
	return b.base.WriteAndPublishPack(ctx, src, ids, wOpts, spec)
}
func (b *packOnlyBrick) WriteSplitPacks(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec repack.PackPublishSpec) ([]repack.HostPack, error) {
	return b.base.WriteSplitPacks(ctx, src, ids, wOpts, spec)
}
func (b *packOnlyBrick) BumpPackModTime(ctx context.Context, stem string, minTime time.Time) error {
	return b.base.BumpPackModTime(ctx, stem, minTime)
}
func (b *packOnlyBrick) ExportPacks(ctx context.Context, src object.Reader, spec repack.PackExportSpec) ([]string, error) {
	return b.base.ExportPacks(ctx, src, spec)
}

func (b *packOnlyBrick) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for _, mp := range b.base.packs {
		if _, ok := mp.objs[id]; ok {
			return true, nil
		}
	}
	return false, nil
}

func (b *packOnlyBrick) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, mp := range b.base.packs {
		if obj, ok := mp.objs[id]; ok {
			return obj, nil
		}
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (b *packOnlyBrick) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	seen := make(map[object.ID]struct{})
	for _, mp := range b.base.packs {
		for id := range mp.objs {
			if object.MatchesPrefix(id, hexPrefix) {
				seen[id] = struct{}{}
			}
		}
	}
	switch len(seen) {
	case 0:
		return object.ID{}, &object.MissingObjectError{}
	case 1:
		for id := range seen {
			return id, nil
		}
	}
	cands := slices.Collect(maps.Keys(seen))
	object.SortIDs(cands)
	return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: cands}
}

func (b *packOnlyBrick) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	seen := make(map[object.ID]struct{})
	for _, mp := range b.base.packs {
		for id := range mp.objs {
			seen[id] = struct{}{}
		}
	}
	ids := slices.Collect(maps.Keys(seen))
	object.SortIDs(ids)
	for _, id := range ids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

// looseOnlyBrick implements repack.LooseHost + multi.ReadTier + object.Persister
// purely in memory without OS imports.
type looseOnlyBrick struct {
	mu     sync.Mutex
	format object.Format
	objs   map[object.ID]object.Object
	ages   map[object.ID]time.Time
	nowFn  func() time.Time
}

func newLooseOnlyBrick(format object.Format, nowFn func() time.Time) *looseOnlyBrick {
	return &looseOnlyBrick{
		format: format,
		objs:   make(map[object.ID]object.Object),
		ages:   make(map[object.ID]time.Time),
		nowFn:  nowFn,
	}
}

func (l *looseOnlyBrick) Format() object.Format { return l.format }

func (l *looseOnlyBrick) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.nowFn()
	for _, obj := range objs {
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			return err
		}
		cp, err := object.NewLazyObject(obj.ID(), obj.Kind(), object.NewBytesContent(raw), nil)
		if err != nil {
			return err
		}
		l.objs[obj.ID()] = cp
		l.ages[obj.ID()] = now
	}
	return nil
}

func (l *looseOnlyBrick) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	l.mu.Lock()
	_, ok := l.objs[id]
	l.mu.Unlock()
	return ok, nil
}

func (l *looseOnlyBrick) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	obj, ok := l.objs[id]
	l.mu.Unlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func (l *looseOnlyBrick) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	l.mu.Lock()
	var matches []object.ID
	for id := range l.objs {
		if object.MatchesPrefix(id, hexPrefix) {
			matches = append(matches, id)
		}
	}
	l.mu.Unlock()
	object.SortIDs(matches)
	switch len(matches) {
	case 0:
		return object.ID{}, &object.MissingObjectError{}
	case 1:
		return matches[0], nil
	default:
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
	}
}

func (l *looseOnlyBrick) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	ids := slices.Collect(maps.Keys(l.objs))
	l.mu.Unlock()
	object.SortIDs(ids)
	for _, id := range ids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (l *looseOnlyBrick) ScanLoose(ctx context.Context) (map[object.ID]time.Time, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return maps.Clone(l.ages), nil
}

func (l *looseOnlyBrick) WriteLooseObject(ctx context.Context, id object.ID, kind object.Kind, payload []byte, modTime time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cp, err := object.NewLazyObject(id, kind, object.NewBytesContent(slices.Clone(payload)), nil)
	if err != nil {
		return err
	}
	l.mu.Lock()
	l.objs[id] = cp
	l.ages[id] = modTime
	l.mu.Unlock()
	return nil
}

func (l *looseOnlyBrick) UpdateLooseAge(ctx context.Context, id object.ID, modTime time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.objs[id]; !ok {
		return &object.MissingObjectError{ID: id}
	}
	l.ages[id] = modTime
	return nil
}

func (l *looseOnlyBrick) DeleteLoose(ctx context.Context, id object.ID) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.objs, id)
	delete(l.ages, id)
	return "loose://" + id.String(), nil
}

// hotMemStore implements ONLY object.Store + object.Deleter (7 methods, NOT LooseHost)
// to model stores/object/mem in a mem + pack hybrid topology.
type hotMemStore struct {
	inner *looseOnlyBrick
}

func newHotMemStore(format object.Format, nowFn func() time.Time) *hotMemStore {
	return &hotMemStore{inner: newLooseOnlyBrick(format, nowFn)}
}

func (m *hotMemStore) Format() object.Format { return m.inner.Format() }
func (m *hotMemStore) Has(ctx context.Context, id object.ID) (bool, error) {
	return m.inner.Has(ctx, id)
}
func (m *hotMemStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return m.inner.Object(ctx, id)
}
func (m *hotMemStore) ResolvePrefix(ctx context.Context, p string) (object.ID, error) {
	return m.inner.ResolvePrefix(ctx, p)
}
func (m *hotMemStore) Each(ctx context.Context, fn func(object.ID) error) error {
	return m.inner.Each(ctx, fn)
}
func (m *hotMemStore) Persist(ctx context.Context, objs ...object.Object) error {
	return m.inner.Persist(ctx, objs...)
}
func (m *hotMemStore) Delete(ctx context.Context, ids ...object.ID) error {
	for _, id := range ids {
		if _, err := m.inner.DeleteLoose(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func TestComposeHostPackOnlyTopology(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	packs := newPackOnlyBrick(object.SHA1, now)
	b1, b2, b3 := mustBlob("pack-only-1"), mustBlob("pack-only-2"), mustBlob("pack-only-3")
	packs.base.addPack([]object.Object{b1, b2}, now, repack.PackPublishSpec{})
	packs.base.addPack([]object.Object{b3}, now, repack.PackPublishSpec{})

	host := repack.ComposeHost(repack.HostConfig{
		Subject: "test/pack-only",
		Clock:   packs.base.clock,
		Packs:   packs,
		Loose:   nil, // explicitly pack-only!
	})

	if _, ok := repack.UnwrapAs[repack.LooseHost](host); ok {
		t.Fatal("pack-only ComposeHost must NOT expose LooseHost when Loose is nil")
	}
	if _, ok := repack.UnwrapAs[repack.PinDeferrer](host); !ok {
		t.Fatal("ComposeHost must auto-expose PinDeferrer from Packs")
	}
	if _, ok := repack.UnwrapAs[repack.ModTimeBumper](host); !ok {
		t.Fatal("ComposeHost must auto-expose ModTimeBumper from Packs")
	}
	if _, ok := repack.UnwrapAs[repack.PackExporter](host); !ok {
		t.Fatal("ComposeHost must auto-expose PackExporter from Packs")
	}

	// Operations requiring LooseHost fail cleanly with CapabilityUnavailableError.
	if _, err := repack.PruneLoose(ctx, host, repack.DefaultPruneLooseOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("PruneLoose on pack-only host = %v, want ErrCapabilityUnavailable", err)
	}

	// All-into-one repack succeeds on pack-only host and consolidates 2 packs -> 1 pack.
	repOpts := repack.DefaultOptions()
	repRes, err := repack.Repack(ctx, host, repOpts)
	if err != nil {
		t.Fatalf("Repack(RepackAllIntoOne) on pack-only host failed: %v", err)
	}
	if len(packs.Packs()) != 1 || len(repRes.WrittenPacks) != 1 {
		t.Fatalf("expected 1 consolidated pack, got packs=%d written=%v", len(packs.Packs()), repRes.WrittenPacks)
	}

	// NewDeleter rewrites the pack without deleted b2 while retaining b1 and b3.
	del := repack.NewDeleter(host)
	if err := del.Delete(ctx, b2.ID()); err != nil {
		t.Fatalf("NewDeleter.Delete(b2) on pack-only host failed: %v", err)
	}
	for _, want := range []object.ID{b1.ID(), b3.ID()} {
		if ok, err := packs.Has(ctx, want); err != nil || !ok {
			t.Fatalf("expected %s retained after Delete, got ok=%v err=%v", want, ok, err)
		}
	}
	if ok, err := packs.Has(ctx, b2.ID()); err != nil || ok {
		t.Fatalf("expected %s deleted after Delete, got ok=%v err=%v", b2.ID(), ok, err)
	}
}

func TestComposeHostLooseAndPackTopology(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	packs := newPackOnlyBrick(object.SHA1, now)
	loose := newLooseOnlyBrick(object.SHA1, packs.base.clock.Now)
	bLoose1 := mustBlob("loose-obj-1")
	bLoose2 := mustBlob("loose-obj-2")
	bPacked := mustBlob("packed-obj-1")
	if err := loose.Persist(ctx, bLoose1, bLoose2); err != nil {
		t.Fatal(err)
	}
	packs.base.addPack([]object.Object{bPacked}, now, repack.PackPublishSpec{})

	var durableSyncs, infoPacksSyncs int
	host := repack.ComposeHost(repack.HostConfig{
		Subject: "test/loose+pack",
		Clock:   packs.base.clock,
		Packs:   packs,
		Loose:   loose,
		SyncPriorDurable: func(context.Context) error {
			durableSyncs++
			return nil
		},
		SyncInfoPacks: func(context.Context) error {
			infoPacksSyncs++
			return nil
		},
	})

	if _, ok := repack.UnwrapAs[repack.LooseHost](host); !ok {
		t.Fatal("ComposeHost with Loose must expose LooseHost")
	}

	// IncludeLoose repack packs loose objects and unlinks loose files.
	repOpts := repack.DefaultOptions()
	repOpts.IncludeLoose = true
	if _, err := repack.Repack(ctx, host, repOpts); err != nil {
		t.Fatalf("Repack(IncludeLoose) failed: %v", err)
	}
	remLoose, err := loose.ScanLoose(ctx)
	if err != nil || len(remLoose) != 0 {
		t.Fatalf("expected 0 remaining loose objects, got %v (err=%v)", remLoose, err)
	}
	if durableSyncs == 0 || infoPacksSyncs == 0 {
		t.Fatalf("expected durability and info/packs callbacks invoked, got durable=%d info=%d", durableSyncs, infoPacksSyncs)
	}

	// Add a new loose object and delete both a loose object and a packed object via NewDeleter.
	bLoose3 := mustBlob("loose-obj-3")
	if err := loose.Persist(ctx, bLoose3); err != nil {
		t.Fatal(err)
	}
	del := repack.NewDeleter(host)
	if err := del.Delete(ctx, bLoose3.ID(), bLoose1.ID()); err != nil {
		t.Fatalf("NewDeleter.Delete across loose+pack failed: %v", err)
	}
	if ok, _ := loose.Has(ctx, bLoose3.ID()); ok {
		t.Fatal("expected bLoose3 deleted from loose brick")
	}
	if ok, _ := packs.Has(ctx, bLoose1.ID()); ok {
		t.Fatal("expected bLoose1 deleted from pack brick")
	}
	if ok, _ := packs.Has(ctx, bLoose2.ID()); !ok {
		t.Fatal("expected bLoose2 retained in pack brick")
	}
	if ok, _ := packs.Has(ctx, bPacked.ID()); !ok {
		t.Fatal("expected bPacked retained in pack brick")
	}
}

func TestComposeHostMemAndPackHybridTopology(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	packs := newPackOnlyBrick(object.SHA1, now)
	hotMem := newHotMemStore(object.SHA1, packs.base.clock.Now)

	bArchived1 := mustBlob("archived-1")
	bArchived2 := mustBlob("archived-2")
	packs.base.addPack([]object.Object{bArchived1, bArchived2}, now, repack.PackPublishSpec{})

	packHost := repack.ComposeHost(repack.HostConfig{
		Subject: "test/mem+pack",
		Clock:   packs.base.clock,
		Packs:   packs,
	})

	composite, err := multi.NewCompositeStore(
		object.SHA1,
		multi.StaticTiers(multi.LocalTier(hotMem), multi.LocalTier(packs)),
		multi.StoreOptions{
			WriteRouter: multi.RouteToPersister(hotMem),
			Deleter:     multi.DeleteAll(hotMem, repack.NewDeleter(packHost)),
		},
	)
	if err != nil {
		t.Fatalf("NewCompositeStore(mem+pack) failed: %v", err)
	}

	bHot := mustBlob("hot-in-mem")
	if err := composite.Persist(ctx, bHot); err != nil {
		t.Fatalf("Persist into hotMem failed: %v", err)
	}
	for _, want := range []object.ID{bHot.ID(), bArchived1.ID(), bArchived2.ID()} {
		if ok, err := composite.Has(ctx, want); err != nil || !ok {
			t.Fatalf("expected composite to hold %s, got ok=%v err=%v", want, ok, err)
		}
	}

	del, ok := object.UnwrapAs[object.Deleter](composite)
	if !ok {
		t.Fatal("expected composite mem+pack store to expose object.Deleter")
	}
	if err := del.Delete(ctx, bHot.ID(), bArchived1.ID()); err != nil {
		t.Fatalf("Delete(bHot, bArchived1) failed: %v", err)
	}
	for _, gone := range []object.ID{bHot.ID(), bArchived1.ID()} {
		if ok, _ := composite.Has(ctx, gone); ok {
			t.Fatalf("expected %s deleted from mem+pack composite", gone)
		}
	}
	if ok, _ := composite.Has(ctx, bArchived2.ID()); !ok {
		t.Fatal("expected bArchived2 retained in pack archive")
	}
}

type stubShallowSource struct{}

func (stubShallowSource) ShallowBoundary(context.Context) ([]object.ID, error) {
	return nil, nil
}

func TestComposeHostOptionalCapabilitiesAndProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		hasLoose := rapid.Bool().Draw(rt, "hasLoose")
		hasShallow := rapid.Bool().Draw(rt, "hasShallow")
		hasAlt := rapid.Bool().Draw(rt, "hasAlt")
		hasDurable := rapid.Bool().Draw(rt, "hasDurable")
		hasInfoPacks := rapid.Bool().Draw(rt, "hasInfoPacks")
		hasReclaim := rapid.Bool().Draw(rt, "hasReclaim")
		precious := rapid.Bool().Draw(rt, "precious")

		now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		packs := newPackOnlyBrick(object.SHA1, now)
		cfg := repack.HostConfig{
			Packs:    packs,
			Precious: func() bool { return precious },
		}
		if hasLoose {
			cfg.Loose = newLooseOnlyBrick(object.SHA1, packs.base.clock.Now)
		}
		if hasShallow {
			cfg.Shallow = stubShallowSource{}
		}
		if hasAlt {
			cfg.Alternates = repack.AlternatesSourceFunc(func(context.Context) ([]object.Reader, error) {
				return nil, nil
			})
		}
		if hasDurable {
			cfg.SyncPriorDurable = func(context.Context) error { return nil }
		}
		if hasInfoPacks {
			cfg.SyncInfoPacks = func(context.Context) error { return nil }
		}
		if hasReclaim {
			cfg.ReclaimStaleArtifacts = func(context.Context, time.Time, bool) ([]string, []string) {
				return []string{"t"}, []string{"o"}
			}
		}

		host := repack.ComposeHost(cfg)
		if !host.Owner().IsSet() {
			rt.Fatal("expected ComposeHost with unset cfg.Owner to allocate a non-zero StoreID")
		}
		if host.Precious() != precious {
			rt.Fatalf("Precious() = %v, want %v", host.Precious(), precious)
		}
		if _, ok := repack.UnwrapAs[repack.LooseHost](host); ok != hasLoose {
			rt.Fatalf("LooseHost present = %v, want %v", ok, hasLoose)
		}
		if _, ok := repack.UnwrapAs[shallow.Source](host); ok != hasShallow {
			rt.Fatalf("ShallowSource present = %v, want %v", ok, hasShallow)
		}
		if _, ok := repack.UnwrapAs[repack.AlternatesSource](host); ok != hasAlt {
			rt.Fatalf("AlternatesSource present = %v, want %v", ok, hasAlt)
		}
		if _, ok := repack.UnwrapAs[repack.DurabilitySyncer](host); ok != hasDurable {
			rt.Fatalf("DurabilitySyncer present = %v, want %v", ok, hasDurable)
		}
		if _, ok := repack.UnwrapAs[repack.InfoPacksSyncer](host); ok != hasInfoPacks {
			rt.Fatalf("InfoPacksSyncer present = %v, want %v", ok, hasInfoPacks)
		}
		if _, ok := repack.UnwrapAs[repack.StaleArtifactReclaimer](host); ok != hasReclaim {
			rt.Fatalf("StaleArtifactReclaimer present = %v, want %v", ok, hasReclaim)
		}
	})
}

type nonReaderPackBrick struct {
	repack.PackBrick
}

func TestComposeHostDefaultReaderAdmissionAndCrossTierBinding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	packs := newPackOnlyBrick(object.SHA1, now)
	loose := newLooseOnlyBrick(object.SHA1, packs.base.clock.Now)

	// Store tree + blob ONLY in loose, and store commit ONLY in packs!
	bLeaf := mustBlob("cross-tier-leaf\n")
	eLeaf, err := object.NewEntry("leaf.txt", object.ModeRegular, bLeaf)
	if err != nil {
		t.Fatal(err)
	}
	trFull, err := object.NewTree(ctx, object.SHA1, []object.Entry{eLeaf})
	if err != nil {
		t.Fatal(err)
	}
	sig := object.Identity{Name: "R", Email: "r@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	cFull, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: trFull, Author: sig, Committer: sig, Message: object.NewStringContent("cross-tier\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cRaw, _ := object.ReadAll(ctx, cFull)
	cStandalone, err := object.NewLazyObject(cFull.ID(), object.KindCommit, object.NewBytesContent(cRaw), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := loose.Persist(ctx, bLeaf, trFull); err != nil {
		t.Fatal(err)
	}
	packs.base.addPack([]object.Object{cStandalone}, now, repack.PackPublishSpec{})

	composedHost := repack.ComposeHost(repack.HostConfig{
		Subject: "test/composed-reader",
		Clock:   packs.base.clock,
		Packs:   packs,
		Loose:   loose,
	})
	emptyHost := repack.ComposeHost(repack.HostConfig{
		Subject: "test/empty-reader",
		Packs:   nonReaderPackBrick{PackBrick: packs},
	})

	b256, _ := object.NewBlob(ctx, object.SHA256, object.NewBytesContent([]byte("sha256\n")))
	nullSHA1, _ := object.SHA1.NullID()
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Admission precedence on composedHost.Reader().Object: format mismatch & unset/null ahead of cancellation!
	rd := composedHost.Reader()
	if _, err := rd.Object(cancCtx, b256.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("composedReader.Object(canceled, SHA256) = %v, want ErrFormatMismatch", err)
	}
	for _, absent := range []object.ID{{}, nullSHA1} {
		if _, err := rd.Object(cancCtx, absent); !errors.Is(err, object.ErrInvalidLookupArgument) {
			t.Fatalf("composedReader.Object(canceled, %v) = %v, want ErrInvalidLookupArgument", absent, err)
		}
	}
	if _, err := rd.Object(cancCtx, cFull.ID()); !errors.Is(err, context.Canceled) {
		t.Fatalf("composedReader.Object(canceled, valid) = %v, want context.Canceled", err)
	}

	// Admission on emptyHost.Reader().Object: unset/null rejected with ErrInvalidLookupArgument!
	emptyRd := emptyHost.Reader()
	if _, err := emptyRd.Object(cancCtx, object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("emptyReader.Object(unset) = %v, want ErrInvalidLookupArgument", err)
	}

	// Cross-tier binding: Commit fetched from packs resolves Commit.Tree(ctx) -> Entry -> Blob from loose via object.BindReader(obj, r)!
	gotCommitObj, err := rd.Object(ctx, cFull.ID())
	if err != nil {
		t.Fatalf("rd.Object(cFull): %v", err)
	}
	gotTree, err := gotCommitObj.(object.Commit).Tree(ctx)
	if err != nil {
		t.Fatalf("cross-tier Commit.Tree(ctx) failed (missing BindReader on composedReader): %v", err)
	}
	gotEnt, err := gotTree.Entry(ctx, "leaf.txt")
	if err != nil {
		t.Fatalf("gotTree.Entry(leaf.txt): %v", err)
	}
	leafObj, ok := gotEnt.Object()
	if !ok {
		t.Fatal("expected non-gitlink Entry.Object()")
	}
	leafBytes, err := object.ReadAll(ctx, leafObj)
	if err != nil || string(leafBytes) != "cross-tier-leaf\n" {
		t.Fatalf("cross-tier leaf ReadAll = (%q, %v), want cross-tier-leaf\\n", leafBytes, err)
	}
}

type countingAltReader struct {
	format    object.Format
	inner     object.Reader
	callsByID map[object.ID]int
}

func (c *countingAltReader) Format() object.Format { return c.format }
func (c *countingAltReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if c.callsByID == nil {
		c.callsByID = make(map[object.ID]int)
	}
	c.callsByID[id]++
	return c.inner.Object(ctx, id)
}

func TestComposeHostAlternatesSourceDeduplicationAndNilFuncGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)

	// External alternate holds a tree + blob; local store holds only the root commit + an unreachable loose blob.
	altMem := newMemPackHost(object.SHA1, now)
	altLeaf := mustBlob("alt-leaf-blob")
	altTree := mustTree("leaf.txt", altLeaf)
	altMem.putLoose(altLeaf, now.Add(-3*time.Hour))
	altMem.putLoose(altTree, now.Add(-3*time.Hour))

	localPacks := newPackOnlyBrick(object.SHA1, now)
	localLoose := newLooseOnlyBrick(object.SHA1, localPacks.base.clock.Now)

	author := object.Identity{Name: "Test", Email: "test@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	rootCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      altTree.(object.Tree),
		Author:    author,
		Committer: author,
		Message:   object.NewStringContent("root referencing alternate tree\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	putLoose := func(obj object.Object, age time.Time) {
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			t.Fatal(err)
		}
		if err := localLoose.WriteLooseObject(ctx, obj.ID(), obj.Kind(), raw, age); err != nil {
			t.Fatal(err)
		}
	}

	unreachBlob := mustBlob("local-unreachable")
	putLoose(rootCommit, now.Add(-2*time.Hour))
	putLoose(unreachBlob, now.Add(-2*time.Hour))
	putLoose(altLeaf, now.Add(-2*time.Hour))

	countedAlt := &countingAltReader{format: object.SHA1, inner: altMem.Reader()}

	var (
		nilAltFunc repack.AlternatesSourceFunc
		nilSelect  repack.PackSelectorFunc
	)

	// Nil *Func adapters on HostConfig behave as unset.
	hostNoAlt := repack.ComposeHost(repack.HostConfig{
		Packs:      localPacks,
		Alternates: nilAltFunc,
	})
	if hostNoAlt.MIDX() != nil {
		t.Fatal("expected nil MIDX on HostConfig")
	}
	if _, ok := repack.UnwrapAs[repack.AlternatesSource](hostNoAlt); ok {
		t.Fatal("expected nil AlternatesSourceFunc on HostConfig not to register AlternatesSource")
	}
	if _, ok := repack.UnwrapAs[repack.AlternatesSource](nil); ok {
		t.Fatal("expected UnwrapAs on nil PackHost to return false")
	}

	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s: expected panic on nil", name)
			}
		}()
		fn()
	}
	assertPanics("ComposeHost(nil Packs)", func() {
		_ = repack.ComposeHost(repack.HostConfig{})
	})
	assertPanics("NewDeleter(nil PackHost)", func() {
		_ = repack.NewDeleter(nil)
	})
	assertPanics("DeleteObjects(nil PackHost)", func() {
		_ = repack.DeleteObjects(ctx, nil)
	})
	assertPanics("RunRemovalRound(nil PackHost)", func() {
		_, _ = repack.RunRemovalRound(ctx, nil, repack.DefaultRemovalRoundOptions())
	})

	// ComposeHost with AlternatesSourceFunc supplies alternates for link resolution, existence checks, and DeleteObjects!
	host := repack.ComposeHost(repack.HostConfig{
		Packs:      localPacks,
		Loose:      localLoose,
		Alternates: repack.AlternatesSourceFunc(func(context.Context) ([]object.Reader, error) { return []object.Reader{countedAlt}, nil }),
	})

	// DeleteObjects refuses deleting altLeaf because it is held in AlternatesSource.
	if err := repack.DeleteObjects(ctx, host, altLeaf.ID()); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("DeleteObjects(altLeaf) = %v, want ErrRemovalRefused", err)
	}

	// GC without per-call opts.Alternates resolves rootCommit -> altTree -> altLeaf through HostConfig.Alternates,
	// retaining local altLeaf + rootCommit and removing unreachBlob with 0 AbsentEdges!
	gcOpts := repack.DefaultGCOptions()
	gcOpts.RootSources = []gc.RootSource{gc.StaticRoots(rootCommit.ID())}
	gcOpts.Selector = nilSelect
	gcOpts.GracePeriod = time.Minute
	gcRes, err := repack.GC(ctx, host, gcOpts)
	if err != nil {
		t.Fatalf("GC with HostConfig.Alternates: %v", err)
	}
	if len(gcRes.AbsentEdges) != 0 {
		t.Fatalf("GC AbsentEdges = %v, want empty (resolved via HostConfig.Alternates)", gcRes.AbsentEdges)
	}
	if !slices.Contains(gcRes.Retained, altLeaf.ID()) || !slices.Contains(gcRes.Removed, unreachBlob.ID()) {
		t.Fatalf("GC Retained=%v Removed=%v, want altLeaf retained and unreachBlob removed", gcRes.Retained, gcRes.Removed)
	}

	// Passing the same reader in both HostConfig.Alternates and per-call opts.Alternates deduplicates cleanly:
	// an absent target is probed once on countedAlt rather than twice.
	missingTarget := mustBlob("missing-everywhere")
	danglingTree := mustTree("missing.txt", missingTarget)
	putLoose(danglingTree, now.Add(-2*time.Hour))
	clear(countedAlt.callsByID)

	rrOpts := repack.DefaultRemovalRoundOptions()
	rrOpts.RootSources = []gc.RootSource{gc.StaticRoots(danglingTree.ID())}
	rrOpts.Retention = gc.RetentionRemoveRemovable
	rrOpts.GracePeriod = time.Minute
	rrOpts.Alternates = []object.Reader{countedAlt}
	rrRes, err := repack.RunRemovalRound(ctx, host, rrOpts)
	if err != nil {
		t.Fatalf("RunRemovalRound with duplicate alternate reader: %v", err)
	}
	if len(rrRes.AbsentEdges) != 1 || rrRes.AbsentEdges[0].Target != missingTarget.ID() {
		t.Fatalf("AbsentEdges = %v, want 1 edge to %s", rrRes.AbsentEdges, missingTarget.ID())
	}
	if got := countedAlt.callsByID[missingTarget.ID()]; got != 1 {
		t.Fatalf("countedAlt.callsByID[missingTarget] = %d, want 1 (deduplicated across HostConfig.Alternates and opts.Alternates)", got)
	}

	// Distinct 0-capacity empty slice object.Reader values are never conflated by sameReader.
	zeroCapTargetID = missingTarget.ID()
	zeroCapMissingCalls.Store(0)
	rSlice1 := zeroCapSliceReader{}
	rSlice2 := zeroCapSliceReader{}
	if err := localLoose.WriteLooseObject(ctx, danglingTree.ID(), danglingTree.Kind(), mustRaw(ctx, t, danglingTree), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	hostZeroCap := repack.ComposeHost(repack.HostConfig{
		Packs:      localPacks,
		Loose:      localLoose,
		Alternates: repack.AlternatesSourceFunc(func(context.Context) ([]object.Reader, error) { return []object.Reader{rSlice1}, nil }),
	})
	rrZeroOpts := rrOpts
	rrZeroOpts.Alternates = []object.Reader{rSlice2}
	if _, err := repack.RunRemovalRound(ctx, hostZeroCap, rrZeroOpts); err != nil {
		t.Fatalf("RunRemovalRound with two 0-cap slice readers: %v", err)
	}
	if got := zeroCapMissingCalls.Load(); got != 2 {
		t.Fatalf("distinct 0-cap slice readers called %d times, want 2 (must not equate runtime.zerobase)", got)
	}

	// Struct object.Reader holding an uncomparable dynamic any field (struct{ v any }{v: []int{1}}) never panics in sameReader.
	zeroCapMissingCalls.Store(0)
	if err := localLoose.WriteLooseObject(ctx, danglingTree.ID(), danglingTree.Kind(), mustRaw(ctx, t, danglingTree), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	dynR1 := dynUncomparableAltReader{v: []int{1}}
	dynR2 := dynUncomparableAltReader{v: []int{1}}
	hostDynAlt := repack.ComposeHost(repack.HostConfig{
		Packs:      localPacks,
		Loose:      localLoose,
		Alternates: repack.AlternatesSourceFunc(func(context.Context) ([]object.Reader, error) { return []object.Reader{dynR1}, nil }),
	})
	rrDynOpts := rrOpts
	rrDynOpts.Alternates = []object.Reader{dynR2}
	if _, err := repack.RunRemovalRound(ctx, hostDynAlt, rrDynOpts); err != nil {
		t.Fatalf("RunRemovalRound with dynamically uncomparable struct readers: %v", err)
	}
	if got := zeroCapMissingCalls.Load(); got != 2 {
		t.Fatalf("dynamically uncomparable struct readers called %d times, want 2", got)
	}
}

type dynUncomparableAltReader struct {
	v any
}

func (dynUncomparableAltReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	if id == zeroCapTargetID {
		zeroCapMissingCalls.Add(1)
	}
	return nil, &object.MissingObjectError{ID: id}
}

var (
	zeroCapTargetID     object.ID
	zeroCapMissingCalls atomic.Int64
)

type zeroCapSliceReader []byte

func (zeroCapSliceReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	if id == zeroCapTargetID {
		zeroCapMissingCalls.Add(1)
	}
	return nil, &object.MissingObjectError{ID: id}
}

func mustRaw(ctx context.Context, t *testing.T, obj object.Object) []byte {
	t.Helper()
	b, err := object.ReadAll(ctx, obj)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
