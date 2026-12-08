package pathspec_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorsDistinctAndStructuredData(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-errors-distinct", "REQ-pathspec-parse-error-data")

	if errors.Is(pathspec.ErrInvalidPathspec, diff.ErrOutsideRoot) ||
		errors.Is(pathspec.ErrInvalidPathspec, attr.ErrUnavailable) ||
		errors.Is(diff.ErrOutsideRoot, attr.ErrUnavailable) {
		t.Fatalf("error sentinels must be distinct from each other and attr.ErrUnavailable")
	}
	if got := pathspec.ErrInvalidPathspec.Error(); got != "pathspec: invalid pathspec" {
		t.Fatalf("ErrInvalidPathspec.Error() = %q", got)
	}

	cause := errors.New("underlying cause")
	invErr := &pathspec.InvalidPathspecError{
		Item:   ":(bogus)foo",
		Value:  "bogus",
		Detail: "unknown long pathspec magic \"bogus\"",
		Err:    cause,
	}
	if !errors.Is(invErr, pathspec.ErrInvalidPathspec) {
		t.Fatalf("InvalidPathspecError must match ErrInvalidPathspec")
	}
	if errors.Is(invErr, attr.ErrUnavailable) || errors.Is(invErr, diff.ErrOutsideRoot) {
		t.Fatalf("InvalidPathspecError must not match other error sentinels")
	}
	if !errors.Is(invErr, cause) {
		t.Fatalf("InvalidPathspecError must unwrap Err")
	}
	if !strings.Contains(invErr.Error(), ":(bogus)foo") || !strings.Contains(invErr.Error(), "bogus") {
		t.Fatalf("InvalidPathspecError.Error() = %q, want item and value", invErr.Error())
	}

	invSame := &pathspec.InvalidPathspecError{
		Item:   "foo",
		Value:  "foo",
		Detail: "bad item",
	}
	if !strings.Contains(invSame.Error(), `"foo": bad item`) {
		t.Fatalf("InvalidPathspecError.Error() = %q", invSame.Error())
	}
	invNoItem := &pathspec.InvalidPathspecError{
		Detail: "missing item",
	}
	if invNoItem.Error() != "pathspec: invalid pathspec: missing item" {
		t.Fatalf("InvalidPathspecError.Error() = %q", invNoItem.Error())
	}
	var nilInv *pathspec.InvalidPathspecError
	if nilInv.Kind() != "" || nilInv.Error() != "<nil>" || nilInv.Is(pathspec.ErrInvalidPathspec) || nilInv.Unwrap() != nil || invNoItem.Kind() != pathspec.ErrInvalidPathspec {
		t.Fatalf("nil InvalidPathspecError behavior mismatch")
	}

	outErr := &diff.OutsideRootError{
		Path:   "../escape",
		Detail: "contains '..'",
	}
	if !errors.Is(outErr, diff.ErrOutsideRoot) {
		t.Fatalf("OutsideRootError must match diff.ErrOutsideRoot")
	}
	if errors.Is(outErr, pathspec.ErrInvalidPathspec) || errors.Is(outErr, attr.ErrUnavailable) {
		t.Fatalf("OutsideRootError must not match other error sentinels")
	}
}

func TestRapidErrorFormattingAndDistinctness(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		item := rapid.String().Draw(t, "item")
		value := rapid.String().Draw(t, "value")
		detail := rapid.String().Draw(t, "detail")

		inv := &pathspec.InvalidPathspecError{Item: item, Value: value, Detail: detail}
		out := &diff.OutsideRootError{Path: item, Detail: detail}

		if !errors.Is(inv, pathspec.ErrInvalidPathspec) || errors.Is(inv, diff.ErrOutsideRoot) {
			t.Fatal("InvalidPathspecError sentinel mismatch")
		}
		if !errors.Is(out, diff.ErrOutsideRoot) || errors.Is(out, pathspec.ErrInvalidPathspec) {
			t.Fatal("OutsideRootError sentinel mismatch")
		}
		if inv.Error() == "" || out.Error() == "" {
			t.Fatal("formatted error strings must be non-empty")
		}
	})
}
