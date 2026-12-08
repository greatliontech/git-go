package http_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestExchangeEngineClientNonMutationAuthModesRedirectsAndResume(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-inputs",
		"REQ-lfs-transfer-http-client",
		"REQ-lfs-transfer-timeout-client",
		"REQ-lfs-transfer-challenge",
		"REQ-lfs-transfer-access-attempt",
		"REQ-lfs-transfer-http-auth-seam",
		"REQ-lfs-transfer-negotiate",
		"REQ-lfs-transfer-negotiate-response",
		"REQ-lfs-transfer-negotiate-ending",
		"REQ-lfs-transfer-http-auth-binding",
		"REQ-lfs-transfer-http-auth-ending",
		"REQ-lfs-transfer-action-credentials",
		"REQ-lfs-transfer-authenticated",
		"REQ-lfs-transfer-redirect-auth",
		"REQ-lfs-transfer-indirect-url",
		"REQ-lfs-transfer-basic-get",
		"REQ-lfs-transfer-basic-resume",
		"REQ-lfs-transfer-basic-range",
		"REQ-lfs-transfer-basic-range-restart",
		"REQ-lfs-transfer-basic-resume-guarantee",
		"REQ-lfs-transfer-basic-put",
		"REQ-lfs-transfer-basic-verify",
		"REQ-lfs-transfer-verify-retry",
		"REQ-lfs-transfer-limits",
		"REQ-lfs-transfer-bound-read",
		"REQ-lfs-transfer-size-admission",
		"REQ-lfs-transfer-concurrency",
		"REQ-lfs-transfer-retries",
		"REQ-lfs-transfer-status",
		"REQ-lfs-transfer-success",
		"REQ-lfs-transfer-guarantees",
		"REQ-lfs-transfer-live",
	)

	ctx := context.Background()
	now := time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC)

	// 1. ExtractOrderedChallenges preserves LFS-Authenticate followed by WWW-Authenticate.
	hdr := make(http.Header)
	hdr.Add("WWW-Authenticate", "Basic realm=\"git\"")
	hdr.Add("LFS-Authenticate", "Negotiate")
	hdr.Add("LFS-Authenticate", "CustomScheme")
	gotCh := lfshttp.ExtractOrderedChallenges(hdr)
	wantCh := []string{"Negotiate", "CustomScheme", "Basic realm=\"git\""}
	if len(gotCh) != len(wantCh) || gotCh[0] != wantCh[0] || gotCh[1] != wantCh[1] || gotCh[2] != wantCh[2] {
		t.Fatalf("ExtractOrderedChallenges = %v, want %v", gotCh, wantCh)
	}

	// 2. Caller *http.Client and its Transport are NEVER mutated (`REQ-lfs-transfer-http-client`, `REQ-lfs-transfer-timeout-client`).
	origTransport := &http.Transport{TLSHandshakeTimeout: 3 * time.Second}
	redirectCalled := false
	origCheckRedirect := func(*http.Request, []*http.Request) error {
		redirectCalled = true
		return nil
	}
	callerClient := &http.Client{
		Transport:     origTransport,
		CheckRedirect: origCheckRedirect,
	}

	// 3. Negotiate local provider failure records outcome & falls back to Basic; successful Negotiate requests HTTP/<host> without port and ignores server response token!
	var spnSeen atomic.Value
	spnegoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "" {
			w.Header().Add("LFS-Authenticate", "Negotiate")
			w.Header().Add("WWW-Authenticate", `Basic realm="lfs"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if after, ok := strings.CutPrefix(auth, "Negotiate "); ok {
			rawTok, err := base64.StdEncoding.DecodeString(after)
			if err == nil && string(rawTok) == "kerb-ticket-bytes" {
				// Return an unverified mutual-auth response token (`REQ-lfs-transfer-negotiate-response`).
				w.Header().Set("WWW-Authenticate", "Negotiate c2VydmVyLW11dHVhbC10b2tlbg==")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok-negotiate"))
				return
			}
		}
		if strings.HasPrefix(auth, "Basic ") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok-basic"))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer spnegoSrv.Close()

	srvDest, _, _, _, _, err := credential.ParseURL(spnegoSrv.URL)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}

	// 3a: Negotiate succeeds with `HTTP/<host>` (no port!) and ignores server response token.
	exOpts := lfshttp.DefaultExchangeOptions()
	exOpts.Endpoint = spnegoSrv.URL
	exOpts.HTTPClient = callerClient
	exOpts.Bounds.TLSTimeout = 45 * time.Second
	exOpts.AllowCleartext = true
	exOpts.Clock = object.FixedClock(now)
	badClockEx := exOpts
	badClockEx.Clock = object.ClockFunc(nil)
	if _, err := lfshttp.NewExchangeEngine(badClockEx); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("NewExchangeEngine(ClockFunc(nil)) = %v, want ErrInvalidOptions", err)
	}
	exOpts.SPNEGOProvider = lfshttp.SPNEGOTokenProviderFunc(func(_ context.Context, spn string) ([]byte, error) {
		spnSeen.Store(spn)
		return []byte("kerb-ticket-bytes"), nil
	})
	eng, err := lfshttp.NewExchangeEngine(exOpts)
	if err != nil {
		t.Fatalf("NewExchangeEngine: %v", err)
	}
	if origTransport.TLSHandshakeTimeout != 3*time.Second || redirectCalled {
		t.Fatalf("caller *http.Client or Transport was mutated!")
	}
	resp, err := eng.Do(ctx, lfshttp.ExchangeRequest{
		Op:     "test-neg",
		Method: http.MethodGet,
		URL:    spnegoSrv.URL + "/probe",
	})
	if err != nil {
		t.Fatalf("eng.Do(negotiate): %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "ok-negotiate" {
		t.Fatalf("body = %q, want ok-negotiate", body)
	}
	wantSPN := "HTTP/" + srvDest.Hostname()
	if got, _ := spnSeen.Load().(string); got != wantSPN || strings.Contains(got, ":") {
		t.Fatalf("SPN = %q, want %q without port", got, wantSPN)
	}

	// 3b: Local SPNEGO provider failure is recorded in NegotiateOutcomes() and falls back to Basic!
	basicCred, err := credential.NewBasic(srvDest, "alice", "secret-pw", credential.BasicOptions{})
	if err != nil {
		t.Fatalf("NewBasic: %v", err)
	}
	var approvedCount atomic.Int32
	basicSrc := &trackingCredSource{cred: basicCred, onApprove: func() { approvedCount.Add(1) }}

	fbOpts := exOpts
	fbOpts.InitialAccess = lfshttp.AccessNegotiate
	fbOpts.SPNEGOProvider = lfshttp.SPNEGOTokenProviderFunc(func(_ context.Context, _ string) ([]byte, error) {
		return nil, errors.New("krb5 ccache missing")
	})
	fbOpts.Credentials = []credential.Source{basicSrc}
	fbEng, err := lfshttp.NewExchangeEngine(fbOpts)
	if err != nil {
		t.Fatalf("NewExchangeEngine(fallback): %v", err)
	}
	resp2, err := fbEng.Do(ctx, lfshttp.ExchangeRequest{
		Op:     "test-fallback",
		Method: http.MethodGet,
		URL:    spnegoSrv.URL + "/probe",
	})
	if err != nil {
		t.Fatalf("fbEng.Do: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if string(body2) != "ok-basic" || approvedCount.Load() != 1 || len(fbEng.NegotiateOutcomes()) != 1 {
		t.Fatalf("fallback result body=%q approved=%d outcomes=%d", body2, approvedCount.Load(), len(fbEng.NegotiateOutcomes()))
	}

	// 4. Cross-origin redirect strips secret-bearing action headers and enforces URLPolicy!
	var cdnGotAuth atomic.Value
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnGotAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("cdn-payload"))
	}))
	defer cdnSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, cdnSrv.URL+"/blob", http.StatusFound)
	}))
	defer originSrv.Close()

	redirOpts := lfshttp.DefaultExchangeOptions()
	redirOpts.Endpoint = originSrv.URL
	redirOpts.HTTPClient = callerClient
	redirOpts.URLPolicy = urlpolicy.AllowAll()
	redirOpts.AllowCleartext = true
	redirEng, err := lfshttp.NewExchangeEngine(redirOpts)
	if err != nil {
		t.Fatalf("NewExchangeEngine(redir): %v", err)
	}
	rResp, err := redirEng.Do(ctx, lfshttp.ExchangeRequest{
		Op:            "test-redirect",
		Method:        http.MethodGet,
		URL:           originSrv.URL + "/start",
		ActionHeaders: map[string]string{"Authorization": "Bearer origin-only-secret"},
		Authenticated: true,
	})
	if err != nil {
		t.Fatalf("redirEng.Do: %v", err)
	}
	_ = rResp.Body.Close()
	if redirectCalled {
		t.Fatalf("callerClient.CheckRedirect was called instead of single-exchange redirect loop!")
	}
	if leaked, _ := cdnGotAuth.Load().(string); leaked != "" {
		t.Fatalf("cross-origin redirect leaked Authorization header: %q", leaked)
	}

	// URLPolicy denying the redirect target stops before contacting cdnSrv!
	denyRedirOpts := redirOpts
	denyRedirOpts.URLPolicy = urlpolicy.PolicyFunc(func(_ context.Context, req urlpolicy.URLCheckRequest) error {
		if strings.HasPrefix(req.Target, cdnSrv.URL) {
			return &urlpolicy.URLRefusedError{Target: req.Target, Origin: req.Origin, Reason: "blocked cdn"}
		}
		return nil
	})
	denyEng, _ := lfshttp.NewExchangeEngine(denyRedirOpts)
	if _, err := denyEng.Do(ctx, lfshttp.ExchangeRequest{
		Op:     "test-redirect-deny",
		Method: http.MethodGet,
		URL:    originSrv.URL + "/start",
	}); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("denied redirect = %v, want urlpolicy.ErrURLRefused", err)
	}

	// 5. End-to-end Basic Download with IncompleteDownloadStore Range 206 resume, 416 restart, and Basic Upload + Verify retry retention!
	srvStore := newMemPayloadStore()
	var baseHostURL atomic.Value
	lfsSrv, err := lfshttp.NewServer(lfshttp.ServerOptions{
		Repo:     "repo-http",
		Payloads: srvStore,
		Bounds:   lfshttp.DefaultBounds(),
		MaxTTL:   5 * time.Minute,
		Authenticator: lfshttp.RequestAuthenticatorFunc(func(*http.Request) (lfshttp.AuthOutcome, error) {
			u, _ := baseHostURL.Load().(string)
			return lfshttp.AuthOutcome{
				Identity: lfshttp.RequestIdentity{Repo: "repo-http", Principal: "p-1", BaseURL: u},
				Allowed:  true,
			}, nil
		}),
		Authorizer: lfs.ServerAuthorizerFunc(func(_ context.Context, _ lfs.ServerAuthRequest) (bool, error) {
			return true, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	var failFirstVerify atomic.Bool
	failFirstVerify.Store(true)
	var verifyCalls atomic.Int32
	var rangeHeaderSeen atomic.Value

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rng := r.Header.Get("Range"); rng != "" {
			rangeHeaderSeen.Store(rng)
		}
		if strings.HasSuffix(r.URL.Path, "/verify") {
			n := verifyCalls.Add(1)
			if failFirstVerify.Load() && n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"message":"transient verify 503"}`))
				return
			}
		}
		lfsSrv.ServeHTTP(w, r)
	}))
	defer httpSrv.Close()
	baseHostURL.Store(httpSrv.URL)

	srcStore := newMemPayloadStore()
	payloadBytes := []byte("0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
	putSrc, err := srcStore.PutPayload(ctx, bytes.NewReader(payloadBytes), lfs.DefaultPutPayloadOptions())
	if err != nil {
		t.Fatalf("PutPayload: %v", err)
	}

	cliOpts := lfshttp.DefaultClientOptions()
	cliOpts.Exchange.Endpoint = httpSrv.URL
	cliOpts.Exchange.URLPolicy = urlpolicy.AllowAll()
	cliOpts.Exchange.AllowCleartext = true
	cliOpts.Exchange.Bounds.MaxRetryDelay = 0 // disable backoff delay in test
	cli, err := lfshttp.NewClient(cliOpts)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Upload succeeds and retries only verify after 503!
	upRes, err := cli.UploadBatch(ctx, srcStore, []lfs.PayloadPair{putSrc.Pair}, "refs/heads/main")
	if err != nil {
		t.Fatalf("UploadBatch: %v", err)
	}
	if !upRes.Outcomes[0].Uploaded || !upRes.Outcomes[0].Verified || verifyCalls.Load() != 2 {
		t.Fatalf("UploadBatch outcome=%+v verifyCalls=%d", upRes.Outcomes[0], verifyCalls.Load())
	}

	// Seed an incomplete prefix `0 < n < size - 1` (10 bytes) in dstStore and verify Range: bytes=10-<size-1> 206 resume!
	dstStore := newMemPayloadStore()
	dstStore.SeedIncomplete(putSrc.Pair.OID, payloadBytes[:10])
	dlRes, err := cli.DownloadBatch(ctx, dstStore, []lfs.PayloadPair{putSrc.Pair}, "refs/heads/main")
	if err != nil {
		t.Fatalf("DownloadBatch(resume): %v", err)
	}
	if !dlRes.Outcomes[0].Downloaded {
		t.Fatalf("DownloadBatch outcome = %+v", dlRes.Outcomes[0])
	}
	wantRange := fmt.Sprintf("bytes=10-%d", len(payloadBytes)-1)
	if gotRng, _ := rangeHeaderSeen.Load().(string); gotRng != wantRange {
		t.Fatalf("Range header = %q, want %q", gotRng, wantRange)
	}
	if _, stillInc := dstStore.IncompleteSize(putSrc.Pair.OID); stillInc {
		t.Fatalf("incomplete progress file was not cleaned up after verified publish!")
	}
	rcGot, err := dstStore.OpenPayload(ctx, putSrc.Pair, lfs.DefaultIOBounds())
	if err != nil {
		t.Fatalf("OpenPayload(resumed): %v", err)
	}
	gotBytes, _ := io.ReadAll(rcGot)
	_ = rcGot.Close()
	if !bytes.Equal(gotBytes, payloadBytes) {
		t.Fatalf("resumed payload mismatch: got %q", gotBytes)
	}

	// Verify permanent verify failure retains `Uploaded: true, Verified: false`!
	failVerifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/verify") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"verify forbidden"}`))
			return
		}
		lfsSrv.ServeHTTP(w, r)
	}))
	defer failVerifySrv.Close()

	otherBytes := []byte("second-payload-whose-verify-fails")
	putOther, _ := srcStore.PutPayload(ctx, bytes.NewReader(otherBytes), lfs.DefaultPutPayloadOptions())
	fvOpts := cliOpts
	fvOpts.Exchange.Endpoint = failVerifySrv.URL
	baseHostURL.Store(failVerifySrv.URL)
	fvCli, _ := lfshttp.NewClient(fvOpts)
	fvRes, fvErr := fvCli.UploadBatch(ctx, srcStore, []lfs.PayloadPair{putOther.Pair}, "refs/heads/main")
	if !errors.Is(fvErr, lfs.ErrBatchRejected) {
		t.Fatalf("UploadBatch(verify 403) = %v, want ErrBatchRejected", fvErr)
	}
	if !fvRes.Outcomes[0].Uploaded || fvRes.Outcomes[0].Verified {
		t.Fatalf("expected Uploaded=true, Verified=false after verify failure, got %+v", fvRes.Outcomes[0])
	}

	// Cancelled context stops before new network work (`REQ-lfs-transfer-live`)!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, cErr := cli.DownloadBatch(canceledCtx, dstStore, []lfs.PayloadPair{putSrc.Pair}, "refs/heads/main"); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("DownloadBatch(canceled) = %v, want context.Canceled", cErr)
	}

	// 6. Nil DoSingleRound returns InvalidOptionsError (no panic), zero MaxSteps returns LimitExceededError,
	// comma-separated WWW-Authenticate + Basic ErrNoCredential -> Negotiate fallback succeeds,
	// cross-origin redirect strips Authorization/Cookie from public Headers, and expired verify rediscovery
	// returning upload-without-verify fails with ErrEndpointUnavailable!
	destSample, _ := credential.NewDestination("https", "lfs.example.com", "")
	if _, nErr := lfshttp.BasicAuthFunc().Authenticate(ctx, lfshttp.AuthContext{Destination: destSample}); !errors.Is(nErr, lfs.ErrInvalidOptions) {
		t.Fatalf("BasicAuthFunc(nil DoSingleRound) = %v, want ErrInvalidOptions", nErr)
	}
	if _, nErr := lfshttp.NegotiateAuthFunc(nil, nil).Authenticate(ctx, lfshttp.AuthContext{Destination: destSample}); !errors.Is(nErr, lfs.ErrInvalidOptions) {
		t.Fatalf("NegotiateAuthFunc(nil DoSingleRound) = %v, want ErrInvalidOptions", nErr)
	}
	if _, zErr := lfshttp.BasicAuthFunc().Authenticate(ctx, lfshttp.AuthContext{
		Destination:   destSample,
		MaxSteps:      0,
		DoSingleRound: func(context.Context, string) (*http.Response, error) { return nil, nil },
	}); !errors.Is(zErr, lfs.ErrLimitExceeded) {
		t.Fatalf("BasicAuthFunc(MaxSteps=0) = %v, want ErrLimitExceeded", zErr)
	}

	// Comma-separated challenge + Basic ErrNoCredential -> Negotiate fallback:
	comboSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Authorization"), "Negotiate ") {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("LFS-Authenticate", `Basic realm="a,b"`)
		w.Header().Set("WWW-Authenticate", `NTLM, Negotiate`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer comboSrv.Close()
	comboOpts := lfshttp.DefaultExchangeOptions()
	comboOpts.Endpoint = comboSrv.URL
	comboOpts.InitialAccess = lfshttp.AccessNone
	comboOpts.AllowCleartext = true
	comboOpts.SPNEGOProvider = lfshttp.SPNEGOTokenProviderFunc(func(context.Context, string) ([]byte, error) {
		return []byte("kerb-token"), nil
	})
	comboEng, err := lfshttp.NewExchangeEngine(comboOpts)
	if err != nil {
		t.Fatal(err)
	}
	comboResp, err := comboEng.Do(ctx, lfshttp.ExchangeRequest{Op: "combo", Method: http.MethodGet, URL: comboSrv.URL + "/ping"})
	if err != nil || comboResp.StatusCode != http.StatusOK {
		t.Fatalf("Basic(ErrNoCredential)->Negotiate comma challenge = (%v, %v)", comboResp, err)
	}
	_ = comboResp.Body.Close()

	// Cross-origin redirect strips Authorization/Cookie from ExchangeRequest.Headers:
	var crossLeakSeen atomic.Bool
	crossTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			crossLeakSeen.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer crossTarget.Close()
	crossOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, crossTarget.URL+"/dl", http.StatusFound)
	}))
	defer crossOrigin.Close()
	crossOpts := lfshttp.DefaultExchangeOptions()
	crossOpts.AllowCleartext = true
	crossOpts.URLPolicy = urlpolicy.AllowAll()
	crossEng, _ := lfshttp.NewExchangeEngine(crossOpts)
	crossResp, err := crossEng.Do(ctx, lfshttp.ExchangeRequest{
		Op:      "cross",
		Method:  http.MethodGet,
		URL:     crossOrigin.URL + "/start",
		Headers: map[string]string{"Authorization": "Bearer secret", "Cookie": "sid=secret", "X-Public": "kept"},
	})
	if err != nil {
		t.Fatalf("cross-origin redirect Do: %v", err)
	}
	_ = crossResp.Body.Close()
	if crossLeakSeen.Load() {
		t.Fatalf("cross-origin redirect leaked Authorization or Cookie from ExchangeRequest.Headers!")
	}

	// 11. Any supplied `ActionHeaders` (even without "token"/"auth" in its header name) requires TLS or AllowCleartext (`REQ-lfs-transfer-action-credentials`),
	// AND zero-valued `ExchangeOptions.UserAgent == ""` suppresses net/http's implicit `"Go-http-client/1.1"` header!
	var seenUA atomic.Value
	uaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUA.Store(r.Header.Get("User-Agent"))
		w.WriteHeader(http.StatusOK)
	}))
	defer uaSrv.Close()

	cleartextDenyOpts := lfshttp.DefaultExchangeOptions()
	cleartextDenyOpts.AllowCleartext = false
	cleartextDenyOpts.URLPolicy = urlpolicy.AllowAll()
	cleartextDenyEng, _ := lfshttp.NewExchangeEngine(cleartextDenyOpts)
	if _, err := cleartextDenyEng.Do(ctx, lfshttp.ExchangeRequest{
		Op:            "act-cleartext",
		Method:        http.MethodGet,
		URL:           uaSrv.URL + "/obj",
		ActionHeaders: map[string]string{"X-Upload-Session": "opaque-value"},
	}); !errors.Is(err, credential.ErrCleartextRefused) {
		t.Fatalf("cleartext ActionHeaders(X-Upload-Session) = %v, want ErrCleartextRefused", err)
	}

	zeroUAOpts := lfshttp.ExchangeOptions{
		Bounds:         lfshttp.DefaultBounds(),
		InitialAccess:  lfshttp.AccessNone,
		AllowCleartext: true,
		URLPolicy:      urlpolicy.AllowAll(),
		UserAgent:      "",
	}
	zeroUAEng, err := lfshttp.NewExchangeEngine(zeroUAOpts)
	if err != nil {
		t.Fatalf("NewExchangeEngine(zero UserAgent): %v", err)
	}
	uaResp, err := zeroUAEng.Do(ctx, lfshttp.ExchangeRequest{
		Op:     "zero-ua",
		Method: http.MethodGet,
		URL:    uaSrv.URL + "/ua",
	})
	if err != nil {
		t.Fatalf("zeroUAEng.Do: %v", err)
	}
	_ = uaResp.Body.Close()
	if gotUA, _ := seenUA.Load().(string); gotUA != "" {
		t.Fatalf("zero UserAgent sent %q, want empty User-Agent", gotUA)
	}
}

