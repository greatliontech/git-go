package config_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestEditBytesSequenceAndPreservation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-set",
		"REQ-config-add",
		"REQ-config-unset",
		"REQ-config-unset-all",
		"REQ-config-replace-all",
		"REQ-config-rename-section",
		"REQ-config-copy-section",
		"REQ-config-remove-section",
		"REQ-config-section-absent",
		"REQ-config-edit-zero",
		"REQ-config-edit-preserve",
		"REQ-config-edit-records",
		"REQ-config-edit-insertion",
		"REQ-config-edit-encoding",
		"REQ-config-edit-header-encoding",
		"REQ-config-value-pattern",
		"REQ-config-pattern-invalid",
		"REQ-config-pattern-edit",
		"REQ-config-comment",
		"REQ-config-precedence",
	)

	orig := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"}

	// Multi-step section casing, negated selector, and inline comment editing sequence.
	var buf []byte
	var err error

	// 1. initial: git config section.penguin "little blue"
	buf, err = config.EditBytes(buf, orig, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustParseKey("section.penguin"),
		Value: "little blue",
	})
	if err != nil {
		t.Fatalf("step 1 failed: %v", err)
	}
	want1 := "[section]\n\tpenguin = little blue\n"
	if string(buf) != want1 {
		t.Fatalf("step 1:\ngot:\n%s\nwant:\n%s", string(buf), want1)
	}

	// 2. mixed case: git config Section.Movie BadPhysics
	buf, err = config.EditBytes(buf, orig, config.EditOp{
		Kind:       config.EditSet,
		Key:        config.MustParseKey("Section.Movie"),
		RawSection: "Section",
		RawName:    "Movie",
		Value:      "BadPhysics",
	})
	if err != nil {
		t.Fatalf("step 2 failed: %v", err)
	}
	want2 := "[section]\n\tpenguin = little blue\n\tMovie = BadPhysics\n"
	if string(buf) != want2 {
		t.Fatalf("step 2:\ngot:\n%s\nwant:\n%s", string(buf), want2)
	}

	// 3. similar section: git config Sections.WhatEver Second
	buf, err = config.EditBytes(buf, orig, config.EditOp{
		Kind:       config.EditSet,
		Key:        config.MustParseKey("Sections.WhatEver"),
		RawSection: "Sections",
		RawName:    "WhatEver",
		Value:      "Second",
	})
	if err != nil {
		t.Fatalf("step 3 failed: %v", err)
	}
	want3 := "[section]\n\tpenguin = little blue\n\tMovie = BadPhysics\n[Sections]\n\tWhatEver = Second\n"
	if string(buf) != want3 {
		t.Fatalf("step 3:\ngot:\n%s\nwant:\n%s", string(buf), want3)
	}

	// 4. uppercase section: git config SECTION.UPPERCASE true
	buf, err = config.EditBytes(buf, orig, config.EditOp{
		Kind:       config.EditSet,
		Key:        config.MustParseKey("SECTION.UPPERCASE"),
		RawSection: "SECTION",
		RawName:    "UPPERCASE",
		Value:      "true",
	})
	if err != nil {
		t.Fatalf("step 4 failed: %v", err)
	}
	want4 := "[section]\n\tpenguin = little blue\n\tMovie = BadPhysics\n\tUPPERCASE = true\n[Sections]\n\tWhatEver = Second\n"
	if string(buf) != want4 {
		t.Fatalf("step 4:\ngot:\n%s\nwant:\n%s", string(buf), want4)
	}

	// 5. replace with non-match (!blue) -> appends kingpin, then (!kingpin) -> replaces little blue with very blue.
	selNotBlue, err := config.CompileValueSelector(context.Background(), "!blue", false, newPOSIXTestCompiler())
	if err != nil {
		t.Fatalf("CompileValueSelector(!blue): %v", err)
	}
	buf, err = config.EditBytes(buf, orig, config.EditOp{
		Kind:     config.EditSet,
		Key:      config.MustParseKey("section.penguin"),
		Value:    "kingpin",
		Selector: selNotBlue,
	})
	if err != nil {
		t.Fatalf("step 5a failed: %v", err)
	}
	selNotKingpin, err := config.CompileValueSelector(context.Background(), "!kingpin", false, newPOSIXTestCompiler())
	if err != nil {
		t.Fatalf("CompileValueSelector(!kingpin): %v", err)
	}
	buf, err = config.EditBytes(buf, orig, config.EditOp{
		Kind:     config.EditSet,
		Key:      config.MustParseKey("section.penguin"),
		Value:    "very blue",
		Selector: selNotKingpin,
	})
	if err != nil {
		t.Fatalf("step 5b failed: %v", err)
	}

	// 6. append comments across unspaced, #-prefixed, and tab-indented forms.
	buf, err = config.EditBytes(buf, orig, config.EditOp{
		Kind:    config.EditReplaceAll,
		Key:     config.MustParseKey("section.penguin"),
		Value:   "gentoo",
		Comment: opt.Of("Pygoscelis papua"),
	})
	if err != nil {
		t.Fatalf("step 6a failed: %v", err)
	}
	buf, err = config.EditBytes(buf, orig, config.EditOp{
		Kind:    config.EditSet,
		Key:     config.MustParseKey("section.disposition"),
		Value:   "peckish",
		Comment: opt.Of("find fish"),
	})
	if err != nil {
		t.Fatalf("step 6b failed: %v", err)
	}
	buf, err = config.EditBytes(buf, orig, config.EditOp{
		Kind:    config.EditSet,
		Key:     config.MustParseKey("section.foo"),
		Value:   "bar",
		Comment: opt.Of("#abc"),
	})
	if err != nil {
		t.Fatalf("step 6c failed: %v", err)
	}
	buf, err = config.EditBytes(buf, orig, config.EditOp{
		Kind:    config.EditSet,
		Key:     config.MustParseKey("section.spsp"),
		Value:   "value",
		Comment: opt.Of("and comment"),
	})
	if err != nil {
		t.Fatalf("step 6d failed: %v", err)
	}
	buf, err = config.EditBytes(buf, orig, config.EditOp{
		Kind:    config.EditSet,
		Key:     config.MustParseKey("section.htsp"),
		Value:   "value",
		Comment: opt.Of("\t# and comment"),
	})
	if err != nil {
		t.Fatalf("step 6e failed: %v", err)
	}

	want6 := "[section]\n" +
		"\tMovie = BadPhysics\n" +
		"\tUPPERCASE = true\n" +
		"\tpenguin = gentoo # Pygoscelis papua\n" +
		"\tdisposition = peckish # find fish\n" +
		"\tfoo = bar #abc\n" +
		"\tspsp = value # and comment\n" +
		"\thtsp = value\t# and comment\n" +
		"[Sections]\n" +
		"\tWhatEver = Second\n"
	if string(buf) != want6 {
		t.Fatalf("step 6:\ngot:\n%s\nwant:\n%s", string(buf), want6)
	}
}

