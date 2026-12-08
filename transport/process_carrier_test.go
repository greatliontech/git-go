package transport_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSSHQuotingAdapterOptionLookalikesAndVariants(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-forms",
		"REQ-carrier-ssh-command",
		"REQ-carrier-service-program",
		"REQ-carrier-ssh-version",
		"REQ-carrier-ssh-stream",
		"REQ-carrier-ssh-option",
		"REQ-carrier-ssh-permission",
		"REQ-carrier-ssh-variant",
		"REQ-carrier-ssh-adapter",
		"REQ-carrier-ssh-adapter-env",
		"REQ-carrier-address-family",
		"REQ-carrier-host",
		"REQ-architecture-plain-options",
	)

	ctx := context.Background()
	bounds := transport.DefaultCarrierBounds()

	// 1. QuoteSSHPath / FormatSSHServiceCommand / ParseSSHServiceCommand round-trip with `'` and `!`.
	cmd, err := transport.FormatSSHServiceCommand(transport.ServiceUploadPack, "", "a'b!c/repo.git")
	if err != nil || cmd != `git-upload-pack 'a'\''b'\!'c/repo.git'` {
		t.Fatalf("FormatSSHServiceCommand = (%q, %v)", cmd, err)
	}
	svc, recoveredPath, err := transport.ParseSSHServiceCommand(cmd)
	if err != nil || svc != transport.ServiceUploadPack || recoveredPath != "a'b!c/repo.git" {
		t.Fatalf("ParseSSHServiceCommand(%q) = (%q, %q, %v)", cmd, svc, recoveredPath, err)
	}

	// Reject shell injection / extra arguments / unknown commands on ParseSSHServiceCommand (`REQ-carrier-ssh-adapter`).
	for _, badCmd := range []string{
		"",
		"rm -rf '/'",
		"git-upload-pack '/repo.git' extra",
		"git-upload-pack /unquoted/repo.git",
		"git-upload-pack '/repo.git'; id",
	} {
		if _, _, err := transport.ParseSSHServiceCommand(badCmd); !errors.Is(err, transport.ErrCarrierFailure) {
			t.Fatalf("expected ErrCarrierFailure on SSH command %q, got %v", badCmd, err)
		}
	}

	// ServeSSH delivers GIT_PROTOCOL & enforces Bounds (`REQ-carrier-ssh-adapter-env`, `REQ-carrier-bounds`).
	var outBuf bytes.Buffer
	err = transport.ServeSSH(ctx, bytes.NewReader(mustPktControl(pktline.KindFlush)), &outBuf, transport.SSHServerOptions{
		CommandLine:       cmd,
		GitProtocolEnv:    "version=2:session-id=xyz",
		AuthenticatedUser: "alice",
		Bounds:            bounds,
	}, transport.ServiceHandlerFunc(func(_ context.Context, sreq transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		if sreq.Service != transport.ServiceUploadPack || sreq.RepositoryPath != "a'b!c/repo.git" || sreq.Version != transport.ProtocolV2 || sreq.AuthenticatedUser != "alice" {
			t.Errorf("unexpected ServiceServerRequest: %+v", sreq)
		}
		_, wErr := streams.Writer.Write(mustPktText("version 2"))
		return wErr
	}), nil)
	if err != nil || outBuf.Len() == 0 {
		t.Fatalf("ServeSSH failed: err=%v len=%d", err, outBuf.Len())
	}

	tinySSHBounds := bounds
	tinySSHBounds.MaxResponseBytes = 4
	err = transport.ServeSSH(ctx, bytes.NewReader(nil), &bytes.Buffer{}, transport.SSHServerOptions{
		CommandLine: cmd,
		Bounds:      tinySSHBounds,
	}, transport.ServiceHandlerFunc(func(_ context.Context, _ transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		_, wErr := streams.Writer.Write(mustPktText("version 2"))
		return wErr
	}), nil)
	var cfe *transport.CarrierFailureError
	if !errors.As(err, &cfe) || cfe.Bound != transport.CarrierLimitResponseBytes {
		t.Fatalf("expected ServeSSH exceeding MaxResponseBytes to return CarrierLimitResponseBytes, got %v", err)
	}

	// 2. Option-lookalike refusal BEFORE cancellation or program execution (`REQ-carrier-ssh-option`, `REQ-carrier-invalid-first`).
	for _, lookalike := range []string{
		"-oProxyCommand=evil:repo.git",
		"ssh://-oProxyCommand=evil/repo.git",
		"example.com:-oEvil",
		"ssh://-evil@example.com/repo.git",
	} {
		addr, aErr := transport.ParseAddressWithSyntax(lookalike, transport.PathSyntaxPOSIX)
		if aErr != nil {
			continue
		}
		if err := transport.ValidateSSHOptionLookalikes(addr); !errors.Is(err, transport.ErrCarrierFailure) {
			t.Fatalf("expected ErrCarrierFailure for SSH option lookalike %q, got %v", lookalike, err)
		}
	}

	// 3. Variant argv construction (`ssh`, `plink`, `tortoiseplink`, `simple` refusals) (`REQ-carrier-ssh-variant`).
	sshAddr, err := transport.ParseAddressWithSyntax("ssh://alice@example.com:2222/srv/repo.git", transport.PathSyntaxPOSIX)
	if err != nil {
		t.Fatalf("ParseAddressWithSyntax: %v", err)
	}
	sshArgs, sshEnv, err := transport.BuildSSHProgramArgs(sshAddr, transport.SSHVariantSSH, transport.ServiceUploadPack, "custom-upload-pack", transport.ProtocolV2, nil, transport.AddressFamilyIPv6)
	if err != nil {
		t.Fatalf("BuildSSHProgramArgs(ssh): %v", err)
	}
	if !slices.Contains(sshArgs, "-6") || !slices.Contains(sshArgs, "-p") || !slices.Contains(sshArgs, "2222") || !slices.Contains(sshArgs, "SendEnv=GIT_PROTOCOL") {
		t.Fatalf("ssh variant args missing expected flags: %v", sshArgs)
	}
	if !slices.Contains(sshEnv, "GIT_PROTOCOL=version=2") {
		t.Fatalf("ssh variant env missing GIT_PROTOCOL=version=2: %v", sshEnv)
	}

	tortoiseArgs, _, err := transport.BuildSSHProgramArgs(sshAddr, transport.SSHVariantTortoisePlink, transport.ServiceUploadPack, "", transport.ProtocolV0, nil, transport.AddressFamilyIPv4)
	if err != nil || !slices.Contains(tortoiseArgs, "-batch") || !slices.Contains(tortoiseArgs, "-P") || !slices.Contains(tortoiseArgs, "-4") {
		t.Fatalf("tortoiseplink args mismatch: (%v, %v)", tortoiseArgs, err)
	}

	// `simple` refuses port and non-all address family before invocation!
	if _, _, err := transport.BuildSSHProgramArgs(sshAddr, transport.SSHVariantSimple, transport.ServiceUploadPack, "", transport.ProtocolV0, nil, transport.AddressFamilyAll); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected simple variant to refuse explicit port, got %v", err)
	}
	portlessSSH, _ := transport.ParseAddressWithSyntax("alice@example.com:repo.git", transport.PathSyntaxPOSIX)
	if _, _, err := transport.BuildSSHProgramArgs(portlessSSH, transport.SSHVariantSimple, transport.ServiceUploadPack, "", transport.ProtocolV0, nil, transport.AddressFamilyIPv4); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected simple variant to refuse IPv4 family flag, got %v", err)
	}

	// Zero-value SSHProgramOptions{} fails preflight rather than silently rewriting Program to "ssh" (`REQ-architecture-plain-options`).
	zeroSSH := transport.NewSSHProgramCarrier(transport.SSHProgramOptions{})
	if _, err := zeroSSH.Open(ctx, transport.ServiceRequest{
		Address: portlessSSH,
		Service: transport.ServiceUploadPack,
		Bounds:  bounds,
	}); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected zero-value SSHProgramOptions to fail Open preflight, got %v", err)
	}

	// Direct SSHProgramCarrier.Open enforces URLPolicy when Origin.Kind != "" (`REQ-carrier-policy-before`).
	defOpts := transport.DefaultSSHProgramOptions()
	defOpts.Authorizer = transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) { return true, nil })
	directPolCarrier := transport.NewSSHProgramCarrier(defOpts)
	if _, err := directPolCarrier.Open(ctx, transport.ServiceRequest{
		Address:   portlessSSH,
		Service:   transport.ServiceUploadPack,
		Bounds:    bounds,
		Origin:    urlpolicy.Origin{Kind: urlpolicy.OriginSubmodule},
		URLPolicy: urlpolicy.DenyAll(),
	}); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("expected direct SSHProgramCarrier.Open with indirect Origin to enforce URLPolicy, got %v", err)
	}

	// 4. SSHProgramCarrier permission denial (`ErrProgramRefused`) vs streaming + single Wait() + nonzero exit (`ErrCarrierFailure`).
	deniedCarrier := transport.NewSSHProgramCarrier(transport.SSHProgramOptions{
		Program:    "ssh",
		Variant:    transport.SSHVariantSSH,
		Authorizer: transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) { return false, nil }),
	})
	if _, err := deniedCarrier.Open(ctx, transport.ServiceRequest{
		Address: portlessSSH,
		Service: transport.ServiceUploadPack,
		Bounds:  bounds,
	}); !errors.Is(err, transport.ErrProgramRefused) {
		t.Fatalf("expected ErrProgramRefused when ProgramAuthorizer denies SSH, got %v", err)
	}

	// Verify proc.Wait() is called at most ONCE across Read(EOF) + Close()!
	okProc := newFakeRunningProcess(0, nil)
	okProc.failSecondWait = true
	okFeedDone := make(chan struct{})
	go func() {
		defer close(okFeedDone)
		_, _ = okProc.peerStdout.Write(mustPktControl(pktline.KindFlush))
		_ = okProc.peerStdout.Close()
	}()
	singleWaitCarrier := transport.NewSSHProgramCarrier(transport.SSHProgramOptions{
		Program:    "ssh",
		Variant:    transport.SSHVariantSSH,
		Authorizer: transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) { return true, nil }),
		Streamer: transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
			return okProc, nil
		}),
	})
	okConv, err := singleWaitCarrier.Open(ctx, transport.ServiceRequest{
		Address: portlessSSH,
		Service: transport.ServiceUploadPack,
		Bounds:  bounds,
	})
	if err != nil {
		t.Fatalf("singleWaitCarrier.Open: %v", err)
	}
	if _, err := io.ReadAll(okConv.Advertisement()); err != nil {
		t.Fatalf("ReadAll(okConv): %v", err)
	}
	<-okFeedDone
	if err := okConv.Close(); err != nil {
		t.Fatalf("okConv.Close after EOF failed (double Wait?): %v", err)
	}

	evCol := &eventCollector{}
	fakeProc := newFakeRunningProcess(128, []byte("Permission denied (publickey).\n"))
	_ = fakeProc.peerStdout.Close()
	failExitCarrier := transport.NewSSHProgramCarrier(transport.SSHProgramOptions{
		Program:    "ssh",
		Variant:    transport.SSHVariantSSH,
		Authorizer: transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) { return true, nil }),
		Streamer: transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
			return fakeProc, nil
		}),
	})
	conv, err := failExitCarrier.Open(ctx, transport.ServiceRequest{
		Address: portlessSSH,
		Service: transport.ServiceUploadPack,
		Bounds:  bounds,
		Events:  evCol,
	})
	if err != nil {
		t.Fatalf("SSHProgramCarrier.Open: %v", err)
	}
	if err := conv.Close(); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected nonzero SSH exit to surface as ErrCarrierFailure on Close, got %v", err)
	}
	if evs := evCol.snapshot(); len(evs) == 0 || evs[0].Kind != transport.EventProgramMessage {
		t.Fatalf("expected SSH stderr delivered as EventProgramMessage, got %+v", evs)
	}

	rapid.Check(t, func(rt *rapid.T) {
		rawPath := rapid.StringMatching(`[A-Za-z0-9_/'! .-]{1,32}`).Draw(rt, "rawPath")
		formatted, fErr := transport.FormatSSHServiceCommand(transport.ServiceReceivePack, "", rawPath)
		if fErr != nil {
			rt.Fatalf("FormatSSHServiceCommand(%q): %v", rawPath, fErr)
		}
		gotSvc, gotPath, pErr := transport.ParseSSHServiceCommand(formatted)
		if pErr != nil || gotSvc != transport.ServiceReceivePack || gotPath != rawPath {
			rt.Fatalf("SSH quoting round-trip (%q) -> %q -> (%q, %q, %v)", rawPath, formatted, gotSvc, gotPath, pErr)
		}
	})
}

