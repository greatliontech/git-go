package filter_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestExplicitPipelineOrderEvidencePartialFailureAndEarlyRelease(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-pipeline",
		"REQ-content-filter-pipeline-order",
		"REQ-content-filter-pipeline-contract",
		"REQ-content-filter-pipeline-context",
		"REQ-content-filter-pipeline-evidence",
		"REQ-content-filter-complete",
		"REQ-content-filter-failed-stream",
		"REQ-content-filter-release",
	)

	ctx := context.Background()
	baseCtx := filter.StepContext{
		Path:      "notes/readme.txt",
		Direction: worktree.FilterClean,
		Format:    object.SHA1,
	}

	// 1. Empty pipeline is deterministic identity and streams without buffering whole input.
	emptyPipe := filter.NewPipeline()
	if len(emptyPipe.Steps()) != 0 {
		t.Fatalf("empty Steps() = %v", emptyPipe.Steps())
	}
	if ev := emptyPipe.ReplayEvidence(baseCtx); !ev.Deterministic || ev.Token == "" {
		t.Fatalf("empty pipeline ReplayEvidence = %+v, want deterministic", ev)
	}
	srcIdentity := newChunkedReader([]byte("alpha-beta-gamma"), 5)
	stIdent, err := emptyPipe.Execute(ctx, baseCtx, srcIdentity)
	if err != nil {
		t.Fatalf("empty Execute: %v", err)
	}
	if srcIdentity.readCount() != 0 {
		t.Fatalf("empty pipeline read source eagerly (%d reads before Stream.Read)", srcIdentity.readCount())
	}
	if _, ok := stIdent.Result(); ok {
		t.Fatal("Result() must be false before EOF")
	}
	gotIdent, err := readInChunks(stIdent, 3, 4)
	if err != nil || string(gotIdent) != "alpha-beta-gamma" {
		t.Fatalf("identity output = (%q, %v)", gotIdent, err)
	}
	if _, ok := stIdent.Result(); !ok {
		t.Fatal("Result() must be true after clean EOF")
	}
	if err := stIdent.Close(); err != nil || srcIdentity.closeCount() != 1 {
		t.Fatalf("Close err=%v closeCount=%d", err, srcIdentity.closeCount())
	}
	// Idempotent second Close + Result still available after clean EOF + Close.
	if err := stIdent.Close(); err != nil || srcIdentity.closeCount() != 1 {
		t.Fatalf("second Close err=%v closeCount=%d", err, srcIdentity.closeCount())
	}
	if _, ok := stIdent.Result(); !ok {
		t.Fatal("Result() must remain true after post-EOF Close")
	}

	// 2. Non-Git step order + context-dependent output & replay evidence:
	//    Step 1 collapses $Id:...$ BEFORE Step 2 replaces LF with CRLF (impossible in Git inbound order),
	//    and Step 3 prepends CheckoutRef so changing StepContext with unchanged source bytes changes both
	//    converted output and ReplayEvidence!
	stepCollapse := filter.NewStep(
		"ident-collapse-first",
		func(_ filter.StepContext) filter.ReplayEvidence {
			return filter.ReplayEvidence{Deterministic: true, Token: "ident-collapse:v1"}
		},
		func(_ context.Context, _ filter.StepContext, src io.Reader) (io.ReadCloser, error) {
			b, rErr := io.ReadAll(src)
			if rErr != nil {
				return nil, rErr
			}
			return io.NopCloser(bytes.NewReader(filter.CollapseIdent(b))), nil
		},
	)
	stepExpandCRLF := filter.NewStep(
		"expand-crlf-second",
		func(_ filter.StepContext) filter.ReplayEvidence {
			return filter.ReplayEvidence{Deterministic: true, Token: "crlf:v1"}
		},
		func(_ context.Context, sctx filter.StepContext, src io.Reader) (io.ReadCloser, error) {
			b, rErr := io.ReadAll(src)
			if rErr != nil {
				return nil, rErr
			}
			out, eErr := filter.ExpandOutboundEOL(b, filter.EOLAction{Text: filter.TextForced, Output: filter.EOLCRLF}, sctx.Path)
			if eErr != nil {
				return nil, eErr
			}
			return io.NopCloser(bytes.NewReader(out)), nil
		},
	)
	stepRefBanner := filter.NewStep(
		"ref-banner",
		func(sctx filter.StepContext) filter.ReplayEvidence {
			return filter.ReplayEvidence{Deterministic: true, Token: "ref=" + sctx.CheckoutRef.String()}
		},
		func(_ context.Context, sctx filter.StepContext, src io.Reader) (io.ReadCloser, error) {
			b, rErr := io.ReadAll(src)
			if rErr != nil {
				return nil, rErr
			}
			prefix := "[" + sctx.CheckoutRef.String() + "]\r\n"
			return io.NopCloser(bytes.NewReader(append([]byte(prefix), b...))), nil
		},
	)

	customPipe := filter.NewPipeline(stepCollapse, stepExpandCRLF, stepRefBanner)
	if len(customPipe.Steps()) != 3 || customPipe.Steps()[0].Name() != "ident-collapse-first" {
		t.Fatalf("Steps() = %v", customPipe.Steps())
	}

	ctxMain := baseCtx
	ctxMain.Direction = worktree.FilterSmudge
	ctxMain.CheckoutRef = reference.MustNewName("refs/heads/main")

	ctxDev := ctxMain
	ctxDev.CheckoutRef = reference.MustNewName("refs/heads/dev")

	evMain := customPipe.ReplayEvidence(ctxMain)
	evDev := customPipe.ReplayEvidence(ctxDev)
	if !evMain.Deterministic || !evDev.Deterministic || evMain.Token == evDev.Token {
		t.Fatalf("ReplayEvidence failed to distinguish changed StepContext: main=%+v dev=%+v", evMain, evDev)
	}

	sameSource := []byte("$Id: old $\nbody\n")
	sMain, err := customPipe.Execute(ctx, ctxMain, bytes.NewReader(sameSource))
	if err != nil {
		t.Fatal(err)
	}
	outMain, err := io.ReadAll(sMain)
	_ = sMain.Close()
	if err != nil || string(outMain) != "[refs/heads/main]\r\n$Id$\r\nbody\r\n" {
		t.Fatalf("outMain = (%q, %v)", outMain, err)
	}

	sDev, err := customPipe.Execute(ctx, ctxDev, bytes.NewReader(sameSource))
	if err != nil {
		t.Fatal(err)
	}
	outDev, err := io.ReadAll(sDev)
	_ = sDev.Close()
	if err != nil || string(outDev) != "[refs/heads/dev]\r\n$Id$\r\nbody\r\n" {
		t.Fatalf("outDev = (%q, %v)", outDev, err)
	}

	// Step without replay evidence prevents deterministic caching rather than inferring from Name.
	opaqueStep := filter.NewStep("same-name", nil, func(_ context.Context, _ filter.StepContext, src io.Reader) (io.ReadCloser, error) {
		return io.NopCloser(src), nil
	})
	if ev := filter.NewPipeline(stepCollapse, opaqueStep).ReplayEvidence(ctxMain); ev.Deterministic || ev.Token != "" {
		t.Fatalf("opaque step must disable pipeline ReplayEvidence: %+v", ev)
	}

	// Pipeline.Filter adapter works with worktree.FilterRequest in both directions.
	wtFilter := filter.NewPipeline(stepCollapse).Filter(object.SHA1)
	fRC, err := wtFilter.Convert(ctx, worktree.FilterRequest{
		Path:      "notes/readme.txt",
		Direction: worktree.FilterClean,
	}, strings.NewReader("$Id: 1234 $"))
	if err != nil {
		t.Fatal(err)
	}
	fBytes, err := io.ReadAll(fRC)
	_ = fRC.Close()
	if err != nil || string(fBytes) != "$Id$" {
		t.Fatalf("Pipeline.Filter = (%q, %v)", fBytes, err)
	}
	fSmudgeRC, err := wtFilter.Convert(ctx, worktree.FilterRequest{
		Path:       "notes/readme.txt",
		Direction:  worktree.FilterSmudge,
		TreeBlobID: mustComputeBlobID(t, object.SHA1, []byte("b")),
	}, strings.NewReader("plain"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(fSmudgeRC)
	_ = fSmudgeRC.Close()

	// Pipeline.Execute admission & close-error checks:
	if _, err := customPipe.Execute(ctx, filter.StepContext{Path: "../outside", Direction: worktree.FilterClean}, strings.NewReader("x")); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("Execute outside root = %v", err)
	}
	if _, err := customPipe.Execute(ctx, filter.StepContext{Path: "a.txt", Direction: worktree.FilterDirection(9)}, strings.NewReader("x")); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("Execute invalid direction = %v", err)
	}
	if _, err := customPipe.Execute(ctx, filter.StepContext{Path: "a.txt", Direction: worktree.FilterClean, Format: object.Format(9)}, strings.NewReader("x")); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("Execute invalid format = %v", err)
	}
	if _, err := customPipe.Execute(ctx, baseCtx, nil); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("Execute nil src = %v", err)
	}
	if _, err := filter.NewPipeline(nil).Execute(ctx, baseCtx, strings.NewReader("x")); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("Execute nil step = %v", err)
	}
	nilRCPipe := filter.NewPipeline(filter.NewStep("nil-rc", nil, func(_ context.Context, _ filter.StepContext, _ io.Reader) (io.ReadCloser, error) {
		return nil, nil
	}))
	if _, err := nilRCPipe.Execute(ctx, baseCtx, strings.NewReader("x")); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("Execute nil ReadCloser step = %v", err)
	}
	closeErrBoom := errors.New("step close failed at EOF")
	closeFailPipe := filter.NewPipeline(filter.NewStep("close-fail", nil, func(_ context.Context, _ filter.StepContext, _ io.Reader) (io.ReadCloser, error) {
		r := newChunkedReader([]byte("ok"), 2)
		r.closeErr = closeErrBoom
		return r, nil
	}))
	stCloseFail, err := closeFailPipe.Execute(ctx, baseCtx, strings.NewReader("in"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(stCloseFail)
	if !errors.Is(err, closeErrBoom) {
		t.Fatalf("expected close error at EOF, got %v", err)
	}
	if _, ok := stCloseFail.Result(); ok {
		t.Fatal("close failure at EOF must leave Result() false")
	}

	// 3. Terminal failure after partial output: partial bytes remain partial, Result() stays false!
	sentinelBoom := errors.New("mid-stream step failure")
	partialStepReader := newChunkedReader([]byte("PARTIAL-OK"), 4)
	partialStepReader.terminal = sentinelBoom
	failAfterPartialPipe := filter.NewPipeline(filter.NewStep(
		"partial-fail",
		nil,
		func(_ context.Context, _ filter.StepContext, _ io.Reader) (io.ReadCloser, error) {
			return partialStepReader, nil
		},
	))
	stPartial, err := failAfterPartialPipe.Execute(ctx, baseCtx, strings.NewReader("ignored"))
	if err != nil {
		t.Fatal(err)
	}
	gotPartial, err := readInChunks(stPartial, 3)
	if !errors.Is(err, sentinelBoom) {
		t.Fatalf("expected sentinelBoom, got %v", err)
	}
	if string(gotPartial) != "PARTIAL-OK" {
		t.Fatalf("expected partial output before failure, got %q", gotPartial)
	}
	if _, ok := stPartial.Result(); ok {
		t.Fatal("failed stream after partial output MUST NOT report successful Result()")
	}
	if partialStepReader.closeCount() != 1 {
		t.Fatalf("step reader should be closed on failure, closeCount=%d", partialStepReader.closeCount())
	}

	// 4. Early release before EOF releases both step reader and source reader and keeps Result() false!
	earlySrc := newChunkedReader([]byte("0123456789abcdef"), 4)
	earlyStepRC := newChunkedReader([]byte("ABCDEFGHIJKLMNOP"), 4)
	earlyPipe := filter.NewPipeline(filter.NewStep(
		"stream-step",
		nil,
		func(_ context.Context, _ filter.StepContext, _ io.Reader) (io.ReadCloser, error) {
			return earlyStepRC, nil
		},
	))
	stEarly, err := earlyPipe.Execute(ctx, baseCtx, earlySrc)
	if err != nil {
		t.Fatal(err)
	}
	small := make([]byte, 4)
	n, err := stEarly.Read(small)
	if err != nil || n != 4 || string(small) != "ABCD" {
		t.Fatalf("first Read = (%d, %q, %v)", n, small[:n], err)
	}
	if err := stEarly.Close(); err != nil {
		t.Fatalf("early Close: %v", err)
	}
	if earlyStepRC.closeCount() != 1 || earlySrc.closeCount() != 1 {
		t.Fatalf("early Close did not release step/src readers: step=%d src=%d", earlyStepRC.closeCount(), earlySrc.closeCount())
	}
	if _, ok := stEarly.Result(); ok {
		t.Fatal("early release MUST NOT report successful Result()")
	}
	if _, err := stEarly.Read(small); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("Read after early Close = %v, want non-EOF error", err)
	}
}

