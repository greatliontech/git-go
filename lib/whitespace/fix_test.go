package whitespace

import (
	"testing"

	"pgregory.net/rapid"
)

const fixableFlags = BlankAtEOL | SpaceBeforeTab | IndentWithNonTab | TabInIndent | IncompleteLine

func TestFixLineBehaviors(t *testing.T) {
	t.Parallel()

	// Empty line is unchanged even with IncompleteLine enabled.
	if got, changed := FixLine("", Rule{Flags: DefaultFlags | IncompleteLine, TabWidth: 8}); got != "" || changed {
		t.Fatalf("FixLine empty = (%q, %v), want (\"\", false)", got, changed)
	}

	// IncompleteLine adds '\n' when missing.
	if got, changed := FixLine("hello", Rule{Flags: IncompleteLine, TabWidth: 8}); got != "hello\n" || !changed {
		t.Fatalf("FixLine IncompleteLine = (%q, %v)", got, changed)
	}
	if got, changed := FixLine("hello\n", Rule{Flags: IncompleteLine, TabWidth: 8}); got != "hello\n" || changed {
		t.Fatalf("FixLine complete line = (%q, %v)", got, changed)
	}

	// BlankAtEOL + CRAtEOL interaction on CRLF lines.
	if got, changed := FixLine("foo\r\n", Rule{Flags: BlankAtEOL, TabWidth: 8}); got != "foo\n" || !changed {
		t.Fatalf("FixLine(foo\\r\\n, -cr-at-eol) = (%q, %v), want (\"foo\\n\", true)", got, changed)
	}
	if got, changed := FixLine("foo\r\n", Rule{Flags: BlankAtEOL | CRAtEOL, TabWidth: 8}); got != "foo\r\n" || changed {
		t.Fatalf("FixLine(foo\\r\\n, cr-at-eol) = (%q, %v), want (\"foo\\r\\n\", false)", got, changed)
	}
	if got, changed := FixLine("foo  \r\n", Rule{Flags: BlankAtEOL | CRAtEOL, TabWidth: 8}); got != "foo\r\n" || !changed {
		t.Fatalf("FixLine(foo  \\r\\n, cr-at-eol) = (%q, %v), want (\"foo\\r\\n\", true)", got, changed)
	}

	// SpaceBeforeTab + IndentWithNonTab compaction to tabs of width TabWidth.
	if got, changed := FixLine("  \t      code\n", Rule{Flags: SpaceBeforeTab | IndentWithNonTab, TabWidth: 4}); got != "\t\t  code\n" || !changed {
		t.Fatalf("FixLine SpaceBeforeTab|IndentWithNonTab = (%q, %v), want (\"\\t\\t  code\\n\", true)", got, changed)
	}

	// IndentWithNonTab without SpaceBeforeTab must compact >= TabWidth space runs
	// even when they appear before a tab, while leaving < TabWidth space runs alone.
	nonTabOnly := Rule{Flags: IndentWithNonTab, TabWidth: 8}
	for _, tc := range []struct {
		in      string
		want    string
		changed bool
	}{
		{"        \tcode\n", "\t\tcode\n", true},
		{"        \t  code\n", "\t\t  code\n", true},
		{"\t        \tcode\n", "\t\t\tcode\n", true},
		{"       \tcode\n", "       \tcode\n", false},
		{"         \tcode\n", "\t\tcode\n", true},
		{"               \tcode\n", "\t\tcode\n", true},
		{"  \t        code\n", "\t\tcode\n", true},
	} {
		if got, changed := FixLine(tc.in, nonTabOnly); got != tc.want || changed != tc.changed {
			t.Fatalf("FixLine(%q, IndentWithNonTab) = (%q, %v), want (%q, %v)", tc.in, got, changed, tc.want, tc.changed)
		}
	}

	// SpaceBeforeTab + TabInIndent resolves both in a single pass by expanding
	// indentation tabs to spaces aligned to tab stops.
	tabRule, err := ParseRule("tab-in-indent")
	if err != nil {
		t.Fatalf("ParseRule(tab-in-indent): %v", err)
	}
	fixed, changed := FixLine(" \tcode\n", tabRule)
	if fixed != "        code\n" || !changed {
		t.Fatalf("FixLine(\" \\tcode\\n\", tab-in-indent) = (%q, %v), want (\"        code\\n\", true)", fixed, changed)
	}
	if again, changed2 := FixLine(fixed, tabRule); again != fixed || changed2 {
		t.Fatalf("FixLine second pass = (%q, %v), want idempotent (%q, false)", again, changed2, fixed)
	}
}

