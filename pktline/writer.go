package pktline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
)

// WriterOptions configures protocol metadata, maximum packet length, and wire
// limits for a [Writer].
type WriterOptions struct {
	Service string
	Version opt.Val[int]
	Phase   string
	// MaxPacketLength bounds the maximum wire packet length (including the
	// 4-byte length header). When unset, [MaxPacketLength] (65520) is used; when
	// set to zero, no packets are permitted while zero-packet operations remain
	// valid. Explicit positive values must lie in
	// [[HeaderLength], [MaxPacketLength]].
	MaxPacketLength opt.Val[int]
	Limits          Limits
}

// DefaultWriterOptions returns [WriterOptions] with [MaxPacketLength] set to
// 65520 and [DefaultLimits].
func DefaultWriterOptions() WriterOptions {
	return WriterOptions{
		MaxPacketLength: opt.Of(MaxPacketLength),
		Limits:          DefaultLimits(),
	}
}

// Writer encodes pkt-line frames onto an [io.Writer] with upfront input and
// wire-limit validation, optional idle-timeout enforcement, phase packet
// counting, monotonic total byte accounting, and sticky terminal failure state.
type Writer struct {
	w            io.Writer
	wds          WriteDeadlineSetter
	mp           *MemoryPipe
	dlMu         sync.Mutex
	dlGen        uint64
	service      string
	version      int
	hasVersion   bool
	phase        string
	maxPktLen    int
	limits       Limits
	phasePackets int64
	totalBytes   int64
	scratch      []byte
	termErr      error
}

// NewWriter constructs a [Writer] over w using [DefaultWriterOptions].
func NewWriter(w io.Writer) *Writer {
	wr := &Writer{
		w:         w,
		maxPktLen: MaxPacketLength,
	}
	if w == nil {
		wr.termErr = &ProtocolError{
			Direction: DirectionWrite,
			Field:     "Writer",
			Reason:    "nil underlying io.Writer",
		}
		return wr
	}
	if mp, ok := w.(*MemoryPipe); ok {
		wr.mp = mp
	}
	if wds, ok := w.(WriteDeadlineSetter); ok {
		wr.wds = wds
	}
	return wr
}

// NewWriterWithOptions validates opts and constructs a [Writer] over w.
func NewWriterWithOptions(w io.Writer, opts WriterOptions) (*Writer, error) {
	ver, hasVer := opts.Version.Get()
	maxLen := MaxPacketLength
	if explicitMax, ok := opts.MaxPacketLength.Get(); ok {
		maxLen = explicitMax
		if maxLen < 0 || maxLen > MaxPacketLength || (maxLen > 0 && maxLen < HeaderLength) {
			return nil, &ProtocolError{
				Service:    opts.Service,
				Version:    ver,
				HasVersion: hasVer,
				Phase:      opts.Phase,
				Direction:  DirectionWrite,
				Field:      "MaxPacketLength",
				Limit:      LimitPacketLength,
				Bound:      MaxPacketLength,
				Observed:   int64(explicitMax),
				Reason:     fmt.Sprintf("MaxPacketLength %d outside valid range [%d, %d]", explicitMax, HeaderLength, MaxPacketLength),
			}
		}
	}
	if err := ValidateLimits(opts.Limits, DirectionWrite, opts.Service, opts.Phase); err != nil {
		var perr *ProtocolError
		if errors.As(err, &perr) && hasVer {
			perr.Version = ver
			perr.HasVersion = true
		}
		return nil, err
	}
	if w == nil {
		return nil, &ProtocolError{
			Service:    opts.Service,
			Version:    ver,
			HasVersion: hasVer,
			Phase:      opts.Phase,
			Direction:  DirectionWrite,
			Field:      "Writer",
			Reason:     "nil underlying io.Writer",
		}
	}
	wr := &Writer{
		w:          w,
		service:    opts.Service,
		version:    ver,
		hasVersion: hasVer,
		phase:      opts.Phase,
		maxPktLen:  maxLen,
		limits:     opts.Limits,
	}
	if mp, ok := w.(*MemoryPipe); ok {
		wr.mp = mp
	}
	if wds, ok := w.(WriteDeadlineSetter); ok {
		wr.wds = wds
	}
	if idleDur, ok := opts.Limits.IdleTimeout.Get(); ok && wr.mp == nil && wr.wds == nil && !isImmediateMemoryWriter(w) {
		return nil, &ProtocolError{
			Service:    opts.Service,
			Version:    ver,
			HasVersion: hasVer,
			Phase:      opts.Phase,
			Direction:  DirectionWrite,
			Field:      "IdleTimeout",
			Limit:      LimitIdle,
			IdleBound:  idleDur,
			Reason:     "underlying io.Writer does not implement WriteDeadlineSetter",
		}
	}
	return wr, nil
}

