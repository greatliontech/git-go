package remote_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTranslateSchemePolicyCookiesAndHTTPSettings(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-scheme-settings",
		"REQ-carrier-scheme-user",
		"REQ-carrier-http-url-match",
		"REQ-carrier-http-url-match-scope",
		"REQ-carrier-http-tls-backend",
		"REQ-carrier-http-cookies",
		"REQ-static-transport-settings",
	)

	ctx := context.Background()
	tmpDir := t.TempDir()
	fix := mustWriteCertAndSSHFixtures(t, tmpDir, "secret-pass")

	// 1. Scheme policy: GIT_ALLOW_PROTOCOL, GIT_PROTOCOL_FROM_USER, protocol.allow, protocol.<name>.allow!
	envAllow := newTestEnv(tmpDir, tmpDir, map[string]string{
		"GIT_ALLOW_PROTOCOL":     "https:ssh",
		"GIT_PROTOCOL_FROM_USER": "0",
	})
	pol, userInit, err := remote.TranslateSchemePolicy(nil, envAllow, remote.DefaultSchemePolicyOptions())
	if err != nil {
		t.Fatalf("TranslateSchemePolicy(env): %v", err)
	}
	if userInit {
		t.Fatalf("userInitiated = true, want false from GIT_PROTOCOL_FROM_USER=0")
	}
	if !pol.AllowScheme(transport.SchemeCheckRequest{Scheme: "https"}) || pol.AllowScheme(transport.SchemeCheckRequest{Scheme: "file", UserInitiated: true}) {
		t.Fatalf("GIT_ALLOW_PROTOCOL mismatch")
	}

	// Explicit UserInitiated overrides GIT_PROTOCOL_FROM_USER!
	cfgSchemeView := mustSingleView(t, config.ScopeLocal, `
[protocol]
	allow = never
[protocol "ext"]
	allow = user
[protocol "https"]
	allow = always
`)
	polCfg, userInit2, err := remote.TranslateSchemePolicy(cfgSchemeView, envAllow, remote.SchemePolicyOptions{
		UserInitiated: opt.ToggleTrue,
	})
	if err != nil {
		t.Fatalf("TranslateSchemePolicy(explicit): %v", err)
	}
	if !userInit2 {
		t.Fatalf("explicit UserInitiated not honoured")
	}

	envNoAllow := newTestEnv(tmpDir, tmpDir, nil)
	polCfg2, _, err := remote.TranslateSchemePolicy(cfgSchemeView, envNoAllow, remote.DefaultSchemePolicyOptions())
	if err != nil {
		t.Fatalf("TranslateSchemePolicy(cfg): %v", err)
	}
	if !polCfg2.AllowScheme(transport.SchemeCheckRequest{Scheme: "https", UserInitiated: false}) {
		t.Fatalf("protocol.https.allow=always should allow")
	}
	if !polCfg2.AllowScheme(transport.SchemeCheckRequest{Scheme: "ext", UserInitiated: true}) ||
		polCfg2.AllowScheme(transport.SchemeCheckRequest{Scheme: "ext", UserInitiated: false}) {
		t.Fatalf("protocol.ext.allow=user mismatch")
	}
	if polCfg2.AllowScheme(transport.SchemeCheckRequest{Scheme: "git", UserInitiated: true}) {
		t.Fatalf("protocol.allow=never fallback should deny git")
	}
	_ = polCfg

	// 2. Netscape cookie jar: #HttpOnly_, Set-Cookie:, expiry, SaveIfEnabled via lockfile!
	cookiePath := filepath.Join(tmpDir, "cookies", "jar.txt")
	rawCookies := strings.Join([]string{
		"# Netscape HTTP Cookie File",
		"#HttpOnly_.example.com\tTRUE\t/repo\tTRUE\t2000000000\tsid\tabc123",
		"example.com\tFALSE\t/\tFALSE\t1000\texpired\told",
		"Set-Cookie: pref=dark; Domain=example.com; Path=/",
	}, "\n") + "\n"
	defURL, _ := url.Parse("https://sub.example.com/repo/info/refs")
	jar := remote.ParseCookieFile([]byte(rawCookies), defURL)
	gotCookies := jar.Cookies(defURL)
	var names []string
	for _, c := range gotCookies {
		names = append(names, c.Name)
	}
	if !slices.Contains(names, "sid") || !slices.Contains(names, "pref") || slices.Contains(names, "expired") {
		t.Fatalf("Cookies = %v", names)
	}
	// Plain HTTP URL must not receive Secure `sid` cookie!
	httpURL, _ := url.Parse("http://sub.example.com/repo/info/refs")
	for _, c := range jar.Cookies(httpURL) {
		if c.Name == "sid" {
			t.Fatalf("Secure cookie leaked to plain HTTP URL")
		}
	}

	// 3. TranslateHTTPSettings URL-match specificity, multi-valued extraHeader & curloptResolve, TLS backend ignore, static FTP settings, and cookie SaveIfEnabled!
	if err := os.WriteFile(cookiePath, []byte(rawCookies), 0o600); err != nil {
		if mkErr := os.MkdirAll(filepath.Dir(cookiePath), 0o700); mkErr != nil {
			t.Fatal(mkErr)
		}
		if wErr := os.WriteFile(cookiePath, []byte(rawCookies), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
	}
	pinStr := transport.FormatPublicKeyPinDER(fix.spkiDER)
	httpView := mustSingleView(t, config.ScopeLocal, `
[http]
	sslBackend = schannel
	cookieFile = `+strings.ReplaceAll(cookiePath, `\`, `\\`)+`
	saveCookies = true
	userAgent = base-agent
	extraHeader = X-Global: 1
	curloptResolve = example.com:443:127.0.0.1
	maxRequests = 9
	postBuffer = 200000
	followRedirects = true
	version = HTTP/2
	proactiveAuth = basic
	emptyAuth = true
	delegation = policy
[http "https://example.com/"]
	userAgent = host-agent
	extraHeader = X-Host: 2
[http "https://example.com/team/"]
	userAgent = team-agent
	extraHeader = ""
	extraHeader = X-Team: 3
	sslCAInfo = `+strings.ReplaceAll(fix.certPath, `\`, `\\`)+`
	sslCert = `+strings.ReplaceAll(fix.certPath, `\`, `\\`)+`
	sslKey = `+strings.ReplaceAll(fix.keyPath, `\`, `\\`)+`
	pinnedPubkey = `+pinStr+`
[http "https://["]
	userAgent = malformed-pattern-skipped
`)
	events := &eventCollector{}
	httpEnv := newTestEnv(tmpDir, tmpDir, map[string]string{
		"GIT_HTTP_LOW_SPEED_LIMIT": "1024",
		"GIT_HTTP_LOW_SPEED_TIME":  "30",
	})

	// URL password must be ignored during http.<url>.* matching (`REQ-carrier-http-url-match`)!
	selectedURL := "https://alice:ignored-pw@example.com/team/repo.git"
	// Zero-value TranslateHTTPSettingsOptions{HostFiles: nil} refuses host file reads cleanly!
	if _, nilErr := remote.TranslateHTTPSettings(ctx, httpView, httpEnv, nil, selectedURL, remote.TranslateHTTPSettingsOptions{}); nilErr == nil {
		t.Fatal("TranslateHTTPSettings(HostFiles=nil) succeeded on file-bearing view, want error")
	}

	trans, err := remote.TranslateHTTPSettings(ctx, httpView, httpEnv, nil, selectedURL, remote.TranslateHTTPSettingsOptions{
		AddressFamily:       transport.AddressFamilyIPv4,
		AllowCleartextCreds: false,
		HostFiles:           file.NewHostFileReader(file.AllowAnyPath()),
		Events:              events,
	})
	if err != nil {
		t.Fatalf("TranslateHTTPSettings: %v", err)
	}
	if trans.ClientSettings.UserAgent != "team-agent" {
		t.Fatalf("UserAgent = %q, want team-agent", trans.ClientSettings.UserAgent)
	}
	// Empty extraHeader in more-specific match cleared earlier headers!
	if !slices.Equal(trans.ClientSettings.ExtraHeaders, []string{"X-Team: 3"}) {
		t.Fatalf("ExtraHeaders = %v, want [X-Team: 3]", trans.ClientSettings.ExtraHeaders)
	}
	if trans.ClientSettings.PinnedPublicKey != pinStr {
		t.Fatalf("PinnedPublicKey = %q, want %q", trans.ClientSettings.PinnedPublicKey, pinStr)
	}
	if len(trans.ClientSettings.ClientCertificates) != 1 || trans.ClientSettings.RootCAs == nil {
		t.Fatalf("expected loaded RootCAs and ClientCertificate")
	}
	if trans.ClientSettings.LowSpeedLimit != 1024 || trans.ClientSettings.LowSpeedTime != 30*time.Second {
		t.Fatalf("LowSpeed = (%d, %s)", trans.ClientSettings.LowSpeedLimit, trans.ClientSettings.LowSpeedTime)
	}
	if trans.CarrierOptions.FollowRedirects != transport.RedirectAlways || trans.ClientSettings.ProactiveAuth != transport.ProactiveAuthBasic || !trans.ClientSettings.EmptyAuth {
		t.Fatalf("carrier/auth settings = (%+v, %+v)", trans.CarrierOptions, trans.ClientSettings)
	}
	// FTPOptions inherit RootCAs, TLSMinVersion, ProxyAddress, NoProxy, IdleTimeout (`REQ-static-transport-settings`)!
	if trans.FTPOptions.TLSConfig == nil || trans.FTPOptions.TLSConfig.RootCAs == nil {
		t.Fatalf("FTPOptions.TLSConfig.RootCAs = nil, want inherited cert pool")
	}

	// SaveCookies persists new cookies atomically via lockfile!
	trans.CookieJar.SetCookies(defURL, []*http.Cookie{{
		Name:    "saved_tok",
		Value:   "xyz",
		Domain:  "example.com",
		Path:    "/repo",
		Expires: time.Unix(2050000000, 0),
	}})
	if err := trans.CookieJar.SaveIfEnabled(ctx, time.Unix(1700000500, 0)); err != nil {
		t.Fatalf("SaveIfEnabled: %v", err)
	}
	savedBytes, err := os.ReadFile(cookiePath)
	if err != nil || !strings.Contains(string(savedBytes), "saved_tok") {
		t.Fatalf("saved cookie file missing saved_tok: %q (%v)", savedBytes, err)
	}

	// `http.sslCAPath` resolves via `HostDirReader` on `NewTreeHostFileReader` without touching live OS directories,
	// and fails with `credential.ErrServerUnverified` when `HostFiles` lacks directory enumeration!
	caCertBytes, err := os.ReadFile(fix.certPath)
	if err != nil {
		t.Fatal(err)
	}
	memCA := filetree.NewMem(filetree.MemOptions{})
	if err := memCA.AddFile(ctx, "capath/root.pem", caCertBytes, filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	caPathView := mustSingleView(t, config.ScopeLocal, "[http]\n\tsslCAPath = capath\n")
	if _, noDirErr := remote.TranslateHTTPSettings(ctx, caPathView, host.Environment{}, nil, selectedURL, remote.TranslateHTTPSettingsOptions{
		HostFiles: config.HostFileReaderFunc(nil),
	}); !errors.Is(noDirErr, credential.ErrServerUnverified) {
		t.Fatalf("sslCAPath without HostDirReader err = %v, want credential.ErrServerUnverified", noDirErr)
	}
	caPathTrans, err := remote.TranslateHTTPSettings(ctx, caPathView, host.Environment{}, nil, selectedURL, remote.TranslateHTTPSettingsOptions{
		HostFiles: file.NewTreeHostFileReader(memCA),
	})
	if err != nil || caPathTrans.ClientSettings.RootCAs == nil {
		t.Fatalf("sslCAPath over NewTreeHostFileReader = (%+v, %v), want loaded RootCAs", caPathTrans.ClientSettings.RootCAs, err)
	}
}

func TestSSHProgramProxyFDLocalRemoteAndLikeGitCarrierSet(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-service-settings",
		"REQ-carrier-ssh-settings",
		"REQ-carrier-git-proxy",
		"REQ-carrier-fd-address",
		"REQ-carrier-local",
		"REQ-carrier-local-namespace",
		"REQ-carrier-local-trust",
		"REQ-carrier-local-programs",
		"REQ-carrier-like-git-set",
		"REQ-carrier-no-helper-spawn",
	)

	ctx := context.Background()
	tmpDir := t.TempDir()

	// 1. Service program precedence: explicit > remote.<name>.uploadpack/receivepack > default!
	remCfg := &remote.Config{
		UploadPackProgram:  "/opt/up",
		ReceivePackProgram: "/opt/rp",
	}
	if got := remote.ResolveServiceProgram(transport.ServiceUploadPack, "/cli/up", remCfg); got != "/cli/up" {
		t.Fatalf("ResolveServiceProgram(explicit) = %q", got)
	}
	if got := remote.ResolveServiceProgram(transport.ServiceUploadPack, "", remCfg); got != "/opt/up" {
		t.Fatalf("ResolveServiceProgram(remote) = %q", got)
	}
	if got := remote.ResolveServiceProgram(transport.ServiceReceivePack, "", nil); got != "git-receive-pack" {
		t.Fatalf("ResolveServiceProgram(default) = %q", got)
	}

	// 2. SSH settings precedence: GIT_SSH_COMMAND > core.sshCommand > GIT_SSH > "ssh", GIT_SSH_VARIANT > ssh.variant!
	sshView := mustSingleView(t, config.ScopeLocal, `
[core]
	sshCommand = /usr/bin/custom-ssh -F /dev/null
[ssh]
	variant = plink
`)
	sshOpts1, err := remote.TranslateSSHProgramOptions(sshView, newTestEnv(tmpDir, tmpDir, nil), "/bin/sh", nil, nil, nil)
	if err != nil || sshOpts1.Variant != transport.SSHVariantPlink || sshOpts1.Program != "/usr/bin/custom-ssh" {
		t.Fatalf("TranslateSSHProgramOptions(config) = (%+v, %v)", sshOpts1, err)
	}
	sshEnv := newTestEnv(tmpDir, tmpDir, map[string]string{
		"GIT_SSH_COMMAND": "ssh -p 2222",
		"GIT_SSH_VARIANT": "simple",
	})
	sshOpts2, err := remote.TranslateSSHProgramOptions(sshView, sshEnv, "/bin/sh", nil, nil, nil)
	if err != nil || sshOpts2.Variant != transport.SSHVariantSimple || sshOpts2.Program != "ssh" || !slices.Equal(sshOpts2.BaseArgs, []string{"-p", "2222"}) {
		t.Fatalf("TranslateSSHProgramOptions(env) = (%+v, %v)", sshOpts2, err)
	}

	// 3. Git proxy selection: GIT_PROXY_COMMAND > first matching core.gitProxy (`for <suffix>` / `none` / `-host` refusal)!
	proxyView := mustSingleView(t, config.ScopeLocal, `
[core]
	gitProxy = proxy-eu for eu.example.com
	gitProxy = none for internal.corp.local
	gitProxy = default-proxy
`)
	pProg, pArgs, err := remote.SelectGitProxyCommand(proxyView, newTestEnv(tmpDir, tmpDir, nil), "git.eu.example.com")
	if err != nil || pProg != "proxy-eu" || len(pArgs) != 0 {
		t.Fatalf("SelectGitProxyCommand(suffix) = (%q, %v, %v)", pProg, pArgs, err)
	}
	pNone, _, err := remote.SelectGitProxyCommand(proxyView, newTestEnv(tmpDir, tmpDir, nil), "git.internal.corp.local")
	if err != nil || pNone != "" {
		t.Fatalf("SelectGitProxyCommand(none) = (%q, %v)", pNone, err)
	}
	if _, _, err := remote.SelectGitProxyCommand(proxyView, newTestEnv(tmpDir, tmpDir, nil), "-evil-host"); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("leading-dash host err = %v, want ErrCarrierFailure", err)
	}
	// Leading `.` in `for .sub.example.com` matches subdomains only, NOT bare `sub.example.com`, and never invokes `/bin/sh -c`!
	dotProxyView := mustSingleView(t, config.ScopeLocal, `
[core]
	gitProxy = /opt/my proxy$tool for .sub.example.com
`)
	if pBare, _, pErr := remote.SelectGitProxyCommand(dotProxyView, newTestEnv(tmpDir, tmpDir, nil), "sub.example.com"); pErr != nil || pBare != "" {
		t.Fatalf("leading-dot suffix matched bare domain: (%q, %v)", pBare, pErr)
	}
	pSub, pSubArgs, err := remote.SelectGitProxyCommand(dotProxyView, newTestEnv(tmpDir, tmpDir, nil), "a.sub.example.com")
	if err != nil || pSub != "/opt/my proxy$tool" || len(pSubArgs) != 0 {
		t.Fatalf("SelectGitProxyCommand must return direct program without shell splitting: (%q, %v, %v)", pSub, pSubArgs, err)
	}

	// 4. OpenLocalRemote:
	//    - Invalid GIT_NAMESPACE fails BEFORE opening as ErrInvalidServingPolicy!
	//    - Dubious ownership (`GIT_TEST_ASSUME_DIFFERENT_OWNER=1`) fails BEFORE reading remote `.git/config` even on exact `.git` path!
	//    - Malicious program settings in remote `.git/config` are NEVER executed!
	//    - Valid GIT_NAMESPACE projects refs into `refs/namespaces/<ns>/`!
	localWorkDir := filepath.Join(tmpDir, "local-remote")
	seedRepo, seedCommit := mustInitLocalGitDirRepo(t, localWorkDir, false, object.SHA1)
	sparseBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("*.txt\n")))
	if err != nil {
		t.Fatal(err)
	}
	if err := seedRepo.RawObjects().Persist(ctx, sparseBlob); err != nil {
		t.Fatal(err)
	}
	nsCommit := seedCommit
	if _, err := seedRepo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: reference.MustNewName("refs/namespaces/tenant1/refs/heads/nsbranch"),
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(nsCommit),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	// Inject program-bearing config keys into the remote repository's own `.git/config`.
	remoteCfgFile := filepath.Join(localWorkDir, ".git", "config")
	origCfgBytes, err := os.ReadFile(remoteCfgFile)
	if err != nil {
		t.Fatal(err)
	}
	poisonedCfg := string(origCfgBytes) + "\n[uploadpack]\n\tpackObjectsHook = /nonexistent/evil-hook\n[core]\n\tsshCommand = /nonexistent/evil-ssh\n"
	if err := os.WriteFile(remoteCfgFile, []byte(poisonedCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(seedRepo)

	// Invalid GIT_NAMESPACE fails as ErrInvalidServingPolicy!
	badNSEnv := newTestEnv(tmpDir, tmpDir, map[string]string{"GIT_NAMESPACE": "../bad..ns"})
	if _, err := remote.OpenLocalRemote(ctx, localWorkDir, remote.LocalRemoteOptions{Environment: badNSEnv}); !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("invalid GIT_NAMESPACE err = %v, want ErrInvalidServingPolicy", err)
	}

	// Untrusted ownership fails as env.ErrUntrusted EVEN on exact `.git` path!
	untrustedEnv := newTestEnv(tmpDir, tmpDir, map[string]string{"GIT_TEST_ASSUME_DIFFERENT_OWNER": "1"})
	exactDotGit := filepath.Join(localWorkDir, ".git")
	if _, err := remote.OpenLocalRemote(ctx, exactDotGit, remote.LocalRemoteOptions{Environment: untrustedEnv}); !errors.Is(err, host.ErrUntrusted) {
		t.Fatalf("untrusted exact .git err = %v, want env.ErrUntrusted", err)
	}

	// Trusted open with GIT_NAMESPACE=tenant1 succeeds both via direct `transport.Local` and via `UseWireCarrier: true` without executing remote `.git/config` programs!
	nsEnv := newTestEnv(tmpDir, tmpDir, map[string]string{"GIT_NAMESPACE": "tenant1"})
	locHandle, err := remote.OpenLocalRemote(ctx, localWorkDir, remote.LocalRemoteOptions{
		Environment:    nsEnv,
		TrustChecker:   host.TrustAll(),
		UseWireCarrier: true,
	})
	if err != nil {
		t.Fatalf("OpenLocalRemote(wire+namespace): %v", err)
	}
	defer func() { _ = locHandle.Close() }()

	listRes, err := locHandle.Peer.ListRefs(ctx, transport.DefaultListRefsOptions())
	if err != nil {
		t.Fatalf("Peer.ListRefs: %v", err)
	}
	if len(listRes.Refs) != 1 || listRes.Refs[0].Name.String() != "refs/heads/nsbranch" {
		t.Fatalf("namespaced ListRefs = %+v, want only refs/heads/nsbranch", listRes.Refs)
	}
	// OpenLocalRemote(UseWireCarrier: true) wires SparsePatternParser so sparse:oid=... fetches succeed.
	sparseBase, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	sparseDst := promisor.WrapStore(sparseBase)
	sparseFetchOpts := transport.DefaultFetchOptions()
	sparseFetchOpts.Format = object.SHA1
	sparseFetchOpts.Objects = sparseDst
	sparseFetchOpts.Persister = sparseDst
	sparseFetchOpts.Promisor = sparseDst
	sparseFetchOpts.FromPromisor = true
	sparseFetchOpts.PromisorRemoteName = "origin"
	sparseFetchOpts.WantIDs = []object.ID{nsCommit}
	sparseFetchOpts.FilterSpec = "sparse:oid=" + sparseBlob.ID().String()
	if _, err := locHandle.Peer.Fetch(ctx, sparseFetchOpts); err != nil {
		t.Fatalf("OpenLocalRemote wire sparse:oid fetch: %v", err)
	}
	// Default OpenLocalRemote(UseWireCarrier: false) in-process transport.Local peer also wires SparsePatternParser.
	inProcHandle, err := remote.OpenLocalRemote(ctx, localWorkDir, remote.LocalRemoteOptions{
		Environment:  nsEnv,
		TrustChecker: host.TrustAll(),
	})
	if err != nil {
		t.Fatalf("OpenLocalRemote(in-process): %v", err)
	}
	defer func() { _ = inProcHandle.Close() }()
	inProcSparseBase, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	inProcSparseDst := promisor.WrapStore(inProcSparseBase)
	inProcFetchOpts := sparseFetchOpts
	inProcFetchOpts.Objects = inProcSparseDst
	inProcFetchOpts.Persister = inProcSparseDst
	inProcFetchOpts.Promisor = inProcSparseDst
	if _, err := inProcHandle.Peer.Fetch(ctx, inProcFetchOpts); err != nil {
		t.Fatalf("OpenLocalRemote in-process sparse:oid fetch: %v", err)
	}

	// 5. OpenFDCarrier borrowed stream stays open on Close!
	srvObjs, srvRefs, _, _ := mustSeedMemRepo(t, object.SHA1)
	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = srvObjs
	upOpts.References = srvRefs
	clientSide, srvSide := transport.NewInMemoryStream(transport.ServiceUploadPack)
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		defer func() { _ = srvSide.Close() }()
		_, _ = transport.ServeUploadPack(ctx, transport.ServerExchangeFromStream(srvSide), upOpts)
	}()

	borrowedClosed := false
	borrowedRWC := &trackingRWC{
		r: clientSide.Reader(),
		w: clientSide.Writer(),
		onClose: func() {
			borrowedClosed = true
		},
	}
	fdCarrier := remote.OpenFDCarrier(func(fd int, _ bool) (io.ReadWriteCloser, bool, error) {
		if fd == 7 {
			return borrowedRWC, false, nil
		}
		return nil, false, errors.New("unexpected fd")
	})
	dOpts := transport.DefaultDialOptions()
	dOpts.OfferedVersion = transport.ProtocolV0
	dOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "fd", Carrier: fdCarrier})
	dOpts.SchemePolicy = transport.AllowSchemes("fd")
	fdRes, err := transport.ListRefs(ctx, "fd::7/test", dOpts, transport.DefaultListRefsOptions())
	_ = clientSide.Close()
	<-srvDone
	if err != nil || len(fdRes.Refs) == 0 {
		t.Fatalf("fd::7 ListRefs = (%+v, %v)", fdRes, err)
	}
	if borrowedClosed {
		t.Fatalf("borrowed FD stream was closed by OpenFDCarrier!")
	}
	// OpenFDCarrier(nil) refuses ambient descriptors with ErrCarrierFailure instead of calling os.NewFile!
	nilFDDial := transport.DefaultDialOptions()
	nilFDDial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "fd", Carrier: remote.OpenFDCarrier(nil)})
	nilFDDial.SchemePolicy = transport.AllowSchemes("fd")
	if _, err := transport.ListRefs(ctx, "fd::1/stdout", nilFDDial, transport.DefaultListRefsOptions()); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("OpenFDCarrier(nil) expected ErrCarrierFailure without touching stdout, got %v", err)
	}

	// 6. BuildLikeGitCarrierSet + REQ-carrier-no-helper-spawn (custom carrier failure NEVER spawns fallback helper)!
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer ts.Close()

	customErr := transport.NewCarrierFailureError("custom", transport.ConversationStream, "open", "custom::x", "custom declined", nil)
	cSet, _, err := remote.BuildLikeGitCarrierSet(ctx, remote.LikeGitCarrierSetOptions{
		Environment:       newTestEnv(tmpDir, tmpDir, nil),
		TargetURL:         ts.URL + "/repo.git",
		LocalTrustChecker: nil,
		CustomCarriers: []transport.CarrierEntry{{
			Name: "custom",
			Carrier: transport.CarrierFunc(func(_ context.Context, _ transport.ServiceRequest) (transport.Conversation, error) {
				return nil, customErr
			}),
		}},
	})
	if err != nil {
		t.Fatalf("BuildLikeGitCarrierSet: %v", err)
	}
	addrCustom, _ := transport.ParseAddress("custom::dest")
	_, openErr := cSet.Open(ctx, transport.ServiceRequest{
		Address:       addrCustom,
		Service:       transport.ServiceUploadPack,
		Bounds:        transport.DefaultCarrierBounds(),
		SchemePolicy:  transport.AllowAllSchemes(),
		UserInitiated: true,
	})
	if !errors.Is(openErr, customErr) {
		t.Fatalf("custom carrier failure did not return customErr directly (err=%v)", openErr)
	}
}

type trackingRWC struct {
	r       io.Reader
	w       io.Writer
	onClose func()
}

func (t *trackingRWC) Read(p []byte) (int, error)  { return t.r.Read(p) }
func (t *trackingRWC) Write(p []byte) (int, error) { return t.w.Write(p) }
func (t *trackingRWC) Close() error {
	if t.onClose != nil {
		t.onClose()
	}
	return nil
}

func TestNetscapeCookieFormatRoundTripProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-carrier-http-cookies")

	rapid.Check(t, func(rt *rapid.T) {
		cName := rapid.StringMatching(`[a-z]{2,8}`).Draw(rt, "name")
		cVal := rapid.StringMatching(`[a-zA-Z0-9_-]{1,12}`).Draw(rt, "val")
		httpOnly := rapid.Bool().Draw(rt, "httpOnly")
		secure := rapid.Bool().Draw(rt, "secure")

		u, _ := url.Parse("https://app.example.com/sub/path")
		jar := remote.ParseCookieFile(nil, u)
		jar.SetCookies(u, []*http.Cookie{{
			Name:     cName,
			Value:    cVal,
			Domain:   "example.com",
			Path:     "/sub",
			Secure:   secure,
			HttpOnly: httpOnly,
			Expires:  time.Unix(1900000000, 0),
		}})
		formatted := jar.FormatNetscape(time.Unix(1700000000, 0))
		if httpOnly && !bytes.Contains(formatted, []byte("#HttpOnly_")) {
			rt.Fatalf("expected #HttpOnly_ prefix in %q", formatted)
		}
		reloaded := remote.ParseCookieFile(formatted, u)
		got := reloaded.Cookies(u)
		if len(got) != 1 || got[0].Name != cName || got[0].Value != cVal {
			rt.Fatalf("roundtrip cookies = %+v, want %s=%s", got, cName, cVal)
		}
	})
}

func TestBuildLikeGitCarrierSetEnvIsolationAndLocalRelativePathGuard(t *testing.T) {
	t.Setenv("GITGO_AMBIENT_CARRIER_LEAK", "leaked-from-os")

	ctx := context.Background()
	isolatedEnv := host.NewEnvironment(host.EnvironmentOptions{})

	var capturedHelperEnv []string
	var sawHelperCall bool
	streamer := host.ProgramStreamerFunc(func(_ context.Context, req host.ProgramRequest) (host.RunningProgram, error) {
		sawHelperCall = true
		capturedHelperEnv = slices.Clone(req.Env)
		return nil, errors.New("stop-after-env-capture")
	})

	set, _, err := remote.BuildLikeGitCarrierSet(ctx, remote.LikeGitCarrierSetOptions{
		Environment:       isolatedEnv,
		ProgramAuthorizer: host.AllowAllPrograms(),
		ProgramStreamer:   streamer,
	})
	if err != nil {
		t.Fatalf("BuildLikeGitCarrierSet: %v", err)
	}
	addrHelper, _ := transport.ParseAddress("testhelper::https://example.com/repo.git")
	_, _ = set.Open(ctx, transport.ServiceRequest{
		Address:       addrHelper,
		Service:       transport.ServiceUploadPack,
		Bounds:        transport.DefaultCarrierBounds(),
		SchemePolicy:  transport.AllowAllSchemes(),
		UserInitiated: true,
	})
	if !sawHelperCall {
		t.Fatal("expected helper streamer invocation")
	}
	if capturedHelperEnv == nil {
		t.Fatal("capturedHelperEnv is nil; nil Env causes child process execution to inherit os.Environ()")
	}
	for _, kv := range capturedHelperEnv {
		if strings.HasPrefix(kv, "GITGO_AMBIENT_CARRIER_LEAK=") {
			t.Fatalf("isolated host.Environment leaked ambient OS variable into helper req.Env: %v", capturedHelperEnv)
		}
	}

	// SSH carrier under ProtocolV0 (zero extra env overrides) must also preserve non-nil empty []string{}!
	sawHelperCall = false
	capturedHelperEnv = nil
	addrSSH, _ := transport.ParseAddress("ssh://git@example.com/repo.git")
	_, _ = set.Open(ctx, transport.ServiceRequest{
		Address:        addrSSH,
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV0,
		Bounds:         transport.DefaultCarrierBounds(),
		SchemePolicy:   transport.AllowAllSchemes(),
		UserInitiated:  true,
	})
	if !sawHelperCall {
		t.Fatal("expected SSH program streamer invocation")
	}
	if capturedHelperEnv == nil || len(capturedHelperEnv) != 0 {
		t.Fatalf("SSH ProtocolV0 req.Env = %#v, want non-nil empty []string{}", capturedHelperEnv)
	}

	// TranslateSSHProgramOptions with nil baseEnv falls back to isolatedEnv.Environ() (non-nil []string{}).
	tAuthNil := remote.AdaptProgramAuthorizer(host.AllowAllPrograms(), config.Origin{})
	tStreamNil := remote.AdaptProcessStreamer(streamer, config.Origin{})
	nilBaseSSH, err := remote.TranslateSSHProgramOptions(nil, isolatedEnv, "/bin/sh", tAuthNil, tStreamNil, nil)
	if err != nil || nilBaseSSH.BaseEnv == nil || len(nilBaseSSH.BaseEnv) != 0 {
		t.Fatalf("TranslateSSHProgramOptions(..., nil) BaseEnv = (%#v, %v), want non-nil []string{}", nilBaseSSH.BaseEnv, err)
	}

	// OpenLocalRemote must reject a relative path when Environment.WorkingDir() == "" rather than reading os.Getwd().
	if _, lErr := remote.OpenLocalRemote(ctx, "relative/repo.git", remote.LocalRemoteOptions{Environment: isolatedEnv}); lErr == nil {
		t.Fatal("OpenLocalRemote accepted relative candidate with empty WorkingDir()")
	}

	// TranslateSSHProgramOptions splits simple shell command prefixes cleanly and wraps operators with "$@".
	tAuth := remote.AdaptProgramAuthorizer(host.AllowAllPrograms(), config.Origin{})
	tStreamer := remote.AdaptProcessStreamer(streamer, config.Origin{})
	simpleView := mustSingleView(t, config.ScopeLocal, "[core]\n\tsshCommand = /usr/bin/ssh -p 2222 -i '/key path/id_ed25519'\n")
	simpleSSH, err := remote.TranslateSSHProgramOptions(simpleView, isolatedEnv, "/bin/sh", tAuth, tStreamer, isolatedEnv.Environ())
	if err != nil {
		t.Fatalf("TranslateSSHProgramOptions(simple): %v", err)
	}
	if simpleSSH.Program != "/usr/bin/ssh" || !slices.Equal(simpleSSH.BaseArgs, []string{"-p", "2222", "-i", "/key path/id_ed25519"}) {
		t.Fatalf("simpleSSH = (%q, %q)", simpleSSH.Program, simpleSSH.BaseArgs)
	}
	opView := mustSingleView(t, config.ScopeLocal, "[core]\n\tsshCommand = FOO=1 /usr/bin/ssh -v\n")
	opSSH, err := remote.TranslateSSHProgramOptions(opView, isolatedEnv, "/bin/sh", tAuth, tStreamer, isolatedEnv.Environ())
	if err != nil {
		t.Fatalf("TranslateSSHProgramOptions(operator): %v", err)
	}
	if opSSH.Program != "/bin/sh" || !slices.Equal(opSSH.BaseArgs, []string{"-c", `FOO=1 /usr/bin/ssh -v "$@"`, "FOO=1 /usr/bin/ssh -v"}) {
		t.Fatalf("opSSH = (%q, %q)", opSSH.Program, opSSH.BaseArgs)
	}
}
