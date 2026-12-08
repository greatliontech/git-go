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
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/stipulator/stipulate"
)

func mustGlob(t *testing.T, pat string) pattern.Matcher {
	t.Helper()
	return wildmatch.Compile(pat, wildmatch.Options{Pathname: true})
}

type memProcess struct {
	stdinW  *io.PipeWriter
	stdinR  *io.PipeReader
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	done    chan struct{}
	code    int
	stderr  []byte
}

func (p *memProcess) Stdin() io.WriteCloser { return p.stdinW }
func (p *memProcess) Stdout() io.ReadCloser { return p.stdoutR }
func (p *memProcess) Stderr() []byte        { return p.stderr }
func (p *memProcess) Wait() (int, error) {
	<-p.done
	return p.code, nil
}
func (p *memProcess) Close() error {
	_ = p.stdinW.Close()
	_ = p.stdinR.Close()
	_ = p.stdoutR.Close()
	_ = p.stdoutW.Close()
	<-p.done
	return nil
}

type stubServerUnverifiedErr struct{}

func (stubServerUnverifiedErr) Error() string            { return "server unverified" }
func (stubServerUnverifiedErr) IsServerUnverified() bool { return true }

type stubInvalidClientRequestErr struct{}

func (stubInvalidClientRequestErr) Error() string                { return "invalid client request" }
func (stubInvalidClientRequestErr) IsInvalidClientRequest() bool { return true }