func isImmediateMemoryWriter(w io.Writer) bool {
	if nb, ok := w.(NonBlockingStream); ok && nb.IsNonBlocking() {
		return true
	}
	if reflect.ValueOf(w).Comparable() && reflect.ValueOf(io.Discard).Comparable() && w == io.Discard {
		return true
	}
	_, ok := w.(*bytes.Buffer)
	return ok
}

func (w *Writer) newProtocolError(field, reason string, cause error) *ProtocolError {
	return &ProtocolError{
		Service:    w.service,
		Version:    w.version,
		HasVersion: w.hasVersion,
		Phase:      w.phase,
		Direction:  DirectionWrite,
		Offset:     w.totalBytes,
		Field:      field,
		Reason:     reason,
		Cause:      cause,
	}
}

func (w *Writer) newLimitError(field string, kind LimitKind, bound, observed int64, reason string) *ProtocolError {
	perr := w.newProtocolError(field, reason, nil)
	perr.Limit = kind
	perr.Bound = bound
	perr.Observed = observed
	return perr
}

func (w *Writer) newIdleError() *ProtocolError {
	perr := w.newProtocolError("write", "write idle timeout exceeded", nil)
	perr.Limit = LimitIdle
	perr.IdleBound, _ = w.limits.IdleTimeout.Get()
	return perr
}

func (w *Writer) preflightFrame(wireLen int64) error {
	if wireLen > int64(w.maxPktLen) {
		perr := w.newLimitError("pkt-len", LimitPacketLength, int64(w.maxPktLen), wireLen, "packet length exceeds maximum")
		w.termErr = perr
		return perr
	}
	if maxPkts, ok := w.limits.MaxPhasePackets.Get(); ok && w.phasePackets+1 > maxPkts {
		perr := w.newLimitError("phase-packets", LimitPhasePackets, maxPkts, w.phasePackets+1, "phase packet limit exceeded")
		w.termErr = perr
		return perr
	}
	if maxTotal, ok := w.limits.MaxTotalBytes.Get(); ok && w.totalBytes+wireLen > maxTotal {
		perr := w.newLimitError("total-bytes", LimitTotalBytes, maxTotal, w.totalBytes+wireLen, "total byte limit exceeded")
		w.termErr = perr
		return perr
	}
	return nil
}

func (w *Writer) writeRawFrame(ctx context.Context, frame []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		w.termErr = err
		return 0, err
	}

	idleDur, enforceIdle := w.limits.IdleTimeout.Get()
	var n int
	var err error
	if w.mp != nil {
		n, err = w.mp.writeContext(ctx, frame, enforceIdle, idleDur)
	} else {
		var (
			stopAfter   func() bool
			pktGen      uint64
			hadDeadline bool
		)
		if w.wds != nil && (enforceIdle || ctx.Done() != nil) {
			w.dlMu.Lock()
			if cErr := ctx.Err(); cErr != nil {
				w.dlMu.Unlock()
				w.termErr = cErr
				return 0, cErr
			}
			w.dlGen++
			pktGen = w.dlGen
			var dErr error
			if enforceIdle {
				dErr = w.wds.SetWriteDeadline(time.Now().Add(idleDur))
				if dErr == nil {
					hadDeadline = true
				}
			}
			w.dlMu.Unlock()
			if dErr != nil {
				w.termErr = dErr
				return 0, dErr
			}
			if ctx.Done() != nil {
				stopAfter = context.AfterFunc(ctx, func() {
					w.dlMu.Lock()
					if w.dlGen == pktGen {
						_ = w.wds.SetWriteDeadline(time.Now())
					}
					w.dlMu.Unlock()
				})
			}
		}
		n, err = w.w.Write(frame)
		if stopAfter != nil || hadDeadline {
			if stopAfter != nil {
				stopAfter()
			}
			w.dlMu.Lock()
			w.dlGen++
			if hadDeadline || (stopAfter != nil && ctx.Err() != nil) {
				_ = w.wds.SetWriteDeadline(time.Time{})
			}
			w.dlMu.Unlock()
		}
		if err == nil && n != len(frame) {
			err = io.ErrShortWrite
		}
	}

	if n > 0 {
		w.totalBytes += int64(n)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			w.termErr = ctxErr
			return n, ctxErr
		}
		if enforceIdle && isTimeoutError(err) {
			perr := w.newIdleError()
			w.termErr = perr
			return n, perr
		}
		w.termErr = err
		return n, err
	}

	w.phasePackets++
	return n, nil
}

