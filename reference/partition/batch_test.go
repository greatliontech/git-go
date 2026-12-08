package partition_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"pgregory.net/rapid"
	"slices"
	"strings"
	"testing"
)

func TestPartitionRoutingDereferenceConflictsAndReflog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	c2 := mustID(t, object.SHA1, '2')
	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	wtPriv := reference.MustNewName("refs/worktree/state")
	ident := object.Identity{Name: "Test", Email: "t@e"}
	ident.When.Seconds = 100

	shared := reflog.Attach(newMemLeaf(object.SHA1), newStubReflogBackend(reflog.Properties{
		Retention: reflog.RetentionDeletedOnRefDelete,
	}))
	private := reflog.Attach(newMemLeaf(object.SHA1), newStubReflogBackend(reflog.Properties{
		Retention:      reflog.RetentionDeletedOnRefDelete,
		TrackedSymref:  head,
		RetargetSymref: head,
	}))

	isPriv := pattern.Func(func(s string) bool {
		return s == "HEAD" || strings.HasPrefix(s, "refs/worktree/")
	})
	ps := partition.New(shared, partition.Options{
		Private:       private,
		PrivateNames:  isPriv,
		StoreIdentity: reference.StoreIDFrom("composite-1"),
	})
	gotPriv, gotShared := ps.Partitions()
	if gotPriv == nil || gotShared == nil {
		t.Fatalf("unexpected Partitions(): (%v, %v)", gotPriv, gotShared)
	}
	if !ps.IsPrivate(head) || !ps.IsPrivate(wtPriv) || ps.IsPrivate(main) {
		t.Fatal("IsPrivate routing mismatch")
	}

	// Set private HEAD -> shared refs/heads/main, and dereference HEAD -> main across stores.
	if err := reference.Apply(ctx, ps,
		reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
		reference.Update{Name: wtPriv, New: reference.SetDirect(c1)},
	); err != nil {
		t.Fatalf("Apply private refs: %v", err)
	}
	if err := reflog.Apply(ctx, ps,
		reflog.BatchUpdate{Name: head, New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: ident, Message: "commit via HEAD"})},
	); err != nil {
		t.Fatalf("dereference HEAD -> shared main with dual reflog: %v", err)
	}
	// Shared store holds refs/heads/main; private store holds HEAD and refs/worktree/state.
	if v, err := shared.Lookup(ctx, main); err != nil || v.TargetID() != c2 {
		t.Fatalf("shared Lookup(main) = (%v, %v)", v, err)
	}
	if _, err := private.Lookup(ctx, main); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("private Lookup(main) = %v, want ErrNotExist", err)
	}
	// Both private HEAD and shared refs/heads/main received the reflog entry!
	hr, ok := reference.UnwrapAs[reflog.Reader](ps)
	if !ok {
		t.Fatal("ps should expose reflog.Reader when both partitions support it")
	}
	if h, err := hr.History(ctx, head); err != nil || len(h) != 1 || h[0].NewID != c2 {
		t.Fatalf("private HEAD History = (%+v, %v)", h, err)
	}
	if h, err := hr.History(ctx, main); err != nil || len(h) != 1 || h[0].NewID != c2 {
		t.Fatalf("shared main History = (%+v, %v)", h, err)
	}

	// Prefix conflict across private and shared stores is rejected.
	if err := reference.Apply(ctx, ps,
		reference.Update{Name: reference.MustNewName("refs/worktree"), New: reference.SetDirect(c1)},
	); !errors.Is(err, reference.ErrNameConflict) {
		t.Fatalf("cross-partition prefix conflict = %v, want ErrNameConflict", err)
	}

	// StoreRegions prevents self-migration between ps and its child or duplicate identity.
	if err := reference.Migrate(ctx, ps, shared); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate(ps, shared) = %v, want ErrMigrationRefused", err)
	}

	// Rapid property: merged Each scan is strictly sorted and partitions every ref to exactly one store.
	rapid.Check(t, func(rt *rapid.T) {
		sh := newMemLeaf(object.SHA1)
		pr := newMemLeaf(object.SHA1)
		part := partition.New(sh, partition.Options{
			Private:      pr,
			PrivateNames: isPriv,
		})
		names := rapid.SliceOfDistinct(
			rapid.SampledFrom([]string{
				"HEAD",
				"refs/worktree/a",
				"refs/worktree/b",
				"refs/heads/a",
				"refs/heads/b",
				"refs/tags/v1",
			}),
			func(s string) string { return s },
		).Draw(rt, "names")

		updates := make([]reference.Update, 0, len(names))
		for _, raw := range names {
			updates = append(updates, reference.Update{
				Name: reference.MustNewName(raw),
				New:  reference.SetDirect(c1),
			})
		}
		if _, err := part.Update(ctx, reference.Batch{Updates: updates}); err != nil {
			rt.Fatalf("Update: %v", err)
		}
		var seen []string
		if err := part.Each(ctx, "", func(r reference.Ref) error {
			seen = append(seen, r.Name)
			return nil
		}); err != nil {
			rt.Fatalf("Each: %v", err)
		}
		want := slices.Clone(names)
		slices.Sort(want)
		if !slices.Equal(seen, want) {
			rt.Fatalf("Each seen = %v, want %v", seen, want)
		}
	})
}

