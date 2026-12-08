package idxmem

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func testMemEntryValidator() index.EntryValidator {
	return index.EntryValidatorFunc(func(path string, mode object.Mode, _ index.Stage) error {
		for seg := range strings.SplitSeq(path, "/") {
			if strings.EqualFold(seg, ".git") {
				return errors.New("disallowed .git path segment")
			}
		}
		if strings.EqualFold(path, ".gitmodules") && mode == object.ModeSymlink {
			return errors.New("disallowed symlink .gitmodules")
		}
		return nil
	})
}

type testObjectReader map[object.ID]object.Object

func (r testObjectReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := r[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func mustTestID(t testing.TB, hexStr string) object.ID {
	t.Helper()
	id, err := object.ParseID(object.SHA1, hexStr)
	if err != nil {
		t.Fatalf("ParseID(%q): %v", hexStr, err)
	}
	return id
}

func TestMemStoreOptimisticAndExclusiveReplacement(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-snapshot",
		"REQ-index-replace",
		"REQ-index-replace-exclusive",
		"REQ-index-replace-optimistic",
		"REQ-index-replace-evidence",
		"REQ-index-read-no-write",
		"REQ-index-outcomes",
		"REQ-index-truthful",
		"REQ-index-kinds",
		"REQ-index-cancel",
		"REQ-index-live",
	)

	ctx := context.Background()
	id1 := mustTestID(t, "1111111111111111111111111111111111111111")
	id2 := mustTestID(t, "2222222222222222222222222222222222222222")

	store, storeErr := New(object.SHA1, Options{})
	if storeErr != nil {
		t.Fatalf("New: %v", storeErr)
	}
	if store.Format() != object.SHA1 {
		t.Fatalf("Format() = %v", store.Format())
	}

	// 1. Initial absent snapshot vs present empty snapshot (REQ-index-replace-evidence).
	snap0, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex initial: %v", err)
	}
	if snap0.Present || snap0.Index.EntryCount() != 0 {
		t.Fatalf("expected initial absent empty snapshot, got Present=%v count=%d", snap0.Present, snap0.Index.EntryCount())
	}

	// Forged Present=true snapshot must fail optimistic replacement when store is absent.
	forgedPresent := index.Snapshot{Index: index.New(object.SHA1), Present: true}
	if _, err := store.ReplaceIndex(ctx, forgedPresent, index.New(object.SHA1)); !errors.Is(err, index.ErrReplaced) {
		t.Fatalf("expected ErrReplaced when base.Present=true against absent store, got %v", err)
	}

	// 2. Replace from absent to present empty index (zero Now leaves HasMTime false; explicit Now populates MTime).
	if def := DefaultOptions(); def.Now != nil || def.Present || def.WaitBound != 0 {
		t.Fatalf("DefaultOptions() = %+v", def)
	}
	snapEmpty, err := store.ReplaceIndex(ctx, snap0, index.New(object.SHA1))
	if err != nil {
		t.Fatalf("ReplaceIndex(empty): %v", err)
	}
	if !snapEmpty.Present || snapEmpty.HasMTime || snapEmpty.MTimeSec != 0 || snapEmpty.MTimeNsec != 0 {
		t.Fatalf("expected Present=true and HasMTime=false with nil Now, got %+v", snapEmpty)
	}
	fixedInstant := time.Unix(1700000123, 456789000).UTC()
	clockStore, storeErr2 := New(object.SHA1, Options{
		Now: func() time.Time { return fixedInstant },
	})
	if storeErr2 != nil {
		t.Fatalf("New: %v", storeErr2)
	}
	clockInit, _ := clockStore.ReadIndex(ctx)
	if clockInit.Present || clockInit.HasMTime {
		t.Fatalf("absent clockStore initial snapshot = %+v, want Present=false HasMTime=false", clockInit)
	}
	clockSnap, err := clockStore.ReplaceIndex(ctx, clockInit, index.New(object.SHA1))
	if err != nil {
		t.Fatalf("clockStore.ReplaceIndex: %v", err)
	}
	if !clockSnap.Present || !clockSnap.HasMTime || clockSnap.MTimeSec != 1700000123 || clockSnap.MTimeNsec != 456789000 {
		t.Fatalf("clockStore committed snapshot = %+v, want MTime 1700000123.456789000", clockSnap)
	}
	presentClockStore, storeErr3 := New(object.SHA1, Options{
		Initial: index.New(object.SHA1),
		Present: true,
		Now:     func() time.Time { return fixedInstant },
	})
	if storeErr3 != nil {
		t.Fatalf("New: %v", storeErr3)
	}
	presentInitSnap, err := presentClockStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("presentClockStore.ReadIndex: %v", err)
	}
	if !presentInitSnap.Present || !presentInitSnap.HasMTime || presentInitSnap.MTimeSec != 1700000123 || presentInitSnap.MTimeNsec != 456789000 {
		t.Fatalf("presentClockStore initial snapshot = %+v, want Present=true MTime 1700000123.456789000", presentInitSnap)
	}

	// Re-using old absent snap0 now fails with ErrReplaced.
	if _, err := store.ReplaceIndex(ctx, snap0, index.New(object.SHA1)); !errors.Is(err, index.ErrReplaced) {
		t.Fatalf("expected ErrReplaced for stale absent snapshot, got %v", err)
	}

	// 3. Replace with populated entry, then verify stat/REUC value agreement checks.
	next := snapEmpty.Index.Clone()
	_, _ = next.SetStat(index.Entry{
		Path:  "a.txt",
		Mode:  object.ModeRegular,
		ID:    id1,
		Stage: index.StageMerged,
		Stat:  index.Stat{Size: 10, MTimeSec: 100},
	}, false)
	snap1, err := store.ReplaceIndex(ctx, snapEmpty, next)
	if err != nil {
		t.Fatalf("ReplaceIndex(a.txt): %v", err)
	}

	// Equivalent logical index with different version/extension metadata still satisfies EqualValue.
	equivBase := snap1
	equivBase.Index = snap1.Index.Clone()
	equivBase.Index.SetVersion(4)

	next2 := snap1.Index.Clone()
	_, _ = next2.SetStat(index.Entry{
		Path:  "a.txt",
		Mode:  object.ModeRegular,
		ID:    id2,
		Stage: index.StageMerged,
		Stat:  index.Stat{Size: 20, MTimeSec: 200},
	}, false)
	snap2, err := store.ReplaceIndex(ctx, equivBase, next2)
	if err != nil {
		t.Fatalf("ReplaceIndex with version-equivalent base: %v", err)
	}

	// Base with altered cached stat or REUC must be rejected by EqualValue (REQ-index-replace-optimistic).
	diffStatBase := snap2
	diffStatBase.Index = snap2.Index.Clone()
	_, _ = diffStatBase.Index.SetStat(index.Entry{
		Path:  "a.txt",
		Mode:  object.ModeRegular,
		ID:    id2,
		Stage: index.StageMerged,
		Stat:  index.Stat{Size: 999, MTimeSec: 200},
	}, false)
	if _, err := store.ReplaceIndex(ctx, diffStatBase, next2); !errors.Is(err, index.ErrReplaced) {
		t.Fatalf("expected ErrReplaced when cached Stat differs, got %v", err)
	}

	// 4. Cancelled context checked before storage access (REQ-index-cancel).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.ReadIndex(cancelledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from ReadIndex, got %v", err)
	}
	if _, err := store.ReplaceIndex(cancelledCtx, snap2, next2); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from ReplaceIndex, got %v", err)
	}
	if _, err := store.LockIndex(cancelledCtx, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from LockIndex, got %v", err)
	}

	// 5. Close rejects subsequent operations.
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := store.ReadIndex(ctx); !errors.Is(err, index.ErrStorageFailure) {
		t.Fatalf("expected ErrStorageFailure after Close, got %v", err)
	}
}

