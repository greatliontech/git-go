package reftable

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"pgregory.net/rapid"
)

func TestStackOptionsZeroVsDefault(t *testing.T) {
	var zero StackOptions
	if zero.Writer.WriteObjectIndex {
		t.Fatal("StackOptions{} must leave WriteObjectIndex false")
	}
	if zero.LockTimeout != 0 || zero.CoordinationLockTimeout != 0 || zero.CompactionFactor != 0 {
		t.Fatalf("unexpected non-zero StackOptions{}: %+v", zero)
	}
	if err := ValidateStackOptions(zero); err != nil {
		t.Fatalf("ValidateStackOptions(zero): %v", err)
	}

	def := DefaultStackOptions()
	if !def.Writer.WriteObjectIndex || def.Writer.BlockSize != DefaultBlockSize || def.Writer.RestartInterval != DefaultRestartInterval {
		t.Fatalf("unexpected DefaultStackOptions().Writer: %+v", def.Writer)
	}
	if def.CompactionFactor != DefaultCompactionFactor ||
		def.LockTimeout != DefaultStackLockTimeout ||
		def.CoordinationLockTimeout != DefaultStackCoordinationTimeout {
		t.Fatalf("unexpected DefaultStackOptions(): %+v", def)
	}
	if err := ValidateStackOptions(def); err != nil {
		t.Fatalf("ValidateStackOptions(DefaultStackOptions()): %v", err)
	}

	neg := -time.Millisecond
	if _, err := ValidateStackLockTimeout(neg); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("ValidateStackLockTimeout(-1ms) = %v, want ErrInvalidOptions", err)
	}
	if got, err := ResolveLockTimeoutOverride(opt.Val[time.Duration]{}, 25*time.Millisecond); err != nil || got != 25*time.Millisecond {
		t.Fatalf("ResolveLockTimeoutOverride(unset) = (%v, %v), want 25ms", got, err)
	}
	if got, err := ResolveLockTimeoutOverride(opt.Of(time.Duration(0)), 25*time.Millisecond); err != nil || got != 0 {
		t.Fatalf("ResolveLockTimeoutOverride(Some(0)) = (%v, %v), want 0", got, err)
	}
	if got, err := ResolveLockTimeoutOverride(opt.Of(10*time.Millisecond), 25*time.Millisecond); err != nil || got != 10*time.Millisecond {
		t.Fatalf("ResolveLockTimeoutOverride(Some(10ms)) = (%v, %v), want 10ms", got, err)
	}
	if _, err := ResolveLockTimeoutOverride(opt.Of(neg), 25*time.Millisecond); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("ResolveLockTimeoutOverride(-1ms) = %v, want ErrInvalidOptions", err)
	}
	if defComp := DefaultCompactOptions(); defComp != (CompactOptions{}) {
		t.Fatalf("DefaultCompactOptions() = %+v, want zero CompactOptions", defComp)
	}
	if err := ValidateStackOptions(StackOptions{CoordinationLockTimeout: neg}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("ValidateStackOptions(negative CoordinationLockTimeout) = %v, want ErrInvalidOptions", err)
	}
}

