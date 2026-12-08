package iobound

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"
)

// ReadDeadlineSetter is implemented by readers (such as network connections and
// [*DeadlineReader]) that natively bound blocking Read calls by wall-clock time.
type ReadDeadlineSetter interface {
	SetReadDeadline(t time.Time) error
}

// IsImmediateReader reports whether r is a pure in-memory reader whose Read
// never blocks on external I/O.
func IsImmediateReader(r io.Reader) bool {
	switch r.(type) {
	case *bytes.Reader, *bytes.Buffer, *strings.Reader:
		return true
	default:
		return false
	}
}

// ReaderOptions configures a [*DeadlineReader] or [*ContextReader] using plain
// value fields.
type ReaderOptions struct {
	// Persistent keeps the background pump goroutine reusable across multiple
	// Read calls until Stop, Close, or a terminal Read error.
	Persistent bool
	// OwnedCloser, when non-nil, is closed on timeout/cancellation abort or
	// Close to unblock an in-flight Read and join the worker goroutine. When
	// nil, caller-borrowed readers are never closed automatically.
	OwnedCloser io.Closer
}

// DefaultReaderOptions returns zero-value [ReaderOptions] (`Persistent: false`,
// `OwnedCloser: nil`).
func DefaultReaderOptions() ReaderOptions { return ReaderOptions{} }

type readPumpResult struct {
	data []byte
	err  error
}

// DeadlineReader adapts a blocking [io.Reader] to [ReadDeadlineSetter] and
// context-aware idle-bounded reads without closing borrowed streams unless
// [ReaderOptions.OwnedCloser] or an explicit abort closer is supplied.
type DeadlineReader struct {
	r           io.Reader
	ownedCloser io.Closer
	persistent  bool

	mu       sync.Mutex
	deadline time.Time
	wakeCh   chan struct{}
	timer    *time.Timer
	pending  []byte
	pendErr  error
	hasPendE bool

	started       bool
	stopped       bool
	closed        bool
	inFlight      bool
	reqCh         chan int
	resCh         chan readPumpResult
	workerDone    chan struct{}
	closeOnce     sync.Once
	closeOwnedErr error
}

// NewDeadlineReader constructs a [*DeadlineReader] over r with opts.
func NewDeadlineReader(r io.Reader, opts ReaderOptions) *DeadlineReader {
	return &DeadlineReader{
		r:           r,
		ownedCloser: opts.OwnedCloser,
		persistent:  opts.Persistent,
	}
}

// SetReadDeadline sets the deadline for active and future [DeadlineReader.Read]
// calls. A zero [time.Time] clears the deadline.
func (d *DeadlineReader) SetReadDeadline(t time.Time) error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	d.deadline = t
	if !t.IsZero() && !t.After(time.Now()) && d.wakeCh != nil {
		close(d.wakeCh)
		d.wakeCh = nil
	}
	d.mu.Unlock()
	return nil
}

func (d *DeadlineReader) closeOwned() (bool, error) {
	if d.ownedCloser == nil {
		return false, nil
	}
	d.closeOnce.Do(func() {
		d.closeOwnedErr = d.ownedCloser.Close()
	})
	return true, d.closeOwnedErr
}

func (d *DeadlineReader) ensureWorkerLocked() {
	if d.started {
		return
	}
	d.started = true
	d.stopped = false
	reqCh := make(chan int, 1)
	resCh := make(chan readPumpResult, 1)
	done := make(chan struct{})
	d.reqCh = reqCh
	d.resCh = resCh
	d.workerDone = done
	persistent := d.persistent
	r := d.r
	go func() {
		defer close(done)
		if !persistent {
			reqLen, ok := <-reqCh
			if !ok {
				return
			}
			buf := make([]byte, reqLen)
			n, err := r.Read(buf)
			var data []byte
			if n > 0 {
				data = buf[:n]
			}
			resCh <- readPumpResult{data: data, err: err}
			return
		}
		var buf []byte
		for reqLen := range reqCh {
			if cap(buf) < reqLen {
				buf = make([]byte, max(reqLen, 4096))
			}
			n, err := r.Read(buf[:reqLen])
			var data []byte
			if n > 0 {
				data = bytes.Clone(buf[:n])
			}
			resCh <- readPumpResult{data: data, err: err}
			if err != nil {
				return
			}
		}
	}()
}