func TestAdmissionErrorPrecedenceAndCancellation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-precedence",
		"REQ-content-filter-cancel-request",
		"REQ-content-filter-outcomes",
		"REQ-content-filter-encoding-boolean",
	)

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	attrCalled := false
	srcRead := false
	drvCalled := false

	conv := filter.NewConverter(filter.Options{
		Attrs: attr.ReaderFunc(func(_ context.Context, _ string, names []string) ([]attr.State, error) {
			attrCalled = true
			return make([]attr.State, len(names)), nil
		}),
		EOL: filter.EOLOptions{Output: filter.EOLNative, Native: filter.EOLUnset}, // invalid EOL options!
		Drivers: filter.MapDriverRegistry(map[string]filter.Driver{
			"drv": {
				Required: true,
				Clean: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, _ io.Reader) (io.ReadCloser, bool, error) {
					drvCalled = true
					return nil, false, errors.New("should not run")
				}),
			},
		}),
	})

	spySrc := newChunkedReader([]byte("data"), 4)
	spySrc.onRead = func(int) { srcRead = true }

	// 1. Non-tree path MUST beat invalid options AND cancelled context!
	for _, badPath := range []string{"", "/abs.txt", "../escape.txt", "a/../b.txt", "a//b.txt", "trail/", "nul\x00.txt"} {
		_, err := conv.ConvertStream(cancelledCtx, filter.Request{
			Path:      badPath,
			Direction: worktree.FilterDirection(99), // also invalid!
		}, nil)
		if !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("path %q: got %v, want worktree.ErrOutsideRoot ahead of invalid options & cancel", badPath, err)
		}
	}

	// 2. Invalid options MUST beat cancelled context!
	_, err := conv.ConvertStream(cancelledCtx, filter.Request{
		Path:      "valid/file.txt",
		Direction: worktree.FilterClean,
	}, spySrc)
	if !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("invalid EOLOptions with cancelled ctx: got %v, want ErrInvalidOptions", err)
	}

	validOptsConv := filter.NewConverter(filter.DefaultOptions(object.SHA1))
	// Nil source reader is invalid options ahead of cancelled context.
	if _, err := validOptsConv.ConvertStream(cancelledCtx, filter.Request{
		Path:      "valid/file.txt",
		Direction: worktree.FilterClean,
	}, nil); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("nil src with cancelled ctx: got %v, want ErrInvalidOptions", err)
	}

	// Inline boolean working-tree-encoding (Set and Unset) beats cancelled context.
	for _, badEnc := range []attr.State{attr.SetState(), attr.UnsetState()} {
		if _, err := validOptsConv.ConvertStream(cancelledCtx, filter.Request{
			Path:       "valid/file.txt",
			Direction:  worktree.FilterClean,
			Attributes: opt.Of(filter.ResolvedAttributes{Encoding: badEnc}),
		}, spySrc); !errors.Is(err, filter.ErrInvalidOptions) {
			t.Fatalf("boolean working-tree-encoding %v: got %v, want ErrInvalidOptions", badEnc, err)
		}
	}

	// Ident without valid Format fails with ErrInvalidOptions.
	noFmtConv := filter.NewConverter(filter.Options{})
	if _, err := noFmtConv.ConvertStream(cancelledCtx, filter.Request{
		Path:       "valid/file.txt",
		Direction:  worktree.FilterSmudge,
		Attributes: opt.Of(filter.ResolvedAttributes{Ident: attr.SetState()}),
	}, spySrc); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("ident without Format: got %v, want ErrInvalidOptions", err)
	}

	// 3. Cancelled context beats Attrs lookup, source reads, and driver invocation!
	cancelCheckConv := filter.NewConverter(filter.Options{
		Format: object.SHA1,
		Attrs: attr.ReaderFunc(func(_ context.Context, _ string, names []string) ([]attr.State, error) {
			attrCalled = true
			return make([]attr.State, len(names)), nil
		}),
		Drivers: filter.MapDriverRegistry(map[string]filter.Driver{
			"drv": {
				Required: true,
				Clean: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, _ io.Reader) (io.ReadCloser, bool, error) {
					drvCalled = true
					return nil, false, nil
				}),
			},
		}),
	})
	if _, err := cancelCheckConv.ConvertStream(cancelledCtx, filter.Request{
		Path:      "valid/file.txt",
		Direction: worktree.FilterClean,
	}, spySrc); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx: got %v, want context.Canceled", err)
	}
	if attrCalled || srcRead || drvCalled {
		t.Fatalf("cancelled ctx must not touch attrs (%v), src (%v), or driver (%v)", attrCalled, srcRead, drvCalled)
	}

	// 4. Attribute reader failure surfaces attr.ErrUnavailable without reading src!
	unavailConv := filter.NewConverter(filter.Options{
		Format: object.SHA1,
		Attrs: attr.ReaderFunc(func(_ context.Context, _ string, _ []string) ([]attr.State, error) {
			return nil, errors.New("corrupt gitattributes blob")
		}),
	})
	if _, err := unavailConv.ConvertStream(context.Background(), filter.Request{
		Path:      "valid/file.txt",
		Direction: worktree.FilterClean,
	}, spySrc); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("failing attr.Reader: got %v, want attr.ErrUnavailable", err)
	}
	if srcRead {
		t.Fatal("src must not be read when attribute lookup fails")
	}

	// 5. Stream.Read with raised cancellation fails before demanding another read from src!
	liveCtx, liveCancel := context.WithCancel(context.Background())
	demandCount := 0
	demandSrc := newChunkedReader([]byte("chunk1chunk2"), 6)
	demandSrc.onRead = func(int) { demandCount++ }

	stLive, err := validOptsConv.ConvertStream(liveCtx, filter.Request{
		Path:      "valid/file.txt",
		Direction: worktree.FilterClean,
	}, demandSrc)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 6)
	if _, err := stLive.Read(buf); err != nil || demandCount != 1 {
		t.Fatalf("first Read = %v, demandCount=%d", err, demandCount)
	}
	liveCancel()
	if _, err := stLive.Read(buf); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read after cancel = %v, want context.Canceled", err)
	}
	if demandCount != 1 {
		t.Fatalf("cancelled Stream.Read made an extra source demand: demandCount=%d", demandCount)
	}
	if _, ok := stLive.Result(); ok {
		t.Fatal("cancelled Stream must not report successful Result()")
	}
	_ = stLive.Close()
}

