package pktline_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSidebandEnumsAdaptersAndValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-band-size",
		"REQ-protocol-band-invalid",
		"REQ-protocol-input-first",
	)

	bandCases := []struct {
		b     pktline.Band
		valid bool
		str   string
	}{
		{pktline.Band(0), false, "Band(0)"},
		{pktline.BandData, true, "data"},
		{pktline.BandProgress, true, "progress"},
		{pktline.BandError, true, "error"},
		{pktline.Band(4), false, "Band(4)"},
	}
	for _, tc := range bandCases {
		if tc.b.Valid() != tc.valid || tc.b.String() != tc.str {
			t.Fatalf("Band(%d) = (%v, %q), want (%v, %q)", tc.b, tc.b.Valid(), tc.b.String(), tc.valid, tc.str)
		}
	}

	modeCases := []struct {
		m       pktline.SidebandMode
		valid   bool
		maxPkt  int
		maxData int
		str     string
	}{
		{pktline.SidebandNone, true, 0, 0, "none"},
		{pktline.Sideband1000, true, 1000, 995, "side-band"},
		{pktline.Sideband64k, true, 65520, 65515, "side-band-64k"},
		{pktline.SidebandMode(3), false, 0, 0, "SidebandMode(3)"},
	}
	for _, tc := range modeCases {
		if tc.m.Valid() != tc.valid || tc.m.MaxPacketLength() != tc.maxPkt || tc.m.MaxDataLength() != tc.maxData || tc.m.String() != tc.str {
			t.Fatalf("SidebandMode(%d) mismatch", tc.m)
		}
	}

	// Nil ProgressSinkFunc is a safe no-op; non-nil invokes callback.
	var nilSink pktline.ProgressSinkFunc
	nilSink.HandleProgress([]byte("ignored"))
	var seen string
	nonNilSink := pktline.ProgressSinkFunc(func(msg []byte) {
		seen = string(msg)
	})
	nonNilSink.HandleProgress([]byte("Counting objects: 3"))
	if seen != "Counting objects: 3" {
		t.Fatalf("ProgressSinkFunc = %q", seen)
	}

	// Constructor validation.
	if _, err := pktline.NewSidebandMux(nil, pktline.Sideband1000); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("NewSidebandMux(nil) = %v", err)
	}
	for _, badMode := range []pktline.SidebandMode{pktline.SidebandNone, pktline.SidebandMode(9)} {
		if _, err := pktline.NewSidebandMux(pktline.NewWriter(&bytes.Buffer{}), badMode); !errors.Is(err, pktline.ErrProtocol) {
			t.Fatalf("NewSidebandMux(%s) = %v, want ErrProtocol", badMode, err)
		}
		if _, err := pktline.NewSidebandDemux(pktline.NewReader(strings.NewReader("")), badMode, nil); !errors.Is(err, pktline.ErrProtocol) {
			t.Fatalf("NewSidebandDemux(%s) = %v, want ErrProtocol", badMode, err)
		}
	}
	if _, err := pktline.NewSidebandDemux(nil, pktline.Sideband64k, nil); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("NewSidebandDemux(nil) = %v", err)
	}

	// Nil context panics on SidebandMux and SidebandDemux methods.
	mux, err := pktline.NewSidebandMux(pktline.NewWriter(&bytes.Buffer{}), pktline.Sideband1000)
	if err != nil {
		t.Fatal(err)
	}
	demux, err := pktline.NewSidebandDemux(pktline.NewReader(strings.NewReader("0000")), pktline.Sideband1000, nil)
	if err != nil {
		t.Fatal(err)
	}
	var nilCtx context.Context
	assertNilContextPanics(t, "WriteBand", func() { _, _ = mux.WriteBand(nilCtx, pktline.BandData, nil) })
	assertNilContextPanics(t, "WriteKeepalive", func() { _ = mux.WriteKeepalive(nilCtx, pktline.BandData) })
	assertNilContextPanics(t, "WriteText", func() { _, _ = mux.WriteText(nilCtx, pktline.BandData, "hi") })
	assertNilContextPanics(t, "DataWriter", func() { _ = mux.DataWriter(nilCtx) })
	assertNilContextPanics(t, "Delim", func() { _ = mux.Delim(nilCtx) })
	assertNilContextPanics(t, "Flush", func() { _ = mux.Flush(nilCtx) })
	assertNilContextPanics(t, "ReadPacket", func() { _, _ = demux.ReadPacket(nilCtx) })
	assertNilContextPanics(t, "ReadText", func() { _, _, _ = demux.ReadText(nilCtx) })
	assertNilContextPanics(t, "ReadContext", func() { _, _ = demux.ReadContext(nilCtx, make([]byte, 1)) })

	// REQ-protocol-input-first on SidebandMux: invalid band, keepalive band, or oversized text fails ahead of cancellation with 0 bytes emitted.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	var buf bytes.Buffer
	cmux, _ := pktline.NewSidebandMux(pktline.NewWriter(&buf), pktline.Sideband1000)
	if _, err := cmux.WriteBand(cctx, pktline.Band(0), []byte("x")); !errors.Is(err, pktline.ErrProtocol) || buf.Len() != 0 {
		t.Fatalf("WriteBand(Band(0), cancelled) = %v, len=%d", err, buf.Len())
	}
	var buf2 bytes.Buffer
	cmux2, _ := pktline.NewSidebandMux(pktline.NewWriter(&buf2), pktline.Sideband1000)
	if err := cmux2.WriteKeepalive(cctx, pktline.BandError); !errors.Is(err, pktline.ErrProtocol) || buf2.Len() != 0 {
		t.Fatalf("WriteKeepalive(BandError, cancelled) = %v, len=%d", err, buf2.Len())
	}
	var buf3 bytes.Buffer
	cmux3, _ := pktline.NewSidebandMux(pktline.NewWriter(&buf3), pktline.Sideband1000)
	if _, err := cmux3.WriteText(cctx, pktline.Band(9), "hi"); !errors.Is(err, pktline.ErrProtocol) || buf3.Len() != 0 {
		t.Fatalf("WriteText(Band(9), cancelled) = %v, len=%d", err, buf3.Len())
	}
	var buf4 bytes.Buffer
	cmux4, _ := pktline.NewSidebandMux(pktline.NewWriter(&buf4), pktline.Sideband1000)
	if _, err := cmux4.WriteText(cctx, pktline.BandData, strings.Repeat("a", pktline.Sideband1000MaxDataLength)); !errors.Is(err, pktline.ErrProtocol) || buf4.Len() != 0 {
		t.Fatalf("WriteText(oversized Sideband1000, cancelled) = %v, len=%d", err, buf4.Len())
	}
}