func (d *DeadlineReader) consumePumpResLocked(res readPumpResult) {
	d.inFlight = false
	if len(res.data) > 0 {
		d.pending = append(d.pending, res.data...)
	}
	if res.err != nil && !d.hasPendE {
		d.pendErr = res.err
		d.hasPendE = true
	}
	if !d.persistent || res.err != nil {
		if !d.stopped && d.reqCh != nil {
			d.stopped = true
			close(d.reqCh)
		}
		d.started = false
	}
}

// Read reads up to len(p) bytes from the underlying reader, honoring any active
// deadline configured via [DeadlineReader.SetReadDeadline].
func (d *DeadlineReader) Read(p []byte) (int, error) {
	return d.readInternal(nil, 0, p)
}

// ReadContext reads up to len(p) bytes under ctx with an optional per-call idle
// timeout (when idle > 0), returning ctx.Err() on context cancellation or
// [*IdleTimeoutError] on deadline/idle expiration.
func (d *DeadlineReader) ReadContext(ctx context.Context, idle time.Duration, p []byte) (int, error) {
	if ctx == nil {
		panic("iobound: nil context.Context in DeadlineReader.ReadContext is misuse")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return d.readInternal(ctx, idle, p)
}

func (d *DeadlineReader) readInternal(ctx context.Context, idle time.Duration, p []byte) (int, error) {
	if d == nil || d.r == nil {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}

	d.mu.Lock()
	if d.inFlight {
		select {
		case res := <-d.resCh:
			d.consumePumpResLocked(res)
		default:
		}
	}
	if len(d.pending) > 0 || d.hasPendE {
		n := copy(p, d.pending)
		d.pending = d.pending[n:]
		var err error
		if len(d.pending) == 0 && d.hasPendE {
			err = d.pendErr
			d.pendErr = nil
			d.hasPendE = false
		}
		d.mu.Unlock()
		return n, err
	}
	if d.closed {
		d.mu.Unlock()
		return 0, io.ErrClosedPipe
	}

	var (
		hasWait bool
		wait    time.Duration
	)
	if !d.deadline.IsZero() {
		wait = time.Until(d.deadline)
		hasWait = true
		if wait <= 0 {
			d.mu.Unlock()
			d.abortOwnedOnInterrupt()
			return 0, &IdleTimeoutError{Op: "read", Idle: idle}
		}
	}
	if idle > 0 && (!hasWait || idle < wait) {
		wait = idle
		hasWait = true
	}

	if !hasWait && (ctx == nil || IsImmediateReader(d.r)) && !d.inFlight && !d.started {
		r := d.r
		d.mu.Unlock()
		return r.Read(p)
	}

	if d.wakeCh == nil {
		d.wakeCh = make(chan struct{})
	}
	wake := d.wakeCh
	if !d.inFlight {
		if d.stopped && d.started {
			d.mu.Unlock()
			return 0, io.ErrClosedPipe
		}
		d.ensureWorkerLocked()
		d.inFlight = true
		d.reqCh <- len(p)
	}
	resCh := d.resCh

	var (
		timer  *time.Timer
		timerC <-chan time.Time
	)
	if hasWait {
		if d.timer == nil {
			timer = time.NewTimer(wait)
		} else {
			timer = d.timer
			d.timer = nil
			timer.Reset(wait)
		}
		timerC = timer.C
	}
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	d.mu.Unlock()

	if timer != nil {
		defer func() {
			timer.Stop()
			d.mu.Lock()
			if d.timer == nil {
				d.timer = timer
			}
			d.mu.Unlock()
		}()
	}

	select {
	case res := <-resCh:
		d.mu.Lock()
		if len(d.pending) == 0 && !d.hasPendE && len(res.data) <= len(p) {
			d.inFlight = false
			n := copy(p, res.data)
			retErr := res.err
			if !d.persistent || res.err != nil {
				if !d.stopped && d.reqCh != nil {
					d.stopped = true
					close(d.reqCh)
				}
				d.started = false
			}
			d.mu.Unlock()
			return n, retErr
		}
		d.consumePumpResLocked(res)
		n := copy(p, d.pending)
		d.pending = d.pending[n:]
		var retErr error
		if len(d.pending) == 0 && d.hasPendE {
			retErr = d.pendErr
			d.pendErr = nil
			d.hasPendE = false
		}
		d.mu.Unlock()
		return n, retErr

	case <-ctxDone:
		cErr := ctx.Err()
		d.abortOwnedOnInterrupt()
		return 0, cErr

	case <-timerC:
		d.abortOwnedOnInterrupt()
		return 0, &IdleTimeoutError{Op: "read", Idle: idle}

	case <-wake:
		d.abortOwnedOnInterrupt()
		return 0, &IdleTimeoutError{Op: "read", Idle: idle}
	}
}

func (d *DeadlineReader) abortOwnedOnInterrupt() {
	if hadOwned, _ := d.closeOwned(); hadOwned {
		d.JoinInFlight()
	}
}

// Stop signals the worker goroutine to stop after its current read (if any) and
// joins it immediately when idle, without closing any borrowed reader.
func (d *DeadlineReader) Stop() {
	if d == nil {
		return
	}
	d.mu.Lock()
	if !d.started {
		d.mu.Unlock()
		return
	}
	if d.inFlight {
		select {
		case res := <-d.resCh:
			d.consumePumpResLocked(res)
		default:
		}
	}
	if !d.stopped && d.reqCh != nil {
		d.stopped = true
		close(d.reqCh)
	}
	inFlight := d.inFlight
	done := d.workerDone
	if !inFlight {
		d.started = false
	}
	d.mu.Unlock()
	if !inFlight && done != nil {
		<-done
	}
}

// JoinInFlight waits for any active worker goroutine to finish, buffers its
// completed read result if one arrived, and joins the worker goroutine without
// deadlocking under concurrent callers.
func (d *DeadlineReader) JoinInFlight() {
	if d == nil {
		return
	}
	d.mu.Lock()
	if !d.stopped && d.reqCh != nil {
		d.stopped = true
		close(d.reqCh)
	}
	done := d.workerDone
	d.mu.Unlock()
	if done != nil {
		<-done
	}
	d.mu.Lock()
	if d.inFlight && d.resCh != nil {
		select {
		case res := <-d.resCh:
			d.consumePumpResLocked(res)
		default:
			d.inFlight = false
		}
	}
	d.started = false
	d.mu.Unlock()
}

// Close stops any active pump worker and closes [ReaderOptions.OwnedCloser]
// once if configured. Borrowed readers are never closed.
func (d *DeadlineReader) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	if hadOwned, cErr := d.closeOwned(); hadOwned {
		d.JoinInFlight()
		return cErr
	}
	d.Stop()
	return nil
}

