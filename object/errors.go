package object

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
)

// ErrorKind classifies errors returned by the object package and its store bricks.
type ErrorKind string

// PhysicalSubjectKind classifies the physical storage artifact a verification
// finding or storage/decode error originates from, independent of filename
// extensions.
type PhysicalSubjectKind uint8

const (
	// PhysicalSubjectUnset is the zero-value unset [PhysicalSubjectKind].
	PhysicalSubjectUnset PhysicalSubjectKind = iota
	// PhysicalSubjectLooseObject identifies a loose object file.
	PhysicalSubjectLooseObject
	// PhysicalSubjectPackData identifies a `.pack` packfile data stream.
	PhysicalSubjectPackData
	// PhysicalSubjectPackIndex identifies a `.idx` pack index file.
	PhysicalSubjectPackIndex
	// PhysicalSubjectReverseIndex identifies a `.rev` pack reverse index file.
	PhysicalSubjectReverseIndex
	// PhysicalSubjectCruftTimes identifies a `.mtimes` cruft pack mtime sidecar.
	PhysicalSubjectCruftTimes
	// PhysicalSubjectMultiPackIndex identifies a multi-pack-index (`MIDX`) file.
	PhysicalSubjectMultiPackIndex
)

// String returns the canonical hyphenated name of k, or "" when unset or unknown.
func (k PhysicalSubjectKind) String() string {
	switch k {
	case PhysicalSubjectLooseObject:
		return "loose-object"
	case PhysicalSubjectPackData:
		return "pack-data"
	case PhysicalSubjectPackIndex:
		return "pack-index"
	case PhysicalSubjectReverseIndex:
		return "reverse-index"
	case PhysicalSubjectCruftTimes:
		return "cruft-times"
	case PhysicalSubjectMultiPackIndex:
		return "multi-pack-index"
	default:
		return ""
	}
}

const (
	// ErrCapabilityUnavailable matches [*CapabilityUnavailableError].
	ErrCapabilityUnavailable ErrorKind = "capability unavailable"
	// ErrCallbackFailed matches [*CallbackFailedError].
	ErrCallbackFailed ErrorKind = "callback failed"
	// ErrOutcomeUnknown matches [*OutcomeUnknownError].
	ErrOutcomeUnknown ErrorKind = "outcome unknown"
	// ErrInvalidKind matches [*InvalidKindError].
	ErrInvalidKind ErrorKind = "object: invalid object kind"
	// ErrInvalidID matches [*InvalidIDError].
	ErrInvalidID ErrorKind = "object: invalid object id"
	// ErrFormatMismatch matches [*FormatMismatchError].
	ErrFormatMismatch ErrorKind = "object: hash format mismatch"
	// ErrInvalidLookupArgument matches [*InvalidLookupArgumentError].
	ErrInvalidLookupArgument ErrorKind = "object: invalid lookup argument"
	// ErrInvalidPrefix matches [*InvalidPrefixError].
	ErrInvalidPrefix ErrorKind = "object: invalid object id prefix"
	// ErrNotFound matches [*MissingObjectError].
	ErrNotFound ErrorKind = "object: not found"
	// ErrAmbiguousPrefix matches [*AmbiguousPrefixError].
	ErrAmbiguousPrefix ErrorKind = "object: ambiguous object id prefix"
	// ErrLengthOutOfRange matches [*LengthOutOfRangeError].
	ErrLengthOutOfRange ErrorKind = "object: length out of range"
	// ErrLengthMismatch matches [*LengthMismatchError].
	ErrLengthMismatch ErrorKind = "object: length mismatch"
	// ErrInvalidContentRead matches [*InvalidContentReadError].
	ErrInvalidContentRead ErrorKind = "object: invalid content read"
	// ErrCollisionDetected matches [*CollisionDetectedError].
	ErrCollisionDetected ErrorKind = "object: sha1 collision detected"
	// ErrUnexpectedObjectType matches [*UnexpectedObjectTypeError].
	ErrUnexpectedObjectType ErrorKind = "object: unexpected object type"
	// ErrMalformedObject matches [*MalformedObjectError].
	ErrMalformedObject ErrorKind = "object: malformed object"
	// ErrMissingField matches [*MissingFieldError].
	ErrMissingField ErrorKind = "object: missing field"
	// ErrDuplicateField matches [*DuplicateFieldError].
	ErrDuplicateField ErrorKind = "object: duplicate field"
	// ErrTimeOutOfRange matches [*TimeOutOfRangeError].
	ErrTimeOutOfRange ErrorKind = "object: time out of range"
	// ErrCorrupt matches [*CorruptError].
	ErrCorrupt ErrorKind = "object: corrupt"
	// ErrStorageFailure matches [*StorageFailureError].
	ErrStorageFailure ErrorKind = "object: storage failure"
	// ErrStale matches [*StaleError].
	ErrStale ErrorKind = "object: stale stream"
	// ErrInvalidAbbrevOptions matches [*InvalidAbbrevOptionsError].
	ErrInvalidAbbrevOptions ErrorKind = "object: invalid abbrev options"
	// ErrSizeOutOfRange matches [*SizeOutOfRangeError].
	ErrSizeOutOfRange ErrorKind = "object: size out of range"
	// ErrInvalidObject matches [*InvalidObjectError].
	ErrInvalidObject ErrorKind = "object: invalid object"
	// ErrIDCollision matches [*IDCollisionError].
	ErrIDCollision ErrorKind = "object: id collision"
	// ErrLockHeld matches [*LockHeldError].
	ErrLockHeld ErrorKind = "object: lock held"
	// ErrOutsideRoot matches [*OutsideRootError].
	ErrOutsideRoot ErrorKind = "path outside root"
)

