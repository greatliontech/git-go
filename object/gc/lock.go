package gc

import (
	"context"
	"sync"
	"time"

	"github.com/greatliontech/git-go/object"
)

// MaintenanceLockMode classifies a repository maintenance hold.
type MaintenanceLockMode uint8

const (
	// LockModeUnset indicates no maintenance hold mode was specified.
	LockModeUnset MaintenanceLockMode = 0
	// LockShared allows concurrent shared holders while blocking exclusive rounds.
	LockShared MaintenanceLockMode = 1
	// LockExclusive grants exclusive maintenance access and blocks all other holds.
	LockExclusive MaintenanceLockMode = 2
)

// Valid reports whether m is [LockShared] or [LockExclusive].
func (m MaintenanceLockMode) Valid() bool { return m == LockShared || m == LockExclusive }

// String returns the canonical name of m.
func (m MaintenanceLockMode) String() string {
	switch m {
	case LockShared:
		return "shared"
	case LockExclusive:
		return "exclusive"
	default:
		return "unknown"
	}
}

// MaintenanceHold represents an active shared or exclusive hold on a [MaintenanceLocker].
type MaintenanceHold interface {
	Mode() MaintenanceLockMode
	Active() bool
	ValidateForStore(owner object.StoreID) error
}

type (
	maintenanceContextKey struct{ locker *MaintenanceLocker }
	maintenanceHold       struct {
		locker     *MaintenanceLocker
		owner      object.StoreID
		mode       MaintenanceLockMode
		fenceEpoch uint64
		mu         sync.Mutex
		released   bool
	}
	// MaintenanceLocker coordinates shared and exclusive maintenance holds with
	// writer preference, context-based nesting detection, and fence invalidation.
	MaintenanceLocker struct {
		owner                         object.StoreID
		lockName                      string
		mu                            sync.Mutex
		notifyCh                      chan struct{}
		writerActive                  bool
		waitingWriters, activeReaders int
		fenceEpoch                    uint64
	}
)

func (h *maintenanceHold) Mode() MaintenanceLockMode { return h.mode }

func (h *maintenanceHold) Active() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.released && h.locker.currentFenceEpoch() == h.fenceEpoch
}

func (h *maintenanceHold) ValidateForStore(owner object.StoreID) error {
	h.mu.Lock()
	released := h.released
	h.mu.Unlock()
	if h.owner != owner {
		return &object.CapabilityUnavailableError{Capability: "maintenance-hold-store-match", Subject: "maintenance-hold"}
	}
	if released {
		return &object.CapabilityUnavailableError{Capability: "maintenance-hold-active", Subject: "maintenance-hold"}
	}
	if h.locker.currentFenceEpoch() != h.fenceEpoch {
		return &object.LockHeldError{Lock: h.locker.lockName}
	}
	return nil
}

// ValidateMaintenanceHold checks that hold is non-nil, active, unfenced, and belongs to owner.
func ValidateMaintenanceHold(hold MaintenanceHold, owner object.StoreID) error {
	if hold == nil {
		return &object.CapabilityUnavailableError{Capability: "maintenance-hold", Subject: "maintenance-hold"}
	}
	return hold.ValidateForStore(owner)
}

// ValidateGraphWriteHold validates that hold is live for owner and has a valid mode.
func ValidateGraphWriteHold(hold MaintenanceHold, owner object.StoreID) error {
	if err := ValidateMaintenanceHold(hold, owner); err != nil {
		return err
	}
	if !hold.Mode().Valid() {
		return &object.CapabilityUnavailableError{Capability: "maintenance-hold-mode", Subject: "graph-write"}
	}
	return nil
}

// NewMaintenanceLocker creates a new [MaintenanceLocker] associated with owner and lockName.
func NewMaintenanceLocker(owner object.StoreID, lockName string) *MaintenanceLocker {
	return &MaintenanceLocker{owner: owner, lockName: lockName, notifyCh: make(chan struct{})}
}

func (l *MaintenanceLocker) broadcastLocked() {
	close(l.notifyCh)
	l.notifyCh = make(chan struct{})
}

func (l *MaintenanceLocker) currentFenceEpoch() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fenceEpoch
}

