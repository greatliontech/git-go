package reftable

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"pgregory.net/rapid"
)

func TestStackStoreCompactRecheckOpenReadersAndCleanUnlisted(t *testing.T) {
	ctx := context.Background()
	host := newMemStackHost("/mem/compact")
	host.busyOnUnlink = true
	store, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore: %v", err)
	}

	id1 := byteOID(object.SHA1, 0x11)
	id2 := byteOID(object.SHA1, 0x22)
	id3 := byteOID(object.SHA1, 0x33)
	aName := reference.MustNewName("refs/heads/a")
	bName := reference.MustNewName("refs/heads/b")
	cName := reference.MustNewName("refs/heads/c")

	for _, upd := range []reference.Update{
		{Name: aName, New: reference.SetDirect(id1)},
		{Name: bName, New: reference.SetDirect(id2)},
	} {
		if _, err := store.Update(ctx, reference.Batch{Updates: []reference.Update{upd}}); err != nil {
			t.Fatalf("seed Update: %v", err)
		}
	}

	sel, err := store.SelectAutoCompaction(ctx, 2)
	if err != nil {
		t.Fatalf("SelectAutoCompaction: %v", err)
	}
	if len(sel.Observations) != 2 {
		t.Fatalf("len(Observations) = %d, want 2", len(sel.Observations))
	}

	// Hold an open reader on table 0 so retirement defers it as RetirementRetained.
	listBytes, _, _ := host.ReadTablesList(ctx)
	initialNames, _ := ParseTablesList(listBytes)
	busyReader, err := host.OpenTableFile(ctx, initialNames[0])
	if err != nil {
		t.Fatalf("OpenTableFile(t0): %v", err)
	}

	// Concurrent append during ReleaseListLockDuringWrite window succeeds and preserves cName.
	writerHostStore := &StackStore{
		shared: &stackShared{
			host:        host,
			format:      object.SHA1,
			writerOpts:  DefaultWriterOptions(),
			lockTimeout: DefaultStackLockTimeout,
			coordCh:     make(chan struct{}, 1),
			cache:       &stackCache{},
		},
	}
	defer func() { _ = writerHostStore.Close() }()
	host.beforeRecheckFn = func() {
		if _, uErr := writerHostStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: cName, New: reference.SetDirect(id3)}},
		}); uErr != nil {
			t.Errorf("concurrent append during ReleaseListLockDuringWrite: %v", uErr)
		}
		_ = writerHostStore.Close()
	}

	compRes, err := store.Compact(ctx, CompactOptions{
		Start:                      0,
		End:                        2,
		ReleaseListLockDuringWrite: true,
	})
	host.beforeRecheckFn = nil
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !compRes.Published || len(compRes.OutputTables) != 2 {
		t.Fatalf("unexpected CompactResult: %+v", compRes)
	}
	if compRes.Retirements[0].Status != RetirementRetained || compRes.Retirements[1].Status != RetirementRemoved {
		t.Fatalf("unexpected Retirements: %+v", compRes.Retirements)
	}

	for _, check := range []struct {
		name reference.Name
		want object.ID
	}{
		{aName, id1},
		{bName, id2},
		{cName, id3},
	} {
		got, lErr := store.Lookup(ctx, check.name)
		if lErr != nil || got.TargetID() != check.want {
			t.Fatalf("Lookup(%s) = (%v, %v), want %v", check.name, got, lErr, check.want)
		}
	}

	// CleanUnlisted retains busy table, locked table, and future-index table, then removes closed table.
	futureBytes, err := WriteTable(object.SHA1, 100, 100, []RefRecord{
		{Name: "refs/heads/future", UpdateIndex: 100, Type: RefTypeDirect, ID: id1},
	}, nil, DefaultWriterOptions())
	if err != nil {
		t.Fatalf("WriteTable(future): %v", err)
	}
	futureName := FormatTableName(100, 100, 0xdeadbeef)
	host.putEntry(futureName, HostEntryRegular, futureBytes)

	lockedBytes, err := WriteTable(object.SHA1, 1, 1, nil, nil, WriterOptions{})
	if err != nil {
		t.Fatalf("WriteTable(locked): %v", err)
	}
	lockedName := FormatTableName(1, 1, 0xcafebabe)
	host.putEntry(lockedName, HostEntryRegular, lockedBytes)
	tLock, err := host.AcquireTableLock(ctx, lockedName, 0)
	if err != nil {
		t.Fatalf("AcquireTableLock: %v", err)
	}

	clean1, err := store.CleanUnlisted(ctx, CleanupOptions{})
	if err != nil {
		t.Fatalf("CleanUnlisted #1: %v", err)
	}
	if !slices.Contains(clean1.Retained, host.TablePath(initialNames[0])) ||
		!slices.Contains(clean1.Retained, host.TablePath(futureName)) ||
		!slices.Contains(clean1.Retained, host.TablePath(lockedName)) {
		t.Fatalf("CleanUnlisted #1 Retained = %v, want busy+future+locked", clean1.Retained)
	}

	_ = busyReader.Close()
	_ = tLock.Release()
	clean2, err := store.CleanUnlisted(ctx, CleanupOptions{})
	if err != nil {
		t.Fatalf("CleanUnlisted #2: %v", err)
	}
	if !slices.Contains(clean2.Removed, host.TablePath(initialNames[0])) ||
		!slices.Contains(clean2.Removed, host.TablePath(lockedName)) {
		t.Fatalf("CleanUnlisted #2 Removed = %v, want %s and %s", clean2.Removed, initialNames[0], lockedName)
	}

	// DefaultCompactOptions() returns a zero-value plain-scalar options struct,
	// Writer opt.Val[WriterOptions] overrides the store's default writer options,
	// and Auto is mutually exclusive with explicit Start/End ahead of ctx.Err().
	defOpts := DefaultCompactOptions()
	if defOpts != (CompactOptions{}) {
		t.Fatalf("DefaultCompactOptions() = %+v, want zero CompactOptions", defOpts)
	}
	if _, err := store.Compact(ctx, CompactOptions{
		Writer: opt.Of(WriterOptions{BlockSize: -1}),
	}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("Compact(Writer invalid BlockSize) = %v, want ErrInvalidOptions", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	for _, badAuto := range []CompactOptions{
		{Auto: true, Start: 1},
		{Auto: true, End: 2},
		{Auto: true, Start: 1, End: 2},
	} {
		if _, err := store.Compact(canceledCtx, badAuto); !errors.Is(err, ErrInvalidOptions) {
			t.Fatalf("Compact(%+v) on canceled ctx = %v, want ErrInvalidOptions", badAuto, err)
		}
	}
}

func TestStackStoreCompactPreservesLogicalStateRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		host := newMemStackHost("/mem/rapid-compact")
		store, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
		if err != nil {
			rt.Fatalf("OpenStackStore: %v", err)
		}
		nTables := rapid.IntRange(1, 6).Draw(rt, "nTables")
		for i := range nTables {
			name := reference.MustNewName("refs/heads/b" + string(rune('a'+(i%3))))
			if rapid.Bool().Draw(rt, "set") {
				oid := byteOID(object.SHA1, byte(i+1))
				if _, err := store.Update(ctx, reference.Batch{
					Updates: []reference.Update{{Name: name, New: reference.SetDirect(oid)}},
				}); err != nil {
					rt.Fatalf("Update set: %v", err)
				}
			} else {
				if _, err := store.Update(ctx, reference.Batch{
					Updates: []reference.Update{{Name: name, New: reference.Delete()}},
				}); err != nil {
					rt.Fatalf("Update delete: %v", err)
				}
			}
		}

		before := make(map[string]reference.Value)
		if err := store.Each(ctx, "", func(r reference.Ref) error {
			before[r.Name] = r.Value
			return nil
		}); err != nil {
			rt.Fatalf("Each before: %v", err)
		}

		auto := rapid.Bool().Draw(rt, "auto")
		if _, err := store.Compact(ctx, CompactOptions{Auto: auto}); err != nil && !errors.Is(err, reference.ErrNotExist) {
			rt.Fatalf("Compact: %v", err)
		}

		after := make(map[string]reference.Value)
		if err := store.Each(ctx, "", func(r reference.Ref) error {
			after[r.Name] = r.Value
			return nil
		}); err != nil {
			rt.Fatalf("Each after: %v", err)
		}
		if len(before) != len(after) {
			rt.Fatalf("ref count after Compact = %d, want %d", len(after), len(before))
		}
		for k, v := range before {
			if after[k] != v {
				rt.Fatalf("ref %s after Compact = %v, want %v", k, after[k], v)
			}
		}
	})
}

