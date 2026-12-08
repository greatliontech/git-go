package blame_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorsAndObservedPathKinds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-endings",
		"REQ-blame-path-error",
		"REQ-blame-precedence",
	)

	if blame.ErrInvalidOptions.Error() != "blame: invalid options" {
		t.Fatalf("ErrInvalidOptions.Error() = %q", blame.ErrInvalidOptions.Error())
	}
	if blame.ErrPathUnavailable.Error() != "blame: path unavailable" {
		t.Fatalf("ErrPathUnavailable.Error() = %q", blame.ErrPathUnavailable.Error())
	}
	if errors.Is(blame.ErrInvalidOptions, blame.ErrPathUnavailable) ||
		errors.Is(blame.ErrPathUnavailable, blame.ErrInvalidOptions) {
		t.Fatal("blame ErrorKind sentinels must not match each other")
	}

	var nilInvalid *blame.InvalidOptionsError
	if nilInvalid.Error() != string(blame.ErrInvalidOptions) {
		t.Fatalf("nil InvalidOptionsError.Error() = %q", nilInvalid.Error())
	}
	if nilInvalid.Is(blame.ErrInvalidOptions) {
		t.Fatal("nil InvalidOptionsError.Is(ErrInvalidOptions) = true, want false")
	}
	if nilInvalid.Unwrap() != nil {
		t.Fatal("nil InvalidOptionsError.Unwrap() != nil")
	}

	rootCause := &object.InvalidLookupArgumentError{}
	invalidCases := []struct {
		err     *blame.InvalidOptionsError
		wantSub string
	}{
		{
			err:     &blame.InvalidOptionsError{Option: "MoveScore", Value: "-1", Reason: "must be non-negative"},
			wantSub: `MoveScore ("-1"): must be non-negative`,
		},
		{
			err:     &blame.InvalidOptionsError{Option: "Start", Value: "0000", Cause: rootCause},
			wantSub: `Start ("0000"):`,
		},
		{
			err:     &blame.InvalidOptionsError{Option: "Ranges", Value: ":empty"},
			wantSub: `Ranges (":empty")`,
		},
		{
			err:     &blame.InvalidOptionsError{Option: "CopyScope", Reason: "unknown copy scope"},
			wantSub: "CopyScope: unknown copy scope",
		},
		{
			err:     &blame.InvalidOptionsError{Option: "Objects", Cause: rootCause},
			wantSub: "Objects:",
		},
		{
			err:     &blame.InvalidOptionsError{Option: "Algorithm"},
			wantSub: "invalid option Algorithm",
		},
		{
			err:     &blame.InvalidOptionsError{Reason: "incompatible endpoints"},
			wantSub: "incompatible endpoints",
		},
		{
			err:     &blame.InvalidOptionsError{Cause: rootCause},
			wantSub: rootCause.Error(),
		},
		{
			err:     &blame.InvalidOptionsError{},
			wantSub: string(blame.ErrInvalidOptions),
		},
	}
	for _, tc := range invalidCases {
		if !errors.Is(tc.err, blame.ErrInvalidOptions) {
			t.Fatalf("errors.Is(%v, ErrInvalidOptions) = false", tc.err)
		}
		if errors.Is(tc.err, blame.ErrPathUnavailable) {
			t.Fatalf("errors.Is(%v, ErrPathUnavailable) = true", tc.err)
		}
		if !strings.Contains(tc.err.Error(), tc.wantSub) {
			t.Fatalf("InvalidOptionsError.Error() = %q, want substring %q", tc.err.Error(), tc.wantSub)
		}
	}
	withCause := &blame.InvalidOptionsError{Option: "Start", Cause: rootCause}
	if !errors.Is(withCause, object.ErrInvalidLookupArgument) {
		t.Fatalf("InvalidOptionsError with Cause did not unwrap to %v", object.ErrInvalidLookupArgument)
	}

	kinds := []struct {
		kind  blame.ObservedPathKind
		valid bool
		str   string
	}{
		{blame.ObservedAbsent, true, "absent"},
		{blame.ObservedDirectory, true, "directory"},
		{blame.ObservedSubmodule, true, "submodule"},
		{blame.ObservedUnexpectedObject, true, "unexpected-object"},
		{"", false, "unknown"},
		{"custom", false, "custom"},
	}
	for _, tc := range kinds {
		if tc.kind.Valid() != tc.valid {
			t.Fatalf("ObservedPathKind(%q).Valid() = %v, want %v", tc.kind, tc.kind.Valid(), tc.valid)
		}
		if tc.kind.String() != tc.str {
			t.Fatalf("ObservedPathKind(%q).String() = %q, want %q", tc.kind, tc.kind.String(), tc.str)
		}
	}

	var nilPathErr *blame.PathUnavailableError
	if nilPathErr.Error() != string(blame.ErrPathUnavailable) {
		t.Fatalf("nil PathUnavailableError.Error() = %q", nilPathErr.Error())
	}
	if nilPathErr.Is(blame.ErrPathUnavailable) {
		t.Fatal("nil PathUnavailableError.Is(ErrPathUnavailable) = true, want false")
	}
	if nilPathErr.Unwrap() != nil {
		t.Fatal("nil PathUnavailableError.Unwrap() != nil")
	}

	cid := mustHexID(t, object.SHA1, 0x22)
	pathCases := []struct {
		err     *blame.PathUnavailableError
		wantSub string
	}{
		{
			err: &blame.PathUnavailableError{
				CommitID: cid,
				Path:     "dir/sub",
				Observed: blame.ObservedDirectory,
				Mode:     object.ModeDir,
			},
			wantSub: cid.String(),
		},
		{
			err: &blame.PathUnavailableError{
				Path:     "missing.txt",
				Observed: blame.ObservedAbsent,
			},
			wantSub: `"missing.txt" unavailable (absent)`,
		},
		{
			err:     &blame.PathUnavailableError{},
			wantSub: string(blame.ErrPathUnavailable),
		},
	}
	for _, tc := range pathCases {
		if !errors.Is(tc.err, blame.ErrPathUnavailable) {
			t.Fatalf("errors.Is(%v, ErrPathUnavailable) = false", tc.err)
		}
		if errors.Is(tc.err, blame.ErrInvalidOptions) {
			t.Fatalf("errors.Is(%v, ErrInvalidOptions) = true", tc.err)
		}
		if !strings.Contains(tc.err.Error(), tc.wantSub) {
			t.Fatalf("PathUnavailableError.Error() = %q, want substring %q", tc.err.Error(), tc.wantSub)
		}
	}
}

func TestPathUnavailableAndValidationPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-path-error",
		"REQ-blame-precedence",
		"REQ-blame-endings",
	)

	store := newMemObjectStore(object.SHA1)
	subCommitID := mustHexID(t, object.SHA1, 0xaa)
	tr := mustBuildTree(t, store, map[string]fileSpec{
		"dir/file.txt": regularFile("alpha\nbeta\n"),
	}, map[string]object.ID{
		"submod": subCommitID,
	})
	c1 := mustCommit(t, store, tr, nil, 1000, "initial\n")

	ctx := context.Background()

	// Missing path, directory path, direct submodule path, and path inside a
	// submodule all fail with *PathUnavailableError without reading subCommitID.
	unavailableCases := []struct {
		path     string
		wantKind blame.ObservedPathKind
		wantMode object.Mode
	}{
		{"absent.txt", blame.ObservedAbsent, 0},
		{"dir/file.txt/under", blame.ObservedAbsent, 0},
		{"dir", blame.ObservedDirectory, object.ModeDir},
		{"submod", blame.ObservedSubmodule, object.ModeGitlink},
		{"submod/nested.txt", blame.ObservedSubmodule, object.ModeGitlink},
	}
	for _, tc := range unavailableCases {
		_, err := blame.Blame(ctx, store, blame.Request{
			Start:   c1,
			Path:    tc.path,
			Options: blame.DefaultOptions(),
		})
		if !errors.Is(err, blame.ErrPathUnavailable) {
			t.Fatalf("Path=%q: got err=%v, want ErrPathUnavailable", tc.path, err)
		}
		var pathErr *blame.PathUnavailableError
		if !errors.As(err, &pathErr) {
			t.Fatalf("Path=%q: expected *PathUnavailableError, got %T", tc.path, err)
		}
		if pathErr.CommitID != c1.ID() || pathErr.Path != tc.path || pathErr.Observed != tc.wantKind || pathErr.Mode != tc.wantMode {
			t.Fatalf("Path=%q: got %+v, want CommitID=%s Kind=%s Mode=%o", tc.path, pathErr, c1.ID(), tc.wantKind, tc.wantMode)
		}
	}

	// Precedence: invalid options, nil reader, outside-root path, and invalid
	// commit arguments must fail BEFORE an already-cancelled context.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	badOpts := blame.DefaultOptions()
	badOpts.MoveScore = -5
	if _, err := blame.Open(canceledCtx, store, blame.Request{
		Start:   c1,
		Path:    "dir/file.txt",
		Options: badOpts,
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected invalid options ahead of canceled context, got %v", err)
	}

	typedNilOpts := blame.DefaultOptions()
	typedNilOpts.Algorithm = lines.AlgorithmFunc(nil)
	if err := blame.ValidateOptions(typedNilOpts); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected typed-nil AlgorithmFunc rejection, got %v", err)
	}

	typedNilFuncOpts := blame.DefaultOptions()
	typedNilFuncOpts.Funcname = lines.FuncnameFinderFunc(nil)
	if err := blame.ValidateOptions(typedNilFuncOpts); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected typed-nil FuncnameFinderFunc rejection, got %v", err)
	}

	typedNilRegexOpts := blame.DefaultOptions()
	typedNilRegexOpts.RegexCompiler = regex.CompilerFunc(nil)
	if err := blame.ValidateOptions(typedNilRegexOpts); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected typed-nil CompilerFunc rejection, got %v", err)
	}

	if _, err := blame.Open(canceledCtx, nil, blame.Request{
		Start:   c1,
		Path:    "dir/file.txt",
		Options: blame.DefaultOptions(),
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected nil reader error ahead of canceled context, got %v", err)
	}

	for _, badPath := range []string{"", "/abs.txt", "../escape.txt", "dir//file.txt", "dir/./file.txt", "a\x00b"} {
		_, err := blame.Open(canceledCtx, store, blame.Request{
			Start:   c1,
			Path:    badPath,
			Options: blame.DefaultOptions(),
		})
		if !errors.Is(err, diff.ErrOutsideRoot) {
			t.Fatalf("Path=%q: expected diff.ErrOutsideRoot ahead of canceled context, got %v", badPath, err)
		}
		var outErr *diff.OutsideRootError
		if !errors.As(err, &outErr) {
			t.Fatalf("Path=%q: expected *diff.OutsideRootError, got %T", badPath, err)
		}
	}

	if _, err := blame.Open(canceledCtx, store, blame.Request{
		Start:   nil,
		Path:    "dir/file.txt",
		Options: blame.DefaultOptions(),
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected nil Start error ahead of canceled context, got %v", err)
	}

	// Valid options + valid path + valid commit with already-canceled context
	// fails with context.Canceled before reading objects or resolving content-
	// dependent line bounds (line 99 > 2 lines).
	outOfBoundsRangeOpts := blame.DefaultOptions()
	outOfBoundsRangeOpts.Ranges = []blame.RangeSpec{{
		StartKind: blame.AnchorLine,
		StartLine: 99,
	}}
	if _, err := blame.Open(canceledCtx, store, blame.Request{
		Start:   c1,
		Path:    "dir/file.txt",
		Options: outOfBoundsRangeOpts,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled before content-dependent range failure, got %v", err)
	}
	if _, err := blame.Open(ctx, store, blame.Request{
		Start:   c1,
		Path:    "dir/file.txt",
		Options: outOfBoundsRangeOpts,
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions after reading 2-line content for StartLine=99, got %v", err)
	}
}

func TestInvalidOptionsFormattingProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		opt := rapid.StringMatching(`[A-Za-z0-9._]{0,16}`).Draw(rt, "opt")
		val := rapid.StringMatching(`[A-Za-z0-9:/_-]{0,16}`).Draw(rt, "val")
		reason := rapid.StringMatching(`[A-Za-z0-9 ]{0,24}`).Draw(rt, "reason")
		hasCause := rapid.Bool().Draw(rt, "hasCause")
		var cause error
		if hasCause {
			cause = &object.InvalidLookupArgumentError{}
		}
		err := &blame.InvalidOptionsError{
			Option: opt,
			Value:  val,
			Reason: reason,
			Cause:  cause,
		}
		msg := err.Error()
		if msg == "" {
			rt.Fatal("InvalidOptionsError.Error() must never be empty")
		}
		if opt != "" && !strings.Contains(msg, opt) {
			rt.Fatalf("Error() = %q omitted non-empty Option %q", msg, opt)
		}
		if !errors.Is(err, blame.ErrInvalidOptions) {
			rt.Fatal("errors.Is(err, ErrInvalidOptions) must be true")
		}
		if hasCause && !errors.Is(err, object.ErrInvalidLookupArgument) {
			rt.Fatal("Unwrap must expose Cause")
		}
	})
}
