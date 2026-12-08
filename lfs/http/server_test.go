package http_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestServerAuthorizationIsolationStatusMappingAndResponseLoss(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-server-inputs",
		"REQ-lfs-transfer-authorization",
		"REQ-lfs-transfer-server-batch",
		"REQ-lfs-transfer-server-duplicate",
		"REQ-lfs-transfer-server-upload",
		"REQ-lfs-transfer-upload-media-type",
		"REQ-lfs-transfer-server-download",
		"REQ-lfs-transfer-server-verify",
		"REQ-lfs-transfer-server-missing",
		"REQ-lfs-transfer-server-errors",
		"REQ-lfs-transfer-upload-corrupt-status",
		"REQ-lfs-transfer-server-no-git-write",
		"REQ-lfs-transfer-server-response-loss",
		"REQ-lfs-miss-private",
	)

	ctx := context.Background()
	now := time.Date(2026, 5, 5, 12, 0, 0, 0, time.UTC)
	store := newMemPayloadStore()

	// Seed a payload in `repo-secret` only.
	secretData := []byte("confidential-repo-secret-bytes")
	secretPut, err := store.UploadAvailablePayload(ctx, "repo-secret", "owner-1", bytes.NewReader(secretData), lfs.PayloadPair{}, lfs.DefaultIOBounds(), now)
	if err != nil {
		t.Fatalf("UploadAvailablePayload: %v", err)
	}

	var committedUploads []lfs.PutPayloadResult
	denyOID, _ := lfs.ParseOID(strings.Repeat("d", 64))

	srvOpts := lfshttp.DefaultServerOptions()
	srvOpts.Repo = "repo-public"
	srvOpts.Principal = "bob"
	srvOpts.Payloads = store
	srvOpts.Clock = object.FixedClock(now)
	badClockSrv := srvOpts
	badClockSrv.Clock = object.ClockFunc(nil)
	if _, err := lfshttp.NewServer(badClockSrv); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("NewServer(ClockFunc(nil)) = %v, want ErrInvalidOptions", err)
	}
	srvOpts.Authorizer = lfs.ServerAuthorizerFunc(func(_ context.Context, req lfs.ServerAuthRequest) (bool, error) {
		if req.HasPair() && req.Pair.OID == denyOID {
			return false, nil
		}
		return true, nil
	})
	srvOpts.OnUpload = func(_ lfs.RepositoryID, _ lfs.PrincipalID, res lfs.PutPayloadResult) {
		committedUploads = append(committedUploads, res)
	}
	srv, err := lfshttp.NewServer(srvOpts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Unsupported hash_algo returns HTTP 200 with per-object 409 and NO actions (`REQ-lfs-transfer-hash-mismatch`).
	mismatchBody := `{"operation":"download","objects":[{"oid":"not-even-sha256","size":10}],"hash_algo":"blake3"}`
	mResp, err := http.Post(ts.URL+"/objects/batch", lfshttp.MediaTypeLFSJSONUTF8, strings.NewReader(mismatchBody))
	if err != nil {
		t.Fatalf("POST mismatch: %v", err)
	}
	var rawBuf bytes.Buffer
	_, _ = rawBuf.ReadFrom(mResp.Body)
	_ = mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK || !strings.Contains(rawBuf.String(), `"code":409`) || strings.Contains(rawBuf.String(), `"actions"`) {
		t.Fatalf("hash_algo mismatch response (%d): %s", mResp.StatusCode, rawBuf.String())
	}

	// 2. Missing, cross-repo unavailable, and per-payload denied downloads produce IDENTICAL 404 `{"message":"Object does not exist"}`!
	missingOID, _ := lfs.ParseOID(strings.Repeat("e", 64))
	var bodies []string
	for _, p := range []lfs.PayloadPair{
		{OID: missingOID, Size: 10},
		secretPut.Pair,
		{OID: denyOID, Size: 10},
	} {
		dlResp, dErr := http.Get(ts.URL + "/objects/" + p.OID.Hex() + "/" + strconv.FormatInt(p.Size, 10))
		if dErr != nil {
			t.Fatalf("GET %v: %v", p, dErr)
		}
		var b bytes.Buffer
		_, _ = b.ReadFrom(dlResp.Body)
		_ = dlResp.Body.Close()
		if dlResp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %v status = %d, want 404", p, dlResp.StatusCode)
		}
		bodies = append(bodies, b.String())
	}
	if bodies[0] != `{"message":"Object does not exist"}` || bodies[1] != bodies[0] || bodies[2] != bodies[0] {
		t.Fatalf("404 bodies revealed existence difference: %v", bodies)
	}

	// 3. Denied upload returns 403; wrong-hash upload returns 422; custom/absent Content-Type upload succeeds (`REQ-lfs-transfer-upload-media-type`, `REQ-lfs-transfer-upload-corrupt-status`)!
	putDeniedReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/objects/"+denyOID.Hex()+"/4", strings.NewReader("abcd"))
	putDeniedResp, err := http.DefaultClient.Do(putDeniedReq)
	if err != nil {
		t.Fatalf("PUT denied: %v", err)
	}
	_ = putDeniedResp.Body.Close()
	if putDeniedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("PUT denied status = %d, want 403", putDeniedResp.StatusCode)
	}

	corruptReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/objects/"+missingOID.Hex()+"/5", strings.NewReader("wrong"))
	corruptResp, err := http.DefaultClient.Do(corruptReq)
	if err != nil {
		t.Fatalf("PUT corrupt: %v", err)
	}
	_ = corruptResp.Body.Close()
	if corruptResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("PUT corrupt status = %d, want 422", corruptResp.StatusCode)
	}

	// Upload with custom Content-Type (text/plain) and verify response-loss durability via broken ResponseWriter!
	validContent := []byte("valid-upload-with-text-plain-header")
	h := lfs.NewPayloadHasher()
	_, _ = h.Write(validContent)
	validPair, _ := h.SumPair()

	brokenReq := httptest.NewRequest(http.MethodPut, "/objects/"+validPair.OID.Hex()+"/"+strconv.FormatInt(validPair.Size, 10), bytes.NewReader(validContent))
	brokenReq.Header.Set("Content-Type", "text/plain; charset=utf-8")
	srv.ServeHTTP(&failingResponseWriter{hdr: make(http.Header)}, brokenReq)

	if len(committedUploads) != 1 || committedUploads[0].Pair != validPair {
		t.Fatalf("committed upload not preserved in OnUpload after response write failure: %+v", committedUploads)
	}
	avail, _ := store.HasAvailability(ctx, "repo-public", validPair)
	if !avail {
		t.Fatalf("expected validPair to remain durably available after response write loss")
	}

	// 4. Unsupported HTTP method returns 501.
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/objects/batch", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE batch: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("DELETE batch status = %d, want 501", delResp.StatusCode)
	}
}

