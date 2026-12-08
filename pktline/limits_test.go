package pktline_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestValidateLimits(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-limit-values",
		"REQ-protocol-input-first",
	)

	if def := pktline.DefaultLimits(); def != (pktline.Limits{}) {
		t.Fatalf("DefaultLimits() = %+v, want zero Limits", def)
	}
	if err := pktline.ValidateLimits(pktline.DefaultLimits(), pktline.DirectionRead, "git-upload-pack", "adv"); err != nil {
		t.Fatalf("ValidateLimits(zero) = %v", err)
	}
	if err := pktline.ValidateLimits(pktline.Limits{
		MaxPhasePackets: opt.Of[int64](10),
		MaxTotalBytes:   opt.Of[int64](4096),
		IdleTimeout:     opt.Of(time.Second),
	}, pktline.DirectionWrite, "git-receive-pack", "push"); err != nil {
		t.Fatalf("ValidateLimits(positive) = %v", err)
	}

	badCases := []struct {
		name      string
		lim       pktline.Limits
		dir       pktline.Direction
		wantLimit pktline.LimitKind
	}{
		{
			name:      "invalid direction",
			lim:       pktline.Limits{},
			dir:       pktline.Direction(99),
			wantLimit: pktline.LimitNone,
		},
		{
			name:      "negative MaxPhasePackets",
			lim:       pktline.Limits{MaxPhasePackets: opt.Of[int64](-1)},
			dir:       pktline.DirectionRead,
			wantLimit: pktline.LimitPhasePackets,
		},
		{
			name:      "negative MaxTotalBytes",
			lim:       pktline.Limits{MaxTotalBytes: opt.Of[int64](-5)},
			dir:       pktline.DirectionWrite,
			wantLimit: pktline.LimitTotalBytes,
		},
		{
			name:      "negative IdleTimeout",
			lim:       pktline.Limits{IdleTimeout: opt.Of(-time.Millisecond)},
			dir:       pktline.DirectionRead,
			wantLimit: pktline.LimitIdle,
		},
	}
	for _, tc := range badCases {
		err := pktline.ValidateLimits(tc.lim, tc.dir, "git-upload-pack", "neg")
		if !errors.Is(err, pktline.ErrProtocol) {
			t.Fatalf("%s: got %v, want ErrProtocol", tc.name, err)
		}
		var perr *pktline.ProtocolError
		if !errors.As(err, &perr) || perr.Limit != tc.wantLimit || perr.Service != "git-upload-pack" || perr.Phase != "neg" {
			t.Fatalf("%s: ProtocolError = %+v", tc.name, perr)
		}
	}
}

