package bisect_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestChooseValidationPrecedenceAndImmutability(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-inputs", "REQ-bisect-pure", "REQ-bisect-precedence")

	store := newMemObjectStore(object.SHA1)
	chain := makeLinearChain(t, store, 5)

	// Nil context panics.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context")
			}
		}()
		//nolint:staticcheck // Deliberate nil-context misuse probe.
		_, _ = bisect.Choose(nil, store, bisect.State{}, bisect.DefaultOptions())
	}()

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Option and state validation precede ctx.Err().
	if _, err := bisect.Choose(cancelledCtx, nil, bisect.State{}, bisect.DefaultOptions()); !errors.Is(err, bisect.ErrInvalidOptions) {
		t.Fatalf("nil objs err = %v, want ErrInvalidOptions", err)
	}

	nullID, _ := object.SHA1.NullID()
	sha256ID := mustHexID(t, object.SHA256, 0x22)
	invalidStates := []struct {
		name  string
		state bisect.State
	}{
		{name: "null Bad", state: bisect.State{Bad: nullID}},
		{name: "format mismatch Bad", state: bisect.State{Bad: sha256ID}},
		{name: "unset Good element", state: bisect.State{Bad: chain[2].ID(), Good: []object.ID{{}}}},
		{name: "null Skipped element", state: bisect.State{Bad: chain[2].ID(), Skipped: []object.ID{nullID}}},
		{name: "format mismatch ExpectedTest", state: bisect.State{Bad: chain[2].ID(), ExpectedTest: sha256ID}},
		{name: "half-populated Terms", state: bisect.State{Bad: chain[2].ID(), Terms: bisect.Terms{Bad: "broken"}}},
		{name: "identical Terms", state: bisect.State{Bad: chain[2].ID(), Terms: bisect.Terms{Bad: "same", Good: "same"}}},
		{name: "whitespace in Terms", state: bisect.State{Bad: chain[2].ID(), Terms: bisect.Terms{Bad: "bad term", Good: "good"}}},
	}
	for _, tc := range invalidStates {
		if _, err := bisect.Choose(cancelledCtx, store, tc.state, bisect.DefaultOptions()); !errors.Is(err, bisect.ErrInvalidState) {
			t.Errorf("%s: err = %v, want ErrInvalidState ahead of context.Canceled", tc.name, err)
		}
	}

	// Valid inputs with cancelled context surface context.Canceled.
	if _, err := bisect.Choose(cancelledCtx, store, bisect.State{}, bisect.DefaultOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled valid Choose err = %v, want context.Canceled", err)
	}

	// Enum String/Valid sanity.
	for _, k := range []bisect.ChoiceKind{
		bisect.ChoiceWaiting, bisect.ChoiceNext, bisect.ChoiceFirstBad,
		bisect.ChoiceMergeBaseTest, bisect.ChoiceBadMergeBase,
		bisect.ChoiceInconsistentEndpoints, bisect.ChoiceNoTestableCommit,
		bisect.ChoiceAmbiguousSkipped,
	} {
		if !k.Valid() || k.String() == "" {
			t.Fatalf("unexpected ChoiceKind(%v)", k)
		}
	}
	if bisect.ChoiceKind(0).Valid() || bisect.ChoiceKind(99).Valid() {
		t.Fatal("invalid ChoiceKind reported Valid")
	}
	for _, ps := range []bisect.ParentStatus{
		bisect.ParentExplicitGood, bisect.ParentGoodAncestor,
		bisect.ParentSkipped, bisect.ParentUnknown, bisect.ParentOutsideSearch,
	} {
		if !ps.Valid() || ps.String() == "" {
			t.Fatalf("unexpected ParentStatus(%v)", ps)
		}
	}
	if bisect.ParentStatus(0).Valid() {
		t.Fatal("zero ParentStatus reported Valid")
	}

	// Immutability check: Choose and FindCandidates never mutate caller slices.
	origGood := []object.ID{chain[1].ID(), chain[0].ID(), chain[1].ID()}
	origSkip := []object.ID{chain[3].ID(), chain[2].ID()}
	goodCopy := slices.Clone(origGood)
	skipCopy := slices.Clone(origSkip)
	st := bisect.State{
		Bad:     chain[4].ID(),
		Good:    origGood,
		Skipped: origSkip,
	}
	if _, _, err := bisect.FindCandidates(context.Background(), store, st, bisect.DefaultOptions()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(origGood, goodCopy) || !slices.Equal(origSkip, skipCopy) {
		t.Fatalf("caller slices were mutated: good=%v skip=%v", origGood, origSkip)
	}
}

