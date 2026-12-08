package reference_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestFindPrefixConflictDeterministicOrder(t *testing.T) {
	t.Parallel()
	names := map[string]struct{}{
		"refs/heads/a":       {},
		"refs/heads/a/b":     {},
		"refs/heads/a/b/c":   {},
		"refs/heads/other":   {},
		"refs/heads/other-2": {},
	}
	p, d, ok := reference.FindPrefixConflict(names)
	if !ok || p != "refs/heads/a" || d != "refs/heads/a/b" {
		t.Fatalf("FindPrefixConflict = (%q, %q, %v), want (refs/heads/a, refs/heads/a/b, true)", p, d, ok)
	}
}

func TestHasPrefixPairCaseConflictAndChaseSnapshot(t *testing.T) {
	t.Parallel()
	c1 := mustID(t, object.SHA1, '1')
	head := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	brokenLeaf := reference.MustNewName("refs/heads/broken")

	// HasPrefixPair
	if !reference.HasPrefixPair("refs/heads/a", "refs/heads/a/b") || !reference.HasPrefixPair("refs/heads/a/b", "refs/heads/a") {
		t.Fatal("HasPrefixPair failed on true directory/file pair")
	}
	if reference.HasPrefixPair("refs/heads/a", "refs/heads/a") ||
		reference.HasPrefixPair("refs/heads/a", "refs/heads/a-1") ||
		reference.HasPrefixPair("refs/heads/a", "refs/tags/a") {
		t.Fatal("HasPrefixPair returned true for non-conflicting pair")
	}

	// HasCaseConflict
	if !reference.HasCaseConflict("refs/heads/Main", "refs/heads/main") ||
		!reference.HasCaseConflict("refs/Heads/a", "refs/heads/b") ||
		!reference.HasCaseConflict("refs/heads/a", "refs/heads/A/b") {
		t.Fatal("HasCaseConflict failed on true component case collision")
	}
	if reference.HasCaseConflict("refs/heads/main", "refs/heads/main") ||
		reference.HasCaseConflict("refs/heads/a", "refs/heads/a/b") ||
		reference.HasCaseConflict("refs/heads/a", "refs/heads/b") {
		t.Fatal("HasCaseConflict returned true on identical, exact-case prefix, or distinct pair")
	}

	// ChaseSnapshot (direct, unborn, broken at step 0, broken at step > 0, cycle, hop limit)
	snap := map[string]reference.SnapshotEntry{
		"HEAD":              {Value: reference.MustSymbolic(brokenLeaf)},
		"refs/heads/broken": {Broken: true, BrokenDetail: "bad payload"},
		"refs/heads/main":   {Value: reference.MustDirect(c1)},
		"refs/heads/sym":    {Value: reference.MustSymbolic(reference.MustNewName("refs/heads/unborn"))},
	}
	leaf0, _, _, steps0, err0 := reference.ChaseSnapshot(snap, brokenLeaf, 0)
	if !errors.Is(err0, reference.ErrCorrupt) || leaf0 != brokenLeaf || steps0 != 0 {
		t.Fatalf("ChaseSnapshot(broken step 0) = (%q, steps=%d, err=%v), want leaf=%q ErrCorrupt", leaf0, steps0, err0, brokenLeaf)
	}
	leaf1, _, _, steps1, err1 := reference.ChaseSnapshot(snap, head, 0)
	if !errors.Is(err1, reference.ErrCorrupt) || leaf1 != brokenLeaf || steps1 != 1 {
		t.Fatalf("ChaseSnapshot(broken step 1) = (%q, steps=%d, err=%v), want leaf=%q steps=1 ErrCorrupt", leaf1, steps1, err1, brokenLeaf)
	}
	dLeaf, dID, hasDirect, dSteps, dErr := reference.ChaseSnapshot(snap, mainRef, 0)
	if dErr != nil || dLeaf != mainRef || !hasDirect || dID != c1 || dSteps != 0 {
		t.Fatalf("ChaseSnapshot(direct) = (%q, %s, %v, %d, %v)", dLeaf, dID, hasDirect, dSteps, dErr)
	}
	uLeaf, _, uDirect, uSteps, uErr := reference.ChaseSnapshot(snap, reference.MustNewName("refs/heads/sym"), 0)
	if uErr != nil || uDirect || uLeaf.String() != "refs/heads/unborn" || uSteps != 1 {
		t.Fatalf("ChaseSnapshot(unborn) = (%q, %v, %d, %v)", uLeaf, uDirect, uSteps, uErr)
	}
}

