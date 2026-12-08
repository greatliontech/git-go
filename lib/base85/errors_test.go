package base85_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/base85"
)

func TestErrorsFormattingAndMatching(t *testing.T) {
	t.Parallel()

	var nilLenErr *base85.ChunkLengthError
	if got := nilLenErr.Error(); got != "<nil>" {
		t.Fatalf("nil ChunkLengthError.Error() = %q, want <nil>", got)
	}
	if nilLenErr.Is(base85.ErrInvalidChunkLength) || errors.Is(nilLenErr, base85.ErrInvalidChunkLength) {
		t.Fatal("nil ChunkLengthError matched ErrInvalidChunkLength")
	}

	var nilCorrErr *base85.CorruptError
	if got := nilCorrErr.Error(); got != "<nil>" {
		t.Fatalf("nil CorruptError.Error() = %q, want <nil>", got)
	}
	if nilCorrErr.Is(base85.ErrInvalidBase85) || errors.Is(nilCorrErr, base85.ErrInvalidBase85) {
		t.Fatal("nil CorruptError matched ErrInvalidBase85")
	}

	if got := base85.ErrInvalidChunkLength.Error(); got != "base85: invalid chunk length" {
		t.Fatalf("ErrInvalidChunkLength.Error() = %q", got)
	}
	if got := base85.ErrInvalidBase85.Error(); got != "base85: invalid base85 data" {
		t.Fatalf("ErrInvalidBase85.Error() = %q", got)
	}

	lenErr := &base85.ChunkLengthError{Length: 53}
	if !errors.Is(lenErr, base85.ErrInvalidChunkLength) {
		t.Fatal("expected ChunkLengthError to match ErrInvalidChunkLength")
	}
	if errors.Is(lenErr, base85.ErrInvalidBase85) {
		t.Fatal("ChunkLengthError unexpectedly matched ErrInvalidBase85")
	}
	if msg := lenErr.Error(); !strings.Contains(msg, "53") {
		t.Fatalf("unexpected ChunkLengthError.Error() = %q", msg)
	}

	corrWithLine := &base85.CorruptError{Line: 3, Offset: 5, Reason: "bad digit"}
	if !errors.Is(corrWithLine, base85.ErrInvalidBase85) {
		t.Fatal("expected CorruptError to match ErrInvalidBase85")
	}
	if errors.Is(corrWithLine, base85.ErrInvalidChunkLength) {
		t.Fatal("CorruptError unexpectedly matched ErrInvalidChunkLength")
	}
	if msg := corrWithLine.Error(); !strings.Contains(msg, "line 3") || !strings.Contains(msg, "byte 5") || !strings.Contains(msg, "bad digit") {
		t.Fatalf("unexpected corrWithLine.Error() = %q", msg)
	}

	corrLineBare := &base85.CorruptError{Line: 2, Offset: 1}
	if msg := corrLineBare.Error(); !strings.Contains(msg, "line 2") || !strings.Contains(msg, "byte 1") {
		t.Fatalf("unexpected corrLineBare.Error() = %q", msg)
	}

	corrNoLine := &base85.CorruptError{Offset: 4, Reason: "overflow"}
	if msg := corrNoLine.Error(); strings.Contains(msg, "line ") || !strings.Contains(msg, "byte 4") {
		t.Fatalf("unexpected corrNoLine.Error() = %q", msg)
	}

	corrBare := &base85.CorruptError{Offset: 0}
	if msg := corrBare.Error(); !strings.Contains(msg, "byte 0") {
		t.Fatalf("unexpected corrBare.Error() = %q", msg)
	}
}
