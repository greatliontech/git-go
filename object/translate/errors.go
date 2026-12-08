package translate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
)

// ErrorKind classifies domain errors originating in package translate.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrUnmappedID reports that no cross-format mapping exists for an object ID.
	ErrUnmappedID ErrorKind = "translate: unmapped id"

	// ErrTranslationUnavailable reports that cross-hash translation is unavailable
	// because the repository has incomplete history (shallow boundary or promisor state).
	ErrTranslationUnavailable ErrorKind = "translate: translation unavailable"

	// ErrUntranslatableObject reports an object whose wire payload cannot be
	// deterministically converted across hash formats.
	ErrUntranslatableObject ErrorKind = "translate: untranslatable object"

	// ErrTranslationConflict reports a conflicting bidirectional mapping or
	// incompatible derived digest for an object ID.
	ErrTranslationConflict ErrorKind = "translate: translation conflict"

	// ErrInconsistentParts reports repository components whose hash formats disagree.
	ErrInconsistentParts ErrorKind = "translate: inconsistent parts"
)

// UnmappedIDError reports an object ID that has no known mapping in TargetFormat.
type UnmappedIDError struct {
	ID, RequestedID, NativeID, DependencyID object.ID
	TargetFormat                            object.Format
	Location                                string
}

// Error formats the unmapped object ID error message.
func (e *UnmappedIDError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("unmapped object id %s for target format %s", e.ID, e.TargetFormat)
}

// Is reports whether t matches [ErrUnmappedID].
func (e *UnmappedIDError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrUnmappedID
}

// TranslatedNativeID returns the mapped native storage ID when known.
func (e *UnmappedIDError) TranslatedNativeID() object.ID {
	if e == nil {
		return object.ID{}
	}
	return e.NativeID
}

// WithSourceID populates ID when unset so object error-attribution helpers can
// attach the enclosing object ID.
func (e *UnmappedIDError) WithSourceID(id object.ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.ID = id
	return &cp, true
}

// TranslationConflictError reports conflicting storage/compatibility mappings.
type TranslationConflictError struct {
	ID, NativeID, ExistingStorageID, ExistingCompatID, ConflictingStorageID, ConflictingCompatID, ExpectedID, ComputedID object.ID
	Location, Reason                                                                                                     string
}

// Error formats the cross-hash mapping conflict error message.
func (e *TranslationConflictError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Location != "" {
		return fmt.Sprintf("translation conflict in %q: %s", e.Location, e.Reason)
	}
	return "translation conflict: " + e.Reason
}

// Is reports whether t matches [ErrTranslationConflict].
func (e *TranslationConflictError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrTranslationConflict
}

// TranslatedNativeID returns the mapped native storage ID when known.
func (e *TranslationConflictError) TranslatedNativeID() object.ID {
	if e == nil {
		return object.ID{}
	}
	return e.NativeID
}

// TranslationUnavailableError reports shallow or promisor state that prevents
// cross-hash object translation.
type TranslationUnavailableError struct {
	ShallowBoundary, PromisorObjects, PromisedIDs []object.ID
	PromisorEvidence, Publication, Reason         string
	PromisorProvenance                            bool
}

// Error formats the translation unavailability error message.
func (e *TranslationUnavailableError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Reason != "" {
		return fmt.Sprintf("translation unavailable: %s", e.Reason)
	}
	return ErrTranslationUnavailable.Error()
}

// Is reports whether t matches [ErrTranslationUnavailable].
func (e *TranslationUnavailableError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrTranslationUnavailable
}

// UntranslatableObjectError reports an object framing or dependency cycle fault
// encountered while converting across hash formats.
type UntranslatableObjectError struct {
	ID, NativeID     object.ID
	Kind             object.Kind
	Offset           uint64
	HasOffset        bool
	Cycle            []object.ID
	Location, Reason string
}

func untranslatableAt(k object.Kind, off uint64, r string) error {
	return &UntranslatableObjectError{Kind: k, Offset: off, HasOffset: true, Reason: r}
}

