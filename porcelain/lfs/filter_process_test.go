package lfs_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/lfs"
	plfs "github.com/greatliontech/git-go/porcelain/lfs"
	lfsmem "github.com/greatliontech/git-go/stores/lfs/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree/filterproto"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestFilterProcessAndDelayedHandler(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-process",
		"REQ-lfs-skip-download-errors",
		"REQ-lfs-skip-download-boundary",
		"REQ-lfs-skip-download-report",
	)

	ctx := context.Background()
	store := lfsmem.New(lfsmem.Options{})

	// 1. Version-2 pkt-line `filter-process` handler (`REQ-lfs-process`).
	procHandler, err := plfs.NewFilterProcessHandler(lfs.FilterOptions{Store: store, Bounds: lfs.DefaultIOBounds()})
	if err != nil {
		t.Fatal(err)
	}
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	var srvWG sync.WaitGroup
	var srvErr error
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		srvErr = filterproto.Serve(ctx, c2sR, s2cW, procHandler, filterproto.DefaultServerOptions())
		_ = s2cW.Close()
	}()

	conn := filterproto.NewStreamConn(s2cR, c2sW, func() error {
		_ = c2sW.Close()
		_ = s2cR.Close()
		return nil
	})
	sessOpts := filterproto.DefaultClientOptions()
	sessOpts.Driver = "lfs"
	sess, err := filterproto.NewClientConn(conn, sessOpts)
	if err != nil {
		_ = conn.Close()
		srvWG.Wait()
		t.Fatalf("filterproto.NewClientConn: %v", err)
	}
	caps, err := sess.Capabilities(ctx)
	if err != nil {
		_ = sess.Close()
		srvWG.Wait()
		t.Fatalf("sess.Capabilities: %v", err)
	}
	if caps&filterproto.CapDelay != 0 {
		t.Fatalf("non-delayed handler must not advertise CapDelay (`REQ-lfs-process`)")
	}
	fRC, err := sess.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "multi-1.bin",
	}, strings.NewReader("streamed via pktline 1"))
	if err != nil {
		t.Fatalf("filterproto Clean: %v", err)
	}
	procCleanOut, _ := io.ReadAll(fRC)
	_ = fRC.Close()

	sRC, err := sess.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "multi-1.bin",
	}, bytes.NewReader(procCleanOut))
	if err != nil {
		t.Fatalf("filterproto Smudge: %v", err)
	}
	procSmudgeOut, _ := io.ReadAll(sRC)
	_ = sRC.Close()
	if string(procSmudgeOut) != "streamed via pktline 1" {
		t.Fatalf("filterproto Smudge = %q", procSmudgeOut)
	}
	_ = sess.Close()
	srvWG.Wait()
	if srvErr != nil {
		t.Fatalf("filterproto.Serve: %v", srvErr)
	}

	// 2. End-to-end `NewDelayedFilterProcessHandler` + `filterproto.Client` (`CanDelay: true` enqueue -> `list_available_blobs` -> `CanDelay: false` empty-body retrieval)!
	delayedContent := []byte("async-downloaded-lfs-asset-bytes")
	delayedPair, _ := lfs.HashBytes(delayedContent)
	delayedPtrBytes, _ := lfs.EncodePointer(delayedPair.OID, delayedPair.Size, nil)

	sched := &testDelayedScheduler{
		store:   store,
		content: delayedContent,
	}
	delayHandler, err := plfs.NewDelayedFilterProcessHandler(lfs.FilterOptions{Store: store, Bounds: lfs.DefaultIOBounds()}, sched)
	if err != nil {
		t.Fatalf("NewDelayedFilterProcessHandler: %v", err)
	}
	dc2sR, dc2sW := io.Pipe()
	ds2cR, ds2cW := io.Pipe()
	var dSrvWG sync.WaitGroup
	var dSrvErr error
	dSrvWG.Add(1)
	go func() {
		defer dSrvWG.Done()
		dSrvErr = filterproto.Serve(ctx, dc2sR, ds2cW, delayHandler, filterproto.ServerOptions{
			Capabilities: filterproto.AllCapabilities,
		})
		_ = ds2cW.Close()
	}()
	dConn := filterproto.NewStreamConn(ds2cR, dc2sW, func() error {
		_ = dc2sW.Close()
		_ = ds2cR.Close()
		return nil
	})
	dSess, err := filterproto.NewClientConn(dConn, filterproto.DefaultClientOptions())
	if err != nil {
		_ = dConn.Close()
		dSrvWG.Wait()
		t.Fatalf("NewClientConn(delay): %v", err)
	}
	dCaps, err := dSess.Capabilities(ctx)
	if err != nil || dCaps&filterproto.CapDelay == 0 {
		_ = dSess.Close()
		dSrvWG.Wait()
		t.Fatalf("expected CapDelay advertised on NewDelayedFilterProcessHandler, got caps=%v err=%v", dCaps, err)
	}
	dStream, wasDelayed, err := dSess.Start(ctx, filterproto.Request{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "delayed/asset.bin",
		CanDelay:  true,
	}, bytes.NewReader(delayedPtrBytes))
	if err != nil || !wasDelayed {
		_ = dSess.Close()
		dSrvWG.Wait()
		t.Fatalf("expected delayed smudge response, got wasDelayed=%v err=%v", wasDelayed, err)
	}
	if err := dSess.DrainDelayed(ctx); err != nil {
		_ = dSess.Close()
		dSrvWG.Wait()
		t.Fatalf("DrainDelayed: %v", err)
	}
	dGot, err := io.ReadAll(dStream)
	_ = dStream.Close()
	if err != nil || !bytes.Equal(dGot, delayedContent) {
		_ = dSess.Close()
		dSrvWG.Wait()
		t.Fatalf("delayed smudge retrieved %q (err=%v), want %q", dGot, err, delayedContent)
	}
	_ = dSess.Close()
	dSrvWG.Wait()
	if dSrvErr != nil {
		t.Fatalf("delayed filterproto.Serve: %v", dSrvErr)
	}

	// 3. Delayed scheduler failure with `SkipDownloadErrors: true` emits canonical pointer bytes and records a fallback finding,
	// while `transport.ErrServerUnverified` bypasses `SkipDownloadErrors` cleanly across the decoupled boundary!
	missingPair, _ := lfs.HashBytes([]byte("remote-only-bytes"))
	nonCanonMissingPtr := []byte("version " + lfs.VersionHawserV1 + "\r\noid " + missingPair.OID.Prefixed() + "\r\nsize 17\r\n")
	canonMissingPtr, _ := lfs.EncodePointer(missingPair.OID, missingPair.Size, nil)

	fbCollector := &lfs.SmudgeFallbackCollector{}
	fbDelayOpts := lfs.FilterOptions{
		Store:              store,
		Bounds:             lfs.DefaultIOBounds(),
		SkipDownloadErrors: true,
		Fallbacks:          fbCollector,
	}
	failSched := &failingDelayedScheduler{err: &lfs.EndpointUnavailableError{Op: "batch", Endpoint: "https://lfs.example.com", Reason: "503"}}
	fbDelayHandler, err := plfs.NewDelayedFilterProcessHandler(fbDelayOpts, failSched)
	if err != nil {
		t.Fatal(err)
	}
	fbResp, err := fbDelayHandler.HandleFilter(ctx, filterproto.ServerRequest{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "fallback-delayed.bin",
		CanDelay:  true,
	}, bytes.NewReader(nonCanonMissingPtr))
	if err != nil || fbResp.Status != filterproto.StatusSuccess || len(fbCollector.Findings()) != 1 {
		t.Fatalf("SkipDownloadErrors on delayed enqueue failure = (status=%v, err=%v, findings=%d)", fbResp.Status, err, len(fbCollector.Findings()))
	}
	fbBytes, _ := io.ReadAll(fbResp.Content)
	if !bytes.Equal(fbBytes, canonMissingPtr) {
		t.Fatalf("expected canonical pointer bytes on delayed fallback, got %q", fbBytes)
	}

	tlsSched := &failingDelayedScheduler{err: fmt.Errorf("tls handshake: %w", transport.ErrServerUnverified)}
	tlsDelayHandler, err := plfs.NewDelayedFilterProcessHandler(fbDelayOpts, tlsSched)
	if err != nil {
		t.Fatal(err)
	}
	tlsResp, err := tlsDelayHandler.HandleFilter(ctx, filterproto.ServerRequest{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "tls-fail.bin",
		CanDelay:  true,
	}, bytes.NewReader(nonCanonMissingPtr))
	if err != nil || tlsResp.Status != filterproto.StatusError {
		t.Fatalf("transport.ErrServerUnverified must bypass SkipDownloadErrors (StatusError), got (status=%v, err=%v)", tlsResp.Status, err)
	}
	tlsSmudgeOpts := fbDelayOpts
	tlsSmudgeOpts.FetchOnDemand = true
	tlsSmudgeOpts.Fetcher = lfs.DemandFetcherFunc(func(context.Context, string, lfs.PayloadPair) error {
		return fmt.Errorf("tls handshake: %w", transport.ErrServerUnverified)
	})
	if _, sErr := lfs.Smudge(ctx, "tls-fail.bin", bytes.NewReader(nonCanonMissingPtr), &bytes.Buffer{}, tlsSmudgeOpts); !errors.Is(sErr, transport.ErrServerUnverified) {
		t.Fatalf("lfs.Smudge with transport.ErrServerUnverified = %v, want ErrServerUnverified", sErr)
	}
}

type failingDelayedScheduler struct {
	err error
}

func (f *failingDelayedScheduler) StartDelayedSmudge(context.Context, string, lfs.Pointer) error {
	return f.err
}

func (f *failingDelayedScheduler) ReadyPaths(context.Context) ([]string, error) {
	return nil, nil
}

type testDelayedScheduler struct {
	mu      sync.Mutex
	store   *lfsmem.Store
	content []byte
	ready   []string
}

func (s *testDelayedScheduler) StartDelayedSmudge(ctx context.Context, path string, ptr lfs.Pointer) error {
	if _, err := s.store.PutPayload(ctx, bytes.NewReader(s.content), lfs.PutPayloadOptions{
		Expected: ptr.Pair(),
		Bounds:   lfs.DefaultIOBounds(),
	}); err != nil {
		return err
	}
	s.mu.Lock()
	s.ready = append(s.ready, path)
	s.mu.Unlock()
	return nil
}

func (s *testDelayedScheduler) ReadyPaths(_ context.Context) ([]string, error) {
	s.mu.Lock()
	out := s.ready
	s.ready = nil
	s.mu.Unlock()
	return out, nil
}
