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

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}

type stubDeadlineWriter struct {
	setCount  int
	failWrite error
	onWrite   func()
}

func (s *stubDeadlineWriter) SetWriteDeadline(_ time.Time) error {
	s.setCount++
	return nil
}

func (s *stubDeadlineWriter) Write(_ []byte) (int, error) {
	if s.onWrite != nil {
		s.onWrite()
	}
	return 0, s.failWrite
}

type zeroProgressReader struct {
	emptyReads int
	data       []byte
}

func (z *zeroProgressReader) Read(p []byte) (int, error) {
	if z.emptyReads > 0 {
		z.emptyReads--
		return 0, nil
	}
	if len(z.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, z.data)
	z.data = z.data[n:]
	return n, nil
}

func TestWriterOptionsValidationPrecedenceAndNilContext(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-packet-write",
		"REQ-protocol-text-write",
		"REQ-protocol-input-first",
		"REQ-protocol-cancel",
		"REQ-protocol-terminal",
	)

	if v, ok := pktline.DefaultWriterOptions().MaxPacketLength.Get(); !ok || v != pktline.MaxPacketLength {
		t.Fatal("unexpected DefaultWriterOptions().MaxPacketLength")
	}

	nilW := pktline.NewWriter(nil)
	if !errors.Is(nilW.Err(), pktline.ErrProtocol) {
		t.Fatalf("NewWriter(nil).Err() = %v", nilW.Err())
	}
	if _, err := nilW.WriteData(context.Background(), []byte("x")); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("NewWriter(nil).WriteData = %v", err)
	}

	for _, badMax := range []int{-1, 1, 2, 3, pktline.MaxPacketLength + 1} {
		if _, err := pktline.NewWriterWithOptions(&bytes.Buffer{}, pktline.WriterOptions{MaxPacketLength: opt.Of(badMax)}); !errors.Is(err, pktline.ErrProtocol) {
			t.Fatalf("NewWriterWithOptions(MaxPacketLength=%d) = %v, want ErrProtocol", badMax, err)
		}
	}
	if _, err := pktline.NewWriterWithOptions(&bytes.Buffer{}, pktline.WriterOptions{
		Version: opt.Of(2),
		Limits:  pktline.Limits{MaxPhasePackets: opt.Of[int64](-1)},
	}); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("NewWriterWithOptions(negative limit) = %v", err)
	}
	if _, err := pktline.NewWriterWithOptions(nil, pktline.DefaultWriterOptions()); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("NewWriterWithOptions(nil) = %v", err)
	}

	// Nil context panics across all Writer methods.
	w := pktline.NewWriter(&bytes.Buffer{})
	var nilCtx context.Context
	assertNilContextPanics(t, "WriteData", func() { _, _ = w.WriteData(nilCtx, nil) })
	assertNilContextPanics(t, "WriteText", func() { _, _ = w.WriteText(nilCtx, "") })
	assertNilContextPanics(t, "WriteTextRaw", func() { _, _ = w.WriteTextRaw(nilCtx, "") })
	assertNilContextPanics(t, "WriteControl", func() { _ = w.WriteControl(nilCtx, pktline.KindFlush) })
	assertNilContextPanics(t, "WriteFlush", func() { _ = w.WriteFlush(nilCtx) })
	assertNilContextPanics(t, "WriteDelim", func() { _ = w.WriteDelim(nilCtx) })
	assertNilContextPanics(t, "WriteResponseEnd", func() { _ = w.WriteResponseEnd(nilCtx) })
	assertNilContextPanics(t, "WriteErr", func() { _ = w.WriteErr(nilCtx, "x") })
	assertNilContextPanics(t, "WriteStream", func() { _, _ = w.WriteStream(nilCtx, bytes.NewReader(nil)) })

	// REQ-protocol-input-first: invalid framing and limit violations fail AHEAD OF cancelled context with 0 bytes emitted.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()

	checkInputFirst := func(name string, opts pktline.WriterOptions, call func(*pktline.Writer) error) {
		t.Helper()
		var buf bytes.Buffer
		tw, err := pktline.NewWriterWithOptions(&buf, opts)
		if err != nil {
			t.Fatal(err)
		}
		err = call(tw)
		if !errors.Is(err, pktline.ErrProtocol) {
			t.Fatalf("%s with cancelled ctx = %v, want ErrProtocol ahead of context.Canceled", name, err)
		}
		if buf.Len() != 0 {
			t.Fatalf("%s emitted %d bytes on refused local input", name, buf.Len())
		}
	}

	checkInputFirst("oversized WriteData", pktline.WriterOptions{MaxPacketLength: opt.Of(8)}, func(tw *pktline.Writer) error {
		_, err := tw.WriteData(cctx, []byte("12345"))
		return err
	})
	checkInputFirst("oversized WriteText", pktline.WriterOptions{MaxPacketLength: opt.Of(8)}, func(tw *pktline.Writer) error {
		_, err := tw.WriteText(cctx, "1234")
		return err
	})
	checkInputFirst("oversized WriteTextRaw", pktline.WriterOptions{MaxPacketLength: opt.Of(8)}, func(tw *pktline.Writer) error {
		_, err := tw.WriteTextRaw(cctx, "12345")
		return err
	})
	checkInputFirst("invalid WriteControl(KindData)", pktline.DefaultWriterOptions(), func(tw *pktline.Writer) error {
		return tw.WriteControl(cctx, pktline.KindData)
	})
	checkInputFirst("zero MaxPhasePackets", pktline.WriterOptions{
		Limits: pktline.Limits{MaxPhasePackets: opt.Of[int64](0)},
	}, func(tw *pktline.Writer) error {
		return tw.WriteFlush(cctx)
	})
	checkInputFirst("MaxTotalBytes=3 on flush", pktline.WriterOptions{
		Limits: pktline.Limits{MaxTotalBytes: opt.Of[int64](3)},
	}, func(tw *pktline.Writer) error {
		return tw.WriteFlush(cctx)
	})
	checkInputFirst("nil src in WriteStream", pktline.DefaultWriterOptions(), func(tw *pktline.Writer) error {
		_, err := tw.WriteStream(cctx, nil)
		return err
	})

	// Valid local inputs with pre-cancelled ctx fail with context.Canceled, emit 0 bytes, and latch sticky state.
	var validCancelBuf bytes.Buffer
	cw := pktline.NewWriter(&validCancelBuf)
	if _, err := cw.WriteText(cctx, "hello"); !errors.Is(err, context.Canceled) || validCancelBuf.Len() != 0 {
		t.Fatalf("WriteText(cancelled) = %v, len=%d", err, validCancelBuf.Len())
	}
	if err := cw.WriteFlush(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("sticky WriteFlush after cancel = %v, want context.Canceled", err)
	}
}