func TestPlanBatchExcludedFromEachBrokenEntryNotDeletable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	props := reference.StoreProperties{AtomicScope: reference.AtomicWholeStore}

	snap := map[string]reference.SnapshotEntry{
		"FOO":              {Broken: true, ExcludedFromEach: true, BrokenDetail: "out-of-domain"},
		"refs":             {Broken: true, ExcludedFromEach: true, BrokenDetail: "out-of-domain"},
		"refs/heads/bad..": {Broken: true, BrokenDetail: "corrupt included"},
	}

	rejectOutsideRefs := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		switch req.OriginalName.String() {
		case "refs/heads/main":
			return nil
		default:
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "invalid"}
		}
	})

	// ExcludedFromEach entry is NOT treated as an Each-visible broken reference eligible for unconstrained deletion.
	if _, err := reference.PlanBatch(ctx, object.SHA1, props, snap, reference.Batch{
		Updates: []reference.Update{{Name: reference.RawName("FOO"), Old: reference.ExpectAny(), New: reference.Delete()}},
	}, rejectOutsideRefs); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("PlanBatch delete ExcludedFromEach FOO = %v, want ErrInvalidName", err)
	}
	if _, err := reference.PlanBatch(ctx, object.SHA1, props, snap, reference.Batch{
		Updates: []reference.Update{{Name: reference.RawName("refs/heads/bad.."), Old: reference.ExpectAny(), New: reference.Delete()}},
	}, rejectOutsideRefs); err != nil {
		t.Fatalf("PlanBatch delete included broken ref = %v, want nil", err)
	}
	if _, err := reference.PlanBatch(ctx, object.SHA1, props, snap, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(c1)}},
	}, rejectOutsideRefs); !errors.Is(err, reference.ErrNameConflict) {
		t.Fatalf("PlanBatch create refs/heads/main over ExcludedFromEach refs = %v, want ErrNameConflict", err)
	}

	// ExcludedFromEach entry with an out-of-domain symbolic target projected to Broken by EffectiveSnapshotEntry
	// must preserve ExcludedFromEach so NoDeref unconstrained delete is still rejected.
	symSnap := map[string]reference.SnapshotEntry{
		"FOO": {Value: reference.MustSymbolic(reference.RawName("BAR")), ExcludedFromEach: true},
	}
	rejectBar := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpStoredTarget && req.StoredTarget == "BAR" {
			return &reference.InvalidNameError{Name: "BAR", Reason: "invalid stored target"}
		}
		if req.OriginalName.String() == "FOO" {
			return &reference.InvalidNameError{Name: "FOO", Reason: "invalid operand"}
		}
		return nil
	})
	if _, err := reference.PlanBatch(ctx, object.SHA1, props, symSnap, reference.Batch{
		Updates: []reference.Update{{Name: reference.RawName("FOO"), NoDeref: true, Old: reference.ExpectAny(), New: reference.Delete()}},
	}, rejectBar); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("PlanBatch NoDeref delete ExcludedFromEach symref = %v, want ErrInvalidName", err)
	}
}

func TestPlanBatchZeroValidatorAndMetadataClassifier(t *testing.T) {
	t.Parallel()
	c1 := mustID(t, object.SHA1, '1')
	planned, err := reference.PlanBatch(
		context.Background(),
		object.SHA1,
		reference.StoreProperties{},
		map[string]reference.SnapshotEntry{},
		reference.Batch{
			Updates: []reference.Update{
				{Name: reference.MustNewName("channels/stable"), New: reference.SetDirect(c1)},
				{Name: reference.MustNewName("CURRENT"), New: reference.SetSymbolic(reference.MustNewName("channels/stable")), NoDeref: true},
				{Name: reference.MustNewName("config"), New: reference.SetDirect(c1)},
			},
		},
		nil,
	)
	if err != nil {
		t.Fatalf("PlanBatch zero-validator custom names: %v", err)
	}
	if planned.Profile != "" {
		t.Fatalf("PlanBatch zero-validator Profile = %q, want empty", planned.Profile)
	}
	for _, eff := range planned.Effects {
		if eff.NonReferenceMetadata {
			t.Fatalf("PlanBatch zero-validator marked %q as NonReferenceMetadata", eff.Target)
		}
	}
	customMetaV := scanMetaValidator{
		scan: func(raw string) bool { return strings.HasPrefix(raw, "channels/") },
		meta: func(raw string) bool { return raw == "config" },
	}
	plannedMeta, err := reference.PlanBatch(
		context.Background(),
		object.SHA1,
		reference.StoreProperties{},
		map[string]reference.SnapshotEntry{},
		reference.Batch{
			Updates: []reference.Update{
				{Name: reference.MustNewName("config"), New: reference.SetDirect(c1)},
			},
		},
		customMetaV,
	)
	if err != nil || len(plannedMeta.Effects) != 1 || !plannedMeta.Effects[0].NonReferenceMetadata {
		t.Fatalf("PlanBatch with MetadataClassifier = (%+v, %v), want NonReferenceMetadata=true", plannedMeta, err)
	}
}

