package revparse_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestProgrammaticConstructorsValidationAndInspection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-direct-reference",
		"REQ-revision-direct-selectors",
		"REQ-revision-direct-tree-path",
		"REQ-revision-adapter-scope",
		"REQ-revision-construct",
		"REQ-revision-literal-operands",
		"REQ-revision-ambiguous-spelling",
		"REQ-revision-construct-validation",
		"REQ-revision-form-categories",
		"REQ-revision-value",
		"REQ-revision-allowlist",
		"REQ-revision-inspection",
		"REQ-revision-search-provider",
		"REQ-revision-dependency",
	)

	var zero revparse.Expression
	if !zero.IsZero() || zero.IsRange() || zero.Categories() != 0 || len(zero.Forms()) != 0 {
		t.Fatalf("unexpected zero Expression state: %+v", zero)
	}
	if sp, ok := zero.Spelling(); ok || sp != "" {
		t.Fatalf("zero.Spelling() = (%q, %v)", sp, ok)
	}
	if err := zero.CheckAllowed(revision.FormAll); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("zero.CheckAllowed err = %v, want ErrInvalidExpression", err)
	}

	// Literal ID vs Reference Name distinctness (REQ-revision-literal-operands).
	idA := mustHexID(t, object.SHA1, 'a')
	nullSHA1, _ := object.SHA1.NullID()
	if _, err := revparse.NewLiteralID(object.ID{}); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("NewLiteralID(unset) = %v", err)
	}
	if _, err := revparse.NewLiteralID(nullSHA1); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("NewLiteralID(null) = %v", err)
	}
	litExpr, err := revparse.NewLiteralID(idA)
	if err != nil {
		t.Fatalf("NewLiteralID: %v", err)
	}
	if _, hasSp := litExpr.Spelling(); hasSp {
		t.Fatal("direct constructor must not report syntax provenance")
	}
	if deps, err := litExpr.RequiredDependencies(revision.FormFullID); err != nil || deps != 0 {
		t.Fatalf("litExpr RequiredDependencies = (%v, %v), want (0, nil)", deps, err)
	}
	if err := litExpr.CheckAllowed(revision.FormReferenceName); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("litExpr CheckAllowed(FormReferenceName) = %v, want ErrFormRefused", err)
	}

	// Direct reference retains ordinary vs special root distinction without expansion.
	if _, err := revparse.NewReference(reference.Name{}); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("NewReference(zero) = %v", err)
	}
	if _, err := revparse.NewReference(reference.MustNewName("FETCH_HEAD")); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("NewReference(FETCH_HEAD) = %v", err)
	}
	headExpr, err := revparse.NewReference(reference.MustNewName("HEAD"))
	if err != nil || headExpr.Categories() != revision.FormSpecialName {
		t.Fatalf("NewReference(HEAD) = (%v, %v), want FormSpecialName", headExpr.Categories(), err)
	}
	branchExpr, err := revparse.NewReference(reference.MustNewName("refs/heads/cafe"))
	if err != nil || branchExpr.Categories() != revision.FormReferenceName {
		t.Fatalf("NewReference(refs/heads/cafe) = (%v, %v), want FormReferenceName", branchExpr.Categories(), err)
	}

	// Short ID validation.
	for _, bad := range []string{"", "abc", "zzzz", strings.Repeat("a", 40)} {
		if _, err := revparse.NewShortID(object.SHA1, bad); !errors.Is(err, revision.ErrInvalidExpression) {
			t.Fatalf("NewShortID(%q) = %v, want ErrInvalidExpression", bad, err)
		}
	}
	shortExpr, err := revparse.NewShortID(object.SHA1, "CAFE")
	if err != nil || shortExpr.Categories() != revision.FormShortID {
		t.Fatalf("NewShortID(CAFE) = (%v, %v)", shortExpr.Categories(), err)
	}

	// Ambiguous spelling lexical overlaps and category-scoped dependency calculation.
	ambigCafe, err := revparse.NewAmbiguousSpelling(object.SHA1, "cafe")
	if err != nil {
		t.Fatalf("NewAmbiguousSpelling(cafe): %v", err)
	}
	if ambigCafe.Categories() != (revision.FormReferenceName | revision.FormShortID) {
		t.Fatalf("ambigCafe.Categories() = %v", ambigCafe.Categories())
	}
	if deps, err := ambigCafe.RequiredDependencies(revision.FormReferenceName); err != nil || deps != revparse.DepReferences {
		t.Fatalf("ambigCafe deps(FormReferenceName) = (%v, %v), want DepReferences", deps, err)
	}
	if deps, err := ambigCafe.RequiredDependencies(revision.FormShortID); err != nil || deps != revparse.DepObjects {
		t.Fatalf("ambigCafe deps(FormShortID) = (%v, %v), want DepObjects", deps, err)
	}
	if deps, err := ambigCafe.RequiredDependencies(revision.FormAll); err != nil || deps != (revparse.DepReferences|revparse.DepObjects) {
		t.Fatalf("ambigCafe deps(FormAll) = (%v, %v), want DepReferences|DepObjects", deps, err)
	}

	ambigFull, err := revparse.NewAmbiguousSpelling(object.SHA1, idA.String())
	if err != nil {
		t.Fatalf("NewAmbiguousSpelling(40hex): %v", err)
	}
	if deps, err := ambigFull.RequiredDependencies(revision.FormFullID); err != nil || deps != 0 {
		t.Fatalf("ambigFull deps(FormFullID) = (%v, %v), want 0", deps, err)
	}
	if deps, err := ambigFull.RequiredDependencies(revision.FormFullID | revision.FormReferenceName); err != nil || deps != revparse.DepReferences {
		t.Fatalf("ambigFull deps(FormFullID|FormReferenceName) = (%v, %v), want DepReferences", deps, err)
	}

	// Direct history ordinal >= 100_000_000 stays ordinal and requires no DateParser (REQ-revision-direct-selectors).
	baseMain, err := revparse.BaseReference(reference.MustNewName("refs/heads/main"))
	if err != nil {
		t.Fatalf("BaseReference: %v", err)
	}
	hugeOrd, err := revparse.NewHistoryOrdinal(baseMain, revparse.TrackingNone, 250_000_000)
	if err != nil {
		t.Fatalf("NewHistoryOrdinal(250_000_000): %v", err)
	}
	if deps, err := hugeOrd.RequiredDependencies(revision.FormAll); err != nil || deps != (revparse.DepHistory|revparse.DepReferences) {
		t.Fatalf("hugeOrd deps = (%v, %v), want DepHistory|DepReferences", deps, err)
	}

	histInst, err := revparse.NewHistoryInstant(revparse.BaseHEAD(), revparse.TrackingUpstream, -500)
	if err != nil {
		t.Fatalf("NewHistoryInstant(-500): %v", err)
	}
	if deps, err := histInst.RequiredDependencies(revision.FormAll); err != nil || deps != (revparse.DepReferences|revparse.DepTracking|revparse.DepHistory) {
		t.Fatalf("histInst deps = (%v, %v)", deps, err)
	}

	// Direct tree components retain literal slice copy and reject NUL.
	comps := []string{"dir", "a:b"}
	treeCompExpr, err := revparse.WithTreeComponents(headExpr, comps)
	if err != nil {
		t.Fatalf("WithTreeComponents: %v", err)
	}
	comps[0] = "mutated"
	if forms := treeCompExpr.Forms(); forms[len(forms)-1].Operand != "dir/a:b" {
		t.Fatalf("WithTreeComponents did not clone slice: %+v", forms)
	}
	if _, err := revparse.WithTreeComponents(headExpr, []string{"bad\x00name"}); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("WithTreeComponents(NUL) = %v", err)
	}

	// Direct message predicate rejects nil and typed-nil MessagePredicateFunc.
	if _, err := revparse.NewGlobalSearchPredicate(nil, false); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("NewGlobalSearchPredicate(nil) = %v", err)
	}
	var typedNilPred revision.MessagePredicateFunc
	if _, err := revparse.WithMessageSearchPredicate(headExpr, typedNilPred, false); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("WithMessageSearchPredicate(typedNil) = %v", err)
	}
	predExpr, err := revparse.WithMessageSearchPredicate(headExpr, revision.MessagePredicateFunc(func(_ context.Context, data []byte) (bool, error) {
		return len(data) > 0, nil
	}), true)
	if err != nil || predExpr.Categories() != (revision.FormSpecialName|revision.FormMessageSearch) {
		t.Fatalf("WithMessageSearchPredicate = (%v, %v)", predExpr.Categories(), err)
	}

	// Range & parent-set constructors.
	if _, err := revparse.NewTwoDotRange(revparse.Expression{}, revparse.Expression{}); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("NewTwoDotRange(zero, zero) = %v", err)
	}
	rTwoDot, err := revparse.NewTwoDotRange(revparse.Expression{}, branchExpr)
	if err != nil || !rTwoDot.IsRange() {
		t.Fatalf("NewTwoDotRange(zero, branch) = (%+v, %v)", rTwoDot, err)
	}
	if err := rTwoDot.CheckAllowed(revision.FormReferenceName | revision.FormRange); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("implicit HEAD in NewTwoDotRange must require FormSpecialName, got %v", err)
	}
	if _, err := revparse.WithParent(rTwoDot, 1); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("WithParent(range) = %v, want ErrInvalidExpression", err)
	}

	rSym, err := revparse.NewSymmetricRange(revparse.Expression{}, revparse.Expression{})
	if err != nil || !rSym.IsRange() {
		t.Fatalf("NewSymmetricRange(zero, zero) = (%+v, %v)", rSym, err)
	}
	if _, err := revparse.NewNegative(headExpr); err != nil {
		t.Fatalf("NewNegative: %v", err)
	}
	if _, err := revparse.NewAllParentsSet(headExpr); err != nil {
		t.Fatalf("NewAllParentsSet: %v", err)
	}
	if _, err := revparse.NewCommitOnlySet(headExpr); err != nil {
		t.Fatalf("NewCommitOnlySet: %v", err)
	}
	if _, err := revparse.NewExcludeParentSet(headExpr, 0); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("NewExcludeParentSet(0) = %v", err)
	}
	if _, err := revparse.NewExcludeParentSet(headExpr, 2); err != nil {
		t.Fatalf("NewExcludeParentSet(2): %v", err)
	}

	// Conflicting formats across endpoints fail construction.
	id256 := mustHexID(t, object.SHA256, 'b')
	lit256, err := revparse.NewLiteralID(id256)
	if err != nil {
		t.Fatalf("NewLiteralID(SHA256): %v", err)
	}
	if _, err := revparse.NewTwoDotRange(litExpr, lit256); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("NewTwoDotRange(SHA1, SHA256) = %v, want ErrInvalidExpression", err)
	}

	// Check enum Valid/String coverage.
	for _, pk := range []revparse.PeelKind{revparse.PeelEmpty, revparse.PeelObject, revparse.PeelCommit, revparse.PeelTree, revparse.PeelBlob, revparse.PeelTag} {
		if !pk.Valid() || !strings.HasPrefix(pk.String(), "^{") {
			t.Fatalf("PeelKind(%v) invalid", pk)
		}
	}
	if revparse.PeelKind(0).Valid() || revparse.PeelKind(99).Valid() {
		t.Fatal("invalid PeelKind reported Valid()")
	}
	for _, tk := range []revparse.TrackingKind{revparse.TrackingNone, revparse.TrackingUpstream, revparse.TrackingPush} {
		if !tk.Valid() || tk.String() == "" {
			t.Fatalf("TrackingKind(%v) invalid", tk)
		}
	}
	if revparse.TrackingKind(99).Valid() {
		t.Fatal("invalid TrackingKind reported Valid()")
	}
	if _, err := revparse.NewIndexPath(-1, "a"); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("NewIndexPath(-1) = %v", err)
	}
	if _, err := revparse.NewIndexPath(4, "a"); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("NewIndexPath(4) = %v", err)
	}
	if _, err := revparse.NewPriorCheckout(0); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("NewPriorCheckout(0) = %v", err)
	}
	if _, err := revparse.BasePriorCheckout(-1); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("BasePriorCheckout(-1) = %v", err)
	}
	if _, err := revparse.NewOperationName(revparse.OperationName(0)); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("NewOperationName(0) = %v", err)
	}
	for _, badSpelling := range []string{"", "-flag", "bad\x00", "a:b", "a@{b}", "a~1", "a^1", "a//b", "foo.lock", "foo?bar"} {
		if _, err := revparse.BaseSpelling(badSpelling); !errors.Is(err, revision.ErrInvalidExpression) {
			t.Fatalf("BaseSpelling(%q) = %v, want ErrInvalidExpression", badSpelling, err)
		}
	}
	for _, braceSpelling := range []string{"rel-{1}", "refs/heads/rel-{1}", "rel-{open"} {
		bBrace, err := revparse.BaseSpelling(braceSpelling)
		if err != nil || bBrace.IsZero() {
			t.Fatalf("BaseSpelling(%q) = (%+v, %v), want non-zero base", braceSpelling, bBrace, err)
		}
		eBrace, err := revparse.NewAmbiguousSpelling(object.SHA1, braceSpelling)
		if err != nil || eBrace.Categories() != revision.FormReferenceName {
			t.Fatalf("NewAmbiguousSpelling(%q) = (%v, %v), want FormReferenceName", braceSpelling, eBrace.Categories(), err)
		}
	}

	// Construct every exported SelectorBase and Expression constructor across
	// both SHA1 and SHA256 formats.
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		fullID := mustHexID(t, format, 'c')
		bHead := revparse.BaseHEAD()
		bAt := revparse.BaseAt()
		bRef, err := revparse.BaseReference(reference.MustNewName("refs/heads/main"))
		if err != nil || bRef.IsZero() {
			t.Fatalf("BaseReference(%v) = (%+v, %v)", format, bRef, err)
		}
		bSpell, err := revparse.BaseSpelling("main")
		if err != nil || bSpell.IsZero() {
			t.Fatalf("BaseSpelling(%v) = (%+v, %v)", format, bSpell, err)
		}
		bPrior, err := revparse.BasePriorCheckout(1)
		if err != nil || bPrior.IsZero() {
			t.Fatalf("BasePriorCheckout(%v) = (%+v, %v)", format, bPrior, err)
		}
		if bHead.IsZero() || bAt.IsZero() {
			t.Fatalf("BaseHEAD/BaseAt unexpectedly zero")
		}

		eLit, err := revparse.NewLiteralID(fullID)
		if err != nil {
			t.Fatalf("NewLiteralID(%v): %v", format, err)
		}
		eShort, err := revparse.NewShortID(format, fullID.String()[:8])
		if err != nil {
			t.Fatalf("NewShortID(%v): %v", format, err)
		}
		eRef, err := revparse.NewReference(reference.MustNewName("refs/heads/main"))
		if err != nil {
			t.Fatalf("NewReference(%v): %v", format, err)
		}
		eAt := revparse.NewAt()
		eOp, err := revparse.NewOperationName(revparse.OperationFetchHead)
		if err != nil {
			t.Fatalf("NewOperationName(%v): %v", format, err)
		}
		eAmbig, err := revparse.NewAmbiguousSpelling(format, fullID.String())
		if err != nil {
			t.Fatalf("NewAmbiguousSpelling(%v): %v", format, err)
		}
		ePrior, err := revparse.NewPriorCheckout(1)
		if err != nil {
			t.Fatalf("NewPriorCheckout(%v): %v", format, err)
		}
		eTrack, err := revparse.NewTracking(bSpell, revparse.TrackingUpstream)
		if err != nil {
			t.Fatalf("NewTracking(%v): %v", format, err)
		}
		eHistOrd, err := revparse.NewHistoryOrdinal(bHead, revparse.TrackingNone, 0)
		if err != nil {
			t.Fatalf("NewHistoryOrdinal(%v): %v", format, err)
		}
		eHistInst, err := revparse.NewHistoryInstant(bPrior, revparse.TrackingPush, 1700000000)
		if err != nil {
			t.Fatalf("NewHistoryInstant(%v): %v", format, err)
		}
		eIdx, err := revparse.NewIndexPath(0, "file.txt")
		if err != nil {
			t.Fatalf("NewIndexPath(%v): %v", format, err)
		}
		eGlobPat, err := revparse.NewGlobalSearchPattern("init", false)
		if err != nil {
			t.Fatalf("NewGlobalSearchPattern(%v): %v", format, err)
		}
		pred := revision.MessagePredicateFunc(func(_ context.Context, msg []byte) (bool, error) {
			return len(msg) > 0, nil
		})
		eGlobPred, err := revparse.NewGlobalSearchPredicate(pred, false)
		if err != nil {
			t.Fatalf("NewGlobalSearchPredicate(%v): %v", format, err)
		}
		eParent, err := revparse.WithParent(eLit, 1)
		if err != nil {
			t.Fatalf("WithParent(%v): %v", format, err)
		}
		eAnc, err := revparse.WithAncestor(eShort, 2)
		if err != nil {
			t.Fatalf("WithAncestor(%v): %v", format, err)
		}
		ePeel, err := revparse.WithPeel(eRef, revparse.PeelTree)
		if err != nil {
			t.Fatalf("WithPeel(%v): %v", format, err)
		}
		eMsgPat, err := revparse.WithMessageSearchPattern(eAt, "fix", false)
		if err != nil {
			t.Fatalf("WithMessageSearchPattern(%v): %v", format, err)
		}
		eMsgPred, err := revparse.WithMessageSearchPredicate(eOp, pred, true)
		if err != nil {
			t.Fatalf("WithMessageSearchPredicate(%v): %v", format, err)
		}
		eTreeComp, err := revparse.WithTreeComponents(eAmbig, []string{"dir", "f.txt"})
		if err != nil {
			t.Fatalf("WithTreeComponents(%v): %v", format, err)
		}
		eTreePath, err := revparse.WithTreePath(ePrior, "dir/f.txt")
		if err != nil {
			t.Fatalf("WithTreePath(%v): %v", format, err)
		}
		eTwoDot, err := revparse.NewTwoDotRange(eLit, eAmbig)
		if err != nil || !eTwoDot.IsRange() {
			t.Fatalf("NewTwoDotRange(%v): (%+v, %v)", format, eTwoDot, err)
		}
		eSym, err := revparse.NewSymmetricRange(eShort, eRef)
		if err != nil || !eSym.IsRange() {
			t.Fatalf("NewSymmetricRange(%v): (%+v, %v)", format, eSym, err)
		}
		eNeg, err := revparse.NewNegative(eTrack)
		if err != nil || !eNeg.IsRange() {
			t.Fatalf("NewNegative(%v): (%+v, %v)", format, eNeg, err)
		}
		if rk, ok := eNeg.RangeKind(); !ok || rk != revparse.RangeNegative {
			t.Fatalf("eNeg.RangeKind() = (%v, %v), want (RangeNegative, true)", rk, ok)
		}
		if inner, ok := eNeg.NegativeTarget(); !ok || inner.IsZero() || inner.IsRange() {
			t.Fatalf("eNeg.NegativeTarget() = (%+v, %v), want non-zero single", inner, ok)
		}
		if _, ok := eLit.RangeKind(); ok {
			t.Fatalf("eLit.RangeKind() unexpectedly reported range")
		}
		if _, ok := eTwoDot.NegativeTarget(); ok {
			t.Fatalf("eTwoDot.NegativeTarget() unexpectedly reported true")
		}
		eAllP, err := revparse.NewAllParentsSet(eHistOrd)
		if err != nil || !eAllP.IsRange() {
			t.Fatalf("NewAllParentsSet(%v): (%+v, %v)", format, eAllP, err)
		}
		eOnly, err := revparse.NewCommitOnlySet(eHistInst)
		if err != nil || !eOnly.IsRange() {
			t.Fatalf("NewCommitOnlySet(%v): (%+v, %v)", format, eOnly, err)
		}
		eExclP, err := revparse.NewExcludeParentSet(eLit, 1)
		if err != nil || !eExclP.IsRange() {
			t.Fatalf("NewExcludeParentSet(%v): (%+v, %v)", format, eExclP, err)
		}

		for _, constructed := range []revparse.Expression{
			eLit, eShort, eRef, eAt, eOp, eAmbig, ePrior, eTrack, eHistOrd, eHistInst,
			eIdx, eGlobPat, eGlobPred, eParent, eAnc, ePeel, eMsgPat, eMsgPred,
			eTreeComp, eTreePath, eTwoDot, eSym, eNeg, eAllP, eOnly, eExclP,
		} {
			if constructed.IsZero() {
				t.Fatalf("constructed expression unexpectedly zero (%v)", format)
			}
			if _, hasSp := constructed.Spelling(); hasSp {
				t.Fatalf("constructed expression unexpectedly reported Spelling (%v)", format)
			}
			if err := constructed.CheckAllowed(revision.FormAll); err != nil {
				t.Fatalf("CheckAllowed(FormAll) failed (%v): %v", format, err)
			}
		}
	}
}

func TestConstructedExpressionImmutabilityProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		stage := rapid.IntRange(-2, 5).Draw(t, "stage")
		path := rapid.StringMatching(`[a-z0-9./_-]{0,16}`).Draw(t, "path")
		expr, err := revparse.NewIndexPath(stage, path)
		if stage < 0 || stage > 3 {
			if !errors.Is(err, revision.ErrInvalidExpression) {
				t.Fatalf("NewIndexPath(%d, %q) err = %v, want ErrInvalidExpression", stage, path, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("NewIndexPath(%d, %q): %v", stage, path, err)
		}
		forms1 := expr.Forms()
		forms1[0].Operand = "mutated"
		forms1[0].CategoryDependencies[0].Dependencies = revparse.DepAll
		forms2 := expr.Forms()
		if forms2[0].Operand == "mutated" || forms2[0].CategoryDependencies[0].Dependencies != revparse.DepIndex {
			t.Fatalf("mutating Forms() slice leaked into Expression: %+v", forms2)
		}

		parentN := rapid.IntRange(-3, math.MaxInt16).Draw(t, "parentN")
		base, _ := revparse.NewReference(reference.MustNewName("HEAD"))
		step, pErr := revparse.WithParent(base, parentN)
		if parentN < 0 {
			if !errors.Is(pErr, revision.ErrInvalidExpression) {
				t.Fatalf("WithParent(%d) = %v, want ErrInvalidExpression", parentN, pErr)
			}
		} else if pErr != nil || step.Categories() != (revision.FormSpecialName|revision.FormParentStep) {
			t.Fatalf("WithParent(%d) = (%v, %v)", parentN, step.Categories(), pErr)
		}
	})
}

