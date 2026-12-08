package filter_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/git-go/worktree/filterproto"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDriverAdaptersAndRegistry(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-driver-selection",
		"REQ-content-filter-functions",
	)

	ctx := context.Background()
	var nilStream filter.DriverStreamFunc
	rc, handled, err := nilStream.ApplyDriver(ctx, filter.DriverRequest{Path: "a.txt", Direction: worktree.FilterClean}, strings.NewReader("in"))
	if err != nil || handled || rc != nil {
		t.Fatalf("nil DriverStreamFunc = (%v, %v, %v), want (nil, false, nil)", rc, handled, err)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := nilStream.ApplyDriver(cancelledCtx, filter.DriverRequest{}, strings.NewReader("in")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled nil DriverStreamFunc = %v, want context.Canceled", err)
	}

	var nilReg filter.DriverRegistryFunc
	if _, ok := nilReg.LookupDriver("lfs"); ok {
		t.Fatal("nil DriverRegistryFunc must return false")
	}

	m := map[string]filter.Driver{
		"upper": {Required: true},
	}
	reg := filter.MapDriverRegistry(m)
	m["upper"] = filter.Driver{Required: false}
	m["extra"] = filter.Driver{Required: true}

	gotDrv, ok := reg.LookupDriver("upper")
	if !ok || !gotDrv.Required {
		t.Fatalf("MapDriverRegistry did not clone input map: (%+v, %v)", gotDrv, ok)
	}
	if _, ok := reg.LookupDriver("extra"); ok {
		t.Fatal("MapDriverRegistry leaked post-construction map mutation")
	}

	for _, k := range []filter.DriverFallbackKind{filter.FallbackMissingDriver, filter.FallbackFailedDriver} {
		if !k.Valid() || k.String() == "" {
			t.Fatalf("expected DriverFallbackKind %v to be valid", k)
		}
	}
	if filter.DriverFallbackKind(0).Valid() || filter.DriverFallbackKind(9).Valid() || filter.DriverFallbackKind(9).String() == "" {
		t.Fatal("out-of-domain DriverFallbackKind must be invalid")
	}

	// Empty MapDriverRegistry returns false on lookup.
	emptyReg := filter.MapDriverRegistry(nil)
	if _, ok := emptyReg.LookupDriver("any"); ok {
		t.Fatal("empty MapDriverRegistry must return false")
	}
}

