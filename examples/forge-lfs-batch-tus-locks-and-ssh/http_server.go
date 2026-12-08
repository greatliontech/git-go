package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	lfsssh "github.com/greatliontech/git-go/lfs/ssh"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

type lfsHTTPServer struct {
	ln               net.Listener
	srv              *http.Server
	wg               sync.WaitGroup
	repanickedAborts atomic.Int32
}

func (s *lfsHTTPServer) BaseURL() string {
	return "http://" + s.ln.Addr().String()
}

func (s *lfsHTTPServer) AbortRepanicCount() int32 {
	return s.repanickedAborts.Load()
}

func (s *lfsHTTPServer) Close() {
	_ = s.srv.Close()
	_ = s.ln.Close()
	s.wg.Wait()
}

// startLFSHTTPServer wires lfs/http Batch, streaming object downloads, resumable
// tus.io uploads, and File Locking endpoints behind abort-safe recovery middleware.
func startLFSHTTPServer(stores *lfsStores, auth *lfsAuth) (*lfsHTTPServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &lfsHTTPServer{ln: ln}
	auth.publicBaseURL = s.BaseURL()

	reqAuth := auth.httpAuthenticator()

	srvOpts := lfshttp.DefaultServerOptions()
	srvOpts.BaseURL = s.BaseURL()
	srvOpts.Authenticator = reqAuth
	srvOpts.Payloads = stores.payloads
	srvOpts.TusUploads = stores.tusStore
	srvOpts.EnableTus = true
	// Single-pass streaming mode holds back the first 32 KiB to catch early errors
	// before sending HTTP 200, then streams directly while hashing the payload.
	srvOpts.VerifyBeforeDownload = false
	srvOpts.Authorizer = auth.serverAuthorizer()
	srvOpts.ActionMinter = auth.httpActionMinter()
	srvOpts.ActionValidator = auth.httpActionValidator()

	batchSrv, err := lfshttp.NewServer(srvOpts)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}

	lockOpts := lfshttp.DefaultLockServerOptions()
	lockOpts.Authenticator = reqAuth
	lockOpts.Locks = stores.lockStore
	lockOpts.Authorizer = auth.lockAuthorizer()
	lockSrv, err := lfshttp.NewLockServer(lockOpts)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}

	// Recovery middleware MUST re-panic http.ErrAbortHandler so net/http tears down
	// the connection mid-stream when a payload fails SHA-256 verification after 200 OK.
	safeMiddleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					if rec == http.ErrAbortHandler {
						s.repanickedAborts.Add(1)
						panic(http.ErrAbortHandler)
					}
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}

	combinedHandler := safeMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		esc := strings.TrimRight(r.URL.EscapedPath(), "/")
		if strings.HasSuffix(esc, "/locks") ||
			strings.HasSuffix(esc, "/locks/verify") ||
			(strings.Contains(esc, "/locks/") && strings.HasSuffix(esc, "/unlock")) {
			lockSrv.ServeHTTP(w, r)
			return
		}
		batchSrv.ServeHTTP(w, r)
	}))

	s.srv = &http.Server{Handler: combinedHandler}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		_ = s.srv.Serve(s.ln)
	}()
	return s, nil
}

// newHybridHTTPExchangeOptions configures HTTP LFS clients to acquire Bearer
// tokens on demand via SSH git-lfs-authenticate.
func newHybridHTTPExchangeOptions(
	publicBaseURL string,
	sshAddr transport.Address,
	sshOpener transport.SSHCommandOpener,
) lfshttp.ExchangeOptions {
	hybridProvider := lfs.HybridTokenAcquireFunc(func(aCtx context.Context, _ string, op lfs.TransferOperation, _ time.Time) (lfs.HybridToken, error) {
		aOpts := lfsssh.DefaultAuthenticateOptions()
		aOpts.Address = sshAddr
		aOpts.UserInitiated = true
		aOpts.Operation = op
		aOpts.Opener = sshOpener
		aOpts.URLPolicy = urlpolicy.AllowAll()
		aOpts.HTTPSchemePolicy = transport.SchemePolicyFunc(func(req transport.SchemeCheckRequest) bool {
			return req.Scheme == "http" || req.Scheme == "https"
		})
		return lfsssh.Authenticate(aCtx, aOpts)
	})

	exOpts := lfshttp.DefaultExchangeOptions()
	exOpts.Endpoint = fmt.Sprintf("%s/%s/info/lfs", publicBaseURL, lfsRepoName)
	exOpts.UserInitiated = true
	exOpts.AllowCleartext = true
	exOpts.URLPolicy = urlpolicy.AllowAll()
	exOpts.HybridSSHTokens = hybridProvider
	return exOpts
}

