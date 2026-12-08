package object

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
	"testing"
)

func TestErrorKindsAndStructuredData(t *testing.T) {
	sentinels := []ErrorKind{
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
	}

	sha1ID, err := ParseID(SHA1, "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391")
	if err != nil {
		t.Fatal(err)
	}
	sha256ID, err := ParseID(SHA256, "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813")
	if err != nil {
		t.Fatal(err)
	}

	instances := []struct {
		err     error
		kind    ErrorKind
		wantMsg string
	}{
		{
			err: &CapabilityUnavailableError{
				Capability: "pack-inventory",
				Subject:    "mem-store",
			},
			kind:    ErrCapabilityUnavailable,
			wantMsg: "capability unavailable: pack-inventory",
		},
		{
			err: &CallbackFailedError{
				Callback: "visitor",
				Subject:  "walk",
				Cause:    ErrOutcomeUnknown,
			},
			kind:    ErrCallbackFailed,
			wantMsg: "callback \"visitor\" failed: outcome unknown",
		},
		{
			err: &OutcomeUnknownError{
				Subject:         "ref-update",
				RenameCompleted: true,
				Cause:           context.Canceled,
			},
			kind:    ErrOutcomeUnknown,
			wantMsg: "outcome unknown for \"ref-update\": context canceled",
		},
		{
			err:     &InvalidKindError{Kind: Kind(9)},
			kind:    ErrInvalidKind,
			wantMsg: "invalid object kind: 9 (unknown)",
		},
		{
			err:     &InvalidIDError{Format: FormatUnset},
			kind:    ErrInvalidID,
			wantMsg: "object: invalid object id",
		},
		{
			err:     &InvalidIDError{Format: SHA1},
			kind:    ErrInvalidID,
			wantMsg: "invalid sha1 object id",
		},
		{
			err:     &FormatMismatchError{Expected: SHA1, Actual: SHA256, ID: sha256ID},
			kind:    ErrFormatMismatch,
			wantMsg: "hash format mismatch: expected sha1, got sha256",
		},
		{
			err:     &InvalidLookupArgumentError{ID: ID{}},
			kind:    ErrInvalidLookupArgument,
			wantMsg: "invalid lookup argument: unset object id",
		},
		{
			err:     &InvalidPrefixError{Format: SHA1, Prefix: "xyz"},
			kind:    ErrInvalidPrefix,
			wantMsg: "invalid sha1 object id prefix \"xyz\"",
		},
		{
			err:     &MissingObjectError{ID: sha1ID},
			kind:    ErrNotFound,
			wantMsg: "object not found: " + sha1ID.String(),
		},
		{
			err:     &AmbiguousPrefixError{Prefix: "e69d", Candidates: []ID{sha1ID, sha256ID}},
			kind:    ErrAmbiguousPrefix,
			wantMsg: "ambiguous object id prefix \"e69d\" (2 matches)",
		},
		{
			err:     &LengthOutOfRangeError{Kind: KindBlob, Length: -1},
			kind:    ErrLengthOutOfRange,
			wantMsg: "object length out of range for blob: -1",
		},
		{
			err:     &LengthMismatchError{Declared: 10, Actual: 4},
			kind:    ErrLengthMismatch,
			wantMsg: "object content length mismatch: declared 10, read 4",
		},
		{
			err:     &InvalidContentReadError{Count: -1, BufferSize: 8},
			kind:    ErrInvalidContentRead,
			wantMsg: "invalid content read count -1 for buffer of 8 bytes",
		},
		{
			err:     &CollisionDetectedError{SHA1: sha1ID},
			kind:    ErrCollisionDetected,
			wantMsg: "sha1 collision attack detected for digest " + sha1ID.String(),
		},
		{
			err:     &UnexpectedObjectTypeError{ID: sha1ID, Expected: KindTree, Actual: KindBlob},
			kind:    ErrUnexpectedObjectType,
			wantMsg: "unexpected object kind: expected tree, got blob",
		},
		{
			err:     &MalformedObjectError{Field: "author", Offset: 42, Detail: "missing '<'"},
			kind:    ErrMalformedObject,
			wantMsg: "malformed object author at offset 42: missing '<'",
		},
		{
			err:     &MissingFieldError{Field: "committer"},
			kind:    ErrMissingField,
			wantMsg: "missing object field: committer",
		},
		{
			err:     &DuplicateFieldError{Field: "author", Offsets: []uint64{10, 50}},
			kind:    ErrDuplicateField,
			wantMsg: "duplicate object field author at offsets [10 50]",
		},
		{
			err:     &TimeOutOfRangeError{Seconds: 100, OffsetMinutes: 6000},
			kind:    ErrTimeOutOfRange,
			wantMsg: "recorded time out of range: seconds=100 offsetMinutes=6000",
		},
		{
			err:     &CorruptError{ID: sha1ID, Detail: "zlib failure"},
			kind:    ErrCorrupt,
			wantMsg: "corrupt object " + sha1ID.String() + ": zlib failure",
		},
		{
			err:     &StorageFailureError{ID: sha1ID, Cause: ErrOutcomeUnknown},
			kind:    ErrStorageFailure,
			wantMsg: "object storage failure for " + sha1ID.String() + ": outcome unknown",
		},
		{
			err:     &StaleError{ID: sha1ID, Detail: "pack removed"},
			kind:    ErrStale,
			wantMsg: "stale content stream for " + sha1ID.String() + ": pack removed",
		},
		{
			err:     &SizeOutOfRangeError{ID: sha1ID, Digits: "18446744073709551616", MaxSupported: ^uint64(0)},
			kind:    ErrSizeOutOfRange,
			wantMsg: "object " + sha1ID.String() + " declared size 18446744073709551616 exceeds max supported 18446744073709551615",
		},
		{
			err:     &InvalidObjectError{Check: "badFilemode", Field: "mode", Detail: "invalid mode"},
			kind:    ErrInvalidObject,
			wantMsg: "invalid object (badFilemode on mode): invalid mode",
		},
		{
			err:     &InvalidObjectError{Check: "badTree", Detail: "corrupt tree"},
			kind:    ErrInvalidObject,
			wantMsg: "invalid object (badTree): corrupt tree",
		},
	}

	for i, s1 := range sentinels {
		if s1.Error() != string(s1) || s1.Error() == "" {
			t.Fatalf("sentinel %d (%q) invalid Error()", i, s1)
		}
		for j, s2 := range sentinels {
			if i != j && errors.Is(s1, s2) {
				t.Fatalf("sentinel %q matched distinct sentinel %q", s1, s2)
			}
		}
	}

	for _, tc := range instances {
		if got := tc.err.Error(); got != tc.wantMsg {
			t.Fatalf("Error() = %q, want %q", got, tc.wantMsg)
		}
		for _, s := range sentinels {
			wantMatch := s == tc.kind
			if got := errors.Is(tc.err, s); got != wantMatch {
				t.Fatalf("errors.Is(%T, %q) = %v, want %v", tc.err, s, got, wantMatch)
			}
		}
	}
}

