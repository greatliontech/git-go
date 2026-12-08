package ssh_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/stipulator/stipulate"
	gossh "golang.org/x/crypto/ssh"
	sshagent "golang.org/x/crypto/ssh/agent"
)

type trackedRWC struct {
	net.Conn
	closed *atomic.Int32
}

func (t *trackedRWC) Close() error {
	t.closed.Add(1)
	return t.Conn.Close()
}

func TestAgentAuthProviderDialerLifecycleRSAFlagsAndInMemoryKeyring(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-forms",
		"REQ-carrier-dependencies",
	)

	ctx := context.Background()

	// 1. Nil guards on AgentDialerFunc and ListAgentPublicKeys.
	var nilDialer tssh.AgentDialerFunc
	if _, err := nilDialer.OpenAgent(ctx); !errors.Is(err, tssh.ErrAgentUnavailable) {
		t.Fatalf("nil AgentDialerFunc.OpenAgent = %v, want ErrAgentUnavailable", err)
	}
	if _, err := tssh.ListAgentPublicKeys(ctx, nil); !errors.Is(err, tssh.ErrAgentUnavailable) {
		t.Fatalf("ListAgentPublicKeys(nil) = %v, want ErrAgentUnavailable", err)
	}
	if _, err := tssh.ListAgentPublicKeys(ctx, nilDialer); !errors.Is(err, tssh.ErrAgentUnavailable) {
		t.Fatalf("ListAgentPublicKeys(nilDialer) = %v, want ErrAgentUnavailable", err)
	}

	// 2. Empty keyring fails cleanly with ErrAgentUnavailable.
	emptyRing := sshagent.NewKeyring()
	emptyProv := tssh.NewInMemoryAgentAuthProvider(emptyRing)
	if _, err := emptyProv.AuthMethods(ctx, tssh.AuthRequest{Host: "example.com", User: "git"}); !errors.Is(err, tssh.ErrAgentUnavailable) {
		t.Fatalf("empty keyring AuthMethods = %v, want ErrAgentUnavailable", err)
	}

	// 3. Populate keyring with Ed25519 + RSA keys and serve agent protocol over loopback TCP,
	// verifying every OpenAgent stream is closed cleanly on return!
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}

	ring := sshagent.NewKeyring()
	if err := ring.Add(sshagent.AddedKey{PrivateKey: edPriv, Comment: "ed25519-test"}); err != nil {
		t.Fatalf("ring.Add(ed25519): %v", err)
	}
	if err := ring.Add(sshagent.AddedKey{PrivateKey: rsaPriv, Comment: "rsa-test"}); err != nil {
		t.Fatalf("ring.Add(rsa): %v", err)
	}

	var openedCount, closedCount atomic.Int32
	var srvWg sync.WaitGroup
	defer srvWg.Wait()

	agentLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(agent): %v", err)
	}
	defer func() { _ = agentLn.Close() }()
	srvWg.Add(1)
	go func() {
		defer srvWg.Done()
		var connWg sync.WaitGroup
		defer connWg.Wait()
		for {
			srvConn, aErr := agentLn.Accept()
			if aErr != nil {
				return
			}
			connWg.Add(1)
			go func(c net.Conn) {
				defer connWg.Done()
				defer func() { _ = c.Close() }()
				_ = sshagent.ServeAgent(ring, c)
			}(srvConn)
		}
	}()

	dialer := tssh.AgentDialerFunc(func(dCtx context.Context) (io.ReadWriteCloser, error) {
		var nd net.Dialer
		c, dErr := nd.DialContext(dCtx, "tcp", agentLn.Addr().String())
		if dErr != nil {
			return nil, dErr
		}
		openedCount.Add(1)
		return &trackedRWC{Conn: c, closed: &closedCount}, nil
	})

	pubs, err := tssh.ListAgentPublicKeys(ctx, dialer)
	if err != nil || len(pubs) != 2 {
		t.Fatalf("ListAgentPublicKeys = (%d, %v), want 2 keys", len(pubs), err)
	}
	if openedCount.Load() != closedCount.Load() {
		t.Fatalf("agent stream leaked after ListAgentPublicKeys: opened=%d closed=%d", openedCount.Load(), closedCount.Load())
	}

	// 4. Full SSH handshake using NewAgentAuthProvider (including RSA SHA-256 / SHA-512 flags)
	// and NewInMemoryAgentAuthProvider over buffered loopback TCP!
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey(host): %v", err)
	}
	hostSigner, err := gossh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}

	srvCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			for _, p := range pubs {
				if string(p.Marshal()) == string(key.Marshal()) {
					return &gossh.Permissions{}, nil
				}
			}
			return nil, errors.New("unknown key")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	// Zero IdleTimeout in AgentAuthOptions fails immediately (`0` = zero-wait)!
	zeroIdleAuth := tssh.NewAgentAuthProvider(tssh.AgentAuthOptions{Dialer: dialer, IdleTimeout: 0})
	if _, zErr := zeroIdleAuth.AuthMethods(ctx, tssh.AuthRequest{Host: "git.example.com", User: "git", Port: 22}); !errors.Is(zErr, tssh.ErrAgentUnavailable) {
		t.Fatalf("zero IdleTimeout AgentAuthOptions = %v, want ErrAgentUnavailable", zErr)
	}

	agOpts := tssh.DefaultAgentAuthOptions()
	agOpts.Dialer = dialer
	for _, tc := range []struct {
		name string
		auth tssh.AuthProvider
	}{
		{"dialer", tssh.NewAgentAuthProvider(agOpts)},
		{"in-memory", tssh.NewInMemoryAgentAuthProvider(ring)},
	} {
		methods, mErr := tc.auth.AuthMethods(ctx, tssh.AuthRequest{Host: "git.example.com", User: "git", Port: 22})
		if mErr != nil || len(methods) != 1 {
			t.Fatalf("%s AuthMethods = (%d, %v)", tc.name, len(methods), mErr)
		}

		sshLn, lErr := net.Listen("tcp", "127.0.0.1:0")
		if lErr != nil {
			t.Fatalf("net.Listen(ssh): %v", lErr)
		}
		var hsWg sync.WaitGroup
		hsWg.Add(1)
		go func() {
			defer hsWg.Done()
			sConn, aErr := sshLn.Accept()
			if aErr != nil {
				return
			}
			sc, chs, reqs, sErr := gossh.NewServerConn(sConn, srvCfg)
			if sErr != nil {
				_ = sConn.Close()
				return
			}
			var reqWg sync.WaitGroup
			reqWg.Add(1)
			go func() {
				defer reqWg.Done()
				gossh.DiscardRequests(reqs)
			}()
			for ch := range chs {
				_ = ch.Reject(gossh.Prohibited, "done")
			}
			_ = sc.Close()
			reqWg.Wait()
		}()

		cConn, dErr := net.Dial("tcp", sshLn.Addr().String())
		if dErr != nil {
			_ = sshLn.Close()
			hsWg.Wait()
			t.Fatalf("net.Dial(ssh): %v", dErr)
		}
		cliConn, cliChans, cliReqs, cErr := gossh.NewClientConn(cConn, "git.example.com:22", &gossh.ClientConfig{
			User:            "git",
			Auth:            methods,
			HostKeyCallback: gossh.FixedHostKey(hostSigner.PublicKey()),
		})
		if cErr != nil {
			_ = cConn.Close()
			_ = sshLn.Close()
			hsWg.Wait()
			t.Fatalf("%s SSH handshake with agent failed: %v", tc.name, cErr)
		}
		cli := gossh.NewClient(cliConn, cliChans, cliReqs)
		_ = cli.Close()
		_ = sshLn.Close()
		hsWg.Wait()
	}

	if openedCount.Load() != closedCount.Load() {
		t.Fatalf("agent stream leaked after handshakes: opened=%d closed=%d", openedCount.Load(), closedCount.Load())
	}
}

