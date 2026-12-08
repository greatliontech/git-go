package remotesync_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/porcelain/remotesync"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorKindsNilSafetyAndUnwrap(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-outcomes",
		"REQ-porcelain-precedence",
	)

	if remotesync.ErrorKind("").Error() != "remotesync: error" {
		t.Fatalf("empty ErrorKind.Error() = %q", remotesync.ErrorKind("").Error())
	}
	if remotesync.ErrInvalidOptions.Error() == "" || remotesync.ErrPreconditionFailed.Error() == "" {
		t.Fatalf("expected non-empty sentinel messages")
	}

	var nilInv *remotesync.InvalidOptionsError
	if nilInv.Kind() != "" || nilInv.Error() != "<nil>" || nilInv.Unwrap() != nil || nilInv.Is(remotesync.ErrInvalidOptions) {
		t.Fatalf("unexpected nil InvalidOptionsError behavior")
	}

	cause := errors.New("bad value")
	inv := &remotesync.InvalidOptionsError{
		Operation: "Fetch",
		Option:    "All",
		Value:     "true",
		Reason:    "cannot combine with refspecs",
		Cause:     cause,
	}
	if !errors.Is(inv, remotesync.ErrInvalidOptions) || !errors.Is(inv, cause) || inv.Kind() != remotesync.ErrInvalidOptions {
		t.Fatalf("InvalidOptionsError Is/Unwrap mismatch: %v", inv)
	}
	if !strings.Contains(inv.Error(), "Fetch") || !strings.Contains(inv.Error(), "All=true") {
		t.Fatalf("unexpected InvalidOptionsError.Error(): %q", inv.Error())
	}

	var nilPre *remotesync.PreconditionFailedError
	if nilPre.Kind() != "" || nilPre.Error() != "<nil>" || nilPre.Unwrap() != nil || nilPre.Is(remotesync.ErrPreconditionFailed) {
		t.Fatalf("unexpected nil PreconditionFailedError behavior")
	}

	pre := &remotesync.PreconditionFailedError{
		Operation: "Pull",
		Check:     "unmerged-index",
		Subject:   "index",
		Observed:  "conflicted",
		Reason:    "unmerged entries present",
		Cause:     cause,
	}
	if !errors.Is(pre, remotesync.ErrPreconditionFailed) || !errors.Is(pre, cause) || pre.Kind() != remotesync.ErrPreconditionFailed {
		t.Fatalf("PreconditionFailedError Is/Unwrap mismatch: %v", pre)
	}

	var nilMulti *remotesync.MultiFetchError
	if nilMulti.Error() != "<nil>" || nilMulti.Unwrap() != nil {
		t.Fatalf("unexpected nil MultiFetchError behavior")
	}
	e1 := errors.New("net down")
	e2 := errors.New("timeout")
	mf := &remotesync.MultiFetchError{
		Failures: []remotesync.RemoteFetchFailure{
			{Remote: "origin", Err: e1},
			{Remote: "upstream", Err: e2},
		},
	}
	if !errors.Is(mf, e1) || !errors.Is(mf, e2) || !strings.Contains(mf.Error(), "2 remotes failed") {
		t.Fatalf("MultiFetchError unwrap/message mismatch: %v", mf)
	}
}