type (
	// CapabilityUnavailableError reports that an optional store or object capability is unavailable.
	CapabilityUnavailableError struct {
		Capability, Subject, RequestedSemantics string
		AvailableProviders                      []string
	}
	// CallbackFailedError wraps an error returned by a caller-supplied callback.
	CallbackFailedError struct {
		Callback, Subject string
		Cause             error
	}
	// OutcomeUnknownError reports a late failure after an atomic publication rename may have taken effect.
	OutcomeUnknownError struct {
		Subject         string
		RenameCompleted bool
		Cause           error
	}
	// InvalidKindError reports an unrecognized or invalid [Kind].
	InvalidKindError struct {
		ID   ID
		Kind Kind
	}
	// InvalidIDError reports an invalid [Format] or malformed object [ID] encoding.
	InvalidIDError struct{ Format Format }
	// FormatMismatchError reports a hash [Format] mismatch between an object or ID and a target format.
	FormatMismatchError struct {
		Expected, Actual Format
		ID               ID
	}
	// InvalidLookupArgumentError reports an unset or null [ID] supplied to an object lookup.
	InvalidLookupArgumentError struct{ ID ID }
	// InvalidPrefixError reports a non-hexadecimal, too-short, or overlong object ID prefix.
	InvalidPrefixError struct {
		Format Format
		Prefix string
	}
	// MissingObjectError reports that an object [ID] (or delta BaseID) is absent from the store.
	MissingObjectError struct{ ID, BaseID ID }
	// AmbiguousPrefixError reports that an object ID prefix matched multiple distinct objects.
	AmbiguousPrefixError struct {
		Prefix     string
		Candidates []ID
	}
	// LengthOutOfRangeError reports a negative or unencodable object byte length.
	LengthOutOfRangeError struct {
		ID, BaseID ID
		Kind       Kind
		Length     int64
	}
	// LengthMismatchError reports that a content stream yielded fewer or more bytes than declared.
	LengthMismatchError struct{ Declared, Actual uint64 }
	// InvalidContentReadError reports an [io.Reader] returning an out-of-bounds byte count.
	InvalidContentReadError struct{ Count, BufferSize int }
	// CollisionDetectedError reports that SHA-1DC detected a shattered-prefix collision attack.
	CollisionDetectedError struct{ ID, BaseID, SHA1 ID }
	// UnexpectedObjectTypeError reports that a resolved object's [Kind] differs from the expected kind.
	UnexpectedObjectTypeError struct {
		ID               ID
		Expected, Actual Kind
	}
	// MalformedObjectError reports a syntactic wire-format violation in a tree, commit, or tag payload.
	MalformedObjectError struct {
		ID            ID
		Field, Detail string
		Offset        uint64
	}
	// MissingFieldError reports that a required commit or tag header field is absent.
	MissingFieldError struct{ Field string }
	// DuplicateFieldError reports that a single-valued commit or tag header appeared multiple times.
	DuplicateFieldError struct {
		Field   string
		Offsets []uint64
	}
	// TimeOutOfRangeError reports a [RecordedTime] whose UTC offset exceeds [MaxOffsetMinutes] in magnitude.
	TimeOutOfRangeError struct {
		Seconds       int64
		OffsetMinutes int
	}
	// CorruptError reports damaged or inconsistent stored object framing, compression, or digest data.
	CorruptError struct {
		ID, BaseID       ID
		DeclaredType     []byte
		Location, Detail string
		Subject          PhysicalSubjectKind
		TypeUnavailable  bool
	}
	// StorageFailureError reports an I/O or lockfile failure in an object store brick.
	StorageFailureError struct {
		ID, BaseID        ID
		Location          string
		Subject           PhysicalSubjectKind
		Cause, PriorCause error
	}
	// StaleError reports that a backing pack or loose stream was invalidated by concurrent maintenance.
	StaleError struct {
		ID, BaseID ID
		Detail     string
	}
	// SizeOutOfRangeError reports a stored object header size exceeding platform or format limits.
	SizeOutOfRangeError struct {
		ID           ID
		Digits       string
		MaxSupported uint64
	}
	// InvalidObjectError reports a structural or policy violation on a constructed or admitted object.
	InvalidObjectError struct {
		ID                   ID
		Check, Field, Detail string
		Offset               uint64
	}
	// IDCollisionError reports two objects sharing an [ID] whose kind, size, or payload bytes differ.
	IDCollisionError struct {
		ID                       ID
		ExpectedKind, ActualKind Kind
	}
	// LockHeldError reports that an exclusive object-store lock is already held.
	LockHeldError struct{ Lock string }
	// OutsideRootError reports that a path component escapes or is invalid for a confined root-tree walk.
	OutsideRootError struct {
		Component string
		Position  int
	}
	wrappedCopyError struct{ outer, inner error }
	joinedCopyError  struct {
		outer             error
		oldChildren, errs []error
	}
)

