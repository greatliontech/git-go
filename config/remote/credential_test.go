package remote_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/stipulator/stipulate"
	gossh "golang.org/x/crypto/ssh"
	sshagent "golang.org/x/crypto/ssh/agent"
)

func TestMain(m *testing.M) {
	if os.Getenv("GITGO_CRED_HELPER_EARLY_CLOSE") == "1" {
		_ = os.Stdin.Close()
		_, _ = io.WriteString(os.Stdout, "username=live-bob\npassword=live-pass-456\n")
		os.Exit(0)
	}
	if os.Getenv("GITGO_CRED_HELPER_EARLY_EXIT_1") == "1" {
		_ = os.Stdin.Close()
		_, _ = io.WriteString(os.Stderr, "helper rejected early\n")
		os.Exit(1)
	}
	if mode := os.Getenv("GITGO_TAR_FILTER_EARLY_EXIT"); mode != "" {
		_ = os.Stdin.Close()
		if mode == "0" {
			_, _ = io.WriteString(os.Stdout, "SHORT-ARCHIVE-HEADER")
			os.Exit(0)
		}
		_, _ = io.WriteString(os.Stderr, "tar filter failed early\n")
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestTranslateCredentialConfigHelperSelectionStoreFilesTLSAndSSHKeys(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-helper-selection",
		"REQ-credential-store-files",
		"REQ-credential-ssh-sources",
		"REQ-credential-http-config",
		"REQ-credential-tls-client-types",
		"REQ-credential-tls-passphrase",
		"REQ-credential-program-ssh",
		"REQ-credential-http-single",
		"REQ-credential-http-owned-auth",
		"REQ-credential-http-challenge",
		"REQ-credential-http-empty",
		"REQ-credential-carrier-kind",
		"REQ-credential-release",
	)

	ctx := context.Background()
	tmpDir := t.TempDir()
	fix := mustWriteCertAndSSHFixtures(t, tmpDir, "my-key-passphrase")

	// 1. Credential helper selection: accumulates matching helpers in order, empty helper="" clears earlier ones,
	//    partial URL matching (`example.com`), and URL-scoped match runs BEFORE `useHttpPath=false` strips path!
	credView := mustSingleView(t, config.ScopeLocal, `
[credential]
	helper = stale-helper
	helper = ""
	helper = global-helper
	username = fallback-user
	useHttpPath = false
[credential "example.com"]
	helper = domain-helper
[credential "https://example.com/team/repo.git"]
	helper = repo-helper
	username = team-user
`)
	dest, err := credential.NewDestination("https", "example.com", "team/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	cc, err := remote.TranslateCredentialConfig(credView, dest, "", nil)
	if err != nil {
		t.Fatalf("TranslateCredentialConfig: %v", err)
	}
	if !slices.Equal(cc.Helpers, []string{"global-helper", "domain-helper", "repo-helper"}) {
		t.Fatalf("Helpers = %v, want [global-helper domain-helper repo-helper]", cc.Helpers)
	}
	if cc.Username != "team-user" || cc.UseHTTPPath {
		t.Fatalf("Username/UseHTTPPath = (%q, %v)", cc.Username, cc.UseHTTPPath)
	}
	// Explicit URL username wins over credential.username, and decoded `/` or `@` in username never spoofs host matching!
	ccExplicit, err := remote.TranslateCredentialConfig(credView, dest, "url-alice", nil)
	if err != nil || ccExplicit.Username != "url-alice" {
		t.Fatalf("explicit URL username = (%+v, %v)", ccExplicit, err)
	}
	spoofView := mustSingleView(t, config.ScopeLocal, `
[credential "https://domain"]
	helper = wrong-host-helper
[credential "https://example.com"]
	helper = right-host-helper
`)
	ccSpoof, err := remote.TranslateCredentialConfig(spoofView, dest, "domain/user@evil", nil)
	if err != nil || !slices.Equal(ccSpoof.Helpers, []string{"right-host-helper"}) {
		t.Fatalf("decoded slash/at in username spoofed host match: (%+v, %v)", ccSpoof, err)
	}

	// 2. NewConfiguredHelperSource: shell `!cmd`, short name `osxkeychain` -> `git-credential-osxkeychain`,
	//    program refusal dual error (`credential.ErrProgramRefused` & `program.ErrProgramRefused`), and stderr redaction!
	events := &eventCollector{}
	var seenProgs []string
	var approved atomic.Bool
	helperOpts := remote.DefaultHelperProcessOptions()
	helperOpts.Events = events
	helperOpts.Authorizer = host.ProgramAuthorizerFunc(func(_ context.Context, req host.ProgramRequest) (bool, error) {
		return req.Role == host.RoleCredentialHelper, nil
	})
	helperOpts.Streamer = host.ProgramStreamerFunc(func(_ context.Context, req host.ProgramRequest) (host.RunningProgram, error) {
		fullCmd := req.Program + " " + strings.Join(req.Args, " ")
		seenProgs = append(seenProgs, fullCmd)
		if strings.HasSuffix(fullCmd, " store") {
			approved.Store(true)
			return newMemCredHelperProc(nil, nil, 0), nil
		}
		return newMemCredHelperProc(
			[]byte("username=helper-bob\npassword=helper-secret-999\n"),
			[]byte("debug https://bob:helper-secret-999@example.com/team/repo.git\n"),
			0,
		), nil
	})

	shortView := mustSingleView(t, config.ScopeLocal, `
[credential]
	helper = customstore --flag
`)
	hSrc, err := remote.NewConfiguredHelperSource(shortView, helperOpts)
	if err != nil || hSrc == nil {
		t.Fatalf("NewConfiguredHelperSource: (%v, %v)", hSrc, err)
	}
	credOut, ok, err := hSrc.Get(ctx, credential.Request{Destination: dest, Now: time.Unix(1700000000, 0)})
	if err != nil || !ok || credOut.Username() != "helper-bob" || credOut.Password() != "helper-secret-999" {
		t.Fatalf("hSrc.Get = (%+v, %v, %v)", credOut, ok, err)
	}
	if len(seenProgs) != 1 || seenProgs[0] != "/bin/sh -c git credential-customstore --flag get" {
		t.Fatalf("seenProgs = %v", seenProgs)
	}
	for _, ev := range events.Snapshot() {
		if strings.Contains(string(ev.Message), "helper-secret-999") {
			t.Fatalf("secret leaked in helper stderr event: %q", ev.Message)
		}
	}
	if err := hSrc.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  credOut,
	}); err != nil || !approved.Load() {
		t.Fatalf("ReportOutcome = %v (approved=%v)", err, approved.Load())
	}

	// Refusal without ProgramAuthorizer matches BOTH credential.ErrProgramRefused and program.ErrProgramRefused!
	deniedOpts := remote.DefaultHelperProcessOptions()
	deniedSrc, err := remote.NewConfiguredHelperSource(shortView, deniedOpts)
	if err != nil {
		t.Fatal(err)
	}
	_, _, denyErr := deniedSrc.Get(ctx, credential.Request{Destination: dest})
	if !errors.Is(denyErr, credential.ErrProgramRefused) || !errors.Is(denyErr, host.ErrProgramRefused) {
		t.Fatalf("denyErr = %v, want both credential.ErrProgramRefused and program.ErrProgramRefused", denyErr)
	}
	var refusalIface interface{ IsProgramRefusal() bool }
	if !errors.As(denyErr, &refusalIface) || refusalIface == nil || !refusalIface.IsProgramRefusal() {
		t.Fatalf("errors.As(denyErr, IsProgramRefusal) = %v, want true", refusalIface)
	}

	// 3. Credential store paths (`~/.git-credentials`, `$XDG_CONFIG_HOME/git/credentials`) & `credentialStore.lockTimeoutMS`!
	homeDir := filepath.Join(tmpDir, "home")
	xdgDir := filepath.Join(tmpDir, "xdg")
	if err := os.MkdirAll(filepath.Join(xdgDir, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdgDir, "git", "credentials"), []byte("https://xdguser:xdgpass@example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	storeEnv := newTestEnv(tmpDir, homeDir, map[string]string{"XDG_CONFIG_HOME": xdgDir})
	paths := remote.ResolveCredentialStorePaths(storeEnv, "")
	if len(paths) != 2 || paths[0] != filepath.Join(homeDir, ".git-credentials") || paths[1] != filepath.Join(xdgDir, "git", "credentials") {
		t.Fatalf("ResolveCredentialStorePaths = %v", paths)
	}
	lockView := mustSingleView(t, config.ScopeLocal, "[credentialStore]\n\tlockTimeoutMS = -1\n")
	cStore, err := remote.OpenCredentialFileStore(lockView, storeEnv, "")
	if err != nil {
		t.Fatalf("OpenCredentialFileStore: %v", err)
	}
	defer func() { _ = cStore.Close() }()
	gotCred, found, err := cStore.Get(ctx, credential.Request{Destination: dest})
	if err != nil || !found || gotCred.Username() != "xdguser" {
		t.Fatalf("cStore.Get = (%+v, %v, %v)", gotCred, found, err)
	}

	// 4. TLS client certificates: PEM, DER, P12 refusal, ENG refusal, encrypted PEM without sslCertPasswordProtected vs with `scheme="cert"` passphrase source!
	if _, _, err := remote.LoadTLSClientCertificate(ctx, fix.certPath, fix.keyPath, credential.CertP12, credential.KeyPEM, false, nil, time.Now()); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("P12 err = %v, want ErrInvalidCredential", err)
	}
	if _, _, err := remote.LoadTLSClientCertificate(ctx, fix.certPath, fix.keyPath, credential.CertPEM, credential.KeyENG, false, nil, time.Now()); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("ENG err = %v, want ErrInvalidCredential", err)
	}
	if _, _, err := remote.LoadTLSClientCertificate(ctx, fix.certDERPath, fix.keyDERPath, credential.CertDER, credential.KeyDER, false, nil, time.Now()); err != nil {
		t.Fatalf("DER cert+key failed: %v", err)
	}
	// Encrypted PEM key without sslCertPasswordProtected fails immediately without prompting!
	promptCalls := 0
	passSource := &funcCredSource{
		name: "cert-pass",
		getFn: func(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
			promptCalls++
			if req.Destination.Scheme() != "cert" || req.Destination.HelperHost() != "" {
				return credential.Credential{}, false, errors.New("unexpected cert passphrase destination")
			}
			c, cErr := credential.NewBasic(req.Destination, "", "my-key-passphrase", credential.BasicOptions{})
			return c, true, cErr
		},
	}
	if _, _, err := remote.LoadTLSClientCertificate(ctx, fix.certPath, fix.encKeyPath, credential.CertPEM, credential.KeyPEM, false, []credential.Source{passSource}, time.Now()); !errors.Is(err, credential.ErrInvalidCredential) || promptCalls != 0 {
		t.Fatalf("encrypted key with passwordProtected=false: err=%v, promptCalls=%d", err, promptCalls)
	}
	if _, _, err := remote.LoadTLSClientCertificate(ctx, fix.certPath, fix.encKeyPath, credential.CertPEM, credential.KeyPEM, true, []credential.Source{passSource}, time.Now()); err != nil || promptCalls != 1 {
		t.Fatalf("encrypted key with passwordProtected=true: err=%v, promptCalls=%d", err, promptCalls)
	}

	// 5. SSH key files (unencrypted + encrypted via passphrase source) and Unix SSH agent dialer!
	sshAuthUnenc := remote.NewSSHKeyFilesAuthProvider(remote.SSHKeyFileOptions{
		KeyFiles:  []string{fix.sshKeyPath},
		HostFiles: file.NewHostFileReader(file.AllowAnyPath()),
	})
	methods, err := sshAuthUnenc.AuthMethods(ctx, tssh.AuthRequest{User: "git", Host: "example.com", Port: 22})
	if err != nil || len(methods) != 1 {
		t.Fatalf("SSH unencrypted key methods = (%d, %v)", len(methods), err)
	}
	sshAuthEnc := remote.NewSSHKeyFilesAuthProvider(remote.SSHKeyFileOptions{
		KeyFiles:         []string{fix.sshEncKeyPath},
		PassphraseSource: passSource,
		HostFiles:        file.NewHostFileReader(file.AllowAnyPath()),
	})
	methodsEnc, err := sshAuthEnc.AuthMethods(ctx, tssh.AuthRequest{User: "git", Host: "example.com", Port: 22})
	if err != nil || len(methodsEnc) != 1 {
		t.Fatalf("SSH encrypted key methods = (%d, %v)", len(methodsEnc), err)
	}
	// Zero-value SSHKeyFileOptions{HostFiles: nil} refuses host reads without touching disk!
	sshAuthNoHost := remote.NewSSHKeyFilesAuthProvider(remote.SSHKeyFileOptions{
		KeyFiles: []string{fix.sshKeyPath},
	})
	if _, noHostErr := sshAuthNoHost.AuthMethods(ctx, tssh.AuthRequest{User: "git", Host: "example.com", Port: 22}); !errors.Is(noHostErr, credential.ErrSourceFailed) {
		t.Fatalf("SSHKeyFileOptions(HostFiles=nil) err = %v, want credential.ErrSourceFailed", noHostErr)
	}
	if _, _, nilTLSErr := remote.LoadTLSClientCertificateWithHostFiles(ctx, fix.certPath, fix.keyPath, credential.CertPEM, credential.KeyPEM, false, nil, time.Now(), nil); !errors.Is(nilTLSErr, credential.ErrInvalidCredential) {
		t.Fatalf("LoadTLSClientCertificateWithHostFiles(nil) err = %v, want credential.ErrInvalidCredential", nilTLSErr)
	}
	if d := remote.NewHostSSHAgentDialer(host.NewEnvironment(host.EnvironmentOptions{GOOS: "linux"})); d != nil {
		t.Fatalf("expected nil AgentDialer when SSH_AUTH_SOCK is unset on linux")
	}
	if d := remote.NewHostSSHAgentDialer(newTestEnv(tmpDir, tmpDir, map[string]string{"SSH_AUTH_SOCK": filepath.Join(tmpDir, "agent.sock")})); d == nil {
		t.Fatalf("expected non-nil AgentDialer when SSH_AUTH_SOCK is set")
	}

	// 6. End-to-end HTTP challenge/proactive/owned-Authorization/emptyAuth integration via TranslateHTTPSettings!
	objs, refs, _, _ := mustSeedMemRepo(t, object.SHA1)
	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = objs
	upOpts.References = refs
	upHandler := transport.NewUploadPackHandler(upOpts)

	var authHeaders []string
	srvOpts := transport.DefaultHTTPServerOptions()
	srvOpts.BasePath = "/repo.git"
	srvOpts.RepositoryPath = "repo.git"
	srvOpts.SmartHandler = upHandler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = transport.ServeHTTPRequest(r.Context(), w, r, srvOpts, nil)
	}))
	defer srv.Close()

	memSrc := &funcCredSource{
		name: "mem-http",
		getFn: func(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(req.Destination, "http-user", "http-pass", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
	}

	// Owned extraHeader `Authorization:` suppresses credential-source injection (`REQ-credential-http-owned-auth`)!
	ownedAuthView := mustSingleView(t, config.ScopeLocal, "[http]\n\textraHeader = Authorization: Bearer caller-owned-token\n")
	ownedSettings, err := remote.TranslateHTTPSettings(ctx, ownedAuthView, newTestEnv(tmpDir, tmpDir, nil), nil, srv.URL+"/repo.git", remote.TranslateHTTPSettingsOptions{
		AllowCleartextCreds: true,
		Credentials:         []credential.Source{memSrc},
	})
	if err != nil {
		t.Fatal(err)
	}
	ownedCarrier, err := transport.NewHTTPCarrierFromSettings(ownedSettings.ClientSettings, ownedSettings.CarrierOptions)
	if err != nil {
		t.Fatal(err)
	}
	dOpts := transport.DefaultDialOptions()
	dOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "http", Carrier: ownedCarrier})
	dOpts.SchemePolicy = transport.AllowAllSchemes()
	if _, err := transport.ListRefs(ctx, srv.URL+"/repo.git", dOpts, transport.DefaultListRefsOptions()); err != nil {
		t.Fatalf("owned Authorization ListRefs: %v", err)
	}
	if len(authHeaders) == 0 || authHeaders[len(authHeaders)-1] != "Bearer caller-owned-token" {
		t.Fatalf("authHeaders = %v, want Bearer caller-owned-token", authHeaders)
	}

	// Standard challenge-then-credential flow (`REQ-credential-http-challenge`, `REQ-credential-http-single`)!
	authHeaders = nil
	chalSettings, err := remote.TranslateHTTPSettings(ctx, nil, newTestEnv(tmpDir, tmpDir, nil), nil, srv.URL+"/repo.git", remote.TranslateHTTPSettingsOptions{
		AllowCleartextCreds: true,
		Credentials:         []credential.Source{memSrc},
	})
	if err != nil {
		t.Fatal(err)
	}
	chalCarrier, err := transport.NewHTTPCarrierFromSettings(chalSettings.ClientSettings, chalSettings.CarrierOptions)
	if err != nil {
		t.Fatal(err)
	}
	dOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "http", Carrier: chalCarrier})
	dOpts.Credentials = []credential.Source{memSrc}
	if _, err := transport.ListRefs(ctx, srv.URL+"/repo.git", dOpts, transport.DefaultListRefsOptions()); err != nil {
		t.Fatalf("challenge ListRefs: %v", err)
	}
	if len(authHeaders) < 2 || authHeaders[0] != "" || !strings.HasPrefix(authHeaders[1], "Basic ") {
		t.Fatalf("challenge authHeaders = %v", authHeaders)
	}
}

