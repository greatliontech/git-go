package revision_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorKindsAndStructuredErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-revision-errors")

	id1 := mustHexID(t, object.SHA1, 0x11)
	id2 := mustHexID(t, object.SHA1, 0x22)

	var (
		nilWalkOpts  *revision.InvalidWalkOptionsError
		nilObjFilter *revision.InvalidObjectFilterError
		nilTooDeep   *revision.TreeTooDeepError
		nilCycle     *revision.GraphCycleError
		nilExpr      *revision.InvalidExpressionError
		nilUnknown   *revision.UnknownRevisionError
		nilAmbig     *revision.AmbiguousIDError
		nilRefused   *revision.FormRefusedError
		nilMissing   *revision.MissingDependencyError
	)

	nilCases := []struct {
		err  error
		kind revision.ErrorKind
	}{
		{nilWalkOpts, revision.ErrInvalidWalkOptions},
		{nilObjFilter, revision.ErrInvalidObjectFilter},
		{nilTooDeep, revision.ErrTreeTooDeep},
		{nilCycle, revision.ErrGraphCycle},
		{nilExpr, revision.ErrInvalidExpression},
		{nilUnknown, revision.ErrUnknownRevision},
		{nilAmbig, revision.ErrAmbiguousID},
		{nilRefused, revision.ErrFormRefused},
		{nilMissing, revision.ErrMissingDependency},
	}
	for _, tc := range nilCases {
		if tc.err.Error() != tc.kind.Error() {
			t.Fatalf("nil %T.Error() = %q, want %q", tc.err, tc.err.Error(), tc.kind.Error())
		}
		if errors.Is(tc.err, tc.kind) {
			t.Fatalf("errors.Is(nil %T, %v) = true, want false", tc.err, tc.kind)
		}
	}

	populated := []struct {
		err     error
		kind    revision.ErrorKind
		wantSub string
	}{
		{
			err:     &revision.InvalidWalkOptionsError{Option: "Skip", Reason: "negative"},
			kind:    revision.ErrInvalidWalkOptions,
			wantSub: "Skip",
		},
		{
			err:     &revision.InvalidWalkOptionsError{Reason: "incompatible"},
			kind:    revision.ErrInvalidWalkOptions,
			wantSub: "incompatible",
		},
		{
			err:     &revision.GraphCycleError{Cycle: []object.ID{id1, id2, id1}},
			kind:    revision.ErrGraphCycle,
			wantSub: id1.String() + " -> " + id2.String(),
		},
		{
			err:     &revision.GraphCycleError{},
			kind:    revision.ErrGraphCycle,
			wantSub: string(revision.ErrGraphCycle),
		},
		{
			err:     &revision.InvalidExpressionError{Expression: "..", Reason: "both endpoints omitted"},
			kind:    revision.ErrInvalidExpression,
			wantSub: "..",
		},
		{
			err:     &revision.InvalidExpressionError{Reason: "bad syntax"},
			kind:    revision.ErrInvalidExpression,
			wantSub: "bad syntax",
		},
		{
			err:     &revision.InvalidExpressionError{Expression: "foo^"},
			kind:    revision.ErrInvalidExpression,
			wantSub: "foo^",
		},
		{
			err:     &revision.InvalidExpressionError{},
			kind:    revision.ErrInvalidExpression,
			wantSub: string(revision.ErrInvalidExpression),
		},
		{
			err:     &revision.UnknownRevisionError{Operand: "missing", Reason: "not found"},
			kind:    revision.ErrUnknownRevision,
			wantSub: "missing",
		},
		{
			err:     &revision.UnknownRevisionError{Expression: "HEAD~99"},
			kind:    revision.ErrUnknownRevision,
			wantSub: "HEAD~99",
		},
		{
			err:     &revision.UnknownRevisionError{Reason: "past root"},
			kind:    revision.ErrUnknownRevision,
			wantSub: "past root",
		},
		{
			err:     &revision.UnknownRevisionError{},
			kind:    revision.ErrUnknownRevision,
			wantSub: string(revision.ErrUnknownRevision),
		},
		{
			err: &revision.AmbiguousIDError{
				Prefix: "1122",
				Candidates: []revision.AmbiguousCandidate{
					{ID: id1, Kind: object.KindCommit},
					{ID: id2, Kind: object.KindBlob},
				},
			},
			kind:    revision.ErrAmbiguousID,
			wantSub: "1122",
		},
		{
			err:     &revision.FormRefusedError{Form: ":/text", Categories: revision.FormMessageSearch},
			kind:    revision.ErrFormRefused,
			wantSub: "message-search",
		},
		{
			err:     &revision.FormRefusedError{Categories: revision.FormIndexPath},
			kind:    revision.ErrFormRefused,
			wantSub: "index-path",
		},
		{
			err:     &revision.MissingDependencyError{Form: "@{0}", Dependency: "reflog.Reader"},
			kind:    revision.ErrMissingDependency,
			wantSub: "reflog.Reader",
		},
		{
			err:     &revision.MissingDependencyError{Dependency: "index"},
			kind:    revision.ErrMissingDependency,
			wantSub: "index",
		},
		{
			err:     &revision.MissingDependencyError{},
			kind:    revision.ErrMissingDependency,
			wantSub: string(revision.ErrMissingDependency),
		},
		{
			err:     &revision.InvalidObjectFilterError{Spec: "auto", Reason: "unsupported"},
			kind:    revision.ErrInvalidObjectFilter,
			wantSub: "auto",
		},
		{
			err:     &revision.InvalidObjectFilterError{Reason: "negative limit"},
			kind:    revision.ErrInvalidObjectFilter,
			wantSub: "negative limit",
		},
		{
			err:     &revision.InvalidObjectFilterError{Spec: "sparse:path=x"},
			kind:    revision.ErrInvalidObjectFilter,
			wantSub: "sparse:path=x",
		},
		{
			err:     &revision.InvalidObjectFilterError{},
			kind:    revision.ErrInvalidObjectFilter,
			wantSub: string(revision.ErrInvalidObjectFilter),
		},
		{
			err:     &revision.TreeTooDeepError{ID: id1, Depth: 5, Limit: 4},
			kind:    revision.ErrTreeTooDeep,
			wantSub: id1.String(),
		},
	}

	allKinds := []revision.ErrorKind{
		revision.ErrInvalidWalkOptions,
		revision.ErrInvalidObjectFilter,
		revision.ErrTreeTooDeep,
		revision.ErrGraphCycle,
		revision.ErrInvalidExpression,
		revision.ErrUnknownRevision,
		revision.ErrAmbiguousID,
		revision.ErrFormRefused,
		revision.ErrMissingDependency,
	}

	for _, tc := range populated {
		if !strings.Contains(tc.err.Error(), tc.wantSub) {
			t.Fatalf("%T.Error() = %q, want substring %q", tc.err, tc.err.Error(), tc.wantSub)
		}
		for _, k := range allKinds {
			got := errors.Is(tc.err, k)
			want := k == tc.kind
			if got != want {
				t.Fatalf("errors.Is(%T, %v) = %v, want %v", tc.err, k, got, want)
			}
		}
	}
}

