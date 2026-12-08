package multi_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
)

type simpleMemStore struct {
	mu      sync.RWMutex
	format  object.Format
	entries map[object.ID]struct {
		kind object.Kind
		data []byte
	}
}

func newSimpleMemStore(format object.Format) *simpleMemStore {
	return &simpleMemStore{
		format: format,
		entries: make(map[object.ID]struct {
			kind object.Kind
			data []byte
		}),
	}
}

func (s *simpleMemStore) Format() object.Format { return s.format }

func (s *simpleMemStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.entries[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *simpleMemStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	rec, ok := s.entries[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.NewLazyObject(id, rec.kind, object.NewBytesContent(rec.data), s)
}

func (s *simpleMemStore) ResolvePrefix(ctx context.Context, pfx string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, 0, pfx)
	if err != nil {
		return object.ID{}, err
	}
	s.mu.RLock()
	var matches []object.ID
	for id := range s.entries {
		if object.MatchesPrefix(id, norm) {
			matches = append(matches, id)
		}
	}
	s.mu.RUnlock()
	object.SortIDs(matches)
	switch len(matches) {
	case 0:
		return object.ID{}, &object.MissingObjectError{}
	case 1:
		return matches[0], nil
	default:
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: pfx, Candidates: matches}
	}
}

