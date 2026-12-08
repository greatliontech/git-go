package filterproto_test

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/worktree/filterproto"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorKindsAndFailureReasons(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-outcomes",
		"REQ-content-filter-kinds",
		"REQ-content-filter-error-data",
	)

	sentinels := []filterproto.ErrorKind{
		filterproto.ErrFilterFailed,
		filterproto.ErrDirectionAbsent,
		filterproto.ErrInvalidOptions,
	}
	for i, a := range sentinels {
		if a.Error() == "" {
			t.Fatalf("sentinel %d has empty Error()", i)
		}
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Fatalf("sentinel %q falsely matched %q", a, b)
			}
		}
	}

	reasonCases := []struct {
		r     filterproto.FailureReason
		valid bool
		str   string
	}{
		{filterproto.FailureUnknown, true, "unknown"},
		{filterproto.FailureHandshake, true, "handshake"},
		{filterproto.FailureProtocol, true, "protocol"},
		{filterproto.FailureProcessBroken, true, "process-broken"},
		{filterproto.FailureStatusError, true, "status-error"},
		{filterproto.FailureStatusAbort, true, "status-abort"},
		{filterproto.FailureDuplicatePendingPath, true, "duplicate-pending-path"},
		{filterproto.FailureUnexpectedAvailablePath, true, "unexpected-available-path"},
		{filterproto.FailureDelayedIncomplete, true, "delayed-incomplete"},
		{filterproto.FailureReason(99), false, "FailureReason(99)"},
	}
	for _, tc := range reasonCases {
		if got := tc.r.Valid(); got != tc.valid {
			t.Fatalf("FailureReason(%d).Valid() = %v, want %v", tc.r, got, tc.valid)
		}
		if got := tc.r.String(); got != tc.str {
			t.Fatalf("FailureReason(%d).String() = %q, want %q", tc.r, got, tc.str)
		}
	}
}

func TestStructuredErrorsFormattingNilGuardsAndCatalogIsolation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-outcomes",
		"REQ-content-filter-kinds",
		"REQ-content-filter-error-data",
	)

	var nilFilter *filterproto.FilterError
	if nilFilter.Error() != "" || nilFilter.Kind() != "" || nilFilter.Unwrap() != nil || errors.Is(nilFilter, filterproto.ErrFilterFailed) {
		t.Fatal("nil *FilterError must report empty Error, empty Kind, nil Unwrap, and false errors.Is")
	}
	var nilAbsent *filterproto.DirectionAbsentError
	if nilAbsent.Error() != "" || nilAbsent.Kind() != "" || nilAbsent.Unwrap() != nil || errors.Is(nilAbsent, filterproto.ErrDirectionAbsent) {
		t.Fatal("nil *DirectionAbsentError must report empty Error, empty Kind, nil Unwrap, and false errors.Is")
	}
	var nilInvalid *filterproto.InvalidOptionsError
	if nilInvalid.Error() != "" || nilInvalid.Kind() != "" || nilInvalid.Unwrap() != nil || errors.Is(nilInvalid, filterproto.ErrInvalidOptions) {
		t.Fatal("nil *InvalidOptionsError must report empty Error, empty Kind, nil Unwrap, and false errors.Is")
	}

	ferr := &filterproto.FilterError{
		Driver:    "lfs",
		Path:      "assets/logo.png",
		Direction: filterproto.DirectionSmudge,
		Reason:    filterproto.FailureStatusError,
		Status:    "error",
		Detail:    "smudge rejected",
		Cause:     io.ErrUnexpectedEOF,
	}
	if ferr.Kind() != filterproto.ErrFilterFailed || !errors.Is(ferr, filterproto.ErrFilterFailed) || !errors.Is(ferr, io.ErrUnexpectedEOF) {
		t.Fatalf("FilterError did not match ErrFilterFailed and io.ErrUnexpectedEOF: %v", ferr)
	}
	if errors.Is(ferr, filterproto.ErrDirectionAbsent) || errors.Is(ferr, filterproto.ErrInvalidOptions) {
		t.Fatalf("FilterError falsely matched sibling sentinel: %v", ferr)
	}
	msg := ferr.Error()
	for _, wantSub := range []string{"driver=lfs", "path=assets/logo.png", "direction=smudge", "reason=status-error", "status=error", "smudge rejected"} {
		if !strings.Contains(msg, wantSub) {
			t.Fatalf("FilterError.Error() = %q, missing %q", msg, wantSub)
		}
	}

	// Ensure pktline framing errors never leak across error catalogs via Unwrap.
	withPktCause := &filterproto.FilterError{
		Driver: "lfs",
		Reason: filterproto.FailureProtocol,
		Cause:  &pktline.ProtocolError{Reason: "bad hex"},
	}
	if !errors.Is(withPktCause, filterproto.ErrFilterFailed) {
		t.Fatal("expected ErrFilterFailed match")
	}
	if errors.Is(withPktCause, pktline.ErrProtocol) || errors.Is(withPktCause, pktline.ErrRemote) {
		t.Fatalf("FilterError leaked pktline sentinel across error catalogs: %v", withPktCause)
	}

	absentErr := &filterproto.DirectionAbsentError{
		Driver:    "rot13",
		Path:      "doc.txt",
		Direction: filterproto.DirectionClean,
		Aborted:   true,
	}
	if absentErr.Kind() != filterproto.ErrDirectionAbsent || !errors.Is(absentErr, filterproto.ErrDirectionAbsent) {
		t.Fatalf("DirectionAbsentError did not match ErrDirectionAbsent: %v", absentErr)
	}
	if !strings.Contains(absentErr.Error(), "aborted=true") {
		t.Fatalf("DirectionAbsentError.Error() = %q, missing aborted=true", absentErr.Error())
	}

	invCases := []*filterproto.InvalidOptionsError{
		{Field: "Pathname", Value: "a\nb", Reason: "newline"},
		{Field: "Reader", Reason: "nil"},
		{Reason: "invalid"},
		{},
	}
	for _, ie := range invCases {
		if ie.Kind() != filterproto.ErrInvalidOptions || !errors.Is(ie, filterproto.ErrInvalidOptions) || ie.Error() == "" {
			t.Fatalf("InvalidOptionsError(%+v) failed sentinel/formatting check", ie)
		}
	}
}

func TestErrorsRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		drv := rapid.String().Draw(rt, "drv")
		path := rapid.String().Draw(rt, "path")
		dir := filterproto.Direction(rapid.Uint8Range(0, 3).Draw(rt, "dir"))
		reason := filterproto.FailureReason(rapid.Uint8Range(0, 10).Draw(rt, "reason"))
		status := rapid.String().Draw(rt, "status")
		detail := rapid.String().Draw(rt, "detail")

		ferr := &filterproto.FilterError{
			Driver:    drv,
			Path:      path,
			Direction: dir,
			Reason:    reason,
			Status:    status,
			Detail:    detail,
		}
		if !errors.Is(ferr, filterproto.ErrFilterFailed) {
			rt.Fatalf("FilterError did not match ErrFilterFailed")
		}
		if errors.Is(ferr, filterproto.ErrDirectionAbsent) || errors.Is(ferr, filterproto.ErrInvalidOptions) {
			rt.Fatalf("FilterError cross-matched sibling sentinel")
		}
		if ferr.Error() == "" {
			rt.Fatalf("FilterError.Error() must be non-empty")
		}
	})
}
