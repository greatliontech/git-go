package quote

import "strings"

// BasicRegexQuote quotes s so that every byte matches literally under POSIX
// Basic Regular Expressions (BRE):
//   - a leading '^' at index 0 is escaped as `\^`
//   - '[', '.', '\', and any non-initial '*' (index > 0) are escaped with `\`
//   - a trailing '$' at the final byte is escaped as `\$`
//   - an initial '*' at index 0 is literal in POSIX BRE and emitted unescaped
func BasicRegexQuote(s string) string {
	if s == "" {
		return ""
	}
	var sb strings.Builder
	sb.Grow(len(s) + 8)
	last := len(s) - 1
	for i := range len(s) {
		c := s[i]
		escape := false
		switch c {
		case '[', '.', '\\':
			escape = true
		case '^':
			escape = i == 0
		case '*':
			escape = i > 0
		case '$':
			escape = i == last
		}
		if escape {
			sb.WriteByte('\\')
		}
		sb.WriteByte(c)
	}
	return sb.String()
}
