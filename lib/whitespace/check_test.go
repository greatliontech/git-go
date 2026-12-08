package whitespace

import (
	"slices"
	"testing"

	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCheckLineViolationsAndSpans(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-check-scan")

	// Multiple simultaneous spans: SpaceBeforeTab + IndentWithNonTab + BlankAtEOL (preserving CRAtEOL).
	rule := Rule{
		Flags:    BlankAtEOL | SpaceBeforeTab | IndentWithNonTab | CRAtEOL | IncompleteLine,
		TabWidth: 4,
	}
	line := "  \t\t    body  \t\r\n"
	flags, spans := CheckLine(line, rule)
	wantFlags := SpaceBeforeTab | IndentWithNonTab | BlankAtEOL
	if flags != wantFlags {
		t.Fatalf("flags = %#x, want %#x", flags, wantFlags)
	}
	wantSpans := []ViolationSpan{
		{Flag: SpaceBeforeTab, Start: 0, End: 2},
		{Flag: IndentWithNonTab, Start: 4, End: 8},
		{Flag: BlankAtEOL, Start: 12, End: 15},
	}
	if !slices.Equal(spans, wantSpans) {
		t.Fatalf("spans = %+v, want %+v", spans, wantSpans)
	}

	// Without CRAtEOL, trailing '\r' before '\n' is included in BlankAtEOL span.
	noCRRule := Rule{Flags: BlankAtEOL, TabWidth: 8}
	flagsCR, spansCR := CheckLine("foo\r\n", noCRRule)
	if flagsCR != BlankAtEOL || !slices.Equal(spansCR, []ViolationSpan{{Flag: BlankAtEOL, Start: 3, End: 4}}) {
		t.Fatalf("CheckLine(foo\\r\\n, -cr-at-eol) = (%#x, %+v)", flagsCR, spansCR)
	}
	withCRRule := Rule{Flags: BlankAtEOL | CRAtEOL, TabWidth: 8}
	flagsOK, spansOK := CheckLine("foo\r\n", withCRRule)
	if flagsOK != 0 || len(spansOK) != 0 {
		t.Fatalf("CheckLine(foo\\r\\n, cr-at-eol) = (%#x, %+v), want clean", flagsOK, spansOK)
	}

	// TabInIndent records each tab in indentation (and SpaceBeforeTab takes precedence on tabs preceded by spaces).
	tabRule := Rule{Flags: TabInIndent | IncompleteLine, TabWidth: 8}
	flagsTab, spansTab := CheckLine("\t \tcode", tabRule)
	if flagsTab != (TabInIndent | IncompleteLine) {
		t.Fatalf("flagsTab = %#x", flagsTab)
	}
	wantTabSpans := []ViolationSpan{
		{Flag: TabInIndent, Start: 0, End: 1},
		{Flag: TabInIndent, Start: 2, End: 3},
	}
	if !slices.Equal(spansTab, wantTabSpans) {
		t.Fatalf("spansTab = %+v, want %+v", spansTab, wantTabSpans)
	}

	// Zero TabWidth falls back to DefaultTabWidth (8).
	flagsDefTW, _ := CheckLine("       seven\n", Rule{Flags: IndentWithNonTab})
	if flagsDefTW != 0 {
		t.Fatalf("7 spaces with default tabwidth=8 falsely flagged: %#x", flagsDefTW)
	}
	flagsEightTW, _ := CheckLine("        eight\n", Rule{Flags: IndentWithNonTab})
	if flagsEightTW != IndentWithNonTab {
		t.Fatalf("8 spaces with default tabwidth=8 not flagged: %#x", flagsEightTW)
	}
	// Without SpaceBeforeTab, IndentWithNonTab only inspects spaces after the
	// last indentation tab.
	flagsPreTab, spansPreTab := CheckLine("        \tcode\n", Rule{Flags: IndentWithNonTab, TabWidth: 8})
	if flagsPreTab != 0 || len(spansPreTab) != 0 {
		t.Fatalf("CheckLine(8 spaces + tab, IndentWithNonTab) = (%#x, %+v), want clean", flagsPreTab, spansPreTab)
	}
}

func TestBlankLineAndEOFHelpers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-check-scan")

	if !IsBlankLine(nil) || !IsBlankLine([]byte(" \t\r\n\v\f")) {
		t.Fatal("expected IsBlankLine=true on empty and C ASCII whitespace")
	}
	if IsBlankLine([]byte(" a ")) || IsBlankLine([]byte{0x00}) {
		t.Fatal("expected IsBlankLine=false on non-whitespace")
	}

	if got := CountTrailingBlankLines(nil); got != 0 {
		t.Fatalf("CountTrailingBlankLines(nil) = %d, want 0", got)
	}
	if got := CountTrailingBlankLines([]byte("a\nb\n")); got != 0 {
		t.Fatalf("CountTrailingBlankLines(a\\nb\\n) = %d, want 0", got)
	}
	if got := CountTrailingBlankLines([]byte("a\n\n \t\n")); got != 2 {
		t.Fatalf("CountTrailingBlankLines = %d, want 2", got)
	}
	if got := CountTrailingBlankLines([]byte("a\n  ")); got != 1 {
		t.Fatalf("CountTrailingBlankLines(incomplete trailing blank) = %d, want 1", got)
	}

	// Regression case for newly added blank line at EOF (line 7) and single-line blank file.
	oldG := []byte("a\nb\n")
	newG := []byte("x\nx\nx\na\nb\nc\n\n")
	if got := FirstAddedBlankAtEOF(oldG, newG); got != 7 {
		t.Fatalf("FirstAddedBlankAtEOF(added blank at line 7) = %d, want 7", got)
	}
	if got := CountTrailingBlankLines([]byte(" \n")); got != 1 {
		t.Fatalf("CountTrailingBlankLines(single blank line) = %d, want 1", got)
	}
	if got := FirstAddedBlankAtEOF(nil, []byte(" \n")); got != 1 {
		t.Fatalf("FirstAddedBlankAtEOF(nil, single blank line) = %d, want 1", got)
	}
	if got := FirstAddedBlankAtEOF(newG, oldG); got != 0 {
		t.Fatalf("FirstAddedBlankAtEOF(fewer blanks) = %d, want 0", got)
	}
	if got := FirstAddedBlankAtEOF([]byte("a\n\n"), []byte("b\n\n")); got != 0 {
		t.Fatalf("FirstAddedBlankAtEOF(equal blanks) = %d, want 0", got)
	}
	if got := FirstAddedBlankAtEOF([]byte("a\n"), []byte("a\n   ")); got != 2 {
		t.Fatalf("FirstAddedBlankAtEOF(incomplete blank line 2) = %d, want 2", got)
	}
}

