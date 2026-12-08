package filterproto_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree/filterproto"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestClientOptionsConstructorsAndValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-precedence",
		"REQ-content-filter-cancel-request",
	)

	var zeroOpts filterproto.ClientOptions
	if zeroOpts.Capabilities != 0 || zeroOpts.Driver != "" {
		t.Fatalf("zero ClientOptions = %+v", zeroOpts)
	}
	defOpts := filterproto.DefaultClientOptions()
	if defOpts.Capabilities != filterproto.AllCapabilities {
		t.Fatalf("DefaultClientOptions() = %+v", defOpts)
	}

	var nilDialer filterproto.DialerFunc
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := nilDialer.DialFilter(canceledCtx); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("nil DialerFunc.DialFilter = %v, want ErrInvalidOptions", err)
	}

	if _, err := filterproto.NewClient(nil, defOpts); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("NewClient(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := filterproto.NewClient(nilDialer, defOpts); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("NewClient(typed-nil DialerFunc) = %v, want ErrInvalidOptions", err)
	}
	validDialer := filterproto.DialerFunc(func(_ context.Context) (filterproto.Conn, error) {
		return nil, errors.New("unreachable")
	})
	if _, err := filterproto.NewClient(validDialer, filterproto.ClientOptions{Capabilities: filterproto.Capability(0x20)}); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("NewClient(invalid caps) = %v, want ErrInvalidOptions", err)
	}
	if _, err := filterproto.NewClientConn(nil, defOpts); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("NewClientConn(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := filterproto.NewClientConn(filterproto.NewStreamConn(nil, &bytes.Buffer{}, nil), defOpts); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("NewClientConn(nil Reader) = %v, want ErrInvalidOptions", err)
	}

	cli, err := filterproto.NewClient(validDialer, defOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()

	badRequests := []struct {
		name string
		req  filterproto.Request
		src  io.Reader
	}{
		{"invalid-dir", filterproto.Request{Direction: 0, Pathname: "a.txt"}, strings.NewReader("x")},
		{"empty-path", filterproto.Request{Direction: filterproto.DirectionClean, Pathname: ""}, strings.NewReader("x")},
		{"lf-in-path", filterproto.Request{Direction: filterproto.DirectionClean, Pathname: "a\nb"}, strings.NewReader("x")},
		{"nul-in-path", filterproto.Request{Direction: filterproto.DirectionClean, Pathname: "a\x00b"}, strings.NewReader("x")},
		{"oversized-path", filterproto.Request{Direction: filterproto.DirectionClean, Pathname: strings.Repeat("a", pktline.MaxPayloadLength)}, strings.NewReader("x")},
		{"lf-in-ref", filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "a.txt", Metadata: filterproto.CheckoutMetadata{Ref: reference.RawName("refs/heads/a\nb")}}, strings.NewReader("x")},
		{"cr-in-ref", filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "a.txt", Metadata: filterproto.CheckoutMetadata{Ref: reference.RawName("refs/heads/a\rb")}}, strings.NewReader("x")},
		{"nul-in-ref", filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "a.txt", Metadata: filterproto.CheckoutMetadata{Ref: reference.RawName("refs/heads/a\x00b")}}, strings.NewReader("x")},
		{"oversized-ref", filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "a.txt", Metadata: filterproto.CheckoutMetadata{Ref: reference.RawName("refs/heads/" + strings.Repeat("r", pktline.MaxPayloadLength))}}, strings.NewReader("x")},
		{"nil-src", filterproto.Request{Direction: filterproto.DirectionClean, Pathname: "a.txt"}, nil},
	}
	for _, tc := range badRequests {
		if _, _, rErr := cli.Start(canceledCtx, tc.req, tc.src); !errors.Is(rErr, filterproto.ErrInvalidOptions) {
			t.Fatalf("%s: Start(canceledCtx) = %v, want ErrInvalidOptions ahead of cancellation", tc.name, rErr)
		}
	}

	// Valid request with already-cancelled context returns context.Canceled without dialing.
	if _, err := cli.Convert(canceledCtx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "a.txt",
	}, strings.NewReader("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Convert(canceledCtx) = %v, want context.Canceled", err)
	}
}

func TestClientImmediateCleanSmudgeMetadataBinaryAndSourceError(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-process-packets",
		"REQ-content-filter-process-handshake",
		"REQ-content-filter-process-request",
		"REQ-content-filter-process-response",
		"REQ-content-filter-chunk-independent",
		"REQ-content-filter-source-error",
	)

	ctx := context.Background()
	srv := newScriptedDelayServer(0x5a)

	connCh := make(chan *pktline.MemoryPipe, 4)
	var srvWG sync.WaitGroup
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		for srvEnd := range connCh {
			_ = filterproto.Serve(ctx, srvEnd, srvEnd, srv, filterproto.ServerOptions{
				Capabilities: filterproto.AllCapabilities,
			})
			_ = srvEnd.Close()
		}
	}()

	var dialCount atomic.Int32
	cli, err := filterproto.NewClient(filterproto.DialerFunc(func(_ context.Context) (filterproto.Conn, error) {
		dialCount.Add(1)
		cEnd, sEnd := pktline.NewMemoryPipe()
		connCh <- sEnd
		return filterproto.NewStreamConn(cEnd, cEnd, cEnd.Close), nil
	}), filterproto.ClientOptions{
		Driver:       "xor",
		Capabilities: filterproto.AllCapabilities,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cli.Close()
		close(connCh)
		srvWG.Wait()
	}()

	caps, err := cli.Capabilities(ctx)
	if err != nil || caps != filterproto.AllCapabilities {
		t.Fatalf("Capabilities = (%v, %v), want AllCapabilities", caps, err)
	}

	// 1. Multi-packet (>65516 bytes) binary payload with NUL, CR, LF, and "0000" text.
	largeBin := make([]byte, 2*pktline.MaxPayloadLength+321)
	for i := range largeBin {
		largeBin[i] = byte((i*37 + 11) & 0xff)
	}
	copy(largeBin[100:], []byte("0000\x00\r\n00010002"))

	treeID, err := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	blobID, err := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	if err != nil {
		t.Fatal(err)
	}

	mainRef := reference.MustNewName("refs/heads/main")
	rc, err := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "dir/sub=eq/data.bin",
		Metadata: filterproto.CheckoutMetadata{
			Ref:     mainRef,
			Treeish: treeID,
			Blob:    blobID,
		},
	}, &smallChunkReader{data: largeBin, chunk: 4099})
	if err != nil {
		t.Fatalf("Convert(largeBin): %v", err)
	}
	gotLarge, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll(largeBin): %v", err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotLarge, transformXOR(largeBin, 0x5a)) {
		t.Fatal("large binary multi-packet smudge output mismatch")
	}

	// 2. Empty content succeeds with empty output on the same connection.
	rcEmpty, err := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "empty.dat",
	}, bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("Convert(empty): %v", err)
	}
	gotEmpty, err := io.ReadAll(rcEmpty)
	if err != nil || len(gotEmpty) != 0 {
		t.Fatalf("ReadAll(empty) = (%d bytes, %v), want (0, nil)", len(gotEmpty), err)
	}
	_ = rcEmpty.Close()

	if dialCount.Load() != 1 {
		t.Fatalf("dialCount = %d, want 1", dialCount.Load())
	}

	calls := srv.recordedCalls()
	if len(calls) != 2 {
		t.Fatalf("recorded server calls = %d, want 2", len(calls))
	}
	if calls[0].req.Pathname != "dir/sub=eq/data.bin" ||
		calls[0].req.Metadata.Ref != mainRef ||
		calls[0].req.Metadata.Treeish != treeID ||
		calls[0].req.Metadata.Blob != blobID ||
		calls[0].req.CanDelay {
		t.Fatalf("unexpected recorded ServerRequest[0]: %+v", calls[0].req)
	}
	if calls[1].req.Pathname != "empty.dat" ||
		!calls[1].req.Metadata.Ref.IsZero() ||
		calls[1].req.Metadata.Treeish.IsSet() ||
		calls[1].req.Metadata.Blob.IsSet() {
		t.Fatalf("unexpected recorded ServerRequest[1]: %+v", calls[1].req)
	}

	// 3. Input source stream error preserves caller error kind verbatim and discards half-written connection.
	sentinelInErr := errors.New("caller source read error")
	_, inErr := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "broken-input.txt",
	}, &failingReader{prefix: []byte("partial"), err: sentinelInErr})
	if !errors.Is(inErr, sentinelInErr) || errors.Is(inErr, filterproto.ErrFilterFailed) {
		t.Fatalf("Convert(failing source) = %v, want exact caller error without ErrFilterFailed wrap", inErr)
	}

	// Next call cleanly redials connection #2.
	rcAfter, err := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "recovered.txt",
	}, strings.NewReader("hello"))
	if err != nil {
		t.Fatalf("Convert after broken input: %v", err)
	}
	gotAfter, err := io.ReadAll(rcAfter)
	_ = rcAfter.Close()
	if err != nil || !bytes.Equal(gotAfter, transformXOR([]byte("hello"), 0x5a)) {
		t.Fatalf("post-recovery output = (%q, %v)", gotAfter, err)
	}
	if dialCount.Load() != 2 {
		t.Fatalf("dialCount after source-error recovery = %d, want 2", dialCount.Load())
	}
}

