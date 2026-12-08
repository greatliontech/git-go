package static_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/stipulator/stipulate"
)

type fakeFTPServer struct {
	t           *testing.T
	implicitTLS bool
	rejectSSL   bool
	allowTLS    bool
	disableEPSV bool
	pasvFakeIP  string
	tlsCfg      *tls.Config
	files       map[string][]byte
	dirs        map[string]bool

	ln       net.Listener
	wg       sync.WaitGroup
	mu       sync.Mutex
	commands []string
}

func withFakeFTPServer(t *testing.T, srv *fakeFTPServer, fn func(addr string)) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	srv.t = t
	srv.ln = ln
	defer srv.wg.Wait()
	defer func() { _ = ln.Close() }()

	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		var connWg sync.WaitGroup
		defer connWg.Wait()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			connWg.Add(1)
			go func(c net.Conn) {
				defer connWg.Done()
				srv.serveConn(c)
			}(conn)
		}
	}()
	fn(ln.Addr().String())
}

func (s *fakeFTPServer) recordCmd(cmd string) {
	s.mu.Lock()
	s.commands = append(s.commands, cmd)
	s.mu.Unlock()
}

func (s *fakeFTPServer) cmdSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.commands)
}

func (s *fakeFTPServer) serveConn(raw net.Conn) {
	defer raw.Close()
	conn := raw
	tlsActive := false
	if s.implicitTLS {
		tc := tls.Server(raw, s.tlsCfg)
		if err := tc.Handshake(); err != nil {
			return
		}
		conn = tc
		tlsActive = true
	}

	// Send multiline 220 greeting to exercise multiline numeric reply parsing!
	_, _ = io.WriteString(conn, "220-Welcome to test FTP\r\n220 Ready\r\n")

	br := bufio.NewReader(conn)
	cwd := "/login/home"
	var dataLn net.Listener
	defer func() {
		if dataLn != nil {
			_ = dataLn.Close()
		}
	}()

	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		s.recordCmd(line)
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "AUTH":
			if strings.EqualFold(arg, "SSL") && s.rejectSSL {
				_, _ = io.WriteString(conn, "504 AUTH SSL unsupported\r\n")
				continue
			}
			if s.allowTLS && (strings.EqualFold(arg, "TLS") || strings.EqualFold(arg, "SSL")) {
				_, _ = io.WriteString(conn, "234 Proceed with TLS\r\n")
				tc := tls.Server(raw, s.tlsCfg)
				if err := tc.Handshake(); err != nil {
					return
				}
				conn = tc
				br = bufio.NewReader(conn)
				tlsActive = true
				continue
			}
			_, _ = io.WriteString(conn, "502 AUTH not implemented\r\n")

		case "USER":
			if arg == "anonymous" {
				_, _ = io.WriteString(conn, "230 Anonymous ok\r\n")
			} else {
				_, _ = io.WriteString(conn, "331 Password required\r\n")
			}

		case "PASS":
			if arg == "goodpass" || arg == "anonymous@" {
				_, _ = io.WriteString(conn, "230 Logged in\r\n")
			} else {
				_, _ = io.WriteString(conn, "530 Login incorrect\r\n")
			}

		case "PBSZ":
			_, _ = io.WriteString(conn, "200 PBSZ=0\r\n")

		case "PROT":
			_, _ = io.WriteString(conn, "200 PROT P ok\r\n")

		case "TYPE":
			_, _ = io.WriteString(conn, "200 Binary mode\r\n")

		case "CWD":
			var next string
			if arg == "/" {
				next = "/"
			} else if cwd == "/" {
				next = "/" + arg
			} else {
				next = cwd + "/" + arg
			}
			if s.dirs[next] {
				cwd = next
				_, _ = io.WriteString(conn, "250 Directory changed\r\n")
			} else {
				_, _ = io.WriteString(conn, "550 No such directory\r\n")
			}

		case "EPSV":
			if s.disableEPSV {
				_, _ = io.WriteString(conn, "502 EPSV disabled\r\n")
				continue
			}
			if dataLn != nil {
				_ = dataLn.Close()
			}
			dln, lErr := net.Listen("tcp", "127.0.0.1:0")
			if lErr != nil {
				return
			}
			dataLn = dln
			port := dln.Addr().(*net.TCPAddr).Port
			_, _ = fmt.Fprintf(conn, "229 Entering Extended Passive Mode (|||%d|)\r\n", port)

		case "PASV":
			if dataLn != nil {
				_ = dataLn.Close()
			}
			dln, lErr := net.Listen("tcp", "127.0.0.1:0")
			if lErr != nil {
				return
			}
			dataLn = dln
			port := dln.Addr().(*net.TCPAddr).Port
			ipTuple := s.pasvFakeIP
			if ipTuple == "" {
				// Deliberately advertise an unreachable/foreign IP (203.0.113.99) to prove
				// client ignores PASV's supplied IP and connects to control peer 127.0.0.1!
				ipTuple = "203,0,113,99"
			}
			_, _ = fmt.Fprintf(conn, "227 Entering Passive Mode (%s,%d,%d)\r\n", ipTuple, port>>8, port&0xff)

		case "RETR":
			full := cwd + "/" + arg
			if cwd == "/" {
				full = "/" + arg
			}
			body, ok := s.files[full]
			if !ok {
				if dataLn != nil {
					_ = dataLn.Close()
					dataLn = nil
				}
				_, _ = io.WriteString(conn, "550 File unavailable\r\n")
				continue
			}
			_, _ = io.WriteString(conn, "150 Opening binary data connection\r\n")
			dc, aErr := dataLn.Accept()
			_ = dataLn.Close()
			dataLn = nil
			if aErr != nil {
				return
			}
			outConn := dc
			if tlsActive {
				tdc := tls.Server(dc, s.tlsCfg)
				if err := tdc.Handshake(); err != nil {
					_ = dc.Close()
					return
				}
				outConn = tdc
			}
			_, _ = outConn.Write(body)
			_ = outConn.Close()
			_, _ = io.WriteString(conn, "226 Transfer complete\r\n")

		case "QUIT":
			_, _ = io.WriteString(conn, "221 Bye\r\n")
			return

		default:
			_, _ = io.WriteString(conn, "500 Unknown command\r\n")
		}
	}
}

