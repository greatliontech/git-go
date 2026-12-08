package lfs_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/stipulator/stipulate"
)

type decoratedPayloadPresence struct {
	base any
}

func (d decoratedPayloadPresence) UnwrapPayloadStore() any { return d.base }

func TestVerifiedStreamBoundsOwnerCheckAndAdapters(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-store-seam",
		"REQ-lfs-get",
		"REQ-lfs-put",
		"REQ-lfs-store-bounds",
		"REQ-lfs-hash-domain",
		"REQ-lfs-single-repository",
		"REQ-lfs-store-owner",
		"REQ-lfs-release",
		"REQ-lfs-transfer-limits",
	)

	ctx := context.Background()
	pair, _ := lfs.HashBytes([]byte("0123456789"))
	emptyPair, _ := lfs.HashBytes(nil)

	// Zero-value IOBounds{} admits 0-byte payloads and rejects positive-size payloads (`REQ-lfs-transfer-limits`).
	var zeroBounds lfs.IOBounds
	if err := lfs.CheckKnownSizeAdmission("get", 0, zeroBounds); err != nil {
		t.Fatalf("zero IOBounds must admit 0-byte payload, got %v", err)
	}
	if err := lfs.CheckKnownSizeAdmission("get", 1, zeroBounds); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("zero IOBounds must reject 1-byte payload with ErrLimitExceeded, got %v", err)
	}
	if err := lfs.ValidateIOBounds("get", lfs.IOBounds{MaxPayloadBytes: -1}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("negative MaxPayloadBytes expected ErrInvalidOptions, got %v", err)
	}

	// DefaultIOBounds with overridden MaxPayloadBytes enforces the new limit without any extra boolean!
	tightBounds := lfs.DefaultIOBounds()
	tightBounds.MaxPayloadBytes = 5
	if _, err := lfs.NewVerifiedPayloadReader(ctx, "get", pair, tightBounds, io.NopCloser(bytes.NewReader([]byte("0123456789")))); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("known excess size expected ErrLimitExceeded, got %v", err)
	}
	if _, err := lfs.ConsumeAndVerifyInput(ctx, "put", bytes.NewReader([]byte("012345")), lfs.PayloadPair{}, tightBounds, nil); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("stream exceeding MaxPayloadBytes expected ErrLimitExceeded, got %v", err)
	}

	// Verified stream detects corrupt bytes on EOF (`REQ-lfs-get`).
	corruptRC, err := lfs.NewVerifiedPayloadReader(ctx, "get", pair, lfs.DefaultIOBounds(), io.NopCloser(bytes.NewReader([]byte("012345678X"))))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(corruptRC); !errors.Is(err, lfs.ErrPayloadCorrupt) {
		t.Fatalf("corrupt stream expected ErrPayloadCorrupt, got %v", err)
	}

	// ConsumeAndVerifyInput verifies Expected whenever !Expected.IsZero().
	if _, err := lfs.ConsumeAndVerifyInput(ctx, "put", bytes.NewReader([]byte("wrong")), pair, lfs.DefaultIOBounds(), nil); !errors.Is(err, lfs.ErrPayloadCorrupt) {
		t.Fatalf("expected ErrPayloadCorrupt when Expected is set and mismatched, got %v", err)
	}
	if gotEmpty, err := lfs.ConsumeAndVerifyInput(ctx, "put", bytes.NewReader(nil), emptyPair, zeroBounds, nil); err != nil || gotEmpty != emptyPair {
		t.Fatalf("ConsumeAndVerifyInput(empty, zeroBounds) = (%+v, %v)", gotEmpty, err)
	}

	// Single-repository store owner check (`REQ-lfs-single-repository`, `REQ-lfs-store-owner`).
	singleStore := newSingleRepoTier1TestPayloadStore(lfs.NewRepositoryID("owner-repo"))
	if err := lfs.CheckStoreOwner(singleStore, lfs.NewRepositoryID("other-repo"), "batch"); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("mismatched owner repo expected ErrInvalidOptions, got %v", err)
	}
	if _, err := singleStore.PutPayload(ctx, bytes.NewReader([]byte("x")), lfs.DefaultPutPayloadOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("local cache write into single-repo server store expected ErrInvalidOptions, got %v", err)
	}

	// UnwrapPayloadAs traverses PayloadStoreUnwrapper layers.
	if _, ok := lfs.UnwrapPayloadAs[lfs.PayloadPresence](decoratedPayloadPresence{base: singleStore}); !ok {
		t.Fatalf("expected UnwrapPayloadAs[PayloadPresence] to unwrap decorator")
	}

	var nilPres lfs.PayloadPresenceFunc
	if ok, err := nilPres.HasPayload(ctx, pair); err != nil || ok {
		t.Fatalf("nil PayloadPresenceFunc = (%v, %v), want (false, nil)", ok, err)
	}

	var nilRange lfs.RangePayloadReaderFunc
	if _, err := nilRange.OpenPayloadRange(ctx, pair, 0, 4, lfs.DefaultIOBounds()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("nil RangePayloadReaderFunc = %v, want ErrInvalidOptions", err)
	}
	if _, err := nilRange.OpenPayloadRange(ctx, pair, 8, 4, lfs.DefaultIOBounds()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("out-of-bounds RangePayloadReaderFunc = %v, want ErrInvalidOptions", err)
	}

	rangeRC, err := lfs.NewBoundedRangeReader(ctx, "get-range", pair, 2, 5, lfs.DefaultIOBounds(), io.NopCloser(bytes.NewReader([]byte("23456789"))))
	if err != nil {
		t.Fatalf("NewBoundedRangeReader: %v", err)
	}
	gotRange, err := io.ReadAll(rangeRC)
	_ = rangeRC.Close()
	if err != nil || string(gotRange) != "23456" {
		t.Fatalf("NewBoundedRangeReader ReadAll = (%q, %v), want (\"23456\", nil)", gotRange, err)
	}

	truncRC, err := lfs.NewBoundedRangeReader(ctx, "get-range", pair, 2, 5, lfs.DefaultIOBounds(), io.NopCloser(bytes.NewReader([]byte("234"))))
	if err != nil {
		t.Fatalf("NewBoundedRangeReader(truncated): %v", err)
	}
	if _, err := io.ReadAll(truncRC); !errors.Is(err, lfs.ErrPayloadCorrupt) {
		t.Fatalf("truncated bounded range stream = %v, want ErrPayloadCorrupt", err)
	}

	// Non-EOF read error returned alongside the exact final byte of a bounded range must not be masked as io.EOF!
	wantReadErr := errors.New("underlying disk I/O error")
	finalErrRC, err := lfs.NewBoundedRangeReader(ctx, "get-range", pair, 0, 4, lfs.DefaultIOBounds(), io.NopCloser(&dataPlusErrReader{
		data: []byte("abcd"),
		err:  wantReadErr,
	}))
	if err != nil {
		t.Fatalf("NewBoundedRangeReader(finalErr): %v", err)
	}
	_, readErr := io.ReadAll(finalErrRC)
	_ = finalErrRC.Close()
	if !errors.Is(readErr, wantReadErr) {
		t.Fatalf("NewBoundedRangeReader ReadAll with final non-EOF error = %v, want %v", readErr, wantReadErr)
	}

	// NewIdleBoundedReader preserves pre-stall bytes and aborts stalled reads with ErrLimitExceeded.
	prIdle, pwIdle := io.Pipe()
	defer func() {
		_ = pwIdle.Close()
		_ = prIdle.Close()
	}()
	var wgIdle sync.WaitGroup
	defer wgIdle.Wait()
	wgIdle.Add(1)
	go func() {
		defer wgIdle.Done()
		_, _ = pwIdle.Write([]byte("prefix"))
	}()
	idleRC := lfs.NewIdleBoundedReader(ctx, "test-idle", 25*time.Millisecond, prIdle)
	defer func() { _ = idleRC.Close() }()
	var gotPrefix [16]byte
	nPref, pErr := idleRC.Read(gotPrefix[:])
	if pErr != nil || string(gotPrefix[:nPref]) != "prefix" {
		t.Fatalf("NewIdleBoundedReader first chunk = (%q, %v), want (\"prefix\", nil)", gotPrefix[:nPref], pErr)
	}
	if _, stallErr := idleRC.Read(gotPrefix[:]); !errors.Is(stallErr, lfs.ErrLimitExceeded) {
		t.Fatalf("NewIdleBoundedReader stalled chunk = %v, want ErrLimitExceeded", stallErr)
	}

	// Non-io.Closer blocking reader aborts on IdleTimeout, and borrowed io.ReadCloser is NEVER closed by NewIdleBoundedReader!
	unblockStoreR := make(chan struct{})
	defer close(unblockStoreR)
	nonCloserIdle := lfs.NewIdleBoundedReader(ctx, "non-closer", 20*time.Millisecond, nonCloserStoreReader{unblock: unblockStoreR})
	if _, err := nonCloserIdle.Read(gotPrefix[:]); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("NewIdleBoundedReader(non-Closer) = %v, want ErrLimitExceeded", err)
	}
	_ = nonCloserIdle.Close()

	borrowedClosed := false
	borrowedRC := &borrowedStoreReadCloser{
		unblock: unblockStoreR,
		onClose: func() { borrowedClosed = true },
	}
	borrowedIdle := lfs.NewIdleBoundedReader(ctx, "borrowed-rc", 20*time.Millisecond, borrowedRC)
	if _, err := borrowedIdle.Read(gotPrefix[:]); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("NewIdleBoundedReader(borrowed ReadCloser) = %v, want ErrLimitExceeded", err)
	}
	_ = borrowedIdle.Close()
	if borrowedClosed {
		t.Fatal("NewIdleBoundedReader closed caller-borrowed io.ReadCloser!")
	}

	// IdleTimeout == 0 with cancellable context still aborts blocked non-Closer Read on context cancellation!
	zeroIdleCtx, cancelZeroIdle := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancelZeroIdle()
	zeroIdleReader := lfs.NewIdleBoundedReader(zeroIdleCtx, "zero-idle-cancel", 0, nonCloserStoreReader{unblock: unblockStoreR})
	if _, err := zeroIdleReader.Read(gotPrefix[:]); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NewIdleBoundedReader(idle=0, ctx cancel) = %v, want context.DeadlineExceeded", err)
	}
	_ = zeroIdleReader.Close()
}

type nonCloserStoreReader struct {
	unblock <-chan struct{}
}

func (r nonCloserStoreReader) Read([]byte) (int, error) {
	<-r.unblock
	return 0, io.EOF
}

type borrowedStoreReadCloser struct {
	unblock <-chan struct{}
	onClose func()
}

func (r *borrowedStoreReadCloser) Read([]byte) (int, error) {
	<-r.unblock
	return 0, io.EOF
}

func (r *borrowedStoreReadCloser) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	return nil
}

type dataPlusErrReader struct {
	data []byte
	done bool
	err  error
}

func (r *dataPlusErrReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		r.done = true
		return n, r.err
	}
	return n, nil
}
