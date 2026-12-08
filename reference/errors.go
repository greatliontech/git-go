package reference

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
)

func sameError(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// ErrorKind classifies reference-domain failures. Its Go type is distinct from
// [object.ErrorKind] so every reference-defined error kind is distinguishable
// from every object-store error kind via [errors.Is].
type ErrorKind string

// Reference-domain [ErrorKind] sentinels for classification via [errors.Is].
const (
	// ErrInvalidName indicates an invalid or unadmitted reference name.
	ErrInvalidName ErrorKind = "reference: invalid name"
	// ErrUnresolvable indicates a symbolic reference cycle or exceeded hop limit.
	ErrUnresolvable ErrorKind = "reference: unresolvable"
	// ErrCycle aliases [ErrUnresolvable] for symbolic reference cycle errors.
	ErrCycle ErrorKind = ErrUnresolvable
	// ErrNotExist indicates that a reference does not exist.
	ErrNotExist ErrorKind = "reference: does not exist"
	// ErrAlreadyExists indicates that an update expecting absence found an existing reference.
	ErrAlreadyExists ErrorKind = "reference: already exists"
	// ErrWrongOldValue indicates that a reference's stored value did not match [Update.Old].
	ErrWrongOldValue ErrorKind = "reference: wrong old value"
	// ErrInvalidNewValue indicates an invalid or inadmissible proposed [Value] or [NewState].
	ErrInvalidNewValue ErrorKind = "reference: invalid new value"
	// ErrExpectedSymbolic indicates that a symbolic precondition matched a direct reference.
	ErrExpectedSymbolic ErrorKind = "reference: expected symbolic"
	// ErrDuplicateUpdate indicates multiple updates in one batch targeting or logging the same reference.
	ErrDuplicateUpdate ErrorKind = "reference: duplicate update"
	// ErrNameConflict indicates a directory/file reference-name prefix conflict or refused transition.
	ErrNameConflict ErrorKind = "reference: name conflict"
	// ErrCaseConflict indicates a case-insensitive reference-name collision.
	ErrCaseConflict ErrorKind = "reference: case conflict"
	// ErrLockHeld indicates that a writer lock or coordination hold could not be acquired or maintained.
	ErrLockHeld ErrorKind = "reference: lock held"
	// ErrMigrationRefused indicates nil, identical, or format-mismatched migration stores.
	ErrMigrationRefused ErrorKind = "reference: migration refused"
	// ErrHookRefused indicates refusal by a [TransactionHook] during [PhasePreparing] or [PhasePrepared].
	ErrHookRefused ErrorKind = "reference: hook refused"
	// ErrOutcomeUnknown indicates uncertain crash durability after reaching a commit point.
	ErrOutcomeUnknown ErrorKind = "reference: outcome unknown"
	// ErrCorrupt indicates malformed or damaged reference or history storage bytes.
	ErrCorrupt ErrorKind = "reference: corrupt"
	// ErrStorageFailure indicates an underlying storage failure before a commit point was crossed.
	ErrStorageFailure ErrorKind = "reference: storage failure"
	// ErrCapabilityUnavailable indicates that an optional capability is not supported by the store.
	ErrCapabilityUnavailable ErrorKind = "reference: capability unavailable"
	// ErrInvalidOptions indicates an invalid or mutually exclusive option configuration.
	ErrInvalidOptions ErrorKind = "reference: invalid options"
)

// Error returns the diagnostic string of k.
func (k ErrorKind) Error() string { return string(k) }

// InvalidNameError reports that a supplied byte sequence is not an admitted reference name.
type InvalidNameError struct {
	Name   string
	Reason string
	Update *Update
	Index  int
}

// Error formats the invalid-name diagnostic.
func (e *InvalidNameError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("reference: invalid name %q: %s", e.Name, e.Reason)
	}
	return fmt.Sprintf("reference: invalid name %q", e.Name)
}

// Is reports whether target is [ErrInvalidName].
func (e *InvalidNameError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidName
}