func TestPartitionCrossStackSwapDerivationAndEnforcement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	id2 := mustID(t, object.SHA1, '2')

	isPriv := pattern.Func(func(raw string) bool {
		return raw == "HEAD" || strings.HasPrefix(raw, "refs/worktree/") || strings.HasPrefix(raw, "refs/priv/sub/")
	})

	newWholeStackPair := func() *partition.Store {
		sh := reflog.Attach(newMemLeaf(object.SHA1), newStubReflogBackend(reflog.Properties{
			Retention: reflog.RetentionDeletedOnRefDelete,
		}))
		pr := reflog.Attach(newMemLeaf(object.SHA1), newStubReflogBackend(reflog.Properties{
			Retention: reflog.RetentionDeletedOnRefDelete,
		}))
		return partition.New(sh, partition.Options{
			Private:      pr,
			PrivateNames: isPriv,
		})
	}

	// Note: refs/worktree is shared while refs/worktree/a is private;
	// refs/priv/sub is shared while refs/priv/sub/b is private!
	wtFile := reference.MustNewName("refs/worktree")
	wtChild := reference.MustNewName("refs/worktree/a")
	privSubFile := reference.MustNewName("refs/priv/sub")
	privSubChild := reference.MustNewName("refs/priv/sub/b")

	// 1. One-directional shared-first transition (delete shared refs/worktree + create private refs/worktree/a) succeeds.
	ps1 := newWholeStackPair()
	if err := reference.Apply(ctx, ps1, reference.Update{Name: wtFile, New: reference.SetDirect(id1)}); err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, ps1,
		reference.Update{Name: wtFile, Old: reference.ExpectID(id1), New: reference.Delete()},
		reference.Update{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
	); err != nil {
		t.Fatalf("shared-first cross-stack transition failed: %v", err)
	}

	// 2. One-directional private-first transition (delete private refs/worktree/a + create shared refs/worktree) succeeds.
	if err := reference.Apply(ctx, ps1,
		reference.Update{Name: wtChild, Old: reference.ExpectID(id2), New: reference.Delete()},
		reference.Update{Name: wtFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)},
	); err != nil {
		t.Fatalf("private-first cross-stack transition failed: %v", err)
	}

	// 3. Bidirectional cross-stack swap (neither shared-first nor private-first avoids an intermediate conflict)
	// is refused with ErrNameConflict in both Update and UpdateWithLog!
	psSwap := newWholeStackPair()
	if err := reference.Apply(ctx, psSwap,
		reference.Update{Name: wtFile, New: reference.SetDirect(id1)},
		reference.Update{Name: privSubChild, New: reference.SetDirect(id1)},
	); err != nil {
		t.Fatal(err)
	}
	_, swapErr := psSwap.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: wtFile, Old: reference.ExpectID(id1), New: reference.Delete()},
			{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			{Name: privSubChild, Old: reference.ExpectID(id1), New: reference.Delete()},
			{Name: privSubFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
		},
	})
	if !errors.Is(swapErr, reference.ErrNameConflict) {
		t.Fatalf("bidirectional cross-stack swap Update = %v, want ErrNameConflict", swapErr)
	}
	_, swapLogErr := reflog.Update(ctx, psSwap, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: wtFile, Old: reference.ExpectID(id1), New: reference.Delete()},
			{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			{Name: privSubChild, Old: reference.ExpectID(id1), New: reference.Delete()},
			{Name: privSubFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
		},
	})
	if !errors.Is(swapLogErr, reference.ErrNameConflict) {
		t.Fatalf("bidirectional cross-stack swap UpdateWithLog = %v, want ErrNameConflict", swapLogErr)
	}

	// 4. Partial mode rejects the later conflicting creation while applying the rest cleanly.
	partRes, partErr := psSwap.Update(ctx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: wtFile, Old: reference.ExpectID(id1), New: reference.Delete()},
			{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			{Name: privSubChild, Old: reference.ExpectID(id1), New: reference.Delete()},
			{Name: privSubFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
		},
	})
	if partErr != nil {
		t.Fatalf("Partial cross-stack swap Update = %v, want nil", partErr)
	}
	if !partRes.Outcomes[3].Rejected || !errors.Is(partRes.Outcomes[3].Err, reference.ErrNameConflict) {
		t.Fatalf("expected Outcomes[3] rejected with ErrNameConflict, got %+v", partRes.Outcomes)
	}
	if v, lErr := psSwap.Lookup(ctx, wtChild); lErr != nil || v.TargetID() != id2 {
		t.Fatalf("wtChild after partial batch = (%v, %v), want %s", v, lErr, id2)
	}
	if _, lErr := psSwap.Lookup(ctx, privSubFile); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("privSubFile should remain absent after partial rejection, got %v", lErr)
	}

	// 5. Rapid property: any single-direction prefix replacement succeeds, while any simultaneous opposite-direction swap fails cleanly without mutating state.
	rapid.Check(t, func(rt *rapid.T) {
		ps := newWholeStackPair()
		dirA := rapid.Bool().Draw(rt, "dirA") // true: shared file -> priv child; false: priv child -> shared file
		bothSwap := rapid.Bool().Draw(rt, "bothSwap")

		var initUpdates, batchUpdates []reference.Update
		if dirA {
			initUpdates = append(initUpdates, reference.Update{Name: wtFile, New: reference.SetDirect(id1)})
			batchUpdates = append(batchUpdates,
				reference.Update{Name: wtFile, Old: reference.ExpectID(id1), New: reference.Delete()},
				reference.Update{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			)
		} else {
			initUpdates = append(initUpdates, reference.Update{Name: wtChild, New: reference.SetDirect(id1)})
			batchUpdates = append(batchUpdates,
				reference.Update{Name: wtChild, Old: reference.ExpectID(id1), New: reference.Delete()},
				reference.Update{Name: wtFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			)
		}
		if bothSwap {
			if dirA {
				initUpdates = append(initUpdates, reference.Update{Name: privSubChild, New: reference.SetDirect(id1)})
				batchUpdates = append(batchUpdates,
					reference.Update{Name: privSubChild, Old: reference.ExpectID(id1), New: reference.Delete()},
					reference.Update{Name: privSubFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
				)
			} else {
				initUpdates = append(initUpdates, reference.Update{Name: privSubFile, New: reference.SetDirect(id1)})
				batchUpdates = append(batchUpdates,
					reference.Update{Name: privSubFile, Old: reference.ExpectID(id1), New: reference.Delete()},
					reference.Update{Name: privSubChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
				)
			}
		}
		if err := reference.Apply(ctx, ps, initUpdates...); err != nil {
			rt.Fatalf("init: %v", err)
		}
		_, uErr := ps.Update(ctx, reference.Batch{Updates: batchUpdates})
		if bothSwap {
			if !errors.Is(uErr, reference.ErrNameConflict) {
				rt.Fatalf("expected ErrNameConflict on cross-stack swap, got %v", uErr)
			}
		} else if uErr != nil {
			rt.Fatalf("expected single-direction cross-stack replacement to succeed, got %v", uErr)
		}
	})
}

func TestPartitionStepwiseExecutionOrderAndPerRefSwap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	id2 := mustID(t, object.SHA1, '2')
	committer := object.Identity{Name: "Test", Email: "t@e"}
	committer.When.Seconds = 200

	isPriv := pattern.Func(func(raw string) bool {
		return strings.HasPrefix(raw, "refs/worktree/") || strings.HasPrefix(raw, "refs/bisect/")
	})
	wtFile := reference.MustNewName("refs/worktree")    // shared
	wtChild := reference.MustNewName("refs/worktree/a") // private
	bisFile := reference.MustNewName("refs/bisect")     // shared
	bisChild := reference.MustNewName("refs/bisect/a")  // private

	// Helper asserting that after EVERY child Update call, the live merged view
	// holds zero file/directory prefix conflicts (catching any wrong sharedFirst
	// or unsplit per-ref execution order!).
	newCheckedPair := func(privScope, sharedScope reference.AtomicScope) *partition.Store {
		var ps *partition.Store
		checkConflictFree := func() error {
			if ps == nil {
				return nil
			}
			keys := make(map[string]struct{})
			if err := ps.Each(ctx, "", func(r reference.Ref) error {
				keys[r.Name] = struct{}{}
				return nil
			}); err != nil {
				return err
			}
			if p, d, bad := reference.FindPrefixConflict(keys); bad {
				return fmt.Errorf("%w: intermediate merged prefix conflict %s vs %s", reference.ErrNameConflict, p, d)
			}
			return nil
		}
		priv := newObservedStepLeaf(object.SHA1, privScope, checkConflictFree)
		shared := newObservedStepLeaf(object.SHA1, sharedScope, checkConflictFree)
		ps = partition.New(shared, partition.Options{
			Private:      priv,
			PrivateNames: isPriv,
		})
		return ps
	}

	// 1. ScanSnapshot is always false on 2-partition views, and non-AtomicPerRef
	// children (AtomicWholeStore, AtomicPerStack, or unknown 0) derive TransitionCrossStackSwap.
	for _, tc := range []struct {
		name      string
		priv      reference.Store
		shared    reference.Store
		wantSwapR bool
	}{
		{
			name:      "whole+whole",
			priv:      newObservedStepLeaf(object.SHA1, reference.AtomicWholeStore, nil),
			shared:    newObservedStepLeaf(object.SHA1, reference.AtomicWholeStore, nil),
			wantSwapR: true,
		},
		{
			name:      "stack+whole",
			priv:      newObservedStepLeaf(object.SHA1, reference.AtomicPerStack, nil),
			shared:    newObservedStepLeaf(object.SHA1, reference.AtomicWholeStore, nil),
			wantSwapR: true,
		},
		{
			name:      "perref+whole",
			priv:      newObservedStepLeaf(object.SHA1, reference.AtomicPerRef, nil),
			shared:    newObservedStepLeaf(object.SHA1, reference.AtomicWholeStore, nil),
			wantSwapR: false,
		},
	} {
		ps := partition.New(tc.shared, partition.Options{Private: tc.priv, PrivateNames: isPriv})
		props, ok := reference.PropertiesOf(ps)
		if !ok {
			t.Fatalf("%s: expected PropertyReporter", tc.name)
		}
		if props.ScanSnapshot {
			t.Fatalf("%s: 2-partition ScanSnapshot = true, want false", tc.name)
		}
		gotSwapR := slices.Contains(props.RefusedTransitions, reference.TransitionCrossStackSwap)
		if gotSwapR != tc.wantSwapR {
			t.Fatalf("%s: TransitionCrossStackSwap = %v, want %v", tc.name, gotSwapR, tc.wantSwapR)
		}
	}
	// Unknown-scope children (no PropertyReporter) also refuse bidirectional swap in Update.
	noPropsPair := partition.New(newMinimalNoPropsLeaf(object.SHA1), partition.Options{
		Private:      newMinimalNoPropsLeaf(object.SHA1),
		PrivateNames: isPriv,
	})
	if err := reference.Apply(ctx, noPropsPair,
		reference.Update{Name: wtFile, New: reference.SetDirect(id1)},
		reference.Update{Name: bisChild, New: reference.SetDirect(id1)},
	); err != nil {
		t.Fatal(err)
	}
	if _, err := noPropsPair.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: wtFile, Old: reference.ExpectID(id1), New: reference.Delete()},
			{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			{Name: bisChild, Old: reference.ExpectID(id1), New: reference.Delete()},
			{Name: bisFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
		},
	}); !errors.Is(err, reference.ErrNameConflict) {
		t.Fatalf("noPropsPair bidirectional swap = %v, want ErrNameConflict", err)
	}

	// 2. Stepwise conflict-checked one-way & bidirectional swaps across both whole+whole and perRef+whole pairs,
	// exercising both Update and UpdateWithLog!
	for _, scopes := range [][2]reference.AtomicScope{
		{reference.AtomicWholeStore, reference.AtomicWholeStore},
		{reference.AtomicPerRef, reference.AtomicWholeStore},
		{reference.AtomicWholeStore, reference.AtomicPerRef},
	} {
		ps := newCheckedPair(scopes[0], scopes[1])
		// Shared file -> Private child (requires sharedFirst == true!)
		if err := reference.Apply(ctx, ps, reference.Update{Name: wtFile, New: reference.SetDirect(id1)}); err != nil {
			t.Fatal(err)
		}
		if _, err := ps.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: wtFile, Old: reference.ExpectID(id1), New: reference.Delete()},
				{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			},
		}); err != nil {
			t.Fatalf("scopes=%v Update sharedFirst failed intermediate conflict check: %v", scopes, err)
		}
		// Private child -> Shared file via UpdateWithLog (requires sharedFirst == false!)
		if _, err := reflog.Update(ctx, ps, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{Name: wtChild, Old: reference.ExpectID(id2), New: reference.Delete()},
				{Name: wtFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: committer, Message: "to-file"})},
			},
		}); err != nil {
			t.Fatalf("scopes=%v UpdateWithLog privFirst failed intermediate conflict check: %v", scopes, err)
		}

		// Bidirectional D/F swap when at least one side is AtomicPerRef succeeds with zero intermediate conflicts!
		if scopes[0] == reference.AtomicPerRef || scopes[1] == reference.AtomicPerRef {
			if err := reference.Apply(ctx, ps, reference.Update{Name: bisChild, New: reference.SetDirect(id1)}); err != nil {
				t.Fatal(err)
			}
			if _, err := ps.Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: wtFile, Old: reference.ExpectID(id1), New: reference.Delete()},
					{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
					{Name: bisChild, Old: reference.ExpectID(id1), New: reference.Delete()},
					{Name: bisFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
				},
			}); err != nil {
				t.Fatalf("scopes=%v Update bidirectional swap failed: %v", scopes, err)
			}
			// Swap back via UpdateWithLog!
			if _, err := reflog.Update(ctx, ps, reflog.Batch{
				Updates: []reflog.BatchUpdate{
					{Name: wtChild, Old: reference.ExpectID(id2), New: reference.Delete()},
					{Name: wtFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: committer, Message: "swap-wt"})},
					{Name: bisFile, Old: reference.ExpectID(id2), New: reference.Delete()},
					{Name: bisChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: committer, Message: "swap-bis"})},
				},
			}); err != nil {
				t.Fatalf("scopes=%v UpdateWithLog bidirectional swap failed: %v", scopes, err)
			}
		}
	}
}

