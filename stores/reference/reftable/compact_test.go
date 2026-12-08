package refreftable

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reftable"
)

func TestSelectAutoCompactionCompactRecheckOpenReadersCleanUnlistedAndVerify(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	stackDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var busyUnlinks atomic.Bool
	store, err := Open(ctx, stackDir, object.SHA1, Options{})
	if err != nil {
		t.Fatal(err)
	}
	store.shared.unlinkTable = func(path string) error {
		if busyUnlinks.Load() {
			return reftable.ErrOpenReaderBusy
		}
		return os.Remove(path)
	}

	// Invalid auto-compaction factor fails with ErrInvalidCompactionFactor ahead of cancellation (REQ-reftable-auto-ending).
	if _, err := store.SelectAutoCompaction(canceledCtx, -1); !errors.Is(err, reftable.ErrInvalidCompactionFactor) {
		t.Fatalf("SelectAutoCompaction(-1) = %v, want ErrInvalidCompactionFactor", err)
	}
	if _, err := store.SelectAutoCompaction(canceledCtx, 256); !errors.Is(err, reftable.ErrInvalidCompactionFactor) {
		t.Fatalf("SelectAutoCompaction(256) = %v, want ErrInvalidCompactionFactor", err)
	}

	c1, _ := object.ParseID(object.SHA1, strings.Repeat("1", 40))
	c2, _ := object.ParseID(object.SHA1, strings.Repeat("2", 40))
	c3, _ := object.ParseID(object.SHA1, strings.Repeat("3", 40))

	// Table 0: refs/heads/a = c1, refs/heads/keep = c1
	// Table 1: delete refs/heads/a
	// Table 2: refs/heads/b = c2
	if err := reference.Apply(ctx, store,
		reference.Update{Name: reference.MustNewName("refs/heads/a"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
		reference.Update{Name: reference.MustNewName("refs/heads/keep"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
	); err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, store,
		reference.Update{Name: reference.MustNewName("refs/heads/a"), Old: reference.ExpectID(c1), New: reference.Delete()},
	); err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, store,
		reference.Update{Name: reference.MustNewName("refs/heads/b"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)},
	); err != nil {
		t.Fatal(err)
	}

	sel, err := store.SelectAutoCompaction(ctx, 2)
	if err != nil || len(sel.Observations) != 3 {
		t.Fatalf("SelectAutoCompaction = %+v, err=%v", sel, err)
	}

	// Sub-range compaction [1, 3) with ReleaseListLockDuringWrite + concurrent external append of Table 3,
	// AND simulated open-reader sharing prevention (REQ-reftable-compact-tombstone, REQ-reftable-compact-recheck, REQ-reftable-compact-open-readers)!
	busyUnlinks.Store(true)
	compOpts := reftable.CompactOptions{
		Start:                      1,
		End:                        3,
		ReleaseListLockDuringWrite: true,
	}
	store.shared.beforeRecheckAcquire = func() {
		// Simulate a concurrent native writer appending table 4 while tables.list.lock was released!
		rawList, _ := os.ReadFile(filepath.Join(stackDir, "tables.list"))
		cur, _ := reftable.ParseTablesList(rawList)
		appBytes, _ := reftable.WriteTable(object.SHA1, 4, 4, []reftable.RefRecord{{
			Name:        "refs/heads/concurrent",
			UpdateIndex: 4,
			Type:        reftable.RefTypeDirect,
			ID:          c3,
		}}, nil, reftable.WriterOptions{})
		appName := reftable.FormatTableName(4, 4, 0xabcdef01)
		_ = os.WriteFile(filepath.Join(stackDir, appName), appBytes, 0o644)
		cur = append(cur, appName)
		curListBytes, _ := reftable.FormatTablesList(cur)
		_ = os.WriteFile(filepath.Join(stackDir, "tables.list"), curListBytes, 0o644)
	}
	defer func() { store.shared.beforeRecheckAcquire = nil }()
	cRes, err := store.Compact(ctx, compOpts)
	if err != nil {
		t.Fatalf("Compact [1,3) with concurrent append & busy reader: %v", err)
	}
	if !cRes.Published || len(cRes.OutputTables) != 3 {
		t.Fatalf("unexpected CompactResult: %+v", cRes)
	}
	for _, r := range cRes.Retirements {
		if r.Status != reftable.RetirementRetained {
			t.Fatalf("expected reftable.RetirementRetained under busy reader, got %+v", r)
		}
	}

	// Because Start=1 > 0, the tombstone for refs/heads/a MUST have been retained so Table 0's c1 stays hidden!
	if _, err := store.Lookup(ctx, reference.MustNewName("refs/heads/a")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("refs/heads/a resurfaced after [1,3) compaction: err=%v", err)
	}
	if v, err := store.Lookup(ctx, reference.MustNewName("refs/heads/concurrent")); err != nil || v.TargetID() != c3 {
		t.Fatalf("concurrent table lost across recheck compaction: v=%v err=%v", v, err)
	}

	// Stage two extra unlisted tables: one protected by .lock, one with MaxUpdateIndex > stackMaxIdx.
	protectedName := cRes.InputTables[0]
	protectedLock := filepath.Join(stackDir, protectedName+".lock")
	if err := os.WriteFile(protectedLock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	futureBytes, err := reftable.WriteTable(object.SHA1, 99, 99, []reftable.RefRecord{{
		Name:        "refs/heads/future",
		UpdateIndex: 99,
		Type:        reftable.RefTypeDirect,
		ID:          c1,
	}}, nil, reftable.WriterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	futureName := reftable.FormatTableName(99, 99, 0x99999999)
	if err := os.WriteFile(filepath.Join(stackDir, futureName), futureBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	busyUnlinks.Store(false)
	cleanRes, err := store.CleanUnlisted(ctx, reftable.CleanupOptions{})
	if err != nil {
		t.Fatalf("CleanUnlisted: %v", err)
	}
	if len(cleanRes.Removed) != 1 || filepath.Base(cleanRes.Removed[0]) != cRes.InputTables[1] {
		t.Fatalf("CleanUnlisted Removed = %v, want [%s]", cleanRes.Removed, cRes.InputTables[1])
	}
	if len(cleanRes.Retained) != 2 {
		t.Fatalf("CleanUnlisted Retained = %v, want protected + future tables", cleanRes.Retained)
	}
	_ = os.Remove(protectedLock)
	_ = os.Remove(filepath.Join(stackDir, futureName))
	if _, err := store.CleanUnlisted(ctx, reftable.CleanupOptions{}); err != nil {
		t.Fatal(err)
	}

	// Empty-survival compaction: delete all remaining refs and compact [0, len) -> EmptyReplacement=true!
	if err := reference.Apply(ctx, store,
		reference.Update{Name: reference.MustNewName("refs/heads/keep"), Old: reference.ExpectAny(), New: reference.Delete()},
		reference.Update{Name: reference.MustNewName("refs/heads/b"), Old: reference.ExpectAny(), New: reference.Delete()},
		reference.Update{Name: reference.MustNewName("refs/heads/concurrent"), Old: reference.ExpectAny(), New: reference.Delete()},
	); err != nil {
		t.Fatal(err)
	}
	emptyComp, err := store.Compact(ctx, reftable.CompactOptions{})
	if err != nil {
		t.Fatalf("empty-survival Compact: %v", err)
	}
	if !emptyComp.EmptyReplacement || len(emptyComp.OutputTables) != 0 {
		t.Fatalf("expected EmptyReplacement with 0 output tables, got %+v", emptyComp)
	}
}

func TestCompactCompanionPIDAccompaniesTableLocks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stackDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}

	opts := DefaultOptions()
	opts.CompactionFactor = 0
	opts.CompanionPID = 6789
	s, err := Open(ctx, stackDir, object.SHA1, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var id1, id2 object.ID
	id1, _ = object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ = object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	if err := reference.Apply(ctx, s,
		reference.Update{Name: reference.MustNewName("refs/heads/a"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)},
		reference.Update{Name: reference.MustNewName("refs/heads/c"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)},
	); err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, s, reference.Update{
		Name: reference.MustNewName("refs/heads/b"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(id2),
	}); err != nil {
		t.Fatal(err)
	}

	var observedTablePIDFiles int
	s.shared.beforeRecheckAcquire = func() {
		entries, rErr := os.ReadDir(stackDir)
		if rErr != nil {
			return
		}
		for _, de := range entries {
			if strings.HasSuffix(de.Name(), ".ref~pid.lock") {
				raw, err := os.ReadFile(filepath.Join(stackDir, de.Name()))
				if err == nil && string(raw) == "pid 6789\n" {
					observedTablePIDFiles++
				}
			}
		}
	}
	if _, err := s.Compact(ctx, reftable.CompactOptions{ReleaseListLockDuringWrite: true}); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if observedTablePIDFiles != 2 {
		t.Fatalf("observed %d per-table .ref~pid.lock files during Compact, want 2", observedTablePIDFiles)
	}
	entries, err := os.ReadDir(stackDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range entries {
		if strings.HasSuffix(de.Name(), "~pid.lock") {
			t.Fatalf("companion ~pid.lock left behind after Compact: %s", de.Name())
		}
	}
}
