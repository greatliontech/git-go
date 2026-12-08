package describe_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/describe"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorsAndReasons(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-endings",
		"REQ-describe-precedence",
		"REQ-describe-fallback",
	)

	if describe.ErrInvalidOptions.Error() != "describe: invalid options" {
		t.Fatalf("ErrInvalidOptions.Error() = %q", describe.ErrInvalidOptions.Error())
	}
	if describe.ErrCannotDescribe.Error() != "describe: cannot describe" {
		t.Fatalf("ErrCannotDescribe.Error() = %q", describe.ErrCannotDescribe.Error())
	}
	if errors.Is(describe.ErrInvalidOptions, describe.ErrCannotDescribe) ||
		errors.Is(describe.ErrCannotDescribe, describe.ErrInvalidOptions) {
		t.Fatal("describe ErrorKind sentinels must not match each other")
	}

	var nilInvalid *describe.InvalidOptionsError
	if nilInvalid.Error() != string(describe.ErrInvalidOptions) {
		t.Fatalf("nil InvalidOptionsError.Error() = %q", nilInvalid.Error())
	}
	if nilInvalid.Is(describe.ErrInvalidOptions) {
		t.Fatal("nil InvalidOptionsError.Is(ErrInvalidOptions) = true, want false")
	}
	if nilInvalid.Unwrap() != nil {
		t.Fatal("nil InvalidOptionsError.Unwrap() != nil")
	}

	rootCause := &object.InvalidLookupArgumentError{}
	invalidCases := []struct {
		err     *describe.InvalidOptionsError
		wantSub string
	}{
		{
			err:     &describe.InvalidOptionsError{Option: "MaxCandidates", Value: "-1", Reason: "out of range"},
			wantSub: "MaxCandidates: out of range",
		},
		{
			err:     &describe.InvalidOptionsError{Option: "Commit", Cause: rootCause},
			wantSub: "Commit:",
		},
		{
			err:     &describe.InvalidOptionsError{Reason: "incompatible flags"},
			wantSub: "incompatible flags",
		},
		{
			err:     &describe.InvalidOptionsError{Cause: rootCause},
			wantSub: rootCause.Error(),
		},
		{
			err:     &describe.InvalidOptionsError{Option: "Scope"},
			wantSub: "invalid option Scope",
		},
		{
			err:     &describe.InvalidOptionsError{},
			wantSub: string(describe.ErrInvalidOptions),
		},
	}
	for _, tc := range invalidCases {
		if !errors.Is(tc.err, describe.ErrInvalidOptions) {
			t.Fatalf("errors.Is(%v, ErrInvalidOptions) = false", tc.err)
		}
		if errors.Is(tc.err, describe.ErrCannotDescribe) {
			t.Fatalf("errors.Is(%v, ErrCannotDescribe) = true", tc.err)
		}
		if !strings.Contains(tc.err.Error(), tc.wantSub) {
			t.Fatalf("InvalidOptionsError.Error() = %q, want substring %q", tc.err.Error(), tc.wantSub)
		}
	}
	withCause := &describe.InvalidOptionsError{Option: "Commit", Cause: rootCause}
	if !errors.Is(withCause, object.ErrInvalidLookupArgument) {
		t.Fatalf("InvalidOptionsError with Cause did not unwrap to %v", object.ErrInvalidLookupArgument)
	}

	reasons := []struct {
		r     describe.CannotDescribeReason
		valid bool
		str   string
	}{
		{describe.ReasonNoExactMatch, true, "no-exact-match"},
		{describe.ReasonNoAnnotatedTags, true, "no-annotated-tags"},
		{describe.ReasonNoNames, true, "no-names"},
		{describe.ReasonBlobNotReachable, true, "blob-not-reachable"},
		{describe.ReasonUnbornHEAD, true, "unborn-head"},
		{"", false, "unknown"},
		{"other", false, "other"},
	}
	for _, tc := range reasons {
		if tc.r.Valid() != tc.valid {
			t.Fatalf("CannotDescribeReason(%q).Valid() = %v, want %v", tc.r, tc.r.Valid(), tc.valid)
		}
		if tc.r.String() != tc.str {
			t.Fatalf("CannotDescribeReason(%q).String() = %q, want %q", tc.r, tc.r.String(), tc.str)
		}
	}

	var nilCannot *describe.CannotDescribeError
	if nilCannot.Error() != string(describe.ErrCannotDescribe) {
		t.Fatalf("nil CannotDescribeError.Error() = %q", nilCannot.Error())
	}
	if nilCannot.Is(describe.ErrCannotDescribe) {
		t.Fatal("nil CannotDescribeError.Is(ErrCannotDescribe) = true, want false")
	}

	subj := mustHexID(t, object.SHA1, 0x11)
	for _, r := range []describe.CannotDescribeReason{
		describe.ReasonNoExactMatch,
		describe.ReasonNoAnnotatedTags,
		describe.ReasonNoNames,
		describe.ReasonBlobNotReachable,
		describe.ReasonUnbornHEAD,
		"custom-reason",
	} {
		cerr := &describe.CannotDescribeError{
			Subject:         subj,
			Reason:          r,
			UnannotatedSeen: 3,
		}
		if !errors.Is(cerr, describe.ErrCannotDescribe) {
			t.Fatalf("errors.Is(%v, ErrCannotDescribe) = false", cerr)
		}
		if errors.Is(cerr, describe.ErrInvalidOptions) {
			t.Fatalf("errors.Is(%v, ErrInvalidOptions) = true", cerr)
		}
		if !strings.Contains(cerr.Error(), subj.String()) {
			t.Fatalf("CannotDescribeError(%q).Error() = %q, missing subject %s", r, cerr.Error(), subj)
		}
	}
	emptyCannot := &describe.CannotDescribeError{}
	if emptyCannot.Error() != string(describe.ErrCannotDescribe) {
		t.Fatalf("empty CannotDescribeError.Error() = %q", emptyCannot.Error())
	}
}

func TestErrorsProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-describe-endings")

	rapid.Check(t, func(rt *rapid.T) {
		opt := rapid.StringMatching(`[A-Za-z]{0,12}`).Draw(rt, "opt")
		reason := rapid.StringMatching(`[a-z0-9 -]{0,20}`).Draw(rt, "reason")
		unann := rapid.IntRange(0, 100).Draw(rt, "unann")
		seed := byte(rapid.IntRange(1, 200).Draw(rt, "seed"))
		id := mustHexID(t, object.SHA1, seed)

		inv := &describe.InvalidOptionsError{Option: opt, Reason: reason}
		if !errors.Is(inv, describe.ErrInvalidOptions) || errors.Is(inv, describe.ErrCannotDescribe) {
			rt.Fatalf("unexpected sentinel matching for %+v", inv)
		}
		if inv.Error() == "" {
			rt.Fatal("InvalidOptionsError.Error() must be non-empty")
		}

		chosenReason := rapid.SampledFrom([]describe.CannotDescribeReason{
			describe.ReasonNoExactMatch,
			describe.ReasonNoAnnotatedTags,
			describe.ReasonNoNames,
			describe.ReasonBlobNotReachable,
			describe.ReasonUnbornHEAD,
		}).Draw(rt, "cannotReason")
		if !chosenReason.Valid() {
			rt.Fatalf("expected valid reason %q", chosenReason)
		}
		cd := &describe.CannotDescribeError{
			Subject:         id,
			Reason:          chosenReason,
			UnannotatedSeen: unann,
		}
		if !errors.Is(cd, describe.ErrCannotDescribe) || errors.Is(cd, describe.ErrInvalidOptions) {
			rt.Fatalf("unexpected sentinel matching for %+v", cd)
		}
		if !strings.Contains(cd.Error(), id.String()) {
			rt.Fatalf("CannotDescribeError.Error() = %q, missing %s", cd.Error(), id)
		}
	})
}