func TestPartitionGenericMidStepAppliedOutcomesAndPropertiesGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	id2 := mustID(t, object.SHA1, '2')
	committer := object.Identity{Name: "Test", Email: "t@e"}
	committer.When.Seconds = 300

	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	wtFile := reference.MustNewName("refs/worktree")    // shared
	wtChild := reference.MustNewName("refs/worktree/a") // private
	bisFile := reference.MustNewName("refs/bisect")     // shared
	bisChild := reference.MustNewName("refs/bisect/a")  // private

	isPriv := pattern.Func(func(raw string) bool {
		return raw == "HEAD" || strings.HasPrefix(raw, "refs/worktree/") || strings.HasPrefix(raw, "refs/bisect/")
	})

	// 1. 2-step failure in Step 2 preserves Step 1's caller Update (including dereferenced HEAD
	// with original Name="HEAD", Old=ExpectID(id1), NoDeref=false) in Applied & BatchResult.Outcomes.
	{
		privObs, privBack := newObservedStepLeafParts(object.SHA1, reference.AtomicWholeStore, reflog.Properties{
			Retention:     reflog.RetentionDeletedOnRefDelete,
			TrackedSymref: head,
		}, nil)
		sharedObs, sharedBack := newObservedStepLeafParts(object.SHA1, reference.AtomicWholeStore, reflog.Properties{
			Retention: reflog.RetentionDeletedOnRefDelete,
		}, nil)
		ps := partition.New(reflog.Attach(sharedObs, sharedBack), partition.Options{
			Private:      reflog.Attach(privObs, privBack),
			PrivateNames: isPriv,
		})
		if err := reference.Apply(ctx, ps,
			reference.Update{Name: main, New: reference.SetDirect(id1)},
			reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
		); err != nil {
			t.Fatal(err)
		}
		// Dereferencing HEAD targets shared "refs/heads/main" (sharedUpdates), while wtChild targets
		// private "refs/worktree/a" (privUpdates). With sharedFirst == false (default no-conflict order),
		// let's force sharedFirst == true by deleting shared wtFile while creating private wtChild!
		if err := reference.Apply(ctx, ps, reference.Update{Name: wtFile, New: reference.SetDirect(id1)}); err != nil {
			t.Fatal(err)
		}
		privObs.failUpdate = func(_ context.Context, _ *memLeafStore, batch reference.Batch) (reference.BatchResult, bool, error) {
			return reference.BatchResult{}, true, &reference.LockHeldError{Path: "priv.lock"}
		}
		origHeadUpd := reference.Update{Name: head, Old: reference.ExpectID(id1), New: reference.SetDirect(id2), NoDeref: false}
		origDelWT := reference.Update{Name: wtFile, Old: reference.ExpectID(id1), New: reference.Delete()}
		origSetChild := reference.Update{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)}
		res, err := ps.Update(ctx, reference.Batch{
			Updates: []reference.Update{origHeadUpd, origDelWT, origSetChild},
		})
		var lh *reference.LockHeldError
		if !errors.As(err, &lh) {
			t.Fatalf("expected LockHeldError, got %v", err)
		}
		if lh.Index != 2 || lh.Name != wtChild || lh.Update == nil || lh.Update.Name != wtChild {
			t.Fatalf("LockHeldError index/name/update = (%d, %q, %+v), want (2, wtChild, wtChild)", lh.Index, lh.Name, lh.Update)
		}
		if len(lh.Applied) != 2 || lh.Applied[0].Name != head || lh.Applied[0].NoDeref || lh.Applied[1].Name != wtFile {
			t.Fatalf("LockHeldError.Applied = %+v, want caller [HEAD(NoDeref=false), refs/worktree]", lh.Applied)
		}
		if len(res.Outcomes) != 3 || !res.Outcomes[0].Applied || !res.Outcomes[1].Applied || res.Outcomes[2].Applied {
			t.Fatalf("partial BatchResult.Outcomes = %+v, want [true, true, false]", res.Outcomes)
		}

		// Unchanged() with non-nil Log in Step 1 (sharedFirst=true -> shared runs Step 1)
		// is NOT counted as a committed storage mutation when Step 2 (private) fails,
		// and Unchanged(Log) in failing Step 2 keeps Outcomes[i].Applied=true!
		privObs.failUpdate = func(_ context.Context, _ *memLeafStore, _ reference.Batch) (reference.BatchResult, bool, error) {
			return reference.BatchResult{}, true, &reference.LockHeldError{Path: "priv2.lock"}
		}
		unchRes, unchErr := reflog.Update(ctx, ps, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{Name: main, Old: reference.ExpectID(id2), New: reference.Unchanged(), Log: opt.Of(reflog.Input{Committer: committer, Message: "noop-shared"})},
				{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: committer, Message: "priv-fail"})},
			},
		})
		var lhUnch *reference.LockHeldError
		if !errors.As(unchErr, &lhUnch) || len(lhUnch.Applied) != 0 || lhUnch.Name != wtChild {
			t.Fatalf("Unchanged()-only Step 1 failure err=%v Name=%q Applied=%+v, want Name=wtChild & Applied=[]", unchErr, lhUnch.Name, lhUnch.Applied)
		}
		if len(unchRes.Outcomes) != 0 {
			t.Fatalf("Unchanged()-only Step 1 failure Outcomes=%+v, want empty", unchRes.Outcomes)
		}
		// Now mutate bisFile in Step 1 (shared) and fail on [Unchanged(head, Log), SetDirect(wtChild)] in Step 2 (private):
		unchRes2, unchErr2 := reflog.Update(ctx, ps, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{Name: bisFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: committer, Message: "shared-ok"})},
				{Name: head, Old: reference.ExpectTarget(main), New: reference.Unchanged(), NoDeref: true, Log: opt.Of(reflog.Input{Committer: committer, Message: "noop-priv"})},
				{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2), Log: opt.Of(reflog.Input{Committer: committer, Message: "priv-fail"})},
			},
		})
		var lhUnch2 *reference.LockHeldError
		if !errors.As(unchErr2, &lhUnch2) || len(lhUnch2.Applied) != 1 || lhUnch2.Applied[0].Name != bisFile {
			t.Fatalf("Step 2 with Unchanged(Log) err=%v Applied=%+v, want [bisFile]", unchErr2, lhUnch2.Applied)
		}
		if len(unchRes2.Outcomes) != 3 || !unchRes2.Outcomes[0].Applied || !unchRes2.Outcomes[1].Applied || unchRes2.Outcomes[2].Applied {
			t.Fatalf("Step 2 with Unchanged(Log) Outcomes=%+v, want [true, true, false]", unchRes2.Outcomes)
		}
	}

	// 2. 3-step splitPerRef failure in Step 2, Step 3 (with partial per-ref sub-batch commit!),
	// and trailing TrackedSymref AppendHistory failure in UpdateWithLog.
	{
		privObs, privBack := newObservedStepLeafParts(object.SHA1, reference.AtomicPerRef, reflog.Properties{
			Retention:     reflog.RetentionDeletedOnRefDelete,
			TrackedSymref: head,
		}, nil)
		sharedObs, sharedBack := newObservedStepLeafParts(object.SHA1, reference.AtomicWholeStore, reflog.Properties{
			Retention: reflog.RetentionDeletedOnRefDelete,
		}, nil)
		ps := partition.New(reflog.Attach(sharedObs, sharedBack), partition.Options{
			Private:      reflog.Attach(privObs, privBack),
			PrivateNames: isPriv,
		})
		if err := reference.Apply(ctx, ps,
			reference.Update{Name: wtFile, New: reference.SetDirect(id1)},
			reference.Update{Name: bisChild, New: reference.SetDirect(id1)},
		); err != nil {
			t.Fatal(err)
		}
		// Step 1 (delU on privObs: bisChild) succeeds; Step 2 (sharedUpdates) fails -> Applied = [bisChild]!
		sharedObs.failUpdate = func(_ context.Context, _ *memLeafStore, _ reference.Batch) (reference.BatchResult, bool, error) {
			return reference.BatchResult{}, true, &reference.LockHeldError{Path: "tables.list.lock"}
		}
		res2, err2 := ps.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: wtFile, Old: reference.ExpectID(id1), New: reference.Delete()},
				{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
				{Name: bisChild, Old: reference.ExpectID(id1), New: reference.Delete()},
				{Name: bisFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			},
		})
		var lh2 *reference.LockHeldError
		if !errors.As(err2, &lh2) || len(lh2.Applied) != 1 || lh2.Applied[0].Name != bisChild {
			t.Fatalf("Step 2 failure err=%v Applied=%+v, want [refs/bisect/a]", err2, lh2.Applied)
		}
		if len(res2.Outcomes) != 4 || res2.Outcomes[0].Applied || res2.Outcomes[1].Applied || !res2.Outcomes[2].Applied || res2.Outcomes[3].Applied {
			t.Fatalf("Step 2 failure Outcomes=%+v, want [false, false, true, false]", res2.Outcomes)
		}

		// Reset bisChild and fail in Step 3 (restU on privObs) after partially committing 1st set!
		sharedObs.failUpdate = nil
		if err := reference.Apply(ctx, ps, reference.Update{Name: bisChild, New: reference.SetDirect(id1)}); err != nil {
			t.Fatal(err)
		}
		privCall := 0
		privObs.failUpdate = func(ctx context.Context, leaf *memLeafStore, b reference.Batch) (reference.BatchResult, bool, error) {
			privCall++
			if privCall == 2 {
				// Step 3 (restU): commit b.Updates[0] (wtChild), fail on b.Updates[1] (HEAD)!
				_, _ = leaf.Update(ctx, reference.Batch{Updates: b.Updates[:1]})
				return reference.BatchResult{}, true, &reference.LockHeldError{
					Path:    "HEAD.lock",
					Name:    b.Updates[1].Name,
					Update:  reference.CloneUpdatePtr(b.Updates[1]),
					Index:   1,
					Applied: []reference.Update{b.Updates[0]},
				}
			}
			return reference.BatchResult{}, false, nil
		}
		res3, err3 := ps.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: wtFile, Old: reference.ExpectID(id1), New: reference.Delete()},
				{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
				{Name: bisChild, Old: reference.ExpectID(id1), New: reference.Delete()},
				{Name: bisFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
				{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
			},
		})
		var lh3 *reference.LockHeldError
		if !errors.As(err3, &lh3) || lh3.Index != 4 || len(lh3.Applied) != 4 {
			t.Fatalf("Step 3 partial failure err=%v index=%d Applied=%+v, want index=4 & 4 applied", err3, lh3.Index, lh3.Applied)
		}
		if len(res3.Outcomes) != 5 || !res3.Outcomes[0].Applied || !res3.Outcomes[1].Applied || !res3.Outcomes[2].Applied || !res3.Outcomes[3].Applied || res3.Outcomes[4].Applied {
			t.Fatalf("Step 3 Outcomes=%+v, want [true, true, true, true, false]", res3.Outcomes)
		}

		// Trailing TrackedSymref AppendHistory failure in UpdateWithLog attaches Index + Applied + Outcomes!
		privObs.failUpdate = nil
		if err := reference.Apply(ctx, ps,
			reference.Update{Name: main, New: reference.SetDirect(id1)},
			reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
		); err != nil {
			t.Fatal(err)
		}
		privBack.failSet = func(n reference.Name) error {
			if n == head {
				return &reference.LockHeldError{Path: "logs/HEAD.lock"}
			}
			return nil
		}
		logRes, logErr := reflog.Update(ctx, ps, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{Name: main, Old: reference.ExpectID(id1), New: reference.SetDirect(id2), Log: opt.Of(reflog.Input{Committer: committer, Message: "commit"})},
			},
		})
		var lhLog *reference.LockHeldError
		if !errors.As(logErr, &lhLog) || lhLog.Index != 0 || lhLog.Name != main || len(lhLog.Applied) != 1 || lhLog.Applied[0].Name != main {
			t.Fatalf("Trailing symref log failure err=%v index=%d name=%q Applied=%+v", logErr, lhLog.Index, lhLog.Name, lhLog.Applied)
		}
		if len(logRes.Outcomes) != 1 || !logRes.Outcomes[0].Applied {
			t.Fatalf("Trailing symref log failure Outcomes=%+v, want [Applied=true]", logRes.Outcomes)
		}
	}

	// 3. Options.Properties override guard & defensive deep-cloning:
	// Overriding AtomicScope to AtomicPerStack (even over an AtomicPerRef leaf without
	// manually listing TransitionCrossStackSwap) MUST refuse cross-stack swap rather than
	// splitting a stack across two commits, and post-New mutation of caller slices/pointers
	// MUST NOT affect Store properties.
	{
		callerProps := reference.StoreProperties{
			AtomicScope:        reference.AtomicPerStack,
			RefusedTransitions: []reference.RefusedTransition{"custom-refused"},
		}
		callerLogProps := reflog.Properties{
			Retention:     reflog.RetentionDeletedOnRefDelete,
			TrackedSymref: head,
		}
		privLeaf := newObservedStepLeaf(object.SHA1, reference.AtomicPerRef, nil)
		sharedLeaf := newObservedStepLeaf(object.SHA1, reference.AtomicWholeStore, nil)
		ps := partition.New(sharedLeaf, partition.Options{
			Private:          privLeaf,
			PrivateNames:     isPriv,
			Properties:       opt.Of(callerProps),
			ReflogProperties: opt.Of(callerLogProps),
		})
		// Mutate caller structs/slices after New!
		callerProps.AtomicScope = reference.AtomicPerRef
		callerProps.RefusedTransitions[0] = "mutated"
		callerLogProps.TrackedSymref = main

		gotProps, _ := reference.PropertiesOf(ps)
		if gotProps.AtomicScope != reference.AtomicPerStack || gotProps.RefusedTransitions[0] != "custom-refused" {
			t.Fatalf("Properties mutated after New: %+v", gotProps)
		}
		gotLogProps, _ := reflog.PropertiesOf(ps)
		if gotLogProps.TrackedSymref != head {
			t.Fatalf("ReflogProperties mutated after New: %+v", gotLogProps)
		}
		// Mutate returned slice too!
		gotProps.RefusedTransitions[0] = "mutated-after-return"
		gotProps2, _ := reference.PropertiesOf(ps)
		if gotProps2.RefusedTransitions[0] != "custom-refused" {
			t.Fatalf("Returned Properties slice aliased internal state: %+v", gotProps2)
		}

		// Cross-stack bidirectional swap MUST be refused with ErrNameConflict under AtomicPerStack!
		if err := reference.Apply(ctx, ps,
			reference.Update{Name: wtFile, New: reference.SetDirect(id1)},
			reference.Update{Name: bisChild, New: reference.SetDirect(id1)},
		); err != nil {
			t.Fatal(err)
		}
		if _, err := ps.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: wtFile, Old: reference.ExpectID(id1), New: reference.Delete()},
				{Name: wtChild, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
				{Name: bisChild, Old: reference.ExpectID(id1), New: reference.Delete()},
				{Name: bisFile, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			},
		}); !errors.Is(err, reference.ErrNameConflict) {
			t.Fatalf("expected ErrNameConflict under overridden AtomicPerStack, got %v", err)
		}
	}
}