func TestSidebandMuxChunkingKeepalivesAndDemuxErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-band-size",
		"REQ-protocol-band-demux",
		"REQ-protocol-band-invalid",
		"REQ-protocol-band-empty",
		"REQ-protocol-pack-end",
		"REQ-protocol-limit-accounting",
		"REQ-protocol-terminal",
	)

	ctx := context.Background()

	// Sideband1000 chunks 2000 data bytes into 995 + 995 + 10 (wire lengths 1000, 1000, 15).
	var wire bytes.Buffer
	w := pktline.NewWriter(&wire)
	mux, err := pktline.NewSidebandMux(w, pktline.Sideband1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := mux.WriteKeepalive(ctx, pktline.BandData); err != nil {
		t.Fatal(err)
	}
	if err := mux.WriteKeepalive(ctx, pktline.BandProgress); err != nil {
		t.Fatal(err)
	}
	if _, err := mux.WriteBand(ctx, pktline.BandProgress, []byte("Enumerating: 10\r")); err != nil {
		t.Fatal(err)
	}
	packPayload := bytes.Repeat([]byte("PACK"), 500) // 2000 bytes
	dw := mux.DataWriter(ctx)
	if n, err := dw.Write(nil); err != nil || n != 0 {
		t.Fatalf("DataWriter.Write(nil) = (%d, %v)", n, err)
	}
	if copied, err := io.Copy(dw, bytes.NewReader(packPayload)); err != nil || copied != int64(len(packPayload)) {
		t.Fatalf("io.Copy(DataWriter) = (%d, %v)", copied, err)
	}
	if _, err := mux.WriteBand(ctx, pktline.BandProgress, []byte("done.\n")); err != nil {
		t.Fatal(err)
	}
	if err := mux.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	// Verify every packet in wire obeys Sideband1000MaxPacketLength (1000).
	inspectR := pktline.NewReader(bytes.NewReader(wire.Bytes()))
	for {
		pkt, perr := inspectR.ReadPacket(ctx)
		if errors.Is(perr, io.EOF) {
			break
		}
		if perr != nil {
			t.Fatal(perr)
		}
		if pkt.WireLength() > pktline.Sideband1000MaxPacketLength {
			t.Fatalf("emitted sideband-1000 packet length %d > 1000", pkt.WireLength())
		}
	}

	// Demultiplex with tiny 7-byte caller buffer, verifying progress events, keepalive accounting, and cloned slices.
	var progressMsgs []string
	r := pktline.NewReader(bytes.NewReader(wire.Bytes()))
	demux, err := pktline.NewSidebandDemux(r, pktline.Sideband1000, pktline.ProgressSinkFunc(func(msg []byte) {
		progressMsgs = append(progressMsgs, string(msg))
		// Mutate delivered slice to prove defensive cloning.
		for i := range msg {
			msg[i] = 'X'
		}
	}))
	if err != nil {
		t.Fatal(err)
	}

	var gotPack bytes.Buffer
	var tiny [7]byte
	for {
		n, derr := demux.Read(tiny[:])
		if n > 0 {
			gotPack.Write(tiny[:n])
		}
		if errors.Is(derr, io.EOF) {
			break
		}
		if derr != nil {
			t.Fatalf("demux.Read: %v", derr)
		}
	}
	if !bytes.Equal(gotPack.Bytes(), packPayload) {
		t.Fatalf("demultiplexed pack mismatch: got %d bytes, want %d", gotPack.Len(), len(packPayload))
	}
	if !slices.Equal(progressMsgs, []string{"Enumerating: 10\r", "done.\n"}) {
		t.Fatalf("progressMsgs = %q", progressMsgs)
	}
	// Total packets: 2 keepalives + 1 progress + 3 data chunks + 1 progress + 1 flush = 8 packets.
	if r.PhasePackets() != 8 || r.TotalBytes() != int64(wire.Len()) {
		t.Fatalf("reader accounting = (pkts=%d, bytes=%d), want (8, %d)", r.PhasePackets(), r.TotalBytes(), wire.Len())
	}
	// Sticky clean EOF on subsequent Read.
	if n, err := demux.Read(tiny[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("subsequent demux.Read = (%d, %v), want (0, io.EOF)", n, err)
	}

	// REQ-protocol-pack-end: BandError AFTER pack data (instead of flush) fails with *RemoteError!
	var fatalAfterPack bytes.Buffer
	fw := pktline.NewWriter(&fatalAfterPack)
	fmux, _ := pktline.NewSidebandMux(fw, pktline.Sideband64k)
	_, _ = fmux.WriteBand(ctx, pktline.BandData, []byte("PACK-PREFIX"))
	_, _ = fmux.WriteBand(ctx, pktline.BandError, []byte("aborting due to disk error"))
	_ = fmux.Flush(ctx)

	fr := pktline.NewReader(&fatalAfterPack)
	fr.SetMetadata("git-upload-pack", opt.Of(2), "packfile")
	fdemux, _ := pktline.NewSidebandDemux(fr, pktline.Sideband64k, nil)
	_, err = io.ReadAll(fdemux)
	var remErr *pktline.RemoteError
	if !errors.Is(err, pktline.ErrRemote) || !errors.As(err, &remErr) {
		t.Fatalf("BandError after pack data = %v, want *RemoteError", err)
	}
	if remErr.Source != pktline.RemoteSourceSideband3 || remErr.Message != "aborting due to disk error" || string(remErr.Raw) != "aborting due to disk error" {
		t.Fatalf("RemoteError = %+v", remErr)
	}
	// Sticky terminal error on subsequent Read.
	if _, err2 := fdemux.Read(make([]byte, 4)); !errors.Is(err2, pktline.ErrRemote) {
		t.Fatalf("sticky demux Read after BandError = %v", err2)
	}

	// Empty BandError ("0005\x03") still fails with *RemoteError with empty Message and non-nil empty Raw.
	emptyErrDemux, _ := pktline.NewSidebandDemux(pktline.NewReader(strings.NewReader("0005\x030000")), pktline.Sideband1000, nil)
	if _, err := io.ReadAll(emptyErrDemux); !errors.As(err, &remErr) || remErr.Message != "" || remErr.Raw == nil || len(remErr.Raw) != 0 {
		t.Fatalf("empty BandError = %v (%+v)", err, remErr)
	}

	// Malformed sideband streams fail with *ProtocolError:
	// 1) missing flush before EOF, 2) unexpected delim, 3) unexpected response-end,
	// 4) 0004 missing band byte, 5) band 0, 6) band 4, 7) 1001-byte packet in Sideband1000.
	var over1000 []byte
	over1000, _ = pktline.AppendDataPacket(over1000, append([]byte{byte(pktline.BandData)}, bytes.Repeat([]byte("a"), 996)...))
	over1000, _ = pktline.AppendControlPacket(over1000, pktline.KindFlush)

	malformedStreams := []struct {
		name      string
		raw       []byte
		wantLimit pktline.LimitKind
		wantObs   int64
	}{
		{"missing flush at EOF", []byte("0006\x01x"), pktline.LimitNone, 0},
		{"unexpected delim", []byte("0006\x01x0001"), pktline.LimitNone, 0},
		{"unexpected response-end", []byte("0006\x01x0002"), pktline.LimitNone, 0},
		{"0004 without band byte", []byte("00040000"), pktline.LimitNone, 0},
		{"invalid band 0", []byte("0006\x00x0000"), pktline.LimitNone, 0},
		{"invalid band 4", []byte("0006\x04x0000"), pktline.LimitNone, 0},
		{"1001 wire bytes in Sideband1000", over1000, pktline.LimitPacketLength, 1001},
	}
	for _, tc := range malformedStreams {
		mr := pktline.NewReader(bytes.NewReader(tc.raw))
		md, _ := pktline.NewSidebandDemux(mr, pktline.Sideband1000, nil)
		_, err := io.ReadAll(md)
		var perr *pktline.ProtocolError
		if !errors.Is(err, pktline.ErrProtocol) || !errors.As(err, &perr) {
			t.Fatalf("%s: got %v, want *ProtocolError", tc.name, err)
		}
		if perr.Limit != tc.wantLimit || perr.Observed != tc.wantObs {
			t.Fatalf("%s: Limit=(%s, %d), want (%s, %d)", tc.name, perr.Limit, perr.Observed, tc.wantLimit, tc.wantObs)
		}
	}
}

func TestSidebandAllPacketDemuxAndOversizedPrePayloadStop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-band-size",
		"REQ-protocol-band-demux",
		"REQ-protocol-band-empty",
		"REQ-protocol-limit-stop",
		"REQ-protocol-terminal",
	)

	ctx := context.Background()

	// 1. v2 sideband-all response sections separated by KindDelim, interleaved with
	// BandProgress and empty 0005\x01 BandData keepalives, terminated by KindFlush + KindResponseEnd.
	var wire bytes.Buffer
	w := pktline.NewWriter(&wire)
	mux, err := pktline.NewSidebandMux(w, pktline.Sideband64k)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := mux.WriteText(ctx, pktline.BandData, "acknowledgments"); err != nil || n != len("acknowledgments\n") {
		t.Fatalf("WriteText(acknowledgments) = (%d, %v)", n, err)
	}
	if _, err := mux.WriteText(ctx, pktline.BandProgress, "negotiating"); err != nil {
		t.Fatal(err)
	}
	if _, err := mux.WriteText(ctx, pktline.BandData, "ready"); err != nil {
		t.Fatal(err)
	}
	if err := mux.Delim(ctx); err != nil {
		t.Fatal(err)
	}
	if err := mux.WriteKeepalive(ctx, pktline.BandData); err != nil {
		t.Fatal(err)
	}
	if _, err := mux.WriteText(ctx, pktline.BandData, "packfile"); err != nil {
		t.Fatal(err)
	}
	if _, err := mux.WriteBand(ctx, pktline.BandData, []byte("PACK-BYTES")); err != nil {
		t.Fatal(err)
	}
	if err := mux.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteResponseEnd(ctx); err != nil {
		t.Fatal(err)
	}

	var progress []string
	r := pktline.NewReader(bytes.NewReader(wire.Bytes()))
	demux, err := pktline.NewSidebandDemux(r, pktline.Sideband64k, pktline.ProgressSinkFunc(func(msg []byte) {
		progress = append(progress, string(msg))
	}))
	if err != nil {
		t.Fatal(err)
	}

	if k, txt, err := demux.ReadText(ctx); err != nil || k != pktline.KindData || txt != "acknowledgments" {
		t.Fatalf("pkt 1 = (%s, %q, %v)", k, txt, err)
	}
	if k, txt, err := demux.ReadText(ctx); err != nil || k != pktline.KindData || txt != "ready" {
		t.Fatalf("pkt 2 = (%s, %q, %v)", k, txt, err)
	}
	if k, txt, err := demux.ReadText(ctx); err != nil || k != pktline.KindDelim || txt != "" {
		t.Fatalf("delim = (%s, %q, %v)", k, txt, err)
	}
	// Empty 0005\x01 BandData yields non-nil empty slice on ReadPacket.
	keepPkt, err := demux.ReadPacket(ctx)
	if err != nil || keepPkt.Kind != pktline.KindData || keepPkt.Payload == nil || len(keepPkt.Payload) != 0 {
		t.Fatalf("0005\\x01 ReadPacket = (%+v, %v)", keepPkt, err)
	}
	if k, txt, err := demux.ReadText(ctx); err != nil || k != pktline.KindData || txt != "packfile" {
		t.Fatalf("packfile header = (%s, %q, %v)", k, txt, err)
	}
	dataPkt, err := demux.ReadPacket(ctx)
	if err != nil || dataPkt.Kind != pktline.KindData || string(dataPkt.Payload) != "PACK-BYTES" {
		t.Fatalf("packfile payload = (%+v, %v)", dataPkt, err)
	}
	flushPkt, err := demux.ReadPacket(ctx)
	if err != nil || flushPkt.Kind != pktline.KindFlush {
		t.Fatalf("flush = (%+v, %v)", flushPkt, err)
	}
	endPkt, err := demux.ReadPacket(ctx)
	if err != nil || endPkt.Kind != pktline.KindResponseEnd {
		t.Fatalf("response-end = (%+v, %v)", endPkt, err)
	}
	if !slices.Equal(progress, []string{"negotiating\n"}) {
		t.Fatalf("progress = %q", progress)
	}

	// 2. BandError on ReadText fails with *RemoteError (RemoteSourceSideband3).
	var errWire bytes.Buffer
	errMux, _ := pktline.NewSidebandMux(pktline.NewWriter(&errWire), pktline.Sideband1000)
	_, _ = errMux.WriteText(ctx, pktline.BandError, "server exploded")
	errDemux, _ := pktline.NewSidebandDemux(pktline.NewReader(&errWire), pktline.Sideband1000, nil)
	_, _, rErr := errDemux.ReadText(ctx)
	var remErr *pktline.RemoteError
	if !errors.As(rErr, &remErr) || remErr.Source != pktline.RemoteSourceSideband3 || remErr.Message != "server exploded\n" {
		t.Fatalf("ReadText(BandError) = %v (%+v)", rErr, remErr)
	}

	// 3. Premature EOF on ReadPacket fails with *ProtocolError.
	eofDemux, _ := pktline.NewSidebandDemux(pktline.NewReader(strings.NewReader("")), pktline.Sideband1000, nil)
	if _, err := eofDemux.ReadPacket(ctx); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("ReadPacket(EOF) = %v, want ErrProtocol", err)
	}

	// 4. Partial ReadContext leaving unread buffered bytes rejects subsequent ReadPacket with *ProtocolError.
	mixDemux, _ := pktline.NewSidebandDemux(pktline.NewReader(strings.NewReader("0009\x01abcd0000")), pktline.Sideband1000, nil)
	var two [2]byte
	if n, err := mixDemux.ReadContext(ctx, two[:]); err != nil || n != 2 || string(two[:]) != "ab" {
		t.Fatalf("partial ReadContext = (%d, %q, %v)", n, two[:], err)
	}
	if _, err := mixDemux.ReadPacket(ctx); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("ReadPacket with unread ReadContext bytes = %v, want ErrProtocol", err)
	}

	// 5. Oversized Sideband1000 packet ("03e9" = 1001 wire bytes) over default NewReader (maxPktLen=65520)
	// fails BEFORE reading any of the 997 payload bytes, with PeerBytes capped to <= 1000!
	for _, useReadPacket := range []bool{false, true} {
		rawSrc := bytes.NewReader([]byte("03e9" + strings.Repeat("x", 997)))
		overDemux, err := pktline.NewSidebandDemux(pktline.NewReader(rawSrc), pktline.Sideband1000, nil)
		if err != nil {
			t.Fatal(err)
		}
		var callErr error
		if useReadPacket {
			_, callErr = overDemux.ReadPacket(ctx)
		} else {
			_, callErr = overDemux.ReadContext(ctx, make([]byte, 16))
		}
		var perr *pktline.ProtocolError
		if !errors.As(callErr, &perr) || perr.Limit != pktline.LimitPacketLength || perr.Bound != 1000 || perr.Observed != 1001 || len(perr.PeerBytes) > 1000 {
			t.Fatalf("useReadPacket=%v: oversized Sideband1000 err = %v (%+v)", useReadPacket, callErr, perr)
		}
		if rawSrc.Len() != 997 {
			t.Fatalf("useReadPacket=%v: expected all 997 payload bytes left unread, got %d", useReadPacket, rawSrc.Len())
		}
	}

	// Also verify already-peeked oversized packet on Reader is rejected and PeerBytes capped to 1000.
	peekSrc := bytes.NewReader([]byte("03e9" + strings.Repeat("y", 997)))
	peekR := pktline.NewReader(peekSrc)
	if _, err := peekR.PeekPacket(ctx); err != nil {
		t.Fatal(err)
	}
	peekDemux, err := pktline.NewSidebandDemux(peekR, pktline.Sideband1000, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, peekCallErr := peekDemux.ReadPacket(ctx)
	var perr *pktline.ProtocolError
	if !errors.As(peekCallErr, &perr) || perr.Limit != pktline.LimitPacketLength || perr.Bound != 1000 || perr.Observed != 1001 || len(perr.PeerBytes) > 1000 {
		t.Fatalf("peeked oversized Sideband1000 err = %v (%+v)", peekCallErr, perr)
	}
}

func TestSidebandMuxDemuxRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-band-size",
		"REQ-protocol-band-demux",
		"REQ-protocol-band-empty",
		"REQ-protocol-pack-end",
	)

	rapid.Check(t, func(rt *rapid.T) {
		mode := pktline.Sideband1000
		if rapid.Bool().Draw(rt, "use64k") {
			mode = pktline.Sideband64k
		}
		numOps := rapid.IntRange(0, 20).Draw(rt, "numOps")
		readBufSize := rapid.IntRange(1, 2048).Draw(rt, "readBufSize")

		ctx := context.Background()
		var wire bytes.Buffer
		w := pktline.NewWriter(&wire)
		mux, err := pktline.NewSidebandMux(w, mode)
		if err != nil {
			rt.Fatal(err)
		}

		var wantData bytes.Buffer
		var wantProgress [][]byte

		for range numOps {
			op := rapid.IntRange(0, 3).Draw(rt, "op")
			switch op {
			case 0: // BandData
				chunk := rapid.SliceOfN(rapid.Byte(), 1, 2500).Draw(rt, "dataChunk")
				n, err := mux.WriteBand(ctx, pktline.BandData, chunk)
				if err != nil || n != len(chunk) {
					rt.Fatalf("WriteBand(BandData) = (%d, %v)", n, err)
				}
				wantData.Write(chunk)
			case 1: // BandProgress
				msg := rapid.SliceOfN(rapid.Byte(), 1, 300).Draw(rt, "progMsg")
				n, err := mux.WriteBand(ctx, pktline.BandProgress, msg)
				if err != nil || n != len(msg) {
					rt.Fatalf("WriteBand(BandProgress) = (%d, %v)", n, err)
				}
				wantProgress = append(wantProgress, msg)
			case 2: // Keepalive BandData
				if err := mux.WriteKeepalive(ctx, pktline.BandData); err != nil {
					rt.Fatal(err)
				}
			case 3: // Keepalive BandProgress
				if err := mux.WriteKeepalive(ctx, pktline.BandProgress); err != nil {
					rt.Fatal(err)
				}
			}
		}
		if err := mux.Flush(ctx); err != nil {
			rt.Fatal(err)
		}

		var gotProgress [][]byte
		r := pktline.NewReader(&wire)
		demux, err := pktline.NewSidebandDemux(r, mode, pktline.ProgressSinkFunc(func(msg []byte) {
			gotProgress = append(gotProgress, msg)
		}))
		if err != nil {
			rt.Fatal(err)
		}

		var gotData bytes.Buffer
		rbuf := make([]byte, readBufSize)
		for {
			n, rerr := demux.ReadContext(ctx, rbuf)
			if n > 0 {
				gotData.Write(rbuf[:n])
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				rt.Fatalf("ReadContext: %v", rerr)
			}
		}

		if !bytes.Equal(gotData.Bytes(), wantData.Bytes()) {
			rt.Fatalf("data mismatch: got %d bytes, want %d", gotData.Len(), wantData.Len())
		}
		if len(gotProgress) != len(wantProgress) {
			rt.Fatalf("progress count = %d, want %d", len(gotProgress), len(wantProgress))
		}
		for i := range wantProgress {
			if !bytes.Equal(gotProgress[i], wantProgress[i]) {
				rt.Fatalf("progress[%d] mismatch", i)
			}
		}
	})
}

