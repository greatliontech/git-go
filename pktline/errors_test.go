package pktline_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorKindsAndEnums(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-outcomes",
		"REQ-protocol-error-data",
	)

	if got := pktline.ErrProtocol.Error(); got != "pktline: protocol error" {
		t.Fatalf("ErrProtocol.Error() = %q", got)
	}
	if got := pktline.ErrRemote.Error(); got != "pktline: remote error" {
		t.Fatalf("ErrRemote.Error() = %q", got)
	}
	if errors.Is(pktline.ErrProtocol, pktline.ErrRemote) || errors.Is(pktline.ErrRemote, pktline.ErrProtocol) {
		t.Fatal("ErrProtocol and ErrRemote must be distinct")
	}

	dirCases := []struct {
		d     pktline.Direction
		valid bool
		str   string
	}{
		{pktline.DirectionUnknown, true, "unknown"},
		{pktline.DirectionRead, true, "read"},
		{pktline.DirectionWrite, true, "write"},
		{pktline.Direction(3), false, "Direction(3)"},
		{pktline.Direction(255), false, "Direction(255)"},
	}
	for _, tc := range dirCases {
		if tc.d.Valid() != tc.valid || tc.d.String() != tc.str {
			t.Fatalf("Direction(%d) = (valid=%v, str=%q), want (%v, %q)", tc.d, tc.d.Valid(), tc.d.String(), tc.valid, tc.str)
		}
	}

	limitCases := []struct {
		k     pktline.LimitKind
		valid bool
		str   string
	}{
		{pktline.LimitNone, true, "none"},
		{pktline.LimitPacketLength, true, "packet-length"},
		{pktline.LimitPhasePackets, true, "phase-packets"},
		{pktline.LimitTotalBytes, true, "total-bytes"},
		{pktline.LimitIdle, true, "idle"},
		{pktline.LimitKind(5), false, "LimitKind(5)"},
	}
	for _, tc := range limitCases {
		if tc.k.Valid() != tc.valid || tc.k.String() != tc.str {
			t.Fatalf("LimitKind(%d) = (valid=%v, str=%q), want (%v, %q)", tc.k, tc.k.Valid(), tc.k.String(), tc.valid, tc.str)
		}
	}

	srcCases := []struct {
		s     pktline.RemoteErrorSource
		valid bool
		str   string
	}{
		{pktline.RemoteSourceUnknown, true, "unknown"},
		{pktline.RemoteSourceErrPacket, true, "err-packet"},
		{pktline.RemoteSourceSideband3, true, "sideband-3"},
		{pktline.RemoteErrorSource(3), false, "RemoteErrorSource(3)"},
	}
	for _, tc := range srcCases {
		if tc.s.Valid() != tc.valid || tc.s.String() != tc.str {
			t.Fatalf("RemoteErrorSource(%d) = (valid=%v, str=%q), want (%v, %q)", tc.s, tc.s.Valid(), tc.s.String(), tc.valid, tc.str)
		}
	}
}