func TestCancellation(t *testing.T) {
	if err := checkContext(context.Background()); err != nil {
		t.Fatalf("checkContext(Background) = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := checkContext(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("checkContext(cancelled) = %v, want context.Canceled", err)
	}

	lockErr := &LockHeldError{Lock: "pack-gc"}
	if !errors.Is(lockErr, ErrLockHeld) || lockErr.Error() != `object lock "pack-gc" is held` {
		t.Fatalf("LockHeldError = %q (%v), want %q", lockErr.Error(), lockErr, `object lock "pack-gc" is held`)
	}

	sfErr := &StorageFailureError{ID: ID{}, Location: "objects/aa/bb", Cause: io.ErrUnexpectedEOF}
	if !errors.Is(sfErr, ErrStorageFailure) || sfErr.Cause != io.ErrUnexpectedEOF || sfErr.Error() != `object storage failure at "objects/aa/bb": unexpected EOF` {
		t.Fatalf("StorageFailureError mismatch: %q (%+v)", sfErr.Error(), sfErr)
	}

	defer func() {
		if r := recover(); r != "object: nil context.Context is misuse" {
			t.Fatalf("checkContext(nil) panic = %v, want exact misuse message", r)
		}
	}()
	//nolint:staticcheck // Intentionally testing nil context misuse panic under REQ-operations-misuse.
	_ = checkContext(nil)
}

type customJoinedError struct {
	label string
	errs  []error
}

func (e *customJoinedError) Error() string   { return e.label }
func (e *customJoinedError) Unwrap() []error { return e.errs }

type customSentinelWrapper struct {
	sentinel ErrorKind
	inner    error
}

func (e *customSentinelWrapper) Error() string        { return fmt.Sprintf("wrapped: %v", e.inner) }
func (e *customSentinelWrapper) Unwrap() error        { return e.inner }
func (e *customSentinelWrapper) Is(target error) bool { return target == e.sentinel }

func mustParseTestID(t *testing.T, format Format, hexStr string) ID {
	t.Helper()
	id, err := ParseID(format, hexStr)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAttachErrorHelpersImmutabilityAndConcurrency(t *testing.T) {
	id1 := mustParseTestID(t, SHA1, "1111111111111111111111111111111111111111")
	id2 := mustParseTestID(t, SHA1, "2222222222222222222222222222222222222222")

	// 1. Direct & wrapped CorruptError copy values and clone slices.
	rawType := []byte("badtype")
	origCorrupt := &CorruptError{DeclaredType: rawType, Detail: "corrupt"}
	wrappedCorrupt := fmt.Errorf("stream failure: %w", origCorrupt)

	attSrc := AttachSourceErrorID(id1, wrappedCorrupt)
	if origCorrupt.ID.IsSet() {
		t.Fatalf("AttachSourceErrorID mutated origCorrupt.ID: %+v", origCorrupt)
	}
	var gotCorrupt *CorruptError
	if !errors.As(attSrc, &gotCorrupt) || gotCorrupt == origCorrupt || gotCorrupt.ID != id1 {
		t.Fatalf("unexpected attached CorruptError: %+v", gotCorrupt)
	}
	rawType[0] = 'X'
	if !bytes.Equal(gotCorrupt.DeclaredType, []byte("badtype")) {
		t.Fatalf("CorruptError.DeclaredType was not defensively cloned: %q", gotCorrupt.DeclaredType)
	}

	leafA := &MissingObjectError{}
	customJoined := &customJoinedError{label: "custom-join", errs: []error{leafA}}
	attCustomJoin := AttachSourceErrorID(id1, customJoined)
	if attCustomJoin.Error() != "custom-join" || leafA.ID.IsSet() {
		t.Fatalf("customJoined attachment mismatch: %q, leaf=%+v", attCustomJoin.Error(), leafA)
	}

	customSingle := &customSentinelWrapper{sentinel: ErrCallbackFailed, inner: leafA}
	attCustomSingle := AttachSourceErrorID(id2, customSingle)
	if !errors.Is(attCustomSingle, ErrCallbackFailed) || !errors.Is(attCustomSingle, ErrNotFound) || leafA.ID.IsSet() {
		t.Fatalf("customSingle attachment lost sentinel or mutated leaf: %v", attCustomSingle)
	}

	// Concurrent attachment on shared cached error values is data-race-free under -race.
	sharedMissing := &MissingObjectError{}
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			targetID := id1
			if worker%2 == 1 {
				targetID = id2
			}
			for range 50 {
				e1 := AttachSourceErrorID(targetID, sharedMissing)
				var m *MissingObjectError
				if !errors.As(e1, &m) || m.ID != targetID {
					t.Errorf("concurrent AttachSourceErrorID got %+v, want %s", m, targetID)
				}
			}
		}(g)
	}
	wg.Wait()
	if sharedMissing.ID.IsSet() || sharedMissing.BaseID.IsSet() {
		t.Fatalf("concurrent attachment mutated sharedMissing: %+v", sharedMissing)
	}
}