func TestCleanSmudgeExtensionsSelectionSkipErrorsAndFilterDriver(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-driver",
		"REQ-lfs-clean",
		"REQ-lfs-clean-pointer",
		"REQ-lfs-comparison",
		"REQ-lfs-clean-guarantee",
		"REQ-lfs-smudge-nonpointer",
		"REQ-lfs-smudge",
		"REQ-lfs-zero-payload",
		"REQ-lfs-demand-fetch",
		"REQ-lfs-skip-download-errors",
		"REQ-lfs-skip-download-boundary",
		"REQ-lfs-skip-download-report",
		"REQ-lfs-filter-selection",
		"REQ-lfs-extensions",
		"REQ-lfs-extension-program",
		"REQ-lfs-extension-command",
		"REQ-lfs-extension-permission",
		"REQ-lfs-extension-check",
		"REQ-lfs-extension-missing",
		"REQ-lfs-filter-error",
	)

	ctx := context.Background()
	store := newTier1TestPayloadStore()

	// 1. FormatExtensionCommand literal ASCII space split + empty arg preservation + `%f` substitution (`REQ-lfs-extension-command`)!
	exe, args, ok := lfs.FormatExtensionCommand(`ext-tool  "%f" --path=%f`, "dir with spaces/file.bin")
	if !ok || exe != "ext-tool" || len(args) != 3 || args[0] != "" || args[1] != `"dir with spaces/file.bin"` || args[2] != "--path=dir with spaces/file.bin" {
		t.Fatalf("unexpected FormatExtensionCommand: ok=%v exe=%q args=%#v", ok, exe, args)
	}

	// 2. Duplicate extension priority fails as ErrInvalidOptions before conversion (`REQ-lfs-extensions`).
	dupOpts := lfs.DefaultFilterOptions()
	dupOpts.Store = store
	dupOpts.Extensions = []lfs.ExtensionSpec{
		{Name: "a", Priority: 1, CleanFunc: func(_ context.Context, _ string, r io.Reader) ([]byte, error) { return io.ReadAll(r) }},
		{Name: "b", Priority: 1, CleanFunc: func(_ context.Context, _ string, r io.Reader) ([]byte, error) { return io.ReadAll(r) }},
	}
	if _, err := lfs.Clean(ctx, "a.bin", strings.NewReader("hi"), dupOpts); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("duplicate priority expected ErrInvalidOptions, got %v", err)
	}

	// 3. Extensions with priority > 9 (e.g., 5, 10, 20) where middle extension is identity:
	//    only changed steps are recorded as `ext-0-...` and `ext-1-...` (`REQ-lfs-extension-check`),
	//    and ComparisonOnly writes zero payloads/roots while producing identical pointer bytes (`REQ-lfs-comparison`)!
	xorByte := func(mask byte) lfs.ExtensionStageFunc {
		return func(_ context.Context, _ string, r io.Reader) ([]byte, error) {
			raw, err := io.ReadAll(r)
			if err != nil {
				return nil, err
			}
			out := bytes.Clone(raw)
			for i := range out {
				out[i] ^= mask
			}
			return out, nil
		}
	}
	noopStage := lfs.ExtensionStageFunc(func(_ context.Context, _ string, r io.Reader) ([]byte, error) {
		return io.ReadAll(r)
	})

	extOpts := lfs.DefaultFilterOptions()
	extOpts.Store = store
	extOpts.Extensions = []lfs.ExtensionSpec{
		{Name: "second", Priority: 20, CleanFunc: xorByte(0x55), SmudgeFunc: xorByte(0x55)},
		{Name: "noop", Priority: 10, CleanFunc: noopStage, SmudgeFunc: noopStage},
		{Name: "first", Priority: 5, CleanFunc: xorByte(0xAA), SmudgeFunc: xorByte(0xAA)},
	}

	origContent := []byte("original binary payload content\n")
	compOpts := extOpts
	compOpts.ComparisonOnly = true
	compOpts.Store = nil // proves ComparisonOnly touches zero storage!
	compClean, err := lfs.Clean(ctx, "data.bin", bytes.NewReader(origContent), compOpts)
	if err != nil || compClean.PayloadPublished {
		t.Fatalf("ComparisonOnly Clean = (%+v, %v)", compClean, err)
	}
	storedList, _ := store.StoredPayloads(ctx)
	if len(storedList) != 0 {
		t.Fatalf("ComparisonOnly Clean wrote payloads: %v", storedList)
	}

	realClean, err := lfs.Clean(ctx, "data.bin", bytes.NewReader(origContent), extOpts)
	if err != nil || !realClean.PayloadPublished {
		t.Fatalf("real Clean = (%+v, %v)", realClean, err)
	}
	if !bytes.Equal(compClean.PointerBytes, realClean.PointerBytes) {
		t.Fatalf("ComparisonOnly pointer differed from real Clean:\n%s\nvs\n%s", compClean.PointerBytes, realClean.PointerBytes)
	}
	recExts := realClean.Pointer.Extensions()
	if len(recExts) != 2 || recExts[0].Priority != 0 || recExts[0].Name != "first" || recExts[1].Priority != 1 || recExts[1].Name != "second" {
		t.Fatalf("expected only changed steps ext-0-first and ext-1-second, got %+v", recExts)
	}

	// Clean on already-pointer or empty content passes through unchanged (`REQ-lfs-clean-pointer`).
	passRes, err := lfs.Clean(ctx, "data.bin", bytes.NewReader(realClean.PointerBytes), compOpts)
	if err != nil || !passRes.Passthrough || !bytes.Equal(passRes.PointerBytes, realClean.PointerBytes) {
		t.Fatalf("Clean on pointer expected passthrough, got (%+v, %v)", passRes, err)
	}
	emptyClean, err := lfs.Clean(ctx, "empty.bin", bytes.NewReader(nil), compOpts)
	if err != nil || !emptyClean.Passthrough || len(emptyClean.PointerBytes) != 0 {
		t.Fatalf("Clean on empty expected 0-byte passthrough, got (%+v, %v)", emptyClean, err)
	}

	// Smudge applies inverse extensions in reverse pointer order independently of current configured priorities (`REQ-lfs-extensions`, `REQ-lfs-smudge`).
	reorderedSmudgeOpts := lfs.DefaultFilterOptions()
	reorderedSmudgeOpts.Store = store
	reorderedSmudgeOpts.Extensions = []lfs.ExtensionSpec{
		{Name: "first", Priority: 99, SmudgeFunc: xorByte(0xAA)},
		{Name: "second", Priority: 0, SmudgeFunc: xorByte(0x55)},
	}
	var smudgedBuf bytes.Buffer
	if _, err := lfs.Smudge(ctx, "data.bin", bytes.NewReader(realClean.PointerBytes), &smudgedBuf, reorderedSmudgeOpts); err != nil {
		t.Fatalf("Smudge with inverse extensions: %v", err)
	}
	if !bytes.Equal(smudgedBuf.Bytes(), origContent) {
		t.Fatalf("Smudge round-trip mismatch: got %q, want %q", smudgedBuf.Bytes(), origContent)
	}

	// Missing extension on smudge fails with ErrExtensionUnavailable (`REQ-lfs-extension-missing`).
	missingExtOpts := lfs.DefaultFilterOptions()
	missingExtOpts.Store = store
	if _, err := lfs.Smudge(ctx, "data.bin", bytes.NewReader(realClean.PointerBytes), &bytes.Buffer{}, missingExtOpts); !errors.Is(err, lfs.ErrExtensionUnavailable) {
		t.Fatalf("missing smudge extension expected ErrExtensionUnavailable, got %v", err)
	}

	// Wrong inverse output fails with ErrPayloadCorrupt (`REQ-lfs-extension-check`).
	corruptExtOpts := reorderedSmudgeOpts
	corruptExtOpts.Extensions = []lfs.ExtensionSpec{
		{Name: "first", Priority: 0, SmudgeFunc: xorByte(0xFF)}, // wrong key!
		{Name: "second", Priority: 1, SmudgeFunc: xorByte(0x55)},
	}
	if _, err := lfs.Smudge(ctx, "data.bin", bytes.NewReader(realClean.PointerBytes), &bytes.Buffer{}, corruptExtOpts); !errors.Is(err, lfs.ErrPayloadCorrupt) {
		t.Fatalf("corrupt smudge extension expected ErrPayloadCorrupt, got %v", err)
	}

	// 4. Excluded path selection preserves NON-CANONICAL original pointer bytes even when cached (`REQ-lfs-filter-selection`)!
	nonCanonPtr := append([]byte("\r\n"), realClean.PointerBytes...)
	selOpts := reorderedSmudgeOpts
	selOpts.Selection = lfs.PathSelection{
		Include: []pattern.Matcher{mustGlob(t, "*.bin")},
		Exclude: []pattern.Matcher{mustGlob(t, "excluded.bin")},
	}
	var exclOut bytes.Buffer
	exclRes, err := lfs.Smudge(ctx, "excluded.bin", bytes.NewReader(nonCanonPtr), &exclOut, selOpts)
	if err != nil || !exclRes.Excluded || !bytes.Equal(exclOut.Bytes(), nonCanonPtr) {
		t.Fatalf("excluded smudge must preserve exact original pointer bytes, got (%+v, %q, %v)", exclRes, exclOut.Bytes(), err)
	}

	// 5. Demand fetch + SkipDownloadErrors fallback vs fatal program refusal (`REQ-lfs-demand-fetch`, `REQ-lfs-skip-download-errors`, `REQ-lfs-skip-download-boundary`, `REQ-lfs-skip-download-report`, `REQ-lfs-extension-permission`)!
	missingPair, _ := lfs.HashBytes([]byte("remote-only-bytes"))
	nonCanonMissingPtr := []byte("version " + lfs.VersionHawserV1 + "\r\noid " + missingPair.OID.Prefixed() + "\r\nsize 17\r\n")
	collector := lfs.NewSmudgeFallbackCollector(nil)
	skipOpts := lfs.DefaultFilterOptions()
	skipOpts.Store = store
	skipOpts.FetchOnDemand = true
	skipOpts.SkipDownloadErrors = true
	skipOpts.Fallbacks = collector
	skipOpts.Fetcher = lfs.DemandFetcherFunc(func(_ context.Context, path string, p lfs.PayloadPair) error {
		return &lfs.PayloadMissingError{Op: "fetch", Pair: p, Path: path}
	})
	var fallbackOut bytes.Buffer
	fbRes, err := lfs.Smudge(ctx, "missing.bin", bytes.NewReader(nonCanonMissingPtr), &fallbackOut, skipOpts)
	if err != nil || !fbRes.UsedFallback || len(collector.Findings()) != 1 {
		t.Fatalf("SkipDownloadErrors smudge = (%+v, %v), findings=%+v", fbRes, err, collector.Findings())
	}
	canonMissingPtr, _ := lfs.EncodePointer(missingPair.OID, missingPair.Size, nil)
	if !bytes.Equal(fallbackOut.Bytes(), canonMissingPtr) {
		t.Fatalf("SkipDownloadErrors must emit canonical pointer bytes, got %q want %q", fallbackOut.Bytes(), canonMissingPtr)
	}

	// Program refusal on an extension program MUST stay fatal even under SkipDownloadErrors and ComparisonOnly (`REQ-lfs-extension-permission`, `REQ-lfs-skip-download-boundary`)!
	progDenyOpts := skipOpts
	progDenyOpts.Extensions = []lfs.ExtensionSpec{{
		Name:          "first",
		Priority:      0,
		SmudgeCommand: "ext-smudge %f",
		CleanCommand:  "ext-clean %f",
	}, {
		Name:       "second",
		Priority:   1,
		SmudgeFunc: xorByte(0x55),
	}}
	progDenyOpts.Authorizer = lfs.ProgramAuthorizerFunc(func(context.Context, lfs.ProcessRequest) (bool, error) {
		return false, nil
	})
	if _, err := lfs.Smudge(ctx, "data.bin", bytes.NewReader(realClean.PointerBytes), &bytes.Buffer{}, progDenyOpts); !errors.Is(err, lfs.ErrProgramRefused) {
		t.Fatalf("program refusal must bypass SkipDownloadErrors fallback, got %v", err)
	}
	// TLS verification failure, invalid client request, and joined fatal markers MUST bypass SkipDownloadErrors!
	tlsFailOpts := skipOpts
	tlsFailOpts.Fetcher = lfs.DemandFetcherFunc(func(context.Context, string, lfs.PayloadPair) error {
		return errors.Join(lfs.ErrEndpointUnavailable, fmt.Errorf("tls handshake: %w", stubServerUnverifiedErr{}))
	})
	if _, err := lfs.Smudge(ctx, "missing.bin", bytes.NewReader(nonCanonMissingPtr), &bytes.Buffer{}, tlsFailOpts); !errors.Is(err, stubServerUnverifiedErr{}) {
		t.Fatalf("IsServerUnverified marker (joined) must bypass SkipDownloadErrors, got %v", err)
	}
	invReqOpts := skipOpts
	invReqOpts.Fetcher = lfs.DemandFetcherFunc(func(context.Context, string, lfs.PayloadPair) error {
		return errors.Join(lfs.ErrBatchRejected, fmt.Errorf("bad request: %w", stubInvalidClientRequestErr{}))
	})
	if _, err := lfs.Smudge(ctx, "missing.bin", bytes.NewReader(nonCanonMissingPtr), &bytes.Buffer{}, invReqOpts); !errors.Is(err, stubInvalidClientRequestErr{}) {
		t.Fatalf("IsInvalidClientRequest marker (joined) must bypass SkipDownloadErrors, got %v", err)
	}
	// Bare lfs.ErrProgramRefused from ProcessStreamer must propagate directly (not wrapped as ExtensionProgramFailedError).
	bareRefusalOpts := progDenyOpts
	bareRefusalOpts.Authorizer = lfs.ProgramAuthorizerFunc(func(context.Context, lfs.ProcessRequest) (bool, error) {
		return true, nil
	})
	bareRefusalOpts.Streamer = lfs.ProcessStreamerFunc(func(context.Context, lfs.ProcessRequest) (lfs.RunningProcess, error) {
		return nil, lfs.ErrProgramRefused
	})
	if _, err := lfs.Smudge(ctx, "data.bin", bytes.NewReader(realClean.PointerBytes), &bytes.Buffer{}, bareRefusalOpts); !errors.Is(err, lfs.ErrProgramRefused) || errors.Is(err, lfs.ErrExtensionFailed) {
		t.Fatalf("bare lfs.ErrProgramRefused from ProcessStreamer = %v, want ErrProgramRefused without ErrExtensionFailed", err)
	}
	// HandleSmudgeFallback guards nil dst (no panic) and nil cause (no bogus fallback).
	parsedMissingPtr, isMissingPtr := lfs.RecognizePointer(nonCanonMissingPtr)
	if !isMissingPtr {
		t.Fatal("expected valid missing pointer")
	}
	if _, err := lfs.HandleSmudgeFallback("missing.bin", parsedMissingPtr, nil, skipOpts, errors.New("503")); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("HandleSmudgeFallback(nil dst) = %v, want ErrInvalidOptions", err)
	}
	var nilCauseOut bytes.Buffer
	var nilCauseCollector lfs.SmudgeFallbackCollector
	nilCauseOpts := skipOpts
	nilCauseOpts.Fallbacks = &nilCauseCollector
	nilCauseRes, err := lfs.HandleSmudgeFallback("missing.bin", parsedMissingPtr, &nilCauseOut, nilCauseOpts, nil)
	if err != nil || nilCauseRes.UsedFallback || nilCauseOut.Len() != 0 || len(nilCauseCollector.Findings()) != 0 {
		t.Fatalf("HandleSmudgeFallback(nil cause) = (%+v, %v, out=%d, fallbacks=%d), want zero no-op", nilCauseRes, err, nilCauseOut.Len(), len(nilCauseCollector.Findings()))
	}
	// Excluded zero-size pointer must preserve raw pointer bytes (`Excluded: true`) rather than rewriting to 0 bytes!
	zeroTextPtr := []byte("version " + lfs.VersionSpecV1 + "\noid " + lfs.EmptyPayloadOID().Prefixed() + "\nsize 0\n")
	var exclZeroOut bytes.Buffer
	exclZeroRes, err := lfs.Smudge(ctx, "excluded.bin", bytes.NewReader(zeroTextPtr), &exclZeroOut, selOpts)
	if err != nil || !exclZeroRes.Excluded || !bytes.Equal(exclZeroOut.Bytes(), zeroTextPtr) {
		t.Fatalf("excluded zero-size pointer must preserve raw bytes, got (%+v, %q, %v)", exclZeroRes, exclZeroOut.Bytes(), err)
	}

	progCompOpts := progDenyOpts
	progCompOpts.ComparisonOnly = true
	if _, err := lfs.Clean(ctx, "data.bin", bytes.NewReader(origContent), progCompOpts); !errors.Is(err, lfs.ErrProgramRefused) {
		t.Fatalf("program refusal must fail ComparisonOnly Clean, got %v", err)
	}

	// Program execution when permitted (`REQ-lfs-extension-program`), including dotted extension name `prog.upper`:
	progOKOpts := lfs.DefaultFilterOptions()
	progOKOpts.Store = store
	progOKOpts.Extensions = []lfs.ExtensionSpec{{
		Name:         "prog.upper",
		Priority:     0,
		CleanCommand: "upper-tool %f",
	}}
	progOKOpts.Authorizer = lfs.ProgramAuthorizerFunc(func(context.Context, lfs.ProcessRequest) (bool, error) {
		return true, nil
	})
	progOKOpts.Streamer = lfs.ProcessStreamerFunc(func(_ context.Context, _ lfs.ProcessRequest) (lfs.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		p := &memProcess{stdinW: inW, stdinR: inR, stdoutR: outR, stdoutW: outW, done: make(chan struct{})}
		started := make(chan struct{})
		go func() {
			close(started)
			defer close(p.done)
			data, _ := io.ReadAll(inR)
			_ = inR.Close()
			_, _ = outW.Write(bytes.ToUpper(data))
			_ = outW.Close()
		}()
		<-started
		t.Cleanup(func() { _ = p.Close() })
		return p, nil
	})
	progCleanRes, err := lfs.Clean(ctx, "hello.txt", strings.NewReader("abc"), progOKOpts)
	if err != nil || len(progCleanRes.Pointer.Extensions()) != 1 || progCleanRes.Pointer.Extensions()[0].Name != "prog.upper" {
		t.Fatalf("extension program Clean = (%+v, %v)", progCleanRes, err)
	}

	// Extension program exiting non-zero early on a >128KiB input must NOT deadlock on pipe buffer and MUST report exit code + redacted stderr rather than raw EPIPE!
	earlyExitOpts := progOKOpts
	earlyExitOpts.Streamer = lfs.ProcessStreamerFunc(func(_ context.Context, _ lfs.ProcessRequest) (lfs.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		p := &memProcess{
			stdinW:  inW,
			stdinR:  inR,
			stdoutR: outR,
			stdoutW: outW,
			done:    make(chan struct{}),
			code:    17,
			stderr:  []byte("fatal: https://user:topsecret@example.com/key"),
		}
		started := make(chan struct{})
		go func() {
			close(started)
			defer close(p.done)
			_ = inR.Close()
			_ = outW.Close()
		}()
		<-started
		t.Cleanup(func() { _ = p.Close() })
		return p, nil
	})
	_, earlyErr := lfs.Clean(ctx, "big.bin", bytes.NewReader(bytes.Repeat([]byte("z"), 128*1024)), earlyExitOpts)
	var extFail *lfs.ExtensionProgramFailedError
	if !errors.As(earlyErr, &extFail) || !extFail.HasExit || extFail.ExitCode != 17 || strings.Contains(extFail.Error(), "topsecret") {
		t.Fatalf("expected ExtensionProgramFailedError(exit=17, redacted), got %v", earlyErr)
	}

	// 6. `NewFilterDriver` clean/smudge and option precedence!
	wtFilter, err := lfs.NewFilterDriver(lfs.FilterOptions{Store: store, Bounds: lfs.DefaultIOBounds()})
	if err != nil {
		t.Fatal(err)
	}
	// ComparisonOnly on FilterRequest computes canonical pointer without storing payload (`REQ-lfs-comparison`)!
	cmpRC, err := wtFilter.Convert(ctx, lfs.FilterRequest{Path: "cmp-only.bin", Direction: lfs.FilterClean, ComparisonOnly: true}, strings.NewReader("ephemeral comparison payload"))
	if err != nil {
		t.Fatal(err)
	}
	cmpPtrBytes, _ := io.ReadAll(cmpRC)
	_ = cmpRC.Close()
	cmpPtr, err := lfs.ParsePointer(cmpPtrBytes)
	if err != nil {
		t.Fatal(err)
	}
	if hasCmp, _ := store.HasPayload(ctx, cmpPtr.Pair()); hasCmp {
		t.Fatalf("ComparisonOnly FilterRequest must not persist payload to store")
	}

	cleanRC, err := wtFilter.Convert(ctx, lfs.FilterRequest{Path: "wt.bin", Direction: lfs.FilterClean}, strings.NewReader("worktree payload"))
	if err != nil {
		t.Fatal(err)
	}
	wtPtrBytes, _ := io.ReadAll(cleanRC)
	_ = cleanRC.Close()
	smudgeRC, err := wtFilter.Convert(ctx, lfs.FilterRequest{Path: "wt.bin", Direction: lfs.FilterSmudge}, bytes.NewReader(wtPtrBytes))
	if err != nil {
		t.Fatal(err)
	}
	wtRoundTrip, _ := io.ReadAll(smudgeRC)
	_ = smudgeRC.Close()
	if string(wtRoundTrip) != "worktree payload" {
		t.Fatalf("NewFilterDriver round-trip = %q", wtRoundTrip)
	}

	// Local option validation precedes already-raised cancellation (`REQ-lfs-precedence`).
	cancelledFilterCtx, cancelFilter := context.WithCancel(ctx)
	cancelFilter()
	noStoreDrv, err := lfs.NewFilterDriver(lfs.DefaultFilterOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := noStoreDrv.Convert(cancelledFilterCtx, lfs.FilterRequest{Path: "a.bin", Direction: lfs.FilterDirection(99)}, strings.NewReader("x")); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("invalid Direction on cancelled ctx = %v, want ErrInvalidOptions", err)
	}
	if _, err := noStoreDrv.Convert(cancelledFilterCtx, lfs.FilterRequest{Path: "a.bin", Direction: lfs.FilterClean}, nil); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("nil src on cancelled ctx = %v, want ErrInvalidOptions", err)
	}
	if _, err := noStoreDrv.Convert(cancelledFilterCtx, lfs.FilterRequest{Path: "a.bin", Direction: lfs.FilterClean}, strings.NewReader("x")); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("nil Store on cancelled ctx = %v, want ErrInvalidOptions", err)
	}
	var nilDrvFn lfs.FilterDriverFunc
	if _, err := nilDrvFn.Convert(cancelledFilterCtx, lfs.FilterRequest{Path: "a.bin", Direction: lfs.FilterClean}, strings.NewReader("x")); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("nil FilterDriverFunc on cancelled ctx = %v, want ErrInvalidOptions", err)
	}

	// Clean stalling after >1024-byte header prefix aborts promptly with ErrLimitExceeded without worker races!
	prClean, pwClean := io.Pipe()
	defer func() {
		_ = pwClean.Close()
		_ = prClean.Close()
	}()
	var wgClean sync.WaitGroup
	defer wgClean.Wait()
	wgClean.Add(1)
	go func() {
		defer wgClean.Done()
		_, _ = pwClean.Write(bytes.Repeat([]byte("k"), 2048))
	}()
	cleanIdleOpts := lfs.DefaultFilterOptions()
	cleanIdleOpts.Store = store
	cleanIdleOpts.Bounds.IdleTimeout = 25 * time.Millisecond
	if _, err := lfs.Clean(ctx, "stalled.bin", prClean, cleanIdleOpts); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("Clean(post-1024B stalled pipe) = %v, want ErrLimitExceeded", err)
	}

	// 7. Post-EOF hung extension Wait aborts under IdleTimeout, and nil/typed-nil Streamer or ProgramRefusedError returns lfs.ErrProgramRefused without double-wrapping!
	hungExtOpts := progOKOpts
	hungExtOpts.Bounds.IdleTimeout = 25 * time.Millisecond
	hungExtOpts.Streamer = lfs.ProcessStreamerFunc(func(_ context.Context, _ lfs.ProcessRequest) (lfs.RunningProcess, error) {
		return newCloseWakingExtProcess(t, []byte("ABC")), nil
	})
	if _, hungErr := lfs.Clean(ctx, "hung-wait.txt", strings.NewReader("abc"), hungExtOpts); !errors.Is(hungErr, lfs.ErrLimitExceeded) {
		t.Fatalf("Clean(post-EOF hung extension Wait) = %v, want ErrLimitExceeded", hungErr)
	}

	nilStreamerOpts := progOKOpts
	nilStreamerOpts.Streamer = nil
	if _, err := lfs.Clean(ctx, "x.txt", strings.NewReader("abc"), nilStreamerOpts); !errors.Is(err, lfs.ErrProgramRefused) {
		t.Fatalf("Clean(Streamer=nil) = %v, want ErrProgramRefused", err)
	}
	typedNilStreamerOpts := progOKOpts
	typedNilStreamerOpts.Streamer = lfs.ProcessStreamerFunc(nil)
	if _, err := lfs.Clean(ctx, "x.txt", strings.NewReader("abc"), typedNilStreamerOpts); !errors.Is(err, lfs.ErrProgramRefused) {
		t.Fatalf("Clean(ProcessStreamerFunc(nil)) = %v, want ErrProgramRefused", err)
	}
	origProgRefused := &lfs.ProgramRefusedError{Program: "ext", Reason: "denied"}
	noDoubleWrapOpts := progOKOpts
	noDoubleWrapOpts.Authorizer = lfs.ProgramAuthorizerFunc(func(context.Context, lfs.ProcessRequest) (bool, error) {
		return false, origProgRefused
	})
	if _, err := lfs.Clean(ctx, "x.txt", strings.NewReader("abc"), noDoubleWrapOpts); err != origProgRefused {
		t.Fatalf("Clean(Authorizer *ProgramRefusedError) = %v, want exact origProgRefused", err)
	}
}

