package revision_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestMessageFilterHeadersBodyEnginesAndPredicates(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-walk-message-text",
		"REQ-revision-walk-message-header",
		"REQ-revision-walk-message-body",
		"REQ-revision-walk-message-engines",
		"REQ-revision-walk-message-predicate",
		"REQ-revision-walk-message-callback",
		"REQ-revision-walk-message-profile",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	latin1 := "ISO-8859-1"
	c1 := makeCommit(t, store, 1700000111, nil, commitOpts{
		authorName: "Alice Old",
		commitName: "Bob Builder",
		message:    "initial feature\nsubsystem: alpha\n",
	})
	c2 := makeCommit(t, store, 1700000222, []object.Commit{c1}, commitOpts{
		authorName: "Carol Dev",
		commitName: "Dave Ops",
		encoding:   &latin1,
		message:    "fix bug in parser\nsubsystem: beta\n",
	})

	// 1. Missing RegexCompiler for non-fixed pattern engine returns regex.ErrCapabilityUnavailable!
	_, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c2},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				Patterns: []string{"fix"},
				Engine:   revision.PatternBRE,
			},
		},
	})
	if !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("missing RegexCompiler = %v, want regex.ErrCapabilityUnavailable", err)
	}

	// 2. PatternFixed works without RegexCompiler, including ASCII CaseFold!
	entriesFixed, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c2},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				Patterns: []string{"FIX BUG"},
				Engine:   revision.PatternFixed,
				CaseFold: true,
			},
		},
	})
	if err != nil || len(entriesFixed) != 1 || entriesFixed[0].Commit.ID() != c2.ID() {
		t.Fatalf("PatternFixed CaseFold = (%v, %v), want [c2]", entriesFixed, err)
	}

	// 3. AuthorPatterns strips timestamp after '>' so "1700000222" NEVER matches!
	entriesTs, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c2},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				AuthorPatterns: []string{"1700000"},
				Engine:         revision.PatternFixed,
			},
		},
	})
	if err != nil || len(entriesTs) != 0 {
		t.Fatalf("AuthorPatterns matched stripped timestamp: (%v, %v), want empty", entriesTs, err)
	}

	// 4. AllMatch + Invert: Invert negates body match ONLY while leaving header patterns un-inverted!
	comp := testPOSIXRegexCompiler()
	entriesInv, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c2},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				AuthorPatterns: []string{"Carol"},
				Patterns:       []string{"initial"},
				Engine:         revision.PatternERE,
				RegexCompiler:  comp,
				Invert:         true,
			},
		},
	})
	if err != nil || len(entriesInv) != 1 || entriesInv[0].Commit.ID() != c2.ID() {
		t.Fatalf("Invert with AuthorPatterns = (%v, %v), want [c2]", entriesInv, err)
	}

	entriesAll, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c2},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				Patterns:      []string{"fix bug", "subsystem: beta"},
				Engine:        revision.PatternERE,
				RegexCompiler: comp,
				AllMatch:      true,
			},
		},
	})
	if err != nil || len(entriesAll) != 1 || entriesAll[0].Commit.ID() != c2.ID() {
		t.Fatalf("AllMatch = (%v, %v), want [c2]", entriesAll, err)
	}

	// 5. EncodingConverter, IdentityMapper (mailmap), and NoteLookup seams + non-UTF8 target encoding!
	var sawSrcEnc, sawDstEnc string
	entriesSeams, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c2},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				AuthorPatterns: []string{"Alice Mapped"},
				Patterns:       []string{"reviewed-by-note"},
				Engine:         revision.PatternERE,
				RegexCompiler:  comp,
				TargetEncoding: "ISO-8859-1",
				EncodingConverter: revision.EncodingConverterFunc(func(_ context.Context, src, dst string, data []byte) ([]byte, error) {
					sawSrcEnc, sawDstEnc = src, dst
					return bytes.Clone(data), nil
				}),
				IdentityMapper: revision.IdentityMapperFunc(func(_ context.Context, identVal string) (string, error) {
					return strings.ReplaceAll(identVal, "Alice Old", "Alice Mapped"), nil
				}),
				NoteLookup: revision.NoteLookupFunc(func(_ context.Context, id object.ID) ([]byte, bool, error) {
					if id == c1.ID() {
						return []byte("reviewed-by-note\n"), true, nil
					}
					return nil, false, nil
				}),
			},
		},
	})
	if err != nil || len(entriesSeams) != 1 || entriesSeams[0].Commit.ID() != c1.ID() {
		t.Fatalf("seams walk = (%v, %v), want [c1]", entriesSeams, err)
	}
	if sawSrcEnc != "UTF-8" || sawDstEnc != "ISO-8859-1" {
		t.Fatalf("EncodingConverter saw (%q -> %q), want (UTF-8 -> ISO-8859-1)", sawSrcEnc, sawDstEnc)
	}

	// 6. Direct byte predicates (without RegexCompiler!) and predicate error propagation.
	entriesPred, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c2},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				AuthorPredicate: revision.MessagePredicateFunc(func(_ context.Context, data []byte) (bool, error) {
					// Verify timestamp after '>' was stripped!
					if !bytes.HasSuffix(data, []byte(">")) {
						t.Errorf("AuthorPredicate data = %q, expected trailing '>' without timestamp", data)
					}
					return bytes.Contains(data, []byte("Carol Dev")), nil
				}),
				CommitterPredicate: revision.MessagePredicateFunc(func(_ context.Context, data []byte) (bool, error) {
					return bytes.Contains(data, []byte("Dave Ops")), nil
				}),
				MessagePredicate: revision.MessagePredicateFunc(func(_ context.Context, data []byte) (bool, error) {
					return bytes.Contains(data, []byte("parser")), nil
				}),
			},
		},
	})
	if err != nil || len(entriesPred) != 1 || entriesPred[0].Commit.ID() != c2.ID() {
		t.Fatalf("direct predicates = (%v, %v), want [c2]", entriesPred, err)
	}

	sentinelErr := errors.New("predicate boom")
	_, _, err = revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c2},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				MessagePredicate: revision.MessagePredicateFunc(func(context.Context, []byte) (bool, error) {
					return false, sentinelErr
				}),
			},
		},
	})
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("predicate error = %v, want sentinelErr", err)
	}

	// 7. ReflogPatterns during reference history walk matches synthesized "reflog " header only.
	refMain, _ := reference.NewName("refs/heads/main")
	logs := &memReflogReader{
		histories: map[reference.Name][]reflog.Entry{
			refMain: {
				{NewID: c2.ID(), Committer: testIdent("R", 300), Message: "checkout: moving to main"},
				{NewID: c1.ID(), Committer: testIdent("R", 200), Message: "commit (initial): init"},
			},
		},
	}
	entriesReflog, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Reflog: &revision.ReflogWalk{
			Starts:  []revision.ReflogStart{{Name: refMain, Selector: revision.ReflogSelectNone}},
			Reflogs: logs,
			Objects: store,
		},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				ReflogPatterns: []string{"checkout: moving"},
				Engine:         revision.PatternFixed,
			},
		},
	})
	if err != nil || !slices.Equal([]object.ID{entriesReflog[0].Commit.ID()}, []object.ID{c2.ID()}) {
		t.Fatalf("ReflogPatterns walk = (%v, %v), want [c2]", entriesReflog, err)
	}

	// 8. Appended notes must NOT insert a spurious blank line ("\n\n") between body and note!
	cOneLiner := makeCommit(t, store, 1700000333, nil, commitOpts{message: "one-liner\n"})
	var observedBody []byte
	if _, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{cOneLiner},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				NoteLookup: revision.NoteLookupFunc(func(context.Context, object.ID) ([]byte, bool, error) {
					return []byte("reviewed\n"), true, nil
				}),
				MessagePredicate: revision.MessagePredicateFunc(func(_ context.Context, data []byte) (bool, error) {
					observedBody = bytes.Clone(data)
					return true, nil
				}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if string(observedBody) != "one-liner\nreviewed\n" {
		t.Fatalf("appended note body = %q, want %q", string(observedBody), "one-liner\nreviewed\n")
	}

	// 9. General UTF-* encoding canonicalization ("UTF16BE" == "UTF-16BE", "UTF32LE" == "UTF-32LE")
	// skips redundant EncodingConverter invocations, and PatternEngine Valid/String are accurate.
	utf16NoDash := "UTF16BE"
	cUTF16 := makeCommit(t, store, 1700000444, nil, commitOpts{
		encoding: &utf16NoDash,
		message:  "utf16be-body\n",
	})
	converterCalled := false
	if _, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{cUTF16},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				Patterns:       []string{"utf16be-body"},
				Engine:         revision.PatternFixed,
				TargetEncoding: "UTF-16BE",
				EncodingConverter: revision.EncodingConverterFunc(func(context.Context, string, string, []byte) ([]byte, error) {
					converterCalled = true
					return nil, errors.New("must not convert equivalent UTF16BE vs UTF-16BE")
				}),
			},
		},
	}); err != nil || converterCalled {
		t.Fatalf("UTF16BE vs UTF-16BE conversion = (called=%v, err=%v), want (false, nil)", converterCalled, err)
	}

	if !revision.PatternBRE.Valid() || revision.PatternBRE.String() != "bre" ||
		revision.PatternERE.String() != "ere" || revision.PatternFixed.String() != "fixed" ||
		revision.PatternPCRE.String() != "pcre" || revision.PatternEngine(99).Valid() {
		t.Fatal("unexpected PatternEngine Valid/String behavior")
	}
}
