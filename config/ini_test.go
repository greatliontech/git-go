package config_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSyntaxParsingWhitespaceAndEscapes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-section",
		"REQ-config-subsection-escapes",
		"REQ-config-file-lines",
		"REQ-config-assignment",
		"REQ-config-comments",
		"REQ-config-whitespace",
		"REQ-config-value-escapes",
		"REQ-config-continuation",
		"REQ-config-origin",
	)

	// Whitespace and inline comment corpus, plus BOM,
	// CRLF, legacy subsections (including [section.]), quoted subsection escapes,
	// valueless vs empty, same-line section+entry, and line continuations.
	raw := "\xef\xbb\xbf" +
		"# leading comment\r\n" +
		"; semicolon comment\n" +
		"[section]\r\n" +
		"\tsolid = rock\n" +
		"\tsparse = big \t\t blue\n" +
		"\tsparseAndTail = big \t\t blue \n" +
		"\tsparseAndTailQuoted = \"big \t\t blue \"\n" +
		"\tsparseAndBiggerTail = big \t\t blue \t \t\n" +
		"\tsparseAndBiggerTailQuoted = \"big \t\t blue \t \t\"\n" +
		"\tsparseAndBiggerTailQuotedPlus = \"big \t\t blue \t \t\"\t \n" +
		"\theadAndTail = \tbig blue \n" +
		"\theadAndTailQuoted = \"\tbig blue \"\n" +
		"\theadAndTailQuotedPlus = \"\tbig blue \" \n" +
		"\tannotated = big blue\t# to be discarded\n" +
		"\tannotatedQuoted = \"big blue\"\t# to be discarded\n" +
		"\tvaluelessVar\n" +
		"\temptyVar =\n" +
		"\tescaped = \"a\\nb\\tc\\bd\\\\e\\\"f\"\n" +
		"\tcontinued = first \\\r\n" +
		"  second \\\n" +
		"\tthird\n" +
		"[section.SubSection]\n" +
		"\tkey = one\n" +
		"[section \"SubSection\"]\n" +
		"\tkey = two\n" +
		"\tvtAndFf = \v\f\n" +
		"[section.]\n" +
		"\temptySubLegacy = yes\n" +
		"[section \"\"]\n" +
		"\temptySubQuoted = yes\n" +
		"[remote \"sub\\\"quote\\\\slash\"] sameLine = ok"

	orig := config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  ".git/config",
	}
	src, err := config.Parse([]byte(raw), orig)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	want := []struct {
		key       string
		val       string
		valueless bool
		line      int
	}{
		{"section.solid", "rock", false, 4},
		{"section.sparse", "big \t\t blue", false, 5},
		{"section.sparseandtail", "big \t\t blue", false, 6},
		{"section.sparseandtailquoted", "big \t\t blue ", false, 7},
		{"section.sparseandbiggertail", "big \t\t blue", false, 8},
		{"section.sparseandbiggertailquoted", "big \t\t blue \t \t", false, 9},
		{"section.sparseandbiggertailquotedplus", "big \t\t blue \t \t", false, 10},
		{"section.headandtail", "big blue", false, 11},
		{"section.headandtailquoted", "\tbig blue ", false, 12},
		{"section.headandtailquotedplus", "\tbig blue ", false, 13},
		{"section.annotated", "big blue", false, 14},
		{"section.annotatedquoted", "big blue", false, 15},
		{"section.valuelessvar", "", true, 16},
		{"section.emptyvar", "", false, 17},
		{"section.escaped", "a\nb\tc\bd\\e\"f", false, 18},
		{"section.continued", "first   second \tthird", false, 21},
		{"section.subsection.key", "one", false, 23},
		{"section.SubSection.key", "two", false, 25},
		{"section.SubSection.vtandff", "\v\f", false, 26},
		{"section..emptysublegacy", "yes", false, 28},
		{"section..emptysubquoted", "yes", false, 30},
		{`remote.sub"quote\slash.sameline`, "ok", false, 31},
	}

	if len(src.Entries) != len(want) {
		t.Fatalf("got %d entries, want %d", len(src.Entries), len(want))
	}
	for i, w := range want {
		got := src.Entries[i]
		if got.Key.String() != w.key {
			t.Fatalf("entry %d key = %q, want %q", i, got.Key.String(), w.key)
		}
		if got.Value != w.val || got.Valueless != w.valueless {
			t.Fatalf("entry %d (%s) = (%q, valueless=%v), want (%q, valueless=%v)",
				i, w.key, got.Value, got.Valueless, w.val, w.valueless)
		}
		if got.Origin.Line != w.line || got.Origin.Name != ".git/config" || got.Origin.Scope != config.ScopeLocal {
			t.Fatalf("entry %d (%s) origin = %+v, want line %d", i, w.key, got.Origin, w.line)
		}
	}
	if !src.Entries[19].Key.HasSubsection() || src.Entries[19].Key.Subsection() != "" {
		t.Fatalf("expected [section.] to preserve empty subsection, got %+v", src.Entries[19].Key)
	}
	if !src.Entries[20].Key.HasSubsection() || src.Entries[20].Key.Subsection() != "" {
		t.Fatalf("expected [section \"\"] to preserve empty subsection, got %+v", src.Entries[20].Key)
	}

	events, _, err := config.ParseEvents([]byte(raw), orig)
	if err != nil {
		t.Fatalf("ParseEvents failed: %v", err)
	}
	if len(events) < 2 {
		t.Fatalf("expected at least 2 events, got %d", len(events))
	}
	lastEntryEv := events[len(events)-2]
	eofEv := events[len(events)-1]
	if lastEntryEv.Kind != config.EventEntry || lastEntryEv.Line != 31 {
		t.Fatalf("last entry event = %+v, want EventEntry at line 31", lastEntryEv)
	}
	if eofEv.Kind != config.EventEOF || eofEv.Line != 31 {
		t.Fatalf("EOF event = %+v, want EventEOF at line 31", eofEv)
	}
}

