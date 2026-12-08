package reftable

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"pgregory.net/rapid"
)

func TestHostEntryKindString(t *testing.T) {
	cases := []struct {
		kind HostEntryKind
		want string
	}{
		{HostEntryRegular, "regular"},
		{HostEntrySymlink, "symlink"},
		{HostEntryDir, "dir"},
		{HostEntryOther, "other"},
		{HostEntryKind(0), "HostEntryKind(0)"},
		{HostEntryKind(99), "HostEntryKind(99)"},
	}
	for _, tc := range cases {
		if got := tc.kind.String(); got != tc.want {
			t.Errorf("HostEntryKind(%d).String() = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

func TestAllocRandomTableName(t *testing.T) {
	name, err := AllocRandomTableName("/mem/reftable", 1, 5, nil)
	if err != nil {
		t.Fatalf("AllocRandomTableName(nil exists): %v", err)
	}
	if !IsValidTableName(name) || !strings.HasPrefix(name, fmt.Sprintf("0x%012x-0x%012x-", 1, 5)) {
		t.Fatalf("unexpected generated table name %q", name)
	}

	calls := 0
	retried, err := AllocRandomTableName("/mem/reftable", 3, 7, func(string) (bool, error) {
		calls++
		return calls < 3, nil
	})
	if err != nil {
		t.Fatalf("AllocRandomTableName(collision retry): %v", err)
	}
	if calls != 3 || !IsValidTableName(retried) {
		t.Fatalf("calls = %d, retried = %q, want 3 calls and valid table name", calls, retried)
	}

	probeErr := errors.New("stat boom")
	if _, err := AllocRandomTableName("/mem/reftable", 1, 1, func(string) (bool, error) {
		return false, probeErr
	}); !errors.Is(err, probeErr) {
		t.Fatalf("probe error = %v, want %v", err, probeErr)
	}

	exhaustedCalls := 0
	_, err = AllocRandomTableName("/mem/reftable", 1, 1, func(string) (bool, error) {
		exhaustedCalls++
		return true, nil
	})
	if !errors.Is(err, reference.ErrStorageFailure) || exhaustedCalls != 64 {
		t.Fatalf("exhausted err = %v (calls=%d), want ErrStorageFailure after 64 calls", err, exhaustedCalls)
	}
}

func TestAllocRandomTableNameRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		minIdx := rapid.Uint64Range(0, 1<<32).Draw(rt, "min")
		span := rapid.Uint64Range(0, 1000).Draw(rt, "span")
		maxIdx := minIdx + span
		skip := rapid.IntRange(0, 5).Draw(rt, "skip")
		seen := 0
		name, err := AllocRandomTableName("/mem/reftable", minIdx, maxIdx, func(string) (bool, error) {
			seen++
			return seen <= skip, nil
		})
		if err != nil {
			rt.Fatalf("AllocRandomTableName: %v", err)
		}
		wantPrefix := fmt.Sprintf("0x%012x-0x%012x-", minIdx, maxIdx)
		if !IsValidTableName(name) || !strings.HasPrefix(name, wantPrefix) {
			rt.Fatalf("got %q, want valid table name with prefix %q", name, wantPrefix)
		}
	})
}

type coreOnlyStackHost struct {
	inner *memStackHost
}

func (h coreOnlyStackHost) StackPath() string { return h.inner.StackPath() }
func (h coreOnlyStackHost) ReadTablesList(ctx context.Context) ([]byte, bool, error) {
	return h.inner.ReadTablesList(ctx)
}
func (h coreOnlyStackHost) OpenTableFile(ctx context.Context, name string) (HostTable, error) {
	return h.inner.OpenTableFile(ctx, name)
}
func (h coreOnlyStackHost) AcquireStackLock(ctx context.Context, waitBound time.Duration) (StackLock, error) {
	return h.inner.AcquireStackLock(ctx, waitBound)
}
func (h coreOnlyStackHost) StageTable(ctx context.Context, tableBytes []byte) (StagedTable, error) {
	return h.inner.StageTable(ctx, tableBytes)
}
func (h coreOnlyStackHost) UnlinkTable(name string) (bool, error) {
	return h.inner.UnlinkTable(name)
}

func TestMinimalStackHostWithoutDirectoryCapabilities(t *testing.T) {
	ctx := context.Background()
	raw := newMemStackHost("kv://reftable")
	host := coreOnlyStackHost{inner: raw}

	if _, ok := StackHost(host).(DirectoryStackHost); ok {
		t.Fatal("coreOnlyStackHost must not implement DirectoryStackHost")
	}

	st, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore(coreOnlyStackHost): %v", err)
	}
	idA, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	idB, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	mainRef := reference.MustNewName("refs/heads/main")
	devRef := reference.MustNewName("refs/heads/dev")

	if _, err := st.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(idA)}},
	}); err != nil {
		t.Fatalf("first Update: %v", err)
	}
	if _, err := st.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: devRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(idB)}},
	}); err != nil {
		t.Fatalf("second Update: %v", err)
	}

	compRes, err := st.Compact(ctx, CompactOptions{ReleaseListLockDuringWrite: true})
	if err != nil || !compRes.Published || len(compRes.OutputTables) != 1 {
		t.Fatalf("Compact(All) = (%+v, %v), want 1 compacted table", compRes, err)
	}
	val, err := st.Lookup(ctx, mainRef)
	if err != nil || val.TargetID() != idA {
		t.Fatalf("Lookup(main) after Compact = (%+v, %v)", val, err)
	}

	snap, err := st.OpenPhysicalStack(ctx)
	if err != nil {
		t.Fatalf("OpenPhysicalStack: %v", err)
	}
	_ = snap.Close()
	if len(snap.Tables) != 1 || len(snap.UnexaminedPaths) != 0 {
		t.Fatalf("unexpected OpenPhysicalStack snapshot: %+v", snap)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.CleanUnlisted(canceledCtx, CleanupOptions{}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("CleanUnlisted without DirectoryStackHost on canceledCtx = %v, want ErrCapabilityUnavailable ahead of cancel", err)
	}
}