func TestPlanBatchExcludeValidatorAndOperationalErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	c1 := mustID(t, object.SHA1, '1')
	isPrivate := func(n reference.Name) bool {
		return n.String() == "HEAD" || strings.HasPrefix(n.String(), "refs/worktree/")
	}
	wtEv := reference.NewExcludeValidator(nil, func(n reference.Name) bool { return !isPrivate(n) })
	snap := map[string]reference.SnapshotEntry{
		"HEAD": {Value: reference.MustSymbolic(mainRef)},
	}
	if _, err := reference.PlanBatch(ctx, object.SHA1, reference.StoreProperties{}, snap, reference.Batch{
		Updates: []reference.Update{{Name: headRef, NoDeref: true, New: reference.SetSymbolic(mainRef)}},
	}, wtEv); err != nil {
		t.Fatalf("PlanBatch NoDeref HEAD -> Symbolic(main) on wtEv = %v, want nil", err)
	}
	if _, err := reference.PlanBatch(ctx, object.SHA1, reference.StoreProperties{}, snap, reference.Batch{
		Updates: []reference.Update{{Name: headRef, New: reference.SetDirect(c1)}},
	}, wtEv); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("PlanBatch dereferenced HEAD -> excluded main on wtEv = %v, want ErrInvalidName", err)
	}

	opBoom := errors.New("validator backend unavailable")
	faulty := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpStoredTarget || req.Op == reference.ValidateOpUpdateOperand {
			return opBoom
		}
		return nil
	})
	brokenCalled := false
	if err := reference.ValidateBatchOperandNames(ctx, []reference.Update{
		{Name: mainRef, Old: reference.ExpectAny(), New: reference.Delete()},
	}, faulty, func(string) (bool, error) {
		brokenCalled = true
		return true, nil
	}); !errors.Is(err, opBoom) || brokenCalled {
		t.Fatalf("ValidateBatchOperandNames operational err = %v (brokenCalled=%v), want %v and brokenCalled=false", err, brokenCalled, opBoom)
	}
	if _, err := reference.PlanBatch(ctx, object.SHA1, reference.StoreProperties{}, snap, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, New: reference.SetDirect(c1)}},
	}, reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpStoredTarget {
			return opBoom
		}
		return nil
	})); !errors.Is(err, opBoom) || errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("PlanBatch operational StoredTarget err = %v, want %v without ErrCorrupt", err, opBoom)
	}
}

func TestPrefixConflictAndPlanBatchProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')

	rapid.Check(t, func(rt *rapid.T) {
		segGen := rapid.StringMatching(`[a-c]{1,2}`)
		pathGen := rapid.Custom(func(rt *rapid.T) string {
			parts := rapid.SliceOfN(segGen, 1, 4).Draw(rt, "parts")
			return "refs/" + strings.Join(parts, "/")
		})
		paths := rapid.SliceOfN(pathGen, 1, 5).Draw(rt, "paths")

		// HasPrefixPair symmetry and oracle equivalence.
		for _, x := range paths {
			for _, y := range paths {
				gotXY := reference.HasPrefixPair(x, y)
				gotYX := reference.HasPrefixPair(y, x)
				want := x != y && (strings.HasPrefix(y, x+"/") || strings.HasPrefix(x, y+"/"))
				if gotXY != want || gotXY != gotYX {
					rt.Fatalf("HasPrefixPair(%q, %q) = %v (rev=%v), want %v", x, y, gotXY, gotYX, want)
				}
			}
		}

		// Deduplicate into unique update batch and compare PlanBatch conflict result against FindPrefixConflict oracle.
		seen := make(map[string]struct{}, len(paths))
		var updates []reference.Update
		for _, p := range paths {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			updates = append(updates, reference.Update{
				Name: reference.MustNewName(p),
				New:  reference.SetDirect(c1),
			})
		}
		_, _, wantConflict := reference.FindPrefixConflict(seen)
		_, err := reference.PlanBatch(ctx, object.SHA1, reference.StoreProperties{}, nil, reference.Batch{
			Updates: updates,
		}, nil)
		if wantConflict {
			if !errors.Is(err, reference.ErrNameConflict) {
				rt.Fatalf("PlanBatch(%v) = %v, want ErrNameConflict", seen, err)
			}
		} else if err != nil {
			rt.Fatalf("PlanBatch(%v) unexpected error: %v", seen, err)
		}
	})
}

