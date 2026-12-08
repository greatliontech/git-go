package files_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPackedRefsCodec(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-reference-files-packed-lines",
		"REQ-reference-files-packed-header-read",
		"REQ-reference-files-packed-header-damage",
		"REQ-reference-files-packed-peeled",
		"REQ-reference-files-packed-fully-peeled",
		"REQ-reference-files-packed-explicit-peel",
		"REQ-reference-files-packed-unsorted",
		"REQ-reference-files-packed-sorted",
		"REQ-reference-files-packed-write",
		"REQ-reference-files-packed-damage",
	)

	ctx := context.Background()
	c1 := hexID(t, object.SHA1, '1')
	c2 := hexID(t, object.SHA1, '2')
	c3 := hexID(t, object.SHA1, '3')
	head := reference.MustNewName("HEAD")

	encoded, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{
		{Name: reference.MustNewName("refs/tags/v1"), ID: c2, PeeledID: c3},
		{Name: reference.MustNewName("channels/stable"), ID: c1},
		{Name: reference.MustNewName("refs/heads/main"), ID: c1},
	}, true, true)
	if err != nil {
		t.Fatalf("FormatPackedRefs: %v", err)
	}
	parsed, err := files.ParsePackedRefs(ctx, object.SHA1, encoded, nil)
	if err != nil || !parsed.Traits.Sorted || !parsed.Traits.Peeled || !parsed.Traits.FullyPeeled || len(parsed.Records) != 3 {
		t.Fatalf("ParsePackedRefs = (%+v, %v)", parsed, err)
	}
	if parsed.Records[0].Name.String() != "channels/stable" || parsed.Records[1].Name.String() != "refs/heads/main" || parsed.Records[2].PeeledID != c3 {
		t.Fatalf("unexpected records: %+v", parsed.Records)
	}

	// Unsorted file without 'sorted' trait is accepted by ParsePackedRefs.
	unsortedNoTrait := []byte(c2.String() + " refs/tags/z\n^" + c3.String() + "\n" + c1.String() + " refs/heads/a\n")
	if pf, err := files.ParsePackedRefs(ctx, object.SHA1, unsortedNoTrait, nil); err != nil || len(pf.Records) != 2 {
		t.Fatalf("unsorted without sorted trait = (%+v, %v)", pf, err)
	}
	// Bad header fails as corrupt.
	if _, err := files.ParsePackedRefs(ctx, object.SHA1, []byte("# bad header\n"), nil); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("bad header = %v, want ErrCorrupt", err)
	}

	traits := files.ParsePackedTraits("sorted peeled custom-trait")
	if !traits.HasHeader || !traits.Sorted || !traits.Peeled || traits.FullyPeeled || len(traits.Extra) != 1 || traits.Extra[0] != "custom-trait" {
		t.Fatalf("ParsePackedTraits = %+v", traits)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := files.ParsePackedRefs(cancelledCtx, object.SHA1, encoded, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ParsePackedRefs cancelled = %v, want context.Canceled", err)
	}

	// PackedRecord.Value() direct, peeled, and invalid zero/null IDs.
	recDir := files.PackedRecord{Name: head, ID: c1}
	if v, err := recDir.Value(); err != nil || !v.IsDirect() || v.TargetID() != c1 {
		t.Fatalf("PackedRecord.Value direct = (%v, %v)", v, err)
	}
	recPeel := files.PackedRecord{Name: head, ID: c1, PeeledID: c2}
	if v, err := recPeel.Value(); err != nil {
		t.Fatalf("PackedRecord.Value peeled: %v", err)
	} else if pid, ok := v.PeeledID(); !ok || pid != c2 {
		t.Fatalf("PackedRecord.Value peeled ID = (%v, %v)", pid, ok)
	}
	recBad := files.PackedRecord{Name: head, ID: reference.NullID(object.SHA1)}
	if _, err := recBad.Value(); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("PackedRecord.Value null ID = %v, want ErrInvalidNewValue", err)
	}

	// ParsePackedRefs wraps ErrInvalidName as ErrCorrupt and propagates operational validator errors.
	packedLine := []byte(c1.String() + " refs/heads/main\n")
	denyMain := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpLookup {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "denied"}
		}
		return nil
	})
	if _, err := files.ParsePackedRefs(ctx, object.SHA1, packedLine, denyMain); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("ParsePackedRefs with ErrInvalidName validator = %v, want ErrCorrupt", err)
	}
	opErr := &reference.StorageFailureError{Path: "packed-refs", Op: "validate", Err: errors.New("validator I/O fault")}
	failVal := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpLookup {
			return opErr
		}
		return nil
	})
	if _, err := files.ParsePackedRefs(ctx, object.SHA1, packedLine, failVal); !errors.Is(err, opErr) {
		t.Fatalf("ParsePackedRefs with operational validator error = %v, want %v", err, opErr)
	}
}

