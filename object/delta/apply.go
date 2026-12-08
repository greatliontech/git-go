package delta

import (
	"fmt"
	"math"
)

// MinPayloadBytes is the minimum byte length of a valid pack delta program.
const MinPayloadBytes = 4

// InspectSizes decodes the base size and result size varints at the start
// of a delta payload, enforcing the 4-byte minimum and rejecting uint64 overflow.
func InspectSizes(delta []byte, offset uint64) (baseSize uint64, resultSize uint64, headerBytes int, err error) {
	if len(delta) < MinPayloadBytes {
		return 0, 0, 0, &InvalidError{Offset: offset, Reason: fmt.Sprintf("delta payload length %d is less than 4-byte minimum", len(delta))}
	}
	baseSize, pos, endedClean, err := decodeDeltaVarint(delta, 0, offset)
	if err != nil {
		return 0, 0, 0, err
	}
	if !endedClean || pos >= len(delta) {
		return 0, 0, 0, &InvalidError{Offset: offset + uint64(pos), Reason: "delta base size varint did not terminate before result size varint"}
	}
	resultSize, endPos, resultClean, err := decodeDeltaVarint(delta, pos, offset)
	if err != nil {
		return 0, 0, 0, err
	}
	if !resultClean && (endPos != len(delta) || resultSize != 0) {
		return 0, 0, 0, &InvalidError{Offset: offset + uint64(endPos), Reason: "unterminated delta result size varint with nonzero result size"}
	}
	return baseSize, resultSize, endPos, nil
}

func decodeDeltaVarint(delta []byte, start int, baseOffset uint64) (val uint64, nextPos int, endedWithClearBit7 bool, err error) {
	var shift uint
	for pos := start; pos < len(delta); {
		b := delta[pos]
		pos++
		if low := uint64(b & 0x7f); low != 0 {
			if shift >= 64 || (shift == 63 && low > 1) {
				return 0, pos, false, &InvalidError{Offset: baseOffset + uint64(pos-1), Reason: "delta size varint overflows uint64"}
			}
			val |= low << shift
		}
		if (b & 0x80) == 0 {
			return val, pos, true, nil
		}
		shift, nextPos = min(64, shift+7), pos
	}
	return val, len(delta), false, nil
}

type deltaInstruction struct {
	isCopy     bool
	insertData []byte
	copyOffset uint64
	copySize   uint64
}

func stepDeltaInstruction(delta []byte, pos int, baseOffset, baseSize, resultSize, produced uint64) (deltaInstruction, int, error) {
	cmdOffset := baseOffset + uint64(pos)
	cmd := delta[pos]
	pos++
	if cmd == 0x00 {
		return deltaInstruction{}, pos, &InvalidError{
			Offset: cmdOffset,
			Reason: "reserved delta instruction 0x00",
		}
	}
	if (cmd & 0x80) == 0 {
		n := int(cmd)
		if pos+n > len(delta) || uint64(n) > resultSize-produced {
			return deltaInstruction{}, pos, &InvalidError{
				Offset: cmdOffset,
				Reason: "delta insert instruction exceeds payload or declared result size",
			}
		}
		return deltaInstruction{insertData: delta[pos : pos+n]}, pos + n, nil
	}
	var copyOffset, copySize uint64
	for bit := range uint(4) {
		if (cmd & (1 << bit)) != 0 {
			if pos >= len(delta) {
				return deltaInstruction{}, pos, &InvalidError{
					Offset: cmdOffset,
					Reason: "truncated delta copy offset operand",
				}
			}
			copyOffset |= uint64(delta[pos]) << (bit * 8)
			pos++
		}
	}
	for bit := range uint(3) {
		if (cmd & (1 << (4 + bit))) != 0 {
			if pos >= len(delta) {
				return deltaInstruction{}, pos, &InvalidError{
					Offset: cmdOffset,
					Reason: "truncated delta copy size operand",
				}
			}
			copySize |= uint64(delta[pos]) << (bit * 8)
			pos++
		}
	}
	if copySize == 0 {
		copySize = 0x10000
	}
	if copyOffset > baseSize || copySize > baseSize-copyOffset || copySize > resultSize-produced {
		return deltaInstruction{}, pos, &InvalidError{
			Offset: cmdOffset,
			Reason: fmt.Sprintf("delta copy [%d..%d) out of declared base or result bounds", copyOffset, copyOffset+copySize),
		}
	}
	return deltaInstruction{
		isCopy:     true,
		copyOffset: copyOffset,
		copySize:   copySize,
	}, pos, nil
}

func checkFinalProducedSize(produced, resultSize, baseOffset uint64, hdrBytes int) error {
	if produced != resultSize {
		return &InvalidError{
			Offset: baseOffset + uint64(hdrBytes),
			Reason: fmt.Sprintf("delta produced %d bytes, expected %d", produced, resultSize),
		}
	}
	return nil
}

// ValidateWithoutBase decodes the base and result size header varints and
// validates every insert and copy instruction against the declared sizes
// without requiring the base object bytes.
func ValidateWithoutBase(delta []byte, baseOffset uint64) (baseSize, resultSize uint64, err error) {
	baseSize, resultSize, hdrBytes, err := InspectSizes(delta, baseOffset)
	if err != nil {
		return 0, 0, err
	}
	var produced uint64
	pos := hdrBytes
	for pos < len(delta) {
		var inst deltaInstruction
		inst, pos, err = stepDeltaInstruction(delta, pos, baseOffset, baseSize, resultSize, produced)
		if err != nil {
			return 0, 0, err
		}
		if inst.isCopy {
			produced += inst.copySize
		} else {
			produced += uint64(len(inst.insertData))
		}
	}
	if err := checkFinalProducedSize(produced, resultSize, baseOffset, hdrBytes); err != nil {
		return 0, 0, err
	}
	return baseSize, resultSize, nil
}

// Apply executes a Git pack delta program against base, checking
// resultLimit before allocating or executing the delta instructions.
func Apply(base, delta []byte, offset uint64, resultLimit uint64) ([]byte, error) {
	baseSize, resultSize, hdrBytes, err := InspectSizes(delta, offset)
	if err != nil {
		return nil, err
	}
	if baseSize != uint64(len(base)) {
		return nil, &InvalidError{Offset: offset, Reason: fmt.Sprintf("delta base size mismatch: delta expects %d, base has %d", baseSize, len(base))}
	}
	if (resultLimit > 0 && resultSize > resultLimit) || resultSize > uint64(math.MaxInt) {
		lim := resultLimit
		if lim == 0 || lim > uint64(math.MaxInt) {
			lim = uint64(math.MaxInt)
		}
		return nil, &LimitExceededError{Kind: LimitResultBytes, Limit: lim, Observed: resultSize, Offset: offset}
	}
	out := make([]byte, 0, resultSize)
	pos := hdrBytes
	for pos < len(delta) {
		var inst deltaInstruction
		inst, pos, err = stepDeltaInstruction(delta, pos, offset, baseSize, resultSize, uint64(len(out)))
		if err != nil {
			return nil, err
		}
		if inst.isCopy {
			out = append(out, base[inst.copyOffset:inst.copyOffset+inst.copySize]...)
		} else {
			out = append(out, inst.insertData...)
		}
	}
	if err := checkFinalProducedSize(uint64(len(out)), resultSize, offset, hdrBytes); err != nil {
		return nil, err
	}
	return out, nil
}