func TestAttachHelpersPreserveOuterWrappersAndMidStringFormat(t *testing.T) {
	id1 := mustParseTestID(t, SHA1, "1111111111111111111111111111111111111111")

	unexpSingle := &customSentinelWrapper{sentinel: ErrCallbackFailed, inner: &MissingObjectError{}}
	attSingle := AttachSourceErrorID(id1, unexpSingle)
	if !errors.Is(attSingle, ErrCallbackFailed) {
		t.Fatalf("errors.Is failed on single wrapper: %v", attSingle)
	}
	var gotLeaf *MissingObjectError
	if !errors.As(attSingle, &gotLeaf) || gotLeaf.ID != id1 {
		t.Fatalf("expected attached ID %s on inner leaf, got %+v", id1, gotLeaf)
	}

	unexpMulti := &customJoinedError{label: "multi-batch", errs: []error{&MissingObjectError{}}}
	attMulti := AttachSourceErrorID(id1, unexpMulti)
	var gotMultiLeaf *MissingObjectError
	if !errors.As(attMulti, &gotMultiLeaf) || gotMultiLeaf.ID != id1 {
		t.Fatalf("errors.As failed on custom multi wrapper leaf: %+v", gotMultiLeaf)
	}

	midWrapped := fmt.Errorf("failed (%w) while reading", &MissingObjectError{})
	attMid := AttachSourceErrorID(id1, midWrapped)
	var gotMidLeaf *MissingObjectError
	if !errors.As(attMid, &gotMidLeaf) || gotMidLeaf.ID != id1 {
		t.Fatalf("mid-string errors.As failed: %+v", gotMidLeaf)
	}

	multiFmtLeaf1 := &MissingObjectError{}
	multiFmtLeaf2 := &MissingObjectError{}
	multiFmt := fmt.Errorf("first=(%w) keep=(%w) second=(%w)", multiFmtLeaf1, io.ErrUnexpectedEOF, multiFmtLeaf2)
	attMultiFmt := AttachSourceErrorID(id1, multiFmt)
	if !errors.Is(attMultiFmt, io.ErrUnexpectedEOF) || !errors.Is(attMultiFmt, ErrNotFound) {
		t.Fatalf("multi-%%w lost wrapped error: %v", attMultiFmt)
	}
	if multiFmtLeaf1.ID.IsSet() || multiFmtLeaf2.ID.IsSet() {
		t.Fatalf("multi-%%w leaves mutated in place: %+v / %+v", multiFmtLeaf1, multiFmtLeaf2)
	}

	if got := AttachSourceErrorID(id1, nil); got != nil {
		t.Fatalf("AttachSourceErrorID(nil) = %#v, want nil", got)
	}

	baseID := mustParseTestID(t, SHA1, "2222222222222222222222222222222222222222")
	for _, tc := range []error{
		&MissingObjectError{},
		&CorruptError{DeclaredType: []byte("blob")},
		&StorageFailureError{},
		&StaleError{},
		&CollisionDetectedError{},
		&LengthOutOfRangeError{},
		&SizeOutOfRangeError{},
		&UnexpectedObjectTypeError{},
		&MalformedObjectError{},
		&InvalidKindError{},
	} {
		att1 := AttachSourceErrorID(id1, tc)
		if att1 == tc {
			t.Fatalf("AttachSourceErrorID did not copy %T", tc)
		}
		if att2 := AttachSourceErrorID(baseID, att1); att2 != att1 {
			t.Fatalf("AttachSourceErrorID overwrote already-set ID on %T", tc)
		}
	}
	for _, tc := range []error{
		&MissingObjectError{ID: baseID},
		&CorruptError{ID: baseID, DeclaredType: []byte("commit")},
		&StorageFailureError{ID: baseID},
		&StaleError{ID: baseID},
		&CollisionDetectedError{ID: baseID},
		&LengthOutOfRangeError{ID: baseID},
	} {
		att := AttachBaseErrorID(id1, baseID, tc)
		if att == tc {
			t.Fatalf("AttachBaseErrorID did not copy %T", tc)
		}
	}
	// Typed nil pointers do not panic and return unchanged.
	var typedNilMissing *MissingObjectError
	var typedNilCorrupt *CorruptError
	var typedNilWrapped *wrappedCopyError
	var typedNilJoined *joinedCopyError
	var dstMissing *MissingObjectError
	if errors.Is(typedNilWrapped, ErrNotFound) || errors.As(typedNilWrapped, &dstMissing) || errors.Unwrap(typedNilWrapped) != nil {
		t.Fatalf("typed-nil *wrappedCopyError matched Is/As/Unwrap")
	}
	if errors.Is(typedNilJoined, ErrNotFound) || errors.As(typedNilJoined, &dstMissing) || typedNilJoined.Unwrap() != nil {
		t.Fatalf("typed-nil *joinedCopyError matched Is/As/Unwrap")
	}
	if got := AttachSourceErrorID(id1, typedNilMissing); got != error(typedNilMissing) {
		t.Fatalf("AttachSourceErrorID(typedNilMissing) = %#v", got)
	}
	if got := AttachBaseErrorID(id1, baseID, typedNilCorrupt); got != error(typedNilCorrupt) {
		t.Fatalf("AttachBaseErrorID(typedNilCorrupt) = %#v", got)
	}

	var typedNilOutside *OutsideRootError
	if got := typedNilOutside.Error(); got != ErrOutsideRoot.Error() {
		t.Fatalf("(*OutsideRootError)(nil).Error() = %q, want %q", got, ErrOutsideRoot.Error())
	}
	if errors.Is(typedNilOutside, ErrOutsideRoot) {
		t.Fatal("errors.Is((*OutsideRootError)(nil), ErrOutsideRoot) = true, want false")
	}
	outErr := &OutsideRootError{Component: "..", Position: 1}
	if !errors.Is(outErr, ErrOutsideRoot) || errors.Is(outErr, ErrNotFound) {
		t.Fatalf("OutsideRootError Is mismatch: %v", outErr)
	}
	if got, want := outErr.Error(), "object: path component \"..\" at 1 is outside root"; got != want {
		t.Fatalf("OutsideRootError.Error() = %q, want %q", got, want)
	}

	var typedNilOutcome *OutcomeUnknownError
	if got := typedNilOutcome.Error(); got != ErrOutcomeUnknown.Error() {
		t.Fatalf("(*OutcomeUnknownError)(nil).Error() = %q, want %q", got, ErrOutcomeUnknown.Error())
	}
	if errors.Is(typedNilOutcome, ErrOutcomeUnknown) {
		t.Fatal("errors.Is((*OutcomeUnknownError)(nil), ErrOutcomeUnknown) = true, want false")
	}
	outcomeOrig := &OutcomeUnknownError{
		Subject:         "pack/pack-abc.bitmap",
		RenameCompleted: true,
		Cause:           io.ErrUnexpectedEOF,
	}
	wrappedOutcome := fmt.Errorf("publish failed: %w", outcomeOrig)
	joinedOutcome := errors.Join(outcomeOrig, &MissingObjectError{})
	attOutcome := AttachSourceErrorID(id1, wrappedOutcome)
	attBaseOutcome := AttachBaseErrorID(id1, baseID, wrappedOutcome)
	attJoinedOutcome := AttachSourceErrorID(id1, joinedOutcome)
	for _, cand := range []error{outcomeOrig, attOutcome, attBaseOutcome, attJoinedOutcome} {
		var gotOU *OutcomeUnknownError
		if !errors.Is(cand, ErrOutcomeUnknown) || !errors.As(cand, &gotOU) || gotOU.Subject != "pack/pack-abc.bitmap" || !gotOU.RenameCompleted {
			t.Fatalf("OutcomeUnknownError RenameCompleted not preserved in %#v: got %+v", cand, gotOU)
		}
	}
}