type closeWakingExtProcess struct {
	inR     *io.PipeReader
	inW     *io.PipeWriter
	outR    *io.PipeReader
	outW    *io.PipeWriter
	done    chan struct{}
	closeMu sync.Once
}

func newCloseWakingExtProcess(t *testing.T, outBytes []byte) *closeWakingExtProcess {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &closeWakingExtProcess{inR: inR, inW: inW, outR: outR, outW: outW, done: make(chan struct{})}
	started := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		close(started)
		defer wg.Done()
		_, _ = io.Copy(io.Discard, inR)
		_, _ = outW.Write(outBytes)
		_ = outW.Close()
		// Stay alive until Close() closes p.done!
	}()
	<-started
	t.Cleanup(func() {
		_ = p.Close()
		wg.Wait()
	})
	return p
}

func (p *closeWakingExtProcess) Stdin() io.WriteCloser { return p.inW }
func (p *closeWakingExtProcess) Stdout() io.ReadCloser { return p.outR }
func (p *closeWakingExtProcess) Stderr() []byte        { return nil }
func (p *closeWakingExtProcess) Wait() (int, error) {
	<-p.done
	return 1, nil
}
func (p *closeWakingExtProcess) Close() error {
	p.closeMu.Do(func() {
		_ = p.inR.Close()
		_ = p.inW.Close()
		_ = p.outR.Close()
		_ = p.outW.Close()
		close(p.done)
	})
	return nil
}
