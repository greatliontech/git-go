package multi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
)

func TestMultiStoreUnionFormationAndReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s1 := &faultyTier{testMemStore: newTestMemStore(object.SHA1), corruptIDs: make(map[object.ID]error)}
	s2 := &faultyTier{testMemStore: newTestMemStore(object.SHA1), corruptIDs: make(map[object.ID]error)}
	s256 := newTestMemStore(object.SHA256)

	// REQ-object-source-union-format: forming a union with a member of a different hash format fails with ErrFormatMismatch.
	if _, err := NewStore(s1, s256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("NewStore(SHA1, SHA256) got %v, want ErrFormatMismatch", err)
	}
	if _, err := NewUnion(object.SHA1, s1, s256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("NewUnion(SHA1, s1, s256) got %v, want ErrFormatMismatch", err)
	}
	if _, err := NewUnion(object.FormatUnset, s1); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("NewUnion(FormatUnset) got %v, want ErrInvalidID", err)
	}

	u := mustNewStore(s1, s2)
	if u.Format() != object.SHA1 {
		t.Fatalf("u.Format() = %v, want sha1", u.Format())
	}
	if members := u.MemberReaders(); len(members) != 2 || members[0] != s1 || members[1] != s2 {
		t.Fatalf("u.MemberReaders() = %v, want [s1 s2]", members)
	}
	if u.UnwrapStore() != s1 {
		t.Fatalf("u.UnwrapStore() = %v, want s1", u.UnwrapStore())
	}

	// Build a cross-tier object graph:
	// - blob is in s1
	// - tree referencing blob is in s2
	// - commit referencing tree is in s1
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("shared payload\n")))
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.Persist(ctx, blob); err != nil {
		t.Fatal(err)
	}
	entry, err := object.NewEntry("shared.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	if err != nil {
		t.Fatal(err)
	}
	treeBytes, _ := object.ReadAll(ctx, tree)
	treeLazy, _ := object.NewLazyObject(tree.ID(), object.KindTree, object.NewBytesContent(treeBytes), nil)
	if err := s2.Persist(ctx, treeLazy); err != nil {
		t.Fatal(err)
	}

	ident := object.Identity{
		Name:  "Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewBytesContent([]byte("cross-tier commit\n")),
	})
	if err != nil {
		t.Fatal(err)
	}
	commitBytes, _ := object.ReadAll(ctx, commit)
	commitLazy, _ := object.NewLazyObject(commit.ID(), object.KindCommit, object.NewBytesContent(commitBytes), nil)
	if err := s1.Persist(ctx, commitLazy); err != nil {
		t.Fatal(err)
	}

	// Navigate Commit (s1) -> Tree (s2) -> Blob (s1) through the union!
	gotObj, err := u.Object(ctx, commit.ID())
	if err != nil {
		t.Fatalf("Object(commit) from union: %v", err)
	}
	gotCommit := gotObj.(object.Commit)
	gotTree, err := gotCommit.Tree(ctx)
	if err != nil {
		t.Fatalf("gotCommit.Tree from union (tier 2): %v", err)
	}
	entries, err := gotTree.Entries(ctx)
	if err != nil || len(entries) != 1 {
		t.Fatalf("gotTree.Entries: (%v, %v)", entries, err)
	}
	gotBlobObj, ok := entries[0].Object()
	if !ok {
		t.Fatalf("expected entry.Object() to be bound to union")
	}
	gotBytes, err := object.ReadAll(ctx, gotBlobObj)
	if err != nil || string(gotBytes) != "shared payload\n" {
		t.Fatalf("ReadAll on child blob got (%q, %v)", string(gotBytes), err)
	}

	// REQ-object-source-union-read: if tier 1 has a corrupt header, the union passes over
	// tier 1's error and succeeds from tier 2!
	fallbackBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("good")))
	s1.corruptIDs[fallbackBlob.ID()] = &object.CorruptError{ID: fallbackBlob.ID(), Detail: "corrupt-type"}
	if err := s2.Persist(ctx, fallbackBlob); err != nil {
		t.Fatal(err)
	}
	if has, err := u.Has(ctx, fallbackBlob.ID()); err != nil || !has {
		t.Fatalf("u.Has should pass over corrupt tier 1 and succeed from tier 2: (%v, %v)", has, err)
	}
	objFromUnion, err := u.Object(ctx, fallbackBlob.ID())
	if err != nil {
		t.Fatalf("u.Object should pass over corrupt tier 1 and succeed from tier 2: %v", err)
	}
	sz, err := objFromUnion.Size(ctx)
	if err != nil || sz != 4 {
		t.Fatalf("objFromUnion.Size got (%d, %v), want (4, nil)", sz, err)
	}
	wholeData, err := object.ReadAll(ctx, objFromUnion)
	if err != nil || objFromUnion.Kind() != object.KindBlob || string(wholeData) != "good" {
		t.Fatalf("ReadAll(objFromUnion) got (%v, %q, %v), want (blob, \"good\", nil)", objFromUnion.Kind(), string(wholeData), err)
	}

	// REQ-object-source-union-error precedence:
	// 1. All missing -> ErrMissing
	missingID, _ := object.ParseID(object.SHA1, "7777777777777777777777777777777777777777")
	if _, err := u.Object(ctx, missingID); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("u.Object(all missing) got %v, want ErrMissing", err)
	}
	// 2. First non-missing error wins when all members fail and none failed with context cancellation:
	s2.corruptIDs[missingID] = &object.CorruptError{ID: missingID, Detail: "invalid-type"}
	if _, err := u.Object(ctx, missingID); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("u.Object(missing in s1, corrupt in s2) got %v, want ErrCorrupt", err)
	}
	// 3. Context cancellation takes precedence over ErrCorrupt and ErrMissing:
	uWithCancel, err := NewUnion(object.SHA1, s2, &cancelOnReadTier{testMemStore: s1.testMemStore})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := uWithCancel.Object(ctx, missingID); !errors.Is(err, context.Canceled) {
		t.Fatalf("uWithCancel.Object(corrupt in tier 1, cancelled in tier 2) got %v, want context.Canceled", err)
	}
	delete(s2.corruptIDs, missingID)
	if _, err := uWithCancel.Has(ctx, missingID); !errors.Is(err, context.Canceled) {
		t.Fatalf("uWithCancel.Has(missing in tier 1, cancelled in tier 2) got %v, want context.Canceled", err)
	}

	// REQ-object-source-union-stream: once a content stream is opened from tier 1, a subsequent failure
	// on that stream is reported directly to the caller and NEVER answered from tier 2!
	streamBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("abcdef")))
	if err := s1.Persist(ctx, streamBlob); err != nil {
		t.Fatal(err)
	}
	if err := s2.Persist(ctx, streamBlob); err != nil {
		t.Fatal(err)
	}
	streamObj, err := u.Object(ctx, streamBlob.ID())
	if err != nil {
		t.Fatal(err)
	}
	rc, err := streamObj.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	buf2 := make([]byte, 2)
	if _, err := io.ReadFull(rc, buf2); err != nil || string(buf2) != "ab" {
		t.Fatalf("initial union stream read got (%q, %v)", string(buf2), err)
	}
	_ = s1.Delete(ctx, streamBlob.ID())
	if _, err := rc.Read(buf2); !errors.Is(err, object.ErrStale) {
		t.Fatalf("union stream after tier 1 deletion got %v, want ErrStale (must not fall back to tier 2)", err)
	}
}