// Error implements error for [ErrorKind] sentinels.
func (k ErrorKind) Error() string { return string(k) }

// Error formats the unavailable capability diagnostic.
func (e *CapabilityUnavailableError) Error() string {
	if e == nil {
		return ErrCapabilityUnavailable.Error()
	}
	return fmt.Sprintf("capability unavailable: %s", e.Capability)
}

// Is reports whether t matches [ErrCapabilityUnavailable].
func (e *CapabilityUnavailableError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrCapabilityUnavailable
}

// Error formats the callback failure diagnostic.
func (e *CallbackFailedError) Error() string {
	if e == nil {
		return ErrCallbackFailed.Error()
	}
	return fmt.Sprintf("callback %q failed: %v", e.Callback, e.Cause)
}

// Is reports whether t matches [ErrCallbackFailed].
func (e *CallbackFailedError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrCallbackFailed
}

// Unwrap returns the underlying non-cancellation, non-EOF, non-conflicting cause, if any.
func (e *CallbackFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return unwrapNonConflictingCause(e.Cause, ErrCallbackFailed)
}

// RewriteInner returns a shallow copy of e with Cause replaced by inner.
func (e *CallbackFailedError) RewriteInner(inner error) error {
	if e == nil {
		return nil
	}
	cp := *e
	cp.Cause = inner
	return &cp
}

// Error formats the ambiguous publication outcome diagnostic.
func (e *OutcomeUnknownError) Error() string {
	if e == nil {
		return ErrOutcomeUnknown.Error()
	}
	return fmt.Sprintf("outcome unknown for %q: %v", e.Subject, e.Cause)
}

// Is reports whether t matches [ErrOutcomeUnknown].
func (e *OutcomeUnknownError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrOutcomeUnknown
}

// Unwrap returns the underlying non-cancellation, non-EOF, non-conflicting cause, if any.
func (e *OutcomeUnknownError) Unwrap() error {
	if e == nil {
		return nil
	}
	return unwrapNonConflictingCause(e.Cause, ErrOutcomeUnknown)
}

