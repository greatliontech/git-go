package pktline_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPacketConstantsKindsAndHelpers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-codec-seam",
		"REQ-protocol-packet-length",
		"REQ-protocol-packet-hex",
		"REQ-protocol-packet-write",
		"REQ-protocol-controls",
		"REQ-protocol-packet-invalid",
		"REQ-protocol-text-lf",
		"REQ-protocol-text-write",
		"REQ-protocol-binary",
		"REQ-protocol-err",
	)

	if pktline.HeaderLength != 4 ||
		pktline.MaxPacketLength != 65520 ||
		pktline.MaxPayloadLength != 65516 ||
		pktline.Sideband1000MaxPacketLength != 1000 ||
		pktline.Sideband1000MaxDataLength != 995 ||
		pktline.Sideband64kMaxPacketLength != 65520 ||
		pktline.Sideband64kMaxDataLength != 65515 {
		t.Fatal("unexpected pktline format constants")
	}

	kindCases := []struct {
		k       pktline.Kind
		valid   bool
		ctrl    bool
		str     string
		wantHdr [4]byte
		hasHdr  bool
	}{
		{pktline.KindData, true, false, "data", [4]byte{}, false},
		{pktline.KindFlush, true, true, "flush", [4]byte{'0', '0', '0', '0'}, true},
		{pktline.KindDelim, true, true, "delim", [4]byte{'0', '0', '0', '1'}, true},
		{pktline.KindResponseEnd, true, true, "response-end", [4]byte{'0', '0', '0', '2'}, true},
		{pktline.Kind(99), false, false, "Kind(99)", [4]byte{}, false},
	}
	for _, tc := range kindCases {
		hdr, ok := tc.k.ControlHeader()
		if tc.k.Valid() != tc.valid || tc.k.IsControl() != tc.ctrl || tc.k.String() != tc.str || ok != tc.hasHdr || hdr != tc.wantHdr {
			t.Fatalf("Kind(%d) mismatch: valid=%v ctrl=%v str=%q hdr=(%q,%v)", tc.k, tc.k.Valid(), tc.k.IsControl(), tc.k.String(), hdr, ok)
		}
	}

	// Packet methods: Text, ErrMessage, WireLength, IsControl.
	for _, ctrl := range []pktline.Kind{pktline.KindFlush, pktline.KindDelim, pktline.KindResponseEnd} {
		p := pktline.Packet{Kind: ctrl}
		if !p.IsControl() || p.WireLength() != 4 {
			t.Fatalf("control Packet(%s): IsControl=%v WireLength=%d", ctrl, p.IsControl(), p.WireLength())
		}
		if txt, ok := p.Text(); ok || txt != "" {
			t.Fatalf("control Packet(%s).Text() = (%q, %v)", ctrl, txt, ok)
		}
		if msg, ok := p.ErrMessage(); ok || msg != "" {
			t.Fatalf("control Packet(%s).ErrMessage() = (%q, %v)", ctrl, msg, ok)
		}
	}
	if badPkt := (pktline.Packet{Kind: pktline.Kind(77)}); badPkt.WireLength() != 0 {
		t.Fatalf("invalid Packet.WireLength() = %d, want 0", badPkt.WireLength())
	}

	textCases := []struct {
		payload []byte
		want    string
	}{
		{nil, ""},
		{[]byte{}, ""},
		{[]byte("\n"), ""},
		{[]byte("\n\n"), "\n"},
		{[]byte("hello\n"), "hello"},
		{[]byte("hello"), "hello"},
		{[]byte("hello\r\n"), "hello\r"},
		{[]byte("a\x00b\n\n"), "a\x00b\n"},
	}
	for _, tc := range textCases {
		p := pktline.Packet{Kind: pktline.KindData, Payload: tc.payload}
		got, ok := p.Text()
		if !ok || got != tc.want || p.WireLength() != 4+len(tc.payload) {
			t.Fatalf("Packet(%q).Text() = (%q, %v), want (%q, true)", tc.payload, got, ok, tc.want)
		}
	}

	errCases := []struct {
		payload []byte
		want    string
		ok      bool
	}{
		{[]byte("ERR permission denied\n"), "permission denied", true},
		{[]byte("ERR permission denied"), "permission denied", true},
		{[]byte("ERR two lines\n\n"), "two lines\n", true},
		{[]byte("ERR "), "", true},
		{[]byte("ERR \n"), "", true},
		{[]byte("ERR"), "", false},
		{[]byte("err lowercase\n"), "", false},
		{[]byte("ACK 0123\n"), "", false},
	}
	for _, tc := range errCases {
		p := pktline.Packet{Kind: pktline.KindData, Payload: tc.payload}
		got, ok := p.ErrMessage()
		if ok != tc.ok || got != tc.want {
			t.Fatalf("Packet(%q).ErrMessage() = (%q, %v), want (%q, %v)", tc.payload, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseAndFormatHeaderBoundaries(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-packet-length",
		"REQ-protocol-packet-hex",
		"REQ-protocol-packet-write",
		"REQ-protocol-controls",
		"REQ-protocol-packet-invalid",
	)

	validHeaders := []struct {
		hdr     string
		wantK   pktline.Kind
		wantLen int
	}{
		{"0000", pktline.KindFlush, 0},
		{"0001", pktline.KindDelim, 0},
		{"0002", pktline.KindResponseEnd, 0},
		{"0004", pktline.KindData, 0},
		{"0005", pktline.KindData, 1},
		{"000a", pktline.KindData, 6},
		{"000A", pktline.KindData, 6},
		{"fff0", pktline.KindData, pktline.MaxPayloadLength},
		{"FFF0", pktline.KindData, pktline.MaxPayloadLength},
		{"fFf0", pktline.KindData, pktline.MaxPayloadLength},
	}
	for _, tc := range validHeaders {
		var hdr [4]byte
		copy(hdr[:], tc.hdr)
		k, n, err := pktline.ParseHeader(hdr)
		if err != nil || k != tc.wantK || n != tc.wantLen {
			t.Fatalf("ParseHeader(%q) = (%s, %d, %v), want (%s, %d, nil)", tc.hdr, k, n, err, tc.wantK, tc.wantLen)
		}
	}

	invalidHeaders := []struct {
		hdr       string
		wantLimit pktline.LimitKind
		wantObs   int64
	}{
		{"0003", pktline.LimitNone, 0},
		{"fff1", pktline.LimitPacketLength, 65521},
		{"FFF1", pktline.LimitPacketLength, 65521},
		{"ffff", pktline.LimitPacketLength, 65535},
		{"FFFF", pktline.LimitPacketLength, 65535},
		{"000g", pktline.LimitNone, 0},
		{"000G", pktline.LimitNone, 0},
		{" 004", pktline.LimitNone, 0},
		{"-004", pktline.LimitNone, 0},
		{"000\x00", pktline.LimitNone, 0},
		{"00/0", pktline.LimitNone, 0},
		{"00:0", pktline.LimitNone, 0},
		{"00@0", pktline.LimitNone, 0},
		{"00`0", pktline.LimitNone, 0},
	}
	for _, tc := range invalidHeaders {
		var hdr [4]byte
		copy(hdr[:], tc.hdr)
		_, _, err := pktline.ParseHeader(hdr)
		if !errors.Is(err, pktline.ErrProtocol) {
			t.Fatalf("ParseHeader(%q) = %v, want ErrProtocol", tc.hdr, err)
		}
		var perr *pktline.ProtocolError
		if !errors.As(err, &perr) || perr.Direction != pktline.DirectionRead || !bytes.Equal(perr.PeerBytes, hdr[:]) {
			t.Fatalf("ParseHeader(%q) ProtocolError = %+v", tc.hdr, perr)
		}
		if perr.Limit != tc.wantLimit || perr.Observed != tc.wantObs {
			t.Fatalf("ParseHeader(%q) limit = (%s, %d), want (%s, %d)", tc.hdr, perr.Limit, perr.Observed, tc.wantLimit, tc.wantObs)
		}
	}

	// FormatHeader boundaries.
	if hdr, err := pktline.FormatHeader(0); err != nil || string(hdr[:]) != "0004" {
		t.Fatalf("FormatHeader(0) = (%q, %v)", hdr, err)
	}
	if hdr, err := pktline.FormatHeader(pktline.MaxPayloadLength); err != nil || string(hdr[:]) != "fff0" {
		t.Fatalf("FormatHeader(MaxPayloadLength) = (%q, %v)", hdr, err)
	}
	for _, bad := range []int{-1, -100, pktline.MaxPayloadLength + 1, 100000} {
		if _, err := pktline.FormatHeader(bad); !errors.Is(err, pktline.ErrProtocol) {
			t.Fatalf("FormatHeader(%d) = %v, want ErrProtocol", bad, err)
		}
	}

	// Append helpers leave prefix intact on failure and emit exact lowercase wire frames on success.
	prefix := []byte("prefix:")
	if got, err := pktline.AppendDataPacket(prefix, make([]byte, pktline.MaxPayloadLength+1)); !errors.Is(err, pktline.ErrProtocol) || string(got) != "prefix:" {
		t.Fatalf("AppendDataPacket(oversized) = (%q, %v)", got, err)
	}
	if got, err := pktline.AppendTextPacket(prefix, strings.Repeat("a", pktline.MaxPayloadLength)); !errors.Is(err, pktline.ErrProtocol) || string(got) != "prefix:" {
		t.Fatalf("AppendTextPacket(oversized) = (%q, %v)", got, err)
	}
	if got, err := pktline.AppendControlPacket(prefix, pktline.KindData); !errors.Is(err, pktline.ErrProtocol) || string(got) != "prefix:" {
		t.Fatalf("AppendControlPacket(KindData) = (%q, %v)", got, err)
	}

	maxLine := strings.Repeat("z", pktline.MaxPayloadLength-1)
	if got, err := pktline.AppendTextPacket(nil, maxLine); err != nil || len(got) != pktline.MaxPacketLength || string(got[:4]) != "fff0" || got[len(got)-1] != '\n' {
		t.Fatalf("AppendTextPacket(maxLine) len=%d hdr=%q err=%v", len(got), got[:4], err)
	}
}

func TestPacketHeaderAndAppendRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-packet-length",
		"REQ-protocol-packet-hex",
		"REQ-protocol-packet-write",
		"REQ-protocol-binary",
	)

	rapid.Check(t, func(rt *rapid.T) {
		payloadLen := rapid.IntRange(0, pktline.MaxPayloadLength).Draw(rt, "payloadLen")
		hdr, err := pktline.FormatHeader(payloadLen)
		if err != nil {
			rt.Fatalf("FormatHeader(%d): %v", payloadLen, err)
		}
		for i, b := range hdr {
			if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
				rt.Fatalf("FormatHeader(%d)[%d] = %q not lowercase hex", payloadLen, i, b)
			}
		}

		// Randomize ASCII hex case on each nibble and verify ParseHeader accepts both cases.
		var mixed [4]byte
		for i := range 4 {
			ch := hdr[i]
			if ch >= 'a' && ch <= 'f' && rapid.Bool().Draw(rt, "upper") {
				ch = ch - 'a' + 'A'
			}
			mixed[i] = ch
		}
		kind, gotLen, err := pktline.ParseHeader(mixed)
		if err != nil || kind != pktline.KindData || gotLen != payloadLen {
			rt.Fatalf("ParseHeader(%q) = (%s, %d, %v), want (data, %d, nil)", mixed, kind, gotLen, err, payloadLen)
		}
	})

	rapid.Check(t, func(rt *rapid.T) {
		payload := rapid.SliceOfN(rapid.Byte(), 0, 2048).Draw(rt, "payload")
		wire, err := pktline.AppendDataPacket([]byte("pre"), payload)
		if err != nil {
			rt.Fatalf("AppendDataPacket: %v", err)
		}
		if !bytes.HasPrefix(wire, []byte("pre")) {
			rt.Fatalf("prefix clobbered: %q", wire[:3])
		}
		var hdr [4]byte
		copy(hdr[:], wire[3:7])
		k, n, err := pktline.ParseHeader(hdr)
		if err != nil || k != pktline.KindData || n != len(payload) || !bytes.Equal(wire[7:], payload) {
			rt.Fatalf("round-trip mismatch: k=%s n=%d err=%v", k, n, err)
		}
	})
}