func TestWindowsPipeHostAgentDialerAndDefaultSSHAuthProvider(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-forms",
		"REQ-credential-ssh-sources",
		"REQ-credential-outcomes",
		"REQ-credential-redact-cause",
		"REQ-credential-precedence",
		"REQ-credential-live",
	)

	ctx := context.Background()
	if remote.DefaultWindowsOpenSSHAgentPipe != `\\.\pipe\openssh-ssh-agent` {
		t.Fatalf("DefaultWindowsOpenSSHAgentPipe = %q", remote.DefaultWindowsOpenSSHAgentPipe)
	}

	// 1. WindowsPipeAgentDialer strict syntax validation ahead of cancelled context (`REQ-credential-precedence`).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	for _, invalidPipe := range []string{
		"",
		"/tmp/agent.sock",
		`\\server\share\pipe`,
		`\\.\C:\Users\agent`,
		`\\.\pipe\`,
		`\\.\pipe\trailing\`,
		`\\.\pipe\\emptyseg`,
		`\\.\pipe\.\dot`,
		`\\.\pipe\..\dotdot`,
		"\\\\.\\pipe\\nul\x00byte",
	} {
		d := remote.WindowsPipeAgentDialer(invalidPipe)
		if _, err := d.OpenAgent(cancelledCtx); !errors.Is(err, tssh.ErrAgentUnavailable) || errors.Is(err, context.Canceled) {
			t.Fatalf("WindowsPipeAgentDialer(%q) on cancelled ctx = %v, want ErrAgentUnavailable ahead of context.Canceled", invalidPipe, err)
		}
	}

	validPipeDialer := remote.WindowsPipeAgentDialer(`//./pipe/openssh-ssh-agent`)
	if _, err := validPipeDialer.OpenAgent(cancelledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("WindowsPipeAgentDialer(valid, cancelled ctx) = %v, want context.Canceled", err)
	}

	// 2. NewHostSSHAgentDialer matrix across linux & windows snapshots.
	if d := remote.NewHostSSHAgentDialer(host.NewEnvironment(host.EnvironmentOptions{
		GOOS: "windows",
		Env:  map[string]string{"SSH_AUTH_SOCK": ""},
	})); d != nil {
		t.Fatal("expected nil AgentDialer when SSH_AUTH_SOCK is explicitly empty on windows")
	}
	if d := remote.NewHostSSHAgentDialer(host.NewEnvironment(host.EnvironmentOptions{
		GOOS: "linux",
		Env:  map[string]string{"SSH_AUTH_SOCK": ""},
	})); d != nil {
		t.Fatal("expected nil AgentDialer when SSH_AUTH_SOCK is explicitly empty on linux")
	}
	if d := remote.NewHostSSHAgentDialer(host.NewEnvironment(host.EnvironmentOptions{
		GOOS: "windows",
	})); d == nil {
		t.Fatal("expected default Windows pipe dialer when SSH_AUTH_SOCK is unset on windows")
	}

	// 3. Loopback TCP gossh.NewServerConn handshake proving fallback when:
	//    (a) Agent holds an unauthorized key and ~/.ssh/id_ed25519 holds the authorized key (via NewDefaultSSHAuthProvider)!
	//    (b) KeyFiles[0] holds an unauthorized key and Agent holds the authorized key (via NewSSHKeyFilesAuthProvider)!
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := gossh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	_, unauthPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	unauthPEMBlock, err := gossh.MarshalPrivateKey(unauthPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	unauthPEM := pem.EncodeToMemory(unauthPEMBlock)

	_, authPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSigner, err := gossh.NewSignerFromKey(authPriv)
	if err != nil {
		t.Fatal(err)
	}
	authPEMBlock, err := gossh.MarshalPrivateKey(authPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	authPEM := pem.EncodeToMemory(authPEMBlock)

	srvCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			if string(key.Marshal()) == string(authSigner.PublicKey().Marshal()) {
				return &gossh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized public key")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	runLoopbackHandshake := func(methods []gossh.AuthMethod) error {
		ln, lErr := net.Listen("tcp", "127.0.0.1:0")
		if lErr != nil {
			t.Fatal(lErr)
		}
		var hsWg sync.WaitGroup
		hsWg.Add(1)
		go func() {
			defer hsWg.Done()
			sc, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			defer func() { _ = sc.Close() }()
			sConn, chs, reqs, sErr := gossh.NewServerConn(sc, srvCfg)
			if sErr != nil {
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
			_ = sConn.Close()
			reqWg.Wait()
		}()
		cConn, dErr := net.Dial("tcp", ln.Addr().String())
		if dErr != nil {
			_ = ln.Close()
			hsWg.Wait()
			return dErr
		}
		cliConn, _, _, hsErr := gossh.NewClientConn(cConn, ln.Addr().String(), &gossh.ClientConfig{
			User:            "git",
			Auth:            methods,
			HostKeyCallback: gossh.FixedHostKey(hostSigner.PublicKey()),
		})
		if cliConn != nil {
			_ = cliConn.Close()
		}
		_ = cConn.Close()
		_ = ln.Close()
		hsWg.Wait()
		return hsErr
	}

	type agentJob struct {
		ring sshagent.Agent
		conn net.Conn
	}
	agentJobs := make(chan agentJob, 16)
	var agentWg sync.WaitGroup
	for range 4 {
		agentWg.Add(1)
		go func() {
			defer agentWg.Done()
			for job := range agentJobs {
				_ = sshagent.ServeAgent(job.ring, job.conn)
				_ = job.conn.Close()
			}
		}()
	}
	defer func() {
		close(agentJobs)
		agentWg.Wait()
	}()

	unauthRing := sshagent.NewKeyring()
	if err := unauthRing.Add(sshagent.AddedKey{PrivateKey: unauthPriv, Comment: "unauth-agent-key"}); err != nil {
		t.Fatal(err)
	}
	var pipeOpenedPath atomic.Value
	pipeEnv := host.NewEnvironment(host.EnvironmentOptions{
		GOOS:    "windows",
		HomeDir: opt.Of("/secret/home/alice"),
		OpenWindowsNamedPipe: func(_ context.Context, p string) (io.ReadWriteCloser, error) {
			pipeOpenedPath.Store(p)
			c1, c2 := net.Pipe()
			agentJobs <- agentJob{ring: unauthRing, conn: c2}
			return c1, nil
		},
	})
	memHostFiles := config.HostFileReaderFunc(func(_ context.Context, p string) ([]byte, bool, error) {
		if filepath.ToSlash(p) == "/secret/home/alice/.ssh/id_ed25519" {
			return slices.Clone(authPEM), true, nil
		}
		return nil, false, nil
	})

	defAuth := remote.NewDefaultSSHAuthProvider(pipeEnv, memHostFiles)
	defMethods, err := defAuth.AuthMethods(ctx, tssh.AuthRequest{Host: "forge.example.com", User: "git", Port: 22})
	if err != nil || len(defMethods) != 1 {
		t.Fatalf("NewDefaultSSHAuthProvider methods = (%d, %v), want 1 merged publickey method", len(defMethods), err)
	}
	if gotPipe, _ := pipeOpenedPath.Load().(string); gotPipe != remote.DefaultWindowsOpenSSHAgentPipe {
		t.Fatalf("opened Windows pipe = %q, want %q", gotPipe, remote.DefaultWindowsOpenSSHAgentPipe)
	}
	if hsErr := runLoopbackHandshake(defMethods); hsErr != nil {
		t.Fatalf("NewDefaultSSHAuthProvider loopback handshake (unauth agent -> auth ~/.ssh/id_ed25519) failed: %v", hsErr)
	}

	// 3b. NewSSHKeyFilesAuthProvider(UseAgent: true) merges KeyFiles[0] (unauthorized) + Agent (authorized) into 1 AuthMethod!
	authRing := sshagent.NewKeyring()
	if err := authRing.Add(sshagent.AddedKey{PrivateKey: authPriv, Comment: "auth-agent-key"}); err != nil {
		t.Fatal(err)
	}
	authAgentDialer := tssh.AgentDialerFunc(func(_ context.Context) (io.ReadWriteCloser, error) {
		c1, c2 := net.Pipe()
		agentJobs <- agentJob{ring: authRing, conn: c2}
		return c1, nil
	})
	kfAuth := remote.NewSSHKeyFilesAuthProvider(remote.SSHKeyFileOptions{
		KeyFiles: []string{"/keys/id_unauth"},
		HostFiles: config.HostFileReaderFunc(func(_ context.Context, p string) ([]byte, bool, error) {
			if p == "/keys/id_unauth" {
				return slices.Clone(unauthPEM), true, nil
			}
			return nil, false, nil
		}),
		UseAgent: true,
		AgentOptions: tssh.AgentAuthOptions{
			Dialer:      authAgentDialer,
			IdleTimeout: 5 * time.Second,
		},
	})
	kfMethods, err := kfAuth.AuthMethods(ctx, tssh.AuthRequest{Host: "forge.example.com", User: "git", Port: 22})
	if err != nil || len(kfMethods) != 1 {
		t.Fatalf("NewSSHKeyFilesAuthProvider(merged) = (%d, %v), want 1 merged publickey method", len(kfMethods), err)
	}
	if hsErr := runLoopbackHandshake(kfMethods); hsErr != nil {
		t.Fatalf("NewSSHKeyFilesAuthProvider loopback handshake (unauth keyfile -> auth agent) failed: %v", hsErr)
	}

	// 4. Error precedence when len(signers) == 0 in NewDefaultSSHAuthProvider:
	//    (a) Opportunistic Windows default pipe fs.ErrNotExist + absent keys -> ErrNoCredential
	notExistWinEnv := host.NewEnvironment(host.EnvironmentOptions{
		GOOS:    "windows",
		HomeDir: opt.Of("/secret/home/alice"),
		OpenWindowsNamedPipe: func(context.Context, string) (io.ReadWriteCloser, error) {
			return nil, fs.ErrNotExist
		},
	})
	absentFiles := config.HostFileReaderFunc(func(context.Context, string) ([]byte, bool, error) {
		return nil, false, filetree.ErrOutsideRoot
	})
	if _, err := remote.NewDefaultSSHAuthProvider(notExistWinEnv, absentFiles).AuthMethods(ctx, tssh.AuthRequest{Host: "forge.example.com", User: "git", Port: 22}); !errors.Is(err, credential.ErrNoCredential) {
		t.Fatalf("unset Windows pipe ErrNotExist + ErrOutsideRoot keys = %v, want ErrNoCredential", err)
	}

	//    (b) Live 0-key agent -> clean decline (ErrNoCredential, NOT ErrAgentUnavailable)
	emptyRing := sshagent.NewKeyring()
	emptyAgEnv := host.NewEnvironment(host.EnvironmentOptions{
		GOOS: "windows",
		OpenWindowsNamedPipe: func(context.Context, string) (io.ReadWriteCloser, error) {
			c1, c2 := net.Pipe()
			agentJobs <- agentJob{ring: emptyRing, conn: c2}
			return c1, nil
		},
	})
	if _, err := remote.NewDefaultSSHAuthProvider(emptyAgEnv, nil).AuthMethods(ctx, tssh.AuthRequest{Host: "forge.example.com", User: "git", Port: 22}); !errors.Is(err, credential.ErrNoCredential) {
		t.Fatalf("live 0-key agent = %v, want ErrNoCredential", err)
	}

	//    (c) InvalidCredentialError > SourceFailedError (with redacted basename!) > agentErr > NoCredentialError
	deadExplicitEnv := host.NewEnvironment(host.EnvironmentOptions{
		GOOS:    "linux",
		HomeDir: opt.Of("/secret/private-dir/alice"),
		Env:     map[string]string{"SSH_AUTH_SOCK": "/nonexistent/dead-agent.sock"},
	})
	corruptAndIOFiles := config.HostFileReaderFunc(func(_ context.Context, p string) ([]byte, bool, error) {
		if strings.HasSuffix(p, "id_ed25519") {
			return []byte("not-a-valid-private-key"), true, nil
		}
		if strings.HasSuffix(p, "id_rsa") {
			return nil, false, errors.New("disk I/O failure")
		}
		return nil, false, nil
	})
	if _, err := remote.NewDefaultSSHAuthProvider(deadExplicitEnv, corruptAndIOFiles).AuthMethods(ctx, tssh.AuthRequest{Host: "forge.example.com", User: "git", Port: 22}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("precedence (corrupt + I/O + dead agent) = %v, want ErrInvalidCredential", err)
	}

	ioOnlyFiles := config.HostFileReaderFunc(func(_ context.Context, p string) ([]byte, bool, error) {
		if strings.HasSuffix(p, "id_rsa") {
			return nil, false, errors.New("permission denied on /secret/private-dir/alice/.ssh/id_rsa")
		}
		return nil, false, nil
	})
	_, ioErr := remote.NewDefaultSSHAuthProvider(deadExplicitEnv, ioOnlyFiles).AuthMethods(ctx, tssh.AuthRequest{Host: "forge.example.com", User: "git", Port: 22})
	if !errors.Is(ioErr, credential.ErrSourceFailed) {
		t.Fatalf("precedence (I/O + dead agent) = %v, want ErrSourceFailed", ioErr)
	}
	if strings.Contains(ioErr.Error(), "/secret/private-dir/alice") || !strings.Contains(ioErr.Error(), "id_rsa") {
		t.Fatalf("SourceFailedError failed to redact directory path to basename: %q", ioErr.Error())
	}

	if _, agErr := remote.NewDefaultSSHAuthProvider(deadExplicitEnv, absentFiles).AuthMethods(ctx, tssh.AuthRequest{Host: "forge.example.com", User: "git", Port: 22}); !errors.Is(agErr, tssh.ErrAgentUnavailable) {
		t.Fatalf("precedence (dead explicit SSH_AUTH_SOCK) = %v, want ErrAgentUnavailable", agErr)
	}

	// 5. Verify rawSrc private-key buffers are zeroed in place, SSH passphrase misses redact directory paths,
	//    and PreferInProcessSSH wires default SSH auth when SSHAuthProvider is omitted.
	liveBuf := slices.Clone(authPEM)
	zeroCheckFiles := config.HostFileReaderFunc(func(_ context.Context, _ string) ([]byte, bool, error) {
		return liveBuf, true, nil
	})
	if _, zErr := remote.NewSSHKeyFilesAuthProvider(remote.SSHKeyFileOptions{
		KeyFiles:  []string{"/secret/dir/id_live"},
		HostFiles: zeroCheckFiles,
	}).AuthMethods(ctx, tssh.AuthRequest{Host: "forge.example.com", User: "git", Port: 22}); zErr != nil {
		t.Fatalf("NewSSHKeyFilesAuthProvider(zeroCheck): %v", zErr)
	}
	for i, b := range liveBuf {
		if b != 0 {
			t.Fatalf("rawSrc byte %d = %d, want 0 (private key buffer not zeroed in place)", i, b)
		}
	}

	encBlock, err := gossh.MarshalPrivateKeyWithPassphrase(authPriv, "", []byte("passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	encPEM := pem.EncodeToMemory(encBlock)
	missPassAuth := remote.NewSSHKeyFilesAuthProvider(remote.SSHKeyFileOptions{
		KeyFiles: []string{"/secret/private-dir/id_enc"},
		HostFiles: config.HostFileReaderFunc(func(_ context.Context, _ string) ([]byte, bool, error) {
			return slices.Clone(encPEM), true, nil
		}),
		PassphraseSource: &funcCredSource{
			name: "empty-pass",
			getFn: func(context.Context, credential.Request) (credential.Credential, bool, error) {
				return credential.Credential{}, false, nil
			},
		},
	})
	_, missErr := missPassAuth.AuthMethods(ctx, tssh.AuthRequest{Host: "forge.example.com", User: "git", Port: 22})
	if !errors.Is(missErr, credential.ErrNoCredential) {
		t.Fatalf("missing SSH key passphrase = %v, want ErrNoCredential", missErr)
	}
	if strings.Contains(missErr.Error(), "/secret/private-dir") || !strings.Contains(missErr.Error(), "id_enc") {
		t.Fatalf("SSH passphrase miss leaked directory path: %q", missErr.Error())
	}

	carrierSet, _, err := remote.BuildLikeGitCarrierSet(ctx, remote.LikeGitCarrierSetOptions{
		PreferInProcessSSH: true,
		SSHHostKeyVerifier: tssh.PinnedHostKeysVerifier(hostSigner.PublicKey()),
		Environment:        host.NewEnvironment(host.EnvironmentOptions{}),
	})
	if err != nil {
		t.Fatalf("BuildLikeGitCarrierSet(PreferInProcessSSH): %v", err)
	}
	sshCar, ok := carrierSet.Lookup("ssh")
	if !ok || sshCar == nil {
		t.Fatal("expected ssh carrier in BuildLikeGitCarrierSet")
	}
	_, openNoCredErr := sshCar.Open(ctx, transport.ServiceRequest{
		Address: transport.MustParseAddress("ssh://git@forge.example.com/org/repo.git"),
		Service: transport.ServiceUploadPack,
		Bounds:  transport.DefaultCarrierBounds(),
	})
	if !errors.Is(openNoCredErr, credential.ErrNoCredential) {
		t.Fatalf("PreferInProcessSSH default Auth Open(empty env) = %v, want ErrNoCredential (not nil AuthProvider)", openNoCredErr)
	}
}

func TestConfiguredHelperSourceBrokenPipeToleranceAndNonPipeWriteFailure(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-helper-write",
		"REQ-credential-helper-outcomes",
		"REQ-credential-outcomes",
		"REQ-credential-redact",
	)

	ctx := context.Background()
	dest, err := credential.NewDestination("https", "example.com", "team/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	view := mustSingleView(t, config.ScopeLocal, "[credential]\n\thelper = !static-helper\n")

	// 1. Deterministic closed-reader OS pipe on Stdin: when the helper exits 0 without
	// reading stdin, Get and ReportOutcome (store/erase) succeed despite EPIPE / ERROR_BROKEN_PIPE.
	brokenPipeOpts := remote.DefaultHelperProcessOptions()
	brokenPipeOpts.Authorizer = host.AllowProgramRoles(host.RoleCredentialHelper)
	brokenPipeOpts.Streamer = host.ProgramStreamerFunc(func(context.Context, host.ProgramRequest) (host.RunningProgram, error) {
		rPipe, wPipe, pErr := os.Pipe()
		if pErr != nil {
			return nil, pErr
		}
		_ = rPipe.Close()
		return &customStdinHelperProc{
			stdin:    wPipe,
			stdout:   []byte("username=pipe-alice\npassword=pipe-secret-123\n"),
			exitCode: 0,
		}, nil
	})
	pipeSrc, err := remote.NewConfiguredHelperSource(view, brokenPipeOpts)
	if err != nil {
		t.Fatalf("NewConfiguredHelperSource(brokenPipe): %v", err)
	}
	gotCred, ok, err := pipeSrc.Get(ctx, credential.Request{Destination: dest, Now: time.Unix(1700000000, 0)})
	if err != nil || !ok || gotCred.Username() != "pipe-alice" || gotCred.Password() != "pipe-secret-123" {
		t.Fatalf("pipeSrc.Get = (%+v, %v, %v), want pipe-alice credential", gotCred, ok, err)
	}
	for _, kind := range []credential.OutcomeKind{credential.OutcomeApproved, credential.OutcomeRejected} {
		if err := pipeSrc.ReportOutcome(ctx, credential.Outcome{
			Kind:        kind,
			Destination: dest,
			Credential:  gotCred,
		}); err != nil {
			t.Fatalf("pipeSrc.ReportOutcome(%v) = %v, want nil", kind, err)
		}
	}

	// 2. Broken pipe paired with non-zero helper exit still fails as ErrSourceFailed and emits redacted stderr.
	failEvents := &eventCollector{}
	failPipeOpts := remote.DefaultHelperProcessOptions()
	failPipeOpts.Events = failEvents
	failPipeOpts.Authorizer = host.AllowProgramRoles(host.RoleCredentialHelper)
	failPipeOpts.Streamer = host.ProgramStreamerFunc(func(context.Context, host.ProgramRequest) (host.RunningProgram, error) {
		rPipe, wPipe, pErr := os.Pipe()
		if pErr != nil {
			return nil, pErr
		}
		_ = rPipe.Close()
		return &customStdinHelperProc{
			stdin:    wPipe,
			stderr:   []byte("fatal https://bob:leak-token-777@example.com/team/repo.git\n"),
			exitCode: 1,
		}, nil
	})
	failPipeSrc, err := remote.NewConfiguredHelperSource(view, failPipeOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, fErr := failPipeSrc.Get(ctx, credential.Request{Destination: dest}); !errors.Is(fErr, credential.ErrSourceFailed) {
		t.Fatalf("failPipeSrc.Get = %v, want credential.ErrSourceFailed", fErr)
	}
	snaps := failEvents.Snapshot()
	if len(snaps) != 1 || strings.Contains(string(snaps[0].Message), "leak-token-777") {
		t.Fatalf("failEvents = %+v, want 1 redacted stderr event", snaps)
	}

	// 3. Non-broken-pipe write error (such as writing to an already-closed local descriptor) fails as ErrSourceFailed.
	closedStdinOpts := remote.DefaultHelperProcessOptions()
	closedStdinOpts.Authorizer = host.AllowProgramRoles(host.RoleCredentialHelper)
	closedStdinOpts.Streamer = host.ProgramStreamerFunc(func(context.Context, host.ProgramRequest) (host.RunningProgram, error) {
		rPipe, wPipe, pErr := os.Pipe()
		if pErr != nil {
			return nil, pErr
		}
		_ = rPipe.Close()
		_ = wPipe.Close()
		return &customStdinHelperProc{
			stdin:    wPipe,
			stdout:   []byte("username=ignored\npassword=ignored\n"),
			exitCode: 0,
		}, nil
	})
	closedSrc, err := remote.NewConfiguredHelperSource(view, closedStdinOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, cErr := closedSrc.Get(ctx, credential.Request{Destination: dest}); !errors.Is(cErr, credential.ErrSourceFailed) {
		t.Fatalf("closedSrc.Get = %v, want credential.ErrSourceFailed", cErr)
	}

	// 4. End-to-end live subprocess helper (`os.Executable()`, portable across Unix and Windows
	// even when `sh.exe` is absent) closing stdin immediately while `in.Write` streams ~768 KiB
	// of `WWWAuth` lines exceeding OS pipe buffers so `in.Write` deterministically hits `IsBrokenPipe`.
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	helperLine := `!"` + strings.ReplaceAll(exe, `"`, `\"`) + `"`
	liveView := mustSingleView(t, config.ScopeLocal, "[credential]\n\thelper = "+quoteINIValue(helperLine)+"\n")
	liveOpts := remote.DefaultHelperProcessOptions()
	liveOpts.Env = append(os.Environ(), "GITGO_CRED_HELPER_EARLY_CLOSE=1")
	liveOpts.Authorizer = host.AllowProgramRoles(host.RoleCredentialHelper)
	liveOpts.Streamer = host.ExecProgramStreamer()
	liveSrc, err := remote.NewConfiguredHelperSource(liveView, liveOpts)
	if err != nil {
		t.Fatal(err)
	}
	largeChallenge := `Bearer realm="example", challenge="` + strings.Repeat("x", 32768) + `"`
	liveCred, liveOK, liveErr := liveSrc.Get(ctx, credential.Request{
		Destination: dest,
		WWWAuth:     slices.Repeat([]string{largeChallenge}, 24),
		Now:         time.Unix(1700000000, 0),
	})
	if liveErr != nil || !liveOK || liveCred.Username() != "live-bob" || liveCred.Password() != "live-pass-456" {
		t.Fatalf("liveSrc.Get = (%+v, %v, %v), want live-bob credential", liveCred, liveOK, liveErr)
	}

	// 5. IdleBound timeouts during StartProgram, blocked Stdin.Write, Get, Approve, and Reject
	// preserve LimitName="idle", non-zero Limit, and exact Phase without double-wrapping, and
	// RefuseProgramStreamer preserves dual ErrProgramRefused.
	refusedStreamerOpts := remote.DefaultHelperProcessOptions()
	refusedStreamerOpts.Authorizer = host.AllowProgramRoles(host.RoleCredentialHelper)
	refusedStreamerOpts.Streamer = host.RefuseProgramStreamer()
	refusedStreamerSrc, err := remote.NewConfiguredHelperSource(view, refusedStreamerOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, rErr := refusedStreamerSrc.Get(ctx, credential.Request{Destination: dest}); !errors.Is(rErr, credential.ErrProgramRefused) || !errors.Is(rErr, host.ErrProgramRefused) {
		t.Fatalf("RefuseProgramStreamer Get = %v, want dual ErrProgramRefused", rErr)
	}

	assertIdleTimeout := func(err error, wantPhase credential.Phase) {
		t.Helper()
		var sf *credential.SourceFailedError
		if !errors.Is(err, credential.ErrSourceFailed) || !errors.As(err, &sf) || sf == nil {
			t.Fatalf("idle timeout err = %v, want *credential.SourceFailedError", err)
		}
		if sf.Phase != wantPhase || sf.LimitName != "idle" || sf.Limit != 10 || sf.Destination.IsZero() {
			t.Fatalf("idle SourceFailedError = %+v, want Phase=%s LimitName=idle Limit=10", sf, wantPhase)
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			t.Fatalf("idle timeout leaked context sentinel while caller ctx is active: %v", err)
		}
		if strings.Count(err.Error(), "credential: source failed") != 1 {
			t.Fatalf("idle timeout error double-wrapped: %q", err.Error())
		}
	}

	// 5a. StartProgram blocking until runCtx expires.
	startTimeoutOpts := remote.DefaultHelperProcessOptions()
	startTimeoutOpts.Source.Limits.IdleBound = 10 * time.Millisecond
	startTimeoutOpts.Authorizer = host.AllowProgramRoles(host.RoleCredentialHelper)
	startTimeoutOpts.Streamer = host.ProgramStreamerFunc(func(runCtx context.Context, _ host.ProgramRequest) (host.RunningProgram, error) {
		<-runCtx.Done()
		return nil, runCtx.Err()
	})
	startTimeoutSrc, err := remote.NewConfiguredHelperSource(view, startTimeoutOpts)
	if err != nil {
		t.Fatal(err)
	}
	_, _, startErr := startTimeoutSrc.Get(ctx, credential.Request{Destination: dest})
	assertIdleTimeout(startErr, credential.PhaseGet)

	// 5b. Blocked Stdin.Write until runCtx expires.
	writeTimeoutOpts := remote.DefaultHelperProcessOptions()
	writeTimeoutOpts.Source.Limits.IdleBound = 10 * time.Millisecond
	writeTimeoutOpts.Authorizer = host.AllowProgramRoles(host.RoleCredentialHelper)
	writeTimeoutOpts.Streamer = host.ProgramStreamerFunc(func(runCtx context.Context, _ host.ProgramRequest) (host.RunningProgram, error) {
		return &blockingWriteHelperProc{ctx: runCtx}, nil
	})
	writeTimeoutSrc, err := remote.NewConfiguredHelperSource(view, writeTimeoutOpts)
	if err != nil {
		t.Fatal(err)
	}
	_, _, writeErr := writeTimeoutSrc.Get(ctx, credential.Request{Destination: dest})
	assertIdleTimeout(writeErr, credential.PhaseGet)

	// 5c. Post-Wait idle timeout across Get (PhaseGet), Approve (PhaseApprove), and Reject (PhaseReject).
	waitTimeoutOpts := remote.DefaultHelperProcessOptions()
	waitTimeoutOpts.Source.Limits.IdleBound = 10 * time.Millisecond
	waitTimeoutOpts.Authorizer = host.AllowProgramRoles(host.RoleCredentialHelper)
	waitTimeoutOpts.Streamer = host.ProgramStreamerFunc(func(runCtx context.Context, _ host.ProgramRequest) (host.RunningProgram, error) {
		return &blockingWaitHelperProc{ctx: runCtx}, nil
	})
	waitTimeoutSrc, err := remote.NewConfiguredHelperSource(view, waitTimeoutOpts)
	if err != nil {
		t.Fatal(err)
	}
	_, _, waitGetErr := waitTimeoutSrc.Get(ctx, credential.Request{Destination: dest})
	assertIdleTimeout(waitGetErr, credential.PhaseGet)
	assertIdleTimeout(waitTimeoutSrc.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  gotCred,
	}), credential.PhaseApprove)
	assertIdleTimeout(waitTimeoutSrc.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeRejected,
		Destination: dest,
		Credential:  gotCred,
	}), credential.PhaseReject)
}

func quoteINIValue(s string) string {
	repl := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + repl.Replace(s) + `"`
}

type blockingWriteHelperProc struct {
	ctx context.Context
}

func (p *blockingWriteHelperProc) Stdin() io.WriteCloser { return p }
func (p *blockingWriteHelperProc) Stdout() io.ReadCloser { return nil }
func (p *blockingWriteHelperProc) Stderr() []byte        { return nil }
func (p *blockingWriteHelperProc) Wait() (int, error)    { return -1, p.ctx.Err() }
func (p *blockingWriteHelperProc) Close() error          { return nil }
func (p *blockingWriteHelperProc) Write([]byte) (int, error) {
	<-p.ctx.Done()
	return 0, p.ctx.Err()
}

type blockingWaitHelperProc struct {
	ctx   context.Context
	stdin nopWriteBuf
}

func (p *blockingWaitHelperProc) Stdin() io.WriteCloser { return &p.stdin }
func (p *blockingWaitHelperProc) Stdout() io.ReadCloser { return nil }
func (p *blockingWaitHelperProc) Stderr() []byte        { return nil }
func (p *blockingWaitHelperProc) Wait() (int, error) {
	<-p.ctx.Done()
	return -1, p.ctx.Err()
}
func (p *blockingWaitHelperProc) Close() error { return nil }

type customStdinHelperProc struct {
	stdin    io.WriteCloser
	stdout   []byte
	stderr   []byte
	exitCode int
}

func (p *customStdinHelperProc) Stdin() io.WriteCloser { return p.stdin }
func (p *customStdinHelperProc) Stdout() io.ReadCloser {
	return io.NopCloser(strings.NewReader(string(p.stdout)))
}
func (p *customStdinHelperProc) Stderr() []byte     { return slices.Clone(p.stderr) }
func (p *customStdinHelperProc) Wait() (int, error) { return p.exitCode, nil }
func (p *customStdinHelperProc) Close() error {
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	return nil
}

type funcCredSource struct {
	name  string
	getFn func(context.Context, credential.Request) (credential.Credential, bool, error)
}

func (s *funcCredSource) Name() string { return s.name }
func (s *funcCredSource) Get(ctx context.Context, req credential.Request) (credential.Credential, bool, error) {
	return s.getFn(ctx, req)
}
func (s *funcCredSource) ReportOutcome(context.Context, credential.Outcome) error { return nil }

func TestConfiguredHelperLargeStdinEarlyExit1AndTruthfulAuthorizerError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dest, err := credential.NewDestination("https", "example.com", "team/repo.git")
	if err != nil {
		t.Fatalf("NewDestination: %v", err)
	}
	largeChallenge := `Bearer realm="example", challenge="` + strings.Repeat("x", 32768) + `"`
	largeReq := credential.Request{
		Destination: dest,
		WWWAuth:     slices.Repeat([]string{largeChallenge}, 16), // ~512 KiB (>256 KiB OS pipe buffer)
	}

	// 1. Live helper closing stdin immediately and exiting 1 under >256 KiB input must not deadlock and must surface helper failure!
	helperLine := `!"` + strings.ReplaceAll(exe, `"`, `\"`) + `"`
	earlyExit1View := mustSingleView(t, config.ScopeLocal, "[credential]\n\thelper = "+quoteINIValue(helperLine)+"\n")
	earlyExit1Opts := remote.DefaultHelperProcessOptions()
	earlyExit1Opts.Authorizer = host.AllowProgramRoles(host.RoleCredentialHelper)
	earlyExit1Opts.Streamer = host.ExecProgramStreamer()
	earlyExit1Opts.Env = append(os.Environ(), "GITGO_CRED_HELPER_EARLY_EXIT_1=1")
	earlyExit1Src, err := remote.NewConfiguredHelperSource(earlyExit1View, earlyExit1Opts)
	if err != nil {
		t.Fatalf("NewConfiguredHelperSource: %v", err)
	}
	var srcFailed *credential.SourceFailedError
	if _, _, gErr := earlyExit1Src.Get(ctx, largeReq); !errors.Is(gErr, credential.ErrSourceFailed) || !errors.As(gErr, &srcFailed) {
		t.Fatalf("early-exit-1 helper Get = %v, want *credential.SourceFailedError", gErr)
	}

	// 2. Non-refusal authorizer error propagates truthfully rather than masquerading as ErrProgramRefused.
	authBackendErr := errors.New("credential policy backend failed")
	authErrOpts := remote.DefaultHelperProcessOptions()
	authErrOpts.Authorizer = host.ProgramAuthorizerFunc(func(context.Context, host.ProgramRequest) (bool, error) {
		return false, authBackendErr
	})
	authErrOpts.Streamer = host.ExecProgramStreamer()
	authErrSrc, err := remote.NewConfiguredHelperSource(earlyExit1View, authErrOpts)
	if err != nil {
		t.Fatalf("NewConfiguredHelperSource(authErr): %v", err)
	}
	if _, _, gErr := authErrSrc.Get(ctx, largeReq); !errors.Is(gErr, authBackendErr) || errors.Is(gErr, credential.ErrProgramRefused) {
		t.Fatalf("authorizer non-refusal Get = %v, want %v without ErrProgramRefused", gErr, authBackendErr)
	}
}