func TestChooseWaitingAndAllowEmptyGood(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-waiting", "REQ-bisect-live")

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	chain := makeLinearChain(t, store, 5) // c0..c4

	// Missing both Bad and Good.
	ch, err := bisect.Choose(ctx, store, bisect.State{}, bisect.DefaultOptions())
	if err != nil || ch.Kind != bisect.ChoiceWaiting || !ch.MissingBad || !ch.MissingGood {
		t.Fatalf("empty state = (%+v, %v)", ch, err)
	}

	// Missing Bad only.
	ch, err = bisect.Choose(ctx, store, bisect.State{Good: []object.ID{chain[0].ID()}}, bisect.DefaultOptions())
	if err != nil || ch.Kind != bisect.ChoiceWaiting || !ch.MissingBad || ch.MissingGood {
		t.Fatalf("good-only state = (%+v, %v)", ch, err)
	}

	// Missing Good without AllowEmptyGood.
	ch, err = bisect.Choose(ctx, store, bisect.State{Bad: chain[4].ID()}, bisect.DefaultOptions())
	if err != nil || ch.Kind != bisect.ChoiceWaiting || ch.MissingBad || !ch.MissingGood {
		t.Fatalf("bad-only default state = (%+v, %v)", ch, err)
	}

	// Missing Good WITH explicit AllowEmptyGood searches all 5 visible commits c0..c4!
	ch, err = bisect.Choose(ctx, store, bisect.State{Bad: chain[4].ID()}, bisect.Options{AllowEmptyGood: true})
	if err != nil || ch.Kind != bisect.ChoiceNext || ch.Counts.Total != 5 || ch.Candidate.ID() != chain[1].ID() {
		t.Fatalf("AllowEmptyGood Choose = (%+v, %v), want Next c1 of Total=5", ch, err)
	}

	// Annotated tags peel cleanly to commits.
	badTag := makeAnnotatedTag(t, store, "v-bad", chain[4], 5000)
	goodTag := makeAnnotatedTag(t, store, "v-good", chain[0], 5100)
	ch, err = bisect.Choose(ctx, store, bisect.State{
		Bad:  badTag.ID(),
		Good: []object.ID{goodTag.ID()},
	}, bisect.DefaultOptions())
	if err != nil || ch.Kind != bisect.ChoiceNext || ch.Candidate.ID() != chain[2].ID() {
		t.Fatalf("annotated tag Choose = (%+v, %v), want c2", ch, err)
	}
}