func TestGitProfileFourStageOrderStepPrecedenceAndRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-resolved",
		"REQ-content-filter-context",
		"REQ-content-filter-streams",
		"REQ-content-filter-inbound-order",
		"REQ-content-filter-outbound-order",
		"REQ-content-filter-identity",
		"REQ-content-filter-step-precedence",
		"REQ-content-filter-codec-provider",
		"REQ-content-filter-codec-substitution",
		"REQ-content-filter-roundtrip",
		"REQ-content-filter-ident-selection",
		"REQ-content-filter-comparison",
		"REQ-content-filter-comparison-writes",
		"REQ-content-filter-success",
		"REQ-content-filter-live",
		"REQ-content-filter-finite",
	)

	ctx := context.Background()

	// Identity in Git profile with zero Options{} via both ConvertStream and worktree.Filter.Convert.
	zeroConv := filter.NewConverter(filter.Options{})
	rawArbitrary := []byte("\x00\xff\r\n$Id: keep $\r\n")
	for _, dir := range []worktree.FilterDirection{worktree.FilterClean, worktree.FilterSmudge} {
		out, _ := mustConvertBytes(t, zeroConv, filter.Request{
			Path:      "bin/data.dat",
			Direction: dir,
		}, rawArbitrary)
		if !bytes.Equal(out, rawArbitrary) {
			t.Fatalf("identity %s altered bytes: got %x, want %x", dir, out, rawArbitrary)
		}
		wtRC, cErr := zeroConv.Convert(ctx, worktree.FilterRequest{
			Path:       "bin/data.dat",
			Direction:  dir,
			TreeBlobID: mustComputeBlobID(t, object.SHA1, rawArbitrary),
		}, bytes.NewReader(rawArbitrary))
		if cErr != nil {
			t.Fatalf("Converter.Convert(%s): %v", dir, cErr)
		}
		wtOut, rErr := io.ReadAll(wtRC)
		_ = wtRC.Close()
		if rErr != nil || !bytes.Equal(wtOut, rawArbitrary) {
			t.Fatalf("Converter.Convert(%s) = (%x, %v)", dir, wtOut, rErr)
		}
	}

	// Nil *Converter receiver acts as zero Options{}.
	var nilConv *filter.Converter
	nilRC, err := nilConv.Convert(ctx, worktree.FilterRequest{
		Path:      "bin/data.dat",
		Direction: worktree.FilterClean,
	}, bytes.NewReader([]byte("abc")))
	if err != nil {
		t.Fatal(err)
	}
	nilBytes, _ := io.ReadAll(nilRC)
	_ = nilRC.Close()
	if string(nilBytes) != "abc" {
		t.Fatalf("nil *Converter.Convert = %q, want abc", nilBytes)
	}

	// String-valued `ident=true` must NOT enable ident conversion (only SetState enables it!).
	identValueConv := filter.NewConverter(filter.DefaultOptions(object.SHA1))
	noIdentOut, _ := mustConvertBytes(t, identValueConv, filter.Request{
		Path:       "a.txt",
		Direction:  worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{Ident: attr.ValueState("true")}),
	}, []byte("$Id: unchanged $\n"))
	if string(noIdentOut) != "$Id: unchanged $\n" {
		t.Fatalf("ident=true string value must not collapse ident: got %q", noIdentOut)
	}

	// Full 4-stage round-trip across SHA-1 and SHA-256:
	// Inbound:  Driver (strips "WRAP:" prefix) -> UTF-16LE decode -> CRLF->LF -> CollapseIdent ($Id: anything $ -> $Id$)
	// Outbound: ExpandIdent (using blob hash of canonical LF UTF-8 "$Id$\nbody\n"!) -> LF->CRLF -> UTF-16LE encode -> Driver (adds "WRAP:" prefix)
	uConv := filter.DefaultUnicodeConverter()
	wrapReg := filter.MapDriverRegistry(map[string]filter.Driver{
		"wrap": {
			Required: true,
			Clean: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
				b, rErr := io.ReadAll(src)
				if rErr != nil {
					return nil, false, rErr
				}
				if !bytes.HasPrefix(b, []byte("WRAP:")) {
					return nil, false, errors.New("missing WRAP: header")
				}
				return io.NopCloser(bytes.NewReader(bytes.TrimPrefix(b, []byte("WRAP:")))), true, nil
			}),
			Smudge: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
				b, rErr := io.ReadAll(src)
				if rErr != nil {
					return nil, false, rErr
				}
				return io.NopCloser(bytes.NewReader(append([]byte("WRAP:"), b...))), true, nil
			}),
		},
	})

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		attrsReader := singlePathAttrs("doc.u16", map[string]attr.State{
			"filter":                attr.ValueState("wrap"),
			"working-tree-encoding": attr.ValueState("UTF-16LE"),
			"text":                  attr.SetState(),
			"eol":                   attr.ValueState("crlf"),
			"ident":                 attr.SetState(),
		})
		conv := filter.NewConverter(filter.Options{
			Attrs:    attrsReader,
			Format:   format,
			EOL:      filter.EOLOptions{Safety: filter.SafetyOff},
			Encoding: uConv,
			Drivers:  wrapReg,
		})

		encRC, err := uConv.ConvertEncoding(ctx, "UTF-16LE", filter.EncodeFromUTF8, strings.NewReader("$Id: stale-value $\r\nhello 🌍\r\n"))
		if err != nil {
			t.Fatal(err)
		}
		u16Body, err := io.ReadAll(encRC)
		_ = encRC.Close()
		if err != nil {
			t.Fatal(err)
		}
		worktreeInput := append([]byte("WRAP:"), u16Body...)

		cleaned, _ := mustConvertBytes(t, conv, filter.Request{
			Path:      "doc.u16",
			Direction: worktree.FilterClean,
		}, worktreeInput)
		wantCanonical := "$Id$\nhello 🌍\n"
		if string(cleaned) != wantCanonical {
			t.Fatalf("[%s] 4-stage clean = %q, want %q", format, cleaned, wantCanonical)
		}

		// ComparisonOnly inbound conversion must produce the exact same stored bytes!
		cmpCleaned, _ := mustConvertBytes(t, conv, filter.Request{
			Path:           "doc.u16",
			Direction:      worktree.FilterClean,
			ComparisonOnly: true,
		}, worktreeInput)
		if !bytes.Equal(cleaned, cmpCleaned) {
			t.Fatalf("[%s] ComparisonOnly clean differed from ordinary clean", format)
		}

		// Outbound must compute blob ID from canonical stored bytes BEFORE EOL/Encoding/Smudge!
		canonicalID := mustComputeBlobID(t, format, cleaned)
		smudged, _ := mustConvertBytes(t, conv, filter.Request{
			Path:      "doc.u16",
			Direction: worktree.FilterSmudge,
		}, cleaned)

		wantExpandedUTF8 := "$Id: " + canonicalID.String() + " $\r\nhello 🌍\r\n"
		wantEncRC, err := uConv.ConvertEncoding(ctx, "UTF-16LE", filter.EncodeFromUTF8, strings.NewReader(wantExpandedUTF8))
		if err != nil {
			t.Fatal(err)
		}
		wantU16, _ := io.ReadAll(wantEncRC)
		_ = wantEncRC.Close()
		wantSmudged := append([]byte("WRAP:"), wantU16...)
		if !bytes.Equal(smudged, wantSmudged) {
			t.Fatalf("[%s] 4-stage smudge mismatch:\ngot:  %x\nwant: %x", format, smudged, wantSmudged)
		}
	}

	// Step precedence:
	// - Inbound: Driver (Step 1) fails BEFORE Encoding (Step 2) is invoked!
	// - Outbound: Encoding (Step 3) fails BEFORE Smudge Driver (Step 4) is invoked!
	encInvoked := false
	smudgeInvoked := false
	precedenceConv := filter.NewConverter(filter.Options{
		Format: object.SHA1,
		Encoding: customConverterFunc{
			supports: func(string, filter.EncodingDirection) bool { return true },
			convert: func(_ context.Context, _ string, _ filter.EncodingDirection, _ io.Reader) (io.ReadCloser, error) {
				encInvoked = true
				return nil, errors.New("codec boom")
			},
		},
		Drivers: filter.MapDriverRegistry(map[string]filter.Driver{
			"both": {
				Required: true,
				Clean: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, _ io.Reader) (io.ReadCloser, bool, error) {
					return nil, false, errors.New("clean boom")
				}),
				Smudge: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, _ io.Reader) (io.ReadCloser, bool, error) {
					smudgeInvoked = true
					return nil, false, errors.New("smudge boom")
				}),
			},
		}),
	})
	attrsBoth := opt.Of(filter.ResolvedAttributes{
		Encoding: attr.ValueState("CUSTOM"),
		Filter:   attr.ValueState("both"),
	})

	if _, err := precedenceConv.ConvertStream(ctx, filter.Request{
		Path:       "p.txt",
		Direction:  worktree.FilterClean,
		Attributes: attrsBoth,
	}, strings.NewReader("data")); !errors.Is(err, filter.ErrFilterFailed) || encInvoked {
		t.Fatalf("inbound step precedence violated: err=%v encInvoked=%v", err, encInvoked)
	}

	if _, err := precedenceConv.ConvertStream(ctx, filter.Request{
		Path:       "p.txt",
		Direction:  worktree.FilterSmudge,
		Attributes: attrsBoth,
	}, strings.NewReader("data")); !errors.Is(err, filter.ErrEncodingFailure) || smudgeInvoked {
		t.Fatalf("outbound step precedence violated: err=%v smudgeInvoked=%v", err, smudgeInvoked)
	}

	// Encoding round-trip check:
	// Big-endian UTF-16 file decoded on a little-endian UnicodeConverter fails round-trip
	// when "UTF-16" is selected by RoundTripChecker, INCLUDING in ComparisonOnly mode,
	// while NOT matching un-aliased "UTF16"!
	beInput := []byte{0xfe, 0xff, 0x00, 0x41} // BE BOM + 'A'
	rtConv := filter.NewConverter(filter.Options{
		Format:   object.SHA1,
		Encoding: filter.DefaultUnicodeConverter(), // ByteOrderLittle!
		RoundTrip: filter.RoundTripCheckerFunc(func(codec string) bool {
			return codec == "UTF-16"
		}),
	})
	for _, cmpOnly := range []bool{false, true} {
		_, rtErr := rtConv.ConvertStream(ctx, filter.Request{
			Path:           "be.txt",
			Direction:      worktree.FilterClean,
			ComparisonOnly: cmpOnly,
			Attributes:     opt.Of(filter.ResolvedAttributes{Encoding: attr.ValueState("UTF-16")}),
		}, bytes.NewReader(beInput))
		if !errors.Is(rtErr, filter.ErrEncodingFailure) {
			t.Fatalf("ComparisonOnly=%v: expected round-trip ErrEncodingFailure, got %v", cmpOnly, rtErr)
		}
		var encErr *filter.EncodingError
		if !errors.As(rtErr, &encErr) || encErr.Operation != "roundtrip" {
			t.Fatalf("EncodingError = %+v, want Operation=roundtrip", encErr)
		}
	}
	// Alias "UTF16" is passed literally to CheckRoundTrip("UTF16") -> false -> succeeds!
	aliasOut, _ := mustConvertBytes(t, rtConv, filter.Request{
		Path:       "be.txt",
		Direction:  worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{Encoding: attr.ValueState("UTF16")}),
	}, beInput)
	if string(aliasOut) != "A" {
		t.Fatalf("alias UTF16 without matching roundtrip check: got %q, want A", aliasOut)
	}
}

