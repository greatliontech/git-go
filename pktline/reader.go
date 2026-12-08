package pktline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
)

// ReaderOptions configures protocol metadata, maximum packet length, and wire
// limits for a [Reader].
type ReaderOptions struct {
	Service string
	Version opt.Val[int]
	Phase   string
	// MaxPacketLength bounds the maximum wire packet length (including the
	// 4-byte length header). When unset, [MaxPacketLength] (65520) is used; when
	// set to zero, no packets are permitted while clean EOF on an empty stream
	// remains valid. Explicit positive values must lie in
	// [[HeaderLength], [MaxPacketLength]].
	MaxPacketLength opt.Val[int]
	Limits          Limits
}

// DefaultReaderOptions returns [ReaderOptions] with [MaxPacketLength] set to
// 65520 and [DefaultLimits].
func DefaultReaderOptions() ReaderOptions {
	return ReaderOptions{
		MaxPacketLength: opt.Of(MaxPacketLength),
		Limits:          DefaultLimits(),
	}
}

// Reader decodes pkt-line frames from an [io.Reader] with phase packet
// counting, monotonic total byte accounting, optional idle-timeout enforcement,
// 1-packet lookahead, and sticky terminal failure state.
type Reader struct {
	r                io.Reader
	rds              ReadDeadlineSetter
	mp               *MemoryPipe
	dlMu             sync.Mutex
	dlGen            uint64
	service          string
	version          int
	hasVersion       bool
	phase            string
	maxPktLen        int
	limits           Limits
	phasePackets     int64
	totalBytes       int64
	lastPacketOffset int64
	peeked           Packet
	peekedOffset     int64
	hasPeeked        bool
	hdr              [HeaderLength]byte
	eof              bool
	termErr          error
}

// NewReader constructs a [Reader] over r using [DefaultReaderOptions].
func NewReader(r io.Reader) *Reader {
	rd := &Reader{
		r:         r,
		maxPktLen: MaxPacketLength,
	}
	if r == nil {
		rd.termErr = &ProtocolError{
			Direction: DirectionRead,
			Field:     "Reader",
			Reason:    "nil underlying io.Reader",
		}
		return rd
	}
	if mp, ok := r.(*MemoryPipe); ok {
		rd.mp = mp
	}
	if rds, ok := r.(ReadDeadlineSetter); ok {
		rd.rds = rds
	}
	return rd
}

// NewReaderWithOptions validates opts and constructs a [Reader] over r.
func NewReaderWithOptions(r io.Reader, opts ReaderOptions) (*Reader, error) {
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
				Direction:  DirectionRead,
				Field:      "MaxPacketLength",
				Limit:      LimitPacketLength,
				Bound:      MaxPacketLength,
				Observed:   int64(explicitMax),
				Reason:     fmt.Sprintf("MaxPacketLength %d outside valid range [%d, %d]", explicitMax, HeaderLength, MaxPacketLength),
			}
		}
	}
	if err := ValidateLimits(opts.Limits, DirectionRead, opts.Service, opts.Phase); err != nil {
		var perr *ProtocolError
		if errors.As(err, &perr) && hasVer {
			perr.Version = ver
			perr.HasVersion = true
		}
		return nil, err
	}
	if r == nil {
		return nil, &ProtocolError{
			Service:    opts.Service,
			Version:    ver,
			HasVersion: hasVer,
			Phase:      opts.Phase,
			Direction:  DirectionRead,
			Field:      "Reader",
			Reason:     "nil underlying io.Reader",
		}
	}
	rd := &Reader{
		r:          r,
		service:    opts.Service,
		version:    ver,
		hasVersion: hasVer,
		phase:      opts.Phase,
		maxPktLen:  maxLen,
		limits:     opts.Limits,
	}
	if mp, ok := r.(*MemoryPipe); ok {
		rd.mp = mp
	}
	if rds, ok := r.(ReadDeadlineSetter); ok {
		rd.rds = rds
	}
	if idleDur, ok := opts.Limits.IdleTimeout.Get(); ok && rd.mp == nil && rd.rds == nil && !isImmediateMemoryReader(r) {
		return nil, &ProtocolError{
			Service:    opts.Service,
			Version:    ver,
			HasVersion: hasVer,
			Phase:      opts.Phase,
			Direction:  DirectionRead,
			Field:      "IdleTimeout",
			Limit:      LimitIdle,
			IdleBound:  idleDur,
			Reason:     "underlying io.Reader does not implement ReadDeadlineSetter",
		}
	}
	return rd, nil
}