// WriteData writes one data pkt-line containing payload and returns the number
// of wire bytes emitted (4 + len(payload)).
func (w *Writer) WriteData(ctx context.Context, payload []byte) (int, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in WriteData is misuse")
	}
	if w.termErr != nil {
		return 0, w.termErr
	}
	wireLen := int64(HeaderLength) + int64(len(payload))
	if err := w.preflightFrame(wireLen); err != nil {
		return 0, err
	}
	hdr, err := FormatHeader(len(payload))
	if err != nil {
		w.termErr = err
		return 0, err
	}
	w.scratch = append(w.scratch[:0], hdr[:]...)
	w.scratch = append(w.scratch, payload...)
	return w.writeRawFrame(ctx, w.scratch)
}

func (w *Writer) writeBandFrame(ctx context.Context, band byte, payload []byte) (int, error) {
	if w.termErr != nil {
		return 0, w.termErr
	}
	payloadLen := 1 + len(payload)
	wireLen := int64(HeaderLength) + int64(payloadLen)
	if err := w.preflightFrame(wireLen); err != nil {
		return 0, err
	}
	hdr, err := FormatHeader(payloadLen)
	if err != nil {
		w.termErr = err
		return 0, err
	}
	w.scratch = append(w.scratch[:0], hdr[:]...)
	w.scratch = append(w.scratch, band)
	w.scratch = append(w.scratch, payload...)
	return w.writeRawFrame(ctx, w.scratch)
}

func (w *Writer) writeBandTextFrame(ctx context.Context, band byte, line string) (int, error) {
	if w.termErr != nil {
		return 0, w.termErr
	}
	payloadLen := 1 + len(line) + 1
	wireLen := int64(HeaderLength) + int64(payloadLen)
	if err := w.preflightFrame(wireLen); err != nil {
		return 0, err
	}
	hdr, err := FormatHeader(payloadLen)
	if err != nil {
		w.termErr = err
		return 0, err
	}
	w.scratch = append(w.scratch[:0], hdr[:]...)
	w.scratch = append(w.scratch, band)
	w.scratch = append(w.scratch, line...)
	w.scratch = append(w.scratch, '\n')
	return w.writeRawFrame(ctx, w.scratch)
}

// WriteText writes one text pkt-line containing line followed by a single LF
// byte and returns the number of wire bytes emitted (4 + len(line) + 1).
func (w *Writer) WriteText(ctx context.Context, line string) (int, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in WriteText is misuse")
	}
	if w.termErr != nil {
		return 0, w.termErr
	}
	wireLen := int64(HeaderLength) + int64(len(line)) + 1
	if err := w.preflightFrame(wireLen); err != nil {
		return 0, err
	}
	hdr, err := FormatHeader(len(line) + 1)
	if err != nil {
		w.termErr = err
		return 0, err
	}
	w.scratch = append(w.scratch[:0], hdr[:]...)
	w.scratch = append(w.scratch, line...)
	w.scratch = append(w.scratch, '\n')
	return w.writeRawFrame(ctx, w.scratch)
}

// WriteTextRaw writes one data pkt-line containing text verbatim without
// appending a trailing LF (such as push-option frames) and returns the number
// of wire bytes emitted (4 + len(text)).
func (w *Writer) WriteTextRaw(ctx context.Context, text string) (int, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in WriteTextRaw is misuse")
	}
	if w.termErr != nil {
		return 0, w.termErr
	}
	wireLen := int64(HeaderLength) + int64(len(text))
	if err := w.preflightFrame(wireLen); err != nil {
		return 0, err
	}
	hdr, err := FormatHeader(len(text))
	if err != nil {
		w.termErr = err
		return 0, err
	}
	w.scratch = append(w.scratch[:0], hdr[:]...)
	w.scratch = append(w.scratch, text...)
	return w.writeRawFrame(ctx, w.scratch)
}

