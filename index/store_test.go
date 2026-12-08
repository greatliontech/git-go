package index

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

type stubReader struct {
	format    object.Format
	waitBound time.Duration
}

func (s *stubReader) Format() object.Format    { return s.format }
func (s *stubReader) WaitBound() time.Duration { return s.waitBound }
func (s *stubReader) ReadIndex(context.Context) (Snapshot, error) {
	return Snapshot{Index: New(s.format), Present: true}, nil
}

type stubDecorator struct {
	inner Reader
}

func (d *stubDecorator) Format() object.Format { return d.inner.Format() }
func (d *stubDecorator) ReadIndex(ctx context.Context) (Snapshot, error) {
	return d.inner.ReadIndex(ctx)
}
func (d *stubDecorator) UnwrapIndexStore() Reader { return d.inner }

func TestSnapshotEqualValueUnwrapAndRootIDs(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	subID := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")

	// Absence vs present-empty state must not agree (REQ-index-replace-evidence).
	absent := Snapshot{Index: New(object.SHA1), Present: false}
	presentEmpty := Snapshot{Index: New(object.SHA1), Present: true}
	if SnapshotEqualValue(absent, presentEmpty) {
		t.Fatalf("expected absent and present-empty snapshots to differ")
	}
	if !SnapshotEqualValue(absent, Snapshot{Present: false}) {
		t.Fatalf("expected two absent empty snapshots to agree")
	}
	if !SnapshotEqualValue(presentEmpty, Snapshot{Present: true}) {
		t.Fatalf("expected two present empty snapshots to agree")
	}

	// Store unwrapping (UnwrapAs / UnwrapStore).
	base := &stubReader{format: object.SHA1, waitBound: 75 * time.Millisecond}
	wrapped := &stubDecorator{inner: base}
	if UnwrapStore(wrapped) != base || UnwrapStore(base) != nil || UnwrapStore(nil) != nil {
		t.Fatalf("UnwrapStore failed")
	}
	gotBase, ok := UnwrapAs[*stubReader](wrapped)
	if !ok || gotBase != base {
		t.Fatalf("UnwrapAs[*stubReader] = (%v, %v)", gotBase, ok)
	}
	wb, ok := UnwrapAs[WaitBounder](wrapped)
	if !ok || wb.WaitBound() != 75*time.Millisecond {
		t.Fatalf("UnwrapAs[WaitBounder] = (%v, %v)", wb, ok)
	}
	if _, ok := UnwrapAs[WaitBounder](nil); ok {
		t.Fatalf("UnwrapAs[WaitBounder](nil) = true, want false")
	}

	// RootIDs includes non-gitlink, non-ITA entries and deduplicates.
	idx := New(object.SHA1)
	_ = idx.Set(Entry{Path: "b.txt", Mode: object.ModeRegular, ID: id2, Stage: StageMerged})
	_ = idx.Set(Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged})
	_ = idx.Set(Entry{Path: "dup.txt", Mode: object.ModeExecutable, ID: id1, Stage: StageMerged})
	_ = idx.Set(Entry{Path: "sub", Mode: object.ModeGitlink, ID: subID, Stage: StageMerged})
	_ = idx.Set(Entry{Path: "ita.txt", Mode: object.ModeRegular, ID: id2, Stage: StageMerged, Flags: Flags{IntentToAdd: true}})

	roots := idx.RootIDs()
	if !slices.Equal(roots, []object.ID{id1, id2}) {
		t.Fatalf("RootIDs() = %v, want [%v, %v]", roots, id1, id2)
	}
}