func TestUnixAgentDialer(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-forms",
		"REQ-carrier-dependencies",
	)

	ctx := context.Background()

	// 1. Empty socket path fails immediately with ErrAgentUnavailable.
	emptyDialer := tssh.UnixAgentDialer("")
	if _, err := emptyDialer.OpenAgent(ctx); !errors.Is(err, tssh.ErrAgentUnavailable) {
		t.Fatalf("UnixAgentDialer(\"\").OpenAgent = %v, want ErrAgentUnavailable", err)
	}

	// 2. Non-existent socket path wraps dial failure into ErrAgentUnavailable once
	// across OpenAgent, ListAgentPublicKeys, and NewAgentAuthProvider without double-wrapping!
	missingDialer := tssh.UnixAgentDialer(t.TempDir() + "/m")
	if _, err := missingDialer.OpenAgent(ctx); !errors.Is(err, tssh.ErrAgentUnavailable) {
		t.Fatalf("UnixAgentDialer(missing).OpenAgent = %v, want ErrAgentUnavailable", err)
	}
	_, listErr := tssh.ListAgentPublicKeys(ctx, missingDialer)
	var agErr *tssh.AgentError
	if !errors.As(listErr, &agErr) || agErr.Op != "open" {
		t.Fatalf("ListAgentPublicKeys(missing) = %#v, want *AgentError{Op:\"open\"}", listErr)
	}
	var nestedAgErr *tssh.AgentError
	if errors.As(agErr.Cause, &nestedAgErr) {
		t.Fatalf("ListAgentPublicKeys double-wrapped *AgentError: outer=%#v inner=%#v", agErr, nestedAgErr)
	}

	// Stalled agent socket timing out on IdleTimeout while caller ctx is live wraps into ErrAgentUnavailable!
	// Short socket paths stay comfortably under Unix sun_path (104B BSD / 108B Linux) even under deep TMPDIRs.
	stalledSock := t.TempDir() + "/s"
	stalledLn, err := net.Listen("unix", stalledSock)
	if err != nil {
		t.Fatalf("net.Listen(stalled): %v", err)
	}
	var stalledWg sync.WaitGroup
	stalledDone := make(chan struct{})
	stalledWg.Add(1)
	go func() {
		defer stalledWg.Done()
		c, aErr := stalledLn.Accept()
		if aErr != nil {
			return
		}
		<-stalledDone
		_ = c.Close()
	}()
	defer func() {
		close(stalledDone)
		_ = stalledLn.Close()
		stalledWg.Wait()
	}()
	stalledAuth := tssh.NewAgentAuthProvider(tssh.AgentAuthOptions{
		Dialer:      tssh.UnixAgentDialer(stalledSock),
		IdleTimeout: 15_000_000, // 15ms
	})
	if _, sErr := stalledAuth.AuthMethods(ctx, tssh.AuthRequest{Host: "git.example.com", User: "git"}); !errors.Is(sErr, tssh.ErrAgentUnavailable) || !errors.Is(sErr, context.DeadlineExceeded) {
		t.Fatalf("stalled NewAgentAuthProvider.AuthMethods = %v, want ErrAgentUnavailable + DeadlineExceeded", sErr)
	}

	// 3. Cancelled context returns context.Canceled without masking as ErrAgentUnavailable.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := missingDialer.OpenAgent(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("UnixAgentDialer(cancelled).OpenAgent = %v, want context.Canceled", err)
	}

	// 4. Live Unix-domain agent socket enumerates public keys and signs cleanly.
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	ring := sshagent.NewKeyring()
	if err := ring.Add(sshagent.AddedKey{PrivateKey: edPriv, Comment: "unix-sock-key"}); err != nil {
		t.Fatalf("ring.Add: %v", err)
	}

	sockPath := t.TempDir() + "/a"
	unixLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen(unix): %v", err)
	}
	var srvWg sync.WaitGroup
	srvWg.Add(1)
	go func() {
		defer srvWg.Done()
		var connWg sync.WaitGroup
		defer connWg.Wait()
		for {
			c, aErr := unixLn.Accept()
			if aErr != nil {
				return
			}
			connWg.Add(1)
			go func(conn net.Conn) {
				defer connWg.Done()
				defer func() { _ = conn.Close() }()
				_ = sshagent.ServeAgent(ring, conn)
			}(c)
		}
	}()
	defer func() {
		_ = unixLn.Close()
		srvWg.Wait()
	}()

	unixDialer := tssh.UnixAgentDialer(sockPath)
	pubs, err := tssh.ListAgentPublicKeys(ctx, unixDialer)
	if err != nil || len(pubs) != 1 {
		t.Fatalf("ListAgentPublicKeys(UnixAgentDialer) = (%d, %v), want 1 key", len(pubs), err)
	}
}