func TestSidebandDemuxReadPacketPayloadOwnership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var wire bytes.Buffer
	w := pktline.NewWriter(&wire)
	mux, err := pktline.NewSidebandMux(w, pktline.Sideband64k)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range [][]byte{[]byte("first-longer-frame"), []byte("second-frame"), []byte("third-frame")} {
		if _, err := mux.WriteBand(ctx, pktline.BandData, msg); err != nil {
			t.Fatal(err)
		}
	}
	if err := mux.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	demux, err := pktline.NewSidebandDemux(pktline.NewReader(&wire), pktline.Sideband64k, nil)
	if err != nil {
		t.Fatal(err)
	}
	pkt1, err := demux.ReadPacket(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pkt2, err := demux.ReadPacket(ctx)
	if err != nil {
		t.Fatal(err)
	}
	streamOut, err := io.ReadAll(demux)
	if err != nil {
		t.Fatal(err)
	}
	if string(pkt1.Payload) != "first-longer-frame" {
		t.Fatalf("pkt1.Payload mutated after subsequent reads: got %q, want %q", pkt1.Payload, "first-longer-frame")
	}
	if string(pkt2.Payload) != "second-frame" {
		t.Fatalf("pkt2.Payload mutated after ReadContext: got %q, want %q", pkt2.Payload, "second-frame")
	}
	if string(streamOut) != "third-frame" {
		t.Fatalf("streamOut = %q, want %q", streamOut, "third-frame")
	}
}

