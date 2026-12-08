package repo

import "strings"

// SanitizeIdentityField removes disallowed identity edge bytes (leading and
// trailing ASCII control/space bytes and delimiter/quote punctuation `,`, `:`,
// `;`, `<`, `>`, `"`, `\`, and `'`) and strips any interior `\n`, `<`, `>`,
// or NUL bytes.
func SanitizeIdentityField(s string) string {
	start := 0
	for start < len(s) && isTrimmedIdentByte(s[start]) {
		start++
	}
	end := len(s)
	for end > start && isTrimmedIdentByte(s[end-1]) {
		end--
	}
	if start >= end {
		return ""
	}
	var b strings.Builder
	b.Grow(end - start)
	for i := start; i < end; i++ {
		switch c := s[i]; c {
		case '\n', '<', '>', 0:
			continue
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isTrimmedIdentByte(c byte) bool {
	if c <= 0x20 {
		return true
	}
	switch c {
	case ',', ':', ';', '<', '>', '"', '\\', '\'':
		return true
	default:
		return false
	}
}
