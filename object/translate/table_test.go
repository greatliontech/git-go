package translate

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"pgregory.net/rapid"
)

func TestOppositeFormatAndConstantPairs(t *testing.T) {
	t.Parallel()

	opp1, err := OppositeFormat(object.SHA1)
	if err != nil || opp1 != object.SHA256 {
		t.Fatalf("OppositeFormat(SHA1) = (%v, %v), want (SHA256, nil)", opp1, err)
	}
	opp2, err := OppositeFormat(object.SHA256)
	if err != nil || opp2 != object.SHA1 {
		t.Fatalf("OppositeFormat(SHA256) = (%v, %v), want (SHA1, nil)", opp2, err)
	}
	if _, err := OppositeFormat(object.FormatUnset); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("OppositeFormat(FormatUnset) err = %v, want ErrInvalidID", err)
	}
	if _, err := ConstantPairs(object.FormatUnset); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("ConstantPairs(FormatUnset) err = %v, want ErrInvalidID", err)
	}

	c1, err := ConstantPairs(object.SHA1)
	if err != nil {
		t.Fatalf("ConstantPairs(SHA1): %v", err)
	}
	if c1[0].StorageID.String() != "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391" ||
		c1[0].CompatID.String() != "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813" {
		t.Fatalf("unexpected empty blob constant pair: %+v", c1[0])
	}
	if c1[1].StorageID.String() != "4b825dc642cb6eb9a060e54bf8d69288fbee4904" ||
		c1[1].CompatID.String() != "6ef19b41225c5369f1c104d45d8d85efa9b057b53b14b4b9b939dd74decc5321" {
		t.Fatalf("unexpected empty tree constant pair: %+v", c1[1])
	}

	c2, err := ConstantPairs(object.SHA256)
	if err != nil {
		t.Fatalf("ConstantPairs(SHA256): %v", err)
	}
	if c2[0].StorageID != c1[0].CompatID || c2[0].CompatID != c1[0].StorageID {
		t.Fatalf("SHA256 constant blob pair is not mirror of SHA1: %+v", c2[0])
	}
	if c2[1].StorageID != c1[1].CompatID || c2[1].CompatID != c1[1].StorageID {
		t.Fatalf("SHA256 constant tree pair is not mirror of SHA1: %+v", c2[1])
	}
}