func TestClientStatusErrorAbortCapabilityBrokenAndEarlyClose(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-complete",
		"REQ-content-filter-failed-stream",
		"REQ-content-filter-release",
		"REQ-content-filter-process-status",
		"REQ-content-filter-process-broken",
		"REQ-content-filter-process-capability",
	)

	ctx := context.Background()
	srv := newScriptedDelayServer(0x11)
	srv.pathStatus["init-err.txt"] = filterproto.StatusError
	srv.pathFinal["final-err.txt"] = filterproto.StatusError
	srv.pathStatus["abort-clean.txt"] = filterproto.StatusAbort

	connCh := make(chan *pktline.MemoryPipe, 8)
	var crashNext atomic.Bool
	var srvWG sync.WaitGroup
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		for srvEnd := range connCh {
			if crashNext.Swap(false) {
				// Perform handshake, read start of request, then abruptly close pipe mid-exchange!
				r := pktline.NewReader(srvEnd)
				w := pktline.NewWriter(srvEnd)
				if _, hErr := filterproto.HandshakeServer(ctx, r, w, filterproto.CapClean|filterproto.CapSmudge); hErr == nil {
					_, _ = r.ReadPacket(ctx)
				}
				_ = srvEnd.Close()
				continue
			}
			_ = filterproto.Serve(ctx, srvEnd, srvEnd, srv, filterproto.ServerOptions{
				Capabilities: filterproto.CapClean | filterproto.CapSmudge,
			})
			_ = srvEnd.Close()
		}
	}()

	var dialCount atomic.Int32
	cli, err := filterproto.NewClient(filterproto.DialerFunc(func(_ context.Context) (filterproto.Conn, error) {
		dialCount.Add(1)
		cEnd, sEnd := pktline.NewMemoryPipe()
		connCh <- sEnd
		return filterproto.NewStreamConn(cEnd, cEnd, cEnd.Close), nil
	}), filterproto.ClientOptions{
		Driver:       "xor",
		Capabilities: filterproto.AllCapabilities,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cli.Close()
		close(connCh)
		srvWG.Wait()
	}()

	// 1. Initial status=error fails invocation and leaves connection alive.
	_, err = cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "init-err.txt",
	}, strings.NewReader("payload"))
	var ferr *filterproto.FilterError
	if !errors.As(err, &ferr) || ferr.Reason != filterproto.FailureStatusError || ferr.Status != "error" {
		t.Fatalf("init-err = %v, want FailureStatusError", err)
	}
	if dialCount.Load() != 1 {
		t.Fatalf("dialCount = %d, want 1", dialCount.Load())
	}

	// 2. Final status=error after partial content fails stream Read (never io.EOF) and keeps connection alive.
	rcFinalErr, err := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "final-err.txt",
	}, strings.NewReader("partial-content"))
	if err != nil {
		t.Fatalf("Convert(final-err.txt) initial status should succeed, got %v", err)
	}
	partialBytes, rErr := io.ReadAll(rcFinalErr)
	_ = rcFinalErr.Close()
	if !errors.As(rErr, &ferr) || ferr.Reason != filterproto.FailureStatusError || len(partialBytes) == 0 {
		t.Fatalf("ReadAll(final-err.txt) = (%d bytes, %v), want partial bytes + FailureStatusError", len(partialBytes), rErr)
	}
	if dialCount.Load() != 1 {
		t.Fatalf("dialCount after final status=error = %d, want 1", dialCount.Load())
	}

	// 3. status=abort on clean disables CapClean on connection #1 without restarting; smudge still works!
	_, err = cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "abort-clean.txt",
	}, strings.NewReader("abc"))
	if !errors.As(err, &ferr) || ferr.Reason != filterproto.FailureStatusAbort {
		t.Fatalf("abort-clean = %v, want FailureStatusAbort", err)
	}
	_, err = cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "later-clean.txt",
	}, strings.NewReader("abc"))
	var absentErr *filterproto.DirectionAbsentError
	if !errors.As(err, &absentErr) || !absentErr.Aborted || absentErr.Direction != filterproto.DirectionClean {
		t.Fatalf("later-clean after abort = %v, want *DirectionAbsentError{Aborted:true}", err)
	}
	// Smudge still succeeds on connection #1 without restarting!
	rcSmudge, err := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "still-works.txt",
	}, strings.NewReader("ok"))
	if err != nil {
		t.Fatalf("smudge after clean abort failed: %v", err)
	}
	gotSmudge, err := io.ReadAll(rcSmudge)
	_ = rcSmudge.Close()
	if err != nil || !bytes.Equal(gotSmudge, transformXOR([]byte("ok"), 0x11)) {
		t.Fatalf("smudge output = (%q, %v)", gotSmudge, err)
	}
	if dialCount.Load() != 1 {
		t.Fatalf("dialCount after clean abort + smudge = %d, want 1", dialCount.Load())
	}

	// 4. Early Close() before reading content/final-status discards connection #1,
	// so the next call dials connection #2 (where clean is negotiated afresh!).
	rcEarly, err := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "early-close.txt",
	}, strings.NewReader(strings.Repeat("z", 4096)))
	if err != nil {
		t.Fatal(err)
	}
	var oneByte [1]byte
	if _, err := rcEarly.Read(oneByte[:]); err != nil {
		t.Fatalf("Read(1 byte): %v", err)
	}
	if err := rcEarly.Close(); err != nil {
		t.Fatalf("early Close: %v", err)
	}

	// Next call triggers connection #2 (and crashNext causes connection #2 to break mid-request!).
	crashNext.Store(true)
	_, err = cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "crash.txt",
	}, strings.NewReader("boom"))
	if !errors.As(err, &ferr) || ferr.Reason != filterproto.FailureProcessBroken {
		t.Fatalf("crash.txt = %v, want FailureProcessBroken", err)
	}
	if dialCount.Load() != 2 {
		t.Fatalf("dialCount after early-close + crash = %d, want 2", dialCount.Load())
	}

	// Subsequent call dials connection #3 and succeeds!
	rcFresh, err := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "fresh.txt",
	}, strings.NewReader("fresh"))
	if err != nil {
		t.Fatalf("Convert on fresh connection #3: %v", err)
	}
	gotFresh, err := io.ReadAll(rcFresh)
	_ = rcFresh.Close()
	if err != nil || !bytes.Equal(gotFresh, transformXOR([]byte("fresh"), 0x11)) {
		t.Fatalf("fresh output = (%q, %v)", gotFresh, err)
	}
	if dialCount.Load() != 3 {
		t.Fatalf("dialCount = %d, want 3", dialCount.Load())
	}

	// 5. Unnegotiated direction capability returns DirectionAbsentError{Aborted:false}.
	cSingle, sSingle := pktline.NewMemoryPipe()
	var singleWG sync.WaitGroup
	singleWG.Add(1)
	go func() {
		defer singleWG.Done()
		_ = filterproto.Serve(ctx, sSingle, sSingle, srv, filterproto.ServerOptions{
			Capabilities: filterproto.CapClean,
		})
		_ = sSingle.Close()
	}()
	singleCli, err := filterproto.NewClientConn(
		filterproto.NewStreamConn(cSingle, cSingle, cSingle.Close),
		filterproto.DefaultClientOptions(),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = singleCli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "no-smudge.txt",
	}, strings.NewReader("abc"))
	if !errors.As(err, &absentErr) || absentErr.Aborted || absentErr.Direction != filterproto.DirectionSmudge {
		t.Fatalf("unnegotiated smudge = %v, want *DirectionAbsentError{Aborted:false}", err)
	}
	_ = singleCli.Close()
	singleWG.Wait()
}

