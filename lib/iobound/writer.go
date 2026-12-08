package iobound

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

// WriteDeadlineSetter is implemented by writers (such as network connections
// and [*DeadlineWriter]) that natively bound blocking Write calls by wall-clock
// time.
type WriteDeadlineSetter interface {
	SetWriteDeadline(t time.Time) error
}

// IsImmediateWriter reports whether w is a pure in-memory writer whose Write
// never blocks on external I/O.
func IsImmediateWriter(w io.Writer) bool {
	switch w.(type) {
	case *bytes.Buffer:
		return true
	default:
		return false
	}
}

// WriterOptions configures a [*DeadlineWriter] or [*ContextWriter] using plain
// value fields.
type WriterOptions struct {
	// Persistent keeps the background pump goroutine reusable across multiple
	// Write calls until Stop, Close, or a terminal Write error.
	Persistent bool
	// OwnedCloser, when non-nil, is closed on timeout/cancellation abort or
	// Close to unblock an in-flight Write and join the worker goroutine. When
	// nil, caller-borrowed writers are never closed automatically.
	OwnedCloser io.Closer
}

// DefaultWriterOptions returns zero-value [WriterOptions] (`Persistent: false`,
// `OwnedCloser: nil`).
func DefaultWriterOptions() WriterOptions { return WriterOptions{} }

type writePumpResult struct {
	n   int
	err error
}

// DeadlineWriter adapts a blocking [io.Writer] to [WriteDeadlineSetter] and
// context-aware idle-bounded writes without retaining caller slices or closing
// borrowed streams unless [WriterOptions.OwnedCloser] or an explicit abort
// closer is supplied.
type DeadlineWriter struct {
	w           io.Writer
	ownedCloser io.Closer
	persistent  bool

	mu            sync.Mutex
	deadline      time.Time
	wakeCh        chan struct{}
	timer         *time.Timer
	stickyErr     error
	started       bool
	stopped       bool
	closed        bool
	inFlight      bool
	reqCh         chan []byte
	resCh         chan writePumpResult
	workerDone    chan struct{}
	closeOnce     sync.Once
	closeOwnedErr error
}

// NewDeadlineWriter constructs a [*DeadlineWriter] over w with opts.
func NewDeadlineWriter(w io.Writer, opts WriterOptions) *DeadlineWriter {
	return &DeadlineWriter{
		w:           w,
		ownedCloser: opts.OwnedCloser,
		persistent:  opts.Persistent,
	}
}

