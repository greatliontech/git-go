package lockfile

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"

	"github.com/greatliontech/git-go/lib/fsio"
)

func sameError(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// ErrorKind classifies lockfile and atomic-publication failures via [errors.Is].
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrLockHeld indicates that acquiring an exclusive lockfile or PID lock
	// encountered an existing lock and exceeded the caller's wait bound.
	ErrLockHeld ErrorKind = "lockfile: lock held"
	// ErrStorageFailure indicates an underlying filesystem failure before
	// publication or during owned cleanup.
	ErrStorageFailure ErrorKind = "lockfile: storage failure"
	// ErrOutcomeUnknown indicates that publication reached or completed its
	// rename/link step before post-publication directory durability sync failed.
	ErrOutcomeUnknown ErrorKind = "lockfile: outcome unknown"
	// ErrBrokenFence indicates that an owned lockfile or temporary staging file
	// was unlinked or replaced out of band before publication.
	ErrBrokenFence ErrorKind = "lockfile: owned lock or staging file was removed or replaced before publication"
)

// LockHeldError reports that acquiring an exclusive lockfile or PID lock found
// an existing lock and exceeded the caller's wait bound.
type LockHeldError struct {
	Path       string
	HolderPID  int
	HolderHost string
}

// Error formats the held-lock diagnostic including any recorded holder PID and host.
func (e *LockHeldError) Error() string {
	if e == nil {
		return string(ErrLockHeld)
	}
	if e.HolderPID > 0 {
		return fmt.Sprintf("lock %q is held by pid %d on %s", e.Path, e.HolderPID, e.HolderHost)
	}
	return fmt.Sprintf("lock %q is already held", e.Path)
}

// Is reports whether target matches [ErrLockHeld].
func (e *LockHeldError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLockHeld
}

// StorageFailureError reports an underlying filesystem failure before
// publication or during owned cleanup.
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
		return string(ErrStorageFailure)
	}
	if e.CleanupErr != nil && e.PriorErr != nil {
		return fmt.Sprintf("storage failure (%s %q): %v (cleanup failed: %v)", e.Op, e.Path, e.PriorErr, e.CleanupErr)
	}
	if e.CleanupErr != nil {
		return fmt.Sprintf("storage cleanup failure (%s %q): %v", e.Op, e.Path, e.CleanupErr)
	}
	return fmt.Sprintf("storage failure (%s %q): %v", e.Op, e.Path, e.Err)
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

// OutcomeUnknownError reports that publication reached or completed its rename
// or link step before post-publication directory fsync failed.
type OutcomeUnknownError struct {
	Path            string
	RenameCompleted bool
	Err             error
	CleanupErr      error
}

// Error formats the post-publication directory sync or displaced-destination diagnostic.
func (e *OutcomeUnknownError) Error() string {
	if e == nil {
		return string(ErrOutcomeUnknown)
	}
	if e.Err != nil && e.CleanupErr != nil {
		return fmt.Sprintf("outcome unknown for %q (rename=%t): %v (cleanup failed: %v)", e.Path, e.RenameCompleted, e.Err, e.CleanupErr)
	}
	if e.CleanupErr != nil {
		return fmt.Sprintf("outcome unknown for %q (rename=%t): cleanup failed: %v", e.Path, e.RenameCompleted, e.CleanupErr)
	}
	return fmt.Sprintf("outcome unknown for %q (rename=%t): %v", e.Path, e.RenameCompleted, e.Err)
}

// Is reports whether target matches [ErrOutcomeUnknown].
func (e *OutcomeUnknownError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutcomeUnknown
}

// Unwrap returns the underlying directory sync and cleanup error(s) wrapped by e.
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

func mapFsioErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, fsio.ErrBrokenFence) {
		return ErrBrokenFence
	}
	return err
}

func cleanupOwnedFile(path string, openFile *os.File, id fsio.FileIdentity) error {
	if err := fsio.UnlinkOwnedOpenFile(path, openFile, id); err != nil {
		return &StorageFailureError{Path: path, Op: "cleanup", CleanupErr: mapFsioErr(err)}
	}
	return nil
}

