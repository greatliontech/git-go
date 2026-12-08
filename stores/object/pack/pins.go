package objpack

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
)

// PackPinRegistry coordinates active entry pins, deferred retirement, and pack
// invalidation for a pack store.
type PackPinRegistry struct {
	mu                                  sync.Mutex
	deferredSnap                        atomic.Pointer[map[string]bool]
	retirePendingSnap                   atomic.Pointer[map[string]bool]
	activeCount                         map[string]int
	pinnedObjs                          map[string]map[object.ID]int
	deferred, retireOnZero, invalidated map[string]bool
	deferredHooks                       map[string][]func()
	retiring                            map[string]int
}

type packPinHandle struct {
	registry *PackPinRegistry
	packID   string
	objID    object.ID
	released atomic.Bool
}

var _ pack.EntryPin = (*packPinHandle)(nil)

// NewPackPinRegistry allocates an empty PackPinRegistry.
func NewPackPinRegistry() *PackPinRegistry {
	return &PackPinRegistry{
		activeCount:   make(map[string]int),
		pinnedObjs:    make(map[string]map[object.ID]int),
		deferred:      make(map[string]bool),
		retireOnZero:  make(map[string]bool),
		deferredHooks: make(map[string][]func()),
		invalidated:   make(map[string]bool),
		retiring:      make(map[string]int),
	}
}

func (r *PackPinRegistry) ensureInitLocked() {
	if r.activeCount == nil {
		r.activeCount = make(map[string]int)
	}
	if r.pinnedObjs == nil {
		r.pinnedObjs = make(map[string]map[object.ID]int)
	}
	if r.deferred == nil {
		r.deferred = make(map[string]bool)
	}
	if r.retireOnZero == nil {
		r.retireOnZero = make(map[string]bool)
	}
	if r.deferredHooks == nil {
		r.deferredHooks = make(map[string][]func())
	}
	if r.invalidated == nil {
		r.invalidated = make(map[string]bool)
	}
	if r.retiring == nil {
		r.retiring = make(map[string]int)
	}
}

func (r *PackPinRegistry) syncDeferredSnapshotLocked() {
	if len(r.deferred) == 0 {
		r.deferredSnap.Store(nil)
		return
	}
	snap := maps.Clone(r.deferred)
	r.deferredSnap.Store(&snap)
}

func (r *PackPinRegistry) syncRetirePendingSnapshotLocked() {
	if len(r.retireOnZero) == 0 && len(r.retiring) == 0 {
		r.retirePendingSnap.Store(nil)
		return
	}
	snap := make(map[string]bool, len(r.retireOnZero)+len(r.retiring))
	for k := range r.retireOnZero {
		snap[k] = true
	}
	for k, n := range r.retiring {
		if n > 0 {
			snap[k] = true
		}
	}
	if len(snap) == 0 {
		r.retirePendingSnap.Store(nil)
		return
	}
	r.retirePendingSnap.Store(&snap)
}

func (r *PackPinRegistry) isRetirePending(packID string) bool {
	if r == nil || packID == "" {
		return false
	}
	snap := r.retirePendingSnap.Load()
	return snap != nil && (*snap)[packID]
}

func (r *PackPinRegistry) clearDeferredLocked(packID string) {
	delete(r.deferred, packID)
	delete(r.retireOnZero, packID)
	delete(r.deferredHooks, packID)
	r.syncDeferredSnapshotLocked()
	r.syncRetirePendingSnapshotLocked()
}

func (r *PackPinRegistry) finishRetiring(packID string) {
	r.mu.Lock()
	if r.retiring[packID] > 1 {
		r.retiring[packID]--
	} else {
		delete(r.retiring, packID)
	}
	r.syncRetirePendingSnapshotLocked()
	r.mu.Unlock()
}

// AcquirePin acquires a reference-counted pin on (packID, objID) when packID is
// non-empty, kept according to isKept, and neither deferred, retiring, nor
// invalidated. When non-nil, isKept is invoked while the registry lock is held
// so liveness validation and pin acquisition execute atomically against pack
// retirement; isKept must not call back into the registry.
func (r *PackPinRegistry) AcquirePin(packID string, objID object.ID, isKept func() bool) (pack.EntryPin, bool) {
	return r.acquirePin(packID, objID, isKept, false)
}

func (r *PackPinRegistry) acquireFallbackPin(packID string, objID object.ID, isKept func() bool) (pack.EntryPin, bool) {
	return r.acquirePin(packID, objID, isKept, true)
}

func (r *PackPinRegistry) acquirePin(packID string, objID object.ID, isKept func() bool, allowDeferred bool) (pack.EntryPin, bool) {
	return r.acquireStorePin(packID, objID, isKept, nil, nil, allowDeferred)
}