// RewriteInner returns a shallow copy of e with Cause replaced by inner.
func (e *OutcomeUnknownError) RewriteInner(inner error) error {
	if e == nil {
		return nil
	}
	cp := *e
	cp.Cause = inner
	return &cp
}

// Error formats the invalid object kind diagnostic.
func (e *InvalidKindError) Error() string {
	if e == nil {
		return ErrInvalidKind.Error()
	}
	return fmt.Sprintf("invalid object kind: %d (%s)", e.Kind, e.Kind)
}

// Is reports whether t matches [ErrInvalidKind].
func (e *InvalidKindError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrInvalidKind
}

// Error formats the invalid object ID diagnostic.
func (e *InvalidIDError) Error() string {
	if e == nil {
		return ErrInvalidID.Error()
	}
	if e.Format.Valid() {
		return fmt.Sprintf("invalid %s object id", e.Format)
	}
	return "object: invalid object id"
}

// Is reports whether t matches [ErrInvalidID].
func (e *InvalidIDError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrInvalidID
}

// Error formats the hash format mismatch diagnostic.
func (e *FormatMismatchError) Error() string {
	if e == nil {
		return ErrFormatMismatch.Error()
	}
	return fmt.Sprintf("hash format mismatch: expected %s, got %s", e.Expected, e.Actual)
}

// Is reports whether t matches [ErrFormatMismatch].
func (e *FormatMismatchError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrFormatMismatch
}

// Error formats the invalid lookup argument diagnostic.
func (e *InvalidLookupArgumentError) Error() string {
	if e == nil {
		return ErrInvalidLookupArgument.Error()
	}
	if e.ID.IsSet() {
		return fmt.Sprintf("invalid lookup argument: %s null object id", e.ID.Format())
	}
	return "invalid lookup argument: unset object id"
}

// Is reports whether t matches [ErrInvalidLookupArgument].
func (e *InvalidLookupArgumentError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrInvalidLookupArgument
}

// Error formats the invalid object ID prefix diagnostic.
func (e *InvalidPrefixError) Error() string {
	if e == nil {
		return ErrInvalidPrefix.Error()
	}
	return fmt.Sprintf("invalid %s object id prefix %q", e.Format, e.Prefix)
}

// Is reports whether t matches [ErrInvalidPrefix].
func (e *InvalidPrefixError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrInvalidPrefix
}

// Error formats the missing object diagnostic.
func (e *MissingObjectError) Error() string {
	if e == nil {
		return ErrNotFound.Error()
	}
	return fmt.Sprintf("object not found: %s", e.ID)
}

// Is reports whether t matches [ErrNotFound].
func (e *MissingObjectError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrNotFound
}

// Error formats the ambiguous object ID prefix diagnostic.
func (e *AmbiguousPrefixError) Error() string {
	if e == nil {
		return ErrAmbiguousPrefix.Error()
	}
	return fmt.Sprintf("ambiguous object id prefix %q (%d matches)", e.Prefix, len(e.Candidates))
}

// Is reports whether t matches [ErrAmbiguousPrefix].
func (e *AmbiguousPrefixError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrAmbiguousPrefix
}

// Error formats the out-of-range object length diagnostic.
func (e *LengthOutOfRangeError) Error() string {
	if e == nil {
		return ErrLengthOutOfRange.Error()
	}
	return fmt.Sprintf("object length out of range for %s: %d", e.Kind, e.Length)
}

// Is reports whether t matches [ErrLengthOutOfRange].
func (e *LengthOutOfRangeError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrLengthOutOfRange
}

// Error formats the content length mismatch diagnostic.
func (e *LengthMismatchError) Error() string {
	if e == nil {
		return ErrLengthMismatch.Error()
	}
	return fmt.Sprintf("object content length mismatch: declared %d, read %d", e.Declared, e.Actual)
}

// Is reports whether t matches [ErrLengthMismatch].
func (e *LengthMismatchError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrLengthMismatch
}

// Error formats the invalid content read count diagnostic.
func (e *InvalidContentReadError) Error() string {
	if e == nil {
		return ErrInvalidContentRead.Error()
	}
	return fmt.Sprintf("invalid content read count %d for buffer of %d bytes", e.Count, e.BufferSize)
}