// exerciseBasicAndRangeHTTP uploads a 64 KiB payload (larger than the 32 KiB
// streaming holdback window), downloads it back, and verifies a 206 Range request.
func exerciseBasicAndRangeHTTP(
	ctx context.Context,
	stores *lfsStores,
	auth *lfsAuth,
	publicBaseURL string,
	baseExOpts lfshttp.ExchangeOptions,
) (lfs.PayloadPair, int, int, error) {
	basicData := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 65,536 bytes
	basicPair, err := seedClientPayload(ctx, stores.clientUpload, basicData)
	if err != nil {
		return lfs.PayloadPair{}, 0, 0, err
	}

	cliOpts := lfshttp.DefaultClientOptions()
	cliOpts.Exchange = baseExOpts
	cliOpts.OfferedAdapters = []string{"basic"}
	cli, err := lfshttp.NewClient(cliOpts)
	if err != nil {
		return lfs.PayloadPair{}, 0, 0, err
	}
	if _, err := cli.UploadBatch(ctx, stores.clientUpload, []lfs.PayloadPair{basicPair}, "refs/heads/main"); err != nil {
		return lfs.PayloadPair{}, 0, 0, fmt.Errorf("HTTP basic upload: %w", err)
	}
	if _, err := cli.DownloadBatch(ctx, stores.clientDownload, []lfs.PayloadPair{basicPair}, "refs/heads/main"); err != nil {
		return lfs.PayloadPair{}, 0, 0, fmt.Errorf("HTTP single-pass download: %w", err)
	}

	dlTok := auth.signActionToken(auth.repoID, auth.aliceID, lfs.TransferDownload, basicPair, time.Now().Add(5*time.Minute).Unix())
	rangeReq, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/%s/info/lfs/objects/%s/%d", publicBaseURL, lfsRepoName, basicPair.OID.Hex(), basicPair.Size), nil)
	if err != nil {
		return lfs.PayloadPair{}, 0, 0, err
	}
	rangeReq.Header.Set("Authorization", "Bearer "+dlTok)
	rangeReq.Header.Set("Range", "bytes=16-47")

	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		return lfs.PayloadPair{}, 0, 0, err
	}
	rangeBody, err := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if err != nil {
		return lfs.PayloadPair{}, 0, 0, err
	}
	if rangeResp.StatusCode != http.StatusPartialContent || !bytes.Equal(rangeBody, basicData[16:48]) {
		return lfs.PayloadPair{}, 0, 0, fmt.Errorf("HTTP Range GET status=%d len=%d, want 206 and exact 32 bytes", rangeResp.StatusCode, len(rangeBody))
	}
	return basicPair, rangeResp.StatusCode, len(rangeBody), nil
}

// exerciseMidStreamCorruption corrupts a stored 64 KiB object past the 32 KiB
// holdback window and verifies the server aborts the stream via http.ErrAbortHandler.
func exerciseMidStreamCorruption(
	ctx context.Context,
	stores *lfsStores,
	auth *lfsAuth,
	httpSrv *lfsHTTPServer,
	baseExOpts lfshttp.ExchangeOptions,
) error {
	corruptSrcData := bytes.Repeat([]byte("fedcba9876543210"), 4096) // 65,536 bytes
	corruptPair, err := seedAndTamperServerPayload(ctx, stores, auth.repoID, auth.aliceID, corruptSrcData, 60000)
	if err != nil {
		return err
	}

	noRetryOpts := lfshttp.DefaultClientOptions()
	noRetryOpts.Exchange = baseExOpts
	noRetryOpts.Exchange.Bounds.MaxRetries = 0
	noRetryOpts.OfferedAdapters = []string{"basic"}
	noRetryCli, err := lfshttp.NewClient(noRetryOpts)
	if err != nil {
		return err
	}
	if _, err := noRetryCli.DownloadBatch(ctx, stores.clientDownload, []lfs.PayloadPair{corruptPair}, "refs/heads/main"); err == nil {
		return errors.New("expected mid-stream corrupt download to fail")
	}
	if httpSrv.AbortRepanicCount() < 1 {
		return fmt.Errorf("expected safeMiddleware to re-panic http.ErrAbortHandler, count=%d", httpSrv.AbortRepanicCount())
	}
	return nil
}

