package quote

import "strings"

func isShellFieldSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// SplitCmdline splits raw into command-line words using Git's command-line
// quoting grammar (`'...'` literal single quotes, `"..."` double quotes where
// `\x` unescapes to `x`, and unquoted `\x` escapes), rejecting unclosed quotes
// or trailing backslashes with [*SyntaxError].
func SplitCmdline(raw string) ([]string, error) {
	var tokens []string
	i := 0
	for i < len(raw) {
		for i < len(raw) && isShellFieldSpace(raw[i]) {
			i++
		}
		if i >= len(raw) {
			break
		}
		var tok strings.Builder
		inSingle := false
		inDouble := false
		quoteOffset := 0
		for i < len(raw) {
			c := raw[i]
			if inSingle {
				if c == '\'' {
					inSingle = false
				} else {
					tok.WriteByte(c)
				}
				i++
				continue
			}
			if inDouble {
				if c == '"' {
					inDouble = false
					i++
					continue
				}
				if c == '\\' {
					if i+1 >= len(raw) {
						return nil, &SyntaxError{
							Offset: i,
							Reason: "trailing backslash in double-quoted string",
						}
					}
					tok.WriteByte(raw[i+1])
					i += 2
					continue
				}
				tok.WriteByte(c)
				i++
				continue
			}
			if isShellFieldSpace(c) {
				break
			}
			if c == '\'' {
				inSingle = true
				quoteOffset = i
				i++
				continue
			}
			if c == '"' {
				inDouble = true
				quoteOffset = i
				i++
				continue
			}
			if c == '\\' {
				if i+1 >= len(raw) {
					return nil, &SyntaxError{
						Offset: i,
						Reason: "trailing backslash in command-line string",
					}
				}
				tok.WriteByte(raw[i+1])
				i += 2
				continue
			}
			tok.WriteByte(c)
			i++
		}
		if inSingle {
			return nil, &SyntaxError{
				Offset: quoteOffset,
				Reason: "unterminated single-quoted string",
			}
		}
		if inDouble {
			return nil, &SyntaxError{
				Offset: quoteOffset,
				Reason: "unterminated double-quoted string",
			}
		}
		tokens = append(tokens, tok.String())
	}
	return tokens, nil
}

// SplitShellArgs splits raw into argument words using POSIX shell quoting rules:
// single quotes `'...'` are literal, double quotes `"..."` unescape `\"`, `\\`,
// `\$`, escaped backticks, and `\\\n` while keeping backslashes before other
// characters literal, and unquoted `\x` escapes `x` (dropping `\\\n` line
// continuations). Unclosed quotes and trailing backslashes fail with
// [*SyntaxError].
func SplitShellArgs(raw string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false
	quoteOffset := 0

	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		if inDouble {
			if c == '"' {
				inDouble = false
				continue
			}
			if c == '\\' {
				if i+1 >= len(raw) {
					return nil, &SyntaxError{
						Offset: i,
						Reason: "trailing backslash in double-quoted string",
					}
				}
				next := raw[i+1]
				switch next {
				case '"', '\\', '$', '`':
					cur.WriteByte(next)
					i++
					continue
				case '\n':
					i++
					continue
				default:
					cur.WriteByte('\\')
					cur.WriteByte(next)
					i++
					continue
				}
			}
			cur.WriteByte(c)
			continue
		}
		switch {
		case isShellFieldSpace(c):
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		case c == '\'':
			inSingle = true
			inToken = true
			quoteOffset = i
		case c == '"':
			inDouble = true
			inToken = true
			quoteOffset = i
		case c == '\\':
			if i+1 >= len(raw) {
				return nil, &SyntaxError{
					Offset: i,
					Reason: "trailing backslash in shell arguments",
				}
			}
			if raw[i+1] == '\n' {
				i++
				continue
			}
			i++
			cur.WriteByte(raw[i])
			inToken = true
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if inSingle {
		return nil, &SyntaxError{
			Offset: quoteOffset,
			Reason: "unterminated single-quoted string",
		}
	}
	if inDouble {
		return nil, &SyntaxError{
			Offset: quoteOffset,
			Reason: "unterminated double-quoted string",
		}
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}

// SplitSimpleShellCommand splits raw into non-empty literal POSIX shell words
// only when raw contains zero shell operators, parameter/command expansions,
// glob characters, newlines, leading `#` comments, leading `~` tilde
// expansions, unclosed quotes, or trailing backslashes.
func SplitSimpleShellCommand(raw string) ([]string, bool) {
	var words []string
	var cur strings.Builder
	inWord := false

	for i := 0; i < len(raw); {
		c := raw[i]
		switch c {
		case ' ', '\t':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
			i++
		case '\'':
			inWord = true
			i++
			closed := false
			for i < len(raw) {
				if raw[i] == '\'' {
					i++
					closed = true
					break
				}
				cur.WriteByte(raw[i])
				i++
			}
			if !closed {
				return nil, false
			}
		case '"':
			inWord = true
			i++
			closed := false
			for i < len(raw) {
				dc := raw[i]
				if dc == '"' {
					i++
					closed = true
					break
				}
				if dc == '$' || dc == '`' {
					return nil, false
				}
				if dc == '\\' {
					if i+1 >= len(raw) {
						return nil, false
					}
					next := raw[i+1]
					switch next {
					case '$', '`', '"', '\\':
						cur.WriteByte(next)
						i += 2
					case '\n':
						i += 2
					default:
						cur.WriteByte('\\')
						cur.WriteByte(next)
						i += 2
					}
					continue
				}
				cur.WriteByte(dc)
				i++
			}
			if !closed {
				return nil, false
			}
		case '\\':
			if i+1 >= len(raw) {
				return nil, false
			}
			if raw[i+1] == '\n' {
				i += 2
				continue
			}
			inWord = true
			cur.WriteByte(raw[i+1])
			i += 2
		case '|', '&', ';', '<', '>', '(', ')', '$', '`', '*', '?', '[', '\n', '\r':
			return nil, false
		case '#', '~':
			if !inWord {
				return nil, false
			}
			cur.WriteByte(c)
			i++
		default:
			inWord = true
			cur.WriteByte(c)
			i++
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, len(words) > 0
}
