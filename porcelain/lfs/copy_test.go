package lfs_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lfs"
	plfs "github.com/greatliontech/git-go/porcelain/lfs"
	"github.com/greatliontech/git-go/stores/lfs/fs"
	"github.com/greatliontech/git-go/stores/lfs/mem"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCopyPayloadsNarrowCapabilitiesHardLinkFallbackSkipExistingAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-standalone-file",
		"REQ-lfs-transfer-standalone-file-policy",
		"REQ-lfs-transfer-precedence",
		"REQ-lfs-transfer-size-admission",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	dataA := []byte("alpha-payload-bytes-for-copy")
	pairA, err := lfs.HashBytes(dataA)
	if err != nil {
		t.Fatal(err)
	}
	emptyPair, err := lfs.HashBytes(nil)
	if err != nil {
		t.Fatal(err)
	}

	// Nil context panics.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected nil context panic in CopyPayloads")
			}
		}()
		_, _ = plfs.CopyPayloads(nil, &narrowMapReader{}, &narrowMapWriter{}, nil, plfs.DefaultCopyOptions()) //nolint:staticcheck // intentional nil-context misuse test
	}()

	// Upfront local validation precedes canceled context (`REQ-lfs-transfer-precedence`).
	if _, err := plfs.CopyPayloads(canceledCtx, nil, &narrowMapWriter{}, nil, plfs.DefaultCopyOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("CopyPayloads(nil src, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := plfs.CopyPayloads(canceledCtx, &narrowMapReader{}, nil, nil, plfs.DefaultCopyOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("CopyPayloads(nil dst, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	badBounds := plfs.DefaultCopyOptions()
	badBounds.Bounds.MaxPayloadBytes = -1
	if _, err := plfs.CopyPayloads(canceledCtx, &narrowMapReader{}, &narrowMapWriter{}, nil, badBounds); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("CopyPayloads(invalid bounds, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	conflictPairs := []lfs.PayloadPair{pairA, {OID: pairA.OID, Size: pairA.Size + 1}}
	if _, err := plfs.CopyPayloads(canceledCtx, &narrowMapReader{}, &narrowMapWriter{}, conflictPairs, plfs.DefaultCopyOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("CopyPayloads(conflicting pairs, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := plfs.CopyPayloads(canceledCtx, &narrowMapReader{}, &narrowMapWriter{}, []lfs.PayloadPair{pairA}, plfs.DefaultCopyOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("CopyPayloads(valid options, canceledCtx) = %v, want context.Canceled", err)
	}

	// Narrow 1-method PayloadReader + 1-method PayloadWriter (without PayloadPresence or linkers).
	narrowSrc := &narrowMapReader{
		data: map[lfs.PayloadPair][]byte{pairA: dataA},
	}
	narrowDst := &narrowMapWriter{}
	outcomes, err := plfs.CopyPayloads(ctx, narrowSrc, narrowDst, []lfs.PayloadPair{emptyPair, pairA, pairA}, plfs.DefaultCopyOptions())
	if err != nil || len(outcomes) != 2 {
		t.Fatalf("CopyPayloads(narrow 1-method seams) = (%+v, %v)", outcomes, err)
	}
	if !outcomes[0].Downloaded || !outcomes[1].Downloaded || outcomes[1].Adapter != "copy" {
		t.Fatalf("unexpected narrow outcomes: %+v", outcomes)
	}
	if !bytes.Equal(narrowDst.data[pairA], dataA) || len(narrowDst.data[emptyPair]) != 0 {
		t.Fatalf("narrow destination bytes mismatch: %v", narrowDst.data)
	}

	// Known-size admission refuses oversized payload as ErrLimitExceeded before opening src.
	tinyOpts := plfs.DefaultCopyOptions()
	tinyOpts.Bounds.MaxPayloadBytes = 4
	limitOut, limitErr := plfs.CopyPayloads(ctx, narrowSrc, &narrowMapWriter{}, []lfs.PayloadPair{pairA}, tinyOpts)
	if !errors.Is(limitErr, lfs.ErrLimitExceeded) || len(limitOut) != 1 || !errors.Is(limitOut[0].Err, lfs.ErrLimitExceeded) {
		t.Fatalf("CopyPayloads(MaxPayloadBytes=4) = (%+v, %v), want ErrLimitExceeded", limitOut, limitErr)
	}

	// HasPayload failure surfaces cleanly on outcome and return error.
	sentinelHasErr := errors.New("presence lookup failed")
	failHasOut, failHasErr := plfs.CopyPayloads(ctx, narrowSrc, failingPresenceWriter{PayloadWriter: &narrowMapWriter{}, err: sentinelHasErr}, []lfs.PayloadPair{pairA}, plfs.DefaultCopyOptions())
	if !errors.Is(failHasErr, sentinelHasErr) || len(failHasOut) != 1 || !errors.Is(failHasOut[0].Err, sentinelHasErr) {
		t.Fatalf("CopyPayloads(HasPayload err) = (%+v, %v)", failHasOut, failHasErr)
	}

	// OS hard-link fast path between two `*lfsfs.Store` instances + SkippedExisting on repeat + zero server availability.
	srcFS, err := lfsfs.Open(context.Background(), filepath.Join(t.TempDir(), "src-lfs"), lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcFS.Close() }()
	dstFS, err := lfsfs.Open(context.Background(), filepath.Join(t.TempDir(), "dst-lfs"), lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstFS.Close() }()

	if _, err := srcFS.PutPayload(ctx, bytes.NewReader(dataA), lfs.DefaultPutPayloadOptions()); err != nil {
		t.Fatal(err)
	}
	fsOut1, err := plfs.CopyPayloads(ctx, srcFS, dstFS, []lfs.PayloadPair{pairA}, plfs.DefaultCopyOptions())
	if err != nil || len(fsOut1) != 1 || !fsOut1[0].Downloaded || fsOut1[0].SkippedExisting {
		t.Fatalf("CopyPayloads(fs -> fs first) = (%+v, %v)", fsOut1, err)
	}
	fsOut2, err := plfs.CopyPayloads(ctx, srcFS, dstFS, []lfs.PayloadPair{pairA}, plfs.DefaultCopyOptions())
	if err != nil || len(fsOut2) != 1 || !fsOut2[0].SkippedExisting {
		t.Fatalf("CopyPayloads(fs -> fs second) = (%+v, %v), want SkippedExisting", fsOut2, err)
	}
	if hasAvail, aErr := dstFS.HasAvailability(ctx, lfs.NewRepositoryID("repo-x"), pairA); aErr != nil || hasAvail {
		t.Fatalf("CopyPayloads must confer zero server availability: hasAvail=%v err=%v", hasAvail, aErr)
	}

	// Cross-store fallback (`*lfsfs.Store` -> `*lfsmem.Store` and `*lfsmem.Store` -> `*lfsfs.Store`).
	memDst := lfsmem.New(lfsmem.DefaultOptions())

	if out, err := plfs.CopyPayloads(ctx, srcFS, memDst, []lfs.PayloadPair{pairA}, plfs.DefaultCopyOptions()); err != nil || len(out) != 1 || !out[0].Downloaded {
		t.Fatalf("CopyPayloads(fs -> mem fallback) = (%+v, %v)", out, err)
	}
	dataB := []byte(strings.Repeat("mem-to-fs-", 16))
	putB, err := memDst.PutPayload(ctx, bytes.NewReader(dataB), lfs.DefaultPutPayloadOptions())
	if err != nil {
		t.Fatal(err)
	}
	if out, err := plfs.CopyPayloads(ctx, memDst, dstFS, []lfs.PayloadPair{putB.Pair}, plfs.DefaultCopyOptions()); err != nil || len(out) != 1 || !out[0].Downloaded {
		t.Fatalf("CopyPayloads(mem -> fs fallback) = (%+v, %v)", out, err)
	}
}

func TestCopyPayloadsRapidDifferential(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		src := lfsmem.New(lfsmem.DefaultOptions())

		dst := lfsmem.New(lfsmem.DefaultOptions())

		count := rapid.IntRange(0, 8).Draw(rt, "count")
		var pairs []lfs.PayloadPair
		preExisting := make(map[lfs.PayloadPair]bool)
		contents := make(map[lfs.PayloadPair][]byte)

		for i := range count {
			body := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(rt, "body")
			putRes, pErr := src.PutPayload(ctx, bytes.NewReader(body), lfs.DefaultPutPayloadOptions())
			if pErr != nil {
				rt.Fatal(pErr)
			}
			contents[putRes.Pair] = body
			if putRes.Pair.Size > 0 && rapid.Bool().Draw(rt, "seedDst") {
				if _, dErr := dst.PutPayload(ctx, bytes.NewReader(body), lfs.DefaultPutPayloadOptions()); dErr != nil {
					rt.Fatal(dErr)
				}
				preExisting[putRes.Pair] = true
			}
			pairs = append(pairs, putRes.Pair)
			if i%2 == 1 {
				// Exercise duplicate pair deduplication in request order.
				pairs = append(pairs, putRes.Pair)
			}
		}

		outcomes, cErr := plfs.CopyPayloads(ctx, src, dst, pairs, plfs.DefaultCopyOptions())
		if cErr != nil {
			rt.Fatalf("CopyPayloads failed: %v", cErr)
		}

		for _, out := range outcomes {
			wantSkip := preExisting[out.Pair] || out.Pair.Size == 0
			if out.SkippedExisting != wantSkip {
				rt.Fatalf("pair %v SkippedExisting = %v, want %v", out.Pair, out.SkippedExisting, wantSkip)
			}
			if !wantSkip && !out.Downloaded {
				rt.Fatalf("pair %v expected Downloaded=true", out.Pair)
			}
			if out.Pair.Size > 0 {
				rc, oErr := dst.OpenPayload(ctx, out.Pair, lfs.DefaultIOBounds())
				if oErr != nil {
					rt.Fatalf("dst.OpenPayload(%v): %v", out.Pair, oErr)
				}
				gotBytes, rErr := io.ReadAll(rc)
				_ = rc.Close()
				if rErr != nil || !bytes.Equal(gotBytes, contents[out.Pair]) {
					rt.Fatalf("dst payload mismatch for %v", out.Pair)
				}
			}
		}
	})
}
