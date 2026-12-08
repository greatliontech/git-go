package translate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"pgregory.net/rapid"
)

func TestErrorsSentinelsAndRewriting(t *testing.T) {
	t.Parallel()

	sID := mustID(t, object.SHA1, 0x11)
	nID := mustID(t, object.SHA1, 0x22)
	depID := mustID(t, object.SHA1, 0x33)
	cID := mustID(t, object.SHA256, 0xaa)

	// 1. UnmappedIDError
	unmapped := &UnmappedIDError{
		RequestedID:  cID,
		NativeID:     nID,
		TargetFormat: object.SHA1,
		Location:     "mem:test",
	}
	if !errors.Is(unmapped, ErrUnmappedID) {
		t.Fatalf("expected errors.Is(unmapped, ErrUnmappedID)")
	}
	if unmapped.TranslatedNativeID() != nID {
		t.Fatalf("TranslatedNativeID() = %v, want %v", unmapped.TranslatedNativeID(), nID)
	}
	withSrc, changed := unmapped.WithSourceID(sID)
	if !changed || withSrc == nil {
		t.Fatalf("WithSourceID on unset ID = (%v, %v), want changed", withSrc, changed)
	}
	withSrcTyped := withSrc.(*UnmappedIDError)
	if withSrcTyped.ID != sID || !strings.Contains(withSrcTyped.Error(), sID.String()) {
		t.Fatalf("unexpected WithSourceID result: %+v (%q)", withSrcTyped, withSrcTyped.Error())
	}
	if _, changedAgain := withSrcTyped.WithSourceID(nID); changedAgain {
		t.Fatalf("WithSourceID on already-set ID should report false")
	}
	var nilUnmapped *UnmappedIDError
	if _, nilChanged := nilUnmapped.WithSourceID(sID); nilChanged {
		t.Fatalf("WithSourceID on nil receiver should report false")
	}
	attachedUnmapped := AttachUnmappedErrorInfo(sID, object.SHA256, fmt.Errorf("wrap: %w", &UnmappedIDError{}))
	var gotUE *UnmappedIDError
	if !errors.As(attachedUnmapped, &gotUE) || gotUE.ID != sID || gotUE.TargetFormat != object.SHA256 {
		t.Fatalf("AttachUnmappedErrorInfo = %#v (%v)", gotUE, attachedUnmapped)
	}

	// 2. TranslationConflictError
	conflictWithLoc := &TranslationConflictError{
		ID:       sID,
		NativeID: nID,
		Location: "objects/loose-object-idx",
		Reason:   "storage id mapped to multiple compatibility ids",
	}
	if !errors.Is(conflictWithLoc, ErrTranslationConflict) {
		t.Fatalf("expected errors.Is(conflictWithLoc, ErrTranslationConflict)")
	}
	if got, ok := ExtractTranslatedNativeID(conflictWithLoc); !ok || got != nID {
		t.Fatalf("ExtractTranslatedNativeID(conflictWithLoc) = (%v, %v), want (%v, true)", got, ok, nID)
	}
	if got := conflictWithLoc.Error(); got != `translation conflict in "objects/loose-object-idx": storage id mapped to multiple compatibility ids` {
		t.Fatalf("Error() with Location = %q", got)
	}
	conflictNoLoc := &TranslationConflictError{Reason: "duplicate"}
	if got := conflictNoLoc.Error(); got != "translation conflict: duplicate" {
		t.Fatalf("Error() without Location = %q", got)
	}

	// 3. TranslationUnavailableError
	unavailReason := &TranslationUnavailableError{Reason: "shallow boundary"}
	if !errors.Is(unavailReason, ErrTranslationUnavailable) || unavailReason.Error() != "translation unavailable: shallow boundary" {
		t.Fatalf("unexpected TranslationUnavailableError with reason: %q", unavailReason.Error())
	}
	unavailEmpty := &TranslationUnavailableError{}
	if !errors.Is(unavailEmpty, ErrTranslationUnavailable) || unavailEmpty.Error() != ErrTranslationUnavailable.Error() {
		t.Fatalf("unexpected TranslationUnavailableError without reason: %q", unavailEmpty.Error())
	}

	// 4. UntranslatableObjectError
	untransOff := &UntranslatableObjectError{Kind: object.KindTree, Offset: 12, HasOffset: true, Reason: "bad mode"}
	if !errors.Is(untransOff, ErrUntranslatableObject) || !strings.Contains(untransOff.Error(), "offset 12") {
		t.Fatalf("unexpected UntranslatableObjectError(offset): %q", untransOff.Error())
	}
	untransWithSrc, uChanged := untransOff.WithSourceID(sID)
	if !uChanged || untransWithSrc.(*UntranslatableObjectError).ID != sID {
		t.Fatalf("UntranslatableObjectError.WithSourceID failed: (%v, %v)", untransWithSrc, uChanged)
	}
	var nilUntrans *UntranslatableObjectError
	if _, nilUChanged := nilUntrans.WithSourceID(sID); nilUChanged {
		t.Fatalf("WithSourceID on nil UntranslatableObjectError should report false")
	}
	untransCycle := &UntranslatableObjectError{Kind: object.KindCommit, Cycle: []object.ID{sID, nID, sID}}
	if !strings.Contains(untransCycle.Error(), "dependency cycle") {
		t.Fatalf("unexpected UntranslatableObjectError(cycle): %q", untransCycle.Error())
	}
	attachedUntrans := AttachUntranslatableErrorInfo(cID, nID, "mem:tbl", untransOff)
	var gotUO *UntranslatableObjectError
	if !errors.As(attachedUntrans, &gotUO) || gotUO.ID != cID || gotUO.NativeID != nID || gotUO.Location != "mem:tbl" {
		t.Fatalf("AttachUntranslatableErrorInfo = %#v (%v)", gotUO, attachedUntrans)
	}

	// 5. InconsistentPartsError
	incPath := &InconsistentPartsError{Part: "mapping-table", Path: "objects/loose-object-idx", Reason: "mismatch"}
	if !errors.Is(incPath, ErrInconsistentParts) || incPath.Error() != `inconsistent repository part mapping-table ("objects/loose-object-idx"): mismatch` {
		t.Fatalf("unexpected InconsistentPartsError(path): %q", incPath.Error())
	}
	incNoPath := &InconsistentPartsError{Part: "mapping-table", Reason: "mismatch"}
	if incNoPath.Error() != "inconsistent repository part mapping-table: mismatch" {
		t.Fatalf("unexpected InconsistentPartsError(no path): %q", incNoPath.Error())
	}

	// 6. AttachTranslatedReadError & ExtractTranslatedNativeID
	for _, leaf := range []error{
		&object.MissingObjectError{ID: nID},
		&object.CorruptError{ID: nID, Detail: "corrupt"},
		&object.StorageFailureError{ID: nID, Location: "p"},
		&object.StaleError{ID: nID},
		&object.SizeOutOfRangeError{ID: nID},
		&object.UnexpectedObjectTypeError{ID: nID, Expected: object.KindBlob, Actual: object.KindTree},
		&object.MalformedObjectError{ID: nID},
		&object.CollisionDetectedError{ID: nID},
		&object.LengthOutOfRangeError{ID: nID},
		&promisor.PromisedError{ID: nID},
		context.Canceled,
		context.DeadlineExceeded,
	} {
		rewritten := AttachTranslatedReadError(cID, nID, leaf)
		gotNat, ok := ExtractTranslatedNativeID(rewritten)
		if !ok || gotNat != nID {
			t.Fatalf("AttachTranslatedReadError(%T): ExtractTranslatedNativeID = (%v, %v), want (%v, true)", leaf, gotNat, ok, nID)
		}
	}

	depUnmapped := AttachTranslatedReadError(cID, nID, &UnmappedIDError{ID: depID, TargetFormat: object.SHA256})
	if !errors.As(depUnmapped, &gotUE) || gotUE.RequestedID != cID || gotUE.DependencyID != depID || gotUE.NativeID != nID {
		t.Fatalf("AttachTranslatedReadError(dependency UnmappedIDError) = %#v", gotUE)
	}
	if _, ok := ExtractTranslatedNativeID(errors.New("plain")); ok {
		t.Fatalf("ExtractTranslatedNativeID on plain error should report false")
	}

	var (
		nilConflict *TranslationConflictError
		nilUnavail  *TranslationUnavailableError
		nilInc      *InconsistentPartsError
		nilReadErr  *translatedReadError
	)
	if nilUnmapped.Error() != "<nil>" || nilUnmapped.Is(ErrUnmappedID) || nilUnmapped.TranslatedNativeID().IsSet() {
		t.Fatalf("typed-nil UnmappedIDError misbehaved")
	}
	if nilConflict.Error() != "<nil>" || nilConflict.Is(ErrTranslationConflict) || nilConflict.TranslatedNativeID().IsSet() {
		t.Fatalf("typed-nil TranslationConflictError misbehaved")
	}
	if nilUnavail.Error() != "<nil>" || nilUnavail.Is(ErrTranslationUnavailable) {
		t.Fatalf("typed-nil TranslationUnavailableError misbehaved")
	}
	if nilUntrans.Error() != "<nil>" || nilUntrans.Is(ErrUntranslatableObject) || nilUntrans.TranslatedNativeID().IsSet() {
		t.Fatalf("typed-nil UntranslatableObjectError misbehaved")
	}
	if nilInc.Error() != "<nil>" || nilInc.Is(ErrInconsistentParts) {
		t.Fatalf("typed-nil InconsistentPartsError misbehaved")
	}
	if nilReadErr.Error() != "<nil>" || nilReadErr.Unwrap() != nil || nilReadErr.TranslatedNativeID().IsSet() {
		t.Fatalf("typed-nil translatedReadError misbehaved")
	}
	sentinel := errors.New("inner")
	if nilReadErr.RewriteInner(sentinel) != sentinel {
		t.Fatalf("typed-nil translatedReadError.RewriteInner misbehaved")
	}
	if _, ok := ExtractTranslatedNativeID(error(nilUnmapped)); ok {
		t.Fatalf("ExtractTranslatedNativeID on typed-nil UnmappedIDError reported true")
	}
}

func TestErrorFormattingAndAttributionProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		fmtChoice := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "fmt")
		oppFmt, _ := OppositeFormat(fmtChoice)
		raw := rapid.SliceOfN(rapid.Byte(), fmtChoice.RawSize(), fmtChoice.RawSize()).
			Filter(func(b []byte) bool {
				for _, v := range b {
					if v != 0 {
						return true
					}
				}
				return false
			}).Draw(rt, "raw")
		id, err := object.IDFromRawBytes(fmtChoice, raw)
		if err != nil {
			rt.Fatalf("IDFromRawBytes: %v", err)
		}
		oppRaw := rapid.SliceOfN(rapid.Byte(), oppFmt.RawSize(), oppFmt.RawSize()).
			Filter(func(b []byte) bool {
				for _, v := range b {
					if v != 0 {
						return true
					}
				}
				return false
			}).Draw(rt, "oppRaw")
		reqID, err := object.IDFromRawBytes(oppFmt, oppRaw)
		if err != nil {
			rt.Fatalf("IDFromRawBytes(opp): %v", err)
		}
		loc := rapid.StringMatching(`[a-z0-9/._-]{0,20}`).Draw(rt, "loc")
		reason := rapid.StringMatching(`[a-z ]{1,24}`).Draw(rt, "reason")

		ue := &UnmappedIDError{ID: id, NativeID: id, TargetFormat: oppFmt, Location: loc}
		if !errors.Is(ue, ErrUnmappedID) || !strings.Contains(ue.Error(), id.String()) {
			rt.Fatalf("unexpected UnmappedIDError formatting: %q", ue.Error())
		}

		ce := &TranslationConflictError{ID: id, NativeID: id, Location: loc, Reason: reason}
		if !errors.Is(ce, ErrTranslationConflict) || !strings.Contains(ce.Error(), reason) {
			rt.Fatalf("unexpected TranslationConflictError formatting: %q", ce.Error())
		}

		rewritten := AttachTranslatedReadError(reqID, id, &object.MissingObjectError{ID: id})
		gotNat, ok := ExtractTranslatedNativeID(rewritten)
		if !errors.Is(rewritten, object.ErrNotFound) || !ok || gotNat != id {
			rt.Fatalf("unexpected AttachTranslatedReadError result: (%v, %v, %v)", rewritten, gotNat, ok)
		}
	})
}
