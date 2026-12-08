package attr_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestParseAssignmentPrefixPrecedenceAndWholeLineInvalidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-attr-lines",
		"REQ-worktree-rules-attr-quote",
		"REQ-worktree-rules-attr-assignment",
		"REQ-worktree-rules-attr-names",
		"REQ-worktree-rules-attr-reserved",
		"REQ-worktree-rules-attr-invalid",
		"REQ-worktree-rules-macro-definition",
		"REQ-worktree-rules-macro-scope",
		"REQ-worktree-rules-malformed-glob",
		"REQ-worktree-rules-value-bytes",
	)

	defOpts := attr.DefaultParseOptions()
	if defOpts.AllowMacros || defOpts.CaseFold {
		t.Fatalf("DefaultParseOptions() = %+v", defOpts)
	}

	lines := []string{
		"   ",         // line 1: blank
		"\t# comment", // line 2: comment
		"bare_pat",    // line 3: 0 assignments
		`" d "` + "\ttest=d -off !unk empty= q=\"\\x\"",                // line 4: C-quoted pattern + 5 states
		`"unterminated fallback=yes`,                                   // line 5: failed unquote -> token `"unterminated`
		`"\777overflow" fallback=octal`,                                // line 6: failed octal -> token `"\777overflow"`
		`"[attr]" bracket_class=1`,                                     // line 7: exact "[attr]" is glob, NOT macro
		`[attr]custom_macro -diff merge=ours`,                          // line 8: macro definition
		`"[attr] padded_macro " text=auto`,                             // line 9: quoted macro with whitespace around name
		`"a\000b" truncated=1`,                                         // line 10: octal NUL truncates compiled pattern to "a"
		`"" empty_quoted=1`,                                            // line 11: empty unquoted pattern skipped cleanly without diagnostic
		`prefix_prec -unset_eq=ignored !unspec_eq=ignored set_eq=kept`, // line 12: '-' and '!' beat '=value'
		`bad_assign ok=1 --invalid=2`,                                  // line 13: invalid name '--invalid' -> DiagInvalidName
		`bad_empty_bang !`,                                             // line 14: empty name after '!' -> DiagInvalidName
		`bad_reserved ok=1 builtin_foo`,                                // line 15: reserved builtin_* -> DiagInvalidName
		`bad_reserved_unset -builtin_objectmode`,                       // line 16: reserved after '-' -> DiagInvalidName
		`[attr]builtin_mac -diff`,                                      // line 17: reserved macro name -> DiagInvalidName
		`"[attr]\000empty_after_nul" -diff`,                            // line 18: NUL right after [attr] yields empty macro name -> DiagInvalidName
		`!neg_rule text`,                                               // line 19: negative pattern -> DiagNegativePattern
		`"!quoted_neg" text`,                                           // line 20: C-quoted negative pattern -> DiagNegativePattern
		`\!literal_bang bang=ok`,                                       // line 21: escaped leading '!' is valid literal
		`[unclosed glob=ok`,                                            // line 22: malformed glob parses without diagnostic
		`"[attr]two names" -diff`,                                      // line 23: quoted macro takes first token "two"
		`"[attr]nul_mac\000ignored" -merge`,                            // line 24: quoted macro truncates at octal NUL -> "nul_mac"
	}

	res := attr.ParseSource([]byte(strings.Join(lines, "\n")), attr.ParseOptions{
		SourceKind:  attr.SourceTree,
		Source:      ".gitattributes",
		AllowMacros: true,
	})

	wantDiags := []attr.Diagnostic{
		{Kind: attr.DiagInvalidName, SourceKind: attr.SourceTree, Source: ".gitattributes", Line: 13},
		{Kind: attr.DiagInvalidName, SourceKind: attr.SourceTree, Source: ".gitattributes", Line: 14},
		{Kind: attr.DiagInvalidName, SourceKind: attr.SourceTree, Source: ".gitattributes", Line: 15},
		{Kind: attr.DiagInvalidName, SourceKind: attr.SourceTree, Source: ".gitattributes", Line: 16},
		{Kind: attr.DiagInvalidName, SourceKind: attr.SourceTree, Source: ".gitattributes", Line: 17},
		{Kind: attr.DiagInvalidName, SourceKind: attr.SourceTree, Source: ".gitattributes", Line: 18},
		{Kind: attr.DiagNegativePattern, SourceKind: attr.SourceTree, Source: ".gitattributes", Line: 19},
		{Kind: attr.DiagNegativePattern, SourceKind: attr.SourceTree, Source: ".gitattributes", Line: 20},
	}
	if len(res.Diagnostics) != len(wantDiags) {
		t.Fatalf("Diagnostics count = %d (%+v), want %d", len(res.Diagnostics), res.Diagnostics, len(wantDiags))
	}
	for i, wd := range wantDiags {
		got := res.Diagnostics[i]
		if got.Kind != wd.Kind || got.SourceKind != wd.SourceKind || got.Source != wd.Source || got.Line != wd.Line || got.Detail == "" {
			t.Fatalf("Diagnostic[%d] = %+v, want %+v", i, got, wd)
		}
	}

	// Verify parsed rules on valid lines (3, 4, 5, 6, 7, 8, 9, 10, 12, 21, 22, 23, 24 -> 13 rules).
	if len(res.Rules) != 13 {
		t.Fatalf("Rules count = %d, want 13", len(res.Rules))
	}

	// Line 4: C-quoted `" d "` and all 4 assignment forms without value unescaping.
	r4 := res.Rules[1]
	if r4.Line != 4 || r4.RawPattern != " d " || !r4.Pattern.Match(" d ", false) {
		t.Fatalf("line 4 rule = %+v", r4)
	}
	wantR4 := []attr.Assignment{
		{Name: "test", State: attr.ValueState("d")},
		{Name: "off", State: attr.UnsetState()},
		{Name: "unk", State: attr.UnspecifiedState()},
		{Name: "empty", State: attr.ValueState("")},
		{Name: "q", State: attr.ValueState(`"\x"`)},
	}
	if len(r4.Assignments) != len(wantR4) {
		t.Fatalf("line 4 assignments = %+v, want %+v", r4.Assignments, wantR4)
	}
	for i := range wantR4 {
		if r4.Assignments[i] != wantR4[i] {
			t.Fatalf("line 4 assignment[%d] = %+v, want %+v", i, r4.Assignments[i], wantR4[i])
		}
	}

	// Line 5 & 6: failed C-style unquote falls back to whitespace-delimited token.
	if res.Rules[2].RawPattern != `"unterminated` || !res.Rules[2].Pattern.Match(`"unterminated`, false) {
		t.Fatalf("line 5 fallback rule = %+v", res.Rules[2])
	}
	if res.Rules[3].RawPattern != `"\777overflow"` {
		t.Fatalf("line 6 fallback rule = %+v", res.Rules[3])
	}

	// Line 7: "[attr]" is a character-class glob matching 'a', 't', or 'r', not a macro.
	if res.Rules[4].IsMacro || !res.Rules[4].Pattern.Match("a", false) || res.Rules[4].Pattern.Match("z", false) {
		t.Fatalf("line 7 [attr] character-class rule = %+v", res.Rules[4])
	}

	// Line 8 & 9: macros.
	if !res.Rules[5].IsMacro || res.Rules[5].MacroName != "custom_macro" || res.Rules[5].RawPattern != "[attr]custom_macro" {
		t.Fatalf("line 8 macro = %+v", res.Rules[5])
	}
	if !res.Rules[6].IsMacro || res.Rules[6].MacroName != "padded_macro" {
		t.Fatalf("line 9 padded macro = %+v", res.Rules[6])
	}

	// Line 10: octal NUL inside C-quoted pattern truncates pattern at NUL.
	if res.Rules[7].RawPattern != "a" || !res.Rules[7].Pattern.Match("a", false) || res.Rules[7].Pattern.Match("ab", false) {
		t.Fatalf("line 10 NUL-truncated pattern = %+v", res.Rules[7])
	}

	// Line 12: '-' and '!' take precedence over '=value'.
	r12 := res.Rules[8]
	wantR12 := []attr.Assignment{
		{Name: "unset_eq", State: attr.UnsetState()},
		{Name: "unspec_eq", State: attr.UnspecifiedState()},
		{Name: "set_eq", State: attr.ValueState("kept")},
	}
	for i := range wantR12 {
		if r12.Assignments[i] != wantR12[i] {
			t.Fatalf("line 12 assignment[%d] = %+v, want %+v", i, r12.Assignments[i], wantR12[i])
		}
	}

	// Line 21 & 22: escaped '\!' matches '!literal_bang'; malformed '[unclosed' fails to match cleanly.
	if !res.Rules[9].Pattern.Match("!literal_bang", false) {
		t.Fatalf("line 21 escaped bang failed to match: %+v", res.Rules[9])
	}
	if res.Rules[10].Pattern.Match("[unclosed", false) {
		t.Fatalf("line 22 malformed bracket glob unexpectedly matched: %+v", res.Rules[10])
	}
	if !res.Rules[11].IsMacro || res.Rules[11].MacroName != "two" {
		t.Fatalf("line 23 quoted multi-word macro = %+v, want MacroName=\"two\"", res.Rules[11])
	}
	if !res.Rules[12].IsMacro || res.Rules[12].MacroName != "nul_mac" {
		t.Fatalf("line 24 quoted octal-NUL macro = %+v, want MacroName=\"nul_mac\"", res.Rules[12])
	}

	// Subdirectory scope (AllowMacros: false) rejects macro definitions with DiagMacroDisallowed.
	subRes := attr.ParseSource([]byte("[attr]submacro text\n*.go text\n"), attr.ParseOptions{
		SourceKind:  attr.SourceTree,
		Source:      "sub/.gitattributes",
		BasePrefix:  "sub",
		AllowMacros: false,
	})
	if len(subRes.Diagnostics) != 1 || subRes.Diagnostics[0].Kind != attr.DiagMacroDisallowed || subRes.Diagnostics[0].Line != 1 {
		t.Fatalf("subdir macro diagnostics = %+v", subRes.Diagnostics)
	}
	if len(subRes.Rules) != 1 || !subRes.Rules[0].Pattern.Match("sub/main.go", false) || subRes.Rules[0].Pattern.Match("other/main.go", false) {
		t.Fatalf("subdir remaining rule = %+v", subRes.Rules)
	}
}

