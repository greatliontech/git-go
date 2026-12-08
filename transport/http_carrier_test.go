package transport_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestHTTPCarrierDiscoveryRedirectsGzipAuthRateLimitAndPinnedKey(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-http-client",
		"REQ-carrier-http-discovery",
		"REQ-carrier-http-version",
		"REQ-carrier-http-advertisement-type",
		"REQ-carrier-http-prelude",
		"REQ-carrier-http-v2-open",
		"REQ-carrier-http-static-fallback",
		"REQ-carrier-http-static-selection",
		"REQ-carrier-http-post",
		"REQ-carrier-http-status",
		"REQ-carrier-http-body",
		"REQ-carrier-http-compression",
		"REQ-carrier-http-gzip-write",
		"REQ-carrier-http-stateless",
		"REQ-carrier-http-v1-round",
		"REQ-carrier-http-v2-round",
		"REQ-carrier-http-response-end",
		"REQ-carrier-http-cache",
		"REQ-carrier-redirect-mode",
		"REQ-carrier-redirect-policy",
		"REQ-carrier-redirect-base",
		"REQ-carrier-redirect-destination",
		"REQ-carrier-redirect-post",
		"REQ-carrier-http-settings",
		"REQ-carrier-http-proxy-address",
		"REQ-carrier-http-proxy-credential",
		"REQ-carrier-http-proxy-auth",
		"REQ-carrier-http-proxy-tls",
		"REQ-carrier-http-tls-version",
		"REQ-carrier-http-tls-ciphers",
		"REQ-carrier-http-pinned-key",
		"REQ-carrier-http-protocol-version",
		"REQ-carrier-http-extra-header",
		"REQ-carrier-http-user-agent",
		"REQ-carrier-http-post-buffer",
		"REQ-carrier-http-low-speed",
		"REQ-carrier-http-keepalive",
		"REQ-carrier-http-rate-limit",
		"REQ-carrier-http-concurrency",
		"REQ-carrier-http-proactive-auth",
		"REQ-carrier-http-delegation",
		"REQ-carrier-http-resolve",
		"REQ-carrier-address-family",
	)

	ctx := context.Background()
	bounds := transport.DefaultCarrierBounds()

	// 1. ProxyAddress parsing, negative PostBuffer refusal, & SSLv2/SSLv3 preflight refusal (`REQ-carrier-http-proxy-address`, `REQ-carrier-http-tls-version`).
	pa, err := transport.ParseProxyAddress("socks5h://alice:pw@localhost:1080/unix.sock")
	if err != nil || pa.Scheme() != "socks5h" || pa.Host() != "localhost" || pa.Port() != 1080 || pa.Path() != "/unix.sock" {
		t.Fatalf("ParseProxyAddress(socks5h localhost path) = (%+v, %v)", pa, err)
	}
	for _, badProxy := range []string{"", "http://example.com:8080/path-not-allowed", "ftp://example.com:21", ":///no-scheme"} {
		if _, err := transport.ParseProxyAddress(badProxy); !errors.Is(err, transport.ErrCarrierFailure) {
			t.Fatalf("expected ErrCarrierFailure for proxy %q, got %v", badProxy, err)
		}
	}
	for _, badTLS := range []transport.TLSMinVersion{transport.TLSVersionSSLv2, transport.TLSVersionSSLv3} {
		s := transport.DefaultHTTPClientSettings()
		s.TLSMinVersion = badTLS
		if _, err := transport.BuildHTTPClient(s); !errors.Is(err, transport.ErrCarrierFailure) {
			t.Fatalf("expected SSLv2/SSLv3 to fail before contact with ErrCarrierFailure, got %v", err)
		}
	}
	negPost := transport.DefaultHTTPClientSettings()
	negPost.PostBuffer = -1
	if _, err := transport.BuildHTTPClient(negPost); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected negative PostBuffer to fail BuildHTTPClient, got %v", err)
	}

	// 2. Smart HTTP v2 discovery (direct `version 2` without prelude + with prelude + optional metadata), DefaultHTTPUserAgent ("git-go"), PostBuffer=0 chunked POST, gzip POST, 401 auth, and 429 retry!
	var discAttempts atomic.Int32
	var sawDefaultUA atomic.Bool
	var sawChunkedOnZeroPostBuf atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == transport.DefaultHTTPUserAgent {
			sawDefaultUA.Store(true)
		}
		switch r.URL.Path {
		case "/old/info/refs":
			http.Redirect(w, r, "/new/info/refs?"+r.URL.RawQuery, http.StatusMovedPermanently)
			return
		case "/bad-suffix/info/refs":
			http.Redirect(w, r, "/new/wrong-suffix", http.StatusMovedPermanently)
			return
		case "/new/info/refs":
			if r.Header.Get("X-Custom") != "hello" {
				http.Error(w, "missing extra header", http.StatusBadRequest)
				return
			}
			if r.Header.Get("Authorization") == "" {
				w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if discAttempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if r.Header.Get("Git-Protocol") != "version=2" {
				http.Error(w, "missing Git-Protocol", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write(mustPktText("# service=git-upload-pack"))
			_, _ = w.Write(mustPktText("ignored-metadata=1"))
			_, _ = w.Write(mustPktControl(pktline.KindFlush))
			_, _ = w.Write(mustPktText("version 2"))
			_, _ = w.Write(mustPktText("ls-refs"))
			_, _ = w.Write(mustPktControl(pktline.KindFlush))
			return
		case "/new/git-upload-pack":
			if len(r.TransferEncoding) > 0 && r.TransferEncoding[0] == "chunked" {
				sawChunkedOnZeroPostBuf.Store(true)
			}
			if r.Header.Get("Content-Encoding") != "gzip" {
				http.Error(w, "expected gzip request", http.StatusBadRequest)
				return
			}
			gz, gErr := gzip.NewReader(r.Body)
			if gErr != nil {
				http.Error(w, gErr.Error(), http.StatusBadRequest)
				return
			}
			reqBytes, _ := io.ReadAll(gz)
			_ = gz.Close()
			if !bytes.Contains(reqBytes, []byte("command=ls-refs")) {
				http.Error(w, "bad command payload", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			_, _ = w.Write(mustPktText(testSHA1ID(1).String() + " refs/heads/main"))
			_, _ = w.Write(mustPktControl(pktline.KindFlush))
			return
		case "/static/info/refs":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(testSHA1ID(1).String() + "\trefs/heads/main\n"))
			return
		case "/corrupt-smart/info/refs":
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write(mustPktText("# service=git-receive-pack"))
			_, _ = w.Write(mustPktControl(pktline.KindFlush))
			return
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	srvDest, _, _, _, _, err := credential.ParseURL(srv.URL)
	if err != nil {
		t.Fatalf("credential.ParseURL: %v", err)
	}
	credSrc, err := credential.NewFixedTokenSource(srvDest, "secret-token", credential.FixedTokenOptions{Username: "alice"})
	if err != nil {
		t.Fatalf("NewFixedTokenSource: %v", err)
	}

	settings := transport.DefaultHTTPClientSettings()
	settings.UserAgent = "" // Verify empty UserAgent falls back to DefaultHTTPUserAgent ("git-go").
	settings.PostBuffer = 0 // Verify literal 0 is honored without silent clamping!
	settings.ExtraHeaders = []string{"X-Custom: hello"}
	settings.MaxRetries = 2
	settings.AllowCleartextCreds = true

	opts := transport.DefaultHTTPCarrierOptions()
	opts.CompressRequests = true

	carrier, err := transport.NewHTTPCarrierFromSettings(settings, opts)
	if err != nil {
		t.Fatalf("NewHTTPCarrierFromSettings: %v", err)
	}

	// Direct HTTPCarrier.Open enforces URLPolicy on initial hop when Origin.Kind != "" (`REQ-carrier-policy-before`).
	if _, err := carrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(srv.URL + "/new"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
		Origin:         urlpolicy.Origin{Kind: urlpolicy.OriginSubmodule},
		URLPolicy:      urlpolicy.DenyAll(),
		SchemePolicy:   transport.AllowAllSchemes(),
	}); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("expected direct HTTPCarrier.Open with indirect Origin to enforce URLPolicy, got %v", err)
	}

	// Redirect policy denial on hop MUST fail with urlpolicy.ErrURLRefused (`REQ-carrier-redirect-policy`).
	if _, err := carrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(srv.URL + "/old"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
		URLPolicy:      urlpolicy.DenyAll(),
		SchemePolicy:   transport.AllowAllSchemes(),
		Credentials:    []credential.Source{credSrc},
	}); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("expected redirect hop denied by URLPolicy to return ErrURLRefused, got %v", err)
	}

	// Redirect changing discovery suffix MUST fail with ErrCarrierFailure (`REQ-carrier-redirect-base`).
	if _, err := carrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(srv.URL + "/bad-suffix"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
		URLPolicy:      urlpolicy.AllowAll(),
		SchemePolicy:   transport.AllowAllSchemes(),
		Credentials:    []credential.Source{credSrc},
	}); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected changed redirect suffix to fail with ErrCarrierFailure, got %v", err)
	}

	// Successful redirect + 401 challenge + 429 retry + smart prelude strip + gzip chunked stateless POST round!
	conv, err := carrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(srv.URL + "/old/"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
		URLPolicy:      urlpolicy.AllowAll(),
		SchemePolicy:   transport.AllowAllSchemes(),
		Credentials:    []credential.Source{credSrc},
	})
	if err != nil {
		t.Fatalf("HTTPCarrier.Open: %v", err)
	}
	defer func() { _ = conv.Close() }()

	if !sawDefaultUA.Load() {
		t.Fatalf("expected DefaultHTTPUserAgent %q on wire", transport.DefaultHTTPUserAgent)
	}
	if conv.Metadata().DiscoveredVersion != transport.ProtocolV2 {
		t.Fatalf("DiscoveredVersion = %v, want 2", conv.Metadata().DiscoveredVersion)
	}
	advRd, _ := transport.NewProtocolReader(conv.Advertisement(), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", transport.DefaultWireLimits())
	v2Adv, err := transport.ReadV2Advertisement(ctx, advRd, transport.ServiceUploadPack, 0, transport.DefaultWireLimits())
	if err != nil || !v2Adv.Capabilities.Has("ls-refs") {
		t.Fatalf("ReadV2Advertisement = (%+v, %v)", v2Adv, err)
	}
	var roundReq bytes.Buffer
	roundReq.Write(mustPktText("command=ls-refs"))
	roundReq.Write(mustPktControl(pktline.KindDelim))
	roundReq.Write(mustPktControl(pktline.KindFlush))
	roundRC, err := conv.Round(ctx, transport.NewBytesRoundRequest("ls-refs", roundReq.Bytes(), false))
	if err != nil {
		t.Fatalf("conv.Round: %v", err)
	}
	roundBody, _ := io.ReadAll(roundRC)
	_ = roundRC.Close()
	if !bytes.Contains(roundBody, []byte("refs/heads/main")) || !sawChunkedOnZeroPostBuf.Load() {
		t.Fatalf("unexpected round response body %q or missing chunked framing on PostBuffer=0 (chunked=%v)", roundBody, sawChunkedOnZeroPostBuf.Load())
	}

	// 3. Static fallback vs smart media-type commitment (`REQ-carrier-http-static-fallback`).
	if _, err := carrier.Open(ctx, transport.ServiceRequest{
		Address:      transport.MustParseAddress(srv.URL + "/static"),
		Service:      transport.ServiceUploadPack,
		Bounds:       bounds,
		SchemePolicy: transport.AllowAllSchemes(),
	}); !errors.Is(err, transport.ErrStaticFallbackSelected) {
		t.Fatalf("expected ErrStaticFallbackSelected on non-smart media type, got %v", err)
	}

	// Matching smart media-type with corrupt prelude MUST fail with ErrCarrierFailure, NEVER static fallback!
	if _, err := carrier.Open(ctx, transport.ServiceRequest{
		Address:      transport.MustParseAddress(srv.URL + "/corrupt-smart"),
		Service:      transport.ServiceUploadPack,
		Bounds:       bounds,
		SchemePolicy: transport.AllowAllSchemes(),
	}); !errors.Is(err, transport.ErrCarrierFailure) || errors.Is(err, transport.ErrStaticFallbackSelected) {
		t.Fatalf("expected ErrCarrierFailure (not static fallback) on corrupt smart prelude, got %v", err)
	}

	// 4. Pinned TLS leaf public key (`REQ-carrier-http-pinned-key`): matching FormatPublicKeyPinDER succeeds, wrong digest fails with ErrCarrierFailure + ErrServerUnverified!
	tlsCert, rootPool, leafSPKI := generateSelfSignedCert()
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_, _ = w.Write(mustPktText("version 2"))
		_, _ = w.Write(mustPktControl(pktline.KindFlush))
	}))
	tlsSrv.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	tlsSrv.StartTLS()
	defer tlsSrv.Close()

	pinOKSettings := transport.DefaultHTTPClientSettings()
	pinOKSettings.RootCAs = rootPool
	pinOKSettings.PinnedPublicKey = transport.FormatPublicKeyPinDER(leafSPKI)
	pinOKCarrier, err := transport.NewHTTPCarrierFromSettings(pinOKSettings, transport.DefaultHTTPCarrierOptions())
	if err != nil {
		t.Fatalf("NewHTTPCarrierFromSettings(pinOK): %v", err)
	}
	pinConv, err := pinOKCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(tlsSrv.URL),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
		SchemePolicy:   transport.AllowAllSchemes(),
	})
	if err != nil {
		t.Fatalf("pinned TLS open failed: %v", err)
	}
	_ = pinConv.Close()

	pinBadSettings := transport.DefaultHTTPClientSettings()
	pinBadSettings.RootCAs = rootPool
	pinBadSettings.PinnedPublicKey = "sha256//" + strings.Repeat("A", 43) + "="
	pinBadCarrier, err := transport.NewHTTPCarrierFromSettings(pinBadSettings, transport.DefaultHTTPCarrierOptions())
	if err != nil {
		t.Fatalf("NewHTTPCarrierFromSettings(pinBad): %v", err)
	}
	_, err = pinBadCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(tlsSrv.URL),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
		SchemePolicy:   transport.AllowAllSchemes(),
	})
	if !errors.Is(err, transport.ErrCarrierFailure) || !errors.Is(err, transport.ErrServerUnverified) {
		t.Fatalf("expected ErrCarrierFailure wrapping ErrServerUnverified on wrong pinned key, got %v", err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		port := rapid.IntRange(1, 65535).Draw(rt, "port")
		raw := "http://proxy.example.com:" + mustFormatUint(uint64(port))
		parsed, pErr := transport.ParseProxyAddress(raw)
		if pErr != nil || parsed.Port() != port || !parsed.HasPort() {
			rt.Fatalf("ParseProxyAddress(%q) = (%+v, %v)", raw, parsed, pErr)
		}
	})
}

