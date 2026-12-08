package filterproto_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/worktree/filterproto"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestServerOptionsHandlersAndValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-precedence",
		"REQ-content-filter-cancel-request",
	)

	statusCases := []struct {
		s     filterproto.ResponseStatus
		valid bool
		str   string
	}{
		{0, false, "ResponseStatus(0)"},
		{filterproto.StatusSuccess, true, "success"},
		{filterproto.StatusError, true, "error"},
		{filterproto.StatusAbort, true, "abort"},
		{filterproto.StatusDelayed, true, "delayed"},
		{filterproto.ResponseStatus(9), false, "ResponseStatus(9)"},
	}
	for _, tc := range statusCases {
		if tc.s.Valid() != tc.valid || tc.s.String() != tc.str {
			t.Fatalf("ResponseStatus(%d) = (%v, %q), want (%v, %q)", tc.s, tc.s.Valid(), tc.s.String(), tc.valid, tc.str)
		}
	}

	defOpts := filterproto.DefaultServerOptions()
	if defOpts.Capabilities != (filterproto.CapClean|filterproto.CapSmudge) || defOpts.Format != object.FormatUnset {
		t.Fatalf("DefaultServerOptions = %+v", defOpts)
	}

	var nilHandler filterproto.HandlerFunc
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := nilHandler.HandleFilter(canceledCtx, filterproto.ServerRequest{}, strings.NewReader("")); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("nil HandlerFunc.HandleFilter = %v, want ErrInvalidOptions", err)
	}

	if _, err := filterproto.NewDelayHandler(nil, func(context.Context) ([]string, filterproto.ResponseStatus, error) {
		return nil, filterproto.StatusSuccess, nil
	}); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("NewDelayHandler(nil filterFn) = %v, want ErrInvalidOptions", err)
	}
	if _, err := filterproto.NewDelayHandler(func(context.Context, filterproto.ServerRequest, io.Reader) (filterproto.Response, error) {
		return filterproto.Response{}, nil
	}, nil); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("NewDelayHandler(nil listFn) = %v, want ErrInvalidOptions", err)
	}

	noopHandler := filterproto.HandlerFunc(func(_ context.Context, _ filterproto.ServerRequest, _ io.Reader) (filterproto.Response, error) {
		return filterproto.Response{Status: filterproto.StatusSuccess}, nil
	})
	buf := &bytes.Buffer{}
	if err := filterproto.Serve(canceledCtx, nil, buf, noopHandler, defOpts); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("Serve(nil r) = %v, want ErrInvalidOptions", err)
	}
	if err := filterproto.Serve(canceledCtx, strings.NewReader(""), nil, noopHandler, defOpts); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("Serve(nil w) = %v, want ErrInvalidOptions", err)
	}
	if err := filterproto.Serve(canceledCtx, strings.NewReader(""), buf, nil, defOpts); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("Serve(nil handler) = %v, want ErrInvalidOptions", err)
	}
	if err := filterproto.Serve(canceledCtx, strings.NewReader(""), buf, nilHandler, defOpts); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("Serve(typed-nil HandlerFunc) = %v, want ErrInvalidOptions", err)
	}
	if err := filterproto.Serve(canceledCtx, strings.NewReader(""), buf, noopHandler, filterproto.ServerOptions{
		Capabilities: filterproto.AllCapabilities,
	}); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("Serve(CapDelay without DelayHandler) = %v, want ErrInvalidOptions", err)
	}
	if err := filterproto.Serve(canceledCtx, strings.NewReader(""), buf, noopHandler, filterproto.ServerOptions{
		Capabilities: filterproto.CapClean,
		Format:       object.Format(77),
	}); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("Serve(bad Format) = %v, want ErrInvalidOptions", err)
	}
	if err := filterproto.Serve(canceledCtx, strings.NewReader(""), buf, noopHandler, defOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve(canceledCtx) = %v, want context.Canceled", err)
	}
}

