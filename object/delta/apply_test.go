package delta_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object/delta"
	"pgregory.net/rapid"
)

func TestInspectValidateAndApplyDelta(t *testing.T) {
	t.Parallel()

	// ValidateWithoutBase valid 64k copy without needing the 64k base slice.
	delta64k := []byte{0x80, 0x80, 0x04, 0x80, 0x80, 0x04, 0x80}
	baseSz, resSz, err := delta.ValidateWithoutBase(delta64k, 100)
	if err != nil || baseSz != 0x10000 || resSz != 0x10000 {
		t.Fatalf("ValidateWithoutBase(64k) = (%d, %d, %v), want (65536, 65536, nil)", baseSz, resSz, err)
	}

	invalidCases := []struct {
		name       string
		payload    []byte
		baseOffset uint64
		wantOffset uint64
	}{
		{
			name:       "too short",
			payload:    []byte{0x00, 0x00, 0x00},
			baseOffset: 10,
			wantOffset: 10,
		},
		{
			name:       "reserved 0x00",
			payload:    []byte{0x04, 0x01, 0x00, 0x00},
			baseOffset: 10,
			wantOffset: 12,
		},
		{
			name:       "truncated insert",
			payload:    []byte{0x04, 0x05, 0x05, 'a'},
			baseOffset: 10,
			wantOffset: 12,
		},
		{
			name:       "insert exceeds result size",
			payload:    []byte{0x04, 0x01, 0x02, 'a', 'b'},
			baseOffset: 10,
			wantOffset: 12,
		},
		{
			name:       "truncated copy offset operand",
			payload:    []byte{0x04, 0x04, 0x81, 0x00}, // wait: 0x81 consumes 1 byte at [3], size=0x10000 -> out of bounds at 12; use 5-byte truncated!
			baseOffset: 10,
			wantOffset: 12,
		},
		{
			name:       "truncated copy offset multi-byte",
			payload:    []byte{0x04, 0x04, 0x83, 0x01},
			baseOffset: 10,
			wantOffset: 12,
		},
		{
			name:       "truncated copy size operand",
			payload:    []byte{0x04, 0x04, 0xb0, 0x01},
			baseOffset: 10,
			wantOffset: 12,
		},
		{
			name:       "copy exceeds base bounds",
			payload:    []byte{0x04, 0x04, 0x91, 0x02, 0x04},
			baseOffset: 10,
			wantOffset: 12,
		},
		{
			name:       "copy exceeds result bounds",
			payload:    []byte{0x04, 0x02, 0x90, 0x04},
			baseOffset: 10,
			wantOffset: 12,
		},
		{
			name:       "produced fewer bytes than result size",
			payload:    []byte{0x04, 0x05, 0x01, 'a'},
			baseOffset: 10,
			wantOffset: 12,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, vErr := delta.ValidateWithoutBase(tc.payload, tc.baseOffset)
			var invErr *delta.InvalidError
			if !errors.Is(vErr, delta.ErrInvalid) || !errors.As(vErr, &invErr) {
				t.Fatalf("expected *InvalidError, got %v", vErr)
			}
			if invErr.Offset != tc.wantOffset {
				t.Fatalf("Offset = %d, want %d (reason: %s)", invErr.Offset, tc.wantOffset, invErr.Reason)
			}
			if bSz, _, _, iErr := delta.InspectSizes(tc.payload, tc.baseOffset); iErr == nil && bSz <= 64 {
				_, aErr := delta.Apply(make([]byte, bSz), tc.payload, tc.baseOffset, 0)
				var aInv *delta.InvalidError
				if !errors.As(aErr, &aInv) || aInv.Offset != invErr.Offset || aInv.Reason != invErr.Reason {
					t.Fatalf("Apply InvalidError = %+v, want Offset=%d Reason=%q", aInv, invErr.Offset, invErr.Reason)
				}
			}
		})
	}
}

func FuzzDeltaInspectValidateAndApply(f *testing.F) {
	f.Add(delta.Encode([]byte("hello world"), []byte("hello git world")), []byte("hello world"), uint64(16))
	f.Add([]byte{0x04, 0x05, 0x01, 'a'}, []byte("abcd"), uint64(0))
	f.Add([]byte{0x80, 0x80, 0x04, 0x80, 0x80, 0x04, 0x80}, []byte{}, uint64(100))

	f.Fuzz(func(t *testing.T, prog, base []byte, offset uint64) {
		if len(prog) > 1<<16 || len(base) > 1<<16 {
			return
		}
		bSz, rSz, vErr := delta.ValidateWithoutBase(prog, offset)
		if vErr == nil && bSz == uint64(len(base)) && rSz <= 1<<18 {
			out, aErr := delta.Apply(base, prog, offset, 1<<18)
			if aErr != nil || uint64(len(out)) != rSz {
				t.Fatalf("ValidateWithoutBase accepted (%d, %d) but Apply failed: %v (len=%d)", bSz, rSz, aErr, len(out))
			}
		} else {
			_, _ = delta.Apply(base, prog, offset, 1<<18)
		}
	})
}

func TestRapidValidateAndApplyAgreement(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		base := rapid.SliceOfN(rapid.Byte(), 0, 256).Draw(rt, "base")
		target := rapid.SliceOfN(rapid.Byte(), 0, 256).Draw(rt, "target")
		baseOff := rapid.Uint64Range(0, 4096).Draw(rt, "baseOff")

		d := delta.Encode(base, target)
		bSz, rSz, err := delta.ValidateWithoutBase(d, baseOff)
		if err != nil {
			rt.Fatalf("ValidateWithoutBase failed on valid delta: %v", err)
		}
		if bSz != uint64(len(base)) || rSz != uint64(len(target)) {
			rt.Fatalf("ValidateWithoutBase = (%d, %d), want (%d, %d)", bSz, rSz, len(base), len(target))
		}
		got, err := delta.Apply(base, d, baseOff, 0)
		if err != nil || !bytes.Equal(got, target) {
			rt.Fatalf("Apply mismatch: err=%v", err)
		}

		// Arbitrary fuzzed bytes: ValidateWithoutBase and Apply (when base matches bSz) must agree on validity.
		raw := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(rt, "raw")
		vbSz, vrSz, vErr := delta.ValidateWithoutBase(raw, baseOff)
		if vErr == nil && vbSz <= 1024 && vrSz <= 1024 {
			synthBase := make([]byte, vbSz)
			applied, aErr := delta.Apply(synthBase, raw, baseOff, 0)
			if aErr != nil || uint64(len(applied)) != vrSz {
				rt.Fatalf("ValidateWithoutBase succeeded (%d, %d) but Apply failed: %v (len=%d)", vbSz, vrSz, aErr, len(applied))
			}
		}
	})
}