type failingResponseWriter struct {
	hdr http.Header
}

func (w *failingResponseWriter) Header() http.Header { return w.hdr }
func (w *failingResponseWriter) WriteHeader(int)     {}
func (w *failingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("broken client socket")
}

func TestServerMinterValidatorRedactionAndUntrustedHostRefusal(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-authorization",
		"REQ-lfs-transfer-minter",
		"REQ-lfs-transfer-action-binding",
		"REQ-lfs-transfer-headers",
		"REQ-lfs-transfer-error-body",
		"REQ-lfs-transfer-redaction",
		"REQ-lfs-transfer-server-inputs",
	)

	ctx := context.Background()

	var nilMint lfshttp.ActionMinterFunc
	if _, err := nilMint.MintActions(ctx, lfshttp.ActionMintRequest{}); !errors.Is(err, transport.ErrRequestDenied) {
		t.Fatalf("nil ActionMinterFunc = %v, want ErrRequestDenied", err)
	}
	var nilVal lfshttp.ActionValidatorFunc
	if err := nilVal.ValidateAction(ctx, lfshttp.ActionValidateRequest{}); !errors.Is(err, transport.ErrRequestDenied) {
		t.Fatalf("nil ActionValidatorFunc = %v, want ErrRequestDenied", err)
	}

	ma := lfshttp.NewMintedAction(lfshttp.MintedActionSpec{
		Href:      "https://user:topsecret@example.com/lfs?token=xyz",
		Header:    map[string]string{"Authorization": "Bearer super-secret"},
		ExpiresIn: opt.Of(int64(60)),
	})
	for _, s := range []string{ma.String(), fmt.Sprintf("%v", ma), fmt.Sprintf("%+v", ma), fmt.Sprintf("%#v", ma)} {
		if strings.Contains(s, "topsecret") || strings.Contains(s, "super-secret") || strings.Contains(s, "xyz") {
			t.Fatalf("secret leaked in MintedAction format: %q", s)
		}
	}

	oid, _ := lfs.ParseOID(strings.Repeat("a", 64))
	vr := lfshttp.NewActionValidateRequest(
		"repo-1",
		"p-1",
		lfs.TransferDownload,
		lfs.PayloadPair{OID: oid, Size: 10},
		"GET",
		"/objects/"+oid.Hex()+"/10",
		"sig=secret-query-sig",
		map[string][]string{"Authorization": {"Bearer secret-hdr"}},
		time.Now(),
	)
	if vr.Header("authorization") != "Bearer secret-hdr" {
		t.Fatalf("ActionValidateRequest.Header failed")
	}
	for _, s := range []string{vr.String(), fmt.Sprintf("%v", vr), fmt.Sprintf("%#v", vr)} {
		if strings.Contains(s, "secret-query-sig") || strings.Contains(s, "secret-hdr") {
			t.Fatalf("secret leaked in ActionValidateRequest format: %q", s)
		}
	}

	enc := lfshttp.EncodeAPIErrorBody(lfshttp.APIErrorBody{
		Message:          "Auth failed: Authorization: Bearer raw-token",
		RequestID:        "req-99",
		DocumentationURL: "https://u:pw@docs.example.com/help?token=sec",
	})
	dec, ok := lfshttp.DecodeAPIErrorBody(enc, true)
	if !ok || dec.RequestID != "req-99" {
		t.Fatalf("DecodeAPIErrorBody = (%+v, %v)", dec, ok)
	}
	if strings.Contains(dec.Message, "raw-token") || strings.Contains(dec.DocumentationURL, "pw") || strings.Contains(dec.DocumentationURL, "sec") {
		t.Fatalf("DecodeAPIErrorBody failed to redact secrets: %+v", dec)
	}
	if _, ok := lfshttp.DecodeAPIErrorBody([]byte(`{"message":"bad","objects":[]}`), true); ok {
		t.Fatalf("DecodeAPIErrorBody accepted objects array in whole-batch error")
	}

	// Server without BaseURL or ActionMinter MUST NOT synthesize action hrefs from untrusted r.Host!
	store := newMemPayloadStore()
	noBaseOpts := lfshttp.DefaultServerOptions()
	noBaseOpts.Repo = "repo-1"
	noBaseOpts.Principal = "u-1"
	noBaseOpts.Payloads = store
	noBaseOpts.Authorizer = lfs.ServerAuthorizerFunc(func(context.Context, lfs.ServerAuthRequest) (bool, error) {
		return true, nil
	})
	noBaseSrv, err := lfshttp.NewServer(noBaseOpts)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	batchReq := httptest.NewRequest(http.MethodPost, "http://evil-attacker.example/objects/batch", strings.NewReader(`{"operation":"upload","objects":[{"oid":"`+oid.Hex()+`","size":10}]}`))
	batchReq.Host = "evil-attacker.example"
	noBaseSrv.ServeHTTP(rec, batchReq)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "evil-attacker.example") {
		t.Fatalf("expected 500 without untrusted r.Host synthesis, got %d: %s", rec.Code, rec.Body.String())
	}

	// lfs.ErrRequestDenied / *lfs.RequestDeniedError from ServerAuthorizer, ActionMinter, and ActionValidator
	// returns 403 (upload) and client-indistinguishable 404 (download), never 500.
	denyOpts := lfshttp.DefaultServerOptions()
	denyOpts.Repo = "repo-1"
	denyOpts.Principal = "u-1"
	denyOpts.BaseURL = "https://lfs.example.com"
	denyOpts.Payloads = store
	denyOpts.Authorizer = lfs.ServerAuthorizerFunc(func(_ context.Context, req lfs.ServerAuthRequest) (bool, error) {
		return false, &lfs.RequestDeniedError{Path: req.Path, Reason: "denied via lfs error"}
	})
	denySrv, err := lfshttp.NewServer(denyOpts)
	if err != nil {
		t.Fatal(err)
	}
	upRec := httptest.NewRecorder()
	denySrv.ServeHTTP(upRec, httptest.NewRequest(http.MethodPost, "https://lfs.example.com/objects/batch", strings.NewReader(`{"operation":"upload","objects":[{"oid":"`+oid.Hex()+`","size":10}]}`)))
	if upRec.Code != http.StatusForbidden {
		t.Fatalf("upload batch with lfs.RequestDeniedError = %d, want 403", upRec.Code)
	}
	dlRec := httptest.NewRecorder()
	denySrv.ServeHTTP(dlRec, httptest.NewRequest(http.MethodPost, "https://lfs.example.com/objects/batch", strings.NewReader(`{"operation":"download","objects":[{"oid":"`+oid.Hex()+`","size":10}]}`)))
	if dlRec.Code != http.StatusNotFound {
		t.Fatalf("download batch with lfs.RequestDeniedError = %d, want 404", dlRec.Code)
	}
}

