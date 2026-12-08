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

func TestModeAndStateInvariants(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-attribute-forms", "REQ-worktree-rules-pathspec")

	modes := []struct {
		mode  attr.Mode
		want  string
		valid bool
	}{
		{attr.Unspecified, "unspecified", true},
		{attr.Set, "set", true},
		{attr.Unset, "unset", true},
		{attr.Value, "value", true},
		{attr.Mode(4), "Mode(4)", false},
		{attr.Mode(99), "Mode(99)", false},
	}
	for _, tc := range modes {
		if got := tc.mode.String(); got != tc.want {
			t.Fatalf("Mode(%d).String() = %q, want %q", tc.mode, got, tc.want)
		}
		if got := tc.mode.Valid(); got != tc.valid {
			t.Fatalf("Mode(%d).Valid() = %v, want %v", tc.mode, got, tc.valid)
		}
	}

	var zero attr.State
	if zero != attr.UnspecifiedState() || zero.Mode() != attr.Unspecified || zero.Value() != "" || zero.String() != "unspecified" {
		t.Fatalf("zero State = (%v, %q, %q)", zero.Mode(), zero.Value(), zero.String())
	}
	if s := attr.SetState(); s.Mode() != attr.Set || s.Value() != "" || s.String() != "set" {
		t.Fatalf("SetState() = (%v, %q, %q)", s.Mode(), s.Value(), s.String())
	}
	if s := attr.UnsetState(); s.Mode() != attr.Unset || s.Value() != "" || s.String() != "unset" {
		t.Fatalf("UnsetState() = (%v, %q, %q)", s.Mode(), s.Value(), s.String())
	}
	if s := attr.ValueState("lf"); s.Mode() != attr.Value || s.Value() != "lf" || s.String() != `value("lf")` {
		t.Fatalf("ValueState(\"lf\") = (%v, %q, %q)", s.Mode(), s.Value(), s.String())
	}
	if s := attr.ValueState(""); s.Mode() != attr.Value || s.Value() != "" || s.String() != `value("")` {
		t.Fatalf("ValueState(\"\") = (%v, %q, %q)", s.Mode(), s.Value(), s.String())
	}
	if attr.UnspecifiedState() == attr.UnsetState() || attr.UnspecifiedState() == attr.ValueState("") || attr.UnsetState() == attr.ValueState("") {
		t.Fatal("unspecified, unset, and empty value states must all be distinct")
	}
}

func TestIsValidName(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-attribute-syntax", "REQ-worktree-rules-attr-names")

	for _, okName := range []string{"a", "text", "eol", "a_b-1.2", ".leading_dot", "_under", "Z9", "builtin_objectmode"} {
		if !attr.IsValidName(okName) {
			t.Fatalf("IsValidName(%q) = false, want true", okName)
		}
	}
	for _, badName := range []string{"", "-", "-leading", "has space", "slash/name", "colon:name", "bang!name", "eq=val", "nul\x00"} {
		if attr.IsValidName(badName) {
			t.Fatalf("IsValidName(%q) = true, want false", badName)
		}
	}
}