func TestChooseMergeBaseExaminationAndUnrelatedHistories(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-bases",
		"REQ-bisect-base-choice",
		"REQ-bisect-base-validation",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Divergent branches from base M: M -> B1 -> B2 (bad), M -> G1 (good).
	cRoot := makeCommit(t, store, 1000, nil, commitOpts{message: "root\n", files: map[string]string{"f.txt": "0"}})
	cBase := makeCommit(t, store, 1100, []object.Commit{cRoot}, commitOpts{message: "base\n", files: map[string]string{"f.txt": "1"}})
	cB1 := makeCommit(t, store, 1200, []object.Commit{cBase}, commitOpts{message: "b1\n", files: map[string]string{"f.txt": "b1"}})
	cB2 := makeCommit(t, store, 1300, []object.Commit{cB1}, commitOpts{message: "b2\n", files: map[string]string{"f.txt": "b2"}})
	cG1 := makeCommit(t, store, 1400, []object.Commit{cBase}, commitOpts{message: "g1\n", files: map[string]string{"g.txt": "g1"}})

	// 1. Unvalidated divergent Good -> ChoiceMergeBaseTest on cBase.
	ch, err := bisect.Choose(ctx, store, bisect.State{
		Bad:  cB2.ID(),
		Good: []object.ID{cG1.ID()},
	}, bisect.DefaultOptions())
	if err != nil || ch.Kind != bisect.ChoiceMergeBaseTest || ch.Candidate.ID() != cBase.ID() || ch.AncestorsValidated {
		t.Fatalf("divergent Choose = (%+v, %v), want MergeBaseTest cBase", ch, err)
	}

	// 2. Merge base equals Bad:
	//    - With ExpectedTest == cBase -> ChoiceBadMergeBase!
	//    - Without ExpectedTest == cBase -> ChoiceInconsistentEndpoints!
	chBadMB, err := bisect.Choose(ctx, store, bisect.State{
		Bad:          cBase.ID(),
		Good:         []object.ID{cG1.ID()},
		ExpectedTest: cBase.ID(),
	}, bisect.DefaultOptions())
	if err != nil || chBadMB.Kind != bisect.ChoiceBadMergeBase || chBadMB.Candidate.ID() != cBase.ID() {
		t.Fatalf("ExpectedTest==Bad merge base = (%+v, %v), want ChoiceBadMergeBase", chBadMB, err)
	}

	chIncons, err := bisect.Choose(ctx, store, bisect.State{
		Bad:  cBase.ID(),
		Good: []object.ID{cG1.ID()},
	}, bisect.DefaultOptions())
	if err != nil || chIncons.Kind != bisect.ChoiceInconsistentEndpoints {
		t.Fatalf("unexpected Bad==mergeBase = (%+v, %v), want ChoiceInconsistentEndpoints", chIncons, err)
	}

	// 3. Merge base is already in Skipped -> emits SkippedBaseNotice, sets
	//    AncestorsValidated=true without treating cBase as good, and proceeds to
	//    ordinary selection over cB2 ^cG1 (which includes cRoot, cB1, cB2? No: cRoot
	//    and cBase ARE ancestors of cG1 so cG1's exclusion still excludes cBase and
	//    cRoot, leaving cB1 and cB2!).
	chSkipMB, err := bisect.Choose(ctx, store, bisect.State{
		Bad:     cB2.ID(),
		Good:    []object.ID{cG1.ID()},
		Skipped: []object.ID{cBase.ID()},
	}, bisect.DefaultOptions())
	if err != nil || chSkipMB.Kind != bisect.ChoiceNext || !chSkipMB.AncestorsValidated || len(chSkipMB.SkippedBases) != 1 {
		t.Fatalf("skipped merge base = (%+v, %v)", chSkipMB, err)
	}
	if chSkipMB.SkippedBases[0].Base != cBase.ID() || chSkipMB.SkippedBases[0].Bad != cB2.ID() {
		t.Fatalf("unexpected SkippedBaseNotice: %+v", chSkipMB.SkippedBases[0])
	}

	// 4. Unrelated histories (0 common merge bases) -> validates ancestry and
	//    searches Bad's root history!
	orphanGood := makeCommit(t, store, 2000, nil, commitOpts{message: "orphan\n", files: map[string]string{"o.txt": "1"}})
	chOrphan, err := bisect.Choose(ctx, store, bisect.State{
		Bad:  cB2.ID(),
		Good: []object.ID{orphanGood.ID()},
	}, bisect.DefaultOptions())
	if err != nil || chOrphan.Kind != bisect.ChoiceNext || !chOrphan.AncestorsValidated || chOrphan.Counts.Total != 4 {
		t.Fatalf("unrelated history Choose = (%+v, %v), want Next with Total=4", chOrphan, err)
	}
}