// Is reports whether t matches [ErrInvalidContentRead].
func (e *InvalidContentReadError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrInvalidContentRead
}

// Error formats the SHA-1 collision attack diagnostic.
func (e *CollisionDetectedError) Error() string {
	if e == nil {
		return ErrCollisionDetected.Error()
	}
	return fmt.Sprintf("sha1 collision attack detected for digest %s", e.SHA1)
}

// Is reports whether t matches [ErrCollisionDetected].
func (e *CollisionDetectedError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrCollisionDetected
}

// Error formats the unexpected object kind diagnostic.
func (e *UnexpectedObjectTypeError) Error() string {
	if e == nil {
		return ErrUnexpectedObjectType.Error()
	}
	return fmt.Sprintf("unexpected object kind: expected %s, got %s", e.Expected, e.Actual)
}

// Is reports whether t matches [ErrUnexpectedObjectType].
func (e *UnexpectedObjectTypeError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrUnexpectedObjectType
}

// Error formats the malformed object diagnostic.
func (e *MalformedObjectError) Error() string {
	if e == nil {
		return ErrMalformedObject.Error()
	}
	return fmt.Sprintf("malformed object %s at offset %d: %s", e.Field, e.Offset, e.Detail)
}

// Is reports whether t matches [ErrMalformedObject].
func (e *MalformedObjectError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrMalformedObject
}

// Error formats the missing header field diagnostic.
func (e *MissingFieldError) Error() string {
	if e == nil {
		return ErrMissingField.Error()
	}
	return fmt.Sprintf("missing object field: %s", e.Field)
}

// Is reports whether t matches [ErrMissingField].
func (e *MissingFieldError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrMissingField
}

// Error formats the duplicate header field diagnostic.
func (e *DuplicateFieldError) Error() string {
	if e == nil {
		return ErrDuplicateField.Error()
	}
	return fmt.Sprintf("duplicate object field %s at offsets %v", e.Field, e.Offsets)
}

// Is reports whether t matches [ErrDuplicateField].
func (e *DuplicateFieldError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrDuplicateField
}

// Error formats the out-of-range recorded time diagnostic.
func (e *TimeOutOfRangeError) Error() string {
	if e == nil {
		return ErrTimeOutOfRange.Error()
	}
	return fmt.Sprintf("recorded time out of range: seconds=%d offsetMinutes=%d", e.Seconds, e.OffsetMinutes)
}

// Is reports whether t matches [ErrTimeOutOfRange].
func (e *TimeOutOfRangeError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrTimeOutOfRange
}

// Error formats the corrupt object or storage artifact diagnostic.
func (e *CorruptError) Error() string {
	if e == nil {
		return ErrCorrupt.Error()
	}
	if e.Location != "" && !e.ID.IsSet() {
		return fmt.Sprintf("corrupt %s: %s", e.Location, e.Detail)
	}
	return fmt.Sprintf("corrupt object %s: %s", e.ID, e.Detail)
}

// Is reports whether t matches [ErrCorrupt].
func (e *CorruptError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrCorrupt
}

// Error formats the object storage failure diagnostic.
func (e *StorageFailureError) Error() string {
	if e == nil {
		return ErrStorageFailure.Error()
	}
	if e.Location != "" && e.PriorCause != nil {
		return fmt.Sprintf("object storage failure at %q: %v (prior cause: %v)", e.Location, e.Cause, e.PriorCause)
	}
	if e.Location != "" {
		return fmt.Sprintf("object storage failure at %q: %v", e.Location, e.Cause)
	}
	return fmt.Sprintf("object storage failure for %s: %v", e.ID, e.Cause)
}

// Is reports whether t matches [ErrStorageFailure].
func (e *StorageFailureError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrStorageFailure
}

// Unwrap returns any underlying non-cancellation, non-EOF, non-conflicting
// primary and secondary causes.
func (e *StorageFailureError) Unwrap() []error {
	if e == nil {
		return nil
	}
	uPrior := unwrapNonConflictingCause(e.PriorCause, ErrStorageFailure)
	uCause := unwrapNonConflictingCause(e.Cause, ErrStorageFailure)
	var out []error
	if uPrior != nil {
		out = append(out, uPrior)
	}
	if uCause != nil && (uPrior == nil || !sameObjectCause(uCause, uPrior)) {
		out = append(out, uCause)
	}
	return out
}