// Error formats the untranslatable object error message.
func (e *UntranslatableObjectError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if len(e.Cycle) > 0 {
		return fmt.Sprintf("untranslatable %s object: dependency cycle %v", e.Kind, e.Cycle)
	}
	return fmt.Sprintf("untranslatable %s object at offset %d: %s", e.Kind, e.Offset, e.Reason)
}

// Is reports whether t matches [ErrUntranslatableObject].
func (e *UntranslatableObjectError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrUntranslatableObject
}

// TranslatedNativeID returns the mapped native storage ID when known.
func (e *UntranslatableObjectError) TranslatedNativeID() object.ID {
	if e == nil {
		return object.ID{}
	}
	return e.NativeID
}

// WithSourceID populates ID when unset so object error-attribution helpers can
// attach the enclosing object ID.
func (e *UntranslatableObjectError) WithSourceID(id object.ID) (error, bool) {
	if e == nil || e.ID.IsSet() {
		return nil, false
	}
	cp := *e
	cp.ID, cp.Cycle = id, slices.Clone(e.Cycle)
	return &cp, true
}

// InconsistentPartsError reports disagreement between configured repository
// component hash formats.
type InconsistentPartsError struct {
	Part, Path, Reason                                         string
	ExpectedFormat, ActualFormat, ExpectedCompat, ActualCompat object.Format
}

// Error formats the inconsistent repository part format error message.
func (e *InconsistentPartsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Path != "" {
		return fmt.Sprintf("inconsistent repository part %s (%q): %s", e.Part, e.Path, e.Reason)
	}
	return "inconsistent repository part " + e.Part + ": " + e.Reason
}

// Is reports whether t matches [ErrInconsistentParts].
func (e *InconsistentPartsError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrInconsistentParts
}

type translatedReadError struct {
	inner    error
	nativeID object.ID
}

func (e *translatedReadError) Error() string {
	if e == nil || e.inner == nil {
		return "<nil>"
	}
	return e.inner.Error()
}

func (e *translatedReadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.inner
}

func (e *translatedReadError) TranslatedNativeID() object.ID {
	if e == nil {
		return object.ID{}
	}
	return e.nativeID
}

func (e *translatedReadError) RewriteInner(in error) error {
	if e == nil {
		return in
	}
	return &translatedReadError{inner: in, nativeID: e.nativeID}
}

func checkFormat(f object.Format) error {
	if !f.Valid() {
		return &object.InvalidIDError{Format: f}
	}
	return nil
}

func fmtMismatch(want, actual object.Format, id object.ID) error {
	return &object.FormatMismatchError{Expected: want, Actual: actual, ID: id}
}

func checkIDFormat(id object.ID, want object.Format) error {
	if id.IsSet() && id.Format() != want {
		return fmtMismatch(want, id.Format(), id)
	}
	return nil
}

func rewriteErr(err error, fn func(error) (error, bool)) error {
	r, _ := object.RewriteError(err, fn)
	return r
}

// AttachUnmappedErrorInfo populates missing ID and TargetFormat fields on any
// wrapped UnmappedIDError.
func AttachUnmappedErrorInfo(id object.ID, targetFormat object.Format, err error) error {
	return rewriteErr(err, func(leaf error) (error, bool) {
		if ue, ok := leaf.(*UnmappedIDError); ok && ue != nil {
			cp := *ue
			cp.ID, cp.TargetFormat = cmp.Or(cp.ID, id), cmp.Or(cp.TargetFormat, targetFormat)
			return &cp, cp != *ue
		}
		return nil, false
	})
}

