package lfs_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lfs"
	lfsagent "github.com/greatliontech/git-go/lfs/agent"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	lfsssh "github.com/greatliontech/git-go/lfs/ssh"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pktline"
	plfs "github.com/greatliontech/git-go/porcelain/lfs"
	"github.com/greatliontech/git-go/stores/lfs/fs"
	"github.com/greatliontech/git-go/stores/lfs/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestUploadBeforePushAndFetchPayloadsWorkflows(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-adapters",
		"REQ-lfs-transfer-indirect-url",
		"REQ-lfs-transfer-agent-permission",
		"REQ-lfs-transfer-agent-destination",
		"REQ-lfs-transfer-agent-upload-path",
		"REQ-lfs-transfer-agent-download-path",
		"REQ-lfs-transfer-agent-upload-complete",
		"REQ-lfs-transfer-action-expiry",
		"REQ-lfs-transfer-ssh-selection",
		"REQ-lfs-transfer-lock-settings",
		"REQ-lfs-transfer-pre-push-missing",
		"REQ-lfs-transfer-incomplete-push-result",
		"REQ-lfs-transfer-pre-push-guarantee",
		"REQ-lfs-transfer-fetch-separate",
		"REQ-lfs-transfer-precedence",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	localStore, err := lfsfs.Open(context.Background(), filepath.Join(t.TempDir(), "local-lfs"), lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = localStore.Close() }()

	payloadData := []byte("workflow-verified-payload-bytes-0123456789")
	putLocal, err := localStore.PutPayload(ctx, bytes.NewReader(payloadData), lfs.DefaultPutPayloadOptions())
	if err != nil {
		t.Fatal(err)
	}
	missingOID, _ := lfs.ParseOID(strings.Repeat("8", 64))

	// 1. Upfront local option & pair validation precedes canceledCtx (`REQ-lfs-transfer-precedence`).
	if _, err := plfs.UploadBeforePush(canceledCtx, nil, nil, plfs.DefaultUploadBeforePushOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("UploadBeforePush(nil src, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	badUBPBounds := plfs.DefaultUploadBeforePushOptions()
	badUBPBounds.Bounds.Concurrency = -1
	if _, err := plfs.UploadBeforePush(canceledCtx, localStore, nil, badUBPBounds); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("UploadBeforePush(negative Concurrency, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	conflictCands := []lfs.PointerCandidate{
		{Path: "a.bin", Pair: putLocal.Pair},
		{Path: "b.bin", Pair: lfs.PayloadPair{OID: putLocal.Pair.OID, Size: putLocal.Pair.Size + 5}},
	}
	if _, err := plfs.UploadBeforePush(canceledCtx, localStore, conflictCands, plfs.DefaultUploadBeforePushOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("UploadBeforePush(conflicting pairs, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := plfs.FetchPayloads(canceledCtx, nil, nil, plfs.DefaultFetchPayloadsOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("FetchPayloads(nil dst, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := plfs.FetchPayloads(canceledCtx, localStore, conflictCands, plfs.DefaultFetchPayloadsOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("FetchPayloads(conflicting pairs, canceledCtx) = %v, want ErrInvalidOptions", err)
	}

	// 2. Pure-SSH URLPolicy deny-by-default & `SSHTransferNegotiate` fallback before mutation!
	sshAddr, err := transport.ParseAddress("git@ssh.example.com:org/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	sshEp := lfs.Endpoint{
		Remote:     "origin",
		Endpoint:   "https://ssh.example.com/org/repo.git/info/lfs",
		SSHAddress: sshAddr.Raw(),
		Origin:     urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Key: "remote.origin.url"},
	}
	var openerCalled atomic.Bool
	noopOpener := transport.SSHCommandOpenerFunc(func(_ context.Context, _ transport.SSHCommandRequest) (transport.Conversation, error) {
		openerCalled.Store(true)
		return nil, errors.New("ssh unavailable before mutation")
	})

	sshUBP := plfs.DefaultUploadBeforePushOptions()
	sshUBP.Endpoint = sshEp
	sshUBP.SSHTransfer = lfs.SSHTransferAlways
	sshUBP.SSHOpener = noopOpener
	// DefaultUploadBeforePushOptions leaves URLPolicy == nil, which refuses indirect SSH before calling opener!
	if _, err := plfs.UploadBeforePush(ctx, localStore, []lfs.PointerCandidate{{Path: "a.bin", Pair: putLocal.Pair}}, sshUBP); !errors.Is(err, urlpolicy.ErrURLRefused) || openerCalled.Load() {
		t.Fatalf("UploadBeforePush(SSH nil URLPolicy) = %v (openerCalled=%v), want ErrURLRefused", err, openerCalled.Load())
	}

	sshFP := plfs.DefaultFetchPayloadsOptions()
	sshFP.Endpoint = sshEp
	sshFP.SSHTransfer = lfs.SSHTransferAlways
	sshFP.SSHOpener = noopOpener
	if _, err := plfs.FetchPayloads(ctx, localStore, []lfs.PointerCandidate{{Path: "a.bin", Pair: lfs.PayloadPair{OID: missingOID, Size: 16}}}, sshFP); !errors.Is(err, urlpolicy.ErrURLRefused) || openerCalled.Load() {
		t.Fatalf("FetchPayloads(SSH nil URLPolicy) = %v (openerCalled=%v), want ErrURLRefused", err, openerCalled.Load())
	}

	// 3. HTTP `UploadBeforePush` & `FetchPayloads` (lock verification, single Batch round-trip, Tus, actionless missing-locally, AllowIncompletePush, and Selection filtering without UseSelection)!
	srvStore := lfsmem.New(lfsmem.DefaultOptions())

	alreadyRemoteBytes := []byte("already-on-remote-server-even-though-missing-locally")
	alreadyPut, err := srvStore.PutPayload(ctx, bytes.NewReader(alreadyRemoteBytes), lfs.PutPayloadOptions{
		Bounds:             lfs.DefaultIOBounds(),
		Repo:               lfs.NewRepositoryID("repo-1"),
		Uploader:           lfs.NewPrincipalID("alice"),
		RecordAvailability: true,
		Now:                time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}

	var batchCalls atomic.Int32
	var locksSupported atomic.Bool
	var forceCustomAgent atomic.Bool
	var customAgentExpiresAt atomic.Value // string
	customAgentExpiresAt.Store("1970-01-01T00:01:00Z")

	mux := http.NewServeMux()
	tsHTTP := httptest.NewUnstartedServer(mux)
	tsHTTP.Start()
	defer tsHTTP.Close()

	httpServer, err := lfshttp.NewServer(lfshttp.ServerOptions{
		Repo:       lfs.NewRepositoryID("repo-1"),
		Principal:  lfs.NewPrincipalID("alice"),
		BaseURL:    tsHTTP.URL,
		Payloads:   srvStore,
		TusUploads: lfshttp.NewMemoryTusUploadStore(),
		EnableTus:  true,
		Bounds:     lfshttp.DefaultBounds(),
		MaxTTL:     5 * time.Minute,
		Authorizer: lfs.ServerAuthorizerFunc(func(context.Context, lfs.ServerAuthRequest) (bool, error) {
			return true, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	mux.HandleFunc("/locks/verify", func(w http.ResponseWriter, _ *http.Request) {
		if !locksSupported.Load() {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"locks unsupported"}`))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
		_, _ = w.Write([]byte(`{"ours":[],"theirs":[{"id":"lk-9","path":"locked/file.bin","locked_at":"2026-05-01T00:00:00Z","owner":{"name":"Bob"}}]}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/objects/batch") {
			batchCalls.Add(1)
			if forceCustomAgent.Load() {
				rawReq, _ := io.ReadAll(r.Body)
				req, dErr := lfshttp.DecodeBatchRequest(rawReq)
				if dErr != nil {
					w.WriteHeader(http.StatusUnprocessableEntity)
					return
				}
				expRaw := customAgentExpiresAt.Load().(string)
				expTime, _ := time.Parse(time.RFC3339, expRaw)
				objs := make([]lfshttp.BatchResponseObject, len(req.RawObjects))
				for i, ro := range req.RawObjects {
					oid, _ := lfs.ParseOID(ro.OID)
					p := lfs.PayloadPair{OID: oid, Size: ro.Size}
					actKey := "download"
					if req.Operation == lfs.TransferUpload {
						actKey = "upload"
					}
					objs[i] = lfshttp.BatchResponseObject{
						OID:          ro.OID,
						Pair:         p,
						HasValidPair: true,
						Actions: map[string]lfshttp.WireAction{
							actKey: {
								Href:         tsHTTP.URL + "/custom/" + ro.OID,
								ExpiresAt:    expTime,
								RawExpiresAt: expRaw,
								HasExpiry:    true,
							},
						},
					}
				}
				body, _ := lfshttp.EncodeBatchResponse(lfshttp.BatchResponse{
					Transfer: "S3Agent",
					HashAlgo: "sha256",
					Objects:  objs,
				})
				w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(body)
				return
			}
		}
		httpServer.ServeHTTP(w, r)
	})

	cOpts := lfshttp.DefaultClientOptions()
	cOpts.Exchange.Endpoint = tsHTTP.URL
	cOpts.Exchange.URLPolicy = urlpolicy.AllowAll()
	cOpts.Exchange.AllowCleartext = true
	cOpts.OfferedAdapters = []string{"tus", "basic"}
	httpCli, err := lfshttp.NewClient(cOpts)
	if err != nil {
		t.Fatal(err)
	}
	lockCli, err := lfshttp.NewLockClientWithEngine(httpCli.Engine())
	if err != nil {
		t.Fatal(err)
	}

	emptyLocal := lfsmem.New(lfsmem.DefaultOptions())

	// Case A: Actionless server-present payload missing locally succeeds in 1 Batch call + `LocksVerifyDiscover` records 404 without failing!
	ubpOpts := plfs.DefaultUploadBeforePushOptions()
	ubpOpts.Endpoint = lfs.Endpoint{Endpoint: tsHTTP.URL}
	ubpOpts.TusTransfers = true
	ubpOpts.LocksVerify = lfs.LocksVerifyDiscover
	ubpOpts.HTTPClient = httpCli
	ubpOpts.LockClient = lockCli

	batchCalls.Store(0)
	ubpRes, err := plfs.UploadBeforePush(ctx, emptyLocal, []lfs.PointerCandidate{{Path: "assets/already.bin", Pair: alreadyPut.Pair}}, ubpOpts)
	if err != nil || !ubpRes.ProceedToGitPush || ubpRes.LockOutcome.Supported || ubpRes.LockOutcome.DiscoveryErr == nil {
		t.Fatalf("UploadBeforePush(actionless locally-missing) = (%+v, %v)", ubpRes, err)
	}
	if got := batchCalls.Load(); got != 1 {
		t.Fatalf("UploadBeforePush(actionless) issued %d batch requests, want 1", got)
	}

	// Case B: `LocksVerifyRequired` fails when lock endpoint returns 404; when locks are supported, conflicting `theirs` lock fails as `ErrLockHeld`!
	reqLockOpts := ubpOpts
	reqLockOpts.LocksVerify = lfs.LocksVerifyRequired
	if reqRes, reqErr := plfs.UploadBeforePush(ctx, emptyLocal, []lfs.PointerCandidate{{Path: "assets/already.bin", Pair: alreadyPut.Pair}}, reqLockOpts); reqErr == nil || reqRes.ProceedToGitPush {
		t.Fatalf("UploadBeforePush(LocksVerifyRequired on 404) = (%+v, %v), want failure", reqRes, reqErr)
	}
	locksSupported.Store(true)
	if heldRes, heldErr := plfs.UploadBeforePush(ctx, localStore, []lfs.PointerCandidate{{Path: "locked/file.bin", Pair: putLocal.Pair}}, ubpOpts); !errors.Is(heldErr, lfs.ErrLockHeld) || heldRes.ProceedToGitPush {
		t.Fatalf("UploadBeforePush(conflicting theirs lock) = (%+v, %v), want ErrLockHeld", heldRes, heldErr)
	}
	locksSupported.Store(false)

	// Case C: `SSHTransferNegotiate` falls back to HTTP Tus upload when pure-SSH fails before mutation!
	batchCalls.Store(0)
	openerCalled.Store(false)
	negUBP := ubpOpts
	negUBP.Endpoint = sshEp
	negUBP.Endpoint.Endpoint = tsHTTP.URL
	negUBP.SSHTransfer = lfs.SSHTransferNegotiate
	negUBP.SSHOpener = noopOpener
	negUBP.URLPolicy = urlpolicy.AllowAll()
	tusRes, tusErr := plfs.UploadBeforePush(ctx, localStore, []lfs.PointerCandidate{{Path: "assets/new-tus.bin", Pair: putLocal.Pair}}, negUBP)
	if tusErr != nil || !tusRes.ProceedToGitPush || !openerCalled.Load() || len(tusRes.Outcomes) != 1 || tusRes.Outcomes[0].Adapter != "tus" || !tusRes.Outcomes[0].Uploaded {
		t.Fatalf("UploadBeforePush(SSH negotiate -> HTTP tus) = (%+v, %v, openerCalled=%v)", tusRes, tusErr, openerCalled.Load())
	}
	if got := batchCalls.Load(); got != 1 {
		t.Fatalf("UploadBeforePush(tus) issued %d batch requests, want 1", got)
	}

	// Case D: Locally missing payload NOT on server fails when AllowIncompletePush=false, and records IncompletePushFinding when AllowIncompletePush=true!
	trulyMissingPair := lfs.PayloadPair{OID: missingOID, Size: 32}
	if failRes, failErr := plfs.UploadBeforePush(ctx, emptyLocal, []lfs.PointerCandidate{{Path: "assets/missing.bin", Pair: trulyMissingPair}}, ubpOpts); !errors.Is(failErr, lfs.ErrPayloadMissing) || failRes.ProceedToGitPush {
		t.Fatalf("UploadBeforePush(AllowIncompletePush=false) = (%+v, %v), want ErrPayloadMissing", failRes, failErr)
	}
	incOpts := ubpOpts
	incOpts.AllowIncompletePush = true
	incRes, incErr := plfs.UploadBeforePush(ctx, emptyLocal, []lfs.PointerCandidate{{Path: "assets/missing.bin", Pair: trulyMissingPair}}, incOpts)
	if incErr != nil || !incRes.ProceedToGitPush || len(incRes.IncompleteFindings) != 1 || incRes.IncompleteFindings[0].Path != "assets/missing.bin" {
		t.Fatalf("UploadBeforePush(AllowIncompletePush=true) = (%+v, %v)", incRes, incErr)
	}

	// Case E: `FetchPayloads` filters candidate paths directly via `Selection` (no `UseSelection` flag!) and downloads into narrow 1-method `PayloadWriter`!
	batchCalls.Store(0)
	narrowWriter := &narrowMapWriter{}
	fpOpts := plfs.DefaultFetchPayloadsOptions()
	fpOpts.Selection = lfs.PathSelection{
		Include: []pattern.Matcher{
			pattern.Func(func(p string) bool { return strings.HasPrefix(p, "assets/") }),
		},
	}
	fpOpts.Endpoint = lfs.Endpoint{Endpoint: tsHTTP.URL}
	fpOpts.HTTPClient = httpCli
	fpRes, fpErr := plfs.FetchPayloads(ctx, narrowWriter, []lfs.PointerCandidate{
		{Path: "docs/excluded.bin", Pair: putLocal.Pair},
		{Path: "assets/already.bin", Pair: alreadyPut.Pair},
	}, fpOpts)
	if fpErr != nil || len(fpRes.Outcomes) != 1 || !fpRes.Outcomes[0].Downloaded {
		t.Fatalf("FetchPayloads(Selection + narrow 1-method PayloadWriter) = (%+v, %v)", fpRes, fpErr)
	}
	if _, hadExcluded := narrowWriter.data[putLocal.Pair]; hadExcluded || !bytes.Equal(narrowWriter.data[alreadyPut.Pair], alreadyRemoteBytes) {
		t.Fatalf("FetchPayloads selection mismatch: %v", narrowWriter.data)
	}
	if got := batchCalls.Load(); got != 1 {
		t.Fatalf("FetchPayloads issued %d batch requests, want 1", got)
	}

	// Case F: Standalone-file `UploadBeforePush` over narrow `PayloadReader + PayloadFileBorrower`!
	remoteBareDir := filepath.Join(t.TempDir(), "remote-bare.git")
	initBare := gitdir.DefaultInitOptions()
	initBare.Bare = true
	remoteRepo, err := gitdir.Init(ctx, remoteBareDir, initBare)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(remoteRepo)

	var borrowCalled atomic.Bool
	narrowBorrower := &readerBorrowerOnly{
		reader:   localStore,
		onBorrow: func() { borrowCalled.Store(true) },
	}
	sfUBP := plfs.DefaultUploadBeforePushOptions()
	sfUBP.Endpoint = lfs.Endpoint{
		Remote:         "origin",
		Endpoint:       "file://" + filepath.ToSlash(remoteBareDir),
		LocalPath:      remoteBareDir,
		IsFileEndpoint: true,
		Origin:         urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Key: "remote.origin.url"},
	}
	sfUBP.StandaloneAgent = lfs.StandaloneFileAdapterName
	sfUBP.SchemePolicy = transport.AllowSchemes("file")
	sfUBP.URLPolicy = urlpolicy.AllowAll()
	if _, sfErr := plfs.UploadBeforePush(ctx, narrowBorrower, []lfs.PointerCandidate{{Path: "narrow.bin", Pair: putLocal.Pair}}, sfUBP); !errors.Is(sfErr, lfs.ErrEndpointUnavailable) {
		t.Fatalf("UploadBeforePush(standalone-file with nil StandaloneFactory) = %v, want ErrEndpointUnavailable", sfErr)
	}
	sfUBP.StandaloneFactory = lfsfs.NewStandaloneFactory(
		gitdir.NewStandaloneSubdirResolver(gitdir.DefaultStandaloneSubdirOptions(lfsfs.DefaultGitSubdir)),
		lfsfs.DefaultOptions(),
	)
	if sfRes, sfErr := plfs.UploadBeforePush(ctx, narrowBorrower, []lfs.PointerCandidate{{Path: "narrow.bin", Pair: putLocal.Pair}}, sfUBP); sfErr != nil || !sfRes.ProceedToGitPush || !borrowCalled.Load() {
		t.Fatalf("UploadBeforePush(standalone-file narrow borrower) = (%+v, %v, borrowCalled=%v)", sfRes, sfErr, borrowCalled.Load())
	}

	// Case G: Custom external agent upload & download over DECORATED `*filetree.OSTree` `AgentStagingTree`
	// AND deterministic epoch (`1970-01-01T00:00:00Z`) action-expiry check when `Now` is zero and `HTTPClient` has no explicit clock!
	forceCustomAgent.Store(true)
	defer forceCustomAgent.Store(false)

	stageDir := filepath.Join(t.TempDir(), "custom-agent-stage")
	rawStageTree, err := filetree.OpenOS(stageDir, filetree.OSOptions{CreateRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawStageTree.Close() }()
	wrappedStageTree := decoratedFileTree{inner: rawStageTree}

	memSrc := lfsmem.New(lfsmem.DefaultOptions())

	agentPayload := []byte("custom-agent-staged-through-decorated-ostree")
	agentPut, err := memSrc.PutPayload(ctx, bytes.NewReader(agentPayload), lfs.DefaultPutPayloadOptions())
	if err != nil {
		t.Fatal(err)
	}

	agentStorage := make(map[string][]byte)
	agentHandler := &inMemoryCustomAgentHandler{
		stageDir: stageDir,
		storage:  agentStorage,
	}
	agentStarter := lfsagent.ProcessStarterFunc(func(pCtx context.Context, _ lfsagent.ProcessRequest) (lfsagent.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan struct{})
		started := make(chan struct{})
		var serveErr error
		proc := &pipeAgentProcess{
			stdinW:   inW,
			stdinR:   inR,
			stdoutR:  outR,
			stdoutW:  outW,
			done:     done,
			serveErr: &serveErr,
		}
		go func() {
			close(started)
			defer close(done)
			serveErr = lfsagent.Serve(pCtx, inR, outW, agentHandler, lfsagent.DefaultServeOptions())
			_ = outW.Close()
		}()
		<-started
		t.Cleanup(func() { _ = proc.Close() })
		return proc, nil
	})

	agOpts := cOpts
	agOpts.OfferedAdapters = []string{"basic", "S3Agent"}
	agHTTPCli, err := lfshttp.NewClient(agOpts)
	if err != nil {
		t.Fatal(err)
	}

	customAgents := []lfs.CustomAgent{{
		Name:       "S3Agent",
		Program:    "lfs-s3",
		Concurrent: false,
		Direction:  lfs.AgentDirectionBoth,
	}}
	allowAgent := lfsagent.ProcessAuthorizerFunc(func(context.Context, lfsagent.ProcessRequest) (bool, error) { return true, nil })

	// Action expires at `1970-01-01T00:01:00Z` (in the past relative to wall-clock `time.Now()`,
	// but in the future relative to deterministic `1970-01-01T00:00:00Z` when `Now` is zero!).
	customAgentExpiresAt.Store("1970-01-01T00:01:00Z")
	agUBP := plfs.DefaultUploadBeforePushOptions()
	agUBP.Endpoint = lfs.Endpoint{Endpoint: tsHTTP.URL}
	agUBP.HTTPClient = agHTTPCli
	agUBP.CustomAgents = customAgents
	agUBP.AgentAuthorizer = allowAgent
	agUBP.AgentStarter = agentStarter
	agUBP.AgentStagingTree = wrappedStageTree
	agUBP.URLPolicy = urlpolicy.AllowAll()
	agUBP.AllowCleartext = true
	// Leave `agUBP.Now` zero!
	agUpRes, agUpErr := plfs.UploadBeforePush(ctx, memSrc, []lfs.PointerCandidate{{Path: "s3/item.bin", Pair: agentPut.Pair}}, agUBP)
	if agUpErr != nil || !agUpRes.ProceedToGitPush || len(agUpRes.Outcomes) != 1 || !agUpRes.Outcomes[0].Uploaded {
		t.Fatalf("UploadBeforePush(custom agent, decorated staging, zero Now with 1970-01-01T00:01:00Z expiry) = (%+v, %v)", agUpRes, agUpErr)
	}

	// Action expiring at `1970-01-01T00:00:00Z` MUST be rejected as expired at deterministic epoch `1970-01-01T00:00:00Z`!
	customAgentExpiresAt.Store("1970-01-01T00:00:00Z")
	if _, expErr := plfs.UploadBeforePush(ctx, memSrc, []lfs.PointerCandidate{{Path: "s3/item.bin", Pair: agentPut.Pair}}, agUBP); !errors.Is(expErr, lfs.ErrEndpointUnavailable) {
		t.Fatalf("UploadBeforePush(action expired at epoch) = %v, want ErrEndpointUnavailable", expErr)
	}

	// Download back via custom agent over decorated `AgentStagingTree` into narrow 1-method `PayloadWriter`,
	// inheriting `URLPolicy` and `AllowCleartext` from `agHTTPCli` even when outer `agFP.URLPolicy == nil` and `agFP.AllowCleartext == false`!
	customAgentExpiresAt.Store("1970-01-01T00:01:00Z")
	agDst := &narrowMapWriter{}
	agFP := plfs.DefaultFetchPayloadsOptions()
	agFP.Endpoint = lfs.Endpoint{Endpoint: tsHTTP.URL}
	agFP.HTTPClient = agHTTPCli
	agFP.CustomAgents = customAgents
	agFP.AgentAuthorizer = allowAgent
	agFP.AgentStarter = agentStarter
	agFP.AgentStagingTree = wrappedStageTree
	agDLRes, agDLErr := plfs.FetchPayloads(ctx, agDst, []lfs.PointerCandidate{{Path: "s3/item.bin", Pair: agentPut.Pair}}, agFP)
	if agDLErr != nil || len(agDLRes.Outcomes) != 1 || !agDLRes.Outcomes[0].Downloaded || !bytes.Equal(agDst.data[agentPut.Pair], agentPayload) {
		t.Fatalf("FetchPayloads(custom agent inheriting HTTPClient URLPolicy/AllowCleartext) = (%+v, %v)", agDLRes, agDLErr)
	}
}

func TestTransferPolicyBoundsExpiryRebatchSSHNonFallbackAndCleanupRegressions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-indirect-url",
		"REQ-lfs-transfer-limits",
		"REQ-lfs-transfer-size-admission",
		"REQ-lfs-transfer-concurrency",
		"REQ-lfs-transfer-action-expiry",
		"REQ-lfs-transfer-ssh-selection",
		"REQ-lfs-transfer-ssh-locks",
		"REQ-lfs-transfer-ssh-lock-records",
		"REQ-lfs-transfer-lock-pagination",
		"REQ-lfs-transfer-lock-settings",
		"REQ-lfs-transfer-pre-push-guarantee",
		"REQ-lfs-transfer-outcomes",
		"REQ-lfs-transfer-agent-permission",
		"REQ-lfs-transfer-agent-upload-complete",
		"REQ-lfs-transfer-object-error",
		"REQ-lfs-transfer-redaction",
		"REQ-lfs-transfer-agent-download-path",
		"REQ-lfs-transfer-release",
		"REQ-lfs-transfer-precedence",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	srcStore := lfsmem.New(lfsmem.DefaultOptions())

	p1Bytes := []byte("item-one-payload-bytes")
	p2Bytes := []byte("item-two-payload-bytes-longer")
	put1, _ := srcStore.PutPayload(ctx, bytes.NewReader(p1Bytes), lfs.DefaultPutPayloadOptions())
	put2, _ := srcStore.PutPayload(ctx, bytes.NewReader(p2Bytes), lfs.DefaultPutPayloadOptions())

	// 1. FetchPayloads validates ALL candidate pairs (even excluded ones!) BEFORE invoking Selection.Selects and BEFORE canceledCtx!
	var matcherCalled atomic.Bool
	selOpts := plfs.DefaultFetchPayloadsOptions()
	selOpts.Selection = lfs.PathSelection{
		Include: []pattern.Matcher{
			pattern.Func(func(string) bool {
				matcherCalled.Store(true)
				return false
			}),
		},
	}
	invalidExcluded := []lfs.PointerCandidate{
		{Path: "excluded/bad.bin", Pair: lfs.PayloadPair{OID: put1.Pair.OID, Size: -5}},
	}
	if _, err := plfs.FetchPayloads(canceledCtx, &narrowMapWriter{}, invalidExcluded, selOpts); !errors.Is(err, lfs.ErrInvalidOptions) || matcherCalled.Load() {
		t.Fatalf("FetchPayloads(invalid excluded pair, canceledCtx) = %v (matcherCalled=%v), want ErrInvalidOptions before Selects", err, matcherCalled.Load())
	}

	// 2. Indirect HTTP endpoint (`OriginContent` / `FETCH_HEAD`) is refused before network contact when `URLPolicy == nil`,
	// AND `opts.Bounds` (`Concurrency == 0`, `MaxPayloadBytes`, `MaxObjects`) is enforced on HTTP transfers!
	var httpHits atomic.Int32
	srvMem := lfsmem.New(lfsmem.DefaultOptions())
	_, _ = srvMem.PutPayload(ctx, bytes.NewReader(p1Bytes), lfs.PutPayloadOptions{
		Bounds:             lfs.DefaultIOBounds(),
		Repo:               lfs.NewRepositoryID("r"),
		Uploader:           lfs.NewPrincipalID("u"),
		RecordAvailability: true,
	})
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	lfsSrv, err := lfshttp.NewServer(lfshttp.ServerOptions{
		Repo:       lfs.NewRepositoryID("r"),
		Principal:  lfs.NewPrincipalID("u"),
		BaseURL:    srv.URL,
		Payloads:   srvMem,
		Bounds:     lfshttp.DefaultBounds(),
		MaxTTL:     5 * time.Minute,
		Authorizer: lfs.ServerAuthorizerFunc(func(context.Context, lfs.ServerAuthRequest) (bool, error) { return true, nil }),
	})
	if err != nil {
		t.Fatal(err)
	}

	var mode atomic.Int32 // 0=normal server, 1=per-object error + secret, 2=expired relative expires_in then fresh
	var batchCounter atomic.Int32
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		if strings.HasSuffix(r.URL.Path, "/objects/batch") {
			n := batchCounter.Add(1)
			switch mode.Load() {
			case 1:
				// Item 0 has per-object error containing a secret URL; Item 1 has valid upload action!
				body := `{"transfer":"basic","objects":[` +
					`{"oid":"` + put1.Pair.OID.Hex() + `","size":22,"error":{"code":422,"message":"rejected https://user:topsecret99@internal.example/hook"}},` +
					`{"oid":"` + put2.Pair.OID.Hex() + `","size":29,"actions":{"upload":{"href":"` + srv.URL + `/objects/` + put2.Pair.OID.Hex() + `/29"}}}` +
					`]}`
				w.Header().Set("Content-Type", lfshttp.MediaTypeLFSJSON)
				_, _ = w.Write([]byte(body))
				return
			case 2:
				rawReq, _ := io.ReadAll(r.Body)
				req, _ := lfshttp.DecodeBatchRequest(rawReq)
				actKey := "download"
				if req.Operation == lfs.TransferUpload {
					actKey = "upload"
				}
				expSec := "0" // expired immediately upon receipt (`expires_in: 0`) on first batch!
				if n >= 2 {
					expSec = "300" // fresh on re-batch!
				}
				objs := make([]string, 0, len(req.RawObjects))
				for _, ro := range req.RawObjects {
					objs = append(objs, `{"oid":"`+ro.OID+`","size":`+strconvInt64(ro.Size)+`,"actions":{"`+actKey+`":{"href":"`+srv.URL+`/ag/`+ro.OID+`","expires_in":`+expSec+`}}}`)
				}
				body := `{"transfer":"S3Agent","objects":[` + strings.Join(objs, ",") + `]}`
				w.Header().Set("Content-Type", lfshttp.MediaTypeLFSJSON)
				_, _ = w.Write([]byte(body))
				return
			}
		}
		lfsSrv.ServeHTTP(w, r)
	})

	// Construct HTTPClient WITHOUT Origin or URLPolicy (exact field pattern!).
	cOpts := lfshttp.DefaultClientOptions()
	cOpts.Exchange.Endpoint = srv.URL
	cOpts.Exchange.AllowCleartext = true
	rawHTTPCli, err := lfshttp.NewClient(cOpts)
	if err != nil {
		t.Fatal(err)
	}

	indirectEP := lfs.Endpoint{
		Endpoint: srv.URL,
		Origin:   urlpolicy.Origin{Kind: urlpolicy.OriginContent, Source: "FETCH_HEAD", Key: "FETCH_HEAD"},
	}
	fpIndirect := plfs.DefaultFetchPayloadsOptions()
	fpIndirect.Endpoint = indirectEP
	fpIndirect.HTTPClient = rawHTTPCli
	if _, err := plfs.FetchPayloads(ctx, &narrowMapWriter{}, []lfs.PointerCandidate{{Path: "a.bin", Pair: put1.Pair}}, fpIndirect); !errors.Is(err, urlpolicy.ErrURLRefused) || httpHits.Load() != 0 {
		t.Fatalf("FetchPayloads(indirect HTTP nil URLPolicy) = %v (hits=%d), want ErrURLRefused with 0 HTTP hits", err, httpHits.Load())
	}
	ubpIndirect := plfs.DefaultUploadBeforePushOptions()
	ubpIndirect.Endpoint = indirectEP
	ubpIndirect.HTTPClient = rawHTTPCli
	if _, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "b.bin", Pair: put2.Pair}}, ubpIndirect); !errors.Is(err, urlpolicy.ErrURLRefused) || httpHits.Load() != 0 {
		t.Fatalf("UploadBeforePush(indirect HTTP nil URLPolicy) = %v (hits=%d), want ErrURLRefused with 0 HTTP hits", err, httpHits.Load())
	}

	// Enforce `opts.Bounds` (`Concurrency == 0` and `MaxPayloadBytes`) on HTTP transfers even when `rawHTTPCli` was built with DefaultClientOptions()!
	fpZeroConc := fpIndirect
	fpZeroConc.URLPolicy = urlpolicy.AllowAll()
	fpZeroConc.Bounds.Concurrency = 0
	if _, err := plfs.FetchPayloads(ctx, &narrowMapWriter{}, []lfs.PointerCandidate{{Path: "a.bin", Pair: put1.Pair}}, fpZeroConc); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("FetchPayloads(Bounds.Concurrency=0 on HTTP) = %v, want ErrLimitExceeded", err)
	}
	fpSmallMax := fpIndirect
	fpSmallMax.URLPolicy = urlpolicy.AllowAll()
	fpSmallMax.Bounds.PayloadBounds.MaxPayloadBytes = 4
	httpHits.Store(0)
	if _, err := plfs.FetchPayloads(ctx, &narrowMapWriter{}, []lfs.PointerCandidate{{Path: "a.bin", Pair: put1.Pair}}, fpSmallMax); !errors.Is(err, lfs.ErrLimitExceeded) || httpHits.Load() != 0 {
		t.Fatalf("FetchPayloads(Bounds.MaxPayloadBytes=4) = %v (hits=%d), want ErrLimitExceeded before network I/O", err, httpHits.Load())
	}

	// 3. Per-object HTTP 200 upload batch error redacts secret in `BatchRejectedError.Message`,
	// allows valid item 2 to upload, records both outcomes, and keeps `ProceedToGitPush == false`!
	mode.Store(1)
	ubpPart := ubpIndirect
	ubpPart.URLPolicy = urlpolicy.AllowAll()
	partRes, partErr := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{
		{Path: "bad.bin", Pair: put1.Pair},
		{Path: "good.bin", Pair: put2.Pair},
	}, ubpPart)
	var batchRej *lfs.BatchRejectedError
	if !errors.As(partErr, &batchRej) || partRes.ProceedToGitPush || len(partRes.Outcomes) != 2 {
		t.Fatalf("UploadBeforePush(partial batch object error) = (%+v, %v)", partRes, partErr)
	}
	if strings.Contains(batchRej.Message, "topsecret99") {
		t.Fatalf("BatchRejectedError.Message leaked unredacted secret: %q", batchRej.Message)
	}
	if partRes.Outcomes[0].Err == nil || !partRes.Outcomes[1].Uploaded {
		t.Fatalf("expected item 0 failed and item 1 uploaded, got %+v", partRes.Outcomes)
	}
	mode.Store(0)

	// 4. `SSHTransferNegotiate` MUST NOT swallow `ErrURLRefused` or `ErrProgramRefused`!
	sshAddr, _ := transport.ParseAddress("git@ssh.example.com:org/repo.git")
	sshEP := lfs.Endpoint{
		Remote:     "origin",
		Endpoint:   srv.URL,
		SSHAddress: sshAddr.Raw(),
		Origin:     urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Key: "remote.origin.url"},
	}
	refusedOpener := transport.SSHCommandOpenerFunc(func(context.Context, transport.SSHCommandRequest) (transport.Conversation, error) {
		return nil, &transport.ProgramRefusedError{Program: "ssh", Reason: "denied by host policy"}
	})
	negRefused := ubpPart
	negRefused.Endpoint = sshEP
	negRefused.SSHTransfer = lfs.SSHTransferNegotiate
	negRefused.SSHOpener = refusedOpener
	httpHits.Store(0)
	if _, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "b.bin", Pair: put2.Pair}}, negRefused); !errors.Is(err, transport.ErrProgramRefused) || httpHits.Load() != 0 {
		t.Fatalf("SSHTransferNegotiate swallowed ErrProgramRefused: err=%v httpHits=%d", err, httpHits.Load())
	}

	// 4b. `SSHTransferNegotiate` in `FetchPayloads` MUST NOT fall back to HTTP after `sess.Batch` succeeds and item 0 mutates `dst`!
	sshSrvStore := lfsmem.New(lfsmem.DefaultOptions())
	_, _ = sshSrvStore.PutPayload(ctx, bytes.NewReader(p1Bytes), lfs.PutPayloadOptions{
		Bounds:             lfs.DefaultIOBounds(),
		Repo:               lfs.NewRepositoryID("r"),
		Uploader:           lfs.NewPrincipalID("u"),
		RecordAvailability: true,
	})
	missingOID7, _ := lfs.ParseOID(strings.Repeat("7", 64))
	missingPair := lfs.PayloadPair{OID: missingOID7, Size: 10}
	v3Opener := transport.SSHCommandOpenerFunc(func(oCtx context.Context, req transport.SSHCommandRequest) (transport.Conversation, error) {
		cmdStr, _ := transport.FormatSSHCustomCommand(req.Program, req.Address.Path(), req.Args...)
		_, parsedOp, _ := lfsssh.ParseTransferCommand(cmdStr)
		cEnd, sEnd := pktline.NewMemoryPipe()
		sOpts := lfsssh.DefaultTransferServerOptions()
		sOpts.Repo = lfs.NewRepositoryID("r")
		sOpts.Principal = lfs.NewPrincipalID("u")
		sOpts.Operation = parsedOp
		sOpts.Payloads = sshSrvStore
		sOpts.Authorizer = lfs.ServerAuthorizerFunc(func(context.Context, lfs.ServerAuthRequest) (bool, error) { return true, nil })
		sOpts.ActionMinter = lfsssh.TransferActionMinterFunc(func(_ context.Context, mReq lfsssh.TransferMintRequest) (lfsssh.TransferMintResult, error) {
			act := lfsssh.NewAction(lfsssh.ActionSpec{ID: "a1", Token: "tok", ExpiresIn: opt.Of(int64(300))})
			return lfsssh.TransferMintResult{Download: act, Upload: act}, nil
		})
		sOpts.ActionValidator = lfsssh.TransferActionValidatorFunc(func(context.Context, lfsssh.TransferValidateRequest) error { return nil })
		started := make(chan struct{})
		done := make(chan struct{})
		go func() {
			close(started)
			defer close(done)
			defer sEnd.Close()
			_, _ = lfsssh.ServeTransfer(oCtx, sEnd, sEnd, sOpts)
		}()
		<-started
		t.Cleanup(func() { _ = cEnd.Close(); <-done })
		return &pipeSSHConv{r: cEnd, w: cEnd, closer: cEnd}, nil
	})
	httpHits.Store(0)
	sshDLTarget := &narrowMapWriter{}
	negFP := fpIndirect
	negFP.Endpoint = sshEP
	negFP.SSHTransfer = lfs.SSHTransferNegotiate
	negFP.SSHOpener = v3Opener
	negFP.URLPolicy = urlpolicy.AllowAll()
	sshDLRes, sshDLErr := plfs.FetchPayloads(ctx, sshDLTarget, []lfs.PointerCandidate{
		{Path: "ok.bin", Pair: put1.Pair},
		{Path: "missing.bin", Pair: missingPair},
	}, negFP)
	if !errors.Is(sshDLErr, lfs.ErrPayloadMissing) || httpHits.Load() != 0 {
		t.Fatalf("SSHTransferNegotiate fell back to HTTP after SSH download mutation: err=%v httpHits=%d", sshDLErr, httpHits.Load())
	}
	if len(sshDLRes.Outcomes) != 2 || !sshDLRes.Outcomes[0].Downloaded || !errors.Is(sshDLRes.Outcomes[1].Err, lfs.ErrPayloadMissing) {
		t.Fatalf("SSH partial download outcomes = %+v", sshDLRes.Outcomes)
	}

	// 4c. `UploadBeforePush` with `AllowIncompletePush = true` + `SSHTransferNegotiate` failing during `sess.Batch` (before mutation)
	// falls back to HTTP without duplicating `IncompletePushFinding`s!
	batchFailOpener := transport.SSHCommandOpenerFunc(func(oCtx context.Context, _ transport.SSHCommandRequest) (transport.Conversation, error) {
		cEnd, sEnd := pktline.NewMemoryPipe()
		started := make(chan struct{})
		done := make(chan struct{})
		go func() {
			close(started)
			defer close(done)
			defer sEnd.Close()
			wr, _ := pktline.NewWriterWithOptions(sEnd, pktline.WriterOptions{MaxPacketLength: opt.Of(lfsssh.MaxTransferPacketBytes)})
			rd, _ := pktline.NewReaderWithOptions(sEnd, pktline.ReaderOptions{MaxPacketLength: opt.Of(lfsssh.MaxTransferPacketBytes)})
			_, _ = wr.WriteText(oCtx, "version=1")
			_ = wr.WriteFlush(oCtx)
			for {
				p, e := rd.ReadPacket(oCtx)
				if e != nil || p.Kind == pktline.KindFlush {
					break
				}
			}
			_, _ = wr.WriteText(oCtx, "status 200")
			_ = wr.WriteFlush(oCtx)
			// Close stream immediately when client sends `batch`, simulating pre-mutation batch transport failure!
		}()
		<-started
		t.Cleanup(func() { _ = cEnd.Close(); <-done })
		return &pipeSSHConv{r: cEnd, w: cEnd, closer: cEnd}, nil
	})
	incNegUBP := ubpPart
	incNegUBP.Endpoint = sshEP
	incNegUBP.SSHTransfer = lfs.SSHTransferNegotiate
	incNegUBP.SSHOpener = batchFailOpener
	incNegUBP.AllowIncompletePush = true
	incNegRes, incNegErr := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{
		{Path: "missing.bin", Pair: missingPair},
		{Path: "ok.bin", Pair: put2.Pair},
	}, incNegUBP)
	if incNegErr != nil || !incNegRes.ProceedToGitPush || len(incNegRes.IncompleteFindings) != 1 {
		t.Fatalf("UploadBeforePush(SSH negotiate fallback + AllowIncompletePush) = (%+v, %v), want 1 IncompletePushFinding", incNegRes, incNegErr)
	}

	// 5. Expired relative `expires_in: 0` is rejected when `MaxRetries == 0` (even with zero `Now` and no explicit clock on `HTTPClient`!),
	// re-batched within `MaxRetries > 0` on both upload and download, AND owned staged download files are removed when `ctx` is canceled!
	mode.Store(2)
	stageDir := filepath.Join(t.TempDir(), "rebatch-stage")
	stageTree, err := filetree.OpenOS(stageDir, filetree.OSOptions{CreateRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stageTree.Close() }()

	agStorage := map[string][]byte{put1.Pair.OID.Hex(): p1Bytes}
	agHandler := &inMemoryCustomAgentHandler{stageDir: stageDir, storage: agStorage}
	newStarter := func(h lfsagent.ServerHandler) lfsagent.ProcessStarter {
		return lfsagent.ProcessStarterFunc(func(pCtx context.Context, _ lfsagent.ProcessRequest) (lfsagent.RunningProcess, error) {
			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			done := make(chan struct{})
			started := make(chan struct{})
			var serveErr error
			proc := &pipeAgentProcess{stdinW: inW, stdinR: inR, stdoutR: outR, stdoutW: outW, done: done, serveErr: &serveErr}
			go func() {
				close(started)
				defer close(done)
				serveErr = lfsagent.Serve(pCtx, inR, outW, h, lfsagent.DefaultServeOptions())
				_ = outW.Close()
			}()
			<-started
			t.Cleanup(func() { _ = proc.Close() })
			return proc, nil
		})
	}
	agents := []lfs.CustomAgent{{Name: "S3Agent", Program: "lfs-s3", Direction: lfs.AgentDirectionBoth}}
	allowAg := lfsagent.ProcessAuthorizerFunc(func(context.Context, lfsagent.ProcessRequest) (bool, error) { return true, nil })

	// MaxRetries == 0 + `expires_in: 0` fails with ErrEndpointUnavailable (no wall-clock vs 1970 skew!)
	batchCounter.Store(0)
	noRetryUBP := plfs.DefaultUploadBeforePushOptions()
	noRetryUBP.Endpoint = lfs.Endpoint{Endpoint: srv.URL}
	noRetryUBP.HTTPClient = rawHTTPCli
	noRetryUBP.CustomAgents = agents
	noRetryUBP.AgentAuthorizer = allowAg
	noRetryUBP.AgentStarter = newStarter(agHandler)
	noRetryUBP.AgentStagingTree = stageTree
	noRetryUBP.URLPolicy = urlpolicy.AllowAll()
	noRetryUBP.AllowCleartext = true
	noRetryUBP.Bounds.MaxRetries = 0
	if _, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "p1.bin", Pair: put1.Pair}}, noRetryUBP); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("UploadBeforePush(expires_in=0, MaxRetries=0) = %v, want ErrEndpointUnavailable", err)
	}

	// MaxRetries == 1 re-batches expired upload action and succeeds!
	batchCounter.Store(0)
	retryUBP := noRetryUBP
	retryUBP.Bounds.MaxRetries = 1
	if upRes, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "p1.bin", Pair: put1.Pair}}, retryUBP); err != nil || !upRes.ProceedToGitPush || batchCounter.Load() != 2 {
		t.Fatalf("UploadBeforePush(expires_in=0 re-batch) = (%+v, %v, batches=%d), want 2 batches", upRes, err, batchCounter.Load())
	}

	// MaxRetries == 1 re-batches expired download action AND cleans up owned staged file for item 0 when item 1 cancels ctx!
	batchCounter.Store(0)
	dlCancelCtx, cancelDL := context.WithCancel(ctx)
	agStorage[put2.Pair.OID.Hex()] = p2Bytes
	cancelHandler := &inMemoryCustomAgentHandler{
		stageDir: stageDir,
		storage:  agStorage,
		onBefore: func(req lfsagent.ItemRequest) error {
			if req.OID == put2.Pair.OID.Hex() {
				cancelDL()
				return context.Canceled
			}
			return nil
		},
	}
	retryFP := plfs.DefaultFetchPayloadsOptions()
	retryFP.Endpoint = lfs.Endpoint{Endpoint: srv.URL}
	retryFP.HTTPClient = rawHTTPCli
	retryFP.CustomAgents = []lfs.CustomAgent{{Name: "S3Agent", Program: "lfs-s3", Concurrent: false, Direction: lfs.AgentDirectionBoth}}
	retryFP.AgentAuthorizer = allowAg
	retryFP.AgentStarter = newStarter(cancelHandler)
	retryFP.AgentStagingTree = stageTree
	retryFP.URLPolicy = urlpolicy.AllowAll()
	retryFP.AllowCleartext = true
	retryFP.Bounds.MaxRetries = 1
	_, _ = plfs.FetchPayloads(dlCancelCtx, &narrowMapWriter{}, []lfs.PointerCandidate{
		{Path: "p1.bin", Pair: put1.Pair},
		{Path: "p2.bin", Pair: put2.Pair},
	}, retryFP)
	remEntries, err := os.ReadDir(stageDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(remEntries) != 0 {
		t.Fatalf("leaked staged download file(s) in %s on canceled ctx: %v", stageDir, remEntries)
	}

	// 6. RefName control-byte precedence, Endpoint.Endpoint override, SchemePolicy intersection,
	// LockClient engine derivation & pure-SSH lock verification, standalone custom-agent URL/scheme admission,
	// cross-package IsProgramRefusal, and full lfs/agent error sentinel translation!
	mode.Store(0)

	// 6a. RefName control bytes fail with ErrInvalidOptions before canceledCtx on both UploadBeforePush and FetchPayloads.
	badRefUBP := plfs.DefaultUploadBeforePushOptions()
	badRefUBP.RefName = "refs/heads/bad\nref"
	if _, err := plfs.UploadBeforePush(canceledCtx, srcStore, nil, badRefUBP); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("UploadBeforePush(control-byte RefName, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	badRefFP := plfs.DefaultFetchPayloadsOptions()
	badRefFP.RefName = "refs/heads/bad\x00ref"
	if _, err := plfs.FetchPayloads(canceledCtx, &narrowMapWriter{}, nil, badRefFP); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("FetchPayloads(control-byte RefName, canceledCtx) = %v, want ErrInvalidOptions", err)
	}

	// 6b. opts.Endpoint.Endpoint overrides base HTTPClient's engine Endpoint, and stricter HTTPClient SchemePolicy is preserved by intersection!
	deadOpts := lfshttp.DefaultClientOptions()
	deadOpts.Exchange.Endpoint = "http://127.0.0.1:1"
	deadOpts.Exchange.AllowCleartext = true
	deadCli, err := lfshttp.NewClient(deadOpts)
	if err != nil {
		t.Fatal(err)
	}
	overrideDst := &narrowMapWriter{}
	overrideFP := plfs.DefaultFetchPayloadsOptions()
	overrideFP.Endpoint = lfs.Endpoint{Endpoint: srv.URL}
	overrideFP.HTTPClient = deadCli
	overrideFP.URLPolicy = urlpolicy.AllowAll()
	overrideFP.AllowCleartext = true
	overrideFP.Bounds.MaxRetries = 0
	if ovRes, ovErr := plfs.FetchPayloads(ctx, overrideDst, []lfs.PointerCandidate{{Path: "p1.bin", Pair: put1.Pair}}, overrideFP); ovErr != nil || len(ovRes.Outcomes) != 1 || !ovRes.Outcomes[0].Downloaded {
		t.Fatalf("FetchPayloads(Endpoint.Endpoint overriding dead base client) = (%+v, %v)", ovRes, ovErr)
	}

	httpsOnlyOpts := lfshttp.DefaultClientOptions()
	httpsOnlyOpts.Exchange.Endpoint = "https://127.0.0.1:1"
	httpsOnlyOpts.Exchange.SchemePolicy = transport.AllowSchemes("https")
	httpsOnlyCli, err := lfshttp.NewClient(httpsOnlyOpts)
	if err != nil {
		t.Fatal(err)
	}
	schemeIntersectFP := plfs.DefaultFetchPayloadsOptions() // carries DefaultGitSchemePolicy() allowing http!
	schemeIntersectFP.Endpoint = lfs.Endpoint{Endpoint: srv.URL}
	schemeIntersectFP.HTTPClient = httpsOnlyCli
	schemeIntersectFP.AllowCleartext = true
	httpHits.Store(0)
	if _, err := plfs.FetchPayloads(ctx, &narrowMapWriter{}, []lfs.PointerCandidate{{Path: "p1.bin", Pair: put1.Pair}}, schemeIntersectFP); !errors.Is(err, lfs.ErrEndpointUnavailable) || httpHits.Load() != 0 {
		t.Fatalf("FetchPayloads(stricter base SchemePolicy clobbered) = %v (hits=%d), want ErrEndpointUnavailable with 0 hits", err, httpHits.Load())
	}

	// 6c. LocksVerifyRequired fails closed when LockClient == nil; LocksVerifyDiscover propagates ErrLimitExceeded (MaxPages=0);
	// and pure-SSH UploadBeforePush verifies locks over SSH without hitting HTTP!
	reqNilLock := plfs.DefaultUploadBeforePushOptions()
	reqNilLock.Endpoint = lfs.Endpoint{Endpoint: srv.URL}
	reqNilLock.HTTPClient = rawHTTPCli
	reqNilLock.LocksVerify = lfs.LocksVerifyRequired
	reqNilLock.LockClient = nil
	if res, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "p1.bin", Pair: put1.Pair}}, reqNilLock); !errors.Is(err, lfs.ErrEndpointUnavailable) || res.ProceedToGitPush {
		t.Fatalf("UploadBeforePush(LocksVerifyRequired, nil LockClient) = (%+v, %v), want ErrEndpointUnavailable", res, err)
	}

	lockCli, err := lfshttp.NewLockClientWithEngine(rawHTTPCli.Engine())
	if err != nil {
		t.Fatal(err)
	}
	maxPagesZeroUBP := plfs.DefaultUploadBeforePushOptions()
	maxPagesZeroUBP.Endpoint = lfs.Endpoint{Endpoint: srv.URL}
	maxPagesZeroUBP.HTTPClient = rawHTTPCli
	maxPagesZeroUBP.LockClient = lockCli
	maxPagesZeroUBP.LocksVerify = lfs.LocksVerifyDiscover
	maxPagesZeroUBP.Bounds.MaxPages = 0
	if res, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "p1.bin", Pair: put1.Pair}}, maxPagesZeroUBP); !errors.Is(err, lfs.ErrLimitExceeded) || res.ProceedToGitPush {
		t.Fatalf("UploadBeforePush(LocksVerifyDiscover, MaxPages=0) = (%+v, %v), want ErrLimitExceeded", res, err)
	}

	sshLockMem := lfsmem.New(lfsmem.DefaultOptions())

	sshLocks := lfsmem.NewLockStore()
	_, err = sshLocks.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:      lfs.NewRepositoryID("r"),
		Path:      "locked/ssh.bin",
		OwnerID:   lfs.NewPrincipalID("other-user"),
		OwnerName: "Bob",
		LockedAt:  time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	sshLockOpener := transport.SSHCommandOpenerFunc(func(oCtx context.Context, req transport.SSHCommandRequest) (transport.Conversation, error) {
		cmdStr, _ := transport.FormatSSHCustomCommand(req.Program, req.Address.Path(), req.Args...)
		_, parsedOp, _ := lfsssh.ParseTransferCommand(cmdStr)
		cEnd, sEnd := pktline.NewMemoryPipe()
		sOpts := lfsssh.DefaultTransferServerOptions()
		sOpts.Repo = lfs.NewRepositoryID("r")
		sOpts.Principal = lfs.NewPrincipalID("u")
		sOpts.Operation = parsedOp
		sOpts.Payloads = sshLockMem
		sOpts.Locks = sshLocks
		sOpts.Authorizer = lfs.ServerAuthorizerFunc(func(context.Context, lfs.ServerAuthRequest) (bool, error) { return true, nil })
		sOpts.LockAuthorizer = lfs.LockAuthorizerFunc(func(context.Context, lfs.LockAuthRequest) (bool, error) { return true, nil })
		sOpts.ActionMinter = lfsssh.TransferActionMinterFunc(func(context.Context, lfsssh.TransferMintRequest) (lfsssh.TransferMintResult, error) {
			act := lfsssh.NewAction(lfsssh.ActionSpec{ID: "a1", Token: "tok", ExpiresIn: opt.Of(int64(300))})
			return lfsssh.TransferMintResult{Download: act, Upload: act}, nil
		})
		sOpts.ActionValidator = lfsssh.TransferActionValidatorFunc(func(context.Context, lfsssh.TransferValidateRequest) error { return nil })
		started := make(chan struct{})
		done := make(chan struct{})
		go func() {
			close(started)
			defer close(done)
			defer sEnd.Close()
			_, _ = lfsssh.ServeTransfer(oCtx, sEnd, sEnd, sOpts)
		}()
		<-started
		t.Cleanup(func() { _ = cEnd.Close(); <-done })
		return &pipeSSHConv{r: cEnd, w: cEnd, closer: cEnd}, nil
	})
	sshLockUBP := plfs.DefaultUploadBeforePushOptions()
	sshLockUBP.Endpoint = sshEP
	sshLockUBP.SSHTransfer = lfs.SSHTransferNegotiate
	sshLockUBP.SSHOpener = sshLockOpener
	sshLockUBP.HTTPClient = rawHTTPCli
	sshLockUBP.LockClient = lockCli // must NOT contact HTTP lock endpoint when pure SSH negotiates!
	sshLockUBP.LocksVerify = lfs.LocksVerifyRequired
	sshLockUBP.URLPolicy = urlpolicy.AllowAll()
	httpHits.Store(0)
	if res, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "locked/ssh.bin", Pair: put1.Pair}}, sshLockUBP); !errors.Is(err, lfs.ErrLockHeld) || res.ProceedToGitPush || httpHits.Load() != 0 {
		t.Fatalf("UploadBeforePush(pure-SSH conflicting lock) = (%+v, %v, httpHits=%d), want ErrLockHeld with 0 HTTP hits", res, err, httpHits.Load())
	}

	// 6d. Cross-package IsProgramRefusal() in SSHOpener aborts SSHTransferNegotiate without falling back to HTTP!
	foreignRefused := sshLockUBP
	foreignRefused.SSHOpener = transport.SSHCommandOpenerFunc(func(context.Context, transport.SSHCommandRequest) (transport.Conversation, error) {
		return nil, foreignProgramRefusedErr{msg: "host denied ssh"}
	})
	httpHits.Store(0)
	if _, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "p1.bin", Pair: put1.Pair}}, foreignRefused); err == nil || httpHits.Load() != 0 {
		t.Fatalf("SSHTransferNegotiate swallowed foreign IsProgramRefusal: err=%v httpHits=%d", err, httpHits.Load())
	}

	// 6e. Standalone custom agent enforces URLPolicy and SchemePolicy before starting process, and translates agent errors to lfs/transport sentinels!
	var customStarted atomic.Bool
	countingStarter := lfsagent.ProcessStarterFunc(func(pCtx context.Context, req lfsagent.ProcessRequest) (lfsagent.RunningProcess, error) {
		customStarted.Store(true)
		return newStarter(agHandler).StartProcess(pCtx, req)
	})
	saCustom := plfs.DefaultUploadBeforePushOptions()
	saCustom.StandaloneAgent = "S3Agent"
	saCustom.CustomAgents = agents
	saCustom.AgentAuthorizer = allowAg
	saCustom.AgentStarter = countingStarter
	saCustom.AgentStagingTree = stageTree
	saCustom.Endpoint = lfs.Endpoint{
		Endpoint: "s3://bucket/lfs",
		Origin:   urlpolicy.Origin{Kind: urlpolicy.OriginContent, Source: ".lfsconfig", Key: "lfs.url"},
	}
	if _, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "p1.bin", Pair: put1.Pair}}, saCustom); !errors.Is(err, urlpolicy.ErrURLRefused) || customStarted.Load() {
		t.Fatalf("UploadBeforePush(standalone custom agent nil URLPolicy) = %v (started=%v), want ErrURLRefused", err, customStarted.Load())
	}
	saCustom.URLPolicy = urlpolicy.AllowAll() // URLPolicy passes, but DefaultGitSchemePolicy denies indirect "s3"!
	if _, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "p1.bin", Pair: put1.Pair}}, saCustom); !errors.Is(err, lfs.ErrEndpointUnavailable) || customStarted.Load() {
		t.Fatalf("UploadBeforePush(standalone custom agent indirect s3 scheme) = %v (started=%v), want ErrEndpointUnavailable", err, customStarted.Load())
	}

	// Agent authorizer refusal -> transport.ErrProgramRefused!
	saAllowed := saCustom
	saAllowed.SchemePolicy = transport.AllowSchemes("s3")
	saDeniedAuth := saAllowed
	saDeniedAuth.AgentAuthorizer = lfsagent.ProcessAuthorizerFunc(func(context.Context, lfsagent.ProcessRequest) (bool, error) { return false, nil })
	if _, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "p1.bin", Pair: put1.Pair}}, saDeniedAuth); !errors.Is(err, transport.ErrProgramRefused) {
		t.Fatalf("UploadBeforePush(denied AgentAuthorizer) = %v, want transport.ErrProgramRefused", err)
	}

	// Agent item failure -> lfs.ErrAgentFailed!
	saFailItem := saAllowed
	saFailItem.AgentStarter = newStarter(&inMemoryCustomAgentHandler{
		stageDir: stageDir,
		storage:  agStorage,
		onBefore: func(lfsagent.ItemRequest) error { return errors.New("s3 500 internal error") },
	})
	if _, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "p1.bin", Pair: put1.Pair}}, saFailItem); !errors.Is(err, lfs.ErrAgentFailed) {
		t.Fatalf("UploadBeforePush(agent item error) = %v, want lfs.ErrAgentFailed", err)
	}

	// Agent mid-upload stdout crash without complete -> lfs.ErrOutcomeUnknown!
	saCrashUpload := saAllowed
	saCrashUpload.AgentStarter = lfsagent.ProcessStarterFunc(func(_ context.Context, _ lfsagent.ProcessRequest) (lfsagent.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		started := make(chan struct{})
		done := make(chan struct{})
		var serveErr error
		proc := &pipeAgentProcess{stdinW: inW, stdinR: inR, stdoutR: outR, stdoutW: outW, done: done, serveErr: &serveErr}
		go func() {
			close(started)
			defer close(done)
			defer outW.Close()
			buf := make([]byte, 4096)
			// Read init line, acknowledge `{}\n`, read upload request, then crash stdout before complete!
			n, _ := inR.Read(buf)
			if n > 0 {
				_, _ = outW.Write([]byte("{}\n"))
			}
			_, _ = inR.Read(buf)
		}()
		<-started
		t.Cleanup(func() { _ = proc.Close() })
		return proc, nil
	})
	if _, err := plfs.UploadBeforePush(ctx, srcStore, []lfs.PointerCandidate{{Path: "p1.bin", Pair: put1.Pair}}, saCrashUpload); !errors.Is(err, lfs.ErrOutcomeUnknown) {
		t.Fatalf("UploadBeforePush(agent mid-upload crash) = %v, want lfs.ErrOutcomeUnknown", err)
	}
}

func strconvInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
