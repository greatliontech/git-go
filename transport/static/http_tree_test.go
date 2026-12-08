package static_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestHTTPPathTreeCapabilitiesConfinementStatusMappingRangesRedirectsAndBounds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-static-transport-inputs",
		"REQ-static-transport-bounds",
		"REQ-static-transport-tree-capabilities",
		"REQ-static-transport-paths",
		"REQ-static-transport-http",
		"REQ-static-transport-http-composition",
		"REQ-static-transport-ranges",
		"REQ-static-transport-receipt-stream",
		"REQ-static-transport-precedence",
		"REQ-static-transport-release",
	)

	ctx := context.Background()

	// 1. Nil adapter guards (`RangeReaderFunc`, `HTTPDoerFunc`, `EventSinkFunc`).
	var nilRange static.RangeReaderFunc
	if _, err := nilRange.ReadRange(ctx, "HEAD", 0, 1); !errors.Is(err, static.ErrCarrierFailure) {
		t.Fatalf("nil RangeReaderFunc = %v, want ErrCarrierFailure", err)
	}
	var nilDoer static.HTTPDoerFunc
	if _, err := nilDoer.Do(&http.Request{}); !errors.Is(err, static.ErrCarrierFailure) {
		t.Fatalf("nil HTTPDoerFunc = %v, want ErrCarrierFailure", err)
	}
	var nilSink static.EventSinkFunc
	nilSink.OnEvent(static.Event{Kind: static.EventDiscovery})

	// 2. HTTP server testing 200, 304 revalidation, 404 vs 410, single-pass path escaping, gzip, and byte ranges!
	var etagHits atomic.Int32
	var rawRequestURIs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawRequestURIs = append(rawRequestURIs, r.URL.EscapedPath()+"?"+r.URL.RawQuery)
		switch r.URL.Path {
		case "/repo.git/info/refs":
			etagHits.Add(1)
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.Header().Set("ETag", `"v1"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte("ref-body\n"))

		case "/repo.git/gone":
			w.WriteHeader(http.StatusGone) // 410 MUST map to CarrierFailure, NOT NoEntry!

		case "/repo.git/missing":
			w.WriteHeader(http.StatusNotFound) // ONLY 404 maps to NoEntry!

		case "/repo.git/gzipped":
			w.Header().Set("Content-Encoding", "gzip")
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			_, _ = gz.Write([]byte(strings.Repeat("ABCD", 64)))
			_ = gz.Close()
			_, _ = w.Write(buf.Bytes())

		case "/repo.git/ranged-206":
			if r.Header.Get("Range") == "bytes=2-5" && r.Header.Get("Accept-Encoding") == "identity" {
				w.Header().Set("Content-Range", "bytes 2-5/10")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte("2345"))
				return
			}
			w.WriteHeader(http.StatusBadRequest)

		case "/repo.git/ranged-bad-206":
			w.Header().Set("Content-Range", "bytes 0-5/10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("012345"))

		case "/repo.git/ranged-200":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("0123456789"))

		case "/repo.git/special%2fseg?q=1#frag":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("escaped-once"))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	opts := static.DefaultHTTPPathTreeOptions()
	opts.BaseURL = srv.URL + "/repo.git/"
	opts.Capabilities = static.PathCapabilities{
		ReadByPath:    true,
		CaseFold:      true,
		ReservedNames: []string{".git"},
	}
	tree, err := static.NewHTTPPathTree(opts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree: %v", err)
	}
	if !tree.Capabilities().ReadByPath || tree.Capabilities().ListDirectory {
		t.Fatalf("unexpected HTTPPathTree capabilities: %+v", tree.Capabilities())
	}

	// Outside-root & reserved segment precedence (even with cancelled context: REQ-static-transport-precedence)!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	for _, bad := range []string{"", "/abs", "a/../b", "a/./b", "a//b", ".GIT/config", "a\\b", "a\x00b"} {
		if _, err := tree.ReadPath(canceledCtx, bad); !errors.Is(err, static.ErrOutsideRoot) {
			t.Fatalf("ReadPath(%q) with canceled ctx = %v, want ErrOutsideRoot first", bad, err)
		}
	}

	// 200 followed by 304 Not Modified revalidation.
	b1, err := tree.ReadPath(ctx, "info/refs")
	if err != nil || string(b1) != "ref-body\n" {
		t.Fatalf("first ReadPath(info/refs) = %q, %v", b1, err)
	}
	b2, err := tree.ReadPath(ctx, "info/refs")
	if err != nil || string(b2) != "ref-body\n" || etagHits.Load() != 2 {
		t.Fatalf("revalidated ReadPath(info/refs) = %q, %v (hits=%d)", b2, err, etagHits.Load())
	}

	// 404 -> ErrNoEntry; 410 -> ErrCarrierFailure (NOT ErrNoEntry!).
	if _, err := tree.ReadPath(ctx, "missing"); !errors.Is(err, static.ErrNoEntry) {
		t.Fatalf("404 = %v, want ErrNoEntry", err)
	}
	var cf *static.CarrierFailureError
	if _, err := tree.ReadPath(ctx, "gone"); !errors.As(err, &cf) || errors.Is(err, static.ErrNoEntry) || cf.HTTPStatus != 410 {
		t.Fatalf("410 = %v, want CarrierFailureError(410) and NOT ErrNoEntry", err)
	}

	// Single-pass percent escaping of `%2f`, `?`, and `#` without introducing query/fragment or path split!
	escBody, err := tree.ReadPath(ctx, "special%2fseg?q=1#frag")
	if err != nil || string(escBody) != "escaped-once" {
		t.Fatalf("escaped segment ReadPath = %q, %v (uris=%v)", escBody, err, rawRequestURIs)
	}

	// Gzip response tracks compressed < decoded bytes separately!
	gzBody, err := tree.ReadPath(ctx, "gzipped")
	if err != nil || len(gzBody) != 256 {
		t.Fatalf("gzipped ReadPath len=%d, err=%v", len(gzBody), err)
	}
	if tree.Budget().CompressedBytesUsed() >= tree.Budget().DecodedBytesUsed() {
		t.Fatalf("expected compressed (%d) < decoded (%d)", tree.Budget().CompressedBytesUsed(), tree.Budget().DecodedBytesUsed())
	}

	// Range reads: valid 206, mismatched 206 -> CarrierFailure, complete 200 -> sliced!
	r206, err := tree.ReadRange(ctx, "ranged-206", 2, 5)
	if err != nil || string(r206) != "2345" {
		t.Fatalf("ReadRange(206) = %q, %v", r206, err)
	}
	if _, err := tree.ReadRange(ctx, "ranged-bad-206", 2, 5); !errors.Is(err, static.ErrCarrierFailure) {
		t.Fatalf("ReadRange(bad 206) = %v, want ErrCarrierFailure", err)
	}
	r200, err := tree.ReadRange(ctx, "ranged-200", 3, 6)
	if err != nil || string(r200) != "3456" {
		t.Fatalf("ReadRange(200 fallback) = %q, %v", r200, err)
	}

	// 3. Cross-origin redirect consent + ExtraHeaders preserved + credential stripping!
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Extra-Header") != "always-sent" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte("redirected-ok"))
	}))
	defer targetSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/alt/HEAD", http.StatusFound)
	}))
	defer redirSrv.Close()

	// Denied redirect via URLPolicy returns ErrURLRefused!
	denyOpts := static.DefaultHTTPPathTreeOptions()
	denyOpts.BaseURL = redirSrv.URL + "/orig"
	denyOpts.RedirectMode = transport.RedirectAlways
	denyOpts.URLPolicy = urlpolicy.DenyAll()
	denyTree, err := static.NewHTTPPathTree(denyOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(deny): %v", err)
	}
	if _, err := denyTree.ReadPath(ctx, "HEAD"); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("expected ErrURLRefused on denied redirect, got %v", err)
	}

	// ExtraHeaders containing CR/LF/NUL are rejected before contact!
	badHdrOpts := static.DefaultHTTPPathTreeOptions()
	badHdrOpts.BaseURL = redirSrv.URL + "/orig"
	badHdrOpts.ExtraHeaders = http.Header{"X-Bad": []string{"val\r\nInjected: 1"}}
	if _, err := static.NewHTTPPathTree(badHdrOpts); !errors.Is(err, static.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for CRLF ExtraHeaders, got %v", err)
	}

	// Allowed redirect preserves ExtraHeaders while stripping inline credentials across origins!
	allowOpts := static.DefaultHTTPPathTreeOptions()
	allowOpts.BaseURL = strings.Replace(redirSrv.URL, "http://", "http://alice:pw@", 1) + "/orig"
	allowOpts.AllowCleartextCredentials = true
	allowOpts.RedirectMode = transport.RedirectAlways
	allowOpts.URLPolicy = urlpolicy.AllowAll()
	allowOpts.ExtraHeaders = http.Header{"X-Extra-Header": []string{"always-sent"}}
	allowTree, err := static.NewHTTPPathTree(allowOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(allow): %v", err)
	}
	redirData, err := allowTree.ReadPath(ctx, "HEAD")
	if err != nil || string(redirData) != "redirected-ok" {
		t.Fatalf("cross-origin redirect = %q, %v", redirData, err)
	}

	// Cleartext password without AllowCleartextCredentials fails with credential.ErrCleartextRefused!
	clearOpts := static.DefaultHTTPPathTreeOptions()
	clearOpts.BaseURL = "http://alice:pw@127.0.0.1:8080/repo.git"
	if _, err := static.NewHTTPPathTree(clearOpts); !errors.Is(err, credential.ErrCleartextRefused) {
		t.Fatalf("expected ErrCleartextRefused for cleartext http password, got %v", err)
	}

	// Finite bound exhaustion returns CarrierFailureError with IsBoundExhausted()==true!
	smallOpts := static.DefaultHTTPPathTreeOptions()
	smallOpts.BaseURL = srv.URL + "/repo.git"
	smallOpts.Bounds.MaxDecodedBytes = 4
	smallTree, err := static.NewHTTPPathTree(smallOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(small): %v", err)
	}
	if _, err := smallTree.ReadPath(ctx, "info/refs"); !errors.As(err, &cf) || !cf.IsBoundExhausted() || cf.Bound != "MaxDecodedBytes" {
		t.Fatalf("expected MaxDecodedBytes bound exhaustion, got %v", err)
	}

	// IdleTimeout == 0 fails immediately with Bound == "IdleTimeout"; stalled header & stalled body read also fail with IdleTimeout!
	zeroIdleOpts := static.DefaultHTTPPathTreeOptions()
	zeroIdleOpts.BaseURL = srv.URL + "/repo.git"
	zeroIdleOpts.Bounds.IdleTimeout = 0
	zeroIdleTree, err := static.NewHTTPPathTree(zeroIdleOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(zeroIdle): %v", err)
	}
	if _, err := zeroIdleTree.ReadPath(ctx, "HEAD"); !errors.As(err, &cf) || cf.Bound != "IdleTimeout" {
		t.Fatalf("expected IdleTimeout bound failure on 0, got %v", err)
	}

	stallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stall.git/header":
			<-r.Context().Done()
		case "/stall.git/body":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("part"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		case "/stall.git/br":
			w.Header().Set("Content-Encoding", "br")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("compressed"))
		case "/stall.git/retry":
			if got := etagHits.Add(1); got == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("retried-ok"))
		}
	}))
	defer stallSrv.Close()

	stallOpts := static.DefaultHTTPPathTreeOptions()
	stallOpts.BaseURL = stallSrv.URL + "/stall.git"
	stallOpts.Bounds.IdleTimeout = 40 * time.Millisecond
	stallOpts.MaxRetries = 1
	stallTree, err := static.NewHTTPPathTree(stallOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(stall): %v", err)
	}
	if _, err := stallTree.ReadPath(ctx, "header"); !errors.As(err, &cf) || cf.Bound != "IdleTimeout" {
		t.Fatalf("expected IdleTimeout on stalled header, got %v", err)
	}
	if _, err := stallTree.ReadPath(ctx, "body"); !errors.As(err, &cf) || cf.Bound != "IdleTimeout" {
		t.Fatalf("expected IdleTimeout on stalled body, got %v", err)
	}
	if _, err := stallTree.ReadPath(ctx, "br"); !errors.As(err, &cf) {
		t.Fatalf("expected CarrierFailureError on unsupported Content-Encoding br, got %v", err)
	}
	etagHits.Store(0)
	retryOpts := static.DefaultHTTPPathTreeOptions()
	retryOpts.BaseURL = stallSrv.URL + "/stall.git"
	retryOpts.MaxRetries = 1
	retryTree, err := static.NewHTTPPathTree(retryOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(retry): %v", err)
	}
	if retryBody, err := retryTree.ReadPath(ctx, "retry"); err != nil || string(retryBody) != "retried-ok" {
		t.Fatalf("429 Retry-After = %q, %v", retryBody, err)
	}

	// Default MaxRetries == 0 fails 429 immediately with Bound == "MaxRetries"!
	etagHits.Store(0)
	noRetryOpts := static.DefaultHTTPPathTreeOptions()
	noRetryOpts.BaseURL = stallSrv.URL + "/stall.git"
	noRetryTree, err := static.NewHTTPPathTree(noRetryOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(noRetry): %v", err)
	}
	if _, err := noRetryTree.ReadPath(ctx, "retry"); !errors.As(err, &cf) || cf.Bound != "MaxRetries" {
		t.Fatalf("expected MaxRetries bound failure when MaxRetries=0, got %v", err)
	}

	// RedirectInitial discovery redirect updates retained BaseURL for subsequent file reads!
	movedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/moved/repo.git/info/refs":
			_, _ = w.Write([]byte("0123456789012345678901234567890123456789\trefs/heads/main\n"))
		case "/moved/repo.git/HEAD":
			_, _ = w.Write([]byte("ref: refs/heads/main\n"))
		case "/moved/repo.git/objects/info/packs":
			_, _ = w.Write([]byte("\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer movedSrv.Close()

	oldDiscoverySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old.git/info/refs" {
			http.Redirect(w, r, movedSrv.URL+"/moved/repo.git/info/refs", http.StatusMovedPermanently)
			return
		}
		if r.URL.Path == "/bad.git/info/refs" {
			http.Redirect(w, r, movedSrv.URL+"/moved/repo.git/other", http.StatusMovedPermanently)
			return
		}
		http.Redirect(w, r, movedSrv.URL+"/moved/repo.git"+strings.TrimPrefix(r.URL.Path, "/old.git"), http.StatusMovedPermanently)
	}))
	defer oldDiscoverySrv.Close()

	var lastSeenOrigin urlpolicy.Origin
	initRedirOpts := static.DefaultHTTPPathTreeOptions()
	initRedirOpts.BaseURL = oldDiscoverySrv.URL + "/old.git"
	initRedirOpts.RedirectMode = transport.RedirectInitial
	initRedirOpts.URLPolicy = urlpolicy.PolicyFunc(func(_ context.Context, req urlpolicy.URLCheckRequest) error {
		lastSeenOrigin = req.Origin
		return nil
	})
	initRedirTree, err := static.NewHTTPPathTree(initRedirOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(initRedir): %v", err)
	}
	view, err := static.Open(ctx, initRedirTree, static.DefaultOpenOptions())
	if err != nil || view == nil {
		t.Fatalf("OpenStatic across RedirectInitial discovery redirect: %v", err)
	}
	if initRedirTree.BaseURL() != movedSrv.URL+"/moved/repo.git" {
		t.Fatalf("retained BaseURL = %q, want %q", initRedirTree.BaseURL(), movedSrv.URL+"/moved/repo.git")
	}
	if packsData, err := initRedirTree.ReadPath(ctx, "objects/info/packs"); err != nil || string(packsData) != "\n" {
		t.Fatalf("subsequent non-discovery ReadPath after RedirectInitial = %q, %v", packsData, err)
	}
	if lastSeenOrigin.Kind != urlpolicy.OriginRedirect {
		t.Fatalf("subsequent ReadPath Origin.Kind = %q, want OriginRedirect", lastSeenOrigin.Kind)
	}

	badRedirOpts := initRedirOpts
	badRedirOpts.BaseURL = oldDiscoverySrv.URL + "/bad.git"
	badRedirTree, err := static.NewHTTPPathTree(badRedirOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(badRedir): %v", err)
	}
	if _, err := badRedirTree.ReadPath(ctx, "info/refs"); !errors.Is(err, static.ErrCarrierFailure) {
		t.Fatalf("expected ErrCarrierFailure when discovery redirect strips suffix, got %v", err)
	}

	// 401 passes inline URL username to Credentials.Get and preserves ErrNoCredential / ErrCredentialRefused!
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer authSrv.Close()

	var capturedUser string
	noCredOpts := static.DefaultHTTPPathTreeOptions()
	noCredOpts.BaseURL = strings.Replace(authSrv.URL, "http://", "http://alice@", 1) + "/repo.git"
	noCredOpts.AllowCleartextCredentials = true
	noCredOpts.Credentials = []credential.Source{credentialSourceFunc{
		get: func(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
			capturedUser = req.Username
			return credential.Credential{}, false, nil
		},
	}}
	noCredTree, err := static.NewHTTPPathTree(noCredOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(noCred): %v", err)
	}
	if _, err := noCredTree.ReadPath(ctx, "HEAD"); !errors.Is(err, credential.ErrNoCredential) || capturedUser != "alice" {
		t.Fatalf("401 without credential = %v (user=%q), want ErrNoCredential & user=alice", err, capturedUser)
	}

	refusedOpts := noCredOpts
	refusedOpts.Credentials = []credential.Source{credentialSourceFunc{
		get: func(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
			c, err := credential.NewBasic(req.Destination, req.Username, "wrong", credential.BasicOptions{})
			return c, err == nil, err
		},
	}}
	refusedTree, err := static.NewHTTPPathTree(refusedOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(refused): %v", err)
	}
	if _, err := refusedTree.ReadPath(ctx, "HEAD"); !errors.Is(err, credential.ErrCredentialRefused) {
		t.Fatalf("401 with rejected credential = %v, want ErrCredentialRefused", err)
	}

	// Same-origin path redirect with UseHTTPPath:true strips /team-a credential before contacting /team-b!
	pathRedirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/team-a/repo.git/HEAD":
			if r.Header.Get("Authorization") == "" {
				w.Header().Set("WWW-Authenticate", `Basic realm="a"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/team-b/repo.git/HEAD", http.StatusFound)
		case "/team-b/repo.git/HEAD":
			if r.Header.Get("Authorization") != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte("team-b-clean"))
		}
	}))
	defer pathRedirSrv.Close()

	pathRedirOpts := static.DefaultHTTPPathTreeOptions()
	pathRedirOpts.BaseURL = pathRedirSrv.URL + "/team-a/repo.git"
	pathRedirOpts.UseHTTPPath = true
	pathRedirOpts.AllowCleartextCredentials = true
	pathRedirOpts.RedirectMode = transport.RedirectAlways
	pathRedirOpts.URLPolicy = urlpolicy.AllowAll()
	pathRedirOpts.Credentials = []credential.Source{credentialSourceFunc{
		get: func(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
			if strings.HasPrefix(req.Destination.Path(), "team-a") {
				c, cErr := credential.NewBasic(req.Destination, "alice", "secret-a", credential.BasicOptions{})
				return c, cErr == nil, cErr
			}
			return credential.Credential{}, false, nil
		},
	}}
	pathRedirTree, err := static.NewHTTPPathTree(pathRedirOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(pathRedir): %v", err)
	}
	pathRedirBody, err := pathRedirTree.ReadPath(ctx, "HEAD")
	if err != nil || string(pathRedirBody) != "team-b-clean" {
		t.Fatalf("same-origin path redirect leaked /team-a Authorization: body=%q err=%v", pathRedirBody, err)
	}
}

func TestHTTPPathTreeMultiSourceCredentialsClockAndProxyIsolation(t *testing.T) {
	ctx := context.Background()

	// Stateless 2-source credential chain advances past rejected source[0] without cross-broadcasting outcomes,
	// honors injected Clock on expired credentials, and ignores ambient HTTP_PROXY!
	var proxyHits atomic.Int32
	poisonProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer poisonProxy.Close()
	t.Setenv("HTTP_PROXY", poisonProxy.URL)
	t.Setenv("HTTPS_PROXY", poisonProxy.URL)

	fixedNow := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	multiAuthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "alice" || pass != "good-pass" {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("ref: refs/heads/main\n"))
	}))
	defer multiAuthSrv.Close()

	var expiredOutcomes, wrongOutcomes, goodOutcomes []credential.Outcome
	expiredSrc := credentialSourceFunc{
		get: func(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(req.Destination, "alice", "expired-pass", credential.BasicOptions{
				ExpiryUTC: fixedNow.Add(-time.Minute),
			})
			return c, cErr == nil, cErr
		},
		report: func(_ context.Context, out credential.Outcome) error {
			expiredOutcomes = append(expiredOutcomes, out)
			return nil
		},
	}
	wrongStatelessSrc := credentialSourceFunc{
		get: func(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(req.Destination, "alice", "wrong-pass", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
		report: func(_ context.Context, out credential.Outcome) error {
			wrongOutcomes = append(wrongOutcomes, out)
			return nil
		},
	}
	goodStatelessSrc := credentialSourceFunc{
		get: func(_ context.Context, req credential.Request) (credential.Credential, bool, error) {
			c, cErr := credential.NewBasic(req.Destination, "alice", "good-pass", credential.BasicOptions{})
			return c, cErr == nil, cErr
		},
		report: func(_ context.Context, out credential.Outcome) error {
			goodOutcomes = append(goodOutcomes, out)
			return nil
		},
	}

	multiOpts := static.DefaultHTTPPathTreeOptions()
	multiOpts.BaseURL = multiAuthSrv.URL + "/repo.git"
	multiOpts.AllowCleartextCredentials = true
	multiOpts.Clock = object.ClockFunc(func() time.Time { return fixedNow })
	multiOpts.Credentials = []credential.Source{expiredSrc, wrongStatelessSrc, goodStatelessSrc}
	multiTree, err := static.NewHTTPPathTree(multiOpts)
	if err != nil {
		t.Fatalf("NewHTTPPathTree(multi-source): %v", err)
	}
	gotMultiHead, err := multiTree.ReadPath(ctx, "HEAD")
	if err != nil || string(gotMultiHead) != "ref: refs/heads/main\n" {
		t.Fatalf("ReadPath(multi-source) = (%q, %v)", gotMultiHead, err)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("DefaultHTTPPathTreeOptions used ambient HTTP_PROXY (%d hits)", proxyHits.Load())
	}
	// Expired source receives exactly 1 eviction OutcomeRejected from credential.Select (at fixedNow) and zero cross-broadcast outcomes from later sources!
	if len(expiredOutcomes) != 1 || expiredOutcomes[0].Kind != credential.OutcomeRejected || !expiredOutcomes[0].Now.Equal(fixedNow) {
		t.Fatalf("expired source outcomes = %+v, want 1 eviction OutcomeRejected at %v", expiredOutcomes, fixedNow)
	}
	if len(wrongOutcomes) != 1 || wrongOutcomes[0].Kind != credential.OutcomeRejected || !wrongOutcomes[0].Now.Equal(fixedNow) {
		t.Fatalf("wrong source outcomes = %+v, want 1 OutcomeRejected at %v", wrongOutcomes, fixedNow)
	}
	if len(goodOutcomes) != 1 || goodOutcomes[0].Kind != credential.OutcomeApproved || !goodOutcomes[0].Now.Equal(fixedNow) {
		t.Fatalf("good source outcomes = %+v, want 1 OutcomeApproved at %v", goodOutcomes, fixedNow)
	}
}

type credentialSourceFunc struct {
	get    func(ctx context.Context, req credential.Request) (credential.Credential, bool, error)
	report func(ctx context.Context, outcome credential.Outcome) error
}

func (f credentialSourceFunc) Name() string { return "test" }

func (f credentialSourceFunc) Get(ctx context.Context, req credential.Request) (credential.Credential, bool, error) {
	if f.get == nil {
		return credential.Credential{}, false, nil
	}
	return f.get(ctx, req)
}

func (f credentialSourceFunc) ReportOutcome(ctx context.Context, outcome credential.Outcome) error {
	if f.report == nil {
		return nil
	}
	return f.report(ctx, outcome)
}
