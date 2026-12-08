package pktline_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type stubDeadlineTimeoutErr struct{}

func (stubDeadlineTimeoutErr) Error() string { return "stub read deadline exceeded" }
func (stubDeadlineTimeoutErr) Timeout() bool { return true }

type stubDeadlineReader struct {
	setCount int
	data     []byte
	failRead error
	onRead   func()
}

func (s *stubDeadlineReader) SetReadDeadline(_ time.Time) error {
	s.setCount++
	return nil
}

func (s *stubDeadlineReader) Read(p []byte) (int, error) {
	if s.onRead != nil {
		s.onRead()
	}
	if len(s.data) > 0 {
		p[0] = s.data[0]
		s.data = s.data[1:]
		return 1, nil
	}
	return 0, s.failRead
}

func assertNilContextPanics(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s with nil context did not panic", name)
		}
	}()
	fn()
}

func TestReaderOptionsValidationAndNilContext(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-input-first",
		"REQ-protocol-limit-values",
	)

	defOpts := pktline.DefaultReaderOptions()
	if v, ok := defOpts.MaxPacketLength.Get(); !ok || v != pktline.MaxPacketLength {
		t.Fatalf("DefaultReaderOptions().MaxPacketLength = (%d, %v)", v, ok)
	}

	nilR := pktline.NewReader(nil)
	if !errors.Is(nilR.Err(), pktline.ErrProtocol) {
		t.Fatalf("NewReader(nil).Err() = %v, want ErrProtocol", nilR.Err())
	}
	if _, err := nilR.ReadPacket(context.Background()); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("NewReader(nil).ReadPacket = %v, want ErrProtocol", err)
	}

	for _, badMax := range []int{-1, 1, 2, 3, pktline.MaxPacketLength + 1} {
		_, err := pktline.NewReaderWithOptions(bytes.NewReader(nil), pktline.ReaderOptions{
			Service:         "git-upload-pack",
			Version:         opt.Of(2),
			Phase:           "adv",
			MaxPacketLength: opt.Of(badMax),
		})
		if !errors.Is(err, pktline.ErrProtocol) {
			t.Fatalf("NewReaderWithOptions(MaxPacketLength=%d) = %v, want ErrProtocol", badMax, err)
		}
	}
	if _, err := pktline.NewReaderWithOptions(bytes.NewReader(nil), pktline.ReaderOptions{
		Version: opt.Of(1),
		Limits:  pktline.Limits{MaxTotalBytes: opt.Of[int64](-1)},
	}); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("NewReaderWithOptions(negative limit) = %v, want ErrProtocol", err)
	}
	if _, err := pktline.NewReaderWithOptions(nil, pktline.DefaultReaderOptions()); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("NewReaderWithOptions(nil) = %v, want ErrProtocol", err)
	}

	r := pktline.NewReader(strings.NewReader("0000"))
	var nilCtx context.Context
	assertNilContextPanics(t, "ReadPacket", func() { _, _ = r.ReadPacket(nilCtx) })
	assertNilContextPanics(t, "PeekPacket", func() { _, _ = r.PeekPacket(nilCtx) })
	assertNilContextPanics(t, "ReadText", func() { _, _, _ = r.ReadText(nilCtx, true) })
	assertNilContextPanics(t, "ReadDataUntilFlush", func() { _, _ = r.ReadDataUntilFlush(nilCtx) })
	assertNilContextPanics(t, "NewSectionReader", func() { _ = r.NewSectionReader(nilCtx, pktline.KindFlush) })
}