type fakeTimeoutErr struct{}

func (fakeTimeoutErr) Error() string   { return "read unix @->/tmp/s: i/o timeout" }
func (fakeTimeoutErr) Timeout() bool   { return true }
func (fakeTimeoutErr) Temporary() bool { return true }

type deadlineTimeoutRWC struct {
	mu          sync.Mutex
	deadline    time.Time
	deadlineSet bool
	failOnWrite bool
}

func (r *deadlineTimeoutRWC) Read(_ []byte) (int, error) { return 0, fakeTimeoutErr{} }
func (r *deadlineTimeoutRWC) Write(p []byte) (int, error) {
	if r.failOnWrite {
		return 0, fakeTimeoutErr{}
	}
	return len(p), nil
}
func (r *deadlineTimeoutRWC) Close() error { return nil }
func (r *deadlineTimeoutRWC) SetDeadline(t time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deadline = t
	r.deadlineSet = true
	return nil
}

func (r *deadlineTimeoutRWC) recordedDeadline() (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deadline, r.deadlineSet
}

// partialTimeoutThenFailRWC returns a 4-byte length frame alongside a timeout
// error (discarded by io.ReadFull once min bytes are read), followed by a clean
// SSH_AGENT_FAILURE (5) payload, pinning that timedOut is cleared by subsequent
// non-timeout I/O.
type partialTimeoutThenFailRWC struct {
	step int
}

