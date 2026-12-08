package whitespace

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestFlagBitPositionsAndDefaultRule(t *testing.T) {
	t.Parallel()

	flags := []Flag{
		BlankAtEOL,
		SpaceBeforeTab,
		IndentWithNonTab,
		CRAtEOL,
		BlankAtEOF,
		TabInIndent,
		IncompleteLine,
	}
	var combined Flag
	for i, f := range flags {
		if f == 0 || f&(f-1) != 0 {
			t.Fatalf("flag[%d] = %#x is not a single-bit flag", i, f)
		}
		if combined&f != 0 {
			t.Fatalf("flag[%d] = %#x collides with earlier flag bits %#x", i, f, combined)
		}
		combined |= f
	}
	if TrailingSpace != (BlankAtEOL | BlankAtEOF) {
		t.Fatalf("TrailingSpace = %#x", TrailingSpace)
	}
	if DefaultFlags != (TrailingSpace|SpaceBeforeTab) || DefaultTabWidth != 8 {
		t.Fatalf("DefaultFlags=%#x DefaultTabWidth=%d", DefaultFlags, DefaultTabWidth)
	}

	def := DefaultRule()
	if def.Flags != DefaultFlags || def.TabWidth != DefaultTabWidth {
		t.Fatalf("DefaultRule() = %+v", def)
	}
	if err := ValidateRule(def); err != nil {
		t.Fatalf("ValidateRule(DefaultRule()) = %v", err)
	}
	wantAllSet := TrailingSpace | SpaceBeforeTab | IndentWithNonTab | BlankAtEOL | BlankAtEOF | IncompleteLine
	if got := AllSetFlags(); got != wantAllSet {
		t.Fatalf("AllSetFlags() = %#x, want %#x", got, wantAllSet)
	}
}

func TestValidateRule(t *testing.T) {
	t.Parallel()

	for tw := 1; tw <= 63; tw++ {
		if err := ValidateRule(Rule{Flags: DefaultFlags, TabWidth: tw}); err != nil {
			t.Fatalf("ValidateRule(tw=%d): %v", tw, err)
		}
	}
	for _, badTW := range []int{-5, 0, 64, 100} {
		if err := ValidateRule(Rule{Flags: DefaultFlags, TabWidth: badTW}); !errors.Is(err, ErrInvalidRule) {
			t.Fatalf("ValidateRule(tw=%d) = %v, want ErrInvalidRule", badTW, err)
		}
	}
	if err := ValidateRule(Rule{Flags: TabInIndent | IndentWithNonTab, TabWidth: 8}); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("ValidateRule(TabInIndent|IndentWithNonTab) = %v, want ErrInvalidRule", err)
	}
}

func TestParseRuleAndOrderedPrefixes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-check-inputs")

	emptyRule, err := ParseRule("")
	if err != nil || emptyRule != DefaultRule() {
		t.Fatalf("ParseRule(\"\") = (%+v, %v), want DefaultRule()", emptyRule, err)
	}

	// Table-order prefix matching:
	// "t" -> trailing-space; "tab" -> tab-in-indent; "b" -> blank-at-eol;
	// "in" -> indent-with-non-tab; "inc" -> incomplete-line; "c" -> cr-at-eol; "s" -> space-before-tab.
	r, err := ParseRule(" -t, \t\n\r b, tab, inc, c, -s, tabwidth=4 ")
	if err != nil {
		t.Fatalf("ParseRule: %v", err)
	}
	wantFlags := BlankAtEOL | TabInIndent | IncompleteLine | CRAtEOL
	if r.Flags != wantFlags || r.TabWidth != 4 {
		t.Fatalf("ParseRule got (%#x, tw=%d), want (%#x, tw=4)", r.Flags, r.TabWidth, wantFlags)
	}

	// Bare "-" terminates rule scanning.
	rStop, err := ParseRule("-trailing-space,-,indent-with-non-tab")
	if err != nil {
		t.Fatalf("ParseRule bare '-': %v", err)
	}
	if (rStop.Flags&TrailingSpace) != 0 || (rStop.Flags&IndentWithNonTab) != 0 {
		t.Fatalf("expected bare '-' to stop scanning before indent-with-non-tab, got %#x", rStop.Flags)
	}

	// A leading '-' is stripped before matching the "tabwidth=" prefix, so
	// -tabwidth=4 sets TabWidth=4 and out-of-range -tabwidth=0 is rejected.
	rNegTW, err := ParseRule("indent-with-non-tab,-tabwidth=4")
	if err != nil {
		t.Fatalf("ParseRule(indent-with-non-tab,-tabwidth=4): %v", err)
	}
	if (rNegTW.Flags&IndentWithNonTab) == 0 || rNegTW.TabWidth != 4 {
		t.Fatalf("ParseRule(indent-with-non-tab,-tabwidth=4) = %+v, want IndentWithNonTab and TabWidth=4", rNegTW)
	}

	// Invalid tabwidth= values (both plain and '-' prefixed).
	for _, bad := range []string{"tabwidth=", "tabwidth=0", "tabwidth=64", "tabwidth=-1", "tabwidth=abc", "-tabwidth=0", "-tabwidth=64"} {
		_, err := ParseRule(bad)
		var rErr *InvalidRuleError
		if !errors.Is(err, ErrInvalidRule) || !errors.As(err, &rErr) || rErr.Option != "whitespace.tabwidth" {
			t.Fatalf("ParseRule(%q) = %#v, want InvalidRuleError(Option=whitespace.tabwidth)", bad, err)
		}
	}

	// Simultaneous tab-in-indent and indent-with-non-tab.
	spec := "tab-in-indent,indent-with-non-tab"
	_, err = ParseRule(spec)
	var exclErr *InvalidRuleError
	if !errors.Is(err, ErrInvalidRule) || !errors.As(err, &exclErr) || exclErr.Option != "whitespace" || exclErr.Value != spec {
		t.Fatalf("ParseRule(%q) = %#v, want InvalidRuleError(Option=whitespace, Value=%q)", spec, err, spec)
	}
}

