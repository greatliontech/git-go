package lfs_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lfs"
	lfsagent "github.com/greatliontech/git-go/lfs/agent"
	"github.com/greatliontech/git-go/lib/filetree"
	plfs "github.com/greatliontech/git-go/porcelain/lfs"
	"github.com/greatliontech/git-go/stores/lfs/fs"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOpenLayoutStoreUploadDownloadTransferStandaloneFileAndWireHandler(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-layout",
		"REQ-lfs-directory-confinement",
		"REQ-lfs-transfer-indirect-url",
		"REQ-lfs-transfer-standalone-file",
		"REQ-lfs-transfer-standalone-file-policy",
		"REQ-lfs-transfer-standalone-file-wire",
		"REQ-lfs-transfer-precedence",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// StorageRootResolverFunc nil safety + gitdir.ResolveStorageDir + lfsfs.Open default and custom roots.
	var nilResolver gitdir.StorageRootResolverFunc
	if root, orig, err := nilResolver.ResolveStorageRoot(ctx, nil, "/repo/.git"); err != nil || root != "" || orig.Kind != "" {
		t.Fatalf("nil StorageRootResolverFunc = (%q, %+v, %v)", root, orig, err)
	}
	if _, err := gitdir.ResolveStorageDir(canceledCtx, gitdir.Layout{}, lfsfs.DefaultGitSubdir, nil); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("ResolveStorageDir(empty CommonDir, canceledCtx) = %v, want ErrInvalidRepositoryInput", err)
	}

	remoteBareDir := filepath.Join(t.TempDir(), "remote-bare.git")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.Bare = true
	remoteRepo, err := gitdir.Init(ctx, remoteBareDir, initOpts)
	if err != nil {
		t.Fatalf("gitdir.Init(remote): %v", err)
	}
	_ = gitdir.Close(remoteRepo)

	customStoreRoot := filepath.Join(t.TempDir(), "custom-layout-lfs")
	resolvedCustomDir, err := gitdir.ResolveStorageDir(
		ctx,
		gitdir.Layout{CommonDir: remoteBareDir},
		lfsfs.DefaultGitSubdir,
		gitdir.StorageRootResolverFunc(func(_ context.Context, _ filetree.Reader, _ string) (string, urlpolicy.Origin, error) {
			return customStoreRoot, urlpolicy.Origin{}, nil
		}),
	)
	if err != nil {
		t.Fatalf("ResolveStorageDir(custom resolver): %v", err)
	}
	customLayoutStore, err := lfsfs.Open(ctx, resolvedCustomDir, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatalf("lfsfs.Open(custom resolver): %v", err)
	}
	_ = customLayoutStore.Close()
	if _, stErr := os.Stat(customStoreRoot); stErr != nil {
		t.Fatalf("lfsfs.Open did not open custom resolved root %q: %v", customStoreRoot, stErr)
	}

	localLFSDir := filepath.Join(t.TempDir(), "local-lfs")
	localStore, err := lfsfs.Open(context.Background(), localLFSDir, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = localStore.Close() }()

	payloadData := []byte("standalone-file-verified-payload-bytes-123456")
	putLocal, err := localStore.PutPayload(ctx, bytes.NewReader(payloadData), lfs.DefaultPutPayloadOptions())
	if err != nil {
		t.Fatal(err)
	}

	defFactory := lfsfs.NewStandaloneFactory(
		gitdir.NewStandaloneSubdirResolver(gitdir.DefaultStandaloneSubdirOptions(lfsfs.DefaultGitSubdir)),
		lfsfs.DefaultOptions(),
	)

	// Upfront error precedence ahead of canceledCtx (`REQ-lfs-transfer-precedence`).
	if _, err := plfs.TransferStandaloneFile(canceledCtx, "invalid-op", localStore, nil, plfs.DefaultStandaloneFileOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("TransferStandaloneFile(invalid op, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := plfs.UploadStandaloneFile(canceledCtx, localStore, []lfs.PayloadPair{putLocal.Pair}, plfs.StandaloneFileOptions{Remote: "https://example.com/repo.git", Bounds: lfs.DefaultIOBounds()}); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("UploadStandaloneFile(non-file remote, canceledCtx) = %v, want ErrEndpointUnavailable", err)
	}
	if _, err := plfs.UploadStandaloneFile(canceledCtx, localStore, []lfs.PayloadPair{putLocal.Pair}, plfs.StandaloneFileOptions{Remote: remoteBareDir, Bounds: lfs.DefaultIOBounds()}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("UploadStandaloneFile(nil StandaloneFactory, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := plfs.NewStandaloneFileAgentHandler(plfs.DefaultStandaloneFileAgentHandlerOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("NewStandaloneFileAgentHandler(nil StandaloneFactory) = %v, want ErrInvalidOptions", err)
	}

	// Indirect file:// endpoint with DefaultGitSchemePolicy() MUST be denied unless caller explicitly allows "file".
	fileURL := "file://" + filepath.ToSlash(remoteBareDir)
	sfIndirectDeny := plfs.DefaultStandaloneFileOptions()
	sfIndirectDeny.Remote = fileURL
	sfIndirectDeny.StandaloneFactory = defFactory
	sfIndirectDeny.Origin = urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Key: "remote.origin.url"}
	sfIndirectDeny.URLPolicy = urlpolicy.AllowAll()
	if _, err := plfs.TransferStandaloneFile(ctx, lfs.TransferUpload, localStore, []lfs.PayloadPair{putLocal.Pair}, sfIndirectDeny); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("indirect file:// with DefaultGitSchemePolicy = %v, want ErrCarrierFailure", err)
	}

	// Trust callback refusal blocks access before opening remote store.
	sentinelUntrusted := errors.New("untrusted local repository")
	sfUntrusted := sfIndirectDeny
	sfUntrusted.SchemePolicy = transport.AllowSchemes("file")
	sfUntrusted.StandaloneFactory = lfsfs.NewStandaloneFactory(
		gitdir.NewStandaloneSubdirResolver(gitdir.StandaloneSubdirOptions{
			Subdir: lfsfs.DefaultGitSubdir,
			Trust:  func(context.Context, gitdir.Candidate) error { return sentinelUntrusted },
		}),
		lfsfs.DefaultOptions(),
	)
	if _, err := plfs.UploadStandaloneFile(ctx, localStore, []lfs.PayloadPair{putLocal.Pair}, sfUntrusted); !errors.Is(err, sentinelUntrusted) {
		t.Fatalf("UploadStandaloneFile(Trust refusal) = %v, want sentinelUntrusted", err)
	}

	// Narrow `PayloadReader + PayloadFileBorrower` (without `PayloadWriter`) uploads via hard-link!
	var borrowCalled atomic.Bool
	narrowSrc := &readerBorrowerOnly{
		reader:   localStore,
		onBorrow: func() { borrowCalled.Store(true) },
	}
	sfOpts := sfIndirectDeny
	sfOpts.SchemePolicy = transport.AllowSchemes("file")
	upOut1, err := plfs.UploadStandaloneFile(ctx, narrowSrc, []lfs.PayloadPair{putLocal.Pair}, sfOpts)
	if err != nil || len(upOut1) != 1 || !upOut1[0].Uploaded || !borrowCalled.Load() {
		t.Fatalf("UploadStandaloneFile(narrow borrower) = (%+v, %v, borrowCalled=%v)", upOut1, err, borrowCalled.Load())
	}
	upOut2, err := plfs.UploadStandaloneFile(ctx, narrowSrc, []lfs.PayloadPair{putLocal.Pair}, sfOpts)
	if err != nil || !upOut2[0].SkippedExisting {
		t.Fatalf("UploadStandaloneFile(repeat) = (%+v, %v), want SkippedExisting", upOut2, err)
	}

	// Remote holding confers zero shared-server availability (`REQ-lfs-transfer-standalone-file-policy`).
	remoteHoldDir, err := gitdir.ResolveStorageDir(ctx, gitdir.Layout{CommonDir: remoteBareDir}, lfsfs.DefaultGitSubdir, nil)
	if err != nil {
		t.Fatal(err)
	}
	remoteHoldStore, err := lfsfs.Open(ctx, remoteHoldDir, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	hasAvail, err := remoteHoldStore.HasAvailability(ctx, lfs.NewRepositoryID("any-repo"), putLocal.Pair)
	_ = remoteHoldStore.Close()
	if err != nil || hasAvail {
		t.Fatalf("standalone-file copy must confer no shared-server availability: hasAvail=%v err=%v", hasAvail, err)
	}

	// DownloadStandaloneFile into narrow 1-method `PayloadWriter` (without `PayloadReader` or `PayloadPresence`)!
	narrowDst := &narrowMapWriter{}
	dlOut, err := plfs.DownloadStandaloneFile(ctx, narrowDst, []lfs.PayloadPair{putLocal.Pair}, sfOpts)
	if err != nil || len(dlOut) != 1 || !dlOut[0].Downloaded || !bytes.Equal(narrowDst.data[putLocal.Pair], payloadData) {
		t.Fatalf("DownloadStandaloneFile(narrow 1-method PayloadWriter) = (%+v, %v)", dlOut, err)
	}

	// ServeStandaloneFileAgent over a DECORATED `*filetree.OSTree` (`filetree.UnwrapAs` host-root + hard-link preservation)!
	stageDir := filepath.Join(t.TempDir(), "agent-stage")
	rawStageTree, err := filetree.OpenOS(stageDir, filetree.OSOptions{CreateRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawStageTree.Close() }()
	wrappedStageTree := decoratedFileTree{inner: rawStageTree}

	wireOpts := plfs.DefaultStandaloneFileAgentHandlerOptions()
	wireOpts.StagingTree = wrappedStageTree
	wireOpts.Remote = remoteBareDir
	wireOpts.StandaloneFactory = defFactory
	wireOpts.URLPolicy = urlpolicy.AllowAll()

	missingOID, _ := lfs.ParseOID(strings.Repeat("9", 64))
	var rawStdoutSpy bytes.Buffer
	var spyMu sync.Mutex

	newPipeStarter := func() lfsagent.ProcessStarter {
		return lfsagent.ProcessStarterFunc(func(pCtx context.Context, _ lfsagent.ProcessRequest) (lfsagent.RunningProcess, error) {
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
				mw := io.MultiWriter(outW, &lockedBuffer{mu: &spyMu, buf: &rawStdoutSpy})
				serveErr = plfs.ServeStandaloneFileAgent(pCtx, inR, mw, wireOpts, lfsagent.DefaultServeOptions())
				_ = outW.Close()
			}()
			<-started
			t.Cleanup(func() { _ = proc.Close() })
			return proc, nil
		})
	}

	bOpts := lfsagent.DefaultBatchOptions()
	bOpts.AgentName = lfs.StandaloneFileAdapterName
	bOpts.Program = lfs.StandaloneFileAdapterName
	bOpts.Operation = lfsagent.OperationDownload
	bOpts.Remote = remoteBareDir
	bOpts.Concurrent = false
	bOpts.Concurrency = 1
	bOpts.StandaloneFileWire = true
	bOpts.Authorizer = lfsagent.ProcessAuthorizerFunc(func(context.Context, lfsagent.ProcessRequest) (bool, error) { return true, nil })
	bOpts.Starter = newPipeStarter()
	bOpts.Items = []lfsagent.ItemRequest{
		{Event: lfsagent.OperationDownload, OID: putLocal.Pair.OID.Hex(), Size: putLocal.Pair.Size},
		{Event: lfsagent.OperationDownload, OID: missingOID.Hex(), Size: 12},
	}

	wireBatchRes, _ := lfsagent.RunBatch(ctx, bOpts)
	if len(wireBatchRes.Outcomes) != 2 || !wireBatchRes.Outcomes[0].Succeeded || wireBatchRes.Outcomes[1].Err == nil {
		t.Fatalf("ServeStandaloneFileAgent outcomes = %+v", wireBatchRes.Outcomes)
	}
	if !filepath.IsAbs(wireBatchRes.Outcomes[0].DownloadPath) {
		t.Fatalf("decorated OSTree StagingTree did not yield absolute host DownloadPath: %q", wireBatchRes.Outcomes[0].DownloadPath)
	}
	dlBytes, err := os.ReadFile(wireBatchRes.Outcomes[0].DownloadPath)
	if err != nil || !bytes.Equal(dlBytes, payloadData) {
		t.Fatalf("downloaded file from decorated StagingTree mismatch: %v", err)
	}
	spyMu.Lock()
	wireTranscript := rawStdoutSpy.String()
	spyMu.Unlock()
	if strings.Contains(wireTranscript, `"code"`) {
		t.Fatalf("standalone-file wire emitted forbidden error code field: %s", wireTranscript)
	}

	// Upload via wire handler rejects host paths outside StagingTree and accepts confined staging files.
	outsideData := []byte("outside-staging-secret-payload-bytes")
	outsidePair, err := lfs.HashBytes(outsideData)
	if err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(t.TempDir(), "outside.bin")
	if err := os.WriteFile(outsideFile, outsideData, 0o600); err != nil {
		t.Fatal(err)
	}
	insideData := []byte("inside-decorated-staging-upload-bytes")
	insidePair, err := lfs.HashBytes(insideData)
	if err != nil {
		t.Fatal(err)
	}
	insideFile := filepath.Join(stageDir, "inside.bin")
	if err := os.WriteFile(insideFile, insideData, 0o600); err != nil {
		t.Fatal(err)
	}

	bUpOpts := bOpts
	bUpOpts.Operation = lfsagent.OperationUpload
	bUpOpts.Starter = newPipeStarter()
	bUpOpts.Items = []lfsagent.ItemRequest{
		{Event: lfsagent.OperationUpload, OID: outsidePair.OID.Hex(), Size: outsidePair.Size, Path: outsideFile},
		{Event: lfsagent.OperationUpload, OID: insidePair.OID.Hex(), Size: insidePair.Size, Path: insideFile},
	}
	upRes, _ := lfsagent.RunBatch(ctx, bUpOpts)
	if len(upRes.Outcomes) != 2 || upRes.Outcomes[0].Err == nil || !upRes.Outcomes[1].Succeeded {
		t.Fatalf("ServeStandaloneFileAgent upload outcomes = %+v", upRes.Outcomes)
	}

	// Regression checks:
	// 1. lfsfs.NewStandaloneFactory rejects negative LockTimeout BEFORE invoking resolver!
	var resolverInvoked atomic.Bool
	badStoreOpts := lfsfs.DefaultOptions()
	badStoreOpts.LockTimeout = -time.Second
	badFactory := lfsfs.NewStandaloneFactory(
		gitdir.NewStandaloneSubdirResolver(gitdir.StandaloneSubdirOptions{
			Subdir: lfsfs.DefaultGitSubdir,
			StorageRootResolver: gitdir.StorageRootResolverFunc(func(context.Context, filetree.Reader, string) (string, urlpolicy.Origin, error) {
				resolverInvoked.Store(true)
				return "", urlpolicy.Origin{}, nil
			}),
		}),
		badStoreOpts,
	)
	if _, _, err := badFactory.OpenStandaloneStore(ctx, lfs.StandaloneOpenRequest{Target: remoteBareDir, LocalPath: remoteBareDir}); !errors.Is(err, lfs.ErrInvalidOptions) || resolverInvoked.Load() {
		t.Fatalf("NewStandaloneFactory(negative LockTimeout) = %v (resolverInvoked=%v), want ErrInvalidOptions", err, resolverInvoked.Load())
	}

	// 2. DefaultStandaloneFileOptions() + NewStandaloneFactory works on direct local paths (`Origin.Kind == ""`),
	// AND TransferStandaloneFile accepts a narrow 2-method lfs.PayloadReadWriter (without PayloadPresence)!
	directBareDir := filepath.Join(t.TempDir(), "direct-bare.git")
	directRepo, err := gitdir.Init(ctx, directBareDir, initOpts)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(directRepo)

	directData := []byte("direct-default-options-standalone-payload")
	directPair, _ := lfs.HashBytes(directData)
	twoMethodStore := narrowMapReadWriter{
		narrowMapReader: &narrowMapReader{data: map[lfs.PayloadPair][]byte{directPair: directData}},
		narrowMapWriter: &narrowMapWriter{},
	}
	defSFOpts := plfs.DefaultStandaloneFileOptions()
	defSFOpts.Remote = directBareDir
	defSFOpts.StandaloneFactory = defFactory
	if _, err := plfs.TransferStandaloneFile(ctx, lfs.TransferUpload, twoMethodStore, []lfs.PayloadPair{directPair}, defSFOpts); err != nil {
		t.Fatalf("TransferStandaloneFile(Upload with DefaultStandaloneFileOptions + 2-method PayloadReadWriter): %v", err)
	}
	dlTwoMethod := narrowMapReadWriter{
		narrowMapReader: &narrowMapReader{},
		narrowMapWriter: &narrowMapWriter{},
	}
	if _, err := plfs.TransferStandaloneFile(ctx, lfs.TransferDownload, dlTwoMethod, []lfs.PayloadPair{directPair}, defSFOpts); err != nil || !bytes.Equal(dlTwoMethod.narrowMapWriter.data[directPair], directData) {
		t.Fatalf("TransferStandaloneFile(Download with DefaultStandaloneFileOptions + 2-method PayloadReadWriter): %v", err)
	}

	// 3. Confused-deputy guard: if StorageRootResolver resolves `<CommonDir>/config` `lfs.storage` outside `layout.CommonDir`,
	// URLPolicy MUST authorize that escaping target (`OriginRemoteConfig`)!
	forbiddenDir := filepath.Join(t.TempDir(), "forbidden-lfs-storage")
	escapeOpts := plfs.DefaultStandaloneFileOptions()
	escapeOpts.Remote = directBareDir
	escapeOpts.StandaloneFactory = lfsfs.NewStandaloneFactory(
		gitdir.NewStandaloneSubdirResolver(gitdir.StandaloneSubdirOptions{
			Subdir: lfsfs.DefaultGitSubdir,
			StorageRootResolver: gitdir.StorageRootResolverFunc(func(context.Context, filetree.Reader, string) (string, urlpolicy.Origin, error) {
				return forbiddenDir, urlpolicy.Origin{}, nil
			}),
		}),
		lfsfs.DefaultOptions(),
	)
	if _, err := plfs.UploadStandaloneFile(ctx, twoMethodStore, []lfs.PayloadPair{directPair}, escapeOpts); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("UploadStandaloneFile(escaping lfs.storage with nil URLPolicy) = %v, want ErrURLRefused", err)
	}

	// 4. Wire handler: peer-supplied `req.Remote` (`opts.Remote == ""`) requires URLPolicy consent (`OriginHelper`),
	// rejects size mismatch on upload (including size:0 declared on non-empty file), and safely handles path-remapped StagingTree!
	peerWireOpts := plfs.DefaultStandaloneFileAgentHandlerOptions()
	peerWireOpts.StagingTree = wrappedStageTree
	peerWireOpts.StandaloneFactory = defFactory
	peerHandler, err := plfs.NewStandaloneFileAgentHandler(peerWireOpts)
	if err != nil {
		t.Fatal(err)
	}
	if initWireErr := peerHandler.Init(ctx, lfsagent.InitRequest{Operation: lfsagent.OperationUpload, Remote: directBareDir}); initWireErr == nil || !strings.Contains(initWireErr.Message, "url refused") {
		t.Fatalf("Init(peer-supplied remote with nil URLPolicy) = %+v, want url refused message", initWireErr)
	}

	emptyPair, _ := lfs.HashBytes(nil)
	authedHandlerOpts := plfs.DefaultStandaloneFileAgentHandlerOptions()
	authedHandlerOpts.StagingTree = wrappedStageTree
	authedHandlerOpts.Remote = directBareDir
	authedHandlerOpts.StandaloneFactory = defFactory
	authedHandlerOpts.URLPolicy = urlpolicy.AllowAll()
	authedHandler, err := plfs.NewStandaloneFileAgentHandler(authedHandlerOpts)
	if err != nil {
		t.Fatal(err)
	}
	if initWireErr := authedHandler.Init(ctx, lfsagent.InitRequest{Operation: lfsagent.OperationUpload, Remote: directBareDir}); initWireErr != nil {
		t.Fatalf("authedHandler.Init: %+v", initWireErr)
	}
	szMismatchRes, err := authedHandler.Transfer(ctx, lfsagent.ItemRequest{
		Event: lfsagent.OperationUpload,
		OID:   emptyPair.OID.Hex(),
		Size:  0,
		Path:  insideFile,
	}, nil)
	if err != nil || szMismatchRes.Error == nil {
		t.Fatalf("Transfer(upload non-empty file with declared Size=0) = (%+v, %v), want wire error", szMismatchRes, err)
	}

	cancelHandlerOpts := plfs.DefaultStandaloneFileAgentHandlerOptions()
	cancelHandlerOpts.StagingTree = wrappedStageTree
	cancelHandlerOpts.Remote = directBareDir
	cancelHandlerOpts.StandaloneFactory = defFactory
	cancelHandlerOpts.Origin = urlpolicy.Origin{Kind: urlpolicy.OriginHelper, Source: "test"}
	cancelHandler, _ := plfs.NewStandaloneFileAgentHandler(cancelHandlerOpts)
	cancelTransRes, _ := cancelHandler.Transfer(canceledCtx, lfsagent.ItemRequest{
		Event: lfsagent.OperationDownload,
		OID:   directPair.OID.Hex(),
		Size:  directPair.Size,
	}, nil)
	if cancelTransRes.Error == nil || !strings.Contains(cancelTransRes.Error.Message, context.Canceled.Error()) {
		t.Fatalf("Transfer(canceledCtx) = %+v, want context canceled message", cancelTransRes.Error)
	}

	remapRoot := t.TempDir()
	rawRemapTree, err := filetree.OpenOS(remapRoot, filetree.OSOptions{CreateRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawRemapTree.Close() }()
	remapStage := prefixedStagingTree{inner: rawRemapTree, prefix: "sub/"}
	realSubPayload := []byte("real-confined-sub-payload-bytes")
	realSubPair, _ := lfs.HashBytes(realSubPayload)
	if err := remapStage.PublishFile(ctx, "remap.bin", realSubPayload, filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remapRoot, "remap.bin"), bytes.Repeat([]byte("Z"), len(realSubPayload)), 0o600); err != nil {
		t.Fatal(err)
	}
	remapHandlerOpts := authedHandlerOpts
	remapHandlerOpts.StagingTree = remapStage
	remapHandler, _ := plfs.NewStandaloneFileAgentHandler(remapHandlerOpts)
	_ = remapHandler.Init(ctx, lfsagent.InitRequest{Operation: lfsagent.OperationUpload, Remote: directBareDir})
	remapUpRes, err := remapHandler.Transfer(ctx, lfsagent.ItemRequest{
		Event: lfsagent.OperationUpload,
		OID:   realSubPair.OID.Hex(),
		Size:  realSubPair.Size,
		Path:  "remap.bin",
	}, nil)
	if err != nil || remapUpRes.Error != nil {
		t.Fatalf("Transfer(path-remapped StagingTree with unremapped decoy) = (%+v, %v), want streaming success", remapUpRes, err)
	}
	remapDLRes, err := remapHandler.Transfer(ctx, lfsagent.ItemRequest{
		Event: lfsagent.OperationDownload,
		OID:   realSubPair.OID.Hex(),
		Size:  realSubPair.Size,
	}, nil)
	if err != nil || remapDLRes.Error != nil || filepath.IsAbs(remapDLRes.DownloadPath) {
		t.Fatalf("Transfer(download over path-remapped StagingTree) = (%+v, %v), want relative confined path", remapDLRes, err)
	}
	gotRemapDL, err := remapStage.ReadFile(ctx, remapDLRes.DownloadPath)
	if err != nil || !bytes.Equal(gotRemapDL, realSubPayload) {
		t.Fatalf("remapStage.ReadFile(%q) = (%q, %v)", remapDLRes.DownloadPath, gotRemapDL, err)
	}
	rootEntries, _ := os.ReadDir(remapRoot)
	for _, de := range rootEntries {
		if strings.HasPrefix(de.Name(), "dl-") {
			t.Fatalf("Transfer(download over path-remapped StagingTree) leaked unremapped file %q at outer root!", de.Name())
		}
	}

	var factoryInvoked atomic.Bool
	precOpts := authedHandlerOpts
	precOpts.StandaloneFactory = lfs.StandaloneFactoryFunc(func(context.Context, lfs.StandaloneOpenRequest) (lfs.PayloadReadWriter, io.Closer, error) {
		factoryInvoked.Store(true)
		return nil, nil, nil
	})
	precHandler, _ := plfs.NewStandaloneFileAgentHandler(precOpts)
	badEvtRes, _ := precHandler.Transfer(canceledCtx, lfsagent.ItemRequest{
		Event: "bogus",
		OID:   realSubPair.OID.Hex(),
		Size:  realSubPair.Size,
	}, nil)
	if badEvtRes.Error == nil || !strings.Contains(badEvtRes.Error.Message, "unsupported standalone-file item event") || factoryInvoked.Load() {
		t.Fatalf("Transfer(bad Event, canceledCtx) = %+v (factoryInvoked=%v)", badEvtRes.Error, factoryInvoked.Load())
	}
	for _, badPath := range []string{"/outside/root/file.bin", "sub/../../outside.bin"} {
		badPathRes, _ := precHandler.Transfer(canceledCtx, lfsagent.ItemRequest{
			Event: lfsagent.OperationUpload,
			OID:   realSubPair.OID.Hex(),
			Size:  realSubPair.Size,
			Path:  badPath,
		}, nil)
		if badPathRes.Error == nil || !strings.Contains(badPathRes.Error.Message, "outside confined StagingTree") || factoryInvoked.Load() {
			t.Fatalf("Transfer(outside Path %q, canceledCtx) = %+v (factoryInvoked=%v)", badPath, badPathRes.Error, factoryInvoked.Load())
		}
	}

	// Download reader failing on Close() after PublishStream removes the staged dl-<oid>-<seq> blob from StagingTree.
	closeFailStage := filetree.NewMem(filetree.MemOptions{})
	closeFailErr := errors.New("simulated payload reader close trailer failure")
	closeFailOpts := authedHandlerOpts
	closeFailOpts.StagingTree = closeFailStage
	closeFailOpts.StandaloneFactory = lfs.StandaloneFactoryFunc(func(context.Context, lfs.StandaloneOpenRequest) (lfs.PayloadReadWriter, io.Closer, error) {
		return closeFailPayloadReader{data: realSubPayload, closeErr: closeFailErr}, nil, nil
	})
	closeFailHandler, err := plfs.NewStandaloneFileAgentHandler(closeFailOpts)
	if err != nil {
		t.Fatal(err)
	}
	if err := closeFailHandler.Init(ctx, lfsagent.InitRequest{Operation: lfsagent.OperationDownload, Remote: directBareDir}); err != nil {
		t.Fatal(err)
	}
	cfRes, err := closeFailHandler.Transfer(ctx, lfsagent.ItemRequest{
		Event: lfsagent.OperationDownload,
		OID:   realSubPair.OID.Hex(),
		Size:  realSubPair.Size,
	}, nil)
	if err != nil || cfRes.Error == nil || !strings.Contains(cfRes.Error.Message, closeFailErr.Error()) {
		t.Fatalf("Transfer(download Close error) = (%+v, %v), want item error containing %q", cfRes, err, closeFailErr)
	}
	stageEntries, err := closeFailStage.ReadDir(ctx, "")
	if err != nil || len(stageEntries) != 0 {
		t.Fatalf("StagingTree after download Close() failure = (%+v, %v), want 0 orphaned dl-* files", stageEntries, err)
	}
}

type closeFailPayloadReader struct {
	data     []byte
	closeErr error
}

func (r closeFailPayloadReader) OpenPayload(context.Context, lfs.PayloadPair, lfs.IOBounds) (io.ReadCloser, error) {
	return &errOnCloseReader{Reader: bytes.NewReader(r.data), closeErr: r.closeErr}, nil
}

func (r closeFailPayloadReader) PutPayload(context.Context, io.Reader, lfs.PutPayloadOptions) (lfs.PutPayloadResult, error) {
	return lfs.PutPayloadResult{}, lfs.ErrInvalidOptions
}

type errOnCloseReader struct {
	io.Reader
	closeErr error
}

func (r *errOnCloseReader) Close() error {
	return r.closeErr
}
