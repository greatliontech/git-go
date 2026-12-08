package refspec_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorsNilSafetyAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-parse-invalid",
		"REQ-remote-operation-outcomes",
		"REQ-remote-errors",
	)

	var nilInvalid *refspec.InvalidRefspecError
	var nilPlan *refspec.InvalidRemotePlanError
	if nilInvalid.Kind() != "" || nilInvalid.Is(refspec.ErrInvalidRefspec) || nilInvalid.Error() == "" {
		t.Fatal("nil InvalidRefspecError unsafe")
	}
	if nilPlan.Kind() != "" || nilPlan.Is(refspec.ErrInvalidRemotePlan) || nilPlan.Unwrap() != nil || nilPlan.Error() == "" {
		t.Fatal("nil InvalidRemotePlanError unsafe")
	}

	e1 := &refspec.InvalidRefspecError{Raw: "+^main", Mode: refspec.ModeFetch, Field: "prefix", Reason: "exclusive"}
	cause := errors.New("underlying")
	e2 := &refspec.InvalidRemotePlanError{Mode: refspec.ModePush, Spec: "main:dst", Source: "main", Destination: "dst", Reason: "conflict", Cause: cause}

	if e1.Kind() != refspec.ErrInvalidRefspec || !errors.Is(e1, refspec.ErrInvalidRefspec) || errors.Is(e1, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("InvalidRefspecError sentinel mismatch: %v", e1)
	}
	if e2.Kind() != refspec.ErrInvalidRemotePlan || !errors.Is(e2, refspec.ErrInvalidRemotePlan) || errors.Is(e2, refspec.ErrInvalidRefspec) || !errors.Is(e2, cause) {
		t.Fatalf("InvalidRemotePlanError sentinel mismatch: %v", e2)
	}
}