func TestReaderControlsTruncatedAndPeek(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-controls",
		"REQ-protocol-packet-invalid",
		"REQ-protocol-text-lf",
		"REQ-protocol-err",
		"REQ-protocol-cancel",
		"REQ-protocol-terminal",
	)

	ctx := context.Background()

	// Controls + empty data packet 0004 + binary data + clean EOF.
	stream := "0000" + "0001" + "0002" + "0004" + "0009a\x00b\r\n"
	r := pktline.NewReader(strings.NewReader(stream))
	r.SetMetadata("git-upload-pack", opt.Of(2), "cmd")

	p0, err := r.PeekPacket(ctx)
	if err != nil || p0.Kind != pktline.KindFlush {
		t.Fatalf("PeekPacket(flush) = (%+v, %v)", p0, err)
	}
	if r.PhasePackets() != 1 || r.TotalBytes() != 4 {
		t.Fatalf("after PeekPacket: PhasePackets=%d TotalBytes=%d", r.PhasePackets(), r.TotalBytes())
	}
	// Consuming peeked packet does not double-count.
	c0, err := r.ReadPacket(ctx)
	if err != nil || c0.Kind != pktline.KindFlush || r.PhasePackets() != 1 || r.TotalBytes() != 4 {
		t.Fatalf("ReadPacket after PeekPacket = (%+v, %v), pkts=%d bytes=%d", c0, err, r.PhasePackets(), r.TotalBytes())
	}

	c1, err := r.ReadPacket(ctx)
	if err != nil || c1.Kind != pktline.KindDelim {
		t.Fatalf("ReadPacket(delim) = (%+v, %v)", c1, err)
	}
	c2, err := r.ReadPacket(ctx)
	if err != nil || c2.Kind != pktline.KindResponseEnd {
		t.Fatalf("ReadPacket(response-end) = (%+v, %v)", c2, err)
	}

	// Peek data packet and mutate returned slice: subsequent ReadPacket must observe unmutated payload.
	peekEmpty, err := r.PeekPacket(ctx)
	if err != nil || peekEmpty.Kind != pktline.KindData || len(peekEmpty.Payload) != 0 || peekEmpty.IsControl() {
		t.Fatalf("PeekPacket(0004) = (%+v, %v)", peekEmpty, err)
	}
	gotEmpty, err := r.ReadPacket(ctx)
	if err != nil || gotEmpty.Kind != pktline.KindData || len(gotEmpty.Payload) != 0 {
		t.Fatalf("ReadPacket(0004) = (%+v, %v)", gotEmpty, err)
	}

	peekBin, err := r.PeekPacket(ctx)
	if err != nil || !bytes.Equal(peekBin.Payload, []byte("a\x00b\r\n")) {
		t.Fatalf("PeekPacket(bin) = (%+v, %v)", peekBin, err)
	}
	peekBin.Payload[0] = 'Z'
	gotBin, err := r.ReadPacket(ctx)
	if err != nil || !bytes.Equal(gotBin.Payload, []byte("a\x00b\r\n")) {
		t.Fatalf("ReadPacket(bin) after mutated peek = (%q, %v)", gotBin.Payload, err)
	}

	// Clean EOF at packet boundary leaves Err() == nil.
	if eofPkt, err := r.ReadPacket(ctx); !errors.Is(err, io.EOF) || eofPkt.Payload != nil || r.Err() != nil {
		t.Fatalf("ReadPacket at EOF = (%+v, %v), r.Err()=%v", eofPkt, err, r.Err())
	}
	if _, err := r.ReadPacket(ctx); !errors.Is(err, io.EOF) || r.Err() != nil {
		t.Fatalf("second ReadPacket at EOF = %v, r.Err()=%v", err, r.Err())
	}

	// Truncated headers (1, 2, 3 bytes) and truncated payload fail with *ProtocolError and latch sticky Err().
	for _, bad := range []string{"0", "00", "000", "0003", "000g", "fff1", "0008ab"} {
		br := pktline.NewReader(strings.NewReader(bad))
		_, err := br.ReadPacket(ctx)
		if !errors.Is(err, pktline.ErrProtocol) || !errors.Is(br.Err(), pktline.ErrProtocol) {
			t.Fatalf("ReadPacket(%q) = %v (Err=%v), want ErrProtocol", bad, err, br.Err())
		}
		// Sticky terminal error on subsequent call.
		if _, err2 := br.ReadPacket(ctx); !errors.Is(err2, pktline.ErrProtocol) {
			t.Fatalf("sticky ReadPacket(%q) = %v, want ErrProtocol", bad, err2)
		}
	}

	// Pre-cancelled context fails before touching wire and latches terminal state.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	src := bytes.NewReader([]byte("0000"))
	cr := pktline.NewReader(src)
	if _, err := cr.ReadPacket(cctx); !errors.Is(err, context.Canceled) || src.Len() != 4 {
		t.Fatalf("ReadPacket(cancelled) = %v, unread=%d", err, src.Len())
	}
	if _, err := cr.ReadPacket(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("sticky ReadPacket after cancel = %v, want context.Canceled", err)
	}
}

