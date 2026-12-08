package transport_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestServiceConversationKindWireLimitsAndEvents(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-versions",
		"REQ-protocol-limit-values",
		"REQ-protocol-limit-inputs",
		"REQ-protocol-input-first",
		"REQ-carrier-kinds",
	)

	for _, svc := range []transport.Service{
		transport.ServiceUploadPack,
		transport.ServiceReceivePack,
		transport.ServiceUploadArchive,
	} {
		if !svc.Valid() {
			t.Fatalf("expected %q to be valid", svc)
		}
		short := svc.ShortName()
		gotSvc, ok := transport.ServiceFromShortName(short)
		if !ok || gotSvc != svc {
			t.Fatalf("ServiceFromShortName(%q) = (%q, %v), want (%q, true)", short, gotSvc, ok, svc)
		}
		gotFull, ok := transport.ParseService(string(svc))
		if !ok || gotFull != svc {
			t.Fatalf("ParseService(%q) = (%q, %v)", svc, gotFull, ok)
		}
	}
	if transport.Service("git-bogus").Valid() {
		t.Fatalf("unexpected valid bogus service")
	}

	for _, k := range []transport.ConversationKind{
		transport.ConversationUnknown,
		transport.ConversationStream,
		transport.ConversationStateless,
		transport.ConversationKind(99),
	} {
		if k.Valid() != (k <= transport.ConversationStateless) || k.String() == "" {
			t.Fatalf("ConversationKind(%d) Valid/String mismatch", k)
		}
	}

	def := transport.DefaultWireLimits()
	if err := transport.ValidateWireLimits(def, pktline.DirectionRead, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "test"); err != nil {
		t.Fatalf("DefaultWireLimits failed validation: %v", err)
	}
	// Explicit zero WireLimits is valid (zero counts/bytes permit none, zero idle permits no waiting).
	if err := transport.ValidateWireLimits(transport.WireLimits{}, pktline.DirectionRead, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "zero"); err != nil {
		t.Fatalf("zero WireLimits should be structurally valid: %v", err)
	}

	badLimits := []transport.WireLimits{
		{MaxPacketLength: -1},
		{MaxPacketLength: 3},
		{MaxPacketLength: pktline.MaxPacketLength + 1},
		{MaxPhasePackets: -1},
		{MaxTotalBytes: -1},
		{MaxCapabilities: -1},
		{MaxCapabilityBytes: -1},
		{MaxNegotiationRounds: -1},
		{IdleTimeout: -time.Millisecond},
	}
	for i, bad := range badLimits {
		err := transport.ValidateWireLimits(bad, pktline.DirectionRead, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "validate")
		if !errors.Is(err, transport.ErrProtocol) {
			t.Fatalf("case %d: expected ErrProtocol, got %v", i, err)
		}
	}

	var nilSink transport.EventSinkFunc
	nilSink.OnEvent(transport.Event{Kind: transport.EventProgress, Message: []byte("ignored")})

	var gotEvents []transport.Event
	sink := transport.EventSinkFunc(func(ev transport.Event) {
		gotEvents = append(gotEvents, ev)
	})
	sink.OnEvent(transport.Event{Kind: transport.EventNotice, Message: []byte("hello")})
	if len(gotEvents) != 1 || string(gotEvents[0].Message) != "hello" {
		t.Fatalf("EventSinkFunc failed: %+v", gotEvents)
	}
}

