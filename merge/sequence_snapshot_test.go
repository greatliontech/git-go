package merge_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/greatliontech/git-go/merge"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"pgregory.net/rapid"
)

func TestSequenceSnapshotAndRehydrateRoundTripSHA1AndSHA256(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			store := newMemObjStore(format)

			tBase := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("base\n")})
			cBase := mustCommit(ctx, store, tBase, nil, "base\n", 100)
			t1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("one\n")})
			c1 := mustCommit(ctx, store, t1, []object.Commit{cBase}, "one\n", 200)
			tConf := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("conflict\n")})
			cConf := mustCommit(ctx, store, tConf, []object.Commit{cBase}, "conflict\n", 300)
			t2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("conflict\n"), "g.txt": regFile("two\n")})
			c2 := mustCommit(ctx, store, t2, []object.Commit{cConf}, "two\n", 400)

			branchRef := reference.MustNewName("refs/heads/main")
			origRef := reference.MustNewName("ORIG_HEAD")
			exp := reference.ExpectID(cBase.ID())
			req := merge.DefaultRunSequenceRequest()
			req.CurrentTip = cBase
			req.Onto = cBase
			req.BranchBinding = &merge.SequenceRefBinding{Ref: branchRef, Expectation: &exp}
			req.OrigHeadBinding = &merge.SequenceRefBinding{Ref: origRef}
			req.Options.Prepare.Committer = &merge.Actor{
				Name:  "Test",
				Email: "test@example.com",
				When:  &object.RecordedTime{Seconds: 1000},
			}
			req.Instructions = []merge.Instruction{
				{Kind: merge.InstPick, Commit: c1},
				{Kind: merge.InstSquash, Commit: cConf},
				{Kind: merge.InstPick, Commit: c2},
			}

			stopped, err := merge.RunSequence(ctx, store, nil, nil, req)
			if err != nil || !stopped.Stopped || stopped.StopReason != merge.StopConflict {
				t.Fatalf("RunSequence = (%+v, %v), want StopConflict", stopped, err)
			}

			var nilResume *merge.SequenceResume
			if zeroSnap := nilResume.Snapshot(); zeroSnap.Format != 0 {
				t.Fatalf("nilResume.Snapshot().Format = %v, want 0", zeroSnap.Format)
			}

			snap := stopped.Resume.Snapshot()
			if snap.Format != format || snap.Kind != merge.SequenceRebase || snap.StopReason != merge.StopConflict {
				t.Fatalf("unexpected Snapshot header: %+v", snap)
			}
			if snap.Combined == nil || len(snap.GeneratedObjects) == 0 || snap.Branch == nil || snap.Branch.Expectation != exp {
				t.Fatalf("expected Combined, GeneratedObjects, and resolved Branch on stopped squash snapshot: %+v", snap)
			}

			// Structural proof: SequenceSnapshot contains zero interface fields anywhere in its type graph!
			assertNoInterfaceFields(t, reflect.TypeFor[merge.SequenceSnapshot](), make(map[reflect.Type]bool), "SequenceSnapshot")

			// Mutating a separate snapshot's slices/bytes/maps must not mutate live stopped.Resume!
			mutatedSnap := stopped.Resume.Snapshot()
			mutatedSnap.Instructions[0].Label = "mutated"
			for i := range mutatedSnap.GeneratedObjects {
				if len(mutatedSnap.GeneratedObjects[i].Data) > 0 {
					mutatedSnap.GeneratedObjects[i].Data[0] ^= 0xff
					break
				}
			}
			mutatedSnap.Labels["onto"] = object.ID{}

			// Rehydrate from clean snapshot and verify both ContinueSequence and SkipSequence succeed!
			rehydrated, err := merge.RehydrateSequenceResume(ctx, store, snap, merge.SequenceRuntime{})
			if err != nil {
				t.Fatalf("RehydrateSequenceResume: %v", err)
			}
			resolvedTree := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("resolved\n")})
			contRes, err := merge.ContinueSequence(ctx, store, store, nil, rehydrated, merge.ContinueSequenceRequest{
				ResolvedTree: resolvedTree,
				Message:      []byte("squashed\n"),
			})
			if err != nil || contRes.Stopped || contRes.CurrentTip == nil {
				t.Fatalf("ContinueSequence(rehydrated) = (%+v, %v), want clean completion", contRes, err)
			}

			skipRes, err := merge.SkipSequence(ctx, store, store, nil, rehydrated, merge.SkipSequenceRequest{})
			if err != nil || skipRes.Stopped || skipRes.CurrentTip == nil {
				t.Fatalf("SkipSequence(rehydrated) = (%+v, %v), want clean completion", skipRes, err)
			}
			merge.AbandonSequence(ctx, rehydrated)
		})
	}
}