func TestMultiStoreUnionOrderPreservesEarlierNonMissingErrorAheadOfLaterCorrupt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	absentBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("promised-target-in-tier0")))
	if err != nil {
		t.Fatal(err)
	}
	tier0Err := &object.StorageFailureError{ID: absentBlob.ID(), Cause: errors.New("tier0 failure")}
	tier0 := &faultyTier{
		testMemStore: newTestMemStore(object.SHA1),
		corruptIDs:   map[object.ID]error{absentBlob.ID(): tier0Err},
	}
	tier1 := &faultyTier{
		testMemStore: newTestMemStore(object.SHA1),
		corruptIDs:   map[object.ID]error{absentBlob.ID(): &object.CorruptError{ID: absentBlob.ID(), Detail: "bogus-type"}},
	}

	u := mustNewStore(tier0, tier1)
	if _, err := u.Object(ctx, absentBlob.ID()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("u.Object got %v, want ErrStorageFailure from tier0 in union order", err)
	}
}

type agedPhysicalTier struct {
	*testMemStore
	ages    map[object.ID]time.Time
	report  object.VerifyReport
	compRep *object.VerifyReport
	physErr error
}

func (t *agedPhysicalTier) Age(ctx context.Context, id object.ID) (time.Time, error) {
	if err := object.AdmitLookup(ctx, t.format, id); err != nil {
		return time.Time{}, err
	}
	if age, ok := t.ages[id]; ok {
		return age, nil
	}
	return time.Time{}, &object.MissingObjectError{ID: id}
}