// SetWriteDeadline sets the deadline for active and future
// [DeadlineWriter.Write] calls. A zero [time.Time] clears the deadline.
func (d *DeadlineWriter) SetWriteDeadline(t time.Time) error {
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

func (d *DeadlineWriter) closeOwned() (bool, error) {
	if d.ownedCloser == nil {
		return false, nil
	}
	d.closeOnce.Do(func() {
		d.closeOwnedErr = d.ownedCloser.Close()
	})
	return true, d.closeOwnedErr
}

func (d *DeadlineWriter) ensureWorkerLocked() {
	if d.started {
		return
	}
	d.started = true
	d.stopped = false
	reqCh := make(chan []byte, 1)
	resCh := make(chan writePumpResult, 1)
	done := make(chan struct{})
	d.reqCh = reqCh
	d.resCh = resCh
	d.workerDone = done
	persistent := d.persistent
	w := d.w
	go func() {
		defer close(done)
		for chunk := range reqCh {
			n, err := w.Write(chunk)
			resCh <- writePumpResult{n: n, err: err}
			if !persistent || err != nil {
				return
			}
		}
	}()
}

func (d *DeadlineWriter) consumePumpResLocked(res writePumpResult) {
	d.inFlight = false
	if !d.persistent || res.err != nil {
		if !d.stopped && d.reqCh != nil {
			d.stopped = true
			close(d.reqCh)
		}
		d.started = false
	}
}

// Write writes len(p) bytes to the underlying writer, honoring any active
// deadline configured via [DeadlineWriter.SetWriteDeadline].
func (d *DeadlineWriter) Write(p []byte) (int, error) {
	return d.writeInternal(nil, 0, p)
}

// WriteContext writes len(p) bytes under ctx with an optional per-call idle
// timeout (when idle > 0), returning ctx.Err() on context cancellation or
// [*IdleTimeoutError] on deadline/idle expiration.
func (d *DeadlineWriter) WriteContext(ctx context.Context, idle time.Duration, p []byte) (int, error) {
	if ctx == nil {
		panic("iobound: nil context.Context in DeadlineWriter.WriteContext is misuse")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return d.writeInternal(ctx, idle, p)
}

func (d *DeadlineWriter) writeInternal(ctx context.Context, idle time.Duration, p []byte) (int, error) {
	if d == nil || d.w == nil {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if d.stickyErr != nil {
		err := d.stickyErr
		d.mu.Unlock()
		return 0, err
	}
	if d.inFlight {
		select {
		case res := <-d.resCh:
			d.consumePumpResLocked(res)
			if res.err != nil {
				d.stickyErr = res.err
				d.mu.Unlock()
				return 0, res.err
			}
		default:
			d.mu.Unlock()
			return 0, &IdleTimeoutError{Op: "write", Idle: idle}
		}
	}

	var (
		hasWait bool
		wait    time.Duration
	)
	if !d.deadline.IsZero() {
		wait = time.Until(d.deadline)
		hasWait = true
		if wait <= 0 {
			tErr := &IdleTimeoutError{Op: "write", Idle: idle}
			d.mu.Unlock()
			d.abortOwnedOnInterrupt(tErr)
			return 0, tErr
		}
	}
	if idle > 0 && (!hasWait || idle < wait) {
		wait = idle
		hasWait = true
	}

	if !hasWait && ctx == nil && !d.started {
		w := d.w
		d.mu.Unlock()
		return w.Write(p)
	}

	if d.wakeCh == nil {
		d.wakeCh = make(chan struct{})
	}
	wake := d.wakeCh
	d.ensureWorkerLocked()
	chunk := bytes.Clone(p)
	d.inFlight = true
	d.reqCh <- chunk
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
		d.consumePumpResLocked(res)
		d.mu.Unlock()
		return res.n, res.err

	case <-ctxDone:
		cErr := ctx.Err()
		d.abortOwnedOnInterrupt(cErr)
		return 0, cErr

	case <-timerC:
		tErr := &IdleTimeoutError{Op: "write", Idle: idle}
		d.abortOwnedOnInterrupt(tErr)
		return 0, tErr

	case <-wake:
		tErr := &IdleTimeoutError{Op: "write", Idle: idle}
		d.abortOwnedOnInterrupt(tErr)
		return 0, tErr
	}
}

func (d *DeadlineWriter) abortOwnedOnInterrupt(err error) {
	d.mu.Lock()
	if d.stickyErr == nil {
		d.stickyErr = err
	}
	d.mu.Unlock()
	if hadOwned, _ := d.closeOwned(); hadOwned {
		d.JoinInFlight()
	} else {
		d.Stop()
	}
}

// Stop signals the worker goroutine to stop after its current write (if any)
// and joins it immediately when idle, without closing any borrowed writer.
func (d *DeadlineWriter) Stop() {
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

// JoinInFlight waits for any active worker goroutine to finish and joins the
// worker goroutine without deadlocking under concurrent callers.
func (d *DeadlineWriter) JoinInFlight() {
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
			if res.err != nil && d.stickyErr == nil {
				d.stickyErr = res.err
			}
		default:
			d.inFlight = false
		}
	}
	d.started = false
	d.mu.Unlock()
}

// Close stops any active pump worker and closes [WriterOptions.OwnedCloser]
// once if configured. Borrowed writers are never closed.
func (d *DeadlineWriter) Close() error {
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

// AbortAndWait stops the worker, closing abort (or [WriterOptions.OwnedCloser])
// when an in-flight write is blocked so the worker goroutine exits cleanly.
func (d *DeadlineWriter) AbortAndWait(abort io.Closer) {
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

// ContextWriter wraps an [io.Writer] with a bound [context.Context] and
// per-Write idle timeout, implementing [io.WriteCloser].
type ContextWriter struct {
	ctx         context.Context
	idle        time.Duration
	w           io.Writer
	dl          *DeadlineWriter
	mu          sync.Mutex
	ownedCloser io.Closer
	closed      bool
	sticky      error
}

// NewContextWriter wraps w with ctx and idle timeout. Borrowed writers are
// never closed unless opts.OwnedCloser is explicitly supplied.
func NewContextWriter(ctx context.Context, w io.Writer, idle time.Duration, opts WriterOptions) *ContextWriter {
	if ctx == nil {
		panic("iobound: nil context.Context in NewContextWriter is misuse")
	}
	opts.Persistent = true
	var (
		dl          *DeadlineWriter
		ownedCloser io.Closer
	)
	if w != nil && !IsImmediateWriter(w) {
		if _, hasNative := w.(WriteDeadlineSetter); !hasNative {
			dl = NewDeadlineWriter(w, opts)
		} else {
			ownedCloser = opts.OwnedCloser
		}
	} else {
		ownedCloser = opts.OwnedCloser
	}
	return &ContextWriter{
		ctx:         ctx,
		idle:        idle,
		w:           w,
		dl:          dl,
		ownedCloser: ownedCloser,
	}
}

// Write writes to the wrapped writer, enforcing ctx cancellation and idle
// timeout on each call.
func (c *ContextWriter) Write(p []byte) (int, error) {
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
	if c.w == nil {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}
	if IsImmediateWriter(c.w) {
		return c.w.Write(p)
	}
	if wds, ok := c.w.(WriteDeadlineSetter); ok && dl == nil {
		var dlTime time.Time
		if c.idle > 0 {
			dlTime = time.Now().Add(c.idle)
		}
		if setErr := wds.SetWriteDeadline(dlTime); setErr == nil {
			stopCancel := context.AfterFunc(c.ctx, func() {
				_ = wds.SetWriteDeadline(time.Now())
			})
			n, err := c.w.Write(p)
			stopCancel()
			_ = wds.SetWriteDeadline(time.Time{})
			if err != nil {
				if cErr := c.ctx.Err(); cErr != nil {
					c.latchInterruptErr(cErr)
					return n, cErr
				}
				var te interface{ Timeout() bool }
				if c.idle > 0 && errors.As(err, &te) && te.Timeout() {
					tErr := &IdleTimeoutError{Op: "write", Idle: c.idle}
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
			c.dl = NewDeadlineWriter(c.w, WriterOptions{
				Persistent:  true,
				OwnedCloser: c.ownedCloser,
			})
			c.ownedCloser = nil
		}
		dl = c.dl
		c.mu.Unlock()
	}
	n, err := dl.WriteContext(c.ctx, c.idle, p)
	c.latchInterruptErr(err)
	return n, err
}

func (c *ContextWriter) latchInterruptErr(err error) {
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

// Close stops any background pump worker and closes [WriterOptions.OwnedCloser]
// if one was explicitly configured. Borrowed writers are never closed.
func (c *ContextWriter) Close() error {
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
