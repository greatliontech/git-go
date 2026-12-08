package repo_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTranslateFormatPatchAndMailInfoConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-format-patch-config",
		"REQ-format-patch-read-config",
	)

	ctx := context.Background()

	// 1. Defaults on nil view.
	defFmt, err := repo.TranslateFormatPatchConfig(ctx, nil, repo.DefaultFormatPatchConfigInput())
	if err != nil {
		t.Fatalf("TranslateFormatPatchConfig(nil): %v", err)
	}
	if defFmt.SubjectPrefix != "PATCH" || defFmt.Suffix != ".patch" || defFmt.Numbered != repo.FormatNumberedAuto ||
		defFmt.FilenameMaxLength != 64 || !defFmt.EncodeEmailHeaders || defFmt.Signature != "" {
		t.Fatalf("unexpected default FormatPatchConfig: %+v", defFmt)
	}

	// 2. Full 18-key `format.*` translation + signature precedence (`format.signature` beats `format.signatureFile`).
	view := mustParseConfigView(t, config.ScopeLocal, `
[format]
	headers = "X-Custom: one\n"
	headers = "To: routed@example.com\n"
	headers = "Cc: routed-cc@example.com\n"
	to = explicit-to@example.com
	cc = explicit-cc@example.com
	subjectPrefix = RFC PATCH
	suffix = .mbox
	numbered = true
	thread = deep
	attach = my-boundary
	signature = custom-sig
	signatureFile = ignored-when-signature-set.txt
	filenameMaxLength = 42
	from = true
	forceInBodyFrom = true
	encodeEmailHeaders = false
	notes = review
	signOff = true
	useAutoBase = whenAble
	outputDirectory = out/patches
`)
	in := repo.DefaultFormatPatchConfigInput()
	in.CommitterFrom = "Committer <committer@example.com>"
	got, err := repo.TranslateFormatPatchConfig(ctx, view, in)
	if err != nil {
		t.Fatalf("TranslateFormatPatchConfig(all keys): %v", err)
	}
	if len(got.ExtraHeaders) != 1 || got.ExtraHeaders[0] != "X-Custom: one" ||
		len(got.To) != 2 || got.To[0] != "routed@example.com" || got.To[1] != "explicit-to@example.com" ||
		len(got.Cc) != 2 || got.Cc[0] != "routed-cc@example.com" || got.Cc[1] != "explicit-cc@example.com" ||
		got.SubjectPrefix != "RFC PATCH" || got.Suffix != ".mbox" ||
		got.Numbered != repo.FormatNumberedAlways || got.Thread != repo.FormatThreadDeep ||
		!got.Attach || got.AttachBoundary != "my-boundary" ||
		got.Signature != "custom-sig" || got.FilenameMaxLength != 42 ||
		!got.FromCommitter || got.From != "Committer <committer@example.com>" ||
		!got.ForceInBodyFrom || got.EncodeEmailHeaders ||
		!got.ShowNotes || len(got.NoteRefs) != 1 || got.NoteRefs[0] != "refs/notes/review" ||
		!got.SignOff || got.UseAutoBase != repo.FormatAutoBaseWhenAble ||
		got.OutputDirectory != "out/patches" {
		t.Fatalf("translated FormatPatchConfig mismatch: %+v", got)
	}

	// 3. `format.signatureFile` loads via explicit SignatureLoader when `format.signature` is absent.
	sigFileView := mustParseConfigView(t, config.ScopeLocal, "[format]\n\tsignatureFile = sig.txt\n")
	if _, err := repo.TranslateFormatPatchConfig(ctx, sigFileView, repo.DefaultFormatPatchConfigInput()); err == nil {
		t.Fatalf("expected error when format.signatureFile is set without SignatureLoader")
	}
	sigIn := repo.DefaultFormatPatchConfigInput()
	sigIn.SignatureLoader = repo.SignatureLoaderFunc(func(_ context.Context, path string) ([]byte, error) {
		if path != "sig.txt" {
			return nil, errors.New("unexpected path")
		}
		return []byte("loaded-from-file\n"), nil
	})
	gotSigFile, err := repo.TranslateFormatPatchConfig(ctx, sigFileView, sigIn)
	if err != nil || gotSigFile.Signature != "loaded-from-file\n" {
		t.Fatalf("TranslateFormatPatchConfig(signatureFile) = (%+v, %v)", gotSigFile, err)
	}

	// 4. MailInfo config translation (`mailinfo.scissors`, `mailinfo.quotedCR`, `i18n.commitEncoding`, and disabled recoding).
	miView := mustParseConfigView(t, config.ScopeLocal, `
[mailinfo]
	scissors = true
	quotedCR = strip
[i18n]
	commitEncoding = ISO-8859-1
`)
	miGot, err := repo.TranslateMailInfoConfig(miView, repo.DefaultMailInfoConfigInput())
	if err != nil || !miGot.Scissors || miGot.QuotedCR != repo.QuotedCRStrip || miGot.OutputEncoding != "ISO-8859-1" {
		t.Fatalf("TranslateMailInfoConfig = (%+v, %v)", miGot, err)
	}

	noRecodeIn := repo.DefaultMailInfoConfigInput()
	noRecodeIn.DisableRecode = true
	miNoRecode, err := repo.TranslateMailInfoConfig(miView, noRecodeIn)
	if err != nil || miNoRecode.OutputEncoding != "" {
		t.Fatalf("TranslateMailInfoConfig(DisableRecode) = (%+v, %v)", miNoRecode, err)
	}

	emptyNotesView := mustParseConfigView(t, config.ScopeLocal, "[format]\n\tnotes = true\n\tnotes = \"\"\n")
	disabledNotesCfg, err := repo.TranslateFormatPatchConfig(ctx, emptyNotesView, repo.DefaultFormatPatchConfigInput())
	if err != nil || disabledNotesCfg.ShowNotes || len(disabledNotesCfg.NoteRefs) != 0 {
		t.Fatalf("TranslateFormatPatchConfig(notes = \"\" disables notes) = (%+v, %v)", disabledNotesCfg, err)
	}

	wsNotesView := mustParseConfigView(t, config.ScopeLocal, "[format]\n\tnotes = \"   \"\n")
	if _, err := repo.TranslateFormatPatchConfig(ctx, wsNotesView, repo.DefaultFormatPatchConfigInput()); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("TranslateFormatPatchConfig(whitespace format.notes) = %v, want ErrInvalidConfig", err)
	}

	badMIView := mustParseConfigView(t, config.ScopeLocal, "[mailinfo]\n\tquotedCR = bogus\n")
	if _, err := repo.TranslateMailInfoConfig(badMIView, repo.DefaultMailInfoConfigInput()); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("TranslateMailInfoConfig(bogus quotedCR) = %v, want ErrInvalidConfig", err)
	}
	if _, err := repo.SignatureLoaderFunc(nil).LoadSignatureFile(ctx, "sig"); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil SignatureLoaderFunc.LoadSignatureFile = %v, want ErrInvalidConfig", err)
	}
}

func TestPropertyFormatPatchConfigExplicitOverridesWin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		pfx := rapid.StringMatching(`[A-Z]{1,8}`).Draw(rt, "pfx")
		maxLen := rapid.IntRange(10, 120).Draw(rt, "maxLen")
		view := mustParseConfigView(t, config.ScopeLocal, "[format]\n\tsubjectPrefix = CFG\n\tfilenameMaxLength = 99\n")
		in := repo.DefaultFormatPatchConfigInput()
		in.SubjectPrefix = opt.Of(pfx)
		in.FilenameMaxLength = opt.Of(maxLen)

		got, err := repo.TranslateFormatPatchConfig(ctx, view, in)
		if err != nil {
			rt.Fatal(err)
		}
		if got.SubjectPrefix != pfx || got.FilenameMaxLength != maxLen {
			rt.Fatalf("explicit overrides lost: got (%q, %d), want (%q, %d)", got.SubjectPrefix, got.FilenameMaxLength, pfx, maxLen)
		}
	})
}