func TestFixLineTabStopAlignmentTable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		tabWidth int
		in       string
		want     string
	}{
		{name: "midline_tab_preserved", tabWidth: 8, in: "alpha\tbeta\n", want: "alpha\tbeta\n"},
		{name: "leading_tab_tw8", tabWidth: 8, in: "\tbody\n", want: "        body\n"},
		{name: "one_space_then_tab_tw8", tabWidth: 8, in: " \tbody\n", want: "        body\n"},
		{name: "seven_spaces_then_tab_tw8", tabWidth: 8, in: "       \tbody\n", want: "        body\n"},
		{name: "eight_spaces_then_tab_tw8", tabWidth: 8, in: "        \tbody\n", want: "                body\n"},
		{name: "space_tab_space_tw8", tabWidth: 8, in: " \t body\n", want: "         body\n"},
		{name: "two_spaces_then_tab_tw4", tabWidth: 4, in: "  \tbody\n", want: "    body\n"},
		{name: "four_spaces_then_tab_tw4", tabWidth: 4, in: "    \tbody\n", want: "        body\n"},
		{name: "mixed_two_tabs_tw4", tabWidth: 4, in: " \t \tbody\n", want: "        body\n"},
		{name: "spaces_only_unchanged", tabWidth: 4, in: "      body\n", want: "      body\n"},
		{name: "trailing_tab_preserved_when_blank_eol_off", tabWidth: 4, in: "body\t\n", want: "body\t\n"},
	}

	for _, tc := range cases {
		rule := Rule{Flags: TabInIndent, TabWidth: tc.tabWidth}
		got, changed := FixLine(tc.in, rule)
		if got != tc.want {
			t.Fatalf("%s: FixLine(%q, tw=%d) = %q, want %q", tc.name, tc.in, tc.tabWidth, got, tc.want)
		}
		if changed != (tc.in != tc.want) {
			t.Fatalf("%s: changed = %v, want %v", tc.name, changed, tc.in != tc.want)
		}
	}
}

func TestRapidFixLineEliminatesViolationsAndIsIdempotent(t *testing.T) {
	t.Parallel()

	alphabet := []byte{' ', '\t', '\r', '\n', '\v', '\f', 'x', 'y'}
	rapid.Check(t, func(t *rapid.T) {
		rule := drawValidRule(t)
		var line string
		if rapid.Bool().Draw(t, "structured") {
			raw := rapid.SliceOfN(rapid.SampledFrom(alphabet), 1, 64).Draw(t, "structuredBytes")
			line = string(raw)
		} else {
			raw := rapid.SliceOfN(rapid.Byte(), 1, 64).Draw(t, "arbitraryBytes")
			line = string(raw)
		}

		fixed, changed := FixLine(line, rule)
		if changed != (fixed != line) {
			t.Fatalf("FixLine(%q, %+v): changed=%v disagrees with fixed!=line (%q)", line, rule, changed, fixed)
		}

		flags, spans := CheckLine(fixed, rule)
		if (flags & fixableFlags) != 0 {
			t.Fatalf("CheckLine(FixLine(%q, %+v) = %q) still has fixable flags %#x (spans=%+v)", line, rule, fixed, flags, spans)
		}
		if len(spans) != 0 {
			t.Fatalf("CheckLine(FixLine(%q, %+v) = %q) still has spans %+v", line, rule, fixed, spans)
		}

		// FixLine must reach a fixed point in a single pass.
		again, changedAgain := FixLine(fixed, rule)
		if again != fixed || changedAgain {
			t.Fatalf("FixLine not idempotent on %q (%+v): got (%q, %v)", fixed, rule, again, changedAgain)
		}
	})
}
