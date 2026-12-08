package signature_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
)

func TestCallbackFailureSentinelIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	commit := buildTestCommit(t, object.SHA1, "callback isolation\n")
	signedCommit, err := signature.SignCommit(ctx, commit, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		return []byte(testPGPArmor), nil
	}))
	if err != nil {
		t.Fatalf("SignCommit setup: %v", err)
	}

	sentinels := []error{
		object.ErrMalformedObject,
		object.ErrInvalidObject,
		object.ErrNotFound,
		object.ErrCorrupt,
		signature.ErrAmbiguous,
		context.Canceled,
	}

	for _, sentinel := range sentinels {
		_, sErr := signature.SignCommit(ctx, commit, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
			return nil, sentinel
		}))
		if !errors.Is(sErr, signature.ErrFunctionFailed) {
			t.Fatalf("SignCommit(%v) err = %v, want ErrFunctionFailed", sentinel, sErr)
		}
		if errors.Is(sErr, sentinel) {
			t.Fatalf("SignCommit(%v) leaked callback sentinel through errors.Is", sentinel)
		}
		var sff *signature.FunctionFailureError
		if !errors.As(sErr, &sff) || sff.Cause != sentinel || sff.Role != "signer" {
			t.Fatalf("SignCommit(%v) FunctionFailureError = %+v", sentinel, sff)
		}

		_, vErr := signature.Verify(ctx, signedCommit, signature.VerifierFunc(func(context.Context, []byte, []byte, signature.Format) (signature.VerifierOutput, error) {
			return signature.VerifierOutput{}, sentinel
		}))
		if !errors.Is(vErr, signature.ErrFunctionFailed) {
			t.Fatalf("Verify(%v) err = %v, want ErrFunctionFailed", sentinel, vErr)
		}
		if errors.Is(vErr, sentinel) {
			t.Fatalf("Verify(%v) leaked callback sentinel through errors.Is", sentinel)
		}
		if !errors.As(vErr, &sff) || sff.Cause != sentinel || sff.Role != "verifier" {
			t.Fatalf("Verify(%v) FunctionFailureError = %+v", sentinel, sff)
		}
	}

	// Real context cancellation during callback execution reports context.Canceled.
	liveCancelCtx, cancel := context.WithCancel(context.Background())
	_, cErr := signature.SignCommit(liveCancelCtx, commit, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		cancel()
		return nil, context.Canceled
	}))
	if !errors.Is(cErr, context.Canceled) {
		t.Fatalf("SignCommit real context cancel = %v, want context.Canceled", cErr)
	}
}

func TestErrorsSentinelsAndNilReceivers(t *testing.T) {
	t.Parallel()

	kinds := []signature.ErrorKind{
		signature.ErrAmbiguous,
		signature.ErrFunctionFailed,
		signature.ErrInvalidFormat,
		signature.ErrUnsupportedFormat,
	}
	for i, a := range kinds {
		if a.Error() == "" || a.Error() != string(a) {
			t.Fatalf("ErrorKind(%d).Error() = %q, want non-empty %q", i, a.Error(), string(a))
		}
		for j, b := range kinds {
			if (i == j) != errors.Is(a, b) {
				t.Fatalf("errors.Is(%q, %q) = %v, want %v", a, b, errors.Is(a, b), i == j)
			}
		}
	}

	cause := errors.New("token failure")
	cases := []struct {
		name     string
		err      error
		typedNil error
		sentinel signature.ErrorKind
		wantText string
	}{
		{
			name:     "ambiguous",
			err:      &signature.AmbiguousError{Reason: "unclosed block", Offsets: []uint64{10, 42}},
			typedNil: (*signature.AmbiguousError)(nil),
			sentinel: signature.ErrAmbiguous,
			wantText: "object/signature: ambiguous signature (unclosed block) at [10 42]",
		},
		{
			name:     "function_failed_with_cause",
			err:      &signature.FunctionFailureError{Role: "signer", Cause: cause},
			typedNil: (*signature.FunctionFailureError)(nil),
			sentinel: signature.ErrFunctionFailed,
			wantText: "object/signature: signer function failed: token failure",
		},
		{
			name:     "function_failed_no_cause",
			err:      &signature.FunctionFailureError{Role: "verifier"},
			typedNil: (*signature.FunctionFailureError)(nil),
			sentinel: signature.ErrFunctionFailed,
			wantText: "object/signature: verifier function failed",
		},
		{
			name:     "invalid_format_named",
			err:      &signature.InvalidFormatError{Format: "pq", Detail: "missing close marker"},
			typedNil: (*signature.InvalidFormatError)(nil),
			sentinel: signature.ErrInvalidFormat,
			wantText: `object/signature: invalid format "pq": missing close marker`,
		},
		{
			name:     "invalid_format_unnamed",
			err:      &signature.InvalidFormatError{Detail: "empty format name"},
			typedNil: (*signature.InvalidFormatError)(nil),
			sentinel: signature.ErrInvalidFormat,
			wantText: "object/signature: invalid format: empty format name",
		},
		{
			name:     "unsupported_format",
			err:      &signature.UnsupportedFormatError{Format: "slhdsa"},
			typedNil: (*signature.UnsupportedFormatError)(nil),
			sentinel: signature.ErrUnsupportedFormat,
			wantText: `object/signature: unsupported format "slhdsa"`,
		},
	}

	for _, tc := range cases {
		if got := tc.err.Error(); got != tc.wantText {
			t.Fatalf("%s: Error() = %q, want %q", tc.name, got, tc.wantText)
		}
		for _, k := range kinds {
			want := k == tc.sentinel
			if got := errors.Is(tc.err, k); got != want {
				t.Fatalf("%s: errors.Is(err, %q) = %v, want %v", tc.name, k, got, want)
			}
			if errors.Is(tc.typedNil, k) {
				t.Fatalf("%s: typed-nil matched sentinel %q", tc.name, k)
			}
		}
		if got := tc.typedNil.Error(); got != string(tc.sentinel) {
			t.Fatalf("%s: typed-nil Error() = %q, want %q", tc.name, got, string(tc.sentinel))
		}
	}
}
