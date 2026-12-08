package ssh_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/transport"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/stipulator/stipulate"
	gossh "golang.org/x/crypto/ssh"
)

type recordingCredSource struct {
	name       string
	getFn      func(context.Context, credential.Request) (credential.Credential, bool, error)
	outcomeErr error

	mu       sync.Mutex
	outcomes []credential.OutcomeKind
}

func (s *recordingCredSource) Name() string { return s.name }

func (s *recordingCredSource) Get(ctx context.Context, req credential.Request) (credential.Credential, bool, error) {
	return s.getFn(ctx, req)
}

func (s *recordingCredSource) ReportOutcome(_ context.Context, out credential.Outcome) error {
	s.mu.Lock()
	s.outcomes = append(s.outcomes, out.Kind)
	s.mu.Unlock()
	return s.outcomeErr
}

func (s *recordingCredSource) snapshotOutcomes() []credential.OutcomeKind {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]credential.OutcomeKind, len(s.outcomes))
	copy(out, s.outcomes)
	return out
}

type rawEd25519CredSigner struct {
	priv ed25519.PrivateKey
	pub  gossh.PublicKey
}

func (s rawEd25519CredSigner) PublicKeyAlgorithm() string { return s.pub.Type() }
func (s rawEd25519CredSigner) PublicKeyBytes() []byte     { return s.pub.Marshal() }
func (s rawEd25519CredSigner) Sign(_ io.Reader, data []byte) ([]byte, error) {
	return ed25519.Sign(s.priv, data), nil
}

type customRSAAlgoCredSigner struct {
	inner gossh.AlgorithmSigner
}

func (s customRSAAlgoCredSigner) PublicKeyAlgorithm() string { return s.inner.PublicKey().Type() }
func (s customRSAAlgoCredSigner) PublicKeyBytes() []byte     { return s.inner.PublicKey().Marshal() }
func (s customRSAAlgoCredSigner) Sign(r io.Reader, data []byte) ([]byte, error) {
	sig, err := s.inner.Sign(r, data)
	if err != nil {
		return nil, err
	}
	return gossh.Marshal(sig), nil
}
func (s customRSAAlgoCredSigner) SignWithAlgorithm(r io.Reader, data []byte, alg string) ([]byte, error) {
	sig, err := s.inner.SignWithAlgorithm(r, data, alg)
	if err != nil {
		return nil, err
	}
	return gossh.Marshal(sig), nil
}

