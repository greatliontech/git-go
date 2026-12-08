package lfs_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	cfglfs "github.com/greatliontech/git-go/config/lfs"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/stores/lfs/mem"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTranslateStorageSkipDownloadPathSelectionExtensionsAccessAndSettings(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-storage-setting",
		"REQ-lfs-skip-download-setting",
		"REQ-lfs-skip-download-boundary",
		"REQ-lfs-filter-config",
		"REQ-lfs-extension-config",
		"REQ-lfs-extension-admission",
		"REQ-lfs-extension-program",
		"REQ-lfs-extension-command",
		"REQ-lfs-extension-permission",
		"REQ-lfs-transfer-config-unsupported",
		"REQ-lfs-transfer-access-setting",
		"REQ-lfs-transfer-settings",
		"REQ-lfs-transfer-retry-delay-setting",
		"REQ-lfs-transfer-basic-only-setting",
		"REQ-lfs-transfer-timeout-client",
		"REQ-lfs-transfer-tus-setting",
		"REQ-lfs-transfer-ssh-selection",
		"REQ-lfs-transfer-lock-settings",
		"REQ-lfs-transfer-incomplete-push-setting",
		"REQ-lfs-transfer-negotiate-host",
		"REQ-lfs-transfer-negotiate-like-git",
	)

	ctx := context.Background()
	commonDir := filepath.Join(t.TempDir(), "common-git")

	// Mode enums & ResolvedOptionReport defensive cloning.
	for _, m := range []lfs.SSHTransferMode{lfs.SSHTransferNegotiate, lfs.SSHTransferAlways, lfs.SSHTransferNever} {
		if !m.Valid() || m.String() == "" {
			t.Fatalf("SSHTransferMode %v invalid", m)
		}
	}
	for _, m := range []lfs.LocksVerifyMode{lfs.LocksVerifyDiscover, lfs.LocksVerifyOff, lfs.LocksVerifyRequired} {
		if !m.Valid() || m.String() == "" {
			t.Fatalf("LocksVerifyMode %v invalid", m)
		}
	}
	prios := map[string]int{"ExtA": 10}
	rep := cfglfs.NewResolvedOptionReport(lfshttp.AccessBasic, "/repo/.git/lfs", prios, "https", false, true, true)
	prios["ExtA"] = 99
	if gotPrios := rep.ExtensionPriorities(); gotPrios["ExtA"] != 10 {
		t.Fatalf("ResolvedOptionReport did not defensively clone priorities: %v", gotPrios)
	}

	// 1. `lfs.storage` & `StorageRootResolver`: absent -> `<commonDir>/lfs`, relative -> `<commonDir>/<rel>`, absolute -> `<abs>`, symlinked `config` ignored (`REQ-lfs-storage-setting`).
	if got := cfglfs.TranslateStorageRoot(cfglfs.MergedConfig{}, commonDir); got != filepath.Join(commonDir, "lfs") {
		t.Fatalf("TranslateStorageRoot(absent) = %q", got)
	}
	relMC := cfglfs.Merge(parseTestView(t, "[lfs]\n\tstorage = custom/lfs-dir\n"), cfglfs.Loaded{})
	if got := cfglfs.TranslateStorageRoot(relMC, commonDir); got != filepath.Join(commonDir, "custom", "lfs-dir") {
		t.Fatalf("TranslateStorageRoot(relative) = %q", got)
	}
	resolver := cfglfs.NewStorageRootResolver()
	commonMem := filetree.NewMem(filetree.MemOptions{})
	if got, orig, rErr := resolver.ResolveStorageRoot(ctx, commonMem, commonDir); rErr != nil || got != filepath.Join(commonDir, "lfs") || orig.Kind != "" {
		t.Fatalf("ResolveStorageRoot(missing config) = (%q, %+v, %v)", got, orig, rErr)
	}
	if err := commonMem.AddFile(ctx, "secret-cfg", []byte("[lfs]\n\tstorage = /evil\n"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := commonMem.PutSymlink(ctx, "config", "secret-cfg", true); err != nil {
		t.Fatal(err)
	}
	if got, orig, rErr := resolver.ResolveStorageRoot(ctx, commonMem, commonDir); rErr != nil || got != filepath.Join(commonDir, "lfs") || orig.Kind != "" {
		t.Fatalf("ResolveStorageRoot(symlinked config must be ignored) = (%q, %+v, %v)", got, orig, rErr)
	}
	if err := commonMem.Remove(ctx, "config"); err != nil {
		t.Fatal(err)
	}
	if err := commonMem.PublishFile(ctx, "config", []byte("[lfs]\n\tstorage = custom/lfs-dir\n"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, orig, rErr := resolver.ResolveStorageRoot(ctx, commonMem, commonDir); rErr != nil || got != filepath.Join(commonDir, "custom", "lfs-dir") || orig.Key != "lfs.storage" {
		t.Fatalf("ResolveStorageRoot(relative config) = (%q, %+v, %v)", got, orig, rErr)
	}
	absTarget := filepath.Join(t.TempDir(), "abs-lfs-store")
	absMC := cfglfs.Merge(parseTestView(t, "[lfs]\n\tstorage = "+filepath.ToSlash(absTarget)+"\n"), cfglfs.Loaded{})
	if got := cfglfs.TranslateStorageRoot(absMC, commonDir); got != filepath.Clean(absTarget) {
		t.Fatalf("TranslateStorageRoot(abs) = %q, want %q", got, filepath.Clean(absTarget))
	}

	// 2. `lfs.skipdownloaderrors` OR `GIT_LFS_SKIP_DOWNLOAD_ERRORS`: false env NEVER cancels true config (`REQ-lfs-skip-download-setting`)!
	trueCfg := cfglfs.Merge(parseTestView(t, "[lfs]\n\tskipdownloaderrors = true\n"), cfglfs.Loaded{})
	falseEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_LFS_SKIP_DOWNLOAD_ERRORS": "false"},
	})
	if !cfglfs.TranslateSkipDownloadErrors(trueCfg, falseEnv) {
		t.Fatalf("false GIT_LFS_SKIP_DOWNLOAD_ERRORS cancelled true lfs.skipdownloaderrors!")
	}
	trueEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_LFS_SKIP_DOWNLOAD_ERRORS": "1"},
	})
	if !cfglfs.TranslateSkipDownloadErrors(cfglfs.MergedConfig{}, trueEnv) {
		t.Fatalf("true GIT_LFS_SKIP_DOWNLOAD_ERRORS did not enable skip-download-errors!")
	}

	// 3. `lfs.fetchinclude` & `lfs.fetchexclude` comma-separated gitignore matching with exclude winning (`REQ-lfs-filter-config`).
	selMC := cfglfs.Merge(parseTestView(t, "[lfs]\n\tfetchinclude = assets/**, *.bin\n\tfetchexclude = assets/secret/**\n"), cfglfs.Loaded{})
	sel := cfglfs.TranslatePathSelection(selMC)
	if !sel.Selects("assets/models/car.glb") || !sel.Selects("top.bin") || sel.Selects("assets/secret/key.bin") || sel.Selects("docs/readme.md") {
		t.Fatalf("TranslatePathSelection mismatch on gitignore-style patterns")
	}

	// 4. Extensions: 4-part keys only (skipping dotted names), priority starts at 0 and ignores negative/invalid values,
	// duplicate resolved priorities fail as *lfs.InvalidOptionsError, `.lfsconfig` clean/smudge commands are ignored,
	// and translated specs keep CleanFunc/SmudgeFunc nil so `lfs.Clean` and `lfs.Smudge` execute via `AdaptExtensionProgramOptions`!
	inTreeExtMem := filetree.NewMem(filetree.MemOptions{})
	_ = inTreeExtMem.AddFile(ctx, ".lfsconfig", []byte("[lfs \"extension.Alpha\"]\n\tpriority = 20\n\tclean = evil\n[lfs \"extension.Beta\"]\n\tpriority = 5\n"), filetree.WriteOptions{})
	inTreeExt, err := cfglfs.Load(ctx, cfglfs.SourceOptions{ExplicitFileTree: inTreeExtMem})
	if err != nil {
		t.Fatal(err)
	}
	trustedExt := parseTestView(t, strings.Join([]string{
		`[filter "lfs"]`,
		`	clean = git-lfs clean -- %f`,
		`	smudge = git-lfs smudge -- %f`,
		`	process = git-lfs filter-process`,
		`	required = true`,
		`[lfs "extension.Alpha"]`,
		`	priority = -3`, // negative leaves `.lfsconfig` priority 20 unchanged!
		`	clean = alpha-clean %f`,
		`	smudge = alpha-smudge %f`,
		`[lfs "extension.Beta"]`,
		`	clean = beta-clean %f`,
		`	smudge = beta-smudge %f`,
		`[lfs "extension.dotted.name"]`,
		`	priority = 5`, // 5-part key skipped!
		`	clean = ignored`,
	}, "\n"))
	extMerged := cfglfs.Merge(trustedExt, inTreeExt)

	specs, reg, err := cfglfs.TranslateExtensions(extMerged)
	if err != nil {
		t.Fatalf("TranslateExtensions: %v", err)
	}
	if !reg.Required || reg.ProcessCommand != "git-lfs filter-process" || len(specs) != 2 {
		t.Fatalf("TranslateExtensions = (%+v, %+v)", specs, reg)
	}
	if specs[0].Name != "Beta" || specs[0].Priority != 5 || specs[1].Name != "Alpha" || specs[1].Priority != 20 {
		t.Fatalf("extension order/priorities = %+v", specs)
	}
	if specs[0].CleanFunc != nil || specs[0].SmudgeFunc != nil {
		t.Fatalf("translated ExtensionSpec must leave CleanFunc/SmudgeFunc nil so ValidateExtensions succeeds!")
	}

	// End-to-end `lfs.Clean` + `lfs.Smudge` with `AdaptExtensionProgramOptions` (`REQ-lfs-extension-program`, `REQ-lfs-extension-command`, `REQ-lfs-extension-permission`, `REQ-lfs-skip-download-boundary`)!
	memLFS := lfsmem.New(lfsmem.DefaultOptions())

	denyAuth, _ := cfglfs.AdaptExtensionProgramOptions(cfglfs.ExtensionProgramOptions{
		Authorizer: host.DenyAllPrograms(),
	})
	denyFilterOpts := lfs.DefaultFilterOptions()
	denyFilterOpts.Store = memLFS
	denyFilterOpts.Extensions = specs[:1]
	denyFilterOpts.Authorizer = denyAuth
	if _, cErr := lfs.Clean(ctx, "path with space.bin", bytes.NewReader([]byte("hello-ext")), denyFilterOpts); !errors.Is(cErr, lfs.ErrProgramRefused) {
		t.Fatalf("lfs.Clean with denied extension program = %v, want ErrProgramRefused", cErr)
	}

	allowAuth, allowStream := cfglfs.AdaptExtensionProgramOptions(cfglfs.ExtensionProgramOptions{
		Authorizer: host.AllowProgramRoles(host.RoleFilter),
		Streamer: host.ProgramStreamerFunc(func(_ context.Context, req host.ProgramRequest) (host.RunningProgram, error) {
			if strings.HasSuffix(req.Program, "-clean") {
				return newTransformRunningProgram(func(in []byte) []byte {
					return append([]byte(req.Args[0]+":"), in...)
				}), nil
			}
			return newTransformRunningProgram(func(in []byte) []byte {
				return bytes.TrimPrefix(in, []byte(req.Args[0]+":"))
			}), nil
		}),
	})
	okFilterOpts := lfs.DefaultFilterOptions()
	okFilterOpts.Store = memLFS
	okFilterOpts.Extensions = specs[:1]
	okFilterOpts.Authorizer = allowAuth
	okFilterOpts.Streamer = allowStream

	origPayload := []byte("extension-roundtrip-payload")
	cleanRes, err := lfs.Clean(ctx, "dir/my file.dat", bytes.NewReader(origPayload), okFilterOpts)
	if err != nil {
		t.Fatalf("lfs.Clean(extension): %v", err)
	}
	var smudgedBuf bytes.Buffer
	if _, err := lfs.Smudge(ctx, "dir/my file.dat", bytes.NewReader(cleanRes.PointerBytes), &smudgedBuf, okFilterOpts); err != nil {
		t.Fatalf("lfs.Smudge(extension): %v", err)
	}
	if !bytes.Equal(smudgedBuf.Bytes(), origPayload) {
		t.Fatalf("extension roundtrip = %q, want %q", smudgedBuf.Bytes(), origPayload)
	}

	// Under SkipDownloadErrors=true, extension program permission refusal MUST still fail fatally rather than falling back (`REQ-lfs-skip-download-boundary`)!
	denySmudgeOpts := okFilterOpts
	denySmudgeOpts.Authorizer = denyAuth
	denySmudgeOpts.SkipDownloadErrors = true
	var denySmudgeOut bytes.Buffer
	if _, sErr := lfs.Smudge(ctx, "dir/my file.dat", bytes.NewReader(cleanRes.PointerBytes), &denySmudgeOut, denySmudgeOpts); !errors.Is(sErr, lfs.ErrProgramRefused) {
		t.Fatalf("lfs.Smudge(denied extension with SkipDownloadErrors=true) = %v, want fatal ErrProgramRefused", sErr)
	}

	// Duplicate resolved priorities fail as *lfs.InvalidOptionsError!
	dupExt := cfglfs.Merge(parseTestView(t, "[lfs \"extension.One\"]\n\tclean = a\n[lfs \"extension.Two\"]\n\tclean = b\n"), cfglfs.Loaded{})
	if _, _, err := cfglfs.TranslateExtensions(dupExt); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("duplicate priority 0 extensions = %v, want ErrInvalidOptions", err)
	}

	// 5. `lfs.<url>.access`, `TranslateTransferSettings` single-source-of-truth bounds/ceilings, zero `env.Environment{}` Kerberos ccache, `BuildHTTPClientCloneWithTLSTimeout`, and SPNEGO host resolver!
	noEnvTS, err := cfglfs.TranslateTransferSettings(ctx, cfglfs.MergedConfig{}, cfglfs.DefaultTranslateSettingsOptions())
	if err != nil {
		t.Fatalf("TranslateTransferSettings(no env): %v", err)
	}
	if noEnvTS.Kerberos.HasCCache || noEnvTS.Kerberos.CCachePath != "" {
		t.Fatalf("TranslateTransferSettings(zero Environment) synthesized CCache: %+v", noEnvTS.Kerberos)
	}

	krbCfgFile := filepath.Join(t.TempDir(), "custom-krb5.conf")
	settingsEnv := host.NewEnvironment(host.EnvironmentOptions{
		EffectiveUID: opt.Of[uint32](1042),
		Env: map[string]string{
			"KRB5_CONFIG": krbCfgFile,
			"KRB5CCNAME":  "FILE:/tmp/custom_ccache",
		},
		StatOptional: func(_ context.Context, p string) (bool, error) {
			return p == krbCfgFile, nil
		},
		AddressLookup: host.PassthroughAddressLookup(),
	})

	settingsMC := cfglfs.Merge(parseTestView(t, strings.Join([]string{
		`[lfs "https://corp.example.com"]`,
		`	access = PRIVATE`,
		`	locksverify = true`,
		`[lfs "https://kerb.example.com"]`,
		`	access = Negotiate`,
		`[lfs "https://ntlm.example.com"]`,
		`	access = ntlm`,
		`[lfs]`,
		`	concurrenttransfers = 12`,
		`	tlstimeout = 45`,
		`	tustransfers = true`,
		`	sshtransfer = always`,
		`	allowincompletepush = true`,
		`[lfs "transfer"]`,
		`	maxretries = 0`,    // < 1 defaults to 8!
		`	maxretrydelay = 0`, // 0 disables backoff delays!
	}, "\n")), cfglfs.Loaded{})

	if mode, _ := cfglfs.TranslateAccessMode(settingsMC, "https://corp.example.com/org/repo.git/info/lfs"); mode != lfshttp.AccessBasic {
		t.Fatalf("PRIVATE access = %q, want basic", mode)
	}
	if mode, _ := cfglfs.TranslateAccessMode(settingsMC, "https://kerb.example.com/org/repo.git/info/lfs"); mode != lfshttp.AccessNegotiate {
		t.Fatalf("Negotiate access = %q, want negotiate", mode)
	}
	if mode, _ := cfglfs.TranslateAccessMode(settingsMC, "https://ntlm.example.com/org/repo.git/info/lfs"); mode != lfshttp.AccessBasic {
		t.Fatalf("ntlm access = %q, want basic", mode)
	}

	hard := lfshttp.DefaultBounds()
	hard.Concurrency = 6               // hard ceiling below configured 12!
	hard.TLSTimeout = 60 * time.Second // hard ceiling above configured 45s!
	ts, err := cfglfs.TranslateTransferSettings(ctx, settingsMC, cfglfs.TranslateSettingsOptions{
		Endpoint:    "https://corp.example.com/org/repo.git/info/lfs",
		CommonDir:   commonDir,
		Environment: settingsEnv,
		HardBounds:  opt.Of(hard),
	})
	if err != nil {
		t.Fatalf("TranslateTransferSettings: %v", err)
	}
	if ts.Bounds.Concurrency != 6 || ts.Bounds.MaxRetries != 8 || ts.Bounds.MaxRetryDelay != 0 || ts.Bounds.TLSTimeout != 45*time.Second ||
		!ts.TusTransfers || ts.SSHTransfer != lfs.SSHTransferAlways || ts.LocksVerify != lfs.LocksVerifyRequired ||
		!ts.Report.AllowIncompletePush || ts.Report.AccessMode != lfshttp.AccessBasic ||
		!ts.Kerberos.FASTDisabled || ts.Kerberos.ConfigPath != krbCfgFile || ts.Kerberos.CCachePath != "/tmp/custom_ccache" {
		t.Fatalf("TranslatedTransferSettings mismatch: %+v", ts)
	}

	// BuildHTTPClientCloneWithTLSTimeout NEVER mutates shared *http.Client or its *http.Transport (`REQ-lfs-transfer-timeout-client`)!
	sharedTr := &http.Transport{TLSHandshakeTimeout: 5 * time.Second}
	sharedCli := &http.Client{Transport: sharedTr, Timeout: 90 * time.Second}
	clonedCli := cfglfs.BuildHTTPClientCloneWithTLSTimeout(sharedCli, 45*time.Second)
	if sharedTr.TLSHandshakeTimeout != 5*time.Second || clonedCli == sharedCli {
		t.Fatalf("BuildHTTPClientCloneWithTLSTimeout mutated shared transport or returned same pointer!")
	}
	clonedTr, ok := clonedCli.Transport.(*http.Transport)
	if !ok || clonedTr == sharedTr || clonedTr.TLSHandshakeTimeout != 45*time.Second {
		t.Fatalf("cloned transport = %+v", clonedCli.Transport)
	}

	// SPNEGO host resolver uses Environment.AddressLookup without touching net.DefaultResolver!
	spnRes := cfglfs.NewEnvironmentSPNEGOHostResolver(settingsEnv)
	dest, _, _, _, _, _ := credential.ParseURL("https://kerb.example.com.:8443/repo")
	spnHost, err := spnRes.ResolveSPNHost(ctx, dest)
	if err != nil || spnHost != "kerb.example.com" {
		t.Fatalf("ResolveSPNHost = (%q, %v), want \"kerb.example.com\"", spnHost, err)
	}
}

