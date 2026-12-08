package mailmap_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/rules/mailmap"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestParseUnitFormsCommentsPairsAndFallbacks(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-comment",
		"REQ-mailmap-pair",
		"REQ-mailmap-forms",
		"REQ-mailmap-parse-fallback",
	)

	origin := mailmap.SourceOrigin{Kind: mailmap.SourceFile, Name: "test.map"}

	raw := strings.Join([]string{
		"# full-line comment <ignored@x>",
		"",
		"  #NotComment <hash@x>",
		"; Bee <b@x>",
		"Cee <cee@x> <#@x>",
		"Dee <dee@x> <d@e#x>",
		"\vVT Name\f <new@x> \vOld VT\f <old@x>",
		"Ah <ah@x> < a@x >",
		"NameOnly <e1@x>",
		"<E2@x> <e2@x>",
		"Canon <E3@x> <e3@x>",
		"Canon4 <E4@x> Orig4 <e4@x>",
		"<E5@x> Orig5 <e5@x>",
		"<noop@x>",
		"Bad <>",
		"Cee <> <c@x>",
		"EmptyOld <eo@x> <>",
		"Valid <v@x> garbage without brackets",
		"ValidUnclosed <vu@x> <unclosed",
		"TwoPairs <tp@x> OldTP <otp@x> ThirdIgnored <third@x> # not comment",
		"Greater > InName <a<b@x> Old > Name <c<d@x>",
		"NoBracketsAtAll",
		"MissingClose <open@x",
		"   \t\r <blankname@x>",
	}, "\n") + "\n"

	got := mailmap.ParseBytes([]byte(raw), origin)

	want := []mailmap.Entry{
		{
			OldEmail:   "hash@x",
			NewName:    "#NotComment",
			HasNewName: true,
			Origin:     origin,
			Unit:       3,
		},
		{
			OldEmail:   "b@x",
			NewName:    "; Bee",
			HasNewName: true,
			Origin:     origin,
			Unit:       4,
		},
		{
			OldEmail:    "#@x",
			NewName:     "Cee",
			HasNewName:  true,
			NewEmail:    "cee@x",
			HasNewEmail: true,
			Origin:      origin,
			Unit:        5,
		},
		{
			OldEmail:    "d@e#x",
			NewName:     "Dee",
			HasNewName:  true,
			NewEmail:    "dee@x",
			HasNewEmail: true,
			Origin:      origin,
			Unit:        6,
		},
		{
			OldEmail:    "old@x",
			OldName:     "\vOld VT\f",
			HasOldName:  true,
			NewName:     "\vVT Name\f",
			HasNewName:  true,
			NewEmail:    "new@x",
			HasNewEmail: true,
			Origin:      origin,
			Unit:        7,
		},
		{
			OldEmail:    " a@x ",
			NewName:     "Ah",
			HasNewName:  true,
			NewEmail:    "ah@x",
			HasNewEmail: true,
			Origin:      origin,
			Unit:        8,
		},
		{
			OldEmail:   "e1@x",
			NewName:    "NameOnly",
			HasNewName: true,
			Origin:     origin,
			Unit:       9,
		},
		{
			OldEmail:    "e2@x",
			NewEmail:    "E2@x",
			HasNewEmail: true,
			Origin:      origin,
			Unit:        10,
		},
		{
			OldEmail:    "e3@x",
			NewName:     "Canon",
			HasNewName:  true,
			NewEmail:    "E3@x",
			HasNewEmail: true,
			Origin:      origin,
			Unit:        11,
		},
		{
			OldEmail:    "e4@x",
			OldName:     "Orig4",
			HasOldName:  true,
			NewName:     "Canon4",
			HasNewName:  true,
			NewEmail:    "E4@x",
			HasNewEmail: true,
			Origin:      origin,
			Unit:        12,
		},
		{
			OldEmail:    "e5@x",
			OldName:     "Orig5",
			HasOldName:  true,
			NewEmail:    "E5@x",
			HasNewEmail: true,
			Origin:      origin,
			Unit:        13,
		},
		{
			OldEmail: "noop@x",
			Origin:   origin,
			Unit:     14,
		},
		{
			OldEmail:    "",
			NewName:     "EmptyOld",
			HasNewName:  true,
			NewEmail:    "eo@x",
			HasNewEmail: true,
			Origin:      origin,
			Unit:        17,
		},
		{
			OldEmail:   "v@x",
			NewName:    "Valid",
			HasNewName: true,
			Origin:     origin,
			Unit:       18,
		},
		{
			OldEmail:   "vu@x",
			NewName:    "ValidUnclosed",
			HasNewName: true,
			Origin:     origin,
			Unit:       19,
		},
		{
			OldEmail:    "otp@x",
			OldName:     "OldTP",
			HasOldName:  true,
			NewName:     "TwoPairs",
			HasNewName:  true,
			NewEmail:    "tp@x",
			HasNewEmail: true,
			Origin:      origin,
			Unit:        20,
		},
		{
			OldEmail:    "c<d@x",
			OldName:     "Old > Name",
			HasOldName:  true,
			NewName:     "Greater > InName",
			HasNewName:  true,
			NewEmail:    "a<b@x",
			HasNewEmail: true,
			Origin:      origin,
			Unit:        21,
		},
		{
			OldEmail: "blankname@x",
			Origin:   origin,
			Unit:     24,
		},
	}

	if !slices.Equal(got, want) {
		t.Fatalf("ParseBytes mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestParseUnifiedLongLinesNULAndBOM(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-file-lines",
		"REQ-mailmap-blob-lines",
		"REQ-mailmap-value-lines",
		"REQ-mailmap-comment",
		"REQ-mailmap-pair",
	)

	origin := mailmap.SourceOrigin{Kind: mailmap.SourceBytes, Name: "inline"}

	// Long lines (>1023 bytes) are never split at a fixed chunk boundary.
	paddedName := strings.Repeat("N", 2048)
	longLine := paddedName + " <new@x> Old <old@x>"
	gotLong := mailmap.ParseBytes([]byte(longLine), origin)
	wantLong := []mailmap.Entry{
		{
			OldEmail:    "old@x",
			OldName:     "Old",
			HasOldName:  true,
			NewName:     paddedName,
			HasNewName:  true,
			NewEmail:    "new@x",
			HasNewEmail: true,
			Origin:      origin,
			Unit:        1,
		},
	}
	if !slices.Equal(gotLong, wantLong) {
		t.Fatalf("long line mismatch:\ngot:  %+v\nwant: %+v", gotLong, wantLong)
	}

	// NUL byte truncates only the current physical line and continues at the next line.
	withNUL := []byte("First <f@x>\x00 <after-nul@x>\nSecond <s@x> <s0@x>")
	gotNUL := mailmap.ParseBytes(withNUL, origin)
	if len(gotNUL) != 2 || gotNUL[0].OldEmail != "f@x" || gotNUL[0].HasNewEmail ||
		gotNUL[1].OldEmail != "s0@x" || gotNUL[1].NewEmail != "s@x" || gotNUL[1].Unit != 2 {
		t.Fatalf("NUL handling = %+v", gotNUL)
	}

	// UTF-8 BOM, quotes, and backslashes are preserved verbatim.
	bomAndEscapes := []byte("\xef\xbb\xbf#BOMHash <bom@x>\n\"Quoted\\Name\" <q@x> <oq@x>\n")
	ents := mailmap.ParseBytes(bomAndEscapes, origin)
	if len(ents) != 2 {
		t.Fatalf("BOM/quotes len = %d (%+v), want 2", len(ents), ents)
	}
	if ents[0].NewName != "\xef\xbb\xbf#BOMHash" || ents[0].OldEmail != "bom@x" {
		t.Fatalf("BOM entry = %+v", ents[0])
	}
	if ents[1].NewName != "\"Quoted\\Name\"" || ents[1].NewEmail != "q@x" || ents[1].OldEmail != "oq@x" {
		t.Fatalf("quotes/backslash entry = %+v", ents[1])
	}
}