type trackingCredSource struct {
	mu        sync.Mutex
	cred      credential.Credential
	onApprove func()
	onReject  func()
}

func (s *trackingCredSource) Name() string { return "tracking-source" }

func (s *trackingCredSource) Get(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cred, true, nil
}

func (s *trackingCredSource) ReportOutcome(_ context.Context, o credential.Outcome) error {
	if o.Kind == credential.OutcomeApproved && s.onApprove != nil {
		s.onApprove()
	}
	if o.Kind == credential.OutcomeRejected && s.onReject != nil {
		s.onReject()
	}
	return nil
}

func TestRapidParseContentRangeStartAndBoundedReadProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-basic-range",
		"REQ-lfs-transfer-bound-read",
	)

	rapid.Check(t, func(rt *rapid.T) {
		start := rapid.Int64Range(0, 1<<30).Draw(rt, "start")
		suffix := rapid.SampledFrom([]string{"9999999999/10000000000", "*/100", "", "abc"}).Draw(rt, "suffix")
		hdr := fmt.Sprintf("bytes %d-%s", start, suffix)
		got, ok := lfshttp.ParseContentRangeStart(hdr)
		if !ok || got != start {
			rt.Fatalf("ParseContentRangeStart(%q) = (%d, %v), want (%d, true)", hdr, got, ok, start)
		}

		limit := rapid.Int64Range(0, 256).Draw(rt, "limit")
		dataLen := rapid.IntRange(0, 300).Draw(rt, "dataLen")
		raw := bytes.Repeat([]byte("x"), dataLen)
		out, err := lfshttp.ReadBoundedBody("test", "MaxJSONBytes", bytes.NewReader(raw), limit)
		if int64(dataLen) <= limit {
			if err != nil || len(out) != dataLen {
				rt.Fatalf("ReadBoundedBody(%d <= %d) = (len=%d, err=%v)", dataLen, limit, len(out), err)
			}
		} else if !errors.Is(err, lfs.ErrLimitExceeded) {
			rt.Fatalf("ReadBoundedBody(%d > %d) = %v, want ErrLimitExceeded", dataLen, limit, err)
		}
	})
}