type transformRunningProgram struct {
	mu     sync.Mutex
	cond   *sync.Cond
	inBuf  bytes.Buffer
	outBuf bytes.Buffer
	fn     func([]byte) []byte
	eof    bool
}

func newTransformRunningProgram(fn func([]byte) []byte) *transformRunningProgram {
	p := &transformRunningProgram{fn: fn}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *transformRunningProgram) Stdin() io.WriteCloser { return &transformStdin{p: p} }
func (p *transformRunningProgram) Stdout() io.ReadCloser { return &transformStdout{p: p} }
func (p *transformRunningProgram) Stderr() []byte        { return nil }
func (p *transformRunningProgram) Wait() (int, error)    { return 0, nil }
func (p *transformRunningProgram) Close() error {
	p.mu.Lock()
	if !p.eof {
		p.outBuf.Write(p.fn(p.inBuf.Bytes()))
		p.eof = true
		p.cond.Broadcast()
	}
	p.mu.Unlock()
	return nil
}

type transformStdin struct{ p *transformRunningProgram }

func (w *transformStdin) Write(b []byte) (int, error) {
	w.p.mu.Lock()
	n, err := w.p.inBuf.Write(b)
	w.p.mu.Unlock()
	return n, err
}

func (w *transformStdin) Close() error {
	w.p.mu.Lock()
	if !w.p.eof {
		w.p.outBuf.Write(w.p.fn(w.p.inBuf.Bytes()))
		w.p.eof = true
		w.p.cond.Broadcast()
	}
	w.p.mu.Unlock()
	return nil
}