func isImmediateMemoryReader(r io.Reader) bool {
	if nb, ok := r.(NonBlockingStream); ok && nb.IsNonBlocking() {
		return true
	}
	switch r.(type) {
	case *bytes.Reader, *bytes.Buffer, *strings.Reader:
		return true
	default:
		return false
	}
}

func (r *Reader) capPeerBytesMax(b []byte, maxWireLen int) []byte {
	if len(b) == 0 {
		return nil
	}
	maxKeep := min(r.maxPktLen, maxWireLen)
	if maxTotal, ok := r.limits.MaxTotalBytes.Get(); ok && int64(maxKeep) > maxTotal {
		maxKeep = int(max(0, maxTotal))
	}
	if maxKeep <= 0 {
		return nil
	}
	if len(b) > maxKeep {
		b = b[:maxKeep]
	}
	return slices.Clone(b)
}

func (r *Reader) capPeerBytes(b []byte) []byte {
	return r.capPeerBytesMax(b, r.maxPktLen)
}

func (r *Reader) newProtocolError(offset int64, field, reason string, cause error) *ProtocolError {
	return &ProtocolError{
		Service:    r.service,
		Version:    r.version,
		HasVersion: r.hasVersion,
		Phase:      r.phase,
		Direction:  DirectionRead,
		Offset:     offset,
		Field:      field,
		Reason:     reason,
		Cause:      cause,
	}
}

func (r *Reader) newProtocolErrorWithPeer(offset int64, field string, peer []byte, reason string, cause error) *ProtocolError {
	perr := r.newProtocolError(offset, field, reason, cause)
	perr.PeerBytes = r.capPeerBytes(peer)
	return perr
}

func (r *Reader) newLimitError(offset int64, field string, kind LimitKind, bound, observed int64, peer []byte, reason string) *ProtocolError {
	perr := r.newProtocolErrorWithPeer(offset, field, peer, reason, nil)
	perr.Limit = kind
	perr.Bound = bound
	perr.Observed = observed
	return perr
}

func (r *Reader) newIdleError(offset int64, field string, peer []byte) *ProtocolError {
	perr := r.newProtocolErrorWithPeer(offset, field, peer, "read idle timeout exceeded", nil)
	perr.Limit = LimitIdle
	perr.IdleBound, _ = r.limits.IdleTimeout.Get()
	return perr
}

func (r *Reader) readStep(ctx context.Context, dst []byte, pktGen uint64, hadDeadline *bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	idleDur, enforceIdle := r.limits.IdleTimeout.Get()
	if r.mp != nil {
		return r.mp.readContext(ctx, dst, enforceIdle, idleDur)
	}
	if r.rds != nil && enforceIdle {
		r.dlMu.Lock()
		if err := ctx.Err(); err != nil {
			r.dlMu.Unlock()
			return 0, err
		}
		var dErr error
		if r.dlGen == pktGen {
			dErr = r.rds.SetReadDeadline(time.Now().Add(idleDur))
			if dErr == nil {
				*hadDeadline = true
			}
		}
		r.dlMu.Unlock()
		if dErr != nil {
			return 0, dErr
		}
	}
	return r.r.Read(dst)
}

func (r *Reader) readExactBytes(ctx context.Context, dst []byte, allowZeroEOF bool, pktOffset int64, field string, pktGen uint64, hadDeadline *bool) (int, error) {
	enforceIdle := r.limits.IdleTimeout.IsSet()
	readTotal := 0
	for readTotal < len(dst) {
		n, err := r.readStep(ctx, dst[readTotal:], pktGen, hadDeadline)
		if n > 0 {
			readTotal += n
			r.totalBytes += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if readTotal == 0 && allowZeroEOF {
					return 0, io.EOF
				}
				if readTotal >= len(dst) {
					return readTotal, nil
				}
				return readTotal, r.newProtocolErrorWithPeer(pktOffset, field, dst[:readTotal], "unexpected EOF in "+field, io.ErrUnexpectedEOF)
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return readTotal, ctxErr
			}
			if enforceIdle && isTimeoutError(err) {
				return readTotal, r.newIdleError(pktOffset, field, dst[:readTotal])
			}
			return readTotal, err
		}
	}
	return readTotal, nil
}

