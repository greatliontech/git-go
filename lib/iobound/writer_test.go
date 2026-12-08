package iobound_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/iobound"
)

type spyWriteCloser struct {
	w      io.Writer
	closed atomic.Int32
}

func (s *spyWriteCloser) Write(p []byte) (int, error) { return s.w.Write(p) }
func (s *spyWriteCloser) Close() error {
	s.closed.Add(1)
	return nil
}

type nativeDeadlineWriter struct {
	unblock chan struct{}
	dl      atomic.Int64
}

func (n *nativeDeadlineWriter) SetWriteDeadline(t time.Time) error {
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

func (n *nativeDeadlineWriter) Write(p []byte) (int, error) {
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

func TestDeadlineWriterAndContextWriter(t *testing.T) {
	t.Parallel()

	if !iobound.IsImmediateWriter(&bytes.Buffer{}) {
		t.Fatal("*bytes.Buffer should be immediate writer")
	}
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	if iobound.IsImmediateWriter(pw) {
		t.Fatal("io.PipeWriter must not be immediate writer")
	}

	// 1. Borrowed io.WriteCloser is NEVER closed on timeout or Close() when OwnedCloser is nil!
	spy := &spyWriteCloser{w: pw}
	dw := iobound.NewDeadlineWriter(spy, iobound.DefaultWriterOptions())
	if err := dw.SetWriteDeadline(time.Now().Add(15 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	_, err := dw.Write([]byte("stalled"))
	if !errors.Is(err, iobound.ErrIdleTimeout) || !os.IsTimeout(err) {
		t.Fatalf("DeadlineWriter timeout = %v, want ErrIdleTimeout", err)
	}
	if spy.closed.Load() != 0 {
		t.Fatalf("borrowed writer closed on timeout (count=%d)", spy.closed.Load())
	}
	if err := dw.Close(); err != nil {
		t.Fatal(err)
	}
	if spy.closed.Load() != 0 {
		t.Fatalf("borrowed writer closed on Close() (count=%d)", spy.closed.Load())
	}
	var drainWG sync.WaitGroup
	drainWG.Add(1)
	go func() {
		defer drainWG.Done()
		_, _ = io.Copy(io.Discard, pr)
	}()
	dw.JoinInFlight()
	_ = pw.Close()
	drainWG.Wait()

	// 2. Explicit OwnedCloser IS closed once on context cancellation and unblocks blocked write.
	pr2, pw2 := io.Pipe()
	defer pr2.Close()
	var ownedCloses atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	cw := iobound.NewContextWriter(ctx, pw2, 5*time.Second, iobound.WriterOptions{
		OwnedCloser: funcCloser(func() error {
			ownedCloses.Add(1)
			return pw2.Close()
		}),
	})
	var cancelWG sync.WaitGroup
	cancelWG.Add(1)
	go func() {
		defer cancelWG.Done()
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	if _, err := cw.Write([]byte("blocked")); !errors.Is(err, context.Canceled) {
		cancelWG.Wait()
		t.Fatalf("ContextWriter cancel = %v, want context.Canceled", err)
	}
	cancelWG.Wait()
	if ownedCloses.Load() != 1 {
		t.Fatalf("OwnedCloser close count after cancel = %d, want 1", ownedCloses.Load())
	}
	if err := cw.Close(); err != nil || ownedCloses.Load() != 1 {
		t.Fatalf("Close() = %v, ownedCloses=%d, want 1", err, ownedCloses.Load())
	}

	// 3. Native WriteDeadlineSetter enforces idle timeout and closes OwnedCloser on Close().
	nat := &nativeDeadlineWriter{unblock: make(chan struct{})}
	var natClosed atomic.Int32
	cwNat := iobound.NewContextWriter(context.Background(), nat, 15*time.Millisecond, iobound.WriterOptions{
		OwnedCloser: funcCloser(func() error {
			natClosed.Add(1)
			return nil
		}),
	})
	if _, err := cwNat.Write([]byte("x")); !errors.Is(err, iobound.ErrIdleTimeout) {
		t.Fatalf("native WriteDeadlineSetter idle = %v, want ErrIdleTimeout", err)
	}
	if natClosed.Load() != 0 {
		t.Fatalf("native OwnedCloser closed before Close(): %d", natClosed.Load())
	}
	if err := cwNat.Close(); err != nil || natClosed.Load() != 1 {
		t.Fatalf("native Close() = %v, closed=%d", err, natClosed.Load())
	}

	// 4. Concurrent WriteContext cancel + JoinInFlight + Close with slow OwnedCloser.Close never deadlocks or returns early.
	prSlow, pwSlow := io.Pipe()
	defer prSlow.Close()
	var slowCloseDone atomic.Bool
	dwConc := iobound.NewDeadlineWriter(pwSlow, iobound.WriterOptions{
		Persistent: true,
		OwnedCloser: funcCloser(func() error {
			time.Sleep(15 * time.Millisecond)
			slowCloseDone.Store(true)
			return pwSlow.Close()
		}),
	})
	cCtxConc, cCancelConc := context.WithCancel(context.Background())
	var concWG sync.WaitGroup
	concWG.Add(3)
	go func() {
		defer concWG.Done()
		_, _ = dwConc.WriteContext(cCtxConc, time.Second, []byte("blocked"))
	}()
	go func() {
		defer concWG.Done()
		time.Sleep(3 * time.Millisecond)
		cCancelConc()
		dwConc.JoinInFlight()
	}()
	go func() {
		defer concWG.Done()
		time.Sleep(3 * time.Millisecond)
		_ = dwConc.Close()
		if !slowCloseDone.Load() {
			t.Error("Close() returned before OwnedCloser.Close() completed")
		}
	}()
	concWG.Wait()
	if _, err := dwConc.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("post-Close DeadlineWriter.Write = %v, want io.ErrClosedPipe", err)
	}
}