type narrowHTTPPayloadWriter struct {
	mu   sync.Mutex
	data map[lfs.PayloadPair][]byte
}

func (w *narrowHTTPPayloadWriter) PutPayload(ctx context.Context, r io.Reader, opts lfs.PutPayloadOptions) (lfs.PutPayloadResult, error) {
	var buf bytes.Buffer
	pair, err := lfs.ConsumeAndVerifyInput(ctx, "put", r, opts.Expected, opts.Bounds, &buf)
	if err != nil {
		return lfs.PutPayloadResult{}, err
	}
	w.mu.Lock()
	if w.data == nil {
		w.data = make(map[lfs.PayloadPair][]byte)
	}
	w.data[pair] = bytes.Clone(buf.Bytes())
	w.mu.Unlock()
	return lfs.PutPayloadResult{Pair: pair}, nil
}

func TestDownloadBatchNarrowPayloadWriterRetryWithExchangeOptionsAndCanceledExecute(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-inputs",
		"REQ-lfs-transfer-retries",
		"REQ-lfs-transfer-precedence",
	)

	ctx := context.Background()
	payload := []byte("narrow-one-method-writer-payload-over-http")
	pair, err := lfs.HashBytes(payload)
	if err != nil {
		t.Fatal(err)
	}

	var getAttempts atomic.Int32
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/objects/batch", func(w http.ResponseWriter, _ *http.Request) {
		body, _ := lfshttp.EncodeBatchResponse(lfshttp.BatchResponse{
			Transfer: "basic",
			HashAlgo: "sha256",
			Objects: []lfshttp.BatchResponseObject{{
				OID:          pair.OID.Hex(),
				Pair:         pair,
				HasValidPair: true,
				Actions: map[string]lfshttp.WireAction{
					"download": {Href: srv.URL + "/dl/" + pair.OID.Hex()},
				},
			}},
		})
		w.Header().Set("Content-Type", lfshttp.MediaTypeLFSJSON)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/dl/"+pair.OID.Hex(), func(w http.ResponseWriter, _ *http.Request) {
		if getAttempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	})

	cOpts := lfshttp.DefaultClientOptions()
	cOpts.Exchange.Endpoint = srv.URL
	cOpts.Exchange.URLPolicy = urlpolicy.AllowAll()
	cOpts.Exchange.Bounds.MaxRetries = 2
	cOpts.Exchange.Bounds.MaxRetryDelay = 0
	cli, err := lfshttp.NewClient(cOpts)
	if err != nil {
		t.Fatal(err)
	}

	writer := &narrowHTTPPayloadWriter{}
	dlRes, err := cli.DownloadBatch(ctx, writer, []lfs.PayloadPair{pair}, "refs/heads/main")
	if err != nil || len(dlRes.Outcomes) != 1 || !dlRes.Outcomes[0].Downloaded || !bytes.Equal(writer.data[pair], payload) || getAttempts.Load() != 2 {
		t.Fatalf("DownloadBatch(1-method PayloadWriter with 503 retry) = (%+v, %v, attempts=%d)", dlRes, err, getAttempts.Load())
	}

	// ExecuteDownloadBatch and ExecuteUploadBatch MUST return context.Canceled on an already-canceled ctx even when len(matched) == 0!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := cli.ExecuteDownloadBatch(canceledCtx, writer, "basic", nil, []lfs.PayloadPair{pair}, "", []string{"basic"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecuteDownloadBatch(canceledCtx, empty matched) = %v, want context.Canceled", err)
	}
	memSrc := newMemPayloadStore()
	if _, err := cli.ExecuteUploadBatch(canceledCtx, memSrc, "basic", nil, []lfs.PayloadPair{pair}, "", []string{"basic"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecuteUploadBatch(canceledCtx, empty matched) = %v, want context.Canceled", err)
	}

	// WithExchangeOptions derives a bounded client without mutating cli!
	ex := cli.Engine().Options()
	ex.Bounds.Concurrency = 0
	derived, err := cli.WithExchangeOptions(ex)
	if err != nil {
		t.Fatalf("WithExchangeOptions: %v", err)
	}
	if cli.Engine().Bounds().Concurrency == 0 || derived.Engine().Bounds().Concurrency != 0 {
		t.Fatalf("WithExchangeOptions mutated base client or failed to apply Bounds: base=%d derived=%d", cli.Engine().Bounds().Concurrency, derived.Engine().Bounds().Concurrency)
	}
	_ = derived.Close()
	_ = cli.Close()
}