func FuzzPrefixConflicts(f *testing.F) {
	stipulate.Covers(f, "REQ-reference-batch-conflict", "REQ-reference-batch-conflict-only")

	f.Add("HEAD", "refs/heads/main", "refs/heads/main/sub")
	f.Add("refs/heads/a", "refs/heads/a-1", "refs/heads/a/b")
	f.Add("//refs///heads//topic", "FETCH_HEAD", "refs/heads/bad..name")
	f.Add("refs/tags/v1.0", "refs/tags/v1.0.lock", "refs/heads/Case")

	f.Fuzz(func(t *testing.T, a, b, c string) {
		set := map[string]struct{}{}
		for _, s := range []string{a, b, c} {
			if s != "" && !strings.HasPrefix(s, "/") && !strings.HasSuffix(s, "/") && !strings.Contains(s, "//") {
				set[s] = struct{}{}
			}
		}
		_, _, gotConflict := reference.FindPrefixConflict(set)
		wantConflict := false
		for x := range set {
			for y := range set {
				if x != y && strings.HasPrefix(y, x+"/") {
					wantConflict = true
				}
			}
		}
		if gotConflict != wantConflict {
			t.Fatalf("FindPrefixConflict(%v) = %v, want %v", set, gotConflict, wantConflict)
		}
	})
}