func TestExtAndFDCarriers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ext-fd-selection",
		"REQ-carrier-ext-command",
		"REQ-carrier-ext-request",
		"REQ-carrier-ext-position",
		"REQ-carrier-ext-program",
		"REQ-carrier-fd-address",
		"REQ-carrier-fd-streams",
		"REQ-carrier-fd-ownership",
	)

	ctx := context.Background()
	bounds := transport.DefaultCarrierBounds()

	// 1. ParseExtAddress: `% `, `%%`, `%s`, `%S`, interior double space -> empty arg, trailing single space -> no empty arg, `%G`, `%V`!
	extCmd, err := transport.ParseExtAddress("my-ssh  %s %S %G/repo% path.git %Vvhost.example.com arg%%1 ", transport.ServiceUploadPack)
	if err != nil {
		t.Fatalf("ParseExtAddress: %v", err)
	}
	if extCmd.Program != "my-ssh" || !slices.Equal(extCmd.Args, []string{"", "upload-pack", "git-upload-pack", "arg%1"}) {
		t.Fatalf("ParseExtAddress args = %#v (prog=%q)", extCmd.Args, extCmd.Program)
	}
	if !extCmd.HasGitPath || extCmd.GitPath != "/repo path.git" || !extCmd.HasGitVHost || extCmd.GitVHost != "vhost.example.com" {
		t.Fatalf("ParseExtAddress %%G/%%V mismatch: %+v", extCmd)
	}

	// `%G` or `%V` NOT at beginning of argument -> ErrCarrierFailure (`REQ-carrier-ext-position`).
	for _, badExt := range []string{"cmd foo%G/bar", "cmd foo%Vhost", "cmd bad%xescape", "cmd trailing%"} {
		if _, err := transport.ParseExtAddress(badExt, transport.ServiceUploadPack); !errors.Is(err, transport.ErrCarrierFailure) {
			t.Fatalf("expected ErrCarrierFailure for ext address %q, got %v", badExt, err)
		}
	}

	// ExtCarrier sets GIT_EXT_SERVICE + GIT_EXT_SERVICE_NOPREFIX, strips GIT_PROTOCOL, and sends `%G`/`%V` frame!
	proc := newFakeRunningProcess(0, nil)
	_ = proc.peerStdout.Close()
	stdinCh := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(proc.peerStdin)
		stdinCh <- data
	}()
	var capturedEnv []string
	extCarrier := transport.NewExtCarrier(transport.ExtCarrierOptions{
		BaseEnv:    []string{"GIT_PROTOCOL=version=2", "KEEP=1"},
		Authorizer: transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) { return true, nil }),
		Streamer: transport.ProcessStreamerFunc(func(_ context.Context, req transport.ProcessRequest) (transport.RunningProcess, error) {
			capturedEnv = slices.Clone(req.Env)
			return proc, nil
		}),
	})
	extConv, err := extCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress("ext::tunnel %G/repo.git %Vgit.example.com"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
	})
	if err != nil {
		t.Fatalf("ExtCarrier.Open: %v", err)
	}
	if slices.Contains(capturedEnv, "GIT_PROTOCOL=version=2") ||
		!slices.Contains(capturedEnv, "GIT_EXT_SERVICE=git-upload-pack") ||
		!slices.Contains(capturedEnv, "GIT_EXT_SERVICE_NOPREFIX=upload-pack") {
		t.Fatalf("ExtCarrier child env mismatch: %v", capturedEnv)
	}
	_ = extConv.Close()
	sentReq := <-stdinCh
	if !bytes.Contains(sentReq, []byte("git-upload-pack /repo.git\x00host=git.example.com\x00")) {
		t.Fatalf("ExtCarrier initial %%G/%%V packet mismatch: %q", sentReq)
	}

	// 2. ParseFDAddress & FDCarrier ownership (borrowed streams stay open even on IdleTimeout; OwnedCloser closes).
	inFD, outFD, bidi, err := transport.ParseFDAddress(" 3/socket")
	if err != nil || inFD != 3 || outFD != 3 || !bidi {
		t.Fatalf("ParseFDAddress(3/socket) = (%d, %d, %v, %v)", inFD, outFD, bidi, err)
	}
	inFD, outFD, bidi, err = transport.ParseFDAddress("+4,5/pipes")
	if err != nil || inFD != 4 || outFD != 5 || bidi {
		t.Fatalf("ParseFDAddress(+4,5/pipes) = (%d, %d, %v, %v)", inFD, outFD, bidi, err)
	}
	for _, badFD := range []string{"", "-1", "3,-2", "abc", "3:4"} {
		if _, _, _, err := transport.ParseFDAddress(badFD); !errors.Is(err, transport.ErrCarrierFailure) {
			t.Fatalf("expected ErrCarrierFailure for fd::%s, got %v", badFD, err)
		}
	}

	var borrowedClosed atomic.Bool
	var ownedClosed atomic.Bool
	borrowedBlocker := &borrowedBlockingReadCloser{
		unblock: make(chan struct{}),
		onClose: func() { borrowedClosed.Store(true) },
	}
	defer close(borrowedBlocker.unblock)
	borrowedW := &trackingWriteCloser{onClose: func() { borrowedClosed.Store(true) }}
	ownedC := closerFunc(func() error { ownedClosed.Store(true); return nil })
	fdCarrier := transport.NewFDResolverCarrier(transport.FDResolverFunc(func(_ context.Context, rFD, wFD int, isBidi bool) (transport.FDStreamEndpoint, error) {
		if rFD != 7 || wFD != 8 || isBidi {
			t.Errorf("unexpected resolved FDs (%d, %d, %v)", rFD, wFD, isBidi)
		}
		return transport.FDStreamEndpoint{
			Reader:      borrowedBlocker,
			Writer:      borrowedW,
			OwnedCloser: ownedC,
		}, nil
	}))
	shortIdleBounds := bounds
	shortIdleBounds.IdleTimeout = 20 * time.Millisecond
	shortIdleBounds.MaxRequestBytes = 8
	fdConv, err := fdCarrier.Open(ctx, transport.ServiceRequest{
		Address: transport.MustParseAddress("fd::7,8/test"),
		Service: transport.ServiceUploadPack,
		Bounds:  shortIdleBounds,
	})
	if err != nil {
		t.Fatalf("FDCarrier.Open: %v", err)
	}
	// MaxRequestBytes enforced on FDCarrier!
	if _, err := fdConv.Writer().Write([]byte("0123456789")); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected FDCarrier write exceeding MaxRequestBytes to fail with ErrCarrierFailure, got %v", err)
	}
	// Borrowed ReadCloser must NOT be closed when IdleTimeout fires!
	if _, err := fdConv.Reader().Read(make([]byte, 4)); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected FDCarrier read IdleTimeout ErrCarrierFailure, got %v", err)
	}
	if borrowedClosed.Load() {
		t.Fatalf("FDCarrier closed borrowed caller stream on IdleTimeout!")
	}
	if err := fdConv.Close(); err != nil {
		t.Fatalf("fdConv.Close: %v", err)
	}
	if borrowedClosed.Load() || !ownedClosed.Load() {
		t.Fatalf("FD ownership violated: borrowedClosed=%v (want false), ownedClosed=%v (want true)", borrowedClosed.Load(), ownedClosed.Load())
	}
}

