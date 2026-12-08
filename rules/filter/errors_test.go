package filter_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorKindsAndNilReceiverGuards(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-kinds",
		"REQ-content-filter-error-data",
		"REQ-content-filter-outcomes",
	)

	sentinels := []filter.ErrorKind{
		filter.ErrInvalidOptions,
		filter.ErrFilterMissing,
		filter.ErrFilterFailed,
		filter.ErrEncodingFailure,
		filter.ErrIrreversibleEOL,
	}
	otherLibrarySentinels := []error{
		worktree.ErrOutsideRoot,
		worktree.ErrStorageFailure,
		attr.ErrUnavailable,
		attr.ErrInvalidName,
		object.ErrCapabilityUnavailable,
		object.ErrInvalidID,
	}

	for i, a := range sentinels {
		if a.Error() == "" || a.String() != a.Error() {
			t.Fatalf("sentinel %d has unexpected Error()/String() = %q / %q", i, a.Error(), a.String())
		}
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Fatalf("sentinel %q falsely matched %q", a, b)
			}
		}
		for _, ext := range otherLibrarySentinels {
			if errors.Is(a, ext) || errors.Is(ext, a) {
				t.Fatalf("sentinel %q falsely matched external sentinel %v", a, ext)
			}
		}
	}

	rootCause := errors.New("underlying cause")
	finding := filter.SafetyFinding{
		Path:   "file.txt",
		Output: filter.EOLLF,
		Loss:   filter.LossCRLF,
		Before: filter.TextStats{CRLF: 2, Printable: 10},
		After:  filter.TextStats{LoneLF: 2, Printable: 10},
	}

	cases := []struct {
		name      string
		err       error
		typedNil  error
		wantKind  filter.ErrorKind
		wantCause error
		wantSub   string
	}{
		{
			name: "InvalidOptionsError",
			err: &filter.InvalidOptionsError{
				Path:      "dir/file.txt",
				Direction: worktree.FilterClean,
				Option:    "Native",
				Value:     "unset",
				Reason:    "native required",
				Cause:     rootCause,
			},
			typedNil:  (*filter.InvalidOptionsError)(nil),
			wantKind:  filter.ErrInvalidOptions,
			wantCause: rootCause,
			wantSub:   "Native",
		},
		{
			name: "MissingError",
			err: &filter.MissingError{
				Path:      "dir/file.txt",
				Direction: worktree.FilterClean,
				Driver:    "lfs",
				Required:  true,
				Reason:    "missing clean command",
			},
			typedNil: (*filter.MissingError)(nil),
			wantKind: filter.ErrFilterMissing,
			wantSub:  "lfs",
		},
		{
			name: "FailedError",
			err: &filter.FailedError{
				Path:      "dir/file.txt",
				Direction: worktree.FilterSmudge,
				Driver:    "rot13",
				Reason:    "exit status 1",
				Cause:     rootCause,
			},
			typedNil:  (*filter.FailedError)(nil),
			wantKind:  filter.ErrFilterFailed,
			wantCause: rootCause,
			wantSub:   "rot13",
		},
		{
			name: "EncodingError",
			err: &filter.EncodingError{
				Path:      "dir/file.txt",
				Direction: worktree.FilterClean,
				Codec:     "UTF-16",
				Operation: "bom",
				Reason:    "missing BOM",
				Cause:     rootCause,
			},
			typedNil:  (*filter.EncodingError)(nil),
			wantKind:  filter.ErrEncodingFailure,
			wantCause: rootCause,
			wantSub:   "UTF-16",
		},
		{
			name: "IrreversibleEOLError",
			err: &filter.IrreversibleEOLError{
				Path:      "dir/file.txt",
				Direction: worktree.FilterClean,
				Finding:   finding,
			},
			typedNil: (*filter.IrreversibleEOLError)(nil),
			wantKind: filter.ErrIrreversibleEOL,
			wantSub:  "crlf",
		},
	}

	for _, tc := range cases {
		if !errors.Is(tc.err, tc.wantKind) {
			t.Fatalf("%s: expected errors.Is(%v, %v)", tc.name, tc.err, tc.wantKind)
		}
		if kinder, ok := tc.err.(interface{ Kind() filter.ErrorKind }); !ok || kinder.Kind() != tc.wantKind {
			t.Fatalf("%s: Kind() mismatch", tc.name)
		}
		if nilKinder, ok := tc.typedNil.(interface{ Kind() filter.ErrorKind }); !ok || nilKinder.Kind() != "" {
			t.Fatalf("%s: typed-nil Kind() should be empty", tc.name)
		}
		for _, k := range sentinels {
			if k != tc.wantKind && errors.Is(tc.err, k) {
				t.Fatalf("%s: falsely matched %v", tc.name, k)
			}
			if errors.Is(tc.typedNil, k) {
				t.Fatalf("%s: typed-nil falsely matched %v", tc.name, k)
			}
		}
		for _, ext := range otherLibrarySentinels {
			if errors.Is(tc.err, ext) {
				t.Fatalf("%s: falsely matched external sentinel %v", tc.name, ext)
			}
		}
		if tc.wantCause != nil && !errors.Is(tc.err, tc.wantCause) {
			t.Fatalf("%s: expected Unwrap to expose %v", tc.name, tc.wantCause)
		}
		if u, ok := tc.typedNil.(interface{ Unwrap() error }); ok {
			if got := u.Unwrap(); got != nil {
				t.Fatalf("%s: typed-nil Unwrap() = %v, want nil", tc.name, got)
			}
		}
		if tc.typedNil.Error() == "" {
			t.Fatalf("%s: typed-nil Error() should be non-empty", tc.name)
		}
		if !strings.Contains(tc.err.Error(), tc.wantSub) || !strings.Contains(tc.err.Error(), "dir/file.txt") {
			t.Fatalf("%s: Error() = %q, missing expected details", tc.name, tc.err.Error())
		}
	}

	// Verify comparable value semantics on comparable concrete error structs.
	fmA := filter.MissingError{Path: "a", Direction: worktree.FilterClean, Driver: "d", Required: true}
	fmB := fmA
	if fmA != fmB {
		t.Fatal("MissingError should be comparable by value")
	}
	ieA := filter.IrreversibleEOLError{Path: "a", Direction: worktree.FilterClean, Finding: finding}
	ieB := ieA
	if ieA != ieB {
		t.Fatal("IrreversibleEOLError should be comparable by value")
	}
}