type customConverterFunc struct {
	supports func(codec string, dir filter.EncodingDirection) bool
	convert  func(ctx context.Context, codec string, dir filter.EncodingDirection, src io.Reader) (io.ReadCloser, error)
}

func (c customConverterFunc) SupportsEncoding(codec string, dir filter.EncodingDirection) bool {
	return c.supports(codec, dir)
}

func (c customConverterFunc) ConvertEncoding(ctx context.Context, codec string, dir filter.EncodingDirection, src io.Reader) (io.ReadCloser, error) {
	return c.convert(ctx, codec, dir, src)
}

func TestChunkPartitionIndependenceRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-content-filter-chunk-independent")

	uConv := filter.DefaultUnicodeConverter()
	conv := filter.NewConverter(filter.Options{
		Format:   object.SHA256,
		Encoding: uConv,
		Drivers: filter.MapDriverRegistry(map[string]filter.Driver{
			"tag": {
				Clean: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
					b, err := io.ReadAll(src)
					if err != nil {
						return nil, false, err
					}
					return io.NopCloser(bytes.NewReader(b)), true, nil
				}),
				Smudge: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
					b, err := io.ReadAll(src)
					if err != nil {
						return nil, false, err
					}
					return io.NopCloser(bytes.NewReader(b)), true, nil
				}),
			},
		}),
	})

	attrs := opt.Of(filter.ResolvedAttributes{
		Text:     attr.SetState(),
		EOL:      attr.ValueState("crlf"),
		Encoding: attr.ValueState("UTF-16LE"),
		Ident:    attr.SetState(),
		Filter:   attr.ValueState("tag"),
	})

	rapid.Check(t, func(rt *rapid.T) {
		segments := rapid.SliceOfN(
			rapid.SampledFrom([]string{
				"hello", "🌍", "𐍈", "\r\n", "\n", "\r", "$Id$", "$Id: 1234 $", "$Id: a b $", "$$Id: x$",
			}),
			0,
			16,
		).Draw(rt, "segments")
		utf8Text := strings.Join(segments, "")
		if !utf8.ValidString(utf8Text) {
			return
		}

		encRC, err := uConv.ConvertEncoding(context.Background(), "UTF-16LE", filter.EncodeFromUTF8, strings.NewReader(utf8Text))
		if err != nil {
			rt.Fatal(err)
		}
		u16Bytes, err := io.ReadAll(encRC)
		_ = encRC.Close()
		if err != nil {
			rt.Fatal(err)
		}

		inSizes := rapid.SliceOfN(rapid.IntRange(1, 7), 1, 5).Draw(rt, "inSizes")
		outSizes := rapid.SliceOfN(rapid.IntRange(1, 7), 1, 5).Draw(rt, "outSizes")

		// Compare 1-byte / small-chunk conversion against single whole-slice conversion
		// in both Clean and Smudge directions!
		cleanReq := filter.Request{Path: "test.txt", Direction: worktree.FilterClean, Attributes: attrs}
		wholeStream, err := conv.ConvertStream(context.Background(), cleanReq, bytes.NewReader(u16Bytes))
		if err != nil {
			rt.Fatal(err)
		}
		wholeClean, err := io.ReadAll(wholeStream)
		_ = wholeStream.Close()
		if err != nil {
			rt.Fatal(err)
		}

		chunkStream, err := conv.ConvertStream(context.Background(), cleanReq, newChunkedReader(u16Bytes, inSizes...))
		if err != nil {
			rt.Fatal(err)
		}
		chunkClean, err := readInChunks(chunkStream, outSizes...)
		_ = chunkStream.Close()
		if err != nil {
			rt.Fatal(err)
		}
		if !bytes.Equal(wholeClean, chunkClean) {
			rt.Fatalf("clean chunk-partition mismatch: whole=%x chunk=%x", wholeClean, chunkClean)
		}

		smudgeReq := filter.Request{Path: "test.txt", Direction: worktree.FilterSmudge, Attributes: attrs}
		wholeSmudgeStream, err := conv.ConvertStream(context.Background(), smudgeReq, bytes.NewReader(wholeClean))
		if err != nil {
			rt.Fatal(err)
		}
		wholeSmudge, err := io.ReadAll(wholeSmudgeStream)
		_ = wholeSmudgeStream.Close()
		if err != nil {
			rt.Fatal(err)
		}

		chunkSmudgeStream, err := conv.ConvertStream(context.Background(), smudgeReq, newChunkedReader(wholeClean, inSizes...))
		if err != nil {
			rt.Fatal(err)
		}
		chunkSmudge, err := readInChunks(chunkSmudgeStream, outSizes...)
		_ = chunkSmudgeStream.Close()
		if err != nil {
			rt.Fatal(err)
		}
		if !bytes.Equal(wholeSmudge, chunkSmudge) {
			rt.Fatalf("smudge chunk-partition mismatch: whole=%x chunk=%x", wholeSmudge, chunkSmudge)
		}
	})
}