// UnresolvableError reports a symbolic-reference cycle or exceeded hop limit.
type UnresolvableError struct {
	Start    Name
	Chain    []Name
	HopLimit int
	IsCycle  bool
	Update   *Update
	Index    int
}

// Error formats the unresolvable symbolic-reference diagnostic.
func (e *UnresolvableError) Error() string {
	if e.IsCycle {
		return fmt.Sprintf("reference: symbolic cycle resolving %q", e.Start)
	}
	return fmt.Sprintf("reference: symbolic depth exceeded (%d) resolving %q", e.HopLimit, e.Start)
}

// Is reports whether target is [ErrUnresolvable].
func (e *UnresolvableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnresolvable
}

// NotExistError reports that a read, resolution, or update expectation found no reference.
type NotExistError struct {
	Name   Name
	Update *Update
	Index  int
}

// Error formats the missing-reference diagnostic.
func (e *NotExistError) Error() string {
	return fmt.Sprintf("reference: %q does not exist", e.Name)
}

// Is reports whether target is [ErrNotExist].
func (e *NotExistError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNotExist
}

// AlreadyExistsError reports that an update expecting absence found an existing reference.
type AlreadyExistsError struct {
	Name    Name
	Found   Value
	Update  *Update
	Index   int
	Applied []Update
}

// Error formats the existing-reference conflict diagnostic.
func (e *AlreadyExistsError) Error() string {
	return fmt.Sprintf("reference: %q already exists (%s)", e.Name, e.Found)
}

// Is reports whether target is [ErrAlreadyExists].
func (e *AlreadyExistsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrAlreadyExists
}

// WrongOldValueError reports that an update's Old expectation mismatched the stored value.
type WrongOldValueError struct {
	Name     Name
	Expected Expectation
	Found    Value
	Update   *Update
	Index    int
}

// Error formats the old-value mismatch diagnostic.
func (e *WrongOldValueError) Error() string {
	return fmt.Sprintf("reference: %q has value %s, expected %s", e.Name, e.Found, e.Expected)
}

// Is reports whether target is [ErrWrongOldValue].
func (e *WrongOldValueError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrWrongOldValue
}

// ExpectedSymbolicError reports that an update expecting a symbolic target found a direct object ID.
type ExpectedSymbolicError struct {
	Name     Name
	Expected Name
	Found    Value
	Update   *Update
	Index    int
}

// Error formats the expected-symbolic mismatch diagnostic.
func (e *ExpectedSymbolicError) Error() string {
	return fmt.Sprintf("reference: %q is direct (%s), expected symbolic target %q", e.Name, e.Found, e.Expected)
}

// Is reports whether target is [ErrExpectedSymbolic].
func (e *ExpectedSymbolicError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrExpectedSymbolic
}

// InvalidNewValueError reports an inadmissible proposed value for a reference update.
type InvalidNewValueError struct {
	Name   Name
	Value  Value
	Reason string
	Update *Update
	Index  int
}

// Error formats the invalid-new-value diagnostic.
func (e *InvalidNewValueError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("reference: invalid new value for %q: %s", e.Name, e.Reason)
	}
	return fmt.Sprintf("reference: invalid new value for %q", e.Name)
}

// Is reports whether target is [ErrInvalidNewValue].
func (e *InvalidNewValueError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidNewValue
}

// DuplicateUpdateError reports two updates in one batch targeting or logging the same reference.
type DuplicateUpdateError struct {
	Target      Name
	FirstIndex  int
	SecondIndex int
	Reason      string
	Update      *Update
}

// Error formats the duplicate-update diagnostic.
func (e *DuplicateUpdateError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("reference: duplicate update for %q (indices %d and %d): %s", e.Target, e.FirstIndex, e.SecondIndex, e.Reason)
	}
	return fmt.Sprintf("reference: duplicate update for %q (indices %d and %d)", e.Target, e.FirstIndex, e.SecondIndex)
}

// Is reports whether target is [ErrDuplicateUpdate].
func (e *DuplicateUpdateError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrDuplicateUpdate
}