func TestDriverSelectionContextMissingFailurePassthroughAndRefusal(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-driver-selection",
		"REQ-content-filter-driver-context",
		"REQ-content-filter-driver-required",
		"REQ-content-filter-driver-unconfigured-in",
		"REQ-content-filter-driver-absent-direction",
		"REQ-content-filter-driver-failure",
		"REQ-content-filter-driver-passthrough",
		"REQ-content-filter-driver-failure-data",
		"REQ-content-filter-programs",
		"REQ-content-filter-functions",
		"REQ-content-filter-source-error",
	)

	ctx := context.Background()

	// Set, Unset, and Unspecified `filter` states select no driver even when a
	// driver named "true" or "filter" exists in the registry.
	invoked := false
	spyReg := filter.MapDriverRegistry(map[string]filter.Driver{
		"true": {
			Required: true,
			Clean: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, _ io.Reader) (io.ReadCloser, bool, error) {
				invoked = true
				return nil, false, errors.New("unexpected")
			}),
		},
	})
	for _, st := range []attr.State{attr.UnspecifiedState(), attr.SetState(), attr.UnsetState()} {
		conv := filter.NewConverter(filter.Options{Drivers: spyReg})
		out, _ := mustConvertBytes(t, conv, filter.Request{
			Path:       "doc.txt",
			Direction:  worktree.FilterClean,
			Attributes: opt.Of(filter.ResolvedAttributes{Filter: st}),
		}, []byte("raw"))
		if invoked || string(out) != "raw" {
			t.Fatalf("filter state %v invoked driver or altered bytes: invoked=%v out=%q", st, invoked, out)
		}
	}

	// Verify DriverRequest receives full inbound and outbound context.
	var capturedClean, capturedSmudge filter.DriverRequest
	ctxReg := filter.MapDriverRegistry(map[string]filter.Driver{
		"inspect": {
			Clean: filter.DriverStreamFunc(func(_ context.Context, req filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
				capturedClean = req
				data, err := io.ReadAll(src)
				if err != nil {
					return nil, false, err
				}
				return io.NopCloser(bytes.NewReader(bytes.ToUpper(data))), true, nil
			}),
			Smudge: filter.DriverStreamFunc(func(_ context.Context, req filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
				capturedSmudge = req
				data, err := io.ReadAll(src)
				if err != nil {
					return nil, false, err
				}
				return io.NopCloser(bytes.NewReader(bytes.ToLower(data))), true, nil
			}),
		},
	})
	convCtx := filter.NewConverter(filter.Options{Drivers: ctxReg})
	recSlice := []byte("old-index-bytes")
	cleanOut, _ := mustConvertBytes(t, convCtx, filter.Request{
		Path:            "src/app.txt",
		Direction:       worktree.FilterClean,
		Attributes:      opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("inspect")}),
		ComparisonOnly:  true,
		Renormalize:     true,
		RecordedContent: recSlice,
	}, []byte("hello"))
	recSlice[0] = 'X' // verify defensive copy
	if string(cleanOut) != "HELLO" ||
		capturedClean.Path != "src/app.txt" ||
		!capturedClean.ComparisonOnly ||
		!capturedClean.Renormalize ||
		capturedClean.RecordedContent == nil ||
		string(capturedClean.RecordedContent) != "old-index-bytes" {
		t.Fatalf("capturedClean = %+v, out=%q", capturedClean, cleanOut)
	}
	// Empty non-nil RecordedContent ([]byte{}) stays non-nil, distinct from nil (absent).
	mustConvertBytes(t, convCtx, filter.Request{
		Path:            "src/app.txt",
		Direction:       worktree.FilterClean,
		Attributes:      opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("inspect")}),
		RecordedContent: []byte{},
	}, []byte("hello"))
	if capturedClean.RecordedContent == nil || len(capturedClean.RecordedContent) != 0 {
		t.Fatalf("empty non-nil RecordedContent = %#v, want non-nil len 0", capturedClean.RecordedContent)
	}
	mustConvertBytes(t, convCtx, filter.Request{
		Path:       "src/app.txt",
		Direction:  worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("inspect")}),
	}, []byte("hello"))
	if capturedClean.RecordedContent != nil {
		t.Fatalf("absent RecordedContent = %#v, want nil", capturedClean.RecordedContent)
	}

	refName := reference.MustNewName("refs/heads/main")
	treeishID := mustComputeBlobID(t, object.SHA1, []byte("tree"))
	blobID := mustComputeBlobID(t, object.SHA1, []byte("blob"))
	smudgeOut, _ := mustConvertBytes(t, convCtx, filter.Request{
		Path:            "src/app.txt",
		Direction:       worktree.FilterSmudge,
		Attributes:      opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("inspect")}),
		CheckoutRef:     refName,
		CheckoutTreeish: treeishID,
		CheckoutBlob:    blobID,
	}, []byte("WORLD"))
	if string(smudgeOut) != "world" ||
		capturedSmudge.CheckoutRef != refName ||
		capturedSmudge.CheckoutTreeish != treeishID ||
		capturedSmudge.CheckoutBlob != blobID {
		t.Fatalf("capturedSmudge = %+v, out=%q", capturedSmudge, smudgeOut)
	}

	// Unconfigured driver inbound: fails with ErrFilterMissing unless AllowMissingDriver=true,
	// whereas unconfigured driver outbound passes through even when AllowMissingDriver=false.
	strictMissing := filter.NewConverter(filter.Options{})
	if _, err := strictMissing.ConvertStream(ctx, filter.Request{
		Path:       "a.txt",
		Direction:  worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("unconfigured")}),
	}, strings.NewReader("a\r\n")); !errors.Is(err, filter.ErrFilterMissing) {
		t.Fatalf("expected ErrFilterMissing for unconfigured inbound driver, got %v", err)
	}

	outUnconfSmudge, outRes := mustConvertBytes(t, strictMissing, filter.Request{
		Path:       "a.txt",
		Direction:  worktree.FilterSmudge,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("unconfigured")}),
	}, []byte("stored"))
	if string(outUnconfSmudge) != "stored" || len(outRes.Fallbacks) != 0 {
		t.Fatalf("unconfigured outbound = (%q, %+v), want unchanged with no fallback", outUnconfSmudge, outRes)
	}

	allowMissing := filter.NewConverter(filter.Options{AllowMissingDriver: true})
	inPass, inPassRes := mustConvertBytes(t, allowMissing, filter.Request{
		Path:      "a.txt",
		Direction: worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{
			Text:   attr.SetState(),
			Filter: attr.ValueState("unconfigured"),
		}),
	}, []byte("line\r\n"))
	if string(inPass) != "line\n" {
		t.Fatalf("missing-driver passthrough must retain EOL conversion: got %q", inPass)
	}
	if len(inPassRes.Fallbacks) != 1 || inPassRes.Fallbacks[0].Kind != filter.FallbackMissingDriver || inPassRes.Fallbacks[0].Driver != "unconfigured" {
		t.Fatalf("Fallbacks = %+v, want [FallbackMissingDriver]", inPassRes.Fallbacks)
	}

	// Required driver lacking direction fails with ErrFilterMissing; optional lacking direction passes through.
	dirReg := filter.MapDriverRegistry(map[string]filter.Driver{
		"req-clean-only": {
			Required: true,
			Clean: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
				return io.NopCloser(src), true, nil
			}),
		},
		"opt-clean-only": {
			Required: false,
			Clean: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
				return io.NopCloser(src), true, nil
			}),
		},
	})
	convDir := filter.NewConverter(filter.Options{Drivers: dirReg, AllowMissingDriver: true, AllowFailedDriver: true})
	if _, err := convDir.ConvertStream(ctx, filter.Request{
		Path:       "a.txt",
		Direction:  worktree.FilterSmudge,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("req-clean-only")}),
	}, strings.NewReader("x")); !errors.Is(err, filter.ErrFilterMissing) {
		t.Fatalf("required driver missing smudge = %v, want ErrFilterMissing", err)
	}
	optAbsentOut, optAbsentRes := mustConvertBytes(t, convDir, filter.Request{
		Path:       "a.txt",
		Direction:  worktree.FilterSmudge,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("opt-clean-only")}),
	}, []byte("unchanged"))
	if string(optAbsentOut) != "unchanged" || len(optAbsentRes.Fallbacks) != 0 {
		t.Fatalf("optional absent direction = (%q, %+v)", optAbsentOut, optAbsentRes)
	}

	// Optional driver failure after partial output without reading full stdin:
	// - When AllowFailedDriver=false: fails with ErrFilterFailed.
	// - When AllowFailedDriver=true: discards partial output, drains remaining
	//   input bytes, retains subsequent conversions, and records FallbackFailedDriver.
	partialFailStream := filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
		// Read only 2 bytes of src, then emit partial output followed by error!
		var prefix [2]byte
		_, _ = src.Read(prefix[:])
		r := newChunkedReader([]byte("CORRUPT-PARTIAL"), 4)
		r.terminal = errors.New("driver exploded mid-stream")
		return r, true, nil
	})
	failReg := filter.MapDriverRegistry(map[string]filter.Driver{
		"opt-fail": {Required: false, Clean: partialFailStream, Smudge: partialFailStream},
		"req-fail": {Required: true, Clean: partialFailStream},
	})

	strictFailConv := filter.NewConverter(filter.Options{Drivers: failReg, AllowFailedDriver: false})
	stFail, err := strictFailConv.ConvertStream(ctx, filter.Request{
		Path:       "a.txt",
		Direction:  worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("opt-fail")}),
	}, strings.NewReader("full input\r\n"))
	if err == nil {
		_, err = io.ReadAll(stFail)
		_ = stFail.Close()
	}
	if !errors.Is(err, filter.ErrFilterFailed) {
		t.Fatalf("optional failing driver with AllowFailedDriver=false: got %v, want ErrFilterFailed", err)
	}

	// Required failing driver never falls back even when AllowFailedDriver=true.
	allowFailConv := filter.NewConverter(filter.Options{Drivers: failReg, AllowFailedDriver: true})
	stReqFail, err := allowFailConv.ConvertStream(ctx, filter.Request{
		Path:       "a.txt",
		Direction:  worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("req-fail")}),
	}, strings.NewReader("full input\r\n"))
	if err == nil {
		_, err = io.ReadAll(stReqFail)
		_ = stReqFail.Close()
	}
	if !errors.Is(err, filter.ErrFilterFailed) {
		t.Fatalf("required failing driver with AllowFailedDriver=true: got %v, want ErrFilterFailed", err)
	}

	// Optional failing driver with AllowFailedDriver=true (both buffered with EOL and terminal without EOL):
	fbCleanOut, fbCleanRes := mustConvertBytes(t, allowFailConv, filter.Request{
		Path:      "a.txt",
		Direction: worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{
			Text:   attr.SetState(),
			Filter: attr.ValueState("opt-fail"),
		}),
	}, []byte("full input\r\n"))
	if string(fbCleanOut) != "full input\n" {
		t.Fatalf("failed-driver passthrough with EOL: got %q, want %q", fbCleanOut, "full input\n")
	}
	if len(fbCleanRes.Fallbacks) != 1 ||
		fbCleanRes.Fallbacks[0].Kind != filter.FallbackFailedDriver ||
		!errors.Is(fbCleanRes.Fallbacks[0].Err, filter.ErrFilterFailed) {
		t.Fatalf("failed-driver fallback record = %+v", fbCleanRes.Fallbacks)
	}

	fbSmudgeOut, fbSmudgeRes := mustConvertBytes(t, allowFailConv, filter.Request{
		Path:      "a.txt",
		Direction: worktree.FilterSmudge,
		Attributes: opt.Of(filter.ResolvedAttributes{
			Text:   attr.SetState(),
			EOL:    attr.ValueState("crlf"),
			Filter: attr.ValueState("opt-fail"),
		}),
	}, []byte("stored\n"))
	if string(fbSmudgeOut) != "stored\r\n" || len(fbSmudgeRes.Fallbacks) != 1 {
		t.Fatalf("outbound failed-driver passthrough must preserve prior EOL expansion: (%q, %+v)", fbSmudgeOut, fbSmudgeRes)
	}

	// Program refusal (IsProgramRefusal() == true) bypasses optional failed-driver fallback unconditionally!
	refusalErr := &fakeProgramRefusalError{program: "git-lfs", refused: true}
	refusalReg := filter.MapDriverRegistry(map[string]filter.Driver{
		"lfs": {
			Required: false,
			Clean: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, _ io.Reader) (io.ReadCloser, bool, error) {
				return nil, false, refusalErr
			}),
		},
	})
	refusalConv := filter.NewConverter(filter.Options{
		Drivers:           refusalReg,
		AllowFailedDriver: true,
	})
	_, gotRefusal := refusalConv.ConvertStream(ctx, filter.Request{
		Path:       "asset.bin",
		Direction:  worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("lfs")}),
	}, strings.NewReader("payload"))
	if gotRefusal != refusalErr {
		t.Fatalf("program refusal must be returned unwrapped: got %v, want %v", gotRefusal, refusalErr)
	}

	// Input source stream failure must be preserved verbatim, never masked by fallback!
	srcErr := failingSourceErr("disk sector unreadable")
	readAllDriver := filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
		data, rErr := io.ReadAll(src)
		if rErr != nil {
			return nil, false, errors.New("driver saw broken stdin")
		}
		return io.NopCloser(bytes.NewReader(data)), true, nil
	})
	srcFailConv := filter.NewConverter(filter.Options{
		Drivers: filter.MapDriverRegistry(map[string]filter.Driver{
			"opt": {Required: false, Clean: readAllDriver},
		}),
		AllowFailedDriver: true,
	})
	badSrc := newChunkedReader([]byte("part"), 2)
	badSrc.terminal = srcErr
	stSrc, err := srcFailConv.ConvertStream(ctx, filter.Request{
		Path:       "broken.txt",
		Direction:  worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("opt")}),
	}, badSrc)
	if err == nil {
		_, err = io.ReadAll(stSrc)
		_ = stSrc.Close()
	}
	if !errors.Is(err, worktree.ErrStorageFailure) || errors.Is(err, filter.ErrFilterFailed) {
		t.Fatalf("source stream error was not preserved verbatim: %v", err)
	}
}

