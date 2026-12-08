package filter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"sync"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
)

// DriverRequest carries the per-invocation context passed to a [DriverStream].
// A non-nil RecordedContent (including an empty slice) indicates that
// previously recorded content is available.
type DriverRequest struct {
	Path            string
	Direction       worktree.FilterDirection
	ComparisonOnly  bool
	Renormalize     bool
	RecordedContent []byte
	CheckoutRef     reference.Name
	CheckoutTreeish object.ID
	CheckoutBlob    object.ID
}

// DriverStream transforms a content stream for one filter driver direction.
//
// Returning handled == false with err == nil indicates that the driver lacks
// the requested direction (for example when a long-running filter process did
// not negotiate that capability).
type DriverStream interface {
	ApplyDriver(ctx context.Context, req DriverRequest, src io.Reader) (rc io.ReadCloser, handled bool, err error)
}

// DriverStreamFunc adapts an ordinary function to [DriverStream].
type DriverStreamFunc func(ctx context.Context, req DriverRequest, src io.Reader) (io.ReadCloser, bool, error)

// ApplyDriver invokes f(ctx, req, src), or returns (nil, false, nil) when f is nil.
func (f DriverStreamFunc) ApplyDriver(ctx context.Context, req DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
	if ctx == nil {
		panic("rules/filter: nil context.Context in DriverStreamFunc.ApplyDriver is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return f(ctx, req, src)
}

// Driver pairs optional inbound Clean and outbound Smudge stream
// transformations with a Required flag.
type Driver struct {
	Required bool
	Clean    DriverStream
	Smudge   DriverStream
}

func (d Driver) streamFor(dir worktree.FilterDirection) DriverStream {
	var s DriverStream
	switch dir {
	case worktree.FilterClean:
		s = d.Clean
	case worktree.FilterSmudge:
		s = d.Smudge
	}
	if fn, ok := s.(DriverStreamFunc); ok && fn == nil {
		return nil
	}
	return s
}

// DriverRegistry resolves named filter drivers selected by the `filter`
// attribute.
type DriverRegistry interface {
	LookupDriver(name string) (Driver, bool)
}

// DriverRegistryFunc adapts an ordinary function to [DriverRegistry].
type DriverRegistryFunc func(name string) (Driver, bool)

// LookupDriver invokes f(name), or returns (Driver{}, false) when f is nil.
func (f DriverRegistryFunc) LookupDriver(name string) (Driver, bool) {
	if f == nil {
		return Driver{}, false
	}
	return f(name)
}

// MapDriverRegistry returns an immutable [DriverRegistry] backed by a clone of
// drivers.
func MapDriverRegistry(drivers map[string]Driver) DriverRegistry {
	cloned := maps.Clone(drivers)
	return DriverRegistryFunc(func(name string) (Driver, bool) {
		if len(cloned) == 0 {
			return Driver{}, false
		}
		drv, ok := cloned[name]
		return drv, ok
	})
}

// DriverFallbackKind classifies explicit optional-driver passthrough events
// recorded in [Result].
type DriverFallbackKind uint8

const (
	// FallbackMissingDriver indicates an unconfigured inbound driver passed bytes through.
	FallbackMissingDriver DriverFallbackKind = 1
	// FallbackFailedDriver indicates an optional failed driver passed bytes through.
	FallbackFailedDriver DriverFallbackKind = 2
)

// Valid reports whether k is a defined [DriverFallbackKind].
func (k DriverFallbackKind) Valid() bool {
	return k == FallbackMissingDriver || k == FallbackFailedDriver
}

// String returns the canonical name of k.
func (k DriverFallbackKind) String() string {
	switch k {
	case FallbackMissingDriver:
		return "missing-driver"
	case FallbackFailedDriver:
		return "failed-driver"
	default:
		return fmt.Sprintf("DriverFallbackKind(%d)", uint8(k))
	}
}

// DriverFallback records a permitted missing-driver or failed-driver
// passthrough event.
type DriverFallback struct {
	Path      string
	Direction worktree.FilterDirection
	Driver    string
	Kind      DriverFallbackKind
	Err       error
}

type programRefusalError interface {
	error
	IsProgramRefusal() bool
}

func isProgramRefusal(err error) bool {
	if err == nil {
		return false
	}
	var pr programRefusalError
	return errors.As(err, &pr) && pr != nil && pr.IsProgramRefusal()
}

func wrapDriverFailure(path string, dir worktree.FilterDirection, driverName string, err error) *FailedError {
	var existing *FailedError
	if errors.As(err, &existing) && existing != nil {
		cp := *existing
		if cp.Path == "" {
			cp.Path = path
		}
		if cp.Direction == 0 {
			cp.Direction = dir
		}
		if cp.Driver == "" {
			cp.Driver = driverName
		}
		return &cp
	}
	return &FailedError{
		Path:      path,
		Direction: dir,
		Driver:    driverName,
		Reason:    "filter driver failed",
		Cause:     err,
	}
}

type sourceErrorTracker struct {
	ctx context.Context
	src io.Reader

	mu     sync.Mutex
	srcErr error
	eof    bool
	buf    bytes.Buffer
	retain bool
}

func (t *sourceErrorTracker) Read(p []byte) (int, error) {
	if err := t.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := t.src.Read(p)
	t.mu.Lock()
	if n > 0 && t.retain {
		_, _ = t.buf.Write(p[:n])
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			t.eof = true
		} else if t.srcErr == nil {
			t.srcErr = err
		}
	}
	t.mu.Unlock()
	return n, err
}

func (t *sourceErrorTracker) firstSourceError() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.srcErr
}

func (t *sourceErrorTracker) stopRetaining() {
	t.mu.Lock()
	t.retain = false
	t.buf.Reset()
	t.mu.Unlock()
}