func TestMemoryPipeDuplexDeadlinesAndClose(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-memory-conversation",
		"REQ-protocol-limit-idle",
	)

	// Nil *MemoryPipe safety.
	var nilPipe *pktline.MemoryPipe
	if _, err := nilPipe.Read(make([]byte, 1)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("nilPipe.Read = %v, want ErrClosedPipe", err)
	}
	if _, err := nilPipe.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("nilPipe.Write = %v, want ErrClosedPipe", err)
	}
	if err := nilPipe.SetReadDeadline(time.Now()); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("nilPipe.SetReadDeadline = %v, want ErrClosedPipe", err)
	}
	if err := nilPipe.SetWriteDeadline(time.Now()); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("nilPipe.SetWriteDeadline = %v, want ErrClosedPipe", err)
	}
	if err := nilPipe.Close(); err != nil {
		t.Fatalf("nilPipe.Close = %v, want nil", err)
	}

	// Past deadlines fail immediately with a Timeout() error; clearing deadline restores transfer.
	a, b := pktline.NewMemoryPipe()
	if err := a.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	var timeoutIface interface{ Timeout() bool }
	if _, err := a.Read(make([]byte, 4)); err == nil || !errors.As(err, &timeoutIface) || !timeoutIface.Timeout() {
		t.Fatalf("past SetReadDeadline Read = %v, want Timeout() error", err)
	}
	if err := a.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}

	if err := a.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Write([]byte("ping")); err == nil || !errors.As(err, &timeoutIface) || !timeoutIface.Timeout() {
		t.Fatalf("past SetWriteDeadline Write = %v, want Timeout() error", err)
	}
	if err := a.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}

	// Dynamic SetReadDeadline wakes an already-blocked Read call without wall-clock sleeps.
	if err := a.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var wgWake sync.WaitGroup
	wgWake.Add(1)
	readErrCh := make(chan error, 1)
	go func() {
		defer wgWake.Done()
		_, rerr := a.Read(make([]byte, 8))
		readErrCh <- rerr
	}()
	rerr := <-readErrCh
	wgWake.Wait()
	if rerr == nil || !errors.As(rerr, &timeoutIface) || !timeoutIface.Timeout() {
		t.Fatalf("dynamically expired Read = %v, want Timeout() error", rerr)
	}
	if err := a.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}

	// Bidirectional exchange followed by clean Close() EOF / ErrClosedPipe semantics.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 4)
		if _, err := io.ReadFull(b, buf); err != nil || string(buf) != "ping" {
			return
		}
		_, _ = b.Write([]byte("pong"))
	}()
	if _, err := a.Write([]byte("ping")); err != nil {
		t.Fatalf("a.Write(ping): %v", err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(a, reply); err != nil || string(reply) != "pong" {
		t.Fatalf("a.Read(pong) = (%q, %v)", reply, err)
	}
	wg.Wait()

	if err := a.Close(); err != nil {
		t.Fatalf("a.Close: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("idempotent a.Close: %v", err)
	}
	// Peer b observes io.EOF on Read and io.ErrClosedPipe on Write; closed a observes io.ErrClosedPipe on both.
	if n, err := b.Read(make([]byte, 4)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("peer b.Read after a.Close = (%d, %v), want (0, io.EOF)", n, err)
	}
	if _, err := b.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("peer b.Write after a.Close = %v, want ErrClosedPipe", err)
	}
	if _, err := a.Read(make([]byte, 4)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("closed a.Read = %v, want ErrClosedPipe", err)
	}
	if _, err := a.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("closed a.Write = %v, want ErrClosedPipe", err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("b.Close: %v", err)
	}

	// Once writer side is closed via a.Close(), an in-flight
	// blocked a.Write still in waitingWriters must NEVER be drained by b.Read;
	// b.Read must observe (0, io.EOF) and a.Write must observe io.ErrClosedPipe.
	for iter := range 100 {
		pa, pb := pktline.NewMemoryPipe()
		type writeOutcome struct {
			n   int
			err error
		}
		wCh := make(chan writeOutcome, 1)
		go func() {
			n, wErr := pa.Write([]byte("abcdefgh"))
			wCh <- writeOutcome{n: n, err: wErr}
		}()

		var first4 [4]byte
		if _, rErr := io.ReadFull(pb, first4[:]); rErr != nil || string(first4[:]) != "abcd" {
			t.Fatalf("iter %d: initial ReadFull = (%q, %v)", iter, first4[:], rErr)
		}
		// At this exact point pa.Write holds remaining "efgh" queued in waitingWriters.
		if cErr := pa.Close(); cErr != nil {
			t.Fatalf("iter %d: pa.Close: %v", iter, cErr)
		}
		var rest [4]byte
		nRest, restErr := pb.Read(rest[:])
		wOut := <-wCh
		_ = pb.Close()
		if nRest != 0 || !errors.Is(restErr, io.EOF) {
			t.Fatalf("iter %d: pb.Read after pa.Close = (%d, %v), want (0, io.EOF)", iter, nRest, restErr)
		}
		if wOut.n != 4 || !errors.Is(wOut.err, io.ErrClosedPipe) {
			t.Fatalf("iter %d: pa.Write after pa.Close = (%d, %v), want (4, io.ErrClosedPipe)", iter, wOut.n, wOut.err)
		}
	}

	// An already-expired explicit SetReadDeadline / SetWriteDeadline
	// on MemoryPipe still fails immediately even when Reader/Writer enforces a long IdleTimeout.
	ctx := context.Background()
	ra, rb := pktline.NewMemoryPipe()
	if err := ra.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	idleReader, err := pktline.NewReaderWithOptions(ra, pktline.ReaderOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of(time.Hour)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idleReader.ReadPacket(ctx); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("expired SetReadDeadline with IdleTimeout = %v, want ErrProtocol", err)
	}
	_ = ra.Close()
	_ = rb.Close()

	wa, wb := pktline.NewMemoryPipe()
	if err := wa.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	idleWriter, err := pktline.NewWriterWithOptions(wa, pktline.WriterOptions{
		Limits: pktline.Limits{IdleTimeout: opt.Of(time.Hour)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := idleWriter.WriteFlush(ctx); !errors.Is(err, pktline.ErrProtocol) {
		t.Fatalf("expired SetWriteDeadline with IdleTimeout = %v, want ErrProtocol", err)
	}
	_ = wa.Close()
	_ = wb.Close()
}

func TestMemoryPipeDuplexChunkedRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-memory-conversation",
	)

	rapid.Check(t, func(rt *rapid.T) {
		aToBBytes := rapid.SliceOfN(rapid.Byte(), 0, 4096).Draw(rt, "aToB")
		bToABytes := rapid.SliceOfN(rapid.Byte(), 0, 4096).Draw(rt, "bToA")
		wrChunkA := rapid.IntRange(1, 257).Draw(rt, "wrChunkA")
		rdChunkB := rapid.IntRange(1, 257).Draw(rt, "rdChunkB")
		wrChunkB := rapid.IntRange(1, 257).Draw(rt, "wrChunkB")
		rdChunkA := rapid.IntRange(1, 257).Draw(rt, "rdChunkA")

		a, b := pktline.NewMemoryPipe()

		var gotAtB, gotAtA bytes.Buffer
		errCh := make(chan error, 4)
		var wg sync.WaitGroup
		wg.Add(3)

		// Writer A -> B (then closes A? No: only close after B->A also finishes, so send exact lengths!).
		go func() {
			defer wg.Done()
			rem := aToBBytes
			for len(rem) > 0 {
				c := min(len(rem), wrChunkA)
				if _, err := a.Write(rem[:c]); err != nil {
					errCh <- err
					return
				}
				rem = rem[c:]
			}
		}()

		// Writer B -> A.
		go func() {
			defer wg.Done()
			rem := bToABytes
			for len(rem) > 0 {
				c := min(len(rem), wrChunkB)
				if _, err := b.Write(rem[:c]); err != nil {
					errCh <- err
					return
				}
				rem = rem[c:]
			}
		}()

		// Reader at B reading exact len(aToBBytes).
		go func() {
			defer wg.Done()
			buf := make([]byte, rdChunkB)
			for gotAtB.Len() < len(aToBBytes) {
				want := min(len(buf), len(aToBBytes)-gotAtB.Len())
				n, err := b.Read(buf[:want])
				if n > 0 {
					gotAtB.Write(buf[:n])
				}
				if err != nil {
					errCh <- err
					return
				}
			}
		}()

		// Foreground reads at A exact len(bToABytes).
		bufA := make([]byte, rdChunkA)
		for gotAtA.Len() < len(bToABytes) {
			want := min(len(bufA), len(bToABytes)-gotAtA.Len())
			n, err := a.Read(bufA[:want])
			if n > 0 {
				gotAtA.Write(bufA[:n])
			}
			if err != nil {
				errCh <- err
				break
			}
		}

		wg.Wait()
		_ = a.Close()
		_ = b.Close()
		close(errCh)
		for err := range errCh {
			if err != nil {
				rt.Fatalf("duplex pipe error: %v", err)
			}
		}
		if !bytes.Equal(gotAtB.Bytes(), aToBBytes) {
			rt.Fatalf("a->b mismatch: got %d bytes, want %d", gotAtB.Len(), len(aToBBytes))
		}
		if !bytes.Equal(gotAtA.Bytes(), bToABytes) {
			rt.Fatalf("b->a mismatch: got %d bytes, want %d", gotAtA.Len(), len(bToABytes))
		}
	})
}

type testNonBlockingStream struct {
	r           io.Reader
	w           io.Writer
	nonBlocking bool
}

func (s *testNonBlockingStream) Read(p []byte) (int, error)  { return s.r.Read(p) }
func (s *testNonBlockingStream) Write(p []byte) (int, error) { return s.w.Write(p) }
func (s *testNonBlockingStream) IsNonBlocking() bool         { return s.nonBlocking }

func TestNonBlockingStreamIdleTimeoutAdmission(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lim := pktline.Limits{IdleTimeout: opt.Of(time.Second)}

	nbReader := &testNonBlockingStream{r: bytes.NewReader([]byte("0006hi0000")), nonBlocking: true}
	rd, err := pktline.NewReaderWithOptions(nbReader, pktline.ReaderOptions{Limits: lim})
	if err != nil {
		t.Fatalf("NewReaderWithOptions(NonBlockingStream=true): %v", err)
	}
	got, err := rd.ReadDataUntilFlush(ctx)
	if err != nil || string(got) != "hi" {
		t.Fatalf("ReadDataUntilFlush = (%q, %v), want (\"hi\", nil)", got, err)
	}

	blockingReader := &testNonBlockingStream{r: bytes.NewReader([]byte("0000")), nonBlocking: false}
	var pErr *pktline.ProtocolError
	if _, err := pktline.NewReaderWithOptions(blockingReader, pktline.ReaderOptions{Limits: lim}); !errors.As(err, &pErr) || pErr.Limit != pktline.LimitIdle {
		t.Fatalf("NewReaderWithOptions(NonBlockingStream=false) = %v, want LimitIdle ProtocolError", err)
	}

	var sink bytes.Buffer
	nbWriter := &testNonBlockingStream{w: &sink, nonBlocking: true}
	wr, err := pktline.NewWriterWithOptions(nbWriter, pktline.WriterOptions{Limits: lim})
	if err != nil {
		t.Fatalf("NewWriterWithOptions(NonBlockingStream=true): %v", err)
	}
	if _, err := wr.WriteData(ctx, []byte("ok")); err != nil {
		t.Fatalf("WriteData: %v", err)
	}
	if err := wr.WriteFlush(ctx); err != nil {
		t.Fatalf("WriteFlush: %v", err)
	}
	if sink.String() != "0006ok0000" {
		t.Fatalf("sink = %q, want 0006ok0000", sink.String())
	}

	blockingWriter := &testNonBlockingStream{w: &sink, nonBlocking: false}
	if _, err := pktline.NewWriterWithOptions(blockingWriter, pktline.WriterOptions{Limits: lim}); !errors.As(err, &pErr) || pErr.Limit != pktline.LimitIdle {
		t.Fatalf("NewWriterWithOptions(NonBlockingStream=false) = %v, want LimitIdle ProtocolError", err)
	}
}
