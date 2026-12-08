package filetree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/fsio"
	"pgregory.net/rapid"
)

func TestErrorKindsDistinct(t *testing.T) {
	t.Parallel()

	ioCause := errors.New("io cause")
	cleanCause := errors.New("cleanup cause")

	errs := []struct {
		name string
		err  error
		kind ErrorKind
	}{
		{"outside-root", &OutsideRootError{Path: "../x"}, ErrOutsideRoot},
		{"no-entry", &NoEntryError{Path: "a"}, ErrNoEntry},
		{"entry-exists", &EntryExistsError{Path: "a"}, ErrEntryExists},
		{"lock-held", &LockHeldError{Path: "a.lock"}, ErrLockHeld},
		{"storage-failure", &StorageFailureError{Path: "a", Op: "write", Err: ioCause, CleanupErr: cleanCause}, ErrStorageFailure},
		{"outcome-unknown", &OutcomeUnknownError{Path: "a", RenameCompleted: true, Err: ioCause, CleanupErr: cleanCause}, ErrOutcomeUnknown},
	}

	externalSentinels := []error{
		fsio.ErrBrokenFence,
		context.Canceled,
		context.DeadlineExceeded,
	}

	for i, tc := range errs {
		if !errors.Is(tc.err, tc.kind) {
			t.Fatalf("%s: expected errors.Is(%v, %v)", tc.name, tc.err, tc.kind)
		}
		if tc.err.Error() == "" || tc.kind.Error() == "" {
			t.Fatalf("%s: empty error message", tc.name)
		}
		for j, other := range errs {
			if i != j && errors.Is(tc.err, other.kind) {
				t.Fatalf("%s matched distinct filetree kind %s", tc.name, other.name)
			}
		}
		for _, ext := range externalSentinels {
			if errors.Is(tc.err, ext) {
				t.Fatalf("%s collided with external sentinel %v", tc.name, ext)
			}
		}
	}

	sf := &StorageFailureError{Path: "a", Op: "commit", PriorErr: ioCause, CleanupErr: cleanCause}
	if !errors.Is(sf, ioCause) || !errors.Is(sf, cleanCause) || sf.Error() == "" {
		t.Fatalf("StorageFailureError Unwrap/Error failed: %v", sf)
	}
	oue := &OutcomeUnknownError{Path: "a", RenameCompleted: true, Err: ioCause, CleanupErr: cleanCause}
	if !errors.Is(oue, ioCause) || !errors.Is(oue, cleanCause) || oue.Error() == "" {
		t.Fatalf("OutcomeUnknownError Unwrap/Error failed: %v", oue)
	}

	// Mixed comparable and dynamically uncomparable same-type error structs must never panic in sameError.
	compErr := dynFiletreeTestErr{v: "ok"}
	uncompErr := dynFiletreeTestErr{v: []string{"uncomp"}}
	uncompErr2 := dynFiletreeTestErr{v: []string{"other-uncomp"}}
	if got := (&StorageFailureError{Path: "a", Op: "write", PriorErr: uncompErr, Err: uncompErr2}).Unwrap(); len(got) != 2 {
		t.Fatalf("StorageFailureError.Unwrap(uncomp, uncomp2) len = %d, want 2", len(got))
	}
	if got := (&StorageFailureError{Path: "a", Op: "write", PriorErr: compErr, Err: uncompErr}).Unwrap(); len(got) != 2 {
		t.Fatalf("StorageFailureError.Unwrap(comp, uncomp) len = %d, want 2", len(got))
	}
	if got := (&StorageFailureError{Path: "a", Op: "write", PriorErr: uncompErr, Err: compErr}).Unwrap(); len(got) != 2 {
		t.Fatalf("StorageFailureError.Unwrap(uncomp, comp) len = %d, want 2", len(got))
	}
	if got := (&StorageFailureError{Path: "a", Op: "write", PriorErr: compErr, Err: compErr}).Unwrap(); len(got) != 1 {
		t.Fatalf("StorageFailureError.Unwrap(comp, comp) len = %d, want 1", len(got))
	}

	// Nil-receiver safety on Kind(), Error(), Is(), and Unwrap(), plus Default*Options().
	if (*OutsideRootError)(nil).Kind() != "" || (*OutsideRootError)(nil).Error() != "<nil>" || (*OutsideRootError)(nil).Is(ErrOutsideRoot) {
		t.Fatal("OutsideRootError nil receiver unsafe")
	}
	if (*NoEntryError)(nil).Kind() != "" || (*NoEntryError)(nil).Error() != "<nil>" || (*NoEntryError)(nil).Is(ErrNoEntry) {
		t.Fatal("NoEntryError nil receiver unsafe")
	}
	if (*EntryExistsError)(nil).Kind() != "" || (*EntryExistsError)(nil).Error() != "<nil>" || (*EntryExistsError)(nil).Is(ErrEntryExists) {
		t.Fatal("EntryExistsError nil receiver unsafe")
	}
	if (*LockHeldError)(nil).Kind() != "" || (*LockHeldError)(nil).Error() != "<nil>" || (*LockHeldError)(nil).Is(ErrLockHeld) {
		t.Fatal("LockHeldError nil receiver unsafe")
	}
	if (*StorageFailureError)(nil).Kind() != "" || (*StorageFailureError)(nil).Error() != "<nil>" || (*StorageFailureError)(nil).Unwrap() != nil {
		t.Fatal("StorageFailureError nil receiver unsafe")
	}
	if (*OutcomeUnknownError)(nil).Kind() != "" || (*OutcomeUnknownError)(nil).Error() != "<nil>" || (*OutcomeUnknownError)(nil).Unwrap() != nil {
		t.Fatal("OutcomeUnknownError nil receiver unsafe")
	}
	if (&OutsideRootError{Path: "x"}).Kind() != ErrOutsideRoot ||
		(&NoEntryError{Path: "x"}).Kind() != ErrNoEntry ||
		(&EntryExistsError{Path: "x"}).Kind() != ErrEntryExists ||
		(&LockHeldError{Path: "x"}).Kind() != ErrLockHeld ||
		sf.Kind() != ErrStorageFailure ||
		oue.Kind() != ErrOutcomeUnknown {
		t.Fatal("non-nil Kind() mismatch")
	}
	if DefaultWriteOptions() != (WriteOptions{}) ||
		DefaultLockOptions() != (LockOptions{}) ||
		DefaultOSOptions() != (OSOptions{}) ||
		DefaultMemOptions().Now != nil {
		t.Fatal("Default*Options() returned non-zero defaults")
	}
}

