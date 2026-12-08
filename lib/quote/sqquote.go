package quote

import "strings"

func isShellSingleQuoteEscaped(b byte) bool {
	return b == '\'' || b == '!'
}

func isUnquotedShellSafe(b byte) bool {
	if (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') {
		return true
	}
	switch b {
	case '+', ',', '-', '.', '/', ':', '=', '@', '_', '^':
		return true
	default:
		return false
	}
}

func isASCIIWhitespaceByte(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

// SQQuote encloses src in shell single quotes, escaping single quotes and
// exclamation marks:
//
//	' -> '\''
//	! -> '\!'
func SQQuote(src string) string {
	var sb strings.Builder
	sb.Grow(len(src) + 2)
	sb.WriteByte('\'')
	for i := range len(src) {
		b := src[i]
		if isShellSingleQuoteEscaped(b) {
			sb.WriteString("'\\")
			sb.WriteByte(b)
			sb.WriteByte('\'')
		} else {
			sb.WriteByte(b)
		}
	}
	sb.WriteByte('\'')
	return sb.String()
}

// SQQuotePretty formats src for human-readable shell display: an empty string
// becomes a pair of single quotes (see below), strings consisting solely of
// ASCII alphanumerics or "+,-./:=@_^" are returned unchanged, and all other
// strings are quoted via [SQQuote]:
//
//	"" -> "''"
func SQQuotePretty(src string) string {
	if src == "" {
		return "''"
	}
	for i := range len(src) {
		if !isUnquotedShellSafe(src[i]) {
			return SQQuote(src)
		}
	}
	return src
}

// SQQuoteArgvPretty formats each argument in argv with SQQuotePretty separated
// by single spaces.
func SQQuoteArgvPretty(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	parts := make([]string, len(argv))
	for i, arg := range argv {
		parts[i] = SQQuotePretty(arg)
	}
	return strings.Join(parts, " ")
}

// SQDequoteStep unquotes one single-quoted token from the start of arg,
// continuing across escaped single-quote and exclamation-mark sequences and
// returning the unquoted value alongside any remaining suffix:
//
//	'\'' -> '
//	'\!' -> !
func SQDequoteStep(arg string) (dequoted string, rest string, err error) {
	if len(arg) == 0 || arg[0] != '\'' {
		return "", "", &SyntaxError{
			Offset: 0,
			Reason: "single-quoted string does not begin with '\\''",
		}
	}
	var sb strings.Builder
	pos := 1
	for pos < len(arg) {
		end := strings.IndexByte(arg[pos:], '\'')
		if end < 0 {
			return "", "", &SyntaxError{
				Offset: len(arg),
				Reason: "unterminated single-quoted string",
			}
		}
		sb.WriteString(arg[pos : pos+end])
		after := pos + end + 1
		if after+2 < len(arg) &&
			arg[after] == '\\' &&
			isShellSingleQuoteEscaped(arg[after+1]) &&
			arg[after+2] == '\'' {
			sb.WriteByte(arg[after+1])
			pos = after + 3
			continue
		}
		return sb.String(), arg[after:], nil
	}
	return "", "", &SyntaxError{
		Offset: len(arg),
		Reason: "unterminated single-quoted string",
	}
}

// SQDequote unquotes a single complete SQQuote-encoded token, rejecting any
// trailing bytes or invalid escapes outside single quotes.
func SQDequote(arg string) (string, error) {
	dequoted, rest, err := SQDequoteStep(arg)
	if err != nil {
		return "", err
	}
	if rest != "" {
		return "", &SyntaxError{
			Offset: len(arg) - len(rest),
			Reason: "unexpected trailing bytes after single-quoted string",
		}
	}
	return dequoted, nil
}

// SQDequoteSplit splits and unquotes a whitespace-separated sequence of
// single-quoted tokens.
//
// An empty input returns (nil, nil). Non-empty inputs must consist solely of
// SQQuote-compatible tokens separated by one or more ASCII whitespace bytes
// (' ', '\t', '\n', '\r', '\v', '\f') with neither leading nor trailing
// whitespace.
func SQDequoteSplit(arg string) ([]string, error) {
	if arg == "" {
		return nil, nil
	}
	var tokens []string
	offset := 0
	for {
		tok, rest, err := SQDequoteStep(arg[offset:])
		if err != nil {
			if synErr, ok := err.(*SyntaxError); ok {
				synErr.Offset += offset
			}
			return nil, err
		}
		tokens = append(tokens, tok)
		offset = len(arg) - len(rest)
		if rest == "" {
			return tokens, nil
		}
		if !isASCIIWhitespaceByte(arg[offset]) {
			return nil, &SyntaxError{
				Offset: offset,
				Reason: "expected whitespace between single-quoted tokens",
			}
		}
		for offset < len(arg) && isASCIIWhitespaceByte(arg[offset]) {
			offset++
		}
	}
}
