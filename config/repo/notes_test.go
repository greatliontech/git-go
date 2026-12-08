package repo_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type sliceRefScanner struct {
	names []reference.Name
}

func (s sliceRefScanner) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	if slices.Contains(s.names, name) {
		id, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
		return reference.NewDirect(id)
	}
	return reference.Value{}, reference.ErrNotExist
}

func (s sliceRefScanner) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	id, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	val, _ := reference.NewDirect(id)
	for _, n := range s.names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if prefix == "" || len(n.String()) >= len(prefix) && n.String()[:len(prefix)] == prefix {
			if err := fn(reference.Ref{Name: n.String(), Value: val}); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestTranslateNotesRefMergeAndRewriteConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-notes-reference",
		"REQ-notes-merge-config",
		"REQ-notes-rewrite",
	)

	ctx := context.Background()

	// 1. ExpandNotesRef and TranslateNotesRef precedence: explicit > env > core.notesRef > refs/notes/commits.
	if got, err := repo.ExpandNotesRef("review"); err != nil || got.String() != "refs/notes/review" {
		t.Fatalf("ExpandNotesRef(review) = (%q, %v)", got, err)
	}
	if got, err := repo.ExpandNotesRef("notes/bugs"); err != nil || got.String() != "refs/notes/bugs" {
		t.Fatalf("ExpandNotesRef(notes/bugs) = (%q, %v)", got, err)
	}
	if got, err := repo.ExpandNotesRef("refs/notes/custom"); err != nil || got.String() != "refs/notes/custom" {
		t.Fatalf("ExpandNotesRef(refs/notes/custom) = (%q, %v)", got, err)
	}

	view := mustParseConfigView(t, config.ScopeLocal, `
[core]
	notesRef = refs/notes/from-config
[notes]
	mergeStrategy = union
	rewriteMode = cat_sort_uniq
	rewriteRef = refs/notes/*
	rewriteRef = refs/heads/ignored
[notes "review"]
	mergeStrategy = theirs
[notes "rewrite"]
	amend = true
	rebase = false
`)

	if defRef, _, err := repo.TranslateNotesRef(nil, repo.NotesRefConfigInput{}); err != nil || defRef.String() != "refs/notes/commits" {
		t.Fatalf("TranslateNotesRef(nil) = (%q, %v)", defRef, err)
	}
	if cfgRef, orig, err := repo.TranslateNotesRef(view, repo.NotesRefConfigInput{}); err != nil || orig == nil || cfgRef.String() != "refs/notes/from-config" {
		t.Fatalf("TranslateNotesRef(config) = (%q, %+v, %v)", cfgRef, orig, err)
	}
	if envRef, _, err := repo.TranslateNotesRef(view, repo.NotesRefConfigInput{
		EnvNotesRef: opt.Of("refs/notes/from-env"),
	}); err != nil || envRef.String() != "refs/notes/from-env" {
		t.Fatalf("TranslateNotesRef(env) = (%q, %v)", envRef, err)
	}
	if expRef, _, err := repo.TranslateNotesRef(view, repo.NotesRefConfigInput{
		ExplicitRef: opt.Of("explicit"),
		EnvNotesRef: opt.Of("refs/notes/from-env"),
	}); err != nil || expRef.String() != "refs/notes/explicit" {
		t.Fatalf("TranslateNotesRef(explicit) = (%q, %v)", expRef, err)
	}

	badNotesView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tnotesRef = bad..ref\n")
	if _, orig, err := repo.TranslateNotesRef(badNotesView, repo.NotesRefConfigInput{}); !errors.Is(err, config.ErrInvalidConfig) || orig == nil {
		t.Fatalf("TranslateNotesRef(invalid core.notesRef) = (%+v, %v), want ErrInvalidConfig with origin", orig, err)
	}

	// 2. TranslateNotesMergeConfig precedence: explicit > notes.<local>.mergeStrategy > notes.mergeStrategy > manual.
	if st, _, err := repo.TranslateNotesMergeConfig(nil, reference.MustNewName("refs/notes/commits"), ""); err != nil || st != notes.StrategyManual {
		t.Fatalf("TranslateNotesMergeConfig(default) = (%v, %v)", st, err)
	}
	if st, _, err := repo.TranslateNotesMergeConfig(view, reference.MustNewName("refs/notes/commits"), ""); err != nil || st != notes.StrategyUnion {
		t.Fatalf("TranslateNotesMergeConfig(notes.mergeStrategy) = (%v, %v)", st, err)
	}
	if st, _, err := repo.TranslateNotesMergeConfig(view, reference.MustNewName("refs/notes/review"), ""); err != nil || st != notes.StrategyTheirs {
		t.Fatalf("TranslateNotesMergeConfig(notes.review.mergeStrategy) = (%v, %v)", st, err)
	}
	if st, _, err := repo.TranslateNotesMergeConfig(view, reference.MustNewName("refs/notes/review"), "ours"); err != nil || st != notes.StrategyOurs {
		t.Fatalf("TranslateNotesMergeConfig(explicit) = (%v, %v)", st, err)
	}
	badMergeView := mustParseConfigView(t, config.ScopeLocal, "[notes]\n\tmergeStrategy = bogus\n")
	if _, orig, err := repo.TranslateNotesMergeConfig(badMergeView, reference.MustNewName("refs/notes/commits"), ""); !errors.Is(err, config.ErrInvalidConfig) || orig == nil {
		t.Fatalf("TranslateNotesMergeConfig(bogus) = (%+v, %v)", orig, err)
	}

	// 3. TranslateNotesRewriteConfig: globs, ignored non-notes refs, command enablement, and env overrides.
	scanner := sliceRefScanner{
		names: []reference.Name{
			reference.MustNewName("refs/heads/main"),
			reference.MustNewName("refs/notes/a"),
			reference.MustNewName("refs/notes/sub/b"),
		},
	}
	rwAmend, err := repo.TranslateNotesRewriteConfig(ctx, view, scanner, repo.NotesRewriteConfigInput{
		Command: "amend",
	})
	if err != nil || !rwAmend.Enabled || rwAmend.Mode != repo.NotesCombineCatSortUniq {
		t.Fatalf("TranslateNotesRewriteConfig(amend) = (%+v, %v)", rwAmend, err)
	}
	if len(rwAmend.Refs) != 2 || rwAmend.Refs[0].String() != "refs/notes/a" || rwAmend.Refs[1].String() != "refs/notes/sub/b" {
		t.Fatalf("rwAmend.Refs = %v", rwAmend.Refs)
	}
	if len(rwAmend.IgnoredRefs) != 1 || rwAmend.IgnoredRefs[0] != "refs/heads/ignored" {
		t.Fatalf("rwAmend.IgnoredRefs = %v", rwAmend.IgnoredRefs)
	}

	rwRebase, err := repo.TranslateNotesRewriteConfig(ctx, view, scanner, repo.NotesRewriteConfigInput{
		Command: "rebase",
	})
	if err != nil || rwRebase.Enabled || len(rwRebase.Refs) != 0 {
		t.Fatalf("TranslateNotesRewriteConfig(rebase disabled) = (%+v, %v)", rwRebase, err)
	}

	// Non-`refs/notes/` shorthand in `GIT_NOTES_REWRITE_REF` (`notes/*`) is ignored rather than expanded (`REQ-notes-rewrite`):
	rwEnv, err := repo.TranslateNotesRewriteConfig(ctx, view, scanner, repo.NotesRewriteConfigInput{
		Command:        "amend",
		EnvRewriteRef:  opt.Of("refs/notes/custom:notes/*:refs/notes/*"),
		EnvRewriteMode: opt.Of("OVERWRITE"),
	})
	if err != nil || rwEnv.Mode != repo.NotesCombineOverwrite || len(rwEnv.Refs) != 3 {
		t.Fatalf("TranslateNotesRewriteConfig(env override) = (%+v, %v)", rwEnv, err)
	}
	if len(rwEnv.IgnoredRefs) != 1 || rwEnv.IgnoredRefs[0] != "notes/*" {
		t.Fatalf("expected shorthand notes/* in IgnoredRefs, got %v", rwEnv.IgnoredRefs)
	}
	if rwEnv.Mode.CombineFunc() == nil || !rwEnv.Mode.Valid() {
		t.Fatalf("CombineFunc / Valid failed for %q", rwEnv.Mode)
	}
}

func TestPropertyExpandNotesRefIdempotentUnderRefsNotes(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		seg := rapid.StringMatching(`[a-z0-9][a-z0-9_-]{0,10}`).Draw(rt, "seg")
		n1, err := repo.ExpandNotesRef(seg)
		if err != nil {
			rt.Fatal(err)
		}
		n2, err := repo.ExpandNotesRef("notes/" + seg)
		if err != nil {
			rt.Fatal(err)
		}
		n3, err := repo.ExpandNotesRef("refs/notes/" + seg)
		if err != nil {
			rt.Fatal(err)
		}
		if n1 != n2 || n2 != n3 || n1.String() != "refs/notes/"+seg {
			rt.Fatalf("ExpandNotesRef mismatch: %q vs %q vs %q", n1, n2, n3)
		}
	})
}