// InvalidateFence increments the locker's fence generation, invalidating any
// previously issued holds.
func (l *MaintenanceLocker) InvalidateFence() {
	l.mu.Lock()
	l.fenceEpoch++
	l.broadcastLocked()
	l.mu.Unlock()
}

func (l *MaintenanceLocker) canAcquireLocked(mode MaintenanceLockMode) bool {
	if mode == LockShared {
		return !l.writerActive && l.waitingWriters == 0
	}
	return !l.writerActive && l.activeReaders == 0
}

func (l *MaintenanceLocker) grantLocked(mode MaintenanceLockMode) *maintenanceHold {
	if mode == LockShared {
		l.activeReaders++
	} else {
		l.writerActive = true
	}
	return &maintenanceHold{locker: l, owner: l.owner, mode: mode, fenceEpoch: l.fenceEpoch}
}

func (l *MaintenanceLocker) releaseHold(h *maintenanceHold) {
	h.mu.Lock()
	if h.released {
		h.mu.Unlock()
		return
	}
	h.released = true
	h.mu.Unlock()
	l.mu.Lock()
	if h.mode == LockShared {
		l.activeReaders--
	} else {
		l.writerActive = false
	}
	l.broadcastLocked()
	l.mu.Unlock()
}

// HeldInContext reports whether ctx already carries a hold from l.
func (l *MaintenanceLocker) HeldInContext(ctx context.Context) bool {
	return ctx != nil && ctx.Value(maintenanceContextKey{locker: l}) != nil
}

// Acquire acquires a maintenance hold of mode within waitBound, returning the
// hold, a child context carrying it, and an idempotent release function.
func (l *MaintenanceLocker) Acquire(ctx context.Context, mode MaintenanceLockMode, waitBound time.Duration) (MaintenanceHold, context.Context, func(), error) {
	if ctx == nil {
		panic("gc: nil context.Context is misuse")
	}
	if !mode.Valid() || waitBound < 0 {
		return nil, nil, nil, &InvalidOptionsError{Option: "maintenance-lock", Reason: "invalid lock mode or negative wait bound"}
	}
	if l.HeldInContext(ctx) {
		return nil, nil, nil, &object.LockHeldError{Lock: l.lockName}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	l.mu.Lock()
	if l.canAcquireLocked(mode) {
		hold := l.grantLocked(mode)
		l.mu.Unlock()
		return hold, context.WithValue(ctx, maintenanceContextKey{locker: l}, hold), func() { l.releaseHold(hold) }, nil
	}
	if waitBound == 0 {
		l.mu.Unlock()
		return nil, nil, nil, &object.LockHeldError{Lock: l.lockName}
	}
	if mode == LockExclusive {
		l.waitingWriters++
	}
	timer := time.NewTimer(waitBound)
	defer timer.Stop()
	cancelWait := func() {
		if mode == LockExclusive {
			l.waitingWriters--
			l.broadcastLocked()
		}
		l.mu.Unlock()
	}
	for {
		if sigErr := ctx.Err(); sigErr != nil {
			cancelWait()
			return nil, nil, nil, sigErr
		}
		if l.canAcquireLocked(mode) {
			break
		}
		ch := l.notifyCh
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			l.mu.Lock()
			cancelWait()
			return nil, nil, nil, ctx.Err()
		case <-timer.C:
			l.mu.Lock()
			cancelWait()
			return nil, nil, nil, &object.LockHeldError{Lock: l.lockName}
		case <-ch:
			l.mu.Lock()
		}
	}
	if mode == LockExclusive {
		l.waitingWriters--
	}
	hold := l.grantLocked(mode)
	l.mu.Unlock()
	return hold, context.WithValue(ctx, maintenanceContextKey{locker: l}, hold), func() { l.releaseHold(hold) }, nil
}

// Hold acquires a maintenance hold of mode within waitBound, invokes action
// with the held context and hold, and releases the hold on return.
func (l *MaintenanceLocker) Hold(ctx context.Context, mode MaintenanceLockMode, waitBound time.Duration, action func(ctx context.Context, hold MaintenanceHold) error) error {
	if action == nil {
		panic("gc: nil maintenance action is misuse")
	}
	hold, heldCtx, release, err := l.Acquire(ctx, mode, waitBound)
	if err != nil {
		return err
	}
	defer release()
	if err := heldCtx.Err(); err != nil {
		return err
	}
	return action(heldCtx, hold)
}