func TestMemoryTableConcurrencyAndConstants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tbl, err := NewMemoryTable(object.SHA1, "mem:test")
	if err != nil {
		t.Fatalf("NewMemoryTable: %v", err)
	}

	pairs, err := tbl.Pairs(ctx)
	if err != nil || len(pairs) != 0 {
		t.Fatalf("Pairs() = (%v, %v), want empty", pairs, err)
	}
	consts, _ := ConstantPairs(object.SHA1)
	gotCompat, err := tbl.LookupStorage(ctx, consts[0].StorageID)
	if err != nil || gotCompat != consts[0].CompatID {
		t.Fatalf("LookupStorage(emptyBlob) = (%v, %v), want %v", gotCompat, err, consts[0].CompatID)
	}
	gotStorage, err := tbl.LookupCompat(ctx, consts[1].CompatID)
	if err != nil || gotStorage != consts[1].StorageID {
		t.Fatalf("LookupCompat(emptyTree) = (%v, %v), want %v", gotStorage, err, consts[1].StorageID)
	}

	p1 := Pair{StorageID: mustID(t, object.SHA1, 0x20), CompatID: mustID(t, object.SHA256, 0x81)}
	p2 := Pair{StorageID: mustID(t, object.SHA1, 0x10), CompatID: mustID(t, object.SHA256, 0x82)}

	validated, err := ValidatePairs(object.SHA1, object.SHA256, []Pair{p1, p2, p1}, "mem:test")
	if err != nil || len(validated) != 2 {
		t.Fatalf("ValidatePairs = (%v, %v), want 2 pairs", validated, err)
	}
	if err := tbl.PutPairs(ctx, p1, p2, p1); err != nil {
		t.Fatalf("PutPairs: %v", err)
	}
	stored, err := tbl.Pairs(ctx)
	if err != nil || len(stored) != 2 {
		t.Fatalf("Pairs() after PutPairs = (%v, %v), want 2 pairs", stored, err)
	}

	matched, err := tbl.MatchCompatPrefix(ctx, "8")
	if err != nil || len(matched) < 2 {
		t.Fatalf("MatchCompatPrefix('8') = (%v, %v)", matched, err)
	}

	conflictStorage := Pair{StorageID: p1.StorageID, CompatID: mustID(t, object.SHA256, 0x99)}
	if err := tbl.PutPairs(ctx, conflictStorage); !errors.Is(err, ErrTranslationConflict) {
		t.Fatalf("conflicting StorageID PutPairs err = %v, want ErrTranslationConflict", err)
	}
	conflictCompat := Pair{StorageID: mustID(t, object.SHA1, 0x77), CompatID: p1.CompatID}
	if err := tbl.PutPairs(ctx, conflictCompat); !errors.Is(err, ErrTranslationConflict) {
		t.Fatalf("conflicting CompatID PutPairs err = %v, want ErrTranslationConflict", err)
	}
	conflictConstCompat := Pair{StorageID: mustID(t, object.SHA1, 0x78), CompatID: consts[0].CompatID}
	if err := tbl.PutPairs(ctx, conflictConstCompat); !errors.Is(err, ErrTranslationConflict) {
		t.Fatalf("conflicting constant CompatID PutPairs err = %v, want ErrTranslationConflict", err)
	}

	// Pre-cancelled context fails immediately before acquiring writeSem.
	preCanceled, preCancel := context.WithCancel(ctx)
	preCancel()
	if err := tbl.PutPairs(preCanceled, p1); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled PutPairs err = %v, want context.Canceled", err)
	}

	// Concurrent readers remain unblocked while writer holds UpdateLocked, and
	// competing writers abort via context cancellation / deadline (REQ-object-translate-table-writers).
	entered := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		uErr := tbl.UpdateLocked(ctx, func(_ context.Context, cur []Pair) ([]Pair, error) {
			close(entered)
			<-release
			return cur[:1], nil
		})
		if uErr != nil {
			t.Errorf("UpdateLocked: %v", uErr)
		}
	}()

	<-entered
	if got, rErr := tbl.LookupStorage(ctx, p1.StorageID); rErr != nil || got != p1.CompatID {
		t.Fatalf("concurrent LookupStorage failed while writer active: (%v, %v)", got, rErr)
	}

	waitCtx, cancelWait := context.WithTimeout(ctx, 15*time.Millisecond)
	defer cancelWait()
	if wErr := tbl.PutPairs(waitCtx, p1); !errors.Is(wErr, context.DeadlineExceeded) {
		t.Fatalf("competing writer timeout err = %v, want context.DeadlineExceeded", wErr)
	}

	cancelCtx, cancelCompeting := context.WithCancel(ctx)
	competingDone := make(chan error, 1)
	go func() {
		competingDone <- tbl.ReplaceAll(cancelCtx, p1)
	}()
	cancelCompeting()
	if cErr := <-competingDone; !errors.Is(cErr, context.Canceled) {
		t.Fatalf("competing writer cancel err = %v, want context.Canceled", cErr)
	}

	close(release)
	wg.Wait()
}

func TestMemoryTableRapidProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		storageFmt := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "storageFmt")
		compatFmt, _ := OppositeFormat(storageFmt)
		n := rapid.IntRange(0, 12).Draw(rt, "n")
		var pairs []Pair
		for i := range n {
			seed := byte(i + 1)
			pairs = append(pairs, Pair{
				StorageID: mustID(t, storageFmt, seed),
				CompatID:  mustID(t, compatFmt, seed),
			})
		}
		validated, err := ValidatePairs(storageFmt, compatFmt, pairs, "rapid-mem")
		if err != nil {
			rt.Fatalf("ValidatePairs: %v", err)
		}
		tbl, err := NewMemoryTable(storageFmt, "rapid-mem")
		if err != nil {
			rt.Fatalf("NewMemoryTable: %v", err)
		}
		if err := tbl.PutPairs(ctx, pairs...); err != nil {
			rt.Fatalf("PutPairs: %v", err)
		}
		var scanned []Pair
		if err := tbl.EachPair(ctx, func(p Pair) error {
			scanned = append(scanned, p)
			return nil
		}); err != nil {
			rt.Fatalf("EachPair: %v", err)
		}
		if !slices.Equal(validated, scanned) {
			rt.Fatalf("scanned pairs %v != validated %v", scanned, validated)
		}
		for _, p := range validated {
			gotC, err := tbl.LookupStorage(ctx, p.StorageID)
			if err != nil || gotC != p.CompatID {
				rt.Fatalf("LookupStorage(%v) = (%v, %v), want %v", p.StorageID, gotC, err, p.CompatID)
			}
			gotS, err := tbl.LookupCompat(ctx, p.CompatID)
			if err != nil || gotS != p.StorageID {
				rt.Fatalf("LookupCompat(%v) = (%v, %v), want %v", p.CompatID, gotS, err, p.StorageID)
			}
		}
	})
}

func TestVerifyAndImportPairs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	base := newFakeMemStore(object.SHA1)
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("verified payload\n"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	if err := base.Persist(ctx, blob); err != nil {
		t.Fatalf("base.Persist: %v", err)
	}
	compatBlob, err := object.NewBlob(ctx, object.SHA256, object.NewStringContent("verified payload\n"))
	if err != nil {
		t.Fatalf("NewBlob(SHA256): %v", err)
	}

	ts, err := OpenTranslatingStore(ctx, base, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}

	// Empty candidates is a no-op.
	if err := VerifyAndImportPairs(ctx, base, ts, nil, "test-idx"); err != nil {
		t.Fatalf("VerifyAndImportPairs(nil): %v", err)
	}

	// Valid candidate is verified and imported through a wrapped reader (discovering object.Checker via UnwrapAs); missing candidate is skipped.
	wrappedBase := shallow.WithParentOverrides(base, nil)
	missingS := mustID(t, object.SHA1, 0xaa)
	missingC := mustID(t, object.SHA256, 0xbb)
	if err := VerifyAndImportPairs(ctx, wrappedBase, ts, []Pair{
		{StorageID: blob.ID(), CompatID: compatBlob.ID()},
		{StorageID: missingS, CompatID: missingC},
	}, "test-idx"); err != nil {
		t.Fatalf("VerifyAndImportPairs: %v", err)
	}
	if got, err := ts.MapID(ctx, blob.ID(), object.SHA256); err != nil || got != compatBlob.ID() {
		t.Fatalf("MapID after VerifyAndImportPairs = (%v, %v), want %v", got, err, compatBlob.ID())
	}

	// Conflicting CompatID fails with ErrTranslationConflict.
	tsConflict, _ := OpenTranslatingStore(ctx, base, OpenOptions{})
	wrongCompat := mustID(t, object.SHA256, 0xcc)
	conflictErr := VerifyAndImportPairs(ctx, base, tsConflict, []Pair{
		{StorageID: blob.ID(), CompatID: wrongCompat},
	}, "test-idx")
	if !errors.Is(conflictErr, ErrTranslationConflict) {
		t.Fatalf("conflicting candidate err = %v, want ErrTranslationConflict", conflictErr)
	}
	var tcErr *TranslationConflictError
	if !errors.As(conflictErr, &tcErr) || tcErr.Reason != "mapped compatibility id disagrees with derived object content" {
		t.Fatalf("unexpected TranslationConflictError: %+v", conflictErr)
	}

	// Corrupt stored native bytes fail verification via verify.NewVerifyingReader with ErrCorrupt.
	corruptStore := newFakeMemStore(object.SHA1)
	corruptStore.putRaw(blob.ID(), object.KindBlob, []byte("tampered bytes\n"))
	tsCorrupt, _ := OpenTranslatingStore(ctx, corruptStore, OpenOptions{})
	if err := VerifyAndImportPairs(ctx, corruptStore, tsCorrupt, []Pair{
		{StorageID: blob.ID(), CompatID: compatBlob.ID()},
	}, "test-idx"); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("corrupt native object err = %v, want ErrCorrupt", err)
	}
}

func TestVerifyAndImportPairsRapidProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		storageFmt := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "storageFmt")
		compatFmt, _ := OppositeFormat(storageFmt)
		payload := rapid.SliceOfBytesMatching(".*").Draw(rt, "payload")

		base := newFakeMemStore(storageFmt)
		nativeBlob, err := object.NewBlob(ctx, storageFmt, object.NewBytesContent(payload))
		if err != nil {
			rt.Fatalf("NewBlob(native): %v", err)
		}
		compatBlob, err := object.NewBlob(ctx, compatFmt, object.NewBytesContent(payload))
		if err != nil {
			rt.Fatalf("NewBlob(compat): %v", err)
		}
		if err := base.Persist(ctx, nativeBlob); err != nil {
			rt.Fatalf("Persist: %v", err)
		}

		ts, err := OpenTranslatingStore(ctx, base, OpenOptions{})
		if err != nil {
			rt.Fatalf("OpenTranslatingStore: %v", err)
		}
		if err := VerifyAndImportPairs(ctx, base, ts, []Pair{
			{StorageID: nativeBlob.ID(), CompatID: compatBlob.ID()},
		}, "rapid-idx"); err != nil {
			rt.Fatalf("VerifyAndImportPairs: %v", err)
		}
		gotCompat, err := ts.MapID(ctx, nativeBlob.ID(), compatFmt)
		if err != nil || gotCompat != compatBlob.ID() {
			rt.Fatalf("MapID = (%v, %v), want %v", gotCompat, err, compatBlob.ID())
		}
	})
}

func TestValidatePairsAndMemoryTableErrorPrecedenceParity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	s1 := mustID(t, object.SHA1, 0x11)
	c1 := mustID(t, object.SHA256, 0xa1)
	c2 := mustID(t, object.SHA256, 0xa2)
	c3 := mustID(t, object.SHA256, 0xa3)
	sNull, _ := object.SHA1.NullID()
	consts, _ := ConstantPairs(object.SHA1)

	cases := []struct {
		name  string
		pairs []Pair
		want  error
	}{
		{
			name: "ordinary-conflict-before-null-id",
			pairs: []Pair{
				{StorageID: s1, CompatID: c1},
				{StorageID: s1, CompatID: c2},
				{StorageID: sNull, CompatID: c3},
			},
			want: object.ErrInvalidLookupArgument,
		},
		{
			name: "constant-conflict-before-null-id",
			pairs: []Pair{
				{StorageID: consts[0].StorageID, CompatID: c2},
				{StorageID: sNull, CompatID: c3},
			},
			want: object.ErrInvalidLookupArgument,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidatePairs(object.SHA1, object.SHA256, tc.pairs, "idx"); !errors.Is(err, tc.want) {
				t.Fatalf("ValidatePairs = %v, want %v", err, tc.want)
			}
			if _, err := NewMemoryTable(object.SHA1, "mem", tc.pairs...); !errors.Is(err, tc.want) {
				t.Fatalf("NewMemoryTable = %v, want %v", err, tc.want)
			}
			tbl, err := NewMemoryTable(object.SHA1, "mem")
			if err != nil {
				t.Fatal(err)
			}
			if err := tbl.PutPairs(ctx, tc.pairs...); !errors.Is(err, tc.want) {
				t.Fatalf("MemoryTable.PutPairs = %v, want %v", err, tc.want)
			}
			if err := tbl.ReplaceAll(ctx, tc.pairs...); !errors.Is(err, tc.want) {
				t.Fatalf("MemoryTable.ReplaceAll = %v, want %v", err, tc.want)
			}
		})
	}
}
