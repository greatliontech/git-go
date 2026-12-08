package mailmap_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/mailmap"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorTypesAndNilReceivers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-outcomes",
		"REQ-mailmap-precedence",
		"REQ-mailmap-error-data",
	)

	if got := mailmap.ErrInvalidOptions.Error(); got != "rules/mailmap: invalid options" || mailmap.ErrInvalidOptions.String() != got {
		t.Fatalf("ErrInvalidOptions.Error()/String() = %q / %q", got, mailmap.ErrInvalidOptions.String())
	}

	var nilOptErr *mailmap.InvalidOptionsError
	if nilOptErr.Kind() != "" {
		t.Fatalf("nil *InvalidOptionsError.Kind() = %q, want empty", nilOptErr.Kind())
	}
	if nilOptErr.Is(mailmap.ErrInvalidOptions) {
		t.Fatal("nil *InvalidOptionsError.Is(ErrInvalidOptions) must be false")
	}
	if nilOptErr.Unwrap() != nil {
		t.Fatal("nil *InvalidOptionsError.Unwrap() must be nil")
	}
	if got := nilOptErr.Error(); got != mailmap.ErrInvalidOptions.Error() {
		t.Fatalf("nil *InvalidOptionsError.Error() = %q", got)
	}

	cause := errors.New("root cause")
	optCases := []struct {
		name string
		err  *mailmap.InvalidOptionsError
		subs []string
	}{
		{
			name: "all fields",
			err: &mailmap.InvalidOptionsError{
				Option: "Origin",
				Value:  "SourceKind(9)",
				Reason: "invalid source origin kind",
				Cause:  cause,
			},
			subs: []string{"Origin=\"SourceKind(9)\"", "invalid source origin kind", "root cause"},
		},
		{
			name: "option and reason",
			err: &mailmap.InvalidOptionsError{
				Option: "Worktree",
				Reason: "nil workspace",
			},
			subs: []string{"(Worktree)", "nil workspace"},
		},
		{
			name: "value only",
			err: &mailmap.InvalidOptionsError{
				Value: "bad-val",
			},
			subs: []string{"(\"bad-val\")"},
		},
		{
			name: "empty",
			err:  &mailmap.InvalidOptionsError{},
			subs: []string{"rules/mailmap: invalid options"},
		},
	}
	for _, tc := range optCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.err.Kind() != mailmap.ErrInvalidOptions || !errors.Is(tc.err, mailmap.ErrInvalidOptions) {
				t.Fatal("expected Kind() == ErrInvalidOptions and errors.Is(err, ErrInvalidOptions)")
			}
			if errors.Is(tc.err, object.ErrUnexpectedObjectType) {
				t.Fatal("InvalidOptionsError must not match object.ErrUnexpectedObjectType")
			}
			msg := tc.err.Error()
			for _, sub := range tc.subs {
				if !strings.Contains(msg, sub) {
					t.Fatalf("Error() = %q, missing substring %q", msg, sub)
				}
			}
		})
	}
	if !errors.Is(optCases[0].err, cause) {
		t.Fatal("InvalidOptionsError must unwrap Cause")
	}

	var nilSrcErr *mailmap.SourceError
	if nilSrcErr.Unwrap() != nil {
		t.Fatal("nil *SourceError.Unwrap() must be nil")
	}
	if got := nilSrcErr.Error(); got != "rules/mailmap: source error" {
		t.Fatalf("nil *SourceError.Error() = %q", got)
	}

	store := newMemObjectStore(object.SHA1)
	emptyTree := mustBuildTree(t, store)
	unexpectedErr := &object.UnexpectedObjectTypeError{
		ID:       emptyTree.ID(),
		Expected: object.KindBlob,
		Actual:   object.KindTree,
	}
	origin := mailmap.SourceOrigin{
		Kind:   mailmap.SourceBlob,
		Name:   "HEAD:",
		Detail: "mailmap.blob",
	}
	srcErr := &mailmap.SourceError{
		Origin: origin,
		Err:    unexpectedErr,
	}
	if !errors.Is(srcErr, object.ErrUnexpectedObjectType) {
		t.Fatal("SourceError must preserve object.ErrUnexpectedObjectType via Unwrap")
	}
	var gotUnexpected *object.UnexpectedObjectTypeError
	if !errors.As(srcErr, &gotUnexpected) || gotUnexpected.ID != emptyTree.ID() || gotUnexpected.Actual != object.KindTree {
		t.Fatalf("errors.As(*UnexpectedObjectTypeError) = %+v", gotUnexpected)
	}
	var gotSrcErr *mailmap.SourceError
	if !errors.As(srcErr, &gotSrcErr) || gotSrcErr.Origin != origin {
		t.Fatalf("errors.As(*SourceError) = %+v", gotSrcErr)
	}
	if !strings.Contains(srcErr.Error(), "blob:HEAD: (mailmap.blob)") {
		t.Fatalf("SourceError.Error() = %q, want formatted origin", srcErr.Error())
	}

	wsErr := &worktree.WorkspaceError{
		Kind: worktree.ErrOutsideRoot,
		Op:   "lstat",
		Path: "../escape",
	}
	wrappedWS := &mailmap.SourceError{Err: wsErr}
	if !errors.Is(wrappedWS, worktree.ErrOutsideRoot) {
		t.Fatal("SourceError must preserve worktree.ErrOutsideRoot")
	}
	if !strings.Contains(wrappedWS.Error(), "outside root") {
		t.Fatalf("wrappedWS.Error() = %q", wrappedWS.Error())
	}

	originOnlyErr := &mailmap.SourceError{Origin: mailmap.SourceOrigin{Kind: mailmap.SourceFile, Name: "extra.map"}}
	if !strings.Contains(originOnlyErr.Error(), "file:extra.map") {
		t.Fatalf("originOnlyErr.Error() = %q", originOnlyErr.Error())
	}
	emptySrcErr := &mailmap.SourceError{}
	if got := emptySrcErr.Error(); got != "rules/mailmap: source error" {
		t.Fatalf("emptySrcErr.Error() = %q", got)
	}

	canceledSrcErr := &mailmap.SourceError{
		Origin: mailmap.SourceOrigin{Kind: mailmap.SourceWorktree, Name: ".mailmap"},
		Err:    context.Canceled,
	}
	if !errors.Is(canceledSrcErr, context.Canceled) {
		t.Fatal("SourceError must preserve context.Canceled")
	}
}