// AbortAndWait stops the worker, closing abort (or [ReaderOptions.OwnedCloser])
// when an in-flight read is blocked so the worker goroutine exits cleanly.
func (d *DeadlineReader) AbortAndWait(abort io.Closer) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.closed = true
	if d.inFlight {
		select {
		case res := <-d.resCh:
			d.consumePumpResLocked(res)
		default:
		}
	}
	inFlight := d.inFlight
	d.mu.Unlock()
	if !inFlight {
		_, _ = d.closeOwned()
		d.Stop()
		return
	}
	if abort != nil {
		if d.ownedCloser != nil && sameCloser(d.ownedCloser, abort) {
			_, _ = d.closeOwned()
		} else {
			_ = abort.Close()
			_, _ = d.closeOwned()
		}
		d.JoinInFlight()
		return
	}
	if hadOwned, _ := d.closeOwned(); hadOwned {
		d.JoinInFlight()
		return
	}
	d.Stop()
}

// ContextReader wraps an [io.Reader] with a bound [context.Context] and
// per-Read idle timeout, implementing [io.ReadCloser].
type ContextReader struct {
	ctx         context.Context
	idle        time.Duration
	r           io.Reader
	dl          *DeadlineReader
	mu          sync.Mutex
	ownedCloser io.Closer
	closed      bool
	sticky      error
}