func (r *Reader) readNextFromWire(ctx context.Context, effectiveMax int) (Packet, int64, error) {
	pkt, _, off, err := r.readNextFromWireInto(ctx, effectiveMax, nil, false)
	return pkt, off, err
}

func (r *Reader) readNextFromWireInto(ctx context.Context, effectiveMax int, scratch []byte, reuseScratch bool) (Packet, []byte, int64, error) {
	if r.eof {
		return Packet{}, scratch, r.totalBytes, io.EOF
	}

	pktOffset := r.totalBytes
	if maxPkts, ok := r.limits.MaxPhasePackets.Get(); ok && r.phasePackets >= maxPkts {
		perr := r.newLimitError(pktOffset, "phase-packets", LimitPhasePackets, maxPkts, r.phasePackets+1, nil, "phase packet limit exceeded")
		r.termErr = perr
		return Packet{}, scratch, pktOffset, perr
	}

	var (
		stopAfter   func() bool
		pktGen      uint64
		hadDeadline bool
	)
	if r.rds != nil && r.mp == nil && (r.limits.IdleTimeout.IsSet() || ctx.Done() != nil) {
		r.dlMu.Lock()
		r.dlGen++
		pktGen = r.dlGen
		r.dlMu.Unlock()
		if ctx.Done() != nil {
			stopAfter = context.AfterFunc(ctx, func() {
				r.dlMu.Lock()
				if r.dlGen == pktGen {
					_ = r.rds.SetReadDeadline(time.Now())
				}
				r.dlMu.Unlock()
			})
		}
		defer func() {
			if stopAfter != nil {
				stopAfter()
			}
			r.dlMu.Lock()
			r.dlGen++
			if hadDeadline || (stopAfter != nil && ctx.Err() != nil) {
				_ = r.rds.SetReadDeadline(time.Time{})
			}
			r.dlMu.Unlock()
		}()
	}

	if maxTotal, ok := r.limits.MaxTotalBytes.Get(); ok {
		remaining := maxTotal - r.totalBytes
		if remaining < HeaderLength {
			// Probe at most remaining+1 bytes (at most 1 byte beyond MaxTotalBytes) so
			// clean io.EOF and truncated headers <= MaxTotalBytes are distinguished without
			// consuming more than 1 excess byte.
			probeLen := int(max(0, remaining)) + 1
			n, err := r.readExactBytes(ctx, r.hdr[:probeLen], true, pktOffset, "pkt-len", pktGen, &hadDeadline)
			if n >= probeLen {
				perr := r.newLimitError(pktOffset, "total-bytes", LimitTotalBytes, maxTotal, r.totalBytes, r.hdr[:n], "total byte limit exceeded")
				r.termErr = perr
				return Packet{}, scratch, pktOffset, perr
			}
			if errors.Is(err, io.EOF) {
				r.eof = true
				return Packet{}, scratch, pktOffset, io.EOF
			}
			r.termErr = err
			return Packet{}, scratch, pktOffset, err
		}
	}

	if effectiveMax < HeaderLength {
		probeLen := max(0, effectiveMax) + 1
		n, err := r.readExactBytes(ctx, r.hdr[:probeLen], true, pktOffset, "pkt-len", pktGen, &hadDeadline)
		if n >= probeLen {
			perr := r.newLimitError(pktOffset, "pkt-len", LimitPacketLength, int64(effectiveMax), int64(n), r.hdr[:n], "packet length exceeds configured maximum")
			r.termErr = perr
			return Packet{}, scratch, pktOffset, perr
		}
		if errors.Is(err, io.EOF) {
			r.eof = true
			return Packet{}, scratch, pktOffset, io.EOF
		}
		r.termErr = err
		return Packet{}, scratch, pktOffset, err
	}

	_, err := r.readExactBytes(ctx, r.hdr[:], true, pktOffset, "pkt-len", pktGen, &hadDeadline)
	if err != nil {
		if errors.Is(err, io.EOF) {
			r.eof = true
			return Packet{}, scratch, pktOffset, io.EOF
		}
		r.termErr = err
		return Packet{}, scratch, pktOffset, err
	}

	kind, payloadLen, hErr := ParseHeader(r.hdr)
	if hErr != nil {
		var perr *ProtocolError
		if errors.As(hErr, &perr) {
			perr.Service = r.service
			perr.Version = r.version
			perr.HasVersion = r.hasVersion
			perr.Phase = r.phase
			perr.Offset = pktOffset
			perr.PeerBytes = r.capPeerBytesMax(r.hdr[:], effectiveMax)
			if perr.Limit == LimitPacketLength && int64(effectiveMax) < perr.Bound {
				perr.Bound = int64(effectiveMax)
			}
			r.termErr = perr
			return Packet{}, scratch, pktOffset, perr
		}
		r.termErr = hErr
		return Packet{}, scratch, pktOffset, hErr
	}

	wireLen := HeaderLength + payloadLen
	if wireLen > effectiveMax {
		perr := r.newProtocolError(pktOffset, "pkt-len", "packet length exceeds configured maximum", nil)
		perr.PeerBytes = r.capPeerBytesMax(r.hdr[:], effectiveMax)
		perr.Limit = LimitPacketLength
		perr.Bound = int64(effectiveMax)
		perr.Observed = int64(wireLen)
		r.termErr = perr
		return Packet{}, scratch, pktOffset, perr
	}
	if maxTotal, ok := r.limits.MaxTotalBytes.Get(); ok && r.totalBytes+int64(payloadLen) > maxTotal {
		perr := r.newLimitError(pktOffset, "total-bytes", LimitTotalBytes, maxTotal, r.totalBytes+int64(payloadLen), r.hdr[:], "declared packet exceeds total byte limit")
		r.termErr = perr
		return Packet{}, scratch, pktOffset, perr
	}

	if kind.IsControl() {
		r.phasePackets++
		return Packet{Kind: kind}, scratch, pktOffset, nil
	}

	if payloadLen == 0 {
		r.phasePackets++
		return Packet{Kind: KindData, Payload: []byte{}}, scratch, pktOffset, nil
	}

	var payload []byte
	if reuseScratch {
		if cap(scratch) < payloadLen {
			scratch = make([]byte, payloadLen)
		} else {
			scratch = scratch[:payloadLen]
		}
		payload = scratch
	} else {
		payload = make([]byte, payloadLen)
	}
	if _, err := r.readExactBytes(ctx, payload, false, pktOffset, "payload", pktGen, &hadDeadline); err != nil {
		r.termErr = err
		return Packet{}, scratch, pktOffset, err
	}

	r.phasePackets++
	return Packet{Kind: KindData, Payload: payload}, scratch, pktOffset, nil
}