// NameConflictError reports a directory/file reference-name prefix conflict or refused transition.
type NameConflictError struct {
	Name        Name
	Conflicting Name
	Reason      string
	Update      *Update
	Index       int
	Applied     []Update
}

// Error formats the name-conflict diagnostic.
func (e *NameConflictError) Error() string {
	if e.Conflicting.String() != "" {
		return fmt.Sprintf("reference: name conflict between %q and %q", e.Name, e.Conflicting)
	}
	return fmt.Sprintf("reference: name conflict on %q: %s", e.Name, e.Reason)
}

// Is reports whether target is [ErrNameConflict].
func (e *NameConflictError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNameConflict
}

// CaseConflictError reports a case-insensitive reference-name collision.
type CaseConflictError struct {
	Name        Name
	Conflicting Name
	Update      *Update
	Index       int
	Applied     []Update
}

// Error formats the case-conflict diagnostic.
func (e *CaseConflictError) Error() string {
	return fmt.Sprintf("reference: case conflict between %q and %q", e.Name, e.Conflicting)
}

// Is reports whether target is [ErrCaseConflict].
func (e *CaseConflictError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCaseConflict
}

// LockHeldError reports that a writer lock or path obstruction did not clear within its wait bound.
type LockHeldError struct {
	Resource string
	Path     string
	Name     Name
	Update   *Update
	Index    int
	Applied  []Update
	Cause    error
}

// Error formats the lock-held diagnostic.
func (e *LockHeldError) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("reference: lock held at %q", e.Path)
	}
	return fmt.Sprintf("reference: lock held for %q", e.Resource)
}

// Is reports whether target is [ErrLockHeld].
func (e *LockHeldError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLockHeld
}