func TestPlanBatchIndexedConflictsMatchBruteForceRapid(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	id2 := mustID(t, object.SHA1, '2')
	val1 := reference.MustDirect(id1)
	val2 := reference.MustDirect(id2)

	// Pool intentionally includes multi-casing collisions (FOO/FOo/Foo/foo),
	// Unicode SimpleFold cross-ASCII pairs (k/K/\u212A, s/S/\u017F),
	// non-ASCII case folds (ä/Ä), ancestor/descendant chains, and invalid UTF-8.
	pool := []string{
		"refs/heads/a",
		"refs/heads/a/1",
		"refs/heads/a/2",
		"refs/heads/A",
		"refs/heads/A/1",
		"refs/heads/FOO",
		"refs/heads/FOo",
		"refs/heads/Foo",
		"refs/heads/foo",
		"refs/heads/Foo/x",
		"refs/heads/Foo/y",
		"refs/heads/foo/z",
		"refs/heads/k",
		"refs/heads/K",
		"refs/heads/\u212A",
		"refs/heads/s",
		"refs/heads/\u017F",
		"refs/heads/\u00e4",
		"refs/heads/\u00c4",
		"refs/heads/\xff",
		"refs/heads/\xfe",
		"refs/heads/b",
		"refs/heads/b/c",
		"refs/heads/b/c/d",
		"refs/heads/B/e",
	}

	rapid.Check(t, func(rt *rapid.T) {
		partial := rapid.Bool().Draw(rt, "partial")
		caseCheck := rapid.Bool().Draw(rt, "caseCheck")

		existing := make(map[string]reference.SnapshotEntry)
		for _, name := range pool {
			if rapid.Bool().Draw(rt, "ex:"+name) {
				existing[name] = reference.SnapshotEntry{Value: val1}
			}
		}

		numUpdates := rapid.IntRange(0, 8).Draw(rt, "numUpdates")
		chosen := make(map[string]bool, numUpdates)
		updates := make([]reference.Update, 0, numUpdates)
		for i := 0; i < numUpdates; i++ {
			name := rapid.SampledFrom(pool).Draw(rt, fmt.Sprintf("u%d", i))
			if chosen[name] {
				continue
			}
			chosen[name] = true
			op := rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("op%d", i))
			var ns reference.NewState
			switch op {
			case 0:
				ns = reference.SetValue(val2)
			case 1:
				ns = reference.Delete()
			default:
				ns = reference.Unchanged()
			}
			updates = append(updates, reference.Update{
				Name:    reference.RawName(name),
				Old:     reference.ExpectAny(),
				New:     ns,
				NoDeref: true,
			})
		}

		props := reference.StoreProperties{
			AtomicScope:           reference.AtomicWholeStore,
			CaseConflictsPossible: caseCheck,
		}
		gotPlan, gotErr := reference.PlanBatch(ctx, object.SHA1, props, existing, reference.Batch{
			Updates: updates,
			Partial: partial,
		}, nil)

		if !partial {
			// Compute brute-force expected conflict using exported FindPrefixConflictForName / FindCaseConflictForName.
			proposed := maps.Clone(existing)
			for _, u := range updates {
				switch u.New.Kind() {
				case reference.UpdateSet:
					proposed[u.Name.String()] = reference.SnapshotEntry{Value: u.New.Value()}
				case reference.UpdateDelete:
					delete(proposed, u.Name.String())
				}
			}
			var wantPrefixIdx = -1
			var wantPrefixOther string
			for i, u := range updates {
				if u.New.Kind() != reference.UpdateSet {
					continue
				}
				if other, ok := reference.FindPrefixConflictForName(proposed, u.Name.String()); ok {
					wantPrefixIdx = i
					wantPrefixOther = other
					break
				}
			}
			if wantPrefixIdx >= 0 {
				var nc *reference.NameConflictError
				if !errors.As(gotErr, &nc) || nc.Index != wantPrefixIdx || nc.Conflicting.String() != wantPrefixOther {
					rt.Fatalf("atomic prefix mismatch: got %v (%+v), want idx=%d conflicting=%q", gotErr, nc, wantPrefixIdx, wantPrefixOther)
				}
				return
			}
			if caseCheck {
				var wantCaseIdx = -1
				var wantCaseOther string
				for i, u := range updates {
					if u.New.Kind() != reference.UpdateSet {
						continue
					}
					if other, ok := reference.FindCaseConflictForName(proposed, u.Name.String()); ok {
						wantCaseIdx = i
						wantCaseOther = other
						break
					}
				}
				if wantCaseIdx >= 0 {
					var cc *reference.CaseConflictError
					if !errors.As(gotErr, &cc) || cc.Index != wantCaseIdx || cc.Conflicting.String() != wantCaseOther {
						rt.Fatalf("atomic case mismatch: got %v (%+v), want idx=%d conflicting=%q", gotErr, cc, wantCaseIdx, wantCaseOther)
					}
					return
				}
			}
			if gotErr != nil {
				rt.Fatalf("atomic unexpected err: %v", gotErr)
			}
			return
		}

		// Partial batch brute-force oracle.
		if gotErr != nil {
			rt.Fatalf("partial unexpected err: %v", gotErr)
		}
		working := maps.Clone(existing)
		for _, u := range updates {
			if u.New.Kind() == reference.UpdateDelete {
				delete(working, u.Name.String())
			}
		}
		for i, u := range updates {
			out := gotPlan.Outcomes[i]
			if u.New.Kind() != reference.UpdateSet {
				if out.Rejected {
					rt.Fatalf("partial non-set update %d unexpectedly rejected: %+v", i, out)
				}
				continue
			}
			if other, ok := reference.FindPrefixConflictForName(working, u.Name.String()); ok {
				var nc *reference.NameConflictError
				if !out.Rejected || out.Kind != reference.ErrNameConflict || !errors.As(out.Err, &nc) || nc.Conflicting.String() != other {
					rt.Fatalf("partial prefix mismatch at %d (%q): got %+v, want conflicting=%q", i, u.Name, out, other)
				}
				continue
			}
			if caseCheck {
				if other, ok := reference.FindCaseConflictForName(working, u.Name.String()); ok {
					var cc *reference.CaseConflictError
					if !out.Rejected || out.Kind != reference.ErrCaseConflict || !errors.As(out.Err, &cc) || cc.Conflicting.String() != other {
						rt.Fatalf("partial case mismatch at %d (%q): got %+v, want conflicting=%q", i, u.Name, out, other)
					}
					continue
				}
			}
			if out.Rejected || !out.Applied {
				rt.Fatalf("partial valid update %d (%q) unexpectedly rejected: %+v", i, u.Name, out)
			}
			working[u.Name.String()] = reference.SnapshotEntry{Value: u.New.Value()}
		}
	})
}