func TestStackStoreViewsEachPeeledAndObjectIndex(t *testing.T) {
	ctx := context.Background()

	// StackOptions{} omits 'o' section; DefaultStackOptions() writes 'o' section.
	plainHost := newMemStackHost("/mem/plain")
	plainStore, err := OpenStackStore(ctx, plainHost, object.SHA1, StackOptions{})
	if err != nil {
		t.Fatalf("OpenStackStore(StackOptions{}): %v", err)
	}
	id1 := byteOID(object.SHA1, 0x11)
	id2 := byteOID(object.SHA1, 0x22)
	mainName := reference.MustNewName("refs/heads/main")
	tagName := reference.MustNewName("refs/tags/v1.0.0")
	privName := reference.MustNewName("refs/worktree/local")

	if _, err := plainStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainName, New: reference.SetDirect(id1)}},
	}); err != nil {
		t.Fatalf("plainStore.Update: %v", err)
	}
	snapPlain, err := plainStore.OpenPhysicalStack(ctx)
	if err != nil {
		t.Fatalf("plainStore.OpenPhysicalStack: %v", err)
	}
	if snapPlain.Tables[0].Reader.Meta().HasObjs {
		t.Fatal("StackOptions{} unexpectedly wrote 'o' section")
	}
	_ = snapPlain.Close()

	defHost := newMemStackHost("/mem/default")
	headName := reference.MustNewName("HEAD")
	opts := DefaultStackOptions()
	opts.TrackedSymref = headName
	opts.RetargetSymref = headName
	store, err := OpenStackStore(ctx, defHost, object.SHA1, opts)
	if err != nil {
		t.Fatalf("OpenStackStore(DefaultStackOptions): %v", err)
	}
	if store.Format() != object.SHA1 || store.StackPath() != "/mem/default" || store.Host() != defHost {
		t.Fatalf("unexpected store accessors: format=%v path=%q", store.Format(), store.StackPath())
	}
	if store.Properties().AtomicScope != reference.AtomicWholeStore || !store.Properties().ScanSnapshot {
		t.Fatalf("unexpected Properties(): %+v", store.Properties())
	}
	if store.ReflogProperties().Retention != reflog.RetentionSurvivesSymbolicDelete {
		t.Fatalf("unexpected ReflogProperties(): %+v", store.ReflogProperties())
	}

	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: headName, NoDeref: true, New: reference.SetSymbolic(mainName)},
			{Name: mainName, New: reference.SetDirect(id1)},
			{Name: tagName, New: reference.SetValue(mustDirectPeeled(id2, id1))},
			{Name: privName, New: reference.SetDirect(id1)},
		},
	}); err != nil {
		t.Fatalf("store.Update: %v", err)
	}

	snapDef, err := store.OpenPhysicalStack(ctx)
	if err != nil {
		t.Fatalf("store.OpenPhysicalStack: %v", err)
	}
	if !snapDef.Tables[0].Reader.Meta().HasObjs {
		t.Fatal("DefaultStackOptions() must write 'o' section")
	}
	_ = snapDef.Close()

	// Filtered + validated view vs RawStore.
	filtered := store.WithExcludeNames(func(n reference.Name) bool {
		return strings.HasPrefix(n.String(), "refs/worktree/")
	}).BindValidator(mockGitPolicyValidator{})

	if filtered.StoreIdentity() != store.StoreIdentity() {
		t.Fatal("views over the same StackStore must share StoreIdentity")
	}
	if _, err := filtered.Lookup(ctx, privName); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("filtered.Lookup(excluded) = %v, want ErrNotExist", err)
	}

	var peeledSawTag bool
	var peeledRefs []string
	if err := filtered.EachPeeled(ctx, "", func(r reference.Ref) error {
		peeledRefs = append(peeledRefs, r.Name)
		if r.Name == tagName.String() {
			pid, ok := r.Value.PeeledID()
			if !ok || pid != id1 {
				t.Fatalf("tag EachPeeled peeled = (%v, %v), want (%v, true)", pid, ok, id1)
			}
			peeledSawTag = true
		} else if _, ok := r.Value.PeeledID(); ok {
			t.Fatalf("non-peeled ref %q unexpectedly reported peeled ID", r.Name)
		}
		return nil
	}); err != nil {
		t.Fatalf("filtered.EachPeeled: %v", err)
	}
	if !peeledSawTag || slices.Contains(peeledRefs, privName.String()) {
		t.Fatalf("unexpected EachPeeled refs: %v", peeledRefs)
	}

	byObj, err := filtered.RefsForObject(ctx, id1)
	if err != nil {
		t.Fatalf("filtered.RefsForObject: %v", err)
	}
	if !slices.Equal(byObj, []reference.Name{mainName, tagName}) {
		t.Fatalf("filtered.RefsForObject = %v, want [main, v1.0.0]", byObj)
	}

	rawView := reference.RawView(filtered)
	if val, err := rawView.Lookup(ctx, privName); err != nil || val.TargetID() != id1 {
		t.Fatalf("RawView.Lookup(privName) = (%v, %v), want %v", val, err, id1)
	}
}

func TestStackStoreRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		host := newMemStackHost("/mem/rapid-store")
		store, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
		if err != nil {
			rt.Fatalf("OpenStackStore: %v", err)
		}
		model := make(map[string]reference.Value)
		steps := rapid.IntRange(1, 8).Draw(rt, "steps")
		for range steps {
			branch := "refs/heads/b" + string(rune('a'+rapid.IntRange(0, 3).Draw(rt, "branch")))
			name := reference.MustNewName(branch)
			if rapid.Bool().Draw(rt, "set") {
				target := byteOID(object.SHA1, byte(rapid.IntRange(1, 5).Draw(rt, "oid")))
				spec := reference.SetDirect(target)
				val := spec.Value()
				if rapid.Bool().Draw(rt, "peeled") {
					peeled := byteOID(object.SHA1, byte(rapid.IntRange(6, 9).Draw(rt, "peeledOID")))
					val = mustDirectPeeled(target, peeled)
					spec = reference.SetValue(val)
				}
				if _, err := store.Update(ctx, reference.Batch{
					Updates: []reference.Update{{Name: name, New: spec}},
				}); err != nil {
					rt.Fatalf("Update set: %v", err)
				}
				model[branch] = val
			} else {
				if _, err := store.Update(ctx, reference.Batch{
					Updates: []reference.Update{{Name: name, New: reference.Delete()}},
				}); err != nil {
					rt.Fatalf("Update delete: %v", err)
				}
				delete(model, branch)
			}
		}

		got := make(map[string]reference.Value)
		if err := store.EachPeeled(ctx, "", func(r reference.Ref) error {
			got[r.Name] = r.Value
			return nil
		}); err != nil {
			rt.Fatalf("EachPeeled: %v", err)
		}
		if len(got) != len(model) {
			rt.Fatalf("EachPeeled count = %d, want %d", len(got), len(model))
		}
		for k, want := range model {
			if got[k] != want {
				rt.Fatalf("ref %s = %v, want %v", k, got[k], want)
			}
		}
	})
}

type countingStampedStackHost struct {
	*memStackHost
	stampSeq              atomic.Uint64
	freezeStamp           atomic.Bool
	invalidStamp          atomic.Bool
	publishOutcomeUnknown atomic.Bool
	statCalls             atomic.Int64
	readListCalls         atomic.Int64
	readStampedCalls      atomic.Int64
	openTableCalls        atomic.Int64
	unlinkOpenCounts      map[string]int
}

func newCountingStampedStackHost(path string) *countingStampedStackHost {
	h := &countingStampedStackHost{
		memStackHost:     newMemStackHost(path),
		unlinkOpenCounts: make(map[string]int),
	}
	h.stampSeq.Store(1)
	return h
}

func (h *countingStampedStackHost) currentStampLocked() (TablesListStamp, bool) {
	ent, ok := h.entries["tables.list"]
	if !ok {
		return TablesListStamp{}, false
	}
	if h.invalidStamp.Load() {
		return TablesListStamp{
			Valid: false,
			Size:  int64(len(ent.data)),
		}, true
	}
	if h.freezeStamp.Load() {
		return TablesListStamp{
			Valid:    true,
			DeviceID: 1,
			Inode:    999,
			Size:     42,
			ModSec:   999,
		}, true
	}
	return TablesListStamp{
		Valid:    true,
		DeviceID: 1,
		Inode:    h.stampSeq.Load(),
		Size:     int64(len(ent.data)),
		ModSec:   int64(h.stampSeq.Load()),
	}, true
}

func (h *countingStampedStackHost) StatTablesList(ctx context.Context) (TablesListStamp, bool, error) {
	if err := ctx.Err(); err != nil {
		return TablesListStamp{}, false, err
	}
	h.statCalls.Add(1)
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.currentStampLocked()
	return st, ok, nil
}

func (h *countingStampedStackHost) ReadTablesList(ctx context.Context) ([]byte, bool, error) {
	h.readListCalls.Add(1)
	return h.memStackHost.ReadTablesList(ctx)
}

func (h *countingStampedStackHost) ReadTablesListStamped(ctx context.Context) ([]byte, TablesListStamp, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, TablesListStamp{}, false, err
	}
	h.readStampedCalls.Add(1)
	h.mu.Lock()
	ent, ok := h.entries["tables.list"]
	if !ok {
		h.mu.Unlock()
		return nil, TablesListStamp{}, false, nil
	}
	st, _ := h.currentStampLocked()
	cp := slices.Clone(ent.data)
	h.mu.Unlock()
	return cp, st, true, nil
}

func (h *countingStampedStackHost) OpenTableFile(ctx context.Context, name string) (HostTable, error) {
	h.openTableCalls.Add(1)
	return h.memStackHost.OpenTableFile(ctx, name)
}

type stampingStackLock struct {
	StackLock
	host *countingStampedStackHost
}

