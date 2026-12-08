package pack

import (
	"encoding/binary"
	"math"
	"time"

	"github.com/greatliontech/git-go/object"
)

// Wire framing constants for cruft-pack modification-time (.mtimes) sidecars.
const (
	MtimesMagic           = "MTME"
	MtimesVersion1 uint32 = 1
)

// ClampMtimeSeconds converts t into a 32-bit unsigned Unix timestamp, rounding positive
// nanoseconds up by 1 second and clamping outside [0, math.MaxUint32].
func ClampMtimeSeconds(t time.Time) uint32 {
	sec := t.Unix()
	if t.Nanosecond() > 0 {
		sec++
	}
	return uint32(max(0, min(sec, math.MaxUint32)))
}

// EncodeMtimes encodes an MTME v1 cruft-pack mtimes table (.mtimes) aligned to idx entries.
func EncodeMtimes(idx *Index, ages map[object.ID]time.Time, defaultAge time.Time) ([]byte, error) {
	if idx == nil {
		return nil, &InvalidError{Reason: "nil Index"}
	}
	n := idx.Count()
	words := make([]uint32, n)
	defaultEpoch := ClampMtimeSeconds(defaultAge)
	for i := range n {
		epoch := defaultEpoch
		if t, ok := ages[idx.entryID(i)]; ok {
			epoch = ClampMtimeSeconds(t)
		}
		words[i] = epoch
	}
	return EncodeTableSidecar(idx.Format, MtimesMagic, MtimesVersion1, words, 0, idx.PackChecksum)
}

// DecodeMtimes decodes and validates an MTME v1 cruft-pack mtimes table (.mtimes) against idx.
func DecodeMtimes(idx *Index, data []byte) ([]uint32, error) {
	if err := verifySidecarFrame(idx, data, MtimesMagic, ".mtimes", MtimesVersion1); err != nil {
		return nil, err
	}
	out := make([]uint32, idx.Count())
	for i := range out {
		out[i] = binary.BigEndian.Uint32(data[12+i*4 : 12+(i+1)*4])
	}
	return out, nil
}
