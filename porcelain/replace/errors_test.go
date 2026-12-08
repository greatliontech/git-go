package replace_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	preplace "github.com/greatliontech/git-go/porcelain/replace"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorsNilGuardsMatchingAndUnwrap(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-replace-outcomes",
		"REQ-replace-errors",
		"REQ-replace-options",
	)

	var nilOpt *preplace.InvalidOptionsError
	var nilPre *preplace.PreconditionError
	var nilPub *preplace.PublishFailureError
	var nilConv *preplace.ConvertError
	var nilHdr *preplace.MalformedCommitHeaderError

	if nilOpt.Error() != "<nil>" || nilOpt.Is(preplace.ErrInvalidOptions) || nilOpt.Unwrap() != nil {
		t.Fatalf("nil InvalidOptionsError broken")
	}
	if nilPre.Error() != "<nil>" || nilPre.Is(preplace.ErrPreconditionFailed) {
		t.Fatalf("nil PreconditionError broken")
	}
	if nilPub.Error() != "<nil>" || nilPub.Unwrap() != nil {
		t.Fatalf("nil PublishFailureError broken")
	}
	if nilConv.Error() != "<nil>" || nilConv.Unwrap() != nil {
		t.Fatalf("nil ConvertError broken")
	}
	if nilHdr.Error() != "<nil>" || nilHdr.Is(object.ErrCorrupt) {
		t.Fatalf("nil MalformedCommitHeaderError broken")
	}

	id, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x33}, 20))
	cause := errors.New("boom")

	hdrErr := &preplace.MalformedCommitHeaderError{RequestedID: id, Reason: "bad header"}
	if !errors.Is(hdrErr, object.ErrCorrupt) || !strings.Contains(hdrErr.Error(), id.String()) {
		t.Fatalf("MalformedCommitHeaderError = %v", hdrErr)
	}

	optErr := preplace.ValidateRefBase("Create", "refs/custom-replace/")
	if !errors.Is(optErr, preplace.ErrInvalidOptions) || errors.Is(optErr, preplace.ErrPreconditionFailed) {
		t.Fatalf("ValidateRefBase error = %v", optErr)
	}
	if err := preplace.ValidateRefBase("Create", "refs/replace/"); err != nil {
		t.Fatalf("unexpected ValidateRefBase error: %v", err)
	}

	preErr := &preplace.PreconditionError{
		Operation:   "Graft",
		RequestedID: id,
		Rule:        "unchanged-object",
		Reason:      "same id",
	}
	if !errors.Is(preErr, preplace.ErrPreconditionFailed) || !strings.Contains(preErr.Error(), id.String()) {
		t.Fatalf("PreconditionError = %v", preErr)
	}

	pubErr := &preplace.PublishFailureError{
		Operation:    "EditRaw",
		RequestedID:  id,
		PersistedID:  id,
		HasPersisted: true,
		Cause:        cause,
	}
	if !errors.Is(pubErr, cause) || !strings.Contains(pubErr.Error(), "persisted") {
		t.Fatalf("PublishFailureError = %v", pubErr)
	}

	convErr := &preplace.ConvertError{
		Path:              "info/grafts",
		Line:              2,
		OriginalID:        id,
		InputFileRetained: true,
		Cause:             cause,
	}
	if !errors.Is(convErr, cause) || !strings.Contains(convErr.Error(), "line 2") {
		t.Fatalf("ConvertError = %v", convErr)
	}
}
