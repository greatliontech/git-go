package replace_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestReplacementNameAndParse(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-replace-name", "REQ-replace-invalid")

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		id := mustID(t, format, 0xab)
		refName, err := replace.RefName(id)
		if err != nil {
			t.Fatalf("ReplacementName(%s): %v", format, err)
		}
		wantName := "refs/replace/" + id.String()
		if refName.String() != wantName {
			t.Fatalf("ReplacementName = %q, want %q", refName.String(), wantName)
		}
		if len(strings.TrimPrefix(refName.String(), replace.RefPrefix)) != format.HexSize() {
			t.Fatalf("suffix len = %d, want %d", len(refName.String())-len(replace.RefPrefix), format.HexSize())
		}

		parsed, err := replace.ParseRefName(format, refName.String())
		if err != nil || parsed != id {
			t.Fatalf("ParseReplacementName(%q) = (%s, %v), want (%s, nil)", refName, parsed, err, id)
		}

		nullID, _ := format.NullID()
		if _, err := replace.RefName(nullID); !errors.Is(err, object.ErrInvalidLookupArgument) {
			t.Fatalf("ReplacementName(null %s) = %v, want ErrInvalidLookupArgument", format, err)
		}

		upperHex := strings.ToUpper(id.String())
		badNames := []string{
			"",
			"HEAD",
			"refs/heads/main",
			"refs/replace",
			"refs/replace/",
			"refs/replace/" + id.String()[:12],
			"refs/replace/" + id.String() + "0",
			"refs/replace/" + id.String() + "-extra",
			"refs/replace/nested/" + id.String(),
			"refs/replace/" + upperHex,
			"refs/replace/" + strings.Repeat("0", format.HexSize()),
			"refs/replace/" + strings.Repeat("g", format.HexSize()),
		}
		for _, bad := range badNames {
			_, err := replace.ParseRefName(format, bad)
			if !errors.Is(err, replace.ErrInvalidReplacement) {
				t.Fatalf("ParseReplacementName(%s, %q) = %v, want ErrInvalidReplacement", format, bad, err)
			}
			var invErr *replace.InvalidReplacementError
			if !errors.As(err, &invErr) || invErr.RefName != bad {
				t.Fatalf("ParseReplacementName(%q) error = %#v, want RefName=%q", bad, err, bad)
			}
		}
	}

	// Unset ID rejected by ReplacementName; invalid format rejected by ParseReplacementName.
	if _, err := replace.RefName(object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("ReplacementName(unset) = %v, want ErrInvalidLookupArgument", err)
	}
	if _, err := replace.ParseRefName(object.FormatUnset, "refs/replace/"+strings.Repeat("1", 40)); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("ParseReplacementName(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := replace.ParseRefName(object.Format(99), "refs/replace/"+strings.Repeat("1", 40)); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("ParseReplacementName(Format(99)) = %v, want ErrInvalidID", err)
	}

	// Cross-format hex length rejected as invalid replacement suffix.
	sha256ID := mustID(t, object.SHA256, 0x42)
	if _, err := replace.ParseRefName(object.SHA1, replace.RefPrefix+sha256ID.String()); !errors.Is(err, replace.ErrInvalidReplacement) {
		t.Fatalf("ParseReplacementName(SHA1, sha256 suffix) = %v, want ErrInvalidReplacement", err)
	}
}

