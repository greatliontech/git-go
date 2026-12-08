package fsck_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorsNilGuardsAndUnwrap(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-partial",
		"REQ-integrity-endings",
	)

	if fsck.ErrInvalidOptions.String() != fsck.ErrInvalidOptions.Error() {
		t.Fatalf("ErrInvalidOptions.String() = %q", fsck.ErrInvalidOptions.String())
	}
	var nilInv *fsck.InvalidOptionsError
	if nilInv.Error() != string(fsck.ErrInvalidOptions) {
		t.Fatalf("nil InvalidOptionsError.Error() = %q", nilInv.Error())
	}
	if nilInv.Is(fsck.ErrInvalidOptions) {
		t.Fatal("nil InvalidOptionsError.Is(ErrInvalidOptions) = true, want false")
	}
	if nilInv.Unwrap() != nil {
		t.Fatalf("nil InvalidOptionsError.Unwrap() = %v, want nil", nilInv.Unwrap())
	}
	if nilInv.Kind() != "" || (&fsck.InvalidOptionsError{}).Kind() != fsck.ErrInvalidOptions {
		t.Fatalf("InvalidOptionsError.Kind() = (%q, %q), want (\"\", %q)", nilInv.Kind(), (&fsck.InvalidOptionsError{}).Kind(), fsck.ErrInvalidOptions)
	}

	var nilInc *fsck.IncompleteCheckError
	if nilInc.Error() == "" {
		t.Fatal("nil IncompleteCheckError.Error() returned empty string")
	}
	if nilInc.Unwrap() != nil {
		t.Fatalf("nil IncompleteCheckError.Unwrap() = %v, want nil", nilInc.Unwrap())
	}
	if _, _, ok := fsck.PartialReportFromError(nil); ok {
		t.Fatal("PartialReportFromError(nil) = true, want false")
	}

	cause := errors.New("disk I/O error")
	checkCause := &check.InvalidOptionsError{Check: fsck.CheckGitmodulesURL, Severity: "bogus"}
	variants := []*fsck.InvalidOptionsError{
		{Check: fsck.CheckGitmodulesURL, Severity: "bogus", Reason: "bad value", Cause: checkCause},
		{Check: fsck.CheckGitmodulesURL, Severity: "bogus"},
		{Field: "ConnectivityOnly", Reason: "contradictory"},
		{Reason: "at least one check required"},
		{Cause: cause},
		{},
	}
	for i, v := range variants {
		if v.Error() == "" {
			t.Fatalf("variant[%d].Error() is empty", i)
		}
		if !errors.Is(v, fsck.ErrInvalidOptions) {
			t.Fatalf("variant[%d] does not match ErrInvalidOptions", i)
		}
	}
	if !errors.Is(variants[0], check.ErrInvalidOptions) {
		t.Fatal("check-wrapped InvalidOptionsError must unwrap to check.ErrInvalidOptions")
	}
	if errors.Is(variants[1], check.ErrInvalidOptions) {
		t.Fatal("standalone InvalidOptionsError without Cause must keep cross-package sentinel distinct")
	}
	if !errors.Is(variants[4], cause) {
		t.Fatal("InvalidOptionsError.Unwrap failed to expose Cause")
	}

	partial := fsck.Report{
		Format: object.SHA1,
		Findings: []fsck.Finding{{
			Category:          fsck.CategoryCorruptObject,
			EffectiveSeverity: check.SeverityError,
			Detail:            "truncated header",
		}},
		Phases: []fsck.CheckPhase{{
			Phase:  fsck.PhaseObjectIdentity,
			Status: fsck.PhaseInterrupted,
		}},
	}
	inc := &fsck.IncompleteCheckError{
		Report:    partial,
		Remaining: []fsck.PhaseKind{fsck.PhaseObjectIdentity, fsck.PhaseConnectivity},
		Cause:     context.Canceled,
	}
	if !errors.Is(inc, context.Canceled) {
		t.Fatal("IncompleteCheckError must unwrap to context.Canceled")
	}
	if !strings.Contains(inc.Error(), "2 remaining phase(s)") {
		t.Fatalf("unexpected IncompleteCheckError.Error(): %q", inc.Error())
	}
	gotRep, gotRem, ok := fsck.PartialReportFromError(inc)
	if !ok || len(gotRep.Findings) != 1 || len(gotRem) != 2 {
		t.Fatalf("PartialReportFromError = (%+v, %+v, %v)", gotRep, gotRem, ok)
	}
	// Verify defensive cloning on PartialReportFromError.
	gotRep.Findings[0].Detail = "mutated"
	gotRem[0] = fsck.PhaseBitmaps
	if inc.Report.Findings[0].Detail != "truncated header" || inc.Remaining[0] != fsck.PhaseObjectIdentity {
		t.Fatal("PartialReportFromError aliased internal slices")
	}

	rapid.Check(t, func(rt *rapid.T) {
		field := rapid.String().Draw(rt, "field")
		reason := rapid.String().Draw(rt, "reason")
		err := &fsck.InvalidOptionsError{Field: field, Reason: reason}
		if !errors.Is(err, fsck.ErrInvalidOptions) {
			rt.Fatal("InvalidOptionsError must always match ErrInvalidOptions")
		}
		if err.Error() == "" {
			rt.Fatal("InvalidOptionsError.Error() must be non-empty")
		}
	})
}