func TestFilterProtoConcurrentDelayedSmudgeAndCapabilityIntegration(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-process-capability",
		"REQ-content-filter-delay",
		"REQ-content-filter-delay-concurrent",
		"REQ-content-filter-delay-routing",
		"REQ-content-filter-delay-duplicate",
		"REQ-content-filter-delay-finish",
	)

	ctx := context.Background()

	// Spin up an in-memory filterproto v2 server supporting smudge + delay (no clean).
	c2sClient, c2sServer := pktline.NewMemoryPipe()
	s2cServer, s2cClient := pktline.NewMemoryPipe()

	var mu sync.Mutex
	storedPayloads := make(map[string][]byte)
	listed := false

	handler := &delayedTestHandler{
		onSmudge: func(req filterproto.ServerRequest, content []byte) (filterproto.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			if req.CanDelay && len(content) > 0 {
				storedPayloads[req.Pathname] = append([]byte("SMUDGED["+req.Pathname+"]:"), content...)
				return filterproto.Response{Status: filterproto.StatusDelayed}, nil
			}
			out, ok := storedPayloads[req.Pathname]
			if !ok {
				return filterproto.Response{Status: filterproto.StatusError}, nil
			}
			delete(storedPayloads, req.Pathname)
			return filterproto.Response{
				Status:      filterproto.StatusSuccess,
				Content:     bytes.NewReader(out),
				FinalStatus: filterproto.StatusSuccess,
			}, nil
		},
		onListAvailable: func() ([]string, filterproto.ResponseStatus, error) {
			mu.Lock()
			defer mu.Unlock()
			if !listed {
				listed = true
				// Return b.bin before a.bin (reverse of submission order), omitting missing.bin!
				var ready []string
				for _, p := range []string{"b.bin", "a.bin"} {
					if _, ok := storedPayloads[p]; ok {
						ready = append(ready, p)
					}
				}
				return ready, filterproto.StatusSuccess, nil
			}
			return nil, filterproto.StatusSuccess, nil
		},
	}

	var serverWG sync.WaitGroup
	serverWG.Add(1)
	go func() {
		defer serverWG.Done()
		_ = filterproto.Serve(ctx, c2sServer, s2cServer, handler, filterproto.ServerOptions{
			Capabilities: filterproto.CapSmudge | filterproto.CapDelay,
			Format:       object.SHA1,
		})
	}()
	defer func() {
		_ = c2sClient.Close()
		_ = s2cClient.Close()
		_ = c2sServer.Close()
		_ = s2cServer.Close()
		serverWG.Wait()
	}()

	conn := filterproto.NewStreamConn(s2cClient, c2sClient, func() error {
		return errors.Join(c2sClient.Close(), s2cClient.Close())
	})
	client, err := filterproto.NewClientConn(conn, filterproto.ClientOptions{
		Driver:       "delaydrv",
		Capabilities: filterproto.AllCapabilities,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()

	adaptClient := func(dir filterproto.Direction) filter.DriverStream {
		return filter.DriverStreamFunc(func(ctx context.Context, req filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
			rc, _, sErr := client.Start(ctx, filterproto.Request{
				Direction: dir,
				Pathname:  req.Path,
				Metadata: filterproto.CheckoutMetadata{
					Ref:     req.CheckoutRef,
					Treeish: req.CheckoutTreeish,
					Blob:    req.CheckoutBlob,
				},
				CanDelay: dir == filterproto.DirectionSmudge,
			}, src)
			if errors.Is(sErr, filterproto.ErrDirectionAbsent) {
				return nil, false, nil
			}
			if sErr != nil {
				return nil, false, sErr
			}
			return rc, true, nil
		})
	}

	reg := filter.MapDriverRegistry(map[string]filter.Driver{
		"delaydrv": {
			Required: false,
			Clean:    adaptClient(filterproto.DirectionClean),
			Smudge:   adaptClient(filterproto.DirectionSmudge),
		},
		"req-delaydrv": {
			Required: true,
			Clean:    adaptClient(filterproto.DirectionClean),
			Smudge:   adaptClient(filterproto.DirectionSmudge),
		},
	})
	conv := filter.NewConverter(filter.Options{
		Drivers:           reg,
		AllowFailedDriver: true,
	})

	// 1. Clean capability was NOT negotiated by server -> acts as absent direction:
	//    optional driver passes bytes through; required driver fails with ErrFilterMissing!
	cleanPass, _ := mustConvertBytes(t, conv, filter.Request{
		Path:       "a.bin",
		Direction:  worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("delaydrv")}),
	}, []byte("raw-clean"))
	if string(cleanPass) != "raw-clean" {
		t.Fatalf("absent negotiated clean on optional driver: got %q", cleanPass)
	}
	if _, err := conv.ConvertStream(ctx, filter.Request{
		Path:       "a.bin",
		Direction:  worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("req-delaydrv")}),
	}, strings.NewReader("raw-clean")); !errors.Is(err, filter.ErrFilterMissing) {
		t.Fatalf("absent negotiated clean on required driver: got %v, want ErrFilterMissing", err)
	}

	// 2. Submit three concurrent delayed smudge conversions BEFORE reading any stream!
	sA, err := conv.ConvertStream(ctx, filter.Request{
		Path:       "a.bin",
		Direction:  worktree.FilterSmudge,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("req-delaydrv")}),
	}, strings.NewReader("ptr-A"))
	if err != nil {
		t.Fatalf("ConvertStream(a.bin): %v", err)
	}
	sB, err := conv.ConvertStream(ctx, filter.Request{
		Path:       "b.bin",
		Direction:  worktree.FilterSmudge,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("req-delaydrv")}),
	}, strings.NewReader("ptr-B"))
	if err != nil {
		t.Fatalf("ConvertStream(b.bin): %v", err)
	}
	// Duplicate pending path must fail immediately at the driver step!
	if _, dupErr := conv.ConvertStream(ctx, filter.Request{
		Path:       "a.bin",
		Direction:  worktree.FilterSmudge,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("req-delaydrv")}),
	}, strings.NewReader("ptr-A2")); !errors.Is(dupErr, filter.ErrFilterFailed) {
		t.Fatalf("duplicate pending path = %v, want ErrFilterFailed", dupErr)
	}

	// Submit missing.bin (which server delays, then omits from available list!)
	// under optional driver with AllowFailedDriver=true -> falls back to original input!
	mu.Lock()
	storedPayloads["missing-skip"] = nil
	mu.Unlock()
	sMissingOpt, err := conv.ConvertStream(ctx, filter.Request{
		Path:       "unlisted.bin",
		Direction:  worktree.FilterSmudge,
		Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("delaydrv")}),
	}, strings.NewReader("ptr-unlisted"))
	if err != nil {
		t.Fatalf("ConvertStream(unlisted.bin): %v", err)
	}

	// Read sA first (even though server lists b.bin before a.bin!): routing must match paths!
	gotA, err := io.ReadAll(sA)
	_ = sA.Close()
	if err != nil || string(gotA) != "SMUDGED[a.bin]:ptr-A" {
		t.Fatalf("sA = (%q, %v), want SMUDGED[a.bin]:ptr-A", gotA, err)
	}
	gotB, err := io.ReadAll(sB)
	_ = sB.Close()
	if err != nil || string(gotB) != "SMUDGED[b.bin]:ptr-B" {
		t.Fatalf("sB = (%q, %v), want SMUDGED[b.bin]:ptr-B", gotB, err)
	}

	// sMissingOpt was never returned before empty available list -> falls back to "ptr-unlisted" with FallbackFailedDriver!
	gotUnlisted, err := io.ReadAll(sMissingOpt)
	_ = sMissingOpt.Close()
	resUnlisted, ok := sMissingOpt.Result()
	if err != nil || !ok || string(gotUnlisted) != "ptr-unlisted" || len(resUnlisted.Fallbacks) != 1 {
		t.Fatalf("unlisted delayed optional fallback = (%q, %+v, ok=%v, err=%v)", gotUnlisted, resUnlisted, ok, err)
	}
}

