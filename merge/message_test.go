package merge_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestMessageCleanupSignoffUTF8RepairAndHistoryFormatting(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-commit-cleanup-seam",
		"REQ-merge-commit-cleanup-modes",
		"REQ-merge-commit-whitespace",
		"REQ-merge-commit-strip",
		"REQ-merge-commit-verbatim",
		"REQ-merge-commit-scissors",
		"REQ-merge-commit-message-empty",
		"REQ-merge-commit-amend-body",
		"REQ-merge-commit-footer-append",
		"REQ-merge-commit-signoff",
		"REQ-merge-commit-encoding",
		"REQ-merge-commit-like-utf8",
		"REQ-merge-commit-history-normalize",
		"REQ-merge-commit-history-commit",
		"REQ-merge-commit-history-override",
		"REQ-merge-commit-history-replay",
		"REQ-merge-commit-history-rebase",
		"REQ-merge-state-merge-message",
		"REQ-merge-sequence-revert-message",
		"REQ-merge-sequence-squash-template",
		"REQ-merge-sequence-fixup-message",
		"REQ-merge-sequence-skipped-message",
	)

	// 1. ParseCleanupMode, Valid, ValidForTag, ValidateCommentPrefix.
	for _, name := range []string{"verbatim", "whitespace", "strip", "scissors", "default"} {
		m, ok := merge.ParseCleanupMode(name)
		if !ok || !m.Valid() || m.String() != name {
			t.Fatalf("ParseCleanupMode(%q) = (%v, %v)", name, m, ok)
		}
	}
	if _, ok := merge.ParseCleanupMode("bogus"); ok || merge.CleanupMode(99).Valid() || merge.CleanupScissors.ValidForTag() {
		t.Fatalf("CleanupMode validation mismatch")
	}
	for _, badPrefix := range []string{"", "a\nb", "a\x00b"} {
		if err := merge.ValidateCommentPrefix(badPrefix); !errors.Is(err, merge.ErrInvalidCommitOptions) {
			t.Fatalf("ValidateCommentPrefix(%q) = %v, want ErrInvalidCommitOptions", badPrefix, err)
		}
	}

	// 2. Verbatim preserves trailing spaces, comments, and missing trailing LF;
	// Whitespace preserves VT/FF while stripping SP/HT/CR/LF and collapsing blank lines;
	// Strip drops comment lines starting at byte 0 (preserving indented `#`);
	// Scissors cuts from exact `# ------------------------ >8 ------------------------\n` while keeping earlier comments!
	rawVerbatim := []byte("  hello  ")
	gotV, err := merge.CleanMessageBytes(rawVerbatim, merge.CleanupVerbatim, "#")
	if err != nil || !bytes.Equal(gotV, rawVerbatim) {
		t.Fatalf("CleanupVerbatim = (%q, %v), want %q", gotV, err, rawVerbatim)
	}

	rawWS := []byte("\n\nSubject\v\f  \t\r\n\n\n  # indented comment  \n\n")
	gotWS, err := merge.CleanMessageBytes(rawWS, merge.CleanupWhitespace, "#")
	if err != nil || string(gotWS) != "Subject\v\f\n\n  # indented comment\n" {
		t.Fatalf("CleanupWhitespace = (%q, %v)", gotWS, err)
	}

	rawStrip := []byte("# top comment\nSubject  \n# mid comment\n  # kept indented\n")
	gotStrip, err := merge.CleanMessageBytes(rawStrip, merge.CleanupStrip, "#")
	if err != nil || string(gotStrip) != "Subject\n  # kept indented\n" {
		t.Fatalf("CleanupStrip = (%q, %v)", gotStrip, err)
	}

	rawScissors := []byte("# kept header comment\nSubject\n# ------------------------ >8 ------------------------\ndiscarded diff\n")
	gotScissors, err := merge.CleanMessageBytes(rawScissors, merge.CleanupScissors, "#")
	if err != nil || string(gotScissors) != "# kept header comment\nSubject\n" {
		t.Fatalf("CleanupScissors = (%q, %v)", gotScissors, err)
	}

	// 3. MessageCleanupFunc error wrapping vs cancellation.
	var nilCleanup merge.MessageCleanupFunc
	if _, err := nilCleanup.CleanMessage(context.Background(), []byte("x"), merge.CleanupWhitespace, "#"); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("nil MessageCleanupFunc = %v, want ErrInvalidCommitOptions", err)
	}
	failCleanup := merge.MessageCleanupFunc(func(context.Context, []byte, merge.CleanupMode, string) ([]byte, error) {
		return nil, errors.New("boom")
	})
	if _, err := failCleanup.CleanMessage(context.Background(), []byte("x"), merge.CleanupWhitespace, "#"); !errors.Is(err, merge.ErrMessageFuncFailed) {
		t.Fatalf("failing MessageCleanupFunc = %v, want ErrMessageFuncFailed", err)
	}

	// 4. IsMessageEmpty & CheckAmendBody (note: \v and \f are NOT whitespace in Git!).
	sobOnly := []byte("\n  \t\r\nSigned-off-by: Alice <alice@example.com>\n")
	if !merge.IsMessageEmpty(sobOnly, merge.CleanupWhitespace) {
		t.Fatalf("Signed-off-by-only message must be treated as empty in non-verbatim modes")
	}
	for _, nonBlank := range [][]byte{[]byte("\v\n"), []byte("\f\n")} {
		if merge.IsMessageEmpty(nonBlank, merge.CleanupWhitespace) {
			t.Fatalf("%q must NOT be treated as empty (VT/FF are non-whitespace)", nonBlank)
		}
	}
	if merge.IsMessageEmpty([]byte(" "), merge.CleanupVerbatim) {
		t.Fatalf("single space in CleanupVerbatim must be non-empty")
	}
	if err := merge.CheckAmendBody([]byte("amend! Fix bug\n\nSigned-off-by: Alice <alice@example.com>\n"), merge.CleanupWhitespace, true, false); !errors.Is(err, merge.ErrEmptyMessageRefused) {
		t.Fatalf("amend! with empty body = %v, want ErrEmptyMessageRefused", err)
	}
	if err := merge.CheckAmendBody([]byte("amend! Fix bug\n\n\v\n"), merge.CleanupWhitespace, true, false); err != nil {
		t.Fatalf("amend! with VT body must be accepted as non-empty: %v", err)
	}
	if err := merge.CheckAmendBody([]byte("amend! Fix bug\n\nReal body.\n"), merge.CleanupWhitespace, true, false); err != nil {
		t.Fatalf("amend! with body failed: %v", err)
	}

	// 5. AppendSignoff & AppendOriginLine: blank-line insertion, duplicate final SOB suppression,
	// re-appending when another trailer follows, and inserting before trailing comments!
	committer := testIdent("Alice", "alice@example.com", 100)
	s1 := merge.AppendSignoff([]byte("Subject"), committer, "#")
	if string(s1) != "Subject\n\nSigned-off-by: Alice <alice@example.com>\n" {
		t.Fatalf("AppendSignoff(1) = %q", s1)
	}
	// Idempotent when identical SOB is already last trailer!
	s2 := merge.AppendSignoff(s1, committer, "#")
	if string(s2) != string(s1) {
		t.Fatalf("AppendSignoff duplicate = %q, want %q", s2, s1)
	}
	// Re-appends when another signer follows!
	bob := testIdent("Bob", "bob@example.com", 100)
	sBob := merge.AppendSignoff(s1, bob, "#")
	sAliceAgain := merge.AppendSignoff(sBob, committer, "#")
	if string(sAliceAgain) != "Subject\n\nSigned-off-by: Alice <alice@example.com>\nSigned-off-by: Bob <bob@example.com>\nSigned-off-by: Alice <alice@example.com>\n" {
		t.Fatalf("AppendSignoff alternating = %q", sAliceAgain)
	}
	// Inserts BEFORE trailing comment block!
	withComments := []byte("Subject\n\n# Please enter message\n# On branch main\n")
	sBeforeComments := merge.AppendSignoff(withComments, committer, "#")
	if string(sBeforeComments) != "Subject\n\nSigned-off-by: Alice <alice@example.com>\n\n# Please enter message\n# On branch main\n" {
		t.Fatalf("AppendSignoff before comments = %q", sBeforeComments)
	}
	origAppended := merge.AppendOriginLine(s1, "(cherry picked from commit deadbeef)", "#")
	if string(origAppended) != "Subject\n\nSigned-off-by: Alice <alice@example.com>\n(cherry picked from commit deadbeef)\n" {
		t.Fatalf("AppendOriginLine = %q", origAppended)
	}

	// 6. Strict UTF-8 validation & Latin-1 byte-by-byte repair (including surrogates, overlongs, and noncharacters).
	if !merge.IsUTF8CommitEncoding("") || !merge.IsUTF8CommitEncoding("UTF-8") || !merge.IsUTF8CommitEncoding("utf8") || merge.IsUTF8CommitEncoding("ISO-8859-1") {
		t.Fatalf("IsUTF8CommitEncoding mismatch")
	}
	// Lone Latin-1 0xe9 ('é') -> 0xc3 0xa9
	rep1, ch1 := merge.RepairUTF8Bytes([]byte{'c', 'a', 'f', 0xe9})
	if !ch1 || string(rep1) != "café" {
		t.Fatalf("RepairUTF8Bytes(0xe9) = (%q, %v), want café", rep1, ch1)
	}
	// Surrogate U+D800 (0xed 0xa0 0x80) and Unicode noncharacter U+FFFE (0xef 0xbf 0xbe) MUST be repaired!
	for _, invalidSeq := range [][]byte{
		{0xed, 0xa0, 0x80},       // UTF-16 surrogate
		{0xc0, 0xaf},             // overlong '/'
		{0xef, 0xbf, 0xbe},       // U+FFFE noncharacter
		{0xef, 0xb7, 0x90},       // U+FDD0 noncharacter
		{0xf4, 0x90, 0x80, 0x80}, // > U+10FFFF
	} {
		repaired, changed := merge.RepairUTF8Bytes(invalidSeq)
		if !changed || len(repaired) <= len(invalidSeq) {
			t.Fatalf("expected strict UTF-8 repair on %x, got (%x, changed=%v)", invalidSeq, repaired, changed)
		}
	}

	// 7. NormalizeHistoryMessage & FormatCommitHistoryMessage across all 6 CommitContextKinds.
	if got := merge.NormalizeHistoryMessage(" \t\r\n commit: \t\n foo\vbar \r\n "); got != "commit: foo\vbar" {
		t.Fatalf("NormalizeHistoryMessage = %q", got)
	}
	for _, tc := range []struct {
		kind merge.CommitContextKind
		want string
	}{
		{merge.CommitContextInitial, "commit (initial): first line"},
		{merge.CommitContextAmend, "commit (amend): first line"},
		{merge.CommitContextMerge, "commit (merge): first line"},
		{merge.CommitContextCherryPick, "commit (cherry-pick): first line"},
		{merge.CommitContextRebasePick, "commit (rebase): first line"},
		{merge.CommitContextOrdinary, "commit: first line"},
	} {
		if !tc.kind.Valid() || tc.kind.String() == "" {
			t.Fatalf("CommitContextKind %v invalid", tc.kind)
		}
		if got := merge.FormatCommitHistoryMessage(tc.kind, []byte("first line\nsecond line\n"), "", ""); got != tc.want {
			t.Fatalf("FormatCommitHistoryMessage(%v) = %q, want %q", tc.kind, got, tc.want)
		}
	}
	if got := merge.FormatCommitHistoryMessage(merge.CommitContextOrdinary, []byte("\nsecond line\n"), "", ""); got != "commit:" {
		t.Fatalf("FormatCommitHistoryMessage(blank first line) = %q, want %q", got, "commit:")
	}
	if got := merge.FormatCommitHistoryMessage(merge.CommitContextOrdinary, []byte("subj\n"), "custom-action", ""); got != "custom-action: subj" {
		t.Fatalf("FormatCommitHistoryMessage(override) = %q", got)
	}
	if got := merge.FormatCommitHistoryMessage(merge.CommitContextOrdinary, []byte("subj\n"), "ignored", "  verbatim\texplicit  "); got != "  verbatim\texplicit  " {
		t.Fatalf("FormatCommitHistoryMessage(explicit) = %q", got)
	}

	// 8. Replay & rebase reflog history formatters.
	if got := merge.FormatReplayHistoryMessage(merge.ReplayHistoryCherryPick, []byte("Add feature\nbody"), false, "", ""); got != "cherry-pick: Add feature" {
		t.Fatalf("FormatReplayHistoryMessage(cherry-pick) = %q", got)
	}
	if got := merge.FormatReplayHistoryMessage(merge.ReplayHistoryCherryPick, []byte("Add feature\n"), true, "", ""); got != "cherry-pick: fast-forward" {
		t.Fatalf("FormatReplayHistoryMessage(cherry-pick ff) = %q", got)
	}
	if got := merge.FormatReplayHistoryMessage(merge.ReplayHistoryRebasePick, []byte("Add feature\n"), true, "", ""); got != "rebase: fast-forward" {
		t.Fatalf("FormatReplayHistoryMessage(rebase ff) = %q", got)
	}
	for _, tc := range []struct {
		kind merge.ReplayHistoryKind
		want string
	}{
		{merge.ReplayHistoryRevert, "revert: Subj"},
		{merge.ReplayHistoryRebasePick, "rebase (pick): Subj"},
		{merge.ReplayHistoryRebaseReword, "rebase (reword): Subj"},
		{merge.ReplayHistoryRebaseEdit, "rebase (edit): Subj"},
		{merge.ReplayHistoryRebaseSquash, "rebase (squash): Subj"},
		{merge.ReplayHistoryRebaseFixup, "rebase (fixup): Subj"},
		{merge.ReplayHistoryRebaseMerge, "rebase (merge): Subj"},
		{merge.ReplayHistoryRebaseContinue, "rebase (continue): Subj"},
		{merge.ReplayHistoryAM, "am: Subj"},
	} {
		if got := merge.FormatReplayHistoryMessage(tc.kind, []byte("Subj\n"), false, "", ""); got != tc.want {
			t.Fatalf("FormatReplayHistoryMessage(%v) = %q, want %q", tc.kind, got, tc.want)
		}
	}
	ontoID := sampleID(object.SHA1, 0xab)
	if got := merge.FormatRebaseStartHistoryMessage("main", "", ""); got != "rebase (start): checkout main" {
		t.Fatalf("FormatRebaseStartHistoryMessage = %q", got)
	}
	if got := merge.FormatRebaseResetHistoryMessage("onto", "", ""); got != "rebase (reset): 'onto'" {
		t.Fatalf("FormatRebaseResetHistoryMessage = %q", got)
	}
	if got := merge.FormatRebaseLabelHistoryMessage("topic", "", ""); got != "rebase (label) 'topic'" {
		t.Fatalf("FormatRebaseLabelHistoryMessage = %q", got)
	}
	bMsg, hMsg := merge.FormatRebaseFinishHistoryMessages("refs/heads/feature", ontoID, "", "")
	if bMsg != "rebase (finish): refs/heads/feature onto "+ontoID.String() || hMsg != "rebase (finish): returning to refs/heads/feature" {
		t.Fatalf("FormatRebaseFinishHistoryMessages = (%q, %q)", bMsg, hMsg)
	}
	if got := merge.FormatRebaseUpdateRefHistoryMessage(""); got != "rewritten during rebase" {
		t.Fatalf("FormatRebaseUpdateRefHistoryMessage = %q", got)
	}

	// 9. FormatRevertMessage: ordinary, Reapply single Revert, nested Revert "Revert " NOT Reapply, and merge mainline!
	revID := sampleID(object.SHA1, 0x12)
	mainID := sampleID(object.SHA1, 0x34)
	gotRev1 := string(merge.FormatRevertMessage("Add widget", revID, false, object.ID{}))
	if gotRev1 != "Revert \"Add widget\"\n\nThis reverts commit "+revID.String()+".\n" {
		t.Fatalf("FormatRevertMessage(ordinary) = %q", gotRev1)
	}
	gotRev2 := string(merge.FormatRevertMessage(`Revert "Add widget"`, revID, false, object.ID{}))
	if gotRev2 != "Reapply \"Add widget\"\n\nThis reverts commit "+revID.String()+".\n" {
		t.Fatalf("FormatRevertMessage(reapply) = %q", gotRev2)
	}
	gotRev3 := string(merge.FormatRevertMessage(`Revert "Revert "Add widget""`, revID, false, object.ID{}))
	if gotRev3 != "Revert \"Revert \"Revert \"Add widget\"\"\"\n\nThis reverts commit "+revID.String()+".\n" {
		t.Fatalf("FormatRevertMessage(nested revert) = %q", gotRev3)
	}
	gotRevMerge := string(merge.FormatRevertMessage("Merge branch 'x'", revID, true, mainID))
	if gotRevMerge != "Revert \"Merge branch 'x'\"\n\nThis reverts commit "+revID.String()+", reversing\nchanges made to "+mainID.String()+".\n" {
		t.Fatalf("FormatRevertMessage(merge) = %q", gotRevMerge)
	}

	// 10. FormatSquashTemplateMessage: skipped plain fixup, ReplaceAll (-C/-c) before & after squash, custom comment prefix!
	tmpl := merge.FormatSquashTemplateMessage([]merge.SquashTemplateEntry{
		{Message: []byte("First commit\n\nBody 1\n")},
		{Message: []byte("fixup! First commit\n"), SkipPlain: true},
		{Message: []byte("squash! First commit\n\nBody 3\n"), IsSquash: true},
		{Message: []byte("amend! First commit\n\nBody 4\n"), ReplaceAll: true},
	}, ";")
	cleanedTmpl, err := merge.CleanMessageBytes(tmpl, merge.CleanupStrip, ";")
	if err != nil {
		t.Fatalf("CleanMessageBytes(tmpl): %v", err)
	}
	wantCleaned := "First commit\n\nBody 1\n\nBody 3\n\nBody 4\n"
	if string(cleanedTmpl) != wantCleaned {
		t.Fatalf("cleaned squash template = %q, want %q\nraw:\n%s", cleanedTmpl, wantCleaned, tmpl)
	}

	// 11. AppendConflictsHint: ordinary strip/default vs CleanupScissors cut-line placement and tab/multiline path commenting!
	gotHintStrip := string(merge.AppendConflictsHint(
		[]byte("Merge branch 'side'"),
		[]string{"dir/b.txt", "a.txt", "a.txt", "multi\nline.txt"},
		"#",
		merge.CleanupStrip,
	))
	wantHintStrip := "Merge branch 'side'\n\n# Conflicts:\n#\ta.txt\n#\tdir/b.txt\n#\tmulti\n# line.txt\n"
	if gotHintStrip != wantHintStrip {
		t.Fatalf("AppendConflictsHint(strip) =\n%q\nwant\n%q", gotHintStrip, wantHintStrip)
	}
	gotHintScissors := string(merge.AppendConflictsHint(
		[]byte("Merge branch 'side'\n"),
		[]string{"f.txt"},
		"#",
		merge.CleanupScissors,
	))
	cleanedHintScissors, err := merge.CleanMessageBytes([]byte(gotHintScissors), merge.CleanupScissors, "#")
	if err != nil || string(cleanedHintScissors) != "Merge branch 'side'\n" {
		t.Fatalf("CleanMessageBytes(AppendConflictsHint(scissors)) = (%q, %v)\nraw:\n%s", cleanedHintScissors, err, gotHintScissors)
	}
}
