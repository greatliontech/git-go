package lines_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSplitLinesAndBytesPreservation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-split", "REQ-line-diff-bytes")

	if got := lines.SplitLines(nil); got != nil {
		t.Fatalf("expected nil for empty input, got %v", got)
	}
	if got := lines.SplitLines([]byte{}); got != nil {
		t.Fatalf("expected nil for empty slice, got %v", got)
	}

	// Embedded NULs, CRLF, and incomplete final line are preserved verbatim (REQ-line-diff-split, REQ-line-diff-bytes).
	input := []byte("first\x00line\nsecond\r\nthird_no_lf")
	got := lines.SplitLines(input)
	if len(got) != 3 {
		t.Fatalf("got %d lines, want 3", len(got))
	}
	if got[0].Raw != "first\x00line\n" || !got[0].HasFinalLF() || got[0].ContentWithoutLF() != "first\x00line" {
		t.Fatalf("unexpected line 0: %+v", got[0])
	}
	if got[1].Raw != "second\r\n" || !got[1].HasFinalLF() || got[1].ContentWithoutLF() != "second\r" {
		t.Fatalf("unexpected line 1: %+v", got[1])
	}
	if got[2].Raw != "third_no_lf" || got[2].HasFinalLF() || got[2].ContentWithoutLF() != "third_no_lf" {
		t.Fatalf("unexpected line 2: %+v", got[2])
	}
}

func TestWhitespaceByteSetAndBlankLineRules(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-whitespace-bytes", "REQ-line-diff-blank")

	// REQ-line-diff-whitespace-bytes: only ' ', '\t', '\r', '\n' are Git whitespace;
	// '\v' (0x0b) and '\f' (0x0c) are NOT.
	for _, b := range []byte{' ', '\t', '\r', '\n'} {
		if !lines.IsGitSpace(b) {
			t.Fatalf("expected IsGitSpace(%q) = true", b)
		}
	}
	for _, b := range []byte{'\v', '\f', 0x85, 0xa0, 'a', '0'} {
		if lines.IsGitSpace(b) {
			t.Fatalf("expected IsGitSpace(%q) = false", b)
		}
	}

	// REQ-line-diff-blank: without identity flags, length <= 1 is blank (even a 1-byte incomplete line!).
	if !lines.IsBlankLine("\n", lines.WhitespaceNone) {
		t.Fatal("expected LF to be blank")
	}
	if !lines.IsBlankLine("x", lines.WhitespaceNone) {
		t.Fatal("expected 1-byte incomplete line to be blank under WhitespaceNone")
	}
	if lines.IsBlankLine(" \n", lines.WhitespaceNone) {
		t.Fatal("expected ' \\n' NOT to be blank under WhitespaceNone")
	}
	if !lines.IsBlankLine(" \t\r\n", lines.IgnoreSpaceAtEOL) {
		t.Fatal("expected ' \\t\\r\\n' to be blank when an identity flag is set")
	}
	if lines.IsBlankLine("\v\n", lines.IgnoreAllSpace) {
		t.Fatal("expected '\\v\\n' NOT to be blank even under IgnoreAllSpace")
	}
}

func TestWhitespaceIdentityRulesAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-exact-identity",
		"REQ-line-diff-whitespace-bytes",
		"REQ-line-diff-all-space",
		"REQ-line-diff-space-change",
		"REQ-line-diff-space-eol",
		"REQ-line-diff-cr-eol",
		"REQ-line-diff-space-precedence",
	)

	// REQ-line-diff-exact-identity
	exact := lines.ExactIdentity()
	if !lines.IsExactIdentity(nil) || !lines.IsExactIdentity(exact) || !lines.IsExactIdentity(lines.WhitespaceIdentity(lines.WhitespaceNone)) {
		t.Fatal("IsExactIdentity must report true for nil and WhitespaceNone exact identity")
	}
	if lines.IsExactIdentity(lines.WhitespaceIdentity(lines.IgnoreSpaceChange)) {
		t.Fatal("IsExactIdentity must report false for non-zero whitespace flags")
	}
	if exact.Equal("a\n", "a") {
		t.Fatal("exact identity must distinguish missing final LF")
	}
	if !exact.Equal("a\n", "a\n") || exact.Hash("a\n") != exact.Hash("a\n") {
		t.Fatal("exact identity must equate identical lines")
	}

	// REQ-line-diff-cr-eol: "x", "x\n", and "x\r\n" share an identity; "x\r" is distinct.
	crRule := lines.WhitespaceIdentity(lines.IgnoreCRAtEOL)
	equated := []string{"x", "x\n", "x\r\n"}
	for _, a := range equated {
		for _, b := range equated {
			if !crRule.Equal(a, b) {
				t.Fatalf("IgnoreCRAtEOL must equate %q and %q", a, b)
			}
			if crRule.Hash(a) != crRule.Hash(b) {
				t.Fatalf("IgnoreCRAtEOL hash mismatch for %q and %q: %d vs %d", a, b, crRule.Hash(a), crRule.Hash(b))
			}
		}
		if crRule.Equal(a, "x\r") {
			t.Fatalf("IgnoreCRAtEOL must distinguish %q from incomplete %q", a, "x\r")
		}
	}
	if crRule.Equal("x \n", "x\n") {
		t.Fatal("IgnoreCRAtEOL must not ignore trailing space")
	}

	// REQ-line-diff-space-eol
	eolRule := lines.WhitespaceIdentity(lines.IgnoreSpaceAtEOL)
	if !eolRule.Equal("a  \t\r\n", "a") || eolRule.Hash("a  \t\r\n") != eolRule.Hash("a") {
		t.Fatal("IgnoreSpaceAtEOL must ignore trailing whitespace and equate hashes")
	}
	if eolRule.Equal("a  b\n", "a b\n") {
		t.Fatal("IgnoreSpaceAtEOL must preserve interior whitespace differences")
	}
	if eolRule.Equal("a\v\n", "a\n") {
		t.Fatal("IgnoreSpaceAtEOL must treat VT as non-whitespace")
	}

	// REQ-line-diff-space-change
	chgRule := lines.WhitespaceIdentity(lines.IgnoreSpaceChange)
	if !chgRule.Equal("a   \tb \t\r\n", "a b\n") || chgRule.Hash("a   \tb \t\r\n") != chgRule.Hash("a b\n") {
		t.Fatal("IgnoreSpaceChange must equate non-empty interior runs and ignore trailing space")
	}
	if chgRule.Equal("ab\n", "a b\n") {
		t.Fatal("IgnoreSpaceChange must distinguish no interior whitespace from a non-empty run")
	}
	if chgRule.Equal(" a\n", "a\n") {
		t.Fatal("IgnoreSpaceChange must distinguish leading whitespace presence")
	}

	// REQ-line-diff-all-space
	allRule := lines.WhitespaceIdentity(lines.IgnoreAllSpace)
	if !allRule.Equal("  a \t b \r\n", "ab") || allRule.Hash("  a \t b \r\n") != allRule.Hash("ab") {
		t.Fatal("IgnoreAllSpace must ignore all 4 whitespace bytes")
	}
	if allRule.Equal("a\fb\n", "ab\n") {
		t.Fatal("IgnoreAllSpace must keep FF significant")
	}

	// REQ-line-diff-space-precedence: all-space > space-change > space-at-eol > cr-at-eol.
	combined1 := lines.IgnoreAllSpace | lines.IgnoreSpaceChange | lines.IgnoreSpaceAtEOL | lines.IgnoreCRAtEOL
	if combined1.EffectiveIdentityFlag() != lines.IgnoreAllSpace {
		t.Fatalf("got %v, want IgnoreAllSpace", combined1.EffectiveIdentityFlag())
	}
	combined2 := lines.IgnoreSpaceChange | lines.IgnoreSpaceAtEOL | lines.IgnoreCRAtEOL
	if combined2.EffectiveIdentityFlag() != lines.IgnoreSpaceChange {
		t.Fatalf("got %v, want IgnoreSpaceChange", combined2.EffectiveIdentityFlag())
	}
	combined3 := lines.IgnoreSpaceAtEOL | lines.IgnoreCRAtEOL
	if combined3.EffectiveIdentityFlag() != lines.IgnoreSpaceAtEOL {
		t.Fatalf("got %v, want IgnoreSpaceAtEOL", combined3.EffectiveIdentityFlag())
	}
}