func (t *agedPhysicalTier) VerifyPhysical(ctx context.Context) (object.VerifyReport, error) {
	if err := checkContext(ctx); err != nil {
		return object.VerifyReport{}, err
	}
	return t.report, t.physErr
}

type compositePhysTier struct {
	*agedPhysicalTier
}

func (t *compositePhysTier) VerifyCompositePhysical(ctx context.Context) (object.VerifyReport, error) {
	if err := checkContext(ctx); err != nil {
		return object.VerifyReport{}, err
	}
	return *t.compRep, t.physErr
}

func TestDynamicUnionLocalMembershipAgeVerifyAndSizePinning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t1 := time.Unix(1700000100, 0).UTC()
	t2 := time.Unix(1700000200, 0).UTC()
	t3 := time.Unix(1700000900, 0).UTC()

	localA := &agedPhysicalTier{
		testMemStore: newTestMemStore(object.SHA1),
		ages:         make(map[object.ID]time.Time),
		report:       object.VerifyReport{CheckedPacks: []string{"localA.pack"}},
	}
	compRep := object.VerifyReport{Findings: []object.VerificationFinding{{Path: "midx.rev", Status: object.StatusChecked}}}
	localMIDX := &compositePhysTier{
		agedPhysicalTier: &agedPhysicalTier{
			testMemStore: newTestMemStore(object.SHA1),
			ages:         make(map[object.ID]time.Time),
			report:       object.VerifyReport{Findings: []object.VerificationFinding{{Path: "midx", Status: object.StatusUnavailable}}},
			compRep:      &compRep,
		},
	}
	localB := &agedPhysicalTier{
		testMemStore: newTestMemStore(object.SHA1),
		ages:         make(map[object.ID]time.Time),
		report:       object.VerifyReport{CheckedLoose: []string{"aa/bb"}},
	}
	extAlt := &agedPhysicalTier{
		testMemStore: newTestMemStore(object.SHA1),
		ages:         make(map[object.ID]time.Time),
		report: object.VerifyReport{
			CheckedPacks: []string{"alt.pack"},
			Findings:     []object.VerificationFinding{{Path: "alt.pack", Status: object.StatusDamaged}},
		},
	}

	bLocal, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("local-obj\n")))
	bShared, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("shared-obj\n")))
	bAltOnly, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("alt-only\n")))
	_ = localA.Persist(ctx, bLocal, bShared)
	_ = localB.Persist(ctx, bShared)
	_ = extAlt.Persist(ctx, bShared, bAltOnly)
	localA.ages[bLocal.ID()] = t1
	localA.ages[bShared.ID()] = t1
	localB.ages[bShared.ID()] = t2
	extAlt.ages[bShared.ID()] = t3
	extAlt.ages[bAltOnly.ID()] = t3

	includeAlt := true
	dyn, err := NewDynamicUnion(object.SHA1, TierSourceFunc(func(context.Context) ([]Tier, error) {
		tiers := []Tier{LocalTier(localMIDX), LocalTier(localA), LocalTier(localB)}
		if includeAlt {
			tiers = append(tiers, ExternalTier(extAlt))
		}
		return tiers, nil
	}), UnionOptions{})
	if err != nil {
		t.Fatalf("NewDynamicUnion: %v", err)
	}
	if len(dyn.MemberReaders()) != 4 {
		t.Fatalf("MemberReaders len = %d, want 4", len(dyn.MemberReaders()))
	}

	if has, err := dyn.Has(ctx, bAltOnly.ID()); err != nil || !has {
		t.Fatalf("Has(bAltOnly) = (%v, %v), want (true, nil)", has, err)
	}
	if hasLocal, err := dyn.HasLocal(ctx, bAltOnly.ID()); err != nil || hasLocal {
		t.Fatalf("HasLocal(bAltOnly) = (%v, %v), want (false, nil)", hasLocal, err)
	}
	if hasLocal, err := dyn.HasLocal(ctx, bLocal.ID()); err != nil || !hasLocal {
		t.Fatalf("HasLocal(bLocal) = (%v, %v), want (true, nil)", hasLocal, err)
	}

	var localIDs []object.ID
	if err := dyn.LocalEach(ctx, func(id object.ID) error {
		localIDs = append(localIDs, id)
		return nil
	}); err != nil {
		t.Fatalf("LocalEach: %v", err)
	}
	wantLocal := []object.ID{bLocal.ID(), bShared.ID()}
	object.SortIDs(wantLocal)
	if !slices.Equal(localIDs, wantLocal) {
		t.Fatalf("LocalEach = %v, want %v", localIDs, wantLocal)
	}

	// Age returns latest across local tiers (t2 > t1), ignoring newer external tier age t3.
	gotAge, err := dyn.Age(ctx, bShared.ID())
	if err != nil || !gotAge.Equal(t2) {
		t.Fatalf("Age(bShared) = (%v, %v), want %v", gotAge, err, t2)
	}
	if _, err := dyn.Age(ctx, bAltOnly.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Age(bAltOnly) = %v, want ErrMissing", err)
	}

	// VerifyPhysical skips external alternate and uses CompositePhysicalVerifier on localMIDX.
	rep, err := object.VerifyPhysical(ctx, dyn)
	if err != nil || !rep.OK() || len(rep.CheckedPacks) != 1 || len(rep.CheckedLoose) != 1 || len(rep.Findings) != 1 {
		t.Fatalf("VerifyPhysical(dyn) = (%+v, %v)", rep, err)
	}

	// Dynamic removal of alternate updates Has immediately without recreating Union.
	includeAlt = false
	if has, err := dyn.Has(ctx, bAltOnly.ID()); err != nil || has {
		t.Fatalf("Has(bAltOnly) after dynamic drop = (%v, %v), want (false, nil)", has, err)
	}

	// unionContent size pinning: once Size is observed, a mutated size on reopen fails as ErrCorrupt.
	mutStore := newTestMemStore(object.SHA1)
	_ = mutStore.Persist(ctx, bLocal)
	uPin, err := NewUnion(object.SHA1, mutStore)
	if err != nil {
		t.Fatal(err)
	}
	lazy, err := uPin.Object(ctx, bLocal.ID())
	if err != nil {
		t.Fatal(err)
	}
	sz, err := lazy.Size(ctx)
	if err != nil || sz != 10 {
		t.Fatalf("initial Size = (%d, %v), want 10", sz, err)
	}
	mutStore.mu.Lock()
	mutStore.objects[bLocal.ID()] = testMemEntry{kind: object.KindBlob, data: []byte("longer-mutated-payload")}
	mutStore.mu.Unlock()
	if _, err := lazy.Size(ctx); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("Size after size drift = %v, want ErrCorrupt", err)
	}
	if _, err := lazy.Open(ctx); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("Open after size drift = %v, want ErrCorrupt", err)
	}

	// Dynamic format mismatch is caught cleanly.
	badDyn, err := NewDynamicUnion(object.SHA1, TierSourceFunc(func(context.Context) ([]Tier, error) {
		return []Tier{LocalTier(newTestMemStore(object.SHA256))}, nil
	}), UnionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badDyn.Has(ctx, bLocal.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("badDyn.Has = %v, want ErrFormatMismatch", err)
	}
	if _, err := badDyn.MemberReadersContext(ctx); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("badDyn.MemberReadersContext = %v, want ErrFormatMismatch", err)
	}
}