func TestExpressionRangeEndpointsAndParentSetTarget(t *testing.T) {
	t.Parallel()
	twoDot, err := revparse.Parse(object.SHA1, "HEAD^{/fix..bug}..side")
	if err != nil {
		t.Fatal(err)
	}
	lExpr, rExpr, ok := twoDot.RangeEndpoints()
	lSp, lHas := lExpr.Spelling()
	rSp, rHas := rExpr.Spelling()
	if !ok || !lHas || !rHas || lSp != "HEAD^{/fix..bug}" || rSp != "side" || len(lExpr.Forms()) != 2 {
		t.Fatalf("RangeEndpoints(two-dot) = (%q/%v forms=%d, %q/%v, %v)", lSp, lHas, len(lExpr.Forms()), rSp, rHas, ok)
	}

	openRight, err := revparse.Parse(object.SHA1, "topic..")
	if err != nil {
		t.Fatal(err)
	}
	l2, r2, ok2 := openRight.RangeEndpoints()
	l2Sp, _ := l2.Spelling()
	r2Sp, r2Has := r2.Spelling()
	if !ok2 || l2Sp != "topic" || !r2Has || r2Sp != "HEAD" {
		t.Fatalf("RangeEndpoints(topic..) = (%q, %q/%v, %v)", l2Sp, r2Sp, r2Has, ok2)
	}

	sym, err := revparse.Parse(object.SHA1, "HEAD^{/a...b}...other")
	if err != nil {
		t.Fatal(err)
	}
	ls, rs, oks := sym.RangeEndpoints()
	lsSp, _ := ls.Spelling()
	rsSp, _ := rs.Spelling()
	if !oks || lsSp != "HEAD^{/a...b}" || rsSp != "other" {
		t.Fatalf("RangeEndpoints(sym) = (%q, %q, %v)", lsSp, rsSp, oks)
	}

	// Programmatic child ASTs without Git text spellings remain intact through RangeEndpoints & ParentSetTarget.
	progRef, err := revparse.NewReference(reference.MustNewName("refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	progAnc, err := revparse.WithAncestor(progRef, 2)
	if err != nil {
		t.Fatal(err)
	}
	progRange, err := revparse.NewTwoDotRange(progAnc, revparse.Expression{})
	if err != nil {
		t.Fatal(err)
	}
	pl, pr, pok := progRange.RangeEndpoints()
	if !pok || len(pl.Forms()) != 2 || pr.IsZero() {
		t.Fatalf("programmatic RangeEndpoints = (forms=%d, prZero=%v, ok=%v)", len(pl.Forms()), pr.IsZero(), pok)
	}
	if _, hasSp := pl.Spelling(); hasSp {
		t.Fatal("programmatic endpoint should not fabricate Spelling()")
	}

	allP, err := revparse.Parse(object.SHA1, "main~1^@")
	if err != nil {
		t.Fatal(err)
	}
	pt1, ex1, okP1 := allP.ParentSetTarget()
	pt1Sp, _ := pt1.Spelling()
	if !okP1 || ex1 != 0 || pt1Sp != "main~1" || len(pt1.Forms()) != 2 {
		t.Fatalf("ParentSetTarget(main~1^@) = (%q forms=%d, %d, %v)", pt1Sp, len(pt1.Forms()), ex1, okP1)
	}

	exP, err := revparse.Parse(object.SHA1, "merge^-2")
	if err != nil {
		t.Fatal(err)
	}
	pt2, ex2, okP2 := exP.ParentSetTarget()
	pt2Sp, _ := pt2.Spelling()
	if !okP2 || ex2 != 2 || pt2Sp != "merge" {
		t.Fatalf("ParentSetTarget(merge^-2) = (%q, %d, %v)", pt2Sp, ex2, okP2)
	}

	single, err := revparse.Parse(object.SHA1, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, okSingle := single.RangeEndpoints(); okSingle {
		t.Fatal("expected single expression RangeEndpoints ok == false")
	}
	if _, _, okPS := single.ParentSetTarget(); okPS {
		t.Fatal("expected single expression ParentSetTarget ok == false")
	}
}
