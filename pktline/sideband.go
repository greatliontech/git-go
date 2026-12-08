package pktline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
)

// Band identifies one of the three Git sideband channels.
type Band uint8

const (
	// BandData carries primary payload bytes (such as pack or nested status data).
	BandData Band = 1
	// BandProgress carries informational progress messages.
	BandProgress Band = 2
	// BandError carries a fatal remote error message.
	BandError Band = 3
)

// Valid reports whether b is one of the admitted wire sidebands (1, 2, or 3).
func (b Band) Valid() bool {
	return b >= BandData && b <= BandError
}

// String returns the canonical name of b.
func (b Band) String() string {
	switch b {
	case BandData:
		return "data"
	case BandProgress:
		return "progress"
	case BandError:
		return "error"
	default:
		return fmt.Sprintf("Band(%d)", b)
	}
}

// SidebandMode selects the negotiated sideband packet-size mode.
type SidebandMode uint8

const (
	// SidebandNone indicates no sideband framing is selected.
	SidebandNone SidebandMode = 0
	// Sideband1000 selects side-band mode (at most 1000 wire bytes, 995 data bytes).
	Sideband1000 SidebandMode = 1
	// Sideband64k selects side-band-64k mode (at most 65520 wire bytes, 65515 data bytes).
	Sideband64k SidebandMode = 2
)

// Valid reports whether m is a defined [SidebandMode] constant.
func (m SidebandMode) Valid() bool {
	return m <= Sideband64k
}

// MaxPacketLength returns the total wire packet length ceiling for m, or 0 for
// [SidebandNone] and invalid modes.
func (m SidebandMode) MaxPacketLength() int {
	switch m {
	case Sideband1000:
		return Sideband1000MaxPacketLength
	case Sideband64k:
		return Sideband64kMaxPacketLength
	default:
		return 0
	}
}

// MaxDataLength returns the maximum band payload byte count per packet for m,
// or 0 for [SidebandNone] and invalid modes.
func (m SidebandMode) MaxDataLength() int {
	switch m {
	case Sideband1000:
		return Sideband1000MaxDataLength
	case Sideband64k:
		return Sideband64kMaxDataLength
	default:
		return 0
	}
}

// String returns the canonical name of m.
func (m SidebandMode) String() string {
	switch m {
	case SidebandNone:
		return "none"
	case Sideband1000:
		return "side-band"
	case Sideband64k:
		return "side-band-64k"
	default:
		return fmt.Sprintf("SidebandMode(%d)", m)
	}
}

// ProgressSink receives demultiplexed band-2 progress payloads without
// printing.
type ProgressSink interface {
	HandleProgress(msg []byte)
}

// ProgressSinkFunc adapts a plain function to [ProgressSink].
type ProgressSinkFunc func(msg []byte)

// HandleProgress invokes f(msg) when f is non-nil.
func (f ProgressSinkFunc) HandleProgress(msg []byte) {
	if f == nil {
		return
	}
	f(msg)
}

// SidebandMux multiplexes band-1 data, band-2 progress, band-3 fatal messages,
// and keepalive packets onto a [*Writer] within the selected [SidebandMode]
// packet ceiling.
type SidebandMux struct {
	w    *Writer
	mode SidebandMode
}

// NewSidebandMux constructs a [SidebandMux] over w for an active sideband mode
// ([Sideband1000] or [Sideband64k]).
func NewSidebandMux(w *Writer, mode SidebandMode) (*SidebandMux, error) {
	if w == nil {
		return nil, &ProtocolError{
			Direction: DirectionWrite,
			Field:     "Writer",
			Reason:    "nil pktline.Writer",
		}
	}
	if !mode.Valid() || mode == SidebandNone {
		return nil, w.newProtocolError("SidebandMode", fmt.Sprintf("invalid or disabled sideband mode %s", mode), nil)
	}
	return &SidebandMux{
		w:    w,
		mode: mode,
	}, nil
}