func TestDynamicUnionMemberReadersContextPropagatesErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store := newTestMemStore(object.SHA1)
	var srcErr error
	dyn, err := NewDynamicUnion(object.SHA1, TierSourceFunc(func(callCtx context.Context) ([]Tier, error) {
		if err := callCtx.Err(); err != nil {
			return nil, err
		}
		if srcErr != nil {
			return nil, srcErr
		}
		return []Tier{LocalTier(store)}, nil
	}), UnionOptions{})
	if err != nil {
		t.Fatal(err)
	}

	members, err := dyn.MemberReadersContext(ctx)
	if err != nil || len(members) != 1 || members[0] != store {
		t.Fatalf("MemberReadersContext(ok) = (%v, %v), want [store]", members, err)
	}

	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := dyn.MemberReadersContext(cancCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("MemberReadersContext(canceled) = %v, want context.Canceled", err)
	}

	for _, wantErr := range []error{
		&object.StorageFailureError{Cause: errors.New("disk offline")},
		&object.CorruptError{Detail: "corrupt alternates"},
	} {
		srcErr = wantErr
		if _, err := dyn.MemberReadersContext(ctx); !errors.Is(err, wantErr) {
			t.Fatalf("MemberReadersContext(err=%v) = %v, want exact error", wantErr, err)
		}
	}
}