func (r *Reader) readPacketMax(ctx context.Context, maxWireLen int) (Packet, error) {
	pkt, _, err := r.readPacketMaxInto(ctx, maxWireLen, nil, false)
	return pkt, err
}

func (r *Reader) readPacketMaxInto(ctx context.Context, maxWireLen int, scratch []byte, reuseScratch bool) (Packet, []byte, error) {
	if r.termErr != nil {
		return Packet{}, scratch, r.termErr
	}
	if err := ctx.Err(); err != nil {
		r.termErr = err
		return Packet{}, scratch, err
	}
	effectiveMax := min(r.maxPktLen, maxWireLen)
	if r.hasPeeked {
		if maxPkts, ok := r.limits.MaxPhasePackets.Get(); ok && r.phasePackets > maxPkts {
			perr := r.newLimitError(r.peekedOffset, "phase-packets", LimitPhasePackets, maxPkts, r.phasePackets, nil, "phase packet limit exceeded")
			r.termErr = perr
			return Packet{}, scratch, perr
		}
		if wireLen := r.peeked.WireLength(); wireLen > effectiveMax {
			var peer []byte
			if hdr, hErr := FormatHeader(len(r.peeked.Payload)); hErr == nil {
				peer = make([]byte, 0, min(effectiveMax, HeaderLength+len(r.peeked.Payload)))
				peer = append(peer, hdr[:]...)
				if rem := effectiveMax - len(peer); rem > 0 {
					peer = append(peer, r.peeked.Payload[:min(rem, len(r.peeked.Payload))]...)
				}
			} else {
				peer = r.peeked.Payload
			}
			perr := r.newProtocolError(r.peekedOffset, "pkt-len", "packet length exceeds configured maximum", nil)
			perr.PeerBytes = r.capPeerBytesMax(peer, effectiveMax)
			perr.Limit = LimitPacketLength
			perr.Bound = int64(effectiveMax)
			perr.Observed = int64(wireLen)
			r.peeked = Packet{}
			r.peekedOffset = 0
			r.hasPeeked = false
			r.termErr = perr
			return Packet{}, scratch, perr
		}
		pkt := r.peeked
		r.lastPacketOffset = r.peekedOffset
		r.peeked = Packet{}
		r.peekedOffset = 0
		r.hasPeeked = false
		return pkt, scratch, nil
	}
	pkt, nextScratch, off, err := r.readNextFromWireInto(ctx, effectiveMax, scratch, reuseScratch)
	if err != nil {
		return Packet{}, nextScratch, err
	}
	r.lastPacketOffset = off
	return pkt, nextScratch, nil
}