// WriteBand writes data on band, chunking into packets of at most
// mode.MaxDataLength() bytes and returning the number of data bytes written.
// When len(data) == 0, WriteBand emits a single 1-byte payload packet
// (0005<band>) and returns (0, nil).
func (m *SidebandMux) WriteBand(ctx context.Context, band Band, data []byte) (int, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in WriteBand is misuse")
	}
	if err := m.w.Err(); err != nil {
		return 0, err
	}
	if !band.Valid() {
		perr := m.w.newProtocolError("band", fmt.Sprintf("invalid sideband %d", band), nil)
		m.w.Fail(perr)
		return 0, perr
	}

	if len(data) == 0 {
		if _, err := m.w.writeBandFrame(ctx, byte(band), nil); err != nil {
			return 0, err
		}
		return 0, nil
	}

	effectiveMaxPkt := min(m.mode.MaxPacketLength(), m.w.maxPktLen)
	maxChunk := effectiveMaxPkt - HeaderLength - 1
	if maxChunk <= 0 {
		perr := m.w.newLimitError("pkt-len", LimitPacketLength, int64(effectiveMaxPkt), int64(HeaderLength+1+len(data)), "MaxPacketLength leaves zero payload capacity for non-empty sideband data")
		m.w.Fail(perr)
		return 0, perr
	}
	writtenData := 0
	for len(data) > 0 {
		chunkLen := min(len(data), maxChunk)
		chunk := data[:chunkLen]
		if _, err := m.w.writeBandFrame(ctx, byte(band), chunk); err != nil {
			return writtenData, err
		}
		writtenData += chunkLen
		data = data[chunkLen:]
	}
	return writtenData, nil
}

// WriteKeepalive emits an empty sideband keepalive packet (0005<band>) on
// [BandData] or [BandProgress], rejecting [BandError] and invalid bands with
// [*ProtocolError].
func (m *SidebandMux) WriteKeepalive(ctx context.Context, band Band) error {
	if ctx == nil {
		panic("pktline: nil context.Context in WriteKeepalive is misuse")
	}
	if err := m.w.Err(); err != nil {
		return err
	}
	if band != BandData && band != BandProgress {
		perr := m.w.newProtocolError("band", fmt.Sprintf("keepalive not permitted on sideband %s", band), nil)
		m.w.Fail(perr)
		return perr
	}
	_, err := m.WriteBand(ctx, band, nil)
	return err
}

// WriteText writes one LF-terminated text sideband packet (line + "\n") on band
// within mode.MaxPacketLength and returns the number of band payload bytes
// written (len(line) + 1).
func (m *SidebandMux) WriteText(ctx context.Context, band Band, line string) (int, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in SidebandMux.WriteText is misuse")
	}
	if err := m.w.Err(); err != nil {
		return 0, err
	}
	if !band.Valid() {
		perr := m.w.newProtocolError("band", fmt.Sprintf("invalid sideband %d", band), nil)
		m.w.Fail(perr)
		return 0, perr
	}
	dataLen := len(line) + 1
	wireLen := int64(HeaderLength) + 1 + int64(dataLen)
	maxPkt := min(m.mode.MaxPacketLength(), m.w.maxPktLen)
	if wireLen > int64(maxPkt) {
		perr := m.w.newLimitError("pkt-len", LimitPacketLength, int64(maxPkt), wireLen, fmt.Sprintf("sideband text packet length %d exceeds ceiling %d", wireLen, maxPkt))
		m.w.Fail(perr)
		return 0, perr
	}
	if _, err := m.w.writeBandTextFrame(ctx, byte(band), line); err != nil {
		return 0, err
	}
	return dataLen, nil
}

// DataWriter returns an [io.Writer] that streams written bytes as [BandData]
// packets under ctx.
func (m *SidebandMux) DataWriter(ctx context.Context) io.Writer {
	if ctx == nil {
		panic("pktline: nil context.Context in DataWriter is misuse")
	}
	return &sidebandDataWriter{
		mux: m,
		ctx: ctx,
	}
}

type sidebandDataWriter struct {
	mux *SidebandMux
	ctx context.Context
}