func TestInMemoryStreamAndStatelessConversations(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-memory-conversation",
		"REQ-protocol-codec-seam",
		"REQ-protocol-release",
		"REQ-carrier-seam",
		"REQ-carrier-kinds",
		"REQ-carrier-in-process",
		"REQ-carrier-http-response-end",
	)

	ctx := context.Background()

	// 1. Continuous stream conversation over MemoryPipe.
	clientConv, srvStream := transport.NewInMemoryStream(transport.ServiceUploadPack)
	defer func() { _ = clientConv.Close() }()
	defer func() { _ = srvStream.Close() }()

	if clientConv.Kind() != transport.ConversationStream {
		t.Fatalf("Kind = %v, want stream", clientConv.Kind())
	}
	if _, err := clientConv.Round(ctx, transport.RoundRequest{Phase: "fetch"}); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected ErrCarrierFailure calling Round on stream conversation, got %v", err)
	}

	srvErrCh := make(chan error, 1)
	go func() {
		wr, err := transport.NewProtocolWriter(srvStream.Writer(), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", transport.DefaultWireLimits())
		if err != nil {
			srvErrCh <- err
			return
		}
		advCaps := transport.NewCapabilityList(transport.Capability{Name: "ls-refs"})
		if err := transport.WriteV2Advertisement(ctx, wr, transport.V2Advertisement{
			Service:      transport.ServiceUploadPack,
			Format:       object.SHA1,
			Capabilities: advCaps,
		}, transport.DefaultWireLimits()); err != nil {
			srvErrCh <- err
			return
		}
		rd, err := transport.NewProtocolReader(srvStream.Reader(), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "cmd", transport.DefaultWireLimits())
		if err != nil {
			srvErrCh <- err
			return
		}
		cmdReq, err := transport.ReadV2CommandRequest(ctx, rd, advCaps, object.SHA1, nil, nil, transport.DefaultWireLimits())
		if err != nil {
			srvErrCh <- err
			return
		}
		if cmdReq.EOF || cmdReq.Command != "ls-refs" {
			srvErrCh <- errors.New("unexpected command")
			return
		}
		srvErrCh <- srvStream.Close()
	}()

	clientRd, err := transport.NewProtocolReader(clientConv.Advertisement(), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", transport.DefaultWireLimits())
	if err != nil {
		t.Fatalf("NewProtocolReader: %v", err)
	}
	v2Adv, err := transport.ReadV2Advertisement(ctx, clientRd, transport.ServiceUploadPack, object.FormatUnset, transport.DefaultWireLimits())
	if err != nil {
		t.Fatalf("ReadV2Advertisement: %v", err)
	}
	if !v2Adv.Capabilities.Has("ls-refs") {
		t.Fatalf("expected ls-refs capability in %+v", v2Adv)
	}
	clientWr, err := transport.NewProtocolWriter(clientConv.Writer(), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "cmd", transport.DefaultWireLimits())
	if err != nil {
		t.Fatalf("NewProtocolWriter: %v", err)
	}
	if err := transport.WriteV2CommandRequest(ctx, clientWr, transport.V2CommandRequest{
		Command: "ls-refs",
		Format:  object.SHA1,
	}, v2Adv.Capabilities, transport.DefaultWireLimits()); err != nil {
		t.Fatalf("WriteV2CommandRequest: %v", err)
	}
	if err := <-srvErrCh; err != nil {
		t.Fatalf("server stream goroutine: %v", err)
	}

	// 2. Stateless round conversation with trailing 0002 stripping.
	var nilHandler transport.StatelessRoundHandlerFunc
	if _, err := transport.NewInMemoryStateless(ctx, transport.ServiceUploadPack, nilHandler); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected ErrCarrierFailure for nil StatelessRoundHandlerFunc, got %v", err)
	}

	roundCount := 0
	statelessConv, err := transport.NewInMemoryStateless(ctx, transport.ServiceUploadPack, transport.StatelessRoundHandlerFunc(func(_ context.Context, advertise bool, req io.Reader, resp io.Writer) error {
		if advertise {
			_, _ = resp.Write(mustPktText("version 2"))
			_, _ = resp.Write(mustPktText("ls-refs"))
			_, _ = resp.Write(mustPktControl(pktline.KindFlush))
			_, _ = resp.Write(mustPktControl(pktline.KindResponseEnd))
			return nil
		}
		roundCount++
		reqBytes, err := io.ReadAll(req)
		if err != nil {
			return err
		}
		if len(reqBytes) == 0 {
			return errors.New("empty request")
		}
		_, _ = resp.Write(mustPktText(testSHA1ID(1).String() + " refs/heads/main"))
		_, _ = resp.Write(mustPktControl(pktline.KindFlush))
		_, _ = resp.Write(mustPktControl(pktline.KindResponseEnd))
		return nil
	}))
	if err != nil {
		t.Fatalf("NewInMemoryStateless: %v", err)
	}
	if statelessConv.Kind() != transport.ConversationStateless {
		t.Fatalf("Kind = %v, want stateless", statelessConv.Kind())
	}
	advBytes, err := io.ReadAll(statelessConv.Advertisement())
	if err != nil {
		t.Fatalf("read stateless advertisement: %v", err)
	}
	if bytes.HasSuffix(advBytes, []byte("0002")) {
		t.Fatalf("expected trailing 0002 to be stripped from advertisement, got %q", advBytes)
	}
	rc, err := statelessConv.Round(ctx, transport.NewBytesRoundRequest("ls-refs", mustPktText("command=ls-refs"), false))
	if err != nil {
		t.Fatalf("Round: %v", err)
	}
	roundReply, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read round reply: %v", err)
	}
	_ = rc.Close()
	if bytes.HasSuffix(roundReply, []byte("0002")) || roundCount != 1 {
		t.Fatalf("unexpected round reply %q (roundCount=%d)", roundReply, roundCount)
	}
	if err := statelessConv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := statelessConv.Round(ctx, transport.NewBytesRoundRequest("ls-refs", []byte("x"), false)); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected closed stateless conversation Round to fail with ErrCarrierFailure, got %v", err)
	}
}

