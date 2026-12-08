package objpack_test

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/stores/object/pack"
	"pgregory.net/rapid"
)

func TestPackPinRegistryLifecycleAndEdgeCases(t *testing.T) {
	t.Parallel()

	id1, err := object.ParseID(object.SHA1, "111111111111111111111111111111111111111a")
	if err != nil {
		t.Fatal(err)
	}
	id2, err := object.ParseID(object.SHA1, "222222222222222222222222222222222222222b")
	if err != nil {
		t.Fatal(err)
	}

	// Nil receiver safety.
	var nilReg *objpack.PackPinRegistry
	if pin, ok := nilReg.AcquirePin("pack-a", id1, nil); ok || pin != nil {
		t.Fatalf("nil AcquirePin = (%v, %v), want (nil, false)", pin, ok)
	}
	if _, err := nilReg.AcquirePinChecked("", id1, nil); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("nil AcquirePinChecked(\"\") = %v, want ErrInvalidLookupArgument", err)
	}
	if nilReg.HasActivePins("pack-a") || nilReg.IsDeferred("pack-a") || nilReg.PinnedObjects("pack-a") != nil || nilReg.DeferredPacks() != nil {
		t.Fatal("expected nil PackPinRegistry queries to return zero/empty values")
	}
	nilHookCalled := false
	if !nilReg.RetireOrDefer("pack-a", func() { nilHookCalled = true }) || !nilHookCalled {
		t.Fatal("expected nil PackPinRegistry.RetireOrDefer to run hook immediately")
	}

	reg := objpack.NewPackPinRegistry()

	// Empty pack stem rejection.
	if pin, ok := reg.AcquirePin("", id1, func() bool { return true }); ok || pin != nil {
		t.Fatalf("AcquirePin(\"\") = (%v, %v), want (nil, false)", pin, ok)
	}
	if _, err := reg.AcquirePinChecked("", id1, func() bool { return true }); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("AcquirePinChecked(\"\") = %v, want ErrInvalidLookupArgument", err)
	}
	reg.MarkDeferred("")
	reg.InvalidatePack("")
	if len(reg.DeferredPacks()) != 0 {
		t.Fatalf("DeferredPacks after empty stem = %v, want empty", reg.DeferredPacks())
	}

	// Unkept pack rejection.
	if pin, ok := reg.AcquirePin("pack-unkept", id1, func() bool { return false }); ok || pin != nil {
		t.Fatalf("AcquirePin(isKept=false) = (%v, %v), want (nil, false)", pin, ok)
	}
	if _, err := reg.AcquirePinChecked("pack-unkept", id1, func() bool { return false }); !errors.Is(err, pack.ErrStalePin) {
		t.Fatalf("AcquirePinChecked(isKept=false) = %v, want ErrStalePin", err)
	}

	// Reference counting, PinnedObjects deduplication/sorting, and double-Release idempotence.
	p1a, err := reg.AcquirePinChecked("pack-1", id2, func() bool { return true })
	if err != nil || !p1a.Valid() || p1a.PackID() != "pack-1" || p1a.ObjectID() != id2 {
		t.Fatalf("AcquirePinChecked p1a = (%v, %v)", p1a, err)
	}
	p1b, ok := reg.AcquirePin("pack-1", id1, nil)
	if !ok || !p1b.Valid() {
		t.Fatal("AcquirePin p1b failed")
	}
	p1c, ok := reg.AcquirePin("pack-1", id2, nil)
	if !ok || !p1c.Valid() {
		t.Fatal("AcquirePin p1c failed")
	}
	if got := reg.PinnedObjects("pack-1"); !slices.Equal(got, []object.ID{id1, id2}) {
		t.Fatalf("PinnedObjects = %v, want [%s, %s]", got, id1, id2)
	}

	// Double release of p1a must only decrement id2 once while p1c still holds id2.
	if err := p1a.Release(); err != nil {
		t.Fatalf("p1a.Release: %v", err)
	}
	if p1a.Valid() {
		t.Fatal("expected released pin handle to report Valid() == false")
	}
	if err := p1a.Release(); err != nil {
		t.Fatalf("second p1a.Release: %v", err)
	}
	if got := reg.PinnedObjects("pack-1"); !slices.Equal(got, []object.ID{id1, id2}) {
		t.Fatalf("PinnedObjects after double release of p1a = %v, want [%s, %s]", got, id1, id2)
	}

	// RetireOrDefer defers hooks until all remaining pins (p1b, p1c) release.
	var hookOrder []int
	if reg.RetireOrDefer("pack-1", func() { hookOrder = append(hookOrder, 1) }) {
		t.Fatal("expected first RetireOrDefer to defer")
	}
	if reg.RetireOrDefer("pack-1", func() { hookOrder = append(hookOrder, 2) }) {
		t.Fatal("expected second RetireOrDefer to defer")
	}
	if !reg.IsDeferred("pack-1") || !slices.Equal(reg.DeferredPacks(), []string{"pack-1"}) {
		t.Fatal("expected pack-1 in DeferredPacks")
	}
	if _, ok := reg.AcquirePin("pack-1", id1, nil); ok {
		t.Fatal("expected AcquirePin on deferred pack to fail")
	}

	_ = p1b.Release()
	if len(hookOrder) != 0 || !reg.HasActivePins("pack-1") {
		t.Fatalf("hooks fired too early (%v) or HasActivePins false", hookOrder)
	}
	_ = p1c.Release()
	if !slices.Equal(hookOrder, []int{1, 2}) || reg.HasActivePins("pack-1") || reg.IsDeferred("pack-1") || len(reg.PinnedObjects("pack-1")) != 0 {
		t.Fatalf("post-release state mismatch: hooks=%v active=%v deferred=%v", hookOrder, reg.HasActivePins("pack-1"), reg.IsDeferred("pack-1"))
	}

	// MarkDeferred and ClearDeferred.
	reg.MarkDeferred("pack-2")
	if !reg.IsDeferred("pack-2") {
		t.Fatal("expected pack-2 deferred")
	}
	if _, ok := reg.AcquirePin("pack-2", id1, nil); ok {
		t.Fatal("expected AcquirePin on MarkDeferred pack-2 to fail")
	}
	reg.ClearDeferred("pack-2")
	if reg.IsDeferred("pack-2") {
		t.Fatal("expected ClearDeferred to clear pack-2")
	}
	p2, ok := reg.AcquirePin("pack-2", id1, nil)
	if !ok || !p2.Valid() {
		t.Fatal("expected AcquirePin after ClearDeferred to succeed")
	}

	// InvalidatePack marks existing handles invalid and allows immediate RetireOrDefer.
	reg.InvalidatePack("pack-2")
	if p2.Valid() || reg.HasActivePins("pack-2") {
		t.Fatal("expected invalidated pack-2 handle to be invalid and inactive")
	}
	imm := false
	if !reg.RetireOrDefer("pack-2", func() { imm = true }) || !imm {
		t.Fatal("expected RetireOrDefer on invalidated pack-2 to run immediately")
	}
	_ = p2.Release()
}