func TestSyntaxInvalidInputs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-invalid-syntax",
		"REQ-config-subsection-escapes",
		"REQ-config-value-escapes",
		"REQ-config-error-origin",
	)

	orig := config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  "bad.cfg",
	}

	badInputs := []struct {
		name     string
		input    string
		wantLine int
	}{
		{"partial 1-byte BOM", "\xef[core]\n\tbare = true\n", 1},
		{"partial 2-byte BOM", "\xef\xbb[core]\n\tbare = true\n", 1},
		{"partial 1-byte BOM followed by newline", "\xef\n", 1},
		{"partial 2-byte BOM followed by newline", "\xef\xbb\n", 1},
		{"partial BOM at EOF", "\xef", 1},
		{"BOM after line 1", "[core]\n\xef\xbb\xbfbare = true\n", 2},
		{"variable outside section", "bare = true\n", 1},
		{"empty section header", "[]\n", 1},
		{"unterminated section header", "[core\n", 1},
		{"unterminated section header at EOF", "[core", 1},
		{"legacy header with empty section", "[.sub]\n", 1},
		{"empty section before quoted subsection", "[ \"sub\"]\n", 1},
		{"dot in section before quoted subsection", "[sec.sub \"sub2\"]\n", 1},
		{"newline before subsection quote", "[sec \n \"sub\"]\n", 1},
		{"missing quote for subsection", "[sec sub]\n", 1},
		{"newline inside quoted subsection", "[sec \"sub\nline\"]\n", 1},
		{"EOF inside quoted subsection", "[sec \"sub", 1},
		{"NUL in quoted subsection", "[sec \"a\x00b\"]\n", 1},
		{"newline after backslash in subsection", "[sec \"sub\\\n\"]\n", 1},
		{"NUL after backslash in subsection", "[sec \"sub\\\x00\"]\n", 1},
		{"space between closing quote and bracket", "[sec \"sub\" ]\n", 1},
		{"invalid char in section header", "[sec_bad]\n", 1},
		{"variable starting with digit", "[core]\n\t1bad = true\n", 2},
		{"comment after valueless variable without =", "[core]\n\tbare # comment\n", 2},
		{"garbage after variable name", "[core]\n\tbare : true\n", 2},
		{"unterminated quote in value", "[core]\n\tx = \"unclosed\n", 2},
		{"unknown escape in value", "[core]\n\tx = \\a\n", 2},
		{"trailing backslash at EOF", "[core]\n\tx = \\", 2},
		{"NUL byte in value", "[core]\n\tx = a\x00b\n", 2},
		{"vertical tab before variable", "[core]\n\vbare = true\n", 2},
		{"form feed before variable", "[core]\n\fbare = true\n", 2},
		{"non-ASCII byte in section name", "[c\xc3\xb6re]\n\tbare = true\n", 1},
		{"non-ASCII byte starting variable name", "[core]\n\t\xc3\x89x = true\n", 2},
	}

	for _, tc := range badInputs {
		_, err := config.Parse([]byte(tc.input), orig)
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("%s: Parse(%q) = %v, want ErrInvalidConfig", tc.name, tc.input, err)
		}
		var synErr *config.SyntaxError
		if !errors.As(err, &synErr) {
			t.Fatalf("%s: expected *SyntaxError, got %T (%v)", tc.name, err, err)
		}
		if synErr.Origin.Line != tc.wantLine || synErr.Origin.Name != "bad.cfg" {
			t.Fatalf("%s: SyntaxError origin = %+v, want line %d in bad.cfg", tc.name, synErr.Origin, tc.wantLine)
		}
	}
}

