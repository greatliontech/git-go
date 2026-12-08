package fsio

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
)

func TestErrBrokenFenceSentinel(t *testing.T) {
	t.Parallel()

	if ErrBrokenFence.Error() == "" {
		t.Fatal("empty ErrBrokenFence message")
	}
	wrapped := fmt.Errorf("wrap: %w", ErrBrokenFence)
	if !errors.Is(wrapped, ErrBrokenFence) {
		t.Fatalf("expected errors.Is(wrapped, ErrBrokenFence)")
	}
	for _, unrelated := range []error{
		os.ErrExist,
		os.ErrNotExist,
		os.ErrInvalid,
		context.Canceled,
		context.DeadlineExceeded,
		ErrDestinationDisplaced,
	} {
		if errors.Is(ErrBrokenFence, unrelated) {
			t.Fatalf("ErrBrokenFence falsely matched %v", unrelated)
		}
	}
	if ErrDestinationDisplaced.Error() == "" || !errors.Is(fmt.Errorf("w: %w", ErrDestinationDisplaced), ErrDestinationDisplaced) {
		t.Fatal("ErrDestinationDisplaced sentinel mismatch")
	}
}