func TestSidebandMuxRespectsNarrowedWriterMaxPacketLength(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-band-size",
		"REQ-protocol-pkt-limits",
	)

	ctx := context.Background()

	// Writer ceiling 64 (< Sideband1000=1000 and Sideband64k=65520) chunks payloads cleanly.
	var wire bytes.Buffer
	w, err := pktline.NewWriterWithOptions(&wire, pktline.WriterOptions{
		MaxPacketLength: opt.Of(64),
	})
	if err != nil {
		t.Fatal(err)
	}
	mux, err := pktline.NewSidebandMux(w, pktline.Sideband64k)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("abcd1234"), 40) // 320 bytes -> 6 chunks of <= 59 data bytes
	n, err := mux.WriteBand(ctx, pktline.BandData, payload)
	if err != nil || n != len(payload) {
		t.Fatalf("WriteBand over 64-byte writer = (%d, %v), want (%d, nil)", n, err, len(payload))
	}
	dw := mux.DataWriter(ctx)
	if _, err := dw.Write(payload[:120]); err != nil {
		t.Fatalf("DataWriter.Write over 64-byte writer = %v", err)
	}
	if _, err := mux.WriteText(ctx, pktline.BandProgress, "short progress"); err != nil {
		t.Fatalf("WriteText within 64-byte writer = %v", err)
	}
	// WriteText exceeding 32-byte writer ceiling fails cleanly with LimitPacketLength (Bound 32).
	var wireTextOver bytes.Buffer
	wtOver, _ := pktline.NewWriterWithOptions(&wireTextOver, pktline.WriterOptions{
		MaxPacketLength: opt.Of(32),
	})
	muxTextOver, _ := pktline.NewSidebandMux(wtOver, pktline.Sideband64k)
	_, textErr := muxTextOver.WriteText(ctx, pktline.BandProgress, strings.Repeat("x", 40))
	var perr *pktline.ProtocolError
	if !errors.As(textErr, &perr) || perr.Limit != pktline.LimitPacketLength || perr.Bound != 32 {
		t.Fatalf("WriteText over 32-byte ceiling = %v (%+v), want LimitPacketLength Bound=32", textErr, perr)
	}

	if err := mux.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := pktline.NewReaderWithOptions(&wire, pktline.ReaderOptions{
		MaxPacketLength: opt.Of(64),
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotProgress []string
	demux, err := pktline.NewSidebandDemux(r, pktline.Sideband64k, pktline.ProgressSinkFunc(func(msg []byte) {
		gotProgress = append(gotProgress, string(msg))
	}))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(demux)
	if err != nil {
		t.Fatalf("ReadAll over 64-byte reader = %v", err)
	}
	wantAll := append(slices.Clone(payload), payload[:120]...)
	if !bytes.Equal(got, wantAll) {
		t.Fatalf("demuxed bytes len=%d, want %d", len(got), len(wantAll))
	}
	if !slices.Equal(gotProgress, []string{"short progress\n"}) {
		t.Fatalf("gotProgress = %q, want [\"short progress\\n\"]", gotProgress)
	}

	// MaxPacketLength == 5 allows 0-byte keepalive (0005<band>) and rejects non-empty data cleanly.
	var keepBuf bytes.Buffer
	w5, err := pktline.NewWriterWithOptions(&keepBuf, pktline.WriterOptions{
		MaxPacketLength: opt.Of(pktline.HeaderLength + 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	mux5, err := pktline.NewSidebandMux(w5, pktline.Sideband1000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mux5.WriteBand(ctx, pktline.BandData, nil); err != nil {
		t.Fatalf("keepalive on 5-byte writer = %v", err)
	}
	if _, err := mux5.WriteBand(ctx, pktline.BandData, []byte("x")); !errors.As(err, &perr) || perr.Limit != pktline.LimitPacketLength || perr.Bound != 5 {
		t.Fatalf("non-empty WriteBand on 5-byte writer = %v, want LimitPacketLength Bound=5", err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		maxPkt := rapid.IntRange(pktline.HeaderLength+2, 1200).Draw(rt, "maxPkt")
		mode := pktline.Sideband1000
		if rapid.Bool().Draw(rt, "mode64k") {
			mode = pktline.Sideband64k
		}
		data := rapid.SliceOfN(rapid.Byte(), 0, 2500).Draw(rt, "data")

		var buf bytes.Buffer
		pw, err := pktline.NewWriterWithOptions(&buf, pktline.WriterOptions{
			MaxPacketLength: opt.Of(maxPkt),
		})
		if err != nil {
			rt.Fatal(err)
		}
		sm, err := pktline.NewSidebandMux(pw, mode)
		if err != nil {
			rt.Fatal(err)
		}
		if _, err := sm.WriteBand(ctx, pktline.BandData, data); err != nil {
			rt.Fatalf("WriteBand(maxPkt=%d, mode=%s, len=%d) = %v", maxPkt, mode, len(data), err)
		}
		if err := sm.Flush(ctx); err != nil {
			rt.Fatal(err)
		}

		pr, err := pktline.NewReaderWithOptions(&buf, pktline.ReaderOptions{
			MaxPacketLength: opt.Of(maxPkt),
		})
		if err != nil {
			rt.Fatal(err)
		}
		sd, err := pktline.NewSidebandDemux(pr, mode, nil)
		if err != nil {
			rt.Fatal(err)
		}
		out, err := io.ReadAll(sd)
		if err != nil {
			rt.Fatalf("ReadAll(maxPkt=%d, mode=%s) = %v", maxPkt, mode, err)
		}
		if !bytes.Equal(out, data) {
			rt.Fatalf("round-trip mismatch: got %d bytes, want %d", len(out), len(data))
		}
	})
}