func TestServerSinglePassHoldbackDownloadHeadRangeAndActionMintContext(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-server-download",
		"REQ-lfs-transfer-minter",
	)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := newMemPayloadStore()

	smallData := bytes.Repeat([]byte("small-payload-"), 100)    // 1,400 bytes (<= 32 KiB)
	largeData := bytes.Repeat([]byte("0123456789abcdef"), 6000) // 96,000 bytes (> 32 KiB)
	smallRes, err := store.UploadAvailablePayload(ctx, "repo-1", "u-1", bytes.NewReader(smallData), lfs.PayloadPair{}, lfs.DefaultIOBounds(), now)
	if err != nil {
		t.Fatal(err)
	}
	largeRes, err := store.UploadAvailablePayload(ctx, "repo-1", "u-1", bytes.NewReader(largeData), lfs.PayloadPair{}, lfs.DefaultIOBounds(), now)
	if err != nil {
		t.Fatal(err)
	}

	var observedMintPath, observedMintBase string
	opts := lfshttp.DefaultServerOptions()
	opts.Repo = "repo-1"
	opts.Principal = "u-1"
	opts.BaseURL = "https://lfs.example.com"
	opts.Payloads = store
	opts.Clock = object.FixedClock(now)
	opts.Authorizer = lfs.ServerAuthorizerFunc(func(context.Context, lfs.ServerAuthRequest) (bool, error) {
		return true, nil
	})
	opts.ActionMinter = lfshttp.ActionMinterFunc(func(_ context.Context, req lfshttp.ActionMintRequest) (lfshttp.ActionMintResult, error) {
		observedMintPath = req.Path
		observedMintBase = req.BaseEndpoint
		return lfshttp.ActionMintResult{
			Authenticated: opt.ToggleTrue,
			Download: lfshttp.NewMintedAction(lfshttp.MintedActionSpec{
				Href: req.BaseEndpoint + "/objects/" + req.Pair.OID.Hex() + "/" + strconv.FormatInt(req.Pair.Size, 10),
			}),
		}, nil
	})
	srv, err := lfshttp.NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Batch passes Path and BaseEndpoint to ActionMinter.
	batchRec := httptest.NewRecorder()
	srv.ServeHTTP(batchRec, httptest.NewRequest(
		http.MethodPost,
		"https://lfs.example.com/org/repo.git/info/lfs/objects/batch",
		strings.NewReader(`{"operation":"download","objects":[{"oid":"`+largeRes.Pair.OID.Hex()+`","size":`+strconv.FormatInt(largeRes.Pair.Size, 10)+`}]}`),
	))
	if batchRec.Code != http.StatusOK || observedMintPath != "/org/repo.git/info/lfs/objects/batch" || observedMintBase != "https://lfs.example.com/org/repo.git/info/lfs" {
		t.Fatalf("batch mint context code=%d path=%q base=%q", batchRec.Code, observedMintPath, observedMintBase)
	}

	// 2. HEAD uses HasPayload with ZERO OpenPayload calls and emits Accept-Ranges: bytes!
	store.mu.Lock()
	store.openCalls = 0
	store.rangeCalls = 0
	store.mu.Unlock()

	headRec := httptest.NewRecorder()
	srv.ServeHTTP(headRec, httptest.NewRequest(http.MethodHead, "/objects/"+largeRes.Pair.OID.Hex()+"/"+strconv.FormatInt(largeRes.Pair.Size, 10), nil))
	if headRec.Code != http.StatusOK || headRec.Header().Get("Accept-Ranges") != "bytes" || headRec.Header().Get("Content-Length") != strconv.FormatInt(largeRes.Pair.Size, 10) || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD response = (code=%d, headers=%v, len=%d)", headRec.Code, headRec.Header(), headRec.Body.Len())
	}
	store.mu.Lock()
	if store.openCalls != 0 || store.rangeCalls != 0 {
		t.Fatalf("HEAD must not call OpenPayload/OpenPayloadRange, got open=%d range=%d", store.openCalls, store.rangeCalls)
	}
	store.mu.Unlock()

	// 3. Explicit Range and RFC 9110 suffix Range (`bytes=-16`) use OpenPayloadRange with ZERO OpenPayload calls!
	sufReq := httptest.NewRequest(http.MethodGet, "/objects/"+largeRes.Pair.OID.Hex()+"/"+strconv.FormatInt(largeRes.Pair.Size, 10), nil)
	sufReq.Header.Set("Range", "bytes=-16")
	sufRec := httptest.NewRecorder()
	srv.ServeHTTP(sufRec, sufReq)
	if sufRec.Code != http.StatusPartialContent || !bytes.Equal(sufRec.Body.Bytes(), largeData[len(largeData)-16:]) {
		t.Fatalf("suffix Range -16 = (code=%d, body=%q)", sufRec.Code, sufRec.Body.Bytes())
	}
	badSufReq := httptest.NewRequest(http.MethodGet, "/objects/"+largeRes.Pair.OID.Hex()+"/"+strconv.FormatInt(largeRes.Pair.Size, 10), nil)
	badSufReq.Header.Set("Range", "bytes=-0")
	badSufRec := httptest.NewRecorder()
	srv.ServeHTTP(badSufRec, badSufReq)
	if badSufRec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("Range bytes=-0 = %d, want 416", badSufRec.Code)
	}
	store.mu.Lock()
	if store.openCalls != 0 || store.rangeCalls != 1 {
		t.Fatalf("Range must call OpenPayloadRange once and OpenPayload zero times, got open=%d range=%d", store.openCalls, store.rangeCalls)
	}
	store.mu.Unlock()

	// 4. Full GET streams and verifies in ONE OpenPayload pass!
	getRec := httptest.NewRecorder()
	srv.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/objects/"+largeRes.Pair.OID.Hex()+"/"+strconv.FormatInt(largeRes.Pair.Size, 10), nil))
	if getRec.Code != http.StatusOK || !bytes.Equal(getRec.Body.Bytes(), largeData) {
		t.Fatalf("single-pass GET = (code=%d, len=%d)", getRec.Code, getRec.Body.Len())
	}
	store.mu.Lock()
	if store.openCalls != 1 {
		t.Fatalf("single-pass GET called OpenPayload %d times, want 1", store.openCalls)
	}
	store.corruptTail[smallRes.Pair] = true
	store.corruptTail[largeRes.Pair] = true
	store.mu.Unlock()

	// 5. Corrupt payload <= 32 KiB returns clean 500 JSON before committing headers (no panic)!
	smallCorruptRec := httptest.NewRecorder()
	srv.ServeHTTP(smallCorruptRec, httptest.NewRequest(http.MethodGet, "/objects/"+smallRes.Pair.OID.Hex()+"/"+strconv.FormatInt(smallRes.Pair.Size, 10), nil))
	if smallCorruptRec.Code != http.StatusInternalServerError {
		t.Fatalf("corrupt small payload GET = %d, want 500", smallCorruptRec.Code)
	}

	// 6. Corrupt payload > 32 KiB aborts via http.ErrAbortHandler with >= 32 KiB held back!
	largeCorruptRec := httptest.NewRecorder()
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		srv.ServeHTTP(largeCorruptRec, httptest.NewRequest(http.MethodGet, "/objects/"+largeRes.Pair.OID.Hex()+"/"+strconv.FormatInt(largeRes.Pair.Size, 10), nil))
	}()
	if panicked != http.ErrAbortHandler {
		t.Fatalf("corrupt >32KiB payload panic = %v, want http.ErrAbortHandler", panicked)
	}
	if int64(largeCorruptRec.Body.Len()) > largeRes.Pair.Size-(32*1024) {
		t.Fatalf("corrupt >32KiB payload flushed %d bytes, want <= %d (32 KiB holdback)", largeCorruptRec.Body.Len(), largeRes.Pair.Size-(32*1024))
	}

	// 7. VerifyBeforeDownload: true catches > 32 KiB corruption upfront with clean 500 JSON!
	vOpts := opts
	vOpts.VerifyBeforeDownload = true
	vSrv, err := lfshttp.NewServer(vOpts)
	if err != nil {
		t.Fatal(err)
	}
	vRec := httptest.NewRecorder()
	vSrv.ServeHTTP(vRec, httptest.NewRequest(http.MethodGet, "/objects/"+largeRes.Pair.OID.Hex()+"/"+strconv.FormatInt(largeRes.Pair.Size, 10), nil))
	if vRec.Code != http.StatusInternalServerError {
		t.Fatalf("VerifyBeforeDownload corrupt >32KiB GET = %d, want 500", vRec.Code)
	}

	// 8. Custom ActionMinter returning empty Download.Href or non-zero Verify with empty Href fails closed with 500!
	badMintOpts := opts
	badMintOpts.ActionMinter = lfshttp.ActionMinterFunc(func(_ context.Context, req lfshttp.ActionMintRequest) (lfshttp.ActionMintResult, error) {
		if req.Operation == lfs.TransferDownload {
			return lfshttp.ActionMintResult{}, nil
		}
		return lfshttp.ActionMintResult{
			Upload: lfshttp.NewMintedAction(lfshttp.MintedActionSpec{Href: req.BaseEndpoint + "/up"}),
			Verify: lfshttp.NewMintedAction(lfshttp.MintedActionSpec{ExpiresIn: opt.Of(int64(60))}),
		}, nil
	})
	badMintSrv, err := lfshttp.NewServer(badMintOpts)
	if err != nil {
		t.Fatal(err)
	}
	emptyDlRec := httptest.NewRecorder()
	badMintSrv.ServeHTTP(emptyDlRec, httptest.NewRequest(
		http.MethodPost,
		"https://lfs.example.com/objects/batch",
		strings.NewReader(`{"operation":"download","objects":[{"oid":"`+smallRes.Pair.OID.Hex()+`","size":`+strconv.FormatInt(smallRes.Pair.Size, 10)+`}]}`),
	))
	if emptyDlRec.Code != http.StatusInternalServerError {
		t.Fatalf("empty Download.Href batch = %d, want 500", emptyDlRec.Code)
	}
	emptyVerRec := httptest.NewRecorder()
	badMintSrv.ServeHTTP(emptyVerRec, httptest.NewRequest(
		http.MethodPost,
		"https://lfs.example.com/objects/batch",
		strings.NewReader(`{"operation":"upload","objects":[{"oid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":12}]}`),
	))
	if emptyVerRec.Code != http.StatusInternalServerError {
		t.Fatalf("non-zero Verify with empty Href batch = %d, want 500", emptyVerRec.Code)
	}

	// 9. HEAD ignores Range headers (returns 200 OK with empty body); 0-byte Range returns 416 with Content-Range: bytes */0;
	// and default single-pass GET on 0-byte payload still invokes OpenPayload verification!
	emptyRes, err := store.UploadAvailablePayload(ctx, "repo-1", "u-1", bytes.NewReader(nil), lfs.PayloadPair{}, lfs.DefaultIOBounds(), now)
	if err != nil {
		t.Fatal(err)
	}
	headWithRangeReq := httptest.NewRequest(http.MethodHead, "/objects/"+smallRes.Pair.OID.Hex()+"/"+strconv.FormatInt(smallRes.Pair.Size, 10), nil)
	headWithRangeReq.Header.Set("Range", "bytes=999999-999999")
	headWithRangeRec := httptest.NewRecorder()
	srv.ServeHTTP(headWithRangeRec, headWithRangeReq)
	if headWithRangeRec.Code != http.StatusOK || headWithRangeRec.Body.Len() != 0 {
		t.Fatalf("HEAD with Range = (code=%d, bodyLen=%d), want (200, 0)", headWithRangeRec.Code, headWithRangeRec.Body.Len())
	}

	zeroRangeReq := httptest.NewRequest(http.MethodGet, "/objects/"+emptyRes.Pair.OID.Hex()+"/0", nil)
	zeroRangeReq.Header.Set("Range", "bytes=0-0")
	zeroRangeRec := httptest.NewRecorder()
	srv.ServeHTTP(zeroRangeRec, zeroRangeReq)
	if zeroRangeRec.Code != http.StatusRequestedRangeNotSatisfiable || zeroRangeRec.Header().Get("Content-Range") != "bytes */0" {
		t.Fatalf("GET Range on 0-byte payload = (code=%d, Content-Range=%q), want (416, \"bytes */0\")", zeroRangeRec.Code, zeroRangeRec.Header().Get("Content-Range"))
	}

	store.mu.Lock()
	store.corruptTail[emptyRes.Pair] = true
	store.mu.Unlock()
	zeroCorruptRec := httptest.NewRecorder()
	srv.ServeHTTP(zeroCorruptRec, httptest.NewRequest(http.MethodGet, "/objects/"+emptyRes.Pair.OID.Hex()+"/0", nil))
	if zeroCorruptRec.Code != http.StatusInternalServerError {
		t.Fatalf("GET on corrupted 0-byte payload = %d, want 500", zeroCorruptRec.Code)
	}

	// 10. Non-RangePayloadReader Seeker fallback detects truncated range read before committing headers (500, never truncated 206)!
	truncSrvOpts := opts
	truncSrvOpts.Payloads = &nonRangeTruncatedServerStore{base: store, pair: smallRes.Pair, shortBytes: []byte("short")}
	truncSrv, err := lfshttp.NewServer(truncSrvOpts)
	if err != nil {
		t.Fatal(err)
	}
	truncRangeReq := httptest.NewRequest(http.MethodGet, "/objects/"+smallRes.Pair.OID.Hex()+"/"+strconv.FormatInt(smallRes.Pair.Size, 10), nil)
	truncRangeReq.Header.Set("Range", "bytes=0-19")
	truncRangeRec := httptest.NewRecorder()
	truncSrv.ServeHTTP(truncRangeRec, truncRangeReq)
	if truncRangeRec.Code != http.StatusInternalServerError {
		t.Fatalf("truncated non-RangePayloadReader fallback GET = %d, want 500", truncRangeRec.Code)
	}
}