func TestChooseSkipsTerminalKindsAndAllFiveParentVerdicts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-selection",
		"REQ-bisect-skips",
		"REQ-bisect-skip-away",
		"REQ-bisect-terminal-choice",
		"REQ-bisect-parent-verdicts",
		"REQ-bisect-boundaries",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	chain := makeLinearChain(t, store, 9) // c0..c8

	// 1. Skipping non-first candidate (c2) keeps c4 as first choice!
	chNonFirst, err := bisect.Choose(ctx, store, bisect.State{
		Bad:     chain[8].ID(),
		Good:    []object.ID{chain[0].ID()},
		Skipped: []object.ID{chain[2].ID()},
	}, bisect.DefaultOptions())
	if err != nil || chNonFirst.Kind != bisect.ChoiceNext || chNonFirst.Candidate.ID() != chain[4].ID() {
		t.Fatalf("non-first skip = (%+v, %v), want c4", chNonFirst, err)
	}

	// 2. Skipping c4 (the #1 midpoint) invokes skip-away over 7 unskipped candidates!
	allCands, chSkipMid, err := bisect.FindCandidates(ctx, store, bisect.State{
		Bad:     chain[8].ID(),
		Good:    []object.ID{chain[0].ID()},
		Skipped: []object.ID{chain[4].ID()},
	}, bisect.DefaultOptions())
	if err != nil || chSkipMid.Kind != bisect.ChoiceNext || len(allCands) != 8 {
		t.Fatalf("skip midpoint = (%+v, %v)", chSkipMid, err)
	}
	if chSkipMid.Candidate.ID() == chain[4].ID() || chSkipMid.Candidate.ID() == chain[8].ID() {
		t.Fatalf("skip-away failed to step away from c4/c8: got %s", chSkipMid.Candidate.ID())
	}
	if chSkipMid.Counts.BestWeight != 4 || chSkipMid.Counts.Total != 8 {
		t.Fatalf("expected BestWeight=4 Total=8, got %+v", chSkipMid.Counts)
	}

	// 3. Only skipped candidates + Bad left -> ChoiceAmbiguousSkipped with Bad appended!
	chAmb, err := bisect.Choose(ctx, store, bisect.State{
		Bad:     chain[2].ID(),
		Good:    []object.ID{chain[0].ID()},
		Skipped: []object.ID{chain[1].ID()},
	}, bisect.DefaultOptions())
	wantTried := []object.ID{chain[1].ID(), chain[2].ID()}
	if err != nil || chAmb.Kind != bisect.ChoiceAmbiguousSkipped || !slices.Equal(chAmb.Tried, wantTried) {
		t.Fatalf("ambiguous with unskipped bad = (%+v, %v), want Tried=%v", chAmb, err, wantTried)
	}

	// 4. All candidates (including Bad) skipped -> ChoiceAmbiguousSkipped without duplicating Bad!
	chAllSkip, err := bisect.Choose(ctx, store, bisect.State{
		Bad:     chain[2].ID(),
		Good:    []object.ID{chain[0].ID()},
		Skipped: []object.ID{chain[1].ID(), chain[2].ID()},
	}, bisect.DefaultOptions())
	if err != nil || chAllSkip.Kind != bisect.ChoiceAmbiguousSkipped || len(chAllSkip.Tried) != 2 {
		t.Fatalf("all-skipped = (%+v, %v)", chAllSkip, err)
	}

	// 5. PathSelector matching no changes -> ChoiceNoTestableCommit (and nil SelectorFunc treated as unset).
	chNoTest, err := bisect.Choose(ctx, store, bisect.State{
		Bad:  chain[4].ID(),
		Good: []object.ID{chain[0].ID()},
	}, bisect.Options{
		PathSelector: literalPathsSelector("nonexistent.txt"),
	})
	if err != nil || chNoTest.Kind != bisect.ChoiceNoTestableCommit {
		t.Fatalf("no-matching-path Choose = (%+v, %v), want ChoiceNoTestableCommit", chNoTest, err)
	}

	var nilSelFunc diff.SelectorFunc
	chNilSelFunc, err := bisect.Choose(ctx, store, bisect.State{
		Bad:  chain[4].ID(),
		Good: []object.ID{chain[0].ID()},
	}, bisect.Options{PathSelector: nilSelFunc})
	if err != nil || chNilSelFunc.Kind != bisect.ChoiceNext || chNilSelFunc.Candidate.ID() != chain[2].ID() {
		t.Fatalf("nil SelectorFunc Choose = (%+v, %v), want c2", chNilSelFunc, err)
	}

	// 6. Exercise ALL FIVE ParentStatus values on ChoiceFirstBad!
	//    Build an octopus first-bad commit F with 4 stored parents:
	//    - p0: explicit Good (ParentExplicitGood)
	//    - p1: strict ancestor of p0 (ParentGoodAncestor)
	//    - p2: marked Skipped (ParentSkipped)
	//    - p3: untouched side commit omitted under FirstParent=true (ParentOutsideSearch)
	pAnc := makeCommit(t, store, 3000, nil, commitOpts{message: "anc\n", files: map[string]string{"x.txt": "0"}})
	pGood := makeCommit(t, store, 3100, []object.Commit{pAnc}, commitOpts{message: "good\n", files: map[string]string{"x.txt": "1"}})
	pSkip := makeCommit(t, store, 3200, nil, commitOpts{message: "skip\n", files: map[string]string{"y.txt": "1"}})
	pSide := makeCommit(t, store, 3300, nil, commitOpts{message: "side\n", files: map[string]string{"z.txt": "1"}})
	cFirstBad := makeCommit(t, store, 3400, []object.Commit{pGood, pAnc, pSkip, pSide}, commitOpts{
		message: "first bad octopus\n",
		files:   map[string]string{"x.txt": "broken", "y.txt": "1", "z.txt": "1"},
	})

	chFB, err := bisect.Choose(ctx, store, bisect.State{
		Bad:         cFirstBad.ID(),
		Good:        []object.ID{pGood.ID()},
		Skipped:     []object.ID{pSkip.ID()},
		FirstParent: true,
	}, bisect.DefaultOptions())
	if err != nil || chFB.Kind != bisect.ChoiceFirstBad || chFB.Candidate.ID() != cFirstBad.ID() {
		t.Fatalf("FirstBad octopus = (%+v, %v)", chFB, err)
	}
	wantVerdicts := []bisect.ParentVerdict{
		{CommitID: pGood.ID(), Status: bisect.ParentExplicitGood},
		{CommitID: pAnc.ID(), Status: bisect.ParentGoodAncestor},
		{CommitID: pSkip.ID(), Status: bisect.ParentSkipped},
		{CommitID: pSide.ID(), Status: bisect.ParentOutsideSearch},
	}
	if !slices.Equal(chFB.ParentVerdicts, wantVerdicts) {
		t.Fatalf("ParentVerdicts = %+v, want %+v", chFB.ParentVerdicts, wantVerdicts)
	}

	// Path-omitted parent also reports ParentOutsideSearch (without FirstParent).
	pNoPath := makeCommit(t, store, 3500, []object.Commit{pGood}, commitOpts{
		message: "unrelated change\n",
		files:   map[string]string{"x.txt": "1", "unselected.txt": "u"},
	})
	cPathBad := makeCommit(t, store, 3600, []object.Commit{pNoPath}, commitOpts{
		message: "breaks x.txt\n",
		files:   map[string]string{"x.txt": "bad-x", "unselected.txt": "u"},
	})
	chPathFB, err := bisect.Choose(ctx, store, bisect.State{
		Bad:  cPathBad.ID(),
		Good: []object.ID{pGood.ID()},
	}, bisect.Options{
		PathSelector: literalPathsSelector("x.txt"),
	})
	if err != nil || chPathFB.Kind != bisect.ChoiceFirstBad {
		t.Fatalf("path FirstBad = (%+v, %v)", chPathFB, err)
	}
	if len(chPathFB.ParentVerdicts) != 1 || chPathFB.ParentVerdicts[0] != (bisect.ParentVerdict{
		CommitID: pNoPath.ID(),
		Status:   bisect.ParentOutsideSearch,
	}) {
		t.Fatalf("path ParentVerdicts = %+v, want ParentOutsideSearch", chPathFB.ParentVerdicts)
	}

	// Shallow boundary on chain[2] (with chain[1] absent behind shallow cut)
	// isolates chain[2] as ChoiceFirstBad with Shallow=true and ParentUnknown on chain[1]!
	shallowStore := newMemObjectStore(object.SHA1)
	sChain := makeLinearChain(t, shallowStore, 3) // s0, s1, s2
	shallowStore.deleteObject(sChain[1].ID())
	wrappedShallow := shallow.WithBoundaries(shallowStore, []object.ID{sChain[2].ID()})

	chShallow, err := bisect.Choose(ctx, wrappedShallow, bisect.State{
		Bad:  sChain[2].ID(),
		Good: []object.ID{sChain[0].ID()},
	}, bisect.DefaultOptions())
	if err != nil || chShallow.Kind != bisect.ChoiceFirstBad || !chShallow.Shallow {
		t.Fatalf("shallow Choose = (%+v, %v), want FirstBad with Shallow=true", chShallow, err)
	}
	if len(chShallow.ParentVerdicts) != 1 || chShallow.ParentVerdicts[0] != (bisect.ParentVerdict{
		CommitID: sChain[1].ID(),
		Status:   bisect.ParentUnknown,
	}) {
		t.Fatalf("shallow ParentVerdicts = %+v, want ParentUnknown for %s", chShallow.ParentVerdicts, sChain[1].ID())
	}

	// Annotated-tag Bad over shallow boundary ALSO preserves stored parent in ParentVerdicts!
	shallowBadTag := makeAnnotatedTag(t, shallowStore, "v-shallow-bad", sChain[2], 4500)
	chShallowTag, err := bisect.Choose(ctx, wrappedShallow, bisect.State{
		Bad:  shallowBadTag.ID(),
		Good: []object.ID{sChain[0].ID()},
	}, bisect.DefaultOptions())
	if err != nil || chShallowTag.Kind != bisect.ChoiceFirstBad || !chShallowTag.Shallow {
		t.Fatalf("shallow annotated-tag Choose = (%+v, %v), want FirstBad with Shallow=true", chShallowTag, err)
	}
	if len(chShallowTag.ParentVerdicts) != 1 || chShallowTag.ParentVerdicts[0] != (bisect.ParentVerdict{
		CommitID: sChain[1].ID(),
		Status:   bisect.ParentUnknown,
	}) {
		t.Fatalf("shallow annotated-tag ParentVerdicts = %+v, want ParentUnknown for %s", chShallowTag.ParentVerdicts, sChain[1].ID())
	}

	// Promisor cut reports PromisedCuts and ParentUnknown when absent parent is cut!
	promStore := newMemObjectStore(object.SHA1)
	pChain := makeLinearChain(t, promStore, 3) // p0, p1, p2
	promStore.markPromised(pChain[1].ID(), "origin")

	chProm, err := bisect.Choose(ctx, promStore, bisect.State{
		Bad:  pChain[2].ID(),
		Good: []object.ID{pChain[0].ID()},
	}, bisect.DefaultOptions())
	if err != nil || chProm.Kind != bisect.ChoiceFirstBad || len(chProm.PromisedCuts) != 1 {
		t.Fatalf("promised Choose = (%+v, %v), want FirstBad with 1 PromisedCut", chProm, err)
	}
	if chProm.PromisedCuts[0] != (revision.PromisedCut{ID: pChain[1].ID(), Started: true}) {
		t.Fatalf("PromisedCuts = %+v", chProm.PromisedCuts)
	}
	if len(chProm.ParentVerdicts) != 1 || chProm.ParentVerdicts[0].Status != bisect.ParentUnknown {
		t.Fatalf("promised ParentVerdicts = %+v, want ParentUnknown", chProm.ParentVerdicts)
	}

	// Absent promised Bad commit with non-empty Good (and with AllowEmptyGood)
	// classifies as ChoiceNoTestableCommit (never ChoiceInconsistentEndpoints)
	// while retaining PromisedCuts!
	promBadStore := newMemObjectStore(object.SHA1)
	pbChain := makeLinearChain(t, promBadStore, 3) // pb0, pb1, pb2
	promBadStore.markPromised(pbChain[2].ID(), "origin")

	chPromBadWithGood, err := bisect.Choose(ctx, promBadStore, bisect.State{
		Bad:  pbChain[2].ID(),
		Good: []object.ID{pbChain[0].ID()},
	}, bisect.DefaultOptions())
	if err != nil || chPromBadWithGood.Kind != bisect.ChoiceNoTestableCommit {
		t.Fatalf("absent promised Bad with non-empty Good = (%+v, %v), want ChoiceNoTestableCommit", chPromBadWithGood, err)
	}
	if len(chPromBadWithGood.PromisedCuts) != 1 || chPromBadWithGood.PromisedCuts[0] != (revision.PromisedCut{ID: pbChain[2].ID(), Started: true}) {
		t.Fatalf("absent promised Bad PromisedCuts = %+v, want [%s Started=true]", chPromBadWithGood.PromisedCuts, pbChain[2].ID())
	}

	chPromBadEmptyGood, err := bisect.Choose(ctx, promBadStore, bisect.State{
		Bad: pbChain[2].ID(),
	}, bisect.Options{AllowEmptyGood: true})
	if err != nil || chPromBadEmptyGood.Kind != bisect.ChoiceNoTestableCommit {
		t.Fatalf("absent promised Bad with AllowEmptyGood = (%+v, %v), want ChoiceNoTestableCommit", chPromBadEmptyGood, err)
	}

	// When the same absent promised commit ID is in BOTH Bad and Good, exclusion
	// removes Bad by set identity and MUST return ChoiceInconsistentEndpoints!
	chPromBadEqualsGood, err := bisect.Choose(ctx, promBadStore, bisect.State{
		Bad:  pbChain[2].ID(),
		Good: []object.ID{pbChain[2].ID()},
	}, bisect.DefaultOptions())
	if err != nil || chPromBadEqualsGood.Kind != bisect.ChoiceInconsistentEndpoints {
		t.Fatalf("absent promised Bad == Good = (%+v, %v), want ChoiceInconsistentEndpoints", chPromBadEqualsGood, err)
	}
	_ = promisor.ErrPromised
}

