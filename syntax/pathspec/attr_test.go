package pathspec_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/diff"
	"testing"

	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestAttrPredicatesAndValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-attribute-forms", "REQ-pathspec-attribute-syntax")

	validPreds := []struct {
		pred  pathspec.AttrPredicate
		match attr.State
		miss  attr.State
	}{
		{
			pred:  pathspec.AttrPredicate{Name: "text", Mode: attr.Set},
			match: attr.SetState(),
			miss:  attr.UnsetState(),
		},
		{
			pred:  pathspec.AttrPredicate{Name: "text", Mode: attr.Unset},
			match: attr.UnsetState(),
			miss:  attr.SetState(),
		},
		{
			pred:  pathspec.AttrPredicate{Name: "text", Mode: attr.Unspecified},
			match: attr.UnspecifiedState(),
			miss:  attr.SetState(),
		},
		{
			pred:  pathspec.AttrPredicate{Name: "eol", Mode: attr.Value, Value: "lf,cr_1-2"},
			match: attr.ValueState("lf,cr_1-2"),
			miss:  attr.ValueState("crlf"),
		},
	}
	for _, tc := range validPreds {
		if err := tc.pred.Validate(); err != nil {
			t.Fatalf("Validate(%+v) unexpected error: %v", tc.pred, err)
		}
		if !tc.pred.Matches(tc.match) {
			t.Fatalf("Matches(%+v, %+v) = false, want true", tc.pred, tc.match)
		}
		if tc.pred.Matches(tc.miss) {
			t.Fatalf("Matches(%+v, %+v) = true, want false", tc.pred, tc.miss)
		}
	}

	if err := pathspec.ValidateAttrValue("a,B_0-9"); err != nil {
		t.Fatalf("ValidateAttrValue valid: %v", err)
	}
	if err := pathspec.ValidateAttrValue("bad/slash"); !errors.Is(err, pathspec.ErrInvalidPathspec) {
		t.Fatalf("ValidateAttrValue(\"bad/slash\") = %v, want ErrInvalidPathspec", err)
	}

	invalidPreds := []pathspec.AttrPredicate{
		{Name: "", Mode: attr.Set},
		{Name: "-bad", Mode: attr.Set},
		{Name: "text", Mode: attr.Set, Value: "nonempty"},
		{Name: "eol", Mode: attr.Value, Value: "bad/slash"},
		{Name: "text", Mode: attr.Mode(77)},
	}
	for _, bad := range invalidPreds {
		if err := bad.Validate(); !errors.Is(err, pathspec.ErrInvalidPathspec) {
			t.Fatalf("Validate(%+v) = %v, want ErrInvalidPathspec", bad, err)
		}
	}
}

func TestAttrMatchingMissingAndFailure(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-attribute-forms",
		"REQ-pathspec-attribute-source",
		"REQ-pathspec-attribute-missing",
		"REQ-pathspec-attribute-failure",
		"REQ-pathspec-match-outcomes",
	)

	ps := mustNew(t, pathspec.Spec{
		EmptyScope: pathspec.ScopeWholeTree,
		Items: []pathspec.ItemSpec{{
			Path: "*.go",
			Attrs: []pathspec.AttrPredicate{
				{Name: "text", Mode: attr.Set},
				{Name: "binary", Mode: attr.Unset},
				{Name: "custom", Mode: attr.Unspecified},
				{Name: "eol", Mode: attr.Value, Value: "lf"},
			},
		}},
	})

	// Missing attr.Reader fails with attr.ErrUnavailable (REQ-pathspec-attribute-missing).
	_, err := ps.Match(context.Background(), "main.go", diff.SubjectRegular, nil)
	if !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("Match with nil attr.Reader = %v, want attr.ErrUnavailable", err)
	}

	// Available EmptyReader answers unspecified and does not fail (misses 'text').
	how, err := ps.Match(context.Background(), "main.go", diff.SubjectRegular, attr.EmptyReader())
	if err != nil || how != pathspec.MatchNone {
		t.Fatalf("Match with EmptyReader = (%v, %v), want (MatchNone, nil)", how, err)
	}

	// Matching all conjoined predicates succeeds (REQ-pathspec-attribute-forms).
	rules := attr.MapReader(map[string]map[string]attr.State{
		"main.go": {
			"text":   attr.SetState(),
			"binary": attr.UnsetState(),
			"eol":    attr.ValueState("lf"),
		},
	})
	how, err = ps.Match(context.Background(), "main.go", diff.SubjectRegular, rules)
	if err != nil || how != pathspec.MatchWildcard {
		t.Fatalf("Match with matching rules = (%v, %v), want (MatchWildcard, nil)", how, err)
	}

	// Underlying reader error wraps into *attr.UnavailableError with path and cause (REQ-pathspec-attribute-failure).
	sentinel := errors.New("disk I/O failure")
	failingReader := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		return nil, sentinel
	})
	_, err = ps.Match(context.Background(), "main.go", diff.SubjectRegular, failingReader)
	if !errors.Is(err, attr.ErrUnavailable) || !errors.Is(err, sentinel) {
		t.Fatalf("Match with failing reader = %v, want attr.ErrUnavailable wrapping sentinel", err)
	}
	var attrErr *attr.UnavailableError
	if !errors.As(err, &attrErr) || attrErr.Path != "main.go" {
		t.Fatalf("UnavailableError = %#v, want Path=\"main.go\"", attrErr)
	}

	// Wrong answer count from reader fails with attr.ErrUnavailable.
	shortReader := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		return []attr.State{attr.SetState()}, nil
	})
	if _, err := ps.Match(context.Background(), "main.go", diff.SubjectRegular, shortReader); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("Match with wrong answer length = %v, want attr.ErrUnavailable", err)
	}
}

func TestRapidAttrPredicateMatches(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-attribute-forms", "REQ-pathspec-attribute-syntax")

	rapid.Check(t, func(t *rapid.T) {
		rawVal := string(rapid.SliceOfN(rapid.Byte(), 0, 12).Draw(t, "rawVal"))
		err := pathspec.ValidateAttrValue(rawVal)
		wantOK := true
		for i := 0; i < len(rawVal); i++ {
			c := rawVal[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9') || c == ',' || c == '-' || c == '_') {
				wantOK = false
				break
			}
		}
		if (err == nil) != wantOK {
			t.Fatalf("ValidateAttrValue(%q) = %v, wantOK=%v", rawVal, err, wantOK)
		}
	})
}