func TestNewReader(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-snapshot",
		"REQ-revision-index-path",
	)

	ctx := context.Background()
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. Nil *Index yields FormatUnset and Snapshot{Present: false}, while still
	// enforcing nil-context panic and context cancellation.
	nilReader := NewReader(nil)
	if got := nilReader.Format(); got != object.FormatUnset {
		t.Fatalf("NewReader(nil).Format() = %v, want FormatUnset", got)
	}
	nilSnap, err := nilReader.ReadIndex(ctx)
	if err != nil || nilSnap.Present || nilSnap.Index != nil {
		t.Fatalf("NewReader(nil).ReadIndex = (%+v, %v), want absent nil snapshot", nilSnap, err)
	}
	if _, err := nilReader.ReadIndex(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewReader(nil).ReadIndex(canceled) = %v, want context.Canceled", err)
	}
	panickedNil := false
	func() {
		defer func() {
			if recover() != nil {
				panickedNil = true
			}
		}()
		//nolint:staticcheck // Deliberate nil-context panic verification.
		_, _ = nilReader.ReadIndex(nil)
	}()
	if !panickedNil {
		t.Fatal("expected panic on nil context in NewReader(nil).ReadIndex")
	}

	// 2. Non-nil SHA1 and SHA256 indexes preserve Format(), Present=true, and
	// defensive clone isolation both on construction and on each ReadIndex call.
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		idA := mustID(t, format, repeatHex(format, 'a'))
		idB := mustID(t, format, repeatHex(format, 'b'))
		idC := mustID(t, format, repeatHex(format, 'c'))

		src := New(format)
		if err := src.Set(Entry{Path: "a.txt", Mode: object.ModeRegular, ID: idA, Stage: StageMerged}); err != nil {
			t.Fatalf("Set(a.txt): %v", err)
		}

		r := NewReader(src)
		if r.Format() != format {
			t.Fatalf("NewReader(%v).Format() = %v, want %v", format, r.Format(), format)
		}

		// Mutating caller's index after NewReader must not affect reader snapshots.
		if err := src.Set(Entry{Path: "b.txt", Mode: object.ModeRegular, ID: idB, Stage: StageMerged}); err != nil {
			t.Fatalf("Set(b.txt): %v", err)
		}
		snap1, err := r.ReadIndex(ctx)
		if err != nil || !snap1.Present || snap1.Index == nil || snap1.Index.Format() != format || snap1.Index.EntryCount() != 1 {
			t.Fatalf("ReadIndex(%v) snap1 = (%+v, %v)", format, snap1, err)
		}

		// Mutating returned snapshot must not affect subsequent ReadIndex calls.
		if err := snap1.Index.Set(Entry{Path: "c.txt", Mode: object.ModeRegular, ID: idC, Stage: StageMerged}); err != nil {
			t.Fatalf("Set(c.txt): %v", err)
		}
		snap2, err := r.ReadIndex(ctx)
		if err != nil || !snap2.Present || snap2.Index == nil || snap2.Index.EntryCount() != 1 {
			t.Fatalf("ReadIndex(%v) snap2 = (%+v, %v)", format, snap2, err)
		}

		if _, err := r.ReadIndex(cancelCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("ReadIndex(%v, canceled) = %v, want context.Canceled", format, err)
		}
	}
}

func repeatHex(format object.Format, b byte) string {
	buf := make([]byte, format.HexSize())
	for i := range buf {
		buf[i] = b
	}
	return string(buf)
}