func (w *sidebandDataWriter) Write(p []byte) (int, error) {
	if err := w.mux.w.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		if err := w.ctx.Err(); err != nil {
			w.mux.w.Fail(err)
			return 0, err
		}
		return 0, nil
	}
	return w.mux.WriteBand(w.ctx, BandData, p)
}

// Delim writes a 0001 delimiter control packet (for example between protocol v2
// sideband-all response sections).
func (m *SidebandMux) Delim(ctx context.Context) error {
	if ctx == nil {
		panic("pktline: nil context.Context in SidebandMux.Delim is misuse")
	}
	return m.w.WriteDelim(ctx)
}

// Flush writes the terminating 0000 flush packet ending the sideband stream.
func (m *SidebandMux) Flush(ctx context.Context) error {
	if ctx == nil {
		panic("pktline: nil context.Context in Flush is misuse")
	}
	return m.w.WriteFlush(ctx)
}

// SidebandDemux demultiplexes a sideband pkt-line stream from a [*Reader],
// yielding [BandData] bytes via Read/ReadContext or individual demultiplexed
// frames via [SidebandDemux.ReadPacket] and [SidebandDemux.ReadText],
// delivering non-empty [BandProgress] payloads to an optional [ProgressSink],
// failing with [*RemoteError] on [BandError], and requiring a terminating
// [KindFlush] packet before reporting [io.EOF] on stream reads.
type SidebandDemux struct {
	r        *Reader
	mode     SidebandMode
	progress ProgressSink
	pktBuf   []byte
	pending  []byte
	done     bool
	termErr  error
}

// NewSidebandDemux constructs a [SidebandDemux] over r for an active sideband
// mode ([Sideband1000] or [Sideband64k]).
func NewSidebandDemux(r *Reader, mode SidebandMode, progress ProgressSink) (*SidebandDemux, error) {
	if r == nil {
		return nil, &ProtocolError{
			Direction: DirectionRead,
			Field:     "Reader",
			Reason:    "nil pktline.Reader",
		}
	}
	if !mode.Valid() || mode == SidebandNone {
		return nil, r.newProtocolError(r.TotalBytes(), "SidebandMode", fmt.Sprintf("invalid or disabled sideband mode %s", mode), nil)
	}
	return &SidebandDemux{
		r:        r,
		mode:     mode,
		progress: progress,
	}, nil
}

func (d *SidebandDemux) nextPacket(ctx context.Context, reuseScratch bool) (Packet, error) {
	maxPkt := d.mode.MaxPacketLength()
	for {
		var (
			pkt Packet
			err error
		)
		if reuseScratch {
			pkt, d.pktBuf, err = d.r.readPacketMaxInto(ctx, maxPkt, d.pktBuf, true)
		} else {
			pkt, err = d.r.readPacketMax(ctx, maxPkt)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				perr := d.r.newProtocolError(d.r.TotalBytes(), "flush", "unexpected EOF in sideband stream", io.ErrUnexpectedEOF)
				d.r.Fail(perr)
				d.termErr = perr
				return Packet{}, perr
			}
			d.termErr = err
			return Packet{}, err
		}

		if pkt.IsControl() {
			return Packet{Kind: pkt.Kind}, nil
		}

		if len(pkt.Payload) == 0 {
			perr := d.r.newProtocolErrorWithPeer(d.r.lastPacketOffset, "band", []byte("0004"), "empty data packet 0004 missing sideband byte", nil)
			d.r.Fail(perr)
			d.termErr = perr
			return Packet{}, perr
		}

		band := Band(pkt.Payload[0])
		if !band.Valid() {
			perr := d.r.newProtocolErrorWithPeer(d.r.lastPacketOffset, "band", pkt.Payload[:1], fmt.Sprintf("invalid sideband selector 0x%02x", pkt.Payload[0]), nil)
			d.r.Fail(perr)
			d.termErr = perr
			return Packet{}, perr
		}

		body := pkt.Payload[1:]
		switch band {
		case BandError:
			raw := slices.Clone(body)
			if raw == nil {
				raw = []byte{}
			}
			rerr := &RemoteError{
				Source:  RemoteSourceSideband3,
				Service: d.r.service,
				Phase:   d.r.phase,
				Offset:  d.r.lastPacketOffset,
				Message: string(body),
				Raw:     raw,
			}
			d.r.Fail(rerr)
			d.termErr = rerr
			return Packet{}, rerr

		case BandProgress:
			if len(body) > 0 && d.progress != nil {
				if fn, ok := d.progress.(ProgressSinkFunc); !ok || fn != nil {
					d.progress.HandleProgress(slices.Clone(body))
				}
			}

		case BandData:
			if body == nil {
				body = []byte{}
			}
			return Packet{Kind: KindData, Payload: body}, nil
		}
	}
}