func TestMemStorePropertyRapid(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	id1 := mustTestID(t, "1111111111111111111111111111111111111111")
	id2 := mustTestID(t, "2222222222222222222222222222222222222222")

	rapid.Check(t, func(t *rapid.T) {
		store, storeErr4 := New(object.SHA1, Options{})
		if storeErr4 != nil {
			t.Fatalf("New: %v", storeErr4)
		}
		steps := rapid.IntRange(2, 10).Draw(t, "steps")
		for range steps {
			snap, err := store.ReadIndex(ctx)
			if err != nil {
				t.Fatalf("ReadIndex: %v", err)
			}
			path := rapid.SampledFrom([]string{"a.txt", "b.txt", "c/d.txt"}).Draw(t, "path")
			oid := rapid.SampledFrom([]object.ID{id1, id2}).Draw(t, "oid")
			next := snap.Index.Clone()
			_ = next.Set(index.Entry{
				Path:  path,
				Mode:  object.ModeRegular,
				ID:    oid,
				Stage: index.StageMerged,
			})
			after, err := store.ReplaceIndex(ctx, snap, next)
			if err != nil {
				t.Fatalf("ReplaceIndex: %v", err)
			}
			if !after.Present || !after.Index.EqualValue(next) {
				t.Fatalf("after mismatch")
			}
		}
	})
}