type rawOptionsPhysTier struct {
	*testMemStore
	path string
}

func (t *rawOptionsPhysTier) VerifyPhysical(ctx context.Context) (object.VerifyReport, error) {
	return t.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{})
}

func (t *rawOptionsPhysTier) VerifyPhysicalWithOptions(ctx context.Context, opts object.VerifyOptions) (object.VerifyReport, error) {
	rep := object.VerifyReport{CheckedLoose: []string{t.path}}
	if opts.OnRawCopy != nil {
		for id, ent := range t.objects {
			if err := opts.OnRawCopy(ctx, t.path, 0, id, []byte(ent.kind.String()), ent.data); err != nil {
				return rep, err
			}
		}
	}
	return rep, nil
}

func TestUnionVerifyPhysicalWithOptionsAndSourcePartitioning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilU *Union
	if _, err := nilU.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nilUnion.VerifyPhysicalWithOptions = %v, want ErrCapabilityUnavailable", err)
	}
	if nilU.LocalObjectSource() != nil || nilU.AlternateObjectSources() != nil {
		t.Fatal("nilUnion partition methods must return nil")
	}

	loc1 := &rawOptionsPhysTier{testMemStore: newTestMemStore(object.SHA1), path: "loc1"}
	loc2 := &rawOptionsPhysTier{testMemStore: newTestMemStore(object.SHA1), path: "loc2"}
	altB := newTestMemStore(object.SHA1)
	altC := newTestMemStore(object.SHA1)

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("b1\n")))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("b2\n")))
	_ = loc1.Persist(ctx, b1)
	_ = loc2.Persist(ctx, b2)

	// Local-only union returns nil LocalObjectSource and nil AlternateObjectSources.
	localOnly, err := NewUnion(object.SHA1, loc1, loc2)
	if err != nil {
		t.Fatal(err)
	}
	if localOnly.LocalObjectSource() != nil || localOnly.AlternateObjectSources() != nil {
		t.Fatal("local-only union should not split sources")
	}
	seenIDs := make(map[object.ID]int)
	rep, err := localOnly.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{
		OnRawCopy: func(_ context.Context, _ string, _ uint64, id object.ID, _ []byte, _ []byte) error {
			seenIDs[id]++
			return nil
		},
	})
	if err != nil || len(rep.CheckedLoose) != 2 || seenIDs[b1.ID()] != 1 || seenIDs[b2.ID()] != 1 {
		t.Fatalf("VerifyPhysicalWithOptions = (%+v, %v), seen=%v", rep, err, seenIDs)
	}

	// PhysicalVerifier-only tier rejects non-nil OnRawCopy with ErrCapabilityUnavailable.
	physOnly := &agedPhysicalTier{testMemStore: newTestMemStore(object.SHA1)}
	uPhysOnly, _ := NewUnion(object.SHA1, physOnly)
	if _, err := uPhysOnly.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{
		OnRawCopy: func(context.Context, string, uint64, object.ID, []byte, []byte) error { return nil },
	}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("PhysicalVerifier-only OnRawCopy = %v, want ErrCapabilityUnavailable", err)
	}

	// Chained & diamond external tiers flatten and deduplicate via SourcePartitionProvider.
	nestedU, err := NewDynamicUnion(object.SHA1, StaticTiers(LocalTier(altB), ExternalTier(altC)), UnionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	diamondU, err := NewDynamicUnion(object.SHA1, StaticTiers(
		LocalTier(loc1),
		ExternalTier(nestedU),
		ExternalTier(altC),
	), UnionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if diamondU.LocalObjectSource() != loc1 {
		t.Fatalf("LocalObjectSource = %v, want loc1", diamondU.LocalObjectSource())
	}
	alts := diamondU.AlternateObjectSources()
	if len(alts) != 2 || alts[0] != altB || alts[1] != altC {
		t.Fatalf("AlternateObjectSources = %v, want [altB, altC]", alts)
	}

	// External-only union (0 local tiers, >=1 external tiers) reports nil LocalObjectSource
	// and expands cleanly inside an outer union without duplicating itself alongside altB.
	extOnlyU, err := NewDynamicUnion(object.SHA1, StaticTiers(ExternalTier(altB)), UnionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if extOnlyU.LocalObjectSource() != nil {
		t.Fatalf("extOnlyU.LocalObjectSource = %v, want nil", extOnlyU.LocalObjectSource())
	}
	outerOverExtOnly, err := NewDynamicUnion(object.SHA1, StaticTiers(
		LocalTier(loc1),
		ExternalTier(extOnlyU),
	), UnionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	outerAlts := outerOverExtOnly.AlternateObjectSources()
	if len(outerAlts) != 1 || outerAlts[0] != altB {
		t.Fatalf("outerOverExtOnly.AlternateObjectSources = %v, want exact [altB]", outerAlts)
	}
}

type hookAfterObjectTier struct {
	ReadTier
	afterObject func(id object.ID)
	staleOnce   map[object.ID]bool
}

func (h *hookAfterObjectTier) Has(ctx context.Context, id object.ID) (bool, error) {
	if h.staleOnce != nil && h.staleOnce[id] {
		delete(h.staleOnce, id)
		return false, &object.StaleError{ID: id}
	}
	return h.ReadTier.Has(ctx, id)
}

func (h *hookAfterObjectTier) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if h.staleOnce != nil && h.staleOnce[id] {
		delete(h.staleOnce, id)
		return nil, &object.StaleError{ID: id}
	}
	obj, err := h.ReadTier.Object(ctx, id)
	if err == nil && h.afterObject != nil {
		h.afterObject(id)
	}
	return obj, err
}

func TestUnionConcurrentTierPromotionRetriesStaleAndPreservesDeletedStale(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("repacked-from-loose-to-pack\n")))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("genuinely-deleted-without-promotion\n")))
	if err != nil {
		t.Fatal(err)
	}

	packTier := newTestMemStore(object.SHA1)
	looseTier := newTestMemStore(object.SHA1)
	if err := looseTier.Persist(ctx, b1, b2); err != nil {
		t.Fatal(err)
	}

	hookedLoose := &hookAfterObjectTier{ReadTier: looseTier}
	u, err := NewUnion(object.SHA1, packTier, hookedLoose)
	if err != nil {
		t.Fatal(err)
	}

	// Acquire lazy objects while both live only in looseTier.
	objPromoted, err := u.Object(ctx, b1.ID())
	if err != nil {
		t.Fatal(err)
	}
	objDeleted, err := u.Object(ctx, b2.ID())
	if err != nil {
		t.Fatal(err)
	}

	// Simulate Repack promoting b1 into packTier and unlinking from looseTier
	// right after looseTier.Object reads the header and before Open/Size runs.
	promoted := false
	hookedLoose.afterObject = func(id object.ID) {
		if id == b1.ID() && !promoted {
			promoted = true
			_ = packTier.Persist(ctx, b1)
			_ = looseTier.Delete(ctx, b1.ID())
		}
	}

	sz, err := objPromoted.Size(ctx)
	if err != nil || sz != uint64(len("repacked-from-loose-to-pack\n")) {
		t.Fatalf("objPromoted.Size after mid-scan promotion = (%d, %v), want (%d, nil)", sz, err, len("repacked-from-loose-to-pack\n"))
	}

	// Reset to looseTier-only and exercise mid-scan promotion during Open.
	_ = packTier.Delete(ctx, b1.ID())
	_ = looseTier.Persist(ctx, b1)
	promoted = false
	rc, err := objPromoted.Open(ctx)
	if err != nil {
		t.Fatalf("objPromoted.Open after mid-scan promotion = %v, want nil", err)
	}
	gotBytes, rErr := io.ReadAll(rc)
	_ = rc.Close()
	if rErr != nil || string(gotBytes) != "repacked-from-loose-to-pack\n" {
		t.Fatalf("objPromoted stream = (%q, %v)", string(gotBytes), rErr)
	}

	// Genuine deletion without promotion into an earlier tier must still report ErrStale (not ErrNotFound).
	deletedOnce := false
	hookedLoose.afterObject = func(id object.ID) {
		if id == b2.ID() && !deletedOnce {
			deletedOnce = true
			_ = looseTier.Delete(ctx, b2.ID())
		}
	}
	if _, err := objDeleted.Open(ctx); !errors.Is(err, object.ErrStale) {
		t.Fatalf("objDeleted.Open after genuine deletion = %v, want ErrStale", err)
	}

	// Fresh stateless Has/Object that hits transient ErrStale on attempt 0 and finds
	// the object cleanly absent on attempt 1 must return (false, nil) / ErrNotFound.
	hookedLoose.staleOnce = map[object.ID]bool{b2.ID(): true}
	if has, err := u.Has(ctx, b2.ID()); err != nil || has {
		t.Fatalf("u.Has after transient ErrStale on retired object = (%v, %v), want (false, nil)", has, err)
	}
	hookedLoose.staleOnce = map[object.ID]bool{b2.ID(): true}
	if _, err := u.Object(ctx, b2.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("u.Object after transient ErrStale on retired object = %v, want ErrNotFound", err)
	}
}