// ReadPacket reads and returns the next [Packet] from the stream, returning
// [io.EOF] cleanly when zero header bytes remain at a packet boundary.
func (r *Reader) ReadPacket(ctx context.Context) (Packet, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in ReadPacket is misuse")
	}
	return r.readPacketMax(ctx, r.maxPktLen)
}

// PeekPacket returns the next [Packet] without consuming it, so a subsequent
// [Reader.ReadPacket] returns the same packet without double-counting phase
// packets or total bytes.
func (r *Reader) PeekPacket(ctx context.Context) (Packet, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in PeekPacket is misuse")
	}
	if r.termErr != nil {
		return Packet{}, r.termErr
	}
	if err := ctx.Err(); err != nil {
		r.termErr = err
		return Packet{}, err
	}
	if r.hasPeeked {
		if maxPkts, ok := r.limits.MaxPhasePackets.Get(); ok && r.phasePackets > maxPkts {
			perr := r.newLimitError(r.peekedOffset, "phase-packets", LimitPhasePackets, maxPkts, r.phasePackets, nil, "phase packet limit exceeded")
			r.termErr = perr
			return Packet{}, perr
		}
	} else {
		pkt, off, err := r.readNextFromWire(ctx, r.maxPktLen)
		if err != nil {
			return Packet{}, err
		}
		r.peeked = pkt
		r.peekedOffset = off
		r.hasPeeked = true
	}
	out := r.peeked
	if out.Payload != nil {
		out.Payload = slices.Clone(out.Payload)
	}
	return out, nil
}

// ReadText reads one pkt-line frame, trimming at most one terminal LF on data
// packets. When recognizeErrPacket is true and the packet is a data packet
// starting with "ERR ", ReadText latches and returns a [*RemoteError] with
// [RemoteSourceErrPacket].
func (r *Reader) ReadText(ctx context.Context, recognizeErrPacket bool) (Kind, string, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in ReadText is misuse")
	}
	pkt, err := r.ReadPacket(ctx)
	if err != nil {
		return KindData, "", err
	}
	if pkt.IsControl() {
		return pkt.Kind, "", nil
	}
	if recognizeErrPacket {
		if msg, ok := pkt.ErrMessage(); ok {
			raw := slices.Clone(pkt.Payload)
			if raw == nil {
				raw = []byte{}
			}
			rerr := &RemoteError{
				Source:  RemoteSourceErrPacket,
				Service: r.service,
				Phase:   r.phase,
				Offset:  r.lastPacketOffset,
				Message: msg,
				Raw:     raw,
			}
			r.termErr = rerr
			return KindData, "", rerr
		}
	}
	text, _ := pkt.Text()
	return KindData, text, nil
}