func TestPlanBatchLargeBatchIndexedConflicts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	id2 := mustID(t, object.SHA1, '2')
	val1 := reference.MustDirect(id1)
	val2 := reference.MustDirect(id2)

	const numExisting = 2000
	const numUpdates = 500
	existing := make(map[string]reference.SnapshotEntry, numExisting)
	for i := 0; i < numExisting; i++ {
		existing[fmt.Sprintf("refs/heads/branch-%05d", i)] = reference.SnapshotEntry{Value: val1}
	}
	updates := make([]reference.Update, 0, numUpdates)
	for i := 0; i < numUpdates; i++ {
		updates = append(updates, reference.Update{
			Name:    reference.MustNewName(fmt.Sprintf("refs/tags/tag-%05d", i)),
			Old:     reference.ExpectNoRef(),
			New:     reference.SetValue(val2),
			NoDeref: true,
		})
	}
	props := reference.StoreProperties{
		AtomicScope:           reference.AtomicWholeStore,
		CaseConflictsPossible: true,
	}
	plan, err := reference.PlanBatch(ctx, object.SHA1, props, existing, reference.Batch{Updates: updates}, nil)
	if err != nil {
		t.Fatalf("large conflict-free PlanBatch: %v", err)
	}
	if len(plan.Outcomes) != numUpdates {
		t.Fatalf("len(Outcomes) = %d, want %d", len(plan.Outcomes), numUpdates)
	}

	// Inject one descendant conflict and one case conflict in partial mode.
	updates = append(updates,
		reference.Update{
			Name:    reference.MustNewName("refs/heads/branch-01234/sub"),
			Old:     reference.ExpectNoRef(),
			New:     reference.SetValue(val2),
			NoDeref: true,
		},
		reference.Update{
			Name:    reference.MustNewName("refs/heads/BRANCH-01999"),
			Old:     reference.ExpectNoRef(),
			New:     reference.SetValue(val2),
			NoDeref: true,
		},
	)
	partialPlan, err := reference.PlanBatch(ctx, object.SHA1, props, existing, reference.Batch{
		Updates: updates,
		Partial: true,
	}, nil)
	if err != nil {
		t.Fatalf("large partial PlanBatch: %v", err)
	}
	if !partialPlan.Outcomes[numUpdates].Rejected || partialPlan.Outcomes[numUpdates].Kind != reference.ErrNameConflict {
		t.Fatalf("expected prefix conflict at %d, got %+v", numUpdates, partialPlan.Outcomes[numUpdates])
	}
	if !partialPlan.Outcomes[numUpdates+1].Rejected || partialPlan.Outcomes[numUpdates+1].Kind != reference.ErrCaseConflict {
		t.Fatalf("expected case conflict at %d, got %+v", numUpdates+1, partialPlan.Outcomes[numUpdates+1])
	}

	// Deterministic anchor: in a partial batch with empty existing state, earlier
	// accepted Set updates populate addedDescMin so a later ancestor Set fails
	// with the lexicographically smallest newly-added descendant.
	dynPlan, err := reference.PlanBatch(ctx, object.SHA1, props, nil, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/dyn/z"), Old: reference.ExpectNoRef(), New: reference.SetValue(val2), NoDeref: true},
			{Name: reference.MustNewName("refs/heads/dyn/a"), Old: reference.ExpectNoRef(), New: reference.SetValue(val2), NoDeref: true},
			{Name: reference.MustNewName("refs/heads/dyn"), Old: reference.ExpectNoRef(), New: reference.SetValue(val2), NoDeref: true},
		},
	}, nil)
	if err != nil {
		t.Fatalf("partial dynamic descendant PlanBatch: %v", err)
	}
	var dynNC *reference.NameConflictError
	if !dynPlan.Outcomes[2].Rejected || !errors.As(dynPlan.Outcomes[2].Err, &dynNC) || dynNC.Conflicting.String() != "refs/heads/dyn/a" {
		t.Fatalf("dynamic descendant outcome = %+v, want NameConflictError conflicting with refs/heads/dyn/a", dynPlan.Outcomes[2])
	}
}
