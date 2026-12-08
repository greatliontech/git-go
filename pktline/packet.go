// Package pktline implements standalone pkt-line wire framing, explicit wire
// limit accounting, sideband multiplexing and demultiplexing, and in-memory
// deadline-capable duplex pipes.
package pktline

import (
	"bytes"
	"fmt"
	"slices"
)

const (
	// HeaderLength is the byte width of a 4-digit hexadecimal pkt-line header.
	HeaderLength = 4

	// MaxPacketLength is the format ceiling for a pkt-line frame including its
	// 4-byte length header.
	MaxPacketLength = 65520

	// MaxPayloadLength is the maximum binary payload byte length carried by a
	// single data pkt-line.
	MaxPayloadLength = MaxPacketLength - HeaderLength

	// Sideband1000MaxPacketLength is the total packet ceiling for side-band mode
	// including the 4-byte header and 1-byte band selector.
	Sideband1000MaxPacketLength = 1000

	// Sideband1000MaxDataLength is the maximum band payload length per packet in
	// side-band mode.
	Sideband1000MaxDataLength = 995

	// Sideband64kMaxPacketLength is the total packet ceiling for side-band-64k mode
	// including the 4-byte header and 1-byte band selector.
	Sideband64kMaxPacketLength = 65520

	// Sideband64kMaxDataLength is the maximum band payload length per packet in
	// side-band-64k mode.
	Sideband64kMaxDataLength = 65515
)

const hexLower = "0123456789abcdef"

// Kind classifies a pkt-line frame as data or one of the three 4-byte control
// packets.
type Kind uint8

const (
	// KindData denotes a data pkt-line with wire length 4 through 65520.
	KindData Kind = 0
	// KindFlush denotes control packet 0000.
	KindFlush Kind = 1
	// KindDelim denotes control packet 0001.
	KindDelim Kind = 2
	// KindResponseEnd denotes control packet 0002.
	KindResponseEnd Kind = 3
)

// Valid reports whether k is a defined [Kind] value.
func (k Kind) Valid() bool {
	return k <= KindResponseEnd
}

// IsControl reports whether k is one of the 4-byte control packet kinds
// ([KindFlush], [KindDelim], or [KindResponseEnd]).
func (k Kind) IsControl() bool {
	return k >= KindFlush && k <= KindResponseEnd
}

// String returns the canonical name of k.
func (k Kind) String() string {
	switch k {
	case KindData:
		return "data"
	case KindFlush:
		return "flush"
	case KindDelim:
		return "delim"
	case KindResponseEnd:
		return "response-end"
	default:
		return fmt.Sprintf("Kind(%d)", k)
	}
}

// ControlHeader returns the 4-byte wire spelling for a control [Kind] and true,
// or zero bytes and false for [KindData] or invalid kinds.
func (k Kind) ControlHeader() ([4]byte, bool) {
	switch k {
	case KindFlush:
		return [4]byte{'0', '0', '0', '0'}, true
	case KindDelim:
		return [4]byte{'0', '0', '0', '1'}, true
	case KindResponseEnd:
		return [4]byte{'0', '0', '0', '2'}, true
	default:
		return [4]byte{}, false
	}
}

// Packet represents one decoded or constructible pkt-line frame.
type Packet struct {
	Kind    Kind
	Payload []byte
}

// IsControl reports whether p is a control packet.
func (p Packet) IsControl() bool {
	return p.Kind.IsControl()
}

// WireLength returns the wire byte count of p (4 for control packets,
// 4 + len(Payload) for data packets).
func (p Packet) WireLength() int {
	if p.Kind.IsControl() {
		return HeaderLength
	}
	if p.Kind == KindData {
		return HeaderLength + len(p.Payload)
	}
	return 0
}

// Text returns p's text content with at most one trailing LF removed and true
// when p.Kind is [KindData], or ("", false) for control packets.
func (p Packet) Text() (string, bool) {
	if p.Kind != KindData {
		return "", false
	}
	b := p.Payload
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return string(b), true
}

// ErrMessage extracts the remote error message when p is a [KindData] packet
// prefixed with "ERR ", trimming at most one trailing LF.
func (p Packet) ErrMessage() (string, bool) {
	if p.Kind != KindData || !bytes.HasPrefix(p.Payload, []byte("ERR ")) {
		return "", false
	}
	rest := p.Payload[4:]
	if len(rest) > 0 && rest[len(rest)-1] == '\n' {
		rest = rest[:len(rest)-1]
	}
	return string(rest), true
}