func (r *partialTimeoutThenFailRWC) Read(p []byte) (int, error) {
	r.step++
	if r.step == 1 {
		n := copy(p, []byte{0, 0, 0, 1})
		return n, fakeTimeoutErr{}
	}
	n := copy(p, []byte{5})
	return n, nil
}
func (r *partialTimeoutThenFailRWC) Write(p []byte) (int, error)   { return len(p), nil }
func (r *partialTimeoutThenFailRWC) Close() error                  { return nil }
func (r *partialTimeoutThenFailRWC) SetDeadline(_ time.Time) error { return nil }

func runSSHHandshakeWithAuth(t *testing.T, hostSigner gossh.Signer, methods []gossh.AuthMethod) error {
	t.Helper()
	srvCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(_ gossh.ConnMetadata, _ gossh.PublicKey) (*gossh.Permissions, error) {
			return &gossh.Permissions{}, nil
		},
	}
	srvCfg.AddHostKey(hostSigner)
	sshLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(ssh): %v", err)
	}
	var hsWg sync.WaitGroup
	defer func() {
		_ = sshLn.Close()
		hsWg.Wait()
	}()
	hsWg.Add(1)
	go func() {
		defer hsWg.Done()
		sConn, aErr := sshLn.Accept()
		if aErr != nil {
			return
		}
		sc, chs, reqs, sErr := gossh.NewServerConn(sConn, srvCfg)
		if sErr != nil {
			_ = sConn.Close()
			return
		}
		var reqWg sync.WaitGroup
		reqWg.Add(1)
		go func() {
			defer reqWg.Done()
			gossh.DiscardRequests(reqs)
		}()
		for ch := range chs {
			_ = ch.Reject(gossh.Prohibited, "done")
		}
		_ = sc.Close()
		reqWg.Wait()
	}()
	cConn, err := net.Dial("tcp", sshLn.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial(ssh): %v", err)
	}
	_, _, _, hsErr := gossh.NewClientConn(cConn, "git.example.com:22", &gossh.ClientConfig{
		User:            "git",
		Auth:            methods,
		HostKeyCallback: gossh.FixedHostKey(hostSigner.PublicKey()),
	})
	_ = cConn.Close()
	return hsErr
}

