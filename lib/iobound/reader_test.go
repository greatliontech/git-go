package iobound_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/iobound"
	"pgregory.net/rapid"
)

type spyReadCloser struct {
	r      io.Reader
	closed atomic.Int32
}

func (s *spyReadCloser) Read(p []byte) (int, error) { return s.r.Read(p) }
func (s *spyReadCloser) Close() error {
	s.closed.Add(1)
	return nil
}

type nativeDeadlineReader struct {
	unblock chan struct{}
	dl      atomic.Int64
	failSet bool
}

func (n *nativeDeadlineReader) SetReadDeadline(t time.Time) error {
	if n.failSet {
		return errors.New("unsupported deadline")
	}
	if t.IsZero() {
		n.dl.Store(0)
		return nil
	}
	n.dl.Store(t.UnixNano())
	if !t.After(time.Now()) {
		select {
		case <-n.unblock:
		default:
			close(n.unblock)
		}
	}
	return nil
}

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

func (n *nativeDeadlineReader) Read(p []byte) (int, error) {
	dlNano := n.dl.Load()
	var timerC <-chan time.Time
	if dlNano > 0 {
		wait := time.Until(time.Unix(0, dlNano))
		if wait <= 0 {
			return 0, timeoutNetErr{}
		}
		tm := time.NewTimer(wait)
		defer tm.Stop()
		timerC = tm.C
	}
	select {
	case <-n.unblock:
		return 0, timeoutNetErr{}
	case <-timerC:
		return 0, timeoutNetErr{}
	}
}