func TestWriterFramesStreamLimitsAndIdle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-packet-write",
		"REQ-protocol-text-write",
		"REQ-protocol-binary",
		"REQ-protocol-err",
		"REQ-protocol-limit-accounting",
		"REQ-protocol-limit-idle",
	)

	ctx := context.Background()
	var buf bytes.Buffer
	w := pktline.NewWriter(&buf)
	w.SetMetadata("git-receive-pack", opt.Of(1), "options")

	// WriteText, WriteTextRaw (including empty push-option "0004"), WriteData, controls, WriteErr.
	if n, err := w.WriteText(ctx, "version 1"); err != nil || n != 14 {
		t.Fatalf("WriteText = (%d, %v)", n, err)
	}
	if n, err := w.WriteTextRaw(ctx, ""); err != nil || n != 4 {
		t.Fatalf("WriteTextRaw('') = (%d, %v)", n, err)
	}
	if n, err := w.WriteTextRaw(ctx, "ci.skip"); err != nil || n != 11 {
		t.Fatalf("WriteTextRaw('ci.skip') = (%d, %v)", n, err)
	}
	if n, err := w.WriteData(ctx, []byte{0x00, 0xff, '\r'}); err != nil || n != 7 {
		t.Fatalf("WriteData = (%d, %v)", n, err)
	}
	if err := w.WriteDelim(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFlush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteResponseEnd(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteErr(ctx, "quota exceeded"); err != nil {
		t.Fatal(err)
	}

	wantWire := "000eversion 1\n" +
		"0004" +
		"000bci.skip" +
		"0007\x00\xff\r" +
		"0001" +
		"0000" +
		"0002" +
		"0017ERR quota exceeded\n"
	if buf.String() != wantWire {
		t.Fatalf("wire mismatch:\ngot:  %q\nwant: %q", buf.String(), wantWire)
	}
	if w.PhasePackets() != 8 || w.TotalBytes() != int64(len(wantWire)) {
		t.Fatalf("accounting = (pkts=%d, bytes=%d), want (8, %d)", w.PhasePackets(), w.TotalBytes(), len(wantWire))
	}
	w.ResetPhase("next")
	if w.PhasePackets() != 0 || w.TotalBytes() != int64(len(wantWire)) {
		t.Fatalf("after ResetPhase: pkts=%d bytes=%d", w.PhasePackets(), w.TotalBytes())
	}

	// WriteStream chunks at maxPktLen - 4 without trailing flush; empty stream emits 0 packets.
	var sbuf bytes.Buffer
	sw, err := pktline.NewWriterWithOptions(&sbuf, pktline.WriterOptions{MaxPacketLength: opt.Of(9)})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := sw.WriteStream(ctx, bytes.NewReader(nil)); err != nil || n != 0 || sbuf.Len() != 0 {
		t.Fatalf("WriteStream(empty) = (%d, %v), len=%d", n, err, sbuf.Len())
	}
	if n, err := sw.WriteStream(ctx, strings.NewReader("abcdefghijk")); err != nil || n != 11 {
		t.Fatalf("WriteStream(11 bytes) = (%d, %v)", n, err)
	}
	if sbuf.String() != "0009abcde0009fghij0005k" {
		t.Fatalf("WriteStream wire = %q", sbuf.String())
	}

	// MaxPacketLength=4 permits empty WriteStream, rejects non-empty WriteStream.
	hdrOnlyW, err := pktline.NewWriterWithOptions(&bytes.Buffer{}, pktline.WriterOptions{MaxPacketLength: opt.Of(4)})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := hdrOnlyW.WriteStream(ctx, bytes.NewReader(nil)); err != nil || n != 0 {
		t.Fatalf("MaxPacketLength=4 empty WriteStream = (%d, %v)", n, err)
	}
	if _, err := hdrOnlyW.WriteStream(ctx, strings.NewReader("x")); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("MaxPacketLength=4 non-empty WriteStream = %v, want ErrProtocol", err)
	}

	// MaxPacketLength=4 WriteStream loops across (0, nil) Read calls,
	// succeeding on eventual EOF and failing with LimitPacketLength on eventual payload bytes.
	hdrOnlyZeroEOF, err := pktline.NewWriterWithOptions(&bytes.Buffer{}, pktline.WriterOptions{MaxPacketLength: opt.Of(4)})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := hdrOnlyZeroEOF.WriteStream(ctx, &zeroProgressReader{emptyReads: 3}); err != nil || n != 0 {
		t.Fatalf("MaxPacketLength=4 (0,nil)->EOF WriteStream = (%d, %v)", n, err)
	}
	hdrOnlyZeroData, err := pktline.NewWriterWithOptions(&bytes.Buffer{}, pktline.WriterOptions{MaxPacketLength: opt.Of(4)})
	if err != nil {
		t.Fatal(err)
	}
	var perr *pktline.ProtocolError
	if _, err := hdrOnlyZeroData.WriteStream(ctx, &zeroProgressReader{emptyReads: 3, data: []byte("x")}); !errors.As(err, &perr) || perr.Limit != pktline.LimitPacketLength {
		t.Fatalf("MaxPacketLength=4 (0,nil)->'x' WriteStream = %v (%+v), want LimitPacketLength", err, perr)
	}

	// Short writer triggers io.ErrShortWrite and latches terminal error.
	shW := pktline.NewWriter(shortWriter{})
	if _, err := shW.WriteFlush(ctx), shW.Err(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("shortWriter err = %v, want io.ErrShortWrite", err)
	}

	// Write idle timeout over MemoryPipe when peer stalls fails with LimitIdle.
	wPipe, rPipe := pktline.NewMemoryPipe()
	idleW, err := pktline.NewWriterWithOptions(wPipe, pktline.WriterOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of(20 * time.Millisecond)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idleW.WriteText(ctx, "stall"); !errors.As(err, &perr) || perr.Limit != pktline.LimitIdle || perr.IdleBound != 20*time.Millisecond {
		t.Fatalf("stalled WriteText = %v (%+v), want LimitIdle", err, perr)
	}
	_ = wPipe.Close()
	_ = rPipe.Close()

	// Non-deadline writer with IdleTimeout fails closed at construction.
	pr, pw := io.Pipe()
	_ = pr.Close()
	_ = pw.Close()
	if _, err := pktline.NewWriterWithOptions(pw, pktline.WriterOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of(10 * time.Millisecond)},
	}); !errors.As(err, &perr) || perr.Limit != pktline.LimitIdle {
		t.Fatalf("NewWriterWithOptions(io.PipeWriter, IdleTimeout) = %v, want LimitIdle ProtocolError", err)
	}

	// External WriteDeadlineSetter timeout maps to LimitIdle.
	stub := &stubDeadlineWriter{failWrite: stubDeadlineTimeoutErr{}}
	extW, err := pktline.NewWriterWithOptions(stub, pktline.WriterOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of(10 * time.Millisecond)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := extW.WriteFlush(ctx); !errors.As(err, &perr) || perr.Limit != pktline.LimitIdle || stub.setCount < 2 {
		t.Fatalf("external WriteDeadlineSetter = %v (%+v), setCount=%d", err, perr, stub.setCount)
	}

	// When ctx is cancelled while an external WriteDeadlineSetter
	// Write returns a Timeout() error, WriteFlush returns ctx.Err() (context.Canceled)
	// rather than *ProtocolError{Limit: LimitIdle}.
	midCancelCtx, midCancel := context.WithCancel(ctx)
	stubCancelTimeout := &stubDeadlineWriter{
		failWrite: stubDeadlineTimeoutErr{},
		onWrite:   midCancel,
	}
	extCancelW, err := pktline.NewWriterWithOptions(stubCancelTimeout, pktline.WriterOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of(10 * time.Millisecond)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := extCancelW.WriteFlush(midCancelCtx); !errors.Is(err, context.Canceled) || errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("cancelled ctx + Timeout() on WriteDeadlineSetter = %v, want context.Canceled (not ErrProtocol)", err)
	}
}

func TestWriterStreamRoundTripRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-packet-write",
		"REQ-protocol-binary",
	)

	rapid.Check(t, func(rt *rapid.T) {
		maxPktLen := rapid.IntRange(5, 256).Draw(rt, "maxPktLen")
		payload := rapid.SliceOfN(rapid.Byte(), 0, 2048).Draw(rt, "payload")

		ctx := context.Background()
		var wire bytes.Buffer
		w, err := pktline.NewWriterWithOptions(&wire, pktline.WriterOptions{MaxPacketLength: opt.Of(maxPktLen)})
		if err != nil {
			rt.Fatal(err)
		}
		n, err := w.WriteStream(ctx, bytes.NewReader(payload))
		if err != nil || n != int64(len(payload)) {
			rt.Fatalf("WriteStream = (%d, %v), want %d", n, err, len(payload))
		}
		if err := w.WriteFlush(ctx); err != nil {
			rt.Fatal(err)
		}

		r, err := pktline.NewReaderWithOptions(&wire, pktline.ReaderOptions{MaxPacketLength: opt.Of(maxPktLen)})
		if err != nil {
			rt.Fatal(err)
		}
		got, err := r.ReadDataUntilFlush(ctx)
		if err != nil || !bytes.Equal(got, payload) {
			rt.Fatalf("ReadDataUntilFlush mismatch: err=%v len(got)=%d len(want)=%d", err, len(got), len(payload))
		}
	})

	// Explicit MaxPacketLength=0 keeps Err()==nil until an actual packet is read or written.
	zw, err := pktline.NewWriterWithOptions(&bytes.Buffer{}, pktline.WriterOptions{MaxPacketLength: opt.Of(0), Phase: "init"})
	if err != nil || zw.Err() != nil {
		t.Fatalf("NewWriterWithOptions(MaxPacketLength=0) = (%v, %v)", err, zw.Err())
	}
	if n, err := zw.WriteStream(context.Background(), bytes.NewReader(nil)); err != nil || n != 0 || zw.Err() != nil {
		t.Fatalf("WriteStream(empty, MaxPacketLength=0) = (%d, %v, %v)", n, err, zw.Err())
	}
	zw.ResetPhase("pack")
	var wPerr *pktline.ProtocolError
	if err := zw.WriteFlush(context.Background()); !errors.As(err, &wPerr) || wPerr.Limit != pktline.LimitPacketLength || wPerr.Bound != 0 || wPerr.Phase != "pack" {
		t.Fatalf("WriteFlush(MaxPacketLength=0) = %v, want LimitPacketLength Bound=0 Phase=pack", err)
	}
	zrEmpty, err := pktline.NewReaderWithOptions(bytes.NewReader(nil), pktline.ReaderOptions{MaxPacketLength: opt.Of(0)})
	if err != nil {
		t.Fatalf("NewReaderWithOptions(empty, MaxPacketLength=0): %v", err)
	}
	if _, err := zrEmpty.ReadPacket(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("ReadPacket(empty, MaxPacketLength=0) = %v, want io.EOF", err)
	}
}