func TestNewMapValidationAndSnapshot(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-replace-inputs", "REQ-replace-map", "REQ-replace-invalid")

	id1 := mustID(t, object.SHA1, 0x30)
	id2 := mustID(t, object.SHA1, 0x10)
	id3 := mustID(t, object.SHA1, 0x20)
	id256 := mustID(t, object.SHA256, 0x10)
	nullSHA1, _ := object.SHA1.NullID()

	if _, err := replace.NewMap(object.FormatUnset); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("NewMap(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: id256, TargetID: id1}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("NewMap(wrong OriginalID format) = %v, want ErrFormatMismatch", err)
	}
	if _, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: id1, TargetID: id256}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("NewMap(wrong TargetID format) = %v, want ErrFormatMismatch", err)
	}
	if _, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: object.ID{}, TargetID: id1}); !errors.Is(err, replace.ErrInvalidReplacement) {
		t.Fatalf("NewMap(unset OriginalID) = %v, want ErrInvalidReplacement", err)
	}
	if _, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: nullSHA1, TargetID: id1}); !errors.Is(err, replace.ErrInvalidReplacement) {
		t.Fatalf("NewMap(null OriginalID) = %v, want ErrInvalidReplacement", err)
	}
	if _, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: id1, TargetID: object.ID{}}); !errors.Is(err, replace.ErrInvalidReplacement) {
		t.Fatalf("NewMap(unset TargetID) = %v, want ErrInvalidReplacement", err)
	}
	if _, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: id1, TargetID: nullSHA1}); !errors.Is(err, replace.ErrInvalidReplacement) {
		t.Fatalf("NewMap(null TargetID) = %v, want ErrInvalidReplacement", err)
	}
	if _, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: id1,
		TargetID:   id2,
		RefName:    replace.RefPrefix + strings.ToUpper(id1.String()),
	}); !errors.Is(err, replace.ErrInvalidReplacement) {
		t.Fatalf("NewMap(uppercase RefName) = %v, want ErrInvalidReplacement", err)
	}
	if _, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: id1,
		TargetID:   id2,
		RefName:    replace.RefPrefix + id2.String(),
	}); !errors.Is(err, replace.ErrInvalidReplacement) {
		t.Fatalf("NewMap(mismatched RefName) = %v, want ErrInvalidReplacement", err)
	}
	if _, err := replace.NewMap(object.SHA1,
		replace.Entry{OriginalID: id1, TargetID: id2},
		replace.Entry{OriginalID: id1, TargetID: id3},
	); !errors.Is(err, replace.ErrInvalidReplacement) {
		t.Fatalf("NewMap(duplicate OriginalID) = %v, want ErrInvalidReplacement", err)
	}

	// ValidateCreatePair enforces creation-time self-edge refusal and ID checks.
	if err := replace.ValidateCreatePair(object.FormatUnset, id1, id2); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("ValidateCreatePair(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if err := replace.ValidateCreatePair(object.SHA1, id256, id2); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ValidateCreatePair(format mismatch) = %v, want ErrFormatMismatch", err)
	}
	if err := replace.ValidateCreatePair(object.SHA1, nullSHA1, id2); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("ValidateCreatePair(null orig) = %v, want ErrInvalidLookupArgument", err)
	}
	if err := replace.ValidateCreatePair(object.SHA1, id1, id1); !errors.Is(err, replace.ErrChainRefused) {
		t.Fatalf("ValidateCreatePair(self) = %v, want ErrChainRefused", err)
	} else {
		var cr *replace.ChainRefusedError
		if !errors.As(err, &cr) || !slices.Equal(cr.Chain, []object.ID{id1, id1}) {
			t.Fatalf("ValidateCreatePair(self) ChainRefusedError = %#v", err)
		}
	}
	if err := replace.ValidateCreatePair(object.SHA1, id1, id2); err != nil {
		t.Fatalf("ValidateCreatePair(valid) = %v", err)
	}

	// NewMap sorts deterministically by OriginalID, clones inputs, and admits self-edges for lookup refusal.
	input := []replace.Entry{
		{OriginalID: id1, TargetID: id3, RefName: replace.RefPrefix + id1.String()},
		{OriginalID: id2, TargetID: id2},
	}
	m, err := replace.NewMap(object.SHA1, input...)
	if err != nil {
		t.Fatalf("NewMap: %v", err)
	}
	input[0].TargetID = id1 // mutating caller slice must not mutate m
	if got, ok := m.Lookup(id1); !ok || got != id3 {
		t.Fatalf("m.Lookup(id1) = (%s, %v), want (%s, true)", got, ok, id3)
	}
	if ent, ok := m.LookupEntry(id1); !ok || ent.RefName != replace.RefPrefix+id1.String() {
		t.Fatalf("m.LookupEntry(id1) = (%+v, %v)", ent, ok)
	}
	entries := m.Entries()
	if len(entries) != 2 || entries[0].OriginalID != id2 || entries[1].OriginalID != id1 {
		t.Fatalf("m.Entries() = %+v, want sorted [id2, id1]", entries)
	}
	entries[0].TargetID = id3 // mutating returned slice must not mutate m
	if got, _ := m.Lookup(id2); got != id2 {
		t.Fatalf("mutating Entries() mutated Map")
	}
	if _, chain, _, err := m.ResolveChain(id2); !errors.Is(err, replace.ErrChainRefused) || !slices.Equal(chain, []object.ID{id2, id2}) {
		t.Fatalf("m.ResolveChain(self) = (%v, %v), want ErrChainRefused [id2, id2]", chain, err)
	}

	// Nil *Map receiver safety.
	var nilMap *replace.Map
	if nilMap.Format() != object.FormatUnset || nilMap.Len() != 0 || nilMap.Entries() != nil {
		t.Fatalf("nil *Map accessors returned non-zero state")
	}
	if _, ok := nilMap.Lookup(id1); ok {
		t.Fatalf("nilMap.Lookup returned true")
	}
	if _, ok := nilMap.LookupEntry(id1); ok {
		t.Fatalf("nilMap.LookupEntry returned true")
	}
	if tgt, chain, replaced, err := nilMap.ResolveChain(id1); err != nil || replaced || tgt != id1 || chain != nil {
		t.Fatalf("nilMap.ResolveChain(id1) = (%s, %v, %v, %v)", tgt, chain, replaced, err)
	}
	if _, _, _, err := nilMap.ResolveChain(object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("nilMap.ResolveChain(unset) = %v, want ErrInvalidLookupArgument", err)
	}
}

