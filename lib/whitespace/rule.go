// Package whitespace implements Git's whitespace rule specification parser,
// per-line and end-of-file violation detection, and line whitespace fixing.
//
// [ParseRule] parses the comma-delimited token grammar shared by .gitattributes
// "whitespace=<rule>" values and core.whitespace settings without depending on
// configuration or attribute loaders. Configuration lookup for core.whitespace
// lives in config/repo, and gitattributes tri-state resolution (whitespace,
// -whitespace, whitespace=<rule>, and conflict-marker-size) lives in
// porcelain/diff.
package whitespace

import (
	"fmt"
	"strconv"
	"strings"
)

// Flag is a bitmask of whitespace rules.
type Flag uint32

const (
	// BlankAtEOL flags trailing whitespace at end of line ("blank-at-eol").
	BlankAtEOL Flag = 1 << iota
	// SpaceBeforeTab flags space before tab in indentation ("space-before-tab").
	SpaceBeforeTab
	// IndentWithNonTab flags indentation using >= TabWidth spaces ("indent-with-non-tab").
	IndentWithNonTab
	// CRAtEOL permits carriage return before newline at end of line ("cr-at-eol").
	CRAtEOL
	// BlankAtEOF flags new trailing blank lines at end of file ("blank-at-eof").
	BlankAtEOF
	// TabInIndent flags tabs in initial indentation ("tab-in-indent").
	TabInIndent
	// IncompleteLine flags missing final newline ("incomplete-line").
	IncompleteLine

	// TrailingSpace combines BlankAtEOL and BlankAtEOF ("trailing-space").
	TrailingSpace Flag = BlankAtEOL | BlankAtEOF
	// DefaultFlags is Git's default whitespace rule flag mask.
	DefaultFlags Flag = TrailingSpace | SpaceBeforeTab

	// DefaultTabWidth is Git's default tab width (8 columns).
	DefaultTabWidth = 8

	minTabWidth = 1
	maxTabWidth = 63
)

// Rule holds resolved whitespace flags and tab width (1..63).
type Rule struct {
	Flags    Flag
	TabWidth int
}

// DefaultRule returns Git's default whitespace rule
// ("trailing-space,space-before-tab,tabwidth=8").
func DefaultRule() Rule {
	return Rule{
		Flags:    DefaultFlags,
		TabWidth: DefaultTabWidth,
	}
}

// AllSetFlags returns the whitespace [Flag] bitmask enabled when a path's
// "whitespace" gitattribute is set without an explicit value (all error-raising
// rules included in default-set expansion: TrailingSpace, SpaceBeforeTab,
// IndentWithNonTab, and IncompleteLine).
func AllSetFlags() Flag {
	return TrailingSpace | SpaceBeforeTab | IndentWithNonTab | IncompleteLine
}

// ValidateRule checks that r.TabWidth is in 1..63 and that mutually exclusive
// TabInIndent and IndentWithNonTab flags are not simultaneously enabled.
func ValidateRule(r Rule) error {
	if r.TabWidth < minTabWidth || r.TabWidth > maxTabWidth {
		return &InvalidRuleError{
			Option: "Rule.TabWidth",
			Value:  strconv.Itoa(r.TabWidth),
			Reason: fmt.Sprintf("tabwidth %d out of range (must be %d..%d)", r.TabWidth, minTabWidth, maxTabWidth),
		}
	}
	if r.Flags&TabInIndent != 0 && r.Flags&IndentWithNonTab != 0 {
		return &InvalidRuleError{
			Option: "Rule.Flags",
			Reason: "tab-in-indent and indent-with-non-tab are mutually exclusive",
		}
	}
	return nil
}

type namedRule struct {
	name string
	mask Flag
}

// Ordered so ambiguous prefix abbreviations resolve deterministically:
// "t" -> trailing-space, "tab" -> tab-in-indent, "b" -> blank-at-eol,
// "in" -> indent-with-non-tab, "inc" -> incomplete-line, "c" -> cr-at-eol,
// "s" -> space-before-tab.
var namedRules = []namedRule{
	{name: "trailing-space", mask: TrailingSpace},
	{name: "space-before-tab", mask: SpaceBeforeTab},
	{name: "indent-with-non-tab", mask: IndentWithNonTab},
	{name: "cr-at-eol", mask: CRAtEOL},
	{name: "blank-at-eol", mask: BlankAtEOL},
	{name: "blank-at-eof", mask: BlankAtEOF},
	{name: "tab-in-indent", mask: TabInIndent},
	{name: "incomplete-line", mask: IncompleteLine},
}

// ParseRule parses a Git core.whitespace / whitespace=<rule> specification
// string into a [Rule].
func ParseRule(spec string) (Rule, error) {
	rule := DefaultRule()

	for part := range strings.SplitSeq(spec, ",") {
		token := strings.TrimLeft(part, " \t\n\r")
		if token == "" {
			continue
		}

		negated := false
		if strings.HasPrefix(token, "-") {
			negated = true
			token = token[1:]
		}
		if token == "" {
			// A bare "-" halts rule parsing.
			break
		}

		if rawTW, ok := strings.CutPrefix(token, "tabwidth="); ok {
			tw, err := strconv.Atoi(strings.TrimSpace(rawTW))
			if err != nil || tw < minTabWidth || tw > maxTabWidth {
				return Rule{}, &InvalidRuleError{
					Option: "whitespace.tabwidth",
					Value:  rawTW,
					Reason: fmt.Sprintf("tabwidth %q out of range (must be %d..%d)", rawTW, minTabWidth, maxTabWidth),
				}
			}
			rule.TabWidth = tw
			continue
		}

		for _, nr := range namedRules {
			if strings.HasPrefix(nr.name, token) {
				if negated {
					rule.Flags &^= nr.mask
				} else {
					rule.Flags |= nr.mask
				}
				break
			}
		}
	}

	if rule.Flags&TabInIndent != 0 && rule.Flags&IndentWithNonTab != 0 {
		return Rule{}, &InvalidRuleError{
			Option: "whitespace",
			Value:  spec,
			Reason: "tab-in-indent and indent-with-non-tab are mutually exclusive",
		}
	}
	return rule, nil
}

func effectiveTabWidth(tw int) int {
	if tw < minTabWidth || tw > maxTabWidth {
		return DefaultTabWidth
	}
	return tw
}
