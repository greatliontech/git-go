package quote_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/quote"
)

func TestSyntaxErrorFormattingAndMatching(t *testing.T) {
	t.Parallel()

	var nilErr *quote.SyntaxError
	if got := nilErr.Error(); got != "<nil>" {
		t.Fatalf("nil SyntaxError.Error() = %q, want <nil>", got)
	}
	if nilErr.Is(quote.ErrInvalidQuoted) {
		t.Fatal("nil SyntaxError matched ErrInvalidQuoted")
	}
	if errors.Is(nilErr, quote.ErrInvalidQuoted) {
		t.Fatal("errors.Is(nilErr, ErrInvalidQuoted) = true, want false")
	}

	if got := quote.ErrInvalidQuoted.Error(); got != "quote: invalid quoted string" {
		t.Fatalf("ErrInvalidQuoted.Error() = %q", got)
	}

	err := &quote.SyntaxError{
		Offset: 7,
		Reason: "truncated octal escape",
	}
	if !errors.Is(err, quote.ErrInvalidQuoted) {
		t.Fatal("expected SyntaxError to match ErrInvalidQuoted")
	}
	if msg := err.Error(); !strings.Contains(msg, "byte 7") || !strings.Contains(msg, "truncated octal escape") {
		t.Fatalf("unexpected SyntaxError.Error() = %q", msg)
	}

	bare := &quote.SyntaxError{Offset: 4}
	if msg := bare.Error(); !strings.Contains(msg, "byte 4") {
		t.Fatalf("unexpected bare SyntaxError.Error() = %q", msg)
	}
}