func (l *stampingStackLock) PublishTable(ctx context.Context, minIdx, maxIdx uint64, curNames []string, tableBytes []byte, beforeCommit func() error) (string, error) {
	name, err := l.StackLock.PublishTable(ctx, minIdx, maxIdx, curNames, tableBytes, beforeCommit)
	if err == nil {
		l.host.stampSeq.Add(1)
		if l.host.publishOutcomeUnknown.CompareAndSwap(true, false) {
			return name, &reference.OutcomeUnknownError{
				Subject: l.host.StackPath(),
				Cause:   errors.New("simulated post-rename sync failure"),
			}
		}
	}
	return name, err
}

func (l *stampingStackLock) CommitTablesList(ctx context.Context, listBytes []byte) (bool, error) {
	unk, err := l.StackLock.CommitTablesList(ctx, listBytes)
	if err == nil || unk {
		l.host.stampSeq.Add(1)
	}
	return unk, err
}

func (h *countingStampedStackHost) AcquireStackLock(ctx context.Context, waitBound time.Duration) (StackLock, error) {
	lk, err := h.memStackHost.AcquireStackLock(ctx, waitBound)
	if err != nil {
		return nil, err
	}
	return &stampingStackLock{StackLock: lk, host: h}, nil
}

func (h *countingStampedStackHost) UnlinkTable(name string) (bool, error) {
	h.mu.Lock()
	h.unlinkOpenCounts[name] = h.openCounts[name]
	h.mu.Unlock()
	return h.memStackHost.UnlinkTable(name)
}

