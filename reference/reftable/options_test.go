package reftable

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestWriterOptionsAndCompactionBounds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reftable-writer-options", "REQ-reftable-block-limit")

	if HeaderSizeForFormat(object.SHA1) != HeaderSizeV1 || HeaderSizeForFormat(object.SHA256) != HeaderSizeV2 {
		t.Fatal("unexpected HeaderSizeForFormat")
	}
	if f1, ok := FooterSizeForVersion(FormatVersionSHA1); !ok || f1 != FooterSizeV1 {
		t.Fatalf("FooterSizeForVersion(1) = (%d, %v)", f1, ok)
	}
	if f2, ok := FooterSizeForVersion(FormatVersionSHA256); !ok || f2 != FooterSizeV2 {
		t.Fatalf("FooterSizeForVersion(2) = (%d, %v)", f2, ok)
	}
	if _, ok := FooterSizeForVersion(3); ok {
		t.Fatal("FooterSizeForVersion(3) unexpectedly succeeded")
	}

	zeroOpts, err := ResolveWriterOptions(WriterOptions{})
	if err != nil {
		t.Fatalf("ResolveWriterOptions zero: %v", err)
	}
	if zeroOpts.BlockSize != DefaultBlockSize || zeroOpts.RestartInterval != DefaultRestartInterval || zeroOpts.WriteObjectIndex {
		t.Fatalf("unexpected zero options: %+v", zeroOpts)
	}

	defRaw := DefaultWriterOptions()
	if defRaw.BlockSize != DefaultBlockSize || defRaw.RestartInterval != DefaultRestartInterval || !defRaw.WriteObjectIndex {
		t.Fatalf("unexpected DefaultWriterOptions(): %+v", defRaw)
	}
	defOpts, err := ResolveWriterOptions(defRaw)
	if err != nil {
		t.Fatalf("ResolveWriterOptions(DefaultWriterOptions()): %v", err)
	}
	if defOpts.BlockSize != DefaultBlockSize || defOpts.RestartInterval != DefaultRestartInterval || !defOpts.WriteObjectIndex {
		t.Fatalf("unexpected resolved DefaultWriterOptions(): %+v", defOpts)
	}

	unalignedOpts, err := ResolveWriterOptions(WriterOptions{Unaligned: true})
	if err != nil || unalignedOpts.BlockSize != 0 {
		t.Fatalf("ResolveWriterOptions(Unaligned): (%+v, %v)", unalignedOpts, err)
	}

	badWriterOpts := []WriterOptions{
		{BlockSize: -1},
		{BlockSize: MaxBlockSize + 1},
		{BlockSize: 4096, Unaligned: true},
		{RestartInterval: -1},
		{RestartInterval: MaxRestartInterval + 1},
	}
	for _, bo := range badWriterOpts {
		if _, err := ResolveWriterOptions(bo); !errors.Is(err, ErrInvalidOptions) {
			t.Fatalf("ResolveWriterOptions(%+v) err = %v, want ErrInvalidOptions", bo, err)
		}
	}

	if f, err := ValidateCompactionFactor(0); err != nil || f != DefaultCompactionFactor {
		t.Fatalf("ValidateCompactionFactor(0) = (%d, %v)", f, err)
	}
	if _, err := ValidateCompactionFactor(-1); !errors.Is(err, ErrInvalidCompactionFactor) {
		t.Fatalf("ValidateCompactionFactor(-1) = %v, want ErrInvalidCompactionFactor", err)
	}
	if _, err := ValidateCompactionFactor(MaxCompactionFactor + 1); !errors.Is(err, ErrInvalidCompactionFactor) {
		t.Fatalf("ValidateCompactionFactor(256) = %v, want ErrInvalidCompactionFactor", err)
	}
	if f, err := ValidateCompactionOption(0); err != nil || f != DefaultCompactionFactor {
		t.Fatalf("ValidateCompactionOption(0) = (%d, %v)", f, err)
	}
	if _, err := ValidateCompactionOption(MaxCompactionFactor + 1); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("ValidateCompactionOption(256) = %v, want ErrInvalidOptions", err)
	}
}

func TestWriterOptionsRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		bs := rapid.IntRange(-10, MaxBlockSize+10).Draw(rt, "bs")
		unaligned := rapid.Bool().Draw(rt, "unaligned")
		ri := rapid.IntRange(-5, MaxRestartInterval+5).Draw(rt, "ri")
		writeObj := rapid.Bool().Draw(rt, "writeObj")

		res, err := ResolveWriterOptions(WriterOptions{
			BlockSize:        bs,
			Unaligned:        unaligned,
			RestartInterval:  ri,
			WriteObjectIndex: writeObj,
		})
		valid := bs >= 0 && bs <= MaxBlockSize && (!unaligned || bs == 0) && ri >= 0 && ri <= MaxRestartInterval
		if !valid {
			if !errors.Is(err, ErrInvalidOptions) {
				rt.Fatalf("expected ErrInvalidOptions, got %v", err)
			}
			return
		}
		if err != nil {
			rt.Fatalf("unexpected error: %v", err)
		}
		if res.WriteObjectIndex != writeObj {
			rt.Fatalf("resolved WriteObjectIndex = %v, want %v", res.WriteObjectIndex, writeObj)
		}
		if unaligned && res.BlockSize != 0 {
			rt.Fatalf("unaligned resolved BlockSize = %d, want 0", res.BlockSize)
		}
		if !unaligned && bs == 0 && res.BlockSize != DefaultBlockSize {
			rt.Fatalf("default resolved BlockSize = %d, want %d", res.BlockSize, DefaultBlockSize)
		}
		if ri == 0 && res.RestartInterval != DefaultRestartInterval {
			rt.Fatalf("default resolved RestartInterval = %d, want %d", res.RestartInterval, DefaultRestartInterval)
		}
	})
}