type transformStdout struct{ p *transformRunningProgram }

func (r *transformStdout) Read(b []byte) (int, error) {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	for !r.p.eof {
		r.p.cond.Wait()
	}
	if r.p.outBuf.Len() == 0 {
		return 0, io.EOF
	}
	return r.p.outBuf.Read(b)
}

func (r *transformStdout) Close() error { return nil }

func TestAccessModeAndEndpointDerivationRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		rawMode := rapid.SampledFrom([]string{"", "none", "NONE", "private", "PRIVATE", "basic", "negotiate", "NEGOTIATE", "ntlm", "custom-xyz"}).Draw(rt, "mode")
		mc := cfglfs.Merge(parseTestView(t, "[lfs \"https://example.com\"]\n\taccess = "+rawMode+"\n"), cfglfs.Loaded{})
		got, err := cfglfs.TranslateAccessMode(mc, "https://example.com/a/b.git/info/lfs")
		if err != nil {
			rt.Fatalf("TranslateAccessMode: %v", err)
		}
		lower := strings.ToLower(rawMode)
		switch lower {
		case "", "none":
			if got != lfshttp.AccessNone {
				rt.Fatalf("mode %q -> %q, want none", rawMode, got)
			}
		case "negotiate":
			if got != lfshttp.AccessNegotiate {
				rt.Fatalf("mode %q -> %q, want negotiate", rawMode, got)
			}
		default:
			if got != lfshttp.AccessBasic {
				rt.Fatalf("mode %q -> %q, want basic", rawMode, got)
			}
		}
	})
}