func TestDeadlineReaderAndContextReader(t *testing.T) {
	t.Parallel()

	if !iobound.IsImmediateReader(bytes.NewReader(nil)) || !iobound.IsImmediateReader(&bytes.Buffer{}) || !iobound.IsImmediateReader(strings.NewReader("x")) {
		t.Fatal("expected memory readers to be immediate")
	}
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	if iobound.IsImmediateReader(pr) {
		t.Fatal("io.PipeReader must not be classified immediate")
	}

	// 1. Borrowed io.ReadCloser is NEVER closed on timeout, context cancel, or Close() when OwnedCloser is nil!
	spy := &spyReadCloser{r: pr}
	dl := iobound.NewDeadlineReader(spy, iobound.DefaultReaderOptions())
	if err := dl.SetReadDeadline(time.Now().Add(15 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	_, err := dl.Read(buf)
	if !errors.Is(err, iobound.ErrIdleTimeout) || !os.IsTimeout(err) {
		t.Fatalf("DeadlineReader timeout = %v, want ErrIdleTimeout", err)
	}
	if spy.closed.Load() != 0 {
		t.Fatalf("borrowed reader closed on timeout (count=%d)", spy.closed.Load())
	}
	if err := dl.Close(); err != nil {
		t.Fatal(err)
	}
	if spy.closed.Load() != 0 {
		t.Fatalf("borrowed reader closed on Close() (count=%d)", spy.closed.Load())
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = pw.Write([]byte("hello"))
	}()
	dl.JoinInFlight()
	wg.Wait()
	_ = dl.SetReadDeadline(time.Time{})
	n, err := dl.Read(buf)
	if err != nil || string(buf[:n]) != "hello" {
		t.Fatalf("buffered post-timeout read = (%q, %v), want (\"hello\", nil)", buf[:n], err)
	}
	if _, err := dl.Read(buf); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("post-Close unbuffered read on open borrowed stream = %v, want io.ErrClosedPipe", err)
	}

	// 2. Explicit OwnedCloser IS closed once on context cancellation and unblocks worker cleanly.
	pr2, pw2 := io.Pipe()
	defer pw2.Close()
	spyOwned := &spyReadCloser{r: pr2}
	ctx, cancel := context.WithCancel(context.Background())
	cr := iobound.NewContextReader(ctx, pr2, 5*time.Second, iobound.ReaderOptions{
		OwnedCloser: io.Closer(funcCloser(func() error {
			spyOwned.closed.Add(1)
			return pr2.Close()
		})),
	})
	var wg2 sync.WaitGroup
	wg2.Add(1)
	go func() {
		defer wg2.Done()
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	_, err = cr.Read(buf)
	wg2.Wait()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ContextReader cancel = %v, want context.Canceled", err)
	}
	if spyOwned.closed.Load() != 1 {
		t.Fatalf("OwnedCloser close count after cancel = %d, want 1", spyOwned.closed.Load())
	}
	if err := cr.Close(); err != nil {
		t.Fatal(err)
	}
	if spyOwned.closed.Load() != 1 {
		t.Fatalf("OwnedCloser double-closed on Close(): count=%d", spyOwned.closed.Load())
	}

	// 3. Native ReadDeadlineSetter path enforces idle timeout and context cancellation without pump goroutine,
	// and still closes OwnedCloser once on Close().
	nat := &nativeDeadlineReader{unblock: make(chan struct{})}
	var natClosed atomic.Int32
	crNat := iobound.NewContextReader(context.Background(), nat, 15*time.Millisecond, iobound.ReaderOptions{
		OwnedCloser: funcCloser(func() error {
			natClosed.Add(1)
			return nil
		}),
	})
	_, err = crNat.Read(buf)
	if !errors.Is(err, iobound.ErrIdleTimeout) {
		t.Fatalf("native ReadDeadlineSetter idle = %v, want ErrIdleTimeout", err)
	}
	if natClosed.Load() != 0 {
		t.Fatalf("native OwnedCloser closed before Close(): %d", natClosed.Load())
	}
	if err := crNat.Close(); err != nil || natClosed.Load() != 1 {
		t.Fatalf("native Close() = %v, closed=%d", err, natClosed.Load())
	}

	// Native ReadDeadlineSetter with context cancel wakes via AfterFunc(SetReadDeadline(now)).
	nat2 := &nativeDeadlineReader{unblock: make(chan struct{})}
	ctx2, cancel2 := context.WithCancel(context.Background())
	crNat2 := iobound.NewContextReader(ctx2, nat2, time.Hour, iobound.DefaultReaderOptions())
	var wg3 sync.WaitGroup
	wg3.Add(1)
	go func() {
		defer wg3.Done()
		time.Sleep(15 * time.Millisecond)
		cancel2()
	}()
	if _, err := crNat2.Read(buf); !errors.Is(err, context.Canceled) {
		wg3.Wait()
		t.Fatalf("native ReadDeadlineSetter cancel = %v, want context.Canceled", err)
	}
	wg3.Wait()

	// 4. Property: ContextReader + ContextWriter over io.Pipe round-trips arbitrary byte streams across arbitrary chunk sizes.
	rapid.Check(t, func(rt *rapid.T) {
		payload := rapid.SliceOfN(rapid.Byte(), 0, 2048).Draw(rt, "payload")
		readChunk := rapid.IntRange(1, 257).Draw(rt, "readChunk")
		writeChunk := rapid.IntRange(1, 257).Draw(rt, "writeChunk")

		rPipe, wPipe := io.Pipe()
		cw := iobound.NewContextWriter(context.Background(), wPipe, 2*time.Second, iobound.WriterOptions{OwnedCloser: wPipe})
		crPipe := iobound.NewContextReader(context.Background(), rPipe, 2*time.Second, iobound.ReaderOptions{OwnedCloser: rPipe})

		var wWG sync.WaitGroup
		var wErr error
		wWG.Add(1)
		go func() {
			defer wWG.Done()
			for off := 0; off < len(payload); off += writeChunk {
				end := min(len(payload), off+writeChunk)
				if _, err := cw.Write(payload[off:end]); err != nil {
					wErr = err
					break
				}
			}
			_ = cw.Close()
		}()

		var got bytes.Buffer
		rb := make([]byte, readChunk)
		for {
			n, rErr := crPipe.Read(rb)
			if n > 0 {
				got.Write(rb[:n])
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
			if rErr != nil {
				_ = crPipe.Close()
				wWG.Wait()
				rt.Fatalf("crPipe.Read: %v", rErr)
			}
		}
		_ = crPipe.Close()
		wWG.Wait()
		if wErr != nil {
			rt.Fatalf("cw.Write: %v", wErr)
		}
		if !bytes.Equal(got.Bytes(), payload) {
			rt.Fatalf("stream mismatch: got %d bytes, want %d", got.Len(), len(payload))
		}
	})

	// 5. Concurrent JoinInFlight / AbortAndWait / Close with slow OwnedCloser.Close and fallback ReadDeadlineSetter (`-race`).
	prSlow, pwSlow := io.Pipe()
	defer pwSlow.Close()
	var slowCloseDone atomic.Bool
	dlConc := iobound.NewDeadlineReader(prSlow, iobound.ReaderOptions{
		Persistent: true,
		OwnedCloser: funcCloser(func() error {
			time.Sleep(15 * time.Millisecond)
			slowCloseDone.Store(true)
			return prSlow.Close()
		}),
	})
	cCtxConc, cCancelConc := context.WithCancel(context.Background())
	var concWG sync.WaitGroup
	concWG.Add(3)
	go func() {
		defer concWG.Done()
		_, _ = dlConc.ReadContext(cCtxConc, time.Second, make([]byte, 8))
	}()
	go func() {
		defer concWG.Done()
		time.Sleep(3 * time.Millisecond)
		cCancelConc()
		dlConc.JoinInFlight()
	}()
	go func() {
		defer concWG.Done()
		time.Sleep(3 * time.Millisecond)
		_ = dlConc.Close()
		if !slowCloseDone.Load() {
			t.Error("Close() returned before OwnedCloser.Close() completed")
		}
	}()
	concWG.Wait()
	if _, err := dlConc.Read(make([]byte, 4)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("post-Close DeadlineReader.Read = %v, want io.ErrClosedPipe", err)
	}

	// ReadDeadlineSetter failing SetReadDeadline falls back cleanly under concurrent Read + Close without racing on c.dl.
	prFB, pwFB := io.Pipe()
	defer pwFB.Close()
	natFail := &nativeDeadlineReader{unblock: make(chan struct{}), failSet: true}
	_ = prFB.Close()
	crFB := iobound.NewContextReader(context.Background(), natFail, 10*time.Millisecond, iobound.ReaderOptions{
		OwnedCloser: funcCloser(func() error {
			select {
			case <-natFail.unblock:
			default:
				close(natFail.unblock)
			}
			return nil
		}),
	})
	var fbWG sync.WaitGroup
	fbWG.Add(2)
	go func() {
		defer fbWG.Done()
		_, _ = crFB.Read(make([]byte, 8))
	}()
	go func() {
		defer fbWG.Done()
		time.Sleep(3 * time.Millisecond)
		_ = crFB.Close()
	}()
	fbWG.Wait()
}

type funcCloser func() error

func (f funcCloser) Close() error { return f() }