// ReadPacket reads and demultiplexes the next control packet or [BandData]
// packet from the sideband stream, dispatching non-empty [BandProgress]
// messages to the configured [ProgressSink] and failing with [*RemoteError] on
// [BandError].
func (d *SidebandDemux) ReadPacket(ctx context.Context) (Packet, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in SidebandDemux.ReadPacket is misuse")
	}
	if d.termErr != nil {
		return Packet{}, d.termErr
	}
	if rErr := d.r.Err(); rErr != nil {
		d.termErr = rErr
		return Packet{}, d.termErr
	}
	if len(d.pending) > 0 {
		perr := d.r.newProtocolError(d.r.TotalBytes(), "pending", "cannot call ReadPacket with unread buffered ReadContext bytes", nil)
		d.r.Fail(perr)
		d.termErr = perr
		return Packet{}, perr
	}
	if d.done {
		return Packet{}, io.EOF
	}
	if err := ctx.Err(); err != nil {
		d.r.Fail(err)
		d.termErr = err
		return Packet{}, err
	}
	return d.nextPacket(ctx, false)
}

// ReadText reads one demultiplexed control packet or [BandData] text packet,
// trimming at most one trailing LF on data packets.
func (d *SidebandDemux) ReadText(ctx context.Context) (Kind, string, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in SidebandDemux.ReadText is misuse")
	}
	pkt, err := d.ReadPacket(ctx)
	if err != nil {
		return KindData, "", err
	}
	if pkt.IsControl() {
		return pkt.Kind, "", nil
	}
	text, _ := pkt.Text()
	return KindData, text, nil
}

// Read demultiplexes band-1 bytes into p using [context.Background].
func (d *SidebandDemux) Read(p []byte) (int, error) {
	return d.ReadContext(context.Background(), p)
}

// ReadContext demultiplexes band-1 bytes into p under ctx.
func (d *SidebandDemux) ReadContext(ctx context.Context, p []byte) (int, error) {
	if ctx == nil {
		panic("pktline: nil context.Context in ReadContext is misuse")
	}
	if d.termErr != nil {
		return 0, d.termErr
	}
	if rErr := d.r.Err(); rErr != nil {
		d.termErr = rErr
		return 0, d.termErr
	}
	if d.done {
		return 0, io.EOF
	}
	if err := ctx.Err(); err != nil {
		d.r.Fail(err)
		d.termErr = err
		return 0, err
	}

	if len(d.pending) > 0 {
		if len(p) == 0 {
			return 0, nil
		}
		n := copy(p, d.pending)
		d.pending = d.pending[n:]
		return n, nil
	}
	if len(p) == 0 {
		return 0, nil
	}

	for {
		pkt, err := d.nextPacket(ctx, true)
		if err != nil {
			return 0, err
		}
		if pkt.Kind == KindFlush {
			d.done = true
			return 0, io.EOF
		}
		if pkt.IsControl() {
			hdr, _ := pkt.Kind.ControlHeader()
			perr := d.r.newProtocolErrorWithPeer(d.r.lastPacketOffset, pkt.Kind.String(), hdr[:], fmt.Sprintf("unexpected %s packet in sideband stream", pkt.Kind), nil)
			d.r.Fail(perr)
			d.termErr = perr
			return 0, perr
		}
		if len(pkt.Payload) == 0 {
			continue
		}
		n := copy(p, pkt.Payload)
		if n < len(pkt.Payload) {
			d.pending = pkt.Payload[n:]
		}
		return n, nil
	}
}
