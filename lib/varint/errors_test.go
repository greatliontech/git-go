package varint_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/varint"
)

func TestDecodeErrorFormattingAndMatching(t *testing.T) {
	t.Parallel()

	var nilErr *varint.DecodeError
	if got := nilErr.Error(); got != "<nil>" {
		t.Fatalf("nil DecodeError.Error() = %q, want <nil>", got)
	}
	if nilErr.Is(varint.ErrTruncated) {
		t.Fatal("nil DecodeError matched ErrTruncated")
	}
	if errors.Is(nilErr, varint.ErrOverflow) {
		t.Fatal("errors.Is(nilErr, ErrOverflow) = true, want false")
	}

	if got := varint.ErrTruncated.Error(); got != "varint: truncated input" {
		t.Fatalf("ErrTruncated.Error() = %q", got)
	}
	if got := varint.ErrOverflow.Error(); got != "varint: uint64 overflow" {
		t.Fatalf("ErrOverflow.Error() = %q", got)
	}

	truncErr := &varint.DecodeError{
		Offset: 3,
		Kind:   varint.ErrTruncated,
		Reason: "truncated varint continuation",
	}
	if !errors.Is(truncErr, varint.ErrTruncated) {
		t.Fatal("expected truncErr to match ErrTruncated")
	}
	if errors.Is(truncErr, varint.ErrOverflow) {
		t.Fatal("truncErr unexpectedly matched ErrOverflow")
	}
	if msg := truncErr.Error(); !strings.Contains(msg, "byte 3") || !strings.Contains(msg, "truncated varint continuation") {
		t.Fatalf("unexpected truncErr.Error() = %q", msg)
	}

	ovfErr := &varint.DecodeError{
		Offset: 0,
		Kind:   varint.ErrOverflow,
	}
	if !errors.Is(ovfErr, varint.ErrOverflow) {
		t.Fatal("expected ovfErr to match ErrOverflow")
	}
	if msg := ovfErr.Error(); !strings.Contains(msg, "varint: uint64 overflow") {
		t.Fatalf("unexpected ovfErr.Error() = %q", msg)
	}

	zeroKind := &varint.DecodeError{Offset: 1, Reason: "custom"}
	if zeroKind.Is(varint.ErrorKind("")) {
		t.Fatal("empty Kind unexpectedly matched empty ErrorKind")
	}
	if msg := zeroKind.Error(); !strings.Contains(msg, "custom") {
		t.Fatalf("unexpected zeroKind.Error() = %q", msg)
	}
	bare := &varint.DecodeError{Offset: 2}
	if msg := bare.Error(); !strings.Contains(msg, "byte 2") {
		t.Fatalf("unexpected bare.Error() = %q", msg)
	}
}
