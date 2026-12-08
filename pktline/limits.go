package pktline

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
)

// Limits holds optional explicit finite caller-supplied wire bounds for packet
// counts per phase, total bytes per operation, and idle wait duration.
//
// Each bound is enforced when its [opt.Val] is set. When set, a zero count or
// byte bound permits none, and a zero idle duration permits no waiting.
type Limits struct {
	MaxPhasePackets opt.Val[int64]
	MaxTotalBytes   opt.Val[int64]
	IdleTimeout     opt.Val[time.Duration]
}

// DefaultLimits returns [Limits] with all optional bounds unset.
func DefaultLimits() Limits {
	return Limits{}
}

// ValidateLimits rejects negative wire limit fields and invalid directions with
// a [*ProtocolError].
func ValidateLimits(lim Limits, dir Direction, service, phase string) error {
	if !dir.Valid() {
		return &ProtocolError{
			Service:   service,
			Phase:     phase,
			Direction: dir,
			Field:     "Direction",
			Reason:    "invalid direction",
		}
	}
	if v, ok := lim.MaxPhasePackets.Get(); ok && v < 0 {
		return &ProtocolError{
			Service:   service,
			Phase:     phase,
			Direction: dir,
			Field:     "MaxPhasePackets",
			Limit:     LimitPhasePackets,
			Bound:     v,
			Reason:    "negative MaxPhasePackets limit",
		}
	}
	if v, ok := lim.MaxTotalBytes.Get(); ok && v < 0 {
		return &ProtocolError{
			Service:   service,
			Phase:     phase,
			Direction: dir,
			Field:     "MaxTotalBytes",
			Limit:     LimitTotalBytes,
			Bound:     v,
			Reason:    "negative MaxTotalBytes limit",
		}
	}
	if v, ok := lim.IdleTimeout.Get(); ok && v < 0 {
		return &ProtocolError{
			Service:   service,
			Phase:     phase,
			Direction: dir,
			Field:     "IdleTimeout",
			Limit:     LimitIdle,
			IdleBound: v,
			Reason:    "negative IdleTimeout limit",
		}
	}
	return nil
}

// ReadDeadlineSetter is the optional stream capability used by [Reader] to
// enforce idle read timeouts.
type ReadDeadlineSetter interface {
	SetReadDeadline(t time.Time) error
}

// WriteDeadlineSetter is the optional stream capability used by [Writer] to
// enforce idle write timeouts.
type WriteDeadlineSetter interface {
	SetWriteDeadline(t time.Time) error
}

// NonBlockingStream may be implemented by an in-memory or non-blocking
// [io.Reader] or [io.Writer] to report that transfers complete immediately in
// memory without requiring [ReadDeadlineSetter] or [WriteDeadlineSetter]
// deadlines when [Limits.IdleTimeout] is set.
type NonBlockingStream interface {
	IsNonBlocking() bool
}

type pipeDeadlineError struct{}

func (pipeDeadlineError) Error() string   { return "pktline: pipe deadline exceeded" }
func (pipeDeadlineError) Timeout() bool   { return true }
func (pipeDeadlineError) Temporary() bool { return true }

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var te interface{ Timeout() bool }
	return errors.As(err, &te) && te.Timeout()
}

type pipeReadReq struct {
	dst  []byte
	n    int
	done bool
}

type pipeWriteReq struct {
	src []byte
	n   int
}

type simplexPipe struct {
	mu             sync.Mutex
	notify         chan struct{}
	waitingReaders []*pipeReadReq
	waitingWriters []*pipeWriteReq
	readerClosed   bool
	writerClosed   bool
	readDeadline   time.Time
	writeDeadline  time.Time
}

func newSimplexPipe() *simplexPipe {
	return &simplexPipe{}
}

func (p *simplexPipe) notifyChanLocked() <-chan struct{} {
	if p.notify == nil {
		p.notify = make(chan struct{})
	}
	return p.notify
}

func (p *simplexPipe) broadcastLocked() {
	if p.notify != nil {
		close(p.notify)
		p.notify = nil
	}
}

func (p *simplexPipe) setReadDeadline(t time.Time) error {
	p.mu.Lock()
	p.readDeadline = t
	p.broadcastLocked()
	p.mu.Unlock()
	return nil
}

func (p *simplexPipe) setWriteDeadline(t time.Time) error {
	p.mu.Lock()
	p.writeDeadline = t
	p.broadcastLocked()
	p.mu.Unlock()
	return nil
}

func (p *simplexPipe) closeReader() {
	p.mu.Lock()
	if !p.readerClosed {
		p.readerClosed = true
		p.broadcastLocked()
	}
	p.mu.Unlock()
}