func TestRapidCheckLineSpanInvariants(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-check-scan")

	alphabet := []byte{' ', '\t', '\r', '\n', '\v', '\f', 'a', 'b', '0'}
	rapid.Check(t, func(t *rapid.T) {
		raw := rapid.SliceOfN(rapid.SampledFrom(alphabet), 0, 48).Draw(t, "line")
		line := string(raw)
		rule := drawValidRule(t)

		flags, spans := CheckLine(line, rule)

		var seenSpanFlags Flag
		prevEnd := 0
		for idx, sp := range spans {
			if sp.Start < 0 || sp.Start >= sp.End || sp.End > len(line) {
				t.Fatalf("span[%d] %+v out of bounds for len=%d", idx, sp, len(line))
			}
			if sp.Start < prevEnd {
				t.Fatalf("span[%d] %+v overlaps previous end %d", idx, sp, prevEnd)
			}
			prevEnd = sp.End
			seenSpanFlags |= sp.Flag

			if (flags & sp.Flag) == 0 {
				t.Fatalf("span[%d] flag %#x missing from returned flags %#x", idx, sp.Flag, flags)
			}
			seg := line[sp.Start:sp.End]
			switch sp.Flag {
			case SpaceBeforeTab:
				for i := range len(seg) {
					if seg[i] != ' ' {
						t.Fatalf("SpaceBeforeTab span %q contains non-space", seg)
					}
				}
				if sp.End >= len(line) || line[sp.End] != '\t' {
					t.Fatalf("SpaceBeforeTab span not followed by tab in %q", line)
				}
			case TabInIndent:
				if seg != "\t" {
					t.Fatalf("TabInIndent span = %q, want \\t", seg)
				}
			case IndentWithNonTab:
				if len(seg) < rule.TabWidth {
					t.Fatalf("IndentWithNonTab len=%d < tabWidth=%d", len(seg), rule.TabWidth)
				}
				for i := range len(seg) {
					if seg[i] != ' ' {
						t.Fatalf("IndentWithNonTab span %q contains non-space", seg)
					}
				}
			case BlankAtEOL:
				for i := range len(seg) {
					if !isASCIIWhitespace(seg[i]) {
						t.Fatalf("BlankAtEOL span %q contains non-whitespace", seg)
					}
				}
			default:
				t.Fatalf("unexpected span flag %#x", sp.Flag)
			}
		}

		const spanProducingFlags = BlankAtEOL | SpaceBeforeTab | IndentWithNonTab | TabInIndent
		if (flags & spanProducingFlags) != seenSpanFlags {
			t.Fatalf("returned span flags %#x != seen span flags %#x for %q", flags&spanProducingFlags, seenSpanFlags, line)
		}
	})
}