// WriteControl writes a 4-byte control packet ([KindFlush], [KindDelim], or
// [KindResponseEnd]), rejecting [KindData] and invalid kinds ahead of
// cancellation.
func (w *Writer) WriteControl(ctx context.Context, kind Kind) error {
	if ctx == nil {
		panic("pktline: nil context.Context in WriteControl is misuse")
	}
	if w.termErr != nil {
		return w.termErr
	}
	hdr, ok := kind.ControlHeader()
	if !ok {
		perr := w.newProtocolError("control", fmt.Sprintf("invalid control packet kind %s", kind), nil)
		w.termErr = perr
		return perr
	}
	if err := w.preflightFrame(HeaderLength); err != nil {
		return err
	}
	_, err := w.writeRawFrame(ctx, hdr[:])
	return err
}

// WriteFlush writes a 0000 flush control packet.
func (w *Writer) WriteFlush(ctx context.Context) error {
	if ctx == nil {
		panic("pktline: nil context.Context in WriteFlush is misuse")
	}
	return w.WriteControl(ctx, KindFlush)
}

// WriteDelim writes a 0001 delimiter control packet.
func (w *Writer) WriteDelim(ctx context.Context) error {
	if ctx == nil {
		panic("pktline: nil context.Context in WriteDelim is misuse")
	}
	return w.WriteControl(ctx, KindDelim)
}

// WriteResponseEnd writes a 0002 response-end control packet.
func (w *Writer) WriteResponseEnd(ctx context.Context) error {
	if ctx == nil {
		panic("pktline: nil context.Context in WriteResponseEnd is misuse")
	}
	return w.WriteControl(ctx, KindResponseEnd)
}

// WriteErr writes an "ERR <msg>\n" packet.
func (w *Writer) WriteErr(ctx context.Context, msg string) error {
	if ctx == nil {
		panic("pktline: nil context.Context in WriteErr is misuse")
	}
	_, err := w.WriteText(ctx, "ERR "+msg)
	return err
}

// WriteStream reads src until [io.EOF] and emits non-empty data packets of up
// to maxPacketLength - 4 payload bytes without emitting a trailing flush,
// returning the total payload byte count read from src and framed.
func (w *Writer) WriteStream(ctx context.Context, src io.Reader) (int64, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in WriteStream is misuse")
	}
	if w.termErr != nil {
		return 0, w.termErr
	}
	if src == nil {
		perr := w.newProtocolError("src", "nil source io.Reader", nil)
		w.termErr = perr
		return 0, perr
	}
	if err := ctx.Err(); err != nil {
		w.termErr = err
		return 0, err
	}

	maxPayload := w.maxPktLen - HeaderLength
	if maxPayload <= 0 {
		var probe [1]byte
		for {
			if err := ctx.Err(); err != nil {
				w.termErr = err
				return 0, err
			}
			n, rerr := src.Read(probe[:])
			if n > 0 {
				perr := w.newLimitError("pkt-len", LimitPacketLength, int64(w.maxPktLen), int64(HeaderLength+n), "MaxPacketLength leaves zero payload capacity for non-empty stream")
				w.termErr = perr
				return 0, perr
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					return 0, nil
				}
				w.termErr = rerr
				return 0, rerr
			}
		}
	}

	buf := make([]byte, maxPayload)
	var totalPayload int64
	for {
		if err := ctx.Err(); err != nil {
			w.termErr = err
			return totalPayload, err
		}
		nr, rerr := src.Read(buf)
		if nr > 0 {
			if _, werr := w.WriteData(ctx, buf[:nr]); werr != nil {
				return totalPayload, werr
			}
			totalPayload += int64(nr)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return totalPayload, nil
			}
			w.termErr = rerr
			return totalPayload, rerr
		}
	}
}

// ResetPhase updates the current protocol phase label and resets PhasePackets
// to zero while keeping TotalBytes monotonic.
func (w *Writer) ResetPhase(phase string) {
	w.phase = phase
	w.phasePackets = 0
}

// SetMetadata updates the diagnostic service, protocol version, and phase
// labels carried onto subsequent errors.
func (w *Writer) SetMetadata(service string, version opt.Val[int], phase string) {
	w.service = service
	w.version, w.hasVersion = version.Get()
	w.phase = phase
}

// PhasePackets returns the number of packets written in the current phase.
func (w *Writer) PhasePackets() int64 {
	return w.phasePackets
}

// TotalBytes returns the total number of wire bytes written across all phases.
func (w *Writer) TotalBytes() int64 {
	return w.totalBytes
}

// Fail latches err as the writer's sticky terminal failure when non-nil and no
// earlier terminal failure is recorded.
func (w *Writer) Fail(err error) {
	if err != nil && w.termErr == nil {
		w.termErr = err
	}
}

// Err returns the writer's sticky terminal error, or nil if no failure has
// occurred.
func (w *Writer) Err() error {
	return w.termErr
}