func TestClientDelayedConcurrentRoutingDuplicateUnexpectedAndFinish(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-delay",
		"REQ-content-filter-delay-concurrent",
		"REQ-content-filter-delay-routing",
		"REQ-content-filter-delay-unexpected",
		"REQ-content-filter-delay-duplicate",
		"REQ-content-filter-delay-finish",
		"REQ-content-filter-delay-list",
		"REQ-content-filter-process-status",
	)

	ctx := context.Background()

	// Subcase 1: Concurrent delayed submissions + interleaved immediate clean +
	// duplicate pending rejection + out-of-order batch routing + preserved checkout metadata.
	t.Run("concurrent-routing-and-duplicate", func(t *testing.T) {
		srv := newScriptedDelayServer(0x33)
		srv.rules["a.bin"] = delayedRule{pollsBeforeReady: 2}
		srv.rules["b.bin"] = delayedRule{pollsBeforeReady: 1}
		srv.rules["c.bin"] = delayedRule{pollsBeforeReady: 1}

		cPipe, sPipe := pktline.NewMemoryPipe()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = filterproto.Serve(ctx, sPipe, sPipe, srv, filterproto.ServerOptions{
				Capabilities: filterproto.AllCapabilities,
			})
			_ = sPipe.Close()
		}()

		cli, err := filterproto.NewClientConn(
			filterproto.NewStreamConn(cPipe, cPipe, cPipe.Close),
			filterproto.ClientOptions{Driver: "delay-drv", Capabilities: filterproto.AllCapabilities},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = cli.Close()
			wg.Wait()
		}()

		blobA, _ := object.ParseID(object.SHA1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		blobB, _ := object.ParseID(object.SHA1, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
		blobC, _ := object.ParseID(object.SHA1, "cccccccccccccccccccccccccccccccccccccccc")

		mainRef := reference.MustNewName("refs/heads/main")
		sA, delayedA, err := cli.Start(ctx, filterproto.Request{
			Direction: filterproto.DirectionSmudge,
			Pathname:  "a.bin",
			Metadata:  filterproto.CheckoutMetadata{Ref: mainRef, Blob: blobA},
			CanDelay:  true,
		}, strings.NewReader("payload-A"))
		if err != nil || !delayedA {
			t.Fatalf("Start(a.bin) = (delayed=%v, err=%v)", delayedA, err)
		}

		sB, delayedB, err := cli.Start(ctx, filterproto.Request{
			Direction: filterproto.DirectionSmudge,
			Pathname:  "b.bin",
			Metadata:  filterproto.CheckoutMetadata{Ref: mainRef, Blob: blobB},
			CanDelay:  true,
		}, strings.NewReader("payload-B"))
		if err != nil || !delayedB {
			t.Fatalf("Start(b.bin) = (delayed=%v, err=%v)", delayedB, err)
		}

		sC, delayedC, err := cli.Start(ctx, filterproto.Request{
			Direction: filterproto.DirectionSmudge,
			Pathname:  "c.bin",
			Metadata:  filterproto.CheckoutMetadata{Ref: mainRef, Blob: blobC},
			CanDelay:  true,
		}, strings.NewReader("payload-C"))
		if err != nil || !delayedC {
			t.Fatalf("Start(c.bin) = (delayed=%v, err=%v)", delayedC, err)
		}

		if gotPending := cli.PendingPaths(); !slices.Equal(gotPending, []string{"a.bin", "b.bin", "c.bin"}) {
			t.Fatalf("PendingPaths = %v, want [a.bin b.bin c.bin]", gotPending)
		}

		// Duplicate pending path must fail BEFORE sending anything on the wire!
		callsBeforeDup := len(srv.recordedCalls())
		_, _, dupErr := cli.Start(ctx, filterproto.Request{
			Direction: filterproto.DirectionSmudge,
			Pathname:  "b.bin",
			CanDelay:  true,
		}, strings.NewReader("duplicate-attempt"))
		var ferr *filterproto.FilterError
		if !errors.As(dupErr, &ferr) || ferr.Reason != filterproto.FailureDuplicatePendingPath || ferr.Path != "b.bin" {
			t.Fatalf("duplicate Start(b.bin) = %v, want FailureDuplicatePendingPath", dupErr)
		}
		if len(srv.recordedCalls()) != callsBeforeDup {
			t.Fatal("duplicate pending path sent traffic to server")
		}

		// Immediate clean conversion proceeds concurrently while a.bin, b.bin, c.bin remain pending!
		rcImm, immDelayed, err := cli.Start(ctx, filterproto.Request{
			Direction: filterproto.DirectionClean,
			Pathname:  "immediate.txt",
		}, strings.NewReader("now"))
		if err != nil || immDelayed {
			t.Fatalf("Start(immediate.txt) = (delayed=%v, err=%v)", immDelayed, err)
		}
		immBytes, err := io.ReadAll(rcImm)
		_ = rcImm.Close()
		if err != nil || !bytes.Equal(immBytes, transformXOR([]byte("now"), 0x33)) {
			t.Fatalf("immediate clean output = (%q, %v)", immBytes, err)
		}

		// Read sA, sB, sC concurrently across goroutines!
		type readRes struct {
			data []byte
			err  error
		}
		resA := make(chan readRes, 1)
		resB := make(chan readRes, 1)
		resC := make(chan readRes, 1)

		go func() {
			b, rErr := io.ReadAll(sA)
			_ = sA.Close()
			resA <- readRes{b, rErr}
		}()
		go func() {
			b, rErr := io.ReadAll(sB)
			_ = sB.Close()
			resB <- readRes{b, rErr}
		}()
		go func() {
			b, rErr := io.ReadAll(sC)
			_ = sC.Close()
			resC <- readRes{b, rErr}
		}()

		gotA := <-resA
		gotB := <-resB
		gotC := <-resC
		if gotA.err != nil || !bytes.Equal(gotA.data, transformXOR([]byte("payload-A"), 0x33)) {
			t.Fatalf("a.bin result = (%q, %v)", gotA.data, gotA.err)
		}
		if gotB.err != nil || !bytes.Equal(gotB.data, transformXOR([]byte("payload-B"), 0x33)) {
			t.Fatalf("b.bin result = (%q, %v)", gotB.data, gotB.err)
		}
		if gotC.err != nil || !bytes.Equal(gotC.data, transformXOR([]byte("payload-C"), 0x33)) {
			t.Fatalf("c.bin result = (%q, %v)", gotC.data, gotC.err)
		}

		if err := cli.DrainDelayed(ctx); err != nil {
			t.Fatalf("DrainDelayed = %v, want nil", err)
		}
		if len(cli.PendingPaths()) != 0 {
			t.Fatalf("PendingPaths after drain = %v, want empty", cli.PendingPaths())
		}
	})

	// Subcase 2: Unexpected available path ("was not delayed earlier") lets other
	// valid paths in the same batch proceed and fails DrainDelayed at the end.
	t.Run("unexpected-available-path", func(t *testing.T) {
		srv := newScriptedDelayServer(0x22)
		srv.rules["valid1.bin"] = delayedRule{pollsBeforeReady: 1}
		srv.rules["valid2.bin"] = delayedRule{pollsBeforeReady: 1}
		srv.rules["still-waiting.bin"] = delayedRule{pollsBeforeReady: 5}
		srv.useBatches = true
		srv.listBatches = [][]string{
			{"unfiltered.bin", "valid1.bin", "valid2.bin"},
			{"still-waiting.bin"},
		}

		cPipe, sPipe := pktline.NewMemoryPipe()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = filterproto.Serve(ctx, sPipe, sPipe, srv, filterproto.ServerOptions{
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
		defer func() {
			_ = cli.Close()
			wg.Wait()
		}()

		s1, _, err := cli.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "valid1.bin", CanDelay: true}, strings.NewReader("v1"))
		if err != nil {
			t.Fatal(err)
		}
		s2, _, err := cli.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "valid2.bin", CanDelay: true}, strings.NewReader("v2"))
		if err != nil {
			t.Fatal(err)
		}
		s3, _, err := cli.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "still-waiting.bin", CanDelay: true}, strings.NewReader("v3"))
		if err != nil {
			t.Fatal(err)
		}

		dErr := cli.DrainDelayed(ctx)
		var ferr *filterproto.FilterError
		if !errors.As(dErr, &ferr) ||
			ferr.Reason != filterproto.FailureUnexpectedAvailablePath ||
			ferr.Path != "unfiltered.bin" ||
			!strings.Contains(ferr.Detail, "was not delayed earlier") {
			t.Fatalf("DrainDelayed = %v, want FailureUnexpectedAvailablePath(unfiltered.bin, 'was not delayed earlier')", dErr)
		}

		// valid1.bin and valid2.bin in the same batch still succeeded!
		b1, err1 := io.ReadAll(s1)
		b2, err2 := io.ReadAll(s2)
		_, err3 := io.ReadAll(s3)
		_ = s1.Close()
		_ = s2.Close()
		_ = s3.Close()
		if err1 != nil || !bytes.Equal(b1, transformXOR([]byte("v1"), 0x22)) {
			t.Fatalf("valid1.bin = (%q, %v)", b1, err1)
		}
		if err2 != nil || !bytes.Equal(b2, transformXOR([]byte("v2"), 0x22)) {
			t.Fatalf("valid2.bin = (%q, %v)", b2, err2)
		}
		if !errors.As(err3, &ferr) || ferr.Reason != filterproto.FailureDelayedIncomplete {
			t.Fatalf("still-waiting.bin = %v, want FailureDelayedIncomplete", err3)
		}
		if gotPolls := srv.listCallCount(); gotPolls != 1 {
			t.Fatalf("list_available_blobs call count = %d, want 1 (must stop polling after batch 1)", gotPolls)
		}
	})

	// Subcase 3: Empty available list while paths remain pending + list_available_blobs error vs abort.
	t.Run("empty-finish-and-list-error-abort", func(t *testing.T) {
		srv := newScriptedDelayServer(0x44)
		srv.rules["dropped.bin"] = delayedRule{pollsBeforeReady: 1, dropFromList: true}
		srv.rules["err-list.bin"] = delayedRule{pollsBeforeReady: 2}
		srv.rules["abort-list.bin"] = delayedRule{pollsBeforeReady: 2}

		connCh := make(chan *pktline.MemoryPipe, 4)
		var srvWG sync.WaitGroup
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			for srvEnd := range connCh {
				_ = filterproto.Serve(ctx, srvEnd, srvEnd, srv, filterproto.ServerOptions{
					Capabilities: filterproto.AllCapabilities,
				})
				_ = srvEnd.Close()
			}
		}()

		var dialCount atomic.Int32
		cli, err := filterproto.NewClient(filterproto.DialerFunc(func(_ context.Context) (filterproto.Conn, error) {
			dialCount.Add(1)
			cEnd, sEnd := pktline.NewMemoryPipe()
			connCh <- sEnd
			return filterproto.NewStreamConn(cEnd, cEnd, cEnd.Close), nil
		}), filterproto.DefaultClientOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = cli.Close()
			close(connCh)
			srvWG.Wait()
		}()

		// Empty list while pending fails with FailureDelayedIncomplete and keeps connection #1 alive!
		sDrop, _, err := cli.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "dropped.bin", CanDelay: true}, strings.NewReader("missing"))
		if err != nil {
			t.Fatal(err)
		}
		_, dropErr := io.ReadAll(sDrop)
		_ = sDrop.Close()
		var ferr *filterproto.FilterError
		if !errors.As(dropErr, &ferr) || ferr.Reason != filterproto.FailureDelayedIncomplete {
			t.Fatalf("dropped.bin = %v, want FailureDelayedIncomplete", dropErr)
		}
		if !errors.Is(cli.DrainDelayed(ctx), filterproto.ErrFilterFailed) {
			t.Fatal("expected DrainDelayed to surface FailureDelayedIncomplete")
		}
		if dialCount.Load() != 1 {
			t.Fatalf("dialCount = %d, want 1", dialCount.Load())
		}

		// status=error on list_available_blobs fails pending paths and keeps connection #1 alive!
		srv.mu.Lock()
		srv.listStatus = filterproto.StatusError
		srv.mu.Unlock()
		sListErr, _, err := cli.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "err-list.bin", CanDelay: true}, strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		_, listErr := io.ReadAll(sListErr)
		_ = sListErr.Close()
		if !errors.As(listErr, &ferr) || ferr.Reason != filterproto.FailureStatusError {
			t.Fatalf("err-list.bin = %v, want FailureStatusError", listErr)
		}
		_ = cli.DrainDelayed(ctx)
		if dialCount.Load() != 1 {
			t.Fatalf("dialCount after list status=error = %d, want 1", dialCount.Load())
		}

		// status=abort on list_available_blobs discards connection #1, so next request dials #2!
		srv.mu.Lock()
		srv.listStatus = filterproto.StatusAbort
		srv.mu.Unlock()
		sListAbort, _, err := cli.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "abort-list.bin", CanDelay: true}, strings.NewReader("y"))
		if err != nil {
			t.Fatal(err)
		}
		_, abortErr := io.ReadAll(sListAbort)
		_ = sListAbort.Close()
		if !errors.As(abortErr, &ferr) || ferr.Reason != filterproto.FailureStatusAbort {
			t.Fatalf("abort-list.bin = %v, want FailureStatusAbort", abortErr)
		}
		_ = cli.DrainDelayed(ctx)

		srv.mu.Lock()
		srv.listStatus = filterproto.StatusSuccess
		srv.mu.Unlock()
		rcNext, err := cli.Convert(ctx, filterproto.Request{Direction: filterproto.DirectionClean, Pathname: "after-list-abort.txt"}, strings.NewReader("ok"))
		if err != nil {
			t.Fatalf("Convert after list_available_blobs abort: %v", err)
		}
		_, _ = io.ReadAll(rcNext)
		_ = rcNext.Close()
		if dialCount.Load() != 2 {
			t.Fatalf("dialCount after list status=abort = %d, want 2", dialCount.Load())
		}
	})
}

func TestClientConcurrentDelayedRoutingRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-delay",
		"REQ-content-filter-delay-concurrent",
		"REQ-content-filter-delay-routing",
		"REQ-content-filter-delay-list",
	)

	rapid.Check(t, func(rt *rapid.T) {
		fileCount := rapid.IntRange(1, 6).Draw(rt, "fileCount")
		xorKey := rapid.Byte().Draw(rt, "xorKey")
		srv := newScriptedDelayServer(xorKey)

		type fileSpec struct {
			path    string
			payload []byte
			delay   bool
		}
		files := make([]fileSpec, fileCount)
		for i := range fileCount {
			path := fmt.Sprintf("dir/file-%d.bin", i)
			payload := rapid.SliceOfN(rapid.Byte(), 0, 512).Draw(rt, fmt.Sprintf("payload-%d", i))
			delay := rapid.Bool().Draw(rt, fmt.Sprintf("delay-%d", i))
			if delay {
				polls := rapid.IntRange(1, 3).Draw(rt, fmt.Sprintf("polls-%d", i))
				srv.rules[path] = delayedRule{pollsBeforeReady: polls}
			}
			files[i] = fileSpec{path: path, payload: payload, delay: delay}
		}

		ctx := context.Background()
		cPipe, sPipe := pktline.NewMemoryPipe()
		var srvWG sync.WaitGroup
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			_ = filterproto.Serve(ctx, sPipe, sPipe, srv, filterproto.ServerOptions{
				Capabilities: filterproto.AllCapabilities,
			})
			_ = sPipe.Close()
		}()

		cli, err := filterproto.NewClientConn(
			filterproto.NewStreamConn(cPipe, cPipe, cPipe.Close),
			filterproto.DefaultClientOptions(),
		)
		if err != nil {
			rt.Fatal(err)
		}

		streams := make([]io.ReadCloser, fileCount)
		for i, f := range files {
			st, wasDelayed, sErr := cli.Start(ctx, filterproto.Request{
				Direction: filterproto.DirectionSmudge,
				Pathname:  f.path,
				CanDelay:  f.delay,
			}, bytes.NewReader(f.payload))
			if sErr != nil {
				rt.Fatalf("Start(%s): %v", f.path, sErr)
			}
			if wasDelayed != f.delay {
				rt.Fatalf("%s wasDelayed = %v, want %v", f.path, wasDelayed, f.delay)
			}
			if !wasDelayed {
				// Consume immediate streams before submitting next request on the same wire.
				got, rErr := io.ReadAll(st)
				_ = st.Close()
				if rErr != nil || !bytes.Equal(got, transformXOR(f.payload, xorKey)) {
					rt.Fatalf("immediate %s = (%v, %v)", f.path, len(got), rErr)
				}
				continue
			}
			streams[i] = st
		}

		var readWG sync.WaitGroup
		errs := make([]error, fileCount)
		outputs := make([][]byte, fileCount)
		for i, st := range streams {
			if st == nil {
				continue
			}
			idx := i
			stream := st
			readWG.Add(1)
			go func() {
				defer readWG.Done()
				outputs[idx], errs[idx] = io.ReadAll(stream)
				_ = stream.Close()
			}()
		}
		readWG.Wait()

		if dErr := cli.DrainDelayed(ctx); dErr != nil {
			rt.Fatalf("DrainDelayed: %v", dErr)
		}
		_ = cli.Close()
		srvWG.Wait()

		for i, f := range files {
			if !f.delay {
				continue
			}
			if errs[i] != nil {
				rt.Fatalf("delayed %s err: %v", f.path, errs[i])
			}
			want := transformXOR(f.payload, xorKey)
			if !bytes.Equal(outputs[i], want) {
				rt.Fatalf("delayed %s bytes mismatch", f.path)
			}
		}
	})
}