func (p *simplexPipe) closeWriter() {
	p.mu.Lock()
	if !p.writerClosed {
		p.writerClosed = true
		p.broadcastLocked()
	}
	p.mu.Unlock()
}

func earliestDeadline(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	}
	if b.IsZero() || a.Before(b) {
		return a
	}
	return b
}

func (p *simplexPipe) read(ctx context.Context, dst []byte, useIdle bool, idle time.Duration) (int, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}

	p.mu.Lock()
	if p.readerClosed {
		p.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if !p.readDeadline.IsZero() && !time.Now().Before(p.readDeadline) {
		p.mu.Unlock()
		return 0, pipeDeadlineError{}
	}
	if p.writerClosed {
		p.mu.Unlock()
		return 0, io.EOF
	}

	if len(p.waitingWriters) > 0 {
		if len(dst) == 0 {
			p.mu.Unlock()
			return 0, nil
		}
		wreq := p.waitingWriters[0]
		n := copy(dst, wreq.src)
		wreq.src = wreq.src[n:]
		wreq.n += n
		if len(wreq.src) == 0 {
			p.waitingWriters = slices.Delete(p.waitingWriters, 0, 1)
		}
		p.broadcastLocked()
		p.mu.Unlock()
		return n, nil
	}

	if len(dst) == 0 {
		p.mu.Unlock()
		return 0, nil
	}
	if useIdle && idle <= 0 {
		p.mu.Unlock()
		return 0, pipeDeadlineError{}
	}

	var idleDeadline time.Time
	if useIdle {
		idleDeadline = time.Now().Add(idle)
	}

	rreq := &pipeReadReq{dst: dst}
	p.waitingReaders = append(p.waitingReaders, rreq)
	removeReq := func() {
		if idx := slices.Index(p.waitingReaders, rreq); idx >= 0 {
			p.waitingReaders = slices.Delete(p.waitingReaders, idx, idx+1)
		}
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	for {
		if rreq.done {
			n := rreq.n
			p.mu.Unlock()
			return n, nil
		}
		if p.readerClosed {
			removeReq()
			p.mu.Unlock()
			return 0, io.ErrClosedPipe
		}
		if p.writerClosed {
			removeReq()
			p.mu.Unlock()
			return 0, io.EOF
		}

		dl := p.readDeadline
		if useIdle {
			dl = earliestDeadline(dl, idleDeadline)
		}
		var timer *time.Timer
		var timerC <-chan time.Time
		if !dl.IsZero() {
			wait := time.Until(dl)
			if wait <= 0 {
				removeReq()
				p.mu.Unlock()
				return 0, pipeDeadlineError{}
			}
			timer = time.NewTimer(wait)
			timerC = timer.C
		}

		ch := p.notifyChanLocked()
		p.mu.Unlock()

		select {
		case <-ch:
		case <-ctxDone:
		case <-timerC:
		}
		if timer != nil {
			timer.Stop()
		}

		p.mu.Lock()
		if rreq.done {
			n := rreq.n
			p.mu.Unlock()
			return n, nil
		}
		if ctx != nil && ctx.Err() != nil {
			err := ctx.Err()
			removeReq()
			p.mu.Unlock()
			return 0, err
		}
	}
}

func (p *simplexPipe) write(ctx context.Context, src []byte, useIdle bool, idle time.Duration) (int, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}

	p.mu.Lock()
	if p.writerClosed || p.readerClosed {
		p.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if !p.writeDeadline.IsZero() && !time.Now().Before(p.writeDeadline) {
		p.mu.Unlock()
		return 0, pipeDeadlineError{}
	}

	written := 0
	for len(src) > 0 && len(p.waitingWriters) == 0 && len(p.waitingReaders) > 0 {
		rreq := p.waitingReaders[0]
		p.waitingReaders = slices.Delete(p.waitingReaders, 0, 1)
		n := copy(rreq.dst, src)
		rreq.n = n
		rreq.done = true
		src = src[n:]
		written += n
	}
	if written > 0 {
		p.broadcastLocked()
	}
	if len(src) == 0 {
		p.mu.Unlock()
		return written, nil
	}
	if useIdle && idle <= 0 {
		p.mu.Unlock()
		return written, pipeDeadlineError{}
	}

	wreq := &pipeWriteReq{src: src}
	p.waitingWriters = append(p.waitingWriters, wreq)
	removeReq := func() {
		if idx := slices.Index(p.waitingWriters, wreq); idx >= 0 {
			p.waitingWriters = slices.Delete(p.waitingWriters, idx, idx+1)
		}
	}

	progressAt := 0
	var idleDeadline time.Time
	if useIdle {
		idleDeadline = time.Now().Add(idle)
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	for {
		if len(wreq.src) == 0 {
			total := written + wreq.n
			p.mu.Unlock()
			return total, nil
		}
		if wreq.n > progressAt {
			progressAt = wreq.n
			if useIdle {
				idleDeadline = time.Now().Add(idle)
			}
		}
		if p.writerClosed || p.readerClosed {
			total := written + wreq.n
			removeReq()
			p.mu.Unlock()
			return total, io.ErrClosedPipe
		}

		dl := p.writeDeadline
		if useIdle {
			dl = earliestDeadline(dl, idleDeadline)
		}
		var timer *time.Timer
		var timerC <-chan time.Time
		if !dl.IsZero() {
			wait := time.Until(dl)
			if wait <= 0 {
				total := written + wreq.n
				removeReq()
				p.mu.Unlock()
				return total, pipeDeadlineError{}
			}
			timer = time.NewTimer(wait)
			timerC = timer.C
		}

		ch := p.notifyChanLocked()
		p.mu.Unlock()

		select {
		case <-ch:
		case <-ctxDone:
		case <-timerC:
		}
		if timer != nil {
			timer.Stop()
		}

		p.mu.Lock()
		if len(wreq.src) == 0 {
			total := written + wreq.n
			p.mu.Unlock()
			return total, nil
		}
		if ctx != nil && ctx.Err() != nil {
			err := ctx.Err()
			total := written + wreq.n
			removeReq()
			p.mu.Unlock()
			return total, err
		}
	}
}

// MemoryPipe is one endpoint of an in-memory, synchronous, deadline-capable
// full-duplex byte stream pair without OS files or sockets.
type MemoryPipe struct {
	rd *simplexPipe
	wr *simplexPipe
}

// NewMemoryPipe constructs two connected full-duplex [MemoryPipe] endpoints.
// Bytes written to one endpoint are read from the other; closing one endpoint
// causes subsequent reads on its peer to observe [io.EOF] and subsequent writes
// on either endpoint to fail with [io.ErrClosedPipe].
func NewMemoryPipe() (*MemoryPipe, *MemoryPipe) {
	aToB := newSimplexPipe()
	bToA := newSimplexPipe()
	return &MemoryPipe{rd: bToA, wr: aToB}, &MemoryPipe{rd: aToB, wr: bToA}
}

// Read reads bytes written by the peer endpoint.
func (m *MemoryPipe) Read(p []byte) (int, error) {
	if m == nil || m.rd == nil {
		return 0, io.ErrClosedPipe
	}
	return m.rd.read(nil, p, false, 0)
}

// Write writes bytes to be consumed by the peer endpoint.
func (m *MemoryPipe) Write(p []byte) (int, error) {
	if m == nil || m.wr == nil {
		return 0, io.ErrClosedPipe
	}
	return m.wr.write(nil, p, false, 0)
}

// Close closes both directions of this endpoint, waking any blocked Read or
// Write calls on either endpoint.
func (m *MemoryPipe) Close() error {
	if m == nil {
		return nil
	}
	if m.rd != nil {
		m.rd.closeReader()
	}
	if m.wr != nil {
		m.wr.closeWriter()
	}
	return nil
}

// SetReadDeadline sets the deadline for pending and future Read calls on m. A
// zero [time.Time] clears the deadline.
func (m *MemoryPipe) SetReadDeadline(t time.Time) error {
	if m == nil || m.rd == nil {
		return io.ErrClosedPipe
	}
	return m.rd.setReadDeadline(t)
}

// SetWriteDeadline sets the deadline for pending and future Write calls on m. A
// zero [time.Time] clears the deadline.
func (m *MemoryPipe) SetWriteDeadline(t time.Time) error {
	if m == nil || m.wr == nil {
		return io.ErrClosedPipe
	}
	return m.wr.setWriteDeadline(t)
}

func (m *MemoryPipe) readContext(ctx context.Context, p []byte, enforceIdle bool, idle time.Duration) (int, error) {
	if m == nil || m.rd == nil {
		return 0, io.ErrClosedPipe
	}
	return m.rd.read(ctx, p, enforceIdle, idle)
}

func (m *MemoryPipe) writeContext(ctx context.Context, p []byte, enforceIdle bool, idle time.Duration) (int, error) {
	if m == nil || m.wr == nil {
		return 0, io.ErrClosedPipe
	}
	return m.wr.write(ctx, p, enforceIdle, idle)
}