func TestStackStoreCachesTablesHonorsStatterCompactionAndClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	host := newCountingStampedStackHost("/mem/cached-stack")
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

	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: aName, New: reference.SetDirect(id1)}},
	}); err != nil {
		t.Fatalf("Update 1: %v", err)
	}
	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: bName, New: reference.SetDirect(id2)}},
	}); err != nil {
		t.Fatalf("Update 2: %v", err)
	}

	// Prime the cache with one Lookup.
	if val, err := store.Lookup(ctx, aName); err != nil || val.TargetID() != id1 {
		t.Fatalf("Lookup(a) = (%v, %v), want %v", val, err, id1)
	}
	readsBefore := host.readListCalls.Load() + host.readStampedCalls.Load()
	opensBefore := host.openTableCalls.Load()
	statsBefore := host.statCalls.Load()

	// Repeated reads on an unchanged stack must hit the stat cache with zero
	// tables.list reads and zero table opens.
	for range 20 {
		if val, err := store.Lookup(ctx, bName); err != nil || val.TargetID() != id2 {
			t.Fatalf("cached Lookup(b) = (%v, %v), want %v", val, err, id2)
		}
	}
	var count int
	if err := store.Each(ctx, "", func(reference.Ref) error {
		count++
		return nil
	}); err != nil || count != 2 {
		t.Fatalf("cached Each = (count=%d, err=%v), want (2, nil)", count, err)
	}
	if _, err := store.SelectAutoCompaction(ctx, 2); err != nil {
		t.Fatalf("cached SelectAutoCompaction: %v", err)
	}
	if got := host.readListCalls.Load() + host.readStampedCalls.Load(); got != readsBefore {
		t.Fatalf("tables.list reads on cache hit = %d, want %d (0 extra)", got, readsBefore)
	}
	if got := host.openTableCalls.Load(); got != opensBefore {
		t.Fatalf("OpenTableFile calls on cache hit = %d, want %d (0 extra)", got, opensBefore)
	}
	if host.statCalls.Load() <= statsBefore {
		t.Fatal("expected StatTablesList calls on cache hit")
	}

	// Appending a 3rd table must reuse the 2 already-open tables and open ONLY the 3rd table.
	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: cName, New: reference.SetDirect(id3)}},
	}); err != nil {
		t.Fatalf("Update 3: %v", err)
	}
	if val, err := store.Lookup(ctx, cName); err != nil || val.TargetID() != id3 {
		t.Fatalf("Lookup(c) = (%v, %v), want %v", val, err, id3)
	}
	if deltaOpens := host.openTableCalls.Load() - opensBefore; deltaOpens != 1 {
		t.Fatalf("OpenTableFile delta after appending 1 table = %d, want 1 (existing 2 tables reused)", deltaOpens)
	}

	// Even when a host returns an identical coarse stamp across an in-process
	// PublishTable, markStale forces reload so the store never serves stale data.
	host.freezeStamp.Store(true)
	if val, err := store.Lookup(ctx, cName); err != nil || val.TargetID() != id3 {
		t.Fatalf("prime frozen-stamp Lookup(c) = (%v, %v), want %v", val, err, id3)
	}
	id4 := byteOID(object.SHA1, 0x44)
	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: cName, Old: reference.ExpectID(id3), New: reference.SetDirect(id4)}},
	}); err != nil {
		t.Fatalf("Update 4 under frozen stamp: %v", err)
	}
	if val, err := store.Lookup(ctx, cName); err != nil || val.TargetID() != id4 {
		t.Fatalf("Lookup(c) after in-process Update under frozen stamp = (%v, %v), want %v", val, err, id4)
	}
	host.freezeStamp.Store(false)

	// Compaction evicts cached handles before calling UnlinkTable so the store's
	// own cache never blocks retirement with ErrOpenReaderBusy.
	compRes, err := store.Compact(ctx, CompactOptions{})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	for _, inp := range compRes.InputTables {
		if openAtUnlink := host.unlinkOpenCounts[inp]; openAtUnlink != 0 {
			t.Fatalf("cached handle for %q was still open (%d) at UnlinkTable", inp, openAtUnlink)
		}
	}

	// Prime cache with the compacted table, then hold an in-flight Each lease across Close().
	if val, err := store.Lookup(ctx, aName); err != nil || val.TargetID() != id1 {
		t.Fatalf("post-compact Lookup(a) = (%v, %v), want %v", val, err, id1)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	scanDone := make(chan error, 1)
	go func() {
		first := true
		scanDone <- store.Each(ctx, "", func(reference.Ref) error {
			if first {
				first = false
				close(started)
				<-release
			}
			return nil
		})
	}()
	<-started

	// Close while Each is in-flight: must not close leased handle mid-scan,
	// and subsequent operations fail with ErrStorageFailure wrapping fs.ErrClosed.
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close #1: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close #2 (idempotent): %v", err)
	}
	var nilStore *StackStore
	if err := nilStore.Close(); err != nil {
		t.Fatalf("nil StackStore.Close: %v", err)
	}

	if _, err := store.Lookup(ctx, aName); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("Lookup after Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: aName, New: reference.SetDirect(id2)}},
	}); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("Update after Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if _, err := store.Compact(ctx, CompactOptions{}); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("Compact after Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if _, err := store.SelectAutoCompaction(ctx, 2); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("SelectAutoCompaction after Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if _, err := store.OpenPhysicalStack(ctx); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("OpenPhysicalStack after Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	// Precedence: already-canceled ctx still returns context.Canceled ahead of fs.ErrClosed.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.Lookup(cCtx, aName); !errors.Is(err, context.Canceled) {
		t.Fatalf("Lookup(canceledCtx) after Close = %v, want context.Canceled", err)
	}

	// Finish the in-flight Each and confirm all open table handles drop to 0.
	close(release)
	if err := <-scanDone; err != nil {
		t.Fatalf("in-flight Each across Close failed: %v", err)
	}
	host.mu.Lock()
	remainingOpen := len(host.openCounts)
	host.mu.Unlock()
	if remainingOpen != 0 {
		t.Fatalf("open table handles after Close + in-flight scan = %d, want 0", remainingOpen)
	}

	// Concurrent reads, updates, and Close must remain race-free with zero handle leaks.
	raceHost := newCountingStampedStackHost("/mem/cached-race")
	raceStore, err := OpenStackStore(ctx, raceHost, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore(race): %v", err)
	}
	if _, err := raceStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: aName, New: reference.SetDirect(id1)}},
	}); err != nil {
		t.Fatalf("seed raceStore: %v", err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				_, _ = raceStore.Lookup(ctx, aName)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 10 {
			_, _ = raceStore.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: bName, New: reference.SetDirect(byteOID(object.SHA1, byte(0x40+i)))}},
			})
		}
	}()
	time.Sleep(time.Millisecond)
	if err := raceStore.Close(); err != nil {
		t.Fatalf("raceStore.Close: %v", err)
	}
	wg.Wait()
	raceHost.mu.Lock()
	leakedRace := len(raceHost.openCounts)
	raceHost.mu.Unlock()
	if leakedRace != 0 {
		t.Fatalf("leaked open handles after concurrent Close = %d, want 0", leakedRace)
	}
}

