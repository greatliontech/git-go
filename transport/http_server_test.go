package transport_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestHTTPServerAdapterSmartAndLiveStaticRoutes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-host",
		"REQ-carrier-http-prelude-write",
		"REQ-carrier-http-adapter",
		"REQ-carrier-http-adapter-headers",
		"REQ-carrier-http-adapter-services",
		"REQ-carrier-http-adapter-refuse",
		"REQ-carrier-http-static-inputs",
		"REQ-carrier-http-static-routes",
		"REQ-carrier-http-static-admission",
		"REQ-carrier-http-static-refs",
		"REQ-carrier-http-static-head",
		"REQ-carrier-http-static-packs",
		"REQ-carrier-http-static-files",
		"REQ-carrier-http-static-cache",
		"REQ-carrier-http-static-endings",
		"REQ-carrier-http-static-readonly",
		"REQ-carrier-idle",
	)

	ctx := context.Background()

	// 1. ResolveHTTPServiceEnablement (`REQ-carrier-http-adapter-services`).
	anon := transport.ResolveHTTPServiceEnablement(transport.HTTPServiceConfigOption{}, transport.HTTPServiceConfigOption{}, transport.HTTPServiceConfigOption{}, "")
	if !anon.UploadPack || anon.ReceivePack || anon.UploadArchive {
		t.Fatalf("anonymous HTTPServiceEnablement = %+v", anon)
	}
	authed := transport.ResolveHTTPServiceEnablement(transport.HTTPServiceConfigOption{}, transport.HTTPServiceConfigOption{}, transport.HTTPServiceConfigOption{}, "alice")
	if !authed.UploadPack || !authed.ReceivePack || !authed.UploadArchive {
		t.Fatalf("authenticated HTTPServiceEnablement = %+v", authed)
	}

	// 2. Build in-memory reference & object stores composed with `reference/namespace.Wrap` for live static HEAD, info/refs, info/packs, and raw static files.
	objs := newMemObjectReader(object.SHA1)
	commitID := objs.putCommit(ctx)
	tagID := objs.putAnnotatedTag(ctx, commitID, object.KindCommit, "v1.0.0")
	missingTargetID := testSHA1ID(99)
	brokenTagID := objs.putAnnotatedTag(ctx, missingTargetID, object.KindCommit, "broken-peel")

	refs := newMemRefSource()
	// Chained symbolic HEAD inside tenant namespace (`HEAD -> refs/heads/alias -> refs/heads/main`)!
	refs.putSymbolic("refs/namespaces/ns1/HEAD", "refs/namespaces/ns1/refs/heads/alias")
	refs.putSymbolic("refs/namespaces/ns1/refs/heads/alias", "refs/namespaces/ns1/refs/heads/main")
	refs.putDirect("refs/namespaces/ns1/refs/heads/main", commitID)
	refs.putDirect("refs/namespaces/ns1/refs/tags/v1.0.0", tagID)
	refs.putDirect("refs/namespaces/ns1/refs/tags/broken-peel", brokenTagID)
	refs.putDirect("refs/namespaces/ns1/refs/heads/missing-obj", missingTargetID)
	// Sibling namespace ref must remain completely isolated!
	refs.putDirect("refs/namespaces/other/refs/heads/secret", commitID)

	namespacedRefs := namespace.Wrap(refs, namespace.MustNewPrefix("refs/namespaces/ns1"))

	fixedTime := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	looseHex := commitID.String()
	looseRel := "objects/" + looseHex[:2] + "/" + looseHex[2:]
	loosePayload := []byte("loose-bytes")

	opts := transport.DefaultHTTPServerOptions()
	opts.BasePath = "/git/repo.git"
	opts.Services = anon
	opts.SmartHandler = transport.ServiceHandlerFunc(func(_ context.Context, sreq transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		if sreq.AdvertiseOnly {
			if sreq.Version == transport.ProtocolV2 {
				_, _ = streams.Writer.Write(mustPktText("version 2"))
			} else {
				_, _ = streams.Writer.Write(mustPktText(commitID.String() + " refs/heads/main\x00report-status"))
			}
			_, _ = streams.Writer.Write(mustPktControl(pktline.KindFlush))
			return nil
		}
		in, _ := io.ReadAll(streams.Reader)
		_, _ = streams.Writer.Write(in)
		return nil
	})
	opts.Static = &transport.HTTPStaticRepository{
		GetAnyFile: true,
		References: namespacedRefs,
		Objects:    objs,
		LocalPacks: []string{"pack-" + commitID.String() + ".pack"},
		Clock:      object.FixedClock(fixedTime),
		Files: transport.StaticFileSourceFunc(func(_ context.Context, relPath string) (transport.StaticFileMetadata, bool, error) {
			if relPath == looseRel {
				return transport.StaticFileMetadata{
					Reader:  io.NopCloser(bytes.NewReader(loosePayload)),
					Size:    int64(len(loosePayload)),
					ModTime: fixedTime,
				}, true, nil
			}
			return transport.StaticFileMetadata{}, false, nil
		}),
	}

	evCol := &eventCollector{}
	handler := transport.NewHTTPHandler(opts, evCol)

	// Smart v0 discovery emits `# service=git-upload-pack` prelude + flush (`REQ-carrier-http-prelude-write`).
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/git/repo.git/info/refs?service=git-upload-pack", nil)
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/x-git-upload-pack-advertisement") {
		t.Fatalf("smart v0 discovery status=%d content-type=%q", w.Code, w.Header().Get("Content-Type"))
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("# service=git-upload-pack")) || !strings.Contains(w.Header().Get("Cache-Control"), "no-cache") {
		t.Fatalf("smart v0 prelude or Cache-Control missing")
	}

	// Smart v2 discovery omits `# service=` prelude (`REQ-carrier-http-prelude-write`).
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/git/repo.git/info/refs?service=git-upload-pack", nil)
	req.Header.Set("Git-Protocol", "version=2")
	handler.ServeHTTP(w, req)
	if bytes.Contains(w.Body.Bytes(), []byte("# service=")) || !bytes.Contains(w.Body.Bytes(), []byte("version 2")) {
		t.Fatalf("smart v2 discovery must omit service prelude, got %q", w.Body.Bytes())
	}

	// Disabled receive-pack returns 403; wrong method on HTTP/1.1 returns 405 with Allow header; wrong media type returns 415 (`REQ-carrier-http-adapter-refuse`).
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/git/repo.git/info/refs?service=git-receive-pack", nil)
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("disabled receive-pack status=%d, want 403", w.Code)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/git/repo.git/git-upload-pack", nil)
	req.Proto = "HTTP/1.1"
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" {
		t.Fatalf("GET on POST route status=%d Allow=%q, want 405 POST", w.Code, w.Header().Get("Allow"))
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/git/repo.git/git-upload-pack", bytes.NewReader([]byte("x")))
	req.Header.Set("Content-Type", "text/plain")
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong POST media type status=%d, want 415", w.Code)
	}

	// Gzip-compressed POST request decoded transparently before SmartHandler (`REQ-carrier-http-body`).
	var gzReq bytes.Buffer
	gzW := gzip.NewWriter(&gzReq)
	_, _ = gzW.Write(mustPktControl(pktline.KindFlush))
	_ = gzW.Close()
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/git/repo.git/git-upload-pack", &gzReq)
	req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	req.Header.Set("Content-Encoding", "gzip")
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || string(w.Body.Bytes()) != "0000" {
		t.Fatalf("gzip POST failed: code=%d body=%q", w.Code, w.Body.Bytes())
	}

	// Stalled POST request body enforces Bounds.IdleTimeout (`REQ-carrier-idle`).
	stalledBody := newBlockingNeverReader()
	defer func() { _ = stalledBody.Close() }()
	idleOpts := opts
	idleOpts.Bounds.IdleTimeout = 20 * time.Millisecond
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/git/repo.git/git-upload-pack", stalledBody)
	req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	_, postIdleErr := transport.ServeHTTPRequest(ctx, w, req, idleOpts, nil)
	var cfe *transport.CarrierFailureError
	if !errors.As(postIdleErr, &cfe) || cfe.Bound != transport.CarrierLimitIdle {
		t.Fatalf("expected stalled server POST body to fail with CarrierLimitIdle, got %v", postIdleErr)
	}

	// Live static `GET /HEAD`: chained symbolic HEAD resolves to terminal target (`refs/heads/main`) with namespace stripped and NO adapter cache headers (`REQ-carrier-http-static-head`, `REQ-carrier-http-static-cache`).
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/git/repo.git/HEAD", nil)
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "ref: refs/heads/main\n" || w.Header().Get("Cache-Control") != "" {
		t.Fatalf("live static chained HEAD mismatch: code=%d body=%q Cache-Control=%q", w.Code, w.Body.String(), w.Header().Get("Cache-Control"))
	}

	// Unborn `HEAD` (`HEAD -> refs/heads/unborn`) emits an empty body `""` (`REQ-carrier-http-static-head`)!
	unbornRefs := newMemRefSource()
	unbornRefs.putSymbolic("HEAD", "refs/heads/unborn")
	unbornOpts := opts
	unbornStatic := *opts.Static
	unbornStatic.References = unbornRefs
	unbornOpts.Static = &unbornStatic
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/git/repo.git/HEAD", nil)
	if _, uErr := transport.ServeHTTPRequest(ctx, w, req, unbornOpts, nil); uErr != nil || w.Code != http.StatusOK || w.Body.String() != "" {
		t.Fatalf("unborn static HEAD must emit empty body, got code=%d body=%q err=%v", w.Code, w.Body.String(), uErr)
	}

	// Detached `HEAD` emits `<oid>\n` (`REQ-carrier-http-static-head`).
	detachedRefs := newMemRefSource()
	detachedRefs.putDirect("HEAD", commitID)
	detachedOpts := opts
	detachedStatic := *opts.Static
	detachedStatic.References = detachedRefs
	detachedOpts.Static = &detachedStatic
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/git/repo.git/HEAD", nil)
	if _, dErr := transport.ServeHTTPRequest(ctx, w, req, detachedOpts, nil); dErr != nil || w.Body.String() != commitID.String()+"\n" {
		t.Fatalf("detached static HEAD mismatch: body=%q err=%v", w.Body.String(), dErr)
	}

	// Live static `GET /info/refs`: namespace stripped, sibling namespace isolated, no HEAD row, missing direct object omitted, broken tag peel omits ONLY `^{}` row + emits notices!
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/git/repo.git/info/refs", nil)
	rec, err := transport.ServeHTTPRequest(ctx, w, req, opts, evCol)
	if err != nil || rec.Status != http.StatusOK {
		t.Fatalf("live static info/refs failed: rec=%+v err=%v", rec, err)
	}
	infoRefsText := w.Body.String()
	if strings.Contains(infoRefsText, "HEAD") || strings.Contains(infoRefsText, "secret") || strings.Contains(infoRefsText, "missing-obj") || strings.Contains(infoRefsText, "broken-peel^{}") {
		t.Fatalf("unexpected entries in info/refs:\n%s", infoRefsText)
	}
	if !strings.Contains(infoRefsText, commitID.String()+"\trefs/heads/main\n") ||
		!strings.Contains(infoRefsText, commitID.String()+"\trefs/heads/alias\n") ||
		!strings.Contains(infoRefsText, tagID.String()+"\trefs/tags/v1.0.0\n"+commitID.String()+"\trefs/tags/v1.0.0^{}\n") ||
		!strings.Contains(infoRefsText, brokenTagID.String()+"\trefs/tags/broken-peel\n") {
		t.Fatalf("missing expected rows in info/refs:\n%s", infoRefsText)
	}
	if len(rec.Omissions) != 2 {
		t.Fatalf("expected 2 recorded omissions (missing-obj and broken-peel^{}), got %v", rec.Omissions)
	}

	// Symbolic ref with raw wire-invalid name in custom ReferenceSource omits cleanly without panicking via MustNewName!
	badSymSource := &rawBadSymRefSource{
		ref: reference.Ref{
			Name:  "refs/heads/bad\nname",
			Value: reference.MustSymbolic(reference.MustNewName("refs/heads/main")),
		},
	}
	badSymOpts := opts
	badSymStatic := *opts.Static
	badSymStatic.References = badSymSource
	badSymOpts.Static = &badSymStatic
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/git/repo.git/info/refs", nil)
	badRec, badErr := transport.ServeHTTPRequest(ctx, w, req, badSymOpts, nil)
	if badErr != nil || len(badRec.Omissions) != 1 {
		t.Fatalf("expected wire-invalid symbolic ref to be omitted without panic, got rec=%+v err=%v", badRec, badErr)
	}

	// Live static `GET /objects/info/packs` (`REQ-carrier-http-static-packs`).
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/git/repo.git/objects/info/packs", nil)
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "P pack-"+commitID.String()+".pack\n\n" {
		t.Fatalf("live static info/packs mismatch: code=%d body=%q", w.Code, w.Body.String())
	}

	// Raw loose object GET & HEAD: forever-cache headers (`Date`, `Expires` +31536000s, `public, max-age=31536000`) (`REQ-carrier-http-static-files`, `REQ-carrier-http-static-cache`).
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/git/repo.git/"+looseRel, nil)
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/x-git-loose-object" || w.Header().Get("Cache-Control") != "public, max-age=31536000" {
		t.Fatalf("loose object GET headers mismatch: code=%d headers=%v", w.Code, w.Header())
	}
	wantExpires := fixedTime.Add(31536000 * time.Second).Format(http.TimeFormat)
	if w.Header().Get("Expires") != wantExpires || !bytes.Equal(w.Body.Bytes(), loosePayload) {
		t.Fatalf("loose object Expires/Body mismatch: Expires=%q (want %q)", w.Header().Get("Expires"), wantExpires)
	}

	// Missing loose object returns 404 with ONLY no-cache headers (not cache-forever!).
	missingHex := testSHA1ID(77).String()
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/git/repo.git/objects/"+missingHex[:2]+"/"+missingHex[2:], nil)
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Header().Get("Cache-Control"), "no-cache") {
		t.Fatalf("missing loose object refusal headers mismatch: code=%d Cache-Control=%q", w.Code, w.Header().Get("Cache-Control"))
	}

	rapid.Check(t, func(rt *rapid.T) {
		upSet := rapid.Bool().Draw(rt, "upSet")
		upVal := rapid.Bool().Draw(rt, "upVal")
		user := rapid.SampledFrom([]string{"", "bob"}).Draw(rt, "user")
		en := transport.ResolveHTTPServiceEnablement(
			transport.HTTPServiceConfigOption{Set: upSet, Enabled: upVal},
			transport.HTTPServiceConfigOption{},
			transport.HTTPServiceConfigOption{},
			user,
		)
		wantUP := true
		if upSet {
			wantUP = upVal
		}
		if en.UploadPack != wantUP || en.ReceivePack != (user != "") {
			rt.Fatalf("ResolveHTTPServiceEnablement mismatch: %+v", en)
		}
	})
}