type oneWayTestEncodingConverter struct {
	outboundCalled bool
}

func (c *oneWayTestEncodingConverter) SupportsEncoding(codec string, dir filter.EncodingDirection) bool {
	if codec == "INBOUND-ONLY" {
		return dir == filter.EncodeToUTF8
	}
	if codec == "EMPTY-DECODE" {
		return dir == filter.EncodeToUTF8 || dir == filter.EncodeFromUTF8
	}
	return false
}

func (c *oneWayTestEncodingConverter) ConvertEncoding(_ context.Context, codec string, dir filter.EncodingDirection, _ io.Reader) (io.ReadCloser, error) {
	if codec == "EMPTY-DECODE" {
		if dir == filter.EncodeToUTF8 {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		c.outboundCalled = true
		return io.NopCloser(bytes.NewReader([]byte{0xff, 0xfe})), nil
	}
	return io.NopCloser(bytes.NewReader([]byte("decoded"))), nil
}

func TestUnreadSourceErrorDrainedPrecedenceAndRoundTripCapability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sentinelSrcErr := errors.New("corrupt-source-tail")

	newFailingTailSource := func() io.Reader {
		r := newChunkedReader([]byte("prefix-bytes"), 6)
		r.terminal = sentinelSrcErr
		return r
	}

	// 1. Streaming terminal driver returning constant output without reading src
	// still surfaces the unread source stream error (both required and fallback-enabled).
	constDrv := filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, _ io.Reader) (io.ReadCloser, bool, error) {
		return io.NopCloser(bytes.NewReader([]byte("constant\n"))), true, nil
	})
	for _, allowFailed := range []bool{false, true} {
		conv := filter.NewConverter(filter.Options{
			Drivers: filter.MapDriverRegistry(map[string]filter.Driver{
				"const": {Required: !allowFailed, Clean: constDrv},
			}),
			AllowFailedDriver: allowFailed,
		})
		st, err := conv.ConvertStream(ctx, filter.Request{
			Path:       "f.txt",
			Direction:  worktree.FilterClean,
			Attributes: opt.Of(filter.ResolvedAttributes{Filter: attr.ValueState("const")}),
		}, newFailingTailSource())
		if err != nil {
			t.Fatalf("allowFailed=%v ConvertStream: %v", allowFailed, err)
		}
		_, rErr := io.ReadAll(st)
		_ = st.Close()
		if !errors.Is(rErr, sentinelSrcErr) {
			t.Fatalf("allowFailed=%v ReadAll = %v, want %v", allowFailed, rErr, sentinelSrcErr)
		}
		if _, ok := st.Result(); ok {
			t.Fatalf("allowFailed=%v Result() ok=true after unread source error", allowFailed)
		}
	}

	// 2. Buffered driver stage (followed by EOL normalization) also drains unread src.
	bufferedConv := filter.NewConverter(filter.Options{
		Drivers: filter.MapDriverRegistry(map[string]filter.Driver{
			"const": {Required: true, Clean: constDrv},
		}),
	})
	if _, err := bufferedConv.ConvertStream(ctx, filter.Request{
		Path:      "f.txt",
		Direction: worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{
			Filter: attr.ValueState("const"),
			Text:   attr.SetState(),
		}),
	}, newFailingTailSource()); !errors.Is(err, sentinelSrcErr) {
		t.Fatalf("buffered driver unread source error = %v, want %v", err, sentinelSrcErr)
	}

	// 3. Explicit Pipeline step finishing early also drains unread src, and
	// Pipeline.Filter preserves validation precedence ahead of cancelled ctx.
	pipe := filter.NewPipeline(filter.NewStep(
		"const-step",
		nil,
		func(_ context.Context, _ filter.StepContext, _ io.Reader) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader([]byte("ok"))), nil
		},
	))
	pStream, err := pipe.Execute(ctx, filter.StepContext{
		Path:      "f.txt",
		Direction: worktree.FilterClean,
	}, newFailingTailSource())
	if err != nil {
		t.Fatalf("pipe.Execute: %v", err)
	}
	_, pReadErr := io.ReadAll(pStream)
	_ = pStream.Close()
	if !errors.Is(pReadErr, sentinelSrcErr) {
		t.Fatalf("pipe unread source error = %v, want %v", pReadErr, sentinelSrcErr)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	wf := pipe.Filter(object.SHA1)
	if _, err := wf.Convert(cancelledCtx, worktree.FilterRequest{
		Path:      "../outside",
		Direction: worktree.FilterClean,
	}, bytes.NewReader([]byte("x"))); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("Pipeline.Filter outside-root under cancelled ctx = %v, want ErrOutsideRoot", err)
	}
	if _, err := wf.Convert(cancelledCtx, worktree.FilterRequest{
		Path:      "inside.txt",
		Direction: worktree.FilterDirection(99),
	}, bytes.NewReader([]byte("x"))); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("Pipeline.Filter bad direction under cancelled ctx = %v, want ErrInvalidOptions", err)
	}
	badFormatWF := pipe.Filter(object.Format(99))
	if _, err := badFormatWF.Convert(cancelledCtx, worktree.FilterRequest{
		Path:      "inside.txt",
		Direction: worktree.FilterClean,
	}, bytes.NewReader([]byte("x"))); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("Pipeline.Filter bad format under cancelled ctx = %v, want ErrInvalidOptions", err)
	}

	// 4. Round-trip verification reports object.ErrCapabilityUnavailable when
	// outbound encoding support is missing, and invokes outbound ConvertEncoding
	// even when non-empty input decodes to 0 UTF-8 bytes.
	customEnc := &oneWayTestEncodingConverter{}
	rtConv := filter.NewConverter(filter.Options{
		Format:    object.SHA1,
		Encoding:  customEnc,
		RoundTrip: filter.RoundTripCheckerFunc(func(string) bool { return true }),
	})
	if _, err := rtConv.ConvertStream(ctx, filter.Request{
		Path:       "f.txt",
		Direction:  worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{Encoding: attr.ValueState("INBOUND-ONLY")}),
	}, bytes.NewReader([]byte("abc"))); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("round-trip missing outbound capability = %v, want object.ErrCapabilityUnavailable", err)
	}
	emptyDecodeStream, err := rtConv.ConvertStream(ctx, filter.Request{
		Path:       "f.txt",
		Direction:  worktree.FilterClean,
		Attributes: opt.Of(filter.ResolvedAttributes{Encoding: attr.ValueState("EMPTY-DECODE")}),
	}, bytes.NewReader([]byte{0xff, 0xfe}))
	if err != nil {
		t.Fatalf("EMPTY-DECODE ConvertStream = %v", err)
	}
	gotEmpty, err := io.ReadAll(emptyDecodeStream)
	_ = emptyDecodeStream.Close()
	if err != nil || len(gotEmpty) != 0 || !customEnc.outboundCalled {
		t.Fatalf("EMPTY-DECODE = (%x, outboundCalled=%v, err=%v)", gotEmpty, customEnc.outboundCalled, err)
	}
}
