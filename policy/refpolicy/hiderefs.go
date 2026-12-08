package refpolicy

import "strings"

// HideRefRule represents one parsed `transfer.hideRefs`, `fetch.hideRefs`,
// `uploadpack.hideRefs`, or `receive.hideRefs` rule.
type HideRefRule struct {
	Negated   bool
	FullSpace bool
	Prefix    string
}

// ParseHideRefRule parses a raw `hideRefs` rule string, stripping trailing `/`
// characters and extracting optional leading `!` (negation) and `^`
// (pre-namespace full-name matching) modifiers.
func ParseHideRefRule(raw string) HideRefRule {
	raw = strings.TrimRight(raw, "/")
	var r HideRefRule
	if strings.HasPrefix(raw, "!") {
		r.Negated = true
		raw = raw[1:]
	}
	if strings.HasPrefix(raw, "^") {
		r.FullSpace = true
		raw = raw[1:]
	}
	r.Prefix = raw
	return r
}

// IsReferenceHidden evaluates `hideRefs` rules in reverse configuration order,
// matching `strippedName` unless a rule carries `FullSpace` (`^`), in which
// case it matches `fullName` prior to namespace stripping.
func IsReferenceHidden(strippedName, fullName string, rules []HideRefRule) bool {
	for i := len(rules) - 1; i >= 0; i-- {
		r := rules[i]
		subject := strippedName
		if r.FullSpace {
			subject = fullName
		}
		if subject == "" || r.Prefix == "" {
			continue
		}
		if after, ok := strings.CutPrefix(subject, r.Prefix); ok && (after == "" || after[0] == '/') {
			return !r.Negated
		}
	}
	return false
}