func TestReaderLimitsStopAndIdle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-limit-values",
		"REQ-protocol-limit-accounting",
		"REQ-protocol-limit-stop",
		"REQ-protocol-limit-idle",
		"REQ-protocol-error-data",
	)

	ctx := context.Background()

	// 1. MaxPacketLength option refuses declared oversized packet BEFORE reading payload.
	oversizedSrc := bytes.NewReader([]byte("000a123456"))
	maxLenR, err := pktline.NewReaderWithOptions(oversizedSrc, pktline.ReaderOptions{
		Service:         "git-upload-pack",
		Version:         opt.Of(0),
		Phase:           "wants",
		MaxPacketLength: opt.Of(8),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = maxLenR.ReadPacket(ctx)
	var perr *pktline.ProtocolError
	if !errors.As(err, &perr) || perr.Limit != pktline.LimitPacketLength || perr.Bound != 8 || perr.Observed != 10 {
		t.Fatalf("MaxPacketLength error = %+v", perr)
	}
	if oversizedSrc.Len() != 6 {
		t.Fatalf("expected 6 payload bytes left unread in underlying reader, got %d", oversizedSrc.Len())
	}

	// 2. MaxPhasePackets + ResetPhase monotonic TotalBytes.
	phaseSrc := bytes.NewReader([]byte("0005a0005b0000"))
	phaseR, err := pktline.NewReaderWithOptions(phaseSrc, pktline.ReaderOptions{
		Phase: "p1",
		Limits: pktline.Limits{
			MaxPhasePackets: opt.Of[int64](1),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if pkt, err := phaseR.ReadPacket(ctx); err != nil || string(pkt.Payload) != "a" {
		t.Fatalf("packet 1 = (%+v, %v)", pkt, err)
	}
	phaseR.ResetPhase("p2")
	if phaseR.PhasePackets() != 0 || phaseR.TotalBytes() != 5 {
		t.Fatalf("after ResetPhase: pkts=%d total=%d", phaseR.PhasePackets(), phaseR.TotalBytes())
	}
	if pkt, err := phaseR.ReadPacket(ctx); err != nil || string(pkt.Payload) != "b" || phaseR.TotalBytes() != 10 {
		t.Fatalf("packet 2 after ResetPhase = (%+v, %v), total=%d", pkt, err, phaseR.TotalBytes())
	}
	// Third packet in phase p2 exceeds MaxPhasePackets=1 without reading "0000".
	if _, err := phaseR.ReadPacket(ctx); !errors.As(err, &perr) || perr.Limit != pktline.LimitPhasePackets || perr.Bound != 1 || perr.Observed != 2 {
		t.Fatalf("phase packet limit error = %v (%+v)", err, perr)
	}
	if phaseSrc.Len() != 4 {
		t.Fatalf("expected 4 bytes of trailing flush left unread, got %d", phaseSrc.Len())
	}

	// 3. MaxTotalBytes:
	// 3a. MaxTotalBytes=0 permits clean EOF on empty stream, and consumes at most 1 byte on non-empty stream.
	zeroEOF, err := pktline.NewReaderWithOptions(bytes.NewReader(nil), pktline.ReaderOptions{
		Limits: pktline.Limits{MaxTotalBytes: opt.Of[int64](0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zeroEOF.ReadPacket(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("MaxTotalBytes=0 empty stream = %v, want io.EOF", err)
	}

	nonEmptyZeroSrc := bytes.NewReader([]byte("0000"))
	zeroFail, err := pktline.NewReaderWithOptions(nonEmptyZeroSrc, pktline.ReaderOptions{
		Limits: pktline.Limits{MaxTotalBytes: opt.Of[int64](0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zeroFail.ReadPacket(ctx); !errors.As(err, &perr) || perr.Limit != pktline.LimitTotalBytes || perr.Bound != 0 || perr.Observed != 1 || len(perr.PeerBytes) != 0 {
		t.Fatalf("MaxTotalBytes=0 non-empty = %v (%+v)", err, perr)
	}
	if nonEmptyZeroSrc.Len() != 3 {
		t.Fatalf("expected 3 bytes unread (at most 1 byte consumed beyond 0), got %d", nonEmptyZeroSrc.Len())
	}

	// 3b. Remaining < 4 (MaxTotalBytes=2 on "0000"): consumes 3 bytes (MaxTotalBytes+1), PeerBytes capped to 2.
	rem2Src := bytes.NewReader([]byte("0000"))
	rem2R, err := pktline.NewReaderWithOptions(rem2Src, pktline.ReaderOptions{
		Limits: pktline.Limits{MaxTotalBytes: opt.Of[int64](2)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rem2R.ReadPacket(ctx); !errors.As(err, &perr) || perr.Limit != pktline.LimitTotalBytes || perr.Bound != 2 || perr.Observed != 3 || len(perr.PeerBytes) > 2 {
		t.Fatalf("MaxTotalBytes=2 on 0000 = %v (%+v)", err, perr)
	}
	if rem2Src.Len() != 1 {
		t.Fatalf("expected 1 byte left unread, got %d", rem2Src.Len())
	}

	// 3c. Remaining >= 4 (MaxTotalBytes=10 on "0005x" + "0008abcd"): reads 4 header bytes "0008" (total=9 <= 10)
	// and refuses declared 4-byte payload BEFORE reading "abcd"!
	declSrc := bytes.NewReader([]byte("0005x0008abcd"))
	declR, err := pktline.NewReaderWithOptions(declSrc, pktline.ReaderOptions{
		Limits: pktline.Limits{MaxTotalBytes: opt.Of[int64](10)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if pkt, err := declR.ReadPacket(ctx); err != nil || string(pkt.Payload) != "x" {
		t.Fatalf("first packet = (%+v, %v)", pkt, err)
	}
	if _, err := declR.ReadPacket(ctx); !errors.As(err, &perr) || perr.Limit != pktline.LimitTotalBytes || perr.Bound != 10 || perr.Observed != 13 {
		t.Fatalf("declared oversized total bytes = %v (%+v)", err, perr)
	}
	if declSrc.Len() != 4 {
		t.Fatalf("expected all 4 payload bytes 'abcd' unread, got %d", declSrc.Len())
	}

	// 4. IdleTimeout:
	// 4a. IdleTimeout=0 fails immediately when empty, succeeds when peer writer is already offering bytes.
	cPipe, sPipe := pktline.NewMemoryPipe()
	idleZeroR, err := pktline.NewReaderWithOptions(sPipe, pktline.ReaderOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of[time.Duration](0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idleZeroR.ReadPacket(ctx); !errors.As(err, &perr) || perr.Limit != pktline.LimitIdle || perr.IdleBound != 0 {
		t.Fatalf("IdleTimeout=0 empty pipe = %v (%+v)", err, perr)
	}
	_ = cPipe.Close()
	_ = sPipe.Close()

	// 4b. IdleTimeout > 0 renews per-byte read deadlines deterministically (once per Read + 1 packet-exit clear) and fails when stalled.
	dripStub := &stubDeadlineReader{
		data:     []byte("0006hi00"),
		failRead: stubDeadlineTimeoutErr{},
	}
	slowR, err := pktline.NewReaderWithOptions(dripStub, pktline.ReaderOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of(40 * time.Millisecond)},
	})
	if err != nil {
		t.Fatal(err)
	}
	pkt, err := slowR.ReadPacket(ctx)
	if err != nil || string(pkt.Payload) != "hi" || dripStub.setCount != 7 {
		t.Fatalf("per-byte-progress ReadPacket = (%+v, %v), setCount=%d, want 7", pkt, err, dripStub.setCount)
	}
	_, err = slowR.ReadPacket(ctx)
	if !errors.As(err, &perr) || perr.Limit != pktline.LimitIdle || perr.IdleBound != 40*time.Millisecond {
		t.Fatalf("stalled ReadPacket = %v (%+v), want LimitIdle", err, perr)
	}

	wPipe, rPipe := pktline.NewMemoryPipe()
	pipeIdleR, err := pktline.NewReaderWithOptions(rPipe, pktline.ReaderOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of(20 * time.Millisecond)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pipeIdleR.ReadPacket(ctx); !errors.As(err, &perr) || perr.Limit != pktline.LimitIdle || perr.IdleBound != 20*time.Millisecond {
		t.Fatalf("stalled MemoryPipe ReadPacket = %v (%+v), want LimitIdle", err, perr)
	}
	_ = wPipe.Close()
	_ = rPipe.Close()

	// Non-deadline stream with IdleTimeout fails closed at construction.
	pr, pw := io.Pipe()
	_ = pr.Close()
	_ = pw.Close()
	if _, err := pktline.NewReaderWithOptions(pr, pktline.ReaderOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of(10 * time.Millisecond)},
	}); !errors.As(err, &perr) || perr.Limit != pktline.LimitIdle {
		t.Fatalf("NewReaderWithOptions(io.PipeReader, IdleTimeout) = %v, want LimitIdle ProtocolError", err)
	}

	// PeekPacket followed by ResetPhase accounts the unconsumed peeked packet to the new phase.
	peekPhaseR, err := pktline.NewReaderWithOptions(strings.NewReader("0005a0005b"), pktline.ReaderOptions{
		Phase:  "p1",
		Limits: pktline.Limits{MaxPhasePackets: opt.Of[int64](1)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peekPhaseR.PeekPacket(ctx); err != nil {
		t.Fatalf("PeekPacket(p1): %v", err)
	}
	peekPhaseR.ResetPhase("p2")
	if peekPhaseR.PhasePackets() != 1 {
		t.Fatalf("PhasePackets after ResetPhase with unconsumed peek = %d, want 1", peekPhaseR.PhasePackets())
	}
	if got, err := peekPhaseR.ReadPacket(ctx); err != nil || string(got.Payload) != "a" {
		t.Fatalf("ReadPacket(p2) consuming peek = (%+v, %v)", got, err)
	}
	if _, err := peekPhaseR.ReadPacket(ctx); !errors.As(err, &perr) || perr.Limit != pktline.LimitPhasePackets {
		t.Fatalf("second packet in p2 after peek = %v, want LimitPhasePackets", err)
	}

	// 4c. External ReadDeadlineSetter maps Timeout() error to LimitIdle, while context.DeadlineExceeded stays cancellation.
	stub := &stubDeadlineReader{failRead: stubDeadlineTimeoutErr{}}
	extR, err := pktline.NewReaderWithOptions(stub, pktline.ReaderOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of(15 * time.Millisecond)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := extR.ReadPacket(ctx); !errors.As(err, &perr) || perr.Limit != pktline.LimitIdle || stub.setCount < 2 {
		t.Fatalf("external ReadDeadlineSetter = %v (%+v), setCount=%d", err, perr, stub.setCount)
	}

	stubCtx := &stubDeadlineReader{failRead: context.DeadlineExceeded}
	extCtxR, err := pktline.NewReaderWithOptions(stubCtx, pktline.ReaderOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of(15 * time.Millisecond)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := extCtxR.ReadPacket(ctx); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("context.DeadlineExceeded from reader = %v, must not be misclassified as ErrProtocol", err)
	}

	// When ctx is cancelled while an external ReadDeadlineSetter
	// Read returns a Timeout() error, ReadPacket returns ctx.Err() (context.Canceled)
	// rather than *ProtocolError{Limit: LimitIdle}.
	midCancelCtx, midCancel := context.WithCancel(ctx)
	stubCancelTimeout := &stubDeadlineReader{
		failRead: stubDeadlineTimeoutErr{},
		onRead:   midCancel,
	}
	extCancelR, err := pktline.NewReaderWithOptions(stubCancelTimeout, pktline.ReaderOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of(15 * time.Millisecond)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := extCancelR.ReadPacket(midCancelCtx); !errors.Is(err, context.Canceled) || errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("cancelled ctx + Timeout() on ReadDeadlineSetter = %v, want context.Canceled (not ErrProtocol)", err)
	}
}

func TestReaderTextUntilFlushAndSectionReader(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-text-lf",
		"REQ-protocol-err",
		"REQ-protocol-binary",
		"REQ-protocol-framing-state",
	)

	ctx := context.Background()

	// ReadText with recognizeErrPacket=false vs true.
	rPlain := pktline.NewReader(strings.NewReader("000fERR denied\n0000"))
	k, txt, err := rPlain.ReadText(ctx, false)
	if err != nil || k != pktline.KindData || txt != "ERR denied" {
		t.Fatalf("ReadText(recognizeErrPacket=false) = (%s, %q, %v)", k, txt, err)
	}
	k, txt, err = rPlain.ReadText(ctx, true)
	if err != nil || k != pktline.KindFlush || txt != "" {
		t.Fatalf("ReadText(flush) = (%s, %q, %v)", k, txt, err)
	}

	rErr := pktline.NewReader(strings.NewReader("0008ok!\n000fERR denied\n0000"))
	rErr.SetMetadata("git-upload-pack", opt.Of(2), "fetch")
	if _, firstTxt, err := rErr.ReadText(ctx, true); err != nil || firstTxt != "ok!" {
		t.Fatalf("first ReadText = (%q, %v)", firstTxt, err)
	}
	_, _, err = rErr.ReadText(ctx, true)
	var remErr *pktline.RemoteError
	if !errors.Is(err, pktline.ErrRemote) || !errors.As(err, &remErr) {
		t.Fatalf("ReadText(ERR) = %v, want *RemoteError", err)
	}
	if remErr.Source != pktline.RemoteSourceErrPacket || remErr.Offset != 8 || remErr.Message != "denied" || string(remErr.Raw) != "ERR denied\n" {
		t.Fatalf("RemoteError metadata = %+v", remErr)
	}
	if !errors.Is(rErr.Err(), pktline.ErrRemote) {
		t.Fatalf("rErr.Err() = %v, want ErrRemote", rErr.Err())
	}

	// ReadDataUntilFlush: binary concatenation, premature EOF, unexpected delim.
	rData := pktline.NewReader(strings.NewReader("0007ab\x0000040006\r\n0000"))
	gotData, err := rData.ReadDataUntilFlush(ctx)
	if err != nil || !bytes.Equal(gotData, []byte("ab\x00\r\n")) {
		t.Fatalf("ReadDataUntilFlush = (%q, %v)", gotData, err)
	}
	if _, err := pktline.NewReader(strings.NewReader("0005x")).ReadDataUntilFlush(ctx); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("ReadDataUntilFlush(premature EOF) = %v, want ErrProtocol", err)
	}
	if _, err := pktline.NewReader(strings.NewReader("0005x0001")).ReadDataUntilFlush(ctx); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("ReadDataUntilFlush(delim) = %v, want ErrProtocol", err)
	}

	// NewSectionReader: streams across 0004 empty packets until KindDelim, leaving tail intact.
	rSec := pktline.NewReader(strings.NewReader("0007abc00040006de00010008tail0000"))
	sec := rSec.NewSectionReader(ctx, pktline.KindDelim)
	var secOut bytes.Buffer
	var small [2]byte
	for {
		n, serr := sec.Read(small[:])
		if n > 0 {
			secOut.Write(small[:n])
		}
		if errors.Is(serr, io.EOF) {
			break
		}
		if serr != nil {
			t.Fatalf("SectionReader.Read: %v", serr)
		}
	}
	if secOut.String() != "abcde" {
		t.Fatalf("SectionReader output = %q, want 'abcde'", secOut.String())
	}
	tail, err := rSec.ReadDataUntilFlush(ctx)
	if err != nil || string(tail) != "tail" {
		t.Fatalf("after SectionReader, ReadDataUntilFlush = (%q, %v)", tail, err)
	}

	// Invalid terminator KindData, premature EOF, and unexpected control packet in SectionReader.
	badTermR := pktline.NewReader(strings.NewReader("0000"))
	if _, err := badTermR.NewSectionReader(ctx, pktline.KindData).Read(make([]byte, 4)); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("SectionReader(KindData) = %v, want ErrProtocol", err)
	}
	eofSecR := pktline.NewReader(strings.NewReader("0005x"))
	if _, err := io.ReadAll(eofSecR.NewSectionReader(ctx, pktline.KindFlush)); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("SectionReader(premature EOF) = %v, want ErrProtocol", err)
	}
	wrongCtrlR := pktline.NewReader(strings.NewReader("0005x0002"))
	if _, err := io.ReadAll(wrongCtrlR.NewSectionReader(ctx, pktline.KindFlush)); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("SectionReader(wrong control) = %v, want ErrProtocol", err)
	}
}

type chunkingReader struct {
	data  []byte
	sizes []int
	step  int
}

func (c *chunkingReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	sz := len(p)
	if len(c.sizes) > 0 {
		sz = min(sz, c.sizes[c.step%len(c.sizes)])
		c.step++
	}
	n := copy(p[:sz], c.data)
	c.data = c.data[n:]
	return n, nil
}

func TestReaderChunkedDeliveryAndPeekRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-packet-length",
		"REQ-protocol-packet-hex",
		"REQ-protocol-controls",
		"REQ-protocol-binary",
		"REQ-protocol-limit-accounting",
	)

	rapid.Check(t, func(rt *rapid.T) {
		numPkts := rapid.IntRange(0, 20).Draw(rt, "numPkts")
		wantPkts := make([]pktline.Packet, 0, numPkts)
		var wire []byte
		var err error

		for range numPkts {
			k := pktline.Kind(rapid.IntRange(0, 3).Draw(rt, "kind"))
			if k.IsControl() {
				wire, err = pktline.AppendControlPacket(wire, k)
				if err != nil {
					rt.Fatal(err)
				}
				wantPkts = append(wantPkts, pktline.Packet{Kind: k})
			} else {
				payload := rapid.SliceOfN(rapid.Byte(), 0, 512).Draw(rt, "payload")
				wire, err = pktline.AppendDataPacket(wire, payload)
				if err != nil {
					rt.Fatal(err)
				}
				wantPkts = append(wantPkts, pktline.Packet{Kind: pktline.KindData, Payload: payload})
			}
		}

		chunkSizes := rapid.SliceOfN(rapid.IntRange(1, 37), 1, 8).Draw(rt, "chunkSizes")
		r := pktline.NewReader(&chunkingReader{data: wire, sizes: chunkSizes})
		ctx := context.Background()

		for i, want := range wantPkts {
			if rapid.Bool().Draw(rt, "doPeek") {
				peeked, perr := r.PeekPacket(ctx)
				if perr != nil {
					rt.Fatalf("pkt %d PeekPacket: %v", i, perr)
				}
				if peeked.Kind != want.Kind || !bytes.Equal(peeked.Payload, want.Payload) {
					rt.Fatalf("pkt %d peek mismatch", i)
				}
			}
			got, rerr := r.ReadPacket(ctx)
			if rerr != nil {
				rt.Fatalf("pkt %d ReadPacket: %v", i, rerr)
			}
			if got.Kind != want.Kind || !bytes.Equal(got.Payload, want.Payload) {
				rt.Fatalf("pkt %d ReadPacket mismatch: got %+v, want %+v", i, got, want)
			}
		}

		if _, err := r.ReadPacket(ctx); !errors.Is(err, io.EOF) {
			rt.Fatalf("expected final io.EOF, got %v", err)
		}
		if r.PhasePackets() != int64(numPkts) || r.TotalBytes() != int64(len(wire)) {
			rt.Fatalf("accounting = (pkts=%d, bytes=%d), want (%d, %d)", r.PhasePackets(), r.TotalBytes(), numPkts, len(wire))
		}
	})
}