type dynFiletreeTestErr struct {
	v any
}

func (dynFiletreeTestErr) Error() string { return "dyn-filetree-err" }

func TestClassifyAndOutcomeUnknownFormatting(t *testing.T) {
	t.Parallel()

	cleanErr := &os.PathError{Op: "unlink", Path: "x.lock", Err: os.ErrPermission}
	syncErr := &os.PathError{Op: "fsync", Path: ".", Err: os.ErrInvalid}
	oue := &OutcomeUnknownError{Path: "HEAD", RenameCompleted: true, Err: syncErr, CleanupErr: cleanErr}
	if !strings.Contains(oue.Error(), cleanErr.Error()) {
		t.Fatalf("OutcomeUnknownError.Error() omitted CleanupErr: %q", oue.Error())
	}
	oueCleanOnly := &OutcomeUnknownError{Path: "HEAD", RenameCompleted: true, CleanupErr: cleanErr}
	if !strings.Contains(oueCleanOnly.Error(), cleanErr.Error()) || strings.Contains(oueCleanOnly.Error(), "<nil>") {
		t.Fatalf("OutcomeUnknownError.Error() with nil Err = %q", oueCleanOnly.Error())
	}

	assertNoInternal := func(tb interface{ Fatalf(string, ...any) }, err error) {
		if err == nil {
			return
		}
		for _, s := range []error{
			ErrOutsideRoot,
			ErrNoEntry,
			ErrEntryExists,
			ErrLockHeld,
			ErrStorageFailure,
			ErrOutcomeUnknown,
			fsio.ErrBrokenFence,
			fsio.ErrDestinationDisplaced,
		} {
			if errors.Is(err, s) {
				tb.Fatalf("CombinedCause %v leaked internal sentinel %v", err, s)
			}
		}
	}

	if got := Classify(nil); got.Kind != KindNone || got.CombinedCause() != nil {
		t.Fatalf("Classify(nil) = %+v", got)
	}

	// Cancellation + cleanup failure classifies as KindStorageFailure and preserves both causes.
	cancelCleanup := combinePriorAndCleanup("HEAD", context.Canceled, cleanErr)
	cCC := Classify(cancelCleanup)
	if cCC.Kind != KindStorageFailure || !errors.Is(cCC.CombinedCause(), context.Canceled) || !errors.Is(cCC.CombinedCause(), os.ErrPermission) {
		t.Fatalf("Classify(cancel+cleanup) = %+v / %v", cCC, cCC.CombinedCause())
	}
	assertNoInternal(t, cCC.CombinedCause())

	// Pure context cancellation classifies as KindCanceled.
	if c := Classify(fmt.Errorf("wrap: %w", context.DeadlineExceeded)); c.Kind != KindCanceled || !errors.Is(c.CombinedCause(), context.DeadlineExceeded) {
		t.Fatalf("Classify(DeadlineExceeded) = %+v", c)
	}

	rapid.Check(t, func(rt *rapid.T) {
		hasOU := rapid.Bool().Draw(rt, "hasOU")
		hasLH := rapid.Bool().Draw(rt, "hasLH")
		hasSF := rapid.Bool().Draw(rt, "hasSF")
		hasOR := rapid.Bool().Draw(rt, "hasOR")
		hasEE := rapid.Bool().Draw(rt, "hasEE")
		hasNE := rapid.Bool().Draw(rt, "hasNE")
		hasCancel := rapid.Bool().Draw(rt, "hasCancel")

		var parts []error
		if hasOU {
			parts = append(parts, oue)
		}
		if hasLH {
			parts = append(parts, &LockHeldError{Path: "a.lock"})
		}
		if hasSF {
			parts = append(parts, &StorageFailureError{Path: "a", Op: "open", Err: cleanErr})
		}
		if hasOR {
			parts = append(parts, &OutsideRootError{Path: "../x"})
		}
		if hasEE {
			parts = append(parts, &EntryExistsError{Path: "a"})
		}
		if hasNE {
			parts = append(parts, &NoEntryError{Path: "a"})
		}
		if hasCancel {
			parts = append(parts, context.Canceled)
		}
		joined := errors.Join(parts...)
		got := Classify(joined)

		want := KindNone
		switch {
		case hasOU:
			want = KindOutcomeUnknown
		case hasLH:
			want = KindLockHeld
		case hasSF:
			want = KindStorageFailure
		case hasOR:
			want = KindOutsideRoot
		case hasEE:
			want = KindEntryExists
		case hasNE:
			want = KindNoEntry
		case hasCancel:
			want = KindCanceled
		}
		if got.Kind != want {
			rt.Fatalf("Classify(%v).Kind = %v, want %v", joined, got.Kind, want)
		}
		assertNoInternal(rt, got.Cause)
		assertNoInternal(rt, got.PriorErr)
		assertNoInternal(rt, got.CleanupErr)
		assertNoInternal(rt, got.CombinedCause())
	})
}