func TestEditBytesSectionAndKeyOperations(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-unset",
		"REQ-config-unset-all",
		"REQ-config-replace-all",
		"REQ-config-rename-section",
		"REQ-config-copy-section",
		"REQ-config-remove-section",
		"REQ-config-section-absent",
		"REQ-config-edit-preserve",
		"REQ-config-edit-records",
		"REQ-config-edit-insertion",
	)

	orig := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"}

	// Multivar replace-all, same-line section entry replacement, and unset.
	initial := "[beta] ; silly comment # another comment\n" +
		"noIndent= sillyValue ; 'nother silly comment\n" +
		"\n" +
		"# empty line\n" +
		"\t\t; comment\n" +
		"\t\thaha   =\"beta\" # last silly comment\n" +
		"haha = hello\n" +
		"\thaha = bello\n" +
		"[nextSection] noNewline = ouch\n"

	// 1. replace-all beta.haha -> gamma (replaces at the last selected position).
	buf, err := config.EditBytes([]byte(initial), orig, config.EditOp{
		Kind:  config.EditReplaceAll,
		Key:   config.MustParseKey("beta.haha"),
		Value: "gamma",
	})
	if err != nil {
		t.Fatalf("replace-all failed: %v", err)
	}
	wantReplaceAll := "[beta] ; silly comment # another comment\n" +
		"noIndent= sillyValue ; 'nother silly comment\n" +
		"\n" +
		"# empty line\n" +
		"\t\t; comment\n" +
		"\thaha = gamma\n" +
		"[nextSection] noNewline = ouch\n"
	if string(buf) != wantReplaceAll {
		t.Fatalf("replace-all:\ngot:\n%s\nwant:\n%s", string(buf), wantReplaceAll)
	}

	// 2. set nextsection.nonewline -> wow (replaces same-line entry after [nextSection]).
	buf, err = config.EditBytes(buf, orig, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustParseKey("nextsection.nonewline"),
		Value: "wow",
	})
	if err != nil {
		t.Fatalf("set same-line entry failed: %v", err)
	}
	wantSameLine := "[beta] ; silly comment # another comment\n" +
		"noIndent= sillyValue ; 'nother silly comment\n" +
		"\n" +
		"# empty line\n" +
		"\t\t; comment\n" +
		"\thaha = gamma\n" +
		"[nextSection]\n" +
		"\tnonewline = wow\n"
	if string(buf) != wantSameLine {
		t.Fatalf("same-line set:\ngot:\n%s\nwant:\n%s", string(buf), wantSameLine)
	}

	// 3. RenameSection, CopySection, and RemoveSection preserving standalone comments.
	secInput := "# top comment\n" +
		"[branch \"old\"]\n" +
		"\tremote = origin\n" +
		"\t# standalone comment inside branch.old\n" +
		"\tmerge = refs/heads/old\n" +
		"[core]\n" +
		"\tbare = false\n"

	copied, err := config.EditBytes([]byte(secInput), orig, config.EditOp{
		Kind:       config.EditCopySection,
		OldSection: config.MustNewSection("branch", "old"),
		NewSection: config.MustNewSection("branch", "copied"),
	})
	if err != nil {
		t.Fatalf("CopySection failed: %v", err)
	}
	wantCopied := "# top comment\n" +
		"[branch \"old\"]\n" +
		"\tremote = origin\n" +
		"\t# standalone comment inside branch.old\n" +
		"\tmerge = refs/heads/old\n" +
		"[branch \"copied\"]\n" +
		"\tremote = origin\n" +
		"\t# standalone comment inside branch.old\n" +
		"\tmerge = refs/heads/old\n" +
		"[core]\n" +
		"\tbare = false\n"
	if string(copied) != wantCopied {
		t.Fatalf("CopySection:\ngot:\n%s\nwant:\n%s", string(copied), wantCopied)
	}

	renamed, err := config.EditBytes(copied, orig, config.EditOp{
		Kind:       config.EditRenameSection,
		OldSection: config.MustNewSection("branch", "old"),
		NewSection: config.MustNewSection("branch", "renamed"),
	})
	if err != nil {
		t.Fatalf("RenameSection failed: %v", err)
	}
	wantRenamed := "# top comment\n" +
		"[branch \"renamed\"]\n" +
		"\tremote = origin\n" +
		"\t# standalone comment inside branch.old\n" +
		"\tmerge = refs/heads/old\n" +
		"[branch \"copied\"]\n" +
		"\tremote = origin\n" +
		"\t# standalone comment inside branch.old\n" +
		"\tmerge = refs/heads/old\n" +
		"[core]\n" +
		"\tbare = false\n"
	if string(renamed) != wantRenamed {
		t.Fatalf("RenameSection:\ngot:\n%s\nwant:\n%s", string(renamed), wantRenamed)
	}

	removed, err := config.EditBytes(renamed, orig, config.EditOp{
		Kind:       config.EditRemoveSection,
		OldSection: config.MustNewSection("branch", "renamed"),
	})
	if err != nil {
		t.Fatalf("RemoveSection failed: %v", err)
	}
	wantRemoved := "# top comment\n" +
		"\t# standalone comment inside branch.old\n" +
		"[branch \"copied\"]\n" +
		"\tremote = origin\n" +
		"\t# standalone comment inside branch.old\n" +
		"\tmerge = refs/heads/old\n" +
		"[core]\n" +
		"\tbare = false\n"
	if string(removed) != wantRemoved {
		t.Fatalf("RemoveSection:\ngot:\n%s\nwant:\n%s", string(removed), wantRemoved)
	}
}