func TestPackedRefsCodecRapidProperties(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		format := object.SHA1
		if rapid.Bool().Draw(rt, "sha256") {
			format = object.SHA256
		}
		names := rapid.SliceOfDistinct(
			rapid.StringMatching(`refs/(heads|tags)/[a-z0-9_-]{1,12}`),
			func(s string) string { return s },
		).Draw(rt, "names")
		records := make([]files.PackedRecord, len(names))
		for i, n := range names {
			ch1 := byte('1' + rapid.IntRange(0, 8).Draw(rt, "idDigit"))
			id1, err := object.ParseID(format, strings.Repeat(string(ch1), format.HexSize()))
			if err != nil {
				rt.Fatal(err)
			}
			rec := files.PackedRecord{
				Name: reference.MustNewName(n),
				ID:   id1,
			}
			if rapid.Bool().Draw(rt, "peeled") {
				ch2 := byte('a' + rapid.IntRange(0, 5).Draw(rt, "peelDigit"))
				id2, err := object.ParseID(format, strings.Repeat(string(ch2), format.HexSize()))
				if err != nil {
					rt.Fatal(err)
				}
				rec.PeeledID = id2
			}
			records[i] = rec
		}

		peeled := rapid.Bool().Draw(rt, "peeledTrait")
		fullyPeeled := rapid.Bool().Draw(rt, "fullyPeeledTrait")
		encoded, err := files.FormatPackedRefs(format, records, peeled, fullyPeeled)
		if err != nil {
			rt.Fatalf("FormatPackedRefs: %v", err)
		}
		parsed, err := files.ParsePackedRefs(ctx, format, encoded, nil)
		if err != nil {
			rt.Fatalf("ParsePackedRefs: %v", err)
		}
		wantSorted := slices.Clone(records)
		slices.SortFunc(wantSorted, func(a, b files.PackedRecord) int {
			return strings.Compare(a.Name.String(), b.Name.String())
		})
		if !slices.Equal(parsed.Records, wantSorted) {
			rt.Fatalf("records mismatch: got %+v, want %+v", parsed.Records, wantSorted)
		}
	})
}