func sameObjectCause(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

var allObjectErrorKinds = [...]ErrorKind{
	ErrCapabilityUnavailable,
	ErrCallbackFailed,
	ErrOutcomeUnknown,
	ErrInvalidKind,
	ErrInvalidID,
	ErrFormatMismatch,
	ErrInvalidLookupArgument,
	ErrInvalidPrefix,
	ErrNotFound,
	ErrAmbiguousPrefix,
	ErrLengthOutOfRange,
	ErrLengthMismatch,
	ErrInvalidContentRead,
	ErrCollisionDetected,
	ErrUnexpectedObjectType,
	ErrMalformedObject,
	ErrMissingField,
	ErrDuplicateField,
	ErrTimeOutOfRange,
	ErrCorrupt,
	ErrStorageFailure,
	ErrStale,
	ErrInvalidAbbrevOptions,
	ErrSizeOutOfRange,
	ErrInvalidObject,
	ErrIDCollision,
	ErrLockHeld,
	ErrOutsideRoot,
}

func unwrapNonConflictingCause(cause error, ownKind ErrorKind) error {
	if cause == nil ||
		errors.Is(cause, context.Canceled) ||
		errors.Is(cause, context.DeadlineExceeded) ||
		errors.Is(cause, io.EOF) ||
		errors.Is(cause, io.ErrUnexpectedEOF) {
		return nil
	}
	for _, k := range allObjectErrorKinds {
		if k != ownKind && errors.Is(cause, k) {
			return nil
		}
	}
	return cause
}

// Error formats the stale content stream diagnostic.
func (e *StaleError) Error() string {
	if e == nil {
		return ErrStale.Error()
	}
	return fmt.Sprintf("stale content stream for %s: %s", e.ID, e.Detail)
}

// Is reports whether t matches [ErrStale].
func (e *StaleError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrStale
}

// Error formats the out-of-range object size diagnostic.
func (e *SizeOutOfRangeError) Error() string {
	if e == nil {
		return ErrSizeOutOfRange.Error()
	}
	return fmt.Sprintf("object %s declared size %s exceeds max supported %d", e.ID, e.Digits, e.MaxSupported)
}

// Is reports whether t matches [ErrSizeOutOfRange].
func (e *SizeOutOfRangeError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrSizeOutOfRange
}

// Error formats the invalid object diagnostic.
func (e *InvalidObjectError) Error() string {
	if e == nil {
		return ErrInvalidObject.Error()
	}
	var onField string
	if e.Field != "" {
		onField = " on " + e.Field
	}
	return fmt.Sprintf("invalid object (%s%s): %s", e.Check, onField, e.Detail)
}

// Is reports whether t matches [ErrInvalidObject].
func (e *InvalidObjectError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrInvalidObject
}

// Error formats the object ID collision diagnostic.
func (e *IDCollisionError) Error() string {
	if e == nil {
		return ErrIDCollision.Error()
	}
	return fmt.Sprintf("object id collision for %s", e.ID)
}

// Is reports whether t matches [ErrIDCollision].
func (e *IDCollisionError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrIDCollision
}

// Error formats the held object lock diagnostic.
func (e *LockHeldError) Error() string {
	if e == nil {
		return ErrLockHeld.Error()
	}
	return fmt.Sprintf("object lock %q is held", e.Lock)
}

// Is reports whether t matches [ErrLockHeld].
func (e *LockHeldError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrLockHeld
}

// Error formats the confined root-tree path escape diagnostic.
func (e *OutsideRootError) Error() string {
	if e == nil {
		return ErrOutsideRoot.Error()
	}
	return fmt.Sprintf("object: path component %q at %d is outside root", e.Component, e.Position)
}

// Is reports whether target matches [ErrOutsideRoot].
func (e *OutsideRootError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutsideRoot
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("object: nil context.Context is misuse")
	}
	return ctx.Err()
}

// InvalidAbbrevOptionsError describes an invalid option passed to object ID abbreviation.
type InvalidAbbrevOptionsError struct {
	Option string
	Value  string
	Reason string
	Cause  error
}