func TestEditPrecedenceAndConflicts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-precedence",
		"REQ-config-blob-readonly",
		"REQ-config-section-absent",
		"REQ-config-edit-zero",
		"REQ-config-value-edit",
		"REQ-config-edit-origin",
	)

	fileOrigin := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"}
	blobOrigin := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindBlob, Name: "HEAD:.gitmodules"}
	brokenSyntax := []byte("not valid config syntax\n")

	// 1. Invalid key precedes syntax error and blob read-only check (REQ-config-precedence).
	_, err := config.EditBytes(brokenSyntax, blobOrigin, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.Key{},
		Value: "x\x00y",
	})
	if !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("expected ErrInvalidKey to take precedence, got %v", err)
	}

	// 2. Invalid pattern precedes syntax error (REQ-config-precedence).
	badSel, selErr := config.CompileValueSelector(context.Background(), "[unclosed", false, newPOSIXTestCompiler())
	if !errors.Is(selErr, config.ErrInvalidPattern) {
		t.Fatalf("expected ErrInvalidPattern from CompileValueSelector, got %v", selErr)
	}
	_, err = config.EditBytes(brokenSyntax, fileOrigin, config.EditOp{
		Kind:     config.EditSet,
		Key:      config.MustParseKey("core.bare"),
		Value:    "true",
		Selector: badSel,
	})
	if !errors.Is(err, config.ErrInvalidPattern) {
		t.Fatalf("expected ErrInvalidPattern to take precedence over syntax error, got %v", err)
	}

	// 3. Blob read-only rejection (REQ-config-blob-readonly).
	_, err = config.EditBytes([]byte("[core]\n\tbare = true\n"), blobOrigin, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustParseKey("core.bare"),
		Value: "false",
	})
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig on blob edit, got %v", err)
	}

	// 4. Syntax error precedes selection conflict (REQ-config-precedence).
	_, err = config.EditBytes(brokenSyntax, fileOrigin, config.EditOp{
		Kind: config.EditUnset,
		Key:  config.MustParseKey("core.missing"),
	})
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig syntax error before ErrConflict, got %v", err)
	}

	// 5. Conflict cases: Set on multivar, Unset on 0 or 2 matches, UnsetAll on 0, section absent.
	multivarBytes := []byte("[core]\n\tx = 1\n\tx = 2\n")
	if _, err := config.EditBytes(multivarBytes, fileOrigin, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustParseKey("core.x"),
		Value: "3",
	}); !errors.Is(err, config.ErrConflict) {
		t.Fatalf("expected ErrConflict on Set multivar, got %v", err)
	}
	if _, err := config.EditBytes(multivarBytes, fileOrigin, config.EditOp{
		Kind: config.EditUnset,
		Key:  config.MustParseKey("core.x"),
	}); !errors.Is(err, config.ErrConflict) {
		t.Fatalf("expected ErrConflict on Unset multivar, got %v", err)
	}
	if _, err := config.EditBytes(multivarBytes, fileOrigin, config.EditOp{
		Kind: config.EditUnset,
		Key:  config.MustParseKey("core.absent"),
	}); !errors.Is(err, config.ErrConflict) {
		t.Fatalf("expected ErrConflict on Unset absent, got %v", err)
	}
	if _, err := config.EditBytes(multivarBytes, fileOrigin, config.EditOp{
		Kind: config.EditUnsetAll,
		Key:  config.MustParseKey("core.absent"),
	}); !errors.Is(err, config.ErrConflict) {
		t.Fatalf("expected ErrConflict on UnsetAll absent, got %v", err)
	}
	for _, kind := range []config.EditKind{config.EditRenameSection, config.EditCopySection, config.EditRemoveSection} {
		if _, err := config.EditBytes(multivarBytes, fileOrigin, config.EditOp{
			Kind:       kind,
			OldSection: config.MustNewSection("absent", ""),
			NewSection: config.MustNewSection("target", ""),
		}); !errors.Is(err, config.ErrConflict) {
			t.Fatalf("expected ErrConflict on absent section for kind %d, got %v", kind, err)
		}
	}

	// 6. Inserting into an empty section at EOF without trailing newline preserves its inline comment.
	eofHeaderWithComment := []byte("[section] ; header comment")
	gotEOFInsert, err := config.EditBytes(eofHeaderWithComment, fileOrigin, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustParseKey("section.key"),
		Value: "val",
	})
	if err != nil {
		t.Fatalf("EditBytes on EOF section header with comment failed: %v", err)
	}
	wantEOFInsert := "[section] ; header comment\n\tkey = val\n"
	if string(gotEOFInsert) != wantEOFInsert {
		t.Fatalf("EditBytes EOF section header:\ngot:  %q\nwant: %q", string(gotEOFInsert), wantEOFInsert)
	}

	// 7. Removing a section header on the same line after an unselected section header preserves the line ending.
	sameLineSections := []byte("[other] [old]\n# standalone comment\n")
	gotRemoveSameLine, err := config.EditBytes(sameLineSections, fileOrigin, config.EditOp{
		Kind:       config.EditRemoveSection,
		OldSection: config.MustNewSection("old", ""),
	})
	if err != nil {
		t.Fatalf("EditRemoveSection on same-line section failed: %v", err)
	}
	wantRemoveSameLine := "[other]\n# standalone comment\n"
	if string(gotRemoveSameLine) != wantRemoveSameLine {
		t.Fatalf("EditRemoveSection same-line section:\ngot:  %q\nwant: %q", string(gotRemoveSameLine), wantRemoveSameLine)
	}

	// 8. EditValueSource preserves unselected entry origins and clears line on changed entry.
	orig1 := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindValue, Name: "first", Line: 10}
	orig2 := config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindValue, Name: "second", Line: 20}
	src := config.Source{
		Origin: config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindValue, Name: "val", Line: 99},
		Entries: []config.Entry{
			{Key: config.MustParseKey("core.a"), Value: "1", Origin: orig1},
			{Key: config.MustParseKey("core.b"), Value: "2", Origin: orig2},
		},
	}
	editedSrc, err := config.EditValueSource(src, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustParseKey("core.b"),
		Value: "updated",
	})
	if err != nil {
		t.Fatalf("EditValueSource failed: %v", err)
	}
	if editedSrc.Entries[0].Origin != orig1 {
		t.Fatalf("unselected entry origin = %+v, want %+v", editedSrc.Entries[0].Origin, orig1)
	}
	wantEditedOrig := src.Origin.WithoutLine()
	if editedSrc.Entries[1].Origin != wantEditedOrig || editedSrc.Entries[1].Origin.HasLine() {
		t.Fatalf("edited entry origin = %+v, want %+v", editedSrc.Entries[1].Origin, wantEditedOrig)
	}
}

func TestEditRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-set",
		"REQ-config-add",
		"REQ-config-unset",
		"REQ-config-edit-preserve",
		"REQ-config-value-edit",
	)

	orig := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "test.cfg"}
	k1 := config.MustParseKey("core.alpha")
	k2 := config.MustParseKey("core.beta")

	rapid.Check(t, func(rt *rapid.T) {
		v1 := rapid.StringMatching(`[a-zA-Z0-9 _#;-]{0,20}`).Draw(rt, "v1")
		v2 := rapid.StringMatching(`[a-zA-Z0-9 _#;-]{0,20}`).Draw(rt, "v2")

		// Adding k1 then k2 then unsetting k1 leaves only k2 in both EditBytes and EditValueSource.
		var raw []byte
		valSrc, err := config.NewValueSource(config.ScopeLocal, "mem")
		if err != nil {
			rt.Fatal(err)
		}

		for _, op := range []config.EditOp{
			{Kind: config.EditSet, Key: k1, Value: v1},
			{Kind: config.EditSet, Key: k2, Value: v2},
			{Kind: config.EditUnset, Key: k1},
		} {
			raw, err = config.EditBytes(raw, orig, op)
			if err != nil {
				rt.Fatalf("EditBytes failed: %v", err)
			}
			valSrc, err = config.EditValueSource(valSrc, op)
			if err != nil {
				rt.Fatalf("EditValueSource failed: %v", err)
			}
		}

		parsed, err := config.Parse(raw, orig)
		if err != nil {
			rt.Fatalf("Parse failed: %v", err)
		}
		if len(parsed.Entries) != 1 || len(valSrc.Entries) != 1 {
			rt.Fatalf("expected 1 entry, got wire=%d value=%d", len(parsed.Entries), len(valSrc.Entries))
		}
		if parsed.Entries[0].Key != k2 || parsed.Entries[0].Value != v2 {
			rt.Fatalf("wire entry mismatch: %+v", parsed.Entries[0])
		}
		if valSrc.Entries[0].Key != k2 || valSrc.Entries[0].Value != v2 || valSrc.Entries[0].Origin.HasLine() {
			rt.Fatalf("value source entry mismatch: %+v", valSrc.Entries[0])
		}
	})
}