func TestAllSetFlags(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-check-inputs")

	wantSet := TrailingSpace | SpaceBeforeTab | IndentWithNonTab | BlankAtEOL | BlankAtEOF | IncompleteLine
	if got := AllSetFlags(); got != wantSet {
		t.Fatalf("AllSetFlags() = %#x, want %#x", got, wantSet)
	}
	if (AllSetFlags() & CRAtEOL) != 0 {
		t.Fatal("AllSetFlags() must exclude permissive flag CRAtEOL")
	}
	if (AllSetFlags() & TabInIndent) != 0 {
		t.Fatal("AllSetFlags() must exclude opt-in flag TabInIndent")
	}
	if err := ValidateRule(Rule{Flags: AllSetFlags(), TabWidth: DefaultTabWidth}); err != nil {
		t.Fatalf("ValidateRule(AllSetFlags): %v", err)
	}
}

func TestRapidParseAndValidateRuleRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-check-inputs")

	rapid.Check(t, func(t *rapid.T) {
		blankEOL := rapid.Bool().Draw(t, "blankEOL")
		blankEOF := rapid.Bool().Draw(t, "blankEOF")
		spaceBefore := rapid.Bool().Draw(t, "spaceBefore")
		crEOL := rapid.Bool().Draw(t, "crEOL")
		incomplete := rapid.Bool().Draw(t, "incomplete")
		indentChoice := rapid.IntRange(0, 2).Draw(t, "indentChoice") // 0: neither, 1: indent-with-non-tab, 2: tab-in-indent
		tw := rapid.IntRange(1, 63).Draw(t, "tabWidth")

		tokens := []string{"-trailing-space", "-space-before-tab"}
		var want Flag
		if blankEOL {
			tokens = append(tokens, "blank-at-eol")
			want |= BlankAtEOL
		}
		if blankEOF {
			tokens = append(tokens, "blank-at-eof")
			want |= BlankAtEOF
		}
		if spaceBefore {
			tokens = append(tokens, "space-before-tab")
			want |= SpaceBeforeTab
		}
		if crEOL {
			tokens = append(tokens, "cr-at-eol")
			want |= CRAtEOL
		}
		if incomplete {
			tokens = append(tokens, "incomplete-line")
			want |= IncompleteLine
		}
		switch indentChoice {
		case 1:
			tokens = append(tokens, "indent-with-non-tab")
			want |= IndentWithNonTab
		case 2:
			tokens = append(tokens, "tab-in-indent")
			want |= TabInIndent
		}
		tokens = append(tokens, fmt.Sprintf("tabwidth=%d", tw))

		got, err := ParseRule(strings.Join(tokens, ","))
		if err != nil {
			t.Fatalf("ParseRule: %v", err)
		}
		if got.Flags != want || got.TabWidth != tw {
			t.Fatalf("got %+v, want Flags=%#x TabWidth=%d", got, want, tw)
		}
		if err := ValidateRule(got); err != nil {
			t.Fatalf("ValidateRule(%+v): %v", got, err)
		}
	})
}
