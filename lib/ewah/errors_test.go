package ewah

import (
	"errors"
	"strings"
	"testing"
)

func TestCorruptErrorFormattingAndMatching(t *testing.T) {
	t.Parallel()

	var nilErr *CorruptError
	if got := nilErr.Error(); got != "<nil>" {
		t.Fatalf("nil CorruptError.Error() = %q, want <nil>", got)
	}
	if nilErr.Unwrap() != nil {
		t.Fatalf("nil CorruptError.Unwrap() = %v, want nil", nilErr.Unwrap())
	}
	if errors.Is(nilErr, ErrCorrupt) {
		t.Fatal("typed-nil *CorruptError matched ErrCorrupt")
	}

	cause := errors.New("underlying cause")
	err := &CorruptError{
		Offset: 12,
		Reason: "bad RLW index",
		Cause:  cause,
	}
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected errors.Is(err, ErrCorrupt)")
	}
	if !errors.Is(err, cause) {
		t.Fatalf("expected errors.Is(err, cause)")
	}
	if !strings.Contains(err.Error(), "at byte 12") || !strings.Contains(err.Error(), "bad RLW index") || !strings.Contains(err.Error(), "underlying cause") {
		t.Fatalf("unexpected Error() string: %q", err.Error())
	}

	noCause := &CorruptError{Offset: 4, Reason: "truncated"}
	if strings.Contains(noCause.Error(), ": <nil>") {
		t.Fatalf("unexpected nil cause suffix in %q", noCause.Error())
	}
	if ErrCorrupt.Error() != "ewah: corrupt bitmap" {
		t.Fatalf("ErrCorrupt.Error() = %q", ErrCorrupt.Error())
	}
}
