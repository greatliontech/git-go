package transport_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestGitTCPCarrierAndServeGitTCPAdapter(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-git-tcp",
		"REQ-carrier-git-request",
		"REQ-carrier-git-service",
		"REQ-carrier-git-proxy",
		"REQ-carrier-git-adapter",
		"REQ-carrier-git-adapter-request",
		"REQ-carrier-git-adapter-host",
		"REQ-carrier-git-adapter-extras",
		"REQ-carrier-git-adapter-path",
		"REQ-carrier-git-adapter-user-path",
		"REQ-carrier-git-adapter-interpolation",
		"REQ-carrier-git-adapter-path-list",
		"REQ-carrier-git-adapter-export",
		"REQ-carrier-git-adapter-services",
		"REQ-carrier-git-adapter-options",
		"REQ-carrier-git-adapter-hook",
		"REQ-carrier-git-adapter-connections",
		"REQ-carrier-git-adapter-timeouts",
		"REQ-carrier-git-adapter-refuse",
		"REQ-carrier-git-adapter-endings",
		"REQ-carrier-idle",
	)

	ctx := context.Background()
	bounds := transport.DefaultCarrierBounds()

	// 1. Host attribute sanitization & path interpolation (`REQ-carrier-git-adapter-host`, `REQ-carrier-git-adapter-interpolation`).
	if got := transport.SanitizeDaemonClient("../Evil..\\Host...", true); got != "evil.host" {
		t.Fatalf("SanitizeDaemonClient = %q, want evil.host", got)
	}
	h, p, err := transport.ParseDaemonHostAttribute("[2001:db8::1]:9418")
	if err != nil || h != "2001:db8::1" || p != "9418" {
		t.Fatalf("ParseDaemonHostAttribute([ipv6]:port) = (%q, %q, %v)", h, p, err)
	}
	if _, _, err := transport.ParseDaemonHostAttribute("[unclosed"); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected ErrCarrierFailure on unclosed bracketed daemon host, got %v", err)
	}
	interp := transport.InterpolateDaemonPath("/srv/%%/%H/%CH/%IP/%P%D%Q", "git.example.com", "canon.example.com", "192.0.2.1", "9418", "/team/repo.git")
	if interp != "/srv/%/git.example.com/canon.example.com/192.0.2.1/9418/team/repo.git%Q" {
		t.Fatalf("InterpolateDaemonPath = %q", interp)
	}

	// DecodeGitTCPRequest preflight rejects <= 0 or < 4 maxPacketBytes BEFORE ctx.Err() (`REQ-protocol-limit-values`, `REQ-carrier-invalid-first`).
	cCtx, cancelPre := context.WithCancel(ctx)
	cancelPre()
	if _, err := transport.DecodeGitTCPRequest(cCtx, bytes.NewReader(nil), 0, time.Second); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected ErrCarrierFailure for maxPacketBytes=0 before ctx.Err(), got %v", err)
	}

	// 2. End-to-end in-memory net.Pipe connecting GitTCPCarrier <-> ServeGitTCP with interpolated path, export check, and access-hook!
	cConn, sConn := net.Pipe()
	defer func() { _ = cConn.Close() }()
	defer func() { _ = sConn.Close() }()

	srvDone := make(chan error, 1)
	go func() {
		hookProc := newFakeRunningProcess(0, nil)
		_ = hookProc.peerStdout.Close()
		opts := transport.DefaultDaemonOptions()
		opts.InterpolatedPath = "/srv/vhosts/%H%D"
		opts.InformativeErrors = true
		opts.HostnameResolver = transport.DaemonHostnameResolverFunc(func(_ context.Context, _ string) (string, string, error) {
			return "canon.example.com", "192.0.2.10", nil
		})
		opts.AccessHook = "/usr/libexec/git-hook"
		opts.Authorizer = transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) { return true, nil })
		opts.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, req transport.ProcessRequest) (transport.RunningProcess, error) {
			if req.WorkingDir != "/srv/vhosts/example.com/team/repo.git" {
				return nil, errors.New("unexpected hook working dir: " + req.WorkingDir)
			}
			return hookProc, nil
		})
		opts.Opener = transport.DaemonRepositoryOpenerFunc(func(_ context.Context, cand string) (*transport.DaemonRepository, bool, error) {
			if cand == "/srv/vhosts/example.com/team/repo.git" {
				return &transport.DaemonRepository{
					ResolvedPath: cand,
					ExportOK:     true,
				}, true, nil
			}
			return nil, false, nil
		})
		opts.DefaultHandler = transport.ServiceHandlerFunc(func(_ context.Context, sreq transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
			if sreq.Version != transport.ProtocolV2 {
				return errors.New("expected protocol v2")
			}
			_, wErr := streams.Writer.Write(append(mustPktText("version 2"), mustPktControl(pktline.KindFlush)...))
			return wErr
		})
		_, sErr := transport.ServeGitTCP(ctx, sConn, sConn, opts, nil)
		_ = sConn.Close()
		srvDone <- sErr
	}()

	tcpCarrier := transport.NewGitTCPCarrier(transport.GitTCPOptions{
		Dialer: transport.NetDialerFunc(func(_ context.Context, network, address string) (net.Conn, error) {
			if network != "tcp4" || address != "example.com:9418" {
				t.Errorf("unexpected dial (%q, %q)", network, address)
			}
			return cConn, nil
		}),
	})
	conv, err := tcpCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress("git://example.com/team/repo.git"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		AddressFamily:  transport.AddressFamilyIPv4,
		Bounds:         bounds,
	})
	if err != nil {
		t.Fatalf("GitTCPCarrier.Open: %v", err)
	}
	advBytes, err := io.ReadAll(conv.Advertisement())
	if err != nil || !bytes.Contains(advBytes, []byte("version 2")) {
		t.Fatalf("expected v2 advertisement from ServeGitTCP, got (%q, %v)", advBytes, err)
	}
	_ = conv.Close()
	if sErr := <-srvDone; sErr != nil {
		t.Fatalf("ServeGitTCP failed: %v", sErr)
	}

	// 3. Refusal precedence: disabled non-overridable service refused BEFORE aliased path (`REQ-carrier-git-adapter-services`, `REQ-carrier-git-adapter-refuse`).
	reqBytes, err := transport.FormatGitTCPRequest(transport.ServiceReceivePack, "aliased/relative/path", "example.com", transport.ProtocolV0, nil)
	if err != nil {
		t.Fatalf("FormatGitTCPRequest: %v", err)
	}
	var refusalOut bytes.Buffer
	dOpts := transport.DefaultDaemonOptions()
	dOpts.InformativeErrors = true
	dOpts.Services.ReceivePack = transport.DaemonServiceRule{Enabled: false, AllowOverride: false}
	dOpts.Opener = transport.DaemonRepositoryOpenerFunc(func(_ context.Context, _ string) (*transport.DaemonRepository, bool, error) {
		t.Errorf("Opener must NOT be called when non-overridable service is disabled")
		return nil, false, nil
	})
	rec, err := transport.ServeGitTCP(ctx, bytes.NewReader(reqBytes), &refusalOut, dOpts, nil)
	if !errors.Is(err, transport.ErrCarrierFailure) || !rec.RefusalSent {
		t.Fatalf("expected refusal sent + ErrCarrierFailure, got rec=%+v err=%v", rec, err)
	}
	if !strings.Contains(rec.RefusalPacket, "ERR service not enabled: aliased/relative/path") {
		t.Fatalf("expected 'service not enabled' ahead of aliased path check, got %q", rec.RefusalPacket)
	}
	if strings.HasSuffix(refusalOut.String(), "\n") || strings.HasSuffix(refusalOut.String(), "0000") {
		t.Fatalf("daemon refusal packet must NOT end with LF or flush: %q", refusalOut.String())
	}

	// sendRefusal respects MaxResponseBytes (`REQ-carrier-bounds`).
	var tinyRefusalOut bytes.Buffer
	tinyRefusalOpts := dOpts
	tinyRefusalOpts.Bounds.MaxResponseBytes = 4
	tinyRec, tinyErr := transport.ServeGitTCP(ctx, bytes.NewReader(reqBytes), &tinyRefusalOut, tinyRefusalOpts, nil)
	var cfe *transport.CarrierFailureError
	if !errors.As(tinyErr, &cfe) || cfe.Bound != transport.CarrierLimitResponseBytes || tinyRefusalOut.Len() != 0 || tinyRec.RefusalSent {
		t.Fatalf("expected sendRefusal exceeding MaxResponseBytes to fail with CarrierLimitResponseBytes and 0 bytes written, got err=%v len=%d", tinyErr, tinyRefusalOut.Len())
	}

	// 4. Whole-packet InitTimeout (`REQ-carrier-git-adapter-timeouts`) & AccessHook context cancellation (`REQ-carrier-git-adapter-endings`).
	trickleA, trickleB := pktline.NewMemoryPipe()
	trickleDone := make(chan struct{})
	go func() {
		defer close(trickleDone)
		for _, b := range reqBytes[:8] {
			_, _ = trickleB.Write([]byte{b})
			time.Sleep(10 * time.Millisecond)
		}
		_ = trickleB.Close()
	}()
	initOpts := transport.DefaultDaemonOptions()
	initOpts.InitTimeout = 25 * time.Millisecond
	initOpts.Opener = transport.DaemonRepositoryOpenerFunc(func(_ context.Context, _ string) (*transport.DaemonRepository, bool, error) {
		return nil, false, nil
	})
	_, initErr := transport.ServeGitTCP(ctx, trickleA, &bytes.Buffer{}, initOpts, nil)
	_ = trickleA.Close()
	<-trickleDone
	if !errors.As(initErr, &cfe) || cfe.Bound != transport.CarrierLimitIdle || cfe.Phase != "init-timeout" {
		t.Fatalf("expected whole-packet InitTimeout CarrierLimitIdle (phase=init-timeout), got %v", initErr)
	}

	// Completely silent peer before InitTimeout also deterministically reports phase=init-timeout without racing per-read Bounds.IdleTimeout.
	silentA, silentB := pktline.NewMemoryPipe()
	defer func() {
		_ = silentA.Close()
		_ = silentB.Close()
	}()
	_, silentInitErr := transport.ServeGitTCP(ctx, silentA, &bytes.Buffer{}, initOpts, nil)
	if !errors.As(silentInitErr, &cfe) || cfe.Bound != transport.CarrierLimitIdle || cfe.Phase != "init-timeout" {
		t.Fatalf("expected silent-peer InitTimeout CarrierLimitIdle (phase=init-timeout), got %v", silentInitErr)
	}

	// Access-hook context cancellation propagates context.Canceled WITHOUT sending `ERR service rejected`!
	validUploadReq, _ := transport.FormatGitTCPRequest(transport.ServiceUploadPack, "/repo.git", "example.com", transport.ProtocolV0, nil)
	hookCtx, cancelHook := context.WithCancel(ctx)
	var hookCancelOut bytes.Buffer
	hcOpts := transport.DefaultDaemonOptions()
	hcOpts.ExportAll = true
	hcOpts.AccessHook = "/usr/libexec/slow-hook"
	hcOpts.Authorizer = transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) { return true, nil })
	hcOpts.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		cancelHook()
		return nil, context.Canceled
	})
	hcOpts.Opener = transport.DaemonRepositoryOpenerFunc(func(_ context.Context, cand string) (*transport.DaemonRepository, bool, error) {
		if cand == "/repo.git" {
			return &transport.DaemonRepository{ResolvedPath: cand}, true, nil
		}
		return nil, false, nil
	})
	hcRec, hcErr := transport.ServeGitTCP(hookCtx, bytes.NewReader(validUploadReq), &hookCancelOut, hcOpts, nil)
	if !errors.Is(hcErr, context.Canceled) || hcRec.RefusalSent || hookCancelOut.Len() != 0 {
		t.Fatalf("expected context.Canceled with zero refusal sent during access-hook cancel, got err=%v rec=%+v out=%q", hcErr, hcRec, hookCancelOut.String())
	}

	// 5. Tilde user-path expansion with subdir (`REQ-carrier-git-adapter-user-path`).
	tildeReq, _ := transport.FormatGitTCPRequest(transport.ServiceUploadPack, "~bob/proj.git", "example.com", transport.ProtocolV0, nil)
	var tildeOut bytes.Buffer
	tOpts := transport.DefaultDaemonOptions()
	tOpts.ExportAll = true
	tOpts.AllowUserPath = true
	tOpts.UserPathSubdir = "public_git"
	tOpts.UserHomeResolver = transport.DaemonUserHomeResolverFunc(func(_ context.Context, u string) (string, bool, error) {
		if u == "bob" {
			return "/home/bob", true, nil
		}
		return "", false, nil
	})
	tOpts.Opener = transport.DaemonRepositoryOpenerFunc(func(_ context.Context, cand string) (*transport.DaemonRepository, bool, error) {
		if cand == "/home/bob/public_git/proj.git" {
			return &transport.DaemonRepository{ResolvedPath: cand}, true, nil
		}
		return nil, false, nil
	})
	tOpts.DefaultHandler = transport.ServiceHandlerFunc(func(_ context.Context, _ transport.ServiceServerRequest, s *transport.ServiceStreams) error {
		_, wErr := s.Writer.Write(mustPktControl(pktline.KindFlush))
		return wErr
	})
	tRec, err := transport.ServeGitTCP(ctx, bytes.NewReader(tildeReq), &tildeOut, tOpts, nil)
	if err != nil || tRec.RoutedPath != "/home/bob/public_git/proj.git" {
		t.Fatalf("tilde user-path routing failed: rec=%+v err=%v", tRec, err)
	}

	// 6. Proxy option-lookalike refusal (`REQ-carrier-git-proxy`).
	proxyCarrier := transport.NewGitTCPCarrier(transport.GitTCPOptions{
		ProxyProgram: "git-proxy-helper",
	})
	if _, err := proxyCarrier.Open(ctx, transport.ServiceRequest{
		Address: transport.MustParseAddress("git://-evil/repo.git"),
		Service: transport.ServiceUploadPack,
		Bounds:  bounds,
	}); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected proxy host beginning with '-' to fail before execution, got %v", err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.StringMatching(`[A-Za-z0-9./\\-]{0,24}`).Draw(rt, "raw")
		san := transport.SanitizeDaemonClient(raw, true)
		if strings.ContainsAny(san, `/\`) || strings.HasPrefix(san, ".") || strings.HasSuffix(san, ".") || strings.Contains(san, "..") {
			rt.Fatalf("SanitizeDaemonClient(%q) = %q violated path-component safety", raw, san)
		}
	})
}

type trackedNonDeadlineReadCloser struct {
	r        io.ReadCloser
	inFlight atomic.Int32
}

func (t *trackedNonDeadlineReadCloser) Read(p []byte) (int, error) {
	t.inFlight.Add(1)
	defer t.inFlight.Add(-1)
	return t.r.Read(p)
}

func (t *trackedNonDeadlineReadCloser) Close() error {
	return t.r.Close()
}

func TestDaemonTimeoutServiceScopingActiveVsIdleAndPipeJoin(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-git-adapter-timeouts",
		"REQ-carrier-git-adapter-endings",
		"REQ-operations-nothing-outlives",
	)

	ctx := context.Background()
	repo := newServingTestRepo(object.SHA1)
	b1 := repo.objs.putBlob(ctx, "hello\n")
	t1 := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "hello.txt", id: b1})
	c1 := repo.objs.putCommitFull(ctx, t1, nil, 1700000100, "init\n")
	repo.refs.putDirect("refs/heads/main", c1)

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = repo.objs
	upOpts.References = repo.refs
	upHandler := transport.NewUploadPackHandler(upOpts)

	const daemonTimeout = 250 * time.Millisecond

	baseDaemonOpts := transport.DefaultDaemonOptions()
	baseDaemonOpts.ExportAll = true
	baseDaemonOpts.InitTimeout = 2 * time.Second
	baseDaemonOpts.Timeout = daemonTimeout
	baseDaemonOpts.Services.ReceivePack.Enabled = true
	baseDaemonOpts.Opener = transport.DaemonRepositoryOpenerFunc(func(_ context.Context, p string) (*transport.DaemonRepository, bool, error) {
		return &transport.DaemonRepository{
			ResolvedPath: p,
			ExportOK:     true,
		}, true, nil
	})

	// 1. Active receive-pack stream outliving DaemonOptions.Timeout succeeds and sees ServingTimeout == 0.
	recvReqBytes, err := transport.FormatGitTCPRequest(transport.ServiceReceivePack, "/repo.git", "example.com", transport.ProtocolV0, nil)
	if err != nil {
		t.Fatalf("FormatGitTCPRequest(receive-pack): %v", err)
	}
	var sawRecvTimeout time.Duration = -1
	recvOpts := baseDaemonOpts
	recvOpts.DefaultHandler = transport.ServiceHandlerFunc(func(sCtx context.Context, req transport.ServiceServerRequest, s *transport.ServiceStreams) error {
		sawRecvTimeout = req.ServingTimeout
		for range 3 {
			select {
			case <-time.After(100 * time.Millisecond):
			case <-sCtx.Done():
				return sCtx.Err()
			}
			if _, wErr := s.Writer.Write(mustPktControl(pktline.KindFlush)); wErr != nil {
				return wErr
			}
		}
		return nil
	})
	var recvOut bytes.Buffer
	if _, err := transport.ServeGitTCP(ctx, bytes.NewReader(recvReqBytes), &recvOut, recvOpts, nil); err != nil {
		t.Fatalf("active receive-pack must not be aborted by DaemonOptions.Timeout: %v", err)
	}
	if sawRecvTimeout != 0 {
		t.Fatalf("receive-pack ServingTimeout = %v, want 0", sawRecvTimeout)
	}

	// 2. Active multi-command Protocol v2 upload-pack transfer outliving DaemonOptions.Timeout succeeds!
	upV2ReqBytes, err := transport.FormatGitTCPRequest(transport.ServiceUploadPack, "/repo.git", "example.com", transport.ProtocolV2, nil)
	if err != nil {
		t.Fatalf("FormatGitTCPRequest(upload-pack v2): %v", err)
	}
	cConn, sConn := net.Pipe()
	activeOpts := baseDaemonOpts
	activeOpts.DefaultHandler = upHandler
	srvDone := make(chan error, 1)
	go func() {
		_, sErr := transport.ServeGitTCP(ctx, sConn, sConn, activeOpts, nil)
		_ = sConn.Close()
		srvDone <- sErr
	}()
	if _, err := cConn.Write(upV2ReqBytes); err != nil {
		_ = cConn.Close()
		t.Fatalf("write initial v2 request: %v (server: %v)", err, <-srvDone)
	}
	lim := transport.DefaultWireLimits()
	cRd, _ := transport.NewProtocolReader(cConn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", lim)
	adv, err := transport.ReadV2Advertisement(ctx, cRd, transport.ServiceUploadPack, object.FormatUnset, lim)
	if err != nil {
		_ = cConn.Close()
		t.Fatalf("ReadV2Advertisement: %v (server: %v)", err, <-srvDone)
	}
	cWr, _ := transport.NewProtocolWriter(cConn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "cmd", lim)
	for range 5 {
		time.Sleep(65 * time.Millisecond)
		if err := transport.WriteV2CommandRequest(ctx, cWr, transport.V2CommandRequest{Command: "ls-refs", Format: object.SHA1}, adv.Capabilities, lim); err != nil {
			_ = cConn.Close()
			t.Fatalf("WriteV2CommandRequest(ls-refs): %v (server: %v)", err, <-srvDone)
		}
		cRd.ResetPhase("ls-refs")
		if _, err := transport.ReadV2LsRefsReply(ctx, cRd, object.SHA1, true, lim); err != nil {
			_ = cConn.Close()
			t.Fatalf("ReadV2LsRefsReply: %v (server: %v)", err, <-srvDone)
		}
	}
	_ = cConn.Close()
	if sErr := <-srvDone; sErr != nil {
		t.Fatalf("active paced v2 upload-pack over ServeGitTCP failed: %v", sErr)
	}

	// 3. Idle upload-pack client exceeding DaemonOptions.Timeout fails with *CarrierFailureError(Phase: "serve-timeout", Bound: CarrierLimitIdle).
	var wg sync.WaitGroup
	idleClientConn, idleSrvConn := net.Pipe()
	defer func() {
		_ = idleClientConn.Close()
		_ = idleSrvConn.Close()
		wg.Wait()
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = idleClientConn.Write(upV2ReqBytes)
		_, _ = io.Copy(io.Discard, idleClientConn)
	}()
	_, idleErr := transport.ServeGitTCP(ctx, idleSrvConn, idleSrvConn, activeOpts, nil)
	_ = idleClientConn.Close()
	_ = idleSrvConn.Close()
	wg.Wait()
	var cfe *transport.CarrierFailureError
	if !errors.As(idleErr, &cfe) || cfe.Carrier != "git-daemon" || cfe.Phase != "serve-timeout" || cfe.Bound != transport.CarrierLimitIdle || cfe.IdleBound != daemonTimeout {
		t.Fatalf("idle upload-pack ServeGitTCP err = %v (cfe=%+v), want CarrierFailureError(git-daemon, serve-timeout, CarrierLimitIdle, %v)", idleErr, cfe, daemonTimeout)
	}

	// 4. Cancelling ServeGitTCP while blocked on a non-deadline io.Pipe closes and joins the reader adapter before returning.
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	trackedR := &trackedNonDeadlineReadCloser{r: pr}
	pipeOpts := baseDaemonOpts
	pipeOpts.Timeout = 5 * time.Second
	pipeOpts.DefaultHandler = upHandler
	cancelCtx, cancel := context.WithCancel(ctx)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = pw.Write(upV2ReqBytes)
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()
	var pipeOut bytes.Buffer
	_, cancelErr := transport.ServeGitTCP(cancelCtx, trackedR, &pipeOut, pipeOpts, nil)
	_ = pw.Close()
	wg.Wait()
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("cancelled ServeGitTCP over non-deadline pipe = %v, want context.Canceled", cancelErr)
	}
	if rem := trackedR.inFlight.Load(); rem != 0 {
		t.Fatalf("ServeGitTCP returned with %d in-flight Read goroutines still running", rem)
	}
}

func TestServeGitTCPDaemonRepositoryCloseAndBasePathOptions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// DefaultDaemonOptions sets Limiter == nil so callers explicitly share a single listener-wide limiter.
	defOpts := transport.DefaultDaemonOptions()
	if defOpts.Limiter != nil {
		t.Fatalf("DefaultDaemonOptions().Limiter = %v, want nil", defOpts.Limiter)
	}

	frame, err := transport.FormatGitTCPRequest(transport.ServiceUploadPack, "/org/repo", "git.example.com:9418", transport.ProtocolV2, nil)
	if err != nil {
		t.Fatalf("FormatGitTCPRequest: %v", err)
	}

	// 1. BasePath works out-of-the-box without setting an extra boolean, and DaemonRepository.Close is called even when post-lookup admission (!ExportOK) refuses the request!
	var openedCount, closedCount atomic.Int32
	opts := defOpts
	opts.BasePath = "/srv/git"
	opts.ExportAll = false
	opts.Opener = transport.DaemonRepositoryOpenerFunc(func(_ context.Context, candidatePath string) (*transport.DaemonRepository, bool, error) {
		if candidatePath == "/srv/git/org/repo.git" {
			openedCount.Add(1)
			return &transport.DaemonRepository{
				ResolvedPath: candidatePath,
				ExportOK:     false,
				Close: func() error {
					closedCount.Add(1)
					return nil
				},
			}, true, nil
		}
		return nil, false, nil
	})

	var out bytes.Buffer
	rec, err := transport.ServeGitTCP(ctx, bytes.NewReader(frame), &out, opts, nil)
	if !errors.Is(err, transport.ErrCarrierFailure) || rec.ExportAdmitted || !rec.RefusalSent {
		t.Fatalf("ServeGitTCP(!ExportOK) = (%+v, %v), want ErrCarrierFailure with RefusalSent=true", rec, err)
	}
	if openedCount.Load() != 1 || closedCount.Load() != 1 {
		t.Fatalf("DaemonRepository lifecycle mismatch on refusal: opened=%d closed=%d", openedCount.Load(), closedCount.Load())
	}

	// 2. BasePathUnavailable == true fails preflight with ErrCarrierFailure.
	unavailOpts := opts
	unavailOpts.BasePathUnavailable = true
	if _, uErr := transport.ServeGitTCP(ctx, bytes.NewReader(frame), &bytes.Buffer{}, unavailOpts, nil); !errors.Is(uErr, transport.ErrCarrierFailure) {
		t.Fatalf("ServeGitTCP(BasePathUnavailable=true) = %v, want ErrCarrierFailure", uErr)
	}
}
