package ssh_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/transport"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/stipulator/stipulate"
	gossh "golang.org/x/crypto/ssh"
)

type principalKey struct{}

type blackholeWriteConn struct {
	net.Conn
	blockWrites atomic.Bool
	closeOnce   sync.Once
	closedCh    chan struct{}
}

func newBlackholeWriteConn(c net.Conn) *blackholeWriteConn {
	return &blackholeWriteConn{
		Conn:     c,
		closedCh: make(chan struct{}),
	}
}

func (c *blackholeWriteConn) Write(p []byte) (int, error) {
	if c.blockWrites.Load() {
		<-c.closedCh
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(p)
}

func (c *blackholeWriteConn) Close() error {
	c.closeOnce.Do(func() { close(c.closedCh) })
	return c.Conn.Close()
}

func TestServeConnForgeMultiplexingPermissionsSessionLimitsAndGracefulDrain(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-forms",
		"REQ-carrier-ssh-stream",
		"REQ-carrier-invalid-first",
	)

	ctx := context.Background()
	hostSigner := mustGenSigner(t)
	clientSigner := mustGenSigner(t)

	// 1. Preflight validation ahead of cancelled context (`REQ-carrier-invalid-first`).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	c1, c2 := net.Pipe()
	defer func() {
		_ = c1.Close()
		_ = c2.Close()
	}()
	srvCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			if string(key.Marshal()) == string(clientSigner.PublicKey().Marshal()) {
				return &gossh.Permissions{
					CriticalOptions: map[string]string{"source-address": "127.0.0.0/8,::1/128"},
					Extensions:      map[string]string{"account_id": "user-42", "scopes": "repo:write"},
				}, nil
			}
			return nil, errors.New("unauthorized")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	if def := tssh.DefaultServerConnOptions(); def.DrainTimeout != tssh.DefaultDrainTimeout || def.MaxConcurrentSessions != tssh.DefaultMaxConcurrentSessions {
		t.Fatalf("DefaultServerConnOptions() = %+v", def)
	}

	for _, bad := range []tssh.ServerConnOptions{
		{ServerConfig: nil, Bounds: transport.DefaultCarrierBounds(), MaxConcurrentSessions: 1, Handler: tssh.SessionHandlerFunc(func(context.Context, *tssh.SessionContext) (uint32, error) { return 0, nil })},
		{ServerConfig: srvCfg, Bounds: transport.DefaultCarrierBounds(), MaxConcurrentSessions: 1, Handler: nil},
		{ServerConfig: srvCfg, Bounds: transport.DefaultCarrierBounds(), MaxConcurrentSessions: 1, Handler: tssh.SessionHandlerFunc(nil)},
		{ServerConfig: srvCfg, Bounds: transport.DefaultCarrierBounds(), MaxConcurrentSessions: 0, Handler: tssh.SessionHandlerFunc(func(context.Context, *tssh.SessionContext) (uint32, error) { return 0, nil })},
		{ServerConfig: srvCfg, Bounds: transport.DefaultCarrierBounds(), MaxConcurrentSessions: -1, Handler: tssh.SessionHandlerFunc(func(context.Context, *tssh.SessionContext) (uint32, error) { return 0, nil })},
		{ServerConfig: srvCfg, Bounds: transport.DefaultCarrierBounds(), MaxConcurrentSessions: 1, DrainTimeout: -time.Second, Handler: tssh.SessionHandlerFunc(func(context.Context, *tssh.SessionContext) (uint32, error) { return 0, nil })},
	} {
		if err := tssh.ServeConn(cancelledCtx, c1, bad); !errors.Is(err, transport.ErrCarrierFailure) || errors.Is(err, context.Canceled) {
			t.Fatalf("ServeConn(bad preflight) = %v, want ErrCarrierFailure ahead of context.Canceled", err)
		}
	}

	// 2. Multiplexed :22 Forge connection:
	//    - OnHandshake inspects ConnMetadata.Permissions (defensively cloned) and injects principal into ctx
	//    - AcceptedEnv passes GIT_PROTOCOL & X_FORGE_TOKEN while rejecting unlisted env vars
	//    - SessionShell handles `ssh -T git@forge` (and records PTYRequested on `pty-req`)
	//    - SessionExec handles custom commands AND drains out-of-band `chReqs` during long-running execution without stalling
	//    - MaxConcurrentSessions=2 rejects a 3rd concurrent channel with gossh.ResourceShortage!
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var srvWg sync.WaitGroup
	defer func() {
		_ = ln.Close()
		srvWg.Wait()
	}()

	holdBlock := make(chan struct{})
	var holdStarted atomic.Int32
	allHeldReady := make(chan struct{})

	srvWg.Add(1)
	go func() {
		defer srvWg.Done()
		var connWg sync.WaitGroup
		defer connWg.Wait()
		for {
			sConn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			connWg.Add(1)
			go func(raw net.Conn) {
				defer connWg.Done()
				defer func() { _ = raw.Close() }()
				opts := tssh.DefaultServerConnOptions()
				opts.ServerConfig = srvCfg
				opts.AcceptedEnv = []string{"GIT_PROTOCOL", "X_FORGE_TOKEN"}
				opts.MaxConcurrentSessions = 2
				opts.OnHandshake = func(hCtx context.Context, meta tssh.ConnMetadata) (context.Context, error) {
					if meta.Permissions == nil || meta.Permissions.Extensions["account_id"] != "user-42" || len(meta.SessionID) == 0 {
						return nil, errors.New("missing ConnMetadata permissions or SessionID")
					}
					// Mutate our copy to prove defensive cloning across sessions!
					meta.Permissions.Extensions["account_id"] = "mutated-in-handshake"
					return context.WithValue(hCtx, principalKey{}, "principal:user-42"), nil
				}
				opts.Handler = tssh.SessionHandlerFunc(func(sCtx context.Context, sess *tssh.SessionContext) (uint32, error) {
					principal, _ := sCtx.Value(principalKey{}).(string)
					acct := ""
					if sess.Conn.Permissions != nil {
						acct = sess.Conn.Permissions.Extensions["account_id"]
						sess.Conn.Permissions.Extensions["account_id"] = "mutated-in-session"
					}
					switch sess.Kind {
					case tssh.SessionShell:
						_, _ = sess.Channel.Write([]byte("Hi " + acct + " (" + principal + ") pty=" + boolStr(sess.PTYRequested) + "\n"))
						return 0, nil
					case tssh.SessionExec:
						if sess.Command == "hold-slot" {
							if holdStarted.Add(1) == 2 {
								close(allHeldReady)
							}
							<-holdBlock
							_, _ = sess.Channel.Write([]byte("released\n"))
							return 0, nil
						}
						_, _ = sess.Channel.Write([]byte("exec:" + sess.Command + ":env=" + sess.Env["X_FORGE_TOKEN"] + ":ignored=" + sess.Env["UNLISTED"] + "\n"))
						return 0, nil
					default:
						return 1, errors.New("unknown session kind")
					}
				})
				_ = tssh.ServeConn(ctx, raw, opts)
			}(sConn)
		}
	}()

	rawCli, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawCli.Close() }()
	cliConn, chans, reqs, err := gossh.NewClientConn(rawCli, ln.Addr().String(), &gossh.ClientConfig{
		User:            "git",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(clientSigner)},
		HostKeyCallback: gossh.FixedHostKey(hostSigner.PublicKey()),
	})
	if err != nil {
		t.Fatalf("NewClientConn: %v", err)
	}
	sshCli := gossh.NewClient(cliConn, chans, reqs)
	defer func() { _ = sshCli.Close() }()

	// 2a. Shell session (`ssh -T` + pty-req).
	shellSess, err := sshCli.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	_ = shellSess.RequestPty("xterm", 24, 80, gossh.TerminalModes{})
	var shellOut bytes.Buffer
	shellSess.Stdout = &shellOut
	if err := shellSess.Shell(); err != nil {
		t.Fatalf("Shell(): %v", err)
	}
	if err := shellSess.Wait(); err != nil {
		t.Fatalf("Shell Wait(): %v", err)
	}
	_ = shellSess.Close()
	if got := shellOut.String(); got != "Hi user-42 (principal:user-42) pty=true\n" {
		t.Fatalf("shell banner = %q, want %q", got, "Hi user-42 (principal:user-42) pty=true\n")
	}

	// 2b. Exec session with AcceptedEnv allowlist.
	execSess, err := sshCli.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := execSess.Setenv("X_FORGE_TOKEN", "tok-1"); err != nil {
		t.Fatalf("Setenv(X_FORGE_TOKEN) rejected: %v", err)
	}
	if err := execSess.Setenv("UNLISTED", "nope"); err == nil {
		t.Fatalf("expected Setenv(UNLISTED) to be rejected")
	}
	execOut, err := execSess.Output("git-lfs-authenticate org/repo.git download")
	_ = execSess.Close()
	if err != nil || string(execOut) != "exec:git-lfs-authenticate org/repo.git download:env=tok-1:ignored=\n" {
		t.Fatalf("exec output = (%q, %v)", execOut, err)
	}

	// 2c. Open 2 concurrent blocking exec channels; send WantReply channel requests during execution
	//     (proving chReqs is drained without stalling!) and verify a 3rd channel is rejected with ResourceShortage!
	var chReqWg sync.WaitGroup
	defer chReqWg.Wait()
	ch1, reqs1, err := sshCli.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ch1.Close() }()
	chReqWg.Add(1)
	go func() {
		defer chReqWg.Done()
		gossh.DiscardRequests(reqs1)
	}()
	ch2, reqs2, err := sshCli.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ch2.Close() }()
	chReqWg.Add(1)
	go func() {
		defer chReqWg.Done()
		gossh.DiscardRequests(reqs2)
	}()

	execPayload := gossh.Marshal(struct{ Command string }{Command: "hold-slot"})
	if ok, sErr := ch1.SendRequest("exec", true, execPayload); sErr != nil || !ok {
		t.Fatalf("ch1 exec = (%v, %v)", ok, sErr)
	}
	if ok, sErr := ch2.SendRequest("exec", true, execPayload); sErr != nil || !ok {
		t.Fatalf("ch2 exec = (%v, %v)", ok, sErr)
	}
	<-allHeldReady

	// Send post-exec WantReply requests on ch1 while handler is running — must return promptly (not stall)!
	reqDone := make(chan error, 1)
	go func() {
		_, rErr := ch1.SendRequest("keepalive@openssh.com", true, nil)
		reqDone <- rErr
	}()
	select {
	case rErr := <-reqDone:
		if rErr != nil {
			t.Fatalf("in-flight chReqs keepalive failed: %v", rErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeConn stalled on post-exec channel request (chReqs not drained)")
	}

	// 3rd channel must be rejected with ResourceShortage while 2 slots are active!
	_, _, thirdErr := sshCli.OpenChannel("session", nil)
	var openErr *gossh.OpenChannelError
	if !errors.As(thirdErr, &openErr) || openErr.Reason != gossh.ResourceShortage {
		t.Fatalf("3rd concurrent session err = %v, want OpenChannelError{Reason: ResourceShortage}", thirdErr)
	}

	close(holdBlock)
	_, _ = io.ReadAll(ch1)
	_, _ = io.ReadAll(ch2)
	_ = ch1.Close()
	_ = ch2.Close()
	chReqWg.Wait()

	// 3. Graceful drain on context cancellation: in-flight session receives cancellation, writes clean output
	//    and exit-status=0 before ServeConn closes the underlying socket!
	drainLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = drainLn.Close() }()

	drainCtx, cancelDrain := context.WithCancel(ctx)
	inHandler := make(chan struct{})
	serveDone := make(chan error, 1)

	go func() {
		sConn, aErr := drainLn.Accept()
		if aErr != nil {
			serveDone <- aErr
			return
		}
		defer func() { _ = sConn.Close() }()
		opts := tssh.DefaultServerConnOptions()
		opts.ServerConfig = srvCfg
		opts.DrainTimeout = 2 * time.Second
		opts.Handler = tssh.SessionHandlerFunc(func(sCtx context.Context, sess *tssh.SessionContext) (uint32, error) {
			close(inHandler)
			<-sCtx.Done()
			_, _ = sess.Channel.Write([]byte("graceful-bye\n"))
			return 0, nil
		})
		serveDone <- tssh.ServeConn(drainCtx, sConn, opts)
	}()

	dRaw, err := net.Dial("tcp", drainLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dRaw.Close() }()
	dConn, dChans, dReqs, err := gossh.NewClientConn(dRaw, drainLn.Addr().String(), &gossh.ClientConfig{
		User:            "git",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(clientSigner)},
		HostKeyCallback: gossh.FixedHostKey(hostSigner.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	dCli := gossh.NewClient(dConn, dChans, dReqs)
	defer func() { _ = dCli.Close() }()

	dSess, err := dCli.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	var drainOut bytes.Buffer
	dSess.Stdout = &drainOut
	if err := dSess.Start("long-op"); err != nil {
		t.Fatal(err)
	}
	<-inHandler
	cancelDrain()

	if wErr := dSess.Wait(); wErr != nil {
		t.Fatalf("graceful drain session Wait() = %v, want clean exit-status 0", wErr)
	}
	_ = dSess.Close()
	if drainOut.String() != "graceful-bye\n" {
		t.Fatalf("graceful drain output = %q, want %q", drainOut.String(), "graceful-bye\n")
	}
	if sErr := <-serveDone; !errors.Is(sErr, context.Canceled) {
		t.Fatalf("ServeConn after drain = %v, want context.Canceled", sErr)
	}

	// 4. Write-deadline deadlock regression over a wedged TCP socket:
	//    When `conn.Write` stalls mid-session while `Channel.Write` holds `ch.writeMu`,
	//    expiry of `SetWriteDeadline` must trigger `abortChannel` -> `forceCloseConn` and unblock `ServeConn` promptly!
	stallLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stallLn.Close() }()

	var enteredWrite atomic.Bool
	stallDone := make(chan error, 1)
	go func() {
		rawSrv, aErr := stallLn.Accept()
		if aErr != nil {
			stallDone <- aErr
			return
		}
		bhSrv := newBlackholeWriteConn(rawSrv)
		defer func() { _ = bhSrv.Close() }()
		sOpts := tssh.DefaultServerConnOptions()
		sOpts.ServerConfig = srvCfg
		sOpts.DrainTimeout = 50 * time.Millisecond
		sOpts.Handler = tssh.SessionHandlerFunc(func(_ context.Context, sess *tssh.SessionContext) (uint32, error) {
			enteredWrite.Store(true)
			bhSrv.blockWrites.Store(true)
			if dl, ok := sess.Channel.(interface{ SetWriteDeadline(time.Time) error }); ok {
				_ = dl.SetWriteDeadline(time.Now().Add(25 * time.Millisecond))
			}
			_, wErr := sess.Channel.Write(make([]byte, 64<<10))
			return 1, wErr
		})
		stallDone <- tssh.ServeConn(ctx, bhSrv, sOpts)
	}()

	cliDone := make(chan error, 1)
	go func() {
		pCli, dErr := net.Dial("tcp", stallLn.Addr().String())
		if dErr != nil {
			cliDone <- dErr
			return
		}
		defer func() { _ = pCli.Close() }()
		pConn, pChans, pReqs, hsErr := gossh.NewClientConn(pCli, stallLn.Addr().String(), &gossh.ClientConfig{
			User:            "git",
			Auth:            []gossh.AuthMethod{gossh.PublicKeys(clientSigner)},
			HostKeyCallback: gossh.FixedHostKey(hostSigner.PublicKey()),
		})
		if hsErr != nil {
			cliDone <- hsErr
			return
		}
		var reqWg sync.WaitGroup
		reqWg.Add(1)
		go func() {
			defer reqWg.Done()
			gossh.DiscardRequests(pReqs)
		}()
		goChans := make(chan struct{})
		go func() {
			defer close(goChans)
			for ch := range pChans {
				_ = ch.Reject(gossh.Prohibited, "none")
			}
		}()
		ch, chReqs, oErr := pConn.OpenChannel("session", nil)
		if oErr != nil {
			_ = pConn.Close()
			reqWg.Wait()
			<-goChans
			cliDone <- oErr
			return
		}
		reqWg.Add(1)
		go func() {
			defer reqWg.Done()
			gossh.DiscardRequests(chReqs)
		}()
		_, sErr := ch.SendRequest("exec", false, gossh.Marshal(struct{ Command string }{Command: "flood"}))
		<-goChans
		_ = ch.Close()
		_ = pConn.Close()
		reqWg.Wait()
		cliDone <- sErr
	}()

	select {
	case stallErr := <-stallDone:
		if !enteredWrite.Load() {
			t.Fatalf("ServeConn exited before entering ServeSession write: %v", stallErr)
		}
		if stallErr == nil {
			t.Fatal("expected non-nil ServeConn error after write deadline expiry on wedged socket")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ServeConn deadlocked on wedged channel write timeout")
	}
	if cErr := <-cliDone; cErr != nil {
		t.Fatalf("stall client setup failed: %v", cErr)
	}

	// 4b. DrainTimeout == 0 still arms post-session teardown watchdog (DefaultDrainTimeout)
	//     when the socket wedges right before CloseWrite / exit-status!
	zdLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zdLn.Close() }()

	zdDone := make(chan error, 1)
	go func() {
		rawSrv, aErr := zdLn.Accept()
		if aErr != nil {
			zdDone <- aErr
			return
		}
		bhSrv := newBlackholeWriteConn(rawSrv)
		defer func() { _ = bhSrv.Close() }()
		sOpts := tssh.DefaultServerConnOptions()
		sOpts.ServerConfig = srvCfg
		sOpts.DrainTimeout = 0
		sOpts.Handler = tssh.SessionHandlerFunc(func(_ context.Context, _ *tssh.SessionContext) (uint32, error) {
			// Wedge TCP writes right as ServeSession returns so CloseWrite / exit-status / Channel.Close
			// rely exclusively on ServeConn's post-session teardownTimeout watchdog!
			bhSrv.blockWrites.Store(true)
			return 0, nil
		})
		zdDone <- tssh.ServeConn(ctx, bhSrv, sOpts)
	}()

	zdCliDone := make(chan error, 1)
	go func() {
		pCli, dErr := net.Dial("tcp", zdLn.Addr().String())
		if dErr != nil {
			zdCliDone <- dErr
			return
		}
		defer func() { _ = pCli.Close() }()
		pConn, pChans, pReqs, hsErr := gossh.NewClientConn(pCli, zdLn.Addr().String(), &gossh.ClientConfig{
			User:            "git",
			Auth:            []gossh.AuthMethod{gossh.PublicKeys(clientSigner)},
			HostKeyCallback: gossh.FixedHostKey(hostSigner.PublicKey()),
		})
		if hsErr != nil {
			zdCliDone <- hsErr
			return
		}
		var reqWg sync.WaitGroup
		reqWg.Add(1)
		go func() {
			defer reqWg.Done()
			gossh.DiscardRequests(pReqs)
		}()
		goChans := make(chan struct{})
		go func() {
			defer close(goChans)
			for ch := range pChans {
				_ = ch.Reject(gossh.Prohibited, "none")
			}
		}()
		ch, chReqs, oErr := pConn.OpenChannel("session", nil)
		if oErr != nil {
			_ = pConn.Close()
			reqWg.Wait()
			<-goChans
			zdCliDone <- oErr
			return
		}
		reqWg.Add(1)
		go func() {
			defer reqWg.Done()
			gossh.DiscardRequests(chReqs)
		}()
		_, sErr := ch.SendRequest("exec", false, gossh.Marshal(struct{ Command string }{Command: "finish-wedge"}))
		<-goChans
		_ = ch.Close()
		_ = pConn.Close()
		reqWg.Wait()
		zdCliDone <- sErr
	}()

	select {
	case <-zdDone:
	case <-time.After(3 * time.Second):
		t.Fatal("ServeConn(DrainTimeout=0) deadlocked on wedged post-session CloseWrite/Close")
	}
	if cErr := <-zdCliDone; cErr != nil {
		t.Fatalf("zdCli setup failed: %v", cErr)
	}

	// 5. MaxHeaderBytes == 0 rejects pre-exec "env" requests with CarrierLimitHeaderBytes while permitting direct "exec"!
	zhLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zhLn.Close() }()
	zeroHdrDone := make(chan error, 1)
	go func() {
		rawSrv, aErr := zhLn.Accept()
		if aErr != nil {
			zeroHdrDone <- aErr
			return
		}
		defer func() { _ = rawSrv.Close() }()
		sOpts := tssh.DefaultServerConnOptions()
		sOpts.ServerConfig = srvCfg
		sOpts.Bounds.MaxHeaderBytes = 0
		sOpts.Handler = tssh.SessionHandlerFunc(func(_ context.Context, sess *tssh.SessionContext) (uint32, error) {
			_, _ = sess.Channel.Write([]byte("direct-ok\n"))
			return 0, nil
		})
		zeroHdrDone <- tssh.ServeConn(ctx, rawSrv, sOpts)
	}()

	zhRawCli, err := net.Dial("tcp", zhLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zhRawCli.Close() }()
	zhConn, zhChans, zhReqs, err := gossh.NewClientConn(zhRawCli, zhLn.Addr().String(), &gossh.ClientConfig{
		User:            "git",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(clientSigner)},
		HostKeyCallback: gossh.FixedHostKey(hostSigner.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	zhCli := gossh.NewClient(zhConn, zhChans, zhReqs)
	// Direct exec (0 pre-exec requests) succeeds even with MaxHeaderBytes == 0!
	zhDirect, err := zhCli.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	directOut, err := zhDirect.Output("ok")
	_ = zhDirect.Close()
	if err != nil || string(directOut) != "direct-ok\n" {
		t.Fatalf("direct exec with MaxHeaderBytes=0 = (%q, %v)", directOut, err)
	}
	// Pre-exec Setenv exceeds MaxHeaderBytes == 0 and records CarrierLimitHeaderBytes!
	zhEnvSess, err := zhCli.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := zhEnvSess.Setenv("GIT_PROTOCOL", "version=2"); err == nil {
		t.Fatal("expected Setenv to be rejected when MaxHeaderBytes == 0")
	}
	_ = zhEnvSess.Close()
	_ = zhCli.Close()

	zhSrvErr := <-zeroHdrDone
	var cfErr *transport.CarrierFailureError
	if !errors.As(zhSrvErr, &cfErr) || cfErr.Bound != transport.CarrierLimitHeaderBytes {
		t.Fatalf("ServeConn(MaxHeaderBytes=0) err = %v, want CarrierFailureError{Bound: CarrierLimitHeaderBytes}", zhSrvErr)
	}
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