func TestSelectAutoCompactionReusesCachedTablesAfterUpdate(t *testing.T) {
	ctx := context.Background()
	host := newMemStackHost("/mem/auto-compact-reuse")
	store, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	for i := range 3 {
		name := reference.MustNewName("refs/heads/r" + string(rune('0'+i)))
		if _, err := store.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: name, New: reference.SetDirect(byteOID(object.SHA1, byte(i+1)))}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Populate cache across all 3 tables.
	if _, err := store.Lookup(ctx, reference.MustNewName("refs/heads/r0")); err != nil {
		t.Fatal(err)
	}

	// Publish a 4th table (which marks stackCache stale while retaining the 3 open handles).
	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: reference.MustNewName("refs/heads/r3"),
			New:  reference.SetDirect(byteOID(object.SHA1, 4)),
		}},
	}); err != nil {
		t.Fatal(err)
	}

	host.mu.Lock()
	opensBefore := host.totalOpens
	host.mu.Unlock()

	// SelectAutoCompaction must open ONLY the 1 newly published table (reusing the 3 cached tables)
	// and install the 4-table snapshot into stackCache so the next Lookup opens 0 tables.
	sel, err := store.SelectAutoCompaction(ctx, 2)
	if err != nil {
		t.Fatalf("SelectAutoCompaction: %v", err)
	}
	if len(sel.Observations) != 4 || !sel.Selected {
		t.Fatalf("SelectAutoCompaction = (obs=%d, selected=%v), want (4, true)", len(sel.Observations), sel.Selected)
	}
	host.mu.Lock()
	opensAfterSelect := host.totalOpens
	host.mu.Unlock()
	if gotDelta := opensAfterSelect - opensBefore; gotDelta != 1 {
		t.Fatalf("SelectAutoCompaction opened %d tables after 1-table Update, want 1", gotDelta)
	}

	if val, err := store.Lookup(ctx, reference.MustNewName("refs/heads/r3")); err != nil || val.TargetID() != byteOID(object.SHA1, 4) {
		t.Fatalf("Lookup(r3) after SelectAutoCompaction = (%v, %v)", val, err)
	}
	host.mu.Lock()
	opensAfterLookup := host.totalOpens
	host.mu.Unlock()
	if opensAfterLookup != opensAfterSelect {
		t.Fatalf("Lookup after SelectAutoCompaction opened %d extra tables, want 0", opensAfterLookup-opensAfterSelect)
	}

	// Empty stack still invokes custom CompactionPolicy and rejects invalid selections.
	emptyHost := newMemStackHost("/mem/empty-policy")
	badOpts := DefaultStackOptions()
	badOpts.CompactionPolicy = CompactionPolicyFunc(func([]CompactionObservation, int) CompactionRange {
		return CompactionRange{Selected: true, Start: 0, End: 2}
	})
	emptyStore, err := OpenStackStore(ctx, emptyHost, object.SHA1, badOpts)
	if err != nil {
		t.Fatalf("OpenStackStore empty policy: %v", err)
	}
	defer func() { _ = emptyStore.Close() }()
	if _, err := emptyStore.SelectAutoCompaction(ctx, 2); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("SelectAutoCompaction(empty, bad policy) = %v, want ErrInvalidOptions", err)
	}
}