func TestPackPinRegistryConcurrentStress(t *testing.T) {
	t.Parallel()
	id1, _ := object.ParseID(object.SHA1, "111111111111111111111111111111111111111a")
	id2, _ := object.ParseID(object.SHA1, "222222222222222222222222222222222222222b")
	reg := objpack.NewPackPinRegistry()

	var retiredCount atomic.Int32
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			objID := id1
			if worker%2 == 1 {
				objID = id2
			}
			for range 50 {
				pin, ok := reg.AcquirePin("pack-shared", objID, func() bool { return true })
				if ok {
					_ = pin.Valid()
					_ = reg.PinnedObjects("pack-shared")
					_ = pin.Release()
					_ = pin.Release()
				}
			}
		}(g)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		reg.RetireOrDefer("pack-shared", func() {
			retiredCount.Add(1)
		})
	}()
	wg.Wait()

	if retiredCount.Load() != 1 {
		t.Fatalf("retiredCount = %d, want 1", retiredCount.Load())
	}
	if reg.HasActivePins("pack-shared") || reg.IsDeferred("pack-shared") {
		t.Fatal("expected pack-shared to be retired and clear after all goroutines finish")
	}
}

type pinModelHandle struct {
	handle   pack.EntryPin
	packID   string
	objID    object.ID
	released bool
}

type pinRegistryStateMachine struct {
	reg           *objpack.PackPinRegistry
	packs         []string
	objs          []object.ID
	handles       []*pinModelHandle
	activeCount   map[string]int
	pinnedObjs    map[string]map[object.ID]int
	deferred      map[string]bool
	retireOn0     map[string]bool
	invalidated   map[string]bool
	pendingHook   map[string]int
	firedHooks    map[string]int
	expectedFired map[string]int
}

