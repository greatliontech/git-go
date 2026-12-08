package bisect_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorSentinelsAndStructuredTypes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-outcomes", "REQ-bisect-precedence")

	if bisect.ErrInvalidOptions.Error() != "bisect: invalid options" {
		t.Fatalf("ErrInvalidOptions = %q", bisect.ErrInvalidOptions.Error())
	}
	if bisect.ErrInvalidState.Error() != "bisect: invalid state" {
		t.Fatalf("ErrInvalidState = %q", bisect.ErrInvalidState.Error())
	}
	if bisect.ErrTestFailed.Error() != "bisect: test failed" {
		t.Fatalf("ErrTestFailed = %q", bisect.ErrTestFailed.Error())
	}

	sentinels := []error{
		bisect.ErrInvalidOptions,
		bisect.ErrInvalidState,
		bisect.ErrTestFailed,
	}
	for i := range sentinels {
		for j := range sentinels {
			if i != j && errors.Is(sentinels[i], sentinels[j]) {
				t.Fatalf("sentinel %v falsely matched %v", sentinels[i], sentinels[j])
			}
		}
	}

	// Typed-nil pointer guards.
	var (
		nilOptErr   *bisect.InvalidOptionsError
		nilStateErr *bisect.InvalidStateError
		nilTestErr  *bisect.TestFailedError
	)
	if errors.Is(nilOptErr, bisect.ErrInvalidOptions) || nilOptErr.Unwrap() != nil || nilOptErr.Error() != string(bisect.ErrInvalidOptions) {
		t.Fatalf("unexpected typed-nil InvalidOptionsError behavior")
	}
	if errors.Is(nilStateErr, bisect.ErrInvalidState) || nilStateErr.Unwrap() != nil || nilStateErr.Error() != string(bisect.ErrInvalidState) {
		t.Fatalf("unexpected typed-nil InvalidStateError behavior")
	}
	if errors.Is(nilTestErr, bisect.ErrTestFailed) || nilTestErr.Unwrap() != nil || nilTestErr.Error() != string(bisect.ErrTestFailed) {
		t.Fatalf("unexpected typed-nil TestFailedError behavior")
	}

	cause := errors.New("root failure")
	candID := mustHexID(t, object.SHA1, 0x11)

	cases := []struct {
		name         string
		err          error
		wantSentinel error
		wantCause    error
		wantSubstr   string
	}{
		{
			name:         "options with option and reason",
			err:          &bisect.InvalidOptionsError{Option: "Predicate", Value: "", Reason: "nil predicate"},
			wantSentinel: bisect.ErrInvalidOptions,
			wantSubstr:   "Predicate: nil predicate",
		},
		{
			name:         "options with option and cause",
			err:          &bisect.InvalidOptionsError{Option: "Objects", Cause: cause},
			wantSentinel: bisect.ErrInvalidOptions,
			wantCause:    cause,
			wantSubstr:   "Objects: root failure",
		},
		{
			name:         "options with option only",
			err:          &bisect.InvalidOptionsError{Option: "Predicate"},
			wantSentinel: bisect.ErrInvalidOptions,
			wantSubstr:   "bisect: invalid option Predicate",
		},
		{
			name:         "options with reason only",
			err:          &bisect.InvalidOptionsError{Reason: "missing classification"},
			wantSentinel: bisect.ErrInvalidOptions,
			wantSubstr:   "missing classification",
		},
		{
			name:         "options with cause only",
			err:          &bisect.InvalidOptionsError{Cause: cause},
			wantSentinel: bisect.ErrInvalidOptions,
			wantCause:    cause,
			wantSubstr:   "root failure",
		},
		{
			name:         "options empty fields",
			err:          &bisect.InvalidOptionsError{},
			wantSentinel: bisect.ErrInvalidOptions,
			wantSubstr:   "bisect: invalid options",
		},
		{
			name:         "state with field and reason",
			err:          &bisect.InvalidStateError{Field: "Bad", Reason: "null object id"},
			wantSentinel: bisect.ErrInvalidState,
			wantSubstr:   "Bad: null object id",
		},
		{
			name:         "state with field and cause",
			err:          &bisect.InvalidStateError{Field: "Good[0]", Cause: cause},
			wantSentinel: bisect.ErrInvalidState,
			wantCause:    cause,
			wantSubstr:   "Good[0]: root failure",
		},
		{
			name:         "state with field only",
			err:          &bisect.InvalidStateError{Field: "Bad"},
			wantSentinel: bisect.ErrInvalidState,
			wantSubstr:   "bisect: invalid state field Bad",
		},
		{
			name:         "state with reason only",
			err:          &bisect.InvalidStateError{Reason: "corrupt state"},
			wantSentinel: bisect.ErrInvalidState,
			wantSubstr:   "corrupt state",
		},
		{
			name:         "state with cause only",
			err:          &bisect.InvalidStateError{Cause: cause},
			wantSentinel: bisect.ErrInvalidState,
			wantCause:    cause,
			wantSubstr:   "root failure",
		},
		{
			name:         "state empty fields",
			err:          &bisect.InvalidStateError{},
			wantSentinel: bisect.ErrInvalidState,
			wantSubstr:   "bisect: invalid state",
		},
		{
			name: "test failed with candidate reason and cause",
			err: &bisect.TestFailedError{
				Candidate: candID,
				Verdict:   bisect.Verdict("bogus"),
				Reason:    "runner crashed",
				Cause:     cause,
			},
			wantSentinel: bisect.ErrTestFailed,
			wantCause:    cause,
			wantSubstr:   candID.String(),
		},
		{
			name:         "test failed with candidate and cause",
			err:          &bisect.TestFailedError{Candidate: candID, Cause: cause},
			wantSentinel: bisect.ErrTestFailed,
			wantCause:    cause,
			wantSubstr:   "root failure",
		},
		{
			name:         "test failed with candidate and reason",
			err:          &bisect.TestFailedError{Candidate: candID, Verdict: "mystery", Reason: "unrecognized verdict"},
			wantSentinel: bisect.ErrTestFailed,
			wantSubstr:   "unrecognized verdict",
		},
		{
			name:         "test failed with candidate only",
			err:          &bisect.TestFailedError{Candidate: candID},
			wantSentinel: bisect.ErrTestFailed,
			wantSubstr:   "bisect: test failed at " + candID.String(),
		},
		{
			name:         "test failed with cause only",
			err:          &bisect.TestFailedError{Cause: cause},
			wantSentinel: bisect.ErrTestFailed,
			wantCause:    cause,
			wantSubstr:   "root failure",
		},
		{
			name:         "test failed with reason only",
			err:          &bisect.TestFailedError{Reason: "bad verdict"},
			wantSentinel: bisect.ErrTestFailed,
			wantSubstr:   "bad verdict",
		},
		{
			name:         "test failed empty fields",
			err:          &bisect.TestFailedError{},
			wantSentinel: bisect.ErrTestFailed,
			wantSubstr:   "bisect: test failed",
		},
	}

	for _, tc := range cases {
		if !errors.Is(tc.err, tc.wantSentinel) {
			t.Errorf("%s: errors.Is(%v, %v) = false", tc.name, tc.err, tc.wantSentinel)
		}
		for _, s := range sentinels {
			if s != tc.wantSentinel && errors.Is(tc.err, s) {
				t.Errorf("%s: errors.Is(%v, %v) = true, want false", tc.name, tc.err, s)
			}
		}
		if tc.wantCause != nil && !errors.Is(tc.err, tc.wantCause) {
			t.Errorf("%s: expected wrapped cause %v", tc.name, tc.wantCause)
		}
		if !strings.Contains(tc.err.Error(), tc.wantSubstr) {
			t.Errorf("%s: Error() = %q, want substring %q", tc.name, tc.err.Error(), tc.wantSubstr)
		}
	}
}