func TestLoadFromRefsValidationAndSnapshotImmutability(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-replace-inputs",
		"REQ-replace-map",
		"REQ-replace-invalid",
		"REQ-replace-no-write",
	)

	ctx := context.Background()
	idA := mustID(t, object.SHA1, 0x01)
	idB := mustID(t, object.SHA1, 0x02)
	idC := mustID(t, object.SHA1, 0x03)
	id256 := mustID(t, object.SHA256, 0x04)

	// Nil context and nil scanner panic as misuse.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected panic on nil context")
			}
		}()
		var nilCtx context.Context
		_, _ = replace.LoadFromRefs(nilCtx, object.SHA1, newFakeRefScanner())
	}()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected panic on nil reference.Scanner")
			}
		}()
		_, _ = replace.LoadFromRefs(ctx, object.SHA1, nil)
	}()

	// Precedence: invalid format ahead of cancelled context; cancelled context ahead of Each I/O.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	sc := newFakeRefScanner()
	if _, err := replace.LoadFromRefs(canceledCtx, object.FormatUnset, sc); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("LoadFromRefs(canceled, FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := replace.LoadFromRefs(canceledCtx, object.SHA1, sc); !errors.Is(err, context.Canceled) {
		t.Fatalf("LoadFromRefs(canceled, SHA1) = %v, want context.Canceled", err)
	}
	if sc.eachCalls != 0 {
		t.Fatalf("LoadFromRefs invoked Each on already-canceled context (%d calls)", sc.eachCalls)
	}

	// Empty replacement namespace succeeds while ignoring non-replacement refs.
	scNonReplace := newFakeRefScanner(reference.Ref{
		Name:      "refs/heads/main",
		ValidName: reference.MustNewName("refs/heads/main"),
		Value:     reference.MustDirect(idA),
	})
	emptyMap, err := replace.LoadFromRefs(ctx, object.SHA1, scNonReplace)
	if err != nil || emptyMap.Len() != 0 || emptyMap.Format() != object.SHA1 {
		t.Fatalf("LoadFromRefs(empty replace) = (%v, %v)", emptyMap, err)
	}

	// Snapshot immutability: mutating the scanner after LoadFromRefs does not alter the captured Map.
	nameA, _ := replace.RefName(idA)
	scLive := newFakeRefScanner(reference.Ref{
		Name:      nameA.String(),
		ValidName: nameA,
		Value:     reference.MustDirect(idB),
	})
	captured, err := replace.LoadFromRefs(ctx, object.SHA1, scLive)
	if err != nil || captured.Len() != 1 {
		t.Fatalf("LoadFromRefs(scLive): (%v, %v)", captured, err)
	}
	scLive.setRefs(reference.Ref{
		Name:      nameA.String(),
		ValidName: nameA,
		Value:     reference.MustDirect(idC),
	})
	if got, ok := captured.Lookup(idA); !ok || got != idB {
		t.Fatalf("captured.Lookup(idA) after ref mutation = (%s, %v), want (%s, true)", got, ok, idB)
	}

	// Invalid replacement cases in LoadFromRefs preserve offending reference data.
	symVal := reference.MustSymbolic(reference.MustNewName("refs/heads/main"))
	wrongFmtVal := reference.MustDirect(id256)
	badCases := []struct {
		name  string
		refs  []reference.Ref
		check func(*testing.T, *replace.InvalidReplacementError)
	}{
		{
			name: "non-canonical uppercase suffix",
			refs: []reference.Ref{{
				Name:  replace.RefPrefix + strings.ToUpper(idA.String()),
				Value: reference.MustDirect(idB),
			}},
			check: func(t *testing.T, e *replace.InvalidReplacementError) {
				if e.RefName != replace.RefPrefix+strings.ToUpper(idA.String()) || e.Value != reference.MustDirect(idB) {
					t.Fatalf("unexpected error data: %+v", e)
				}
			},
		},
		{
			name: "broken reference",
			refs: []reference.Ref{{
				Name:         nameA.String(),
				Broken:       true,
				BrokenDetail: "corrupt loose ref",
				RawBytes:     []byte("bad-bytes\n"),
			}},
			check: func(t *testing.T, e *replace.InvalidReplacementError) {
				if !e.Broken || e.BrokenDetail != "corrupt loose ref" || string(e.RawBytes) != "bad-bytes\n" {
					t.Fatalf("broken ref evidence lost: %+v", e)
				}
			},
		},
		{
			name: "symbolic reference value",
			refs: []reference.Ref{{
				Name:  nameA.String(),
				Value: symVal,
			}},
			check: func(t *testing.T, e *replace.InvalidReplacementError) {
				if e.RefName != nameA.String() || e.Value != symVal || e.OriginalID != idA {
					t.Fatalf("symbolic ref evidence lost: %+v", e)
				}
			},
		},
		{
			name: "unset zero value",
			refs: []reference.Ref{{
				Name:  nameA.String(),
				Value: reference.Value{},
			}},
			check: func(t *testing.T, e *replace.InvalidReplacementError) {
				if !e.Value.IsZero() || e.OriginalID != idA {
					t.Fatalf("zero value evidence lost: %+v", e)
				}
			},
		},
		{
			name: "mismatched target format",
			refs: []reference.Ref{{
				Name:  nameA.String(),
				Value: wrongFmtVal,
			}},
			check: func(t *testing.T, e *replace.InvalidReplacementError) {
				if e.Value != wrongFmtVal || e.TargetID != id256 {
					t.Fatalf("wrong-format value evidence lost: %+v", e)
				}
			},
		},
		{
			name: "duplicate replacement ref",
			refs: []reference.Ref{
				{Name: nameA.String(), Value: reference.MustDirect(idB)},
				{Name: nameA.String(), Value: reference.MustDirect(idC)},
			},
			check: func(t *testing.T, e *replace.InvalidReplacementError) {
				if e.OriginalID != idA {
					t.Fatalf("duplicate ref evidence lost: %+v", e)
				}
			},
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := replace.LoadFromRefs(ctx, object.SHA1, newFakeRefScanner(tc.refs...))
			if !errors.Is(err, replace.ErrInvalidReplacement) {
				t.Fatalf("err = %v, want ErrInvalidReplacement", err)
			}
			var invErr *replace.InvalidReplacementError
			if !errors.As(err, &invErr) {
				t.Fatalf("errors.As(InvalidReplacementError) failed for %T", err)
			}
			tc.check(t, invErr)
		})
	}

	// Underlying scanner error propagates untouched.
	scanBoom := errors.New("scanner storage failure")
	scFail := newFakeRefScanner()
	scFail.eachErr = scanBoom
	if _, err := replace.LoadFromRefs(ctx, object.SHA1, scFail); !errors.Is(err, scanBoom) {
		t.Fatalf("LoadFromRefs(eachErr) = %v, want scanBoom", err)
	}
}

func TestMapAndCodecRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		nNodes := rapid.IntRange(1, 8).Draw(rt, "nNodes")
		nodes := make([]object.ID, nNodes)
		for i := range nNodes {
			nodes[i] = mustID(t, format, byte(i+1))
			name, err := replace.RefName(nodes[i])
			if err != nil {
				rt.Fatalf("ReplacementName: %v", err)
			}
			roundTrip, err := replace.ParseRefName(format, name.String())
			if err != nil || roundTrip != nodes[i] {
				rt.Fatalf("round-trip failed: (%s, %v)", roundTrip, err)
			}
		}

		// Generate random partial function orig -> target over nodes.
		var entries []replace.Entry
		var refs []reference.Ref
		oracle := make(map[object.ID]object.ID)
		for _, u := range nodes {
			if rapid.Bool().Draw(rt, "hasEdge") {
				v := rapid.SampledFrom(nodes).Draw(rt, "target")
				name, _ := replace.RefName(u)
				entries = append(entries, replace.Entry{
					OriginalID: u,
					TargetID:   v,
					RefName:    name.String(),
				})
				refs = append(refs, reference.Ref{
					Name:      name.String(),
					ValidName: name,
					Value:     reference.MustDirect(v),
				})
				oracle[u] = v
			}
		}

		m1, err := replace.NewMap(format, entries...)
		if err != nil {
			rt.Fatalf("NewMap: %v", err)
		}
		m2, err := replace.LoadFromRefs(context.Background(), format, newFakeRefScanner(refs...))
		if err != nil {
			rt.Fatalf("LoadFromRefs: %v", err)
		}
		if !slices.Equal(m1.Entries(), m2.Entries()) {
			rt.Fatalf("NewMap vs LoadFromRefs mismatch: %+v vs %+v", m1.Entries(), m2.Entries())
		}

		// Verify ResolveChain against independent oracle simulation for every node.
		for _, start := range nodes {
			gotTgt, gotChain, gotRep, gotErr := m1.ResolveChain(start)

			cur := start
			var wantChain []object.ID
			var wantRefused bool
			for depth := 0; ; depth++ {
				nxt, ok := oracle[cur]
				if !ok {
					break
				}
				if depth == 0 {
					wantChain = []object.ID{start}
				}
				if depth >= replace.MaxDepth || slices.Contains(wantChain, nxt) {
					wantChain = append(wantChain, nxt)
					wantRefused = true
					break
				}
				wantChain = append(wantChain, nxt)
				cur = nxt
			}

			if wantRefused {
				if !errors.Is(gotErr, replace.ErrChainRefused) || !slices.Equal(gotChain, wantChain) {
					rt.Fatalf("ResolveChain(%s) = (%s, %v, %v, %v), want refused %v", start, gotTgt, gotChain, gotRep, gotErr, wantChain)
				}
			} else {
				wantRep := len(wantChain) > 0
				if gotErr != nil || gotRep != wantRep || gotTgt != cur || !slices.Equal(gotChain, wantChain) {
					rt.Fatalf("ResolveChain(%s) = (%s, %v, %v, %v), want (%s, %v, %v, nil)", start, gotTgt, gotChain, gotRep, gotErr, cur, wantChain, wantRep)
				}
			}
		}
	})
}