func TestStackStoreCacheOutcomeUnknownInvalidStampInvalidateAndExcludeClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	host := newCountingStampedStackHost("/mem/cached-edge")
	headName := reference.MustNewName("HEAD")
	aName := reference.MustNewName("refs/heads/a")
	bName := reference.MustNewName("refs/heads/b")
	id1 := byteOID(object.SHA1, 0x51)
	id2 := byteOID(object.SHA1, 0x52)

	opts := DefaultStackOptions()
	opts.ExcludeNames = func(n reference.Name) bool { return n == headName }
	store, err := OpenStackStore(ctx, host, object.SHA1, opts)
	if err != nil {
		t.Fatalf("OpenStackStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: aName, New: reference.SetDirect(id1)}},
	}); err != nil {
		t.Fatalf("Update(a): %v", err)
	}
	// Prime cache with frozen stamp, then publish b with ErrOutcomeUnknown after
	// tables.list was updated. Even under a frozen stamp, the cache MUST be marked
	// stale so the next Lookup observes b.
	host.freezeStamp.Store(true)
	if val, err := store.Lookup(ctx, aName); err != nil || val.TargetID() != id1 {
		t.Fatalf("prime Lookup(a) = (%v, %v), want %v", val, err, id1)
	}
	host.publishOutcomeUnknown.Store(true)
	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: bName, New: reference.SetDirect(id2)}},
	}); !errors.Is(err, reference.ErrOutcomeUnknown) {
		t.Fatalf("Update(b) with outcome-unknown = %v, want ErrOutcomeUnknown", err)
	}
	if val, err := store.Lookup(ctx, bName); err != nil || val.TargetID() != id2 {
		t.Fatalf("Lookup(b) after ErrOutcomeUnknown under frozen stamp = (%v, %v), want %v", val, err, id2)
	}
	host.freezeStamp.Store(false)

	// InvalidateCache evicts cached handles to 0 while keeping the store usable.
	store.InvalidateCache()
	host.mu.Lock()
	openAfterEvict := len(host.openCounts)
	host.mu.Unlock()
	if openAfterEvict != 0 {
		t.Fatalf("open handles after InvalidateCache = %d, want 0", openAfterEvict)
	}
	if val, err := store.Lookup(ctx, aName); err != nil || val.TargetID() != id1 {
		t.Fatalf("Lookup(a) after InvalidateCache = (%v, %v), want %v", val, err, id1)
	}

	// Invalid stamps (e.g. non-Unix / non-regular fallback) must not issue a
	// guaranteed-miss StatTablesList syscall before ReadTablesListStamped.
	host.invalidStamp.Store(true)
	store.InvalidateCache()
	if val, err := store.Lookup(ctx, aName); err != nil || val.TargetID() != id1 {
		t.Fatalf("prime invalid-stamp Lookup(a) = (%v, %v), want %v", val, err, id1)
	}
	statBefore := host.statCalls.Load()
	readBefore := host.readStampedCalls.Load()
	for range 4 {
		if val, err := store.Lookup(ctx, bName); err != nil || val.TargetID() != id2 {
			t.Fatalf("invalid-stamp Lookup(b) = (%v, %v), want %v", val, err, id2)
		}
	}
	if gotStats := host.statCalls.Load() - statBefore; gotStats != 0 {
		t.Fatalf("StatTablesList calls under invalid stamp = %d, want 0", gotStats)
	}
	if gotReads := host.readStampedCalls.Load() - readBefore; gotReads != 4 {
		t.Fatalf("ReadTablesListStamped calls under invalid stamp = %d, want 4", gotReads)
	}
	host.invalidStamp.Store(false)

	// After Close(), excluded names must still fail with ErrStorageFailure wrapping
	// fs.ErrClosed rather than short-circuiting to ErrNotExist / nil / false.
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := store.Lookup(ctx, headName); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("Lookup(excluded HEAD) after Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if _, err := store.History(ctx, headName); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("History(excluded HEAD) after Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if _, err := store.HasHistory(ctx, headName); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("HasHistory(excluded HEAD) after Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	// Precedence: canceled context still beats fs.ErrClosed on excluded names too.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.Lookup(cCtx, headName); !errors.Is(err, context.Canceled) {
		t.Fatalf("Lookup(canceledCtx, excluded HEAD) after Close = %v, want context.Canceled", err)
	}
	if _, err := store.History(cCtx, headName); !errors.Is(err, context.Canceled) {
		t.Fatalf("History(canceledCtx, excluded HEAD) after Close = %v, want context.Canceled", err)
	}
	if _, err := store.HasHistory(cCtx, headName); !errors.Is(err, context.Canceled) {
		t.Fatalf("HasHistory(canceledCtx, excluded HEAD) after Close = %v, want context.Canceled", err)
	}
}