func (m *pinRegistryStateMachine) Check(rt *rapid.T) {
	var wantDeferred []string
	for _, p := range m.packs {
		wantActive := !m.invalidated[p] && m.activeCount[p] > 0
		if got := m.reg.HasActivePins(p); got != wantActive {
			rt.Fatalf("HasActivePins(%q) = %v, want %v", p, got, wantActive)
		}
		if got := m.reg.IsDeferred(p); got != m.deferred[p] {
			rt.Fatalf("IsDeferred(%q) = %v, want %v", p, got, m.deferred[p])
		}
		if m.firedHooks[p] != m.expectedFired[p] {
			rt.Fatalf("firedHooks[%q] = %d, want %d", p, m.firedHooks[p], m.expectedFired[p])
		}
		if m.deferred[p] {
			wantDeferred = append(wantDeferred, p)
		}
		var wantIDs []object.ID
		for id, cnt := range m.pinnedObjs[p] {
			if cnt > 0 {
				wantIDs = append(wantIDs, id)
			}
		}
		object.SortIDs(wantIDs)
		if gotIDs := m.reg.PinnedObjects(p); !slices.Equal(gotIDs, wantIDs) {
			rt.Fatalf("PinnedObjects(%q) = %v, want %v", p, gotIDs, wantIDs)
		}
	}
	slices.Sort(wantDeferred)
	if gotDeferred := m.reg.DeferredPacks(); !slices.Equal(gotDeferred, wantDeferred) {
		rt.Fatalf("DeferredPacks() = %v, want %v", gotDeferred, wantDeferred)
	}
	for i, h := range m.handles {
		wantValid := !h.released && !m.invalidated[h.packID]
		if gotValid := h.handle.Valid(); gotValid != wantValid {
			rt.Fatalf("handle[%d].Valid() = %v, want %v", i, gotValid, wantValid)
		}
	}
}

func (m *pinRegistryStateMachine) Acquire(rt *rapid.T) {
	packID := rapid.SampledFrom(append([]string{""}, m.packs...)).Draw(rt, "packID")
	objID := rapid.SampledFrom(m.objs).Draw(rt, "objID")
	kept := rapid.Bool().Draw(rt, "kept")

	pin, ok := m.reg.AcquirePin(packID, objID, func() bool { return kept })
	wantOK := packID != "" && kept && !m.invalidated[packID] && !m.deferred[packID]
	if ok != wantOK {
		rt.Fatalf("AcquirePin(%q, kept=%v) ok = %v, want %v", packID, kept, ok, wantOK)
	}
	if ok {
		m.activeCount[packID]++
		if m.pinnedObjs[packID] == nil {
			m.pinnedObjs[packID] = make(map[object.ID]int)
		}
		m.pinnedObjs[packID][objID]++
		m.handles = append(m.handles, &pinModelHandle{
			handle: pin,
			packID: packID,
			objID:  objID,
		})
	}
}

func (m *pinRegistryStateMachine) Release(rt *rapid.T) {
	if len(m.handles) == 0 {
		return
	}
	h := m.handles[rapid.IntRange(0, len(m.handles)-1).Draw(rt, "handleIdx")]
	wasReleased := h.released
	if err := h.handle.Release(); err != nil {
		rt.Fatalf("Release: %v", err)
	}
	h.released = true
	if !wasReleased {
		p := h.packID
		if m.activeCount[p] > 0 {
			m.activeCount[p]--
			if m.activeCount[p] == 0 && m.retireOn0[p] {
				m.expectedFired[p] += m.pendingHook[p]
				m.pendingHook[p] = 0
				m.deferred[p] = false
				m.retireOn0[p] = false
			}
		}
		if om := m.pinnedObjs[p]; om != nil {
			if om[h.objID] > 1 {
				om[h.objID]--
			} else {
				delete(om, h.objID)
			}
			if len(om) == 0 {
				delete(m.pinnedObjs, p)
			}
		}
	}
}

func (m *pinRegistryStateMachine) MarkDeferred(rt *rapid.T) {
	p := rapid.SampledFrom(m.packs).Draw(rt, "packID")
	m.reg.MarkDeferred(p)
	m.deferred[p] = true
}

func (m *pinRegistryStateMachine) ClearDeferred(rt *rapid.T) {
	p := rapid.SampledFrom(m.packs).Draw(rt, "packID")
	m.reg.ClearDeferred(p)
	m.deferred[p] = false
	m.retireOn0[p] = false
	m.pendingHook[p] = 0
}