// Error formats the invalid abbreviation option diagnostic.
func (e *InvalidAbbrevOptionsError) Error() string {
	if e == nil {
		return ErrInvalidAbbrevOptions.Error()
	}
	msg := fmt.Sprintf("object: invalid %s", e.Option)
	if e.Value != "" {
		msg += fmt.Sprintf(" %q", e.Value)
	}
	if e.Reason != "" {
		msg += ": " + e.Reason
	}
	if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}
	return msg
}

// Is reports whether target matches [ErrInvalidAbbrevOptions].
func (e *InvalidAbbrevOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidAbbrevOptions
}

// Unwrap returns the underlying cause, if any.
func (e *InvalidAbbrevOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *wrappedCopyError) Error() string {
	if e == nil || e.outer == nil {
		return ""
	}
	if u, ok := e.outer.(interface{ Unwrap() error }); ok && u.Unwrap() != nil && e.inner != nil && u.Unwrap().Error() != "" {
		return strings.Replace(e.outer.Error(), u.Unwrap().Error(), e.inner.Error(), 1)
	}
	return e.outer.Error()
}
func (e *wrappedCopyError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.inner
}
func (e *wrappedCopyError) Is(t error) bool {
	if e == nil {
		return false
	}
	c, ok := e.outer.(interface{ Is(error) bool })
	return ok && c.Is(t)
}
func (e *wrappedCopyError) As(t any) bool {
	if e == nil {
		return false
	}
	if t == nil {
		return false
	}
	c, ok := e.outer.(interface{ As(any) bool })
	return ok && c.As(t)
}
func (e *joinedCopyError) Error() string {
	if e == nil || e.outer == nil {
		return ""
	}
	out, pos := e.outer.Error(), 0
	for i, oldC := range e.oldChildren {
		if oldC != nil && e.errs[i] != nil && oldC.Error() != "" {
			if idx := strings.Index(out[pos:], oldC.Error()); idx >= 0 {
				out = out[:pos+idx] + e.errs[i].Error() + out[pos+idx+len(oldC.Error()):]
				pos += idx + len(e.errs[i].Error())
			}
		}
	}
	return out
}
func (e *joinedCopyError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return slices.Clone(e.errs)
}
func (e *joinedCopyError) Is(t error) bool {
	if e == nil {
		return false
	}
	c, ok := e.outer.(interface{ Is(error) bool })
	return ok && c.Is(t)
}
func (e *joinedCopyError) As(t any) bool {
	if e == nil {
		return false
	}
	if t == nil {
		return false
	}
	c, ok := e.outer.(interface{ As(any) bool })
	return ok && c.As(t)
}

// RewriteError walks err's unwrap tree and replaces matching error nodes via
// rewriteLeaf while preserving outer wrapper chains.
func RewriteError(err error, rewriteLeaf func(error) (error, bool)) (error, bool) {
	if err == nil {
		return nil, false
	}
	if replaced, ok := rewriteLeaf(err); ok {
		return replaced, true
	}
	if sf, ok := err.(*StorageFailureError); ok && sf != nil {
		cp := *sf
		changed := false
		if uPrior := unwrapNonConflictingCause(sf.PriorCause, ErrStorageFailure); uPrior != nil {
			if rPrior, ch := RewriteError(uPrior, rewriteLeaf); ch {
				cp.PriorCause = rPrior
				changed = true
			}
		}
		if uCause := unwrapNonConflictingCause(sf.Cause, ErrStorageFailure); uCause != nil {
			if rCause, ch := RewriteError(uCause, rewriteLeaf); ch {
				cp.Cause = rCause
				changed = true
			}
		}
		if changed {
			return &cp, true
		}
		return err, false
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		children, out, changed := multi.Unwrap(), []error(nil), false
		for i, c := range children {
			if r, ch := RewriteError(c, rewriteLeaf); ch {
				if !changed {
					out, changed = slices.Clone(children), true
				}
				out[i] = r
			}
		}
		if changed {
			return &joinedCopyError{outer: err, oldChildren: slices.Clone(children), errs: out}, true
		}
	} else if single, ok := err.(interface{ Unwrap() error }); ok {
		if inner, ch := RewriteError(single.Unwrap(), rewriteLeaf); ch {
			if rw, ok := err.(interface{ RewriteInner(error) error }); ok {
				return rw.RewriteInner(inner), true
			}
			return &wrappedCopyError{outer: err, inner: inner}, true
		}
	}
	return err, false
}

