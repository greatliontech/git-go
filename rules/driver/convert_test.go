package driver_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestConvertWithCachePermissionAndEquivalence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-driver-permission",
		"REQ-patch-driver-skip",
		"REQ-patch-driver-function",
		"REQ-patch-driver-failure",
		"REQ-patch-cache",
		"REQ-patch-cache-equivalence",
		"REQ-patch-events",
		"REQ-patch-outcomes",
	)
	ctx := context.Background()

	cache := newMemTextconvCache()
	objID := sampleObjectID(0x42)
	input := driver.TextconvInput{
		Driver:  "pdf",
		Command: "pdf2text",
		Path:    "manual.pdf",
		SideID:  objID,
		Content: []byte("%PDF-raw"),
	}

	var diags []driver.Diagnostic
	sink := driver.DiagnosticSinkFunc(func(d driver.Diagnostic) {
		diags = append(diags, d)
	})

	converterCalls := 0
	converter := driver.TextConverterFunc(func(_ context.Context, _ driver.TextconvInput) ([]byte, []byte, error) {
		converterCalls++
		return []byte("converted text\n"), []byte("pdf2text note\n"), nil
	})

	// 1. External program adapter without permission fails with ProgramRefusedError on cache miss (REQ-patch-driver-permission).
	_, err := driver.ConvertWithCache(ctx, input, converter, cache, true, true, false, sink)
	var refErr *driver.ProgramRefusedError
	if !errors.As(err, &refErr) || refErr.Program != "pdf2text" || refErr.Role != string(driver.RoleTextconv) || refErr.Path != "manual.pdf" {
		t.Fatalf("expected ProgramRefusedError, got %v", err)
	}
	if converterCalls != 0 {
		t.Fatal("converter must not be called when program is refused")
	}

	// 2. Nil converter fails with *diff.CapabilityUnavailableError.
	_, err = driver.ConvertWithCache(ctx, input, nil, cache, false, false, false, sink)
	if !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected diff.ErrCapabilityUnavailable when converter is nil, got %v", err)
	}

	// 3. In-process caller function (requiresProgramPermission=false) runs without consulting allowProgram (REQ-patch-driver-function).
	out, err := driver.ConvertWithCache(ctx, input, converter, cache, true, false, false, sink)
	if err != nil || !bytes.Equal(out, []byte("converted text\n")) {
		t.Fatalf("ConvertWithCache failed: %v, out=%q", err, out)
	}
	if converterCalls != 1 || cache.stores != 1 || len(diags) != 1 || string(diags[0].Bytes) != "pdf2text note\n" {
		t.Fatalf("unexpected calls=%d stores=%d diags=%+v", converterCalls, cache.stores, diags)
	}

	// 4. Cache hit returns identical bytes without invoking converter or requiring program permission (REQ-patch-cache-equivalence).
	outCached, err := driver.ConvertWithCache(ctx, input, converter, cache, true, true, false, sink)
	if err != nil || !bytes.Equal(outCached, []byte("converted text\n")) {
		t.Fatalf("expected cache hit to succeed even with allowProgram=false, got %v, %q", err, outCached)
	}
	if converterCalls != 1 {
		t.Fatalf("expected converter not to be invoked on cache hit, got %d calls", converterCalls)
	}

	// 5. Changing command identity misses the cache and requires permission for external program (REQ-patch-cache).
	inputChangedCmd := input
	inputChangedCmd.Command = "pdf2text --v2"
	_, err = driver.ConvertWithCache(ctx, inputChangedCmd, converter, cache, true, true, false, sink)
	if !errors.Is(err, driver.ErrProgramRefused) {
		t.Fatalf("expected cache miss on changed command to refuse denied program, got %v", err)
	}

	// 6. Converter execution failure wraps in *DiffDriverFailedError retaining underlying cause (REQ-patch-driver-failure).
	execBoom := errors.New("nonzero exit")
	failConv := driver.TextConverterFunc(func(_ context.Context, _ driver.TextconvInput) ([]byte, []byte, error) {
		return nil, []byte("stderr err\n"), execBoom
	})
	_, err = driver.ConvertWithCache(ctx, inputChangedCmd, failConv, nil, false, false, false, sink)
	var drvFailed *driver.DiffDriverFailedError
	if !errors.As(err, &drvFailed) || !errors.Is(err, driver.ErrDiffDriverFailed) || !errors.Is(err, execBoom) {
		t.Fatalf("expected DiffDriverFailedError wrapping execBoom, got %v", err)
	}

	// 7. Cache Lookup and Store failures match object.ErrStorageFailure while preserving underlying cause (REQ-patch-outcomes).
	diskErr := errors.New("disk I/O failure")
	errLookupCache := newMemTextconvCache()
	errLookupCache.lookupErr = diskErr
	_, err = driver.ConvertWithCache(ctx, input, converter, errLookupCache, true, false, false, nil)
	if !errors.Is(err, object.ErrStorageFailure) || !errors.Is(err, diskErr) {
		t.Fatalf("expected cache lookup error to match object.ErrStorageFailure and diskErr, got %v", err)
	}

	errStoreCache := newMemTextconvCache()
	errStoreCache.storeErr = diskErr
	_, err = driver.ConvertWithCache(ctx, inputChangedCmd, converter, errStoreCache, true, false, false, nil)
	if !errors.Is(err, object.ErrStorageFailure) || !errors.Is(err, diskErr) {
		t.Fatalf("expected cache store error to match object.ErrStorageFailure and diskErr, got %v", err)
	}

	// 8. External program refusal implementing IsProgramRefusal() maps to *driver.ProgramRefusedError (retaining Cause) rather than *DiffDriverFailedError.
	extRefusal := &extProgramRefusalStub{msg: "host policy denied textconv"}
	refusingConv := driver.TextConverterFunc(func(_ context.Context, _ driver.TextconvInput) ([]byte, []byte, error) {
		return nil, nil, extRefusal
	})
	_, err = driver.ConvertWithCache(ctx, inputChangedCmd, refusingConv, nil, true, true, true, nil)
	var drvRefused *driver.ProgramRefusedError
	if !errors.Is(err, driver.ErrProgramRefused) || errors.Is(err, driver.ErrDiffDriverFailed) ||
		!errors.As(err, &drvRefused) || !errors.Is(err, extRefusal) {
		t.Fatalf("ConvertWithCache(IsProgramRefusal) = %v, want *driver.ProgramRefusedError wrapping cause", err)
	}
}

type extProgramRefusalStub struct {
	msg string
}

func (e *extProgramRefusalStub) Error() string          { return e.msg }
func (e *extProgramRefusalStub) IsProgramRefusal() bool { return true }