func TestChooseFirstParentNonFirstParentGood(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-first-parent",
		"REQ-bisect-bases",
		"REQ-bisect-base-choice",
		"REQ-bisect-selection",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Graph:
	//   cRoot -> cMain1 ------------------------\
	//    \-----> cSide1 -> cSide2 (Good) --------+-> cMerge (p1=cMain1, p2=cSide2) -> cTop1 -> cTop2 (Bad)
	//
	// cSide2 is reachable from cTop2 ONLY via cMerge's second parent:
	// 1. All-parent preliminary ancestry check recognizes cSide2 as an ancestor of cTop2
	//    (no ChoiceMergeBaseTest!).
	// 2. All-parent exclusion of cSide2 excludes {cSide2, cSide1, cRoot}, while first-parent
	//    candidate traversal from cTop2 walks {cTop2, cTop1, cMerge, cMain1} (Total == 4).
	cRoot := makeCommit(t, store, 1000, nil, commitOpts{message: "root\n", files: map[string]string{"f.txt": "0"}})
	cMain1 := makeCommit(t, store, 1100, []object.Commit{cRoot}, commitOpts{message: "main1\n", files: map[string]string{"f.txt": "m1"}})
	cSide1 := makeCommit(t, store, 1150, []object.Commit{cRoot}, commitOpts{message: "side1\n", files: map[string]string{"s.txt": "s1"}})
	cSide2 := makeCommit(t, store, 1200, []object.Commit{cSide1}, commitOpts{message: "side2\n", files: map[string]string{"s.txt": "s2"}})
	cMerge := makeCommit(t, store, 1300, []object.Commit{cMain1, cSide2}, commitOpts{
		message: "merge side2\n",
		files:   map[string]string{"f.txt": "m1", "s.txt": "s2"},
	})
	cTop1 := makeCommit(t, store, 1400, []object.Commit{cMerge}, commitOpts{
		message: "top1\n",
		files:   map[string]string{"f.txt": "t1", "s.txt": "s2"},
	})
	cTop2 := makeCommit(t, store, 1500, []object.Commit{cTop1}, commitOpts{
		message: "top2\n",
		files:   map[string]string{"f.txt": "t2", "s.txt": "s2"},
	})

	cands, ch, err := bisect.FindCandidates(ctx, store, bisect.State{
		Bad:         cTop2.ID(),
		Good:        []object.ID{cSide2.ID()},
		FirstParent: true,
	}, bisect.DefaultOptions())
	if err != nil {
		t.Fatalf("FindCandidates(FirstParent with 2nd-parent Good): %v", err)
	}
	if ch.Kind != bisect.ChoiceNext || !ch.AncestorsValidated || ch.Counts.Total != 4 || len(cands) != 4 {
		t.Fatalf("got (%+v, len(cands)=%d), want ChoiceNext AncestorsValidated=true Total=4", ch, len(cands))
	}
	gotSet := make(map[object.ID]bool, len(cands))
	for _, c := range cands {
		gotSet[c.Commit.ID()] = true
	}
	for _, excludedID := range []object.ID{cRoot.ID(), cSide1.ID(), cSide2.ID()} {
		if gotSet[excludedID] {
			t.Fatalf("expected %s to be excluded by all-parent ancestry of Good, got candidates %+v", excludedID, cands)
		}
	}
	for _, expectedID := range []object.ID{cMain1.ID(), cMerge.ID(), cTop1.ID(), cTop2.ID()} {
		if !gotSet[expectedID] {
			t.Fatalf("expected first-parent candidate %s to remain, got %+v", expectedID, cands)
		}
	}

	// Divergent unmerged Good under FirstParent: true triggers ChoiceMergeBaseTest on cMain1.
	cDivergent := makeCommit(t, store, 1600, []object.Commit{cMain1}, commitOpts{
		message: "divergent\n",
		files:   map[string]string{"d.txt": "div"},
	})
	chDiv, err := bisect.Choose(ctx, store, bisect.State{
		Bad:         cTop2.ID(),
		Good:        []object.ID{cDivergent.ID()},
		FirstParent: true,
	}, bisect.DefaultOptions())
	if err != nil || chDiv.Kind != bisect.ChoiceMergeBaseTest || chDiv.Candidate.ID() != cMain1.ID() {
		t.Fatalf("FirstParent divergent Good = (%+v, %v), want ChoiceMergeBaseTest %s", chDiv, err, cMain1.ID())
	}
}

func TestChooseAndFindCandidatesAgreementRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-pure",
		"REQ-bisect-selection",
		"REQ-bisect-all-order",
		"REQ-bisect-single-order",
		"REQ-bisect-skips",
	)

	rapid.Check(t, func(rt *rapid.T) {
		dag := drawCommitDAG(rt, 3, 18)
		n := len(dag.commits)
		badIdx := rapid.IntRange(1, n-1).Draw(rt, "badIdx")
		goodIdx := rapid.IntRange(0, badIdx-1).Draw(rt, "goodIdx")

		var skipped []object.ID
		for i := range n {
			if i != goodIdx && rapid.IntRange(0, 4).Draw(rt, "skipChance") == 0 {
				skipped = append(skipped, dag.commits[i].ID())
			}
		}

		st := bisect.State{
			Bad:         dag.commits[badIdx].ID(),
			Good:        []object.ID{dag.commits[goodIdx].ID()},
			Skipped:     skipped,
			FirstParent: rapid.Bool().Draw(rt, "firstParent"),
		}
		var opts bisect.Options
		if rapid.Bool().Draw(rt, "usePath") {
			opts.PathSelector = literalPathsSelector("tracked.txt")
		}

		ctx := context.Background()
		c1, err1 := bisect.Choose(ctx, dag.store, st, opts)
		cands, c2, err2 := bisect.FindCandidates(ctx, dag.store, st, opts)
		if err1 != nil || err2 != nil {
			rt.Fatalf("unexpected error: err1=%v err2=%v", err1, err2)
		}
		if c1.Kind != c2.Kind ||
			(c1.Candidate != nil) != (c2.Candidate != nil) ||
			(c1.Candidate != nil && c1.Candidate.ID() != c2.Candidate.ID()) ||
			c1.Counts != c2.Counts ||
			!slices.Equal(c1.Tried, c2.Tried) ||
			!slices.Equal(c1.ParentVerdicts, c2.ParentVerdicts) {
			rt.Fatalf("Choose vs FindCandidates mismatch:\nChoose=%+v\nFind=%+v", c1, c2)
		}
		if c1.Kind == bisect.ChoiceNext && len(cands) != c1.Counts.Total {
			rt.Fatalf("len(cands)=%d != Counts.Total=%d", len(cands), c1.Counts.Total)
		}
	})
}