// ReadDataUntilFlush concatenates [KindData] payloads until a [KindFlush]
// packet is read, failing with [*ProtocolError] on premature [io.EOF],
// [KindDelim], or [KindResponseEnd].
func (r *Reader) ReadDataUntilFlush(ctx context.Context) ([]byte, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in ReadDataUntilFlush is misuse")
	}
	out := []byte{}
	for {
		pkt, err := r.ReadPacket(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				perr := r.newProtocolError(r.totalBytes, "flush", "unexpected EOF before flush packet", io.ErrUnexpectedEOF)
				r.termErr = perr
				return nil, perr
			}
			return nil, err
		}
		switch pkt.Kind {
		case KindFlush:
			return out, nil
		case KindData:
			out = append(out, pkt.Payload...)
		default:
			hdr, _ := pkt.Kind.ControlHeader()
			perr := r.newProtocolErrorWithPeer(r.lastPacketOffset, pkt.Kind.String(), hdr[:], fmt.Sprintf("unexpected %s packet before flush", pkt.Kind), nil)
			r.termErr = perr
			return nil, perr
		}
	}
}

// NewSectionReader returns an [io.Reader] that streams [KindData] payloads from
// r until terminator is consumed, returning [io.EOF] at terminator and
// [*ProtocolError] on premature [io.EOF] or any other control packet.
func (r *Reader) NewSectionReader(ctx context.Context, terminator Kind) io.Reader {
	if ctx == nil {
		panic("pktline: nil context.Context in NewSectionReader is misuse")
	}
	return &sectionReader{
		r:          r,
		ctx:        ctx,
		terminator: terminator,
	}
}

type sectionReader struct {
	r          *Reader
	ctx        context.Context
	terminator Kind
	pending    []byte
	done       bool
	err        error
}

func (s *sectionReader) Read(p []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	if s.r.termErr != nil {
		s.err = s.r.termErr
		return 0, s.err
	}
	if !s.terminator.IsControl() {
		perr := s.r.newProtocolError(s.r.totalBytes, "terminator", fmt.Sprintf("invalid section terminator kind %s", s.terminator), nil)
		s.r.Fail(perr)
		s.err = perr
		return 0, perr
	}
	if s.done {
		return 0, io.EOF
	}
	if err := s.ctx.Err(); err != nil {
		s.r.Fail(err)
		s.err = err
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}

	for len(s.pending) == 0 {
		pkt, err := s.r.ReadPacket(s.ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				perr := s.r.newProtocolError(s.r.totalBytes, s.terminator.String(), fmt.Sprintf("unexpected EOF before %s packet", s.terminator), io.ErrUnexpectedEOF)
				s.r.Fail(perr)
				s.err = perr
				return 0, perr
			}
			s.err = err
			return 0, err
		}
		if pkt.Kind == s.terminator {
			s.done = true
			return 0, io.EOF
		}
		if pkt.IsControl() {
			hdr, _ := pkt.Kind.ControlHeader()
			perr := s.r.newProtocolErrorWithPeer(s.r.lastPacketOffset, pkt.Kind.String(), hdr[:], fmt.Sprintf("unexpected %s packet while waiting for %s", pkt.Kind, s.terminator), nil)
			s.r.Fail(perr)
			s.err = perr
			return 0, perr
		}
		if len(pkt.Payload) == 0 {
			continue
		}
		s.pending = pkt.Payload
	}

	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

// ResetPhase updates the current protocol phase label and resets PhasePackets
// to zero while keeping TotalBytes monotonic.
func (r *Reader) ResetPhase(phase string) {
	r.phase = phase
	if r.hasPeeked {
		r.phasePackets = 1
	} else {
		r.phasePackets = 0
	}
}

// SetMetadata updates the diagnostic service, protocol version, and phase
// labels carried onto subsequent errors.
func (r *Reader) SetMetadata(service string, version opt.Val[int], phase string) {
	r.service = service
	r.version, r.hasVersion = version.Get()
	r.phase = phase
}

// PhasePackets returns the number of packets read in the current phase.
func (r *Reader) PhasePackets() int64 {
	return r.phasePackets
}

// TotalBytes returns the total number of wire bytes read across all phases.
func (r *Reader) TotalBytes() int64 {
	return r.totalBytes
}

// Fail latches err as the reader's sticky terminal failure when non-nil and no
// earlier terminal failure is recorded.
func (r *Reader) Fail(err error) {
	if err != nil && r.termErr == nil {
		r.termErr = err
	}
}

// Err returns the reader's sticky terminal error, or nil if no failure has
// occurred.
func (r *Reader) Err() error {
	return r.termErr
}