type fastTierStub struct {
	ReadTier
	id            object.ID
	headerKind    object.Kind
	headerSize    uint64
	openKind      object.Kind
	openSize      uint64
	payload       string
	objectCalls   int
	headerCalls   int
	openSzCalls   int
	closedStreams int
}

func (s *fastTierStub) Object(ctx context.Context, id object.ID) (object.Object, error) {
	s.objectCalls++
	return s.ReadTier.Object(ctx, id)
}

func (s *fastTierStub) ReadHeader(ctx context.Context, id object.ID) (object.Kind, uint64, error) {
	s.headerCalls++
	if err := object.AdmitLookup(ctx, object.SHA1, id); err != nil {
		return object.KindInvalid, 0, err
	}
	if id != s.id {
		return object.KindInvalid, 0, &object.MissingObjectError{ID: id}
	}
	return s.headerKind, s.headerSize, nil
}

type fastTierReadCloser struct {
	io.Reader
	onClose func()
}

func (r *fastTierReadCloser) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	return nil
}

func (s *fastTierStub) OpenObjectSized(ctx context.Context, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	s.openSzCalls++
	if err := object.AdmitLookup(ctx, object.SHA1, id); err != nil {
		return object.KindInvalid, 0, nil, err
	}
	if id != s.id {
		return object.KindInvalid, 0, nil, &object.MissingObjectError{ID: id}
	}
	return s.openKind, s.openSize, &fastTierReadCloser{
		Reader:  bytes.NewReader([]byte(s.payload)),
		onClose: func() { s.closedStreams++ },
	}, nil
}