func TestParseBytesRapidInvariants(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-file-lines",
		"REQ-mailmap-blob-lines",
		"REQ-mailmap-value-lines",
		"REQ-mailmap-comment",
		"REQ-mailmap-pair",
		"REQ-mailmap-forms",
		"REQ-mailmap-parse-fallback",
		"REQ-mailmap-stable",
	)

	nameAlphabet := "abcXYZ09 #;\"\\\v\f"
	emailAlphabet := "abcXYZ09.@+-_ #"

	rapid.Check(t, func(t *rapid.T) {
		numLines := rapid.IntRange(0, 12).Draw(t, "numLines")
		var lines []string
		var expectedCount int
		for range numLines {
			kind := rapid.IntRange(0, 4).Draw(t, "lineKind")
			switch kind {
			case 0:
				commentBody := rapid.StringOfN(rapid.RuneFrom([]rune("abc <>@")), 0, 20, 20).Draw(t, "comment")
				lines = append(lines, "#"+commentBody)
			case 1:
				lines = append(lines, "no-angle-brackets")
			case 2:
				n1 := rapid.StringOfN(rapid.RuneFrom([]rune(nameAlphabet)), 1, 16, 16).Draw(t, "n1")
				e1 := rapid.StringOfN(rapid.RuneFrom([]rune(emailAlphabet)), 1, 16, 16).Draw(t, "e1")
				if strings.Trim(n1, " \t\r\n") == "" && len(n1) > 0 && n1[0] == '#' {
					n1 = "A"
				}
				if strings.HasPrefix(n1, "#") {
					n1 = " " + n1
				}
				lines = append(lines, n1+" <"+e1+">")
				expectedCount++
			case 3:
				n1 := rapid.StringOfN(rapid.RuneFrom([]rune(nameAlphabet)), 0, 16, 16).Draw(t, "n1_2")
				e1 := rapid.StringOfN(rapid.RuneFrom([]rune(emailAlphabet)), 1, 16, 16).Draw(t, "e1_2")
				n2 := rapid.StringOfN(rapid.RuneFrom([]rune(nameAlphabet)), 0, 16, 16).Draw(t, "n2_2")
				e2 := rapid.StringOfN(rapid.RuneFrom([]rune(emailAlphabet)), 0, 16, 16).Draw(t, "e2_2")
				line := n1 + " <" + e1 + "> " + n2 + " <" + e2 + ">"
				if strings.HasPrefix(line, "#") {
					line = " " + line
				}
				lines = append(lines, line)
				expectedCount++
			case 4:
				lines = append(lines, "SkippedEmptyFirst <> <old@x>")
			}
		}

		trailingLF := rapid.Bool().Draw(t, "trailingLF")
		joined := strings.Join(lines, "\n")
		if trailingLF && len(lines) > 0 {
			joined += "\n"
		}
		buf := []byte(joined)
		origin := mailmap.SourceOrigin{Kind: mailmap.SourceBytes, Name: "rapid"}

		got := mailmap.ParseBytes(buf, origin)
		if len(got) != expectedCount {
			t.Fatalf("len(entries) = %d, want %d (input=%q)", len(got), expectedCount, joined)
		}

		snapshot := slices.Clone(got)
		for i := range buf {
			buf[i] = '#'
		}
		if !slices.Equal(got, snapshot) {
			t.Fatal("mutating caller input slice altered already-parsed entries")
		}
	})
}