type borrowedBlockingReadCloser struct {
	unblock chan struct{}
	onClose func()
}

func (b *borrowedBlockingReadCloser) Read(_ []byte) (int, error) {
	<-b.unblock
	return 0, io.EOF
}

func (b *borrowedBlockingReadCloser) Close() error {
	if b.onClose != nil {
		b.onClose()
	}
	select {
	case <-b.unblock:
	default:
		close(b.unblock)
	}
	return nil
}

type trackingWriteCloser struct {
	buf     bytes.Buffer
	onClose func()
}

func (t *trackingWriteCloser) Write(p []byte) (int, error) { return t.buf.Write(p) }
func (t *trackingWriteCloser) Close() error {
	if t.onClose != nil {
		t.onClose()
	}
	return nil
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

type customWaitProc struct {
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	waitFn  func() (int, error)
	closeFn func() error
}

func (p *customWaitProc) Stdin() io.WriteCloser { return p.stdin }
func (p *customWaitProc) Stdout() io.ReadCloser { return p.stdout }
func (p *customWaitProc) Stderr() []byte        { return nil }
func (p *customWaitProc) Wait() (int, error)    { return p.waitFn() }
func (p *customWaitProc) Close() error          { return p.closeFn() }

type blockingOnlyReader struct {
	unblock <-chan struct{}
}

func (b *blockingOnlyReader) Read(_ []byte) (int, error) {
	<-b.unblock
	return 0, io.EOF
}

func TestStreamProtocolIdleVsCarrierIdleAndSSHProbeDrain(t *testing.T) {
	t.Parallel()
	stipulate.Covers(
		t,
		"REQ-protocol-limit-idle",
		"REQ-protocol-outcomes",
		"REQ-carrier-ssh-variant",
		"REQ-carrier-idle",
		"REQ-carrier-cancel",
		"REQ-operations-nothing-outlives",
	)

	ctx := context.Background()
	bounds := transport.DefaultCarrierBounds()
	bounds.IdleTimeout = 2 * time.Second

	shortWireLim := transport.DefaultWireLimits()
	shortWireLim.IdleTimeout = 25 * time.Millisecond

	// 1. Protocol WireLimits.IdleTimeout < CarrierBounds.IdleTimeout over FDCarrier returns ErrProtocol (LimitIdle), NOT ErrCarrierFailure!
	unblockFD := make(chan struct{})
	defer close(unblockFD)
	fdCarrier := transport.NewFDCarrier(transport.FDStreamEndpoint{
		Reader: &blockingOnlyReader{unblock: unblockFD},
		Writer: &bytes.Buffer{},
	})
	fdConv, err := fdCarrier.Open(ctx, transport.ServiceRequest{
		Service: transport.ServiceUploadPack,
		Bounds:  bounds,
	})
	if err != nil {
		t.Fatalf("FDCarrier.Open: %v", err)
	}
	defer func() { _ = fdConv.Close() }()
	fdRd, err := transport.NewProtocolReader(fdConv.Reader(), transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "adv", shortWireLim)
	if err != nil {
		t.Fatalf("NewProtocolReader(fd): %v", err)
	}
	_, err = transport.ReadV0Advertisement(ctx, fdRd, transport.ServiceUploadPack, transport.ProtocolV0, 0, shortWireLim)
	var perr *transport.ProtocolError
	if !errors.As(err, &perr) || perr.Limit != transport.LimitIdle || errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("ReadV0Advertisement(fd short WireLimits.IdleTimeout) = %v, want *ProtocolError(LimitIdle) and not ErrCarrierFailure", err)
	}

	// 2. Protocol WireLimits.IdleTimeout < CarrierBounds.IdleTimeout over ServeSSH returns ErrProtocol (LimitIdle)!
	unblockSSH := make(chan struct{})
	defer close(unblockSSH)
	sshErr := transport.ServeSSH(ctx, &blockingOnlyReader{unblock: unblockSSH}, &bytes.Buffer{}, transport.SSHServerOptions{
		CommandLine: "git-upload-pack '/repo.git'",
		Bounds:      bounds,
	}, transport.ServiceHandlerFunc(func(sCtx context.Context, _ transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		rd, rErr := transport.NewProtocolReader(streams.Reader, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "request", shortWireLim)
		if rErr != nil {
			return rErr
		}
		_, pktErr := rd.ReadPacket(sCtx)
		return pktErr
	}), nil)
	var pktPer *pktline.ProtocolError
	if !errors.As(sshErr, &pktPer) || pktPer.Limit != pktline.LimitIdle || errors.Is(sshErr, transport.ErrCarrierFailure) {
		t.Fatalf("ServeSSH(short WireLimits.IdleTimeout) = %v, want *pktline.ProtocolError(LimitIdle)", sshErr)
	}

	// 3. SSHProgramCarrier `-G` probe drains large (>128KiB) stdout without deadlocking, and honors cancellation during `-G` probe without spawning a second process!
	var spawnCount atomic.Int32
	largeConfig := bytes.Repeat([]byte("hostname example.com\nport 22\n"), 8192)
	sshOpts := transport.DefaultSSHProgramOptions()
	sshOpts.Program = "custom-wrapper-bin"
	sshOpts.Variant = transport.SSHVariantAuto
	sshOpts.Authorizer = transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) { return true, nil })
	sshOpts.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, req transport.ProcessRequest) (transport.RunningProcess, error) {
		n := spawnCount.Add(1)
		inClient, inProc := pktline.NewMemoryPipe()
		outClient, outProc := pktline.NewMemoryPipe()
		var bgWG sync.WaitGroup
		if slices.Contains(req.Args, "-G") {
			bgWG.Add(1)
			go func() {
				defer bgWG.Done()
				_, _ = outProc.Write(largeConfig)
				_ = outProc.Close()
			}()
		} else {
			_ = outProc.Close()
		}
		if false {
			bgWG.Wait()
		}
		return &customWaitProc{
			stdin:  inClient,
			stdout: outClient,
			waitFn: func() (int, error) {
				bgWG.Wait()
				if n == 1 {
					return 0, nil
				}
				return 0, nil
			},
			closeFn: func() error {
				_ = inClient.Close()
				_ = inProc.Close()
				_ = outClient.Close()
				_ = outProc.Close()
				bgWG.Wait()
				return nil
			},
		}, nil
	})
	sshCarrier := transport.NewSSHProgramCarrier(sshOpts)
	sshConv, err := sshCarrier.Open(ctx, transport.ServiceRequest{
		Address: transport.MustParseAddress("ssh://git@example.com:2222/repo.git"),
		Service: transport.ServiceUploadPack,
		Bounds:  bounds,
	})
	if err != nil {
		t.Fatalf("SSHProgramCarrier.Open(large -G output): %v", err)
	}
	_ = sshConv.Close()

	// Cancellation during `-G` probe returns context.Canceled immediately without spawning the service process!
	var cancelProbeSpawns atomic.Int32
	cancelProbeCtx, cancelProbe := context.WithCancel(ctx)
	cancelOpts := sshOpts
	cancelOpts.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		cancelProbeSpawns.Add(1)
		inClient, inProc := pktline.NewMemoryPipe()
		outClient, outProc := pktline.NewMemoryPipe()
		closedCh := make(chan struct{})
		var once sync.Once
		cancelProbe()
		return &customWaitProc{
			stdin:  inClient,
			stdout: outClient,
			waitFn: func() (int, error) {
				<-closedCh
				return 1, errors.New("killed")
			},
			closeFn: func() error {
				once.Do(func() { close(closedCh) })
				_ = inClient.Close()
				_ = inProc.Close()
				_ = outClient.Close()
				_ = outProc.Close()
				return nil
			},
		}, nil
	})
	cancelCarrier := transport.NewSSHProgramCarrier(cancelOpts)
	_, err = cancelCarrier.Open(cancelProbeCtx, transport.ServiceRequest{
		Address: transport.MustParseAddress("ssh://git@example.com/repo.git"),
		Service: transport.ServiceUploadPack,
		Bounds:  bounds,
	})
	if !errors.Is(err, context.Canceled) || cancelProbeSpawns.Load() != 1 {
		t.Fatalf("cancelled -G probe = (%v, spawns=%d), want (context.Canceled, 1)", err, cancelProbeSpawns.Load())
	}
	_ = strings.TrimSpace("")
}