func TestServeProtocolRequestsErrorsAndGracefulEOF(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-process-packets",
		"REQ-content-filter-process-handshake",
		"REQ-content-filter-process-request",
		"REQ-content-filter-process-response",
		"REQ-content-filter-process-status",
		"REQ-content-filter-delay",
		"REQ-content-filter-delay-list",
	)

	ctx := context.Background()

	// Handler that does NOT read content when returning StatusError, plus
	// streaming content error turning into final status=error!
	handler, err := filterproto.NewDelayHandler(
		func(_ context.Context, req filterproto.ServerRequest, content io.Reader) (filterproto.Response, error) {
			if req.Pathname == "early-err.txt" {
				// Return immediately without reading content; Serve must drain request body before replying!
				return filterproto.Response{Status: filterproto.StatusError}, nil
			}
			if req.Pathname == "stream-fail.txt" {
				_, _ = io.ReadAll(content)
				return filterproto.Response{
					Status:  filterproto.StatusSuccess,
					Content: &failingReader{prefix: []byte("half"), err: errors.New("disk read error")},
				}, nil
			}
			data, rErr := io.ReadAll(content)
			if rErr != nil {
				return filterproto.Response{}, rErr
			}
			return filterproto.Response{
				Status:  filterproto.StatusSuccess,
				Content: bytes.NewReader(bytes.ToUpper(data)),
			}, nil
		},
		func(_ context.Context) ([]string, filterproto.ResponseStatus, error) {
			return nil, filterproto.StatusSuccess, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	cPipe, sPipe := pktline.NewMemoryPipe()
	var srvWG sync.WaitGroup
	var serveErr error
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		serveErr = filterproto.Serve(ctx, sPipe, sPipe, handler, filterproto.ServerOptions{
			Capabilities: filterproto.AllCapabilities,
		})
		_ = sPipe.Close()
	}()

	cli, err := filterproto.NewClientConn(
		filterproto.NewStreamConn(cPipe, cPipe, cPipe.Close),
		filterproto.DefaultClientOptions(),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. early-err.txt drains large request body cleanly so subsequent requests stay framed!
	if _, err := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "early-err.txt",
	}, strings.NewReader(strings.Repeat("payload-", 10000))); !errors.Is(err, filterproto.ErrFilterFailed) {
		t.Fatalf("early-err.txt = %v, want ErrFilterFailed", err)
	}

	// 2. stream-fail.txt emits partial content followed by final status=error!
	rcFail, err := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "stream-fail.txt",
	}, strings.NewReader("in"))
	if err != nil {
		t.Fatal(err)
	}
	partial, rErr := io.ReadAll(rcFail)
	_ = rcFail.Close()
	if string(partial) != "half" || !errors.Is(rErr, filterproto.ErrFilterFailed) {
		t.Fatalf("stream-fail.txt = (%q, %v), want (\"half\", ErrFilterFailed)", partial, rErr)
	}

	// 3. Subsequent normal request still works and closing client ends Serve with nil!
	rcOK, err := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "good.txt",
	}, strings.NewReader("hello world"))
	if err != nil {
		t.Fatal(err)
	}
	gotOK, err := io.ReadAll(rcOK)
	_ = rcOK.Close()
	if err != nil || string(gotOK) != "HELLO WORLD" {
		t.Fatalf("good.txt = (%q, %v)", gotOK, err)
	}

	if err := cli.Close(); err != nil {
		t.Fatal(err)
	}
	srvWG.Wait()
	if serveErr != nil {
		t.Fatalf("Serve graceful EOF returned %v, want nil", serveErr)
	}

	// Protocol violations sent to Serve must return FailureProtocol.
	badClientStreams := []struct {
		name  string
		lines []string
	}{
		{
			name:  "unknown-command",
			lines: []string{"git-filter-client", "version=2", "0000", "capability=clean", "0000", "command=bogus", "0000"},
		},
		{
			name:  "missing-pathname",
			lines: []string{"git-filter-client", "version=2", "0000", "capability=clean", "0000", "command=clean", "0000", "0000"},
		},
		{
			name:  "bad-blob-hex",
			lines: []string{"git-filter-client", "version=2", "0000", "capability=smudge", "0000", "command=smudge", "pathname=a.txt", "blob=not-a-hex-id", "0000", "0000"},
		},
		{
			name:  "can-delay-without-cap",
			lines: []string{"git-filter-client", "version=2", "0000", "capability=smudge", "0000", "command=smudge", "pathname=a.txt", "can-delay=1", "0000", "0000"},
		},
		{
			name:  "empty-ref",
			lines: []string{"git-filter-client", "version=2", "0000", "capability=smudge", "0000", "command=smudge", "pathname=a.txt", "ref=", "0000", "0000"},
		},
		{
			name:  "cr-in-ref",
			lines: []string{"git-filter-client", "version=2", "0000", "capability=smudge", "0000", "command=smudge", "pathname=a.txt", "ref=refs/heads/bad\rref", "0000", "0000"},
		},
	}
	for _, tc := range badClientStreams {
		inBytes := buildTextPackets(t, tc.lines...)
		sErr := filterproto.Serve(
			ctx,
			bytes.NewReader(inBytes),
			&bytes.Buffer{},
			filterproto.HandlerFunc(func(_ context.Context, _ filterproto.ServerRequest, _ io.Reader) (filterproto.Response, error) {
				return filterproto.Response{Status: filterproto.StatusSuccess}, nil
			}),
			filterproto.DefaultServerOptions(),
		)
		var ferr *filterproto.FilterError
		if !errors.As(sErr, &ferr) || ferr.Reason != filterproto.FailureProtocol {
			t.Fatalf("%s: Serve err = %v, want FailureProtocol", tc.name, sErr)
		}
	}
}