func TestAutoPackPolicyAndMergePackedRefs(t *testing.T) {
	t.Parallel()

	defPolicy := files.DefaultAutoPackPolicy()
	thresholdCases := []struct {
		bytes int64
		want  int
	}{
		{bytes: -100, want: 16},
		{bytes: 0, want: 16},
		{bytes: 1023, want: 16},
		{bytes: 1024, want: 16},
		{bytes: 2047, want: 16},
		{bytes: 2048, want: 20},
		{bytes: 4096, want: 24},
		{bytes: 64 * 1024, want: 40},
		{bytes: 1024 * 1024, want: 56},
	}
	for _, tc := range thresholdCases {
		if got := defPolicy.AutoPackThreshold(tc.bytes); got != tc.want {
			t.Fatalf("DefaultAutoPackPolicy().AutoPackThreshold(%d) = %d, want %d", tc.bytes, got, tc.want)
		}
	}
	if got := files.AutoPackPolicyFunc(nil).AutoPackThreshold(4096); got != 24 {
		t.Fatalf("AutoPackPolicyFunc(nil).AutoPackThreshold(4096) = %d, want 24", got)
	}
	// Monotonicity check across powers of two.
	prev := defPolicy.AutoPackThreshold(0)
	for shift := range 30 {
		cur := defPolicy.AutoPackThreshold(int64(1) << shift)
		if cur < prev {
			t.Fatalf("non-monotonic threshold at 1<<%d: %d < %d", shift, cur, prev)
		}
		prev = cur
	}

	ctx := context.Background()
	c1 := hexID(t, object.SHA1, '1')
	c2 := hexID(t, object.SHA1, '2')
	c3 := hexID(t, object.SHA1, '3')
	main := reference.MustNewName("refs/heads/main")
	tagV1 := reference.MustNewName("refs/tags/v1")
	tagV2 := reference.MustNewName("refs/tags/v2")
	head := reference.MustNewName("HEAD")

	// 1. MergePackedRefs with Peel function upgrades traits, peels both Original and Loose in deterministic order,
	// skips symbolic/broken/excluded/unaccepted loose entries, and returns sorted PruneCandidates.
	var peelOrder []object.ID
	mergedPeel, err := files.MergePackedRefs(ctx, files.PackedMergeInput{
		Original: files.PackedFile{
			Traits: files.PackedTraits{HasHeader: true, Sorted: true},
			Records: []files.PackedRecord{
				{Name: tagV1, ID: c1},
				{Name: main, ID: c1},
			},
		},
		HadPacked: true,
		Loose: map[string]reference.SnapshotEntry{
			head.String():  {Value: reference.MustSymbolic(main)},
			main.String():  {Value: reference.MustDirect(c2)},
			tagV2.String(): {Value: reference.MustDirect(c3)},
			"refs/heads/b": {Broken: true},
			"refs/heads/x": {Value: reference.MustDirect(c1), ExcludedFromEach: true},
		},
		AcceptLoose: func(name reference.Name) bool {
			return strings.HasPrefix(name.String(), "refs/")
		},
		Peel: func(_ context.Context, id object.ID) (object.ID, bool, error) {
			peelOrder = append(peelOrder, id)
			if id == c1 || id == c3 {
				return c2, true, nil
			}
			return object.ID{}, false, nil
		},
	})
	if err != nil {
		t.Fatalf("MergePackedRefs with Peel: %v", err)
	}
	if !mergedPeel.Peeled || !mergedPeel.FullyPeeled || len(mergedPeel.Records) != 3 {
		t.Fatalf("mergedPeel = %+v", mergedPeel)
	}
	if !slices.Equal(mergedPeel.PruneCandidates, []reference.Name{main, tagV2}) {
		t.Fatalf("PruneCandidates = %v, want [refs/heads/main, refs/tags/v2]", mergedPeel.PruneCandidates)
	}
	// Original sorted keys: refs/heads/main (c1), refs/tags/v1 (c1), then loose: refs/heads/main (c2), refs/tags/v2 (c3).
	if !slices.Equal(peelOrder, []object.ID{c1, c1, c2, c3}) {
		t.Fatalf("deterministic peel order = %v, want [%s %s %s %s]", peelOrder, c1, c1, c2, c3)
	}
	if mergedPeel.Records[0].Name != main || mergedPeel.Records[0].ID != c2 || mergedPeel.Records[0].PeeledID.IsSet() {
		t.Fatalf("mergedPeel.Records[0] = %+v", mergedPeel.Records[0])
	}
	if mergedPeel.Records[1].Name != tagV1 || !mergedPeel.Records[1].PeeledID.IsSet() || mergedPeel.Records[1].PeeledID != c2 {
		t.Fatalf("mergedPeel.Records[1] = %+v", mergedPeel.Records[1])
	}
	if mergedPeel.Records[2].Name != tagV2 || !mergedPeel.Records[2].PeeledID.IsSet() || mergedPeel.Records[2].PeeledID != c2 {
		t.Fatalf("mergedPeel.Records[2] = %+v", mergedPeel.Records[2])
	}

	// 2. Without Peel: retains existing peeled ID & traits when loose has identical ID,
	// downgrades FullyPeeled when an unpeeled branch loose ref changes ID while keeping Peeled via PeelTraitMatch,
	// and downgrades Peeled when an unpeeled tag loose ref is introduced.
	sameIDMerge, err := files.MergePackedRefs(ctx, files.PackedMergeInput{
		Original: files.PackedFile{
			Traits:  files.PackedTraits{HasHeader: true, Sorted: true, Peeled: true, FullyPeeled: true},
			Records: mergedPeel.Records,
		},
		HadPacked:      true,
		Loose:          map[string]reference.SnapshotEntry{tagV1.String(): {Value: reference.MustDirect(c1)}},
		PeelTraitMatch: func(raw string) bool { return strings.HasPrefix(raw, "refs/tags/") },
	})
	if err != nil || !sameIDMerge.Peeled || !sameIDMerge.FullyPeeled || !sameIDMerge.Records[1].PeeledID.IsSet() {
		t.Fatalf("sameIDMerge = (%+v, %v), want Peeled && FullyPeeled preserved", sameIDMerge, err)
	}

	branchUpdateMerge, err := files.MergePackedRefs(ctx, files.PackedMergeInput{
		Original: files.PackedFile{
			Traits:  files.PackedTraits{HasHeader: true, Sorted: true, Peeled: true, FullyPeeled: true},
			Records: mergedPeel.Records,
		},
		HadPacked:      true,
		Loose:          map[string]reference.SnapshotEntry{main.String(): {Value: reference.MustDirect(c3)}},
		PeelTraitMatch: func(raw string) bool { return strings.HasPrefix(raw, "refs/tags/") },
	})
	if err != nil || !branchUpdateMerge.Peeled || branchUpdateMerge.FullyPeeled {
		t.Fatalf("branchUpdateMerge = (%+v, %v), want Peeled=true FullyPeeled=false", branchUpdateMerge, err)
	}

	tagUpdateMerge, err := files.MergePackedRefs(ctx, files.PackedMergeInput{
		Original: files.PackedFile{
			Traits:  files.PackedTraits{HasHeader: true, Sorted: true, Peeled: true, FullyPeeled: true},
			Records: mergedPeel.Records,
		},
		HadPacked:      true,
		Loose:          map[string]reference.SnapshotEntry{tagV2.String(): {Value: reference.MustDirect(c1)}},
		PeelTraitMatch: func(raw string) bool { return strings.HasPrefix(raw, "refs/tags/") },
	})
	if err != nil || tagUpdateMerge.Peeled || tagUpdateMerge.FullyPeeled {
		t.Fatalf("tagUpdateMerge = (%+v, %v), want Peeled=false FullyPeeled=false", tagUpdateMerge, err)
	}

	// 3. Error propagation from Peel and context cancellation.
	peelSentinel := errors.New("peel object store fault")
	if _, pErr := files.MergePackedRefs(ctx, files.PackedMergeInput{
		Original: files.PackedFile{Records: []files.PackedRecord{{Name: main, ID: c1}}},
		Peel: func(context.Context, object.ID) (object.ID, bool, error) {
			return object.ID{}, false, peelSentinel
		},
	}); !errors.Is(pErr, peelSentinel) {
		t.Fatalf("MergePackedRefs Peel error = %v, want %v", pErr, peelSentinel)
	}
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, cErr := files.MergePackedRefs(cancelledCtx, files.PackedMergeInput{}); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("MergePackedRefs cancelled = %v, want context.Canceled", cErr)
	}
}