func TestSSHCustomCommandFormatParseAndProgramOpener(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-command",
		"REQ-carrier-ssh-option",
		"REQ-carrier-ssh-permission",
	)

	ctx := context.Background()
	cmd, err := transport.FormatSSHCustomCommand("git-lfs-authenticate", "org/o'hare!repo.git", "upload")
	if err != nil {
		t.Fatalf("FormatSSHCustomCommand: %v", err)
	}
	want := "git-lfs-authenticate 'org/o'\\''hare'\\!'repo.git' upload"
	if cmd != want {
		t.Fatalf("FormatSSHCustomCommand = %q, want %q", cmd, want)
	}
	prog, repoPath, args, err := transport.ParseSSHCustomCommand(cmd, "git-lfs-authenticate", "git-lfs-transfer")
	if err != nil || prog != "git-lfs-authenticate" || repoPath != "org/o'hare!repo.git" || !slices.Equal(args, []string{"upload"}) {
		t.Fatalf("ParseSSHCustomCommand(%q) = (%q, %q, %v, %v)", cmd, prog, repoPath, args, err)
	}

	if _, err := transport.FormatSSHCustomCommand("git-lfs-authenticate", "repo.git", "upload;id"); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("FormatSSHCustomCommand(shell metachar) = %v, want ErrCarrierFailure", err)
	}
	if _, _, _, err := transport.ParseSSHCustomCommand("git-lfs-authenticate 'repo.git' upload;id", "git-lfs-authenticate"); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("ParseSSHCustomCommand(shell metachar) = %v, want ErrCarrierFailure", err)
	}

	var nilOpener transport.SSHCommandOpenerFunc
	if _, err := nilOpener.OpenSSHCommand(ctx, transport.SSHCommandRequest{}); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("nil SSHCommandOpenerFunc = %v, want ErrCarrierFailure", err)
	}

	// Option-lookalike refusal precedes cancellation and program permission on OpenSSHCommand.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	opts := transport.DefaultSSHProgramOptions()
	carrier := transport.NewSSHProgramCarrier(opts)
	_, err = carrier.OpenSSHCommand(cancelledCtx, transport.SSHCommandRequest{
		Address: transport.MustParseAddress("ssh://-oProxyCommand=bad/repo.git"),
		Program: "git-lfs-authenticate",
		Args:    []string{"download"},
		Bounds:  transport.DefaultCarrierBounds(),
	})
	if !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("OpenSSHCommand(option-lookalike) = %v, want ErrCarrierFailure before context.Canceled", err)
	}

	// Program permission refusal on OpenSSHCommand.
	_, err = carrier.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address: transport.MustParseAddress("ssh://git@example.com:2222/org/repo.git"),
		Program: "git-lfs-authenticate",
		Args:    []string{"download"},
		Bounds:  transport.DefaultCarrierBounds(),
	})
	if !errors.Is(err, transport.ErrProgramRefused) {
		t.Fatalf("OpenSSHCommand(no authorizer) = %v, want ErrProgramRefused", err)
	}

	// Authorized OpenSSHCommand invokes expected argv without GIT_PROTOCOL override.
	var captured transport.ProcessRequest
	opts.Authorizer = transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) { return true, nil })
	opts.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, req transport.ProcessRequest) (transport.RunningProcess, error) {
		captured = req
		inClient, inProc := pktline.NewMemoryPipe()
		_ = inProc.Close()
		outClient := io.NopCloser(strings.NewReader(`{"href":"https://lfs.example.com/org/repo.git/info/lfs"}`))
		return &customWaitProc{
			stdin:   inClient,
			stdout:  outClient,
			waitFn:  func() (int, error) { return 0, nil },
			closeFn: func() error { _ = inClient.Close(); _ = outClient.Close(); return nil },
		}, nil
	})
	authCarrier := transport.NewSSHProgramCarrier(opts)
	conv, err := authCarrier.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address: transport.MustParseAddress("ssh://git@example.com:2222/org/repo.git"),
		Program: "git-lfs-authenticate",
		Args:    []string{"download"},
		Bounds:  transport.DefaultCarrierBounds(),
	})
	if err != nil {
		t.Fatalf("OpenSSHCommand: %v", err)
	}
	body, err := io.ReadAll(conv.Reader())
	_ = conv.Close()
	if err != nil || !strings.Contains(string(body), "lfs.example.com") {
		t.Fatalf("OpenSSHCommand read = (%q, %v)", body, err)
	}
	wantArgs := []string{"-p", "2222", "git@example.com", "git-lfs-authenticate '/org/repo.git' download"}
	if !slices.Equal(captured.Args, wantArgs) {
		t.Fatalf("OpenSSHCommand args = %v, want %v", captured.Args, wantArgs)
	}
}