// WithSourceID returns a copy of e with ID set to id when e.ID is unset.
func (e *MissingObjectError) WithSourceID(id ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// WithBaseID returns a copy of e recording the requested object id and delta baseID.
func (e *MissingObjectError) WithBaseID(id, baseID ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	cp := *e
	cp.ID, cp.BaseID = id, baseID
	return &cp, true
}

// WithSourceID returns a copy of e with ID set to id when e.ID is unset.
func (e *CorruptError) WithSourceID(id ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.DeclaredType = slices.Clone(e.DeclaredType)
	cp.ID = id
	return &cp, true
}

// WithBaseID returns a copy of e recording the requested object id and delta baseID.
func (e *CorruptError) WithBaseID(id, baseID ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	cp := *e
	cp.DeclaredType = slices.Clone(e.DeclaredType)
	cp.ID, cp.BaseID = id, baseID
	return &cp, true
}

// WithSourceID returns a copy of e with ID set to id when e.ID is unset.
func (e *StorageFailureError) WithSourceID(id ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// WithBaseID returns a copy of e recording the requested object id and delta baseID.
func (e *StorageFailureError) WithBaseID(id, baseID ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	cp := *e
	cp.ID, cp.BaseID = id, baseID
	return &cp, true
}

// WithSourceID returns a copy of e with ID set to id when e.ID is unset.
func (e *StaleError) WithSourceID(id ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// WithBaseID returns a copy of e recording the requested object id and delta baseID.
func (e *StaleError) WithBaseID(id, baseID ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	cp := *e
	cp.ID, cp.BaseID = id, baseID
	return &cp, true
}

// WithSourceID returns a copy of e with ID set to id when e.ID is unset.
func (e *CollisionDetectedError) WithSourceID(id ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// WithBaseID returns a copy of e recording the requested object id and delta baseID.
func (e *CollisionDetectedError) WithBaseID(id, baseID ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	cp := *e
	cp.ID, cp.BaseID = id, baseID
	return &cp, true
}

// WithSourceID returns a copy of e with ID set to id when e.ID is unset.
func (e *LengthOutOfRangeError) WithSourceID(id ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// WithBaseID returns a copy of e recording the requested object id and delta baseID.
func (e *LengthOutOfRangeError) WithBaseID(id, baseID ID) (error, bool) {
	if e == nil {
		return nil, false
	}
	cp := *e
	cp.ID, cp.BaseID = id, baseID
	return &cp, true
}

// WithSourceID returns a copy of e with ID set to id when e.ID is unset.
func (e *SizeOutOfRangeError) WithSourceID(id ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// WithSourceID returns a copy of e with ID set to id when e.ID is unset.
func (e *UnexpectedObjectTypeError) WithSourceID(id ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// WithSourceID returns a copy of e with ID set to id when e.ID is unset.
func (e *MalformedObjectError) WithSourceID(id ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// WithSourceID returns a copy of e with ID set to id when e.ID is unset.
func (e *InvalidKindError) WithSourceID(id ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}
func attachLeafIDs(leaf error, id, baseID ID, withBase bool) (error, bool) {
	if !withBase {
		if c, ok := leaf.(interface{ WithSourceID(ID) (error, bool) }); ok {
			return c.WithSourceID(id)
		}
		return nil, false
	}
	if c, ok := leaf.(interface{ WithBaseID(ID, ID) (error, bool) }); ok {
		return c.WithBaseID(id, baseID)
	}
	return nil, false
}

// AttachSourceErrorID attaches id to any leaf object error in err whose ID field is unset.
func AttachSourceErrorID(id ID, err error) error {
	r, _ := RewriteError(err, func(e error) (error, bool) { return attachLeafIDs(e, id, ID{}, false) })
	return r
}

// AttachBaseErrorID attaches requestedID and delta baseID to leaf object errors in err.
func AttachBaseErrorID(requestedID, baseID ID, err error) error {
	r, _ := RewriteError(err, func(e error) (error, bool) { return attachLeafIDs(e, requestedID, baseID, true) })
	return r
}