func makeLoopbackTLSConfigs(t *testing.T) (serverCfg, clientCfg *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
		MinVersion:   tls.VersionTLS12,
	}, &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}
}

func TestFTPPathTreeNavigationPASVIgnoreHostFTPSExplicitTLSAndPushRefusal(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-static-transport-ftp-conversation",
		"REQ-static-transport-ftp-passive",
		"REQ-static-transport-ftps",
		"REQ-static-transport-ftp-navigation",
		"REQ-static-transport-ftp-path",
		"REQ-static-transport-ftp-range",
		"REQ-static-transport-ftp-push",
	)

	ctx := context.Background()

	// 1. Push to FTP(S) fails immediately as CarrierFailure without opening sockets!
	if err := static.RefuseFTPPush("ftp://alice:secret@example.com/repo.git"); !errors.Is(err, static.ErrCarrierFailure) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("RefuseFTPPush = %v, want ErrCarrierFailure without secret", err)
	}
	var nilDialer static.FTPDialerFunc
	if _, err := nilDialer.DialContext(ctx, "tcp", "127.0.0.1:21"); !errors.Is(err, static.ErrCarrierFailure) {
		t.Fatalf("nil FTPDialerFunc = %v, want ErrCarrierFailure", err)
	}

	// 2. Relative login-dir navigation + PASV fallback ignoring server's bogus IP + CR/LF/NUL refusal + ReadRange!
	ftpSrv := &fakeFTPServer{
		disableEPSV: true,
		pasvFakeIP:  "203,0,113,99",
		dirs: map[string]bool{
			"/login/home":                   true,
			"/login/home/sub":               true,
			"/login/home/sub/repo.git":      true,
			"/login/home/sub/repo.git/info": true,
			"/":                             true,
			"/abs":                          true,
			"/abs/repo.git":                 true,
		},
		files: map[string][]byte{
			"/login/home/sub/repo.git/info/refs": []byte("0123456789abcdef\n"),
			"/abs/repo.git/HEAD":                 []byte("ref: refs/heads/main\n"),
		},
	}
	withFakeFTPServer(t, ftpSrv, func(addr string) {
		opts := static.DefaultFTPPathTreeOptions()
		opts.BaseURL = "ftp://" + addr + "/sub%2Frepo.git"
		tree, err := static.NewFTPPathTree(opts)
		if err != nil {
			t.Fatalf("NewFTPPathTree: %v", err)
		}

		// Decoded slash in `%2F` splits into `CWD sub`, `CWD repo.git`, `CWD info`, `RETR refs`!
		refsData, err := tree.ReadPath(ctx, "info/refs")
		if err != nil || string(refsData) != "0123456789abcdef\n" {
			t.Fatalf("FTP ReadPath(info/refs) = %q, %v", refsData, err)
		}
		ranged, err := tree.ReadRange(ctx, "info/refs", 4, 9)
		if err != nil || string(ranged) != "456789" {
			t.Fatalf("FTP ReadRange = %q, %v", ranged, err)
		}

		// Established absent file in existing `/info` directory -> ErrNoEntry!
		if _, err := tree.ReadPath(ctx, "info/missing"); !errors.Is(err, static.ErrNoEntry) {
			t.Fatalf("established absent FTP file = %v, want ErrNoEntry", err)
		}
		// Missing intermediate `CWD` (`objects/aa/bb`) -> ErrCarrierFailure (enters pack fallback in StaticView)!
		if _, err := tree.ReadPath(ctx, "objects/aa/bb"); !errors.Is(err, static.ErrCarrierFailure) || errors.Is(err, static.ErrNoEntry) {
			t.Fatalf("ambiguous FTP CWD failure = %v, want ErrCarrierFailure", err)
		}

		// CR/LF/NUL in path refused as CarrierFailure BEFORE sending commands!
		cmdCountBefore := len(ftpSrv.cmdSnapshot())
		if _, err := tree.ReadPath(ctx, "info/bad\r\nDELE x"); !errors.Is(err, static.ErrCarrierFailure) {
			t.Fatalf("CRLF injection path = %v, want ErrCarrierFailure", err)
		}
		if len(ftpSrv.cmdSnapshot()) != cmdCountBefore {
			t.Fatalf("commands sent on CRLF-injected path! got %v", ftpSrv.cmdSnapshot()[cmdCountBefore:])
		}

		// Leading empty segment (`ftp://h//abs/repo.git` AND `ftp://h/%2Fabs/repo.git`) selects `/`!
		for _, rawBase := range []string{
			"ftp://" + addr + "//abs/repo.git",
			"ftp://" + addr + "/%2Fabs/repo.git",
		} {
			absOpts := static.DefaultFTPPathTreeOptions()
			absOpts.BaseURL = rawBase
			absTree, err := static.NewFTPPathTree(absOpts)
			if err != nil {
				t.Fatalf("NewFTPPathTree(%q): %v", rawBase, err)
			}
			headData, err := absTree.ReadPath(ctx, "HEAD")
			if err != nil || string(headData) != "ref: refs/heads/main\n" {
				t.Fatalf("ReadPath(HEAD) on %q = %q, %v", rawBase, headData, err)
			}
		}
	})

	// 3. Implicit FTPS (`ftps://`) + Explicit FTP TLS (`TryExplicitTLS`: `AUTH SSL` -> `AUTH TLS` -> `PBSZ 0` -> `PROT P`)!
	srvTLS, cliTLS := makeLoopbackTLSConfigs(t)

	ftpsSrv := &fakeFTPServer{
		implicitTLS: true,
		tlsCfg:      srvTLS,
		dirs:        map[string]bool{"/login/home": true, "/login/home/repo": true},
		files:       map[string][]byte{"/login/home/repo/HEAD": []byte("ref: refs/heads/ftps\n")},
	}
	withFakeFTPServer(t, ftpsSrv, func(ftpsAddr string) {
		ftpsOpts := static.DefaultFTPPathTreeOptions()
		ftpsOpts.BaseURL = "ftps://alice:goodpass@" + ftpsAddr + "/repo"
		ftpsOpts.TLSConfig = cliTLS
		ftpsTree, err := static.NewFTPPathTree(ftpsOpts)
		if err != nil {
			t.Fatalf("NewFTPPathTree(ftps): %v", err)
		}
		ftpsHead, err := ftpsTree.ReadPath(ctx, "HEAD")
		if err != nil || string(ftpsHead) != "ref: refs/heads/ftps\n" {
			t.Fatalf("FTPS ReadPath(HEAD) = %q, %v", ftpsHead, err)
		}
	})

	// Explicit TLS: `AUTH SSL` rejected -> `AUTH TLS` accepted -> password sent encrypted!
	expSrv := &fakeFTPServer{
		rejectSSL: true,
		allowTLS:  true,
		tlsCfg:    srvTLS,
		dirs:      map[string]bool{"/login/home": true, "/login/home/repo": true},
		files:     map[string][]byte{"/login/home/repo/HEAD": []byte("ref: refs/heads/explicit-tls\n")},
	}
	withFakeFTPServer(t, expSrv, func(expAddr string) {
		expOpts := static.DefaultFTPPathTreeOptions()
		expOpts.BaseURL = "ftp://alice:goodpass@" + expAddr + "/repo"
		expOpts.TryExplicitTLS = true
		expOpts.TLSConfig = cliTLS
		expTree, err := static.NewFTPPathTree(expOpts)
		if err != nil {
			t.Fatalf("NewFTPPathTree(explicit TLS): %v", err)
		}
		expHead, err := expTree.ReadPath(ctx, "HEAD")
		if err != nil || string(expHead) != "ref: refs/heads/explicit-tls\n" {
			t.Fatalf("Explicit TLS ReadPath(HEAD) = %q, %v", expHead, err)
		}
		cmds := expSrv.cmdSnapshot()
		if !slices.Contains(cmds, "AUTH SSL") || !slices.Contains(cmds, "AUTH TLS") || !slices.Contains(cmds, "PBSZ 0") || !slices.Contains(cmds, "PROT P") {
			t.Fatalf("expected AUTH SSL -> AUTH TLS -> PBSZ 0 -> PROT P sequence, got %v", cmds)
		}
	})

	// Cleartext FTP password refused when server rejects explicit TLS and AllowCleartextCredentials==false!
	noTLSSrv := &fakeFTPServer{
		rejectSSL: true,
		allowTLS:  false,
		dirs:      map[string]bool{"/login/home": true, "/login/home/repo": true},
		files:     map[string][]byte{"/login/home/repo/HEAD": []byte("ref: refs/heads/clear\n")},
	}
	withFakeFTPServer(t, noTLSSrv, func(noTLSAddr string) {
		noTLSOpts := static.DefaultFTPPathTreeOptions()
		noTLSOpts.BaseURL = "ftp://alice:goodpass@" + noTLSAddr + "/repo"
		noTLSOpts.TryExplicitTLS = true
		noTLSTree, err := static.NewFTPPathTree(noTLSOpts)
		if err != nil {
			t.Fatalf("NewFTPPathTree(noTLS): %v", err)
		}
		if _, err := noTLSTree.ReadPath(ctx, "HEAD"); !errors.Is(err, credential.ErrCleartextRefused) {
			t.Fatalf("expected ErrCleartextRefused when explicit TLS rejected, got %v", err)
		}

		// Zero MaxControlLineBytes / MaxReplyLines / IdleTimeout enforce literal 0; Network forwards tcp4; 530 wraps ErrCredentialRefused!
		zeroReplyOpts := static.DefaultFTPPathTreeOptions()
		zeroReplyOpts.BaseURL = "ftp://" + noTLSAddr + "/repo"
		zeroReplyOpts.MaxReplyLines = 0
		zeroReplyTree, err := static.NewFTPPathTree(zeroReplyOpts)
		if err != nil {
			t.Fatalf("NewFTPPathTree(zeroReply): %v", err)
		}
		var cf *static.CarrierFailureError
		if _, err := zeroReplyTree.ReadPath(ctx, "HEAD"); !errors.As(err, &cf) || cf.Bound != "MaxReplyLines" {
			t.Fatalf("expected MaxReplyLines bound failure on 0, got %v", err)
		}

		zeroLineOpts := static.DefaultFTPPathTreeOptions()
		zeroLineOpts.BaseURL = "ftp://" + noTLSAddr + "/repo"
		zeroLineOpts.MaxControlLineBytes = 0
		zeroLineTree, err := static.NewFTPPathTree(zeroLineOpts)
		if err != nil {
			t.Fatalf("NewFTPPathTree(zeroLine): %v", err)
		}
		if _, err := zeroLineTree.ReadPath(ctx, "HEAD"); !errors.As(err, &cf) || cf.Bound != "MaxControlLineBytes" {
			t.Fatalf("expected MaxControlLineBytes bound failure on 0, got %v", err)
		}

		zeroIdleOpts := static.DefaultFTPPathTreeOptions()
		zeroIdleOpts.BaseURL = "ftp://" + noTLSAddr + "/repo"
		zeroIdleOpts.Bounds.IdleTimeout = 0
		zeroIdleTree, err := static.NewFTPPathTree(zeroIdleOpts)
		if err != nil {
			t.Fatalf("NewFTPPathTree(zeroIdle): %v", err)
		}
		if _, err := zeroIdleTree.ReadPath(ctx, "HEAD"); !errors.As(err, &cf) || cf.Bound != "IdleTimeout" {
			t.Fatalf("expected IdleTimeout bound failure on 0, got %v", err)
		}

		var dialedNetworks []string
		netOpts := static.DefaultFTPPathTreeOptions()
		netOpts.BaseURL = "ftp://alice:wrongpass@" + noTLSAddr + "/repo"
		netOpts.AllowCleartextCredentials = true
		netOpts.Network = "tcp4"
		netOpts.Dialer = static.FTPDialerFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
			dialedNetworks = append(dialedNetworks, network)
			var d net.Dialer
			return d.DialContext(ctx, network, address)
		})
		netTree, err := static.NewFTPPathTree(netOpts)
		if err != nil {
			t.Fatalf("NewFTPPathTree(netOpts): %v", err)
		}
		if _, err := netTree.ReadPath(ctx, "HEAD"); !errors.Is(err, credential.ErrCredentialRefused) {
			t.Fatalf("FTP 530 login rejection = %v, want ErrCredentialRefused", err)
		}
		if len(dialedNetworks) == 0 || dialedNetworks[0] != "tcp4" {
			t.Fatalf("dialedNetworks = %v, want tcp4", dialedNetworks)
		}

		// Stateless 2-source credential chain advances past FTP 530 login failure with injected Clock!
		fixedFTPNow := time.Date(2026, 7, 2, 11, 0, 0, 0, time.UTC)
		var wrongFTPOut, goodFTPOut []credential.Outcome
		multiFTPOpts := static.DefaultFTPPathTreeOptions()
		multiFTPOpts.BaseURL = "ftp://alice@" + noTLSAddr + "/repo"
		multiFTPOpts.AllowCleartextCredentials = true
		multiFTPOpts.Clock = object.ClockFunc(func() time.Time { return fixedFTPNow })
		multiFTPOpts.Credentials = []credential.Source{
			credentialSourceFunc{
				get: func(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
					c, cErr := credential.NewBasic(req.Destination, "alice", "wrongpass", credential.BasicOptions{})
					return c, cErr == nil, cErr
				},
				report: func(_ context.Context, out credential.Outcome) error {
					wrongFTPOut = append(wrongFTPOut, out)
					return nil
				},
			},
			credentialSourceFunc{
				get: func(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
					c, cErr := credential.NewBasic(req.Destination, "alice", "goodpass", credential.BasicOptions{})
					return c, cErr == nil, cErr
				},
				report: func(_ context.Context, out credential.Outcome) error {
					goodFTPOut = append(goodFTPOut, out)
					return nil
				},
			},
		}
		multiFTPTree, err := static.NewFTPPathTree(multiFTPOpts)
		if err != nil {
			t.Fatalf("NewFTPPathTree(multi): %v", err)
		}
		gotClear, err := multiFTPTree.ReadPath(ctx, "HEAD")
		if err != nil || string(gotClear) != "ref: refs/heads/clear\n" {
			t.Fatalf("FTP multi-source ReadPath = (%q, %v)", gotClear, err)
		}
		if len(wrongFTPOut) != 1 || wrongFTPOut[0].Kind != credential.OutcomeRejected || !wrongFTPOut[0].Now.Equal(fixedFTPNow) {
			t.Fatalf("wrong FTP source outcomes = %+v", wrongFTPOut)
		}
		if len(goodFTPOut) != 1 || goodFTPOut[0].Kind != credential.OutcomeApproved || !goodFTPOut[0].Now.Equal(fixedFTPNow) {
			t.Fatalf("good FTP source outcomes = %+v", goodFTPOut)
		}
	})
}