func TestInvalidAbbrevOptionsError(t *testing.T) {
	t.Parallel()

	var nilErr *InvalidAbbrevOptionsError
	if got := nilErr.Error(); got != ErrInvalidAbbrevOptions.Error() {
		t.Fatalf("nil.Error() = %q, want %q", got, ErrInvalidAbbrevOptions.Error())
	}
	if nilErr.Unwrap() != nil {
		t.Fatalf("nil.Unwrap() = %v, want nil", nilErr.Unwrap())
	}
	if errors.Is(error(nilErr), ErrInvalidAbbrevOptions) {
		t.Fatal("typed-nil *InvalidAbbrevOptionsError falsely matched ErrInvalidAbbrevOptions")
	}

	cause := errors.New("bad value")
	err := &InvalidAbbrevOptionsError{
		Option: "AbbrevLen",
		Value:  "3",
		Reason: "too short",
		Cause:  cause,
	}
	if !errors.Is(err, ErrInvalidAbbrevOptions) {
		t.Fatalf("errors.Is(err, ErrInvalidAbbrevOptions) = false")
	}
	if !errors.Is(err, cause) {
		t.Fatalf("errors.Is(err, cause) = false")
	}
	if !strings.Contains(err.Error(), "AbbrevLen") || !strings.Contains(err.Error(), "too short") || !strings.Contains(err.Error(), "bad value") {
		t.Fatalf("unexpected Error(): %q", err.Error())
	}
}