func combineStorageAndCleanup(path, op string, priorErr, cleanupErr error) error {
	priorUnderlying := mapFsioErr(priorErr)
	if sf, ok := priorErr.(*StorageFailureError); ok && sf.Err != nil {
		priorUnderlying = mapFsioErr(sf.Err)
	}
	if cleanupErr == nil {
		if sf, ok := priorErr.(*StorageFailureError); ok {
			cp := *sf
			cp.Err = mapFsioErr(sf.Err)
			cp.PriorErr = mapFsioErr(sf.PriorErr)
			return &cp
		}
		return &StorageFailureError{Path: path, Op: op, Err: priorUnderlying}
	}
	if sf, ok := cleanupErr.(*StorageFailureError); ok {
		cErr := sf.CleanupErr
		if cErr == nil {
			cErr = sf.Err
		}
		cErr = mapFsioErr(cErr)
		return &StorageFailureError{Path: path, Op: op, Err: priorUnderlying, PriorErr: priorUnderlying, CleanupErr: cErr}
	}
	cErr := mapFsioErr(cleanupErr)
	return &StorageFailureError{Path: path, Op: op, Err: priorUnderlying, PriorErr: priorUnderlying, CleanupErr: cErr}
}

func combineOutcomeOrStorage(targetPath, op string, renErr, cleanupErr error) error {
	if errors.Is(renErr, fsio.ErrDestinationDisplaced) {
		var cUnderlying error
		if sf, ok := cleanupErr.(*StorageFailureError); ok {
			cUnderlying = cmp.Or(sf.CleanupErr, sf.Err)
		} else {
			cUnderlying = mapFsioErr(cleanupErr)
		}
		return &OutcomeUnknownError{
			Path:            targetPath,
			RenameCompleted: false,
			Err:             sanitizeCause(renErr),
			CleanupErr:      cUnderlying,
		}
	}
	return combineStorageAndCleanup(targetPath, op, renErr, cleanupErr)
}

func attachCleanupToCancelOrPrior(cancelErr error, path, op string, cleanupErr error) error {
	if cleanupErr == nil {
		return cancelErr
	}
	return combineStorageAndCleanup(path, op, cancelErr, cleanupErr)
}

// Kind identifies the precedence-resolved category produced by [Classify].
type Kind uint8

const (
	// KindNone indicates a nil error.
	KindNone Kind = iota
	// KindOutcomeUnknown indicates that publication reached or completed its
	// rename or link step before post-publication directory sync failed.
	KindOutcomeUnknown
	// KindLockHeld indicates that exclusive lock acquisition exceeded the
	// caller's wait bound.
	KindLockHeld
	// KindStorageFailure indicates a pre-publication or cleanup storage failure
	// (including context cancellation accompanied by a cleanup failure).
	KindStorageFailure
	// KindCanceled indicates pure context cancellation or deadline expiration
	// with no accompanying storage or cleanup failure.
	KindCanceled
)

// Classification holds the precedence-resolved category and sentinel-sanitized
// metadata extracted from a lockfile or atomic-publication error by [Classify].
//
// Precedence order:
//
//	KindOutcomeUnknown > KindLockHeld > KindStorageFailure > KindCanceled
//
// Extracted Cause, PriorErr, and CleanupErr values preserve all underlying OS
// and caller error chains (such as [*os.PathError], [os.ErrPermission], and
// [context.Canceled]) while stripping package lockfile and [fsio] sentinels
// so callers can wrap them inside domain error types without leaking Tier 0
// lockfile sentinels.
type Classification struct {
	Kind            Kind
	Path            string
	Op              string
	HolderPID       int
	HolderHost      string
	RenameCompleted bool
	Cause           error
	PriorErr        error
	CleanupErr      error
	wrappedCause    error
}