func TestCredentialAuthProviderAndHostKeyVerifierBridge(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-forms",
		"REQ-carrier-ssh-host-key",
		"REQ-credential-compose",
		"REQ-credential-origin",
		"REQ-credential-send-scope",
		"REQ-credential-ssh-sources",
		"REQ-credential-ssh-check",
		"REQ-credential-approve",
		"REQ-credential-outcome-failure",
		"REQ-credential-carrier-kind",
	)

	ctx := context.Background()
	hostSigner := mustGenSigner(t)
	wrongHostSigner := mustGenSigner(t)

	// Generate both RSA (testing AlgorithmSigner RSA-SHA2-512) and raw Ed25519 credential signers.
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaSigner, err := gossh.NewSignerFromKey(rsaPriv)
	if err != nil {
		t.Fatal(err)
	}
	if tssh.NewCredentialSigner(nil) != nil {
		t.Fatal("expected nil NewCredentialSigner(nil)")
	}

	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, err := gossh.NewPublicKey(edPriv.Public())
	if err != nil {
		t.Fatal(err)
	}
	rawSigner := rawEd25519CredSigner{priv: edPriv, pub: edPub}

	var authedUsers sync.Map
	srvCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(conn gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			authedUsers.Store(conn.User(), true)
			kb := string(key.Marshal())
			if kb == string(rsaSigner.PublicKey().Marshal()) || kb == string(edPub.Marshal()) {
				return &gossh.Permissions{}, nil
			}
			return nil, errors.New("rejected public key")
		},
		PasswordCallback: func(conn gossh.ConnMetadata, pass []byte) (*gossh.Permissions, error) {
			authedUsers.Store(conn.User(), true)
			if conn.User() == "deploy-bot" && string(pass) == "top-secret-pw" {
				return &gossh.Permissions{}, nil
			}
			return nil, errors.New("rejected password")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var srvWg sync.WaitGroup
	defer func() {
		_ = ln.Close()
		srvWg.Wait()
	}()
	srvWg.Add(1)
	go func() {
		defer srvWg.Done()
		var connWg sync.WaitGroup
		defer connWg.Wait()
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			connWg.Add(1)
			go func(conn net.Conn) {
				defer connWg.Done()
				defer func() { _ = conn.Close() }()
				sOpts := tssh.DefaultServerConnOptions()
				sOpts.ServerConfig = srvCfg
				sOpts.Handler = tssh.SessionHandlerFunc(func(_ context.Context, sess *tssh.SessionContext) (uint32, error) {
					_, _ = sess.Channel.Write([]byte("user=" + sess.Conn.User + "\n"))
					return 0, nil
				})
				_ = tssh.ServeConn(ctx, conn, sOpts)
			}(c)
		}
	}()

	dialer := tssh.DialerFunc(func(dCtx context.Context, _, _ string) (net.Conn, error) {
		var nd net.Dialer
		return nd.DialContext(dCtx, "tcp", ln.Addr().String())
	})

	// 1. CredentialHostKeyVerifier nil safety, port <= 0 normalization, and structured ErrServerUnverified cause.
	if err := tssh.CredentialHostKeyVerifier(nil).VerifyHostKey(ctx, tssh.HostKeyCheckRequest{
		Host:      "forge.example.com",
		PublicKey: hostSigner.PublicKey(),
	}); !errors.Is(err, tssh.ErrHostKeyRejected) || !errors.Is(err, credential.ErrServerUnverified) {
		t.Fatalf("CredentialHostKeyVerifier(nil) = %v, want ErrHostKeyRejected + ErrServerUnverified", err)
	}

	var verifiedPort uint16
	hkVerifier := tssh.CredentialHostKeyVerifier(credential.SSHHostKeyVerifierFunc(func(_ context.Context, dest credential.Destination, alg string, rawPub []byte) error {
		verifiedPort = dest.EffectivePort()
		if alg != hostSigner.PublicKey().Type() || string(rawPub) != string(hostSigner.PublicKey().Marshal()) {
			return errors.New("key mismatch")
		}
		return nil
	}))
	if err := hkVerifier.VerifyHostKey(ctx, tssh.HostKeyCheckRequest{
		Host:      "forge.example.com",
		Port:      0,
		PublicKey: hostSigner.PublicKey(),
	}); err != nil || verifiedPort != 22 {
		t.Fatalf("CredentialHostKeyVerifier(Port=0) = (%v, port=%d), want (nil, 22)", err, verifiedPort)
	}
	if err := hkVerifier.VerifyHostKey(ctx, tssh.HostKeyCheckRequest{
		Host:      "forge.example.com",
		Port:      22,
		PublicKey: wrongHostSigner.PublicKey(),
	}); !errors.Is(err, tssh.ErrHostKeyRejected) || !errors.Is(err, credential.ErrServerUnverified) {
		t.Fatalf("CredentialHostKeyVerifier(mismatch) = %v, want ErrHostKeyRejected + ErrServerUnverified", err)
	}

	// 2. CredentialAuthProvider with NewCredentialSigner(RSA) + rawEd25519CredSigner + ApproveOnce reporting!
	destSSH, err := credential.NewDestination("ssh", "forge.example.com", "org/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	rsaSrc := &recordingCredSource{
		name: "rsa-cred",
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewSSHSigners(destSSH, "git", tssh.NewCredentialSigner(rsaSigner))
			return c, cErr == nil, cErr
		},
	}
	opener := tssh.NewCommandOpener(tssh.CarrierOptions{
		Dialer:          dialer,
		HostKeyVerifier: hkVerifier,
		Auth:            tssh.CredentialAuthProvider("git"),
	})
	conv, err := opener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:     transport.MustParseAddress("ssh://forge.example.com/org/repo.git"),
		Program:     "git-lfs-authenticate",
		Args:        []string{"download"},
		Bounds:      transport.DefaultCarrierBounds(),
		Credentials: []credential.Source{rsaSrc},
	})
	if err != nil {
		t.Fatalf("OpenSSHCommand(RSA CredentialSigner): %v", err)
	}
	out, _ := io.ReadAll(conv.Reader())
	_ = conv.Close()
	if string(out) != "user=git\n" {
		t.Fatalf("RSA CredentialSigner output = %q, want user=git", out)
	}
	if got := rsaSrc.snapshotOutcomes(); len(got) != 1 || got[0] != credential.OutcomeApproved {
		t.Fatalf("RSA CredentialSigner outcomes = %v, want [approved]", got)
	}

	rawSrc := &recordingCredSource{
		name: "raw-ed25519-cred",
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewSSHSigners(destSSH, "git", rawSigner)
			return c, cErr == nil, cErr
		},
	}
	convRaw, err := opener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:     transport.MustParseAddress("ssh://forge.example.com/org/repo.git"),
		Program:     "git-lfs-authenticate",
		Args:        []string{"download"},
		Bounds:      transport.DefaultCarrierBounds(),
		Credentials: []credential.Source{rawSrc},
	})
	if err != nil {
		t.Fatalf("OpenSSHCommand(raw Ed25519 SSHSigner): %v", err)
	}
	_, _ = io.ReadAll(convRaw.Reader())
	_ = convRaw.Close()
	if got := rawSrc.snapshotOutcomes(); len(got) != 1 || got[0] != credential.OutcomeApproved {
		t.Fatalf("raw Ed25519 outcomes = %v, want [approved]", got)
	}

	// 3. KindBasic password + credential username override when URL omits username!
	pwSrc := &recordingCredSource{
		name: "pw-cred",
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(destSSH, "deploy-bot", "top-secret-pw", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
	}
	convPW, err := opener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:     transport.MustParseAddress("ssh://forge.example.com/org/repo.git"),
		Program:     "git-lfs-authenticate",
		Args:        []string{"upload"},
		Bounds:      transport.DefaultCarrierBounds(),
		Credentials: []credential.Source{pwSrc},
	})
	if err != nil {
		t.Fatalf("OpenSSHCommand(KindBasic): %v", err)
	}
	outPW, _ := io.ReadAll(convPW.Reader())
	_ = convPW.Close()
	if string(outPW) != "user=deploy-bot\n" {
		t.Fatalf("KindBasic username override output = %q, want user=deploy-bot", outPW)
	}

	// 4. Rejected credential reports OutcomeRejected AND preserves credential.ErrCredentialRefused cause (`REQ-credential-carrier-kind`)!
	badPW := &recordingCredSource{
		name: "bad-pw",
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(destSSH, "deploy-bot", "wrong-pw", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
	}
	_, rejErr := opener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:     transport.MustParseAddress("ssh://forge.example.com/org/repo.git"),
		Program:     "git-lfs-authenticate",
		Args:        []string{"upload"},
		Bounds:      transport.DefaultCarrierBounds(),
		Credentials: []credential.Source{badPW},
	})
	if !errors.Is(rejErr, transport.ErrCarrierFailure) || !errors.Is(rejErr, tssh.ErrAuthenticationFailed) || !errors.Is(rejErr, credential.ErrCredentialRefused) {
		t.Fatalf("rejected credential err = %v, want ErrCarrierFailure + ErrAuthenticationFailed + ErrCredentialRefused", rejErr)
	}
	if got := badPW.snapshotOutcomes(); len(got) != 1 || got[0] != credential.OutcomeRejected {
		t.Fatalf("rejected credential outcomes = %v, want [rejected]", got)
	}

	// 5. Outcome reporting failure on accepted handshake is retained as ErrSourceFailed (`REQ-credential-outcome-failure`),
	//    and empty sources yield ErrNoCredential without dialing!
	var noCredDials atomic.Int32
	noDialOpener := tssh.NewCommandOpener(tssh.CarrierOptions{
		Dialer: tssh.DialerFunc(func(_ context.Context, _, _ string) (net.Conn, error) {
			noCredDials.Add(1)
			return nil, errors.New("unexpected dial")
		}),
		HostKeyVerifier: hkVerifier,
		Auth:            tssh.CredentialAuthProvider("git"),
	})
	if _, noErr := noDialOpener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address: transport.MustParseAddress("ssh://forge.example.com/org/repo.git"),
		Program: "git-lfs-authenticate",
		Bounds:  transport.DefaultCarrierBounds(),
	}); !errors.Is(noErr, credential.ErrNoCredential) || noCredDials.Load() != 0 {
		t.Fatalf("empty credentials = %v (dials=%d), want ErrNoCredential with 0 dials", noErr, noCredDials.Load())
	}

	failApproveSrc := &recordingCredSource{
		name:       "fail-approve",
		outcomeErr: errors.New("helper store failed"),
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(destSSH, "deploy-bot", "top-secret-pw", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
	}
	if _, appErr := opener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:     transport.MustParseAddress("ssh://forge.example.com/org/repo.git"),
		Program:     "git-lfs-authenticate",
		Bounds:      transport.DefaultCarrierBounds(),
		Credentials: []credential.Source{failApproveSrc},
	}); !errors.Is(appErr, credential.ErrSourceFailed) {
		t.Fatalf("outcome failure on approve = %v, want credential.ErrSourceFailed", appErr)
	}

	// 6. External credential.SSHAlgorithmSigner negotiates RSA-SHA2-512 via adaptedCredentialSigner.
	extRSASrc := &recordingCredSource{
		name: "ext-rsa-algo",
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewSSHSigners(destSSH, "git", customRSAAlgoCredSigner{inner: rsaSigner.(gossh.AlgorithmSigner)})
			return c, cErr == nil, cErr
		},
	}
	convExtRSA, err := opener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:     transport.MustParseAddress("ssh://forge.example.com/org/repo.git"),
		Program:     "git-lfs-authenticate",
		Bounds:      transport.DefaultCarrierBounds(),
		Credentials: []credential.Source{extRSASrc},
	})
	if err != nil {
		t.Fatalf("OpenSSHCommand(external SSHAlgorithmSigner RSA): %v", err)
	}
	_, _ = io.ReadAll(convExtRSA.Reader())
	_ = convExtRSA.Close()
	if got := extRSASrc.snapshotOutcomes(); len(got) != 1 || got[0] != credential.OutcomeApproved {
		t.Fatalf("external SSHAlgorithmSigner outcomes = %v, want [approved]", got)
	}

	// 7. Chaining CredentialAuthProvider(unauthorized key) -> PublicKeyAuth(authorized key) rejects
	//    the unauthorized credential (NOT approving it!) while completing the handshake via fallback!
	unauthSigner := mustGenSigner(t)
	unauthCredSrc := &recordingCredSource{
		name: "unauth-cred-key",
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewSSHSigners(destSSH, "git", tssh.NewCredentialSigner(unauthSigner))
			return c, cErr == nil, cErr
		},
	}
	chainedCredOpener := tssh.NewCommandOpener(tssh.CarrierOptions{
		Dialer:          dialer,
		HostKeyVerifier: hkVerifier,
		Auth: tssh.ChainAuthProviders(
			tssh.CredentialAuthProvider("git"),
			tssh.PublicKeyAuth(rsaSigner),
		),
	})
	convChained, err := chainedCredOpener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:     transport.MustParseAddress("ssh://forge.example.com/org/repo.git"),
		Program:     "git-lfs-authenticate",
		Bounds:      transport.DefaultCarrierBounds(),
		Credentials: []credential.Source{unauthCredSrc},
	})
	if err != nil {
		t.Fatalf("OpenSSHCommand(CredentialAuthProvider -> fallback PublicKeyAuth): %v", err)
	}
	_, _ = io.ReadAll(convChained.Reader())
	_ = convChained.Close()
	if got := unauthCredSrc.snapshotOutcomes(); len(got) != 1 || got[0] != credential.OutcomeRejected {
		t.Fatalf("chained unauthorized credential outcomes = %v, want [rejected] (not approved)", got)
	}

	// 8. Transport drop mid-handshake (io.EOF) must NOT call Reject on stored credentials!
	dropSrc := &recordingCredSource{
		name: "drop-cred",
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(destSSH, "deploy-bot", "top-secret-pw", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
	}
	dropOpener := tssh.NewCommandOpener(tssh.CarrierOptions{
		Dialer: tssh.DialerFunc(func(_ context.Context, _, _ string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		}),
		HostKeyVerifier: hkVerifier,
		Auth:            tssh.CredentialAuthProvider("git"),
	})
	_, dropErr := dropOpener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:     transport.MustParseAddress("ssh://forge.example.com/org/repo.git"),
		Program:     "git-lfs-authenticate",
		Bounds:      transport.DefaultCarrierBounds(),
		Credentials: []credential.Source{dropSrc},
	})
	if dropErr == nil || errors.Is(dropErr, credential.ErrCredentialRefused) {
		t.Fatalf("transport drop err = %v, must not wrap ErrCredentialRefused", dropErr)
	}
	if got := dropSrc.snapshotOutcomes(); len(got) != 0 {
		t.Fatalf("transport drop outcomes = %v, want [] (zero Reject calls)", got)
	}

	// 9. Multi-factor SSH PartialSuccess (`publickey` accepted with PartialSuccessError -> `password` accepted)
	//    approves Factor 1 instead of rejecting it!
	mfaSrvCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			if string(key.Marshal()) == string(rsaSigner.PublicKey().Marshal()) {
				return nil, &gossh.PartialSuccessError{
					Next: gossh.ServerAuthCallbacks{
						PasswordCallback: func(_ gossh.ConnMetadata, pass []byte) (*gossh.Permissions, error) {
							if string(pass) == "mfa-second-factor" {
								return &gossh.Permissions{}, nil
							}
							return nil, errors.New("bad second factor")
						},
					},
				}
			}
			return nil, errors.New("unauthorized first factor")
		},
	}
	mfaSrvCfg.AddHostKey(hostSigner)

	mfaLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mfaWg sync.WaitGroup
	defer func() {
		_ = mfaLn.Close()
		mfaWg.Wait()
	}()
	mfaWg.Add(1)
	go func() {
		defer mfaWg.Done()
		sc, aErr := mfaLn.Accept()
		if aErr != nil {
			return
		}
		defer func() { _ = sc.Close() }()
		sOpts := tssh.DefaultServerConnOptions()
		sOpts.ServerConfig = mfaSrvCfg
		sOpts.Handler = tssh.SessionHandlerFunc(func(_ context.Context, sess *tssh.SessionContext) (uint32, error) {
			_, _ = sess.Channel.Write([]byte("mfa-ok\n"))
			return 0, nil
		})
		_ = tssh.ServeConn(ctx, sc, sOpts)
	}()

	mfaFactor1Src := &recordingCredSource{
		name: "mfa-factor1",
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewSSHSigners(destSSH, "git", tssh.NewCredentialSigner(rsaSigner))
			return c, cErr == nil, cErr
		},
	}
	mfaOpener := tssh.NewCommandOpener(tssh.CarrierOptions{
		Dialer: tssh.DialerFunc(func(dCtx context.Context, _, _ string) (net.Conn, error) {
			var nd net.Dialer
			return nd.DialContext(dCtx, "tcp", mfaLn.Addr().String())
		}),
		HostKeyVerifier: hkVerifier,
		Auth: tssh.ChainAuthProviders(
			tssh.CredentialAuthProvider("git"),
			tssh.PasswordAuth("mfa-second-factor"),
		),
	})
	mfaConv, err := mfaOpener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:     transport.MustParseAddress("ssh://forge.example.com/org/repo.git"),
		Program:     "git-lfs-authenticate",
		Bounds:      transport.DefaultCarrierBounds(),
		Credentials: []credential.Source{mfaFactor1Src},
	})
	if err != nil {
		t.Fatalf("OpenSSHCommand(MFA PartialSuccess): %v", err)
	}
	mfaOut, _ := io.ReadAll(mfaConv.Reader())
	_ = mfaConv.Close()
	if string(mfaOut) != "mfa-ok\n" {
		t.Fatalf("MFA output = %q, want mfa-ok", mfaOut)
	}
	if got := mfaFactor1Src.snapshotOutcomes(); len(got) != 1 || got[0] != credential.OutcomeApproved {
		t.Fatalf("MFA Factor 1 outcomes = %v, want [approved]", got)
	}

	// 10. Multi-source stateless []credential.Source fallback:
	//     - source[0] password skipped without OutcomeRejected when server only allows publickey
	//     - source[1] wrong public key rejected with OutcomeRejected
	//     - source[2] valid RSA public key accepted with OutcomeApproved on the same SSH connection!
	_, wrongEdPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wrongSigner, err := gossh.NewSignerFromKey(wrongEdPriv)
	if err != nil {
		t.Fatal(err)
	}

	pubKeyOnlySrvCfg := &gossh.ServerConfig{
		PublicKeyCallback: srvCfg.PublicKeyCallback,
	}
	pubKeyOnlySrvCfg.AddHostKey(hostSigner)

	var multiConnCount atomic.Int32
	multiLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var multiWg sync.WaitGroup
	defer func() {
		_ = multiLn.Close()
		multiWg.Wait()
	}()
	multiWg.Add(1)
	go func() {
		defer multiWg.Done()
		var connWg sync.WaitGroup
		defer connWg.Wait()
		for {
			sc, aErr := multiLn.Accept()
			if aErr != nil {
				return
			}
			multiConnCount.Add(1)
			connWg.Add(1)
			go func(conn net.Conn) {
				defer connWg.Done()
				defer func() { _ = conn.Close() }()
				sOpts := tssh.DefaultServerConnOptions()
				sOpts.ServerConfig = pubKeyOnlySrvCfg // allows publickey ONLY, not password!
				sOpts.Handler = tssh.SessionHandlerFunc(func(_ context.Context, sess *tssh.SessionContext) (uint32, error) {
					_, _ = sess.Channel.Write([]byte("multi-ok:\n"))
					return 0, nil
				})
				_ = tssh.ServeConn(ctx, conn, sOpts)
			}(sc)
		}
	}()

	disallowedPassSrc := &recordingCredSource{
		name: "disallowed-pass",
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(destSSH, "git", "unused-pass", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
	}
	wrongKeySrc := &recordingCredSource{
		name: "wrong-key",
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewSSHSigners(destSSH, "git", tssh.NewCredentialSigner(wrongSigner))
			return c, cErr == nil, cErr
		},
	}
	goodKeySrc := &recordingCredSource{
		name: "good-key",
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewSSHSigners(destSSH, "git", tssh.NewCredentialSigner(rsaSigner))
			return c, cErr == nil, cErr
		},
	}

	multiOpener := tssh.NewCommandOpener(tssh.CarrierOptions{
		Dialer: tssh.DialerFunc(func(dCtx context.Context, _, _ string) (net.Conn, error) {
			var nd net.Dialer
			return nd.DialContext(dCtx, "tcp", multiLn.Addr().String())
		}),
		HostKeyVerifier: hkVerifier,
		Auth:            tssh.CredentialAuthProvider("git"),
	})
	multiConv, err := multiOpener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:     transport.MustParseAddress("ssh://forge.example.com/org/repo.git"),
		Program:     "git-lfs-authenticate",
		Bounds:      transport.DefaultCarrierBounds(),
		Credentials: []credential.Source{disallowedPassSrc, wrongKeySrc, goodKeySrc},
	})
	if err != nil {
		t.Fatalf("OpenSSHCommand(multi-source fallback): %v", err)
	}
	multiOut, _ := io.ReadAll(multiConv.Reader())
	_ = multiConv.Close()
	if !strings.HasPrefix(string(multiOut), "multi-ok:") {
		t.Fatalf("multi-source SSH output = %q", multiOut)
	}
	if multiConnCount.Load() != 1 {
		t.Fatalf("expected same-user SSH fallback on 1 TCP connection, got %d", multiConnCount.Load())
	}
	if got := disallowedPassSrc.snapshotOutcomes(); len(got) != 0 {
		t.Fatalf("disallowed password source received unexpected outcomes %v (want none)", got)
	}
	if got := wrongKeySrc.snapshotOutcomes(); len(got) != 1 || got[0] != credential.OutcomeRejected {
		t.Fatalf("wrong key source outcomes = %v, want [rejected]", got)
	}
	if got := goodKeySrc.snapshotOutcomes(); len(got) != 1 || got[0] != credential.OutcomeApproved {
		t.Fatalf("good key source outcomes = %v, want [approved]", got)
	}

	// Single stateful credential.Source rotating across 3 candidates (disallowed password -> wrong key -> good key) succeeds!
	var rotStep atomic.Int32
	rotatingSingleSrc := &recordingCredSource{
		name: "rotating-single",
		getFn: func(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
			switch rotStep.Add(1) {
			case 1:
				c, cErr := credential.NewBasic(destSSH, "git", "skip-pw", credential.BasicOptions{})
				return c, cErr == nil, cErr
			case 2:
				c, cErr := credential.NewSSHSigners(destSSH, "git", tssh.NewCredentialSigner(wrongSigner))
				return c, cErr == nil, cErr
			default:
				c, cErr := credential.NewSSHSigners(destSSH, "git", tssh.NewCredentialSigner(rsaSigner))
				return c, cErr == nil, cErr
			}
		},
	}
	rotConv, err := multiOpener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:     transport.MustParseAddress("ssh://forge.example.com/org/repo.git"),
		Program:     "git-lfs-authenticate",
		Bounds:      transport.DefaultCarrierBounds(),
		Credentials: []credential.Source{rotatingSingleSrc},
	})
	if err != nil {
		t.Fatalf("OpenSSHCommand(single rotating source): %v", err)
	}
	_ = rotConv.Close()
}