func (s *simpleMemStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	ids := make([]object.ID, 0, len(s.entries))
	for id := range s.entries {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	object.SortIDs(ids)
	for _, id := range ids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *simpleMemStore) Persist(ctx context.Context, objs ...object.Object) error {
	batch, err := object.CollectPersistBatch(ctx, s.format, s, nil, objs...)
	if err != nil {
		return err
	}
	s.mu.Lock()
	for _, b := range batch {
		s.entries[b.Object.ID()] = struct {
			kind object.Kind
			data []byte
		}{kind: b.Kind, data: bytes.Clone(b.Data)}
	}
	s.mu.Unlock()
	return nil
}

type simpleUnion struct {
	stores []object.Store
}

func (u simpleUnion) Object(ctx context.Context, id object.ID) (object.Object, error) {
	for _, st := range u.stores {
		if obj, err := st.Object(ctx, id); err == nil {
			return obj, nil
		}
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (u simpleUnion) Each(ctx context.Context, fn func(object.ID) error) error {
	var ids []object.ID
	for _, st := range u.stores {
		if err := st.Each(ctx, func(id object.ID) error {
			ids = append(ids, id)
			return nil
		}); err != nil {
			return err
		}
	}
	object.SortIDs(ids)
	for _, id := range slices.Compact(ids) {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func TestDissociateStoreAgnosticOrdinaryPromisorConflictAndPrecious(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	local := promisor.WrapStore(newSimpleMemStore(object.SHA1))
	alt := promisor.WrapStore(newSimpleMemStore(object.SHA1))

	bLocal, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("local-blob\n"))
	bAltOrd, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alt-ordinary\n"))
	bAltProm, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alt-promisor\n"))
	e1, _ := object.NewEntry("ord.txt", object.ModeRegular, bAltOrd)
	tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1})

	_ = local.Persist(ctx, bLocal)
	_ = alt.Persist(ctx, bAltOrd, tr)
	_ = alt.PersistPromisor(ctx, bAltProm)

	backend := &memAlternatesBackend{
		location: "mem://alternates",
		data:     []byte("/alt\n"),
	}

	// Precious store refuses Dissociate before touching backend.
	if _, err := multi.Dissociate(ctx, multi.DissociateConfig{
		Format:     object.SHA1,
		Precious:   true,
		Union:      simpleUnion{stores: []object.Store{local, alt}},
		Local:      local,
		Alternates: multi.StaticAlternates(backend),
		Importer:   multi.PersisterImporter(local),
		Backend:    backend,
	}); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("Precious Dissociate = %v, want gc.ErrRemovalRefused", err)
	}

	// Conflict mid-Dissociate retains alternates.
	_, err := multi.Dissociate(ctx, multi.DissociateConfig{
		Format:     object.SHA1,
		Union:      simpleUnion{stores: []object.Store{local, alt}},
		Local:      local,
		Alternates: multi.StaticAlternates(backend, alt),
		Importer:   multi.PersisterImporter(local),
		Backend:    backend,
		BeforeClear: func(context.Context) error {
			backend.data = []byte("/alt\n/extra\n")
			return nil
		},
	})
	if !errors.Is(err, multi.ErrAlternateConflict) {
		t.Fatalf("conflict Dissociate = %v, want ErrAlternateConflict", err)
	}

	// Clean Dissociate on fresh local store imports ordinary & promisor objects, verifies root tree links, and clears alternates.
	local2 := promisor.WrapStore(newSimpleMemStore(object.SHA1))
	_ = local2.Persist(ctx, bLocal)
	backend2 := &memAlternatesBackend{
		location: "mem://alternates2",
		data:     []byte("/alt\n"),
	}
	var synced []object.ID
	res, err := multi.Dissociate(ctx, multi.DissociateConfig{
		Format:     object.SHA1,
		Union:      simpleUnion{stores: []object.Store{local2, alt}},
		Local:      local2,
		Alternates: multi.StaticAlternates(backend2, alt),
		Importer:   multi.PersisterImporter(local2),
		Backend:    backend2,
		RootSources: []gc.RootSource{gc.RootSourceFunc(func(context.Context) ([]object.ID, error) {
			return []object.ID{tr.ID()}, nil
		})},
		SyncLocal: func(_ context.Context, ids []object.ID) error {
			synced = slices.Clone(ids)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Dissociate: %v", err)
	}
	if len(res.ImportedObjects) != 3 || !slices.Equal(res.RemovedEntries, []string{"/alt"}) || len(synced) != 4 {
		t.Fatalf("unexpected DissociateResult: %+v (synced=%v, want all 4 local+imported IDs)", res, synced)
	}
	remBytes, _ := backend2.ReadAlternates(ctx)
	if len(remBytes) != 0 {
		t.Fatalf("expected cleared alternates, got %q", remBytes)
	}
	promObjs, err := local2.PromisorObjects(ctx)
	if err != nil || !slices.Equal(promObjs, []object.ID{bAltProm.ID()}) {
		t.Fatalf("local2.PromisorObjects = (%v, %v), want [%s]", promObjs, err, bAltProm.ID())
	}
	gotOrdObj, err := local2.Object(ctx, bAltOrd.ID())
	if err != nil {
		t.Fatal(err)
	}
	rc, err := gotOrdObj.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotOrdBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(gotOrdBytes) != "alt-ordinary\n" {
		t.Fatalf("imported ordinary payload = %q", gotOrdBytes)
	}
}

type failingAltChecker struct {
	base    *simpleMemStore
	hasErr  error
	promErr error
	ageErr  error
}

func (f *failingAltChecker) Format() object.Format { return f.base.Format() }

func (f *failingAltChecker) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return f.base.Object(ctx, id)
}

func (f *failingAltChecker) Has(ctx context.Context, id object.ID) (bool, error) {
	if f.hasErr != nil {
		return false, f.hasErr
	}
	return f.base.Has(ctx, id)
}

func (f *failingAltChecker) IsPromisorObject(_ context.Context, _ object.ID) (bool, error) {
	if f.promErr != nil {
		return false, f.promErr
	}
	return false, nil
}

func (f *failingAltChecker) Age(_ context.Context, _ object.ID) (time.Time, error) {
	if f.ageErr != nil {
		return time.Time{}, f.ageErr
	}
	return time.Time{}, object.ErrNotFound
}

func TestDissociatePropagatesAlternateCapabilityErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	bAlt, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alt-err-probe\n"))
	altBase := newSimpleMemStore(object.SHA1)
	_ = altBase.Persist(ctx, bAlt)

	storageErr := &object.StorageFailureError{Cause: errors.New("alternate disk failure")}
	corruptErr := &object.CorruptError{Detail: "corrupt alternate promisor index"}
	ageFailErr := &object.StorageFailureError{Cause: errors.New("alternate stat failure")}

	for _, tc := range []struct {
		name string
		alt  *failingAltChecker
		want error
	}{
		{
			name: "Has error",
			alt:  &failingAltChecker{base: altBase, hasErr: storageErr},
			want: storageErr,
		},
		{
			name: "IsPromisorObject error",
			alt:  &failingAltChecker{base: altBase, promErr: corruptErr},
			want: corruptErr,
		},
		{
			name: "Age non-ErrMissing error",
			alt:  &failingAltChecker{base: altBase, ageErr: ageFailErr},
			want: ageFailErr,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := promisor.WrapStore(newSimpleMemStore(object.SHA1))
			backend := &memAlternatesBackend{
				location: "mem://alternates-err",
				data:     []byte("/alt\n"),
			}
			_, err := multi.Dissociate(ctx, multi.DissociateConfig{
				Format:     object.SHA1,
				Union:      simpleUnion{stores: []object.Store{local, altBase}},
				Local:      local,
				Alternates: multi.StaticAlternates(backend, tc.alt),
				Importer:   multi.PersisterImporter(local),
				Backend:    backend,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("Dissociate(%s) = %v, want %v", tc.name, err, tc.want)
			}
			rem, _ := backend.ReadAlternates(ctx)
			if string(rem) != "/alt\n" {
				t.Fatalf("expected alternates retained after %s error, got %q", tc.name, rem)
			}
		})
	}
}

func TestDissociateNonboundaryRootClosurePreHeldSyncAndPhases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sig := object.Identity{Name: "D", Email: "d@example.com", When: object.RecordedTime{Seconds: 1700000000}}

	// 1. Root advanced in BeforeClear to a local commit whose tree/blob is NOT in Local (exists only in alt added after Phase 1):
	// Phase 3 nonboundary root closure MUST fail with MissingObjectError and retain alternates!
	local1 := promisor.WrapStore(newSimpleMemStore(object.SHA1))
	alt1 := promisor.WrapStore(newSimpleMemStore(object.SHA1))
	bInitial, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("initial-alt-blob\n"))
	_ = alt1.Persist(ctx, bInitial)

	bLateLeaf, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("late-alt-only-leaf\n"))
	eLate, _ := object.NewEntry("late.txt", object.ModeRegular, bLateLeaf)
	trLate, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eLate})
	cLateFull, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: trLate, Author: sig, Committer: sig, Message: object.NewStringContent("late-root\n"),
	})
	cLateRaw, _ := object.ReadAll(ctx, cLateFull)
	cLateStandalone, _ := object.NewLazyObject(cLateFull.ID(), object.KindCommit, object.NewBytesContent(cLateRaw), nil)

	var activeRoots []object.ID
	backend1 := &memAlternatesBackend{location: "mem://alt1", data: []byte("/alt\n")}
	_, err := multi.Dissociate(ctx, multi.DissociateConfig{
		Format:     object.SHA1,
		Union:      simpleUnion{stores: []object.Store{local1, alt1}},
		Local:      local1,
		Alternates: multi.StaticAlternates(backend1, alt1),
		Importer:   multi.PersisterImporter(local1),
		Backend:    backend1,
		RootSources: []gc.RootSource{gc.RootSourceFunc(func(context.Context) ([]object.ID, error) {
			return slices.Clone(activeRoots), nil
		})},
		BeforeClear: func(bCtx context.Context) error {
			// Persist ONLY the commit locally, while trLate + bLateLeaf live only in alt1!
			_ = alt1.Persist(bCtx, bLateLeaf, trLate)
			_ = local1.Persist(bCtx, cLateStandalone)
			activeRoots = []object.ID{cLateStandalone.ID()}
			return nil
		},
	})
	var missErr *object.MissingObjectError
	if !errors.Is(err, object.ErrNotFound) || !errors.As(err, &missErr) || missErr.ID != trLate.ID() {
		t.Fatalf("Dissociate(missing root tree in local) = %v (%#v), want MissingObjectError for %s", err, missErr, trLate.ID())
	}
	if rem, _ := backend1.ReadAlternates(ctx); string(rem) != "/alt\n" {
		t.Fatalf("expected alternates retained after missing root dependency, got %q", rem)
	}

	// 2. Shallow boundary parent & promised blob exemptions in Phase 3 nonboundary root walk,
	// PLUS SyncLocal firing even when len(imported) == 0, AND non-nested Phase 1 -> Phase 2 -> Phase 3 lock ordering!
	local2 := promisor.WrapStore(newSimpleMemStore(object.SHA1))
	alt2 := promisor.WrapStore(newSimpleMemStore(object.SHA1))

	bPreHeld, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("already-held-in-both\n"))
	_ = local2.Persist(ctx, bPreHeld)
	_ = alt2.Persist(ctx, bPreHeld)

	bPromisedAbsent, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promised-absent-blob\n"))
	eProm, _ := object.NewEntry("prom.txt", object.ModeRegular, bPromisedAbsent)
	trPromFull, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eProm})
	trPromRaw, _ := object.ReadAll(ctx, trPromFull)
	trPromStandalone, _ := object.NewLazyObject(trPromFull.ID(), object.KindTree, object.NewBytesContent(trPromRaw), nil)
	_ = local2.PersistPromisor(ctx, trPromStandalone)

	cAbsentParent, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: trPromFull, Author: sig, Committer: sig, Message: object.NewStringContent("absent-shallow-parent\n"),
	})
	cShallowRootFull, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: trPromFull, Parents: []object.Commit{cAbsentParent}, Author: sig, Committer: sig, Message: object.NewStringContent("shallow-root\n"),
	})
	cShallowRaw, _ := object.ReadAll(ctx, cShallowRootFull)
	cShallowStandalone, _ := object.NewLazyObject(cShallowRootFull.ID(), object.KindCommit, object.NewBytesContent(cShallowRaw), nil)
	_ = local2.Persist(ctx, cShallowStandalone)

	backend2 := &memAlternatesBackend{location: "mem://alt2", data: []byte("/alt2\n")}
	var events []string
	var syncedIDs []object.ID
	heldLock := false
	res2, err := multi.Dissociate(ctx, multi.DissociateConfig{
		Format:      object.SHA1,
		Union:       simpleUnion{stores: []object.Store{local2, alt2}},
		Local:       local2,
		Alternates:  multi.StaticAlternates(backend2, alt2),
		Importer:    multi.PersisterImporter(local2),
		Backend:     backend2,
		RootSources: []gc.RootSource{gc.StaticRoots(cShallowStandalone.ID())},
		Shallow: shallow.SourceFunc(func(context.Context) ([]object.ID, error) {
			return []object.ID{cShallowStandalone.ID()}, nil
		}),
		HoldExclusive: func(hCtx context.Context, _ time.Duration, fn func(context.Context) error) error {
			if heldLock {
				t.Fatal("nested HoldExclusive detected")
			}
			heldLock = true
			events = append(events, "hold:enter")
			err := fn(hCtx)
			events = append(events, "hold:exit")
			heldLock = false
			return err
		},
		CompactLocal: func(context.Context) ([]string, error) {
			if heldLock {
				t.Fatal("CompactLocal invoked while outer HoldExclusive was still held")
			}
			events = append(events, "compact")
			return []string{"pack-compacted.pack"}, nil
		},
		BeforeImport: func(context.Context) error {
			events = append(events, "beforeImport")
			return nil
		},
		BeforeClear: func(context.Context) error {
			events = append(events, "beforeClear")
			return nil
		},
		SyncLocal: func(_ context.Context, ids []object.ID) error {
			events = append(events, "syncLocal")
			syncedIDs = slices.Clone(ids)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Dissociate(pre-held + shallow + promised): %v", err)
	}
	if len(res2.ImportedObjects) != 0 || !slices.Equal(res2.WrittenPacks, []string{"pack-compacted.pack"}) {
		t.Fatalf("unexpected res2: %+v", res2)
	}
	wantEvents := []string{
		"hold:enter", "beforeImport", "hold:exit",
		"compact",
		"hold:enter", "beforeClear", "syncLocal", "hold:exit",
	}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("phase/lock events = %v, want %v", events, wantEvents)
	}
	wantSynced := object.NormalizeIDSet([]object.ID{bPreHeld.ID(), trPromStandalone.ID(), cShallowStandalone.ID()})
	if !slices.Equal(syncedIDs, wantSynced) {
		t.Fatalf("SyncLocal IDs when len(imported)==0 = %v, want %v", syncedIDs, wantSynced)
	}
}

