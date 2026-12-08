package attr_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorKindsAndStructuredErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-attribute-missing",
		"REQ-pathspec-attribute-failure",
		"REQ-pathspec-errors-distinct",
		"REQ-worktree-rules-attr-outcomes",
		"REQ-worktree-rules-attr-unavailable",
		"REQ-worktree-rules-name-kind",
		"REQ-worktree-rules-name-data",
	)

	if attr.ErrUnavailable.Error() != "attr: attribute rules unavailable" || attr.ErrUnavailable.String() != attr.ErrUnavailable.Error() {
		t.Fatalf("ErrUnavailable.Error()/String() = %q / %q", attr.ErrUnavailable.Error(), attr.ErrUnavailable.String())
	}
	if attr.ErrInvalidName.Error() != "attr: invalid attribute name" {
		t.Fatalf("ErrInvalidName.Error() = %q", attr.ErrInvalidName.Error())
	}
	if errors.Is(attr.ErrInvalidName, attr.ErrUnavailable) ||
		errors.Is(attr.ErrUnavailable, attr.ErrInvalidName) ||
		errors.Is(attr.ErrInvalidName, worktree.ErrOutsideRoot) ||
		errors.Is(attr.ErrInvalidName, context.Canceled) {
		t.Fatal("expected ErrInvalidName and ErrUnavailable to be distinct from all other error kinds")
	}

	var nilUnavail *attr.UnavailableError
	if nilUnavail.Error() != string(attr.ErrUnavailable) {
		t.Fatalf("nil UnavailableError.Error() = %q", nilUnavail.Error())
	}
	if nilUnavail.Is(attr.ErrUnavailable) {
		t.Fatal("nil UnavailableError.Is(ErrUnavailable) = true, want false")
	}
	if nilUnavail.Unwrap() != nil {
		t.Fatal("nil UnavailableError.Unwrap() != nil")
	}
	if nilUnavail.Kind() != "" || (&attr.UnavailableError{}).Kind() != attr.ErrUnavailable {
		t.Fatalf("UnavailableError.Kind() = (%q, %q), want (\"\", %q)", nilUnavail.Kind(), (&attr.UnavailableError{}).Kind(), attr.ErrUnavailable)
	}

	var nilInvalid *attr.InvalidNameError
	if nilInvalid.Error() != string(attr.ErrInvalidName) {
		t.Fatalf("nil InvalidNameError.Error() = %q", nilInvalid.Error())
	}
	if nilInvalid.Is(attr.ErrInvalidName) {
		t.Fatal("nil InvalidNameError.Is(ErrInvalidName) = true, want false")
	}
	if nilInvalid.Kind() != "" || (&attr.InvalidNameError{Name: "x"}).Kind() != attr.ErrInvalidName {
		t.Fatalf("InvalidNameError.Kind() = (%q, %q), want (\"\", %q)", nilInvalid.Kind(), (&attr.InvalidNameError{Name: "x"}).Kind(), attr.ErrInvalidName)
	}

	cause := errors.New("disk read error")
	u1 := &attr.UnavailableError{Path: "src/app.go", Attr: "diff", Detail: "reader failed", Err: cause}
	if !errors.Is(u1, attr.ErrUnavailable) || !errors.Is(u1, cause) || errors.Is(u1, attr.ErrInvalidName) {
		t.Fatalf("u1 errors.Is mismatch: %v", u1)
	}
	if !strings.Contains(u1.Error(), `"src/app.go"`) || !strings.Contains(u1.Error(), "reader failed") || !strings.Contains(u1.Error(), "disk read error") {
		t.Fatalf("u1.Error() = %q", u1.Error())
	}

	u2 := &attr.UnavailableError{Path: "src/app.go", Attr: "text", Source: "info/attributes", Detail: "read failed", Err: cause}
	if !strings.Contains(u2.Error(), `(source "info/attributes")`) || !strings.Contains(u2.Error(), "disk read error") {
		t.Fatalf("u2.Error() = %q", u2.Error())
	}

	u3 := &attr.UnavailableError{Path: "src/app.go", Source: ".gitattributes", Detail: "unavailable"}
	if !strings.Contains(u3.Error(), `(source ".gitattributes")`) {
		t.Fatalf("u3.Error() = %q", u3.Error())
	}

	u4 := &attr.UnavailableError{Source: "config", Detail: "bad option", Err: cause}
	if !strings.Contains(u4.Error(), `(source "config")`) || !strings.Contains(u4.Error(), "disk read error") {
		t.Fatalf("u4.Error() = %q", u4.Error())
	}

	u5 := &attr.UnavailableError{Detail: "invalid direction"}
	if u5.Error() != "attr: attribute rules unavailable: invalid direction" {
		t.Fatalf("u5.Error() = %q", u5.Error())
	}

	u6 := &attr.UnavailableError{}
	if u6.Error() != string(attr.ErrUnavailable) {
		t.Fatalf("u6.Error() = %q", u6.Error())
	}

	invA := attr.InvalidNameError{Name: "-leading"}
	invB := attr.InvalidNameError{Name: "-leading"}
	if invA != invB {
		t.Fatal("InvalidNameError values must be comparable")
	}
	if !errors.Is(&invA, attr.ErrInvalidName) || errors.Is(&invA, attr.ErrUnavailable) {
		t.Fatalf("InvalidNameError Is mismatch: %v", &invA)
	}
	if !strings.Contains((&invA).Error(), `"-leading"`) {
		t.Fatalf("InvalidNameError.Error() = %q", (&invA).Error())
	}
}

func TestRapidErrorProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-attr-unavailable",
		"REQ-worktree-rules-name-kind",
		"REQ-worktree-rules-name-data",
	)

	rapid.Check(t, func(rt *rapid.T) {
		path := rapid.String().Draw(rt, "path")
		attrName := rapid.String().Draw(rt, "attrName")
		src := rapid.String().Draw(rt, "source")
		detail := rapid.String().Draw(rt, "detail")
		hasCause := rapid.Bool().Draw(rt, "hasCause")

		var cause error
		if hasCause {
			cause = errors.New("underlying cause")
		}
		ue := &attr.UnavailableError{
			Path:   path,
			Attr:   attrName,
			Source: src,
			Detail: detail,
			Err:    cause,
		}
		if !errors.Is(ue, attr.ErrUnavailable) {
			rt.Fatal("UnavailableError must match ErrUnavailable")
		}
		if errors.Is(ue, attr.ErrInvalidName) {
			rt.Fatal("UnavailableError must not match ErrInvalidName")
		}
		if hasCause && !errors.Is(ue, cause) {
			rt.Fatal("UnavailableError must unwrap cause")
		}
		if src != "" && !strings.Contains(ue.Error(), "source ") {
			rt.Fatalf("UnavailableError.Error() %q missing source %q", ue.Error(), src)
		}

		badName := rapid.String().Draw(rt, "badName")
		ie := &attr.InvalidNameError{Name: badName}
		if !errors.Is(ie, attr.ErrInvalidName) || errors.Is(ie, attr.ErrUnavailable) {
			rt.Fatalf("InvalidNameError Is mismatch for %q", badName)
		}
		var gotIE *attr.InvalidNameError
		if !errors.As(ie, &gotIE) || gotIE.Name != badName {
			rt.Fatalf("errors.As(InvalidNameError) = %+v, want Name=%q", gotIE, badName)
		}
	})
}