// Unwrap returns the underlying lock cause, if any.
func (e *LockHeldError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CorruptError reports malformed or damaged reference or history storage bytes.
type CorruptError struct {
	Location string
	Detail   string
	Cause    error
}

// Error formats the corruption diagnostic.
func (e *CorruptError) Error() string {
	switch {
	case e.Location != "" && e.Detail != "":
		return fmt.Sprintf("reference: corrupt at %q: %s", e.Location, e.Detail)
	case e.Location != "" && e.Cause != nil:
		return fmt.Sprintf("reference: corrupt at %q: %v", e.Location, e.Cause)
	case e.Location != "":
		return fmt.Sprintf("reference: corrupt at %q", e.Location)
	case e.Detail != "":
		return fmt.Sprintf("reference: corrupt: %s", e.Detail)
	case e.Cause != nil:
		return fmt.Sprintf("reference: corrupt: %v", e.Cause)
	default:
		return string(ErrCorrupt)
	}
}

// Is reports whether target is [ErrCorrupt].
func (e *CorruptError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCorrupt
}

// Unwrap returns the underlying corruption cause, if any.
func (e *CorruptError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CapabilityUnavailableError reports that a requested optional capability is
// not supported by the target reference store.
type CapabilityUnavailableError struct {
	Capability string
	Subject    string
}

// Error formats the unavailable-capability diagnostic.
func (e *CapabilityUnavailableError) Error() string {
	if e.Subject != "" {
		return fmt.Sprintf("reference: capability %q unavailable on %s", e.Capability, e.Subject)
	}
	return fmt.Sprintf("reference: capability %q unavailable", e.Capability)
}

// Is reports whether target is [ErrCapabilityUnavailable].
func (e *CapabilityUnavailableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCapabilityUnavailable
}

// OutcomeUnknownError reports that a write or maintenance operation reached a
// commit point whose crash durability could not be confirmed (such as a failed
// directory fsync after a rename or unlink).
type OutcomeUnknownError struct {
	Subject    string
	Cause      error
	CleanupErr error
}

// Error formats the uncertain-durability diagnostic.
func (e *OutcomeUnknownError) Error() string {
	if e.CleanupErr != nil {
		return fmt.Sprintf("reference: outcome unknown for %q: %v (cleanup: %v)", e.Subject, e.Cause, e.CleanupErr)
	}
	return fmt.Sprintf("reference: outcome unknown for %q: %v", e.Subject, e.Cause)
}

// Is reports whether target is [ErrOutcomeUnknown].
func (e *OutcomeUnknownError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutcomeUnknown
}

// Unwrap returns any underlying durability and cleanup errors.
func (e *OutcomeUnknownError) Unwrap() []error {
	if e == nil {
		return nil
	}

	var out []error
	if e.Cause != nil {
		out = append(out, e.Cause)
	}
	if e.CleanupErr != nil {
		out = append(out, e.CleanupErr)
	}
	return out
}

// StorageFailureError reports an underlying storage I/O or filesystem failure
// before a commit point was crossed.
type StorageFailureError struct {
	Path       string
	Op         string
	Err        error
	PriorErr   error
	CleanupErr error
}

// Error formats the storage-failure diagnostic.
func (e *StorageFailureError) Error() string {
	if e.CleanupErr != nil && e.PriorErr != nil {
		if e.Path != "" && e.Op != "" {
			return fmt.Sprintf("reference: storage failure (%s %q): %v (cleanup failed: %v)", e.Op, e.Path, e.PriorErr, e.CleanupErr)
		}
		if e.Path != "" {
			return fmt.Sprintf("reference: storage failure at %q: %v (cleanup failed: %v)", e.Path, e.PriorErr, e.CleanupErr)
		}
		return fmt.Sprintf("reference: storage failure: %v (cleanup failed: %v)", e.PriorErr, e.CleanupErr)
	}
	if e.CleanupErr != nil && e.Err == nil {
		if e.Path != "" && e.Op != "" {
			return fmt.Sprintf("reference: storage cleanup failure (%s %q): %v", e.Op, e.Path, e.CleanupErr)
		}
		if e.Path != "" {
			return fmt.Sprintf("reference: storage cleanup failure at %q: %v", e.Path, e.CleanupErr)
		}
		return fmt.Sprintf("reference: storage cleanup failure: %v", e.CleanupErr)
	}
	switch {
	case e.Path != "" && e.Op != "" && e.Err != nil:
		return fmt.Sprintf("reference: storage failure (%s %q): %v", e.Op, e.Path, e.Err)
	case e.Path != "" && e.Err != nil:
		return fmt.Sprintf("reference: storage failure at %q: %v", e.Path, e.Err)
	case e.Op != "" && e.Err != nil:
		return fmt.Sprintf("reference: storage failure (%s): %v", e.Op, e.Err)
	case e.Path != "":
		return fmt.Sprintf("reference: storage failure at %q", e.Path)
	default:
		return fmt.Sprintf("reference: storage failure: %v", e.Err)
	}
}

// Is reports whether target is [ErrStorageFailure].
func (e *StorageFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStorageFailure
}

// Unwrap returns any underlying primary, secondary, and cleanup errors.
func (e *StorageFailureError) Unwrap() []error {
	if e == nil {
		return nil
	}

	var out []error
	if e.PriorErr != nil {
		out = append(out, e.PriorErr)
	}
	if e.Err != nil && !sameError(e.Err, e.PriorErr) {
		out = append(out, e.Err)
	}
	if e.CleanupErr != nil {
		out = append(out, e.CleanupErr)
	}
	return out
}

// BatchOutcomeUnknownError reports uncertain crash durability on a batch, carrying known applied updates.
type BatchOutcomeUnknownError struct {
	Subject string
	Update  *Update
	Index   int
	Applied []Update
	Cause   error
}

// Error formats the batch uncertain-durability diagnostic.
func (e *BatchOutcomeUnknownError) Error() string {
	return fmt.Sprintf("reference: outcome unknown for %q: %v", e.Subject, e.Cause)
}

// Is reports whether target is [ErrOutcomeUnknown].
func (e *BatchOutcomeUnknownError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutcomeUnknown
}

// Unwrap returns the underlying durability error.
func (e *BatchOutcomeUnknownError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// BatchStorageFailureError reports an underlying storage failure during a batch
// (such as an obstructing non-reference entry during stepwise creation),
// carrying the obstructing path, failing update, and any updates already applied.
type BatchStorageFailureError struct {
	Path    string
	Update  *Update
	Index   int
	Applied []Update
	Cause   error
}

// Error formats the batch storage-failure diagnostic.
func (e *BatchStorageFailureError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("reference: storage failure at %q: %v", e.Path, e.Cause)
	}
	return fmt.Sprintf("reference: storage failure at %q", e.Path)
}

// Is reports whether target is [ErrStorageFailure].
func (e *BatchStorageFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStorageFailure
}

// Unwrap returns the underlying storage failure cause.
func (e *BatchStorageFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// MigrationRefusedError reports nil, identical, or format-mismatched migration stores.
type MigrationRefusedError struct {
	Reason string
}

// Error formats the refused-migration diagnostic.
func (e *MigrationRefusedError) Error() string {
	return fmt.Sprintf("reference: migration refused: %s", e.Reason)
}

// Is reports whether target is [ErrMigrationRefused].
func (e *MigrationRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMigrationRefused
}

// HookRefusedError reports refusal by a preparing or prepared TransactionHook.
type HookRefusedError struct {
	Phase           TransactionPhase
	Reason          string
	Cause           error
	NotificationErr error
}

// Error formats the hook-refusal diagnostic.
func (e *HookRefusedError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("reference: transaction callback refused at %s: %s", e.Phase, e.Reason)
	}
	return fmt.Sprintf("reference: transaction callback refused at %s: %v", e.Phase, e.Cause)
}

// Is reports whether target is [ErrHookRefused].
func (e *HookRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrHookRefused
}

// Unwrap returns the error returned by the refusing [TransactionHook].
func (e *HookRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// BatchIndexedError is implemented by external batch-indexed error types
// (such as reflog.InvalidHistoryEntryError) so [RemapBatchError] remaps their
// batch index and Update pointer without package reference importing subpackages.
type BatchIndexedError interface {
	error
	RemapBatchIndex(mapIdx func(int) int, mapUpdate func(mapped int, cur *Update) *Update) error
}

// RemapBatchError clones any batch-indexed error in err, mapping sub-batch
// indices via mapIdx and updating its Update pointer via mapUpdate. Non-batch
// errors and nil are returned unchanged.
func RemapBatchError(err error, mapIdx func(int) int, mapUpdate func(mapped int, cur *Update) *Update) error {
	if bi, ok := err.(BatchIndexedError); ok {
		return bi.RemapBatchIndex(mapIdx, mapUpdate)
	}
	switch e := err.(type) {
	case *InvalidNameError:
		cp := *e
		cp.Index = mapIdx(cp.Index)
		cp.Update = mapUpdate(cp.Index, cp.Update)
		return &cp
	case *UnresolvableError:
		cp := *e
		cp.Index = mapIdx(cp.Index)
		cp.Update = mapUpdate(cp.Index, cp.Update)
		return &cp
	case *NotExistError:
		cp := *e
		cp.Index = mapIdx(cp.Index)
		cp.Update = mapUpdate(cp.Index, cp.Update)
		return &cp
	case *AlreadyExistsError:
		cp := *e
		cp.Index = mapIdx(cp.Index)
		cp.Update = mapUpdate(cp.Index, cp.Update)
		cp.Applied = slices.Clone(cp.Applied)
		return &cp
	case *WrongOldValueError:
		cp := *e
		cp.Index = mapIdx(cp.Index)
		cp.Update = mapUpdate(cp.Index, cp.Update)
		return &cp
	case *ExpectedSymbolicError:
		cp := *e
		cp.Index = mapIdx(cp.Index)
		cp.Update = mapUpdate(cp.Index, cp.Update)
		return &cp
	case *InvalidNewValueError:
		cp := *e
		cp.Index = mapIdx(cp.Index)
		cp.Update = mapUpdate(cp.Index, cp.Update)
		return &cp
	case *DuplicateUpdateError:
		cp := *e
		cp.FirstIndex = mapIdx(e.FirstIndex)
		cp.SecondIndex = mapIdx(e.SecondIndex)
		cp.Update = mapUpdate(cp.SecondIndex, cp.Update)
		return &cp
	case *NameConflictError:
		cp := *e
		cp.Index = mapIdx(cp.Index)
		cp.Update = mapUpdate(cp.Index, cp.Update)
		cp.Applied = slices.Clone(cp.Applied)
		return &cp
	case *CaseConflictError:
		cp := *e
		cp.Index = mapIdx(cp.Index)
		cp.Update = mapUpdate(cp.Index, cp.Update)
		cp.Applied = slices.Clone(cp.Applied)
		return &cp
	case *LockHeldError:
		cp := *e
		cp.Index = mapIdx(cp.Index)
		cp.Update = mapUpdate(cp.Index, cp.Update)
		cp.Applied = slices.Clone(cp.Applied)
		return &cp
	case *BatchOutcomeUnknownError:
		cp := *e
		cp.Index = mapIdx(cp.Index)
		cp.Update = mapUpdate(cp.Index, cp.Update)
		cp.Applied = slices.Clone(cp.Applied)
		return &cp
	case *BatchStorageFailureError:
		cp := *e
		cp.Index = mapIdx(cp.Index)
		cp.Update = mapUpdate(cp.Index, cp.Update)
		cp.Applied = slices.Clone(cp.Applied)
		return &cp
	default:
		return err
	}
}

// AttachBatchError attaches batch update index, cloned Update, and applied-update
// slices onto lock-held, outcome-unknown, and storage-failure operational errors
// encountered during batch preparation or publication.
func AttachBatchError(
	err error,
	updates []Update,
	failIdx int,
	applied []Update,
	defaultPath string,
) error {
	var uPtr *Update
	if failIdx >= 0 && failIdx < len(updates) {
		uPtr = CloneUpdatePtr(updates[failIdx])
	}
	var lh *LockHeldError
	if errors.As(err, &lh) {
		cp := *lh
		if cp.Update == nil && uPtr != nil {
			cp.Update = uPtr
			cp.Index = failIdx
			if cp.Name.IsZero() {
				cp.Name = updates[failIdx].Name
			}
		}
		if len(applied) > 0 && len(cp.Applied) == 0 {
			cp.Applied = slices.Clone(applied)
		}
		return &cp
	}
	if errors.Is(err, ErrOutcomeUnknown) {
		return &BatchOutcomeUnknownError{
			Subject: defaultPath,
			Update:  uPtr,
			Index:   failIdx,
			Applied: slices.Clone(applied),
			Cause:   err,
		}
	}
	if errors.Is(err, ErrStorageFailure) && uPtr != nil {
		return &BatchStorageFailureError{
			Path:    defaultPath,
			Update:  uPtr,
			Index:   failIdx,
			Applied: slices.Clone(applied),
			Cause:   err,
		}
	}
	return err
}

// InvalidOptionsError reports an invalid or mutually exclusive reference option.
type InvalidOptionsError struct {
	Option string
	Value  string
	Reason string
}

// Error formats the invalid-option diagnostic.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	if e.Option != "" && e.Value != "" && e.Reason != "" {
		return fmt.Sprintf("reference: invalid option %s (%s): %s", e.Option, e.Value, e.Reason)
	}
	if e.Option != "" && e.Reason != "" {
		return fmt.Sprintf("reference: invalid option %s: %s", e.Option, e.Reason)
	}
	if e.Option != "" && e.Value != "" {
		return fmt.Sprintf("reference: invalid option %s (%s)", e.Option, e.Value)
	}
	if e.Option != "" {
		return fmt.Sprintf("reference: invalid option %s", e.Option)
	}
	return ErrInvalidOptions.Error()
}

// Is reports whether target is [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}