func TestParseUnifiedByteFramingAndSizeBoundaries(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-attr-file-bytes",
		"REQ-worktree-rules-attr-blob-bytes",
		"REQ-worktree-rules-value-bytes",
		"REQ-worktree-rules-attr-size",
		"REQ-worktree-rules-attr-line-size",
	)

	// 1. Unified UTF-8 BOM on line 1, per-line NUL truncation, and final line without LF.
	bomAndNul := []byte("\xef\xbb\xbf*.go text\x00ignored_tail\n\xef\xbb\xbfsecond binary\x00ignored2\nthird eol=lf")

	parsed := attr.ParseSource(bomAndNul, attr.ParseOptions{
		SourceKind: attr.SourceTree,
		Source:     ".gitattributes",
	})
	if len(parsed.Diagnostics) != 0 || len(parsed.Rules) != 3 {
		t.Fatalf("ParseSource(bomAndNul) = (rules=%d, diags=%+v), want 3 rules & 0 diags", len(parsed.Rules), parsed.Diagnostics)
	}
	if parsed.Rules[0].RawPattern != "*.go" || len(parsed.Rules[0].Assignments) != 1 || parsed.Rules[0].Assignments[0] != (attr.Assignment{Name: "text", State: attr.SetState()}) {
		t.Fatalf("line 1 = %+v", parsed.Rules[0])
	}
	// BOM on line 2 is NOT stripped.
	if parsed.Rules[1].RawPattern != "\xef\xbb\xbfsecond" {
		t.Fatalf("line 2 RawPattern = %q, want BOM retained on line 2", parsed.Rules[1].RawPattern)
	}
	if parsed.Rules[2].RawPattern != "third" || parsed.Rules[2].Line != 3 {
		t.Fatalf("line 3 (no trailing LF) = %+v", parsed.Rules[2])
	}

	// Leading NUL truncates only line 1 and continues to line 2.
	nulStart := attr.ParseSource([]byte("\x00*.go text\n*.rs rust\n"), attr.DefaultParseOptions())
	if len(nulStart.Rules) != 1 || nulStart.Rules[0].RawPattern != "*.rs" || nulStart.Rules[0].Line != 2 || len(nulStart.Diagnostics) != 0 {
		t.Fatalf("ParseSource(leading NUL) = %+v", nulStart)
	}

	// 2. Exact 2047 vs 2048 line-length boundary (REQ-worktree-rules-attr-line-size).
	// "a " (2 bytes) + 2045 'x' bytes = 2047 bytes -> accepted!
	line2047 := "a " + strings.Repeat("x", attr.MaxAttrLineLength-1-2)
	if len(line2047) != 2047 {
		t.Fatalf("len(line2047) = %d", len(line2047))
	}
	line2048 := line2047 + "x"

	ok2047 := attr.ParseSource([]byte(line2047+"\n"), attr.DefaultParseOptions())
	if len(ok2047.Diagnostics) != 0 || len(ok2047.Rules) != 1 {
		t.Fatalf("2047-byte line = (rules=%d, diags=%+v), want 1 rule", len(ok2047.Rules), ok2047.Diagnostics)
	}

	bad2048 := attr.ParseSource([]byte(line2048+"\nnext ok\n"), attr.ParseOptions{
		SourceKind: attr.SourceTree,
		Source:     ".gitattributes",
	})
	if len(bad2048.Diagnostics) != 1 || bad2048.Diagnostics[0].Kind != attr.DiagOversizedLine || bad2048.Diagnostics[0].Line != 1 {
		t.Fatalf("2048-byte line diagnostics = %+v", bad2048.Diagnostics)
	}
	if len(bad2048.Rules) != 1 || bad2048.Rules[0].RawPattern != "next" || bad2048.Rules[0].Line != 2 {
		t.Fatalf("2048-byte line must not corrupt line 2: %+v", bad2048.Rules)
	}

	// Initial UTF-8 BOM and CRLF are stripped BEFORE checking the 2048 limit.
	bomCRLF2047 := "\xef\xbb\xbf" + line2047 + "\r\n"
	bomRes := attr.ParseSource([]byte(bomCRLF2047), attr.DefaultParseOptions())
	if len(bomRes.Diagnostics) != 0 || len(bomRes.Rules) != 1 {
		t.Fatalf("ParseSource(BOM + 2047 + CRLF) = (rules=%d, diags=%+v), want accepted", len(bomRes.Rules), bomRes.Diagnostics)
	}

	// Overlong comment and blank lines (>= 2048 bytes) are skipped silently WITHOUT DiagOversizedLine.
	longCommentAndBlank := "   #" + strings.Repeat("c", 3000) + "\n" + strings.Repeat(" ", 3000) + "\n*.md text\n"
	commentRes := attr.ParseSource([]byte(longCommentAndBlank), attr.DefaultParseOptions())
	if len(commentRes.Diagnostics) != 0 || len(commentRes.Rules) != 1 || commentRes.Rules[0].Line != 3 {
		t.Fatalf("overlong comment/blank = (rules=%+v, diags=%+v)", commentRes.Rules, commentRes.Diagnostics)
	}

	// 3. Exact 104857599 vs 104857600 source-size boundary (REQ-worktree-rules-attr-size).
	// Allocate a single buffer of length MaxAttrSourceSize filled with '\n' and a short rule at the end.
	ruleTail := []byte("*.txt text\n")
	buf := bytes.Repeat([]byte{'\n'}, attr.MaxAttrSourceSize)
	copy(buf[attr.MaxAttrSourceSize-1-len(ruleTail):attr.MaxAttrSourceSize-1], ruleTail)

	underLimit := buf[:attr.MaxAttrSourceSize-1]
	resUnder := attr.ParseSource(underLimit, attr.ParseOptions{
		SourceKind: attr.SourceTree,
		Source:     ".gitattributes",
	})
	if resUnder.Oversized || len(resUnder.Diagnostics) != 0 || len(resUnder.Rules) != 1 {
		t.Fatalf("size %d (MaxAttrSourceSize-1) = (oversized=%v, rules=%d, diags=%+v), want accepted",
			len(underLimit), resUnder.Oversized, len(resUnder.Rules), resUnder.Diagnostics)
	}

	resExact := attr.ParseSource(buf, attr.ParseOptions{
		SourceKind: attr.SourceTree,
		Source:     ".gitattributes",
	})
	if !resExact.Oversized || len(resExact.Rules) != 0 || len(resExact.Diagnostics) != 1 || resExact.Diagnostics[0].Kind != attr.DiagOversizedSource {
		t.Fatalf("size %d (MaxAttrSourceSize) = %+v, want Oversized + DiagOversizedSource", len(buf), resExact)
	}
}

func TestRapidParseProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-attr-lines",
		"REQ-worktree-rules-attr-assignment",
		"REQ-worktree-rules-attr-file-bytes",
		"REQ-worktree-rules-attr-blob-bytes",
		"REQ-worktree-rules-attr-invalid",
	)

	rapid.Check(t, func(rt *rapid.T) {
		pat := rapid.StringMatching(`[a-z0-9_.*]{1,10}`).Draw(rt, "pat")
		name := rapid.StringMatching(`[a-zA-Z0-9_.][a-zA-Z0-9_.-]{0,10}`).Draw(rt, "name")
		val := rapid.StringMatching(`[a-zA-Z0-9_./:-]{0,10}`).Draw(rt, "val")
		form := rapid.IntRange(0, 5).Draw(rt, "form")

		var tok string
		var wantState attr.State
		switch form {
		case 0:
			tok = name
			wantState = attr.SetState()
		case 1:
			tok = "-" + name
			wantState = attr.UnsetState()
		case 2:
			tok = "!" + name
			wantState = attr.UnspecifiedState()
		case 3:
			tok = name + "=" + val
			wantState = attr.ValueState(val)
		case 4:
			tok = "-" + name + "=" + val
			wantState = attr.UnsetState()
		case 5:
			tok = "!" + name + "=" + val
			wantState = attr.UnspecifiedState()
		}

		line := pat + " " + tok + "\n"
		res := attr.ParseSource([]byte(line), attr.DefaultParseOptions())
		if strings.HasPrefix(name, "builtin_") {
			if len(res.Rules) != 0 || len(res.Diagnostics) != 1 || res.Diagnostics[0].Kind != attr.DiagInvalidName {
				rt.Fatalf("reserved name %q must reject line: %+v", name, res)
			}
			return
		}
		if len(res.Diagnostics) != 0 || len(res.Rules) != 1 {
			rt.Fatalf("ParseSource(%q) = %+v", line, res)
		}
		got := res.Rules[0].Assignments[0]
		if got.Name != name || got.State != wantState {
			rt.Fatalf("assignment for %q = %+v, want (%q, %v)", tok, got, name, wantState)
		}
	})
}
