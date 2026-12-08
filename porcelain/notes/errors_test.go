package notes_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	pnotes "github.com/greatliontech/git-go/porcelain/notes"
	"github.com/greatliontech/git-go/reference"
)

func TestErrorsAndNilReceivers(t *testing.T) {
	t.Parallel()

	if pnotes.ErrInvalidOptions.Error() == "" || pnotes.ErrPreconditionFailed.Error() == "" || pnotes.ErrPartialPublication.Error() == "" {
		t.Fatal("expected non-empty ErrorKind strings")
	}

	var nilInv *pnotes.InvalidOptionsError
	if nilInv.Kind() != "" || nilInv.Error() != "<nil>" || nilInv.Is(pnotes.ErrInvalidOptions) || nilInv.Unwrap() != nil {
		t.Fatal("nil InvalidOptionsError receiver did not guard cleanly")
	}

	cause := errors.New("underlying cause")
	inv := &pnotes.InvalidOptionsError{
		Operation: "Merge",
		Option:    "Strategy",
		Value:     "bogus",
		Reason:    "unknown strategy",
		Cause:     cause,
	}
	if inv.Kind() != pnotes.ErrInvalidOptions {
		t.Fatalf("Kind = %q, want %q", inv.Kind(), pnotes.ErrInvalidOptions)
	}
	if !errors.Is(inv, pnotes.ErrInvalidOptions) || !errors.Is(inv, cause) {
		t.Fatalf("errors.Is failed on InvalidOptionsError: %v", inv)
	}
	if !strings.Contains(inv.Error(), `"bogus"`) {
		t.Fatalf("unexpected Error(): %q", inv.Error())
	}
	invNoVal := &pnotes.InvalidOptionsError{Option: "From", Reason: "required"}
	if !strings.Contains(invNoVal.Error(), "From: required") {
		t.Fatalf("unexpected Error(): %q", invNoVal.Error())
	}
	invBare := &pnotes.InvalidOptionsError{Reason: "bad request"}
	if !strings.Contains(invBare.Error(), "bad request") {
		t.Fatalf("unexpected Error(): %q", invBare.Error())
	}

	var nilPre *pnotes.PreconditionError
	if nilPre.Kind() != "" || nilPre.Error() != "<nil>" || nilPre.Is(pnotes.ErrPreconditionFailed) || nilPre.Unwrap() != nil {
		t.Fatal("nil PreconditionError receiver did not guard cleanly")
	}

	id, _ := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	preRef := &pnotes.PreconditionError{
		Operation: "Add",
		Check:     "write-scope",
		Ref:       reference.MustNewName("refs/heads/main"),
		Reason:    "outside refs/notes/",
		Cause:     cause,
	}
	if preRef.Kind() != pnotes.ErrPreconditionFailed || !errors.Is(preRef, pnotes.ErrPreconditionFailed) || !errors.Is(preRef, cause) {
		t.Fatalf("PreconditionError matching failed: %v", preRef)
	}
	if !strings.Contains(preRef.Error(), "refs/heads/main") {
		t.Fatalf("unexpected Error(): %q", preRef.Error())
	}
	preID := &pnotes.PreconditionError{
		Operation:   "Show",
		Check:       "note-missing",
		AnnotatedID: id,
		Reason:      "absent",
	}
	if !strings.Contains(preID.Error(), id.String()) {
		t.Fatalf("unexpected Error(): %q", preID.Error())
	}
	preBare := &pnotes.PreconditionError{Check: "active-notes-merge", Reason: "none"}
	if !strings.Contains(preBare.Error(), "active-notes-merge") {
		t.Fatalf("unexpected Error(): %q", preBare.Error())
	}

	var nilPart *pnotes.PartialPublicationError
	if nilPart.Kind() != "" || nilPart.Error() != "<nil>" || nilPart.Is(pnotes.ErrPartialPublication) || nilPart.Unwrap() != nil {
		t.Fatal("nil PartialPublicationError receiver did not guard cleanly")
	}
	part := &pnotes.PartialPublicationError{
		Ref:               reference.MustNewName(pnotes.DefaultNotesRef),
		PublishedCommitID: id,
		PersistedIDs:      []object.ID{id},
		Cause:             cause,
	}
	if part.Kind() != pnotes.ErrPartialPublication || !errors.Is(part, pnotes.ErrPartialPublication) || !errors.Is(part, cause) {
		t.Fatalf("PartialPublicationError matching failed: %v", part)
	}
	if !strings.Contains(part.Error(), id.String()) {
		t.Fatalf("unexpected Error(): %q", part.Error())
	}
}