func TestDissociateNonboundaryClosureShallowLocalParentNonTransitivePromisorAndKindMismatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sig := object.Identity{Name: "D", Email: "d@example.com", When: object.RecordedTime{Seconds: 1700000000}}

	// Case 1: Shallow boundary commit whose parent commit IS held locally, while the parent's ancient tree is absent.
	// Phase 3 MUST NOT cross the shallow boundary commit's parent link even when the parent exists locally.
	{
		local := promisor.WrapStore(newSimpleMemStore(object.SHA1))
		alt := promisor.WrapStore(newSimpleMemStore(object.SHA1))
		bAlt, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alt-blob\n"))
		_ = alt.Persist(ctx, bAlt)

		bAncientAbsent, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ancient-absent\n"))
		eAnc, _ := object.NewEntry("anc.txt", object.ModeRegular, bAncientAbsent)
		trAncientAbsent, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eAnc})
		cLocalParentFull, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree: trAncientAbsent, Author: sig, Committer: sig, Message: object.NewStringContent("local-parent-missing-tree\n"),
		})
		cLocalParentRaw, _ := object.ReadAll(ctx, cLocalParentFull)
		cLocalParentStandalone, _ := object.NewLazyObject(cLocalParentFull.ID(), object.KindCommit, object.NewBytesContent(cLocalParentRaw), nil)
		_ = local.Persist(ctx, cLocalParentStandalone)

		bCurr, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("curr\n"))
		eCurr, _ := object.NewEntry("curr.txt", object.ModeRegular, bCurr)
		trCurr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eCurr})
		cShallowFull, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree: trCurr, Parents: []object.Commit{cLocalParentFull}, Author: sig, Committer: sig, Message: object.NewStringContent("shallow-boundary\n"),
		})
		_ = local.Persist(ctx, bCurr, trCurr)
		cShallowRaw, _ := object.ReadAll(ctx, cShallowFull)
		cShallowStandalone, _ := object.NewLazyObject(cShallowFull.ID(), object.KindCommit, object.NewBytesContent(cShallowRaw), nil)
		_ = local.Persist(ctx, cShallowStandalone)

		backend := &memAlternatesBackend{location: "mem://shallow-local-parent", data: []byte("/alt\n")}
		if _, err := multi.Dissociate(ctx, multi.DissociateConfig{
			Format:      object.SHA1,
			Union:       simpleUnion{stores: []object.Store{local, alt}},
			Local:       local,
			Alternates:  multi.StaticAlternates(backend, alt),
			Importer:    multi.PersisterImporter(local),
			Backend:     backend,
			RootSources: []gc.RootSource{gc.StaticRoots(cShallowStandalone.ID())},
			Shallow:     shallow.StaticSource(cShallowStandalone.ID()),
		}); err != nil {
			t.Fatalf("Dissociate(shallow boundary with locally present parent missing ancient tree) = %v, want nil", err)
		}
	}

	// Case 2: Promisor commit -> locally held ORDINARY (non-promisor) tree -> absent blob.
	// Promisor boundary exemption applies ONLY to direct links of promisor objects, never transitively across ordinary descendants.
	{
		local := promisor.WrapStore(newSimpleMemStore(object.SHA1))
		alt := promisor.WrapStore(newSimpleMemStore(object.SHA1))
		bAlt, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alt-seed\n"))
		_ = alt.Persist(ctx, bAlt)

		bMissingOrdLeaf, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("missing-from-ordinary-tree\n"))
		eOrd, _ := object.NewEntry("ord.txt", object.ModeRegular, bMissingOrdLeaf)
		trOrdFull, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eOrd})
		trOrdRaw, _ := object.ReadAll(ctx, trOrdFull)
		trOrdStandalone, _ := object.NewLazyObject(trOrdFull.ID(), object.KindTree, object.NewBytesContent(trOrdRaw), nil)

		cPromFull, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree: trOrdFull, Author: sig, Committer: sig, Message: object.NewStringContent("promisor-commit\n"),
		})
		cPromRaw, _ := object.ReadAll(ctx, cPromFull)
		cPromStandalone, _ := object.NewLazyObject(cPromFull.ID(), object.KindCommit, object.NewBytesContent(cPromRaw), nil)

		var roots []object.ID
		backend := &memAlternatesBackend{location: "mem://prom-non-transitive", data: []byte("/alt\n")}
		_, err := multi.Dissociate(ctx, multi.DissociateConfig{
			Format:     object.SHA1,
			Union:      simpleUnion{stores: []object.Store{local, alt}},
			Local:      local,
			Alternates: multi.StaticAlternates(backend, alt),
			Importer:   multi.PersisterImporter(local),
			Backend:    backend,
			RootSources: []gc.RootSource{gc.RootSourceFunc(func(context.Context) ([]object.ID, error) {
				return slices.Clone(roots), nil
			})},
			BeforeClear: func(bCtx context.Context) error {
				// cProm is promisor, trOrd is ordinary (NOT promisor), and bMissingOrdLeaf is absent locally.
				_ = local.PersistPromisor(bCtx, cPromStandalone)
				_ = local.Persist(bCtx, trOrdStandalone)
				roots = []object.ID{cPromStandalone.ID()}
				return nil
			},
		})
		var missErr *object.MissingObjectError
		if !errors.Is(err, object.ErrNotFound) || !errors.As(err, &missErr) || missErr.ID != bMissingOrdLeaf.ID() {
			t.Fatalf("Dissociate(promisor commit -> ordinary tree -> absent blob) = %v (%#v), want MissingObjectError for %s", err, missErr, bMissingOrdLeaf.ID())
		}
		if rem, _ := backend.ReadAlternates(ctx); string(rem) != "/alt\n" {
			t.Fatalf("expected alternates retained, got %q", rem)
		}
	}

	// Case 3: Kind mismatch on both revisited and first-visit outgoing links in Phase 3 nonboundary root closure.
	for _, sub := range []struct {
		name      string
		revisited bool
	}{
		{name: "first-visit tree mode pointing to blob", revisited: false},
		{name: "revisited blob re-encountered via directory entry", revisited: true},
	} {
		t.Run(sub.name, func(t *testing.T) {
			local := promisor.WrapStore(newSimpleMemStore(object.SHA1))
			alt := promisor.WrapStore(newSimpleMemStore(object.SHA1))
			bAlt, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alt-seed\n"))
			_ = alt.Persist(ctx, bAlt)

			bTarget, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("actually-a-blob\n"))
			_ = local.Persist(ctx, bTarget)

			var rawTree bytes.Buffer
			if sub.revisited {
				// Entry 1 ("a-file"): regular mode -> visits bTarget as KindBlob first.
				rawTree.WriteString("100644 a-file\x00")
				rawTree.Write(bTarget.ID().RawBytes())
			}
			// Entry ("z-dir"): directory mode 40000 pointing to bTarget (ExpectedKind == KindTree, actual == KindBlob).
			rawTree.WriteString("40000 z-dir\x00")
			rawTree.Write(bTarget.ID().RawBytes())

			badTreeBytes := rawTree.Bytes()
			badTreeID, err := object.HashObject(ctx, object.SHA1, object.KindTree, int64(len(badTreeBytes)), bytes.NewReader(badTreeBytes))
			if err != nil {
				t.Fatal(err)
			}
			badTreeObj, err := object.NewLazyObject(badTreeID, object.KindTree, object.NewBytesContent(badTreeBytes), nil)
			if err != nil {
				t.Fatal(err)
			}

			var roots []object.ID
			backend := &memAlternatesBackend{location: "mem://kind-mismatch", data: []byte("/alt\n")}
			_, err = multi.Dissociate(ctx, multi.DissociateConfig{
				Format:     object.SHA1,
				Union:      simpleUnion{stores: []object.Store{local, alt}},
				Local:      local,
				Alternates: multi.StaticAlternates(backend, alt),
				Importer:   multi.PersisterImporter(local),
				Backend:    backend,
				RootSources: []gc.RootSource{gc.RootSourceFunc(func(context.Context) ([]object.ID, error) {
					return slices.Clone(roots), nil
				})},
				BeforeClear: func(bCtx context.Context) error {
					_ = local.Persist(bCtx, badTreeObj)
					roots = []object.ID{badTreeID}
					return nil
				},
			})
			var kindErr *object.UnexpectedObjectTypeError
			if !errors.Is(err, object.ErrUnexpectedObjectType) || !errors.As(err, &kindErr) || kindErr.ID != bTarget.ID() || kindErr.Expected != object.KindTree || kindErr.Actual != object.KindBlob {
				t.Fatalf("Dissociate(%s) = %v (%#v), want UnexpectedObjectTypeError(ID=%s, Expected=tree, Actual=blob)", sub.name, err, kindErr, bTarget.ID())
			}
			if rem, _ := backend.ReadAlternates(ctx); string(rem) != "/alt\n" {
				t.Fatalf("expected alternates retained after %s, got %q", sub.name, rem)
			}
		})
	}
}
