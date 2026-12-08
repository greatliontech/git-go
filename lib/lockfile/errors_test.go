package lockfile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestLockfileErrorSentinelsAndUnwrap(t *testing.T) {
	t.Parallel()

	priorCause := errors.New("prior cause")
	cleanupCause := errors.New("cleanup cause")
	syncCause := errors.New("dir sync cause")

	entries := []struct {
		name string
		err  error
		kind ErrorKind
	}{
		{"lock-held-path", &LockHeldError{Path: "/tmp/x.lock"}, ErrLockHeld},
		{"lock-held-pid", &LockHeldError{Path: "/tmp/gc.pid", HolderPID: 42, HolderHost: "n1"}, ErrLockHeld},
		{"broken-fence", ErrBrokenFence, ErrBrokenFence},
		{"storage-err", &StorageFailureError{Path: "/tmp/x", Op: "write", Err: priorCause}, ErrStorageFailure},
		{"storage-cleanup", &StorageFailureError{Path: "/tmp/x", Op: "rollback", CleanupErr: cleanupCause}, ErrStorageFailure},
		{"storage-both", &StorageFailureError{Path: "/tmp/x", Op: "commit", PriorErr: priorCause, CleanupErr: cleanupCause}, ErrStorageFailure},
		{"outcome-unknown", &OutcomeUnknownError{Path: "/tmp/x", RenameCompleted: true, Err: syncCause, CleanupErr: cleanupCause}, ErrOutcomeUnknown},
	}

	allKinds := []ErrorKind{ErrLockHeld, ErrBrokenFence, ErrStorageFailure, ErrOutcomeUnknown}
	for _, tc := range entries {
		if tc.err.Error() == "" {
			t.Fatalf("%s: empty Error()", tc.name)
		}
		if !errors.Is(tc.err, tc.kind) {
			t.Fatalf("%s: expected errors.Is(%v, %v)", tc.name, tc.err, tc.kind)
		}
		for _, k := range allKinds {
			if k != tc.kind && errors.Is(tc.err, k) {
				t.Fatalf("%s: matched unrelated sentinel %v", tc.name, k)
			}
		}
		if errors.Is(tc.err, context.Canceled) || errors.Is(tc.err, context.DeadlineExceeded) || errors.Is(tc.err, fsio.ErrBrokenFence) {
			t.Fatalf("%s: matched external sentinel", tc.name)
		}
	}

	sfBoth := &StorageFailureError{Path: "/tmp/x", Op: "commit", PriorErr: priorCause, CleanupErr: cleanupCause}
	if !errors.Is(sfBoth, priorCause) || !errors.Is(sfBoth, cleanupCause) {
		t.Fatalf("StorageFailureError.Unwrap did not expose both causes: %v", sfBoth)
	}
	oue := &OutcomeUnknownError{Path: "/tmp/x", RenameCompleted: true, Err: syncCause, CleanupErr: cleanupCause}
	if !errors.Is(oue, syncCause) || !errors.Is(oue, cleanupCause) {
		t.Fatalf("OutcomeUnknownError.Unwrap did not expose both causes: %v", oue)
	}
	if !strings.Contains(oue.Error(), cleanupCause.Error()) {
		t.Fatalf("OutcomeUnknownError.Error() omitted CleanupErr: %q", oue.Error())
	}
	oueCleanOnly := &OutcomeUnknownError{Path: "/tmp/x", RenameCompleted: true, CleanupErr: cleanupCause}
	if !strings.Contains(oueCleanOnly.Error(), cleanupCause.Error()) || strings.Contains(oueCleanOnly.Error(), "<nil>") {
		t.Fatalf("OutcomeUnknownError.Error() with nil Err = %q", oueCleanOnly.Error())
	}

	// Typed-nil receivers never panic in .Error().
	var nilLH *LockHeldError
	var nilSF *StorageFailureError
	var nilOU *OutcomeUnknownError
	if nilLH.Error() == "" || nilSF.Error() == "" || nilOU.Error() == "" {
		t.Fatal("typed-nil lockfile error returned empty string")
	}

	// fsio.ErrDestinationDisplaced maps to *OutcomeUnknownError(RenameCompleted=false) without leaking fsio sentinel.
	swapErr := errors.New("win32 swap failed")
	restErr := errors.New("win32 restore failed")
	dispErr := combineOutcomeOrStorage("/tmp/target", "rename", errors.Join(fsio.ErrDestinationDisplaced, swapErr, restErr), cleanupCause)
	var gotOU *OutcomeUnknownError
	if !errors.Is(dispErr, ErrOutcomeUnknown) || !errors.As(dispErr, &gotOU) || gotOU.RenameCompleted {
		t.Fatalf("combineOutcomeOrStorage(ErrDestinationDisplaced) = %v, want *OutcomeUnknownError(RenameCompleted=false)", dispErr)
	}
	if errors.Is(dispErr, fsio.ErrDestinationDisplaced) || !errors.Is(dispErr, swapErr) || !errors.Is(dispErr, restErr) || !errors.Is(dispErr, cleanupCause) {
		t.Fatalf("combineOutcomeOrStorage(ErrDestinationDisplaced) unwrap mismatch: %v", dispErr)
	}

	origSF := &StorageFailureError{Path: "/tmp/orig.lock", Op: "verify", Err: fsio.ErrBrokenFence}
	mappedSF := combineStorageAndCleanup("/tmp/orig.lock", "verify", origSF, nil)
	if !errors.Is(origSF.Err, fsio.ErrBrokenFence) {
		t.Fatalf("combineStorageAndCleanup mutated caller's StorageFailureError in place: %+v", origSF)
	}
	if !errors.Is(mappedSF, ErrBrokenFence) || errors.Is(mappedSF, fsio.ErrBrokenFence) {
		t.Fatalf("combineStorageAndCleanup(StorageFailureError, nil) = %v, want ErrBrokenFence without fsio.ErrBrokenFence", mappedSF)
	}

	mapped := combineStorageAndCleanup("/tmp/x.lock", "verify-lock-fence", fsio.ErrBrokenFence, nil)
	if !errors.Is(mapped, ErrStorageFailure) || !errors.Is(mapped, ErrBrokenFence) {
		t.Fatalf("combineStorageAndCleanup(fsio.ErrBrokenFence) = %v, want ErrStorageFailure + ErrBrokenFence", mapped)
	}
	if errors.Is(mapped, fsio.ErrBrokenFence) {
		t.Fatalf("combineStorageAndCleanup leaked fsio.ErrBrokenFence: %v", mapped)
	}
}