func TestEditBytesContextCancellationAndSelectorRuntimeFailure(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-precedence",
		"REQ-config-pattern-edit",
		"REQ-config-value-edit",
	)

	ctx := context.Background()
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()

	errCostly := &regex.PatternTooCostlyError{
		Engine:  "test",
		Dialect: regex.DialectERE,
		Phase:   "match",
		Limit:   "match_steps",
		Bound:   10,
	}
	failingMatcher := regex.NewBooleanMatcher(false, func(_ context.Context, _ string) (bool, error) {
		return false, errCostly
	})
	negatedFailingSel := config.SelectRegexMatcher(failingMatcher, true)
	entry := config.Entry{
		Key:   config.MustParseKey("core.x"),
		Value: "hello",
	}

	// EditBytes and EditValueSource propagate runtime selector errors rather than mutating/deleting under negation.
	orig := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"}
	raw := []byte("[core]\n\tx = hello\n")
	if _, err := config.EditBytes(raw, orig, config.EditOp{
		Kind:     config.EditUnset,
		Key:      config.MustParseKey("core.x"),
		Selector: negatedFailingSel,
	}); !errors.Is(err, regex.ErrPatternTooCostly) {
		t.Fatalf("EditBytes(negated failing selector) = %v, want ErrPatternTooCostly", err)
	}

	valSrc, err := config.NewValueSource(config.ScopeLocal, "mem", entry)
	if err != nil {
		t.Fatalf("NewValueSource: %v", err)
	}
	if _, err := config.EditValueSource(valSrc, config.EditOp{
		Kind:     config.EditUnset,
		Key:      config.MustParseKey("core.x"),
		Selector: negatedFailingSel,
	}); !errors.Is(err, regex.ErrPatternTooCostly) {
		t.Fatalf("EditValueSource(negated failing selector) = %v, want ErrPatternTooCostly", err)
	}

	// REQ-config-precedence on EditBytesContext:
	// caller op validation > already-raised cancellation > syntax errors > selection conflicts.
	if _, err := config.EditBytesContext(cancCtx, []byte("[broken\n"), orig, config.EditOp{
		Kind: config.EditSet,
		Key:  config.Key{},
	}); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("EditBytesContext(cancelled, invalid key) = %v, want ErrInvalidKey", err)
	}
	if _, err := config.EditBytesContext(cancCtx, []byte("[broken\n"), orig, config.EditOp{
		Kind: config.EditUnset,
		Key:  config.MustParseKey("core.missing"),
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("EditBytesContext(cancelled, syntax-broken data) = %v, want context.Canceled", err)
	}
	if _, err := config.EditBytesContext(ctx, []byte("[broken\n"), orig, config.EditOp{
		Kind: config.EditUnset,
		Key:  config.MustParseKey("core.missing"),
	}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("EditBytesContext(live, syntax-broken data) = %v, want ErrInvalidConfig", err)
	}
	if _, err := config.EditBytesContext(cancCtx, raw, orig, config.EditOp{
		Kind:  config.EditAdd,
		Key:   config.MustParseKey("core.y"),
		Value: "v",
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("EditBytesContext(cancelled, EditAdd) = %v, want context.Canceled", err)
	}

	// Malformed span from custom SelectRegexMatcher is rejected via regex.ValidateMatch
	// with regex.ErrEngineFailed rather than silently selecting or inverting under negation.
	badSpanMatcher := badSpanRegexMatcher{}
	for _, neg := range []bool{false, true} {
		badSel := config.SelectRegexMatcher(badSpanMatcher, neg)
		if _, err := config.EditBytes(raw, orig, config.EditOp{
			Kind:     config.EditUnset,
			Key:      config.MustParseKey("core.x"),
			Selector: badSel,
		}); !errors.Is(err, regex.ErrEngineFailed) {
			t.Fatalf("EditBytes(badSpanMatcher, neg=%v) = %v, want ErrEngineFailed", neg, err)
		}
	}

	// EditValueSourceContext nil-context panic, precedence over canceled ctx, and mid-edit cancellation.
	var nilCtx context.Context
	for _, tc := range []struct {
		name string
		call func()
	}{
		{"EditBytesContext", func() {
			_, _ = config.EditBytesContext(nilCtx, raw, orig, config.EditOp{Kind: config.EditUnset, Key: entry.Key})
		}},
		{"EditValueSourceContext", func() {
			_, _ = config.EditValueSourceContext(nilCtx, valSrc, config.EditOp{Kind: config.EditUnset, Key: entry.Key})
		}},
	} {
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			tc.call()
		}()
		if !panicked {
			t.Fatalf("%s did not panic on nil context", tc.name)
		}
	}

	blobSrc := config.Source{
		Origin:  config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindBlob, Name: "HEAD:.gitmodules"},
		Entries: []config.Entry{entry},
	}
	badSel := config.SelectRegexMatcher(nil, false)

	// Invalid EditOp > read-only blob > already-canceled ctx > conflict.
	if _, err := config.EditValueSourceContext(cancCtx, blobSrc, config.EditOp{
		Kind: config.EditSet,
		Key:  config.Key{},
	}); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("EditValueSourceContext(canceled, blob, invalid key) = %v, want ErrInvalidKey", err)
	}
	if _, err := config.EditValueSourceContext(cancCtx, blobSrc, config.EditOp{
		Kind:     config.EditSet,
		Key:      entry.Key,
		Value:    "next",
		Selector: badSel,
	}); !errors.Is(err, config.ErrInvalidPattern) {
		t.Fatalf("EditValueSourceContext(canceled, blob, invalid selector) = %v, want ErrInvalidPattern", err)
	}
	if _, err := config.EditValueSourceContext(cancCtx, blobSrc, config.EditOp{
		Kind:  config.EditSet,
		Key:   entry.Key,
		Value: "next",
	}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("EditValueSourceContext(canceled, blob, valid op) = %v, want ErrInvalidConfig", err)
	}
	if _, err := config.EditValueSourceContext(cancCtx, valSrc, config.EditOp{
		Kind: config.EditUnset,
		Key:  config.MustParseKey("core.missing"),
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("EditValueSourceContext(canceled, missing key) = %v, want context.Canceled", err)
	}

	// Caller ctx propagation and mid-edit cancellation during regex ValueMatcher stop remaining entries and leave valSrc untouched.
	multiValSrc, err := config.NewValueSource(config.ScopeLocal, "mem",
		config.Entry{Key: entry.Key, Value: "first"},
		config.Entry{Key: entry.Key, Value: "second"},
	)
	if err != nil {
		t.Fatalf("NewValueSource: %v", err)
	}
	type editCtxTokenKey struct{}
	editValCtx := context.WithValue(context.Background(), editCtxTokenKey{}, "edit-ctx-token")
	ctxCheckingSel := config.SelectRegexMatcher(regex.NewBooleanMatcher(true, func(mCtx context.Context, val string) (bool, error) {
		if mCtx.Value(editCtxTokenKey{}) != "edit-ctx-token" {
			return false, errors.New("caller ctx was not threaded to Selector.MatchEntry")
		}
		return val == "second", nil
	}), false)
	editedWithCtx, err := config.EditValueSourceContext(editValCtx, multiValSrc, config.EditOp{
		Kind:     config.EditUnset,
		Key:      entry.Key,
		Selector: ctxCheckingSel,
	})
	if err != nil || len(editedWithCtx.Entries) != 1 || editedWithCtx.Entries[0].Value != "first" {
		t.Fatalf("EditValueSourceContext(editValCtx) = (%+v, %v), want [first]", editedWithCtx.Entries, err)
	}

	midCtx, midCancel := context.WithCancel(context.Background())
	matchCalls := 0
	cancelingSel := config.SelectRegexMatcher(regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) {
		matchCalls++
		midCancel()
		return true, nil
	}), false)
	if _, err := config.EditValueSourceContext(midCtx, multiValSrc, config.EditOp{
		Kind:     config.EditUnsetAll,
		Key:      entry.Key,
		Selector: cancelingSel,
	}); !errors.Is(err, context.Canceled) || matchCalls != 1 {
		t.Fatalf("EditValueSourceContext mid-cancel = (calls=%d, err=%v), want calls=1 context.Canceled", matchCalls, err)
	}
	if len(multiValSrc.Entries) != 2 || multiValSrc.Entries[0].Value != "first" || multiValSrc.Entries[1].Value != "second" {
		t.Fatalf("multiValSrc mutated on failed EditValueSourceContext: %+v", multiValSrc.Entries)
	}
}