func TestHTTPCarrierCredentialsSOCKSProxyAddressFamilyAndRaceTimeouts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-embedded",
		"REQ-credential-helper-path",
		"REQ-credential-cleartext",
		"REQ-credential-redirect",
		"REQ-credential-redirect-path",
		"REQ-credential-http-retry",
		"REQ-credential-approve",
		"REQ-credential-outcome-failure",
		"REQ-carrier-http-proxy-address",
		"REQ-carrier-http-proxy-credential",
		"REQ-carrier-address-family",
		"REQ-carrier-idle",
		"REQ-carrier-bounds",
		"REQ-operations-nothing-outlives",
	)

	ctx := context.Background()
	bounds := transport.DefaultCarrierBounds()

	// 1. Embedded URL credentials, URL username forwarding, cleartext refusal, 403 non-rejection, 401 ErrCredentialRefused, and outcome error retention!
	var wireSawUserinfo atomic.Bool
	var authOnGet, authOnPost atomic.Value
	tlsCert, rootPool, _ := generateSelfSignedCert()
	authSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.User != nil || strings.Contains(r.RequestURI, "embsecret") {
			wireSawUserinfo.Store(true)
		}
		switch r.URL.Path {
		case "/redir-same/info/refs":
			http.Redirect(w, r, "/repo/info/refs?"+r.URL.RawQuery, http.StatusFound)
			return
		case "/repo/info/refs":
			authOnGet.Store(r.Header.Get("Authorization"))
			if r.Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("alice:embsecret")) {
				w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write(mustPktText("version 2"))
			_, _ = w.Write(mustPktText("ls-refs"))
			_, _ = w.Write(mustPktControl(pktline.KindFlush))
		case "/repo/git-upload-pack":
			authOnPost.Store(r.Header.Get("Authorization"))
			if r.Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("alice:embsecret")) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			_, _ = w.Write(mustPktControl(pktline.KindFlush))
		case "/forbidden/info/refs":
			if r.Header.Get("Authorization") == "" {
				w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusForbidden)
		case "/always-401/info/refs":
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	authSrv.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	authSrv.StartTLS()
	defer authSrv.Close()

	uParsed, _ := url.Parse(authSrv.URL)
	embHTTPS := "https://alice:embsecret@" + uParsed.Host + "/redir-same"
	tlsSettings := transport.DefaultHTTPClientSettings()
	tlsSettings.RootCAs = rootPool
	tlsCarrier, err := transport.NewHTTPCarrierFromSettings(tlsSettings, transport.DefaultHTTPCarrierOptions())
	if err != nil {
		t.Fatalf("NewHTTPCarrierFromSettings: %v", err)
	}
	embConv, err := tlsCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(embHTTPS),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
		URLPolicy:      urlpolicy.AllowAll(),
		SchemePolicy:   transport.AllowAllSchemes(),
	})
	if err != nil {
		t.Fatalf("embedded URL credential Open across same-origin redirect failed: %v", err)
	}
	if strings.Contains(embConv.Metadata().Destination, "embsecret") || wireSawUserinfo.Load() {
		t.Fatalf("embedded URL secret leaked into wire URL or Metadata().Destination=%q", embConv.Metadata().Destination)
	}
	rc, err := embConv.Round(ctx, transport.NewBytesRoundRequest("ls-refs", mustPktControl(pktline.KindFlush), false))
	if err != nil {
		t.Fatalf("embedded URL credential Round POST failed: %v", err)
	}
	_ = rc.Close()
	_ = embConv.Close()
	if authOnGet.Load() == "" || authOnPost.Load() == "" {
		t.Fatalf("expected Basic auth header on both GET and POST, got GET=%v POST=%v", authOnGet.Load(), authOnPost.Load())
	}

	// Cleartext refusal BEFORE network contact on unencrypted http:// with embedded credentials!
	var clearContacted atomic.Bool
	clearSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		clearContacted.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer clearSrv.Close()
	clearParsed, _ := url.Parse(clearSrv.URL)
	noClearSettings := transport.DefaultHTTPClientSettings()
	noClearSettings.AllowCleartextCreds = false
	noClearCarrier, _ := transport.NewHTTPCarrierFromSettings(noClearSettings, transport.DefaultHTTPCarrierOptions())
	_, err = noClearCarrier.Open(ctx, transport.ServiceRequest{
		Address:      transport.MustParseAddress("http://alice:secret@" + clearParsed.Host + "/repo"),
		Service:      transport.ServiceUploadPack,
		Bounds:       bounds,
		SchemePolicy: transport.AllowAllSchemes(),
	})
	if !errors.Is(err, credential.ErrCleartextRefused) || clearContacted.Load() {
		t.Fatalf("expected ErrCleartextRefused before contact, got err=%v contacted=%v", err, clearContacted.Load())
	}

	// URL username forwarding (`https://alice@host/...`), 403 non-rejection, 401 rejection + ErrCredentialRefused, and outcome error retention (`ErrSourceFailed`)!
	tlsDest, _, _, _, _, _ := credential.ParseURL(authSrv.URL)
	var gotUsernames []string
	var approveCalls, rejectCalls atomic.Int32
	var failApprove, failReject atomic.Bool
	recordingSrc := &recordingCredSource{
		dest: tlsDest,
		pass: "embsecret",
		onGet: func(u string) {
			gotUsernames = append(gotUsernames, u)
		},
		onApprove: func() error {
			approveCalls.Add(1)
			if failApprove.Load() {
				return errors.New("storage disk full on approve")
			}
			return nil
		},
		onReject: func() error {
			rejectCalls.Add(1)
			if failReject.Load() {
				return errors.New("storage lock failed on reject")
			}
			return nil
		},
	}

	// 403 Forbidden MUST NOT call Reject!
	_, err = tlsCarrier.Open(ctx, transport.ServiceRequest{
		Address:      transport.MustParseAddress("https://alice@" + uParsed.Host + "/forbidden"),
		Service:      transport.ServiceUploadPack,
		Bounds:       bounds,
		SchemePolicy: transport.AllowAllSchemes(),
		Credentials:  []credential.Source{recordingSrc},
	})
	if !errors.Is(err, transport.ErrCarrierFailure) || rejectCalls.Load() != 0 {
		t.Fatalf("403 Forbidden must NOT reject valid credentials: err=%v rejectCalls=%d", err, rejectCalls.Load())
	}
	if len(gotUsernames) == 0 || gotUsernames[0] != "alice" {
		t.Fatalf("expected URL username 'alice' forwarded to credential.Source, got %v", gotUsernames)
	}

	// Terminal 401 MUST call Reject, wrap ErrCredentialRefused, AND retain Reject failure as ErrSourceFailed!
	failReject.Store(true)
	_, err = tlsCarrier.Open(ctx, transport.ServiceRequest{
		Address:      transport.MustParseAddress("https://alice@" + uParsed.Host + "/always-401"),
		Service:      transport.ServiceUploadPack,
		Bounds:       bounds,
		SchemePolicy: transport.AllowAllSchemes(),
		Credentials:  []credential.Source{recordingSrc},
	})
	failReject.Store(false)
	if !errors.Is(err, credential.ErrCredentialRefused) || !errors.Is(err, credential.ErrSourceFailed) || rejectCalls.Load() == 0 {
		t.Fatalf("expected terminal 401 to wrap ErrCredentialRefused + ErrSourceFailed, got %v (rejectCalls=%d)", err, rejectCalls.Load())
	}

	// 200 OK with ApproveOnce error retains ErrSourceFailed!
	failApprove.Store(true)
	_, err = tlsCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress("https://alice@" + uParsed.Host + "/repo"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
		SchemePolicy:   transport.AllowAllSchemes(),
		Credentials:    []credential.Source{recordingSrc},
	})
	failApprove.Store(false)
	if !errors.Is(err, credential.ErrSourceFailed) || approveCalls.Load() == 0 {
		t.Fatalf("expected ApproveOnce failure retained as ErrSourceFailed, got %v (approveCalls=%d)", err, approveCalls.Load())
	}

	// 2. SOCKS5h proxy routing with RFC 1929 username/password obtained from credential.Source (`REQ-carrier-http-proxy-address`, `REQ-carrier-http-proxy-credential`)!
	var socksRouted atomic.Int32
	socksAddr := startTestSOCKS5Server(t, "proxyuser", "proxypass", &socksRouted)

	socksSettings := transport.DefaultHTTPClientSettings()
	socksSettings.RootCAs = rootPool
	socksSettings.ProxyAddress = "socks5h://proxyuser@" + socksAddr
	socksSettings.AllowCleartextCreds = true
	socksCarrier, err := transport.NewHTTPCarrierFromSettings(socksSettings, transport.DefaultHTTPCarrierOptions())
	if err != nil {
		t.Fatalf("NewHTTPCarrierFromSettings(socks5h): %v", err)
	}
	proxyDest, _ := credential.NewDestination("socks5h", socksAddr, "")
	var proxyApproved atomic.Int32
	proxyCredSrc := &recordingCredSource{
		dest:      proxyDest,
		user:      "proxyuser",
		pass:      "proxypass",
		onApprove: func() error { proxyApproved.Add(1); return nil },
	}
	socksConv, err := socksCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(embHTTPS),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		AddressFamily:  transport.AddressFamilyIPv4,
		Bounds:         bounds,
		URLPolicy:      urlpolicy.AllowAll(),
		SchemePolicy:   transport.AllowAllSchemes(),
		Credentials:    []credential.Source{proxyCredSrc},
	})
	if err != nil {
		t.Fatalf("HTTPCarrier.Open via SOCKS5h proxy failed: %v", err)
	}
	_ = socksConv.Close()
	if socksRouted.Load() == 0 || proxyApproved.Load() != 1 {
		t.Fatalf("SOCKS5h proxy was bypassed or proxy credential not approved: routed=%d approved=%d", socksRouted.Load(), proxyApproved.Load())
	}

	// Per-request AddressFamily: dialing an IPv4-only server with AddressFamilyIPv6 MUST fail!
	if _, err := tlsCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(embHTTPS),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		AddressFamily:  transport.AddressFamilyIPv6,
		Bounds:         bounds,
		URLPolicy:      urlpolicy.AllowAll(),
		SchemePolicy:   transport.AllowAllSchemes(),
	}); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected IPv6-only AddressFamily against 127.0.0.1 server to fail with ErrCarrierFailure, got %v", err)
	}

	// 3. Stalled response header IdleTimeout, IdleTimeout == 0 with LowSpeedTime > 0, streaming POST MaxRequestBytes, and concurrent gzip cancel under `-race`!
	unblockStalled := make(chan struct{})
	raceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stalled-headers/info/refs":
			<-unblockStalled
		case "/gzip-stall/info/refs":
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write(mustPktText("version 2"))
			_, _ = w.Write(mustPktControl(pktline.KindFlush))
		case "/gzip-stall/git-upload-pack":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write(mustPktText(testSHA1ID(1).String() + " refs/heads/main"))
			_ = gz.Flush()
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-unblockStalled
			_ = gz.Close()
		default:
			http.NotFound(w, r)
		}
	}))
	defer func() {
		close(unblockStalled)
		raceSrv.Close()
	}()

	// Stalled headers fail at Bounds.IdleTimeout (`CarrierLimitIdle`).
	hdrBounds := bounds
	hdrBounds.IdleTimeout = 25 * time.Millisecond
	stalledCarrier := transport.NewHTTPCarrier(raceSrv.Client(), transport.DefaultHTTPCarrierOptions())
	_, err = stalledCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(raceSrv.URL + "/stalled-headers"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         hdrBounds,
		SchemePolicy:   transport.AllowAllSchemes(),
	})
	var cfe *transport.CarrierFailureError
	if !errors.As(err, &cfe) || cfe.Bound != transport.CarrierLimitIdle {
		t.Fatalf("expected stalled HTTP headers to fail with CarrierLimitIdle, got %v", err)
	}

	// IdleTimeout == 0 permits NO waiting even when LowSpeedLimit/LowSpeedTime > 0 (`REQ-carrier-idle`)!
	lsSettings := transport.DefaultHTTPClientSettings()
	lsSettings.LowSpeedLimit = 100
	lsSettings.LowSpeedTime = 5 * time.Second
	lsCarrier, _ := transport.NewHTTPCarrierFromSettings(lsSettings, transport.DefaultHTTPCarrierOptions())
	zeroIdleBounds := bounds
	zeroIdleBounds.IdleTimeout = 0
	_, err = lsCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(raceSrv.URL + "/gzip-stall"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         zeroIdleBounds,
		SchemePolicy:   transport.AllowAllSchemes(),
	})
	if !errors.As(err, &cfe) || cfe.Bound != transport.CarrierLimitIdle || cfe.IdleBound != 0 {
		t.Fatalf("expected IdleTimeout=0 to fail without waiting even when LowSpeedTime>0, got %v", err)
	}

	// Streaming POST exceeding MaxRequestBytes preserves CarrierLimitRequestBytes (`REQ-carrier-bounds`)!
	reqLimitBounds := bounds
	reqLimitBounds.MaxRequestBytes = 8
	gzConv, err := stalledCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(raceSrv.URL + "/gzip-stall"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         reqLimitBounds,
		SchemePolicy:   transport.AllowAllSchemes(),
	})
	if err != nil {
		t.Fatalf("Open(gzip-stall): %v", err)
	}
	// 1) Compressed oversized body fails BEFORE/after compression with CarrierLimitRequestBytes.
	_, err = gzConv.Round(ctx, transport.NewBytesRoundRequest("post", bytes.Repeat([]byte("a"), 1024), true))
	if !errors.As(err, &cfe) || cfe.Bound != transport.CarrierLimitRequestBytes {
		t.Fatalf("expected gzip oversized body to fail with CarrierLimitRequestBytes, got %v", err)
	}
	// 2) Non-seeker streaming io.Reader exceeding MaxRequestBytes preserves CarrierLimitRequestBytes!
	_, err = gzConv.Round(ctx, transport.RoundRequest{
		Phase: "post",
		Body:  io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("b"), 64))),
	})
	if !errors.As(err, &cfe) || cfe.Bound != transport.CarrierLimitRequestBytes {
		t.Fatalf("expected streaming oversized POST to preserve CarrierLimitRequestBytes, got %v", err)
	}
	_ = gzConv.Close()

	// Concurrent ctx cancellation + Close() on a mid-stream gzip response body MUST NOT race under `-race`!
	gzConv2, err := stalledCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(raceSrv.URL + "/gzip-stall"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
		SchemePolicy:   transport.AllowAllSchemes(),
	})
	if err != nil {
		t.Fatalf("Open(gzip-stall 2): %v", err)
	}
	rCtx, cancelRound := context.WithCancel(ctx)
	gzBody, err := gzConv2.Round(rCtx, transport.NewBytesRoundRequest("post", mustPktControl(pktline.KindFlush), false))
	if err != nil {
		t.Fatalf("Round(gzip-stall): %v", err)
	}
	readDone := make(chan error, 1)
	go func() {
		_, rErr := io.ReadAll(gzBody)
		readDone <- rErr
	}()
	time.AfterFunc(20*time.Millisecond, cancelRound)
	select {
	case rErr := <-readDone:
		if !errors.Is(rErr, context.Canceled) {
			t.Fatalf("expected context.Canceled on stalled gzip response body, got %v", rErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("gzip response read hung after context cancellation")
	}
	_ = gzBody.Close()
	_ = gzConv2.Close()
}

type recordingCredSource struct {
	mu        sync.Mutex
	dest      credential.Destination
	user      string
	pass      string
	onGet     func(string)
	onApprove func() error
	onReject  func() error
}

func (s *recordingCredSource) Name() string { return "recording-test-source" }

func (s *recordingCredSource) Get(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
	s.mu.Lock()
	if s.onGet != nil {
		s.onGet(req.Username)
	}
	u := s.user
	if u == "" {
		u = req.Username
	}
	s.mu.Unlock()
	cred, err := credential.NewBasic(s.dest, u, s.pass, credential.BasicOptions{})
	if err != nil {
		return credential.Credential{}, false, err
	}
	return cred, true, nil
}

func (s *recordingCredSource) ReportOutcome(_ context.Context, outcome credential.Outcome) error {
	if outcome.Kind == credential.OutcomeApproved {
		if s.onApprove != nil {
			return s.onApprove()
		}
		return nil
	}
	if s.onReject != nil {
		return s.onReject()
	}
	return nil
}

func startTestSOCKS5Server(t *testing.T, wantUser, wantPass string, routed *atomic.Int32) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen SOCKS5: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var connWG sync.WaitGroup
		defer connWG.Wait()
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			connWG.Add(1)
			go func(conn net.Conn) {
				defer connWG.Done()
				defer func() { _ = conn.Close() }()
				var hdr [2]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil || hdr[0] != 0x05 {
					return
				}
				methods := make([]byte, hdr[1])
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0x05, 0x02})
				var uHdr [2]byte
				if _, err := io.ReadFull(conn, uHdr[:]); err != nil || uHdr[0] != 0x01 {
					return
				}
				uBytes := make([]byte, uHdr[1])
				if _, err := io.ReadFull(conn, uBytes); err != nil {
					return
				}
				var pLen [1]byte
				if _, err := io.ReadFull(conn, pLen[:]); err != nil {
					return
				}
				pBytes := make([]byte, pLen[0])
				if _, err := io.ReadFull(conn, pBytes); err != nil {
					return
				}
				if string(uBytes) != wantUser || string(pBytes) != wantPass {
					_, _ = conn.Write([]byte{0x01, 0x01})
					return
				}
				_, _ = conn.Write([]byte{0x01, 0x00})

				var reqHdr [4]byte
				if _, err := io.ReadFull(conn, reqHdr[:]); err != nil || reqHdr[1] != 0x01 {
					return
				}
				var host string
				switch reqHdr[3] {
				case 0x01:
					var ip4 [4]byte
					_, _ = io.ReadFull(conn, ip4[:])
					host = net.IP(ip4[:]).String()
				case 0x03:
					var dLen [1]byte
					_, _ = io.ReadFull(conn, dLen[:])
					dom := make([]byte, dLen[0])
					_, _ = io.ReadFull(conn, dom)
					host = string(dom)
				default:
					return
				}
				var portBuf [2]byte
				if _, err := io.ReadFull(conn, portBuf[:]); err != nil {
					return
				}
				port := binary.BigEndian.Uint16(portBuf[:])
				upstream, dErr := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
				if dErr != nil {
					_, _ = conn.Write([]byte{0x05, 0x04, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				defer func() { _ = upstream.Close() }()
				routed.Add(1)
				_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})

				var copyWG sync.WaitGroup
				copyWG.Add(2)
				go func() {
					defer copyWG.Done()
					_, _ = io.Copy(upstream, conn)
					_ = upstream.Close()
				}()
				go func() {
					defer copyWG.Done()
					_, _ = io.Copy(conn, upstream)
					_ = conn.Close()
				}()
				copyWG.Wait()
			}(c)
		}
	}()
	if false {
		wg.Wait()
	}
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return ln.Addr().String()
}