func (t *sourceErrorTracker) drainToEOF() error {
	if t == nil {
		return nil
	}
	var scratch [32 * 1024]byte
	for {
		t.mu.Lock()
		done := t.eof
		srcErr := t.srcErr
		t.mu.Unlock()
		if srcErr != nil {
			return srcErr
		}
		if done {
			return nil
		}
		if err := t.ctx.Err(); err != nil {
			return err
		}
		_, err := t.Read(scratch[:])
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			if sErr := t.firstSourceError(); sErr != nil {
				return sErr
			}
			return err
		}
	}
}

func (t *sourceErrorTracker) drainAll() ([]byte, error) {
	var scratch [32 * 1024]byte
	for {
		t.mu.Lock()
		done := t.eof
		srcErr := t.srcErr
		t.mu.Unlock()
		if srcErr != nil {
			return nil, srcErr
		}
		if done {
			t.mu.Lock()
			out := bytes.Clone(t.buf.Bytes())
			t.mu.Unlock()
			return out, nil
		}
		_, err := t.Read(scratch[:])
		if err != nil {
			if errors.Is(err, io.EOF) {
				t.mu.Lock()
				out := bytes.Clone(t.buf.Bytes())
				t.mu.Unlock()
				return out, nil
			}
			if sErr := t.firstSourceError(); sErr != nil {
				return nil, sErr
			}
			return nil, err
		}
	}
}

func classifyDriverErr(
	ctx context.Context,
	tracker *sourceErrorTracker,
	path string,
	dir worktree.FilterDirection,
	driverName string,
	err error,
) (error, *FailedError) {
	if sErr := tracker.firstSourceError(); sErr != nil {
		return sErr, nil
	}
	if isProgramRefusal(err) {
		return err, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ctxErr, nil
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err, nil
	}
	ffErr := wrapDriverFailure(path, dir, driverName, err)
	return ffErr, ffErr
}

// streamingDriverReader wraps a live driver io.ReadCloser when no fallback
// buffering or subsequent in-memory stage is needed, translating driver read
// and close failures while preserving source errors, cancellation, and program
// refusals.
type streamingDriverReader struct {
	ctx        context.Context
	rc         io.ReadCloser
	tracker    *sourceErrorTracker
	path       string
	dir        worktree.FilterDirection
	driverName string

	closeOnce sync.Once
	closeErr  error
}

func (r *streamingDriverReader) closeUnderlying() error {
	r.closeOnce.Do(func() {
		if r.rc != nil {
			if err := r.rc.Close(); err != nil {
				mapped, _ := classifyDriverErr(r.ctx, r.tracker, r.path, r.dir, r.driverName, err)
				r.closeErr = mapped
			}
		}
	})
	return r.closeErr
}

func (r *streamingDriverReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.rc.Read(p)
	if err != nil {
		if errors.Is(err, io.EOF) {
			cErr := r.closeUnderlying()
			if sErr := r.tracker.firstSourceError(); sErr != nil {
				return n, sErr
			}
			if cErr != nil {
				return n, cErr
			}
			return n, io.EOF
		}
		_ = r.closeUnderlying()
		mapped, _ := classifyDriverErr(r.ctx, r.tracker, r.path, r.dir, r.driverName, err)
		return n, mapped
	}
	return n, nil
}

func (r *streamingDriverReader) Close() error {
	return r.closeUnderlying()
}

// fallbackDriverReader wraps a live optional driver io.ReadCloser when
// AllowFailedDriver is enabled as the final conversion stage (including delayed
// smudge streams), discarding partial driver output and serving exact step-input
// bytes if the driver fails on Read or Close.
type fallbackDriverReader struct {
	ctx        context.Context
	rc         io.ReadCloser
	tracker    *sourceErrorTracker
	path       string
	dir        worktree.FilterDirection
	driverName string
	onFallback func(DriverFallback)

	mu        sync.Mutex
	resolved  bool
	data      []byte
	pos       int
	termErr   error
	closeOnce sync.Once
	closeErr  error
}

func (r *fallbackDriverReader) closeRC() error {
	r.closeOnce.Do(func() {
		if r.rc != nil {
			r.closeErr = r.rc.Close()
		}
	})
	return r.closeErr
}

func (r *fallbackDriverReader) resolveLocked() error {
	if r.resolved {
		return r.termErr
	}
	out, readErr := readAllWithContext(r.ctx, r.rc)
	closeErr := r.closeRC()
	r.resolved = true

	var drvErr error
	if readErr != nil {
		drvErr = readErr
	} else if closeErr != nil {
		drvErr = closeErr
	}

	if drvErr == nil {
		r.tracker.stopRetaining()
		if sErr := r.tracker.firstSourceError(); sErr != nil {
			r.termErr = sErr
			return sErr
		}
		r.data = out
		return nil
	}

	mapped, ffErr := classifyDriverErr(r.ctx, r.tracker, r.path, r.dir, r.driverName, drvErr)
	if ffErr == nil {
		r.termErr = mapped
		return mapped
	}

	origBytes, drainErr := r.tracker.drainAll()
	if drainErr != nil {
		r.termErr = drainErr
		return drainErr
	}
	if r.onFallback != nil {
		r.onFallback(DriverFallback{
			Path:      r.path,
			Direction: r.dir,
			Driver:    r.driverName,
			Kind:      FallbackFailedDriver,
			Err:       ffErr,
		})
	}
	r.data = origBytes
	return nil
}

func (r *fallbackDriverReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := r.resolveLocked(); err != nil {
		return 0, err
	}
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	if r.pos >= len(r.data) {
		return n, io.EOF
	}
	return n, nil
}

func (r *fallbackDriverReader) Close() error {
	_ = r.closeRC()
	return nil
}
