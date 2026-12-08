package text_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorKindsSentinelsAndNilReceivers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-outcomes",
		"REQ-merge-content-error-data",
	)

	kinds := []text.ErrorKind{
		text.ErrInvalidMergeOptions,
		text.ErrInvalidSeamAnswer,
		text.ErrDriverResultTooLarge,
		text.ErrMergeSeamFailed,
		text.ErrStorageFailure,
	}
	for _, k := range kinds {
		if !k.Valid() {
			t.Fatalf("ErrorKind(%q).Valid() = false, want true", k)
		}
		if k.String() != string(k) || k.String() == "" {
			t.Fatalf("ErrorKind(%q).String() = %q", k, k.String())
		}
	}
	if text.ErrorKind("unknown").Valid() {
		t.Fatalf("ErrorKind(\"unknown\").Valid() = true, want false")
	}

	roles := []text.SeamRole{
		text.SeamRegionPolicy,
		text.SeamResolver,
		text.SeamPresenter,
		text.SeamSelector,
		text.SeamDriver,
	}
	for _, r := range roles {
		if !r.Valid() {
			t.Fatalf("SeamRole(%q).Valid() = false, want true", r)
		}
		if r.String() != string(r) || r.String() == "" {
			t.Fatalf("SeamRole(%q).String() = %q", r, r.String())
		}
	}
	if text.SeamRole("other").Valid() {
		t.Fatalf("SeamRole(\"other\").Valid() = true, want false")
	}

	sentinels := []text.ErrorKind{
		text.ErrInvalidMergeOptions,
		text.ErrInvalidSeamAnswer,
		text.ErrDriverResultTooLarge,
		text.ErrMergeSeamFailed,
		text.ErrStorageFailure,
	}
	external := []error{
		lines.ErrInvalidAlgorithmAnswer,
		lines.ErrLineAlgorithmFailed,
		context.Canceled,
		context.DeadlineExceeded,
	}
	for i, s := range sentinels {
		if s.Error() == "" {
			t.Fatalf("sentinel %d has empty Error()", i)
		}
		for j, o := range sentinels {
			if i != j && errors.Is(s, o) {
				t.Fatalf("sentinel %q matched %q", s, o)
			}
		}
		for _, ext := range external {
			if errors.Is(s, ext) || errors.Is(ext, s) {
				t.Fatalf("sentinel %q matched external %v", s, ext)
			}
		}
	}

	cause := errors.New("boom")

	cases := []struct {
		name     string
		err      error
		typedNil error
		sentinel error
		wantKind text.ErrorKind
		hasCause bool
		wantSub  string
	}{
		{
			name: "InvalidMergeOptions_with_path_value_cause",
			err: &text.InvalidMergeOptionsError{
				Path:   "src/a.txt",
				Option: "MarkerSize",
				Value:  "0",
				Reason: "must be positive",
				Cause:  cause,
			},
			typedNil: (*text.InvalidMergeOptionsError)(nil),
			sentinel: text.ErrInvalidMergeOptions,
			wantKind: text.ErrInvalidMergeOptions,
			hasCause: true,
			wantSub:  `MarkerSize (path "src/a.txt")="0": must be positive: boom`,
		},
		{
			name: "InvalidMergeOptions_minimal",
			err: &text.InvalidMergeOptionsError{
				Option: "Algorithm",
				Reason: "nil",
			},
			typedNil: (*text.InvalidMergeOptionsError)(nil),
			sentinel: text.ErrInvalidMergeOptions,
			wantKind: text.ErrInvalidMergeOptions,
			wantSub:  "invalid option Algorithm: nil",
		},
		{
			name: "InvalidMergeOptions_with_value_no_cause",
			err: &text.InvalidMergeOptionsError{
				Option: "Driver",
				Value:  "custom",
				Reason: "lacks command",
			},
			typedNil: (*text.InvalidMergeOptionsError)(nil),
			sentinel: text.ErrInvalidMergeOptions,
			wantKind: text.ErrInvalidMergeOptions,
			wantSub:  `Driver="custom": lacks command`,
		},
		{
			name: "InvalidMergeOptions_no_value_with_cause",
			err: &text.InvalidMergeOptionsError{
				Option: "Attributes",
				Reason: "bad",
				Cause:  cause,
			},
			typedNil: (*text.InvalidMergeOptionsError)(nil),
			sentinel: text.ErrInvalidMergeOptions,
			wantKind: text.ErrInvalidMergeOptions,
			hasCause: true,
			wantSub:  "invalid option Attributes: bad: boom",
		},
		{
			name: "InvalidSeamAnswer_region_and_line",
			err: &text.InvalidSeamAnswerError{
				Role:         text.SeamResolver,
				Seam:         "custom",
				Path:         "f.txt",
				RegionIndex:  2,
				HasRegion:    true,
				LineIndex:    1,
				HasLineIndex: true,
				Answer:       "bad\nmore",
				Rule:         "bytes_after_lf",
				Detail:       "bytes after LF",
			},
			typedNil: (*text.InvalidSeamAnswerError)(nil),
			sentinel: text.ErrInvalidSeamAnswer,
			wantKind: text.ErrInvalidSeamAnswer,
			wantSub:  `resolver "custom" answer (path="f.txt", region=2, line=1, rule=bytes_after_lf)`,
		},
		{
			name: "InvalidSeamAnswer_region_only",
			err: &text.InvalidSeamAnswerError{
				Role:        text.SeamRegionPolicy,
				Path:        "f.txt",
				RegionIndex: 0,
				HasRegion:   true,
				Rule:        "bounds",
				Detail:      "out of range",
			},
			typedNil: (*text.InvalidSeamAnswerError)(nil),
			sentinel: text.ErrInvalidSeamAnswer,
			wantKind: text.ErrInvalidSeamAnswer,
			wantSub:  `combination_policy answer (path="f.txt", region=0, rule=bounds)`,
		},
		{
			name: "InvalidSeamAnswer_whole_file",
			err: &text.InvalidSeamAnswerError{
				Role:   text.SeamSelector,
				Seam:   "sel",
				Path:   "f.txt",
				Answer: "missing",
				Rule:   "unknown_driver",
				Detail: "unknown",
			},
			typedNil: (*text.InvalidSeamAnswerError)(nil),
			sentinel: text.ErrInvalidSeamAnswer,
			wantKind: text.ErrInvalidSeamAnswer,
			wantSub:  `selector "sel" answer (path="f.txt", rule=unknown_driver)`,
		},
		{
			name: "DriverResultTooLarge",
			err: &text.DriverResultTooLargeError{
				Path:   "big.bin",
				Driver: "text",
				Size:   2048,
				Bound:  1024,
			},
			typedNil: (*text.DriverResultTooLargeError)(nil),
			sentinel: text.ErrDriverResultTooLarge,
			wantKind: text.ErrDriverResultTooLarge,
			wantSub:  `driver "text" result for "big.bin" size 2048 exceeds bound 1024`,
		},
		{
			name: "MergeSeamFailed_with_exit",
			err: &text.MergeSeamFailedError{
				Role:     text.SeamDriver,
				Seam:     "ext",
				Path:     "x.txt",
				Program:  "my-merge",
				ExitCode: 129,
				HasExit:  true,
				Cause:    cause,
			},
			typedNil: (*text.MergeSeamFailedError)(nil),
			sentinel: text.ErrMergeSeamFailed,
			wantKind: text.ErrMergeSeamFailed,
			hasCause: true,
			wantSub:  `driver "ext" failed for "x.txt" (program="my-merge", exit=129): boom`,
		},
		{
			name: "MergeSeamFailed_no_cause",
			err: &text.MergeSeamFailedError{
				Role: text.SeamPresenter,
				Path: "x.txt",
			},
			typedNil: (*text.MergeSeamFailedError)(nil),
			sentinel: text.ErrMergeSeamFailed,
			wantKind: text.ErrMergeSeamFailed,
			wantSub:  `presenter failed for "x.txt"`,
		},
		{
			name: "StorageFailure_with_paths_and_cause",
			err: &text.StorageFailureError{
				Operation: "cleanup",
				Paths:     []string{"/tmp/a", "/tmp/b"},
				Reason:    "unlink failed",
				Cause:     cause,
			},
			typedNil: (*text.StorageFailureError)(nil),
			sentinel: text.ErrStorageFailure,
			wantKind: text.ErrStorageFailure,
			hasCause: true,
			wantSub:  `storage failure during cleanup (/tmp/a, /tmp/b): unlink failed: boom`,
		},
		{
			name: "StorageFailure_minimal",
			err: &text.StorageFailureError{
				Operation: "create_temp",
				Reason:    "read-only fs",
			},
			typedNil: (*text.StorageFailureError)(nil),
			sentinel: text.ErrStorageFailure,
			wantKind: text.ErrStorageFailure,
			wantSub:  `storage failure during create_temp: read-only fs`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !errors.Is(tc.err, tc.sentinel) {
				t.Fatalf("errors.Is(%v, %v) = false, want true", tc.err, tc.sentinel)
			}
			for _, s := range sentinels {
				if s != tc.sentinel && errors.Is(tc.err, s) {
					t.Fatalf("errors.Is(%v, %v) = true, want false", tc.err, s)
				}
			}
			if tc.hasCause && !errors.Is(tc.err, cause) {
				t.Fatalf("errors.Is(%v, cause) = false, want true", tc.err)
			}
			if !strings.Contains(tc.err.Error(), tc.wantSub) {
				t.Fatalf("Error() = %q, want substring %q", tc.err.Error(), tc.wantSub)
			}
			type kinder interface{ Kind() text.ErrorKind }
			if kd, ok := tc.err.(kinder); !ok || kd.Kind() != tc.wantKind {
				t.Fatalf("Kind() = %v, want %v", kd.Kind(), tc.wantKind)
			}

			// Typed-nil receiver checks.
			if tc.typedNil.Error() != "<nil>" {
				t.Fatalf("typedNil.Error() = %q, want \"<nil>\"", tc.typedNil.Error())
			}
			if errors.Unwrap(tc.typedNil) != nil {
				t.Fatalf("Unwrap(typedNil) = %v, want nil", errors.Unwrap(tc.typedNil))
			}
			if errors.Is(tc.typedNil, tc.sentinel) {
				t.Fatalf("errors.Is(typedNil, %v) = true, want false", tc.sentinel)
			}
		})
	}
}