func TestUnionDirectTierHeaderAndSizedOpenConsistencyAndCloseOnMismatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mem := newTestMemStore(object.SHA1)
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("fast-tier-payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Persist(ctx, blob); err != nil {
		t.Fatal(err)
	}

	stub := &fastTierStub{
		ReadTier:   mem,
		id:         blob.ID(),
		headerKind: object.KindBlob,
		headerSize: 18,
		openKind:   object.KindBlob,
		openSize:   18,
		payload:    "fast-tier-payload\n",
	}
	u, err := NewUnion(object.SHA1, stub)
	if err != nil {
		t.Fatal(err)
	}

	obj, err := u.Object(ctx, blob.ID())
	if err != nil {
		t.Fatalf("u.Object: %v", err)
	}
	got, err := object.ReadAll(ctx, obj)
	if err != nil || string(got) != "fast-tier-payload\n" {
		t.Fatalf("ReadAll = (%q, %v)", got, err)
	}
	if stub.objectCalls != 0 || stub.headerCalls != 1 || stub.openSzCalls != 1 || stub.closedStreams != 1 {
		t.Fatalf("fast tier counts = (obj=%d, hdr=%d, openSz=%d, closed=%d), want (0, 1, 1, 1)",
			stub.objectCalls, stub.headerCalls, stub.openSzCalls, stub.closedStreams)
	}

	// Size disagreement with previously recorded size (even when stream bytes match openSize!)
	// must be caught by unionContent.OpenSized's recordOrVerifySize, closing rc immediately.
	stub.openSize = 99
	stub.payload = string(bytes.Repeat([]byte("x"), 99))
	if _, err := object.ReadAll(ctx, obj); !errors.Is(err, object.ErrCorrupt) || stub.closedStreams != 2 {
		t.Fatalf("ReadAll(size mismatch with matching stream length) = %v (closed=%d), want ErrCorrupt with closed=2", err, stub.closedStreams)
	}

	// Kind disagreement on OpenObjectSized must also close the opened stream and report CorruptError.
	stub.openSize = 18
	stub.payload = "fast-tier-payload\n"
	stub.openKind = object.KindTree
	if _, err := obj.Open(ctx); !errors.Is(err, object.ErrCorrupt) || stub.closedStreams != 3 {
		t.Fatalf("Open(kind mismatch) = %v (closed=%d), want ErrCorrupt with closed=3", err, stub.closedStreams)
	}

	// ReadHeader during u.Object must pin the declared size immediately so size drift BEFORE the
	// very first ReadAll/Open/Size call fails with ErrCorrupt and closes the stream.
	stub.openKind = object.KindBlob
	stub.headerSize = 18
	obj2, err := u.Object(ctx, blob.ID())
	if err != nil {
		t.Fatalf("u.Object(obj2): %v", err)
	}
	stub.openSize = 99
	stub.payload = string(bytes.Repeat([]byte("y"), 99))
	if _, err := obj2.Open(ctx); !errors.Is(err, object.ErrCorrupt) || stub.closedStreams != 4 {
		t.Fatalf("Open(size drift before first read) = %v (closed=%d), want ErrCorrupt with closed=4", err, stub.closedStreams)
	}

	// On a non-tierHeaderReader fallback tier, an initial Open(ctx) must record the declared size so
	// subsequent Size(ctx) or Open(ctx) after size drift fails with ErrCorrupt.
	mutStore := newTestMemStore(object.SHA1)
	if err := mutStore.Persist(ctx, blob); err != nil {
		t.Fatal(err)
	}
	uFallback, err := NewUnion(object.SHA1, mutStore)
	if err != nil {
		t.Fatal(err)
	}
	objFallback, err := uFallback.Object(ctx, blob.ID())
	if err != nil {
		t.Fatal(err)
	}
	rcFirst, err := objFallback.Open(ctx)
	if err != nil {
		t.Fatalf("objFallback.Open(first): %v", err)
	}
	_ = rcFirst.Close()
	mutStore.mu.Lock()
	mutStore.objects[blob.ID()] = testMemEntry{kind: object.KindBlob, data: bytes.Repeat([]byte("z"), 42)}
	mutStore.mu.Unlock()
	if _, err := objFallback.Size(ctx); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("objFallback.Size after Open recorded size = %v, want ErrCorrupt", err)
	}
	if _, err := objFallback.Open(ctx); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("objFallback.Open after Open recorded size = %v, want ErrCorrupt", err)
	}
}
