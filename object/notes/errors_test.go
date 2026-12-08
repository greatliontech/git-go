package notes

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
)

func TestErrorsAndSentinels(t *testing.T) {
	t.Parallel()

	idA := deterministicID(t, object.SHA1, 1)
	idB := deterministicID(t, object.SHA1, 2)

	sentinels := []ErrorKind{
		ErrNoteExists,
		ErrNoteNotFound,
		ErrUnknownMergeStrategy,
		ErrIncompleteResolution,
		ErrInvalidOptions,
	}
	for i, s1 := range sentinels {
		if s1.Error() == "" {
			t.Fatalf("sentinel %d has empty Error()", i)
		}
		for j, s2 := range sentinels {
			if i != j && errors.Is(s1, s2) {
				t.Fatalf("sentinel %v falsely matched %v", s1, s2)
			}
		}
	}

	cases := []struct {
		name      string
		err       error
		typedNil  error
		wantKind  ErrorKind
		wantSub   string
		nilSubstr string
	}{
		{
			name:      "NoteExistsError",
			err:       &NoteExistsError{AnnotatedID: idA, ExistingNoteID: idB},
			typedNil:  (*NoteExistsError)(nil),
			wantKind:  ErrNoteExists,
			wantSub:   idA.String(),
			nilSubstr: string(ErrNoteExists),
		},
		{
			name:      "NoteNotFoundError",
			err:       &NoteNotFoundError{AnnotatedID: idA},
			typedNil:  (*NoteNotFoundError)(nil),
			wantKind:  ErrNoteNotFound,
			wantSub:   idA.String(),
			nilSubstr: string(ErrNoteNotFound),
		},
		{
			name:      "UnknownMergeStrategyError",
			err:       &UnknownMergeStrategyError{Strategy: "bogus"},
			typedNil:  (*UnknownMergeStrategyError)(nil),
			wantKind:  ErrUnknownMergeStrategy,
			wantSub:   "bogus",
			nilSubstr: string(ErrUnknownMergeStrategy),
		},
		{
			name:      "IncompleteResolutionError",
			err:       &IncompleteResolutionError{MissingNotes: []object.ID{idA}, MissingNonNotes: []string{"README"}},
			typedNil:  (*IncompleteResolutionError)(nil),
			wantKind:  ErrIncompleteResolution,
			wantSub:   "1 unresolved note(s), 1 unresolved non-note path(s)",
			nilSubstr: string(ErrIncompleteResolution),
		},
		{
			name:      "InvalidOptionsErrorWithField",
			err:       &InvalidOptionsError{Field: "Checker", Reason: "nil"},
			typedNil:  (*InvalidOptionsError)(nil),
			wantKind:  ErrInvalidOptions,
			wantSub:   "invalid Checker: nil",
			nilSubstr: string(ErrInvalidOptions),
		},
		{
			name:      "InvalidOptionsErrorNoField",
			err:       &InvalidOptionsError{Reason: "bad"},
			typedNil:  (*InvalidOptionsError)(nil),
			wantKind:  ErrInvalidOptions,
			wantSub:   "invalid options: bad",
			nilSubstr: string(ErrInvalidOptions),
		},
	}

	for _, tc := range cases {
		if !errors.Is(tc.err, tc.wantKind) {
			t.Errorf("%s: errors.Is(%v, %v) = false", tc.name, tc.err, tc.wantKind)
		}
		for _, k := range sentinels {
			if k != tc.wantKind && errors.Is(tc.err, k) {
				t.Errorf("%s: errors.Is(%v, %v) = true", tc.name, tc.err, k)
			}
			if errors.Is(tc.typedNil, k) {
				t.Errorf("%s: typed-nil matched %v", tc.name, k)
			}
		}
		if got := tc.err.Error(); !strings.Contains(got, tc.wantSub) {
			t.Errorf("%s: Error() = %q, want substring %q", tc.name, got, tc.wantSub)
		}
		if got := tc.typedNil.Error(); got != tc.nilSubstr {
			t.Errorf("%s: typedNil.Error() = %q, want %q", tc.name, got, tc.nilSubstr)
		}
	}
}

func TestNilContextPanics(t *testing.T) {
	t.Parallel()

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected nil context to panic")
		}
		if msg, ok := r.(string); !ok || !strings.Contains(msg, "nil context.Context") {
			t.Fatalf("unexpected panic payload: %v", r)
		}
	}()
	//nolint:staticcheck // Deliberate nil context check.
	var nilCtx context.Context
	_, _ = Open(nilCtx, object.SHA1, nil)
}