type delayedTestHandler struct {
	onSmudge        func(req filterproto.ServerRequest, content []byte) (filterproto.Response, error)
	onListAvailable func() ([]string, filterproto.ResponseStatus, error)
}

func (h *delayedTestHandler) HandleFilter(_ context.Context, req filterproto.ServerRequest, content io.Reader) (filterproto.Response, error) {
	raw, err := io.ReadAll(content)
	if err != nil {
		return filterproto.Response{}, err
	}
	return h.onSmudge(req, raw)
}

func (h *delayedTestHandler) ListAvailableBlobs(_ context.Context) ([]string, filterproto.ResponseStatus, error) {
	return h.onListAvailable()
}

func TestDriverPassthroughRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		payload := rapid.SliceOfBytesMatching(`.*`).Draw(rt, "payload")
		readBeforeFail := rapid.IntRange(0, len(payload)+1).Draw(rt, "readBeforeFail")
		partialOut := rapid.SliceOfN(rapid.Byte(), 0, 16).Draw(rt, "partialOut")

		failingDrv := filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
			if readBeforeFail > 0 {
				buf := make([]byte, readBeforeFail)
				_, _ = io.ReadFull(src, buf)
			}
			r := newChunkedReader(partialOut, 3)
			r.terminal = errors.New("boom")
			return r, true, nil
		})
		conv := filter.NewConverter(filter.Options{
			Drivers: filter.MapDriverRegistry(map[string]filter.Driver{
				"opt": {Required: false, Clean: failingDrv},
			}),
			AllowFailedDriver: true,
		})
		out, res := mustConvertBytes(rt, conv, filter.Request{
			Path:       "f.bin",
			Direction:  worktree.FilterClean,
			Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("opt")}),
		}, payload)
		if !bytes.Equal(out, payload) {
			rt.Fatalf("passthrough altered bytes: got %x, want %x", out, payload)
		}
		if len(res.Fallbacks) != 1 || res.Fallbacks[0].Kind != filter.FallbackFailedDriver {
			rt.Fatalf("expected FallbackFailedDriver, got %+v", res.Fallbacks)
		}
	})
}