func (r *PackPinRegistry) acquireStorePin(packID string, objID object.ID, isKept func() bool, store *Store, pf *Packfile, allowDeferred bool) (pack.EntryPin, bool) {
	if r == nil || packID == "" {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureInitLocked()
	if r.invalidated[packID] || r.retiring[packID] > 0 || (!allowDeferred && r.deferred[packID]) {
		return nil, false
	}
	if isKept != nil && !isKept() {
		return nil, false
	}
	if store != nil && pf != nil && !store.isPackInstanceKept(pf) {
		return nil, false
	}
	r.activeCount[packID]++
	if r.pinnedObjs[packID] == nil {
		r.pinnedObjs[packID] = make(map[object.ID]int)
	}
	r.pinnedObjs[packID][objID]++
	return &packPinHandle{registry: r, packID: packID, objID: objID}, true
}

func (r *PackPinRegistry) isInvalidatedOrRetiring(packID string) bool {
	if r == nil || packID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.invalidated[packID] || r.retiring[packID] > 0
}

// AcquirePinChecked acquires a reference-counted pin on (packID, objID),
// rejecting an empty packID as [*object.InvalidLookupArgumentError] and an
// unpinnable pack as [*pack.StalePinError].
func (r *PackPinRegistry) AcquirePinChecked(packID string, objID object.ID, isKept func() bool) (pack.EntryPin, error) {
	if packID == "" {
		return nil, &object.InvalidLookupArgumentError{ID: objID}
	}
	pin, ok := r.AcquirePin(packID, objID, isKept)
	if !ok {
		return nil, &pack.StalePinError{ID: objID, Reason: "pack is not available for pinning"}
	}
	return pin, nil
}

// HasActivePins reports whether packID is non-invalidated and currently holds at
// least one active pin.
func (r *PackPinRegistry) HasActivePins(packID string) bool {
	if r == nil || packID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.invalidated[packID] && r.activeCount[packID] > 0
}

// PinnedObjects returns the sorted distinct object IDs currently pinned on packID.
func (r *PackPinRegistry) PinnedObjects(packID string) []object.ID {
	if r == nil || packID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []object.ID
	for id, cnt := range r.pinnedObjs[packID] {
		if cnt > 0 {
			ids = append(ids, id)
		}
	}
	object.SortIDs(ids)
	return ids
}

// MarkDeferred marks packID as deferred so new pin acquisitions avoid it.
func (r *PackPinRegistry) MarkDeferred(packID string) {
	if r == nil || packID == "" {
		return
	}
	r.mu.Lock()
	r.ensureInitLocked()
	r.deferred[packID] = true
	r.syncDeferredSnapshotLocked()
	r.mu.Unlock()
}

// IsDeferred reports whether packID is currently marked deferred.
func (r *PackPinRegistry) IsDeferred(packID string) bool {
	if r == nil || packID == "" {
		return false
	}
	snap := r.deferredSnap.Load()
	return snap != nil && (*snap)[packID]
}

// ClearDeferred clears any deferred retirement state and queued retirement hooks
// for packID.
func (r *PackPinRegistry) ClearDeferred(packID string) {
	if r == nil || packID == "" {
		return
	}
	r.mu.Lock()
	r.clearDeferredLocked(packID)
	r.mu.Unlock()
}

// DeferredPacks returns the sorted pack identifiers currently marked deferred.
func (r *PackPinRegistry) DeferredPacks() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.deferred))
	for k := range r.deferred {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// RetireOrDefer runs onRetire immediately and returns true when packID has no
// active pins (or is already invalidated); otherwise it marks packID deferred,
// queues onRetire to run once the last pin releases, and returns false.
func (r *PackPinRegistry) RetireOrDefer(packID string, onRetire func()) bool {
	if r == nil || packID == "" {
		if onRetire != nil {
			onRetire()
		}
		return true
	}
	r.mu.Lock()
	r.ensureInitLocked()
	if !r.invalidated[packID] && r.activeCount[packID] > 0 {
		r.deferred[packID] = true
		r.retireOnZero[packID] = true
		r.syncDeferredSnapshotLocked()
		r.syncRetirePendingSnapshotLocked()
		if onRetire != nil {
			r.deferredHooks[packID] = append(r.deferredHooks[packID], onRetire)
		}
		r.mu.Unlock()
		return false
	}
	if onRetire != nil {
		r.retiring[packID]++
	}
	if r.activeCount[packID] == 0 {
		delete(r.pinnedObjs, packID)
	}
	r.clearDeferredLocked(packID)
	if onRetire != nil {
		r.mu.Unlock()
		defer r.finishRetiring(packID)
		onRetire()
		return true
	}
	r.mu.Unlock()
	return true
}

// TryRetireIfUnpinned atomically checks whether packID has zero active pins
// (or is already invalidated). When unpinned, it blocks concurrent pin
// acquisition on packID, runs onRetire synchronously before returning, and
// reports true. When active pins exist, it marks packID deferred without
// queuing an asynchronous retirement hook and reports false.
func (r *PackPinRegistry) TryRetireIfUnpinned(packID string, onRetire func()) bool {
	if r == nil || packID == "" {
		if onRetire != nil {
			onRetire()
		}
		return true
	}
	r.mu.Lock()
	r.ensureInitLocked()
	if !r.invalidated[packID] && r.activeCount[packID] > 0 {
		r.deferred[packID] = true
		r.syncDeferredSnapshotLocked()
		r.mu.Unlock()
		return false
	}
	if onRetire != nil {
		r.retiring[packID]++
	}
	if r.activeCount[packID] == 0 {
		delete(r.pinnedObjs, packID)
	}
	r.clearDeferredLocked(packID)
	if onRetire != nil {
		r.mu.Unlock()
		defer r.finishRetiring(packID)
		onRetire()
		return true
	}
	r.mu.Unlock()
	return true
}

// InvalidatePack marks packID permanently invalidated, rejecting subsequent pin
// checks and clearing any deferred retirement hooks.
func (r *PackPinRegistry) InvalidatePack(packID string) {
	if r == nil || packID == "" {
		return
	}
	r.mu.Lock()
	r.ensureInitLocked()
	r.invalidated[packID] = true
	if r.activeCount[packID] == 0 {
		delete(r.pinnedObjs, packID)
	}
	r.clearDeferredLocked(packID)
	r.mu.Unlock()
}

func (r *PackPinRegistry) releaseInternal(packID string, objID object.ID) {
	r.mu.Lock()
	var hooks []func()
	retiredNow := false
	if r.activeCount[packID] > 0 {
		r.activeCount[packID]--
		if r.activeCount[packID] == 0 {
			delete(r.activeCount, packID)
			if r.retireOnZero[packID] {
				retiredNow = true
				hooks = r.deferredHooks[packID]
				if len(hooks) > 0 {
					r.retiring[packID]++
				}
				r.clearDeferredLocked(packID)
			} else if r.invalidated[packID] || r.retiring[packID] > 0 {
				retiredNow = true
			}
		}
	}
	if m := r.pinnedObjs[packID]; m != nil {
		if m[objID] > 1 {
			m[objID]--
		} else {
			delete(m, objID)
		}
		if len(m) == 0 && retiredNow {
			delete(r.pinnedObjs, packID)
		}
	}
	r.mu.Unlock()
	if len(hooks) > 0 {
		defer r.finishRetiring(packID)
		for _, fn := range hooks {
			if fn != nil {
				fn()
			}
		}
	}
}

func (p *packPinHandle) PackID() string {
	if p == nil {
		return ""
	}
	return p.packID
}

func (p *packPinHandle) ObjectID() object.ID {
	if p == nil {
		return object.ID{}
	}
	return p.objID
}

func (p *packPinHandle) Valid() bool {
	if p == nil || p.registry == nil {
		return false
	}
	if p.released.Load() {
		return false
	}
	p.registry.mu.Lock()
	invalidated := p.registry.invalidated[p.packID]
	p.registry.mu.Unlock()
	return !invalidated
}

func (p *packPinHandle) Release() error {
	if p == nil || p.registry == nil {
		return nil
	}
	if !p.released.CompareAndSwap(false, true) {
		return nil
	}
	p.registry.releaseInternal(p.packID, p.objID)
	return nil
}

// DeferredPacks returns deferred packfiles sorted by pack stem, satisfying [repack.PinDeferrer].
func (s *Store) DeferredPacks() []repack.HostPack {
	defs := s.DeferredPackfiles()
	out := make([]repack.HostPack, 0, len(defs))
	for _, pf := range defs {
		out = append(out, pf.HostPack())
	}
	slices.SortFunc(out, func(a, b repack.HostPack) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// HasActivePins reports whether stem has any active reader pins, satisfying [repack.PinDeferrer].
func (s *Store) HasActivePins(stem string) bool {
	return s.pins.HasActivePins(stem)
}

// DeferPack defers retirement of stem across rounds, satisfying [repack.PinDeferrer].
func (s *Store) DeferPack(stem string) {
	for _, pf := range s.Packfiles() {
		if pf.Name() == stem {
			s.DeferPackfile(pf)
			return
		}
	}
	s.pins.MarkDeferred(stem)
}

// ClearDeferredPack clears deferred retirement state for stem, satisfying [repack.PinDeferrer].
func (s *Store) ClearDeferredPack(stem string) {
	s.pins.ClearDeferred(stem)
	var old *Packfile
	s.mu.Lock()
	if r := s.retired[stem]; r != nil {
		delete(s.retired, stem)
		if !slices.ContainsFunc(s.packs, func(p *Packfile) bool { return p.closeState == r.closeState }) {
			old = r
		}
	}
	s.mu.Unlock()
	if old != nil {
		_ = old.retireHandle()
	}
}