type trackedNonDeadlinePipeWriter struct {
	w        io.WriteCloser
	inFlight atomic.Int32
}

func (t *trackedNonDeadlinePipeWriter) Write(p []byte) (int, error) {
	t.inFlight.Add(1)
	defer t.inFlight.Add(-1)
	return t.w.Write(p)
}

func (t *trackedNonDeadlinePipeWriter) Close() error {
	return t.w.Close()
}

func TestServeSSHNonDeadlinePipeCancellationJoinsAdapters(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-operations-nothing-outlives")

	ctx := context.Background()
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	trackedR := &trackedNonDeadlineReadCloser{r: pr}

	outR, outW := io.Pipe()
	defer func() { _ = outR.Close() }()
	trackedW := &trackedNonDeadlinePipeWriter{w: outW}

	bounds := transport.DefaultCarrierBounds()
	bounds.IdleTimeout = 5 * time.Minute

	var wg sync.WaitGroup
	// 1. Blocked Read over non-deadline io.Pipe joins in-flight goroutine on cancellation before ServeSSH returns.
	readCtx, cancelRead := context.WithCancel(ctx)
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(20 * time.Millisecond)
		cancelRead()
	}()
	rErr := transport.ServeSSH(readCtx, trackedR, &bytes.Buffer{}, transport.SSHServerOptions{
		CommandLine: "git-upload-pack '/repo.git'",
		Bounds:      bounds,
	}, transport.ServiceHandlerFunc(func(sCtx context.Context, _ transport.ServiceServerRequest, s *transport.ServiceStreams) error {
		rd, err := transport.NewProtocolReader(s.Reader, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "request", transport.DefaultWireLimits())
		if err != nil {
			return err
		}
		_, pktErr := rd.ReadPacket(sCtx)
		return pktErr
	}), nil)
	wg.Wait()
	if !errors.Is(rErr, context.Canceled) {
		t.Fatalf("ServeSSH cancelled read = %v, want context.Canceled", rErr)
	}
	if rem := trackedR.inFlight.Load(); rem != 0 {
		t.Fatalf("ServeSSH returned with %d in-flight Read goroutines still running", rem)
	}

	// 2. Blocked Write over unbuffered non-deadline io.Pipe joins in-flight goroutine on cancellation before ServeSSH returns.
	writeCtx, cancelWrite := context.WithCancel(ctx)
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(20 * time.Millisecond)
		cancelWrite()
	}()
	wErr := transport.ServeSSH(writeCtx, bytes.NewReader(nil), trackedW, transport.SSHServerOptions{
		CommandLine: "git-upload-pack '/repo.git'",
		Bounds:      bounds,
	}, transport.ServiceHandlerFunc(func(sCtx context.Context, _ transport.ServiceServerRequest, s *transport.ServiceStreams) error {
		wr, err := transport.NewProtocolWriter(s.Writer, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "adv", transport.DefaultWireLimits())
		if err != nil {
			return err
		}
		_, wErr := wr.WriteData(sCtx, bytes.Repeat([]byte("a"), 1024))
		return wErr
	}), nil)
	wg.Wait()
	if !errors.Is(wErr, context.Canceled) {
		t.Fatalf("ServeSSH cancelled write = %v, want context.Canceled", wErr)
	}
	if rem := trackedW.inFlight.Load(); rem != 0 {
		t.Fatalf("ServeSSH returned with %d in-flight Write goroutines still running", rem)
	}
}