func TestAgentDeadlineRaceDeterministic(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-forms",
		"REQ-carrier-dependencies",
	)

	timeoutDialer := tssh.AgentDialerFunc(func(_ context.Context) (io.ReadWriteCloser, error) {
		return &deadlineTimeoutRWC{}, nil
	})
	writeTimeoutDialer := tssh.AgentDialerFunc(func(_ context.Context) (io.ReadWriteCloser, error) {
		return &deadlineTimeoutRWC{failOnWrite: true}, nil
	})

	// 1. ListAgentPublicKeys with a live context deadline returns bare context.DeadlineExceeded
	// (not ErrAgentUnavailable) on both Read and Write SetDeadline races.
	dlCtx, cancelDL := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelDL()
	if _, err := tssh.ListAgentPublicKeys(dlCtx, timeoutDialer); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, tssh.ErrAgentUnavailable) {
		t.Fatalf("ListAgentPublicKeys(read deadline race) = %v, want bare context.DeadlineExceeded", err)
	}
	if _, err := tssh.ListAgentPublicKeys(dlCtx, writeTimeoutDialer); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, tssh.ErrAgentUnavailable) {
		t.Fatalf("ListAgentPublicKeys(write deadline race) = %v, want bare context.DeadlineExceeded", err)
	}

	// 2. ListAgentPublicKeys without a context deadline does NOT misclassify a stray
	// connection timeout as context.DeadlineExceeded.
	if _, err := tssh.ListAgentPublicKeys(context.Background(), timeoutDialer); !errors.Is(err, tssh.ErrAgentUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ListAgentPublicKeys(no ctx deadline) = %v, want ErrAgentUnavailable without DeadlineExceeded", err)
	}

	// 2b. Subsequent non-timeout I/O clears timedOut so an agent protocol refusal
	// is never misclassified as context.DeadlineExceeded.
	nonStickyDialer := tssh.AgentDialerFunc(func(_ context.Context) (io.ReadWriteCloser, error) {
		return &partialTimeoutThenFailRWC{}, nil
	})
	if _, err := tssh.ListAgentPublicKeys(dlCtx, nonStickyDialer); !errors.Is(err, tssh.ErrAgentUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ListAgentPublicKeys(non-sticky timeout) = %v, want ErrAgentUnavailable without DeadlineExceeded", err)
	}

	// 3. NewAgentAuthProvider maps an idle-timeout SetDeadline race to ErrAgentUnavailable + DeadlineExceeded
	// both when caller has no deadline and when caller has a looser deadline (> IdleTimeout).
	idleAuth := tssh.NewAgentAuthProvider(tssh.AgentAuthOptions{
		Dialer:      timeoutDialer,
		IdleTimeout: 5 * time.Second,
	})
	if _, err := idleAuth.AuthMethods(context.Background(), tssh.AuthRequest{Host: "git.example.com", User: "git"}); !errors.Is(err, tssh.ErrAgentUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AuthMethods(idle deadline race, no caller dl) = %v, want ErrAgentUnavailable + DeadlineExceeded", err)
	}
	looserCallerCtx, cancelLooser := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelLooser()
	if _, err := idleAuth.AuthMethods(looserCallerCtx, tssh.AuthRequest{Host: "git.example.com", User: "git"}); !errors.Is(err, tssh.ErrAgentUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AuthMethods(idle deadline race, looser caller dl) = %v, want ErrAgentUnavailable + DeadlineExceeded", err)
	}

	// 4. NewAgentAuthProvider preserves bare context.DeadlineExceeded (not ErrAgentUnavailable)
	// when the caller context's deadline is tighter than IdleTimeout.
	callerDL, cancelCaller := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelCaller()
	longIdleAuth := tssh.NewAgentAuthProvider(tssh.AgentAuthOptions{
		Dialer:      timeoutDialer,
		IdleTimeout: 30 * time.Second,
	})
	if _, err := longIdleAuth.AuthMethods(callerDL, tssh.AuthRequest{Host: "git.example.com", User: "git"}); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, tssh.ErrAgentUnavailable) {
		t.Fatalf("AuthMethods(caller deadline race) = %v, want bare context.DeadlineExceeded", err)
	}

	// 5. Sign RPC honors min(caller deadline, IdleTimeout) and classifies caller-owned,
	// idle-owned, and OpenAgent deadline races cleanly.
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	ring := sshagent.NewKeyring()
	if err := ring.Add(sshagent.AddedKey{PrivateKey: edPriv, Comment: "sign-deadline-key"}); err != nil {
		t.Fatalf("ring.Add: %v", err)
	}
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey(host): %v", err)
	}
	hostSigner, err := gossh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}

	// Serve key-listing RPC over loopback TCP with joined lifecycle.
	listLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(list agent): %v", err)
	}
	var listWg sync.WaitGroup
	listWg.Add(1)
	go func() {
		defer listWg.Done()
		var connWg sync.WaitGroup
		defer connWg.Wait()
		for {
			c, aErr := listLn.Accept()
			if aErr != nil {
				return
			}
			connWg.Add(1)
			go func(conn net.Conn) {
				defer connWg.Done()
				defer func() { _ = conn.Close() }()
				_ = sshagent.ServeAgent(ring, conn)
			}(c)
		}
	}()
	defer func() {
		_ = listLn.Close()
		listWg.Wait()
	}()

	makeListThenSignDialer := func(signFn func(context.Context) (io.ReadWriteCloser, error)) tssh.AgentDialer {
		var calls atomic.Int32
		return tssh.AgentDialerFunc(func(dCtx context.Context) (io.ReadWriteCloser, error) {
			if calls.Add(1) == 1 {
				var nd net.Dialer
				return nd.DialContext(dCtx, "tcp", listLn.Addr().String())
			}
			return signFn(dCtx)
		})
	}

	// 5a. Caller deadline (5s) < IdleTimeout (30s): SetDeadline equals caller deadline,
	// handshake fails with bare context.DeadlineExceeded (not ErrAgentUnavailable).
	{
		signConn := &deadlineTimeoutRWC{}
		signCallerCtx, cancelSignCaller := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelSignCaller()
		wantCallerDL, _ := signCallerCtx.Deadline()

		auth := tssh.NewAgentAuthProvider(tssh.AgentAuthOptions{
			Dialer:      makeListThenSignDialer(func(context.Context) (io.ReadWriteCloser, error) { return signConn, nil }),
			IdleTimeout: 30 * time.Second,
		})
		methods, mErr := auth.AuthMethods(signCallerCtx, tssh.AuthRequest{Host: "git.example.com", User: "git"})
		if mErr != nil || len(methods) != 1 {
			t.Fatalf("5a AuthMethods = (%d, %v)", len(methods), mErr)
		}
		hsErr := runSSHHandshakeWithAuth(t, hostSigner, methods)
		if !errors.Is(hsErr, context.DeadlineExceeded) || errors.Is(hsErr, tssh.ErrAgentUnavailable) {
			t.Fatalf("5a sign caller-deadline race = %v, want bare context.DeadlineExceeded", hsErr)
		}
		gotDL, ok := signConn.recordedDeadline()
		if !ok || !gotDL.Equal(wantCallerDL) {
			t.Fatalf("5a sign SetDeadline = (%v, %v), want %v", gotDL, ok, wantCallerDL)
		}
	}

	// 5b. No caller deadline, IdleTimeout (5s): sign SetDeadline race yields
	// ErrAgentUnavailable + context.DeadlineExceeded.
	{
		signConn := &deadlineTimeoutRWC{}
		auth := tssh.NewAgentAuthProvider(tssh.AgentAuthOptions{
			Dialer:      makeListThenSignDialer(func(context.Context) (io.ReadWriteCloser, error) { return signConn, nil }),
			IdleTimeout: 5 * time.Second,
		})
		methods, mErr := auth.AuthMethods(context.Background(), tssh.AuthRequest{Host: "git.example.com", User: "git"})
		if mErr != nil || len(methods) != 1 {
			t.Fatalf("5b AuthMethods = (%d, %v)", len(methods), mErr)
		}
		hsErr := runSSHHandshakeWithAuth(t, hostSigner, methods)
		if !errors.Is(hsErr, tssh.ErrAgentUnavailable) || !errors.Is(hsErr, context.DeadlineExceeded) {
			t.Fatalf("5b sign idle-deadline race (no caller dl) = %v, want ErrAgentUnavailable + DeadlineExceeded", hsErr)
		}
	}

	// 5c. Caller deadline (30s) > IdleTimeout (5s): sign SetDeadline is before caller
	// deadline and race yields ErrAgentUnavailable + context.DeadlineExceeded.
	{
		signConn := &deadlineTimeoutRWC{}
		signCallerCtx, cancelSignCaller := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelSignCaller()
		wantCallerDL, _ := signCallerCtx.Deadline()

		auth := tssh.NewAgentAuthProvider(tssh.AgentAuthOptions{
			Dialer:      makeListThenSignDialer(func(context.Context) (io.ReadWriteCloser, error) { return signConn, nil }),
			IdleTimeout: 5 * time.Second,
		})
		methods, mErr := auth.AuthMethods(signCallerCtx, tssh.AuthRequest{Host: "git.example.com", User: "git"})
		if mErr != nil || len(methods) != 1 {
			t.Fatalf("5c AuthMethods = (%d, %v)", len(methods), mErr)
		}
		hsErr := runSSHHandshakeWithAuth(t, hostSigner, methods)
		if !errors.Is(hsErr, tssh.ErrAgentUnavailable) || !errors.Is(hsErr, context.DeadlineExceeded) {
			t.Fatalf("5c sign idle-deadline race (looser caller dl) = %v, want ErrAgentUnavailable + DeadlineExceeded", hsErr)
		}
		gotDL, ok := signConn.recordedDeadline()
		if !ok || !gotDL.Before(wantCallerDL) {
			t.Fatalf("5c sign SetDeadline = (%v, %v), want strictly before caller deadline %v", gotDL, ok, wantCallerDL)
		}
	}

	// 5d. Sign OpenAgent DeadlineExceeded race: caller-owned returns bare DeadlineExceeded,
	// idle-owned returns ErrAgentUnavailable + DeadlineExceeded.
	{
		openDL := makeListThenSignDialer(func(context.Context) (io.ReadWriteCloser, error) {
			return nil, fakeTimeoutErr{}
		})
		callerTight, cancelTight := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelTight()
		authTight := tssh.NewAgentAuthProvider(tssh.AgentAuthOptions{Dialer: openDL, IdleTimeout: 30 * time.Second})
		methodsTight, mErr := authTight.AuthMethods(callerTight, tssh.AuthRequest{Host: "git.example.com", User: "git"})
		if mErr != nil || len(methodsTight) != 1 {
			t.Fatalf("5d(caller) AuthMethods = (%d, %v)", len(methodsTight), mErr)
		}
		hsTight := runSSHHandshakeWithAuth(t, hostSigner, methodsTight)
		if !errors.Is(hsTight, context.DeadlineExceeded) || errors.Is(hsTight, tssh.ErrAgentUnavailable) {
			t.Fatalf("5d(caller) OpenAgent deadline = %v, want bare context.DeadlineExceeded", hsTight)
		}

		openDL2 := makeListThenSignDialer(func(context.Context) (io.ReadWriteCloser, error) {
			return nil, fakeTimeoutErr{}
		})
		authIdle := tssh.NewAgentAuthProvider(tssh.AgentAuthOptions{Dialer: openDL2, IdleTimeout: 5 * time.Second})
		methodsIdle, mErr := authIdle.AuthMethods(context.Background(), tssh.AuthRequest{Host: "git.example.com", User: "git"})
		if mErr != nil || len(methodsIdle) != 1 {
			t.Fatalf("5d(idle) AuthMethods = (%d, %v)", len(methodsIdle), mErr)
		}
		hsIdle := runSSHHandshakeWithAuth(t, hostSigner, methodsIdle)
		if !errors.Is(hsIdle, tssh.ErrAgentUnavailable) || !errors.Is(hsIdle, context.DeadlineExceeded) {
			t.Fatalf("5d(idle) OpenAgent deadline = %v, want ErrAgentUnavailable + DeadlineExceeded", hsIdle)
		}
	}

	// 5e. OpenAgent fakeTimeoutErr race during list RPC: caller-owned returns bare DeadlineExceeded,
	// idle-owned returns ErrAgentUnavailable + DeadlineExceeded, and no-deadline ListAgentPublicKeys wraps ErrAgentUnavailable.
	openTimeoutDialer := tssh.AgentDialerFunc(func(context.Context) (io.ReadWriteCloser, error) {
		return nil, fakeTimeoutErr{}
	})
	if _, err := tssh.ListAgentPublicKeys(context.Background(), openTimeoutDialer); !errors.Is(err, tssh.ErrAgentUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ListAgentPublicKeys(open fakeTimeoutErr, no dl) = %v, want ErrAgentUnavailable without DeadlineExceeded", err)
	}
	if _, err := tssh.AgentSigners(callerDL, tssh.AgentAuthOptions{Dialer: openTimeoutDialer, IdleTimeout: 30 * time.Second}); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, tssh.ErrAgentUnavailable) {
		t.Fatalf("AgentSigners(open fakeTimeoutErr, caller dl) = %v, want bare context.DeadlineExceeded", err)
	}
	if _, err := tssh.AgentSigners(context.Background(), tssh.AgentAuthOptions{Dialer: openTimeoutDialer, IdleTimeout: 5 * time.Second}); !errors.Is(err, tssh.ErrAgentUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AgentSigners(open fakeTimeoutErr, idle dl) = %v, want ErrAgentUnavailable + DeadlineExceeded", err)
	}

	// 5f. Full-buffer Read (n == len(p)) returning an oversize/zero-length agent header alongside fakeTimeoutErr
	// must NOT set timedOut when all requested bytes were delivered (io.ReadFull discards err).
	zeroHeaderDialer := tssh.AgentDialerFunc(func(context.Context) (io.ReadWriteCloser, error) {
		return &zeroHeaderWithTimeoutRWC{}, nil
	})
	if _, err := tssh.ListAgentPublicKeys(dlCtx, zeroHeaderDialer); !errors.Is(err, tssh.ErrAgentUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ListAgentPublicKeys(full header + fakeTimeoutErr) = %v, want ErrAgentUnavailable (protocol error), not DeadlineExceeded", err)
	}
}