func TestReadersCheckAndQueryOptional(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-attribute-source",
		"REQ-pathspec-attribute-missing",
		"REQ-pathspec-attribute-failure",
		"REQ-worktree-rules-pathspec",
		"REQ-worktree-rules-query-precedence",
		"REQ-worktree-rules-name-kind",
		"REQ-worktree-rules-name-data",
	)

	ctx := context.Background()
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()

	// EmptyReader answers UnspecifiedState and honors context cancellation.
	empty := attr.EmptyReader()
	states, err := empty.CheckAttrs(ctx, "a/b.txt", []string{"text", "eol"})
	if err != nil || len(states) != 2 || states[0] != attr.UnspecifiedState() || states[1] != attr.UnspecifiedState() {
		t.Fatalf("EmptyReader.CheckAttrs = (%+v, %v)", states, err)
	}
	if _, err := empty.CheckAttrs(cancelCtx, "a/b.txt", []string{"text"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("EmptyReader.CheckAttrs(canceled) = %v, want context.Canceled", err)
	}

	// MapReader deep-clones caller input maps so subsequent mutations cannot affect answers.
	rawRules := map[string]map[string]attr.State{
		"src/main.go": {
			"text": attr.SetState(),
			"eol":  attr.ValueState("lf"),
		},
	}
	mr := attr.MapReader(rawRules)
	rawRules["src/main.go"]["text"] = attr.UnsetState()
	rawRules["other.go"] = map[string]attr.State{"text": attr.SetState()}

	states, err = attr.Check(ctx, mr, "src/main.go", "text", "eol", "missing")
	if err != nil {
		t.Fatalf("Check(MapReader) error: %v", err)
	}
	if states[0] != attr.SetState() || states[1] != attr.ValueState("lf") || states[2] != attr.UnspecifiedState() {
		t.Fatalf("Check(MapReader) = %+v", states)
	}
	otherStates, err := attr.Check(ctx, mr, "other.go", "text")
	if err != nil || otherStates[0] != attr.UnspecifiedState() {
		t.Fatalf("Check(other.go after caller map mutation) = (%+v, %v), want UnspecifiedState", otherStates, err)
	}
	if _, err := mr.CheckAttrs(cancelCtx, "src/main.go", []string{"text"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("MapReader.CheckAttrs(canceled) = %v, want context.Canceled", err)
	}

	// Precedence in Check and QueryOptional (REQ-worktree-rules-query-precedence):
	// 1. Non-tree path -> worktree.ErrOutsideRoot (ahead of invalid name & cancel).
	for _, badPath := range []string{"", "/abs", "dir/", "a//b", "./a", "a/../b", "a\x00b"} {
		if _, err := attr.Check(cancelCtx, nil, badPath, "-bad"); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("Check(%q, \"-bad\") = %v, want worktree.ErrOutsideRoot", badPath, err)
		}
		if _, err := attr.QueryOptional(cancelCtx, nil, badPath, "-bad"); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("QueryOptional(%q, \"-bad\") = %v, want worktree.ErrOutsideRoot", badPath, err)
		}
	}
	// 2. Invalid attribute name -> *attr.InvalidNameError (ahead of cancel & nil reader).
	for _, badName := range []string{"", "-unset", "!unspec", "k=v", "has space"} {
		_, err := attr.Check(cancelCtx, nil, "a.go", "text", badName)
		var invErr *attr.InvalidNameError
		if !errors.Is(err, attr.ErrInvalidName) || !errors.As(err, &invErr) || invErr.Name != badName {
			t.Fatalf("Check(badName=%q) = %v, want InvalidNameError{%q}", badName, err, badName)
		}
		_, err = attr.QueryOptional(cancelCtx, nil, "a.go", badName)
		if !errors.Is(err, attr.ErrInvalidName) || !errors.As(err, &invErr) || invErr.Name != badName {
			t.Fatalf("QueryOptional(badName=%q) = %v, want InvalidNameError{%q}", badName, err, badName)
		}
	}

	// Direct Reader interface calls on EmptyReader, MapReader, and nil ReaderFunc enforce
	// REQ-worktree-rules-query-precedence (outside-root -> invalid name -> cancellation).
	var nilReaderFn attr.ReaderFunc
	for _, rdr := range []attr.Reader{empty, mr, nilReaderFn} {
		if _, err := rdr.CheckAttrs(cancelCtx, "../outside", []string{"-bad"}); err == nil {
			t.Fatalf("%T.CheckAttrs(../outside) = nil, want outside-root error", rdr)
		}
		if _, err := rdr.CheckAttrs(cancelCtx, "src/main.go", []string{"-bad"}); !errors.Is(err, attr.ErrInvalidName) {
			t.Fatalf("%T.CheckAttrs(-bad) = %v, want ErrInvalidName", rdr, err)
		}
		if _, err := rdr.CheckAttrs(cancelCtx, "src/main.go", []string{"text"}); !errors.Is(err, context.Canceled) {
			t.Fatalf("%T.CheckAttrs(canceled) = %v, want context.Canceled", rdr, err)
		}
	}

	// Check with zero names checks ctx.Err() and returns nil, nil.
	if got, err := attr.Check(ctx, nil, "a.go"); err != nil || got != nil {
		t.Fatalf("Check(no names) = (%v, %v), want (nil, nil)", got, err)
	}
	if _, err := attr.Check(cancelCtx, nil, "a.go"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Check(canceled, no names) = %v, want context.Canceled", err)
	}

	// Check with nil reader fails with UnavailableError.
	_, err = attr.Check(ctx, nil, "a.go", "text")
	var unavail *attr.UnavailableError
	if !errors.Is(err, attr.ErrUnavailable) || !errors.As(err, &unavail) || unavail.Path != "a.go" || unavail.Attr != "text" {
		t.Fatalf("Check(nil reader) = %#v", err)
	}

	// Nil ReaderFunc also fails cleanly with ErrUnavailable instead of panicking.
	var nilFn attr.ReaderFunc
	if _, err := attr.Check(ctx, nilFn, "a.go", "text"); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("Check(nil ReaderFunc) = %v, want ErrUnavailable", err)
	}

	// Underlying error wraps into UnavailableError; existing ErrUnavailable,
	// ErrInvalidName, worktree.ErrOutsideRoot, and context cancellation pass through directly.
	sentinel := errors.New("io failure")
	failReader := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		return nil, sentinel
	})
	_, err = attr.Check(ctx, failReader, "a.go", "diff")
	if !errors.Is(err, attr.ErrUnavailable) || !errors.Is(err, sentinel) {
		t.Fatalf("Check(failReader) = %v, want ErrUnavailable wrapping sentinel", err)
	}

	preWrapped := &attr.UnavailableError{Path: "custom", Attr: "diff", Detail: "already wrapped"}
	passReader := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		return nil, preWrapped
	})
	if _, err := attr.Check(ctx, passReader, "a.go", "diff"); err != preWrapped {
		t.Fatalf("Check(preWrapped) = %v, want exact preWrapped pointer", err)
	}

	outsideErr := &worktree.WorkspaceError{Kind: worktree.ErrOutsideRoot, Path: "a.go"}
	outsideReader := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		return nil, outsideErr
	})
	if _, err := attr.Check(ctx, outsideReader, "a.go", "diff"); !errors.Is(err, worktree.ErrOutsideRoot) || errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("Check(outsideReader) = %v, want pass-through ErrOutsideRoot", err)
	}

	invRet := &attr.InvalidNameError{Name: "custom"}
	invReader := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		return nil, invRet
	})
	if _, err := attr.Check(ctx, invReader, "a.go", "diff"); !errors.Is(err, attr.ErrInvalidName) || errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("Check(invReader) = %v, want pass-through ErrInvalidName", err)
	}

	ctxFailReader := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		return nil, ctx.Err()
	})
	midCancelCtx, midCancel := context.WithCancel(ctx)
	midReader := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		midCancel()
		return ctxFailReader.CheckAttrs(midCancelCtx, path, names)
	})
	if _, err := attr.Check(midCancelCtx, midReader, "a.go", "diff"); !errors.Is(err, context.Canceled) || errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("Check(mid-call cancellation) = %v, want context.Canceled without ErrUnavailable", err)
	}

	// Wrong answer count fails with UnavailableError.
	shortReader := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		return []attr.State{attr.SetState()}, nil
	})
	_, err = attr.Check(ctx, shortReader, "a.go", "text", "eol")
	if !errors.Is(err, attr.ErrUnavailable) || !strings.Contains(err.Error(), "1 answers for 2 requested attributes") {
		t.Fatalf("Check(shortReader) = %v", err)
	}

	// Mutating reader cannot corrupt caller-owned names slice or UnavailableError.Attr.
	callerNames := []string{"text", "eol"}
	mutatingReader := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		names[0] = "corrupted"
		return nil, sentinel
	})
	_, err = attr.Check(ctx, mutatingReader, "a.go", callerNames...)
	if callerNames[0] != "text" || callerNames[1] != "eol" {
		t.Fatalf("Check allowed Reader to mutate caller slice: %v", callerNames)
	}
	if !errors.As(err, &unavail) || unavail.Attr != "text" {
		t.Fatalf("Check(mutatingReader) UnavailableError = %+v, want Attr=\"text\"", unavail)
	}

	// Nil ctx panics on both Check and QueryOptional.
	for _, fn := range []func(){
		func() {
			var nilCtx context.Context
			_, _ = attr.Check(nilCtx, nil, "a.go", "diff")
		},
		func() {
			var nilCtx context.Context
			_, _ = attr.QueryOptional(nilCtx, nil, "a.go", "diff")
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected panic on nil context")
				}
			}()
			fn()
		}()
	}

	if _, err := attr.QueryOptional(cancelCtx, nil, "a.go", "diff"); !errors.Is(err, context.Canceled) {
		t.Fatalf("QueryOptional(canceled, nil reader) = %v, want context.Canceled", err)
	}
	if st, err := attr.QueryOptional(ctx, nil, "a.go", "diff"); err != nil || st != attr.UnspecifiedState() {
		t.Fatalf("QueryOptional(nil reader) = (%v, %v), want (UnspecifiedState, nil)", st, err)
	}
	if _, err := attr.QueryOptional(cancelCtx, mr, "src/main.go", "text"); !errors.Is(err, context.Canceled) {
		t.Fatalf("QueryOptional(canceled, non-nil reader) = %v, want context.Canceled", err)
	}
	if st, err := attr.QueryOptional(ctx, mr, "src/main.go", "eol"); err != nil || st != attr.ValueState("lf") {
		t.Fatalf("QueryOptional(eol) = (%v, %v), want ValueState(\"lf\")", st, err)
	}
	if _, err := attr.QueryOptional(ctx, failReader, "src/main.go", "eol"); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("QueryOptional(failReader) = %v, want ErrUnavailable", err)
	}
}

func TestRapidAttrProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-attribute-forms",
		"REQ-pathspec-attribute-syntax",
		"REQ-pathspec-attribute-source",
		"REQ-worktree-rules-attr-names",
		"REQ-worktree-rules-pathspec",
	)

	rapid.Check(t, func(t *rapid.T) {
		raw := string(rapid.SliceOfN(rapid.Byte(), 0, 16).Draw(t, "rawName"))
		gotValid := attr.IsValidName(raw)
		wantValid := len(raw) > 0 && raw[0] != '-'
		for i := 0; i < len(raw) && wantValid; i++ {
			c := raw[i]
			wantValid = (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_'
		}
		if gotValid != wantValid {
			t.Fatalf("IsValidName(%q) = %v, want %v", raw, gotValid, wantValid)
		}

		choice := rapid.IntRange(0, 3).Draw(t, "stateChoice")
		val := rapid.String().Draw(t, "val")
		var st attr.State
		switch choice {
		case 0:
			st = attr.UnspecifiedState()
		case 1:
			st = attr.SetState()
		case 2:
			st = attr.UnsetState()
		case 3:
			st = attr.ValueState(val)
		}
		if !st.Mode().Valid() {
			t.Fatalf("State.Mode() %v must always be valid", st.Mode())
		}
		if st.Mode() != attr.Value && st.Value() != "" {
			t.Fatalf("non-Value State %v must have empty Value(), got %q", st.Mode(), st.Value())
		}
		if st.Mode() == attr.Value && st.Value() != val {
			t.Fatalf("ValueState(%q).Value() = %q", val, st.Value())
		}

		path := rapid.SampledFrom([]string{"a.txt", "dir/b.go"}).Draw(t, "path")
		attrName := rapid.SampledFrom([]string{"text", "eol", "diff"}).Draw(t, "attrName")
		rules := map[string]map[string]attr.State{
			path: {attrName: st},
		}
		mr := attr.MapReader(rules)
		rules[path][attrName] = attr.SetState()

		gotSt, err := attr.QueryOptional(context.Background(), mr, path, attrName)
		if err != nil || gotSt != st {
			t.Fatalf("QueryOptional = (%v, %v), want (%v, nil)", gotSt, err, st)
		}
	})
}