// NewContextReader wraps r with ctx and idle timeout. Borrowed readers are
// never closed unless opts.OwnedCloser is explicitly supplied.
func NewContextReader(ctx context.Context, r io.Reader, idle time.Duration, opts ReaderOptions) *ContextReader {
	if ctx == nil {
		panic("iobound: nil context.Context in NewContextReader is misuse")
	}
	opts.Persistent = true
	var (
		dl          *DeadlineReader
		ownedCloser io.Closer
	)
	if r != nil && !IsImmediateReader(r) {
		if _, hasNative := r.(ReadDeadlineSetter); !hasNative {
			dl = NewDeadlineReader(r, opts)
		} else {
			ownedCloser = opts.OwnedCloser
		}
	} else {
		ownedCloser = opts.OwnedCloser
	}
	return &ContextReader{
		ctx:         ctx,
		idle:        idle,
		r:           r,
		dl:          dl,
		ownedCloser: ownedCloser,
	}
}

// Read reads from the wrapped reader, enforcing ctx cancellation and idle
// timeout on each call.
func (c *ContextReader) Read(p []byte) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if c.sticky != nil {
		err := c.sticky
		c.mu.Unlock()
		return 0, err
	}
	dl := c.dl
	c.mu.Unlock()

	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	if c.r == nil {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}
	if IsImmediateReader(c.r) {
		return c.r.Read(p)
	}
	if rds, ok := c.r.(ReadDeadlineSetter); ok && dl == nil {
		var dlTime time.Time
		if c.idle > 0 {
			dlTime = time.Now().Add(c.idle)
		}
		if setErr := rds.SetReadDeadline(dlTime); setErr == nil {
			stopCancel := context.AfterFunc(c.ctx, func() {
				_ = rds.SetReadDeadline(time.Now())
			})
			n, err := c.r.Read(p)
			stopCancel()
			_ = rds.SetReadDeadline(time.Time{})
			if err != nil {
				if cErr := c.ctx.Err(); cErr != nil {
					c.latchInterruptErr(cErr)
					return n, cErr
				}
				var te interface{ Timeout() bool }
				if c.idle > 0 && errors.As(err, &te) && te.Timeout() {
					tErr := &IdleTimeoutError{Op: "read", Idle: c.idle}
					c.latchInterruptErr(tErr)
					return n, tErr
				}
			}
			return n, err
		}
	}
	if dl == nil {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return 0, io.ErrClosedPipe
		}
		if c.dl == nil {
			c.dl = NewDeadlineReader(c.r, ReaderOptions{
				Persistent:  true,
				OwnedCloser: c.ownedCloser,
			})
			c.ownedCloser = nil
		}
		dl = c.dl
		c.mu.Unlock()
	}
	n, err := dl.ReadContext(c.ctx, c.idle, p)
	c.latchInterruptErr(err)
	return n, err
}

func (c *ContextReader) latchInterruptErr(err error) {
	if err == nil {
		return
	}
	if errors.Is(err, ErrIdleTimeout) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		c.mu.Lock()
		if c.sticky == nil {
			c.sticky = err
		}
		dl := c.dl
		c.mu.Unlock()
		if dl != nil {
			dl.Stop()
		}
	}
}

// Close stops any background pump worker and closes [ReaderOptions.OwnedCloser]
// if one was explicitly configured. Borrowed readers are never closed.
func (c *ContextReader) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	dl := c.dl
	owned := c.ownedCloser
	c.ownedCloser = nil
	c.mu.Unlock()
	if dl != nil {
		return dl.Close()
	}
	if owned != nil {
		return owned.Close()
	}
	return nil
}