func TestSequenceSnapshotRootLabelsUpdateRefsSyntheticOntoAndValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	storeA := newMemObjStore(object.SHA1)
	store256 := newMemObjStore(object.SHA256)

	t1 := mustTreeFromFiles(ctx, storeA, map[string]fileSpec{"a.txt": regFile("a\n")})
	c1 := mustCommit(ctx, storeA, t1, nil, "root pick\n", 100)

	// 1. Root rebase (Onto == nil -> empty Labels) stopped at InstBreak, followed by InstPick + InstLabel + InstUpdateRef!
	uRef := reference.MustNewName("refs/heads/updated-after-rehydrate")
	rootReq := merge.DefaultRunSequenceRequest()
	rootReq.Root = true
	rootReq.Options.Prepare.Committer = &merge.Actor{
		Name:  "Root",
		Email: "root@example.com",
		When:  &object.RecordedTime{Seconds: 500},
	}
	rootReq.Instructions = []merge.Instruction{
		{Kind: merge.InstBreak},
		{Kind: merge.InstPick, Commit: c1},
		{Kind: merge.InstLabel, Label: "my-label"},
		{Kind: merge.InstUpdateRef, Ref: uRef},
	}
	brkRes, err := merge.RunSequence(ctx, storeA, nil, nil, rootReq)
	if err != nil || !brkRes.Stopped || brkRes.StopReason != merge.StopBreak {
		t.Fatalf("root StopBreak = (%+v, %v)", brkRes, err)
	}
	brkSnap := brkRes.Resume.Snapshot()
	// Simulate an empty UpdateRefIntents slice (e.g. edited plan) + nil Labels map: must NOT panic on InstLabel or InstUpdateRef!
	brkSnap.Labels = nil
	brkSnap.UpdateRefIntents = nil
	rehydratedBrk, err := merge.RehydrateSequenceResume(ctx, storeA, brkSnap, merge.SequenceRuntime{})
	if err != nil {
		t.Fatalf("RehydrateSequenceResume(root break): %v", err)
	}
	finBrk, err := merge.ContinueSequence(ctx, storeA, nil, nil, rehydratedBrk, merge.ContinueSequenceRequest{})
	if err != nil || finBrk.Stopped || finBrk.CurrentTip == nil || len(finBrk.RefIntents) != 1 || finBrk.RefIntents[0].Ref != uRef {
		t.Fatalf("ContinueSequence after empty Labels/UpdateRefIntents = (%+v, %v)", finBrk, err)
	}

	// Duplicate UpdateRefIntents entries in snapshot must be deduplicated cleanly.
	dupSnap := brkRes.Resume.Snapshot()
	dupSnap.UpdateRefIntents = append(dupSnap.UpdateRefIntents, dupSnap.UpdateRefIntents...)
	rehydratedDup, err := merge.RehydrateSequenceResume(ctx, storeA, dupSnap, merge.SequenceRuntime{})
	if err != nil {
		t.Fatalf("RehydrateSequenceResume(dup UpdateRefIntents): %v", err)
	}
	if gotIntents := rehydratedDup.UpdateRefIntents(); len(gotIntents) != 1 {
		t.Fatalf("expected 1 deduplicated UpdateRefIntent, got %d", len(gotIntents))
	}

	// 2. Persisted SyntheticOntoCommit + SyntheticOntoTree in storeA transferred to fresh storeB holding only BorrowedDependencyIDs!
	emptyTree, _ := object.NewTree(ctx, object.SHA1, nil)
	synthOnto, _ := merge.NewVirtualCommit(ctx, object.SHA1, emptyTree)
	_ = storeA.Persist(ctx, emptyTree, synthOnto)

	synthReq := merge.DefaultRunSequenceRequest()
	synthReq.Mode = merge.ModePersisting
	synthReq.Onto = synthOnto
	synthReq.SyntheticOntoCommit = synthOnto
	synthReq.SyntheticOntoTree = emptyTree
	synthReq.Options.Prepare.Committer = rootReq.Options.Prepare.Committer
	synthReq.Instructions = []merge.Instruction{
		{Kind: merge.InstBreak},
		{Kind: merge.InstPick, Commit: c1},
	}
	synthStopped, err := merge.RunSequence(ctx, storeA, storeA, nil, synthReq)
	if err != nil || !synthStopped.Stopped {
		t.Fatalf("RunSequence(SyntheticOnto) = (%+v, %v)", synthStopped, err)
	}
	synthSnap := synthStopped.Resume.Snapshot()

	storeB := newMemObjStore(object.SHA1)
	// Copy only c1 and its tree/blob (NOT synthOnto) into storeB!
	bA, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("a\n"))
	_ = storeB.Persist(ctx, bA, t1, c1)
	rehydratedSynth, err := merge.RehydrateSequenceResume(ctx, storeB, synthSnap, merge.SequenceRuntime{})
	if err != nil {
		t.Fatalf("RehydrateSequenceResume(storeB without pre-existing synthOnto): %v", err)
	}
	finSynth, err := merge.ContinueSequence(ctx, storeB, storeB, nil, rehydratedSynth, merge.ContinueSequenceRequest{})
	if err != nil || finSynth.Stopped || finSynth.CurrentTip == nil {
		t.Fatalf("ContinueSequence(storeB synthOnto) = (%+v, %v)", finSynth, err)
	}

	// 3. Upfront validation & format mismatch precedence ahead of canceled context!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	if _, err := merge.RehydrateSequenceResume(canceledCtx, nil, synthSnap, merge.SequenceRuntime{}); !errors.Is(err, merge.ErrInvalidSequence) {
		t.Fatalf("nil objs = %v, want ErrInvalidSequence", err)
	}
	if _, err := merge.RehydrateSequenceResume(canceledCtx, store256, synthSnap, merge.SequenceRuntime{}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("SHA256 store with SHA1 snap on canceledCtx = %v, want ErrFormatMismatch", err)
	}
	badLabel := synthSnap
	badLabel.Labels = map[string]object.ID{"bad": {}}
	if _, err := merge.RehydrateSequenceResume(canceledCtx, storeA, badLabel, merge.SequenceRuntime{}); !errors.Is(err, merge.ErrInvalidSequence) {
		t.Fatalf("unset label ID = %v, want ErrInvalidSequence", err)
	}
	corruptGen := synthStopped.Resume.Snapshot()
	corruptGen.GeneratedObjects[0].Data = []byte("corrupted payload")
	if _, err := merge.RehydrateSequenceResume(canceledCtx, storeA, corruptGen, merge.SequenceRuntime{}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("corrupted GeneratedObject payload = %v, want ErrCorrupt", err)
	}

	// Custom / unknown StrategyName must NOT silently downgrade to ort, and runtime.Strategy must match StrategyName!
	unrestoredStrat := synthStopped.Resume.Snapshot()
	unrestoredStrat.Options.StrategyName = "custom-strat"
	if _, err := merge.RehydrateSequenceResume(canceledCtx, storeA, unrestoredStrat, merge.SequenceRuntime{}); !errors.Is(err, merge.ErrInvalidSequence) {
		t.Fatalf("unrestored custom StrategyName = %v, want ErrInvalidSequence", err)
	}
	if _, err := merge.RehydrateSequenceResume(canceledCtx, storeA, unrestoredStrat, merge.SequenceRuntime{
		Strategy: merge.OrtStrategy(merge.StrategyNameOrt),
	}); !errors.Is(err, merge.ErrInvalidSequence) {
		t.Fatalf("mismatched runtime.Strategy = %v, want ErrInvalidSequence", err)
	}
	customStrat := merge.NamedStrategy("custom-strat", func(ctx context.Context, objs object.Reader, req merge.StrategyRequest) (merge.StrategyResult, error) {
		return merge.OrtStrategy().Merge(ctx, objs, req)
	})
	if rehydCustom, err := merge.RehydrateSequenceResume(ctx, storeA, unrestoredStrat, merge.SequenceRuntime{
		Strategy: customStrat,
	}); err != nil || rehydCustom.Options().Strategy.Name() != "custom-strat" {
		t.Fatalf("matching runtime.Strategy = (%+v, %v), want custom-strat", rehydCustom, err)
	}

	// PendingConflicts and CompletedSteps[*].Settlements ID formats are checked upfront ahead of canceledCtx,
	// and CompletedSteps[*].Settlements are deep-cloned across Snapshot() and RehydrateSequenceResume!
	id256, _ := object.SHA256.NullID()
	badPendingConflict := synthStopped.Resume.Snapshot()
	badPendingConflict.PendingConflicts = []merge.Conflict{{
		Path: "a.txt",
		Ours: &merge.StageEntry{Path: "a.txt", Mode: object.ModeRegular, ID: id256},
	}}
	if _, err := merge.RehydrateSequenceResume(canceledCtx, storeA, badPendingConflict, merge.SequenceRuntime{}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("mismatched PendingConflicts ID on canceledCtx = %v, want ErrFormatMismatch", err)
	}
	badSettlement := synthStopped.Resume.Snapshot()
	badSettlement.CompletedSteps = []merge.SequenceStepOutcomeSnapshot{{
		Position: 0,
		Kind:     merge.InstPick,
		Settlements: []merge.PathSettlement{{
			Assignments: []merge.PathAssignment{{Path: "a.txt", Present: true, Mode: object.ModeRegular, ID: id256}},
		}},
	}}
	if _, err := merge.RehydrateSequenceResume(canceledCtx, storeA, badSettlement, merge.SequenceRuntime{}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("mismatched CompletedSteps.Settlements ID on canceledCtx = %v, want ErrFormatMismatch", err)
	}

	settleSnap := synthStopped.Resume.Snapshot()
	settleSnap.CompletedSteps = []merge.SequenceStepOutcomeSnapshot{{
		Position: 0,
		Kind:     merge.InstPick,
		Settlements: []merge.PathSettlement{{
			Conflicts: []merge.Conflict{{
				Path: "a.txt",
				Ours: &merge.StageEntry{Path: "a.txt", Mode: object.ModeRegular, ID: bA.ID()},
			}},
			Assignments: []merge.PathAssignment{{Path: "a.txt", Present: true, Mode: object.ModeRegular, ID: bA.ID()}},
		}},
	}}
	rehydSettle, err := merge.RehydrateSequenceResume(ctx, storeA, settleSnap, merge.SequenceRuntime{})
	if err != nil {
		t.Fatalf("RehydrateSequenceResume(settlements): %v", err)
	}
	// Mutate caller's settleSnap in place and verify rehydrated resume's Snapshot() is unaffected!
	settleSnap.CompletedSteps[0].Settlements[0].Assignments[0].Path = "corrupted-in-caller.txt"
	settleSnap.CompletedSteps[0].Settlements[0].Conflicts[0].Ours.Path = "corrupted-ours.txt"
	exported1 := rehydSettle.Snapshot()
	if exported1.CompletedSteps[0].Settlements[0].Assignments[0].Path != "a.txt" ||
		exported1.CompletedSteps[0].Settlements[0].Conflicts[0].Ours.Path != "a.txt" {
		t.Fatalf("RehydrateSequenceResume aliased caller Settlements: %+v", exported1.CompletedSteps[0].Settlements)
	}
	// Mutate exported1 in place and verify a second Snapshot() on rehydSettle is unaffected!
	exported1.CompletedSteps[0].Settlements[0].Assignments[0].Path = "corrupted-after-export.txt"
	exported1.CompletedSteps[0].Settlements[0].Conflicts[0].Ours.Path = "corrupted-ours-2.txt"
	exported2 := rehydSettle.Snapshot()
	if exported2.CompletedSteps[0].Settlements[0].Assignments[0].Path != "a.txt" ||
		exported2.CompletedSteps[0].Settlements[0].Conflicts[0].Ours.Path != "a.txt" {
		t.Fatalf("Snapshot() aliased live CompletedSteps.Settlements: %+v", exported2.CompletedSteps[0].Settlements)
	}
}

func TestSequenceSnapshotRapidOptionsRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemObjStore(object.SHA1)
	t1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"x.txt": regFile("x\n")})
	c1 := mustCommit(ctx, store, t1, nil, "x\n", 100)

	rapid.Check(t, func(rt *rapid.T) {
		favor := rapid.SampledFrom([]mergetext.Favor{mergetext.FavorNone, mergetext.FavorOurs, mergetext.FavorTheirs}).Draw(rt, "favor")
		renorm := rapid.SampledFrom([]merge.RenormalizeOverrideMode{
			merge.RenormalizeOverrideUnset,
			merge.RenormalizeOverrideEnable,
			merge.RenormalizeOverrideDisable,
		}).Draw(rt, "renorm")
		signoff := rapid.Bool().Draw(rt, "signoff")

		req := merge.DefaultRunSequenceRequest()
		req.CurrentTip = c1
		req.Onto = c1
		req.Options.Prepare.Signoff = signoff
		req.Options.Merge.StrategyOverrides = merge.TreeStrategyOverrides{
			Favor:       favor,
			Renormalize: renorm,
		}
		req.Instructions = []merge.Instruction{{Kind: merge.InstBreak}}

		stopped, err := merge.RunSequence(ctx, store, nil, nil, req)
		if err != nil || !stopped.Stopped {
			rt.Fatalf("RunSequence: (%+v, %v)", stopped, err)
		}
		snap := stopped.Resume.Snapshot()
		rehydrated, err := merge.RehydrateSequenceResume(ctx, store, snap, merge.SequenceRuntime{})
		if err != nil {
			rt.Fatalf("RehydrateSequenceResume: %v", err)
		}
		gotOpts := rehydrated.Options()
		if gotOpts.Prepare.Signoff != signoff ||
			gotOpts.Merge.StrategyOverrides.Favor != favor ||
			gotOpts.Merge.StrategyOverrides.Renormalize != renorm {
			rt.Fatalf("rehydrated options mismatch: got %+v", gotOpts)
		}
	})
}

func assertNoInterfaceFields(t *testing.T, typ reflect.Type, seen map[reflect.Type]bool, path string) {
	t.Helper()
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array {
		typ = typ.Elem()
	}
	if typ.Kind() == reflect.Interface {
		t.Fatalf("%s has interface type %v", path, typ)
	}
	if typ.Kind() == reflect.Map {
		assertNoInterfaceFields(t, typ.Key(), seen, path+"[key]")
		assertNoInterfaceFields(t, typ.Elem(), seen, path+"[val]")
		return
	}
	if typ.Kind() != reflect.Struct || seen[typ] {
		return
	}
	seen[typ] = true
	for i := range typ.NumField() {
		f := typ.Field(i)
		assertNoInterfaceFields(t, f.Type, seen, path+"."+f.Name)
	}
}
