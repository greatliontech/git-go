package whitespace

import "strings"

// FixLine returns a copy of line with whitespace violations enabled in rule
// repaired in a single pass, along with whether the returned line differs from
// the input line.
func FixLine(line string, rule Rule) (fixed string, changed bool) {
	if line == "" {
		return "", false
	}

	tabWidth := effectiveTabWidth(rule.TabWidth)
	body := line
	appendCR := false
	appendLF := false

	// 1. Separate line ending and trim trailing whitespace when BlankAtEOL is set.
	if strings.HasSuffix(body, "\n") {
		appendLF = true
		body = body[:len(body)-1]
		if rule.Flags&BlankAtEOL != 0 {
			if strings.HasSuffix(body, "\r") {
				appendCR = rule.Flags&CRAtEOL != 0
				body = body[:len(body)-1]
			}
			body = trimRightASCIIWhitespace(body)
		}
	} else {
		if rule.Flags&IncompleteLine != 0 {
			appendLF = true
		}
		if rule.Flags&BlankAtEOL != 0 {
			body = trimRightASCIIWhitespace(body)
		}
	}

	// 2. Locate leading indentation span [0, indentEnd).
	indentEnd := 0
	lastTab := -1
	hasSpaceBeforeTab := false
	seenSpace := false
	spacesSinceTab := 0
	hasNonTabIndent := false
	for indentEnd < len(body) && (body[indentEnd] == ' ' || body[indentEnd] == '\t') {
		if body[indentEnd] == ' ' {
			seenSpace = true
			spacesSinceTab++
			if spacesSinceTab >= tabWidth {
				hasNonTabIndent = true
			}
		} else {
			if seenSpace {
				hasSpaceBeforeTab = true
			}
			lastTab = indentEnd
			spacesSinceTab = 0
		}
		indentEnd++
	}

	var out strings.Builder
	out.Grow(len(line) + tabWidth)

	rest := body
	if rule.Flags&TabInIndent != 0 && lastTab >= 0 {
		// Expand all indentation tabs to spaces aligned to tabWidth stops.
		// This resolves both TabInIndent and any preceding SpaceBeforeTab in
		// one pass.
		col := 0
		prefixEnd := lastTab + 1
		for i := range prefixEnd {
			if body[i] == '\t' {
				spaces := tabWidth - (col % tabWidth)
				for range spaces {
					out.WriteByte(' ')
				}
				col += spaces
			} else {
				out.WriteByte(body[i])
				col++
			}
		}
		rest = body[prefixEnd:]
	} else {
		// Determine whether indentation requires space-to-tab compaction.
		compactEnd := 0
		if rule.Flags&SpaceBeforeTab != 0 && hasSpaceBeforeTab {
			compactEnd = lastTab + 1
		}
		if rule.Flags&IndentWithNonTab != 0 && hasNonTabIndent {
			compactEnd = indentEnd
		}
		if compactEnd > 0 {
			spaces := 0
			for i := range compactEnd {
				if body[i] == ' ' {
					spaces++
					if spaces == tabWidth {
						out.WriteByte('\t')
						spaces = 0
					}
				} else {
					// Absorb any < tabWidth spaces immediately before a tab
					// into the tab stop when compacting indentation.
					spaces = 0
					out.WriteByte('\t')
				}
			}
			for range spaces {
				out.WriteByte(' ')
			}
			rest = body[compactEnd:]
		}
	}

	out.WriteString(rest)
	if appendCR {
		out.WriteByte('\r')
	}
	if appendLF {
		out.WriteByte('\n')
	}

	result := out.String()
	return result, result != line
}

func trimRightASCIIWhitespace(s string) string {
	end := len(s)
	for end > 0 && isASCIIWhitespace(s[end-1]) {
		end--
	}
	return s[:end]
}