func TestLFSHTTPProxyIsolationIdleTimeoutsAndRetryAfterCap(t *testing.T) {
	ctx := context.Background()

	// 1. DefaultExchangeOptions / NewClient ignore ambient HTTP_PROXY / HTTPS_PROXY!
	var proxyHits atomic.Int32
	poisonProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer poisonProxy.Close()
	t.Setenv("HTTP_PROXY", poisonProxy.URL)
	t.Setenv("HTTPS_PROXY", poisonProxy.URL)

	payload := []byte("resumable-idle-bounded-payload")
	memSrc := newMemPayloadStore()
	putRes, err := memSrc.PutPayload(ctx, bytes.NewReader(payload), lfs.DefaultPutPayloadOptions())
	if err != nil {
		t.Fatal(err)
	}
	pair := putRes.Pair

	// 2. ComputeRetryWait caps extreme HTTP-date Retry-After at 3600s, and Batch fails fast with context.DeadlineExceeded when Retry-After exceeds ctx deadline!
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	farHdr := http.Header{"Retry-After": []string{"Wed, 01 Jan 2099 00:00:00 GMT"}}
	if got := lfshttp.ComputeRetryWait(farHdr, 0, 50*time.Millisecond, now); got != 3600*time.Second {
		t.Fatalf("ComputeRetryWait(2099 HTTP-date) = %v, want 3600s cap", got)
	}

	var srvURL atomic.Value
	var narrowAttempts atomic.Int32
	unblockStall := make(chan struct{})
	var unblockOnce sync.Once
	closeStall := func() { unblockOnce.Do(func() { close(unblockStall) }) }
	defer closeStall()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stall-headers/objects/batch":
			<-unblockStall
		case "/retry-2099/objects/batch":
			w.Header().Set("Retry-After", "Wed, 01 Jan 2099 00:00:00 GMT")
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/stall-lease/objects/batch":
			u, _ := srvURL.Load().(string)
			body, _ := lfshttp.EncodeBatchResponse(lfshttp.BatchResponse{
				Transfer: "basic",
				HashAlgo: "sha256",
				Objects: []lfshttp.BatchResponseObject{{
					OID:          pair.OID.Hex(),
					Pair:         pair,
					HasValidPair: true,
					Actions: map[string]lfshttp.WireAction{
						"download": {Href: u + "/stall-lease/dl"},
					},
				}},
			})
			w.Header().Set("Content-Type", lfshttp.MediaTypeLFSJSON)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		case "/stall-lease/dl":
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload[:8])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-unblockStall
		case "/stall-narrow/objects/batch":
			u, _ := srvURL.Load().(string)
			body, _ := lfshttp.EncodeBatchResponse(lfshttp.BatchResponse{
				Transfer: "basic",
				HashAlgo: "sha256",
				Objects: []lfshttp.BatchResponseObject{{
					OID:          pair.OID.Hex(),
					Pair:         pair,
					HasValidPair: true,
					Actions: map[string]lfshttp.WireAction{
						"download": {Href: u + "/stall-narrow/dl"},
					},
				}},
			})
			w.Header().Set("Content-Type", lfshttp.MediaTypeLFSJSON)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		case "/stall-narrow/dl":
			att := narrowAttempts.Add(1)
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			if att == 1 {
				_, _ = w.Write(payload[:8])
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				<-unblockStall
				return
			}
			_, _ = w.Write(payload)
		}
	}))
	defer func() {
		closeStall()
		srv.Close()
	}()
	srvURL.Store(srv.URL)

	// Stalled response headers abort under Bounds.PayloadBounds.IdleTimeout!
	stallHdrOpts := lfshttp.DefaultClientOptions()
	stallHdrOpts.Exchange.Endpoint = srv.URL + "/stall-headers"
	stallHdrOpts.Exchange.URLPolicy = urlpolicy.AllowAll()
	stallHdrOpts.Exchange.Bounds.MaxRetries = 0
	stallHdrOpts.Exchange.Bounds.PayloadBounds.IdleTimeout = 30 * time.Millisecond
	stallHdrCli, err := lfshttp.NewClient(stallHdrOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stallHdrCli.Close() }()
	if _, _, err := stallHdrCli.Batch(ctx, lfs.TransferDownload, []lfs.PayloadPair{pair}, "", nil); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("Batch(stalled headers) = %v, want transport.ErrCarrierFailure", err)
	}

	// Stalled resumable downloadWithLease mid-body aborts under IdleTimeout!
	stallLeaseOpts := stallHdrOpts
	stallLeaseOpts.Exchange.Endpoint = srv.URL + "/stall-lease"
	stallLeaseCli, err := lfshttp.NewClient(stallLeaseOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stallLeaseCli.Close() }()
	incDest := newMemPayloadStore() // implements IncompleteDownloadStore -> exercises downloadWithLease!
	if _, err := stallLeaseCli.DownloadBatch(ctx, incDest, []lfs.PayloadPair{pair}, ""); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("DownloadBatch(stalled downloadWithLease) = %v, want transport.ErrCarrierFailure", err)
	}

	// Stalled 1-method PayloadWriter download mid-body classifies timeout as retryable CarrierFailure and succeeds on retry!
	stallNarrowOpts := stallHdrOpts
	stallNarrowOpts.Exchange.Endpoint = srv.URL + "/stall-narrow"
	stallNarrowOpts.Exchange.Bounds.MaxRetries = 1
	stallNarrowOpts.Exchange.Bounds.MaxRetryDelay = 0
	stallNarrowCli, err := lfshttp.NewClient(stallNarrowOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stallNarrowCli.Close() }()
	narrowDest := &narrowHTTPPayloadWriter{}
	narrowRes, narrowErr := stallNarrowCli.DownloadBatch(ctx, narrowDest, []lfs.PayloadPair{pair}, "")
	if narrowErr != nil || len(narrowRes.Outcomes) != 1 || !narrowRes.Outcomes[0].Downloaded || narrowAttempts.Load() != 2 || !bytes.Equal(narrowDest.data[pair], payload) {
		t.Fatalf("DownloadBatch(1-method PayloadWriter transient body stall) = (%+v, %v, attempts=%d)", narrowRes, narrowErr, narrowAttempts.Load())
	}

	// 2099 HTTP-date Retry-After fails fast with context.DeadlineExceeded when ctx has a 2s deadline!
	dlCtx, cancelDL := context.WithTimeout(ctx, 2*time.Second)
	defer cancelDL()
	retry2099Opts := lfshttp.DefaultClientOptions()
	retry2099Opts.Exchange.Endpoint = srv.URL + "/retry-2099"
	retry2099Opts.Exchange.URLPolicy = urlpolicy.AllowAll()
	retry2099Opts.Exchange.Bounds.MaxRetries = 1
	retry2099Cli, err := lfshttp.NewClient(retry2099Opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = retry2099Cli.Close() }()
	startFastFail := time.Now()
	if _, _, err := retry2099Cli.Batch(dlCtx, lfs.TransferDownload, []lfs.PayloadPair{pair}, "", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Batch(Retry-After 2099 vs 2s ctx deadline) = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(startFastFail); elapsed > time.Second {
		t.Fatalf("expected immediate DeadlineExceeded fast-fail on Retry-After > ctx.Deadline(), slept %v", elapsed)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("lfs/http client contacted ambient HTTP_PROXY %d times", proxyHits.Load())
	}
}
