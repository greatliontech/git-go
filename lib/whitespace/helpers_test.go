package whitespace

import "pgregory.net/rapid"

func drawValidRule(t *rapid.T) Rule {
	var flags Flag
	if rapid.Bool().Draw(t, "blankEOL") {
		flags |= BlankAtEOL
	}
	if rapid.Bool().Draw(t, "blankEOF") {
		flags |= BlankAtEOF
	}
	if rapid.Bool().Draw(t, "spaceBeforeTab") {
		flags |= SpaceBeforeTab
	}
	if rapid.Bool().Draw(t, "crAtEOL") {
		flags |= CRAtEOL
	}
	if rapid.Bool().Draw(t, "incompleteLine") {
		flags |= IncompleteLine
	}
	switch rapid.IntRange(0, 2).Draw(t, "indentMode") {
	case 1:
		flags |= IndentWithNonTab
	case 2:
		flags |= TabInIndent
	}
	tw := rapid.IntRange(1, 63).Draw(t, "tabWidth")
	return Rule{Flags: flags, TabWidth: tw}
}