func TestNewFDCarrierOneShotLifecycleAndPreflightCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	bounds := transport.DefaultCarrierBounds()

	// 1. Unopened NewFDCarrier.Close() closes OwnedCloser without closing borrowed Reader/Writer.
	var borrowedClosed, ownedClosed atomic.Int32
	borrowedR := &borrowedBlockingReadCloser{
		unblock: make(chan struct{}),
		onClose: func() { borrowedClosed.Add(1) },
	}
	close(borrowedR.unblock)
	borrowedW := &trackingWriteCloser{onClose: func() { borrowedClosed.Add(1) }}

	unopened := transport.NewFDCarrier(transport.FDStreamEndpoint{
		Reader:      borrowedR,
		Writer:      borrowedW,
		OwnedCloser: closerFunc(func() error { ownedClosed.Add(1); return nil }),
	})
	if err := unopened.Close(); err != nil {
		t.Fatalf("unopened FDCarrier.Close: %v", err)
	}
	if err := unopened.Close(); err != nil {
		t.Fatalf("second unopened FDCarrier.Close: %v", err)
	}
	if ownedClosed.Load() != 1 || borrowedClosed.Load() != 0 {
		t.Fatalf("unopened Close: ownedClosed=%d (want 1) borrowedClosed=%d (want 0)", ownedClosed.Load(), borrowedClosed.Load())
	}

	// 2. Open failing SchemePolicy closes OwnedCloser instead of leaking it.
	var deniedOwnedClosed atomic.Int32
	deniedCarrier := transport.NewFDCarrier(transport.FDStreamEndpoint{
		Reader:      bytes.NewReader(nil),
		Writer:      &bytes.Buffer{},
		OwnedCloser: closerFunc(func() error { deniedOwnedClosed.Add(1); return nil }),
	})
	if _, err := deniedCarrier.Open(ctx, transport.ServiceRequest{
		Service:      transport.ServiceUploadPack,
		Bounds:       bounds,
		SchemePolicy: transport.AllowSchemes("https"), // denies "fd"
	}); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("Open(SchemePolicy deny) = %v, want ErrCarrierFailure", err)
	}
	if deniedOwnedClosed.Load() != 1 {
		t.Fatalf("denied Open leaked OwnedCloser: closed=%d, want 1", deniedOwnedClosed.Load())
	}

	// 3. One-shot NewFDCarrier rejects a second Open without reusing exhausted stream or double-closing OwnedCloser.
	var oneShotOwnedClosed atomic.Int32
	oneShot := transport.NewFDCarrier(transport.FDStreamEndpoint{
		Reader:      bytes.NewReader(mustPktControl(pktline.KindFlush)),
		Writer:      &bytes.Buffer{},
		OwnedCloser: closerFunc(func() error { oneShotOwnedClosed.Add(1); return nil }),
	})
	conv1, err := oneShot.Open(ctx, transport.ServiceRequest{
		Service: transport.ServiceUploadPack,
		Bounds:  bounds,
	})
	if err != nil {
		t.Fatalf("first oneShot.Open: %v", err)
	}
	// Calling oneShot.Close() after Open transferred ownership must not close OwnedCloser early.
	if err := oneShot.Close(); err != nil || oneShotOwnedClosed.Load() != 0 {
		t.Fatalf("oneShot.Close after Open closed OwnedCloser prematurely: err=%v count=%d", err, oneShotOwnedClosed.Load())
	}
	if err := conv1.Close(); err != nil {
		t.Fatalf("conv1.Close: %v", err)
	}
	if oneShotOwnedClosed.Load() != 1 {
		t.Fatalf("conv1.Close count = %d, want 1", oneShotOwnedClosed.Load())
	}
	if _, err := oneShot.Open(ctx, transport.ServiceRequest{
		Service: transport.ServiceUploadPack,
		Bounds:  bounds,
	}); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("second oneShot.Open = %v, want ErrCarrierFailure", err)
	}
	if oneShotOwnedClosed.Load() != 1 {
		t.Fatalf("second Open double-closed OwnedCloser: count=%d", oneShotOwnedClosed.Load())
	}

	// 4. Context cancelled inside URLPolicy right before ResolveFD still closes OwnedCloser via abortUnopened!
	var midCancelOwnedClosed atomic.Int32
	midCancelCtx, cancelMid := context.WithCancel(ctx)
	defer cancelMid()
	midCancelCarrier := transport.NewFDCarrier(transport.FDStreamEndpoint{
		Reader:      bytes.NewReader(nil),
		Writer:      &bytes.Buffer{},
		OwnedCloser: closerFunc(func() error { midCancelOwnedClosed.Add(1); return nil }),
	})
	if _, err := midCancelCarrier.Open(midCancelCtx, transport.ServiceRequest{
		Address:      transport.MustParseAddress("fd::1"),
		Service:      transport.ServiceUploadPack,
		Bounds:       bounds,
		Origin:       urlpolicy.Origin{Kind: urlpolicy.OriginSubmodule},
		SchemePolicy: transport.AllowSchemes("fd"),
		URLPolicy: urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error {
			cancelMid()
			return nil
		}),
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open(mid-policy cancel) = %v, want context.Canceled", err)
	}
	if midCancelOwnedClosed.Load() != 1 {
		t.Fatalf("mid-Open cancel leaked OwnedCloser: closed=%d, want 1", midCancelOwnedClosed.Load())
	}
}