type rawBadSymRefSource struct {
	ref reference.Ref
}

func (r *rawBadSymRefSource) Lookup(_ context.Context, _ reference.Name) (reference.Value, error) {
	return reference.Value{}, reference.ErrNotExist
}

func (r *rawBadSymRefSource) Each(_ context.Context, _ string, fn func(reference.Ref) error) error {
	return fn(r.ref)
}

func TestParseHTTPRouteDynamicHandlerHTTP2WrongMethodAndStreamingResponseEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. ParseHTTPRoute handles nested repository prefixes, root mounts, discovery, POST services, and SHA-1/SHA-256 static objects.
	sha1Hex := strings.Repeat("a", 40)
	sha256Hex := strings.Repeat("b", 64)
	cases := []struct {
		path     string
		query    string
		wantOK   bool
		wantBase string
		wantGit  string
		wantSvc  transport.Service
		wantDisc bool
		wantStat bool
	}{
		{"/org/team/repo.git/info/refs", "service=git-upload-pack", true, "/org/team/repo.git", "/info/refs", transport.ServiceUploadPack, true, false},
		{"/org/team/repo.git/info/refs", "service=git-upload-archive", true, "/org/team/repo.git", "/info/refs", "", true, false},
		{"/org/team/repo.git/info/refs", "", true, "/org/team/repo.git", "/info/refs", "", false, true},
		{"/info/refs", "service=git-receive-pack", true, "", "/info/refs", transport.ServiceReceivePack, true, false},
		{"/org/repo.git/git-upload-pack", "", true, "/org/repo.git", "/git-upload-pack", transport.ServiceUploadPack, false, false},
		{"/org/repo.git/git-receive-pack", "", true, "/org/repo.git", "/git-receive-pack", transport.ServiceReceivePack, false, false},
		{"/org/repo.git/git-upload-archive", "", true, "/org/repo.git", "/git-upload-archive", transport.ServiceUploadArchive, false, false},
		{"/org/repo.git/HEAD", "", true, "/org/repo.git", "/HEAD", "", false, true},
		{"/org/repo.git/objects/info/http-alternates", "", true, "/org/repo.git", "/objects/info/http-alternates", "", false, true},
		{"/org/repo.git/objects/" + sha1Hex[:2] + "/" + sha1Hex[2:], "", true, "/org/repo.git", "/objects/" + sha1Hex[:2] + "/" + sha1Hex[2:], "", false, true},
		{"/org/repo.git/objects/" + sha256Hex[:2] + "/" + sha256Hex[2:], "", true, "/org/repo.git", "/objects/" + sha256Hex[:2] + "/" + sha256Hex[2:], "", false, true},
		{"/org/repo.git/objects/pack/pack-" + sha256Hex + ".pack", "", true, "/org/repo.git", "/objects/pack/pack-" + sha256Hex + ".pack", "", false, true},
		{"/org/repo.git//info/refs", "", false, "", "", "", false, false},
		{"/org/repo.git/not-a-git-route", "", false, "", "", "", false, false},
	}
	for _, tc := range cases {
		got, ok := transport.ParseHTTPRoute(tc.path, tc.query)
		if ok != tc.wantOK {
			t.Fatalf("ParseHTTPRoute(%q, %q) ok=%v, want %v (got=%+v)", tc.path, tc.query, ok, tc.wantOK, got)
		}
		if !ok {
			continue
		}
		if got.BasePath != tc.wantBase || got.GitPath != tc.wantGit || got.Service != tc.wantSvc || got.IsDiscovery != tc.wantDisc || got.IsStatic != tc.wantStat {
			t.Fatalf("ParseHTTPRoute(%q, %q) = %+v, want base=%q git=%q svc=%q disc=%v stat=%v",
				tc.path, tc.query, got, tc.wantBase, tc.wantGit, tc.wantSvc, tc.wantDisc, tc.wantStat)
		}
	}

	// 2. HTTP/2.0 and HTTP/3.0 wrong method returns 405 with Allow header; HTTP/1.0 returns 400 without Allow (`REQ-carrier-http-adapter-refuse`).
	baseOpts := transport.DefaultHTTPServerOptions()
	baseOpts.BasePath = "/repo.git"
	for _, proto := range []struct {
		name  string
		major int
		minor int
		want  int
		allow string
	}{
		{"HTTP/1.0", 1, 0, http.StatusBadRequest, ""},
		{"HTTP/1.1", 1, 1, http.StatusMethodNotAllowed, "POST"},
		{"HTTP/2.0", 2, 0, http.StatusMethodNotAllowed, "POST"},
		{"HTTP/3.0", 3, 0, http.StatusMethodNotAllowed, "POST"},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/repo.git/git-upload-pack", nil)
		req.Proto = proto.name
		req.ProtoMajor = proto.major
		req.ProtoMinor = proto.minor
		_, _ = transport.ServeHTTPRequest(ctx, w, req, baseOpts, nil)
		if w.Code != proto.want || w.Header().Get("Allow") != proto.allow {
			t.Fatalf("wrong method on %s: code=%d Allow=%q, want %d Allow=%q", proto.name, w.Code, w.Header().Get("Allow"), proto.want, proto.allow)
		}
	}

	// 3. NewDynamicHTTPHandler routes multi-repo paths, defaults PeerAddress to r.RemoteAddr, invokes Close + OnComplete, and honors early StatusCode.
	var closedRepo bool
	var completedRec transport.HTTPServeRecord
	var sawPeerAddr, sawRepoPath string
	dynHandler := transport.NewDynamicHTTPHandler(transport.DynamicHTTPHandlerOptions{
		Resolver: transport.HTTPRequestResolverFunc(func(_ context.Context, r *http.Request, route transport.ParsedHTTPRoute) (transport.HTTPRequestResolution, error) {
			if route.BasePath == "/private/repo.git" && r.Header.Get("Authorization") == "" {
				h := make(http.Header)
				h.Set("WWW-Authenticate", `Basic realm="forge"`)
				return transport.HTTPRequestResolution{
					StatusCode: http.StatusUnauthorized,
					Headers:    h,
					Close:      func() error { closedRepo = true; return nil },
				}, nil
			}
			opts := transport.DefaultHTTPServerOptions()
			opts.SmartHandler = transport.ServiceHandlerFunc(func(_ context.Context, sreq transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
				sawPeerAddr = sreq.PeerAddress
				sawRepoPath = sreq.RepositoryPath
				// Emit valid pkt-lines followed by trailing 0002 response-end packet in small chunks!
				for _, b := range [][]byte{[]byte("0009data\n"), []byte("00"), []byte("0000"), []byte("02")} {
					if _, wErr := streams.Writer.Write(b); wErr != nil {
						return wErr
					}
				}
				return nil
			})
			return transport.HTTPRequestResolution{
				Options: opts,
				Close:   func() error { closedRepo = true; return nil },
			}, nil
		}),
		OnComplete: transport.HTTPCompletionHandlerFunc(func(_ *http.Request, rec transport.HTTPServeRecord, _ error) {
			completedRec = rec
		}),
	})

	// Unauthorized private repo returns 401 with WWW-Authenticate + Close + OnComplete.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/private/repo.git/info/refs?service=git-upload-pack", nil)
	dynHandler.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") == "" || !closedRepo || completedRec.Status != http.StatusUnauthorized {
		t.Fatalf("dynamic 401 mismatch: code=%d hdr=%q closed=%v rec=%+v", w.Code, w.Header().Get("WWW-Authenticate"), closedRepo, completedRec)
	}

	// Authorized POST streams response, strips trailing 0002, populates PeerAddress from RemoteAddr and RepositoryPath from route.BasePath.
	closedRepo = false
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/org/sub/repo.git/git-upload-pack", bytes.NewReader([]byte("0000")))
	req.RemoteAddr = "198.51.100.7:54321"
	req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	req.Header.Set("Git-Protocol", "version=2")
	dynHandler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "0009data\n0000" {
		t.Fatalf("streaming POST body = %q (code=%d), want %q", w.Body.String(), w.Code, "0009data\n0000")
	}
	if sawPeerAddr != "198.51.100.7:54321" || sawRepoPath != "/org/sub/repo.git" || !closedRepo || completedRec.BytesWritten != int64(len("0009data\n0000")) {
		t.Fatalf("dynamic POST metadata mismatch: peer=%q repo=%q closed=%v rec=%+v", sawPeerAddr, sawRepoPath, closedRepo, completedRec)
	}

	// 4. Property test: streaming POST response writer matches stripTrailingResponseEndPacket across arbitrary chunking & non-pktline binary payloads ending in "0002"!
	rapid.Check(t, func(rt *rapid.T) {
		isValidPkt := rapid.Bool().Draw(rt, "isValidPkt")
		appendRespEnd := rapid.Bool().Draw(rt, "appendRespEnd")

		var raw bytes.Buffer
		if isValidPkt {
			numPkts := rapid.IntRange(0, 4).Draw(rt, "numPkts")
			for range numPkts {
				if rapid.Bool().Draw(rt, "ctrl") {
					ctrl := rapid.SampledFrom([]pktline.Kind{pktline.KindFlush, pktline.KindDelim}).Draw(rt, "ctrlKind")
					pkt, _ := pktline.AppendControlPacket(nil, ctrl)
					raw.Write(pkt)
				} else {
					payload := rapid.SliceOfN(rapid.Byte(), 1, 20).Draw(rt, "payload")
					pkt, _ := pktline.AppendDataPacket(nil, payload)
					raw.Write(pkt)
				}
			}
		} else {
			// Raw binary payload (e.g. v0 pack bytes after 0000) that is NOT a valid pkt-line boundary!
			raw.WriteString("0000PACK\x00\x00\x00\x02\x00")
		}
		want := append([]byte(nil), raw.Bytes()...)
		if appendRespEnd {
			raw.WriteString("0002")
			if !isValidPkt {
				want = append(want, []byte("0002")...)
			}
		}

		allBytes := raw.Bytes()
		var chunks [][]byte
		for pos := 0; pos < len(allBytes); {
			step := rapid.IntRange(1, max(1, len(allBytes)-pos)).Draw(rt, "chunkStep")
			chunks = append(chunks, allBytes[pos:pos+step])
			pos += step
		}

		srvOpts := transport.DefaultHTTPServerOptions()
		srvOpts.SmartHandler = transport.ServiceHandlerFunc(func(_ context.Context, _ transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
			for _, c := range chunks {
				if _, wErr := streams.Writer.Write(c); wErr != nil {
					return wErr
				}
			}
			return nil
		})
		recW := httptest.NewRecorder()
		postReq := httptest.NewRequest(http.MethodPost, "/git-upload-pack", bytes.NewReader(nil))
		postReq.Header.Set("Content-Type", "application/x-git-upload-pack-request")
		if _, sErr := transport.ServeHTTPRequest(ctx, recW, postReq, srvOpts, nil); sErr != nil {
			rt.Fatalf("ServeHTTPRequest: %v", sErr)
		}
		if !bytes.Equal(recW.Body.Bytes(), want) {
			rt.Fatalf("streamed body = %q, want %q (input=%q validPkt=%v)", recW.Body.Bytes(), want, allBytes, isValidPkt)
		}
	})

	// 5. Smart HTTP POST handler returning non-nil error AFTER writing an ERR / band-3 fatal packet MUST flush the trailing 4-byte window (preserving ErrRemote on client) while pre-write errors still return 500!
	errRepo := newServingTestRepo(object.SHA1)
	b1 := errRepo.objs.putBlob(ctx, "hello\n")
	t1 := errRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: b1})
	c1 := errRepo.objs.putCommitFull(ctx, t1, nil, 1700001000, "init\n")
	errRepo.refs.putDirect("refs/heads/main", c1)

	upDenyOpts := transport.DefaultUploadPackOptions()
	upDenyOpts.Format = object.SHA1
	upDenyOpts.Objects = errRepo.objs
	upDenyOpts.References = errRepo.refs
	upDenyOpts.Approver = transport.RequestApproverFunc(func(_ context.Context, _ transport.UploadApprovalRequest) (transport.UploadApprovalDecision, error) {
		return transport.UploadApprovalDecision{Approved: false, Reason: "policy quota exceeded"}, nil
	})
	serverErrCh := make(chan error, 1)
	denySrvOpts := transport.DefaultHTTPServerOptions()
	denySrvOpts.SmartHandler = transport.NewUploadPackHandler(upDenyOpts)
	denySrvOpts.OnComplete = transport.HTTPCompletionHandlerFunc(func(_ *http.Request, _ transport.HTTPServeRecord, err error) {
		if err != nil {
			select {
			case serverErrCh <- err:
			default:
			}
		}
	})
	liveSrv := httptest.NewServer(transport.NewHTTPHandler(denySrvOpts, nil))
	defer liveSrv.Close()

	httpCarrier := transport.NewHTTPCarrier(liveSrv.Client(), transport.DefaultHTTPCarrierOptions())
	conv, err := httpCarrier.Open(ctx, transport.ServiceRequest{
		Address: transport.MustParseAddress(liveSrv.URL),
		Service: transport.ServiceUploadPack,
		Bounds:  transport.DefaultCarrierBounds(),
	})
	if err != nil {
		t.Fatalf("httpCarrier.Open: %v", err)
	}
	defer func() { _ = conv.Close() }()

	dstRepo := newServingTestRepo(object.SHA1)
	fOpts := transport.DefaultFetchOptions()
	fOpts.Format = object.SHA1
	fOpts.Objects = dstRepo.objs
	fOpts.Persister = dstRepo.objs
	fOpts.WantIDs = []object.ID{c1}
	_, fetchErr := transport.FetchConversation(ctx, conv, fOpts)
	if !errors.Is(fetchErr, pktline.ErrRemote) || !strings.Contains(fetchErr.Error(), "policy quota exceeded") {
		t.Fatalf("client Fetch over Smart HTTP POST denial = %v, want pktline.ErrRemote containing denial reason (not truncated ErrProtocol)", fetchErr)
	}
	sawServerErr := <-serverErrCh
	if !errors.Is(sawServerErr, transport.ErrRequestDenied) {
		t.Fatalf("server OnComplete err = %v, want ErrRequestDenied", sawServerErr)
	}

	// Pre-write handler error BEFORE committing 200 OK still returns HTTP 500!
	preErrOpts := transport.DefaultHTTPServerOptions()
	preErrOpts.SmartHandler = transport.ServiceHandlerFunc(func(_ context.Context, _ transport.ServiceServerRequest, _ *transport.ServiceStreams) error {
		return errors.New("pre-write boom")
	})
	preW := httptest.NewRecorder()
	preReq := httptest.NewRequest(http.MethodPost, "/git-upload-pack", bytes.NewReader(nil))
	preReq.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	if _, pErr := transport.ServeHTTPRequest(ctx, preW, preReq, preErrOpts, nil); pErr == nil || preW.Code != http.StatusInternalServerError {
		t.Fatalf("pre-write handler failure: code=%d err=%v, want 500", preW.Code, pErr)
	}

	// 6. Live HTTP server cancellation during streaming request read + response write exits cleanly with zero ResponseWriter race!
	streamReady := make(chan struct{})
	cancelOpts := transport.DefaultHTTPServerOptions()
	cancelOpts.SmartHandler = transport.ServiceHandlerFunc(func(sCtx context.Context, _ transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		_, _ = streams.Writer.Write([]byte("0009live\n"))
		close(streamReady)
		var buf [16]byte
		_, rErr := streams.Reader.Read(buf[:])
		return rErr
	})
	cancelSrv := httptest.NewServer(transport.NewHTTPHandler(cancelOpts, nil))
	defer cancelSrv.Close()

	reqBodyR, reqBodyW := io.Pipe()
	defer func() { _ = reqBodyW.Close() }()
	cancelCtx, cancelReq := context.WithCancel(ctx)
	var clientWG sync.WaitGroup
	clientWG.Add(1)
	go func() {
		defer clientWG.Done()
		<-streamReady
		cancelReq()
		_ = reqBodyW.Close()
	}()
	httpReq, _ := http.NewRequestWithContext(cancelCtx, http.MethodPost, cancelSrv.URL+"/git-upload-pack", reqBodyR)
	httpReq.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	resp, doErr := cancelSrv.Client().Do(httpReq)
	if resp != nil {
		_ = resp.Body.Close()
	}
	_ = doErr
	clientWG.Wait()

	// 7. Bounds.IdleTimeout == 0 permits no waiting (even when NewProtocolReader has a 5m WireLimits.IdleTimeout),
	//    and child-context cancellation mid-packet returns context.Canceled rather than CarrierLimitIdle!
	zeroIdleStalled := newBlockingNeverReader()
	defer func() { _ = zeroIdleStalled.Close() }()
	zeroIdleOpts := transport.DefaultHTTPServerOptions()
	zeroIdleOpts.Bounds.IdleTimeout = 0
	zeroIdleOpts.SmartHandler = transport.ServiceHandlerFunc(func(sCtx context.Context, _ transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		rd, rErr := transport.NewProtocolReader(streams.Reader, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "post", transport.DefaultWireLimits())
		if rErr != nil {
			return rErr
		}
		_, rErr = rd.ReadPacket(sCtx)
		return rErr
	})
	zeroW := httptest.NewRecorder()
	zeroReq := httptest.NewRequest(http.MethodPost, "/git-upload-pack", zeroIdleStalled)
	zeroReq.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	_, zeroErr := transport.ServeHTTPRequest(ctx, zeroW, zeroReq, zeroIdleOpts, nil)
	var zeroCFE *transport.CarrierFailureError
	if !errors.As(zeroErr, &zeroCFE) || zeroCFE.Bound != transport.CarrierLimitIdle || zeroCFE.IdleBound != 0 {
		t.Fatalf("Bounds.IdleTimeout=0 err = %v, want CarrierLimitIdle(0)", zeroErr)
	}

	childBodyR, childBodyW := io.Pipe()
	defer func() { _ = childBodyW.Close() }()
	childErrCh := make(chan error, 1)
	childMeasured := make(chan struct{})
	childOpts := transport.DefaultHTTPServerOptions()
	childOpts.Bounds.IdleTimeout = 500 * time.Millisecond
	childOpts.SmartHandler = transport.ServiceHandlerFunc(func(sCtx context.Context, _ transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		rd, rErr := transport.NewProtocolReader(streams.Reader, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "post", transport.DefaultWireLimits())
		if rErr != nil {
			close(childMeasured)
			return rErr
		}
		childCtx, cancelChild := context.WithTimeout(sCtx, 15*time.Millisecond)
		defer cancelChild()
		_, pErr := rd.ReadPacket(childCtx)
		childErrCh <- pErr
		close(childMeasured)
		return pErr
	})
	childSrv := httptest.NewServer(transport.NewHTTPHandler(childOpts, nil))
	defer childSrv.Close()

	var childReqWG sync.WaitGroup
	childReqWG.Add(1)
	go func() {
		defer childReqWG.Done()
		// Write 1 byte so HTTP headers flush and the server enters r.body.Read, then stall until childCtx expires.
		_, _ = childBodyW.Write([]byte("0"))
		<-childMeasured
		_ = childBodyW.Close()
	}()
	childReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, childSrv.URL+"/git-upload-pack", childBodyR)
	childReq.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	childResp, _ := childSrv.Client().Do(childReq)
	if childResp != nil {
		_ = childResp.Body.Close()
	}
	childReqWG.Wait()
	if childPktErr := <-childErrCh; !errors.Is(childPktErr, context.DeadlineExceeded) {
		t.Fatalf("live HTTP server child pktCtx timeout err = %v, want context.DeadlineExceeded (not CarrierLimitIdle)", childPktErr)
	}
}