func TestMemStoreCandidateEntryAndResolveUndoValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	id1 := mustTestID(t, "1111111111111111111111111111111111111111")
	id2 := mustTestID(t, "2222222222222222222222222222222222222222")

	store, storeErr5 := New(object.SHA1, Options{
		Validator: testMemEntryValidator(),
	})
	if storeErr5 != nil {
		t.Fatalf("New: %v", storeErr5)
	}
	baseSnap, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex: %v", err)
	}

	// 1. Candidate index built without a validator holding a .git entry is rejected.
	badEntryIdx := index.New(object.SHA1)
	if err := badEntryIdx.Set(index.Entry{
		Path:  ".git/config",
		Mode:  object.ModeRegular,
		ID:    id1,
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatalf("unvalidated Set(.git/config): %v", err)
	}

	// 2. Candidate index built without a validator whose REUC carries a .git path is rejected.
	badREUCPathIdx := index.New(object.SHA1)
	if err := badREUCPathIdx.SetResolveUndo([]index.ResolveUndoEntry{{
		Path:   "sub/.git/HEAD",
		Stages: [3]index.ResolveUndoStage{{Mode: object.ModeRegular, ID: id1}},
	}}); err != nil {
		t.Fatalf("unvalidated SetResolveUndo(.git): %v", err)
	}

	// 3. Candidate index built without a validator whose REUC carries a symlink .gitmodules stage is rejected.
	badREUCSymlinkIdx := index.New(object.SHA1)
	if err := badREUCSymlinkIdx.SetResolveUndo([]index.ResolveUndoEntry{{
		Path: ".gitmodules",
		Stages: [3]index.ResolveUndoStage{
			{Mode: object.ModeRegular, ID: id1},
			{Mode: object.ModeSymlink, ID: id2},
		},
	}}); err != nil {
		t.Fatalf("unvalidated SetResolveUndo(.gitmodules symlink): %v", err)
	}

	// 4. Candidate sparse-directory entry violating store Validator (".git/") is rejected,
	// while a valid sparse-directory entry ("sparse/") round-trips on raw mem store and is rejected on write by WrapSparse.
	badSparseDirIdx, err := index.NewFromOrderedEntries(object.SHA1, 2, []index.Entry{{
		Path:  ".git/",
		Mode:  object.ModeDir,
		ID:    id1,
		Stage: index.StageMerged,
		Flags: index.Flags{SkipWorktree: true},
	}}, true, nil)
	if err != nil {
		t.Fatalf("NewFromOrderedEntries(.git/): %v", err)
	}

	for _, tc := range []struct {
		name string
		cand *index.Index
	}{
		{name: "entry with .git path", cand: badEntryIdx},
		{name: "REUC with .git path", cand: badREUCPathIdx},
		{name: "REUC with .gitmodules symlink stage", cand: badREUCSymlinkIdx},
		{name: "sparse-dir entry with .git/ path", cand: badSparseDirIdx},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.ReplaceIndex(ctx, baseSnap, tc.cand); !errors.Is(err, index.ErrInvalidEntry) {
				t.Fatalf("ReplaceIndex: got %v, want ErrInvalidEntry", err)
			}
			lease, err := store.LockIndex(ctx, 0)
			if err != nil {
				t.Fatalf("LockIndex: %v", err)
			}
			if _, err := lease.Commit(ctx, tc.cand); !errors.Is(err, index.ErrInvalidEntry) {
				_ = lease.Rollback()
				t.Fatalf("Lease.Commit: got %v, want ErrInvalidEntry", err)
			}
			if err := lease.Rollback(); err != nil {
				t.Fatalf("Lease.Rollback: %v", err)
			}
		})
	}

	childBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("child\n")))
	if err != nil {
		t.Fatalf("NewBlob(child.txt): %v", err)
	}
	sparseChildEntry, err := object.NewEntry("child.txt", object.ModeRegular, childBlob)
	if err != nil {
		t.Fatalf("NewEntry(child.txt): %v", err)
	}
	sparseSubtree, err := object.NewTree(ctx, object.SHA1, []object.Entry{sparseChildEntry})
	if err != nil {
		t.Fatalf("NewTree(sparse): %v", err)
	}
	sparseIdx, err := index.NewFromOrderedEntries(object.SHA1, 2, []index.Entry{{
		Path:  "sparse/",
		Mode:  object.ModeDir,
		ID:    sparseSubtree.ID(),
		Stage: index.StageMerged,
		Flags: index.Flags{SkipWorktree: true},
	}}, true, nil)
	if err != nil {
		t.Fatalf("NewFromOrderedEntries(sparse/): %v", err)
	}
	sparseStore, storeErr6 := New(object.SHA1, Options{})
	if storeErr6 != nil {
		t.Fatalf("New: %v", storeErr6)
	}
	sparseInit, _ := sparseStore.ReadIndex(ctx)
	sparseCommitted, err := sparseStore.ReplaceIndex(ctx, sparseInit, sparseIdx)
	if err != nil {
		t.Fatalf("ReplaceIndex(sparse/): %v", err)
	}
	if !sparseCommitted.Index.HasSparseDirs() || sparseCommitted.Index.EntryCount() != 1 {
		t.Fatalf("expected sparse-directory entry preserved on mem store, got HasSparseDirs=%v count=%d",
			sparseCommitted.Index.HasSparseDirs(), sparseCommitted.Index.EntryCount())
	}
	wrappedSparse := index.WrapSparse(sparseStore, testObjectReader{
		sparseSubtree.ID(): sparseSubtree,
		childBlob.ID():     childBlob,
	})
	expandedSnap, err := wrappedSparse.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("WrapSparse.ReadIndex: %v", err)
	}
	if expandedSnap.Index.HasSparseDirs() || expandedSnap.Index.EntryCount() != 1 || expandedSnap.Index.Entries()[0].Path != "sparse/child.txt" {
		t.Fatalf("WrapSparse.ReadIndex = (HasSparseDirs=%v, entries=%+v), want expanded sparse/child.txt",
			expandedSnap.Index.HasSparseDirs(), expandedSnap.Index.Entries())
	}
	if _, err := wrappedSparse.ReplaceIndex(ctx, expandedSnap, sparseIdx); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("WrapSparse.ReplaceIndex(unexpanded sparseIdx) = %v, want ErrInvalidEntry", err)
	}
	wrappedLease, err := wrappedSparse.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("WrapSparse.LockIndex: %v", err)
	}
	if _, err := wrappedLease.Commit(ctx, sparseIdx); !errors.Is(err, index.ErrInvalidEntry) {
		_ = wrappedLease.Rollback()
		t.Fatalf("WrapSparse.Lease.Commit(unexpanded sparseIdx) = %v, want ErrInvalidEntry", err)
	}
	_ = wrappedLease.Rollback()

	// Generic error from a custom validator is normalized to ErrInvalidEntry via ValidateEntry / ValidateResolveUndoEntry.
	customStore, storeErr7 := New(object.SHA1, Options{
		Validator: index.EntryValidatorFunc(func(path string, _ object.Mode, _ index.Stage) error {
			if path == "blocked.txt" {
				return errors.New("custom rejection")
			}
			return nil
		}),
	})
	if storeErr7 != nil {
		t.Fatalf("New: %v", storeErr7)
	}
	customSnap, _ := customStore.ReadIndex(ctx)
	reucBlocked := index.New(object.SHA1)
	_ = reucBlocked.SetResolveUndo([]index.ResolveUndoEntry{{
		Path:   "blocked.txt",
		Stages: [3]index.ResolveUndoStage{{Mode: object.ModeRegular, ID: id1}},
	}})
	if _, err := customStore.ReplaceIndex(ctx, customSnap, reucBlocked); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected custom REUC validator error wrapped as ErrInvalidEntry, got %v", err)
	}

	// Clean candidate with regular 100644 .gitmodules in both Entries and REUC succeeds.
	cleanIdx := index.New(object.SHA1)
	_ = cleanIdx.Set(index.Entry{
		Path:  ".gitmodules",
		Mode:  object.ModeRegular,
		ID:    id1,
		Stage: index.StageMerged,
	})
	_ = cleanIdx.SetResolveUndo([]index.ResolveUndoEntry{{
		Path:   ".gitmodules",
		Stages: [3]index.ResolveUndoStage{{Mode: object.ModeRegular, ID: id2}},
	}})
	cleanSnap, err := store.ReplaceIndex(ctx, baseSnap, cleanIdx)
	if err != nil {
		t.Fatalf("expected cleanIdx to commit, got %v", err)
	}
	// Returned and subsequently read Snapshot.Index must carry the store's Validator!
	if err := cleanSnap.Index.Set(index.Entry{Path: ".git/config", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected committed Snapshot.Index to carry store Validator, got %v", err)
	}
	readAfterClean, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex after cleanIdx: %v", err)
	}
	if err := readAfterClean.Index.Set(index.Entry{Path: ".git/config", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected ReadIndex Snapshot.Index to carry store Validator, got %v", err)
	}

	// New with Initial index lacking a validator attaches Options.Validator to Initial snapshots.
	withInitial, storeErr8 := New(object.SHA1, Options{
		Initial:   index.New(object.SHA1),
		Present:   true,
		Validator: testMemEntryValidator(),
	})
	if storeErr8 != nil {
		t.Fatalf("New: %v", storeErr8)
	}
	initSnap, err := withInitial.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("withInitial.ReadIndex: %v", err)
	}
	if err := initSnap.Index.Set(index.Entry{Path: ".git/config", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected Initial Snapshot.Index to carry Options.Validator, got %v", err)
	}
}