func TestProtocolErrorAndRemoteErrorFormattingAndUnwrap(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-error-data",
		"REQ-protocol-outcomes",
		"REQ-protocol-err",
	)

	var nilProto *pktline.ProtocolError
	if nilProto.Kind() != "" {
		t.Fatalf("nil *ProtocolError.Kind() = %q, want empty", nilProto.Kind())
	}
	if nilProto.Error() != "" {
		t.Fatalf("nil *ProtocolError.Error() = %q, want empty", nilProto.Error())
	}
	if nilProto.Unwrap() != nil {
		t.Fatalf("nil *ProtocolError.Unwrap() = %v, want nil", nilProto.Unwrap())
	}
	if errors.Is(nilProto, pktline.ErrProtocol) {
		t.Fatal("typed-nil *ProtocolError must not match ErrProtocol")
	}

	var nilRemote *pktline.RemoteError
	if nilRemote.Kind() != "" {
		t.Fatalf("nil *RemoteError.Kind() = %q, want empty", nilRemote.Kind())
	}
	if nilRemote.Error() != "" {
		t.Fatalf("nil *RemoteError.Error() = %q, want empty", nilRemote.Error())
	}
	if nilRemote.Unwrap() != nil {
		t.Fatalf("nil *RemoteError.Unwrap() = %v, want nil", nilRemote.Unwrap())
	}
	if errors.Is(nilRemote, pktline.ErrRemote) {
		t.Fatal("typed-nil *RemoteError must not match ErrRemote")
	}

	minimalProto := &pktline.ProtocolError{}
	if minimalProto.Kind() != pktline.ErrProtocol {
		t.Fatalf("minimalProto.Kind() = %q, want %q", minimalProto.Kind(), pktline.ErrProtocol)
	}
	if minimalProto.Error() != "pktline: protocol error" {
		t.Fatalf("minimalProto.Error() = %q", minimalProto.Error())
	}
	if !errors.Is(minimalProto, pktline.ErrProtocol) || errors.Is(minimalProto, pktline.ErrRemote) {
		t.Fatal("minimalProto sentinel mismatch")
	}
	if len(minimalProto.Unwrap()) != 1 {
		t.Fatalf("minimalProto.Unwrap() len = %d, want 1", len(minimalProto.Unwrap()))
	}

	cause := errors.New("underlying pipe broken")
	richProto := &pktline.ProtocolError{
		Service:    "git-upload-pack",
		Version:    2,
		HasVersion: true,
		Phase:      "fetch-args",
		Direction:  pktline.DirectionRead,
		Offset:     128,
		Field:      "pkt-len",
		Limit:      pktline.LimitTotalBytes,
		Bound:      1024,
		Observed:   2048,
		PeerBytes:  []byte("ffff"),
		Reason:     "declared packet exceeds total byte limit",
		Cause:      cause,
	}
	if !errors.Is(richProto, pktline.ErrProtocol) || !errors.Is(richProto, cause) {
		t.Fatalf("richProto errors.Is failed: %v", richProto)
	}
	msg := richProto.Error()
	for _, wantSub := range []string{
		"service=git-upload-pack",
		"version=2",
		"phase=fetch-args",
		"dir=read",
		"offset=128",
		"field=pkt-len",
		"limit=total-bytes(bound=1024,observed=2048)",
		"declared packet exceeds total byte limit",
		"underlying pipe broken",
	} {
		if !strings.Contains(msg, wantSub) {
			t.Fatalf("richProto.Error() = %q, missing %q", msg, wantSub)
		}
	}

	idleProto := &pktline.ProtocolError{
		Limit:     pktline.LimitIdle,
		IdleBound: 250 * time.Millisecond,
		Reason:    "read idle timeout exceeded",
	}
	if !strings.Contains(idleProto.Error(), "limit=idle(bound=250ms)") {
		t.Fatalf("idleProto.Error() = %q", idleProto.Error())
	}

	minimalRemote := &pktline.RemoteError{}
	if minimalRemote.Kind() != pktline.ErrRemote {
		t.Fatalf("minimalRemote.Kind() = %q, want %q", minimalRemote.Kind(), pktline.ErrRemote)
	}
	if minimalRemote.Error() != "pktline: remote error" {
		t.Fatalf("minimalRemote.Error() = %q", minimalRemote.Error())
	}
	if !errors.Is(minimalRemote, pktline.ErrRemote) || errors.Is(minimalRemote, pktline.ErrProtocol) {
		t.Fatal("minimalRemote sentinel mismatch")
	}

	richRemote := &pktline.RemoteError{
		Source:  pktline.RemoteSourceSideband3,
		Service: "git-upload-pack",
		Phase:   "packfile",
		Offset:  4096,
		Message: "repository unavailable",
		Raw:     []byte("repository unavailable"),
		Cause:   cause,
	}
	if !errors.Is(richRemote, pktline.ErrRemote) || !errors.Is(richRemote, cause) {
		t.Fatalf("richRemote errors.Is failed: %v", richRemote)
	}
	rmsg := richRemote.Error()
	for _, wantSub := range []string{
		"source=sideband-3",
		"service=git-upload-pack",
		"phase=packfile",
		"offset=4096",
		"repository unavailable",
		"underlying pipe broken",
	} {
		if !strings.Contains(rmsg, wantSub) {
			t.Fatalf("richRemote.Error() = %q, missing %q", rmsg, wantSub)
		}
	}
}