func (m *pinRegistryStateMachine) RetireOrDefer(rt *rapid.T) {
	p := rapid.SampledFrom(m.packs).Draw(rt, "packID")
	called := 0
	immediate := m.reg.RetireOrDefer(p, func() {
		called++
		m.firedHooks[p]++
	})
	wantImmediate := m.invalidated[p] || m.activeCount[p] == 0
	if immediate != wantImmediate {
		rt.Fatalf("RetireOrDefer(%q) = %v, want %v", p, immediate, wantImmediate)
	}
	if immediate {
		if called != 1 {
			rt.Fatalf("expected immediate hook call count 1, got %d", called)
		}
		m.expectedFired[p]++
		m.pendingHook[p] = 0
		m.deferred[p] = false
		m.retireOn0[p] = false
	} else {
		if called != 0 {
			rt.Fatalf("expected deferred hook not to fire immediately")
		}
		m.deferred[p] = true
		m.retireOn0[p] = true
		m.pendingHook[p]++
	}
}

func (m *pinRegistryStateMachine) InvalidatePack(rt *rapid.T) {
	p := rapid.SampledFrom(m.packs).Draw(rt, "packID")
	m.reg.InvalidatePack(p)
	m.invalidated[p] = true
	m.deferred[p] = false
	m.retireOn0[p] = false
	m.pendingHook[p] = 0
}

func TestRapidPackPinRegistryStateMachine(t *testing.T) {
	t.Parallel()
	var objs []object.ID
	for i := range 3 {
		id, err := object.ParseID(object.SHA1, fmt.Sprintf("%040x", i+1))
		if err != nil {
			t.Fatal(err)
		}
		objs = append(objs, id)
	}
	packs := []string{"pack-a", "pack-b", "pack-c"}
	rapid.Check(t, func(rt *rapid.T) {
		sm := &pinRegistryStateMachine{
			reg:           objpack.NewPackPinRegistry(),
			packs:         slices.Clone(packs),
			objs:          slices.Clone(objs),
			activeCount:   make(map[string]int),
			pinnedObjs:    make(map[string]map[object.ID]int),
			deferred:      make(map[string]bool),
			retireOn0:     make(map[string]bool),
			invalidated:   make(map[string]bool),
			pendingHook:   make(map[string]int),
			firedHooks:    make(map[string]int),
			expectedFired: make(map[string]int),
		}
		rt.Repeat(rapid.StateMachineActions(sm))
		// Release all remaining handles and verify clean convergence.
		for _, h := range sm.handles {
			_ = h.handle.Release()
		}
		for p := range maps.Keys(sm.activeCount) {
			if sm.reg.HasActivePins(p) {
				rt.Fatalf("expected no active pins on %q after releasing all handles", p)
			}
		}
	})
}