func TestFormCategoriesAndCandidateSorting(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-form-categories",
		"REQ-revision-ambiguous-prefix",
	)

	allBits := []revision.FormCategory{
		revision.FormFullID,
		revision.FormShortID,
		revision.FormReferenceName,
		revision.FormSpecialName,
		revision.FormDescribeSpelling,
		revision.FormParentStep,
		revision.FormAncestorStep,
		revision.FormPeeling,
		revision.FormReferenceHistory,
		revision.FormTracking,
		revision.FormMessageSearch,
		revision.FormIndexPath,
		revision.FormTreePath,
		revision.FormRange,
		revision.FormParentSet,
	}
	if len(allBits) != 15 {
		t.Fatalf("len(allBits) = %d, want 15", len(allBits))
	}

	var union revision.FormCategory
	for _, b := range allBits {
		if union&b != 0 {
			t.Fatalf("duplicate FormCategory bit %v", b)
		}
		union |= b
		if !revision.FormAll.Has(b) {
			t.Fatalf("FormAll.Has(%v) = false", b)
		}
		if b.String() == "" || b.String() == "none" {
			t.Fatalf("unexpected String() for %v: %q", b, b.String())
		}
	}
	if union != revision.FormAll {
		t.Fatalf("union = 0x%x, want FormAll 0x%x", uint32(union), uint32(revision.FormAll))
	}
	if !revision.FormAll.Valid() || revision.FormCategory(1<<20).Valid() {
		t.Fatal("FormCategory.Valid mismatch")
	}
	if revision.FormCategory(0).String() != "none" || revision.FormAll.String() != "all" {
		t.Fatalf("zero/all String mismatch: %q / %q", revision.FormCategory(0).String(), revision.FormAll.String())
	}
	if revision.FormAll.Has(0) {
		t.Fatal("Has(0) = true, want false")
	}
	if got := (revision.FormFullID | revision.FormCategory(1<<16)).String(); !strings.Contains(got, "0x10000") {
		t.Fatalf("unknown bit String() = %q, want 0x10000 suffix", got)
	}

	if got := revision.SortAmbiguousCandidates(nil); got != nil {
		t.Fatalf("SortAmbiguousCandidates(nil) = %v, want nil", got)
	}

	idLow := mustHexID(t, object.SHA1, 0x01)
	idHigh := mustHexID(t, object.SHA1, 0x80)
	unsorted := []revision.AmbiguousCandidate{
		{ID: idHigh, Kind: object.KindBlob},
		{ID: idLow, Kind: object.KindBlob},
		{ID: idHigh, Kind: object.KindTree},
		{ID: idHigh, Kind: object.KindCommit},
		{ID: idLow, Kind: object.KindCommit},
		{ID: idLow, Kind: object.KindTag},
		{ID: idLow, Kind: object.KindCommit}, // duplicate
	}
	sorted := revision.SortAmbiguousCandidates(unsorted)
	want := []revision.AmbiguousCandidate{
		{ID: idLow, Kind: object.KindTag},
		{ID: idLow, Kind: object.KindCommit},
		{ID: idHigh, Kind: object.KindCommit},
		{ID: idHigh, Kind: object.KindTree},
		{ID: idLow, Kind: object.KindBlob},
		{ID: idHigh, Kind: object.KindBlob},
	}
	if !slices.Equal(sorted, want) {
		t.Fatalf("SortAmbiguousCandidates = %+v, want %+v", sorted, want)
	}
}

func TestSortAmbiguousCandidatesRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		kinds := []object.Kind{object.KindTag, object.KindCommit, object.KindTree, object.KindBlob}
		n := rapid.IntRange(0, 20).Draw(rt, "n")
		in := make([]revision.AmbiguousCandidate, n)
		for i := range n {
			seed := rapid.Byte().Draw(rt, "seed")
			kIdx := rapid.IntRange(0, len(kinds)-1).Draw(rt, "kind")
			in[i] = revision.AmbiguousCandidate{
				ID:   mustHexID(t, object.SHA1, seed),
				Kind: kinds[kIdx],
			}
		}
		s1 := revision.SortAmbiguousCandidates(in)
		shuffled := slices.Clone(in)
		slices.Reverse(shuffled)
		s2 := revision.SortAmbiguousCandidates(shuffled)
		if !slices.Equal(s1, s2) {
			rt.Fatalf("SortAmbiguousCandidates order depended on input permutation: %v vs %v", s1, s2)
		}
	})
}