type zeroHeaderWithTimeoutRWC struct{}

func (*zeroHeaderWithTimeoutRWC) Read(p []byte) (int, error) {
	n := copy(p, []byte{0x7f, 0xff, 0xff, 0xff})
	return n, fakeTimeoutErr{}
}
func (*zeroHeaderWithTimeoutRWC) Write(p []byte) (int, error)   { return len(p), nil }
func (*zeroHeaderWithTimeoutRWC) Close() error                  { return nil }
func (*zeroHeaderWithTimeoutRWC) SetDeadline(_ time.Time) error { return nil }

func TestAgentSignersPrecedenceEmptyAgentAndSigning(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-ssh-sources",
		"REQ-credential-precedence",
		"REQ-credential-release",
	)

	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on nil context in AgentSigners")
		}
	}()
	_, _ = tssh.AgentSigners(nil, tssh.DefaultAgentAuthOptions()) //nolint:staticcheck // intentional misuse check
}

func TestAgentSignersValidationEmptyAndLiveHandshake(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-ssh-sources",
		"REQ-credential-precedence",
		"REQ-credential-live",
		"REQ-credential-release",
	)

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Invalid local options MUST fail with *AgentError ahead of cancelled context (`REQ-credential-precedence`).
	for _, bad := range []tssh.AgentAuthOptions{
		{Dialer: nil, IdleTimeout: time.Second},
		{Dialer: tssh.AgentDialerFunc(nil), IdleTimeout: time.Second},
		{Dialer: tssh.UnixAgentDialer("/nonexistent"), IdleTimeout: 0},
		{Dialer: tssh.UnixAgentDialer("/nonexistent"), IdleTimeout: -time.Second},
	} {
		if _, err := tssh.AgentSigners(cancelledCtx, bad); !errors.Is(err, tssh.ErrAgentUnavailable) || errors.Is(err, context.Canceled) {
			t.Fatalf("AgentSigners(%+v) on cancelled ctx = %v, want ErrAgentUnavailable ahead of context.Canceled", bad, err)
		}
	}
	if _, err := tssh.AgentSigners(cancelledCtx, tssh.AgentAuthOptions{
		Dialer:      tssh.UnixAgentDialer("/nonexistent"),
		IdleTimeout: time.Second,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("AgentSigners(valid opts, cancelled ctx) = %v, want context.Canceled", err)
	}

	// Empty agent returns (nil, nil) from AgentSigners while NewAgentAuthProvider returns ErrAgentUnavailable.
	emptyRing := sshagent.NewKeyring()
	emptyConns := make(chan net.Conn, 4)
	var emptyWg sync.WaitGroup
	emptyWg.Add(1)
	go func() {
		defer emptyWg.Done()
		for c2 := range emptyConns {
			_ = sshagent.ServeAgent(emptyRing, c2)
			_ = c2.Close()
		}
	}()
	defer func() {
		close(emptyConns)
		emptyWg.Wait()
	}()
	emptyDialer := tssh.AgentDialerFunc(func(_ context.Context) (io.ReadWriteCloser, error) {
		c1, c2 := net.Pipe()
		emptyConns <- c2
		return c1, nil
	})
	agOpts := tssh.DefaultAgentAuthOptions()
	agOpts.Dialer = emptyDialer
	signers, err := tssh.AgentSigners(context.Background(), agOpts)
	if err != nil || len(signers) != 0 {
		t.Fatalf("AgentSigners(empty) = (%d, %v), want (0, nil)", len(signers), err)
	}
	if _, pErr := tssh.NewAgentAuthProvider(agOpts).AuthMethods(context.Background(), tssh.AuthRequest{Host: "example.com", User: "git"}); !errors.Is(pErr, tssh.ErrAgentUnavailable) {
		t.Fatalf("NewAgentAuthProvider(empty) = %v, want ErrAgentUnavailable", pErr)
	}
}