func TestPackPinRegistryAcquirePinAtomicAgainstRetireOrDefer(t *testing.T) {
	t.Parallel()
	id1, err := object.ParseID(object.SHA1, "111111111111111111111111111111111111111a")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Immediate RetireOrDefer blocks concurrent AcquirePin for the entire
	// duration of onRetire even while isKept still reports true.
	reg := objpack.NewPackPinRegistry()
	hookEntered := make(chan struct{})
	releaseHook := make(chan struct{})
	retireDone := make(chan bool, 1)
	var kept atomic.Bool
	kept.Store(true)

	go func() {
		retireDone <- reg.RetireOrDefer("pack-retiring", func() {
			close(hookEntered)
			<-releaseHook
			kept.Store(false)
		})
	}()

	<-hookEntered
	if pin, ok := reg.AcquirePin("pack-retiring", id1, kept.Load); ok || pin != nil {
		if pin != nil {
			_ = pin.Release()
		}
		t.Fatal("AcquirePin succeeded while RetireOrDefer hook was running")
	}
	close(releaseHook)
	if !<-retireDone {
		t.Fatal("expected immediate retirement")
	}
	if pin, ok := reg.AcquirePin("pack-retiring", id1, kept.Load); ok || pin != nil {
		if pin != nil {
			_ = pin.Release()
		}
		t.Fatal("AcquirePin succeeded after pack was unkept")
	}

	// 2. Deferred retirement hook triggered by releasing the last pin also blocks
	// concurrent AcquirePin until the hook completes.
	pin0, ok := reg.AcquirePin("pack-deferred-retire", id1, nil)
	if !ok {
		t.Fatal("initial AcquirePin failed")
	}
	defEntered := make(chan struct{})
	defRelease := make(chan struct{})
	if reg.RetireOrDefer("pack-deferred-retire", func() {
		close(defEntered)
		<-defRelease
	}) {
		t.Fatal("expected deferred retirement while pin0 is held")
	}
	if !reg.IsDeferred("pack-deferred-retire") {
		t.Fatal("expected IsDeferred == true while deferred")
	}
	releaseDone := make(chan struct{})
	go func() {
		_ = pin0.Release()
		close(releaseDone)
	}()
	<-defEntered
	if pin, ok := reg.AcquirePin("pack-deferred-retire", id1, func() bool { return true }); ok || pin != nil {
		if pin != nil {
			_ = pin.Release()
		}
		t.Fatal("AcquirePin succeeded while deferred retirement hook was running")
	}
	close(defRelease)
	<-releaseDone
	if reg.IsDeferred("pack-deferred-retire") {
		t.Fatal("expected IsDeferred == false after deferred retirement finished")
	}

	// 3. Concurrent lock-free IsDeferred reads alongside MarkDeferred/ClearDeferred/InvalidatePack.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				_ = reg.IsDeferred("pack-race")
				_ = reg.IsDeferred("pack-other")
			}
		}()
	}
	for range 100 {
		reg.MarkDeferred("pack-race")
		if !reg.IsDeferred("pack-race") {
			t.Error("expected IsDeferred == true after MarkDeferred")
		}
		reg.ClearDeferred("pack-race")
		if reg.IsDeferred("pack-race") {
			t.Error("expected IsDeferred == false after ClearDeferred")
		}
	}
	wg.Wait()

	// 4. TryRetireIfUnpinned marks deferred without queuing async hooks when pinned,
	// and runs hook synchronously while blocking AcquirePin when unpinned.
	pinT, ok := reg.AcquirePin("pack-try", id1, nil)
	if !ok {
		t.Fatal("AcquirePin(pack-try) failed")
	}
	hookFired := false
	if reg.TryRetireIfUnpinned("pack-try", func() { hookFired = true }) {
		t.Fatal("TryRetireIfUnpinned succeeded while pin held")
	}
	if !reg.IsDeferred("pack-try") {
		t.Fatal("expected IsDeferred == true after pinned TryRetireIfUnpinned")
	}
	_ = pinT.Release()
	if hookFired {
		t.Fatal("TryRetireIfUnpinned must not queue an async post-release hook")
	}
	tryEntered := make(chan struct{})
	tryRelease := make(chan struct{})
	tryDone := make(chan bool, 1)
	go func() {
		tryDone <- reg.TryRetireIfUnpinned("pack-try", func() {
			hookFired = true
			close(tryEntered)
			<-tryRelease
		})
	}()
	<-tryEntered
	if p, ok := reg.AcquirePin("pack-try", id1, func() bool { return true }); ok || p != nil {
		if p != nil {
			_ = p.Release()
		}
		t.Fatal("AcquirePin succeeded while TryRetireIfUnpinned hook was running")
	}
	close(tryRelease)
	if !<-tryDone || !hookFired || reg.IsDeferred("pack-try") {
		t.Fatalf("TryRetireIfUnpinned unpinned failed: fired=%v deferred=%v", hookFired, reg.IsDeferred("pack-try"))
	}

	// 5. Zero-value &PackPinRegistry{} works cleanly without nil-map panics.
	var zeroReg objpack.PackPinRegistry
	zPin, ok := zeroReg.AcquirePin("pack-zero", id1, nil)
	if !ok || !zPin.Valid() {
		t.Fatal("zero-value PackPinRegistry.AcquirePin failed")
	}
	if zeroReg.TryRetireIfUnpinned("pack-zero", func() { t.Error("unexpected hook") }) {
		t.Fatal("zero-value TryRetireIfUnpinned should report false while pinned")
	}
	_ = zPin.Release()
	zeroReg.MarkDeferred("pack-zero-2")
	if !zeroReg.IsDeferred("pack-zero-2") {
		t.Fatal("zero-value MarkDeferred/IsDeferred failed")
	}
	zeroReg.InvalidatePack("pack-zero-2")
	if zeroReg.IsDeferred("pack-zero-2") {
		t.Fatal("zero-value InvalidatePack did not clear deferred")
	}
}