// AttachUntranslatableErrorInfo populates missing ID, NativeID, and Location
// fields on any wrapped UntranslatableObjectError.
func AttachUntranslatableErrorInfo(id, nativeID object.ID, location string, err error) error {
	return rewriteErr(err, func(leaf error) (error, bool) {
		if uo, ok := leaf.(*UntranslatableObjectError); ok && uo != nil {
			cp := *uo
			cp.ID, cp.NativeID, cp.Location, cp.Cycle = cmp.Or(cp.ID, id), cmp.Or(cp.NativeID, nativeID), cmp.Or(cp.Location, location), slices.Clone(uo.Cycle)
			return &cp, cp.ID != uo.ID || cp.NativeID != uo.NativeID || cp.Location != uo.Location
		}
		return nil, false
	})
}

// ExtractTranslatedNativeID extracts the mapped native storage object ID
// carried on a translated read error, if present.
func ExtractTranslatedNativeID(err error) (object.ID, bool) {
	var carrier interface{ TranslatedNativeID() object.ID }
	if errors.As(err, &carrier) {
		id := carrier.TranslatedNativeID()
		return id, id.IsSet()
	}
	return object.ID{}, false
}

// AttachTranslatedReadError rewrites object, promisor, translation, and
// cancellation errors observed during compatibility-ID reads to carry both the
// requested compatibility ID and the mapped native storage ID.
func AttachTranslatedReadError(requestedID, nativeID object.ID, err error) error {
	wrapNative := func(out error) error {
		if nativeID.IsSet() {
			return &translatedReadError{inner: out, nativeID: nativeID}
		}
		return out
	}
	return rewriteErr(err, func(leaf error) (error, bool) {
		switch e := leaf.(type) {
		case *object.MissingObjectError:
			cp := *e
			cp.ID = requestedID
			return wrapNative(&cp), true
		case *object.CorruptError:
			cp := *e
			cp.ID = requestedID
			return wrapNative(&cp), true
		case *object.StorageFailureError:
			cp := *e
			cp.ID = requestedID
			return wrapNative(&cp), true
		case *object.StaleError:
			cp := *e
			cp.ID = requestedID
			return wrapNative(&cp), true
		case *object.SizeOutOfRangeError:
			cp := *e
			cp.ID = requestedID
			return wrapNative(&cp), true
		case *object.UnexpectedObjectTypeError:
			cp := *e
			cp.ID = requestedID
			return wrapNative(&cp), true
		case *object.MalformedObjectError:
			cp := *e
			cp.ID = requestedID
			return wrapNative(&cp), true
		case *object.CollisionDetectedError:
			cp := *e
			cp.ID = requestedID
			return wrapNative(&cp), true
		case *object.LengthOutOfRangeError:
			cp := *e
			cp.ID = requestedID
			return wrapNative(&cp), true
		case *promisor.PromisedError:
			cp := *e
			cp.ID = requestedID
			return wrapNative(&cp), true
		case *translatedReadError:
			cp := *e
			cp.nativeID = cmp.Or(nativeID, cp.nativeID)
			return &cp, cp.nativeID != e.nativeID
		case *UntranslatableObjectError:
			cp := *e
			cp.ID, cp.NativeID = requestedID, cmp.Or(nativeID, cp.NativeID)
			return &cp, true
		case *TranslationConflictError:
			cp := *e
			cp.ID, cp.NativeID = requestedID, cmp.Or(nativeID, cp.NativeID)
			return &cp, true
		case *UnmappedIDError:
			cp := *e
			if cp.ID.IsSet() && cp.ID != requestedID && !cp.DependencyID.IsSet() {
				cp.DependencyID = cp.ID
			}
			cp.RequestedID, cp.ID, cp.NativeID = requestedID, cmp.Or(cp.ID, requestedID), cmp.Or(nativeID, cp.NativeID)
			return &cp, true
		default:
			_, hasSingle := leaf.(interface{ Unwrap() error })
			_, hasMulti := leaf.(interface{ Unwrap() []error })
			if !hasSingle && !hasMulti && (errors.Is(leaf, context.Canceled) || errors.Is(leaf, context.DeadlineExceeded)) {
				return wrapNative(leaf), true
			}
			return nil, false
		}
	})
}