func TestFormattingAndCommentPreparation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-comment",
		"REQ-config-edit-encoding",
		"REQ-config-edit-header-encoding",
		"REQ-config-edit-zero",
	)

	// Comment preparation rules (REQ-config-comment).
	commentCases := []struct {
		in   string
		want string
	}{
		{"why", " # why"},
		{"# why2", " # why2"},
		{"#abc", " #abc"},
		{"  # why3", "  # why3"},
		{"\t# and comment", "\t# and comment"},
		{"", " # "},
	}
	for _, tc := range commentCases {
		got, err := config.PrepareComment(tc.in)
		if err != nil {
			t.Fatalf("PrepareComment(%q) failed: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("PrepareComment(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{"a\nb", "a\rb", "a\x00b"} {
		if _, err := config.PrepareComment(bad); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("PrepareComment(%q) = %v, want ErrInvalidConfig", bad, err)
		}
	}

	// Section header formatting.
	secPlain := config.MustNewSection("core", "")
	hdr, err := config.FormatSectionHeader(secPlain)
	if err != nil || hdr != "[core]\n" {
		t.Fatalf("FormatSectionHeader(core) = (%q, %v)", hdr, err)
	}
	secSub := config.MustNewSection("remote", `a"b\c`)
	hdr, err = config.FormatSectionHeader(secSub)
	if err != nil || hdr != "[remote \"a\\\"b\\\\c\"]\n" {
		t.Fatalf("FormatSectionHeader(remote) = (%q, %v)", hdr, err)
	}
	if _, err := config.FormatSectionHeader(config.SectionKey{}); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("FormatSectionHeader(zero) = %v, want ErrInvalidKey", err)
	}

	// FormatEntry error cases.
	if _, err := config.FormatEntry("1bad", "v", false, opt.Unset[string]()); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("FormatEntry(1bad) = %v, want ErrInvalidKey", err)
	}
	if _, err := config.FormatEntry("ok", "a\x00b", false, opt.Unset[string]()); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("FormatEntry(NUL) = %v, want ErrInvalidConfig", err)
	}
	if _, err := config.FormatEntry("ok", "v", false, opt.Of("line1\nline2")); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("FormatEntry(badComment) = %v, want ErrInvalidConfig", err)
	}
	if _, err := config.FormatEntry("ok", "", true, opt.Of("why")); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("FormatEntry(valueless+comment) = %v, want ErrInvalidConfig", err)
	}
}

func TestSyntaxRoundTripRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-edit-encoding",
		"REQ-config-edit-header-encoding",
		"REQ-config-value-escapes",
		"REQ-config-whitespace",
	)

	secGen := rapid.StringMatching(`[a-z0-9-]{1,10}`)
	subGen := rapid.SliceOfN(rapid.ByteRange(1, 255).Filter(func(b byte) bool {
		return b != '\n'
	}), 0, 16)
	nameGen := rapid.StringMatching(`[a-z][a-z0-9-]{0,10}`)
	valGen := rapid.SliceOfN(rapid.ByteRange(1, 255), 0, 32)

	rapid.Check(t, func(rt *rapid.T) {
		sec := secGen.Draw(rt, "sec")
		hasSub := rapid.Bool().Draw(rt, "hasSub")
		var sub string
		if hasSub {
			sub = string(subGen.Draw(rt, "sub"))
		}
		name := nameGen.Draw(rt, "name")
		valueless := rapid.Bool().Draw(rt, "valueless")
		var val string
		if !valueless {
			val = string(valGen.Draw(rt, "val"))
		}

		var sk config.SectionKey
		var err error
		if hasSub && sub == "" {
			sk, err = config.NewSectionWithEmptySubsection(sec)
		} else {
			sk, err = config.NewSection(sec, sub)
		}
		if err != nil {
			rt.Fatalf("NewSection: %v", err)
		}
		hdr, err := config.FormatSectionHeader(sk)
		if err != nil {
			rt.Fatalf("FormatSectionHeader: %v", err)
		}
		line, err := config.FormatEntry(name, val, valueless, opt.Unset[string]())
		if err != nil {
			rt.Fatalf("FormatEntry: %v", err)
		}

		parsed, err := config.Parse([]byte(hdr+line), config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "test"})
		if err != nil {
			rt.Fatalf("Parse(%q) failed: %v", hdr+line, err)
		}
		if len(parsed.Entries) != 1 {
			rt.Fatalf("expected 1 entry, got %d", len(parsed.Entries))
		}
		got := parsed.Entries[0]
		if got.Key.SectionKey() != sk || got.Key.Name() != name || got.Valueless != valueless || got.Value != val {
			rt.Fatalf("round-trip mismatch: got %+v, want sec=%+v name=%q val=%q valueless=%v",
				got, sk, name, val, valueless)
		}
	})
}

func TestParsePartialRetainsPrefixEntriesBeforeSyntaxError(t *testing.T) {
	t.Parallel()

	raw := []byte("[submodule \"sub1\"]\n\tpath = a\n\turl = https://example.com/a.git\n[broken\n")
	entries, err := config.ParsePartial(raw, config.Origin{Kind: config.OriginKindBlob, Name: ".gitmodules"})
	if err == nil {
		t.Fatal("expected syntax error on unclosed section header")
	}
	if len(entries) != 2 || entries[0].Key.Subsection() != "sub1" || entries[0].Value != "a" || entries[1].Value != "https://example.com/a.git" {
		t.Fatalf("ParsePartial entries = %+v, want 2 prefix entries", entries)
	}
}