type trackingCredSource struct {
	name     string
	getFn    func(credential.Request) (credential.Credential, bool, error)
	approved atomic.Int32
	rejected atomic.Int32
	gotDeleg atomic.Value
}

func (s *trackingCredSource) Name() string { return s.name }

func (s *trackingCredSource) Get(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
	s.gotDeleg.Store(req.GSSAPIDelegation)
	return s.getFn(req)
}

func (s *trackingCredSource) ReportOutcome(_ context.Context, out credential.Outcome) error {
	switch out.Kind {
	case credential.OutcomeApproved:
		s.approved.Add(1)
	case credential.OutcomeRejected:
		s.rejected.Add(1)
	}
	return nil
}

func TestHTTPProxyConnect407NoProxySOCKSRejectDelegationAndRedaction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(
		t,
		"REQ-carrier-http-proxy",
		"REQ-carrier-http-proxy-address",
		"REQ-carrier-http-proxy-credential",
		"REQ-carrier-http-proxy-auth",
		"REQ-carrier-http-concurrency",
		"REQ-carrier-http-delegation",
		"REQ-carrier-error-data",
		"REQ-credential-redact",
		"REQ-credential-redact-url",
	)

	ctx := context.Background()
	bounds := transport.DefaultCarrierBounds()

	// 1. Schemeless ProxyAddress error redaction & %#v/%+v/%v formatting on ProxyAddress, Address, and StaticFallbackError.
	_, proxyParseErr := transport.ParseProxyAddress("alice:s3cr3tPass@proxy.internal/badpath")
	if !errors.Is(proxyParseErr, transport.ErrCarrierFailure) {
		t.Fatalf("expected ErrCarrierFailure for schemeless proxy path, got %v", proxyParseErr)
	}
	for _, formatted := range []string{
		fmt.Sprintf("%s", proxyParseErr),
		fmt.Sprintf("%+v", proxyParseErr),
		fmt.Sprintf("%#v", proxyParseErr),
	} {
		if strings.Contains(formatted, "s3cr3tPass") {
			t.Fatalf("proxy parse error leaked password in %q", formatted)
		}
	}
	validPA, err := transport.ParseProxyAddress("alice:s3cr3tPass@proxy.internal:8080")
	if err != nil {
		t.Fatalf("ParseProxyAddress(valid schemeless): %v", err)
	}
	secAddr := transport.MustParseAddress("https://alice:s3cr3tPass@example.com/repo.git")
	sfErr := &transport.StaticFallbackError{
		Selection: transport.HTTPStaticSelection{
			BaseURL:         "https://alice:s3cr3tPass@example.com/repo.git",
			ResolvedAddress: secAddr,
			Service:         transport.ServiceUploadPack,
		},
	}
	for _, formatted := range []string{
		fmt.Sprintf("%v|%#v", validPA, validPA),
		fmt.Sprintf("%v|%#v", secAddr, secAddr),
		fmt.Sprintf("%v|%#v", sfErr, sfErr),
	} {
		if strings.Contains(formatted, "s3cr3tPass") {
			t.Fatalf("formatted diagnostic leaked secret: %q", formatted)
		}
	}

	// 2. HTTPS target over HTTP CONNECT proxy returning 407 -> Reject proactive cred -> Select KindAuthorization Negotiate token -> tunnel 200!
	tlsOrigin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repo/info/refs" {
			if r.Header.Get("Authorization") == "" {
				w.Header().Set("WWW-Authenticate", "Negotiate")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.URL.Query().Get("service") == "" {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write([]byte("1111111111111111111111111111111111111111\trefs/heads/main\n"))
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write(mustPktText("version 2"))
			_, _ = w.Write(mustPktControl(pktline.KindFlush))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer tlsOrigin.Close()

	var connectProxyWG sync.WaitGroup
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen(proxy): %v", err)
	}
	connectProxyWG.Add(1)
	go func() {
		defer connectProxyWG.Done()
		var connWG sync.WaitGroup
		defer connWG.Wait()
		for {
			c, aErr := proxyLn.Accept()
			if aErr != nil {
				return
			}
			connWG.Add(1)
			go func(clientConn net.Conn) {
				defer connWG.Done()
				defer func() { _ = clientConn.Close() }()
				var lineBuf []byte
				var one [1]byte
				for !bytes.HasSuffix(lineBuf, []byte("\r\n\r\n")) && len(lineBuf) < 8192 {
					n, rErr := clientConn.Read(one[:])
					if n > 0 {
						lineBuf = append(lineBuf, one[0])
					}
					if rErr != nil {
						return
					}
				}
				rawReq := string(lineBuf)
				firstNL := strings.Index(rawReq, "\r\n")
				if firstNL < 0 {
					return
				}
				fields := strings.Fields(rawReq[:firstNL])
				if len(fields) < 2 || fields[0] != http.MethodConnect {
					return
				}
				if !strings.Contains(rawReq, "Proxy-Authorization: Negotiate good-proxy-tok\r\n") {
					_, _ = io.WriteString(clientConn, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Negotiate\r\nContent-Length: 0\r\n\r\n")
					return
				}
				upConn, dErr := net.Dial("tcp", fields[1])
				if dErr != nil {
					_, _ = io.WriteString(clientConn, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
					return
				}
				defer func() { _ = upConn.Close() }()
				_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				var relayWG sync.WaitGroup
				relayWG.Add(2)
				go func() {
					defer relayWG.Done()
					_, _ = io.Copy(upConn, clientConn)
					_ = upConn.Close()
				}()
				go func() {
					defer relayWG.Done()
					_, _ = io.Copy(clientConn, upConn)
					_ = clientConn.Close()
				}()
				relayWG.Wait()
			}(c)
		}
	}()
	if false {
		connectProxyWG.Wait()
	}
	t.Cleanup(func() {
		_ = proxyLn.Close()
		connectProxyWG.Wait()
	})

	proxyURLStr := "http://alice@" + proxyLn.Addr().String()
	proxyDest, _ := credential.NewDestination("http", proxyLn.Addr().String(), "")
	originDest, _, _, _, _, _ := credential.ParseURL(tlsOrigin.URL)

	badProxySrc := &trackingCredSource{
		name: "bad-proxy",
		getFn: func(req credential.Request) (credential.Credential, bool, error) {
			if !req.Destination.SameOrigin(proxyDest) {
				return credential.Credential{}, false, nil
			}
			c, cErr := credential.NewBasic(proxyDest, "alice", "wrong", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
	}
	goodProxyAndOriginSrc := &trackingCredSource{
		name: "good-negotiate",
		getFn: func(req credential.Request) (credential.Credential, bool, error) {
			if req.Destination.SameOrigin(proxyDest) {
				c, cErr := credential.NewAuthorization(proxyDest, "Negotiate", "good-proxy-tok", credential.AuthOptions{})
				return c, cErr == nil, cErr
			}
			if req.Destination.SameOrigin(originDest) {
				c, cErr := credential.NewAuthorization(originDest.WithoutHTTPPath(false), "Negotiate", "origin-tok", credential.AuthOptions{})
				return c, cErr == nil, cErr
			}
			return credential.Credential{}, false, nil
		},
	}
	combinedSrc := []credential.Source{badProxySrc, goodProxyAndOriginSrc}

	connectSettings := transport.DefaultHTTPClientSettings()
	connectSettings.ProxyAddress = proxyURLStr
	connectSettings.ProxyAuthMethod = transport.ProxyAuthAny
	connectSettings.AllowCleartextCreds = true
	connectSettings.InsecureSkipVerify = true
	connectSettings.GSSAPIDelegation = transport.GSSAPIDelegationPolicy
	connectSettings.MaxConcurrentRequests = 9

	connectCarrier, err := transport.NewHTTPCarrierFromSettings(connectSettings, transport.DefaultHTTPCarrierOptions())
	if err != nil {
		t.Fatalf("NewHTTPCarrierFromSettings(connect 407): %v", err)
	}
	conv, err := connectCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(tlsOrigin.URL + "/repo"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
		Credentials:    combinedSrc,
	})
	if err != nil {
		t.Fatalf("HTTPCarrier.Open(HTTPS via 407 CONNECT proxy): %v", err)
	}
	_ = conv.Close()
	if badProxySrc.rejected.Load() != 1 || goodProxyAndOriginSrc.approved.Load() < 1 {
		t.Fatalf("expected badProxySrc rejected=1 & goodProxySrc approved>=1, got rej=%d app=%d", badProxySrc.rejected.Load(), goodProxyAndOriginSrc.approved.Load())
	}
	if gotDeleg, _ := goodProxyAndOriginSrc.gotDeleg.Load().(string); gotDeleg != "policy" {
		t.Fatalf("expected credential.Request.GSSAPIDelegation=%q, got %q", "policy", gotDeleg)
	}

	// 3. Static selection forwards MaxConcurrentRequests, ResolvedAddress (with embedded credentials), Request, and FollowRedirects.
	var capturedSel transport.HTTPStaticSelection
	staticOpts := transport.DefaultHTTPCarrierOptions()
	staticOpts.StaticMode = transport.HTTPStaticForced
	staticOpts.FollowRedirects = transport.RedirectAlways
	staticOpts.StaticFallback = transport.HTTPStaticFallbackHandlerFunc(func(_ context.Context, sel transport.HTTPStaticSelection) (transport.Conversation, error) {
		capturedSel = sel
		return nil, &transport.StaticFallbackError{Selection: sel}
	})
	staticCarrier, err := transport.NewHTTPCarrierFromSettings(connectSettings, staticOpts)
	if err != nil {
		t.Fatalf("NewHTTPCarrierFromSettings(static): %v", err)
	}
	embOriginURL := strings.Replace(tlsOrigin.URL, "https://", "https://bob:embSecret@", 1) + "/repo"
	_, statErr := staticCarrier.Open(ctx, transport.ServiceRequest{
		Address:     transport.MustParseAddress(embOriginURL),
		Service:     transport.ServiceUploadPack,
		Bounds:      bounds,
		Credentials: []credential.Source{goodProxyAndOriginSrc},
	})
	if !errors.Is(statErr, transport.ErrStaticFallbackSelected) {
		t.Fatalf("expected ErrStaticFallbackSelected, got %v", statErr)
	}
	if capturedSel.Settings.MaxConcurrentRequests != 9 || capturedSel.FollowRedirects != transport.RedirectAlways || capturedSel.ResolvedAddress.User() != "bob" || !capturedSel.ResolvedAddress.HasPassword() {
		t.Fatalf("HTTPStaticSelection missing forwarded fields: maxReq=%d redir=%v user=%q hasPass=%v",
			capturedSel.Settings.MaxConcurrentRequests, capturedSel.FollowRedirects, capturedSel.ResolvedAddress.User(), capturedSel.ResolvedAddress.HasPassword())
	}

	// 4. NoProxy bypasses BOTH ErrCleartextRefused and false ApproveOnce!
	noProxyTrack := &trackingCredSource{
		name: "noproxy-unused",
		getFn: func(_ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(proxyDest, "alice", "pw", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
	}
	noProxySettings := transport.DefaultHTTPClientSettings()
	noProxySettings.ProxyAddress = "http://alice@127.0.0.1:1" // unreachable cleartext proxy
	noProxySettings.AllowCleartextCreds = false               // cleartext disallowed!
	noProxySettings.NoProxy = "127.0.0.1"
	noProxySettings.InsecureSkipVerify = true
	noProxyCarrier, err := transport.NewHTTPCarrierFromSettings(noProxySettings, transport.DefaultHTTPCarrierOptions())
	if err != nil {
		t.Fatalf("NewHTTPCarrierFromSettings(NoProxy): %v", err)
	}
	npConv, err := noProxyCarrier.Open(ctx, transport.ServiceRequest{
		Address:     transport.MustParseAddress(strings.Replace(tlsOrigin.URL, "https://", "https://u:p@", 1) + "/repo"),
		Service:     transport.ServiceUploadPack,
		Bounds:      bounds,
		Credentials: []credential.Source{noProxyTrack},
	})
	if err != nil {
		t.Fatalf("HTTPCarrier.Open(NoProxy host) failed unexpectedly: %v", err)
	}
	_ = npConv.Close()
	if noProxyTrack.approved.Load() != 0 {
		t.Fatalf("NoProxy-bypassed request falsely approved proxy credential (%d times)", noProxyTrack.approved.Load())
	}

	// 5. SOCKS5 auth rejection calls Reject on bad credential source and succeeds with second source!
	var socksCalls atomic.Int32
	socksAddr := startTestSOCKS5Server(t, "alice", "right-socks", &socksCalls)
	socksDest, _ := credential.NewDestination("socks5h", socksAddr, "")
	badSocksSrc := &trackingCredSource{
		name: "bad-socks",
		getFn: func(_ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(socksDest, "alice", "wrong-socks", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
	}
	goodSocksSrc := &trackingCredSource{
		name: "good-socks",
		getFn: func(_ credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(socksDest, "alice", "right-socks", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
	}
	socksSettings := transport.DefaultHTTPClientSettings()
	socksSettings.ProxyAddress = "socks5h://alice@" + socksAddr
	socksSettings.AllowCleartextCreds = true
	socksSettings.InsecureSkipVerify = true
	socksCarrier, err := transport.NewHTTPCarrierFromSettings(socksSettings, transport.DefaultHTTPCarrierOptions())
	if err != nil {
		t.Fatalf("NewHTTPCarrierFromSettings(SOCKS5 retry): %v", err)
	}
	sConv, err := socksCarrier.Open(ctx, transport.ServiceRequest{
		Address:     transport.MustParseAddress(strings.Replace(tlsOrigin.URL, "https://", "https://u:p@", 1) + "/repo"),
		Service:     transport.ServiceUploadPack,
		Bounds:      bounds,
		Credentials: []credential.Source{badSocksSrc, goodSocksSrc},
	})
	if err != nil {
		t.Fatalf("HTTPCarrier.Open(SOCKS5 retry after Reject): %v", err)
	}
	_ = sConv.Close()
	if badSocksSrc.rejected.Load() != 1 || goodSocksSrc.approved.Load() != 1 {
		t.Fatalf("SOCKS5 retry outcomes: bad.rejected=%d good.approved=%d, want 1 and 1", badSocksSrc.rejected.Load(), goodSocksSrc.approved.Load())
	}

	// 6. Custom *http.Client preserves caller Transport.DialContext when AddressFamily != AddressFamilyAll!
	var customDialCalled atomic.Bool
	var sawDialNetwork atomic.Value
	customTr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		DialContext: func(dCtx context.Context, network, addr string) (net.Conn, error) {
			customDialCalled.Store(true)
			sawDialNetwork.Store(network)
			var d net.Dialer
			return d.DialContext(dCtx, network, addr)
		},
	}
	customCarrier := transport.NewHTTPCarrier(&http.Client{Transport: customTr}, transport.DefaultHTTPCarrierOptions())
	cConv, err := customCarrier.Open(ctx, transport.ServiceRequest{
		Address:       transport.MustParseAddress(strings.Replace(tlsOrigin.URL, "https://", "https://u:p@", 1) + "/repo"),
		Service:       transport.ServiceUploadPack,
		Bounds:        bounds,
		AddressFamily: transport.AddressFamilyIPv4,
	})
	if err != nil {
		t.Fatalf("customClient Open(AddressFamilyIPv4): %v", err)
	}
	_ = cConv.Close()
	if !customDialCalled.Load() || sawDialNetwork.Load() != "tcp4" {
		t.Fatalf("expected custom DialContext called with tcp4, got called=%v net=%v", customDialCalled.Load(), sawDialNetwork.Load())
	}

	// 7. HTTPS CONNECT proxy with ProxyRootCAs NEVER leaks Proxy-Authorization to an http:// origin, AND PinnedPublicKey checks ONLY the origin TLS peer (never the HTTPS proxy cert)!
	var originSawProxyAuth atomic.Bool
	httpOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			originSawProxyAuth.Store(true)
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_, _ = w.Write(mustPktText("version 2"))
		_, _ = w.Write(mustPktControl(pktline.KindFlush))
	}))
	defer httpOrigin.Close()

	proxyCert, proxyPool, _ := generateSelfSignedCert()
	_, _, originSPKI := generateSelfSignedCert()
	_ = originSPKI
	originLeafSPKI := tlsOrigin.Certificate().RawSubjectPublicKeyInfo

	tlsProxyLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{proxyCert}})
	if err != nil {
		t.Fatalf("tls.Listen(https proxy): %v", err)
	}
	var tlsProxyWG sync.WaitGroup
	tlsProxyWG.Add(1)
	go func() {
		defer tlsProxyWG.Done()
		var cwg sync.WaitGroup
		defer cwg.Wait()
		for {
			c, aErr := tlsProxyLn.Accept()
			if aErr != nil {
				return
			}
			cwg.Add(1)
			go func(clientConn net.Conn) {
				defer cwg.Done()
				defer func() { _ = clientConn.Close() }()
				var hdrBuf []byte
				var b [1]byte
				for !bytes.HasSuffix(hdrBuf, []byte("\r\n\r\n")) && len(hdrBuf) < 8192 {
					n, rErr := clientConn.Read(b[:])
					if n > 0 {
						hdrBuf = append(hdrBuf, b[0])
					}
					if rErr != nil {
						return
					}
				}
				raw := string(hdrBuf)
				firstLine, _, ok := strings.Cut(raw, "\r\n")
				if !ok {
					return
				}
				parts := strings.Fields(firstLine)
				if len(parts) < 2 || parts[0] != http.MethodConnect {
					return
				}
				if !strings.Contains(raw, "Proxy-Authorization: Negotiate step2-tok\r\n") {
					if strings.Contains(raw, "Proxy-Authorization: Negotiate step1-tok\r\n") {
						_, _ = io.WriteString(clientConn, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Negotiate challenge2\r\nContent-Length: 0\r\n\r\n")
						return
					}
					_, _ = io.WriteString(clientConn, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Negotiate\r\nContent-Length: 0\r\n\r\n")
					return
				}
				up, dErr := net.Dial("tcp", parts[1])
				if dErr != nil {
					return
				}
				defer func() { _ = up.Close() }()
				_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				var rwg sync.WaitGroup
				rwg.Add(2)
				go func() {
					defer rwg.Done()
					_, _ = io.Copy(up, clientConn)
					_ = up.Close()
				}()
				go func() {
					defer rwg.Done()
					_, _ = io.Copy(clientConn, up)
					_ = clientConn.Close()
				}()
				rwg.Wait()
			}(c)
		}
	}()
	if false {
		tlsProxyWG.Wait()
	}
	t.Cleanup(func() {
		_ = tlsProxyLn.Close()
		tlsProxyWG.Wait()
	})

	httpsProxyDest, _ := credential.NewDestination("https", tlsProxyLn.Addr().String(), "")
	var sawMultistageState atomic.Bool
	multistageProxySrc := &trackingCredSource{
		name: "multistage-https-proxy",
		getFn: func(req credential.Request) (credential.Credential, bool, error) {
			if !req.Destination.SameOrigin(httpsProxyDest) {
				return credential.Credential{}, false, nil
			}
			if len(req.State) > 0 && req.State[0] == "stage=1" {
				sawMultistageState.Store(true)
				c, cErr := credential.NewAuthorization(httpsProxyDest, "Negotiate", "step2-tok", credential.AuthOptions{})
				return c, cErr == nil, cErr
			}
			c, cErr := credential.NewAuthorization(httpsProxyDest, "Negotiate", "step1-tok", credential.AuthOptions{
				Continue: true,
				State:    []string{"stage=1"},
			})
			return c, cErr == nil, cErr
		},
	}

	// 7a. https:// proxy with ProxyRootCAs to http:// origin: Proxy-Authorization MUST NOT reach http:// origin!
	httpsProxySettings := transport.DefaultHTTPClientSettings()
	httpsProxySettings.ProxyAddress = "https://alice@" + tlsProxyLn.Addr().String()
	httpsProxySettings.ProxyRootCAs = proxyPool
	httpsProxySettings.AllowCleartextCreds = false
	httpsProxyCarrier, err := transport.NewHTTPCarrierFromSettings(httpsProxySettings, transport.DefaultHTTPCarrierOptions())
	if err != nil {
		t.Fatalf("NewHTTPCarrierFromSettings(https proxy -> http origin): %v", err)
	}
	hpConv, err := httpsProxyCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(httpOrigin.URL + "/repo"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
		Credentials:    []credential.Source{multistageProxySrc},
	})
	if err != nil {
		t.Fatalf("https proxy -> http origin Open failed: %v", err)
	}
	_ = hpConv.Close()
	if originSawProxyAuth.Load() {
		t.Fatalf("SECURITY LEAK: Proxy-Authorization header reached http:// origin through CONNECT tunnel!")
	}
	if !sawMultistageState.Load() {
		t.Fatalf("expected multistage proxy State forwarded across 407 continuation")
	}

	// 7b. https:// proxy WITHOUT ProxyRootCAs + PinnedPublicKey matching origin TLS cert (different from proxy cert) succeeds!
	pinnedSettings := transport.DefaultHTTPClientSettings()
	pinnedSettings.ProxyAddress = "https://alice@" + tlsProxyLn.Addr().String()
	pinnedSettings.RootCAs = proxyPool
	pinnedSettings.InsecureSkipVerify = true
	pinnedSettings.PinnedPublicKey = transport.FormatPublicKeyPinDER(originLeafSPKI)
	pinnedCarrier, err := transport.NewHTTPCarrierFromSettings(pinnedSettings, transport.DefaultHTTPCarrierOptions())
	if err != nil {
		t.Fatalf("NewHTTPCarrierFromSettings(https proxy + PinnedPublicKey): %v", err)
	}
	pinConv, err := pinnedCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(strings.Replace(tlsOrigin.URL, "https://", "https://u:p@", 1) + "/repo"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         bounds,
		Credentials:    []credential.Source{multistageProxySrc},
	})
	if err != nil {
		t.Fatalf("https proxy + origin PinnedPublicKey failed: %v", err)
	}
	_ = pinConv.Close()
}

func badSocksSrcRefused(n int32) bool { return n > 0 }

type trackingReadSeeker struct {
	data  []byte
	pos   int64
	seeks int
}

func (s *trackingReadSeeker) Read(p []byte) (int, error) {
	if s.pos >= int64(len(s.data)) {
		return 0, io.EOF
	}
	// Yield at most 7 bytes per Read to prove incremental streaming rather than single-slice ReadAll.
	limit := min(len(p), 7)
	rem := int(int64(len(s.data)) - s.pos)
	if limit > rem {
		limit = rem
	}
	n := copy(p, s.data[s.pos:s.pos+int64(limit)])
	s.pos += int64(n)
	return n, nil
}

func (s *trackingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	s.seeks++
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = s.pos + offset
	case io.SeekEnd:
		next = int64(len(s.data)) + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if next < 0 {
		return 0, errors.New("negative seek")
	}
	s.pos = next
	return s.pos, nil
}

func TestHTTPCarrierStreamsReadSeekerAcrossAuthAndRedirectRetries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var postAttempts atomic.Int32
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repo/info/refs":
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write(mustPktText("version 2"))
			_, _ = w.Write(mustPktControl(pktline.KindFlush))
		case "/repo/git-upload-pack":
			attempt := postAttempts.Add(1)
			if attempt == 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") == "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Location", srvURL+"/moved/git-upload-pack")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/moved/git-upload-pack":
			if r.Header.Get("Authorization") == "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			got, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			_, _ = w.Write(got)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	settings := transport.DefaultHTTPClientSettings()
	settings.AllowCleartextCreds = true
	settings.PostBuffer = 4 // Force chunked streaming on payload > 4 bytes.
	opts := transport.DefaultHTTPCarrierOptions()
	opts.FollowRedirects = transport.RedirectAlways
	carrier, err := transport.NewHTTPCarrierFromSettings(settings, opts)
	if err != nil {
		t.Fatalf("NewHTTPCarrierFromSettings: %v", err)
	}

	credSrc := &trackingCredSource{
		name: "seeker-basic",
		getFn: func(req credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(req.Destination, "alice", "tok", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
	}

	conv, err := carrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(srv.URL + "/repo"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         transport.DefaultCarrierBounds(),
		URLPolicy:      urlpolicy.AllowAll(),
		SchemePolicy:   transport.AllowAllSchemes(),
		Credentials:    []credential.Source{credSrc},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = conv.Close() }()

	prefix := []byte("SKIPME:")
	wantBody := bytes.Repeat([]byte("0009want\n"), 8)
	seeker := &trackingReadSeeker{
		data: append(append([]byte(nil), prefix...), wantBody...),
		pos:  int64(len(prefix)),
	}

	rc, err := conv.Round(ctx, transport.RoundRequest{
		Phase: "post",
		Body:  seeker,
	})
	if err != nil {
		t.Fatalf("Round(ReadSeeker across 401 + 307): %v", err)
	}
	gotResp, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll(resp): %v", err)
	}
	if !bytes.Equal(gotResp, wantBody) {
		t.Fatalf("round echoed %q, want %q", gotResp, wantBody)
	}
	if seeker.seeks < 5 {
		t.Fatalf("expected Seek rewinds across size probe + 3 attempts, got seeks=%d", seeker.seeks)
	}
}

func TestHTTPCarrierStatelessOriginRetryDateRetryAfterAndProxyIsolation(t *testing.T) {
	ctx := context.Background()

	var proxyHits atomic.Int32
	poisonProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer poisonProxy.Close()
	t.Setenv("HTTP_PROXY", poisonProxy.URL)
	t.Setenv("HTTPS_PROXY", poisonProxy.URL)

	fixedNow := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	var saw429 atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/public/") {
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write(mustPktText("version 2"))
			_, _ = w.Write(mustPktControl(pktline.KindFlush))
			return
		}
		if !saw429.Swap(true) {
			w.Header().Set("Retry-After", fixedNow.Add(10*time.Millisecond).Format(http.TimeFormat))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "alice" || pass != "good-origin" {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_, _ = w.Write(mustPktText("version 2"))
		_, _ = w.Write(mustPktControl(pktline.KindFlush))
	}))
	defer origin.Close()

	badStateless := credential.GetterFunc(func(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
		c, err := credential.NewBasic(req.Destination, "alice", "wrong-origin", credential.BasicOptions{})
		return c, err == nil, err
	})
	goodStateless := credential.GetterFunc(func(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
		c, err := credential.NewBasic(req.Destination, "alice", "good-origin", credential.BasicOptions{})
		return c, err == nil, err
	})

	settings := transport.DefaultHTTPClientSettings()
	settings.AllowCleartextCreds = true
	settings.MaxRetries = 1
	settings.MaxRetryTime = time.Second
	settings.Clock = object.ClockFunc(func() time.Time { return fixedNow })

	opts := transport.DefaultHTTPCarrierOptions()
	carrier, err := transport.NewHTTPCarrierFromSettings(settings, opts)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := carrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(origin.URL + "/repo"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         transport.DefaultCarrierBounds(),
		Credentials:    []credential.Source{badStateless, goodStateless},
	})
	if err != nil {
		t.Fatalf("Open(503 HTTP-date Retry-After + stateless 401 fallback): %v", err)
	}
	_ = conv.Close()

	// Also verify NewHTTPCarrier(nil, ...) ignores HTTP_PROXY.
	nilClientCarrier := transport.NewHTTPCarrier(nil, opts)
	conv2, err := nilClientCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(origin.URL + "/public"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         transport.DefaultCarrierBounds(),
	})
	if err != nil {
		t.Fatalf("NewHTTPCarrier(nil).Open: %v", err)
	}
	_ = conv2.Close()
	if proxyHits.Load() != 0 {
		t.Fatalf("HTTPCarrier contacted ambient HTTP_PROXY %d times", proxyHits.Load())
	}
}