func TestClientDialerErrorPassthroughAndUndialedClose(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-process-broken",
	)

	ctx := context.Background()

	// 1. Dialer callback error (e.g., program refused sentinel) passes through
	// verbatim without matching ErrFilterFailed!
	errProgramRefused := errors.New("program execution refused by policy")
	refuseCli, err := filterproto.NewClient(filterproto.DialerFunc(func(_ context.Context) (filterproto.Conn, error) {
		return nil, errProgramRefused
	}), filterproto.ClientOptions{
		Driver:       "lfs",
		Capabilities: filterproto.AllCapabilities,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = refuseCli.Close() }()

	_, dialErr := refuseCli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "asset.bin",
	}, strings.NewReader("ptr"))
	if !errors.Is(dialErr, errProgramRefused) || errors.Is(dialErr, filterproto.ErrFilterFailed) {
		t.Fatalf("Convert(refused dialer) = %v, want verbatim errProgramRefused without ErrFilterFailed", dialErr)
	}

	// Single-use NewClientConn after broken connection still returns *FilterError (ErrFilterFailed).
	cBroken, sBroken := pktline.NewMemoryPipe()
	_ = sBroken.Close()
	singleBrokenCli, err := filterproto.NewClientConn(
		filterproto.NewStreamConn(cBroken, cBroken, cBroken.Close),
		filterproto.ClientOptions{Driver: "single-drv", Capabilities: filterproto.AllCapabilities},
	)
	if err != nil {
		t.Fatal(err)
	}
	_, firstErr := singleBrokenCli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "first.txt",
	}, strings.NewReader("x"))
	if !errors.Is(firstErr, filterproto.ErrFilterFailed) {
		t.Fatalf("first broken NewClientConn Convert = %v, want ErrFilterFailed", firstErr)
	}
	_, secondErr := singleBrokenCli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "second.txt",
	}, strings.NewReader("x"))
	var ferr *filterproto.FilterError
	if !errors.Is(secondErr, filterproto.ErrFilterFailed) || !errors.As(secondErr, &ferr) || ferr.Reason != filterproto.FailureProcessBroken || ferr.Path != "second.txt" {
		t.Fatalf("second NewClientConn Convert = %v (%+v), want FailureProcessBroken on second.txt", secondErr, ferr)
	}
	_ = singleBrokenCli.Close()

	// 2. Calling cli.Close() immediately after NewClientConn (without dialing)
	// closes the supplied Conn and causes peer MemoryPipe to observe io.EOF.
	cUnused, sUnused := pktline.NewMemoryPipe()
	var closeCalls atomic.Int32
	unusedCli, err := filterproto.NewClientConn(
		filterproto.NewStreamConn(cUnused, cUnused, func() error {
			closeCalls.Add(1)
			return cUnused.Close()
		}),
		filterproto.DefaultClientOptions(),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := unusedCli.Close(); err != nil {
		t.Fatalf("unusedCli.Close: %v", err)
	}
	if err := unusedCli.Close(); err != nil {
		t.Fatalf("idempotent unusedCli.Close: %v", err)
	}
	if got := closeCalls.Load(); got != 1 {
		t.Fatalf("undialed Conn Close() calls = %d, want 1", got)
	}
	if n, rErr := sUnused.Read(make([]byte, 4)); n != 0 || !errors.Is(rErr, io.EOF) {
		t.Fatalf("peer sUnused.Read after undialed cli.Close = (%d, %v), want (0, io.EOF)", n, rErr)
	}
	_ = sUnused.Close()
}

