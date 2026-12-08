package midx_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"pgregory.net/rapid"
)

func TestDefaultCandidateWriteOptions(t *testing.T) {
	t.Parallel()

	var zero midx.CandidateWriteOptions
	if zero.Incremental || zero.WriteReverseIndex || zero.WriteBitmap || zero.Compact || zero.Geometric || zero.GeometricSplitFactor != 0 || zero.NewLayerThreshold != 0 {
		t.Fatalf("zero-value CandidateWriteOptions must have literal false/0 fields, got %+v", zero)
	}

	def := midx.DefaultCandidateWriteOptions()
	if def.GeometricSplitFactor != 2 || def.NewLayerThreshold != 8 {
		t.Fatalf("DefaultCandidateWriteOptions() = %+v, want splitFactor=2 threshold=8", def)
	}

	sf, nlt, err := midx.ValidateCandidateWriteOptions(zero, "")
	if err != nil {
		t.Fatalf("ValidateCandidateWriteOptions(zero) unexpected error: %v", err)
	}
	if sf != 2 || nlt != 8 {
		t.Fatalf("ValidateCandidateWriteOptions(zero) = (%d, %d), want (2, 8)", sf, nlt)
	}
}

func TestValidateCandidateWriteOptionsBoundariesAndPrecedence(t *testing.T) {
	t.Parallel()

	nopLock := io.NopCloser(nil)
	sf, nlt, err := midx.ValidateCandidateWriteOptions(midx.CandidateWriteOptions{
		GeometricSplitFactor: 3,
		NewLayerThreshold:    12,
		Compact:              true,
		CompactFrom:          1,
		CompactTo:            3,
		WriteBitmap:          true,
		BitmapWriter: func(context.Context, *midx.Decoded, []uint32) ([]byte, error) {
			return []byte("bm"), nil
		},
		SuppliedMIDXLock: nopLock,
	}, "custom/subject")
	if err != nil || sf != 3 || nlt != 12 {
		t.Fatalf("valid options returned (%d, %d, %v), want (3, 12, nil)", sf, nlt, err)
	}

	cases := []struct {
		name      string
		opts      midx.CandidateWriteOptions
		subject   string
		wantField string
		wantCap   string
	}{
		{
			name:      "negative MaintWaitBound",
			opts:      midx.CandidateWriteOptions{MaintWaitBound: -time.Millisecond},
			wantField: "MaintWaitBound",
		},
		{
			name:      "negative LockWaitBound",
			opts:      midx.CandidateWriteOptions{LockWaitBound: -time.Second},
			wantField: "LockWaitBound",
		},
		{
			name:      "splitFactor 1",
			opts:      midx.CandidateWriteOptions{GeometricSplitFactor: 1},
			wantField: "GeometricSplitFactor",
		},
		{
			name:      "splitFactor negative",
			opts:      midx.CandidateWriteOptions{GeometricSplitFactor: -2},
			wantField: "GeometricSplitFactor",
		},
		{
			name:      "negative threshold",
			opts:      midx.CandidateWriteOptions{NewLayerThreshold: -1},
			wantField: "NewLayerThreshold",
		},
		{
			name:      "compact negative start",
			opts:      midx.CandidateWriteOptions{Compact: true, CompactFrom: -1, CompactTo: 0},
			wantField: "CompactRange",
		},
		{
			name:      "compact inverted range",
			opts:      midx.CandidateWriteOptions{Compact: true, CompactFrom: 3, CompactTo: 2},
			wantField: "CompactRange",
		},
		{
			name:    "write bitmap without generator",
			opts:    midx.CandidateWriteOptions{WriteBitmap: true},
			subject: "custom-midx",
			wantCap: "BitmapGenerator",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := midx.ValidateCandidateWriteOptions(tc.opts, tc.subject)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if tc.wantCap != "" {
				if !errors.Is(err, object.ErrCapabilityUnavailable) {
					t.Fatalf("expected ErrCapabilityUnavailable, got %v", err)
				}
				var capErr *object.CapabilityUnavailableError
				if !errors.As(err, &capErr) || capErr.Capability != tc.wantCap || capErr.Subject != tc.subject {
					t.Fatalf("unexpected CapabilityUnavailableError: %+v", capErr)
				}
				return
			}
			if !errors.Is(err, midx.ErrInvalidOptions) {
				t.Fatalf("expected ErrInvalidMIDXOptions, got %v", err)
			}
			var optErr *midx.InvalidOptionsError
			if !errors.As(err, &optErr) || optErr.Field != tc.wantField {
				t.Fatalf("got %+v, want field %q", optErr, tc.wantField)
			}
		})
	}
}

func TestValidateCandidateWriteOptionsProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		maintWait := time.Duration(rapid.Int64Range(-10, 100).Draw(rt, "maintWait"))
		lockWait := time.Duration(rapid.Int64Range(-10, 100).Draw(rt, "lockWait"))
		sf := rapid.IntRange(-3, 8).Draw(rt, "sf")
		nlt := rapid.IntRange(-3, 16).Draw(rt, "nlt")
		compact := rapid.Bool().Draw(rt, "compact")
		cFrom := rapid.IntRange(-2, 5).Draw(rt, "cFrom")
		cTo := rapid.IntRange(-2, 5).Draw(rt, "cTo")
		writeBM := rapid.Bool().Draw(rt, "writeBM")
		hasBM := rapid.Bool().Draw(rt, "hasBM")

		opts := midx.CandidateWriteOptions{
			MaintWaitBound:       maintWait,
			LockWaitBound:        lockWait,
			GeometricSplitFactor: sf,
			NewLayerThreshold:    nlt,
			Compact:              compact,
			CompactFrom:          cFrom,
			CompactTo:            cTo,
			WriteBitmap:          writeBM,
		}
		if hasBM {
			opts.BitmapWriter = func(context.Context, *midx.Decoded, []uint32) ([]byte, error) {
				return nil, nil
			}
		}

		effSF := sf
		if effSF == 0 {
			effSF = 2
		}
		effNLT := nlt
		if effNLT == 0 {
			effNLT = 8
		}
		wantValid := maintWait >= 0 &&
			lockWait >= 0 &&
			effSF >= 2 &&
			effNLT >= 1 &&
			(!compact || (cFrom >= 0 && cTo >= cFrom)) &&
			(!writeBM || hasBM)

		gotSF, gotNLT, err := midx.ValidateCandidateWriteOptions(opts, "")
		if wantValid {
			if err != nil {
				rt.Fatalf("unexpected error for valid options %+v: %v", opts, err)
			}
			if gotSF != effSF || gotNLT != effNLT {
				rt.Fatalf("got (%d, %d), want (%d, %d)", gotSF, gotNLT, effSF, effNLT)
			}
		} else if err == nil {
			rt.Fatalf("expected error for invalid options %+v, got nil", opts)
		}
	})
}