func TestSourceKindAndOriginFormatting(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-mailmap-error-data")

	kindCases := []struct {
		kind  mailmap.SourceKind
		valid bool
		text  string
	}{
		{0, false, "unset"},
		{mailmap.SourceWorktree, true, "worktree"},
		{mailmap.SourceTree, true, "tree"},
		{mailmap.SourceBlob, true, "blob"},
		{mailmap.SourceFile, true, "file"},
		{mailmap.SourceBytes, true, "bytes"},
		{mailmap.SourceKind(42), false, "SourceKind(42)"},
	}
	for _, tc := range kindCases {
		if got := tc.kind.Valid(); got != tc.valid {
			t.Fatalf("SourceKind(%d).Valid() = %v, want %v", tc.kind, got, tc.valid)
		}
		if got := tc.kind.String(); got != tc.text {
			t.Fatalf("SourceKind(%d).String() = %q, want %q", tc.kind, got, tc.text)
		}
	}

	var zero mailmap.SourceOrigin
	if !zero.IsZero() || zero.String() != "" {
		t.Fatalf("zero SourceOrigin = (%v, %q)", zero.IsZero(), zero.String())
	}

	originCases := []struct {
		origin mailmap.SourceOrigin
		want   string
	}{
		{
			origin: mailmap.SourceOrigin{Kind: mailmap.SourceWorktree},
			want:   "worktree",
		},
		{
			origin: mailmap.SourceOrigin{Kind: mailmap.SourceWorktree, Name: ".mailmap"},
			want:   "worktree:.mailmap",
		},
		{
			origin: mailmap.SourceOrigin{Kind: mailmap.SourceBytes, Detail: "inline"},
			want:   "bytes (inline)",
		},
		{
			origin: mailmap.SourceOrigin{Kind: mailmap.SourceFile, Name: "corp.map", Detail: "mailmap.file"},
			want:   "file:corp.map (mailmap.file)",
		},
	}
	for _, tc := range originCases {
		if tc.origin.IsZero() {
			t.Fatalf("expected non-zero origin for %+v", tc.origin)
		}
		if got := tc.origin.String(); got != tc.want {
			t.Fatalf("%+v.String() = %q, want %q", tc.origin, got, tc.want)
		}
	}
}

func TestSourceErrorRapidPreservesWrappedError(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-outcomes",
		"REQ-mailmap-error-data",
	)

	rapid.Check(t, func(t *rapid.T) {
		kindVal := rapid.Uint8Range(0, 7).Draw(t, "kind")
		name := rapid.StringN(0, 16, 32).Draw(t, "name")
		detail := rapid.StringN(0, 16, 32).Draw(t, "detail")
		origin := mailmap.SourceOrigin{
			Kind:   mailmap.SourceKind(kindVal),
			Name:   name,
			Detail: detail,
		}
		leaf := &worktree.WorkspaceError{
			Kind: worktree.ErrStorageFailure,
			Op:   "read",
			Path: ".mailmap",
		}
		wrapped := &mailmap.SourceError{
			Origin: origin,
			Err:    leaf,
		}
		if !errors.Is(wrapped, worktree.ErrStorageFailure) {
			t.Fatal("wrapped SourceError lost worktree.ErrStorageFailure")
		}
		if errors.Is(wrapped, mailmap.ErrInvalidOptions) {
			t.Fatal("SourceError falsely matched ErrInvalidOptions")
		}
		var out *mailmap.SourceError
		if !errors.As(wrapped, &out) || out.Origin != origin {
			t.Fatalf("errors.As(*SourceError) origin mismatch: got %+v, want %+v", out, origin)
		}
		if origin.IsZero() != (kindVal == 0 && name == "" && detail == "") {
			t.Fatalf("IsZero mismatch for %+v", origin)
		}
	})
}