func TestClientDelayedIsolationCancellationCleanupAndDedup(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-delay",
		"REQ-content-filter-delay-concurrent",
		"REQ-content-filter-delay-routing",
		"REQ-content-filter-delay-unexpected",
		"REQ-content-filter-delay-list",
		"REQ-content-filter-process-status",
	)

	ctx := context.Background()

	// 1. Per-path status=error during delayed retrieval fails ONLY that path
	// while another pending path ready on a later poll still succeeds!
	t.Run("per-path-status-error-isolation", func(t *testing.T) {
		srv := newScriptedDelayServer(0x2a)
		srv.rules["path1.bin"] = delayedRule{pollsBeforeReady: 2}
		srv.rules["path2.bin"] = delayedRule{pollsBeforeReady: 1, retrieveStatus: filterproto.StatusError}

		cPipe, sPipe := pktline.NewMemoryPipe()
		var srvWG sync.WaitGroup
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			_ = filterproto.Serve(ctx, sPipe, sPipe, srv, filterproto.ServerOptions{
				Capabilities: filterproto.AllCapabilities,
			})
			_ = sPipe.Close()
		}()

		cli, err := filterproto.NewClientConn(
			filterproto.NewStreamConn(cPipe, cPipe, cPipe.Close),
			filterproto.ClientOptions{Driver: "iso-drv", Capabilities: filterproto.AllCapabilities},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = cli.Close()
			srvWG.Wait()
		}()

		s1, _, err := cli.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "path1.bin", CanDelay: true}, strings.NewReader("good-1"))
		if err != nil {
			t.Fatal(err)
		}
		s2, _, err := cli.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "path2.bin", CanDelay: true}, strings.NewReader("bad-2"))
		if err != nil {
			t.Fatal(err)
		}

		var readWG sync.WaitGroup
		var out1 []byte
		var err1, err2 error
		readWG.Add(2)
		go func() {
			defer readWG.Done()
			out1, err1 = io.ReadAll(s1)
			_ = s1.Close()
		}()
		go func() {
			defer readWG.Done()
			_, err2 = io.ReadAll(s2)
			_ = s2.Close()
		}()
		readWG.Wait()

		var ferr *filterproto.FilterError
		if !errors.As(err2, &ferr) || ferr.Reason != filterproto.FailureStatusError || ferr.Path != "path2.bin" {
			t.Fatalf("path2.bin err = %v (%+v), want FailureStatusError(path2.bin)", err2, ferr)
		}
		if err1 != nil || !bytes.Equal(out1, transformXOR([]byte("good-1"), 0x2a)) {
			t.Fatalf("path1.bin = (%q, %v), want smudged bytes without path2 error leak", out1, err1)
		}
	})

	// 2. Cancelling caller 1's ctx1 mid-wire returns context.Canceled to s1,
	// while caller 2's uncancelled s2 (and DrainDelayed(ctx2)) gets ErrFilterFailed (FailureProcessBroken)!
	t.Run("cross-caller-context-cancellation-isolation", func(t *testing.T) {
		enteredList := make(chan struct{})
		releaseList := make(chan struct{})
		dh, err := filterproto.NewDelayHandler(
			func(_ context.Context, req filterproto.ServerRequest, content io.Reader) (filterproto.Response, error) {
				_, _ = io.ReadAll(content)
				if req.CanDelay {
					return filterproto.Response{Status: filterproto.StatusDelayed}, nil
				}
				return filterproto.Response{Status: filterproto.StatusSuccess, Content: strings.NewReader("ok")}, nil
			},
			func(lCtx context.Context) ([]string, filterproto.ResponseStatus, error) {
				select {
				case enteredList <- struct{}{}:
				default:
				}
				select {
				case <-releaseList:
				case <-lCtx.Done():
					return nil, 0, lCtx.Err()
				}
				return []string{"s1.bin", "s2.bin"}, filterproto.StatusSuccess, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		cPipe, sPipe := pktline.NewMemoryPipe()
		var srvWG sync.WaitGroup
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			_ = filterproto.Serve(ctx, sPipe, sPipe, dh, filterproto.ServerOptions{
				Capabilities: filterproto.AllCapabilities,
			})
			_ = sPipe.Close()
		}()

		cli, err := filterproto.NewClientConn(
			filterproto.NewStreamConn(cPipe, cPipe, cPipe.Close),
			filterproto.ClientOptions{Driver: "cancel-drv", Capabilities: filterproto.AllCapabilities},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = cli.Close()
			close(releaseList)
			srvWG.Wait()
		}()

		ctx1, cancel1 := context.WithCancel(ctx)
		defer cancel1()
		ctx2 := context.Background()

		s1, _, err := cli.Start(ctx1, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "s1.bin", CanDelay: true}, strings.NewReader("one"))
		if err != nil {
			t.Fatal(err)
		}
		s2, _, err := cli.Start(ctx2, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "s2.bin", CanDelay: true}, strings.NewReader("two"))
		if err != nil {
			t.Fatal(err)
		}

		err1Ch := make(chan error, 1)
		go func() {
			_, rErr := io.ReadAll(s1)
			_ = s1.Close()
			err1Ch <- rErr
		}()

		// Wait until s1 holds wireMu inside list_available_blobs, then start s2.Read and cancel ctx1!
		<-enteredList
		err2Ch := make(chan error, 1)
		go func() {
			_, rErr := io.ReadAll(s2)
			_ = s2.Close()
			err2Ch <- rErr
		}()
		cancel1()

		gotErr1 := <-err1Ch
		gotErr2 := <-err2Ch
		if !errors.Is(gotErr1, context.Canceled) || errors.Is(gotErr1, filterproto.ErrFilterFailed) {
			t.Fatalf("cancelled caller s1 err = %v, want context.Canceled", gotErr1)
		}
		var ferr *filterproto.FilterError
		if !errors.Is(gotErr2, filterproto.ErrFilterFailed) || errors.Is(gotErr2, context.Canceled) || !errors.As(gotErr2, &ferr) || ferr.Reason != filterproto.FailureProcessBroken || ferr.Path != "s2.bin" {
			t.Fatalf("uncancelled caller s2 err = %v (%+v), want FailureProcessBroken without context.Canceled", gotErr2, ferr)
		}
		drainErr := cli.DrainDelayed(ctx2)
		if !errors.Is(drainErr, filterproto.ErrFilterFailed) || errors.Is(drainErr, context.Canceled) {
			t.Fatalf("DrainDelayed(ctx2) = %v, want ErrFilterFailed without context.Canceled", drainErr)
		}
	})

	// 3. Failed Convert(..., CanDelay: true) without DrainDelayed
	// must NOT poison a subsequent healthy delayed batch's DrainDelayed!
	t.Run("stale-pending-batch-err-cleanup", func(t *testing.T) {
		srv := newScriptedDelayServer(0x19)
		srv.rules["fail-retrieve.bin"] = delayedRule{pollsBeforeReady: 1, retrieveStatus: filterproto.StatusError}
		srv.rules["fail-incomplete.bin"] = delayedRule{pollsBeforeReady: 1, dropFromList: true}
		srv.rules["healthy.bin"] = delayedRule{pollsBeforeReady: 1}

		cPipe, sPipe := pktline.NewMemoryPipe()
		var srvWG sync.WaitGroup
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			_ = filterproto.Serve(ctx, sPipe, sPipe, srv, filterproto.ServerOptions{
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
		defer func() {
			_ = cli.Close()
			srvWG.Wait()
		}()

		for _, failPath := range []string{"fail-retrieve.bin", "fail-incomplete.bin"} {
			rcFail, err := cli.Convert(ctx, filterproto.Request{
				Direction: filterproto.DirectionSmudge,
				Pathname:  failPath,
				CanDelay:  true,
			}, strings.NewReader("bad"))
			if err != nil {
				t.Fatal(err)
			}
			_, rErr := io.ReadAll(rcFail)
			_ = rcFail.Close()
			if !errors.Is(rErr, filterproto.ErrFilterFailed) {
				t.Fatalf("%s ReadAll = %v, want ErrFilterFailed", failPath, rErr)
			}

			// Without calling DrainDelayed after failPath, run a fresh healthy delayed batch!
			rcOK, err := cli.Convert(ctx, filterproto.Request{
				Direction: filterproto.DirectionSmudge,
				Pathname:  "healthy.bin",
				CanDelay:  true,
			}, strings.NewReader("healthy"))
			if err != nil {
				t.Fatal(err)
			}
			gotOK, rErr := io.ReadAll(rcOK)
			_ = rcOK.Close()
			if rErr != nil || !bytes.Equal(gotOK, transformXOR([]byte("healthy"), 0x19)) {
				t.Fatalf("healthy.bin after %s = (%q, %v)", failPath, gotOK, rErr)
			}
			if dErr := cli.DrainDelayed(ctx); dErr != nil {
				t.Fatalf("DrainDelayed after healthy batch (preceded by %s) = %v, want nil", failPath, dErr)
			}
		}
	})

	// 4. Duplicate pathname= within a single list_available_blobs reply is
	// deduplicated cleanly, while repeating a path in a *second* reply after retrieval
	// fails with FailureUnexpectedAvailablePath!
	t.Run("list-available-blobs-dedup-within-single-reply-only", func(t *testing.T) {
		// 4a. Duplicate within one reply succeeds cleanly.
		srvSame := newScriptedDelayServer(0x0f)
		srvSame.rules["a.bin"] = delayedRule{pollsBeforeReady: 1}
		srvSame.rules["b.bin"] = delayedRule{pollsBeforeReady: 1}
		srvSame.useBatches = true
		srvSame.listBatches = [][]string{
			{"a.bin", "b.bin", "a.bin"},
			{},
		}

		c1, s1Pipe := pktline.NewMemoryPipe()
		var wg1 sync.WaitGroup
		wg1.Add(1)
		go func() {
			defer wg1.Done()
			_ = filterproto.Serve(ctx, s1Pipe, s1Pipe, srvSame, filterproto.ServerOptions{
				Capabilities: filterproto.AllCapabilities,
			})
			_ = s1Pipe.Close()
		}()
		cli1, err := filterproto.NewClientConn(
			filterproto.NewStreamConn(c1, c1, c1.Close),
			filterproto.DefaultClientOptions(),
		)
		if err != nil {
			t.Fatal(err)
		}
		stA, _, err := cli1.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "a.bin", CanDelay: true}, strings.NewReader("A"))
		if err != nil {
			t.Fatal(err)
		}
		stB, _, err := cli1.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "b.bin", CanDelay: true}, strings.NewReader("B"))
		if err != nil {
			t.Fatal(err)
		}
		if dErr := cli1.DrainDelayed(ctx); dErr != nil {
			t.Fatalf("duplicate pathname within single reply DrainDelayed = %v, want nil", dErr)
		}
		gotA, errA := io.ReadAll(stA)
		gotB, errB := io.ReadAll(stB)
		_ = stA.Close()
		_ = stB.Close()
		_ = cli1.Close()
		wg1.Wait()
		if errA != nil || !bytes.Equal(gotA, transformXOR([]byte("A"), 0x0f)) || errB != nil || !bytes.Equal(gotB, transformXOR([]byte("B"), 0x0f)) {
			t.Fatalf("same-reply dedup outputs = (%q/%v, %q/%v)", gotA, errA, gotB, errB)
		}

		// 4b. Repeating a.bin in a SECOND list_available_blobs reply after retrieval fails with FailureUnexpectedAvailablePath!
		srvAcross := newScriptedDelayServer(0x0f)
		srvAcross.rules["a.bin"] = delayedRule{pollsBeforeReady: 1}
		srvAcross.rules["b.bin"] = delayedRule{pollsBeforeReady: 2}
		srvAcross.useBatches = true
		srvAcross.listBatches = [][]string{
			{"a.bin"},
			{"a.bin", "b.bin"},
		}

		c2, s2Pipe := pktline.NewMemoryPipe()
		var wg2 sync.WaitGroup
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			_ = filterproto.Serve(ctx, s2Pipe, s2Pipe, srvAcross, filterproto.ServerOptions{
				Capabilities: filterproto.AllCapabilities,
			})
			_ = s2Pipe.Close()
		}()
		cli2, err := filterproto.NewClientConn(
			filterproto.NewStreamConn(c2, c2, c2.Close),
			filterproto.DefaultClientOptions(),
		)
		if err != nil {
			t.Fatal(err)
		}
		stA2, _, err := cli2.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "a.bin", CanDelay: true}, strings.NewReader("A2"))
		if err != nil {
			t.Fatal(err)
		}
		stB2, _, err := cli2.Start(ctx, filterproto.Request{Direction: filterproto.DirectionSmudge, Pathname: "b.bin", CanDelay: true}, strings.NewReader("B2"))
		if err != nil {
			t.Fatal(err)
		}
		dErr2 := cli2.DrainDelayed(ctx)
		var ferr *filterproto.FilterError
		if !errors.As(dErr2, &ferr) || ferr.Reason != filterproto.FailureUnexpectedAvailablePath || ferr.Path != "a.bin" {
			t.Fatalf("repeated pathname across replies DrainDelayed = %v (%+v), want FailureUnexpectedAvailablePath(a.bin)", dErr2, ferr)
		}
		gotA2, errA2 := io.ReadAll(stA2)
		gotB2, errB2 := io.ReadAll(stB2)
		_ = stA2.Close()
		_ = stB2.Close()
		_ = cli2.Close()
		wg2.Wait()
		if errA2 != nil || !bytes.Equal(gotA2, transformXOR([]byte("A2"), 0x0f)) || errB2 != nil || !bytes.Equal(gotB2, transformXOR([]byte("B2"), 0x0f)) {
			t.Fatalf("across-reply valid outputs = (%q/%v, %q/%v)", gotA2, errA2, gotB2, errB2)
		}
	})
}