func TestWrapValidatorWrapReaderValidatorAndValidatorOf(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	id1 := mustID(t, object.SHA256, repeatHex(object.SHA256, '1'))
	rejectGit := EntryValidatorFunc(func(path string, _ object.Mode, stage Stage) error {
		if path == ".git" {
			return &InvalidEntryError{Path: path, Stage: stage, Reason: "reserved .git"}
		}
		return nil
	})
	rejectSymlink := EntryValidatorFunc(func(path string, mode object.Mode, stage Stage) error {
		if mode == object.ModeSymlink {
			return &InvalidEntryError{Path: path, Stage: stage, Reason: "symlinks forbidden"}
		}
		return nil
	})

	backing := newMockSparseBackingStore(object.SHA256, Snapshot{Index: New(object.SHA256), Present: false}, 50*time.Millisecond)
	var nilVF EntryValidatorFunc
	if got := WrapValidator(backing, nil); got != backing {
		t.Fatal("WrapValidator(backing, nil) must return backing unchanged")
	}
	if got := WrapValidator(backing, nilVF); got != backing {
		t.Fatal("WrapValidator(backing, nil EntryValidatorFunc) must return backing unchanged")
	}

	wrapped1 := WrapValidator(backing, rejectGit)
	wrapped2 := WrapValidator(wrapped1, rejectSymlink)
	if ValidatorOf(wrapped2) == nil {
		t.Fatal("expected non-nil ValidatorOf(wrapped2)")
	}
	if wb, ok := UnwrapAs[WaitBounder](wrapped2); !ok || wb.WaitBound() != 50*time.Millisecond {
		t.Fatalf("expected WaitBounder preserved via UnwrapAs, got (%v, %v)", wb, ok)
	}
	if fmtCap, ok := UnwrapAs[interface {
		object.Formatter
		CustomTag() string
	}](wrapped2); !ok || fmtCap.CustomTag() != "backing-v1" || fmtCap.Format() != object.SHA256 {
		t.Fatalf("expected read-only capability embedding object.Formatter to unwrap through WrapValidator, got (%v, %v)", fmtCap, ok)
	}
	if _, ok := UnwrapAs[*mockSparseBackingStore](wrapped2); ok {
		t.Fatal("UnwrapAs[*mockSparseBackingStore] must be blocked behind WrapValidator")
	}
	if gotRep, ok := UnwrapAs[Replacer](wrapped2); !ok || gotRep != wrapped2 {
		t.Fatalf("UnwrapAs[Replacer](wrapped2) = (%v, %v), want outer validated store", gotRep, ok)
	}
	roValidated := WrapReaderValidator(&stubDecorator{inner: backing}, rejectGit)
	if _, ok := UnwrapAs[Replacer](roValidated); ok {
		t.Fatal("UnwrapAs[Replacer] must not bypass WrapReaderValidator")
	}
	if _, ok := UnwrapAs[Locker](roValidated); ok {
		t.Fatal("UnwrapAs[Locker] must not bypass WrapReaderValidator")
	}
	// Verify a read-only outer decorator over wrapped2 blocks unvalidated sub-interface unwrap past WrapValidator:
	roOverValidated := &stubDecorator{inner: wrapped2}
	if _, ok := UnwrapAs[interface {
		ReplaceIndex(context.Context, Snapshot, *Index) (Snapshot, error)
		ExtraMarker()
	}](roOverValidated); ok {
		t.Fatal("UnwrapAs of sub-interface carrying ReplaceIndex must be blocked behind WrapValidator")
	}

	// ReplaceIndex enforces both outer and inner validators on entries and resolve-undo.
	badGitIdx := New(object.SHA256)
	_ = badGitIdx.Set(Entry{Path: ".git", Mode: object.ModeRegular, ID: id1, Stage: StageMerged})
	snap0, err := wrapped2.ReadIndex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped2.ReplaceIndex(ctx, snap0, badGitIdx); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("ReplaceIndex(badGitIdx) = %v, want ErrInvalidEntry", err)
	}

	badSymReuc := New(object.SHA256)
	_ = badSymReuc.SetResolveUndo([]ResolveUndoEntry{{
		Path:   "link.txt",
		Stages: [3]ResolveUndoStage{{Mode: object.ModeSymlink, ID: id1}},
	}})
	if _, err := wrapped2.ReplaceIndex(ctx, snap0, badSymReuc); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("ReplaceIndex(badSymReuc) = %v, want ErrInvalidEntry", err)
	}

	// Lease.Commit also enforces composed validator and binds validator onto returned snapshot.
	lease, err := wrapped2.LockIndex(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lease.Commit(ctx, badGitIdx); !errors.Is(err, ErrInvalidEntry) {
		_ = lease.Rollback()
		t.Fatalf("Lease.Commit(badGitIdx) = %v, want ErrInvalidEntry", err)
	}
	goodIdx := New(object.SHA256)
	_ = goodIdx.Set(Entry{Path: "ok.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged})
	committedSnap, err := lease.Commit(ctx, goodIdx)
	if err != nil {
		t.Fatalf("Lease.Commit(goodIdx) failed: %v", err)
	}
	if err := committedSnap.Index.Set(Entry{Path: ".git", Mode: object.ModeRegular, ID: id1, Stage: StageMerged}); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("mutating snapshot returned by Lease.Commit must enforce bound validator, got %v", err)
	}

	// WrapReaderValidator over a read-only Reader binds validator onto snapshots and reports ValidatorOf.
	roBase := &stubReader{format: object.SHA256, waitBound: 25 * time.Millisecond}
	roWrapped := WrapReaderValidator(roBase, rejectGit)
	if ValidatorOf(roWrapped) == nil {
		t.Fatal("expected non-nil ValidatorOf(roWrapped)")
	}
	roSnap, err := roWrapped.ReadIndex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := roSnap.Index.Set(Entry{Path: ".git", Mode: object.ModeRegular, ID: id1, Stage: StageMerged}); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("mutating snapshot returned by WrapReaderValidator must enforce bound validator, got %v", err)
	}

	// NewReader(idx) exposes idx.Validator() via ValidatorOf, and stacking 30 WrapValidator layers
	// invokes each validator at most once per entry (never exponential O(2^k) duplication!).
	idxWithV := New(object.SHA256)
	idxWithV.SetValidator(rejectGit)
	if ValidatorOf(NewReader(idxWithV)) == nil {
		t.Fatal("expected ValidatorOf(NewReader(idxWithV)) != nil")
	}

	const numLayers = 30
	counts := make([]int, numLayers)
	var stacked Store = newMockSparseBackingStore(object.SHA256, Snapshot{Index: New(object.SHA256), Present: false}, 10*time.Millisecond)
	for i := range numLayers {
		layer := i
		stacked = WrapValidator(stacked, EntryValidatorFunc(func(_ string, _ object.Mode, _ Stage) error {
			counts[layer]++
			return nil
		}))
	}
	composed := ValidatorOf(stacked)
	if err := composed.ValidateEntry("a.txt", object.ModeRegular, StageMerged); err != nil {
		t.Fatal(err)
	}
	for i, c := range counts {
		if c != 1 {
			t.Fatalf("ValidatorOf layer %d invoked %d times, want 1", i, c)
		}
	}

	clear(counts)
	baseSnap, err := stacked.ReadIndex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	nextIdx := New(object.SHA256)
	_ = nextIdx.Set(Entry{Path: "one.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged})
	afterSnap, err := stacked.ReplaceIndex(ctx, baseSnap, nextIdx)
	if err != nil {
		t.Fatalf("30-layer ReplaceIndex failed: %v", err)
	}
	for i, c := range counts {
		if c != 1 {
			t.Fatalf("ReplaceIndex layer %d invoked %d times, want 1", i, c)
		}
	}

	clear(counts)
	if err := afterSnap.Index.Set(Entry{Path: "two.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged}); err != nil {
		t.Fatal(err)
	}
	for i, c := range counts {
		if c != 1 {
			t.Fatalf("snapshot bound validator layer %d invoked %d times, want 1", i, c)
		}
	}
}