// CombinedCause returns a single sentinel-sanitized error uniting Cause/PriorErr
// and CleanupErr when present, or nil when no underlying cause exists.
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

// Classify resolves err according to canonical lockfile error precedence
// (OutcomeUnknown > LockHeld > StorageFailure > pure Canceled) and extracts
// sentinel-sanitized underlying causes.
func Classify(err error) Classification {
	if err == nil {
		return Classification{Kind: KindNone}
	}
	var lfUnknown *OutcomeUnknownError
	if errors.As(err, &lfUnknown) && lfUnknown != nil {
		cleanup := sanitizeCause(lfUnknown.CleanupErr)
		if _, direct := err.(*OutcomeUnknownError); direct {
			return Classification{
				Kind:            KindOutcomeUnknown,
				Path:            lfUnknown.Path,
				RenameCompleted: lfUnknown.RenameCompleted,
				Cause:           sanitizeCause(lfUnknown.Err),
				CleanupErr:      cleanup,
			}
		}
		full := sanitizeCause(err)
		return Classification{
			Kind:            KindOutcomeUnknown,
			Path:            lfUnknown.Path,
			RenameCompleted: lfUnknown.RenameCompleted,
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
	var lfHeld *LockHeldError
	if errors.As(err, &lfHeld) && lfHeld != nil {
		return Classification{
			Kind:       KindLockHeld,
			Path:       lfHeld.Path,
			HolderPID:  lfHeld.HolderPID,
			HolderHost: lfHeld.HolderHost,
			Cause:      sanitizeLockHeldCause(err),
		}
	}
	if errors.Is(err, ErrLockHeld) {
		return Classification{
			Kind:  KindLockHeld,
			Cause: sanitizeLockHeldCause(err),
		}
	}
	var lfSF *StorageFailureError
	if errors.As(err, &lfSF) && lfSF != nil {
		cause := sanitizeCause(lfSF.Err)
		prior := cause
		if !sameError(lfSF.PriorErr, lfSF.Err) {
			prior = sanitizeCause(lfSF.PriorErr)
		}
		cleanup := sanitizeCause(lfSF.CleanupErr)
		if _, direct := err.(*StorageFailureError); direct {
			return Classification{
				Kind:       KindStorageFailure,
				Path:       lfSF.Path,
				Op:         lfSF.Op,
				Cause:      cause,
				PriorErr:   prior,
				CleanupErr: cleanup,
			}
		}
		full := sanitizeCause(err)
		if prior == nil {
			prior = cmp.Or(cause, sanitizeExcluding(err, lfSF))
		}
		return Classification{
			Kind:         KindStorageFailure,
			Path:         lfSF.Path,
			Op:           lfSF.Op,
			Cause:        full,
			PriorErr:     prior,
			CleanupErr:   cleanup,
			wrappedCause: full,
		}
	}
	if !errors.Is(err, ErrStorageFailure) && !errors.Is(err, ErrBrokenFence) && !errors.Is(err, fsio.ErrBrokenFence) &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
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
	return errors.Is(err, ErrLockHeld) ||
		errors.Is(err, ErrStorageFailure) ||
		errors.Is(err, ErrOutcomeUnknown) ||
		errors.Is(err, ErrBrokenFence) ||
		errors.Is(err, fsio.ErrBrokenFence) ||
		errors.Is(err, fsio.ErrDestinationDisplaced)
}

func sanitizeLockHeldCause(err error) error {
	if err == nil || err == ErrLockHeld {
		return nil
	}
	if _, ok := err.(*LockHeldError); ok {
		return nil
	}
	if !errors.Is(err, ErrLockHeld) {
		return sanitizeCause(err)
	}
	if u, ok := err.(interface{ Unwrap() error }); ok {
		return sanitizeLockHeldCause(u.Unwrap())
	}
	if u, ok := err.(interface{ Unwrap() []error }); ok {
		var kept []error
		for _, ch := range u.Unwrap() {
			if s := sanitizeLockHeldCause(ch); s != nil {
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