func TestDelayedRetrievalBrokenStreamPreservesCause(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cPipe, sPipe := pktline.NewMemoryPipe()
	var srvWG sync.WaitGroup
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		defer func() { _ = sPipe.Close() }()
		rd := pktline.NewReader(sPipe)
		wr := pktline.NewWriter(sPipe)

		// 1. Handshake: welcome + capabilities + flush.
		for {
			pkt, err := rd.ReadPacket(ctx)
			if err != nil || pkt.Kind == pktline.KindFlush {
				break
			}
		}
		_, _ = wr.WriteTextRaw(ctx, "git-filter-server\n")
		_, _ = wr.WriteTextRaw(ctx, "version=2\n")
		_ = wr.WriteFlush(ctx)
		for {
			pkt, err := rd.ReadPacket(ctx)
			if err != nil || pkt.Kind == pktline.KindFlush {
				break
			}
		}
		_, _ = wr.WriteTextRaw(ctx, "capability=clean\n")
		_, _ = wr.WriteTextRaw(ctx, "capability=smudge\n")
		_, _ = wr.WriteTextRaw(ctx, "capability=delay\n")
		_ = wr.WriteFlush(ctx)

		// 2. Initial smudge request with can-delay=1 -> reply status=delayed.
		flushes := 0
		for flushes < 2 {
			pkt, err := rd.ReadPacket(ctx)
			if err != nil {
				return
			}
			if pkt.Kind == pktline.KindFlush {
				flushes++
			}
		}
		_, _ = wr.WriteTextRaw(ctx, "status=delayed\n")
		_ = wr.WriteFlush(ctx)

		// 3. list_available_blobs -> announce asset.bin + status=success.
		for {
			pkt, err := rd.ReadPacket(ctx)
			if err != nil || pkt.Kind == pktline.KindFlush {
				break
			}
		}
		_, _ = wr.WriteTextRaw(ctx, "pathname=asset.bin\n")
		_ = wr.WriteFlush(ctx)
		_, _ = wr.WriteTextRaw(ctx, "status=success\n")
		_ = wr.WriteFlush(ctx)

		// 4. Follow-up smudge retrieval for asset.bin -> write status=success, partial body, and close without flush!
		flushes = 0
		for flushes < 2 {
			pkt, err := rd.ReadPacket(ctx)
			if err != nil {
				return
			}
			if pkt.Kind == pktline.KindFlush {
				flushes++
			}
		}
		_, _ = wr.WriteTextRaw(ctx, "status=success\n")
		_ = wr.WriteFlush(ctx)
		_, _ = wr.WriteData(ctx, []byte("partial"))
		// Abruptly close sPipe before body flush and trailer flush!
	}()

	cli, err := filterproto.NewClientConn(
		filterproto.NewStreamConn(cPipe, cPipe, cPipe.Close),
		filterproto.ClientOptions{Driver: "broken-delay", Capabilities: filterproto.AllCapabilities},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cli.Close()
		srvWG.Wait()
	}()

	st, _, err := cli.Start(ctx, filterproto.Request{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "asset.bin",
		CanDelay:  true,
	}, strings.NewReader("pointer"))
	if err != nil {
		t.Fatalf("Start(delayed): %v", err)
	}
	_, rErr := io.ReadAll(st)
	_ = st.Close()
	if !errors.Is(rErr, filterproto.ErrFilterFailed) {
		t.Fatalf("delayed ReadAll err = %v, want ErrFilterFailed", rErr)
	}
	if !errors.Is(rErr, io.EOF) && !errors.Is(rErr, io.ErrUnexpectedEOF) {
		t.Fatalf("delayed ReadAll err = %v, want underlying io.EOF or io.ErrUnexpectedEOF preserved via Unwrap", rErr)
	}
}