// exerciseResumableTus stages the first 4096 bytes of a payload directly via PATCH,
// then lets lfshttp.Client negotiate "tus" and resume via HEAD + PATCH.
func exerciseResumableTus(
	ctx context.Context,
	stores *lfsStores,
	auth *lfsAuth,
	publicBaseURL string,
	baseExOpts lfshttp.ExchangeOptions,
) (int64, string, error) {
	tusData := bytes.Repeat([]byte("tus-resumable-chunk-payload!"), 512) // 14,336 bytes
	tusPair, err := seedClientPayload(ctx, stores.clientUpload, tusData)
	if err != nil {
		return 0, "", err
	}

	tusTok := auth.signActionToken(auth.repoID, auth.aliceID, lfs.TransferUpload, tusPair, time.Now().Add(5*time.Minute).Unix())
	tusURL := fmt.Sprintf("%s/%s/info/lfs/tus/%s/%d", publicBaseURL, lfsRepoName, tusPair.OID.Hex(), tusPair.Size)
	partialReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, tusURL, bytes.NewReader(tusData[:4096]))
	if err != nil {
		return 0, "", err
	}
	partialReq.Header.Set("Authorization", "Bearer "+tusTok)
	partialReq.Header.Set("Tus-Resumable", "1.0.0")
	partialReq.Header.Set("Upload-Offset", "0")
	partialReq.Header.Set("Content-Type", "application/offset+octet-stream")

	partialResp, err := http.DefaultClient.Do(partialReq)
	if err != nil {
		return 0, "", err
	}
	_ = partialResp.Body.Close()
	if partialResp.StatusCode != http.StatusNoContent {
		return 0, "", fmt.Errorf("partial tus PATCH status = %d, want 204", partialResp.StatusCode)
	}

	stagedOffset, err := stores.tusStore.CurrentOffset(ctx, auth.repoID, tusPair)
	if err != nil || stagedOffset != 4096 {
		return 0, "", fmt.Errorf("expected staged tus offset 4096, got %d (err=%v)", stagedOffset, err)
	}

	// Offering "tus" ahead of "basic" makes the client query HEAD for Upload-Offset: 4096
	// and stream only the remaining 10,240 bytes.
	tusCliOpts := lfshttp.DefaultClientOptions()
	tusCliOpts.Exchange = baseExOpts
	tusCliOpts.OfferedAdapters = []string{"tus", "basic"}
	tusCli, err := lfshttp.NewClient(tusCliOpts)
	if err != nil {
		return 0, "", err
	}
	tusRes, err := tusCli.UploadBatch(ctx, stores.clientUpload, []lfs.PayloadPair{tusPair}, "refs/heads/main")
	if err != nil {
		return 0, "", fmt.Errorf("tus resumed UploadBatch: %w", err)
	}
	if tusRes.SelectedAdapter != "tus" {
		return 0, "", fmt.Errorf("expected selected adapter tus, got %q", tusRes.SelectedAdapter)
	}
	return stagedOffset, tusRes.SelectedAdapter, nil
}

// exerciseHTTPLocks creates a file lock, confirms duplicate lock creation returns
// lfs.ErrLockHeld, and releases the lock.
func exerciseHTTPLocks(ctx context.Context, baseExOpts lfshttp.ExchangeOptions) (string, error) {
	lockCliOpts := lfshttp.DefaultLockClientOptions()
	lockCliOpts.Exchange = baseExOpts
	lockCli, err := lfshttp.NewLockClient(lockCliOpts)
	if err != nil {
		return "", err
	}
	createdLock, err := lockCli.Create(ctx, "assets/hero.psd", "refs/heads/main")
	if err != nil {
		return "", fmt.Errorf("HTTP lock create: %w", err)
	}
	if _, dupErr := lockCli.Create(ctx, "assets/hero.psd", "refs/heads/main"); !errors.Is(dupErr, lfs.ErrLockHeld) {
		return "", fmt.Errorf("expected ErrLockHeld on duplicate lock, got %v", dupErr)
	}
	if _, err := lockCli.Unlock(ctx, createdLock.ID, false, "refs/heads/main"); err != nil {
		return "", fmt.Errorf("HTTP lock unlock: %w", err)
	}
	return createdLock.Path, nil
}