func TestCauseUnwrappingAndPrecedenceIsolation(t *testing.T) {
	t.Parallel()

	var nilSF *StorageFailureError
	var nilOU *OutcomeUnknownError
	var nilCB *CallbackFailedError
	if nilSF.Unwrap() != nil {
		t.Fatal("typed-nil *StorageFailureError Unwrap should return nil")
	}
	if nilOU.Unwrap() != nil || nilOU.RewriteInner(fs.ErrClosed) != nil {
		t.Fatal("typed-nil *OutcomeUnknownError Unwrap/RewriteInner should return nil")
	}
	if nilCB.Unwrap() != nil || nilCB.RewriteInner(fs.ErrClosed) != nil {
		t.Fatal("typed-nil *CallbackFailedError Unwrap/RewriteInner should return nil")
	}

	closedSF := &StorageFailureError{Location: "pack", Cause: fmt.Errorf("store closed: %w", fs.ErrClosed)}
	if !errors.Is(closedSF, ErrStorageFailure) || !errors.Is(closedSF, fs.ErrClosed) {
		t.Fatalf("closedSF = %v, want ErrStorageFailure wrapping fs.ErrClosed", closedSF)
	}
	nestedClosedSF := &StorageFailureError{Location: "outer", Cause: closedSF}
	if !errors.Is(nestedClosedSF, ErrStorageFailure) || !errors.Is(nestedClosedSF, fs.ErrClosed) {
		t.Fatalf("nestedClosedSF = %v, want ErrStorageFailure wrapping fs.ErrClosed", nestedClosedSF)
	}
	priorSentinel := errors.New("primary write error")
	cleanupSentinel := errors.New("rollback cleanup error")
	dualSF := &StorageFailureError{Location: "idx", PriorCause: priorSentinel, Cause: cleanupSentinel}
	if !errors.Is(dualSF, ErrStorageFailure) || !errors.Is(dualSF, priorSentinel) || !errors.Is(dualSF, cleanupSentinel) {
		t.Fatalf("dualSF = %v, want ErrStorageFailure wrapping both PriorCause and Cause", dualSF)
	}
	cancelCleanupSF := &StorageFailureError{Location: "idx", PriorCause: context.Canceled, Cause: cleanupSentinel}
	if errors.Is(cancelCleanupSF, context.Canceled) || !errors.Is(cancelCleanupSF, cleanupSentinel) {
		t.Fatalf("cancelCleanupSF = %v, want cleanupSentinel unwrapped without leaking context.Canceled", cancelCleanupSF)
	}

	permOU := &OutcomeUnknownError{Subject: "shallow", RenameCompleted: true, Cause: fs.ErrPermission}
	if !errors.Is(permOU, ErrOutcomeUnknown) || !errors.Is(permOU, fs.ErrPermission) {
		t.Fatalf("permOU = %v, want ErrOutcomeUnknown wrapping fs.ErrPermission", permOU)
	}

	extSentinel := errors.New("external callback failure")
	cbErr := &CallbackFailedError{Callback: "hook", Cause: extSentinel}
	if !errors.Is(cbErr, ErrCallbackFailed) || !errors.Is(cbErr, extSentinel) {
		t.Fatalf("cbErr = %v, want ErrCallbackFailed wrapping extSentinel", cbErr)
	}

	for _, masked := range []error{
		context.Canceled,
		context.DeadlineExceeded,
		io.EOF,
		io.ErrUnexpectedEOF,
		ErrInvalidContentRead,
		&InvalidContentReadError{Count: -1, BufferSize: 8},
	} {
		sf := &StorageFailureError{Location: "pack", Cause: masked}
		if errors.Is(sf, context.Canceled) || errors.Is(sf, context.DeadlineExceeded) || errors.Is(sf, io.EOF) || errors.Is(sf, io.ErrUnexpectedEOF) || errors.Is(sf, ErrInvalidContentRead) {
			t.Fatalf("StorageFailureError leaked masked cause %T (%v) through errors.Is", masked, masked)
		}
		ou := &OutcomeUnknownError{Subject: "pack", Cause: masked}
		if errors.Is(ou, context.Canceled) || errors.Is(ou, context.DeadlineExceeded) || errors.Is(ou, io.EOF) || errors.Is(ou, io.ErrUnexpectedEOF) || errors.Is(ou, ErrInvalidContentRead) {
			t.Fatalf("OutcomeUnknownError leaked masked cause %T (%v) through errors.Is", masked, masked)
		}
	}

	idOuter := mustParseTestID(t, SHA1, "1111111111111111111111111111111111111111")
	idInner := mustParseTestID(t, SHA1, "2222222222222222222222222222222222222222")
	innerUnset := &StorageFailureError{Location: "inner", Cause: fs.ErrClosed}
	outerSet := &StorageFailureError{ID: idOuter, Location: "outer", Cause: innerUnset}
	rewritten := AttachSourceErrorID(idInner, outerSet)
	rewrittenSF, ok := rewritten.(*StorageFailureError)
	if !ok || rewrittenSF == outerSet || rewrittenSF.ID != idOuter {
		t.Fatalf("AttachSourceErrorID did not preserve *StorageFailureError outer type: %T %+v", rewritten, rewritten)
	}
	innerRewritten, ok := rewrittenSF.Cause.(*StorageFailureError)
	if !ok || innerRewritten.ID != idInner || innerUnset.ID.IsSet() || !errors.Is(rewritten, fs.ErrClosed) {
		t.Fatalf("AttachSourceErrorID nested rewrite mismatch: inner=%+v origInner=%+v", innerRewritten, innerUnset)
	}
}
