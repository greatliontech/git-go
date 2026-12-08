// Package quote implements Git's C-style string quoting, shell single-quote
// escaping and unquoting, and POSIX Basic Regular Expression (BRE) literal
// quoting codecs.
//
// C-style quoting ([CStyle], [CStyleBody], [CStyleAlways], [TwoCStyle],
// [UnquoteCStyle]) escapes ASCII control characters, double quotes,
// backslashes, DEL (0x7f), and—when quotePath is true—high bytes (>= 0x80) as
// named escapes or three-digit octal sequences (\000..\377).
//
// Shell single-quoting ([SQQuote], [SQQuotePretty], [SQQuoteArgvPretty],
// [SQDequote], [SQDequoteStep], [SQDequoteSplit]) encloses values in single
// quotes while escaping single quotes and exclamation marks, and shell
// word-splitting ([SplitCmdline], [SplitShellArgs], [SplitSimpleShellCommand])
// tokenizes command-line and POSIX shell word lists:
//
//	' -> '\''
//	! -> '\!'
//
// BRE quoting ([BasicRegexQuote]) quotes byte strings for Git's POSIX Basic
// Regular Expression pickaxe needle grammar.
package quote

import (
	"fmt"
	"strings"
)

func namedCStyleEscape(b byte) (byte, bool) {
	switch b {
	case '\a':
		return 'a', true
	case '\b':
		return 'b', true
	case '\t':
		return 't', true
	case '\n':
		return 'n', true
	case '\v':
		return 'v', true
	case '\f':
		return 'f', true
	case '\r':
		return 'r', true
	case '"':
		return '"', true
	case '\\':
		return '\\', true
	default:
		return 0, false
	}
}

func byteNeedsCStyle(b byte, quoteHigh bool) bool {
	if b < 0x20 || b == 0x7f || b == '"' || b == '\\' {
		return true
	}
	return quoteHigh && b >= 0x80
}

// NeedsCStyle reports whether any byte in s requires C-style escaping under
// quotePath.
func NeedsCStyle(s string, quotePath bool) bool {
	for i := range len(s) {
		if byteNeedsCStyle(s[i], quotePath) {
			return true
		}
	}
	return false
}

func appendCStyleBody(sb *strings.Builder, s string, quotePath bool) {
	for i := range len(s) {
		b := s[i]
		if !byteNeedsCStyle(b, quotePath) {
			sb.WriteByte(b)
			continue
		}
		sb.WriteByte('\\')
		if esc, ok := namedCStyleEscape(b); ok {
			sb.WriteByte(esc)
		} else {
			sb.WriteByte('0' + ((b >> 6) & 0x03))
			sb.WriteByte('0' + ((b >> 3) & 0x07))
			sb.WriteByte('0' + (b & 0x07))
		}
	}
}

// CStyleBody escapes the bytes of s without enclosing outer double quotes.
func CStyleBody(s string, quotePath bool) string {
	if !NeedsCStyle(s, quotePath) {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s) + 8)
	appendCStyleBody(&sb, s, quotePath)
	return sb.String()
}

// CStyle quotes s using Git's C-style rules, enclosing the escaped body in
// outer double quotes if and only if NeedsCStyle(s, quotePath) is true.
func CStyle(s string, quotePath bool) string {
	if !NeedsCStyle(s, quotePath) {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s) + 10)
	sb.WriteByte('"')
	appendCStyleBody(&sb, s, quotePath)
	sb.WriteByte('"')
	return sb.String()
}

// CStyleAlways escapes s using Git's C-style rules and unconditionally encloses
// the result in outer double quotes.
func CStyleAlways(s string, quotePath bool) string {
	var sb strings.Builder
	sb.Grow(len(s) + 2)
	sb.WriteByte('"')
	appendCStyleBody(&sb, s, quotePath)
	sb.WriteByte('"')
	return sb.String()
}

// TwoCStyle concatenates prefix and path, enclosing the escaped concatenation
// in outer double quotes if and only if either prefix or path requires C-style
// escaping under quotePath.
func TwoCStyle(prefix, path string, quotePath bool) string {
	if !NeedsCStyle(prefix, quotePath) && !NeedsCStyle(path, quotePath) {
		return prefix + path
	}
	var sb strings.Builder
	sb.Grow(len(prefix) + len(path) + 10)
	sb.WriteByte('"')
	appendCStyleBody(&sb, prefix, quotePath)
	appendCStyleBody(&sb, path, quotePath)
	sb.WriteByte('"')
	return sb.String()
}

// UnquoteCStyle unquotes a double-quoted C-style string prefix from quoted,
// returning the unquoted payload and any unconsumed suffix following the
// closing double quote.
func UnquoteCStyle(quoted string) (unquoted string, rest string, err error) {
	if len(quoted) == 0 || quoted[0] != '"' {
		return "", "", &SyntaxError{
			Offset: 0,
			Reason: "quoted string does not begin with '\"'",
		}
	}
	var sb strings.Builder
	i := 1
	for i < len(quoted) {
		c := quoted[i]
		if c == '"' {
			return sb.String(), quoted[i+1:], nil
		}
		if c != '\\' {
			sb.WriteByte(c)
			i++
			continue
		}
		escOffset := i
		i++
		if i >= len(quoted) {
			return "", "", &SyntaxError{
				Offset: escOffset,
				Reason: "unterminated escape sequence",
			}
		}
		esc := quoted[i]
		i++
		switch esc {
		case 'a':
			sb.WriteByte('\a')
		case 'b':
			sb.WriteByte('\b')
		case 'f':
			sb.WriteByte('\f')
		case 'n':
			sb.WriteByte('\n')
		case 'r':
			sb.WriteByte('\r')
		case 't':
			sb.WriteByte('\t')
		case 'v':
			sb.WriteByte('\v')
		case '\\', '"':
			sb.WriteByte(esc)
		case '0', '1', '2', '3':
			if i >= len(quoted) {
				return "", "", &SyntaxError{
					Offset: escOffset,
					Reason: "truncated octal escape",
				}
			}
			d1 := quoted[i]
			if d1 < '0' || d1 > '7' {
				return "", "", &SyntaxError{
					Offset: i,
					Reason: "invalid octal digit",
				}
			}
			if i+1 >= len(quoted) {
				return "", "", &SyntaxError{
					Offset: escOffset,
					Reason: "truncated octal escape",
				}
			}
			d2 := quoted[i+1]
			if d2 < '0' || d2 > '7' {
				return "", "", &SyntaxError{
					Offset: i + 1,
					Reason: "invalid octal digit",
				}
			}
			i += 2
			val := ((esc - '0') << 6) | ((d1 - '0') << 3) | (d2 - '0')
			sb.WriteByte(val)
		case '4', '5', '6', '7':
			return "", "", &SyntaxError{
				Offset: escOffset,
				Reason: "octal escape overflows byte",
			}
		default:
			return "", "", &SyntaxError{
				Offset: escOffset,
				Reason: fmt.Sprintf("invalid escape sequence \\%c", esc),
			}
		}
	}
	return "", "", &SyntaxError{
		Offset: len(quoted),
		Reason: "unterminated double-quoted string",
	}
}
