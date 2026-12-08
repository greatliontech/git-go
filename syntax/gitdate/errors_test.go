package gitdate_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"pgregory.net/rapid"
)

func TestInvalidDateErrorAndSentinel(t *testing.T) {
	t.Parallel()

	if got := gitdate.ErrInvalidDate.Error(); got != "gitdate: invalid date" {
		t.Fatalf("ErrInvalidDate.Error() = %q, want %q", got, "gitdate: invalid date")
	}

	otherSentinels := []error{
		object.ErrTimeOutOfRange,
		object.ErrInvalidObject,
		object.ErrMalformedObject,
		errors.New("gitdate: invalid date"),
	}
	for _, other := range otherSentinels {
		if errors.Is(gitdate.ErrInvalidDate, other) {
			t.Fatalf("ErrInvalidDate must not match %v", other)
		}
	}

	full := &gitdate.InvalidDateError{
		Input:  "not-a-date",
		Reason: "invalid date format",
	}
	if !errors.Is(full, gitdate.ErrInvalidDate) {
		t.Fatalf("InvalidDateError must match ErrInvalidDate")
	}
	for _, other := range otherSentinels {
		if errors.Is(full, other) {
			t.Fatalf("InvalidDateError must not match %v", other)
		}
	}
	if want := `gitdate: invalid date "not-a-date": invalid date format`; full.Error() != want {
		t.Fatalf("full.Error() = %q, want %q", full.Error(), want)
	}

	inputOnly := &gitdate.InvalidDateError{Input: "bad"}
	if want := `gitdate: invalid date "bad"`; inputOnly.Error() != want {
		t.Fatalf("inputOnly.Error() = %q, want %q", inputOnly.Error(), want)
	}

	reasonOnly := &gitdate.InvalidDateError{Reason: "empty date value"}
	if want := "gitdate: invalid date: empty date value"; reasonOnly.Error() != want {
		t.Fatalf("reasonOnly.Error() = %q, want %q", reasonOnly.Error(), want)
	}

	empty := &gitdate.InvalidDateError{}
	if want := "gitdate: invalid date"; empty.Error() != want {
		t.Fatalf("empty.Error() = %q, want %q", empty.Error(), want)
	}

	var nilErr *gitdate.InvalidDateError
	if got := nilErr.Error(); got != "<nil>" {
		t.Fatalf("nil InvalidDateError.Error() = %q, want \"<nil>\"", got)
	}
	if nilErr.Is(gitdate.ErrInvalidDate) {
		t.Fatalf("nil InvalidDateError.Is(ErrInvalidDate) = true, want false")
	}
	var boxedNil error = nilErr
	if errors.Is(boxedNil, gitdate.ErrInvalidDate) {
		t.Fatalf("errors.Is(typed-nil *InvalidDateError, ErrInvalidDate) = true, want false")
	}
}

func TestInvalidDateErrorRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		input := rapid.String().Draw(t, "input")
		reason := rapid.String().Draw(t, "reason")

		err := &gitdate.InvalidDateError{Input: input, Reason: reason}
		if !errors.Is(err, gitdate.ErrInvalidDate) {
			t.Fatal("InvalidDateError must match ErrInvalidDate")
		}
		if errors.Is(err, object.ErrTimeOutOfRange) {
			t.Fatal("InvalidDateError must not match object.ErrTimeOutOfRange")
		}
		msg := err.Error()
		if !strings.HasPrefix(msg, "gitdate: invalid date") {
			t.Fatalf("Error() = %q missing prefix", msg)
		}
		if reason != "" && !strings.Contains(msg, reason) {
			t.Fatalf("Error() = %q missing reason %q", msg, reason)
		}
	})
}
