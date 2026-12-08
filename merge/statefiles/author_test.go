package statefiles_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func encodeSequencerSQ(s string) string {
	var sb strings.Builder
	sb.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		if s[i] == '\'' {
			sb.WriteString(`'\''`)
		} else {
			sb.WriteByte(s[i])
		}
	}
	sb.WriteByte('\'')
	return sb.String()
}

func TestParseAuthorScriptGrammarsAndShellRejection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-author-script",
		"REQ-merge-state-author-read",
		"REQ-merge-state-read-only",
	)

	if gotDate := statefiles.FormatSequencerAuthorDate(object.RecordedTime{Seconds: 1700000000, OffsetMinutes: -330}); gotDate != "@1700000000 -0530" {
		t.Fatalf("FormatSequencerAuthorDate = %q", gotDate)
	}

	seqRaw := []byte(
		"GIT_AUTHOR_NAME='A! O'\\''Neil'\n" +
			"GIT_AUTHOR_EMAIL='a@example.com'\n" +
			"GIT_AUTHOR_DATE='@1700000000 +0000'\n",
	)
	gotSeq, err := statefiles.ParseAuthorScript(seqRaw, false)
	if err != nil {
		t.Fatalf("ParseAuthorScript(sequencer): %v", err)
	}
	want := statefiles.AuthorScript{
		Name:  "A! O'Neil",
		Email: "a@example.com",
		Date:  "@1700000000 +0000",
	}
	if gotSeq != want {
		t.Fatalf("ParseAuthorScript(sequencer) = %+v, want %+v", gotSeq, want)
	}
	encSeq, err := statefiles.FormatAuthorScript(want, false)
	if err != nil || !bytes.Equal(encSeq, seqRaw) {
		t.Fatalf("FormatAuthorScript(sequencer) = (%q, %v), want %q", encSeq, err, seqRaw)
	}

	amRaw := []byte(
		"GIT_AUTHOR_NAME='A'\\!' O'\\''Neil'\n" +
			"GIT_AUTHOR_EMAIL='a@example.com'\n" +
			"GIT_AUTHOR_DATE='Tue, 14 Nov 2023 22:13:20 +0000'\n",
	)
	gotAM, err := statefiles.ParseAuthorScript(amRaw, true)
	if err != nil {
		t.Fatalf("ParseAuthorScript(am): %v", err)
	}
	if gotAM.Name != "A! O'Neil" || gotAM.Email != "a@example.com" || gotAM.Date != "Tue, 14 Nov 2023 22:13:20 +0000" {
		t.Fatalf("ParseAuthorScript(am) = %+v", gotAM)
	}
	encAM, err := statefiles.FormatAuthorScript(gotAM, true)
	if err != nil || !bytes.Equal(encAM, amRaw) {
		t.Fatalf("FormatAuthorScript(am) = (%q, %v), want %q", encAM, err, amRaw)
	}

	// Sequencer grammar must reject am's '\!' escape outside quotes.
	if _, err := statefiles.ParseAuthorScript(amRaw, false); !errors.Is(err, statefiles.ErrCorrupt) {
		t.Fatalf("ParseAuthorScript(am escape under sequencer grammar) = %v, want ErrCorrupt", err)
	}

	rejectCases := []struct {
		name      string
		raw       []byte
		amGrammar bool
		wantField string
	}{
		{
			name: "empty",
			raw:  nil,
		},
		{
			name: "nul byte",
			raw:  []byte("GIT_AUTHOR_NAME='a\x00b'\nGIT_AUTHOR_EMAIL='e'\nGIT_AUTHOR_DATE='d'\n"),
		},
		{
			name:      "command substitution outside quotes",
			raw:       []byte("GIT_AUTHOR_NAME=$(id)\nGIT_AUTHOR_EMAIL='e'\nGIT_AUTHOR_DATE='d'\n"),
			wantField: "GIT_AUTHOR_NAME",
		},
		{
			name:      "backtick outside quotes",
			raw:       []byte("GIT_AUTHOR_NAME=`id`\nGIT_AUTHOR_EMAIL='e'\nGIT_AUTHOR_DATE='d'\n"),
			wantField: "GIT_AUTHOR_NAME",
		},
		{
			name:      "double quotes",
			raw:       []byte("GIT_AUTHOR_NAME=\"Alice\"\nGIT_AUTHOR_EMAIL='e'\nGIT_AUTHOR_DATE='d'\n"),
			wantField: "GIT_AUTHOR_NAME",
		},
		{
			name:      "trailing semicolon command",
			raw:       []byte("GIT_AUTHOR_NAME='Alice'; touch pwn\nGIT_AUTHOR_EMAIL='e'\nGIT_AUTHOR_DATE='d'\n"),
			wantField: "GIT_AUTHOR_NAME",
		},
		{
			name:      "trailing semicolon command am",
			raw:       []byte("GIT_AUTHOR_NAME='Alice'; touch pwn\nGIT_AUTHOR_EMAIL='e'\nGIT_AUTHOR_DATE='d'\n"),
			amGrammar: true,
			wantField: "GIT_AUTHOR_NAME",
		},
		{
			name:      "export prefix",
			raw:       []byte("export GIT_AUTHOR_NAME='Alice'\nGIT_AUTHOR_EMAIL='e'\nGIT_AUTHOR_DATE='d'\n"),
			wantField: "GIT_AUTHOR_NAME",
		},
		{
			name:      "reordered assignments",
			raw:       []byte("GIT_AUTHOR_EMAIL='e'\nGIT_AUTHOR_NAME='Alice'\nGIT_AUTHOR_DATE='d'\n"),
			wantField: "GIT_AUTHOR_NAME",
		},
		{
			name:      "missing date line",
			raw:       []byte("GIT_AUTHOR_NAME='Alice'\nGIT_AUTHOR_EMAIL='e'\n"),
			wantField: "GIT_AUTHOR_DATE",
		},
		{
			name:      "missing final LF",
			raw:       []byte("GIT_AUTHOR_NAME='Alice'\nGIT_AUTHOR_EMAIL='e'\nGIT_AUTHOR_DATE='d'"),
			wantField: "GIT_AUTHOR_DATE",
		},
		{
			name:      "unterminated single quote",
			raw:       []byte("GIT_AUTHOR_NAME='Alice\nGIT_AUTHOR_EMAIL='e'\nGIT_AUTHOR_DATE='d'\n"),
			wantField: "GIT_AUTHOR_NAME",
		},
		{
			name:      "crlf line ending",
			raw:       []byte("GIT_AUTHOR_NAME='Alice'\r\nGIT_AUTHOR_EMAIL='e'\r\nGIT_AUTHOR_DATE='d'\r\n"),
			wantField: "GIT_AUTHOR_NAME",
		},
		{
			name: "extra fourth line",
			raw:  []byte("GIT_AUTHOR_NAME='Alice'\nGIT_AUTHOR_EMAIL='e'\nGIT_AUTHOR_DATE='d'\nGIT_COMMITTER_NAME='c'\n"),
		},
	}

	for _, tc := range rejectCases {
		_, err := statefiles.ParseAuthorScript(tc.raw, tc.amGrammar)
		if !errors.Is(err, statefiles.ErrCorrupt) {
			t.Fatalf("%s: got %v, want ErrCorrupt", tc.name, err)
		}
		var ce *statefiles.CorruptStateError
		if !errors.As(err, &ce) || ce == nil {
			t.Fatalf("%s: expected *CorruptStateError, got %T", tc.name, err)
		}
		if tc.wantField != "" && ce.Field != tc.wantField {
			t.Fatalf("%s: Field = %q, want %q", tc.name, ce.Field, tc.wantField)
		}
	}
}

func TestParseAuthorScriptRoundTripRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		noNulLF := rapid.StringOf(rapid.Rune().Filter(func(r rune) bool {
			return r != 0 && r != '\n'
		}))
		name := noNulLF.Draw(rt, "name")
		email := noNulLF.Draw(rt, "email")
		date := noNulLF.Draw(rt, "date")

		seqPayload := "GIT_AUTHOR_NAME=" + encodeSequencerSQ(name) + "\n" +
			"GIT_AUTHOR_EMAIL=" + encodeSequencerSQ(email) + "\n" +
			"GIT_AUTHOR_DATE=" + encodeSequencerSQ(date) + "\n"
		gotSeq, err := statefiles.ParseAuthorScript([]byte(seqPayload), false)
		if err != nil {
			rt.Fatalf("ParseAuthorScript(seq) failed on %q: %v", seqPayload, err)
		}
		if gotSeq.Name != name || gotSeq.Email != email || gotSeq.Date != date {
			rt.Fatalf("seq mismatch: got %+v, want (%q, %q, %q)", gotSeq, name, email, date)
		}

		amPayload := "GIT_AUTHOR_NAME=" + quote.SQQuote(name) + "\n" +
			"GIT_AUTHOR_EMAIL=" + quote.SQQuote(email) + "\n" +
			"GIT_AUTHOR_DATE=" + quote.SQQuote(date) + "\n"
		gotAM, err := statefiles.ParseAuthorScript([]byte(amPayload), true)
		if err != nil {
			rt.Fatalf("ParseAuthorScript(am) failed on %q: %v", amPayload, err)
		}
		if gotAM.Name != name || gotAM.Email != email || gotAM.Date != date {
			rt.Fatalf("am mismatch: got %+v, want (%q, %q, %q)", gotAM, name, email, date)
		}

		if strings.ContainsRune(name+email+date, '!') {
			if _, err := statefiles.ParseAuthorScript([]byte(amPayload), false); !errors.Is(err, statefiles.ErrCorrupt) {
				rt.Fatalf("expected sequencer grammar to reject am '\\!' escape in %q, got %v", amPayload, err)
			}
		}
	})
}