func decodeHexNibble(b byte) (int, bool) {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0'), true
	case b >= 'a' && b <= 'f':
		return int(b-'a') + 10, true
	case b >= 'A' && b <= 'F':
		return int(b-'A') + 10, true
	default:
		return 0, false
	}
}

// ParseHeader decodes a 4-byte ASCII hexadecimal pkt-line header into its
// [Kind] and payload byte length.
func ParseHeader(hdr [4]byte) (Kind, int, error) {
	n := 0
	for i := range HeaderLength {
		nib, ok := decodeHexNibble(hdr[i])
		if !ok {
			return KindData, 0, &ProtocolError{
				Direction: DirectionRead,
				Field:     "pkt-len",
				PeerBytes: slices.Clone(hdr[:]),
				Reason:    "invalid hexadecimal packet length",
			}
		}
		n = (n << 4) | nib
	}

	switch {
	case n == 0:
		return KindFlush, 0, nil
	case n == 1:
		return KindDelim, 0, nil
	case n == 2:
		return KindResponseEnd, 0, nil
	case n == 3:
		return KindData, 0, &ProtocolError{
			Direction: DirectionRead,
			Field:     "pkt-len",
			PeerBytes: slices.Clone(hdr[:]),
			Reason:    "invalid packet length 0003",
		}
	case n > MaxPacketLength:
		return KindData, 0, &ProtocolError{
			Direction: DirectionRead,
			Field:     "pkt-len",
			Limit:     LimitPacketLength,
			Bound:     MaxPacketLength,
			Observed:  int64(n),
			PeerBytes: slices.Clone(hdr[:]),
			Reason:    "packet length exceeds maximum 65520",
		}
	default:
		return KindData, n - HeaderLength, nil
	}
}

// FormatHeader encodes a data packet payload length (0 through
// [MaxPayloadLength]) as four lowercase hexadecimal digits.
func FormatHeader(payloadLen int) ([4]byte, error) {
	if payloadLen < 0 {
		return [4]byte{}, &ProtocolError{
			Direction: DirectionWrite,
			Field:     "pkt-len",
			Reason:    fmt.Sprintf("negative payload length %d", payloadLen),
		}
	}
	if payloadLen > MaxPayloadLength {
		return [4]byte{}, &ProtocolError{
			Direction: DirectionWrite,
			Field:     "pkt-len",
			Limit:     LimitPacketLength,
			Bound:     MaxPacketLength,
			Observed:  int64(HeaderLength) + int64(payloadLen),
			Reason:    "packet length exceeds maximum 65520",
		}
	}
	wireLen := HeaderLength + payloadLen
	return [4]byte{
		hexLower[(wireLen>>12)&0xf],
		hexLower[(wireLen>>8)&0xf],
		hexLower[(wireLen>>4)&0xf],
		hexLower[wireLen&0xf],
	}, nil
}

// AppendDataPacket appends a data pkt-line framing payload to dst.
func AppendDataPacket(dst, payload []byte) ([]byte, error) {
	hdr, err := FormatHeader(len(payload))
	if err != nil {
		return dst, err
	}
	dst = append(dst, hdr[:]...)
	dst = append(dst, payload...)
	return dst, nil
}

// AppendTextPacket appends a text pkt-line framing line followed by a single LF
// byte to dst.
func AppendTextPacket(dst []byte, line string) ([]byte, error) {
	if len(line) > MaxPayloadLength-1 {
		return dst, &ProtocolError{
			Direction: DirectionWrite,
			Field:     "pkt-len",
			Limit:     LimitPacketLength,
			Bound:     MaxPacketLength,
			Observed:  int64(HeaderLength) + int64(len(line)) + 1,
			Reason:    "text packet length exceeds maximum 65520",
		}
	}
	hdr, err := FormatHeader(len(line) + 1)
	if err != nil {
		return dst, err
	}
	dst = append(dst, hdr[:]...)
	dst = append(dst, line...)
	dst = append(dst, '\n')
	return dst, nil
}

// AppendControlPacket appends the 4-byte wire representation of control kind to
// dst.
func AppendControlPacket(dst []byte, kind Kind) ([]byte, error) {
	hdr, ok := kind.ControlHeader()
	if !ok {
		return dst, &ProtocolError{
			Direction: DirectionWrite,
			Field:     "control",
			Reason:    fmt.Sprintf("invalid control packet kind %s", kind),
		}
	}
	return append(dst, hdr[:]...), nil
}