func TestServeClosesResponseContentAndValidatesHeadersAndListPaths(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-process-request",
		"REQ-content-filter-process-response",
		"REQ-content-filter-delay-list",
	)

	ctx := context.Background()

	// 1. Serve closes Response.Content (when io.Closer) across StatusSuccess,
	// StatusError, StatusAbort, StatusDelayed, and hErr != nil!
	rcSuccess := newTrackingReadCloser([]byte("ok"))
	rcError := newTrackingReadCloser([]byte("ignored-err"))
	rcDelayed := newTrackingReadCloser([]byte("ignored-delayed"))
	rcAbort := newTrackingReadCloser([]byte("ignored-abort"))
	rcHandlerErr := newTrackingReadCloser([]byte("ignored-herr"))
	handlerBoom := errors.New("handler boom")

	closeHandler, err := filterproto.NewDelayHandler(
		func(_ context.Context, req filterproto.ServerRequest, content io.Reader) (filterproto.Response, error) {
			_, _ = io.ReadAll(content)
			switch req.Pathname {
			case "success.txt":
				return filterproto.Response{Status: filterproto.StatusSuccess, Content: rcSuccess}, nil
			case "status-err.txt":
				return filterproto.Response{Status: filterproto.StatusError, Content: rcError}, nil
			case "delayed.txt":
				return filterproto.Response{Status: filterproto.StatusDelayed, Content: rcDelayed}, nil
			case "abort.txt":
				return filterproto.Response{Status: filterproto.StatusAbort, Content: rcAbort}, nil
			case "handler-err.txt":
				return filterproto.Response{Status: filterproto.StatusSuccess, Content: rcHandlerErr}, handlerBoom
			default:
				return filterproto.Response{Status: filterproto.StatusSuccess}, nil
			}
		},
		func(_ context.Context) ([]string, filterproto.ResponseStatus, error) {
			return nil, filterproto.StatusSuccess, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	cPipe, sPipe := pktline.NewMemoryPipe()
	var srvWG sync.WaitGroup
	var serveErr error
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		serveErr = filterproto.Serve(ctx, sPipe, sPipe, closeHandler, filterproto.ServerOptions{
			Capabilities: filterproto.AllCapabilities,
		})
		_ = sPipe.Close()
	}()

	cli, err := filterproto.NewClientConn(
		filterproto.NewStreamConn(cPipe, cPipe, cPipe.Close),
		filterproto.DefaultClientOptions(),
	)
	if err != nil {
		t.Fatal(err)
	}

	stOK, err := cli.Convert(ctx, filterproto.Request{Direction: filterproto.DirectionClean, Pathname: "success.txt"}, strings.NewReader("in"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(stOK); err != nil {
		t.Fatal(err)
	}
	_ = stOK.Close()

	_, _ = cli.Convert(ctx, filterproto.Request{Direction: filterproto.DirectionClean, Pathname: "status-err.txt"}, strings.NewReader("in"))

	stDel, delayed, err := cli.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "delayed.txt", CanDelay: true}, strings.NewReader("in"))
	if err != nil || !delayed {
		t.Fatalf("Start(delayed.txt) = (%v, %v)", delayed, err)
	}
	_ = stDel.Close()

	_, _ = cli.Convert(ctx, filterproto.Request{Direction: filterproto.DirectionClean, Pathname: "abort.txt"}, strings.NewReader("in"))
	// Smudge remains active after clean abort; trigger handlerBoom on smudge!
	_, _ = cli.Convert(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "handler-err.txt"}, strings.NewReader("in"))
	_ = cli.Close()
	srvWG.Wait()

	if !errors.Is(serveErr, handlerBoom) {
		t.Fatalf("Serve err = %v, want handlerBoom", serveErr)
	}
	for name, trc := range map[string]*trackingReadCloser{
		"StatusSuccess": rcSuccess,
		"StatusError":   rcError,
		"StatusDelayed": rcDelayed,
		"StatusAbort":   rcAbort,
		"hErr != nil":   rcHandlerErr,
	} {
		if got := trc.closed.Load(); got != 1 {
			t.Fatalf("%s Response.Content Close() count = %d, want 1", name, got)
		}
	}

	// 2. Inbound header packets with NUL or embedded LF fail with FailureProtocol.
	handshakePrefix := buildTextPackets(t,
		"git-filter-client",
		"version=2",
		"0000",
		"capability=clean",
		"capability=smudge",
		"capability=delay",
		"0000",
	)
	for _, tc := range []struct {
		name string
		tail func() []byte
	}{
		{
			name: "nul-in-command",
			tail: func() []byte {
				b, _ := pktline.AppendTextPacket(nil, "command=clean\x00extra")
				return b
			},
		},
		{
			name: "embedded-lf-in-command",
			tail: func() []byte {
				b, _ := pktline.AppendTextPacket(nil, "command=clean\nextra")
				return b
			},
		},
		{
			name: "nul-in-pathname",
			tail: func() []byte {
				var b []byte
				b, _ = pktline.AppendTextPacket(b, "command=clean")
				b, _ = pktline.AppendTextPacket(b, "pathname=a\x00b.txt")
				b, _ = pktline.AppendControlPacket(b, pktline.KindFlush)
				return b
			},
		},
		{
			name: "embedded-lf-in-extra-header",
			tail: func() []byte {
				var b []byte
				b, _ = pktline.AppendTextPacket(b, "command=clean")
				b, _ = pktline.AppendTextPacket(b, "pathname=a.txt")
				b, _ = pktline.AppendTextPacket(b, "custom=line1\nline2")
				b, _ = pktline.AppendControlPacket(b, pktline.KindFlush)
				return b
			},
		},
		{
			name: "nul-in-list-available-extra-header",
			tail: func() []byte {
				var b []byte
				b, _ = pktline.AppendTextPacket(b, "command=list_available_blobs")
				b, _ = pktline.AppendTextPacket(b, "extra=bad\x00val")
				b, _ = pktline.AppendControlPacket(b, pktline.KindFlush)
				return b
			},
		},
	} {
		rawIn := append(slices.Clone(handshakePrefix), tc.tail()...)
		sErr := filterproto.Serve(ctx, bytes.NewReader(rawIn), &bytes.Buffer{}, closeHandler, filterproto.ServerOptions{
			Capabilities: filterproto.AllCapabilities,
		})
		var ferr *filterproto.FilterError
		if !errors.As(sErr, &ferr) || ferr.Reason != filterproto.FailureProtocol {
			t.Fatalf("%s: Serve err = %v, want FailureProtocol", tc.name, sErr)
		}
	}

	// 3. ListAvailableBlobs validates ALL returned paths upfront before emitting any pathname= packet!
	listReqWire := append(slices.Clone(handshakePrefix), buildTextPackets(t, "command=list_available_blobs", "0000")...)
	for _, badList := range [][]string{
		{"valid-first.bin", "bad\nsecond.bin"},
		{"valid-first.bin", strings.Repeat("p", pktline.MaxPayloadLength)},
	} {
		var outBuf bytes.Buffer
		dh, err := filterproto.NewDelayHandler(
			func(_ context.Context, _ filterproto.ServerRequest, _ io.Reader) (filterproto.Response, error) {
				return filterproto.Response{}, nil
			},
			func(_ context.Context) ([]string, filterproto.ResponseStatus, error) {
				return badList, filterproto.StatusSuccess, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		lErr := filterproto.Serve(ctx, bytes.NewReader(listReqWire), &outBuf, dh, filterproto.ServerOptions{
			Capabilities: filterproto.AllCapabilities,
		})
		if !errors.Is(lErr, filterproto.ErrInvalidOptions) {
			t.Fatalf("Serve(badList) = %v, want ErrInvalidOptions", lErr)
		}
		if strings.Contains(outBuf.String(), "pathname=") {
			t.Fatalf("Serve emitted partial pathname= packet before upfront validation failed: %q", outBuf.String())
		}
	}
}

func TestServeRoundTripRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		numReqs := rapid.IntRange(1, 8).Draw(rt, "numReqs")
		ctx := context.Background()
		cPipe, sPipe := pktline.NewMemoryPipe()

		var srvWG sync.WaitGroup
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			_ = filterproto.Serve(ctx, sPipe, sPipe, filterproto.HandlerFunc(func(_ context.Context, req filterproto.ServerRequest, content io.Reader) (filterproto.Response, error) {
				body, err := io.ReadAll(content)
				if err != nil {
					return filterproto.Response{}, err
				}
				if strings.HasSuffix(req.Pathname, ".err") {
					return filterproto.Response{Status: filterproto.StatusError}, nil
				}
				out := slices.Clone(body)
				slices.Reverse(out)
				return filterproto.Response{
					Status:  filterproto.StatusSuccess,
					Content: bytes.NewReader(out),
				}, nil
			}), filterproto.DefaultServerOptions())
			_ = sPipe.Close()
		}()

		cli, err := filterproto.NewClientConn(
			filterproto.NewStreamConn(cPipe, cPipe, cPipe.Close),
			filterproto.DefaultClientOptions(),
		)
		if err != nil {
			rt.Fatal(err)
		}

		for i := range numReqs {
			dir := filterproto.DirectionClean
			if rapid.Bool().Draw(rt, "isSmudge") {
				dir = filterproto.DirectionSmudge
			}
			wantErr := rapid.Bool().Draw(rt, "wantErr")
			path := "item.dat"
			if wantErr {
				path = "item.err"
			}
			payload := rapid.SliceOfN(rapid.Byte(), 0, 1024).Draw(rt, "payload")
			rc, cErr := cli.Convert(ctx, filterproto.Request{
				Direction: dir,
				Pathname:  path,
			}, bytes.NewReader(payload))
			if wantErr {
				if !errors.Is(cErr, filterproto.ErrFilterFailed) {
					rt.Fatalf("step %d: expected ErrFilterFailed, got %v", i, cErr)
				}
				continue
			}
			if cErr != nil {
				rt.Fatalf("step %d: Convert failed: %v", i, cErr)
			}
			got, rErr := io.ReadAll(rc)
			_ = rc.Close()
			if rErr != nil {
				rt.Fatalf("step %d: ReadAll failed: %v", i, rErr)
			}
			want := slices.Clone(payload)
			slices.Reverse(want)
			if !bytes.Equal(got, want) {
				rt.Fatalf("step %d: reversed payload mismatch", i)
			}
		}

		_ = cli.Close()
		srvWG.Wait()
	})
}