func TestTrimCommonTail(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-line-diff-tail")

	// Short common suffixes (within the 4 KiB boundary-compaction safety margin)
	// remain untouched so downstream indent heuristics retain trailing context.
	shortA := []byte("diff1\ncommon\ncommon\n")
	shortB := []byte("diff2\ncommon\ncommon\n")
	ra, rb := lines.TrimCommonTail(shortA, shortB)
	if !bytes.Equal(ra, shortA) || !bytes.Equal(rb, shortB) {
		t.Fatal("expected short common suffix within safety margin not to be trimmed")
	}

	// Common trailing lines exceeding the 4 KiB safety margin trim cleanly on a
	// complete line boundary while preserving identical trimmed suffixes and
	// 0-based line coordinates.
	tail := bytes.Repeat([]byte("0123456789abcdef\n"), 400) // 6800 bytes
	a := append([]byte("old_header\npartial_"), tail...)
	b := append([]byte("new_header\nother___"), tail...)
	ra, rb = lines.TrimCommonTail(a, b)
	if len(ra) >= len(a) || len(rb) >= len(b) {
		t.Fatalf("expected common tail > 4 KiB to be trimmed: len(ra)=%d len(a)=%d", len(ra), len(a))
	}
	if ra[len(ra)-1] != '\n' || rb[len(rb)-1] != '\n' {
		t.Fatal("retained prefixes must end on a complete line boundary ('\\n')")
	}
	if !bytes.Equal(a[len(ra):], b[len(rb):]) {
		t.Fatal("trimmed suffixes must be byte-identical")
	}
	// Retained lines match the exact prefix lines of the original inputs.
	origA := lines.SplitLines(a)
	retA := lines.SplitLines(ra)
	for i := range retA {
		if retA[i].Raw != origA[i].Raw {
			t.Fatalf("retained line %d = %q, want %q", i, retA[i].Raw, origA[i].Raw)
		}
	}

	// Boundary sizes around the 4096-byte safety margin:
	// - exact 4096 bytes of common suffix -> untouched
	// - 4097 bytes (4096 safety margin + "\n") -> 1 trimmable byte is LF -> untouched
	// - 4098 bytes (4096 safety margin + "\nx") -> trims 1 byte ("x") after LF
	margin4096 := bytes.Repeat([]byte("a"), 4096)
	a4096 := append([]byte("1"), margin4096...)
	b4096 := append([]byte("2"), margin4096...)
	ra, rb = lines.TrimCommonTail(a4096, b4096)
	if !bytes.Equal(ra, a4096) || !bytes.Equal(rb, b4096) {
		t.Fatal("exact 4096-byte common suffix must not be trimmed")
	}

	a4097 := append(append([]byte("1"), margin4096...), '\n')
	b4097 := append(append([]byte("2"), margin4096...), '\n')
	ra, rb = lines.TrimCommonTail(a4097, b4097)
	if !bytes.Equal(ra, a4097) || !bytes.Equal(rb, b4097) {
		t.Fatal("4097-byte common suffix with single trimmable LF must not be trimmed")
	}

	a4098 := append(append([]byte("1"), margin4096...), '\n', 'x')
	b4098 := append(append([]byte("2"), margin4096...), '\n', 'x')
	ra, rb = lines.TrimCommonTail(a4098, b4098)
	if len(ra) != len(a4098)-1 || len(rb) != len(b4098)-1 || ra[len(ra)-1] != '\n' {
		t.Fatalf("4098-byte common suffix expected 1-byte trim after LF, got len(ra)=%d want %d", len(ra), len(a4098)-1)
	}

	// Common suffix > 4 KiB containing no '\n' in the trimmable portion stays untouched.
	noLF := bytes.Repeat([]byte("z"), 6000)
	aNoLF := append([]byte("old"), noLF...)
	bNoLF := append([]byte("new"), noLF...)
	ra, rb = lines.TrimCommonTail(aNoLF, bNoLF)
	if !bytes.Equal(ra, aNoLF) || !bytes.Equal(rb, bNoLF) {
		t.Fatal("common suffix without LF in trimmable region must not be trimmed")
	}

	// Identical > 4 KiB inputs trim cleanly on a complete line boundary.
	ident := bytes.Repeat([]byte("same_line_0123456789\n"), 300) // 6300 bytes
	ra, rb = lines.TrimCommonTail(ident, ident)
	if len(ra) >= len(ident) || len(ra) != len(rb) || ra[len(ra)-1] != '\n' || !bytes.Equal(ra, rb) {
		t.Fatalf("identical > 4 KiB inputs expected line-aligned trim, got len(ra)=%d len(rb)=%d", len(ra), len(rb))
	}
}

func TestPropertySplitAndIdentityHashCoherence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-split",
		"REQ-line-diff-bytes",
		"REQ-line-diff-exact-identity",
		"REQ-line-diff-all-space",
		"REQ-line-diff-space-change",
		"REQ-line-diff-space-eol",
		"REQ-line-diff-cr-eol",
	)

	rapid.Check(t, func(t *rapid.T) {
		data := genDiffText().Draw(t, "data")
		split := lines.SplitLines(data)
		var joined strings.Builder
		for i, l := range split {
			if l.Raw == "" {
				t.Fatalf("line %d is empty", i)
			}
			if i+1 < len(split) && !l.HasFinalLF() {
				t.Fatalf("non-final line %d missing LF: %q", i, l.Raw)
			}
			joined.WriteString(l.Raw)
		}
		if joined.String() != string(data) {
			t.Fatalf("rejoined lines %q != original %q", joined.String(), string(data))
		}

		flags := rapid.SampledFrom([]lines.WhitespaceFlags{
			lines.WhitespaceNone,
			lines.IgnoreCRAtEOL,
			lines.IgnoreSpaceAtEOL,
			lines.IgnoreSpaceChange,
			lines.IgnoreAllSpace,
		}).Draw(t, "flags")
		rule := lines.WhitespaceIdentity(flags)
		if gotFlags, ok := lines.WhitespaceFlagsOf(rule); !ok || gotFlags != flags.EffectiveIdentityFlag() {
			t.Fatalf("WhitespaceFlagsOf(%v) = (%v, %v), want (%v, true)", flags, gotFlags, ok, flags.EffectiveIdentityFlag())
		}
		for i := range split {
			for j := range split {
				if rule.Equal(split[i].Raw, split[j].Raw) {
					if rule.Hash(split[i].Raw) != rule.Hash(split[j].Raw) {
						t.Fatalf("Equal(%q, %q) under %v but Hash differs (%d vs %d)",
							split[i].Raw, split[j].Raw, flags, rule.Hash(split[i].Raw), rule.Hash(split[j].Raw))
					}
				}
			}
		}
	})
}
