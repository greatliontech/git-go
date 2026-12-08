package http_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTusOffsetContinuationHeadPatchResumeAndAlreadyUploaded(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-tus-head",
		"REQ-lfs-transfer-tus-patch",
		"REQ-lfs-transfer-tus-response",
		"REQ-lfs-transfer-tus-resume",
		"REQ-lfs-transfer-tus-guarantee",
	)

	ctx := context.Background()
	srvStore := newMemPayloadStore()
	var tusBaseURL atomic.Value
	lfsSrv, err := lfshttp.NewServer(lfshttp.ServerOptions{
		Repo:      "repo-tus",
		Payloads:  srvStore,
		EnableTus: true,
		Bounds:    lfshttp.DefaultBounds(),
		MaxTTL:    5 * time.Minute,
		Authenticator: lfshttp.RequestAuthenticatorFunc(func(*http.Request) (lfshttp.AuthOutcome, error) {
			u, _ := tusBaseURL.Load().(string)
			return lfshttp.AuthOutcome{
				Identity: lfshttp.RequestIdentity{Repo: "repo-tus", Principal: "u1", BaseURL: u},
				Allowed:  true,
			}, nil
		}),
		Authorizer: lfs.ServerAuthorizerFunc(func(_ context.Context, _ lfs.ServerAuthRequest) (bool, error) {
			return true, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewServer(tus): %v", err)
	}

	var headCount atomic.Int32
	var patchCount atomic.Int32
	var verifyCount atomic.Int32
	var mu sync.Mutex
	var patchOffsets []string

	// Simulate an interrupted first PATCH after writing half the payload into TusUploads!
	tusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/tus/"):
			if r.Header.Get("Tus-Resumable") != lfshttp.TusProtocolVersion {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			headCount.Add(1)
		case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/tus/"):
			n := patchCount.Add(1)
			mu.Lock()
			patchOffsets = append(patchOffsets, r.Header.Get("Upload-Offset"))
			mu.Unlock()
			if n == 1 {
				// Read only first 16 bytes, forward them as a truncated stream to store partial progress, then return 503!
				prefix, _ := io.ReadAll(io.LimitReader(r.Body, 16))
				r.Body = io.NopCloser(&errAfterReader{data: prefix, err: io.ErrUnexpectedEOF})
				rec := httptest.NewRecorder()
				lfsSrv.ServeHTTP(rec, r)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		case strings.HasSuffix(r.URL.Path, "/verify"):
			verifyCount.Add(1)
		}
		lfsSrv.ServeHTTP(w, r)
	}))
	defer tusSrv.Close()
	tusBaseURL.Store(tusSrv.URL)

	srcStore := newMemPayloadStore()
	fullData := []byte("0123456789ABCDEF-remaining-tus-suffix-bytes!")
	putRes, err := srcStore.PutPayload(ctx, bytes.NewReader(fullData), lfs.DefaultPutPayloadOptions())
	if err != nil {
		t.Fatalf("PutPayload: %v", err)
	}

	cOpts := lfshttp.DefaultClientOptions()
	cOpts.Exchange.Endpoint = tusSrv.URL
	cOpts.Exchange.URLPolicy = urlpolicy.AllowAll()
	cOpts.Exchange.AllowCleartext = true
	cOpts.Exchange.Bounds.MaxRetryDelay = 0
	cOpts.OfferedAdapters = []string{"tus", "basic"}
	cli, err := lfshttp.NewClient(cOpts)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res, err := cli.UploadBatch(ctx, srcStore, []lfs.PayloadPair{putRes.Pair}, "refs/heads/main")
	if err != nil {
		t.Fatalf("UploadBatch(tus): %v", err)
	}
	if res.SelectedAdapter != "tus" || !res.Outcomes[0].Uploaded || !res.Outcomes[0].Verified {
		t.Fatalf("tus outcome = %+v (adapter=%q)", res.Outcomes[0], res.SelectedAdapter)
	}
	// Must have issued HEAD before Patch #1 (offset 0) AND repeated HEAD before Patch #2 (offset 16)!
	mu.Lock()
	gotOffsets := append([]string(nil), patchOffsets...)
	mu.Unlock()
	if headCount.Load() != 2 || patchCount.Load() != 2 || len(gotOffsets) != 2 || gotOffsets[0] != "0" || gotOffsets[1] != "16" {
		t.Fatalf("tus resume sequence head=%d patch=%d offsets=%v, want head=2 patch=2 offsets=[0 16]", headCount.Load(), patchCount.Load(), gotOffsets)
	}

	// Verify stored bytes on server match fullData!
	rc, err := srvStore.OpenPayload(ctx, putRes.Pair, lfs.DefaultIOBounds())
	if err != nil {
		t.Fatalf("srvStore.OpenPayload: %v", err)
	}
	srvBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(srvBytes, fullData) {
		t.Fatalf("tus server bytes = %q, want %q", srvBytes, fullData)
	}

	// 2. Tus HEAD reporting Upload-Offset >= size skips BOTH PATCH and verify (`REQ-lfs-transfer-tus-head`)!
	var alreadyPatchCalls, alreadyVerifyCalls atomic.Int32
	alreadySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/objects/batch"):
			resp := lfshttp.BatchResponse{
				Transfer: "tus",
				HashAlgo: "sha256",
				Objects: []lfshttp.BatchResponseObject{
					{
						Pair:         putRes.Pair,
						HasValidPair: true,
						Actions: map[string]lfshttp.WireAction{
							"upload": lfshttp.NewWireAction(lfshttp.WireActionSpec{
								Href:      "http://" + r.Host + "/tus/" + putRes.Pair.OID.Hex() + "/" + strconv.FormatInt(putRes.Pair.Size, 10),
								ExpiresIn: opt.Of(int64(300)),
							}),
							"verify": lfshttp.NewWireAction(lfshttp.WireActionSpec{
								Href:      "http://" + r.Host + "/verify",
								ExpiresIn: opt.Of(int64(300)),
							}),
						},
					},
				},
			}
			b, _ := lfshttp.EncodeBatchResponse(resp)
			w.Header().Set("Content-Type", lfshttp.MediaTypeLFSJSON)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(b)
		case r.Method == http.MethodHead:
			w.Header().Set("Upload-Offset", strconv.FormatInt(putRes.Pair.Size, 10))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPatch:
			alreadyPatchCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/verify"):
			alreadyVerifyCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer alreadySrv.Close()

	aOpts := cOpts
	aOpts.Exchange.Endpoint = alreadySrv.URL
	aCli, _ := lfshttp.NewClient(aOpts)
	aRes, err := aCli.UploadBatch(ctx, srcStore, []lfs.PayloadPair{putRes.Pair}, "refs/heads/main")
	if err != nil {
		t.Fatalf("UploadBatch(already at offset=size): %v", err)
	}
	if !aRes.Outcomes[0].SkippedExisting || alreadyPatchCalls.Load() != 0 || alreadyVerifyCalls.Load() != 0 {
		t.Fatalf("expected SkippedExisting with 0 PATCH and 0 verify calls, got %+v patch=%d verify=%d", aRes.Outcomes[0], alreadyPatchCalls.Load(), alreadyVerifyCalls.Load())
	}

	// 3. Bounded MemoryTusUploadStore enforces MaxTotalBytes, MaxActiveUploads, Abort, and PruneExpired.
	boundedTus, err := lfshttp.NewMemoryTusUploadStoreWithOptions(lfshttp.MemoryTusOptions{
		MaxTotalBytes:    10,
		MaxActiveUploads: 1,
		IdleTTL:          time.Minute,
	})
	if err != nil {
		t.Fatalf("NewMemoryTusUploadStoreWithOptions: %v", err)
	}
	p1, _ := lfs.HashBytes([]byte("0123456789"))
	p2, _ := lfs.HashBytes([]byte("abcdefghij"))
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if _, _, _, err := boundedTus.AppendAndMaybePublish(ctx, "repo-tus", "u1", p1, 0, bytes.NewReader([]byte("01234")), lfs.DefaultIOBounds(), srvStore, t0); err != nil {
		t.Fatalf("boundedTus stage p1: %v", err)
	}
	// Second concurrent upload exceeds MaxActiveUploads=1 while p1 is still within IdleTTL!
	if _, _, _, err := boundedTus.AppendAndMaybePublish(ctx, "repo-tus", "u1", p2, 0, bytes.NewReader([]byte("a")), lfs.DefaultIOBounds(), srvStore, t0.Add(10*time.Second)); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("boundedTus MaxActiveUploads = %v, want ErrLimitExceeded", err)
	}
	// Advancing past IdleTTL lazily evicts p1 and admits p2!
	if _, _, _, err := boundedTus.AppendAndMaybePublish(ctx, "repo-tus", "u1", p2, 0, bytes.NewReader([]byte("abcdef")), lfs.DefaultIOBounds(), srvStore, t0.Add(2*time.Minute)); err != nil {
		t.Fatalf("boundedTus lazy TTL eviction: %v", err)
	}
	// Abort removes p2; staging 11 bytes on a 12-byte pair exceeds MaxTotalBytes=10!
	if err := boundedTus.Abort(ctx, "repo-tus", p2); err != nil {
		t.Fatalf("boundedTus Abort: %v", err)
	}
	pLarge, _ := lfs.HashBytes([]byte("0123456789AB"))
	if _, _, _, err := boundedTus.AppendAndMaybePublish(ctx, "repo-tus", "u1", pLarge, 0, bytes.NewReader([]byte("0123456789A")), lfs.DefaultIOBounds(), srvStore, t0.Add(3*time.Minute)); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("boundedTus MaxTotalBytes = %v, want ErrLimitExceeded", err)
	}
	if _, err := boundedTus.PruneExpired(ctx, t0.Add(10*time.Minute)); err != nil {
		t.Fatalf("boundedTus PruneExpired: %v", err)
	}

	// Stalled PATCH on memoryTusUploadStore enforces bounds.IdleTimeout while retaining pre-stall bytes and releasing active lock!
	prStall, pwStall := io.Pipe()
	defer func() {
		_ = pwStall.Close()
		_ = prStall.Close()
	}()
	var wgStall sync.WaitGroup
	defer wgStall.Wait()
	wgStall.Add(1)
	go func() {
		defer wgStall.Done()
		_, _ = pwStall.Write([]byte("0123"))
	}()
	shortIdle := lfs.DefaultIOBounds()
	shortIdle.IdleTimeout = 25 * time.Millisecond
	stallOff, _, stallConflict, stallErr := boundedTus.AppendAndMaybePublish(ctx, "repo-tus", "u1", p1, 0, prStall, shortIdle, srvStore, t0.Add(11*time.Minute))
	if !errors.Is(stallErr, lfs.ErrLimitExceeded) || stallConflict || stallOff != 4 {
		t.Fatalf("stalled memory tus PATCH = (off=%d, conflict=%v, err=%v), want (4, false, ErrLimitExceeded)", stallOff, stallConflict, stallErr)
	}
	if gotOff, oErr := boundedTus.CurrentOffset(ctx, "repo-tus", p1); oErr != nil || gotOff != 4 {
		t.Fatalf("CurrentOffset after stalled memory PATCH = (%d, %v), want (4, nil)", gotOff, oErr)
	}

	// Server.ServeHTTP PATCH with stalled *io.PipeReader body over ResponseRecorder closes pipe and returns 413!
	idleSrvOpts := lfshttp.DefaultServerOptions()
	idleSrvOpts.Repo = "repo-tus"
	idleSrvOpts.Principal = "u1"
	idleSrvOpts.Payloads = srvStore
	idleSrvOpts.EnableTus = true
	idleSrvOpts.Bounds.PayloadBounds.IdleTimeout = 25 * time.Millisecond
	idleSrvOpts.Authorizer = lfs.ServerAuthorizerFunc(func(context.Context, lfs.ServerAuthRequest) (bool, error) {
		return true, nil
	})
	idleSrv, err := lfshttp.NewServer(idleSrvOpts)
	if err != nil {
		t.Fatalf("NewServer(idleSrv): %v", err)
	}
	prHTTP, pwHTTP := io.Pipe()
	defer func() {
		_ = pwHTTP.Close()
		_ = prHTTP.Close()
	}()
	var wgHTTP sync.WaitGroup
	defer wgHTTP.Wait()
	wgHTTP.Add(1)
	go func() {
		defer wgHTTP.Done()
		_, _ = pwHTTP.Write([]byte("01"))
	}()
	patchReq := httptest.NewRequest(http.MethodPatch, "/tus/"+p1.OID.Hex()+"/10", nil)
	patchReq.Body = prHTTP
	patchReq.Header.Set("Tus-Resumable", lfshttp.TusProtocolVersion)
	patchReq.Header.Set("Content-Type", lfshttp.MediaTypeTusOffsetStream)
	patchReq.Header.Set("Upload-Offset", "0")
	patchRec := httptest.NewRecorder()
	idleSrv.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("ServeHTTP stalled tus PATCH = %d, want 413", patchRec.Code)
	}
}

type errAfterReader struct {
	data []byte
	pos  int
	err  error
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, r.err
}

func TestRapidParseTusUploadOffset(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-lfs-transfer-tus-head")

	rapid.Check(t, func(rt *rapid.T) {
		valid := rapid.Bool().Draw(rt, "valid")
		h := make(http.Header)
		if valid {
			off := rapid.Int64Range(0, 1<<50).Draw(rt, "offset")
			h.Set("Upload-Offset", strconv.FormatInt(off, 10))
			got, err := lfshttp.ParseTusUploadOffset("tus", "https://example.com/tus", h)
			if err != nil || got != off {
				rt.Fatalf("ParseTusUploadOffset(%d) = (%d, %v)", off, got, err)
			}
		} else {
			bad := rapid.SampledFrom([]string{"", "-1", "+5", "12abc", "99999999999999999999999999"}).Draw(rt, "bad")
			if bad != "" {
				h.Set("Upload-Offset", bad)
			}
			if _, err := lfshttp.ParseTusUploadOffset("tus", "https://example.com/tus", h); !errors.Is(err, lfs.ErrEndpointUnavailable) {
				rt.Fatalf("ParseTusUploadOffset(%q) = %v, want ErrEndpointUnavailable", bad, err)
			}
		}
	})
}