func TestProtocolIdleDeadlineCancellationZeroPacketAndEarlyPackClose(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-limit-idle",
		"REQ-protocol-limit-accounting",
		"REQ-protocol-limit-stop",
		"REQ-protocol-limit-values",
		"REQ-protocol-terminal",
		"REQ-protocol-pack-end",
		"REQ-protocol-cancel",
		"REQ-protocol-release",
		"REQ-operations-nothing-outlives",
	)

	ctx := context.Background()
	blocker := newBlockingNeverReader()
	defer func() { _ = blocker.Close() }()

	lim := transport.DefaultWireLimits()
	lim.IdleTimeout = 20 * time.Millisecond
	rd, err := transport.NewProtocolReader(blocker, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "advertisement", lim)
	if err != nil {
		t.Fatalf("NewProtocolReader: %v", err)
	}
	_, err = transport.ReadV0Advertisement(ctx, rd, transport.ServiceUploadPack, transport.ProtocolV0, object.FormatUnset, lim)
	var perr *transport.ProtocolError
	if !errors.As(err, &perr) || perr.Limit != transport.LimitIdle {
		t.Fatalf("expected ProtocolError with LimitIdle, got %v", err)
	}

	// Context cancellation during a blocked read under a 5-minute IdleTimeout aborts immediately (`REQ-protocol-cancel`, `REQ-operations-nothing-outlives`).
	cancelBlocker := newBlockingNeverReader()
	defer func() { _ = cancelBlocker.Close() }()
	longLim := transport.DefaultWireLimits()
	longLim.IdleTimeout = 5 * time.Minute
	cRd, err := transport.NewProtocolReader(cancelBlocker, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "advertisement", longLim)
	if err != nil {
		t.Fatalf("NewProtocolReader(cancel): %v", err)
	}
	cCtx, cancelNow := context.WithCancel(ctx)
	doneCh := make(chan error, 1)
	go func() {
		_, rErr := transport.ReadV0Advertisement(cCtx, cRd, transport.ServiceUploadPack, transport.ProtocolV0, object.FormatUnset, longLim)
		doneCh <- rErr
	}()
	time.AfterFunc(15*time.Millisecond, cancelNow)
	select {
	case cErr := <-doneCh:
		if !errors.Is(cErr, context.Canceled) {
			t.Fatalf("expected context.Canceled on blocked ReadV0Advertisement, got %v", cErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("context cancellation hung waiting for 5m IdleTimeout")
	}

	// Zero packet/byte bounds refuse immediately before consuming payload, including MaxPacketLength == 0 when MaxPhasePackets/MaxTotalBytes > 0!
	zeroLim := transport.WireLimits{}
	var frame bytes.Buffer
	frame.Write(mustPktText("version 2"))
	frame.Write(mustPktControl(pktline.KindFlush))
	zRd, err := transport.NewProtocolReader(&frame, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", zeroLim)
	if err != nil {
		t.Fatalf("NewProtocolReader(zero): %v", err)
	}
	_, err = transport.ReadV2Advertisement(ctx, zRd, transport.ServiceUploadPack, object.FormatUnset, zeroLim)
	if !errors.As(err, &perr) || perr.Limit != transport.LimitPhasePackets {
		t.Fatalf("expected LimitPhasePackets on zero WireLimits, got %v", err)
	}

	zeroPktLenLim := transport.WireLimits{
		MaxPacketLength: 0,
		MaxPhasePackets: 10,
		MaxTotalBytes:   100,
		IdleTimeout:     time.Second,
	}
	var frameZeroPkt bytes.Buffer
	frameZeroPkt.Write(mustPktText("version 2"))
	frameZeroPkt.Write(mustPktControl(pktline.KindFlush))
	zpRd, err := transport.NewProtocolReader(&frameZeroPkt, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", zeroPktLenLim)
	if err != nil {
		t.Fatalf("NewProtocolReader(MaxPacketLength=0): %v", err)
	}
	_, err = transport.ReadV2Advertisement(ctx, zpRd, transport.ServiceUploadPack, object.FormatUnset, zeroPktLenLim)
	if !errors.As(err, &perr) || perr.Limit != transport.LimitPacketLength || perr.Bound != 0 {
		t.Fatalf("expected LimitPacketLength (Bound=0) on MaxPacketLength=0 read, got %v", err)
	}
	var outZeroPkt bytes.Buffer
	zpWr, err := transport.NewProtocolWriter(&outZeroPkt, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", zeroPktLenLim)
	if err != nil {
		t.Fatalf("NewProtocolWriter(MaxPacketLength=0): %v", err)
	}
	if zpWr.Err() != nil {
		t.Fatalf("NewProtocolWriter(MaxPacketLength=0) poisoned Err() at construction: %v", zpWr.Err())
	}
	if err := transport.WriteServerVersionLine(ctx, zpWr, transport.ServiceUploadPack, transport.ProtocolV0, zeroPktLenLim); err != nil || zpWr.Err() != nil {
		t.Fatalf("WriteServerVersionLine(v0, MaxPacketLength=0) = %v (wr.Err=%v), want nil", err, zpWr.Err())
	}
	if n, err := zpWr.WriteStream(ctx, bytes.NewReader(nil)); err != nil || n != 0 || zpWr.Err() != nil {
		t.Fatalf("WriteStream(empty, MaxPacketLength=0) = (%d, %v, wr.Err=%v), want (0, nil, nil)", n, err, zpWr.Err())
	}
	err = transport.WriteV2Advertisement(ctx, zpWr, transport.V2Advertisement{Service: transport.ServiceUploadPack, Format: object.SHA1}, zeroPktLenLim)
	if !errors.As(err, &perr) || perr.Limit != transport.LimitPacketLength || perr.Bound != 0 || outZeroPkt.Len() != 0 {
		t.Fatalf("expected LimitPacketLength (Bound=0) with 0 bytes written on MaxPacketLength=0 write, got err=%v len=%d", err, outZeroPkt.Len())
	}
	zpRdPhase, err := transport.NewProtocolReader(bytes.NewReader([]byte("0000")), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "initial", zeroPktLenLim)
	if err != nil {
		t.Fatalf("NewProtocolReader(MaxPacketLength=0 phase check): %v", err)
	}
	zpRdPhase.ResetPhase("updated-phase")
	var pktPer *pktline.ProtocolError
	if _, err := zpRdPhase.ReadPacket(ctx); !errors.As(err, &pktPer) || pktPer.Phase != "updated-phase" || pktPer.Bound != 0 {
		t.Fatalf("ReadPacket(MaxPacketLength=0 after ResetPhase) = %v, want pktline.ProtocolError with Phase=updated-phase", err)
	}

	// Blocked raw WriteV0PackStream unblocks promptly on context cancellation (`REQ-protocol-cancel`).
	rawBlockR, rawBlockW := io.Pipe()
	defer func() { _ = rawBlockR.Close(); _ = rawBlockW.Close() }()
	packCancelCtx, cancelPackWrite := context.WithCancel(ctx)
	var packWriteWG sync.WaitGroup
	var packWriteErr error
	packWriteWG.Add(1)
	go func() {
		defer packWriteWG.Done()
		_, packWriteErr = transport.WriteV0PackStream(packCancelCtx, nil, rawBlockW, bytes.NewReader([]byte("PACK\x00\x00\x00\x02\x00\x00\x00\x00")), pktline.SidebandNone, transport.ProtocolV0, transport.DefaultWireLimits())
	}()
	time.AfterFunc(25*time.Millisecond, cancelPackWrite)
	packWriteWG.Wait()
	if !errors.Is(packWriteErr, context.Canceled) {
		t.Fatalf("WriteV0PackStream(raw cancelled) = %v, want context.Canceled", packWriteErr)
	}

	// Early PackStream.Close() before completion causes subsequent VerifyComplete() and Read() to fail with ErrProtocol on both raw and sideband streams (`REQ-protocol-terminal`).
	rawPS, err := transport.ReadV0PackStream(ctx, nil, bytes.NewReader([]byte("PACK\x00\x00\x00\x02")), pktline.SidebandNone, nil, transport.ProtocolV0, transport.DefaultWireLimits(), nil)
	if err != nil {
		t.Fatalf("ReadV0PackStream(raw): %v", err)
	}
	if err := rawPS.Close(); err != nil {
		t.Fatalf("rawPS.Close: %v", err)
	}
	if err := rawPS.VerifyComplete(); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("rawPS.VerifyComplete after early Close = %v, want ErrProtocol", err)
	}
	if _, err := rawPS.Read(make([]byte, 4)); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("rawPS.Read after early Close = %v, want ErrProtocol", err)
	}

	var sbFrame bytes.Buffer
	sbFrame.Write(mustPktData("\x01PACK"))
	sbFrame.Write(mustPktControl(pktline.KindFlush))
	sbRd, err := transport.NewProtocolReader(&sbFrame, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "pack", transport.DefaultWireLimits())
	if err != nil {
		t.Fatalf("NewProtocolReader(sb): %v", err)
	}
	sbPS, err := transport.ReadV0PackStream(ctx, sbRd, nil, pktline.Sideband64k, nil, transport.ProtocolV0, transport.DefaultWireLimits(), nil)
	if err != nil {
		t.Fatalf("ReadV0PackStream(sb): %v", err)
	}
	if err := sbPS.Close(); err != nil {
		t.Fatalf("sbPS.Close: %v", err)
	}
	if err := sbPS.VerifyComplete(); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("sbPS.VerifyComplete after early Close = %v, want ErrProtocol", err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		rawUrl := "https://alice:secret123@example.com/org/repo.git"
		conv, cErr := transport.NewStreamConversation(
			transport.CarrierMetadata{Carrier: "https", Destination: rawUrl, Service: transport.ServiceUploadPack},
			bytes.NewReader(nil),
			&bytes.Buffer{},
			nil,
		)
		if cErr != nil {
			rt.Fatalf("NewStreamConversation: %v", cErr)
		}
		if gotDest := conv.Metadata().Destination; bytes.Contains([]byte(gotDest), []byte("secret123")) {
			rt.Fatalf("NewStreamConversation leaked URL secret in Metadata().Destination: %q", gotDest)
		}
	})
}

func TestCustomStatelessAndHalfCloseStreamConversations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var bodyClosed, convClosed bool
	advBytes := []byte("000eversion 2\n0000")
	stateless, err := transport.NewStatelessConversation(
		transport.CarrierMetadata{
			Carrier:     "wss",
			Destination: "wss://bob:pw@example.com/repo.git",
			Service:     transport.ServiceUploadPack,
		},
		bytes.NewReader(advBytes),
		func(_ context.Context, req transport.RoundRequest) (io.ReadCloser, error) {
			in, _ := io.ReadAll(req.Body)
			return &testNotifyReadCloser{
				Reader:  bytes.NewReader(append([]byte("ack:"), in...)),
				onClose: func() { bodyClosed = true },
			}, nil
		},
		func() error {
			convClosed = true
			return nil
		},
	)
	if err != nil {
		t.Fatalf("NewStatelessConversation: %v", err)
	}
	if stateless.Kind() != transport.ConversationStateless || bytes.Contains([]byte(stateless.Metadata().Destination), []byte("pw")) {
		t.Fatalf("unexpected stateless metadata/kind: kind=%v meta=%+v", stateless.Kind(), stateless.Metadata())
	}
	rc, err := stateless.Round(ctx, transport.NewBytesRoundRequest("negotiate", []byte("want"), false))
	if err != nil {
		t.Fatalf("stateless.Round: %v", err)
	}
	gotRound, err := io.ReadAll(rc)
	if err != nil || string(gotRound) != "ack:want" {
		t.Fatalf("stateless round body = %q, err=%v", gotRound, err)
	}
	// Closing conversation closes any still-open round body and invokes closeFn.
	if err := stateless.Close(); err != nil {
		t.Fatalf("stateless.Close: %v", err)
	}
	if !bodyClosed || !convClosed {
		t.Fatalf("expected open round body and closeFn to close (body=%v conv=%v)", bodyClosed, convClosed)
	}
	if _, err := stateless.Round(ctx, transport.NewBytesRoundRequest("after-close", nil, false)); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("Round after Close = %v, want ErrCarrierFailure", err)
	}

	// Stream conversation with explicit closeWriteFn and io.WriteCloser fallback.
	var halfClosed bool
	streamConv, err := transport.NewStreamConversationWithHalfClose(
		transport.CarrierMetadata{Carrier: "grpc", Destination: "grpc://example.com/repo", Service: transport.ServiceUploadPack},
		bytes.NewReader(nil),
		&bytes.Buffer{},
		func() error {
			halfClosed = true
			return nil
		},
		nil,
	)
	if err != nil {
		t.Fatalf("NewStreamConversationWithHalfClose: %v", err)
	}
	hc, ok := streamConv.(transport.HalfCloser)
	if !ok {
		t.Fatalf("streamConv does not implement HalfCloser")
	}
	if err := hc.CloseWrite(); err != nil || !halfClosed {
		t.Fatalf("CloseWrite = %v, halfClosed=%v", err, halfClosed)
	}
	_ = streamConv.Close()

	// io.PipeWriter implements io.WriteCloser (not HalfCloser), and NewStreamConversation forwards CloseWrite to WriteCloser.Close!
	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	pipeConv, err := transport.NewStreamConversation(
		transport.CarrierMetadata{Carrier: "pipe", Destination: "pipe://local", Service: transport.ServiceUploadPack},
		bytes.NewReader(nil),
		pw,
		nil,
	)
	if err != nil {
		t.Fatalf("NewStreamConversation(pipe): %v", err)
	}
	if err := pipeConv.(transport.HalfCloser).CloseWrite(); err != nil {
		t.Fatalf("pipeConv.CloseWrite: %v", err)
	}
	if _, rErr := pr.Read(make([]byte, 1)); !errors.Is(rErr, io.EOF) {
		t.Fatalf("expected pipe reader to observe EOF after CloseWrite, got %v", rErr)
	}
	_ = pipeConv.Close()
}

type testNotifyReadCloser struct {
	io.Reader
	onClose func()
}

func (r *testNotifyReadCloser) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	return nil
}
