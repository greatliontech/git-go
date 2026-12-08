package pathspec_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestValidateTreePath(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-path-first")

	if err := pathspec.ValidateTreePath("", true); err != nil {
		t.Fatalf("ValidateTreePath(\"\", true) unexpected error: %v", err)
	}
	if err := pathspec.ValidateTreePath("a/b/c.txt", false); err != nil {
		t.Fatalf("ValidateTreePath(\"a/b/c.txt\", false) unexpected error: %v", err)
	}

	invalidCases := []struct {
		name string
		path string
	}{
		{name: "empty disallowed", path: ""},
		{name: "leading slash", path: "/a/b"},
		{name: "trailing slash", path: "a/b/"},
		{name: "double slash", path: "a//b"},
		{name: "dot component", path: "a/./b"},
		{name: "dotdot component", path: "a/../b"},
		{name: "leading dotdot", path: ".."},
		{name: "nul byte", path: "a/\x00b"},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := pathspec.ValidateTreePath(tc.path, false)
			if !errors.Is(err, diff.ErrOutsideRoot) {
				t.Fatalf("ValidateTreePath(%q, false) = %v, want diff.ErrOutsideRoot", tc.path, err)
			}
			var outErr *diff.OutsideRootError
			if !errors.As(err, &outErr) || outErr.Path != tc.path {
				t.Fatalf("ValidateTreePath(%q, false) error = %#v, want *diff.OutsideRootError with Path=%q", tc.path, err, tc.path)
			}
		})
	}
}

func TestNormalizePrefix(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-prefix",
		"REQ-pathspec-parse-errors",
		"REQ-pathspec-parse-error-data",
	)

	valid := []struct {
		raw  string
		want string
	}{
		{raw: "", want: ""},
		{raw: ".", want: ""},
		{raw: "./", want: ""},
		{raw: "sub", want: "sub/"},
		{raw: "sub/", want: "sub/"},
		{raw: "a/b/../c/./", want: "a/c/"},
		{raw: "a/..", want: ""},
	}
	for _, tc := range valid {
		got, err := pathspec.NormalizePrefix(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("NormalizePrefix(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}

	invalid := []struct {
		raw       string
		wantItem  string
		wantValue string
	}{
		{raw: "/abs", wantItem: "/abs", wantValue: "/abs"},
		{raw: "p\x00q", wantItem: "p\x00q", wantValue: "\x00"},
		{raw: "..", wantItem: "..", wantValue: ".."},
		{raw: "a/../../b", wantItem: "a/../../b", wantValue: "a/../../b"},
	}
	for _, tc := range invalid {
		_, err := pathspec.NormalizePrefix(tc.raw)
		var inv *pathspec.InvalidPathspecError
		if !errors.Is(err, pathspec.ErrInvalidPathspec) || !errors.As(err, &inv) {
			t.Fatalf("NormalizePrefix(%q) = %v, want *InvalidPathspecError", tc.raw, err)
		}
		if inv.Item != tc.wantItem || inv.Value != tc.wantValue {
			t.Fatalf("NormalizePrefix(%q) error = (Item:%q, Value:%q), want (Item:%q, Value:%q)",
				tc.raw, inv.Item, inv.Value, tc.wantItem, tc.wantValue)
		}
	}
}

func TestRapidPathNormalizationProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-prefix", "REQ-pathspec-path-first")

	rapid.Check(t, func(t *rapid.T) {
		segments := rapid.SliceOfN(
			rapid.SampledFrom([]string{"a", "b", "Sub", ".", "..", ""}),
			0, 5,
		).Draw(t, "segments")
		raw := strings.Join(segments, "/")
		if strings.HasPrefix(raw, "/") {
			raw = "x" + raw
		}

		norm, err := pathspec.NormalizePrefix(raw)
		if err != nil {
			if !errors.Is(err, pathspec.ErrInvalidPathspec) {
				t.Fatalf("unexpected error kind: %v", err)
			}
			return
		}
		// NormalizePrefix must be idempotent, and any non-empty normalized prefix
		// must end with '/' and validate as a clean tree path without its trailing '/'.
		norm2, err2 := pathspec.NormalizePrefix(norm)
		if err2 != nil || norm2 != norm {
			t.Fatalf("NormalizePrefix not idempotent: %q -> %q -> (%q, %v)", raw, norm, norm2, err2)
		}
		if norm != "" {
			if !strings.HasSuffix(norm, "/") {
				t.Fatalf("non-empty normalized prefix %q lacks trailing '/'", norm)
			}
			if vErr := pathspec.ValidateTreePath(strings.TrimSuffix(norm, "/"), false); vErr != nil {
				t.Fatalf("normalized prefix %q failed ValidateTreePath: %v", norm, vErr)
			}
		}
	})
}