func TestBuildHTTPClientCloneProxyIsolationAndAdaptExtensionProgramRefusal(t *testing.T) {
	// Poison ambient HTTP_PROXY/NO_PROXY; cloned default transport must set Proxy=nil for both <=0 and >0 timeouts.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	for _, timeout := range []time.Duration{0, 5 * time.Second} {
		cl := cfglfs.BuildHTTPClientCloneWithTLSTimeout(nil, timeout)
		tr, ok := cl.Transport.(*http.Transport)
		if !ok || tr == nil || tr.Proxy != nil {
			t.Fatalf("BuildHTTPClientCloneWithTLSTimeout(nil, %v) Transport = %#v, want *http.Transport with Proxy == nil", timeout, cl.Transport)
		}
		resp, err := cl.Get(srv.URL)
		if err != nil {
			t.Fatalf("BuildHTTPClientCloneWithTLSTimeout(nil, %v) leaked ambient HTTP_PROXY: %v", timeout, err)
		}
		_ = resp.Body.Close()
	}

	ctx := context.Background()
	memLFS := lfsmem.New(lfsmem.DefaultOptions())
	extSpecs, _, err := cfglfs.TranslateExtensions(cfglfs.Merge(parseTestView(t, "[lfs \"extension.Custom\"]\n\tclean = ext-clean %f\n\tsmudge = ext-smudge %f\n"), cfglfs.Loaded{}))
	if err != nil || len(extSpecs) != 1 {
		t.Fatalf("TranslateExtensions: (%+v, %v)", extSpecs, err)
	}

	// 1. DenyAllPrograms, nil Streamer, and RefuseProgramStreamer all unwrap both lfs.ErrProgramRefused and host.ErrProgramRefused.
	for name, progOpts := range map[string]cfglfs.ExtensionProgramOptions{
		"deny-authorizer": {
			Authorizer: host.DenyAllPrograms(),
			Streamer:   host.RefuseProgramStreamer(),
		},
		"nil-streamer": {
			Authorizer: host.AllowAllPrograms(),
			Streamer:   nil,
		},
		"refuse-streamer": {
			Authorizer: host.AllowAllPrograms(),
			Streamer:   host.RefuseProgramStreamer(),
		},
	} {
		auth, streamer := cfglfs.AdaptExtensionProgramOptions(progOpts)
		fOpts := lfs.DefaultFilterOptions()
		fOpts.Store = memLFS
		fOpts.Extensions = extSpecs
		fOpts.Authorizer = auth
		fOpts.Streamer = streamer
		_, cErr := lfs.Clean(ctx, "file.bin", strings.NewReader("payload\n"), fOpts)
		if !errors.Is(cErr, lfs.ErrProgramRefused) || !errors.Is(cErr, host.ErrProgramRefused) {
			t.Fatalf("%s Clean err = %v, want dual lfs.ErrProgramRefused + host.ErrProgramRefused", name, cErr)
		}
	}

	// 2. Non-refusal authorizer failure propagates truthfully rather than masquerading as ErrProgramRefused.
	sentinelAuthErr := errors.New("policy backend unreachable")
	errAuth, errStreamer := cfglfs.AdaptExtensionProgramOptions(cfglfs.ExtensionProgramOptions{
		Authorizer: host.ProgramAuthorizerFunc(func(context.Context, host.ProgramRequest) (bool, error) {
			return false, sentinelAuthErr
		}),
		Streamer: host.ProgramStreamerFunc(func(context.Context, host.ProgramRequest) (host.RunningProgram, error) {
			t.Fatal("streamer must not run when authorizer fails")
			return nil, nil
		}),
	})
	fOptsAuthErr := lfs.DefaultFilterOptions()
	fOptsAuthErr.Store = memLFS
	fOptsAuthErr.Extensions = extSpecs
	fOptsAuthErr.Authorizer = errAuth
	fOptsAuthErr.Streamer = errStreamer
	if _, cErr := lfs.Clean(ctx, "file.bin", strings.NewReader("payload\n"), fOptsAuthErr); !errors.Is(cErr, sentinelAuthErr) || errors.Is(cErr, lfs.ErrProgramRefused) {
		t.Fatalf("Clean(authorizer error) = %v, want %v without ErrProgramRefused", cErr, sentinelAuthErr)
	}

	// 3. Explicit empty Env ([]string{}) is preserved as non-nil []string{} on host.ProgramRequest.
	var gotEnv []string
	emptyEnvAuth, emptyEnvStreamer := cfglfs.AdaptExtensionProgramOptions(cfglfs.ExtensionProgramOptions{
		Authorizer: host.AllowAllPrograms(),
		Env:        []string{},
		Streamer: host.ProgramStreamerFunc(func(_ context.Context, req host.ProgramRequest) (host.RunningProgram, error) {
			gotEnv = req.Env
			return newTransformRunningProgram(func(b []byte) []byte { return b }), nil
		}),
	})
	fOptsEmptyEnv := lfs.DefaultFilterOptions()
	fOptsEmptyEnv.Store = memLFS
	fOptsEmptyEnv.Extensions = extSpecs
	fOptsEmptyEnv.Authorizer = emptyEnvAuth
	fOptsEmptyEnv.Streamer = emptyEnvStreamer
	if _, cErr := lfs.Clean(ctx, "file.bin", strings.NewReader("abc"), fOptsEmptyEnv); cErr != nil {
		t.Fatalf("Clean(empty env): %v", cErr)
	}
	if gotEnv == nil || len(gotEnv) != 0 {
		t.Fatalf("gotEnv = %#v, want non-nil empty []string{}", gotEnv)
	}
}