type readSeekCloser struct {
	*bytes.Reader
}

func (readSeekCloser) Close() error { return nil }

type nonRangeTruncatedServerStore struct {
	base       *memPayloadStore
	pair       lfs.PayloadPair
	shortBytes []byte
}

func (s *nonRangeTruncatedServerStore) OwningRepository() (lfs.RepositoryID, bool) {
	return s.base.OwningRepository()
}
func (s *nonRangeTruncatedServerStore) HasPayload(ctx context.Context, pair lfs.PayloadPair) (bool, error) {
	return s.base.HasPayload(ctx, pair)
}
func (s *nonRangeTruncatedServerStore) HasAvailability(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (bool, error) {
	return s.base.HasAvailability(ctx, repo, pair)
}
func (s *nonRangeTruncatedServerStore) Availability(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (lfs.AvailabilityRecord, bool, error) {
	return s.base.Availability(ctx, repo, pair)
}
func (s *nonRangeTruncatedServerStore) LookupAvailableByOID(ctx context.Context, repo lfs.RepositoryID, oid lfs.OID) (lfs.PayloadPair, bool, error) {
	return s.base.LookupAvailableByOID(ctx, repo, oid)
}
func (s *nonRangeTruncatedServerStore) UploadAvailablePayload(ctx context.Context, repo lfs.RepositoryID, uploader lfs.PrincipalID, r io.Reader, expected lfs.PayloadPair, bounds lfs.IOBounds, now time.Time) (lfs.PutPayloadResult, error) {
	return s.base.UploadAvailablePayload(ctx, repo, uploader, r, expected, bounds, now)
}
func (s *nonRangeTruncatedServerStore) OpenPayload(ctx context.Context, pair lfs.PayloadPair, bounds lfs.IOBounds) (io.ReadCloser, error) {
	if pair == s.pair {
		return readSeekCloser{Reader: bytes.NewReader(s.shortBytes)}, nil
	}
	return s.base.OpenPayload(ctx, pair, bounds)
}
