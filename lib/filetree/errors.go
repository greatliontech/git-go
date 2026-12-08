package filetree

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/greatliontech/git-go/lib/fsio"
)

func sameError(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// ErrorKind classifies confined filetree failures via [errors.Is].
type ErrorKind string

const (
	// ErrOutsideRoot reports a malformed relative path or symbolic-link escape outside the confined root.
	ErrOutsideRoot ErrorKind = "filetree: outside root"
	// ErrNoEntry reports a missing entry or type mismatch along a lookup path.
	ErrNoEntry ErrorKind = "filetree: no entry"
	// ErrEntryExists reports an occupied destination or non-empty directory.
	ErrEntryExists ErrorKind = "filetree: entry exists"
	// ErrLockHeld reports that `<path>.lock` is already held beyond the caller's wait bound.
	ErrLockHeld ErrorKind = "filetree: lock held"
	// ErrStorageFailure reports an underlying storage or stream failure before publication or during cleanup.
	ErrStorageFailure ErrorKind = "filetree: storage failure"
	// ErrOutcomeUnknown reports a post-mutation durability sync failure.
	ErrOutcomeUnknown ErrorKind = "filetree: outcome unknown"
)

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

type (
	// OutsideRootError reports a path or symbolic-link traversal outside the confined root.
	OutsideRootError struct{ Path, Reason string }
	// NoEntryError reports a missing entry or mismatched entry kind at Path.
	NoEntryError struct{ Path, Reason string }
	// EntryExistsError reports that an entry already exists or a directory is non-empty at Path.
	EntryExistsError struct{ Path string }
	// LockHeldError reports that an exclusive `<path>.lock` lease is already held.
	LockHeldError struct{ Path string }
)

// Error formats the outside-root diagnostic.
func (e *OutsideRootError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("filetree: path %q outside root: %s", e.Path, e.Reason)
}

// Kind returns [ErrOutsideRoot].
func (e *OutsideRootError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOutsideRoot
}

// Is reports whether t matches [ErrOutsideRoot].
func (e *OutsideRootError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrOutsideRoot
}

// Error formats the missing-entry diagnostic.
func (e *NoEntryError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("filetree: no entry at %q: %s", e.Path, e.Reason)
}

// Kind returns [ErrNoEntry].
func (e *NoEntryError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNoEntry
}

// Is reports whether t matches [ErrNoEntry].
func (e *NoEntryError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrNoEntry
}

// Error formats the entry-exists diagnostic.
func (e *EntryExistsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("filetree: entry already exists at %q", e.Path)
}

// Kind returns [ErrEntryExists].
func (e *EntryExistsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrEntryExists
}

// Is reports whether t matches [ErrEntryExists].
func (e *EntryExistsError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrEntryExists
}

// Error formats the held-lock diagnostic.
func (e *LockHeldError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("filetree: lock already held at %q", e.Path)
}

// Kind returns [ErrLockHeld].
func (e *LockHeldError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLockHeld
}

// Is reports whether t matches [ErrLockHeld].
func (e *LockHeldError) Is(t error) bool {
	if e == nil {
		return false
	}
	return t == ErrLockHeld
}

// StorageFailureError reports an underlying storage or stream read failure
// before publication or during owned staging cleanup.
type StorageFailureError struct {
	Path       string
	Op         string
	Err        error
	PriorErr   error
	CleanupErr error
}

// Error formats the storage or cleanup failure diagnostic.
func (e *StorageFailureError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.CleanupErr != nil && e.PriorErr != nil {
		return fmt.Sprintf("filetree: storage failure (%s %q): %v (cleanup failed: %v)", e.Op, e.Path, e.PriorErr, e.CleanupErr)
	}
	if e.CleanupErr != nil {
		return fmt.Sprintf("filetree: storage cleanup failure (%s %q): %v", e.Op, e.Path, e.CleanupErr)
	}
	return fmt.Sprintf("filetree: storage failure (%s %q): %v", e.Op, e.Path, e.Err)
}

// Kind returns [ErrStorageFailure].
func (e *StorageFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStorageFailure
}

// Is reports whether target matches [ErrStorageFailure].
func (e *StorageFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStorageFailure
}

// Unwrap returns the underlying failure cause(s) wrapped by e.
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

// OutcomeUnknownError reports that publication or modification-time update
// completed its mutation step before durability synchronization failed.
type OutcomeUnknownError struct {
	Path            string
	RenameCompleted bool
	Err             error
	CleanupErr      error
}

// Error formats the post-mutation durability sync or displaced-destination diagnostic.
func (e *OutcomeUnknownError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Err != nil && e.CleanupErr != nil {
		return fmt.Sprintf("filetree: outcome unknown for %q (rename=%t): %v (cleanup failed: %v)", e.Path, e.RenameCompleted, e.Err, e.CleanupErr)
	}
	if e.CleanupErr != nil {
		return fmt.Sprintf("filetree: outcome unknown for %q (rename=%t): cleanup failed: %v", e.Path, e.RenameCompleted, e.CleanupErr)
	}
	return fmt.Sprintf("filetree: outcome unknown for %q (rename=%t): %v", e.Path, e.RenameCompleted, e.Err)
}

// Kind returns [ErrOutcomeUnknown].
func (e *OutcomeUnknownError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOutcomeUnknown
}

// Is reports whether target matches [ErrOutcomeUnknown].
func (e *OutcomeUnknownError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutcomeUnknown
}

// Unwrap returns the underlying sync and cleanup error(s) wrapped by e.
func (e *OutcomeUnknownError) Unwrap() []error {
	if e == nil {
		return nil
	}
	var out []error
	if e.Err != nil {
		out = append(out, e.Err)
	}
	if e.CleanupErr != nil {
		out = append(out, e.CleanupErr)
	}
	return out
}

func combinePriorAndCleanup(path string, priorErr, cleanupErr error) error {
	if cleanupErr == nil {
		return priorErr
	}
	cErr := cleanupErr
	if sf, ok := cleanupErr.(*StorageFailureError); ok {
		if sf.CleanupErr != nil {
			cErr = sf.CleanupErr
		} else if sf.Err != nil {
			cErr = sf.Err
		}
	}
	if ou, ok := priorErr.(*OutcomeUnknownError); ok && ou != nil {
		ouPath := ou.Path
		if ouPath == "" {
			ouPath = path
		}
		return &OutcomeUnknownError{
			Path:            ouPath,
			RenameCompleted: ou.RenameCompleted,
			Err:             ou.Err,
			CleanupErr:      errors.Join(ou.CleanupErr, cErr),
		}
	}
	op := "cleanup"
	priorUnderlying := priorErr
	if sf, ok := priorErr.(*StorageFailureError); ok {
		if sf.Op != "" {
			op = sf.Op
		}
		if sf.PriorErr != nil {
			priorUnderlying = sf.PriorErr
		} else if sf.Err != nil {
			priorUnderlying = sf.Err
		}
	}
	return &StorageFailureError{
		Path:       path,
		Op:         op,
		Err:        priorUnderlying,
		PriorErr:   priorUnderlying,
		CleanupErr: cErr,
	}
}

// Kind identifies the precedence-resolved category produced by [Classify].
type Kind uint8

const (
	// KindNone indicates a nil error.
	KindNone Kind = iota
	// KindOutcomeUnknown indicates that publication or modification-time update
	// reached or completed its mutation step before durability sync or backup
	// restore failed.
	KindOutcomeUnknown
	// KindLockHeld indicates that exclusive `<path>.lock` acquisition exceeded
	// the caller's wait bound.
	KindLockHeld
	// KindStorageFailure indicates a pre-publication or cleanup storage failure
	// (including context cancellation accompanied by a cleanup failure).
	KindStorageFailure
	// KindOutsideRoot indicates a malformed path or symbolic-link escape outside
	// the confined root with no accompanying storage/cleanup failure.
	KindOutsideRoot
	// KindEntryExists indicates an occupied destination or non-empty directory
	// with no accompanying storage/cleanup failure.
	KindEntryExists
	// KindNoEntry indicates a missing entry or mismatched entry kind with no
	// accompanying storage/cleanup failure.
	KindNoEntry
	// KindCanceled indicates pure context cancellation or deadline expiration
	// with no accompanying filetree or cleanup failure.
	KindCanceled
)

// Classification holds the precedence-resolved category and sentinel-sanitized
// metadata extracted from a [Tree] error by [Classify].
//
// Precedence order:
//
//	KindOutcomeUnknown > KindLockHeld > KindStorageFailure > KindOutsideRoot > KindEntryExists > KindNoEntry > KindCanceled
//
// Extracted Cause, PriorErr, and CleanupErr values preserve all underlying OS
// and caller error chains (such as [*os.PathError], [os.ErrPermission],
// [os.ErrClosed], and [context.Canceled]) while stripping package filetree and
// [fsio] sentinels so callers can wrap them inside domain error types without
// leaking Tier 0 sentinels.
type Classification struct {
	Kind            Kind
	Path            string
	Op              string
	RenameCompleted bool
	Cause           error
	PriorErr        error
	CleanupErr      error
	wrappedCause    error
}

// CombinedCause returns a single sentinel-sanitized error uniting
// Cause/PriorErr and CleanupErr when present, or nil when no underlying cause
// exists.
func (c Classification) CombinedCause() error {
	if c.wrappedCause != nil {
		return c.wrappedCause
	}
	primary := cmp.Or(c.PriorErr, c.Cause)
	if primary != nil && c.CleanupErr != nil && !sameError(c.CleanupErr, primary) {
		return &sanitizedMultiError{
			msg:  fmt.Sprintf("%v (cleanup failed: %v)", primary, c.CleanupErr),
			errs: []error{primary, c.CleanupErr},
		}
	}
	if primary != nil {
		return primary
	}
	return c.CleanupErr
}

// Classify resolves err according to canonical filetree error precedence and
// extracts sentinel-sanitized underlying causes.
func Classify(err error) Classification {
	if err == nil {
		return Classification{Kind: KindNone}
	}
	var ou *OutcomeUnknownError
	if errors.As(err, &ou) && ou != nil {
		cleanup := sanitizeCause(ou.CleanupErr)
		if _, direct := err.(*OutcomeUnknownError); direct {
			return Classification{
				Kind:            KindOutcomeUnknown,
				Path:            ou.Path,
				RenameCompleted: ou.RenameCompleted,
				Cause:           sanitizeCause(ou.Err),
				CleanupErr:      cleanup,
			}
		}
		full := sanitizeCause(err)
		return Classification{
			Kind:            KindOutcomeUnknown,
			Path:            ou.Path,
			RenameCompleted: ou.RenameCompleted,
			Cause:           full,
			CleanupErr:      cleanup,
			wrappedCause:    full,
		}
	}
	if errors.Is(err, ErrOutcomeUnknown) {
		full := sanitizeCause(err)
		return Classification{
			Kind:            KindOutcomeUnknown,
			RenameCompleted: true,
			Cause:           full,
			wrappedCause:    full,
		}
	}

	var lh *LockHeldError
	if errors.As(err, &lh) && lh != nil {
		return Classification{
			Kind:  KindLockHeld,
			Path:  lh.Path,
			Cause: sanitizeSimpleLeafCause(err, ErrLockHeld),
		}
	}
	if errors.Is(err, ErrLockHeld) {
		return Classification{
			Kind:  KindLockHeld,
			Cause: sanitizeSimpleLeafCause(err, ErrLockHeld),
		}
	}

	var sf *StorageFailureError
	if errors.As(err, &sf) && sf != nil {
		cause := sanitizeCause(sf.Err)
		prior := cause
		if !sameError(sf.PriorErr, sf.Err) {
			prior = sanitizeCause(sf.PriorErr)
		}
		cleanup := sanitizeCause(sf.CleanupErr)
		if _, direct := err.(*StorageFailureError); direct {
			return Classification{
				Kind:       KindStorageFailure,
				Path:       sf.Path,
				Op:         sf.Op,
				Cause:      cause,
				PriorErr:   prior,
				CleanupErr: cleanup,
			}
		}
		full := sanitizeCause(err)
		if prior == nil {
			prior = cmp.Or(cause, sanitizeExcluding(err, sf))
		}
		return Classification{
			Kind:         KindStorageFailure,
			Path:         sf.Path,
			Op:           sf.Op,
			Cause:        full,
			PriorErr:     prior,
			CleanupErr:   cleanup,
			wrappedCause: full,
		}
	}
	if errors.Is(err, ErrStorageFailure) || errors.Is(err, fsio.ErrBrokenFence) || errors.Is(err, fsio.ErrDestinationDisplaced) {
		cause := sanitizeCause(err)
		return Classification{
			Kind:     KindStorageFailure,
			Cause:    cause,
			PriorErr: cause,
		}
	}

	var orErr *OutsideRootError
	if errors.As(err, &orErr) && orErr != nil {
		cause := sanitizeCause(err)
		return Classification{Kind: KindOutsideRoot, Path: orErr.Path, Cause: cause, PriorErr: cause}
	}
	if errors.Is(err, ErrOutsideRoot) {
		cause := sanitizeCause(err)
		return Classification{Kind: KindOutsideRoot, Cause: cause, PriorErr: cause}
	}

	var eeErr *EntryExistsError
	if errors.As(err, &eeErr) && eeErr != nil {
		cause := sanitizeCause(err)
		return Classification{Kind: KindEntryExists, Path: eeErr.Path, Cause: cause, PriorErr: cause}
	}
	if errors.Is(err, ErrEntryExists) {
		cause := sanitizeCause(err)
		return Classification{Kind: KindEntryExists, Cause: cause, PriorErr: cause}
	}

	var neErr *NoEntryError
	if errors.As(err, &neErr) && neErr != nil {
		cause := sanitizeCause(err)
		return Classification{Kind: KindNoEntry, Path: neErr.Path, Cause: cause, PriorErr: cause}
	}
	if errors.Is(err, ErrNoEntry) {
		cause := sanitizeCause(err)
		return Classification{Kind: KindNoEntry, Cause: cause, PriorErr: cause}
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return Classification{
			Kind:  KindCanceled,
			Cause: err,
		}
	}

	cause := sanitizeCause(err)
	return Classification{
		Kind:     KindStorageFailure,
		Cause:    cause,
		PriorErr: cause,
	}
}

func matchesInternalSentinel(err error) bool {
	return errors.Is(err, ErrOutsideRoot) ||
		errors.Is(err, ErrNoEntry) ||
		errors.Is(err, ErrEntryExists) ||
		errors.Is(err, ErrLockHeld) ||
		errors.Is(err, ErrStorageFailure) ||
		errors.Is(err, ErrOutcomeUnknown) ||
		errors.Is(err, fsio.ErrBrokenFence) ||
		errors.Is(err, fsio.ErrDestinationDisplaced)
}

func sanitizeSimpleLeafCause(err error, leafKind ErrorKind) error {
	if err == nil || err == leafKind {
		return nil
	}
	if _, ok := err.(*LockHeldError); ok {
		return nil
	}
	if !errors.Is(err, leafKind) {
		return sanitizeCause(err)
	}
	if u, ok := err.(interface{ Unwrap() error }); ok {
		return sanitizeSimpleLeafCause(u.Unwrap(), leafKind)
	}
	if u, ok := err.(interface{ Unwrap() []error }); ok {
		var kept []error
		for _, ch := range u.Unwrap() {
			if s := sanitizeSimpleLeafCause(ch, leafKind); s != nil {
				kept = append(kept, s)
			}
		}
		if len(kept) == 1 {
			return kept[0]
		}
		if len(kept) > 1 {
			return &sanitizedMultiError{msg: err.Error(), errs: kept}
		}
	}
	return nil
}

func sanitizeCause(err error) error {
	if err == nil {
		return nil
	}
	switch e := err.(type) {
	case ErrorKind:
		return errors.New(e.Error())
	case fsio.ErrorKind:
		return errors.New(e.Error())
	case *OutsideRootError:
		if e == nil {
			return nil
		}
		return errors.New(e.Error())
	case *NoEntryError:
		if e == nil {
			return nil
		}
		return errors.New(e.Error())
	case *EntryExistsError:
		if e == nil {
			return nil
		}
		return errors.New(e.Error())
	case *LockHeldError:
		if e == nil {
			return nil
		}
		return errors.New(e.Error())
	case *OutcomeUnknownError:
		if e == nil {
			return nil
		}
		return joinSanitized(e.Error(), sanitizeCause(e.Err), sanitizeCause(e.CleanupErr))
	case *StorageFailureError:
		if e == nil {
			return nil
		}
		var parts []error
		if e.PriorErr != nil {
			parts = append(parts, sanitizeCause(e.PriorErr))
		}
		if e.Err != nil && !sameError(e.Err, e.PriorErr) {
			parts = append(parts, sanitizeCause(e.Err))
		}
		if e.CleanupErr != nil {
			parts = append(parts, sanitizeCause(e.CleanupErr))
		}
		return joinSanitized(e.Error(), parts...)
	}
	if !matchesInternalSentinel(err) {
		return err
	}
	if u, ok := err.(interface{ Unwrap() error }); ok {
		inner := sanitizeCause(u.Unwrap())
		if inner == nil {
			return errors.New(err.Error())
		}
		return &sanitizedWrapError{msg: err.Error(), err: inner}
	}
	if u, ok := err.(interface{ Unwrap() []error }); ok {
		var kept []error
		for _, ch := range u.Unwrap() {
			if s := sanitizeCause(ch); s != nil {
				kept = append(kept, s)
			}
		}
		return joinSanitized(err.Error(), kept...)
	}
	return errors.New(err.Error())
}

func sanitizeExcluding(err, skip error) error {
	if err == nil || sameError(err, skip) {
		return nil
	}
	if !containsErrorNode(err, skip) {
		return sanitizeCause(err)
	}
	if u, ok := err.(interface{ Unwrap() []error }); ok {
		var kept []error
		for _, ch := range u.Unwrap() {
			if s := sanitizeExcluding(ch, skip); s != nil {
				kept = append(kept, s)
			}
		}
		if len(kept) == 0 {
			return nil
		}
		if len(kept) == 1 {
			return kept[0]
		}
		return joinSanitized(err.Error(), kept...)
	}
	if u, ok := err.(interface{ Unwrap() error }); ok {
		inner := sanitizeExcluding(u.Unwrap(), skip)
		if inner == nil {
			return nil
		}
		return &sanitizedWrapError{msg: err.Error(), err: inner}
	}
	return sanitizeCause(err)
}

func containsErrorNode(err, target error) bool {
	if err == nil || target == nil {
		return false
	}
	if sameError(err, target) {
		return true
	}
	if u, ok := err.(interface{ Unwrap() []error }); ok {
		for _, ch := range u.Unwrap() {
			if containsErrorNode(ch, target) {
				return true
			}
		}
		return false
	}
	if u, ok := err.(interface{ Unwrap() error }); ok {
		return containsErrorNode(u.Unwrap(), target)
	}
	return false
}

func joinSanitized(msg string, parts ...error) error {
	var nonNil []error
	for _, p := range parts {
		if p != nil {
			nonNil = append(nonNil, p)
		}
	}
	if len(nonNil) == 0 {
		return errors.New(msg)
	}
	if len(nonNil) == 1 && nonNil[0].Error() == msg {
		return nonNil[0]
	}
	return &sanitizedMultiError{msg: msg, errs: nonNil}
}

type sanitizedWrapError struct {
	msg string
	err error
}

func (e *sanitizedWrapError) Error() string {
	if e == nil {
		return ""
	}
	return e.msg
}

func (e *sanitizedWrapError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

type sanitizedMultiError struct {
	msg  string
	errs []error
}

func (e *sanitizedMultiError) Error() string {
	if e == nil {
		return ""
	}
	return e.msg
}

func (e *sanitizedMultiError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return e.errs
}
