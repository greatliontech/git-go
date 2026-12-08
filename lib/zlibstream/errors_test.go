package zlibstream

import (
	"errors"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestErrorSentinelDistinctnessAndNilSafety(t *testing.T) {
	t.Parallel()

	sentinels := []ErrorKind{
		ErrInvalidLevel,
		ErrInvalidHeader,
		ErrPresetDictionary,
		ErrCorruptStream,
		ErrSizeMismatch,
		ErrTrailingBytes,
	}
	for i, a := range sentinels {
		if a.Error() == "" {
			t.Fatalf("sentinel %d has empty Error()", i)
		}
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Fatalf("sentinel %q falsely matched %q", a, b)
			}
		}
	}

	var nilLevel *InvalidLevelError
	if got := nilLevel.Error(); got != "<nil>" {
		t.Fatalf("nil InvalidLevelError.Error() = %q, want <nil>", got)
	}
	if errors.Is(nilLevel, ErrInvalidLevel) {
		t.Fatal("typed nil *InvalidLevelError must not match ErrInvalidLevel")
	}

	var nilHdr *HeaderError
	if got := nilHdr.Error(); got != "<nil>" {
		t.Fatalf("nil HeaderError.Error() = %q, want <nil>", got)
	}
	if errors.Is(nilHdr, ErrInvalidHeader) {
		t.Fatal("typed nil *HeaderError must not match ErrInvalidHeader")
	}

	var nilStream *StreamError
	if got := nilStream.Error(); got != "<nil>" {
		t.Fatalf("nil StreamError.Error() = %q, want <nil>", got)
	}
	if nilStream.Unwrap() != nil {
		t.Fatalf("nil StreamError.Unwrap() = %v, want nil", nilStream.Unwrap())
	}
	if errors.Is(nilStream, ErrCorruptStream) {
		t.Fatal("typed nil *StreamError must not match ErrCorruptStream")
	}

	var nilSize *SizeMismatchError
	if got := nilSize.Error(); got != "<nil>" {
		t.Fatalf("nil SizeMismatchError.Error() = %q, want <nil>", got)
	}
	if errors.Is(nilSize, ErrSizeMismatch) {
		t.Fatal("typed nil *SizeMismatchError must not match ErrSizeMismatch")
	}
}

func TestStructuredErrorsFormattingAndMatching(t *testing.T) {
	t.Parallel()

	lvlErr := &InvalidLevelError{Level: 42}
	if !errors.Is(lvlErr, ErrInvalidLevel) || errors.Is(lvlErr, ErrInvalidHeader) {
		t.Fatalf("unexpected InvalidLevelError matching: %v", lvlErr)
	}
	if !strings.Contains(lvlErr.Error(), "42") {
		t.Fatalf("InvalidLevelError.Error() = %q, missing level", lvlErr.Error())
	}

	truncHdr := &HeaderError{Kind: ErrInvalidHeader, Offset: 1, Truncated: true, Reason: "truncated 2-byte zlib header"}
	if !errors.Is(truncHdr, ErrInvalidHeader) || errors.Is(truncHdr, ErrPresetDictionary) {
		t.Fatalf("unexpected truncated HeaderError matching: %v", truncHdr)
	}
	if !strings.Contains(truncHdr.Error(), "offset 1") || !strings.Contains(truncHdr.Error(), "truncated") {
		t.Fatalf("unexpected truncated HeaderError.Error() = %q", truncHdr.Error())
	}

	dictHdr := &HeaderError{Kind: ErrPresetDictionary, Header: [2]byte{0x78, 0xbb}, Reason: "preset dictionary (FDICT) not allowed"}
	if !errors.Is(dictHdr, ErrPresetDictionary) || errors.Is(dictHdr, ErrInvalidHeader) {
		t.Fatalf("unexpected FDICT HeaderError matching: %v", dictHdr)
	}
	if !strings.Contains(dictHdr.Error(), "0x78") || !strings.Contains(dictHdr.Error(), "0xbb") {
		t.Fatalf("unexpected FDICT HeaderError.Error() = %q", dictHdr.Error())
	}

	cause := errors.New("bad checksum")
	corruptErr := &StreamError{Kind: ErrCorruptStream, Reason: "invalid Adler-32", Cause: cause}
	if !errors.Is(corruptErr, ErrCorruptStream) || !errors.Is(corruptErr, cause) || errors.Is(corruptErr, ErrTrailingBytes) {
		t.Fatalf("unexpected StreamError matching: %v", corruptErr)
	}
	if !strings.Contains(corruptErr.Error(), "invalid Adler-32") || !strings.Contains(corruptErr.Error(), "bad checksum") {
		t.Fatalf("unexpected StreamError.Error() = %q", corruptErr.Error())
	}

	sameReasonErr := &StreamError{Kind: ErrCorruptStream, Reason: cause.Error(), Cause: cause}
	if strings.Count(sameReasonErr.Error(), "bad checksum") != 1 {
		t.Fatalf("expected deduplicated reason/cause in %q", sameReasonErr.Error())
	}

	trailErr := &StreamError{Kind: ErrTrailingBytes, Reason: "2 trailing bytes"}
	if !errors.Is(trailErr, ErrTrailingBytes) || errors.Is(trailErr, ErrCorruptStream) {
		t.Fatalf("unexpected trailing StreamError matching: %v", trailErr)
	}

	for _, hdrExtra := range []*HeaderError{
		{Kind: ErrInvalidHeader, Offset: 0, Truncated: true},
		{Header: [2]byte{0x01, 0x02}},
	} {
		if hdrExtra.Error() == "" || hdrExtra.Error() == "<nil>" {
			t.Fatalf("unexpected HeaderError.Error() = %q", hdrExtra.Error())
		}
	}
	for _, stExtra := range []*StreamError{
		{Kind: ErrCorruptStream, Cause: cause},
		{},
	} {
		if stExtra.Error() == "" || stExtra.Error() == "<nil>" {
			t.Fatalf("unexpected StreamError.Error() = %q", stExtra.Error())
		}
	}

	for _, sm := range []*SizeMismatchError{
		{Declared: 10, Actual: 4, Truncated: true},
		{Declared: 10, Actual: 11, Exceeded: true},
		{Declared: 99, Overflow: true},
		{Declared: 10, Actual: 8},
	} {
		if !errors.Is(sm, ErrSizeMismatch) || errors.Is(sm, ErrCorruptStream) {
			t.Fatalf("unexpected SizeMismatchError matching for %+v", sm)
		}
		if sm.Error() == "" || sm.Error() == "<nil>" {
			t.Fatalf("unexpected SizeMismatchError.Error() = %q", sm.Error())
		}
	}
}

func TestErrorProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		lvl := rapid.Int().Draw(t, "level")
		e := &InvalidLevelError{Level: lvl}
		if !errors.Is(e, ErrInvalidLevel) {
			t.Fatalf("InvalidLevelError(%d) did not match ErrInvalidLevel", lvl)
		}
		if e.Error() == "" {
			t.Fatal("empty InvalidLevelError message")
		}
	})
}