func TestNewValidationAndNilContextPanics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Invalid format is rejected with *index.InvalidOptionError instead of silently falling back to SHA-1.
	var optErr *index.InvalidOptionError
	if _, err := New(object.FormatUnset, Options{}); !errors.As(err, &optErr) || optErr.Field != "Format" {
		t.Fatalf("New(FormatUnset) = %v, want *index.InvalidOptionError{Field: Format}", err)
	}
	if _, err := New(object.Format(99), Options{}); !errors.As(err, &optErr) || optErr.Field != "Format" {
		t.Fatalf("New(Format(99)) = %v, want *index.InvalidOptionError{Field: Format}", err)
	}

	// Negative WaitBound is rejected with *index.InvalidOptionError.
	if _, err := New(object.SHA1, Options{WaitBound: -time.Millisecond}); !errors.As(err, &optErr) || optErr.Field != "WaitBound" {
		t.Fatalf("New(negative WaitBound) = %v, want *index.InvalidOptionError{Field: WaitBound}", err)
	}

	// Mismatched Initial.Format() is rejected with *object.FormatMismatchError.
	var fmErr *object.FormatMismatchError
	if _, err := New(object.SHA1, Options{Initial: index.New(object.SHA256)}); !errors.As(err, &fmErr) || fmErr.Expected != object.SHA1 || fmErr.Actual != object.SHA256 {
		t.Fatalf("New(SHA1, Initial=SHA256) = %v, want *object.FormatMismatchError{SHA1, SHA256}", err)
	}

	// Pre-existing prohibited entry in Initial is rejected when Options.Validator is set,
	// and nil/zero *Store.Format() returns object.FormatUnset.
	var nilStore *Store
	var zeroStore Store
	if nilStore.Format() != object.FormatUnset || zeroStore.Format() != object.FormatUnset {
		t.Fatalf("nil/zero Store.Format() = (%v, %v), want FormatUnset", nilStore.Format(), zeroStore.Format())
	}
	unvalidatedInit := index.New(object.SHA1)
	_ = unvalidatedInit.Set(index.Entry{
		Path:  ".git/config",
		Mode:  object.ModeRegular,
		ID:    mustTestID(t, "1111111111111111111111111111111111111111"),
		Stage: index.StageMerged,
	})
	if _, err := New(object.SHA1, Options{Initial: unvalidatedInit, Validator: testMemEntryValidator()}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("New(Initial with .git/config + Validator) = %v, want ErrInvalidEntry", err)
	}

	store, err := New(object.SHA1, DefaultOptions())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	snap, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.LockIndex(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Rollback() }()

	// Nil context panics with "idxmem: " prefix on all context-taking operations.
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"ReadIndex", func() { _, _ = store.ReadIndex(nil) }},
		{"LockIndex", func() { _, _ = store.LockIndex(nil, 0) }},
		{"ReplaceIndex", func() { _, _ = store.ReplaceIndex(nil, snap, index.New(object.SHA1)) }},
		{"Lease.Commit", func() { _, _ = lease.Commit(nil, index.New(object.SHA1)) }},
	} {
		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("expected %s(nil) to panic", tc.name)
				}
				if msg, ok := r.(string); !ok || len(msg) < 8 || msg[:8] != "idxmem: " {
					t.Fatalf("%s(nil) panic = %#v, want idxmem: prefix", tc.name, r)
				}
			}()
			tc.fn()
		}()
	}
}

func TestMemStoreClosedUnwrapsErrClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := New(object.SHA1, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReadIndex(ctx); !errors.Is(err, index.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed ReadIndex = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if _, err := st.LockIndex(ctx, 0); !errors.Is(err, index.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed LockIndex = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
}