func TestClassifyPrecedenceAndOSCausePreservation(t *testing.T) {
	stipulate.Covers(t, "REQ-filesystem-lock-classify")
	t.Parallel()

	if c := Classify(nil); c.Kind != KindNone || c.CombinedCause() != nil {
		t.Fatalf("Classify(nil) = %+v, want KindNone", c)
	}

	pathErr := &os.PathError{Op: "open", Path: "/repo/.git/refs/heads/main.lock", Err: os.ErrPermission}
	cleanupErr := &os.PathError{Op: "unlink", Path: "/repo/.git/refs/heads/main.lock", Err: os.ErrPermission}
	syncErr := &os.PathError{Op: "fsync", Path: "/repo/.git/refs/heads", Err: os.ErrInvalid}

	assertNoInternalSentinels := func(tb interface{ Fatalf(string, ...any) }, err error) {
		if err == nil {
			return
		}
		for _, s := range []error{ErrLockHeld, ErrStorageFailure, ErrOutcomeUnknown, ErrBrokenFence, fsio.ErrBrokenFence} {
			if errors.Is(err, s) {
				tb.Fatalf("sanitized cause %v leaked internal sentinel %v", err, s)
			}
		}
	}

	// 1. Cancellation + cleanup failure MUST classify as KindStorageFailure (not KindCanceled)
	//    and preserve both context.Canceled and cleanupErr (*os.PathError / os.ErrPermission).
	cancelPlusCleanup := attachCleanupToCancelOrPrior(context.Canceled, "/repo/.git/index.lock", "commit-cancel", cleanupErr)
	cCancelCleanup := Classify(cancelPlusCleanup)
	if cCancelCleanup.Kind != KindStorageFailure || cCancelCleanup.Path != "/repo/.git/index.lock" || cCancelCleanup.Op != "commit-cancel" {
		t.Fatalf("Classify(cancel+cleanup) = %+v, want KindStorageFailure", cCancelCleanup)
	}
	comb := cCancelCleanup.CombinedCause()
	assertNoInternalSentinels(t, comb)
	if !errors.Is(comb, context.Canceled) || !errors.Is(comb, os.ErrPermission) {
		t.Fatalf("CombinedCause(cancel+cleanup) = %v, want context.Canceled and os.ErrPermission", comb)
	}
	var gotPathErr *os.PathError
	if !errors.As(comb, &gotPathErr) || gotPathErr.Op != "unlink" {
		t.Fatalf("errors.As(*os.PathError) on CombinedCause = %v", gotPathErr)
	}

	// 2. Pure context cancellation and deadline exceeded classify as KindCanceled.
	for _, cancelErr := range []error{context.Canceled, context.DeadlineExceeded, fmt.Errorf("wait: %w", context.Canceled)} {
		c := Classify(cancelErr)
		if c.Kind != KindCanceled || !errors.Is(c.Cause, cancelErr) && !errors.Is(c.Cause, context.Canceled) && !errors.Is(c.Cause, context.DeadlineExceeded) {
			t.Fatalf("Classify(%v) = %+v, want KindCanceled", cancelErr, c)
		}
	}

	// 3. Wrapped StorageFailureError and wrapped ErrStorageFailure preserve *os.PathError / os.ErrPermission.
	for _, wrapped := range []error{
		fmt.Errorf("outer wrap: %w", &StorageFailureError{Path: pathErr.Path, Op: "open-lock", Err: pathErr}),
		fmt.Errorf("outer join: %w", errors.Join(ErrStorageFailure, pathErr)),
		combineStorageAndCleanup(pathErr.Path, "verify-lock-fence", fsio.ErrBrokenFence, nil),
	} {
		c := Classify(wrapped)
		if c.Kind != KindStorageFailure {
			t.Fatalf("Classify(%v).Kind = %v, want KindStorageFailure", wrapped, c.Kind)
		}
		assertNoInternalSentinels(t, c.Cause)
		assertNoInternalSentinels(t, c.PriorErr)
		assertNoInternalSentinels(t, c.CleanupErr)
		assertNoInternalSentinels(t, c.CombinedCause())
	}
	cWrappedOS := Classify(fmt.Errorf("outer join: %w", errors.Join(ErrStorageFailure, pathErr)))
	if !errors.Is(cWrappedOS.CombinedCause(), os.ErrPermission) || !errors.As(cWrappedOS.CombinedCause(), &gotPathErr) {
		t.Fatalf("wrapped ErrStorageFailure lost *os.PathError / os.ErrPermission: %v", cWrappedOS.CombinedCause())
	}

	// 3b. Outer fmt.Errorf wrapper and sibling errors.Join causes around *StorageFailureError
	//     and *OutcomeUnknownError must be preserved in CombinedCause().
	cOuterWrap := Classify(fmt.Errorf("outer context: %w", &StorageFailureError{Path: pathErr.Path, Op: "open-lock", Err: pathErr}))
	if !strings.Contains(cOuterWrap.CombinedCause().Error(), "outer context:") || !errors.As(cOuterWrap.CombinedCause(), &gotPathErr) {
		t.Fatalf("Classify(fmt.Errorf outer context) lost outer message or PathError: %v", cOuterWrap.CombinedCause())
	}
	assertNoInternalSentinels(t, cOuterWrap.CombinedCause())

	callerWriteErr := errors.New("caller encode failed")
	cJoinedRollback := Classify(errors.Join(callerWriteErr, &StorageFailureError{Path: "/p.lock", Op: "cleanup", CleanupErr: cleanupErr}))
	if cJoinedRollback.Kind != KindStorageFailure ||
		!errors.Is(cJoinedRollback.PriorErr, callerWriteErr) ||
		!errors.Is(cJoinedRollback.CombinedCause(), callerWriteErr) ||
		!errors.Is(cJoinedRollback.CombinedCause(), os.ErrPermission) {
		t.Fatalf("Classify(errors.Join(callerWriteErr, cleanupErr)) lost sibling cause: %+v / %v", cJoinedRollback, cJoinedRollback.CombinedCause())
	}
	assertNoInternalSentinels(t, cJoinedRollback.CombinedCause())

	// Concrete *os.PathError and structured errors whose Unwrap() returns nil
	// joined with a cleanup-only StorageFailureError must survive intact in PriorErr.
	writePathErr := &os.PathError{Op: "write", Path: "/p.lock", Err: os.ErrPermission}
	cJoinedPathPrior := Classify(errors.Join(writePathErr, &StorageFailureError{Path: "/p.lock", Op: "cleanup", CleanupErr: cleanupErr}))
	var gotPriorPathErr *os.PathError
	if !errors.As(cJoinedPathPrior.PriorErr, &gotPriorPathErr) || gotPriorPathErr.Op != "write" {
		t.Fatalf("Classify(errors.Join(*os.PathError, cleanupSF)).PriorErr lost *os.PathError: %T (%v)", cJoinedPathPrior.PriorErr, cJoinedPathPrior.PriorErr)
	}
	assertNoInternalSentinels(t, cJoinedPathPrior.PriorErr)

	nilUnwrapPrior := &nilUnwrapTestError{msg: "structured nil unwrap"}
	cJoinedNilUnwrap := Classify(errors.Join(nilUnwrapPrior, &StorageFailureError{Path: "/p.lock", Op: "cleanup", CleanupErr: cleanupErr}))
	var gotNilUnwrap *nilUnwrapTestError
	if cJoinedNilUnwrap.PriorErr == nil || !errors.As(cJoinedNilUnwrap.PriorErr, &gotNilUnwrap) || gotNilUnwrap.msg != "structured nil unwrap" {
		t.Fatalf("Classify(errors.Join(nilUnwrapTestError, cleanupSF)).PriorErr dropped structured error: %v", cJoinedNilUnwrap.PriorErr)
	}

	siblingErr := errors.New("post-publish sibling failure")
	cJoinedOUE := Classify(errors.Join(&OutcomeUnknownError{Path: "/p", RenameCompleted: true, Err: syncErr}, siblingErr))
	if cJoinedOUE.Kind != KindOutcomeUnknown ||
		!errors.Is(cJoinedOUE.CombinedCause(), os.ErrInvalid) ||
		!errors.Is(cJoinedOUE.CombinedCause(), siblingErr) {
		t.Fatalf("Classify(errors.Join(OutcomeUnknown, siblingErr)) lost sibling cause: %v", cJoinedOUE.CombinedCause())
	}
	assertNoInternalSentinels(t, cJoinedOUE.CombinedCause())

	// 3c. Non-comparable and mixed comparable/uncomparable error dynamic values must never panic in Unwrap, Classify, or CombinedCause.
	ncErr := nonComparableTestError{msgs: []string{"non-comparable"}}
	sfNC := &StorageFailureError{Path: "/p", Op: "write", Err: ncErr, PriorErr: ncErr, CleanupErr: ncErr}
	if len(sfNC.Unwrap()) == 0 {
		t.Fatal("expected non-empty Unwrap for non-comparable error")
	}
	cNC := Classify(sfNC)
	if cNC.Kind != KindStorageFailure || cNC.CombinedCause() == nil {
		t.Fatalf("Classify(non-comparable error) = %+v", cNC)
	}

	dynComp := dynLockfileTestError{v: "ok"}
	dynUncomp := dynLockfileTestError{v: []string{"uncomp"}}
	dynUncomp2 := dynLockfileTestError{v: []string{"other-uncomp"}}
	for _, pair := range [][2]error{{dynComp, dynUncomp}, {dynUncomp, dynComp}, {dynUncomp, dynUncomp2}} {
		sfMix := &StorageFailureError{Path: "/p", Op: "write", PriorErr: pair[0], Err: pair[1], CleanupErr: pair[1]}
		if got := sfMix.Unwrap(); len(got) != 3 {
			t.Fatalf("StorageFailureError.Unwrap(mixed dyn) len = %d, want 3", len(got))
		}
		cMix := Classify(sfMix)
		if cMix.Kind != KindStorageFailure || cMix.CombinedCause() == nil {
			t.Fatalf("Classify(mixed dyn) = %+v", cMix)
		}
	}

	// 4. OutcomeUnknown outranks LockHeld, StorageFailure, and Canceled.
	oueJoined := errors.Join(
		&OutcomeUnknownError{Path: "/repo/.git/packed-refs", RenameCompleted: true, Err: syncErr, CleanupErr: cleanupErr},
		&LockHeldError{Path: "/repo/.git/packed-refs.lock"},
		&StorageFailureError{Path: "/repo/.git/packed-refs.lock", Op: "write", Err: pathErr},
		context.Canceled,
	)
	cOUE := Classify(oueJoined)
	if cOUE.Kind != KindOutcomeUnknown || cOUE.Path != "/repo/.git/packed-refs" || !cOUE.RenameCompleted {
		t.Fatalf("Classify(OutcomeUnknown+all) = %+v, want KindOutcomeUnknown", cOUE)
	}
	assertNoInternalSentinels(t, cOUE.CombinedCause())
	if !errors.Is(cOUE.CombinedCause(), os.ErrInvalid) || !errors.Is(cOUE.CombinedCause(), os.ErrPermission) {
		t.Fatalf("OutcomeUnknown CombinedCause = %v, want syncErr and cleanupErr", cOUE.CombinedCause())
	}

	// 5. LockHeld outranks StorageFailure and Canceled, while preserving sanitized sibling causes.
	heldJoined := errors.Join(
		&LockHeldError{Path: "/repo/.git/gc.pid", HolderPID: 99, HolderHost: "node1"},
		&StorageFailureError{Path: "/repo/.git/gc.pid.lock", Op: "open", Err: pathErr},
		context.Canceled,
	)
	cHeld := Classify(heldJoined)
	if cHeld.Kind != KindLockHeld || cHeld.Path != "/repo/.git/gc.pid" || cHeld.HolderPID != 99 || cHeld.HolderHost != "node1" {
		t.Fatalf("Classify(LockHeld+SF+Canceled) = %+v, want KindLockHeld", cHeld)
	}
	assertNoInternalSentinels(t, cHeld.Cause)
	if !errors.Is(cHeld.Cause, os.ErrPermission) || !errors.Is(cHeld.Cause, context.Canceled) {
		t.Fatalf("Classify(LockHeld+SF+Canceled).Cause lost sibling causes: %v", cHeld.Cause)
	}
	cHeldBrokenFence := Classify(errors.Join(
		&LockHeldError{Path: "/p2.lock"},
		&StorageFailureError{Path: "/p1.lock", Op: "cleanup", CleanupErr: ErrBrokenFence},
	))
	if cHeldBrokenFence.Kind != KindLockHeld || cHeldBrokenFence.Cause == nil || !strings.Contains(cHeldBrokenFence.Cause.Error(), "cleanup") {
		t.Fatalf("Classify(LockHeld + broken-fence cleanup) dropped sibling cleanup cause: %+v", cHeldBrokenFence)
	}
	assertNoInternalSentinels(t, cHeldBrokenFence.Cause)

	// 6. Property check across all 16 subsets of {OutcomeUnknown, LockHeld, StorageFailure, Canceled}.
	rapid.Check(t, func(rt *rapid.T) {
		hasOU := rapid.Bool().Draw(rt, "hasOU")
		hasLH := rapid.Bool().Draw(rt, "hasLH")
		hasSF := rapid.Bool().Draw(rt, "hasSF")
		hasCancel := rapid.Bool().Draw(rt, "hasCancel")

		var parts []error
		if hasCancel {
			parts = append(parts, context.Canceled)
		}
		if hasSF {
			parts = append(parts, &StorageFailureError{Path: "/p", Op: "op", Err: pathErr})
		}
		if hasLH {
			parts = append(parts, &LockHeldError{Path: "/p.lock"})
		}
		if hasOU {
			parts = append(parts, &OutcomeUnknownError{Path: "/p", RenameCompleted: true, Err: syncErr})
		}
		perm := rapid.Permutation(parts).Draw(rt, "perm")
		joined := errors.Join(perm...)
		got := Classify(joined)

		want := KindNone
		switch {
		case hasOU:
			want = KindOutcomeUnknown
		case hasLH:
			want = KindLockHeld
		case hasSF:
			want = KindStorageFailure
		case hasCancel:
			want = KindCanceled
		}
		if got.Kind != want {
			rt.Fatalf("Classify(%v).Kind = %v, want %v", joined, got.Kind, want)
		}
		assertNoInternalSentinels(rt, got.Cause)
		assertNoInternalSentinels(rt, got.PriorErr)
		assertNoInternalSentinels(rt, got.CleanupErr)
		assertNoInternalSentinels(rt, got.CombinedCause())
	})
}

type nonComparableTestError struct {
	msgs []string
}

func (e nonComparableTestError) Error() string {
	return strings.Join(e.msgs, ";")
}

type nilUnwrapTestError struct {
	msg string
}

func (e *nilUnwrapTestError) Error() string {
	if e == nil {
		return ""
	}
	return e.msg
}

func (e *nilUnwrapTestError) Unwrap() error {
	return nil
}

type dynLockfileTestError struct {
	v any
}

func (dynLockfileTestError) Error() string { return "dyn-lockfile-err" }
